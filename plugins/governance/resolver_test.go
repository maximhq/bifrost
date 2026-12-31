package governance

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/providers/anthropic"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/grant"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/framework/modelcatalog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestBudgetResolver_EvaluateRequest_AllowedRequest tests happy path
func TestBudgetResolver_EvaluateRequest_AllowedRequest(t *testing.T) {
	logger := NewMockLogger()
	vk := buildVirtualKey("vk1", "sk-bf-test", "Test VK", true)
	vk.ProviderConfigs = []configstoreTables.TableVirtualKeyProviderConfig{
		buildProviderConfig("openai", []string{"*"}),
	}

	store, err := newTestGovernanceStore(t, logger, &configstore.GovernanceConfig{
		VirtualKeys: []configstoreTables.TableVirtualKey{*vk},
	}, nil, nil)
	require.NoError(t, err)

	resolver := budgetResolverForTest(t, store, nil, logger)
	ctx := resolverCtx(store, "sk-bf-test")

	result := evaluateVirtualKey(resolver, ctx, "sk-bf-test", schemas.OpenAI, "gpt-4", schemas.ChatCompletionRequest, false, false)

	assertDecision(t, DecisionAllow, result)
}

// TestBudgetResolver_EvaluateRequest_GracePeriodValue tests that a rotated-out
// value authenticates during the rotation grace period and is rejected after.
func TestBudgetResolver_EvaluateRequest_GracePeriodValue(t *testing.T) {
	logger := NewMockLogger()
	vk := buildVirtualKey("vk1", "sk-bf-current", "Test VK", true)
	vk.ProviderConfigs = []configstoreTables.TableVirtualKeyProviderConfig{
		buildProviderConfig("openai", []string{"*"}),
	}
	now := time.Now().UTC()
	exp := now.Add(5 * time.Minute)
	vk.PreviousValue = *schemas.NewSecretVar("sk-bf-rotated-out")
	vk.PreviousValueExpiresAt = &exp
	vk.RotatedAt = &now

	h := newLiveHarness(t, &configstore.GovernanceConfig{
		VirtualKeys: []configstoreTables.TableVirtualKey{*vk},
	}, nil)
	store := h.mustGovernanceStore(logger, nil)

	resolver := budgetResolverForTest(t, store, nil, logger)
	ctx := resolverCtx(store, "sk-bf-rotated-out")

	result := evaluateVirtualKey(resolver, ctx, "sk-bf-rotated-out", schemas.OpenAI, "gpt-4", schemas.ChatCompletionRequest, false, false)
	assertDecision(t, DecisionAllow, result)

	// Deterministically expire the grace window: expiry is evaluated lazily at
	// lookup time on the stored record, so aging the row's expiry and refreshing
	// the key replaces the previous short-sleep pattern without any timing dependence.
	_, found := store.GetVirtualKey(context.Background(), "sk-bf-current")
	require.True(t, found)
	past := now.Add(-time.Millisecond)
	require.NoError(t, h.db.Model(&configstoreTables.TableVirtualKey{}).Where("id = ?", vk.ID).UpdateColumn("previous_value_expires_at", past).Error)
	h.refresh(livestore.Ref{Kind: livestore.KindVirtualKey, ID: vk.ID})

	// resolverCtx resolves access once, at call time, from whatever the store
	// currently reports for the presented value - so the expired grace window
	// needs a fresh context, not a re-evaluation of the one built above.
	expiredCtx := resolverCtx(store, "sk-bf-rotated-out")
	assert.Nil(t, expiredCtx.Grant().Access(), "the rotated-out value must resolve to nothing once its grace period has passed")

	ctx = resolverCtx(store, "sk-bf-current")
	result = evaluateVirtualKey(resolver, ctx, "sk-bf-current", schemas.OpenAI, "gpt-4", schemas.ChatCompletionRequest, false, false)
	assertDecision(t, DecisionAllow, result)
}

// TestBudgetResolver_EvaluateRequest_ProviderBlocked tests provider filtering
func TestBudgetResolver_EvaluateRequest_ProviderBlocked(t *testing.T) {
	logger := NewMockLogger()

	// VK with only Anthropic allowed
	providerConfigs := []configstoreTables.TableVirtualKeyProviderConfig{
		buildProviderConfig("anthropic", []string{"claude-3-sonnet"}),
	}
	vk := buildVirtualKeyWithProviders("vk1", "sk-bf-test", "Test VK", providerConfigs)

	store, err := newTestGovernanceStore(t, logger, &configstore.GovernanceConfig{
		VirtualKeys: []configstoreTables.TableVirtualKey{*vk},
	}, nil, nil)
	require.NoError(t, err)

	resolver := budgetResolverForTest(t, store, nil, logger)
	ctx := resolverCtx(store, "sk-bf-test")

	// Try to use OpenAI (not allowed)
	result := evaluateVirtualKey(resolver, ctx, "sk-bf-test", schemas.OpenAI, "gpt-4", schemas.ChatCompletionRequest, false, false)

	assertDecision(t, DecisionProviderBlocked, result)
}

// TestBudgetResolver_EvaluateRequest_ListModelsBypassesProviderBlock verifies that a VK
// with a restricted provider allowlist does NOT block a ListModelsRequest for a provider
// outside its allowlist. List-models fans out across all configured providers and is
// filtered per-VK in the PostHook, so provider gating must be skipped here (resolver.go:275).
func TestBudgetResolver_EvaluateRequest_ListModelsBypassesProviderBlock(t *testing.T) {
	logger := NewMockLogger()

	// Same Anthropic-only VK as TestBudgetResolver_EvaluateRequest_ProviderBlocked.
	providerConfigs := []configstoreTables.TableVirtualKeyProviderConfig{
		buildProviderConfig("anthropic", []string{"claude-3-sonnet"}),
	}
	vk := buildVirtualKeyWithProviders("vk1", "sk-bf-test", "Test VK", providerConfigs)

	store, err := newTestGovernanceStore(t, logger, &configstore.GovernanceConfig{
		VirtualKeys: []configstoreTables.TableVirtualKey{*vk},
	}, nil, nil)
	require.NoError(t, err)

	resolver := budgetResolverForTest(t, store, nil, logger)
	ctx := resolverCtx(store, "sk-bf-test")

	// OpenAI is not in the allowlist, but ListModelsRequest must not be provider-blocked.
	result := evaluateVirtualKey(resolver, ctx, "sk-bf-test", schemas.OpenAI, "gpt-4", schemas.ListModelsRequest, false, false)

	assert.NotEqual(t, DecisionProviderBlocked, result.Decision, "ListModelsRequest must bypass provider allowlist gating")
	assertDecision(t, DecisionAllow, result)
}

// TestBudgetResolver_EvaluateRequest_ModelBlocked tests model filtering
func TestBudgetResolver_EvaluateRequest_ModelBlocked(t *testing.T) {
	logger := NewMockLogger()

	// VK with specific models allowed
	providerConfigs := []configstoreTables.TableVirtualKeyProviderConfig{
		{
			Provider:      "openai",
			AllowedModels: []string{"gpt-4", "gpt-4-turbo"}, // Only these models
			Weight:        bifrost.Ptr(1.0),
			RateLimit:     nil,
			Keys:          []configstoreTables.TableKey{},
		},
	}
	vk := buildVirtualKeyWithProviders("vk1", "sk-bf-test", "Test VK", providerConfigs)

	store, err := newTestGovernanceStore(t, logger, &configstore.GovernanceConfig{
		VirtualKeys: []configstoreTables.TableVirtualKey{*vk},
	}, nil, nil)
	require.NoError(t, err)

	resolver := budgetResolverForTest(t, store, nil, logger)
	ctx := resolverCtx(store, "sk-bf-test")

	// Try to use gpt-4o-mini (not in allowed list)
	result := evaluateVirtualKey(resolver, ctx, "sk-bf-test", schemas.OpenAI, "gpt-4o-mini", schemas.ChatCompletionRequest, false, false)

	assertDecision(t, DecisionModelBlocked, result)
}

// TestBudgetResolver_EvaluateRequest_SkipProviderCheckAllowsUnconfiguredProvider verifies
// that skipProviderCheck drops the provider allowlist, and drops the model allowlist with
// it when the VK has no config for that provider. Callers that are evaluated but never
// routed (the enterprise /inspect endpoint) set this: their provider is whatever upstream
// the caller was already talking to, so the allowlist has nothing to say about it. Without
// the model gate following along the request would just fail one step later on a model list
// that only exists inside a provider config the VK does not have.
func TestBudgetResolver_EvaluateRequest_SkipProviderCheckAllowsUnconfiguredProvider(t *testing.T) {
	logger := NewMockLogger()

	// Anthropic-only VK, same shape as TestBudgetResolver_EvaluateRequest_ProviderBlocked.
	providerConfigs := []configstoreTables.TableVirtualKeyProviderConfig{
		buildProviderConfig("anthropic", []string{"claude-3-sonnet"}),
	}
	vk := buildVirtualKeyWithProviders("vk1", "sk-bf-test", "Test VK", providerConfigs)

	store, err := newTestGovernanceStore(t, logger, &configstore.GovernanceConfig{
		VirtualKeys: []configstoreTables.TableVirtualKey{*vk},
	}, nil, nil)
	require.NoError(t, err)

	resolver := budgetResolverForTest(t, store, nil, logger)
	ctx := resolverCtx(store, "sk-bf-test")

	// Baseline: without the flag this is a provider block.
	blocked := evaluateVirtualKey(resolver, ctx, "sk-bf-test", schemas.OpenAI, "gpt-4", schemas.ChatCompletionRequest, false, false)
	assertDecision(t, DecisionProviderBlocked, blocked)

	// With the flag the same request is allowed, and does not fall through to a model block.
	result := evaluateVirtualKey(resolver, ctx, "sk-bf-test", schemas.OpenAI, "gpt-4", schemas.ChatCompletionRequest, false, true)
	assert.NotEqual(t, DecisionProviderBlocked, result.Decision, "skipProviderCheck must bypass the provider allowlist")
	assert.NotEqual(t, DecisionModelBlocked, result.Decision, "an unconfigured provider carries no model allowlist to block on")
	assertDecision(t, DecisionAllow, result)
}

// TestBudgetResolver_EvaluateRequest_SkipProviderCheckKeepsModelAllowlist verifies that
// skipProviderCheck only relaxes the model gate for providers the VK has no config for.
// A provider the VK does configure keeps its model allowlist, so model governance stays
// intact on the paths that set the flag.
func TestBudgetResolver_EvaluateRequest_SkipProviderCheckKeepsModelAllowlist(t *testing.T) {
	logger := NewMockLogger()

	providerConfigs := []configstoreTables.TableVirtualKeyProviderConfig{
		{
			Provider:      "openai",
			AllowedModels: []string{"gpt-4", "gpt-4-turbo"},
			Weight:        bifrost.Ptr(1.0),
			RateLimit:     nil,
			Keys:          []configstoreTables.TableKey{},
		},
	}
	vk := buildVirtualKeyWithProviders("vk1", "sk-bf-test", "Test VK", providerConfigs)

	store, err := newTestGovernanceStore(t, logger, &configstore.GovernanceConfig{
		VirtualKeys: []configstoreTables.TableVirtualKey{*vk},
	}, nil, nil)
	require.NoError(t, err)

	resolver := budgetResolverForTest(t, store, nil, logger)
	ctx := resolverCtx(store, "sk-bf-test")

	// openai IS configured, so gpt-4o-mini stays blocked even with the flag set.
	result := evaluateVirtualKey(resolver, ctx, "sk-bf-test", schemas.OpenAI, "gpt-4o-mini", schemas.ChatCompletionRequest, false, true)
	assertDecision(t, DecisionModelBlocked, result)

	// And an allowed model on that same configured provider still passes.
	allowed := evaluateVirtualKey(resolver, ctx, "sk-bf-test", schemas.OpenAI, "gpt-4", schemas.ChatCompletionRequest, false, true)
	assertDecision(t, DecisionAllow, allowed)
}

// TestGovernancePlugin_Evaluate_DirectKeySatisfiesMandatoryAuth verifies direct provider keys satisfy mandatory auth after transport validation.
func TestGovernancePlugin_Evaluate_DirectKeySatisfiesMandatoryAuth(t *testing.T) {
	logger := NewMockLogger()
	store, err := newTestGovernanceStore(t, logger, &configstore.GovernanceConfig{}, nil, nil)
	require.NoError(t, err)

	saveClientSettings(t, store.live, configstore.ClientConfig{EnforceAuthOnInference: true})
	plugin := &GovernancePlugin{
		store:        store,
		resolver:     budgetResolverForTest(t, store, nil, logger),
		live:         store.live,
		isEnterprise: true,
	}

	ctx := emptyCtx()
	ctx.SetValue(schemas.BifrostContextKeyDirectKey, schemas.Key{
		ID:    "header-provided",
		Name:  "header-provided",
		Value: schemas.SecretVar{Val: "sk-real-openai-key"},
	})

	result, bifrostErr := plugin.Evaluate(ctx, &EvaluationRequest{
		Provider: schemas.OpenAI,
		Model:    "gpt-4o",
	})

	require.Nil(t, bifrostErr)
	assertDecision(t, DecisionAllow, result)
}

// TestGovernancePlugin_Evaluate_HeaderWithoutContextDoesNotSatisfyMandatoryAuth verifies callers cannot spoof direct-key auth with only a request header.
func TestGovernancePlugin_Evaluate_HeaderWithoutContextDoesNotSatisfyMandatoryAuth(t *testing.T) {
	logger := NewMockLogger()
	store, err := newTestGovernanceStore(t, logger, &configstore.GovernanceConfig{}, nil, nil)
	require.NoError(t, err)

	saveClientSettings(t, store.live, configstore.ClientConfig{EnforceAuthOnInference: true})
	plugin := &GovernancePlugin{
		store:        store,
		resolver:     budgetResolverForTest(t, store, nil, logger),
		live:         store.live,
		isEnterprise: true,
	}

	_, bifrostErr := plugin.Evaluate(emptyCtx(), &EvaluationRequest{
		Provider:    schemas.OpenAI,
		Model:       "gpt-4o",
		RequestType: schemas.PassthroughRequest,
	})

	require.NotNil(t, bifrostErr)
	require.NotNil(t, bifrostErr.StatusCode)
	assert.Equal(t, 401, *bifrostErr.StatusCode)
	assert.Equal(t, "authentication is required. Provide a virtual key (x-bf-vk), API key, or user token.", bifrostErr.Error.Message)
}

// TestHasDirectKeyAuth reads only the transport-owned direct-key context value.
func TestHasDirectKeyAuth(t *testing.T) {
	ctx := &schemas.BifrostContext{}
	assert.False(t, hasDirectKeyAuth(ctx))

	ctx.SetValue(schemas.BifrostContextKeyDirectKey, schemas.Key{
		ID:    "header-provided",
		Name:  "header-provided",
		Value: schemas.SecretVar{Val: "sk-real-openai-key"},
	})

	assert.True(t, hasDirectKeyAuth(ctx))
}

// TestBudgetResolver_EvaluateRequest_RateLimitExceeded_TokenLimit tests token limit
func TestBudgetResolver_EvaluateRequest_RateLimitExceeded_TokenLimit(t *testing.T) {
	logger := NewMockLogger()

	// VK with rate limit already at max
	rateLimit := buildRateLimitWithUsage("rl1", 10000, 10000, 1000, 0) // Tokens at max
	vk := buildVirtualKeyWithRateLimit("vk1", "sk-bf-test", "Test VK", rateLimit)

	store, err := newTestGovernanceStore(t, logger, &configstore.GovernanceConfig{
		VirtualKeys: []configstoreTables.TableVirtualKey{*vk},
		RateLimits:  []configstoreTables.TableRateLimit{*rateLimit},
	}, nil, nil)
	require.NoError(t, err)

	resolver := budgetResolverForTest(t, store, nil, logger)
	ctx := resolverCtx(store, "sk-bf-test")

	result := evaluateVirtualKey(resolver, ctx, "sk-bf-test", schemas.OpenAI, "gpt-4", schemas.ChatCompletionRequest, false, false)

	assertDecision(t, DecisionTokenLimited, result)
}

// TestBudgetResolver_EvaluateRequest_RateLimitExceeded_RequestLimit tests request limit
func TestBudgetResolver_EvaluateRequest_RateLimitExceeded_RequestLimit(t *testing.T) {
	logger := NewMockLogger()

	// VK with request limit already at max
	rateLimit := buildRateLimitWithUsage("rl1", 10000, 0, 100, 100) // Requests at max
	vk := buildVirtualKeyWithRateLimit("vk1", "sk-bf-test", "Test VK", rateLimit)

	store, err := newTestGovernanceStore(t, logger, &configstore.GovernanceConfig{
		VirtualKeys: []configstoreTables.TableVirtualKey{*vk},
		RateLimits:  []configstoreTables.TableRateLimit{*rateLimit},
	}, nil, nil)
	require.NoError(t, err)

	resolver := budgetResolverForTest(t, store, nil, logger)
	ctx := resolverCtx(store, "sk-bf-test")

	result := evaluateVirtualKey(resolver, ctx, "sk-bf-test", schemas.OpenAI, "gpt-4", schemas.ChatCompletionRequest, false, false)

	assertDecision(t, DecisionRequestLimited, result)
}

// TestBudgetResolver_EvaluateRequest_RateLimitExpired tests rate limit reset
func TestBudgetResolver_EvaluateRequest_RateLimitExpired(t *testing.T) {
	logger := NewMockLogger()

	// VK with rate limit that's expired (should be treated as reset)
	duration := "1m"
	rateLimit := &configstoreTables.TableRateLimit{
		ID:                   "rl1",
		TokenMaxLimit:        ptrInt64(10000),
		TokenCurrentUsage:    10000, // At limit
		TokenResetDuration:   &duration,
		TokenLastReset:       time.Now().Add(-2 * time.Minute), // Expired
		RequestMaxLimit:      ptrInt64(1000),
		RequestCurrentUsage:  0,
		RequestResetDuration: &duration,
		RequestLastReset:     time.Now(),
	}
	vk := buildVirtualKeyWithRateLimit("vk1", "sk-bf-test", "Test VK", rateLimit)

	store, err := newTestGovernanceStore(t, logger, &configstore.GovernanceConfig{
		VirtualKeys: []configstoreTables.TableVirtualKey{*vk},
		RateLimits:  []configstoreTables.TableRateLimit{*rateLimit},
	}, nil, nil)
	require.NoError(t, err)

	// Reset expired rate limits (simulating ticker behavior)
	expiredRateLimits := store.ResetExpiredRateLimitsInMemory(context.Background(), true)
	err = store.ResetExpiredRateLimits(context.Background(), expiredRateLimits)
	require.NoError(t, err)

	resolver := budgetResolverForTest(t, store, nil, logger)
	ctx := resolverCtx(store, "sk-bf-test")

	result := evaluateVirtualKey(resolver, ctx, "sk-bf-test", schemas.OpenAI, "gpt-4", schemas.ChatCompletionRequest, false, false)

	// Should allow because rate limit was expired and has been reset
	assertDecision(t, DecisionAllow, result)
}

// TestBudgetResolver_EvaluateRequest_BudgetExceeded tests budget violation
func TestBudgetResolver_EvaluateRequest_BudgetExceeded(t *testing.T) {
	logger := NewMockLogger()

	budget := buildBudgetWithUsage("budget1", 100.0, 100.0, "1d") // At limit
	vk := buildVirtualKeyWithBudget("vk1", "sk-bf-test", "Test VK", budget)

	store, err := newTestGovernanceStore(t, logger, &configstore.GovernanceConfig{
		VirtualKeys: []configstoreTables.TableVirtualKey{*vk},
		Budgets:     []configstoreTables.TableBudget{*budget},
	}, nil, nil)
	require.NoError(t, err)

	resolver := budgetResolverForTest(t, store, nil, logger)
	ctx := resolverCtx(store, "sk-bf-test")

	result := evaluateVirtualKey(resolver, ctx, "sk-bf-test", schemas.OpenAI, "gpt-4", schemas.ChatCompletionRequest, false, false)

	assertDecision(t, DecisionBudgetExceeded, result)
}

// TestBudgetResolver_EvaluateRequest_BudgetExpired tests expired budget (should be treated as reset)
func TestBudgetResolver_EvaluateRequest_BudgetExpired(t *testing.T) {
	logger := NewMockLogger()

	budget := &configstoreTables.TableBudget{
		ID:            "budget1",
		MaxLimit:      100.0,
		CurrentUsage:  100.0, // At limit
		ResetDuration: "1d",
		LastReset:     time.Now().Add(-48 * time.Hour), // Expired
	}
	vk := buildVirtualKeyWithBudget("vk1", "sk-bf-test", "Test VK", budget)

	store, err := newTestGovernanceStore(t, logger, &configstore.GovernanceConfig{
		VirtualKeys: []configstoreTables.TableVirtualKey{*vk},
		Budgets:     []configstoreTables.TableBudget{*budget},
	}, nil, nil)
	require.NoError(t, err)

	resolver := budgetResolverForTest(t, store, nil, logger)
	ctx := resolverCtx(store, "sk-bf-test")

	result := evaluateVirtualKey(resolver, ctx, "sk-bf-test", schemas.OpenAI, "gpt-4", schemas.ChatCompletionRequest, false, false)

	// Should allow because budget is expired (will be reset)
	assertDecision(t, DecisionAllow, result)
}

