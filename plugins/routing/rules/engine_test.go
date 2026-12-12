package rules

import (
	"context"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/google/cel-go/cel"
	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/grant"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/framework/livestore/livestoretest"
	"github.com/maximhq/bifrost/framework/routing"
	"github.com/maximhq/bifrost/plugins/governance"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// withUser adds the calling user to a scope, for tests that vary the user independently of the credential.
func withUser(scope GovernanceScope, userID string) GovernanceScope {
	scope.UserID = userID
	return scope
}

// scopeOf is the governance scope a virtual key resolves to. Production reads these identifiers off the
// context, where resolving the request's access stamped them; a test that wants "a key under a team under
// a customer" is clearest saying so as rows, so this mirrors that mapping in one place.
func scopeOf(vk *configstoreTables.TableVirtualKey) GovernanceScope {
	if vk == nil {
		return GovernanceScope{}
	}
	scope := GovernanceScope{VirtualKeyID: vk.ID, VirtualKeyName: vk.Name}
	if vk.Team != nil {
		scope.TeamID, scope.TeamName = vk.Team.ID, vk.Team.Name
		if vk.Team.Customer != nil {
			scope.CustomerID, scope.CustomerName = vk.Team.Customer.ID, vk.Team.Customer.Name
		}
	}
	// A customer the key names directly wins over the one reached through its team, which is the order
	// resolving the access stamps them in; a helper that disagreed would have tests assert a scope no
	// request ever carries.
	if vk.Customer != nil {
		scope.CustomerID, scope.CustomerName = vk.Customer.ID, vk.Customer.Name
	}
	return scope
}

// TestBuildScopeChain_GlobalOnly tests scope chain with no VirtualKey
func TestBuildScopeChain_GlobalOnly(t *testing.T) {
	chain := buildScopeChain(GovernanceScope{})

	require.Equal(t, 1, len(chain))
	assert.Equal(t, "global", chain[0].ScopeName)
	assert.Equal(t, "", chain[0].ScopeID)
}

// TestBuildScopeChain_VirtualKeyOnly tests scope chain with only VirtualKey
func TestBuildScopeChain_VirtualKeyOnly(t *testing.T) {
	vk := &configstoreTables.TableVirtualKey{
		ID:   "vk-123",
		Name: "test-vk",
	}

	chain := buildScopeChain(scopeOf(vk))

	require.Equal(t, 2, len(chain))
	assert.Equal(t, "virtual_key", chain[0].ScopeName)
	assert.Equal(t, "vk-123", chain[0].ScopeID)
	assert.Equal(t, "global", chain[1].ScopeName)
	assert.Equal(t, "", chain[1].ScopeID)
}

// TestBuildScopeChain_WithTeam tests scope chain with VirtualKey and Team
func TestBuildScopeChain_WithTeam(t *testing.T) {
	team := &configstoreTables.TableTeam{
		ID:   "team-456",
		Name: "premium-team",
	}

	vk := &configstoreTables.TableVirtualKey{
		ID:   "vk-123",
		Name: "test-vk",
		Team: team,
	}

	chain := buildScopeChain(scopeOf(vk))

	require.Equal(t, 3, len(chain))
	assert.Equal(t, "virtual_key", chain[0].ScopeName)
	assert.Equal(t, "vk-123", chain[0].ScopeID)
	assert.Equal(t, "team", chain[1].ScopeName)
	assert.Equal(t, "team-456", chain[1].ScopeID)
	assert.Equal(t, "global", chain[2].ScopeName)
}

// TestBuildScopeChain_FullHierarchy tests scope chain with full hierarchy
func TestBuildScopeChain_FullHierarchy(t *testing.T) {
	customer := &configstoreTables.TableCustomer{
		ID:   "cust-789",
		Name: "acme-corp",
	}

	team := &configstoreTables.TableTeam{
		ID:       "team-456",
		Name:     "premium-team",
		Customer: customer,
	}

	vk := &configstoreTables.TableVirtualKey{
		ID:   "vk-123",
		Name: "test-vk",
		Team: team,
	}

	chain := buildScopeChain(scopeOf(vk))

	require.Equal(t, 4, len(chain))
	assert.Equal(t, "virtual_key", chain[0].ScopeName)
	assert.Equal(t, "vk-123", chain[0].ScopeID)
	assert.Equal(t, "team", chain[1].ScopeName)
	assert.Equal(t, "team-456", chain[1].ScopeID)
	assert.Equal(t, "customer", chain[2].ScopeName)
	assert.Equal(t, "cust-789", chain[2].ScopeID)
	assert.Equal(t, "global", chain[3].ScopeName)
	assert.Equal(t, "", chain[3].ScopeID)
}

// TestBuildScopeChain_UserOnly verifies a session-authenticated request with
// no virtual key still gets a user level ahead of global.
func TestBuildScopeChain_UserOnly(t *testing.T) {
	chain := buildScopeChain(GovernanceScope{UserID: "user-1"})

	require.Equal(t, 2, len(chain))
	assert.Equal(t, "user", chain[0].ScopeName)
	assert.Equal(t, "user-1", chain[0].ScopeID)
	assert.Equal(t, "global", chain[1].ScopeName)
}

// TestBuildScopeChain_FullHierarchyWithUser verifies the user level slots
// between virtual_key and team: VirtualKey > User > Team > Customer > Global.
func TestBuildScopeChain_FullHierarchyWithUser(t *testing.T) {
	customer := &configstoreTables.TableCustomer{ID: "cust-789", Name: "acme-corp"}
	team := &configstoreTables.TableTeam{ID: "team-456", Name: "premium-team", Customer: customer}
	vk := &configstoreTables.TableVirtualKey{ID: "vk-123", Name: "test-vk", Team: team}

	chain := buildScopeChain(withUser(scopeOf(vk), "user-1"))

	require.Equal(t, 5, len(chain))
	assert.Equal(t, "virtual_key", chain[0].ScopeName)
	assert.Equal(t, "vk-123", chain[0].ScopeID)
	assert.Equal(t, "user", chain[1].ScopeName)
	assert.Equal(t, "user-1", chain[1].ScopeID)
	assert.Equal(t, "team", chain[2].ScopeName)
	assert.Equal(t, "customer", chain[3].ScopeName)
	assert.Equal(t, "global", chain[4].ScopeName)
}

// TestGetDefaultRouting tests getting default routing from context
func TestGetDefaultRouting(t *testing.T) {
	ctx := &EvaluationContext{
		Provider: schemas.OpenAI,
		Model:    "gpt-4o",
	}

	decision := getDefaultRouting(ctx)

	assert.NotNil(t, decision)
	assert.Equal(t, "openai", decision.Provider)
	assert.Equal(t, "gpt-4o", decision.Model)
	assert.Equal(t, 0, len(decision.Fallbacks))
	assert.Equal(t, "0", decision.MatchedRuleID)
}

// TestGetDefaultRouting_NilContext tests GetDefaultRouting with nil context
func TestGetDefaultRouting_NilContext(t *testing.T) {
	decision := getDefaultRouting(nil)
	assert.Nil(t, decision)
}

// TestApplyRoutingDecision tests applying a routing decision to context
func TestApplyRoutingDecision(t *testing.T) {
	ctx := &EvaluationContext{
		Provider: schemas.OpenAI,
		Model:    "gpt-4o",
	}

	decision := &Decision{
		Provider: "azure",
		Model:    "gpt-4-turbo",
	}

	updated := applyRoutingDecision(ctx, decision)

	assert.Equal(t, schemas.Azure, updated.Provider)
	assert.Equal(t, "gpt-4-turbo", updated.Model)
	// Original context should not be modified
	assert.Equal(t, schemas.OpenAI, ctx.Provider)
	assert.Equal(t, "gpt-4o", ctx.Model)
}

// TestApplyRoutingDecision_NilDecision tests applyRoutingDecision with nil decision
func TestApplyRoutingDecision_NilDecision(t *testing.T) {
	ctx := &EvaluationContext{
		Provider: schemas.OpenAI,
		Model:    "gpt-4o",
	}

	updated := applyRoutingDecision(ctx, nil)
	assert.Equal(t, ctx, updated)
}

// TestValidateRoutingDecision_Valid tests validating a valid decision
func TestValidateRoutingDecision_Valid(t *testing.T) {
	decision := &Decision{
		Provider: "openai",
		Model:    "gpt-4o",
	}

	err := validateRoutingDecision(decision)
	assert.NoError(t, err)
}

// TestValidateRoutingDecision_NilDecision tests validating nil decision
func TestValidateRoutingDecision_NilDecision(t *testing.T) {
	err := validateRoutingDecision(nil)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "cannot be nil")
}

// TestValidateRoutingDecision_MissingProvider tests validating with missing provider
func TestValidateRoutingDecision_MissingProvider(t *testing.T) {
	decision := &Decision{
		Model: "gpt-4o",
	}

	err := validateRoutingDecision(decision)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "provider")
}

// TestValidateRoutingDecision_MissingModel tests validating with missing model
func TestValidateRoutingDecision_MissingModel(t *testing.T) {
	decision := &Decision{
		Provider: "openai",
	}

	err := validateRoutingDecision(decision)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "model")
}

// TestNewEngineRefusesALiveStoreWithoutClientSettings checks that the engine, which reads the chain depth
// from the client settings on every request, is not built on a live store holding none.
func TestNewEngineRefusesALiveStoreWithoutClientSettings(t *testing.T) {
	store, err := NewStore(livestoretest.New(t), NewMockLogger())
	require.NoError(t, err)
	_, err = NewEngine(store, NewMockGovernanceStore(), NewMockLogger())
	require.ErrorIs(t, err, livestore.ErrNoClientSettings)
}

// TestEvaluateRoutingRules_NilContext tests EvaluateRoutingRules with nil context
func TestEvaluateRoutingRules_NilContext(t *testing.T) {
	store, err := newTestRuleStore(t)
	require.NoError(t, err)

	engine, err := NewEngine(store.Store, NewMockGovernanceStore(), NewMockLogger())
	require.NoError(t, err)

	_, err = engine.EvaluateRoutingRules(schemas.NewBifrostContext(context.Background(), time.Now()), nil)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "context cannot be nil")
}

// TestEvaluateRoutingRules_NoRulesMatch tests EvaluateRoutingRules when no rules match
func TestEvaluateRoutingRules_NoRulesMatch(t *testing.T) {
	store, err := newTestRuleStore(t)
	require.NoError(t, err)

	engine, err := NewEngine(store.Store, NewMockGovernanceStore(), NewMockLogger())
	require.NoError(t, err)

	ctx := &EvaluationContext{
		Provider:    schemas.OpenAI,
		Model:       "gpt-4o",
		Headers:     map[string]string{},
		QueryParams: map[string]string{},
	}

	decision, err := engine.EvaluateRoutingRules(schemas.NewBifrostContext(context.Background(), time.Now()), ctx)
	assert.NoError(t, err)
	assert.Nil(t, decision)
}

// TestEvaluateRoutingRules_GlobalRuleMatches tests global scope rule matching
func TestEvaluateRoutingRules_GlobalRuleMatches(t *testing.T) {
	store, err := newTestRuleStore(t)
	require.NoError(t, err)
	bgCtx := schemas.NewBifrostContext(context.Background(), time.Now())

	engine, err := NewEngine(store.Store, NewMockGovernanceStore(), NewMockLogger())
	require.NoError(t, err)

	// Create a global routing rule
	rule := &configstoreTables.TableRoutingRule{
		ID:            "1",
		Name:          "Global Rule",
		CelExpression: "model == 'gpt-4o'",
		Targets: []configstoreTables.TableRoutingTarget{
			{Provider: bifrost.Ptr("azure"), Model: bifrost.Ptr("gpt-4-turbo"), Weight: 1.0},
		},
		Enabled:  bifrost.Ptr(true),
		Scope:    "global",
		Priority: 0,
	}

	// Store the rule
	require.NoError(t, store.Put(context.Background(), rule))

	// Create routing context
	ctx := &EvaluationContext{
		Provider:    schemas.OpenAI,
		Model:       "gpt-4o",
		Headers:     map[string]string{},
		QueryParams: map[string]string{},
	}

	// Evaluate rules
	decision, err := engine.EvaluateRoutingRules(bgCtx, ctx)
	require.NoError(t, err)
	require.NotNil(t, decision)

	assert.Equal(t, "azure", decision.Provider)
	assert.Equal(t, "gpt-4-turbo", decision.Model)
	assert.Equal(t, "1", decision.MatchedRuleID)
	assert.Equal(t, "Global Rule", decision.MatchedRuleName)
}

// TestEvaluateRoutingRules_MultiTargetDeterministicWithPinnedKey tests weighted target selection
// with a seeded/stubbed approach: one target carries all the weight (1.0) and the other carries
// none (0.0). Because selectWeightedTarget accumulates weights and picks the first target whose
// cumulative sum exceeds the random draw — and rand.Float64()*1.0 always lies in [0,1) — the
// 1.0-weight target is always chosen regardless of the RNG state.  This gives us fully
// deterministic selection without modifying production code or reaching for a global-rand seed.
// The test also verifies that the pinned key_id from the winning target propagates into the
// Decision. Propagation from there onto the request context is covered by the plugin-level
// test in the parent package.
func TestEvaluateRoutingRules_MultiTargetDeterministicWithPinnedKey(t *testing.T) {
	store, err := newTestRuleStore(t)
	require.NoError(t, err)

	engine, err := NewEngine(store.Store, NewMockGovernanceStore(), NewMockLogger())
	require.NoError(t, err)

	bgCtx := schemas.NewBifrostContext(context.Background(), time.Now())

	const pinnedKeyID = "pinned-key-abc-123"

	// Two-target fixture: azure gets weight 1.0 (always wins), openai gets weight 0.0
	// (included in valid[] per the >= 0 filter but contributes 0 to cumulative, so it can
	// never be selected).  No RNG seeding is required — the outcome is guaranteed by the
	// weight distribution alone.
	rule := &configstoreTables.TableRoutingRule{
		ID:            "multi-1",
		Name:          "Multi-Target Rule",
		CelExpression: "model == 'gpt-4o'",
		Targets: []configstoreTables.TableRoutingTarget{
			{
				Provider: bifrost.Ptr("azure"),
				Model:    bifrost.Ptr("gpt-4-turbo"),
				KeyID:    bifrost.Ptr(pinnedKeyID),
				Weight:   1.0,
			},
			{
				Provider: bifrost.Ptr("openai"),
				Model:    bifrost.Ptr("gpt-3.5"),
				Weight:   0.0,
			},
		},
		Enabled:  bifrost.Ptr(true),
		Scope:    "global",
		Priority: 0,
	}
	require.NoError(t, store.Put(context.Background(), rule))

	routingCtx := &EvaluationContext{
		Provider:    schemas.OpenAI,
		Model:       "gpt-4o",
		Headers:     map[string]string{},
		QueryParams: map[string]string{},
	}

	decision, err := engine.EvaluateRoutingRules(bgCtx, routingCtx)
	require.NoError(t, err)
	require.NotNil(t, decision)

	// The 1.0-weight azure target must always be selected.
	assert.Equal(t, "azure", decision.Provider)
	assert.Equal(t, "gpt-4-turbo", decision.Model)
	assert.Equal(t, "multi-1", decision.MatchedRuleID)
	assert.Equal(t, "Multi-Target Rule", decision.MatchedRuleName)

	// KeyID must be propagated through the routing decision.
	assert.Equal(t, pinnedKeyID, decision.KeyID)
}

