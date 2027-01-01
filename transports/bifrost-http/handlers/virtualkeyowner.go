package handlers

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
)

// VirtualKeyOwnerRef names a key's owning record by entity type and id.
type VirtualKeyOwnerRef struct {
	Type string `json:"type"`
	ID   string `json:"id"`
}

// errInvalidVirtualKeyOwner refuses an owner without a type and id, or a user, whom another route assigns.
var errInvalidVirtualKeyOwner = errors.New("owner needs a type and an id, and users are assigned through the user routes")

// normalizeOwnerRef trims an owner and refuses one without a type and id, or a user.
func normalizeOwnerRef(owner *VirtualKeyOwnerRef) (*VirtualKeyOwnerRef, error) {
	ownerType, id := strings.TrimSpace(owner.Type), strings.TrimSpace(owner.ID)
	if ownerType == "" || id == "" || ownerType == "user" {
		return nil, errInvalidVirtualKeyOwner
	}
	return &VirtualKeyOwnerRef{Type: ownerType, ID: id}, nil
}

// errVirtualKeyDualAssociation refuses a request naming owners of more than one kind.
var errVirtualKeyDualAssociation = errors.New("VirtualKey cannot be attached to more than one of Team, Customer or Business Unit")

// errVirtualKeyOwnerMismatch refuses a request whose owner and per-kind fields say different things.
var errVirtualKeyOwnerMismatch = errors.New("owner and the deprecated team_id, customer_id or business_unit_id disagree; send only owner")

// VirtualKeyOwnerFields is the part of a key create or update body that names the key's owner. Each
// field tells "left alone" (absent) from "cleared" (null).
type VirtualKeyOwnerFields struct {
	// Owner names the owning record of any entity type; null removes the owner.
	Owner          schemas.OptionalJSON[VirtualKeyOwnerRef] `json:"owner,omitempty"`
	TeamID         schemas.OptionalJSON[string]             `json:"team_id,omitempty"`          // Deprecated: use owner
	CustomerID     schemas.OptionalJSON[string]             `json:"customer_id,omitempty"`      // Deprecated: use owner
	BusinessUnitID schemas.OptionalJSON[string]             `json:"business_unit_id,omitempty"` // Deprecated: use owner
}

// VirtualKeyOwnerFieldNames are the body fields VirtualKeyOwnerFields reads.
var VirtualKeyOwnerFieldNames = []string{"owner", "team_id", "customer_id", "business_unit_id"}

// VirtualKeyOwnerChange is what a request asks of a key's owner: the record to move it to, or the
// kinds of owner it may no longer have. The zero value leaves the owner alone.
type VirtualKeyOwnerChange struct {
	Owner       *VirtualKeyOwnerRef
	clearsAny   bool
	clearsKinds []string
}

// Change settles the fields into one change. It refuses an invalid owner, owners of two kinds, and an
// owner the per-kind fields contradict. Every check on who a key belongs to reads this one answer.
func (f VirtualKeyOwnerFields) Change() (VirtualKeyOwnerChange, error) {
	var change VirtualKeyOwnerChange
	for _, field := range []struct {
		kind  string
		value schemas.OptionalJSON[string]
	}{
		{schemas.EntityTypeTeam, f.TeamID},
		{schemas.EntityTypeCustomer, f.CustomerID},
		{schemas.EntityTypeBusinessUnit, f.BusinessUnitID},
	} {
		if !field.value.Set {
			continue
		}
		id := strings.TrimSpace(field.value.Value)
		if field.value.Null || id == "" {
			change.clearsKinds = append(change.clearsKinds, field.kind)
			continue
		}
		if change.Owner != nil {
			return VirtualKeyOwnerChange{}, errVirtualKeyDualAssociation
		}
		change.Owner = &VirtualKeyOwnerRef{Type: field.kind, ID: id}
	}
	if !f.Owner.Set {
		return change, nil
	}
	if f.Owner.Null {
		if change.Owner != nil {
			return VirtualKeyOwnerChange{}, errVirtualKeyOwnerMismatch
		}
		return VirtualKeyOwnerChange{clearsAny: true}, nil
	}
	owner, err := normalizeOwnerRef(&f.Owner.Value)
	if err != nil {
		return VirtualKeyOwnerChange{}, err
	}
	if (change.Owner != nil && *change.Owner != *owner) || slices.Contains(change.clearsKinds, owner.Type) {
		return VirtualKeyOwnerChange{}, errVirtualKeyOwnerMismatch
	}
	return VirtualKeyOwnerChange{Owner: owner}, nil
}

// Leaves reports whether the change takes a key off this owner. Clearing any of the per-kind fields
// clears an owner of any of those kinds, as it did before owner existed. A user is never cleared here:
// the user routes assign users.
func (c VirtualKeyOwnerChange) Leaves(ownerType, ownerID string) bool {
	if c.Owner != nil {
		return c.Owner.Type != ownerType || c.Owner.ID != ownerID
	}
	switch ownerType {
	case "user":
		return false
	case schemas.EntityTypeTeam, schemas.EntityTypeCustomer, schemas.EntityTypeBusinessUnit:
		return c.clearsAny || len(c.clearsKinds) > 0
	}
	return c.clearsAny
}

