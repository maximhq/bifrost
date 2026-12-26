package governance

import (
	"context"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/jobaccounting"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/framework/livestore/registry"
	"github.com/stretchr/testify/require"
)

// putPlaced stores a limit of owner (scope, scopeID) at a provider and model, with one window named as
// the limit is, and puts it in the store.
func putPlaced(tb testing.TB, store *LocalGovernanceStore, id, scope, scopeID, provider, model string) {
	tb.Helper()
	limit := configstoreTables.TableLimit{ID: id, Scope: scope, ScopeID: &scopeID, Model: model}
	if provider != "" {
		limit.Provider = &provider
	}
	putLimit(tb, store, limit, configstoreTables.TableLimitWindow{ID: id, ResetPeriod: "1M", MaxCost: schemas.Ptr(10.0), CreatedAt: time.Now().Add(-time.Hour)})
}

// TestEverySpellingOfAModelReachesItsLimits puts a limit of one owner at each kind of place and checks which
// ones a request reaches, most specific first, however it spells the model: a provider prefix is dropped when
// it names the limit's provider, and always for a limit on every provider.
func TestEverySpellingOfAModelReachesItsLimits(t *testing.T) {
	ctx := context.Background()
	const scope, owner = userScope, "user-places"
	store := newStandaloneStore(t)
	for _, p := range []struct{ id, provider, model string }{
		{"exact", "openai", "GPT-4o"}, {"prefixed", "openai", "openai/gpt-5"}, {"any-provider", "", "gpt-4o"},
		{"provider", "openai", "*"}, {"everything", "", "*"}, {"other-provider", "azure", "gpt-4o"},
	} {
		putPlaced(t, store, p.id, scope, owner, p.provider, p.model)
	}
	putPlaced(t, store, "someone-elses", scope, "user-other", "openai", "gpt-4o")

	for _, tc := range []struct {
		provider schemas.ModelProvider
		models   []string
		want     []string
	}{
		{"openai", []string{"gpt-4o", " GPT-4O ", "openai/gpt-4o"}, []string{"exact", "any-provider", "provider", "everything"}},
		{"openai", []string{"gpt-5", "OpenAI/GPT-5"}, []string{"prefixed", "provider", "everything"}},
		{"openai", []string{"claude-sonnet", ""}, []string{"provider", "everything"}},
		{"azure", []string{"gpt-4o", " GPT-4O "}, []string{"other-provider", "any-provider", "everything"}},
		{"azure", []string{"openai/gpt-4o"}, []string{"any-provider", "everything"}},
		{"azure", []string{"gpt-5", "OpenAI/GPT-5", "claude-sonnet", ""}, []string{"everything"}},
		{"groq", []string{"gpt-4o", " GPT-4O ", "openai/gpt-4o"}, []string{"any-provider", "everything"}},
		{"groq", []string{"gpt-5", "OpenAI/GPT-5", "claude-sonnet", ""}, []string{"everything"}},
		{"", []string{"gpt-4o", " GPT-4O ", "openai/gpt-4o"}, []string{"any-provider", "everything"}},
		{"", []string{"gpt-5", "OpenAI/GPT-5", "claude-sonnet", ""}, []string{"everything"}},
	} {
		for _, model := range tc.models {
			var got []string
			for _, l := range store.OwnerLimitsFor(ctx, scope, owner, tc.provider, model) {
				got = append(got, l.ID)
			}
			require.Equal(t, tc.want, got, "provider %q, model %q", tc.provider, model)
		}
	}
}

// TestALimitOnAnAliasesModelCoversTheAlias checks a request naming a key alias is held to the limit on the
// model the alias stands for, when it is checked and when a batch settles.
func TestALimitOnAnAliasesModelCoversTheAlias(t *testing.T) {
	ctx := context.Background()
	store, h := modelKeyStore(t)
	h.setProviders(map[schemas.ModelProvider]configstore.ProviderConfig{schemas.Bedrock: {}}, map[schemas.ModelProvider][]schemas.Key{
		schemas.Bedrock: {{Models: schemas.WhiteList{"*"}, Aliases: schemas.KeyAliases{"sonnet": {ModelID: "claude-sonnet-4-5"}}}},
	})
	putPlaced(t, store, "l", configstoreTables.ModelConfigScopeVirtualKey, "vk-1", "bedrock", "claude-sonnet-4-5")
	limits := store.OwnerLimitsFor(ctx, configstoreTables.ModelConfigScopeVirtualKey, "vk-1", schemas.Bedrock, "sonnet")
	require.Len(t, limits, 1)
	require.Equal(t, schemas.LimitRefs{{ID: "l"}}, store.CollectModelScopedLimits(ctx, "vk-1", "", schemas.Bedrock, "sonnet"))
}

