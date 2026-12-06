package mcp

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/mark3labs/mcp-go/client"
	mcpgo "github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// refreshToolMapKeys snapshots the prefixed tool names currently recorded for
// a client in the manager's discovery store, so a test can watch the manager's view
// of an upstream tool set without reaching into the connection.
func refreshToolMapKeys(m *MCPManager, id string) []string {
	tools := m.discoveryStore.GetDiscovery(context.Background(), &schemas.MCPClientConfig{ID: id}).GetTools()
	if len(tools) == 0 {
		return nil
	}
	keys := make([]string, 0, len(tools))
	for k := range tools {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// buildRefreshMCPServer starts a streamable-HTTP MCP server serving a single
// "echo" tool. The returned addTool adds another one after the fact, standing
// in for an upstream server whose tool set changed while Bifrost was connected.
func buildRefreshMCPServer(t *testing.T) (ts *httptest.Server, addTool func(name, description string)) {
	t.Helper()

	s := server.NewMCPServer("refresh-tools", "1.0.0", server.WithToolCapabilities(true))
	echoTool := mcpgo.NewTool("echo",
		mcpgo.WithDescription("Echo tool"),
		mcpgo.WithString("message", mcpgo.Required(), mcpgo.Description("message")),
	)
	s.AddTool(echoTool, func(_ context.Context, req mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
		msg, _ := req.GetArguments()["message"].(string)
		return mcpgo.NewToolResultText(msg), nil
	})

	streamable := server.NewStreamableHTTPServer(s)
	ts = httptest.NewServer(http.HandlerFunc(streamable.ServeHTTP))
	t.Cleanup(func() {
		// A listening streamable-HTTP transport holds a GET open, and
		// httptest.Server.Close waits for outstanding requests.
		ts.CloseClientConnections()
		ts.Close()
	})

	return ts, func(name, description string) {
		s.AddTool(
			mcpgo.NewTool(name, mcpgo.WithDescription(description)),
			func(context.Context, mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
				return mcpgo.NewToolResultText("ok"), nil
			},
		)
	}
}

// newRefreshConfig builds an http client config. Leaving stickiness unset makes
// it per-call (the default for newly created clients); setting it true gives it
// a persistent connection.
func newRefreshConfig(id, name, url string, sticky bool) *schemas.MCPClientConfig {
	config := &schemas.MCPClientConfig{
		ID:               id,
		Name:             name,
		ConnectionType:   schemas.MCPConnectionTypeHTTP,
		AuthType:         schemas.MCPAuthTypeNone,
		ConnectionString: schemas.NewSecretVar(url),
		ToolsToExecute:   []string{"*"},
	}
	if sticky {
		config.NeedsSessionStickiness = schemas.Ptr(true)
	}
	return config
}

// TestRefreshClientTools_PerCallClient_RediscoversOnDemand is the regression
// test for #6885's third gap: a per-call client — which covers every per-user
// auth type as well as any shared http client running with
// needs_session_stickiness nil/false — had no way at all to pick up an upstream
// tool-set change short of the periodic checker's tick (up to 10 minutes) or a
// gateway restart. ReconnectClient does not apply to these clients by design:
// there is no persistent connection to re-establish.
func TestRefreshClientTools_PerCallClient_RediscoversOnDemand(t *testing.T) {
	ts, addTool := buildRefreshMCPServer(t)

	m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), nil, &MockLogger{}, nil)
	t.Cleanup(func() { _ = m.Cleanup() })

	config := newRefreshConfig("refresh-percall", "percall", ts.URL, false)
	require.NoError(t, addClient(context.Background(), m, config))
	require.True(t, m.RequiresPerCallConnection(config),
		"precondition: this client must be per-call for the test to exercise the gap")
	require.Equal(t, []string{"percall-echo"}, refreshToolMapKeys(m, config.ID),
		"precondition: the initial tool must be cached after AddClient")

	addTool("ping", "Ping tool added after the client was registered")

	count, err := m.RefreshClientTools(context.Background(), config.ID)
	require.NoError(t, err)
	require.Equal(t, 2, count, "refresh should report the freshly discovered tool count")
	require.Equal(t, []string{"percall-echo", "percall-ping"}, refreshToolMapKeys(m, config.ID),
		"refresh should have picked up the tool added upstream")
}

