package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

// seedBudgetSortVK stores a key whose top-level budgets live on its VK-scoped model config, as the
// create path writes them.
func seedBudgetSortVK(t testing.TB, h *GovernanceHandler, id string, budgets ...configstoreTables.TableBudget) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, h.configStore.CreateVirtualKey(ctx, &configstoreTables.TableVirtualKey{
		ID: id, Name: id, Value: *schemas.NewSecretVar("sk-bf-" + id), IsActive: new(true),
	}))
	if len(budgets) == 0 {
		return
	}
	scopeID := id
	require.NoError(t, h.configStore.CreateModelConfig(ctx, &configstoreTables.TableModelConfig{
		ID: "mc-" + id, ModelName: configstoreTables.ModelConfigAllModels, Scope: configstoreTables.ModelConfigScopeVirtualKey, ScopeID: &scopeID,
		Budgets: budgets,
	}))
}

func listVKIDsSorted(t testing.TB, h *GovernanceHandler, query string) ([]string, int) {
	t.Helper()
	// Init gives the context a server: the list reads 10,000 rows in one transaction, which waits
	// on Done(), and a bare RequestCtx never answers it.
	var req fasthttp.Request
	req.SetRequestURI("/api/governance/virtual-keys?" + query)
	ctx := &fasthttp.RequestCtx{}
	ctx.Init(&req, nil, nil)
	h.getVirtualKeys(ctx)
	require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))
	var resp struct {
		VirtualKeys []struct {
			ID string `json:"id"`
		} `json:"virtual_keys"`
		TotalCount int `json:"total_count"`
	}
	require.NoError(t, json.Unmarshal(ctx.Response.Body(), &resp))
	ids := make([]string, len(resp.VirtualKeys))
	for i, vk := range resp.VirtualKeys {
		ids[i] = vk.ID
	}
	return ids, resp.TotalCount
}

func TestGetVirtualKeys_SortByBudgetUsesShownBudgets(t *testing.T) {
	store := newTestConfigStore(t)
	h := &GovernanceHandler{configStore: store}

	// 90% used.
	seedBudgetSortVK(t, h, "vk-a", configstoreTables.TableBudget{ID: "b-a", MaxLimit: 100, CurrentUsage: 90, ResetDuration: "1M"})
	// 50% used, the most dollars spent.
	seedBudgetSortVK(t, h, "vk-b", configstoreTables.TableBudget{ID: "b-b", MaxLimit: 1000, CurrentUsage: 500, ResetDuration: "1M"})
	// $9 of $10 would be 90%, but a $90 override lifts the limit to $100: 9%.
	seedBudgetSortVK(t, h, "vk-c", configstoreTables.TableBudget{
		ID: "b-c", MaxLimit: 10, CurrentUsage: 9, ResetDuration: "1M",
		OverrideAmount: 90, OverrideMode: configstoreTables.BudgetOverrideModeForever,
	})
	// No budget.
	seedBudgetSortVK(t, h, "vk-d")
	// Own budget unused, but an access profile governs it at 80%.
	seedBudgetSortVK(t, h, "vk-e", configstoreTables.TableBudget{ID: "b-e", MaxLimit: 100, CurrentUsage: 0, ResetDuration: "1M"})
	// Two budgets: the fuller one decides.
	seedBudgetSortVK(t, h, "vk-f",
		configstoreTables.TableBudget{ID: "b-f-day", MaxLimit: 10, CurrentUsage: 7, ResetDuration: "1d"},
		configstoreTables.TableBudget{ID: "b-f-month", MaxLimit: 1000, CurrentUsage: 7, ResetDuration: "1M"},
	)

	h.externalGovernanceBatchResolver = func(_ context.Context, _ []*configstoreTables.TableVirtualKey) (map[string]ExternalGovernance, error) {
		return map[string]ExternalGovernance{
			"vk-e": {Budgets: []configstoreTables.TableBudget{{ID: "b-profile", MaxLimit: 100, CurrentUsage: 80, ResetDuration: "1M"}}},
		}, nil
	}

	ids, total := listVKIDsSorted(t, h, "sort_by=budget_used&order=desc&limit=25")
	require.Equal(t, 6, total)
	require.Equal(t, []string{"vk-a", "vk-e", "vk-f", "vk-b", "vk-c", "vk-d"}, ids)

	ids, _ = listVKIDsSorted(t, h, "sort_by=budget_used&order=asc&limit=25")
	require.Equal(t, []string{"vk-c", "vk-b", "vk-f", "vk-e", "vk-a", "vk-d"}, ids, "keys without a budget stay last")

	ids, total = listVKIDsSorted(t, h, "sort_by=budget_used&order=desc&limit=2&offset=1")
	require.Equal(t, 6, total)
	require.Equal(t, []string{"vk-e", "vk-f"}, ids)

	ids, _ = listVKIDsSorted(t, h, "sort_by=budget_spent&order=desc&limit=25")
	require.Equal(t, []string{"vk-b", "vk-a", "vk-e", "vk-c", "vk-f", "vk-d"}, ids, "amount spent leads")

	ids, _ = listVKIDsSorted(t, h, "sort_by=budget_spent&order=asc&limit=25")
	require.Equal(t, []string{"vk-f", "vk-c", "vk-e", "vk-a", "vk-b", "vk-d"}, ids)

	ids, _ = listVKIDsSorted(t, h, "sort_by=budget_limit&order=desc&limit=25")
	require.Equal(t, []string{"vk-b", "vk-f", "vk-a", "vk-e", "vk-c", "vk-d"}, ids, "largest limit with its override, then most spent")

	ids, total = listVKIDsSorted(t, h, "sort_by=budget_used&order=desc&limit=25&search=vk-a")
	require.Equal(t, 1, total)
	require.Equal(t, []string{"vk-a"}, ids)
}

