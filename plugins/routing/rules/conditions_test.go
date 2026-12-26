package rules

import (
	"testing"
	"time"

	"github.com/google/cel-go/cel"
	"github.com/maximhq/bifrost/core/schemas"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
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
	program, err := newTestModelRouterMatcher(t).compile("model == 'gpt-4o'")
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
	program, err := newTestModelRouterMatcher(t).compile("model == 'gpt-4o'")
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
	program, err := newTestModelRouterMatcher(t).compile("model in ['gpt-4o', 'gpt-4-turbo']")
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
	program, err := newTestModelRouterMatcher(t).compile("headers['x-tier'] == 'premium'")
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

// A router with several targets picks one at random per request, so whether it honours the weights
// can only be checked over many picks. The counts are judged with a chi-square goodness-of-fit test
// whose critical values sit at p = 1e-6, so a correct split essentially never fails.

// targetDraws is how many picks each distribution test makes.
const targetDraws = 20000

// targetChiSquareCritical maps degrees of freedom to the chi-square value a fit stays under at p = 1e-6.
var targetChiSquareCritical = map[int]float64{1: 23.928, 2: 27.631, 3: 30.664}

// weightedTargets builds one conditional router target per provider with the given weights.
func weightedTargets(providers []string, weights []float64) []configstoreTables.TableModelRouterTarget {
	targets := make([]configstoreTables.TableModelRouterTarget, len(providers))
	for i := range providers {
		provider := providers[i]
		targets[i] = configstoreTables.TableModelRouterTarget{Provider: &provider, Weight: weights[i]}
	}
	return targets
}

// countTargetPicks draws SelectModelRouterTarget n times and counts the picks by provider.
func countTargetPicks(t *testing.T, targets []configstoreTables.TableModelRouterTarget, n int) map[string]int {
	t.Helper()
	counts := map[string]int{}
	for range n {
		target, ok := SelectModelRouterTarget(targets, "")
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

// TestSelectModelRouterTargetSplitFollowsTheWeights checks the share each target gets against its
// weight (plan row RR-05).
func TestSelectModelRouterTargetSplitFollowsTheWeights(t *testing.T) {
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

// TestModelRouterConditionsCompile pins the condition language a router's routing is written in:
// comparisons, lists, regular expressions, headers, rate limit and budget usage, and their
// combinations compile; an empty condition takes every request (no program); a malformed one is
// refused.
func TestModelRouterConditionsCompile(t *testing.T) {
	matcher := newTestModelRouterMatcher(t)
	for _, tc := range []struct {
		expr    string
		program bool
		err     bool
	}{
		{expr: "model == 'gpt-4o'", program: true},
		{expr: "model in ['gpt-4o', 'gpt-4-turbo']", program: true},
		{expr: "model.matches('^gpt-4.*')", program: true},
		{expr: "headers['x-tier'] == 'premium'", program: true},
		{expr: "tokens_used >= 80.0", program: true},
		{expr: "budget_used < 100.0", program: true},
		{expr: "now.getHours() == 23 && now.getMinutes() >= 15", program: true},
		{expr: "now >= timestamp('2026-01-01T00:00:00Z')", program: true},
		{expr: "now == 'x'", err: true},
		{expr: "model == 'gpt-4o' && team_name == 'premium' && tokens_used >= 80.0", program: true},
		{expr: "", program: false},
		{expr: "model == gpt-4o'", err: true},
	} {
		program, err := matcher.compile(tc.expr)
		if tc.err {
			assert.Error(t, err, tc.expr)
			continue
		}
		require.NoError(t, err, tc.expr)
		assert.Equal(t, tc.program, program != nil, tc.expr)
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

// TestEvaluateCELExpression_TimeBasedRouting verifies UTC time-window evaluation using the now
// timestamp variable across boundary minutes, midnight wrap-around, day-of-week checks,
// non-UTC input locations, and the zero-time default.
func TestEvaluateCELExpression_TimeBasedRouting(t *testing.T) {
	matcher := newTestModelRouterMatcher(t)

	evalAt := func(t *testing.T, program cel.Program, model string, at time.Time) bool {
		t.Helper()
		vars, err := extractRoutingVariables(&EvaluationContext{Model: model, Now: at})
		require.NoError(t, err)
		matched, err := evaluateCELExpression(program, vars)
		require.NoError(t, err)
		return matched
	}

	t.Run("daily window 23:15-00:00 UTC", func(t *testing.T) {
		program, err := matcher.compile("model == 'deepseek' && now.getHours() == 23 && now.getMinutes() >= 15")
		require.NoError(t, err)

		for _, tc := range []struct {
			name string
			at   time.Time
			want bool
		}{
			{name: "before window 23:14:59 UTC", at: time.Date(2026, 12, 27, 23, 14, 59, 0, time.UTC), want: false},
			{name: "window start 23:15:00 UTC", at: time.Date(2026, 12, 27, 23, 15, 0, 0, time.UTC), want: true},
			{name: "window end 23:59:59 UTC", at: time.Date(2026, 12, 27, 23, 59, 59, 0, time.UTC), want: true},
			{name: "after midnight 00:00:00 UTC", at: time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC), want: false},
			{name: "midday 12:30:00 UTC", at: time.Date(2026, 12, 27, 12, 30, 0, 0, time.UTC), want: false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				assert.Equal(t, tc.want, evalAt(t, program, "deepseek", tc.at))
			})
		}
	})

	t.Run("midnight wrap-around 23:15-01:30 UTC", func(t *testing.T) {
		expr := "(now.getHours() * 60 + now.getMinutes()) >= 23 * 60 + 15 || (now.getHours() * 60 + now.getMinutes()) < 1 * 60 + 30"
		program, err := matcher.compile(expr)
		require.NoError(t, err)

		for _, tc := range []struct {
			name string
			at   time.Time
			want bool
		}{
			{name: "23:14 UTC", at: time.Date(2026, 12, 27, 23, 14, 0, 0, time.UTC), want: false},
			{name: "23:15 UTC", at: time.Date(2026, 12, 27, 23, 15, 0, 0, time.UTC), want: true},
			{name: "23:59 UTC", at: time.Date(2026, 12, 27, 23, 59, 0, 0, time.UTC), want: true},
			{name: "00:00 UTC", at: time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC), want: true},
			{name: "01:29 UTC", at: time.Date(2026, 12, 28, 1, 29, 0, 0, time.UTC), want: true},
			{name: "01:30 UTC", at: time.Date(2026, 12, 28, 1, 30, 0, 0, time.UTC), want: false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				assert.Equal(t, tc.want, evalAt(t, program, "deepseek", tc.at))
			})
		}
	})

	t.Run("day of week in UTC", func(t *testing.T) {
		// CEL getDayOfWeek() uses 0 = Sunday .. 6 = Saturday.
		program, err := matcher.compile("now.getDayOfWeek() in [1, 2, 3, 4, 5]")
		require.NoError(t, err)

		// 2026-12-27 is Sunday, 2026-12-28 is Monday.
		assert.False(t, evalAt(t, program, "deepseek", time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)))
		assert.True(t, evalAt(t, program, "deepseek", time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)))
	})

	t.Run("non-UTC location normalizes to UTC", func(t *testing.T) {
		program, err := matcher.compile("now.getHours() == 23 && now.getMinutes() == 15")
		require.NoError(t, err)

		plus8 := time.FixedZone("UTC+8", 8*3600)
		// 2026-12-28 07:15:00+08:00 == 2026-12-27 23:15:00 UTC
		assert.True(t, evalAt(t, program, "deepseek", time.Date(2026, 12, 28, 7, 15, 0, 0, plus8)))
	})

	t.Run("zero Now defaults to current UTC time", func(t *testing.T) {
		vars, err := extractRoutingVariables(&EvaluationContext{Model: "deepseek"})
		require.NoError(t, err)

		got, ok := vars["now"].(time.Time)
		require.True(t, ok)
		assert.Equal(t, time.UTC, got.Location())
		assert.WithinDuration(t, time.Now().UTC(), got, time.Second)
	})

	t.Run("matcher priority falls through outside time window", func(t *testing.T) {
		m := newTestModelRouterMatcher(t)
		require.NoError(t, m.Set("window", "Window", routerRouting("global", "", 1, "model == 'deepseek' && now.getHours() == 23 && now.getMinutes() >= 15")))
		require.NoError(t, m.Set("default", "Default", routerRouting("global", "", 2, "model == 'deepseek'")))

		assert.Equal(t, "default", matchID(t, m, &EvaluationContext{Model: "deepseek", Now: time.Date(2026, 12, 27, 23, 14, 59, 0, time.UTC)}))
		assert.Equal(t, "window", matchID(t, m, &EvaluationContext{Model: "deepseek", Now: time.Date(2026, 12, 27, 23, 15, 0, 0, time.UTC)}))
		assert.Equal(t, "window", matchID(t, m, &EvaluationContext{Model: "deepseek", Now: time.Date(2026, 12, 27, 23, 59, 59, 0, time.UTC)}))
		assert.Equal(t, "default", matchID(t, m, &EvaluationContext{Model: "deepseek", Now: time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC)}))
	})
}