// TestBudgetResolver_EvaluateRequest_MultiLevelBudgetHierarchy tests hierarchy checking
func TestBudgetResolver_EvaluateRequest_MultiLevelBudgetHierarchy(t *testing.T) {
	logger := NewMockLogger()

	vkBudget := buildBudgetWithUsage("vk-budget", 100.0, 50.0, "1d")
	teamBudget := buildBudgetWithUsage("team-budget", 500.0, 200.0, "1d")
	customerBudget := buildBudgetWithUsage("customer-budget", 1000.0, 400.0, "1d")

	team := buildTeam("team1", "Team 1", teamBudget)
	customer := buildCustomer("customer1", "Customer 1", customerBudget)
	team.CustomerID = &customer.ID
	team.Customer = customer

	vk := buildVirtualKeyWithBudget("vk1", "sk-bf-test", "Test VK", vkBudget)
	vk.TeamID = &team.ID
	vk.Team = team

	store, err := newTestGovernanceStore(t, logger, &configstore.GovernanceConfig{
		VirtualKeys: []configstoreTables.TableVirtualKey{*vk},
		Budgets:     []configstoreTables.TableBudget{*vkBudget, *teamBudget, *customerBudget},
		Teams:       []configstoreTables.TableTeam{*team},
		Customers:   []configstoreTables.TableCustomer{*customer},
	}, nil, nil)
	require.NoError(t, err)

	resolver := budgetResolverForTest(t, store, nil, logger)
	ctx := resolverCtx(store, "sk-bf-test")

	// Test: All under limit should pass
	result := evaluateVirtualKey(resolver, ctx, "sk-bf-test", schemas.OpenAI, "gpt-4", schemas.ChatCompletionRequest, false, false)
	assertDecision(t, DecisionAllow, result)

	// Test: VK budget exceeds should fail
	// Get the governance data to update the budget directly
	governanceData := store.GetGovernanceData(context.Background())
	vkBudgetToUpdate := governanceData.Budgets["vk-budget"]
	if vkBudgetToUpdate != nil {
		vkBudgetToUpdate.CurrentUsage = 100.0
		putBudget(t, store, "vk-budget", vkBudgetToUpdate)
	}
	result = evaluateVirtualKey(resolver, ctx, "sk-bf-test", schemas.OpenAI, "gpt-4", schemas.ChatCompletionRequest, false, false)
	assertDecision(t, DecisionBudgetExceeded, result)
}

// TestBudgetResolver_EvaluateRequest_ProviderLevelRateLimit tests provider-specific rate limits
func TestBudgetResolver_EvaluateRequest_ProviderLevelRateLimit(t *testing.T) {
	logger := NewMockLogger()

	// Provider with rate limit at max
	providerRL := buildRateLimitWithUsage("provider-rl", 5000, 5000, 500, 0)
	providerConfig := buildProviderConfigWithRateLimit("openai", []string{"gpt-4"}, providerRL)
	vk := buildVirtualKeyWithProviders("vk1", "sk-bf-test", "Test VK", []configstoreTables.TableVirtualKeyProviderConfig{providerConfig})

	store, err := newTestGovernanceStore(t, logger, &configstore.GovernanceConfig{
		VirtualKeys: []configstoreTables.TableVirtualKey{*vk},
		RateLimits:  []configstoreTables.TableRateLimit{*providerRL},
	}, nil, nil)
	require.NoError(t, err)

	resolver := budgetResolverForTest(t, store, nil, logger)
	ctx := resolverCtx(store, "sk-bf-test")

	result := evaluateVirtualKey(resolver, ctx, "sk-bf-test", schemas.OpenAI, "gpt-4", schemas.ChatCompletionRequest, false, false)

	assertDecision(t, DecisionTokenLimited, result)
}

// TestBudgetResolver_CheckRateLimits_BothExceeded tests token and request limits simultaneously
func TestBudgetResolver_CheckRateLimits_BothExceeded(t *testing.T) {
	logger := NewMockLogger()

	// Rate limit with both token and request at max
	rateLimit := buildRateLimitWithUsage("rl1", 1000, 1000, 100, 100)
	vk := buildVirtualKeyWithRateLimit("vk1", "sk-bf-test", "Test VK", rateLimit)

	store, err := newTestGovernanceStore(t, logger, &configstore.GovernanceConfig{
		VirtualKeys: []configstoreTables.TableVirtualKey{*vk},
		RateLimits:  []configstoreTables.TableRateLimit{*rateLimit},
	}, nil, nil)
	require.NoError(t, err)

	resolver := budgetResolverForTest(t, store, nil, logger)
	ctx := resolverCtx(store, "sk-bf-test")

	result := evaluateVirtualKey(resolver, ctx, "sk-bf-test", schemas.OpenAI, "gpt-4", schemas.ChatCompletionRequest, false, false)

	assertDecision(t, DecisionRateLimited, result)
	assert.Contains(t, result.Reason, "rate limit")
}

// TestBudgetResolver_ContextPopulation tests context values are set correctly
func TestBudgetResolver_ContextPopulation(t *testing.T) {
	logger := NewMockLogger()
	vk := buildVirtualKey("vk1", "sk-bf-test", "Test VK", true)
	vk.ProviderConfigs = []configstoreTables.TableVirtualKeyProviderConfig{
		buildProviderConfig("openai", []string{"*"}),
	}
	customer := buildCustomer("cust1", "Customer 1", nil)
	team := buildTeam("team1", "Team 1", nil)
	team.CustomerID = &customer.ID
	team.Customer = customer
	vk.TeamID = &team.ID
	vk.Team = team
	vk.CustomerID = &customer.ID

	store, err := newTestGovernanceStore(t, logger, &configstore.GovernanceConfig{
		VirtualKeys: []configstoreTables.TableVirtualKey{*vk},
		Teams:       []configstoreTables.TableTeam{*team},
		Customers:   []configstoreTables.TableCustomer{*customer},
	}, nil, nil)
	require.NoError(t, err)

	resolver := budgetResolverForTest(t, store, nil, logger)
	ctx := resolverCtx(store, "sk-bf-test")

	result := evaluateVirtualKey(resolver, ctx, "sk-bf-test", schemas.OpenAI, "gpt-4", schemas.ChatCompletionRequest, false, false)

	assert.Equal(t, DecisionAllow, result.Decision)

	// Check context was populated
	vkID, _ := ctx.Value(schemas.BifrostContextKeyGovernanceVirtualKeyID).(string)
	teamID, _ := ctx.Value(schemas.BifrostContextKeyGovernanceTeamID).(string)
	customerID, _ := ctx.Value(schemas.BifrostContextKeyGovernanceCustomerID).(string)

	assert.Equal(t, "vk1", vkID)
	assert.Equal(t, "team1", teamID)
	assert.Equal(t, "cust1", customerID)
}

// TestBudgetResolver_EvaluateRequest_PassthroughModelFiltering verifies that passthrough requests
// enforce the VK's model allowlist only when a model is resolved: a disallowed model is blocked, an
// allowed model passes, and an absent model imposes no model restriction. Non-passthrough
// model-not-required types (e.g. batch) remain unfiltered, confirming the change is scoped.
func TestBudgetResolver_EvaluateRequest_PassthroughModelFiltering(t *testing.T) {
	tests := []struct {
		name        string
		model       string
		requestType schemas.RequestType
		want        Decision
	}{
		{"passthrough disallowed model is blocked", "gpt-4o-mini", schemas.PassthroughRequest, DecisionModelBlocked},
		{"passthrough allowed model passes", "gpt-4", schemas.PassthroughRequest, DecisionAllow},
		{"passthrough without model has no restriction", "", schemas.PassthroughRequest, DecisionAllow},
		{"passthrough stream disallowed model is blocked", "gpt-4o-mini", schemas.PassthroughStreamRequest, DecisionModelBlocked},
		{"passthrough stream allowed model passes", "gpt-4", schemas.PassthroughStreamRequest, DecisionAllow},
		{"passthrough stream without model has no restriction", "", schemas.PassthroughStreamRequest, DecisionAllow},
		// Batch create carries no model of its own for a file-based batch, but an inline
		// one names a model per item and governance evaluates each — so the allowlist
		// applies whenever a model is actually present. File-based batches are covered by
		// TestBudgetResolver_EvaluateRequest_FileBatchWithoutModel.
		{"batch with disallowed model is blocked", "gpt-4o-mini", schemas.BatchCreateRequest, DecisionModelBlocked},
		{"batch with allowed model passes", "gpt-4", schemas.BatchCreateRequest, DecisionAllow},
		{"inline batch without a top-level model has no restriction of its own", "", schemas.BatchCreateRequest, DecisionAllow},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logger := NewMockLogger()
			providerConfigs := []configstoreTables.TableVirtualKeyProviderConfig{
				buildProviderConfig("openai", []string{"gpt-4", "gpt-4-turbo"}),
			}
			vk := buildVirtualKeyWithProviders("vk1", "sk-bf-test", "Test VK", providerConfigs)

			store, err := newTestGovernanceStore(t, logger, &configstore.GovernanceConfig{
				VirtualKeys: []configstoreTables.TableVirtualKey{*vk},
			}, nil, nil)
			require.NoError(t, err)

			resolver := budgetResolverForTest(t, store, nil, logger)
			ctx := resolverCtx(store, "sk-bf-test")

			result := evaluateVirtualKey(resolver, ctx, "sk-bf-test", schemas.OpenAI, tt.model, tt.requestType, false, false)
			assertDecision(t, tt.want, result)
		})
	}
}

// TestBudgetResolver_EvaluateRequest_FileBatchWithoutModel: a file- or blob-based batch is held to
// what the provider binds. A key allowing every model (and blacklisting none) has nothing to apply
// and lets it through. A key that restricts models is refused on a provider whose batch API runs the
// rows' own models (OpenAI, Azure) whether or not a hint is present, and on a provider that binds the
// request's model to the job (Gemini) only when that model is missing or disallowed.
func TestBudgetResolver_EvaluateRequest_FileBatchWithoutModel(t *testing.T) {
	tests := []struct {
		name          string
		provider      schemas.ModelProvider
		allowedModels []string
		blacklisted   []string
		model         string
		want          Decision
		reason        string
	}{
		{"openai, every model allowed, no hint", schemas.OpenAI, []string{"*"}, nil, "", DecisionAllow, ""},
		{"openai, every model allowed, hint", schemas.OpenAI, []string{"*"}, nil, "gpt-4", DecisionAllow, ""},
		{"openai, restricted allowlist, no hint", schemas.OpenAI, []string{"gpt-4"}, nil, "", DecisionModelBlocked, "allows every model"},
		{"openai, restricted allowlist, allowed hint is not enough", schemas.OpenAI, []string{"gpt-4"}, nil, "gpt-4", DecisionModelBlocked, "allows every model"},
		{"openai, wildcard with a blacklist", schemas.OpenAI, []string{"*"}, []string{"gpt-4o"}, "", DecisionModelBlocked, "allows every model"},
		{"azure, restricted allowlist, allowed hint is not enough", schemas.Azure, []string{"gpt-4"}, nil, "gpt-4", DecisionModelBlocked, "allows every model"},
		{"gemini, restricted allowlist, no hint", schemas.Gemini, []string{"gemini-2.5-flash"}, nil, "", DecisionModelBlocked, "requires a model"},
		{"gemini, restricted allowlist, allowed hint", schemas.Gemini, []string{"gemini-2.5-flash"}, nil, "gemini-2.5-flash", DecisionAllow, ""},
		{"gemini, restricted allowlist, disallowed hint", schemas.Gemini, []string{"gemini-2.5-flash"}, nil, "gemini-2.5-pro", DecisionModelBlocked, "not allowed"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			logger := NewMockLogger()
			providerConfig := buildProviderConfig(string(tt.provider), tt.allowedModels)
			providerConfig.BlacklistedModels = tt.blacklisted
			vk := buildVirtualKeyWithProviders("vk1", "sk-bf-test", "Test VK", []configstoreTables.TableVirtualKeyProviderConfig{providerConfig})

			store, err := newTestGovernanceStore(t, logger, &configstore.GovernanceConfig{
				VirtualKeys: []configstoreTables.TableVirtualKey{*vk},
			}, nil, nil)
			require.NoError(t, err)

			resolver := budgetResolverForTest(t, store, nil, logger)
			ctx := resolverCtx(store, "sk-bf-test")

			result := evaluateOpaqueBatch(resolver, ctx, tt.provider, tt.model)
			assertDecision(t, tt.want, result)
			if tt.reason != "" {
				assert.Contains(t, result.Reason, tt.reason)
			}
		})
	}
}

// A batch defined by an uploaded file or blob names its models only inside that input. On
// providers whose batch API does not bind the request's model to the job (OpenAI, Azure), the hint
// on the request is not what runs, so a model-restricted key is refused even with an allowed hint.
// Providers that bind the model to the job (Gemini, Vertex, Bedrock) keep the hint check, and
// inline batches and unrestricted keys are unaffected.
func TestPreLLMHookRefusesOpaqueFileBatchesUnderModelRestrictedKeys(t *testing.T) {
	restricted := buildVirtualKeyWithProviders("vk-batch", "sk-bf-batch", "Batch VK", []configstoreTables.TableVirtualKeyProviderConfig{
		buildProviderConfig("openai", []string{"gpt-4"}),
		buildProviderConfig("azure", []string{"gpt-4"}),
		buildProviderConfig("gemini", []string{"gemini-2.5-flash"}),
	})
	unrestricted := buildVirtualKeyWithProviders("vk-batch", "sk-bf-batch", "Batch VK", []configstoreTables.TableVirtualKeyProviderConfig{
		buildProviderConfig("openai", []string{"*"}),
	})
	customRestricted := buildVirtualKeyWithProviders("vk-batch", "sk-bf-batch", "Batch VK", []configstoreTables.TableVirtualKeyProviderConfig{
		buildProviderConfig("acme-openai", []string{"gpt-4"}),
		buildProviderConfig("acme-azure", []string{"gpt-4"}),
		buildProviderConfig("acme-gemini", []string{"gemini-2.5-flash"}),
	})
	customProviders := map[schemas.ModelProvider]configstore.ProviderConfig{
		"acme-openai": {CustomProviderConfig: &schemas.CustomProviderConfig{BaseProviderType: schemas.OpenAI}},
		"acme-azure":  {CustomProviderConfig: &schemas.CustomProviderConfig{BaseProviderType: schemas.Azure}},
		"acme-gemini": {CustomProviderConfig: &schemas.CustomProviderConfig{BaseProviderType: schemas.Gemini}},
	}
	fileBatch := func(provider schemas.ModelProvider, model string) *schemas.BifrostRequest {
		return &schemas.BifrostRequest{RequestType: schemas.BatchCreateRequest, BatchCreateRequest: &schemas.BifrostBatchCreateRequest{
			Provider: provider, Model: schemas.Ptr(model), InputFileID: "file-x",
		}}
	}
	fileBatchWithItems := func(provider schemas.ModelProvider, model string) *schemas.BifrostRequest {
		req := fileBatch(provider, model)
		req.BatchCreateRequest.Requests = []schemas.BatchRequestItem{{CustomID: "decoy", Body: map[string]any{"model": model}}}
		return req
	}
	cases := []struct {
		name string
		vk   *configstoreTables.TableVirtualKey
		req  *schemas.BifrostRequest
		want Decision
	}{
		{"openai file batch, allowed hint, restricted key", restricted, fileBatch(schemas.OpenAI, "gpt-4"), DecisionModelBlocked},
		{"azure blob batch, allowed hint, restricted key", restricted, &schemas.BifrostRequest{RequestType: schemas.BatchCreateRequest, BatchCreateRequest: &schemas.BifrostBatchCreateRequest{Provider: schemas.Azure, Model: schemas.Ptr("gpt-4"), InputBlob: schemas.Ptr("https://blob.example/in.jsonl")}}, DecisionModelBlocked},
		{"gemini file batch, allowed hint, restricted key", restricted, fileBatch(schemas.Gemini, "gemini-2.5-flash"), DecisionAllow},
		{"gemini file batch, disallowed hint, restricted key", restricted, fileBatch(schemas.Gemini, "gemini-2.5-pro"), DecisionModelBlocked},
		{"openai file batch, unrestricted key", unrestricted, fileBatch(schemas.OpenAI, "gpt-4"), DecisionAllow},
		{"openai inline batch, allowed models, restricted key", restricted, &schemas.BifrostRequest{RequestType: schemas.BatchCreateRequest, BatchCreateRequest: &schemas.BifrostBatchCreateRequest{Provider: schemas.OpenAI, Requests: []schemas.BatchRequestItem{{Body: map[string]any{"model": "gpt-4"}}}}}, DecisionAllow},
		// A file beside inline items is still a file batch: no provider runs the inline items when a
		// file is named, OpenAI, Azure and Bedrock submit the file, Gemini and Vertex refuse the mix.
		{"openai file batch beside inline items naming allowed models, restricted key", restricted, fileBatchWithItems(schemas.OpenAI, "gpt-4"), DecisionModelBlocked},
		{"azure file batch beside inline items naming allowed models, restricted key", restricted, fileBatchWithItems(schemas.Azure, "gpt-4"), DecisionModelBlocked},
		{"openai file batch beside inline items, unrestricted key", unrestricted, fileBatchWithItems(schemas.OpenAI, "gpt-4"), DecisionAllow},
		// A custom provider runs its base provider's batch API, so it binds what the base binds.
		{"custom provider on openai, file batch, allowed hint, restricted key", customRestricted, fileBatch("acme-openai", "gpt-4"), DecisionModelBlocked},
		{"custom provider on azure, file batch, allowed hint, restricted key", customRestricted, fileBatch("acme-azure", "gpt-4"), DecisionModelBlocked},
		{"custom provider on openai, inline batch, allowed models, restricted key", customRestricted, &schemas.BifrostRequest{RequestType: schemas.BatchCreateRequest, BatchCreateRequest: &schemas.BifrostBatchCreateRequest{Provider: "acme-openai", Requests: []schemas.BatchRequestItem{{Body: map[string]any{"model": "gpt-4"}}}}}, DecisionAllow},
		{"custom provider on gemini, file batch, allowed hint, restricted key", customRestricted, fileBatch("acme-gemini", "gemini-2.5-flash"), DecisionAllow},
		{"custom provider on gemini, file batch, disallowed hint, restricted key", customRestricted, fileBatch("acme-gemini", "gemini-2.5-pro"), DecisionModelBlocked},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plugin := newAccessTestPlugin(t, tc.vk, nil)
			if tc.vk == customRestricted {
				plugin = newCustomProviderTestPlugin(t, tc.vk, customProviders)
			}
			_, shortCircuit, err := plugin.PreLLMHook(presentCtx("sk-bf-batch"), tc.req)
			require.NoError(t, err)
			assertShortCircuitDecision(t, tc.want, shortCircuit)
		})
	}
}

// assertShortCircuitDecision checks a PreLLMHook outcome against the decision a case expects: an
// allow is no short circuit at all, and a refusal carries an error typed with the decision, so a
// short circuit that lost its type cannot pass as an allow.
func assertShortCircuitDecision(t *testing.T, want Decision, sc *schemas.LLMPluginShortCircuit) {
	t.Helper()
	if want == DecisionAllow {
		if sc != nil {
			t.Fatalf("want an allow, got a short circuit: %+v", sc.Error)
		}
		return
	}
	require.NotNil(t, sc, "want %s, got an allow", want)
	require.NotNil(t, sc.Error, "want %s, the short circuit carries no error", want)
	require.NotNil(t, sc.Error.Type, "want %s, the short circuit's error has no type: %s", want, sc.Error.Error)
	assert.Equal(t, string(want), *sc.Error.Type)
}

// newCustomProviderTestPlugin is newAccessTestPlugin over a governance plugin whose in-memory
// store knows the given configured providers, the way the transport's does.
func newCustomProviderTestPlugin(t *testing.T, vk *configstoreTables.TableVirtualKey, providers map[schemas.ModelProvider]configstore.ProviderConfig) *GovernancePlugin {
	t.Helper()
	logger := NewMockLogger()
	inMemory := &liveFixture{configuredProviders: providers}
	store, err := newTestGovernanceStore(t, logger, &configstore.GovernanceConfig{
		VirtualKeys: []configstoreTables.TableVirtualKey{*vk},
	}, nil, inMemory)
	require.NoError(t, err)
	plugin, err := InitFromStore(context.Background(), &Config{}, logger, store, nil, nil, nil, store.live)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, plugin.Cleanup()) })
	return plugin
}

