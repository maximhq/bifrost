package governance

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/grant"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestLocalGovernanceStore_GetGovernanceUsageDataExcludesUnrelatedState(t *testing.T) {
	logger := NewMockLogger()
	store, err := NewLocalGovernanceStore(context.Background(), logger, nil, &configstore.GovernanceConfig{
		VirtualKeys: []configstoreTables.TableVirtualKey{
			*buildVirtualKey("vk1", "sk-bf-test1", "Test VK 1", true),
		},
		Budgets:    []configstoreTables.TableBudget{{ID: "budget1"}},
		RateLimits: []configstoreTables.TableRateLimit{{ID: "rate-limit1"}},
	}, nil, nil)
	require.NoError(t, err)

	data := store.GetGovernanceUsageData(context.Background())
	require.NotNil(t, data)
	assert.Contains(t, data.Budgets, "budget1")
	assert.Contains(t, data.RateLimits, "rate-limit1")
	assert.Nil(t, data.VirtualKeys)
	assert.Nil(t, data.Teams)
	assert.Nil(t, data.Customers)
	assert.Nil(t, data.Users)
	assert.Nil(t, data.ModelConfigs)
	assert.Nil(t, data.Providers)
}

// TestGovernanceStore_GetVirtualKey tests lock-free VK retrieval
func TestGovernanceStore_GetVirtualKey(t *testing.T) {
	logger := NewMockLogger()
	store, err := NewLocalGovernanceStore(context.Background(), logger, nil, &configstore.GovernanceConfig{
		VirtualKeys: []configstoreTables.TableVirtualKey{
			*buildVirtualKey("vk1", "sk-bf-test1", "Test VK 1", true),
			*buildVirtualKey("vk2", "sk-bf-test2", "Test VK 2", false),
		},
	}, nil, nil)
	require.NoError(t, err)

	tests := []struct {
		name    string
		vkValue string
		wantNil bool
		wantID  string
	}{
		{
			name:    "Found active VK",
			vkValue: "sk-bf-test1",
			wantNil: false,
			wantID:  "vk1",
		},
		{
			name:    "Found inactive VK",
			vkValue: "sk-bf-test2",
			wantNil: false,
			wantID:  "vk2",
		},
		{
			name:    "VK not found",
			vkValue: "sk-bf-nonexistent",
			wantNil: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			vk, exists := store.GetVirtualKey(context.Background(), tt.vkValue)
			if tt.wantNil {
				assert.False(t, exists)
				assert.Nil(t, vk)
			} else {
				assert.True(t, exists)
				assert.NotNil(t, vk)
				assert.Equal(t, tt.wantID, vk.ID)
			}
		})
	}
}

// TestGovernanceStore_ConcurrentReads tests lock-free concurrent reads
func TestGovernanceStore_ConcurrentReads(t *testing.T) {
	logger := NewMockLogger()
	vk := buildVirtualKey("vk1", "sk-bf-test", "Test VK", true)
	store, err := NewLocalGovernanceStore(context.Background(), logger, nil, &configstore.GovernanceConfig{
		VirtualKeys: []configstoreTables.TableVirtualKey{*vk},
	}, nil, nil)
	require.NoError(t, err)

	// Launch 100 concurrent readers
	var wg sync.WaitGroup
	readCount := atomic.Int64{}
	errorCount := atomic.Int64{}

	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				vk, exists := store.GetVirtualKey(context.Background(), "sk-bf-test")
				if !exists || vk == nil {
					errorCount.Add(1)
					return
				}
				readCount.Add(1)
			}
		}()
	}

	wg.Wait()

	assert.Equal(t, int64(10000), readCount.Load(), "Expected 10000 successful reads")
	assert.Equal(t, int64(0), errorCount.Load(), "Expected 0 errors")
}

// TestGovernanceStore_CheckBudget_SingleBudget tests budget validation with single budget
func TestGovernanceStore_CheckBudget_SingleBudget(t *testing.T) {
	logger := NewMockLogger()
	budget := buildBudgetWithUsage("budget1", 100.0, 50.0, "1d")
	vk := buildVirtualKeyWithBudget("vk1", "sk-bf-test", "Test VK", budget)

	store, err := NewLocalGovernanceStore(context.Background(), logger, nil, &configstore.GovernanceConfig{
		VirtualKeys: []configstoreTables.TableVirtualKey{*vk},
		Budgets:     []configstoreTables.TableBudget{*budget},
	}, nil, nil)
	require.NoError(t, err)

	// Retrieve VK with budget
	vk, _ = store.GetVirtualKey(context.Background(), "sk-bf-test")

	tests := []struct {
		name      string
		usage     float64
		maxLimit  float64
		shouldErr bool
	}{
		{
			name:      "Usage below limit",
			usage:     50.0,
			maxLimit:  100.0,
			shouldErr: false,
		},
		{
			name:      "Usage at limit (should fail)",
			usage:     100.0,
			maxLimit:  100.0,
			shouldErr: true,
		},
		{
			name:      "Usage exceeds limit",
			usage:     150.0,
			maxLimit:  100.0,
			shouldErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Create new budget with test usage
			testBudget := buildBudgetWithUsage("budget1", tt.maxLimit, tt.usage, "1d")
			testVK := buildVirtualKeyWithBudget("vk1", "sk-bf-test", "Test VK", testBudget)
			testStore, _ := NewLocalGovernanceStore(context.Background(), logger, nil, &configstore.GovernanceConfig{
				VirtualKeys: []configstoreTables.TableVirtualKey{*testVK},
				Budgets:     []configstoreTables.TableBudget{*testBudget},
			}, nil, nil)

			testVK, _ = testStore.GetVirtualKey(context.Background(), "sk-bf-test")
			_, err := checkGrantBudgets(testStore, emptyCtx(), testVK, schemas.OpenAI, "", nil)
			if tt.shouldErr {
				assert.Error(t, err, "Expected error for usage check")
			} else {
				assert.NoError(t, err, "Expected no error for usage check")
			}
		})
	}
}

// TestGovernanceStoreCheckBudgetUsesOverride verifies enforcement reads the additive effective limit.
func TestGovernanceStoreCheckBudgetUsesOverride(t *testing.T) {
	store, err := NewLocalGovernanceStore(context.Background(), NewMockLogger(), nil, &configstore.GovernanceConfig{}, nil, nil)
	require.NoError(t, err)
	budget := buildBudgetWithUsage("override-budget", 100, 110, "1d")
	require.NoError(t, budget.SetOverride(25, configstoreTables.BudgetOverrideModeCycles, 2))

	decision, err := store.CheckBudget(context.Background(), EntityWiseBudgets{"VirtualKey": {budget}}, nil)
	require.NoError(t, err)
	assert.Equal(t, DecisionAllow, decision)

	decision, err = store.CheckBudget(context.Background(), EntityWiseBudgets{"VirtualKey": {budget}}, map[string]float64{budget.ID: 15})
	require.Error(t, err)
	assert.Equal(t, DecisionBudgetExceeded, decision)
	assert.Contains(t, err.Error(), "125.0000 dollars")
}

// TestGovernanceStore_CheckBudget_HierarchyValidation tests multi-level budget hierarchy
func TestGovernanceStore_CheckBudget_HierarchyValidation(t *testing.T) {
	logger := NewMockLogger()

	// Create budgets at different levels
	vkBudget := buildBudgetWithUsage("vk-budget", 100.0, 50.0, "1d")
	teamBudget := buildBudgetWithUsage("team-budget", 500.0, 200.0, "1d")
	customerBudget := buildBudgetWithUsage("customer-budget", 1000.0, 400.0, "1d")

	// Build hierarchy
	team := buildTeam("team1", "Team 1", teamBudget)
	customer := buildCustomer("customer1", "Customer 1", customerBudget)
	team.CustomerID = &customer.ID
	team.Customer = customer

	vk := buildVirtualKeyWithBudget("vk1", "sk-bf-test", "Test VK", vkBudget)
	vk.TeamID = &team.ID
	vk.Team = team

	store, err := NewLocalGovernanceStore(context.Background(), logger, nil, &configstore.GovernanceConfig{
		VirtualKeys: []configstoreTables.TableVirtualKey{*vk},
		Budgets:     []configstoreTables.TableBudget{*vkBudget, *teamBudget, *customerBudget},
		Teams:       []configstoreTables.TableTeam{*team},
		Customers:   []configstoreTables.TableCustomer{*customer},
	}, nil, nil)
	require.NoError(t, err)

	vk, _ = store.GetVirtualKey(context.Background(), "sk-bf-test")

	// Test: All budgets under limit should pass
	_, err = checkGrantBudgets(store, emptyCtx(), vk, schemas.OpenAI, "", nil)
	assert.NoError(t, err, "Should pass when all budgets are under limit")

	// Test: If VK budget exceeds limit, should fail
	// Update the budget directly in the budgets map (since UpdateVirtualKeyInMemory preserves usage)
	if len(vk.Budgets) > 0 {
		budgetID := vk.Budgets[0].ID
		if budgetValue, exists := store.budgets.Load(budgetID); exists && budgetValue != nil {
			if budget, ok := budgetValue.(*configstoreTables.TableBudget); ok && budget != nil {
				budget.CurrentUsage = 100.0
				store.budgets.Store(budgetID, budget)
			}
		}
	}
	_, err = checkGrantBudgets(store, emptyCtx(), vk, schemas.OpenAI, "", nil)
	require.Error(t, err, "Should fail when VK budget exceeds limit")
}

// TestGovernanceStore_MultiBudget_AllUnderLimit tests that requests pass when all budgets are under their limits
func TestGovernanceStore_MultiBudget_AllUnderLimit(t *testing.T) {
	logger := NewMockLogger()

	// Create VK with hourly ($10) and daily ($100) budgets
	hourlyBudget := buildBudgetWithUsage("hourly", 10.0, 5.0, "1h")
	dailyBudget := buildBudgetWithUsage("daily", 100.0, 40.0, "1d")

	vk := buildVirtualKeyWithMultiBudgets("vk1", "sk-bf-test", "Test VK",
		[]configstoreTables.TableBudget{*hourlyBudget, *dailyBudget})
	// Add provider config so the resolver allows the provider
	vk.ProviderConfigs = []configstoreTables.TableVirtualKeyProviderConfig{
		buildProviderConfig("openai", []string{"*"}),
	}

	store, err := NewLocalGovernanceStore(context.Background(), logger, nil, &configstore.GovernanceConfig{
		VirtualKeys: []configstoreTables.TableVirtualKey{*vk},
		Budgets:     []configstoreTables.TableBudget{*hourlyBudget, *dailyBudget},
	}, nil, nil)
	require.NoError(t, err)

	vk, _ = store.GetVirtualKey(context.Background(), "sk-bf-test")
	_, err = checkGrantBudgets(store, emptyCtx(), vk, schemas.OpenAI, "", nil)
	assert.NoError(t, err, "Should pass when all budgets are under limit")
}

// TestGovernanceStore_MultiBudget_SmallBudgetExceeded tests that request is blocked when the smaller budget exceeds its limit
func TestGovernanceStore_MultiBudget_SmallBudgetExceeded(t *testing.T) {
	logger := NewMockLogger()

	// Hourly at limit, daily still has room
	hourlyBudget := buildBudgetWithUsage("hourly", 10.0, 10.0, "1h")
	dailyBudget := buildBudgetWithUsage("daily", 100.0, 40.0, "1d")

	vk := buildVirtualKeyWithMultiBudgets("vk1", "sk-bf-test", "Test VK",
		[]configstoreTables.TableBudget{*hourlyBudget, *dailyBudget})
	vk.ProviderConfigs = []configstoreTables.TableVirtualKeyProviderConfig{
		buildProviderConfig("openai", []string{"*"}),
	}

	store, err := NewLocalGovernanceStore(context.Background(), logger, nil, &configstore.GovernanceConfig{
		VirtualKeys: []configstoreTables.TableVirtualKey{*vk},
		Budgets:     []configstoreTables.TableBudget{*hourlyBudget, *dailyBudget},
	}, nil, nil)
	require.NoError(t, err)

	vk, _ = store.GetVirtualKey(context.Background(), "sk-bf-test")
	_, err = checkGrantBudgets(store, emptyCtx(), vk, schemas.OpenAI, "", nil)
	require.Error(t, err, "Should fail when hourly budget is exceeded even though daily is fine")
	assert.Contains(t, err.Error(), "budget exceeded")
}

// TestGovernanceStore_MultiBudget_LargeBudgetExceeded tests that request is blocked when only the larger budget exceeds
func TestGovernanceStore_MultiBudget_LargeBudgetExceeded(t *testing.T) {
	logger := NewMockLogger()

	// Hourly has room, but daily is at limit
	hourlyBudget := buildBudgetWithUsage("hourly", 10.0, 3.0, "1h")
	dailyBudget := buildBudgetWithUsage("daily", 100.0, 100.0, "1d")

	vk := buildVirtualKeyWithMultiBudgets("vk1", "sk-bf-test", "Test VK",
		[]configstoreTables.TableBudget{*hourlyBudget, *dailyBudget})
	vk.ProviderConfigs = []configstoreTables.TableVirtualKeyProviderConfig{
		buildProviderConfig("openai", []string{"*"}),
	}

	store, err := NewLocalGovernanceStore(context.Background(), logger, nil, &configstore.GovernanceConfig{
		VirtualKeys: []configstoreTables.TableVirtualKey{*vk},
		Budgets:     []configstoreTables.TableBudget{*hourlyBudget, *dailyBudget},
	}, nil, nil)
	require.NoError(t, err)

	vk, _ = store.GetVirtualKey(context.Background(), "sk-bf-test")
	_, err = checkGrantBudgets(store, emptyCtx(), vk, schemas.OpenAI, "", nil)
	require.Error(t, err, "Should fail when daily budget is exceeded even though hourly is fine")
	assert.Contains(t, err.Error(), "budget exceeded")
}

// TestGovernanceStore_MultiBudget_UsageUpdatesAllBudgets tests that usage updates are applied to every budget in the hierarchy
func TestGovernanceStore_MultiBudget_UsageUpdatesAllBudgets(t *testing.T) {
	logger := NewMockLogger()

	hourlyBudget := buildBudget("hourly", 10.0, "1h")
	dailyBudget := buildBudget("daily", 100.0, "1d")

	vk := buildVirtualKeyWithMultiBudgets("vk1", "sk-bf-test", "Test VK",
		[]configstoreTables.TableBudget{*hourlyBudget, *dailyBudget})
	vk.ProviderConfigs = []configstoreTables.TableVirtualKeyProviderConfig{
		buildProviderConfig("openai", []string{"*"}),
	}

	store, err := NewLocalGovernanceStore(context.Background(), logger, nil, &configstore.GovernanceConfig{
		VirtualKeys: []configstoreTables.TableVirtualKey{*vk},
		Budgets:     []configstoreTables.TableBudget{*hourlyBudget, *dailyBudget},
	}, nil, nil)
	require.NoError(t, err)

	vk, _ = store.GetVirtualKey(context.Background(), "sk-bf-test")

	// Simulate a $3.50 request
	err = chargeGrantBudgets(store, context.Background(), vk, schemas.OpenAI, 3.50)
	require.NoError(t, err)

	// Both budgets should reflect the cost
	hourlyVal, exists := store.budgets.Load("hourly")
	require.True(t, exists)
	assert.InDelta(t, 3.50, hourlyVal.(*configstoreTables.TableBudget).CurrentUsage, 0.01, "Hourly budget should reflect usage")

	dailyVal, exists := store.budgets.Load("daily")
	require.True(t, exists)
	assert.InDelta(t, 3.50, dailyVal.(*configstoreTables.TableBudget).CurrentUsage, 0.01, "Daily budget should reflect usage")

	// Second request: $7.00 — should push hourly over limit
	err = chargeGrantBudgets(store, context.Background(), vk, schemas.OpenAI, 7.00)
	require.NoError(t, err)

	hourlyVal, _ = store.budgets.Load("hourly")
	assert.InDelta(t, 10.50, hourlyVal.(*configstoreTables.TableBudget).CurrentUsage, 0.01, "Hourly budget should accumulate")

	dailyVal, _ = store.budgets.Load("daily")
	assert.InDelta(t, 10.50, dailyVal.(*configstoreTables.TableBudget).CurrentUsage, 0.01, "Daily budget should accumulate")

	// Now CheckBudget should fail (hourly exceeded)
	_, err = checkGrantBudgets(store, emptyCtx(), vk, schemas.OpenAI, "", nil)
	require.Error(t, err, "Should fail after usage exceeds hourly budget")
	assert.Contains(t, err.Error(), "budget exceeded")
}

// TestGovernanceStore_MultiBudget_ProviderConfigBudgets tests that provider-config-level multi-budgets are enforced
func TestGovernanceStore_MultiBudget_ProviderConfigBudgets(t *testing.T) {
	logger := NewMockLogger()

	// Provider-level budgets: hourly $5 (exceeded), daily $50 (ok)
	pcHourly := buildBudgetWithUsage("pc-hourly", 5.0, 5.0, "1h")
	pcDaily := buildBudgetWithUsage("pc-daily", 50.0, 10.0, "1d")

	pc := buildProviderConfigWithBudgets("openai", []string{"*"},
		[]configstoreTables.TableBudget{*pcHourly, *pcDaily})

	vk := buildVirtualKeyWithProviders("vk1", "sk-bf-test", "Test VK",
		[]configstoreTables.TableVirtualKeyProviderConfig{pc})

	store, err := NewLocalGovernanceStore(context.Background(), logger, nil, &configstore.GovernanceConfig{
		VirtualKeys: []configstoreTables.TableVirtualKey{*vk},
		Budgets:     []configstoreTables.TableBudget{*pcHourly, *pcDaily},
	}, nil, nil)
	require.NoError(t, err)

	vk, _ = store.GetVirtualKey(context.Background(), "sk-bf-test")
	_, err = checkGrantBudgets(store, emptyCtx(), vk, schemas.OpenAI, "", nil)
	require.Error(t, err, "Should fail when provider config hourly budget is exceeded")
	assert.Contains(t, err.Error(), "budget exceeded")
}

// TestGovernanceStore_MultiBudget_VKAndProviderConfigCombined tests budgets at both VK and provider config levels
func TestGovernanceStore_MultiBudget_VKAndProviderConfigCombined(t *testing.T) {
	logger := NewMockLogger()

	// VK-level budgets: all under limit
	vkMonthly := buildBudgetWithUsage("vk-monthly", 1000.0, 200.0, "1M")

	// Provider-config-level budgets: hourly at limit
	pcHourly := buildBudgetWithUsage("pc-hourly", 5.0, 5.0, "1h")

	pc := buildProviderConfigWithBudgets("openai", []string{"*"},
		[]configstoreTables.TableBudget{*pcHourly})

	vk := buildVirtualKeyWithMultiBudgets("vk1", "sk-bf-test", "Test VK",
		[]configstoreTables.TableBudget{*vkMonthly})
	vk.ProviderConfigs = []configstoreTables.TableVirtualKeyProviderConfig{pc}

	store, err := NewLocalGovernanceStore(context.Background(), logger, nil, &configstore.GovernanceConfig{
		VirtualKeys: []configstoreTables.TableVirtualKey{*vk},
		Budgets:     []configstoreTables.TableBudget{*vkMonthly, *pcHourly},
	}, nil, nil)
	require.NoError(t, err)

	vk, _ = store.GetVirtualKey(context.Background(), "sk-bf-test")

	// Provider config budget exceeded → should block even though VK budget is fine
	_, err = checkGrantBudgets(store, emptyCtx(), vk, schemas.OpenAI, "", nil)
	require.Error(t, err, "Should fail: provider config budget exceeded even though VK budget is fine")
	assert.Contains(t, err.Error(), "budget exceeded")
}

// TestGovernanceStore_MultiBudget_ResolverBlocksOnBudgetExceeded tests that the full resolver flow blocks when any budget is exceeded
func TestGovernanceStore_MultiBudget_ResolverBlocksOnBudgetExceeded(t *testing.T) {
	logger := NewMockLogger()

	// Two VK-level budgets: hourly at limit, daily has room
	hourlyBudget := buildBudgetWithUsage("hourly", 10.0, 10.0, "1h")
	dailyBudget := buildBudgetWithUsage("daily", 100.0, 30.0, "1d")

	vk := buildVirtualKeyWithMultiBudgets("vk1", "sk-bf-test", "Test VK",
		[]configstoreTables.TableBudget{*hourlyBudget, *dailyBudget})
	vk.ProviderConfigs = []configstoreTables.TableVirtualKeyProviderConfig{
		buildProviderConfig("openai", []string{"*"}),
	}

	store, err := NewLocalGovernanceStore(context.Background(), logger, nil, &configstore.GovernanceConfig{
		VirtualKeys: []configstoreTables.TableVirtualKey{*vk},
		Budgets:     []configstoreTables.TableBudget{*hourlyBudget, *dailyBudget},
	}, nil, nil)
	require.NoError(t, err)

	resolver := NewBudgetResolver(store, nil, logger, nil)
	ctx := resolverCtx(store, "sk-bf-test")

	result := evaluateVirtualKey(resolver, ctx, "sk-bf-test", schemas.OpenAI, "gpt-4", schemas.ChatCompletionRequest, false, false)
	assertDecision(t, DecisionBudgetExceeded, result)
	assert.Contains(t, result.Reason, "budget exceeded")
}

// TestGovernanceStore_MultiBudget_ResolverAllowsUnderLimit tests that the full resolver flow allows requests when all budgets are under limit
func TestGovernanceStore_MultiBudget_ResolverAllowsUnderLimit(t *testing.T) {
	logger := NewMockLogger()

	hourlyBudget := buildBudgetWithUsage("hourly", 10.0, 5.0, "1h")
	dailyBudget := buildBudgetWithUsage("daily", 100.0, 30.0, "1d")

	vk := buildVirtualKeyWithMultiBudgets("vk1", "sk-bf-test", "Test VK",
		[]configstoreTables.TableBudget{*hourlyBudget, *dailyBudget})
	vk.ProviderConfigs = []configstoreTables.TableVirtualKeyProviderConfig{
		buildProviderConfig("openai", []string{"*"}),
	}

	store, err := NewLocalGovernanceStore(context.Background(), logger, nil, &configstore.GovernanceConfig{
		VirtualKeys: []configstoreTables.TableVirtualKey{*vk},
		Budgets:     []configstoreTables.TableBudget{*hourlyBudget, *dailyBudget},
	}, nil, nil)
	require.NoError(t, err)

	resolver := NewBudgetResolver(store, nil, logger, nil)
	ctx := resolverCtx(store, "sk-bf-test")

	result := evaluateVirtualKey(resolver, ctx, "sk-bf-test", schemas.OpenAI, "gpt-4", schemas.ChatCompletionRequest, false, false)
	assertDecision(t, DecisionAllow, result)
}

// TestGovernanceStore_MultiBudget_UsageDrivesBlockAfterRequests tests the full lifecycle:
// start under limit → accumulate usage → eventually hit a budget → get blocked
func TestGovernanceStore_MultiBudget_UsageDrivesBlockAfterRequests(t *testing.T) {
	logger := NewMockLogger()

	// Tight hourly ($2), generous daily ($100)
	hourlyBudget := buildBudget("hourly", 2.0, "1h")
	dailyBudget := buildBudget("daily", 100.0, "1d")

	vk := buildVirtualKeyWithMultiBudgets("vk1", "sk-bf-test", "Test VK",
		[]configstoreTables.TableBudget{*hourlyBudget, *dailyBudget})
	vk.ProviderConfigs = []configstoreTables.TableVirtualKeyProviderConfig{
		buildProviderConfig("openai", []string{"*"}),
	}

	store, err := NewLocalGovernanceStore(context.Background(), logger, nil, &configstore.GovernanceConfig{
		VirtualKeys: []configstoreTables.TableVirtualKey{*vk},
		Budgets:     []configstoreTables.TableBudget{*hourlyBudget, *dailyBudget},
	}, nil, nil)
	require.NoError(t, err)

	resolver := NewBudgetResolver(store, nil, logger, nil)

	// Request 1: $0.80 — both budgets fine
	vk, _ = store.GetVirtualKey(context.Background(), "sk-bf-test")
	err = chargeGrantBudgets(store, context.Background(), vk, schemas.OpenAI, 0.80)
	require.NoError(t, err)

	ctx := resolverCtx(store, "sk-bf-test")
	result := evaluateVirtualKey(resolver, ctx, "sk-bf-test", schemas.OpenAI, "gpt-4", schemas.ChatCompletionRequest, false, false)
	assertDecision(t, DecisionAllow, result)

	// Request 2: $0.80 — still fine ($1.60 total)
	vk, _ = store.GetVirtualKey(context.Background(), "sk-bf-test")
	err = chargeGrantBudgets(store, context.Background(), vk, schemas.OpenAI, 0.80)
	require.NoError(t, err)

	ctx = resolverCtx(store, "sk-bf-test")
	result = evaluateVirtualKey(resolver, ctx, "sk-bf-test", schemas.OpenAI, "gpt-4", schemas.ChatCompletionRequest, false, false)
	assertDecision(t, DecisionAllow, result)

	// Request 3: $0.80 — pushes hourly to $2.40 > $2.00 limit → blocked
	vk, _ = store.GetVirtualKey(context.Background(), "sk-bf-test")
	err = chargeGrantBudgets(store, context.Background(), vk, schemas.OpenAI, 0.80)
	require.NoError(t, err)

	ctx = resolverCtx(store, "sk-bf-test")
	result = evaluateVirtualKey(resolver, ctx, "sk-bf-test", schemas.OpenAI, "gpt-4", schemas.ChatCompletionRequest, false, false)
	assertDecision(t, DecisionBudgetExceeded, result)
	assert.Contains(t, result.Reason, "budget exceeded")

	// Verify daily budget is still under limit
	dailyVal, exists := store.budgets.Load("daily")
	require.True(t, exists)
	assert.InDelta(t, 2.40, dailyVal.(*configstoreTables.TableBudget).CurrentUsage, 0.01,
		"Daily budget should be at $2.40, well under $100 limit")
}

// TestGovernanceStore_MultiBudget_CalendarAligned tests that calendar-aligned budgets are stored and retrievable
func TestGovernanceStore_MultiBudget_CalendarAligned(t *testing.T) {
	logger := NewMockLogger()

	// Calendar alignment is a VK-level setting — budgets don't have it
	dailyBudget := &configstoreTables.TableBudget{
		ID:            "daily-cal",
		MaxLimit:      50.0,
		CurrentUsage:  10.0,
		ResetDuration: "1d",
		LastReset:     time.Now(),
	}
	monthlyBudget := &configstoreTables.TableBudget{
		ID:            "monthly-cal",
		MaxLimit:      1000.0,
		CurrentUsage:  200.0,
		ResetDuration: "1M",
		LastReset:     time.Now(),
	}

	vk := buildVirtualKeyWithMultiBudgets("vk1", "sk-bf-test", "Test VK",
		[]configstoreTables.TableBudget{*dailyBudget, *monthlyBudget})
	vk.CalendarAligned = true // VK-level setting applies to all budgets
	vk.ProviderConfigs = []configstoreTables.TableVirtualKeyProviderConfig{
		buildProviderConfig("openai", []string{"*"}),
	}

	store, err := NewLocalGovernanceStore(context.Background(), logger, nil, &configstore.GovernanceConfig{
		VirtualKeys: []configstoreTables.TableVirtualKey{*vk},
		Budgets:     []configstoreTables.TableBudget{*dailyBudget, *monthlyBudget},
	}, nil, nil)
	require.NoError(t, err)

	// Verify VK-level calendar_aligned is set
	vk, _ = store.GetVirtualKey(context.Background(), "sk-bf-test")
	assert.True(t, vk.CalendarAligned, "VK should have calendar_aligned=true")

	// Both under limit — should pass
	_, err = checkGrantBudgets(store, emptyCtx(), vk, schemas.OpenAI, "", nil)
	assert.NoError(t, err)
}