// TestRefreshClientTools_StickyClient_RelistsOverLiveConnection covers the
// sticky branch: the client already holds a live connection, so the refresh is
// a plain tools/list over it rather than an ephemeral connect-discover-close.
func TestRefreshClientTools_StickyClient_RelistsOverLiveConnection(t *testing.T) {
	ts, addTool := buildRefreshMCPServer(t)

	m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), nil, &MockLogger{}, nil)
	t.Cleanup(func() { _ = m.Cleanup() })

	config := newRefreshConfig("refresh-sticky", "sticky", ts.URL, true)
	require.NoError(t, addClient(context.Background(), m, config))
	require.False(t, m.RequiresPerCallConnection(config),
		"precondition: this client must be sticky for the test to exercise the live-connection branch")
	require.Equal(t, []string{"sticky-echo"}, refreshToolMapKeys(m, config.ID),
		"precondition: the initial tool must be cached after AddClient")

	addTool("ping", "Ping tool added after the client already connected")

	count, err := m.RefreshClientTools(context.Background(), config.ID)
	require.NoError(t, err)
	require.Equal(t, 2, count, "refresh should report the freshly discovered tool count")
	require.Equal(t, []string{"sticky-echo", "sticky-ping"}, refreshToolMapKeys(m, config.ID),
		"refresh should have picked up the tool added upstream")
}

// TestRefreshClientTools_FiresToolsChangeCallback pins the seam the transport
// layer persists through: a refresh that genuinely changes the tool set must
// reach the tools-change callback, which is what writes the new set to the DB
// and re-syncs the hosted /mcp surface. Gated on real change, exactly like
// every other discovery path.
func TestRefreshClientTools_FiresToolsChangeCallback(t *testing.T) {
	// Both discovery branches, because they reach the callback by different
	// routes: the per-call one through writeBackDiscovery after an
	// ephemeral discovery, the sticky one through the same write-back after a
	// tools/list over the live connection.
	for _, sticky := range []bool{false, true} {
		name := "per_call"
		if sticky {
			name = "sticky"
		}
		t.Run(name, func(t *testing.T) {
			ts, addTool := buildRefreshMCPServer(t)

			m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), nil, &MockLogger{}, nil)
			t.Cleanup(func() { _ = m.Cleanup() })

			fired := make(chan map[string]schemas.ChatTool, 4)
			m.SetDiscoveryChangeCallback(func(_, _ string, discovery *schemas.MCPDiscovery) {
				tools := discovery.Tools
				fired <- tools
			})

			config := newRefreshConfig("refresh-callback-"+name, "cb", ts.URL, sticky)
			require.NoError(t, addClient(context.Background(), m, config))
			drainToolsChange(fired)

			// A refresh that rediscovers the identical set is not a change,
			// so it must not churn the DB or the hosted /mcp surface.
			_, err := m.RefreshClientTools(context.Background(), config.ID)
			require.NoError(t, err)
			require.Empty(t, fired, "an unchanged rediscovery must not fire the tools-change callback")

			addTool("ping", "Ping tool added after the client was registered")
			_, err = m.RefreshClientTools(context.Background(), config.ID)
			require.NoError(t, err)

			require.Len(t, fired, 1, "a genuine tool-set change must fire the tools-change callback exactly once")
			require.Contains(t, <-fired, "cb-ping")
		})
	}
}

// TestRefreshClientTools_UnknownClient_Errors keeps the handler's 404 mapping honest.
func TestRefreshClientTools_UnknownClient_Errors(t *testing.T) {
	m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), nil, &MockLogger{}, nil)
	t.Cleanup(func() { _ = m.Cleanup() })

	_, err := m.RefreshClientTools(context.Background(), "no-such-client")
	require.ErrorIs(t, err, schemas.ErrMCPClientNotFound)
}

