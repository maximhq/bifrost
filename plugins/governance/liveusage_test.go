package governance

import (
	"context"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/stretchr/testify/require"
)

// baselineReader is a store reporting fixed baselines for the limits it names, as a store counting
// usage on other nodes does.
type baselineReader struct {
	*LocalGovernanceStore
	budgets, tokens, requests map[string]int64
}

// GetBudgetBaselines reports the reader's budget baselines, in dollars.
func (r baselineReader) GetBudgetBaselines(context.Context) map[string]float64 {
	out := make(map[string]float64, len(r.budgets))
	for id, v := range r.budgets {
		out[id] = float64(v)
	}
	return out
}

// GetRateLimitBaselines reports the reader's token and request baselines.
func (r baselineReader) GetRateLimitBaselines(context.Context) (map[string]int64, map[string]int64) {
	return r.tokens, r.requests
}

// TestOverlayLiveUsageCarriesMemoryState checks what a response shows for a limit: the usage memory
// counts plus the reader's baseline, memory's last resets and reset epochs, and a budget's override
// cycles re-derived from the result; a limit memory does not hold keeps the row's figures, and with
// no reader nothing changes.
func TestOverlayLiveUsageCarriesMemoryState(t *testing.T) {
	ctx := context.Background()
	h, store := calendarHarness(t)
	memoryReset := time.Now().Add(-time.Hour).Truncate(time.Second)
	rowReset := memoryReset.Add(-24 * time.Hour)
	h.putBudget(&configstoreTables.TableBudget{ID: "b", MaxLimit: 10, ResetDuration: "1d", LastReset: memoryReset, CreatedAt: memoryReset})
	h.putRateLimit(&configstoreTables.TableRateLimit{ID: "rl", TokenMaxLimit: schemas.Ptr(int64(10)), TokenResetDuration: schemas.Ptr("1d"), TokenLastReset: memoryReset, RequestLastReset: memoryReset})
	resetAt := time.Now()
	_, ok := store.ResetBudgetAt(ctx, "b", resetAt)
	require.True(t, ok)
	_, ok = store.ResetRateLimitAt(ctx, "rl", &resetAt, &resetAt)
	require.True(t, ok)
	require.NoError(t, store.BumpBudgetUsage(ctx, "b", 2))
	require.NoError(t, store.BumpRateLimitUsage(ctx, "rl", 5, true, true))
	memoryBudget, memoryRateLimit := store.LoadBudget(ctx, "b"), store.LoadRateLimit(ctx, "rl")
	reader := baselineReader{LocalGovernanceStore: store, budgets: map[string]int64{"b": 4}, tokens: map[string]int64{"rl": 30}, requests: map[string]int64{"rl": 6}}

	// A two-cycle override anchored a window before memory's reset: one cycle has closed and one remains.
	anchor := memoryBudget.LastReset.Add(-24 * time.Hour)
	budget := configstoreTables.TableBudget{ID: "b", MaxLimit: 10, ResetDuration: "1d", LastReset: rowReset,
		OverrideMode: configstoreTables.BudgetOverrideModeCycles, OverrideAmount: 5, OverrideCyclesTotal: 2,
		OverrideCyclesRemaining: 2, OverrideAnchorReset: &anchor}
	unknown := configstoreTables.TableBudget{ID: "not-in-memory", CurrentUsage: 7, LastReset: rowReset}
	rateLimit := configstoreTables.TableRateLimit{ID: "rl", TokenLastReset: rowReset, RequestLastReset: rowReset}
	budgets := []configstoreTables.TableBudget{budget, unknown}
	OverlayLiveUsage(ctx, reader, [][]configstoreTables.TableBudget{budgets}, &rateLimit, nil)

	require.Equal(t, 6.0, budgets[0].CurrentUsage, "memory's usage plus the baseline")
	require.True(t, budgets[0].LastReset.Equal(memoryBudget.LastReset), "memory's last reset, not the row's")
	require.Equal(t, resetAt.UnixNano(), budgets[0].UsageResetEpoch, "memory's reset epoch")
	require.Equal(t, 1, budgets[0].OverrideCyclesRemaining, "override cycles are re-derived from memory's last reset")
	require.Equal(t, 7.0, budgets[1].CurrentUsage, "a budget memory does not hold keeps the row's usage")
	require.True(t, budgets[1].LastReset.Equal(rowReset))

	require.Equal(t, int64(35), rateLimit.TokenCurrentUsage, "memory's token usage plus the baseline")
	require.Equal(t, int64(7), rateLimit.RequestCurrentUsage, "memory's request usage plus the baseline")
	require.True(t, rateLimit.TokenLastReset.Equal(memoryRateLimit.TokenLastReset), "memory's last resets, not the row's")
	require.True(t, rateLimit.RequestLastReset.Equal(memoryRateLimit.RequestLastReset))
	require.Equal(t, resetAt.UnixNano(), rateLimit.TokenUsageResetEpoch, "memory's reset epochs")
	require.Equal(t, resetAt.UnixNano(), rateLimit.RequestUsageResetEpoch)

	untouched := []configstoreTables.TableBudget{{ID: "b", CurrentUsage: 9, LastReset: rowReset}}
	OverlayLiveUsage(ctx, nil, [][]configstoreTables.TableBudget{untouched})
	require.Equal(t, 9.0, untouched[0].CurrentUsage, "no reader changes nothing")
	require.Equal(t, 2.0, store.LoadBudget(ctx, "b").CurrentUsage, "the overlay writes nothing to memory")
}
