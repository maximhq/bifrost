package mcp

import (
	"context"
	"errors"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	mcpgo "github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newToolServer returns an MCP server that lists one tool, named tool.
func newToolServer(tool string) *server.MCPServer {
	s := server.NewMCPServer("reconfigure-"+tool, "1.0.0", server.WithToolCapabilities(true))
	s.AddTool(mcpgo.NewTool(tool), func(_ context.Context, _ mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
		return mcpgo.NewToolResultText(tool), nil
	})
	return s
}

// serveStreamable serves s over streamable HTTP and returns its URL.
func serveStreamable(t *testing.T, s *server.MCPServer) string {
	t.Helper()
	ts := httptest.NewServer(server.NewStreamableHTTPServer(s))
	t.Cleanup(ts.Close)
	return ts.URL
}

// serveSSE serves s over SSE only and returns the URL of its SSE endpoint.
func serveSSE(t *testing.T, s *server.MCPServer) string {
	t.Helper()
	ts := httptest.NewServer(server.NewSSEServer(s))
	// The SSE stream stays open until the client goes; Close would wait for it.
	t.Cleanup(func() {
		ts.CloseClientConnections()
		ts.Close()
	})
	return ts.URL + "/sse"
}

// installedToolNames lists the tools the client with this ID has installed, sorted.
func installedToolNames(m *MCPManager, id string) []string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	names := make([]string, 0)
	for name := range m.discoveryForID(context.Background(), id).GetTools() {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

// heldState returns the state of the manager's entry for id.
func heldState(m *MCPManager, id string) schemas.MCPConnectionState {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.clientMap[id].State
}

// newReconfigureManager returns a manager with a sticky http client named "reconf" connected to url.
func newReconfigureManager(t *testing.T, url string) (*MCPManager, *schemas.MCPClientConfig) {
	t.Helper()
	m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), nil, &MockLogger{}, nil)
	t.Cleanup(func() { _ = m.Cleanup() })
	record := &schemas.MCPClientConfig{
		ID:                     "reconf-id",
		Name:                   "reconf",
		ConnectionType:         schemas.MCPConnectionTypeHTTP,
		ConnectionString:       schemas.NewSecretVar(url),
		AuthType:               schemas.MCPAuthTypeNone,
		NeedsSessionStickiness: schemas.Ptr(true),
		ToolsToExecute:         []string{"*"},
	}
	require.NoError(t, addClient(context.Background(), m, record))
	require.Equal(t, schemas.MCPConnectionStateHealthy, heldState(m, record.ID))
	return m, record
}

// TestUpdateClient_ConnectionStringChangeRedialsTheNewTarget pins that a record pointing the client
// at another server tears the old connection down and connects to the new one under the same ID:
// the old server's tools go, the new server's are installed.
func TestUpdateClient_ConnectionStringChangeRedialsTheNewTarget(t *testing.T) {
	m, record := newReconfigureManager(t, serveStreamable(t, newToolServer("old_tool")))
	require.Equal(t, []string{"reconf-old_tool"}, installedToolNames(m, record.ID))

	newURL := serveStreamable(t, newToolServer("new_tool"))
	require.NoError(t, editClient(m, record.ID, func(c *schemas.MCPClientConfig) {
		c.ConnectionString = schemas.NewSecretVar(newURL)
	}))

	assert.Equal(t, newURL, heldRecord(m, record.ID).ConnectionString.GetValue())
	assert.Equal(t, schemas.MCPConnectionStateHealthy, heldState(m, record.ID))
	assert.Equal(t, []string{"reconf-new_tool"}, installedToolNames(m, record.ID), "the tools come from the new target only")
}

// TestUpdateClient_SwitchesAnHTTPClientToSSE pins that a record changing the connection type from
// http to sse is applied by dialing the new transport: an SSE-only server cannot be reached over
// streamable HTTP, so the client only turns healthy when the switch really redialed over SSE.
func TestUpdateClient_SwitchesAnHTTPClientToSSE(t *testing.T) {
	m, record := newReconfigureManager(t, serveStreamable(t, newToolServer("http_tool")))

	sseURL := serveSSE(t, newToolServer("sse_tool"))
	require.NoError(t, editClient(m, record.ID, func(c *schemas.MCPClientConfig) {
		c.ConnectionType = schemas.MCPConnectionTypeSSE
		c.ConnectionString = schemas.NewSecretVar(sseURL)
		c.NeedsSessionStickiness = nil
	}))

	assert.Equal(t, schemas.MCPConnectionTypeSSE, heldRecord(m, record.ID).ConnectionType)
	assert.Equal(t, schemas.MCPConnectionStateHealthy, heldState(m, record.ID))
	assert.Equal(t, []string{"reconf-sse_tool"}, installedToolNames(m, record.ID))
}

