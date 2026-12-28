package governance

import (
	"context"
	"fmt"
	"iter"
	"slices"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/framework/livestore/registry"
)

// CounterKey names one usage counter: a limit's window and the consumer whose usage it counts, with an
// empty type and ID for the limit's owner. Every part comes from configuration, so every node files the
// same usage under the same key and none makes an ID.
type CounterKey struct {
	WindowID     string
	ConsumerType string
	ConsumerID   string
}

// CounterKeysOf names the counters ref's consumer, or the limits' owner when ref names none, has on the given windows.
func CounterKeysOf(ref schemas.LimitRef, windowIDs []string) []CounterKey {
	keys := make([]CounterKey, len(windowIDs))
	for i, id := range windowIDs {
		keys[i] = CounterKey{WindowID: id, ConsumerType: ref.ConsumerType, ConsumerID: ref.ConsumerID}
	}
	return keys
}

// CounterUsage is an amount of usage in the three units a window can cap.
type CounterUsage struct {
	Cost     float64
	Tokens   int64
	Requests int64
}

// add adds v to u in place. Only call it on a copy: stored counters are shared and never edited.
func (u *CounterUsage) add(v CounterUsage) {
	u.Cost, u.Tokens, u.Requests = u.Cost+v.Cost, u.Tokens+v.Tokens, u.Requests+v.Requests
}

// CounterState is one counter's usage in one period of its window. The store holds it behind a pointer
// and never changes a stored state: every change stores a new one with a compare-and-swap, so a reader
// sees the usage and the period it belongs to together.
type CounterState struct {
	// TotalUsage is what this node knows was used in the period, the shared part included. Other nodes' own
	// usage is added at the check.
	TotalUsage CounterUsage
	// LastDBUsage is the part of TotalUsage that came from the counter's saved row, 0 once a clear has dropped
	// it. Nodes that share the row each hold it, so only what a node counted beyond it is that node's own.
	// Saving the counter does not move it.
	LastDBUsage CounterUsage
	Start       int64 // when the period began, in Unix nanoseconds
	ResetAt     int64 // when the usage was last cleared, by its period's end or a Reset Usage, in Unix nanoseconds; 0 when it never was
	// PeriodsFrom is when the rolling periods are counted from, in Unix nanoseconds: 0 for the window's creation,
	// set for a consumer that brought its own schedule. It comes from the saved row and nothing here changes it.
	PeriodsFrom int64
	// LoadedAt is when LoadLimitCounters read LastDBUsage from the saved row, in Unix nanoseconds: 0 for usage read at
	// startup, and once a clear has dropped it. Until the nodes that share the row have all read it, they can hold
	// different amounts of it.
	LoadedAt int64
}

// anchor is the instant the rolling periods st counts of w are counted from. A changed reset period keeps it.
func (st *CounterState) anchor(w *registry.LimitWindow) time.Time {
	if st.PeriodsFrom != 0 {
		return timeOfNanos(st.PeriodsFrom)
	}
	return w.CreatedAt
}

// begin starts a new period at start with no usage.
func (st *CounterState) begin(start int64) {
	st.TotalUsage, st.LastDBUsage, st.Start, st.ResetAt, st.LoadedAt = CounterUsage{}, CounterUsage{}, start, max(st.ResetAt, start), 0
}

// OwnUsage is what this node counted itself: the usage beyond what the saved row held.
func (st *CounterState) OwnUsage() CounterUsage {
	return CounterUsage{Cost: st.TotalUsage.Cost - st.LastDBUsage.Cost, Tokens: st.TotalUsage.Tokens - st.LastDBUsage.Tokens, Requests: st.TotalUsage.Requests - st.LastDBUsage.Requests}
}

// chargeCutoff is when a request must have started, at the earliest, to count here: the period's start
// when the period before it was cleared, and 0, which takes every request, when none was. A Reset Usage
// inside the period does not move it, so a request in flight during the reset still counts; nor does
// moving the period onto the calendar, which clears nothing.
func (st *CounterState) chargeCutoff() int64 { return min(st.ResetAt, st.Start) }

// RemoteUsage returns the usage other nodes counted under key since clearedAt, when this node's own
// counter was last cleared (CounterState.ResetAt). Nil means this store counts every use itself.
type RemoteUsage func(key CounterKey, clearedAt int64) CounterUsage

// ObserveLimitCounters makes fn hear the key of every counter this store changes or drops, after the
// write. It is called once, before the store serves requests, and fn must return at once.
func (gs *LocalGovernanceStore) ObserveLimitCounters(fn func(key CounterKey)) {
	gs.limitCounters.OnSet(func(key CounterKey, _ *CounterState, _, _ int64) { fn(key) })
	gs.limitCounters.OnDelete(func(key CounterKey, _ int64) { fn(key) })
}

// LimitCounter returns the counter held under key as it reads now, a Reset Usage applied, and false when
// this node holds none.
func (gs *LocalGovernanceStore) LimitCounter(key CounterKey) (CounterState, bool) {
	st, ok := gs.limitCounters.Get(key)
	if !ok {
		return CounterState{}, false
	}
	return gs.currentCounter(key, st, time.Now()), true
}

// EachLimitCounter calls fn with every counter this node holds, as LimitCounter returns it.
func (gs *LocalGovernanceStore) EachLimitCounter(fn func(key CounterKey, st CounterState)) {
	now := time.Now()
	gs.limitCounters.Range(func(key CounterKey, st *CounterState) bool {
		fn(key, gs.currentCounter(key, st, now))
		return true
	})
}

