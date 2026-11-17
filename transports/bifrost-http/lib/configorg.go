package lib

import (
	"context"
	"errors"
	"github.com/google/uuid"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"gorm.io/gorm"
)

// config.json still declares teams and customers in their own blocks, and keys and budgets may name
// their owner with the old per-kind fields. These helpers turn those declarations into what is
// stored: entity records, links, and owner pairs.

// translateConfigOwners turns the per-kind owner fields of config.json keys and budgets into owner
// pairs, in place. A key or budget that names an owner pair keeps it.
func translateConfigOwners(gov *configstore.GovernanceConfig) {
	if gov == nil {
		return
	}
	for i := range gov.VirtualKeys {
		vk := &gov.VirtualKeys[i]
		if vk.OwnerType == nil {
			vk.OwnerType, vk.OwnerID = ownerFromConfigFields(vk.ConfigTeamID, vk.ConfigCustomerID, vk.ConfigBusinessUnitID)
		}
		vk.ConfigTeamID, vk.ConfigCustomerID, vk.ConfigBusinessUnitID = nil, nil, nil
	}
	for i := range gov.Budgets {
		b := &gov.Budgets[i]
		if b.OwnerType == nil {
			b.OwnerType, b.OwnerID = ownerFromConfigFields(b.ConfigTeamID, b.ConfigCustomerID, nil)
		}
		b.ConfigTeamID, b.ConfigCustomerID = nil, nil
	}
}

// ownerFromConfigFields returns the owner pair the first non-blank per-kind field names.
func ownerFromConfigFields(teamID, customerID, businessUnitID *string) (*string, *string) {
	for _, field := range []struct {
		ownerType string
		id        *string
	}{{schemas.EntityTypeTeam, teamID}, {schemas.EntityTypeCustomer, customerID}, {schemas.EntityTypeBusinessUnit, businessUnitID}} {
		if field.id != nil && *field.id != "" {
			ownerType, id := field.ownerType, *field.id
			return &ownerType, &id
		}
	}
	return nil, nil
}

// budgetOwnedBy returns the id of the record of entityType a budget names as its owner.
func budgetOwnedBy(b *configstoreTables.TableBudget, entityType string) *string {
	if b == nil || b.OwnerType == nil || b.OwnerID == nil || *b.OwnerType != entityType || *b.OwnerID == "" {
		return nil
	}
	id := *b.OwnerID
	return &id
}

// ownBudget makes a record the owner of a budget about to be written.
func ownBudget(b *configstoreTables.TableBudget, entityType, id string) {
	b.OwnerType, b.OwnerID = &entityType, &id
	b.VirtualKeyID, b.ProviderConfigID, b.ModelConfigID = nil, nil, nil
}

// saveTeamConfig writes a config.json team: its record, its primary link into its customer, and the
// rate limit it holds. Inline budgets are written by the caller once the record exists.
func saveTeamConfig(ctx context.Context, store configstore.ConfigStore, tx *gorm.DB, team configstore.TeamConfig) error {
	// The type may have been deleted; declaring a team brings it back.
	if err := configstoreTables.EnsureBuiltInEntityTypes(tx.WithContext(ctx), schemas.EntityTypeTeam); err != nil {
		return err
	}
	record := &configstoreTables.TableEntity{EntityType: schemas.EntityTypeTeam, ID: team.ID, Name: team.Name, SourceID: team.SourceID,
		CalendarAligned: team.CalendarAligned, ParsedProfile: team.ParsedProfile, ParsedConfig: team.ParsedConfig,
		ParsedClaims: team.ParsedClaims, DisableContentLogging: team.DisableContentLogging, ConfigHash: team.ConfigHash}
	if err := saveRecord(ctx, store, tx, record); err != nil {
		return err
	}
	if err := setPrimaryParent(ctx, store, tx, schemas.EntityTypeTeam, team.ID, schemas.EntityTypeCustomer, team.CustomerID); err != nil {
		return err
	}
	rateLimitID, err := writeInlineRateLimit(ctx, store, tx, team.RateLimitID, team.RateLimit)
	if err != nil {
		return err
	}
	return setRateLimitOwner(tx, schemas.EntityTypeTeam, team.ID, rateLimitID)
}

// saveCustomerConfig writes a config.json customer: its record and the rate limit it holds.
func saveCustomerConfig(ctx context.Context, store configstore.ConfigStore, tx *gorm.DB, customer configstore.CustomerConfig) error {
	// As for teams: declaring a customer brings a deleted customer type back.
	if err := configstoreTables.EnsureBuiltInEntityTypes(tx.WithContext(ctx), schemas.EntityTypeCustomer); err != nil {
		return err
	}
	record := &configstoreTables.TableEntity{EntityType: schemas.EntityTypeCustomer, ID: customer.ID, Name: customer.Name,
		CalendarAligned: customer.CalendarAligned, ConfigHash: customer.ConfigHash}
	if err := saveRecord(ctx, store, tx, record); err != nil {
		return err
	}
	rateLimitID, err := writeInlineRateLimit(ctx, store, tx, customer.RateLimitID, customer.RateLimit)
	if err != nil {
		return err
	}
	return setRateLimitOwner(tx, schemas.EntityTypeCustomer, customer.ID, rateLimitID)
}

// saveRecord creates a record, or updates the stored one keeping when it was created and who created it.
func saveRecord(ctx context.Context, store configstore.ConfigStore, tx *gorm.DB, record *configstoreTables.TableEntity) error {
	now := time.Now()
	record.UpdatedAt = now
	existing, err := store.GetEntity(ctx, record.EntityType, record.ID, tx)
	switch {
	case errors.Is(err, configstore.ErrNotFound):
		record.CreatedAt = now
		return store.CreateEntity(ctx, record, tx)
	case err != nil:
		return err
	}
	record.CreatedAt, record.CreatedByUserID = existing.CreatedAt, existing.CreatedByUserID
	return store.UpdateEntity(ctx, record, tx)
}

