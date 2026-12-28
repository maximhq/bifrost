package registry

import (
	"context"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/stretchr/testify/require"
)

// budgetsByID keys budget records by ID.
func budgetsByID(rows []*Budget) map[string]*Budget {
	out := make(map[string]*Budget, len(rows))
	for _, b := range rows {
		out[b.ID] = b
	}
	return out
}

// rateLimitsByID keys rate limit records by ID.
func rateLimitsByID(rows []*RateLimit) map[string]*RateLimit {
	out := make(map[string]*RateLimit, len(rows))
	for _, r := range rows {
		out[r.ID] = r
	}
	return out
}

// TestFromConfigJoins checks how config.json is turned into records for a gateway with no config
// store: each holder's nested budgets and rate limit, a listed limit replacing a nested one with its
// ID, a team picking up listed budgets naming it, a model config falling back to listed budgets
// naming it only when it nests none, configured providers in name order, calendar flags from the holder, and listed limits nothing holds still loaded, with no
// holder and the flag off.
func TestFromConfigJoins(t *testing.T) {
	listedCustomerBudget := tables.TableBudget{ID: "b-cust", MaxLimit: 99, ResetDuration: "1d"}
	cfg := &configstore.GovernanceConfig{
		Budgets: []tables.TableBudget{
			listedCustomerBudget,
			{ID: "b-team-listed", MaxLimit: 7, ResetDuration: "1d", TeamID: ptr("team-1")},
			{ID: "b-mc-listed", MaxLimit: 8, ResetDuration: "1d", ModelConfigID: ptr("mc-2")},
			{ID: "b-mc-ignored", MaxLimit: 9, ResetDuration: "1d", ModelConfigID: ptr("mc-1")},
			{ID: "b-prov", MaxLimit: 10, ResetDuration: "1M"},
			{ID: "b-unheld", MaxLimit: 11, ResetDuration: "1d"},
		},
		RateLimits: []tables.TableRateLimit{
			{ID: "rl-cust", RequestMaxLimit: ptr(int64(99))},
			{ID: "rl-prov", RequestMaxLimit: ptr(int64(10))},
			{ID: "rl-unheld", RequestMaxLimit: ptr(int64(11))},
		},
		Customers: []tables.TableCustomer{{
			ID: "cust-1", Name: "Acme", CalendarAligned: true,
			Budgets:     []tables.TableBudget{{ID: "b-cust", MaxLimit: 1, ResetDuration: "1d"}},
			RateLimitID: ptr("rl-cust"), RateLimit: &tables.TableRateLimit{ID: "rl-cust", RequestMaxLimit: ptr(int64(1))},
		}},
		Teams: []tables.TableTeam{{
			ID: "team-1", Name: "Platform", CustomerID: ptr("cust-1"),
			Budgets:     []tables.TableBudget{{ID: "b-team", MaxLimit: 2, ResetDuration: "1d"}},
			RateLimitID: ptr("rl-team"), RateLimit: &tables.TableRateLimit{ID: "rl-team", RequestMaxLimit: ptr(int64(2))},
		}},
		ModelConfigs: []tables.TableModelConfig{
			{ID: "mc-1", ModelName: "gpt-4o", Scope: tables.ModelConfigScopeProject, ScopeID: ptr("p-1"), CalendarAligned: true, Budgets: []tables.TableBudget{{ID: "b-mc1", MaxLimit: 3, ResetDuration: "1d"}}},
			{ID: "mc-2", ModelName: "gpt-4o-mini", Scope: tables.ModelConfigScopeProject, ScopeID: ptr("p-1"), RateLimitID: ptr("rl-missing")},
		},
		Providers: []tables.TableProvider{
			{Name: "openai", BudgetID: ptr("b-prov"), RateLimitID: ptr("rl-prov")},
			{Name: "anthropic", BudgetID: ptr("b-anth"), Budget: &tables.TableBudget{ID: "b-anth", MaxLimit: 12, ResetDuration: "1d"}},
		},
		VirtualKeys: []tables.TableVirtualKey{{
			ID: "vk-1", Name: "file key", Value: *schemas.NewSecretVar("sk-file"), CalendarAligned: true,
			Budgets:     []tables.TableBudget{{ID: "b-vk", MaxLimit: 4, ResetDuration: "1d"}},
			RateLimitID: ptr("rl-vk"), RateLimit: &tables.TableRateLimit{ID: "rl-vk", RequestMaxLimit: ptr(int64(4))},
			ProviderConfigs: []tables.TableVirtualKeyProviderConfig{{
				ID: 7, Provider: "openai",
				Budgets:     []tables.TableBudget{{ID: "b-pc", MaxLimit: 5, ResetDuration: "1d"}},
				RateLimitID: ptr("rl-pc"), RateLimit: &tables.TableRateLimit{ID: "rl-pc", RequestMaxLimit: ptr(int64(5))},
			}},
		}},
	}

	g := FromConfig(FileInput{Providers: map[schemas.ModelProvider]configstore.ProviderConfig{
		schemas.OpenAI: {}, schemas.Anthropic: {}, schemas.Gemini: {},
	}, ProviderKeys: map[schemas.ModelProvider][]schemas.Key{schemas.OpenAI: {{ID: "k1"}}}, Governance: cfg})
	budgets, rateLimits := budgetsByID(g.Budgets), rateLimitsByID(g.RateLimits)
	require.ElementsMatch(t, []string{"b-cust", "b-team", "b-team-listed", "b-mc1", "b-mc-listed", "b-mc-ignored", "b-vk", "b-pc", "b-unheld"}, keysOf(budgets),
		"every listed budget is loaded, with the ones each holder holds, but those of a provider's limit")
	require.ElementsMatch(t, []string{"rl-cust", "rl-team", "rl-vk", "rl-pc", "rl-unheld"}, keysOfRateLimits(rateLimits),
		"every listed rate limit is loaded, with the ones each holder names, but those of a provider's limit")
	for _, id := range []string{"b-unheld", "b-mc-ignored"} {
		require.False(t, budgets[id].IsCalendarAligned, "%s, which no holder takes, has the flag off", id)
		require.Empty(t, budgets[id].KeyID, "%s names no key", id)
	}
	require.False(t, rateLimits["rl-unheld"].IsCalendarAligned)
	require.Empty(t, rateLimits["rl-unheld"].KeyID+rateLimits["rl-unheld"].TeamID+rateLimits["rl-unheld"].CustomerID+rateLimits["rl-unheld"].ModelConfigID)
	require.NotContains(t, g.ModelConfigs[0].BudgetIDs, "b-mc-ignored", "a config nesting budgets does not take listed ones naming it")

	require.Len(t, g.Customers, 1)
	require.Equal(t, &Customer{ID: "cust-1", Name: "Acme", RateLimitID: "rl-cust", BudgetIDs: []string{"b-cust"}, CalendarAligned: true}, g.Customers[0])
	require.Equal(t, 99.0, budgets["b-cust"].MaxLimit, "the listed budget replaces the nested one")
	require.True(t, budgets["b-cust"].IsCalendarAligned)
	require.Equal(t, "cust-1", BudgetCustomerID(budgets["b-cust"]))
	require.Equal(t, int64(99), *rateLimits["rl-cust"].RequestMaxLimit, "the listed rate limit replaces the nested one")
	require.Equal(t, "cust-1", rateLimits["rl-cust"].CustomerID)
	require.True(t, rateLimits["rl-cust"].IsCalendarAligned)

	require.Len(t, g.Teams, 1)
	require.Equal(t, &Team{ID: "team-1", Name: "Platform", CustomerID: "cust-1", RateLimitID: "rl-team", BudgetIDs: []string{"b-team", "b-team-listed"}}, g.Teams[0],
		"a team holds its nested budgets and the listed ones naming it")
	require.Equal(t, "team-1", BudgetTeamID(budgets["b-team-listed"]))
	require.False(t, budgets["b-team"].IsCalendarAligned)
	require.Equal(t, "team-1", rateLimits["rl-team"].TeamID)

	require.Len(t, g.ModelConfigs, 2)
	require.Equal(t, []string{"b-mc1"}, g.ModelConfigs[0].BudgetIDs, "a config nesting budgets ignores listed ones naming it")
	require.True(t, budgets["b-mc1"].IsCalendarAligned)
	require.Equal(t, "mc-1", BudgetModelConfigID(budgets["b-mc1"]))
	require.Equal(t, []string{"b-mc-listed"}, g.ModelConfigs[1].BudgetIDs, "a config nesting none takes the listed budgets naming it")
	require.Equal(t, "rl-missing", g.ModelConfigs[1].RateLimitID, "a rate limit named but declared nowhere keeps its ID")

	require.Equal(t, []*Provider{
		{Name: schemas.Anthropic},
		{Name: schemas.Gemini},
		{Name: schemas.OpenAI},
	}, g.Providers, "each configured provider, in name order, with its settings only")
	require.Equal(t, []*ProviderKey{{Provider: schemas.OpenAI, Key: schemas.Key{ID: "k1"}}}, g.ProviderKeys, "a provider's keys are records of their own")
	require.Len(t, g.Limits, 2)
	require.Equal(t, []any{"anthropic", "b-anth", 12.0}, []any{*g.Limits[0].Provider, g.Limits[0].Windows[0].ID, *g.Limits[0].Windows[0].MaxCost}, "a provider's nested budget is used when none is listed")
	require.Equal(t, []any{"openai", "b-prov", 10.0, false}, []any{*g.Limits[1].Provider, g.Limits[1].Windows[0].ID, *g.Limits[1].Windows[0].MaxCost, g.Limits[1].CalendarAligned})

	require.Len(t, g.VirtualKeys, 1)
	vk := g.VirtualKeys[0]
	require.Equal(t, "sk-file", vk.Value)
	require.Equal(t, []string{"b-vk"}, vk.BudgetIDs)
	require.Equal(t, "rl-vk", vk.RateLimitID)
	require.Equal(t, "vk-1", BudgetKeyID(budgets["b-vk"]))
	require.True(t, budgets["b-vk"].IsCalendarAligned)
	require.Equal(t, "vk-1", rateLimits["rl-vk"].KeyID)
	require.Equal(t, []ProviderLimit{{ConfigID: 7, Provider: "openai", BudgetIDs: []string{"b-pc"}, RateLimitID: "rl-pc"}}, vk.ProviderLimits,
		"a provider config's limits are carried by ID")
	require.NotNil(t, vk.Grants, "the key carries its grant set, which the store shares as it loads")
	require.Len(t, vk.Grants.Providers, 1)
	require.Equal(t, "vk-1", BudgetKeyID(budgets["b-pc"]), "a provider config's budget is the key's")
	require.Equal(t, uint(7), *budgets["b-pc"].ProviderConfigID)
	require.True(t, budgets["b-pc"].IsCalendarAligned, "a provider config's limits follow the key's flag")
	require.Equal(t, "vk-1", rateLimits["rl-pc"].KeyID)
	require.True(t, rateLimits["rl-pc"].IsCalendarAligned)

	require.Equal(t, 5.0, cfg.VirtualKeys[0].ProviderConfigs[0].Budgets[0].MaxLimit, "the caller's config is not rewritten")
}