// TestALimitFollowsItsPlace checks a limit is found where its record says it applies, not where it was,
// and nowhere once it is removed.
func TestALimitFollowsItsPlace(t *testing.T) {
	ctx, store := context.Background(), newStandaloneStore(t)
	find := func(model string) int {
		return len(store.OwnerLimitsFor(ctx, "access_profile", "7", "openai", model))
	}
	putPlaced(t, store, "l", "access_profile", "7", "openai", "gpt-4o")
	require.Equal(t, 1, find("gpt-4o"))
	putPlaced(t, store, "l", "access_profile", "7", "openai", "gpt-5")
	require.Equal(t, 0, find("gpt-4o"))
	require.Equal(t, 1, find("gpt-5"))
	require.NoError(t, store.live.Refresh(ctx, []livestore.Ref{{Kind: livestore.KindLimit, ID: "l", Remove: true}}))
	require.Equal(t, 0, find("gpt-5"))
	require.Zero(t, store.limitIndex.Len()+store.limitKeyOf.Len())
}

// TestALimitHeldBeforeTheStoreStartsIsFound checks a store built over a live store that already holds a
// limit finds it, as a node does at boot.
func TestALimitHeldBeforeTheStoreStartsIsFound(t *testing.T) {
	store, h := modelKeyStore(t)
	putPlaced(t, store, "l", "access_profile", "7", "openai", "gpt-4o")
	store.Close()
	started := h.mustGovernanceStore(NewMockLogger(), newOfflinePricingCatalog(t))
	require.Len(t, started.OwnerLimitsFor(t.Context(), "access_profile", "7", "openai", "gpt-4o"), 1)
}

// TestAConsumersOverrideRaisesThatConsumersCapOnly checks a consumer's raised cap is its own: another
// consumer, the owner and another window keep the window's cap, and it ends after its number of periods.
func TestAConsumersOverrideRaisesThatConsumersCapOnly(t *testing.T) {
	ctx, store := context.Background(), newStandaloneStore(t)
	now := time.Now().UTC()
	ana, ben := assignmentRef("ana"), assignmentRef("ben")
	putLimit(t, store, configstoreTables.TableLimit{ID: "l"},
		configstoreTables.TableLimitWindow{ID: "day", ResetPeriod: "1d", MaxCost: schemas.Ptr(10.0), CreatedAt: now.Add(-time.Hour)},
		configstoreTables.TableLimitWindow{ID: "month", ResetPeriod: "1M", MaxCost: schemas.Ptr(100.0), CreatedAt: now.Add(-time.Hour)})
	store.SetConsumerTerms(consumersSince(now.Add(-time.Hour)))
	owner := schemas.LimitRef{ID: "l"}
	store.ChargeLimits(ctx, limitsFor(ana, ben, owner), CounterUsage{Cost: 12})
	check := func(ref schemas.LimitRef) Decision {
		decision, _ := store.CheckLimits(ctx, limitsFor(ref), nil)
		return decision
	}
	db := harnessDB(t, store)
	raise := func(windowID string, granted time.Time) {
		require.NoError(t, db.Omit("Window").Save(&configstoreTables.TableLimitOverride{WindowID: windowID, ConsumerType: ana.ConsumerType, ConsumerID: ana.ConsumerID,
			Amount: 5, Mode: configstoreTables.BudgetOverrideModeCycles, CyclesTotal: 1, AnchorReset: &granted}).Error)
		require.NoError(t, store.live.Refresh(ctx, []livestore.Ref{{Kind: livestore.KindLimitOverride, ID: registry.LimitOverrideKey(windowID, ana.ConsumerType, ana.ConsumerID)}}))
	}
	raise("month", now.Add(-time.Hour))
	require.Equal(t, DecisionBudgetExceeded, check(ana), "only another window is raised")
	raise("day", now.Add(-time.Hour))
	require.Equal(t, DecisionAllow, check(ana))
	require.Equal(t, DecisionBudgetExceeded, check(ben))
	require.Equal(t, DecisionBudgetExceeded, check(owner))
	var status BudgetAndRateLimitStatus
	store.AddLimitStatus(&status, limitsFor(ana), nil)
	require.InDelta(t, 80, status.BudgetPercentUsed, 0.01)
	raise("day", now.Add(-25*time.Hour))
	require.Equal(t, DecisionBudgetExceeded, check(ana), "granted for one period, a period ago")
}

