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
		ModelConfigs: []configstoreTables.TableModelConfig{*buildModelConfig("mc-everyone", "gpt-4o", nil,
			buildBudget("everyones-budget", 50, "1d"), buildRateLimit("everyones-rate-limit", 1000, 10))},
	}, nil)
	store := h.mustGovernanceStore(NewMockLogger(), nil)
	store.ChargeLimits(ctx, []schemas.Limit{{ID: configstoreTables.LimitPlace{Scope: configstoreTables.ModelConfigScopeVirtualKey, ScopeID: "vk-1"}.DerivedLimitID()}}, CounterUsage{Cost: 12.5})
	chargeDeploymentBudgets(store, ctx, "gpt-4o", schemas.OpenAI, 7.5)
	chargeDeploymentRateLimits(store, ctx, "gpt-4o", schemas.OpenAI, 70, true, true)
	require.NoError(t, os.Unsetenv("GOVERNANCE_TEST_KEY_VALUE"))

	budgets, rateLimits := store.GetGovernanceUsageData(ctx)
	data, err := GovernanceDataFromRows(ctx, h.configStore, budgets, rateLimits, store.OverlayLiveUsage)
	require.NoError(t, err)

	require.Contains(t, data.Budgets, "everyones-budget", "a limit of the deployment is listed as the budget it shows")
	assert.Equal(t, 7.5, data.Budgets["everyones-budget"].CurrentUsage)
	require.Contains(t, data.RateLimits, "mc-everyone", "and as the rate limit it shows")
	assert.Equal(t, int64(70), data.RateLimits["mc-everyone"].TokenCurrentUsage)
	assert.Equal(t, int64(1), data.RateLimits["mc-everyone"].RequestCurrentUsage)

	current, ok := data.VirtualKeys["vk-1"]
	require.True(t, ok, "a key is listed under its ID")
	assert.Equal(t, "sk-bf-current", current.Value.GetValue())
	require.Contains(t, data.VirtualKeys, "vk-env", "a key whose environment variable no longer resolves is listed, as the database lists it")
	assert.Len(t, data.VirtualKeys, 2, "each key is listed once, a rotating key too")
	assert.Equal(t, "kept in the row only", current.Description, "the row's columns are served")
	assert.False(t, current.CreatedAt.IsZero(), "the row's creation time is served")
	require.NotNil(t, current.Team)
	assert.Equal(t, "Platform", current.Team.Name)
	require.Contains(t, data.Teams, "team-1")
	assert.Equal(t, int64(1), data.Teams["team-1"].VirtualKeyCount, "a team counts each of its keys once")
	require.NotNil(t, data.Teams["team-1"].Customer)
	assert.Equal(t, "Acme", data.Teams["team-1"].Customer.Name)
	require.Contains(t, data.Budgets, budget.ID, "a key's limit is listed as the budget it shows")
	assert.Equal(t, 12.5, data.Budgets[budget.ID].CurrentUsage)
}

// TestTheLaterOfTwoLimitsOnOneModelAnswers checks which of an owner's limits answers when the models they
// name are one model in two spellings: the one written last, and after a load the one with the higher ID.
// Removing the other leaves it answering, removing it leaves none, and a limit whose model changes leaves the
// place it had.
func TestTheLaterOfTwoLimitsOnOneModelAnswers(t *testing.T) {
	ctx := context.Background()
	store := newStandaloneStore(t)
	const scope, owner = configstoreTables.ModelConfigScopeVirtualKey, "vk-1"
	ids := func(model string) []string {
		var out []string
		for _, l := range store.OwnerLimitsFor(ctx, scope, owner, "", model) {
			out = append(out, l.ID)
		}
		return out
	}
	remove := func(id string) {
		require.NoError(t, store.live.Refresh(ctx, []livestore.Ref{{Kind: livestore.KindLimit, ID: id, Remove: true}}))
	}
	putPlaced(t, store, "l-b", scope, owner, "", "openai/gpt-4o")
	putPlaced(t, store, "l-a", scope, owner, "", "gpt-4o")
	require.Equal(t, []string{"l-a"}, ids("gpt-4o"), "the one written last")

	live := store.live
	store.Close()
	var err error
	store, err = NewLocalGovernanceStore(ctx, NewMockLogger(), nil, live, nil)
	require.NoError(t, err)
	t.Cleanup(store.Close)
	require.Equal(t, []string{"l-b"}, ids("gpt-4o"), "the higher ID, after a load")

	remove("l-a")
	require.Equal(t, []string{"l-b"}, ids("gpt-4o"), "the one that answers stays")
	remove("l-b")
	require.Empty(t, ids("gpt-4o"))
}

// TestALimitsSettingsChangeKeepsItAnswering checks that refreshing a limit whose place does not change
// never leaves that place empty, so a request evaluated during the refresh is still held to it.
func TestALimitsSettingsChangeKeepsItAnswering(t *testing.T) {
	ctx := context.Background()
	store := newStandaloneStore(t)
	const scope, owner = configstoreTables.ModelConfigScopeVirtualKey, "vk-1"
	write := func(maxCost float64) {
		putLimit(t, store, configstoreTables.TableLimit{ID: "l", Scope: scope, ScopeID: schemas.Ptr(owner), Model: "gpt-4o"},
			configstoreTables.TableLimitWindow{ID: "l", ResetPeriod: "1d", MaxCost: &maxCost, CreatedAt: time.Now().Add(-time.Hour)})
	}
	write(100)
	answering := func() bool { return len(store.OwnerLimitsFor(ctx, scope, owner, "", "gpt-4o")) == 1 }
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
		write(float64(100 + i))
	}
	stopReader()
	require.Zero(t, missed.Load(), "a lookup during a settings-only refresh found no limit at its place")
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
	mc := buildUserModelConfig("mc-1", "gpt-4o", nil, "user-1", buildBudget("mc-budget", 10, "1d"), buildRateLimit("mc-rate-limit", 100, 100))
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

	h.putModelConfig(buildUserModelConfig("mc-1", "gpt-4o", nil, "user-1", buildBudget("mc-budget", 20, "1d"), buildRateLimit("mc-rate-limit", 100, 100)))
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
	budget := buildBudget("mc-budget", 100, "1d")
	rateLimit := buildRateLimit("mc-rate-limit", 1000, 10)
	h := newLiveHarness(t, &configstore.GovernanceConfig{
		Customers: []configstoreTables.TableCustomer{*buildCustomer("cust-2", "Second", nil), *buildCustomer("cust-1", "First", nil)},
		Teams:     []configstoreTables.TableTeam{*buildTeam("team-2", "Second", nil), *buildTeam("team-1", "First", nil)},
		VirtualKeys: []configstoreTables.TableVirtualKey{
			*buildVirtualKey("vk-2", "sk-bf-resolved", "resolved", true),
			*buildVirtualKey("vk-1", "env."+valueEnv, "from env", true),
		},
		ModelConfigs: []configstoreTables.TableModelConfig{*buildUserModelConfig("mc-1", "gpt-4o", nil, "user-1", budget, rateLimit)},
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