// drainToolsChange empties any callback firings from client setup so a test
// only observes what its own refresh produced.
func drainToolsChange(ch chan map[string]schemas.ChatTool) {
	for {
		select {
		case <-ch:
		default:
			return
		}
	}
}

// TestRefreshClientTools_AwaitingAdminVerification_Refuses covers the case an
// on-demand refresh must not quietly resolve. A client parked in
// pending_verification is waiting on a human, and a refresh is not the admin
// step it waits for: it must not run in its place, whichever auth type.
func TestRefreshClientTools_AwaitingAdminVerification_Refuses(t *testing.T) {
	cases := []struct {
		name     string
		authType schemas.MCPAuthType
		pending  func(*schemas.MCPClientConfig)
	}{
		{
			name:     "oauth_with_unauthorized_inline_config",
			authType: schemas.MCPAuthTypeOauth,
			pending: func(c *schemas.MCPClientConfig) {
				c.PendingOAuthConfig = &schemas.OAuth2Config{}
				c.PendingVerification = true
			},
		},
		{
			name:     "per_user_oauth_with_unauthorized_inline_config",
			authType: schemas.MCPAuthTypePerUserOauth,
			pending: func(c *schemas.MCPClientConfig) {
				c.PendingOAuthConfig = &schemas.OAuth2Config{}
				c.PendingVerification = true
			},
		},
		{
			name:     "token_exchange_never_verified",
			authType: schemas.MCPAuthTypeTokenExchange,
			pending:  func(c *schemas.MCPClientConfig) { c.PendingVerification = true },
		},
		{
			name:     "per_user_headers_never_verified",
			authType: schemas.MCPAuthTypePerUserHeaders,
			pending:  func(c *schemas.MCPClientConfig) { c.PendingVerification = true },
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), nil, &MockLogger{}, nil)
			t.Cleanup(func() { m.checkerManager.StopAll() })

			config := &schemas.MCPClientConfig{
				ID:               "refresh-pending",
				Name:             "pending",
				AuthType:         tc.authType,
				ConnectionType:   schemas.MCPConnectionTypeHTTP,
				ConnectionString: schemas.NewSecretVar("http://127.0.0.1:0/mcp"),
			}
			tc.pending(config)
			require.True(t, awaitsAdminVerification(config),
				"precondition: this config must be one AddClient parks in pending_verification")

			putClient(m, &schemas.MCPClientState{
				Name:            config.Name,
				ExecutionConfig: config,
				State:           schemas.MCPConnectionStatePendingVerification,
				ConnectionInfo:  &schemas.MCPClientConnectionInfo{Type: config.ConnectionType},
			})

			_, err := m.RefreshClientTools(context.Background(), config.ID)
			require.ErrorIs(t, err, schemas.ErrMCPRefreshNotApplicable)

			m.mu.RLock()
			state := m.clientMap[config.ID].State
			m.mu.RUnlock()
			assert.Equal(t, schemas.MCPConnectionStatePendingVerification, state,
				"a refused refresh must leave the client awaiting its admin")
			assert.Empty(t, storedTools(m, config.ID),
				"nothing may be discovered onto a client still awaiting verification")
		})
	}
}

// TestRefreshClientTools_RefusesAPerUserDiscoveryClient: a client with
// per_user_discovery on has no shared tool list to refresh and no admin
// credential to discover one with, so the refresh is refused as not
// applicable rather than failing on the missing credential, and says where
// one caller's tools are refreshed instead.
func TestRefreshClientTools_RefusesAPerUserDiscoveryClient(t *testing.T) {
	m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), nil, &MockLogger{}, nil)
	t.Cleanup(func() { m.checkerManager.StopAll() })

	config := newRefreshConfig("refresh-per-user", "svc", "http://127.0.0.1:0/mcp", false)
	config.AuthType = schemas.MCPAuthTypePerUserOauth
	config.PerUserDiscovery = schemas.Ptr(true)
	putClient(m, &schemas.MCPClientState{
		Name:            config.Name,
		ExecutionConfig: config,
		State:           schemas.MCPConnectionStateHealthy,
		ConnectionInfo:  &schemas.MCPClientConnectionInfo{Type: config.ConnectionType},
	})

	_, err := m.RefreshClientTools(context.Background(), config.ID)
	require.ErrorIs(t, err, schemas.ErrMCPRefreshNotApplicable)
	assert.Contains(t, err.Error(), "refresh a caller's tools from their session")
}

