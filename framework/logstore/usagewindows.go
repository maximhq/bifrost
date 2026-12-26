package logstore

import (
	"maps"
	"math"
	"slices"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
)

// UsageWindowKey names one counter of a limit with windows: a window and whose usage it counts, with an empty type
// and ID for the limit's owner.
type UsageWindowKey struct {
	WindowID     string
	ConsumerType string
	ConsumerID   string
}

// UsageWindow is one counter of a limit with windows the totals follow. A row counts for it when it names the
// counter's limit and consumer in limit_refs and its timestamp is not older than Since; a zero Since has no start,
// so the reads are not bounded by time at all.
//
// BudgetID and RateLimitID are set for a counter that continues a budget or a rate limit: a row logged before the
// change names those instead. Its cost counts for the budget's counter, its tokens and requests for the rate
// limit's. A row that names a counter both ways counts once, as the limit's.
type UsageWindow struct {
	UsageWindowKey
	LimitID            string
	Since              time.Time
	ExcludeCachedReads bool
	BudgetID           string
	RateLimitID        string
}

// ref is what a row charged to the counter names.
func (w *UsageWindow) ref() schemas.LimitRef {
	return schemas.LimitRef{ID: w.LimitID, ConsumerType: w.ConsumerType, ConsumerID: w.ConsumerID}
}

// WindowUsage is what the logs say one counter of a limit with windows is.
type WindowUsage struct {
	Cost     float64
	Tokens   int64
	Requests int64
}

// windowTotal is the running total of one counter. cut is nil while it is followed. Once it is retired on a store with
// sparse cuts, cut is the number each table was read up to, which its batch's value covers.
type windowTotal struct {
	UsageWindow
	// since is Since as Unix nanoseconds, or unboundedSince.
	since int64
	usage WindowUsage
	cut   map[string]int64
}

// usageWindows is the counters of UsageTotals, by what a row can name them with.
type usageWindows struct {
	byKey       map[UsageWindowKey]*windowTotal
	byRef       map[schemas.LimitRef][]*windowTotal // an entry with no counters is a ref the discoverer knows none for
	byBudget    map[string][]*windowTotal
	byRateLimit map[string][]*windowTotal
	discover    func(schemas.LimitRef) []UsageWindow
}

// sinceNanos is a counter's window start as the totals store it.
func sinceNanos(since time.Time) int64 {
	if since.IsZero() {
		return unboundedSince
	}
	return since.UnixNano()
}

// Follow adds counters of limits with windows. The caller adds them before the first CatchUp, since rows already
// read are not read again. A counter already followed is left as it is.
func (t *UsageTotals) Follow(windows ...UsageWindow) {
	for _, window := range windows {
		t.follow(window)
		t.lowerFloor(window.Since)
	}
}

// DiscoverWindows sets what tells the counters of a limit the totals do not follow yet. It is called once for each
// limit and consumer a row names, the first time one does, and the counters it returns count that row and the later
// ones. since is not later than the window start of any counter it may return, and the reads go back to it. The caller
// sets it before the first CatchUp. A nil discover stops the discovery.
func (t *UsageTotals) DiscoverWindows(since time.Time, discover func(schemas.LimitRef) []UsageWindow) {
	t.windows.discover = discover
	if discover != nil {
		t.lowerFloor(since)
	}
}

// lowerFloor makes the reads go back to since at least; the zero time makes them read every row.
func (t *UsageTotals) lowerFloor(since time.Time) {
	t.floor = min(t.floor, sinceNanos(since))
	t.since = time.Time{}
	if t.floor != math.MaxInt64 && t.floor != unboundedSince {
		t.since = time.Unix(0, t.floor).UTC()
	}
}

// follow adds one counter to every index a row can name it in.
func (t *UsageTotals) follow(window UsageWindow) {
	w := &t.windows
	if _, ok := w.byKey[window.UsageWindowKey]; ok {
		return
	}
	if w.byKey == nil {
		w.byKey = make(map[UsageWindowKey]*windowTotal)
		w.byRef = make(map[schemas.LimitRef][]*windowTotal)
		w.byBudget = make(map[string][]*windowTotal)
		w.byRateLimit = make(map[string][]*windowTotal)
	}
	total := &windowTotal{UsageWindow: window, since: sinceNanos(window.Since)}
	w.byKey[window.UsageWindowKey] = total
	w.byRef[window.ref()] = append(w.byRef[window.ref()], total)
	if window.BudgetID != "" {
		w.byBudget[window.BudgetID] = append(w.byBudget[window.BudgetID], total)
	}
	if window.RateLimitID != "" {
		w.byRateLimit[window.RateLimitID] = append(w.byRateLimit[window.RateLimitID], total)
	}
}

