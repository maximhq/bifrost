package lib

import (
	"context"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/stretchr/testify/require"
)

type mcpHashFieldCase struct {
	name   string
	edit   func(c *schemas.MCPClientConfig)
	revert func(c *schemas.MCPClientConfig)
	check  func(t *testing.T, row tables.TableMCPClient)
}

func mcpHashFieldCases() []mcpHashFieldCase {
	isFalse := false
	return []mcpHashFieldCase{
		{
			name:   "tools_to_auto_execute",
			edit:   func(c *schemas.MCPClientConfig) { c.ToolsToAutoExecute = schemas.WhiteList{"a", "b"} },
			revert: func(c *schemas.MCPClientConfig) { c.ToolsToAutoExecute = nil },
			check: func(t *testing.T, row tables.TableMCPClient) {
				require.Equal(t, schemas.WhiteList{"a", "b"}, row.ToolsToAutoExecute)
			},
		},
		{
			name:   "allowed_extra_headers",
			edit:   func(c *schemas.MCPClientConfig) { c.AllowedExtraHeaders = schemas.WhiteList{"x-team"} },
			revert: func(c *schemas.MCPClientConfig) { c.AllowedExtraHeaders = nil },
			check: func(t *testing.T, row tables.TableMCPClient) {
				require.Equal(t, schemas.WhiteList{"x-team"}, row.AllowedExtraHeaders)
			},
		},
		{
			name:   "is_ping_available",
			edit:   func(c *schemas.MCPClientConfig) { c.IsPingAvailable = &isFalse },
			revert: func(c *schemas.MCPClientConfig) { c.IsPingAvailable = nil },
			check: func(t *testing.T, row tables.TableMCPClient) {
				require.NotNil(t, row.IsPingAvailable)
				require.False(t, *row.IsPingAvailable)
			},
		},
		{
			name:   "allow_by_default",
			edit:   func(c *schemas.MCPClientConfig) { c.AllowByDefault = true },
			revert: func(c *schemas.MCPClientConfig) { c.AllowByDefault = false },
			check:  func(t *testing.T, row tables.TableMCPClient) { require.True(t, row.AllowByDefault) },
		},
		{
			name:   "require_public_target",
			edit:   func(c *schemas.MCPClientConfig) { c.RequirePublicTarget = true },
			revert: func(c *schemas.MCPClientConfig) { c.RequirePublicTarget = false },
			check:  func(t *testing.T, row tables.TableMCPClient) { require.True(t, row.RequirePublicTarget) },
		},
		{
			name:   "max_instructions_length",
			edit:   func(c *schemas.MCPClientConfig) { c.MaxInstructionsLength = 5000 },
			revert: func(c *schemas.MCPClientConfig) { c.MaxInstructionsLength = 0 },
			check:  func(t *testing.T, row tables.TableMCPClient) { require.Equal(t, 5000, row.MaxInstructionsLength) },
		},
	}
}

func hashFieldClient() *schemas.MCPClientConfig {
	return &schemas.MCPClientConfig{
		Name:             "echo_http",
		Description:      "echo",
		ConnectionType:   schemas.MCPConnectionTypeHTTP,
		ConnectionString: schemas.NewSecretVar("http://localhost:3001/mcp"),
		ToolsToExecute:   schemas.WhiteList{"*"},
	}
}

func mcpFileHash(t *testing.T, c *schemas.MCPClientConfig) string {
	t.Helper()
	row, err := mcpClientConfigToTable(c)
	require.NoError(t, err)
	hash, err := configstore.GenerateMCPClientHash(row)
	require.NoError(t, err)
	return hash
}

// Hashes a build from before the six fields were hashed stored for hashFieldClient, as a build of that
// time computed them .
const hashBeforeSixFields = "80bdecc93344f03235b5718180bc5ae334aba3203125a75e741ef13b4165d266"

func mergeOne(t *testing.T, stored, file *schemas.MCPClientConfig) (*MockConfigStore, *Config) {
	t.Helper()
	store := NewMockConfigStore()
	store.mcpConfig = &schemas.MCPConfig{}
	store.mcpClients = []*schemas.MCPClientConfig{stored}
	cfg := &Config{ConfigStore: store, boot: &bootConfig{client: &configstore.ClientConfig{}}}
	mergeMCPConfig(context.Background(), cfg, &ConfigData{MCP: &MCPFileConfig{ClientConfigs: []*schemas.MCPClientConfig{file}}}, store.mcpClients)
	return store, cfg
}

func TestMergeMCPConfig_NewFieldEditsSyncFromFile(t *testing.T) {
	initTestLogger()
	for _, tc := range mcpHashFieldCases() {
		t.Run(tc.name, func(t *testing.T) {
			stored := hashFieldClient()
			stored.ID = "mcp-existing"
			stored.ConfigHash = mcpFileHash(t, stored)

			file := hashFieldClient()
			tc.edit(file)
			store, _ := mergeOne(t, stored, file)

			require.Len(t, store.mcpClientConfigUpdates, 1, "an edit to only %s in config.json must update the stored client", tc.name)
			require.Equal(t, "mcp-existing", store.mcpClientConfigUpdates[0].ID)
			tc.check(t, store.mcpClientConfigUpdates[0].Config)
		})
	}
}