func TestGovernanceStore_TeamCalendarAlignmentSurvivesColdLoad(t *testing.T) {
	logger := NewMockLogger()
	now := time.Now().UTC()
	lastReset := configstoreTables.GetCalendarPeriodStart("1w", now, configstoreTables.QuarterStartNotApplicable)
	createdAt := now.Add(-time.Minute)
	teamID := "team-calendar-aligned"
	weeklyBudget := configstoreTables.TableBudget{
		ID:            "team-weekly-calendar-aligned",
		TeamID:        &teamID,
		MaxLimit:      100,
		CurrentUsage:  42,
		ResetDuration: "1w",
		LastReset:     lastReset,
		CreatedAt:     createdAt,
	}
	dailyBudget := configstoreTables.TableBudget{
		ID:                "team-daily-calendar-aligned",
		TeamID:            &teamID,
		MaxLimit:          25,
		ResetDuration:     "1d",
		LastReset:         configstoreTables.GetCalendarPeriodStart("1d", now, configstoreTables.QuarterStartNotApplicable),
		CreatedAt:         createdAt,
		IsCalendarAligned: true,
	}
	rateLimit := buildRateLimit("team-calendar-aligned-rate-limit", 100, 100)
	staleRateLimit := *rateLimit
	staleRateLimit.TokenCurrentUsage = 1
	staleRateLimit.RequestCurrentUsage = 1
	staleRateLimit.TokenLastReset = rateLimit.TokenLastReset.Add(-24 * time.Hour)
	staleRateLimit.RequestLastReset = rateLimit.RequestLastReset.Add(-24 * time.Hour)
	staleDailyReset := dailyBudget.LastReset.Add(-24 * time.Hour)
	staleDailyBudget := dailyBudget
	staleDailyBudget.CurrentUsage = 1
	staleDailyBudget.LastReset = staleDailyReset
	team := configstoreTables.TableTeam{
		ID:              teamID,
		Name:            "Calendar aligned team",
		CalendarAligned: true,
		Budgets:         []configstoreTables.TableBudget{staleDailyBudget},
		RateLimitID:     &rateLimit.ID,
		RateLimit:       &staleRateLimit,
	}

	store, err := NewLocalGovernanceStore(context.Background(), logger, nil, &configstore.GovernanceConfig{
		Teams:      []configstoreTables.TableTeam{team},
		Budgets:    []configstoreTables.TableBudget{dailyBudget, weeklyBudget},
		RateLimits: []configstoreTables.TableRateLimit{*rateLimit},
	}, nil, nil)
	require.NoError(t, err)

	for _, budget := range []configstoreTables.TableBudget{dailyBudget, weeklyBudget} {
		loadedBudget := store.LoadBudget(context.Background(), budget.ID)
		require.NotNil(t, loadedBudget)
		assert.True(t, loadedBudget.IsCalendarAligned)
	}

	loadedDailyBudget := store.LoadBudget(context.Background(), dailyBudget.ID)
	require.NotNil(t, loadedDailyBudget)
	assert.Equal(t, dailyBudget.CurrentUsage, loadedDailyBudget.CurrentUsage)
	assert.Equal(t, dailyBudget.LastReset, loadedDailyBudget.LastReset)

	loadedWeeklyBudget := store.LoadBudget(context.Background(), weeklyBudget.ID)
	assert.Equal(t, 42.0, loadedWeeklyBudget.CurrentUsage)
	assert.Equal(t, lastReset, loadedWeeklyBudget.LastReset)
	assert.Empty(t, store.ResetExpiredBudgetsInMemory(context.Background(), false, weeklyBudget.ID),
		"cold-loaded calendar budget must not reset on its creation-time rolling window")

	collectedBudgets := store.CollectTeamBudgets(context.Background(), teamID)
	require.Len(t, collectedBudgets, 2)
	collectedIDs := []string{collectedBudgets[0].ID, collectedBudgets[1].ID}
	assert.ElementsMatch(t, []string{dailyBudget.ID, weeklyBudget.ID}, collectedIDs)

	loadedRateLimit := store.LoadRateLimit(context.Background(), rateLimit.ID)
	require.NotNil(t, loadedRateLimit)
	assert.True(t, loadedRateLimit.IsCalendarAligned)
	assert.Equal(t, rateLimit.TokenCurrentUsage, loadedRateLimit.TokenCurrentUsage)
	assert.Equal(t, rateLimit.RequestCurrentUsage, loadedRateLimit.RequestCurrentUsage)
	assert.Equal(t, rateLimit.TokenLastReset, loadedRateLimit.TokenLastReset)
	assert.Equal(t, rateLimit.RequestLastReset, loadedRateLimit.RequestLastReset)
}

// TestGovernanceStore_MultiBudget_InMemoryCreateAndDelete tests CreateVirtualKeyInMemory and DeleteVirtualKeyInMemory
// properly store and clean up multi-budget entries
func TestGovernanceStore_MultiBudget_InMemoryCreateAndDelete(t *testing.T) {
	logger := NewMockLogger()

	store, err := NewLocalGovernanceStore(context.Background(), logger, nil, &configstore.GovernanceConfig{}, nil, nil)
	require.NoError(t, err)

	b1 := buildBudget("b1", 10.0, "1h")
	b2 := buildBudget("b2", 100.0, "1d")

	vk := buildVirtualKeyWithMultiBudgets("vk1", "sk-bf-test", "Test VK",
		[]configstoreTables.TableBudget{*b1, *b2})
	vk.ProviderConfigs = []configstoreTables.TableVirtualKeyProviderConfig{
		buildProviderConfig("openai", []string{"*"}),
	}

	// Create
	store.CreateVirtualKeyInMemory(context.Background(), vk)

	_, exists := store.budgets.Load("b1")
	assert.True(t, exists, "Budget b1 should be in memory after create")
	_, exists = store.budgets.Load("b2")
	assert.True(t, exists, "Budget b2 should be in memory after create")

	retrieved, found := store.GetVirtualKey(context.Background(), "sk-bf-test")
	require.True(t, found)
	assert.Len(t, retrieved.Budgets, 2, "VK should have 2 budgets")

	// Delete
	store.DeleteVirtualKeyInMemory(context.Background(), "vk1")

	_, exists = store.budgets.Load("b1")
	assert.False(t, exists, "Budget b1 should be removed after delete")
	_, exists = store.budgets.Load("b2")
	assert.False(t, exists, "Budget b2 should be removed after delete")

	_, found = store.GetVirtualKey(context.Background(), "sk-bf-test")
	assert.False(t, found, "VK should not be found after delete")
}

// TestGovernanceStore_CreateVirtualKeyInMemory_DecouplesFromCallerPointer is a regression test
// for a double-counting bug on new VKs: the create handler keeps mutating the caller's
// TableVirtualKey after the store call (hydrateVKGovernance reassigns Budgets/RateLimit/RateLimitID
// from VK-scoped model configs for serialization), so if the store kept that pointer the
// model-config-owned IDs would leak onto the tracked VK's hierarchy fields and the usage tracker
// would count each request twice (VK-scoped-model + VK-hierarchy). The stored VK must be a
// decoupled clone.
func TestGovernanceStore_CreateVirtualKeyInMemory_DecouplesFromCallerPointer(t *testing.T) {
	logger := NewMockLogger()
	store, err := NewLocalGovernanceStore(context.Background(), logger, nil, &configstore.GovernanceConfig{}, nil, nil)
	require.NoError(t, err)

	// A freshly-created VK loaded from DB carries no legacy rate-limit/budget — its
	// governance lives in a VK-scoped model config, so RateLimitID is nil and Budgets empty.
	// It does carry a provider config (with no per-provider governance of its own yet).
	vk := buildVirtualKey("vk1", "sk-bf-test", "Test VK", true)
	vk.ProviderConfigs = []configstoreTables.TableVirtualKeyProviderConfig{
		buildProviderConfig("openai", []string{"*"}),
	}
	store.CreateVirtualKeyInMemory(context.Background(), vk)

	// Simulate hydrateVKGovernance mutating the caller's pointer after the store call: it
	// reassigns the top-level fields AND mutates the provider-config element IN PLACE
	// (pc := &vk.ProviderConfigs[i]; pc.Budgets = ...), injecting the model-config-owned
	// rate-limit/budget identity. The in-place element write is the case greptile flagged:
	// a shallow clone shares the ProviderConfigs backing array and would leak it.
	hydratedRL := buildRateLimit("mc-rl", 6, 6)
	vk.RateLimit = hydratedRL
	vk.RateLimitID = &hydratedRL.ID
	vk.Budgets = []configstoreTables.TableBudget{*buildBudget("mc-b", 200.0, "1h")}

	pcRL := buildRateLimit("mc-pc-rl", 10, 10)
	vk.ProviderConfigs[0].RateLimit = pcRL
	vk.ProviderConfigs[0].RateLimitID = &pcRL.ID
	vk.ProviderConfigs[0].Budgets = []configstoreTables.TableBudget{*buildBudget("mc-pc-b", 50.0, "1h")}

	// The tracked VK must NOT reflect those post-create mutations, otherwise the
	// VK-hierarchy usage path would double-count alongside the VK-scoped-model path.
	tracked, found := store.GetVirtualKey(context.Background(), "sk-bf-test")
	require.True(t, found)
	require.NotNil(t, tracked)
	assert.Nil(t, tracked.RateLimit, "tracked VK rate limit must stay decoupled from caller mutation")
	assert.Nil(t, tracked.RateLimitID, "tracked VK rate limit ID must stay decoupled from caller mutation")
	assert.Empty(t, tracked.Budgets, "tracked VK budgets must stay decoupled from caller mutation")

	// Per-provider entries must stay decoupled too — this is the ProviderConfigs slice
	// aliasing greptile flagged (in-place element mutation through the shared backing array).
	require.Len(t, tracked.ProviderConfigs, 1)
	assert.Nil(t, tracked.ProviderConfigs[0].RateLimit, "tracked provider-config rate limit must stay decoupled")
	assert.Nil(t, tracked.ProviderConfigs[0].RateLimitID, "tracked provider-config rate limit ID must stay decoupled")
	assert.Empty(t, tracked.ProviderConfigs[0].Budgets, "tracked provider-config budgets must stay decoupled")
}

func TestGovernanceStore_UpdateVirtualKeyInMemory_RotatedValueRemovesOldLookup(t *testing.T) {
	logger := NewMockLogger()
	budget := buildBudgetWithUsage("budget1", 100.0, 25.0, "1d")
	vk := buildVirtualKeyWithBudget("vk1", "sk-bf-old", "Test VK", budget)

	store, err := NewLocalGovernanceStore(context.Background(), logger, nil, &configstore.GovernanceConfig{
		VirtualKeys: []configstoreTables.TableVirtualKey{*vk},
		Budgets:     []configstoreTables.TableBudget{*budget},
	}, nil, nil)
	require.NoError(t, err)

	updated := *vk
	updated.Value = *schemas.NewSecretVar("sk-bf-new")
	store.UpdateVirtualKeyInMemory(context.Background(), &updated, nil, nil, nil)

	oldVK, oldFound := store.GetVirtualKey(context.Background(), "sk-bf-old")
	assert.False(t, oldFound)
	assert.Nil(t, oldVK)

	newVK, newFound := store.GetVirtualKey(context.Background(), "sk-bf-new")
	require.True(t, newFound)
	require.NotNil(t, newVK)
	assert.Equal(t, "vk1", newVK.ID)
	require.Len(t, newVK.Budgets, 1)
	assert.Equal(t, 25.0, newVK.Budgets[0].CurrentUsage)
}

func TestGovernanceStore_UpdateVirtualKeyInMemory_GracePeriodKeepsPreviousValue(t *testing.T) {
	logger := NewMockLogger()
	vk := buildVirtualKey("vk1", "sk-bf-old", "Test VK", true)
	store, err := NewLocalGovernanceStore(context.Background(), logger, nil, &configstore.GovernanceConfig{
		VirtualKeys: []configstoreTables.TableVirtualKey{*vk},
	}, nil, nil)
	require.NoError(t, err)

	// Rotation with cooldown: previous value stays valid until expiry.
	now := time.Now().UTC()
	exp := now.Add(5 * time.Minute)
	rotated := *vk
	rotated.Value = *schemas.NewSecretVar("sk-bf-new")
	rotated.PreviousValue = *schemas.NewSecretVar("sk-bf-old")
	rotated.PreviousValueExpiresAt = &exp
	rotated.RotatedAt = &now
	store.UpdateVirtualKeyInMemory(context.Background(), &rotated, nil, nil, nil)

	newVK, found := store.GetVirtualKey(context.Background(), "sk-bf-new")
	require.True(t, found)
	assert.Equal(t, "vk1", newVK.ID)

	oldVK, found := store.GetVirtualKey(context.Background(), "sk-bf-old")
	require.True(t, found, "previous value must authenticate during the grace period")
	assert.Equal(t, "vk1", oldVK.ID)

	byID, found := store.GetVirtualKeyByID(context.Background(), "vk1")
	require.True(t, found)
	assert.Equal(t, "sk-bf-new", byID.Value.GetValue())
}

// TestGovernanceStore_StoreVirtualKey_GraceAliasDoesNotDisplaceCurrentOwner pins
// credential ownership when two keys claim the same value. PreviousValueHash is
// deliberately non-unique, so a rotated-out value can equal another virtual
// key's live current value. Registering the grace alias must never take that
// value away from the key that owns it as its current credential, otherwise a
// legitimate request authenticates as the wrong identity and is charged against
// the wrong budgets. Mirrors the database lookup order, which resolves the
// current value hash before the grace hash.
func TestGovernanceStore_StoreVirtualKey_GraceAliasDoesNotDisplaceCurrentOwner(t *testing.T) {
	logger := NewMockLogger()
	const shared = "sk-bf-shared"

	vkA := buildVirtualKey("vk-a", shared, "Rotating VK", true)
	vkB := buildVirtualKey("vk-b", "sk-bf-b-original", "Owner VK", true)
	store, err := NewLocalGovernanceStore(context.Background(), logger, nil, &configstore.GovernanceConfig{
		VirtualKeys: []configstoreTables.TableVirtualKey{*vkA, *vkB},
	}, nil, nil)
	require.NoError(t, err)

	// VK-A rotates away from the shared value into a live grace window.
	now := time.Now().UTC()
	exp := now.Add(5 * time.Minute)
	rotatedA := *vkA
	rotatedA.Value = *schemas.NewSecretVar("sk-bf-a-new")
	rotatedA.PreviousValue = *schemas.NewSecretVar(shared)
	rotatedA.PreviousValueExpiresAt = &exp
	rotatedA.RotatedAt = &now
	store.UpdateVirtualKeyInMemory(context.Background(), &rotatedA, nil, nil, nil)

	graceOwner, found := store.GetVirtualKey(context.Background(), shared)
	require.True(t, found, "grace value authenticates while no one else claims it")
	require.Equal(t, "vk-a", graceOwner.ID)

	// VK-B now takes the same value as its CURRENT credential, which the schema
	// permits because the previous-value hash index is non-unique.
	claimedB := *vkB
	claimedB.Value = *schemas.NewSecretVar(shared)
	store.UpdateVirtualKeyInMemory(context.Background(), &claimedB, nil, nil, nil)

	currentOwner, found := store.GetVirtualKey(context.Background(), shared)
	require.True(t, found)
	require.Equal(t, "vk-b", currentOwner.ID, "the key owning the value as its current credential must win")

	// Any later touch of VK-A re-registers its grace alias (a config reload, a
	// rename, an unrelated budget edit). That must not steal the value back.
	renamedA := rotatedA
	renamedA.Name = "Rotating VK renamed"
	store.UpdateVirtualKeyInMemory(context.Background(), &renamedA, nil, nil, nil)

	afterTouch, found := store.GetVirtualKey(context.Background(), shared)
	require.True(t, found, "the current owner must still authenticate")
	assert.Equal(t, "vk-b", afterTouch.ID, "re-registering a grace alias must not displace the current owner")

	// VK-A itself keeps working under its own current value.
	stillA, found := store.GetVirtualKey(context.Background(), "sk-bf-a-new")
	require.True(t, found)
	assert.Equal(t, "vk-a", stillA.ID)
}

// sharedValueStore builds two keys where VK-A has rotated away from a value
// that VK-B then claimed as its own current credential - the collision the
// non-unique previous-value hash index allows. Returns the store with VK-B
// owning the shared value.
func sharedValueStore(t *testing.T, shared string) *LocalGovernanceStore {
	t.Helper()
	logger := NewMockLogger()
	vkA := buildVirtualKey("vk-a", shared, "Rotating VK", true)
	vkB := buildVirtualKey("vk-b", "sk-bf-b-original", "Owner VK", true)
	store, err := NewLocalGovernanceStore(context.Background(), logger, nil, &configstore.GovernanceConfig{
		VirtualKeys: []configstoreTables.TableVirtualKey{*vkA, *vkB},
	}, nil, nil)
	require.NoError(t, err)

	now := time.Now().UTC()
	exp := now.Add(5 * time.Minute)
	rotatedA := *vkA
	rotatedA.Value = *schemas.NewSecretVar("sk-bf-a-new")
	rotatedA.PreviousValue = *schemas.NewSecretVar(shared)
	rotatedA.PreviousValueExpiresAt = &exp
	rotatedA.RotatedAt = &now
	store.UpdateVirtualKeyInMemory(context.Background(), &rotatedA, nil, nil, nil)

	claimedB := *vkB
	claimedB.Value = *schemas.NewSecretVar(shared)
	store.UpdateVirtualKeyInMemory(context.Background(), &claimedB, nil, nil, nil)

	owner, found := store.GetVirtualKey(context.Background(), shared)
	require.True(t, found)
	require.Equal(t, "vk-b", owner.ID, "VK-B must own the shared value before the cleanup under test")
	return store
}

// TestGovernanceStore_ReRotationDoesNotEvictAnotherKeysCurrentValue covers the
// delete side of credential ownership. When VK-A rotates again, its reconcile
// loop drops the aliases it used to own - but the retired value now belongs to
// VK-B as a current credential, so removing it would silently deauthenticate a
// live key.
func TestGovernanceStore_ReRotationDoesNotEvictAnotherKeysCurrentValue(t *testing.T) {
	const shared = "sk-bf-shared-rerotate"
	store := sharedValueStore(t, shared)

	// VK-A rotates again with the cooldown disabled, so every alias it held
	// falls out of the keep set.
	later := time.Now().UTC().Add(time.Minute)
	rerotatedA := *buildVirtualKey("vk-a", "sk-bf-a-newest", "Rotating VK", true)
	rerotatedA.RotatedAt = &later
	rerotatedA.ClearPreviousValue()
	store.UpdateVirtualKeyInMemory(context.Background(), &rerotatedA, nil, nil, nil)

	afterRotate, found := store.GetVirtualKey(context.Background(), shared)
	require.True(t, found, "re-rotating VK-A must not evict the value VK-B owns")
	assert.Equal(t, "vk-b", afterRotate.ID)

	stillA, found := store.GetVirtualKey(context.Background(), "sk-bf-a-newest")
	require.True(t, found)
	assert.Equal(t, "vk-a", stillA.ID)
}

// TestGovernanceStore_DeletionDoesNotEvictAnotherKeysCurrentValue covers the
// same ownership rule on the deletion path, which clears the deleted key's
// current and grace-period aliases.
func TestGovernanceStore_DeletionDoesNotEvictAnotherKeysCurrentValue(t *testing.T) {
	const shared = "sk-bf-shared-delete"
	store := sharedValueStore(t, shared)

	// VK-A still carries the shared value as its grace-period previous value.
	store.DeleteVirtualKeyInMemory(context.Background(), "vk-a")

	afterDelete, found := store.GetVirtualKey(context.Background(), shared)
	require.True(t, found, "deleting VK-A must not evict the value VK-B owns")
	assert.Equal(t, "vk-b", afterDelete.ID)

	_, found = store.GetVirtualKey(context.Background(), "sk-bf-a-new")
	assert.False(t, found, "the deleted key's own value must stop authenticating")
}

func TestGovernanceStore_GetVirtualKey_ExpiredPreviousValueRejectedAndCleaned(t *testing.T) {
	logger := NewMockLogger()
	vk := buildVirtualKey("vk1", "sk-bf-old", "Test VK", true)
	store, err := NewLocalGovernanceStore(context.Background(), logger, nil, &configstore.GovernanceConfig{
		VirtualKeys: []configstoreTables.TableVirtualKey{*vk},
	}, nil, nil)
	require.NoError(t, err)

	// Rotation with an active grace window (storeVirtualKey registers only
	// ACTIVE previous values), aged deterministically below via the stored
	// object: expiry is evaluated lazily at lookup time, so no sleep is needed.
	now := time.Now().UTC()
	exp := now.Add(5 * time.Minute)
	rotated := *vk
	rotated.Value = *schemas.NewSecretVar("sk-bf-new")
	rotated.PreviousValue = *schemas.NewSecretVar("sk-bf-old")
	rotated.PreviousValueExpiresAt = &exp
	rotated.RotatedAt = &now
	store.UpdateVirtualKeyInMemory(context.Background(), &rotated, nil, nil, nil)

	_, found := store.GetVirtualKey(context.Background(), "sk-bf-old")
	require.True(t, found, "grace value must work before expiry")

	storedVK, found := store.GetVirtualKey(context.Background(), "sk-bf-new")
	require.True(t, found)
	past := now.Add(-time.Millisecond)
	storedVK.PreviousValueExpiresAt = &past

	_, found = store.GetVirtualKey(context.Background(), "sk-bf-old")
	assert.False(t, found, "grace value must stop working after expiry")

	// Lazy cleanup must not touch the current value or the ID index.
	_, found = store.GetVirtualKey(context.Background(), "sk-bf-new")
	assert.True(t, found)
	_, found = store.GetVirtualKeyByID(context.Background(), "vk1")
	assert.True(t, found)

	// The expired entry itself is gone from the map.
	_, stale := store.virtualKeys.Load("sk-bf-old")
	assert.False(t, stale, "expired previous-value entry must be lazily deleted")
}

func TestGovernanceStore_UpdateVirtualKeyInMemory_UnresolvableValueRemovesIDIndex(t *testing.T) {
	logger := NewMockLogger()
	vk := buildVirtualKey("vk1", "sk-bf-live", "Test VK", true)
	store, err := NewLocalGovernanceStore(context.Background(), logger, nil, &configstore.GovernanceConfig{
		VirtualKeys: []configstoreTables.TableVirtualKey{*vk},
	}, nil, nil)
	require.NoError(t, err)

	_, found := store.GetVirtualKeyByID(context.Background(), "vk1")
	require.True(t, found)

	// Update to a value that cannot resolve (unset env ref). Fail closed: the
	// VK must become unavailable on BOTH lookup paths, not just the value map.
	updated := *vk
	updated.Value = *schemas.NewSecretVar("env.BIFROST_TEST_UNSET_VK_VALUE")
	store.UpdateVirtualKeyInMemory(context.Background(), &updated, nil, nil, nil)

	_, found = store.GetVirtualKey(context.Background(), "sk-bf-live")
	assert.False(t, found, "old value key must not authenticate after update")
	_, found = store.GetVirtualKeyByID(context.Background(), "vk1")
	assert.False(t, found, "ID index must fail closed when the new value cannot resolve")
}

func TestGovernanceStore_UpdateVirtualKeyInMemory_UnresolvableValueRemovesGraceKey(t *testing.T) {
	logger := NewMockLogger()
	vk := buildVirtualKey("vk1", "sk-bf-old", "Test VK", true)
	store, err := NewLocalGovernanceStore(context.Background(), logger, nil, &configstore.GovernanceConfig{
		VirtualKeys: []configstoreTables.TableVirtualKey{*vk},
	}, nil, nil)
	require.NoError(t, err)

	// Rotate with an active grace window so the previous value is registered.
	now := time.Now().UTC()
	exp := now.Add(5 * time.Minute)
	rotated := *vk
	rotated.Value = *schemas.NewSecretVar("sk-bf-new")
	rotated.PreviousValue = *schemas.NewSecretVar("sk-bf-old")
	rotated.PreviousValueExpiresAt = &exp
	rotated.RotatedAt = &now
	store.UpdateVirtualKeyInMemory(context.Background(), &rotated, nil, nil, nil)

	_, found := store.GetVirtualKey(context.Background(), "sk-bf-old")
	require.True(t, found, "grace value must authenticate before the broken update")

	// Update to a current value that cannot resolve (unset env ref) while the
	// grace window is still active. Fail closed: the VK must become unavailable
	// on EVERY lookup path, including the grace-period previous value.
	broken := rotated
	broken.Value = *schemas.NewSecretVar("env.BIFROST_TEST_UNSET_VK_VALUE")
	store.UpdateVirtualKeyInMemory(context.Background(), &broken, nil, nil, nil)

	_, found = store.GetVirtualKey(context.Background(), "sk-bf-new")
	assert.False(t, found, "old current value must not authenticate after the broken update")
	_, found = store.GetVirtualKey(context.Background(), "sk-bf-old")
	assert.False(t, found, "grace value must fail closed when the new value cannot resolve")
	_, found = store.GetVirtualKeyByID(context.Background(), "vk1")
	assert.False(t, found, "ID index must fail closed when the new value cannot resolve")
	_, stale := store.virtualKeys.Load("sk-bf-old")
	assert.False(t, stale, "previous-value entry must be removed from the map")
}

func TestGovernanceStore_UpdateVirtualKeyInMemory_RepeatedRotationDropsStalePrevious(t *testing.T) {
	logger := NewMockLogger()
	vk := buildVirtualKey("vk1", "sk-bf-v1", "Test VK", true)
	store, err := NewLocalGovernanceStore(context.Background(), logger, nil, &configstore.GovernanceConfig{
		VirtualKeys: []configstoreTables.TableVirtualKey{*vk},
	}, nil, nil)
	require.NoError(t, err)

	now := time.Now().UTC()
	exp := now.Add(5 * time.Minute)

	first := *vk
	first.Value = *schemas.NewSecretVar("sk-bf-v2")
	first.PreviousValue = *schemas.NewSecretVar("sk-bf-v1")
	first.PreviousValueExpiresAt = &exp
	first.RotatedAt = &now
	store.UpdateVirtualKeyInMemory(context.Background(), &first, nil, nil, nil)

	// Second rotation inside the grace window: v2 becomes the grace value and v1
	// dies immediately (only one grace value at a time).
	second := first
	second.Value = *schemas.NewSecretVar("sk-bf-v3")
	second.PreviousValue = *schemas.NewSecretVar("sk-bf-v2")
	store.UpdateVirtualKeyInMemory(context.Background(), &second, nil, nil, nil)

	_, found := store.GetVirtualKey(context.Background(), "sk-bf-v3")
	assert.True(t, found)
	_, found = store.GetVirtualKey(context.Background(), "sk-bf-v2")
	assert.True(t, found, "newest previous value must authenticate")
	_, found = store.GetVirtualKey(context.Background(), "sk-bf-v1")
	assert.False(t, found, "second-oldest value must die on repeated rotation")
	_, stale := store.virtualKeys.Load("sk-bf-v1")
	assert.False(t, stale, "stale previous key must be removed from the map")
}

