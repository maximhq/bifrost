package governance

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/framework/livestore/registry"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// putLimit writes a limit with its windows, replacing the rows it had, and refreshes its record. Hooks
// are skipped, so a test may write settings they would refuse.
func putLimit(tb testing.TB, store *LocalGovernanceStore, limit configstoreTables.TableLimit, windows ...configstoreTables.TableLimitWindow) {
	tb.Helper()
	db := harnessDB(tb, store).Session(&gorm.Session{SkipHooks: true})
	if limit.Scope == "" {
		limit.Scope, limit.ScopeID = "virtual_key", &limit.ID
	}
	if limit.Model == "" {
		limit.Model = "*"
	}
	require.NoError(tb, db.Where("limit_id = ?", limit.ID).Delete(&configstoreTables.TableLimitWindow{}).Error)
	require.NoError(tb, db.Save(&limit).Error)
	for i := range windows {
		windows[i].LimitID = limit.ID
		require.NoError(tb, db.Create(&windows[i]).Error)
	}
	require.NoError(tb, store.live.Refresh(tb.Context(), []livestore.Ref{{Kind: livestore.KindLimit, ID: limit.ID}}))
}

// holdCounter makes st the state held under key, whatever was there.
func holdCounter(store *LocalGovernanceStore, key CounterKey, st CounterState) {
	store.limitCounters.Put(key, &st)
}

// counterOf is the state held for a window and consumer, failing the test when there is none.
func counterOf(tb testing.TB, store *LocalGovernanceStore, windowID string, ref schemas.LimitRef) CounterState {
	tb.Helper()
	st, ok := store.limitCounters.Get(counterKey(windowID, ref))
	require.True(tb, ok, "no counter is held for window %s", windowID)
	return *st
}

// counterKey names the counter of a window that ref's consumer counts on.
func counterKey(windowID string, ref schemas.LimitRef) CounterKey {
	return CounterKey{WindowID: windowID, ConsumerType: ref.ConsumerType, ConsumerID: ref.ConsumerID}
}

// assignmentRef is limit l as the assignment id counts on it.
func assignmentRef(id string) schemas.LimitRef {
	return schemas.LimitRef{ID: "l", ConsumerType: "assignment", ConsumerID: id}
}

// consumersSince gives every consumer the caps of each window, counting since the same time.
func consumersSince(since time.Time) ConsumerTermsFunc {
	return func(*registry.Limit, *registry.LimitWindow, string, string) (time.Time, ConsumerCaps, bool) {
		return since, ConsumerCaps{}, true
	}
}

// limitsFor is the limits a request carries when it is charged to refs.
func limitsFor(refs ...schemas.LimitRef) []schemas.Limit {
	limits := make([]schemas.Limit, len(refs))
	for i, ref := range refs {
		limits[i] = schemas.Limit{ID: ref.ID, ConsumerType: ref.ConsumerType, ConsumerID: ref.ConsumerID}
	}
	return limits
}

// besideCase is one limit held three ways under one ID: a budget and a rate limit in the engine for
// those, and a window capping the same three units in the engine for windows.
type besideCase struct {
	id      string
	created time.Time
	aligned bool
	period  string
}

// putBeside writes tc's budget, rate limit and limit with the same caps.
func (tc besideCase) putBeside(tb testing.TB, store *LocalGovernanceStore, cost float64, tokens, requests int64) {
	tb.Helper()
	period := tc.period
	putBudget(tb, store, tc.id, &configstoreTables.TableBudget{MaxLimit: cost, ResetDuration: period, CreatedAt: tc.created, LastReset: tc.created, IsCalendarAligned: tc.aligned})
	putRateLimit(tb, store, tc.id, &configstoreTables.TableRateLimit{
		TokenMaxLimit: &tokens, TokenResetDuration: &period, RequestMaxLimit: &requests, RequestResetDuration: &period,
		CreatedAt: tc.created, TokenLastReset: tc.created, RequestLastReset: tc.created, IsCalendarAligned: tc.aligned,
	})
	putLimit(tb, store, configstoreTables.TableLimit{ID: tc.id, CalendarAligned: tc.aligned}, configstoreTables.TableLimitWindow{
		ID: tc.id, ResetPeriod: period, MaxCost: &cost, MaxTokens: &tokens, MaxRequests: &requests, CreatedAt: tc.created,
	})
}

// holdBeside gives both engines the same usage, period start and last clear.
func (tc besideCase) holdBeside(store *LocalGovernanceStore, usage CounterUsage, start time.Time, resetAt int64) {
	setUsage(store.budgetUsage, tc.id, func(s *LimitState) {
		s.Usage[BudgetSlot], s.ResetEpoch[BudgetSlot] = DollarCount(usage.Cost), resetAt
		s.setLastReset(BudgetSlot, start)
	})
	setUsage(store.rateLimitUsage, tc.id, func(s *LimitState) {
		s.Usage = [2]Count{WholeCount(usage.Tokens), WholeCount(usage.Requests)}
		s.ResetEpoch = [2]int64{resetAt, resetAt}
		s.setLastReset(TokenSlot, start)
		s.setLastReset(RequestSlot, start)
	})
	holdCounter(store, CounterKey{WindowID: tc.id}, CounterState{TotalUsage: usage, Start: unixNanos(start), ResetAt: resetAt})
}

// requireSame fails unless both engines hold the same usage, period start and charge cutoff.
func (tc besideCase) requireSame(tb testing.TB, store *LocalGovernanceStore, what string) {
	tb.Helper()
	budget, _ := store.budgetUsage.Get(tc.id)
	rate, _ := store.rateLimitUsage.Get(tc.id)
	got := counterOf(tb, store, tc.id, schemas.LimitRef{})
	require.Equal(tb, CounterUsage{Cost: budget.Usage[BudgetSlot].Dollars(), Tokens: rate.Usage[TokenSlot].Whole(), Requests: rate.Usage[RequestSlot].Whole()}, got.TotalUsage, "%s: usage", what)
	require.Equal(tb, budget.LastReset[BudgetSlot], got.Start, "%s: the period's start", what)
	require.Equal(tb, budget.ResetEpoch[BudgetSlot], got.chargeCutoff(), "%s: the oldest request that still counts", what)
}

// besideCases is every period kind, rolling and calendar aligned, for limits made minutes, weeks and
// more than a year ago.
func besideCases(now time.Time) []besideCase {
	var out []besideCase
	for _, period := range []string{"1h", "1d", "7d", "1w", "1M", "1Y", "never"} {
		for _, aligned := range []bool{false, true} {
			for _, age := range []time.Duration{10 * time.Minute, 40*24*time.Hour + 7*time.Hour, 500*24*time.Hour + 3*time.Hour} {
				out = append(out, besideCase{id: fmt.Sprintf("%s-aligned=%t-%s", period, aligned, age), created: now.Add(-age), aligned: aligned, period: period})
			}
		}
	}
	return out
}

