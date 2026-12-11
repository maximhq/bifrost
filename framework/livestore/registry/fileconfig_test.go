package registry

import (
	"testing"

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
// ID, entity records holding their budgets through the owner pair and placed by their links, a
// model config falling back to listed budgets naming it only when it nests none, configured
// providers carrying their limits' IDs in name order, calendar flags from the holder, and listed
// limits nothing holds still loaded, with no holder and the flag off.
func TestFromConfigJoins(t *testing.T) {
	listedCustomerBudget := tables.TableBudget{ID: "b-cust", MaxLimit: 99, ResetDuration: "1d"}
	cfg := &configstore.GovernanceConfig{
		Budgets: []tables.TableBudget{
			listedCustomerBudget,
			{ID: "b-team-listed", MaxLimit: 7, ResetDuration: "1d", OwnerType: ptr(tables.EntityTypeTeam), OwnerID: ptr("team-1")},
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
		// lib translates config.json's teams and customers into these, a listed budget naming a
		// record joining its nested ones.
		Entities: []tables.TableEntity{
			{
				EntityType: tables.EntityTypeCustomer, ID: "cust-1", Name: "Acme", CalendarAligned: true,
				Budgets:   []tables.TableBudget{{ID: "b-cust", MaxLimit: 1, ResetDuration: "1d"}},
				RateLimit: &tables.TableRateLimit{ID: "rl-cust", RequestMaxLimit: ptr(int64(1))},
			},
			{
				EntityType: tables.EntityTypeTeam, ID: "team-1", Name: "Platform",
				Budgets: []tables.TableBudget{
					{ID: "b-team", MaxLimit: 2, ResetDuration: "1d"},
					{ID: "b-team-listed", MaxLimit: 7, ResetDuration: "1d", OwnerType: ptr(tables.EntityTypeTeam), OwnerID: ptr("team-1")},
				},
				RateLimit: &tables.TableRateLimit{ID: "rl-team", RequestMaxLimit: ptr(int64(2))},
			},
		},
		EntityLinks: []tables.TableEntityLink{{
			ChildType: tables.EntityTypeTeam, ChildID: "team-1", ParentType: tables.EntityTypeCustomer, ParentID: "cust-1",
			IsPrimary: true, Source: tables.EntityLinkSourceManual,
		}},
		ModelConfigs: []tables.TableModelConfig{
			{ID: "mc-1", ModelName: "gpt-4o", CalendarAligned: true, Budgets: []tables.TableBudget{{ID: "b-mc1", MaxLimit: 3, ResetDuration: "1d"}}},
			{ID: "mc-2", ModelName: "gpt-4o-mini", RateLimitID: ptr("rl-missing")},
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
	require.ElementsMatch(t, []string{"b-cust", "b-team", "b-team-listed", "b-mc1", "b-mc-listed", "b-mc-ignored", "b-prov", "b-anth", "b-vk", "b-pc", "b-unheld"}, keysOf(budgets),
		"every listed budget is loaded, with the ones each holder holds")
	require.ElementsMatch(t, []string{"rl-cust", "rl-team", "rl-prov", "rl-vk", "rl-pc", "rl-unheld"}, keysOfRateLimits(rateLimits),
		"every listed rate limit is loaded, with the ones each holder names")
	for _, id := range []string{"b-unheld", "b-mc-ignored"} {
		require.False(t, budgets[id].IsCalendarAligned, "%s, which no holder takes, has the flag off", id)
		require.Empty(t, budgets[id].KeyID+budgets[id].Provider, "%s names no key or provider", id)
	}
	require.False(t, rateLimits["rl-unheld"].IsCalendarAligned)
	require.Empty(t, rateLimits["rl-unheld"].KeyID+rateLimits["rl-unheld"].EntityKey+rateLimits["rl-unheld"].ModelConfigID+rateLimits["rl-unheld"].Provider)
	require.NotContains(t, g.ModelConfigs[0].BudgetIDs, "b-mc-ignored", "a config nesting budgets does not take listed ones naming it")

	require.Len(t, g.Entities, 2)
	require.Equal(t, &Entity{Key: "customer:cust-1", Type: tables.EntityTypeCustomer, ID: "cust-1", Name: "Acme", RateLimitID: "rl-cust", BudgetIDs: []string{"b-cust"}, CalendarAligned: true}, g.Entities[0])
	require.Equal(t, 99.0, budgets["b-cust"].MaxLimit, "the listed budget replaces the nested one")
	require.True(t, budgets["b-cust"].IsCalendarAligned)
	require.Equal(t, "customer:cust-1", BudgetEntityKey(budgets["b-cust"]))
	require.Equal(t, tables.EntityTypeCustomer, *budgets["b-cust"].OwnerType, "a record's budget names it by the owner pair")
	require.Equal(t, "cust-1", *budgets["b-cust"].OwnerID)
	require.Equal(t, int64(99), *rateLimits["rl-cust"].RequestMaxLimit, "the listed rate limit replaces the nested one")
	require.Equal(t, "customer:cust-1", RateLimitEntityKey(rateLimits["rl-cust"]))
	require.True(t, rateLimits["rl-cust"].IsCalendarAligned)

	require.Equal(t, &Entity{Key: "team:team-1", Type: tables.EntityTypeTeam, ID: "team-1", Name: "Platform", RateLimitID: "rl-team", BudgetIDs: []string{"b-team", "b-team-listed"}}, g.Entities[1],
		"a record holds its budgets, the listed ones lib joined to it included")
	require.Equal(t, "team:team-1", BudgetEntityKey(budgets["b-team-listed"]))
	require.Equal(t, 7.0, budgets["b-team-listed"].MaxLimit)
	require.False(t, budgets["b-team"].IsCalendarAligned)
	require.Equal(t, "team:team-1", RateLimitEntityKey(rateLimits["rl-team"]))
	require.Equal(t, []*EntityLink{{ID: NumericID(1), ChildType: tables.EntityTypeTeam, ChildID: "team-1", ParentType: tables.EntityTypeCustomer, ParentID: "cust-1", Primary: true}}, g.EntityLinks)
	require.Len(t, g.EntityTypes, 2, "the built-in types")
	require.Equal(t, []string{tables.EntityTypeTeam}, g.EntityTypes[1].MemberTypes, "customers contain teams")

	require.Len(t, g.ModelConfigs, 2)
	require.Equal(t, []string{"b-mc1"}, g.ModelConfigs[0].BudgetIDs, "a config nesting budgets ignores listed ones naming it")
	require.True(t, budgets["b-mc1"].IsCalendarAligned)
	require.Equal(t, "mc-1", BudgetModelConfigID(budgets["b-mc1"]))
	require.Equal(t, []string{"b-mc-listed"}, g.ModelConfigs[1].BudgetIDs, "a config nesting none takes the listed budgets naming it")
	require.Equal(t, "rl-missing", g.ModelConfigs[1].RateLimitID, "a rate limit named but declared nowhere keeps its ID")
	require.Equal(t, tables.ModelConfigScopeGlobal, g.ModelConfigs[1].Scope)

	require.Equal(t, []*Provider{
		{Name: schemas.Anthropic, BudgetID: "b-anth"},
		{Name: schemas.Gemini},
		{Name: schemas.OpenAI, BudgetID: "b-prov", RateLimitID: "rl-prov"},
	}, g.Providers, "each configured provider, in name order, names the limits governance gives it, with its settings only")
	require.Equal(t, []*ProviderKey{{Provider: schemas.OpenAI, Key: schemas.Key{ID: "k1"}}}, g.ProviderKeys, "a provider's keys are records of their own")
	require.Equal(t, "openai", BudgetProvider(budgets["b-prov"]))
	require.False(t, budgets["b-prov"].IsCalendarAligned, "a provider has no calendar flag")
	require.Equal(t, "anthropic", BudgetProvider(budgets["b-anth"]), "a provider's nested budget is used when none is listed")
	require.Equal(t, "openai", RateLimitProvider(rateLimits["rl-prov"]))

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
		ModelConfigs: []tables.TableModelConfig{{ID: "mc-1", ModelName: "gpt-4o", RateLimit: &tables.TableRateLimit{ID: "rl-nested", RequestMaxLimit: ptr(int64(2))}}},
	}})
	require.Len(t, g.ModelConfigs, 1)
	require.Empty(t, g.ModelConfigs[0].RateLimitID)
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
	team := tables.EntityTypeTeam
	g := FromConfig(FileInput{Governance: &configstore.GovernanceConfig{Entities: []tables.TableEntity{
		{EntityType: team, ID: "t-off", Name: "logs off", DisableContentLogging: &on},
		{EntityType: team, ID: "t-on", Name: "logs on", DisableContentLogging: &off},
		{EntityType: team, ID: "t-inherit", Name: "inherits"},
	}}})
	got := map[string]*bool{}
	for _, rec := range g.Entities {
		got[rec.ID] = rec.DisableContentLogging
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
