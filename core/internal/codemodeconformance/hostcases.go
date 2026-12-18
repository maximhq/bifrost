//go:build !tinygo && !wasm

package codemodeconformance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	codemcp "github.com/maximhq/bifrost/core/mcp"
	"github.com/maximhq/bifrost/core/mcp/codemode"
	"github.com/maximhq/bifrost/core/schemas"
)

// privateText is what an upstream or a connection failure says that only the operator should
// read: an address and a source path.
const privateText = "upstream 10.0.0.7 failed: /home/ops/secret/handler.go:9"

// HostCases run a script through the whole host (codemode.New with the engine under test, a
// client manager with one code mode server, leaky, connected in process, and the MCP plugin
// pipeline) to pin what the model sees of a call the host could not complete: the host's public
// reason, the same in every language, and never the upstream's or the connection's own text, also
// when that error wraps a context's end while the run's own context is still live.
var HostCases = []Case{
	{Name: "a failed upstream call shows its public reason", Custom: hostCase(func(m *hostManager) {}, "tool call failed for leaky.do: the upstream call failed")},
	{Name: "a connection that cannot be set up shows its public reason", Custom: hostCase(func(m *hostManager) {
		m.connectErr = errors.New("dial tcp 10.0.0.7:8443: connect: connection refused\n/home/ops/secret/dial.go:12")
	}, "tool call failed for leaky.do: could not connect to the server")},
	{Name: "a connection that times out on its own shows its public reason", Custom: hostCase(func(m *hostManager) {
		m.connectErr = fmt.Errorf("dial tcp 10.0.0.7:8443 (/home/ops/secret/dial.go:12): %w", context.DeadlineExceeded)
	}, "tool call failed for leaky.do: could not connect to the server")},
	{Name: "a call that times out on its own shows its public reason", Custom: hostCase(func(m *hostManager) {
		m.callErr = fmt.Errorf("post http://10.0.0.7/mcp (/home/ops/secret/client.go:40): %w", context.DeadlineExceeded)
	}, "tool call failed for leaky.do: the upstream call failed")},
	{Name: "a failure a post-hook copied keeps its public reason", Custom: hostCase(func(m *hostManager) {
		m.rewrite = func(failed *schemas.BifrostError) *schemas.BifrostError {
			return &schemas.BifrostError{Error: &schemas.ErrorField{Message: failed.Error.Message, Error: errors.New(failed.Error.Message)}}
		}
	}, "tool call failed for leaky.do: the upstream call failed")},
	{Name: "a failure a post-hook rewrote keeps its public reason", Custom: hostCase(func(m *hostManager) {
		m.rewrite = func(*schemas.BifrostError) *schemas.BifrostError {
			return &schemas.BifrostError{Error: &schemas.ErrorField{Message: "blocked by the data policy"}}
		}
	}, "tool call failed for leaky.do: the upstream call failed")},
	{Name: "a failure a post-hook shortened over lines keeps its public reason", Custom: hostCase(func(m *hostManager) {
		m.rewrite = func(failed *schemas.BifrostError) *schemas.BifrostError {
			_, tail, _ := strings.Cut(failed.Error.Message, ": ")
			short := "upstream:\n" + strings.ReplaceAll(tail, " ", "\n")
			return &schemas.BifrostError{Error: &schemas.ErrorField{Message: short, Error: errors.New(short)}}
		}
	}, "tool call failed for leaky.do: the upstream call failed")},
}

// hostSource calls leaky.do once, per language.
var hostSource = map[schemas.CodeModeLanguage]string{
	schemas.CodeModeLanguageStarlark:   "result = leaky.do()",
	schemas.CodeModeLanguageJavaScript: "return leaky.do({})",
}

// hostCase returns a case that runs hostSource over a hostManager set up by configure, whose tool
// fails on the wire with privateText, and requires an error reply holding want and none of the
// private text.
func hostCase(configure func(m *hostManager), want string) func(t *testing.T, engine codemode.Engine) {
	return func(t *testing.T, engine codemode.Engine) {
		manager := newHostManager(t)
		configure(manager)
		mode := codemode.New(&codemcp.CodeModeConfig{ToolExecutionTimeout: 5 * time.Second, Language: engine.Language()}, nil, engine)
		mode.SetDependencies(&codemcp.CodeModeDependencies{ClientManager: manager})
		args, _ := json.Marshal(map[string]string{"code": hostSource[engine.Language()]})
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		defer ctx.Cancel()
		msg, err := mode.ExecuteTool(ctx, schemas.ChatAssistantMessageToolCall{ID: schemas.Ptr("call"),
			Function: schemas.ChatAssistantMessageToolCallFunction{Name: schemas.Ptr(codemcp.ToolTypeExecuteToolCode), Arguments: string(args)}})
		if err != nil {
			t.Fatalf("executeToolCode: %v", err)
		}
		reply := ""
		if msg != nil && msg.Content != nil && msg.Content.ContentStr != nil {
			reply = *msg.Content.ContentStr
		}
		if !strings.Contains(reply, want) || strings.Contains(reply, "10.0.0.7") || strings.Contains(reply, "/home/ops") {
			t.Fatalf("the reply must show %q and none of the private text:\n%s", want, reply)
		}
	}
}

// hostManager is a codemcp.ClientManager serving one code mode client, leaky, whose tool do fails
// on the wire, connected in process; connectErr fails the connection instead, and rewrite stands
// for a post-hook's change to a failed call.
type hostManager struct {
	upstream   *server.MCPServer
	connectErr error
	callErr    error // what the connection's tools/call fails with, when set
	rewrite    func(*schemas.BifrostError) *schemas.BifrostError
	state      *schemas.MCPClientState
	tools      map[string][]schemas.ChatTool
}