func TestGetVirtualKeys_SortByBudgetFallsBackToPerKeyResolver(t *testing.T) {
	store := newTestConfigStore(t)
	h := &GovernanceHandler{configStore: store}
	seedBudgetSortVK(t, h, "vk-own", configstoreTables.TableBudget{ID: "b-own", MaxLimit: 100, CurrentUsage: 50, ResetDuration: "1M"})
	seedBudgetSortVK(t, h, "vk-managed", configstoreTables.TableBudget{ID: "b-mirror", MaxLimit: 100, CurrentUsage: 0, ResetDuration: "1M"})
	h.externalQuotaBudgetResolver = func(_ context.Context, vk *configstoreTables.TableVirtualKey) (*ExternalQuotaBudgetResult, error) {
		if vk.ID != "vk-managed" {
			return nil, nil
		}
		return &ExternalQuotaBudgetResult{Managed: true, Budgets: []SourcedBudget{{TableBudget: configstoreTables.TableBudget{ID: "b-p", MaxLimit: 100, CurrentUsage: 75}}}}, nil
	}

	ids, _ := listVKIDsSorted(t, h, "sort_by=budget_used&order=desc")
	require.Equal(t, []string{"vk-managed", "vk-own"}, ids)
}

func TestGetVirtualKeys_SortByBudgetFallsBackToPerKeyResolverWhenBatchFails(t *testing.T) {
	store := newTestConfigStore(t)
	h := &GovernanceHandler{configStore: store}
	seedBudgetSortVK(t, h, "vk-own", configstoreTables.TableBudget{ID: "b-own", MaxLimit: 100, CurrentUsage: 50, ResetDuration: "1M"})
	seedBudgetSortVK(t, h, "vk-managed", configstoreTables.TableBudget{ID: "b-mirror", MaxLimit: 100, CurrentUsage: 0, ResetDuration: "1M"})
	h.externalGovernanceBatchResolver = func(_ context.Context, _ []*configstoreTables.TableVirtualKey) (map[string]ExternalGovernance, error) {
		return nil, errors.New("profile store unavailable")
	}
	h.externalQuotaBudgetResolver = func(_ context.Context, vk *configstoreTables.TableVirtualKey) (*ExternalQuotaBudgetResult, error) {
		if vk.ID != "vk-managed" {
			return nil, nil
		}
		return &ExternalQuotaBudgetResult{Managed: true, Budgets: []SourcedBudget{{TableBudget: configstoreTables.TableBudget{ID: "b-p", MaxLimit: 100, CurrentUsage: 75}}}}, nil
	}

	ids, _ := listVKIDsSorted(t, h, "sort_by=budget_used&order=desc")
	require.Equal(t, []string{"vk-managed", "vk-own"}, ids, "a failed batch read still sorts by what the per-key resolver shows")
}