func TestGovernanceStore_DeleteVirtualKeyInMemory_RemovesGraceKey(t *testing.T) {
	logger := NewMockLogger()
	vk := buildVirtualKey("vk1", "sk-bf-old", "Test VK", true)
	store, err := NewLocalGovernanceStore(context.Background(), logger, nil, &configstore.GovernanceConfig{
		VirtualKeys: []configstoreTables.TableVirtualKey{*vk},
	}, nil, nil)
	require.NoError(t, err)

	now := time.Now().UTC()
	exp := now.Add(5 * time.Minute)
	rotated := *vk
	rotated.Value = *schemas.NewSecretVar("sk-bf-new")
	rotated.PreviousValue = *schemas.NewSecretVar("sk-bf-old")
	rotated.PreviousValueExpiresAt = &exp
	rotated.RotatedAt = &now
	store.UpdateVirtualKeyInMemory(context.Background(), &rotated, nil, nil, nil)

	store.DeleteVirtualKeyInMemory(context.Background(), "vk1")

	_, found := store.GetVirtualKey(context.Background(), "sk-bf-new")
	assert.False(t, found, "current value must not authenticate after delete")
	_, found = store.GetVirtualKey(context.Background(), "sk-bf-old")
	assert.False(t, found, "grace value must not authenticate after delete")
	_, found = store.GetVirtualKeyByID(context.Background(), "vk1")
	assert.False(t, found)
}

// TestGovernanceStore_UpdateRateLimitUsage_TokensAndRequests tests atomic rate limit usage updates
func TestGovernanceStore_UpdateRateLimitUsage_TokensAndRequests(t *testing.T) {
	logger := NewMockLogger()

	rateLimit := buildRateLimitWithUsage("rl1", 10000, 0, 1000, 0)
	vk := buildVirtualKeyWithRateLimit("vk1", "sk-bf-test", "Test VK", rateLimit)

	store, err := NewLocalGovernanceStore(context.Background(), logger, nil, &configstore.GovernanceConfig{
		VirtualKeys: []configstoreTables.TableVirtualKey{*vk},
		RateLimits:  []configstoreTables.TableRateLimit{*rateLimit},
	}, nil, nil)
	require.NoError(t, err)

	// Test updating tokens
	err = chargeGrantRateLimits(store, context.Background(), vk, schemas.OpenAI, 500, true, false)
	assert.NoError(t, err, "Rate limit update should succeed")

	// Retrieve the updated rate limit from the main RateLimits map
	governanceData := store.GetGovernanceData(context.Background())
	updatedRateLimit, exists := governanceData.RateLimits["rl1"]
	require.True(t, exists, "Rate limit should exist")
	require.NotNil(t, updatedRateLimit)

	assert.Equal(t, int64(500), updatedRateLimit.TokenCurrentUsage, "Token usage should be updated")
	assert.Equal(t, int64(0), updatedRateLimit.RequestCurrentUsage, "Request usage should not change")

	// Test updating requests
	err = chargeGrantRateLimits(store, context.Background(), vk, schemas.OpenAI, 0, false, true)
	assert.NoError(t, err, "Rate limit update should succeed")

	// Retrieve the updated rate limit again
	governanceData = store.GetGovernanceData(context.Background())
	updatedRateLimit, exists = governanceData.RateLimits["rl1"]
	require.True(t, exists, "Rate limit should exist")
	require.NotNil(t, updatedRateLimit)

	assert.Equal(t, int64(500), updatedRateLimit.TokenCurrentUsage, "Token usage should not change")
	assert.Equal(t, int64(1), updatedRateLimit.RequestCurrentUsage, "Request usage should be incremented")
}

// TestGovernanceStore_ResetExpiredRateLimits tests rate limit reset
func TestGovernanceStore_ResetExpiredRateLimits(t *testing.T) {
	logger := NewMockLogger()

	// Create rate limit that's already expired
	duration := "1m"
	rateLimit := &configstoreTables.TableRateLimit{
		ID:                   "rl1",
		TokenMaxLimit:        ptrInt64(10000),
		TokenCurrentUsage:    5000,
		TokenResetDuration:   &duration,
		TokenLastReset:       time.Now().Add(-2 * time.Minute), // Expired
		RequestMaxLimit:      ptrInt64(1000),
		RequestCurrentUsage:  500,
		RequestResetDuration: &duration,
		RequestLastReset:     time.Now().Add(-2 * time.Minute), // Expired
	}

	vk := buildVirtualKeyWithRateLimit("vk1", "sk-bf-test", "Test VK", rateLimit)

	store, err := NewLocalGovernanceStore(context.Background(), logger, nil, &configstore.GovernanceConfig{
		VirtualKeys: []configstoreTables.TableVirtualKey{*vk},
		RateLimits:  []configstoreTables.TableRateLimit{*rateLimit},
	}, nil, nil)
	require.NoError(t, err)

	// Reset expired rate limits
	expiredRateLimits := store.ResetExpiredRateLimitsInMemory(context.Background(), true)
	err = store.ResetExpiredRateLimits(context.Background(), expiredRateLimits)
	assert.NoError(t, err, "Reset should succeed")

	// Retrieve the updated VK to check rate limit changes
	updatedVK, _ := store.GetVirtualKey(context.Background(), "sk-bf-test")
	require.NotNil(t, updatedVK)
	require.NotNil(t, updatedVK.RateLimit)

	assert.Equal(t, int64(0), updatedVK.RateLimit.TokenCurrentUsage, "Token usage should be reset")
	assert.Equal(t, int64(0), updatedVK.RateLimit.RequestCurrentUsage, "Request usage should be reset")
}

// TestGovernanceStore_ResetExpiredBudgets tests budget reset
func TestGovernanceStore_ResetExpiredBudgets(t *testing.T) {
	logger := NewMockLogger()

	// Create budget that's already expired
	budget := &configstoreTables.TableBudget{
		ID:            "budget1",
		MaxLimit:      100.0,
		CurrentUsage:  75.0,
		ResetDuration: "1d",
		LastReset:     time.Now().Add(-48 * time.Hour), // Expired
	}

	vk := buildVirtualKeyWithBudget("vk1", "sk-bf-test", "Test VK", budget)

	store, err := NewLocalGovernanceStore(context.Background(), logger, nil, &configstore.GovernanceConfig{
		VirtualKeys: []configstoreTables.TableVirtualKey{*vk},
		Budgets:     []configstoreTables.TableBudget{*budget},
	}, nil, nil)
	require.NoError(t, err)

	// Reset expired budgets
	expiredBudgets := store.ResetExpiredBudgetsInMemory(context.Background(), true)
	err = store.ResetExpiredBudgets(context.Background(), expiredBudgets)
	assert.NoError(t, err, "Reset should succeed")

	// Retrieve the updated VK to check budget changes
	updatedVK, _ := store.GetVirtualKey(context.Background(), "sk-bf-test")
	require.NotNil(t, updatedVK)
	require.True(t, len(updatedVK.Budgets) > 0, "VK should have budgets")

	assert.Equal(t, 0.0, updatedVK.Budgets[0].CurrentUsage, "Budget usage should be reset")
}

// TestGovernanceStoreResetBudgetAdvancesOverride verifies each existing reset consumes one finite cycle.
func TestGovernanceStoreResetBudgetAdvancesOverride(t *testing.T) {
	store := newStandaloneStore(t)
	finite := buildBudgetWithUsage("finite-override", 100, 75, "1d")
	require.NoError(t, finite.SetOverride(25, configstoreTables.BudgetOverrideModeCycles, 2))
	store.budgets.Store(finite.ID, finite)

	firstReset := finite.LastReset.Add(24 * time.Hour)
	reset, ok := store.ResetBudgetAt(context.Background(), finite.ID, firstReset)
	require.True(t, ok)
	assert.Zero(t, reset.CurrentUsage)
	assert.Equal(t, 1, reset.OverrideCyclesRemaining)
	assert.Equal(t, 125.0, reset.EffectiveMaxLimit())

	secondReset := firstReset.Add(24 * time.Hour)
	reset, ok = store.ResetBudgetAt(context.Background(), finite.ID, secondReset)
	require.True(t, ok)
	assert.False(t, reset.HasActiveOverride())
	assert.Equal(t, 100.0, reset.EffectiveMaxLimit())

	permanent := buildBudgetWithUsage("forever-override", 100, 75, "1d")
	require.NoError(t, permanent.SetOverride(50, configstoreTables.BudgetOverrideModeForever, 0))
	store.budgets.Store(permanent.ID, permanent)
	reset, ok = store.ResetBudgetAt(context.Background(), permanent.ID, permanent.LastReset.Add(24*time.Hour))
	require.True(t, ok)
	assert.True(t, reset.HasActiveOverride())
	assert.Equal(t, 150.0, reset.EffectiveMaxLimit())
}

// TestGovernanceStoreUpsertBudgetConfigRefreshesOverride verifies cache refreshes config without clobbering runtime counters.
func TestGovernanceStoreUpsertBudgetConfigRefreshesOverride(t *testing.T) {
	store := newStandaloneStore(t)
	lastReset := time.Now().Add(-30 * time.Minute)
	live := buildBudgetWithUsage("cache-override", 100, 40, "1h")
	live.LastReset = lastReset
	store.budgets.Store(live.ID, live)

	refreshed := buildBudgetWithUsage(live.ID, 120, 0, "2h")
	require.NoError(t, refreshed.SetOverride(30, configstoreTables.BudgetOverrideModeCycles, 3))
	store.UpsertBudgetConfig(context.Background(), live.ID, refreshed, false)

	got := store.LoadBudget(context.Background(), live.ID)
	require.NotNil(t, got)
	assert.Equal(t, 40.0, got.CurrentUsage)
	assert.True(t, got.LastReset.Equal(lastReset))
	assert.Equal(t, 120.0, got.MaxLimit)
	assert.Equal(t, "2h", got.ResetDuration)
	assert.Equal(t, 30.0, got.OverrideAmount)
	assert.Equal(t, configstoreTables.BudgetOverrideModeCycles, got.OverrideMode)
	assert.Equal(t, 3, got.OverrideCyclesRemaining)
}

// TestGovernanceStoreResetPersistsOverrideLifecycle verifies the existing reset write stores the decremented cycle state.
func TestGovernanceStoreResetPersistsOverrideLifecycle(t *testing.T) {
	ctx := context.Background()
	logger := NewMockLogger()
	configStore, err := configstore.NewConfigStore(ctx, &configstore.Config{
		Enabled: true,
		Type:    configstore.ConfigStoreTypeSQLite,
		Config:  &configstore.SQLiteConfig{Path: t.TempDir() + "/governance.db"},
	}, logger)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, configStore.Close(ctx)) })

	budget := buildBudgetWithUsage("persisted-override", 100, 75, "1d")
	require.NoError(t, budget.SetOverride(25, configstoreTables.BudgetOverrideModeCycles, 2))
	require.NoError(t, configStore.CreateBudget(ctx, budget))

	store, err := NewLocalGovernanceStore(ctx, logger, configStore, nil, nil, nil)
	require.NoError(t, err)
	reset, ok := store.ResetBudgetAt(ctx, budget.ID, budget.LastReset.Add(24*time.Hour))
	require.True(t, ok)
	require.NoError(t, store.ResetExpiredBudgets(ctx, []*configstoreTables.TableBudget{reset}))

	persisted, err := configStore.GetBudget(ctx, budget.ID)
	require.NoError(t, err)
	assert.Zero(t, persisted.CurrentUsage)
	assert.Equal(t, 25.0, persisted.OverrideAmount)
	assert.Equal(t, configstoreTables.BudgetOverrideModeCycles, persisted.OverrideMode)
	assert.Equal(t, 1, persisted.OverrideCyclesRemaining)
}

// TestGovernanceStore_GetAllBudgets tests retrieving all budgets
func TestGovernanceStore_GetAllBudgets(t *testing.T) {
	logger := NewMockLogger()

	budgets := []configstoreTables.TableBudget{
		*buildBudget("budget1", 100.0, "1d"),
		*buildBudget("budget2", 500.0, "1d"),
		*buildBudget("budget3", 1000.0, "1d"),
	}

	store, err := NewLocalGovernanceStore(context.Background(), logger, nil, &configstore.GovernanceConfig{
		Budgets: budgets,
	}, nil, nil)
	require.NoError(t, err)

	allBudgets := store.GetGovernanceData(context.Background()).Budgets
	assert.Equal(t, 3, len(allBudgets), "Should have 3 budgets")
	assert.NotNil(t, allBudgets["budget1"])
	assert.NotNil(t, allBudgets["budget2"])
	assert.NotNil(t, allBudgets["budget3"])
}

// TestGovernanceStore_RateLimitStatus tests rate limit status calculation
func TestGovernanceStore_RateLimitStatus(t *testing.T) {
	logger := NewMockLogger()
	store, err := NewLocalGovernanceStore(context.Background(), logger, nil, &configstore.GovernanceConfig{}, nil, nil)
	require.NoError(t, err)

	// Create a rate limit with 1000 token limit
	limit := int64(1000)
	rateLimitID := "provider:openai:ratelimit"
	rl := &configstoreTables.TableRateLimit{
		ID:                rateLimitID,
		TokenMaxLimit:     &limit,
		TokenCurrentUsage: 500,
	}

	store.rateLimits.Store(rateLimitID, rl)

	// Create a provider config that references the rate limit
	providerConfig := &configstoreTables.TableProvider{
		Name:        "openai",
		RateLimitID: &rateLimitID,
	}
	store.providers.Store("openai", providerConfig)

	// Get status
	status := store.GetBudgetAndRateLimitStatus(emptyCtx(), schemas.ModelProvider("openai"), "", nil, nil, nil)

	assert.NotNil(t, status)
	assert.Equal(t, 50.0, status.RateLimitTokenPercentUsed)

	// Update usage to exhausted state
	rl.TokenCurrentUsage = 1000
	status = store.GetBudgetAndRateLimitStatus(emptyCtx(), schemas.ModelProvider("openai"), "", nil, nil, nil)

	assert.Equal(t, 100.0, status.RateLimitTokenPercentUsed)
}

// Routing can ask for status on a request nothing has resolved access for yet. That is not an error
// and must not panic: the deployment's own limits still apply, and there is simply no holder to add.
func TestGovernanceStore_StatusWithNoResolvedAccess(t *testing.T) {
	logger := NewMockLogger()
	store, err := NewLocalGovernanceStore(context.Background(), logger, nil, &configstore.GovernanceConfig{}, nil, nil)
	require.NoError(t, err)

	limit := int64(1000)
	rateLimitID := "provider:openai:ratelimit"
	store.rateLimits.Store(rateLimitID, &configstoreTables.TableRateLimit{
		ID:                rateLimitID,
		TokenMaxLimit:     &limit,
		TokenCurrentUsage: 500,
	})
	store.providers.Store("openai", &configstoreTables.TableProvider{Name: "openai", RateLimitID: &rateLimitID})

	ctx := emptyCtx()
	require.Nil(t, ctx.Grant().Access(), "nothing resolved on this request")

	var status *BudgetAndRateLimitStatus
	require.NotPanics(t, func() {
		status = store.GetBudgetAndRateLimitStatus(ctx, schemas.ModelProvider("openai"), "gpt-4o", nil, nil, nil)
	})
	require.NotNil(t, status)
	assert.Equal(t, 50.0, status.RateLimitTokenPercentUsed, "the deployment's provider limit applies whoever is asking")
}

// TestGovernanceStore_BudgetStatus tests budget status calculation
func TestGovernanceStore_BudgetStatus(t *testing.T) {
	logger := NewMockLogger()
	store, err := NewLocalGovernanceStore(context.Background(), logger, nil, &configstore.GovernanceConfig{}, nil, nil)
	require.NoError(t, err)

	budgetID := "provider:openai:budget"
	budget := &configstoreTables.TableBudget{
		ID:           budgetID,
		MaxLimit:     100.0,
		CurrentUsage: 60.0,
	}

	store.budgets.Store(budgetID, budget)

	// Create a provider config that references the budget
	providerConfig := &configstoreTables.TableProvider{
		Name:     "openai",
		BudgetID: &budgetID,
	}
	store.providers.Store("openai", providerConfig)

	// Get status
	status := store.GetBudgetAndRateLimitStatus(emptyCtx(), schemas.ModelProvider("openai"), "", nil, nil, nil)

	assert.NotNil(t, status)
	assert.Equal(t, 60.0, status.BudgetPercentUsed)

	// Update usage to exhausted state
	budget.CurrentUsage = 100.0
	status = store.GetBudgetAndRateLimitStatus(emptyCtx(), schemas.ModelProvider("openai"), "", nil, nil, nil)

	assert.Equal(t, 100.0, status.BudgetPercentUsed)
}

// TestGetBudgetAndRateLimitStatus_VKScopedModelConfig tests that a VK-scoped model config
// budget (scope=virtual_key, model="*", provider="openai") is visible to GetBudgetAndRateLimitStatus.
// This is the regression introduced when the provider-governance migration relocated per-VK
// provider budgets from vk.ProviderConfigs into governance_model_configs; the status reader
// was not updated to look in the new location and always returned 0.0%.
func TestGetBudgetAndRateLimitStatus_VKScopedModelConfig(t *testing.T) {
	logger := NewMockLogger()
	vkID := "vk-test-id"
	vkValue := "vk-test-value"
	providerName := "openai"

	// Budget at 120% (exceeded) — mirrors the real bug scenario.
	budget := buildBudgetWithUsage("vk-model-budget", 0.001, 0.0012, "1h")

	// VK-scoped wildcard model config: scope=virtual_key, model="*", provider="openai".
	// This is exactly the shape the provider-governance migration writes.
	mc := buildVKScopedModelConfig("mc-vk-openai", configstoreTables.ModelConfigAllModels, &providerName, vkID, budget, nil)

	vk := buildVirtualKey(vkID, vkValue, "test-vk", true)

	store, err := NewLocalGovernanceStore(context.Background(), logger, nil, &configstore.GovernanceConfig{
		ModelConfigs: []configstoreTables.TableModelConfig{*mc},
		Budgets:      []configstoreTables.TableBudget{*budget},
	}, nil, nil)
	require.NoError(t, err)

	store.virtualKeys.Store(vkValue, vk)

	status := store.GetBudgetAndRateLimitStatus(resolverCtx(store, vkValue), schemas.ModelProvider(providerName), "gpt-5", nil, nil, nil)

	require.NotNil(t, status)
	assert.Greater(t, status.BudgetPercentUsed, 100.0, "VK-scoped model budget at 120%% must be visible to routing status")
}

// TestGetBudgetAndRateLimitStatus_VKScopedModelConfig_NoMatchOtherProvider tests that a
// VK-scoped model config for one provider does not bleed into status for another provider.
func TestGetBudgetAndRateLimitStatus_VKScopedModelConfig_NoMatchOtherProvider(t *testing.T) {
	logger := NewMockLogger()
	vkID := "vk-test-id"
	vkValue := "vk-test-value"
	providerName := "openai"

	budget := buildBudgetWithUsage("vk-model-budget", 0.001, 0.0012, "1h") // exceeded for openai
	mc := buildVKScopedModelConfig("mc-vk-openai", configstoreTables.ModelConfigAllModels, &providerName, vkID, budget, nil)
	vk := buildVirtualKey(vkID, vkValue, "test-vk", true)

	store, err := NewLocalGovernanceStore(context.Background(), logger, nil, &configstore.GovernanceConfig{
		ModelConfigs: []configstoreTables.TableModelConfig{*mc},
		Budgets:      []configstoreTables.TableBudget{*budget},
	}, nil, nil)
	require.NoError(t, err)

	store.virtualKeys.Store(vkValue, vk)

	// Query for anthropic — should not see the openai-scoped budget. resolverCtx resolves real
	// access for the VK so gatherLimits actually reaches the VK-scoped model config; emptyCtx
	// leaves access nil, which short-circuits gatherLimits before it ever consults VK-scoped
	// configs, so the assertion below would pass even if provider isolation were broken.
	status := store.GetBudgetAndRateLimitStatus(resolverCtx(store, vkValue), schemas.ModelProvider("anthropic"), "claude-3-5-sonnet", nil, nil, nil)

	require.NotNil(t, status)
	assert.Equal(t, 0.0, status.BudgetPercentUsed, "openai VK-scoped budget must not appear for anthropic requests")
}

// TestCollectApplicableGovernanceIDs_VKWildcardBudget_NoModel is a regression test for a
// batch accounting bug: a VK created with an unscoped "Budget configuration" (via the
// Create Virtual Key UI) stores the budget as a VK-scoped, all-providers, all-models
// wildcard model config (scope=virtual_key, model="*", provider=nil). Batch-create
// requests may not carry a top-level model, so CollectApplicableGovernanceIDs used to
// gate the entire VK-scoped model-config lookup on model != "" and silently miss this
// budget — the batch settled but the VK budget was never bumped.
func TestCollectApplicableGovernanceIDs_VKWildcardBudget_NoModel(t *testing.T) {
	logger := NewMockLogger()
	vkID := "vk-batches"
	vkValue := "vk-batches-value"

	budget := buildBudgetWithUsage("vk-wildcard-budget", 100.0, 0.0, "1M")
	mc := buildVKScopedModelConfig("mc-vk-wildcard", configstoreTables.ModelConfigAllModels, nil, vkID, budget, nil)
	vk := buildVirtualKey(vkID, vkValue, "batches", true)

	store, err := NewLocalGovernanceStore(context.Background(), logger, nil, &configstore.GovernanceConfig{
		ModelConfigs: []configstoreTables.TableModelConfig{*mc},
		Budgets:      []configstoreTables.TableBudget{*budget},
	}, nil, nil)
	require.NoError(t, err)

	store.virtualKeys.Store(vkValue, vk)

	// Settled the way the funnel settles it: the grant carries the attempt's limits, and the
	// accounted set is read from there.
	ctx := resolverCtx(store, vkValue)
	limits := settleAttemptLimits(ctx, store, schemas.ModelProvider("anthropic"), "")
	require.NotNil(t, limits)
	budgetIDs := limitIDsOf(limits.Budgets())

	assert.Contains(t, budgetIDs, budget.ID, "VK-scoped wildcard budget must be found even when the request carries no model (e.g. batch-create)")
}

// TestGetBudgetAndRateLimitStatus_GlobalModelConfig tests that a global model+provider
// config budget is visible to GetBudgetAndRateLimitStatus.
func TestGetBudgetAndRateLimitStatus_GlobalModelConfig(t *testing.T) {
	logger := NewMockLogger()
	providerName := "openai"

	budget := buildBudgetWithUsage("global-model-budget", 100.0, 75.0, "1h") // 75%
	mc := buildModelConfig("mc-global-openai", "gpt-5", &providerName, budget, nil)

	store, err := NewLocalGovernanceStore(context.Background(), logger, nil, &configstore.GovernanceConfig{
		ModelConfigs: []configstoreTables.TableModelConfig{*mc},
		Budgets:      []configstoreTables.TableBudget{*budget},
	}, nil, nil)
	require.NoError(t, err)

	status := store.GetBudgetAndRateLimitStatus(emptyCtx(), schemas.ModelProvider(providerName), "gpt-5", nil, nil, nil)

	require.NotNil(t, status)
	assert.Equal(t, 75.0, status.BudgetPercentUsed, "global model+provider budget must be visible to routing status")
}

// TestGetTeamNameAndGetCustomerName verifies the display-name accessors the
// enterprise layer uses as the log-stamping fallback when its edge-driven name
// caches miss: known entities return their name, unknown/empty ids return "".
func TestGetTeamNameAndGetCustomerName(t *testing.T) {
	logger := NewMockLogger()
	store, err := NewLocalGovernanceStore(context.Background(), logger, nil, &configstore.GovernanceConfig{}, nil, nil)
	require.NoError(t, err)

	store.CreateTeamInMemory(context.Background(), buildTeam("team-1", "Platform", nil))
	store.CreateCustomerInMemory(context.Background(), buildCustomer("cust-1", "ACME", nil))

	assert.Equal(t, "Platform", store.GetTeamName(context.Background(), "team-1"))
	assert.Equal(t, "ACME", store.GetCustomerName(context.Background(), "cust-1"))

	assert.Empty(t, store.GetTeamName(context.Background(), "unknown"))
	assert.Empty(t, store.GetCustomerName(context.Background(), "unknown"))
	assert.Empty(t, store.GetTeamName(context.Background(), ""))
	assert.Empty(t, store.GetCustomerName(context.Background(), ""))
}

// TestGovernanceStore_Customer_CalendarAligned_CreateInMemory verifies that
// CreateCustomerInMemory stamps IsCalendarAligned on the in-memory budget and
// rate limit so ResetExpiredBudgetsInMemory uses the calendar-aligned reset path.
func TestGovernanceStore_Customer_CalendarAligned_CreateInMemory(t *testing.T) {
	logger := NewMockLogger()
	store, err := NewLocalGovernanceStore(context.Background(), logger, nil, &configstore.GovernanceConfig{}, nil, nil)
	require.NoError(t, err)

	budgetID := "cust-bud-1"
	rlID := "cust-rl-1"
	budget := &configstoreTables.TableBudget{
		ID:            budgetID,
		MaxLimit:      100.0,
		ResetDuration: "1M",
		LastReset:     time.Now(),
	}
	rl := &configstoreTables.TableRateLimit{
		ID:               rlID,
		TokenMaxLimit:    ptrInt64(1000),
		TokenLastReset:   time.Now(),
		RequestLastReset: time.Now(),
	}
	customer := buildCustomer("cust-1", "ACME", budget)
	customer.CalendarAligned = true
	customer.RateLimit = rl
	customer.RateLimitID = &rlID

	store.CreateCustomerInMemory(context.Background(), customer)

	rawBudget, ok := store.budgets.Load(budgetID)
	require.True(t, ok, "budget should be in memory after create")
	storedBudget, ok := rawBudget.(*configstoreTables.TableBudget)
	require.True(t, ok)
	assert.True(t, storedBudget.IsCalendarAligned, "budget.IsCalendarAligned should be true when customer.CalendarAligned=true")

	rawRL, ok := store.rateLimits.Load(rlID)
	require.True(t, ok, "rate limit should be in memory after create")
	storedRL, ok := rawRL.(*configstoreTables.TableRateLimit)
	require.True(t, ok)
	assert.True(t, storedRL.IsCalendarAligned, "rate_limit.IsCalendarAligned should be true when customer.CalendarAligned=true")
}

// TestGovernanceStore_Customer_CalendarAligned_CreateInMemory_False verifies that
// IsCalendarAligned is false when the customer does not have calendar alignment enabled.
func TestGovernanceStore_Customer_CalendarAligned_CreateInMemory_False(t *testing.T) {
	logger := NewMockLogger()
	store, err := NewLocalGovernanceStore(context.Background(), logger, nil, &configstore.GovernanceConfig{}, nil, nil)
	require.NoError(t, err)

	budgetID := "cust-bud-2"
	budget := &configstoreTables.TableBudget{
		ID:            budgetID,
		MaxLimit:      50.0,
		ResetDuration: "1d",
		LastReset:     time.Now(),
	}
	customer := buildCustomer("cust-2", "Globex", budget)
	customer.CalendarAligned = false

	store.CreateCustomerInMemory(context.Background(), customer)

	rawBudget, ok := store.budgets.Load(budgetID)
	require.True(t, ok)
	storedBudget, ok := rawBudget.(*configstoreTables.TableBudget)
	require.True(t, ok)
	assert.False(t, storedBudget.IsCalendarAligned, "budget.IsCalendarAligned should be false when customer.CalendarAligned=false")
}