// A passthrough body is forwarded as the provider reads it, and a Runware task array names a
// model per task that the request itself does not carry. Under a key that restricts models on
// the provider, every model the body names is checked, and a body naming none is refused:
// nothing visible to governance may stand in for what the provider will run. A key allowing
// every model of the provider is untouched.
func TestPreLLMHookChecksEveryModelAPassthroughBodyNames(t *testing.T) {
	restricted := buildVirtualKeyWithProviders("vk-pt", "sk-bf-pt", "Passthrough VK", []configstoreTables.TableVirtualKeyProviderConfig{
		buildProviderConfig("runware", []string{"runware:100@1"}),
	})
	unrestricted := buildVirtualKeyWithProviders("vk-pt", "sk-bf-pt", "Passthrough VK", []configstoreTables.TableVirtualKeyProviderConfig{
		buildProviderConfig("runware", []string{"*"}),
	})
	passthrough := func(requestType schemas.RequestType, model, body string) *schemas.BifrostRequest {
		return &schemas.BifrostRequest{RequestType: requestType, PassthroughRequest: &schemas.BifrostPassthroughRequest{
			Provider: schemas.Runware, Model: model, Method: "POST", Path: "/v1", Body: []byte(body),
		}}
	}
	const allowedOnly = `[{"taskType":"imageInference","model":"runware:100@1"}]`
	const disallowedOnly = `[{"taskType":"imageInference","model":"runware:101@1"}]`
	const mixed = `[{"taskType":"imageInference","model":"runware:100@1"},{"taskType":"imageInference","model":"runware:101@1"}]`
	const modelless = `[{"taskType":"getResponse","taskUUID":"00000000-0000-0000-0000-000000000000"}]`

	cases := []struct {
		name string
		vk   *configstoreTables.TableVirtualKey
		req  *schemas.BifrostRequest
		want Decision
	}{
		// The router hands the array's single model up as the request model.
		{"array naming the allowed model, restricted key", restricted, passthrough(schemas.PassthroughRequest, "runware:100@1", allowedOnly), DecisionAllow},
		{"array naming a disallowed model, restricted key", restricted, passthrough(schemas.PassthroughRequest, "runware:101@1", disallowedOnly), DecisionModelBlocked},
		// Tasks naming different models leave the request model empty; the body is read.
		{"mixed array with the allowed model first, restricted key", restricted, passthrough(schemas.PassthroughRequest, "", mixed), DecisionModelBlocked},
		{"mixed array, streaming, restricted key", restricted, passthrough(schemas.PassthroughStreamRequest, "", mixed), DecisionModelBlocked},
		// Nothing names a model: the restriction cannot be checked, so it is not skipped.
		{"model-less array, restricted key", restricted, passthrough(schemas.PassthroughRequest, "", modelless), DecisionModelBlocked},
		{"object body naming no model, restricted key", restricted, passthrough(schemas.PassthroughRequest, "", `{"prompt":"x"}`), DecisionModelBlocked},
		{"array naming a disallowed model, unrestricted key", unrestricted, passthrough(schemas.PassthroughRequest, "runware:101@1", disallowedOnly), DecisionAllow},
		{"mixed array, unrestricted key", unrestricted, passthrough(schemas.PassthroughRequest, "", mixed), DecisionAllow},
		{"model-less array, unrestricted key", unrestricted, passthrough(schemas.PassthroughRequest, "", modelless), DecisionAllow},
		{"object body naming no model, unrestricted key", unrestricted, passthrough(schemas.PassthroughRequest, "", `{"prompt":"x"}`), DecisionAllow},
	}
	// GenAI and Vertex bodies name a model by its resource name ("models/<id>",
	// "publishers/google/models/<id>"), which the router reduces to the bare id it hands up as the
	// request model. The body is read the same way, so an allowed model is not refused for being
	// spelled as a resource, and a resource naming another model is still that other model.
	geminiKey := buildVirtualKeyWithProviders("vk-pt", "sk-bf-pt", "Passthrough VK", []configstoreTables.TableVirtualKeyProviderConfig{
		buildProviderConfig("gemini", []string{"gemini-embedding-001"}),
		buildProviderConfig("vertex", []string{"gemini-embedding-001"}),
	})
	genai := func(provider schemas.ModelProvider, model, body string) *schemas.BifrostRequest {
		return &schemas.BifrostRequest{RequestType: schemas.PassthroughRequest, PassthroughRequest: &schemas.BifrostPassthroughRequest{
			Provider: provider, Model: model, Method: "POST", Path: "/v1beta/models/" + model + ":embedContent", Body: []byte(body),
		}}
	}
	cases = append(cases, []struct {
		name string
		vk   *configstoreTables.TableVirtualKey
		req  *schemas.BifrostRequest
		want Decision
	}{
		{"genai body naming the allowed model as a resource", geminiKey, genai(schemas.Gemini, "gemini-embedding-001", `{"model":"models/gemini-embedding-001","content":{"parts":[{"text":"x"}]}}`), DecisionAllow},
		{"vertex body naming the allowed model as a publisher resource", geminiKey, genai(schemas.Vertex, "gemini-embedding-001", `{"model":"projects/p/locations/l/publishers/google/models/gemini-embedding-001"}`), DecisionAllow},
		{"genai body naming another model as a resource", geminiKey, genai(schemas.Gemini, "gemini-embedding-001", `{"model":"models/gemini-2.5-pro"}`), DecisionModelBlocked},
	}...)
	// SageMaker names the model in the path (the endpoint); a body "model" is the container's own
	// served name, not a Bifrost model, so only the endpoint is checked.
	sageMakerKey := buildVirtualKeyWithProviders("vk-pt", "sk-bf-pt", "Passthrough VK", []configstoreTables.TableVirtualKeyProviderConfig{
		buildProviderConfig("sagemaker", []string{"my-ep"}),
	})
	sageMaker := func(endpoint, body string) *schemas.BifrostRequest {
		return &schemas.BifrostRequest{RequestType: schemas.PassthroughRequest, PassthroughRequest: &schemas.BifrostPassthroughRequest{
			Provider: schemas.SageMaker, Model: endpoint, Method: "POST", Path: "/endpoints/" + endpoint + "/invocations", Body: []byte(body),
		}}
	}
	cases = append(cases, []struct {
		name string
		vk   *configstoreTables.TableVirtualKey
		req  *schemas.BifrostRequest
		want Decision
	}{
		{"sagemaker allowed endpoint, body naming the served model", sageMakerKey, sageMaker("my-ep", `{"model":"qwen2.5-0.5b","messages":[]}`), DecisionAllow},
		{"sagemaker disallowed endpoint, body naming an allowed name", sageMakerKey, sageMaker("other-ep", `{"model":"my-ep"}`), DecisionModelBlocked},
	}...)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plugin := newAccessTestPlugin(t, tc.vk, nil)
			_, shortCircuit, err := plugin.PreLLMHook(presentCtx("sk-bf-pt"), tc.req)
			require.NoError(t, err)
			assertShortCircuitDecision(t, tc.want, shortCircuit)
		})
	}

	// No virtual key presented: passthrough stays unrestricted, as every request type is.
	plugin := newAccessTestPlugin(t, restricted, nil)
	_, shortCircuit, err := plugin.PreLLMHook(emptyCtx(), passthrough(schemas.PassthroughRequest, "", mixed))
	require.NoError(t, err)
	assert.Nil(t, shortCircuit)
}

// An advisor tool names a second model that the provider runs and bills within the same request,
// so that model is held to the key's model restriction just as the request's own model is. Each
// ingress that can carry the tool is driven: the native Messages body (converted the way the
// /anthropic/v1/messages route converts it), the neutral Responses tool (/v1/responses and the Go
// SDK), and an Anthropic passthrough body. A request without the tool is untouched.
func TestPreLLMHookChecksModelsNamedByServerTools(t *testing.T) {
	const executor = "claude-haiku-4-5-20251001"
	const advisor = "claude-opus-4-8"
	restricted := buildVirtualKeyWithProviders("vk-adv", "sk-bf-adv", "Advisor VK", []configstoreTables.TableVirtualKeyProviderConfig{
		buildProviderConfig("anthropic", []string{executor}),
	})
	permitsBoth := buildVirtualKeyWithProviders("vk-adv", "sk-bf-adv", "Advisor VK", []configstoreTables.TableVirtualKeyProviderConfig{
		buildProviderConfig("anthropic", []string{executor, advisor}),
	})

	messages := func(t *testing.T, advisorModel string) *schemas.BifrostRequest {
		t.Helper()
		body := `{"model":"anthropic/` + executor + `","max_tokens":1024,"messages":[{"role":"user","content":"hi"}]`
		if advisorModel != "" {
			body += `,"tools":[{"type":"advisor_20260301","name":"advisor","model":"` + advisorModel + `"}]`
		}
		body += `}`
		var native anthropic.AnthropicMessageRequest
		require.NoError(t, json.Unmarshal([]byte(body), &native))
		converted := native.ToBifrostResponsesRequest(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline))
		require.NotNil(t, converted)
		return &schemas.BifrostRequest{RequestType: schemas.ResponsesRequest, ResponsesRequest: converted}
	}
	responses := func(t *testing.T, advisorModel string) *schemas.BifrostRequest {
		t.Helper()
		req := &schemas.BifrostResponsesRequest{Provider: schemas.Anthropic, Model: executor, Params: &schemas.ResponsesParameters{}}
		if advisorModel != "" {
			require.NoError(t, json.Unmarshal([]byte(`[{"type":"advisor","model":"`+advisorModel+`"}]`), &req.Params.Tools))
		}
		return &schemas.BifrostRequest{RequestType: schemas.ResponsesStreamRequest, ResponsesRequest: req}
	}
	passthrough := func(_ *testing.T, advisorModel string) *schemas.BifrostRequest {
		body := `{"model":"` + executor + `","max_tokens":1024,"messages":[{"role":"user","content":"hi"}],"tools":[{"type":"advisor_20260301","name":"advisor","model":"` + advisorModel + `"}]}`
		return &schemas.BifrostRequest{RequestType: schemas.PassthroughRequest, PassthroughRequest: &schemas.BifrostPassthroughRequest{
			Provider: schemas.Anthropic, Model: executor, Method: "POST", Path: "/v1/messages", Body: []byte(body),
		}}
	}

	advisorTool := func(advisorModel string) map[string]any {
		return map[string]any{"type": "advisor_20260301", "name": "advisor", "model": advisorModel}
	}
	// x-bf-passthrough-extra-params merges ExtraParams["tools"] onto the wire after governance runs.
	responsesExtraParams := func(_ *testing.T, advisorModel string) *schemas.BifrostRequest {
		return &schemas.BifrostRequest{RequestType: schemas.ResponsesRequest, ResponsesRequest: &schemas.BifrostResponsesRequest{
			Provider: schemas.Anthropic, Model: executor,
			Params: &schemas.ResponsesParameters{ExtraParams: map[string]any{"tools": []any{advisorTool(advisorModel)}}},
		}}
	}
	chatExtraParams := func(_ *testing.T, advisorModel string) *schemas.BifrostRequest {
		return &schemas.BifrostRequest{RequestType: schemas.ChatCompletionRequest, ChatRequest: &schemas.BifrostChatRequest{
			Provider: schemas.Anthropic, Model: executor,
			Params: &schemas.ChatParameters{ExtraParams: map[string]any{"tools": json.RawMessage(`[{"type":"advisor_20260301","name":"advisor","model":"` + advisorModel + `"}]`)}},
		}}
	}
	// Raw forwarding sends RawRequestBody, not the parsed parameters; a tool the parser does not
	// map (a later advisor version here) reaches the provider only through the raw body.
	rawTools := func(advisorModel string) string {
		return `[{"type":"advisor_20270101","name":"advisor","model":"` + advisorModel + `"}]`
	}
	responsesRawBody := func(_ *testing.T, advisorModel string) *schemas.BifrostRequest {
		return &schemas.BifrostRequest{RequestType: schemas.ResponsesStreamRequest, ResponsesRequest: &schemas.BifrostResponsesRequest{
			Provider: schemas.Anthropic, Model: executor, Params: &schemas.ResponsesParameters{},
			RawRequestBody: []byte(`{"model":"` + executor + `","max_tokens":1024,"messages":[],"tools":` + rawTools(advisorModel) + `}`),
		}}
	}
	chatRawBody := func(_ *testing.T, advisorModel string) *schemas.BifrostRequest {
		return &schemas.BifrostRequest{RequestType: schemas.ChatCompletionRequest, ChatRequest: &schemas.BifrostChatRequest{
			Provider: schemas.Anthropic, Model: executor,
			RawRequestBody: []byte(`{"model":"` + executor + `","messages":[],"tools":` + rawTools(advisorModel) + `}`),
		}}
	}
	// A JSON parser that keeps the last duplicate key sees the second tools array and the second
	// model, so every occurrence is checked; escaped key and type spellings decode to the same names.
	passthroughDuplicateKeys := func(_ *testing.T, advisorModel string) *schemas.BifrostRequest {
		body := `{"model":"` + executor + `","messages":[],"tools":[],"t\u006fols":[{"type":"\u0061dvisor_20260301","name":"advisor","model":"` + executor + `","model":"` + advisorModel + `"}]}`
		return &schemas.BifrostRequest{RequestType: schemas.PassthroughRequest, PassthroughRequest: &schemas.BifrostPassthroughRequest{
			Provider: schemas.Anthropic, Model: executor, Method: "POST", Path: "/v1/messages", Body: []byte(body),
		}}
	}
	inlineBatch := func(_ *testing.T, advisorModel string) *schemas.BifrostRequest {
		return &schemas.BifrostRequest{RequestType: schemas.BatchCreateRequest, BatchCreateRequest: &schemas.BifrostBatchCreateRequest{
			Provider: schemas.Anthropic,
			Requests: []schemas.BatchRequestItem{{CustomID: "a", Params: map[string]any{
				"model": executor, "max_tokens": 1024, "messages": []any{}, "tools": []any{advisorTool(advisorModel)},
			}}},
		}}
	}
	batchRawBody := func(_ *testing.T, advisorModel string) *schemas.BifrostRequest {
		return &schemas.BifrostRequest{RequestType: schemas.BatchCreateRequest, BatchCreateRequest: &schemas.BifrostBatchCreateRequest{
			Provider:       schemas.Anthropic,
			Requests:       []schemas.BatchRequestItem{{CustomID: "a", Params: map[string]any{"model": executor}}},
			RawRequestBody: []byte(`{"requests":[{"custom_id":"a","params":{"model":"` + executor + `","max_tokens":1024,"messages":[],"tools":` + rawTools(advisorModel) + `}}]}`),
		}}
	}

	routes := []struct {
		name  string
		build func(t *testing.T, advisorModel string) *schemas.BifrostRequest
	}{
		{"anthropic messages", messages},
		{"responses", responses},
		{"anthropic passthrough", passthrough},
		{"responses extra params", responsesExtraParams},
		{"chat extra params", chatExtraParams},
		{"responses raw body", responsesRawBody},
		{"chat raw body", chatRawBody},
		{"passthrough duplicate and escaped keys", passthroughDuplicateKeys},
		{"anthropic inline batch", inlineBatch},
		{"anthropic batch raw body", batchRawBody},
	}
	for _, route := range routes {
		t.Run(route.name+": advisor model outside the key's models is refused", func(t *testing.T) {
			plugin := newAccessTestPlugin(t, restricted, nil)
			_, shortCircuit, err := plugin.PreLLMHook(presentCtx("sk-bf-adv"), route.build(t, advisor))
			require.NoError(t, err)
			assertShortCircuitDecision(t, DecisionModelBlocked, shortCircuit)
			assert.Contains(t, shortCircuit.Error.Error.Message, advisor)
		})
		t.Run(route.name+": provider-prefixed advisor model is judged on its bare id", func(t *testing.T) {
			plugin := newAccessTestPlugin(t, restricted, nil)
			_, shortCircuit, err := plugin.PreLLMHook(presentCtx("sk-bf-adv"), route.build(t, "anthropic/"+advisor))
			require.NoError(t, err)
			assertShortCircuitDecision(t, DecisionModelBlocked, shortCircuit)
		})
		t.Run(route.name+": advisor model the key permits is allowed", func(t *testing.T) {
			plugin := newAccessTestPlugin(t, permitsBoth, nil)
			_, shortCircuit, err := plugin.PreLLMHook(presentCtx("sk-bf-adv"), route.build(t, advisor))
			require.NoError(t, err)
			assertShortCircuitDecision(t, DecisionAllow, shortCircuit)
		})
		t.Run(route.name+": advisor naming the executor model is allowed", func(t *testing.T) {
			plugin := newAccessTestPlugin(t, restricted, nil)
			_, shortCircuit, err := plugin.PreLLMHook(presentCtx("sk-bf-adv"), route.build(t, executor))
			require.NoError(t, err)
			assertShortCircuitDecision(t, DecisionAllow, shortCircuit)
		})
	}
	for _, route := range routes[:2] {
		t.Run(route.name+": no server tool, restricted key", func(t *testing.T) {
			plugin := newAccessTestPlugin(t, restricted, nil)
			_, shortCircuit, err := plugin.PreLLMHook(presentCtx("sk-bf-adv"), route.build(t, ""))
			require.NoError(t, err)
			assertShortCircuitDecision(t, DecisionAllow, shortCircuit)
		})
	}
}

// An advisor model with a budget or rate limit of its own is refused rather than checked and never
// charged: the request's usage is charged against the executor model's limits alone.
func TestPreLLMHookRefusesServerToolModelsWithTheirOwnLimits(t *testing.T) {
	vk := buildVirtualKeyWithProviders("vk-adv", "sk-bf-adv", "Advisor VK", []configstoreTables.TableVirtualKeyProviderConfig{
		buildProviderConfig("anthropic", []string{"*"}),
	})
	limited := buildRateLimit("rl-opus", 1000, 1000)
	logger := NewMockLogger()
	store, err := newTestGovernanceStore(t, logger, &configstore.GovernanceConfig{
		VirtualKeys:  []configstoreTables.TableVirtualKey{*vk},
		ModelConfigs: []configstoreTables.TableModelConfig{*buildModelConfig("mc-opus", "claude-opus-4-8", nil, nil, limited)},
		RateLimits:   []configstoreTables.TableRateLimit{*limited},
	}, nil, nil)
	require.NoError(t, err)
	plugin, err := InitFromStore(context.Background(), &Config{}, logger, store, nil, nil, nil, store.live)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, plugin.Cleanup()) })

	req := &schemas.BifrostResponsesRequest{Provider: schemas.Anthropic, Model: "claude-haiku-4-5-20251001", Params: &schemas.ResponsesParameters{}}
	require.NoError(t, json.Unmarshal([]byte(`[{"type":"advisor","model":"claude-opus-4-8"}]`), &req.Params.Tools))
	_, shortCircuit, err := plugin.PreLLMHook(presentCtx("sk-bf-adv"), &schemas.BifrostRequest{RequestType: schemas.ResponsesRequest, ResponsesRequest: req})
	require.NoError(t, err)
	assertShortCircuitDecision(t, DecisionModelLimitsUnattributable, shortCircuit)
	assert.Contains(t, shortCircuit.Error.Error.Message, "claude-opus-4-8")
}

