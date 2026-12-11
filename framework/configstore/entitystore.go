package configstore

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/maximhq/bifrost/framework/configstore/tables"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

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
}

// EntityLinksQueryParams filters entity links. Empty fields match anything.
type EntityLinksQueryParams struct {
	ChildType  string
	ChildID    string
	ParentType string
	ParentID   string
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
	err := q.Find(&entities).Error
	return entities, total, err
}

// GetEntity returns one record, or ErrNotFound.
func (s *RDBConfigStore) GetEntity(ctx context.Context, entityType, id string, tx ...*gorm.DB) (*tables.TableEntity, error) {
	return s.firstEntity(ctx, "entity_type = ? AND id = ?", []any{entityType, id}, tx...)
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
	if err := s.txOrDB(ctx, tx...).Where(where, args...).First(&entity).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return &entity, nil
}

// CreateEntity creates a record. Its type must exist.
func (s *RDBConfigStore) CreateEntity(ctx context.Context, entity *tables.TableEntity, tx ...*gorm.DB) error {
	db := s.txOrDB(ctx, tx...)
	if _, err := s.GetEntityType(ctx, entity.EntityType, db); err != nil {
		if errors.Is(err, ErrNotFound) {
			return fmt.Errorf("unknown entity type %q", entity.EntityType)
		}
		return err
	}
	return db.Create(entity).Error
}

// UpdateEntity saves a record's fields.
func (s *RDBConfigStore) UpdateEntity(ctx context.Context, entity *tables.TableEntity, tx ...*gorm.DB) error {
	return s.txOrDB(ctx, tx...).Save(entity).Error
}

// DeleteEntity deletes a record, its links in both directions, and what registered cleaners remove,
// in one transaction.
func (s *RDBConfigStore) DeleteEntity(ctx context.Context, entityType, id string, tx ...*gorm.DB) error {
	run := func(db *gorm.DB) error {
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
			return fmt.Errorf("%s records cannot be linked into %s records", link.ChildType, link.ParentType)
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

// DeleteEntityLink removes one link.
func (s *RDBConfigStore) DeleteEntityLink(ctx context.Context, childType, childID, parentType, parentID string, tx ...*gorm.DB) error {
	return s.txOrDB(ctx, tx...).
		Where("child_type = ? AND child_id = ? AND parent_type = ? AND parent_id = ?", childType, childID, parentType, parentID).
		Delete(&tables.TableEntityLink{}).Error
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
