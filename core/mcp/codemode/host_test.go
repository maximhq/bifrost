//go:build !tinygo && !wasm

package codemode_test

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bytedance/sonic"
	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	codemcp "github.com/maximhq/bifrost/core/mcp"
	"github.com/maximhq/bifrost/core/mcp/codemode"
	starlarkcm "github.com/maximhq/bifrost/core/mcp/codemode/starlark"
	"github.com/maximhq/bifrost/core/schemas"
)

// sandboxToolCaller is the tool callback the sandbox tests write: server, tool, arguments and
// the tool log, without the per-run charge.
type sandboxToolCaller func(context.Context, string, string, map[string]interface{}, func(string)) (interface{}, error)

// runSandbox runs code through the Starlark engine's Run, the entry point the host uses.
func runSandbox(ctx context.Context, limits schemas.MCPCodeModeLimits, code string, bindings map[string][]string, call sandboxToolCaller) codemode.Result {
	run := codemode.Run{Source: code, Limits: limits, Bindings: bindings}
	if call != nil {
		run.Call = func(callCtx context.Context, tc codemode.ToolCall) (interface{}, error) {
			return call(callCtx, tc.Server, tc.Tool, tc.Args, tc.Log)
		}
	}
	return starlarkcm.Engine().Run(ctx, run)
}

type testClientManager struct {
	perClientCap       int
	clients            map[string]*schemas.MCPClientState
	tools              map[string][]schemas.ChatTool
	instructions       map[string]string            // client ID -> instructions every caller sees
	callerInstructions map[string]map[string]string // caller -> client ID -> that caller's own instructions
	acquireConn        func(*schemas.BifrostContext, *schemas.MCPClientState) (*client.Client, func(), error)
}

// testCallerKey names the caller on a test context for testClientManager.
type testCallerKey struct{}

func (m *testClientManager) GetClientForTool(_ context.Context, toolName string) (*schemas.MCPClientState, *schemas.MCPDiscovery) {
	for clientName, tools := range m.tools {
		for _, tool := range tools {
			if tool.Function != nil && tool.Function.Name == toolName {
				return m.clients[clientName], &schemas.MCPDiscovery{}
			}
		}
	}
	return nil, nil
}

func (m *testClientManager) GetClientByName(clientName string) *schemas.MCPClientState {
	return m.clients[clientName]
}

func (m *testClientManager) GetToolsForClient(_ context.Context, clientID string) map[string]schemas.ChatTool {
	for clientName, state := range m.clients {
		if state != nil && state.ExecutionConfig != nil && state.ExecutionConfig.ID == clientID {
			out := make(map[string]schemas.ChatTool, len(m.tools[clientName]))
			for _, tool := range m.tools[clientName] {
				if tool.Function != nil {
					out[tool.Function.Name] = tool
				}
			}
			return out
		}
	}
	return nil
}

func (m *testClientManager) GetInstructionsForClient(ctx context.Context, clientID string) string {
	if caller, ok := ctx.Value(testCallerKey{}).(string); ok {
		if text, ok := m.callerInstructions[caller][clientID]; ok {
			return text
		}
	}
	return m.instructions[clientID]
}

func (m *testClientManager) GetToolPerClient(ctx context.Context) map[string][]schemas.ChatTool {
	return m.tools
}

// GetCallerDiscovery serves the fake's tools, with no connect tools or instructions.
func (m *testClientManager) GetCallerDiscovery(ctx context.Context, _ bool) codemcp.CallerDiscovery {
	return codemcp.CallerDiscovery{ToolsPerClient: m.GetToolPerClient(ctx)}
}

func (m *testClientManager) ConnectToolClient(context.Context, string) *schemas.MCPClientState {
	return nil
}

func (m *testClientManager) InstructionCaps() codemcp.InstructionCaps {
	return codemcp.InstructionCaps{PerClient: m.perClientCap}
}

func (m *testClientManager) GetPluginPipeline() codemcp.PluginPipeline {
	return nil
}

func (m *testClientManager) ReleasePluginPipeline(pipeline codemcp.PluginPipeline) {}
func (m *testClientManager) AcquireClientConn(ctx *schemas.BifrostContext, state *schemas.MCPClientState) (*client.Client, func(), error) {
	if m.acquireConn != nil {
		return m.acquireConn(ctx, state)
	}
	return nil, func() {}, nil
}
func (m *testClientManager) ReconnectClient(id string) error { return nil }

func (m *testClientManager) AwaitReconnect(clientID string, budget time.Duration) (bool, error) {
	return false, nil
}
func (m *testClientManager) RunWithPluginPipeline(ctx *schemas.BifrostContext, req *schemas.BifrostMCPRequest, op codemcp.MCPOpFunc) (*schemas.BifrostMCPResponse, *schemas.BifrostError) {
	resp, err := op(req)
	if err != nil {
		return nil, &schemas.BifrostError{IsBifrostError: false, Error: &schemas.ErrorField{Message: err.Error()}}
	}
	return resp, nil
}

// TestHostCodeModeConfigIsACopy checks that the record Host.CodeModeConfig returns shares
// nothing with the record the host runs: changing it, its limits included, changes neither what
// the host reports next nor the binding level and limits it runs with.
func TestHostCodeModeConfigIsACopy(t *testing.T) {
	mode := codemode.New(&codemcp.CodeModeConfig{ToolExecutionTimeout: 7 * time.Second}, nil, starlarkcm.Engine())
	got := mode.CodeModeConfig()
	got.ToolExecutionTimeout = time.Hour
	got.BindingLevel = schemas.CodeModeBindingLevelTool
	got.Limits.MaxToolCalls = 1
	again := mode.CodeModeConfig()
	if again.ToolExecutionTimeout != 7*time.Second || again.BindingLevel != schemas.CodeModeBindingLevelServer || again.Limits.MaxToolCalls == 1 {
		t.Fatalf("a returned record changed the host's: %+v, limits %+v", again, again.Limits)
	}
	if mode.GetBindingLevel() != schemas.CodeModeBindingLevelServer {
		t.Fatalf("a returned record changed the binding level the host runs with: %s", mode.GetBindingLevel())
	}
	if again.Limits == got.Limits {
		t.Fatal("two returned records share their limits")
	}
}

// TestPublicCallErrorPassesOnlyTheRunsOwnEnd checks the host's rule for an error that wraps a
// context's end: while the run's context is live it is a failed call shown only by name, and once
// that context has ended it is the context's own error, with none of the error's other text.
func TestPublicCallErrorPassesOnlyTheRunsOwnEnd(t *testing.T) {
	host := codemode.New(&codemcp.CodeModeConfig{}, nil, starlarkcm.Engine())
	private := fmt.Errorf("read 10.0.0.7 (/home/ops/secret/x.go:3): %w", context.DeadlineExceeded)
	live := host.PublicCallErrorForTest(context.Background(), "srv", "srv-do", private)
	if live == nil || live.Error() != "tool call failed for srv.do" {
		t.Fatalf("a wrapped deadline while the run is live: %v, want only the failed call", live)
	}
	ended, cancel := context.WithCancel(context.Background())
	cancel()
	for _, err := range []error{private, fmt.Errorf("10.0.0.7: %w", context.Canceled)} {
		if got := host.PublicCallErrorForTest(ended, "srv", "srv-do", err); got != context.Canceled {
			t.Errorf("%v after the run ended: %#v, want context.Canceled itself", err, got)
		}
	}
}

func TestHandleListToolFilesUsesCanonicalToolIdentifiers(t *testing.T) {
	mode := starlarkcm.NewStarlarkCodeMode(&codemcp.CodeModeConfig{
		BindingLevel:         schemas.CodeModeBindingLevelTool,
		ToolExecutionTimeout: time.Second,
	}, nil)

	clientName := "github"
	mode.SetClientManagerForTest(&testClientManager{
		clients: map[string]*schemas.MCPClientState{
			clientName: {
				Name: clientName,
				ExecutionConfig: &schemas.MCPClientConfig{
					Name:             clientName,
					IsCodeModeClient: true,
				},
			},
		},
		tools: map[string][]schemas.ChatTool{
			clientName: {
				{
					Function: &schemas.ChatToolFunction{
						Name: "github-SEARCH_REPOS",
					},
				},
			},
		},
	})

	msg, err := mode.HandleListToolFiles(context.Background(), schemas.ChatAssistantMessageToolCall{
		ID: schemas.Ptr("tool-call-1"),
	})
	if err != nil {
		t.Fatalf("handleListToolFiles returned error: %v", err)
	}

	if msg == nil || msg.Content == nil || msg.Content.ContentStr == nil {
		t.Fatal("expected tool response content")
	}

	content := *msg.Content.ContentStr
	if !strings.Contains(content, "search_repos.pyi") {
		t.Fatalf("expected canonical tool file path in response, got:\n%s", content)
	}
	if strings.Contains(content, "SEARCH_REPOS.pyi") {
		t.Fatalf("did not expect raw uppercase tool file path in response, got:\n%s", content)
	}
	if !strings.Contains(content, "readToolFile before executeToolCode") {
		t.Fatalf("expected workflow guidance in response, got:\n%s", content)
	}
}

func TestCodeModeExecutionBudget(t *testing.T) {
	mode := starlarkcm.NewStarlarkCodeMode(&codemcp.CodeModeConfig{ToolExecutionTimeout: 5 * time.Second}, nil)
	mode.SetClientManagerForTest(&testClientManager{})
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	result := mode.ExecuteCode(ctx, "result = 0\nfor i in range(2000000):\n    result += i")
	if result.Errors == nil {
		t.Fatal("expected execution budget rejection, computation ran to completion")
	}
	if !strings.Contains(result.Errors.Message, "step") {
		t.Fatalf("expected step limit, got %s", result.Errors.Message)
	}
}

func TestCodeModeSandboxLimitsAndRecovery(t *testing.T) {
	// No case here is about steps; an unbounded step budget makes each one reach
	// the limit it targets instead of running out of steps first.
	mode := starlarkcm.NewStarlarkCodeMode(&codemcp.CodeModeConfig{ToolExecutionTimeout: 5 * time.Second, Limits: &schemas.MCPCodeModeLimits{MaxSteps: 1 << 40}}, nil)
	mode.SetClientManagerForTest(&testClientManager{})
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	for _, tc := range []struct{ code, wantErr string }{
		{"result = len([0] * 200000000)", "exceeded memory allocation limits"},
		{"result = 'x' * 200000000", "exceeded memory allocation limits"},
		{"for i in range(1000):\n    print('x' * 1024)", "log limit exceeded"},
		{"result = 'x' * 2000000", "value exceeds size limit"},
		{"#" + strings.Repeat("x", 65536), "source limit"},
	} {
		code := tc.code
		result := mode.ExecuteCode(ctx, code)
		if result.Errors == nil || !strings.Contains(result.Errors.Message, tc.wantErr) {
			t.Fatalf("expected %q for %.60s, got %+v", tc.wantErr, code, result.Errors)
		}
		next := mode.ExecuteCode(ctx, "result = 6 * 7")
		if next.Errors != nil || next.Result != int64(42) {
			t.Fatalf("failed execution affected next request: %+v", next)
		}
	}
}

func TestCodeModeSandboxCancellation(t *testing.T) {
	mode := starlarkcm.NewStarlarkCodeMode(nil, nil)
	mode.SetClientManagerForTest(&testClientManager{})
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	cancelledCtx := schemas.NewBifrostContext(cancelled, schemas.NoDeadline)
	// BifrostContext propagates cancellation asynchronously.
	select {
	case <-cancelledCtx.Done():
	case <-time.After(time.Second):
		t.Fatal("context cancellation did not propagate")
	}
	result := mode.ExecuteCode(cancelledCtx, "result = 42")
	if result.Errors == nil {
		t.Fatal("cancelled execution was accepted")
	}
}

func TestCodeModeAllocationRejectedBeforeExecution(t *testing.T) {
	mode := starlarkcm.NewStarlarkCodeMode(nil, nil)
	mode.SetClientManagerForTest(&testClientManager{})
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	result := mode.ExecuteCode(ctx, "result = len([0] * 6000000)")
	if result.Errors == nil || (!strings.Contains(result.Errors.Message, "allocation") && !strings.Contains(result.Errors.Message, "steps")) {
		t.Fatalf("expected a computation or allocation budget error before allocating the list, got %+v", result.Errors)
	}
}

// TestHostPublishesTheRecordWhole runs reload-style whole-record updates against readers: every
// record a reader loads is one of the records written, never one field from each, and the tools
// it describes follow that one record.
func TestHostPublishesTheRecordWhole(t *testing.T) {
	mode := starlarkcm.NewStarlarkCodeMode(nil, nil)
	a := &codemcp.CodeModeConfig{BindingLevel: schemas.CodeModeBindingLevelServer, ToolExecutionTimeout: time.Second, Limits: &schemas.MCPCodeModeLimits{MaxSourceBytes: 1000}}
	b := &codemcp.CodeModeConfig{BindingLevel: schemas.CodeModeBindingLevelTool, ToolExecutionTimeout: 2 * time.Second, Limits: &schemas.MCPCodeModeLimits{MaxSourceBytes: 2000}}
	require := func(ok bool, format string, args ...interface{}) {
		if !ok {
			t.Errorf(format, args...)
		}
	}
	matches := func(got, want *codemcp.CodeModeConfig) bool {
		return got.BindingLevel == want.BindingLevel && got.ToolExecutionTimeout == want.ToolExecutionTimeout &&
			got.Limits.MaxSourceBytes == want.Limits.MaxSourceBytes && got.Language == schemas.CodeModeLanguageStarlark
	}
	if err := mode.SetCodeModeConfig(a); err != nil {
		t.Fatal(err)
	}
	if err := mode.SetCodeModeConfig(&codemcp.CodeModeConfig{Language: schemas.CodeModeLanguageJavaScript}); err == nil {
		t.Fatal("a language with no engine must be refused")
	}
	if !matches(mode.CodeModeConfig(), a) {
		t.Fatalf("a refused record must keep the current one: %+v", mode.CodeModeConfig())
	}
	done := make(chan struct{})
	// Every reader checks a record before the writer starts and keeps checking until it ends, so
	// the readers run concurrently with the writes whatever the scheduler does.
	var ready sync.WaitGroup
	ready.Add(4)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		ready.Wait()
		for i := 0; i < 2000; i++ {
			record := a
			if i%2 == 1 {
				record = b
			}
			if err := mode.SetCodeModeConfig(record); err != nil {
				t.Error(err)
				return
			}
		}
		close(done)
	}()
	for r := 0; r < 4; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for checked := 0; ; checked++ {
				if checked == 1 {
					ready.Done()
				}
				if checked > 1 {
					select {
					case <-done:
						return
					default:
					}
				}
				record := mode.CodeModeConfig()
				require(matches(record, a) || matches(record, b), "mixed record: %+v %+v", record, *record.Limits)
				tools := mode.GetToolsFor(record)
				tool := strings.Contains(*tools[0].Function.Description, "one file per tool")
				require(tool == (record.BindingLevel == schemas.CodeModeBindingLevelTool), "tools describe another record than %s", record.BindingLevel)
			}
		}()
	}
	wg.Wait()
}

func TestStarlarkCodeModeLimitsHotReload(t *testing.T) {
	mode := starlarkcm.NewStarlarkCodeMode(&codemcp.CodeModeConfig{Limits: &schemas.MCPCodeModeLimits{MaxSourceBytes: 16}}, nil)
	mode.SetClientManagerForTest(&testClientManager{})
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	const code = "result = 1 + 2 + 3 + 4"
	if result := mode.ExecuteCode(ctx, code); result.Errors == nil || !strings.Contains(result.Errors.Message, "source limit") {
		t.Fatalf("configured source limit not applied: %+v", result.Errors)
	}
	mode.UpdateConfig(&codemcp.CodeModeConfig{BindingLevel: schemas.CodeModeBindingLevelServer})
	if result := mode.ExecuteCode(ctx, code); result.Errors == nil {
		t.Fatal("an update without limits must keep the configured limits")
	}
	mode.UpdateConfig(&codemcp.CodeModeConfig{Limits: &schemas.MCPCodeModeLimits{}})
	if result := mode.ExecuteCode(ctx, code); result.Errors != nil || result.Result != int64(10) {
		t.Fatalf("zero limits must restore defaults: %+v", result)
	}
	for _, invalid := range []schemas.MCPCodeModeLimits{
		{MaxSourceBytes: 16, MaxSteps: -1},
		{MaxSourceBytes: 16, MaxNestingDepth: schemas.MaxCodeModeNestingDepth + 1},
	} {
		mode.UpdateConfig(&codemcp.CodeModeConfig{Limits: &invalid})
		if result := mode.ExecuteCode(ctx, code); result.Errors != nil {
			t.Fatalf("invalid limits %+v must not replace the current limits: %+v", invalid, result.Errors)
		}
	}
	invalid := starlarkcm.NewStarlarkCodeMode(&codemcp.CodeModeConfig{Limits: &schemas.MCPCodeModeLimits{MaxSourceBytes: 16, MaxToolCalls: -1}}, nil)
	invalid.SetClientManagerForTest(&testClientManager{})
	if result := invalid.ExecuteCode(ctx, code); result.Errors != nil {
		t.Fatalf("invalid startup limits must fall back to defaults: %+v", result.Errors)
	}
}

