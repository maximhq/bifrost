package configstore

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/queryscope"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// ErrUnknownEntityType is returned when a record names a type that does not exist.
var ErrUnknownEntityType = errors.New("unknown entity type")

// ErrInvalidEntityLink is returned when a link places a record in a parent whose type cannot hold it.
var ErrInvalidEntityLink = errors.New("invalid entity link")

// EntitiesQueryParams filters and pages a list of entity records.
type EntitiesQueryParams struct {
	EntityType string
	// Search matches the record name, case-insensitively.
	Search string
	// IDs restricts the list to these record ids.
	IDs []string
	// ParentType and ParentID restrict the list to records linked directly into that parent.
	ParentType string
	ParentID   string
	Limit      int
	Offset     int
	// WithLimits loads the budgets and rate limit each record holds; WithCounts its key count.
	WithLimits bool
	WithCounts bool
}

// EntityLinksQueryParams filters entity links. Empty fields match anything.
type EntityLinksQueryParams struct {
	ChildType  string
	ChildID    string
	ParentType string
	ParentID   string
	// ChildIDs and ParentIDs restrict to links of any of these children or parents.
	ChildIDs  []string
	ParentIDs []string
}

// EntityCleaner removes what refers to a record before the record itself is deleted. Packages that
// keep rows keyed by an entity record register one, so DeleteEntity leaves nothing pointing at it.
type EntityCleaner func(ctx context.Context, tx *gorm.DB, entityType, id string) error

var (
	entityCleanersMu sync.RWMutex
	entityCleaners   []EntityCleaner
)

// RegisterEntityCleaner adds a cleaner DeleteEntity runs inside its transaction.
func RegisterEntityCleaner(cleaner EntityCleaner) {
	entityCleanersMu.Lock()
	defer entityCleanersMu.Unlock()
	entityCleaners = append(entityCleaners, cleaner)
}

// GetEntityTypes returns every entity type, in display order.
func (s *RDBConfigStore) GetEntityTypes(ctx context.Context, tx ...*gorm.DB) ([]tables.TableEntityType, error) {
	var types []tables.TableEntityType
	err := s.txOrDB(ctx, tx...).Order("display_order ASC, slug ASC").Find(&types).Error
	return types, err
}

// GetEntityType returns one entity type, or ErrNotFound.
func (s *RDBConfigStore) GetEntityType(ctx context.Context, slug string, tx ...*gorm.DB) (*tables.TableEntityType, error) {
	var entityType tables.TableEntityType
	if err := s.txOrDB(ctx, tx...).First(&entityType, "slug = ?", slug).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return &entityType, nil
}

// UpsertEntityType creates an entity type or replaces an existing one with the same slug.
func (s *RDBConfigStore) UpsertEntityType(ctx context.Context, entityType *tables.TableEntityType, tx ...*gorm.DB) error {
	return s.txOrDB(ctx, tx...).Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "slug"}},
		UpdateAll: true,
	}).Create(entityType).Error
}

// DeleteEntityType deletes an entity type that holds no records. A built-in type cannot be deleted.
func (s *RDBConfigStore) DeleteEntityType(ctx context.Context, slug string, tx ...*gorm.DB) error {
	db := s.txOrDB(ctx, tx...)
	entityType, err := s.GetEntityType(ctx, slug, db)
	if err != nil {
		return err
	}
	if entityType.BuiltIn {
		return fmt.Errorf("entity type %q is built in and cannot be deleted", slug)
	}
	var count int64
	if err := db.Model(&tables.TableEntity{}).Where("entity_type = ?", slug).Count(&count).Error; err != nil {
		return err
	}
	if count > 0 {
		return fmt.Errorf("entity type %q still has %d records", slug, count)
	}
	return db.Delete(&tables.TableEntityType{}, "slug = ?", slug).Error
}

