package lib

import (
	"context"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/stretchr/testify/require"
	"testing"
)

func TestMCPFileCheckpointAppliesTLSAddedAfterOmission(t *testing.T) {
	initTestLogger()
	ctx := context.Background()
	store := createTestSQLiteConfigStore(t, t.TempDir())
	client := func(ca string) *schemas.MCPClientConfig {
		c := &schemas.MCPClientConfig{ID: "checkpoint-client", Name: "checkpoint_client", ConnectionType: schemas.MCPConnectionTypeHTTP, ConnectionString: schemas.NewSecretVar("https://example.com/mcp"), AuthType: schemas.MCPAuthTypeHeaders, ToolsToExecute: schemas.WhiteList{"*"}}
		if ca != "" {
			c.TLSConfig = &schemas.MCPTLSConfig{CACertPEM: schemas.NewSecretVar(ca)}
		}
		return c
	}
	initial := client("CA-A")
	initial.ConfigHash = "initial"
	require.NoError(t, store.CreateMCPClientConfig(ctx, initial, nil))
	load := func(c *schemas.MCPClientConfig) {
		cfg := &Config{ConfigStore: store, boot: &bootConfig{client: &configstore.ClientConfig{}}}
		loadMCPConfig(ctx, cfg, &ConfigData{MCP: &MCPFileConfig{ClientConfigs: []*schemas.MCPClientConfig{c}}})
		require.Len(t, cfg.boot.mcpClients, 1)
	}
	load(client(""))
	kept, err := store.GetMCPClientByName(ctx, "checkpoint_client")
	require.NoError(t, err)
	require.Equal(t, "CA-A", kept.TLSConfig.CACertPEM.GetValue())
	load(client("CA-B"))
	changed, err := store.GetMCPClientByName(ctx, "checkpoint_client")
	require.NoError(t, err)
	require.Equal(t, "CA-B", changed.TLSConfig.CACertPEM.GetValue())
	load(client("CA-B"))
	same, err := store.GetMCPClientByName(ctx, "checkpoint_client")
	require.NoError(t, err)
	require.Equal(t, "CA-B", same.TLSConfig.CACertPEM.GetValue())
}