// TestWindowsCountAsBudgetsAndRateLimitsDo runs the window engine beside the budget and rate limit
// engine over the same limits: from every starting usage, period start and last clear, both answer a
// check with the same decision and words, and hold the same usage, period start and charge cutoff after
// a charge and a reset sweep.
func TestWindowsCountAsBudgetsAndRateLimitsDo(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	store := newStandaloneStore(t)
	compared := 0
	for _, tc := range besideCases(now) {
		for _, caps := range []CounterUsage{{Cost: 10, Tokens: 100, Requests: 5}, {}} {
			tc.putBeside(t, store, caps.Cost, caps.Tokens, caps.Requests)
			held := []schemas.Limit{{ID: tc.id, OwnerKind: "virtual_key", OwnerName: "vk"}}
			for _, usage := range []CounterUsage{{}, {Cost: 4, Tokens: 40, Requests: 2}, {Cost: 10, Tokens: 40, Requests: 2}, {Cost: 10, Tokens: 40, Requests: 5}, {Cost: 12, Tokens: 120, Requests: 6}} {
				for _, open := range []time.Duration{time.Minute, 26 * time.Hour, 35 * 24 * time.Hour, 400 * 24 * time.Hour} {
					start := now.Add(-open)
					for _, resetAt := range []int64{0, unixNanos(start)} {
						what := fmt.Sprintf("%s caps %v usage %v opened %s ago, cleared %t", tc.id, caps, usage, open, resetAt != 0)
						tc.holdBeside(store, usage, start, resetAt)

						want, wantErr := store.CheckRateLimits(ctx, held, nil, nil)
						if want == DecisionAllow {
							want, wantErr = store.CheckBudgets(ctx, held, nil)
						}
						got, gotErr := store.CheckLimits(ctx, held, nil)
						require.Equal(t, want, got, what)
						require.Equal(t, wantErr, gotErr, what)

						for _, started := range []time.Time{{}, now, now.Add(-30 * time.Hour), now.Add(-450 * 24 * time.Hour)} {
							tc.holdBeside(store, usage, start, resetAt)
							charge := withUsageSettlement(ctx, started, 0)
							require.NoError(t, store.ChargeRateLimits(charge, held, 7, true, true))
							require.NoError(t, store.ChargeBudgets(charge, held, 0.5))
							store.ChargeLimits(charge, held, CounterUsage{Cost: 0.5, Tokens: 7, Requests: 1})
							tc.requireSame(t, store, what+", charged")
							compared++
						}

						tc.holdBeside(store, usage, start, resetAt)
						store.ResetExpiredBudgetsInMemory(ctx, false, tc.id)
						store.ResetExpiredRateLimitsInMemory(ctx, false, tc.id)
						store.ResetExpiredCounters()
						tc.requireSame(t, store, what+", swept")
					}
				}
			}
			store.limitCounters.Delete(CounterKey{WindowID: tc.id})
		}
	}
	require.Greater(t, compared, 10000)
}

// TestACounterNoChargeHasWrittenReadsAsAnIdleLimitDoes checks the counter a window has before its first
// charge: it holds the period start and charge cutoff an idle budget holds after its sweep, and zero
// usage.
func TestACounterNoChargeHasWrittenReadsAsAnIdleLimitDoes(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	store := newStandaloneStore(t)
	for _, tc := range besideCases(now) {
		tc.putBeside(t, store, 10, 100, 5)
		opened := tc.created
		if tc.aligned {
			opened = configstoreTables.GetCalendarPeriodStart(tc.period, tc.created, time.January)
		}
		setUsage(store.budgetUsage, tc.id, func(s *LimitState) { s.setLastReset(BudgetSlot, opened) })
		store.ResetExpiredBudgetsInMemory(ctx, false, tc.id)
		want, _ := store.budgetUsage.Get(tc.id)

		limit, w, ok := store.limitOfWindow(tc.id)
		require.True(t, ok)
		got := counterAt(limit, w, w.CreatedAt, nil, now)
		require.Zero(t, got.TotalUsage, tc.id)
		require.Equal(t, want.LastReset[BudgetSlot], got.Start, "%s: the period's start", tc.id)
		require.Equal(t, want.ResetEpoch[BudgetSlot], got.chargeCutoff(), "%s: the oldest request that still counts", tc.id)
		_, over := periodOver(limit, w, &got, now)
		require.False(t, over, "%s: a period read as current is not over", tc.id)
	}
}

// TestAPeriodChangeKeepsUsageAsABudgetDoes checks an edit that changes a limit's period, turns calendar
// alignment on or does both in one write, from what the reset sweep left before it: the window holds the usage
// and period start the budget holds after the next sweep, a budget being moved onto the calendar in memory.
func TestAPeriodChangeKeepsUsageAsABudgetDoes(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	store := newStandaloneStore(t)
	periods := []string{"1h", "1d", "1w", "1M", "1Y"}
	for _, from := range periods {
		for _, to := range periods {
			for _, switched := range []bool{false, true} {
				for _, open := range []time.Duration{time.Minute, 3 * time.Hour, 26 * time.Hour, 9 * 24 * time.Hour} {
					what := fmt.Sprintf("%s to %s, calendar switched on %t, opened %s ago", from, to, switched, open)
					tc := besideCase{id: "edited " + what, created: now.Add(-open), period: from}
					ownerID := "config " + what
					ownerDB := harnessDB(t, store).Session(&gorm.Session{SkipHooks: true})
					require.NoError(t, ownerDB.Create(schemas.Ptr(modelConfigHolding(ownerID, nil))).Error)
					tc.putBeside(t, store, 10, 100, 5)
					require.NoError(t, ownerDB.Model(&configstoreTables.TableBudget{}).Where("id = ?", tc.id).UpdateColumn("model_config_id", ownerID).Error)
					refreshLimit(t, store, livestore.KindBudget, tc.id, false)
					usage := CounterUsage{Cost: 4, Tokens: 40, Requests: 2}
					tc.holdBeside(store, usage, now.Add(-open), 0)
					store.ResetExpiredBudgetsInMemory(ctx, false, tc.id)
					store.ResetExpiredCounters()
					var switchedAt *time.Time
					if switched {
						store.AdoptCalendarAlignmentInMemory(ctx, tc.id, now)
						switchedAt = &now
					}
					require.NoError(t, ownerDB.Model(&configstoreTables.TableModelConfig{}).Where("id = ?", ownerID).UpdateColumn("calendar_aligned", switched).Error)
					writeLimitRow(t, store, &configstoreTables.TableBudget{ID: tc.id, MaxLimit: 10, ModelConfigID: &ownerID, ResetDuration: to, CreatedAt: tc.created, LastReset: tc.created})
					refreshLimit(t, store, livestore.KindBudget, tc.id, false)
					putLimit(t, store, configstoreTables.TableLimit{ID: tc.id, CalendarAligned: switched}, configstoreTables.TableLimitWindow{ID: tc.id, ResetPeriod: to, MaxCost: schemas.Ptr(10.0), CreatedAt: tc.created, CalendarAlignedAt: switchedAt, AlignedFromPeriod: &from})
					store.ResetExpiredBudgetsInMemory(ctx, false, tc.id)
					store.ResetExpiredCounters()
					want, _ := store.budgetUsage.Get(tc.id)
					held := counterOf(t, store, tc.id, schemas.LimitRef{})
					got := store.currentCounter(CounterKey{WindowID: tc.id}, &held, now)
					require.Equal(t, want.Usage[BudgetSlot].Dollars(), got.TotalUsage.Cost, what)
					require.Equal(t, want.LastReset[BudgetSlot], got.Start, what)
				}
			}
		}
	}
}

