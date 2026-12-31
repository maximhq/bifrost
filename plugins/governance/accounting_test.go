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
	"github.com/maximhq/bifrost/framework/livestore/livestoretest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// accountingFixture wires a tracker over a single virtual key that carries both
// a budget (for cost accumulation) and a rate limit (for request/token counts),
// so accounting assertions can read all three dimensions.
type accountingFixture struct {
	store   GovernanceStore
	tracker *UsageTracker
}

func TestReportUsage_IdempotentPerAggregateAndTarget(t *testing.T) {
	f := newAccountingFixture(t)
	plugin := &GovernancePlugin{store: f.store, tracker: f.tracker}
	report := jobaccounting.UsageReport{
		RequestID:    "batch-cost:openai:batch-1",
		Provider:     schemas.OpenAI,
		Model:        "gpt-4o-mini",
		Cost:         12.5,
		TokensUsed:   123,
		BudgetIDs:    []string{"budget1"},
		RateLimitIDs: []string{"rl1"},
	}

	require.NoError(t, plugin.ReportUsage(context.Background(), report))
	require.NoError(t, plugin.ReportUsage(context.Background(), report))
	assert.Equal(t, 12.5, f.cost())
	assert.Equal(t, int64(123), f.tokens())
	assert.Equal(t, int64(1), f.requests())
}

// newAccountingFixture builds a store holding one key with a budget and a rate limit, and a tracker over it.
func newAccountingFixture(t *testing.T) *accountingFixture {
	t.Helper()
	logger := NewMockLogger()

	budget := buildBudgetWithUsage("budget1", 1_000_000.0, 0.0, "1d")
	rl := buildRateLimit("rl1", 1_000_000_000, 1_000_000)
	vk := buildVirtualKeyWithBudget("vk1", "sk-bf-acct", "Acct VK", budget)
	vk.RateLimit = rl
	rlID := rl.ID
	vk.RateLimitID = &rlID

	store, err := newTestGovernanceStore(t, logger, &configstore.GovernanceConfig{
		VirtualKeys: []configstoreTables.TableVirtualKey{*vk},
		Budgets:     []configstoreTables.TableBudget{*budget},
		RateLimits:  []configstoreTables.TableRateLimit{*rl},
	}, nil, nil)
	require.NoError(t, err)

	resolver := budgetResolverForTest(t, store, nil, logger)
	tracker := NewUsageTracker(context.Background(), store, resolver, nil, logger)
	t.Cleanup(func() { _ = tracker.Cleanup() })

	return &accountingFixture{store: store, tracker: tracker}
}

func (f *accountingFixture) apply(updates ...*UsageUpdate) {
	for _, u := range updates {
		f.tracker.UpdateUsage(context.Background(), settleLimits(f.store, "sk-bf-acct", schemas.OpenAI, "gpt-4", u))
	}
	// Let async processing settle.
	time.Sleep(250 * time.Millisecond)
}

func (f *accountingFixture) cost() float64 {
	return f.store.GetGovernanceData(context.Background()).Budgets["budget1"].CurrentUsage
}

func (f *accountingFixture) requests() int64 {
	return f.store.GetGovernanceData(context.Background()).RateLimits["rl1"].RequestCurrentUsage
}

func (f *accountingFixture) tokens() int64 {
	return f.store.GetGovernanceData(context.Background()).RateLimits["rl1"].TokenCurrentUsage
}

// acctUpdate builds a terminal (non-streaming) usage update for accounting tests.
func acctUpdate(requestID string, attempt int, success bool, cost float64, tokens int64) *UsageUpdate {
	return &UsageUpdate{
		Success:       success,
		TokensUsed:    tokens,
		Cost:          cost,
		RequestID:     requestID,
		AttemptNumber: attempt,
		HasUsageData:  tokens > 0 || cost > 0,
	}
}

// TestAccounting_CumulativeCostAcrossRequests: distinct successful requests each
// add to the budget — the budget is a running total, not a per-request value.
func TestAccounting_CumulativeCostAcrossRequests(t *testing.T) {
	f := newAccountingFixture(t)

	f.apply(
		acctUpdate("req-1", 0, true, 10.0, 100),
		acctUpdate("req-2", 0, true, 10.0, 100),
		acctUpdate("req-3", 0, true, 10.0, 100),
	)

	assert.Equal(t, 30.0, f.cost(), "cost must accumulate across requests")
	assert.Equal(t, int64(3), f.requests(), "each successful request counts once")
	assert.Equal(t, int64(300), f.tokens(), "tokens must accumulate across requests")
}

// TestAccounting_StreamingChunksAccumulate: a streaming request reports token
// deltas on intermediate chunks and cost on the final chunk; the request counts
// exactly once and totals are correct.
func TestAccounting_StreamingChunksAccumulate(t *testing.T) {
	f := newAccountingFixture(t)

	nonFinal := &UsageUpdate{
		Success: true, TokensUsed: 50, Cost: 0.0, RequestID: "req-s", AttemptNumber: 0,
		IsStreaming: true, IsFinalChunk: false, HasUsageData: true,
	}
	final := &UsageUpdate{
		Success: true, TokensUsed: 0, Cost: 12.5, RequestID: "req-s", AttemptNumber: 0,
		IsStreaming: true, IsFinalChunk: true, HasUsageData: true,
	}
	f.apply(nonFinal, final)

	assert.Equal(t, 12.5, f.cost(), "final-chunk cost is billed once")
	assert.Equal(t, int64(1), f.requests(), "streaming request counts once (final chunk only)")
	assert.Equal(t, int64(50), f.tokens(), "token delta from the non-final chunk is counted")
}

// TestAccounting_FailedStreamingBilledOnceAndAccumulates: cancelled/failed
// streaming requests that consumed tokens are billed (cost accumulates) but do
// NOT increment the request counter.
func TestAccounting_FailedStreamingBilledOnceAndAccumulates(t *testing.T) {
	f := newAccountingFixture(t)

	mk := func(reqID string) *UsageUpdate {
		return &UsageUpdate{
			Success: false, TokensUsed: 200, Cost: 8.0, RequestID: reqID, AttemptNumber: 0,
			IsStreaming: true, IsFinalChunk: true, HasUsageData: true,
		}
	}
	f.apply(mk("req-f1"), mk("req-f2"))

	assert.Equal(t, 16.0, f.cost(), "partial cost from failed streams accumulates")
	assert.Equal(t, int64(0), f.requests(), "failed requests do not increment request count")
	assert.Equal(t, int64(400), f.tokens(), "consumed tokens are still counted")
}

// TestAccounting_RetryAttemptsEachBilledAndSummed: each physical attempt under
// one logical RequestID that consumed tokens bills separately; the budget is the
// sum across attempts.
func TestAccounting_RetryAttemptsEachBilledAndSummed(t *testing.T) {
	f := newAccountingFixture(t)

	f.apply(
		acctUpdate("req-retry", 0, false, 5.0, 100),
		acctUpdate("req-retry", 1, false, 5.0, 100),
		acctUpdate("req-retry", 2, false, 5.0, 100),
	)

	assert.Equal(t, 15.0, f.cost(), "each token-consuming attempt bills; budget is the sum")
	assert.Equal(t, int64(0), f.requests(), "failed attempts do not count as requests")
	assert.Equal(t, int64(300), f.tokens(), "tokens accumulate across attempts")
}

// TestAccounting_FailedAttemptThenSuccessfulRetry: a failed attempt that
// consumed partial tokens plus a successful retry both bill (cost sums), but only
// the successful attempt increments the request counter.
func TestAccounting_FailedAttemptThenSuccessfulRetry(t *testing.T) {
	f := newAccountingFixture(t)

	f.apply(
		acctUpdate("req-mix", 0, false, 4.0, 100), // failed attempt, partial usage
		acctUpdate("req-mix", 1, true, 6.0, 150),  // successful retry
	)

	assert.Equal(t, 10.0, f.cost(), "failed-attempt cost + successful-retry cost both bill")
	assert.Equal(t, int64(1), f.requests(), "only the successful attempt counts as a request")
	assert.Equal(t, int64(250), f.tokens(), "tokens from both attempts accumulate")
}

// TestAccounting_FailedPrimaryThenSuccessfulFallbackBothBilled pins the bug where a fallback's
// usage was dropped as already billed. Each provider in the chain restarts the retry counter at 0
// and keeps the request id, so a primary attempt that failed after the provider reported usage
// (a stream that timed out or died after its first events) claimed the billing key the fallback's
// first attempt then settled under, and the fallback that served the request was never charged.
func TestAccounting_FailedPrimaryThenSuccessfulFallbackBothBilled(t *testing.T) {
	logger := NewMockLogger()
	rl := buildRateLimitWithUsage("rl-fallback", 1_000_000, 0, 1_000_000, 0)
	vk := buildVirtualKeyWithRateLimit("vk1", "sk-bf-fallback", "Fallback VK", rl)
	store, err := newTestGovernanceStore(t, logger, &configstore.GovernanceConfig{
		VirtualKeys: []configstoreTables.TableVirtualKey{*vk},
		RateLimits:  []configstoreTables.TableRateLimit{*rl},
	}, nil, nil)
	require.NoError(t, err)
	plugin, err := InitFromStore(context.Background(), &Config{}, logger, store, nil, nil, nil, store.live)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, plugin.Cleanup()) })

	ctx := resolverCtx(store, "sk-bf-fallback")
	ctx.SetValue(schemas.BifrostContextKeyRequestID, "req-fallback")
	ctx.SetValue(schemas.BifrostContextKeyBillingNonce, "nonce-fallback")

	// attempt runs one attempt through the funnel and settles its outcome, as the pipeline does for
	// every provider in the chain, each starting its retries at 0.
	attempt := func(fallbackIndex int, result *schemas.BifrostResponse, bifrostErr *schemas.BifrostError) {
		t.Helper()
		ctx.SetValue(schemas.BifrostContextKeyFallbackIndex, fallbackIndex)
		ctx.SetValue(schemas.BifrostContextKeyNumberOfRetries, 0)
		_, shortCircuit, err := plugin.PreLLMHook(ctx, newChatRequest())
		require.NoError(t, err)
		require.Nil(t, shortCircuit)
		_, _, err = plugin.PostLLMHook(ctx, result, bifrostErr)
		require.NoError(t, err)
		plugin.wg.Wait()
	}

	// The primary's stream died after the provider had reported 40 tokens.
	attempt(0, nil, &schemas.BifrostError{
		StatusCode: schemas.Ptr(504),
		Error:      &schemas.ErrorField{Message: "stream timed out"},
		ExtraFields: schemas.BifrostErrorExtraFields{
			RequestType:            schemas.ChatCompletionRequest,
			Provider:               schemas.OpenAI,
			OriginalModelRequested: "gpt-4o",
			BilledUsage:            &schemas.BifrostLLMUsage{PromptTokens: 40, TotalTokens: 40},
		},
	})
	// The first fallback serves the request on its first attempt.
	attempt(1, countableResponse(), nil)

	counted := store.GetGovernanceData(context.Background()).RateLimits["rl-fallback"]
	require.NotNil(t, counted)
	assert.Equal(t, int64(1040), counted.TokenCurrentUsage, "the failed primary's tokens and the fallback's are both counted")
	assert.Equal(t, int64(1), counted.RequestCurrentUsage, "the fallback that served counts as the request")
}

// TestAccounting_NoDoubleBillSuccessVsCancelTerminal: when both a success
// terminal and a cancellation terminal fire for the SAME physical call
// (RequestID+attempt), the budget is charged exactly once.
func TestAccounting_NoDoubleBillSuccessVsCancelTerminal(t *testing.T) {
	f := newAccountingFixture(t)

	success := acctUpdate("req-race", 0, true, 10.0, 100)
	cancel := acctUpdate("req-race", 0, false, 10.0, 100) // duplicate settlement of the same call
	f.apply(success, cancel)

	assert.Equal(t, 10.0, f.cost(), "same physical call must bill exactly once")
	assert.Equal(t, int64(1), f.requests(), "request counted once (the successful settlement)")
	assert.Equal(t, int64(100), f.tokens(), "tokens counted once")
}

// TestAccounting_ZeroCostFailureNotBilled: a failure that consumed nothing
// (e.g. 401/403/429 before the model ran) must not touch any counter.
func TestAccounting_ZeroCostFailureNotBilled(t *testing.T) {
	f := newAccountingFixture(t)

	f.apply(acctUpdate("req-z", 0, false, 0.0, 0))

	assert.Equal(t, 0.0, f.cost(), "no-usage failure bills no cost")
	assert.Equal(t, int64(0), f.requests(), "no-usage failure counts no request")
	assert.Equal(t, int64(0), f.tokens(), "no-usage failure counts no tokens")
}