// TestEvaluateRoutingRules_ScopePrecedence tests virtual_key scope takes precedence over global
func TestEvaluateRoutingRules_ScopePrecedence(t *testing.T) {
	store, err := newTestRuleStore(t)
	require.NoError(t, err)
	bgCtx := schemas.NewBifrostContext(context.Background(), time.Now())

	engine, err := NewEngine(store.Store, NewMockGovernanceStore(), NewMockLogger())
	require.NoError(t, err)

	// Create global rule
	globalRule := &configstoreTables.TableRoutingRule{
		ID:            "1",
		Name:          "Global Rule",
		CelExpression: "model == 'gpt-4o'",
		Targets: []configstoreTables.TableRoutingTarget{
			{Provider: bifrost.Ptr("openai"), Model: bifrost.Ptr("gpt-4o"), Weight: 1.0},
		},
		Enabled:  bifrost.Ptr(true),
		Scope:    "global",
		Priority: 0,
	}
	require.NoError(t, store.Put(context.Background(), globalRule))

	// Create VK-specific rule (should take precedence)
	vkRule := &configstoreTables.TableRoutingRule{
		ID:            "2",
		Name:          "VK Rule",
		CelExpression: "model == 'gpt-4o'",
		Targets: []configstoreTables.TableRoutingTarget{
			{Provider: bifrost.Ptr("azure"), Model: bifrost.Ptr("gpt-4-turbo"), Weight: 1.0},
		},
		Enabled:  bifrost.Ptr(true),
		Scope:    "virtual_key",
		ScopeID:  bifrost.Ptr("vk-123"),
		Priority: 10,
	}
	require.NoError(t, store.Put(context.Background(), vkRule))

	// Create routing context with VirtualKey
	vk := &configstoreTables.TableVirtualKey{
		ID:   "vk-123",
		Name: "test-vk",
	}

	ctx := &EvaluationContext{
		Scope:       scopeOf(vk),
		Provider:    schemas.OpenAI,
		Model:       "gpt-4o",
		Headers:     map[string]string{},
		QueryParams: map[string]string{},
	}

	// Evaluate rules
	decision, err := engine.EvaluateRoutingRules(bgCtx, ctx)
	require.NoError(t, err)
	require.NotNil(t, decision)

	// Should match VK rule, not global
	assert.Equal(t, "azure", decision.Provider)
	assert.Equal(t, "gpt-4-turbo", decision.Model)
	assert.Equal(t, "2", decision.MatchedRuleID)
}

// TestEvaluateRoutingRules_PriorityOrdering tests rules within scope are evaluated by priority.
// Lower numeric Priority is higher precedence (model/UI semantics); rules are ordered ASC.
func TestEvaluateRoutingRules_PriorityOrdering(t *testing.T) {
	store, err := newTestRuleStore(t)
	require.NoError(t, err)
	bgCtx := schemas.NewBifrostContext(context.Background(), time.Now())

	engine, err := NewEngine(store.Store, NewMockGovernanceStore(), NewMockLogger())
	require.NoError(t, err)

	// Low precedence rule (evaluated second): higher priority number
	rule1 := &configstoreTables.TableRoutingRule{
		ID:            "1",
		Name:          "Low Priority",
		CelExpression: "true",
		Targets: []configstoreTables.TableRoutingTarget{
			{Provider: bifrost.Ptr("openai"), Model: bifrost.Ptr("gpt-4o"), Weight: 1.0},
		},
		Enabled:  bifrost.Ptr(true),
		Scope:    "global",
		Priority: 10,
	}
	require.NoError(t, store.Put(context.Background(), rule1))

	// High precedence rule (evaluated first): lower priority number
	rule2 := &configstoreTables.TableRoutingRule{
		ID:            "2",
		Name:          "High Priority",
		CelExpression: "true",
		Targets: []configstoreTables.TableRoutingTarget{
			{Provider: bifrost.Ptr("azure"), Model: bifrost.Ptr("gpt-4-turbo"), Weight: 1.0},
		},
		Enabled:  bifrost.Ptr(true),
		Scope:    "global",
		Priority: 0,
	}
	require.NoError(t, store.Put(context.Background(), rule2))

	ctx := &EvaluationContext{
		Provider:    schemas.OpenAI,
		Model:       "gpt-4o",
		Headers:     map[string]string{},
		QueryParams: map[string]string{},
	}

	decision, err := engine.EvaluateRoutingRules(bgCtx, ctx)
	require.NoError(t, err)
	require.NotNil(t, decision)

	// Lower Priority value = higher precedence: "High Priority" (0) is evaluated first and matches
	assert.Equal(t, "azure", decision.Provider)
	assert.Equal(t, "2", decision.MatchedRuleID)
}

// TestResolveRoutingWithFallback_RuleMatches tests resolving with matching rule
func TestResolveRoutingWithFallback_RuleMatches(t *testing.T) {
	store, err := newTestRuleStore(t)
	require.NoError(t, err)
	bgCtx := schemas.NewBifrostContext(context.Background(), time.Now())

	rule := &configstoreTables.TableRoutingRule{
		ID:            "1",
		Name:          "Test Rule",
		CelExpression: "model == 'gpt-4o'",
		Targets: []configstoreTables.TableRoutingTarget{
			{Provider: bifrost.Ptr("azure"), Model: bifrost.Ptr("gpt-4-turbo"), Weight: 1.0},
		},
		Enabled:  bifrost.Ptr(true),
		Scope:    "global",
		Priority: 0,
	}
	require.NoError(t, store.Put(context.Background(), rule))

	ctx := &EvaluationContext{
		Provider:    schemas.OpenAI,
		Model:       "gpt-4o",
		Headers:     map[string]string{},
		QueryParams: map[string]string{},
	}

	engine, err := NewEngine(store.Store, NewMockGovernanceStore(), NewMockLogger())
	require.NoError(t, err)

	decision, err := resolveRoutingWithFallback(bgCtx, ctx, engine)
	require.NoError(t, err)
	require.NotNil(t, decision)

	assert.Equal(t, "azure", decision.Provider)
	assert.Equal(t, "gpt-4-turbo", decision.Model)
}

// TestResolveRoutingWithFallback_NoMatch tests resolving when no rule matches
func TestResolveRoutingWithFallback_NoMatch(t *testing.T) {
	store, err := newTestRuleStore(t)
	require.NoError(t, err)

	ctx := &EvaluationContext{
		Provider:    schemas.OpenAI,
		Model:       "gpt-4o",
		Headers:     map[string]string{},
		QueryParams: map[string]string{},
	}

	engine, err := NewEngine(store.Store, NewMockGovernanceStore(), NewMockLogger())
	require.NoError(t, err)

	decision, err := resolveRoutingWithFallback(schemas.NewBifrostContext(context.Background(), time.Now()), ctx, engine)
	require.NoError(t, err)
	require.NotNil(t, decision)

	// Should return default routing
	assert.Equal(t, "openai", decision.Provider)
	assert.Equal(t, "gpt-4o", decision.Model)
	assert.Equal(t, "0", decision.MatchedRuleID)
}

// TestEvaluateRoutingRules_DisabledRulesIgnored tests that disabled rules are ignored
func TestEvaluateRoutingRules_DisabledRulesIgnored(t *testing.T) {
	store, err := newTestRuleStore(t)
	require.NoError(t, err)
	bgCtx := schemas.NewBifrostContext(context.Background(), time.Now())

	engine, err := NewEngine(store.Store, NewMockGovernanceStore(), NewMockLogger())
	require.NoError(t, err)

	// Create disabled rule
	disabledRule := &configstoreTables.TableRoutingRule{
		ID:            "1",
		Name:          "Disabled Rule",
		CelExpression: "model == 'gpt-4o'",
		Targets: []configstoreTables.TableRoutingTarget{
			{Provider: bifrost.Ptr("azure"), Model: bifrost.Ptr("gpt-4-turbo"), Weight: 1.0},
		},
		Enabled:  bifrost.Ptr(false),
		Scope:    "global",
		Priority: 10,
	}
	require.NoError(t, store.Put(context.Background(), disabledRule))

	// Create enabled rule
	enabledRule := &configstoreTables.TableRoutingRule{
		ID:            "2",
		Name:          "Enabled Rule",
		CelExpression: "model == 'gpt-4o'",
		Targets: []configstoreTables.TableRoutingTarget{
			{Provider: bifrost.Ptr("openai"), Model: bifrost.Ptr("gpt-4o"), Weight: 1.0},
		},
		Enabled:  bifrost.Ptr(true),
		Scope:    "global",
		Priority: 0,
	}
	require.NoError(t, store.Put(context.Background(), enabledRule))

	ctx := &EvaluationContext{
		Provider:    schemas.OpenAI,
		Model:       "gpt-4o",
		Headers:     map[string]string{},
		QueryParams: map[string]string{},
	}

	decision, err := engine.EvaluateRoutingRules(bgCtx, ctx)
	require.NoError(t, err)
	require.NotNil(t, decision)

	// Should match enabled rule, not disabled
	assert.Equal(t, "2", decision.MatchedRuleID)
}

// TestEvaluateRoutingRules_ComplexExpression tests evaluation with complex CEL expression
func TestEvaluateRoutingRules_ComplexExpression(t *testing.T) {
	store, err := newTestRuleStore(t)
	require.NoError(t, err)
	bgCtx := schemas.NewBifrostContext(context.Background(), time.Now())

	engine, err := NewEngine(store.Store, NewMockGovernanceStore(), NewMockLogger())
	require.NoError(t, err)

	rule := &configstoreTables.TableRoutingRule{
		ID:            "1",
		Name:          "Complex Rule",
		CelExpression: "model == 'gpt-4o' && headers['x-tier'] == 'premium'",
		Targets: []configstoreTables.TableRoutingTarget{
			{Provider: bifrost.Ptr("azure"), Model: bifrost.Ptr("gpt-4-turbo"), Weight: 1.0},
		},
		Enabled:  bifrost.Ptr(true),
		Scope:    "global",
		Priority: 0,
	}
	require.NoError(t, store.Put(context.Background(), rule))

	// Test with matching headers
	ctx := &EvaluationContext{
		Provider: schemas.OpenAI,
		Model:    "gpt-4o",
		Headers: map[string]string{
			"x-tier": "premium",
		},
		QueryParams: map[string]string{},
	}

	decision, err := engine.EvaluateRoutingRules(bgCtx, ctx)
	require.NoError(t, err)
	require.NotNil(t, decision)
	assert.Equal(t, "azure", decision.Provider)

	// Test with non-matching headers
	ctx.Headers["x-tier"] = "free"
	decision, err = engine.EvaluateRoutingRules(bgCtx, ctx)
	require.NoError(t, err)
	assert.Nil(t, decision)
}

// TestEvaluateRoutingRules_NilVirtualKey tests evaluation without VirtualKey
func TestEvaluateRoutingRules_NilVirtualKey(t *testing.T) {
	store, err := newTestRuleStore(t)
	require.NoError(t, err)
	bgCtx := schemas.NewBifrostContext(context.Background(), time.Now())

	engine, err := NewEngine(store.Store, NewMockGovernanceStore(), NewMockLogger())
	require.NoError(t, err)

	rule := &configstoreTables.TableRoutingRule{
		ID:            "1",
		Name:          "Global Rule",
		CelExpression: "true",
		Targets: []configstoreTables.TableRoutingTarget{
			{Provider: bifrost.Ptr("azure"), Model: bifrost.Ptr("gpt-4-turbo"), Weight: 1.0},
		},
		Enabled:  bifrost.Ptr(true),
		Scope:    "global",
		Priority: 0,
	}
	require.NoError(t, store.Put(context.Background(), rule))

	ctx := &EvaluationContext{
		Provider:    schemas.OpenAI,
		Model:       "gpt-4o",
		Headers:     map[string]string{},
		QueryParams: map[string]string{},
	}

	decision, err := engine.EvaluateRoutingRules(bgCtx, ctx)
	require.NoError(t, err)
	require.NotNil(t, decision)

	assert.Equal(t, "azure", decision.Provider)
}

// TestEvaluateRoutingRules_MissingHeaderGracefully tests that missing headers don't cause evaluation errors
func TestEvaluateRoutingRules_MissingHeaderGracefully(t *testing.T) {
	store, err := newTestRuleStore(t)
	require.NoError(t, err)
	bgCtx := schemas.NewBifrostContext(context.Background(), time.Now())

	engine, err := NewEngine(store.Store, NewMockGovernanceStore(), NewMockLogger())
	require.NoError(t, err)

	// Create a rule that checks for a header that may not be present
	rule := &configstoreTables.TableRoutingRule{
		ID:            "1",
		Name:          "Header Check Rule",
		CelExpression: "headers[\"x-custom-header\"] == \"premium\"",
		Targets: []configstoreTables.TableRoutingTarget{
			{Provider: bifrost.Ptr("azure"), Model: bifrost.Ptr("gpt-4-turbo"), Weight: 1.0},
		},
		Enabled:  bifrost.Ptr(true),
		Scope:    "global",
		Priority: 0,
	}
	require.NoError(t, store.Put(context.Background(), rule))

	// Create context WITHOUT the header
	ctx := &EvaluationContext{
		Provider:    schemas.OpenAI,
		Model:       "gpt-4o",
		Headers:     map[string]string{}, // No x-custom-header
		QueryParams: map[string]string{},
	}

	// Should not error, should just not match
	decision, err := engine.EvaluateRoutingRules(bgCtx, ctx)
	require.NoError(t, err)
	assert.Nil(t, decision) // Rule didn't match because header was missing

	// Now provide the header with correct value
	ctx.Headers = map[string]string{"x-custom-header": "premium"}
	decision, err = engine.EvaluateRoutingRules(bgCtx, ctx)
	require.NoError(t, err)
	assert.NotNil(t, decision) // Rule matches now
	assert.Equal(t, "azure", decision.Provider)
}

// TestEvaluateRoutingRules_TeamBeatsCustomerBeatsGlobal pins the scope order below the virtual key:
// a team's rule wins over its customer's, and a customer's over the global one, whatever their
// priorities, since priority only orders rules within one scope.
func TestEvaluateRoutingRules_TeamBeatsCustomerBeatsGlobal(t *testing.T) {
	store, err := newTestRuleStore(t)
	require.NoError(t, err)
	bgCtx := schemas.NewBifrostContext(context.Background(), time.Now())
	engine, err := NewEngine(store.Store, NewMockGovernanceStore(), NewMockLogger())
	require.NoError(t, err)

	for _, r := range []struct {
		id, scope, provider string
		scopeID             *string
		priority            int
	}{
		{"global", "global", "openai", nil, 0},
		{"customer", "customer", "anthropic", bifrost.Ptr("cust-1"), 50},
		{"team", "team", "azure", bifrost.Ptr("team-1"), 99},
	} {
		require.NoError(t, store.Put(context.Background(), &configstoreTables.TableRoutingRule{
			ID: r.id, Name: r.id, Scope: r.scope, ScopeID: r.scopeID, Priority: r.priority, Enabled: bifrost.Ptr(true),
			CelExpression: "model == 'gpt-4o'",
			Targets:       []configstoreTables.TableRoutingTarget{{Provider: bifrost.Ptr(r.provider), Model: bifrost.Ptr("gpt-4o"), Weight: 1.0}},
		}))
	}

	for _, tc := range []struct {
		name  string
		scope GovernanceScope
		want  string
	}{
		{"a request in a team under a customer", GovernanceScope{TeamID: "team-1", CustomerID: "cust-1"}, "azure"},
		{"a request under the customer alone", GovernanceScope{CustomerID: "cust-1"}, "anthropic"},
		{"a request with no team or customer", GovernanceScope{}, "openai"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			decision, err := engine.EvaluateRoutingRules(bgCtx, &EvaluationContext{
				Scope:       tc.scope,
				Provider:    schemas.OpenAI,
				Model:       "gpt-4o",
				Headers:     map[string]string{},
				QueryParams: map[string]string{},
			})
			require.NoError(t, err)
			require.NotNil(t, decision)
			assert.Equal(t, tc.want, decision.Provider)
		})
	}
}