// TestRefreshClientTools_DisabledAndNeedsReauth_Refuse pins the other two
// states where discovery is meaningless, and that both are reported as the
// same not-applicable class so the handler can map them to 400 rather than
// surfacing them as discovery failures.
func TestRefreshClientTools_DisabledAndNeedsReauth_Refuse(t *testing.T) {
	for _, state := range []schemas.MCPConnectionState{
		schemas.MCPConnectionStateDisabled,
		schemas.MCPConnectionStateNeedsReauth,
	} {
		t.Run(string(state), func(t *testing.T) {
			m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), nil, &MockLogger{}, nil)
			t.Cleanup(func() { m.checkerManager.StopAll() })

			config := newRefreshConfig("refresh-"+string(state), "svc", "http://127.0.0.1:0/mcp", false)
			putClient(m, &schemas.MCPClientState{
				Name:            config.Name,
				ExecutionConfig: config,
				State:           state,
				ConnectionInfo:  &schemas.MCPClientConnectionInfo{Type: config.ConnectionType},
			})

			_, err := m.RefreshClientTools(context.Background(), config.ID)
			require.ErrorIs(t, err, schemas.ErrMCPRefreshNotApplicable)
		})
	}
}

// buildRefreshMCPServerWithHook is buildRefreshMCPServer plus a hook fired on
// every inbound tools/list, which lets a test mutate manager state at the exact
// moment a discovery is in flight.
func buildRefreshMCPServerWithHook(t *testing.T, onToolsList func()) (ts *httptest.Server, addTool func(name, description string)) {
	t.Helper()

	s := server.NewMCPServer("refresh-tools", "1.0.0", server.WithToolCapabilities(true))
	echoTool := mcpgo.NewTool("echo",
		mcpgo.WithDescription("Echo tool"),
		mcpgo.WithString("message", mcpgo.Required(), mcpgo.Description("message")),
	)
	s.AddTool(echoTool, func(_ context.Context, req mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
		msg, _ := req.GetArguments()["message"].(string)
		return mcpgo.NewToolResultText(msg), nil
	})

	streamable := server.NewStreamableHTTPServer(s)
	ts = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && onToolsList != nil {
			body, err := io.ReadAll(r.Body)
			if err == nil {
				r.Body = io.NopCloser(bytes.NewReader(body))
				if bytes.Contains(body, []byte(`"tools/list"`)) {
					onToolsList()
				}
			}
		}
		streamable.ServeHTTP(w, r)
	}))
	t.Cleanup(func() {
		ts.CloseClientConnections()
		ts.Close()
	})

	return ts, func(name, description string) {
		s.AddTool(
			mcpgo.NewTool(name, mcpgo.WithDescription(description)),
			func(context.Context, mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
				return mcpgo.NewToolResultText("ok"), nil
			},
		)
	}
}

