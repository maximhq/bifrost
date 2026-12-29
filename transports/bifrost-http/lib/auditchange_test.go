package lib

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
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

func TestAuditRecordKeyDoesNotCollideWithString(t *testing.T) {
	ctx := &fasthttp.RequestCtx{}
	const otherKey = "bifrost-audit-changes"
	ctx.SetUserValue(otherKey, "unrelated")
	RecordAuditChange(ctx, "pricing.synced", "pricing", "pricing", "Pricing", nil, nil)
	if ctx.UserValue(otherKey) != "unrelated" {
		t.Fatal("audit record overwrote a string key with the same spelling")
	}
	changes, _ := ctx.Value(configstore.AuditChangesUserValueKey).([]configstore.AuditChange)
	if len(changes) != 1 || changes[0].EventName != "pricing.synced" {
		t.Fatalf("unexpected audit changes: %+v", changes)
	}
}

func TestAuditRecordSetAfterAndDiscard(t *testing.T) {
	ctx := &fasthttp.RequestCtx{}
	first := RecordAuditChange(ctx, "team.created", "team", "t1", "Team", nil, map[string]any{"name": "as written"})
	second := RecordAuditChange(ctx, "team.updated", "team", "t2", "Team 2", nil, map[string]any{"name": "b"})
	first.SetAfter(map[string]any{"name": "reloaded"})
	second.Discard()
	changes := ctx.UserValue(configstore.AuditChangesUserValueKey).([]configstore.AuditChange)
	if len(changes) != 2 {
		t.Fatalf("got %d changes, want 2", len(changes))
	}
	if string(changes[0].After) != `{"name":"reloaded"}` || changes[0].Discarded {
		t.Fatalf("first change = %+v", changes[0])
	}
	if !changes[1].Discarded {
		t.Fatal("second change should be discarded")
	}
}

func TestAuditChangeSurvivesRawMessageMutation(t *testing.T) {
	ctx := &fasthttp.RequestCtx{}
	before, after := json.RawMessage(`{"name":"a"}`), json.RawMessage(`{"name":"b"}`)
	rec := RecordAuditChange(ctx, "team.updated", "team", "t1", "Team", before, after)
	before[2], after[2] = 'X', 'X'
	changes := ctx.UserValue(configstore.AuditChangesUserValueKey).([]configstore.AuditChange)
	if string(changes[0].Before) != `{"name":"a"}` || string(changes[0].After) != `{"name":"b"}` {
		t.Fatalf("recorded change was altered: before=%s after=%s", changes[0].Before, changes[0].After)
	}
	refined := json.RawMessage(`{"name":"c"}`)
	rec.SetAfter(refined)
	refined[2] = 'X'
	changes = ctx.UserValue(configstore.AuditChangesUserValueKey).([]configstore.AuditChange)
	if string(changes[0].After) != `{"name":"c"}` {
		t.Fatalf("refined after was altered: %s", changes[0].After)
	}
}

func TestAuditRecordNilIsNoop(t *testing.T) {
	rec := RecordAuditChange(nil, "team.created", "team", "t1", "Team", nil, nil)
	encoded := false
	rec.SetAfter(marshalSpy{&encoded})
	rec.SetOutcome("team.updated", marshalSpy{&encoded})
	rec.Discard()
	if encoded {
		t.Fatal("a nil record must not encode the after state")
	}
}

// marshalSpy reports whether it was encoded.
type marshalSpy struct{ encoded *bool }

func (s marshalSpy) MarshalJSON() ([]byte, error) {
	*s.encoded = true
	return []byte("{}"), nil
}

// BenchmarkRecordAuditChange measures a management write's audit record, for callers that ignore the handle.
func BenchmarkRecordAuditChange(b *testing.B) {
	before := map[string]any{"name": "before", "description": "d"}
	after := map[string]any{"name": "after", "description": "d"}
	ctx := &fasthttp.RequestCtx{}
	b.ReportAllocs()
	for b.Loop() {
		ctx.ResetUserValues()
		RecordAuditChange(ctx, "team.updated", "team", "t1", "Team", before, after)
	}
}

func TestAuditRecordSetAfterKeepsSnapshotOnEncodeFailure(t *testing.T) {
	ctx := &fasthttp.RequestCtx{}
	rec := RecordAuditChange(ctx, "team.created", "team", "t1", "Team", nil, map[string]any{"name": "t"})
	rec.SetAfter(make(chan int))
	rec.SetOutcome("team.updated", make(chan int))
	changes := ctx.UserValue(configstore.AuditChangesUserValueKey).([]configstore.AuditChange)
	if changes[0].EventName != "team.created" {
		t.Fatalf("an unencodable result changed the original event to %q", changes[0].EventName)
	}
	if string(changes[0].After) != `{"name":"t"}` {
		t.Fatalf("after = %s, want the commit-time snapshot", changes[0].After)
	}
	rec.SetAfter(nil)
	changes = ctx.UserValue(configstore.AuditChangesUserValueKey).([]configstore.AuditChange)
	if changes[0].After != nil {
		t.Fatalf("after = %s, want nil", changes[0].After)
	}
	for name, typedNil := range map[string]any{"raw message": json.RawMessage(nil), "pointer": (*struct{ Name string })(nil)} {
		rec.SetAfter(map[string]any{"name": "t"})
		rec.SetAfter(typedNil)
		changes = ctx.UserValue(configstore.AuditChangesUserValueKey).([]configstore.AuditChange)
		if changes[0].After != nil {
			t.Fatalf("typed nil %s: after = %s, want nil", name, changes[0].After)
		}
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