// TestEvaluateRoutingRules_RuntimeErrorSkipsTheRule pins that a rule whose condition compiles but
// fails while it is evaluated, here converting a header that holds no number, is skipped with a
// trail entry that says so, and the next rule in line still matches. A bad header must not take
// routing down with it.
func TestEvaluateRoutingRules_RuntimeErrorSkipsTheRule(t *testing.T) {
	store, err := newTestRuleStore(t)
	require.NoError(t, err)
	bgCtx := schemas.NewBifrostContext(context.Background(), time.Now())
	engine, err := NewEngine(store.Store, NewMockGovernanceStore(), NewMockLogger())
	require.NoError(t, err)

	require.NoError(t, store.Put(context.Background(), &configstoreTables.TableRoutingRule{
		ID: "erroring", Name: "Erroring", Scope: "global", Priority: 0, Enabled: bifrost.Ptr(true),
		CelExpression: "int(headers['x-count']) > 5",
		Targets:       []configstoreTables.TableRoutingTarget{{Provider: bifrost.Ptr("azure"), Model: bifrost.Ptr("gpt-4o"), Weight: 1.0}},
	}))
	require.NoError(t, store.Put(context.Background(), &configstoreTables.TableRoutingRule{
		ID: "next", Name: "Next", Scope: "global", Priority: 1, Enabled: bifrost.Ptr(true),
		CelExpression: "model == 'gpt-4o'",
		Targets:       []configstoreTables.TableRoutingTarget{{Provider: bifrost.Ptr("anthropic"), Model: bifrost.Ptr("gpt-4o"), Weight: 1.0}},
	}))

	decision, err := engine.EvaluateRoutingRules(bgCtx, &EvaluationContext{
		Provider:    schemas.OpenAI,
		Model:       "gpt-4o",
		Headers:     map[string]string{"x-count": "many"},
		QueryParams: map[string]string{},
	})
	require.NoError(t, err)
	require.NotNil(t, decision)
	assert.Equal(t, "next", decision.MatchedRuleID, "the rule after the one that failed to evaluate must still match")
	skipped := false
	for _, entry := range bgCtx.GetRoutingEngineLogs() {
		if strings.Contains(entry.Message, "Rule 'Erroring' skipped: eval error") {
			skipped = true
		}
	}
	assert.True(t, skipped, "the trail must say the failing rule was skipped: %v", bgCtx.GetRoutingEngineLogs())
}

// TestEvaluateRoutingRules_ChainRuleReEvaluation tests that chain_rule=true causes re-evaluation
// with the resolved provider/model fed back into the engine.
func TestEvaluateRoutingRules_ChainRuleReEvaluation(t *testing.T) {
	store, err := newTestRuleStore(t)
	require.NoError(t, err)
	bgCtx := schemas.NewBifrostContext(context.Background(), time.Now())

	engine, err := NewEngine(store.Store, NewMockGovernanceStore(), NewMockLogger())
	require.NoError(t, err)

	// Rule A: matches gpt-4o → routes to gpt-4-turbo, chain_rule=true so re-evaluation continues.
	ruleA := &configstoreTables.TableRoutingRule{
		ID:            "chain-a",
		Name:          "Chain Rule A",
		CelExpression: "model == 'gpt-4o'",
		Targets: []configstoreTables.TableRoutingTarget{
			{Provider: bifrost.Ptr("openai"), Model: bifrost.Ptr("gpt-4-turbo"), Weight: 1.0},
		},
		Enabled:   bifrost.Ptr(true),
		Scope:     "global",
		Priority:  0,
		ChainRule: true,
	}
	require.NoError(t, store.Put(context.Background(), ruleA))

	// Rule B: matches gpt-4-turbo → routes to azure/gpt-4, terminal (chain_rule=false).
	ruleB := &configstoreTables.TableRoutingRule{
		ID:            "chain-b",
		Name:          "Chain Rule B",
		CelExpression: "model == 'gpt-4-turbo'",
		Targets: []configstoreTables.TableRoutingTarget{
			{Provider: bifrost.Ptr("azure"), Model: bifrost.Ptr("gpt-4"), Weight: 1.0},
		},
		Enabled:   bifrost.Ptr(true),
		Scope:     "global",
		Priority:  1,
		ChainRule: false,
	}
	require.NoError(t, store.Put(context.Background(), ruleB))

	ctx := &EvaluationContext{
		Provider:    schemas.OpenAI,
		Model:       "gpt-4o",
		Headers:     map[string]string{},
		QueryParams: map[string]string{},
	}

	decision, err := engine.EvaluateRoutingRules(bgCtx, ctx)
	require.NoError(t, err)
	require.NotNil(t, decision)

	// Rule A matched first, but chain_rule=true caused re-evaluation.
	// Rule B then matched the updated model (gpt-4-turbo) and produced the final result.
	assert.Equal(t, "azure", decision.Provider)
	assert.Equal(t, "gpt-4", decision.Model)
	assert.Equal(t, "chain-b", decision.MatchedRuleID)
}

// TestEvaluateRoutingRules_TTFTTimeoutFollowsSelectedTarget: the decision
// carries the selected target's ttft_timeout_ms, and in a chain it comes from
// the last matched rule's selected target.
func TestEvaluateRoutingRules_TTFTTimeoutFollowsSelectedTarget(t *testing.T) {
	newRule := func(id, expr, model string, priority int, chain bool, ttftMs *int) *configstoreTables.TableRoutingRule {
		return &configstoreTables.TableRoutingRule{
			ID:            id,
			Name:          id,
			CelExpression: expr,
			Targets: []configstoreTables.TableRoutingTarget{
				{Provider: bifrost.Ptr("openai"), Model: bifrost.Ptr(model), Weight: 1.0, TTFTTimeoutMs: ttftMs},
			},
			ParsedFallbacks: []configstoreTables.RoutingFallback{{Fallback: schemas.Fallback{Provider: "anthropic"}}},
			Enabled:         bifrost.Ptr(true),
			Scope:           "global",
			Priority:        priority,
			ChainRule:       chain,
		}
	}
	evaluate := func(t *testing.T, rules ...*configstoreTables.TableRoutingRule) *Decision {
		t.Helper()
		store, err := newTestRuleStore(t)
		require.NoError(t, err)
		for _, rule := range rules {
			require.NoError(t, store.Put(context.Background(), rule))
		}
		engine, err := NewEngine(store.Store, NewMockGovernanceStore(), NewMockLogger())
		require.NoError(t, err)
		decision, err := engine.EvaluateRoutingRules(schemas.NewBifrostContext(context.Background(), time.Now()), &EvaluationContext{
			Provider: schemas.OpenAI, Model: "gpt-4o", Headers: map[string]string{}, QueryParams: map[string]string{},
		})
		require.NoError(t, err)
		require.NotNil(t, decision)
		return decision
	}

	t.Run("single rule", func(t *testing.T) {
		decision := evaluate(t, newRule("ttft", "model == 'gpt-4o'", "gpt-4o", 0, false, new(1500)))
		assert.Equal(t, 1500*time.Millisecond, decision.TTFTTimeout)
	})
	t.Run("only the selected target's deadline applies", func(t *testing.T) {
		rule := newRule("two-targets", "model == 'gpt-4o'", "gpt-4o", 0, false, new(1500))
		rule.Targets = append(rule.Targets, configstoreTables.TableRoutingTarget{
			Provider: bifrost.Ptr("openai"), Model: bifrost.Ptr("gpt-4o-mini"), Weight: 0, TTFTTimeoutMs: new(9000),
		})
		decision := evaluate(t, rule)
		assert.Equal(t, "gpt-4o", decision.Model)
		assert.Equal(t, 1500*time.Millisecond, decision.TTFTTimeout)
	})
	t.Run("unset", func(t *testing.T) {
		decision := evaluate(t, newRule("no-ttft", "model == 'gpt-4o'", "gpt-4o", 0, false, nil))
		assert.Zero(t, decision.TTFTTimeout)
	})
	t.Run("chain takes the last matched rule", func(t *testing.T) {
		decision := evaluate(t,
			newRule("chain-a", "model == 'gpt-4o'", "gpt-4-turbo", 0, true, new(1500)),
			newRule("chain-b", "model == 'gpt-4-turbo'", "gpt-4", 1, false, new(700)),
		)
		assert.Equal(t, "chain-b", decision.MatchedRuleID)
		assert.Equal(t, 700*time.Millisecond, decision.TTFTTimeout)
	})
	t.Run("chain end without a deadline clears it", func(t *testing.T) {
		decision := evaluate(t,
			newRule("chain-a", "model == 'gpt-4o'", "gpt-4-turbo", 0, true, new(1500)),
			newRule("chain-b", "model == 'gpt-4-turbo'", "gpt-4", 1, false, nil),
		)
		assert.Equal(t, "chain-b", decision.MatchedRuleID)
		assert.Zero(t, decision.TTFTTimeout)
	})
}

// TestEvaluateRoutingRules_TerminalRuleStopsChain tests that a terminal rule (chain_rule=false)
// halts the chaining loop immediately without re-evaluation.
func TestEvaluateRoutingRules_TerminalRuleStopsChain(t *testing.T) {
	store, err := newTestRuleStore(t)
	require.NoError(t, err)
	bgCtx := schemas.NewBifrostContext(context.Background(), time.Now())

	engine, err := NewEngine(store.Store, NewMockGovernanceStore(), NewMockLogger())
	require.NoError(t, err)

	// Rule A: matches gpt-4o → routes to gpt-4-turbo, terminal (chain_rule=false).
	ruleA := &configstoreTables.TableRoutingRule{
		ID:            "terminal-a",
		Name:          "Terminal Rule A",
		CelExpression: "model == 'gpt-4o'",
		Targets: []configstoreTables.TableRoutingTarget{
			{Provider: bifrost.Ptr("openai"), Model: bifrost.Ptr("gpt-4-turbo"), Weight: 1.0},
		},
		Enabled:   bifrost.Ptr(true),
		Scope:     "global",
		Priority:  0,
		ChainRule: false,
	}
	require.NoError(t, store.Put(context.Background(), ruleA))

	// Rule B: would match gpt-4-turbo, but should never be reached because Rule A is terminal.
	ruleB := &configstoreTables.TableRoutingRule{
		ID:            "terminal-b",
		Name:          "Terminal Rule B",
		CelExpression: "model == 'gpt-4-turbo'",
		Targets: []configstoreTables.TableRoutingTarget{
			{Provider: bifrost.Ptr("azure"), Model: bifrost.Ptr("gpt-4"), Weight: 1.0},
		},
		Enabled:   bifrost.Ptr(true),
		Scope:     "global",
		Priority:  1,
		ChainRule: false,
	}
	require.NoError(t, store.Put(context.Background(), ruleB))

	ctx := &EvaluationContext{
		Provider:    schemas.OpenAI,
		Model:       "gpt-4o",
		Headers:     map[string]string{},
		QueryParams: map[string]string{},
	}

	decision, err := engine.EvaluateRoutingRules(bgCtx, ctx)
	require.NoError(t, err)
	require.NotNil(t, decision)

	// Only Rule A should have matched; chain stopped immediately at terminal rule.
	assert.Equal(t, "openai", decision.Provider)
	assert.Equal(t, "gpt-4-turbo", decision.Model)
	assert.Equal(t, "terminal-a", decision.MatchedRuleID)
}

// TestEvaluateRoutingRules_SelfLoopContinuesToNextRule tests that a chain_rule=true rule which
// resolves to the same provider/model (self-loop) fires once and then allows the next rule to run.
func TestEvaluateRoutingRules_SelfLoopContinuesToNextRule(t *testing.T) {
	store, err := newTestRuleStore(t)
	require.NoError(t, err)
	bgCtx := schemas.NewBifrostContext(context.Background(), time.Now())

	engine, err := NewEngine(store.Store, NewMockGovernanceStore(), NewMockLogger())
	require.NoError(t, err)

	// Rule A: matches gpt-4o, chain_rule=true but resolves back to openai/gpt-4o (self-loop).
	// Should fire once and then be skipped so Rule B can run.
	ruleA := &configstoreTables.TableRoutingRule{
		ID:            "self-loop-a",
		Name:          "Self-Loop Rule A",
		CelExpression: "model == 'gpt-4o'",
		Targets: []configstoreTables.TableRoutingTarget{
			{Provider: bifrost.Ptr("openai"), Model: bifrost.Ptr("gpt-4o"), Weight: 1.0},
		},
		Enabled:   bifrost.Ptr(true),
		Scope:     "global",
		Priority:  0,
		ChainRule: true,
	}
	require.NoError(t, store.Put(context.Background(), ruleA))

	// Rule B: also matches gpt-4o, terminal — should be reached after Rule A fires once.
	ruleB := &configstoreTables.TableRoutingRule{
		ID:            "self-loop-b",
		Name:          "Self-Loop Rule B",
		CelExpression: "model == 'gpt-4o'",
		Targets: []configstoreTables.TableRoutingTarget{
			{Provider: bifrost.Ptr("anthropic"), Model: bifrost.Ptr("claude-3"), Weight: 1.0},
		},
		Enabled:   bifrost.Ptr(true),
		Scope:     "global",
		Priority:  1,
		ChainRule: false,
	}
	require.NoError(t, store.Put(context.Background(), ruleB))

	ctx := &EvaluationContext{
		Provider:    schemas.OpenAI,
		Model:       "gpt-4o",
		Headers:     map[string]string{},
		QueryParams: map[string]string{},
	}

	decision, err := engine.EvaluateRoutingRules(bgCtx, ctx)
	require.NoError(t, err)
	require.NotNil(t, decision)

	// Rule A fired once (self-loop), then was skipped. Rule B matched on the second step.
	assert.Equal(t, "anthropic", decision.Provider)
	assert.Equal(t, "claude-3", decision.Model)
	assert.Equal(t, "self-loop-b", decision.MatchedRuleID)
}

