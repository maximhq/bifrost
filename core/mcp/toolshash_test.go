package mcp

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	mcpgo "github.com/mark3labs/mcp-go/mcp"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestComputeToolsHash_StableAcrossMapIterationOrder pins the core property
// the gating logic depends on: hashing the same content twice (built via
// different map literals, so iteration order differs) must produce the same
// hash — Go's json.Marshal already sorts map string keys, but this asserts
// that invariant directly rather than trusting it implicitly.
func TestComputeToolsHash_StableAcrossMapIterationOrder(t *testing.T) {
	toolsA := map[string]schemas.ChatTool{"b": {Type: "function"}, "a": {Type: "function"}}
	toolsB := map[string]schemas.ChatTool{"a": {Type: "function"}, "b": {Type: "function"}}

	assert.Equal(t, computeDiscoveryHash(&schemas.MCPDiscovery{Tools: toolsA}), computeDiscoveryHash(&schemas.MCPDiscovery{Tools: toolsB}))
}

// TestComputeToolsHash_DiffersOnContentChange confirms the hash actually
// reflects content, not just key sets — a change to a tool's own fields
// (not just which names are present) must produce a different hash.
func TestComputeToolsHash_DiffersOnContentChange(t *testing.T) {
	base := computeDiscoveryHash(&schemas.MCPDiscovery{Tools: map[string]schemas.ChatTool{"echo": {Type: "function"}}})
	changedType := computeDiscoveryHash(&schemas.MCPDiscovery{Tools: map[string]schemas.ChatTool{"echo": {Type: "custom"}}})

	assert.NotEqual(t, base, changedType)
}

// A tool's annotations and metadata are left out of ChatTool's JSON, so the hash covers them on its own:
// an upstream that only retitles a tool still counts as a change.
func TestComputeDiscoveryHash_CoversToolMetadata(t *testing.T) {
	hash := func(tool schemas.ChatTool) string {
		return computeDiscoveryHash(&schemas.MCPDiscovery{Tools: map[string]schemas.ChatTool{"echo": tool}})
	}
	base := hash(schemas.ChatTool{Type: "function"})
	assert.NotEqual(t, base, hash(schemas.ChatTool{Type: "function", MCP: &schemas.MCPToolMetadata{Title: "Echo"}}))
	assert.NotEqual(t, base, hash(schemas.ChatTool{Type: "function", Annotations: &schemas.MCPToolAnnotations{ReadOnlyHint: schemas.Ptr(true)}}))
}

// TestSetClientDiscovery_UnchangedTools_DoesNotFireCallback pins the funnel's
// gating: rediscovering byte-identical tools must not re-notify — the
// registered callback's whole purpose (persist to DB, resync the local MCP
// server) is wasted work when nothing actually changed.
func TestSetClientDiscovery_UnchangedTools_DoesNotFireCallback(t *testing.T) {
	m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), nil, &MockLogger{}, nil)
	config := &schemas.MCPClientConfig{ID: "client-1", Name: "client-one"}
	putClient(m, &schemas.MCPClientState{Name: config.Name, ExecutionConfig: config})

	tools := map[string]schemas.ChatTool{"echo": {Type: "function"}}

	callCount := 0
	m.SetDiscoveryChangeCallback(func(clientID, name string, discovery *schemas.MCPDiscovery) {
		callCount++
	})

	m.SetClientDiscovery(config.ID, &schemas.MCPDiscovery{Tools: tools})
	require.Equal(t, 1, callCount, "the first discovery must always fire")

	// Re-set with the exact same content (a fresh map literal, so this isn't
	// just testing pointer equality).
	m.SetClientDiscovery(config.ID, &schemas.MCPDiscovery{Tools: map[string]schemas.ChatTool{"echo": {Type: "function"}}})
	assert.Equal(t, 1, callCount, "an unchanged rediscovery must not re-fire the callback")

	// A genuine change must still fire.
	m.SetClientDiscovery(config.ID, &schemas.MCPDiscovery{Tools: map[string]schemas.ChatTool{"echo": {Type: "function"}, "new-tool": {Type: "function"}}})
	assert.Equal(t, 2, callCount, "a genuine content change must fire")
}

// TestWriteBackTools_UnchangedTools_DoesNotFireCallback covers the periodic
// checker's own refresh path — the highest-frequency firing point, and the
// one most likely to rediscover identical tools tick after tick.
func TestWriteBackTools_UnchangedTools_DoesNotFireCallback(t *testing.T) {
	manager := &MCPManager{
		ctx:            context.Background(),
		discoveryStore: NewDiscoveryStore(nil, nil),
		logger:         &MockLogger{},
		account:        newTestAccount(),
		clientMap:      map[string]*clientConn{},
	}
	state, config := newSyncTestClientState("client-checker", "checker-client", schemas.MCPAuthTypeHeaders)
	putClient(manager, state)

	callCount := 0
	manager.SetDiscoveryChangeCallback(func(clientID, name string, discovery *schemas.MCPDiscovery) {
		callCount++
	})

	tools := map[string]schemas.ChatTool{"echo": {Type: "function"}}

	manager.writeBackDiscovery(config.ID, 0, &schemas.MCPDiscovery{Tools: tools}, false)
	require.Equal(t, 1, callCount)

	manager.writeBackDiscovery(config.ID, 0, &schemas.MCPDiscovery{Tools: map[string]schemas.ChatTool{"echo": {Type: "function"}}}, false)
	assert.Equal(t, 1, callCount, "an unchanged tick must not re-fire")

	manager.writeBackDiscovery(config.ID, 0, &schemas.MCPDiscovery{Tools: map[string]schemas.ChatTool{}}, false)
	assert.Equal(t, 2, callCount, "the server legitimately losing all its tools is still a genuine change")
}