// TestACalendarSwitchCarriesTheOpenPeriodOver checks how a counter reads once its window's limit was switched to
// calendar periods on 18 March at 10:00: the rolling period open then keeps its usage and last clear and counts
// from the calendar boundary, also when its reset period changed with the switch or since, and one that had ended
// is reset. A node that holds no counter finds the same start and last clear, so what it saves of the other
// nodes' usage is what they would save.
func TestACalendarSwitchCarriesTheOpenPeriodOver(t *testing.T) {
	at := func(day, hour int) time.Time { return time.Date(2026, time.March, day, hour, 0, 0, 0, time.UTC) }
	switched, today := at(18, 10), at(18, 0)
	for _, tc := range []struct {
		name         string
		made, opened time.Time // the window's creation and the start of the period the counter holds
		from, period string    // the reset period at the switch, empty when no switch was written, and now
		schedule     time.Time // when the counter's own periods are counted from, zero for the window's creation
		reset, read  time.Time // the window's last Reset Usage, zero for none, and when the counter is read, zero for 11:00
		usage        float64
		start        time.Time
		cleared      time.Time // zero for never
	}{
		{name: "still open", made: at(15, 20), opened: at(17, 20), from: "1d", period: "1d", usage: 7, start: today, cleared: at(17, 20)},
		{name: "still open, the consumer's first", made: at(17, 20), opened: at(17, 20), from: "1d", period: "1d", usage: 7, start: today},
		{name: "begun after the boundary", made: at(15, 8), opened: at(18, 8), from: "1d", period: "1d", usage: 7, start: at(18, 8), cleared: at(18, 8)},
		{name: "ended before the switch", made: at(15, 20), opened: at(16, 20), from: "1d", period: "1d", start: today, cleared: at(17, 20)},
		{name: "read after the next boundary", made: at(15, 20), opened: at(17, 20), from: "1d", period: "1d", read: at(19, 1), start: at(19, 0), cleared: at(19, 0)},
		{name: "with a shorter period", made: at(8, 9), opened: at(8, 9), from: "1M", period: "1d", usage: 7, start: today},
		{name: "with a longer period", made: at(18, 7), opened: at(18, 10), from: "1h", period: "1M", usage: 7, start: at(18, 10), cleared: at(18, 10)},
		{name: "once never reset", made: at(8, 9), opened: at(8, 9), from: "never", period: "1d", usage: 7, start: today},
		{name: "with a period that has no boundary", made: at(8, 9), opened: at(18, 9), from: "1M", period: "7h", usage: 7, start: at(18, 9), cleared: at(18, 9)},
		{name: "cleared by a Reset Usage since", made: at(15, 20), opened: at(17, 20), from: "1d", period: "1d", reset: at(18, 11), start: today, cleared: at(18, 11)},
		{name: "on a schedule of its own", made: at(15, 20), opened: at(17, 15), from: "1d", period: "1d", schedule: at(10, 15), usage: 7, start: today, cleared: at(17, 15)},
		{name: "with no switch written, begun before the boundary", made: at(15, 20), opened: at(17, 20), period: "1d", start: today, cleared: today},
		{name: "with no switch written, begun on the boundary", made: at(15, 20), opened: today, period: "1d", usage: 7, start: today, cleared: today},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := tc.read
			if now.IsZero() {
				now = at(18, 11)
			}
			limit := &registry.Limit{TableLimit: configstoreTables.TableLimit{CalendarAligned: true}}
			w := &registry.LimitWindow{TableLimitWindow: configstoreTables.TableLimitWindow{ResetPeriod: tc.period, CreatedAt: tc.made}, ParsedResetPeriod: configstoreTables.ResetLength(tc.period)}
			if tc.from != "" {
				w.CalendarAlignedAt, w.AlignedFromPeriod = &switched, &tc.from
			}
			if !tc.reset.IsZero() {
				w.UsageResetAt = &tc.reset
			}
			held := &CounterState{TotalUsage: CounterUsage{Cost: 7}, Start: unixNanos(tc.opened)}
			if tc.opened.After(tc.made) || !tc.schedule.IsZero() {
				held.ResetAt = held.Start
			}
			if !tc.schedule.IsZero() {
				held.PeriodsFrom = unixNanos(tc.schedule)
			}
			read := func(st *CounterState) CounterState {
				cur := counterAt(limit, w, tc.made, st, now)
				if start, over := periodOver(limit, w, &cur, now); over {
					cur.begin(start)
				}
				return cur
			}
			var cleared int64
			if !tc.cleared.IsZero() {
				cleared = unixNanos(tc.cleared)
			}
			got := read(held)
			require.Equal(t, tc.usage, got.TotalUsage.Cost)
			require.Equal(t, tc.start, timeOfNanos(got.Start, time.UTC))
			require.Equal(t, cleared, got.ResetAt)
			if tc.schedule.IsZero() && tc.period != "7h" {
				none := read(nil)
				require.Equal(t, [2]int64{got.Start, got.ResetAt}, [2]int64{none.Start, none.ResetAt}, "a node that holds no counter")
			}
		})
	}
}

// TestTurningTheCalendarOffAndOnAgainKeepsAnOpenPeriod checks a day that is open through the calendar switched on,
// off and on again: the sweep after each step leaves its usage, and every charge adds to it.
func TestTurningTheCalendarOffAndOnAgainKeepsAnOpenPeriod(t *testing.T) {
	now := time.Now().UTC()
	today := configstoreTables.GetCalendarPeriodStart("1d", now, time.January)
	store := newStandaloneStore(t)
	// The day began before today's boundary and ends after now.
	window := configstoreTables.TableLimitWindow{ID: "w", ResetPeriod: "1d", MaxCost: schemas.Ptr(100.0), CreatedAt: today.Add(-(24*time.Hour - now.Sub(today)) / 2)}
	putLimit(t, store, configstoreTables.TableLimit{ID: "l"}, window)
	owner := schemas.LimitRef{ID: "l"}
	store.ChargeLimits(t.Context(), limitsFor(owner), CounterUsage{Cost: 1})
	for i, aligned := range []bool{true, false, true} {
		window.CalendarAlignedAt, window.AlignedFromPeriod = nil, nil
		if aligned {
			window.CalendarAlignedAt, window.AlignedFromPeriod = schemas.Ptr(time.Now().UTC()), schemas.Ptr("1d")
		}
		putLimit(t, store, configstoreTables.TableLimit{ID: "l", CalendarAligned: aligned}, window)
		require.Empty(t, store.ResetExpiredCounters(), "switch %d", i+1)
		store.ChargeLimits(t.Context(), limitsFor(owner), CounterUsage{Cost: 1})
		st := counterOf(t, store, "w", owner)
		require.Equal(t, float64(i+2), st.TotalUsage.Cost, "switch %d", i+1)
		require.Equal(t, unixNanos(today), st.Start, "switch %d", i+1)
	}
}

// TestAResetUsageClearsEveryConsumersCounter checks a Reset Usage, one write to the window: every
// consumer's count reads as zero, its period keeps its start, and a request in flight during the reset
// still counts, as it does on a budget.
func TestAResetUsageClearsEveryConsumersCounter(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	store := newStandaloneStore(t)
	consumers := []schemas.LimitRef{{ID: "l"}, assignmentRef("ana"), assignmentRef("ben")}
	store.SetConsumerTerms(consumersSince(now.Add(-3 * time.Hour)))
	window := configstoreTables.TableLimitWindow{ID: "w", ResetPeriod: "1M", MaxCost: schemas.Ptr(10.0), CreatedAt: now.Add(-3 * time.Hour)}
	putLimit(t, store, configstoreTables.TableLimit{ID: "l"}, window)
	limits := limitsFor(consumers...)
	store.ChargeLimits(ctx, limits, CounterUsage{Cost: 12})
	before := counterOf(t, store, "w", consumers[1])
	for _, limit := range limits {
		decision, _ := store.CheckLimits(ctx, []schemas.Limit{limit}, nil)
		require.Equal(t, DecisionBudgetExceeded, decision)
	}

	window.UsageResetAt = &now
	putLimit(t, store, configstoreTables.TableLimit{ID: "l"}, window)
	decision, err := store.CheckLimits(ctx, limits, nil)
	require.Equal(t, DecisionAllow, decision, err)
	store.ChargeLimits(withUsageSettlement(ctx, now.Add(-time.Minute), 0), limits, CounterUsage{Cost: 1})
	for _, consumer := range consumers {
		after := counterOf(t, store, "w", consumer)
		require.Equal(t, 1.0, after.TotalUsage.Cost)
		require.Equal(t, before.Start, after.Start)
	}
}