// TestEvaluateRoutingRules_SelfLoopAloneTerminates tests that a self-looping chain rule with no
// other rules terminates cleanly after firing once (TERMINATION 1: no remaining rule matches).
func TestEvaluateRoutingRules_SelfLoopAloneTerminates(t *testing.T) {
	store, err := newTestRuleStore(t)
	require.NoError(t, err)
	bgCtx := schemas.NewBifrostContext(context.Background(), time.Now())

	engine, err := NewEngine(store.Store, NewMockGovernanceStore(), NewMockLogger())
	require.NoError(t, err)

	ruleA := &configstoreTables.TableRoutingRule{
		ID:            "solo-self-loop",
		Name:          "Solo Self-Loop",
		CelExpression: "model == 'gpt-4o'",
		Targets: []configstoreTables.TableRoutingTarget{
			{Provider: bifrost.Ptr("openai"), Model: bifrost.Ptr("gpt-4o"), Weight: 1.0},
		},
		Enabled:   bifrost.Ptr(true),
		Scope:     "global",
		Priority:  0,
		ChainRule: true,
	}
	require.NoError(t, store.Put(context.Background(), ruleA))

	ctx := &EvaluationContext{
		Provider:    schemas.OpenAI,
		Model:       "gpt-4o",
		Headers:     map[string]string{},
		QueryParams: map[string]string{},
	}

	decision, err := engine.EvaluateRoutingRules(bgCtx, ctx)
	require.NoError(t, err)
	require.NotNil(t, decision)

	// Rule A fired once, then was skipped. No other rules → terminates with Rule A's decision.
	assert.Equal(t, "openai", decision.Provider)
	assert.Equal(t, "gpt-4o", decision.Model)
	assert.Equal(t, "solo-self-loop", decision.MatchedRuleID)
}

// TestEvaluateRoutingRules_MaxDepthCutoff tests that the chain stops once the configured max depth is reached,
// returning the last successfully resolved decision rather than continuing further.
func TestEvaluateRoutingRules_MaxDepthCutoff(t *testing.T) {
	store, err := newTestRuleStore(t)
	require.NoError(t, err)
	bgCtx := schemas.NewBifrostContext(context.Background(), time.Now())

	// Use maxDepth=2: steps 0 and 1 are allowed; step 2 is cut off before any rule is evaluated.
	require.NoError(t, store.configStore.UpdateClientConfig(t.Context(), &configstore.ClientConfig{RoutingChainMaxDepth: 2}))
	require.NoError(t, store.live.Refresh(t.Context(), []livestore.Ref{{Kind: livestore.KindClientSettings, ID: livestore.SettingsID}}))
	engine, err := NewEngine(store.Store, NewMockGovernanceStore(), NewMockLogger())
	require.NoError(t, err)

	// Rule A: gpt-4o → gpt-4-turbo, chain continues.
	ruleA := &configstoreTables.TableRoutingRule{
		ID:            "depth-a",
		Name:          "Depth Rule A",
		CelExpression: "model == 'gpt-4o'",
		Targets: []configstoreTables.TableRoutingTarget{
			{Provider: bifrost.Ptr("openai"), Model: bifrost.Ptr("gpt-4-turbo"), Weight: 1.0},
		},
		Enabled:   bifrost.Ptr(true),
		Scope:     "global",
		Priority:  0,
		ChainRule: true,
	}
	require.NoError(t, store.Put(context.Background(), ruleA))

	// Rule B: gpt-4-turbo → azure/gpt-4, chain continues (would proceed to step 2 if depth allowed).
	ruleB := &configstoreTables.TableRoutingRule{
		ID:            "depth-b",
		Name:          "Depth Rule B",
		CelExpression: "model == 'gpt-4-turbo'",
		Targets: []configstoreTables.TableRoutingTarget{
			{Provider: bifrost.Ptr("azure"), Model: bifrost.Ptr("gpt-4"), Weight: 1.0},
		},
		Enabled:   bifrost.Ptr(true),
		Scope:     "global",
		Priority:  1,
		ChainRule: true,
	}
	require.NoError(t, store.Put(context.Background(), ruleB))

	// Rule C: gpt-4 → anthropic/claude-3, would match at step 2 but max depth is 2.
	ruleC := &configstoreTables.TableRoutingRule{
		ID:            "depth-c",
		Name:          "Depth Rule C",
		CelExpression: "model == 'gpt-4'",
		Targets: []configstoreTables.TableRoutingTarget{
			{Provider: bifrost.Ptr("anthropic"), Model: bifrost.Ptr("claude-3"), Weight: 1.0},
		},
		Enabled:   bifrost.Ptr(true),
		Scope:     "global",
		Priority:  2,
		ChainRule: false,
	}
	require.NoError(t, store.Put(context.Background(), ruleC))

	ctx := &EvaluationContext{
		Provider:    schemas.OpenAI,
		Model:       "gpt-4o",
		Headers:     map[string]string{},
		QueryParams: map[string]string{},
	}

	decision, err := engine.EvaluateRoutingRules(bgCtx, ctx)
	require.NoError(t, err)
	require.NotNil(t, decision)

	// Step 0: Rule A matched → openai/gpt-4-turbo (finalDecision updated)
	// Step 1: Rule B matched → azure/gpt-4 (finalDecision updated)
	// Step 2: chainStep (2) >= maxDepth (2) → cut off before Rule C can match
	// Final result is the last successful decision: azure/gpt-4
	assert.Equal(t, "azure", decision.Provider)
	assert.Equal(t, "gpt-4", decision.Model)
	assert.Equal(t, "depth-b", decision.MatchedRuleID)
}

// TestCompileAndCacheProgram_ValidExpression_Routing tests compiling and caching a valid CEL expression
func TestCompileAndCacheProgram_ValidExpression_Routing(t *testing.T) {
	ctx := context.Background()
	logger := NewMockLogger()
	store, err := NewTestRules(ctx, t.TempDir(), logger)
	require.NoError(t, err)
	t.Cleanup(store.Close)

	rule := &configstoreTables.TableRoutingRule{
		ID:            "1",
		Name:          "Test Rule",
		CelExpression: "model == 'gpt-4o'",
		Targets: []configstoreTables.TableRoutingTarget{
			{Provider: bifrost.Ptr("openai"), Weight: 1.0},
		},
		Enabled: bifrost.Ptr(true),
	}

	program, err := store.GetProgram(context.Background(), rule)
	require.NoError(t, err)
	assert.NotNil(t, program)

	// Verify caching works - second call should return cached program
	cached, err := store.GetProgram(context.Background(), rule)
	require.NoError(t, err)
	assert.NotNil(t, cached)
}

// TestCompileAndCacheProgram_EmptyExpression_Routing tests compiling with empty expression (defaults to "true")
func TestCompileAndCacheProgram_EmptyExpression_Routing(t *testing.T) {
	ctx := context.Background()
	logger := NewMockLogger()
	store, err := NewTestRules(ctx, t.TempDir(), logger)
	require.NoError(t, err)
	t.Cleanup(store.Close)

	rule := &configstoreTables.TableRoutingRule{
		ID:            "1",
		Name:          "Default Rule",
		CelExpression: "",
		Targets: []configstoreTables.TableRoutingTarget{
			{Provider: bifrost.Ptr("openai"), Weight: 1.0},
		},
		Enabled: bifrost.Ptr(true),
	}

	program, err := store.GetProgram(context.Background(), rule)
	require.NoError(t, err)
	assert.NotNil(t, program)
}

// TestCompileAndCacheProgram_InvalidExpression_Routing tests compiling an invalid expression
func TestCompileAndCacheProgram_InvalidExpression_Routing(t *testing.T) {
	ctx := context.Background()
	logger := NewMockLogger()
	store, err := NewTestRules(ctx, t.TempDir(), logger)
	require.NoError(t, err)
	t.Cleanup(store.Close)

	rule := &configstoreTables.TableRoutingRule{
		ID:            "1",
		Name:          "Invalid Rule",
		CelExpression: "model == gpt-4o'", // Missing opening quote
		Targets: []configstoreTables.TableRoutingTarget{
			{Provider: bifrost.Ptr("openai"), Weight: 1.0},
		},
		Enabled: bifrost.Ptr(true),
	}

	_, err = store.GetProgram(context.Background(), rule)
	assert.Error(t, err)
}

// TestCompileAndCacheProgram_NilRule tests compiling nil rule
func TestCompileAndCacheProgram_NilRule(t *testing.T) {
	ctx := context.Background()
	logger := NewMockLogger()
	store, err := NewTestRules(ctx, t.TempDir(), logger)
	require.NoError(t, err)
	t.Cleanup(store.Close)

	_, err = store.GetProgram(context.Background(), nil)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "cannot be nil")
}

// TestCompileAndCacheProgram_ListExpression tests compiling list membership expression
func TestCompileAndCacheProgram_ListExpression(t *testing.T) {
	ctx := context.Background()
	logger := NewMockLogger()
	store, err := NewTestRules(ctx, t.TempDir(), logger)
	require.NoError(t, err)
	t.Cleanup(store.Close)

	rule := &configstoreTables.TableRoutingRule{
		ID:            "1",
		Name:          "List Rule",
		CelExpression: "model in ['gpt-4o', 'gpt-4-turbo']",
		Targets: []configstoreTables.TableRoutingTarget{
			{Provider: bifrost.Ptr("openai"), Weight: 1.0},
		},
		Enabled: bifrost.Ptr(true),
	}

	program, err := store.GetProgram(context.Background(), rule)
	require.NoError(t, err)
	assert.NotNil(t, program)
}

// TestCompileAndCacheProgram_RegexExpression tests compiling regex expression
func TestCompileAndCacheProgram_RegexExpression(t *testing.T) {
	ctx := context.Background()
	logger := NewMockLogger()
	store, err := NewTestRules(ctx, t.TempDir(), logger)
	require.NoError(t, err)
	t.Cleanup(store.Close)

	rule := &configstoreTables.TableRoutingRule{
		ID:            "1",
		Name:          "Regex Rule",
		CelExpression: "model.matches('^gpt-4.*')",
		Targets: []configstoreTables.TableRoutingTarget{
			{Provider: bifrost.Ptr("openai"), Weight: 1.0},
		},
		Enabled: bifrost.Ptr(true),
	}

	program, err := store.GetProgram(context.Background(), rule)
	require.NoError(t, err)
	assert.NotNil(t, program)
}

// TestCompileAndCacheProgram_HeaderExpression tests compiling header-based expression
func TestCompileAndCacheProgram_HeaderExpression(t *testing.T) {
	ctx := context.Background()
	logger := NewMockLogger()
	store, err := NewTestRules(ctx, t.TempDir(), logger)
	require.NoError(t, err)
	t.Cleanup(store.Close)

	rule := &configstoreTables.TableRoutingRule{
		ID:            "1",
		Name:          "Header Rule",
		CelExpression: "headers['x-tier'] == 'premium'",
		Targets: []configstoreTables.TableRoutingTarget{
			{Provider: bifrost.Ptr("openai"), Weight: 1.0},
		},
		Enabled: bifrost.Ptr(true),
	}

	program, err := store.GetProgram(context.Background(), rule)
	require.NoError(t, err)
	assert.NotNil(t, program)
}

// TestCompileAndCacheProgram_RateLimitExpression tests compiling rate limit expression
func TestCompileAndCacheProgram_RateLimitExpression(t *testing.T) {
	ctx := context.Background()
	logger := NewMockLogger()
	store, err := NewTestRules(ctx, t.TempDir(), logger)
	require.NoError(t, err)
	t.Cleanup(store.Close)

	rule := &configstoreTables.TableRoutingRule{
		ID:            "1",
		Name:          "Rate Limit Rule",
		CelExpression: "tokens_used >= 80.0",
		Targets: []configstoreTables.TableRoutingTarget{
			{Provider: bifrost.Ptr("openai"), Weight: 1.0},
		},
		Enabled: bifrost.Ptr(true),
	}

	program, err := store.GetProgram(context.Background(), rule)
	require.NoError(t, err)
	assert.NotNil(t, program)
}

// TestCompileAndCacheProgram_BudgetExpression tests compiling budget expression
func TestCompileAndCacheProgram_BudgetExpression(t *testing.T) {
	ctx := context.Background()
	logger := NewMockLogger()
	store, err := NewTestRules(ctx, t.TempDir(), logger)
	require.NoError(t, err)
	t.Cleanup(store.Close)

	rule := &configstoreTables.TableRoutingRule{
		ID:            "1",
		Name:          "Budget Rule",
		CelExpression: "budget_used < 100.0",
		Targets: []configstoreTables.TableRoutingTarget{
			{Provider: bifrost.Ptr("openai"), Weight: 1.0},
		},
		Enabled: bifrost.Ptr(true),
	}

	program, err := store.GetProgram(context.Background(), rule)
	require.NoError(t, err)
	assert.NotNil(t, program)
}

// TestCompileAndCacheProgram_ComplexExpression tests compiling complex expression
func TestCompileAndCacheProgram_ComplexExpression(t *testing.T) {
	ctx := context.Background()
	logger := NewMockLogger()
	store, err := NewTestRules(ctx, t.TempDir(), logger)
	require.NoError(t, err)
	t.Cleanup(store.Close)

	rule := &configstoreTables.TableRoutingRule{
		ID:            "1",
		Name:          "Complex Rule",
		CelExpression: "model == 'gpt-4o' && team_name == 'premium' && tokens_used >= 80.0",
		Targets: []configstoreTables.TableRoutingTarget{
			{Provider: bifrost.Ptr("openai"), Weight: 1.0},
		},
		Enabled: bifrost.Ptr(true),
	}

	program, err := store.GetProgram(context.Background(), rule)
	require.NoError(t, err)
	assert.NotNil(t, program)
}

// TestValidateCELExpression_Valid tests validating valid expressions
func TestValidateCELExpression_Valid(t *testing.T) {
	tests := []string{
		"model == 'gpt-4o'",
		"model in ['gpt-4o', 'gpt-4-turbo']",
		"model.matches('^gpt.*')",
		"headers['x-tier'] == 'premium'",
		"rate_limit['openai'].percent_used >= 80",
		"!budget['openai'].is_exhausted",
		"true",
		"false",
		"",
	}

	for _, expr := range tests {
		err := routing.ValidateCELExpression(expr)
		assert.NoError(t, err, "expression should be valid: %s", expr)
	}
}

// TestValidateCELExpression_Invalid tests validating invalid expressions
func TestValidateCELExpression_Invalid(t *testing.T) {
	tests := []string{
		"somevariable", // No operator
		"model",        // No operator
		"gpt-4o",       // No operator
	}

	for _, expr := range tests {
		err := routing.ValidateCELExpression(expr)
		assert.Error(t, err, "expression should be invalid: %s", expr)
	}
}

// TestEvaluateCELExpression_TrueResult tests evaluating expression that returns true
func TestEvaluateCELExpression_TrueResult(t *testing.T) {
	ctx := context.Background()
	logger := NewMockLogger()
	store, err := NewTestRules(ctx, t.TempDir(), logger)
	require.NoError(t, err)
	t.Cleanup(store.Close)

	rule := &configstoreTables.TableRoutingRule{
		ID:            "1",
		CelExpression: "model == 'gpt-4o'",
		Targets: []configstoreTables.TableRoutingTarget{
			{Provider: bifrost.Ptr("openai"), Weight: 1.0},
		},
		Enabled: bifrost.Ptr(true),
	}

	program, err := store.GetProgram(context.Background(), rule)
	require.NoError(t, err)

	variables := map[string]interface{}{
		"model":    "gpt-4o",
		"provider": "openai",
		"headers":  map[string]string{},
		"params":   map[string]string{},
	}

	result, err := evaluateCELExpression(program, variables)
	require.NoError(t, err)
	assert.True(t, result)
}

