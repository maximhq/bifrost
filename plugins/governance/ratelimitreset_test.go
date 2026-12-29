package governance

import (
	"context"
	"fmt"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/framework/livestore/registry"
	"github.com/stretchr/testify/require"
)

const resetBenchmarkVirtualKeys = 5000

// scaleTimingBudget widens a wall-clock budget when the race detector is on,
// since it slows execution 2-20x. The regressions these budgets guard are
// orders of magnitude, so the extra headroom still catches them.
func scaleTimingBudget(budget time.Duration) time.Duration {
	if raceEnabled {
		return budget * 20
	}
	return budget
}

// timingBudgetAttempts is how many times a wall-clock assertion re-measures
// before failing. Host noise (GC pause, scheduler stall, slow runner) inflates
// one run, not all of them; the algorithmic regressions these tests guard are
// orders of magnitude over budget and fail every attempt.
const timingBudgetAttempts = 3

// TestRequestTimeRateLimitResetPerformance verifies request-time rate-limit
// reset stays constant-time with thousands of embedded references. Runs as a
// regular test so it executes in CI via go test / make test-governance.
func TestRequestTimeRateLimitResetPerformance(t *testing.T) {
	ctx := context.Background()
	store, rateLimitID := seedResetBenchmarkVirtualKeys(t, resetBenchmarkVirtualKeys)

	const iterations = 1000
	// Request-time reset must stay O(1). With the reference-refresh regression
	// this exceeds 500µs per op; the fix keeps it well under 100µs. Best of
	// timingBudgetAttempts runs, so a single noisy run cannot flake the test.
	maxPerOp := scaleTimingBudget(200 * time.Microsecond)
	var bestPerOp time.Duration
	for attempt := 0; attempt < timingBudgetAttempts; attempt++ {
		start := time.Now()
		for i := 0; i < iterations; i++ {
			markRequestRateLimitExpired(store, rateLimitID)
			if err := store.BumpRateLimitUsage(ctx, rateLimitID, 0, false, true); err != nil {
				t.Fatal(err)
			}
		}
		perOp := time.Since(start) / iterations
		if bestPerOp == 0 || perOp < bestPerOp {
			bestPerOp = perOp
		}
		if bestPerOp <= maxPerOp {
			break
		}
	}
	if bestPerOp > maxPerOp {
		t.Fatalf("request-time reset too slow: %v per op (max %v) across %d attempts - likely running expensive O(N) work on the request hot path", bestPerOp, maxPerOp, timingBudgetAttempts)
	}
	t.Logf("request-time reset: %v per op (%d iterations)", bestPerOp, iterations)
}

// BenchmarkSingleRequestTimeRateLimitResetDoesNotRefreshReferences runs the same
// reset path exactly once per benchmark iteration for fixed-count profiles. The keys
// are seeded once, since each seeded store lives until the benchmark ends.
func BenchmarkSingleRequestTimeRateLimitResetDoesNotRefreshReferences(b *testing.B) {
	ctx := context.Background()
	store, rateLimitID := seedResetBenchmarkVirtualKeys(b, resetBenchmarkVirtualKeys)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		markRequestRateLimitExpired(store, rateLimitID)
		b.StartTimer()
		if err := store.BumpRateLimitUsage(ctx, rateLimitID, 0, false, true); err != nil {
			b.Fatal(err)
		}
	}
}

// TestRequestTimeRateLimitResetSkipsReferenceRefresh verifies request-time resets
// keep canonical side effects and leave the keys naming the rate limit as they were.
func TestRequestTimeRateLimitResetSkipsReferenceRefresh(t *testing.T) {
	ctx := context.Background()
	store, rateLimitID := seedResetBenchmarkVirtualKeys(t, 10)
	staleRateLimit := store.LoadRateLimit(ctx, rateLimitID)
	markRequestRateLimitExpired(store, rateLimitID)

	resetHookCalls := 0
	store.SetResetHooks(nil, func(resetRateLimits []*configstoreTables.TableRateLimit) {
		resetHookCalls++
		if len(resetRateLimits) != 1 {
			t.Fatalf("expected one reset rate limit, got %d", len(resetRateLimits))
		}
		if resetRateLimits[0].ID != rateLimitID {
			t.Fatalf("expected reset rate limit %q, got %q", rateLimitID, resetRateLimits[0].ID)
		}
	})

	if err := store.BumpRateLimitUsage(ctx, rateLimitID, 0, false, true); err != nil {
		t.Fatal(err)
	}
	resetRateLimit := store.LoadRateLimit(ctx, rateLimitID)
	if resetRateLimit == nil {
		t.Fatal("expected reset rate limit to remain loaded")
	}
	if resetRateLimit.RequestCurrentUsage != 1 {
		t.Fatalf("expected request usage to be bumped after reset, got %d", resetRateLimit.RequestCurrentUsage)
	}
	if resetRateLimit.RequestLastReset.Before(staleRateLimit.RequestLastReset) || resetRateLimit.RequestLastReset.Equal(staleRateLimit.RequestLastReset) {
		t.Fatalf("expected request reset timestamp to advance beyond %s, got %s", staleRateLimit.RequestLastReset, resetRateLimit.RequestLastReset)
	}
	if resetHookCalls != 1 {
		t.Fatalf("expected request-time reset hook to fire once, got %d", resetHookCalls)
	}

	_, lastDBRequests, ok := rateLimitBaselines(store, rateLimitID)
	if !ok {
		t.Fatal("expected the rate limit to hold a state")
	}
	if lastDBRequests != 0 {
		t.Fatalf("expected request LastDB baseline to reset to 0, got %d", lastDBRequests)
	}

	vk, ok := store.GetVirtualKey(ctx, "sk-bf-reset-00000")
	if !ok || vk == nil {
		t.Fatal("expected seeded virtual key to remain loaded")
	}
	// The key names its rate limit by ID and holds no copy of it, so a reset has nothing on the
	// key to refresh: the mapping is all there is, and it must survive.
	if vk.RateLimitID != rateLimitID {
		t.Fatal("expected request-time reset to preserve owner-to-rate-limit ID mapping")
	}
}

// TestRequestTimeBudgetResetClearsBaselineAndGeneration checks a charge that finds its budget's
// window has passed: the budget resets first, so usage restarts from the charge, the window
// advances, the baseline clears and the reset generation moves, which is what keeps a dump row
// read before the reset from being written back.
func TestRequestTimeBudgetResetClearsBaselineAndGeneration(t *testing.T) {
	ctx := context.Background()
	store := newStandaloneStore(t)
	stale := time.Now().Add(-2 * time.Hour)
	putBudget(t, store, "budget", &configstoreTables.TableBudget{ID: "budget", MaxLimit: 1000, CurrentUsage: 40, ResetDuration: "1h", LastReset: stale})
	setBudgetBaseline(t, store, "budget", 40)
	before, _ := store.BudgetState("budget")

	require.NoError(t, store.BumpBudgetUsage(ctx, "budget", 2))

	budget := store.LoadBudget(ctx, "budget")
	require.Equal(t, 2.0, budget.CurrentUsage)
	require.True(t, budget.LastReset.After(stale), "the charge did not advance the window")
	baseline, _ := budgetBaseline(store, "budget")
	require.Zero(t, baseline, "the reset kept the old window's baseline")
	after, _ := store.BudgetState("budget")
	require.NotEqual(t, before.ResetGen, after.ResetGen, "the reset did not move the reset generation")
}