// TestABatchChargesTheLimitsOnItsModelsOnce checks settlement charges each limit naming a model with that
// model's own share, on the consumer's counter, once however often it runs, and leaves out a limit the
// create was charged to and one on every model, which only the owner that paid was charged to.
func TestABatchChargesTheLimitsOnItsModelsOnce(t *testing.T) {
	const user = "user-batch-windows"
	consumer := schemas.LimitRef{ID: "charged", ConsumerType: "assignment", ConsumerID: "batch"}
	RegisterExtraScopedIDsResolver(func(_ context.Context, _, userID string) []ScopedID {
		if userID != user {
			return nil
		}
		return []ScopedID{{Scope: "access_profile", ScopeID: "7", ConsumerType: consumer.ConsumerType, ConsumerID: consumer.ConsumerID}}
	})
	plugin, windows := newWindowPlugin(t)
	store := windows.LocalGovernanceStore
	store.SetConsumerTerms(consumersSince(time.Now().Add(-time.Hour)))
	putPlaced(t, store, "mini", "access_profile", "7", "openai", "gpt-4o-mini")
	putPlaced(t, store, "five", "access_profile", "7", "", "gpt-5")
	putPlaced(t, store, "all", "access_profile", "7", "", "*")
	putPlaced(t, store, "charged", "access_profile", "7", "", "gpt-4.1")
	report := jobaccounting.UsageReport{
		RequestID: "batch-1", UserID: user, Provider: "openai", Cost: 6, TokensUsed: 60,
		LimitRefs: schemas.LimitRefs{consumer},
		ModelUsage: []jobaccounting.ModelUsage{
			{Model: "gpt-4o-mini", Cost: 1, TokensUsed: 10}, {Model: "gpt-5", Cost: 2, TokensUsed: 20}, {Model: "gpt-4.1", Cost: 3, TokensUsed: 30},
		},
	}
	// A usage sync holds a counter only the model names out of the settlement, and waits for one it charges.
	plugin.Tickets().Enable()
	t.Cleanup(plugin.Tickets().Disable)
	ctx, end := plugin.BeginUsage(context.Background(), report.LimitRefs)
	require.Error(t, drainOf(t, plugin, report.LimitRefs[0]))
	require.NoError(t, plugin.Tickets().Freeze([]schemas.LimitRef{{ID: "mini", ConsumerType: consumer.ConsumerType, ConsumerID: consumer.ConsumerID}}, time.Minute, 0))
	settled := make(chan error, 1)
	go func() { settled <- plugin.ReportUsage(ctx, report) }()
	time.Sleep(50 * time.Millisecond)
	require.Empty(t, settled, "the settlement waits for the frozen counter")
	plugin.Tickets().Thaw()
	require.NoError(t, <-settled)
	end()
	require.NoError(t, plugin.ReportUsage(context.Background(), report))
	require.Equal(t, CounterUsage{Cost: 1, Tokens: 10, Requests: 1}, counterOf(t, store, "mini", consumer).TotalUsage)
	require.Equal(t, CounterUsage{Cost: 2, Tokens: 20, Requests: 1}, counterOf(t, store, "five", consumer).TotalUsage)
	require.Equal(t, CounterUsage{Cost: 6, Tokens: 60, Requests: 1}, counterOf(t, store, "charged", consumer).TotalUsage, "once, with the whole job")
	_, held := store.limitCounters.Get(counterKey("all", consumer))
	require.False(t, held, "a limit on every model is charged only when the create named it")
}
