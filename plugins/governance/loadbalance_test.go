package governance

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/grant"
	"github.com/maximhq/bifrost/framework/modelcatalog"
	"github.com/maximhq/bifrost/framework/modelcatalog/datasheet"
	"github.com/maximhq/bifrost/framework/modelcatalog/datasheet/datasheettest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newLoadBalanceTestPlugin builds a plugin over a store holding vk, with a resolver and no transport dependencies.
func newLoadBalanceTestPlugin(t *testing.T, vk *configstoreTables.TableVirtualKey) *GovernancePlugin {
	t.Helper()
	logger := NewMockLogger()
	store, err := newTestGovernanceStore(t, logger, &configstore.GovernanceConfig{
		VirtualKeys: []configstoreTables.TableVirtualKey{*vk},
	}, nil, nil)
	require.NoError(t, err)
	return &GovernancePlugin{
		logger:   logger,
		store:    store,
		live:     store.live,
		resolver: budgetResolverForTest(t, store, nil, logger),
	}
}

// loadBalance runs LoadBalanceProvider over a model string the way the routing plugin does for
// large-payload requests, and returns the resolved model (provider-prefixed when a provider
// was selected, plain model otherwise).
func loadBalance(t *testing.T, p *GovernancePlugin, ctx *schemas.BifrostContext, modelIn string) (string, error) {
	t.Helper()
	providerIn, parsedModel := schemas.ParseModelString(modelIn, "")
	req := &schemas.BifrostRequest{
		RequestType: schemas.ChatCompletionRequest,
		ChatRequest: &schemas.BifrostChatRequest{Provider: providerIn, Model: parsedModel},
	}
	if err := p.LoadBalanceProvider(ctx, req); err != nil {
		return modelIn, err
	}
	provider, model, _ := req.GetRequestFields()
	if provider != "" {
		return string(provider) + "/" + model, nil
	}
	return model, nil
}

// TestLoadBalanceProvider_ExplicitProviderPrefixSkipsLoadBalancing covers the
// large-payload path, where metadata.Model arrives provider-prefixed and unparsed, and
// the explicit prefix must win over VK load balancing even when multiple weighted
// providers allow the model.
func TestLoadBalanceProvider_ExplicitProviderPrefixSkipsLoadBalancing(t *testing.T) {
	vk := buildVirtualKeyWithProviders("vk1", "sk-bf-lb", "LB VK", []configstoreTables.TableVirtualKeyProviderConfig{
		buildProviderConfig("openai", []string{"*"}),
		buildProviderConfig("anthropic", []string{"*"}),
	})
	p := newLoadBalanceTestPlugin(t, vk)

	for range 20 {
		ctx := presentCtx("sk-bf-lb")
		got, err := loadBalance(t, p, ctx, "openai/gpt-4o")
		require.NoError(t, err)
		assert.Equal(t, "openai/gpt-4o", got)
	}
}

// TestLoadBalanceProvider_UnprefixedModelLoadBalances verifies that a bare model
// string still goes through VK load balancing and comes back provider-prefixed.
func TestLoadBalanceProvider_UnprefixedModelLoadBalances(t *testing.T) {
	vk := buildVirtualKeyWithProviders("vk1", "sk-bf-lb", "LB VK", []configstoreTables.TableVirtualKeyProviderConfig{
		buildProviderConfig("openai", []string{"*"}),
	})
	p := newLoadBalanceTestPlugin(t, vk)
	ctx := presentCtx("sk-bf-lb")

	got, err := loadBalance(t, p, ctx, "gpt-4o")
	require.NoError(t, err)
	assert.Equal(t, "openai/gpt-4o", got)
}

// TestLoadBalanceProvider_KeyAliasIsNotRefined covers a virtual key that load balances a bare
// key alias onto Databricks. The alias must reach key selection under its own name, or alias
// resolution misses and the refined "system.ai.<alias>" is sent upstream as a model.
func TestLoadBalanceProvider_KeyAliasIsNotRefined(t *testing.T) {
	vk := buildVirtualKeyWithProviders("vk1", "sk-bf-lb", "LB VK", []configstoreTables.TableVirtualKeyProviderConfig{
		buildProviderConfig("databricks", []string{"*"}),
	})
	p := newLoadBalanceTestPlugin(t, vk)
	mc := catalogForTest(t, nil)
	mc.SetKeyConfigForProvider(schemas.Databricks, []schemas.Key{{
		ID:      "dbx-key",
		Models:  schemas.WhiteList{"*"},
		Aliases: schemas.KeyAliases{"my-alias": {ModelID: "my-provisioned-endpoint"}},
	}})
	p.modelCatalog = mc

	got, err := loadBalance(t, p, presentCtx("sk-bf-lb"), "my-alias")
	require.NoError(t, err)
	assert.Equal(t, "databricks/my-alias", got)

	got, err = loadBalance(t, p, presentCtx("sk-bf-lb"), "gpt-5.5")
	require.NoError(t, err)
	assert.Equal(t, "databricks/system.ai.gpt-5.5", got)
}

// TestLoadBalanceProvider_UnknownPrefixIsTreatedAsModelNamespace verifies that a
// "/" prefix that is not a known provider (e.g. a HuggingFace-style namespace) is
// kept as part of the model name and load balancing still applies.
func TestLoadBalanceProvider_UnknownPrefixIsTreatedAsModelNamespace(t *testing.T) {
	vk := buildVirtualKeyWithProviders("vk1", "sk-bf-lb", "LB VK", []configstoreTables.TableVirtualKeyProviderConfig{
		buildProviderConfig("groq", []string{"*"}),
	})
	p := newLoadBalanceTestPlugin(t, vk)
	ctx := presentCtx("sk-bf-lb")

	got, err := loadBalance(t, p, ctx, "meta-llama/llama-3.1-8b-instant")
	require.NoError(t, err)
	assert.Equal(t, "groq/meta-llama/llama-3.1-8b-instant", got)
}

