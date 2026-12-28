package configstore

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/queryscope"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// PlacedLimit is the limit an owner has at one place: a provider (nil for every provider) and a model
// (ModelConfigAllModels for every model).
type PlacedLimit struct {
	Provider *string
	Model    string
	Config   tables.LimitConfig
}

// limitPlace is a place of one owner as a map key; provider is empty for every provider, which no
// provider is named.
type limitPlace struct{ provider, model string }

// placeOf is the place of a provider and model, an absent model standing for every model.
func placeOf(provider *string, model string) limitPlace {
	p := limitPlace{model: model}
	if provider != nil {
		p.provider = *provider
	}
	if p.model == "" {
		p.model = tables.ModelConfigAllModels
	}
	return p
}

// SaveOwnerLimits makes the limits of the owner (scope, scopeID) those of limits, in tx: a place it
// leaves out, or gives no window, loses its limit. A limit already at a place is updated where it is. Its
// windows are matched by ID, then by period, and a matched window keeps its ID, its creation time and its
// last reset, so every counter on it stays, whatever changed about it. Its overrides stay too, unless its
// period changed, which ends them. A new window was never reset, so a request held to it counts on it even
// when it began before the window was made. resetUsage clears the usage of every window kept. A window ID
// the limit does not hold is refused with ErrLimitWindowNotFound. Turning calendar alignment on writes when,
// and each window's reset period until then, on the windows, which keeps the usage of every counter's open
// period without writing one; turning it off clears both.
//
// The caller holds a lock on the owner's row, which is what keeps two saves of one owner apart: a place
// no limit is stored at yet has no row of its own to lock.
func (s *RDBConfigStore) SaveOwnerLimits(ctx context.Context, tx *gorm.DB, scope, scopeID string, limits []PlacedLimit, resetUsage bool) error {
	if tx == nil {
		return fmt.Errorf("SaveOwnerLimits requires the owner's transaction, got nil tx")
	}
	stored, err := s.GetOwnerLimits(ctx, tx, scope, scopeID)
	if err != nil {
		return err
	}
	held := make(map[limitPlace]*tables.TableLimit, len(stored))
	for i := range stored {
		held[placeOf(stored[i].Provider, stored[i].Model)] = &stored[i]
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	seen := make(map[limitPlace]bool, len(limits))
	for i := range limits {
		l := &limits[i]
		if err := l.Config.Validate(); err != nil {
			return err
		}
		place := placeOf(l.Provider, l.Model)
		if seen[place] {
			return fmt.Errorf("two limits for provider %q and model %q", place.provider, place.model)
		}
		seen[place] = true
		if len(l.Config.Windows) == 0 {
			continue
		}
		row := held[place]
		delete(held, place)
		if row == nil {
			row = &tables.TableLimit{ID: uuid.NewString(), Scope: scope, Provider: l.Provider, Model: place.model, CreatedAt: now}
			if scopeID != "" {
				row.ScopeID = &scopeID
			}
		}
		switched := row.CalendarAligned != l.Config.CalendarAligned
		row.CalendarAligned, row.ExcludeCachedReadTokens, row.UpdatedAt = l.Config.CalendarAligned, l.Config.ExcludeCachedReadTokens, now
		if err := tx.WithContext(ctx).Save(row).Error; err != nil {
			return s.parseGormError(err)
		}
		if switched {
			if err := s.markCalendarSwitch(ctx, tx, row, now); err != nil {
				return err
			}
		}
		if err := s.saveLimitWindows(ctx, tx, row.ID, l.Config.Windows, resetUsage, now); err != nil {
			return err
		}
	}
	gone := make([]string, 0, len(held))
	for _, row := range held {
		gone = append(gone, row.ID)
	}
	return s.deleteLimits(ctx, tx, gone)
}

// markCalendarSwitch writes on the stored windows of limit, whose calendar alignment was just changed, what the
// counters on them read an open period by (TableLimitWindow.CarriedPeriod). It runs before the windows take their
// new periods, so the period it writes is the one that was rolling.
func (s *RDBConfigStore) markCalendarSwitch(ctx context.Context, tx *gorm.DB, limit *tables.TableLimit, now time.Time) error {
	mark := map[string]any{"calendar_aligned_at": nil, "aligned_from_period": nil}
	if limit.CalendarAligned {
		mark = map[string]any{"calendar_aligned_at": now, "aligned_from_period": gorm.Expr("reset_period")}
	}
	return s.parseGormError(tx.WithContext(ctx).Model(&tables.TableLimitWindow{}).Where("limit_id = ?", limit.ID).UpdateColumns(mark).Error)
}

// saveLimitWindows makes the windows of the limit those of want, as SaveOwnerLimits says.
func (s *RDBConfigStore) saveLimitWindows(ctx context.Context, tx *gorm.DB, limitID string, want []tables.LimitWindowConfig, resetUsage bool, now time.Time) error {
	db := tx.WithContext(ctx)
	var stored []tables.TableLimitWindow
	if err := dbForUpdate(db).Where("limit_id = ?", limitID).Order("id").Find(&stored).Error; err != nil {
		return err
	}
	matched, err := matchWindows(stored, want)
	if err != nil {
		return err
	}
	kept := make(map[string]bool, len(want))
	for _, w := range matched {
		if w != nil {
			kept[w.ID] = true
		}
	}
	var removed []string
	for i := range stored {
		if !kept[stored[i].ID] {
			removed = append(removed, stored[i].ID)
		}
	}
	if err := s.deleteLimitWindows(ctx, tx, removed); err != nil {
		return err
	}
	// Periods are unique within a limit at every statement, so a window taking a period another one is
	// leaving would be refused. Each window that moves gives its period up first.
	for i, w := range matched {
		if w == nil || w.ResetPeriod == want[i].Reset {
			continue
		}
		if err := db.Model(&tables.TableLimitWindow{}).Where("id = ?", w.ID).UpdateColumn("reset_period", "moving:"+strconv.Itoa(i)).Error; err != nil {
			return s.parseGormError(err)
		}
		// A cap raised for the old period, for a number of periods or for good, says nothing of the new one.
		if err := db.Where("window_id = ?", w.ID).Delete(&tables.TableLimitOverride{}).Error; err != nil {
			return s.parseGormError(err)
		}
	}
	for i := range want {
		row := matched[i]
		if row == nil {
			row = &tables.TableLimitWindow{ID: uuid.NewString(), LimitID: limitID, CreatedAt: now}
		} else if resetUsage {
			row.UsageResetAt = &now
		}
		row.ResetPeriod, row.ResetConfig = want[i].Reset, want[i].ResetConfig
		row.MaxCost, row.MaxTokens, row.MaxRequests = want[i].Cost, want[i].Tokens, want[i].Requests
		if err := db.Omit("Limit").Save(row).Error; err != nil {
			return s.parseGormError(err)
		}
	}
	return nil
}

// matchWindows returns, for each window of want, the stored window it is: the one whose ID it names, or
// for one that names none, the one on its period that no other names. nil is a new window.
func matchWindows(stored []tables.TableLimitWindow, want []tables.LimitWindowConfig) ([]*tables.TableLimitWindow, error) {
	byID := make(map[string]*tables.TableLimitWindow, len(stored))
	byPeriod := make(map[string]*tables.TableLimitWindow, len(stored))
	for i := range stored {
		byID[stored[i].ID] = &stored[i]
		byPeriod[stored[i].ResetPeriod] = &stored[i]
	}
	out := make([]*tables.TableLimitWindow, len(want))
	named := make(map[string]bool, len(want))
	for i := range want {
		if want[i].ID == "" {
			continue
		}
		w := byID[want[i].ID]
		if w == nil {
			return nil, fmt.Errorf("windows[%d]: %w: %q", i, ErrLimitWindowNotFound, want[i].ID)
		}
		out[i], named[w.ID] = w, true
	}
	for i := range want {
		if want[i].ID != "" {
			continue
		}
		if w := byPeriod[want[i].Reset]; w != nil && !named[w.ID] {
			out[i] = w
		}
	}
	return out, nil
}

// GetOwnerLimits returns the limits of the owner (scope, scopeID) in ID order, without their windows,
// locked for the rest of tx.
func (s *RDBConfigStore) GetOwnerLimits(ctx context.Context, tx *gorm.DB, scope, scopeID string) ([]tables.TableLimit, error) {
	if tx == nil {
		return nil, fmt.Errorf("GetOwnerLimits requires the caller's transaction, got nil tx")
	}
	var rows []tables.TableLimit
	err := dbForUpdate(tx.WithContext(ctx)).Where("scope = ? AND COALESCE(scope_id, '') = ?", scope, scopeID).Order("id").Find(&rows).Error
	return rows, err
}

// GetPlacedLimits returns the limits of the owners scopeIDs of scope, by scope ID, as SaveOwnerLimits takes
// them: each limit's windows carry their IDs, shortest period first. An owner without a limit has no entry.
func (s *RDBConfigStore) GetPlacedLimits(ctx context.Context, scope string, scopeIDs []string, tx ...*gorm.DB) (map[string][]PlacedLimit, error) {
	if len(scopeIDs) == 0 {
		return nil, nil
	}
	db := s.DB()
	if len(tx) > 0 && tx[0] != nil {
		db = tx[0]
	}
	db = db.WithContext(ctx)
	var limits []tables.TableLimit
	if err := db.Where("scope = ?", scope).Where(queryscope.InStrings(db, "COALESCE(scope_id, '')", scopeIDs)).Order("id").Find(&limits).Error; err != nil {
		return nil, err
	}
	if len(limits) == 0 {
		return nil, nil
	}
	ids := make([]string, len(limits))
	for i := range limits {
		ids[i] = limits[i].ID
	}
	var rows []tables.TableLimitWindow
	if err := db.Where(queryscope.InStrings(db, "limit_id", ids)).Order("id").Find(&rows).Error; err != nil {
		return nil, err
	}
	windows := make(map[string][]tables.LimitWindowConfig, len(limits))
	for i := range rows {
		w := &rows[i]
		windows[w.LimitID] = append(windows[w.LimitID], tables.LimitWindowConfig{ID: w.ID, Reset: w.ResetPeriod, ResetConfig: w.ResetConfig, Cost: w.MaxCost, Tokens: w.MaxTokens, Requests: w.MaxRequests})
	}
	out := make(map[string][]PlacedLimit, len(scopeIDs))
	for i := range limits {
		l := &limits[i]
		held := windows[l.ID]
		slices.SortStableFunc(held, func(a, b tables.LimitWindowConfig) int {
			return cmp.Compare(periodLength(a.Reset), periodLength(b.Reset))
		})
		scopeID := ""
		if l.ScopeID != nil {
			scopeID = *l.ScopeID
		}
		out[scopeID] = append(out[scopeID], PlacedLimit{Provider: l.Provider, Model: l.Model,
			Config: tables.LimitConfig{CalendarAligned: l.CalendarAligned, ExcludeCachedReadTokens: l.ExcludeCachedReadTokens, Windows: held}})
	}
	return out, nil
}

// periodLength is the length of a reset period to order windows by, a period that never ends being the longest.
func periodLength(period string) time.Duration {
	if tables.IsNeverResetDuration(period) {
		return math.MaxInt64
	}
	d, err := tables.ParseDuration(period)
	if err != nil {
		return math.MaxInt64
	}
	return d
}

// DeleteOwnerLimits deletes every limit of the owner (scope, scopeID) in the transaction that deletes the
// owner, which no foreign key ties them to. Their counters are cleaned up afterwards, in batches.
func (s *RDBConfigStore) DeleteOwnerLimits(ctx context.Context, tx *gorm.DB, scope, scopeID string) error {
	rows, err := s.GetOwnerLimits(ctx, tx, scope, scopeID)
	if err != nil {
		return err
	}
	ids := make([]string, len(rows))
	for i := range rows {
		ids[i] = rows[i].ID
	}
	return s.deleteLimits(ctx, tx, ids)
}

// deleteProviderLimits deletes every limit that names provider, in the transaction that deletes the
// provider.
func (s *RDBConfigStore) deleteProviderLimits(ctx context.Context, tx *gorm.DB, provider string) error {
	var ids []string
	if err := dbForUpdate(tx.WithContext(ctx)).Model(&tables.TableLimit{}).Where("provider = ?", provider).Order("id").Pluck("id", &ids).Error; err != nil {
		return err
	}
	return s.deleteLimits(ctx, tx, ids)
}

// deleteLimits deletes the limits ids with their windows and overrides, children first, so it does not
// depend on the database following the cascades.
func (s *RDBConfigStore) deleteLimits(ctx context.Context, tx *gorm.DB, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	q := tx.WithContext(ctx)
	var windows []string
	if err := q.Model(&tables.TableLimitWindow{}).Where(queryscope.InStrings(q, "limit_id", ids)).Pluck("id", &windows).Error; err != nil {
		return err
	}
	if err := s.deleteLimitWindows(ctx, tx, windows); err != nil {
		return err
	}
	return s.parseGormError(q.Where(queryscope.InStrings(q, "id", ids)).Delete(&tables.TableLimit{}).Error)
}

// deleteLimitWindows deletes the windows ids and the overrides on them.
func (s *RDBConfigStore) deleteLimitWindows(ctx context.Context, tx *gorm.DB, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	q := tx.WithContext(ctx)
	if err := q.Where(queryscope.InStrings(q, "window_id", ids)).Delete(&tables.TableLimitOverride{}).Error; err != nil {
		return s.parseGormError(err)
	}
	return s.parseGormError(q.Where(queryscope.InStrings(q, "id", ids)).Delete(&tables.TableLimitWindow{}).Error)
}

// SaveLimitOverride stores o, replacing the override its consumer has on its window. It locks the
// window, so two grants to one consumer are applied one after the other even when neither finds a row yet.
// The caller sets AnchorReset of a cycles override to the start of the consumer's current period.
func (s *RDBConfigStore) SaveLimitOverride(ctx context.Context, tx *gorm.DB, o *tables.TableLimitOverride) error {
	if tx == nil {
		return fmt.Errorf("SaveLimitOverride requires a transaction, got nil tx")
	}
	window, err := s.lockLimitWindow(ctx, tx, o.WindowID)
	if err != nil {
		return err
	}
	if err := validateLimitOverride(window, o); err != nil {
		return err
	}
	return s.parseGormError(tx.WithContext(ctx).Omit("Window").Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "window_id"}, {Name: "consumer_type"}, {Name: "consumer_id"}},
		UpdateAll: true,
	}).Create(o).Error)
}

