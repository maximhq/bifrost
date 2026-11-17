package tables

import (
	"sync/atomic"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// The entity tables are the organization's source of truth once the entity cutover has run. Until
// the per-kind routes and the queries that join the per-kind tables are retired, every write to a
// team or a customer row is mirrored into its entity record and links in the same transaction, so
// both views agree. The mirror stays off until the cutover has copied the rows, because a migration
// that writes teams before then would otherwise race the copy.
var entitySyncEnabled atomic.Bool

// EnableEntitySync turns on mirroring of per-kind organization rows into the entity tables. Called
// once the entity cutover has been applied.
func EnableEntitySync() { entitySyncEnabled.Store(true) }

// EntitySyncEnabled reports whether per-kind writes are mirrored into the entity tables.
func EntitySyncEnabled() bool { return entitySyncEnabled.Load() }

// SyncEntityRecord upserts the entity record mirroring a per-kind row. Enterprise kinds use it too.
func SyncEntityRecord(tx *gorm.DB, record *TableEntity) error {
	if !EntitySyncEnabled() {
		return nil
	}
	if record.UpdatedAt.IsZero() {
		record.UpdatedAt = time.Now()
	}
	if record.CreatedAt.IsZero() {
		record.CreatedAt = record.UpdatedAt
	}
	return tx.Session(&gorm.Session{SkipHooks: false, NewDB: true}).Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "entity_type"}, {Name: "id"}},
		DoUpdates: clause.AssignmentColumns([]string{
			"name", "source_id", "calendar_aligned", "profile", "config", "claims", "config_hash", "updated_at",
		}),
	}).Create(record).Error
}

// DeleteEntityRecord removes the entity record mirroring a deleted per-kind row, and its links.
func DeleteEntityRecord(tx *gorm.DB, entityType, id string) error {
	if !EntitySyncEnabled() {
		return nil
	}
	db := tx.Session(&gorm.Session{NewDB: true})
	if err := db.Where("(child_type = ? AND child_id = ?) OR (parent_type = ? AND parent_id = ?)", entityType, id, entityType, id).
		Delete(&TableEntityLink{}).Error; err != nil {
		return err
	}
	return db.Where("entity_type = ? AND id = ?", entityType, id).Delete(&TableEntity{}).Error
}

// SyncPrimaryParent makes parentID the child's primary parent of parentType, as a per-kind column such
// as a team's customer says. An empty parentID removes the primary link the column made.
func SyncPrimaryParent(tx *gorm.DB, childType, childID, parentType, parentID string) error {
	if !EntitySyncEnabled() {
		return nil
	}
	db := tx.Session(&gorm.Session{NewDB: true})
	if err := db.Where("child_type = ? AND child_id = ? AND parent_type = ? AND is_primary AND parent_id <> ?", childType, childID, parentType, parentID).
		Delete(&TableEntityLink{}).Error; err != nil {
		return err
	}
	if parentID == "" {
		return nil
	}
	return db.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "child_type"}, {Name: "child_id"}, {Name: "parent_type"}, {Name: "parent_id"}},
		DoUpdates: clause.Assignments(map[string]any{"is_primary": true}),
	}).Create(&TableEntityLink{
		ChildType: childType, ChildID: childID, ParentType: parentType, ParentID: parentID,
		IsPrimary: true, Source: EntityLinkSourceManual, CreatedAt: time.Now(),
	}).Error
}

// AfterSave mirrors the team into its entity record and its customer column into its primary link.
func (t *TableTeam) AfterSave(tx *gorm.DB) error {
	if !EntitySyncEnabled() {
		return nil
	}
	if err := SyncEntityRecord(tx, &TableEntity{
		EntityType: EntityTypeTeam, ID: t.ID, Name: t.Name, SourceID: t.SourceID, CalendarAligned: t.CalendarAligned,
		Profile: t.Profile, Config: t.Config, Claims: t.Claims, ConfigHash: t.ConfigHash, CreatedAt: t.CreatedAt, UpdatedAt: t.UpdatedAt,
	}); err != nil {
		return err
	}
	if sync := teamCustomerLinkSync.Load(); sync != nil {
		return (*sync)(tx, t.ID)
	}
	customerID := ""
	if t.CustomerID != nil {
		customerID = *t.CustomerID
	}
	return SyncPrimaryParent(tx, EntityTypeTeam, t.ID, EntityTypeCustomer, customerID)
}

// teamCustomerLinkSync, when set, rewrites a team's customer links after the team is saved, for a
// deployment that also links teams to customers outside the team's own column.
var teamCustomerLinkSync atomic.Pointer[func(tx *gorm.DB, teamID string) error]

// SetTeamCustomerLinkSync replaces how a saved team's customer links are rewritten. By default the
// team's customer column is its only customer link.
func SetTeamCustomerLinkSync(sync func(tx *gorm.DB, teamID string) error) {
	teamCustomerLinkSync.Store(&sync)
}

// AfterDelete removes the team's entity record and links.
func (t *TableTeam) AfterDelete(tx *gorm.DB) error {
	if t.ID == "" {
		return nil
	}
	return DeleteEntityRecord(tx, EntityTypeTeam, t.ID)
}

// AfterSave mirrors the customer into its entity record.
func (c *TableCustomer) AfterSave(tx *gorm.DB) error {
	return SyncEntityRecord(tx, &TableEntity{
		EntityType: EntityTypeCustomer, ID: c.ID, Name: c.Name, CalendarAligned: c.CalendarAligned,
		ConfigHash: c.ConfigHash, CreatedAt: c.CreatedAt, UpdatedAt: c.UpdatedAt,
	})
}

// AfterDelete removes the customer's entity record and links.
func (c *TableCustomer) AfterDelete(tx *gorm.DB) error {
	if c.ID == "" {
		return nil
	}
	return DeleteEntityRecord(tx, EntityTypeCustomer, c.ID)
}

// ownerFromColumns returns the owner the per-kind columns name, as the owner pair records it.
func ownerFromColumns(columns ...struct {
	ownerType string
	id        *string
}) (*string, *string) {
	for _, c := range columns {
		if c.id != nil && *c.id != "" {
			return new(c.ownerType), new(*c.id)
		}
	}
	return nil, nil
}

// ownerColumn pairs an owner kind with the column naming it.
func ownerColumn(ownerType string, id *string) struct {
	ownerType string
	id        *string
} {
	return struct {
		ownerType string
		id        *string
	}{ownerType, id}
}