// ---------------------------------------------------------------------------
// what load balancing takes from the request's access
// ---------------------------------------------------------------------------

// newLoadBalanceTestPluginWithStore builds a load-balancing plugin over a store that composes
// further permits onto every request, standing in for a deployment that resolves permit holders
// beyond the presented key.
func newLoadBalanceTestPluginWithStore(t *testing.T, vk *configstoreTables.TableVirtualKey, wrap *permitStore) *GovernancePlugin {
	t.Helper()
	logger := NewMockLogger()
	local, err := newTestGovernanceStore(t, logger, &configstore.GovernanceConfig{
		VirtualKeys: []configstoreTables.TableVirtualKey{*vk},
	}, nil, &liveFixture{})
	require.NoError(t, err)
	wrap.GovernanceStore = local
	return &GovernancePlugin{
		logger:   logger,
		store:    wrap,
		live:     local.live,
		resolver: budgetResolverForTest(t, wrap, nil, logger),
	}
}

func lbCtx() *schemas.BifrostContext {
	ctx := presentCtx("sk-bf-lb")
	return ctx
}

// A provider the request holds only through a composed permit is a candidate, and carries that
// permit's weight: the whole point of composing permits onto a request rather than beside it.
func TestLoadBalanceProvider_ComposedProviderParticipates(t *testing.T) {
	vk := buildVirtualKeyWithProviders("vk1", "sk-bf-lb", "LB VK", nil)
	contributed := grant.NewPermit("other", "o1", "Pool", true, false, []schemas.ProviderPermit{{
		Provider:      "groq",
		AllowedModels: []string{"*"},
		KeyIDs:        []string{"key-shared"},
		Weight:        schemas.Ptr(2.0),
	}}, nil)
	p := newLoadBalanceTestPluginWithStore(t, vk, &permitStore{
		scoping: contributed,
		mode:    grant.Union,
	})

	got, err := loadBalance(t, p, lbCtx(), "llama-3.1-8b-instant")
	require.NoError(t, err)
	assert.Equal(t, "groq/llama-3.1-8b-instant", got, "the composed provider serves the request")
}

// Under intersect, a provider the composed permit does not permit is never a candidate, however
// the key is configured.
func TestLoadBalanceProvider_IntersectRemovedProviderIsNeverACandidate(t *testing.T) {
	vk := buildVirtualKeyWithProviders("vk1", "sk-bf-lb", "LB VK", []configstoreTables.TableVirtualKeyProviderConfig{
		buildProviderConfig("groq", []string{"*"}),
	})
	narrow := permitWithProviders("other", "o1", "Narrow", "openai")
	p := newLoadBalanceTestPluginWithStore(t, vk, &permitStore{
		scoping: narrow,
		mode:    grant.Intersect,
	})

	got, err := loadBalance(t, p, lbCtx(), "llama-3.1-8b-instant")
	require.NoError(t, err)
	assert.Equal(t, "llama-3.1-8b-instant", got, "no provider is eligible, so the model is untouched")
}

// A provider with no weight is not a candidate for selection: composing a permit onto a request
// must not promote an unweighted provider into load balancing.
func TestLoadBalanceProvider_UnweightedProviderIsNotSelected(t *testing.T) {
	unweighted := buildProviderConfig("groq", []string{"*"})
	unweighted.Weight = nil
	vk := buildVirtualKeyWithProviders("vk1", "sk-bf-lb", "LB VK",
		[]configstoreTables.TableVirtualKeyProviderConfig{unweighted})
	p := newLoadBalanceTestPlugin(t, vk)

	got, err := loadBalance(t, p, lbCtx(), "llama-3.1-8b-instant")
	require.NoError(t, err)
	assert.Equal(t, "llama-3.1-8b-instant", got)
}

// A negative weight counts as zero. It used to pull the summed weight below the draw, so no
// candidate matched and the pick fell through to the first configured provider every time, which
// is the opposite of what the weights ask for. The API rejects one, but config.json and older rows
// can still carry it.
func TestLoadBalanceProvider_NegativeWeightIsNeverSelected(t *testing.T) {
	negative := buildProviderConfig("openai", []string{"*"})
	negative.Weight = schemas.Ptr(-5.0)
	weighted := buildProviderConfig("groq", []string{"*"})
	weighted.Weight = schemas.Ptr(1.0)
	vk := buildVirtualKeyWithProviders("vk1", "sk-bf-lb", "LB VK",
		[]configstoreTables.TableVirtualKeyProviderConfig{negative, weighted})
	p := newLoadBalanceTestPlugin(t, vk)

	for range 50 {
		got, err := loadBalance(t, p, lbCtx(), "llama-3.1-8b-instant")
		require.NoError(t, err)
		require.Equal(t, "groq/llama-3.1-8b-instant", got)
	}
}