// TestUpdateClient_UnchangedConnectionKeepsTheLiveConnection pins that a record whose connection
// fields equal the held ones by value, though they are different pointers (a fetch-modify-put that
// echoes the GET body re-reads the row into fresh values), is not a reconfigure: the live
// connection and its tools stay.
func TestUpdateClient_UnchangedConnectionKeepsTheLiveConnection(t *testing.T) {
	m, record := newReconfigureManager(t, serveStreamable(t, newToolServer("kept_tool")))
	m.mu.RLock()
	connBefore, genBefore := m.clientMap[record.ID].Conn, m.clientMap[record.ID].ConnGeneration
	m.mu.RUnlock()

	require.NoError(t, editClient(m, record.ID, func(c *schemas.MCPClientConfig) {
		c.ConnectionString = schemas.NewSecretVar(record.ConnectionString.GetValue())
	}))

	m.mu.RLock()
	connAfter, genAfter := m.clientMap[record.ID].Conn, m.clientMap[record.ID].ConnGeneration
	m.mu.RUnlock()
	assert.Same(t, connBefore, connAfter, "an unchanged connection is not redialed")
	assert.Equal(t, genBefore, genAfter)
	assert.Equal(t, []string{"reconf-kept_tool"}, installedToolNames(m, record.ID))
}

// TestUpdateClient_FailedReconfigureDialReturnsAPlainError pins the contract the HTTP handler rolls
// back on: a new target that cannot be dialed returns an error that is not
// ErrMCPSharedConnectFailedAfterUpdate, and once the caller puts the old record back and reloads,
// the client is reconnected to its old target.
func TestUpdateClient_FailedReconfigureDialReturnsAPlainError(t *testing.T) {
	// Fail the dial at once instead of after the retry schedule.
	savedRetry := ConnectRetryConfig
	ConnectRetryConfig = RetryConfig{MaxRetries: 0, InitialBackoff: time.Millisecond, MaxBackoff: time.Millisecond}
	t.Cleanup(func() { ConnectRetryConfig = savedRetry })
	oldURL := serveStreamable(t, newToolServer("old_tool"))
	m, record := newReconfigureManager(t, oldURL)

	err := editClient(m, record.ID, func(c *schemas.MCPClientConfig) {
		c.ConnectionString = schemas.NewSecretVar("http://127.0.0.1:1/mcp")
	})
	require.Error(t, err)
	assert.False(t, errors.Is(err, ErrMCPSharedConnectFailedAfterUpdate), "a failed reconfigure must be rolled back, not kept")
	assert.Equal(t, schemas.MCPConnectionStateUnstable, heldState(m, record.ID))

	// The caller rolls the record back and reloads.
	accountOf(m).set(record)
	require.NoError(t, m.ReloadClient(context.Background(), record.ID))
	assert.Equal(t, oldURL, heldRecord(m, record.ID).ConnectionString.GetValue())
	assert.Equal(t, schemas.MCPConnectionStateHealthy, heldState(m, record.ID))
	assert.Equal(t, []string{"reconf-old_tool"}, installedToolNames(m, record.ID))
}

// TestUpdateClient_SwitchIntoPerUserHeadersParksTheClient pins that switching a client into an auth
// type with a one-time admin step brings it up the way AddClient does: parked in
// pending_verification, with the tools it had withdrawn.
func TestUpdateClient_SwitchIntoPerUserHeadersParksTheClient(t *testing.T) {
	m, record := newReconfigureManager(t, serveStreamable(t, newToolServer("shared_tool")))

	require.NoError(t, editClient(m, record.ID, func(c *schemas.MCPClientConfig) {
		c.AuthType = schemas.MCPAuthTypePerUserHeaders
		c.PerUserHeaderKeys = []string{"x-api-key"}
		c.NeedsSessionStickiness = nil
		c.PendingVerification = true
	}))

	assert.Equal(t, schemas.MCPConnectionStatePendingVerification, heldState(m, record.ID))
	assert.Empty(t, installedToolNames(m, record.ID), "tools discovered with the old auth are withdrawn")
}