// TestRequestTimeRateLimitResetClearsOnlyOverdueCounters checks a charge that finds a rate
// limit's window has passed: each overdue counter restarts from the charge with its window
// advanced and its baseline cleared, while a counter whose window is current keeps its usage,
// window and baseline and takes the charge on top.
func TestRequestTimeRateLimitResetClearsOnlyOverdueCounters(t *testing.T) {
	for name, requestCurrent := range map[string]bool{"both overdue": false, "token overdue": true} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			store := newStandaloneStore(t)
			stale := time.Now().Add(-2 * time.Hour)
			requestWindow := stale
			if requestCurrent {
				requestWindow = time.Now()
			}
			hour := "1h"
			tokenMax, requestMax := int64(1_000_000), int64(1_000)
			putRateLimit(t, store, "rate", &configstoreTables.TableRateLimit{
				ID:                   "rate",
				TokenMaxLimit:        &tokenMax,
				TokenResetDuration:   &hour,
				TokenCurrentUsage:    400,
				TokenLastReset:       stale,
				RequestMaxLimit:      &requestMax,
				RequestResetDuration: &hour,
				RequestCurrentUsage:  40,
				RequestLastReset:     requestWindow,
			})
			setRateLimitBaselines(t, store, "rate", 400, 40)

			require.NoError(t, store.BumpRateLimitUsage(ctx, "rate", 7, true, true))

			rate := store.LoadRateLimit(ctx, "rate")
			tokens, requests, _ := rateLimitBaselines(store, "rate")
			require.Equal(t, int64(7), rate.TokenCurrentUsage)
			require.True(t, rate.TokenLastReset.After(stale), "the charge did not advance the token window")
			require.Zero(t, tokens, "the token reset kept the old window's baseline")
			if requestCurrent {
				require.Equal(t, int64(41), rate.RequestCurrentUsage, "the current request window lost its usage")
				require.True(t, rate.RequestLastReset.Equal(requestWindow), "the charge moved the current request window")
				require.Equal(t, int64(40), requests, "the charge cleared the current request window's baseline")
				return
			}
			require.Equal(t, int64(1), rate.RequestCurrentUsage)
			require.True(t, rate.RequestLastReset.After(stale), "the charge did not advance the request window")
			require.Zero(t, requests, "the request reset kept the old window's baseline")
		})
	}
}

// TestBackgroundRateLimitResetRefreshesReferences verifies a key reads the canonical reset rate
// limit after a background reset.
func TestBackgroundRateLimitResetRefreshesReferences(t *testing.T) {
	ctx := context.Background()
	store, rateLimitID := seedResetBenchmarkVirtualKeys(t, 10)
	staleRateLimit := store.LoadRateLimit(ctx, rateLimitID)
	markRequestRateLimitExpired(store, rateLimitID)

	resetRateLimits := store.ResetExpiredRateLimitsInMemory(ctx, true, rateLimitID)
	if len(resetRateLimits) != 1 {
		t.Fatalf("expected one background reset, got %d", len(resetRateLimits))
	}

	vk, ok := store.GetVirtualKey(ctx, "sk-bf-reset-00000")
	if !ok || vk == nil {
		t.Fatal("expected seeded virtual key to remain loaded")
	}
	keyRateLimit := store.LoadRateLimit(ctx, vk.RateLimitID)
	if keyRateLimit == nil {
		t.Fatal("expected the key's rate limit to resolve after a background reset")
	}
	// Reads hand out copies, so the key resolving to the reset rate limit means reading back what
	// the reset stored.
	if !reflect.DeepEqual(*keyRateLimit, *resetRateLimits[0].TableRateLimit) {
		t.Fatal("expected the key to resolve to the canonical reset object")
	}
	if vk.RateLimitID != rateLimitID {
		t.Fatal("expected background reset to preserve owner-to-rate-limit ID mapping")
	}
	if reflect.DeepEqual(*resetRateLimits[0].TableRateLimit, *staleRateLimit) {
		t.Fatal("expected canonical reset to replace stale rate-limit snapshot")
	}
}

// TestRateLimitResetConvergesForCalendarAlignedSubDayDuration reproduces
// issue #4851: an owner with calendar_aligned=true stamps IsCalendarAligned
// onto a rate limit whose reset durations are sub-day ("1m"), for which
// GetCalendarPeriodStart has no calendar boundary and returns now. The reset
// target is then "due" again immediately after every reset, so the
// reset-then-recheck loop in BumpRateLimitUsage never reaches its exit
// condition and pins one postHookWorker goroutine per request at 100% CPU
// on nanosecond-resolution clocks (Linux). This test asserts the exit
// condition directly, which is deterministic on every platform: after one
// reset, the reset target must no longer be due.
func TestRateLimitResetConvergesForCalendarAlignedSubDayDuration(t *testing.T) {
	ctx := context.Background()
	store := newStandaloneStore(t)
	rateLimitID := "calendar-aligned-subday-converge-rate-limit"
	rateLimit := buildRateLimit(rateLimitID, 1_000_000, 1_000_000) // "1m" durations
	rateLimit.IsCalendarAligned = true
	rateLimit.TokenLastReset = time.Now().Add(-2 * time.Minute)
	rateLimit.RequestLastReset = time.Now().Add(-2 * time.Minute)
	putRateLimit(t, store, rateLimitID, rateLimit)

	tokenTarget, requestTarget := store.rateLimitResetTargets(rateLimit, time.Now())
	if tokenTarget == nil && requestTarget == nil {
		t.Fatal("expected expired rate limit to be due for reset before the first reset")
	}
	if reset := store.ResetExpiredRateLimitsInMemory(ctx, true, rateLimitID); len(reset) != 1 {
		t.Fatalf("expected one rate limit reset, got %d", len(reset))
	}

	tokenTarget, requestTarget = store.rateLimitResetTargets(store.LoadRateLimit(ctx, rateLimitID), time.Now())
	if tokenTarget != nil || requestTarget != nil {
		t.Fatalf("reset target still due immediately after reset (token=%v request=%v): BumpRateLimitUsage would spin forever (issue #4851)", tokenTarget, requestTarget)
	}
}

