package configstore

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/queryscope"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// PlacedLimit is the limit an owner has at one place: a provider (nil for every provider) and a model
// (ModelConfigAllModels for every model). ResetUsage and NewWindowTakesShorterCost say what a save does with
// the usage of this limit alone; a read leaves both false. ResetUsage clears the usage of every window the
// limit keeps. NewWindowTakesShorterCost makes a window the save adds, when it caps cost, start with the cost
// counted on the closest shorter window that capped cost before the save, since that was spent in the new
// window's period too; without it, or with ResetUsage, a new window starts at zero.
//
// NewID and NewWindowsTakeTheirIDs are for a caller whose limits have IDs of their own, as config.json's do. A
// limit the save makes takes NewID, when it is set. NewWindowsTakeTheirIDs makes a window under an ID the limit
// does not hold, which is refused otherwise. An ID that exists already is refused with ErrLimitIDTaken.
type PlacedLimit struct {
	Provider                  *string
	Model                     string
	Config                    tables.LimitConfig
	ResetUsage                bool
	NewWindowTakesShorterCost bool
	NewID                     string
	NewWindowsTakeTheirIDs    bool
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
// period changed or its cost cap went, which ends them. A new window was never reset, so a request held to it counts on it even
// when it began before the window was made. A limit's own ResetUsage and NewWindowTakesShorterCost say what
// becomes of its usage. A token or request cap that moves to another window, being the limit's only cap
// of its kind before and after, takes the owner's usage of that kind along, unless a whole period of that
// window has passed since the old one's began. A window that was there keeps its own count when that is higher. A window ID the limit does not hold is refused with ErrLimitWindowNotFound. Turning
// calendar alignment on writes when, and each window's reset period until then, on the windows, which keeps
// the usage of every counter's open period without writing one; turning it off clears both.
//
// The caller holds a lock on the owner's row, which is what keeps two saves of one owner apart: a place
// no limit is stored at yet has no row of its own to lock.
func (s *RDBConfigStore) SaveOwnerLimits(ctx context.Context, tx *gorm.DB, scope, scopeID string, limits []PlacedLimit) error {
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
		if _, err := s.saveLimitAt(ctx, tx, scope, scopeID, row, l, now); err != nil {
			return err
		}
	}
	gone := make([]string, 0, len(held))
	for _, row := range held {
		gone = append(gone, row.ID)
	}
	return s.deleteLimits(ctx, tx, gone)
}

// SaveLimit saves one limit of the owner (scope, scopeID) in tx, by the rules of SaveOwnerLimits, and leaves the
// owner's others alone. It is for a limit edited on its own and for an owner whose limits are never saved
// together, as those of the global scope, which has no owner row to lock. An empty limitID makes a new limit. Any
// other names a stored limit of the owner, ErrNotFound when it has none by that ID, which moves to l's place
// when it was at another and keeps its ID, windows and usage. A place another limit holds is refused with
// ErrLimitPlaceTaken, by the unique index, so of two creates of one place at once the second fails; the caller
// rolls tx back. A limit without windows is deleted, or not made. It returns the ID of the saved limit, empty
// when none is left.
//
// An owner with a row can be deleted meanwhile, so the caller locks that row as for SaveOwnerLimits.
func (s *RDBConfigStore) SaveLimit(ctx context.Context, tx *gorm.DB, scope, scopeID, limitID string, l PlacedLimit) (string, error) {
	if tx == nil {
		return "", fmt.Errorf("SaveLimit requires the caller's transaction, got nil tx")
	}
	if err := l.Config.Validate(); err != nil {
		return "", err
	}
	var row *tables.TableLimit
	if limitID != "" {
		var stored tables.TableLimit
		if err := dbForUpdate(tx.WithContext(ctx)).First(&stored, "id = ? AND scope = ? AND COALESCE(scope_id, '') = ?", limitID, scope, scopeID).Error; err != nil {
			return "", s.parseGormError(err)
		}
		row = &stored
	}
	if len(l.Config.Windows) == 0 {
		if limitID == "" {
			return "", nil
		}
		return "", s.deleteLimits(ctx, tx, []string{limitID})
	}
	return s.saveLimitAt(ctx, tx, scope, scopeID, row, &l, time.Now().UTC().Truncate(time.Microsecond))
}