// Whatever funds the user was gathered onto the request's grant when the batch was
// created, alongside every other co-payer, so the user's ids are already in
// BudgetIDs and RateLimitIDs. Naming the user on the report must therefore not add
// a charge of its own: a second pass keyed by user would bump those same limits
// twice.
//
// This is asserted on the charged amount rather than by spying on the user-scoped
// store methods, because those are not on the GovernanceStore interface at all —
// the plugin cannot reach them, so a spy could never observe anything and would
// pass no matter what the code did.
func TestReportUsage_UserOnReportDoesNotAddASecondCharge(t *testing.T) {
	newReport := func(requestID, userID string) jobaccounting.UsageReport {
		return jobaccounting.UsageReport{
			RequestID:    requestID,
			Provider:     schemas.OpenAI,
			Model:        "gpt-4o-mini",
			Cost:         12.5,
			TokensUsed:   123,
			BudgetIDs:    []string{"budget1"},
			RateLimitIDs: []string{"rl1"},
			UserID:       userID,
		}
	}

	withUser := newAccountingFixture(t)
	withUserPlugin := &GovernancePlugin{store: withUser.store, tracker: withUser.tracker}
	// Settlement is at-least-once, so a repeated report must not double-charge either.
	require.NoError(t, withUserPlugin.ReportUsage(context.Background(), newReport("batch-cost:openai:with-user", "user-alice")))
	require.NoError(t, withUserPlugin.ReportUsage(context.Background(), newReport("batch-cost:openai:with-user", "user-alice")))

	withoutUser := newAccountingFixture(t)
	withoutUserPlugin := &GovernancePlugin{store: withoutUser.store, tracker: withoutUser.tracker}
	require.NoError(t, withoutUserPlugin.ReportUsage(context.Background(), newReport("batch-cost:openai:no-user", "")))

	assert.Equal(t, 12.5, withUser.cost(), "the grant's ids are charged exactly once")
	assert.Equal(t, withoutUser.cost(), withUser.cost(),
		"naming the user must not change the amount charged; the user is a co-payer on the grant, not a tier of its own")
}

// modelScopedFixture wires a user-scoped per-model budget (how an access profile's
// model-level limits are stored) alongside a user-scoped all-models wildcard, so a
// settlement can be checked for charging the first and not double-charging the second.
type modelScopedFixture struct {
	store   GovernanceStore
	tracker *UsageTracker
}

// newModelScopedFixture builds a store holding a key with key-scoped model configs for one model and for every model, and a tracker over it.
func newModelScopedFixture(t *testing.T) *modelScopedFixture {
	t.Helper()
	logger := NewMockLogger()
	providerName := "openai"
	vkID := "vk-alice"

	perModel := buildBudgetWithUsage("model-budget", 1_000_000.0, 0.0, "1d")
	perModelRL := buildRateLimit("model-rl", 1_000_000_000, 1_000_000)
	perModelMC := buildModelConfig("mc-vk-gpt5", "gpt-5", &providerName, perModel, perModelRL)
	perModelMC.Scope = configstoreTables.ModelConfigScopeVirtualKey
	perModelMC.ScopeID = &vkID

	wildcard := buildBudgetWithUsage("wildcard-budget", 1_000_000.0, 0.0, "1d")
	wildcardMC := buildModelConfig("mc-vk-all", configstoreTables.ModelConfigAllModels, &providerName, wildcard, nil)
	wildcardMC.Scope = configstoreTables.ModelConfigScopeVirtualKey
	wildcardMC.ScopeID = &vkID

	store, err := newTestGovernanceStore(t, logger, &configstore.GovernanceConfig{
		ModelConfigs: []configstoreTables.TableModelConfig{*perModelMC, *wildcardMC},
		Budgets:      []configstoreTables.TableBudget{*perModel, *wildcard},
		RateLimits:   []configstoreTables.TableRateLimit{*perModelRL},
	}, nil, nil)
	require.NoError(t, err)

	resolver := budgetResolverForTest(t, store, nil, logger)
	tracker := NewUsageTracker(context.Background(), store, resolver, nil, logger)
	t.Cleanup(func() { _ = tracker.Cleanup() })

	return &modelScopedFixture{store: store, tracker: tracker}
}

func (f *modelScopedFixture) budgetUsage(id string) float64 {
	return f.store.GetGovernanceData(context.Background()).Budgets[id].CurrentUsage
}

func TestReportUsage_ChargesPerModelBudgets(t *testing.T) {
	f := newModelScopedFixture(t)
	plugin := &GovernancePlugin{store: f.store, tracker: f.tracker}

	// What a settled batch looks like: the wildcard budget was collected at create
	// time (and so is already charged the full total), the per-model budget was not.
	report := jobaccounting.UsageReport{
		RequestID:    "batch-cost:openai:batch-models",
		Provider:     schemas.OpenAI,
		Cost:         30.0,
		TokensUsed:   300,
		BudgetIDs:    []string{"wildcard-budget"},
		UserID:       "user-alice",
		VirtualKeyID: "vk-alice",
		ModelUsage: []jobaccounting.ModelUsage{
			{Model: "gpt-5", Cost: 20.0, TokensUsed: 200},
			{Model: "gpt-4o", Cost: 10.0, TokensUsed: 100},
		},
	}

	// Settlement is at-least-once, so a repeat must not double-charge.
	require.NoError(t, plugin.ReportUsage(context.Background(), report))
	require.NoError(t, plugin.ReportUsage(context.Background(), report))

	assert.Equal(t, 20.0, f.budgetUsage("model-budget"), "the gpt-5 budget takes gpt-5's share, not the batch total")
	assert.Equal(t, 30.0, f.budgetUsage("wildcard-budget"), "an already-charged budget must not be charged again per model")
}

// A batch whose models carry no per-model config must behave exactly as before.
func TestReportUsage_PerModelChargingIsInertWithoutModelConfigs(t *testing.T) {
	f := newModelScopedFixture(t)
	plugin := &GovernancePlugin{store: f.store, tracker: f.tracker}

	require.NoError(t, plugin.ReportUsage(context.Background(), jobaccounting.UsageReport{
		RequestID:  "batch-cost:openai:batch-nomodels",
		Provider:   schemas.OpenAI,
		Cost:       12.0,
		TokensUsed: 100,
		BudgetIDs:  []string{"wildcard-budget"},
		UserID:     "user-alice",
		ModelUsage: []jobaccounting.ModelUsage{{Model: "gpt-4o", Cost: 12.0, TokensUsed: 100}},
	}))

	assert.Equal(t, 0.0, f.budgetUsage("model-budget"), "a model with no config of its own charges nothing extra")
	assert.Equal(t, 12.0, f.budgetUsage("wildcard-budget"))
}

// A batch row ran the model as written, so settling it charges the budget on that name and never
// the budget of the model a key alias would have stood for.
func TestReportUsage_BatchModelUsageIsChargedWithoutAliasExpansion(t *testing.T) {
	provider := "anthropic"
	const aliased, target = "claude-opus-4-6", "claude-sonnet-4-6"
	targetCfg := buildModelConfig("target-cfg", target, &provider, buildBudget("target-budget", 100.0, "1d"), nil)
	aliasCfg := buildModelConfig("alias-cfg", aliased, &provider, buildBudget("alias-budget", 100.0, "1d"), nil)
	store, h := modelKeyStore(t, targetCfg, aliasCfg)
	h.setProviders(map[schemas.ModelProvider]configstore.ProviderConfig{schemas.Anthropic: {}}, map[schemas.ModelProvider][]schemas.Key{
		schemas.Anthropic: {{Models: schemas.WhiteList{"*"}, Aliases: schemas.KeyAliases{aliased: {ModelID: target}}}},
	})
	logger := NewMockLogger()
	resolver, err := NewBudgetResolver(store, nil, h.live, logger)
	require.NoError(t, err)
	tracker := NewUsageTracker(context.Background(), store, resolver, nil, logger)
	t.Cleanup(func() { _ = tracker.Cleanup() })
	plugin := &GovernancePlugin{store: store, tracker: tracker}
	usage := func(id string) float64 {
		return store.GetGovernanceData(context.Background()).Budgets[id].CurrentUsage
	}

	require.NoError(t, plugin.ReportUsage(context.Background(), jobaccounting.UsageReport{
		RequestID:  "batch-cost:anthropic:batch-alias",
		Provider:   schemas.Anthropic,
		Cost:       7.0,
		ModelUsage: []jobaccounting.ModelUsage{{Model: aliased, Cost: 7.0}},
	}))

	assert.Equal(t, 7.0, usage("alias-budget"), "the model the row ran is charged")
	assert.Equal(t, 0.0, usage("target-budget"), "the alias target did not run, so its budget is not charged")
}

// The set a request is checked against, the set named on its log row, and the set its usage is counted
// against are one list. This is what several independent walks over the holder's shape used to risk: a
// limit enforced on a request and then not counted lets a caller spend past it forever, and one counted
// but never enforced drains without ever refusing anything.
func TestAccounting_ChargesExactlyWhatWasChecked(t *testing.T) {
	logger := NewMockLogger()

	keyRL := buildRateLimitWithUsage("rl-key", 1_000_000, 0, 1_000_000, 0)
	openaiRL := buildRateLimitWithUsage("rl-key-openai", 1_000_000, 0, 1_000_000, 0)
	bedrockRL := buildRateLimitWithUsage("rl-key-bedrock", 1_000_000, 0, 1_000_000, 0)
	teamRL := buildRateLimitWithUsage("rl-team", 1_000_000, 0, 1_000_000, 0)
	providerRL := buildRateLimitWithUsage("rl-provider", 1_000_000, 0, 1_000_000, 0)
	modelRL := buildRateLimitWithUsage("rl-model", 1_000_000, 0, 1_000_000, 0)

	team := buildTeam("team1", "Team 1", nil)
	team.RateLimitID = &teamRL.ID
	vk := buildVirtualKeyWithRateLimit("vk1", "sk-bf-charge", "Charging VK", keyRL)
	vk.TeamID = &team.ID
	vk.Team = team
	vk.ProviderConfigs = []configstoreTables.TableVirtualKeyProviderConfig{
		buildProviderConfigWithRateLimit("openai", []string{"*"}, openaiRL),
		buildProviderConfigWithRateLimit("bedrock", []string{"*"}, bedrockRL),
	}

	store, err := newTestGovernanceStore(t, logger, &configstore.GovernanceConfig{
		VirtualKeys:  []configstoreTables.TableVirtualKey{*vk},
		Teams:        []configstoreTables.TableTeam{*team},
		Providers:    []configstoreTables.TableProvider{*buildProviderWithGovernance("openai", nil, providerRL)},
		ModelConfigs: []configstoreTables.TableModelConfig{*buildModelConfig("mc1", "gpt-4o", nil, nil, modelRL)},
		RateLimits: []configstoreTables.TableRateLimit{
			*keyRL, *openaiRL, *bedrockRL, *teamRL, *providerRL, *modelRL,
		},
	}, nil, nil)
	require.NoError(t, err)

	plugin, err := InitFromStore(context.Background(), &Config{}, logger, store, nil, nil, nil, store.live)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, plugin.Cleanup()) })

	ctx := resolverCtx(store, "sk-bf-charge")

	// The whole funnel: the check settles what this request answers to, the response counts against it.
	_, shortCircuit, err := plugin.PreLLMHook(ctx, newChatRequest())
	require.NoError(t, err)
	require.Nil(t, shortCircuit, "the request is within every limit, so it is not refused")

	_, _, err = plugin.PostLLMHook(ctx, countableResponse(), nil)
	require.NoError(t, err)
	plugin.wg.Wait()

	// What the log row names as co-payers, for a node replaying usage it never saw.
	recorded, _ := ctx.Value(schemas.BifrostContextKeyGovernanceRateLimitIDs).([]string)
	require.NotEmpty(t, recorded)

	// What actually moved.
	counted := []string{}
	for id, rateLimit := range store.GetGovernanceData(context.Background()).RateLimits {
		if rateLimit.TokenCurrentUsage > 0 {
			counted = append(counted, id)
		}
	}

	assert.ElementsMatch(t, recorded, counted,
		"every co-payer recorded was counted, and nothing was counted that was not recorded")
	assert.ElementsMatch(t,
		[]string{"rl-provider", "rl-model", "rl-key", "rl-key-openai", "rl-team"}, counted)
	assert.NotContains(t, counted, "rl-key-bedrock",
		"a provider this request did not use does not pay for it")

	for _, id := range counted {
		limit := store.GetGovernanceData(context.Background()).RateLimits[id]
		assert.Equal(t, int64(1000), limit.TokenCurrentUsage, id)
		assert.Equal(t, int64(1), limit.RequestCurrentUsage, id)
	}
}