func TestMergeMCPConfig_NewFieldRevertedInFileSyncsFromFile(t *testing.T) {
	initTestLogger()
	for _, tc := range mcpHashFieldCases() {
		t.Run(tc.name, func(t *testing.T) {
			declared := hashFieldClient()
			tc.edit(declared)
			stored := hashFieldClient()
			tc.edit(stored)
			stored.ID = "mcp-existing"
			stored.ConfigHash = mcpFileHash(t, declared)

			file := hashFieldClient()
			tc.revert(file)
			store, _ := mergeOne(t, stored, file)

			require.Len(t, store.mcpClientConfigUpdates, 1, "removing %s from config.json must update the stored client", tc.name)
		})
	}
}

func TestMergeMCPConfig_UpgradeKeepsUIEditsOfNewFields(t *testing.T) {
	initTestLogger()
	for _, tc := range mcpHashFieldCases() {
		t.Run(tc.name, func(t *testing.T) {
			file := hashFieldClient()
			tc.edit(file)

			stored := hashFieldClient()
			stored.ID = "mcp-existing"
			stored.ConfigHash = hashBeforeSixFields
			tc.revert(stored)

			store, cfg := mergeOne(t, stored, file)

			require.Empty(t, store.mcpClientConfigUpdates, "an untouched file must not overwrite the stored %s after the upgrade", tc.name)
			require.Len(t, store.mcpClientConfigHashUpdates, 1, "the stored hash moves to the current form once")
			require.Equal(t, [3]string{"mcp-existing", hashBeforeSixFields, mcpFileHash(t, file)}, store.mcpClientConfigHashUpdates[0])
			require.Len(t, cfg.boot.mcpClients, 1)
			require.Equal(t, mcpFileHash(t, file), cfg.boot.mcpClients[0].ConfigHash)
		})
	}
}

func TestMergeMCPConfig_UpgradeWithDefaultsChangesNothing(t *testing.T) {
	initTestLogger()
	file := hashFieldClient()
	stored := hashFieldClient()
	stored.ID = "mcp-existing"
	stored.ConfigHash = hashBeforeSixFields
	require.NotEqual(t, hashBeforeSixFields, mcpFileHash(t, file), "every client moves to the current hash format")

	store, _ := mergeOne(t, stored, file)

	require.Empty(t, store.mcpClientConfigUpdates)
	require.Equal(t, [][3]string{{"mcp-existing", hashBeforeSixFields, mcpFileHash(t, file)}}, store.mcpClientConfigHashUpdates)
}

func TestMergeMCPConfig_UpgradeWithAllNewFieldsKeepsUIEdits(t *testing.T) {
	initTestLogger()
	file := hashFieldClient()
	for _, tc := range mcpHashFieldCases() {
		tc.edit(file)
	}
	stored := hashFieldClient()
	stored.ID = "mcp-existing"
	stored.ConfigHash = hashBeforeSixFields
	stored.ToolsToAutoExecute = schemas.WhiteList{"ui-only"}

	store, cfg := mergeOne(t, stored, file)

	require.Empty(t, store.mcpClientConfigUpdates)
	require.Len(t, store.mcpClientConfigHashUpdates, 1)
	require.Equal(t, schemas.WhiteList{"ui-only"}, cfg.boot.mcpClients[0].ToolsToAutoExecute)
}

func TestMergeMCPConfig_UpgradeWithPricedClientKeepsUIEdits(t *testing.T) {
	initTestLogger()
	file := hashFieldClient()
	file.ToolPricing = map[string]float64{"search": 0.5}
	file.AllowByDefault = true

	stored := hashFieldClient()
	stored.ID = "mcp-existing"
	stored.ConfigHash = hashBeforeSixFields
	stored.ToolPricing = map[string]float64{"search": 0.5}

	store, _ := mergeOne(t, stored, file)

	require.Empty(t, store.mcpClientConfigUpdates)
	require.Len(t, store.mcpClientConfigHashUpdates, 1)
}

func TestMergeMCPConfig_UpgradeWithSimultaneousFileEditApplies(t *testing.T) {
	initTestLogger()
	file := hashFieldClient()
	file.Description = "echo, renamed"
	file.ToolsToAutoExecute = schemas.WhiteList{"a"}
	file.AllowByDefault = true

	stored := hashFieldClient()
	stored.ID = "mcp-existing"
	stored.ConfigHash = hashBeforeSixFields

	store, _ := mergeOne(t, stored, file)

	require.Len(t, store.mcpClientConfigUpdates, 1, "an edit to a field that was already hashed is a file edit whatever else the upgrade changed")
	row := store.mcpClientConfigUpdates[0].Config
	require.Equal(t, "echo, renamed", row.Description)
	require.Equal(t, schemas.WhiteList{"a"}, row.ToolsToAutoExecute)
	require.True(t, row.AllowByDefault)
	require.Equal(t, mcpFileHash(t, file), store.mcpClientConfigUpdates[0].Config.ConfigHash)
}