func BenchmarkCodeModeInProcess(b *testing.B) {
	for _, tc := range []struct{ name, code string }{
		{"scalar", "result = 6 * 7"},
		{"transform", "result = [x * 2 for x in range(100)]"},
	} {
		b.Run(tc.name, func(b *testing.B) {
			mode := starlarkcm.NewStarlarkCodeMode(nil, nil)
			mode.SetClientManagerForTest(&testClientManager{})
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			b.ReportAllocs()
			for b.Loop() {
				result := mode.ExecuteCode(ctx, tc.code)
				if result.Errors != nil {
					b.Fatal(result.Errors.Message)
				}
			}
		})
	}
	for _, tc := range []struct {
		name         string
		gateway      bool
		encodedBytes int
	}{
		{name: "nongateway-text"},
		{name: "nongateway-image-1KiB", encodedBytes: 1 << 10},
		{name: "gateway-text", gateway: true},
		{name: "gateway-image-1KiB", gateway: true, encodedBytes: 1 << 10},
		{name: "gateway-image-1MiB", gateway: true, encodedBytes: 1 << 20},
	} {
		b.Run(tc.name, func(b *testing.B) {
			content := []mcp.Content{mcp.NewTextContent("captured")}
			if tc.encodedBytes > 0 {
				content = append(content, mcp.ImageContent{
					Type: "image", Data: strings.Repeat("A", tc.encodedBytes), MIMEType: "image/png",
				})
			}
			mode, _ := mediaMode(b, &mcp.CallToolResult{Content: content})
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			ctx.SetValue(schemas.BifrostContextKeyRequestID, "benchmark-request")
			ctx.SetValue(schemas.BifrostContextKeyIsMCPGateway, tc.gateway)
			call := schemas.ChatAssistantMessageToolCall{
				ID: schemas.Ptr("benchmark-call"),
				Function: schemas.ChatAssistantMessageToolCallFunction{
					Name:      schemas.Ptr("executeToolCode"),
					Arguments: `{"code":"result = shots.capture()"}`,
				},
			}
			b.ReportAllocs()
			for b.Loop() {
				msg, err := mode.HandleExecuteToolCode(ctx, call)
				if err != nil {
					b.Fatal(err)
				}
				if msg == nil || msg.ChatToolMessage == nil || msg.Content == nil || msg.Content.ContentStr == nil {
					b.Fatal("expected a text reply")
				}
				if msg.IsError != nil && *msg.IsError {
					b.Fatal(*msg.Content.ContentStr)
				}
			}
		})
	}
}

// Upstream server instructions on the code mode surface: the stub is what the workflow tells the
// model to re-read before executeToolCode, so the server's rules ride with the server.

const probeInstructions = "Always call list_items before mutating.\n\nNever retry a write."

func newInstructionsCodeMode(level schemas.CodeModeBindingLevel) *codemode.Host {
	mode := starlarkcm.NewStarlarkCodeMode(&codemcp.CodeModeConfig{
		BindingLevel:         level,
		ToolExecutionTimeout: time.Second,
	}, nil)
	mode.SetClientManagerForTest(&testClientManager{
		clients: map[string]*schemas.MCPClientState{
			"codey": {
				Name:            "codey",
				ExecutionConfig: &schemas.MCPClientConfig{ID: "codey-id", Name: "codey", IsCodeModeClient: true},
			},
			"plain": {
				Name:            "plain",
				ExecutionConfig: &schemas.MCPClientConfig{ID: "plain-id", Name: "plain", IsCodeModeClient: true},
			},
		},
		tools: map[string][]schemas.ChatTool{
			"codey": {{Function: &schemas.ChatToolFunction{Name: "codey-add", Description: schemas.Ptr("Adds two numbers")}}},
			"plain": {{Function: &schemas.ChatToolFunction{Name: "plain-echo"}}},
		},
		instructions: map[string]string{"codey-id": probeInstructions},
	})
	return mode
}

func instructionsToolResponse(t *testing.T, msg *schemas.ChatMessage, err error) string {
	t.Helper()
	if err != nil {
		t.Fatalf("handler returned error: %v", err)
	}
	if msg == nil || msg.Content == nil || msg.Content.ContentStr == nil {
		t.Fatal("expected tool response content")
	}
	return *msg.Content.ContentStr
}

func TestReadToolFileCarriesServerInstructions(t *testing.T) {
	mode := newInstructionsCodeMode(schemas.CodeModeBindingLevelServer)

	msg, err := mode.HandleReadToolFile(context.Background(), schemas.ChatAssistantMessageToolCall{
		ID:       schemas.Ptr("tool-call-1"),
		Function: schemas.ChatAssistantMessageToolCallFunction{Arguments: `{"fileName":"servers/codey.pyi"}`},
	})
	content := instructionsToolResponse(t, msg, err)

	if !strings.Contains(content, "# Always call list_items before mutating.") {
		t.Fatalf("stub dropped the server's instructions, got:\n%s", content)
	}
	if !strings.Contains(content, "# ---- server instructions (from the upstream handshake) ----") {
		t.Fatalf("stub carried the text without a delimiter, got:\n%s", content)
	}
	// The block has to sit above the signatures it constrains, not after them.
	if strings.Index(content, "server instructions") > strings.Index(content, "def add(") {
		t.Fatalf("instructions landed below the signatures, got:\n%s", content)
	}
}

func TestReadToolFileOmitsBlockForServerWithNoInstructions(t *testing.T) {
	mode := newInstructionsCodeMode(schemas.CodeModeBindingLevelServer)

	msg, err := mode.HandleReadToolFile(context.Background(), schemas.ChatAssistantMessageToolCall{
		ID:       schemas.Ptr("tool-call-1"),
		Function: schemas.ChatAssistantMessageToolCallFunction{Arguments: `{"fileName":"servers/plain.pyi"}`},
	})
	content := instructionsToolResponse(t, msg, err)

	if strings.Contains(content, "server instructions") {
		t.Fatalf("expected no block at all for a server advertising none, got:\n%s", content)
	}
}

// At tool binding level there is no servers/<name>.pyi, so the per-tool file is the only place
// the server's rules can reach the model.
func TestReadToolFileCarriesServerInstructionsAtToolBindingLevel(t *testing.T) {
	mode := newInstructionsCodeMode(schemas.CodeModeBindingLevelTool)

	msg, err := mode.HandleReadToolFile(context.Background(), schemas.ChatAssistantMessageToolCall{
		ID:       schemas.Ptr("tool-call-1"),
		Function: schemas.ChatAssistantMessageToolCallFunction{Arguments: `{"fileName":"servers/codey/add.pyi"}`},
	})
	content := instructionsToolResponse(t, msg, err)

	if !strings.Contains(content, "# Always call list_items before mutating.") {
		t.Fatalf("tool-level stub dropped the server's instructions, got:\n%s", content)
	}
}

// The listing is an index: it names which servers carry instructions, never the prose itself.
func TestListToolFilesPointsAtServersWithInstructionsWithoutTheirText(t *testing.T) {
	mode := newInstructionsCodeMode(schemas.CodeModeBindingLevelServer)

	msg, err := mode.HandleListToolFiles(context.Background(), schemas.ChatAssistantMessageToolCall{
		ID: schemas.Ptr("tool-call-1"),
	})
	content := instructionsToolResponse(t, msg, err)

	if !strings.Contains(content, "Servers with their own usage instructions: codey.") {
		t.Fatalf("listing did not point at the server carrying instructions, got:\n%s", content)
	}
	if strings.Contains(content, "plain.") && strings.Contains(content, "instructions: codey, plain") {
		t.Fatalf("listing named a server that advertises none, got:\n%s", content)
	}
	if strings.Contains(content, "Always call list_items") {
		t.Fatalf("listing carried the instruction prose instead of a pointer, got:\n%s", content)
	}
}

// A non-code-mode client is unreachable from the sandbox, so naming it would advertise tools this
// surface cannot call.
func TestListToolFilesOmitsNonCodeModeServersFromInstructionPointer(t *testing.T) {
	mode := newInstructionsCodeMode(schemas.CodeModeBindingLevelServer)
	manager := mode.ClientManagerForTest().(*testClientManager)
	manager.clients["direct"] = &schemas.MCPClientState{
		Name:            "direct",
		ExecutionConfig: &schemas.MCPClientConfig{ID: "direct-id", Name: "direct", IsCodeModeClient: false},
	}
	manager.instructions["direct-id"] = "Direct-only rule."
	manager.tools["direct"] = []schemas.ChatTool{{Function: &schemas.ChatToolFunction{Name: "direct-ping"}}}

	msg, err := mode.HandleListToolFiles(context.Background(), schemas.ChatAssistantMessageToolCall{
		ID: schemas.Ptr("tool-call-1"),
	})
	content := instructionsToolResponse(t, msg, err)

	if strings.Contains(content, "direct") {
		t.Fatalf("listing named a non-code-mode server, got:\n%s", content)
	}
}

// listToolFiles names a server only where it runs in code mode: a slug override counts on that
// server's own /mcp/<slug> and nowhere else.
func TestListToolFilesFollowsServerTypeOnSlug(t *testing.T) {
	mode := newInstructionsCodeMode(schemas.CodeModeBindingLevelServer)
	manager := mode.ClientManagerForTest().(*testClientManager)
	manager.clients["codey"].ExecutionConfig.ServerTypeOnSlug = schemas.MCPServerTypeOnSlugDisabled
	manager.clients["direct"] = &schemas.MCPClientState{
		Name:            "direct",
		ExecutionConfig: &schemas.MCPClientConfig{ID: "direct-id", Name: "direct", ServerTypeOnSlug: schemas.MCPServerTypeOnSlugEnabled},
	}
	manager.tools["direct"] = []schemas.ChatTool{{Function: &schemas.ChatToolFunction{Name: "direct-ping"}}}
	list := func(ctx context.Context) string {
		msg, err := mode.HandleListToolFiles(ctx, schemas.ChatAssistantMessageToolCall{ID: schemas.Ptr("tool-call-1")})
		return instructionsToolResponse(t, msg, err)
	}
	onSlug := func(name string) context.Context {
		return context.WithValue(context.Background(), schemas.BifrostContextKeyMCPGatewayClient, name)
	}

	onMCP := list(context.Background())
	if !strings.Contains(onMCP, "codey") || strings.Contains(onMCP, "direct") {
		t.Fatalf("/mcp must list codey and not direct, got:\n%s", onMCP)
	}
	if got := list(onSlug("codey")); strings.Contains(got, "codey") {
		t.Fatalf("codey's own slug serves it directly, so it must not be listed, got:\n%s", got)
	}
	if got := list(onSlug("direct")); !strings.Contains(got, "direct") {
		t.Fatalf("direct's own slug runs it in code mode, so it must be listed, got:\n%s", got)
	}
}

// A server served directly on its own slug has no stub, docs or binding there; /mcp still has all three.
func TestStubsDocsAndBindingsFollowServerTypeOnSlug(t *testing.T) {
	mode := newInstructionsCodeMode(schemas.CodeModeBindingLevelServer)
	mode.ClientManagerForTest().(*testClientManager).clients["codey"].ExecutionConfig.ServerTypeOnSlug = schemas.MCPServerTypeOnSlugDisabled
	onCodeySlug := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	onCodeySlug.SetValue(schemas.BifrostContextKeyMCPGatewayClient, "codey")
	onMCP := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	text := func(msg *schemas.ChatMessage, err error) string {
		if err != nil {
			return err.Error()
		}
		if msg == nil || msg.Content == nil || msg.Content.ContentStr == nil {
			return ""
		}
		return *msg.Content.ContentStr
	}
	stub := func(ctx context.Context) string {
		return text(mode.HandleReadToolFile(ctx, schemas.ChatAssistantMessageToolCall{
			ID:       schemas.Ptr("tool-call-1"),
			Function: schemas.ChatAssistantMessageToolCallFunction{Arguments: `{"fileName":"servers/codey.pyi"}`},
		}))
	}
	docs := func(ctx context.Context) string {
		return text(mode.HandleGetToolDocs(ctx, schemas.ChatAssistantMessageToolCall{
			ID:       schemas.Ptr("tool-call-1"),
			Function: schemas.ChatAssistantMessageToolCallFunction{Arguments: `{"server":"codey","tool":"add"}`},
		}))
	}

	if got := stub(onMCP); !strings.Contains(got, "Adds two numbers") {
		t.Fatalf("/mcp must serve codey's stub, got:\n%s", got)
	}
	if got := stub(onCodeySlug); strings.Contains(got, "Adds two numbers") {
		t.Fatalf("codey is direct on its own slug, so it must have no stub there, got:\n%s", got)
	}
	if got := docs(onMCP); !strings.Contains(got, "Adds two numbers") {
		t.Fatalf("/mcp must serve codey's docs, got:\n%s", got)
	}
	if got := docs(onCodeySlug); strings.Contains(got, "Adds two numbers") {
		t.Fatalf("codey is direct on its own slug, so it must have no docs there, got:\n%s", got)
	}
	if keys := mode.ExecuteCode(onMCP, "result = 1").Environment.ServerKeys; !slices.Contains(keys, "codey") {
		t.Fatalf("/mcp must bind codey in the sandbox, got %v", keys)
	}
	if keys := mode.ExecuteCode(onCodeySlug, "result = 1").Environment.ServerKeys; slices.Contains(keys, "codey") {
		t.Fatalf("codey is direct on its own slug, so the sandbox must not bind it there, got %v", keys)
	}
}

// The stub carries the instructions from the caller's own discovery, the same one its tools
// come from, not a text shared by every caller of the server.
func TestReadToolFileCarriesTheCallersOwnInstructions(t *testing.T) {
	mode := newInstructionsCodeMode(schemas.CodeModeBindingLevelServer)
	mode.ClientManagerForTest().(*testClientManager).callerInstructions = map[string]map[string]string{
		"alice": {"codey-id": "Alice may only read."},
	}

	alice := context.WithValue(context.Background(), testCallerKey{}, "alice")
	msg, err := mode.HandleReadToolFile(alice, schemas.ChatAssistantMessageToolCall{
		ID:       schemas.Ptr("tool-call-1"),
		Function: schemas.ChatAssistantMessageToolCallFunction{Arguments: `{"fileName":"servers/codey.pyi"}`},
	})
	content := instructionsToolResponse(t, msg, err)

	if !strings.Contains(content, "# Alice may only read.") {
		t.Fatalf("stub did not carry the caller's own instructions, got:\n%s", content)
	}
	if strings.Contains(content, "Always call list_items") {
		t.Fatalf("stub carried the shared text instead of the caller's, got:\n%s", content)
	}
}

func TestGetToolDocsCarriesServerInstructions(t *testing.T) {
	mode := newInstructionsCodeMode(schemas.CodeModeBindingLevelServer)

	msg, err := mode.HandleGetToolDocs(context.Background(), schemas.ChatAssistantMessageToolCall{
		ID:       schemas.Ptr("tool-call-1"),
		Function: schemas.ChatAssistantMessageToolCallFunction{Arguments: `{"server":"codey","tool":"add"}`},
	})
	content := instructionsToolResponse(t, msg, err)

	if !strings.Contains(content, "# Always call list_items before mutating.") {
		t.Fatalf("getToolDocs dropped the server's instructions, got:\n%s", content)
	}
}

// The stub's byte bound comes from the client override, else the configured global — never the
// compile-time default, which would silently exceed a lowered global or cut short a raised one.

func readGithubStub(t *testing.T, mode *codemode.Host) string {
	t.Helper()
	msg, err := mode.HandleReadToolFile(context.Background(), schemas.ChatAssistantMessageToolCall{
		ID:       schemas.Ptr("tool-call-1"),
		Function: schemas.ChatAssistantMessageToolCallFunction{Arguments: `{"fileName":"servers/codey.pyi"}`},
	})
	return instructionsToolResponse(t, msg, err)
}

func TestReadToolFileHonorsConfiguredGlobalInstructionCap(t *testing.T) {
	mode := newInstructionsCodeMode(schemas.CodeModeBindingLevelServer)
	mode.ClientManagerForTest().(*testClientManager).perClientCap = 20

	content := readGithubStub(t, mode)

	if !strings.Contains(content, "[truncated:") {
		t.Fatalf("a lowered global cap was ignored, got:\n%s", content)
	}
	if strings.Contains(content, "Never retry a write") {
		t.Fatalf("text past the global cap reached the stub, got:\n%s", content)
	}
}

func TestReadToolFileClientCapOverridesConfiguredGlobal(t *testing.T) {
	mode := newInstructionsCodeMode(schemas.CodeModeBindingLevelServer)
	manager := mode.ClientManagerForTest().(*testClientManager)
	manager.perClientCap = 20
	manager.clients["codey"].ExecutionConfig.MaxInstructionsLength = 1000

	content := readGithubStub(t, mode)

	if strings.Contains(content, "[truncated:") {
		t.Fatalf("the client's own larger cap was not honoured, got:\n%s", content)
	}
	if !strings.Contains(content, "Never retry a write") {
		t.Fatalf("stub lost text the client's cap allows, got:\n%s", content)
	}
}

// A per-call client (per-user OAuth, per-user headers, token exchange) gets its tools back from
// the config store after a restart instead of from a live tools/list. That decode turns every
// nested schema object into *OrderedMap, where live discovery keeps plain maps, and the stubs
// must render both the same way.

func searchToolSchema() schemas.ChatTool {
	return schemas.ChatTool{
		Type: schemas.ChatToolTypeFunction,
		Function: &schemas.ChatToolFunction{
			Name:        "codey-search",
			Description: schemas.Ptr("Searches the index"),
			Parameters: &schemas.ToolFunctionParameters{
				Type: "object",
				// A shallow wrap of plain maps, as live discovery builds it.
				Properties: schemas.OrderedMapFromMap(map[string]interface{}{
					"query": map[string]interface{}{"type": "string", "description": "Text to search for"},
					"limit": map[string]interface{}{"type": "integer"},
					"tags":  map[string]interface{}{"type": "array", "items": map[string]interface{}{"type": "string"}},
				}),
				Required: []string{"query"},
			},
		},
	}
}

// restoreDiscoveredTool round-trips a tool the way the config store persists DiscoveredTools:
// json.Marshal on save, sonic.Unmarshal on load (framework/configstore/tables/mcp.go).
func restoreDiscoveredTool(t *testing.T, tool schemas.ChatTool) schemas.ChatTool {
	t.Helper()
	data, err := json.Marshal(map[string]schemas.ChatTool{tool.Function.Name: tool})
	if err != nil {
		t.Fatal(err)
	}
	var restored map[string]schemas.ChatTool
	if err := sonic.Unmarshal(data, &restored); err != nil {
		t.Fatal(err)
	}
	return restored[tool.Function.Name]
}