// DeleteLimitOverride removes the override a consumer has on a window; none is not an error.
func (s *RDBConfigStore) DeleteLimitOverride(ctx context.Context, tx *gorm.DB, windowID, consumerType, consumerID string) error {
	if tx == nil {
		return fmt.Errorf("DeleteLimitOverride requires a transaction, got nil tx")
	}
	if _, err := s.lockLimitWindow(ctx, tx, windowID); err != nil {
		return err
	}
	return s.parseGormError(tx.WithContext(ctx).
		Where("window_id = ? AND consumer_type = ? AND consumer_id = ?", windowID, consumerType, consumerID).
		Delete(&tables.TableLimitOverride{}).Error)
}

// lockLimitWindow reads the window id and locks it for the rest of tx; ErrNotFound when it is gone.
func (s *RDBConfigStore) lockLimitWindow(ctx context.Context, tx *gorm.DB, id string) (*tables.TableLimitWindow, error) {
	var w tables.TableLimitWindow
	if err := dbForUpdate(tx.WithContext(ctx)).First(&w, "id = ?", id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return &w, nil
}

// validateLimitOverride refuses an override the window cannot apply, as a budget's override is refused.
func validateLimitOverride(w *tables.TableLimitWindow, o *tables.TableLimitOverride) error {
	if w.MaxCost == nil {
		return fmt.Errorf("an override needs a window with a cost cap")
	}
	if !(o.Amount > 0) || math.IsInf(o.Amount, 1) {
		return fmt.Errorf("override amount must be a finite number greater than zero, got: %v", o.Amount)
	}
	switch o.Mode {
	case tables.BudgetOverrideModeForever:
		o.CyclesRemaining, o.CyclesTotal, o.AnchorReset = 0, 0, nil
	case tables.BudgetOverrideModeCycles:
		if tables.IsNeverResetDuration(w.ResetPeriod) {
			return tables.ErrCyclesOverrideOnNeverBudget
		}
		if o.CyclesTotal <= 0 || o.AnchorReset == nil {
			return fmt.Errorf("a cycles override needs a number of periods above zero and the period it starts in")
		}
		o.CyclesRemaining = o.CyclesTotal
	default:
		return fmt.Errorf("unknown override mode %q", o.Mode)
	}
	return nil
}
