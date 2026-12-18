//go:build !tinygo && !wasm

package quickjs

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
	"runtime/debug"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/maximhq/bifrost/core/internal/codemodeconformance"
	codemcp "github.com/maximhq/bifrost/core/mcp"
	"github.com/maximhq/bifrost/core/mcp/codemode"
	starlarkcm "github.com/maximhq/bifrost/core/mcp/codemode/starlark"
	"github.com/maximhq/bifrost/core/schemas"
)

// updateGolden rewrites the golden files from the current output instead of comparing.
var updateGolden = flag.Bool("update-golden", false, "rewrite testdata/golden from the current output")

type testClientManager struct {
	perClientCap       int
	clients            map[string]*schemas.MCPClientState
	tools              map[string][]schemas.ChatTool
	instructions       map[string]string            // client ID -> instructions every caller sees
	callerInstructions map[string]map[string]string // caller -> client ID -> that caller's own instructions
	acquireConn        func(*schemas.BifrostContext, *schemas.MCPClientState) (*client.Client, func(), error)
	rewrite            func(*schemas.BifrostError) *schemas.BifrostError // a post-hook's change to a failed call
}

// testCallerKey names the caller on a test context for testClientManager.
type testCallerKey struct{}

// GetClientForTool is the fake manager's answer for its fixed clients and tools.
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

// GetClientByName is the fake manager's answer for its fixed clients and tools.
func (m *testClientManager) GetClientByName(clientName string) *schemas.MCPClientState {
	return m.clients[clientName]
}

// GetToolsForClient is the fake manager's answer for its fixed clients and tools.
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

// GetInstructionsForClient is the fake manager's answer for its fixed clients and tools.
func (m *testClientManager) GetInstructionsForClient(ctx context.Context, clientID string) string {
	if caller, ok := ctx.Value(testCallerKey{}).(string); ok {
		if text, ok := m.callerInstructions[caller][clientID]; ok {
			return text
		}
	}
	return m.instructions[clientID]
}

// GetToolPerClient is the fake manager's answer for its fixed clients and tools.
func (m *testClientManager) GetToolPerClient(ctx context.Context) map[string][]schemas.ChatTool {
	return m.tools
}

// GetCallerDiscovery serves the fake's tools, with no connect tools or instructions.
func (m *testClientManager) GetCallerDiscovery(ctx context.Context, _ bool) codemcp.CallerDiscovery {
	return codemcp.CallerDiscovery{ToolsPerClient: m.GetToolPerClient(ctx)}
}

// ConnectToolClient is the fake manager's answer for its fixed clients and tools.
func (m *testClientManager) ConnectToolClient(context.Context, string) *schemas.MCPClientState {
	return nil
}

// InstructionCaps is the fake manager's answer for its fixed clients and tools.
func (m *testClientManager) InstructionCaps() codemcp.InstructionCaps {
	return codemcp.InstructionCaps{PerClient: m.perClientCap}
}

// GetPluginPipeline is the fake manager's answer for its fixed clients and tools.
func (m *testClientManager) GetPluginPipeline() codemcp.PluginPipeline {
	return nil
}

// ReleasePluginPipeline is the fake manager's answer for its fixed clients and tools.
func (m *testClientManager) ReleasePluginPipeline(pipeline codemcp.PluginPipeline) {}

// AcquireClientConn is the fake manager's answer for its fixed clients and tools.
func (m *testClientManager) AcquireClientConn(ctx *schemas.BifrostContext, state *schemas.MCPClientState) (*client.Client, func(), error) {
	if m.acquireConn != nil {
		return m.acquireConn(ctx, state)
	}
	return nil, func() {}, nil
}

// ReconnectClient is the fake manager's answer for its fixed clients and tools.
func (m *testClientManager) ReconnectClient(id string) error { return nil }

// AwaitReconnect is the fake manager's answer for its fixed clients and tools.
func (m *testClientManager) AwaitReconnect(clientID string, budget time.Duration) (bool, error) {
	return false, nil
}

// RunWithPluginPipeline is the fake manager's answer for its fixed clients and tools.
func (m *testClientManager) RunWithPluginPipeline(ctx *schemas.BifrostContext, req *schemas.BifrostMCPRequest, op codemcp.MCPOpFunc) (*schemas.BifrostMCPResponse, *schemas.BifrostError) {
	resp, err := op(req)
	if err != nil {
		// As the real pipeline does, the error is kept beside its message.
		failed := &schemas.BifrostError{Error: &schemas.ErrorField{Message: err.Error(), Error: err}}
		if m.rewrite != nil {
			failed = m.rewrite(failed)
		}
		return nil, failed
	}
	return resp, nil
}