// TestEvaluateCELExpression_FalseResult tests evaluating expression that returns false
func TestEvaluateCELExpression_FalseResult(t *testing.T) {
	ctx := context.Background()
	logger := NewMockLogger()
	store, err := NewTestRules(ctx, t.TempDir(), logger)
	require.NoError(t, err)
	t.Cleanup(store.Close)

	rule := &configstoreTables.TableRoutingRule{
		ID:            "1",
		CelExpression: "model == 'gpt-4o'",
		Targets: []configstoreTables.TableRoutingTarget{
			{Provider: bifrost.Ptr("openai"), Weight: 1.0},
		},
		Enabled: bifrost.Ptr(true),
	}

	program, err := store.GetProgram(context.Background(), rule)
	require.NoError(t, err)

	variables := map[string]interface{}{
		"model":    "gpt-4-turbo",
		"provider": "openai",
		"headers":  map[string]string{},
		"params":   map[string]string{},
	}

	result, err := evaluateCELExpression(program, variables)
	require.NoError(t, err)
	assert.False(t, result)
}

// TestEvaluateCELExpression_ListMembership tests list membership evaluation
func TestEvaluateCELExpression_ListMembership(t *testing.T) {
	ctx := context.Background()
	logger := NewMockLogger()
	store, err := NewTestRules(ctx, t.TempDir(), logger)
	require.NoError(t, err)
	t.Cleanup(store.Close)

	rule := &configstoreTables.TableRoutingRule{
		ID:            "1",
		CelExpression: "model in ['gpt-4o', 'gpt-4-turbo']",
		Targets: []configstoreTables.TableRoutingTarget{
			{Provider: bifrost.Ptr("openai"), Weight: 1.0},
		},
		Enabled: bifrost.Ptr(true),
	}

	program, err := store.GetProgram(context.Background(), rule)
	require.NoError(t, err)

	// Test: model in list
	variables := map[string]interface{}{
		"model":    "gpt-4o",
		"provider": "openai",
		"headers":  map[string]string{},
		"params":   map[string]string{},
	}

	result, err := evaluateCELExpression(program, variables)
	require.NoError(t, err)
	assert.True(t, result)

	// Test: model not in list
	variables["model"] = "claude-3"
	result, err = evaluateCELExpression(program, variables)
	require.NoError(t, err)
	assert.False(t, result)
}

// TestEvaluateCELExpression_HeaderAccess tests accessing headers
func TestEvaluateCELExpression_HeaderAccess(t *testing.T) {
	ctx := context.Background()
	logger := NewMockLogger()
	store, err := NewTestRules(ctx, t.TempDir(), logger)
	require.NoError(t, err)
	t.Cleanup(store.Close)

	rule := &configstoreTables.TableRoutingRule{
		ID:            "1",
		CelExpression: "headers['x-tier'] == 'premium'",
		Targets: []configstoreTables.TableRoutingTarget{
			{Provider: bifrost.Ptr("openai"), Weight: 1.0},
		},
		Enabled: bifrost.Ptr(true),
	}

	program, err := store.GetProgram(context.Background(), rule)
	require.NoError(t, err)

	variables := map[string]interface{}{
		"model":    "gpt-4o",
		"provider": "openai",
		"headers": map[string]string{
			"x-tier": "premium",
		},
		"params": map[string]string{},
	}

	result, err := evaluateCELExpression(program, variables)
	require.NoError(t, err)
	assert.True(t, result)
}

// TestEvaluateCELExpression_NilProgram tests evaluating nil program
func TestEvaluateCELExpression_NilProgram(t *testing.T) {
	_, err := evaluateCELExpression(nil, map[string]interface{}{})
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "nil")
}

// TestCreateCELEnvironment tests creating CEL environment
func TestCreateCELEnvironment(t *testing.T) {
	env, err := cel.NewEnv(
		cel.Variable("model", cel.StringType),
		cel.Variable("provider", cel.StringType),
		cel.Variable("headers", cel.MapType(cel.StringType, cel.StringType)),
		cel.Variable("params", cel.MapType(cel.StringType, cel.StringType)),
		cel.Variable("virtual_key_id", cel.StringType),
		cel.Variable("virtual_key_name", cel.StringType),
		cel.Variable("team_id", cel.StringType),
		cel.Variable("team_name", cel.StringType),
		cel.Variable("customer_id", cel.StringType),
		cel.Variable("customer_name", cel.StringType),
		cel.Variable("rate_limit", cel.MapType(cel.StringType, cel.AnyType)),
		cel.Variable("budget", cel.MapType(cel.StringType, cel.AnyType)),
	)
	require.NoError(t, err)
	require.NotNil(t, env)
}

// TestValidateRoutingCELExpression covers the write-time CEL validation used by the
// routing-rule create/update handlers.
func TestValidateRoutingCELExpression(t *testing.T) {
	tests := []struct {
		name    string
		expr    string
		wantErr bool
	}{
		{name: "empty is match-all and valid", expr: "", wantErr: false},
		{name: "whitespace only is valid", expr: "   ", wantErr: false},
		{name: "simple equality", expr: `model == "claude-sonnet-4-6"`, wantErr: false},
		{name: "contains", expr: `model.contains("fable")`, wantErr: false},
		{name: "header lookup", expr: `headers["x-tier"] == "premium"`, wantErr: false},
		{name: "conjunction", expr: `model == "gpt-4o" && provider == "openai"`, wantErr: false},
		{name: "unknown identifier", expr: `nonexistent_field == "x"`, wantErr: true},
		{name: "syntax error unbalanced paren", expr: `model == "gpt-4o" && (provider == "openai"`, wantErr: true},
		{name: "type mismatch string vs number", expr: `model == 5`, wantErr: true},
		{name: "dangling operator", expr: `model ==`, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateCELExpression(tt.expr)
			if tt.wantErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

// TestExtractRoutingVariables_BasicContext tests extracting variables from basic context
func TestExtractRoutingVariables_BasicContext(t *testing.T) {
	ctx := &EvaluationContext{
		Provider:    schemas.OpenAI,
		Model:       "gpt-4o",
		Headers:     map[string]string{"x-tier": "premium"},
		QueryParams: map[string]string{"key": "value"},
	}

	variables, err := extractRoutingVariables(ctx)
	require.NoError(t, err)

	assert.Equal(t, "gpt-4o", variables["model"])
	assert.Equal(t, "openai", variables["provider"])
	assert.Equal(t, map[string]string{"x-tier": "premium"}, variables["headers"])
	assert.Equal(t, map[string]string{"key": "value"}, variables["params"])
}

// TestExtractRoutingVariables_WithVirtualKey tests extracting with VirtualKey context
func TestExtractRoutingVariables_WithVirtualKey(t *testing.T) {
	vk := &configstoreTables.TableVirtualKey{
		ID:   "vk-123",
		Name: "test-vk",
	}

	ctx := &EvaluationContext{
		Scope:    scopeOf(vk),
		Provider: schemas.OpenAI,
		Model:    "gpt-4o",
	}

	variables, err := extractRoutingVariables(ctx)
	require.NoError(t, err)

	assert.Equal(t, "vk-123", variables["virtual_key_id"])
	assert.Equal(t, "test-vk", variables["virtual_key_name"])
	assert.Equal(t, "", variables["team_id"])
	assert.Equal(t, "", variables["team_name"])
}

// TestExtractRoutingVariables_WithTeam tests extracting with Team context
func TestExtractRoutingVariables_WithTeam(t *testing.T) {
	team := &configstoreTables.TableTeam{
		ID:   "team-456",
		Name: "premium-team",
	}

	vk := &configstoreTables.TableVirtualKey{
		ID:   "vk-123",
		Name: "test-vk",
		Team: team,
	}

	ctx := &EvaluationContext{
		Scope:    scopeOf(vk),
		Provider: schemas.OpenAI,
		Model:    "gpt-4o",
	}

	variables, err := extractRoutingVariables(ctx)
	require.NoError(t, err)

	assert.Equal(t, "vk-123", variables["virtual_key_id"])
	assert.Equal(t, "team-456", variables["team_id"])
	assert.Equal(t, "premium-team", variables["team_name"])
}

// TestExtractRoutingVariables_WithCustomer tests extracting with Customer context
func TestExtractRoutingVariables_WithCustomer(t *testing.T) {
	customer := &configstoreTables.TableCustomer{
		ID:   "cust-789",
		Name: "acme-corp",
	}

	team := &configstoreTables.TableTeam{
		ID:       "team-456",
		Name:     "premium-team",
		Customer: customer,
	}

	vk := &configstoreTables.TableVirtualKey{
		ID:   "vk-123",
		Name: "test-vk",
		Team: team,
	}

	ctx := &EvaluationContext{
		Scope:    scopeOf(vk),
		Provider: schemas.OpenAI,
		Model:    "gpt-4o",
	}

	variables, err := extractRoutingVariables(ctx)
	require.NoError(t, err)

	assert.Equal(t, "cust-789", variables["customer_id"])
	assert.Equal(t, "acme-corp", variables["customer_name"])
}

// TestExtractRoutingVariables_WithRateLimits tests extracting with rate limit data
func TestExtractRoutingVariables_WithRateLimits(t *testing.T) {
	ctx := &EvaluationContext{
		Provider: schemas.OpenAI,
		Model:    "gpt-4o",
		BudgetAndRateLimitStatus: &governance.BudgetAndRateLimitStatus{
			BudgetPercentUsed:           75.5,
			RateLimitTokenPercentUsed:   75.5,
			RateLimitRequestPercentUsed: 75.5,
		},
	}

	variables, err := extractRoutingVariables(ctx)
	require.NoError(t, err)

	// Variables should contain budget and rate limit percentages
	assert.Equal(t, 75.5, variables["budget_used"])
	assert.Equal(t, 75.5, variables["tokens_used"])
	assert.Equal(t, 75.5, variables["request"])
}

// TestExtractRoutingVariables_WithBudgets tests extracting with budget data
func TestExtractRoutingVariables_WithBudgets(t *testing.T) {
	ctx := &EvaluationContext{
		Provider: schemas.OpenAI,
		Model:    "gpt-4o",
		BudgetAndRateLimitStatus: &governance.BudgetAndRateLimitStatus{
			BudgetPercentUsed:           45.0,
			RateLimitTokenPercentUsed:   45.0,
			RateLimitRequestPercentUsed: 45.0,
		},
	}

	variables, err := extractRoutingVariables(ctx)
	require.NoError(t, err)

	// Variables should contain budget percentage
	assert.Equal(t, 45.0, variables["budget_used"])
}

// TestExtractRoutingVariables_NilContext tests with nil context
func TestExtractRoutingVariables_NilContext(t *testing.T) {
	_, err := extractRoutingVariables(nil)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "cannot be nil")
}

// TestExtractRoutingVariables_NilMaps tests with nil maps in context
func TestExtractRoutingVariables_NilMaps(t *testing.T) {
	ctx := &EvaluationContext{
		Provider:                 schemas.OpenAI,
		Model:                    "gpt-4o",
		Headers:                  nil,
		QueryParams:              nil,
		BudgetAndRateLimitStatus: nil,
	}

	variables, err := extractRoutingVariables(ctx)
	require.NoError(t, err)

	assert.NotNil(t, variables["headers"])
	assert.NotNil(t, variables["params"])

	// Headers and params should be empty maps
	assert.Equal(t, 0, len(variables["headers"].(map[string]string)))
	assert.Equal(t, 0, len(variables["params"].(map[string]string)))

	// Budget and rate limit defaults should be 0.0
	assert.Equal(t, 0.0, variables["budget_used"])
	assert.Equal(t, 0.0, variables["tokens_used"])
	assert.Equal(t, 0.0, variables["request"])
}

// TestExtractRoutingVariables_MultipleProviders tests with multiple rate limits
func TestExtractRoutingVariables_MultipleProviders(t *testing.T) {
	ctx := &EvaluationContext{
		Provider: schemas.OpenAI,
		Model:    "gpt-4o",
		BudgetAndRateLimitStatus: &governance.BudgetAndRateLimitStatus{
			BudgetPercentUsed:           25.0,
			RateLimitTokenPercentUsed:   25.0,
			RateLimitRequestPercentUsed: 25.0,
		},
	}

	variables, err := extractRoutingVariables(ctx)
	require.NoError(t, err)

	// Should contain budget and rate limit percentages
	assert.Equal(t, 25.0, variables["budget_used"])
	assert.Equal(t, 25.0, variables["tokens_used"])
	assert.Equal(t, 25.0, variables["request"])
}

// TestBuildRoutingContext tests the convenience builder function
func TestBuildRoutingContext(t *testing.T) {
	vk := &configstoreTables.TableVirtualKey{
		ID:   "vk-123",
		Name: "test-vk",
	}

	headers := map[string]string{"x-tier": "premium"}
	params := map[string]string{"org": "test"}

	ctx := &EvaluationContext{
		Scope:                    scopeOf(vk),
		Provider:                 schemas.OpenAI,
		Model:                    "gpt-4o",
		Headers:                  headers,
		QueryParams:              params,
		BudgetAndRateLimitStatus: &governance.BudgetAndRateLimitStatus{},
	}

	assert.Equal(t, scopeOf(vk), ctx.Scope)
	assert.Equal(t, schemas.OpenAI, ctx.Provider)
	assert.Equal(t, "gpt-4o", ctx.Model)
	assert.Equal(t, headers, ctx.Headers)
	assert.Equal(t, params, ctx.QueryParams)
}

// TestExtractRoutingVariables_ComplexHierarchy tests full organizational hierarchy
func TestExtractRoutingVariables_ComplexHierarchy(t *testing.T) {
	customer := &configstoreTables.TableCustomer{
		ID:   "cust-789",
		Name: "acme-corp",
	}

	team := &configstoreTables.TableTeam{
		ID:       "team-456",
		Name:     "premium-team",
		Customer: customer,
	}

	vk := &configstoreTables.TableVirtualKey{
		ID:   "vk-123",
		Name: "test-vk",
		Team: team,
	}

	ctx := &EvaluationContext{
		Scope:       scopeOf(vk),
		Provider:    schemas.OpenAI,
		Model:       "gpt-4o",
		Headers:     map[string]string{"X-Tier": "premium", "X-Org": "acme"},
		QueryParams: map[string]string{"Region": "us-east-1"},
		BudgetAndRateLimitStatus: &governance.BudgetAndRateLimitStatus{
			BudgetPercentUsed:           60.0,
			RateLimitTokenPercentUsed:   60.0,
			RateLimitRequestPercentUsed: 60.0,
		},
	}

	variables, err := extractRoutingVariables(ctx)
	require.NoError(t, err)

	// Verify all hierarchy levels
	assert.Equal(t, "vk-123", variables["virtual_key_id"])
	assert.Equal(t, "test-vk", variables["virtual_key_name"])
	assert.Equal(t, "team-456", variables["team_id"])
	assert.Equal(t, "premium-team", variables["team_name"])
	assert.Equal(t, "cust-789", variables["customer_id"])
	assert.Equal(t, "acme-corp", variables["customer_name"])

	// Verify request context
	assert.Equal(t, "gpt-4o", variables["model"])
	assert.Equal(t, "openai", variables["provider"])

	// Verify dynamic data
	headers := variables["headers"].(map[string]string)
	assert.Equal(t, "premium", headers["x-tier"])
	assert.Equal(t, "acme", headers["x-org"])

	params := variables["params"].(map[string]string)
	assert.Equal(t, "us-east-1", params["region"])

	// Verify capacity metrics
	assert.Equal(t, 60.0, variables["budget_used"])
	assert.Equal(t, 60.0, variables["tokens_used"])
	assert.Equal(t, 60.0, variables["request"])
}

func TestNormalizeMapKeysInCEL(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected string
	}{
		// Header bracket access
		{
			name:     "header double quotes uppercase",
			input:    `headers["X-Api-Key"] == "secret"`,
			expected: `headers["x-api-key"] == "secret"`,
		},
		{
			name:     "header single quotes uppercase",
			input:    `headers['X-Api-Key'] == 'secret'`,
			expected: `headers['x-api-key'] == 'secret'`,
		},
		{
			name:     "header mixed case with other conditions",
			input:    `model == "gpt-4o" && headers["X-Tier"] == "premium"`,
			expected: `model == "gpt-4o" && headers["x-tier"] == "premium"`,
		},
		{
			name:     "header already lowercase",
			input:    `headers["x-tier"] == "premium"`,
			expected: `headers["x-tier"] == "premium"`,
		},
		{
			name:     "multiple header accesses",
			input:    `headers["X-Org"] == "acme" && headers["X-Tier"] == "premium"`,
			expected: `headers["x-org"] == "acme" && headers["x-tier"] == "premium"`,
		},
		{
			name:     "no headers or params",
			input:    `model == "gpt-4o"`,
			expected: `model == "gpt-4o"`,
		},
		// Header "in" operator
		{
			name:     "header in operator with double quotes",
			input:    `"X-Test" in headers`,
			expected: `"x-test" in headers`,
		},
		{
			name:     "header in operator with single quotes",
			input:    `'X-Api-Key' in headers`,
			expected: `'x-api-key' in headers`,
		},
		{
			name:     "header negated in operator",
			input:    `!("X-Test" in headers)`,
			expected: `!("x-test" in headers)`,
		},
		{
			name:     "header in operator combined with bracket access",
			input:    `"X-Tier" in headers && headers["X-Tier"] == "premium"`,
			expected: `"x-tier" in headers && headers["x-tier"] == "premium"`,
		},
		// Param bracket access
		{
			name:     "param double quotes uppercase",
			input:    `params["Region"] == "us-east-1"`,
			expected: `params["region"] == "us-east-1"`,
		},
		{
			name:     "param single quotes uppercase",
			input:    `params['Region'] == 'us-east-1'`,
			expected: `params['region'] == 'us-east-1'`,
		},
		{
			name:     "param already lowercase",
			input:    `params["region"] == "us-east-1"`,
			expected: `params["region"] == "us-east-1"`,
		},
		{
			name:     "multiple param accesses",
			input:    `params["Region"] == "us-east-1" && params["Env"] == "prod"`,
			expected: `params["region"] == "us-east-1" && params["env"] == "prod"`,
		},
		// Param "in" operator
		{
			name:     "param in operator with double quotes",
			input:    `"Region" in params`,
			expected: `"region" in params`,
		},
		{
			name:     "param in operator with single quotes",
			input:    `'Region' in params`,
			expected: `'region' in params`,
		},
		{
			name:     "param negated in operator",
			input:    `!("Region" in params)`,
			expected: `!("region" in params)`,
		},
		{
			name:     "param in operator combined with bracket access",
			input:    `"Region" in params && params["Region"] == "us-east-1"`,
			expected: `"region" in params && params["region"] == "us-east-1"`,
		},
		// Mixed headers and params
		{
			name:     "mixed headers and params",
			input:    `"X-Tier" in headers && headers["X-Tier"] == "premium" && params["Region"] == "us-east-1"`,
			expected: `"x-tier" in headers && headers["x-tier"] == "premium" && params["region"] == "us-east-1"`,
		},
		{
			name:     "mixed in operators for headers and params",
			input:    `"X-Test" in headers && "Region" in params`,
			expected: `"x-test" in headers && "region" in params`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := routing.NormalizeMapKeysInCEL(tt.input)
			assert.Equal(t, tt.expected, result)
		})
	}
}