// countableResponse is a completed chat response whose usage the accounting path counts.
func countableResponse() *schemas.BifrostResponse {
	return &schemas.BifrostResponse{
		ChatResponse: &schemas.BifrostChatResponse{
			Model: "gpt-4o",
			Usage: &schemas.BifrostLLMUsage{PromptTokens: 600, CompletionTokens: 400, TotalTokens: 1000},
			ExtraFields: schemas.BifrostResponseExtraFields{
				RequestType:            schemas.ChatCompletionRequest,
				Provider:               schemas.OpenAI,
				OriginalModelRequested: "gpt-4o",
			},
		},
	}
}

// governedPassthroughFixture builds a plugin over a virtual key whose own rate limit
// is the only thing governing it — no model configs — so what a request moves can be
// read without a model being involved anywhere.
func governedPassthroughFixture(t *testing.T) (*GovernancePlugin, GovernanceStore) {
	t.Helper()
	logger := NewMockLogger()

	rl := buildRateLimit("rl-vk", 1_000_000, 1_000_000)
	vk := buildVirtualKeyWithRateLimit("vk-pt", "sk-bf-pt", "Passthrough VK", rl)
	vk.ProviderConfigs = append(vk.ProviderConfigs, buildProviderConfig("vertex", []string{"*"}))

	store, err := newTestGovernanceStore(t, logger, &configstore.GovernanceConfig{
		VirtualKeys: []configstoreTables.TableVirtualKey{*vk},
		RateLimits:  []configstoreTables.TableRateLimit{*rl},
	}, nil, nil)
	require.NoError(t, err)

	plugin, err := InitFromStore(context.Background(), &Config{},
		logger, store, nil, nil, nil, store.live)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, plugin.Cleanup()) })
	return plugin, store
}

// passthroughResponseWithUsage is what a provider returns for a raw forwarded route,
// carrying billable tokens and, optionally, the model the caller named.
func passthroughResponseWithUsage(requestType schemas.RequestType, model string, tokens int) *schemas.BifrostResponse {
	return &schemas.BifrostResponse{
		PassthroughResponse: &schemas.BifrostPassthroughResponse{
			StatusCode: 200,
			ExtraFields: schemas.BifrostResponseExtraFields{
				RequestType:            requestType,
				Provider:               schemas.Vertex,
				OriginalModelRequested: model,
				ResolvedModelUsed:      model,
			},
			PassthroughUsage: &schemas.BifrostPassthroughUsage{
				LLMUsage: &schemas.BifrostLLMUsage{
					PromptTokens:     tokens,
					CompletionTokens: 0,
					TotalTokens:      tokens,
				},
			},
		},
	}
}

// settleAccounting waits for the accounting the post hook handed to a goroutine, rather than
// guessing at a duration that passes on an idle machine and flakes on a loaded one.
//
// It joins the wait group PostLLMHook adds to, which is what Cleanup waits on, without cleaning
// up: Cleanup closes the store, which drops the usage the test is about to read. The fixture's own
// deferred Cleanup tears the plugin down when the test ends.
func settleAccounting(t *testing.T, plugin *GovernancePlugin) {
	t.Helper()
	plugin.wg.Wait()
}

// A passthrough request that names no model is still charged to the limits it was
// checked against. A Vertex custom endpoint names a model nowhere — not in the path,
// which carries an endpoint id, and not in the body, which carries instances — yet the
// virtual key's own limits never depended on a model to begin with: they are the key's,
// and HolderLimits takes no model at all. Dropping the usage left such a request checked
// against a counter it could never move, so a workload made entirely of them ran without
// bound while the key reported nothing spent.
// Both forwarding request types are covered, because both are charged by the same branch and
// a streaming one settles differently: it is billed once, on the chunk that closes the stream.
func TestAccounting_ModellessPassthroughIsCharged(t *testing.T) {
	for _, tc := range []struct {
		name        string
		requestType schemas.RequestType
	}{
		{"unary", schemas.PassthroughRequest},
		{"streaming", schemas.PassthroughStreamRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// A fixture per case: settling the accounting spends the plugin.
			plugin, store := governedPassthroughFixture(t)

			ctx := presentCtx("sk-bf-pt")
			_, shortCircuit, err := plugin.PreLLMHook(ctx, &schemas.BifrostRequest{
				RequestType: tc.requestType,
				PassthroughRequest: &schemas.BifrostPassthroughRequest{
					Provider: schemas.Vertex,
					Method:   "POST",
					Path:     "/v1/projects/p/locations/l/endpoints/123456:predict",
				},
			})
			require.NoError(t, err)
			require.Nil(t, shortCircuit, "the key permits this provider and can afford the request")

			if tc.requestType == schemas.PassthroughStreamRequest {
				// A stream is billed on the chunk that ends it, which is the only one carrying
				// the usage for the whole call.
				ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
			}

			_, _, err = plugin.PostLLMHook(ctx, passthroughResponseWithUsage(tc.requestType, "", 5000), nil)
			require.NoError(t, err)
			settleAccounting(t, plugin)

			rateLimit := store.GetGovernanceData(context.Background()).RateLimits["rl-vk"]
			assert.Equal(t, int64(5000), rateLimit.TokenCurrentUsage,
				"tokens a model-less passthrough spent count against the key that spent them")
			assert.Equal(t, int64(1), rateLimit.RequestCurrentUsage,
				"one call is one request, however many chunks carried it")

			// The same list is what the log row records, which is what lets a node's usage be
			// reconciled from logs after the fact. Stamping nothing loses it for good.
			rateLimitIDs, _ := ctx.Value(schemas.BifrostContextKeyGovernanceRateLimitIDs).([]string)
			assert.Contains(t, rateLimitIDs, "rl-vk",
				"the limits charged are recorded on the request for the log row")
		})
	}
}

// A call that spent nothing is charged nothing, and being forwarded raw does not change that.
// The passthrough routes carry metadata traffic as well as inference — a job status poll, a file
// retrieve — and an agent polling one of those would otherwise drain a caller's request allowance
// without ever reaching a model. What admits a call to accounting is the usage the provider
// reported on it, not the shape of the route it arrived on.
func TestAccounting_RequestsThatSpendNothingAreNotCharged(t *testing.T) {
	for _, tc := range []struct {
		name        string
		requestType schemas.RequestType
		request     *schemas.BifrostRequest
		response    *schemas.BifrostResponse
	}{
		{
			name:        "passthrough poll carrying no usage",
			requestType: schemas.PassthroughRequest,
			request: &schemas.BifrostRequest{
				RequestType: schemas.PassthroughRequest,
				PassthroughRequest: &schemas.BifrostPassthroughRequest{
					Provider: schemas.Vertex,
					Method:   "GET",
					Path:     "/v1/projects/p/locations/l/operations/987654",
				},
			},
			response: &schemas.BifrostResponse{
				PassthroughResponse: &schemas.BifrostPassthroughResponse{
					StatusCode: 200,
					ExtraFields: schemas.BifrostResponseExtraFields{
						RequestType: schemas.PassthroughRequest,
						Provider:    schemas.Vertex,
					},
					// No PassthroughUsage: the provider reported nothing billable.
				},
			},
		},
		{
			name:        "file listing",
			requestType: schemas.FileListRequest,
			request: &schemas.BifrostRequest{
				RequestType:     schemas.FileListRequest,
				FileListRequest: &schemas.BifrostFileListRequest{Provider: schemas.Vertex},
			},
			response: &schemas.BifrostResponse{
				FileListResponse: &schemas.BifrostFileListResponse{
					ExtraFields: schemas.BifrostResponseExtraFields{
						RequestType: schemas.FileListRequest,
						Provider:    schemas.Vertex,
					},
				},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plugin, store := governedPassthroughFixture(t)
			// A virtual-key file list is checked against recorded object owners, which needs a config store.
			plugin.configStore = newProviderObjectConfigStore(t)

			// Through the request hook first, so the key's limits are settled onto the grant exactly
			// as a real call's are. Without that the assertion below is worth nothing: a post hook
			// reached with an empty grant charges nothing whatever accounting decides, so the test
			// would hold just as well if these requests were being billed.
			ctx := presentCtx("sk-bf-pt")
			_, shortCircuit, err := plugin.PreLLMHook(ctx, tc.request)
			require.NoError(t, err)
			require.Nil(t, shortCircuit, "the call is permitted and costs nothing")
			require.NotEmpty(t, ctx.Grant().Limits().RateLimits(),
				"the request carries the limits it would be charged against, so not charging it is a decision")

			_, _, err = plugin.PostLLMHook(ctx, tc.response, nil)
			require.NoError(t, err)
			settleAccounting(t, plugin)

			rateLimit := store.GetGovernanceData(context.Background()).RateLimits["rl-vk"]
			assert.Equal(t, int64(0), rateLimit.RequestCurrentUsage,
				"a call that spent nothing must not consume the key's request allowance")
			assert.Equal(t, int64(0), rateLimit.TokenCurrentUsage)
		})
	}
}

// A stored Gemini Interactions run is charged once over its whole life. The create names the
// agent, so it is a request; the provider reports the run on ProviderJob rather than as usage, so
// neither the create nor a later poll (which repeats the run's full usage) spends tokens; the run's
// tokens arrive once, from the settlement report. A run is one request, however many reads it took.
func TestAccounting_InteractionRunIsChargedOnce(t *testing.T) {
	plugin, store := governedPassthroughFixture(t)
	run := &schemas.BifrostPassthroughJob{
		ID: "int_gov", Status: "completed", Terminal: true, PollPath: "/interactions/int_gov",
		Usage: &schemas.BifrostPassthroughUsage{LLMUsage: &schemas.BifrostLLMUsage{PromptTokens: 5000, CompletionTokens: 500, TotalTokens: 5500}},
	}
	read := func(method, path, model string, created bool) []string {
		ctx := presentCtx("sk-bf-pt")
		_, shortCircuit, err := plugin.PreLLMHook(ctx, &schemas.BifrostRequest{
			RequestType: schemas.PassthroughRequest,
			PassthroughRequest: &schemas.BifrostPassthroughRequest{
				Provider: schemas.Vertex, Model: model, Method: method, Path: path,
			},
		})
		require.NoError(t, err)
		require.Nil(t, shortCircuit)
		job := *run
		job.Created = created
		_, _, err = plugin.PostLLMHook(ctx, &schemas.BifrostResponse{
			PassthroughResponse: &schemas.BifrostPassthroughResponse{
				StatusCode:  200,
				ServedModel: "deep-research-preview-04-2026",
				ProviderJob: &job,
				ExtraFields: schemas.BifrostResponseExtraFields{
					RequestType:            schemas.PassthroughRequest,
					Provider:               schemas.Vertex,
					OriginalModelRequested: model,
					ResolvedModelUsed:      model,
				},
			},
		}, nil)
		require.NoError(t, err)
		// The limits the attempt answers to, read from its grant. No skip-tracking flag is set here,
		// so these are exactly the limits governance bills.
		require.NotNil(t, ctx.Grant())
		require.NotNil(t, ctx.Grant().Limits())
		return limitIDsOf(ctx.Grant().Limits().RateLimits())
	}

	createLimits := read("POST", "/projects/p/locations/global/interactions", "deep-research-preview-04-2026", true)
	read("GET", "/projects/p/locations/global/interactions/int_gov", "", false)
	read("GET", "/projects/p/locations/global/interactions/int_gov", "", false)
	require.Contains(t, createLimits, "rl-vk", "the create records the limits the settlement bills")

	// The settlement the logging plugin writes once the run is finished, against the create's limits.
	report := jobaccounting.UsageReport{
		RequestID:    "interaction-settlement-int_gov",
		Provider:     schemas.Vertex,
		Model:        "deep-research-preview-04-2026",
		Cost:         0.5,
		TokensUsed:   5500,
		RateLimitIDs: createLimits,
		// What the interaction settler sets: the create already counted as the run's request.
		SkipRequestCount: true,
	}
	require.NoError(t, plugin.ReportUsage(context.Background(), report))
	require.NoError(t, plugin.ReportUsage(context.Background(), report))
	settleAccounting(t, plugin)

	rateLimit := store.GetGovernanceData(context.Background()).RateLimits["rl-vk"]
	assert.Equal(t, int64(5500), rateLimit.TokenCurrentUsage, "the run's tokens are charged once, at settlement, not on any read")
	assert.Equal(t, int64(1), rateLimit.RequestCurrentUsage, "a run is one request: its create, not its polls or its settlement")
}

