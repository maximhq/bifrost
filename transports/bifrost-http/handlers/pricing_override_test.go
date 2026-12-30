package handlers

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/framework/modelcatalog"
	"github.com/maximhq/bifrost/plugins/governance"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

type pricingOverrideTestGovernanceManager struct{}

func (pricingOverrideTestGovernanceManager) GetGovernanceData(ctx context.Context) *governance.GovernanceData {
	return nil
}

// OverlayLiveUsage changes nothing: the fake has no governance store.
func (pricingOverrideTestGovernanceManager) OverlayLiveUsage(context.Context, [][]configstoreTables.TableBudget, []*configstoreTables.TableRateLimit) bool {
	return false
}
func (pricingOverrideTestGovernanceManager) ResetBudgetUsageInMemory(context.Context, BudgetUsageResetOwner, []string) error {
	return nil
}
func (pricingOverrideTestGovernanceManager) AdoptCalendarAlignmentInMemory(context.Context, BudgetUsageResetOwner, []string, []string) error {
	return nil
}

// ReloadVirtualKey reloads nothing.
func (pricingOverrideTestGovernanceManager) ReloadVirtualKey(context.Context, string, ...livestore.RefreshOption) error {
	return nil
}

// RemoveVirtualKey does nothing.
func (pricingOverrideTestGovernanceManager) RemoveVirtualKey(context.Context, string) error {
	return nil
}

// ReloadTeam reloads nothing.
func (pricingOverrideTestGovernanceManager) ReloadTeam(context.Context, string, ...livestore.RefreshOption) error {
	return nil
}

// RemoveTeam does nothing.
func (pricingOverrideTestGovernanceManager) RemoveTeam(context.Context, string) error {
	return nil
}

// ReloadCustomer reloads nothing.
func (pricingOverrideTestGovernanceManager) ReloadCustomer(context.Context, string, ...livestore.RefreshOption) error {
	return nil
}

// RemoveCustomer does nothing.
func (pricingOverrideTestGovernanceManager) RemoveCustomer(context.Context, string) error {
	return nil
}

// ReloadModelConfig reloads nothing.
func (pricingOverrideTestGovernanceManager) ReloadModelConfig(context.Context, string, ...livestore.RefreshOption) error {
	return nil
}
func (pricingOverrideTestGovernanceManager) RemoveModelConfig(context.Context, string) error {
	return nil
}
func (pricingOverrideTestGovernanceManager) ReloadPricingOverride(context.Context, string, ...livestore.RefreshOption) error {
	return nil
}
func (pricingOverrideTestGovernanceManager) RemovePricingOverride(context.Context, string) error {
	return nil
}

func setupPricingOverrideHandlerStore(t *testing.T) configstore.ConfigStore {
	t.Helper()

	dbPath := t.TempDir() + "/config.db"
	store, err := configstore.NewConfigStore(context.Background(), &configstore.Config{
		Enabled: true,
		Type:    configstore.ConfigStoreTypeSQLite,
		Config: &configstore.SQLiteConfig{
			Path: dbPath,
		},
	}, &mockLogger{})
	require.NoError(t, err)

	t.Cleanup(func() {
		_ = os.Remove(dbPath)
	})
	return store
}