// TestConsumersOfOneLimitCountApart checks that each consumer spends and is refused on its own
// counter in every window, that its rolling periods are the window's whenever it was given the limit, and
// that a consumer that is gone is neither refused nor charged.
func TestConsumersOfOneLimitCountApart(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	store := newStandaloneStore(t)
	ana, ben, gone := assignmentRef("ana"), assignmentRef("ben"), assignmentRef("gone")
	since := map[string]time.Time{"ana": now.Add(-30 * time.Hour), "ben": now.Add(-time.Hour)}
	putLimit(t, store, configstoreTables.TableLimit{ID: "l"},
		configstoreTables.TableLimitWindow{ID: "day", ResetPeriod: "1d", MaxTokens: schemas.Ptr(int64(100)), CreatedAt: now.Add(-90 * time.Hour)},
		configstoreTables.TableLimitWindow{ID: "month", ResetPeriod: "1M", MaxCost: schemas.Ptr(10.0), CreatedAt: now.Add(-90 * time.Hour)})
	store.ChargeLimits(ctx, limitsFor(ana), CounterUsage{Cost: 1, Tokens: 100, Requests: 1})
	require.Zero(t, store.limitCounters.Len(), "no build answers for a consumer yet, so none is charged")

	store.SetConsumerTerms(func(_ *registry.Limit, _ *registry.LimitWindow, consumerType, consumerID string) (time.Time, ConsumerCaps, bool) {
		at, ok := since[consumerID]
		return at, ConsumerCaps{}, ok && consumerType == "assignment"
	})
	store.ChargeLimits(ctx, limitsFor(ana), CounterUsage{Cost: 11, Tokens: 100, Requests: 1})
	store.ChargeLimits(ctx, limitsFor(ben), CounterUsage{Cost: 1, Tokens: 1, Requests: 1})
	store.ChargeLimits(ctx, limitsFor(gone), CounterUsage{Cost: 11, Tokens: 100, Requests: 1})
	require.Equal(t, 4, store.limitCounters.Len(), "two windows for each of the two consumers that exist")
	require.Equal(t, unixNanos(now.Add(-18*time.Hour)), counterOf(t, store, "day", ana).Start)
	require.Equal(t, unixNanos(now.Add(-18*time.Hour)), counterOf(t, store, "day", ben).Start)
	require.Equal(t, CounterUsage{Cost: 11, Tokens: 100, Requests: 1}, counterOf(t, store, "day", ana).TotalUsage, "a window counts the units it does not cap")

	for _, tc := range []struct {
		consumer schemas.LimitRef
		want     Decision
	}{{ana, DecisionTokenLimited}, {ben, DecisionAllow}, {gone, DecisionAllow}} {
		decision, _ := store.CheckLimits(ctx, limitsFor(tc.consumer), nil)
		require.Equal(t, tc.want, decision, tc.consumer.ConsumerID)
	}
	for want, others := range map[Decision]CounterUsage{DecisionTokenLimited: {Cost: 9, Tokens: 99}, DecisionBudgetExceeded: {Cost: 9}} {
		decision, _ := store.CheckLimits(ctx, limitsFor(ben), func(key CounterKey, _ int64) CounterUsage {
			if key != counterKey(key.WindowID, ben) {
				return CounterUsage{}
			}
			return others
		})
		require.Equal(t, want, decision, "usage counted on other nodes is added")
	}
}

// Of the units a window caps, a consumer with caps of its own is held to its own amount in each, lower or higher
// than the window's, and a cap of 0 refuses its first request. A unit it is not capped in never refuses it. Its use
// is counted in every unit either way, and a raise adds to its own cost cap. The owner keeps the window's caps.
func TestAConsumerIsHeldToItsOwnCaps(t *testing.T) {
	one := CounterUsage{Cost: 1, Tokens: 1, Requests: 1}
	for name, tc := range map[string]struct {
		caps    ConsumerCaps
		raise   float64
		allowed int // requests of one unit of each kind before the refusal, -1 for no refusal
		want    Decision
		message string
	}{
		"cost below the window's":     {ConsumerCaps{Cost: 2, Own: NoTokenCap | NoRequestCap}, 0, 2, DecisionBudgetExceeded, "2.0000 >= 2.0000"},
		"cost above the window's":     {ConsumerCaps{Cost: 7, Own: NoTokenCap | NoRequestCap}, 0, 7, DecisionBudgetExceeded, "7.0000 >= 7.0000"},
		"cost raised":                 {ConsumerCaps{Cost: 2, Own: NoTokenCap | NoRequestCap}, 4, 6, DecisionBudgetExceeded, "6.0000 >= 6.0000"},
		"tokens below the window's":   {ConsumerCaps{Tokens: 2, Own: NoCostCap | NoRequestCap}, 0, 2, DecisionTokenLimited, "(2/2, "},
		"tokens above the window's":   {ConsumerCaps{Tokens: 7, Own: NoCostCap | NoRequestCap}, 0, 7, DecisionTokenLimited, "(7/7, "},
		"requests below the window's": {ConsumerCaps{Requests: 2, Own: NoCostCap | NoTokenCap}, 0, 2, DecisionRequestLimited, "(2/2, "},
		"requests above the window's": {ConsumerCaps{Requests: 7, Own: NoCostCap | NoTokenCap}, 0, 7, DecisionRequestLimited, "(7/7, "},
		"no cost":                     {ConsumerCaps{Own: NoTokenCap | NoRequestCap}, 0, 0, DecisionBudgetExceeded, "0.0000 >= 0.0000"},
		"no tokens":                   {ConsumerCaps{Own: NoCostCap | NoRequestCap}, 0, 0, DecisionTokenLimited, "(0/0, "},
		"no requests":                 {ConsumerCaps{Own: NoCostCap | NoTokenCap}, 0, 0, DecisionRequestLimited, "(0/0, "},
		"no unit named":               {ConsumerCaps{Own: HasOwnCaps}, 0, 0, DecisionRateLimited, "(0/0, "},
		"no cap":                      {ConsumerCaps{Own: NoCostCap | NoTokenCap | NoRequestCap}, 0, -1, DecisionAllow, ""},
	} {
		t.Run(name, func(t *testing.T) {
			store := newStandaloneStore(t)
			putLimit(t, store, configstoreTables.TableLimit{ID: "l"}, configstoreTables.TableLimitWindow{
				ID: "w", ResetPeriod: "1d", MaxCost: schemas.Ptr(4.0), MaxTokens: schemas.Ptr(int64(4)), MaxRequests: schemas.Ptr(int64(4)), CreatedAt: time.Now().Add(-time.Hour),
			})
			ana, owner := assignmentRef("ana"), schemas.LimitRef{ID: "l"}
			if tc.raise > 0 {
				raise := &configstoreTables.TableLimitOverride{WindowID: "w", ConsumerType: ana.ConsumerType, ConsumerID: ana.ConsumerID, Amount: tc.raise, Mode: configstoreTables.BudgetOverrideModeForever}
				require.NoError(t, harnessDB(t, store).Create(raise).Error)
				require.NoError(t, store.live.Refresh(t.Context(), []livestore.Ref{{Kind: livestore.KindLimitOverride, ID: registry.LimitOverrideKey("w", ana.ConsumerType, ana.ConsumerID)}}))
			}
			store.SetConsumerTerms(func(*registry.Limit, *registry.LimitWindow, string, string) (time.Time, ConsumerCaps, bool) {
				return time.Time{}, tc.caps, true
			})
			for n := range 10 {
				decision, err := store.CheckLimits(t.Context(), limitsFor(ana), nil)
				if n == tc.allowed {
					require.Equal(t, tc.want, decision, "after %d requests", n)
					require.ErrorContains(t, err, tc.message)
					break
				}
				require.Equal(t, DecisionAllow, decision, "after %d requests: %v", n, err)
				store.ChargeLimits(t.Context(), limitsFor(ana), one)
				require.Equal(t, CounterUsage{Cost: float64(n + 1), Tokens: int64(n + 1), Requests: int64(n + 1)}, counterOf(t, store, "w", ana).TotalUsage)
			}

			store.ChargeLimits(t.Context(), limitsFor(owner), CounterUsage{Cost: 3, Tokens: 3, Requests: 3})
			decision, _ := store.CheckLimits(t.Context(), limitsFor(owner), nil)
			require.Equal(t, DecisionAllow, decision, "the owner below the window's caps")
			store.ChargeLimits(t.Context(), limitsFor(owner), one)
			decision, _ = store.CheckLimits(t.Context(), limitsFor(owner), nil)
			require.Equal(t, DecisionRateLimited, decision, "the owner at the window's caps")
		})
	}
}

