package lib

import (
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/featureflags"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/framework/livestore/registry"
	"github.com/maximhq/bifrost/framework/modelcatalog"
	"github.com/stretchr/testify/require"
)

// configContentJSON declares one entry of each content kind config.json can hold that a boot test
// can build without a running dependency: every list bootConfig keeps, governance's lists one by
// one, and the client settings.
const configContentJSON = `"client": {"log_retention_days": 11},
	"providers": {"openai": {"keys": [
		{"id": "k1", "name": "first", "value": "sk-1", "models": ["*"], "weight": 1}
	]}},
	"governance": {
		"budgets": [{"id": "budget-team", "max_limit": 50, "reset_duration": "1d", "owner_type": "team", "owner_id": "team-1"}],
		"rate_limits": [
			{"id": "rl-mc", "request_max_limit": 10, "request_reset_duration": "1m"},
			{"id": "rl-provider", "request_max_limit": 100, "request_reset_duration": "1m"},
			{"id": "rl-team", "request_max_limit": 20, "request_reset_duration": "1m", "owner_type": "team", "owner_id": "team-1"}
		],
		"entity_types": [{"slug": "region", "name": "Region", "attachment": "entities", "member_types": ["team"]}],
		"entities": {"customer": [{"id": "customer-1", "name": "acme"}], "region": [{"id": "emea", "name": "EMEA"}],
			"team": [{"id": "team-1", "name": "platform", "parents": [{"type": "region", "id": "emea", "primary": true}]}]},
		"virtual_keys": [{"id": "vk-1", "name": "app", "value": "sk-bf-app", "is_active": true, "owner": {"type": "team", "id": "team-1"},
			"provider_configs": [{"provider": "openai", "weight": 1, "allowed_models": ["*"]}]}],
		"model_configs": [{"id": "mc-1", "model_name": "gpt-4o", "provider": "openai", "rate_limit_id": "rl-mc"}],
		"providers": [{"name": "openai", "rate_limit_id": "rl-provider"}],
		"pricing_overrides": [{"id": "po-1", "name": "discount", "scope_kind": "global", "match_type": "exact", "pattern": "gpt-4o",
			"request_types": ["chat_completion"], "pricing_patch": "{\"input_cost_per_token\": 0.000001}"}]
	},
	"mcp": {
		"client_configs": [{"name": "notes", "connection_type": "http", "connection_string": "http://localhost:3001/mcp", "auth_type": "headers"}],
		"virtual_mcps": [{"name": "notes-bundle", "tools": [{"mcp_client_name": "notes", "tool_names": ["*"]}]}]
	},
	"webhooks": [{"name": "jobs", "url": "https://example.com/hook", "events": ["async_job.completed"]}],
	"agents": [{"name": "helper", "agent_card_url": "https://example.com/.well-known/agent-card.json"}],
	"relays": [{"name": "search", "base_url": "https://search.example.com", "auth": {"type": "none"}}],
	"model_routers": [{"id": "support", "name": "Support",
		"keywords": {"simple_keywords": ["hello"], "medium_keywords": ["refactor"], "complex_keywords": ["design"]}}],
	"plugins": [{"name": "audit-hook", "enabled": true, "config": {"level": "info"}}],
	"datasheet_overrides": [{"provider": "openai", "model": "gpt-4o", "mode": "chat", "pricing_patch": {"input_cost_per_token": 0.000001}}],
	"feature_flags": {"flags": {"config-content-flag": {"enabled": true}}}`