// GetEntities returns one page of records of a type and the total matching.
func (s *RDBConfigStore) GetEntities(ctx context.Context, params EntitiesQueryParams, tx ...*gorm.DB) ([]tables.TableEntity, int64, error) {
	q := s.ScopedDB(ctx, tx...).Model(&tables.TableEntity{})
	if params.EntityType != "" {
		q = q.Where("governance_entities.entity_type = ?", params.EntityType)
	}
	if search := strings.TrimSpace(params.Search); search != "" {
		q = q.Where("LOWER(governance_entities.name) LIKE ?", "%"+strings.ToLower(search)+"%")
	}
	if len(params.IDs) > 0 {
		q = q.Where("governance_entities.id IN ?", params.IDs)
	}
	if params.ParentType != "" && params.ParentID != "" {
		q = q.Where("EXISTS (SELECT 1 FROM governance_entity_links l WHERE l.child_type = governance_entities.entity_type AND l.child_id = governance_entities.id AND l.parent_type = ? AND l.parent_id = ?)",
			params.ParentType, params.ParentID)
	}
	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, 0, err
	}
	q = q.Order("governance_entities.created_at ASC, governance_entities.id ASC")
	if params.Limit > 0 {
		q = q.Limit(params.Limit).Offset(params.Offset)
	}
	var entities []tables.TableEntity
	if err := q.Find(&entities).Error; err != nil {
		return nil, 0, err
	}
	db := s.txOrDB(ctx, tx...)
	if params.WithLimits {
		if err := loadEntityLimits(db, entities); err != nil {
			return nil, 0, err
		}
	}
	if params.WithCounts {
		if err := loadEntityKeyCounts(db, entities); err != nil {
			return nil, 0, err
		}
	}
	return entities, total, nil
}

// loadEntityLimits fills each record's budgets and rate limit, found by their owner pair, and stamps
// the record's calendar alignment on them as the reset path expects.
func loadEntityLimits(db *gorm.DB, entities []tables.TableEntity) error {
	if len(entities) == 0 {
		return nil
	}
	idsByType := map[string][]string{}
	for _, e := range entities {
		idsByType[e.EntityType] = append(idsByType[e.EntityType], e.ID)
	}
	budgets := map[[2]string][]tables.TableBudget{}
	rateLimits := map[[2]string]*tables.TableRateLimit{}
	for entityType, ids := range idsByType {
		for _, chunk := range chunkStrings(ids, 500) {
			var rows []tables.TableBudget
			if err := db.Where("owner_type = ? AND owner_id IN ?", entityType, chunk).Order("id").Find(&rows).Error; err != nil {
				return err
			}
			for _, b := range rows {
				key := [2]string{entityType, *b.OwnerID}
				budgets[key] = append(budgets[key], b)
			}
			var limits []tables.TableRateLimit
			if err := db.Where("owner_type = ? AND owner_id IN ?", entityType, chunk).Order("id").Find(&limits).Error; err != nil {
				return err
			}
			for i := range limits {
				rateLimits[[2]string{entityType, *limits[i].OwnerID}] = &limits[i]
			}
		}
	}
	for i := range entities {
		key := [2]string{entities[i].EntityType, entities[i].ID}
		entities[i].Budgets = budgets[key]
		entities[i].RateLimit = rateLimits[key]
		tables.StampCalendarAlignment(entities[i].CalendarAligned, entities[i].Budgets, entities[i].RateLimit)
	}
	return nil
}

// loadEntityKeyCounts fills how many keys each record owns, with one grouped count per type.
func loadEntityKeyCounts(db *gorm.DB, entities []tables.TableEntity) error {
	idsByType := map[string][]string{}
	for _, e := range entities {
		idsByType[e.EntityType] = append(idsByType[e.EntityType], e.ID)
	}
	counts := map[[2]string]int64{}
	for entityType, ids := range idsByType {
		for _, chunk := range chunkStrings(ids, 500) {
			var rows []struct {
				OwnerID string
				Count   int64
			}
			if err := db.Model(&tables.TableVirtualKey{}).Select("owner_id, COUNT(*) AS count").
				Where("owner_type = ? AND owner_id IN ?", entityType, chunk).Group("owner_id").Scan(&rows).Error; err != nil {
				return err
			}
			for _, r := range rows {
				counts[[2]string{entityType, r.OwnerID}] = r.Count
			}
		}
	}
	for i := range entities {
		entities[i].VirtualKeyCount = counts[[2]string{entities[i].EntityType, entities[i].ID}]
	}
	return nil
}

