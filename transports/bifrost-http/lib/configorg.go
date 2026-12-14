package lib

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/entitygraph"
	"gorm.io/gorm"
)

// config.json declares the organization in governance.entity_types and governance.entities, and a
// key names its owner with owner {type, id}. These helpers validate those declarations and turn them
// into what is stored: entity types, records, links, and owner pairs.

// EntityTypeEnsurer registers a built-in entity type a build ships, when it is missing, inside tx.
type EntityTypeEnsurer func(ctx context.Context, tx *gorm.DB) error

var (
	entityTypeEnsurersMu sync.RWMutex
	entityTypeEnsurers   = map[string]EntityTypeEnsurer{}
)

// RegisterEntityTypeEnsurer tells the config.json sync how to register a built-in type beyond team and
// customer, so a file declaring records of that type brings the type back after it was deleted, as
// it does for teams and customers. Register before LoadConfig.
func RegisterEntityTypeEnsurer(slug string, ensure EntityTypeEnsurer) {
	entityTypeEnsurersMu.Lock()
	defer entityTypeEnsurersMu.Unlock()
	entityTypeEnsurers[slug] = ensure
}

// ensureRecordType registers the record's type when it is a built-in type that is missing. A type
// that is neither built in nor registered must already exist, or be declared in entity_types.
func ensureRecordType(ctx context.Context, tx *gorm.DB, entityType string) error {
	switch entityType {
	case schemas.EntityTypeTeam, schemas.EntityTypeCustomer:
		return configstoreTables.EnsureBuiltInEntityTypes(tx.WithContext(ctx), entityType)
	}
	entityTypeEnsurersMu.RLock()
	ensure := entityTypeEnsurers[entityType]
	entityTypeEnsurersMu.RUnlock()
	if ensure == nil {
		return nil
	}
	return ensure(ctx, tx.WithContext(ctx))
}

// translateConfigOwners turns the owner {type, id} of config.json keys into the owner pair the store
// keeps, and gives a record that names no rate limit the governance.rate_limits row naming it as owner,
// in place, so every mode loads the same holder.
func translateConfigOwners(gov *configstore.GovernanceConfig) {
	if gov == nil {
		return
	}
	for i := range gov.VirtualKeys {
		vk := &gov.VirtualKeys[i]
		if vk.Owner != nil && vk.Owner.Type != "" && vk.Owner.ID != "" {
			ownerType, ownerID := vk.Owner.Type, vk.Owner.ID
			vk.OwnerType, vk.OwnerID = &ownerType, &ownerID
		}
		vk.Owner = nil
	}
	ownedRateLimit := map[string]string{}
	for _, rl := range gov.RateLimits {
		if rl.OwnerType != nil && rl.OwnerID != nil && rl.ID != "" {
			key := *rl.OwnerType + ":" + *rl.OwnerID
			if _, taken := ownedRateLimit[key]; !taken {
				ownedRateLimit[key] = rl.ID
			}
		}
	}
	for i := range gov.Entities {
		e := &gov.Entities[i]
		if e.RateLimitRef() != nil {
			continue
		}
		if id, ok := ownedRateLimit[e.Key()]; ok {
			e.RateLimitID = &id
		}
	}
}