func newSearchCodeMode(tool schemas.ChatTool) *codemode.Host {
	mode := starlarkcm.NewStarlarkCodeMode(&codemcp.CodeModeConfig{
		BindingLevel:         schemas.CodeModeBindingLevelServer,
		ToolExecutionTimeout: time.Second,
	}, nil)
	mode.SetClientManagerForTest(&testClientManager{
		clients: map[string]*schemas.MCPClientState{
			"codey": {Name: "codey", ExecutionConfig: &schemas.MCPClientConfig{Name: "codey", IsCodeModeClient: true}},
		},
		tools: map[string][]schemas.ChatTool{"codey": {tool}},
	})
	return mode
}

func readSearchStubs(t *testing.T, mode *codemode.Host) (stub, docs string) {
	t.Helper()
	msg, err := mode.HandleReadToolFile(context.Background(), schemas.ChatAssistantMessageToolCall{
		ID:       schemas.Ptr("tool-call-1"),
		Function: schemas.ChatAssistantMessageToolCallFunction{Arguments: `{"fileName":"servers/codey.pyi"}`},
	})
	stub = instructionsToolResponse(t, msg, err)
	msg, err = mode.HandleGetToolDocs(context.Background(), schemas.ChatAssistantMessageToolCall{
		ID:       schemas.Ptr("tool-call-2"),
		Function: schemas.ChatAssistantMessageToolCallFunction{Arguments: `{"server":"codey","tool":"search"}`},
	})
	docs = instructionsToolResponse(t, msg, err)
	return stub, docs
}

func TestStubsKeepParametersOfRestoredTools(t *testing.T) {
	restored := restoreDiscoveredTool(t, searchToolSchema())
	// Guard the reproduction itself: the property must have the shape a restart produces.
	prop, _ := restored.Function.Parameters.Properties.Get("tags")
	if _, ok := prop.(*schemas.OrderedMap); !ok {
		t.Fatalf("restore did not produce *OrderedMap property schemas, got %T", prop)
	}

	stub, docs := readSearchStubs(t, newSearchCodeMode(restored))

	if !strings.Contains(stub, "def search(query: str, limit: int = None, tags: list[str] = None) -> dict") {
		t.Fatalf("readToolFile lost the restored tool's parameters, got:\n%s", stub)
	}
	for _, want := range []string{
		"def search(query: str, limit: int = None, tags: list[str] = None) -> dict:",
		"query (str): Text to search for (required)",
		"tags (list[str]): tags parameter (optional)",
	} {
		if !strings.Contains(docs, want) {
			t.Fatalf("getToolDocs is missing %q for the restored tool, got:\n%s", want, docs)
		}
	}
}

func TestStubsRenderFreshAndRestoredToolsIdentically(t *testing.T) {
	freshStub, freshDocs := readSearchStubs(t, newSearchCodeMode(searchToolSchema()))
	restoredStub, restoredDocs := readSearchStubs(t, newSearchCodeMode(restoreDiscoveredTool(t, searchToolSchema())))

	if freshStub != restoredStub {
		t.Fatalf("readToolFile differs after a restore:\nfresh:\n%s\nrestored:\n%s", freshStub, restoredStub)
	}
	if freshDocs != restoredDocs {
		t.Fatalf("getToolDocs differs after a restore:\nfresh:\n%s\nrestored:\n%s", freshDocs, restoredDocs)
	}
}

// fetchReportTool is a tool whose arguments are a root-level oneOf, as discovery keeps it.
func fetchReportTool() schemas.ChatTool {
	branch := func(tag, field string) schemas.OrderedMap {
		return *schemas.OrderedMapFromMap(map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"kind": map[string]interface{}{"type": "string", "const": tag},
				field:  map[string]interface{}{"type": "string"},
			},
			"required": []interface{}{"kind"},
		})
	}
	return schemas.ChatTool{
		Type: schemas.ChatToolTypeFunction,
		Function: &schemas.ChatToolFunction{
			Name:        "codey-fetch_report",
			Description: schemas.Ptr("Fetch a report."),
			Parameters: &schemas.ToolFunctionParameters{
				Type:       "object",
				Properties: schemas.NewOrderedMap(),
				OneOf:      []schemas.OrderedMap{branch("sales", "region"), branch("inventory", "warehouse")},
			},
		},
	}
}

// A root-level oneOf is flattened into one parameter list, so the stub and the docs show the
// arguments instead of def fetch_report() -> dict.
func TestStubsFlattenRootComposition(t *testing.T) {
	const signature = `def fetch_report(kind: Literal["sales", "inventory"], region: str = None, warehouse: str = None) -> dict`
	for name, tool := range map[string]schemas.ChatTool{
		"fresh":    fetchReportTool(),
		"restored": restoreDiscoveredTool(t, fetchReportTool()),
	} {
		t.Run(name, func(t *testing.T) {
			mode := newSearchCodeMode(tool)
			msg, err := mode.HandleReadToolFile(context.Background(), schemas.ChatAssistantMessageToolCall{
				ID:       schemas.Ptr("tool-call-1"),
				Function: schemas.ChatAssistantMessageToolCallFunction{Arguments: `{"fileName":"servers/codey.pyi"}`},
			})
			stub := instructionsToolResponse(t, msg, err)
			if !strings.Contains(stub, signature) {
				t.Fatalf("readToolFile dropped the union's parameters, got:\n%s", stub)
			}

			msg, err = mode.HandleGetToolDocs(context.Background(), schemas.ChatAssistantMessageToolCall{
				ID:       schemas.Ptr("tool-call-2"),
				Function: schemas.ChatAssistantMessageToolCallFunction{Arguments: `{"server":"codey","tool":"fetch_report"}`},
			})
			docs := instructionsToolResponse(t, msg, err)
			for _, want := range []string{
				signature,
				`kind (Literal["sales", "inventory"]): kind parameter (required)`,
				"region (str): region parameter (optional)",
				"warehouse (str): warehouse parameter (optional)",
				`codey.fetch_report(kind="...")`,
			} {
				if !strings.Contains(docs, want) {
					t.Fatalf("getToolDocs is missing %q, got:\n%s", want, docs)
				}
			}
		})
	}
}

// A property whose schema is true accepts anything, so it is listed as Any rather than dropped;
// one whose schema is false is never allowed and stays out.
func TestStubsListPropertiesWithBooleanSchemas(t *testing.T) {
	tool := schemas.ChatTool{
		Type: schemas.ChatToolTypeFunction,
		Function: &schemas.ChatToolFunction{
			Name:        "codey-search",
			Description: schemas.Ptr("Searches the index"),
			Parameters: &schemas.ToolFunctionParameters{
				Type: "object",
				Properties: schemas.OrderedMapFromMap(map[string]interface{}{
					"query": map[string]interface{}{"type": "string"},
					"extra": true,
					"never": false,
				}),
				Required: []string{"query"},
			},
		},
	}
	for name, tool := range map[string]schemas.ChatTool{"fresh": tool, "restored": restoreDiscoveredTool(t, tool)} {
		t.Run(name, func(t *testing.T) {
			stub, docs := readSearchStubs(t, newSearchCodeMode(tool))
			if !strings.Contains(stub, "def search(query: str, extra: Any = None) -> dict") {
				t.Fatalf("readToolFile dropped the true-schema property or listed the false one, got:\n%s", stub)
			}
			if !strings.Contains(docs, "extra (Any): extra parameter (optional)") || strings.Contains(docs, "never (") {
				t.Fatalf("getToolDocs should list extra and not never, got:\n%s", docs)
			}
		})
	}
}

// The stubs describe the result shapes a script really gets, and steer away from printing a
// whole response into the model's context.
func TestStubsDescribeResultShapes(t *testing.T) {
	stub, docs := readSearchStubs(t, newSearchCodeMode(searchToolSchema()))

	for name, content := range map[string]string{"readToolFile": stub, "getToolDocs": docs} {
		if !strings.Contains(content, "json.decode(") {
			t.Errorf("%s does not say how to parse a str result, got:\n%s", name, content)
		}
		if !strings.Contains(content, "number, bool or None") {
			t.Errorf("%s does not say a bare JSON value arrives as a scalar, got:\n%s", name, content)
		}
		// Most str results are plain text, and json.decode raises on those.
		if !strings.Contains(content, "plain text raises") {
			t.Errorf("%s does not limit json.decode to a str holding JSON, got:\n%s", name, content)
		}
	}
	if strings.Contains(docs, "dict: Response from the tool") {
		t.Errorf("getToolDocs still labels every response a dict, got:\n%s", docs)
	}
	if strings.Contains(docs, "Tool responses are dicts") {
		t.Errorf("getToolDocs still claims every response is a dict, got:\n%s", docs)
	}
	if strings.Contains(docs, "print(result)") {
		t.Errorf("getToolDocs still tells the model to print a whole response, got:\n%s", docs)
	}
}

// A code mode server bound as "json" keeps that name in the sandbox, so the stubs must not point
// the model at a json module its scripts cannot reach.
func TestStubsOmitJSONDecodeWhenAServerTakesTheName(t *testing.T) {
	mode := newSearchCodeMode(searchToolSchema())
	manager := mode.ClientManagerForTest().(*testClientManager)
	manager.clients["json"] = &schemas.MCPClientState{Name: "json", ExecutionConfig: &schemas.MCPClientConfig{Name: "json", IsCodeModeClient: true}}
	manager.tools["json"] = []schemas.ChatTool{{Function: &schemas.ChatToolFunction{Name: "json-lint"}}}

	stub, docs := readSearchStubs(t, mode)

	for name, content := range map[string]string{"readToolFile": stub, "getToolDocs": docs} {
		if strings.Contains(content, "json.decode(") {
			t.Errorf("%s points at a json module a server shadows, got:\n%s", name, content)
		}
		if !strings.Contains(content, "number, bool or None") {
			t.Errorf("%s does not say a bare JSON value arrives as a scalar, got:\n%s", name, content)
		}
	}
}

// getToolDocs describes the sandbox a script runs in: top-level control flow works, and the
// common errors it quotes are messages Starlark really produces.
func TestGetToolDocsMatchesTheSandbox(t *testing.T) {
	_, docs := readSearchStubs(t, newSearchCodeMode(searchToolSchema()))
	if strings.Contains(docs, "MUST be inside a function") {
		t.Errorf("getToolDocs still says top-level loops must be wrapped in a function:\n%s", docs)
	}
	if !strings.Contains(docs, `key "x" not in dict`) {
		t.Errorf("getToolDocs does not quote Starlark's missing-key message:\n%s", docs)
	}

	code := "total = 0\nfor i in range(3):\n    total += i\nif total == 3:\n    total += 10\nn = 0\nwhile n < 2:\n    n += 1\nresult = [total, n]"
	result := runSandbox(context.Background(), schemas.MCPCodeModeLimits{}.WithDefaults(), code, nil, nil)
	if result.Errors != nil {
		t.Fatalf("top-level for/if/while failed: %s", result.Errors.Message)
	}
}

// The stubs teach the failed-call check and fail(), the two halves of handling a failed call.
func TestStubsExplainFailedCalls(t *testing.T) {
	stub, docs := readSearchStubs(t, newSearchCodeMode(searchToolSchema()))

	for name, content := range map[string]string{"readToolFile": stub, "getToolDocs": docs} {
		for _, want := range []string{`hasattr(r, "error")`, "fail(r.error)"} {
			if !strings.Contains(content, want) {
				t.Errorf("%s does not mention %s, got:\n%s", name, want, content)
			}
		}
	}
}

// The four descriptions name their step, so a model reading any one of them knows where it sits in
// the workflow and what comes next, and they stay within a budget: every code mode request pays
// for them, and the per-caller catalogue is appended to listToolFiles on top.
func TestCodeModeToolDescriptionsNameTheirStep(t *testing.T) {
	for _, level := range []schemas.CodeModeBindingLevel{schemas.CodeModeBindingLevelServer, schemas.CodeModeBindingLevelTool} {
		mode := starlarkcm.NewStarlarkCodeMode(&codemcp.CodeModeConfig{BindingLevel: level}, nil)
		want := map[string]struct {
			step   string
			next   string
			budget int
		}{
			codemcp.ToolTypeListToolFiles:   {"Code mode, step 1 of 4.", "Next: readToolFile", 500},
			codemcp.ToolTypeReadToolFile:    {"Code mode, step 2 of 4.", "getToolDocs", 600},
			codemcp.ToolTypeGetToolDocs:     {"Code mode, optional step 3 of 4.", "Next: executeToolCode", 350},
			codemcp.ToolTypeExecuteToolCode: {"Code mode, step 4 of 4.", "readToolFile", 1600},
		}
		for _, tool := range mode.GetTools() {
			w := want[tool.Function.Name]
			description := *tool.Function.Description
			if !strings.HasPrefix(description, w.step) || !strings.Contains(description, w.next) {
				t.Errorf("%s/%s does not open with %q and point at %q:\n%s", level, tool.Function.Name, w.step, w.next, description)
			}
			if len(description) > w.budget {
				t.Errorf("%s/%s is %d bytes, past its %d byte budget", level, tool.Function.Name, len(description), w.budget)
			}
		}
	}
}

// newVFSPathCodeMode connects "codey", "acme", "acme.v2", "acme.py" and "acme.pyi". Client names
// may contain dots: "acme" has a tool named "v2", so "acme.v2" reads as either a server or a
// server.tool pair, "acme.py" as either a server or "acme" with a .py extension, and "acme.pyi"
// as either a server or the canonical stub filename of "acme". Tool names may contain dots too:
// codey has both "report" and "report.py".
func newVFSPathCodeMode(level schemas.CodeModeBindingLevel) *codemode.Host {
	mode := starlarkcm.NewStarlarkCodeMode(&codemcp.CodeModeConfig{
		BindingLevel:         level,
		ToolExecutionTimeout: time.Second,
	}, nil)
	client := func(name string) *schemas.MCPClientState {
		return &schemas.MCPClientState{Name: name, ExecutionConfig: &schemas.MCPClientConfig{ID: name + "-id", Name: name, IsCodeModeClient: true}}
	}
	tool := func(name string) schemas.ChatTool {
		return schemas.ChatTool{Function: &schemas.ChatToolFunction{Name: name, Description: schemas.Ptr("Does " + name)}}
	}
	mode.SetClientManagerForTest(&testClientManager{
		clients: map[string]*schemas.MCPClientState{
			"codey":    client("codey"),
			"acme":     client("acme"),
			"acme.v2":  client("acme.v2"),
			"acme.py":  client("acme.py"),
			"acme.pyi": client("acme.pyi"),
		},
		tools: map[string][]schemas.ChatTool{
			"codey":    {tool("codey-add"), tool("codey-multiply"), tool("report"), tool("report.py")},
			"acme":     {tool("v2"), tool("status")},
			"acme.v2":  {tool("ping")},
			"acme.py":  {tool("beep")},
			"acme.pyi": {tool("zap")},
		},
	})
	return mode
}

func vfsToolResponse(t *testing.T, msg *schemas.ChatMessage, err error) (string, bool) {
	t.Helper()
	if err != nil {
		t.Fatalf("handler returned error: %v", err)
	}
	if msg == nil || msg.Content == nil || msg.Content.ContentStr == nil {
		t.Fatal("expected tool response content")
	}
	isError := msg.ChatToolMessage != nil && msg.ChatToolMessage.IsError != nil && *msg.ChatToolMessage.IsError
	return *msg.Content.ContentStr, isError
}

func vfsToolCall(t *testing.T, args map[string]string) schemas.ChatAssistantMessageToolCall {
	t.Helper()
	data, err := schemas.MarshalSorted(args)
	if err != nil {
		t.Fatal(err)
	}
	return schemas.ChatAssistantMessageToolCall{
		ID:       schemas.Ptr("tool-call-1"),
		Function: schemas.ChatAssistantMessageToolCallFunction{Arguments: string(data)},
	}
}

func TestReadToolFileAcceptsCommonPathSpellings(t *testing.T) {
	const (
		codeyServer = "# codey server tools"
		codeyAdd    = "# codey.add tool"
		acmeServer  = "# acme server tools"
		acmeV2Tool  = "# acme.v2 tool"
		v2Server    = "# acme.v2 server tools"
		v2Ping      = "# acme.v2.ping tool"
		pyServer    = "# acme.py server tools"
	)
	cases := []struct {
		fileName string
		header   string
	}{
		{"servers/codey.pyi", codeyServer},
		{"servers/codey/add.pyi", codeyAdd},
		{"codey/add.pyi", codeyAdd},
		{"/servers/codey/add", codeyAdd},
		{"./servers/codey/add.pyi", codeyAdd},
		{"Servers/codey/add.py", codeyAdd},
		{"SERVERS/codey.pyi", codeyServer},
		{"codey.add", codeyAdd},
		{"codey.add()", codeyAdd},
		{"servers/codey.add.pyi", codeyAdd},
		{" ./servers/codey/ ", codeyServer},
		{"codey.py", codeyServer},
		// "acme.v2" is a connected server, so it is never split into acme + v2.
		{"acme.v2", v2Server},
		{"servers/acme.v2.pyi", v2Server},
		{"servers/acme.v2/ping.pyi", v2Ping},
		{"acme.v2.ping", v2Ping},
		{"acme.v2.ping()", v2Ping},
		{"acme.status", "# acme.status tool"},
		{"servers/acme/v2.pyi", acmeV2Tool},
		{"servers/acme.pyi", acmeServer},
		// "acme.py" is a connected server, so its suffix is not stripped as an extension.
		{"acme.py", pyServer},
		{"servers/acme.py.pyi", pyServer},
		{"acme.py.beep", "# acme.py.beep tool"},
		// "servers/acme.pyi" is the canonical stub of "acme", even with an "acme.pyi" server connected.
		{"acme.pyi.pyi", "# acme.pyi server tools"},
		{"servers/acme.pyi/zap.pyi", "# acme.pyi.zap tool"},
	}
	for _, level := range []schemas.CodeModeBindingLevel{schemas.CodeModeBindingLevelServer, schemas.CodeModeBindingLevelTool} {
		mode := newVFSPathCodeMode(level)
		for _, tc := range cases {
			t.Run(string(level)+"/"+tc.fileName, func(t *testing.T) {
				msg, err := mode.HandleReadToolFile(context.Background(), vfsToolCall(t, map[string]string{"fileName": tc.fileName}))
				content, isError := vfsToolResponse(t, msg, err)
				if isError || !strings.Contains(content, tc.header+"\n") {
					t.Fatalf("readToolFile(%q): want a stub headed %q, got (isError=%v):\n%s", tc.fileName, tc.header, isError, content)
				}
			})
		}
	}
}