// TestFromConfigNestedRateLimitNeedsItsID checks that a rate limit nested under a holder that does not
// name it by rate_limit_id is not the holder's, as config.json has always been read.
func TestFromConfigNestedRateLimitNeedsItsID(t *testing.T) {
	g := FromConfig(FileInput{Governance: &configstore.GovernanceConfig{
		Teams: []tables.TableTeam{{ID: "team-1", Name: "Platform", RateLimit: &tables.TableRateLimit{ID: "rl-nested", RequestMaxLimit: ptr(int64(2))}}},
	}})
	require.Len(t, g.Teams, 1)
	require.Empty(t, g.Teams[0].RateLimitID)
	require.Empty(t, g.RateLimits)
}

// TestFromConfigWithoutGovernance checks that no governance config builds no governance records,
// and providers with no limits.
func TestFromConfigWithoutGovernance(t *testing.T) {
	g := FromConfig(FileInput{Providers: map[schemas.ModelProvider]configstore.ProviderConfig{schemas.OpenAI: {}}})
	require.Empty(t, g.VirtualKeys)
	require.Empty(t, g.Budgets)
	require.Equal(t, []*Provider{{Name: schemas.OpenAI}}, g.Providers)
}

// TestFromConfigProviderKeys checks that a provider's keys become key records under it, ordered by
// their position in config.json, while its provider record holds its configuration and the
// caller's keys are left as they are.
func TestFromConfigProviderKeys(t *testing.T) {
	providers := map[schemas.ModelProvider]configstore.ProviderConfig{schemas.OpenAI: {SendBackRawResponse: true}}
	keys := map[schemas.ModelProvider][]schemas.Key{schemas.OpenAI: {{ID: "z-first"}, {ID: "a-second"}}}
	g := FromConfig(FileInput{Providers: providers, ProviderKeys: keys})
	require.Equal(t, []*Provider{{Name: schemas.OpenAI, Config: configstore.ProviderConfig{SendBackRawResponse: true}}}, g.Providers)
	require.Equal(t, []*ProviderKey{
		{Provider: schemas.OpenAI, Order: 0, Key: schemas.Key{ID: "z-first"}},
		{Provider: schemas.OpenAI, Order: 1, Key: schemas.Key{ID: "a-second"}},
	}, g.ProviderKeys, "a key's order is its position in config.json, not its ID")
	require.Len(t, keys[schemas.OpenAI], 2, "the caller's keys are not rewritten")
}