// validateEntityConfigs drops, with a warning, the declarations config.json cannot apply: a type
// without a slug or attachment, a record without a type or name, a record declared twice, and a parent
// without a type or id. An inline budget belongs to one record: a budget id two records declare stays
// with the first, in file order.
func validateEntityConfigs(gov *configstore.GovernanceConfig, warn func(string, ...any)) {
	if gov == nil {
		return
	}
	types := gov.EntityTypes[:0]
	seenTypes := map[string]bool{}
	for _, t := range gov.EntityTypes {
		switch {
		case configstoreTables.ValidateEntityTypeSlug(t.Slug) != nil:
			warn("config.json declares entity type %q, which is not a valid slug: skipped", t.Slug)
		case t.Attachment != configstoreTables.EntityAttachmentUsers && t.Attachment != configstoreTables.EntityAttachmentEntities:
			warn("config.json declares entity type %q with attachment %q; it must be users or entities: skipped", t.Slug, t.Attachment)
		case t.Attachment == configstoreTables.EntityAttachmentUsers && len(t.MemberTypes) > 0:
			warn("config.json declares entity type %q, which takes users, with member types: skipped", t.Slug)
		case seenTypes[t.Slug]:
			warn("config.json declares entity type %q twice: the second is skipped", t.Slug)
		case t.Name == "":
			warn("config.json declares entity type %q without a name: skipped", t.Slug)
		default:
			seenTypes[t.Slug] = true
			types = append(types, t)
		}
	}
	gov.EntityTypes = types

	records := gov.Entities[:0]
	seenRecords := map[string]bool{}
	budgetHolder := map[string]string{}
	for _, e := range gov.Entities {
		label := e.Type + " " + e.ID
		switch {
		case e.Type == "" || e.Name == "":
			warn("config.json declares a record without a type or name (%q %q): skipped", e.Type, e.ID)
			continue
		case e.ID != "" && seenRecords[e.Key()]:
			warn("config.json declares %s twice: the second is skipped", label)
			continue
		}
		if e.ID != "" {
			seenRecords[e.Key()] = true
		}
		parents := e.Parents[:0]
		for _, p := range e.Parents {
			if p.Type == "" || p.ID == "" {
				warn("config.json declares a parent without a type or id on %s: skipped", label)
				continue
			}
			parents = append(parents, p)
		}
		e.Parents = parents
		budgets := e.Budgets[:0]
		for _, b := range e.Budgets {
			if holder, taken := budgetHolder[b.ID]; taken && b.ID != "" {
				warn("budget %q is declared on both %s and %s; a budget has one owner, so %s keeps it", b.ID, holder, label, holder)
				continue
			}
			if b.ID != "" {
				budgetHolder[b.ID] = label
			}
			budgets = append(budgets, b)
		}
		if e.Budgets != nil {
			e.Budgets = budgets
		}
		records = append(records, e)
	}
	gov.Entities = records
}

// prunedEntityTypes are the types whose records source_of_truth config.json prunes to the file: the
// types the file declares records of, or declares in entity_types. Records of other types, such as
// ones an identity provider created, are left alone.
func prunedEntityTypes(gov *configstore.GovernanceConfig) map[string]bool {
	pruned := map[string]bool{}
	if gov == nil {
		return pruned
	}
	for _, t := range gov.EntityTypes {
		pruned[t.Slug] = true
	}
	for _, e := range gov.Entities {
		pruned[e.Type] = true
	}
	return pruned
}

// recordOwnerOf returns the entity type of the record a budget names as its owner, or "".
func recordOwnerOf(b *configstoreTables.TableBudget) string {
	if b == nil || b.OwnerType == nil || b.OwnerID == nil || *b.OwnerID == "" || !isRecordOwnerType(*b.OwnerType) {
		return ""
	}
	return *b.OwnerType
}

// ownBudget makes a record the owner of a budget about to be written.
func ownBudget(b *configstoreTables.TableBudget, entityType, id string) {
	b.OwnerType, b.OwnerID = &entityType, &id
	b.VirtualKeyID, b.ProviderConfigID, b.ModelConfigID = nil, nil, nil
}

// recordInlineBudgets returns a record's inline budgets owned by the record. One without an id is
// skipped: it could never be matched to its stored row on the next load.
func recordInlineBudgets(record configstore.EntityConfig) []configstoreTables.TableBudget {
	out := make([]configstoreTables.TableBudget, 0, len(record.Budgets))
	for _, b := range record.Budgets {
		if b.ID == "" {
			logger.Warn("config.json declares an inline budget without an id on %s %s: it is skipped", record.Type, record.ID)
			continue
		}
		ownBudget(&b, record.Type, record.ID)
		out = append(out, b)
	}
	return out
}

// deleteDroppedRecordBudgets deletes the budgets a record holds that its declaration no longer names
// and the file does not keep elsewhere (listed in governance.budgets, or inline on another record).
func deleteDroppedRecordBudgets(ctx context.Context, store configstore.ConfigStore, tx *gorm.DB, record configstore.EntityConfig, inline []configstoreTables.TableBudget, listed map[string]bool) error {
	var held []string
	if err := tx.Model(&configstoreTables.TableBudget{}).Where("owner_type = ? AND owner_id = ?", record.Type, record.ID).
		Pluck("id", &held).Error; err != nil {
		return fmt.Errorf("failed to read the budgets of %s %s: %w", record.Type, record.ID, err)
	}
	declared := make(map[string]bool, len(inline))
	for _, b := range inline {
		declared[b.ID] = true
	}
	for _, id := range held {
		if declared[id] || listed[id] {
			continue
		}
		if err := store.DeleteBudget(ctx, id, tx); err != nil && !errors.Is(err, configstore.ErrNotFound) {
			return fmt.Errorf("failed to delete stale budget %s of %s %s: %w", id, record.Type, record.ID, err)
		}
	}
	return nil
}