// storeKeyLimit stores the budgets and the rate limit of a virtual key's model config as the limit they are, with its ID,
// and with the usage, the period and the raise each of them has. A period without a budget has the rate limit's ID.
func storeKeyLimit(t testing.TB, store configstore.ConfigStore, mc *configstoreTables.TableModelConfig) {
	t.Helper()
	db := store.DB()
	require.NoError(t, db.Create(&configstoreTables.TableLimit{
		ID: mc.ID, Scope: mc.Scope, ScopeID: mc.ScopeID, Provider: mc.Provider, Model: mc.ModelName, CalendarAligned: mc.CalendarAligned,
	}).Error)
	config := configstoreTables.LimitFromV2(configstoreTables.V2LimitSource{CalendarAligned: mc.CalendarAligned, Budgets: mc.Budgets, RateLimit: mc.RateLimit})
	for _, w := range config.Windows {
		counter, created := configstoreTables.TableLimitCounter{WindowID: w.ID}, time.Now()
		if w.ID == "" {
			counter.WindowID = mc.RateLimit.ID
		}
		var raise *configstoreTables.TableLimitOverride
		for _, b := range mc.Budgets {
			if b.ID != w.ID {
				continue
			}
			counter.Cost = b.CurrentUsage
			if !b.CreatedAt.IsZero() {
				created = b.CreatedAt
			}
			if !b.LastReset.IsZero() {
				counter.WindowStart = &b.LastReset
			}
			if b.OverrideMode != "" {
				raise = &configstoreTables.TableLimitOverride{WindowID: w.ID, Amount: b.OverrideAmount, Mode: b.OverrideMode, CyclesRemaining: b.OverrideCyclesRemaining, CyclesTotal: b.OverrideCyclesTotal}
			}
		}
		if w.Tokens != nil {
			counter.Tokens = mc.RateLimit.TokenCurrentUsage
		}
		if w.Requests != nil {
			counter.Requests = mc.RateLimit.RequestCurrentUsage
		}
		require.NoError(t, db.Omit("Limit").Create(&configstoreTables.TableLimitWindow{
			ID: counter.WindowID, LimitID: mc.ID, ResetPeriod: w.Reset, ResetConfig: w.ResetConfig, MaxCost: w.Cost, MaxTokens: w.Tokens, MaxRequests: w.Requests, CreatedAt: created,
		}).Error)
		if counter.WindowStart == nil {
			counter.WindowStart = &created
		}
		require.NoError(t, db.Create(&counter).Error)
		if raise != nil {
			require.NoError(t, db.Omit("Window").Create(raise).Error)
		}
	}
}

// keyBudget reads the budget with an ID of a virtual key, of any of its limits.
func keyBudget(t testing.TB, store configstore.ConfigStore, keyID, id string) configstoreTables.TableBudget {
	t.Helper()
	configs, err := store.GetModelConfigsByScopeAndScopeIDs(context.Background(), configstoreTables.ModelConfigScopeVirtualKey, []string{keyID})
	require.NoError(t, err)
	for _, mc := range configs {
		for _, b := range mc.Budgets {
			if b.ID == id {
				return b
			}
		}
	}
	require.Failf(t, "no such budget", "%s of key %s", id, keyID)
	return configstoreTables.TableBudget{}
}

func newTestRequestCtx(body string) *fasthttp.RequestCtx {
	var req fasthttp.Request
	req.SetBodyString(body)

	ctx := &fasthttp.RequestCtx{}
	ctx.Init(&req, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 12345}, nil)
	return ctx
}

func TestUpdatePricingOverride_ReplacesFullBody(t *testing.T) {
	SetLogger(&mockLogger{})
	store := setupPricingOverrideHandlerStore(t)
	handler := &GovernanceHandler{
		configStore: store,
		manager:     pricingOverrideTestGovernanceManager{},
	}

	now := time.Now().UTC()
	override := configstoreTables.TablePricingOverride{
		ID:               "override-1",
		Name:             "Original",
		ScopeKind:        string(modelcatalog.ScopeKindGlobal),
		MatchType:        string(modelcatalog.MatchTypeExact),
		Pattern:          "gpt-4.1",
		CreatedAt:        now,
		UpdatedAt:        now,
		PricingPatchJSON: `{"input_cost_per_token":1,"output_cost_per_token":2}`,
		RequestTypes:     []schemas.RequestType{schemas.ChatCompletionRequest},
	}
	require.NoError(t, store.CreatePricingOverride(context.Background(), &override))

	// Patch replaces in full: send only input_cost_per_token.
	// output_cost_per_token must be absent from the stored patch afterwards,
	// confirming full-replace (not merge) semantics.
	body := `{
		"name":"Updated",
		"scope_kind":"global",
		"match_type":"exact",
		"pattern":"gpt-4.1",
		"request_types":["chat_completion"],
		"patch":{"input_cost_per_token":1.5}
	}`
	ctx := newTestRequestCtx(body)
	ctx.SetUserValue("id", override.ID)

	handler.updatePricingOverride(ctx)

	require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))

	stored, err := store.GetPricingOverrideByID(context.Background(), override.ID)
	require.NoError(t, err)
	assert.Equal(t, "Updated", stored.Name)

	var patch modelcatalog.PricingOptions
	require.NoError(t, json.Unmarshal([]byte(stored.PricingPatchJSON), &patch))
	// Sent field must reflect the new value.
	require.NotNil(t, patch.InputCostPerToken)
	assert.Equal(t, 1.5, *patch.InputCostPerToken)
	// Omitted field must be cleared — patch is always fully replaced, not merged.
	assert.Nil(t, patch.OutputCostPerToken)
	assert.Empty(t, stored.ConfigHash)
}