// TestRefreshClientTools_StaleWriteBack_ReportsInstalledCount pins tool_count to
// what the client actually serves. writeBackDiscovery drops a discovery
// whose ConnGeneration no longer matches — a reconnect swapped the connection
// while the tools/list was in flight — and leaves the existing ToolMap in place.
// Reporting the discarded discovery's length would then describe a tool set the
// client is not serving, contradicting the endpoint's documented contract.
func TestRefreshClientTools_StaleWriteBack_ReportsInstalledCount(t *testing.T) {
	var m *MCPManager
	const clientID = "refresh-stale-writeback"

	// Bump the generation from inside the in-flight tools/list, which is
	// exactly the window writeBackDiscovery guards against.
	bumped := false
	ts, addTool := buildRefreshMCPServerWithHook(t, func() {
		if m == nil || bumped {
			return
		}
		m.mu.Lock()
		if cs, ok := m.clientMap[clientID]; ok {
			cs.ConnGeneration++
			bumped = true
		}
		m.mu.Unlock()
	})

	m = NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), nil, &MockLogger{}, nil)
	t.Cleanup(func() { _ = m.Cleanup() })

	config := newRefreshConfig(clientID, "stale", ts.URL, false)
	require.NoError(t, addClient(context.Background(), m, config))
	require.Equal(t, []string{"stale-echo"}, refreshToolMapKeys(m, clientID),
		"precondition: the initial tool must be cached after AddClient")

	// The upstream now serves two tools, so a write-back that landed would
	// install 2 and a discarded one leaves the original 1 in place.
	addTool("ping", "Ping tool added after the client was registered")
	bumped = false

	count, err := m.RefreshClientTools(context.Background(), clientID)
	require.NoError(t, err)
	require.True(t, bumped, "precondition: the generation must have been bumped mid-discovery")

	installed := refreshToolMapKeys(m, clientID)
	require.Equal(t, []string{"stale-echo"}, installed,
		"precondition: a stale write-back must leave the existing tool map untouched")
	assert.Equal(t, len(installed), count,
		"tool_count must describe the tools the client actually serves, not a discarded discovery")
}

// TestRefreshClientTools_EditedVerifiedClient_StillRefreshes reproduces a
// reported refusal: "mcp client ... is awaiting admin verification, complete
// that instead of refreshing its tools", returned for a per_user_headers server
// the UI showed as healthy. The sequence that produced it was refresh (worked),
// edit the server, refresh again (refused, and refused from then on).
//
// The refusal reads awaitsAdminVerification off the manager's in-memory config,
// which for this auth type is "DiscoveredTools is nil". UpdateClient rebuilt
// that config without DiscoveredTools, so an edit left a verified client
// reading as never verified, while State and the tool map, which the edit does
// not rebuild, went on saying healthy. The fix lives in UpdateClient; this pins
// what it bought on the route that reported it.
func TestRefreshClientTools_EditedVerifiedClient_StillRefreshes(t *testing.T) {
	ts, addTool := buildRefreshMCPServer(t)

	m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), nil, &MockLogger{}, nil)
	t.Cleanup(func() { _ = m.Cleanup() })
	// The admin's stored sample values, which per_user_headers discovery runs on.
	m.credStore = &fakeAdminCredStore{headers: http.Header{"X-Api-Key": []string{"admin-sample"}}}

	config := newRefreshConfig("refresh-edited", "edited", ts.URL, false)
	config.AuthType = schemas.MCPAuthTypePerUserHeaders
	config.PerUserHeaderKeys = []string{"X-Api-Key"}
	// Already verified: exactly what a restart loads for a server whose admin
	// verification ran in an earlier process.
	config.DiscoveredTools = map[string]schemas.ChatTool{"edited-echo": {}}
	require.NoError(t, addClient(context.Background(), m, config))

	_, err := m.RefreshClientTools(context.Background(), config.ID)
	require.NoError(t, err, "precondition: a verified client refreshes before it is edited")

	// An ordinary edit, shaped the way the update handler shapes it: the
	// editable fields, and no DiscoveredTools.
	require.NoError(t, editClient(m, config.ID, func(edit *schemas.MCPClientConfig) {
		edit.DiscoveredTools = nil
		edit.ToolsToAutoExecute = []string{"echo"}
	}))

	addTool("ping", "Ping tool added after the client was edited")

	count, err := m.RefreshClientTools(context.Background(), config.ID)
	require.NoError(t, err, "editing a verified client must not make it read as awaiting admin verification")
	require.Equal(t, 2, count)
	require.Equal(t, []string{"edited-echo", "edited-ping"}, refreshToolMapKeys(m, config.ID),
		"and the refresh picks up what changed upstream")
}