// A Responses request with background=true is charged once over its whole life. The create names
// the model, so it is a request, but it answers queued with no usage and spends no tokens. A
// retrieve names no model, so no poll is charged either, however often it repeats the final usage.
// The tokens arrive once, from the settlement report the logging plugin sends against the limits
// the create was admitted under.
func TestAccounting_BackgroundResponseIsChargedOnce(t *testing.T) {
	logger := NewMockLogger()
	rl := buildRateLimit("rl-vk", 1_000_000, 1_000_000)
	budget := buildBudgetWithUsage("budget-vk", 1_000.0, 0.0, "1d")
	vk := buildVirtualKeyWithRateLimit("vk-bg", "sk-bf-bg", "Background VK", rl)
	vk.Budgets = []configstoreTables.TableBudget{*budget}
	vk.ProviderConfigs = append(vk.ProviderConfigs, buildProviderConfig("openai", []string{"*"}))
	store, err := newTestGovernanceStore(t, logger, &configstore.GovernanceConfig{
		VirtualKeys: []configstoreTables.TableVirtualKey{*vk},
		RateLimits:  []configstoreTables.TableRateLimit{*rl},
		Budgets:     []configstoreTables.TableBudget{*budget},
	}, nil, nil)
	require.NoError(t, err)
	plugin, err := InitFromStore(context.Background(), &Config{}, logger, store, nil, nil, nil, store.live)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, plugin.Cleanup()) })
	// This fixture has no config store, so there is no record of who created the response to check
	// a retrieve against. Who may read a response is covered in providerjobs_test.go.
	saveClientSettings(t, plugin.live, configstore.ClientConfig{EnforceVKObjectOwnership: false})

	const model = "gpt-4o"
	response := func(status string, tokens int, requestType schemas.RequestType, requestedModel string) *schemas.BifrostResponse {
		id := "resp_gov"
		resp := &schemas.BifrostResponsesResponse{
			ID: &id, Status: &status, Model: model, Background: new(true),
			ExtraFields: schemas.BifrostResponseExtraFields{
				RequestType:            requestType,
				Provider:               schemas.OpenAI,
				OriginalModelRequested: requestedModel,
				ResolvedModelUsed:      requestedModel,
			},
		}
		if tokens > 0 {
			resp.Usage = &schemas.ResponsesResponseUsage{InputTokens: tokens, TotalTokens: tokens}
		}
		return &schemas.BifrostResponse{ResponsesResponse: resp}
	}
	call := func(req *schemas.BifrostRequest, result *schemas.BifrostResponse) *schemas.BifrostContext {
		ctx := presentCtx("sk-bf-bg")
		_, shortCircuit, err := plugin.PreLLMHook(ctx, req)
		require.NoError(t, err)
		require.Nil(t, shortCircuit)
		_, _, err = plugin.PostLLMHook(ctx, result, nil)
		require.NoError(t, err)
		return ctx
	}
	retrieve := &schemas.BifrostRequest{
		RequestType:              schemas.ResponsesRetrieveRequest,
		ResponsesRetrieveRequest: &schemas.BifrostResponsesRetrieveRequest{Provider: schemas.OpenAI, ResponseID: "resp_gov"},
	}

	createCtx := call(&schemas.BifrostRequest{
		RequestType: schemas.ResponsesRequest,
		ResponsesRequest: &schemas.BifrostResponsesRequest{
			Provider: schemas.OpenAI, Model: model,
			Params: &schemas.ResponsesParameters{Background: new(true)},
		},
	}, response("queued", 0, schemas.ResponsesRequest, model))
	// What the logging plugin copies onto the job row at the create.
	budgetIDs, _ := createCtx.Value(schemas.BifrostContextKeyGovernanceBudgetIDs).([]string)
	rateLimitIDs, _ := createCtx.Value(schemas.BifrostContextKeyGovernanceRateLimitIDs).([]string)
	require.Contains(t, budgetIDs, "budget-vk", "the create records the budgets the settlement charges")
	require.Contains(t, rateLimitIDs, "rl-vk", "the create records the limits the settlement charges")

	call(retrieve, response("in_progress", 0, schemas.ResponsesRetrieveRequest, ""))
	call(retrieve, response("completed", 51000, schemas.ResponsesRetrieveRequest, ""))
	call(retrieve, response("completed", 51000, schemas.ResponsesRetrieveRequest, ""))

	report := jobaccounting.UsageReport{
		RequestID:    "response-settlement-resp_gov",
		Provider:     schemas.OpenAI,
		Model:        model,
		Cost:         0.195,
		TokensUsed:   51000,
		BudgetIDs:    budgetIDs,
		RateLimitIDs: rateLimitIDs,
		VirtualKeyID: "vk-bg",
		// What the response settler sets: the create already counted as the request.
		SkipRequestCount: true,
	}
	require.NoError(t, plugin.ReportUsage(context.Background(), report))
	require.NoError(t, plugin.ReportUsage(context.Background(), report))
	settleAccounting(t, plugin)

	data := store.GetGovernanceData(context.Background())
	assert.Equal(t, int64(51000), data.RateLimits["rl-vk"].TokenCurrentUsage, "the tokens are charged once, at settlement, not on the create or any poll")
	assert.Equal(t, int64(1), data.RateLimits["rl-vk"].RequestCurrentUsage, "a background response is one request: its create")
	assert.InDelta(t, 0.195, data.Budgets["budget-vk"].CurrentUsage, 1e-9, "the budget takes the response's cost once")
}

// A passthrough call relays the upstream's status as a response, not an error, so a call the
// provider refused reached the post hook looking like a success and counted against the key's
// request allowance. A refused inference request does not count, and neither may a refused
// passthrough one. Seen live as an Interactions create Google rejected with 400 ("'input' must be a
// Content[] ...") consuming one of a rate-limited key's requests, so a later run on that key read
// two requests where it had made one.
func TestAccounting_RefusedPassthroughIsNotARequest(t *testing.T) {
	for _, tc := range []struct {
		name         string
		status       int
		wantRequests int64
	}{
		{"upstream 400", 400, 0},
		{"upstream 429", 429, 0},
		{"upstream 500", 500, 0},
		{"upstream 200", 200, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plugin, store := governedPassthroughFixture(t)
			ctx := presentCtx("sk-bf-pt")
			const model = "deep-research-preview-04-2026"
			_, shortCircuit, err := plugin.PreLLMHook(ctx, &schemas.BifrostRequest{
				RequestType: schemas.PassthroughRequest,
				PassthroughRequest: &schemas.BifrostPassthroughRequest{
					Provider: schemas.Vertex, Model: model, Method: "POST", Path: "/projects/p/locations/global/interactions",
				},
			})
			require.NoError(t, err)
			require.Nil(t, shortCircuit)
			_, _, err = plugin.PostLLMHook(ctx, &schemas.BifrostResponse{
				PassthroughResponse: &schemas.BifrostPassthroughResponse{
					StatusCode: tc.status,
					Body:       []byte(`{"error":{"message":"'input' must be a Content[], string, Turn[], Step[], or Content","code":"invalid_request"}}`),
					ExtraFields: schemas.BifrostResponseExtraFields{
						RequestType:            schemas.PassthroughRequest,
						Provider:               schemas.Vertex,
						OriginalModelRequested: model,
						ResolvedModelUsed:      model,
					},
				},
			}, nil)
			require.NoError(t, err)
			settleAccounting(t, plugin)

			rateLimit := store.GetGovernanceData(context.Background()).RateLimits["rl-vk"]
			assert.Equal(t, tc.wantRequests, rateLimit.RequestCurrentUsage, "upstream status %d", tc.status)
		})
	}
}

// A ChatGPT sign-in passthrough call on a deployment that leaves those out of limits runs on the
// caller's ChatGPT plan, so it is neither checked against nor charged to anything the gateway funds.
// The transport marks it with BifrostContextKeyUsageNotCharged and BifrostContextKeySkipBudgetAndRateLimits.
// A key whose budget and rate limit are both spent is still served, nothing moves its counters, and no
// limit id is stamped for the log row, so the usage sync cannot rebuild a counter from it either. The
// same key without the mark is refused, and the mark does not widen what models the key may use.
func TestAccounting_UsageNotChargedPassthroughIsNeitherCheckedNorCharged(t *testing.T) {
	const model = "gpt-5.5"
	fixture := func(t *testing.T) (*GovernancePlugin, GovernanceStore) {
		t.Helper()
		logger := NewMockLogger()
		budget := buildBudgetWithUsage("budget-vk", 10, 10, "1h")
		rl := buildRateLimitWithUsage("rl-vk", 1000, 1000, 5, 5)
		vk := buildVirtualKeyWithRateLimit("vk-codex", "sk-bf-codex", "Codex VK", rl)
		vkID := vk.ID
		budget.VirtualKeyID = &vkID
		vk.Budgets = []configstoreTables.TableBudget{*budget}
		vk.ProviderConfigs = []configstoreTables.TableVirtualKeyProviderConfig{buildProviderConfig("openai", []string{model})}
		store, err := newTestGovernanceStore(t, logger, &configstore.GovernanceConfig{
			VirtualKeys: []configstoreTables.TableVirtualKey{*vk},
			Budgets:     []configstoreTables.TableBudget{*budget},
			RateLimits:  []configstoreTables.TableRateLimit{*rl},
		}, nil, nil)
		require.NoError(t, err)
		plugin, err := InitFromStore(context.Background(), &Config{}, logger, store, nil, nil, nil, store.live)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, plugin.Cleanup()) })
		return plugin, store
	}
	codexTurn := func(model string) *schemas.BifrostRequest {
		return &schemas.BifrostRequest{
			RequestType: schemas.PassthroughStreamRequest,
			PassthroughRequest: &schemas.BifrostPassthroughRequest{
				Provider: schemas.OpenAI, BaseProvider: schemas.OpenAI, Model: model, Method: "POST",
				Path: "/backend-api/codex/responses", UpstreamURL: "https://chatgpt.com",
			},
		}
	}
	markNotCharged := func(ctx *schemas.BifrostContext) {
		ctx.SetValue(schemas.BifrostContextKeyUsageNotCharged, true)
		ctx.SetValue(schemas.BifrostContextKeySkipBudgetAndRateLimits, true)
	}

	t.Run("unmarked call on a spent key is refused", func(t *testing.T) {
		plugin, _ := fixture(t)
		_, shortCircuit, err := plugin.PreLLMHook(presentCtx("sk-bf-codex"), codexTurn(model))
		require.NoError(t, err)
		require.NotNil(t, shortCircuit, "the key's budget and rate limit are spent")
	})

	t.Run("marked call is served and charged nothing", func(t *testing.T) {
		plugin, store := fixture(t)
		ctx := presentCtx("sk-bf-codex")
		markNotCharged(ctx)
		_, shortCircuit, err := plugin.PreLLMHook(ctx, codexTurn(model))
		require.NoError(t, err)
		require.Nil(t, shortCircuit, "a call the caller's ChatGPT plan pays for is not held to the gateway's limits")

		ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
		response := passthroughResponseWithUsage(schemas.PassthroughStreamRequest, model, 5000)
		response.PassthroughResponse.ExtraFields.Provider = schemas.OpenAI
		_, _, err = plugin.PostLLMHook(ctx, response, nil)
		require.NoError(t, err)
		settleAccounting(t, plugin)

		data := store.GetGovernanceData(context.Background())
		assert.Equal(t, int64(1000), data.RateLimits["rl-vk"].TokenCurrentUsage, "no tokens are charged")
		assert.Equal(t, int64(5), data.RateLimits["rl-vk"].RequestCurrentUsage, "no request is charged")
		assert.InDelta(t, 10.0, data.Budgets["budget-vk"].CurrentUsage, 1e-9, "no cost is charged")
		assert.Nil(t, ctx.Value(schemas.BifrostContextKeyGovernanceBudgetIDs), "no budget id may reach the log row")
		assert.Nil(t, ctx.Value(schemas.BifrostContextKeyGovernanceRateLimitIDs), "no rate limit id may reach the log row")
	})

	t.Run("marked call is still held to the key's models", func(t *testing.T) {
		plugin, _ := fixture(t)
		ctx := presentCtx("sk-bf-codex")
		markNotCharged(ctx)
		_, shortCircuit, err := plugin.PreLLMHook(ctx, codexTurn("gpt-4o"))
		require.NoError(t, err)
		require.NotNil(t, shortCircuit, "leaving a call out of limits does not widen what the key may use")
	})
}