// TestGovernanceStore_Customer_CalendarAligned_UpdateInMemory verifies that
// UpdateCustomerInMemory re-stamps IsCalendarAligned on the budget and rate limit
// so an in-flight toggle (false→true) takes effect immediately in memory.
func TestGovernanceStore_Customer_CalendarAligned_UpdateInMemory(t *testing.T) {
	logger := NewMockLogger()

	budgetID := "cust-bud-3"
	rlID := "cust-rl-3"
	budget := &configstoreTables.TableBudget{
		ID:            budgetID,
		MaxLimit:      200.0,
		ResetDuration: "1M",
		LastReset:     time.Now(),
	}
	rl := &configstoreTables.TableRateLimit{
		ID:               rlID,
		TokenMaxLimit:    ptrInt64(500),
		TokenLastReset:   time.Now(),
		RequestLastReset: time.Now(),
	}
	customer := buildCustomer("cust-3", "Initech", budget)
	customer.CalendarAligned = false
	customer.RateLimit = rl
	customer.RateLimitID = &rlID

	store, err := NewLocalGovernanceStore(context.Background(), logger, nil, &configstore.GovernanceConfig{
		Customers: []configstoreTables.TableCustomer{*customer},
		Budgets:   []configstoreTables.TableBudget{*budget},
	}, nil, nil)
	require.NoError(t, err)

	// Budget and rate limit should start as non-calendar-aligned
	rawBudget, _ := store.budgets.Load(budgetID)
	assert.False(t, rawBudget.(*configstoreTables.TableBudget).IsCalendarAligned)

	// Toggle calendar_aligned to true and update in memory
	customer.CalendarAligned = true
	store.UpdateCustomerInMemory(context.Background(), customer, nil)

	rawBudget, ok := store.budgets.Load(budgetID)
	require.True(t, ok)
	assert.True(t, rawBudget.(*configstoreTables.TableBudget).IsCalendarAligned, "budget.IsCalendarAligned should be true after update with CalendarAligned=true")

	rawRL, ok := store.rateLimits.Load(rlID)
	require.True(t, ok)
	assert.True(t, rawRL.(*configstoreTables.TableRateLimit).IsCalendarAligned, "rate_limit.IsCalendarAligned should be true after update with CalendarAligned=true")
}

// Utility functions for tests
func ptrInt64(i int64) *int64 {
	return &i
}

// A downstream consumer's (e.g. an access profile's) per-model budgets materialise
// as virtual-key-scoped model configs naming one model and provider. A batch create
// carries no top-level model, so the in-flight collection matches only the wildcard
// tiers and those per-model budgets are invisible to it — which is why batch spend
// never reached them. Settlement knows the models and asks for them by name.
func TestCollectModelScopedGovernanceIDs_FindsExactModelConfigMissedAtCreateTime(t *testing.T) {
	logger := NewMockLogger()
	ctx := context.Background()
	providerName := "openai"
	vkID := "vk-alice"

	perModel := buildBudgetWithUsage("ap-model-budget", 100.0, 0.0, "1M")
	perModelMC := buildModelConfig("mc-vk-gpt5", "gpt-5", &providerName, perModel, nil)
	perModelMC.Scope = configstoreTables.ModelConfigScopeVirtualKey
	perModelMC.ScopeID = &vkID

	wildcard := buildBudgetWithUsage("ap-wildcard-budget", 100.0, 0.0, "1M")
	wildcardMC := buildModelConfig("mc-vk-all", configstoreTables.ModelConfigAllModels, &providerName, wildcard, nil)
	wildcardMC.Scope = configstoreTables.ModelConfigScopeVirtualKey
	wildcardMC.ScopeID = &vkID

	store, err := NewLocalGovernanceStore(ctx, logger, nil, &configstore.GovernanceConfig{
		ModelConfigs: []configstoreTables.TableModelConfig{*perModelMC, *wildcardMC},
		Budgets:      []configstoreTables.TableBudget{*perModel, *wildcard},
	}, nil, nil)
	require.NoError(t, err)

	// What settlement sees: the model is known, so the per-model budget is reachable.
	atSettlement, _ := store.CollectModelScopedGovernanceIDs(ctx, vkID, "", schemas.ModelProvider(providerName), "gpt-5")
	assert.Contains(t, atSettlement, perModel.ID)
	// The wildcard is returned too and overlaps the in-flight set by design; callers
	// subtract what they already charged rather than relying on it being absent.
	assert.Contains(t, atSettlement, wildcard.ID)

	// A model with no config of its own still finds the wildcard and nothing else.
	otherModel, _ := store.CollectModelScopedGovernanceIDs(ctx, vkID, "", schemas.ModelProvider(providerName), "gpt-4o")
	assert.NotContains(t, otherModel, perModel.ID)
	assert.Contains(t, otherModel, wildcard.ID)

	// Scope isolation: another virtual key's id must not reach these configs.
	otherVK, _ := store.CollectModelScopedGovernanceIDs(ctx, "vk-bob", "", schemas.ModelProvider(providerName), "gpt-5")
	assert.Empty(t, otherVK)
}

// What a request is billed to and what is recorded on its log row are the limits settled on its
// grant, and nothing else. Both halves matter: a limit left out loses its usage when the node
// ghosts, and one that nothing debits invents usage on replay.
func TestSettledLimitsAreWhatIsAccounted(t *testing.T) {
	logger := NewMockLogger()

	vkBudget := buildBudget("b-vk", 1000, "1d")
	teamBudget := buildBudget("b-team", 1000, "1d")
	customerBudget := buildBudget("b-customer", 1000, "1d")
	providerBudget := buildBudget("b-provider", 1000, "1d")
	modelBudget := buildBudget("b-model", 1000, "1d")

	customer := buildCustomer("customer1", "Customer 1", customerBudget)
	team := buildTeam("team1", "Team 1", teamBudget)
	team.CustomerID = &customer.ID
	team.Customer = customer

	vk := buildVirtualKeyWithBudget("vk1", "sk-bf-collect", "Collecting VK", vkBudget)
	vk.TeamID = &team.ID
	vk.Team = team
	vk.ProviderConfigs = []configstoreTables.TableVirtualKeyProviderConfig{
		buildProviderConfig("openai", []string{"*"}),
	}

	store, err := NewLocalGovernanceStore(context.Background(), logger, nil, &configstore.GovernanceConfig{
		VirtualKeys:  []configstoreTables.TableVirtualKey{*vk},
		Teams:        []configstoreTables.TableTeam{*team},
		Customers:    []configstoreTables.TableCustomer{*customer},
		Providers:    []configstoreTables.TableProvider{*buildProviderWithGovernance("openai", providerBudget, nil)},
		ModelConfigs: []configstoreTables.TableModelConfig{*buildModelConfig("mc1", "gpt-4o", nil, modelBudget, nil)},
		Budgets: []configstoreTables.TableBudget{
			*vkBudget, *teamBudget, *customerBudget, *providerBudget, *modelBudget,
		},
	}, nil, nil)
	require.NoError(t, err)

	// Settling the limits on the grant is what the funnel does before any check runs; everything
	// afterwards reads them from there rather than working out a second answer.
	settle := func(t *testing.T, provider schemas.ModelProvider, model string) schemas.Limits {
		t.Helper()
		limits := settleAttemptLimits(resolverCtx(store, "sk-bf-collect"), store, provider, model)
		require.NotNil(t, limits)
		return limits
	}

	t.Run("every limit the access answers to, and the attempt's own", func(t *testing.T) {
		budgetIDs := limitIDsOf(settle(t, schemas.OpenAI, "gpt-4o").Budgets())

		assert.ElementsMatch(t,
			[]string{"b-provider", "b-model", "b-vk", "b-team", "b-customer"}, budgetIDs,
			"the holder chain, plus the provider and model config this attempt draws on")
	})

	t.Run("dropping what the holder funds keeps what the deployment does", func(t *testing.T) {
		// What a request whose holder is deliberately not being counted is billed. The provider and
		// the model config are owed whatever granted the request, so they stay.
		budgets := grant.LimitsFrom(settle(t, schemas.OpenAI, "gpt-4o").Budgets(), untrackedHolderKinds...)

		assert.ElementsMatch(t, []string{"b-provider", "b-model"}, limitIDsOf(budgets))
	})

	t.Run("a limit reached twice is accounted once", func(t *testing.T) {
		// The same budget row can cover a request by more than one route. Billing it twice would
		// charge one budget twice and have reconciliation replay its usage twice.
		budgetIDs := limitIDsOf(settle(t, schemas.OpenAI, "gpt-4o").Budgets())

		seen := map[string]int{}
		for _, id := range budgetIDs {
			seen[id]++
		}
		for id, count := range seen {
			assert.Equal(t, 1, count, "budget %s accounted more than once", id)
		}
	})

	t.Run("an attempt with no model still answers to its provider", func(t *testing.T) {
		// Tool execution and other modelless attempts still spend against the provider.
		budgetIDs := limitIDsOf(settle(t, schemas.OpenAI, "").Budgets())

		assert.Contains(t, budgetIDs, "b-provider")
		assert.NotContains(t, budgetIDs, "b-model", "no model means no model config applies")
	})
}

// Narrowing is what turns "every limit this request might answer to" into the one set it does, and it
// happens once the provider and model are settled. Everything after it (the checks, the co-payers
// named for the log, the usage charged) reads that set, so what lands here is what gets enforced.
func TestResolveLimits(t *testing.T) {
	logger := NewMockLogger()

	keyBudget := buildBudget("b-key", 1000, "1d")
	openaiBudget := buildBudget("b-key-openai", 1000, "1d")
	bedrockBudget := buildBudget("b-key-bedrock", 1000, "1d")
	teamBudget := buildBudget("b-team", 1000, "1d")
	providerBudget := buildBudget("b-provider", 1000, "1d")
	modelBudget := buildBudget("b-model", 1000, "1d")

	team := buildTeam("team1", "Team 1", teamBudget)
	vk := buildVirtualKeyWithBudget("vk1", "sk-bf-resolve", "Resolving VK", keyBudget)
	vk.TeamID = &team.ID
	vk.Team = team
	vk.ProviderConfigs = []configstoreTables.TableVirtualKeyProviderConfig{
		buildProviderConfigWithBudgets("openai", []string{"*"}, []configstoreTables.TableBudget{*openaiBudget}),
		buildProviderConfigWithBudgets("bedrock", []string{"*"}, []configstoreTables.TableBudget{*bedrockBudget}),
	}

	store, err := NewLocalGovernanceStore(context.Background(), logger, nil, &configstore.GovernanceConfig{
		VirtualKeys:  []configstoreTables.TableVirtualKey{*vk},
		Teams:        []configstoreTables.TableTeam{*team},
		Providers:    []configstoreTables.TableProvider{*buildProviderWithGovernance("openai", providerBudget, nil)},
		ModelConfigs: []configstoreTables.TableModelConfig{*buildModelConfig("mc1", "gpt-4o", nil, modelBudget, nil)},
		Budgets: []configstoreTables.TableBudget{
			*keyBudget, *openaiBudget, *bedrockBudget, *teamBudget, *providerBudget, *modelBudget,
		},
	}, nil, nil)
	require.NoError(t, err)

	t.Run("before it runs, only what tells one provider from another is known", func(t *testing.T) {
		// What load balancing needs and all it needs: each config's own limits, per provider, read
		// from the store by the permit's identity. Nothing that answers the same for every provider,
		// because that cannot help it choose. And nothing is settled on the grant yet, which is not
		// the same as nothing applying.
		ctx := resolverCtx(store, "sk-bf-resolve")
		access := ctx.Grant().Access()
		require.NotNil(t, access)
		require.Len(t, access.Bases(), 1)

		openaiBudgets, _ := store.PermitProviderLimits(ctx, access.Bases()[0], schemas.OpenAI)
		bedrockBudgets, _ := store.PermitProviderLimits(ctx, access.Bases()[0], schemas.Bedrock)
		assert.Equal(t, []string{"b-key-openai"}, limitIDsOf(openaiBudgets))
		assert.Equal(t, []string{"b-key-bedrock"}, limitIDsOf(bedrockBudgets))
		assert.Nil(t, ctx.Grant().Limits(), "nothing is settled yet, which is not the same as nothing applying")
	})

	t.Run("after it runs, the grant carries exactly what this pair answers to", func(t *testing.T) {
		ctx := resolverCtx(store, "sk-bf-resolve")

		settled := settleAttemptLimits(ctx, store, schemas.OpenAI, "gpt-4o")

		require.NotNil(t, settled)
		assert.ElementsMatch(t,
			[]string{"b-provider", "b-model", "b-key", "b-key-openai", "b-team"},
			limitIDsOf(settled.Budgets()))
		assert.NotContains(t, limitIDsOf(settled.Budgets()), "b-key-bedrock",
			"a provider this request is not using is not funding it")
	})

	t.Run("the settled limits are what everything downstream reads", func(t *testing.T) {
		ctx := resolverCtx(store, "sk-bf-resolve")

		settled := settleAttemptLimits(ctx, store, schemas.OpenAI, "gpt-4o")

		assert.Same(t, settled, ctx.Grant().Limits(),
			"recorded, or the check and the charge would each resolve their own")
	})

	t.Run("the next attempt replaces them whole", func(t *testing.T) {
		// A request that fails over changes its provider, not its caller: the access stays, and the
		// limits are settled again for the pair the new attempt uses.
		ctx := resolverCtx(store, "sk-bf-resolve")
		access := ctx.Grant().Access()

		first := settleAttemptLimits(ctx, store, schemas.OpenAI, "gpt-4o")
		second := settleAttemptLimits(ctx, store, schemas.Bedrock, "claude-sonnet-4")

		assert.Same(t, access, ctx.Grant().Access(), "what the request may reach is unchanged")
		assert.NotSame(t, first, second)
		assert.Same(t, second, ctx.Grant().Limits())
		assert.Contains(t, limitIDsOf(second.Budgets()), "b-key-bedrock")
		assert.NotContains(t, limitIDsOf(second.Budgets()), "b-key-openai")
	})

	t.Run("a request carrying no access still answers to the deployment", func(t *testing.T) {
		// Nothing granted it anything, so no holder pays for it; the deployment's own limits bind it
		// all the same, and they are settled on its grant like anyone else's.
		ctx := emptyCtx()

		settled := settleAttemptLimits(ctx, store, schemas.OpenAI, "gpt-4o")

		require.NotNil(t, settled)
		assert.ElementsMatch(t, []string{"b-provider", "b-model"}, limitIDsOf(settled.Budgets()))
		assert.Nil(t, ctx.Grant().Access(), "nothing resolved is not access permitting nothing")
	})

	t.Run("a context carrying no grant has nowhere to settle them", func(t *testing.T) {
		// The transport installs a grant on every request; a context without one is a wiring fault,
		// and nothing here papers over it.
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

		assert.Nil(t, settleAttemptLimits(ctx, store, schemas.OpenAI, "gpt-4o"))
		assert.Nil(t, ctx.Grant())
	})

	t.Run("a modelless attempt still answers to its provider", func(t *testing.T) {
		ctx := resolverCtx(store, "sk-bf-resolve")

		settled := settleAttemptLimits(ctx, store, schemas.OpenAI, "")

		ids := limitIDsOf(settled.Budgets())
		assert.Contains(t, ids, "b-provider")
		assert.NotContains(t, ids, "b-model", "no model means no model config applies")
	})
}

// Routing asks for this before a request's limits have been settled onto its grant, so the status cannot
// read the settled set: gatherLimits assembles from the store and the access each time. Every source a
// request can answer to has to be reachable that way, or routing prefers a provider that is out of money.
//
// Each case loads exactly one source at 40% and asserts the status reports 40: a source that is not
// reached reports 0, so this fails for whichever one is missed rather than only for the total.
func TestGetBudgetAndRateLimitStatusReachesEverySource(t *testing.T) {
	const vkValue = "sk-bf-status"

	newStore := func(t *testing.T, build func(vk *configstoreTables.TableVirtualKey, cfg *configstore.GovernanceConfig)) *LocalGovernanceStore {
		t.Helper()
		vk := buildVirtualKey("vk1", vkValue, "Status VK", true)
		vk.ProviderConfigs = []configstoreTables.TableVirtualKeyProviderConfig{
			buildProviderConfig("openai", []string{"*"}),
		}
		cfg := &configstore.GovernanceConfig{}
		build(vk, cfg)
		cfg.VirtualKeys = []configstoreTables.TableVirtualKey{*vk}
		store, err := NewLocalGovernanceStore(context.Background(), NewMockLogger(), nil, cfg, nil, nil)
		require.NoError(t, err)
		return store
	}

	// 40 used of 100, distinct from 0 so a source that is never reached is visible.
	fortyPercent := func(id string) *configstoreTables.TableBudget {
		return buildBudgetWithUsage(id, 100.0, 40.0, "1d")
	}

	cases := []struct {
		name  string
		build func(vk *configstoreTables.TableVirtualKey, cfg *configstore.GovernanceConfig)
	}{
		{
			name: "the deployment's own provider budget",
			build: func(_ *configstoreTables.TableVirtualKey, cfg *configstore.GovernanceConfig) {
				budget := fortyPercent("b-provider")
				cfg.Providers = []configstoreTables.TableProvider{*buildProviderWithGovernance("openai", budget, nil)}
				cfg.Budgets = append(cfg.Budgets, *budget)
			},
		},
		{
			name: "a global model config",
			build: func(_ *configstoreTables.TableVirtualKey, cfg *configstore.GovernanceConfig) {
				budget := fortyPercent("b-model")
				cfg.ModelConfigs = []configstoreTables.TableModelConfig{*buildModelConfig("mc1", "gpt-4o", nil, budget, nil)}
				cfg.Budgets = append(cfg.Budgets, *budget)
			},
		},
		{
			name: "a model config the key scoped to itself",
			build: func(vk *configstoreTables.TableVirtualKey, cfg *configstore.GovernanceConfig) {
				budget := fortyPercent("b-vk-model")
				cfg.ModelConfigs = []configstoreTables.TableModelConfig{
					*buildVKScopedModelConfig("mc-vk", "gpt-4o", nil, vk.ID, budget, nil),
				}
				cfg.Budgets = append(cfg.Budgets, *budget)
			},
		},
		{
			name: "the key's own budget",
			build: func(vk *configstoreTables.TableVirtualKey, cfg *configstore.GovernanceConfig) {
				budget := fortyPercent("b-key")
				vk.Budgets = []configstoreTables.TableBudget{*budget}
				cfg.Budgets = append(cfg.Budgets, *budget)
			},
		},
		{
			name: "the key's provider config",
			build: func(vk *configstoreTables.TableVirtualKey, cfg *configstore.GovernanceConfig) {
				budget := fortyPercent("b-key-openai")
				vk.ProviderConfigs = []configstoreTables.TableVirtualKeyProviderConfig{
					buildProviderConfigWithBudgets("openai", []string{"*"}, []configstoreTables.TableBudget{*budget}),
				}
				cfg.Budgets = append(cfg.Budgets, *budget)
			},
		},
		{
			name: "the team the key belongs to",
			build: func(vk *configstoreTables.TableVirtualKey, cfg *configstore.GovernanceConfig) {
				budget := fortyPercent("b-team")
				team := buildTeam("team1", "Team 1", budget)
				vk.TeamID = &team.ID
				vk.Team = team
				cfg.Teams = []configstoreTables.TableTeam{*team}
				cfg.Budgets = append(cfg.Budgets, *budget)
			},
		},
		{
			name: "the customer above that team",
			build: func(vk *configstoreTables.TableVirtualKey, cfg *configstore.GovernanceConfig) {
				budget := fortyPercent("b-customer")
				customer := buildCustomer("cust1", "Customer 1", budget)
				team := buildTeam("team1", "Team 1", nil)
				team.CustomerID = &customer.ID
				team.Customer = customer
				vk.TeamID = &team.ID
				vk.Team = team
				cfg.Teams = []configstoreTables.TableTeam{*team}
				cfg.Customers = []configstoreTables.TableCustomer{*customer}
				cfg.Budgets = append(cfg.Budgets, *budget)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := newStore(t, tc.build)

			status := store.GetBudgetAndRateLimitStatus(resolverCtx(store, vkValue), schemas.OpenAI, "gpt-4o", nil, nil, nil)

			require.NotNil(t, status)
			assert.Equal(t, 40.0, status.BudgetPercentUsed,
				"this source is not reached, so routing would prefer a provider that is out of money")
		})
	}

	t.Run("the tightest constraint is what routing sees", func(t *testing.T) {
		// Not a sum and not the last one read: a request is refused by whichever limit is closest to its
		// cap, so that is the number a rule preferring a provider with room has to be given.
		store := newStore(t, func(vk *configstoreTables.TableVirtualKey, cfg *configstore.GovernanceConfig) {
			loose := buildBudgetWithUsage("b-provider", 100.0, 10.0, "1d")
			tight := buildBudgetWithUsage("b-key", 100.0, 90.0, "1d")
			cfg.Providers = []configstoreTables.TableProvider{*buildProviderWithGovernance("openai", loose, nil)}
			vk.Budgets = []configstoreTables.TableBudget{*tight}
			cfg.Budgets = append(cfg.Budgets, *loose, *tight)
		})

		status := store.GetBudgetAndRateLimitStatus(resolverCtx(store, vkValue), schemas.OpenAI, "gpt-4o", nil, nil, nil)

		assert.Equal(t, 90.0, status.BudgetPercentUsed)
	})
}

// TestModelConfigScopesForIgnoresExtraScopedIDsResolvers pins #6724's contract: one permit selects
// exactly one scope, and registered resolvers are not folded in here. Callers wanting an extra
// scope enforced ask for it by name via ScopedModelLimits / ProviderScopedModelLimitsInScope.
func TestModelConfigScopesForIgnoresExtraScopedIDsResolvers(t *testing.T) {
	extraScopedIDsResolversMu.Lock()
	saved := extraScopedIDsResolvers
	extraScopedIDsResolvers = nil
	extraScopedIDsResolversMu.Unlock()
	t.Cleanup(func() {
		extraScopedIDsResolversMu.Lock()
		extraScopedIDsResolvers = saved
		extraScopedIDsResolversMu.Unlock()
	})

	RegisterExtraScopedIDsResolver(func(_ context.Context, _, _ string) []ScopedID {
		return []ScopedID{
			{Scope: "batch_only", ScopeID: "b-1"}, // Kind deliberately empty
			{Scope: "with_kind", ScopeID: "w-1", Kind: grant.LimitHolderModelConfig},
		}
	})

	scopes := modelConfigScopesFor(nil)

	require.Len(t, scopes, 1, "a nil permit selects the deployment's global scope and nothing else")
	assert.Equal(t, configstoreTables.ModelConfigScopeGlobal, scopes[0].name)
	assert.Equal(t, grant.LimitHolderModelConfig, scopes[0].kind)
	for _, s := range scopes {
		assert.NotEqual(t, "batch_only", s.name, "a resolver-supplied scope must not reach request-time enforcement here")
		assert.NotEqual(t, "with_kind", s.name, "a resolver-supplied scope must not reach request-time enforcement here")
	}
}

// With no guard registered - every OSS build - nothing is governed and nothing is refused, whatever
// is asked about.
func TestLegacyLimitsGovernedByAnswersNothingWhenUnregistered(t *testing.T) {
	governedBy, err := LegacyLimitsGovernedBy(context.Background(), nil, LegacyLimitHolderTeam, "team-1")
	require.NoError(t, err)
	assert.Empty(t, governedBy)
}

// A registered guard is asked about the entity in hand, and its answer - a name, nothing, or a
// failure - is what callers act on.
func TestLegacyLimitsGovernedByUsesTheRegisteredGuard(t *testing.T) {
	t.Cleanup(func() { RegisterLegacyLimitGuard(nil) })

	var askedKind, askedID string
	RegisterLegacyLimitGuard(func(_ context.Context, _ *gorm.DB, holderKind, holderID string) (string, error) {
		askedKind, askedID = holderKind, holderID
		if holderID == "customer-governed" {
			return "platform-access", nil
		}
		if holderID == "customer-unknowable" {
			return "", errors.New("database unavailable")
		}
		return "", nil
	})

	governedBy, err := LegacyLimitsGovernedBy(context.Background(), nil, LegacyLimitHolderCustomer, "customer-governed")
	require.NoError(t, err)
	assert.Equal(t, "platform-access", governedBy)
	assert.Equal(t, LegacyLimitHolderCustomer, askedKind)
	assert.Equal(t, "customer-governed", askedID)

	governedBy, err = LegacyLimitsGovernedBy(context.Background(), nil, LegacyLimitHolderTeam, "team-free")
	require.NoError(t, err)
	assert.Empty(t, governedBy, "an entity nothing governs keeps its own budgets")

	_, err = LegacyLimitsGovernedBy(context.Background(), nil, LegacyLimitHolderCustomer, "customer-unknowable")
	require.Error(t, err, "an unanswerable question is an error, not a silent yes")

	// An empty id is nobody: the guard is not asked, so a caller with no owner in hand writes as usual.
	askedID = ""
	governedBy, err = LegacyLimitsGovernedBy(context.Background(), nil, LegacyLimitHolderTeam, "")
	require.NoError(t, err)
	assert.Empty(t, governedBy)
	assert.Empty(t, askedID, "the guard must not be asked about an entity with no id")
}

// With a transaction the guard reads through it, so it sees rows the caller wrote, and a guard whose
// query fails on Postgres returns its error without aborting the caller's transaction.
func TestLegacyLimitsGovernedByRunsTheGuardInsideTheCallersTransaction(t *testing.T) {
	db := openDumpGuardPostgres(t)
	t.Cleanup(func() { RegisterLegacyLimitGuard(nil) })
	ctx := context.Background()
	tx := db.Begin()
	require.NoError(t, tx.Error)
	defer tx.Rollback()
	require.NoError(t, tx.Create(buildRateLimitWithUsage("rl-in-tx", 1_000, 0, 10, 0)).Error)

	RegisterLegacyLimitGuard(func(ctx context.Context, tx *gorm.DB, _, holderID string) (string, error) {
		if holderID == "broken" {
			return "", tx.WithContext(ctx).Exec("SELECT * FROM no_such_table").Error
		}
		var n int64
		if err := tx.WithContext(ctx).Table("governance_rate_limits").Where("id = ?", "rl-in-tx").Count(&n).Error; err != nil {
			return "", err
		}
		if n == 1 {
			return "profile-sees-tx", nil
		}
		return "", nil
	})

	governedBy, err := LegacyLimitsGovernedBy(ctx, tx, LegacyLimitHolderTeam, "team-1")
	require.NoError(t, err)
	assert.Equal(t, "profile-sees-tx", governedBy, "the guard did not read through the caller's transaction")

	_, err = LegacyLimitsGovernedBy(ctx, tx, LegacyLimitHolderTeam, "broken")
	require.Error(t, err)
	var n int64
	require.NoError(t, tx.Table("governance_rate_limits").Count(&n).Error, "the failed guard aborted the caller's transaction")
	assert.Equal(t, int64(1), n)
}