// Two configs for one provider stay two candidates: there is no unique constraint on
// (key, provider), and collapsing them would silently change which weights are in play.
func TestLoadBalanceProvider_DuplicateProviderConfigsBothCount(t *testing.T) {
	first := buildProviderConfig("groq", []string{"*"})
	first.Weight = schemas.Ptr(1.0)
	second := buildProviderConfig("groq", []string{"*"})
	second.Weight = schemas.Ptr(1.0)
	vk := buildVirtualKeyWithProviders("vk1", "sk-bf-lb", "LB VK",
		[]configstoreTables.TableVirtualKeyProviderConfig{first, second})

	access := grant.NewAccess([]schemas.Permit{vkPermit(t, vk, nil)}, "", nil, "", nil)
	assert.Len(t, access.ProvidersForModel("llama-3.1-8b-instant"), 2)
}

// The allowlist is published from the request's access, and a request with no key publishes
// nothing at all: an empty list would mean no provider is permitted and fail-close the request.
func TestPublishRoutingAllowlist(t *testing.T) {
	vk := buildVirtualKeyWithProviders("vk1", "sk-bf-lb", "LB VK", []configstoreTables.TableVirtualKeyProviderConfig{
		buildProviderConfig("groq", []string{"llama-3.1-8b-instant"}),
		buildProviderConfig("openai", []string{"gpt-4o"}),
	})

	t.Run("narrowed to the providers that serve the model", func(t *testing.T) {
		p := newLoadBalanceTestPlugin(t, vk)
		ctx := lbCtx()

		p.PublishRoutingAllowlist(ctx, "gpt-4o")

		allowed, ok := ctx.Value(schemas.BifrostContextKeyRoutingAllowedProviders).([]schemas.ModelProvider)
		require.True(t, ok)
		assert.Equal(t, []schemas.ModelProvider{"openai"}, allowed)
	})

	t.Run("a request carrying no permits publishes nothing", func(t *testing.T) {
		p := newLoadBalanceTestPlugin(t, vk)
		// No key on the request, and a store that answers only for keys: nothing resolves.
		ctx := emptyCtx()

		p.PublishRoutingAllowlist(ctx, "gpt-4o")

		assert.Nil(t, ctx.Value(schemas.BifrostContextKeyRoutingAllowedProviders),
			"an empty allowlist would mean no provider is permitted")
	})

	// A missing grant is a wiring fault that evaluation refuses; publishing stays out of it, so a
	// routing layer never reads an allowlist built from nothing.
	t.Run("a request carrying no grant publishes nothing", func(t *testing.T) {
		p := newLoadBalanceTestPlugin(t, vk)
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

		p.PublishRoutingAllowlist(ctx, "gpt-4o")

		assert.Nil(t, ctx.Value(schemas.BifrostContextKeyRoutingAllowedProviders),
			"a request with no grant has nothing to allow or deny")
	})

	// Publishing keys off what the request holds, not off how it authenticated: a store that
	// grants providers to a request presenting no key narrows routing the same way a key does.
	t.Run("permits held without a key are published", func(t *testing.T) {
		p := newLoadBalanceTestPluginWithStore(t, vk, &permitStore{
			baseOverride: permitWithProviders("other", "o1", "Holder", "anthropic"),
		})
		ctx := emptyCtx()

		p.PublishRoutingAllowlist(ctx, "")

		allowed, ok := ctx.Value(schemas.BifrostContextKeyRoutingAllowedProviders).([]schemas.ModelProvider)
		require.True(t, ok)
		assert.Equal(t, []schemas.ModelProvider{"anthropic"}, allowed)
	})

	t.Run("a composed permit widens the allowlist under union", func(t *testing.T) {
		p := newLoadBalanceTestPluginWithStore(t, vk, &permitStore{
			scoping: permitWithProviders("other", "o1", "Pool", "anthropic"),
			mode:    grant.Union,
		})
		ctx := lbCtx()

		p.PublishRoutingAllowlist(ctx, "")

		allowed, _ := ctx.Value(schemas.BifrostContextKeyRoutingAllowedProviders).([]schemas.ModelProvider)
		assert.ElementsMatch(t, []schemas.ModelProvider{"groq", "openai", "anthropic"}, allowed)
	})
}

// Load balancing follows what the request holds, not how it authenticated. A request that
// presents no key but is granted weighted providers is balanced across them, the same
// candidates, weights and fallbacks a key would have produced.
func TestLoadBalanceProvider_GrantsHeldWithoutAKeyAreBalanced(t *testing.T) {
	vk := buildVirtualKeyWithProviders("vk1", "sk-bf-lb", "LB VK", nil)
	held := grant.NewPermit("other", "o1", "Holder", true, false, []schemas.ProviderPermit{{
		Provider:      "groq",
		AllowedModels: []string{"*"},
		KeyIDs:        []string{"key-shared"},
		Weight:        schemas.Ptr(2.0),
	}}, nil)
	p := newLoadBalanceTestPluginWithStore(t, vk, &permitStore{baseOverride: held})

	req := &schemas.BifrostRequest{
		RequestType: schemas.ChatCompletionRequest,
		ChatRequest: &schemas.BifrostChatRequest{Model: "llama-3.1-8b-instant"},
	}
	// No key on the request and none passed in: the permits are all there is to balance across.
	ctx := emptyCtx()

	require.NoError(t, p.LoadBalanceProvider(ctx, req))

	provider, model, _ := req.GetRequestFields()
	assert.Equal(t, schemas.ModelProvider("groq"), provider)
	assert.Equal(t, "llama-3.1-8b-instant", model)
}

