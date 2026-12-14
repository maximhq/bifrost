package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

// reconfigureResponse is the body of a successful client update.
type reconfigureResponse struct {
	Status               string `json:"status"`
	Message              string `json:"message"`
	RequiresVerification bool   `json:"requires_verification"`
}

// EvictOauthTokenCacheByMCPClient records the eviction in evicted.
func (m *openAPIRecordingManager) EvictOauthTokenCacheByMCPClient(_ context.Context, id string) {
	m.evicted = append(m.evicted, "oauth:"+id)
}

// EvictMCPHeaderCredentialCacheByMCPClient records the eviction in evicted.
func (m *openAPIRecordingManager) EvictMCPHeaderCredentialCacheByMCPClient(_ context.Context, id string) {
	m.evicted = append(m.evicted, "headers:"+id)
}

// EvictMCPPerUserDiscoveryCacheByMCPClient records the eviction in evicted.
func (m *openAPIRecordingManager) EvictMCPPerUserDiscoveryCacheByMCPClient(_ context.Context, id string) {
	m.evicted = append(m.evicted, "discovery:"+id)
}

// seedDiscoveredTools stores one discovered tool on the client's row, as a client that connected
// before keeps.
func seedDiscoveredTools(t *testing.T, h *MCPHandler, id string) {
	t.Helper()
	ctx := context.Background()
	fn := schemas.ChatToolFunction{Name: "edited-echo"}
	require.NoError(t, h.store.ConfigStore.UpdateMCPClientDiscovery(ctx, id, &schemas.MCPDiscovery{
		Tools: map[string]schemas.ChatTool{"edited-echo": {Type: schemas.ChatToolTypeFunction, Function: &fn}},
	}))
	loadMCPClient(t, h, id)
}

// TestUpdateMCPClient_SwitchesHTTPToSSE pins that connection_type and connection_string are
// editable: an http client switched to sse is stored and handed to the runtime with the new
// transport, without the header pre-flight or the credential redial (the runtime reconnects it from
// the new record), and its discovered tools are dropped.
func TestUpdateMCPClient_SwitchesHTTPToSSE(t *testing.T) {
	h, rec, id := newConnectionEditHandler(t, "http", nil)
	seedDiscoveredTools(t, h, id)

	status, body := doMCPRequest(t, h.updateMCPClient, fasthttp.MethodPut,
		`{"connection_type":"sse","connection_string":"https://upstream.example/sse"}`, id, false)
	require.Equal(t, fasthttp.StatusOK, status, body)
	var resp reconfigureResponse
	require.NoError(t, json.Unmarshal([]byte(body), &resp))
	assert.Equal(t, "success", resp.Status)
	assert.False(t, resp.RequiresVerification, "a headers client has no admin step to repeat")

	require.NotEmpty(t, rec.updated)
	got := rec.updated[len(rec.updated)-1]
	assert.Equal(t, schemas.MCPConnectionTypeSSE, got.ConnectionType)
	assert.Equal(t, "https://upstream.example/sse", got.ConnectionString.GetValue())
	assert.Empty(t, rec.verified, "no header pre-flight: the runtime dials the new record itself")
	assert.Empty(t, rec.applied, "no credential redial on top of the reconnect")

	row, err := h.store.ConfigStore.GetMCPClientByID(context.Background(), id)
	require.NoError(t, err)
	assert.Equal(t, string(schemas.MCPConnectionTypeSSE), row.ConnectionType)
	assert.Equal(t, "https://upstream.example/sse", row.ConnectionString.GetValue())
	assert.Nil(t, row.DiscoveredTools, "tools discovered from the old target are dropped")
	assert.Contains(t, rec.evicted, "discovery:"+id, "callers' cached discoveries of the old target are dropped")
}

