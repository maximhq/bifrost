package governance

import (
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/stretchr/testify/require"
)

// TestNewLimitIsEnforcedInItsFirstWindow checks that a counter whose period began a moment before its window was
// written, as every create leaves it, is enforced at once and keeps its usage in the next reset sweep, although the
// window's rolling periods are counted from its creation.
func TestNewLimitIsEnforcedInItsFirstWindow(t *testing.T) {
	store := newStandaloneStore(t)
	opened := time.Now().Add(-time.Minute)
	putLimit(t, store, configstoreTables.TableLimit{ID: "l"}, configstoreTables.TableLimitWindow{
		ID: "w", ResetPeriod: "1h", MaxCost: schemas.Ptr(10.0), MaxTokens: schemas.Ptr(int64(5)), MaxRequests: schemas.Ptr(int64(5)), CreatedAt: opened.Add(3 * time.Millisecond),
	})
	key := CounterKey{WindowID: "w"}
	for want, used := range map[Decision]CounterUsage{
		DecisionBudgetExceeded: {Cost: 10},
		DecisionTokenLimited:   {Tokens: 5},
		DecisionRequestLimited: {Requests: 5},
	} {
		holdCounter(store, key, CounterState{TotalUsage: used, Start: opened.UnixNano()})
		decision, err := store.CheckLimits(t.Context(), []schemas.Limit{{ID: "l"}}, nil)
		require.Error(t, err)
		require.Equal(t, want, decision)
		require.Empty(t, store.ResetExpiredCounters(), "the first period is not over")
		require.Equal(t, used, counterOf(t, store, "w", schemas.LimitRef{}).TotalUsage)
	}
}