// UpdateLimitCounter stores what fn makes of the counter under key as it counts now, zero usage when this
// node holds none, and reports whether that changed it. fn may run more than once. A key whose window is gone is
// left alone, and no counter is made for a consumer this node does not hold. One it does hold is changed: a counter is
// loaded before the consumer it is for is published.
func (gs *LocalGovernanceStore) UpdateLimitCounter(key CounterKey, fn func(st CounterState) CounterState) bool {
	limit, w, ok := gs.limitOfWindow(key.WindowID)
	if !ok {
		return false
	}
	began, _, counts := gs.consumerTerms(limit, w, key)
	now := time.Now()
	return gs.changeCounter(key, func(st *CounterState) (CounterState, bool) {
		if st == nil && !counts {
			return CounterState{}, false
		}
		cur := counterAt(limit, w, began, st, now)
		if start, over := periodOver(limit, w, &cur, now); over {
			cur.begin(start)
		}
		next := fn(cur)
		return next, next != cur
	})
}

// UsageMove is what a save made of a node's counters when it moved a token or request cap to another window: used is the
// counter of the window the cap left and held that of the one it went to, each nil for none. It returns what the second
// one is from then on, and false when the usage does not go along, its period being over.
type UsageMove func(used, held *CounterState) (CounterState, bool)

// MoveLimitUsage makes the owner's counters follow a save that moved the limit's only token or request cap, before and
// after, to another window: what was used of it goes along, unless a Reset Usage cleared it or a whole period of that
// window has passed since the old one's began (SaveOwnerLimits). next is the limit as it is stored now. A caller runs it before the refresh that
// brings next in, while the window the cap left is still held, and after LoadLimitCounters for the windows next adds.
//
// It moves what memory counted: the saved row lacks what was used since the last save of the counters, and a node that
// does not know of the change yet can write its old count over it. Each node moves its own usage and the LastDBUsage
// they hold alike, so all agree and none counts another's as its own. A window that was there keeps the higher of its
// own count and the moved one, which are the same requests as far as both saw them. follow is called with each move, for
// a store that keeps other nodes' counters; nil for none.
//
// consumers names who counts on the limit besides its owner, nil for nobody: what each used goes along with the
// owner's. The save writes no counter of theirs, so only memory has it until the counters are saved next. It is read
// only when a cap moved.
//
// Requests go on counting on the window the cap left until next is published, which takes as long as reading the owner
// does. What they count there goes along at the publish (settleUsageMoves).
func (gs *LocalGovernanceStore) MoveLimitUsage(next *registry.Limit, consumers iter.Seq[schemas.LimitRef], follow func(from, to CounterKey, move UsageMove)) {
	gs.takeUsageMoves(next.ID) // a move whose refresh failed is made again
	held, ok := gs.live.Collections.Limits.Get(next.ID)
	if !ok {
		return
	}
	caps := movedCaps(held, next)
	if len(caps) == 0 {
		return
	}
	now := time.Now()
	gs.moveUsageOf(schemas.LimitRef{ID: next.ID}, held, next, caps, now, follow)
	if consumers == nil {
		return
	}
	for ref := range consumers {
		gs.moveUsageOf(ref, held, next, caps, now, follow)
	}
}

// usageMove is what a node had counted itself on a window for a token or request cap when MoveLimitUsage took it along
// to a window the save added.
type usageMove struct {
	limitID  string
	from, to CounterKey
	of       func(u *CounterUsage) *int64
	start    int64 // when the period began in which it was counted, 0 for a counter without a charge
	own      int64
}

// takeUsageMoves returns the moves of a limit that wait for its publish, and forgets them.
func (gs *LocalGovernanceStore) takeUsageMoves(limitID string) []usageMove {
	gs.usageMovesMu.Lock()
	defer gs.usageMovesMu.Unlock()
	var taken []usageMove
	gs.usageMoves = slices.DeleteFunc(gs.usageMoves, func(m usageMove) bool {
		if m.limitID == limitID {
			taken = append(taken, m)
		}
		return m.limitID == limitID
	})
	return taken
}

// settleUsageMoves adds to the windows of limit, which was just published, what requests counted on the windows its caps
// left after MoveLimitUsage took the usage along. A window that was there before the save needs nothing: every request
// charges each window of its limit, so it counted them itself.
func (gs *LocalGovernanceStore) settleUsageMoves(limit *registry.Limit) {
	now := time.Now()
	for _, m := range gs.takeUsageMoves(limit.ID) {
		at := slices.Index(registry.LimitWindowIDs(limit), m.to.WindowID)
		from, ok := gs.limitCounters.Get(m.from)
		if at < 0 || !ok {
			continue
		}
		own := from.OwnUsage()
		since := *m.of(&own)
		if m.start == 0 || from.Start == m.start {
			since -= m.own // a period that began since then has none of it
		}
		began, _, counts := gs.consumerTerms(limit, &limit.Windows[at], m.to)
		if since <= 0 || !counts {
			continue
		}
		gs.changeCounter(m.to, func(st *CounterState) (CounterState, bool) {
			cur := inPeriod(limit, &limit.Windows[at], began, st, now)
			*m.of(&cur.TotalUsage) += since
			return cur, true
		})
	}
}

// movedCap is the only token or request cap of a limit that a save moved to another window.
type movedCap struct {
	from, to *registry.LimitWindow
	was      *registry.LimitWindow // to as this node holds it, nil for a window the save added
	of       func(u *CounterUsage) *int64
	capped   func(c ConsumerCaps, w *registry.LimitWindow) (int64, bool)
}