// TestAddClient_RestoreFromStore_SeedsHashSoSubsequentIdenticalDiscoveryNoOps
// pins that adding a client whose discovery the store already holds (which
// deliberately doesn't fire the callback, per TestAddClient_RestoreFromStore_
// DoesNotFireToolsChangeCallback in toolschangecallback_test.go) still seeds
// LastDiscoveryHash — otherwise the first real discovery after a restart would
// look like a "change" even when it rediscovers the exact same tools,
// causing a needless persist/resync immediately after every boot.
func TestAddClient_RestoreFromStore_SeedsHashSoSubsequentIdenticalDiscoveryNoOps(t *testing.T) {
	m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), nil, &MockLogger{}, nil)
	t.Cleanup(func() { _ = m.Cleanup() })

	callCount := 0
	m.SetDiscoveryChangeCallback(func(clientID, name string, discovery *schemas.MCPDiscovery) {
		callCount++
	})

	config := &schemas.MCPClientConfig{
		ID:                "restore-seed-client",
		Name:              "restore_seed_client",
		ConnectionType:    schemas.MCPConnectionTypeHTTP,
		ConnectionString:  schemas.NewSecretVar("https://example.invalid/mcp"),
		AuthType:          schemas.MCPAuthTypePerUserHeaders,
		PerUserHeaderKeys: []string{"X-User-Token"},
	}
	require.NoError(t, m.discoveryStore.SetDiscovery(context.Background(), config, &schemas.MCPDiscovery{Tools: map[string]schemas.ChatTool{"restore_seed_client-a": {Type: "function"}}}))
	require.NoError(t, addClient(context.Background(), m, config))
	require.Equal(t, 0, callCount, "adding a client the store already holds must not itself fire")

	// Simulate the periodic checker rediscovering the exact same tools right
	// after boot — must not fire, since nothing actually changed from what
	// was restored.
	m.SetClientDiscovery(config.ID, &schemas.MCPDiscovery{Tools: map[string]schemas.ChatTool{"restore_seed_client-a": {Type: "function"}}})
	assert.Equal(t, 0, callCount, "rediscovering the exact tools that were just restored must not fire")
}

// TestAddClient_StoreRestoredDiscoveryWithoutTools_SeedsHash pins the same seeding for a saved
// discovery that has no tools: the discovery store already holds what the client's row saved, as
// a store filled from the rows at startup does, and a saved discovery with only resources, only
// resource templates or only prompts still seeds LastDiscoveryHash. Rediscovering exactly what was
// saved then fires no change callback and the hosted MCP server is not resynced for it. Each saved
// discovery has the empty tool map a row reads back after a discovery that found no tools.
func TestAddClient_StoreRestoredDiscoveryWithoutTools_SeedsHash(t *testing.T) {
	cases := map[string]func() *schemas.MCPDiscovery{
		"resources only": func() *schemas.MCPDiscovery {
			return &schemas.MCPDiscovery{Tools: map[string]schemas.ChatTool{}, Resources: []mcpgo.Resource{mcpgo.NewResource("file:///handbook.md", "handbook")}}
		},
		"resource templates only": func() *schemas.MCPDiscovery {
			return &schemas.MCPDiscovery{Tools: map[string]schemas.ChatTool{}, ResourceTemplates: []mcpgo.ResourceTemplate{mcpgo.NewResourceTemplate("repo://{name}", "repo")}}
		},
		"prompts only": func() *schemas.MCPDiscovery {
			return &schemas.MCPDiscovery{Tools: map[string]schemas.ChatTool{}, Prompts: []mcpgo.Prompt{mcpgo.NewPrompt("docs-review")}}
		},
	}
	for name, saved := range cases {
		t.Run(name, func(t *testing.T) {
			// Unreachable, so the first discovery addClient runs for a client without tools fails
			// and the identical rediscovery below is the only one.
			down := httptest.NewServer(http.NotFoundHandler())
			down.Close()
			m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), nil, &MockLogger{}, nil)
			t.Cleanup(func() { _ = m.Cleanup() })
			var callCount atomic.Int32
			m.SetDiscoveryChangeCallback(func(string, string, *schemas.MCPDiscovery) { callCount.Add(1) })

			config := &schemas.MCPClientConfig{
				ID: "store-restored", Name: "docs", AuthType: schemas.MCPAuthTypeHeaders, ConnectionType: schemas.MCPConnectionTypeHTTP,
				ConnectionString: schemas.NewSecretVar(down.URL), ToolsToExecute: []string{"*"}, NeedsSessionStickiness: schemas.Ptr(false),
			}
			require.NoError(t, m.discoveryStore.SetDiscovery(context.Background(), config, saved()))
			require.NoError(t, addClient(context.Background(), m, config))
			restored, ok := snapshotClientState(m, config.ID)
			require.True(t, ok)
			assert.Equal(t, computeDiscoveryHash(saved()), restored.LastDiscoveryHash, "adding the client must seed the hash from what the store holds")
			require.Equal(t, int32(0), callCount.Load(), "adding the client must not itself fire")

			m.SetClientDiscovery(config.ID, saved())
			assert.Equal(t, int32(0), callCount.Load(), "rediscovering exactly what the store held must not fire")
			rediscovered, ok := snapshotClientState(m, config.ID)
			require.True(t, ok)
			assert.Equal(t, restored.LastDiscoveryHash, rediscovered.LastDiscoveryHash, "an identical rediscovery must not change the hash")
		})
	}
}