// TestBudgetResetConvergesForCalendarAlignedSubDayDuration covers the same
// defect on the budget path: a calendar-aligned owner with a sub-day budget
// reset duration ("5h") must not be due for reset again immediately after
// resetting, or BumpBudgetUsage spins forever.
func TestBudgetResetConvergesForCalendarAlignedSubDayDuration(t *testing.T) {
	ctx := context.Background()
	store := newStandaloneStore(t)
	budgetID := "calendar-aligned-subday-converge-budget"
	budget := buildBudgetWithUsage(budgetID, 100, 42, "5h")
	budget.IsCalendarAligned = true
	budget.LastReset = time.Now().Add(-6 * time.Hour)
	putBudget(t, store, budgetID, budget)

	if store.budgetResetTarget(budget, time.Now()) == nil {
		t.Fatal("expected expired budget to be due for reset before the first reset")
	}
	if reset := store.ResetExpiredBudgetsInMemory(ctx, true, budgetID); len(reset) != 1 {
		t.Fatalf("expected one budget reset, got %d", len(reset))
	}

	if target := store.budgetResetTarget(store.LoadBudget(ctx, budgetID), time.Now()); target != nil {
		t.Fatalf("reset target still due immediately after reset (%v): BumpBudgetUsage would spin forever (issue #4851)", target)
	}
}

// TestNonPositiveDurationsAreNeverDue covers the second spin route of issue
// #4851: "0s" and negative durations parse successfully, and on the rolling
// path now.Sub(lastReset) >= duration is then true on every check, making the
// reset target perpetually due. Such durations must be treated as invalid
// (never due), and BumpRateLimitUsage/BumpBudgetUsage must still terminate
// and apply the increment.
func TestNonPositiveDurationsAreNeverDue(t *testing.T) {
	ctx := context.Background()
	for _, duration := range []string{"0s", "-5m"} {
		t.Run(duration, func(t *testing.T) {
			store := newStandaloneStore(t)
			d := duration

			rateLimitID := "non-positive-duration-rate-limit-" + duration
			rateLimit := buildRateLimit(rateLimitID, 1_000_000, 1_000_000)
			rateLimit.TokenResetDuration = &d
			rateLimit.RequestResetDuration = &d
			rateLimit.TokenLastReset = time.Now().Add(-time.Hour)
			rateLimit.RequestLastReset = time.Now().Add(-time.Hour)
			putRateLimit(t, store, rateLimitID, rateLimit)

			tokenTarget, requestTarget := store.rateLimitResetTargets(rateLimit, time.Now())
			if tokenTarget != nil || requestTarget != nil {
				t.Fatalf("non-positive duration %q must never be due (token=%v request=%v): a due target here spins BumpRateLimitUsage forever (issue #4851)", duration, tokenTarget, requestTarget)
			}
			if err := store.BumpRateLimitUsage(ctx, rateLimitID, 7, true, true); err != nil {
				t.Fatal(err)
			}
			bumped := store.LoadRateLimit(ctx, rateLimitID)
			if bumped.TokenCurrentUsage != 7 || bumped.RequestCurrentUsage != 1 {
				t.Fatalf("expected usage 7/1 after bump, got %d/%d", bumped.TokenCurrentUsage, bumped.RequestCurrentUsage)
			}

			budgetID := "non-positive-duration-budget-" + duration
			budget := buildBudgetWithUsage(budgetID, 100, 5, duration)
			budget.LastReset = time.Now().Add(-time.Hour)
			putBudget(t, store, budgetID, budget)

			if target := store.budgetResetTarget(budget, time.Now()); target != nil {
				t.Fatalf("non-positive duration %q must never be due (%v): a due target here spins BumpBudgetUsage forever (issue #4851)", duration, target)
			}
			if err := store.BumpBudgetUsage(ctx, budgetID, 1.5); err != nil {
				t.Fatal(err)
			}
			if bumpedBudget := store.LoadBudget(ctx, budgetID); bumpedBudget.CurrentUsage != 6.5 {
				t.Fatalf("expected budget usage 6.5 after bump, got %f", bumpedBudget.CurrentUsage)
			}
		})
	}
}

// TestBumpRateLimitUsageCalendarAlignedSubDayDurationTerminates guards the
// same defect end to end: BumpRateLimitUsage must return and apply the
// increment. On microsecond-resolution clocks (darwin) the broken loop can
// exit by luck when two consecutive time.Now() calls land on the same wall
// tick, so the convergence test above is the deterministic reproduction;
// this one catches the hang on nanosecond-resolution clocks (Linux CI).
func TestBumpRateLimitUsageCalendarAlignedSubDayDurationTerminates(t *testing.T) {
	ctx := context.Background()
	store := newStandaloneStore(t)
	rateLimitID := "calendar-aligned-subday-rate-limit"
	rateLimit := buildRateLimit(rateLimitID, 1_000_000, 1_000_000) // "1m" durations
	rateLimit.IsCalendarAligned = true
	putRateLimit(t, store, rateLimitID, rateLimit)

	done := make(chan error, 1)
	go func() {
		done <- store.BumpRateLimitUsage(ctx, rateLimitID, 10, true, true)
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("BumpRateLimitUsage did not return within 5s: infinite request-time reset loop on calendar-aligned sub-day duration (issue #4851)")
	}

	bumped := store.LoadRateLimit(ctx, rateLimitID)
	if bumped == nil {
		t.Fatal("expected rate limit to remain loaded")
	}
	if bumped.TokenCurrentUsage != 10 {
		t.Fatalf("expected token usage 10 after bump, got %d", bumped.TokenCurrentUsage)
	}
	if bumped.RequestCurrentUsage != 1 {
		t.Fatalf("expected request usage 1 after bump, got %d", bumped.RequestCurrentUsage)
	}
}

// TestBumpBudgetUsageCalendarAlignedSubDayDurationTerminates covers the same
// defect on the budget path: calendar-aligned owner with a sub-day budget
// reset duration ("5h") must not spin BumpBudgetUsage forever.
func TestBumpBudgetUsageCalendarAlignedSubDayDurationTerminates(t *testing.T) {
	ctx := context.Background()
	store := newStandaloneStore(t)
	budgetID := "calendar-aligned-subday-budget"
	budget := buildBudgetWithUsage(budgetID, 100, 0, "5h")
	budget.IsCalendarAligned = true
	putBudget(t, store, budgetID, budget)

	done := make(chan error, 1)
	go func() {
		done <- store.BumpBudgetUsage(ctx, budgetID, 2.5)
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("BumpBudgetUsage did not return within 5s: infinite request-time reset loop on calendar-aligned sub-day duration (issue #4851)")
	}

	bumped := store.LoadBudget(ctx, budgetID)
	if bumped == nil {
		t.Fatal("expected budget to remain loaded")
	}
	if bumped.CurrentUsage != 2.5 {
		t.Fatalf("expected budget usage 2.5 after bump, got %f", bumped.CurrentUsage)
	}
}