// setPrimaryParent makes parentID the child's primary parent of parentType, replacing the primary link
// it had; nil removes that primary link. Other links of the child are left alone.
func setPrimaryParent(ctx context.Context, store configstore.ConfigStore, tx *gorm.DB, childType, childID, parentType string, parentID *string) error {
	links, err := store.GetEntityLinks(ctx, configstore.EntityLinksQueryParams{ChildType: childType, ChildID: childID, ParentType: parentType}, tx)
	if err != nil {
		return err
	}
	for _, l := range links {
		if l.IsPrimary && (parentID == nil || l.ParentID != *parentID) {
			if err := store.DeleteEntityLink(ctx, childType, childID, parentType, l.ParentID, tx); err != nil && !errors.Is(err, configstore.ErrNotFound) {
				return err
			}
		}
	}
	if parentID == nil || *parentID == "" {
		return nil
	}
	return store.UpsertEntityLink(ctx, &configstoreTables.TableEntityLink{
		ChildType: childType, ChildID: childID, ParentType: parentType, ParentID: *parentID,
		IsPrimary: true, Source: configstoreTables.EntityLinkSourceManual, CreatedAt: time.Now(),
	}, tx)
}

// writeInlineRateLimit saves a rate limit config.json declares inline on a team or customer, creating
// the row or updating its settings (usage stays with the row), and returns the id the record holds:
// the inline one's, or rateLimitID when nothing is inline. An inline rate limit without an id takes
// rateLimitID, or a new one.
func writeInlineRateLimit(ctx context.Context, store configstore.ConfigStore, tx *gorm.DB, rateLimitID *string, inline *configstoreTables.TableRateLimit) (*string, error) {
	if inline == nil {
		return rateLimitID, nil
	}
	row := *inline
	if row.ID == "" {
		if rateLimitID != nil && *rateLimitID != "" {
			row.ID = *rateLimitID
		} else {
			row.ID = uuid.NewString()
		}
	}
	var count int64
	if err := tx.Model(&configstoreTables.TableRateLimit{}).Where("id = ?", row.ID).Count(&count).Error; err != nil {
		return nil, err
	}
	if count > 0 {
		if err := store.UpdateRateLimit(ctx, &row, tx); err != nil {
			return nil, err
		}
	} else if err := store.CreateRateLimit(ctx, &row, tx); err != nil {
		return nil, err
	}
	return &row.ID, nil
}

// setRateLimitOwner makes a record the holder of the rate limit rateLimitID names, and lets go of any
// other rate limit it held; nil leaves it holding none.
func setRateLimitOwner(tx *gorm.DB, ownerType, ownerID string, rateLimitID *string) error {
	release := tx.Model(&configstoreTables.TableRateLimit{}).Where("owner_type = ? AND owner_id = ?", ownerType, ownerID)
	if rateLimitID != nil && *rateLimitID != "" {
		release = release.Where("id <> ?", *rateLimitID)
	}
	if err := release.UpdateColumns(map[string]any{"owner_type": nil, "owner_id": nil}).Error; err != nil {
		return err
	}
	if rateLimitID == nil || *rateLimitID == "" {
		return nil
	}
	return tx.Model(&configstoreTables.TableRateLimit{}).Where("id = ?", *rateLimitID).
		UpdateColumns(map[string]any{"owner_type": ownerType, "owner_id": ownerID}).Error
}

// orgSnapshotFromConfigs builds the records and links the in-memory store loads from the config-shaped
// teams and customers, for a deployment without a config store.
func orgSnapshotFromConfigs(gov *configstore.GovernanceConfig) {
	if gov == nil {
		return
	}
	rateLimits := map[string]*configstoreTables.TableRateLimit{}
	for i := range gov.RateLimits {
		rateLimits[gov.RateLimits[i].ID] = &gov.RateLimits[i]
	}
	var records []configstoreTables.TableEntity
	var links []configstoreTables.TableEntityLink
	for _, c := range gov.Customers {
		record := configstoreTables.TableEntity{EntityType: schemas.EntityTypeCustomer, ID: c.ID, Name: c.Name, CalendarAligned: c.CalendarAligned, Budgets: c.Budgets}
		if c.RateLimitID != nil {
			record.RateLimit = rateLimits[*c.RateLimitID]
		}
		records = append(records, record)
	}
	for _, t := range gov.Teams {
		record := configstoreTables.TableEntity{EntityType: schemas.EntityTypeTeam, ID: t.ID, Name: t.Name, CalendarAligned: t.CalendarAligned, DisableContentLogging: t.DisableContentLogging, Budgets: t.Budgets}
		if t.RateLimitID != nil {
			record.RateLimit = rateLimits[*t.RateLimitID]
		}
		records = append(records, record)
		if t.CustomerID != nil && *t.CustomerID != "" {
			links = append(links, configstoreTables.TableEntityLink{ChildType: schemas.EntityTypeTeam, ChildID: t.ID,
				ParentType: schemas.EntityTypeCustomer, ParentID: *t.CustomerID, IsPrimary: true})
		}
	}
	// Budgets declared in governance.budgets that name a record as owner join its list.
	for i := range gov.Budgets {
		b := gov.Budgets[i]
		if b.OwnerType == nil || b.OwnerID == nil {
			continue
		}
		for j := range records {
			if records[j].EntityType == *b.OwnerType && records[j].ID == *b.OwnerID {
				records[j].Budgets = append(records[j].Budgets, b)
			}
		}
	}
	gov.Entities, gov.EntityLinks = records, links
}