// And a request carrying nothing is left exactly as it arrived, which is what every pure
// key-based deployment sees for its key-less traffic.
func TestLoadBalanceProvider_NoGrantsLeavesTheRequestAlone(t *testing.T) {
	vk := buildVirtualKeyWithProviders("vk1", "sk-bf-lb", "LB VK", []configstoreTables.TableVirtualKeyProviderConfig{
		buildProviderConfig("openai", []string{"*"}),
	})
	p := newLoadBalanceTestPlugin(t, vk)

	req := &schemas.BifrostRequest{
		RequestType: schemas.ChatCompletionRequest,
		ChatRequest: &schemas.BifrostChatRequest{Model: "gpt-4o"},
	}
	ctx := emptyCtx()

	require.NoError(t, p.LoadBalanceProvider(ctx, req))

	provider, _, _ := req.GetRequestFields()
	assert.Empty(t, provider, "nothing was granted, so nothing was selected")

	// And the trail says so plainly. A request with no access enumerates no provider configs, which
	// is not a misconfiguration and must not read as one: no warning, and the reason it stopped is
	// named.
	var warnings, reasons []string
	for _, entry := range ctx.GetRoutingEngineLogs() {
		if entry.Level == schemas.LogLevelWarn {
			warnings = append(warnings, entry.Message)
		}
		if strings.Contains(entry.Message, "carries no access") {
			reasons = append(reasons, entry.Message)
		}
	}
	assert.Empty(t, warnings, "key-less traffic is the ordinary case, not a warning")
	assert.NotEmpty(t, reasons, "the trail names why load balancing stopped")
}

// excludingStore refuses to fund the named provider, standing in for a deployment that pays for
// candidates from something the load balancer knows nothing about.
type excludingStore struct {
	GovernanceStore
	provider string
	decision Decision
}

func (s *excludingStore) CheckProviderCandidateExclusion(_ *schemas.BifrostContext, _ schemas.Access, candidate schemas.ProviderCandidate, _ string) (Decision, error) {
	if candidate.Provider == s.provider {
		return s.decision, nil
	}
	return DecisionAllow, nil
}

// Load balancing selects among the candidates the store agrees to fund. What a candidate may
// reach and what pays for it are separate questions, and only the second one is the store's, so a
// deployment can fund candidates from limits this algorithm never hears about.
func TestLoadBalanceProvider_StoreDecidesWhichCandidatesCanBeFunded(t *testing.T) {
	vk := buildVirtualKeyWithProviders("vk1", "sk-bf-lb", "LB VK", []configstoreTables.TableVirtualKeyProviderConfig{
		buildProviderConfig("openai", []string{"*"}),
		buildProviderConfig("anthropic", []string{"*"}),
	})
	logger := NewMockLogger()
	local, err := newTestGovernanceStore(t, logger, &configstore.GovernanceConfig{
		VirtualKeys: []configstoreTables.TableVirtualKey{*vk},
	}, nil, &liveFixture{})
	require.NoError(t, err)
	store := &excludingStore{GovernanceStore: local, provider: "openai", decision: DecisionBudgetExceeded}
	p := &GovernancePlugin{
		logger:   logger,
		store:    store,
		live:     local.live,
		resolver: budgetResolverForTest(t, store, nil, logger),
	}

	got, err := loadBalance(t, p, lbCtx(), "claude-3-5-sonnet")
	require.NoError(t, err)
	assert.Equal(t, "anthropic/claude-3-5-sonnet", got, "the unfunded candidate is not selected")
}

// A routing log is read by whoever made the request, so an excluded candidate is explained in plain
// words rather than by naming the decision that produced it. The store answers with a Decision because
// that is what its other checks answer with; the sentence is this plugin's to write.
func TestCandidateExclusionReason(t *testing.T) {
	assert.Equal(t, "rate limit violated", candidateExclusionReason(DecisionTokenLimited, nil))
	assert.Equal(t, "rate limit violated", candidateExclusionReason(DecisionRequestLimited, nil))
	assert.Equal(t, "budget limit violated", candidateExclusionReason(DecisionBudgetExceeded, nil))

	// A decision that names no limit still has to say something a reader can act on.
	assert.Equal(t, "governance would not fund it", candidateExclusionReason(DecisionAccessBlocked, nil))

	// An error carries its own words, which are better than any this could invent.
	assert.Equal(t, "budget 'team-daily' is exhausted",
		candidateExclusionReason(DecisionAllow, errors.New("budget 'team-daily' is exhausted")))
}

// A model budget scoped to one provider can tell candidates apart, so exclusion consults it and
// routes around exactly that provider. A model budget covering every provider cannot: it excludes
// nobody here, and running out of it is the funnel's refusal to state with a reason.
func TestCandidateExclusionConsultsProviderScopedModelConfigs(t *testing.T) {
	openai := "openai"
	spentOnOpenAI := buildBudgetWithUsage("mc-openai-b", 100.0, 150.0, "1h")
	spentEverywhere := buildBudgetWithUsage("mc-any-b", 100.0, 150.0, "1h")
	pairConfig := buildModelConfig("mc-openai", "gpt-5", &openai, spentOnOpenAI, nil)
	modelWideConfig := buildModelConfig("mc-any", "gpt-5", nil, spentEverywhere, nil)

	store, err := newTestGovernanceStore(t, NewMockLogger(), &configstore.GovernanceConfig{
		ModelConfigs: []configstoreTables.TableModelConfig{*pairConfig, *modelWideConfig},
		Budgets:      []configstoreTables.TableBudget{*spentOnOpenAI, *spentEverywhere},
	}, nil, nil)
	require.NoError(t, err)

	permit := permitWithProviders(grant.PermitVirtualKey, "vk-1", "Key", "openai", "azure")
	access := grant.NewAccess([]schemas.Permit{permit}, "", nil, "", nil)

	decision, exclusionErr := store.CheckProviderCandidateExclusion(emptyCtx(), access, schemas.ProviderCandidate{Provider: "openai"}, "gpt-5")
	require.Error(t, exclusionErr, "the exact-pair budget is spent, so openai cannot serve the model")
	assert.NotEqual(t, DecisionAllow, decision)

	decision, exclusionErr = store.CheckProviderCandidateExclusion(emptyCtx(), access, schemas.ProviderCandidate{Provider: "azure"}, "gpt-5")
	require.NoError(t, exclusionErr)
	assert.Equal(t, DecisionAllow, decision,
		"the spent budget covering every provider excludes no candidate; that refusal is the funnel's to state")
}