// goldenCodeMode builds a JavaScript code mode at level over one code mode server, github, with
// instructions and two tools.
func goldenCodeMode(level schemas.CodeModeBindingLevel) *codemode.Host {
	mode := codemode.New(&codemcp.CodeModeConfig{BindingLevel: level, ToolExecutionTimeout: time.Second, Language: schemas.CodeModeLanguageJavaScript}, nil, Engine())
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

// goldenCall runs one code mode tool call and returns its reply text, "[error]" first when failed.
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

// goldenText is every model-facing text of JavaScript code mode, by golden file name.
func goldenText(t *testing.T) map[string]string {
	server := goldenCodeMode(schemas.CodeModeBindingLevelServer)
	tool := goldenCodeMode(schemas.CodeModeBindingLevelTool)
	return map[string]string{
		"tools-server.txt":          goldenTools(t, server),
		"tools-tool.txt":            goldenTools(t, tool),
		"list-server.txt":           goldenCall(t, server, codemcp.ToolTypeListToolFiles, `{}`),
		"list-tool.txt":             goldenCall(t, tool, codemcp.ToolTypeListToolFiles, `{}`),
		"read-server.txt":           goldenCall(t, server, codemcp.ToolTypeReadToolFile, `{"fileName":"servers/github.d.ts"}`),
		"read-tool.txt":             goldenCall(t, tool, codemcp.ToolTypeReadToolFile, `{"fileName":"servers/github/create_issue.d.ts"}`),
		"read-slice.txt":            goldenCall(t, server, codemcp.ToolTypeReadToolFile, `{"fileName":"servers/github.d.ts","startLine":1,"endLine":3}`),
		"read-unknown-server.txt":   goldenCall(t, server, codemcp.ToolTypeReadToolFile, `{"fileName":"servers/gitlab.d.ts"}`),
		"read-unknown-tool.txt":     goldenCall(t, tool, codemcp.ToolTypeReadToolFile, `{"fileName":"servers/github/close_issue.d.ts"}`),
		"docs.txt":                  goldenCall(t, server, codemcp.ToolTypeGetToolDocs, `{"server":"github","tool":"create_issue"}`),
		"docs-unknown-tool.txt":     goldenCall(t, server, codemcp.ToolTypeGetToolDocs, `{"server":"github","tool":"close_issue"}`),
		"execute-no-data.txt":       goldenCall(t, server, codemcp.ToolTypeExecuteToolCode, `{"code":"const x = 1"}`),
		"execute-result.txt":        goldenCall(t, server, codemcp.ToolTypeExecuteToolCode, `{"code":"console.log(\"hi\")\nreturn {a: [1, 2], none: null}"}`),
		"execute-syntax-error.txt":  goldenCall(t, server, codemcp.ToolTypeExecuteToolCode, `{"code":"const x = (\nreturn x"}`),
		"execute-runtime-error.txt": goldenCall(t, server, codemcp.ToolTypeExecuteToolCode, `{"code":"const r = {}\nreturn r.missing.key"}`),
		"execute-not-defined.txt":   goldenCall(t, server, codemcp.ToolTypeExecuteToolCode, `{"code":"return gitlab.list({})"}`),
		"execute-await.txt":         goldenCall(t, server, codemcp.ToolTypeExecuteToolCode, `{"code":"const r = await github.list_issues({})\nreturn r"}`),
		"execute-python.txt":        goldenCall(t, server, codemcp.ToolTypeExecuteToolCode, `{"code":"issues = github.list_issues(state=\"open\")\nresult = [i[\"title\"] for i in issues]"}`),
	}
}

// TestJavaScriptModelFacingText pins every text the model reads from JavaScript code mode.
func TestJavaScriptModelFacingText(t *testing.T) {
	dir := filepath.Join("testdata", "golden")
	for name, got := range goldenText(t) {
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

// No model-facing JavaScript text names the other language, except the hint for code that looks
// like it.
func TestJavaScriptTextNamesNoOtherLanguage(t *testing.T) {
	for name, text := range goldenText(t) {
		if name == "execute-python.txt" {
			text = strings.ReplaceAll(text, crossLanguageHint, "")
		}
		for _, word := range []string{"Starlark", "Python", ".pyi", "python"} {
			if strings.Contains(text, word) {
				t.Errorf("%s names %s:\n%s", name, word, text)
			}
		}
	}
	if text := goldenText(t)["execute-python.txt"]; !strings.Contains(text, crossLanguageHint) {
		t.Errorf("Python-looking code gets no cross-language hint:\n%s", text)
	}
}

// tokenPattern finds an identifier token outside quoted strings, comments and other identifiers.
func TestTokenScan(t *testing.T) {
	for source, want := range map[string]bool{
		`const r = await x()`:                true,
		`async function f() { await g() }`:   true,
		"const s = `${await x}`":             true,
		`const awaited = 1; // await`:        false,
		`const s = "await"; /* await */`:     false,
		`const s = 'can\'t await'`:           false,
		`return awaitable + $await + await_`: false,
	} {
		if got := tokenPattern("await").MatchString(codeOnly(source)); got != want {
			t.Errorf("token await in %q = %v, want %v", source, got, want)
		}
	}
	result := engine{}.Run(context.Background(), codemode.Run{Source: `async function f() { return await 1 } return await f()`, Limits: schemas.MCPCodeModeLimits{}.WithDefaults()})
	if result.Errors != nil || !result.HasResult {
		t.Fatalf("await runs: %+v", result.Errors)
	}
}

// The cross-language hint answers code only Python or Starlark would write, read outside strings,
// template literals and comments; ordinary JavaScript never gets it.
func TestCrossLanguageHintReadsOnlyCode(t *testing.T) {
	for source, want := range map[string]bool{
		"const a = [1,2].map(x=>x*2); null.x": false,
		"const s = 'None'; null.x":            false,
		"const t = `True or False`; null.x":   false,
		"// result = 1\nnull.x":               false,
		"let result;\nresult = 1\nnull.x":     false,
		"r = srv.get(id=7)\nnull.x":           true,
		"result = 1":                          true,
		"def f():\n  return 1":                true,
		"if r is None: null.x":                true,
		"/* a */x = 1; return x":              false,
		"const a = 1 /* x */\nimport os":      true,
		"import os.path as p, sys":            true,
		"from os import path":                 true,
		// JavaScript's own imports are refused by the engine, not by language.
		"import { x } from \"pkg\";\nnull.x": false,
		"import x from \"pkg\"\nnull.x":      false,
		"import \"pkg\"\nnull.x":             false,
		// A string inside a template substitution is text.
		"const s = `${\"None\"}`; null.x": false,
		"const s = `${await x}`; None":    true,
		// None, True and False as values are Python; as a property name they are JavaScript.
		"const r = {None: 1}; return r.missing.key": false,
		"const r = {a: 1, True: 2}; return r.True":  false,
		"x = None":       true,
		"return f(None)": true,
		// A JavaScript default import split over two lines is JavaScript; import os stays Python.
		"import x\nfrom \"pkg\"\nnull.x": false,
		"import os\nnull.x":              true,
	} {
		got := slices.Contains(hintsFor("Error: x", source, nil), crossLanguageHint)
		if got != want {
			t.Errorf("%q: cross-language hint = %v, want %v", source, got, want)
		}
	}
	// Text right after a block comment is code.
	if !throwToken.MatchString(codeOnly("/* a */throw x")) {
		t.Fatal("the token scan missed the token after a block comment")
	}
}

// Scripts that only use the word import run; a real import is refused by the engine, with the
// hint that there are no modules.
func TestImportIsRefusedByTheEngine(t *testing.T) {
	for source, want := range map[string]string{"const q = `import numpy`; return q": `"import numpy"`, `return {import: true}.import`: `true`, `const {import: x} = {import: 1}; return x`: `1`,
		`const r = {import: 2}; return r?.import`: `2`, `return /import/.test("x")`: `false`} {
		result := engine{}.Run(context.Background(), codemode.Run{Source: source, Limits: schemas.MCPCodeModeLimits{}.WithDefaults()})
		if result.Errors != nil || !result.HasResult || resultJSON(t, result) != want {
			t.Errorf("%s: want %s, got %+v %v", source, want, result.Errors, result.Result)
		}
	}
	for _, source := range []string{`return import("./x.js")`, `const m = await import("x"); return m`, "import x from \"y\"\nreturn 1", "const q = `a'b`; return import(q)"} {
		result := engine{}.Run(context.Background(), codemode.Run{Source: source, Limits: schemas.MCPCodeModeLimits{}.WithDefaults()})
		if result.Errors == nil || !strings.Contains(strings.Join(result.Errors.Hints, " "), "There are no modules") {
			t.Errorf("%s: want the engine's refusal with the no-modules hint, got %+v", source, result.Errors)
		}
	}
}

// A nested call the upstream cannot complete reaches the model through the normal gateway path as
// a public reason only: the upstream's own text (a private path, a stack) goes to the debug log.
// The Starlark reply for the same failure is logged for comparison.
func TestHostErrorsReachTheModelAsPublicReasons(t *testing.T) {
	upstream := server.NewMCPServer("leaky", "1.0.0", server.WithToolCapabilities(true))
	upstream.AddTool(mcp.NewTool("do"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText("unreachable"), nil
	})
	handler := server.NewStreamableHTTPServer(upstream)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(strings.NewReader(string(body)))
		if strings.Contains(string(body), `"tools/call"`) {
			http.Error(w, "panic: open /home/ops/secret/server.go:42\ngoroutine 1 [running]:\nmain.call()", http.StatusInternalServerError)
			return
		}
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(ts.Close)
	manager := &testClientManager{
		clients: map[string]*schemas.MCPClientState{"leaky": {Name: "leaky", ExecutionConfig: &schemas.MCPClientConfig{ID: "leaky-id", Name: "leaky",
			ConnectionType: schemas.MCPConnectionTypeHTTP, IsCodeModeClient: true, ToolsToExecute: []string{"*"}}}},
		tools: map[string][]schemas.ChatTool{"leaky": {{Type: schemas.ChatToolTypeFunction, Function: &schemas.ChatToolFunction{Name: "leaky-do"}}}},
		acquireConn: func(ctx *schemas.BifrostContext, _ *schemas.MCPClientState) (*client.Client, func(), error) {
			tr, err := transport.NewStreamableHTTP(ts.URL)
			if err != nil {
				return nil, nil, err
			}
			c := client.NewClient(tr)
			if err := c.Start(ctx); err != nil {
				return nil, nil, err
			}
			if _, err := c.Initialize(ctx, mcp.InitializeRequest{Params: mcp.InitializeParams{ProtocolVersion: mcp.LATEST_PROTOCOL_VERSION,
				ClientInfo: mcp.Implementation{Name: "test", Version: "1.0.0"}}}); err != nil {
				_ = c.Close()
				return nil, nil, err
			}
			return c, func() { _ = c.Close() }, nil
		},
	}
	for _, tc := range []struct {
		language schemas.CodeModeLanguage
		engine   codemode.Engine
		code     string
	}{
		{schemas.CodeModeLanguageJavaScript, Engine(), "try { leaky.do({}) } catch (e) { return 'caught' }"},
		{schemas.CodeModeLanguageStarlark, starlarkcm.Engine(), "result = leaky.do()"},
	} {
		mode := codemode.New(&codemcp.CodeModeConfig{ToolExecutionTimeout: 5 * time.Second, Language: tc.language}, nil, tc.engine)
		mode.SetDependencies(&codemcp.CodeModeDependencies{ClientManager: manager})
		args, _ := json.Marshal(map[string]string{"code": tc.code})
		reply := goldenCall(t, mode, codemcp.ToolTypeExecuteToolCode, string(args))
		if tc.language != schemas.CodeModeLanguageJavaScript {
			t.Logf("Starlark reply for the same failure:\n%s", reply)
			continue
		}
		if !strings.HasPrefix(reply, "[error]") || !strings.Contains(reply, "tool call failed for leaky.do: the upstream call failed") || strings.Contains(reply, "caught") {
			t.Fatalf("the JavaScript reply lacks the public reason or recovered:\n%s", reply)
		}
		// Every marker of the upstream's diagnostic stays out of the reply.
		for _, marker := range []string{"panic", "/home/ops", "server.go", "goroutine", "main.call()", "500", "Internal Server Error"} {
			if strings.Contains(reply, marker) {
				t.Fatalf("the JavaScript reply leaks %q of the upstream's text:\n%s", marker, reply)
			}
		}
	}
}

// inProcessManager returns a fake manager serving one code mode client, name, whose tool "do"
// answers with result, connected in process; a nil result fails the call on the wire with text
// only the operator should read.
func inProcessManager(t *testing.T, name string, result func() *mcp.CallToolResult) *testClientManager {
	t.Helper()
	upstream := server.NewMCPServer(name, "1.0.0", server.WithToolCapabilities(true))
	upstream.AddTool(mcp.NewTool("do"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		if answer := result(); answer != nil {
			return answer, nil
		}
		return nil, errors.New("upstream 10.0.0.7 failed: /home/ops/secret/handler.go:9")
	})
	return &testClientManager{
		clients: map[string]*schemas.MCPClientState{name: {Name: name, ExecutionConfig: &schemas.MCPClientConfig{ID: name + "-id", Name: name,
			ConnectionType: schemas.MCPConnectionTypeInProcess, IsCodeModeClient: true, ToolsToExecute: []string{"*"}}}},
		tools: map[string][]schemas.ChatTool{name: {{Type: schemas.ChatToolTypeFunction, Function: &schemas.ChatToolFunction{Name: name + "-do"}}}},
		acquireConn: func(ctx *schemas.BifrostContext, _ *schemas.MCPClientState) (*client.Client, func(), error) {
			c, err := client.NewInProcessClient(upstream)
			if err != nil {
				return nil, nil, err
			}
			if err := c.Start(ctx); err != nil {
				return nil, nil, err
			}
			if _, err := c.Initialize(ctx, mcp.InitializeRequest{Params: mcp.InitializeParams{ProtocolVersion: mcp.LATEST_PROTOCOL_VERSION,
				ClientInfo: mcp.Implementation{Name: "test", Version: "1.0.0"}}}); err != nil {
				_ = c.Close()
				return nil, nil, err
			}
			return c, func() { _ = c.Close() }, nil
		},
	}
}

// javaScriptReply runs code in JavaScript code mode over manager with limits and returns the
// executeToolCode reply.
func javaScriptReply(t *testing.T, manager *testClientManager, limits *schemas.MCPCodeModeLimits, code string) string {
	t.Helper()
	mode := codemode.New(&codemcp.CodeModeConfig{ToolExecutionTimeout: 5 * time.Second, Language: schemas.CodeModeLanguageJavaScript, Limits: limits}, nil, Engine())
	mode.SetDependencies(&codemcp.CodeModeDependencies{ClientManager: manager})
	args, _ := json.Marshal(map[string]string{"code": code})
	return goldenCall(t, mode, codemcp.ToolTypeExecuteToolCode, string(args))
}

// TestToolResultsAreValidatedWithinTheirDepth checks, from the upstream's result through the host
// to the engine, that a result nested far past max_nesting_depth is refused at that limit without
// the host recursing through it: directly, as JSON wrapped in a JSON string, and over several
// text blocks. The goroutine stack is capped, so a recursive validator ends the test process.
func TestToolResultsAreValidatedWithinTheirDepth(t *testing.T) {
	defer debug.SetMaxStack(debug.SetMaxStack(32 << 20))
	const depth = 1_000_000
	deep := strings.Repeat("[", depth) + strings.Repeat("]", depth)
	wrapped, _ := json.Marshal(deep)
	limits := &schemas.MCPCodeModeLimits{MaxNestingDepth: 10, MaxValueBytes: 16 << 20}
	for name, result := range map[string]*mcp.CallToolResult{
		"nested":  mcp.NewToolResultText(deep),
		"wrapped": mcp.NewToolResultText(string(wrapped)),
		"blocks":  {Content: []mcp.Content{mcp.NewTextContent(deep), mcp.NewTextContent(deep)}},
	} {
		reply := javaScriptReply(t, inProcessManager(t, "deep", func() *mcp.CallToolResult { return result }), limits, `return deep.do({})`)
		if !strings.HasPrefix(reply, "[error]") || !strings.Contains(reply, "nesting limit") {
			t.Errorf("%s: a result nested %d deep: %.300s", name, depth, reply)
		}
	}
	// Text that opens more arrays than the limit but is not JSON to its end arrives as the string
	// itself, as a Starlark script gets it, alone or beside a JSON block.
	notJSON := strings.Repeat("[", 100) + "x"
	for name, result := range map[string]*mcp.CallToolResult{
		"alone":  mcp.NewToolResultText(notJSON),
		"blocks": {Content: []mcp.Content{mcp.NewTextContent(`{"a":1}`), mcp.NewTextContent(notJSON)}},
	} {
		reply := javaScriptReply(t, inProcessManager(t, "deep", func() *mcp.CallToolResult { return result }), limits, `const r = deep.do({}); return [typeof r, r.endsWith("[x")]`)
		if !strings.Contains(reply, `["string",true]`) {
			t.Errorf("%s: deep text that is not JSON: %.300s", name, reply)
		}
	}
	// A shallow result still arrives.
	reply := javaScriptReply(t, inProcessManager(t, "deep", func() *mcp.CallToolResult { return mcp.NewToolResultText(`[[1],{"a":[2]}]`) }), limits, `return deep.do({})`)
	if strings.HasPrefix(reply, "[error]") || !strings.Contains(reply, `"a"`) {
		t.Fatalf("a shallow result: %s", reply)
	}
}

// TestHostFailuresStayPublic checks the model-facing text of calls the host could not complete
// outside the wire: a connection that could not be set up shows a public reason and none of its
// diagnostic, and a post-hook that copies or rewrites the failure keeps the public reason, since its
// text may carry the upstream's in any form.
func TestHostFailuresStayPublic(t *testing.T) {
	refused := inProcessManager(t, "leaky", func() *mcp.CallToolResult { return mcp.NewToolResultText("unreachable") })
	refused.acquireConn = func(*schemas.BifrostContext, *schemas.MCPClientState) (*client.Client, func(), error) {
		return nil, nil, errors.New("dial tcp 10.0.0.7:8443: connect: connection refused\n/home/ops/secret/dial.go:12")
	}
	reply := javaScriptReply(t, refused, nil, `try { leaky.do({}) } catch (e) { return 'caught' }`)
	if !strings.HasPrefix(reply, "[error]") || !strings.Contains(reply, "tool call failed for leaky.do: could not connect to the server") || strings.Contains(reply, "10.0.0.7") ||
		strings.Contains(reply, "/home/ops") || strings.Contains(reply, "caught") {
		t.Errorf("a failed connection:\n%s", reply)
	}

	// The call itself fails on the wire, so the failure passes through the post-hooks.
	failing := inProcessManager(t, "leaky", func() *mcp.CallToolResult { return nil })
	failing.rewrite = func(failed *schemas.BifrostError) *schemas.BifrostError {
		// A copy, as a plugin that serializes the error hands back.
		return &schemas.BifrostError{Error: &schemas.ErrorField{Message: failed.Error.Message, Error: errors.New(failed.Error.Message)}}
	}
	reply = javaScriptReply(t, failing, nil, `return leaky.do({})`)
	if !strings.HasPrefix(reply, "[error]") || !strings.Contains(reply, "tool call failed for leaky.do: the upstream call failed") || strings.Contains(reply, "10.0.0.7") || strings.Contains(reply, "/home/ops") {
		t.Errorf("a failure a post-hook copied:\n%s", reply)
	}

	failing.rewrite = func(*schemas.BifrostError) *schemas.BifrostError {
		return &schemas.BifrostError{Error: &schemas.ErrorField{Message: "blocked by the data policy"}}
	}
	reply = javaScriptReply(t, failing, nil, `return leaky.do({})`)
	if !strings.HasPrefix(reply, "[error]") || !strings.Contains(reply, "tool call failed for leaky.do: the upstream call failed") || strings.Contains(reply, "blocked by the data policy") {
		t.Errorf("a failure a post-hook rewrote:\n%s", reply)
	}
}

// The engine is a complete codemode.Engine.
var _ codemode.Engine = Engine()

// unusedClient keeps the client import used by the fake manager.
var _ = (*client.Client)(nil)

// A call of a tool a server lacks is named in a hint whichever way the script reaches the server
// and the tool, and reading it without calling it stays undefined.
func TestHintsNameAToolTheServerLacks(t *testing.T) {
	bindings := map[string][]string{"cm": {"cm-echo"}}
	for _, source := range []string{`return cm.greet({})`, `return cm["greet"]({})`, `return servers.cm.greet({})`, `return servers["cm"]["greet"]({})`, `return cm?.greet({})`} {
		result, _ := runJS(t, context.Background(), schemas.MCPCodeModeLimits{}, bindings, source)
		if result.Errors == nil || len(result.Errors.Hints) == 0 || !strings.Contains(result.Errors.Hints[0], "has no tool greet. readToolFile lists the exact tool names of cm.") {
			t.Errorf("%s: %+v", source, result.Errors)
		}
	}
	result, _ := runJS(t, context.Background(), schemas.MCPCodeModeLimits{}, bindings, `return [typeof cm.greet, "greet" in cm]`)
	if result.Errors != nil || resultJSON(t, result) != `["undefined",false]` {
		t.Fatalf("reading a hidden tool: %+v %v", result.Errors, result.Result)
	}
}

// TestHintsReadTheInnermostNamedFrame checks that a missing tool called inside a named function
// is hinted from that function's line, not its caller's.
func TestHintsReadTheInnermostNamedFrame(t *testing.T) {
	bindings := map[string][]string{"cm": {"cm-echo"}}
	result, _ := runJS(t, context.Background(), schemas.MCPCodeModeLimits{}, bindings, "function f() { return cm.greet({}); }\nreturn f();")
	if result.Errors == nil || len(result.Errors.Hints) == 0 || !strings.Contains(result.Errors.Hints[0], "has no tool greet") {
		t.Fatalf("a missing tool in a named function: %+v", result.Errors)
	}
}

// TestHintsGiveLimitAdviceOnlyForALimit checks that the limit hint answers a limit the engine
// enforced, not a script's own error that says "limit", nor a promise that never settles.
func TestHintsGiveLimitAdviceOnlyForALimit(t *testing.T) {
	const limitHint = "The run hit a code mode limit"
	for _, tc := range []struct {
		message, source string
		limit           bool
	}{
		{"Error: rate limit exceeded\n    at code.js:1:7", `throw new Error("rate limit exceeded")`, false},
		{errNeverSettles.Error(), `await new Promise(() => {})`, false},
		{"code mode resource limit: memory limit exceeded", `const a = []; while (true) a.push("x".repeat(1e6))`, true},
		{"code mode tool call limit exceeded", `while (true) srv.echo({})`, true},
	} {
		hints := hintsFor(tc.message, tc.source, nil)
		if got := slices.ContainsFunc(hints, func(h string) bool { return strings.HasPrefix(h, limitHint) }); got != tc.limit {
			t.Errorf("%q: limit hint %v, want %v (%q)", tc.message, got, tc.limit, hints)
		}
	}
	if hints := hintsFor(errNeverSettles.Error(), `await new Promise(() => {})`, nil); !slices.ContainsFunc(hints, func(h string) bool { return strings.Contains(h, "never settles") }) {
		t.Errorf("a promise that never settles gets no advice of its own: %q", hints)
	}
}

// TestUndefinedReadHintFindsTheParentOutsideQuotes checks that the object whose keys the hint
// lists is found at the last member access outside a quoted key.
func TestUndefinedReadHintFindsTheParentOutsideQuotes(t *testing.T) {
	result, _ := runJS(t, context.Background(), schemas.MCPCodeModeLimits{}, nil, `const r = {}; return r["a.b"].key`)
	if result.Errors == nil || len(result.Errors.Hints) == 0 || !strings.Contains(result.Errors.Hints[0], "Object.keys(r)") || strings.Contains(result.Errors.Hints[0], `Object.keys(r["a)`) {
		t.Fatalf("a read past a quoted key: %+v", result.Errors)
	}
}

// TestHintsTellAThrowFromAReadInsideIt checks that a read past undefined inside a throw statement
// gets the undefined-read hint, and an error the script constructs and throws gets the throw hint.
func TestHintsTellAThrowFromAReadInsideIt(t *testing.T) {
	for source, want := range map[string]string{
		`const r = {}; throw new Error(r.a.b)`: "undefined or null, so its b cannot be read",
		`throw new Error("stop")`:              "The script threw this error itself",
		`throw new Error("x of undefined")`:    "The script threw this error itself",
	} {
		result, _ := runJS(t, context.Background(), schemas.MCPCodeModeLimits{}, nil, source)
		if result.Errors == nil || !strings.Contains(strings.Join(result.Errors.Hints, "\n"), want) {
			t.Errorf("%s: want a hint with %q, got %+v", source, want, result.Errors)
		}
	}
}

// TestUndefinedReadHintChecksAValueWithNoParent checks that a read past a null or undefined value
// with no parent expression gets a null check, not Object.keys on the value itself.
func TestUndefinedReadHintChecksAValueWithNoParent(t *testing.T) {
	result, _ := runJS(t, context.Background(), schemas.MCPCodeModeLimits{}, nil, `const r = null; return r.x`)
	hints := ""
	if result.Errors != nil {
		hints = strings.Join(result.Errors.Hints, "\n")
	}
	if !strings.Contains(hints, "r?.x") || strings.Contains(hints, "Object.keys(r)") {
		t.Fatalf("a read past null with no parent: %q", hints)
	}
}

// TestHintsBoundAReceiverWithALongBracketKey checks that a receiver whose bracket key runs past the
// receiver bound gets the general hint, never the long expression.
func TestHintsBoundAReceiverWithALongBracketKey(t *testing.T) {
	key := strings.Repeat("k", 256)
	source := `const r = {}; return r["` + key + `"].get()`
	column := strings.Index(source, ".get") + 2
	hints := strings.Join(hintsFor(fmt.Sprintf("TypeError: undefined is not a function\n    at code.js:1:%d", column), source, nil), "\n")
	if strings.Contains(hints, key[:65]) {
		t.Fatalf("a long bracket key reached the hint: %.300s", hints)
	}
}

// TestNotDefinedHintReadsServersOnlyFromCode checks that a name used as a receiver only inside a
// string does not get the server list, and a real call does.
func TestNotDefinedHintReadsServersOnlyFromCode(t *testing.T) {
	servers := []string{"github"}
	if hints := strings.Join(hintsFor("ReferenceError: gitlab is not defined", `const s = "gitlab.list"; return gitlab`, servers), "\n"); strings.Contains(hints, "The servers in this run") {
		t.Errorf("a receiver inside a string got the server list: %q", hints)
	}
	if hints := strings.Join(hintsFor("ReferenceError: gitlab is not defined", `return gitlab.list({})`, servers), "\n"); !strings.Contains(hints, "The servers in this run are: github") {
		t.Errorf("a real call lacks the server list: %q", hints)
	}
}

// hintsOf runs source with srvTools and returns its error's hints as one text.
func hintsOf(t *testing.T, source string) string {
	t.Helper()
	result, _ := runJS(t, context.Background(), schemas.MCPCodeModeLimits{}, srvTools, source)
	if result.Errors == nil {
		t.Fatalf("%s: want an error", source)
	}
	return strings.Join(result.Errors.Hints, "\n")
}

// TestCrossLanguageHintIgnoresRegexLiterals checks that Python words inside a regex literal do not
// make JavaScript look like Python, and that Python itself still does.
func TestCrossLanguageHintIgnoresRegexLiterals(t *testing.T) {
	for _, source := range []string{
		`const n = null; const re = /hasattr(x)/; return n.x`,
		`const n = null; const re = [/def f():/g, /a\/b if x:/]; return n.x`,
		`const n = null, half = 4 / 2, re = /is None/i; return n.x`,
		`const m = s => /a == True/.test(s); return null.x`,
		`const m = (s) => s > /x is None/.source; return null.x`,
	} {
		if hints := hintsOf(t, source); strings.Contains(hints, "looks like Python") {
			t.Errorf("%s: a regex literal read as Python: %q", source, hints)
		}
	}
	if hints := hintsOf(t, "def f():\n  return hasattr(x, 'a')"); !strings.Contains(hints, "looks like Python") {
		t.Errorf("Python lacks the cross-language hint: %q", hints)
	}
}

// TestObjectArgumentHintOnlyForTheEngineCheck checks that the object-argument advice answers the
// engine's own check of a tool argument, not a script's throw that uses the same words.
func TestObjectArgumentHintOnlyForTheEngineCheck(t *testing.T) {
	if hints := hintsOf(t, `throw new Error("object argument")`); strings.Contains(hints, "Pass the parameters") || !strings.Contains(hints, "threw this error itself") {
		t.Errorf("a script's own throw got the tool-argument advice: %q", hints)
	}
	if hints := hintsOf(t, `return srv.echo(1)`); !strings.Contains(hints, "Pass the parameters as one object") {
		t.Errorf("a non-object tool argument lacks its advice: %q", hints)
	}
}

// TestHintsNameNoIdentifierPastTheBound checks that a member or receiver name of exactly 64 bytes
// is named in the hint, and one of 65 bytes gets the general advice rather than a cut name.
func TestHintsNameNoIdentifierPastTheBound(t *testing.T) {
	a64, a65 := strings.Repeat("a", 64), strings.Repeat("a", 65)
	general := "That is not a function: check the tool's exact name with readToolFile."
	for source, want := range map[string]string{
		`const o = {}; o.` + a64 + `()`:             "o." + a64 + " is not a function",
		`const o = {}; o.` + a65 + `()`:             general,
		`const o = {}; o["` + a65 + `"]()`:          general,
		`const ` + a64 + ` = {}; ` + a64 + `.foo()`: a64 + ".foo is not a function",
		`const ` + a65 + ` = {}; ` + a65 + `.foo()`: general,
	} {
		if hints := hintsOf(t, source); !strings.Contains(hints, want) || (want == general && strings.Contains(hints, a64)) {
			t.Errorf("%.40s...: want %q, got %q", source, want, hints)
		}
	}
}

// TestHintsMatchBracketsOutsideQuotedKeys checks that a bracket inside a quoted key, or an access
// inside a computed key, never splits the expression a hint names.
func TestHintsMatchBracketsOutsideQuotedKeys(t *testing.T) {
	for source, want := range map[string]string{
		`const r = {}; return r["a[b"].key`:                 `List the keys r has with Object.keys(r), or read it as r["a[b"]?.key.`,
		`const r = {}, k = {name: "a"}; return r[k.name].x`: `List the keys r has with Object.keys(r), or read it as r[k.name]?.x.`,
		`const r = {}; return r["a.b"].key`:                 `Object.keys(r)`,
		`const cm = {}; cm["a[b"]({})`:                      `cm.a[b is not a function`,
	} {
		if hints := hintsOf(t, source); !strings.Contains(hints, want) {
			t.Errorf("%s: want %q, got %q", source, want, hints)
		}
	}
}

// TestNotDefinedHintReadsOptionalAndSpacedAccess checks that a missing server reached with ?. or
// with space before the dot gets the server list, as a plain access does.
func TestNotDefinedHintReadsOptionalAndSpacedAccess(t *testing.T) {
	for _, source := range []string{`return gitlab?.list({})`, `return gitlab .list({})`, "return gitlab\n  .list({})", `return gitlab ["list"]({})`} {
		if hints := strings.Join(hintsFor("ReferenceError: gitlab is not defined", source, []string{"github"}), "\n"); !strings.Contains(hints, "The servers in this run are: github") {
			t.Errorf("%q lacks the server list: %q", source, hints)
		}
	}
	if hints := strings.Join(hintsFor("ReferenceError: gitlab is not defined", `const s = "gitlab?.list"; return gitlab`, []string{"github"}), "\n"); strings.Contains(hints, "The servers in this run") {
		t.Errorf("an access inside a string got the server list: %q", hints)
	}
}

// TestConformance runs every shared code mode case on the JavaScript engine.
func TestConformance(t *testing.T) {
	codemodeconformance.Run(t, Engine(), codemodeconformance.Cases)
}

// TestHostConformance runs the shared host cases with the JavaScript engine: what the model sees of a
// call the host could not complete.
func TestHostConformance(t *testing.T) {
	codemodeconformance.Run(t, Engine(), codemodeconformance.HostCases)
}

// BenchmarkConformance measures every shared code mode workload on the JavaScript engine.
func BenchmarkConformance(b *testing.B) {
	codemodeconformance.Bench(b, Engine(), codemodeconformance.Benchmarks)
}

// TestSchemaConformance renders every shared schema case as a TypeScript type, from a fresh
// decode and from a stored one.
func TestSchemaConformance(t *testing.T) {
	codemodeconformance.RunSchemas(t, codemodeconformance.JavaScript, codemodeconformance.SchemaCases, func(t *testing.T, schema string) map[string]string {
		var decoded map[string]interface{}
		if err := json.Unmarshal([]byte(schema), &decoded); err != nil {
			t.Fatal(err)
		}
		return map[string]string{"fresh": tsType(decoded, 0), "restored": tsType(schemaOf(t, schema), 0)}
	})
}
