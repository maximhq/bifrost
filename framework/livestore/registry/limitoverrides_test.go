package registry_test

import (
	"context"
	"path/filepath"
	"testing"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/framework/livestore/livestoretest"
	"github.com/maximhq/bifrost/framework/livestore/registry"
	"github.com/stretchr/testify/require"
)

// TestLimitOverridesFollowTheirLimit checks the raised caps of consumers load page by page and by
// ID, leave out the owner's, and follow their limit: its refresh drops the ones its save ended and finds
// new ones, and its removal takes the rest.
func TestLimitOverridesFollowTheirLimit(t *testing.T) {
	ctx := context.Background()
	cs, err := configstore.NewConfigStore(ctx, &configstore.Config{
		Enabled: true,
		Type:    configstore.ConfigStoreTypeSQLite,
		Config:  &configstore.SQLiteConfig{Path: filepath.Join(t.TempDir(), "config.db")},
	}, bifrost.NewDefaultLogger(schemas.LogLevelError))
	require.NoError(t, err)
	t.Cleanup(func() { _ = cs.Close(ctx) })
	db := cs.DB()
	cost := 10.0
	for _, id := range []string{"a", "b"} {
		require.NoError(t, db.Create(&tables.TableLimit{ID: id, Scope: "access_profile", ScopeID: &id, Model: "*"}).Error)
		require.NoError(t, db.Create(&tables.TableLimitWindow{ID: "w-" + id, LimitID: id, ResetPeriod: "1d", MaxCost: &cost}).Error)
	}
	raise := func(windowID, consumerType, consumerID string) {
		require.NoError(t, db.Create(&tables.TableLimitOverride{WindowID: windowID, ConsumerType: consumerType, ConsumerID: consumerID,
			Amount: 5, Mode: tables.BudgetOverrideModeForever}).Error)
	}
	raise("w-a", "assignment", "1")
	raise("w-a", "assignment", "2")
	raise("w-a", "member", "1")
	raise("w-b", "assignment", "1")
	raise("w-b", "", "")

	key := func(windowID, consumerType, consumerID string) string {
		return registry.LimitOverrideKey(windowID, consumerType, consumerID)
	}
	var paged []string
	for after := ""; ; {
		recs, next, err := registry.LimitOverridesPage(ctx, db, after, 1)
		require.NoError(t, err)
		for _, r := range recs {
			paged = append(paged, registry.LimitOverrideID(r))
		}
		if after = next; next == "" {
			break
		}
	}
	require.Equal(t, []string{key("w-a", "assignment", "1"), key("w-a", "assignment", "2"), key("w-a", "member", "1"), key("w-b", "assignment", "1")}, paged)
	recs, err := registry.LimitOverridesByID(ctx, db, []string{key("w-a", "member", "1"), key("w-b", "assignment", "2"), "not a key"})
	require.NoError(t, err)
	require.Len(t, recs, 1)
	require.Equal(t, "a", recs[0].LimitID)

	live := livestoretest.New(t)
	require.NoError(t, live.LoadAll(ctx, db))
	held := func(consumer string) int {
		n := 0
		for _, windowID := range []string{"w-a", "w-b"} {
			if _, ok := live.Collections.LimitOverrides.Get(key(windowID, "assignment", consumer)); ok {
				n++
			}
		}
		return n
	}
	require.Equal(t, []int{2, 1}, []int{held("1"), held("2")})
	require.NoError(t, db.Where("window_id = 'w-a' AND consumer_id = '2'").Delete(&tables.TableLimitOverride{}).Error)
	raise("w-a", "assignment", "3")
	require.NoError(t, live.Refresh(ctx, []livestore.Ref{{Kind: livestore.KindLimit, ID: "a"}}))
	require.Equal(t, []int{2, 0, 1}, []int{held("1"), held("2"), held("3")})
	require.NoError(t, live.Refresh(ctx, []livestore.Ref{{Kind: livestore.KindLimit, ID: "a", Remove: true}}))
	require.Equal(t, []int{1, 0, 0}, []int{held("1"), held("2"), held("3")})
}
