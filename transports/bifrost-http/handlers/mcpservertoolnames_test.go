package handlers

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
	bifrost "github.com/maximhq/bifrost/core"
	coremcp "github.com/maximhq/bifrost/core/mcp"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib/libtest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

// x-bf-mcp-tool-names: server lists a /mcp/<slug> client's tools by the names their own server gave
// them, and every listed name is callable. Without the header, or on /mcp and Virtual MCPs, nothing
// changes.
func TestMCPGateway_ServerToolNamesHeader(t *testing.T) {
	ctx := context.Background()
	appsURL := startNamedUpstream(t, "apps", mcp.NewTool("view"), mcp.NewTool("status"))
	// other's "apps-view" is installed as other-apps-view; the name apps-view stays apps's view, so
	// /mcp/other cannot list it as apps-view.
	otherURL := startNamedUpstream(t, "other", mcp.NewTool("status"), mcp.NewTool("apps-view"))

	cfg := libtest.WithSettings(t, &lib.Config{LiveStore: liveStoreForTest(t), MCPConfig: &schemas.MCPConfig{}}, libtest.Settings{Client: &configstore.ClientConfig{}})
	var upstreams []*schemas.MCPClientConfig
	for name, url := range map[string]string{"apps": appsURL, "other": otherURL} {
		upstreams = append(upstreams, &schemas.MCPClientConfig{
			ID: name, Name: name, EndpointSlug: name, ConnectionType: schemas.MCPConnectionTypeHTTP,
			ConnectionString: schemas.NewSecretVar(url), ToolsToExecute: []string{"*"},
		})
	}
	libtest.MCPClients(t, cfg, upstreams...)
	m := coremcp.NewMCPManager(ctx, schemas.MCPConfig{}, lib.NewBaseAccount(cfg), nil, bifrost.NewDefaultLogger(schemas.LogLevelError), nil)
	t.Cleanup(func() { _ = m.Cleanup() })
	for _, upstream := range upstreams {
		require.NoError(t, m.AddClient(ctx, upstream.ID))
	}
	admitter := slugAdmitter{
		vmcps:   map[string][]string{"bundle": {"apps-status", "other-status"}},
		clients: map[string][]string{"apps": {"apps-*"}, "other": {"other-*"}},
	}
	tm := &recordingGatewayManager{coreGatewayManager: coreGatewayManager{m}}
	h, err := NewMCPServerHandler(ctx, cfg, tm, admitter, nil)
	require.NoError(t, err)
	baseURL := startGateway(t, h)

	connect := func(t *testing.T, path, toolNames string) (*client.Client, error) {
		var options []transport.StreamableHTTPCOption
		if toolNames != "" {
			options = append(options, transport.WithHTTPHeaders(map[string]string{mcpToolNamesHeader: toolNames}))
		}
		tr, err := transport.NewStreamableHTTP(baseURL+path, options...)
		require.NoError(t, err)
		c := client.NewClient(tr)
		require.NoError(t, c.Start(ctx))
		t.Cleanup(func() { _ = c.Close() })
		init := mcp.InitializeRequest{}
		init.Params.ProtocolVersion = mcp.LATEST_PROTOCOL_VERSION
		_, err = c.Initialize(ctx, init)
		return c, err
	}
	listed := func(t *testing.T, c *client.Client) []string {
		tools, err := c.ListTools(ctx, mcp.ListToolsRequest{})
		require.NoError(t, err)
		names := make([]string, 0, len(tools.Tools))
		for _, tool := range tools.Tools {
			names = append(names, tool.Name)
		}
		slices.Sort(names)
		return names
	}

	t.Run("lists and calls the server's own names", func(t *testing.T) {
		c, err := connect(t, "/mcp/apps", mcpToolNamesServer)
		require.NoError(t, err)
		assert.Equal(t, []string{"status", "view"}, listed(t, c))
		for _, name := range []string{"status", "view"} {
			tm.mu.Lock()
			tm.names = nil
			tm.mu.Unlock()
			req := mcp.CallToolRequest{}
			req.Params.Name = name
			result, err := c.CallTool(ctx, req)
			require.NoError(t, err, name)
			assert.False(t, result.IsError, resultText(result))
			assert.Equal(t, "apps:"+name, resultText(result))
			tm.mu.Lock()
			assert.Equal(t, []string{"apps-" + name}, tm.names, "plugins and logs still see the prefixed name")
			tm.mu.Unlock()
		}
	})

	t.Run("a name that is another tool's exact name keeps its full name", func(t *testing.T) {
		c, err := connect(t, "/mcp/other", mcpToolNamesServer)
		require.NoError(t, err)
		assert.Equal(t, []string{"other-apps-view", "status"}, listed(t, c))
		req := mcp.CallToolRequest{}
		req.Params.Name = "other-apps-view"
		result, err := c.CallTool(ctx, req)
		require.NoError(t, err)
		assert.Equal(t, "other:apps-view", resultText(result))
	})

	t.Run("without the header, or with prefixed, nothing changes", func(t *testing.T) {
		for _, value := range []string{"", mcpToolNamesPrefixed} {
			c, err := connect(t, "/mcp/apps", value)
			require.NoError(t, err)
			assert.Equal(t, []string{"apps-status", "apps-view"}, listed(t, c), "header %q", value)
		}
	})

	t.Run("refused where names could be ambiguous, or for an unknown value", func(t *testing.T) {
		for _, tc := range []struct{ path, value string }{
			{"/mcp", mcpToolNamesServer},
			{"/mcp/bundle", mcpToolNamesServer},
			{"/mcp/apps", "bare"},
		} {
			req, err := http.NewRequest(http.MethodPost, baseURL+tc.path, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
			require.NoError(t, err)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json, text/event-stream")
			req.Header.Set(mcpToolNamesHeader, tc.value)
			resp, err := http.DefaultClient.Do(req)
			require.NoError(t, err)
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			assert.Equal(t, http.StatusBadRequest, resp.StatusCode, "%s with %q: %s", tc.path, tc.value, body)
			assert.Contains(t, string(body), mcpToolNamesHeader, "%s with %q", tc.path, tc.value)
		}
	})
}

// benchToolExecutor answers GetAvailableMCPTools with a fixed list: what the caller may see.
type benchToolExecutor struct{ tools []schemas.ChatTool }

func (e benchToolExecutor) GetAvailableMCPTools(context.Context) []schemas.ChatTool { return e.tools }
func (benchToolExecutor) GetMCPServerInstructions(context.Context) string           { return "" }
func (benchToolExecutor) ExecuteChatMCPTool(context.Context, *schemas.ChatAssistantMessageToolCall) (*schemas.ChatMessage, *schemas.BifrostError) {
	return nil, nil
}
func (benchToolExecutor) ExecuteResponsesMCPTool(context.Context, *schemas.ResponsesToolMessage) (*schemas.ResponsesMessage, *schemas.BifrostError) {
	return nil, nil
}

// benchToolsList builds a handler whose index holds alpha's n tools (each with its server-given alias,
// as install indexes them), the tools/list page mcp-go would hand narrowListedTools, and the request
// context. On "page" the context carries only the gateway client, as in a list with no include list;
// on "slug" it also carries the include list admission stamps for /mcp/alpha (alpha-*), which is
// what every /mcp/<slug> request has.
func benchToolsList(n int, shape string) (*MCPServerHandler, []mcp.Tool, *schemas.BifrostContext) {
	index := &gatewayToolIndex{aliases: map[string][]gatewayToolAlias{}}
	page := make([]mcp.Tool, n)
	available := make([]schemas.ChatTool, n)
	for i := range page {
		bare := fmt.Sprintf("tool%d", i)
		name := "alpha-" + bare
		page[i] = mcp.Tool{Name: name}
		available[i] = schemas.ChatTool{Type: schemas.ChatToolTypeFunction, Function: &schemas.ChatToolFunction{Name: name}}
		index.aliases[bare] = append(index.aliases[bare], gatewayToolAlias{name: name, client: "alpha"})
	}
	h := &MCPServerHandler{toolExecutor: benchToolExecutor{tools: available}}
	h.toolIndex.Store(index)
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyMCPGatewayClient, "alpha")
	if shape == "slug" {
		ctx.SetValue(schemas.MCPContextKeyIncludeTools, []string{"alpha-*"})
	}
	return h, page, ctx
}