// keysOf lists a budget map's IDs.
func keysOf(m map[string]*Budget) []string {
	out := make([]string, 0, len(m))
	for id := range m {
		out = append(out, id)
	}
	return out
}

// keysOfRateLimits lists a rate limit map's IDs.
func keysOfRateLimits(m map[string]*RateLimit) []string {
	out := make([]string, 0, len(m))
	for id := range m {
		out = append(out, id)
	}
	return out
}

// TestFromConfigKeepsTeamsContentLoggingDecision checks that a config.json team's own content-logging
// decision reaches its record on a gateway without a config store: true and false are kept, and an
// unset field stays nil so the team inherits.
func TestFromConfigKeepsTeamsContentLoggingDecision(t *testing.T) {
	on, off := true, false
	g := FromConfig(FileInput{Governance: &configstore.GovernanceConfig{Teams: []tables.TableTeam{
		{ID: "t-off", Name: "logs off", DisableContentLogging: &on},
		{ID: "t-on", Name: "logs on", DisableContentLogging: &off},
		{ID: "t-inherit", Name: "inherits"},
	}}})
	got := map[string]*bool{}
	for _, team := range g.Teams {
		got[team.ID] = team.DisableContentLogging
	}
	require.NotNil(t, got["t-off"])
	require.True(t, *got["t-off"], "a team that turns content logging off keeps it off")
	require.NotNil(t, got["t-on"])
	require.False(t, *got["t-on"], "a team that keeps content logging on says so")
	require.Nil(t, got["t-inherit"], "a team without the field inherits")
}

