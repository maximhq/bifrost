package registry

import (
	"context"
	"fmt"
	"time"

	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/queryscope"
	"gorm.io/gorm"
)

// Limit is the record of one limit as its rows store it: the governance_limits row's columns,
// embedded, and the limit's windows (its governance_limit_windows rows) in the order they were made, then in
// ID order, none for a limit with no window. A refusal names the first spent window, so the oldest of
// several. The record is shared: readers never change it.
type Limit struct {
	tables.TableLimit
	Windows []LimitWindow
}

// LimitWindow is one window of a limit record: the governance_limit_windows row's columns, embedded,
// and ParsedResetPeriod, ResetPeriod's window length as tables.ResetLength reads it, which the loader
// fills so the governance store reads the length rather than parse the period. A length of 0 or below
// is a window that never resets. Override is the raised cap the limit's owner has on the window, nil
// for none; a consumer's override is a record of its own (LimitOverride). The Limit field of
// the row and the Window field of the override are never filled: the record holding them says both.
type LimitWindow struct {
	tables.TableLimitWindow
	ParsedResetPeriod time.Duration
	Override          *tables.TableLimitOverride
	// Stated is the usage config.json states, on a gateway without a database, whose counters start from it. A window
	// read from the database has none: its counters are saved there.
	Stated *tables.TableLimitCounter
}

// LimitID is a limit record's primary key.
func LimitID(l *Limit) string { return l.ID }

// LimitByWindow names the index that finds a limit by the ID of one of its windows.
const LimitByWindow = "window"

// LimitWindowIDs is the IDs of a limit's windows, the keys LimitByWindow finds it under.
func LimitWindowIDs(l *Limit) []string {
	ids := make([]string, len(l.Windows))
	for i := range l.Windows {
		ids[i] = l.Windows[i].ID
	}
	return ids
}

// LimitByScope names the index of limits by the owner they belong to, for List.
const LimitByScope = "scope"

// LimitScopeKey is the LimitByScope key of an owner.
func LimitScopeKey(scope, scopeID string) string { return scope + "\x00" + scopeID }

// LimitScope is the key of the owner a limit belongs to in LimitByScope; a global limit's scope ID is empty.
func LimitScope(l *Limit) []string {
	if l.ScopeID == nil {
		return []string{LimitScopeKey(l.Scope, "")}
	}
	return []string{LimitScopeKey(l.Scope, *l.ScopeID)}
}

// LimitsPage reads up to limit limits with IDs after the cursor, in ID order, with their windows,
// and returns the next cursor, "" after the last page. A limit this version cannot read fails the
// read, as readLimits says.
func LimitsPage(ctx context.Context, db *gorm.DB, after string, limit int) ([]*Limit, string, error) {
	recs, err := readLimits(ctx, db, func(q *gorm.DB) *gorm.DB {
		return q.Where("id > ?", after).Order("id").Limit(limit)
	})
	if err != nil || len(recs) < limit {
		return recs, "", err
	}
	return recs, recs[len(recs)-1].ID, nil
}

// LimitsByID reads the limits with these IDs, with their windows; an ID with no row is left out, and
// a limit this version cannot read fails the read, as readLimits says.
func LimitsByID(ctx context.Context, db *gorm.DB, ids []string) ([]*Limit, error) {
	return readLimits(ctx, db, func(q *gorm.DB) *gorm.DB { return q.Where(queryscope.InStrings(q, "id", ids)) })
}

// LimitsByScope reads the limits of scope whose scope IDs are scopeIDs, with their windows. It writes the scope ID as the
// index of a limit's place does: by the bare column the database would go through every limit of the scope.
func LimitsByScope(ctx context.Context, db *gorm.DB, scope string, scopeIDs []string) ([]*Limit, error) {
	return readLimits(ctx, db, func(q *gorm.DB) *gorm.DB {
		cond, arg := queryscope.InStrings(q, "COALESCE(scope_id, '')", scopeIDs)
		return q.Where("scope = ? AND "+cond, scope, arg)
	})
}