// chunkStrings splits ids into slices of at most size, keeping IN lists under driver limits.
func chunkStrings(ids []string, size int) [][]string {
	var out [][]string
	for len(ids) > size {
		out = append(out, ids[:size])
		ids = ids[size:]
	}
	if len(ids) > 0 {
		out = append(out, ids)
	}
	return out
}

// GetEntityNames returns the id and name of each record of a type in ids, honouring any QueryScope
// on ctx. An empty ids returns nothing.
func (s *RDBConfigStore) GetEntityNames(ctx context.Context, entityType string, ids []string) ([]tables.TableEntity, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	var rows []tables.TableEntity
	db := s.ScopedDB(ctx)
	err := db.Select("entity_type, id, name").Where("entity_type = ?", entityType).
		Where(queryscope.InStrings(db, "governance_entities.id", ids)).Find(&rows).Error
	return rows, err
}

// AttachVirtualKeyOwners fills each key's Owner with its record's name. Owners that are not records
// (a user) keep their type and id; the build that knows them names them.
func (s *RDBConfigStore) AttachVirtualKeyOwners(ctx context.Context, keys []tables.TableVirtualKey) error {
	idsByType := map[string][]string{}
	for _, vk := range keys {
		if vk.OwnerType != nil && vk.OwnerID != nil {
			idsByType[*vk.OwnerType] = append(idsByType[*vk.OwnerType], *vk.OwnerID)
		}
	}
	names := map[[2]string]string{}
	for entityType, ids := range idsByType {
		for _, chunk := range chunkStrings(ids, 500) {
			var rows []tables.TableEntity
			if err := s.DB().WithContext(ctx).Select("entity_type, id, name").Where("entity_type = ? AND id IN ?", entityType, chunk).Find(&rows).Error; err != nil {
				return err
			}
			for _, r := range rows {
				names[[2]string{r.EntityType, r.ID}] = r.Name
			}
		}
	}
	for i := range keys {
		vk := &keys[i]
		if vk.OwnerType == nil || vk.OwnerID == nil {
			vk.Owner = nil
			continue
		}
		vk.Owner = &tables.VirtualKeyOwner{Type: *vk.OwnerType, ID: *vk.OwnerID, Name: names[[2]string{*vk.OwnerType, *vk.OwnerID}]}
	}
	return nil
}

// isEntityOwnerType reports whether an owner pair names a record rather than a key, a provider or
// model config, or a user.
func isEntityOwnerType(ownerType string) bool {
	switch ownerType {
	case "", "user", "virtual_key", "provider_config", "model_config":
		return false
	}
	return true
}

// lockEntityRow holds a record's row for the rest of tx, so writers deciding what the record holds
// order against each other.
func lockEntityRow(ctx context.Context, txDB *gorm.DB, entityType, id string) error {
	var ids []string
	if err := dbForUpdate(txDB.WithContext(ctx)).Model(&tables.TableEntity{}).
		Where("entity_type = ? AND id = ?", entityType, id).Limit(1).Pluck("id", &ids).Error; err != nil {
		return err
	}
	if len(ids) == 0 {
		return ErrNotFound
	}
	return nil
}

// GetEntity returns one record, or ErrNotFound.
func (s *RDBConfigStore) GetEntity(ctx context.Context, entityType, id string, tx ...*gorm.DB) (*tables.TableEntity, error) {
	entity, err := s.firstEntity(ctx, "entity_type = ? AND id = ?", []any{entityType, id}, tx...)
	if err != nil {
		return nil, err
	}
	records := []tables.TableEntity{*entity}
	if err := loadEntityLimits(s.txOrDB(ctx, tx...), records); err != nil {
		return nil, err
	}
	if err := loadEntityKeyCounts(s.txOrDB(ctx, tx...), records); err != nil {
		return nil, err
	}
	return &records[0], nil
}

// GetEntityByName returns the record of a type with a name, or ErrNotFound.
func (s *RDBConfigStore) GetEntityByName(ctx context.Context, entityType, name string, tx ...*gorm.DB) (*tables.TableEntity, error) {
	return s.firstEntity(ctx, "entity_type = ? AND name = ?", []any{entityType, name}, tx...)
}