// A consumer's terms are those of the limit and window it counts on: one ID on two owners' limits has two caps, and
// a window it has no terms on neither refuses nor counts it, while the limit's other window does both.
func TestAConsumersTermsAreThoseOfTheLimitAndWindow(t *testing.T) {
	store := newStandaloneStore(t)
	for _, owner := range []string{"red", "blue"} {
		putLimit(t, store, configstoreTables.TableLimit{ID: owner, Scope: "team", ScopeID: schemas.Ptr("team " + owner)},
			configstoreTables.TableLimitWindow{ID: owner + " day", ResetPeriod: "1d", MaxCost: schemas.Ptr(100.0), CreatedAt: time.Now()},
			configstoreTables.TableLimitWindow{ID: owner + " month", ResetPeriod: "1M", MaxCost: schemas.Ptr(0.0), CreatedAt: time.Now()})
	}
	store.SetConsumerTerms(func(limit *registry.Limit, w *registry.LimitWindow, consumerType, consumerID string) (time.Time, ConsumerCaps, bool) {
		if consumerType != "assignment" || consumerID != "ana" || w.ResetPeriod != "1d" {
			return time.Time{}, ConsumerCaps{}, false
		}
		return time.Time{}, ConsumerCaps{Cost: map[string]float64{"team red": 1, "team blue": 5}[*limit.ScopeID], Own: NoTokenCap | NoRequestCap}, true
	})
	red, blue := assignmentRef("ana"), assignmentRef("ana")
	red.ID, blue.ID = "red", "blue"
	store.ChargeLimits(t.Context(), limitsFor(red, blue), CounterUsage{Cost: 2})
	for _, tc := range []struct {
		ref  schemas.LimitRef
		want Decision
	}{{red, DecisionBudgetExceeded}, {blue, DecisionAllow}} {
		decision, _ := store.CheckLimits(t.Context(), limitsFor(tc.ref), nil)
		require.Equal(t, tc.want, decision, tc.ref.ID)
		_, windows := store.LimitUse(tc.ref, nil)
		require.Len(t, windows, 1)
		require.Equal(t, tc.ref.ID+" day", windows[0].ID)
	}
	require.Equal(t, 2, store.limitCounters.Len(), "none on a window without terms")
	require.False(t, store.UpdateLimitCounter(counterKey("red month", red), func(st CounterState) CounterState { st.TotalUsage.Cost++; return st }))
}

// Where a consumer stands is told against its own caps, in what an answer shows and in the share routing reads.
// The window every other reader shares keeps the caps it has.
func TestAConsumersUseIsShownAgainstItsOwnCaps(t *testing.T) {
	store := newStandaloneStore(t)
	putLimit(t, store, configstoreTables.TableLimit{ID: "l"}, configstoreTables.TableLimitWindow{
		ID: "w", ResetPeriod: "1d", MaxCost: schemas.Ptr(100.0), MaxTokens: schemas.Ptr(int64(1000)), CreatedAt: time.Now(),
	})
	store.SetConsumerTerms(func(_ *registry.Limit, _ *registry.LimitWindow, _, consumerID string) (time.Time, ConsumerCaps, bool) {
		if consumerID != "ana" {
			return time.Time{}, ConsumerCaps{}, true
		}
		return time.Time{}, ConsumerCaps{Cost: 10, Requests: 4, Own: NoTokenCap}, true
	})
	for _, tc := range []struct {
		consumer         schemas.LimitRef
		caps             configstoreTables.TableLimitWindow
		cost, tok, reqts float64
	}{
		{assignmentRef("ana"), configstoreTables.TableLimitWindow{MaxCost: schemas.Ptr(10.0), MaxRequests: schemas.Ptr(int64(4))}, 50, 0, 25},
		{assignmentRef("ben"), configstoreTables.TableLimitWindow{MaxCost: schemas.Ptr(100.0), MaxTokens: schemas.Ptr(int64(1000))}, 5, 20, 0},
		{schemas.LimitRef{ID: "l"}, configstoreTables.TableLimitWindow{MaxCost: schemas.Ptr(100.0), MaxTokens: schemas.Ptr(int64(1000))}, 5, 20, 0},
	} {
		store.ChargeLimits(t.Context(), limitsFor(tc.consumer), CounterUsage{Cost: 5, Tokens: 200, Requests: 1})
		limit, windows := store.LimitUse(tc.consumer, nil)
		require.Len(t, windows, 1)
		w := windows[0]
		require.Equal(t, []any{tc.caps.MaxCost, tc.caps.MaxTokens, tc.caps.MaxRequests}, []any{w.MaxCost, w.MaxTokens, w.MaxRequests}, tc.consumer.ConsumerID)
		require.Equal(t, *tc.caps.MaxCost, w.CostCap)
		require.Equal(t, CounterUsage{Cost: 5, Tokens: 200, Requests: 1}, w.CounterUsage)
		require.Equal(t, 100.0, *limit.Windows[0].MaxCost)
		require.Nil(t, limit.Windows[0].MaxRequests)
		status := &BudgetAndRateLimitStatus{}
		store.AddLimitStatus(status, limitsFor(tc.consumer), nil)
		require.Equal(t, []float64{tc.cost, tc.tok, tc.reqts}, []float64{status.BudgetPercentUsed, status.RateLimitTokenPercentUsed, status.RateLimitRequestPercentUsed}, tc.consumer.ConsumerID)
	}
}

// A limit is shown to callers that know budgets and rate limits under its window's and its own ID, with the caps and the
// usage of whoever counts on it, other nodes' included. One that is gone, or that callers know by its windows, is not.
func TestALimitIsShownAsBudgetsToWhoeverCountsOnIt(t *testing.T) {
	store := newStandaloneStore(t)
	for _, scope := range []string{configstoreTables.ModelConfigScopeGlobal, "access_profile"} {
		putLimit(t, store, configstoreTables.TableLimit{ID: scope, Scope: scope, Model: "gpt-4o"}, configstoreTables.TableLimitWindow{
			ID: "w-" + scope, ResetPeriod: "1d", MaxCost: schemas.Ptr(100.0), MaxTokens: schemas.Ptr(int64(1000)), CreatedAt: time.Now(),
		})
	}
	store.SetConsumerTerms(func(*registry.Limit, *registry.LimitWindow, string, string) (time.Time, ConsumerCaps, bool) {
		return time.Time{}, ConsumerCaps{Cost: 10, Tokens: 100, Own: HasOwnCaps}, true
	})
	owner, ana := schemas.LimitRef{ID: configstoreTables.ModelConfigScopeGlobal}, assignmentRef("ana")
	ana.ID = owner.ID
	store.ChargeLimits(t.Context(), limitsFor(owner), CounterUsage{Cost: 7, Tokens: 70})
	store.ChargeLimits(t.Context(), limitsFor(ana), CounterUsage{Cost: 3, Tokens: 30})
	elsewhere := func(CounterKey, int64) CounterUsage { return CounterUsage{Cost: 1, Tokens: 10} }
	for _, tc := range []struct {
		ref  schemas.LimitRef
		want []any
	}{{owner, []any{100.0, 8.0, int64(1000), int64(80)}}, {ana, []any{10.0, 4.0, int64(100), int64(40)}}} {
		shown := store.ShownLimit(tc.ref, elsewhere)
		require.Len(t, shown.Budgets, 1)
		require.Equal(t, []string{"w-global", "global"}, []string{shown.Budgets[0].ID, shown.RateLimit.ID})
		require.Equal(t, tc.want, []any{shown.Budgets[0].MaxLimit, shown.Budgets[0].CurrentUsage, *shown.RateLimit.TokenMaxLimit, shown.RateLimit.TokenCurrentUsage})
	}
	for _, id := range []string{"access_profile", "gone"} {
		require.Zero(t, store.ShownLimit(schemas.LimitRef{ID: id}, nil), id)
	}
}

// A check allocates nothing, whoever's use it reads and whoever's caps it is held to.
func TestCheckingLimitsAllocatesNothing(t *testing.T) {
	store := newStandaloneStore(t)
	putLimit(t, store, configstoreTables.TableLimit{ID: "l"}, configstoreTables.TableLimitWindow{
		ID: "w", ResetPeriod: "1M", MaxCost: schemas.Ptr(1e9), MaxTokens: schemas.Ptr(int64(1e9)), MaxRequests: schemas.Ptr(int64(1e9)), CreatedAt: time.Now(),
	})
	store.SetConsumerTerms(func(_ *registry.Limit, w *registry.LimitWindow, _, consumerID string) (time.Time, ConsumerCaps, bool) {
		if consumerID != "ana" {
			return time.Time{}, ConsumerCaps{}, true
		}
		return time.Time{}, ConsumerCaps{Cost: *w.MaxCost / 3, Tokens: *w.MaxTokens / 3, Requests: *w.MaxRequests / 3, Own: HasOwnCaps}, true
	})
	for _, consumer := range []schemas.LimitRef{{ID: "l"}, assignmentRef("ben"), assignmentRef("ana")} {
		limits := limitsFor(consumer)
		store.ChargeLimits(t.Context(), limits, CounterUsage{Cost: 1, Tokens: 1, Requests: 1})
		require.Zero(t, testing.AllocsPerRun(100, func() { _, _ = store.CheckLimits(t.Context(), limits, nil) }), consumer.ConsumerID)
	}
}

