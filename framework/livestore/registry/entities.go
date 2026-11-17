package registry

import (
	"context"
	"encoding/json"
	"strconv"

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