// TestBackgroundBudgetResetRefreshesReferences verifies a background sweep as every owner type (VK,
// team, customer) reads it: one sweep must reset the budgets each owner names, only the budgets
// that actually reset, and leave unexpired sibling budgets untouched.
func TestBackgroundBudgetResetRefreshesReferences(t *testing.T) {
	ctx := context.Background()
	h := newLiveHarness(t, &configstore.GovernanceConfig{}, nil)
	store := h.mustGovernanceStore(NewMockLogger(), nil)
	now := time.Now()

	expired := buildBudgetWithUsage("bg-budget-expired", 100, 42, "1h")
	expired.LastReset = now.Add(-2 * time.Hour)
	fresh := buildBudgetWithUsage("bg-budget-fresh", 100, 7, "1h")
	fresh.LastReset = now.Add(-10 * time.Minute)
	vk := buildVirtualKey("bg-vk", "sk-bf-bg-refresh", "Budget refresh VK", true)
	vk.Budgets = []configstoreTables.TableBudget{*expired, *fresh}
	h.putVirtualKey(vk)

	teamBudget := buildBudgetWithUsage("bg-team-budget", 200, 33, "1h")
	teamBudget.LastReset = now.Add(-2 * time.Hour)
	h.putTeam(buildTeam("bg-team", "Budget refresh team", teamBudget))

	customerBudget := buildBudgetWithUsage("bg-customer-budget", 300, 21, "1h")
	customerBudget.LastReset = now.Add(-2 * time.Hour)
	h.putCustomer(buildCustomer("bg-customer", "Budget refresh customer", customerBudget))

	reset := store.ResetExpiredBudgetsInMemory(ctx, true)
	if len(reset) != 3 {
		t.Fatalf("expected 3 expired budgets to reset (vk, team, customer), got %d", len(reset))
	}

	gotVK, ok := store.GetVirtualKey(ctx, "sk-bf-bg-refresh")
	if !ok || gotVK == nil {
		t.Fatal("expected virtual key to remain loaded")
	}
	var gotExpired, gotFresh *configstoreTables.TableBudget
	for _, id := range gotVK.BudgetIDs {
		switch id {
		case "bg-budget-expired":
			gotExpired = store.LoadBudget(ctx, id)
		case "bg-budget-fresh":
			gotFresh = store.LoadBudget(ctx, id)
		}
	}
	if gotExpired == nil || gotFresh == nil {
		t.Fatal("expected both VK budgets to survive the sweep")
	}
	if gotExpired.CurrentUsage != 0 {
		t.Fatalf("expected embedded expired VK budget zeroed after background refresh, got %f", gotExpired.CurrentUsage)
	}
	if !gotExpired.LastReset.After(now.Add(-2 * time.Hour)) {
		t.Fatalf("expected embedded expired VK budget LastReset to advance, got %v", gotExpired.LastReset)
	}
	if gotFresh.CurrentUsage != 7 {
		t.Fatalf("expected unexpired sibling budget untouched at 7, got %f", gotFresh.CurrentUsage)
	}

	gotTeam, ok := store.live.Collections.Teams.Get("bg-team")
	if !ok || gotTeam == nil {
		t.Fatal("expected team to remain loaded")
	}
	if teamBudgets := store.CollectTeamBudgets(ctx, gotTeam.ID); len(teamBudgets) != 1 || teamBudgets[0].CurrentUsage != 0 {
		t.Fatalf("expected team budget zeroed after background reset, got %+v", teamBudgets)
	}

	gotCustomer, ok := store.live.Collections.Customers.Get("bg-customer")
	if !ok || gotCustomer == nil {
		t.Fatal("expected customer to remain loaded")
	}
	if customerBudgets := store.CollectCustomerBudgets(ctx, gotCustomer.ID); len(customerBudgets) != 1 || customerBudgets[0].CurrentUsage != 0 {
		t.Fatalf("expected customer budget zeroed after background reset, got %+v", customerBudgets)
	}
}

// TestRateLimitResetAccuracyEdgeCases verifies that resets fire exactly when
// they should and only touch the counter that is actually expired, across the
// rolling and calendar-aligned semantics and their boundary conditions.
func TestRateLimitResetAccuracyEdgeCases(t *testing.T) {
	ctx := context.Background()
	now := time.Now()

	t.Run("mixed expiry resets only the expired counter", func(t *testing.T) {
		store := newStandaloneStore(t)
		tokenDuration, requestDuration := "1m", "1h"
		rl := buildRateLimit("mixed-expiry", 1_000_000, 1_000_000)
		rl.TokenResetDuration = &tokenDuration
		rl.RequestResetDuration = &requestDuration
		rl.TokenCurrentUsage = 555
		rl.TokenLastReset = now.Add(-2 * time.Minute) // expired
		rl.RequestCurrentUsage = 7
		rl.RequestLastReset = now.Add(-30 * time.Minute) // NOT expired
		putRateLimit(t, store, rl.ID, rl)

		if err := store.BumpRateLimitUsage(ctx, rl.ID, 10, true, true); err != nil {
			t.Fatal(err)
		}
		bumped := store.LoadRateLimit(ctx, rl.ID)
		if bumped.TokenCurrentUsage != 10 {
			t.Fatalf("expected token counter reset then bumped to 10, got %d", bumped.TokenCurrentUsage)
		}
		if bumped.RequestCurrentUsage != 8 {
			t.Fatalf("expected unexpired request counter preserved and bumped to 8, got %d", bumped.RequestCurrentUsage)
		}
	})

	t.Run("exact rolling boundary is due", func(t *testing.T) {
		store := newStandaloneStore(t)
		rl := buildRateLimit("exact-boundary", 1_000_000, 1_000_000)
		probe := time.Now()
		rl.TokenLastReset = probe.Add(-time.Minute) // exactly one window ago
		tok, _ := store.rateLimitResetTargets(rl, probe)
		if tok == nil {
			t.Fatal("expected token counter to be due exactly at the window boundary (>= semantics)")
		}
	})

	t.Run("one nanosecond before the boundary is not due", func(t *testing.T) {
		store := newStandaloneStore(t)
		rl := buildRateLimit("pre-boundary", 1_000_000, 1_000_000)
		probe := time.Now()
		rl.TokenLastReset = probe.Add(-time.Minute + time.Nanosecond)
		rl.RequestLastReset = probe.Add(-time.Minute + time.Nanosecond)
		tok, req := store.rateLimitResetTargets(rl, probe)
		if tok != nil || req != nil {
			t.Fatalf("expected no reset just before the window boundary, got token=%v request=%v", tok, req)
		}
	})

	t.Run("calendar day snaps LastReset to period start not now", func(t *testing.T) {
		store := newStandaloneStore(t)
		duration := "1d"
		rl := buildRateLimit("calendar-day", 1_000_000, 1_000_000)
		rl.TokenResetDuration = &duration
		rl.RequestResetDuration = &duration
		rl.IsCalendarAligned = true
		rl.TokenLastReset = now.Add(-26 * time.Hour) // last reset yesterday
		rl.RequestLastReset = now.Add(-26 * time.Hour)
		putRateLimit(t, store, rl.ID, rl)

		if reset := store.ResetExpiredRateLimitsInMemory(ctx, true, rl.ID); len(reset) != 1 {
			t.Fatalf("expected one reset, got %d", len(reset))
		}
		wantPeriodStart := configstoreTables.GetCalendarPeriodStart(duration, now, configstoreTables.QuarterStartNotApplicable)
		got := store.LoadRateLimit(ctx, rl.ID)
		if !got.TokenLastReset.Equal(wantPeriodStart) {
			t.Fatalf("calendar reset must snap TokenLastReset to the period start %v, got %v", wantPeriodStart, got.TokenLastReset)
		}
	})

	t.Run("calendar aligned within current period is not due", func(t *testing.T) {
		store := newStandaloneStore(t)
		duration := "1d"
		rl := buildRateLimit("calendar-current-period", 1_000_000, 1_000_000)
		rl.TokenResetDuration = &duration
		rl.RequestResetDuration = &duration
		rl.IsCalendarAligned = true
		periodStart := configstoreTables.GetCalendarPeriodStart(duration, now, configstoreTables.QuarterStartNotApplicable)
		rl.TokenLastReset = periodStart
		rl.RequestLastReset = periodStart
		tok, req := store.rateLimitResetTargets(rl, now)
		if tok != nil || req != nil {
			t.Fatalf("already reset at period start must not be due again, got token=%v request=%v", tok, req)
		}
	})

	t.Run("future LastReset from clock skew is not due and does not spin", func(t *testing.T) {
		store := newStandaloneStore(t)
		rl := buildRateLimit("future-last-reset", 1_000_000, 1_000_000)
		rl.TokenCurrentUsage = 3
		rl.TokenLastReset = now.Add(time.Hour) // another node's clock ahead
		rl.RequestLastReset = now.Add(time.Hour)
		putRateLimit(t, store, rl.ID, rl)

		if err := store.BumpRateLimitUsage(ctx, rl.ID, 4, true, true); err != nil {
			t.Fatal(err)
		}
		bumped := store.LoadRateLimit(ctx, rl.ID)
		if bumped.TokenCurrentUsage != 7 {
			t.Fatalf("expected future-dated counter preserved and bumped to 7, got %d", bumped.TokenCurrentUsage)
		}
	})
}