// saveLimitAt writes l, which has a window, over row, a stored limit of the owner tx holds the lock of, or makes a
// limit when row is nil, and returns its ID. A new row is only ever inserted, so an ID that exists is refused
// and never takes that limit over.
func (s *RDBConfigStore) saveLimitAt(ctx context.Context, tx *gorm.DB, scope, scopeID string, row *tables.TableLimit, l *PlacedLimit, now time.Time) (string, error) {
	write := tx.WithContext(ctx).Save
	if row == nil {
		row, write = &tables.TableLimit{ID: cmp.Or(l.NewID, uuid.NewString()), Scope: scope, CreatedAt: now}, tx.WithContext(ctx).Create
		if scopeID != "" {
			row.ScopeID = &scopeID
		}
	}
	switched := row.CalendarAligned != l.Config.CalendarAligned
	row.Provider, row.Model = l.Provider, placeOf(l.Provider, l.Model).model
	row.CalendarAligned, row.ExcludeCachedReadTokens, row.UpdatedAt = l.Config.CalendarAligned, l.Config.ExcludeCachedReadTokens, now
	if err := write(row).Error; err != nil {
		parsed := s.parseGormError(err)
		if !errors.Is(parsed, ErrAlreadyExists) {
			return "", parsed
		}
		// Both databases name the index in the error; the only other one is the primary key.
		if strings.Contains(err.Error(), "idx_limit_place") {
			return "", ErrLimitPlaceTaken
		}
		return "", ErrLimitIDTaken
	}
	if switched {
		if err := s.markCalendarSwitch(ctx, tx, row, now); err != nil {
			return "", err
		}
	}
	if err := s.saveLimitWindows(ctx, tx, row, l, switched, now); err != nil {
		return "", err
	}
	return row.ID, nil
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

// saveLimitWindows makes the windows of limit those of l, as SaveOwnerLimits says. switched is whether the save
// turned the limit's calendar alignment on or off.
func (s *RDBConfigStore) saveLimitWindows(ctx context.Context, tx *gorm.DB, limit *tables.TableLimit, l *PlacedLimit, switched bool, now time.Time) error {
	db, want := tx.WithContext(ctx), l.Config.Windows
	var stored []tables.TableLimitWindow
	if err := dbForUpdate(db).Where("limit_id = ?", limit.ID).Order("id").Find(&stored).Error; err != nil {
		return err
	}
	matched, err := matchWindows(stored, want, l.NewWindowsTakeTheirIDs)
	if err != nil {
		return err
	}
	// Read before the loops below give the stored windows their new periods and caps.
	starts, err := newWindowUsage(db, limit, l, stored, matched, switched, now)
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
		if w == nil || w.ResetPeriod == want[i].Reset && (w.MaxCost == nil || want[i].Cost != nil) {
			continue
		}
		if w.ResetPeriod != want[i].Reset {
			if err := db.Model(&tables.TableLimitWindow{}).Where("id = ?", w.ID).UpdateColumn("reset_period", "moving:"+strconv.Itoa(i)).Error; err != nil {
				return s.parseGormError(err)
			}
		}
		// A cap raised for the old period, for a number of periods or for good, says nothing of the new one, and one that
		// is gone has nothing raised.
		if err := db.Where("window_id = ?", w.ID).Delete(&tables.TableLimitOverride{}).Error; err != nil {
			return s.parseGormError(err)
		}
	}
	for i := range want {
		row, write := matched[i], db.Omit("Limit").Save
		if row == nil {
			// Inserted only, as a new limit's row is.
			row, write = &tables.TableLimitWindow{ID: cmp.Or(want[i].ID, uuid.NewString()), LimitID: limit.ID, CreatedAt: now}, db.Omit("Limit").Create
			if want[i].ID != "" {
				// A removed window's counters go later, so one made again under its ID may find them: they are
				// cleared the way a Reset Usage does it, on every node.
				var left []tables.TableLimitCounter
				if err := db.Select("window_id").Where("window_id = ?", row.ID).Limit(1).Find(&left).Error; err != nil {
					return err
				}
				if len(left) > 0 {
					row.UsageResetAt = &now
				}
			}
		} else if l.ResetUsage {
			row.UsageResetAt = &now
		}
		row.ResetPeriod, row.ResetConfig = want[i].Reset, want[i].ResetConfig
		row.MaxCost, row.MaxTokens, row.MaxRequests = want[i].Cost, want[i].Tokens, want[i].Requests
		if err := write(row).Error; err != nil {
			if err = s.parseGormError(err); matched[i] == nil && errors.Is(err, ErrAlreadyExists) {
				return ErrLimitIDTaken
			}
			return err
		}
		c := &starts[i]
		if c.Cost == 0 && c.Tokens == 0 && c.Requests == 0 {
			continue // no counter reads as zero
		}
		start := ownPeriodStart(limit, row.ResetPeriod, row.ResetConfig, now)
		if matched[i] != nil {
			held, err := ownerUsage(db, row)
			if err != nil {
				return err
			}
			if c.Tokens <= held.Tokens && c.Requests <= held.Requests {
				continue
			}
			c.UsageResetAt, c.V2BudgetID, c.V2RateLimitID = held.UsageResetAt, held.V2BudgetID, cmp.Or(held.V2RateLimitID, c.V2RateLimitID)
			c.Cost, c.Tokens, c.Requests = held.Cost, max(c.Tokens, held.Tokens), max(c.Requests, held.Requests)
			if length := periodLength(row.ResetPeriod); held.WindowStart != nil {
				start, c.PeriodsFrom = *held.WindowStart, held.PeriodsFrom
			} else if start = ownPeriodStart(limit, row.ResetPeriod, row.ResetConfig, now); length > 0 && start.Equal(now) {
				start = row.CreatedAt.Add(now.Sub(row.CreatedAt) / length * length) // its periods are counted from when it was made
			}
		}
		c.WindowID, c.WindowStart = row.ID, &start
		if row.UsageResetAt != nil && (c.UsageResetAt == nil || c.UsageResetAt.Before(*row.UsageResetAt)) {
			c.UsageResetAt = row.UsageResetAt // or the counter would read as cleared
		}
		if err := db.Clauses(clause.OnConflict{UpdateAll: true}).Create(c).Error; err != nil {
			return s.parseGormError(err)
		}
	}
	return nil
}

