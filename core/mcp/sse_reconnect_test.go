package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	mcpgo "github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/mark3labs/mcp-go/server/servertest"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// =============================================================================
// SSE: a dropped event stream is flagged by the loss hook and repaired by the
// periodic checker.
// =============================================================================

// TestSSEStreamDropped_CheckerReconnects covers the SSE half of the same gap
// the STDIO respawn test covers in the integration suite. On a server-side
// close mcp-go invokes OnConnectionLost, so handleSSEConnectionLost marks the
// entry Unstable with a transport_lost failure. It does not convert transport
// death into Conn == nil, so the client sits on the checker's live-connection
// branch and that branch's reconnect is the only thing that heals it.
//
// httptest's CloseClientConnections drops the established stream while the
// server keeps accepting new ones, which is exactly the recoverable shape: an
// idle timeout or a proxy hang-up rather than a server that has gone away.
// Until the checker runs, a call over the dropped stream fails rather than
// waiting out the tool execution timeout.
func TestSSEStreamDropped_CheckerReconnects(t *testing.T) {
	s := server.NewMCPServer("test-sse-reconnect", "1.0.0", server.WithToolCapabilities(true))
	s.AddTool(
		mcpgo.NewTool("echo", mcpgo.WithDescription("Echo tool")),
		func(_ context.Context, _ mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
			return mcpgo.NewToolResultText("ok"), nil
		},
	)
	ts := servertest.NewTestServer(s)
	t.Cleanup(ts.Close)

	m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), nil, &MockLogger{}, nil)
	config := &schemas.MCPClientConfig{
		ID:                   "client-sse-reconnect",
		Name:                 "sse-client",
		AuthType:             schemas.MCPAuthTypeNone,
		ConnectionType:       schemas.MCPConnectionTypeSSE,
		ConnectionString:     schemas.NewSecretVar(ts.URL + "/sse"),
		ToolsToExecute:       []string{"*"},
		ToolExecutionTimeout: 3 * time.Second,
	}
	accountOf(m).set(config)
	require.NoError(t, m.connectToMCPClient(context.Background(), config))
	// Registered after ts.Close above so it runs BEFORE it (t.Cleanup is LIFO):
	// a live SSE stream keeps httptest.Server.Close blocked indefinitely.
	t.Cleanup(func() {
		_ = m.RemoveClient(config.ID)
		ts.CloseClientConnections()
	})

	before, ok := snapshotClientState(m, config.ID)
	require.True(t, ok)
	require.NotNil(t, before.Conn)
	require.Equal(t, schemas.MCPConnectionStateHealthy, before.State)

	// Drop every established stream. The server keeps listening, so a fresh
	// dial still succeeds.
	ts.CloseClientConnections()

	// Register a tool the dead session never saw. ToolMap is deliberately kept
	// as last-known-good when a connection fails, so asserting the original echo
	// tool at the end would pass on stale state; only a tool that appeared after
	// the drop proves list_tools actually re-ran over the replacement.
	s.AddTool(
		mcpgo.NewTool("reconnected", mcpgo.WithDescription("registered only after the stream was dropped")),
		func(_ context.Context, _ mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
			return mcpgo.NewToolResultText("ok"), nil
		},
	)

	// The loss hook flags the drop on the same connection: Unstable with a transport_lost failure,
	// still attached, generation unchanged. Only the checker replaces it.
	require.Eventually(t, func() bool {
		st, exists := snapshotClientState(m, config.ID)
		return exists &&
			st.State == schemas.MCPConnectionStateUnstable &&
			st.LastFailure != nil && st.LastFailure.Stage == schemas.MCPConnectionFailureStageTransportLost &&
			st.ConnGeneration == before.ConnGeneration &&
			st.Conn == before.Conn
	}, 5*time.Second, 50*time.Millisecond, "a dropped SSE stream is flagged by the loss hook without detaching the connection")

	callStarted := time.Now()
	_, bErr := executeEchoTool(m, config.Name+"-echo")
	require.NotNil(t, bErr, "a call over the dropped stream fails")
	assert.Less(t, time.Since(callStarted), config.ToolExecutionTimeout, "without waiting out the tool execution timeout")

	// Why the post-reconnect tool assertion is not vacuous: right now the entry
	// still carries the pre-drop list, and cannot possibly carry the tool that
	// was registered after it. Asserting the original echo tool at the end would
	// therefore pass on this stale state alone.
	stale, ok := snapshotClientState(m, config.ID)
	require.True(t, ok)
	require.Contains(t, stale.ToolMap, config.Name+"-echo", "the pre-drop tool list is retained as last-known-good")
	require.NotContains(t, stale.ToolMap, config.Name+"-reconnected", "and cannot contain a tool registered after the drop until rediscovery runs")

	checker := NewClientConnectionChecker(m, config.ID, time.Minute, false, &MockLogger{})
	next, onSteady := checker.performCheck()
	assert.Equal(t, UnstableConnectionCheckInterval, next, "the failed check keeps the unstable cadence")
	assert.False(t, onSteady)

	require.Eventually(t, func() bool {
		after, exists := snapshotClientState(m, config.ID)
		return exists &&
			after.State == schemas.MCPConnectionStateHealthy &&
			after.ConnGeneration > before.ConnGeneration
	}, 30*time.Second, 100*time.Millisecond, "the checker's reconnect must re-establish the stream")

	after, ok := snapshotClientState(m, config.ID)
	require.True(t, ok)
	assert.NotSame(t, before.Conn, after.Conn, "the dead stream must be replaced, not re-probed")
	assert.Contains(t, after.ToolMap, config.Name+"-reconnected",
		"rediscovery must run over the replacement connection, and only a tool registered after the drop can show that")
	assert.Contains(t, after.ToolMap, config.Name+"-echo", "without losing what the client already had")
}