// BenchmarkResponseSucceeded measures the success check the async accounting worker runs once per
// settled request: a passthrough response with an upstream error status and a chat response.
func BenchmarkResponseSucceeded(b *testing.B) {
	refused := &schemas.BifrostResponse{PassthroughResponse: &schemas.BifrostPassthroughResponse{StatusCode: 400}}
	chat := &schemas.BifrostResponse{ChatResponse: &schemas.BifrostChatResponse{}}
	b.ReportAllocs()
	for b.Loop() {
		if responseSucceeded(refused) || !responseSucceeded(chat) {
			b.Fatal("wrong verdict")
		}
	}
}

// TestAccounting_SkipRequestCountChargesCostOnly: a GPT Live voice window bills its
// cost and tokens but is not a request, so it must not consume request allowance.
func TestAccounting_SkipRequestCountChargesCostOnly(t *testing.T) {
	f := newAccountingFixture(t)

	window := acctUpdate("live-window-1", 0, true, 0.025, 0)
	window.SkipRequestCount = true
	f.apply(window, acctUpdate("req-1", 0, true, 1.0, 10))

	assert.InDelta(t, 1.025, f.cost(), 1e-9)
	assert.Equal(t, int64(1), f.requests(), "only the ordinary request counts")
	assert.Equal(t, int64(10), f.tokens())
}

// TestAccounting_SessionContinuationSkipsRequestLimits: a continuation unit (a GPT Live window) skips
// request limits but still charges tokens; an admission unit is refused once the limit is spent.
func TestAccounting_SessionContinuationSkipsRequestLimits(t *testing.T) {
	logger := NewMockLogger()
	rateLimit := buildRateLimitWithUsage("rl-vk", 1_000_000, 0, 1, 1) // request limit already spent
	vk := buildVirtualKeyWithRateLimit("vk1", "sk-bf-live", "Live VK", rateLimit)
	store, err := newTestGovernanceStore(t, logger, &configstore.GovernanceConfig{
		VirtualKeys: []configstoreTables.TableVirtualKey{*vk},
		RateLimits:  []configstoreTables.TableRateLimit{*rateLimit},
	}, nil, nil)
	require.NoError(t, err)
	plugin, err := InitFromStore(context.Background(), &Config{}, logger, store, nil, nil, nil, store.live)
	require.NoError(t, err)

	admission := resolverCtx(store, "sk-bf-live")
	_, shortCircuit, err := plugin.PreLLMHook(admission, newChatRequest())
	require.NoError(t, err)
	require.NotNil(t, shortCircuit, "a new request is refused once the request limit is spent")

	// The flag alone is not enough: only a live session's continuation was counted at admission.
	flagged := resolverCtx(store, "sk-bf-live")
	flagged.SetValue(schemas.BifrostContextKeySessionContinuation, true)
	_, shortCircuit, err = plugin.PreLLMHook(flagged, newChatRequest())
	require.NoError(t, err)
	require.NotNil(t, shortCircuit, "a continuation flag on an ordinary request does not skip the request limit")

	continuation := resolverCtx(store, "sk-bf-live")
	continuation.SetValue(schemas.BifrostContextKeySessionContinuation, true)
	continuation.SetValue(schemas.BifrostContextKeyHTTPRequestType, schemas.LiveRequest)
	_, shortCircuit, err = plugin.PreLLMHook(continuation, newChatRequest())
	require.NoError(t, err)
	require.Nil(t, shortCircuit, "a continuation of an admitted session is not refused by the request limit")

	_, _, err = plugin.PostLLMHook(continuation, countableResponse(), nil)
	require.NoError(t, err)
	settleAccounting(t, plugin)

	updated := store.GetGovernanceData(context.Background()).RateLimits["rl-vk"]
	assert.Equal(t, int64(1), updated.RequestCurrentUsage, "the continuation is not counted as a request")
	assert.Equal(t, int64(1000), updated.TokenCurrentUsage, "the continuation's tokens are still charged")
}

// TestPostHookWorkerBillsEstimatedCancelledStream: a cancelled stream whose usage
// core estimated is billed like provider-reported partial usage, at catalog rates.
func TestPostHookWorkerBillsEstimatedCancelledStream(t *testing.T) {
	fixture := newAccountingFixture(t)
	plugin := &GovernancePlugin{
		ctx:          context.Background(),
		tracker:      fixture.tracker,
		modelCatalog: newOfflinePricingCatalog(t),
	}
	cancelled := &schemas.BifrostError{
		Error: &schemas.ErrorField{Type: new(schemas.RequestCancelled), Message: "request cancelled"},
		ExtraFields: schemas.BifrostErrorExtraFields{BilledUsage: &schemas.BifrostLLMUsage{
			PromptTokens: 120, CompletionTokens: 40, TotalTokens: 160,
			Estimation: &schemas.TokenUsageEstimation{Prompt: true, Completion: true, Tokenizer: "o200k_base"},
		}},
	}

	settled := settleLimits(fixture.store, "sk-bf-acct", schemas.OpenAI, "gpt-4o", &UsageUpdate{})
	plugin.postHookWorker(nil, cancelled, schemas.OpenAI, "gpt-4o", schemas.ChatCompletionStreamRequest, "estimated-cancel", "", time.Time{}, true, 0, 0, false, nil, settled.Budgets, settled.RateLimits, nil)

	// gpt-4o testdata: 2.5e-6 input, 1e-5 output.
	want := float64(120)*2.5e-6 + float64(40)*1e-5
	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.InDelta(c, want, fixture.cost(), 1e-12)
		assert.Equal(c, int64(160), fixture.tokens())
	}, time.Second, 10*time.Millisecond)
}

// TestAccountingUsesRequestStartAcrossResets checks streaming usage that arrives
// before and after independent counter resets, including the exact cutoff.
func TestAccountingUsesRequestStartAcrossResets(t *testing.T) {
	ctx := context.Background()
	f := newAccountingFixture(t)
	store := f.tracker.store.(*LocalGovernanceStore)
	cutoff := time.Now().UTC()
	startedAt := cutoff.Add(-time.Second)
	charge := func(id string, start time.Time, final bool) {
		t.Helper()
		update := &UsageUpdate{
			RequestID: id, RequestStartedAt: start, Success: true,
			IsStreaming: true, IsFinalChunk: final, HasUsageData: true,
			Cost: 2, TokensUsed: 3,
		}
		f.tracker.UpdateUsage(ctx, settleLimits(f.store, "sk-bf-acct", schemas.OpenAI, "gpt-4", update))
	}
	charge("crossing", startedAt, false)
	require.Equal(t, float64(2), f.cost())
	require.Equal(t, int64(3), f.tokens())
	_, ok := store.ResetBudgetAt(ctx, "budget1", cutoff)
	require.True(t, ok)
	_, ok = store.ResetRateLimitAt(ctx, "rl1", &cutoff, nil)
	require.True(t, ok)

	charge("crossing", startedAt, true)
	require.Zero(t, f.cost())
	require.Zero(t, f.tokens())
	require.Equal(t, int64(1), f.requests())

	_, ok = store.ResetRateLimitAt(ctx, "rl1", nil, &cutoff)
	require.True(t, ok)
	charge("older", startedAt, true)
	require.Zero(t, f.requests())

	charge("boundary", cutoff, true)
	charge("unknown", time.Time{}, true)
	require.Equal(t, float64(4), f.cost())
	require.Equal(t, int64(6), f.tokens())
	require.Equal(t, int64(2), f.requests())
}

// TestAccountingUsesLogTimestampPrecision checks that live counters and
// ClickHouse logs attribute requests to the same side of a sub-millisecond reset.
func TestAccountingUsesLogTimestampPrecision(t *testing.T) {
	for _, tc := range []struct {
		name      string
		precision time.Duration
		first     int64
	}{
		{name: "clickhouse", precision: time.Millisecond, first: 0},
		{name: "default", first: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			f := newAccountingFixture(t)
			store := f.tracker.store.(*LocalGovernanceStore)
			store.logTimestampPrecision = tc.precision
			ms := time.Now().UTC().Truncate(time.Millisecond).Add(time.Millisecond)
			cutoff := ms.Add(700 * time.Microsecond)
			_, ok := store.ResetBudgetAt(ctx, "budget1", cutoff)
			require.True(t, ok)
			_, ok = store.ResetRateLimitAt(ctx, "rl1", &cutoff, &cutoff)
			require.True(t, ok)

			for i, startedAt := range []time.Time{ms.Add(800 * time.Microsecond), ms.Add(time.Millisecond), {}} {
				update := acctUpdate("", 0, true, 2, 3)
				update.RequestStartedAt = startedAt
				f.tracker.UpdateUsage(ctx, settleLimits(f.store, "sk-bf-acct", schemas.OpenAI, "gpt-4", update))
				want := tc.first + int64(i)
				require.Equal(t, 2*float64(want), f.cost())
				require.Equal(t, 3*want, f.tokens())
				require.Equal(t, want, f.requests())
			}
		})
	}
}

// TestInitAppliesLogTimestampPrecision checks that Init hands the configured log
// timestamp precision to the store it builds, which compares charges with resets at it.
func TestInitAppliesLogTimestampPrecision(t *testing.T) {
	h := newLiveHarness(t, &configstore.GovernanceConfig{}, nil)
	plugin, err := Init(t.Context(), &Config{LogTimestampPrecision: time.Millisecond}, NewMockLogger(), nil, h.live, nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, plugin.Cleanup()) })
	store, ok := plugin.store.(*LocalGovernanceStore)
	require.True(t, ok)
	require.Equal(t, time.Millisecond, store.logTimestampPrecision)
}

// TestInitFromStoreAppliesLogTimestampPrecision checks that InitFromStore hands the configured log
// timestamp precision to a store built outside it, as Init does for the store it builds.
func TestInitFromStoreAppliesLogTimestampPrecision(t *testing.T) {
	h := newLiveHarness(t, &configstore.GovernanceConfig{}, nil)
	store, err := NewLocalGovernanceStore(t.Context(), NewMockLogger(), nil, h.live, nil)
	require.NoError(t, err)
	plugin, err := InitFromStore(t.Context(), &Config{LogTimestampPrecision: time.Millisecond}, NewMockLogger(), store, nil, nil, nil, h.live)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, plugin.Cleanup()) })
	require.Equal(t, time.Millisecond, store.logTimestampPrecision)
}

// TestInitRefusesALiveStoreWithoutClientSettings checks that neither constructor builds the plugin, which
// reads the client settings on every request, on a live store holding none or on no live store.
func TestInitRefusesALiveStoreWithoutClientSettings(t *testing.T) {
	for want, live := range map[error]*livestore.Store{livestore.ErrNoClientSettings: livestoretest.New(t), livestore.ErrNoLiveStore: nil} {
		_, err := Init(t.Context(), nil, NewMockLogger(), nil, live, nil, nil)
		require.ErrorIs(t, err, want)
		_, err = InitFromStore(t.Context(), nil, NewMockLogger(), newStandaloneStore(t), nil, nil, nil, live)
		require.ErrorIs(t, err, want)
	}
}

// TestAccountingUsesRequestStartWhenChargeTriggersReset checks the lazy reset
// path, where a response is the first operation to observe an expired window.
func TestAccountingUsesRequestStartWhenChargeTriggersReset(t *testing.T) {
	ctx := context.Background()
	store := newStandaloneStore(t)
	anchor := time.Now().Add(-2 * time.Hour)
	budget := buildBudgetWithUsage("budget", 100, 12, "1h")
	budget.LastReset = anchor
	putBudget(t, store, budget.ID, budget)
	rate := buildRateLimit("rate", 100, 100)
	hour := "1h"
	rate.TokenResetDuration, rate.RequestResetDuration = &hour, &hour
	rate.TokenLastReset, rate.RequestLastReset = anchor, anchor
	rate.TokenCurrentUsage, rate.RequestCurrentUsage = 9, 8
	putRateLimit(t, store, rate.ID, rate)

	requestCtx := withUsageSettlement(ctx, anchor.Add(time.Minute), 0)
	require.NoError(t, store.BumpBudgetUsage(requestCtx, budget.ID, 2))
	require.NoError(t, store.BumpRateLimitUsage(requestCtx, rate.ID, 3, true, true))
	require.Zero(t, store.LoadBudget(ctx, budget.ID).CurrentUsage)
	got := store.LoadRateLimit(ctx, rate.ID)
	require.Zero(t, got.TokenCurrentUsage)
	require.Zero(t, got.RequestCurrentUsage)
}

