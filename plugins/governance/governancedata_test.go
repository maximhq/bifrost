package governance

import (
	"context"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestGovernanceDataFromRowsServesFullRowsWithLiveUsage checks the snapshot admin reads serve: rows
// carry every column the config store holds (a key's description and creation time, a team's
// customer), every key is listed once under its ID, during a rotation's grace period and when its
// value names an environment variable that no longer resolves too, teams count each of their keys
// once, and budgets carry the usage charged since the rows were read.
func TestGovernanceDataFromRowsServesFullRowsWithLiveUsage(t *testing.T) {
	ctx := context.Background()
	customer := buildCustomer("cust-1", "Acme", nil)
	team := buildTeam("team-1", "Platform", nil)
	team.CustomerID = &customer.ID
	budget := buildBudget("vk-budget", 100, "1d")
	vk := buildVirtualKeyWithBudget("vk-1", "sk-bf-current", "rotating key", budget)
	vk.Description = "kept in the row only"
	vk.TeamID = &team.ID
	grace := time.Now().Add(time.Hour)
	vk.PreviousValue = *schemas.NewSecretVar("sk-bf-previous")
	vk.PreviousValueExpiresAt = &grace
	t.Setenv("GOVERNANCE_TEST_KEY_VALUE", "sk-bf-from-env")
	fromEnv := buildVirtualKey("vk-env", "env.GOVERNANCE_TEST_KEY_VALUE", "key read from the environment", true)

	h := newLiveHarness(t, &configstore.GovernanceConfig{
		Customers:   []configstoreTables.TableCustomer{*customer},
		Teams:       []configstoreTables.TableTeam{*team},
		VirtualKeys: []configstoreTables.TableVirtualKey{*vk, *fromEnv},
		Budgets:     []configstoreTables.TableBudget{*budget},
	}, nil)
	store := h.mustGovernanceStore(NewMockLogger(), nil)
	require.NoError(t, store.BumpBudgetUsage(ctx, budget.ID, 12.5))
	require.NoError(t, os.Unsetenv("GOVERNANCE_TEST_KEY_VALUE"))

	budgets, rateLimits := store.GetGovernanceUsageData(ctx)
	data, err := GovernanceDataFromRows(ctx, h.configStore, budgets, rateLimits)
	require.NoError(t, err)

	current, ok := data.VirtualKeys["vk-1"]
	require.True(t, ok, "a key is listed under its ID")
	assert.Equal(t, "sk-bf-current", current.Value.GetValue())
	require.Contains(t, data.VirtualKeys, "vk-env", "a key whose environment variable no longer resolves is listed, as the database lists it")
	assert.Len(t, data.VirtualKeys, 2, "each key is listed once, a rotating key too")
	assert.Equal(t, "kept in the row only", current.Description, "the row's columns are served")
	assert.False(t, current.CreatedAt.IsZero(), "the row's creation time is served")
	require.Len(t, current.Budgets, 1)
	assert.Equal(t, 12.5, current.Budgets[0].CurrentUsage, "budgets carry live usage")
	require.NotNil(t, current.Team)
	assert.Equal(t, "Platform", current.Team.Name)
	require.Contains(t, data.Teams, "team-1")
	assert.Equal(t, int64(1), data.Teams["team-1"].VirtualKeyCount, "a team counts each of its keys once")
	require.NotNil(t, data.Teams["team-1"].Customer)
	assert.Equal(t, "Acme", data.Teams["team-1"].Customer.Name)
	assert.Equal(t, 12.5, data.Budgets[budget.ID].CurrentUsage)
}

// TestGovernanceDataFromRowsServesLiveRequestLimitUsage checks that a team's, a customer's and a model
// config's request limits in the admin snapshot carry the usage counted in memory, not the count the
// config store last flushed.
func TestGovernanceDataFromRowsServesLiveRequestLimitUsage(t *testing.T) {
	ctx := context.Background()
	customer := buildCustomer("cust-1", "Acme", nil)
	team := buildTeam("team-1", "Platform", nil)
	mc := buildModelConfig("mc-global", configstoreTables.ModelConfigAllModels, nil, nil, nil)
	teamRule := buildRequestLimit("team-rule", 5, 0, "1h", configstoreTables.LimitScopeShared)
	teamRule.TeamID = &team.ID
	customerRule := buildRequestLimit("customer-rule", 7, 0, "1d", configstoreTables.LimitScopeMCP)
	customerRule.CustomerID = &customer.ID
	mcRule := buildRequestLimit("mc-rule", 9, 0, "1h", configstoreTables.LimitScopeModel)
	mcRule.ModelConfigID = &mc.ID
	h := newLiveHarness(t, &configstore.GovernanceConfig{
		Customers:    []configstoreTables.TableCustomer{*customer},
		Teams:        []configstoreTables.TableTeam{*team},
		ModelConfigs: []configstoreTables.TableModelConfig{*mc},
		RateLimits:   []configstoreTables.TableRateLimit{teamRule, customerRule, mcRule},
	}, nil)
	store := h.mustGovernanceStore(NewMockLogger(), nil)
	for _, id := range []string{"team-rule", "customer-rule", "mc-rule"} {
		require.NoError(t, store.BumpRateLimitUsage(ctx, id, 0, false, true))
	}

	budgets, rateLimits := store.GetGovernanceUsageData(ctx)
	data, err := GovernanceDataFromRows(ctx, h.configStore, budgets, rateLimits)
	require.NoError(t, err)
	counted := func(limits []configstoreTables.TableRateLimit) map[string]int64 {
		out := map[string]int64{}
		for _, rl := range limits {
			out[rl.ID] = rl.RequestCurrentUsage
		}
		return out
	}
	require.Contains(t, data.Teams, team.ID)
	assert.Equal(t, map[string]int64{"team-rule": 1}, counted(data.Teams[team.ID].RequestLimits))
	require.Contains(t, data.Customers, customer.ID)
	assert.Equal(t, map[string]int64{"customer-rule": 1}, counted(data.Customers[customer.ID].RequestLimits))
	var modelConfig *configstoreTables.TableModelConfig
	for _, m := range data.ModelConfigs {
		if m.ID == mc.ID {
			modelConfig = m
		}
	}
	require.NotNil(t, modelConfig)
	assert.Equal(t, map[string]int64{"mc-rule": 1}, counted(modelConfig.RequestLimits))
}

// TestModelConfigIndexShadowsAsBefore checks how model configs whose names fold to one key are
// indexed: the one with the higher ID answers after a load, as configs always loaded in ID order;
// deleting it leaves the key empty rather than reviving the one it shadowed; and a config whose name
// changes leaves its old key.
func TestModelConfigIndexShadowsAsBefore(t *testing.T) {
	ctx := context.Background()
	lower := buildModelConfig("mc-a", "gpt-4o", nil, nil, nil)
	higher := buildModelConfig("mc-b", "openai/gpt-4o", nil, nil, nil)
	h := newLiveHarness(t, &configstore.GovernanceConfig{
		ModelConfigs: []configstoreTables.TableModelConfig{*lower, *higher},
	}, nil)
	store := h.mustGovernanceStore(NewMockLogger(), nil)

	ids := func(model string) []string {
		var out []string
		for _, mc := range store.collectModelConfigsFor(ctx, configstoreTables.ModelConfigScopeGlobal, "", model, nil, nil) {
			out = append(out, mc.ID)
		}
		return out
	}
	require.Equal(t, []string{"mc-b"}, ids("gpt-4o"), "the higher ID answers for the shared key")

	h.deleteModelConfig("mc-b")
	require.Empty(t, ids("gpt-4o"), "deleting the answering config empties the key; the shadowed one does not answer")

	h.putModelConfig(buildModelConfig("mc-a", "gpt-4.1", nil, nil, nil))
	require.Equal(t, []string{"mc-a"}, ids("gpt-4.1"))
	require.Empty(t, ids("gpt-4o"))

	// Renamed again from a key it answers for, so the old key was occupied.
	h.putModelConfig(buildModelConfig("mc-a", "gpt-4.5", nil, nil, nil))
	require.Equal(t, []string{"mc-a"}, ids("gpt-4.5"))
	require.Empty(t, ids("gpt-4.1"), "a renamed config leaves its old key")
}

// TestModelConfigSettingsChangeKeepsItsKeyAnswering checks that refreshing a model config whose key
// does not change never leaves that key empty, so a request evaluated during the refresh still meets
// the config's limits.
func TestModelConfigSettingsChangeKeepsItsKeyAnswering(t *testing.T) {
	ctx := context.Background()
	config := func(calendarAligned bool) *configstoreTables.TableModelConfig {
		mc := buildModelConfig("mc-1", "gpt-4o", nil, buildBudget("mc-1-budget", 100, "1d"), nil)
		mc.CalendarAligned = calendarAligned
		return mc
	}
	h := newLiveHarness(t, &configstore.GovernanceConfig{
		ModelConfigs: []configstoreTables.TableModelConfig{*config(false)},
	}, nil)
	store := h.mustGovernanceStore(NewMockLogger(), nil)
	answering := func() bool {
		return len(store.collectModelConfigsFor(ctx, configstoreTables.ModelConfigScopeGlobal, "", "gpt-4o", nil, nil)) == 1
	}
	require.True(t, answering(), "fixture check")

	var missed atomic.Int64
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
			}
			if !answering() {
				missed.Add(1)
			}
		}
	}()
	// A failed write ends the test early; the cleanup still stops and joins the reader.
	var stopOnce sync.Once
	stopReader := func() {
		stopOnce.Do(func() { close(stop) })
		<-done
	}
	t.Cleanup(stopReader)
	for i := range 200 {
		h.putModelConfig(config(i%2 == 0))
	}
	stopReader()
	require.Zero(t, missed.Load(), "a lookup during a settings-only refresh found no config for its key")
}