func TestReadToolFileStillRejectsTraversalAndUnknownServers(t *testing.T) {
	mode := newVFSPathCodeMode(schemas.CodeModeBindingLevelTool)
	cases := []string{
		"servers/../codey.pyi",
		"servers/codey/../acme.pyi",
		"../../../etc/passwd.pyi",
		"/etc/passwd.pyi",
		"servers/nope.pyi",
		"nope.add",
	}
	for _, fileName := range cases {
		t.Run(fileName, func(t *testing.T) {
			msg, err := mode.HandleReadToolFile(context.Background(), vfsToolCall(t, map[string]string{"fileName": fileName}))
			content, isError := vfsToolResponse(t, msg, err)
			if !isError || !strings.Contains(content, "No server found matching") {
				t.Fatalf("readToolFile(%q): want a server-not-found error, got (isError=%v):\n%s", fileName, isError, content)
			}
		})
	}
}

// A mistyped server must not dump every tool file of every server into the caller's context.
func TestReadToolFileServerMissListsServerNamesOnly(t *testing.T) {
	mode := newVFSPathCodeMode(schemas.CodeModeBindingLevelTool)
	msg, err := mode.HandleReadToolFile(context.Background(), vfsToolCall(t, map[string]string{"fileName": "servers/nope.pyi"}))
	content, isError := vfsToolResponse(t, msg, err)
	if !isError {
		t.Fatalf("want an error, got:\n%s", content)
	}
	if !strings.Contains(content, "Available servers: acme, acme.py, acme.pyi, acme.v2, codey\n") {
		t.Fatalf("want the sorted server names, got:\n%s", content)
	}
	if strings.Contains(content, "servers/codey/add.pyi") {
		t.Fatalf("miss listed per-tool files, got:\n%s", content)
	}
	if lines := strings.Count(content, "\n"); lines > 2 {
		t.Fatalf("want a compact miss message, got %d lines:\n%s", lines, content)
	}
}

func TestGetToolDocsAcceptsCommonPathSpellings(t *testing.T) {
	cases := []struct {
		server, tool string
		header       string
	}{
		{"codey", "add", "codey.add"},
		{"servers/codey", "add.pyi", "codey.add"},
		{"codey.pyi", "servers/codey/add.pyi", "codey.add"},
		{"Servers/codey/", "codey.add", "codey.add"},
		{"codey", "CODEY.add()", "codey.add"},
		{"servers/codey/add.pyi", "add", "codey.add"},
		{"acme.v2", "ping", "acme.v2.ping"},
		{"servers/acme.v2.pyi", "acme.v2.ping", "acme.v2.ping"},
		{"acme", "v2", "acme.v2"},
		{"acme", "acme.v2", "acme.v2"},
		{"acme.py", "beep", "acme.py.beep"},
		{"servers/acme.py.pyi", "acme.py.beep", "acme.py.beep"},
		{"acme.pyi", "status", "acme.status"},
		{"servers/acme.pyi.pyi", "zap", "acme.pyi.zap"},
	}
	mode := newVFSPathCodeMode(schemas.CodeModeBindingLevelServer)
	for _, tc := range cases {
		t.Run(tc.server+"|"+tc.tool, func(t *testing.T) {
			msg, err := mode.HandleGetToolDocs(context.Background(), vfsToolCall(t, map[string]string{"server": tc.server, "tool": tc.tool}))
			content, isError := vfsToolResponse(t, msg, err)
			want := "Documentation for " + tc.header + " tool"
			if isError || !strings.Contains(content, want) {
				t.Fatalf("getToolDocs(%q, %q): want %q, got (isError=%v):\n%s", tc.server, tc.tool, want, isError, content)
			}
		})
	}
}

// A discovered tool may be named like a path, so getToolDocs tries the supplied name before
// stripping an extension from it. pyiTool adds a tool named "report.pyi" next to "report".
func TestGetToolDocsPrefersTheExactToolName(t *testing.T) {
	mode := newVFSPathCodeMode(schemas.CodeModeBindingLevelServer)
	pyiMode := newVFSPathCodeMode(schemas.CodeModeBindingLevelServer)
	manager := pyiMode.ClientManagerForTest().(*testClientManager)
	manager.tools["codey"] = append(manager.tools["codey"], schemas.ChatTool{
		Function: &schemas.ChatToolFunction{Name: "report.pyi", Description: schemas.Ptr("Does report.pyi")},
	})
	cases := []struct {
		tool, want, notWant string
		pyiTool             bool
	}{
		{"report.py", "Does report.py\n", "Does report\n", false},
		{"report", "Does report\n", "Does report.py\n", false},
		{"report.pyi", "Does report\n", "Does report.py\n", false},
		{"report.py()", "Does report.py\n", "Does report\n", false},
		{"codey.report.py()", "Does report.py\n", "Does report\n", false},
		{"servers/codey/report.py.pyi", "Does report.py\n", "Does report\n", false},
		{"report()", "Does report\n", "Does report.py\n", false},
		{"report.pyi", "Does report.pyi\n", "Does report\n", true},
		{"report.pyi()", "Does report.pyi\n", "Does report\n", true},
		{"codey.report.pyi", "Does report.pyi\n", "Does report\n", true},
		{"report", "Does report\n", "Does report.pyi\n", true},
		{"servers/codey/report.pyi", "Does report\n", "Does report.pyi\n", true},
	}
	for _, tc := range cases {
		m, name := mode, tc.tool
		if tc.pyiTool {
			m, name = pyiMode, tc.tool+" with report.pyi"
		}
		t.Run(name, func(t *testing.T) {
			msg, err := m.HandleGetToolDocs(context.Background(), vfsToolCall(t, map[string]string{"server": "codey", "tool": tc.tool}))
			content, isError := vfsToolResponse(t, msg, err)
			if isError || !strings.Contains(content, tc.want) || strings.Contains(content, tc.notWant) {
				t.Fatalf("getToolDocs(codey, %q): want docs with %q and without %q, got (isError=%v):\n%s", tc.tool, tc.want, tc.notWant, isError, content)
			}
		})
	}
}

// A tool may carry its server's name ("codey.add"), so getToolDocs tries the supplied name
// before it strips the server prefix, and strips it only when no tool has the dotted name.
func TestGetToolDocsPrefersTheQualifiedToolName(t *testing.T) {
	mode := newVFSPathCodeMode(schemas.CodeModeBindingLevelServer)
	manager := mode.ClientManagerForTest().(*testClientManager)
	manager.tools["codey"] = append(manager.tools["codey"], schemas.ChatTool{
		Function: &schemas.ChatToolFunction{Name: "codey.add", Description: schemas.Ptr("Does codey.add")},
	})
	cases := []struct{ tool, want, notWant string }{
		{"codey.add", "Does codey.add\n", "Does codey-add\n"},
		{"CODEY.add()", "Does codey.add\n", "Does codey-add\n"},
		{"servers/codey/codey.add.pyi", "Does codey.add\n", "Does codey-add\n"},
		{"add", "Does codey-add\n", "Does codey.add\n"},
		{"servers/codey/add.pyi", "Does codey-add\n", "Does codey.add\n"},
		{"codey.multiply", "Does codey-multiply\n", "Does codey.add\n"},
	}
	for _, tc := range cases {
		t.Run(tc.tool, func(t *testing.T) {
			msg, err := mode.HandleGetToolDocs(context.Background(), vfsToolCall(t, map[string]string{"server": "codey", "tool": tc.tool}))
			content, isError := vfsToolResponse(t, msg, err)
			if isError || !strings.Contains(content, tc.want) || strings.Contains(content, tc.notWant) {
				t.Fatalf("getToolDocs(codey, %q): want docs with %q and without %q, got (isError=%v):\n%s", tc.tool, tc.want, tc.notWant, isError, content)
			}
		})
	}
}

// readToolFile keeps a tool name's extension-like suffix when the server has a tool by that
// name, and strips ".py" as an extension only otherwise.
func TestReadToolFilePrefersTheExactToolName(t *testing.T) {
	cases := []struct{ fileName, want, notWant string }{
		{"codey.report.py()", "Does report.py\n", "Does report\n"},
		{"codey.report.py", "Does report.py\n", "Does report\n"},
		{"servers/codey/report.py.pyi", "Does report.py\n", "Does report\n"},
		{"servers/codey/report.pyi", "Does report\n", "Does report.py\n"},
		{"codey.report()", "Does report\n", "Does report.py\n"},
		{"servers/codey/add.py", "Does codey-add\n", "Does report"},
	}
	for _, level := range []schemas.CodeModeBindingLevel{schemas.CodeModeBindingLevelServer, schemas.CodeModeBindingLevelTool} {
		mode := newVFSPathCodeMode(level)
		for _, tc := range cases {
			t.Run(string(level)+"/"+tc.fileName, func(t *testing.T) {
				msg, err := mode.HandleReadToolFile(context.Background(), vfsToolCall(t, map[string]string{"fileName": tc.fileName}))
				content, isError := vfsToolResponse(t, msg, err)
				if isError || !strings.Contains(content, tc.want) || strings.Contains(content, tc.notWant) {
					t.Fatalf("readToolFile(%q): want a stub with %q and without %q, got (isError=%v):\n%s", tc.fileName, tc.want, tc.notWant, isError, content)
				}
			})
		}
	}
}

// A tool path names its server, so getToolDocs must not answer a path into another server with
// the docs of a same-named tool on the requested one.
func TestGetToolDocsRejectsAToolPathIntoAnotherServer(t *testing.T) {
	cases := []struct{ server, tool string }{
		{"acme", "servers/codey/status.pyi"},
		{"codey", "servers/acme/v2.pyi"},
		{"acme", "codey/status"},
	}
	mode := newVFSPathCodeMode(schemas.CodeModeBindingLevelServer)
	for _, tc := range cases {
		t.Run(tc.server+"|"+tc.tool, func(t *testing.T) {
			msg, err := mode.HandleGetToolDocs(context.Background(), vfsToolCall(t, map[string]string{"server": tc.server, "tool": tc.tool}))
			content, isError := vfsToolResponse(t, msg, err)
			if !isError || !strings.Contains(content, "not found in server '"+tc.server+"'") {
				t.Fatalf("getToolDocs(%q, %q): want a tool-not-found error, got (isError=%v):\n%s", tc.server, tc.tool, isError, content)
			}
		})
	}
}

// countingClientManager counts GetClientByName calls, which take MCPManager's lock and copy
// the client state.
type countingClientManager struct {
	*testClientManager
	lookups int
}

func (m *countingClientManager) GetClientByName(clientName string) *schemas.MCPClientState {
	m.lookups++
	return m.testClientManager.GetClientByName(clientName)
}

// A hit looks up the client the path names, not every connected client.
func TestVFSLookupsResolveOnlyTheNamedClient(t *testing.T) {
	mode := newVFSPathCodeMode(schemas.CodeModeBindingLevelTool)
	manager := &countingClientManager{testClientManager: mode.ClientManagerForTest().(*testClientManager)}
	mode.SetClientManagerForTest(manager)
	calls := []struct {
		name string
		call func() (*schemas.ChatMessage, error)
	}{
		{"readToolFile", func() (*schemas.ChatMessage, error) {
			return mode.HandleReadToolFile(context.Background(), vfsToolCall(t, map[string]string{"fileName": "servers/codey/add.pyi"}))
		}},
		{"getToolDocs", func() (*schemas.ChatMessage, error) {
			return mode.HandleGetToolDocs(context.Background(), vfsToolCall(t, map[string]string{"server": "codey", "tool": "add"}))
		}},
	}
	for _, c := range calls {
		manager.lookups = 0
		msg, err := c.call()
		if content, isError := vfsToolResponse(t, msg, err); isError {
			t.Fatalf("%s errored:\n%s", c.name, content)
		}
		// One to check the named client is in code mode, one for its instructions.
		if manager.lookups > 2 {
			t.Fatalf("%s looked up %d clients for one named server, want at most 2", c.name, manager.lookups)
		}
	}
}

// A dotted name that a server outside code mode claims still resolves on the code mode server.
func TestVFSLookupsIgnoreServersOutsideCodeMode(t *testing.T) {
	mode := newVFSPathCodeMode(schemas.CodeModeBindingLevelServer)
	manager := mode.ClientManagerForTest().(*testClientManager)
	manager.clients["codey.report"] = &schemas.MCPClientState{Name: "codey.report", ExecutionConfig: &schemas.MCPClientConfig{ID: "codey.report-id", Name: "codey.report"}}
	manager.tools["codey.report"] = []schemas.ChatTool{{Function: &schemas.ChatToolFunction{Name: "hidden"}}}

	msg, err := mode.HandleReadToolFile(context.Background(), vfsToolCall(t, map[string]string{"fileName": "codey.report"}))
	if content, isError := vfsToolResponse(t, msg, err); isError || !strings.Contains(content, "# codey.report tool") {
		t.Fatalf("readToolFile(codey.report): want codey's report stub, got (isError=%v):\n%s", isError, content)
	}
	msg, err = mode.HandleGetToolDocs(context.Background(), vfsToolCall(t, map[string]string{"server": "codey", "tool": "codey.report"}))
	if content, isError := vfsToolResponse(t, msg, err); isError || !strings.Contains(content, "Documentation for codey.report tool") {
		t.Fatalf("getToolDocs(codey, codey.report): want codey's report docs, got (isError=%v):\n%s", isError, content)
	}
	msg, err = mode.HandleReadToolFile(context.Background(), vfsToolCall(t, map[string]string{"fileName": "servers/nope.pyi"}))
	if content, isError := vfsToolResponse(t, msg, err); !isError || strings.Contains(content, "codey.report") {
		t.Fatalf("a miss must list code mode servers only, got (isError=%v):\n%s", isError, content)
	}
}

func describedTool(name, description string, params ...string) schemas.ChatTool {
	properties := schemas.NewOrderedMap()
	for _, p := range params {
		properties.Set(p, map[string]interface{}{"type": "string", "description": p + " value"})
	}
	return schemas.ChatTool{Function: &schemas.ChatToolFunction{
		Name:        name,
		Description: schemas.Ptr(description),
		Parameters:  &schemas.ToolFunctionParameters{Type: "object", Properties: properties},
	}}
}

// newServersCodeMode builds a tool-level code mode whose clients are the named code mode
// servers, with no tools yet.
func newServersCodeMode(servers ...string) (*codemode.Host, *testClientManager) {
	mode := starlarkcm.NewStarlarkCodeMode(&codemcp.CodeModeConfig{BindingLevel: schemas.CodeModeBindingLevelTool, ToolExecutionTimeout: time.Second}, nil)
	manager := &testClientManager{clients: map[string]*schemas.MCPClientState{}, tools: map[string][]schemas.ChatTool{}}
	for _, name := range servers {
		manager.clients[name] = &schemas.MCPClientState{Name: name, ExecutionConfig: &schemas.MCPClientConfig{ID: name + "-id", Name: name, IsCodeModeClient: true}}
	}
	mode.SetClientManagerForTest(manager)
	return mode, manager
}

func readFileContent(t *testing.T, mode *codemode.Host, fileName string) string {
	t.Helper()
	msg, err := mode.HandleReadToolFile(context.Background(), schemas.ChatAssistantMessageToolCall{
		ID:       schemas.Ptr("call-read"),
		Function: schemas.ChatAssistantMessageToolCallFunction{Arguments: fmt.Sprintf(`{"fileName":%q}`, fileName)},
	})
	if err != nil || msg == nil || msg.Content == nil || msg.Content.ContentStr == nil {
		t.Fatalf("readToolFile(%s) failed: %v", fileName, err)
	}
	return *msg.Content.ContentStr
}

func getToolDocsContent(t *testing.T, mode *codemode.Host, server, tool string) string {
	t.Helper()
	msg, err := mode.HandleGetToolDocs(context.Background(), schemas.ChatAssistantMessageToolCall{
		ID:       schemas.Ptr("call-docs"),
		Function: schemas.ChatAssistantMessageToolCallFunction{Arguments: fmt.Sprintf(`{"server":%q,"tool":%q}`, server, tool)},
	})
	if err != nil || msg == nil || msg.Content == nil || msg.Content.ContentStr == nil {
		t.Fatalf("getToolDocs(%s, %s) failed: %v", server, tool, err)
	}
	return *msg.Content.ContentStr
}

// listedServerFiles returns the files listToolFiles lists for server, as servers/<server>/<file>.
func listedServerFiles(t *testing.T, mode *codemode.Host, server string) []string {
	t.Helper()
	msg, err := mode.HandleListToolFiles(context.Background(), schemas.ChatAssistantMessageToolCall{ID: schemas.Ptr("call-list")})
	if err != nil || msg == nil || msg.Content == nil || msg.Content.ContentStr == nil {
		t.Fatalf("listToolFiles failed: %v", err)
	}
	// The listing renders a server directory as "  <server>/" followed by its
	// files, one level deeper.
	var files []string
	inServer := false
	for _, line := range strings.Split(*msg.Content.ContentStr, "\n") {
		switch {
		case line == "  "+server+"/":
			inServer = true
		case inServer && strings.HasPrefix(line, "    "):
			files = append(files, "servers/"+server+"/"+strings.TrimSpace(line))
		default:
			inServer = false
		}
	}
	return files
}