// movedCaps returns the caps that next has on another window than held, the same limit before a save, leaving out one
// whose window the save cleared.
func movedCaps(held, next *registry.Limit) []movedCap {
	var caps []movedCap
	for _, unit := range []struct {
		capOf  func(w *registry.LimitWindow) *int64
		of     func(u *CounterUsage) *int64
		capped func(c ConsumerCaps, w *registry.LimitWindow) (int64, bool)
	}{
		{func(w *registry.LimitWindow) *int64 { return w.MaxTokens }, func(u *CounterUsage) *int64 { return &u.Tokens }, ConsumerCaps.tokens},
		{func(w *registry.LimitWindow) *int64 { return w.MaxRequests }, func(u *CounterUsage) *int64 { return &u.Requests }, ConsumerCaps.requests},
	} {
		at, goes := onlyCapped(held, unit.capOf), onlyCapped(next, unit.capOf)
		if at < 0 || goes < 0 || held.Windows[at].ID == next.Windows[goes].ID {
			continue
		}
		moved := movedCap{from: &held.Windows[at], to: &next.Windows[goes], of: unit.of, capped: unit.capped}
		if i := slices.Index(registry.LimitWindowIDs(held), moved.to.ID); i >= 0 {
			moved.was = &held.Windows[i]
			if reset := moved.to.UsageResetAt; reset != nil && (moved.was.UsageResetAt == nil || moved.was.UsageResetAt.Before(*reset)) {
				continue
			}
		}
		caps = append(caps, moved)
	}
	return caps
}

// moveUsageOf is MoveLimitUsage for one of those who count on the limit. One without a cap on what moved is left alone,
// and so is usage from before the Reset Usage that a window the save added names, of its own or of the window whose cap
// it took.
func (gs *LocalGovernanceStore) moveUsageOf(ref schemas.LimitRef, held, next *registry.Limit, caps []movedCap, now time.Time, follow func(from, to CounterKey, move UsageMove)) {
	owner := schemas.CountsForOwner(ref.ConsumerType, ref.ConsumerID)
	keyOf := func(w *registry.LimitWindow) CounterKey {
		return CounterKey{WindowID: w.ID, ConsumerType: ref.ConsumerType, ConsumerID: ref.ConsumerID}
	}
	// As they are before any move: a window can lose one cap and get the other.
	var counted [2]*CounterState
	for i := range caps {
		counted[i], _ = gs.limitCounters.Get(keyOf(caps[i].from))
	}
	for i := range caps {
		c, used := &caps[i], counted[i]
		began, own, counts := gs.consumerTerms(held, c.from, keyOf(c.from))
		if _, capped := c.capped(own, c.from); !counts || !capped {
			continue
		}
		begins, _, _ := gs.consumerTerms(next, c.to, keyOf(c.to))
		move := func(used, st *CounterState) (CounterState, bool) {
			moved := inPeriod(held, c.from, began, used, now)
			if reset := c.to.UsageResetAt; c.was == nil && reset != nil && moved.ResetAt < unixNanos(*reset) {
				return CounterState{}, false
			}
			if !next.PeriodGoesOn(timeOfNanos(moved.Start), c.to.ResetPeriod, c.to.ResetConfig, held.CalendarAligned != next.CalendarAligned, now) {
				return CounterState{}, false
			}
			before := st
			if c.was != nil {
				cur := inPeriod(held, c.was, begins, st, now)
				before = &cur
			}
			cur := inPeriod(next, c.to, begins, before, now)
			if before == nil { // it counts since the usage it takes over did, as the save writes for the owner
				cur.ResetAt = unixNanos(c.from.CountsSince(timeOfNanos(moved.Start), timeOfNanos(moved.ResetAt)))
			}
			own, movedOwn := cur.OwnUsage(), moved.OwnUsage()
			*c.of(&own) = max(*c.of(&own), *c.of(&movedOwn))
			*c.of(&cur.LastDBUsage) = max(*c.of(&cur.LastDBUsage), *c.of(&moved.LastDBUsage))
			cur.TotalUsage = cur.LastDBUsage
			cur.TotalUsage.add(own)
			return cur, true
		}
		gs.changeCounter(keyOf(c.to), func(st *CounterState) (CounterState, bool) {
			if c.was == nil && owner && st != nil {
				// What the saved row of a window the save added has of it is every node's, this one's included. It can be
				// too little, or not there: the counters it was made from are saved from time to time.
				without := *st
				*c.of(&without.TotalUsage), *c.of(&without.LastDBUsage) = 0, 0
				return move(used, &without)
			}
			cur, ok := move(used, st)
			return cur, ok && (st == nil && cur.TotalUsage != CounterUsage{} || st != nil && cur != *st)
		})
		if c.was == nil {
			waits := usageMove{limitID: next.ID, from: keyOf(c.from), to: keyOf(c.to), of: c.of}
			if used != nil {
				own := used.OwnUsage()
				waits.start, waits.own = used.Start, *c.of(&own)
			}
			gs.usageMovesMu.Lock()
			gs.usageMoves = append(gs.usageMoves, waits)
			gs.usageMovesMu.Unlock()
		}
		if follow != nil {
			follow(keyOf(c.from), keyOf(c.to), move)
		}
	}
}

// onlyCapped is the index of the one window of l that has the cap capOf reads, -1 when none or several do.
func onlyCapped(l *registry.Limit, capOf func(w *registry.LimitWindow) *int64) int {
	only := -1
	for i := range l.Windows {
		if capOf(&l.Windows[i]) == nil {
			continue
		}
		if only >= 0 {
			return -1
		}
		only = i
	}
	return only
}