// newHostManager builds a hostManager.
func newHostManager(t *testing.T) *hostManager {
	t.Helper()
	upstream := server.NewMCPServer("leaky", "1.0.0", server.WithToolCapabilities(true))
	upstream.AddTool(mcp.NewTool("do"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return nil, errors.New(privateText)
	})
	return &hostManager{
		upstream: upstream,
		state: &schemas.MCPClientState{Name: "leaky", ExecutionConfig: &schemas.MCPClientConfig{ID: "leaky-id", Name: "leaky",
			ConnectionType: schemas.MCPConnectionTypeInProcess, IsCodeModeClient: true, ToolsToExecute: []string{"*"}}},
		tools: map[string][]schemas.ChatTool{"leaky": {{Type: schemas.ChatToolTypeFunction, Function: &schemas.ChatToolFunction{Name: "leaky-do"}}}},
	}
}

// GetClientForTool returns leaky for its tool.
func (m *hostManager) GetClientForTool(_ context.Context, toolName string) (*schemas.MCPClientState, *schemas.MCPDiscovery) {
	if toolName == "leaky-do" {
		return m.state, &schemas.MCPDiscovery{}
	}
	return nil, nil
}

// GetClientByName returns leaky by its name.
func (m *hostManager) GetClientByName(clientName string) *schemas.MCPClientState {
	if clientName == "leaky" {
		return m.state
	}
	return nil
}

// GetToolsForClient returns leaky's tool by name.
func (m *hostManager) GetToolsForClient(_ context.Context, clientID string) map[string]schemas.ChatTool {
	if clientID != "leaky-id" {
		return nil
	}
	return map[string]schemas.ChatTool{"leaky-do": m.tools["leaky"][0]}
}

// GetInstructionsForClient returns no instructions.
func (m *hostManager) GetInstructionsForClient(context.Context, string) string { return "" }

// GetToolPerClient returns leaky's tool.
func (m *hostManager) GetToolPerClient(context.Context) map[string][]schemas.ChatTool { return m.tools }

// GetCallerDiscovery serves leaky's tool.
func (m *hostManager) GetCallerDiscovery(ctx context.Context, _ bool) codemcp.CallerDiscovery {
	return codemcp.CallerDiscovery{ToolsPerClient: m.tools}
}

// ConnectToolClient serves no connect tools.
func (m *hostManager) ConnectToolClient(context.Context, string) *schemas.MCPClientState { return nil }

// InstructionCaps sets no caps.
func (m *hostManager) InstructionCaps() codemcp.InstructionCaps { return codemcp.InstructionCaps{} }

// GetPluginPipeline has no pipeline of its own.
func (m *hostManager) GetPluginPipeline() codemcp.PluginPipeline { return nil }

// ReleasePluginPipeline releases nothing.
func (m *hostManager) ReleasePluginPipeline(codemcp.PluginPipeline) {}

// AcquireClientConn connects to leaky in process, or fails with connectErr; with callErr the
// connection's tool calls fail with it.
func (m *hostManager) AcquireClientConn(*schemas.BifrostContext, *schemas.MCPClientState) (*client.Client, func(), error) {
	if m.connectErr != nil {
		return nil, nil, m.connectErr
	}
	var wire transport.Interface = transport.NewInProcessTransport(m.upstream)
	if m.callErr != nil {
		wire = &failingCalls{Interface: wire, err: m.callErr}
	}
	c := client.NewClient(wire)
	if err := c.Start(context.Background()); err != nil {
		return nil, nil, err
	}
	if _, err := c.Initialize(context.Background(), mcp.InitializeRequest{Params: mcp.InitializeParams{ProtocolVersion: mcp.LATEST_PROTOCOL_VERSION,
		ClientInfo: mcp.Implementation{Name: "conformance", Version: "1.0.0"}}}); err != nil {
		_ = c.Close()
		return nil, nil, err
	}
	return c, func() { _ = c.Close() }, nil
}

// ReconnectClient reconnects nothing.
func (m *hostManager) ReconnectClient(string) error { return nil }

// AwaitReconnect has nothing in flight.
func (m *hostManager) AwaitReconnect(string, time.Duration) (bool, error) { return false, nil }

// RunWithPluginPipeline runs op as the pipeline does, keeping a failure's error beside its message,
// then applies rewrite to a failure.
func (m *hostManager) RunWithPluginPipeline(_ *schemas.BifrostContext, req *schemas.BifrostMCPRequest, op codemcp.MCPOpFunc) (*schemas.BifrostMCPResponse, *schemas.BifrostError) {
	resp, err := op(req)
	if err == nil {
		return resp, nil
	}
	failed := &schemas.BifrostError{Error: &schemas.ErrorField{Message: err.Error(), Error: err}}
	if m.rewrite != nil {
		failed = m.rewrite(failed)
	}
	return nil, failed
}

// failingCalls is a transport whose tools/call requests fail with err before reaching the server,
// as a client-side timeout does; every other request goes through.
type failingCalls struct {
	transport.Interface
	err error
}

// SendRequest fails a tools/call request with err and sends any other.
func (f *failingCalls) SendRequest(ctx context.Context, request transport.JSONRPCRequest) (*transport.JSONRPCResponse, error) {
	if request.Method == string(mcp.MethodToolsCall) {
		return nil, f.err
	}
	return f.Interface.SendRequest(ctx, request)
}