// LimitProviders lists the provider a limit names, none when it covers every provider. Deleting a
// provider deletes the limits that name it.
func LimitProviders(l *Limit) []string {
	if l.Provider == nil {
		return nil
	}
	return []string{*l.Provider}
}

// readLimits reads the limit rows where selects, then the windows of all of them in one query, in
// the order Limit gives them, each with its reset period's length, then the owners' overrides of those windows. A window whose stored quarter definition
// does not decode fails the read naming its limit, with configstore.ErrConfigUnreadable, rather than
// with the bare error the read gives.
func readLimits(ctx context.Context, db *gorm.DB, where func(*gorm.DB) *gorm.DB) ([]*Limit, error) {
	var rows []tables.TableLimit
	if err := where(db.WithContext(ctx)).Find(&rows).Error; err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}
	out := make([]*Limit, len(rows))
	byID := make(map[string]*Limit, len(rows))
	ids := make([]string, len(rows))
	for i := range rows {
		out[i] = &Limit{TableLimit: rows[i]}
		byID[rows[i].ID] = out[i]
		ids[i] = rows[i].ID
	}
	var windows []tables.TableLimitWindow
	q := db.WithContext(ctx)
	if err := q.Where(queryscope.InStrings(q, "limit_id", ids)).Order("limit_id").Order("created_at").Order("id").Find(&windows).Error; err != nil {
		return nil, undecodableLimit(ctx, db, ids, err)
	}
	if len(windows) == 0 {
		return out, nil
	}
	windowIDs := make([]string, len(windows))
	for i := range windows {
		windowIDs[i] = windows[i].ID
	}
	var overrides []tables.TableLimitOverride
	q = db.WithContext(ctx)
	if err := q.Where(queryscope.InStrings(q, "window_id", windowIDs)).
		Where("consumer_type = '' AND consumer_id = ''").Find(&overrides).Error; err != nil {
		return nil, err
	}
	overrideOf := make(map[string]*tables.TableLimitOverride, len(overrides))
	for i := range overrides {
		overrideOf[overrides[i].WindowID] = &overrides[i]
	}
	for _, w := range windows {
		if l := byID[w.LimitID]; l != nil {
			l.Windows = append(l.Windows, LimitWindow{TableLimitWindow: w, ParsedResetPeriod: tables.ResetLength(w.ResetPeriod), Override: overrideOf[w.ID]})
		}
	}
	return out, nil
}

// undecodableLimit returns the error a read of the windows of the limits ids fails with, given the
// read's own error. A window whose stored value does not decode fails the read of every window read
// with it, so the windows are then read limit by limit to name the limit holding it; any other
// failure is returned as it is.
func undecodableLimit(ctx context.Context, db *gorm.DB, ids []string, err error) error {
	if !isDecodeError(err) {
		return err
	}
	for _, id := range ids {
		var windows []tables.TableLimitWindow
		if rowErr := db.WithContext(ctx).Where("limit_id = ?", id).Find(&windows).Error; isDecodeError(rowErr) {
			return fmt.Errorf("limit %q: %w: %w", id, configstore.ErrConfigUnreadable, rowErr)
		}
	}
	return err
}

// deref is the string p points to, "" for nil.
func deref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// NumericID is the record ID of a row whose primary key is a number: the number zero-padded to 20
// digits, the width of the largest uint64, so record IDs sort as the numbers do and a List in ID
// order is creation order. Every kind keyed by a numeric row ID uses it.
func NumericID(id uint) string {
	// Digits written right to left into a fixed buffer: one allocation (the string), where Sprintf
	// boxed the number and formatted through reflection on every lookup by numeric ID.
	var buf [20]byte
	for i := len(buf) - 1; i >= 0; i-- {
		buf[i] = byte('0' + id%10)
		id /= 10
	}
	return string(buf[:])
}