// TestSSEListFailureSendsOneListPerProbeAttempt: the health check of a live SSE connection goes
// through the same checkLiveConnection path as a sticky HTTP one, so a failing tools/list is sent
// once per probe attempt (ProbeRetryConfig owns the retries), the client is marked unstable at
// stage list_tools, and the next check after the fault clears marks it healthy with its failure
// record cleared.
func TestSSEListFailureSendsOneListPerProbeAttempt(t *testing.T) {
	var lists atomic.Int32
	var listFail atomic.Bool
	hooks := &server.Hooks{}
	// The hook gets the raw JSON-RPC message before it is dispatched; an error it returns is the answer.
	hooks.AddOnRequestInitialization(func(_ context.Context, _ any, message any) error {
		raw, _ := message.(json.RawMessage)
		var req struct {
			Method string `json:"method"`
		}
		if json.Unmarshal(raw, &req) != nil || req.Method != string(mcpgo.MethodToolsList) {
			return nil
		}
		lists.Add(1)
		if listFail.Load() {
			return errors.New("tools/list failed (injected)")
		}
		return nil
	})
	s := server.NewMCPServer("test-sse-list-once", "1.0.0", server.WithToolCapabilities(false), server.WithHooks(hooks))
	s.AddTool(mcpgo.NewTool("echo", mcpgo.WithDescription("Echo tool")),
		func(context.Context, mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
			return mcpgo.NewToolResultText("ok"), nil
		})
	ts := servertest.NewTestServer(s)
	t.Cleanup(ts.Close)

	m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), nil, &MockLogger{}, nil)
	config := &schemas.MCPClientConfig{
		ID:               "client-sse-list-once",
		Name:             "sselistonce",
		AuthType:         schemas.MCPAuthTypeNone,
		ConnectionType:   schemas.MCPConnectionTypeSSE,
		ConnectionString: schemas.NewSecretVar(ts.URL + "/sse"),
		ToolsToExecute:   []string{"*"},
	}
	accountOf(m).set(config)
	require.NoError(t, m.connectToMCPClient(context.Background(), config))
	// Registered after ts.Close so it runs before it: a live SSE stream keeps Close blocked.
	t.Cleanup(func() {
		_ = m.RemoveClient(config.ID)
		ts.CloseClientConnections()
		_ = m.Cleanup()
	})

	state, ok := snapshotClientState(m, config.ID)
	require.True(t, ok)
	require.Equal(t, schemas.MCPConnectionStateHealthy, state.State)
	require.NotNil(t, state.Conn)
	checker := NewClientConnectionChecker(m, config.ID, time.Minute, false, &MockLogger{})
	before := lists.Load()

	listFail.Store(true)
	require.False(t, checker.checkLiveConnection(state.Conn, config.Name, state.ConnGeneration))
	failed := requireFailureStage(t, m, config.ID, schemas.MCPConnectionFailureStageListTools)
	assert.Contains(t, failed.LastFailure.Message, "tools/list failed (injected)")
	assert.Equal(t, before+int32(ProbeRetryConfig.MaxRetries)+1, lists.Load(), "one tools/list per probe attempt")
	assert.Contains(t, failed.ToolMap, config.Name+"-echo", "the known tools are kept")

	listFail.Store(false)
	require.True(t, checker.checkLiveConnection(state.Conn, config.Name, state.ConnGeneration))
	requireRecovered(t, m, config.ID)
}