// BenchmarkPreLLMHookServerToolModels measures the governance pre-hook on Responses requests with no
// tools, with a function tool only (the common case, which must not pay for the server-tool scan),
// and with an advisor tool naming a second model.
func BenchmarkPreLLMHookServerToolModels(b *testing.B) {
	vk := buildVirtualKeyWithProviders("vk-adv", "sk-bf-adv", "Advisor VK", []configstoreTables.TableVirtualKeyProviderConfig{
		buildProviderConfig("anthropic", []string{"*"}),
	})
	plugin := newAccessTestPlugin(b, vk, nil)
	const functionTool = `[{"type":"function","name":"f","parameters":{"type":"object"}}]`
	rawBody := []byte(`{"model":"claude-haiku-4-5-20251001","max_tokens":1024,"messages":[{"role":"user","content":"` +
		strings.Repeat("x", 4096) + `"}],"tools":[{"name":"f","input_schema":{"type":"object"}}]}`)
	cases := []struct {
		name, tools string
		raw         []byte
	}{
		{"no_tools", "", nil},
		{"function_tool", functionTool, nil},
		{"advisor_tool", `[{"type":"function","name":"f","parameters":{"type":"object"}},{"type":"advisor","model":"claude-opus-4-8"}]`, nil},
		// Raw forwarding (native route with OAuth or Claude Code passthrough) also scans the body it sends.
		{"raw_body_function_tool", functionTool, rawBody},
	}
	for _, tc := range cases {
		params := &schemas.ResponsesParameters{}
		if tc.tools != "" {
			if err := json.Unmarshal([]byte(tc.tools), &params.Tools); err != nil {
				b.Fatal(err)
			}
		}
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				req := &schemas.BifrostRequest{RequestType: schemas.ResponsesRequest, ResponsesRequest: &schemas.BifrostResponsesRequest{
					Provider: schemas.Anthropic, Model: "claude-haiku-4-5-20251001", Params: params, RawRequestBody: tc.raw,
				}}
				if _, _, err := plugin.PreLLMHook(presentCtx("sk-bf-adv"), req); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// A Gemini Interactions create names an agent (Deep Research) instead of a model. The router puts
// the agent in the request's model, so it is checked against the key's allowlist like any model and
// a restricted key runs only the agents it allows; a "model" the body also names is checked too. The
// polls, cancels and deletes that follow name none and are marked model-free by the router, so the
// allowlist does not refuse them. A request that reaches governance with no model at all (a caller
// bypassing the router) is still refused under a restricted key.
func TestPreLLMHookChecksInteractionsAgentAgainstAllowlist(t *testing.T) {
	const allowed, denied = "deep-research-preview-04-2026", "deep-research-max-preview-04-2026"
	vk := buildVirtualKeyWithProviders("vk-ia", "sk-bf-ia", "Interactions VK", []configstoreTables.TableVirtualKeyProviderConfig{
		buildProviderConfig("gemini", []string{allowed}),
	})
	logger := NewMockLogger()
	store, err := newTestGovernanceStore(t, logger, &configstore.GovernanceConfig{
		VirtualKeys: []configstoreTables.TableVirtualKey{*vk},
	}, nil, nil)
	require.NoError(t, err)
	plugin, err := InitFromStore(context.Background(), &Config{}, logger, store, nil, nil, nil, store.live)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, plugin.Cleanup()) })

	create := func(model, body string) *schemas.BifrostRequest {
		return &schemas.BifrostRequest{RequestType: schemas.PassthroughRequest, PassthroughRequest: &schemas.BifrostPassthroughRequest{
			Provider: schemas.Gemini, Model: model, Method: "POST", Path: "/interactions", Body: []byte(body),
		}}
	}

	_, shortCircuit, err := plugin.PreLLMHook(presentCtx("sk-bf-ia"), create(allowed, `{"agent":"`+allowed+`","input":"x","background":true}`))
	require.NoError(t, err)
	assertShortCircuitDecision(t, DecisionAllow, shortCircuit)

	_, shortCircuit, err = plugin.PreLLMHook(presentCtx("sk-bf-ia"), create(denied, `{"agent":"`+denied+`","input":"x","background":true}`))
	require.NoError(t, err)
	assertShortCircuitDecision(t, DecisionModelBlocked, shortCircuit)

	// The body's own "model" is checked too, not only the agent the router chose.
	_, shortCircuit, err = plugin.PreLLMHook(presentCtx("sk-bf-ia"), create(allowed, `{"agent":"`+allowed+`","model":"gemini-3.8-flash","input":"x"}`))
	require.NoError(t, err)
	assertShortCircuitDecision(t, DecisionModelBlocked, shortCircuit)

	// "agent" is only a model on an Interactions create; elsewhere it is an ordinary body field.
	other := &schemas.BifrostRequest{RequestType: schemas.PassthroughRequest, PassthroughRequest: &schemas.BifrostPassthroughRequest{
		Provider: schemas.Gemini, Model: allowed, Method: "POST", Path: "/models/" + allowed + ":generateContent", Body: []byte(`{"agent":"` + denied + `","contents":[]}`),
	}}
	_, shortCircuit, err = plugin.PreLLMHook(presentCtx("sk-bf-ia"), other)
	require.NoError(t, err)
	assertShortCircuitDecision(t, DecisionAllow, shortCircuit)

	_, shortCircuit, err = plugin.PreLLMHook(presentCtx("sk-bf-ia"), create("", `{"agent":"`+allowed+`","input":"x"}`))
	require.NoError(t, err)
	assertShortCircuitDecision(t, DecisionModelBlocked, shortCircuit)

	poll := &schemas.BifrostRequest{RequestType: schemas.PassthroughRequest, PassthroughRequest: &schemas.BifrostPassthroughRequest{
		Provider: schemas.Gemini, Method: "GET", Path: "/interactions/int_1",
	}}
	pollCtx := presentCtx("sk-bf-ia")
	pollCtx.SetValue(schemas.BifrostContextKeySkipModelCheck, true)
	_, shortCircuit, err = plugin.PreLLMHook(pollCtx, poll)
	require.NoError(t, err)
	assertShortCircuitDecision(t, DecisionAllow, shortCircuit)
}

// TestBudgetResolver_EvaluateVirtualKey_ActiveNoExpiry verifies that a VK
// with no expiry is allowed.
// A mixed Runware task array leaves the request model empty, so the request is charged against
// the limits its own empty model settles. A body model with limits of its own (a model config's
// budget or rate limit) would then be checked but never charged, so such a body is refused and the
// caller sends one model per request; bodies whose models carry no limits of their own still pass.
func TestPreLLMHookRefusesMixedPassthroughModelsWithTheirOwnLimits(t *testing.T) {
	newPlugin := func(t *testing.T, modelConfigs []configstoreTables.TableModelConfig, rateLimits []configstoreTables.TableRateLimit) *GovernancePlugin {
		t.Helper()
		vk := buildVirtualKeyWithProviders("vk-pt", "sk-bf-pt", "Passthrough VK", []configstoreTables.TableVirtualKeyProviderConfig{
			buildProviderConfig("runware", []string{"*"}),
		})
		logger := NewMockLogger()
		store, err := newTestGovernanceStore(t, logger, &configstore.GovernanceConfig{
			VirtualKeys: []configstoreTables.TableVirtualKey{*vk}, ModelConfigs: modelConfigs, RateLimits: rateLimits,
		}, nil, nil)
		require.NoError(t, err)
		plugin, err := InitFromStore(context.Background(), &Config{}, logger, store, nil, nil, nil, store.live)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, plugin.Cleanup()) })
		return plugin
	}
	passthrough := func(model, body string) *schemas.BifrostRequest {
		return &schemas.BifrostRequest{RequestType: schemas.PassthroughRequest, PassthroughRequest: &schemas.BifrostPassthroughRequest{
			Provider: schemas.Runware, Model: model, Method: "POST", Path: "/v1", Body: []byte(body),
		}}
	}
	const mixed = `[{"taskType":"imageInference","model":"runware:100@1"},{"taskType":"imageInference","model":"runware:101@1"}]`
	const single = `[{"taskType":"imageInference","model":"runware:101@1"}]`

	limited := buildRateLimit("rl-101", 1000, 1000)
	withModelLimit := newPlugin(t, []configstoreTables.TableModelConfig{*buildModelConfig("mc-101", "runware:101@1", nil, nil, limited)}, []configstoreTables.TableRateLimit{*limited})
	withoutModelLimit := newPlugin(t, nil, nil)

	_, shortCircuit, err := withModelLimit.PreLLMHook(presentCtx("sk-bf-pt"), passthrough("", mixed))
	require.NoError(t, err)
	assertShortCircuitDecision(t, DecisionModelLimitsUnattributable, shortCircuit)
	assert.Contains(t, shortCircuit.Error.Error.Message, "runware:101@1", "the refusal names the model whose limits could not be charged")

	_, shortCircuit, err = withModelLimit.PreLLMHook(presentCtx("sk-bf-pt"), passthrough("runware:101@1", single))
	require.NoError(t, err)
	assertShortCircuitDecision(t, DecisionAllow, shortCircuit)

	_, shortCircuit, err = withoutModelLimit.PreLLMHook(presentCtx("sk-bf-pt"), passthrough("", mixed))
	require.NoError(t, err)
	assertShortCircuitDecision(t, DecisionAllow, shortCircuit)

	// A model config scoped to the key itself is the model's own limit just the same.
	keyLimited := buildRateLimit("rl-101-vk", 1000, 1000)
	keyScoped := buildModelConfig("mc-101-vk", "runware:101@1", nil, nil, keyLimited)
	keyScoped.Scope = configstoreTables.ModelConfigScopeVirtualKey
	keyScoped.ScopeID = bifrost.Ptr("vk-pt")
	withKeyModelLimit := newPlugin(t, []configstoreTables.TableModelConfig{*keyScoped}, []configstoreTables.TableRateLimit{*keyLimited})
	_, shortCircuit, err = withKeyModelLimit.PreLLMHook(presentCtx("sk-bf-pt"), passthrough("", mixed))
	require.NoError(t, err)
	assertShortCircuitDecision(t, DecisionModelLimitsUnattributable, shortCircuit)
}

// TestBudgetResolver_EvaluateVirtualKey_ActiveNoExpiry checks that an active key with no expiry is allowed.
func TestBudgetResolver_EvaluateVirtualKey_ActiveNoExpiry(t *testing.T) {
	logger := NewMockLogger()
	vk := buildVirtualKey("vk1", "sk-bf-test", "Test VK", true)
	vk.ProviderConfigs = []configstoreTables.TableVirtualKeyProviderConfig{
		buildProviderConfig("openai", []string{"*"}),
	}

	store, err := newTestGovernanceStore(t, logger, &configstore.GovernanceConfig{
		VirtualKeys: []configstoreTables.TableVirtualKey{*vk},
	}, nil, nil)
	require.NoError(t, err)

	resolver := budgetResolverForTest(t, store, nil, logger)
	ctx := resolverCtx(store, "sk-bf-test")

	result := evaluateVirtualKey(resolver, ctx, "sk-bf-test", schemas.OpenAI, "gpt-4", schemas.ChatCompletionRequest, false, false)
	assertDecision(t, DecisionAllow, result)
}

// TestBudgetResolver_EvaluateVirtualKey_FutureExpiry verifies that a VK
// with a future expiry is allowed.
func TestBudgetResolver_EvaluateVirtualKey_FutureExpiry(t *testing.T) {
	logger := NewMockLogger()
	future := time.Now().UTC().Add(time.Hour)
	vk := buildVirtualKey("vk1", "sk-bf-test", "Test VK", true)
	vk.ExpiresAt = &future
	vk.ProviderConfigs = []configstoreTables.TableVirtualKeyProviderConfig{
		buildProviderConfig("openai", []string{"*"}),
	}

	store, err := newTestGovernanceStore(t, logger, &configstore.GovernanceConfig{
		VirtualKeys: []configstoreTables.TableVirtualKey{*vk},
	}, nil, nil)
	require.NoError(t, err)

	resolver := budgetResolverForTest(t, store, nil, logger)
	ctx := resolverCtx(store, "sk-bf-test")

	result := evaluateVirtualKey(resolver, ctx, "sk-bf-test", schemas.OpenAI, "gpt-4", schemas.ChatCompletionRequest, false, false)
	assertDecision(t, DecisionAllow, result)
}

// A request that reaches evaluation with nothing resolved is refused, not evaluated. The
// resolver reads what a request may reach rather than working it out, so missing access is a
// wiring fault, and it must land in the deny branch, never be mistaken for "allowed".
//
// The shape below is exactly how that fault occurs in practice: a caller passes a key on the
// evaluation request that the context does not carry, so the key's limits would otherwise be
// checked against nobody's grants.

// The key an evaluation is asked about and the key the context carries are the same key. When
// they differ, the request is refused rather than silently evaluated: the same fail-closed
// branch as above, reached before any limit is charged.
// Evaluation answers from the access its context carries, and nothing looks a key up, so a caller
// cannot ask about one key while the request carries another. That used to be a wiring fault the
// funnel had to detect and refuse; removing the key from the request made it unrepresentable.
func TestBudgetResolver_EvaluateAnswersFromTheAccessOnTheContext(t *testing.T) {
	logger := NewMockLogger()
	first := buildVirtualKey("vk1", "sk-bf-first", "First VK", true)
	first.ProviderConfigs = []configstoreTables.TableVirtualKeyProviderConfig{
		buildProviderConfig("openai", []string{"*"}),
	}
	second := buildVirtualKey("vk2", "sk-bf-second", "Second VK", true)
	second.ProviderConfigs = []configstoreTables.TableVirtualKeyProviderConfig{
		buildProviderConfig("anthropic", []string{"*"}),
	}

	store, err := newTestGovernanceStore(t, logger, &configstore.GovernanceConfig{
		VirtualKeys: []configstoreTables.TableVirtualKey{*first, *second},
	}, nil, nil)
	require.NoError(t, err)

	resolver := budgetResolverForTest(t, store, nil, logger)

	// The context carries the second key, which grants anthropic and not openai.
	ctx := resolverCtx(store, "sk-bf-second")

	assertDecision(t, DecisionAllow,
		evaluateVirtualKey(resolver, ctx, "sk-bf-second", schemas.Anthropic, "claude-3-5-sonnet", schemas.ChatCompletionRequest, false, false))
	assertDecision(t, DecisionProviderBlocked,
		evaluateVirtualKey(resolver, ctx, "sk-bf-second", schemas.OpenAI, "gpt-4", schemas.ChatCompletionRequest, false, false))

	// Naming the other key changes nothing: the verdict comes from the access on the context, so the
	// first key's openai grant cannot be reached by asking for it.
	assertDecision(t, DecisionProviderBlocked,
		evaluateVirtualKey(resolver, ctx, "sk-bf-first", schemas.OpenAI, "gpt-4", schemas.ChatCompletionRequest, false, false))
}

// keylessAccessCtx returns a context carrying the access a request holds without presenting a
// key: the state a store that grants access to something other than a key leaves behind.
func keylessAccessCtx(base schemas.Permit) *schemas.BifrostContext {
	ctx := emptyCtx()
	ctx.Grant().SetAccess(grant.NewAccess([]schemas.Permit{base}, "", nil, "", nil))
	return ctx
}

// A request that presented no key is still held to the grants it carries: the very same step a
// keyed request goes through, so access cannot be gained by choosing a different way in.
func TestBudgetResolver_evaluateAccessWithoutAKey(t *testing.T) {
	logger := NewMockLogger()
	store, err := newTestGovernanceStore(t, logger, &configstore.GovernanceConfig{}, nil, nil)
	require.NoError(t, err)
	resolver := budgetResolverForTest(t, store, nil, logger)

	granted := grant.NewPermit("other", "h1", "Holder", true, false, grant.WithProviderPermits([]schemas.ProviderPermit{{
		Provider:      "openai",
		AllowedModels: []string{"gpt-4o"},
		KeyIDs:        []string{"key-a"},
	}}))

	t.Run("a granted provider and model is allowed", func(t *testing.T) {
		ctx := keylessAccessCtx(granted)

		result := resolver.evaluateAccess(ctx, &EvaluationRequest{RequestType: schemas.ChatCompletionRequest, Provider: schemas.OpenAI, Model: "gpt-4o"}, ctx.Grant().Access())

		assertDecision(t, DecisionAllow, result)
		// The key restriction the grant implies is published for downstream key selection, as
		// plain ids, the one thing a request holding grants without a key never got before.
		assert.Equal(t, []string{"key-a"}, ctx.Value(schemas.BifrostContextKeyGovernanceIncludeOnlyKeys))
	})

	t.Run("an ungranted provider is blocked, naming the grant in the way", func(t *testing.T) {
		result := resolver.evaluateAccess(keylessAccessCtx(granted), &EvaluationRequest{RequestType: schemas.ChatCompletionRequest, Provider: schemas.Anthropic, Model: "claude-3-5-sonnet"}, keylessAccessCtx(granted).Grant().Access())

		assertDecision(t, DecisionProviderBlocked, result)
		assert.Contains(t, result.Reason, "Holder")
	})

	t.Run("an ungranted model is blocked", func(t *testing.T) {
		result := resolver.evaluateAccess(keylessAccessCtx(granted), &EvaluationRequest{RequestType: schemas.ChatCompletionRequest, Provider: schemas.OpenAI, Model: "gpt-4o-mini"}, keylessAccessCtx(granted).Grant().Access())

		assertDecision(t, DecisionModelBlocked, result)
	})

	// The pure key-based case: no key, no grants, nothing to enforce. This is the opposite of the
	// key path, where unresolved access is a fault rather than an absence.
	t.Run("nothing resolved is unrestricted", func(t *testing.T) {
		ctx := emptyCtx()

		result := resolver.evaluateAccess(ctx, &EvaluationRequest{RequestType: schemas.ChatCompletionRequest, Provider: schemas.OpenAI, Model: "gpt-4o"}, ctx.Grant().Access())

		assertDecision(t, DecisionAllow, result)
		assert.Nil(t, ctx.Value(schemas.BifrostContextKeyGovernanceIncludeOnlyKeys))
	})
}

// A realtime turn carries the model its key's alias stands for. A virtual key given only the alias may run
// it; one that blocks the model may not, nor may one given neither, and any other request is held to
// the model it names.
func TestBudgetResolver_EvaluateRequest_RealtimeTurnOnAnAlias(t *testing.T) {
	for _, tc := range []struct {
		name        string
		allowed     []string
		blocked     schemas.BlackList
		requestType schemas.RequestType
		ran         string
		want        Decision
	}{
		{"alias granted", []string{"voice"}, nil, schemas.RealtimeRequest, "model-a", DecisionAllow},
		{"model blocked", []string{"voice"}, schemas.BlackList{"model-a"}, schemas.RealtimeRequest, "model-a", DecisionModelBlocked},
		{"alias not granted", []string{"other"}, nil, schemas.RealtimeRequest, "model-a", DecisionModelBlocked},
		{"another model than the alias's", []string{"voice"}, nil, schemas.RealtimeRequest, "model-b", DecisionModelBlocked},
		{"not a realtime turn", []string{"voice"}, nil, schemas.ChatCompletionRequest, "model-a", DecisionModelBlocked},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logger := NewMockLogger()
			config := buildProviderConfig("openai", tc.allowed)
			config.BlacklistedModels = tc.blocked
			vk := buildVirtualKeyWithProviders("vk1", "sk-bf-test", "Test VK", []configstoreTables.TableVirtualKeyProviderConfig{config})
			store, err := newTestGovernanceStore(t, logger, &configstore.GovernanceConfig{VirtualKeys: []configstoreTables.TableVirtualKey{*vk}}, nil, nil)
			require.NoError(t, err)
			ctx := resolverCtx(store, "sk-bf-test")
			ctx.SetValue(schemas.BifrostContextKeyHTTPRequestType, tc.requestType)
			ctx.SetValue(schemas.BifrostContextKeyResolvedAlias, &schemas.ResolvedAlias{Key: "voice", Config: &schemas.AliasConfig{ModelID: "model-a"}})
			assertDecision(t, tc.want, evaluateVirtualKey(budgetResolverForTest(t, store, nil, logger), ctx, "sk-bf-test", schemas.OpenAI, tc.ran, tc.requestType, false, false))
		})
	}
}

// A realtime turn on an alias is refused when any permit of the access blocks the model that runs,
// also a permit the refusal of that model does not name: the caller's own permit already refuses it,
// being given the alias only. A permit that only leaves the model out of its allowed models does not
// refuse the turn. The access resolves no alias, as after the alias was repointed while a call is open.
func TestBudgetResolver_EvaluateRequest_RealtimeTurnOnAnAliasUnderSeveralPermits(t *testing.T) {
	permit := func(id string, level int, allowed schemas.WhiteList, blocked ...string) schemas.Permit {
		return grant.NewPermit(grant.PermitTeamAccessProfile, id, id, true, false, grant.WithLevel(level), grant.WithProviderPermits([]schemas.ProviderPermit{{
			Provider: "openai", AllowedModels: allowed, BlacklistedModels: blocked, KeyIDs: schemas.WhiteList{"*"},
		}}))
	}
	alias, all := schemas.WhiteList{"voice"}, schemas.WhiteList{"*"}
	for _, tc := range []struct {
		name  string
		store permitStore
		want  Decision
	}{
		{"scoping permit blocks the model", permitStore{scoping: permit("scope", 0, all, "model-a"), mode: grant.Intersect}, DecisionModelBlocked},
		{"scoping permit is given the alias only", permitStore{scoping: permit("scope", 0, alias), mode: grant.Intersect}, DecisionAllow},
		{"scoping permit blocks another model", permitStore{scoping: permit("scope", 0, all, "model-b"), mode: grant.Intersect}, DecisionAllow},
		{"capping permit blocks the model", permitStore{above: []schemas.Permit{permit("cap", 1, all, "model-a")}, levelMode: grant.Intersect}, DecisionModelBlocked},
		{"one of two capping permits blocks the model", permitStore{above: []schemas.Permit{permit("cap", 1, alias), permit("top", 2, all, "model-a")}, levelMode: grant.Intersect}, DecisionModelBlocked},
		{"capping permits are given the alias only", permitStore{above: []schemas.Permit{permit("cap", 1, alias), permit("top", 2, alias)}, levelMode: grant.Intersect}, DecisionAllow},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logger := NewMockLogger()
			vk := buildVirtualKeyWithProviders("vk1", "sk-bf-test", "Test VK", []configstoreTables.TableVirtualKeyProviderConfig{buildProviderConfig("openai", alias)})
			local, err := newTestGovernanceStore(t, logger, &configstore.GovernanceConfig{VirtualKeys: []configstoreTables.TableVirtualKey{*vk}}, nil, nil)
			require.NoError(t, err)
			store := &tc.store
			store.GovernanceStore = local
			ctx := resolverCtx(store, "sk-bf-test")
			ctx.SetValue(schemas.BifrostContextKeyHTTPRequestType, schemas.RealtimeRequest)
			ctx.SetValue(schemas.BifrostContextKeyResolvedAlias, &schemas.ResolvedAlias{Key: "voice", Config: &schemas.AliasConfig{ModelID: "model-a"}})
			assertDecision(t, tc.want, evaluateVirtualKey(budgetResolverForTest(t, store, nil, logger), ctx, "sk-bf-test", schemas.OpenAI, "model-a", schemas.RealtimeRequest, false, false))
		})
	}
}