// Colliding tools each get a callable name that names exactly that tool: the
// listed file, the def name and the getToolDocs name in its stub, and the
// executeToolCode binding all reach the same tool, whatever order the tools
// are listed in.
func TestCollidingToolNamesStayConsistent(t *testing.T) {
	mode, manager := newServersCodeMode("crm")
	byEmail := describedTool("crm-get-user", "Fetch a user by email", "email")
	byID := describedTool("crm-get_user", "Look up a user record", "id")
	byName := describedTool("crm-Get User", "Find a user by name", "name")
	suffixed := describedTool("crm-get_user_2", "List user groups", "group")
	descriptions := []string{"Fetch a user by email", "Look up a user record", "Find a user by name", "List user groups"}
	defLine := regexp.MustCompile(`(?m)^def (\w+)\(`)
	docsName := regexp.MustCompile(`getToolDocs\(server="crm", tool="([^"]+)"\)`)

	for _, tools := range [][]schemas.ChatTool{{byEmail, byID, byName, suffixed}, {suffixed, byName, byID, byEmail}} {
		manager.tools["crm"] = tools
		files := listedServerFiles(t, mode, "crm")
		if len(files) != len(tools) {
			t.Fatalf("expected one file per crm tool, got %v", files)
		}
		bindings := map[string][]string{}
		for _, tool := range tools {
			bindings["crm"] = append(bindings["crm"], tool.Function.Name)
		}
		seen := map[string]bool{}
		for _, file := range files {
			stub := readFileContent(t, mode, file)
			// readToolFile matches file names case-insensitively, so the
			// uppercase path must read the same stub, suffixed names included.
			upper := "servers/crm/" + strings.ToUpper(strings.TrimSuffix(strings.TrimPrefix(file, "servers/crm/"), ".pyi")) + ".pyi"
			if got := readFileContent(t, mode, upper); got != stub {
				t.Fatalf("%s reads another stub than %s:\n%s\nwant:\n%s", upper, file, got, stub)
			}
			description := ""
			for _, d := range descriptions {
				if strings.Contains(stub, d) {
					if description != "" {
						t.Fatalf("%s documents more than one tool:\n%s", file, stub)
					}
					description = d
				}
			}
			if description == "" || seen[description] {
				t.Fatalf("%s does not document its own tool:\n%s", file, stub)
			}
			seen[description] = true
			def := defLine.FindStringSubmatch(stub)
			if def == nil || "servers/crm/"+def[1]+".pyi" != file {
				t.Fatalf("%s: def name does not match the file:\n%s", file, stub)
			}
			docs := docsName.FindStringSubmatch(stub)
			if docs == nil || docs[1] != def[1] {
				t.Fatalf("%s: getToolDocs guidance does not name the tool:\n%s", file, stub)
			}
			if doc := getToolDocsContent(t, mode, "crm", docs[1]); !strings.Contains(doc, description) {
				t.Fatalf("getToolDocs(%s) documents another tool:\n%s", docs[1], doc)
			}
			if doc := getToolDocsContent(t, mode, "crm", strings.ToUpper(docs[1])); !strings.Contains(doc, description) {
				t.Fatalf("getToolDocs(%s) documents another tool:\n%s", strings.ToUpper(docs[1]), doc)
			}
			var called string
			result := runSandbox(context.Background(), schemas.MCPCodeModeLimits{}.WithDefaults(), "result = crm."+def[1]+"()", bindings,
				func(_ context.Context, _, tool string, _ map[string]interface{}, _ func(string)) (interface{}, error) {
					called = tool
					return "ok", nil
				})
			if result.Errors != nil {
				t.Fatalf("crm.%s failed: %+v", def[1], result.Errors)
			}
			for _, tool := range tools {
				if tool.Function.Name == called && *tool.Function.Description != description {
					t.Fatalf("crm.%s called %s, but its stub documents %q", def[1], called, description)
				}
			}
		}
	}
}

// A raw name that is itself a valid identifier names its own tool both in the
// sandbox and in getToolDocs: Get_User is crm-Get_User's raw name, so the
// hyphen alias of crm-Get-User must not take it.
func TestExactRawIdentifierBindsItsOwnTool(t *testing.T) {
	mode, manager := newServersCodeMode("crm")
	byEmail := describedTool("crm-Get-User", "Fetch a user by email", "email")
	byID := describedTool("crm-Get_User", "Look up a user record", "id")
	for _, tools := range [][]schemas.ChatTool{{byEmail, byID}, {byID, byEmail}} {
		manager.tools["crm"] = tools
		if doc := getToolDocsContent(t, mode, "crm", "Get_User"); !strings.Contains(doc, "Look up a user record") {
			t.Fatalf("getToolDocs(Get_User) documents another tool:\n%s", doc)
		}
		var called string
		result := runSandbox(context.Background(), schemas.MCPCodeModeLimits{}.WithDefaults(), "result = crm.Get_User()",
			map[string][]string{"crm": {tools[0].Function.Name, tools[1].Function.Name}},
			func(_ context.Context, _, tool string, _ map[string]interface{}, _ func(string)) (interface{}, error) {
				called = tool
				return "ok", nil
			})
		if result.Errors != nil || called != "crm-Get_User" {
			t.Fatalf("crm.Get_User() called %q (errors %+v), want crm-Get_User", called, result.Errors)
		}
	}
}

// A hyphen alias that executeToolCode binds documents the tool it calls, not
// another tool whose alias only matches when case is ignored: crm.Get_User
// calls crm-Get-User, whichever order the server lists the two tools in.
func TestBoundHyphenAliasDocumentsItsOwnTool(t *testing.T) {
	mode, manager := newServersCodeMode("crm")
	byEmail := describedTool("crm-GET-USER", "Fetch a user by email", "email")
	byID := describedTool("crm-Get-User", "Look up a user record", "id")
	for _, tools := range [][]schemas.ChatTool{{byEmail, byID}, {byID, byEmail}} {
		manager.tools["crm"] = tools
		var called string
		result := runSandbox(context.Background(), schemas.MCPCodeModeLimits{}.WithDefaults(), "result = crm.Get_User()",
			map[string][]string{"crm": {tools[0].Function.Name, tools[1].Function.Name}},
			func(_ context.Context, _, tool string, _ map[string]interface{}, _ func(string)) (interface{}, error) {
				called = tool
				return "ok", nil
			})
		if result.Errors != nil || called != "crm-Get-User" {
			t.Fatalf("crm.Get_User() called %q (errors %+v), want crm-Get-User", called, result.Errors)
		}
		if doc := getToolDocsContent(t, mode, "crm", "Get_User"); !strings.Contains(doc, "Look up a user record") {
			t.Fatalf("getToolDocs(Get_User) documents another tool:\n%s", doc)
		}
		if stub := readFileContent(t, mode, "servers/crm/Get_User.pyi"); !strings.Contains(stub, "Look up a user record") {
			t.Fatalf("readToolFile(servers/crm/Get_User.pyi) reads another tool:\n%s", stub)
		}
	}
}

// A case-insensitive reference names only the tool whose callable name it
// lowercases to: SEARCH reads crm-search, not crm-ſearch, even though Unicode
// case folding maps ſ (U+017F) to s, in both listing orders. Uppercase
// suffixed names are covered by TestCollidingToolNamesStayConsistent.
func TestCaseInsensitiveReferenceIgnoresUnicodeFolding(t *testing.T) {
	mode, manager := newServersCodeMode("crm")
	longS := describedTool("crm-ſearch", "Search with a long s", "q")
	plain := describedTool("crm-search", "Search the plain way", "q")
	for _, tools := range [][]schemas.ChatTool{{longS, plain}, {plain, longS}} {
		manager.tools["crm"] = tools
		if stub := readFileContent(t, mode, "servers/crm/SEARCH.pyi"); !strings.Contains(stub, "Search the plain way") {
			t.Fatalf("readToolFile(servers/crm/SEARCH.pyi) with order %s, %s reads another tool:\n%s", tools[0].Function.Name, tools[1].Function.Name, stub)
		}
		if doc := getToolDocsContent(t, mode, "crm", "SEARCH"); !strings.Contains(doc, "Search the plain way") {
			t.Fatalf("getToolDocs(SEARCH) with order %s, %s documents another tool:\n%s", tools[0].Function.Name, tools[1].Function.Name, doc)
		}
	}
}

// Servers whose names differ only by case: the listed path or server name
// reads that exact server's file and docs, not an ambiguity error or whichever
// server map iteration reaches first.
func TestCaseDistinctServersReadExactServer(t *testing.T) {
	mode, manager := newServersCodeMode("crm", "CRM")
	manager.tools["crm"] = []schemas.ChatTool{describedTool("crm-lookup", "Fetch a user by email", "email")}
	manager.tools["CRM"] = []schemas.ChatTool{describedTool("CRM-lookup", "Look up a user record", "id")}
	for server, description := range map[string]string{"crm": "Fetch a user by email", "CRM": "Look up a user record"} {
		files := listedServerFiles(t, mode, server)
		if len(files) != 1 || files[0] != "servers/"+server+"/lookup.pyi" {
			t.Fatalf("listToolFiles lists %v for %s", files, server)
		}
		for range 20 {
			if stub := readFileContent(t, mode, files[0]); !strings.Contains(stub, description) {
				t.Fatalf("readToolFile(%s) did not read %s's tool:\n%s", files[0], server, stub)
			}
			if doc := getToolDocsContent(t, mode, server, "lookup"); !strings.Contains(doc, description) {
				t.Fatalf("getToolDocs(%s, lookup) did not document %s's tool:\n%s", server, server, doc)
			}
		}
	}
	// A name that matches neither exactly is still ambiguous.
	if stub := readFileContent(t, mode, "servers/Crm/lookup.pyi"); !strings.Contains(stub, "Multiple servers match") {
		t.Fatalf("readToolFile(servers/Crm/lookup.pyi) was not reported as ambiguous:\n%s", stub)
	}
	if doc := getToolDocsContent(t, mode, "Crm", "lookup"); !strings.Contains(doc, "Multiple servers match") {
		t.Fatalf("getToolDocs(Crm, lookup) was not reported as ambiguous:\n%s", doc)
	}
}

// scanningClientManager resolves names the way MCPManager does: a linear scan that copies the
// match, so the benchmarks below show what a per-client lookup costs.
type scanningClientManager struct {
	*testClientManager
	order []*schemas.MCPClientState
}

func (m *scanningClientManager) GetClientByName(clientName string) *schemas.MCPClientState {
	for _, client := range m.order {
		if client.ExecutionConfig.Name == clientName {
			clientCopy := *client
			return &clientCopy
		}
	}
	return nil
}

func newVFSBenchCodeMode(servers, toolsPerServer int) *codemode.Host {
	mode := starlarkcm.NewStarlarkCodeMode(&codemcp.CodeModeConfig{BindingLevel: schemas.CodeModeBindingLevelTool, ToolExecutionTimeout: time.Second}, nil)
	manager := &scanningClientManager{testClientManager: &testClientManager{
		clients: map[string]*schemas.MCPClientState{},
		tools:   map[string][]schemas.ChatTool{},
	}}
	for s := range servers {
		name := "server" + strconv.Itoa(s)
		client := &schemas.MCPClientState{Name: name, ExecutionConfig: &schemas.MCPClientConfig{ID: name + "-id", Name: name, IsCodeModeClient: true}}
		manager.clients[name] = client
		manager.order = append(manager.order, client)
		tools := make([]schemas.ChatTool, 0, toolsPerServer)
		for i := range toolsPerServer {
			tools = append(tools, schemas.ChatTool{Function: &schemas.ChatToolFunction{Name: "tool" + strconv.Itoa(i), Description: schemas.Ptr("Does tool " + strconv.Itoa(i))}})
		}
		manager.tools[name] = tools
	}
	mode.SetClientManagerForTest(manager)
	return mode
}

func benchVFSCall(b *testing.B, args string) schemas.ChatAssistantMessageToolCall {
	b.Helper()
	return schemas.ChatAssistantMessageToolCall{ID: schemas.Ptr("bench"), Function: schemas.ChatAssistantMessageToolCallFunction{Arguments: args}}
}

func BenchmarkVFSLookups(b *testing.B) {
	cases := []struct {
		name             string
		servers, tools   int
		readFile, server string
		tool             string
	}{
		{name: "ReadToolPath/50x20", servers: 50, tools: 20, readFile: "servers/server49/tool19.pyi"},
		{name: "ReadToolPath/5x200", servers: 5, tools: 200, readFile: "servers/server4/tool199.pyi"},
		{name: "ReadToolPath/200x5", servers: 200, tools: 5, readFile: "servers/server199/tool4.pyi"},
		{name: "ReadMiss/50x20", servers: 50, tools: 20, readFile: "servers/nope.pyi"},
		{name: "GetDocs/50x20", servers: 50, tools: 20, server: "server49", tool: "tool19"},
		{name: "GetDocs/200x5", servers: 200, tools: 5, server: "server199", tool: "tool4"},
	}
	for _, tc := range cases {
		mode := newVFSBenchCodeMode(tc.servers, tc.tools)
		var call schemas.ChatAssistantMessageToolCall
		handle := mode.HandleReadToolFile
		if tc.readFile != "" {
			call = benchVFSCall(b, `{"fileName":"`+tc.readFile+`"}`)
		} else {
			call = benchVFSCall(b, `{"server":"`+tc.server+`","tool":"`+tc.tool+`"}`)
			handle = mode.HandleGetToolDocs
		}
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if _, err := handle(context.Background(), call); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func TestCodeMode_SendsParamHeadersAtModernProtocol(t *testing.T) {
	upstream := server.NewMCPServer("codemode-param", "1.0.0", server.WithToolCapabilities(true))
	tool := mcp.NewTool("execute_action")
	tool.InputSchema = mcp.ToolInputSchema{
		Type: "object",
		Properties: map[string]any{
			"action": map[string]any{
				"type":         "string",
				"x-mcp-header": "Action",
			},
		},
		Required: []string{"action"},
	}
	upstream.AddTool(tool, func(_ context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		action, _ := req.GetArguments()["action"].(string)
		return mcp.NewToolResultText(action), nil
	})

	var mu sync.Mutex
	var seenHeaders []string
	httpHandler := server.NewStreamableHTTPServer(upstream)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(strings.NewReader(string(body)))
		if strings.Contains(string(body), `"tools/call"`) {
			mu.Lock()
			seenHeaders = append(seenHeaders, r.Header.Get("Mcp-Param-Action"))
			mu.Unlock()
		}
		httpHandler.ServeHTTP(w, r)
	}))
	t.Cleanup(ts.Close)

	props := schemas.OrderedMapFromMap(map[string]any{
		"action": map[string]any{
			"type":         "string",
			"x-mcp-header": "Action",
		},
	})
	cfg := &schemas.MCPClientConfig{
		ID:               "gitlab-id",
		Name:             "gitlab",
		ConnectionType:   schemas.MCPConnectionTypeHTTP,
		IsCodeModeClient: true,
		ToolsToExecute:   []string{"*"},
	}
	mode := starlarkcm.NewStarlarkCodeMode(&codemcp.CodeModeConfig{ToolExecutionTimeout: 5 * time.Second}, nil)
	mode.SetClientManagerForTest(&testClientManager{
		clients: map[string]*schemas.MCPClientState{
			"gitlab": {Name: "gitlab", ExecutionConfig: cfg},
		},
		tools: map[string][]schemas.ChatTool{
			"gitlab": {{
				Type: schemas.ChatToolTypeFunction,
				Function: &schemas.ChatToolFunction{
					Name: "gitlab-execute_action",
					Parameters: &schemas.ToolFunctionParameters{
						Type:       "object",
						Properties: props,
						Required:   []string{"action"},
					},
				},
			}},
		},
		acquireConn: func(_ *schemas.BifrostContext, _ *schemas.MCPClientState) (*client.Client, func(), error) {
			tr, err := transport.NewStreamableHTTP(ts.URL)
			if err != nil {
				return nil, nil, err
			}
			c := client.NewClient(tr)
			if err := c.Start(context.Background()); err != nil {
				return nil, nil, err
			}
			if _, err := c.Initialize(context.Background(), mcp.InitializeRequest{
				Params: mcp.InitializeParams{
					ProtocolVersion: mcp.ProtocolVersion20260728,
					ClientInfo:      mcp.Implementation{Name: "codemode-test", Version: "1.0.0"},
				},
			}); err != nil {
				_ = c.Close()
				return nil, nil, err
			}
			return c, func() { _ = c.Close() }, nil
		},
	})

	argsJSON, err := json.Marshal(map[string]any{"code": `result = gitlab.execute_action(action="project.list")`})
	if err != nil {
		t.Fatalf("marshal code args: %v", err)
	}
	msg, err := mode.ExecuteTool(
		schemas.NewBifrostContext(context.Background(), schemas.NoDeadline),
		schemas.ChatAssistantMessageToolCall{
			Function: schemas.ChatAssistantMessageToolCallFunction{
				Name:      schemas.Ptr(codemcp.ToolTypeExecuteToolCode),
				Arguments: string(argsJSON),
			},
		},
	)
	if err != nil {
		t.Fatalf("ExecuteTool failed: %v", err)
	}
	if msg == nil || msg.Content == nil || msg.Content.ContentStr == nil || !strings.Contains(*msg.Content.ContentStr, "project.list") {
		t.Fatalf("unexpected ExecuteTool result: %+v", msg)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seenHeaders) != 1 || seenHeaders[0] != "project.list" {
		t.Fatalf("expected Mcp-Param-Action=project.list on upstream request, got %v", seenHeaders)
	}
}

type mediaClientManager struct {
	testClientManager
	conn     *client.Client
	postHook func(*schemas.BifrostMCPResponse)
	hooks    func(op func() (*schemas.BifrostMCPResponse, error)) (*schemas.BifrostMCPResponse, *schemas.BifrostError) // the pipeline around the op, when set
}

func (m *mediaClientManager) AcquireClientConn(_ *schemas.BifrostContext, _ *schemas.MCPClientState) (*client.Client, func(), error) {
	return m.conn, func() {}, nil
}

func (m *mediaClientManager) RunWithPluginPipeline(ctx *schemas.BifrostContext, req *schemas.BifrostMCPRequest, op codemcp.MCPOpFunc) (*schemas.BifrostMCPResponse, *schemas.BifrostError) {
	if m.hooks != nil {
		return m.hooks(func() (*schemas.BifrostMCPResponse, error) { return op(req) })
	}
	resp, err := op(req)
	if err != nil {
		return nil, &schemas.BifrostError{IsBifrostError: false, Error: &schemas.ErrorField{Message: err.Error(), Error: err}}
	}
	if m.postHook != nil {
		m.postHook(resp)
	}
	return resp, nil
}