// saveEntityTypeConfigs writes the entity types config.json declares, creating new ones and updating
// the shape of existing ones; a type keeps its built-in mark and its creation time. A declaration
// that changes a stored type's attachment, drops a member type its links still use, or leaves the
// types inconsistent (a loop, a member type that does not exist) is refused with an error log and
// skipped, since applying it would break records already stored.
func saveEntityTypeConfigs(ctx context.Context, store configstore.ConfigStore, tx *gorm.DB, declared []configstore.EntityTypeConfig) error {
	if len(declared) == 0 {
		return nil
	}
	for _, d := range declared {
		if err := ensureRecordType(ctx, tx, d.Slug); err != nil {
			return fmt.Errorf("failed to register entity type %s: %w", d.Slug, err)
		}
	}
	stored, err := store.GetEntityTypes(ctx, tx)
	if err != nil {
		return fmt.Errorf("failed to read entity types: %w", err)
	}
	now := time.Now()
	next := slices.Clone(stored)
	var changed []configstoreTables.TableEntityType
	// Declarations may name each other as member types in any order, so each pass applies the ones
	// that leave the types consistent, until a pass applies none.
	pending := slices.Clone(declared)
	for len(pending) > 0 {
		var retry []configstore.EntityTypeConfig
		var lastErr error
		for _, d := range pending {
			idx := slices.IndexFunc(next, func(t configstoreTables.TableEntityType) bool { return t.Slug == d.Slug })
			row := configstoreTables.TableEntityType{Slug: d.Slug, CreatedAt: now, DisplayOrder: len(next) * 100}
			if idx >= 0 {
				row = next[idx]
				if row.Attachment != d.Attachment {
					logger.Error("config.json declares entity type %s with attachment %s, but it is stored with %s: the declaration is skipped. Change how a type attaches from the dashboard, which shows what moves.", d.Slug, d.Attachment, row.Attachment)
					continue
				}
				var dropped []string
				for _, m := range row.ParsedMemberTypes {
					if !slices.Contains(d.MemberTypes, m) {
						dropped = append(dropped, m)
					}
				}
				if len(dropped) > 0 {
					var links int64
					if err := tx.Model(&configstoreTables.TableEntityLink{}).Where("parent_type = ? AND child_type IN ?", d.Slug, dropped).Count(&links).Error; err != nil {
						return fmt.Errorf("failed to count the links of entity type %s: %w", d.Slug, err)
					}
					if links > 0 {
						logger.Error("config.json declares entity type %s without member types %v, which %d links still use: the declaration is skipped", d.Slug, dropped, links)
						continue
					}
				}
			}
			row.Name, row.Icon, row.Attachment, row.ParsedMemberTypes = d.Name, d.Icon, d.Attachment, slices.Clone(d.MemberTypes)
			if d.DisplayOrder != nil {
				row.DisplayOrder = *d.DisplayOrder
			}
			row.ConfigHash, row.UpdatedAt = d.ConfigHash, now
			trial := slices.Clone(next)
			if idx >= 0 {
				trial[idx] = row
			} else {
				trial = append(trial, row)
			}
			if err := entitygraph.ValidateTypes(entityTypeDefs(trial)); err != nil {
				retry, lastErr = append(retry, d), err
				continue
			}
			next = trial
			changed = append(changed, row)
		}
		if len(retry) == len(pending) {
			for _, d := range retry {
				logger.Error("config.json declares entity type %s in a shape the organization cannot take (%v): the declaration is skipped", d.Slug, lastErr)
			}
			break
		}
		pending = retry
	}
	for i := range changed {
		if err := store.UpsertEntityType(ctx, &changed[i], tx); err != nil {
			return fmt.Errorf("failed to save entity type %s: %w", changed[i].Slug, err)
		}
	}
	return nil
}