// TestFromConfigCarriesPricingOverrides checks that a gateway without a config store loads the
// pricing overrides governance lists.
func TestFromConfigCarriesPricingOverrides(t *testing.T) {
	recs := FromConfig(FileInput{Governance: &configstore.GovernanceConfig{PricingOverrides: []tables.TablePricingOverride{{ID: "o1", Pattern: "gpt-4o"}}}})
	require.Len(t, recs.PricingOverrides, 1)
	require.Equal(t, "o1", recs.PricingOverrides[0].ID)
}

// TestFromConfigGlobalLimits checks what a gateway without a config store holds global model configs and providers to:
// one limit per provider and model with the caps of all entries for it, whose budgets and rate limits are no records of
// their own, and whose shared rate limit another owner does not have too.
func TestFromConfigGlobalLimits(t *testing.T) {
	anchor := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	g := FromConfig(FileInput{Governance: &configstore.GovernanceConfig{
		Budgets: []tables.TableBudget{
			{ID: "b-day", MaxLimit: 10, ResetDuration: "1d", ModelConfigID: ptr("mc-openai")},
			{ID: "b-month", MaxLimit: 100, ResetDuration: "1M", OverrideAmount: 5, OverrideMode: tables.BudgetOverrideModeCycles, OverrideCyclesTotal: 2, OverrideAnchorReset: &anchor},
		},
		RateLimits: []tables.TableRateLimit{{ID: "rl", RequestMaxLimit: ptr(int64(7)), RequestResetDuration: ptr("1d"), TokenMaxLimit: ptr(int64(9)), TokenResetDuration: ptr("1h")}},
		ModelConfigs: []tables.TableModelConfig{
			{ID: "mc-openai", ModelName: "*", Provider: ptr("openai"), CalendarAligned: true, RateLimitID: ptr("rl")},
			{ID: "mc-1", ModelName: "gpt-4o", Budgets: []tables.TableBudget{{ID: "b-1", MaxLimit: 1, ResetDuration: "1d"}}},
			{ID: "mc-2", ModelName: "gpt-4o", Budgets: []tables.TableBudget{{ID: "b-2", MaxLimit: 2, ResetDuration: "1d"}}},
			{ID: "mc-none", ModelName: "o3"},
		},
		Providers: []tables.TableProvider{{Name: "openai", BudgetID: ptr("b-month")}},
		Teams:     []tables.TableTeam{{ID: "team-1", Name: "Platform", RateLimitID: ptr("rl")}},
	}})
	require.Empty(t, g.ModelConfigs)
	require.Empty(t, g.Budgets)
	require.Empty(t, g.RateLimits)
	require.Empty(t, g.Teams[0].RateLimitID, "the global limit kept it")
	require.Equal(t, []string{"mc-2", "mc-openai"}, []string{g.Limits[0].ID, g.Limits[1].ID}, "the higher ID of two at one place, and none without a cap")
	openai := g.Limits[1]
	require.True(t, openai.CalendarAligned)
	caps := map[string][]any{}
	for _, w := range openai.Windows {
		require.Equal(t, "mc-openai", w.LimitID)
		require.Equal(t, tables.ResetLength(w.ResetPeriod), w.ParsedResetPeriod)
		caps[w.ResetPeriod] = []any{w.ID, w.MaxCost, w.MaxTokens, w.MaxRequests}
		if w.ID == "b-month" {
			require.Equal(t, 5.0, w.Override.Amount)
		} else {
			require.Nil(t, w.Override)
		}
	}
	var noCost *float64
	var noCap *int64
	require.Equal(t, map[string][]any{
		"1d": {"b-day", ptr(10.0), noCap, ptr(int64(7))}, "1M": {"b-month", ptr(100.0), noCap, noCap},
		"1h": {tables.DerivedWindowID("mc-openai", "1h"), noCost, ptr(int64(9)), noCap},
	}, caps)
}

// TestATeamOrCustomerLosesARateLimitALimitWasMadeFrom checks a team and a customer that name a rate limit a global model
// config had too are loaded without it, and one that names its own with it.
func TestATeamOrCustomerLosesARateLimitALimitWasMadeFrom(t *testing.T) {
	ctx, db := context.Background(), newProviderDB(t, nil).DB()
	limitHolders(t, db)
	insert(t, db, &tables.TableTeam{ID: "team-b", Name: "b", RateLimitID: ptr("rl-global")}, &tables.TableCustomer{ID: "cust-b", Name: "b", RateLimitID: ptr("rl-prov")})
	teams, err := TeamsByID(ctx, db, []string{"team-a", "team-b"})
	require.NoError(t, err)
	customers, err := CustomersByID(ctx, db, []string{"cust-a", "cust-b"})
	require.NoError(t, err)
	got := map[string]string{}
	for _, team := range teams {
		got[team.ID] = team.RateLimitID
	}
	for _, c := range customers {
		got[c.ID] = c.RateLimitID
	}
	require.Equal(t, map[string]string{"team-a": "rl-team", "team-b": "", "cust-a": "rl-cust", "cust-b": ""}, got)
}