// resolveRoutingWithFallback evaluates routing rules and returns decision with fallback chain
// If primary rule doesn't match, attempts fallback providers in order
func resolveRoutingWithFallback(
	ctx *schemas.BifrostContext,
	routingCtx *EvaluationContext,
	engine *Engine,
) (*Decision, error) {
	if routingCtx == nil {
		return nil, fmt.Errorf("routing context cannot be nil")
	}

	// Evaluate routing rules for primary decision
	decision, err := engine.EvaluateRoutingRules(ctx, routingCtx)
	if err != nil {
		return nil, err
	}

	// If a rule matched, return the decision
	if decision != nil {
		return decision, nil
	}

	// No rule matched - use default routing
	decision = getDefaultRouting(routingCtx)
	if decision == nil {
		return nil, fmt.Errorf("failed to create default routing decision")
	}

	return decision, nil
}

// applyRoutingDecision applies a routing decision by modifying the routing context
// Returns updated context with new provider/model/fallbacks
func applyRoutingDecision(ctx *EvaluationContext, decision *Decision) *EvaluationContext {
	if ctx == nil || decision == nil {
		return ctx
	}

	// Create a copy of the context
	updated := *ctx

	// Apply routing decision
	updated.Provider = schemas.ModelProvider(decision.Provider)
	updated.Model = decision.Model

	return &updated
}

// validateRoutingDecision validates that a routing decision has required fields
func validateRoutingDecision(decision *Decision) error {
	if decision == nil {
		return fmt.Errorf("routing decision cannot be nil")
	}

	if decision.Provider == "" {
		return fmt.Errorf("routing decision provider cannot be empty")
	}

	if decision.Model == "" {
		return fmt.Errorf("routing decision model cannot be empty")
	}

	return nil
}

// getDefaultRouting returns a default routing decision using provider/model from context
// Used when no routing rule matches
func getDefaultRouting(ctx *EvaluationContext) *Decision {
	if ctx == nil {
		return nil
	}

	return &Decision{
		Provider:      string(ctx.Provider),
		Model:         ctx.Model,
		Fallbacks:     ctx.Fallbacks,
		MatchedRuleID: "0",
	}
}

// TestEvaluateRoutingRules_UserScopedRule verifies a user-scoped rule fires
// only for the matching resolved user and is skipped for other users and for
// requests carrying no user identity.
func TestEvaluateRoutingRules_UserScopedRule(t *testing.T) {
	store, err := newTestRuleStore(t)
	require.NoError(t, err)
	bgCtx := schemas.NewBifrostContext(context.Background(), time.Now())

	engine, err := NewEngine(store.Store, NewMockGovernanceStore(), NewMockLogger())
	require.NoError(t, err)

	rule := &configstoreTables.TableRoutingRule{
		ID:            "user-rule-1",
		Name:          "User Rule",
		CelExpression: "model == 'gpt-4o'",
		Targets: []configstoreTables.TableRoutingTarget{
			{Provider: bifrost.Ptr("azure"), Model: bifrost.Ptr("gpt-4-turbo"), Weight: 1.0},
		},
		Enabled:  bifrost.Ptr(true),
		Scope:    "user",
		ScopeID:  bifrost.Ptr("user-1"),
		Priority: 0,
	}
	require.NoError(t, store.Put(context.Background(), rule))

	baseCtx := func(userID string) *EvaluationContext {
		return &EvaluationContext{
			Provider:    schemas.OpenAI,
			Model:       "gpt-4o",
			Scope:       GovernanceScope{UserID: userID},
			Headers:     map[string]string{},
			QueryParams: map[string]string{},
		}
	}

	decision, err := engine.EvaluateRoutingRules(bgCtx, baseCtx("user-1"))
	require.NoError(t, err)
	require.NotNil(t, decision, "user-scoped rule must fire for the matching user")
	assert.Equal(t, "user-rule-1", decision.MatchedRuleID)
	assert.Equal(t, "azure", decision.Provider)

	decision, err = engine.EvaluateRoutingRules(bgCtx, baseCtx("someone-else"))
	require.NoError(t, err)
	assert.Nil(t, decision, "user-scoped rule must not fire for a different user")

	decision, err = engine.EvaluateRoutingRules(bgCtx, baseCtx(""))
	require.NoError(t, err)
	assert.Nil(t, decision, "user-scoped rule must not fire without user identity")
}

// TestEvaluateRoutingRules_VirtualKeyPreemptsUser verifies chain precedence:
// when both a virtual_key-scoped and a user-scoped rule match, the VK rule wins.
func TestEvaluateRoutingRules_VirtualKeyPreemptsUser(t *testing.T) {
	store, err := newTestRuleStore(t)
	require.NoError(t, err)
	bgCtx := schemas.NewBifrostContext(context.Background(), time.Now())

	engine, err := NewEngine(store.Store, NewMockGovernanceStore(), NewMockLogger())
	require.NoError(t, err)

	userRule := &configstoreTables.TableRoutingRule{
		ID:            "user-rule",
		Name:          "User Rule",
		CelExpression: "model == 'gpt-4o'",
		Targets: []configstoreTables.TableRoutingTarget{
			{Provider: bifrost.Ptr("openai"), Model: bifrost.Ptr("gpt-4o-mini"), Weight: 1.0},
		},
		Enabled:  bifrost.Ptr(true),
		Scope:    "user",
		ScopeID:  bifrost.Ptr("user-1"),
		Priority: 0,
	}
	require.NoError(t, store.Put(context.Background(), userRule))

	vkRule := &configstoreTables.TableRoutingRule{
		ID:            "vk-rule",
		Name:          "VK Rule",
		CelExpression: "model == 'gpt-4o'",
		Targets: []configstoreTables.TableRoutingTarget{
			{Provider: bifrost.Ptr("azure"), Model: bifrost.Ptr("gpt-4-turbo"), Weight: 1.0},
		},
		Enabled:  bifrost.Ptr(true),
		Scope:    "virtual_key",
		ScopeID:  bifrost.Ptr("vk-123"),
		Priority: 10,
	}
	require.NoError(t, store.Put(context.Background(), vkRule))

	decision, err := engine.EvaluateRoutingRules(bgCtx, &EvaluationContext{
		Scope:       withUser(scopeOf(&configstoreTables.TableVirtualKey{ID: "vk-123", Name: "test-vk"}), "user-1"),
		Provider:    schemas.OpenAI,
		Model:       "gpt-4o",
		Headers:     map[string]string{},
		QueryParams: map[string]string{},
	})
	require.NoError(t, err)
	require.NotNil(t, decision)
	assert.Equal(t, "vk-rule", decision.MatchedRuleID,
		"virtual_key scope must preempt user scope in the chain")
}

// TestEvaluateRoutingRules_UserIDCELVariable verifies rule CEL expressions can
// target the resolved user via the user_id variable.
func TestEvaluateRoutingRules_UserIDCELVariable(t *testing.T) {
	store, err := newTestRuleStore(t)
	require.NoError(t, err)
	bgCtx := schemas.NewBifrostContext(context.Background(), time.Now())

	engine, err := NewEngine(store.Store, NewMockGovernanceStore(), NewMockLogger())
	require.NoError(t, err)

	rule := &configstoreTables.TableRoutingRule{
		ID:            "cel-user-rule",
		Name:          "CEL User Rule",
		CelExpression: "user_id == 'user-1'",
		Targets: []configstoreTables.TableRoutingTarget{
			{Provider: bifrost.Ptr("azure"), Model: bifrost.Ptr("gpt-4-turbo"), Weight: 1.0},
		},
		Enabled:  bifrost.Ptr(true),
		Scope:    "global",
		Priority: 0,
	}
	require.NoError(t, store.Put(context.Background(), rule))

	decision, err := engine.EvaluateRoutingRules(bgCtx, &EvaluationContext{
		Provider:    schemas.OpenAI,
		Model:       "gpt-4o",
		Scope:       GovernanceScope{UserID: "user-1"},
		Headers:     map[string]string{},
		QueryParams: map[string]string{},
	})
	require.NoError(t, err)
	require.NotNil(t, decision, "user_id CEL predicate must match the resolved user")
	assert.Equal(t, "cel-user-rule", decision.MatchedRuleID)

	decision, err = engine.EvaluateRoutingRules(bgCtx, &EvaluationContext{
		Provider:    schemas.OpenAI,
		Model:       "gpt-4o",
		Scope:       GovernanceScope{UserID: "someone-else"},
		Headers:     map[string]string{},
		QueryParams: map[string]string{},
	})
	require.NoError(t, err)
	assert.Nil(t, decision, "user_id CEL predicate must not match a different user")
}

// A key can sit under a team that belongs to one customer and name a different customer directly. Which
// of them a request belongs to is governance's answer, and routing has to match rules at the same one:
// deriving it a second time is how a customer-scoped rule came to fire for a customer that was not paying.
//
// The direct customer wins, because that is what resolving the access stamps.
func TestBuildScopeChain_DirectCustomerWinsOverTheTeams(t *testing.T) {
	teamsCustomer := &configstoreTables.TableCustomer{ID: "cust-team", Name: "Team's Customer"}
	team := &configstoreTables.TableTeam{ID: "team-1", Name: "team", CustomerID: &teamsCustomer.ID, Customer: teamsCustomer}
	vk := &configstoreTables.TableVirtualKey{
		ID: "vk-123", Name: "test-vk",
		Team:     team,
		Customer: &configstoreTables.TableCustomer{ID: "cust-direct", Name: "Direct Customer"},
	}

	chain := buildScopeChain(scopeOf(vk))

	var customerScope string
	for _, level := range chain {
		if level.ScopeName == "customer" {
			customerScope = level.ScopeID
		}
	}
	assert.Equal(t, "cust-direct", customerScope,
		"the customer the request is charged to is the one its rules must match at")
	assert.Equal(t, "team-1", chain[1].ScopeID, "and the team is still in the chain")
}

// resolvedFallbacks renders a decision's fallback chain the way the routing plugin routes on it.
func resolvedFallbacks(fallbacks []configstoreTables.RoutingFallback) []schemas.Fallback {
	out := make([]schemas.Fallback, 0, len(fallbacks))
	for _, fb := range fallbacks {
		out = append(out, fb.Resolved())
	}
	return out
}

// TestEvaluateRoutingRules_FallbacksReachDecision pins that a matched rule hands its whole stored
// fallback chain to the decision, in order, for standard and custom providers and both forms.
func TestEvaluateRoutingRules_FallbacksReachDecision(t *testing.T) {
	const custom = schemas.ModelProvider("custom-engine-fb")
	schemas.RegisterKnownProvider(custom)
	t.Cleanup(func() { schemas.UnregisterKnownProvider(custom) })

	store, err := newTestRuleStore(t)
	require.NoError(t, err)
	engine, err := NewEngine(store.Store, NewMockGovernanceStore(), NewMockLogger())
	require.NoError(t, err)

	rule := &configstoreTables.TableRoutingRule{
		ID:            "fb-decision",
		Name:          "Fallbacks Reach Decision",
		CelExpression: "model == 'gpt-4o'",
		Targets:       []configstoreTables.TableRoutingTarget{{Provider: bifrost.Ptr("openai"), Weight: 1.0}},
		Fallbacks: bifrost.Ptr(`["anthropic/claude-sonnet-4",{"provider":"vertex","model":"gemini-2.5-pro","key_id":"k-std"},` +
			`"` + string(custom) + `/m",{"provider":"` + string(custom) + `","key_id":"k-custom"},"azure/"]`),
		Enabled: bifrost.Ptr(true),
		Scope:   "global",
	}
	require.NoError(t, rule.AfterFind(nil))
	require.NoError(t, store.Put(context.Background(), rule))

	decision, err := engine.EvaluateRoutingRules(schemas.NewBifrostContext(context.Background(), time.Now()), &EvaluationContext{
		Provider: schemas.OpenAI, Model: "gpt-4o", Headers: map[string]string{}, QueryParams: map[string]string{},
	})
	require.NoError(t, err)
	require.NotNil(t, decision)
	assert.Equal(t, []schemas.Fallback{
		{Provider: schemas.Anthropic, Model: "claude-sonnet-4"},
		{Provider: schemas.Vertex, Model: "gemini-2.5-pro", KeyID: "k-std"},
		{Provider: custom, Model: "m"},
		{Provider: custom, KeyID: "k-custom"},
		{Provider: schemas.Azure},
	}, resolvedFallbacks(decision.Fallbacks))
}