// GetEntityBySourceID returns the record of a type with a source id, or ErrNotFound.
func (s *RDBConfigStore) GetEntityBySourceID(ctx context.Context, entityType, sourceID string, tx ...*gorm.DB) (*tables.TableEntity, error) {
	return s.firstEntity(ctx, "entity_type = ? AND source_id = ?", []any{entityType, strings.TrimSpace(sourceID)}, tx...)
}

// firstEntity loads the first record matching a condition, mapping no row to ErrNotFound.
func (s *RDBConfigStore) firstEntity(ctx context.Context, where string, args []any, tx ...*gorm.DB) (*tables.TableEntity, error) {
	var entity tables.TableEntity
	if err := s.ScopedDB(ctx, tx...).Where(where, args...).First(&entity).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return &entity, nil
}

// CreateEntity creates a record. Its type must exist (ErrUnknownEntityType), and a record already
// stored under the same type and ID is ErrAlreadyExists.
func (s *RDBConfigStore) CreateEntity(ctx context.Context, entity *tables.TableEntity, tx ...*gorm.DB) error {
	db := s.txOrDB(ctx, tx...)
	if _, err := s.GetEntityType(ctx, entity.EntityType, db); err != nil {
		if errors.Is(err, ErrNotFound) {
			return fmt.Errorf("%w %q", ErrUnknownEntityType, entity.EntityType)
		}
		return err
	}
	return s.parseGormError(db.Create(entity).Error)
}

// UpdateEntity saves a record's fields, keeping the stored created_at. A name another record of the
// type holds is ErrAlreadyExists.
func (s *RDBConfigStore) UpdateEntity(ctx context.Context, entity *tables.TableEntity, tx ...*gorm.DB) error {
	db := s.txOrDB(ctx, tx...)
	// Save writes every column, so a row the caller built itself would zero created_at.
	var existing tables.TableEntity
	err := db.Select("created_at").First(&existing, "entity_type = ? AND id = ?", entity.EntityType, entity.ID).Error
	if err == nil {
		entity.CreatedAt = existing.CreatedAt
	} else if !errors.Is(err, gorm.ErrRecordNotFound) {
		return err
	}
	return s.parseGormError(db.Save(entity).Error)
}

// DeleteEntity deletes a record, its links in both directions, and what registered cleaners remove,
// in one transaction.
func (s *RDBConfigStore) DeleteEntity(ctx context.Context, entityType, id string, tx ...*gorm.DB) error {
	run := func(db *gorm.DB) error {
		// The record before what it owns, the order the config.json sync locks them in.
		if err := lockEntityRow(ctx, db, entityType, id); err != nil {
			return err
		}
		entityCleanersMu.RLock()
		cleaners := slices.Clone(entityCleaners)
		entityCleanersMu.RUnlock()
		for _, cleaner := range cleaners {
			if err := cleaner(ctx, db, entityType, id); err != nil {
				return err
			}
		}
		if err := db.Where("(child_type = ? AND child_id = ?) OR (parent_type = ? AND parent_id = ?)", entityType, id, entityType, id).
			Delete(&tables.TableEntityLink{}).Error; err != nil {
			return err
		}
		// Keys it owned lose their owner, and its budgets and rate limit go with it. Rows of a type
		// with an owner column are cleaned up by that type's own delete; this covers the owner pair.
		if err := db.Model(&tables.TableVirtualKey{}).Where("owner_type = ? AND owner_id = ?", entityType, id).
			UpdateColumns(map[string]any{"owner_type": nil, "owner_id": nil}).Error; err != nil {
			return err
		}
		if err := db.Where("owner_type = ? AND owner_id = ?", entityType, id).Delete(&tables.TableBudget{}).Error; err != nil {
			return err
		}
		if err := db.Where("owner_type = ? AND owner_id = ?", entityType, id).Delete(&tables.TableRateLimit{}).Error; err != nil {
			return err
		}
		res := db.Where("entity_type = ? AND id = ?", entityType, id).Delete(&tables.TableEntity{})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return ErrNotFound
		}
		return nil
	}
	if len(tx) > 0 && tx[0] != nil {
		return run(tx[0].WithContext(ctx))
	}
	return s.DB().WithContext(ctx).Transaction(run)
}

