package registry

import (
	"context"
	"encoding/json"
	"slices"
	"strconv"
	"strings"

	"github.com/maximhq/bifrost/framework/queryscope"
	"gorm.io/gorm"
)

// EntityType is one kind of group in the organization as the entity graph reads it: its slug, what
// its records contain and where it sits in display order.
type EntityType struct {
	Slug         string
	Name         string
	Attachment   string
	MemberTypes  []string
	BuiltIn      bool
	DisplayOrder int
}

// EntityLink places a child record inside a parent record. Its record ID is the row's NumericID, so
// a List comes back in creation order.
type EntityLink struct {
	ID                   string
	ChildType, ChildID   string
	ParentType, ParentID string
	Primary              bool
}

// EntityTypeSlug is an entity type record's primary key.
func EntityTypeSlug(t *EntityType) string { return t.Slug }

// EntityTypesPage reads up to limit entity types with slugs after the cursor, in slug order.
func EntityTypesPage(ctx context.Context, db *gorm.DB, after string, limit int) ([]*EntityType, string, error) {
	rows, err := readEntityTypes(ctx, db, func(q *gorm.DB) *gorm.DB { return q.Where("slug > ?", after).Order("slug").Limit(limit) })
	if err != nil || len(rows) < limit {
		return rows, "", err
	}
	return rows, rows[len(rows)-1].Slug, nil
}

// EntityTypesBySlug reads the entity types with these slugs; a slug with no row is left out.
func EntityTypesBySlug(ctx context.Context, db *gorm.DB, slugs []string) ([]*EntityType, error) {
	return readEntityTypes(ctx, db, func(q *gorm.DB) *gorm.DB { return q.Where(queryscope.InStrings(q, "slug", slugs)) })
}

// readEntityTypes loads the entity type rows where selects.
func readEntityTypes(ctx context.Context, db *gorm.DB, where func(*gorm.DB) *gorm.DB) ([]*EntityType, error) {
	var rows []struct {
		Slug, Name, Attachment string
		MemberTypes            *string
		BuiltIn                bool
		DisplayOrder           int
	}
	q := db.WithContext(ctx).Table("governance_entity_types").Select("slug, name, attachment, member_types, built_in, display_order")
	if err := where(q).Scan(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]*EntityType, 0, len(rows))
	for _, r := range rows {
		t := &EntityType{Slug: r.Slug, Name: r.Name, Attachment: r.Attachment, BuiltIn: r.BuiltIn, DisplayOrder: r.DisplayOrder}
		if r.MemberTypes != nil && *r.MemberTypes != "" && *r.MemberTypes != "null" {
			if err := json.Unmarshal([]byte(*r.MemberTypes), &t.MemberTypes); err != nil {
				return nil, err
			}
		}
		out = append(out, t)
	}
	return out, nil
}

// EntityLinkID is an entity link record's ID, its row's NumericID.
func EntityLinkID(l *EntityLink) string { return l.ID }

// EntityLinkChildTeam is the team a link places, "" when its child is not a team: a team's refresh
// re-reads its links and its removal removes them.
func EntityLinkChildTeam(l *EntityLink) string {
	if l.ChildType == "team" {
		return l.ChildID
	}
	return ""
}

// EntityLinkParentCustomer is the customer a link places its child in, "" when its parent is not a
// customer: a customer's removal removes the links into it.
func EntityLinkParentCustomer(l *EntityLink) string {
	if l.ParentType == "customer" {
		return l.ParentID
	}
	return ""
}

// EntityLinksPage reads up to limit links with IDs after the cursor, in ID order.
func EntityLinksPage(ctx context.Context, db *gorm.DB, after string, limit int) ([]*EntityLink, string, error) {
	var from uint64
	if after != "" {
		var err error
		if from, err = strconv.ParseUint(after, 10, 64); err != nil {
			return nil, "", err
		}
	}
	rows, err := readEntityLinks(ctx, db, func(q *gorm.DB) *gorm.DB { return q.Where("id > ?", from).Order("id").Limit(limit) })
	if err != nil || len(rows) < limit {
		return rows, "", err
	}
	return rows, rows[len(rows)-1].ID, nil
}