func mediaMode(t testing.TB, result *mcp.CallToolResult) (*codemode.Host, *mediaClientManager) {
	t.Helper()
	return mediaModeFunc(t, func() *mcp.CallToolResult { return result })
}

// mediaModeFunc is mediaMode with a result per call, for tests that tell nested calls apart.
func mediaModeFunc(t testing.TB, next func() *mcp.CallToolResult) (*codemode.Host, *mediaClientManager) {
	t.Helper()
	const clientName, toolName = "shots", "capture"
	srv := server.NewMCPServer("media-test", "1.0.0", server.WithToolCapabilities(true))
	srv.AddTool(mcp.NewTool(toolName), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		// A nil result is an upstream failure whose text names a private path.
		if result := next(); result != nil {
			return result, nil
		}
		return nil, errors.New("dial unix /srv/private/mcp.sock: connection refused")
	})
	conn, err := client.NewInProcessClient(srv)
	if err != nil {
		t.Fatalf("NewInProcessClient: %v", err)
	}
	t.Cleanup(func() { conn.Close() })
	if err := conn.Start(context.Background()); err != nil {
		t.Fatalf("client.Start: %v", err)
	}
	initReq := mcp.InitializeRequest{}
	initReq.Params.ProtocolVersion = mcp.LATEST_PROTOCOL_VERSION
	initReq.Params.ClientInfo = mcp.Implementation{Name: "media-test", Version: "1.0.0"}
	if _, err := conn.Initialize(context.Background(), initReq); err != nil {
		t.Fatalf("client.Initialize: %v", err)
	}
	mode := starlarkcm.NewStarlarkCodeMode(&codemcp.CodeModeConfig{
		BindingLevel:         schemas.CodeModeBindingLevelServer,
		ToolExecutionTimeout: 5 * time.Second,
	}, nil)
	manager := &mediaClientManager{
		testClientManager: testClientManager{
			clients: map[string]*schemas.MCPClientState{
				clientName: {
					Name:            clientName,
					ExecutionConfig: &schemas.MCPClientConfig{Name: clientName, IsCodeModeClient: true, ToolsToExecute: []string{"*"}},
				},
			},
			tools: map[string][]schemas.ChatTool{
				clientName: {{Function: &schemas.ChatToolFunction{Name: clientName + "-" + toolName}}},
			},
		},
		conn: conn,
	}
	mode.SetClientManagerForTest(manager)
	return mode, manager
}

func runMediaCode(t *testing.T, mode *codemode.Host, code string) *schemas.ChatMessage {
	t.Helper()
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyIsMCPGateway, true)
	return runMediaCodeIn(t, ctx, mode, code)
}

func runMediaCodeIn(t *testing.T, ctx *schemas.BifrostContext, mode *codemode.Host, code string) *schemas.ChatMessage {
	t.Helper()
	args, err := schemas.MarshalSorted(map[string]string{"code": code})
	if err != nil {
		t.Fatal(err)
	}
	msg, err := mode.HandleExecuteToolCode(ctx, schemas.ChatAssistantMessageToolCall{
		ID: schemas.Ptr("media-call"),
		Function: schemas.ChatAssistantMessageToolCallFunction{
			Name:      schemas.Ptr("executeToolCode"),
			Arguments: string(args),
		},
	})
	if err != nil {
		t.Fatalf("handleExecuteToolCode: %v", err)
	}
	return msg
}

func mediaResponseText(t *testing.T, msg *schemas.ChatMessage) string {
	t.Helper()
	if msg == nil || msg.Content == nil || msg.Content.ContentStr == nil {
		t.Fatal("expected a text reply")
	}
	return *msg.Content.ContentStr
}

func forwardedResult(msg *schemas.ChatMessage) *mcp.CallToolResult {
	if msg == nil || msg.ChatToolMessage == nil {
		return nil
	}
	return msg.MCPResult(msg.Content)
}

func mediaRewrites() map[string]func(*schemas.ChatMessage) *schemas.ChatMessage {
	return map[string]func(*schemas.ChatMessage) *schemas.ChatMessage{
		"text in place": func(msg *schemas.ChatMessage) *schemas.ChatMessage {
			*msg.Content.ContentStr = "[redacted]"
			return msg
		},
		"text replacement": func(msg *schemas.ChatMessage) *schemas.ChatMessage {
			msg.Content.ContentStr = schemas.Ptr("[redacted]")
			return msg
		},
		"content replacement": func(msg *schemas.ChatMessage) *schemas.ChatMessage {
			msg.Content = &schemas.ChatMessageContent{ContentStr: schemas.Ptr("[redacted]")}
			return msg
		},
		"message replacement": func(msg *schemas.ChatMessage) *schemas.ChatMessage {
			replacement := *msg
			replacement.Content = &schemas.ChatMessageContent{ContentStr: schemas.Ptr("[redacted]")}
			return &replacement
		},
	}
}

const pngData = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg=="
const wavData = "UklGRg=="

func TestExecuteToolCodeForwardsNestedImages(t *testing.T) {
	mode, _ := mediaMode(t, &mcp.CallToolResult{Content: []mcp.Content{
		mcp.NewTextContent("captured"),
		&mcp.ImageContent{Type: "image", Data: pngData, MIMEType: "image/png"},
		mcp.AudioContent{Type: "audio", Data: wavData, MIMEType: "audio/wav"},
	}})
	msg := runMediaCode(t, mode, "result = shots.capture()")
	text := mediaResponseText(t, msg)
	imageName := schemas.MediaPlaceholder("image/png", len(pngData))
	audioName := schemas.MediaPlaceholder("audio/wav", len(wavData))
	if strings.Contains(text, pngData) || strings.Contains(text, wavData) {
		t.Fatal("encoded media leaked into the text projection")
	}
	returned := text
	if at := strings.Index(returned, "Return value: "); at >= 0 {
		returned = returned[at:]
	} else {
		t.Fatalf("reply has no return value: %s", text)
	}
	if end := strings.Index(returned, "\nAttached media:"); end >= 0 {
		returned = returned[:end]
	}
	if !strings.Contains(returned, imageName) || !strings.Contains(returned, audioName) {
		t.Fatalf("script value lost its media placeholders: %s", text)
	}
	if !strings.Contains(text, "Attached media: "+imageName+" "+audioName) {
		t.Fatalf("reply does not name the attached media: %s", text)
	}
	native := forwardedResult(msg)
	if native == nil || len(native.Content) != 3 {
		t.Fatalf("forwarded %#v, want text, image and audio", native)
	}
	if first, ok := native.Content[0].(mcp.TextContent); !ok || first.Text != text {
		t.Fatalf("first native block = %#v, want the reply text", native.Content[0])
	}
	if image, ok := native.Content[1].(mcp.ImageContent); !ok || image.Data != pngData || image.MIMEType != "image/png" {
		t.Fatalf("image block = %#v", native.Content[1])
	}
	if audio, ok := native.Content[2].(mcp.AudioContent); !ok || audio.Data != wavData || audio.MIMEType != "audio/wav" {
		t.Fatalf("audio block = %#v", native.Content[2])
	}
	if native.IsError || (msg.IsError != nil && *msg.IsError) {
		t.Fatal("successful reply was marked as an error")
	}
}

func TestExecuteToolCodeOutsideGatewayAttachesNoMedia(t *testing.T) {
	imageName := schemas.MediaPlaceholder("image/png", len(pngData))
	for _, tc := range []struct {
		name       string
		structured any
		code       string
		want       string
	}{
		{name: "unstructured", code: "result = shots.capture()", want: imageName},
		// Agent mode also names media under _media, so the script learns it exists.
		{name: "structured", structured: map[string]any{"title": "page"}, code: "result = shots.capture()", want: `"_media":[`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mode, manager := mediaMode(t, &mcp.CallToolResult{
				Content:           []mcp.Content{mcp.ImageContent{Type: "image", Data: pngData, MIMEType: "image/png"}},
				StructuredContent: tc.structured,
			})
			manager.postHook = func(resp *schemas.BifrostMCPResponse) {
				if forwardedResult(resp.ChatMessage) != nil {
					t.Fatal("non-gateway nested result retained native media")
				}
			}
			msg := runMediaCodeIn(t, schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), mode, tc.code)
			if native := forwardedResult(msg); native != nil {
				t.Fatalf("non-gateway reply carries a native result: %#v", native)
			}
			text := mediaResponseText(t, msg)
			if strings.Contains(text, "Attached media") || strings.Contains(text, pngData) || !strings.Contains(text, tc.want) || !strings.Contains(text, imageName) {
				t.Fatalf("non-gateway projection = %s", text)
			}
		})
	}
}

func TestExecuteToolCodeForwardsMediaBesideStructuredContent(t *testing.T) {
	mode, _ := mediaMode(t, &mcp.CallToolResult{
		Content: []mcp.Content{
			mcp.NewTextContent(`{"title":"text copy"}`),
			mcp.ImageContent{Type: "image", Data: pngData, MIMEType: "image/png"},
			&mcp.AudioContent{Type: "audio", Data: wavData, MIMEType: "audio/wav"},
		},
		StructuredContent: map[string]any{"title": "Example Domain"},
	})
	msg := runMediaCode(t, mode, "r = shots.capture()\nprint(\"media:\", r[\"_media\"][0], r[\"_media\"][1])\nresult = r[\"title\"]")
	text := mediaResponseText(t, msg)
	if strings.Contains(text, pngData) || strings.Contains(text, wavData) || strings.Contains(text, "text copy") {
		t.Fatal("structured projection exposed encoded media or its text copy")
	}
	want := "media: " + schemas.MediaPlaceholder("image/png", len(pngData)) + " " + schemas.MediaPlaceholder("audio/wav", len(wavData))
	if !strings.Contains(text, want) || !strings.Contains(text, "Example Domain") {
		t.Fatalf("script did not read the structured value and its placeholders: %s", text)
	}
	if native := forwardedResult(msg); native == nil || len(native.Content) != 3 {
		t.Fatalf("forwarded %#v, want text, image and audio", native)
	}
}

func TestExecuteToolCodeWithholdsMediaHiddenByStructuredContent(t *testing.T) {
	for name, structured := range map[string]any{
		"non-object": []any{"a"},
		"key taken":  map[string]any{"_media": "server value"},
	} {
		t.Run(name, func(t *testing.T) {
			mode, _ := mediaMode(t, &mcp.CallToolResult{
				Content:           []mcp.Content{mcp.ImageContent{Type: "image", Data: pngData, MIMEType: "image/png"}},
				StructuredContent: structured,
			})
			msg := runMediaCode(t, mode, "result = shots.capture()\nprint(\"finished\")")
			if native := forwardedResult(msg); native != nil {
				t.Fatalf("media absent from the hook projection was forwarded: %#v", native)
			}
			text := mediaResponseText(t, msg)
			if !strings.Contains(text, "Note: 1 media block(s) from nested tool results were not attached") || strings.Contains(text, "Attached media") || strings.Contains(text, pngData) {
				t.Fatalf("withheld media was not reported: %s", text)
			}
		})
	}
}

// A capture whose media cannot be named still produced something: the run succeeds and says so.
func TestExecuteToolCodeReportsWithheldMediaFromMediaOnlyRun(t *testing.T) {
	mode, _ := mediaMode(t, &mcp.CallToolResult{
		Content:           []mcp.Content{mcp.ImageContent{Type: "image", Data: pngData, MIMEType: "image/png"}},
		StructuredContent: []any{"a"},
	})
	msg := runMediaCode(t, mode, "shots.capture()")
	if msg.IsError != nil && *msg.IsError {
		t.Fatalf("media-only run with withheld media was marked as an error: %s", mediaResponseText(t, msg))
	}
	want := "Execution completed successfully.\nNote: 1 media block(s) from nested tool results were not attached because the result's structuredContent could not name them under _media."
	if text := mediaResponseText(t, msg); text != want {
		t.Fatalf("reply = %q, want %q", text, want)
	}
}

// Outside the gateway nothing is collected, so nothing is reported as withheld either.
func TestExecuteToolCodeOutsideGatewayReportsNoWithheldMedia(t *testing.T) {
	mode, _ := mediaMode(t, &mcp.CallToolResult{
		Content:           []mcp.Content{mcp.ImageContent{Type: "image", Data: pngData, MIMEType: "image/png"}},
		StructuredContent: []any{"a"},
	})
	msg := runMediaCodeIn(t, schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), mode, "result = shots.capture()")
	if text := mediaResponseText(t, msg); strings.Contains(text, "Note:") || strings.Contains(text, "Attached media") {
		t.Fatalf("non-gateway reply mentions media: %s", text)
	}
}

func TestExecuteToolCodeWithholdsMediaRedactedByPostHook(t *testing.T) {
	for _, structured := range []bool{false, true} {
		name := "content"
		if structured {
			name = "structured"
		}
		t.Run(name, func(t *testing.T) {
			for name, rewrite := range mediaRewrites() {
				t.Run(name, func(t *testing.T) {
					result := &mcp.CallToolResult{Content: []mcp.Content{
						mcp.NewTextContent("secret"),
						mcp.ImageContent{Type: "image", Data: pngData, MIMEType: "image/png"},
					}}
					if structured {
						result.StructuredContent = map[string]any{"title": "secret"}
					}
					mode, manager := mediaMode(t, result)
					manager.postHook = func(resp *schemas.BifrostMCPResponse) {
						text := mediaResponseText(t, resp.ChatMessage)
						if strings.Contains(text, pngData) || !strings.Contains(text, schemas.MediaPlaceholder("image/png", len(pngData))) {
							t.Fatal("post-hook did not receive the media placeholder")
						}
						if forwardedResult(resp.ChatMessage) == nil {
							t.Fatal("nested native result was not registered before post-hooks")
						}
						resp.ChatMessage = rewrite(resp.ChatMessage)
					}
					msg := runMediaCode(t, mode, "result = shots.capture()")
					if native := forwardedResult(msg); native != nil {
						t.Fatalf("media survived a redacting post-hook: %#v", native)
					}
					if text := mediaResponseText(t, msg); !strings.Contains(text, "[redacted]") || strings.Contains(text, "Attached media") {
						t.Fatalf("redacted projection changed: %s", text)
					}
				})
			}
		})
	}
}

func TestExecuteToolCodeForwardsOnlyMediaNamedBeforePostHooks(t *testing.T) {
	imageName := schemas.MediaPlaceholder("image/png", len(pngData))
	for name, tc := range map[string]struct {
		mutate  func(*mcp.CallToolResult)
		forward bool
	}{
		"unchanged": {mutate: func(*mcp.CallToolResult) {}, forward: true},
		"appended media": {mutate: func(native *mcp.CallToolResult) {
			native.Content = append(native.Content, mcp.AudioContent{Type: "audio", Data: wavData, MIMEType: "audio/wav"})
		}},
		"replaced media": {mutate: func(native *mcp.CallToolResult) {
			native.Content[1] = mcp.ImageContent{Type: "image", Data: wavData, MIMEType: "image/png"}
		}},
		"removed media": {mutate: func(native *mcp.CallToolResult) {
			native.Content = native.Content[:1]
		}},
	} {
		t.Run(name, func(t *testing.T) {
			mode, manager := mediaMode(t, &mcp.CallToolResult{Content: []mcp.Content{
				mcp.NewTextContent("captured"),
				mcp.ImageContent{Type: "image", Data: pngData, MIMEType: "image/png"},
			}})
			manager.postHook = func(resp *schemas.BifrostMCPResponse) {
				native := forwardedResult(resp.ChatMessage)
				if native == nil {
					t.Fatal("nested native result was not registered before post-hooks")
				}
				text := mediaResponseText(t, resp.ChatMessage)
				tc.mutate(native)
				if forwardedResult(resp.ChatMessage) == nil || mediaResponseText(t, resp.ChatMessage) != text {
					t.Fatal("the mutation changed the hook-visible text")
				}
			}
			msg := runMediaCode(t, mode, "result = shots.capture()")
			native := forwardedResult(msg)
			if !tc.forward {
				if native != nil {
					t.Fatalf("media the placeholders never named was forwarded: %#v", native)
				}
				return
			}
			if native == nil || len(native.Content) != 2 {
				t.Fatalf("forwarded %#v, want the reply text and the named image", native)
			}
			if image, ok := native.Content[1].(mcp.ImageContent); !ok || image.Data != pngData {
				t.Fatalf("image block = %#v", native.Content[1])
			}
			if text := mediaResponseText(t, msg); !strings.Contains(text, "Attached media: "+imageName) {
				t.Fatalf("reply does not name the attached media: %s", text)
			}
		})
	}
}

func TestExecuteToolCodeReplyMediaWithheldWhenReplyTextRewritten(t *testing.T) {
	for name, rewrite := range mediaRewrites() {
		t.Run(name, func(t *testing.T) {
			mode, _ := mediaMode(t, &mcp.CallToolResult{Content: []mcp.Content{
				mcp.ImageContent{Type: "image", Data: pngData, MIMEType: "image/png"},
			}})
			msg := runMediaCode(t, mode, "result = shots.capture()")
			if forwardedResult(msg) == nil {
				t.Fatal("expected media on the unmodified reply")
			}
			msg = rewrite(msg)
			if native := forwardedResult(msg); native != nil {
				t.Fatalf("reply media survived an outer rewrite: %#v", native)
			}
		})
	}
}

func TestExecuteToolCodeWithoutMediaKeepsTextResult(t *testing.T) {
	for _, gateway := range []bool{false, true} {
		mode, _ := mediaMode(t, mcp.NewToolResultText("plain"))
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		ctx.SetValue(schemas.BifrostContextKeyIsMCPGateway, gateway)
		msg := runMediaCodeIn(t, ctx, mode, "result = shots.capture()")
		if native := forwardedResult(msg); native != nil {
			t.Fatalf("text-only run carries a native result: %#v", native)
		}
		if text := mediaResponseText(t, msg); text != "Execution completed successfully.\nReturn value: \"plain\"" {
			t.Fatalf("text-only reply changed: %s", text)
		}
	}
}