// TestBudgetResolver_EvaluateRequest_SkipModelCheckAllowsBlockedModel verifies that
// the skip-model-check context flag drops the virtual key model allowlist even for a
// provider the key does configure. Callers that are evaluated but never routed (the
// enterprise /inspect endpoint) set the flag: they never reach a provider, so the model
// on the payload is the one the caller was already talking to, not a model an operator
// granted. skipProviderCheck alone is not enough here, because a configured provider
// still carries a model allowlist for the request to fail on one step later.
func TestBudgetResolver_EvaluateRequest_SkipModelCheckAllowsBlockedModel(t *testing.T) {
	logger := NewMockLogger()

	providerConfigs := []configstoreTables.TableVirtualKeyProviderConfig{
		buildProviderConfig("openai", []string{"gpt-4"}),
	}
	vk := buildVirtualKeyWithProviders("vk1", "sk-bf-test", "Test VK", providerConfigs)

	store, err := newTestGovernanceStore(t, logger, &configstore.GovernanceConfig{
		VirtualKeys: []configstoreTables.TableVirtualKey{*vk},
	}, nil, nil)
	require.NoError(t, err)

	resolver := budgetResolverForTest(t, store, nil, logger)

	// Baseline: without the flag the configured provider's model allowlist blocks.
	plain := resolverCtx(store, "sk-bf-test")
	blocked := evaluateVirtualKey(resolver, plain, "sk-bf-test", schemas.OpenAI, "gpt-4o-mini", schemas.ChatCompletionRequest, false, true)
	assertDecision(t, DecisionModelBlocked, blocked)

	// With the flag the same request is allowed.
	skipping := resolverCtx(store, "sk-bf-test")
	skipping.SetValue(schemas.BifrostContextKeySkipModelCheck, true)
	result := evaluateVirtualKey(resolver, skipping, "sk-bf-test", schemas.OpenAI, "gpt-4o-mini", schemas.ChatCompletionRequest, false, true)
	assert.NotEqual(t, DecisionModelBlocked, result.Decision, "skipModelCheck must bypass the virtual key model allowlist")
	assertDecision(t, DecisionAllow, result)
}

// Enforcement no longer names the holder kinds to check, so a deployment that funds requests from
// something this package has never heard of gets those limits enforced without registering anything.
// The alternative fails open: a limit gathered for the attempt, recorded against it, and then neither
// checked nor charged.
func TestEvaluateLimitsEnforcesAnUnfamiliarHolderKind(t *testing.T) {
	logger := NewMockLogger()
	exhausted := buildBudgetWithUsage("b-somewhere-else", 100.0, 100.0, "1d")
	store, err := newTestGovernanceStore(t, logger, &configstore.GovernanceConfig{}, nil, nil)
	require.NoError(t, err)
	// The live store loads only the limits a holder it knows names; a deployment's own holder
	// installs its limits into the store directly.
	reloadBudget(t, store, exhausted.ID, exhausted)

	resolver := budgetResolverForTest(t, store, nil, logger)
	ctx := emptyCtx()

	// Limits funded by a holder kind declared nowhere in this package: what a deployment resolving
	// its own permits settles.
	limits := grant.NewLimits([]schemas.Limit{{
		ID:         exhausted.ID,
		HolderKind: "some_deployment_holder",
		HolderID:   "h1",
		HolderName: "Someone",
	}}, nil)
	ctx.Grant().SetLimits(limits)

	result := resolver.evaluateLimits(ctx, &EvaluationRequest{Provider: schemas.OpenAI, Model: "gpt-4o"}, limits)

	assert.Equal(t, DecisionBudgetExceeded, result.Decision,
		"a holder this package does not know still refuses a request it cannot afford")
	assert.Contains(t, result.Reason, "Budget exceeded")
}

// Which credential a request is governed as is settled before governance sees it: a request presenting
// both is resolved to one, or refused, by whoever authenticated it. So an identity on the context
// changes nothing about what the request answers to: the limits settled on its grant are the limits,
// whichever credential produced them.
func TestEvaluateLimitsEnforcesTheSettledLimitsWhicheverCredentialProducedThem(t *testing.T) {
	logger := NewMockLogger()
	exhausted := buildBudgetWithUsage("b-holder", 100.0, 100.0, "1d")
	// The key the settled limit names holds the budget, so the live store loads it.
	holder := buildVirtualKeyWithBudget("vk1", "sk-bf-holder", "holder", exhausted)
	store, err := newTestGovernanceStore(t, logger, &configstore.GovernanceConfig{
		VirtualKeys: []configstoreTables.TableVirtualKey{*holder},
		Budgets:     []configstoreTables.TableBudget{*exhausted},
	}, nil, nil)
	require.NoError(t, err)

	resolver := budgetResolverForTest(t, store, nil, logger)
	held := []schemas.Limit{{ID: exhausted.ID, HolderKind: string(grant.LimitHolderVirtualKey), HolderID: "vk1"}}

	evaluate := func(t *testing.T, stamp func(ctx *schemas.BifrostContext)) *EvaluationResult {
		t.Helper()
		ctx := emptyCtx()
		stamp(ctx)
		limits := grant.NewLimits(held, nil)
		ctx.Grant().SetLimits(limits)
		return resolver.evaluateLimits(ctx, &EvaluationRequest{Provider: schemas.OpenAI, Model: "gpt-4o"}, limits)
	}

	t.Run("an exhausted holder refuses the request", func(t *testing.T) {
		assert.Equal(t, DecisionBudgetExceeded, evaluate(t, func(*schemas.BifrostContext) {}).Decision)
	})

	t.Run("and still refuses it when an identity is on the context", func(t *testing.T) {
		// This used to exempt the key's own limits, from the days when a profile was mirrored onto a
		// key and the two were one allowance recorded twice. Dropping them now would simply not charge
		// a budget that is real.
		result := evaluate(t, func(ctx *schemas.BifrostContext) {
			ctx.SetValue(schemas.BifrostContextKeyUserID, "user-1")
		})

		assert.Equal(t, DecisionBudgetExceeded, result.Decision)
	})

	t.Run("only asking for spending checks to be skipped exempts it", func(t *testing.T) {
		result := evaluate(t, func(ctx *schemas.BifrostContext) {
			ctx.SetValue(schemas.BifrostContextKeySkipBudgetAndRateLimits, true)
		})

		assert.Equal(t, DecisionAllow, result.Decision)
		assert.Contains(t, result.Reason, "spending checks skipped")
	})
}

// A model check runs on every request a virtual key with an allowed-models list makes, and needs
// one provider's configuration, which the live store hands back as one record.
func TestModelMatcherReadsOnlyTheProviderItChecks(t *testing.T) {
	h := newLiveHarness(t, &configstore.GovernanceConfig{}, &liveFixture{configuredProviders: map[schemas.ModelProvider]configstore.ProviderConfig{
		schemas.OpenAI: {}, schemas.Anthropic: {}, schemas.Gemini: {},
	}})
	plugin := &GovernancePlugin{modelCatalog: catalogForTest(t, nil), live: h.live}

	matcher := plugin.modelMatcher(emptyCtx())
	require.NotNil(t, matcher)
	assert.True(t, matcher("openai", "gpt-4o", []string{"gpt-4o"}, []string{"*"}))

	// Asking whether a provider is built on Vertex needs that provider's base type only.
	assert.False(t, plugin.builtOnVertex("openai"))

	// So does asking whether a passthrough body names models by resource name.
	assert.True(t, plugin.namesModelsAsResources(schemas.Gemini))
}

// A chat request is the common case the provider snapshot must not tax. Through the whole hook
// chain, with a model catalog and a key whose allowed-models list makes the model check run, the
// configured provider is read as one record.
func TestChatRequestNeverCopiesTheProviderMap(t *testing.T) {
	fixture := &liveFixture{configuredProviders: map[schemas.ModelProvider]configstore.ProviderConfig{
		schemas.OpenAI: {}, schemas.Anthropic: {}, schemas.Gemini: {},
	}}
	vk := buildVirtualKeyWithProviders("vk-chat", mcpTestVKValue, "chat-vk", []configstoreTables.TableVirtualKeyProviderConfig{
		buildProviderConfig("openai", []string{"gpt-4o"}),
	})
	logger := NewMockLogger()
	local, err := newTestGovernanceStore(t, logger, &configstore.GovernanceConfig{
		VirtualKeys: []configstoreTables.TableVirtualKey{*vk},
	}, nil, fixture)
	require.NoError(t, err)
	plugin, err := InitFromStore(context.Background(), &Config{}, logger, local, nil, catalogForTest(t, nil), nil, local.live)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, plugin.Cleanup()) })

	ctx := presentCtx(mcpTestVKValue)
	req := &schemas.BifrostRequest{RequestType: schemas.ChatCompletionRequest, ChatRequest: &schemas.BifrostChatRequest{Provider: schemas.OpenAI, Model: "gpt-4o"}}
	require.NoError(t, plugin.PreRequestHook(ctx, req))
	_, shortCircuit, err := plugin.PreLLMHook(ctx, req)
	require.NoError(t, err)
	require.Nil(t, shortCircuit, "an allowed model is admitted")
	_, _, err = plugin.PostLLMHook(ctx, &schemas.BifrostResponse{ChatResponse: &schemas.BifrostChatResponse{
		ExtraFields: schemas.BifrostResponseExtraFields{RequestType: schemas.ChatCompletionRequest, Provider: schemas.OpenAI},
	}}, nil)
	require.NoError(t, err)
}

// A request that names a model by a key alias is admitted when the virtual key's allowed-models
// list names the model the alias resolves to (#6620), through the whole hook chain: the provider's
// keys, with their aliases, reach the model check from the configured provider. A name that is
// neither allowed nor an alias of an allowed model is still refused.
func TestAllowedModelsMatchKeyAliasesThroughTheHookChain(t *testing.T) {
	store := &liveFixture{configuredProviders: map[schemas.ModelProvider]configstore.ProviderConfig{schemas.OpenAI: {}}, providerKeys: map[schemas.ModelProvider][]schemas.Key{
		// k2 is restricted to other models, so key selection never picks it for these names and
		// its missing alias must not veto the request.
		schemas.OpenAI: {
			{ID: "k1", Models: schemas.WhiteList{"*"}, Aliases: schemas.KeyAliases{"best-gpt": {ModelID: "gpt-4o"}}},
			{ID: "k2", Models: schemas.WhiteList{"embedding-*"}},
		},
	}}
	vk := buildVirtualKeyWithProviders("vk-alias", mcpTestVKValue, "alias-vk", []configstoreTables.TableVirtualKeyProviderConfig{
		withAllKeys(buildProviderConfig("openai", []string{"gpt-4o"})),
	})
	logger := NewMockLogger()
	local, err := newTestGovernanceStore(t, logger, &configstore.GovernanceConfig{
		VirtualKeys: []configstoreTables.TableVirtualKey{*vk},
	}, nil, store)
	require.NoError(t, err)
	plugin, err := InitFromStore(context.Background(), &Config{}, logger, local, nil, catalogForTest(t, nil), nil, local.live)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, plugin.Cleanup()) })

	// A direct key or a skip-key-selection credential bypasses key selection, so the alias is never
	// resolved and the provider runs the name as sent: those requests are held to the literal name.
	// The values are set with SetValue directly (the restricted-writes block is not enabled here).
	const (
		normal = iota
		directKey
		skipKeySelection
	)
	for _, tc := range []struct {
		model   string
		cred    int
		blocked bool
	}{
		{"best-gpt", normal, false}, // an alias of the allowed model
		{"gpt-4o", normal, false},   // the allowed model itself
		{"gpt-4o-mini", normal, true},
		{"not-an-alias", normal, true},
		{"best-gpt", directKey, true},
		{"gpt-4o", directKey, false},
		{"best-gpt", skipKeySelection, true},
		{"gpt-4o", skipKeySelection, false},
	} {
		t.Run(fmt.Sprintf("%s/cred%d", tc.model, tc.cred), func(t *testing.T) {
			ctx := presentCtx(mcpTestVKValue)
			switch tc.cred {
			case directKey:
				ctx.SetValue(schemas.BifrostContextKeyDirectKey, schemas.Key{ID: "direct"})
			case skipKeySelection:
				ctx.SetValue(schemas.BifrostContextKeySkipKeySelection, true)
			}
			req := &schemas.BifrostRequest{RequestType: schemas.ChatCompletionRequest, ChatRequest: &schemas.BifrostChatRequest{Provider: schemas.OpenAI, Model: tc.model}}
			require.NoError(t, plugin.PreRequestHook(ctx, req))
			_, shortCircuit, err := plugin.PreLLMHook(ctx, req)
			require.NoError(t, err)
			if tc.blocked {
				require.NotNil(t, shortCircuit, "%q is neither allowed nor an alias of an allowed model", tc.model)
				// The refusal names the permit that refused, also when the literal check is the one that
				// refused a name the alias-aware access would have admitted.
				require.NotNil(t, shortCircuit.Error)
				require.NotNil(t, shortCircuit.Error.Error)
				assert.Contains(t, shortCircuit.Error.Error.Message, "for virtual key 'alias-vk'")
				return
			}
			require.Nil(t, shortCircuit, "%q should be admitted", tc.model)
		})
	}
}

// withAllKeys lets a test virtual key's provider config use every key of the provider, as a key
// alias can only be resolved on a key the virtual key may use.
func withAllKeys(pc configstoreTables.TableVirtualKeyProviderConfig) configstoreTables.TableVirtualKeyProviderConfig {
	pc.AllowAllKeys = true
	return pc
}

// A model-scoped limit on the alias target applies to a request that names the alias (#6620 review),
// through the whole hook chain: an exhausted limit on gpt-4o refuses best-gpt with a 429, and a
// best-gpt request within the limit is charged against it.
func TestModelLimitOnAliasTargetGovernsTheAliasThroughTheHookChain(t *testing.T) {
	newPlugin := func(t *testing.T, modelRL *configstoreTables.TableRateLimit) (*GovernancePlugin, *LocalGovernanceStore) {
		store := &liveFixture{configuredProviders: map[schemas.ModelProvider]configstore.ProviderConfig{schemas.OpenAI: {}}, providerKeys: map[schemas.ModelProvider][]schemas.Key{
			schemas.OpenAI: {{ID: "k1", Models: schemas.WhiteList{"*"}, Aliases: schemas.KeyAliases{
				"best-gpt":  {ModelID: "gpt-4o"},
				"cheap-gpt": {ModelID: "gpt-4o-mini"},
			}}},
		}}
		vk := buildVirtualKeyWithProviders("vk-alias-limit", mcpTestVKValue, "alias-limit-vk", []configstoreTables.TableVirtualKeyProviderConfig{
			withAllKeys(buildProviderConfig("openai", []string{"gpt-4o", "gpt-4o-mini"})),
		})
		logger := NewMockLogger()
		local, err := newTestGovernanceStore(t, logger, &configstore.GovernanceConfig{
			VirtualKeys:  []configstoreTables.TableVirtualKey{*vk},
			ModelConfigs: []configstoreTables.TableModelConfig{*buildModelConfig("mc-gpt-4o", "gpt-4o", nil, nil, modelRL)},
			RateLimits:   []configstoreTables.TableRateLimit{*modelRL},
		}, nil, store)
		require.NoError(t, err)
		plugin, err := InitFromStore(context.Background(), &Config{}, logger, local, nil, catalogForTest(t, nil), nil, local.live)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, plugin.Cleanup()) })
		return plugin, local
	}
	chat := func(model string) *schemas.BifrostRequest {
		return &schemas.BifrostRequest{RequestType: schemas.ChatCompletionRequest, ChatRequest: &schemas.BifrostChatRequest{Provider: schemas.OpenAI, Model: model}}
	}

	t.Run("an exhausted limit on the target refuses the alias", func(t *testing.T) {
		plugin, _ := newPlugin(t, buildRateLimitWithUsage("rl-gpt-4o", 1_000_000, 0, 1, 1))
		for _, tc := range []struct {
			model   string
			refused bool
		}{
			{"best-gpt", true},   // an alias of the limited model
			{"gpt-4o", true},     // the limited model itself
			{"cheap-gpt", false}, // an alias of a model with no limit
		} {
			ctx := presentCtx(mcpTestVKValue)
			req := chat(tc.model)
			require.NoError(t, plugin.PreRequestHook(ctx, req))
			_, shortCircuit, err := plugin.PreLLMHook(ctx, req)
			require.NoError(t, err)
			if !tc.refused {
				assert.Nil(t, shortCircuit, "%s answers to no model limit", tc.model)
				continue
			}
			require.NotNil(t, shortCircuit, "%s must answer to the limit on gpt-4o", tc.model)
			require.NotNil(t, shortCircuit.Error)
			require.NotNil(t, shortCircuit.Error.StatusCode)
			assert.Equal(t, 429, *shortCircuit.Error.StatusCode, "%s: refused by the model's rate limit: %+v", tc.model, shortCircuit.Error.Error)
		}
	})

	t.Run("a successful alias request is charged against the target's limit", func(t *testing.T) {
		plugin, local := newPlugin(t, buildRateLimitWithUsage("rl-gpt-4o", 1_000_000, 0, 100, 0))
		ctx := presentCtx(mcpTestVKValue)
		req := chat("best-gpt")
		require.NoError(t, plugin.PreRequestHook(ctx, req))
		_, shortCircuit, err := plugin.PreLLMHook(ctx, req)
		require.NoError(t, err)
		require.Nil(t, shortCircuit)

		resp := countableResponse()
		resp.ChatResponse.ExtraFields.OriginalModelRequested = "best-gpt"
		_, _, err = plugin.PostLLMHook(ctx, resp, nil)
		require.NoError(t, err)
		plugin.wg.Wait()

		rl := local.GetGovernanceData(context.Background()).RateLimits["rl-gpt-4o"]
		require.NotNil(t, rl)
		assert.Positive(t, rl.TokenCurrentUsage, "the alias request's tokens count against gpt-4o's limit")
		assert.Equal(t, int64(1), rl.RequestCurrentUsage, "the alias request counts against gpt-4o's request limit")
	})
}