// TestDeletingShadowedModelConfigDropsItsLimits checks that deleting a model config another one
// shadows under the same key drops its budget and rate limit from memory, though no lookup reaches
// it, and leaves the answering config's limits in place and its key still answering with it.
func TestDeletingShadowedModelConfigDropsItsLimits(t *testing.T) {
	ctx := context.Background()
	shadowed := buildModelConfig("mc-a", "gpt-4o", nil, buildBudget("mc-a-budget", 10, "1d"), buildRateLimit("mc-a-rate-limit", 100, 100))
	answering := buildModelConfig("mc-b", "openai/gpt-4o", nil, buildBudget("mc-b-budget", 10, "1d"), nil)
	h := newLiveHarness(t, &configstore.GovernanceConfig{
		ModelConfigs: []configstoreTables.TableModelConfig{*shadowed, *answering},
	}, nil)
	store := h.mustGovernanceStore(NewMockLogger(), nil)
	ids := func() []string {
		var out []string
		for _, mc := range store.collectModelConfigsFor(ctx, configstoreTables.ModelConfigScopeGlobal, "", "gpt-4o", nil, nil) {
			out = append(out, mc.ID)
		}
		return out
	}
	require.NotNil(t, store.LoadBudget(ctx, "mc-a-budget"), "fixture check")
	require.NotNil(t, store.LoadRateLimit(ctx, "mc-a-rate-limit"), "fixture check")
	require.Equal(t, []string{"mc-b"}, ids(), "fixture check: the answering config holds the shared key")

	h.deleteModelConfig("mc-a")
	require.Nil(t, store.LoadBudget(ctx, "mc-a-budget"), "the shadowed config's budget goes with it")
	require.Nil(t, store.LoadRateLimit(ctx, "mc-a-rate-limit"), "and its rate limit")
	require.NotNil(t, store.LoadBudget(ctx, "mc-b-budget"), "the answering config keeps its budget")
	require.Equal(t, []string{"mc-b"}, ids(), "deleting the shadowed config leaves the shared key answering with the other")
}