// inPeriod is the counter of w that st, nil for none, stands for in the period now is in, for a consumer that began to
// count on w then.
func inPeriod(limit *registry.Limit, w *registry.LimitWindow, began time.Time, st *CounterState, now time.Time) CounterState {
	cur := counterAt(limit, w, began, st, now)
	if start, over := periodOver(limit, w, &cur, now); over {
		cur.begin(start)
	}
	return cur
}

// EachCounterCharged calls fn with every counter a request charged to limit ref counts under: the counter
// as it counts now, an ended period's usage gone, and what the request adds to it. It changes nothing. It is
// how a request known only from its log finds the counters ChargeLimits charged.
func (gs *LocalGovernanceStore) EachCounterCharged(ref schemas.LimitRef, usage CounterUsage, cachedReadTokens int64, fn func(key CounterKey, st CounterState, charge CounterUsage)) {
	limit, ok := gs.live.Collections.Limits.Get(ref.ID)
	if !ok {
		return
	}
	if limit.ExcludeCachedReadTokens {
		usage.Tokens = netOfCachedReads(usage.Tokens, cachedReadTokens)
	}
	now := time.Now()
	for i := range limit.Windows {
		w := &limit.Windows[i]
		key := CounterKey{WindowID: w.ID, ConsumerType: ref.ConsumerType, ConsumerID: ref.ConsumerID}
		began, _, ok := gs.consumerTerms(limit, w, key)
		if !ok {
			continue
		}
		held, _ := gs.limitCounters.Get(key)
		st := counterAt(limit, w, began, held, now)
		if start, over := periodOver(limit, w, &st, now); over {
			st.begin(start)
		}
		fn(key, st, usage)
	}
}

// currentCounter is counterAt for a stored counter, or st as it is when its window or consumer is gone.
func (gs *LocalGovernanceStore) currentCounter(key CounterKey, st *CounterState, now time.Time) CounterState {
	limit, w, ok := gs.limitOfWindow(key.WindowID)
	if !ok {
		return *st
	}
	began, _, ok := gs.consumerTerms(limit, w, key)
	if !ok {
		return *st
	}
	return counterAt(limit, w, began, st, now)
}

// OwnCaps says whose caps a consumer is held to: zero for the window's, else its own, with the units it is not
// capped in.
type OwnCaps uint8

const (
	HasOwnCaps   OwnCaps = 1 << iota // held to its own caps in all three units
	NoCostCap                        // and not capped in cost
	NoTokenCap                       // and not capped in tokens
	NoRequestCap                     // and not capped in requests
)

// ConsumerCaps is the caps a consumer is held to on a window. The zero value is the window's caps. With any flag of
// Own set, the consumer's own hold in place of the window's in every unit, and a unit left out is a cap of 0, which
// refuses: a unit that is not capped has to say so. They are values in four fields, so an answer worked out for
// every request allocates nothing and is returned in registers.
type ConsumerCaps struct {
	Cost     float64
	Tokens   int64
	Requests int64
	Own      OwnCaps
}

// cost is the cost cap a consumer with these caps has on w before any raise, and false for none.
func (c ConsumerCaps) cost(w *registry.LimitWindow) (float64, bool) {
	if c.Own != 0 {
		return c.Cost, c.Own&NoCostCap == 0
	}
	if w.MaxCost == nil {
		return 0, false
	}
	return *w.MaxCost, true
}

// tokens is the token cap a consumer with these caps has on w, and false for none.
func (c ConsumerCaps) tokens(w *registry.LimitWindow) (int64, bool) {
	if c.Own != 0 {
		return c.Tokens, c.Own&NoTokenCap == 0
	}
	if w.MaxTokens == nil {
		return 0, false
	}
	return *w.MaxTokens, true
}

// requests is the request cap a consumer with these caps has on w, and false for none.
func (c ConsumerCaps) requests(w *registry.LimitWindow) (int64, bool) {
	if c.Own != 0 {
		return c.Requests, c.Own&NoRequestCap == 0
	}
	if w.MaxRequests == nil {
		return 0, false
	}
	return *w.MaxRequests, true
}

// on is w as a consumer with these caps sees it: w itself under the window's caps, and a copy with the consumer's
// under its own, since w is shared and never edited.
func (c ConsumerCaps) on(w *registry.LimitWindow) *registry.LimitWindow {
	if c.Own == 0 {
		return w
	}
	own := *w
	own.MaxCost, own.MaxTokens, own.MaxRequests = nil, nil, nil
	if limitTo, ok := c.cost(w); ok {
		own.MaxCost = &limitTo
	}
	if limitTo, ok := c.tokens(w); ok {
		own.MaxTokens = &limitTo
	}
	if limitTo, ok := c.requests(w); ok {
		own.MaxRequests = &limitTo
	}
	return &own
}

// ConsumerTermsFunc returns the terms a consumer has on a window of limit: since when it counts there and the caps
// it is held to. ok is false when it has none: it no longer exists, or does not count on that window. The limit says
// whose it is, which the consumer's ID alone may not. It runs for every window of every request checked or charged,
// so it reads memory only.
type ConsumerTermsFunc func(limit *registry.Limit, w *registry.LimitWindow, consumerType, consumerID string) (since time.Time, caps ConsumerCaps, ok bool)