func TestPostHookWorker_ErrorPathResolvesCustomAliasViaRoutingInfo(t *testing.T) {
	fixture := newAccountingFixture(t)
	plugin := &GovernancePlugin{
		ctx:          context.Background(),
		tracker:      fixture.tracker,
		modelCatalog: newOfflinePricingCatalog(t),
	}
	cancelled := &schemas.BifrostError{
		Error: &schemas.ErrorField{Type: new(schemas.RequestCancelled), Message: "request cancelled"},
		ExtraFields: schemas.BifrostErrorExtraFields{
			BilledUsage: &schemas.BifrostLLMUsage{PromptTokens: 120, CompletionTokens: 40, TotalTokens: 160},
		},
	}
	cancelled.PopulateRoutingInfo(schemas.RoutingInfo{
		Provider:         schemas.OpenAI,
		Model:            "my-gpt",
		ResolvedKeyAlias: &schemas.ResolvedKeyAlias{ModelID: "gpt-4o"},
	})

	settled := settleLimits(fixture.store, "sk-bf-acct", schemas.OpenAI, "my-gpt", &UsageUpdate{})
	plugin.postHookWorker(nil, cancelled, schemas.OpenAI, "my-gpt", schemas.ChatCompletionStreamRequest, "alias-cancel", "", time.Time{}, true, 0, 0, false, nil, settled.Budgets, settled.RateLimits, nil)

	want := float64(120)*2.5e-6 + float64(40)*1e-5
	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.InDelta(c, want, fixture.cost(), 1e-12)
		assert.Equal(c, int64(160), fixture.tokens())
	}, time.Second, 10*time.Millisecond)
}

// TestPostHookWorkerReadOfStoredRunChargesNoTokens: every read and cancel of a stored run repeats
// the run's full usage, and job accounting charges its tokens once, so a read that reports the run
// charges none. A create, and a read of a run nothing settles, are charged as before.
func TestPostHookWorkerReadOfStoredRunChargesNoTokens(t *testing.T) {
	usage := &schemas.ResponsesResponseUsage{InputTokens: 1000, OutputTokens: 100, TotalTokens: 1100}
	run := &schemas.BifrostPassthroughJob{ID: "v1_run", Status: "completed", Terminal: true}
	resp := func(job *schemas.BifrostPassthroughJob) *schemas.BifrostResponsesResponse {
		return &schemas.BifrostResponsesResponse{ID: schemas.Ptr("v1_run"), Usage: usage, ProviderJob: job}
	}
	stream := func(job *schemas.BifrostPassthroughJob) *schemas.BifrostResponse {
		return &schemas.BifrostResponse{ResponsesStreamResponse: &schemas.BifrostResponsesStreamResponse{Type: schemas.ResponsesStreamResponseTypeCompleted, Response: resp(job)}}
	}
	for name, tc := range map[string]struct {
		requestType schemas.RequestType
		result      *schemas.BifrostResponse
		want        int64
	}{
		"retrieve":         {schemas.ResponsesRetrieveRequest, &schemas.BifrostResponse{ResponsesResponse: resp(run)}, 0},
		"cancel":           {schemas.ResponsesCancelRequest, &schemas.BifrostResponse{ResponsesResponse: resp(run)}, 0},
		"replay":           {schemas.ResponsesRetrieveStreamRequest, stream(run), 0},
		"retrieve, no run": {schemas.ResponsesRetrieveRequest, &schemas.BifrostResponse{ResponsesResponse: resp(nil)}, 1100},
		"create":           {schemas.ResponsesRequest, &schemas.BifrostResponse{ResponsesResponse: resp(run)}, 1100},
	} {
		t.Run(name, func(t *testing.T) {
			fixture := newAccountingFixture(t)
			plugin := &GovernancePlugin{ctx: context.Background(), tracker: fixture.tracker}
			settled := settleLimits(fixture.store, "sk-bf-acct", schemas.Gemini, "gemini-3.8-flash", &UsageUpdate{})
			plugin.postHookWorker(tc.result, nil, schemas.Gemini, "gemini-3.8-flash", tc.requestType, "read-"+name, "", time.Time{}, true, 0, 0, false, nil, settled.Budgets, settled.RateLimits, nil)
			assert.EventuallyWithT(t, func(c *assert.CollectT) { assert.Equal(c, int64(1), fixture.requests()) }, time.Second, 10*time.Millisecond)
			assert.Equal(t, tc.want, fixture.tokens())
		})
	}
}

// cachedReadFixture wires one virtual key whose request is charged to two rate limits at once: the
// key's own limit (rl-net) and the limit on its openai provider config (rl-gross). A test opts either
// one out of cached read tokens, so a single request shows both counting policies side by side.
type cachedReadFixture struct {
	store   GovernanceStore
	tracker *UsageTracker
	plugin  *GovernancePlugin
}

// newCachedReadFixture builds the two-limit key. optOut is applied to rl-net before the store loads,
// so a test can mark it as leaving cached reads out; nil leaves both limits on today's default.
func newCachedReadFixture(t *testing.T, optOut func(*configstoreTables.TableRateLimit)) *cachedReadFixture {
	t.Helper()
	logger := NewMockLogger()

	net := buildRateLimit("rl-net", 1_000_000_000, 1_000_000)
	gross := buildRateLimit("rl-gross", 1_000_000_000, 1_000_000)
	if optOut != nil {
		optOut(net)
	}
	vk := buildVirtualKeyWithRateLimit("vk-cache", "sk-bf-cache", "Cache VK", net)
	vk.ProviderConfigs = []configstoreTables.TableVirtualKeyProviderConfig{
		buildProviderConfigWithRateLimit("openai", []string{"*"}, gross),
	}

	store, err := newTestGovernanceStore(t, logger, &configstore.GovernanceConfig{
		VirtualKeys: []configstoreTables.TableVirtualKey{*vk},
		RateLimits:  []configstoreTables.TableRateLimit{*net, *gross},
	}, nil, nil)
	require.NoError(t, err)

	resolver := budgetResolverForTest(t, store, nil, logger)
	tracker := NewUsageTracker(context.Background(), store, resolver, nil, logger)
	t.Cleanup(func() { _ = tracker.Cleanup() })
	return &cachedReadFixture{
		store:   store,
		tracker: tracker,
		plugin:  &GovernancePlugin{ctx: context.Background(), store: store, tracker: tracker},
	}
}

// limit returns the live counters of one rate limit.
func (f *cachedReadFixture) limit(id string) *configstoreTables.TableRateLimit {
	return f.store.GetGovernanceData(context.Background()).RateLimits[id]
}

// settle runs the post hook's accounting for one terminal result (or a billed error) the way a request
// on this key would, and waits until the default limit, which always charges the gross, has moved.
func (f *cachedReadFixture) settle(t *testing.T, requestType schemas.RequestType, requestID string, result *schemas.BifrostResponse, bifrostErr *schemas.BifrostError) {
	t.Helper()
	settled := settleLimits(f.store, "sk-bf-cache", schemas.OpenAI, "gpt-4o", &UsageUpdate{})
	require.ElementsMatch(t, []string{"rl-net", "rl-gross"}, limitIDs(settled.RateLimits), "the request is charged to both limits")
	before := f.limit("rl-gross").TokenCurrentUsage
	f.plugin.postHookWorker(result, bifrostErr, schemas.OpenAI, "gpt-4o", requestType, requestID, "", time.Time{}, true, 0, 0, false, nil, settled.Budgets, settled.RateLimits, nil)
	assert.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.Greater(c, f.limit("rl-gross").TokenCurrentUsage, before)
	}, time.Second, 10*time.Millisecond)
}

// limitIDs lists the IDs of the limits a request was settled against.
func limitIDs(limits []schemas.Limit) []string {
	ids := make([]string, 0, len(limits))
	for _, l := range limits {
		ids = append(ids, l.ID)
	}
	return ids
}

// excludeCachedReads marks a rate limit as leaving cached read tokens out of its token count.
func excludeCachedReads(t *testing.T) func(*configstoreTables.TableRateLimit) {
	t.Helper()
	return func(rl *configstoreTables.TableRateLimit) {
		rl.ExcludeCachedReadTokens = true
	}
}

// chatUsageWithCache is a chat result of 10000 prompt tokens, `read` of them read from the cache and
// `write` of them written to it, plus 200 completion tokens; TotalTokens is the gross 10200.
func chatUsageWithCache(read, write int) *schemas.BifrostResponse {
	usage := &schemas.BifrostLLMUsage{PromptTokens: 10000, CompletionTokens: 200, TotalTokens: 10200}
	if read != 0 || write != 0 {
		usage.PromptTokensDetails = &schemas.ChatPromptTokensDetails{CachedReadTokens: read, CachedWriteTokens: write}
	}
	return &schemas.BifrostResponse{ChatResponse: &schemas.BifrostChatResponse{
		Model: "gpt-4o",
		Usage: usage,
		ExtraFields: schemas.BifrostResponseExtraFields{
			RequestType: schemas.ChatCompletionRequest, Provider: schemas.OpenAI, OriginalModelRequested: "gpt-4o",
		},
	}}
}

// responsesUsageWithCache is the responses-shaped usage of the same request as chatUsageWithCache.
func responsesUsageWithCache(read int) *schemas.ResponsesResponseUsage {
	return &schemas.ResponsesResponseUsage{
		InputTokens:        10000,
		InputTokensDetails: &schemas.ResponsesResponseInputTokens{CachedReadTokens: read},
		OutputTokens:       200,
		TotalTokens:        10200,
	}
}

// TestCachedReadTokensCountTowardRateLimitsByDefault pins the default: a rate limit that says nothing
// about cached reads charges the response's total tokens, cached reads included, on every result shape
// the post hook reads usage from.
func TestCachedReadTokensCountTowardRateLimitsByDefault(t *testing.T) {
	for name, tc := range cachedReadResultCases() {
		t.Run(name, func(t *testing.T) {
			f := newCachedReadFixture(t, nil)
			f.settle(t, tc.requestType, "default-"+name, tc.result, tc.err)
			assert.Equal(t, int64(10200), f.limit("rl-net").TokenCurrentUsage, "cached reads count by default")
			assert.Equal(t, int64(10200), f.limit("rl-gross").TokenCurrentUsage)
			assert.Equal(t, f.limit("rl-gross").RequestCurrentUsage, f.limit("rl-net").RequestCurrentUsage)
		})
	}
}

// cachedReadResultCase is one shape of terminal usage the post hook charges: 10200 gross tokens of
// which 9000 were read from the cache.
type cachedReadResultCase struct {
	requestType schemas.RequestType
	result      *schemas.BifrostResponse
	err         *schemas.BifrostError
}

// cachedReadResultCases lists every result shape a cache-bearing usage reaches the post hook in: chat,
// responses, the terminal responses stream chunk, passthrough usage and usage billed on an error.
func cachedReadResultCases() map[string]cachedReadResultCase {
	return map[string]cachedReadResultCase{
		"chat": {requestType: schemas.ChatCompletionRequest, result: chatUsageWithCache(9000, 0)},
		"responses": {requestType: schemas.ResponsesRequest, result: &schemas.BifrostResponse{
			ResponsesResponse: &schemas.BifrostResponsesResponse{Usage: responsesUsageWithCache(9000)},
		}},
		"responses stream terminal chunk": {requestType: schemas.ResponsesStreamRequest, result: &schemas.BifrostResponse{
			ResponsesStreamResponse: &schemas.BifrostResponsesStreamResponse{
				Type:     schemas.ResponsesStreamResponseTypeCompleted,
				Response: &schemas.BifrostResponsesResponse{Usage: responsesUsageWithCache(9000)},
			},
		}},
		"passthrough": {requestType: schemas.PassthroughRequest, result: &schemas.BifrostResponse{
			PassthroughResponse: &schemas.BifrostPassthroughResponse{
				StatusCode: 200,
				PassthroughUsage: &schemas.BifrostPassthroughUsage{
					LLMUsage: chatUsageWithCache(9000, 0).ChatResponse.Usage,
				},
			},
		}},
		"billed usage on error": {requestType: schemas.ChatCompletionStreamRequest, err: &schemas.BifrostError{
			Error:       &schemas.ErrorField{Type: new(schemas.RequestCancelled), Message: "request cancelled"},
			ExtraFields: schemas.BifrostErrorExtraFields{BilledUsage: chatUsageWithCache(9000, 0).ChatResponse.Usage},
		}},
	}
}