// TestCandidateExclusionConsultsTheVirtualKeysProviderLimits pins that load balancing routes around a
// provider whose own limits on the virtual key are spent, whether that is its provider-config budget,
// its request limit or its token limit, while the provider beside it, with room left, stays a
// candidate. Exceeding either kind of rate limit excludes the provider; neither stands in for the other.
func TestCandidateExclusionConsultsTheVirtualKeysProviderLimits(t *testing.T) {
	for _, tc := range []struct {
		name    string
		want    Decision
		wantErr string
		spend   func(pc *configstoreTables.TableVirtualKeyProviderConfig) ([]configstoreTables.TableBudget, []configstoreTables.TableRateLimit)
	}{
		{"a spent provider-config budget", DecisionBudgetExceeded, "budget exceeded", func(pc *configstoreTables.TableVirtualKeyProviderConfig) ([]configstoreTables.TableBudget, []configstoreTables.TableRateLimit) {
			budget := buildBudgetWithUsage("openai-budget", 1.0, 2.0, "1h")
			pc.Budgets = []configstoreTables.TableBudget{*budget}
			return pc.Budgets, nil
		}},
		{"a spent request limit with tokens to spare", DecisionRequestLimited, "request limit exceeded", func(pc *configstoreTables.TableVirtualKeyProviderConfig) ([]configstoreTables.TableBudget, []configstoreTables.TableRateLimit) {
			rateLimit := buildRateLimitWithUsage("openai-rate-limit", 1_000_000, 0, 1, 1)
			pc.RateLimitID, pc.RateLimit = &rateLimit.ID, rateLimit
			return nil, []configstoreTables.TableRateLimit{*rateLimit}
		}},
		{"a spent token limit with requests to spare", DecisionTokenLimited, "token limit exceeded", func(pc *configstoreTables.TableVirtualKeyProviderConfig) ([]configstoreTables.TableBudget, []configstoreTables.TableRateLimit) {
			rateLimit := buildRateLimitWithUsage("openai-rate-limit", 10, 10, 1_000_000, 0)
			pc.RateLimitID, pc.RateLimit = &rateLimit.ID, rateLimit
			return nil, []configstoreTables.TableRateLimit{*rateLimit}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spent := buildProviderConfig("openai", []string{"*"})
			budgets, rateLimits := tc.spend(&spent)
			vk := buildVirtualKeyWithProviders("vk-1", "sk-bf-lb", "LB Key", []configstoreTables.TableVirtualKeyProviderConfig{spent, buildProviderConfig("azure", []string{"*"})})
			store, err := newTestGovernanceStore(t, NewMockLogger(), &configstore.GovernanceConfig{
				VirtualKeys: []configstoreTables.TableVirtualKey{*vk},
				Budgets:     budgets,
				RateLimits:  rateLimits,
			}, nil, nil)
			require.NoError(t, err)
			access := grant.NewAccess([]schemas.Permit{permitWithProviders(grant.PermitVirtualKey, vk.ID, vk.Name, "openai", "azure")}, "", nil, "", nil)

			decision, exclusionErr := store.CheckProviderCandidateExclusion(emptyCtx(), access, schemas.ProviderCandidate{Provider: "openai"}, "gpt-4o")
			// openai's own limit on the key is spent, so it is no candidate, for that limit and no other reason.
			assert.Equal(t, tc.want, decision, "err=%v", exclusionErr)
			require.Error(t, exclusionErr)
			assert.Contains(t, exclusionErr.Error(), tc.wantErr)

			decision, exclusionErr = store.CheckProviderCandidateExclusion(emptyCtx(), access, schemas.ProviderCandidate{Provider: "azure"}, "gpt-4o")
			require.NoError(t, exclusionErr)
			assert.Equal(t, DecisionAllow, decision, "azure has room left on the key and stays a candidate")
		})
	}
}

