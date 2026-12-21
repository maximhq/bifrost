package registry_test

import (
	"context"
	"path/filepath"
	"testing"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/framework/livestore/livestoretest"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// reference is a column of one table naming a row of another.
type reference struct{ table, column, target string }

// heldTables maps each table a loader reads to the kind whose records hold its rows.
var heldTables = map[string]livestore.Kind{
	"config_providers":                            livestore.KindProvider,
	"config_keys":                                 livestore.KindProviderKey,
	"config_mcp_clients":                          livestore.KindMCPClient,
	"config_agent_registrations":                  livestore.KindAgent,
	"config_relays":                               livestore.KindRelay,
	"config_relay_routes":                         livestore.KindRelayRoute,
	"config_plugins":                              livestore.KindPlugin,
	"config_webhook_endpoints":                    livestore.KindWebhookEndpoint,
	"feature_flags":                               livestore.KindFeatureFlag,
	"model_routers":                               livestore.KindModelRouter,
	"model_router_targets":                        livestore.KindModelRouter,
	"governance_pricing_overrides":                livestore.KindPricingOverride,
	"folders":                                     livestore.KindFolder,
	"prompts":                                     livestore.KindPrompt,
	"prompt_versions":                             livestore.KindPromptVersion,
	"prompt_version_messages":                     livestore.KindPromptVersion,
	"governance_entity_types":                     livestore.KindEntityType,
	"governance_entities":                         livestore.KindEntity,
	"governance_entity_links":                     livestore.KindEntityLink,
	"governance_virtual_keys":                     livestore.KindVirtualKey,
	"governance_virtual_key_provider_configs":     livestore.KindVirtualKey,
	"governance_virtual_key_provider_config_keys": livestore.KindVirtualKey,
	"governance_virtual_key_mcp_configs":          livestore.KindVirtualKey,
	"governance_virtual_key_agent_grants":         livestore.KindVirtualKey,
	"governance_virtual_key_relay_grants":         livestore.KindVirtualKey,
	"enterprise_mcp_tool_group_virtual_keys":      livestore.KindVirtualKey,
	"enterprise_mcp_tool_groups":                  livestore.KindVirtualMCP,
	"governance_model_configs":                    livestore.KindModelConfig,
	"governance_budgets":                          livestore.KindBudget,
	"governance_rate_limits":                      livestore.KindRateLimit,
	"mcp_per_user_discoveries":                    livestore.KindMCPUserDiscovery,
	"config_client":                               livestore.KindClientSettings,
	"framework_configs":                           livestore.KindFrameworkSettings,
}

// keyValueKinds are the kinds read from key-value rows of governance_config, which holds rows of
// several kinds; none of those rows names another row.
var keyValueKinds = []livestore.Kind{livestore.KindProxySettings, livestore.KindAuthSettings}

// unkeyedReferences are the reference columns the schema gives no foreign key: names and scope IDs.
var unkeyedReferences = []reference{
	{"governance_model_configs", "provider", "config_providers"},
	{"governance_model_configs", "scope_id", "governance_virtual_keys"},
	{"governance_virtual_key_provider_configs", "provider", "config_providers"},
	{"mcp_per_user_discoveries", "mcp_client_id", "config_mcp_clients"},
	{"mcp_per_user_discoveries", "virtual_key_id", "governance_virtual_keys"},
	{"governance_pricing_overrides", "virtual_key_id", "governance_virtual_keys"},
	{"governance_pricing_overrides", "provider_id", "config_providers"},
	{"governance_pricing_overrides", "provider_key_id", "config_keys"},
	{"model_routers", "scope_id", "governance_virtual_keys"},
	{"model_routers", "scope_id", "governance_entities"},
	{"model_router_targets", "provider", "config_providers"},
	{"model_router_targets", "key_id", "config_keys"},
	{"prompt_versions", "provider", "config_providers"},
	{"governance_virtual_keys", "owner_id", "governance_entities"},
	{"governance_budgets", "owner_id", "governance_entities"},
	{"governance_rate_limits", "owner_id", "governance_entities"},
	{"governance_entity_links", "child_id", "governance_entities"},
	{"governance_entity_links", "parent_id", "governance_entities"},
	{"governance_entities", "entity_type", "governance_entity_types"},
	{"governance_entity_links", "child_type", "governance_entity_types"},
	{"governance_entity_links", "parent_type", "governance_entity_types"},
}

// keptByTheDatabase is why a reference whose target's delete leaves the row naming it needs no
// link: memory keeps the row as the database does.
const keptByTheDatabase = "a delete of the target leaves the rows naming it, in the database and so in memory"

// unlinkedReferences are the references of held rows with no link, by table and column, each with
// why memory still holds what the database does.
var unlinkedReferences = map[string]string{
	"config_mcp_clients.oauth_config_id":           "an OAuth config is deleted only with the MCP client naming it, or once no client names it",
	"governance_pricing_overrides.virtual_key_id":  keptByTheDatabase,
	"governance_pricing_overrides.provider_id":     keptByTheDatabase,
	"governance_pricing_overrides.provider_key_id": keptByTheDatabase,
	"model_routers.scope_id":                       keptByTheDatabase,
	"model_router_targets.provider":                keptByTheDatabase,
	"model_router_targets.key_id":                  keptByTheDatabase,
	"prompt_versions.provider":                     keptByTheDatabase,
	"governance_entities.entity_type":              typeDeleteRefused,
	"governance_entity_links.child_type":           typeDeleteRefused,
	"governance_entity_links.parent_type":          typeDeleteRefused,
}

// typeDeleteRefused is why a reference to an entity type needs no link: a type that still has
// records cannot be deleted, and a link joins two records.
const typeDeleteRefused = "an entity type that still has records cannot be deleted, so nothing naming it outlives it"

// retiredTables hold the organization as it was before records. Only the upgrade reads the columns naming them.
var retiredTables = map[string]bool{"governance_teams": true, "governance_customers": true}

// foreignKeys lists the foreign keys of every table in a migrated SQLite database.
func foreignKeys(t *testing.T, db *gorm.DB) []reference {
	t.Helper()
	names, err := db.Migrator().GetTables()
	require.NoError(t, err)
	var out []reference
	for _, name := range names {
		var fks []struct {
			Table string `gorm:"column:table"`
			From  string `gorm:"column:from"`
		}
		require.NoError(t, db.Table("pragma_foreign_key_list(?)", name).Scan(&fks).Error)
		for _, fk := range fks {
			out = append(out, reference{name, fk.From, fk.Table})
		}
	}
	return out
}

// TestEveryReferenceIsALink checks that every column of a held row naming another row, through a
// foreign key or a name or scope ID, is a live-store link between the two kinds, so removing the
// target reaches the records naming it, or is listed in unlinkedReferences with why it needs none.
// Every collection kind must have a table in heldTables, or be read from key-value rows and listed
// in keyValueKinds, so a new kind's references are checked.
func TestEveryReferenceIsALink(t *testing.T) {
	ctx := context.Background()
	cs, err := configstore.NewConfigStore(ctx, &configstore.Config{
		Enabled: true,
		Type:    configstore.ConfigStoreTypeSQLite,
		Config:  &configstore.SQLiteConfig{Path: filepath.Join(t.TempDir(), "config.db")},
	}, bifrost.NewDefaultLogger(schemas.LogLevelError))
	require.NoError(t, err)
	t.Cleanup(func() { _ = cs.Close(ctx) })
	live := livestoretest.New(t)

	held := map[livestore.Kind]bool{}
	for _, kind := range heldTables {
		held[kind] = true
	}
	for _, kind := range keyValueKinds {
		held[kind] = true
	}
	for _, s := range live.Snapshot(1) {
		if s.Kind == livestore.StructureCollection {
			require.Truef(t, held[livestore.Kind(s.Name)], "kind %q has no table in heldTables", s.Name)
		}
	}

	linked := map[[2]livestore.Kind]bool{}
	for _, l := range live.Links() {
		linked[[2]livestore.Kind{l.Parent, l.Child}] = true
	}
	used := map[string]bool{}
	for _, ref := range append(foreignKeys(t, cs.DB()), unkeyedReferences...) {
		from, ok := heldTables[ref.table]
		if !ok || retiredTables[ref.target] {
			continue
		}
		to, ok := heldTables[ref.target]
		parent, child := to, from
		if to == livestore.KindBudget || to == livestore.KindRateLimit {
			parent, child = from, to // the row naming a budget or rate limit owns it
		}
		if ok && (to == from || linked[[2]livestore.Kind{parent, child}]) {
			continue
		}
		col := ref.table + "." + ref.column
		_, listed := unlinkedReferences[col]
		require.Truef(t, listed, "%s names %s, and no link joins %q to %q", col, ref.target, from, to)
		used[col] = true
	}
	for col := range unlinkedReferences {
		require.Truef(t, used[col], "%s is listed in unlinkedReferences but needs no exception", col)
	}
}