// addToWindows adds a row to the followed counters it names, discovering those of a limit seen for the first time.
func (t *UsageTotals) addToWindows(row *UsageRow) {
	w := &t.windows
	if w.discover != nil {
		for _, ref := range row.LimitRefs {
			if _, known := w.byRef[ref]; known {
				continue
			}
			for _, window := range w.discover(ref) {
				t.follow(window)
			}
			if _, found := w.byRef[ref]; !found {
				if w.byRef == nil {
					w.byRef = make(map[schemas.LimitRef][]*windowTotal)
				}
				w.byRef[ref] = nil
			}
		}
	}
	w.charge(row, func(total *windowTotal, used WindowUsage) {
		if total.cut == nil {
			total.usage.Cost += used.Cost
			total.usage.Tokens += used.Tokens
			total.usage.Requests += used.Requests
		}
	})
}

// charge calls fn with every counter a final row names and what the row adds to it, for the counters whose window
// the row falls in, followed or retired.
func (w *usageWindows) charge(row *UsageRow, fn func(total *windowTotal, used WindowUsage)) {
	if len(w.byKey) == 0 || row.Cost == 0 && row.Tokens == 0 && row.Requests == 0 {
		return
	}
	stamp := row.Timestamp.UnixNano()
	for _, ref := range row.LimitRefs {
		for _, total := range w.byRef[ref] {
			if stamp >= total.since {
				fn(total, WindowUsage{Cost: row.Cost, Tokens: row.tokensFor(total.ExcludeCachedReads), Requests: row.Requests})
			}
		}
	}
	for _, id := range row.BudgetIDs {
		for _, total := range w.byBudget[id] {
			if stamp >= total.since && !slices.Contains(row.LimitRefs, total.ref()) {
				fn(total, WindowUsage{Cost: row.Cost})
			}
		}
	}
	for _, id := range row.RateLimitIDs {
		for _, total := range w.byRateLimit[id] {
			if stamp >= total.since && !slices.Contains(row.LimitRefs, total.ref()) {
				fn(total, WindowUsage{Tokens: row.tokensFor(total.ExcludeCachedReads), Requests: row.Requests})
			}
		}
	}
}

// retired is what a row owes the counters of limits with windows that were retired (see retiredUsage).
func (w *usageWindows) retired(row *UsageRow) []LateUsage {
	var out []LateUsage
	w.charge(row, func(total *windowTotal, used WindowUsage) {
		// A row whose request ended after the counter's cut was charged live (see SweepLate).
		if total.cut == nil || row.End != 0 && row.End > total.cut[row.Table]>>22 {
			return
		}
		out = append(out, LateUsage{Since: windowStart(total.since), Window: total.UsageWindowKey, WindowUsage: used})
	})
	return out
}

// WindowValue returns what the logs say a counter is for its window, and whether the counter is followed.
func (t *UsageTotals) WindowValue(key UsageWindowKey) (usage WindowUsage, since time.Time, ok bool) {
	total, ok := t.windows.byKey[key]
	if !ok || total.cut != nil {
		return WindowUsage{}, time.Time{}, false
	}
	return total.usage, windowStart(total.since), true
}

// RetireWindows stops following the counters of one batch, so rows read from now on do not count for them. On a store
// with sparse cuts it keeps each counter's window start, so a row the late sweep finds can still be charged to it, and the
// number each table was read up to, the cut the batch's values cover. A store with dense cuts never queues a sweep, so
// the entries are freed. The caller retires counters right after the CatchUp whose values it installed, with no CatchUp
// in between.
func (t *UsageTotals) RetireWindows(keys ...UsageWindowKey) {
	w := &t.windows
	var cut map[string]int64
	if t.sparse {
		cut = maps.Clone(t.after)
	}
	for _, key := range keys {
		total, ok := w.byKey[key]
		if !ok || total.cut != nil {
			continue
		}
		if cut != nil {
			total.cut = cut
			continue
		}
		delete(w.byKey, key)
		dropTotal(w.byRef, total.ref(), total)
		dropTotal(w.byBudget, total.BudgetID, total)
		dropTotal(w.byRateLimit, total.RateLimitID, total)
	}
}

// dropTotal takes total out of the counters listed under key. The entry stays, so its ref is not discovered again.
func dropTotal[K comparable](index map[K][]*windowTotal, key K, total *windowTotal) {
	if listed, ok := index[key]; ok {
		index[key] = slices.DeleteFunc(listed, func(other *windowTotal) bool { return other == total })
	}
}

// distinctRefs parses a limit_refs column and drops repeats, so a row naming one counter twice counts once.
func distinctRefs(raw string) schemas.LimitRefs {
	var refs schemas.LimitRefs
	if refs.Scan(raw) != nil {
		return nil
	}
	seen := refs[:0]
	for _, ref := range refs {
		if !slices.Contains(seen, ref) {
			seen = append(seen, ref)
		}
	}
	return seen
}