// TestProviderScopedModelLimitsInScopeNarrowsANamedScopeToTheProvider: the named-scope lookup is
// ProviderScopedModelLimits for a scope no permit stands for. It reports the tiers that name the
// provider, exact pair and all models on it, attributed to the kind it was handed, and leaves the
// provider-less tiers to the funnel exactly as the permit-keyed lookup does. Naming no scope, or no
// holder in it, selects nothing rather than falling through to the deployment's rows.
func TestProviderScopedModelLimitsInScopeNarrowsANamedScopeToTheProvider(t *testing.T) {
	openai := "openai"
	const callerScope, callerID = "caller", "u-1"
	kind := grant.LimitHolderKind("caller_model_config")
	inCallerScope := func(mc *configstoreTables.TableModelConfig) configstoreTables.TableModelConfig {
		mc.Scope, mc.ScopeID = callerScope, schemas.Ptr(callerID)
		return *mc
	}
	pairBudget := buildBudgetWithUsage("pair-b", 100.0, 0, "1h")
	allOnProviderBudget := buildBudgetWithUsage("all-on-openai-b", 100.0, 0, "1h")
	anyProviderBudget := buildBudgetWithUsage("any-b", 100.0, 0, "1h")
	store, err := newTestGovernanceStore(t, NewMockLogger(), &configstore.GovernanceConfig{
		ModelConfigs: []configstoreTables.TableModelConfig{
			inCallerScope(buildModelConfig("pair", "gpt-5", &openai, pairBudget, nil)),
			inCallerScope(buildModelConfig("all-on-openai", configstoreTables.ModelConfigAllModels, &openai, allOnProviderBudget, nil)),
			inCallerScope(buildModelConfig("any", "gpt-5", nil, anyProviderBudget, nil)),
		},
		Budgets: []configstoreTables.TableBudget{*pairBudget, *allOnProviderBudget, *anyProviderBudget},
	}, nil, nil)
	require.NoError(t, err)

	budgets, _ := store.ProviderScopedModelLimitsInScope(context.Background(), callerScope, callerID, kind, "openai", "gpt-5")
	var ids []string
	for _, limit := range budgets {
		ids = append(ids, limit.ID)
		assert.Equal(t, string(kind), limit.HolderKind, "attributed to the kind the caller named")
	}
	assert.ElementsMatch(t, []string{"pair-b", "all-on-openai-b"}, ids,
		"the tiers naming the provider are reported; the one covering every provider is the funnel's")

	budgets, rateLimits := store.ProviderScopedModelLimitsInScope(context.Background(), callerScope, "", kind, "openai", "gpt-5")
	assert.Empty(t, budgets, "no holder in the scope selects nothing")
	assert.Empty(t, rateLimits)
	budgets, _ = store.ProviderScopedModelLimitsInScope(context.Background(), "", callerID, kind, "openai", "gpt-5")
	assert.Empty(t, budgets, "no scope selects nothing, not the deployment's rows")
}

// The virtual key's weighted provider pick is random per request, so the only way to check that it
// honours the configured split is to draw it many times and test the counts. The draws call the real
// LoadBalanceProvider on a store built from the virtual key, and the counts are judged with a
// chi-square goodness-of-fit test whose critical values sit at p = 1e-6: a correct split fails about
// once in a million runs, while a real skew (60/40 where 70/30 was configured) fails by a wide margin.

// weightDraws is how many picks each distribution test makes.
const weightDraws = 20000

// chiSquareCritical maps degrees of freedom to the chi-square value a fit stays under at p = 1e-6.
var chiSquareCritical = map[int]float64{1: 23.928, 2: 27.631, 3: 30.664}

// splitFit returns the chi-square statistic of counts against the shares the weights imply, and the
// critical value a correct split stays under.
func splitFit(names []string, counts map[string]int, weights []float64) (stat, critical float64) {
	total, n := 0.0, 0
	for i, name := range names {
		total += weights[i]
		n += counts[name]
	}
	for i, name := range names {
		expected := float64(n) * weights[i] / total
		diff := float64(counts[name]) - expected
		stat += diff * diff / expected
	}
	return stat, chiSquareCritical[len(names)-1]
}

// requireSplit fails the test when counts do not fit the shares the weights imply.
func requireSplit(t *testing.T, names []string, counts map[string]int, weights []float64) {
	t.Helper()
	stat, critical := splitFit(names, counts, weights)
	require.Lessf(t, stat, critical, "picks %v do not fit weights %v (chi-square %.1f, critical %.1f)", counts, weights, stat, critical)
}

// weightedVK builds a virtual key that allows every model on each provider, with the given weights.
// A nil weight leaves the provider unweighted.
func weightedVK(providers []string, weights []*float64) *configstoreTables.TableVirtualKey {
	configs := make([]configstoreTables.TableVirtualKeyProviderConfig, len(providers))
	for i, provider := range providers {
		configs[i] = buildProviderConfig(provider, []string{"*"})
		configs[i].Weight = weights[i]
	}
	return buildVirtualKeyWithProviders("vk1", "sk-bf-lb", "LB VK", configs)
}

// pick runs one weighted provider pick for a bare model and returns the provider and the fallbacks
// it attached.
func pick(t *testing.T, p *GovernancePlugin) (schemas.ModelProvider, []schemas.Fallback) {
	t.Helper()
	req := &schemas.BifrostRequest{RequestType: schemas.ChatCompletionRequest, ChatRequest: &schemas.BifrostChatRequest{Model: "m"}}
	require.NoError(t, p.LoadBalanceProvider(lbCtx(), req))
	provider, _, fallbacks := req.GetRequestFields()
	return provider, fallbacks
}

// TestLoadBalanceProvider_SplitFollowsTheWeights checks that the share of requests each provider
// gets as primary matches its weight, for equal and asymmetric weights (plan rows GV-02, GV-03).
func TestLoadBalanceProvider_SplitFollowsTheWeights(t *testing.T) {
	providers := []string{"openai", "anthropic", "groq"}
	for _, tc := range []struct {
		name    string
		weights []float64
	}{
		{name: "equal weights", weights: []float64{1, 1, 1}},
		{name: "70/20/10", weights: []float64{0.7, 0.2, 0.1}},
		{name: "weights that do not sum to one", weights: []float64{3, 1, 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newLoadBalanceTestPlugin(t, weightedVK(providers, []*float64{&tc.weights[0], &tc.weights[1], &tc.weights[2]}))
			counts := map[string]int{}
			for range weightDraws {
				provider, _ := pick(t, p)
				counts[string(provider)]++
			}
			requireSplit(t, providers, counts, tc.weights)
		})
	}
}