// modelKeyStore builds a store over the given model configs with the offline pricing catalog, so
// base-model aliasing ("gpt-4o-2024-08-06" is a "gpt-4o") is live the way it is in a deployment.
func modelKeyStore(t *testing.T, mcs ...*configstoreTables.TableModelConfig) *LocalGovernanceStore {
	t.Helper()
	cfg := &configstore.GovernanceConfig{}
	for _, mc := range mcs {
		cfg.ModelConfigs = append(cfg.ModelConfigs, *mc)
		cfg.Budgets = append(cfg.Budgets, mc.Budgets...)
	}
	store, err := NewLocalGovernanceStore(context.Background(), NewMockLogger(), nil, cfg, newOfflinePricingCatalog(t), nil)
	require.NoError(t, err)
	return store
}

// Every spelling of a model the gateway accepts lands on the same provider-scoped (model, provider)
// limit: a budget on (gpt-4o, openai) governs the dated alias, the prefixed form, the re-cased form
// and the padded form alike. A sibling model and another provider stay out of it.
func TestGovernanceStore_ProviderScopedModelLimitMatchesEverySpelling(t *testing.T) {
	ctx := context.Background()
	providerName := "openai"
	exhausted := buildBudgetWithUsage("b-gpt4o-openai", 100.0, 100.0, "1d")
	store := modelKeyStore(t, buildModelConfig("mc-gpt4o-openai", "gpt-4o", &providerName, exhausted, nil))

	for _, model := range []string{
		"gpt-4o",
		"openai/gpt-4o",
		"GPT-4O",
		" gpt-4o ",
		"gpt-4o-2024-08-06",
		"openai/GPT-4o-2024-08-06 ",
	} {
		t.Run(model, func(t *testing.T) {
			_, err := checkDeploymentBudgets(store, ctx, schemas.OpenAI, model, nil)
			require.Error(t, err, "request for %q must be governed by the (gpt-4o, openai) budget", model)
			assert.Contains(t, err.Error(), "budget exceeded")
		})
	}

	for _, model := range []string{"gpt-4o-mini", "gpt-4o-mini-2024-07-18", "gpt-4"} {
		_, err := checkDeploymentBudgets(store, ctx, schemas.OpenAI, model, nil)
		assert.NoError(t, err, "sibling %q must not be charged to the gpt-4o budget", model)
	}
	_, err := checkDeploymentBudgets(store, ctx, schemas.Anthropic, "gpt-4o-2024-08-06", nil)
	assert.NoError(t, err, "another provider must not be governed by the openai-scoped budget")
}

// The spelling an operator stores a provider-scoped config under is canonicalised the same way a
// request is, on both the load path and the in-memory create/update path, so existing rows keep
// matching without a migration.
func TestGovernanceStore_ProviderScopedModelConfigStoredUnderCanonicalKey(t *testing.T) {
	ctx := context.Background()
	providerName := "openai"
	for _, stored := range []string{"gpt-4o", "openai/gpt-4o", "GPT-4O", " gpt-4o "} {
		t.Run("loaded:"+stored, func(t *testing.T) {
			exhausted := buildBudgetWithUsage("b-"+stored, 100.0, 100.0, "1d")
			store := modelKeyStore(t, buildModelConfig("mc-"+stored, stored, &providerName, exhausted, nil))
			_, err := checkDeploymentBudgets(store, ctx, schemas.OpenAI, "gpt-4o-2024-08-06", nil)
			require.Error(t, err, "config stored as %q must govern gpt-4o-2024-08-06", stored)
		})
		t.Run("created:"+stored, func(t *testing.T) {
			store := modelKeyStore(t)
			exhausted := buildBudgetWithUsage("b-"+stored, 100.0, 100.0, "1d")
			store.UpdateModelConfigInMemory(ctx, buildModelConfig("mc-"+stored, stored, &providerName, exhausted, nil))
			_, err := checkDeploymentBudgets(store, ctx, schemas.OpenAI, "gpt-4o-2024-08-06", nil)
			require.Error(t, err, "config created as %q must govern gpt-4o-2024-08-06", stored)
		})
	}
}

// Renaming or re-scoping a config in memory must leave no entry behind under its previous key:
// a request for the old model would otherwise keep consuming the moved config's budget.
func TestGovernanceStore_UpdateModelConfigInMemoryEvictsPreviousKey(t *testing.T) {
	ctx := context.Background()
	openai := "openai"
	exhausted := buildBudgetWithUsage("b-moved", 100.0, 100.0, "1d")
	store := modelKeyStore(t, buildModelConfig("mc-moved", "gpt-4o", &openai, exhausted, nil))
	_, err := checkDeploymentBudgets(store, ctx, schemas.OpenAI, "gpt-4o", nil)
	require.Error(t, err, "precondition: the config governs gpt-4o before the rename")

	moved := buildModelConfig("mc-moved", "gpt-4o-mini", &openai, exhausted, nil)
	store.UpdateModelConfigInMemory(ctx, moved)

	_, err = checkDeploymentBudgets(store, ctx, schemas.OpenAI, "gpt-4o-mini", nil)
	require.Error(t, err, "the renamed config must govern gpt-4o-mini")
	_, err = checkDeploymentBudgets(store, ctx, schemas.OpenAI, "gpt-4o", nil)
	require.NoError(t, err, "the previous key must no longer resolve to the moved config")

	azure := "azure"
	store.UpdateModelConfigInMemory(ctx, buildModelConfig("mc-moved", "gpt-4o-mini", &azure, exhausted, nil))
	_, err = checkDeploymentBudgets(store, ctx, schemas.OpenAI, "gpt-4o-mini", nil)
	require.NoError(t, err, "re-scoping to another provider must evict the openai entry")
	_, err = checkDeploymentBudgets(store, ctx, schemas.Azure, "gpt-4o-mini", nil)
	require.Error(t, err, "the re-scoped config must govern azure")
}

// A provider-less config keeps matching the same set of spellings it did before, now with the
// prefixed and re-cased forms included.
func TestGovernanceStore_ProviderlessModelLimitMatchesEverySpelling(t *testing.T) {
	ctx := context.Background()
	exhausted := buildBudgetWithUsage("b-gpt4o-any", 100.0, 100.0, "1d")
	store := modelKeyStore(t, buildModelConfig("mc-gpt4o-any", "gpt-4o", nil, exhausted, nil))

	for _, model := range []string{"gpt-4o", "openai/gpt-4o", "GPT-4O", "gpt-4o-2024-08-06"} {
		for _, provider := range []schemas.ModelProvider{schemas.OpenAI, schemas.Azure} {
			_, err := checkDeploymentBudgets(store, ctx, provider, model, nil)
			require.Error(t, err, "%q on %s must be governed by the provider-less gpt-4o budget", model, provider)
		}
	}
	_, err := checkDeploymentBudgets(store, ctx, schemas.OpenAI, "gpt-4o-mini", nil)
	assert.NoError(t, err)
}

// collectModelConfigsFor returns every applicable config most specific first: the exact pair, the
// base-model pair, the exact model on any provider, the base model on any provider, then the two
// wildcards. A request never satisfies a looser bucket while a tighter one exists for it.
func TestGovernanceStore_CollectModelConfigsForPrecedence(t *testing.T) {
	ctx := context.Background()
	providerName := "openai"
	mk := func(id, model string, provider *string) *configstoreTables.TableModelConfig {
		return buildModelConfig(id, model, provider, buildBudget("b-"+id, 100.0, "1d"), nil)
	}
	store := modelKeyStore(t,
		mk("exact-pair", "gpt-4o-2024-08-06", &providerName),
		mk("base-pair", "gpt-4o", &providerName),
		mk("exact-any", "gpt-4o-2024-08-06", nil),
		mk("base-any", "gpt-4o", nil),
		mk("all-openai", configstoreTables.ModelConfigAllModels, &providerName),
		mk("all-any", configstoreTables.ModelConfigAllModels, nil),
	)
	ids := func(mcs []*configstoreTables.TableModelConfig) []string {
		out := make([]string, 0, len(mcs))
		for _, mc := range mcs {
			out = append(out, mc.ID)
		}
		return out
	}
	global := configstoreTables.ModelConfigScopeGlobal

	// The dated alias on openai reaches every tier. "exact-any" shares its key with "base-any"
	// (provider-less configs collapse to the base model), so whichever was indexed last answers.
	got := ids(store.collectModelConfigsFor(ctx, global, "", "openai/GPT-4o-2024-08-06", &providerName, nil))
	require.Len(t, got, 5)
	assert.Equal(t, []string{"exact-pair", "base-pair"}, got[:2])
	assert.Contains(t, []string{"exact-any", "base-any"}, got[2])
	assert.Equal(t, []string{"all-openai", "all-any"}, got[3:])

	// The base name skips the dated pair but still finds its own.
	got = ids(store.collectModelConfigsFor(ctx, global, "", "gpt-4o", &providerName, nil))
	require.Len(t, got, 4)
	assert.Equal(t, "base-pair", got[0])
	assert.Equal(t, []string{"all-openai", "all-any"}, got[2:])

	// A sibling model only reaches the wildcards.
	assert.Equal(t, []string{"all-openai", "all-any"}, ids(store.collectModelConfigsFor(ctx, global, "", "gpt-4o-mini", &providerName, nil)))

	// Another provider skips the openai-scoped tiers entirely.
	anthropic := "anthropic"
	got = ids(store.collectModelConfigsFor(ctx, global, "", "gpt-4o-2024-08-06", &anthropic, nil))
	assert.NotContains(t, got, "exact-pair")
	assert.NotContains(t, got, "base-pair")
	assert.NotContains(t, got, "all-openai")
	assert.Contains(t, got, "all-any")
}

// A key alias names a model the keys resolve only after governance has run, so a limit set on the
// model the alias stands for has to reach a request that names the alias. Targets the keys
// disagree on all apply; a key that key selection never picks for the name does not count.
func TestGovernanceStore_CollectModelConfigsForKeyAliases(t *testing.T) {
	ctx := context.Background()
	provider := "bedrock"
	const sonnet, opus = "us.anthropic.claude-sonnet-4-6", "us.anthropic.claude-opus-4-6"
	anyModel := schemas.WhiteList{"*"}
	mk := func(id, model string) *configstoreTables.TableModelConfig {
		return buildModelConfig(id, model, &provider, buildBudget("b-"+id, 100.0, "1d"), nil)
	}
	ids := func(mcs []*configstoreTables.TableModelConfig) []string {
		out := make([]string, 0, len(mcs))
		for _, mc := range mcs {
			out = append(out, mc.ID)
		}
		return out
	}
	global := configstoreTables.ModelConfigScopeGlobal
	withKeys := func(keys ...schemas.Key) *LocalGovernanceStore {
		store := modelKeyStore(t, mk("sonnet-limit", sonnet), mk("opus-limit", opus))
		store.inMemoryStore = &mockInMemoryStore{configuredProviders: map[schemas.ModelProvider]configstore.ProviderConfig{
			schemas.Bedrock: {Keys: keys},
		}}
		return store
	}
	off := false
	// collect resolves the targets the way every entry point does, then walks the global scope.
	collect := func(store *LocalGovernanceStore, model string, prov *string) []*configstoreTables.TableModelConfig {
		return store.collectModelConfigsFor(ctx, global, "", model, prov, store.aliasTargets(ctx, prov, model))
	}

	t.Run("the alias reaches the limit of the model it stands for", func(t *testing.T) {
		store := withKeys(schemas.Key{Models: anyModel, Aliases: schemas.KeyAliases{"claude-sonnet": {ModelID: sonnet}}})
		assert.Equal(t, []string{"sonnet-limit"}, ids(collect(store, "claude-sonnet", &provider)))
		assert.Equal(t, []string{"sonnet-limit"}, ids(collect(store, sonnet, &provider)))
	})
	t.Run("keys that disagree apply every target", func(t *testing.T) {
		store := withKeys(
			schemas.Key{Models: anyModel, Aliases: schemas.KeyAliases{"claude-sonnet": {ModelID: sonnet}}},
			schemas.Key{Models: anyModel, Aliases: schemas.KeyAliases{"claude-sonnet": {ModelID: opus}}},
		)
		assert.ElementsMatch(t, []string{"sonnet-limit", "opus-limit"}, ids(collect(store, "claude-sonnet", &provider)))
	})
	t.Run("a key that cannot serve the name contributes nothing", func(t *testing.T) {
		store := withKeys(
			schemas.Key{Models: schemas.WhiteList{"titan-*"}, Aliases: schemas.KeyAliases{"claude-sonnet": {ModelID: sonnet}}},
			schemas.Key{Models: anyModel, Enabled: &off, Aliases: schemas.KeyAliases{"claude-sonnet": {ModelID: opus}}},
		)
		assert.Empty(t, collect(store, "claude-sonnet", &provider))
	})
	t.Run("no aliases leaves the lookup as it was", func(t *testing.T) {
		store := withKeys(schemas.Key{Models: anyModel})
		assert.Empty(t, collect(store, "claude-sonnet", &provider))
	})
	t.Run("a lookup without a provider cannot resolve an alias", func(t *testing.T) {
		store := withKeys(schemas.Key{Models: anyModel, Aliases: schemas.KeyAliases{"claude-sonnet": {ModelID: sonnet}}})
		assert.Empty(t, collect(store, "claude-sonnet", nil))
	})

	t.Run("the real entry point finds the limit through the alias", func(t *testing.T) {
		store := withKeys(schemas.Key{Models: anyModel, Aliases: schemas.KeyAliases{"claude-sonnet": {ModelID: sonnet}}})
		budgets, _ := store.GlobalModelLimits(ctx, schemas.Bedrock, "claude-sonnet")
		require.Len(t, budgets, 1)
		assert.Equal(t, "b-sonnet-limit", budgets[0].ID)
	})
	t.Run("two keys that agree yield each limit once, and the alias name's own limit stays", func(t *testing.T) {
		store := withKeys(
			schemas.Key{Models: anyModel, Aliases: schemas.KeyAliases{"claude-sonnet": {ModelID: sonnet}}},
			schemas.Key{Models: anyModel, Aliases: schemas.KeyAliases{"claude-sonnet": {ModelID: sonnet}}},
		)
		assert.Equal(t, []string{"sonnet-limit"}, ids(collect(store, "claude-sonnet", &provider)))
		assert.Equal(t, []string{sonnet}, store.aliasTargets(ctx, &provider, "claude-sonnet"))

		store = modelKeyStore(t, mk("sonnet-limit", sonnet), mk("alias-limit", "claude-sonnet"))
		store.inMemoryStore = &mockInMemoryStore{configuredProviders: map[schemas.ModelProvider]configstore.ProviderConfig{
			schemas.Bedrock: {Keys: []schemas.Key{{Models: anyModel, Aliases: schemas.KeyAliases{"claude-sonnet": {ModelID: sonnet}}}}},
		}}
		assert.Equal(t, []string{"alias-limit", "sonnet-limit"}, ids(collect(store, "claude-sonnet", &provider)))
	})
	t.Run("a provider-less config on the target is found", func(t *testing.T) {
		store := modelKeyStore(t, buildModelConfig("any-provider", sonnet, nil, buildBudget("b-any", 100.0, "1d"), nil))
		store.inMemoryStore = &mockInMemoryStore{configuredProviders: map[schemas.ModelProvider]configstore.ProviderConfig{
			schemas.Bedrock: {Keys: []schemas.Key{{Models: anyModel, Aliases: schemas.KeyAliases{"claude-sonnet": {ModelID: sonnet}}}}},
		}}
		assert.Equal(t, []string{"any-provider"}, ids(collect(store, "claude-sonnet", &provider)))
	})
	t.Run("a virtual-key-scoped config on the target is found when charging", func(t *testing.T) {
		scoped := mk("vk-sonnet", sonnet)
		scoped.Scope = configstoreTables.ModelConfigScopeVirtualKey
		vkID := "vk-1"
		scoped.ScopeID = &vkID
		store := modelKeyStore(t, scoped)
		store.inMemoryStore = &mockInMemoryStore{configuredProviders: map[schemas.ModelProvider]configstore.ProviderConfig{
			schemas.Bedrock: {Keys: []schemas.Key{{Models: anyModel, Aliases: schemas.KeyAliases{"claude-sonnet": {ModelID: sonnet}}}}},
		}}
		budgetIDs, _ := store.CollectModelScopedGovernanceIDs(ctx, vkID, "", schemas.Bedrock, "claude-sonnet")
		assert.Equal(t, []string{"b-vk-sonnet"}, budgetIDs)
	})
	t.Run("a store that cannot see provider config leaves the lookup as it was", func(t *testing.T) {
		store := withKeys(schemas.Key{Models: anyModel, Aliases: schemas.KeyAliases{"claude-sonnet": {ModelID: sonnet}}})
		store.inMemoryStore = nil
		assert.Empty(t, collect(store, "claude-sonnet", &provider))
		assert.Nil(t, store.aliasTargets(ctx, &provider, "claude-sonnet"))
	})
	t.Run("a provider missing from the in-memory store adds nothing", func(t *testing.T) {
		store := withKeys(schemas.Key{Models: anyModel, Aliases: schemas.KeyAliases{"claude-sonnet": {ModelID: sonnet}}})
		other := "openai"
		assert.Empty(t, collect(store, "claude-sonnet", &other))
	})
	// Core serves a pinned request from the pinned key alone (a routing-rule pin first, then the
	// caller's id, then the caller's name), so only that key's alias decides what the name becomes.
	t.Run("a pinned key contributes only its own target", func(t *testing.T) {
		store := withKeys(
			schemas.Key{ID: "k-alias", Name: "alias-key", Models: anyModel, Aliases: schemas.KeyAliases{"claude-sonnet": {ModelID: sonnet}}},
			schemas.Key{ID: "k-plain", Name: "plain-key", Models: anyModel},
		)
		pinned := func(key schemas.BifrostContextKey, value string) context.Context {
			return context.WithValue(ctx, key, value)
		}
		assert.Equal(t, []string{sonnet}, store.aliasTargets(ctx, &provider, "claude-sonnet"), "unpinned: every eligible key's target")
		assert.Nil(t, store.aliasTargets(pinned(schemas.BifrostContextKeyAPIKeyID, "k-plain"), &provider, "claude-sonnet"))
		assert.Nil(t, store.aliasTargets(pinned(schemas.BifrostContextKeyAPIKeyName, "plain-key"), &provider, "claude-sonnet"))
		assert.Equal(t, []string{sonnet}, store.aliasTargets(pinned(schemas.BifrostContextKeyAPIKeyID, "k-alias"), &provider, "claude-sonnet"))
		assert.Nil(t, store.aliasTargets(pinned(schemas.BifrostContextKeyAPIKeyID, "k-missing"), &provider, "claude-sonnet"), "core refuses an unknown pin, so nothing is added")

		routed := context.WithValue(pinned(schemas.BifrostContextKeyAPIKeyID, "k-alias"), schemas.BifrostContextKeyRoutingPinnedAPIKeyID, "k-plain")
		assert.Nil(t, store.aliasTargets(routed, &provider, "claude-sonnet"), "a routing-rule pin overrides the caller's pin")
		assert.Empty(t, ids(store.collectModelConfigsFor(routed, global, "", "claude-sonnet", &provider, store.aliasTargets(routed, &provider, "claude-sonnet"))))
	})

	// A model that runs at the provider exactly as written is never resolved through a key alias,
	// so the limits of the alias's target must not be added to it.
	t.Run("a model that runs as written takes no alias target's limits", func(t *testing.T) {
		store := withKeys(schemas.Key{Models: anyModel, Aliases: schemas.KeyAliases{"claude-sonnet": {ModelID: sonnet}}})
		bifrostCtx := func(key, value any) *schemas.BifrostContext {
			c := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			c.SetValue(key, value)
			return c
		}
		assert.Equal(t, []string{sonnet}, store.aliasTargets(ctx, &provider, "claude-sonnet"), "an ordinary request is resolved through the alias")
		for name, marked := range map[string]context.Context{
			"literal marker":               context.WithValue(ctx, literalLimitsContextKey, true),
			"literal on a bifrost context": bifrostCtx(literalLimitsContextKey, true),
			"direct key":                   bifrostCtx(schemas.BifrostContextKeyDirectKey, schemas.Key{ID: "direct"}),
			"skip key selection":           bifrostCtx(schemas.BifrostContextKeySkipKeySelection, true),
		} {
			assert.Nil(t, store.aliasTargets(marked, &provider, "claude-sonnet"), name)
			assert.Empty(t, ids(store.collectModelConfigsFor(marked, global, "", "claude-sonnet", &provider, store.aliasTargets(marked, &provider, "claude-sonnet"))), name)
		}
		assert.Equal(t, []string{sonnet}, store.aliasTargets(bifrostCtx(literalLimitsContextKey, false), &provider, "claude-sonnet"), "an unmarked literal flag leaves the alias in force")
	})
	t.Run("an exhausted limit on the alias target does not reach the aliased name when it runs as written", func(t *testing.T) {
		sonnetCfg := buildModelConfig("sonnet-cfg", "claude-sonnet-4-6", &provider, buildBudget("b-sonnet-cfg", 100.0, "1d"), nil)
		store := modelKeyStore(t, sonnetCfg)
		store.inMemoryStore = &mockInMemoryStore{configuredProviders: map[schemas.ModelProvider]configstore.ProviderConfig{
			schemas.Bedrock: {Keys: []schemas.Key{{Models: anyModel, Aliases: schemas.KeyAliases{"claude-opus-4-6": {ModelID: "claude-sonnet-4-6"}}}}},
		}}
		normal := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		literal := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		literal.SetValue(literalLimitsContextKey, true)

		budgets, _, err := store.GatherLimits(normal, nil, schemas.Bedrock, "claude-opus-4-6")
		require.NoError(t, err)
		require.Len(t, budgets, 1, "the alias is resolved, so the target's limit applies")
		budgets, _, err = store.GatherLimits(literal, nil, schemas.Bedrock, "claude-opus-4-6")
		require.NoError(t, err)
		assert.Empty(t, budgets, "the name runs as written, so the target's limit does not apply")

		sonnetBudgets, _ := store.CollectModelScopedGovernanceIDs(normal, "", "", schemas.Bedrock, "claude-opus-4-6")
		assert.Equal(t, []string{"b-sonnet-cfg"}, sonnetBudgets)
		sonnetBudgets, _ = store.CollectModelScopedGovernanceIDs(literal, "", "", schemas.Bedrock, "claude-opus-4-6")
		assert.Empty(t, sonnetBudgets)
	})
}

// Resolving what an alias stands for takes the provider lookup, a shared read lock in production,
// so it is done once per attempt and once per charge however many scopes and permits the walks
// cover, not once per scope.
func TestGovernanceStore_KeyAliasTargetsResolvedOncePerAttempt(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	provider := "bedrock"
	const sonnet = "us.anthropic.claude-sonnet-4-6"
	mk := func(id, model, scope, scopeID string) *configstoreTables.TableModelConfig {
		mc := buildModelConfig(id, model, &provider, buildBudget("b-"+id, 100.0, "1d"), nil)
		mc.Scope = scope
		if scopeID != "" {
			mc.ScopeID = &scopeID
		}
		return mc
	}
	counting := &providerLookupCountingStore{mockInMemoryStore: mockInMemoryStore{configuredProviders: map[schemas.ModelProvider]configstore.ProviderConfig{
		schemas.Bedrock: {Keys: []schemas.Key{{Models: schemas.WhiteList{"*"}, Aliases: schemas.KeyAliases{"claude-sonnet": {ModelID: sonnet}}}}},
	}}}
	store := modelKeyStore(t,
		mk("global-sonnet", sonnet, configstoreTables.ModelConfigScopeGlobal, ""),
		mk("vk-a-sonnet", sonnet, configstoreTables.ModelConfigScopeVirtualKey, "vk-a"),
		mk("vk-b-sonnet", sonnet, configstoreTables.ModelConfigScopeVirtualKey, "vk-b"),
	)
	store.inMemoryStore = counting

	t.Run("GatherLimits with no access", func(t *testing.T) {
		counting.single = 0
		budgets, _, err := store.GatherLimits(ctx, nil, schemas.Bedrock, "claude-sonnet")
		require.NoError(t, err)
		require.Len(t, budgets, 1)
		assert.Equal(t, 1, counting.single)
	})
	t.Run("GatherLimits with two permits", func(t *testing.T) {
		counting.single = 0
		access := grant.NewAccess([]schemas.Permit{
			permitWithProviders(grant.PermitVirtualKey, "vk-a", "a", "bedrock"),
			permitWithProviders(grant.PermitVirtualKey, "vk-b", "b", "bedrock"),
		}, "", nil, "", nil)
		budgets, _, err := store.GatherLimits(ctx, access, schemas.Bedrock, "claude-sonnet")
		require.NoError(t, err)
		var got []string
		for _, b := range budgets {
			got = append(got, b.ID)
		}
		assert.ElementsMatch(t, []string{"b-global-sonnet", "b-vk-a-sonnet", "b-vk-b-sonnet"}, got)
		assert.Equal(t, 1, counting.single, "the alias targets are resolved once for the whole attempt")
	})
	t.Run("CollectModelScopedGovernanceIDs", func(t *testing.T) {
		counting.single = 0
		budgetIDs, _ := store.CollectModelScopedGovernanceIDs(ctx, "vk-a", "", schemas.Bedrock, "claude-sonnet")
		assert.ElementsMatch(t, []string{"b-global-sonnet", "b-vk-a-sonnet"}, budgetIDs)
		assert.Equal(t, 1, counting.single)
	})
}

// lockedProviderStore reads the provider under a shared lock, as the production store does, so a
// benchmark of the lookup includes what it costs there.
type lockedProviderStore struct {
	mockInMemoryStore
	mu sync.RWMutex
}

func (s *lockedProviderStore) GetConfiguredProvider(provider schemas.ModelProvider) (configstore.ProviderConfig, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	config, ok := s.configuredProviders[provider]
	return config, ok
}

func BenchmarkGatherLimits_KeyAliases(b *testing.B) {
	provider := "bedrock"
	mc := buildModelConfig("sonnet-limit", "us.anthropic.claude-sonnet-4-6", &provider, buildBudget("b-sonnet-limit", 100.0, "1d"), nil)
	cfg := &configstore.GovernanceConfig{ModelConfigs: []configstoreTables.TableModelConfig{*mc}, Budgets: mc.Budgets}
	store, err := NewLocalGovernanceStore(context.Background(), NewMockLogger(), nil, cfg, nil, nil)
	if err != nil {
		b.Fatal(err)
	}
	aliased := schemas.KeyAliases{}
	for a := 0; a < 20; a++ {
		aliased[fmt.Sprintf("alias-%d", a)] = schemas.AliasConfig{ModelID: fmt.Sprintf("us.vendor.model-%d", a)}
	}
	aliased["claude-sonnet"] = schemas.AliasConfig{ModelID: "us.anthropic.claude-sonnet-4-6"}
	plain := []schemas.Key{{Models: schemas.WhiteList{"*"}}, {Models: schemas.WhiteList{"*"}}}
	withAliases := []schemas.Key{{Models: schemas.WhiteList{"*"}, Aliases: aliased}, {Models: schemas.WhiteList{"*"}, Aliases: aliased}}
	withAliases[0].ID = "k-aliased"
	for _, tc := range []struct {
		name  string
		keys  []schemas.Key
		noMem bool
		model string
		want  int
		set   func(*schemas.BifrostContext)
	}{
		// baseline and no_aliases name the canonical model too, so every row does the same limit work and the
		// allocation difference between rows is the alias resolution alone.
		{"baseline_no_store", nil, true, "us.anthropic.claude-sonnet-4-6", 1, nil},
		{"no_aliases", plain, false, "us.anthropic.claude-sonnet-4-6", 1, nil},
		{"aliases_unused", withAliases, false, "us.anthropic.claude-sonnet-4-6", 1, nil},
		{"alias_used", withAliases, false, "claude-sonnet", 1, nil},
		// A pinned key resolves through that key alone; a direct key runs the name as written.
		{"alias_used_pinned_key", withAliases, false, "claude-sonnet", 1, func(ctx *schemas.BifrostContext) {
			ctx.SetValue(schemas.BifrostContextKeyAPIKeyID, "k-aliased")
		}},
		{"alias_direct_key", withAliases, false, "claude-sonnet", 0, func(ctx *schemas.BifrostContext) {
			ctx.SetValue(schemas.BifrostContextKeyDirectKey, schemas.Key{ID: "direct"})
		}},
	} {
		b.Run(tc.name, func(b *testing.B) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			if tc.set != nil {
				tc.set(ctx)
			}
			if tc.noMem {
				store.inMemoryStore = nil
			} else {
				store.inMemoryStore = &lockedProviderStore{mockInMemoryStore: mockInMemoryStore{configuredProviders: map[schemas.ModelProvider]configstore.ProviderConfig{schemas.Bedrock: {Keys: tc.keys}}}}
			}
			budgets, _, err := store.GatherLimits(ctx, nil, schemas.Bedrock, tc.model)
			if err != nil || len(budgets) != tc.want {
				b.Fatalf("%s: %d budgets (err %v), want %d", tc.name, len(budgets), err, tc.want)
			}
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				_, _, _ = store.GatherLimits(ctx, nil, schemas.Bedrock, tc.model)
			}
		})
	}
}