// skipWarnLogger counts the "Skipping MCP tool" warnings, which every sync used to repeat.
type skipWarnLogger struct {
	MockLogger
	mu    sync.Mutex
	warns []string
}

func (l *skipWarnLogger) Warn(msg string, args ...any) {
	line := fmt.Sprintf(msg, args...)
	if !strings.Contains(line, "Skipping MCP tool") {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.warns = append(l.warns, line)
}

func (l *skipWarnLogger) skipWarnCount() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.warns)
}

// buildInvalidToolMCPServer serves a valid "echo" tool and a REST-path tool name that
// Bifrost cannot expose, like the ones an OpenAPI-derived MCP server lists.
func buildInvalidToolMCPServer(t *testing.T) *httptest.Server {
	t.Helper()

	s := server.NewMCPServer("invalid-tool", "1.0.0", server.WithToolCapabilities(true))
	for _, name := range []string{"echo", "PUT_/v1/cloud/project/{serviceName}/storage/{containerId}"} {
		s.AddTool(mcpgo.NewTool(name), func(context.Context, mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
			return mcpgo.NewToolResultText("ok"), nil
		})
	}

	streamable := server.NewStreamableHTTPServer(s)
	ts := httptest.NewServer(http.HandlerFunc(streamable.ServeHTTP))
	t.Cleanup(func() {
		ts.CloseClientConnections()
		ts.Close()
	})
	return ts
}

func TestToolSync_WarnsOncePerSkippedTool(t *testing.T) {
	ts := buildInvalidToolMCPServer(t)
	logger := &skipWarnLogger{}

	m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), nil, logger, nil)
	t.Cleanup(func() { _ = m.Cleanup() })

	config := newRefreshConfig("skipwarn", "skipwarn", ts.URL, false)
	require.NoError(t, addClient(context.Background(), m, config))
	require.Equal(t, 1, logger.skipWarnCount(), "the invalid tool is warned about when the client connects")

	for i := 0; i < 2; i++ {
		_, err := m.RefreshClientTools(context.Background(), config.ID)
		require.NoError(t, err)
	}
	require.Equal(t, 1, logger.skipWarnCount(), "later syncs of the same invalid tool must not warn again")

	// A client removed and added back under the same name starts fresh.
	require.NoError(t, m.RemoveClient(config.ID))
	require.NoError(t, addClient(context.Background(), m, config))
	require.Equal(t, 2, logger.skipWarnCount(), "a re-added client warns about its invalid tool again")
}

func TestToolSync_SkippedToolWarningsAreBoundedAndFollowRename(t *testing.T) {
	var warned skippedToolWarnings
	warned.firstTime("a", "stale")
	warned.firstTime("a", "current")
	warned.firstTime("b", "other")

	warned.prune("a", map[string]struct{}{"current": {}})
	require.True(t, warned.firstTime("a", "stale"), "a tool the server no longer lists loses its record")
	require.False(t, warned.firstTime("a", "current"), "a tool still listed keeps its record")
	require.False(t, warned.firstTime("b", "other"), "another client's records are untouched")

	ts := buildInvalidToolMCPServer(t)
	logger := &skipWarnLogger{}
	m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), nil, logger, nil)
	t.Cleanup(func() { _ = m.Cleanup() })

	config := newRefreshConfig("skiprename", "skiprename", ts.URL, false)
	require.NoError(t, addClient(context.Background(), m, config))
	require.Equal(t, 1, logger.skipWarnCount())

	require.NoError(t, editClient(m, config.ID, func(edit *schemas.MCPClientConfig) {
		edit.Name = "skiprenamed"
	}))
	_, oldKept := m.skippedToolWarned.clients.Load("skiprename")
	require.False(t, oldKept, "a rename drops the warning record kept under the old name")
}