// TestLoadBalanceProvider_FallbacksFollowTheWeights checks that every pick carries the other weighted
// providers as fallbacks, heaviest first (plan row GV-03).
func TestLoadBalanceProvider_FallbacksFollowTheWeights(t *testing.T) {
	p := newLoadBalanceTestPlugin(t, weightedVK([]string{"openai", "anthropic", "groq"}, []*float64{schemas.Ptr(0.7), schemas.Ptr(0.2), schemas.Ptr(0.1)}))
	want := map[schemas.ModelProvider][]schemas.ModelProvider{
		"openai":    {"anthropic", "groq"},
		"anthropic": {"openai", "groq"},
		"groq":      {"openai", "anthropic"},
	}
	seen := map[schemas.ModelProvider]bool{}
	for range weightDraws {
		provider, fallbacks := pick(t, p)
		seen[provider] = true
		got := make([]schemas.ModelProvider, len(fallbacks))
		for i, fallback := range fallbacks {
			got[i] = fallback.Provider
		}
		require.Equal(t, want[provider], got, "fallbacks for a pick of %s", provider)
	}
	require.Len(t, seen, 3, "every weighted provider should be picked at least once in %d draws", weightDraws)
}

// TestLoadBalanceProvider_ZeroWeightIsAFallbackOnly checks that a weight-0 provider is never the
// primary but is still attached as the last fallback, and that with every weight at 0 the first
// configured provider is always picked (plan rows GV-04, GV-05).
func TestLoadBalanceProvider_ZeroWeightIsAFallbackOnly(t *testing.T) {
	t.Run("zero beside a positive weight", func(t *testing.T) {
		p := newLoadBalanceTestPlugin(t, weightedVK([]string{"anthropic", "openai"}, []*float64{schemas.Ptr(0.0), schemas.Ptr(1.0)}))
		for range weightDraws {
			provider, fallbacks := pick(t, p)
			require.Equal(t, schemas.ModelProvider("openai"), provider, "a weight-0 provider was picked as primary")
			require.Equal(t, []schemas.Fallback{{Provider: "anthropic", Model: "m"}}, fallbacks)
		}
	})
	t.Run("every weight zero", func(t *testing.T) {
		p := newLoadBalanceTestPlugin(t, weightedVK([]string{"anthropic", "openai"}, []*float64{schemas.Ptr(0.0), schemas.Ptr(0.0)}))
		for range 1000 {
			provider, fallbacks := pick(t, p)
			require.Equal(t, schemas.ModelProvider("anthropic"), provider, "with every weight at 0 the first configured provider is picked")
			require.Equal(t, []schemas.Fallback{{Provider: "openai", Model: "m"}}, fallbacks)
		}
	})
	t.Run("an unweighted provider is neither picked nor a fallback", func(t *testing.T) {
		p := newLoadBalanceTestPlugin(t, weightedVK([]string{"anthropic", "openai"}, []*float64{nil, schemas.Ptr(1.0)}))
		for range 1000 {
			provider, fallbacks := pick(t, p)
			require.Equal(t, schemas.ModelProvider("openai"), provider)
			require.Empty(t, fallbacks, "a single weighted provider gets no fallbacks")
		}
	})
}

// TestRequireSplitCatchesASkew guards the statistic behind plan rows GV-02 and GV-03, through the
// same splitFit requireSplit judges with: a 60/40 split must not pass for 70/30, and an exact 70/30
// split must.
func TestRequireSplitCatchesASkew(t *testing.T) {
	names, weights := []string{"a", "b"}, []float64{0.7, 0.3}
	stat, critical := splitFit(names, map[string]int{"a": 0.6 * weightDraws, "b": 0.4 * weightDraws}, weights)
	require.Greater(t, stat, critical, "a 60/40 split should fail a 70/30 expectation")
	stat, critical = splitFit(names, map[string]int{"a": 0.7 * weightDraws, "b": 0.3 * weightDraws}, weights)
	require.Less(t, stat, critical, "an exact 70/30 split should fit 70/30 weights")
}

// catalogForTest returns a test model catalog that is cleaned up when the test
// ends, failing the test if it cannot be built.
func catalogForTest(t testing.TB, baseModelIndex map[string]string) *modelcatalog.ModelCatalog {
	t.Helper()
	catalog, err := modelcatalog.NewTestCatalog(baseModelIndex)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = catalog.Cleanup() })
	return catalog
}

// catalogWithDatasheetForTest returns a test model catalog over ds that is
// cleaned up when the test ends, failing the test if it cannot be built.
func catalogWithDatasheetForTest(t testing.TB, ds *datasheet.Store) *modelcatalog.ModelCatalog {
	t.Helper()
	catalog, err := modelcatalog.NewTestCatalogWithDatasheet(ds)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = catalog.Cleanup() })
	return catalog
}

// datasheetForTest returns a datasheet over a new live store closed when the test ends.
var datasheetForTest = datasheettest.New

