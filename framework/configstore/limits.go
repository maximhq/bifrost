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
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/queryscope"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// PlacedLimit is the limit an owner has at one place: a provider (nil for every provider) and a model
// (ModelConfigAllModels for every model). ResetUsage and NewWindowTakesShorterCost say what a save does with
// the usage of this limit alone; a read leaves them false. ResetUsage clears the usage of every window the
// limit keeps, ResetCostWindows that of the windows that cap cost after the save. NewWindowTakesShorterCost makes a window the save adds, when it caps cost, start with the cost
// counted on the closest shorter window that capped cost before the save, since that was spent in the new
// window's period too; without it, or with a reset, a new window starts at zero.
//
// NewID and NewWindowsTakeTheirIDs are for a caller whose limits have IDs of their own, as config.json's do. A
// limit the save makes takes NewID, when it is set. NewWindowsTakeTheirIDs makes a window under an ID the limit
// does not hold, which is refused otherwise. An ID that exists already is refused with ErrLimitIDTaken. Such a caller
// also knows which caps each window was made from: with NewWindowUsage set, a window the save adds starts with what its
// entry says, by reset period, and with nothing when it has none, in place of the rule for a cap that moves. MovedFrom is where
// the saved limit is now, for a save that gives it to another owner; the caller has both owners locked.
type PlacedLimit struct {
	Provider                  *string
	Model                     string
	Config                    tables.LimitConfig
	ResetUsage                bool
	ResetCostWindows          bool
	NewWindowTakesShorterCost bool
	NewID                     string
	NewWindowsTakeTheirIDs    bool
	NewWindowUsage            map[string]WindowUsage
	MovedFrom                 *tables.LimitPlace
}

// WindowUsage is where the usage of a new window comes from: for each unit it caps, a counter of the limit's owner, nil
// for none. One whose period would be over on the new window gives nothing.
type WindowUsage struct{ Cost, Tokens, Requests *tables.TableLimitCounter }