// EntityLinksByID reads the links with these IDs; an ID with no row is left out.
func EntityLinksByID(ctx context.Context, db *gorm.DB, ids []string) ([]*EntityLink, error) {
	rowIDs := make([]uint64, 0, len(ids))
	for _, id := range ids {
		if n, err := strconv.ParseUint(id, 10, 64); err == nil {
			rowIDs = append(rowIDs, n)
		}
	}
	if len(rowIDs) == 0 {
		return nil, nil
	}
	return readEntityLinks(ctx, db, func(q *gorm.DB) *gorm.DB { return q.Where("id IN ?", rowIDs) })
}

// EntityLinksByChildTeams reads the links placing these teams.
func EntityLinksByChildTeams(ctx context.Context, db *gorm.DB, teamIDs []string) ([]*EntityLink, error) {
	return readEntityLinks(ctx, db, func(q *gorm.DB) *gorm.DB {
		return q.Where("child_type = ?", "team").Where(queryscope.InStrings(q, "child_id", teamIDs))
	})
}

// EntityLinksByParentCustomers reads the links into these customers.
func EntityLinksByParentCustomers(ctx context.Context, db *gorm.DB, customerIDs []string) ([]*EntityLink, error) {
	return readEntityLinks(ctx, db, func(q *gorm.DB) *gorm.DB {
		return q.Where("parent_type = ?", "customer").Where(queryscope.InStrings(q, "parent_id", customerIDs))
	})
}

// readEntityLinks loads the link rows where selects.
func readEntityLinks(ctx context.Context, db *gorm.DB, where func(*gorm.DB) *gorm.DB) ([]*EntityLink, error) {
	var rows []struct {
		ID                                       uint
		ChildType, ChildID, ParentType, ParentID string
		IsPrimary                                bool
	}
	q := db.WithContext(ctx).Table("governance_entity_links").Select("id, child_type, child_id, parent_type, parent_id, is_primary")
	if err := where(q).Scan(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]*EntityLink, 0, len(rows))
	for _, r := range rows {
		out = append(out, &EntityLink{ID: NumericID(r.ID), ChildType: r.ChildType, ChildID: r.ChildID, ParentType: r.ParentType, ParentID: r.ParentID, Primary: r.IsPrimary})
	}
	return out, nil
}

// Entity is one record of any entity type as request handling reads it: its name and content-logging
// say, and the budgets and rate limit it holds, found by the owner pair on their rows. Its record ID
// is EntityKey(type, id).
type Entity struct {
	Key                   string
	Type, ID, Name        string
	CalendarAligned       bool
	DisableContentLogging *bool
	RateLimitID           string
	BudgetIDs             []string
}

// EntityKey is the record ID of the entity (entityType, id). A slug cannot hold ':', so the first one
// separates the two.
func EntityKey(entityType, id string) string { return entityType + ":" + id }

// splitEntityKey splits a record ID into its entity type and id; ok is false for one not built by
// EntityKey.
func splitEntityKey(key string) (entityType, id string, ok bool) {
	entityType, id, ok = strings.Cut(key, ":")
	return entityType, id, ok && entityType != "" && id != ""
}

// EntityRecordKey is an entity record's ID.
func EntityRecordKey(e *Entity) string { return e.Key }

// EntitiesPage reads up to limit records with keys after the cursor, in (type, id) order.
func EntitiesPage(ctx context.Context, db *gorm.DB, after string, limit int) ([]*Entity, string, error) {
	rows, err := readEntities(ctx, db, func(q *gorm.DB) *gorm.DB {
		if t, id, ok := splitEntityKey(after); ok {
			q = q.Where("entity_type > ? OR (entity_type = ? AND id > ?)", t, t, id)
		}
		return q.Order("entity_type, id").Limit(limit)
	})
	if err != nil || len(rows) < limit {
		return rows, "", err
	}
	return rows, rows[len(rows)-1].Key, nil
}

// EntitiesByKey reads the records with these keys; a key with no row is left out.
func EntitiesByKey(ctx context.Context, db *gorm.DB, keys []string) ([]*Entity, error) {
	var out []*Entity
	for entityType, ids := range idsByType(keys) {
		rows, err := readEntities(ctx, db, func(q *gorm.DB) *gorm.DB {
			return q.Where("entity_type = ?", entityType).Where(queryscope.InStrings(q, "id", ids))
		})
		if err != nil {
			return nil, err
		}
		out = append(out, rows...)
	}
	return out, nil
}