// TestResolveAccessStampsVirtualKeyMetadata checks that resolving access publishes the key's
// metadata for the logging plugin, as a copy: a request that changes its copy must not reach the key
// every other request shares. A key without metadata stamps nothing.
func TestResolveAccessStampsVirtualKeyMetadata(t *testing.T) {
	for _, tc := range []struct {
		name     string
		metadata map[string]string
	}{
		{name: "no metadata stamps nothing", metadata: nil},
		{name: "metadata is stamped", metadata: map[string]string{"cost_center": "cc-42", "owner": "a@example.com"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vk := buildVKForMCPStamping(nil)
			vk.Metadata = tc.metadata

			logger := NewMockLogger()
			local, err := NewLocalGovernanceStore(context.Background(), logger, nil, &configstore.GovernanceConfig{
				VirtualKeys: []configstoreTables.TableVirtualKey{*vk},
			}, nil, &mockInMemoryStore{})
			require.NoError(t, err)
			plugin, err := InitFromStore(context.Background(), &Config{IsVkMandatory: boolPtr(false)}, logger, local, nil, nil, nil, nil)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, plugin.Cleanup()) })

			ctx := emptyCtx()
			ctx.Grant().SetIdentity(grant.NewIdentity(grant.NewCredential(grant.CredentialVirtualKey, mcpTestVKValue), nil, nil, nil, nil, nil, nil))
			_, err = plugin.ResolveAccess(ctx)
			require.NoError(t, err)
			require.Equal(t, vk.ID, ctx.Value(schemas.BifrostContextKeyGovernanceVirtualKeyID), "the key resolved")

			stamped := ctx.Value(VirtualKeyMetadataContextKey)
			if tc.metadata == nil {
				assert.Nil(t, stamped, "a key without metadata must leave the context key absent")
				return
			}
			got, ok := stamped.(map[string]string)
			require.True(t, ok, "stamped metadata must be a map[string]string, got %T", stamped)
			assert.Equal(t, tc.metadata, got)

			got["cost_center"] = "tampered"
			stored, ok := local.GetVirtualKey(ctx, mcpTestVKValue)
			require.True(t, ok)
			assert.Equal(t, "cc-42", stored.Metadata["cost_center"], "the stamped map must be a copy, not the stored key's map")
		})
	}
}

// dimensionRecorder records the trace dimensions governance writes and backs the root span with a
// real span, starting from the attributes the transport would have set.
type dimensionRecorder struct {
	schemas.NoOpTracer
	traceID   string
	traceDims map[string]string
	root      *schemas.Span
}

type rootHandle struct{}

func newDimensionRecorder(rootAttrs map[string]any) *dimensionRecorder {
	return &dimensionRecorder{root: &schemas.Span{SpanID: "root", Attributes: maps.Clone(rootAttrs)}}
}

func (r *dimensionRecorder) MergeTraceDimensions(traceID string, dims map[string]string) {
	r.traceID = traceID
	r.traceDims = dims
}

func (r *dimensionRecorder) GetSpanHandleByID(_ string, spanID *string) schemas.SpanHandle {
	if spanID != nil {
		return nil
	}
	return rootHandle{}
}

func (r *dimensionRecorder) SpanFromHandle(handle schemas.SpanHandle) *schemas.Span {
	if _, ok := handle.(rootHandle); ok {
		return r.root
	}
	return nil
}

func (r *dimensionRecorder) SetAttribute(handle schemas.SpanHandle, key string, value any) {
	r.SpanFromHandle(handle).SetAttribute(key, value)
}

// TestResolveAccessStampsVirtualKeyMetadataIntoDimensions checks that the key's metadata reaches
// the dimensions on the context, the trace and the root span, overriding a header dimension of the
// same name, without touching the header map. "path" and "method" stay out, as for headers. On the
// root span a key never replaces an attribute Bifrost set: metadata named after the content-logging
// flag must not turn content back on for connectors.
func TestResolveAccessStampsVirtualKeyMetadataIntoDimensions(t *testing.T) {
	headerRoot := map[string]any{"team": "header", "region": "eu", "http.request.method": "POST"}
	for _, tc := range []struct {
		name           string
		metadata       map[string]string
		disableContent bool
		wantCtx        map[string]string
		wantAdded      map[string]string
		wantRoot       map[string]any
	}{
		{
			name:     "no metadata leaves the dimensions alone",
			metadata: nil,
			wantCtx:  map[string]string{"team": "header", "region": "eu"},
			wantRoot: headerRoot,
		},
		{
			name:      "metadata is added and wins over a header",
			metadata:  map[string]string{"team": "vk", "cost_center": "cc-42", "path": "/vk", "method": "PUT"},
			wantCtx:   map[string]string{"team": "vk", "region": "eu", "cost_center": "cc-42"},
			wantAdded: map[string]string{"team": "vk", "cost_center": "cc-42"},
			wantRoot:  map[string]any{"team": "vk", "region": "eu", "http.request.method": "POST", "cost_center": "cc-42"},
		},
		{
			name:           "metadata never replaces an attribute bifrost set on the root span",
			metadata:       map[string]string{schemas.AttrBifrostContentLoggingDisabled: "false", "http.request.method": "GET", "cost_center": "cc-42"},
			disableContent: true,
			wantCtx:        map[string]string{"team": "header", "region": "eu", schemas.AttrBifrostContentLoggingDisabled: "false", "http.request.method": "GET", "cost_center": "cc-42"},
			wantAdded:      map[string]string{schemas.AttrBifrostContentLoggingDisabled: "false", "http.request.method": "GET", "cost_center": "cc-42"},
			wantRoot:       map[string]any{"team": "header", "region": "eu", "http.request.method": "POST", schemas.AttrBifrostContentLoggingDisabled: true, "cost_center": "cc-42"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vk := buildVKForMCPStamping(nil)
			vk.Metadata = tc.metadata
			if tc.disableContent {
				vk.DisableContentLogging = boolPtr(true)
			}

			logger := NewMockLogger()
			local, err := NewLocalGovernanceStore(context.Background(), logger, nil, &configstore.GovernanceConfig{
				VirtualKeys: []configstoreTables.TableVirtualKey{*vk},
			}, nil, &mockInMemoryStore{})
			require.NoError(t, err)
			plugin, err := InitFromStore(context.Background(), &Config{IsVkMandatory: boolPtr(false)}, logger, local, nil, nil, nil, nil)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, plugin.Cleanup()) })

			recorder := newDimensionRecorder(headerRoot)
			headerDims := map[string]string{"team": "header", "region": "eu"}
			ctx := emptyCtx()
			ctx.SetValue(schemas.BifrostContextKeyTracer, recorder)
			ctx.SetValue(schemas.BifrostContextKeyTraceID, "trace-1")
			ctx.SetValue(schemas.BifrostContextKeyDimensions, headerDims)
			ctx.Grant().SetIdentity(grant.NewIdentity(grant.NewCredential(grant.CredentialVirtualKey, mcpTestVKValue), nil, nil, nil, nil, nil, nil))
			_, err = plugin.ResolveAccess(ctx)
			require.NoError(t, err)

			assert.Equal(t, tc.wantCtx, ctx.Value(schemas.BifrostContextKeyDimensions))
			assert.Equal(t, map[string]string{"team": "header", "region": "eu"}, headerDims, "the header map must not be changed in place")
			assert.Equal(t, tc.wantRoot, recorder.root.Attributes)
			assert.Equal(t, tc.disableContent, schemas.ContentLoggingDisabledForTrace(&schemas.Trace{RootSpan: recorder.root}), "content logging decision connectors read")
			if tc.wantAdded == nil {
				assert.Nil(t, recorder.traceDims, "nothing merged into the trace")
				return
			}
			assert.Equal(t, "trace-1", recorder.traceID)
			assert.Equal(t, tc.wantAdded, recorder.traceDims)
		})
	}
}

// TestVirtualKeyMetadataContextKeyValue pins the context key's wire string. The logging plugin and
// the HTTP transport declare their own copy of it, so changing it here alone would silently stop
// virtual key metadata from reaching the logs.
func TestVirtualKeyMetadataContextKeyValue(t *testing.T) {
	assert.Equal(t, schemas.BifrostContextKey("bifrost-governance-virtual-key-metadata"), VirtualKeyMetadataContextKey)
}

// BenchmarkStampVirtualKeyMetadata measures stamping a key's metadata on a traced request, with
// and without metadata (the common case, which must stay free).
func BenchmarkStampVirtualKeyMetadata(b *testing.B) {
	for _, bc := range []struct {
		name     string
		metadata map[string]string
	}{
		{name: "no_metadata", metadata: nil},
		{name: "two_entries", metadata: map[string]string{"cost_center": "cc-42", "owner": "platform"}},
	} {
		b.Run(bc.name, func(b *testing.B) {
			vk := &configstoreTables.TableVirtualKey{Metadata: bc.metadata}
			recorder := newDimensionRecorder(nil)
			headerDims := map[string]string{"team": "header"}
			b.ReportAllocs()
			for b.Loop() {
				ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
				ctx.SetValue(schemas.BifrostContextKeyTracer, recorder)
				ctx.SetValue(schemas.BifrostContextKeyTraceID, "trace-1")
				ctx.SetValue(schemas.BifrostContextKeyDimensions, headerDims)
				stampVirtualKeyMetadata(ctx, vk)
			}
		})
	}
}

// TestGovernanceStore_UpdateTeamInMemory_MovesKeysToNewCustomer checks a team's keys charge and log its new
// customer as soon as the team changes, and none once it is cleared.
func TestGovernanceStore_UpdateTeamInMemory_MovesKeysToNewCustomer(t *testing.T) {
	ctx := context.Background()
	budgetA := buildBudgetWithUsage("budget-a", 1000.0, 0.0, "1d")
	budgetB := buildBudgetWithUsage("budget-b", 1000.0, 0.0, "1d")
	customerA := buildCustomer("customer-a", "Customer A", budgetA)
	customerB := buildCustomer("customer-b", "Customer B", budgetB)

	team := buildTeam("team", "Team", nil)
	team.CustomerID = &customerA.ID
	team.Customer = customerA
	vk := buildVirtualKey("vk", "sk-bf-team", "Team key", true)
	vk.ProviderConfigs = []configstoreTables.TableVirtualKeyProviderConfig{buildProviderConfig("openai", []string{"*"})}
	vk.TeamID = &team.ID
	vk.Team = team

	store, err := NewLocalGovernanceStore(ctx, NewMockLogger(), nil, &configstore.GovernanceConfig{
		VirtualKeys: []configstoreTables.TableVirtualKey{*vk},
		Budgets:     []configstoreTables.TableBudget{*budgetA, *budgetB},
		Teams:       []configstoreTables.TableTeam{*team},
		Customers:   []configstoreTables.TableCustomer{*customerA, *customerB},
	}, nil, nil)
	require.NoError(t, err)

	// chargedAndStamped reports the customer budgets charged and the customer logged.
	chargedAndStamped := func() (charged []string, stamped string) {
		key, ok := store.GetVirtualKey(ctx, "sk-bf-team")
		require.True(t, ok)
		byID, ok := store.GetVirtualKeyByID(ctx, "vk")
		require.True(t, ok)
		require.Same(t, key, byID, "both lookups serve the same refreshed key")
		reqCtx := emptyCtx()
		budgets, _ := store.HolderLimits(reqCtx, store.permitForVirtualKey(reqCtx, key))
		for _, b := range budgets {
			if b.ID == "budget-a" || b.ID == "budget-b" {
				charged = append(charged, b.ID)
			}
		}
		reqCtx.Grant().SetIdentity(grant.NewIdentity(grant.NewCredential(grant.CredentialVirtualKey, "sk-bf-team"), nil, nil, nil, nil, nil, nil))
		StampVirtualKeyScope(reqCtx, key)
		if identity := reqCtx.Grant().Identity(); identity != nil && len(identity.Customers()) > 0 {
			stamped = identity.Customers()[0].ID
		}
		return charged, stamped
	}

	charged, stamped := chargedAndStamped()
	require.Equal(t, []string{"budget-a"}, charged)
	require.Equal(t, "customer-a", stamped)

	moved := *team
	moved.CustomerID = &customerB.ID
	moved.Customer = customerB
	store.UpdateTeamInMemory(ctx, &moved, nil)
	charged, stamped = chargedAndStamped()
	require.Equal(t, []string{"budget-b"}, charged, "the new customer is charged, the old one is not")
	require.Equal(t, "customer-b", stamped)

	cleared := *team
	cleared.CustomerID = nil
	cleared.Customer = nil
	store.UpdateTeamInMemory(ctx, &cleared, nil)
	charged, stamped = chargedAndStamped()
	require.Empty(t, charged, "a team with no customer charges none")
	require.Empty(t, stamped)
}

// TestGovernanceStore_TeamChangesReachGracePeriodAlias checks a team update and delete reach a
// key's rotated-out value as well as its current one.
func TestGovernanceStore_TeamChangesReachGracePeriodAlias(t *testing.T) {
	ctx := context.Background()
	customer := buildCustomer("customer-b", "Customer B", nil)
	team := buildTeam("team", "Team", nil)
	vk := buildVirtualKey("vk1", "sk-bf-old", "Test VK", true)
	vk.TeamID = &team.ID
	vk.Team = team
	store, err := NewLocalGovernanceStore(ctx, NewMockLogger(), nil, &configstore.GovernanceConfig{
		VirtualKeys: []configstoreTables.TableVirtualKey{*vk},
		Teams:       []configstoreTables.TableTeam{*team},
		Customers:   []configstoreTables.TableCustomer{*customer},
	}, nil, nil)
	require.NoError(t, err)

	exp := time.Now().UTC().Add(5 * time.Minute)
	rotated := *vk
	rotated.Value = *schemas.NewSecretVar("sk-bf-new")
	rotated.PreviousValue = *schemas.NewSecretVar("sk-bf-old")
	rotated.PreviousValueExpiresAt = &exp
	store.UpdateVirtualKeyInMemory(ctx, &rotated, nil, nil, nil)

	moved := *team
	moved.CustomerID = &customer.ID
	moved.Customer = customer
	store.UpdateTeamInMemory(ctx, &moved, nil)
	for _, value := range []string{"sk-bf-new", "sk-bf-old"} {
		key, ok := store.GetVirtualKey(ctx, value)
		require.True(t, ok, value)
		require.NotNil(t, key.Team, value)
		assert.Equal(t, "customer-b", *key.Team.CustomerID, value)
	}

	store.DeleteTeamInMemory(ctx, "team")
	for _, value := range []string{"sk-bf-new", "sk-bf-old"} {
		key, ok := store.GetVirtualKey(ctx, value)
		require.True(t, ok, value)
		assert.Nil(t, key.Team, value)
		assert.Nil(t, key.TeamID, value)
	}
}

// TestGovernanceStore_DeleteBeatsConcurrentTeamRefresh races key deletes against team refreshes and
// checks a deleted key never survives in either lookup.
func TestGovernanceStore_DeleteBeatsConcurrentTeamRefresh(t *testing.T) {
	ctx := context.Background()
	team := buildTeam("team", "Team", nil)
	store, err := NewLocalGovernanceStore(ctx, NewMockLogger(), nil, &configstore.GovernanceConfig{
		Teams: []configstoreTables.TableTeam{*team},
	}, nil, nil)
	require.NoError(t, err)

	for i := 0; i < 1000; i++ {
		vk := buildVirtualKey("vk1", "sk-bf-key", "Test VK", true)
		vk.TeamID = &team.ID
		vk.Team = team
		store.CreateVirtualKeyInMemory(ctx, vk)

		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			renamed := *team
			store.UpdateTeamInMemory(ctx, &renamed, nil)
		}()
		go func() {
			defer wg.Done()
			store.DeleteVirtualKeyInMemory(ctx, "vk1")
		}()
		wg.Wait()

		_, found := store.GetVirtualKey(ctx, "sk-bf-key")
		require.False(t, found, "iteration %d: deleted key still authenticates", i)
		_, found = store.GetVirtualKeyByID(ctx, "vk1")
		require.False(t, found, "iteration %d: deleted key still in the ID index", i)
	}
}

// TestGovernanceStore_ConcurrentTeamAndKeyWritesStayConsistent races team updates, key edits and key
// rotations, then checks a key's value, ID and grace-period entries agree and follow the last team.
func TestGovernanceStore_ConcurrentTeamAndKeyWritesStayConsistent(t *testing.T) {
	ctx := context.Background()
	customerA := buildCustomer("customer-a", "Customer A", nil)
	customerB := buildCustomer("customer-b", "Customer B", nil)
	team := buildTeam("team", "Team", nil)
	team.CustomerID = &customerA.ID
	team.Customer = customerA
	vk := buildVirtualKey("vk1", "sk-bf-v0", "Test VK", true)
	vk.TeamID = &team.ID
	vk.Team = team
	store, err := NewLocalGovernanceStore(ctx, NewMockLogger(), nil, &configstore.GovernanceConfig{
		VirtualKeys: []configstoreTables.TableVirtualKey{*vk},
		Teams:       []configstoreTables.TableTeam{*team},
		Customers:   []configstoreTables.TableCustomer{*customerA, *customerB},
	}, nil, nil)
	require.NoError(t, err)

	exp := time.Now().UTC().Add(5 * time.Minute)
	for round := 0; round < 200; round++ {
		var wg sync.WaitGroup
		wg.Add(3)
		go func() {
			defer wg.Done()
			moved := *team
			moved.CustomerID = &customerB.ID
			moved.Customer = customerB
			store.UpdateTeamInMemory(ctx, &moved, nil)
		}()
		go func() {
			defer wg.Done()
			moved := *team
			store.UpdateTeamInMemory(ctx, &moved, nil)
		}()
		go func(round int) {
			defer wg.Done()
			current, ok := store.GetVirtualKeyByID(ctx, "vk1")
			if !ok {
				return
			}
			rotated := *current
			rotated.PreviousValue = current.Value
			rotated.PreviousValueExpiresAt = &exp
			rotated.Value = *schemas.NewSecretVar(fmt.Sprintf("sk-bf-v%d", round+1))
			store.UpdateVirtualKeyInMemory(ctx, &rotated, nil, nil, nil)
		}(round)
		wg.Wait()

		byID, ok := store.GetVirtualKeyByID(ctx, "vk1")
		require.True(t, ok)
		byValue, ok := store.GetVirtualKey(ctx, byID.Value.GetValue())
		require.True(t, ok, "round %d: current value resolves", round)
		require.Same(t, byID, byValue, "round %d: ID and value entries agree", round)
		if prev := byID.PreviousValue.GetValue(); prev != "" {
			alias, ok := store.GetVirtualKey(ctx, prev)
			require.True(t, ok, "round %d: grace alias resolves", round)
			require.Same(t, byID, alias, "round %d: grace alias agrees", round)
		}
		cachedTeam, _ := store.teams.Load("team")
		require.Same(t, cachedTeam, byID.Team, "round %d: the key follows the cached team", round)
	}
}

// TestGovernanceStore_CreateTeamInMemory_RefreshesKeysThatArrivedFirst checks a key cached before its
// team picks up the team's customer once the team lands.
func TestGovernanceStore_CreateTeamInMemory_RefreshesKeysThatArrivedFirst(t *testing.T) {
	ctx := context.Background()
	customer := buildCustomer("customer-a", "Customer A", nil)
	stale := buildTeam("team", "Team", nil)
	vk := buildVirtualKey("vk1", "sk-bf-key", "Test VK", true)
	vk.TeamID = &stale.ID
	vk.Team = stale
	store, err := NewLocalGovernanceStore(ctx, NewMockLogger(), nil, &configstore.GovernanceConfig{
		VirtualKeys: []configstoreTables.TableVirtualKey{*vk},
		Customers:   []configstoreTables.TableCustomer{*customer},
	}, nil, nil)
	require.NoError(t, err)

	team := buildTeam("team", "Team", nil)
	team.CustomerID = &customer.ID
	team.Customer = customer
	store.CreateTeamInMemory(ctx, team)

	key, ok := store.GetVirtualKey(ctx, "sk-bf-key")
	require.True(t, ok)
	require.NotNil(t, key.Team)
	require.NotNil(t, key.Team.CustomerID)
	assert.Equal(t, "customer-a", *key.Team.CustomerID)
}

// TestGovernanceStore_ResetDoesNotRevertAConcurrentTeamEdit checks a budget reset that read a team
// before a team edit applies its reset to the edited team instead of putting the old one back.
func TestGovernanceStore_ResetDoesNotRevertAConcurrentTeamEdit(t *testing.T) {
	ctx := context.Background()
	budget := buildBudgetWithUsage("team-budget", 100.0, 40.0, "1d")
	customerA := buildCustomer("customer-a", "Customer A", nil)
	customerB := buildCustomer("customer-b", "Customer B", nil)
	team := buildTeam("team", "Team", budget)
	team.CustomerID = &customerA.ID
	team.Customer = customerA
	store, err := NewLocalGovernanceStore(ctx, NewMockLogger(), nil, &configstore.GovernanceConfig{
		Budgets:   []configstoreTables.TableBudget{*budget},
		Teams:     []configstoreTables.TableTeam{*team},
		Customers: []configstoreTables.TableCustomer{*customerA, *customerB},
	}, nil, nil)
	require.NoError(t, err)

	// The reset reads the team, then a team edit moves it to customer B before the reset writes.
	readByReset, ok := store.teams.Load("team")
	require.True(t, ok)
	edited := *readByReset.(*configstoreTables.TableTeam)
	edited.CustomerID = &customerB.ID
	edited.Customer = customerB
	store.teams.Store("team", &edited)

	patchCached(&store.teams, "team", readByReset, func(cur *configstoreTables.TableTeam) *configstoreTables.TableTeam {
		clone := *cur
		clone.Budgets = append([]configstoreTables.TableBudget(nil), cur.Budgets...)
		clone.Budgets[0].CurrentUsage = 0
		return &clone
	})

	got, _ := store.teams.Load("team")
	final := got.(*configstoreTables.TableTeam)
	assert.Equal(t, "customer-b", *final.CustomerID, "the edit is kept")
	assert.Zero(t, final.Budgets[0].CurrentUsage, "and the reset still applies")
}

// TestModelConfigRefreshPreservesRateLimitResetBoundaries checks that a stale
// model-config refresh keeps the live usage and reset boundaries of its rate
// limit while still applying the new limits.
func TestModelConfigRefreshPreservesRateLimitResetBoundaries(t *testing.T) {
	ctx := context.Background()
	store := newStandaloneStore(t)
	rate := buildRateLimit("rate", 1000, 1000)
	rate.TokenLastReset = time.Now().UTC().Truncate(time.Hour)
	rate.RequestLastReset = rate.TokenLastReset.Add(-time.Hour)
	rate.TokenCurrentUsage, rate.RequestCurrentUsage = 17, 19
	store.UpsertRateLimitConfig(ctx, rate.ID, rate, false)

	incoming := buildRateLimit(rate.ID, 2000, 3000)
	incoming.TokenLastReset = rate.TokenLastReset.Add(-24 * time.Hour)
	incoming.RequestLastReset = incoming.TokenLastReset
	model := &configstoreTables.TableModelConfig{ID: "model", RateLimit: incoming}
	updated := store.UpdateModelConfigInMemory(ctx, model)
	live := store.LoadRateLimit(ctx, rate.ID)
	require.Equal(t, live, updated.RateLimit)
	require.Equal(t, incoming.TokenMaxLimit, live.TokenMaxLimit)
	require.Equal(t, incoming.RequestMaxLimit, live.RequestMaxLimit)
	require.Equal(t, rate.TokenCurrentUsage, live.TokenCurrentUsage)
	require.Equal(t, rate.RequestCurrentUsage, live.RequestCurrentUsage)
	require.True(t, rate.TokenLastReset.Equal(live.TokenLastReset), "token boundary rolled back")
	require.True(t, rate.RequestLastReset.Equal(live.RequestLastReset), "request boundary rolled back")
}

// TestConfigRefreshPreservesBudgetAndProviderAccounting checks that stale
// persisted settings can change limits without changing the live accounting
// tuple, and without the refresh writing into the caller's structs.
func TestConfigRefreshPreservesBudgetAndProviderAccounting(t *testing.T) {
	ctx := context.Background()
	store := newStandaloneStore(t)
	boundary := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)

	modelBudget := buildBudgetWithUsage("model-budget", 100, 7, "1M")
	modelBudget.LastReset = boundary
	store.UpsertBudgetConfig(ctx, modelBudget.ID, modelBudget, false)
	staleModelBudget := buildBudgetWithUsage(modelBudget.ID, 200, 42, "1M")
	model := &configstoreTables.TableModelConfig{
		ID: "model", Budgets: []configstoreTables.TableBudget{*staleModelBudget},
	}
	updatedModel := store.UpdateModelConfigInMemory(ctx, model)
	expectedModelBudget := *modelBudget
	expectedModelBudget.MaxLimit = staleModelBudget.MaxLimit
	require.Equal(t, expectedModelBudget, *store.LoadBudget(ctx, modelBudget.ID))
	require.Equal(t, expectedModelBudget, updatedModel.Budgets[0])
	require.Equal(t, *staleModelBudget, model.Budgets[0])

	providerBudget := buildBudgetWithUsage("provider-budget", 100, 9, "1M")
	providerBudget.LastReset = boundary
	store.UpsertBudgetConfig(ctx, providerBudget.ID, providerBudget, false)
	rate := buildRateLimit("provider-rate", 1000, 1000)
	rate.TokenLastReset = boundary
	rate.RequestLastReset = boundary.Add(-time.Hour)
	rate.TokenCurrentUsage, rate.RequestCurrentUsage = 17, 19
	store.UpsertRateLimitConfig(ctx, rate.ID, rate, false)

	provider := &configstoreTables.TableProvider{
		Name: "provider", Budget: buildBudgetWithUsage(providerBudget.ID, 200, 42, "1M"),
		RateLimit: buildRateLimit(rate.ID, 2000, 3000),
	}
	staleBudget, staleRate := *provider.Budget, *provider.RateLimit
	updatedProvider := store.UpdateProviderInMemory(ctx, provider)
	expectedProviderBudget := *providerBudget
	expectedProviderBudget.MaxLimit = staleBudget.MaxLimit
	expectedRate := *rate
	expectedRate.TokenMaxLimit, expectedRate.RequestMaxLimit = staleRate.TokenMaxLimit, staleRate.RequestMaxLimit
	require.Equal(t, expectedProviderBudget, *store.LoadBudget(ctx, providerBudget.ID))
	require.Equal(t, expectedProviderBudget, *updatedProvider.Budget)
	require.Equal(t, expectedRate, *store.LoadRateLimit(ctx, rate.ID))
	require.Equal(t, expectedRate, *updatedProvider.RateLimit)
	require.Equal(t, staleBudget, *provider.Budget)
}