func TestUpdatePricingOverride_CacheCreationAbove12hrFields(t *testing.T) {
	SetLogger(&mockLogger{})
	store := setupPricingOverrideHandlerStore(t)
	handler := &GovernanceHandler{configStore: store, manager: pricingOverrideTestGovernanceManager{}}

	now := time.Now().UTC()
	override := configstoreTables.TablePricingOverride{
		ID: "override-1hr", Name: "12h", ScopeKind: string(modelcatalog.ScopeKindGlobal),
		MatchType: string(modelcatalog.MatchTypeExact), Pattern: "gpt-5.6-sol", CreatedAt: now, UpdatedAt: now,
		PricingPatchJSON: `{"input_cost_per_token":1}`, RequestTypes: []schemas.RequestType{schemas.ResponsesRequest},
	}
	require.NoError(t, store.CreatePricingOverride(context.Background(), &override))

	cases := []struct {
		key  string
		want float64
		get  func(modelcatalog.PricingOptions) *float64
	}{
		{"cache_creation_input_token_cost_above_12hr", 0.00001, func(p modelcatalog.PricingOptions) *float64 { return p.CacheCreationInputTokenCostAbove12hr }},
		{"cache_creation_input_token_cost_above_12hr_above_272k_tokens", 0.00002, func(p modelcatalog.PricingOptions) *float64 {
			return p.CacheCreationInputTokenCostAbove12hrAbove272kTokens
		}},
		{"cache_creation_input_token_cost_above_12hr_priority", 0.00003, func(p modelcatalog.PricingOptions) *float64 { return p.CacheCreationInputTokenCostAbove12hrPriority }},
		{"cache_creation_input_token_cost_above_12hr_above_272k_tokens_priority", 0.00004, func(p modelcatalog.PricingOptions) *float64 {
			return p.CacheCreationInputTokenCostAbove12hrAbove272kTokensPriority
		}},
		{"cache_creation_input_token_cost_above_12hr_flex", 0.000005, func(p modelcatalog.PricingOptions) *float64 { return p.CacheCreationInputTokenCostAbove12hrFlex }},
		{"cache_creation_input_token_cost_above_12hr_above_272k_tokens_flex", 0.00001, func(p modelcatalog.PricingOptions) *float64 {
			return p.CacheCreationInputTokenCostAbove12hrAbove272kTokensFlex
		}},
		{"cache_creation_input_token_cost_above_12hr_ultrafast", 0.00015, func(p modelcatalog.PricingOptions) *float64 { return p.CacheCreationInputTokenCostAbove12hrUltrafast }},
		{"cache_creation_input_token_cost_above_12hr_above_272k_tokens_ultrafast", 0.0003, func(p modelcatalog.PricingOptions) *float64 {
			return p.CacheCreationInputTokenCostAbove12hrAbove272kTokensUltrafast
		}},
	}
	for _, tc := range cases {
		t.Run(tc.key, func(t *testing.T) {
			ctx := newTestRequestCtx(`{"patch":{"` + tc.key + `":` + strconv.FormatFloat(tc.want, 'g', -1, 64) + `}}`)
			ctx.SetUserValue("id", override.ID)
			handler.updatePricingOverride(ctx)
			require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))

			stored, err := store.GetPricingOverrideByID(context.Background(), override.ID)
			require.NoError(t, err)
			var patch modelcatalog.PricingOptions
			require.NoError(t, json.Unmarshal([]byte(stored.PricingPatchJSON), &patch))
			got := tc.get(patch)
			require.NotNil(t, got, stored.PricingPatchJSON)
			assert.Equal(t, tc.want, *got)
		})
	}
}

func (pricingOverrideTestGovernanceManager) ModelConfigIndexKey(model string, provider *string) string {
	return governance.CanonicalModelConfigName(model, provider)
}