// An edit to only a new field, made in the same restart as the upgrade, cannot be told from an
// untouched file: the stored hash was made without that field. It is kept as the stored value and
// the next edit applies.
func TestMergeMCPConfig_OnlyNewFieldEditDuringUpgradeIsNotApplied(t *testing.T) {
	initTestLogger()
	file := hashFieldClient()
	file.ToolsToAutoExecute = schemas.WhiteList{"a", "b"}

	stored := hashFieldClient()
	stored.ID = "mcp-existing"
	stored.ToolsToAutoExecute = schemas.WhiteList{"a"}
	stored.ConfigHash = hashBeforeSixFields

	store, _ := mergeOne(t, stored, file)
	require.Empty(t, store.mcpClientConfigUpdates)
	require.Len(t, store.mcpClientConfigHashUpdates, 1)

	next := hashFieldClient()
	next.ToolsToAutoExecute = schemas.WhiteList{"a", "b", "c"}
	stored.ConfigHash = store.mcpClientConfigHashUpdates[0][2]
	store2, _ := mergeOne(t, stored, next)
	require.Len(t, store2.mcpClientConfigUpdates, 1)
	require.Equal(t, schemas.WhiteList{"a", "b", "c"}, store2.mcpClientConfigUpdates[0].Config.ToolsToAutoExecute)
}

func TestMergeMCPConfig_FileEditKeepsMaxInstructionsLength(t *testing.T) {
	initTestLogger()
	declared := func(description string) *schemas.MCPClientConfig {
		c := hashFieldClient()
		c.Description = description
		c.MaxInstructionsLength = 5000
		return c
	}
	stored := declared("echo")
	stored.ID = "mcp-existing"
	stored.ConfigHash = mcpFileHash(t, declared("echo"))

	store, _ := mergeOne(t, stored, declared("echo, renamed"))

	require.Len(t, store.mcpClientConfigUpdates, 1)
	row := store.mcpClientConfigUpdates[0].Config
	require.Equal(t, 5000, row.MaxInstructionsLength, "the file declares max_instructions_length, the update must not reset it")
}

func TestSyncMCPConfigFromFile_KeepsMaxInstructionsLength(t *testing.T) {
	initTestLogger()
	store := NewMockConfigStore()
	store.mcpConfig = &schemas.MCPConfig{}
	declared := hashFieldClient()
	declared.MaxInstructionsLength = 5000
	stored := hashFieldClient()
	stored.ID = "mcp-existing"
	stored.MaxInstructionsLength = 5000
	stored.ConfigHash = mcpFileHash(t, declared)
	store.mcpClients = []*schemas.MCPClientConfig{stored}

	cfg := &Config{ConfigStore: store, boot: &bootConfig{client: &configstore.ClientConfig{}}}
	syncMCPConfigFromFile(context.Background(), cfg, &ConfigData{SourceOfTruth: SourceOfTruthConfigJSON, MCP: &MCPFileConfig{ClientConfigs: []*schemas.MCPClientConfig{declared}}}, store.mcpClients)

	require.Len(t, store.mcpClientConfigUpdates, 1, "config.json as source of truth rewrites the client every boot")
	row := store.mcpClientConfigUpdates[0].Config
	require.Equal(t, 5000, row.MaxInstructionsLength)
}

// billingToolsPricedHashBeforeHashFormat is the hash the last build before mcp_client_hash_format stored for
// billingToolsFileClient with prices search 0.25 and fetch 0.1, pinned as that build computed it.
const billingToolsPricedHashBeforeHashFormat = "5ea0d1af2075a7e3c66ca4aa777bf29f39329c880619556665f29ce114d1e717"

// TestLoadMCPConfig_UpgradeKeepsDeletedToolPrice: a build that hashed prices also stored them, so a price
// missing from its row was deleted in the dashboard, and the upgrade must not add it back from the file.
func TestLoadMCPConfig_UpgradeKeepsDeletedToolPrice(t *testing.T) {
	initTestLogger()
	ctx := context.Background()
	filePrices := map[string]float64{"search": 0.25, "fetch": 0.1}
	store := createTestSQLiteConfigStore(t, t.TempDir())
	old := billingToolsFileClient(false, filePrices)
	old.ID = "billing-1"
	old.ConfigHash = billingToolsPricedHashBeforeHashFormat
	require.NoError(t, store.CreateMCPClientConfig(ctx, old, nil))
	editStoredMCPClient(t, store, "billing_tools", func(row *tables.TableMCPClient) {
		row.ToolPricing = map[string]float64{"search": 0.25}
	})

	bootMCPToolPricing(t, store, "", billingToolsFileClient(false, filePrices))

	row, err := store.GetMCPClientByName(ctx, "billing_tools")
	require.NoError(t, err)
	require.Equal(t, map[string]float64{"search": 0.25}, row.ToolPricing)
	require.Equal(t, mcpFileClientHash(t, billingToolsFileClient(false, filePrices)), row.ConfigHash)
}