// recordingLocker is a sync.Locker that records whether it is held and how often it was taken.
type recordingLocker struct {
	mu    sync.Mutex
	held  bool
	taken int
}

// Lock takes the lock and records it.
func (l *recordingLocker) Lock() {
	l.mu.Lock()
	l.held = true
	l.taken++
}

// Unlock records the release and releases the lock.
func (l *recordingLocker) Unlock() {
	l.held = false
	l.mu.Unlock()
}

// TestLimitHooksWrapLimitChanges checks that the store applies the limit changes it follows from the
// live store under the hooks' lock, and reports the limits it removed while still holding it.
func TestLimitHooksWrapLimitChanges(t *testing.T) {
	ctx := context.Background()
	mc := buildModelConfig("mc-1", "gpt-4o", nil, buildBudget("mc-budget", 10, "1d"), buildRateLimit("mc-rate-limit", 100, 100))
	h := newLiveHarness(t, &configstore.GovernanceConfig{ModelConfigs: []configstoreTables.TableModelConfig{*mc}}, nil)
	store := h.mustGovernanceStore(NewMockLogger(), nil)
	lock := &recordingLocker{}
	var removedBudgets, removedRateLimits []string
	store.SetLimitHooks(LimitHooks{
		Lock: lock,
		Removed: func(_ context.Context, budgetIDs, rateLimitIDs []string) {
			require.True(t, lock.held, "removals are reported under the lock")
			removedBudgets = append(removedBudgets, budgetIDs...)
			removedRateLimits = append(removedRateLimits, rateLimitIDs...)
		},
	})

	h.putModelConfig(buildModelConfig("mc-1", "gpt-4o", nil, buildBudget("mc-budget", 20, "1d"), buildRateLimit("mc-rate-limit", 100, 100)))
	require.Equal(t, 20.0, store.LoadBudget(ctx, "mc-budget").MaxLimit)
	require.Positive(t, lock.taken, "installs take the lock")
	require.Empty(t, removedBudgets, "an install removes nothing")

	h.deleteModelConfig("mc-1")
	require.Equal(t, []string{"mc-budget"}, removedBudgets)
	require.Equal(t, []string{"mc-rate-limit"}, removedRateLimits)
	require.False(t, lock.held)
}