// entityTypeDefs reads stored types as the graph library's type definitions.
func entityTypeDefs(types []configstoreTables.TableEntityType) []entitygraph.TypeDef {
	defs := make([]entitygraph.TypeDef, 0, len(types))
	for _, t := range types {
		defs = append(defs, entitygraph.TypeDef{Slug: t.Slug, Attachment: t.Attachment, MemberTypes: t.ParsedMemberTypes, Order: t.DisplayOrder})
	}
	return defs
}

// saveEntityConfig writes a config.json record and the rate limit it holds. Inline budgets are written
// by the caller once the record exists, and parents once every record exists. It reports whether the
// declaration switches a stored record's calendar alignment on.
func saveEntityConfig(ctx context.Context, store configstore.ConfigStore, tx *gorm.DB, e configstore.EntityConfig) (bool, error) {
	// The type may have been deleted; declaring a record of a built-in type brings it back.
	if err := ensureRecordType(ctx, tx, e.Type); err != nil {
		return false, err
	}
	record := &configstoreTables.TableEntity{EntityType: e.Type, ID: e.ID, Name: e.Name, SourceID: e.SourceID,
		CalendarAligned: e.CalendarAligned, ParsedProfile: e.ParsedProfile, ParsedConfig: e.ParsedConfig,
		ParsedClaims: e.ParsedClaims, DisableContentLogging: e.DisableContentLogging, ConfigHash: e.ConfigHash}
	adopt, err := saveRecord(ctx, store, tx, record)
	if err != nil {
		return false, err
	}
	rateLimitID, err := writeInlineRateLimit(ctx, store, tx, e.RateLimitID, e.RateLimit)
	if err != nil {
		return false, err
	}
	return adopt, setRateLimitOwner(tx, e.Type, e.ID, rateLimitID)
}

// saveRecord creates a record, or updates the stored one keeping when it was created and who created
// it. It reports whether the update switches the record's calendar alignment on.
func saveRecord(ctx context.Context, store configstore.ConfigStore, tx *gorm.DB, record *configstoreTables.TableEntity) (bool, error) {
	now := time.Now()
	record.UpdatedAt = now
	existing, err := store.GetEntity(ctx, record.EntityType, record.ID, tx)
	switch {
	case errors.Is(err, configstore.ErrNotFound):
		record.CreatedAt = now
		return false, store.CreateEntity(ctx, record, tx)
	case err != nil:
		return false, err
	}
	record.CreatedAt, record.CreatedByUserID = existing.CreatedAt, existing.CreatedByUserID
	return !existing.CalendarAligned && record.CalendarAligned, store.UpdateEntity(ctx, record, tx)
}

// setRecordParents makes the record's declared parents its links. A declared primary parent replaces
// the record's primary link of that type; a stored primary link no declaration names is removed, so
// a record whose file entry drops its parent leaves it. Other links of the record (secondary ones, and
// ones an identity sync made) are left alone.
func setRecordParents(ctx context.Context, store configstore.ConfigStore, tx *gorm.DB, e configstore.EntityConfig) error {
	links, err := store.GetEntityLinks(ctx, configstore.EntityLinksQueryParams{ChildType: e.Type, ChildID: e.ID}, tx)
	if err != nil {
		return err
	}
	declared := func(parentType, parentID string) bool {
		return slices.ContainsFunc(e.Parents, func(p configstore.EntityParentConfig) bool { return p.Type == parentType && p.ID == parentID })
	}
	for _, l := range links {
		if l.IsPrimary && l.Source == configstoreTables.EntityLinkSourceManual && !declared(l.ParentType, l.ParentID) {
			if err := store.DeleteEntityLink(ctx, e.Type, e.ID, l.ParentType, l.ParentID, tx); err != nil && !errors.Is(err, configstore.ErrNotFound) {
				return err
			}
		}
	}
	// Secondary parents first, so a type's primary parent is marked last and wins.
	ordered := slices.Clone(e.Parents)
	slices.SortStableFunc(ordered, func(a, b configstore.EntityParentConfig) int {
		switch {
		case a.Primary == b.Primary:
			return 0
		case b.Primary:
			return -1
		default:
			return 1
		}
	})
	for _, p := range ordered {
		if err := store.UpsertEntityLink(ctx, &configstoreTables.TableEntityLink{
			ChildType: e.Type, ChildID: e.ID, ParentType: p.Type, ParentID: p.ID,
			IsPrimary: p.Primary, Source: configstoreTables.EntityLinkSourceManual, CreatedAt: time.Now(),
		}, tx); err != nil {
			return fmt.Errorf("parent %s %s: %w", p.Type, p.ID, err)
		}
	}
	return nil
}