// ownPeriodStart is when the first period of a window of limit made at now begins: at the calendar boundary when
// the limit is calendar aligned and the period has one, at now otherwise.
func ownPeriodStart(limit *tables.TableLimit, period string, resetConfig *tables.BudgetResetConfig, now time.Time) time.Time {
	if limit.CalendarAligned && tables.IsCalendarAlignableDuration(period) {
		return tables.GetCalendarPeriodStart(period, now, resetConfig.QuarterStart())
	}
	return now
}

// newWindowUsage returns what the limit's owner has used on each window of l when it is saved: something only for
// one the save adds, whose matched entry is nil, and for a stored one that a token or request cap moved to, where it
// counts when it is more than the window's own. stored are the limit's windows as they were. The usage is what the
// last save of the counters wrote: what was used since is not in it. Each counter says since when its usage counts, and
// which v2 rows the older requests name, so a rebuild from the request logs finds the same usage.
//
// Only the owner's counter is read. A limit counted per consumer can have one for each of any number of
// them, and a save does no work per consumer, so theirs start at zero.
func newWindowUsage(db *gorm.DB, limit *tables.TableLimit, l *PlacedLimit, stored []tables.TableLimitWindow, matched []*tables.TableLimitWindow, switched bool, now time.Time) ([]tables.TableLimitCounter, error) {
	want := l.Config.Windows
	starts := make([]tables.TableLimitCounter, len(want))
	if l.ResetUsage {
		return starts, nil
	}
	// take adds to c what a window takes over from used, and since when that counts: the earliest of all it takes.
	take := func(c, used *tables.TableLimitCounter, cost float64, tokens, requests int64) {
		if cost == 0 && tokens == 0 && requests == 0 {
			return
		}
		c.Cost, c.Tokens, c.Requests = c.Cost+cost, c.Tokens+tokens, c.Requests+requests
		if cost != 0 {
			c.V2BudgetID = used.V2BudgetID
		} else {
			c.V2RateLimitID = used.V2RateLimitID
		}
		if used.WindowStart == nil {
			return
		}
		var from tables.TableLimitWindow
		if i := slices.IndexFunc(stored, func(w tables.TableLimitWindow) bool { return w.ID == used.WindowID }); i >= 0 {
			from = stored[i]
		}
		var cleared time.Time
		if used.UsageResetAt != nil {
			cleared = *used.UsageResetAt
		}
		if since := from.CountsSince(*used.WindowStart, cleared); c.UsageResetAt == nil || since.Before(*c.UsageResetAt) {
			c.UsageResetAt = &since
		}
	}
	for i := range want {
		if !l.NewWindowTakesShorterCost || matched[i] != nil || want[i].Cost == nil {
			continue
		}
		used, err := ownerUsage(db, closestShorterCostWindow(stored, want[i].Reset))
		if err != nil {
			return nil, err
		}
		take(&starts[i], &used, used.Cost, 0, 0)
	}
	// moved returns the usage a cap takes along and the new window it goes to, -1 when it does not move to one.
	moved := func(had func(w *tables.TableLimitWindow) bool, has func(w *tables.LimitWindowConfig) bool) (used tables.TableLimitCounter, to int, err error) {
		from := onlyIndex(stored, had)
		if to = onlyIndex(want, has); from < 0 || to < 0 || matched[to] != nil && matched[to].ID == stored[from].ID {
			return used, -1, nil
		}
		if used, err = ownerUsage(db, &stored[from]); err != nil || used.WindowStart == nil {
			return used, -1, err
		}
		// A switch to the calendar lets the open period go on, whenever it began, in a period that follows the calendar.
		if w := &want[to]; !switched || !limit.CalendarAligned || !tables.IsCalendarAlignableDuration(w.Reset) {
			over := now.Sub(*used.WindowStart) >= periodLength(w.Reset)
			if limit.CalendarAligned && tables.IsCalendarAlignableDuration(w.Reset) {
				over = used.WindowStart.Before(ownPeriodStart(limit, w.Reset, w.ResetConfig, now))
			}
			if over {
				return used, -1, nil
			}
		}
		return used, to, nil
	}
	used, to, err := moved(func(w *tables.TableLimitWindow) bool { return w.MaxTokens != nil }, func(w *tables.LimitWindowConfig) bool { return w.Tokens != nil })
	if err != nil {
		return nil, err
	}
	if to >= 0 {
		take(&starts[to], &used, 0, used.Tokens, 0)
	}
	used, to, err = moved(func(w *tables.TableLimitWindow) bool { return w.MaxRequests != nil }, func(w *tables.LimitWindowConfig) bool { return w.Requests != nil })
	if err != nil {
		return nil, err
	}
	if to >= 0 {
		take(&starts[to], &used, 0, 0, used.Requests)
	}
	return starts, nil
}

