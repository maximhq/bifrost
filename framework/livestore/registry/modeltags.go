package registry

import (
	"context"

	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/queryscope"
	"gorm.io/gorm"
)

// ModelTag is the operator-assigned tags of one model of a configured provider, one record per
// config_models row that carries tags: a row whose tags were cleared (NULL) has no record. The
// model catalog stamps these onto its model listings. Records are shared: readers never change
// them, and Tags is the stored, normalized list (trimmed, de-duplicated, sorted).
type ModelTag struct {
	ID       string // the config_models row ID
	Provider string // the provider's name
	Model    string // the model name as it was tagged; any name, in the datasheet or not
	Tags     []string
}

// ModelTagByName is the index of model tag records by provider and model name, for GetBy.
const ModelTagByName = "name"

// ModelTagKey is the key of a provider and model name in ModelTagByName.
func ModelTagKey(provider, model string) string { return provider + "\x00" + model }

// ModelTagID is a model tag record's primary key.
func ModelTagID(t *ModelTag) string { return t.ID }

// ModelTagName is a model tag record's key in ModelTagByName.
func ModelTagName(t *ModelTag) string { return ModelTagKey(t.Provider, t.Model) }

// ModelTagProviders lists the provider a model tag record names. Deleting a provider deletes its
// config_models rows, so its model tag records go with it.
func ModelTagProviders(t *ModelTag) []string { return []string{t.Provider} }

// ModelTagsPage reads up to limit tagged models with IDs after the cursor, in ID order, and
// returns the next cursor, "" after the last page.
func ModelTagsPage(ctx context.Context, db *gorm.DB, after string, limit int) ([]*ModelTag, string, error) {
	rows, err := readModelTags(ctx, db, func(q *gorm.DB) *gorm.DB {
		return q.Where("m.id > ?", after).Order("m.id").Limit(limit)
	})
	if err != nil || len(rows) < limit {
		return rows, "", err
	}
	return rows, rows[len(rows)-1].ID, nil
}

// ModelTagsByID reads the tagged models with these row IDs; an ID with no row, or whose row no
// longer carries tags, is left out.
func ModelTagsByID(ctx context.Context, db *gorm.DB, ids []string) ([]*ModelTag, error) {
	return readModelTags(ctx, db, func(q *gorm.DB) *gorm.DB { return q.Where(queryscope.InStrings(q, "m.id", ids)) })
}

// readModelTags reads the config_models rows that carry tags, with their provider's name, where
// selects. The page limit counts rows, so a page can hold fewer records than the limit only at
// the end of the table: an untagged row is excluded by the query, not after it.
func readModelTags(ctx context.Context, db *gorm.DB, where func(*gorm.DB) *gorm.DB) ([]*ModelTag, error) {
	var rows []struct {
		ID       string
		Provider string
		Name     string
		Tags     []string `gorm:"serializer:json"`
	}
	q := db.WithContext(ctx).
		Table(tables.TableModel{}.TableName() + " AS m").
		Select("m.id AS id, p.name AS provider, m.name AS name, m.tags AS tags").
		Joins("JOIN " + tables.TableProvider{}.TableName() + " AS p ON p.id = m.provider_id").
		Where("m.tags IS NOT NULL")
	if err := where(q).Scan(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]*ModelTag, 0, len(rows))
	for _, row := range rows {
		if len(row.Tags) == 0 {
			continue
		}
		out = append(out, &ModelTag{ID: row.ID, Provider: row.Provider, Model: row.Name, Tags: row.Tags})
	}
	return out, nil
}