// TestAConsumersFirstPeriodTakesARequestThatBeganBeforeIt checks the first charge of a consumer that has no
// counter yet, for a request that began before the window's current period. It counts for a consumer given the
// limit inside the period, which nothing was cleared for, and not for one that had the period before.
func TestAConsumersFirstPeriodTakesARequestThatBeganBeforeIt(t *testing.T) {
	now := time.Now().UTC()
	store := newStandaloneStore(t)
	putLimit(t, store, configstoreTables.TableLimit{ID: "l"}, configstoreTables.TableLimitWindow{ID: "day", ResetPeriod: "1d", MaxCost: schemas.Ptr(10.0), CreatedAt: now.Add(-90 * time.Hour)})
	given := map[string]time.Time{"earlier": now.Add(-30 * time.Hour), "since": now.Add(-time.Hour)}
	store.SetConsumerTerms(func(_ *registry.Limit, _ *registry.LimitWindow, _, consumerID string) (time.Time, ConsumerCaps, bool) {
		return given[consumerID], ConsumerCaps{}, true
	})
	began := now.Add(-18*time.Hour - time.Minute) // a minute before the period
	for id, want := range map[string]float64{"earlier": 0, "since": 3} {
		ref := assignmentRef(id)
		store.ChargeLimits(withUsageSettlement(t.Context(), began, 0), limitsFor(ref), CounterUsage{Cost: 3})
		store.ChargeLimits(withUsageSettlement(t.Context(), now, 0), limitsFor(ref), CounterUsage{Cost: 1})
		st := counterOf(t, store, "day", ref)
		require.Equal(t, want+1, st.TotalUsage.Cost, "given the limit %s", id)
		require.Equal(t, unixNanos(now.Add(-18*time.Hour)), st.Start)
	}
}

// TestACounterFoundWithTypeAndIDSwappedIsAnother checks a counter key holds the consumer's type and ID each
// in its own place: the two swapped name a counter nobody charged.
func TestACounterFoundWithTypeAndIDSwappedIsAnother(t *testing.T) {
	store := newStandaloneStore(t)
	putLimit(t, store, configstoreTables.TableLimit{ID: "l"}, configstoreTables.TableLimitWindow{ID: "w", ResetPeriod: "1d", MaxCost: schemas.Ptr(5.0), CreatedAt: time.Now()})
	store.SetConsumerTerms(consumersSince(time.Now()))
	ana := assignmentRef("ana")
	swapped := schemas.LimitRef{ID: "l", ConsumerType: ana.ConsumerID, ConsumerID: ana.ConsumerType}
	store.ChargeLimits(t.Context(), limitsFor(ana), CounterUsage{Cost: 1})
	require.Equal(t, 1.0, counterOf(t, store, "w", ana).TotalUsage.Cost)
	_, held := store.limitCounters.Get(counterKey("w", swapped))
	require.False(t, held)
}

// TestASpentTokenOrRequestCapIsReportedBeforeASpentCostCap checks one check of limits over both kinds of
// cap answers with the token or request refusal wherever it stands, in another limit or in another window
// of the same one, and with the first spent cost cap when nothing else is spent.
func TestASpentTokenOrRequestCapIsReportedBeforeASpentCostCap(t *testing.T) {
	store := newStandaloneStore(t)
	limit := func(id string, caps ...string) schemas.Limit {
		windows := make([]configstoreTables.TableLimitWindow, len(caps))
		for i, unit := range caps {
			w := configstoreTables.TableLimitWindow{ID: fmt.Sprintf("%s-%d", id, i), ResetPeriod: []string{"1d", "1M"}[i], CreatedAt: time.Now()}
			switch unit {
			case "cost":
				w.MaxCost = schemas.Ptr(float64(i + 1))
			case "tokens":
				w.MaxTokens = schemas.Ptr(int64(1))
			case "requests":
				w.MaxRequests = schemas.Ptr(int64(1))
			}
			windows[i] = w
		}
		putLimit(t, store, configstoreTables.TableLimit{ID: id}, windows...)
		return schemas.Limit{ID: id, OwnerKind: "owner", OwnerName: id}
	}
	cost, requests, other := limit("cost", "cost"), limit("requests", "requests"), limit("other", "cost")
	for _, tc := range []struct {
		name   string
		limits []schemas.Limit
		want   Decision
		reason string
	}{
		{"cost limit first", []schemas.Limit{cost, requests}, DecisionRequestLimited, "requests"},
		{"cost limit last", []schemas.Limit{requests, cost}, DecisionRequestLimited, "requests"},
		{"cost window first", []schemas.Limit{limit("cost-window-first", "cost", "requests")}, DecisionRequestLimited, "request limit exceeded"},
		{"cost window last", []schemas.Limit{limit("cost-window-last", "tokens", "cost")}, DecisionTokenLimited, "token limit exceeded"},
		{"two cost limits", []schemas.Limit{other, cost}, DecisionBudgetExceeded, "other"},
		{"two cost windows", []schemas.Limit{limit("two-cost-windows", "cost", "cost")}, DecisionBudgetExceeded, ">= 1.0000 dollars"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store.limitCounters.Flush()
			store.ChargeLimits(t.Context(), tc.limits, CounterUsage{Cost: 3, Tokens: 3, Requests: 3})
			decision, err := store.CheckLimits(t.Context(), tc.limits, nil)
			require.Equal(t, tc.want, decision)
			require.ErrorContains(t, err, tc.reason)
		})
	}
}

// TestALimitThatLeavesCachedReadsOutChargesTheRest checks that cached reads are left out of the tokens
// of a limit that asks for it, and counted by one that does not, and that a live session's continuation
// is held to token caps and not to request caps.
func TestALimitThatLeavesCachedReadsOutChargesTheRest(t *testing.T) {
	ctx := context.Background()
	store := newStandaloneStore(t)
	for _, id := range []string{"net", "gross"} {
		putLimit(t, store, configstoreTables.TableLimit{ID: id, ExcludeCachedReadTokens: id == "net"},
			configstoreTables.TableLimitWindow{ID: id, ResetPeriod: "1d", MaxTokens: schemas.Ptr(int64(1000)), MaxRequests: schemas.Ptr(int64(1)), CreatedAt: time.Now()})
	}
	net, gross := []schemas.Limit{{ID: "net"}}, []schemas.Limit{{ID: "gross"}}
	store.ChargeLimits(withUsageSettlement(ctx, time.Now(), 600), append(net, gross...), CounterUsage{Tokens: 1000, Requests: 1})
	require.Equal(t, int64(400), counterOf(t, store, "net", schemas.LimitRef{}).TotalUsage.Tokens)
	require.Equal(t, int64(1000), counterOf(t, store, "gross", schemas.LimitRef{}).TotalUsage.Tokens)

	live := context.WithValue(context.WithValue(ctx, schemas.BifrostContextKeySessionContinuation, true), schemas.BifrostContextKeyHTTPRequestType, schemas.LiveRequest)
	decision, _ := store.CheckLimits(ctx, net, nil)
	require.Equal(t, DecisionRequestLimited, decision)
	decision, _ = store.CheckLimits(live, net, nil)
	require.Equal(t, DecisionAllow, decision)
	decision, _ = store.CheckLimits(live, gross, nil)
	require.Equal(t, DecisionTokenLimited, decision)
}