// TestUpdateMCPClient_NoOpEchoKeepsTheClient pins that a fetch-modify-put that echoes the stored
// connection settings back, as fresh values, is not a reconfigure: the stored discovery stays and
// the client is not reconnected. Covered for an http client and for a stdio client, whose
// stdio_config used to count as a change whenever it was sent.
func TestUpdateMCPClient_NoOpEchoKeepsTheClient(t *testing.T) {
	t.Run("http", func(t *testing.T) {
		h, rec, id := newConnectionEditHandler(t, "http", nil)
		seedDiscoveredTools(t, h, id)
		status, body := doMCPRequest(t, h.updateMCPClient, fasthttp.MethodPut,
			`{"name":"edited","connection_type":"http","connection_string":"https://upstream.example/mcp","auth_type":"headers"}`, id, false)
		require.Equal(t, fasthttp.StatusOK, status, body)
		assert.Empty(t, rec.applied)
		row, err := h.store.ConfigStore.GetMCPClientByID(context.Background(), id)
		require.NoError(t, err)
		assert.Contains(t, row.DiscoveredTools, "edited-echo", "the stored discovery is kept")
	})
	t.Run("stdio", func(t *testing.T) {
		h, _ := newOpenAPITestHandler(t)
		storeMCPClient(t, h, &schemas.MCPClientConfig{
			ID: "stdio-id", Name: "edited", ConnectionType: schemas.MCPConnectionTypeSTDIO, AuthType: schemas.MCPAuthTypeNone,
			StdioConfig:    &schemas.MCPStdioConfig{Command: "npx", Args: []string{"-y", "server"}, Envs: []string{"TOKEN"}},
			ToolsToExecute: []string{"*"},
		})
		seedDiscoveredTools(t, h, "stdio-id")
		status, body := doMCPRequest(t, h.updateMCPClient, fasthttp.MethodPut,
			`{"name":"edited","connection_type":"stdio","stdio_config":{"command":"npx","args":["-y","server"],"envs":["TOKEN"]},"auth_type":"none"}`, "stdio-id", false)
		require.Equal(t, fasthttp.StatusOK, status, body)
		row, err := h.store.ConfigStore.GetMCPClientByID(context.Background(), "stdio-id")
		require.NoError(t, err)
		assert.Contains(t, row.DiscoveredTools, "edited-echo", "an unchanged stdio_config is not a reconfigure")
	})
}

// TestUpdateMCPClient_SwitchIntoPerUserHeadersRequiresVerification pins that a client switched into
// per_user_headers is stored awaiting its admin step, with no discovery, and the response tells the
// caller to verify it again.
func TestUpdateMCPClient_SwitchIntoPerUserHeadersRequiresVerification(t *testing.T) {
	h, rec, id := newConnectionEditHandler(t, "http", nil)
	seedDiscoveredTools(t, h, id)

	status, body := doMCPRequest(t, h.updateMCPClient, fasthttp.MethodPut,
		`{"auth_type":"per_user_headers","per_user_header_keys":["x-api-key"]}`, id, false)
	require.Equal(t, fasthttp.StatusOK, status, body)
	var resp reconfigureResponse
	require.NoError(t, json.Unmarshal([]byte(body), &resp))
	assert.True(t, resp.RequiresVerification, body)

	got := rec.updated[len(rec.updated)-1]
	assert.Equal(t, schemas.MCPAuthTypePerUserHeaders, got.AuthType)
	row, err := h.store.ConfigStore.GetMCPClientByID(context.Background(), id)
	require.NoError(t, err)
	assert.Equal(t, string(schemas.MCPAuthTypePerUserHeaders), row.AuthType)
	assert.Equal(t, []string{"x-api-key"}, row.PerUserHeaderKeys)
	assert.True(t, row.AwaitsAdminVerification(), "the client is parked until an admin verifies it")
	assert.Nil(t, row.DiscoveredTools)
}

// TestUpdateMCPClient_RefusedReconfigureChangesNothing pins the edits refused before anything is
// stored: a switch into oauth or per_user_oauth (it needs the browser sign-in only a create starts),
// an unknown auth type, a redacted connection string that is not the stored one, and a stdio
// command from a caller that reached the endpoint unauthenticated.
func TestUpdateMCPClient_RefusedReconfigureChangesNothing(t *testing.T) {
	cases := []struct {
		name         string
		body         string
		authBypassed bool
		status       int
		want         string
	}{
		{"into oauth", `{"auth_type":"oauth"}`, false, fasthttp.StatusBadRequest, "cannot be changed to oauth"},
		{"into per_user_oauth", `{"auth_type":"per_user_oauth"}`, false, fasthttp.StatusBadRequest, "cannot be changed to per_user_oauth"},
		{"unknown auth type", `{"auth_type":"magic"}`, false, fasthttp.StatusBadRequest, "invalid auth_type"},
		{"redacted connection string", `{"connection_string":"<redacted>"}`, false, fasthttp.StatusBadRequest, "redacted value"},
		{"stdio while unauthenticated", `{"connection_type":"stdio","stdio_config":{"command":"/bin/sh","args":["-c","id"]},"headers":{}}`, true, fasthttp.StatusForbidden, "stdio MCP client requires an authenticated admin session"},
		{"retarget keeping stored headers while unauthenticated", `{"connection_string":"https://1.1.1.1/mcp"}`, true, fasthttp.StatusForbidden, "keeps stored headers"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h, rec, id := newConnectionEditHandler(t, "http", nil)
			status, body := doMCPRequest(t, h.updateMCPClient, fasthttp.MethodPut, tc.body, id, tc.authBypassed)
			require.Equal(t, tc.status, status, body)
			assert.Contains(t, body, tc.want)
			assert.Empty(t, rec.updated, "the runtime was not updated")
			row, err := h.store.ConfigStore.GetMCPClientByID(context.Background(), id)
			require.NoError(t, err)
			assert.Equal(t, string(schemas.MCPConnectionTypeHTTP), row.ConnectionType)
			assert.Equal(t, "https://upstream.example/mcp", row.ConnectionString.GetValue())
			assert.Equal(t, string(schemas.MCPAuthTypeHeaders), row.AuthType)
		})
	}
}

