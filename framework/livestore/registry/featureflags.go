package registry

import (
	"context"

	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/queryscope"
	"gorm.io/gorm"
)

// FeatureFlag is the saved override of one feature flag: its row, every column filled. A flag at its
// code default has none.
type FeatureFlag struct {
	tables.TableFeatureFlag
}

// FeatureFlagID is a feature flag record's primary key.
func FeatureFlagID(f *FeatureFlag) string { return f.ID }

// FeatureFlagsPage reads up to limit overrides with IDs after the cursor, in ID order.
func FeatureFlagsPage(ctx context.Context, db *gorm.DB, after string, limit int) ([]*FeatureFlag, string, error) {
	rows, err := readFeatureFlags(ctx, db, func(q *gorm.DB) *gorm.DB { return q.Where("id > ?", after).Order("id").Limit(limit) })
	if err != nil || len(rows) < limit {
		return rows, "", err
	}
	return rows, rows[len(rows)-1].ID, nil
}

// FeatureFlagsByID reads the overrides of the flags with these IDs; one with no row is left out.
func FeatureFlagsByID(ctx context.Context, db *gorm.DB, ids []string) ([]*FeatureFlag, error) {
	return readFeatureFlags(ctx, db, func(q *gorm.DB) *gorm.DB { return q.Where(queryscope.InStrings(q, "id", ids)) })
}

// readFeatureFlags reads the overrides where selects.
func readFeatureFlags(ctx context.Context, db *gorm.DB, where func(*gorm.DB) *gorm.DB) ([]*FeatureFlag, error) {
	var rows []tables.TableFeatureFlag
	if err := where(db.WithContext(ctx)).Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]*FeatureFlag, len(rows))
	for i := range rows {
		out[i] = &FeatureFlag{TableFeatureFlag: rows[i]}
	}
	return out, nil
}