// SetConsumerTerms sets how the store learns that a consumer counts on a window, since when and with which
// caps. A build that gives one limit to several consumers sets it before any request is governed; until then a
// limit counts for its owner only.
func (gs *LocalGovernanceStore) SetConsumerTerms(fn ConsumerTermsFunc) {
	gs.termsOfConsumer.Store(&fn)
}

// overrideOf is the raised cap key's consumer has on w, nil for none.
func (gs *LocalGovernanceStore) overrideOf(w *registry.LimitWindow, key CounterKey) *configstoreTables.TableLimitOverride {
	if schemas.CountsForOwner(key.ConsumerType, key.ConsumerID) {
		return w.Override
	}
	if o, ok := gs.live.Collections.LimitOverrides.Get(registry.LimitOverrideKey(key.WindowID, key.ConsumerType, key.ConsumerID)); ok {
		return &o.TableLimitOverride
	}
	return nil
}

// consumerTerms is when key's consumer began to count on w, and the caps it is held to there. It began at the
// window's creation, or when the consumer was given the limit if that is later. That does not move the periods, which
// are the window's for everyone. ok is false for a consumer without terms or that no build answers for: it is neither
// checked nor charged, so usage settled after a consumer was deleted leaves no counter behind.
func (gs *LocalGovernanceStore) consumerTerms(limit *registry.Limit, w *registry.LimitWindow, key CounterKey) (began time.Time, caps ConsumerCaps, ok bool) {
	if schemas.CountsForOwner(key.ConsumerType, key.ConsumerID) {
		return w.CreatedAt, caps, true
	}
	fn := gs.termsOfConsumer.Load()
	if fn == nil || *fn == nil {
		return began, caps, false
	}
	began, caps, ok = (*fn)(limit, w, key.ConsumerType, key.ConsumerID)
	if began.Before(w.CreatedAt) {
		began = w.CreatedAt
	}
	return began, caps, ok
}

// periodStart is when the period of w holding now began, for a counter whose rolling periods are counted
// from anchor: a calendar boundary when the limit is calendar aligned and the period has one, otherwise
// a whole number of periods after anchor. It reads only its arguments, so every node computes the same
// instant. A window that never resets has one period, which began at anchor.
func periodStart(limit *registry.Limit, w *registry.LimitWindow, anchor, now time.Time) time.Time {
	if limit.CalendarAligned && configstoreTables.IsCalendarAlignableDuration(w.ResetPeriod) {
		return configstoreTables.GetCalendarPeriodStart(w.ResetPeriod, now, w.ResetConfig.QuarterStart())
	}
	return configstoreTables.RollingWindowStart(anchor, w.ParsedResetPeriod, now)
}

// periodOver reports whether the period st counts has ended at now, and when the current one began. The
// check, the charge and the reset sweep all ask it, so they never disagree about a period.
func periodOver(limit *registry.Limit, w *registry.LimitWindow, st *CounterState, now time.Time) (start int64, over bool) {
	if w.ParsedResetPeriod <= 0 {
		return 0, false
	}
	anchor := st.anchor(w)
	began, target := timeOfNanos(st.Start), periodStart(limit, w, anchor, now)
	if limit.CalendarAligned && configstoreTables.IsCalendarAlignableDuration(w.ResetPeriod) {
		return unixNanos(target), target.After(began)
	}
	return unixNanos(target), configstoreTables.RollingResetDue(anchor, began, target, w.ParsedResetPeriod)
}

// counterAt is the counter of w that st, the state stored for it, stands for: st itself, or for a
// counter no charge has written yet (st nil) zero usage in the period now falls in. began is when the counter's
// consumer began to count on w. A stored count
// cleared before the window's last Reset Usage reads as zero: that reset is one write to the window,
// however many consumers count on it. So is a switch to calendar periods: the rolling period open at the switch
// keeps its usage and its last clear and counts from the calendar boundary, and one that had ended reads as the
// next one without usage. A counter not written yet has the same start and last clear there, so nodes agree on
// both whether or not they counted. It does not say whether the period has ended; periodOver does.
func counterAt(limit *registry.Limit, w *registry.LimitWindow, began time.Time, st *CounterState, now time.Time) CounterState {
	var cur CounterState
	if st != nil {
		cur = *st
		anchor, start := cur.anchor(w), timeOfNanos(cur.Start)
		if opened, boundary, ok := w.CarriedPeriod(anchor); ok && start.Before(boundary) {
			if d := configstoreTables.ResetLength(*w.AlignedFromPeriod); d > 0 && configstoreTables.RollingResetDue(anchor, start, opened, d) {
				cur.begin(unixNanos(opened))
			}
			cur.Start = max(cur.Start, unixNanos(boundary))
		}
	} else {
		anchor := cur.anchor(w)
		start := periodStart(limit, w, anchor, now)
		cleared := start
		if opened, boundary, ok := w.CarriedPeriod(anchor); ok && start.Equal(boundary) {
			cleared = opened
			if opened.After(start) {
				start = opened
			}
		}
		cur.Start = unixNanos(start)
		// Nothing was cleared in the period the consumer began in, so no request is too old for it.
		if cleared.After(began) {
			cur.ResetAt = unixNanos(cleared)
		}
	}
	if w.UsageResetAt != nil {
		if reset := unixNanos(*w.UsageResetAt); reset > cur.ResetAt {
			cur.TotalUsage, cur.LastDBUsage, cur.ResetAt, cur.LoadedAt = CounterUsage{}, CounterUsage{}, reset, 0
		}
	}
	return cur
}