// benchNarrowListedTools runs narrowListedTools on a fresh view of page each iteration. Nothing edits
// page itself: a list with no include list is left as it is, and a narrowed one is rebuilt into a new
// slice before any rename.
func benchNarrowListedTools(b *testing.B, h *MCPServerHandler, page []mcp.Tool, ctx *schemas.BifrostContext) *mcp.ListToolsResult {
	result := &mcp.ListToolsResult{}
	b.ReportAllocs()
	for b.Loop() {
		result.Tools = page
		h.narrowListedTools(ctx, nil, nil, result)
	}
	return result
}

// tools/list on /mcp/alpha without x-bf-mcp-tool-names.
func BenchmarkMCPGateway_ToolsListOff(b *testing.B) {
	for _, shape := range []string{"page", "slug"} {
		for _, n := range []int{10, 100, 1000} {
			b.Run(fmt.Sprintf("%s/tools=%d", shape, n), func(b *testing.B) {
				h, page, ctx := benchToolsList(n, shape)
				result := benchNarrowListedTools(b, h, page, ctx)
				if len(result.Tools) != n || result.Tools[0].Name != "alpha-tool0" {
					b.Fatalf("listed %d tools, first %s", len(result.Tools), result.Tools[0].Name)
				}
			})
		}
	}
}

// tools/list on /mcp/alpha with x-bf-mcp-tool-names: server.
func BenchmarkMCPGateway_ToolsListServerNames(b *testing.B) {
	for _, n := range []int{10, 100, 1000} {
		b.Run(fmt.Sprintf("slug/tools=%d", n), func(b *testing.B) {
			h, page, ctx := benchToolsList(n, "slug")
			ctx.SetValue(schemas.BifrostContextKeyMCPServerToolNames, true)
			result := benchNarrowListedTools(b, h, page, ctx)
			if len(result.Tools) != n || result.Tools[0].Name != "tool0" {
				b.Fatalf("listed %d tools, first %s", len(result.Tools), result.Tools[0].Name)
			}
		})
	}
}

// The header check every /mcp request runs.
func BenchmarkMCPGateway_ApplyToolNamesHeader(b *testing.B) {
	for _, value := range []string{"", mcpToolNamesServer} {
		name := "none"
		if value != "" {
			name = value
		}
		b.Run(name, func(b *testing.B) {
			var req fasthttp.RequestCtx
			if value != "" {
				req.Request.Header.Set(mcpToolNamesHeader, value)
			}
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			ctx.SetValue(schemas.BifrostContextKeyMCPGatewayClient, "alpha")
			b.ReportAllocs()
			for b.Loop() {
				if refusal := applyToolNamesHeader(&req, ctx); refusal != nil {
					b.Fatal(refusal.message)
				}
			}
		})
	}
}