// TestGetGovernanceDataHoldsTheRecords checks the snapshot a governance store hands out: the
// collections' own records of every key, team, customer and model config, each list in ID order and
// a key whose value could not be resolved included, and every budget and rate limit with the usage
// charged since it was loaded.
func TestGetGovernanceDataHoldsTheRecords(t *testing.T) {
	const valueEnv = "BIFROST_GOVERNANCE_SNAPSHOT_TEST_KEY_VALUE"
	t.Setenv(valueEnv, "sk-bf-from-env")
	ctx := context.Background()
	budget := buildBudget("vk-budget", 100, "1d")
	rateLimit := buildRateLimit("mc-rate-limit", 1000, 10)
	h := newLiveHarness(t, &configstore.GovernanceConfig{
		Customers: []configstoreTables.TableCustomer{*buildCustomer("cust-2", "Second", nil), *buildCustomer("cust-1", "First", nil)},
		Teams:     []configstoreTables.TableTeam{*buildTeam("team-2", "Second", nil), *buildTeam("team-1", "First", nil)},
		VirtualKeys: []configstoreTables.TableVirtualKey{
			*buildVirtualKeyWithBudget("vk-2", "sk-bf-resolved", "resolved", budget),
			*buildVirtualKey("vk-1", "env."+valueEnv, "from env", true),
		},
		ModelConfigs: []configstoreTables.TableModelConfig{*buildModelConfig("mc-1", "gpt-4o", nil, nil, rateLimit)},
		Budgets:      []configstoreTables.TableBudget{*budget},
		RateLimits:   []configstoreTables.TableRateLimit{*rateLimit},
	}, nil)
	require.NoError(t, os.Unsetenv(valueEnv))
	h.refresh(livestore.Ref{Kind: livestore.KindVirtualKey, ID: "vk-1"})
	store := h.mustGovernanceStore(NewMockLogger(), nil)
	require.NoError(t, store.BumpBudgetUsage(ctx, budget.ID, 12.5))

	snapshot := store.GetGovernanceData(ctx)
	require.NotNil(t, snapshot)
	collections := h.live.Collections
	require.Len(t, snapshot.VirtualKeys, 2)
	for i, id := range []string{"vk-1", "vk-2"} {
		record, ok := collections.VirtualKeys.Get(id)
		require.True(t, ok, id)
		assert.Same(t, record, snapshot.VirtualKeys[i], "the snapshot holds the collection's own record of %s, in ID order", id)
	}
	assert.Empty(t, snapshot.VirtualKeys[0].Value, "a key whose value could not be resolved is still held")
	require.Len(t, snapshot.Teams, 2)
	for i, id := range []string{"team-1", "team-2"} {
		record, ok := collections.Teams.Get(id)
		require.True(t, ok, id)
		assert.Same(t, record, snapshot.Teams[i], "team %s", id)
	}
	require.Len(t, snapshot.Customers, 2)
	for i, id := range []string{"cust-1", "cust-2"} {
		record, ok := collections.Customers.Get(id)
		require.True(t, ok, id)
		assert.Same(t, record, snapshot.Customers[i], "customer %s", id)
	}
	require.Len(t, snapshot.ModelConfigs, 1)
	modelConfig, ok := collections.ModelConfigs.Get("mc-1")
	require.True(t, ok)
	assert.Same(t, modelConfig, snapshot.ModelConfigs[0])

	require.Contains(t, snapshot.Budgets, budget.ID)
	assert.Equal(t, 12.5, snapshot.Budgets[budget.ID].CurrentUsage, "budgets carry live usage")
	assert.Contains(t, snapshot.RateLimits, rateLimit.ID)
}
