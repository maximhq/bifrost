package mcp

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	mcpgo "github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/require"
)

// heldServer is an MCP server with one tool and one prompt that answers tools/list only once released
// while hold is set, and says on listing that it was asked.
type heldServer struct {
	url     string
	hold    atomic.Bool
	listing chan struct{}
	release func()
}

// newHeldServer starts one.
func newHeldServer(t *testing.T) *heldServer {
	t.Helper()
	upstream := server.NewMCPServer("docs", "1.0.0", server.WithToolCapabilities(false), server.WithPromptCapabilities(false))
	addMatrixTool(upstream)
	upstream.AddPrompt(mcpgo.NewPrompt("review"), func(context.Context, mcpgo.GetPromptRequest) (*mcpgo.GetPromptResult, error) {
		return &mcpgo.GetPromptResult{}, nil
	})
	handler := server.NewStreamableHTTPServer(upstream, server.WithStreamableHTTPProtocolVersions(mcpgo.ProtocolVersion20251125))
	released := make(chan struct{})
	h := &heldServer{listing: make(chan struct{}, 10), release: sync.OnceFunc(func() { close(released) })}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		if h.hold.Load() && bytes.Contains(body, []byte(`"tools/list"`)) {
			h.listing <- struct{}{}
			<-released
		}
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(ts.Close)
	t.Cleanup(h.release) // before the close, which waits for held requests
	h.url = ts.URL
	return h
}

// TestADiscoveryIsInstalledUnderTheClientsCurrentName renames a client while a discovery that began under
// its old name is on its way: a connection check, a reconnect, and one a caller made itself and hands
// over. Each installs its tools and prompts under the new name, so they are served by the name every
// caller now uses.
func TestADiscoveryIsInstalledUnderTheClientsCurrentName(t *testing.T) {
	const id = "renamed-meanwhile"
	rename := func(m *MCPManager) error {
		return editClient(m, id, func(c *schemas.MCPClientConfig) { c.Name = "handbook" })
	}
	duringCheck := func(t *testing.T, m *MCPManager, h *heldServer) {
		h.hold.Store(true)
		m.checkerManager.Kick(id)
		<-h.listing
		require.NoError(t, rename(m))
		renamed := installedOf(t, m, id)
		require.Contains(t, renamed.GetTools(), "handbook-added", "the rename renamed the tools it found")
		h.hold.Store(false)
		h.release()
		require.Eventually(t, func() bool { return installedOf(t, m, id).DiscoveredAt.After(renamed.DiscoveredAt) }, 10*time.Second, 10*time.Millisecond, "the check installs its result")
	}
	for _, tc := range []struct {
		name   string
		sticky bool
		run    func(t *testing.T, m *MCPManager, h *heldServer)
	}{
		{"a check of a client that keeps its connection", true, duringCheck},
		{"a check of a client that connects per call", false, duringCheck},
		{"a reconnect", true, func(t *testing.T, m *MCPManager, h *heldServer) {
			h.hold.Store(true)
			done := make(chan error, 1)
			go func() { done <- m.ReconnectClient(id) }()
			<-h.listing
			require.ErrorIs(t, rename(m), ErrMCPClientBusy, "the reconnect holds the client, whose record is renamed already")
			h.hold.Store(false)
			h.release()
			require.NoError(t, <-done)
		}},
		{"a discovery handed over", false, func(t *testing.T, m *MCPManager, _ *heldServer) {
			before := installedOf(t, m, id)
			require.NoError(t, rename(m))
			m.SetClientDiscovery(id, before)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHeldServer(t)
			m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), nil, &MockLogger{}, nil)
			t.Cleanup(func() { _ = m.Cleanup() })
			require.NoError(t, addClient(context.Background(), m, &schemas.MCPClientConfig{
				ID: id, Name: "docs", ConnectionType: schemas.MCPConnectionTypeHTTP,
				ConnectionString: schemas.NewSecretVar(h.url), ToolsToExecute: []string{"*"}, NeedsSessionStickiness: schemas.Ptr(tc.sticky),
			}))
			require.Contains(t, installedOf(t, m, id).GetTools(), "docs-added")

			tc.run(t, m, h)

			installed := installedOf(t, m, id)
			require.Contains(t, installed.GetTools(), "handbook-added")
			require.Equal(t, "handbook-added", installed.GetTools()["handbook-added"].Function.Name)
			require.Len(t, installed.Prompts, 1)
			require.Equal(t, "handbook-review", installed.Prompts[0].Name)
		})
	}
}