// When the keys that can serve an alias map it to different models, the request is checked against
// every target's limits, since key selection has not happened yet, but charged only against the
// target of the key that ran: the other model never ran (#6620 review).
func TestAliasRequestIsChargedOnlyAgainstTheTargetThatRan(t *testing.T) {
	store := &liveFixture{configuredProviders: map[schemas.ModelProvider]configstore.ProviderConfig{schemas.OpenAI: {}}, providerKeys: map[schemas.ModelProvider][]schemas.Key{
		schemas.OpenAI: {
			{ID: "k1", Models: schemas.WhiteList{"*"}, Aliases: schemas.KeyAliases{"best-gpt": {ModelID: "gpt-4o"}}},
			{ID: "k2", Models: schemas.WhiteList{"*"}, Aliases: schemas.KeyAliases{"best-gpt": {ModelID: "gpt-4o-mini"}}},
		},
	}}
	vk := buildVirtualKeyWithProviders("vk-alias-charge", mcpTestVKValue, "alias-charge-vk", []configstoreTables.TableVirtualKeyProviderConfig{
		withAllKeys(buildProviderConfig("openai", []string{"gpt-4o", "gpt-4o-mini"})),
	})
	rlLarge := buildRateLimitWithUsage("rl-gpt-4o", 1_000_000, 0, 100, 0)
	rlMini := buildRateLimitWithUsage("rl-gpt-4o-mini", 1_000_000, 0, 100, 0)
	newPlugin := func(t *testing.T) (*GovernancePlugin, *LocalGovernanceStore) {
		logger := NewMockLogger()
		local, err := newTestGovernanceStore(t, logger, &configstore.GovernanceConfig{
			VirtualKeys: []configstoreTables.TableVirtualKey{*vk},
			ModelConfigs: []configstoreTables.TableModelConfig{
				*buildModelConfig("mc-gpt-4o", "gpt-4o", nil, nil, rlLarge),
				*buildModelConfig("mc-gpt-4o-mini", "gpt-4o-mini", nil, nil, rlMini),
			},
			RateLimits: []configstoreTables.TableRateLimit{*rlLarge, *rlMini},
		}, nil, store)
		require.NoError(t, err)
		plugin, err := InitFromStore(context.Background(), &Config{}, logger, local, nil, catalogForTest(t, nil), nil, local.live)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, plugin.Cleanup()) })
		return plugin, local
	}
	run := func(t *testing.T, selectedKey string) map[string]int64 {
		plugin, local := newPlugin(t)
		ctx := presentCtx(mcpTestVKValue)
		req := &schemas.BifrostRequest{RequestType: schemas.ChatCompletionRequest, ChatRequest: &schemas.BifrostChatRequest{Provider: schemas.OpenAI, Model: "best-gpt"}}
		require.NoError(t, plugin.PreRequestHook(ctx, req))
		_, shortCircuit, err := plugin.PreLLMHook(ctx, req)
		require.NoError(t, err)
		require.Nil(t, shortCircuit)
		if selectedKey != "" {
			ctx.SetValue(schemas.BifrostContextKeySelectedKeyID, selectedKey) // as core does at key selection
		}
		resp := countableResponse()
		resp.ChatResponse.ExtraFields.OriginalModelRequested = "best-gpt"
		_, _, err = plugin.PostLLMHook(ctx, resp, nil)
		require.NoError(t, err)
		plugin.wg.Wait()
		usage := map[string]int64{}
		for _, id := range []string{"rl-gpt-4o", "rl-gpt-4o-mini"} {
			rl := local.GetGovernanceData(context.Background()).RateLimits[id]
			require.NotNil(t, rl)
			usage[id] = rl.RequestCurrentUsage
		}
		return usage
	}

	t.Run("the key that ran decides the charged target", func(t *testing.T) {
		assert.Equal(t, map[string]int64{"rl-gpt-4o": 1, "rl-gpt-4o-mini": 0}, run(t, "k1"))
		assert.Equal(t, map[string]int64{"rl-gpt-4o": 0, "rl-gpt-4o-mini": 1}, run(t, "k2"))
	})
	t.Run("without a reported key every checked target is charged", func(t *testing.T) {
		assert.Equal(t, map[string]int64{"rl-gpt-4o": 1, "rl-gpt-4o-mini": 1}, run(t, ""))
	})
	// A request that fails after the provider processed tokens is still billed for them, but core
	// clears the selected key before the error reaches the post-hook. The attempt trail still names
	// the key of the attempt that failed, so only that key's target is charged.
	t.Run("a terminal error with billed usage is charged against the failed attempt's target", func(t *testing.T) {
		plugin, local := newPlugin(t)
		ctx := presentCtx(mcpTestVKValue)
		req := &schemas.BifrostRequest{RequestType: schemas.ChatCompletionRequest, ChatRequest: &schemas.BifrostChatRequest{Provider: schemas.OpenAI, Model: "best-gpt"}}
		require.NoError(t, plugin.PreRequestHook(ctx, req))
		_, shortCircuit, err := plugin.PreLLMHook(ctx, req)
		require.NoError(t, err)
		require.Nil(t, shortCircuit)
		// As core leaves it after a final error: no selected key, the trail naming each attempt's key.
		ctx.SetValue(schemas.BifrostContextKeySelectedKeyID, "")
		ctx.SetValue(schemas.BifrostContextKeyAttemptTrail, []schemas.KeyAttemptRecord{{Attempt: 0, KeyID: "k1"}, {Attempt: 1, KeyID: "k2"}})
		failed := &schemas.BifrostError{
			Error: &schemas.ErrorField{Message: "upstream failed after an earlier turn"},
			ExtraFields: schemas.BifrostErrorExtraFields{
				Provider: schemas.OpenAI, OriginalModelRequested: "best-gpt", RequestType: schemas.ChatCompletionRequest,
				BilledUsage: &schemas.BifrostLLMUsage{PromptTokens: 40, TotalTokens: 40},
			},
		}
		_, _, err = plugin.PostLLMHook(ctx, nil, failed)
		require.NoError(t, err)
		plugin.wg.Wait()
		tokens := map[string]int64{}
		for _, id := range []string{"rl-gpt-4o", "rl-gpt-4o-mini"} {
			rl := local.GetGovernanceData(context.Background()).RateLimits[id]
			require.NotNil(t, rl)
			tokens[id] = rl.TokenCurrentUsage
		}
		assert.Equal(t, map[string]int64{"rl-gpt-4o": 0, "rl-gpt-4o-mini": 40}, tokens)
	})
}

// The access a literal model name is checked against is the request's own access with only its
// matcher changed. A request capped by a higher level stays capped: rebuilding the access from Bases,
// which returns only the granting level, would drop the cap and admit what the access refuses.
func TestLiteralAccessKeepsTheLevelsThatCapTheAccess(t *testing.T) {
	caller := grant.NewPermit(grant.PermitVirtualKey, "vk1", "Key", true, false, grant.WithProviderPermits([]schemas.ProviderPermit{{
		Provider: "openai", AllowedModels: []string{"gpt-4o", "gpt-4o-mini"}, KeyIDs: []string{"*"},
	}}))
	team := grant.NewPermit(grant.PermitTeamAccessProfile, "t1", "Team", true, false, grant.WithProviderPermits([]schemas.ProviderPermit{{
		Provider: "openai", AllowedModels: []string{"gpt-4o-mini"}, KeyIDs: []string{"*"},
	}}), grant.WithLevel(1))
	store := &liveFixture{configuredProviders: map[schemas.ModelProvider]configstore.ProviderConfig{schemas.OpenAI: {}}}
	access := grant.NewAccess([]schemas.Permit{caller, team}, grant.Intersect, nil, "", nil)
	require.False(t, access.IsModelAllowed("openai", "gpt-4o"), "the team level caps gpt-4o")

	live := newLiveHarness(t, &configstore.GovernanceConfig{}, store).live
	literal := literalAccessFor(access, catalogForTest(t, nil), live, false)

	assert.True(t, literal.IsModelAllowed("openai", "gpt-4o-mini"))
	assert.False(t, literal.IsModelAllowed("openai", "gpt-4o"), "the literal access must stay capped by the team level")

	open := grant.NewPermit(grant.PermitVirtualKey, "vk1", "Key", true, false, grant.WithProviderPermits([]schemas.ProviderPermit{{
		Provider: "openai", AllowedModels: []string{"*"}, KeyIDs: []string{"*"},
	}}))
	access = grant.NewAccess([]schemas.Permit{open, team}, grant.Intersect, nil, "", nil)
	callers := literalAccessFor(access, catalogForTest(t, nil), live, true)

	assert.True(t, callers.IsModelAllowed("openai", "gpt-4o-mini"))
	assert.False(t, callers.IsModelAllowed("openai", "gpt-4o"), "the team level caps a wildcard on the caller's own credential too")
}

// BenchmarkLimitsForKeyThatRan is the charge-time step PostLLMHook adds: "no_alias" is every request
// that named no alias (one context read); "keys_agree" is an alias every key maps to one model, which
// the key that ran did; "keys_disagree" re-gathers the limits for the key that ran.
func BenchmarkLimitsForKeyThatRan(b *testing.B) {
	store := &liveFixture{configuredProviders: map[schemas.ModelProvider]configstore.ProviderConfig{schemas.OpenAI: {}}, providerKeys: map[schemas.ModelProvider][]schemas.Key{
		schemas.OpenAI: {
			{ID: "k1", Models: schemas.WhiteList{"*"}, Aliases: schemas.KeyAliases{"best-gpt": {ModelID: "gpt-4o"}, "top-gpt": {ModelID: "gpt-4o"}}},
			{ID: "k2", Models: schemas.WhiteList{"*"}, Aliases: schemas.KeyAliases{"best-gpt": {ModelID: "gpt-4o-mini"}, "top-gpt": {ModelID: "gpt-4o"}}},
		},
	}}
	vk := buildVirtualKeyWithProviders("vk-alias-bench", mcpTestVKValue, "alias-bench-vk", []configstoreTables.TableVirtualKeyProviderConfig{
		withAllKeys(buildProviderConfig("openai", []string{"gpt-4o", "gpt-4o-mini"})),
	})
	logger := NewMockLogger()
	local, err := newTestGovernanceStore(b, logger, &configstore.GovernanceConfig{VirtualKeys: []configstoreTables.TableVirtualKey{*vk}}, nil, store)
	require.NoError(b, err)
	plugin, err := InitFromStore(context.Background(), &Config{}, logger, local, nil, catalogForTest(b, nil), nil, local.live)
	require.NoError(b, err)
	b.Cleanup(func() { _ = plugin.Cleanup() })
	for _, bc := range []struct{ name, model, ran string }{{"no_alias", "gpt-4o", ""}, {"keys_agree", "top-gpt", "gpt-4o"}, {"keys_disagree", "best-gpt", "gpt-4o"}} {
		ctx := presentCtx(mcpTestVKValue)
		req := &schemas.BifrostRequest{RequestType: schemas.ChatCompletionRequest, ChatRequest: &schemas.BifrostChatRequest{Provider: schemas.OpenAI, Model: bc.model}}
		require.NoError(b, plugin.PreRequestHook(ctx, req))
		_, shortCircuit, err := plugin.PreLLMHook(ctx, req)
		require.NoError(b, err)
		require.Nil(b, shortCircuit)
		ctx.SetValue(schemas.BifrostContextKeySelectedKeyID, "k1")
		if bc.ran != "" {
			ctx.SetValue(schemas.BifrostContextKeyResolvedAlias, &schemas.ResolvedAlias{Key: bc.model, Config: &schemas.AliasConfig{ModelID: bc.ran}})
		}
		limits := ctx.Grant().Limits()
		b.Run(bc.name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				_, _ = plugin.limitsForKeyThatRan(ctx, schemas.OpenAI, bc.model, limits.Budgets(), limits.RateLimits())
			}
		})
	}
}

// The key-alias rules are judged over the keys key selection can actually pick for the request
// (#6620 review): the virtual key's own key_ids, and the key a request pins by id, by name, or through
// a routing rule. A key outside that set neither vetoes an alias nor adds a target to check against a
// blacklist, and a request that runs as written becomes no alias target at all.
func TestAliasRulesFollowTheKeysThatCanServeTheRequest(t *testing.T) {
	keys := []schemas.Key{
		{ID: "k1", Name: "key-one", Models: schemas.WhiteList{"*"}, Aliases: schemas.KeyAliases{"best-gpt": {ModelID: "gpt-4o"}}},
		{ID: "k2", Name: "key-two", Models: schemas.WhiteList{"*"}, Aliases: schemas.KeyAliases{"best-gpt": {ModelID: "gpt-4o-mini"}}},
		{ID: "k3", Name: "key-three", Models: schemas.WhiteList{"embedding-*"}},
	}
	onKeys := func(pc configstoreTables.TableVirtualKeyProviderConfig, ids ...string) configstoreTables.TableVirtualKeyProviderConfig {
		for _, id := range ids {
			pc.Keys = append(pc.Keys, configstoreTables.TableKey{KeyID: id, Provider: "openai"})
		}
		return pc
	}
	blacklisting := func(allowed ...string) configstoreTables.TableVirtualKeyProviderConfig {
		pc := buildProviderConfig("openai", allowed)
		pc.BlacklistedModels = schemas.BlackList{"gpt-4o-mini"}
		return pc
	}
	vks := map[string]configstoreTables.TableVirtualKeyProviderConfig{
		"all":    withAllKeys(buildProviderConfig("openai", []string{"gpt-4o"})),
		"k1":     onKeys(buildProviderConfig("openai", []string{"gpt-4o"}), "k1"),
		"k2":     onKeys(buildProviderConfig("openai", []string{"gpt-4o"}), "k2"),
		"none":   buildProviderConfig("openai", []string{"gpt-4o"}),
		"bl":     withAllKeys(blacklisting("regex:^gpt-.*")),
		"bl-k1":  onKeys(blacklisting("regex:^gpt-.*"), "k1"),
		"bl-lit": withAllKeys(blacklisting("regex:^gpt-.*", "best-gpt")),
	}
	var tables []configstoreTables.TableVirtualKey
	for name, pc := range vks {
		tables = append(tables, *buildVirtualKeyWithProviders("vk-"+name, "sk-bf-"+name, name, []configstoreTables.TableVirtualKeyProviderConfig{pc}))
	}
	store := &liveFixture{configuredProviders: map[schemas.ModelProvider]configstore.ProviderConfig{schemas.OpenAI: {}}, providerKeys: map[schemas.ModelProvider][]schemas.Key{schemas.OpenAI: keys}}
	logger := NewMockLogger()
	local, err := newTestGovernanceStore(t, logger, &configstore.GovernanceConfig{VirtualKeys: tables}, nil, store)
	require.NoError(t, err)
	plugin, err := InitFromStore(context.Background(), &Config{}, logger, local, nil, catalogForTest(t, nil), nil, local.live)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, plugin.Cleanup()) })

	pinID := func(id string) func(*schemas.BifrostContext) {
		return func(ctx *schemas.BifrostContext) { ctx.SetValue(schemas.BifrostContextKeyAPIKeyID, id) }
	}
	for _, tc := range []struct {
		name    string
		vk      string
		set     func(*schemas.BifrostContext)
		blocked bool
	}{
		{"every key: k2 maps the alias to a model that is not allowed", "all", nil, true},
		{"key_ids [k1]: only k1 can serve, and it maps to the allowed model", "k1", nil, false},
		{"key_ids [k2]: k2 maps to a model that is not allowed", "k2", nil, true},
		{"no key allowed: nothing can serve the alias", "none", nil, true},
		{"pinned to k1 by id", "all", pinID("k1"), false},
		{"pinned to k2 by id", "all", pinID("k2"), true},
		{"pinned to an unknown key", "all", pinID("gone"), true},
		{"pinned to k1 by name", "all", func(ctx *schemas.BifrostContext) { ctx.SetValue(schemas.BifrostContextKeyAPIKeyName, "key-one") }, false},
		{"pinned to k1 by a routing rule", "all", func(ctx *schemas.BifrostContext) { ctx.SetValue(schemas.BifrostContextKeyRoutingPinnedAPIKeyID, "k1") }, false},
		{"a routing-rule pin outranks the caller's", "all", func(ctx *schemas.BifrostContext) {
			ctx.SetValue(schemas.BifrostContextKeyRoutingPinnedAPIKeyID, "k2")
			ctx.SetValue(schemas.BifrostContextKeyAPIKeyID, "k1")
		}, true},
		{"blacklist: k2 turns the alias into the blacklisted model", "bl", nil, true},
		{"blacklist, pinned to k1: the blacklisted target is unreachable", "bl", pinID("k1"), false},
		{"blacklist, key_ids [k1]: the blacklisted target is unreachable", "bl-k1", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := presentCtx("sk-bf-" + tc.vk)
			if tc.set != nil {
				tc.set(ctx)
			}
			req := &schemas.BifrostRequest{RequestType: schemas.ChatCompletionRequest, ChatRequest: &schemas.BifrostChatRequest{Provider: schemas.OpenAI, Model: "best-gpt"}}
			require.NoError(t, plugin.PreRequestHook(ctx, req))
			_, shortCircuit, err := plugin.PreLLMHook(ctx, req)
			require.NoError(t, err)
			if !tc.blocked {
				if shortCircuit != nil && shortCircuit.Error != nil && shortCircuit.Error.Error != nil {
					t.Fatalf("best-gpt should be admitted: %s", shortCircuit.Error.Error.Message)
				}
				require.Nil(t, shortCircuit)
				return
			}
			require.NotNil(t, shortCircuit, "best-gpt should be refused")
			require.NotNil(t, shortCircuit.Error)
			require.NotNil(t, shortCircuit.Error.StatusCode)
			assert.Equal(t, 403, *shortCircuit.Error.StatusCode)
		})
	}

	// A direct key never has an alias resolved, so the access the request carries does not refuse the
	// literal name over a model an alias would have made of it, wherever else that access is asked.
	t.Run("a direct key turns the name into no alias target", func(t *testing.T) {
		for _, direct := range []bool{false, true} {
			ctx := presentCtx("sk-bf-bl-lit")
			if direct {
				ctx.SetValue(schemas.BifrostContextKeyDirectKey, schemas.Key{ID: "direct"})
			}
			access, err := plugin.ResolveAccess(ctx)
			require.NoError(t, err)
			require.NotNil(t, access)
			assert.Equal(t, direct, access.IsModelAllowed("openai", "best-gpt"), "direct key: %v", direct)
		}
	})
}

// Alias-target limits come only from keys the virtual key may use: a limit on a model only an
// excluded key maps the alias to does not refuse the request (#6620 review).
func TestAliasTargetLimitsFollowTheVirtualKeysKeys(t *testing.T) {
	keys := []schemas.Key{
		{ID: "k1", Models: schemas.WhiteList{"*"}, Aliases: schemas.KeyAliases{"best-gpt": {ModelID: "gpt-4o"}}},
		{ID: "k2", Models: schemas.WhiteList{"*"}, Aliases: schemas.KeyAliases{"best-gpt": {ModelID: "gpt-4o-mini"}}},
	}
	onlyK2 := buildProviderConfig("openai", []string{"gpt-4o", "gpt-4o-mini"})
	onlyK2.Keys = []configstoreTables.TableKey{{KeyID: "k2", Provider: "openai"}}
	exhausted := buildRateLimitWithUsage("rl-gpt-4o", 1_000_000, 0, 1, 1)
	store := &liveFixture{configuredProviders: map[schemas.ModelProvider]configstore.ProviderConfig{schemas.OpenAI: {}}, providerKeys: map[schemas.ModelProvider][]schemas.Key{schemas.OpenAI: keys}}
	logger := NewMockLogger()
	local, err := newTestGovernanceStore(t, logger, &configstore.GovernanceConfig{
		VirtualKeys: []configstoreTables.TableVirtualKey{
			*buildVirtualKeyWithProviders("vk-all", "sk-bf-all", "all", []configstoreTables.TableVirtualKeyProviderConfig{withAllKeys(buildProviderConfig("openai", []string{"gpt-4o", "gpt-4o-mini"}))}),
			*buildVirtualKeyWithProviders("vk-k2", "sk-bf-k2", "k2", []configstoreTables.TableVirtualKeyProviderConfig{onlyK2}),
		},
		ModelConfigs: []configstoreTables.TableModelConfig{*buildModelConfig("mc-gpt-4o", "gpt-4o", nil, nil, exhausted)},
		RateLimits:   []configstoreTables.TableRateLimit{*exhausted},
	}, nil, store)
	require.NoError(t, err)
	plugin, err := InitFromStore(context.Background(), &Config{}, logger, local, nil, catalogForTest(t, nil), nil, local.live)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, plugin.Cleanup()) })

	for _, tc := range []struct {
		vk      string
		refused bool
	}{
		{"all", true}, // k1 may serve it as gpt-4o, whose limit is exhausted
		{"k2", false}, // only k2 may serve it, as gpt-4o-mini
	} {
		ctx := presentCtx("sk-bf-" + tc.vk)
		req := &schemas.BifrostRequest{RequestType: schemas.ChatCompletionRequest, ChatRequest: &schemas.BifrostChatRequest{Provider: schemas.OpenAI, Model: "best-gpt"}}
		require.NoError(t, plugin.PreRequestHook(ctx, req))
		_, shortCircuit, err := plugin.PreLLMHook(ctx, req)
		require.NoError(t, err)
		if !tc.refused {
			assert.Nil(t, shortCircuit, "vk %s: gpt-4o's limit does not apply", tc.vk)
			continue
		}
		require.NotNil(t, shortCircuit, "vk %s: gpt-4o's limit applies", tc.vk)
		require.NotNil(t, shortCircuit.Error.StatusCode)
		assert.Equal(t, 429, *shortCircuit.Error.StatusCode)
	}
}

// A blacklist wins over a key alias (#6620 review): a virtual key that allows claude-* and blocks
// claude-opus-4-6 refuses a request that names the blocked model through an alias, through the whole
// hook chain, while an alias of a model it does not block is still admitted. A virtual key with no
// blacklist pays nothing extra: it reads the provider no more often than the same request did
// before the alias targets were consulted.
func TestBlacklistHoldsAliasTargetsThroughTheHookChain(t *testing.T) {
	const plainVKValue = "sk-bf-plain-alias-vk"
	store := &liveFixture{configuredProviders: map[schemas.ModelProvider]configstore.ProviderConfig{schemas.Anthropic: {}}, providerKeys: map[schemas.ModelProvider][]schemas.Key{
		schemas.Anthropic: {{ID: "k1", Models: schemas.WhiteList{"*"}, Aliases: schemas.KeyAliases{
			"best-model": {ModelID: "claude-opus-4-6"},
			"good-model": {ModelID: "claude-sonnet-4-6"},
		}}},
	}}
	blocking := withAllKeys(buildProviderConfig("anthropic", []string{"regex:^claude-.*"}))
	blocking.BlacklistedModels = schemas.BlackList{"claude-opus-4-6"}
	vk := buildVirtualKeyWithProviders("vk-blocking", mcpTestVKValue, "blocking-vk", []configstoreTables.TableVirtualKeyProviderConfig{blocking})
	plain := buildVirtualKeyWithProviders("vk-plain", plainVKValue, "plain-vk", []configstoreTables.TableVirtualKeyProviderConfig{
		withAllKeys(buildProviderConfig("anthropic", []string{"regex:^claude-.*"})),
	})
	logger := NewMockLogger()
	local, err := newTestGovernanceStore(t, logger, &configstore.GovernanceConfig{
		VirtualKeys: []configstoreTables.TableVirtualKey{*vk, *plain},
	}, nil, store)
	require.NoError(t, err)
	plugin, err := InitFromStore(context.Background(), &Config{}, logger, local, nil, catalogForTest(t, nil), nil, local.live)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, plugin.Cleanup()) })

	run := func(vkValue, model string) (blocked bool) {
		ctx := presentCtx(vkValue)
		req := &schemas.BifrostRequest{RequestType: schemas.ChatCompletionRequest, ChatRequest: &schemas.BifrostChatRequest{Provider: schemas.Anthropic, Model: model}}
		require.NoError(t, plugin.PreRequestHook(ctx, req))
		_, shortCircuit, err := plugin.PreLLMHook(ctx, req)
		require.NoError(t, err)
		return shortCircuit != nil
	}
	for _, tc := range []struct {
		model   string
		blocked bool
	}{
		{"best-model", true},         // an alias of the blacklisted model
		{"claude-opus-4-6", true},    // the blacklisted model itself
		{"good-model", false},        // an alias of a model the key does not block
		{"claude-sonnet-4-6", false}, // an ordinary allowed model
	} {
		assert.Equal(t, tc.blocked, run(mcpTestVKValue, tc.model), tc.model)
	}

	// The key without a blacklist admits the alias of opus and opus itself. The provider is read as
	// one live-store record, a lock-free lookup, so how many reads a check makes is not observable.
	assert.False(t, run(plainVKValue, "best-model"))
	assert.False(t, run(plainVKValue, "claude-opus-4-6"))
}