// A listing that never prunes (a caller's discovery) must not grow a client's record without
// limit when the server keeps returning new invalid names; names already in the record stay quiet.
func TestToolSync_SkippedToolWarningsCappedPerClient(t *testing.T) {
	var warned skippedToolWarnings
	for i := 0; i < 3*maxSkippedToolWarningsPerClient; i++ {
		require.True(t, warned.firstTime("partial", fmt.Sprintf("revision/%d", i)))
	}
	v, ok := warned.clients.Load("partial")
	require.True(t, ok)
	record := v.(*skippedToolRecord)
	require.Len(t, record.names, maxSkippedToolWarningsPerClient, "the record keeps at most the cap")

	require.False(t, warned.firstTime("partial", "revision/0"), "a recorded name is still suppressed")
	last := fmt.Sprintf("revision/%d", 3*maxSkippedToolWarningsPerClient-1)
	require.True(t, warned.firstTime("partial", last), "names past the cap are not recorded")
	require.Len(t, record.names, maxSkippedToolWarningsPerClient)
}

// A server that lists more invalid tools than the cap must not warn about all of them again on
// every sync: the first cap names stay recorded and quiet, only the overflow repeats.
func TestToolSync_SkippedToolWarningsOverCapKeepFirstQuiet(t *testing.T) {
	var warned skippedToolWarnings
	total := maxSkippedToolWarningsPerClient + 76
	sync := func() (warnings int) {
		for i := 0; i < total; i++ {
			if warned.firstTime("big", fmt.Sprintf("tool/%d", i)) {
				warnings++
			}
		}
		return warnings
	}
	require.Equal(t, total, sync(), "the first sync warns about every invalid tool")
	require.Equal(t, total-maxSkippedToolWarningsPerClient, sync(), "a repeat sync warns only past the cap")
}

// A caller's discovery sees only that caller's tools, and a pre-save verification may never
// be saved: neither may prune the record, and the verification must not add to it.
func TestToolSync_SkippedToolWarningsPerCallerAndUnsaved(t *testing.T) {
	logger := &skipWarnLogger{}
	m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), nil, logger, nil)
	t.Cleanup(func() { _ = m.Cleanup() })

	list := func(mode skipWarnMode, names ...string) {
		t.Helper()
		s := server.NewMCPServer("caller", "1.0.0", server.WithToolCapabilities(true))
		for _, name := range names {
			s.AddTool(mcpgo.NewTool(name), func(context.Context, mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
				return mcpgo.NewToolResultText("ok"), nil
			})
		}
		conn, err := client.NewInProcessClient(s)
		require.NoError(t, err)
		t.Cleanup(func() { _ = conn.Close() })
		require.NoError(t, conn.Start(context.Background()))
		_, err = conn.Initialize(context.Background(), mcpgo.InitializeRequest{})
		require.NoError(t, err)
		_, err = m.runListToolsWithHooks(context.Background(), conn, "shared", mode)
		require.NoError(t, err)
	}

	for i := 0; i < 3; i++ {
		list(skipWarnPartial, "a/0", "a/1")
		list(skipWarnPartial, "a/0")
	}
	require.Equal(t, 2, logger.skipWarnCount(), "callers with different tool lists must not undo each other's records")

	list(skipWarnUnsaved, "a/2")
	_, kept := m.skippedToolWarned.clients.Load("shared")
	require.True(t, kept)
	list(skipWarnPartial, "a/0", "a/1")
	require.Equal(t, 3, logger.skipWarnCount(), "an unsaved verification warns and prunes nothing")
	list(skipWarnPartial, "a/2")
	require.Equal(t, 4, logger.skipWarnCount(), "an unsaved verification records nothing")
}