// adoptRecordCalendarAlignment keeps the spend in a record's open windows when its calendar alignment
// is switched on. An aligned window is due whenever its calendar boundary is later than its last
// reset, so a window that opened on a rolling schedule before the current boundary would be reset on
// the next sweep and its usage cleared. Moving each window's last reset onto the boundary keeps the
// window current and its usage intact until the next real boundary.
func adoptRecordCalendarAlignment(ctx context.Context, store configstore.ConfigStore, tx *gorm.DB, entityType, id string, now time.Time) error {
	var budgets []configstoreTables.TableBudget
	if err := tx.WithContext(ctx).Where("owner_type = ? AND owner_id = ?", entityType, id).Find(&budgets).Error; err != nil {
		return fmt.Errorf("failed to read the budgets of %s %s: %w", entityType, id, err)
	}
	for i := range budgets {
		budget := &budgets[i]
		budget.IsCalendarAligned = true
		if !budget.AdoptCalendarAlignment(now) {
			continue
		}
		if err := tx.WithContext(ctx).Model(&configstoreTables.TableBudget{}).Where("id = ?", budget.ID).
			UpdateColumn("last_reset", budget.LastReset).Error; err != nil {
			return fmt.Errorf("failed to keep the open window of budget %s of %s %s: %w", budget.ID, entityType, id, err)
		}
	}
	var rateLimits []configstoreTables.TableRateLimit
	if err := tx.WithContext(ctx).Where("owner_type = ? AND owner_id = ?", entityType, id).Find(&rateLimits).Error; err != nil {
		return fmt.Errorf("failed to read the rate limit of %s %s: %w", entityType, id, err)
	}
	for i := range rateLimits {
		rateLimit := &rateLimits[i]
		rateLimit.IsCalendarAligned = true
		if !rateLimit.AdoptCalendarAlignment(now) {
			continue
		}
		if err := tx.WithContext(ctx).Model(&configstoreTables.TableRateLimit{}).Where("id = ?", rateLimit.ID).
			UpdateColumns(map[string]any{"token_last_reset": rateLimit.TokenLastReset, "request_last_reset": rateLimit.RequestLastReset}).Error; err != nil {
			return fmt.Errorf("failed to keep the open windows of rate limit %s of %s %s: %w", rateLimit.ID, entityType, id, err)
		}
	}
	return nil
}

// writeInlineRateLimit saves a rate limit config.json declares inline on a record, creating the row or
// updating its settings (usage stays with the row), and returns the id the record holds: the inline
// one's, or rateLimitID when nothing is inline. An inline rate limit without an id takes rateLimitID,
// or a new one.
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

// orgSnapshotFromConfigs builds the records and links the live store loads from the config-shaped
// records, for a deployment without a config store.
func orgSnapshotFromConfigs(gov *configstore.GovernanceConfig) {
	if gov == nil {
		return
	}
	rateLimits := map[string]*configstoreTables.TableRateLimit{}
	for i := range gov.RateLimits {
		rateLimits[gov.RateLimits[i].ID] = &gov.RateLimits[i]
	}
	records := make([]configstoreTables.TableEntity, 0, len(gov.Entities))
	var links []configstoreTables.TableEntityLink
	for _, e := range gov.Entities {
		record := configstoreTables.TableEntity{EntityType: e.Type, ID: e.ID, Name: e.Name, CalendarAligned: e.CalendarAligned,
			DisableContentLogging: e.DisableContentLogging, Budgets: e.Budgets}
		switch {
		case e.RateLimit != nil:
			record.RateLimit = e.RateLimit
		case e.RateLimitID != nil:
			record.RateLimit = rateLimits[*e.RateLimitID]
		}
		records = append(records, record)
		for _, p := range e.Parents {
			links = append(links, configstoreTables.TableEntityLink{ChildType: e.Type, ChildID: e.ID,
				ParentType: p.Type, ParentID: p.ID, IsPrimary: p.Primary})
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
	gov.Records, gov.RecordLinks = records, links
}