func TestExecuteToolCodeWithholdsMediaFromFailedRun(t *testing.T) {
	for name, code := range map[string]string{
		"runtime failure": "r = shots.capture()\nfail(\"stop\")",
	} {
		t.Run(name, func(t *testing.T) {
			mode, _ := mediaMode(t, &mcp.CallToolResult{Content: []mcp.Content{
				mcp.ImageContent{Type: "image", Data: pngData, MIMEType: "image/png"},
			}})
			msg := runMediaCode(t, mode, code)
			if native := forwardedResult(msg); native != nil {
				t.Fatalf("failed run forwarded media: %#v", native)
			}
			if msg.IsError == nil || !*msg.IsError {
				t.Fatal("failed run lost its error flag")
			}
			if text := mediaResponseText(t, msg); strings.Contains(text, "Attached media") || strings.Contains(text, pngData) {
				t.Fatal("failed run exposed media")
			}
		})
	}
}

func TestExecuteToolCodeForwardsMediaFromMediaOnlyRun(t *testing.T) {
	mode, _ := mediaMode(t, &mcp.CallToolResult{Content: []mcp.Content{
		mcp.ImageContent{Type: "image", Data: pngData, MIMEType: "image/png"},
	}})
	msg := runMediaCode(t, mode, "shots.capture()")
	if msg.IsError != nil && *msg.IsError {
		t.Fatalf("media-only run was marked as an error: %s", mediaResponseText(t, msg))
	}
	want := "Execution completed successfully.\nAttached media: " + schemas.MediaPlaceholder("image/png", len(pngData))
	if text := mediaResponseText(t, msg); text != want {
		t.Fatalf("media-only reply = %q, want %q", text, want)
	}
	native := forwardedResult(msg)
	if native == nil || len(native.Content) != 2 {
		t.Fatalf("forwarded %#v, want text and image", native)
	}
	if image, ok := native.Content[1].(mcp.ImageContent); !ok || image.Data != pngData {
		t.Fatalf("image block = %#v", native.Content[1])
	}
}

func TestExecuteToolCodeWithholdsNestedErrorMedia(t *testing.T) {
	for _, clearFlag := range []bool{false, true} {
		mode, manager := mediaMode(t, &mcp.CallToolResult{
			IsError: true,
			Content: []mcp.Content{
				mcp.NewTextContent("camera offline"),
				mcp.ImageContent{Type: "image", Data: pngData, MIMEType: "image/png"},
			},
		})
		manager.postHook = func(resp *schemas.BifrostMCPResponse) {
			if resp.ChatMessage.IsError == nil || !*resp.ChatMessage.IsError {
				t.Fatal("nested result lost its error flag before post-hooks")
			}
			if native := forwardedResult(resp.ChatMessage); native == nil || !native.IsError {
				t.Fatal("nested native result lost its error flag")
			}
			if clearFlag {
				resp.ChatMessage.IsError = schemas.Ptr(false)
			}
		}
		msg := runMediaCode(t, mode, "r = shots.capture()\nif hasattr(r, \"error\"):\n    result = r.error\nelse:\n    result = r")
		if native := forwardedResult(msg); native != nil {
			t.Fatalf("nested error forwarded media: %#v", native)
		}
		if msg.IsError != nil && *msg.IsError {
			t.Fatal("handled nested error changed the successful run's error flag")
		}
		if text := mediaResponseText(t, msg); !strings.Contains(text, "camera offline") {
			t.Fatalf("nested error was lost: %s", text)
		}
	}
}

// Eligibility is fixed before post-hooks: a hook that clears the error flags on both the
// message and the native result can recover the text, but not the failed call's media.
func TestExecuteToolCodeWithholdsNestedErrorMediaAfterHookClearsNativeFlag(t *testing.T) {
	mode, manager := mediaMode(t, &mcp.CallToolResult{
		IsError: true,
		Content: []mcp.Content{
			mcp.NewTextContent("camera offline"),
			mcp.ImageContent{Type: "image", Data: pngData, MIMEType: "image/png"},
		},
	})
	manager.postHook = func(resp *schemas.BifrostMCPResponse) {
		native := forwardedResult(resp.ChatMessage)
		if native == nil || !native.IsError {
			t.Fatal("nested native result lost its error flag before post-hooks")
		}
		resp.ChatMessage.IsError = schemas.Ptr(false)
		native.IsError = false
	}
	msg := runMediaCode(t, mode, "result = shots.capture()")
	if native := forwardedResult(msg); native != nil {
		t.Fatalf("media from an upstream error was forwarded after a hook cleared its flags: %#v", native)
	}
	if text := mediaResponseText(t, msg); !strings.Contains(text, "camera offline") || strings.Contains(text, "Attached media") {
		t.Fatalf("recovered text changed: %s", text)
	}
}

// Media the projection could not name stays withheld when a post-hook clears the structured
// value but leaves the text alone.
func TestExecuteToolCodeWithholdsUnnamedMediaAfterHookClearsStructuredContent(t *testing.T) {
	for name, structured := range map[string]any{
		"non-object": []any{"a"},
		"key taken":  map[string]any{"_media": "server value"},
	} {
		t.Run(name, func(t *testing.T) {
			mode, manager := mediaMode(t, &mcp.CallToolResult{
				Content:           []mcp.Content{mcp.ImageContent{Type: "image", Data: pngData, MIMEType: "image/png"}},
				StructuredContent: structured,
			})
			manager.postHook = func(resp *schemas.BifrostMCPResponse) {
				native := forwardedResult(resp.ChatMessage)
				if native == nil {
					t.Fatal("nested native result was not registered before post-hooks")
				}
				native.StructuredContent = nil
			}
			msg := runMediaCode(t, mode, "result = shots.capture()")
			if native := forwardedResult(msg); native != nil {
				t.Fatalf("media the projection never named was forwarded: %#v", native)
			}
			if text := mediaResponseText(t, msg); !strings.Contains(text, "Note: 1 media block(s) from nested tool results were not attached") {
				t.Fatalf("withheld media was not reported: %s", text)
			}
		})
	}
}

func TestExecuteToolCodeBoundsForwardedMedia(t *testing.T) {
	const blockLimit = 20
	for _, multipleCalls := range []bool{false, true} {
		content := []mcp.Content{mcp.ImageContent{Type: "image", Data: pngData, MIMEType: "image/png"}}
		code := "for i in range(23):\n    shots.capture()\nresult = i"
		if !multipleCalls {
			for range blockLimit + 2 {
				content = append(content, content[0])
			}
			code = "result = len(shots.capture())"
		}
		mode, _ := mediaMode(t, &mcp.CallToolResult{Content: content})
		msg := runMediaCode(t, mode, code)
		native := forwardedResult(msg)
		if native == nil || len(native.Content) != blockLimit+1 {
			t.Fatalf("forwarded %#v, want %d media blocks plus text", native, blockLimit)
		}
		if text := mediaResponseText(t, msg); !strings.Contains(text, "3 media block(s)") {
			t.Fatalf("dropped media not reported: %s", text)
		}
	}
}

func TestExecuteToolCodeBoundsForwardedMediaBytes(t *testing.T) {
	const byteLimit = 20 << 20
	for _, tc := range []struct {
		name string
		size int
		kept int
	}{
		{name: "exact encoded limit", size: byteLimit / 2, kept: 2},
		{name: "aggregate encoded limit", size: byteLimit/2 + 1, kept: 1},
		{name: "single oversized block", size: byteLimit + 1, kept: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := strings.Repeat("A", tc.size)
			mode, _ := mediaMode(t, &mcp.CallToolResult{Content: []mcp.Content{
				mcp.ImageContent{Type: "image", Data: data, MIMEType: "image/png"},
				mcp.AudioContent{Type: "audio", Data: "", MIMEType: "audio/wav"},
			}})
			// Three near-limit round trips need the normal budget under race instrumentation.
			mode.StoreToolExecutionTimeoutForTest(schemas.DefaultToolExecutionTimeout)
			msg := runMediaCode(t, mode, "shots.capture()\nshots.capture()\nshots.capture()\nresult = \"finished\"")
			native := forwardedResult(msg)
			if tc.kept == 0 {
				if native != nil {
					t.Fatal("oversized media was forwarded")
				}
			} else {
				if native == nil || len(native.Content) != tc.kept+1 {
					t.Fatalf("forwarded %#v, want %d media blocks plus text", native, tc.kept)
				}
				for _, block := range native.Content[1:] {
					if image, ok := block.(mcp.ImageContent); !ok || image.Data != data {
						t.Fatal("forwarded media was changed")
					}
				}
			}
			want := map[int]string{0: "3 media block(s)", 1: "2 media block(s)", 2: "1 media block(s)"}[tc.kept]
			if text := mediaResponseText(t, msg); !strings.Contains(text, want) || strings.Contains(text, data) {
				t.Fatalf("encoded-byte drops were not reported safely: %s", codemode.TruncateDiagnostic(text))
			}
		})
	}
}

func TestExecuteToolCodeForwardsMediaFromMultipleNestedCalls(t *testing.T) {
	calls := []struct{ image, audio string }{{"Zmlyc3QtaW1hZ2U=", "Zmlyc3QtYXVkaW8="}, {"c2Vjb25kLWltYWdl", "c2Vjb25kLWF1ZGlv"}}
	call := 0
	mode, _ := mediaModeFunc(t, func() *mcp.CallToolResult {
		payload := calls[call%len(calls)]
		call++
		return &mcp.CallToolResult{Content: []mcp.Content{
			mcp.ImageContent{Type: "image", Data: payload.image, MIMEType: "image/png"},
			&mcp.AudioContent{Type: "audio", Data: payload.audio, MIMEType: "audio/wav"},
		}}
	})
	msg := runMediaCode(t, mode, "result = [shots.capture(), shots.capture()]")
	native := forwardedResult(msg)
	if native == nil || len(native.Content) != 5 {
		t.Fatalf("forwarded %#v, want text plus both calls' image/audio blocks", native)
	}
	for i, payload := range calls {
		index := 1 + 2*i
		if image, ok := native.Content[index].(mcp.ImageContent); !ok || image.Data != payload.image {
			t.Fatalf("image block %d = %#v, want call %d's image", index, native.Content[index], i+1)
		}
		if audio, ok := native.Content[index+1].(mcp.AudioContent); !ok || audio.Data != payload.audio {
			t.Fatalf("audio block %d = %#v, want call %d's audio", index+1, native.Content[index+1], i+1)
		}
	}
}

func newOutputTestMode(t *testing.T) *codemode.Host {
	t.Helper()
	return newGithubCodeMode(map[string]string{"search_repos": "Search repositories by query."})
}

// newGithubCodeMode binds one code-mode server, github, serving a tool per
// name with the given description.
func newGithubCodeMode(descriptions map[string]string) *codemode.Host {
	mode := starlarkcm.NewStarlarkCodeMode(&codemcp.CodeModeConfig{
		BindingLevel:         schemas.CodeModeBindingLevelServer,
		ToolExecutionTimeout: time.Second,
	}, nil)
	tools := make([]schemas.ChatTool, 0, len(descriptions))
	for name, desc := range descriptions {
		tools = append(tools, schemas.ChatTool{Function: &schemas.ChatToolFunction{Name: name, Description: schemas.Ptr(desc)}})
	}
	slices.SortFunc(tools, func(a, b schemas.ChatTool) int { return strings.Compare(a.Function.Name, b.Function.Name) })
	mode.SetClientManagerForTest(&testClientManager{
		clients: map[string]*schemas.MCPClientState{
			"github": {
				Name: "github",
				ExecutionConfig: &schemas.MCPClientConfig{
					Name:             "github",
					IsCodeModeClient: true,
				},
			},
		},
		tools: map[string][]schemas.ChatTool{"github": tools},
	})
	return mode
}

func outputToolCall(t *testing.T, name string, args map[string]interface{}) schemas.ChatAssistantMessageToolCall {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	return schemas.ChatAssistantMessageToolCall{
		ID:       schemas.Ptr("call-" + name),
		Function: schemas.ChatAssistantMessageToolCallFunction{Name: schemas.Ptr(name), Arguments: string(raw)},
	}
}

// replyText returns a reader for a handler's (message, error) pair that fails
// the test unless the handler produced text content.
func replyText(t *testing.T) func(*schemas.ChatMessage, error) string {
	return func(msg *schemas.ChatMessage, err error) string {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		if msg == nil || msg.Content == nil || msg.Content.ContentStr == nil {
			t.Fatal("expected tool response content")
		}
		return *msg.Content.ContentStr
	}
}

// unfence returns the body of a reply that must be one Markdown code fence, so
// "#" comment lines are not rendered as headings by Markdown clients.
func unfence(t *testing.T, text, language string) string {
	t.Helper()
	open := "```" + language + "\n"
	if !strings.HasPrefix(text, open) || !strings.HasSuffix(text, "\n```") {
		t.Fatalf("expected a %q code fence, got:\n%s", language, text)
	}
	return strings.TrimSuffix(strings.TrimPrefix(text, open), "\n```")
}

// The header must state the exact number of lines the caller receives, so a
// model that trusts it never paginates past the end or misses the last line.
func TestReadToolFileReportsExactLineCountInFence(t *testing.T) {
	mode := newOutputTestMode(t)
	text := replyText(t)(mode.HandleReadToolFile(context.Background(), outputToolCall(t, "readToolFile", map[string]interface{}{"fileName": "servers/github.pyi"})))
	body := unfence(t, text, "python")
	lines := strings.Split(body, "\n")
	if want := fmt.Sprintf("# Total lines: %d (complete)", len(lines)); lines[0] != want {
		t.Fatalf("header = %q, want %q (body has %d lines)", lines[0], want, len(lines))
	}
	if !strings.Contains(body, "def search_repos(") {
		t.Fatalf("expected the tool signature, got:\n%s", body)
	}

	last := len(lines)
	sliced := replyText(t)(mode.HandleReadToolFile(context.Background(), outputToolCall(t, "readToolFile", map[string]interface{}{"fileName": "servers/github.pyi", "startLine": last, "endLine": last + 5})))
	if got := unfence(t, sliced, "python"); got != lines[last-1] {
		t.Fatalf("lines %d-%d = %q, want the last line %q", last, last+5, got, lines[last-1])
	}
}

func TestListAndDocsRepliesAreFenced(t *testing.T) {
	mode := newOutputTestMode(t)
	list := replyText(t)(mode.HandleListToolFiles(context.Background(), outputToolCall(t, "listToolFiles", map[string]interface{}{})))
	if body := unfence(t, list, "text"); !strings.Contains(body, "github.pyi") {
		t.Fatalf("expected the server file, got:\n%s", body)
	}
	docs := replyText(t)(mode.HandleGetToolDocs(context.Background(), outputToolCall(t, "getToolDocs", map[string]interface{}{"server": "github", "tool": "search_repos"})))
	if body := unfence(t, docs, "python"); !strings.Contains(body, "def search_repos(") {
		t.Fatalf("expected the tool docs, got:\n%s", body)
	}
}

// A description ending in a newline puts a blank line after its stub line. The
// header must still match the lines returned, and a slice that selects a blank
// line must return it.
func TestReadToolFileKeepsBlankLines(t *testing.T) {
	mode := newGithubCodeMode(map[string]string{"a_tool": "First.\n", "b_tool": "Second.\n"})
	read := func(args map[string]interface{}) string {
		args["fileName"] = "servers/github.pyi"
		return replyText(t)(mode.HandleReadToolFile(context.Background(), outputToolCall(t, "readToolFile", args)))
	}
	lines := strings.Split(unfence(t, read(map[string]interface{}{}), "python"), "\n")
	if want := fmt.Sprintf("# Total lines: %d (complete)", len(lines)); lines[0] != want {
		t.Fatalf("header = %q, want %q (body has %d lines)", lines[0], want, len(lines))
	}
	// blank is the 0-based index of the line after the a_tool stub.
	blank := slices.IndexFunc(lines, func(l string) bool { return strings.HasPrefix(l, "def a_tool(") }) + 1
	if blank < 1 || blank >= len(lines) || lines[blank] != "" {
		t.Fatalf("expected a blank line after the a_tool stub, got:\n%s", strings.Join(lines, "\n"))
	}
	// 1-based: lines[blank-1] is line blank, the blank line is line blank+1.
	if got := unfence(t, read(map[string]interface{}{"startLine": blank, "endLine": blank + 1}), "python"); got != lines[blank-1]+"\n" {
		t.Fatalf("lines %d-%d = %q, want %q", blank, blank+1, got, lines[blank-1]+"\n")
	}
	if got := unfence(t, read(map[string]interface{}{"startLine": blank + 1, "endLine": blank + 1}), "python"); got != "" {
		t.Fatalf("line %d = %q, want the blank line", blank+1, got)
	}
}

// A slice that includes line 1 must not carry the "(complete)" header: the
// tool description tells the caller to stop paginating on that header.
func TestReadToolFileSliceFromLineOneNamesItsRange(t *testing.T) {
	mode := newGithubCodeMode(map[string]string{"a_tool": "First.", "b_tool": "Second.", "c_tool": "Third."})
	read := func(args map[string]interface{}) []string {
		args["fileName"] = "servers/github.pyi"
		return strings.Split(unfence(t, replyText(t)(mode.HandleReadToolFile(context.Background(), outputToolCall(t, "readToolFile", args))), "python"), "\n")
	}
	full := read(map[string]interface{}{})
	if len(full) <= 3 {
		t.Fatalf("expected more than 3 lines, got:\n%s", strings.Join(full, "\n"))
	}
	got := read(map[string]interface{}{"startLine": 1, "endLine": 3})
	want := append([]string{fmt.Sprintf("# Lines 1-3 of %d", len(full))}, full[1:3]...)
	if !slices.Equal(got, want) {
		t.Fatalf("lines 1-3 = %q, want %q", got, want)
	}
}