// TestRateLimitThatExcludesCachedReadsChargesNetTokens: one request charged to a limit that leaves
// cached reads out and to one that does not. The first takes gross minus reads, the second the gross,
// and both count the request, on every result shape the post hook reads usage from.
func TestRateLimitThatExcludesCachedReadsChargesNetTokens(t *testing.T) {
	for name, tc := range cachedReadResultCases() {
		t.Run(name, func(t *testing.T) {
			f := newCachedReadFixture(t, excludeCachedReads(t))
			f.settle(t, tc.requestType, "net-"+name, tc.result, tc.err)
			assert.Equal(t, int64(1200), f.limit("rl-net").TokenCurrentUsage, "the opted-in limit charges gross minus cached reads")
			assert.Equal(t, int64(10200), f.limit("rl-gross").TokenCurrentUsage, "the default limit still charges the gross")
			assert.Equal(t, f.limit("rl-gross").RequestCurrentUsage, f.limit("rl-net").RequestCurrentUsage, "both limits count the request the same way")
		})
	}
}

// TestRateLimitThatExcludesCachedReadsBoundsTheReadCount: a missing read detail charges the gross,
// reads above the gross charge nothing, negative reads charge the gross, and a fully cached call charges
// no tokens but still counts as a request. The default limit charges the gross every time.
func TestRateLimitThatExcludesCachedReadsBoundsTheReadCount(t *testing.T) {
	for name, tc := range map[string]struct {
		read    int
		wantNet int64
	}{
		"no read detail":        {read: 0, wantNet: 10200},
		"reads above gross":     {read: 20000, wantNet: 0},
		"negative reads":        {read: -500, wantNet: 10200},
		"every token is a read": {read: 10200, wantNet: 0},
	} {
		t.Run(name, func(t *testing.T) {
			f := newCachedReadFixture(t, excludeCachedReads(t))
			f.settle(t, schemas.ChatCompletionRequest, "bounds-"+name, chatUsageWithCache(tc.read, 0), nil)
			assert.Equal(t, tc.wantNet, f.limit("rl-net").TokenCurrentUsage)
			assert.Equal(t, int64(10200), f.limit("rl-gross").TokenCurrentUsage)
			assert.Equal(t, int64(1), f.limit("rl-net").RequestCurrentUsage, "the call still counts as a request")
			assert.Equal(t, int64(1), f.limit("rl-gross").RequestCurrentUsage)
		})
	}
}

// TestRateLimitThatExcludesCachedReadsStillCountsCacheWrites: tokens written to the cache count toward
// every limit; only the reads are left out.
func TestRateLimitThatExcludesCachedReadsStillCountsCacheWrites(t *testing.T) {
	f := newCachedReadFixture(t, excludeCachedReads(t))
	result := chatUsageWithCache(6000, 3000)
	result.ChatResponse.Usage.PromptTokensDetails.CachedWriteTokenDetails = &schemas.ChatCachedWriteTokenDetails{
		CachedWriteTokens5m: 1000, CachedWriteTokens1h: 2000,
	}
	f.settle(t, schemas.ChatCompletionRequest, "writes", result, nil)
	assert.Equal(t, int64(4200), f.limit("rl-net").TokenCurrentUsage, "gross minus the 6000 reads; the 3000 writes stay counted")
	assert.Equal(t, int64(10200), f.limit("rl-gross").TokenCurrentUsage)
}

// TestReportUsageChargesModelScopedRateLimitsTheirModelsTokens pins how a settled job charges rate
// limits today: the aggregate limits take the job's total, and each model-scoped limit takes its own
// model's tokens, cached reads included.
func TestReportUsageChargesModelScopedRateLimitsTheirModelsTokens(t *testing.T) {
	f := newJobCachedReadFixture(t, nil)
	require.NoError(t, f.plugin.ReportUsage(context.Background(), f.report(nil)))

	assert.Equal(t, int64(1000), f.limit("agg-net").TokenCurrentUsage)
	assert.Equal(t, int64(1000), f.limit("agg-gross").TokenCurrentUsage)
	assert.Equal(t, int64(300), f.limit("m5-rl").TokenCurrentUsage, "gpt-5 takes its own share")
	assert.Equal(t, int64(700), f.limit("m4o-rl").TokenCurrentUsage, "gpt-4o takes its own share")
	for _, id := range []string{"agg-net", "agg-gross", "m5-rl", "m4o-rl"} {
		assert.Equal(t, int64(1), f.limit(id).RequestCurrentUsage, id)
	}
}

// TestReportUsageLeavesEachModelsOwnCachedReadsOut: a settled job whose aggregate carries cached
// reads charges each opted-in limit its own net. A model with no reads keeps its whole share on its
// model-scoped limit (the aggregate's reads never reach it), a model with reads is charged its own
// net, and the aggregate limits take net and gross by their policy.
func TestReportUsageLeavesEachModelsOwnCachedReadsOut(t *testing.T) {
	f := newJobCachedReadFixture(t, excludeCachedReads(t))
	require.NoError(t, f.plugin.ReportUsage(context.Background(), f.report(func(r *jobaccounting.UsageReport) {
		r.CachedReadTokens = 600
		r.ModelUsage[1].CachedReadTokens = 600
	})))

	assert.Equal(t, int64(400), f.limit("agg-net").TokenCurrentUsage, "aggregate net: 1000 minus 600 reads")
	assert.Equal(t, int64(1000), f.limit("agg-gross").TokenCurrentUsage, "the default aggregate limit charges the gross")
	assert.Equal(t, int64(300), f.limit("m5-rl").TokenCurrentUsage, "gpt-5 read nothing from the cache, so its limit takes its whole share")
	assert.Equal(t, int64(100), f.limit("m4o-rl").TokenCurrentUsage, "gpt-4o's limit takes 700 minus its own 600 reads")
	for _, id := range []string{"agg-net", "agg-gross", "m5-rl", "m4o-rl"} {
		assert.Equal(t, int64(1), f.limit(id).RequestCurrentUsage, id)
	}
}

// jobCachedReadFixture holds a key with model-scoped rate limits for gpt-5 (m5-rl) and gpt-4o (m4o-rl),
// plus two aggregate limits a settled job names directly (agg-net and agg-gross).
type jobCachedReadFixture struct {
	store  GovernanceStore
	plugin *GovernancePlugin
}

// newJobCachedReadFixture builds the job fixture; optOut is applied to agg-net, m5-rl and m4o-rl, and
// agg-gross always keeps the default.
func newJobCachedReadFixture(t *testing.T, optOut func(*configstoreTables.TableRateLimit)) *jobCachedReadFixture {
	t.Helper()
	logger := NewMockLogger()
	providerName := "openai"
	vkID := "vk-jobs"

	aggNet := buildRateLimit("agg-net", 1_000_000_000, 1_000_000)
	aggGross := buildRateLimit("agg-gross", 1_000_000_000, 1_000_000)
	m5 := buildRateLimit("m5-rl", 1_000_000_000, 1_000_000)
	m4o := buildRateLimit("m4o-rl", 1_000_000_000, 1_000_000)
	if optOut != nil {
		for _, rl := range []*configstoreTables.TableRateLimit{aggNet, m5, m4o} {
			optOut(rl)
		}
	}
	vk := buildVirtualKeyWithRateLimit(vkID, "sk-bf-jobs", "Jobs VK", aggNet)
	vk.ProviderConfigs = []configstoreTables.TableVirtualKeyProviderConfig{
		buildProviderConfigWithRateLimit("openai", []string{"*"}, aggGross),
	}
	mc5 := buildVKScopedModelConfig("mc-gpt5", "gpt-5", &providerName, vkID, nil, m5)
	mc4o := buildVKScopedModelConfig("mc-gpt4o", "gpt-4o", &providerName, vkID, nil, m4o)

	store, err := newTestGovernanceStore(t, logger, &configstore.GovernanceConfig{
		VirtualKeys:  []configstoreTables.TableVirtualKey{*vk},
		ModelConfigs: []configstoreTables.TableModelConfig{*mc5, *mc4o},
		RateLimits:   []configstoreTables.TableRateLimit{*aggNet, *aggGross, *m5, *m4o},
	}, nil, nil)
	require.NoError(t, err)

	resolver := budgetResolverForTest(t, store, nil, logger)
	tracker := NewUsageTracker(context.Background(), store, resolver, nil, logger)
	t.Cleanup(func() { _ = tracker.Cleanup() })
	return &jobCachedReadFixture{store: store, plugin: &GovernancePlugin{ctx: context.Background(), store: store, tracker: tracker}}
}

// limit returns the live counters of one rate limit.
func (f *jobCachedReadFixture) limit(id string) *configstoreTables.TableRateLimit {
	return f.store.GetGovernanceData(context.Background()).RateLimits[id]
}

// report is a settled job of 1000 tokens across gpt-5 (300) and gpt-4o (700), naming the aggregate
// limits; edit adjusts it before it is returned.
func (f *jobCachedReadFixture) report(edit func(*jobaccounting.UsageReport)) jobaccounting.UsageReport {
	r := jobaccounting.UsageReport{
		RequestID:    "batch-cost:openai:cached-reads",
		Provider:     schemas.OpenAI,
		Cost:         1,
		TokensUsed:   1000,
		RateLimitIDs: []string{"agg-net", "agg-gross"},
		VirtualKeyID: "vk-jobs",
		ModelUsage: []jobaccounting.ModelUsage{
			{Model: "gpt-5", Cost: 0.3, TokensUsed: 300},
			{Model: "gpt-4o", Cost: 0.7, TokensUsed: 700},
		},
	}
	if edit != nil {
		edit(&r)
	}
	return r
}

// cachedReadBudgetFixture is a virtual key with a budget, a token and request limit of its own
// (rl-key) and a request-only limit on its openai provider config (rl-requests), both set to leave
// cached reads out.
type cachedReadBudgetFixture struct {
	store   *LocalGovernanceStore
	tracker *UsageTracker
}

// newCachedReadBudgetFixture builds the key and a tracker charging it.
func newCachedReadBudgetFixture(t *testing.T) *cachedReadBudgetFixture {
	t.Helper()
	logger := NewMockLogger()
	budget := buildBudget("budget-cache", 1_000_000, "1h")
	keyLimit := buildRateLimit("rl-key", 1_000_000_000, 1_000_000)
	hour := "1h"
	requestsOnly := &configstoreTables.TableRateLimit{
		ID: "rl-requests", RequestMaxLimit: ptrInt64(1_000_000), RequestResetDuration: &hour, RequestLastReset: time.Now(),
	}
	keyLimit.ExcludeCachedReadTokens = true
	requestsOnly.ExcludeCachedReadTokens = true
	vk := buildVirtualKeyWithBudget("vk-cache-budget", "sk-bf-cache-budget", "Cache budget VK", budget)
	vk.RateLimit, vk.RateLimitID = keyLimit, &keyLimit.ID
	vk.ProviderConfigs = []configstoreTables.TableVirtualKeyProviderConfig{
		buildProviderConfigWithRateLimit("openai", []string{"*"}, requestsOnly),
	}
	store, err := newTestGovernanceStore(t, logger, &configstore.GovernanceConfig{
		VirtualKeys: []configstoreTables.TableVirtualKey{*vk},
		Budgets:     []configstoreTables.TableBudget{*budget},
		RateLimits:  []configstoreTables.TableRateLimit{*keyLimit, *requestsOnly},
	}, nil, nil)
	require.NoError(t, err)
	tracker := NewUsageTracker(context.Background(), store, budgetResolverForTest(t, store, nil, logger), nil, logger)
	t.Cleanup(func() { _ = tracker.Cleanup() })
	return &cachedReadBudgetFixture{store: store, tracker: tracker}
}

// charge settles one successful request on the key: cost dollars and 10200 tokens, reads of them
// served from the prompt cache, attributed to a request that started at startedAt.
func (f *cachedReadBudgetFixture) charge(t *testing.T, id string, startedAt time.Time, cost float64, reads int64) {
	t.Helper()
	update := &UsageUpdate{
		RequestID: id, RequestStartedAt: startedAt, Success: true, HasUsageData: true, Cost: cost, TokensUsed: 10200,
		CachedReadTokens: reads,
	}
	f.tracker.UpdateUsage(context.Background(), settleLimits(f.store, "sk-bf-cache-budget", schemas.OpenAI, "gpt-4o", update))
}