// TestEvaluateRoutingRules_ChainRuleUsesLastMatchedRuleFallbacks pins that a chain resolves to the
// fallbacks of the last rule it matched, replacing earlier ones even when that rule has none.
func TestEvaluateRoutingRules_ChainRuleUsesLastMatchedRuleFallbacks(t *testing.T) {
	cases := []struct {
		name       string
		aFallbacks *string
		bFallbacks *string
		want       []schemas.Fallback
	}{
		{name: "only the chained rule has fallbacks", aFallbacks: bifrost.Ptr(`["anthropic/a"]`), bFallbacks: nil, want: []schemas.Fallback{}},
		{name: "only the terminal rule has fallbacks", aFallbacks: nil, bFallbacks: bifrost.Ptr(`[{"provider":"vertex","model":"b","key_id":"k-b"}]`), want: []schemas.Fallback{{Provider: schemas.Vertex, Model: "b", KeyID: "k-b"}}},
		{name: "both have fallbacks", aFallbacks: bifrost.Ptr(`["anthropic/a"]`), bFallbacks: bifrost.Ptr(`["groq/b"]`), want: []schemas.Fallback{{Provider: schemas.Groq, Model: "b"}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store, err := newTestRuleStore(t)
			require.NoError(t, err)
			engine, err := NewEngine(store.Store, NewMockGovernanceStore(), NewMockLogger())
			require.NoError(t, err)

			ruleA := &configstoreTables.TableRoutingRule{
				ID: "chain-fb-a", Name: "Chain A", CelExpression: "model == 'gpt-4o'",
				Targets:   []configstoreTables.TableRoutingTarget{{Provider: bifrost.Ptr("openai"), Model: bifrost.Ptr("gpt-4-turbo"), Weight: 1.0}},
				Fallbacks: tc.aFallbacks, Enabled: bifrost.Ptr(true), Scope: "global", Priority: 0, ChainRule: true,
			}
			ruleB := &configstoreTables.TableRoutingRule{
				ID: "chain-fb-b", Name: "Chain B", CelExpression: "model == 'gpt-4-turbo'",
				Targets:   []configstoreTables.TableRoutingTarget{{Provider: bifrost.Ptr("azure"), Model: bifrost.Ptr("gpt-4"), Weight: 1.0}},
				Fallbacks: tc.bFallbacks, Enabled: bifrost.Ptr(true), Scope: "global", Priority: 1,
			}
			for _, r := range []*configstoreTables.TableRoutingRule{ruleA, ruleB} {
				require.NoError(t, r.AfterFind(nil))
				require.NoError(t, store.Put(context.Background(), r))
			}

			decision, err := engine.EvaluateRoutingRules(schemas.NewBifrostContext(context.Background(), time.Now()), &EvaluationContext{
				Provider: schemas.OpenAI, Model: "gpt-4o", Headers: map[string]string{}, QueryParams: map[string]string{},
			})
			require.NoError(t, err)
			require.NotNil(t, decision)
			assert.Equal(t, "chain-fb-b", decision.MatchedRuleID)
			assert.Equal(t, tc.want, resolvedFallbacks(decision.Fallbacks))
		})
	}
}

// A rule with several targets picks one at random per request, so whether it honours the weights
// can only be checked over many picks. The counts are judged with a chi-square goodness-of-fit test
// whose critical values sit at p = 1e-6, so a correct split essentially never fails.

// targetDraws is how many picks each distribution test makes.
const targetDraws = 20000

// targetChiSquareCritical maps degrees of freedom to the chi-square value a fit stays under at p = 1e-6.
var targetChiSquareCritical = map[int]float64{1: 23.928, 2: 27.631, 3: 30.664}

// weightedTargets builds one target per provider with the given weights.
func weightedTargets(providers []string, weights []float64) []configstoreTables.TableRoutingTarget {
	targets := make([]configstoreTables.TableRoutingTarget, len(providers))
	for i := range providers {
		provider := providers[i]
		targets[i] = configstoreTables.TableRoutingTarget{Provider: &provider, Weight: weights[i]}
	}
	return targets
}

// countTargetPicks draws selectWeightedTarget n times and counts the picks by provider.
func countTargetPicks(t *testing.T, targets []configstoreTables.TableRoutingTarget, n int) map[string]int {
	t.Helper()
	counts := map[string]int{}
	for range n {
		target, ok := selectWeightedTarget(targets)
		if !ok {
			t.Fatalf("no target selected from %d targets", len(targets))
		}
		counts[*target.Provider]++
	}
	return counts
}

// requireTargetSplit fails the test when the counts do not fit the shares the weights imply.
func requireTargetSplit(t *testing.T, providers []string, counts map[string]int, weights []float64) {
	t.Helper()
	total, n := 0.0, 0
	for i, provider := range providers {
		total += weights[i]
		n += counts[provider]
	}
	stat := 0.0
	for i, provider := range providers {
		expected := float64(n) * weights[i] / total
		diff := float64(counts[provider]) - expected
		stat += diff * diff / expected
	}
	if critical := targetChiSquareCritical[len(providers)-1]; stat >= critical {
		t.Fatalf("picks %v do not fit weights %v (chi-square %.1f, critical %.1f)", counts, weights, stat, critical)
	}
}

// TestSelectWeightedTargetSplitFollowsTheWeights checks the share each target gets against its
// weight (plan row RR-05).
func TestSelectWeightedTargetSplitFollowsTheWeights(t *testing.T) {
	for _, tc := range []struct {
		name      string
		providers []string
		weights   []float64
	}{
		{name: "70/30", providers: []string{"openai", "anthropic"}, weights: []float64{0.7, 0.3}},
		{name: "50/30/20", providers: []string{"openai", "anthropic", "groq"}, weights: []float64{0.5, 0.3, 0.2}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			counts := countTargetPicks(t, weightedTargets(tc.providers, tc.weights), targetDraws)
			requireTargetSplit(t, tc.providers, counts, tc.weights)
		})
	}
}

// BenchmarkEvaluateRoutingRules measures what a request pays for routing rules, the store's gate
// and then the evaluation, as the plugin runs them: with no rule configured, and over 300 rules (20
// global, four for each of 70 virtual keys) when the request's key's first rule matches and when
// its four rules miss and the fifth global rule matches. The request carries a team and a customer
// with no rules, so every scope level is looked up.
func BenchmarkEvaluateRoutingRules(b *testing.B) {
	_, emptyEngine, err := newTestEngine(b)
	require.NoError(b, err)
	store, engine, err := newTestEngine(b)
	require.NoError(b, err)
	put := store.Put
	target := []configstoreTables.TableRoutingTarget{{Provider: bifrost.Ptr("openai"), Model: bifrost.Ptr("gpt-4o-mini"), Weight: 1.0}}
	for i := range 20 {
		require.NoError(b, put(context.Background(), &configstoreTables.TableRoutingRule{
			ID: fmt.Sprintf("global-%02d", i), Name: fmt.Sprintf("Global %02d", i), Scope: "global", Priority: i,
			CelExpression: fmt.Sprintf("model == 'global-model-%d'", i), Targets: target, Enabled: bifrost.Ptr(true),
		}))
	}
	for k := range 70 {
		vkID := fmt.Sprintf("vk-%03d", k)
		for j := range 4 {
			expression := fmt.Sprintf("model == 'vk-model-%d'", j)
			if j == 0 {
				expression = "model == 'gpt-4o'"
			}
			require.NoError(b, put(context.Background(), &configstoreTables.TableRoutingRule{
				ID: fmt.Sprintf("%s-%d", vkID, j), Name: fmt.Sprintf("%s rule %d", vkID, j), Scope: "virtual_key", ScopeID: bifrost.Ptr(vkID),
				Priority: j, CelExpression: expression, Targets: target, Enabled: bifrost.Ptr(true),
			}))
		}
	}
	scope := GovernanceScope{VirtualKeyID: "vk-007", VirtualKeyName: "vk-007", TeamID: "team-1", TeamName: "team-1", CustomerID: "customer-1", CustomerName: "customer-1"}
	for _, tc := range []struct {
		name    string
		engine  *Engine
		model   string
		matched string
	}{
		{"no-rules", emptyEngine, "gpt-4o", ""},
		{"key-rule-matches", engine, "gpt-4o", "vk-007-0"},
		{"global-rule-matches", engine, "global-model-4", "global-04"},
	} {
		b.Run(tc.name, func(b *testing.B) {
			routingCtx := &EvaluationContext{Scope: scope, Provider: schemas.OpenAI, Model: tc.model, RequestType: "chat_completion", Headers: map[string]string{}, QueryParams: map[string]string{}}
			b.ReportAllocs()
			for b.Loop() {
				ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
				if !tc.engine.rules.HasRules(ctx) {
					if tc.matched != "" {
						b.Fatal("HasRules reported no rules")
					}
					continue
				}
				decision, err := tc.engine.EvaluateRoutingRules(ctx, routingCtx)
				if err != nil || decision == nil || decision.MatchedRuleID != tc.matched {
					b.Fatalf("EvaluateRoutingRules: %v %+v", err, decision)
				}
			}
		})
	}
}

// TestBuildScopeChain_MultiTeamAndCustomer pins how a request attributed to several teams or customers matches
// at each of them: the primary one (TeamID, CustomerID) first, then the rest of the set in order, with
// empty ids dropped, so a rule for any of them is eligible and the winner is deterministic.
func TestBuildScopeChain_MultiTeamAndCustomer(t *testing.T) {
	for _, tc := range []struct {
		name  string
		level string
		scope GovernanceScope
		want  []string
	}{
		{"primary team first, then the others in order", "team", GovernanceScope{TeamID: "team-b", TeamIDs: []string{"team-a", "team-b", "team-c"}}, []string{"team-b", "team-a", "team-c"}},
		{"no primary team: the set alone", "team", GovernanceScope{TeamIDs: []string{"team-a", "team-b"}}, []string{"team-a", "team-b"}},
		{"empty ids are dropped", "team", GovernanceScope{TeamID: "team-a", TeamIDs: []string{"", "team-a", "team-b"}}, []string{"team-a", "team-b"}},
		{"set naming only the primary team is unchanged", "team", GovernanceScope{TeamID: "team-a", TeamIDs: []string{"team-a"}}, []string{"team-a"}},
		{"no set is unchanged", "team", GovernanceScope{TeamID: "team-a"}, []string{"team-a"}},
		{"no teams", "team", GovernanceScope{}, nil},
		{"primary customer first, then the others in order", "customer", GovernanceScope{CustomerID: "cust-b", CustomerIDs: []string{"cust-a", "cust-b", "cust-c"}}, []string{"cust-b", "cust-a", "cust-c"}},
		{"a primary customer outside the set is kept", "customer", GovernanceScope{CustomerID: "cust-direct", CustomerIDs: []string{"cust-a"}}, []string{"cust-direct", "cust-a"}},
		{"no primary customer: the set alone", "customer", GovernanceScope{CustomerIDs: []string{"cust-a", "cust-b"}}, []string{"cust-a", "cust-b"}},
		{"empty customer ids are dropped", "customer", GovernanceScope{CustomerID: "cust-a", CustomerIDs: []string{"", "cust-a", "cust-b"}}, []string{"cust-a", "cust-b"}},
		{"no customer set is unchanged", "customer", GovernanceScope{CustomerID: "cust-a"}, []string{"cust-a"}},
		{"no customers", "customer", GovernanceScope{}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got []string
			for _, level := range buildScopeChain(tc.scope) {
				if level.ScopeName == tc.level {
					got = append(got, level.ScopeID)
				}
			}
			assert.Equal(t, tc.want, got)
		})
	}
}

// TestBuildScopeChain_MultiTeamAndCustomerKeepsScopeOrder pins that the extra teams and customers sit at their
// own levels: teams below the user, customers below the teams and above global.
func TestBuildScopeChain_MultiTeamAndCustomerKeepsScopeOrder(t *testing.T) {
	chain := buildScopeChain(GovernanceScope{
		UserID: "user-1", TeamID: "team-a", TeamIDs: []string{"team-a", "team-b"},
		CustomerID: "cust-1", CustomerIDs: []string{"cust-1", "cust-2"},
	})

	var got []string
	for _, level := range chain {
		got = append(got, level.ScopeName+":"+level.ScopeID)
	}
	assert.Equal(t, []string{"user:user-1", "team:team-a", "team:team-b", "customer:cust-1", "customer:cust-2", "global:"}, got)
}

// TestEvaluateRoutingRules_MultiTeamAndCustomer pins that a rule scoped to any team or customer the request is
// attributed to is evaluated, not only the one named by TeamID or CustomerID: a user in teams A and B
// whose primary team is B (or who has none) still gets team A's rule, and the primary one's rule wins
// over another's whatever their priorities. Customers sit below every team, as they always have.
func TestEvaluateRoutingRules_MultiTeamAndCustomer(t *testing.T) {
	store, engine, err := newTestEngine(t)
	require.NoError(t, err)
	bgCtx := schemas.NewBifrostContext(context.Background(), time.Now())

	for _, r := range []struct {
		id, provider string
		scope        string
		scopeID      string
		priority     int
	}{
		{"team-a-rule", "azure", "team", "team-a", 5},
		{"team-b-rule", "anthropic", "team", "team-b", 99},
		{"cust-a-rule", "gemini", "customer", "cust-a", 5},
		{"cust-b-rule", "mistral", "customer", "cust-b", 99},
	} {
		require.NoError(t, store.Put(context.Background(), &configstoreTables.TableRoutingRule{
			ID: r.id, Name: r.id, Scope: r.scope, ScopeID: bifrost.Ptr(r.scopeID), Priority: r.priority, Enabled: bifrost.Ptr(true),
			CelExpression: "model == 'gpt-4o'",
			Targets:       []configstoreTables.TableRoutingTarget{{Provider: bifrost.Ptr(r.provider), Model: bifrost.Ptr("gpt-4o"), Weight: 1.0}},
		}))
	}

	for _, tc := range []struct {
		name  string
		scope GovernanceScope
		want  string // "" means no rule matches
	}{
		{"a rule for a team other than the primary one fires", GovernanceScope{TeamID: "team-c", TeamIDs: []string{"team-c", "team-a"}}, "azure"},
		{"the primary team's rule wins over another team's", GovernanceScope{TeamID: "team-a", TeamIDs: []string{"team-a", "team-b"}}, "azure"},
		{"the primary team is the second member", GovernanceScope{TeamID: "team-b", TeamIDs: []string{"team-a", "team-b"}}, "anthropic"},
		{"no primary team: the first of the set wins", GovernanceScope{TeamIDs: []string{"team-a", "team-b"}}, "azure"},
		{"a team set naming neither team matches nothing", GovernanceScope{TeamID: "team-c", TeamIDs: []string{"team-c", "team-d"}}, ""},
		{"a single team is unchanged", GovernanceScope{TeamID: "team-b"}, "anthropic"},
		{"a rule for a customer other than the primary one fires", GovernanceScope{CustomerID: "cust-c", CustomerIDs: []string{"cust-c", "cust-a"}}, "gemini"},
		{"the primary customer's rule wins over another customer's", GovernanceScope{CustomerID: "cust-b", CustomerIDs: []string{"cust-a", "cust-b"}}, "mistral"},
		{"no primary customer: the first of the set wins", GovernanceScope{CustomerIDs: []string{"cust-a", "cust-b"}}, "gemini"},
		{"a customer set naming neither customer matches nothing", GovernanceScope{CustomerID: "cust-c", CustomerIDs: []string{"cust-c", "cust-d"}}, ""},
		{"a single customer is unchanged", GovernanceScope{CustomerID: "cust-b"}, "mistral"},
		{"any team's rule wins over every customer's", GovernanceScope{TeamID: "team-c", TeamIDs: []string{"team-c", "team-b"}, CustomerID: "cust-a", CustomerIDs: []string{"cust-a"}}, "anthropic"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			decision, err := engine.EvaluateRoutingRules(bgCtx, &EvaluationContext{
				Scope:       tc.scope,
				Provider:    schemas.OpenAI,
				Model:       "gpt-4o",
				Headers:     map[string]string{},
				QueryParams: map[string]string{},
			})
			require.NoError(t, err)
			if tc.want == "" {
				assert.Nil(t, decision)
				return
			}
			require.NotNil(t, decision)
			assert.Equal(t, tc.want, string(decision.Provider))
		})
	}
}