// A request known only from its log counts under the counters, and for the amounts, a charge of it changes.
// Looking them up changes nothing.
func TestALoggedRequestCountsAsItsChargeDid(t *testing.T) {
	now := time.Now()
	ana := assignmentRef("ana")
	for _, exclude := range []bool{false, true} {
		store := newStandaloneStore(t)
		store.SetConsumerTerms(func(_ *registry.Limit, _ *registry.LimitWindow, consumerType, consumerID string) (time.Time, ConsumerCaps, bool) {
			return now.Add(-time.Hour), ConsumerCaps{}, consumerType == ana.ConsumerType && consumerID == ana.ConsumerID
		})
		putLimit(t, store, configstoreTables.TableLimit{ID: "l", ExcludeCachedReadTokens: exclude},
			configstoreTables.TableLimitWindow{ID: "day", ResetPeriod: "1d", MaxTokens: schemas.Ptr(int64(1000)), CreatedAt: now.Add(-50 * time.Hour)},
			configstoreTables.TableLimitWindow{ID: "month", ResetPeriod: "1M", MaxCost: schemas.Ptr(10.0), CreatedAt: now.Add(-50 * time.Hour)})
		holdCounter(store, CounterKey{WindowID: "day"}, CounterState{TotalUsage: CounterUsage{Cost: 9}, Start: now.Add(-50 * time.Hour).UnixNano()})
		used := CounterUsage{Cost: 0.5, Tokens: 100, Requests: 1}
		for _, ref := range []schemas.LimitRef{{ID: "l"}, ana, assignmentRef("gone")} {
			want := make(map[CounterKey]CounterState)
			store.EachCounterCharged(ref, used, 30, func(key CounterKey, st CounterState, charge CounterUsage) {
				st.TotalUsage.add(charge)
				want[key] = st
			})
			before := store.limitCounters.Len()
			store.ChargeLimits(withUsageSettlement(t.Context(), now, 30), limitsFor(ref), used)
			if ref.ConsumerID == "gone" {
				require.Empty(t, want)
				require.Equal(t, before, store.limitCounters.Len())
				continue
			}
			require.Len(t, want, 2)
			for key, st := range want {
				require.Equal(t, st, counterOf(t, store, key.WindowID, ref), "exclude=%t %s", exclude, key.WindowID)
			}
		}
		store.EachCounterCharged(schemas.LimitRef{ID: "gone"}, used, 0, func(CounterKey, CounterState, CounterUsage) { t.Error("a limit that is gone") })
	}
}

// TestACapOfZeroHoldsBetweenPeriods checks that a cost cap of zero refuses a request also when the counted period has ended
// and nothing began the next one yet. No period of it has room for a request.
func TestACapOfZeroHoldsBetweenPeriods(t *testing.T) {
	store := newStandaloneStore(t)
	now := time.Now().UTC()
	putLimit(t, store, configstoreTables.TableLimit{ID: "l"}, configstoreTables.TableLimitWindow{ID: "w", ResetPeriod: "1h", MaxCost: schemas.Ptr(0.0), CreatedAt: now.Add(-90 * time.Minute)})
	for name, began := range map[string]time.Time{"in its period": now.Add(-30 * time.Minute), "after its period": now.Add(-90 * time.Minute)} {
		t.Run(name, func(t *testing.T) {
			holdCounter(store, CounterKey{WindowID: "w"}, CounterState{Start: unixNanos(began), ResetAt: unixNanos(began)})
			decision, err := store.CheckLimits(t.Context(), limitsFor(schemas.LimitRef{ID: "l"}), nil)
			require.Equal(t, DecisionBudgetExceeded, decision, "%v", err)
		})
	}
}

// TestConcurrentChargesAndResetsLoseNoUsage charges two consumers of one window from many goroutines
// while its first periods are swept, and checks that every charge is counted once.
func TestConcurrentChargesAndResetsLoseNoUsage(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	store := newStandaloneStore(t)
	store.SetConsumerTerms(consumersSince(now.Add(-50 * time.Hour)))
	putLimit(t, store, configstoreTables.TableLimit{ID: "l"}, configstoreTables.TableLimitWindow{ID: "w", ResetPeriod: "1d", MaxCost: schemas.Ptr(10.0), CreatedAt: now.Add(-50 * time.Hour)})
	consumers := []schemas.LimitRef{{ID: "l"}, assignmentRef("ana")}
	limits := limitsFor(consumers...)
	for _, consumer := range consumers {
		holdCounter(store, counterKey("w", consumer), CounterState{TotalUsage: CounterUsage{Cost: 9}, Start: unixNanos(now.Add(-50 * time.Hour))})
	}
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			for range 200 {
				store.ChargeLimits(ctx, limits, CounterUsage{Cost: 1, Tokens: 2, Requests: 1})
				store.ResetExpiredCounters()
			}
		})
	}
	wg.Wait()
	for _, consumer := range consumers {
		require.Equal(t, CounterUsage{Cost: 3200, Tokens: 6400, Requests: 3200}, counterOf(t, store, "w", consumer).TotalUsage, "the ended period's usage is gone and no charge is lost")
	}
}

// Once a new period or a Reset Usage clears a counter loaded from its saved row, all it counts is the
// node's own.
func TestAClearedCounterHoldsNothingOfItsSavedRow(t *testing.T) {
	now := time.Now()
	saved := CounterUsage{Cost: 9, Tokens: 90, Requests: 3}
	for name, tc := range map[string]struct {
		start   time.Time
		resetAt *time.Time
	}{
		"new period":  {now.Add(-48 * time.Hour), nil},
		"reset usage": {now.Add(-time.Hour), &now},
	} {
		store := newStandaloneStore(t)
		putLimit(t, store, configstoreTables.TableLimit{ID: "l"}, configstoreTables.TableLimitWindow{
			ID: "w", ResetPeriod: "1d", MaxCost: schemas.Ptr(5.0), CreatedAt: now.Add(-time.Hour), UsageResetAt: tc.resetAt,
		})
		holdCounter(store, CounterKey{WindowID: "w"}, CounterState{TotalUsage: saved, LastDBUsage: saved, Start: tc.start.UnixNano(), ResetAt: tc.start.UnixNano()})
		charged := CounterUsage{Cost: 1, Tokens: 10, Requests: 1}
		store.ChargeLimits(t.Context(), []schemas.Limit{{ID: "l"}}, charged)
		st := counterOf(t, store, "w", schemas.LimitRef{})
		require.Equal(t, charged, st.TotalUsage, name)
		require.Equal(t, charged, st.OwnUsage(), name)
	}
}

// A change made in one step starts from the counter as it counts now: usage of an ended period is gone, a
// counter nobody charged is zero, and a window or consumer this node does not hold gets none.
func TestUpdateLimitCounterStartsFromWhatCountsNow(t *testing.T) {
	now := time.Now()
	store := newStandaloneStore(t)
	putLimit(t, store, configstoreTables.TableLimit{ID: "l"}, configstoreTables.TableLimitWindow{ID: "w", ResetPeriod: "1d", MaxCost: schemas.Ptr(5.0), CreatedAt: now.Add(-time.Hour)})
	addOne := func(st CounterState) CounterState { st.TotalUsage.Cost++; return st }
	key := CounterKey{WindowID: "w"}
	require.True(t, store.UpdateLimitCounter(key, addOne))
	require.Equal(t, 1.0, counterOf(t, store, "w", schemas.LimitRef{}).TotalUsage.Cost, "no counter yet")

	holdCounter(store, key, CounterState{TotalUsage: CounterUsage{Cost: 9}, Start: now.Add(-48 * time.Hour).UnixNano()})
	require.True(t, store.UpdateLimitCounter(key, addOne))
	st := counterOf(t, store, "w", schemas.LimitRef{})
	require.Equal(t, 1.0, st.TotalUsage.Cost, "the ended period's usage")
	require.Greater(t, st.Start, now.Add(-25*time.Hour).UnixNano())

	require.False(t, store.UpdateLimitCounter(key, func(st CounterState) CounterState { return st }), "nothing changed")
	require.False(t, store.UpdateLimitCounter(CounterKey{WindowID: "gone"}, addOne))
	unknown := CounterKey{WindowID: "w", ConsumerType: "assignment", ConsumerID: "unknown"}
	require.False(t, store.UpdateLimitCounter(unknown, addOne))
	holdCounter(store, unknown, CounterState{TotalUsage: CounterUsage{Cost: 2}, Start: now.Add(-time.Minute).UnixNano()})
	require.True(t, store.UpdateLimitCounter(unknown, addOne), "loaded before its consumer is held")
	loaded, _ := store.LimitCounter(unknown)
	require.Equal(t, 3.0, loaded.TotalUsage.Cost)
}