// TestCheckRateLimitEnforcesCalendarAlignedPeriodToItsLastDay pins that
// checkRateLimit decides "window closed" with the same predicate the reset path
// uses. It used to test time.Since(LastReset) >= ParseDuration(...), which
// treats 1M/1Q/1Y as 30/90/365 days: on the last day of a 31-day month, a
// 91-day quarter or a leap year the check skipped enforcement while
// rateLimitResetTargets still returned nil, so the limit was not enforced
// until the calendar boundary. synctest's clock starts at 2000-01-01 UTC (a
// leap year), so every case below lands on such a day.
func TestCheckRateLimitEnforcesCalendarAlignedPeriodToItsLastDay(t *testing.T) {
	cases := []struct {
		name     string
		duration string
		lastDay  time.Duration // offset from the period start to noon on its last day
	}{
		{"1M on Jan 31", "1M", 30*24*time.Hour + 12*time.Hour},
		{"1Q on Mar 31", "1Q", 90*24*time.Hour + 12*time.Hour},
		{"1Y on Dec 31 of a leap year", "1Y", 365*24*time.Hour + 12*time.Hour},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := context.Background()
				store := newStandaloneStore(t)
				rl := buildRateLimit("calendar-last-day-"+tc.duration, 1_000, 100)
				rl.TokenResetDuration = &tc.duration
				rl.RequestResetDuration = &tc.duration
				rl.IsCalendarAligned = true
				rl.TokenLastReset = time.Now()
				rl.RequestLastReset = time.Now()
				rl.CreatedAt = time.Now()
				rl.TokenCurrentUsage = 5_000
				rl.RequestCurrentUsage = 500
				putRateLimit(t, store, rl.ID, rl)
				limits := []schemas.Limit{{ID: rl.ID}}

				time.Sleep(tc.lastDay)
				if tok, req := store.rateLimitResetTargets(store.LoadRateLimit(ctx, rl.ID), time.Now()); tok != nil || req != nil {
					t.Fatalf("precondition: %s window must still be open at %s", tc.duration, time.Now().UTC())
				}
				// Both caps are exceeded, so both must be enforced: a decision
				// for only one of them would hide the other staying broken.
				decision, _ := store.CheckRateLimits(ctx, limits, nil, nil)
				if decision != DecisionRateLimited {
					t.Fatalf("%s rate limit over both caps was not fully enforced at %s, the last day of its calendar period: got %s, want %s", tc.duration, time.Now().UTC(), decision, DecisionRateLimited)
				}

				// Past the boundary the window is closed but unswept: the check
				// is skipped, as before, until the sweep or usage bump resets it.
				time.Sleep(24 * time.Hour)
				decision, _ = store.CheckRateLimits(ctx, limits, nil, nil)
				if decision != DecisionAllow {
					t.Fatalf("expected the closed-but-unswept %s window to be skipped at %s, got %s", tc.duration, time.Now().UTC(), decision)
				}
			})
		})
	}
}

// TestCheckRateLimitEnforcesNonPositiveResetDuration pins the second
// disagreement the shared predicate removes: time.Since(LastReset) >= 0 is
// always true, so a non-positive duration used to skip enforcement forever,
// while the reset path treats it as invalid and never resets the counter.
func TestCheckRateLimitEnforcesNonPositiveResetDuration(t *testing.T) {
	ctx := context.Background()
	store := newStandaloneStore(t)
	duration := "0m"
	rl := buildRateLimit("non-positive-check", 1_000, 100)
	rl.TokenResetDuration = &duration
	rl.RequestResetDuration = &duration
	rl.TokenCurrentUsage = 5_000
	rl.RequestCurrentUsage = 500
	putRateLimit(t, store, rl.ID, rl)

	decision, _ := store.CheckRateLimits(ctx, []schemas.Limit{{ID: rl.ID}}, nil, nil)
	if decision != DecisionRateLimited {
		t.Fatalf("rate limit over both caps with a non-positive reset duration was not fully enforced: got %s, want %s", decision, DecisionRateLimited)
	}
	// checkRateLimit runs on every request; the misconfiguration is reported
	// by the reset path, not once per check.
	if logger := store.logger.(*MockLogger); len(logger.errors) != 0 {
		t.Fatalf("checkRateLimit logged %d errors for a non-positive reset duration, want 0: %v", len(logger.errors), logger.errors)
	}
}