// BenchmarkCodeModeDiscoveryReplies measures the successful listToolFiles,
// readToolFile and getToolDocs replies for a 40-tool server.
func BenchmarkCodeModeDiscoveryReplies(b *testing.B) {
	descriptions := make(map[string]string, 40)
	for i := range 40 {
		descriptions["tool_"+strconv.Itoa(i)] = "Look up records by id and return the matching rows. Supports paging."
	}
	mode := newGithubCodeMode(descriptions)
	ctx := context.Background()
	call := func(name, args string) schemas.ChatAssistantMessageToolCall {
		return schemas.ChatAssistantMessageToolCall{ID: schemas.Ptr("bench"), Function: schemas.ChatAssistantMessageToolCallFunction{Name: schemas.Ptr(name), Arguments: args}}
	}
	for _, bc := range []struct {
		name string
		run  func() (*schemas.ChatMessage, error)
	}{
		{"listToolFiles", func() (*schemas.ChatMessage, error) {
			return mode.HandleListToolFiles(ctx, call("listToolFiles", "{}"))
		}},
		{"readToolFile", func() (*schemas.ChatMessage, error) {
			return mode.HandleReadToolFile(ctx, call("readToolFile", `{"fileName":"servers/github.pyi"}`))
		}},
		{"getToolDocs", func() (*schemas.ChatMessage, error) {
			return mode.HandleGetToolDocs(ctx, call("getToolDocs", `{"server":"github","tool":"tool_7"}`))
		}},
	} {
		b.Run(bc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if msg, err := bc.run(); err != nil || msg == nil {
					b.Fatalf("%s failed: %v", bc.name, err)
				}
			}
		})
	}
}

// BenchmarkExecuteToolCodeDictReply measures a successful executeToolCode call through its
// handler, including the reply formatting and the JSON encoding of a dictionary result.
func BenchmarkExecuteToolCodeDictReply(b *testing.B) {
	mode := newGithubCodeMode(map[string]string{"search_repos": "Search repositories by query."})
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	call := schemas.ChatAssistantMessageToolCall{
		ID: schemas.Ptr("bench"),
		Function: schemas.ChatAssistantMessageToolCallFunction{
			Name:      schemas.Ptr("executeToolCode"),
			Arguments: `{"code":"result = {\"rows\": [{\"id\": i, \"name\": \"repo-\" + str(i), \"stars\": i * 7} for i in range(20)], \"total\": 20}"}`,
		},
	}
	b.ReportAllocs()
	for b.Loop() {
		if msg, err := mode.HandleExecuteToolCode(ctx, call); err != nil || msg == nil {
			b.Fatalf("executeToolCode failed: %v", err)
		}
	}
}

func TestExecuteToolCodeOutputIsCompact(t *testing.T) {
	mode := newOutputTestMode(t)
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

	ok := replyText(t)(mode.HandleExecuteToolCode(ctx, outputToolCall(t, "executeToolCode", map[string]interface{}{"code": "result = {\"b\": [1, 2], \"a\": \"x\"}"})))
	if !strings.Contains(ok, "Return value: {\"a\":\"x\",\"b\":[1,2]}") {
		t.Fatalf("expected a compact sorted JSON return value, got:\n%s", ok)
	}

	failed := replyText(t)(mode.HandleExecuteToolCode(ctx, outputToolCall(t, "executeToolCode", map[string]interface{}{"code": "fail(\"stop\")"})))
	if strings.Contains(failed, "Environment:") || !strings.HasSuffix(failed, "\n\nAvailable servers: github") {
		t.Fatalf("expected a one-line server footer, got:\n%s", failed)
	}
	// The footer names the servers, so no hint repeats the list.
	for _, code := range []string{"result = 1 // 0", "result = foo"} {
		reply := replyText(t)(mode.HandleExecuteToolCode(ctx, outputToolCall(t, "executeToolCode", map[string]interface{}{"code": code})))
		if strings.Count(reply, "github") != 1 || !strings.HasSuffix(reply, "\n\nAvailable servers: github") {
			t.Fatalf("%s: expected the server list once, in the footer, got:\n%s", code, reply)
		}
	}

	bare := starlarkcm.NewStarlarkCodeMode(nil, nil)
	bare.SetClientManagerForTest(&testClientManager{})
	none := replyText(t)(bare.HandleExecuteToolCode(ctx, outputToolCall(t, "executeToolCode", map[string]interface{}{"code": "fail(\"stop\")"})))
	if strings.Contains(none, "Available servers") || strings.Contains(none, "Environment:") {
		t.Fatalf("expected no server footer without servers, got:\n%s", none)
	}
}

// updateGolden rewrites the golden files from the current output instead of comparing.
var updateGolden = flag.Bool("update-golden", false, "rewrite testdata/golden from the current output")

// goldenCodeMode builds a Starlark code mode at level over one code mode server, github, with
// instructions and two tools, through the public API only.
func goldenCodeMode(level schemas.CodeModeBindingLevel) *codemode.Host {
	mode := starlarkcm.NewStarlarkCodeMode(&codemcp.CodeModeConfig{BindingLevel: level, ToolExecutionTimeout: time.Second}, nil)
	properties := schemas.NewOrderedMap()
	properties.Set("title", map[string]interface{}{"type": "string", "description": "Issue title"})
	properties.Set("labels", map[string]interface{}{"type": "array", "items": map[string]interface{}{"type": "string"}})
	properties.Set("state", map[string]interface{}{"type": "string", "enum": []interface{}{"open", "closed"}})
	manager := &testClientManager{
		clients: map[string]*schemas.MCPClientState{
			"github": {Name: "github", ExecutionConfig: &schemas.MCPClientConfig{ID: "github-id", Name: "github", IsCodeModeClient: true}},
		},
		tools: map[string][]schemas.ChatTool{"github": {
			{Function: &schemas.ChatToolFunction{
				Name:        "github-create_issue",
				Description: schemas.Ptr("Create an issue in a repository. Returns the new issue."),
				Parameters:  &schemas.ToolFunctionParameters{Type: "object", Properties: properties, Required: []string{"title"}},
			}},
			{Function: &schemas.ChatToolFunction{Name: "github-list-issues", Description: schemas.Ptr("List issues.")}},
		}},
		instructions: map[string]string{"github-id": "Always pass the repository owner.\nPrefer open issues."},
	}
	mode.SetDependencies(&codemcp.CodeModeDependencies{ClientManager: manager})
	return mode
}

// goldenCall runs one code mode tool call through ExecuteTool and returns its reply text,
// with "[error]" prepended when the reply is marked failed.
func goldenCall(t *testing.T, mode *codemode.Host, tool, args string) string {
	t.Helper()
	msg, err := mode.ExecuteTool(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), schemas.ChatAssistantMessageToolCall{
		ID:       schemas.Ptr("call-golden"),
		Function: schemas.ChatAssistantMessageToolCallFunction{Name: schemas.Ptr(tool), Arguments: args},
	})
	if err != nil {
		t.Fatalf("%s(%s): %v", tool, args, err)
	}
	text := *msg.Content.ContentStr
	if msg.ChatToolMessage != nil && msg.ChatToolMessage.IsError != nil && *msg.ChatToolMessage.IsError {
		text = "[error]\n" + text
	}
	return text
}

// goldenTools renders the four tool definitions as the model receives them.
func goldenTools(t *testing.T, mode *codemode.Host) string {
	t.Helper()
	var sb strings.Builder
	for _, tool := range mode.GetTools() {
		raw, err := schemas.MarshalSorted(tool)
		if err != nil {
			t.Fatal(err)
		}
		sb.Write(raw)
		sb.WriteString("\n")
	}
	return sb.String()
}

// TestCodeModeModelFacingTextIsUnchanged pins the text the model reads from code mode, the
// four tool definitions at both binding levels, a listing, a stub, a docs page and the error
// replies, byte for byte against text captured before the engine refactor.
func TestCodeModeModelFacingTextIsUnchanged(t *testing.T) {
	server := goldenCodeMode(schemas.CodeModeBindingLevelServer)
	tool := goldenCodeMode(schemas.CodeModeBindingLevelTool)
	cases := map[string]string{
		"tools-server.txt":          goldenTools(t, server),
		"tools-tool.txt":            goldenTools(t, tool),
		"list-server.txt":           goldenCall(t, server, codemcp.ToolTypeListToolFiles, `{}`),
		"list-tool.txt":             goldenCall(t, tool, codemcp.ToolTypeListToolFiles, `{}`),
		"read-server.txt":           goldenCall(t, server, codemcp.ToolTypeReadToolFile, `{"fileName":"servers/github.pyi"}`),
		"read-tool.txt":             goldenCall(t, tool, codemcp.ToolTypeReadToolFile, `{"fileName":"servers/github/create_issue.pyi"}`),
		"read-slice.txt":            goldenCall(t, server, codemcp.ToolTypeReadToolFile, `{"fileName":"servers/github.pyi","startLine":1,"endLine":3}`),
		"read-unknown-server.txt":   goldenCall(t, server, codemcp.ToolTypeReadToolFile, `{"fileName":"servers/gitlab.pyi"}`),
		"read-unknown-tool.txt":     goldenCall(t, tool, codemcp.ToolTypeReadToolFile, `{"fileName":"servers/github/close_issue.pyi"}`),
		"docs.txt":                  goldenCall(t, server, codemcp.ToolTypeGetToolDocs, `{"server":"github","tool":"create_issue"}`),
		"docs-unknown-tool.txt":     goldenCall(t, server, codemcp.ToolTypeGetToolDocs, `{"server":"github","tool":"close_issue"}`),
		"execute-no-data.txt":       goldenCall(t, server, codemcp.ToolTypeExecuteToolCode, `{"code":"x = 1"}`),
		"execute-result.txt":        goldenCall(t, server, codemcp.ToolTypeExecuteToolCode, `{"code":"print(\"hi\")\nresult = {\"a\": [1, 2]}"}`),
		"execute-syntax-error.txt":  goldenCall(t, server, codemcp.ToolTypeExecuteToolCode, `{"code":"try:\n    x = 1\nexcept:\n    pass"}`),
		"execute-runtime-error.txt": goldenCall(t, server, codemcp.ToolTypeExecuteToolCode, `{"code":"r = {}\nx = r[\"missing\"]"}`),
	}
	dir := filepath.Join("testdata", "golden")
	for name, got := range cases {
		path := filepath.Join(dir, name)
		if *updateGolden {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
				t.Fatal(err)
			}
			continue
		}
		want, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got != string(want) {
			t.Errorf("%s changed.\n--- want\n%s\n--- got\n%s", name, want, got)
		}
	}
}

// chargeRecorder is a Budget that records each charge, refusing every one when refuse is set.
type chargeRecorder struct {
	charged []int
	refuse  bool
}

// Charge records size and refuses it when refuse is set.
func (r *chargeRecorder) Charge(size int) error {
	r.charged = append(r.charged, size)
	if r.refuse {
		return errors.New("budget spent")
	}
	return nil
}

// chargingEngine is the Starlark engine with Run replaced: one nested call to shots.capture, with
// budget as the call's Charge, whose error the run reports.
type chargingEngine struct {
	codemode.Engine
	budget *chargeRecorder
}

// Run makes the one nested call and reports its error, or a result.
func (e chargingEngine) Run(ctx context.Context, run codemode.Run) codemode.Result {
	if _, err := run.Call(ctx, codemode.ToolCall{Server: "shots", Tool: "shots-capture", Args: map[string]interface{}{}, Log: func(string) {}, Charge: e.budget}); err != nil {
		return codemode.Failure(err.Error())
	}
	return codemode.Result{HasResult: true, Result: "ok"}
}

// TestHostChargesANestedToolResultToTheRun checks that a nested tool result within max_value_bytes
// is charged to the budget the engine passed with the call, through the host's own call path,
// and that a refused charge fails the call.
func TestHostChargesANestedToolResultToTheRun(t *testing.T) {
	for _, refuse := range []bool{false, true} {
		media, _ := mediaMode(t, &mcp.CallToolResult{Content: []mcp.Content{mcp.NewTextContent("hello")}})
		budget := &chargeRecorder{refuse: refuse}
		mode := codemode.New(&codemcp.CodeModeConfig{BindingLevel: schemas.CodeModeBindingLevelServer, ToolExecutionTimeout: 5 * time.Second}, nil, chargingEngine{Engine: starlarkcm.Engine(), budget: budget})
		mode.SetClientManagerForTest(media.ClientManagerForTest())
		result := mode.ExecuteCode(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), "run")
		if !slices.Equal(budget.charged, []int{len("hello")}) {
			t.Fatalf("refuse=%v: charged %v, want [%d]", refuse, budget.charged, len("hello"))
		}
		if failed := result.Errors != nil && strings.Contains(result.Errors.Message, "budget spent"); failed != refuse {
			t.Fatalf("refuse=%v: result %+v", refuse, result.Errors)
		}
	}
}

// publicReasonEngine is the Starlark engine with Run replaced: one nested call to shots.capture,
// whose error it reports as an engine that shows a model only public text does.
type publicReasonEngine struct{ codemode.Engine }

// Run makes the one nested call and reports what a model may see of its error.
func (publicReasonEngine) Run(ctx context.Context, run codemode.Run) codemode.Result {
	value, err := run.Call(ctx, codemode.ToolCall{Server: "shots", Tool: "shots-capture", Args: map[string]interface{}{}, Log: func(string) {}})
	var public *codemode.PublicError
	var upstream *codemode.UpstreamError
	switch {
	case err == nil:
		return codemode.Failure(fmt.Sprintf("result: %v", value))
	case errors.As(err, &public):
		return codemode.Failure(public.Message)
	case errors.As(err, &upstream):
		return codemode.Failure(upstream.PublicMessage())
	}
	return codemode.Failure("unexpected: " + fmt.Sprint(err))
}

// failWith is a pipeline error whose message and error are both msg, as a hook that replaces an error.
func failWith(msg string) *schemas.BifrostError {
	return &schemas.BifrostError{Error: &schemas.ErrorField{Message: msg, Error: errors.New(msg)}}
}

// pipelineCases are the plugin outcomes around a nested call: whether the upstream answers, what the
// hooks do with the op, and the message the engine must get (a result is "result: <text>").
func pipelineCases() []struct {
	name, want string
	upstreamOK bool
	hooks      func(op func() (*schemas.BifrostMCPResponse, error)) (*schemas.BifrostMCPResponse, *schemas.BifrostError)
} {
	const private = "tool call failed for shots.capture: the upstream call failed"
	rewrite := func(edit func(string) string) func(func() (*schemas.BifrostMCPResponse, error)) (*schemas.BifrostMCPResponse, *schemas.BifrostError) {
		return func(op func() (*schemas.BifrostMCPResponse, error)) (*schemas.BifrostMCPResponse, *schemas.BifrostError) {
			resp, err := op()
			if err != nil {
				return nil, failWith(edit(err.Error()))
			}
			return resp, nil
		}
	}
	return []struct {
		name, want string
		upstreamOK bool
		hooks      func(op func() (*schemas.BifrostMCPResponse, error)) (*schemas.BifrostMCPResponse, *schemas.BifrostError)
	}{
		{"error passed on in own words", private, false, func(op func() (*schemas.BifrostMCPResponse, error)) (*schemas.BifrostMCPResponse, *schemas.BifrostError) {
			_, err := op()
			return nil, &schemas.BifrostError{Error: &schemas.ErrorField{Message: "the plugin's own reason", Error: err}}
		}},
		{"replaced with the whole diagnostic", private, false, rewrite(func(m string) string { return "plugin note: " + m })},
		{"replaced with a shortened multiline rewrite", private, false, rewrite(func(m string) string {
			_, tail, _ := strings.Cut(m, "dial ")
			return "upstream refused:\n  " + strings.ReplaceAll(tail, ": ", "\n  ")
		})},
		{"replaced in own words after an upstream failure", private, false, rewrite(func(string) string { return "the plugin's own reason" })},
		{"pre-hook denial", "denied by policy", true, func(func() (*schemas.BifrostMCPResponse, error)) (*schemas.BifrostMCPResponse, *schemas.BifrostError) {
			return nil, failWith("denied by policy")
		}},
		{"post-hook error on a successful call", "result rejected by policy", true, func(op func() (*schemas.BifrostMCPResponse, error)) (*schemas.BifrostMCPResponse, *schemas.BifrostError) {
			if _, err := op(); err != nil {
				return nil, failWith("unexpected op error: " + err.Error())
			}
			return nil, failWith("result rejected by policy")
		}},
		{"post-hook recovery after an upstream failure", "result: recovered", false, func(op func() (*schemas.BifrostMCPResponse, error)) (*schemas.BifrostMCPResponse, *schemas.BifrostError) {
			if _, err := op(); err == nil {
				return nil, failWith("the upstream call did not fail")
			}
			return &schemas.BifrostMCPResponse{ChatMessage: &schemas.ChatMessage{Role: schemas.ChatMessageRoleTool, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("recovered")}}}, nil
		}},
	}
}

// TestExecuteToolCodeKeepsTheUpstreamTextOutOfARewrittenFailure checks the plugin pipeline's effect on
// what an engine is shown of a nested call: after an upstream failure, any error a hook returns gives
// the host's fixed public reason, never the hook's text, which may carry the upstream's diagnostic in
// any form; a hook that recovers supplies its response; an error a hook authors with no failure under
// it (a pre-hook denial, a post-hook refusing a successful result) is public as written.
func TestExecuteToolCodeKeepsTheUpstreamTextOutOfARewrittenFailure(t *testing.T) {
	for _, tc := range pipelineCases() {
		media, manager := mediaModeFunc(t, func() *mcp.CallToolResult {
			if tc.upstreamOK {
				return &mcp.CallToolResult{Content: []mcp.Content{mcp.NewTextContent("fine")}}
			}
			return nil
		})
		manager.hooks = tc.hooks
		mode := codemode.New(&codemcp.CodeModeConfig{BindingLevel: schemas.CodeModeBindingLevelServer, ToolExecutionTimeout: 5 * time.Second}, nil, publicReasonEngine{starlarkcm.Engine()})
		mode.SetClientManagerForTest(media.ClientManagerForTest())
		result := mode.ExecuteCode(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), "run")
		if result.Errors == nil || result.Errors.Message != tc.want {
			t.Fatalf("%s: want %q, got %+v", tc.name, tc.want, result.Errors)
		}
	}
}