// idsByType groups record keys by entity type, in key order within a type.
func idsByType(keys []string) map[string][]string {
	byType := map[string][]string{}
	for _, key := range keys {
		if t, id, ok := splitEntityKey(key); ok {
			byType[t] = append(byType[t], id)
		}
	}
	return byType
}

// readEntities loads the record rows where selects, with the IDs of the budgets and rate limit each
// holds through the owner pair.
func readEntities(ctx context.Context, db *gorm.DB, where func(*gorm.DB) *gorm.DB) ([]*Entity, error) {
	var rows []struct {
		EntityType, ID, Name  string
		CalendarAligned       bool
		DisableContentLogging *bool
	}
	q := db.WithContext(ctx).Table("governance_entities").Select("entity_type, id, name, calendar_aligned, disable_content_logging")
	if err := where(q).Scan(&rows).Error; err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}
	ids := map[string][]string{}
	for _, r := range rows {
		ids[r.EntityType] = append(ids[r.EntityType], r.ID)
	}
	budgets := map[string][]string{}
	rateLimits := map[string]string{}
	for entityType, typeIDs := range ids {
		var owned []struct{ ID, OwnerID string }
		if err := db.WithContext(ctx).Table("governance_budgets").Select("id, owner_id").
			Where("owner_type = ?", entityType).Where(queryscope.InStrings(db, "owner_id", typeIDs)).Order("id").Scan(&owned).Error; err != nil {
			return nil, err
		}
		for _, b := range owned {
			budgets[EntityKey(entityType, b.OwnerID)] = append(budgets[EntityKey(entityType, b.OwnerID)], b.ID)
		}
		owned = owned[:0]
		if err := db.WithContext(ctx).Table("governance_rate_limits").Select("id, owner_id").
			Where("owner_type = ?", entityType).Where(queryscope.InStrings(db, "owner_id", typeIDs)).Order("id").Scan(&owned).Error; err != nil {
			return nil, err
		}
		for _, rl := range owned {
			if key := EntityKey(entityType, rl.OwnerID); rateLimits[key] == "" {
				rateLimits[key] = rl.ID
			}
		}
	}
	out := make([]*Entity, 0, len(rows))
	for _, r := range rows {
		key := EntityKey(r.EntityType, r.ID)
		out = append(out, &Entity{
			Key: key, Type: r.EntityType, ID: r.ID, Name: r.Name, CalendarAligned: r.CalendarAligned,
			DisableContentLogging: r.DisableContentLogging, RateLimitID: rateLimits[key], BudgetIDs: budgets[key],
		})
	}
	return out, nil
}

// columnOwnerTypes are the owners keys and limits name in columns of their own, which their own
// collections link; every other entity owner is linked through the owner pair.
var columnOwnerTypes = []string{"team", "customer", "business_unit"}

// ownerPairEntityKey is the entity record an owner pair names, "" when it names none: no owner, an
// owner a column also names, or one that is not an entity record (a user, a key, a config).
func ownerPairEntityKey(ownerType, ownerID *string) string {
	if ownerType == nil || ownerID == nil || *ownerType == "" || *ownerID == "" || slices.Contains(columnOwnerTypes, *ownerType) {
		return ""
	}
	return EntityKey(*ownerType, *ownerID)
}

// EntityLimitOwners are the owners of budgets and rate limits held by entity records through the
// owner pair, for records of types without an owner column. A build passes them to LimitOwners with
// its own; their HolderID is the record's EntityKey, so the limits are children of KindEntity.
func EntityLimitOwners(entityKind string) (budgets, rateLimits []LimitOwner) {
	join := "JOIN governance_entities o ON o.entity_type = l.owner_type AND o.id = l.owner_id AND o.entity_type NOT IN ('team', 'customer', 'business_unit')"
	holder := "o.entity_type || ':' || o.id"
	return []LimitOwner{{From: "governance_budgets l", Column: "l.id", Joins: join, Calendar: "o.calendar_aligned", HolderID: holder, Parent: entityKind}},
		[]LimitOwner{{From: "governance_rate_limits l", Column: "l.id", Joins: join, Calendar: "o.calendar_aligned", HolderID: holder, Parent: entityKind}}
}