// BenchmarkCheckRateLimit measures the per-request cost of the window-closed
// predicate in checkRateLimit for a rolling and a calendar-aligned limit that
// are both within their window and under their caps.
func BenchmarkCheckRateLimit(b *testing.B) {
	ctx := context.Background()
	for _, tc := range []struct {
		name            string
		calendarAligned bool
	}{{"rolling", false}, {"calendar_aligned", true}} {
		b.Run(tc.name, func(b *testing.B) {
			store := newStandaloneStore(b)
			duration := "1M"
			rl := buildRateLimit("check-rate-limit-bench", 1_000_000, 1_000_000)
			rl.TokenResetDuration = &duration
			rl.RequestResetDuration = &duration
			rl.IsCalendarAligned = tc.calendarAligned
			now := time.Now()
			if tc.calendarAligned {
				now = configstoreTables.GetCalendarPeriodStart(duration, now, configstoreTables.QuarterStartNotApplicable)
			}
			rl.TokenLastReset = now
			rl.RequestLastReset = now
			putRateLimit(b, store, rl.ID, rl)
			limits := []schemas.Limit{{ID: rl.ID}}
			b.ReportAllocs()
			for b.Loop() {
				if decision, _ := store.CheckRateLimits(ctx, limits, nil, nil); decision != DecisionAllow {
					b.Fatalf("expected allow, got %s", decision)
				}
			}
		})
	}
}

// TestBackgroundResetReferenceRefreshScales guards the background-sweep scale
// problem: a sweep that does work per virtual key for each reset rate limit
// costs O(dueLimits x totalVKs) per tick, quadratic in key count. The per-reset
// budget below is what a sweep touching only the due limits sustains; since
// per-reset cost would grow linearly with VK count, at 100k keys a single 10s
// tick would become minutes of CPU - permanent 100% CPU without any infinite loop.
func TestBackgroundResetReferenceRefreshScales(t *testing.T) {
	ctx := context.Background()
	const vkCount = 3000

	cfg := &configstore.GovernanceConfig{}
	for i := 0; i < vkCount; i++ {
		rl := buildRateLimit(fmt.Sprintf("scale-rl-%06d", i), 1_000_000, 1_000_000)
		rl.RequestCurrentUsage = 9
		rl.RequestLastReset = time.Now().Add(-2 * time.Minute) // "1m" window: expired
		rl.TokenLastReset = time.Now().Add(-2 * time.Minute)
		vk := buildVirtualKeyWithRateLimit(
			fmt.Sprintf("scale-vk-%06d", i),
			fmt.Sprintf("sk-bf-scale-%06d", i),
			fmt.Sprintf("Scale VK %06d", i),
			rl,
		)
		cfg.VirtualKeys = append(cfg.VirtualKeys, *vk)
	}
	store := resetTestRecordsStore(t, cfg)

	// Best of timingBudgetAttempts sweeps; each retry re-expires every rate
	// limit so the sweep does full work again, filtering host noise without
	// weakening the O(dueLimits x totalVKs) regression guard.
	maxPerReset := scaleTimingBudget(500 * time.Microsecond)
	var bestPerReset time.Duration
	for attempt := 0; attempt < timingBudgetAttempts; attempt++ {
		if attempt > 0 {
			for i := 0; i < vkCount; i++ {
				markRequestRateLimitExpired(store, fmt.Sprintf("scale-rl-%06d", i))
			}
		}
		start := time.Now()
		reset := store.ResetExpiredRateLimitsInMemory(ctx, true) // background/ticker path
		elapsed := time.Since(start)

		if len(reset) != vkCount {
			t.Fatalf("expected all %d expired rate limits to reset, got %d", vkCount, len(reset))
		}
		perReset := elapsed / vkCount
		if bestPerReset == 0 || perReset < bestPerReset {
			bestPerReset = perReset
		}
		if bestPerReset <= maxPerReset {
			break
		}
	}
	// Reset accuracy at scale: spot-check that counters actually zeroed.
	for _, i := range []int{0, vkCount / 2, vkCount - 1} {
		rl := store.LoadRateLimit(ctx, fmt.Sprintf("scale-rl-%06d", i))
		if rl.RequestCurrentUsage != 0 {
			t.Fatalf("rate limit %06d not zeroed after background reset: %d", i, rl.RequestCurrentUsage)
		}
	}

	if bestPerReset > maxPerReset {
		t.Fatalf("background reset cost %v per reset (budget %v) with %d VKs across %d attempts; cost scales linearly with VK count, so at 100k keys one sweep is roughly %v of CPU every 10s tick - the reference refresh needs an O(owners) index or one batched pass per tick",
			bestPerReset, maxPerReset, vkCount, timingBudgetAttempts,
			time.Duration(int64(bestPerReset)*int64(100_000/vkCount))*100_000)
	}
	t.Logf("background reset: %v per reset for %d per-VK rate limits", bestPerReset, vkCount)
}

// seed100kBudgetVK adds to cfg one VK owning one budget with the given duration,
// alignment and last-reset, returning the budget ID.
func seed100kBudgetVK(cfg *configstore.GovernanceConfig, i int, duration string, calendarAligned bool, lastReset time.Time, usage float64) string {
	budgetID := fmt.Sprintf("acc-budget-%06d", i)
	budget := buildBudgetWithUsage(budgetID, 1_000_000, usage, duration)
	budget.LastReset = lastReset
	vk := buildVirtualKey(
		fmt.Sprintf("acc-vk-%06d", i),
		fmt.Sprintf("sk-bf-acc-%06d", i),
		fmt.Sprintf("Accuracy VK %06d", i),
		true,
	)
	// Alignment lives on the OWNER: loading stamps IsCalendarAligned onto
	// stored budgets from vk.CalendarAligned, exactly like production config
	// loading. Setting it on the budget alone is lost.
	vk.CalendarAligned = calendarAligned
	vk.Budgets = []configstoreTables.TableBudget{*budget}
	cfg.VirtualKeys = append(cfg.VirtualKeys, *vk)
	return budgetID
}