func TestGetVirtualKeys_UsageSortExportClampsHugeLimit(t *testing.T) {
	store := newTestConfigStore(t)
	h := &GovernanceHandler{configStore: store}
	seedBudgetSortVK(t, h, "vk-a", configstoreTables.TableBudget{ID: "b-a", MaxLimit: 100, CurrentUsage: 90, ResetDuration: "1M"})
	seedBudgetSortVK(t, h, "vk-b", configstoreTables.TableBudget{ID: "b-b", MaxLimit: 100, CurrentUsage: 10, ResetDuration: "1M"})

	ids, total := listVKIDsSorted(t, h, "sort_by=budget_used&order=desc&export=true&offset=1&limit="+strconv.FormatInt(math.MaxInt64, 10))
	require.Equal(t, 2, total)
	require.Equal(t, []string{"vk-b"}, ids)
}

// BenchmarkGetVirtualKeys_UsageSort lists one page of 1,000 keys sorted by budget usage, where the
// whole matching set is read, hydrated and sorted per request, against the same page sorted by name
// in SQL.
func BenchmarkGetVirtualKeys_UsageSort(b *testing.B) {
	store := newTestConfigStore(b)
	h := &GovernanceHandler{configStore: store}
	for i := range 1000 {
		id := fmt.Sprintf("vk-%04d", i)
		seedBudgetSortVK(b, h, id, configstoreTables.TableBudget{ID: "b-" + id, MaxLimit: 100, CurrentUsage: float64(i % 100), ResetDuration: "1M"})
	}
	for _, sortBy := range []string{"budget_used", "budget_limit", "name"} {
		b.Run(sortBy, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				listVKIDsSorted(b, h, "sort_by="+sortBy+"&order=desc&limit=25&offset=100")
			}
		})
	}
}

// seedRateLimitSortVK stores a key whose rate limit lives on its VK-scoped model config.
func seedRateLimitSortVK(t *testing.T, h *GovernanceHandler, id string, rl *configstoreTables.TableRateLimit) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, h.configStore.CreateVirtualKey(ctx, &configstoreTables.TableVirtualKey{
		ID: id, Name: id, Value: *schemas.NewSecretVar("sk-bf-" + id), IsActive: new(true),
	}))
	if rl == nil {
		return
	}
	require.NoError(t, h.configStore.CreateRateLimit(ctx, rl))
	scopeID := id
	require.NoError(t, h.configStore.CreateModelConfig(ctx, &configstoreTables.TableModelConfig{
		ID: "mc-" + id, ModelName: configstoreTables.ModelConfigAllModels, Scope: configstoreTables.ModelConfigScopeVirtualKey, ScopeID: &scopeID,
		RateLimitID: &rl.ID,
	}))
}

func tokenLimit(id string, used, limit int64) *configstoreTables.TableRateLimit {
	return &configstoreTables.TableRateLimit{ID: id, TokenMaxLimit: &limit, TokenResetDuration: new("1m"), TokenCurrentUsage: used}
}

func requestLimit(id string, used, limit int64) *configstoreTables.TableRateLimit {
	return &configstoreTables.TableRateLimit{ID: id, RequestMaxLimit: &limit, RequestResetDuration: new("1m"), RequestCurrentUsage: used}
}

func TestGetVirtualKeys_SortByRateLimitUsesShownRateLimit(t *testing.T) {
	store := newTestConfigStore(t)
	h := &GovernanceHandler{configStore: store}

	// Tokens 90%, no request limit.
	seedRateLimitSortVK(t, h, "vk-a", tokenLimit("rl-a", 900, 1000))
	// Tokens 5%, requests 50%: the fuller bar decides the share.
	both := tokenLimit("rl-b", 5000, 100000)
	both.RequestMaxLimit, both.RequestResetDuration, both.RequestCurrentUsage = new(int64(100)), new("1m"), 50
	seedRateLimitSortVK(t, h, "vk-b", both)
	// Requests 10%, no token limit.
	seedRateLimitSortVK(t, h, "vk-c", requestLimit("rl-c", 10, 100))
	// No rate limit.
	seedRateLimitSortVK(t, h, "vk-d", nil)
	// Own tokens unused, but an access profile governs it with requests at 70%.
	seedRateLimitSortVK(t, h, "vk-e", tokenLimit("rl-e", 0, 1000))

	h.externalGovernanceBatchResolver = func(_ context.Context, _ []*configstoreTables.TableVirtualKey) (map[string]ExternalGovernance, error) {
		return map[string]ExternalGovernance{"vk-e": {RateLimit: requestLimit("rl-profile", 70, 100)}}, nil
	}

	ids, total := listVKIDsSorted(t, h, "sort_by=rate_limit_used&order=desc")
	require.Equal(t, 5, total)
	require.Equal(t, []string{"vk-a", "vk-e", "vk-b", "vk-c", "vk-d"}, ids)

	ids, _ = listVKIDsSorted(t, h, "sort_by=rate_limit_used&order=asc")
	require.Equal(t, []string{"vk-c", "vk-b", "vk-e", "vk-a", "vk-d"}, ids, "keys without a rate limit stay last")

	ids, _ = listVKIDsSorted(t, h, "sort_by=rate_limit_tokens&order=desc")
	require.Equal(t, []string{"vk-b", "vk-a", "vk-c", "vk-d", "vk-e"}, ids, "keys without a token limit go last")

	ids, _ = listVKIDsSorted(t, h, "sort_by=rate_limit_token_limit&order=desc")
	require.Equal(t, []string{"vk-b", "vk-a", "vk-c", "vk-d", "vk-e"}, ids, "largest token limit first; keys without one, vk-e's profile included, last")

	ids, _ = listVKIDsSorted(t, h, "sort_by=rate_limit_request_limit&order=asc")
	require.Equal(t, []string{"vk-c", "vk-b", "vk-e", "vk-a", "vk-d"}, ids, "equal request limits order by requests used")

	ids, _ = listVKIDsSorted(t, h, "sort_by=rate_limit_requests&order=desc")
	require.Equal(t, []string{"vk-e", "vk-b", "vk-c", "vk-a", "vk-d"}, ids, "keys without a request limit go last")
}