// costCap is the cost cap key's consumer has on w in the period that began at start: the window's, or its own
// when it has caps of its own, plus its override while that is active. ok is false for a consumer without a cost cap.
func (gs *LocalGovernanceStore) costCap(limit *registry.Limit, w *registry.LimitWindow, key CounterKey, caps ConsumerCaps, start int64) (limitTo float64, ok bool) {
	limitTo, ok = caps.cost(w)
	if !ok {
		return 0, false
	}
	o := gs.overrideOf(w, key)
	if o == nil {
		return limitTo, true
	}
	return limitTo + overrideAmount(limit, w, o, timeOfNanos(start)), true
}

// overrideAmount is what o adds to w's cost cap in the period that began at start, 0 when it is not
// active. An override for a number of periods is counted from the period it was granted in, so every node
// finds the same one without storing a remaining count. The slack absorbs the rounding of instants that
// have crossed the cluster, which would otherwise count a period too few.
func overrideAmount(limit *registry.Limit, w *registry.LimitWindow, o *configstoreTables.TableLimitOverride, start time.Time) float64 {
	const slack = time.Millisecond
	switch o.Mode {
	case configstoreTables.BudgetOverrideModeForever:
		return max(o.Amount, 0)
	case configstoreTables.BudgetOverrideModeCycles:
		if o.AnchorReset == nil {
			return 0
		}
		anchor, now, spent := o.AnchorReset.Add(slack), start.Add(slack), 0
		switch {
		case !start.After(anchor):
		case limit.CalendarAligned && configstoreTables.IsCalendarAlignableDuration(w.ResetPeriod):
			spent = configstoreTables.CountCalendarPeriods(w.ResetPeriod, anchor, now, w.ResetConfig.QuarterStart())
		case w.ParsedResetPeriod > 0:
			spent = int(now.Sub(*o.AnchorReset) / w.ParsedResetPeriod)
		}
		if spent < o.CyclesTotal {
			return max(o.Amount, 0)
		}
	}
	return 0
}

// CheckLimits reports whether any window of the given limits has reached one of its caps. Each limit is read
// once, in the order given, on its consumer's counter with what remote returns for it added, against the caps
// that consumer has, and refused in its owner's name. The first limit over a token or request cap is reported
// at once, naming every such cap it has reached. A spent cost cap is reported, the first found, only when no
// limit is over a token or request cap. Of a limit's own caps the token ones are named before the request
// ones, each in the order of its windows. Of a window whose period has ended nothing is used, also before the reset
// sweep or a charge starts the next one, so only a cap of zero refuses there. A live session's continuation is
// not held to request caps.
func (gs *LocalGovernanceStore) CheckLimits(ctx context.Context, limits []schemas.Limit, remote RemoteUsage) (Decision, error) {
	if len(limits) == 0 {
		return DecisionAllow, nil
	}
	continuation := isLiveSessionContinuation(ctx)
	now := time.Now()
	var costSpent error // the first spent cost cap
	for _, held := range limits {
		limit, ok := gs.live.Collections.Limits.Get(held.ID)
		if !ok {
			continue
		}
		var tokens, requests []string // the caps reached, in words
		for i := range limit.Windows {
			w := &limit.Windows[i]
			key := CounterKey{WindowID: w.ID, ConsumerType: held.ConsumerType, ConsumerID: held.ConsumerID}
			began, caps, ok := gs.consumerTerms(limit, w, key)
			if !ok {
				continue
			}
			st, _ := gs.limitCounters.Get(key)
			used := counterAt(limit, w, began, st, now)
			if start, over := periodOver(limit, w, &used, now); over {
				used.Start, used.TotalUsage = start, CounterUsage{}
			} else if remote != nil {
				used.TotalUsage.add(remote(key, used.ResetAt))
			}
			if limitTo, ok := gs.costCap(limit, w, key, caps, used.Start); ok && used.TotalUsage.Cost >= limitTo && costSpent == nil {
				costSpent = fmt.Errorf("%s budget exceeded: %.4f >= %.4f dollars", limitLabel(held), used.TotalUsage.Cost, limitTo)
			}
			if limitTo, ok := caps.tokens(w); ok && used.TotalUsage.Tokens >= limitTo {
				tokens = append(tokens, fmt.Sprintf("token limit exceeded (%d/%d, %s)", used.TotalUsage.Tokens, limitTo, rateLimitResetCadence(&w.ResetPeriod)))
			}
			if limitTo, ok := caps.requests(w); ok && !continuation && used.TotalUsage.Requests >= limitTo {
				requests = append(requests, fmt.Sprintf("request limit exceeded (%d/%d, %s)", used.TotalUsage.Requests, limitTo, rateLimitResetCadence(&w.ResetPeriod)))
			}
		}
		if len(tokens) == 0 && len(requests) == 0 {
			continue
		}
		decision := DecisionRateLimited
		switch {
		case len(requests) == 0:
			decision = DecisionTokenLimited
		case len(tokens) == 0:
			decision = DecisionRequestLimited
		}
		return decision, fmt.Errorf("rate limit violated for %s: %s", limitLabel(held), append(tokens, requests...))
	}
	if costSpent != nil {
		return DecisionBudgetExceeded, costSpent
	}
	return DecisionAllow, nil
}