// Apply writes the change onto a key's owner pair.
func (c VirtualKeyOwnerChange) Apply(vk *configstoreTables.TableVirtualKey) {
	switch {
	case c.Owner != nil:
		vk.OwnerType, vk.OwnerID = new(c.Owner.Type), new(c.Owner.ID)
	case vk.OwnerType != nil && vk.OwnerID != nil && c.Leaves(*vk.OwnerType, *vk.OwnerID):
		vk.OwnerType, vk.OwnerID = nil, nil
	}
}

// applyOwners names each virtual key's owner record and fills its older per-kind shape, in batched
// reads per owner type. An error logs and leaves the owner unnamed.
func (h *GovernanceHandler) applyOwners(ctx context.Context, vks []*configstoreTables.TableVirtualKey) {
	if len(vks) == 0 {
		return
	}
	present := slices.DeleteFunc(slices.Clone(vks), func(vk *configstoreTables.TableVirtualKey) bool { return vk == nil })
	keys := make([]configstoreTables.TableVirtualKey, len(present))
	for i, vk := range present {
		keys[i] = *vk
	}
	if err := h.configStore.AttachVirtualKeyOwners(ctx, keys); err != nil {
		logger.Error("failed to name the owners of %d virtual keys: %v", len(vks), err)
		return
	}
	for i, vk := range present {
		vk.Owner = keys[i].Owner
	}
	h.applyRetiredOwners(ctx, present)
}

// applyRetiredOwners fills team, customer and business_unit on keys whose Owner is named. A record
// the caller cannot read, or a failed read, leaves the id and name the owner already shows.
func (h *GovernanceHandler) applyRetiredOwners(ctx context.Context, vks []*configstoreTables.TableVirtualKey) {
	teamIDs, customerIDs := map[string]bool{}, map[string]bool{}
	for _, vk := range vks {
		switch {
		case vk == nil || vk.Owner == nil:
		case vk.Owner.Type == schemas.EntityTypeTeam:
			teamIDs[vk.Owner.ID] = true
		case vk.Owner.Type == schemas.EntityTypeCustomer:
			customerIDs[vk.Owner.ID] = true
		}
	}
	teams, err := h.teamViewsByID(ctx, teamIDs)
	if err != nil {
		logger.Error("failed to load the teams owning %d virtual keys: %v", len(vks), err)
	}
	customers, err := h.customerViewsByID(ctx, customerIDs)
	if err != nil {
		logger.Error("failed to load the customers owning %d virtual keys: %v", len(vks), err)
	}
	for _, vk := range vks {
		if vk == nil {
			continue
		}
		vk.Team, vk.Customer, vk.BusinessUnit = nil, nil, nil
		if vk.Owner == nil {
			continue
		}
		switch vk.Owner.Type {
		case schemas.EntityTypeTeam:
			if vk.Team = teams[vk.Owner.ID]; vk.Team == nil {
				vk.Team = &configstoreTables.TeamView{ID: vk.Owner.ID, Name: vk.Owner.Name}
			}
		case schemas.EntityTypeCustomer:
			if vk.Customer = customers[vk.Owner.ID]; vk.Customer == nil {
				vk.Customer = &configstoreTables.CustomerView{ID: vk.Owner.ID, Name: vk.Owner.Name}
			}
		case schemas.EntityTypeBusinessUnit:
			vk.BusinessUnit = &configstoreTables.VirtualKeyBusinessUnit{ID: vk.Owner.ID, Name: vk.Owner.Name}
		}
	}
}

// virtualKeyOwnerFilters turns the key list's owner query parameters into owner filters: owner_type
// with owner_id, and the shorthands team_id, customer_id and business_unit_id.
func virtualKeyOwnerFilters(customerID, teamID, businessUnitID, ownerType, ownerID string) []configstore.OwnerRef {
	var owners []configstore.OwnerRef
	for _, o := range []configstore.OwnerRef{
		{Type: schemas.EntityTypeCustomer, ID: customerID},
		{Type: schemas.EntityTypeTeam, ID: teamID},
		{Type: schemas.EntityTypeBusinessUnit, ID: businessUnitID},
		{Type: ownerType, ID: ownerID},
	} {
		if o.Type != "" && o.ID != "" {
			owners = append(owners, o)
		}
	}
	return owners
}

// ownerTypeOf returns an owner's type for the owner pair, or nil.
func ownerTypeOf(owner *VirtualKeyOwnerRef) *string {
	if owner == nil {
		return nil
	}
	return new(owner.Type)
}

// ownerIDOf returns an owner's id for the owner pair, or nil.
func ownerIDOf(owner *VirtualKeyOwnerRef) *string {
	if owner == nil {
		return nil
	}
	return new(owner.ID)
}