func TestGetVirtualKeys_SortByBudgetLimitCountsTheOverride(t *testing.T) {
	store := newTestConfigStore(t)
	h := &GovernanceHandler{configStore: store}
	seedBudgetSortVK(t, h, "vk-fifty", configstoreTables.TableBudget{ID: "b-fifty", MaxLimit: 50, ResetDuration: "1M"})
	// $10 on its own, but a $90 override lifts it to $100, above the $50 key.
	seedBudgetSortVK(t, h, "vk-lifted", configstoreTables.TableBudget{
		ID: "b-lifted", MaxLimit: 10, ResetDuration: "1M",
		OverrideAmount: 90, OverrideMode: configstoreTables.BudgetOverrideModeForever,
	})

	ids, _ := listVKIDsSorted(t, h, "sort_by=budget_limit&order=desc")
	require.Equal(t, []string{"vk-lifted", "vk-fifty"}, ids)
	ids, _ = listVKIDsSorted(t, h, "sort_by=budget_limit&order=asc")
	require.Equal(t, []string{"vk-fifty", "vk-lifted"}, ids)
}

func TestGetVirtualKeys_SortByRateLimitMaxIgnoresUsageOrder(t *testing.T) {
	store := newTestConfigStore(t)
	h := &GovernanceHandler{configStore: store}

	// Limit order and usage order disagree in both dimensions: the largest limit is the least used.
	big := tokenLimit("rl-big", 10, 100000)
	big.RequestMaxLimit, big.RequestResetDuration, big.RequestCurrentUsage = new(int64(1000)), new("1m"), 1
	seedRateLimitSortVK(t, h, "vk-big", big)
	mid := tokenLimit("rl-mid", 500, 5000)
	mid.RequestMaxLimit, mid.RequestResetDuration, mid.RequestCurrentUsage = new(int64(500)), new("1m"), 40
	seedRateLimitSortVK(t, h, "vk-mid", mid)
	small := tokenLimit("rl-small", 900, 1000)
	small.RequestMaxLimit, small.RequestResetDuration, small.RequestCurrentUsage = new(int64(100)), new("1m"), 90
	seedRateLimitSortVK(t, h, "vk-small", small)

	ids, _ := listVKIDsSorted(t, h, "sort_by=rate_limit_tokens&order=desc")
	require.Equal(t, []string{"vk-small", "vk-mid", "vk-big"}, ids, "the usage sort runs the other way")

	ids, _ = listVKIDsSorted(t, h, "sort_by=rate_limit_token_limit&order=desc")
	require.Equal(t, []string{"vk-big", "vk-mid", "vk-small"}, ids)
	ids, _ = listVKIDsSorted(t, h, "sort_by=rate_limit_token_limit&order=asc")
	require.Equal(t, []string{"vk-small", "vk-mid", "vk-big"}, ids)

	ids, _ = listVKIDsSorted(t, h, "sort_by=rate_limit_request_limit&order=desc")
	require.Equal(t, []string{"vk-big", "vk-mid", "vk-small"}, ids)
	ids, _ = listVKIDsSorted(t, h, "sort_by=rate_limit_request_limit&order=asc")
	require.Equal(t, []string{"vk-small", "vk-mid", "vk-big"}, ids)
}
