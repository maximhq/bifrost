package registry

import (
	"context"

	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/queryscope"
	"gorm.io/gorm"
)

// LimitOverride is the raised cap one consumer has on a window of a limit: the
// governance_limit_overrides row's columns, embedded, and the ID of the limit the window belongs to. The
// owner's own override is on the window's record (LimitWindow.Override) and has none here. The row's
// Window field is never filled. The record is shared: readers never change it.
type LimitOverride struct {
	tables.TableLimitOverride
	LimitID string
}

// LimitOverrideKey is the record ID of the override a consumer has on a window.
func LimitOverrideKey(windowID, consumerType, consumerID string) string {
	return string(appendKeyParts(make([]byte, 0, len(windowID)+len(consumerType)+len(consumerID)+12), windowID, consumerType, consumerID))
}

// LimitOverrideID is an override record's primary key.
func LimitOverrideID(o *LimitOverride) string {
	return LimitOverrideKey(o.WindowID, o.ConsumerType, o.ConsumerID)
}

// LimitOverrideLimit is the limit an override raises a cap of.
func LimitOverrideLimit(o *LimitOverride) string { return o.LimitID }

// limitOverrideRows selects the overrides of consumers with the limit each one's window belongs to.
func limitOverrideRows(ctx context.Context, db *gorm.DB) *gorm.DB {
	return db.WithContext(ctx).Table("governance_limit_overrides AS o").
		Select("o.*, w.limit_id").
		Joins("JOIN governance_limit_windows AS w ON w.id = o.window_id").
		Where("o.consumer_type <> ''")
}

// LimitOverridesPage reads up to limit overrides of consumers after the cursor, by window and
// consumer, and returns the next cursor, "" after the last page.
func LimitOverridesPage(ctx context.Context, db *gorm.DB, after string, limit int) ([]*LimitOverride, string, error) {
	q := limitOverrideRows(ctx, db)
	if after != "" {
		if p, ok := parseKeyParts(after); ok {
			q = q.Where("o.window_id > ? OR (o.window_id = ? AND (o.consumer_type > ? OR (o.consumer_type = ? AND o.consumer_id > ?)))", p[0], p[0], p[1], p[1], p[2])
		}
	}
	var recs []*LimitOverride
	if err := q.Order("o.window_id, o.consumer_type, o.consumer_id").Limit(limit).Find(&recs).Error; err != nil {
		return nil, "", err
	}
	if len(recs) < limit {
		return recs, "", nil
	}
	return recs, LimitOverrideID(recs[len(recs)-1]), nil
}

// LimitOverridesByID reads the overrides with these record IDs; one with no row is left out. It reads by
// window and by consumer, then keeps the rows asked for.
func LimitOverridesByID(ctx context.Context, db *gorm.DB, ids []string) ([]*LimitOverride, error) {
	want := make(map[string]bool, len(ids))
	var windows, consumers []string
	for _, id := range ids {
		if p, ok := parseKeyParts(id); ok {
			want[id] = true
			windows, consumers = append(windows, p[0]), append(consumers, p[2])
		}
	}
	if len(want) == 0 {
		return nil, nil
	}
	var recs []*LimitOverride
	if err := limitOverrideRows(ctx, db).Where(queryscope.InStrings(db, "o.window_id", windows)).
		Where(queryscope.InStrings(db, "o.consumer_id", consumers)).Find(&recs).Error; err != nil {
		return nil, err
	}
	kept := recs[:0]
	for _, r := range recs {
		if want[LimitOverrideID(r)] {
			kept = append(kept, r)
		}
	}
	return kept, nil
}

// LimitOverrideIDsByLimits returns the record IDs of the overrides on the windows of these limits.
func LimitOverrideIDsByLimits(ctx context.Context, db *gorm.DB, limitIDs []string) ([]string, error) {
	return limitOverrideIDs(limitOverrideRows(ctx, db).Where(queryscope.InStrings(db, "w.limit_id", limitIDs)))
}

// LimitOverrideIDsByConsumers returns the record IDs of the overrides the consumers of a type with these IDs
// have.
func LimitOverrideIDsByConsumers(ctx context.Context, db *gorm.DB, consumerType string, consumerIDs []string) ([]string, error) {
	return limitOverrideIDs(limitOverrideRows(ctx, db).Where("o.consumer_type = ?", consumerType).
		Where(queryscope.InStrings(db, "o.consumer_id", consumerIDs)))
}

// limitOverrideIDs returns the record IDs of the overrides q selects.
func limitOverrideIDs(q *gorm.DB) ([]string, error) {
	var recs []*LimitOverride
	if err := q.Find(&recs).Error; err != nil {
		return nil, err
	}
	ids := make([]string, len(recs))
	for i, r := range recs {
		ids[i] = LimitOverrideID(r)
	}
	return ids, nil
}