// TestUpdateClient_RefusedReconfigureKeepsTheClient pins the switches the runtime cannot apply in
// place: into an OAuth auth type, which needs a browser sign-in, and to a connection type a record
// cannot point at. The client keeps its record and connection.
func TestUpdateClient_RefusedReconfigureKeepsTheClient(t *testing.T) {
	cases := []struct {
		name string
		edit func(*schemas.MCPClientConfig)
		want string
	}{
		{"into oauth", func(c *schemas.MCPClientConfig) { c.AuthType = schemas.MCPAuthTypeOauth }, "cannot be changed to oauth"},
		{"into per_user_oauth", func(c *schemas.MCPClientConfig) { c.AuthType = schemas.MCPAuthTypePerUserOauth }, "cannot be changed to per_user_oauth"},
		{"into openapi", func(c *schemas.MCPClientConfig) {
			c.ConnectionType = schemas.MCPConnectionTypeOpenAPI
			c.ConnectionString = nil
			c.OpenAPIConfig = &schemas.MCPOpenAPIConfig{
				Spec:    `{"openapi":"3.0.0","info":{"title":"t","version":"1"},"paths":{}}`,
				BaseURL: schemas.Ptr("http://127.0.0.1:1"),
			}
		}, "to or from openapi"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			url := serveStreamable(t, newToolServer("kept_tool"))
			m, record := newReconfigureManager(t, url)
			err := editClient(m, record.ID, tc.edit)
			require.ErrorContains(t, err, tc.want)
			assert.Equal(t, record.ConnectionType, heldRecord(m, record.ID).ConnectionType)
			assert.Equal(t, record.AuthType, heldRecord(m, record.ID).AuthType)
			assert.Equal(t, schemas.MCPConnectionStateHealthy, heldState(m, record.ID))
		})
	}
}

// TestUpdateClient_ReconfiguresADisabledClientWithoutDialing pins that a disabled client takes the
// new connection settings without being dialed, and is dialed with them once a later record
// enables it.
func TestUpdateClient_ReconfiguresADisabledClientWithoutDialing(t *testing.T) {
	m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), nil, &MockLogger{}, nil)
	t.Cleanup(func() { _ = m.Cleanup() })
	record := &schemas.MCPClientConfig{
		ID:               "reconf-id",
		Name:             "reconf",
		ConnectionType:   schemas.MCPConnectionTypeHTTP,
		ConnectionString: schemas.NewSecretVar("http://127.0.0.1:1/mcp"),
		AuthType:         schemas.MCPAuthTypeNone,
		ToolsToExecute:   []string{"*"},
		Disabled:         true,
		// Sticky, so enabling it dials and discovers before returning.
		NeedsSessionStickiness: schemas.Ptr(true),
	}
	require.NoError(t, addClient(context.Background(), m, record))

	newURL := serveStreamable(t, newToolServer("new_tool"))
	require.NoError(t, editClient(m, record.ID, func(c *schemas.MCPClientConfig) {
		c.ConnectionString = schemas.NewSecretVar(newURL)
	}))
	assert.Equal(t, schemas.MCPConnectionStateDisabled, heldState(m, record.ID))
	assert.Equal(t, newURL, heldRecord(m, record.ID).ConnectionString.GetValue())

	require.NoError(t, editClient(m, record.ID, func(c *schemas.MCPClientConfig) { c.Disabled = false }))
	assert.Equal(t, schemas.MCPConnectionStateHealthy, heldState(m, record.ID))
	assert.Equal(t, []string{"reconf-new_tool"}, installedToolNames(m, record.ID))
}

// TestUpdateClient_InternalClientConnectionCannotBeReconfigured pins that core's own client refuses
// a connection change.
func TestUpdateClient_InternalClientConnectionCannotBeReconfigured(t *testing.T) {
	err := ValidateReconfigure(BifrostMCPClientKey, internalClientConfig, &schemas.MCPClientConfig{ConnectionType: schemas.MCPConnectionTypeHTTP})
	require.Error(t, err)
}