// BenchmarkBuildScopeChain records what the team and customer scopes cost on the request path: a
// request with one of each (the common case, which must not allocate more than the chain itself)
// beside one attributed to several.
func BenchmarkBuildScopeChain(b *testing.B) {
	for _, bc := range []struct {
		name  string
		scope GovernanceScope
	}{
		{"single team", GovernanceScope{VirtualKeyID: "vk-1", TeamID: "team-a", TeamIDs: []string{"team-a"}, CustomerID: "cust-1"}},
		{"three teams", GovernanceScope{UserID: "user-1", TeamID: "team-a", TeamIDs: []string{"team-a", "team-b", "team-c"}, CustomerID: "cust-1"}},
		{"single customer", GovernanceScope{VirtualKeyID: "vk-1", TeamID: "team-a", CustomerID: "cust-1", CustomerIDs: []string{"cust-1"}}},
		{"three customers", GovernanceScope{VirtualKeyID: "vk-1", TeamID: "team-a", CustomerID: "cust-1", CustomerIDs: []string{"cust-1", "cust-2", "cust-3"}}},
	} {
		b.Run(bc.name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				_ = buildScopeChain(bc.scope)
			}
		})
	}
}

// --- Session-sticky target selection (sticky_sessions) ---

// stickyPickRepeats is how many times a test asks for the same session's target.
const stickyPickRepeats = 200

// stickyTarget builds a target that is identified by provider and model alone.
func stickyTarget(provider, model string, weight float64) configstoreTables.TableRoutingTarget {
	return configstoreTables.TableRoutingTarget{Provider: bifrost.Ptr(provider), Model: bifrost.Ptr(model), Weight: weight}
}

// countStickyPicks picks a target for n distinct session keys and counts the picks by provider.
func countStickyPicks(t *testing.T, targets []configstoreTables.TableRoutingTarget, n int) map[string]int {
	t.Helper()
	counts := map[string]int{}
	for i := range n {
		target, ok := selectStickyWeightedTarget(targets, fmt.Sprintf("session-%d\x00rule-1", i))
		require.True(t, ok)
		counts[*target.Provider]++
	}
	return counts
}

func TestSelectStickyWeightedTargetSameKeySameTarget(t *testing.T) {
	targets := []configstoreTables.TableRoutingTarget{
		stickyTarget("openai", "gpt-4o", 0.5),
		stickyTarget("anthropic", "claude-sonnet", 0.5),
	}
	for i := range 50 {
		key := fmt.Sprintf("session-%d\x00rule-1", i)
		first, ok := selectStickyWeightedTarget(targets, key)
		require.True(t, ok)
		for range stickyPickRepeats {
			again, ok := selectStickyWeightedTarget(targets, key)
			require.True(t, ok)
			require.Equal(t, *first.Provider, *again.Provider, "key %q moved between targets", key)
		}
	}
}

func TestSelectStickyWeightedTargetSplitFollowsTheWeights(t *testing.T) {
	for _, tc := range []struct {
		name      string
		providers []string
		weights   []float64
	}{
		{name: "70/30", providers: []string{"openai", "anthropic"}, weights: []float64{0.7, 0.3}},
		{name: "50/30/20", providers: []string{"openai", "anthropic", "groq"}, weights: []float64{0.5, 0.3, 0.2}},
		{name: "all zero is uniform", providers: []string{"openai", "anthropic", "groq"}, weights: []float64{0, 0, 0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			counts := countStickyPicks(t, weightedTargets(tc.providers, tc.weights), targetDraws)
			expected := tc.weights
			if tc.weights[0] == 0 {
				expected = []float64{1, 1, 1}
			}
			requireTargetSplit(t, tc.providers, counts, expected)
		})
	}
}

func TestSelectStickyWeightedTargetNeverPicksZeroWeight(t *testing.T) {
	targets := []configstoreTables.TableRoutingTarget{
		stickyTarget("openai", "gpt-4o", 1),
		stickyTarget("anthropic", "claude-sonnet", 0),
	}
	counts := countStickyPicks(t, targets, 2000)
	assert.Equal(t, 0, counts["anthropic"])
}

func TestSelectStickyWeightedTargetInvalidInput(t *testing.T) {
	_, ok := selectStickyWeightedTarget(nil, "session-1")
	assert.False(t, ok, "no targets")

	_, ok = selectStickyWeightedTarget([]configstoreTables.TableRoutingTarget{stickyTarget("openai", "gpt-4o", -1)}, "session-1")
	assert.False(t, ok, "only negative weights")

	target, ok := selectStickyWeightedTarget([]configstoreTables.TableRoutingTarget{
		stickyTarget("openai", "gpt-4o", -1),
		stickyTarget("anthropic", "claude-sonnet", 0.5),
	}, "session-1")
	require.True(t, ok)
	assert.Equal(t, "anthropic", *target.Provider, "negative weights are filtered out")

	// A NaN weight is as invalid as a negative one: selectWeightedTarget filters it, and a NaN
	// score must never win the comparison and stick.
	for i := range 200 {
		target, ok = selectStickyWeightedTarget([]configstoreTables.TableRoutingTarget{
			stickyTarget("openai", "gpt-4o", math.NaN()),
			stickyTarget("anthropic", "claude-sonnet", 0.5),
		}, fmt.Sprintf("session-%d", i))
		require.True(t, ok)
		require.Equal(t, "anthropic", *target.Provider, "a NaN weight is filtered out")
	}
	_, ok = selectStickyWeightedTarget([]configstoreTables.TableRoutingTarget{stickyTarget("openai", "gpt-4o", math.NaN())}, "session-1")
	assert.False(t, ok, "only NaN weights")
}

// The rule store may hand targets back in any order, so the order must not move a session.
func TestSelectStickyWeightedTargetIgnoresTargetOrder(t *testing.T) {
	forward := []configstoreTables.TableRoutingTarget{
		stickyTarget("openai", "gpt-4o", 0.5),
		stickyTarget("anthropic", "claude-sonnet", 0.3),
		stickyTarget("groq", "llama", 0.2),
	}
	reversed := []configstoreTables.TableRoutingTarget{forward[2], forward[1], forward[0]}
	for i := range 500 {
		key := fmt.Sprintf("session-%d\x00rule-1", i)
		a, _ := selectStickyWeightedTarget(forward, key)
		b, _ := selectStickyWeightedTarget(reversed, key)
		require.Equal(t, *a.Provider, *b.Provider, "key %q depends on target order", key)
	}
}

// Removing a target moves only the sessions that were on it.
func TestSelectStickyWeightedTargetRemovingATargetMovesOnlyItsSessions(t *testing.T) {
	all := []configstoreTables.TableRoutingTarget{
		stickyTarget("openai", "gpt-4o", 0.4),
		stickyTarget("anthropic", "claude-sonnet", 0.3),
		stickyTarget("groq", "llama", 0.3),
	}
	withoutGroq := all[:2]
	moved := 0
	for i := range 2000 {
		key := fmt.Sprintf("session-%d\x00rule-1", i)
		before, _ := selectStickyWeightedTarget(all, key)
		after, _ := selectStickyWeightedTarget(withoutGroq, key)
		if *before.Provider == "groq" {
			moved++
			continue
		}
		require.Equal(t, *before.Provider, *after.Provider, "key %q moved although its target stayed", key)
	}
	assert.Positive(t, moved, "some sessions should have been on the removed target")
}

// Targets that differ only by key pin are different targets.
func TestSelectStickyWeightedTargetDistinguishesKeyPins(t *testing.T) {
	a := stickyTarget("openai", "gpt-4o", 0.5)
	a.KeyID = bifrost.Ptr("key-a")
	b := stickyTarget("openai", "gpt-4o", 0.5)
	b.KeyID = bifrost.Ptr("key-b")
	counts := map[string]int{}
	for i := range 2000 {
		target, ok := selectStickyWeightedTarget([]configstoreTables.TableRoutingTarget{a, b}, fmt.Sprintf("session-%d", i))
		require.True(t, ok)
		counts[*target.KeyID]++
	}
	assert.Positive(t, counts["key-a"])
	assert.Positive(t, counts["key-b"])
}

// stickyRule is a 50/50 rule across two providers.
func stickyRule(sticky bool) *configstoreTables.TableRoutingRule {
	return &configstoreTables.TableRoutingRule{
		ID:            "sticky-1",
		Name:          "Sticky Rule",
		CelExpression: "model == 'gpt-4o'",
		Targets: []configstoreTables.TableRoutingTarget{
			stickyTarget("openai", "gpt-4o", 0.5),
			stickyTarget("anthropic", "claude-sonnet", 0.5),
		},
		StickySessions: sticky,
		Enabled:        bifrost.Ptr(true),
		Scope:          "global",
	}
}

// evaluateStickyRule evaluates the rule once for a request with the given session id ("" = none).
func evaluateStickyRule(t *testing.T, engine *Engine, sessionID string) string {
	t.Helper()
	ctx := schemas.NewBifrostContext(context.Background(), time.Now())
	if sessionID != "" {
		ctx.SetValue(schemas.BifrostContextKeySessionID, sessionID)
	}
	decision, err := engine.EvaluateRoutingRules(ctx, &EvaluationContext{
		Provider:    schemas.OpenAI,
		Model:       "gpt-4o",
		Headers:     map[string]string{},
		QueryParams: map[string]string{},
	})
	require.NoError(t, err)
	require.NotNil(t, decision)
	return decision.Provider
}

func TestEvaluateRoutingRulesStickyRuleKeepsSessionOnOneTarget(t *testing.T) {
	store, engine, err := newTestEngine(t)
	require.NoError(t, err)
	require.NoError(t, store.Put(context.Background(), stickyRule(true)))

	seen := map[string]bool{}
	for i := range 40 {
		session := fmt.Sprintf("conversation-%d", i)
		first := evaluateStickyRule(t, engine, session)
		seen[first] = true
		for range 25 {
			require.Equal(t, first, evaluateStickyRule(t, engine, session), "session %q switched provider", session)
		}
	}
	assert.Len(t, seen, 2, "different sessions should still spread across both targets")
}

func TestEvaluateRoutingRulesStickyRuleWithoutSessionStaysRandom(t *testing.T) {
	store, engine, err := newTestEngine(t)
	require.NoError(t, err)
	require.NoError(t, store.Put(context.Background(), stickyRule(true)))

	seen := map[string]bool{}
	for range stickyPickRepeats {
		seen[evaluateStickyRule(t, engine, "")] = true
	}
	assert.Len(t, seen, 2, "a request with no session id keeps weighted random selection")
}

func TestEvaluateRoutingRulesNonStickyRuleIgnoresSession(t *testing.T) {
	store, engine, err := newTestEngine(t)
	require.NoError(t, err)
	require.NoError(t, store.Put(context.Background(), stickyRule(false)))

	seen := map[string]bool{}
	for range stickyPickRepeats {
		seen[evaluateStickyRule(t, engine, "conversation-1")] = true
	}
	assert.Len(t, seen, 2, "sticky_sessions=false keeps the existing per-request random draw")
}

// evaluateStickyRuleWith evaluates the rule once for a prepared request context.
func evaluateStickyRuleWith(t *testing.T, engine *Engine, ctx *schemas.BifrostContext) string {
	t.Helper()
	decision, err := engine.EvaluateRoutingRules(ctx, &EvaluationContext{
		Provider:    schemas.OpenAI,
		Model:       "gpt-4o",
		Headers:     map[string]string{},
		QueryParams: map[string]string{},
	})
	require.NoError(t, err)
	require.NotNil(t, decision)
	return decision.Provider
}

// A request that switches session affinity off is routed as if it had no session, as the
// session affinity docs promise, so a sticky rule falls back to the weighted random draw.
func TestEvaluateRoutingRulesStickyRuleHonoursAffinityOptOut(t *testing.T) {
	store, engine, err := newTestEngine(t)
	require.NoError(t, err)
	require.NoError(t, store.Put(context.Background(), stickyRule(true)))

	seen := map[string]bool{}
	for range stickyPickRepeats {
		ctx := schemas.NewBifrostContext(context.Background(), time.Now())
		ctx.SetValue(schemas.BifrostContextKeySessionID, "conversation-1")
		ctx.SetValue(schemas.BifrostContextKeySessionAffinity, false)
		seen[evaluateStickyRuleWith(t, engine, ctx)] = true
	}
	assert.Len(t, seen, 2, "x-bf-session-affinity: off must not pin the session")
}

// Sessions are scoped to their caller like every other piece of session state: the same
// session id under different virtual keys is a different session, so many tenants reusing a
// name like "conversation-1" still spread across the targets by weight.
func TestEvaluateRoutingRulesStickyRuleScopesSessionsByCaller(t *testing.T) {
	store, engine, err := newTestEngine(t)
	require.NoError(t, err)
	require.NoError(t, store.Put(context.Background(), stickyRule(true)))

	attributed := func(virtualKeyID string) *schemas.BifrostContext {
		ctx := schemas.NewBifrostContext(context.Background(), time.Now())
		ctx.SetValue(schemas.BifrostContextKeySessionID, "conversation-1")
		g := grant.New()
		g.SetIdentity(grant.NewIdentity(schemas.Credential{}, nil, &schemas.EntityRef{ID: virtualKeyID}, nil, nil, nil, nil))
		ctx.SetGrant(g)
		return ctx
	}

	seen := map[string]bool{}
	for i := range 40 {
		virtualKeyID := fmt.Sprintf("vk-%d", i)
		first := evaluateStickyRuleWith(t, engine, attributed(virtualKeyID))
		seen[first] = true
		for range 10 {
			require.Equal(t, first, evaluateStickyRuleWith(t, engine, attributed(virtualKeyID)), "caller %s switched provider", virtualKeyID)
		}
	}
	assert.Len(t, seen, 2, "the same session id under different virtual keys must not all land on one target")
}