// BenchmarkLimitWindows compares a check and a charge of one monthly limit capping all three units with
// the budget and rate limit pair it stands for, for the limit's owner, for a consumer held to its caps and for
// one with caps of its own.
func BenchmarkLimitWindows(b *testing.B) {
	ctx := withUsageSettlement(context.Background(), time.Now(), 0)
	for _, aligned := range []bool{false, true} {
		store := newStandaloneStore(b)
		tc := besideCase{id: "bench", created: time.Now().Add(-time.Minute), aligned: aligned, period: "1M"}
		tc.putBeside(b, store, 1e12, 1e15, 1e15)
		held := []schemas.Limit{{ID: tc.id, OwnerKind: "virtual_key", OwnerName: "vk"}}
		store.ResetExpiredBudgetsInMemory(ctx, false)
		store.ResetExpiredRateLimitsInMemory(ctx, false)
		store.SetConsumerTerms(func(_ *registry.Limit, _ *registry.LimitWindow, _, consumerID string) (time.Time, ConsumerCaps, bool) {
			if consumerID == "own" {
				return tc.created, ConsumerCaps{Cost: 1e12, Tokens: 1e15, Requests: 1e15, Own: HasOwnCaps}, true
			}
			return tc.created, ConsumerCaps{}, true
		})
		consumer := []schemas.Limit{{ID: tc.id, OwnerKind: "access_profile", OwnerName: "ap", ConsumerType: "assignment", ConsumerID: "7"}}
		own := []schemas.Limit{{ID: tc.id, OwnerKind: "access_profile", OwnerName: "ap", ConsumerType: "assignment", ConsumerID: "own"}}
		for _, limits := range [][]schemas.Limit{held, consumer, own} {
			store.ChargeLimits(ctx, limits, CounterUsage{Requests: 1})
		}
		for _, bc := range []struct {
			name string
			run  func()
		}{
			{"check/pair", func() {
				_, _ = store.CheckRateLimits(ctx, held, nil, nil)
				_, _ = store.CheckBudgets(ctx, held, nil)
			}},
			{"check/window", func() {
				_, _ = store.CheckLimits(ctx, held, nil)
			}},
			{"charge/pair", func() {
				_ = store.ChargeRateLimits(ctx, held, 7, true, true)
				_ = store.ChargeBudgets(ctx, held, 0.5)
			}},
			{"charge/window", func() {
				store.ChargeLimits(ctx, held, CounterUsage{Cost: 0.5, Tokens: 7, Requests: 1})
			}},
			{"check/consumer", func() {
				_, _ = store.CheckLimits(ctx, consumer, nil)
			}},
			{"charge/consumer", func() {
				store.ChargeLimits(ctx, consumer, CounterUsage{Cost: 0.5, Tokens: 7, Requests: 1})
			}},
			{"check/own caps", func() {
				_, _ = store.CheckLimits(ctx, own, nil)
			}},
			{"charge/own caps", func() {
				store.ChargeLimits(ctx, own, CounterUsage{Cost: 0.5, Tokens: 7, Requests: 1})
			}},
		} {
			b.Run(fmt.Sprintf("aligned=%t/%s", aligned, bc.name), func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					bc.run()
				}
			})
		}
	}
}

// TestAnOwnersOverrideRaisesTheCostCapAsABudgetsDoes runs an override beside a budget's: for every
// period kind, grant length and number of periods since the grant, both refuse at the same dollar and
// both report the same percentage used. A consumer's cap is not raised by the owner's override.
func TestAnOwnersOverrideRaisesTheCostCapAsABudgetsDoes(t *testing.T) {
	now := time.Now().UTC()
	store := newStandaloneStore(t)
	for _, tc := range besideCases(now) {
		w := &registry.LimitWindow{
			TableLimitWindow:  configstoreTables.TableLimitWindow{ID: tc.id, ResetPeriod: tc.period, MaxCost: schemas.Ptr(10.0)},
			ParsedResetPeriod: configstoreTables.ResetLength(tc.period),
		}
		limit := &registry.Limit{TableLimit: configstoreTables.TableLimit{CalendarAligned: tc.aligned}}
		anchor := periodStart(limit, w, tc.created, now)
		for _, mode := range []configstoreTables.BudgetOverrideMode{configstoreTables.BudgetOverrideModeForever, configstoreTables.BudgetOverrideModeCycles} {
			if mode == configstoreTables.BudgetOverrideModeCycles && tc.period == "never" {
				continue // refused on a budget that never resets
			}
			for total := 1; total <= 3; total++ {
				cycles := total
				if mode == configstoreTables.BudgetOverrideModeForever {
					cycles = 0
				}
				for periods := -1; periods <= 4; periods++ {
					start := periodStart(limit, w, tc.created, anchor.Add(time.Duration(periods)*w.ParsedResetPeriod+w.ParsedResetPeriod/2))
					for _, drift := range []time.Duration{0, -300, 300} { // nanoseconds, as an instant sent between nodes rounds
						budget := configstoreTables.TableBudget{MaxLimit: 10, ResetDuration: tc.period, LastReset: start.Add(drift), IsCalendarAligned: tc.aligned}
						require.NoError(t, budget.SetOverrideAt(5, mode, cycles, anchor))
						budget.RefreshOverrideCyclesRemaining()
						w.Override = &configstoreTables.TableLimitOverride{WindowID: tc.id, Amount: 5, Mode: mode, CyclesTotal: cycles, AnchorReset: &anchor}
						got, ok := store.costCap(limit, w, CounterKey{}, ConsumerCaps{}, unixNanos(start.Add(drift)))
						require.True(t, ok)
						require.Equal(t, budget.EffectiveMaxLimit(), got, "%s %s for %d, %d periods on, drift %s", tc.id, mode, total, periods, drift)
						got, _ = store.costCap(limit, w, CounterKey{ConsumerType: "consumer", ConsumerID: "h"}, ConsumerCaps{}, unixNanos(start))
						require.Equal(t, 10.0, got)
					}
				}
			}
		}
	}

	// February is shorter than the 30 days a month's length parses to, and still a whole period.
	february := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	monthly := &registry.LimitWindow{
		TableLimitWindow:  configstoreTables.TableLimitWindow{ResetPeriod: "1M", MaxCost: schemas.Ptr(10.0)},
		ParsedResetPeriod: configstoreTables.ResetLength("1M"),
		Override:          &configstoreTables.TableLimitOverride{Amount: 5, Mode: configstoreTables.BudgetOverrideModeCycles, CyclesTotal: 1, AnchorReset: &february},
	}
	calendar := &registry.Limit{TableLimit: configstoreTables.TableLimit{CalendarAligned: true}}
	for start, want := range map[time.Time]float64{february: 15, february.AddDate(0, 1, 0): 10} {
		got, _ := store.costCap(calendar, monthly, CounterKey{}, ConsumerCaps{}, unixNanos(start))
		require.Equal(t, want, got, "in the month from %s", start)
	}

	putLimit(t, store, configstoreTables.TableLimit{ID: "l"}, configstoreTables.TableLimitWindow{ID: "w", ResetPeriod: "1d", MaxCost: schemas.Ptr(10.0), CreatedAt: now.Add(-time.Hour)})
	require.NoError(t, harnessDB(t, store).Create(&configstoreTables.TableLimitOverride{WindowID: "w", Amount: 10, Mode: configstoreTables.BudgetOverrideModeForever}).Error)
	require.NoError(t, store.live.Refresh(t.Context(), []livestore.Ref{{Kind: livestore.KindLimit, ID: "l"}}))
	held := []schemas.Limit{{ID: "l", OwnerKind: "virtual_key", OwnerName: "vk"}}
	store.ChargeLimits(t.Context(), held, CounterUsage{Cost: 15})
	decision, err := store.CheckLimits(t.Context(), held, nil)
	require.NoError(t, err)
	require.Equal(t, DecisionAllow, decision)
	status := &BudgetAndRateLimitStatus{}
	store.AddLimitStatus(status, held, nil)
	require.Equal(t, 75.0, status.BudgetPercentUsed)
	store.ChargeLimits(t.Context(), held, CounterUsage{Cost: 5})
	_, err = store.CheckLimits(t.Context(), held, nil)
	require.ErrorContains(t, err, "20.0000 >= 20.0000 dollars")
}