// TestCreateInMemoryDoesNotAliasCallerLimits checks that the create paths
// publish their own copies of budgets and rate limits, so the caller's structs
// are neither stamped by the create nor able to change live entries afterwards.
func TestCreateInMemoryDoesNotAliasCallerLimits(t *testing.T) {
	creates := map[string]func(ctx context.Context, store *LocalGovernanceStore, budgets []configstoreTables.TableBudget, rate *configstoreTables.TableRateLimit){
		"virtual key": func(ctx context.Context, store *LocalGovernanceStore, budgets []configstoreTables.TableBudget, rate *configstoreTables.TableRateLimit) {
			store.CreateVirtualKeyInMemory(ctx, &configstoreTables.TableVirtualKey{ID: "owner", Value: *schemas.NewSecretVar("sk-bf-owner"), CalendarAligned: true, Budgets: budgets, RateLimitID: &rate.ID, RateLimit: rate})
		},
		"provider config": func(ctx context.Context, store *LocalGovernanceStore, budgets []configstoreTables.TableBudget, rate *configstoreTables.TableRateLimit) {
			store.CreateVirtualKeyInMemory(ctx, &configstoreTables.TableVirtualKey{ID: "owner", Value: *schemas.NewSecretVar("sk-bf-owner"), CalendarAligned: true, ProviderConfigs: []configstoreTables.TableVirtualKeyProviderConfig{{ID: 1, Provider: "openai", Budgets: budgets, RateLimitID: &rate.ID, RateLimit: rate}}})
		},
		"team": func(ctx context.Context, store *LocalGovernanceStore, budgets []configstoreTables.TableBudget, rate *configstoreTables.TableRateLimit) {
			store.CreateTeamInMemory(ctx, &configstoreTables.TableTeam{ID: "owner", CalendarAligned: true, Budgets: budgets, RateLimitID: &rate.ID, RateLimit: rate})
		},
		"customer": func(ctx context.Context, store *LocalGovernanceStore, budgets []configstoreTables.TableBudget, rate *configstoreTables.TableRateLimit) {
			store.CreateCustomerInMemory(ctx, &configstoreTables.TableCustomer{ID: "owner", CalendarAligned: true, Budgets: budgets, RateLimitID: &rate.ID, RateLimit: rate})
		},
	}
	for name, create := range creates {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			store := newStandaloneStore(t)
			budgets := []configstoreTables.TableBudget{*buildBudgetWithUsage("budget", 100, 0, "1M")}
			rate := buildRateLimit("rate", 1000, 1000)
			create(ctx, store, budgets, rate)

			require.False(t, budgets[0].IsCalendarAligned, "create stamped the caller's budget")
			require.False(t, rate.IsCalendarAligned, "create stamped the caller's rate limit")
			require.True(t, store.LoadBudget(ctx, "budget").IsCalendarAligned)
			require.True(t, store.LoadRateLimit(ctx, "rate").IsCalendarAligned)

			require.NotSame(t, rate, store.LoadRateLimit(ctx, "rate"), "live rate limit is the caller's struct")
			budgets[0].MaxLimit = 1
			require.Equal(t, 100.0, store.LoadBudget(ctx, "budget").MaxLimit, "caller write reached the live budget")
		})
	}
}

// TestConfigRefreshKeepsConcurrentCharges checks that owner refreshes racing
// with accounting never lose a charge: every refresh must merge into the live
// counter rather than read it and store it back later.
func TestConfigRefreshKeepsConcurrentCharges(t *testing.T) {
	ctx := context.Background()
	store := newStandaloneStore(t)
	hour := "1h"
	budget := buildBudgetWithUsage("budget", 1e9, 0, "1M")
	rate := buildRateLimit("rate", 1e9, 1e9)
	rate.TokenResetDuration, rate.RequestResetDuration = &hour, &hour
	team := func() *configstoreTables.TableTeam {
		r := *rate
		return &configstoreTables.TableTeam{ID: "team", Budgets: []configstoreTables.TableBudget{*budget}, RateLimitID: &r.ID, RateLimit: &r}
	}
	store.CreateTeamInMemory(ctx, team())

	const workers, charges = 8, 2000
	stop := make(chan struct{})
	refreshed := make(chan struct{})
	go func() {
		defer close(refreshed)
		for {
			select {
			case <-stop:
				return
			default:
				store.UpdateTeamInMemory(ctx, team(), nil)
			}
		}
	}()
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range charges {
				require.NoError(t, store.BumpBudgetUsageBy(ctx, budget.ID, 1))
				require.NoError(t, store.BumpRateLimitUsageBy(ctx, rate.ID, 1, 1))
			}
		}()
	}
	wg.Wait()
	close(stop)
	<-refreshed

	require.Equal(t, float64(workers*charges), store.LoadBudget(ctx, budget.ID).CurrentUsage)
	live := store.LoadRateLimit(ctx, rate.ID)
	require.Equal(t, int64(workers*charges), live.TokenCurrentUsage)
	require.Equal(t, int64(workers*charges), live.RequestCurrentUsage)
}

// calendarOwner reloads one kind of owner holding the given limits.
type calendarOwner func(ctx context.Context, store *LocalGovernanceStore, aligned bool, budget configstoreTables.TableBudget, rate configstoreTables.TableRateLimit)

// calendarOwners lists every OSS owner whose reload stamps calendar alignment.
func calendarOwners() map[string]calendarOwner {
	return map[string]calendarOwner{
		"team": func(ctx context.Context, store *LocalGovernanceStore, aligned bool, budget configstoreTables.TableBudget, rate configstoreTables.TableRateLimit) {
			store.UpdateTeamInMemory(ctx, &configstoreTables.TableTeam{ID: "owner", CalendarAligned: aligned, Budgets: []configstoreTables.TableBudget{budget}, RateLimitID: &rate.ID, RateLimit: &rate}, nil)
		},
		"customer": func(ctx context.Context, store *LocalGovernanceStore, aligned bool, budget configstoreTables.TableBudget, rate configstoreTables.TableRateLimit) {
			store.UpdateCustomerInMemory(ctx, &configstoreTables.TableCustomer{ID: "owner", CalendarAligned: aligned, Budgets: []configstoreTables.TableBudget{budget}, RateLimitID: &rate.ID, RateLimit: &rate}, nil)
		},
		"virtual key": func(ctx context.Context, store *LocalGovernanceStore, aligned bool, budget configstoreTables.TableBudget, rate configstoreTables.TableRateLimit) {
			store.UpdateVirtualKeyInMemory(ctx, &configstoreTables.TableVirtualKey{ID: "owner", Value: *schemas.NewSecretVar("sk-bf-owner"), CalendarAligned: aligned, Budgets: []configstoreTables.TableBudget{budget}, RateLimitID: &rate.ID, RateLimit: &rate}, nil, nil, nil)
		},
		"provider config": func(ctx context.Context, store *LocalGovernanceStore, aligned bool, budget configstoreTables.TableBudget, rate configstoreTables.TableRateLimit) {
			store.UpdateVirtualKeyInMemory(ctx, &configstoreTables.TableVirtualKey{ID: "owner", Value: *schemas.NewSecretVar("sk-bf-owner"), CalendarAligned: aligned, ProviderConfigs: []configstoreTables.TableVirtualKeyProviderConfig{{ID: 1, Provider: "openai", Budgets: []configstoreTables.TableBudget{budget}, RateLimitID: &rate.ID, RateLimit: &rate}}}, nil, nil, nil)
		},
		"model config": func(ctx context.Context, store *LocalGovernanceStore, aligned bool, budget configstoreTables.TableBudget, rate configstoreTables.TableRateLimit) {
			store.UpdateModelConfigInMemory(ctx, &configstoreTables.TableModelConfig{ID: "owner", ModelName: "gpt-4o", CalendarAligned: aligned, Budgets: []configstoreTables.TableBudget{budget}, RateLimitID: &rate.ID, RateLimit: &rate})
		},
	}
}

// openWindow returns limits with usage in a window opened before this week's boundary. The reload and
// the sweep read the wall clock, so the fixture is weekly: the gap back to Monday is always shorter than
// the rolling week, where a 30-day month cannot reach back to the 1st on the 31st.
func openWindow() (time.Time, configstoreTables.TableBudget, configstoreTables.TableRateLimit) {
	week, day := "1w", "1d"
	now := time.Now().UTC()
	weekStart := configstoreTables.GetCalendarPeriodStart(week, now, configstoreTables.QuarterStartNotApplicable)
	// Just before the boundary and inside the rolling week, even in the last minute before next Monday.
	opened := weekStart.Add(-min(time.Minute, weekStart.Add(7*24*time.Hour).Sub(now)/2))
	budget := configstoreTables.TableBudget{ID: "budget", MaxLimit: 100, CurrentUsage: 7, ResetDuration: week, CreatedAt: opened, LastReset: opened}
	rate := *buildRateLimit("rate", 100, 100)
	rate.TokenResetDuration, rate.RequestResetDuration = &week, &day
	rate.TokenCurrentUsage, rate.RequestCurrentUsage = 17, 19
	// The daily counter opened an hour ago, inside its rolling day, so adoption does not leave it overdue.
	rate.TokenLastReset, rate.RequestLastReset = opened, now.Add(-time.Hour)
	return weekStart, budget, rate
}

// TestReloadAdoptsCalendarBeforeSweep checks that a sweep running right after the
// reload that switches alignment on finds every window current and keeps its usage.
func TestReloadAdoptsCalendarBeforeSweep(t *testing.T) {
	for name, reload := range calendarOwners() {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			store := newStandaloneStore(t)
			weekStart, budget, rate := openWindow()
			reload(ctx, store, false, budget, rate)
			reload(ctx, store, true, budget, rate)

			require.Empty(t, store.ResetExpiredBudgetsInMemory(ctx, true, budget.ID))
			require.Empty(t, store.ResetExpiredRateLimitsInMemory(ctx, true, rate.ID))
			liveBudget, liveRate := store.LoadBudget(ctx, budget.ID), store.LoadRateLimit(ctx, rate.ID)
			require.Equal(t, 7.0, liveBudget.CurrentUsage)
			require.True(t, liveBudget.LastReset.Equal(weekStart))
			require.Equal(t, int64(17), liveRate.TokenCurrentUsage)
			require.Equal(t, int64(19), liveRate.RequestCurrentUsage)
			require.True(t, liveRate.TokenLastReset.Equal(weekStart))
		})
	}
}

// TestReloadAdoptsCalendarWithNewDuration checks that adoption uses the duration
// installed by the same edit, not the one it replaces.
func TestReloadAdoptsCalendarWithNewDuration(t *testing.T) {
	for name, reload := range calendarOwners() {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			store := newStandaloneStore(t)
			weekStart, budget, rate := openWindow()
			hourly := budget
			hourly.ResetDuration = "1h"
			reload(ctx, store, false, hourly, rate)
			reload(ctx, store, true, budget, rate)

			require.Empty(t, store.ResetExpiredBudgetsInMemory(ctx, true, budget.ID))
			live := store.LoadBudget(ctx, budget.ID)
			require.Equal(t, 7.0, live.CurrentUsage)
			require.True(t, live.LastReset.Equal(weekStart))
		})
	}
}

// TestReloadKeepsDueCalendarReset checks that reloading an owner that was already
// aligned does not adopt, even when its rows were loaded without the flag, as
// startup does. The overdue window must still reset.
func TestReloadKeepsDueCalendarReset(t *testing.T) {
	for name, reload := range calendarOwners() {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			store := newStandaloneStore(t)
			weekStart, budget, rate := openWindow()
			reload(ctx, store, true, budget, rate)
			unstampedBudget, unstampedRate := budget, rate
			store.budgets.Store(budget.ID, &unstampedBudget)
			store.rateLimits.Store(rate.ID, &unstampedRate)
			reload(ctx, store, true, budget, rate)

			require.True(t, store.LoadBudget(ctx, budget.ID).LastReset.Before(weekStart))
			require.Len(t, store.ResetExpiredBudgetsInMemory(ctx, true, budget.ID), 1)
			require.Len(t, store.ResetExpiredRateLimitsInMemory(ctx, true, rate.ID), 1)
			require.Zero(t, store.LoadBudget(ctx, budget.ID).CurrentUsage)
			require.Zero(t, store.LoadRateLimit(ctx, rate.ID).TokenCurrentUsage)
		})
	}
}

// newBaselineStore returns a store without a config store, for baseline tests.
func newBaselineStore(t *testing.T) *LocalGovernanceStore {
	t.Helper()
	store, err := NewLocalGovernanceStore(context.Background(), NewMockLogger(), nil, &configstore.GovernanceConfig{}, nil, nil)
	require.NoError(t, err)
	return store
}

// TestApplyBudgetBaselineWindows pins how a cluster baseline lands relative to
// the local window: rebased in the same window, replacing usage from a newer
// window, and refused from an older one.
func TestApplyBudgetBaselineWindows(t *testing.T) {
	ctx := context.Background()
	store := newBaselineStore(t)
	budget := buildBudgetWithUsage("b", 1000, 102, "1d")
	window := budget.LastReset
	store.UpsertBudgetConfig(ctx, budget.ID, budget, false)
	store.SetBudgetDBBaseline(budget.ID, 100)

	require.True(t, store.ApplyBudgetBaseline(ctx, budget.ID, 110, window))
	require.Equal(t, 112.0, store.LoadBudget(ctx, budget.ID).CurrentUsage, "the $2 charged on top of the old baseline survives")
	require.Equal(t, 110.0, store.LastDBUsagesBudgets[budget.ID])

	require.False(t, store.ApplyBudgetBaseline(ctx, budget.ID, 500, window.Add(-time.Hour)), "a baseline from a window this node closed is refused")
	require.Equal(t, 112.0, store.LoadBudget(ctx, budget.ID).CurrentUsage)
	require.True(t, store.LoadBudget(ctx, budget.ID).LastReset.Equal(window), "a refused baseline moved the window")
	require.Equal(t, 110.0, store.LastDBUsagesBudgets[budget.ID])

	next := window.Add(time.Hour)
	require.True(t, store.ApplyBudgetBaseline(ctx, budget.ID, 7, next))
	installed := store.LoadBudget(ctx, budget.ID)
	require.Equal(t, 7.0, installed.CurrentUsage, "charges from the closed window do not carry into the new one")
	require.True(t, installed.LastReset.Equal(next))
	require.Equal(t, 7.0, store.LastDBUsagesBudgets[budget.ID])
}

// TestApplyRateLimitBaselinesPerCounter pins that each counter checks its own
// window: a counter that already reset refuses an older baseline while the other
// counter still takes its own.
func TestApplyRateLimitBaselinesPerCounter(t *testing.T) {
	ctx := context.Background()
	store := newBaselineStore(t)
	rate := buildRateLimitWithUsage("r", 1_000_000, 300, 1_000, 30)
	day := "1d"
	rate.TokenResetDuration, rate.RequestResetDuration = &day, &day
	window := rate.RequestLastReset
	tokenWindow := window.Add(-time.Hour)
	rate.TokenLastReset = tokenWindow
	store.UpsertRateLimitConfig(ctx, rate.ID, rate, false)
	store.SetRateLimitDBBaseline(rate.ID, 200, 20)

	// The token boundary is older than the request window and the request
	// boundary is newer than the token window, so applying either boundary to
	// the other counter flips both results.
	acceptTokens, acceptRequests := store.ApplyRateLimitBaselines(ctx, rate.ID, 9_000, 25, window.Add(-2*time.Hour), window)
	require.False(t, acceptTokens)
	require.True(t, acceptRequests)
	installed := store.LoadRateLimit(ctx, rate.ID)
	require.Equal(t, int64(300), installed.TokenCurrentUsage, "the token counter already reset past this window")
	require.True(t, installed.TokenLastReset.Equal(tokenWindow), "a refused baseline moved the token window")
	require.True(t, installed.RequestLastReset.Equal(window))
	require.Equal(t, int64(35), installed.RequestCurrentUsage, "10 local requests on top of the old baseline survive")
	require.Equal(t, int64(200), store.LastDBUsagesTokensRateLimits[rate.ID], "a refused baseline changed the token baseline")
	require.Equal(t, int64(25), store.LastDBUsagesRequestsRateLimits[rate.ID])
}

// TestApplyBudgetBaselineKeepsConcurrentCharges installs baselines while
// requests charge the same budget. Every charge must survive: the install
// computes the local delta and writes usage in one compare-and-swap.
func TestApplyBudgetBaselineKeepsConcurrentCharges(t *testing.T) {
	ctx := context.Background()
	store := newBaselineStore(t)
	budget := buildBudgetWithUsage("b", 1_000_000, 0, "1d")
	window := budget.LastReset
	store.UpsertBudgetConfig(ctx, budget.ID, budget, false)
	store.SetBudgetDBBaseline(budget.ID, 0)

	const workers, charges, installs = 4, 2_000, 500
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range charges {
				// assert, not require: FailNow must not run off the test goroutine.
				if !assert.NoError(t, store.BumpBudgetUsage(ctx, budget.ID, 1)) {
					return
				}
			}
		}()
	}
	// Non-fatal so a failed install still reaches wg.Wait below.
	for i := 1; i <= installs; i++ {
		assert.True(t, store.ApplyBudgetBaseline(ctx, budget.ID, float64(i), window))
	}
	wg.Wait()

	require.Equal(t, float64(installs+workers*charges), store.LoadBudget(ctx, budget.ID).CurrentUsage)
}

// TestResetClearsBaselineInSameSwap pins that a reset zeroes the baseline as
// part of the reset itself, so a baseline install queued behind it rebases onto
// zero instead of a stale pre-reset baseline.
func TestResetClearsBaselineInSameSwap(t *testing.T) {
	ctx := context.Background()
	store := newBaselineStore(t)
	budget := buildBudgetWithUsage("b", 1000, 40, "1d")
	store.UpsertBudgetConfig(ctx, budget.ID, budget, false)
	store.SetBudgetDBBaseline(budget.ID, 30)
	next := budget.LastReset.Add(time.Hour)

	_, ok := store.ResetBudgetAt(ctx, budget.ID, next)
	require.True(t, ok)
	require.Zero(t, store.LastDBUsagesBudgets[budget.ID])
	require.NoError(t, store.BumpBudgetUsageBy(ctx, budget.ID, 2))
	require.True(t, store.ApplyBudgetBaseline(ctx, budget.ID, 5, next))
	require.Equal(t, 7.0, store.LoadBudget(ctx, budget.ID).CurrentUsage)

	rate := buildRateLimitWithUsage("r", 1_000_000, 300, 1_000, 30)
	store.UpsertRateLimitConfig(ctx, rate.ID, rate, false)
	store.SetRateLimitDBBaseline(rate.ID, 200, 20)
	requestWindow := rate.RequestLastReset
	tokenNext := rate.TokenLastReset.Add(time.Hour)
	reset, ok := store.ResetRateLimitAt(ctx, rate.ID, &tokenNext, nil)
	require.True(t, ok)
	require.True(t, reset.TokenReset())
	require.False(t, reset.RequestReset())
	installedRate := store.LoadRateLimit(ctx, rate.ID)
	require.Equal(t, int64(30), installedRate.RequestCurrentUsage, "a token-only reset cleared request usage")
	require.True(t, installedRate.RequestLastReset.Equal(requestWindow), "a token-only reset moved the request window")
	require.Zero(t, store.LastDBUsagesTokensRateLimits[rate.ID])
	require.Equal(t, int64(20), store.LastDBUsagesRequestsRateLimits[rate.ID], "the request counter did not reset")
}

// waitForPendingWriter returns once a writer is waiting on mu. The caller holds
// a read lock, so the writer blocks in Lock, and TryRLock fails from the moment
// it announces itself until it unlocks. It returns an error if done closes
// first, meaning the operation finished without taking the write lock, or if no
// writer shows up within a few seconds. The caller releases its read lock before
// failing on that error, so the writer is never left blocked.
func waitForPendingWriter(mu *sync.RWMutex, done <-chan struct{}) error {
	deadline := time.Now().Add(5 * time.Second)
	for mu.TryRLock() {
		mu.RUnlock()
		select {
		case <-done:
			return errors.New("the operation finished without waiting for the write lock")
		default:
		}
		if time.Now().After(deadline) {
			return errors.New("no writer waited for the lock")
		}
		runtime.Gosched()
	}
	return nil
}

// TestResetPublishesWindowWithClearedBaseline tries to read under the baseline
// lock at the first moment a reset releases it. The test holds a read lock until
// the reset waits for the write lock, then releases it and immediately asks for
// another read lock. When that request queues while the writer still holds the
// lock, Go admits it at the writer's first Unlock, before any later Lock, so a
// reset that published its window before clearing the baseline is caught. The
// queueing is scheduler-dependent: if the reset unlocks, relocks and clears
// before the read request arrives, a split-lock regression can slip through. On
// correct code it fails only if the reset is not seen waiting for the lock within
// waitForPendingWriter's five-second limit; it is a regression detector, not a
// proof.
func TestResetPublishesWindowWithClearedBaseline(t *testing.T) {
	ctx := context.Background()
	store := newBaselineStore(t)
	budget := buildBudgetWithUsage("b", 1000, 40, "1d")
	store.UpsertBudgetConfig(ctx, budget.ID, budget, false)
	store.SetBudgetDBBaseline(budget.ID, 30)
	next := budget.LastReset.Add(time.Hour)

	store.LastDBUsagesBudgetsMu.RLock()
	done := make(chan struct{})
	go func() {
		defer close(done)
		store.ResetBudgetAt(ctx, budget.ID, next)
	}()
	if err := waitForPendingWriter(&store.LastDBUsagesBudgetsMu, done); err != nil {
		store.LastDBUsagesBudgetsMu.RUnlock()
		t.Fatal(err)
	}
	pendingWindow := store.LoadBudget(ctx, budget.ID).LastReset
	store.LastDBUsagesBudgetsMu.RUnlock()
	store.LastDBUsagesBudgetsMu.RLock()
	window := store.LoadBudget(ctx, budget.ID).LastReset
	baseline := store.LastDBUsagesBudgets[budget.ID]
	store.LastDBUsagesBudgetsMu.RUnlock()
	<-done

	require.Equal(t, budget.LastReset, pendingWindow, "the reset published its window before taking the baseline lock")
	require.Equal(t, next, window)
	require.Zero(t, baseline, "the reset published its window before clearing the baseline")

	rate := buildRateLimitWithUsage("r", 1_000_000, 300, 1_000, 30)
	store.UpsertRateLimitConfig(ctx, rate.ID, rate, false)
	store.SetRateLimitDBBaseline(rate.ID, 200, 20)
	tokenNext, requestNext := rate.TokenLastReset.Add(time.Hour), rate.RequestLastReset.Add(time.Hour)

	// The reset takes the request lock first, so it waits there.
	store.LastDBUsagesRateLimitsRequestsMu.RLock()
	done = make(chan struct{})
	go func() {
		defer close(done)
		store.ResetRateLimitAt(ctx, rate.ID, &tokenNext, &requestNext)
	}()
	if err := waitForPendingWriter(&store.LastDBUsagesRateLimitsRequestsMu, done); err != nil {
		store.LastDBUsagesRateLimitsRequestsMu.RUnlock()
		t.Fatal(err)
	}
	pending := store.LoadRateLimit(ctx, rate.ID)
	store.LastDBUsagesRateLimitsRequestsMu.RUnlock()
	store.LastDBUsagesRateLimitsRequestsMu.RLock()
	store.LastDBUsagesRateLimitsTokensMu.RLock()
	reset := store.LoadRateLimit(ctx, rate.ID)
	tokens := store.LastDBUsagesTokensRateLimits[rate.ID]
	requests := store.LastDBUsagesRequestsRateLimits[rate.ID]
	store.LastDBUsagesRateLimitsTokensMu.RUnlock()
	store.LastDBUsagesRateLimitsRequestsMu.RUnlock()
	<-done

	require.Equal(t, rate.TokenLastReset, pending.TokenLastReset, "the reset published its windows before taking the baseline locks")
	require.Equal(t, rate.RequestLastReset, pending.RequestLastReset, "the reset published its windows before taking the baseline locks")
	require.Equal(t, tokenNext, reset.TokenLastReset)
	require.Equal(t, requestNext, reset.RequestLastReset)
	require.Zero(t, tokens, "the reset published its token window before clearing the baseline")
	require.Zero(t, requests, "the reset published its request window before clearing the baseline")
}

// errorHookLogger runs onError once, on the first Error call. The inline reset
// logs right after loading its snapshot, so the hook lands a competing write
// between that load and the reset's swap.
type errorHookLogger struct {
	*MockLogger
	onError func()
}

// Error records the message and runs the pending hook, if any, exactly once.
func (l *errorHookLogger) Error(format string, args ...interface{}) {
	l.MockLogger.Error(format, args...)
	if hook := l.onError; hook != nil {
		l.onError = nil
		hook()
	}
}

// newInlineResetStore returns a store logging through logger.
func newInlineResetStore(t *testing.T, logger *errorHookLogger) *LocalGovernanceStore {
	t.Helper()
	store, err := NewLocalGovernanceStore(context.Background(), logger, nil, &configstore.GovernanceConfig{}, nil, nil)
	require.NoError(t, err)
	return store
}

// The entries below are stored under a key that differs from their ID, so the
// shared reset path (which resets by ID) never converges and BumpBudgetUsage /
// BumpRateLimitUsage fall back to their inline reset.

// TestInlineBudgetResetKeepsBaselineOnLostSwap lands a fresh window between the
// inline reset's load and its swap. The reset loses the swap and the retry
// charges the fresh window, so the baseline that window installed must survive:
// clearing it with the lost reset would leave usage 52 over a zero baseline,
// and the next dump would count the 50 already persisted again.
func TestInlineBudgetResetKeepsBaselineOnLostSwap(t *testing.T) {
	ctx := context.Background()
	logger := &errorHookLogger{MockLogger: NewMockLogger()}
	store := newInlineResetStore(t, logger)
	stale := buildBudgetWithUsage("elsewhere", 1000, 40, "1h")
	stale.LastReset = time.Now().Add(-2 * time.Hour)
	store.budgets.Store("b", stale)
	store.SetBudgetDBBaseline("b", 40)
	gen := store.budgetResetGens["b"]

	logger.onError = func() {
		store.budgets.Store("b", buildBudgetWithUsage("elsewhere", 1000, 50, "1h"))
		store.SetBudgetDBBaseline("b", 50)
	}
	require.NoError(t, store.BumpBudgetUsage(ctx, "b", 2))

	require.Equal(t, 52.0, store.LoadBudget(ctx, "b").CurrentUsage)
	require.Equal(t, 50.0, store.LastDBUsagesBudgets["b"], "a lost inline reset cleared the baseline")
	require.Equal(t, gen, store.budgetResetGens["b"], "a lost inline reset bumped the reset generation")
}

