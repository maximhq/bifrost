package governance

import (
	"context"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestNewLimitIsEnforcedInItsFirstWindow pins that a budget or rate limit whose row was created
// just after its opening LastReset, as every create path does, is enforced at once and keeps its
// usage. Its rolling window is anchored at CreatedAt, so that window used to look already due: the
// check skipped the limit and the next sweep cleared its usage.
func TestNewLimitIsEnforcedInItsFirstWindow(t *testing.T) {
	ctx := context.Background()
	store := newStandaloneStore(t)
	opened := time.Now().Add(-time.Minute)
	created := opened.Add(3 * time.Millisecond)
	duration := "1h"

	putBudget(t, store, "b", &configstoreTables.TableBudget{
		ID: "b", MaxLimit: 10, CurrentUsage: 10, ResetDuration: duration, LastReset: opened, CreatedAt: created,
	})
	limit := int64(5)
	putRateLimit(t, store, "r", &configstoreTables.TableRateLimit{
		ID:            "r",
		TokenMaxLimit: &limit, TokenResetDuration: &duration, TokenCurrentUsage: 5, TokenLastReset: opened,
		RequestMaxLimit: &limit, RequestResetDuration: &duration, RequestCurrentUsage: 5, RequestLastReset: opened,
		CreatedAt: created,
	})

	decision, err := store.CheckBudgets(ctx, []schemas.Limit{{ID: "b"}}, nil)
	require.Error(t, err, "a spent new budget refuses")
	assert.NotEqual(t, DecisionAllow, decision)
	decision, err = store.CheckRateLimits(ctx, []schemas.Limit{{ID: "r"}}, nil, nil)
	require.Error(t, err, "a spent new rate limit refuses")
	assert.NotEqual(t, DecisionAllow, decision)

	assert.Empty(t, store.ResetExpiredBudgetsInMemory(ctx, false, "b"), "the first window is not due")
	assert.Empty(t, store.ResetExpiredRateLimitsInMemory(ctx, false, "r"), "the first window is not due")
	assert.Equal(t, 10.0, store.LoadBudget(ctx, "b").CurrentUsage, "the budget keeps its usage")
	rate := store.LoadRateLimit(ctx, "r")
	assert.Equal(t, int64(5), rate.TokenCurrentUsage, "the rate limit keeps its tokens")
	assert.Equal(t, int64(5), rate.RequestCurrentUsage, "and its requests")
}