// GetEntityLinks returns the links matching params, primary first.
func (s *RDBConfigStore) GetEntityLinks(ctx context.Context, params EntityLinksQueryParams, tx ...*gorm.DB) ([]tables.TableEntityLink, error) {
	q := s.txOrDB(ctx, tx...).Model(&tables.TableEntityLink{})
	for column, value := range map[string]string{"child_type": params.ChildType, "child_id": params.ChildID, "parent_type": params.ParentType, "parent_id": params.ParentID} {
		if value != "" {
			q = q.Where(column+" = ?", value)
		}
	}
	if len(params.ChildIDs) > 0 {
		q = q.Where("child_id IN ?", params.ChildIDs)
	}
	if len(params.ParentIDs) > 0 {
		q = q.Where("parent_id IN ?", params.ParentIDs)
	}
	var links []tables.TableEntityLink
	err := q.Order("is_primary DESC, id ASC").Find(&links).Error
	return links, err
}

// UpsertEntityLink places a child record inside a parent. The parent's type must contain the child's
// type. A link marked primary demotes the child's other primary parent of the same type; a child's
// first parent of a type is primary when none is marked.
func (s *RDBConfigStore) UpsertEntityLink(ctx context.Context, link *tables.TableEntityLink, tx ...*gorm.DB) error {
	run := func(db *gorm.DB) error {
		parentType, err := s.GetEntityType(ctx, link.ParentType, db)
		if err != nil {
			return fmt.Errorf("parent type %q: %w", link.ParentType, err)
		}
		if !slices.Contains(parentType.ParsedMemberTypes, link.ChildType) {
			return fmt.Errorf("%w: %s records cannot be linked into %s records", ErrInvalidEntityLink, link.ChildType, link.ParentType)
		}
		var siblings []tables.TableEntityLink
		if err := db.Where("child_type = ? AND child_id = ? AND parent_type = ?", link.ChildType, link.ChildID, link.ParentType).Find(&siblings).Error; err != nil {
			return err
		}
		if !link.IsPrimary && !slices.ContainsFunc(siblings, func(l tables.TableEntityLink) bool { return l.IsPrimary && l.ParentID != link.ParentID }) {
			link.IsPrimary = true
		}
		if link.IsPrimary {
			if err := db.Model(&tables.TableEntityLink{}).
				Where("child_type = ? AND child_id = ? AND parent_type = ? AND parent_id <> ?", link.ChildType, link.ChildID, link.ParentType, link.ParentID).
				Update("is_primary", false).Error; err != nil {
				return err
			}
		}
		if link.Source == "" {
			link.Source = tables.EntityLinkSourceManual
		}
		return db.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "child_type"}, {Name: "child_id"}, {Name: "parent_type"}, {Name: "parent_id"}},
			DoUpdates: clause.AssignmentColumns([]string{"is_primary", "source"}),
		}).Create(link).Error
	}
	if len(tx) > 0 && tx[0] != nil {
		return run(tx[0].WithContext(ctx))
	}
	return s.DB().WithContext(ctx).Transaction(run)
}

// DeleteEntityLink removes one link. A link that does not exist is ErrNotFound.
func (s *RDBConfigStore) DeleteEntityLink(ctx context.Context, childType, childID, parentType, parentID string, tx ...*gorm.DB) error {
	result := s.txOrDB(ctx, tx...).
		Where("child_type = ? AND child_id = ? AND parent_type = ? AND parent_id = ?", childType, childID, parentType, parentID).
		Delete(&tables.TableEntityLink{})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}

// txOrDB returns the caller's transaction when one is passed, otherwise the store's database, bound
// to ctx. Entity writes and internal lookups go through it; caller-facing reads that must respect row
// visibility use ScopedDB instead.
func (s *RDBConfigStore) txOrDB(ctx context.Context, tx ...*gorm.DB) *gorm.DB {
	if len(tx) > 0 && tx[0] != nil {
		return tx[0].WithContext(ctx)
	}
	return s.DB().WithContext(ctx)
}