// ChargeLimits adds usage to the counter each limit names, in every window it has, so a request is
// billed to exactly what it was checked against. Each window counts all three units whether or not it
// caps them, in one swap, so no reader sees a request's tokens without its cost. A limit that leaves
// cached reads out counts the tokens net of the cached reads ctx carries. A window whose period has
// ended starts its next one first, and one that cleared a period the request ctx names started in is
// not charged.
func (gs *LocalGovernanceStore) ChargeLimits(ctx context.Context, limits []schemas.Limit, usage CounterUsage) {
	settlement := usageSettlementOf(ctx)
	startedAt := settlement.startedAt().Truncate(gs.logTimestampPrecision)
	now := time.Now()
	for _, held := range limits {
		limit, ok := gs.live.Collections.Limits.Get(held.ID)
		if !ok {
			continue
		}
		charge := usage
		if limit.ExcludeCachedReadTokens {
			charge.Tokens = netOfCachedReads(usage.Tokens, settlement.cachedReadTokens)
		}
		for i := range limit.Windows {
			w := &limit.Windows[i]
			key := CounterKey{WindowID: w.ID, ConsumerType: held.ConsumerType, ConsumerID: held.ConsumerID}
			began, _, ok := gs.consumerTerms(limit, w, key)
			if !ok {
				continue
			}
			gs.changeCounter(key, func(st *CounterState) (CounterState, bool) {
				next := counterAt(limit, w, began, st, now)
				start, over := periodOver(limit, w, &next, now)
				if over {
					next.begin(start)
				}
				if !countsAfterUsageReset(startedAt, next.chargeCutoff()) {
					return next, over
				}
				next.TotalUsage.add(charge)
				return next, over || charge != CounterUsage{}
			})
		}
	}
}

// WindowUse is where one consumer stands on a window of a limit. The window carries the caps the consumer is held
// to: a consumer with caps of its own gets them in a copy, and the limit still has the window's.
type WindowUse struct {
	*registry.LimitWindow
	CounterUsage                                       // what the consumer used in the period it is counting
	Anchor       time.Time                             // when its rolling periods are counted from
	Start        time.Time                             // when the period it is counting began
	ClearedAt    int64                                 // when that usage was last cleared, as CounterState.ResetAt
	Override     *configstoreTables.TableLimitOverride // its raised cap, nil for none
	CostCap      float64                               // the cost cap with an active raise added, 0 when the window caps no cost
}

// NearLimitPercent is the share of a cap above which its consumer is near it: the budget bar of the dashboard changes
// colour there (NEAR_LIMIT_PERCENT, ui/lib/constants/governance.ts), so a count and a bar agree.
const NearLimitPercent = 80

// LimitLevel says how close a consumer is to a cap.
type LimitLevel int

const (
	LimitLevelBelow  LimitLevel = iota // no cap is near
	LimitLevelNear                     // more than NearLimitPercent of a cap is used
	LimitLevelUsedUp                   // a cap is reached, so requests are refused
)

// Level is how close the consumer is to the cap of the window it has used most of, its raised cap counted while active.
func (w *WindowUse) Level() LimitLevel {
	level := LimitLevelBelow
	add := func(used, limitTo float64) {
		switch {
		case used >= limitTo:
			level = LimitLevelUsedUp
		case used > limitTo*NearLimitPercent/100:
			level = max(level, LimitLevelNear)
		}
	}
	if w.MaxCost != nil {
		add(w.Cost, w.CostCap)
	}
	if w.MaxTokens != nil {
		add(float64(w.Tokens), float64(*w.MaxTokens))
	}
	if w.MaxRequests != nil {
		add(float64(w.Requests), float64(*w.MaxRequests))
	}
	return level
}

// LimitUse returns the limit ref names and where ref's consumer stands on each of its windows, with what remote
// returns for each counter added. It returns no windows for a consumer that is gone, and nil for a limit memory does not hold.
func (gs *LocalGovernanceStore) LimitUse(ref schemas.LimitRef, remote RemoteUsage) (*registry.Limit, []WindowUse) {
	limit, ok := gs.live.Collections.Limits.Get(ref.ID)
	if !ok {
		return nil, nil
	}
	now := time.Now()
	out := make([]WindowUse, 0, len(limit.Windows))
	for i := range limit.Windows {
		w := &limit.Windows[i]
		key := CounterKey{WindowID: w.ID, ConsumerType: ref.ConsumerType, ConsumerID: ref.ConsumerID}
		began, caps, ok := gs.consumerTerms(limit, w, key)
		if !ok {
			continue
		}
		st, _ := gs.limitCounters.Get(key)
		cur := counterAt(limit, w, began, st, now)
		use := WindowUse{LimitWindow: w, CounterUsage: cur.TotalUsage, Anchor: cur.anchor(w), Start: timeOfNanos(cur.Start), ClearedAt: cur.ResetAt, Override: gs.overrideOf(w, key)}
		if remote != nil {
			use.add(remote(key, cur.ResetAt))
		}
		use.CostCap, _ = gs.costCap(limit, w, key, caps, cur.Start)
		use.LimitWindow = caps.on(w)
		out = append(out, use)
	}
	return limit, out
}

// ShownLimit returns the budgets and the rate limit that show the limit ref names to a caller that knows limits as those,
// with what ref's consumer used of it now, what remote returns for each counter added. It is empty for a limit that is
// gone and for one callers know by its windows (configstore.ShownAsBudgets).
func (gs *LocalGovernanceStore) ShownLimit(ref schemas.LimitRef, remote RemoteUsage) (out configstoreTables.V2LimitSource) {
	limit, windows := gs.LimitUse(ref, remote)
	if limit == nil || !configstore.ShownAsBudgets(limit.Scope) {
		return out
	}
	uses := make([]configstoreTables.LimitWindowUse, len(windows))
	for i, w := range windows {
		uses[i] = configstoreTables.LimitWindowUse{TableLimitWindow: w.TableLimitWindow, Cost: w.Cost, Tokens: w.Tokens, Requests: w.Requests, Start: w.Start, ClearedAt: w.ClearedAt, Override: w.Override}
	}
	return configstoreTables.V2FromLimit(&limit.TableLimit, uses)
}