// TestBudgetResetAccuracyAt100kKeysAllDue seeds 100k VKs, every one owning a
// budget on a proper calendar-scale duration (1d/1w/1M, alternating rolling
// and calendar-aligned), all expired, then runs ONE background sweep and
// verifies reset accuracy on every single key: usage zeroed, rolling
// LastReset advanced past the stale value, calendar LastReset snapped exactly
// to the period start, and every key still naming its budget.
func TestBudgetResetAccuracyAt100kKeysAllDue(t *testing.T) {
	ctx := context.Background()
	const keyCount = 100_000
	durations := []string{"1d", "1w", "1M"}
	// Stale offsets guaranteed expired for both rolling and calendar semantics.
	staleOffsets := map[string]time.Duration{
		"1d": -25 * time.Hour,
		"1w": -8 * 24 * time.Hour,
		"1M": -31 * 24 * time.Hour,
	}

	seedNow := time.Now()
	staleResets := make([]time.Time, keyCount)
	cfg := &configstore.GovernanceConfig{}
	for i := 0; i < keyCount; i++ {
		duration := durations[i%3]
		stale := seedNow.Add(staleOffsets[duration])
		staleResets[i] = stale
		seed100kBudgetVK(cfg, i, duration, i%2 == 0, stale, float64(i%997)+1)
	}
	store := resetTestRecordsStore(t, cfg)

	// Best of timingBudgetAttempts sweeps; each retry re-stales every budget so
	// the sweep does full work again, filtering host noise on slow runners.
	sweepBudget := scaleTimingBudget(10 * time.Second)
	var bestElapsed time.Duration
	var beforeSweep, afterSweep time.Time
	for attempt := 0; attempt < timingBudgetAttempts; attempt++ {
		if attempt > 0 {
			for i := 0; i < keyCount; i++ {
				id := fmt.Sprintf("acc-budget-%06d", i)
				if !store.UpdateBudgetState(id, func(s LimitState) (LimitState, bool) {
					s.setLastReset(BudgetSlot, staleResets[i])
					s.Usage[BudgetSlot] = DollarCount(float64(i%997) + 1)
					return s, true
				}) {
					t.Fatalf("budget %06d missing before retry", i)
				}
			}
		}
		beforeSweep = time.Now()
		reset := store.ResetExpiredBudgetsInMemory(ctx, true)
		elapsed := time.Since(beforeSweep)
		afterSweep = time.Now()

		if len(reset) != keyCount {
			t.Fatalf("expected all %d budgets to reset, got %d", keyCount, len(reset))
		}
		if bestElapsed == 0 || elapsed < bestElapsed {
			bestElapsed = elapsed
		}
		if bestElapsed <= sweepBudget {
			break
		}
	}
	for i := 0; i < keyCount; i++ {
		duration := durations[i%3]
		budget := store.LoadBudget(ctx, fmt.Sprintf("acc-budget-%06d", i))
		if budget == nil {
			t.Fatalf("budget %06d missing after sweep", i)
		}
		if budget.CurrentUsage != 0 {
			t.Fatalf("budget %06d (%s) usage not zeroed: %f", i, duration, budget.CurrentUsage)
		}
		if i%2 == 0 {
			// Calendar-aligned: LastReset must snap exactly to the period start
			// (computed before or after the sweep - identical unless the sweep
			// straddles a period boundary).
			want1 := configstoreTables.GetCalendarPeriodStart(duration, beforeSweep, configstoreTables.QuarterStartNotApplicable)
			want2 := configstoreTables.GetCalendarPeriodStart(duration, afterSweep, configstoreTables.QuarterStartNotApplicable)
			if !budget.LastReset.Equal(want1) && !budget.LastReset.Equal(want2) {
				t.Fatalf("budget %06d (%s, calendar) LastReset %v, want period start %v", i, duration, budget.LastReset, want1)
			}
		} else if !budget.LastReset.After(staleResets[i]) {
			t.Fatalf("budget %06d (%s, rolling) LastReset did not advance: %v", i, duration, budget.LastReset)
		}
		vk, ok := store.GetVirtualKey(ctx, fmt.Sprintf("sk-bf-acc-%06d", i))
		if !ok || vk == nil {
			t.Fatalf("vk %06d missing after sweep", i)
		}
		if len(vk.BudgetIDs) != 1 || vk.BudgetIDs[0] != fmt.Sprintf("acc-budget-%06d", i) {
			t.Fatalf("vk %06d no longer names its budget: %+v", i, vk.BudgetIDs)
		}
	}
	t.Logf("dense sweep: %d budgets reset in %v (%v per reset)", keyCount, bestElapsed, bestElapsed/keyCount)
	if bestElapsed > sweepBudget {
		t.Fatalf("dense 100k sweep took %v (budget %v) across %d attempts; the background tick budget is 10s", bestElapsed, sweepBudget, timingBudgetAttempts)
	}
}

// TestBudgetResetAccuracyAt100kKeysSparse covers the sparse structure: 100k
// keys where 10%% own no budget at all, and only ~1%% of the budgeted keys are
// actually due. The sweep must reset exactly the due set, leave every
// untouched budget byte-identical in usage and LastReset, and stay fast.
func TestBudgetResetAccuracyAt100kKeysSparse(t *testing.T) {
	ctx := context.Background()
	const keyCount = 100_000

	seedNow := time.Now()
	staleWeek := seedNow.Add(-8 * 24 * time.Hour)
	freshResets := make([]time.Time, keyCount)
	dueCount := 0
	cfg := &configstore.GovernanceConfig{}
	for i := 0; i < keyCount; i++ {
		if i%10 == 7 { // sparse ownership: every 10th key has no budget
			vk := buildVirtualKey(
				fmt.Sprintf("acc-vk-%06d", i),
				fmt.Sprintf("sk-bf-acc-%06d", i),
				fmt.Sprintf("Accuracy VK %06d", i),
				true,
			)
			cfg.VirtualKeys = append(cfg.VirtualKeys, *vk)
			continue
		}
		if i%100 == 0 { // ~1% due: rolling weekly, expired
			seed100kBudgetVK(cfg, i, "1w", false, staleWeek, 500)
			dueCount++
			continue
		}
		// Not due: rolling weekly, reset recently, distinct usage per key.
		fresh := seedNow.Add(-time.Duration(i%5000+1) * time.Minute)
		freshResets[i] = fresh
		seed100kBudgetVK(cfg, i, "1w", false, fresh, float64(i%997)+1)
	}
	store := resetTestRecordsStore(t, cfg)

	// Best of timingBudgetAttempts sweeps; each retry re-stales only the due
	// set so the sweep does the same work again, filtering host noise.
	sweepBudget := scaleTimingBudget(5 * time.Second)
	var bestElapsed time.Duration
	for attempt := 0; attempt < timingBudgetAttempts; attempt++ {
		if attempt > 0 {
			for i := 0; i < keyCount; i += 100 {
				id := fmt.Sprintf("acc-budget-%06d", i)
				if !store.UpdateBudgetState(id, func(s LimitState) (LimitState, bool) {
					s.setLastReset(BudgetSlot, staleWeek)
					s.Usage[BudgetSlot] = DollarCount(500)
					return s, true
				}) {
					t.Fatalf("budget %06d missing before retry", i)
				}
			}
		}
		start := time.Now()
		reset := store.ResetExpiredBudgetsInMemory(ctx, true)
		elapsed := time.Since(start)

		if len(reset) != dueCount {
			t.Fatalf("expected exactly %d due budgets to reset, got %d", dueCount, len(reset))
		}
		if bestElapsed == 0 || elapsed < bestElapsed {
			bestElapsed = elapsed
		}
		if bestElapsed <= sweepBudget {
			break
		}
	}
	for i := 0; i < keyCount; i++ {
		if i%10 == 7 {
			continue
		}
		budget := store.LoadBudget(ctx, fmt.Sprintf("acc-budget-%06d", i))
		if budget == nil {
			t.Fatalf("budget %06d missing after sweep", i)
		}
		if i%100 == 0 {
			if budget.CurrentUsage != 0 || !budget.LastReset.After(staleWeek) {
				t.Fatalf("due budget %06d not reset: usage=%f lastReset=%v", i, budget.CurrentUsage, budget.LastReset)
			}
			continue
		}
		if wantUsage := float64(i%997) + 1; budget.CurrentUsage != wantUsage {
			t.Fatalf("untouched budget %06d usage changed: got %f want %f", i, budget.CurrentUsage, wantUsage)
		}
		if !budget.LastReset.Equal(freshResets[i]) {
			t.Fatalf("untouched budget %06d LastReset changed: got %v want %v", i, budget.LastReset, freshResets[i])
		}
	}
	t.Logf("sparse sweep: %d/%d budgets reset in %v", dueCount, keyCount, bestElapsed)
	if bestElapsed > sweepBudget {
		t.Fatalf("sparse 100k sweep took %v (budget %v) across %d attempts; expected well under the 10s tick", bestElapsed, sweepBudget, timingBudgetAttempts)
	}
}