// onlyIndex is the index of the one element of list that match accepts, -1 when none or several are.
func onlyIndex[T any](list []T, match func(*T) bool) int {
	only := -1
	for i := range list {
		if !match(&list[i]) {
			continue
		}
		if only >= 0 {
			return -1
		}
		only = i
	}
	return only
}

// closestShorterCostWindow is the longest of the windows that cap cost and are shorter than period, nil for none.
func closestShorterCostWindow(windows []tables.TableLimitWindow, period string) *tables.TableLimitWindow {
	var closest *tables.TableLimitWindow
	for i := range windows {
		w := &windows[i]
		if w.MaxCost != nil && periodLength(w.ResetPeriod) < periodLength(period) &&
			(closest == nil || periodLength(w.ResetPeriod) > periodLength(closest.ResetPeriod)) {
			closest = w
		}
	}
	return closest
}

// ownerUsage is the counter the limit's owner has saved on w, without usage when w is nil, there is none or a
// Reset Usage cleared it.
func ownerUsage(db *gorm.DB, w *tables.TableLimitWindow) (tables.TableLimitCounter, error) {
	if w == nil {
		return tables.TableLimitCounter{}, nil
	}
	var counters []tables.TableLimitCounter
	if err := db.Where("window_id = ? AND consumer_type = '' AND consumer_id = ''", w.ID).Limit(1).Find(&counters).Error; err != nil {
		return tables.TableLimitCounter{}, fmt.Errorf("read the usage of limit window %s: %w", w.ID, err)
	}
	if len(counters) == 0 {
		return tables.TableLimitCounter{}, nil
	}
	c := counters[0]
	if w.UsageResetAt != nil && (c.UsageResetAt == nil || c.UsageResetAt.Before(*w.UsageResetAt)) {
		return tables.TableLimitCounter{}, nil
	}
	return c, nil
}

// matchWindows returns, for each window of want, the stored window it is: the one whose ID it names, or
// for one that names none, the one on its period that no other names. nil is a new window, which one naming an
// ID that is not stored is only with newIDs.
func matchWindows(stored []tables.TableLimitWindow, want []tables.LimitWindowConfig, newIDs bool) ([]*tables.TableLimitWindow, error) {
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
		if w == nil && newIDs {
			continue
		}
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
