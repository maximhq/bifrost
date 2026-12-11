package governance

import (
	"context"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/entitygraph"
	"github.com/maximhq/bifrost/framework/grant"
	"github.com/maximhq/bifrost/framework/livestore/registry"
)

// EntityGraph returns the organization as entity types and record links: the snapshot the live store
// keeps current from teams and any part a deployment adds. It is never nil and must be treated as
// read-only.
func (gs *LocalGovernanceStore) EntityGraph() *entitygraph.Graph { return gs.live.Views.EntityGraph() }

// EntityLimitReader returns the display name and the limits a record holds directly, for a record of
// a type the live store keeps no governance collection of. ok is false for a record it does not hold.
// It is called on the request path, so it reads memory only.
type EntityLimitReader func(ref entitygraph.Ref) (name string, budgetIDs []string, rateLimitID string, ok bool)

// SetEntityLimitReader registers how the store reads the limits of records of types a deployment
// defines, so their keys and members are charged through the same chain as teams and customers.
func (gs *LocalGovernanceStore) SetEntityLimitReader(read EntityLimitReader) {
	gs.entityLimitReader.Store(&read)
}

// EntityLimits returns the limits a record holds directly, named after the record: a team's and a
// customer's from their collections, any other type's from the Entities collection (the limits its
// owner pair names) or, for a type a deployment keeps in a table of its own, its EntityLimitReader.
func (gs *LocalGovernanceStore) EntityLimits(_ context.Context, ref entitygraph.Ref) (budgets []schemas.Limit, rateLimits []schemas.Limit) {
	var name, rateLimitID string
	var budgetIDs []string
	switch ref.Type {
	case schemas.EntityTypeTeam:
		team, ok := gs.live.Collections.Teams.Get(ref.ID)
		if !ok {
			return nil, nil
		}
		name, budgetIDs, rateLimitID = team.Name, team.BudgetIDs, team.RateLimitID
	case schemas.EntityTypeCustomer:
		customer, ok := gs.live.Collections.Customers.Get(ref.ID)
		if !ok {
			return nil, nil
		}
		name, budgetIDs, rateLimitID = customer.Name, customer.BudgetIDs, customer.RateLimitID
	default:
		if record, ok := gs.live.Collections.Entities.Get(registry.EntityKey(ref.Type, ref.ID)); ok && (len(record.BudgetIDs) > 0 || record.RateLimitID != "") {
			name, budgetIDs, rateLimitID = record.Name, record.BudgetIDs, record.RateLimitID
			break
		}
		read := gs.entityLimitReader.Load()
		if read == nil {
			return nil, nil
		}
		var ok bool
		if name, budgetIDs, rateLimitID, ok = (*read)(ref); !ok {
			return nil, nil
		}
	}
	holder := grant.EntityLimitHolder(ref.Type)
	return grant.LimitsHeldBy(holder, ref.ID, name, "", "", budgetIDs...),
		grant.LimitsHeldBy(holder, ref.ID, name, "", "", idList(rateLimitID)...)
}

// ChainLimits returns the limits held by owner and by every record it sits under, each record once.
// A request scoped to one customer is funded by that customer alone among the customers above owner;
// owner itself is never dropped, so a customer that owns a key still funds it.
func (gs *LocalGovernanceStore) ChainLimits(ctx context.Context, owner entitygraph.Ref, scopedCustomerID string) (budgets []schemas.Limit, rateLimits []schemas.Limit) {
	if owner.ID == "" {
		return nil, nil
	}
	budgets, rateLimits = gs.EntityLimits(ctx, owner)
	for _, ancestor := range gs.EntityGraph().Ancestors(owner) {
		if ancestor.Type == schemas.EntityTypeCustomer && scopedCustomerID != "" && ancestor.ID != scopedCustomerID {
			continue
		}
		ancestorBudgets, ancestorRateLimits := gs.EntityLimits(ctx, ancestor)
		budgets = append(budgets, ancestorBudgets...)
		rateLimits = append(rateLimits, ancestorRateLimits...)
	}
	return budgets, rateLimits
}

// VirtualKeyOwner names the record that owns a key: its team, customer or business unit, whichever
// column is set, in that order, or else the record its owner pair names. False for a key no record
// owns, including one a user owns.
func VirtualKeyOwner(vk *registry.VirtualKey) (entitygraph.Ref, bool) {
	switch {
	case vk == nil:
		return entitygraph.Ref{}, false
	case vk.TeamID != "":
		return entitygraph.Ref{Type: schemas.EntityTypeTeam, ID: vk.TeamID}, true
	case vk.CustomerID != "":
		return entitygraph.Ref{Type: schemas.EntityTypeCustomer, ID: vk.CustomerID}, true
	case vk.BusinessUnitID != "":
		return entitygraph.Ref{Type: schemas.EntityTypeBusinessUnit, ID: vk.BusinessUnitID}, true
	case vk.OwnerType != "" && vk.OwnerType != "user" && vk.OwnerID != "":
		return entitygraph.Ref{Type: vk.OwnerType, ID: vk.OwnerID}, true
	}
	return entitygraph.Ref{}, false
}