// TestCachedReadOptOutLeavesBudgetsAndRequestCountsAsTheyWere pins what leaving cached reads out
// of a rate limit must not change: the budget is charged the request's full cost, every limit counts
// each request once, and a request-only limit stays without a token cap. The key's own limit is
// charged net, which shows the setting is on while the budget and request counts stay whole.
func TestCachedReadOptOutLeavesBudgetsAndRequestCountsAsTheyWere(t *testing.T) {
	ctx := context.Background()
	f := newCachedReadBudgetFixture(t)
	f.charge(t, "first", time.Time{}, 1.5, 9000)
	f.charge(t, "second", time.Time{}, 0.5, 9000)

	assert.InDelta(t, 2.0, f.store.LoadBudget(ctx, "budget-cache").CurrentUsage, 1e-9, "the budget takes the full cost")
	key := f.store.LoadRateLimit(ctx, "rl-key")
	require.True(t, key.ExcludeCachedReadTokens, "the key's limit leaves cached reads out")
	assert.Equal(t, int64(2400), key.TokenCurrentUsage, "the key's limit takes 10200 minus 9000 reads, twice")
	assert.Equal(t, int64(2), key.RequestCurrentUsage)
	requests := f.store.LoadRateLimit(ctx, "rl-requests")
	assert.Equal(t, int64(2), requests.RequestCurrentUsage, "a request-only limit counts each request")
	assert.Nil(t, requests.TokenMaxLimit, "a request-only limit gains no token cap")
}

// TestUsageResetBeforeAChargeKeepsTheChargeOutOfALimitThatLeavesCachedReadsOut pins how a reset that
// lands while a request is in flight works on such a limit: a request that started before the reset
// adds neither tokens nor a request, one that starts at the reset is counted, and reads stay out of
// what the limit takes after the reset.
func TestUsageResetBeforeAChargeKeepsTheChargeOutOfALimitThatLeavesCachedReadsOut(t *testing.T) {
	ctx := context.Background()
	f := newCachedReadBudgetFixture(t)
	cutoff := time.Now().UTC()
	_, ok := f.store.ResetRateLimitAt(ctx, "rl-key", &cutoff, &cutoff)
	require.True(t, ok)

	f.charge(t, "started-before", cutoff.Add(-time.Second), 0, 9000)
	key := f.store.LoadRateLimit(ctx, "rl-key")
	assert.Zero(t, key.TokenCurrentUsage, "a request from before the reset adds no tokens")
	assert.Zero(t, key.RequestCurrentUsage, "and no request")

	f.charge(t, "started-at", cutoff, 0, 0)
	key = f.store.LoadRateLimit(ctx, "rl-key")
	assert.Equal(t, int64(10200), key.TokenCurrentUsage, "a request with no reads is charged its total")
	assert.Equal(t, int64(1), key.RequestCurrentUsage)

	f.charge(t, "started-after", cutoff.Add(time.Second), 0, 9000)
	key = f.store.LoadRateLimit(ctx, "rl-key")
	assert.Equal(t, int64(11400), key.TokenCurrentUsage, "a request after the reset adds its total minus its reads")
	assert.Equal(t, int64(2), key.RequestCurrentUsage)
}

// TestBumpRateLimitUsageByTakesCarriedDeltasAsGiven pins how usage carried from elsewhere is folded
// into a limit that leaves cached reads out: the token and request deltas, negative ones included, are
// added exactly as given.
func TestBumpRateLimitUsageByTakesCarriedDeltasAsGiven(t *testing.T) {
	ctx := context.Background()
	store := newStandaloneStore(t)
	rl := buildRateLimit("rl-carried", 1_000_000_000, 1_000_000)
	rl.ExcludeCachedReadTokens = true
	putRateLimit(t, store, rl.ID, rl)

	require.NoError(t, store.BumpRateLimitUsageBy(ctx, rl.ID, 9420, 1))
	got := store.LoadRateLimit(ctx, rl.ID)
	require.True(t, got.ExcludeCachedReadTokens, "the limit leaves cached reads out")
	assert.Equal(t, int64(9420), got.TokenCurrentUsage, "carried tokens are not reduced by any cached read count")
	assert.Equal(t, int64(1), got.RequestCurrentUsage)

	require.NoError(t, store.BumpRateLimitUsageBy(ctx, rl.ID, -420, 0))
	assert.Equal(t, int64(9000), store.LoadRateLimit(ctx, rl.ID).TokenCurrentUsage, "a negative delta is taken as given too")
}

// TestBumpUsageByFloorsAtZero pins the carry primitives a session move relies on: a negative delta
// larger than the usage leaves zero, never a negative counter, on budgets and on both rate limit
// counters.
func TestBumpUsageByFloorsAtZero(t *testing.T) {
	ctx := context.Background()
	store := newStandaloneStore(t)
	rl := buildRateLimit("rl-floor", 1_000_000, 1_000)
	putRateLimit(t, store, rl.ID, rl)

	require.NoError(t, store.BumpRateLimitUsageBy(ctx, rl.ID, 10, 2))
	require.NoError(t, store.BumpRateLimitUsageBy(ctx, rl.ID, -100, -100))
	got := store.LoadRateLimit(ctx, rl.ID)
	assert.Equal(t, int64(0), got.TokenCurrentUsage, "token usage floors at zero")
	assert.Equal(t, int64(0), got.RequestCurrentUsage, "request usage floors at zero")
}

// TestUsageSettlementKeepsTheRequestStartForResetChecks pins what the settlement value hands the
// reset check: the start instant to the nanosecond whatever its location, the zero time as no start,
// the same instant after truncation to the log timestamp precision, and the same answer from
// countsAfterUsageReset for a start before, at and after the reset.
func TestUsageSettlementKeepsTheRequestStartForResetChecks(t *testing.T) {
	zone := time.FixedZone("UTC+5:30", 5*3600+1800)
	started := time.Date(2026, 3, 1, 10, 0, 0, 123456789, zone)
	got := usageSettlementOf(withUsageSettlement(context.Background(), started, 0)).startedAt()
	assert.True(t, got.Equal(started), "the start instant survives: got %v want %v", got, started)
	assert.Equal(t, started.UnixNano(), got.UnixNano())

	assert.True(t, usageSettlementOf(withUsageSettlement(context.Background(), time.Time{}, 0)).startedAt().IsZero(), "no start time stays none")
	assert.True(t, usageSettlementOf(withUsageSettlement(context.Background(), time.Time{}, 9000)).startedAt().IsZero(), "a read count alone carries no start time")
	assert.True(t, usageSettlementOf(context.Background()).startedAt().IsZero(), "a context without a settlement has no start time")

	for _, precision := range []time.Duration{0, time.Microsecond, time.Millisecond, time.Second} {
		assert.Equal(t, started.Truncate(precision).UnixNano(), got.Truncate(precision).UnixNano(), "truncated to %v", precision)
	}

	reset := started.Truncate(time.Millisecond).UnixNano()
	for name, tc := range map[string]struct {
		start time.Time
		want  bool
	}{
		"before the reset": {started.Add(-time.Millisecond), false},
		"at the reset":     {started.Truncate(time.Millisecond), true},
		"after the reset":  {started.Add(time.Millisecond), true},
		"no start time":    {time.Time{}, true},
	} {
		carried := usageSettlementOf(withUsageSettlement(context.Background(), tc.start, 0)).startedAt().Truncate(time.Millisecond)
		assert.Equal(t, tc.want, countsAfterUsageReset(carried, reset), name)
		assert.Equal(t, countsAfterUsageReset(tc.start.Truncate(time.Millisecond), reset), countsAfterUsageReset(carried, reset), "%s: same answer as the start itself", name)
	}
}

// benchRateLimit is a rate limit with caps and windows no benchmark run reaches, so every charge is
// a plain add with no reset; exclude sets whether it leaves cached reads out.
func benchRateLimit(id string, exclude bool) *configstoreTables.TableRateLimit {
	rl := buildRateLimit(id, 1<<60, 1<<60)
	window := "1h"
	rl.TokenResetDuration, rl.RequestResetDuration = &window, &window
	rl.ExcludeCachedReadTokens = exclude
	return rl
}

// newBenchChargeStore loads a store holding the given rate limits behind one virtual key.
func newBenchChargeStore(b *testing.B, limits ...*configstoreTables.TableRateLimit) *LocalGovernanceStore {
	b.Helper()
	rows := make([]configstoreTables.TableRateLimit, 0, len(limits))
	for _, rl := range limits {
		rows = append(rows, *rl)
	}
	store, err := newTestGovernanceStore(b, NewMockLogger(), &configstore.GovernanceConfig{RateLimits: rows}, nil, nil)
	require.NoError(b, err)
	return store
}

// benchLimits names rate limits as the list a request is charged to.
func benchLimits(ids ...string) []schemas.Limit {
	limits := make([]schemas.Limit, 0, len(ids))
	for _, id := range ids {
		limits = append(limits, schemas.Limit{ID: id})
	}
	return limits
}

// BenchmarkChargeRateLimits measures one request's rate limit charge: no limits, one limit that
// counts cached reads, one that leaves them out, one that leaves them out of a usage with no read
// detail, four limits of mixed policy, and parallel charges to one hot limit.
func BenchmarkChargeRateLimits(b *testing.B) {
	started := time.Now()
	withReads := withUsageSettlement(context.Background(), started, 9000)
	noReads := withUsageSettlement(context.Background(), started, 0)
	for _, bc := range []struct {
		name   string
		ctx    context.Context
		limits []*configstoreTables.TableRateLimit
	}{
		{name: "no limits", ctx: withReads},
		{name: "flag off", ctx: withReads, limits: []*configstoreTables.TableRateLimit{benchRateLimit("rl", false)}},
		{name: "flag on", ctx: withReads, limits: []*configstoreTables.TableRateLimit{benchRateLimit("rl", true)}},
		{name: "flag on without read detail", ctx: noReads, limits: []*configstoreTables.TableRateLimit{benchRateLimit("rl", true)}},
		{name: "mixed policies", ctx: withReads, limits: []*configstoreTables.TableRateLimit{
			benchRateLimit("rl-a", true), benchRateLimit("rl-b", false), benchRateLimit("rl-c", true), benchRateLimit("rl-d", false),
		}},
	} {
		b.Run(bc.name, func(b *testing.B) {
			store := newBenchChargeStore(b, bc.limits...)
			ids := make([]string, 0, len(bc.limits))
			for _, rl := range bc.limits {
				ids = append(ids, rl.ID)
			}
			limits := benchLimits(ids...)
			b.ReportAllocs()
			for b.Loop() {
				if err := store.ChargeRateLimits(bc.ctx, limits, 10200, true, true); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
	b.Run("parallel hot limit", func(b *testing.B) {
		store := newBenchChargeStore(b, benchRateLimit("rl", true))
		limits := benchLimits("rl")
		b.ReportAllocs()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				if err := store.ChargeRateLimits(withReads, limits, 10200, true, true); err != nil {
					b.Error(err)
					return
				}
			}
		})
	})
}

// BenchmarkPostHookWorkerCachedReads measures the post hook's accounting of one chat result whose
// usage is mostly cached reads, charged to a key's limit that counts them and to one that does not.
func BenchmarkPostHookWorkerCachedReads(b *testing.B) {
	for _, exclude := range []bool{false, true} {
		name := "flag off"
		if exclude {
			name = "flag on"
		}
		b.Run(name, func(b *testing.B) {
			logger := NewMockLogger()
			net := benchRateLimit("rl-net", exclude)
			gross := benchRateLimit("rl-gross", false)
			vk := buildVirtualKeyWithRateLimit("vk-bench", "sk-bf-bench", "Bench VK", net)
			vk.ProviderConfigs = []configstoreTables.TableVirtualKeyProviderConfig{
				buildProviderConfigWithRateLimit("openai", []string{"*"}, gross),
			}
			store, err := newTestGovernanceStore(b, logger, &configstore.GovernanceConfig{
				VirtualKeys: []configstoreTables.TableVirtualKey{*vk},
				RateLimits:  []configstoreTables.TableRateLimit{*net, *gross},
			}, nil, nil)
			require.NoError(b, err)
			resolver := budgetResolverForTest(b, store, nil, logger)
			tracker := NewUsageTracker(context.Background(), store, resolver, nil, logger)
			b.Cleanup(func() { _ = tracker.Cleanup() })
			plugin := &GovernancePlugin{ctx: context.Background(), store: store, tracker: tracker}
			settled := settleLimits(store, "sk-bf-bench", schemas.OpenAI, "gpt-4o", &UsageUpdate{})
			result := chatUsageWithCache(9000, 0)
			started := time.Now()
			b.ReportAllocs()
			for b.Loop() {
				// An empty request ID is never deduplicated, so every iteration charges.
				plugin.postHookWorker(result, nil, schemas.OpenAI, "gpt-4o", schemas.ChatCompletionRequest, "", "", started, true, 0, 0, false, nil, settled.Budgets, settled.RateLimits, nil)
			}
		})
	}
}
