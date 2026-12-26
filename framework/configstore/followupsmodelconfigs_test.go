package configstore

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// followupsMaxVarsRecorder registers query callbacks on db that record the
// largest number of bind parameters any SELECT carried, so a test can pin that
// a read never binds one parameter per id or per result row.
func followupsMaxVarsRecorder(t *testing.T, db *gorm.DB) func() int {
	t.Helper()
	var mu sync.Mutex
	maxVars := 0
	name := fmt.Sprintf("followups:maxvars:%s", t.Name())
	require.NoError(t, db.Callback().Query().After("gorm:query").Register(name, func(tx *gorm.DB) {
		mu.Lock()
		defer mu.Unlock()
		if n := len(tx.Statement.Vars); n > maxVars {
			maxVars = n
		}
	}))
	t.Cleanup(func() { _ = db.Callback().Query().Remove(name) })
	return func() int {
		mu.Lock()
		defer mu.Unlock()
		return maxVars
	}
}

// TestTheLimitsOfManyKeysBindFewParams checks that the limits of more keys than the bind-parameter limit, which outnumber
// it too, are read as model configs with their caps, that no statement binds a parameter per key or per limit, and that a
// repeated ID is read once, also when a chunk of the IDs ends between the two.
func TestTheLimitsOfManyKeysBindFewParams(t *testing.T) {
	const keys, perKey = 1000, 40
	for _, ns := range inListLimitStores(t) {
		t.Run(ns.name, func(t *testing.T) {
			inListSeedSeries(t, ns.db, keys*perKey, fmt.Sprintf(`INSERT INTO governance_limits
				(id, scope, scope_id, provider, model, calendar_aligned, exclude_cached_read_tokens, created_at, updated_at)
				SELECT 'mc-' || i, 'virtual_key', 'vk-s-' || ((i - 1) / %d), 'openai', 'model-' || i, (i %% 2 = 0), (1 = 0), CURRENT_TIMESTAMP, CURRENT_TIMESTAMP FROM n`, perKey))
			inListSeedSeries(t, ns.db, keys*perKey, `INSERT INTO governance_limit_windows
				(id, limit_id, reset_period, max_cost, max_tokens, created_at)
				SELECT 'w-' || i, 'mc-' || i, '1M', 1, 10, CURRENT_TIMESTAMP FROM n`)
			ids := inListSyntheticIDs("missing", inListOverLimit)
			for i := range keys {
				ids = append(ids, fmt.Sprintf("vk-s-%d", i))
			}
			ids = append(ids, "vk-s-0")
			maxVars := followupsMaxVarsRecorder(t, ns.db)

			got, err := ns.store.GetModelConfigsByScopeAndScopeIDs(context.Background(), tables.ModelConfigScopeVirtualKey, ids)
			require.NoError(t, err)
			require.Less(t, maxVars(), 10, "a statement bound one parameter per key or per limit")
			require.Len(t, got, keys*perKey)
			for _, mc := range got {
				n := strings.TrimPrefix(mc.ID, "mc-")
				require.Len(t, mc.Budgets, 1, mc.ID)
				require.Equal(t, "w-"+n, mc.Budgets[0].ID)
				require.Equal(t, mc.CalendarAligned, mc.Budgets[0].IsCalendarAligned, mc.ID)
				require.NotNil(t, mc.RateLimit, mc.ID)
				require.Equal(t, mc.ID, mc.RateLimit.ID)
			}
		})
	}
}