// TestRefreshClientTools_AVerificationThatLandedBeforeItsRecordRefreshes: once a verification's
// discovery lands, the client is verified in this process, even while the Account still serves the
// record from before the step. A refresh then runs instead of being refused as awaiting the step.
func TestRefreshClientTools_AVerificationThatLandedBeforeItsRecordRefreshes(t *testing.T) {
	ts, addTool := buildRefreshMCPServer(t)

	m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), nil, &MockLogger{}, nil)
	t.Cleanup(func() { _ = m.Cleanup() })
	// The admin's stored sample values, which per_user_headers discovery runs on.
	m.credStore = &fakeAdminCredStore{headers: http.Header{"X-Api-Key": []string{"admin-sample"}}}

	config := newRefreshConfig("refresh-verified", "verified", ts.URL, false)
	config.AuthType = schemas.MCPAuthTypePerUserHeaders
	config.PerUserHeaderKeys = []string{"X-Api-Key"}
	config.PendingVerification = true
	putClient(m, &schemas.MCPClientState{
		Name:            config.Name,
		ExecutionConfig: config,
		State:           schemas.MCPConnectionStatePendingVerification,
		ConnectionInfo:  &schemas.MCPClientConnectionInfo{Type: config.ConnectionType},
	})

	// What the verify handlers hand the runtime once the admin's credential checks out. The
	// Account keeps serving the pending record until the row is loaded again.
	m.SetClientDiscovery(config.ID, &schemas.MCPDiscovery{Tools: map[string]schemas.ChatTool{"verified-echo": {}}})
	require.True(t, awaitsAdminVerification(m.config(config.ID)), "precondition: the record still says pending")

	addTool("ping", "Ping tool added after the client was verified")

	count, err := m.RefreshClientTools(context.Background(), config.ID)
	require.NoError(t, err, "a client verified in this process is not awaiting its admin step")
	require.Equal(t, 2, count)
	require.Equal(t, []string{"verified-echo", "verified-ping"}, refreshToolMapKeys(m, config.ID),
		"and the refresh picks up what changed upstream")
}

type skippedToolRefreshPipeline struct {
	listGatePipeline
	skipped [][]schemas.SkippedMCPTool
}

func (p *skippedToolRefreshPipeline) RunMCPPostHooks(_ *schemas.BifrostContext, resp *schemas.BifrostMCPResponse, err *schemas.BifrostError, _ int) (*schemas.BifrostMCPResponse, *schemas.BifrostError) {
	if resp != nil && resp.BifrostMCPListToolsResponse != nil {
		p.skipped = append(p.skipped, resp.BifrostMCPListToolsResponse.SkippedTools)
	}
	return resp, err
}

func TestSavedSessionDiscoveryWarnsOnceAndReportsSkippedTools(t *testing.T) {
	for _, authType := range []schemas.MCPAuthType{schemas.MCPAuthTypePerUserOauth, schemas.MCPAuthTypePerUserHeaders} {
		t.Run(string(authType), func(t *testing.T) {
			ts := buildInvalidToolMCPServer(t)
			logger := &skipWarnLogger{}
			m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), nil, logger, nil)
			t.Cleanup(func() { _ = m.Cleanup() })
			pipeline := &skippedToolRefreshPipeline{}
			m.SetPluginPipeline(func() PluginPipeline { return pipeline }, func(PluginPipeline) {})
			config := newRefreshConfig("saved", "saved", ts.URL, false)
			config.AuthType = authType

			verify := func(ctx context.Context) {
				t.Helper()
				var discovery *schemas.MCPDiscovery
				var err error
				if authType == schemas.MCPAuthTypePerUserOauth {
					discovery, err = m.VerifyPerUserOAuthConnection(ctx, config, "token")
				} else {
					discovery, err = m.VerifyHeadersConnection(ctx, config, map[string]string{"X-Key": "value"})
				}
				require.NoError(t, err)
				require.Contains(t, discovery.Tools, "saved-echo")
			}

			verify(context.Background())
			_, retained := m.skippedToolWarned.clients.Load(config.Name)
			require.False(t, retained)

			saved := context.WithValue(context.Background(), schemas.BifrostContextKeyMCPSavedSessionRefresh, true)
			verify(saved)
			verify(saved)
			require.Len(t, pipeline.skipped, 3)
			require.Len(t, pipeline.skipped[0], 1)
			require.Equal(t, pipeline.skipped[0], pipeline.skipped[1])
			require.Equal(t, pipeline.skipped[0], pipeline.skipped[2])
			require.Equal(t, 2, logger.skipWarnCount(), "pre-save verification and the first refresh each warn")
		})
	}
}