// TestLoadBalanceProvider_WildcardOnProvidersWithoutKeys covers a gateway that forwards each
// caller's own OAuth token: anthropic and openai are both configured with no keys, and one virtual
// key holds both.
//
// ["*"] has to admit any model on the provider a request is bound for, and must not make either
// provider a candidate for a bare model name: a provider without keys would claim every model, and
// half of the requests for a Claude model would be sent to openai, which cannot serve them. With no
// candidate the request leaves here without a provider and the catalog resolver pins it to its
// route's own.
func TestLoadBalanceProvider_WildcardOnProvidersWithoutKeys(t *testing.T) {
	configured := &liveFixture{configuredProviders: map[schemas.ModelProvider]configstore.ProviderConfig{
		schemas.Anthropic: {},
		schemas.OpenAI:    {},
	}}
	newPlugin := func(t *testing.T, fixture *liveFixture, anthropicModels, openaiModels []string) *GovernancePlugin {
		t.Helper()
		vk := buildVirtualKeyWithProviders("vk1", "sk-bf-lb", "LB VK", []configstoreTables.TableVirtualKeyProviderConfig{
			buildProviderConfig("anthropic", anthropicModels),
			buildProviderConfig("openai", openaiModels),
		})
		logger := NewMockLogger()
		store, err := newTestGovernanceStore(t, logger, &configstore.GovernanceConfig{
			VirtualKeys: []configstoreTables.TableVirtualKey{*vk},
		}, nil, fixture)
		require.NoError(t, err)
		mc := catalogForTest(t, nil)
		mc.SetKeyConfigForProvider(schemas.Anthropic, nil)
		mc.SetKeyConfigForProvider(schemas.OpenAI, nil)
		return &GovernancePlugin{
			logger:            logger,
			store:             store,
			live:              store.live,
			resolver:          budgetResolverForTest(t, store, nil, logger),
			modelCatalog:      mc,
			admitsWithoutKeys: keylessAdmission(mc, store.live),
		}
	}
	const picks = 200

	t.Run("named lists route a bare model to the provider that names it", func(t *testing.T) {
		p := newPlugin(t, configured, []string{"claude-sonnet-4-6"}, []string{"gpt-4o"})
		for range picks {
			got, err := loadBalance(t, p, presentCtx("sk-bf-lb"), "claude-sonnet-4-6")
			require.NoError(t, err)
			require.Equal(t, "anthropic/claude-sonnet-4-6", got)
		}
	})

	t.Run("wildcards offer neither provider for a bare model", func(t *testing.T) {
		p := newPlugin(t, configured, []string{"*"}, []string{"*"})
		for _, model := range []string{"claude-sonnet-4-6", "gpt-4o", "a-model-nobody-listed"} {
			for range picks {
				got, err := loadBalance(t, p, presentCtx("sk-bf-lb"), model)
				require.NoError(t, err)
				require.Equal(t, model, got, "no provider may be selected")
			}
		}
	})

	t.Run("wildcards admit any model on the provider the request is bound for", func(t *testing.T) {
		p := newPlugin(t, configured, []string{"*"}, []string{"*"})
		access, err := p.ResolveAccess(presentCtx("sk-bf-lb"))
		require.NoError(t, err)
		require.NotNil(t, access)
		assert.True(t, access.IsModelAllowed("anthropic", "claude-sonnet-4-6"))
		assert.True(t, access.IsModelAllowed("anthropic", "a-model-nobody-listed"))
		assert.True(t, access.IsModelAllowed("openai", "gpt-4o"))
		assert.Empty(t, access.ProvidersForModel("claude-sonnet-4-6"))
		// The resolver pins only to a provider this list holds.
		assert.ElementsMatch(t, []string{"anthropic", "openai"}, access.GrantedProvidersForModel("claude-sonnet-4-6"))
		// Admitted as written too, which is how a request that skips key selection is checked.
		literal := literalAccessFor(access, p.modelCatalog, p.live)
		assert.True(t, literal.IsModelAllowed("anthropic", "a-model-nobody-listed"))
	})

	t.Run("named lists still refuse what they do not name", func(t *testing.T) {
		p := newPlugin(t, configured, []string{"claude-sonnet-4-6"}, []string{"gpt-4o"})
		access, err := p.ResolveAccess(presentCtx("sk-bf-lb"))
		require.NoError(t, err)
		assert.True(t, access.IsModelAllowed("anthropic", "claude-sonnet-4-6"))
		assert.False(t, access.IsModelAllowed("anthropic", "gpt-4o"))
		assert.False(t, access.IsModelAllowed("openai", "claude-sonnet-4-6"))
	})

	t.Run("keys that are switched off count as none, a key that blocks every model does not", func(t *testing.T) {
		off := false
		keyed := &liveFixture{
			configuredProviders: configured.configuredProviders,
			providerKeys: map[schemas.ModelProvider][]schemas.Key{
				schemas.Anthropic: {{ID: "ka", Name: "ka", Models: schemas.WhiteList{"*"}, Enabled: &off}},
				schemas.OpenAI:    {{ID: "ko", Name: "ko", Models: schemas.WhiteList{"*"}, BlacklistedModels: schemas.BlackList{"*"}}},
			},
		}
		p := newPlugin(t, keyed, []string{"*"}, []string{"*"})
		access, err := p.ResolveAccess(presentCtx("sk-bf-lb"))
		require.NoError(t, err)
		assert.True(t, access.IsModelAllowed("anthropic", "claude-sonnet-4-6"))
		assert.False(t, access.IsModelAllowed("openai", "gpt-4o"))
		literal := literalAccessFor(access, p.modelCatalog, p.live)
		assert.True(t, literal.IsModelAllowed("anthropic", "claude-sonnet-4-6"))
		assert.False(t, literal.IsModelAllowed("openai", "gpt-4o"))
	})

	t.Run("a wildcard on a provider that is not configured admits nothing", func(t *testing.T) {
		p := newPlugin(t, nil, []string{"*"}, []string{"*"})
		access, err := p.ResolveAccess(presentCtx("sk-bf-lb"))
		require.NoError(t, err)
		assert.False(t, access.IsModelAllowed("anthropic", "claude-sonnet-4-6"))
	})
}