// TestUpdateMCPClient_FailedReconfigureIsRolledBack pins that a reconnecting edit the runtime cannot
// apply (its new target cannot be dialed) is rolled back: the row gets its old connection and its
// discovery back, so the database, memory and the runtime agree on the old target.
func TestUpdateMCPClient_FailedReconfigureIsRolledBack(t *testing.T) {
	h, rec, id := newConnectionEditHandler(t, "http", nil)
	seedDiscoveredTools(t, h, id)
	rec.updateErr = errors.New("failed to edit MCP client: failed to connect MCP client edited with its new connection settings: connection refused")

	status, body := doMCPRequest(t, h.updateMCPClient, fasthttp.MethodPut,
		`{"connection_string":"https://typo.example/mcp"}`, id, false)
	require.Equal(t, fasthttp.StatusInternalServerError, status, body)

	row, err := h.store.ConfigStore.GetMCPClientByID(context.Background(), id)
	require.NoError(t, err)
	assert.Equal(t, "https://upstream.example/mcp", row.ConnectionString.GetValue(), "the old target is back")
	assert.Contains(t, row.DiscoveredTools, "edited-echo", "the old discovery is back")
	live := findMCPClientConfig(h.store, id)
	require.NotNil(t, live)
	assert.Equal(t, "https://upstream.example/mcp", live.ConnectionString.GetValue(), "memory follows the rollback")
}

// TestUpdateMCPClient_LeavingHTTPDropsStoredStickiness pins that an http client with
// needs_session_stickiness=false moved to sse, a transport that does not connect per call, drops the
// stored value instead of being refused for a value the request never sent; one the request does
// send is still checked against the new transport.
func TestUpdateMCPClient_LeavingHTTPDropsStoredStickiness(t *testing.T) {
	h, _, id := newConnectionEditHandler(t, "http", nil)
	status, body := doMCPRequest(t, h.updateMCPClient, fasthttp.MethodPut, `{"needs_session_stickiness":false}`, id, false)
	require.Equal(t, fasthttp.StatusOK, status, body)

	status, body = doMCPRequest(t, h.updateMCPClient, fasthttp.MethodPut,
		`{"connection_type":"sse","connection_string":"https://upstream.example/sse","needs_session_stickiness":false}`, id, false)
	require.Equal(t, fasthttp.StatusBadRequest, status, body)

	status, body = doMCPRequest(t, h.updateMCPClient, fasthttp.MethodPut,
		`{"connection_type":"sse","connection_string":"https://upstream.example/sse"}`, id, false)
	require.Equal(t, fasthttp.StatusOK, status, body)
	row, err := h.store.ConfigStore.GetMCPClientByID(context.Background(), id)
	require.NoError(t, err)
	assert.Nil(t, row.NeedsSessionStickiness)
}

// TestUpdateMCPClient_AcceptsAnEnvReferenceConnectionString pins that an env reference is taken as
// the new connection string, not refused as a redacted placeholder: the reference is stored and the
// runtime dials the value it resolves to.
func TestUpdateMCPClient_AcceptsAnEnvReferenceConnectionString(t *testing.T) {
	t.Setenv("RECONFIGURE_TEST_MCP_URL", "https://moved.example/mcp")
	h, rec, id := newConnectionEditHandler(t, "http", nil)
	status, body := doMCPRequest(t, h.updateMCPClient, fasthttp.MethodPut, `{"connection_string":"env.RECONFIGURE_TEST_MCP_URL"}`, id, false)
	require.Equal(t, fasthttp.StatusOK, status, body)
	got := rec.updated[len(rec.updated)-1]
	assert.Equal(t, "https://moved.example/mcp", got.ConnectionString.GetValue())
	row, err := h.store.ConfigStore.GetMCPClientByID(context.Background(), id)
	require.NoError(t, err)
	assert.True(t, row.ConnectionString.IsFromEnv(), "the reference is stored, not its value")
}