// OverlayLimitUsage gives the budgets and rate limits that show a limit to callers that know limits as those
// (configstore.ShownAsBudgets) what is used of it now, with what remote returns for each counter added. Those that show
// no such limit are left alone.
func (gs *LocalGovernanceStore) OverlayLimitUsage(budgets [][]configstoreTables.TableBudget, rateLimits []*configstoreTables.TableRateLimit, remote RemoteUsage) {
	shown := func(limitID string) configstoreTables.V2LimitSource {
		return gs.ShownLimit(schemas.LimitRef{ID: limitID}, remote)
	}
	for _, group := range budgets {
		for i := range group {
			budget := &group[i]
			limit, _, ok := gs.limitOfWindow(budget.ID)
			if !ok {
				continue
			}
			for _, live := range shown(limit.ID).Budgets {
				if live.ID == budget.ID {
					budget.CurrentUsage, budget.LastReset, budget.UsageResetEpoch = live.CurrentUsage, live.LastReset, live.UsageResetEpoch
					budget.RefreshOverrideCyclesRemaining()
				}
			}
		}
	}
	for _, rateLimit := range rateLimits {
		if rateLimit == nil {
			continue
		}
		if live := shown(rateLimit.ID).RateLimit; live != nil {
			rateLimit.TokenCurrentUsage, rateLimit.TokenLastReset, rateLimit.TokenUsageResetEpoch = live.TokenCurrentUsage, live.TokenLastReset, live.TokenUsageResetEpoch
			rateLimit.RequestCurrentUsage, rateLimit.RequestLastReset, rateLimit.RequestUsageResetEpoch = live.RequestCurrentUsage, live.RequestLastReset, live.RequestUsageResetEpoch
		}
	}
}

// AddLimitStatus raises status to the fullest window among limits, for each unit a window caps, with
// what remote returns for its counter added. A cap of zero has no percentage and is left out.
func (gs *LocalGovernanceStore) AddLimitStatus(status *BudgetAndRateLimitStatus, limits []schemas.Limit, remote RemoteUsage) {
	for _, held := range limits {
		_, windows := gs.LimitUse(held.Ref(), remote)
		for _, w := range windows {
			if w.CostCap > 0 {
				status.BudgetPercentUsed = max(status.BudgetPercentUsed, w.Cost/w.CostCap*100)
			}
			if w.MaxTokens != nil && *w.MaxTokens > 0 {
				status.RateLimitTokenPercentUsed = max(status.RateLimitTokenPercentUsed, float64(w.Tokens)/float64(*w.MaxTokens)*100)
			}
			if w.MaxRequests != nil && *w.MaxRequests > 0 {
				status.RateLimitRequestPercentUsed = max(status.RateLimitRequestPercentUsed, float64(w.Requests)/float64(*w.MaxRequests)*100)
			}
		}
	}
}

// ResetExpiredCounters starts the next period of every stored counter whose period has ended, with no
// usage, and returns the counters it reset. A counter whose window or consumer is gone is left as
// it is: nothing reads it.
func (gs *LocalGovernanceStore) ResetExpiredCounters() []CounterKey {
	now := time.Now()
	var reset []CounterKey
	gs.limitCounters.Range(func(key CounterKey, _ *CounterState) bool {
		limit, w, ok := gs.limitOfWindow(key.WindowID)
		if !ok {
			return true
		}
		began, _, ok := gs.consumerTerms(limit, w, key)
		if !ok {
			return true
		}
		if gs.changeCounter(key, func(st *CounterState) (CounterState, bool) {
			next := counterAt(limit, w, began, st, now)
			start, over := periodOver(limit, w, &next, now)
			if over {
				next.begin(start)
			}
			return next, over
		}) {
			reset = append(reset, key)
		}
		return true
	})
	return reset
}

// limitOfWindow returns the limit holding the window id, and that window.
func (gs *LocalGovernanceStore) limitOfWindow(id string) (*registry.Limit, *registry.LimitWindow, bool) {
	limit, ok := gs.live.Collections.Limits.GetBy(registry.LimitByWindow, id)
	if !ok {
		return nil, nil, false
	}
	for i := range limit.Windows {
		if limit.Windows[i].ID == id {
			return limit, &limit.Windows[i], true
		}
	}
	return nil, nil, false
}

// changeCounter stores what fn returns for the state held under key, nil when none is, retrying against
// whatever another writer stored first, and reports whether it stored. fn may run more than once and
// returns false to store nothing.
func (gs *LocalGovernanceStore) changeCounter(key CounterKey, fn func(st *CounterState) (CounterState, bool)) bool {
	for {
		st, _ := gs.limitCounters.Get(key)
		next, ok := fn(st)
		if !ok {
			return false
		}
		if livestore.CompareAndSwap(gs.limitCounters, key, st, &next) {
			return true
		}
	}
}

// unixNanos encodes an instant of a counter. The zero time is 0: time.Time{}.UnixNano() is outside int64 and
// would read back as a different instant.
func unixNanos(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixNano()
}

// timeOfNanos decodes an instant of a counter: 0 is the zero time, anything else that instant in UTC.
func timeOfNanos(n int64) time.Time {
	if n == 0 {
		return time.Time{}
	}
	return time.Unix(0, n).UTC()
}