// seedResetBenchmarkVirtualKeys builds a store holding many VKs that name one rate limit, so
// the benchmark guards against reintroducing global owner scans, and returns it with the
// rate limit's ID.
func seedResetBenchmarkVirtualKeys(tb testing.TB, virtualKeys int) (*LocalGovernanceStore, string) {
	tb.Helper()
	rateLimitID := "request-reset-rate-limit"
	rateLimit := buildRateLimit(rateLimitID, 1_000_000_000, 1_000_000_000)

	cfg := &configstore.GovernanceConfig{RateLimits: []configstoreTables.TableRateLimit{*rateLimit}}
	for i := 0; i < virtualKeys; i++ {
		vk := buildVirtualKeyWithRateLimit(
			fmt.Sprintf("reset-vk-%05d", i),
			fmt.Sprintf("sk-bf-reset-%05d", i),
			fmt.Sprintf("Reset VK %05d", i),
			rateLimit,
		)
		cfg.VirtualKeys = append(cfg.VirtualKeys, *vk)
	}

	return resetTestRecordsStore(tb, cfg), rateLimitID
}

// resetTestRecordsStore is a governance store over a live store loaded from the records cfg
// declares, the way a gateway without a config store loads config.json, so tests seeding many
// thousands of keys skip the database. Both stores close when the test ends.
func resetTestRecordsStore(tb testing.TB, cfg *configstore.GovernanceConfig) *LocalGovernanceStore {
	tb.Helper()
	ctx := context.Background()
	live, err := livestore.New()
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(live.Close)
	recs := live.Collections.FileRecords(registry.FromConfig(registry.FileInput{Governance: cfg}))
	if err := live.LoadRecords(ctx, recs); err != nil {
		tb.Fatal(err)
	}
	store, err := NewLocalGovernanceStore(ctx, NewMockLogger(), nil, live, nil)
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(store.Close)
	return store
}

// markRequestRateLimitExpired forces BumpRateLimitUsage down the request-time
// reset path on the next call.
func markRequestRateLimitExpired(store *LocalGovernanceStore, rateLimitID string) {
	store.UpdateRateLimitState(rateLimitID, func(s LimitState) (LimitState, bool) {
		s.Usage[RequestSlot] = WholeCount(123)
		s.setLastReset(RequestSlot, time.Now().Add(-2*time.Minute))
		return s, true
	})
}

// TestRateLimitCountsRequestsStraddlingWindowReset verifies that a request running
// longer than a rate limit's window is still counted against the open window when
// it finishes, for both token and request caps, so long-running requests cannot
// bypass short rate-limit windows.
func TestRateLimitCountsRequestsStraddlingWindowReset(t *testing.T) {
	const (
		totalRequests = 20
		tokensPerReq  = 500
		hold          = 90*time.Second + time.Millisecond
	)

	cases := []struct {
		name       string
		tokenMax   int64
		requestMax int64
		measure    func(*configstoreTables.TableRateLimit) int64
		perReqUnit int64
	}{
		{
			name:       "token limit",
			tokenMax:   1_000,
			requestMax: 1_000_000,
			measure:    func(rl *configstoreTables.TableRateLimit) int64 { return rl.TokenCurrentUsage },
			perReqUnit: tokensPerReq,
		},
		{
			name:       "request limit",
			tokenMax:   1_000_000,
			requestMax: 2,
			measure:    func(rl *configstoreTables.TableRateLimit) int64 { return rl.RequestCurrentUsage },
			perReqUnit: 1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := context.Background()
				store := newStandaloneStore(t)
				dur := "1m"
				rl := buildRateLimit("rl-straddle-"+tc.name, tc.tokenMax, tc.requestMax)
				rl.TokenResetDuration, rl.RequestResetDuration = &dur, &dur
				now := time.Now()
				rl.CreatedAt, rl.TokenLastReset, rl.RequestLastReset = now, now, now
				putRateLimit(t, store, rl.ID, rl)

				limits := []schemas.Limit{{ID: rl.ID}}
				tracker := NewUsageTracker(ctx, store, nil, nil, NewMockLogger())

				var admitted int
				var lastErr error
				var chargedTotal atomic.Int64
				var wg sync.WaitGroup
				for i := range totalRequests {
					store.ResetExpiredRateLimitsInMemory(ctx, false)
					if d, err := store.CheckRateLimits(ctx, limits, nil, nil); d == DecisionAllow {
						admitted++
						start, id := time.Now(), fmt.Sprintf("req-%d", i)
						wg.Add(1)
						go func() {
							defer wg.Done()
							time.Sleep(hold)
							before := tc.measure(store.LoadRateLimit(ctx, rl.ID))
							tracker.UpdateUsage(ctx, &UsageUpdate{
								RequestID:        id,
								RequestStartedAt: start,
								Success:          true,
								TokensUsed:       tokensPerReq,
								HasUsageData:     true,
								RateLimits:       limits,
							})
							after := tc.measure(store.LoadRateLimit(ctx, rl.ID))
							if after >= before {
								chargedTotal.Add(after - before)
							} else {
								chargedTotal.Add(after)
							}
						}()
					} else {
						lastErr = err
					}
					time.Sleep(10 * time.Second)
				}
				wg.Wait()

				if admitted == 0 {
					t.Fatalf("expected at least one request admitted under %s, got 0 (last error: %v)", tc.name, lastErr)
				}
				gotCharged := chargedTotal.Load()
				wantCharged := int64(admitted) * tc.perReqUnit
				if gotCharged != wantCharged {
					t.Fatalf("straddling requests dropped by %s: admitted=%d charged=%d want=%d", tc.name, admitted, gotCharged, wantCharged)
				}
				if admitted >= totalRequests {
					t.Fatalf("%s did not throttle straddling requests: admitted=%d of %d", tc.name, admitted, totalRequests)
				}
			})
		})
	}
}