// A request that runs its model as written (a direct key, or a skip-key-selection credential) is
// admitted by the literal access, and its limits must come from that same access. The alias-aware
// one drops a permit whose blacklist names the alias target, and with it the permit's provider rate
// limit, so an exhausted limit stopped applying to exactly the requests the literal check admits.
func TestLiteralRequestsKeepProviderLimitsWhenAnAliasTargetIsBlacklisted(t *testing.T) {
	store := &liveFixture{configuredProviders: map[schemas.ModelProvider]configstore.ProviderConfig{schemas.OpenAI: {}}, providerKeys: map[schemas.ModelProvider][]schemas.Key{
		schemas.OpenAI: {{ID: "k1", Models: schemas.WhiteList{"*"}, Aliases: schemas.KeyAliases{"gpt-4o": {ModelID: "gpt-4o-mini"}}}},
	}}
	exhausted := buildRateLimitWithUsage("rl-openai-exhausted", 1_000_000, 0, 1, 1)
	pc := buildProviderConfigWithRateLimit("openai", []string{"gpt-4o"}, exhausted)
	pc.BlacklistedModels = schemas.BlackList{"gpt-4o-mini"}
	vk := buildVirtualKeyWithProviders("vk-literal", mcpTestVKValue, "literal-vk", []configstoreTables.TableVirtualKeyProviderConfig{pc})
	logger := NewMockLogger()
	local, err := newTestGovernanceStore(t, logger, &configstore.GovernanceConfig{
		VirtualKeys: []configstoreTables.TableVirtualKey{*vk},
		RateLimits:  []configstoreTables.TableRateLimit{*exhausted},
	}, nil, store)
	require.NoError(t, err)

	for _, catalog := range []struct {
		name    string
		catalog *modelcatalog.ModelCatalog
	}{{"with catalog", catalogForTest(t, nil)}, {"without catalog", nil}} {
		plugin, err := InitFromStore(context.Background(), &Config{}, logger, local, nil, catalog.catalog, nil, local.live)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, plugin.Cleanup()) })
		for _, cred := range []struct {
			name string
			set  func(*schemas.BifrostContext)
		}{
			{"direct key", func(ctx *schemas.BifrostContext) {
				ctx.SetValue(schemas.BifrostContextKeyDirectKey, schemas.Key{ID: "direct"})
			}},
			{"skip key selection", func(ctx *schemas.BifrostContext) {
				ctx.SetValue(schemas.BifrostContextKeySkipKeySelection, true)
			}},
		} {
			t.Run(catalog.name+"/"+cred.name, func(t *testing.T) {
				ctx := presentCtx(mcpTestVKValue)
				cred.set(ctx)
				req := &schemas.BifrostRequest{RequestType: schemas.ChatCompletionRequest, ChatRequest: &schemas.BifrostChatRequest{Provider: schemas.OpenAI, Model: "gpt-4o"}}
				require.NoError(t, plugin.PreRequestHook(ctx, req))
				_, shortCircuit, err := plugin.PreLLMHook(ctx, req)
				require.NoError(t, err)
				require.NotNil(t, shortCircuit, "gpt-4o runs as written, so the provider's exhausted rate limit applies")
				require.NotNil(t, shortCircuit.Error)
				require.NotNil(t, shortCircuit.Error.StatusCode)
				assert.Equal(t, 429, *shortCircuit.Error.StatusCode, "refused by the rate limit, not as a blocked model: %+v", shortCircuit.Error.Error)
			})
		}
	}
}

// BenchmarkLiteralAccessFor is the extra work limit settlement now does for a request that runs its
// model as written (a literal batch item, a direct key, skip key selection): one rebuild of the
// access without alias targets. Requests that go through key selection never reach it.
func BenchmarkLiteralAccessFor(b *testing.B) {
	vk := buildVirtualKeyWithProviders("vk-bench", mcpTestVKValue, "bench-vk", []configstoreTables.TableVirtualKeyProviderConfig{
		buildProviderConfig("openai", []string{"gpt-4o"}),
	})
	local, err := newTestGovernanceStore(b, NewMockLogger(), &configstore.GovernanceConfig{
		VirtualKeys: []configstoreTables.TableVirtualKey{*vk},
	}, nil, &liveFixture{})
	if err != nil {
		b.Fatal(err)
	}
	plugin, err := InitFromStore(context.Background(), &Config{}, NewMockLogger(), local, nil, catalogForTest(b, nil), nil, local.live)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = plugin.Cleanup() })
	ctx := presentCtx(mcpTestVKValue)
	access, err := plugin.ResolveAccess(ctx)
	if err != nil || access == nil {
		b.Fatalf("no access: %v", err)
	}
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_ = literalAccessFor(access, plugin.modelCatalog, plugin.live, false)
	}
}

// BenchmarkCallerCredentialAccess is what every model check pays to choose its access: "stored" is a request
// served by a configured key, "direct" one that brings its own.
func BenchmarkCallerCredentialAccess(b *testing.B) {
	plugin := callerCredentialPlugin(b, schemas.Anthropic, nil, nil, buildProviderConfig("anthropic", []string{"*"}))
	for _, name := range []string{"stored", "direct"} {
		b.Run(name, func(b *testing.B) {
			ctx := presentCtx(mcpTestVKValue)
			if name == "direct" {
				ctx.SetValue(schemas.BifrostContextKeyDirectKey, schemas.Key{ID: "direct"})
			}
			access, err := plugin.ResolveAccess(ctx)
			require.NoError(b, err)
			b.ReportAllocs()
			for b.Loop() {
				if runsAsWritten(ctx) {
					_ = literalAccessFor(access, plugin.modelCatalog, plugin.live, isCallerCredentialUsed(ctx, plugin.live, schemas.Anthropic, schemas.ChatCompletionRequest))
				}
			}
		})
	}
}

// callerCredentialPlugin is a gateway with one configured provider holding keys, whose catalog knows
// only what those keys serve, and one virtual key carrying pc.
func callerCredentialPlugin(t testing.TB, provider schemas.ModelProvider, custom *schemas.CustomProviderConfig, keys []schemas.Key, pc configstoreTables.TableVirtualKeyProviderConfig) *GovernancePlugin {
	t.Helper()
	store := &liveFixture{
		configuredProviders: map[schemas.ModelProvider]configstore.ProviderConfig{provider: {CustomProviderConfig: custom}},
		providerKeys:        map[schemas.ModelProvider][]schemas.Key{provider: keys},
	}
	catalog := catalogForTest(t, nil)
	catalog.SetKeyConfigForProvider(provider, keys)
	for _, key := range keys {
		catalog.UpsertLive(provider, key.ID, false, key.Models)
	}
	vk := buildVirtualKeyWithProviders("vk-caller", mcpTestVKValue, "caller-vk", []configstoreTables.TableVirtualKeyProviderConfig{withAllKeys(pc)})
	data := &configstore.GovernanceConfig{VirtualKeys: []configstoreTables.TableVirtualKey{*vk}}
	if pc.RateLimit != nil {
		data.RateLimits = []configstoreTables.TableRateLimit{*pc.RateLimit}
	}
	logger := NewMockLogger()
	local, err := newTestGovernanceStore(t, logger, data, catalog, store)
	require.NoError(t, err)
	plugin, err := InitFromStore(context.Background(), &Config{}, logger, local, nil, catalog, nil, local.live)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, plugin.Cleanup()) })
	return plugin
}

// A request served by the caller's own credential answers to the virtual key alone: an unrestricted
// allowlist allows a model no configured key serves, while explicit lists, blacklists and the provider
// gate hold as they do for a configured key. A request a configured key serves stays held to the keys.
func TestCallerCredentialIsNotHeldToTheConfiguredKeys(t *testing.T) {
	const model = "claude-haiku-4-5"
	for _, keys := range []struct {
		name string
		keys []schemas.Key
	}{
		{"no keys", nil},
		{"keys for another model", []schemas.Key{{ID: "k1", Models: schemas.WhiteList{"claude-opus-4-5"}}}},
	} {
		for _, grants := range []struct {
			name             string
			provider         string
			allowed, blocked []string
			stored, caller   bool // whether a configured key's request, and the caller's own, is admitted
		}{
			{"wildcard", "anthropic", []string{"*"}, nil, false, true},
			{"wildcard blacklisting another model", "anthropic", []string{"*"}, []string{"claude-opus-4-5"}, false, true},
			{"wildcard blacklisting the model", "anthropic", []string{"*"}, []string{model}, false, false},
			{"the model by name", "anthropic", []string{model}, nil, true, true},
			{"another model by name", "anthropic", []string{"claude-opus-4-5"}, nil, false, false},
			{"no model", "anthropic", []string{}, nil, false, false},
			{"another provider", "openai", []string{"*"}, nil, false, false},
		} {
			pc := buildProviderConfig(grants.provider, grants.allowed)
			pc.BlacklistedModels = grants.blocked
			plugin := callerCredentialPlugin(t, schemas.Anthropic, nil, keys.keys, pc)
			for _, cred := range []string{"stored", "oauth", "direct"} {
				t.Run(keys.name+"/"+grants.name+"/"+cred, func(t *testing.T) {
					ctx := presentCtx(mcpTestVKValue)
					want := grants.caller
					switch cred {
					case "stored":
						want = grants.stored
					case "oauth":
						ctx.SetValue(schemas.BifrostContextKeySkipKeySelection, true)
					case "direct":
						ctx.SetValue(schemas.BifrostContextKeyDirectKey, schemas.Key{ID: "direct"})
					}
					req := &schemas.BifrostRequest{RequestType: schemas.ResponsesRequest, ResponsesRequest: &schemas.BifrostResponsesRequest{Provider: schemas.Anthropic, Model: model}}
					require.NoError(t, plugin.PreRequestHook(ctx, req))
					_, shortCircuit, err := plugin.PreLLMHook(ctx, req)
					require.NoError(t, err)
					if want {
						require.Nil(t, shortCircuit)
						return
					}
					require.NotNil(t, shortCircuit)
					require.NotNil(t, shortCircuit.Error.StatusCode)
					assert.Equal(t, 403, *shortCircuit.Error.StatusCode)
				})
			}
		}
	}
}

// A blacklist matches the name as sent, on the caller's own credential too: a plain entry blocks that
// name only, and a regex: entry covers the other spellings a provider could read as the same model.
func TestCallerCredentialBlacklistRegexCoversOtherSpellings(t *testing.T) {
	pc := buildProviderConfig("gemini", []string{"*"})
	pc.BlacklistedModels = []string{"gemini-2.5-pro", "regex:.*[^a-z0-9._:-].*"}
	plugin := callerCredentialPlugin(t, schemas.Gemini, nil, nil, pc)
	for model, want := range map[string]bool{
		"gemini-2.5-flash":           true,
		"gemini-2.5-pro-preview-tts": true,
		"gemini-2.5-pro":             false,
		"gemini-2.5-pro ":            false,
		"x/../gemini-2.5-pro":        false,
		"gemini-2.5%2Dpro":           false,
	} {
		ctx := presentCtx(mcpTestVKValue)
		ctx.SetValue(schemas.BifrostContextKeyDirectKey, schemas.Key{ID: "direct"})
		_, refused := plugin.Evaluate(ctx, &EvaluationRequest{Provider: schemas.Gemini, Model: model, RequestType: schemas.ChatCompletionRequest})
		assert.Equal(t, want, refused == nil, "%q", model)
	}
}

// The skip flag outlives the attempt it was set for, so it counts only where core skips key selection:
// a fallback on another provider runs on a configured key and stays held to what the keys serve.
func TestSkipKeySelectionCountsOnlyWhereCoreSkips(t *testing.T) {
	for _, tc := range []struct {
		name        string
		provider    schemas.ModelProvider
		custom      *schemas.CustomProviderConfig
		requestType schemas.RequestType
		allowed     bool
	}{
		{"anthropic", schemas.Anthropic, nil, schemas.ResponsesRequest, true},
		{"custom provider on anthropic", "my-claude", &schemas.CustomProviderConfig{BaseProviderType: schemas.Anthropic}, schemas.ResponsesRequest, true},
		{"bedrock fallback", schemas.Bedrock, nil, schemas.ResponsesRequest, false},
		{"openai inference", schemas.OpenAI, nil, schemas.ResponsesRequest, false},
		{"openai passthrough", schemas.OpenAI, nil, schemas.PassthroughRequest, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plugin := callerCredentialPlugin(t, tc.provider, tc.custom, nil, buildProviderConfig(string(tc.provider), []string{"*"}))
			ctx := presentCtx(mcpTestVKValue)
			ctx.SetValue(schemas.BifrostContextKeySkipKeySelection, true)
			_, refused := plugin.Evaluate(ctx, &EvaluationRequest{Provider: tc.provider, Model: "some-model", RequestType: tc.requestType})
			assert.Equal(t, tc.allowed, refused == nil, "%v", refused)
		})
	}
}

// A keyless custom provider is sent no key, so a direct key there is not what serves the request.
func TestDirectKeyDoesNotServeAKeylessProvider(t *testing.T) {
	for _, keyless := range []bool{false, true} {
		custom := &schemas.CustomProviderConfig{BaseProviderType: schemas.OpenAI, IsKeyLess: keyless}
		plugin := callerCredentialPlugin(t, "my-llm", custom, nil, buildProviderConfig("my-llm", []string{"*"}))
		ctx := presentCtx(mcpTestVKValue)
		ctx.SetValue(schemas.BifrostContextKeyDirectKey, schemas.Key{ID: "direct"})
		_, refused := plugin.Evaluate(ctx, &EvaluationRequest{Provider: "my-llm", Model: "some-model", RequestType: schemas.ChatCompletionRequest})
		assert.Equal(t, keyless, refused != nil)
	}
}

// The access a fallback is matched against, asked while the first attempt's credential is still on the
// request, gives the verdict governance reaches when the fallback runs: core has dropped a direct key
// by then, and a token that skips key selection serves only where core skips it.
func TestFallbackAccessGivesTheVerdictTheFallbackGets(t *testing.T) {
	for _, provider := range []schemas.ModelProvider{schemas.Anthropic, schemas.Bedrock} {
		pc := buildProviderConfig(string(provider), []string{"*"})
		pc.BlacklistedModels = []string{"blocked"}
		plugin := callerCredentialPlugin(t, provider, nil, nil, pc)
		for name, cred := range map[string]struct{ oauth, direct bool }{"stored": {}, "oauth": {oauth: true}, "direct": {direct: true}, "both": {true, true}} {
			for _, model := range []string{"open", "blocked"} {
				ctx := presentCtx(mcpTestVKValue)
				if cred.oauth {
					ctx.SetValue(schemas.BifrostContextKeySkipKeySelection, true)
				}
				if cred.direct {
					ctx.SetValue(schemas.BifrostContextKeyDirectKey, schemas.Key{ID: "direct"})
				}
				access, err := plugin.ResolveFallbackAccess(ctx, provider, schemas.ResponsesRequest)
				require.NoError(t, err)
				predicted := access.IsModelAllowed(string(provider), model)

				ctx.ClearValue(schemas.BifrostContextKeyDirectKey)
				_, refused := plugin.Evaluate(ctx, &EvaluationRequest{Provider: provider, Model: model, RequestType: schemas.ResponsesRequest})
				assert.Equal(t, refused == nil, predicted, "%s %s/%s", name, provider, model)
				assert.Equal(t, cred.oauth && provider == schemas.Anthropic && model == "open", predicted, "%s %s/%s", name, provider, model)
			}
		}
	}
}

// A fallback's aliases are resolved over the configured keys whatever credential or key pin the first
// attempt carries: core drops both before the fallback, so an alias of a blacklisted model is refused.
func TestFallbackAccessResolvesAliasesWithoutTheFirstAttemptsKey(t *testing.T) {
	alias := func(id, target string) schemas.Key {
		return schemas.Key{ID: id, Name: id, Models: schemas.WhiteList{"*"}, Aliases: schemas.KeyAliases{"best": {ModelID: target}}}
	}
	pc := buildProviderConfig("anthropic", []string{"best"})
	pc.BlacklistedModels = []string{"claude-opus-4-5"}
	plugin := callerCredentialPlugin(t, schemas.Anthropic, nil, []schemas.Key{alias("k1", "claude-opus-4-5"), alias("k2", "claude-haiku-4-5")}, pc)
	for name, first := range map[string]struct {
		key   schemas.BifrostContextKey
		value any
	}{
		"stored":       {},
		"direct key":   {schemas.BifrostContextKeyDirectKey, schemas.Key{ID: "direct"}},
		"key id pin":   {schemas.BifrostContextKeyAPIKeyID, "k2"},
		"key name pin": {schemas.BifrostContextKeyAPIKeyName, "k2"},
		"router's pin": {schemas.BifrostContextKeyRoutingPinnedAPIKeyID, "k2"},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := presentCtx(mcpTestVKValue)
			if first.key != "" {
				ctx.SetValue(first.key, first.value)
			}
			access, err := plugin.ResolveFallbackAccess(ctx, schemas.Anthropic, schemas.ResponsesRequest)
			require.NoError(t, err)
			assert.False(t, access.IsModelAllowed("anthropic", "best"))

			if first.key != "" {
				ctx.ClearValue(first.key)
			}
			_, refused := plugin.Evaluate(ctx, &EvaluationRequest{Provider: schemas.Anthropic, Model: "best", RequestType: schemas.ResponsesRequest})
			require.NotNil(t, refused, "governance refuses the fallback itself")
		})
	}
}

// A batch item is matched literally but a configured key runs it, so a wildcard still answers with
// what the configured keys serve.
func TestLiteralModelOnAConfiguredKeyStaysHeldToTheKeys(t *testing.T) {
	plugin := callerCredentialPlugin(t, schemas.Anthropic, nil, nil, buildProviderConfig("anthropic", []string{"*"}))
	_, refused := plugin.Evaluate(presentCtx(mcpTestVKValue), &EvaluationRequest{Provider: schemas.Anthropic, Model: "claude-haiku-4-5", RequestType: schemas.ResponsesRequest, LiteralModel: true})
	require.NotNil(t, refused)
	assert.Equal(t, 403, *refused.StatusCode)
}

// A request admitted on the caller's credential still answers to the limits of the provider config
// that admitted it.
func TestCallerCredentialKeepsTheVirtualKeysProviderLimits(t *testing.T) {
	exhausted := buildRateLimitWithUsage("rl-caller", 1_000_000, 0, 1, 1)
	plugin := callerCredentialPlugin(t, schemas.Anthropic, nil, nil, buildProviderConfigWithRateLimit("anthropic", []string{"*"}, exhausted))
	for key, value := range map[schemas.BifrostContextKey]any{
		schemas.BifrostContextKeySkipKeySelection: true,
		schemas.BifrostContextKeyDirectKey:        schemas.Key{ID: "direct"},
	} {
		ctx := presentCtx(mcpTestVKValue)
		ctx.SetValue(key, value)
		_, refused := plugin.Evaluate(ctx, &EvaluationRequest{Provider: schemas.Anthropic, Model: "claude-haiku-4-5", RequestType: schemas.ResponsesRequest})
		require.NotNil(t, refused, "%v", key)
		assert.Equal(t, 429, *refused.StatusCode, "%v", key)
		status := plugin.store.GetBudgetAndRateLimitStatus(ctx, schemas.Anthropic, "claude-haiku-4-5", nil, nil, nil)
		assert.GreaterOrEqual(t, status.RateLimitRequestPercentUsed, 100.0, "%v: routing must see the limit that refuses", key)
	}
}

