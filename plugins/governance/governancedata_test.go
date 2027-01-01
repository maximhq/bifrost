package governance

import (
	"context"
	"encoding/json"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/entitygraph"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/framework/livestore/registry"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestGovernanceDataFromRowsServesFullRowsWithLiveUsage checks the snapshot admin reads serve: rows
// carry every column the config store holds (a key's description and creation time, its owner's
// name), every key is listed once under its ID, during a rotation's grace period and when its
// value names an environment variable that no longer resolves too, records count each of their
// keys once, and budgets carry the usage charged since the rows were read.
func TestGovernanceDataFromRowsServesFullRowsWithLiveUsage(t *testing.T) {
	ctx := context.Background()
	customer := buildCustomer("cust-1", "Acme", nil)
	team := buildTeam("team-1", "Platform", nil)
	budget := buildBudget("vk-budget", 100, "1d")
	vk := buildVirtualKeyWithBudget("vk-1", "sk-bf-current", "rotating key", budget)
	vk.Description = "kept in the row only"
	ownedBy(vk, team)
	grace := time.Now().Add(time.Hour)
	vk.PreviousValue = *schemas.NewSecretVar("sk-bf-previous")
	vk.PreviousValueExpiresAt = &grace
	t.Setenv("GOVERNANCE_TEST_KEY_VALUE", "sk-bf-from-env")
	fromEnv := buildVirtualKey("vk-env", "env.GOVERNANCE_TEST_KEY_VALUE", "key read from the environment", true)

	h := newLiveHarness(t, &configstore.GovernanceConfig{
		Records:     []configstoreTables.TableEntity{*customer, *team},
		RecordLinks: []configstoreTables.TableEntityLink{teamInCustomer(team.ID, customer.ID)},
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
	require.NotNil(t, current.Owner)
	assert.Equal(t, "Platform", current.Owner.Name)
	require.Contains(t, data.Entities[schemas.EntityTypeTeam], "team-1")
	assert.Equal(t, int64(1), data.Entities[schemas.EntityTypeTeam]["team-1"].VirtualKeyCount, "a record counts each of its keys once")
	require.Contains(t, data.Entities[schemas.EntityTypeCustomer], "cust-1")
	assert.Equal(t, "Acme", data.Entities[schemas.EntityTypeCustomer]["cust-1"].Name)
	assert.Equal(t, 12.5, data.Budgets[budget.ID].CurrentUsage)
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
// collections' own records of every key, entity record and model config, each list in ID order and
// a key whose value could not be resolved included, and every budget and rate limit with the usage
// charged since it was loaded.
func TestGetGovernanceDataHoldsTheRecords(t *testing.T) {
	const valueEnv = "BIFROST_GOVERNANCE_SNAPSHOT_TEST_KEY_VALUE"
	t.Setenv(valueEnv, "sk-bf-from-env")
	ctx := context.Background()
	budget := buildBudget("vk-budget", 100, "1d")
	rateLimit := buildRateLimit("mc-rate-limit", 1000, 10)
	h := newLiveHarness(t, &configstore.GovernanceConfig{
		Records: []configstoreTables.TableEntity{
			*buildCustomer("cust-2", "Second", nil), *buildCustomer("cust-1", "First", nil),
			*buildTeam("team-2", "Second", nil), *buildTeam("team-1", "First", nil),
		},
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
	records := []entitygraph.Ref{
		{Type: schemas.EntityTypeCustomer, ID: "cust-1"}, {Type: schemas.EntityTypeCustomer, ID: "cust-2"},
		{Type: schemas.EntityTypeTeam, ID: "team-1"}, {Type: schemas.EntityTypeTeam, ID: "team-2"},
	}
	require.Len(t, snapshot.Entities, len(records))
	for i, ref := range records {
		record, ok := collections.Entities.Get(registry.EntityKey(ref.Type, ref.ID))
		require.True(t, ok, ref.ID)
		assert.Same(t, record, snapshot.Entities[i], "record %s %s, ordered by type then ID", ref.Type, ref.ID)
	}
	require.Len(t, snapshot.ModelConfigs, 1)
	modelConfig, ok := collections.ModelConfigs.Get("mc-1")
	require.True(t, ok)
	assert.Same(t, modelConfig, snapshot.ModelConfigs[0])

	require.Contains(t, snapshot.Budgets, budget.ID)
	assert.Equal(t, 12.5, snapshot.Budgets[budget.ID].CurrentUsage, "budgets carry live usage")
	assert.Contains(t, snapshot.RateLimits, rateLimit.ID)
}

// TestGovernanceDataServesTheDeprecatedTeamsAndCustomersMaps checks that the JSON keeps the teams and
// customers maps beside the entity maps, follows Entities when a caller's view is cut down, and
// always writes both maps as objects.
func TestGovernanceDataServesTheDeprecatedTeamsAndCustomersMaps(t *testing.T) {
	// decode marshals the snapshot the way a handler does and reads the two deprecated maps back.
	decode := func(t *testing.T, data GovernanceData) (teams, customers map[string]map[string]any, all map[string]json.RawMessage) {
		t.Helper()
		// A handler sends the pointer, so the method has to apply to both forms.
		raw, err := json.Marshal(&data)
		require.NoError(t, err)
		require.NoError(t, json.Unmarshal(raw, &all))
		require.NoError(t, json.Unmarshal(all["teams"], &teams))
		require.NoError(t, json.Unmarshal(all["customers"], &customers))
		return teams, customers, all
	}
	data := GovernanceData{Entities: map[string]map[string]*configstoreTables.TableEntity{
		schemas.EntityTypeTeam:     {"team-1": buildTeam("team-1", "Platform", nil), "team-2": buildTeam("team-2", "Data", nil)},
		schemas.EntityTypeCustomer: {"cust-1": buildCustomer("cust-1", "Acme", nil)},
		"squad":                    {"squad-1": {ID: "squad-1", EntityType: "squad", Name: "Squad"}},
	}}

	teams, customers, all := decode(t, data)
	require.Len(t, teams, 2, "only teams are teams")
	assert.Equal(t, "Platform", teams["team-1"]["name"])
	require.Len(t, customers, 1, "only customers are customers")
	assert.Equal(t, "Acme", customers["cust-1"]["name"])
	for _, field := range []string{"virtual_keys", "entities", "budgets", "rate_limits", "model_configs"} {
		assert.Contains(t, all, field, "the snapshot's own fields stay")
	}

	delete(data.Entities[schemas.EntityTypeTeam], "team-2")
	teams, _, _ = decode(t, data)
	assert.NotContains(t, teams, "team-2", "a record cut from the caller's view leaves the old map too")

	_, _, all = decode(t, GovernanceData{})
	assert.JSONEq(t, `{}`, string(all["teams"]))
	assert.JSONEq(t, `{}`, string(all["customers"]))
}
