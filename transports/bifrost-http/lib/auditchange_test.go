package lib

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAuditSnapshotAppliesDropFieldsToRawMessage(t *testing.T) {
	raw := json.RawMessage(`{"name":"a","secret":"s3cret"}`)
	got := AuditSnapshot(raw, "secret")
	if string(got) != `{"name":"a"}` {
		t.Fatalf("got %s, want secret dropped", got)
	}
}

func TestAuditSnapshotRawMessagePassthroughWithoutDropFields(t *testing.T) {
	raw := json.RawMessage(`{"name":"a"}`)
	if got := AuditSnapshot(raw); string(got) != `{"name":"a"}` {
		t.Fatalf("got %s", got)
	}
}

// TestLastConfigFileAppliedAt checks which restarts count as applying config.json over the store: none when the
// file is unchanged in split mode, an edited mcp.tool_manager_config with or without a client section, an edited
// provider or provider key, a new or edited MCP client or virtual MCP, and every restart when the file is the source of truth, its hashes
// unchanged. A client section that validation refuses, which ends startup, does not count.
func TestLastConfigFileAppliedAt(t *testing.T) {
	initTestLogger()
	dir := createTempDir(t)
	ctx := context.Background()
	mcpClients, virtualMCPs, keyWeight, moreKeys := "[]", "[]", 1, ""
	load := func(sourceOfTruth, client, toolManager string, retries int) (bool, error) {
		t.Helper()
		file := fmt.Sprintf(`{"source_of_truth":%q,%s"mcp":{"tool_manager_config":%s,"client_configs":%s,"virtual_mcps":%s},
			"providers":{"openai":{"keys":[{"name":"k1","value":"sk-test","models":["*"],"weight":%d}%s],"network_config":{"max_retries":%d}}},
			"config_store":{"enabled":true,"type":"sqlite","config":{"path":%q}}}`, sourceOfTruth, client, toolManager, mcpClients, virtualMCPs, keyWeight, moreKeys, retries, filepath.Join(dir, "config.db"))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "config.json"), []byte(file), 0o600))
		lastConfigFileAppliedNano.Store(0)
		config, err := LoadConfig(ctx, dir)
		if err == nil {
			config.Close(ctx)
		}
		_, applied := LastConfigFileAppliedAt()
		return applied, err
	}
	start := func(sourceOfTruth, client, toolManager string, retries int) bool {
		t.Helper()
		applied, err := load(sourceOfTruth, client, toolManager, retries)
		require.NoError(t, err)
		return applied
	}

	start("split", "", `{"max_agent_depth":5}`, 1)
	require.False(t, start("split", "", `{"max_agent_depth":5}`, 1), "unchanged file")
	require.True(t, start("split", "", `{"max_agent_depth":6}`, 1), "edited tool manager, no client section")
	require.True(t, start("split", "", `{"max_agent_depth":6}`, 2), "edited provider")
	keyWeight = 2
	require.True(t, start("split", "", `{"max_agent_depth":6}`, 2), "edited provider key")
	require.False(t, start("split", "", `{"max_agent_depth":6}`, 2), "unchanged file after a key edit")
	moreKeys = `,{"name":"k2","value":"sk-test2","models":["*"],"weight":1}`
	require.True(t, start("split", "", `{"max_agent_depth":6}`, 2), "new key of a stored provider")
	require.False(t, start("split", "", `{"max_agent_depth":6}`, 2), "unchanged file after a new key")

	client := `"client":{"drop_excess_requests":true},`
	require.True(t, start("split", client, `{"max_agent_depth":6}`, 2), "new client section")
	require.False(t, start("split", client, `{"max_agent_depth":6}`, 2), "unchanged file with a client section")
	applied, err := load("split", `"client":{"mcp_openapi_max_spec_mb":-1},`, `{"max_agent_depth":6}`, 2)
	require.ErrorContains(t, err, "mcp_openapi_max_spec_mb")
	require.False(t, applied, "refused client section")

	mcpClients = `[{"name":"m1","connection_type":"http","connection_string":"http://127.0.0.1:1/mcp"}]`
	require.True(t, start("split", client, `{"max_agent_depth":6}`, 2), "new MCP client")
	require.False(t, start("split", client, `{"max_agent_depth":6}`, 2), "unchanged file with an MCP client")
	mcpClients = `[{"name":"m1","connection_type":"http","connection_string":"http://127.0.0.1:1/mcp","tools_to_execute":["a"]}]`
	require.True(t, start("split", client, `{"max_agent_depth":6}`, 2), "edited MCP client")
	virtualMCPs = `[{"name":"v1","tools":[{"mcp_client_name":"m1","tool_names":["a"]}]}]`
	require.True(t, start("split", client, `{"max_agent_depth":6}`, 2), "new virtual MCP")
	require.False(t, start("split", client, `{"max_agent_depth":6}`, 2), "unchanged file with a virtual MCP")
	virtualMCPs = `[{"name":"v1","tools":[{"mcp_client_name":"m1","tool_names":["b"]}]}]`
	require.True(t, start("split", client, `{"max_agent_depth":6}`, 2), "edited virtual MCP")
	require.True(t, start("config.json", client, `{"max_agent_depth":6}`, 2), "unchanged file that is the source of truth")
	require.True(t, start("config.json", client, `{"max_agent_depth":6}`, 2), "and again on the next restart")
}

// TestLastConfigFileAppliedAtFirstStart checks that the first start on an empty store counts when the file has a
// client section, an mcp.tool_manager_config or a provider, and does not when it has none of them and the defaults are
// stored. Without a config store nothing counts, whatever the source of truth.
func TestLastConfigFileAppliedAtFirstStart(t *testing.T) {
	initTestLogger()
	for section, want := range map[string]bool{
		"": false,
		`"client":{"drop_excess_requests":true},`:                                                      true,
		`"mcp":{"tool_manager_config":{"max_agent_depth":5}},`:                                         true,
		`"providers":{"openai":{"keys":[{"name":"k1","value":"sk-test","models":["*"],"weight":1}]}},`: true,
	} {
		for _, tc := range []struct {
			sourceOfTruth string
			stored        bool
		}{{"split", true}, {"split", false}, {"config.json", false}} {
			dir := createTempDir(t)
			file := fmt.Sprintf(`{"source_of_truth":%q,%s"config_store":{"enabled":%t,"type":"sqlite","config":{"path":%q}}}`, tc.sourceOfTruth, section, tc.stored, filepath.Join(dir, "config.db"))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "config.json"), []byte(file), 0o600))
			lastConfigFileAppliedNano.Store(0)
			config, err := LoadConfig(context.Background(), dir)
			require.NoError(t, err)
			require.Equal(t, tc.stored, config.ConfigStore != nil)
			config.Close(context.Background())
			_, applied := LastConfigFileAppliedAt()
			require.Equal(t, want && tc.stored, applied, "%s %+v", section, tc)
		}
	}
}