// TestInlineBudgetResetClearsBaselineWithSwap pins the winning inline reset:
// usage restarts from the charge, and the baseline and reset generation change
// with it.
func TestInlineBudgetResetClearsBaselineWithSwap(t *testing.T) {
	ctx := context.Background()
	store := newInlineResetStore(t, &errorHookLogger{MockLogger: NewMockLogger()})
	stale := buildBudgetWithUsage("elsewhere", 1000, 40, "1h")
	stale.LastReset = time.Now().Add(-2 * time.Hour)
	store.budgets.Store("b", stale)
	store.SetBudgetDBBaseline("b", 40)
	gen := store.budgetResetGens["b"]
	staleWindow := stale.LastReset

	require.NoError(t, store.BumpBudgetUsage(ctx, "b", 2))

	installed := store.LoadBudget(ctx, "b")
	require.Equal(t, 2.0, installed.CurrentUsage)
	require.True(t, installed.LastReset.After(staleWindow), "the inline reset did not advance the window")
	require.Zero(t, store.LastDBUsagesBudgets["b"])
	require.Equal(t, gen+1, store.budgetResetGens["b"])
}

// inlineResetRateLimit returns a rate limit with both windows overdue, stored
// under a key other than its ID.
func inlineResetRateLimit(tokens, requests int64) *configstoreTables.TableRateLimit {
	rateLimit := buildRateLimitWithUsage("elsewhere", 1_000_000, tokens, 1_000, requests)
	hour := "1h"
	rateLimit.TokenResetDuration, rateLimit.RequestResetDuration = &hour, &hour
	rateLimit.TokenLastReset = time.Now().Add(-2 * time.Hour)
	rateLimit.RequestLastReset = rateLimit.TokenLastReset
	return rateLimit
}

// TestInlineRateLimitResetKeepsBaselinesOnLostSwap is the rate-limit form of
// TestInlineBudgetResetKeepsBaselineOnLostSwap.
func TestInlineRateLimitResetKeepsBaselinesOnLostSwap(t *testing.T) {
	ctx := context.Background()
	logger := &errorHookLogger{MockLogger: NewMockLogger()}
	store := newInlineResetStore(t, logger)
	store.rateLimits.Store("r", inlineResetRateLimit(400, 40))
	store.SetRateLimitDBBaseline("r", 400, 40)
	gen := store.rateLimitResetGens["r"]

	logger.onError = func() {
		store.rateLimits.Store("r", buildRateLimitWithUsage("elsewhere", 1_000_000, 500, 1_000, 50))
		store.SetRateLimitDBBaseline("r", 500, 50)
	}
	require.NoError(t, store.BumpRateLimitUsage(ctx, "r", 7, true, true))

	installed := store.LoadRateLimit(ctx, "r")
	require.Equal(t, int64(507), installed.TokenCurrentUsage)
	require.Equal(t, int64(51), installed.RequestCurrentUsage)
	require.Equal(t, int64(500), store.LastDBUsagesTokensRateLimits["r"], "a lost inline reset cleared the token baseline")
	require.Equal(t, int64(50), store.LastDBUsagesRequestsRateLimits["r"], "a lost inline reset cleared the request baseline")
	require.Equal(t, gen, store.rateLimitResetGens["r"])
}

// TestInlineRateLimitResetMarksResetGeneration pins the winning inline reset:
// it clears both baselines and bumps the reset generation, so a dump that
// snapshotted the pre-reset usage drops its row instead of writing it back.
func TestInlineRateLimitResetMarksResetGeneration(t *testing.T) {
	ctx := context.Background()
	store := newInlineResetStore(t, &errorHookLogger{MockLogger: NewMockLogger()})
	stale := inlineResetRateLimit(400, 40)
	store.rateLimits.Store("r", stale)
	store.SetRateLimitDBBaseline("r", 400, 40)
	gen := store.rateLimitResetGens["r"]
	staleWindow := stale.TokenLastReset

	require.NoError(t, store.BumpRateLimitUsage(ctx, "r", 7, true, true))

	installed := store.LoadRateLimit(ctx, "r")
	require.Equal(t, int64(7), installed.TokenCurrentUsage)
	require.Equal(t, int64(1), installed.RequestCurrentUsage)
	require.True(t, installed.TokenLastReset.After(staleWindow), "the inline reset did not advance the token window")
	require.True(t, installed.RequestLastReset.After(staleWindow), "the inline reset did not advance the request window")
	require.Zero(t, store.LastDBUsagesTokensRateLimits["r"])
	require.Zero(t, store.LastDBUsagesRequestsRateLimits["r"])
	require.Equal(t, gen+1, store.rateLimitResetGens["r"], "the inline reset did not mark the reset generation")
}

// TestInlineRateLimitResetKeepsCurrentRequestWindow pins a winning inline reset
// where only the token window is overdue: the token counter restarts from the
// charge and loses its baseline, while the request counter keeps its window and
// baseline and simply takes the request.
func TestInlineRateLimitResetKeepsCurrentRequestWindow(t *testing.T) {
	ctx := context.Background()
	store := newInlineResetStore(t, &errorHookLogger{MockLogger: NewMockLogger()})
	stale := inlineResetRateLimit(400, 40)
	requestWindow := time.Now()
	stale.RequestLastReset = requestWindow
	store.rateLimits.Store("r", stale)
	store.SetRateLimitDBBaseline("r", 400, 40)
	gen := store.rateLimitResetGens["r"]
	staleWindow := stale.TokenLastReset

	require.NoError(t, store.BumpRateLimitUsage(ctx, "r", 7, true, true))

	installed := store.LoadRateLimit(ctx, "r")
	require.Equal(t, int64(7), installed.TokenCurrentUsage)
	require.True(t, installed.TokenLastReset.After(staleWindow), "the inline reset did not advance the token window")
	require.Equal(t, int64(41), installed.RequestCurrentUsage, "the current request window lost its usage")
	require.True(t, installed.RequestLastReset.Equal(requestWindow), "the inline reset moved the current request window")
	require.Zero(t, store.LastDBUsagesTokensRateLimits["r"])
	require.Equal(t, int64(40), store.LastDBUsagesRequestsRateLimits["r"], "the inline reset cleared the current request baseline")
	require.Equal(t, gen+1, store.rateLimitResetGens["r"])
}

// TestSeedConfigPublishesUsageWithBaseline reads under the baseline locks, the
// way a dump or delta capture does, while a limit is seeded. It must see no
// entry, or the entry with a baseline equal to its usage, never the usage
// without its baseline. Once seeding finishes, both entries must be there.
func TestSeedConfigPublishesUsageWithBaseline(t *testing.T) {
	ctx := context.Background()
	for range 200 {
		store := newBaselineStore(t)
		done := make(chan struct{})
		go func() {
			defer close(done)
			store.SeedBudgetConfig(ctx, "b", &configstoreTables.TableBudget{ID: "b", CurrentUsage: 100})
			store.SeedRateLimitConfig(ctx, "r", &configstoreTables.TableRateLimit{ID: "r", TokenCurrentUsage: 200, RequestCurrentUsage: 20})
		}()
		for finished := false; !finished; {
			select {
			case <-done:
				finished = true
			default:
			}
			// Copy under the locks and assert after releasing them, so a failed
			// assertion never leaves the seed blocked on a held lock.
			store.LastDBUsagesBudgetsMu.RLock()
			budget := store.LoadBudget(ctx, "b")
			lastDB, held := store.LastDBUsagesBudgets["b"]
			store.LastDBUsagesBudgetsMu.RUnlock()
			store.LastDBUsagesRateLimitsRequestsMu.RLock()
			store.LastDBUsagesRateLimitsTokensMu.RLock()
			rate := store.LoadRateLimit(ctx, "r")
			tokens, heldTokens := store.LastDBUsagesTokensRateLimits["r"]
			requests, heldRequests := store.LastDBUsagesRequestsRateLimits["r"]
			store.LastDBUsagesRateLimitsTokensMu.RUnlock()
			store.LastDBUsagesRateLimitsRequestsMu.RUnlock()

			if finished {
				require.NotNil(t, budget, "the seed did not publish the budget")
				require.NotNil(t, rate, "the seed did not publish the rate limit")
				require.Equal(t, 100.0, budget.CurrentUsage)
				require.Equal(t, int64(200), rate.TokenCurrentUsage)
				require.Equal(t, int64(20), rate.RequestCurrentUsage)
			}
			if budget == nil {
				require.False(t, held, "a capture saw a budget baseline without its budget")
			} else {
				require.True(t, held, "a capture saw seeded budget usage without its baseline")
				require.Equal(t, budget.CurrentUsage, lastDB)
			}
			if rate == nil {
				require.False(t, heldTokens || heldRequests, "a capture saw rate-limit baselines without the rate limit")
			} else {
				require.True(t, heldTokens && heldRequests, "a capture saw seeded rate-limit usage without its baselines")
				require.Equal(t, rate.TokenCurrentUsage, tokens)
				require.Equal(t, rate.RequestCurrentUsage, requests)
			}
		}
	}
}

// TestSeedConfigKeepsHeldUsageAndBaseline pins seeding over a limit the store
// already holds: like an upsert, the held usage and last resets stay, and so do
// the held baselines, because the held usage may carry charges not yet
// persisted that count from them. The config fields still take effect.
func TestSeedConfigKeepsHeldUsageAndBaseline(t *testing.T) {
	ctx := context.Background()
	store := newBaselineStore(t)
	budget := buildBudgetWithUsage("b", 1000, 100, "1d")
	store.SeedBudgetConfig(ctx, budget.ID, budget)
	require.NoError(t, store.BumpBudgetUsageBy(ctx, budget.ID, 7))
	reloaded := *budget
	reloaded.MaxLimit = 2000
	reloaded.CurrentUsage = 300
	reloaded.LastReset = budget.LastReset.Add(time.Hour)
	store.SeedBudgetConfig(ctx, budget.ID, &reloaded)

	held := store.LoadBudget(ctx, budget.ID)
	require.Equal(t, 107.0, held.CurrentUsage)
	require.Equal(t, 2000.0, held.MaxLimit)
	require.Equal(t, budget.LastReset, held.LastReset)
	require.Equal(t, 100.0, store.LastDBUsagesBudgets[budget.ID], "the unsaved $7 must still count as a local delta")

	rate := buildRateLimitWithUsage("r", 1_000_000, 200, 1_000, 20)
	store.SeedRateLimitConfig(ctx, rate.ID, rate)
	require.NoError(t, store.BumpRateLimitUsageBy(ctx, rate.ID, 11, 3))
	reloadedRate := *rate
	reloadedRate.TokenCurrentUsage, reloadedRate.RequestCurrentUsage = 900, 90
	tokenMaxLimit, requestMaxLimit := int64(2_000_000), int64(2_000)
	reloadedRate.TokenMaxLimit, reloadedRate.RequestMaxLimit = &tokenMaxLimit, &requestMaxLimit
	reloadedRate.TokenLastReset = rate.TokenLastReset.Add(time.Hour)
	reloadedRate.RequestLastReset = rate.RequestLastReset.Add(time.Hour)
	store.SeedRateLimitConfig(ctx, rate.ID, &reloadedRate)

	heldRate := store.LoadRateLimit(ctx, rate.ID)
	require.Equal(t, int64(211), heldRate.TokenCurrentUsage)
	require.Equal(t, int64(23), heldRate.RequestCurrentUsage)
	require.Equal(t, tokenMaxLimit, *heldRate.TokenMaxLimit)
	require.Equal(t, requestMaxLimit, *heldRate.RequestMaxLimit)
	require.Equal(t, rate.TokenLastReset, heldRate.TokenLastReset)
	require.Equal(t, rate.RequestLastReset, heldRate.RequestLastReset)
	require.Equal(t, int64(200), store.LastDBUsagesTokensRateLimits[rate.ID])
	require.Equal(t, int64(20), store.LastDBUsagesRequestsRateLimits[rate.ID])
}

// TestDeleteConfigRacingSeedKeepsPairs races deleting a limit against seeding it
// again. Whichever lands last decides the outcome, but the entry and its
// baselines always go together: a delete that removed the entry before taking
// the baseline lock could wipe the baseline of the entry seeded in between. The
// replacement seed carries its own values, so a surviving entry shows which
// operation produced it: a seed over the held entry keeps the held usage, so
// only a seed after the delete leaves the replacement.
func TestDeleteConfigRacingSeedKeepsPairs(t *testing.T) {
	ctx := context.Background()
	seed := func(store *LocalGovernanceStore) {
		store.SeedBudgetConfig(ctx, "b", &configstoreTables.TableBudget{ID: "b", CurrentUsage: 100})
		store.SeedRateLimitConfig(ctx, "r", &configstoreTables.TableRateLimit{ID: "r", TokenCurrentUsage: 200, RequestCurrentUsage: 20})
	}
	reseed := func(store *LocalGovernanceStore) {
		store.SeedBudgetConfig(ctx, "b", &configstoreTables.TableBudget{ID: "b", CurrentUsage: 300})
		store.SeedRateLimitConfig(ctx, "r", &configstoreTables.TableRateLimit{ID: "r", TokenCurrentUsage: 600, RequestCurrentUsage: 60})
	}
	remove := func(store *LocalGovernanceStore) {
		store.DeleteBudget(ctx, "b")
		store.DeleteRateLimit(ctx, "r")
	}

	// In order: the delete leaves nothing, and the seed after it the replacement.
	store := newBaselineStore(t)
	seed(store)
	remove(store)
	require.Nil(t, store.LoadBudget(ctx, "b"))
	require.Nil(t, store.LoadRateLimit(ctx, "r"))
	require.NotContains(t, store.LastDBUsagesBudgets, "b")
	require.NotContains(t, store.LastDBUsagesTokensRateLimits, "r")
	require.NotContains(t, store.LastDBUsagesRequestsRateLimits, "r")
	reseed(store)
	budget, rate := store.LoadBudget(ctx, "b"), store.LoadRateLimit(ctx, "r")
	require.NotNil(t, budget, "the seed after the delete did not recreate the budget")
	require.NotNil(t, rate, "the seed after the delete did not recreate the rate limit")
	require.Equal(t, 300.0, budget.CurrentUsage)
	require.Equal(t, 300.0, store.LastDBUsagesBudgets["b"])
	require.Equal(t, int64(600), rate.TokenCurrentUsage)
	require.Equal(t, int64(60), rate.RequestCurrentUsage)
	require.Equal(t, int64(600), store.LastDBUsagesTokensRateLimits["r"])
	require.Equal(t, int64(60), store.LastDBUsagesRequestsRateLimits["r"])

	for range 2000 {
		store := newBaselineStore(t)
		seed(store)
		var wg sync.WaitGroup
		start := make(chan struct{})
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			remove(store)
		}()
		go func() {
			defer wg.Done()
			<-start
			reseed(store)
		}()
		close(start)
		wg.Wait()

		lastDB, held := store.LastDBUsagesBudgets["b"]
		if budget := store.LoadBudget(ctx, "b"); budget != nil {
			require.Equal(t, 300.0, budget.CurrentUsage, "the budget survived the delete")
			require.True(t, held, "the seeded budget lost its baseline to the delete")
			require.Equal(t, budget.CurrentUsage, lastDB)
		} else {
			require.False(t, held, "the deleted budget kept its baseline")
		}
		tokens, heldTokens := store.LastDBUsagesTokensRateLimits["r"]
		requests, heldRequests := store.LastDBUsagesRequestsRateLimits["r"]
		if rate := store.LoadRateLimit(ctx, "r"); rate != nil {
			require.Equal(t, int64(600), rate.TokenCurrentUsage, "the rate limit survived the delete")
			require.Equal(t, int64(60), rate.RequestCurrentUsage, "the rate limit survived the delete")
			require.True(t, heldTokens && heldRequests, "the seeded rate limit lost its baselines to the delete")
			require.Equal(t, rate.TokenCurrentUsage, tokens)
			require.Equal(t, rate.RequestCurrentUsage, requests)
		} else {
			require.False(t, heldTokens || heldRequests, "the deleted rate limit kept its baselines")
		}
	}
}

// TestRangeOwnersVisitsTheStoredEntities checks that RangeOwners hands over the stored pointers, not
// copies, so a walk over the configuration does not duplicate it. A virtual key in its rotation grace
// period is reachable under two values but is visited once, and a model config indexed under two keys is
// visited once per key.
func TestRangeOwnersVisitsTheStoredEntities(t *testing.T) {
	gs := &LocalGovernanceStore{}
	team := &configstoreTables.TableTeam{ID: "team-1", Name: "Platform"}
	customer := &configstoreTables.TableCustomer{ID: "cust-1", Name: "Acme"}
	vk := &configstoreTables.TableVirtualKey{ID: "vk-1", Name: "key", Value: *schemas.NewSecretVar("sk-bf-new")}
	expires := time.Now().Add(time.Hour)
	vk.PreviousValue = *schemas.NewSecretVar("sk-bf-old")
	vk.PreviousValueExpiresAt = &expires
	provider := &configstoreTables.TableProvider{Name: "openai"}
	modelConfig := &configstoreTables.TableModelConfig{ID: "mc-1", ModelName: "gpt-4o"}
	gs.teams.Store(team.ID, team)
	gs.customers.Store(customer.ID, customer)
	gs.storeVirtualKey("sk-bf-new", vk)
	gs.providers.Store(provider.Name, provider)
	gs.modelConfigs.Store("gpt-4o", modelConfig)
	gs.modelConfigs.Store("gpt-4o:openai", modelConfig)
	_, underOld := gs.virtualKeys.Load("sk-bf-old")
	require.True(t, underOld, "the fixture needs the key reachable under its previous value")

	// Interface keys holding pointers compare by address, so a copy with equal contents is not found.
	visits := map[any]int{}
	gs.RangeOwners(func(owner any) { visits[owner]++ })

	require.Len(t, visits, 5)
	require.Equal(t, 1, visits[team], "team was not visited once as the stored pointer")
	require.Equal(t, 1, visits[customer], "customer was not visited once as the stored pointer")
	require.Equal(t, 1, visits[vk], "a rotating virtual key was not visited once as the stored pointer")
	require.Equal(t, 1, visits[provider], "provider was not visited once as the stored pointer")
	require.Equal(t, 2, visits[modelConfig], "a model config was not visited once per key as the stored pointer")
}

// TestChargeInWindowKeepsLateUsageInItsWindow pins the windowed charge a usage sync makes for a log row found
// late. The windows below are due but not reset yet, which is where a check followed by ChargeBudgets or
// ChargeRateLimits went wrong: the charge reset the counter first and billed the row to the next window. The
// windowed charge leaves the window where it is, and adds a row's requests in one step.
func TestChargeInWindowKeepsLateUsageInItsWindow(t *testing.T) {
	ctx := context.Background()
	store := newInlineResetStore(t, &errorHookLogger{MockLogger: NewMockLogger()})
	window := time.Now().Add(-2 * time.Hour)
	budget := buildBudgetWithUsage("b", 1000, 40, "1h")
	budget.LastReset = window
	store.budgets.Store("b", budget)
	rateLimit := buildRateLimitWithUsage("r", 1_000_000, 400, 1_000, 40)
	hour := "1h"
	rateLimit.TokenResetDuration, rateLimit.RequestResetDuration = &hour, &hour
	rateLimit.TokenLastReset, rateLimit.RequestLastReset = window, window
	store.rateLimits.Store("r", rateLimit)

	require.True(t, store.ChargeBudgetInWindow("b", 5, window))
	require.True(t, store.ChargeRateLimitInWindow("r", 7, 0, window))
	require.True(t, store.ChargeRateLimitInWindow("r", 0, 3, window))

	gotBudget := store.LoadBudget(ctx, "b")
	require.Equal(t, 45.0, gotBudget.CurrentUsage)
	require.True(t, gotBudget.LastReset.Equal(window), "the charge moved the budget's window")
	gotRateLimit := store.LoadRateLimit(ctx, "r")
	require.Equal(t, int64(407), gotRateLimit.TokenCurrentUsage)
	require.Equal(t, int64(43), gotRateLimit.RequestCurrentUsage)
	require.True(t, gotRateLimit.TokenLastReset.Equal(window), "the charge moved the token window")
	require.True(t, gotRateLimit.RequestLastReset.Equal(window), "the charge moved the request window")
}

// TestChargeInWindowSkipsAWindowThatMoved checks that a windowed charge for a window the counter has already
// left charges nothing, so late usage never lands in the window after the one it belongs to.
func TestChargeInWindowSkipsAWindowThatMoved(t *testing.T) {
	ctx := context.Background()
	store := newInlineResetStore(t, &errorHookLogger{MockLogger: NewMockLogger()})
	previous := time.Now().Add(-time.Hour)
	store.budgets.Store("b", buildBudgetWithUsage("b", 1000, 40, "1h"))
	store.rateLimits.Store("r", buildRateLimitWithUsage("r", 1_000_000, 400, 1_000, 40))

	require.False(t, store.ChargeBudgetInWindow("b", 5, previous))
	require.False(t, store.ChargeRateLimitInWindow("r", 7, 0, previous))
	require.False(t, store.ChargeRateLimitInWindow("r", 0, 3, previous))
	require.False(t, store.ChargeBudgetInWindow("missing", 5, previous))

	require.Equal(t, 40.0, store.LoadBudget(ctx, "b").CurrentUsage)
	require.Equal(t, int64(400), store.LoadRateLimit(ctx, "r").TokenCurrentUsage)
	require.Equal(t, int64(40), store.LoadRateLimit(ctx, "r").RequestCurrentUsage)
}

// TestRangeCountersVisitsEveryStoredCounter checks that RangeCounters hands each stored budget and rate limit to
// its callback once, as the stored pointer rather than a copy.
func TestRangeCountersVisitsEveryStoredCounter(t *testing.T) {
	gs := &LocalGovernanceStore{}
	budgets := []*configstoreTables.TableBudget{buildBudgetWithUsage("b1", 100, 1, "1h"), buildBudgetWithUsage("b2", 200, 2, "1d")}
	rateLimits := []*configstoreTables.TableRateLimit{buildRateLimit("r1", 1000, 10), buildRateLimit("r2", 2000, 20)}
	for _, b := range budgets {
		gs.budgets.Store(b.ID, b)
	}
	for _, r := range rateLimits {
		gs.rateLimits.Store(r.ID, r)
	}

	budgetVisits := map[*configstoreTables.TableBudget]int{}
	rateLimitVisits := map[*configstoreTables.TableRateLimit]int{}
	gs.RangeCounters(
		func(b *configstoreTables.TableBudget) { budgetVisits[b]++ },
		func(r *configstoreTables.TableRateLimit) { rateLimitVisits[r]++ },
	)

	require.Len(t, budgetVisits, len(budgets))
	for _, b := range budgets {
		require.Equal(t, 1, budgetVisits[b], "budget %s was not visited once as the stored pointer", b.ID)
	}
	require.Len(t, rateLimitVisits, len(rateLimits))
	for _, r := range rateLimits {
		require.Equal(t, 1, rateLimitVisits[r], "rate limit %s was not visited once as the stored pointer", r.ID)
	}
}

// TestSetBudgetUsageInMemoryInstallsUsageAndBaseline checks that SetBudgetUsageInMemory sets both the current
// usage and the database baseline, so the node contributes no delta, leaves the reset boundary where it was,
// and moves the reset generation so an older dump cannot write the old value back. An unknown budget reports
// false.
func TestSetBudgetUsageInMemoryInstallsUsageAndBaseline(t *testing.T) {
	ctx := context.Background()
	store := newInlineResetStore(t, &errorHookLogger{MockLogger: NewMockLogger()})
	boundary := time.Now().Add(-30 * time.Minute)
	budget := buildBudgetWithUsage("b", 1000, 40, "1h")
	budget.LastReset = boundary
	store.budgets.Store("b", budget)
	store.LastDBUsagesBudgets["b"] = 35
	genBefore := store.budgetResetGensSnapshot()["b"]

	require.True(t, store.SetBudgetUsageInMemory(ctx, "b", 12.5))

	got := store.LoadBudget(ctx, "b")
	require.Equal(t, 12.5, got.CurrentUsage)
	require.True(t, got.LastReset.Equal(boundary), "setting usage moved the reset boundary")
	store.LastDBUsagesBudgetsMu.RLock()
	baseline := store.LastDBUsagesBudgets["b"]
	store.LastDBUsagesBudgetsMu.RUnlock()
	require.Equal(t, 12.5, baseline)
	require.Greater(t, store.budgetResetGensSnapshot()["b"], genBefore, "setting usage did not move the reset generation")

	require.False(t, store.SetBudgetUsageInMemory(ctx, "missing", 1))
}

// TestSetRateLimitUsageInMemoryInstallsUsageAndBaseline checks that SetRateLimitUsageInMemory sets the current
// usage and database baseline of each dimension it is given, leaves both window boundaries where they were, and
// leaves a dimension passed a negative value untouched, usage and baseline alike. An unknown rate limit reports
// false.
func TestSetRateLimitUsageInMemoryInstallsUsageAndBaseline(t *testing.T) {
	ctx := context.Background()
	tokenBoundary := time.Now().Add(-40 * time.Second)
	requestBoundary := time.Now().Add(-20 * time.Second)

	for _, tc := range []struct {
		name                     string
		tokens, requests         int64
		wantTokens, wantRequests int64
	}{
		{name: "both", tokens: 70, requests: 7, wantTokens: 70, wantRequests: 7},
		{name: "tokens only", tokens: 70, requests: -1, wantTokens: 70, wantRequests: 40},
		{name: "requests only", tokens: -1, requests: 7, wantTokens: 400, wantRequests: 7},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newInlineResetStore(t, &errorHookLogger{MockLogger: NewMockLogger()})
			rateLimit := buildRateLimitWithUsage("r", 1_000_000, 400, 1_000, 40)
			rateLimit.TokenLastReset, rateLimit.RequestLastReset = tokenBoundary, requestBoundary
			store.rateLimits.Store("r", rateLimit)
			store.LastDBUsagesTokensRateLimits["r"] = 400
			store.LastDBUsagesRequestsRateLimits["r"] = 40

			require.True(t, store.SetRateLimitUsageInMemory(ctx, "r", tc.tokens, tc.requests))

			got := store.LoadRateLimit(ctx, "r")
			require.Equal(t, tc.wantTokens, got.TokenCurrentUsage)
			require.Equal(t, tc.wantRequests, got.RequestCurrentUsage)
			require.True(t, got.TokenLastReset.Equal(tokenBoundary), "setting usage moved the token window")
			require.True(t, got.RequestLastReset.Equal(requestBoundary), "setting usage moved the request window")
			store.LastDBUsagesRateLimitsRequestsMu.Lock()
			store.LastDBUsagesRateLimitsTokensMu.Lock()
			tokenBaseline := store.LastDBUsagesTokensRateLimits["r"]
			requestBaseline := store.LastDBUsagesRequestsRateLimits["r"]
			store.LastDBUsagesRateLimitsTokensMu.Unlock()
			store.LastDBUsagesRateLimitsRequestsMu.Unlock()
			require.Equal(t, tc.wantTokens, tokenBaseline)
			require.Equal(t, tc.wantRequests, requestBaseline)

			require.False(t, store.SetRateLimitUsageInMemory(ctx, "missing", 1, 1))
		})
	}
}