// TestConfigJSONContentPerMode pins, in one place, which config.json content kinds each mode
// loads. With a config store every kind does, through the database. Without one only providers,
// governance (entity types and records included) and plugins reach the live store, routing rules excepted, and MCP clients, virtual MCPs,
// webhooks, agents, relays, model routers and routing rules are skipped as their loaders have
// always done. Datasheet overrides and the feature flags it pins are tables their owners fill in both modes,
// read through the model catalog and the feature flag store. It also pins that the boot struct is
// gone once LoadConfig returns and that the settings load as live-store records in both modes: the
// client settings config.json declares and the framework defaults. A change to what a mode loads
// changes this table.
func TestConfigJSONContentPerMode(t *testing.T) {
	initTestLogger()
	readEveryEntityType(t)
	withStore, fileOnly := bootBothModes(t, configContentJSON)

	for _, tc := range []struct {
		mode   string
		config *Config
		stored bool // whether the kinds skipped without a config store are loaded
	}{{"config store", withStore, true}, {"file only", fileOnly, false}} {
		c := tc.config.LiveStore.Collections
		provider, providerLoaded := c.Providers.Get(string(schemas.OpenAI))
		_, key := c.VirtualKeys.Get("vk-1")
		_, team := c.Entities.Get(registry.EntityKey(schemas.EntityTypeTeam, "team-1"))
		_, customer := c.Entities.Get(registry.EntityKey(schemas.EntityTypeCustomer, "customer-1"))
		_, budget := c.Budgets.Get("budget-team")
		_, rateLimit := c.RateLimits.Get("rl-mc")
		_, modelConfig := c.ModelConfigs.Get("mc-1")
		_, pricingOverride := c.PricingOverrides.Get("po-1")

		region, regionLoaded := c.EntityTypes.Get("region")
		_, emea := c.Entities.Get(registry.EntityKey("region", "emea"))
		teamInRegion := false
		for _, link := range c.EntityLinks.List(livestore.EntityLinksByParent, registry.EntityKey("region", "emea")) {
			teamInRegion = teamInRegion || (link.ChildType == schemas.EntityTypeTeam && link.ChildID == "team-1" && link.Primary)
		}
		require.True(t, regionLoaded && emea && teamInRegion, "%s: declared entity types, their records and parents load", tc.mode)
		require.Equal(t, []string{schemas.EntityTypeTeam}, region.MemberTypes, tc.mode)

		require.True(t, providerLoaded, "%s: providers load", tc.mode)
		require.True(t, key && team && customer && budget && rateLimit && modelConfig && pricingOverride, "%s: governance loads", tc.mode)
		require.Equal(t, "rl-provider", provider.RateLimitID, "%s: provider governance loads", tc.mode)
		plugin, pluginLoaded := c.Plugins.Get("audit-hook")
		require.True(t, pluginLoaded, "%s: plugins load", tc.mode)
		require.Equal(t, map[string]any{"level": "info"}, plugin.Config, "%s: a plugin record holds its config", tc.mode)

		vk, _ := c.VirtualKeys.Get("vk-1")
		require.Equal(t, schemas.EntityTypeTeam, vk.OwnerType, "%s: a key's owner loads", tc.mode)
		require.Equal(t, "team-1", vk.OwnerID, tc.mode)
		teamRecord, _ := c.Entities.Get(registry.EntityKey(schemas.EntityTypeTeam, "team-1"))
		require.Contains(t, teamRecord.BudgetIDs, "budget-team", "%s: a budget naming a record as owner is the record's", tc.mode)
		require.Equal(t, "rl-team", teamRecord.RateLimitID, "%s: a rate limit naming a record as owner is the record's", tc.mode)

		want := 0
		if tc.stored {
			want = 1
		}
		_, agent := c.Agents.Get("helper")
		_, relay := c.Relays.Get("search")
		_, modelRouter := c.ModelRouters.Get("support")
		require.Equal(t, want, countRecords(c.MCPClients), "%s: MCP clients load only with a config store", tc.mode)
		require.Equal(t, want, countRecords(c.VirtualMCPs), "%s: virtual MCPs load only with a config store", tc.mode)
		require.Equal(t, want, countRecords(c.WebhookEndpoints), "%s: webhooks load only with a config store", tc.mode)
		require.Equal(t, tc.stored, agent, "%s: agents load only with a config store", tc.mode)
		require.Equal(t, tc.stored, relay, "%s: relays load only with a config store", tc.mode)
		require.Equal(t, tc.stored, modelRouter, "%s: model routers load only with a config store", tc.mode)

		_, overridden := tc.config.ModelCatalog.ListDatasheetEntries(modelcatalog.DatasheetEntryQuery{Search: "gpt-4o", OverriddenOnly: true})
		require.NotZero(t, overridden, "%s: datasheet overrides load in both modes", tc.mode)
		flag, err := tc.config.FeatureFlags.Status("config-content-flag")
		require.NoError(t, err, "%s: feature flags load in both modes", tc.mode)
		require.True(t, flag.Enabled, tc.mode)
		require.Equal(t, featureflags.SourceFile, flag.Source, tc.mode)

		require.Nil(t, tc.config.boot, "%s: the boot struct is dropped once the live store is loaded", tc.mode)
		settings := tc.config.LiveStore.Singletons
		client, loaded := settings.ClientSettings.Collection.Get(livestore.SettingsID)
		require.True(t, loaded, "%s: the client settings load as a record", tc.mode)
		require.Equal(t, 11, client.LogRetentionDays, "%s: the client settings record holds config.json's client section", tc.mode)
		require.Same(t, client, tc.config.ClientSettings(), "%s: the accessor reads the record", tc.mode)
		require.NotNil(t, settings.FrameworkSettings.Get(), "%s: the framework settings load as a record", tc.mode)
	}
}

// countRecords returns how many records c holds.
func countRecords[T any](c *livestore.Collection[T]) int {
	n := 0
	c.Range(func(*T) bool { n++; return true })
	return n
}