// resets reports whether the save clears the usage of w, one of l's windows.
func (l *PlacedLimit) resets(w *tables.LimitWindowConfig) bool {
	return l.ResetUsage || l.ResetCostWindows && w.Cost != nil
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
// window has passed since the old one's began. A window that was there keeps its own count when that is higher, and one whose
// period the same save made shorter, so that it is over, takes the usage in the period that is open then. A window ID the
// limit does not hold is refused with ErrLimitWindowNotFound. Turning calendar alignment on writes when, and each window's reset period until then, on the windows, which keeps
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
		owner := cmp.Or(l.MovedFrom, &tables.LimitPlace{Scope: scope, ScopeID: scopeID})
		var stored tables.TableLimit
		if err := dbForUpdate(tx.WithContext(ctx)).First(&stored, "id = ? AND scope = ? AND COALESCE(scope_id, '') = ?", limitID, owner.Scope, owner.ScopeID).Error; err != nil {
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
		row, write = &tables.TableLimit{ID: cmp.Or(l.NewID, uuid.NewString()), CreatedAt: now}, tx.WithContext(ctx).Create
	}
	row.Scope, row.ScopeID = scope, nil
	if scopeID != "" {
		row.ScopeID = &scopeID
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
		if err := markCalendarSwitch(tx.WithContext(ctx), row, now); err != nil {
			return "", s.parseGormError(err)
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
func markCalendarSwitch(db *gorm.DB, limit *tables.TableLimit, now time.Time) error {
	mark := map[string]any{"calendar_aligned_at": nil, "aligned_from_period": nil}
	if limit.CalendarAligned {
		mark = map[string]any{"calendar_aligned_at": now, "aligned_from_period": gorm.Expr("reset_period")}
	}
	return db.Model(&tables.TableLimitWindow{}).Where("limit_id = ?", limit.ID).UpdateColumns(mark).Error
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
	starts, cleared, err := newWindowUsage(db, limit, l, stored, matched, switched, now)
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
			// Inserted only, as a new limit's row is. Windows made together keep l's order, in which they are named.
			row, write = &tables.TableLimitWindow{ID: cmp.Or(want[i].ID, uuid.NewString()), LimitID: limit.ID, CreatedAt: now.Add(time.Duration(i) * time.Microsecond)}, db.Omit("Limit").Create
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
			if l.resets(&want[i]) {
				row.UsageResetAt = &now
			}
			row.UsageResetAt = cmp.Or(row.UsageResetAt, cleared[i])
		} else if l.resets(&want[i]) {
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
		start := ownPeriodStart(limit, row.ResetPeriod, row.ResetConfig, row.CreatedAt)
		if matched[i] != nil {
			held, err := ownerUsage(db, row)
			if err != nil {
				return err
			}
			// What it counted in the period now is in: nothing when the save made its period shorter and it is over.
			use := WindowUse(*row, limit.CalendarAligned, &held, nil, now)
			if c.Tokens <= use.Tokens && c.Requests <= use.Requests {
				continue
			}
			c.UsageResetAt, c.V2BudgetID, c.V2RateLimitID, c.PeriodsFrom = held.UsageResetAt, held.V2BudgetID, cmp.Or(held.V2RateLimitID, c.V2RateLimitID), held.PeriodsFrom
			c.Cost, c.Tokens, c.Requests = use.Cost, max(c.Tokens, use.Tokens), max(c.Requests, use.Requests)
			start = use.Start
			if cleared := time.Unix(0, use.ClearedAt).UTC(); held.WindowStart != nil && start.After(*held.WindowStart) && !cleared.Before(start) {
				c.UsageResetAt = &cleared // the end of its period cleared it
			} else if held.WindowStart != nil {
				start = *held.WindowStart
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
// cleared is when a Reset Usage last cleared what a new window takes over, nil for never: the new window keeps it, so a
// node that has not heard of that Reset Usage does not bring the usage back.
//
// Only the owner's counter is read. A limit counted per consumer can have one for each of any number of
// them, and a save does no work per consumer, so theirs have no row on a new window. A build that has what its
// consumers used go along does it in memory.
func newWindowUsage(db *gorm.DB, limit *tables.TableLimit, l *PlacedLimit, stored []tables.TableLimitWindow, matched []*tables.TableLimitWindow, switched bool, now time.Time) (starts []tables.TableLimitCounter, cleared []*time.Time, err error) {
	want := l.Config.Windows
	starts, cleared = make([]tables.TableLimitCounter, len(want)), make([]*time.Time, len(want))
	if l.ResetUsage {
		return starts, cleared, nil
	}
	// open reports whether the period used was counted in goes on in w.
	open := func(used *tables.TableLimitCounter, w *tables.LimitWindowConfig) bool {
		return used != nil && used.WindowStart != nil && limit.PeriodGoesOn(*used.WindowStart, w.Reset, w.ResetConfig, switched, now)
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
		var reset time.Time
		if used.UsageResetAt != nil {
			reset = *used.UsageResetAt
		}
		if since := from.CountsSince(*used.WindowStart, reset); c.UsageResetAt == nil || since.Before(*c.UsageResetAt) {
			c.UsageResetAt = &since
		}
	}
	if l.NewWindowUsage != nil {
		for i := range want {
			from := l.NewWindowUsage[want[i].Reset]
			if l.resets(&want[i]) {
				continue
			}
			if matched[i] == nil && open(from.Cost, &want[i]) {
				take(&starts[i], from.Cost, from.Cost.Cost, 0, 0)
			}
			if open(from.Tokens, &want[i]) {
				take(&starts[i], from.Tokens, 0, from.Tokens.Tokens, 0)
			}
			if open(from.Requests, &want[i]) {
				take(&starts[i], from.Requests, 0, 0, from.Requests.Requests)
			}
		}
		return starts, cleared, nil
	}
	for i := range want {
		if !l.NewWindowTakesShorterCost || l.resets(&want[i]) || matched[i] != nil || want[i].Cost == nil {
			continue
		}
		used, err := ownerUsage(db, closestShorterCostWindow(stored, want[i].Reset))
		if err != nil {
			return nil, nil, err
		}
		take(&starts[i], &used, used.Cost, 0, 0)
	}
	takes := make(map[int]bool, 2) // the new windows a cap goes to
	// moved returns the usage a cap takes along and the new window it goes to, -1 when it does not move to one.
	moved := func(had func(w *tables.TableLimitWindow) bool, has func(w *tables.LimitWindowConfig) bool) (used tables.TableLimitCounter, to int, err error) {
		from := onlyIndex(stored, had)
		if to = onlyIndex(want, has); from < 0 || to < 0 || matched[to] != nil && matched[to].ID == stored[from].ID || l.resets(&want[to]) {
			return used, -1, nil
		}
		if reset := stored[from].UsageResetAt; matched[to] == nil && (!takes[to] || reset == nil || cleared[to] != nil && reset.Before(*cleared[to])) {
			cleared[to], takes[to] = reset, true // the earliest when it takes over both caps, or it would drop the other's usage
		}
		if used, err = ownerUsage(db, &stored[from]); err != nil || !open(&used, &want[to]) {
			return used, -1, err
		}
		return used, to, nil
	}
	used, to, err := moved(func(w *tables.TableLimitWindow) bool { return w.MaxTokens != nil }, func(w *tables.LimitWindowConfig) bool { return w.Tokens != nil })
	if err != nil {
		return nil, nil, err
	}
	if to >= 0 {
		take(&starts[to], &used, 0, used.Tokens, 0)
	}
	used, to, err = moved(func(w *tables.TableLimitWindow) bool { return w.MaxRequests != nil }, func(w *tables.LimitWindowConfig) bool { return w.Requests != nil })
	if err != nil {
		return nil, nil, err
	}
	if to >= 0 {
		take(&starts[to], &used, 0, 0, used.Requests)
	}
	return starts, cleared, nil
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
		if w.MaxCost != nil && tables.PeriodLength(w.ResetPeriod) < tables.PeriodLength(period) &&
			(closest == nil || tables.PeriodLength(w.ResetPeriod) > tables.PeriodLength(closest.ResetPeriod)) {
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
	if usageCleared(w, &counters[0]) {
		return tables.TableLimitCounter{}, nil
	}
	return counters[0], nil
}

// usageCleared reports whether a Reset Usage of w cleared what c counted.
func usageCleared(w *tables.TableLimitWindow, c *tables.TableLimitCounter) bool {
	return w.UsageResetAt != nil && (c.UsageResetAt == nil || c.UsageResetAt.Before(*w.UsageResetAt))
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
		windows[w.LimitID] = append(windows[w.LimitID], windowConfig(w))
	}
	out := make(map[string][]PlacedLimit, len(scopeIDs))
	for i := range limits {
		l := &limits[i]
		held := windows[l.ID]
		slices.SortStableFunc(held, func(a, b tables.LimitWindowConfig) int {
			return cmp.Compare(tables.PeriodLength(a.Reset), tables.PeriodLength(b.Reset))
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

// UpdateOwnerOverride changes the raised cap the owner of a limit has on its window windowID: change gets the window's cost
// cap as a budget, read under the window's lock, and sets or clears the override on it. An override for a number of
// cycles counts from the period open now, so every node derives the same number left. It returns the budget as saved, as
// ModelConfigFromLimit shows it, or ErrNotFound when there is no such window or it caps no cost; a refusal of change saves
// nothing and is returned as it is.
func (s *RDBConfigStore) UpdateOwnerOverride(ctx context.Context, windowID string, change func(*tables.TableBudget) error, tx ...*gorm.DB) (*tables.TableBudget, error) {
	if len(tx) == 0 || tx[0] == nil {
		var saved *tables.TableBudget
		err := s.DB().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			var err error
			saved, err = s.UpdateOwnerOverride(ctx, windowID, change, tx)
			return err
		})
		return saved, err
	}
	db := tx[0].WithContext(ctx)
	window, err := s.lockLimitWindow(ctx, db, windowID)
	if err != nil {
		return nil, err
	}
	var limit tables.TableLimit
	if err := db.First(&limit, "id = ?", window.LimitID).Error; err != nil {
		return nil, s.parseGormError(err)
	}
	uses, err := savedLimitUse(db, []tables.TableLimit{limit})
	if err != nil {
		return nil, err
	}
	budgets := ModelConfigFromLimit(&limit, uses[limit.ID]).Budgets
	at := slices.IndexFunc(budgets, func(b tables.TableBudget) bool { return b.ID == windowID })
	if at < 0 {
		return nil, ErrNotFound
	}
	b := &budgets[at]
	if err := change(b); err != nil {
		return nil, err
	}
	if !b.HasActiveOverride() {
		return b, s.DeleteLimitOverride(ctx, db, windowID, "", "")
	}
	if err := b.SetOverrideAt(b.OverrideAmount, b.OverrideMode, b.OverrideCyclesRemaining, b.WindowStart(time.Now())); err != nil {
		return nil, err
	}
	return b, s.SaveLimitOverride(ctx, db, &tables.TableLimitOverride{WindowID: windowID, Amount: b.OverrideAmount, Mode: b.OverrideMode,
		CyclesRemaining: b.OverrideCyclesRemaining, CyclesTotal: b.OverrideCyclesTotal, AnchorReset: b.OverrideAnchorReset})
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

// ModelConfigsAreLimits reports whether the model configs of scope are stored as limits with windows. The rows such a
// scope's configs, budgets and rate limits had before stay in their tables, where nothing reads, lists or charges them.
func ModelConfigsAreLimits(scope string) bool {
	return slices.Contains(LimitModelConfigScopes(), scope)
}

// limitModelConfigScopes are the scopes ModelConfigsAreLimits names, an unset one being the global scope, and
// modelConfigOwnerTables the owners of those RegisterModelConfigOwner added.
var (
	limitModelConfigScopesMu sync.RWMutex
	limitModelConfigScopes   = []string{tables.ModelConfigScopeGlobal, "", tables.ModelConfigScopeVirtualKey}
	modelConfigOwnerTables   []modelConfigOwner
)

// modelConfigOwner is a kind of owner RegisterModelConfigOwner added: the scope of its model configs, and the table that
// has a row per owner.
type modelConfigOwner struct{ scope, table string }

// LimitModelConfigScopes lists the scopes ModelConfigsAreLimits names. The caller does not change it.
func LimitModelConfigScopes() []string {
	limitModelConfigScopesMu.RLock()
	defer limitModelConfigScopesMu.RUnlock()
	return limitModelConfigScopes
}

// RegisterLimitModelConfigScope adds scope to those ModelConfigsAreLimits names, for a build whose upgrade converts the
// model configs of a scope of its own (ConvertV2Limits). The scope's rows in the model config table are kept rows then, so
// the build converts them before anything reads them.
func RegisterLimitModelConfigScope(scope string) {
	limitModelConfigScopesMu.Lock()
	defer limitModelConfigScopesMu.Unlock()
	if !slices.Contains(limitModelConfigScopes, scope) {
		limitModelConfigScopes = append(slices.Clone(limitModelConfigScopes), scope)
	}
}

// RegisterModelConfigOwner is RegisterLimitModelConfigScope for a scope whose owners have limits of their own as well, on
// every provider or on one. Those are the scope's limits on every model: they are set with the owner, and no model config
// shows them (LimitIsModelConfig). ownerTable has the owners by ID: a model config of one that is gone limited nobody, so
// it takes no rate limit from another owner.
func RegisterModelConfigOwner(scope, ownerTable string) {
	RegisterLimitModelConfigScope(scope)
	limitModelConfigScopesMu.Lock()
	defer limitModelConfigScopesMu.Unlock()
	if !slices.ContainsFunc(modelConfigOwnerTables, func(o modelConfigOwner) bool { return o.scope == scope }) {
		modelConfigOwnerTables = append(slices.Clone(modelConfigOwnerTables), modelConfigOwner{scope: scope, table: ownerTable})
	}
}

// modelConfigOwners lists the owners RegisterModelConfigOwner added. The caller does not change it.
func modelConfigOwners() []modelConfigOwner {
	limitModelConfigScopesMu.RLock()
	defer limitModelConfigScopesMu.RUnlock()
	return modelConfigOwnerTables
}

// modelConfigOwnerTable returns the table RegisterModelConfigOwner was given for scope, "" for a scope it did not add.
func modelConfigOwnerTable(scope string) string {
	owners := modelConfigOwners()
	if i := slices.IndexFunc(owners, func(o modelConfigOwner) bool { return o.scope == scope }); i >= 0 {
		return owners[i].table
	}
	return ""
}

// LimitIsModelConfig reports whether the limit of scope on model is a model config to callers. The one a registered
// owner has on every model is not (RegisterModelConfigOwner): it is the owner's own, which is set with the owner. A place
// holds one limit, so a model config there would replace it without a word. The API refuses such a model config, and
// config.json leaves it out and says so.
func LimitIsModelConfig(scope, model string) bool {
	return ModelConfigsAreLimits(scope) && !(model == tables.ModelConfigAllModels && modelConfigOwnerTable(scope) != "")
}

// limitsOfModelConfigs narrows a query of limits to those LimitIsModelConfig names.
func limitsOfModelConfigs(q *gorm.DB) *gorm.DB {
	q = q.Where("scope IN ?", LimitModelConfigScopes())
	for _, owner := range modelConfigOwners() {
		q = q.Where("(scope <> ? OR model <> ?)", owner.scope, tables.ModelConfigAllModels)
	}
	return q
}

// KeptLimits names the rows a build's own limits with windows were made from, where they are not a model config's or a
// provider's: the budgets and rate limits that the budget_id and the rate_limit_id of a row in these tables name, and the
// model configs of these scopes, with theirs. The rows of BudgetLinks and RateLimitLinks do nothing but tie one to an owner,
// so releasing it (ReleaseKeptLimits) deletes them, where a row of the other two only stops naming it. Migration is the step
// that made the limits. Once it has run in a database the rows stay there and hold nobody; until then they still do.
type KeptLimits struct {
	Migration                                     string
	Budgets, BudgetLinks                          []string
	RateLimits, RateLimitLinks, ModelConfigScopes []string
}

// registeredKeptLimits are what RegisterKeptLimits was given.
var (
	registeredKeptLimitsMu sync.RWMutex
	registeredKeptLimits   []KeptLimits
)

// RegisterKeptLimits adds kept to the rows WithoutKeptBudgets, WithoutKeptRateLimits and WithoutKeptModelConfigs leave out
// and ReleaseKeptLimits releases. A build calls it before it opens a config store.
func RegisterKeptLimits(kept KeptLimits) {
	registeredKeptLimitsMu.Lock()
	defer registeredKeptLimitsMu.Unlock()
	registeredKeptLimits = append(slices.Clone(registeredKeptLimits), kept)
}

// poolKeptLimits is the gorm plugin that holds which registered rows a database keeps.
type poolKeptLimits struct{ KeptLimits }

// keptLimitsPlugin is the name poolKeptLimits has among the plugins of a pool.
const keptLimitsPlugin = "bifrost:kept_limits"

// Name implements gorm.Plugin.
func (*poolKeptLimits) Name() string { return keptLimitsPlugin }

// Initialize implements gorm.Plugin.
func (*poolKeptLimits) Initialize(*gorm.DB) error { return nil }

// FollowKeptLimits reads which of the registered rows db's database keeps, and has every read through db leave those out.
// The config store calls it on each pool it opens. A build's steps run on a pool of their own and the config store opens
// its next one after them (RefreshConnectionPool), so what a pool found stays true and no read has to ask again.
func FollowKeptLimits(ctx context.Context, db *gorm.DB) error {
	registeredKeptLimitsMu.RLock()
	registered := registeredKeptLimits
	registeredKeptLimitsMu.RUnlock()
	if len(registered) == 0 {
		return nil
	}
	steps := make([]string, 0, len(registered))
	for i := range registered {
		steps = append(steps, registered[i].Migration)
	}
	var ran []string
	if err := db.WithContext(ctx).Table("migrations").Where("id IN ?", steps).Pluck("id", &ran).Error; err != nil {
		return fmt.Errorf("read which limits were made from rows that are kept: %w", err)
	}
	var kept poolKeptLimits
	for _, r := range registered {
		if slices.Contains(ran, r.Migration) {
			kept.Budgets = append(kept.Budgets, r.Budgets...)
			kept.BudgetLinks = append(kept.BudgetLinks, r.BudgetLinks...)
			kept.RateLimits = append(kept.RateLimits, r.RateLimits...)
			kept.RateLimitLinks = append(kept.RateLimitLinks, r.RateLimitLinks...)
			kept.ModelConfigScopes = append(kept.ModelConfigScopes, r.ModelConfigScopes...)
		}
	}
	delete(db.Plugins, keptLimitsPlugin)
	return db.Use(&kept)
}

// keptLimitsOf returns the registered rows that the database of q keeps, none for a pool FollowKeptLimits was not called on.
func keptLimitsOf(q *gorm.DB) KeptLimits {
	if kept, ok := q.Plugins[keptLimitsPlugin].(*poolKeptLimits); ok {
		return kept.KeptLimits
	}
	return KeptLimits{}
}

// VisibleLimits returns what narrows a read of limits to the ones ctx's caller may see as model configs, nil for no
// restriction. A QueryScope is written for the model config table; the limits have the columns it reads, so they are
// read under that table's name, and its conditions test the rows the read goes through.
func VisibleLimits(ctx context.Context) func(*gorm.DB) *gorm.DB {
	scope := queryscope.FromContext(ctx)
	if scope == nil {
		return nil
	}
	return func(q *gorm.DB) *gorm.DB { return scope(q.Table("governance_limits AS governance_model_configs")) }
}

// ModelConfigFromLimit is the model config, with its budgets and rate limit, that shows limit to a caller that knows
// limits as those: tables.V2FromLimit, under the limit's ID. tables.V2LimitEdit is the way back.
func ModelConfigFromLimit(limit *tables.TableLimit, windows []tables.LimitWindowUse) tables.TableModelConfig {
	shown := tables.V2FromLimit(limit, windows)
	mc := tables.TableModelConfig{ID: limit.ID, ModelName: limit.Model, Provider: limit.Provider, Scope: limit.Scope, ScopeID: limit.ScopeID,
		CalendarAligned: limit.CalendarAligned, Budgets: shown.Budgets, RateLimit: shown.RateLimit, CreatedAt: limit.CreatedAt, UpdatedAt: limit.UpdatedAt}
	for i := range mc.Budgets {
		mc.Budgets[i].ModelConfigID = &limit.ID
	}
	if mc.RateLimit != nil {
		mc.RateLimitID = &mc.RateLimit.ID
	}
	return mc
}

// ModelConfigsFromLimits reads the limits LimitIsModelConfig names as model configs, in ID order, with the usage last
// saved. Each of narrow adds what else a limit must match, a nil one nothing.
func ModelConfigsFromLimits(ctx context.Context, db *gorm.DB, narrow ...func(*gorm.DB) *gorm.DB) ([]tables.TableModelConfig, error) {
	db = db.WithContext(ctx)
	return shownLimits(db, modelConfigLimits(db, narrow))
}

// modelConfigLimits selects the limits LimitIsModelConfig names that match each of narrow.
func modelConfigLimits(db *gorm.DB, narrow []func(*gorm.DB) *gorm.DB) *gorm.DB {
	q := limitsOfModelConfigs(db)
	for _, by := range narrow {
		if by != nil {
			q = by(q)
		}
	}
	return q
}

// LimitUse is a limit with its windows, in the order they were made, each with what the limit's owner used of it when
// that was last saved, and the owner's raised cap.
type LimitUse struct {
	tables.TableLimit
	Windows []tables.LimitWindowUse
}

// OwnerLimitUses reads every limit of these owners of scope, in ID order. It is for a caller that shows a limit to more
// than its owner; WindowUse gives what somebody else used of a window.
func OwnerLimitUses(ctx context.Context, db *gorm.DB, scope string, ids []string) ([]LimitUse, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	db = db.WithContext(ctx)
	return limitUses(db, db.Where("scope = ?", scope).Where(queryscope.InStrings(db, "COALESCE(scope_id, '')", ids)))
}

// limitUses reads the limits q selects, in ID order.
func limitUses(db, q *gorm.DB) ([]LimitUse, error) {
	var limits []tables.TableLimit
	if err := q.Order("id").Find(&limits).Error; err != nil || len(limits) == 0 {
		return nil, err
	}
	windows, err := savedLimitUse(db, limits)
	if err != nil {
		return nil, err
	}
	out := make([]LimitUse, len(limits))
	for i := range limits {
		out[i] = LimitUse{TableLimit: limits[i], Windows: windows[limits[i].ID]}
	}
	return out, nil
}

// shownLimits reads the limits q selects as model configs, in ID order, with the usage last saved.
func shownLimits(db, q *gorm.DB) ([]tables.TableModelConfig, error) {
	limits, err := limitUses(db, q)
	if err != nil || len(limits) == 0 {
		return nil, err
	}
	ids := make([]string, len(limits))
	for i := range limits {
		ids[i] = limits[i].ID
	}
	// The hashes config.json's entries had are kept with the IDs of the rows they were on.
	var rows []tables.TableLimitV2Row
	if err := db.Where(queryscope.InStrings(db, "limit_id", ids)).Where("config_hash IS NOT NULL").Find(&rows).Error; err != nil {
		return nil, err
	}
	hashes := make(map[string][]tables.TableLimitV2Row, len(rows))
	for _, row := range rows {
		hashes[row.LimitID] = append(hashes[row.LimitID], row)
	}
	out := make([]tables.TableModelConfig, len(limits))
	for i := range limits {
		out[i] = ModelConfigFromLimit(&limits[i].TableLimit, limits[i].Windows)
		for _, row := range hashes[limits[i].ID] {
			switch row.Kind {
			case tables.V2KindModelConfig:
				out[i].ConfigHash = *row.ConfigHash
			case tables.V2KindRateLimit:
				if out[i].RateLimit != nil {
					out[i].RateLimit.ConfigHash = *row.ConfigHash
				}
			case tables.V2KindBudget:
				for j := range out[i].Budgets {
					if b := &out[i].Budgets[j]; row.WindowID != nil && *row.WindowID == b.ID {
						b.ConfigHash = *row.ConfigHash
					}
				}
			}
		}
	}
	return out, nil
}

// StoredLimit is a limit with its windows, in the order they were made, the record of the v2 rows it came from, and the
// saved counters of its owner, without those a Reset Usage cleared.
type StoredLimit struct {
	tables.TableLimit
	Windows  []tables.TableLimitWindow
	V2Rows   []tables.TableLimitV2Row
	Counters []tables.TableLimitCounter
}

// LockScopeLimits returns the limits of every owner of scopes in ID order, locked for the rest of tx. It is for a caller
// that works out what all of them become from another source, as the config.json sync does. The provider rows are locked
// first, as a save of a provider's limit and a provider delete lock theirs before the limit: the caller may write one
// (ReleaseKeptLimits) with the limits locked, which would deadlock with them otherwise. Owners with a row of their own
// are locked by the caller before, as in SaveOwnerLimits. Of scopes with many owners, scopeIDs names the ones wanted;
// nil is all.
func LockScopeLimits(ctx context.Context, tx *gorm.DB, scopeIDs []string, scopes ...string) ([]StoredLimit, error) {
	db := tx.WithContext(ctx)
	var providers []uint
	if err := dbForUpdate(db).Model(&tables.TableProvider{}).Order("name").Pluck("id", &providers).Error; err != nil {
		return nil, err
	}
	var limits []tables.TableLimit
	q := dbForUpdate(db).Where("scope IN ?", scopes)
	if scopeIDs != nil {
		q = q.Where(queryscope.InStrings(db, "COALESCE(scope_id, '')", scopeIDs))
	}
	if err := q.Order("id").Find(&limits).Error; err != nil {
		return nil, err
	}
	out, ids, at := make([]StoredLimit, len(limits)), make([]string, len(limits)), make(map[string]int, len(limits))
	for i := range limits {
		out[i].TableLimit, ids[i], at[limits[i].ID] = limits[i], limits[i].ID, i
	}
	var windows []tables.TableLimitWindow
	if err := db.Where(queryscope.InStrings(db, "limit_id", ids)).Order("created_at, id").Find(&windows).Error; err != nil {
		return nil, err
	}
	limitOf, windowIDs := make(map[string]int, len(windows)), make([]string, len(windows))
	for i, w := range windows {
		l := at[w.LimitID]
		out[l].Windows = append(out[l].Windows, w)
		limitOf[w.ID], windowIDs[i] = l, w.ID
	}
	var rows []tables.TableLimitV2Row
	if err := db.Where(queryscope.InStrings(db, "limit_id", ids)).Order("kind, v2_id").Find(&rows).Error; err != nil {
		return nil, err
	}
	for _, row := range rows {
		out[at[row.LimitID]].V2Rows = append(out[at[row.LimitID]].V2Rows, row)
	}
	var counters []tables.TableLimitCounter
	if err := db.Where("consumer_type = '' AND consumer_id = ''").Where(queryscope.InStrings(db, "window_id", windowIDs)).Find(&counters).Error; err != nil {
		return nil, err
	}
	for i := range counters {
		c, l := &counters[i], &out[limitOf[counters[i].WindowID]]
		if !slices.ContainsFunc(l.Windows, func(w tables.TableLimitWindow) bool { return w.ID == c.WindowID && usageCleared(&w, c) }) {
			l.Counters = append(l.Counters, *c)
		}
	}
	return out, nil
}

// LimitScopeIDsOf returns the owners in scope whose limits have one of these IDs, or a window or an entry of version 2 with
// one of them.
func LimitScopeIDsOf(ctx context.Context, tx *gorm.DB, scope string, ids []string) ([]string, error) {
	db := tx.WithContext(ctx)
	var owners []string
	// One list of limits, not three with an OR between them, for which Postgres goes through every limit of the scope.
	err := db.Model(&tables.TableLimit{}).Where("scope = ? AND scope_id IS NOT NULL", scope).Where("id IN (? UNION ALL ? UNION ALL ?)",
		db.Model(&tables.TableLimit{}).Select("id").Where(queryscope.InStrings(db, "id", ids)),
		db.Model(&tables.TableLimitWindow{}).Select("limit_id").Where(queryscope.InStrings(db, "id", ids)),
		db.Model(&tables.TableLimitV2Row{}).Select("limit_id").Where("kind IN ?", []string{tables.V2KindBudget, tables.V2KindRateLimit, tables.V2KindModelConfig}).
			Where(queryscope.InStrings(db, "v2_id", ids))).Distinct().Pluck("scope_id", &owners).Error
	return owners, err
}

// ReleaseKeptLimits lets other owners have the budgets and rate limits with these IDs again: a kept row that names one
// would leave it out of every read (WithoutKeptBudgets, WithoutKeptRateLimits), so it no longer does. What the row had
// counted belongs to the limit it became, so it starts at zero. An ID no kept row names is left as it is.
func ReleaseKeptLimits(ctx context.Context, tx *gorm.DB, budgetIDs, rateLimitIDs []string) error {
	db, now := tx.WithContext(ctx), time.Now().UTC()
	kept := keptLimitsOf(db)
	if len(budgetIDs) > 0 {
		released := map[string]any{"model_config_id": nil, "virtual_key_id": nil, "provider_config_id": nil, "current_usage": 0, "last_reset": now, "usage_reset_epoch": 0,
			"override_amount": 0, "override_mode": "", "override_cycles_remaining": 0, "override_cycles_total": 0, "override_anchor_reset": nil}
		config, provider := keptBudgetHolders(db)
		held := db.Session(&gorm.Session{NewDB: true}).Where("EXISTS (?)", config).
			Or("virtual_key_id IS NOT NULL OR provider_config_id IS NOT NULL").Or("EXISTS (?)", provider)
		if row := keptRowOfBudget(db); row != nil {
			held = held.Or("EXISTS (?)", row)
		}
		for _, owner := range limitOwners {
			released[owner.budgetColumn], held = nil, held.Or(owner.budgetColumn+" IS NOT NULL")
		}
		if err := db.Model(&tables.TableBudget{}).Where(queryscope.InStrings(db, "id", budgetIDs)).Where(held).UpdateColumns(released).Error; err != nil {
			return err
		}
		if err := db.Model(&tables.TableProvider{}).Where(queryscope.InStrings(db, "budget_id", budgetIDs)).UpdateColumn("budget_id", nil).Error; err != nil {
			return err
		}
		for _, table := range kept.Budgets {
			if err := db.Table(table).Where(queryscope.InStrings(db, "budget_id", budgetIDs)).UpdateColumn("budget_id", nil).Error; err != nil {
				return err
			}
		}
		for _, table := range kept.BudgetLinks {
			if err := db.Table(table).Where(queryscope.InStrings(db, "budget_id", budgetIDs)).Delete(map[string]any{}).Error; err != nil {
				return err
			}
		}
	}
	if len(rateLimitIDs) == 0 {
		return nil
	}
	held := db.Session(&gorm.Session{NewDB: true})
	for _, holder := range keptRateLimitHolders(db) {
		held = held.Or("EXISTS (?)", holder().Select("1").Where("rate_limit_id = governance_rate_limits.id"))
	}
	if row := keptRowNaming(db, slices.Concat(kept.RateLimits, kept.RateLimitLinks), "rate_limit_id", "governance_rate_limits.id"); row != nil {
		held = held.Or("EXISTS (?)", row)
	}
	if err := db.Model(&tables.TableRateLimit{}).Where(queryscope.InStrings(db, "id", rateLimitIDs)).Where(held).
		UpdateColumns(map[string]any{"token_current_usage": 0, "token_last_reset": now, "token_usage_reset_epoch": 0,
			"request_current_usage": 0, "request_last_reset": now, "request_usage_reset_epoch": 0}).Error; err != nil {
		return err
	}
	for _, holder := range keptRateLimitHolders(db) {
		if err := holder().Where(queryscope.InStrings(db, "rate_limit_id", rateLimitIDs)).UpdateColumn("rate_limit_id", nil).Error; err != nil {
			return err
		}
	}
	for _, table := range kept.RateLimits {
		if err := db.Table(table).Where(queryscope.InStrings(db, "rate_limit_id", rateLimitIDs)).UpdateColumn("rate_limit_id", nil).Error; err != nil {
			return err
		}
	}
	for _, table := range kept.RateLimitLinks {
		if err := db.Table(table).Where(queryscope.InStrings(db, "rate_limit_id", rateLimitIDs)).Delete(map[string]any{}).Error; err != nil {
			return err
		}
	}
	return nil
}

// BudgetsOfLimits reads the budgets of the model configs ModelConfigsFromLimits reads, in the order they were made and
// those made at one time by limit. It reads nothing of a limit or a window without one.
func BudgetsOfLimits(ctx context.Context, db *gorm.DB, narrow ...func(*gorm.DB) *gorm.DB) ([]tables.TableBudget, error) {
	db = db.WithContext(ctx)
	return listedBudgets(db, modelConfigLimits(db, narrow))
}

// RateLimitsOfLimits does for rate limits what BudgetsOfLimits does for budgets.
func RateLimitsOfLimits(ctx context.Context, db *gorm.DB, narrow ...func(*gorm.DB) *gorm.DB) ([]tables.TableRateLimit, error) {
	db = db.WithContext(ctx)
	return listedRateLimits(db, modelConfigLimits(db, narrow))
}

// listedWindow is a window as the lists of budgets and rate limits read it: with its limit, and the counter and the raised
// cap of the limit's owner, which are empty when there is none. Of each it has the columns the list shows.
type listedWindow struct {
	tables.TableLimitWindow
	ConfigHash string                    // the hash config.json's entry had, of the row the list shows
	Of         tables.TableLimit         `gorm:"embedded;embeddedPrefix:l_"`
	Counter    tables.TableLimitCounter  `gorm:"embedded;embeddedPrefix:c_"`
	Raise      tables.TableLimitOverride `gorm:"embedded;embeddedPrefix:o_"`
}

// use is the window with what its limit's owner used of it, as savedLimitUse has it.
func (w *listedWindow) use(now time.Time) tables.LimitWindowUse {
	raise := &w.Raise
	if raise.WindowID == "" {
		raise = nil
	}
	return WindowUse(w.TableLimitWindow, w.Of.CalendarAligned, &w.Counter, raise, now)
}

// withoutWorkers runs read on db, on Postgres in a transaction whose statements take no parallel workers. Postgres keeps the
// hash tables of a parallel join in /dev/shm, of which a container has 64 MB by default, and a statement fails when what is
// left there is too little for it, so two reads of every limit at one time could not both be answered.
func withoutWorkers(db *gorm.DB, read func(db *gorm.DB) error) error {
	if db.Dialector.Name() != "postgres" {
		return read(db)
	}
	return db.Transaction(func(tx *gorm.DB) error {
		// SET LOCAL lasts until the transaction ends, so the pooled connection goes back as it was.
		if err := tx.Exec("SET LOCAL max_parallel_workers_per_gather = 0").Error; err != nil {
			return err
		}
		return read(tx)
	})
}

// listedWindows reads the windows that match capped, of the limits that limits selects, with columns beside those every
// list needs, in order, which has a window's ID last. from says which row of kind a config hash is kept with. One statement
// reads all of it, since a list can be of every limit there is. Rows without a hash are joined too: Postgres would go through
// the ones that have a hash again for each window while its statistics know of none.
func listedWindows(db, limits *gorm.DB, capped, columns, order, kind, from string) ([]*listedWindow, error) {
	var read []*listedWindow
	err := withoutWorkers(db, func(db *gorm.DB) error {
		return db.Table("governance_limit_windows AS w").
			Joins("JOIN (?) AS l ON l.id = w.limit_id", limits.Model(&tables.TableLimit{})).
			Joins("LEFT JOIN governance_limit_counters AS c ON c.window_id = w.id AND c.consumer_type = '' AND c.consumer_id = ''").
			Joins("LEFT JOIN governance_limit_overrides AS o ON o.window_id = w.id AND o.consumer_type = '' AND o.consumer_id = ''").
			Joins("LEFT JOIN governance_limit_v2_rows AS h ON h.kind = ? AND "+from, kind).
			Select("w.id, w.limit_id, w.reset_period, w.reset_config, w.usage_reset_at, w.calendar_aligned_at, w.aligned_from_period, w.created_at, " +
				"l.id AS l_id, l.calendar_aligned AS l_calendar_aligned, l.updated_at AS l_updated_at, h.config_hash, " +
				"c.window_start AS c_window_start, c.usage_reset_at AS c_usage_reset_at, c.periods_from AS c_periods_from, " + columns).
			Where(capped).Order(order).Find(&read).Error
	})
	windows := read[:0]
	for _, w := range read {
		if last := len(windows) - 1; last >= 0 && windows[last].ID == w.ID {
			windows[last].ConfigHash = max(windows[last].ConfigHash, w.ConfigHash) // more than one row became this window
			continue
		}
		windows = append(windows, w)
	}
	return windows, err
}

// listedBudgets reads the budgets that show the limits that limits selects, as BudgetsOfLimits does.
func listedBudgets(db, limits *gorm.DB) ([]tables.TableBudget, error) {
	windows, err := listedWindows(db, limits, "w.max_cost IS NOT NULL", "w.max_cost, l.scope AS l_scope, l.scope_id AS l_scope_id, c.cost AS c_cost, "+
		"o.window_id AS o_window_id, o.amount AS o_amount, o.mode AS o_mode, o.cycles_total AS o_cycles_total, o.anchor_reset AS o_anchor_reset", "w.created_at, l.id, w.id",
		tables.V2KindBudget, "h.window_id = w.id")
	if err != nil {
		return nil, err
	}
	budgets, now := make([]tables.TableBudget, len(windows)), time.Now().UTC()
	for i, w := range windows {
		limit := w.Of // a copy: the budget points at the limit's ID, and would keep the window in memory with it
		shown := ModelConfigFromLimit(&limit, []tables.LimitWindowUse{w.use(now)})
		if OwnerLimitIsStored(w.Of.Scope) {
			nameBudgetOwner(&shown)
		}
		budgets[i] = shown.Budgets[0]
		budgets[i].ConfigHash = w.ConfigHash
	}
	return budgets, nil
}

// listedRateLimits reads the rate limits that show the limits that limits selects, as RateLimitsOfLimits does.
func listedRateLimits(db, limits *gorm.DB) ([]tables.TableRateLimit, error) {
	windows, err := listedWindows(db, limits, "w.max_tokens IS NOT NULL OR w.max_requests IS NOT NULL", "w.max_tokens, w.max_requests, "+
		"l.exclude_cached_read_tokens AS l_exclude_cached_read_tokens, l.created_at AS l_created_at, c.tokens AS c_tokens, c.requests AS c_requests", "l.created_at, l.id, w.created_at, w.id",
		tables.V2KindRateLimit, "h.limit_id = l.id")
	if err != nil {
		return nil, err
	}
	rateLimits, now := make([]tables.TableRateLimit, 0, len(windows)), time.Now().UTC()
	for len(windows) > 0 {
		limit, hash := &windows[0].Of, windows[0].ConfigHash
		var uses []tables.LimitWindowUse
		for len(windows) > 0 && windows[0].LimitID == limit.ID {
			uses, windows = append(uses, windows[0].use(now)), windows[1:]
		}
		shown := tables.V2FromLimit(limit, uses).RateLimit
		shown.ConfigHash = hash
		rateLimits = append(rateLimits, *shown)
	}
	return rateLimits, nil
}

// savedLimitUse returns the windows of limits, by limit ID and in the order they were made, each with the usage saved for
// the limit's owner and the owner's raised cap.
func savedLimitUse(db *gorm.DB, limits []tables.TableLimit) (map[string][]tables.LimitWindowUse, error) {
	ids := make([]string, len(limits))
	for i := range limits {
		ids[i] = limits[i].ID
	}
	var windows []tables.TableLimitWindow
	if err := db.Where(queryscope.InStrings(db, "limit_id", ids)).Order("created_at, id").Find(&windows).Error; err != nil {
		return nil, err
	}
	windowIDs := make([]string, len(windows))
	for i := range windows {
		windowIDs[i] = windows[i].ID
	}
	var counters []tables.TableLimitCounter
	if err := db.Where(queryscope.InStrings(db, "window_id", windowIDs)).Where("consumer_type = '' AND consumer_id = ''").Find(&counters).Error; err != nil {
		return nil, err
	}
	counterOf := make(map[string]*tables.TableLimitCounter, len(counters))
	for i := range counters {
		counterOf[counters[i].WindowID] = &counters[i]
	}
	var overrides []tables.TableLimitOverride
	if err := db.Where(queryscope.InStrings(db, "window_id", windowIDs)).Where("consumer_type = '' AND consumer_id = ''").Find(&overrides).Error; err != nil {
		return nil, err
	}
	overrideOf := make(map[string]*tables.TableLimitOverride, len(overrides))
	for i := range overrides {
		overrideOf[overrides[i].WindowID] = &overrides[i]
	}
	aligned := make(map[string]bool, len(limits))
	for i := range limits {
		aligned[limits[i].ID] = limits[i].CalendarAligned
	}
	now := time.Now().UTC()
	out := make(map[string][]tables.LimitWindowUse, len(limits))
	for _, w := range windows {
		out[w.LimitID] = append(out[w.LimitID], WindowUse(w, aligned[w.LimitID], counterOf[w.ID], overrideOf[w.ID], now))
	}
	return out, nil
}

// WindowUse is w with what counter, the row saved for the limit's owner or for one of its consumers, or nil, says was used
// of it in the period now is in: nothing without a row, once that period has ended, or when the row was last cleared before
// the window's Reset Usage. aligned is whether w's limit is calendar aligned.
func WindowUse(w tables.TableLimitWindow, aligned bool, counter *tables.TableLimitCounter, override *tables.TableLimitOverride, now time.Time) tables.LimitWindowUse {
	use := tables.LimitWindowUse{TableLimitWindow: w, Override: override}
	calendar := aligned && tables.IsCalendarAlignableDuration(w.ResetPeriod)
	anchor, length := w.CreatedAt, tables.ResetLength(w.ResetPeriod)
	if counter != nil && counter.PeriodsFrom != nil {
		anchor = *counter.PeriodsFrom
	}
	current := tables.RollingWindowStart(anchor, length, now)
	if calendar {
		current = tables.GetCalendarPeriodStart(w.ResetPeriod, now, w.ResetConfig.QuarterStart())
	}
	if counter != nil && counter.WindowStart != nil {
		use.Cost, use.Tokens, use.Requests, use.Start = counter.Cost, counter.Tokens, counter.Requests, *counter.WindowStart
		if _, boundary, ok := w.CarriedPeriod(anchor); ok && use.Start.Before(boundary) {
			use.Start = boundary
		}
		if counter.UsageResetAt != nil {
			use.ClearedAt = counter.UsageResetAt.UnixNano()
		}
		if calendar && current.After(use.Start) || !calendar && length > 0 && tables.RollingResetDue(anchor, use.Start, current, length) {
			use.Cost, use.Tokens, use.Requests, use.Start, use.ClearedAt = 0, 0, 0, current, max(use.ClearedAt, current.UnixNano())
		}
	} else {
		use.Start = current
	}
	if w.UsageResetAt != nil && w.UsageResetAt.UnixNano() > use.ClearedAt {
		use.Cost, use.Tokens, use.Requests, use.ClearedAt = 0, 0, 0, w.UsageResetAt.UnixNano()
	}
	return use
}

// ModelConfigLimitEdit is what a save changes of a model config that is stored as a limit: its budgets and rate limit,
// and whether the usage of the windows that cap cost is cleared.
type ModelConfigLimitEdit struct {
	tables.V2LimitEdit
	ResetUsage bool
}

// SaveModelConfigLimit saves mc, whose scope ModelConfigsAreLimits names, as a limit in tx, and returns it as it is then
// stored, or nil when edit leaves it no cap: a limit without one is deleted, or never made. mc gives the owner and the
// place, and edit the caps. With create it is a new limit under mc's ID; without, the stored one mc.ID names, ErrNotFound when it is
// gone. What edit leaves out is taken from the limit as tx reads it, locked, so of two edits at once none undoes the other.
// It errors as saving mc's own row did for a model config the table refuses, and saves limits by the rules of
// SaveOwnerLimits otherwise.
func SaveModelConfigLimit(ctx context.Context, store ConfigStore, tx *gorm.DB, mc *tables.TableModelConfig, edit ModelConfigLimitEdit, create bool) (*tables.TableModelConfig, error) {
	if tx == nil {
		return nil, fmt.Errorf("SaveModelConfigLimit requires the caller's transaction, got nil tx")
	}
	if err := mc.BeforeSave(tx); err != nil {
		return nil, err
	}
	db := tx.WithContext(ctx)
	// The key comes before the provider, as in every save of a key.
	if mc.Scope == tables.ModelConfigScopeVirtualKey {
		// No foreign key ties a limit to its key, so the key is held until the limit is saved: a delete waits, or the
		// key is gone and the save finds none.
		var key tables.TableVirtualKey
		if err := dbForUpdate(db).Select("id").First(&key, "id = ?", derefStr(mc.ScopeID)).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil, ErrNotFound
			}
			return nil, err
		}
	}
	if mc.Provider != nil {
		if err := HoldProviders(ctx, tx, *mc.Provider); err != nil {
			return nil, err
		}
	}
	placed := PlacedLimit{Provider: mc.Provider, Model: mc.ModelName, NewWindowTakesShorterCost: true, ResetCostWindows: edit.ResetUsage}
	stored, limitID := tables.LimitConfig{CalendarAligned: mc.CalendarAligned}, ""
	if create {
		placed.NewID = mc.ID
	} else {
		var err error
		if stored, err = lockLimitConfig(db, mc.ID); err != nil {
			return nil, err
		}
		limitID = mc.ID
	}
	placed.Config = stored.EditV2(edit.V2LimitEdit)
	saved, err := store.SaveLimit(ctx, tx, mc.Scope, derefStr(mc.ScopeID), limitID, placed)
	if err != nil || saved == "" {
		return nil, err
	}
	shown, err := ModelConfigsFromLimits(ctx, tx, func(q *gorm.DB) *gorm.DB { return q.Where("id = ?", saved) })
	if err != nil {
		return nil, err
	}
	if len(shown) == 0 {
		return nil, ErrNotFound
	}
	return &shown[0], nil
}

// HoldProviders keeps the providers of these names from being deleted until tx ends: a delete takes the limits that name
// its provider along, so it waits for a save of one, or the save for it. Saves do not wait for each other. A provider set
// up through the environment has no row.
func HoldProviders(ctx context.Context, tx *gorm.DB, names ...string) error {
	q := tx.WithContext(ctx)
	if q.Dialector.Name() == "postgres" {
		q = q.Clauses(clause.Locking{Strength: "SHARE"})
	}
	var held []tables.TableProvider
	return q.Select("id").Where(queryscope.InStrings(q, "name", names)).Order("name").Find(&held).Error
}

// SwitchOwnerLimitsCalendar turns the calendar alignment of every limit of the owner (scope, scopeID) on or off in the
// transaction that saves the owner's own switch. An open period goes on in the new grid with its usage, as when the
// limit itself is saved with the switch.
func SwitchOwnerLimitsCalendar(ctx context.Context, tx *gorm.DB, scope, scopeID string, aligned bool) error {
	db, now := tx.WithContext(ctx), time.Now().UTC().Truncate(time.Microsecond)
	var limits []tables.TableLimit
	if err := dbForUpdate(db).Where("scope = ? AND COALESCE(scope_id, '') = ? AND calendar_aligned <> ?", scope, scopeID, aligned).Order("id").Find(&limits).Error; err != nil {
		return err
	}
	for i := range limits {
		limits[i].CalendarAligned, limits[i].UpdatedAt = aligned, now
		if err := db.Save(&limits[i]).Error; err != nil {
			return err
		}
		if err := markCalendarSwitch(db, &limits[i], now); err != nil {
			return err
		}
	}
	return nil
}

// lockLimitConfig locks the limit id and returns it as a save takes it, ErrNotFound when there is none.
func lockLimitConfig(db *gorm.DB, id string) (tables.LimitConfig, error) {
	var row tables.TableLimit
	if err := dbForUpdate(db).First(&row, "id = ?", id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return tables.LimitConfig{}, ErrNotFound
		}
		return tables.LimitConfig{}, err
	}
	var windows []tables.TableLimitWindow
	if err := db.Where("limit_id = ?", id).Order("created_at, id").Find(&windows).Error; err != nil {
		return tables.LimitConfig{}, err
	}
	config := tables.LimitConfig{CalendarAligned: row.CalendarAligned, ExcludeCachedReadTokens: row.ExcludeCachedReadTokens}
	for _, w := range windows {
		config.Windows = append(config.Windows, windowConfig(&w))
	}
	return config, nil
}

// windowConfig is a stored window as a save takes it.
func windowConfig(w *tables.TableLimitWindow) tables.LimitWindowConfig {
	return tables.LimitWindowConfig{ID: w.ID, Reset: w.ResetPeriod, ResetConfig: w.ResetConfig, Cost: w.MaxCost, Tokens: w.MaxTokens, Requests: w.MaxRequests}
}

// WithoutKeptBudgets narrows a query of budgets to those that hold somebody: a budget a limit with windows was made from
// stays in its table, under the ID its window has too, and is left out, as every budget is that names a key, a key's
// provider config or an owner whose limit is stored as one (OwnerLimitIsStored). One that names a model config is that
// config's, whatever else it names. One without an owner is not left out.
func WithoutKeptBudgets(q *gorm.DB) *gorm.DB {
	config, provider := keptBudgetHolders(q)
	noOwner := "governance_budgets.virtual_key_id IS NULL AND governance_budgets.provider_config_id IS NULL"
	for _, owner := range limitOwners {
		noOwner += " AND governance_budgets." + owner.budgetColumn + " IS NULL"
	}
	q = q.Where("(governance_budgets.model_config_id IS NOT NULL OR ("+noOwner+"))").
		Where("NOT EXISTS (?)", config).Where("NOT EXISTS (?)", provider.Where("governance_budgets.model_config_id IS NULL"))
	if row := keptRowOfBudget(q); row != nil {
		q = q.Where("NOT EXISTS (?)", row)
	}
	return q
}

// keptBudgetHolders selects, for a budget of the query around them, the model config it names and the provider that names
// it when a limit with windows was made from them. They go into an EXISTS: Postgres goes through the list of an IN or a
// NOT IN again for every row it tests once the list is long, and kept rows can be as many as there are limits.
func keptBudgetHolders(q *gorm.DB) (config, provider *gorm.DB) {
	return keptModelConfigs(q).Select("1").Where("governance_model_configs.id = governance_budgets.model_config_id"),
		q.Session(&gorm.Session{NewDB: true}).Model(&tables.TableProvider{}).Select("1").Where("config_providers.budget_id = governance_budgets.id")
}

// noOwnerColumnSet holds for a budget that no column of its own ties to an owner, so only a row that names it can hold it.
const noOwnerColumnSet = "governance_budgets.model_config_id IS NULL AND governance_budgets.virtual_key_id IS NULL AND governance_budgets.provider_config_id IS NULL" +
	" AND governance_budgets.team_id IS NULL AND governance_budgets.customer_id IS NULL AND governance_budgets.business_unit_id IS NULL"

// keptRowOfBudget selects the rows of the tables a build registered that name the budget of the query around it, nil when
// the database keeps none. A budget that names an owner itself is that owner's, whatever kept row names it too.
func keptRowOfBudget(q *gorm.DB) *gorm.DB {
	kept := keptLimitsOf(q)
	row := keptRowNaming(q, slices.Concat(kept.Budgets, kept.BudgetLinks), "budget_id", "governance_budgets.id")
	if row != nil {
		row = row.Where(noOwnerColumnSet)
	}
	return row
}

// keptRowNaming selects the rows of these tables that name id, a column of the query around it, in column, nil when there
// is no table. The tables go in as one relation: Postgres plans a query with a join for each of them for longer than it
// runs one that looks up a single row. Rows that name nothing are left out of each, so that a list of all limits takes the
// few that do from the column's index and does not read a table as large as that of the users.
func keptRowNaming(q *gorm.DB, names []string, column, id string) *gorm.DB {
	if len(names) == 0 {
		return nil
	}
	db, each := q.Session(&gorm.Session{NewDB: true}), make([]any, 0, len(names))
	for _, table := range names {
		each = append(each, db.Table(table).Select(column).Where(column+" IS NOT NULL"))
	}
	return db.Table("(?"+strings.Repeat(" UNION ALL ?", len(names)-1)+") AS kept", each...).Select("1").Where("kept." + column + " = " + id)
}

// WithoutKeptRateLimits narrows a query of rate limits to those that hold somebody, as WithoutKeptBudgets does for budgets.
// The first owner to be converted took a rate limit that several name, so the others lost it.
func WithoutKeptRateLimits(q *gorm.DB) *gorm.DB {
	for _, holder := range keptRateLimitHolders(q) {
		q = q.Where("NOT EXISTS (?)", holder().Select("1").Where("rate_limit_id = governance_rate_limits.id"))
	}
	kept := keptLimitsOf(q)
	if row := keptRowNaming(q, slices.Concat(kept.RateLimits, kept.RateLimitLinks), "rate_limit_id", "governance_rate_limits.id"); row != nil {
		q = q.Where("NOT EXISTS (?)", row)
	}
	return q
}

// keptRateLimitHolders are the rows whose rate_limit_id names a rate limit that limits with windows were made from, one
// query per table, those of the tables a build registered aside (keptRowNaming). A row that names it says so for good: its
// limit can be deleted, and the kept rate limit still holds nobody. A row of a provider or a virtual key that is gone names
// it for nothing: no limit was made from it, and another owner that names the rate limit too still has it.
func keptRateLimitHolders(q *gorm.DB) []func() *gorm.DB {
	db := q.Session(&gorm.Session{NewDB: true})
	return []func() *gorm.DB{
		func() *gorm.DB { return keptModelConfigs(db) },
		func() *gorm.DB { return db.Model(&tables.TableProvider{}) },
		func() *gorm.DB { return db.Model(&tables.TableVirtualKey{}) },
		func() *gorm.DB {
			return db.Model(&tables.TableVirtualKeyProviderConfig{}).Where("provider IN (?)", db.Model(&tables.TableProvider{}).Select("name")).
				Where("EXISTS (?)", db.Model(&tables.TableVirtualKey{}).Select("1").Where("governance_virtual_keys.id = governance_virtual_key_provider_configs.virtual_key_id"))
		},
		func() *gorm.DB { return db.Model(&tables.TableTeam{}) },
		func() *gorm.DB { return db.Model(&tables.TableCustomer{}) },
	}
}

// keptModelConfigs selects the model config rows that limits with windows were made from. A config of a provider that is
// not configured, or of a virtual key that is gone, held nobody, and none was made from it.
func keptModelConfigs(q *gorm.DB) *gorm.DB {
	db := q.Session(&gorm.Session{NewDB: true})
	converted := db.Where("scope IN ?", LimitModelConfigScopes()).
		Where("(provider IS NULL OR provider = '' OR provider IN (?))", db.Model(&tables.TableProvider{}).Select("name")).
		Where("(scope <> ? OR EXISTS (?))", tables.ModelConfigScopeVirtualKey, db.Model(&tables.TableVirtualKey{}).Select("1").Where("governance_virtual_keys.id = governance_model_configs.scope_id"))
	if scopes := keptLimitsOf(q).ModelConfigScopes; len(scopes) > 0 {
		converted = converted.Or("scope IN ?", scopes)
	}
	return db.Model(&tables.TableModelConfig{}).Where(converted)
}

// limitOwner is a kind of owner whose budgets and rate limit are stored as one limit with windows, of its scope. The
// budgets that limit was made from still name the owner in budgetColumn.
type limitOwner struct{ scope, budgetColumn string }

// limitOwners are the owners OwnerLimitIsStored names.
var limitOwners = []limitOwner{{tables.LimitScopeTeam, "team_id"}, {tables.LimitScopeCustomer, "customer_id"}}

// RegisterLimitOwner adds an owner to those whose limit is stored as one (OwnerLimitIsStored), for a build with an owner
// of its own whose limits its upgrade converts (ConvertV2LimitsOf). budgetColumn is the column of governance_budgets that
// names one. It is called while the process starts, before anything reads the store: from then on the budgets that name
// such an owner are kept rows. The rate limits its rows name are once the build has named their table with
// RegisterKeptLimits, too.
func RegisterLimitOwner(scope, budgetColumn string) {
	if !OwnerLimitIsStored(scope) {
		limitOwners = append(limitOwners, limitOwner{scope, budgetColumn})
	}
}

// OwnerLimitIsStored reports whether the budgets and the rate limit an owner of scope has of its own are stored as one
// limit with windows, on every provider and model. The owner's row keeps its calendar switch, which it has without a
// limit too, and which a save of the limit copies to it (SaveOwnerV2Limit).
func OwnerLimitIsStored(scope string) bool { return limitOwnerOf(scope).scope != "" }

// limitOwnerOf returns the owner of limitOwners whose limits have scope, a zero one when there is none.
func limitOwnerOf(scope string) limitOwner {
	for _, owner := range limitOwners {
		if owner.scope == scope {
			return owner
		}
	}
	return limitOwner{}
}

// ShownAsBudgets reports whether the limits of scope are shown to callers as budgets and a rate limit
// (tables.V2FromLimit), as those of model configs and of owners stored as limits are.
func ShownAsBudgets(scope string) bool {
	return ModelConfigsAreLimits(scope) || OwnerLimitIsStored(scope)
}

// ShowTeamLimits gives teams the budgets and the rate limit that show their limits, with the usage last saved. What
// their own columns name is what the limits were made from, and is replaced.
func ShowTeamLimits(ctx context.Context, db *gorm.DB, teams []tables.TableTeam) error {
	ids := make([]string, len(teams))
	for i := range teams {
		ids[i] = teams[i].ID
		teams[i].Budgets, teams[i].RateLimit, teams[i].RateLimitID = nil, nil, nil
	}
	limits, err := ShownOwnerLimits(ctx, db, tables.LimitScopeTeam, ids)
	for i := range teams {
		if limit := limits[teams[i].ID]; limit != nil {
			teams[i].Budgets, teams[i].RateLimit, teams[i].RateLimitID = limit.Budgets, limit.RateLimit, limit.RateLimitID
		}
	}
	return err
}

// ShowCustomerLimits does for customers what ShowTeamLimits does for teams. The teams read with them are not touched.
func ShowCustomerLimits(ctx context.Context, db *gorm.DB, customers []tables.TableCustomer) error {
	ids := make([]string, len(customers))
	for i := range customers {
		ids[i] = customers[i].ID
		customers[i].Budgets, customers[i].RateLimit, customers[i].RateLimitID = nil, nil, nil
	}
	limits, err := ShownOwnerLimits(ctx, db, tables.LimitScopeCustomer, ids)
	for i := range customers {
		if limit := limits[customers[i].ID]; limit != nil {
			customers[i].Budgets, customers[i].RateLimit, customers[i].RateLimitID = limit.Budgets, limit.RateLimit, limit.RateLimitID
		}
	}
	return err
}

// ShownOwnerLimits reads the limits of these owners of scope (OwnerLimitIsStored) as the budgets and rate limit that show
// them, by owner, with the usage last saved. Their budgets name the owner, as its own did. An owner can be named more than
// once, and one without a limit is left out. The scope ID is written as the index of a limit's place has it: by the bare
// column Postgres would read every limit there is.
func ShownOwnerLimits(ctx context.Context, db *gorm.DB, scope string, ids []string) (map[string]*tables.TableModelConfig, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	db = db.WithContext(ctx)
	shown, err := shownLimits(db, db.Where("scope = ?", scope).Where(queryscope.InStrings(db, "COALESCE(scope_id, '')", ids)))
	limits := make(map[string]*tables.TableModelConfig, len(shown))
	for i := range shown {
		nameBudgetOwner(&shown[i])
		limits[*shown[i].ScopeID] = &shown[i]
	}
	return limits, err
}

// nameBudgetOwner makes the budgets of shown, an owner's limit read by shownLimits, name that owner.
func nameBudgetOwner(shown *tables.TableModelConfig) {
	column := limitOwnerOf(shown.Scope).budgetColumn
	for i := range shown.Budgets {
		b := &shown.Budgets[i]
		b.ModelConfigID = nil
		switch column {
		case "team_id":
			b.TeamID = shown.ScopeID
		case "customer_id":
			b.CustomerID = shown.ScopeID
		case "business_unit_id":
			b.BusinessUnitID = shown.ScopeID
		}
	}
}

// BudgetsOfOwners reads the budgets that show the limits of the owners of scope (OwnerLimitIsStored), as BudgetsOfLimits does:
// of those visible selects by ID, or of every one when it is nil.
func BudgetsOfOwners(ctx context.Context, db *gorm.DB, scope string, visible *gorm.DB) ([]tables.TableBudget, error) {
	db = db.WithContext(ctx)
	return listedBudgets(db, ownerLimits(db, scope, visible))
}

// RateLimitsOfOwners does for rate limits what BudgetsOfOwners does for budgets.
func RateLimitsOfOwners(ctx context.Context, db *gorm.DB, scope string, visible *gorm.DB) ([]tables.TableRateLimit, error) {
	db = db.WithContext(ctx)
	return listedRateLimits(db, ownerLimits(db, scope, visible))
}

// ownerLimits selects the limits the owners of scope have of their own, without those a model config shows
// (LimitIsModelConfig): of the owners visible selects by ID, or of every one when it is nil.
func ownerLimits(db *gorm.DB, scope string, visible *gorm.DB) *gorm.DB {
	q := db.Where("scope = ?", scope)
	if modelConfigOwnerTable(scope) != "" {
		q = q.Where("model = ?", tables.ModelConfigAllModels)
	}
	if visible != nil {
		q = q.Where("COALESCE(scope_id, '') IN (?)", visible)
	}
	return q
}

// OwnerLimitEdit is what a save changes of the one limit an owner has (OwnerLimitIsStored): its budgets and rate limit,
// whether the usage of the windows that cap cost is cleared, and whether a new window starts with the cost of the
// closest shorter one (PlacedLimit.NewWindowTakesShorterCost).
type OwnerLimitEdit struct {
	tables.V2LimitEdit
	ResetUsage                bool
	NewWindowTakesShorterCost bool
}

// SaveOwnerV2Limit saves the limit of the owner (scope, scopeID) in tx, by the rules of SaveOwnerLimits: what edit
// leaves out stays as it is stored, and a limit left without a cap is deleted, or never made. edit.CalendarAligned is
// the switch on the owner's row, so a new limit takes it and a changed one reaches the limit. The caller holds the lock
// of the owner's row, which its write of that row in tx has taken.
func SaveOwnerV2Limit(ctx context.Context, store ConfigStore, tx *gorm.DB, scope, scopeID string, edit OwnerLimitEdit) error {
	held, err := store.GetOwnerLimits(ctx, tx, scope, scopeID)
	if err != nil {
		return err
	}
	var stored tables.LimitConfig
	limitID := ""
	if len(held) > 0 {
		limitID = held[0].ID
		if stored, err = lockLimitConfig(tx.WithContext(ctx), limitID); err != nil {
			return err
		}
	}
	if edit.Budgets == nil && edit.RateLimit == nil && (limitID == "" || edit.CalendarAligned == nil || *edit.CalendarAligned == stored.CalendarAligned) {
		return nil
	}
	_, err = store.SaveLimit(ctx, tx, scope, scopeID, limitID, PlacedLimit{Model: tables.ModelConfigAllModels, Config: stored.EditV2(edit.V2LimitEdit),
		ResetCostWindows: edit.ResetUsage, NewWindowTakesShorterCost: edit.NewWindowTakesShorterCost})
	return err
}