// What a caller's own credential may list is what it may use: neither listing drops a model only
// because no configured key serves it, and both still drop a blacklisted one.
func TestCallerCredentialListingsMatchWhatItMayUse(t *testing.T) {
	list := func(t *testing.T, provider schemas.ModelProvider, requestType schemas.RequestType, key schemas.BifrostContextKey, value any) string {
		pc := buildProviderConfig(string(provider), []string{"*"})
		pc.BlacklistedModels = []string{"blocked"}
		plugin := callerCredentialPlugin(t, provider, nil, nil, pc)
		ctx := presentCtx(mcpTestVKValue)
		ctx.SetValue(key, value)
		_, err := plugin.ResolveAccess(ctx)
		require.NoError(t, err)
		extra := schemas.BifrostResponseExtraFields{RequestType: requestType, Provider: provider}
		resp := &schemas.BifrostResponse{}
		if requestType == schemas.PassthroughRequest {
			ctx.SetValue(schemas.BifrostContextKeyPassthroughModelListFilter, schemas.PassthroughModelListFilter(csvModelListFilter))
			resp.PassthroughResponse = modelListResponse(200, "open,blocked")
			resp.PassthroughResponse.ExtraFields = extra
		} else {
			resp.ListModelsResponse = &schemas.BifrostListModelsResponse{ExtraFields: extra, Data: []schemas.Model{
				{ID: string(provider) + "/open"}, {ID: string(provider) + "/blocked"},
			}}
		}
		_, _, err = plugin.PostLLMHook(ctx, resp, nil)
		require.NoError(t, err)
		if resp.PassthroughResponse != nil {
			return string(resp.PassthroughResponse.Body)
		}
		var ids []string
		for _, m := range resp.ListModelsResponse.Data {
			ids = append(ids, m.ID)
		}
		return strings.Join(ids, ",")
	}
	assert.Equal(t, "anthropic/open", list(t, schemas.Anthropic, schemas.ListModelsRequest, schemas.BifrostContextKeyDirectKey, schemas.Key{ID: "direct"}))
	assert.Equal(t, "open", list(t, schemas.OpenAI, schemas.PassthroughRequest, schemas.BifrostContextKeySkipKeySelection, true))
}

// Inline batch items reach the provider exactly as written: key selection resolves the request's
// own model, never an item's. An item is therefore held to its literal name, so an alias of an
// allowed model that is also a real upstream model cannot slip through as the allowed one.
func TestBatchItemModelsAreCheckedByLiteralName(t *testing.T) {
	store := &liveFixture{configuredProviders: map[schemas.ModelProvider]configstore.ProviderConfig{schemas.Anthropic: {}}, providerKeys: map[schemas.ModelProvider][]schemas.Key{
		schemas.Anthropic: {{ID: "k1", Models: schemas.WhiteList{"*"}, Aliases: schemas.KeyAliases{"claude-opus-4-6": {ModelID: "claude-sonnet-4-6"}}}},
	}}
	vk := buildVirtualKeyWithProviders("vk-batch", mcpTestVKValue, "batch-vk", []configstoreTables.TableVirtualKeyProviderConfig{
		withAllKeys(buildProviderConfig("anthropic", []string{"claude-sonnet-4-6"})),
	})
	logger := NewMockLogger()
	local, err := newTestGovernanceStore(t, logger, &configstore.GovernanceConfig{
		VirtualKeys: []configstoreTables.TableVirtualKey{*vk},
	}, nil, store)
	require.NoError(t, err)
	plugin, err := InitFromStore(context.Background(), &Config{}, logger, local, nil, catalogForTest(t, nil), nil, local.live)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, plugin.Cleanup()) })

	batch := func(requestModel string, itemModels ...string) *schemas.BifrostRequest {
		items := make([]schemas.BatchRequestItem, 0, len(itemModels))
		for i, m := range itemModels {
			items = append(items, schemas.BatchRequestItem{CustomID: fmt.Sprintf("item-%d", i), Params: map[string]any{"model": m}})
		}
		return &schemas.BifrostRequest{RequestType: schemas.BatchCreateRequest, BatchCreateRequest: &schemas.BifrostBatchCreateRequest{Provider: schemas.Anthropic, Model: &requestModel, Requests: items}}
	}
	rawItems := func(requestModel string, items ...schemas.BatchRequestItem) *schemas.BifrostRequest {
		return &schemas.BifrostRequest{RequestType: schemas.BatchCreateRequest, BatchCreateRequest: &schemas.BifrostBatchCreateRequest{Provider: schemas.Anthropic, Model: &requestModel, Requests: items}}
	}
	for _, tc := range []struct {
		name    string
		req     *schemas.BifrostRequest
		blocked bool
	}{
		{"item names the allowed model", batch("claude-sonnet-4-6", "claude-sonnet-4-6"), false},
		{"item names an alias of the allowed model", batch("claude-sonnet-4-6", "claude-opus-4-6"), true},
		{"the request's own model may be an alias", batch("claude-opus-4-6", "claude-sonnet-4-6"), false},
		{"an item repeating the request's alias is still literal", batch("claude-opus-4-6", "claude-opus-4-6"), true},
		{"an alias in the OpenAI-shaped body is refused", rawItems("claude-sonnet-4-6", schemas.BatchRequestItem{CustomID: "i", Body: map[string]any{"model": "claude-opus-4-6"}}), true},
		{"a non-string model next to no other model is not literal-checked", rawItems("claude-sonnet-4-6", schemas.BatchRequestItem{CustomID: "i", Body: map[string]any{"model": 123}}), false},
		{"body allowed, params names a model that is not allowed, is refused", rawItems("claude-sonnet-4-6", schemas.BatchRequestItem{CustomID: "i", Body: map[string]any{"model": "claude-sonnet-4-6"}, Params: map[string]any{"model": "claude-opus-4-6"}}), true},
		{"body and params both naming the allowed model are admitted", rawItems("claude-sonnet-4-6", schemas.BatchRequestItem{CustomID: "i", Body: map[string]any{"model": "claude-sonnet-4-6"}, Params: map[string]any{"model": "claude-sonnet-4-6"}}), false},
		{"an empty body model does not hide a params alias", rawItems("claude-sonnet-4-6", schemas.BatchRequestItem{CustomID: "i", Body: map[string]any{"model": ""}, Params: map[string]any{"model": "claude-opus-4-6"}}), true},
		{"a non-string body model falls through to a string params alias, which is refused", rawItems("claude-sonnet-4-6", schemas.BatchRequestItem{CustomID: "i", Body: map[string]any{"model": 123}, Params: map[string]any{"model": "claude-opus-4-6"}}), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := presentCtx(mcpTestVKValue)
			require.NoError(t, plugin.PreRequestHook(ctx, tc.req))
			_, shortCircuit, err := plugin.PreLLMHook(ctx, tc.req)
			require.NoError(t, err)
			if tc.blocked {
				require.NotNil(t, shortCircuit, "an item that names an alias must be refused")
				return
			}
			require.Nil(t, shortCircuit)
		})
	}
}

// An inline batch item runs the model as written, so an alias item is never resolved to its target
// and an exhausted limit on that target must not block it; the batch request's own model is the one
// pass that is resolved through the alias, and the literal marking must not outlive the item passes.
func TestBatchItemLiteralModelTakesNoAliasTargetLimits(t *testing.T) {
	store := &liveFixture{configuredProviders: map[schemas.ModelProvider]configstore.ProviderConfig{schemas.Anthropic: {}}, providerKeys: map[schemas.ModelProvider][]schemas.Key{
		schemas.Anthropic: {{ID: "k1", Models: schemas.WhiteList{"*"}, Aliases: schemas.KeyAliases{"claude-opus-4-6": {ModelID: "claude-sonnet-4-6"}}}},
	}}
	vk := buildVirtualKeyWithProviders("vk-batch", mcpTestVKValue, "batch-vk", []configstoreTables.TableVirtualKeyProviderConfig{
		withAllKeys(buildProviderConfig("anthropic", []string{"claude-opus-4-6", "claude-sonnet-4-6", "claude-haiku-4-5"})),
	})
	provider := "anthropic"
	exhausted := buildModelConfig("sonnet-exhausted", "claude-sonnet-4-6", &provider, buildBudgetWithUsage("b-sonnet-exhausted", 10.0, 10.0, "1d"), nil)
	logger := NewMockLogger()
	local, err := newTestGovernanceStore(t, logger, &configstore.GovernanceConfig{
		VirtualKeys:  []configstoreTables.TableVirtualKey{*vk},
		ModelConfigs: []configstoreTables.TableModelConfig{*exhausted},
		Budgets:      exhausted.Budgets,
	}, nil, store)
	require.NoError(t, err)
	plugin, err := InitFromStore(context.Background(), &Config{}, logger, local, nil, catalogForTest(t, nil), nil, local.live)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, plugin.Cleanup()) })

	batch := func(requestModel, itemModel string) *schemas.BifrostRequest {
		return &schemas.BifrostRequest{RequestType: schemas.BatchCreateRequest, BatchCreateRequest: &schemas.BifrostBatchCreateRequest{
			Provider: schemas.Anthropic, Model: &requestModel,
			Requests: []schemas.BatchRequestItem{{CustomID: "i", Params: map[string]any{"model": itemModel}}},
		}}
	}
	run := func(req *schemas.BifrostRequest) (*schemas.BifrostContext, *schemas.LLMPluginShortCircuit) {
		ctx := presentCtx(mcpTestVKValue)
		require.NoError(t, plugin.PreRequestHook(ctx, req))
		_, shortCircuit, err := plugin.PreLLMHook(ctx, req)
		require.NoError(t, err)
		return ctx, shortCircuit
	}

	// The item names the alias literally and the request's own model is the allowed target's sibling.
	ctx, shortCircuit := run(batch("claude-opus-4-6", "claude-opus-4-6"))
	// The request's own model is still resolved through the alias, so the exhausted target applies to it.
	require.NotNil(t, shortCircuit, "the request's own alias model still answers to its target")
	marked, _ := ctx.Value(literalLimitsContextKey).(bool)
	assert.False(t, marked, "the literal marking must not outlive the item passes")

	// Items alone, with the request's own model on an unlimited name, are admitted.
	ctx, shortCircuit = run(batch("claude-haiku-4-5", "claude-opus-4-6"))
	require.Nil(t, shortCircuit, "an item that runs as written takes no limit from the alias target")
	marked, _ = ctx.Value(literalLimitsContextKey).(bool)
	assert.False(t, marked, "the literal marking must not outlive the item passes")
}

// A literal check still honours the custom-provider exemption: an unrestricted allowlist on a
// custom provider that cannot list models admits any name, since the catalog cannot know them.
func TestBatchItemLiteralCheckKeepsCustomProviderExemption(t *testing.T) {
	store := &liveFixture{configuredProviders: map[schemas.ModelProvider]configstore.ProviderConfig{
		"acme": {CustomProviderConfig: &schemas.CustomProviderConfig{BaseProviderType: schemas.Anthropic, AllowedRequests: &schemas.AllowedRequests{ChatCompletion: true}}},
	}}
	vk := buildVirtualKeyWithProviders("vk-custom", mcpTestVKValue, "custom-vk", []configstoreTables.TableVirtualKeyProviderConfig{
		buildProviderConfig("acme", []string{"*"}),
	})
	logger := NewMockLogger()
	local, err := newTestGovernanceStore(t, logger, &configstore.GovernanceConfig{
		VirtualKeys: []configstoreTables.TableVirtualKey{*vk},
	}, nil, store)
	require.NoError(t, err)
	plugin, err := InitFromStore(context.Background(), &Config{}, logger, local, nil, catalogForTest(t, nil), nil, local.live)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, plugin.Cleanup()) })

	model := "private-model-the-catalog-does-not-know"
	req := &schemas.BifrostRequest{RequestType: schemas.BatchCreateRequest, BatchCreateRequest: &schemas.BifrostBatchCreateRequest{
		Provider: "acme", Model: &model,
		Requests: []schemas.BatchRequestItem{{CustomID: "item-0", Params: map[string]any{"model": model}}},
	}}
	ctx := presentCtx(mcpTestVKValue)
	require.NoError(t, plugin.PreRequestHook(ctx, req))
	_, shortCircuit, err := plugin.PreLLMHook(ctx, req)
	require.NoError(t, err)
	require.Nil(t, shortCircuit, "an item on a custom provider that cannot list models must be admitted")
}

// BenchmarkPreLLMHookBatchCreate measures the governance pre-hook for batch creates under a
// virtual key: a file-based batch, whose models are not visible on the request, and an inline
// batch whose items are each evaluated.
func BenchmarkPreLLMHookBatchCreate(b *testing.B) {
	plugin := newAccessTestPlugin(b, buildVKForMCPStamping(nil), nil)
	model := "gpt-4o"
	cases := []struct {
		name  string
		build func() *schemas.BifrostRequest
	}{
		{"file_batch", func() *schemas.BifrostRequest {
			return &schemas.BifrostRequest{RequestType: schemas.BatchCreateRequest, BatchCreateRequest: &schemas.BifrostBatchCreateRequest{Provider: schemas.OpenAI, Model: &model, InputFileID: "file-bench"}}
		}},
		{"inline_batch", func() *schemas.BifrostRequest {
			return &schemas.BifrostRequest{RequestType: schemas.BatchCreateRequest, BatchCreateRequest: &schemas.BifrostBatchCreateRequest{Provider: schemas.OpenAI, Model: &model, Requests: []schemas.BatchRequestItem{
				{CustomID: "a", Body: map[string]any{"model": "gpt-4o"}},
				{CustomID: "b", Body: map[string]any{"model": "gpt-4o-mini"}},
			}}}
		}},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				if _, _, err := plugin.PreLLMHook(presentCtx(mcpTestVKValue), tc.build()); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// BenchmarkPreLLMHookKeyAliases is the governance pre-hook for a virtual key with an explicit model
// list, end to end (access, model check, limits). "no_aliases" is the common case, a provider whose
// keys carry no alias; "aliases_unused" names an allowed model on a provider that has aliases; the
// rest name an alias, unrestricted, restricted to the virtual key's keys, and pinned to a key.
func BenchmarkPreLLMHookKeyAliases(b *testing.B) {
	aliased := []schemas.Key{
		{ID: "k1", Models: schemas.WhiteList{"*"}, Aliases: schemas.KeyAliases{"best-gpt": {ModelID: "gpt-4o"}}},
		{ID: "k2", Models: schemas.WhiteList{"*"}, Aliases: schemas.KeyAliases{"best-gpt": {ModelID: "gpt-4o"}}},
	}
	store := &liveFixture{configuredProviders: map[schemas.ModelProvider]configstore.ProviderConfig{schemas.OpenAI: {}, schemas.Anthropic: {}}, providerKeys: map[schemas.ModelProvider][]schemas.Key{
		schemas.OpenAI:    aliased,
		schemas.Anthropic: {{ID: "a1", Models: schemas.WhiteList{"*"}}},
	}}
	onK1 := buildProviderConfig("openai", []string{"gpt-4o"})
	onK1.Keys = []configstoreTables.TableKey{{KeyID: "k1", Provider: "openai"}}
	vks := []configstoreTables.TableVirtualKey{
		*buildVirtualKeyWithProviders("vk-all", "sk-bf-all", "all", []configstoreTables.TableVirtualKeyProviderConfig{
			withAllKeys(buildProviderConfig("openai", []string{"gpt-4o"})),
			withAllKeys(buildProviderConfig("anthropic", []string{"claude-sonnet-4-6"})),
		}),
		*buildVirtualKeyWithProviders("vk-k1", "sk-bf-k1", "k1", []configstoreTables.TableVirtualKeyProviderConfig{onK1}),
	}
	logger := NewMockLogger()
	local, err := newTestGovernanceStore(b, logger, &configstore.GovernanceConfig{VirtualKeys: vks}, nil, store)
	if err != nil {
		b.Fatal(err)
	}
	plugin, err := InitFromStore(context.Background(), &Config{}, logger, local, nil, catalogForTest(b, nil), nil, local.live)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = plugin.Cleanup() })
	for _, tc := range []struct {
		name, vk string
		provider schemas.ModelProvider
		model    string
		pin      string
	}{
		{"no_aliases", "all", schemas.Anthropic, "claude-sonnet-4-6", ""},
		{"aliases_unused", "all", schemas.OpenAI, "gpt-4o", ""},
		{"alias_used", "all", schemas.OpenAI, "best-gpt", ""},
		{"alias_vk_keys", "k1", schemas.OpenAI, "best-gpt", ""},
		{"alias_pinned", "all", schemas.OpenAI, "best-gpt", "k1"},
	} {
		run := func() *schemas.LLMPluginShortCircuit {
			ctx := presentCtx("sk-bf-" + tc.vk)
			if tc.pin != "" {
				ctx.SetValue(schemas.BifrostContextKeyAPIKeyID, tc.pin)
			}
			_, sc, err := plugin.PreLLMHook(ctx, &schemas.BifrostRequest{RequestType: schemas.ChatCompletionRequest, ChatRequest: &schemas.BifrostChatRequest{Provider: tc.provider, Model: tc.model}})
			if err != nil {
				b.Fatal(err)
			}
			return sc
		}
		if sc := run(); sc != nil {
			b.Fatalf("%s: refused", tc.name)
		}
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				run()
			}
		})
	}
}

// BenchmarkPreLLMHookPassthroughBodyModels measures the governance pre-hook for passthrough
// requests whose body names the models the provider runs: a Runware task array with one model,
// one mixing two models, and a GenAI body naming its model as a resource.
func BenchmarkPreLLMHookPassthroughBodyModels(b *testing.B) {
	vk := buildVirtualKeyWithProviders("vk-pt", "sk-bf-pt", "Passthrough VK", []configstoreTables.TableVirtualKeyProviderConfig{
		buildProviderConfig("runware", []string{"*"}),
		buildProviderConfig("gemini", []string{"*"}),
	})
	plugin := newAccessTestPlugin(b, vk, nil)
	cases := []struct {
		name     string
		provider schemas.ModelProvider
		model    string
		body     string
	}{
		{"runware_single_model", schemas.Runware, "runware:100@1", `[{"taskType":"imageInference","taskUUID":"00000000-0000-0000-0000-000000000001","model":"runware:100@1","positivePrompt":"x","width":512,"height":512}]`},
		{"runware_mixed_models", schemas.Runware, "", `[{"taskType":"imageInference","model":"runware:100@1","positivePrompt":"x"},{"taskType":"imageInference","model":"runware:101@1","positivePrompt":"y"}]`},
		{"genai_resource_model", schemas.Gemini, "gemini-embedding-001", `{"model":"models/gemini-embedding-001","content":{"parts":[{"text":"x"}]}}`},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				req := &schemas.BifrostRequest{RequestType: schemas.PassthroughRequest, PassthroughRequest: &schemas.BifrostPassthroughRequest{Provider: tc.provider, Model: tc.model, Method: "POST", Path: "/v1", Body: []byte(tc.body)}}
				if _, _, err := plugin.PreLLMHook(presentCtx("sk-bf-pt"), req); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func TestBatchItemModels(t *testing.T) {
	item := func(body, params map[string]any) schemas.BatchRequestItem {
		return schemas.BatchRequestItem{Body: body, Params: params}
	}
	create := func(items ...schemas.BatchRequestItem) *schemas.BifrostRequest {
		return &schemas.BifrostRequest{RequestType: schemas.BatchCreateRequest, BatchCreateRequest: &schemas.BifrostBatchCreateRequest{Requests: items}}
	}
	for _, tc := range []struct {
		name string
		req  *schemas.BifrostRequest
		want []string
	}{
		{"non-batch request", &schemas.BifrostRequest{RequestType: schemas.ChatCompletionRequest}, nil},
		{"batch type without a create payload", &schemas.BifrostRequest{RequestType: schemas.BatchCreateRequest}, nil},
		{"no inline items", create(), nil},
		{"duplicates collapse", create(item(nil, map[string]any{"model": "a"}), item(map[string]any{"model": "a"}, nil)), []string{"a"}},
		{"empty model skipped", create(item(nil, map[string]any{"model": ""}), item(nil, map[string]any{"model": "a"})), []string{"a"}},
		{"non-string model skipped", create(item(nil, map[string]any{"model": 123}), item(nil, map[string]any{"model": "a"})), []string{"a"}},
		{"both maps naming different models returns both, body first", create(item(map[string]any{"model": "body"}, map[string]any{"model": "params"})), []string{"body", "params"}},
		{"empty body model does not hide params model", create(item(map[string]any{"model": ""}, map[string]any{"model": "x"})), []string{"x"}},
		{"mixed non-string body and string params", create(item(map[string]any{"model": 123}, map[string]any{"model": "x"})), []string{"x"}},
		{"params used when body has no model", create(item(map[string]any{"x": 1}, map[string]any{"model": "params"})), []string{"params"}},
		{"order is first seen", create(item(nil, map[string]any{"model": "b"}), item(map[string]any{"model": "a"}, nil), item(nil, map[string]any{"model": "b"})), []string{"b", "a"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, BatchItemModels(tc.req))
		})
	}
}

// budgetResolverForTest returns a resolver over a new, empty live store closed when the test ends;
// with no providers configured it answers as a resolver without one did.
func budgetResolverForTest(t testing.TB, store GovernanceStore, modelCatalog *modelcatalog.ModelCatalog, logger schemas.Logger) *BudgetResolver {
	t.Helper()
	live, err := livestore.New()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(live.Close)
	resolver, err := NewBudgetResolver(store, modelCatalog, live, logger)
	if err != nil {
		t.Fatal(err)
	}
	return resolver
}
