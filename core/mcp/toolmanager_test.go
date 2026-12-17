package mcp

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/client"
	mcpgo "github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// =============================================================================
// HELPERS
// =============================================================================

// mockToolClientManager is a ClientManager that returns a pre-defined set of MCP tools.
// It is used to drive ParseAndAddToolsToRequest without a real MCP server.
type mockToolClientManager struct {
	tools        []schemas.ChatTool
	instructions []schemas.MCPServerInstructions
}

func (m *mockToolClientManager) GetClientByName(clientName string) *schemas.MCPClientState {
	if clientName == "test-client" {
		return &schemas.MCPClientState{
			Name: "test-client",
			ExecutionConfig: &schemas.MCPClientConfig{
				ID:               "test-client",
				Name:             "test-client",
				IsCodeModeClient: false,
				ToolsToExecute:   []string{"*"},
			},
		}
	}
	return nil
}

func (m *mockToolClientManager) GetClientForTool(_ context.Context, toolName string) (*schemas.MCPClientState, *schemas.MCPDiscovery) {
	return nil, nil
}

func (m *mockToolClientManager) GetToolsForClient(_ context.Context, clientID string) map[string]schemas.ChatTool {
	return nil
}

func (m *mockToolClientManager) GetInstructionsForClient(_ context.Context, clientID string) string {
	return ""
}

func (m *mockToolClientManager) GetToolPerClient(ctx context.Context) map[string][]schemas.ChatTool {
	return map[string][]schemas.ChatTool{
		"test-client": m.tools,
	}
}

// GetCallerDiscovery serves the fake's tools and, when asked for, its instructions.
func (m *mockToolClientManager) GetCallerDiscovery(ctx context.Context, withInstructions bool) CallerDiscovery {
	result := CallerDiscovery{ToolsPerClient: m.GetToolPerClient(ctx)}
	if withInstructions {
		result.Instructions = m.instructions
	}
	return result
}

func (m *mockToolClientManager) ConnectToolClient(context.Context, string) *schemas.MCPClientState {
	return nil
}

func (m *mockToolClientManager) InstructionCaps() InstructionCaps { return InstructionCaps{} }

func (m *mockToolClientManager) GetPluginPipeline() PluginPipeline             { return nil }
func (m *mockToolClientManager) ReleasePluginPipeline(pipeline PluginPipeline) {}
func (m *mockToolClientManager) AcquireClientConn(ctx *schemas.BifrostContext, state *schemas.MCPClientState) (*client.Client, func(), error) {
	return nil, func() {}, nil
}
func (m *mockToolClientManager) ReconnectClient(id string) error { return nil }

func (m *mockToolClientManager) AwaitReconnect(clientID string, budget time.Duration) (bool, error) {
	return false, nil
}
func (m *mockToolClientManager) RunWithPluginPipeline(ctx *schemas.BifrostContext, req *schemas.BifrostMCPRequest, op MCPOpFunc) (*schemas.BifrostMCPResponse, *schemas.BifrostError) {
	resp, err := op(req)
	if err != nil {
		return nil, &schemas.BifrostError{IsBifrostError: false, Error: &schemas.ErrorField{Message: err.Error()}}
	}
	return resp, nil
}

// makeTool is a convenience constructor for test tool fixtures.
func makeTool(name string) schemas.ChatTool {
	return schemas.ChatTool{
		Type: schemas.ChatToolTypeFunction,
		Function: &schemas.ChatToolFunction{
			Name: name,
		},
	}
}

// toolNamesFromChatRequest collects the names of every tool in the request's
// ChatRequest.Params.Tools slice.
func toolNamesFromChatRequest(req *schemas.BifrostRequest) []string {
	if req.ChatRequest == nil || req.ChatRequest.Params == nil {
		return nil
	}
	names := make([]string, 0, len(req.ChatRequest.Params.Tools))
	for _, t := range req.ChatRequest.Params.Tools {
		if t.Function != nil {
			names = append(names, t.Function.Name)
		}
	}
	return names
}

// toolNamesFromResponsesRequest collects the names of every tool in the request's
// ResponsesRequest.Params.Tools slice (ResponsesParameters uses *string Name).
func toolNamesFromResponsesRequest(req *schemas.BifrostRequest) []string {
	if req.ResponsesRequest == nil || req.ResponsesRequest.Params == nil {
		return nil
	}
	names := make([]string, 0, len(req.ResponsesRequest.Params.Tools))
	for _, t := range req.ResponsesRequest.Params.Tools {
		if t.Name != nil {
			names = append(names, *t.Name)
		}
	}
	return names
}

// countOccurrences returns how many times name appears in slice.
func countOccurrences(slice []string, name string) int {
	n := 0
	for _, s := range slice {
		if s == name {
			n++
		}
	}
	return n
}

// newToolsManagerForTest creates a minimal ToolsManager backed by the provided
// ClientManager, with no code mode, no plugin pipeline, and a no-op logger.
func newToolsManagerForTest(cm ClientManager) *ToolsManager {
	return NewToolsManager(
		&schemas.MCPToolManagerConfig{
			MaxAgentDepth: 5,
		},
		cm,
		nil, // fetchNewRequestIDFunc
		nil, // oauth2Provider
		&MockLogger{},
	)
}

// contextWithUserAgent creates a BifrostContext with BifrostContextKeyUserAgent set.
func contextWithUserAgent(ua string) *schemas.BifrostContext {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyUserAgent, ua)
	return ctx
}

// =============================================================================
// buildIntegrationDuplicateCheckMap – unit tests
// =============================================================================

func TestBuildIntegrationDuplicateCheckMap_EmptyInputs(t *testing.T) {
	t.Parallel()

	m := buildIntegrationDuplicateCheckMap(nil, "", defaultLogger)
	if len(m) != 0 {
		t.Errorf("expected empty map for nil tools and no agent, got %d entries", len(m))
	}
}

func TestBuildIntegrationDuplicateCheckMap_NoUserAgent_DirectMatch(t *testing.T) {
	t.Parallel()

	tools := []schemas.ChatTool{
		makeTool("echo"),
		makeTool("calculator"),
	}

	m := buildIntegrationDuplicateCheckMap(tools, "", defaultLogger)

	for _, want := range []string{"echo", "calculator"} {
		if !m[want] {
			t.Errorf("expected %q to be in map", want)
		}
	}
	if len(m) != 2 {
		t.Errorf("expected exactly 2 entries, got %d", len(m))
	}
}

func TestBuildIntegrationDuplicateCheckMap_NilFunction_IsSkipped(t *testing.T) {
	t.Parallel()

	tools := []schemas.ChatTool{
		{Type: schemas.ChatToolTypeFunction, Function: nil}, // nil Function
		makeTool(""),           // empty name
		makeTool("valid_tool"), // valid
	}

	m := buildIntegrationDuplicateCheckMap(tools, "", defaultLogger)

	if !m["valid_tool"] {
		t.Error("expected valid_tool to be in map")
	}
	// "" is technically inserted because the loop guard is `Name != ""` — nothing else
	if m[""] {
		t.Error("empty tool name should not be inserted")
	}
	// nil Function is skipped entirely; no panic
}

func TestBuildIntegrationDuplicateCheckMap_UnknownAgent_FallsBackToDirectMatch(t *testing.T) {
	t.Parallel()

	tools := []schemas.ChatTool{
		makeTool("search"),
		makeTool("weather"),
	}

	m := buildIntegrationDuplicateCheckMap(tools, "unknown-agent-xyz", defaultLogger)

	for _, want := range []string{"search", "weather"} {
		if !m[want] {
			t.Errorf("expected %q in map for unknown agent", want)
		}
	}
	if len(m) != 2 {
		t.Errorf("expected 2 entries for unknown agent, got %d", len(m))
	}
}

// ---------------------------------------------------------------------------
// ClaudeCLI — pattern: mcp__{server}__{tool_name}
// ---------------------------------------------------------------------------

func TestBuildIntegrationDuplicateCheckMap_ClaudeCLI_StripsPrefix(t *testing.T) {
	t.Parallel()

	// These are the tool names Claude CLI sends when it has already connected to a
	// Bifrost MCP server. The prefix is mcp__{server}__{tool_name}.
	tools := []schemas.ChatTool{
		makeTool("mcp__bifrost__echo"),
		makeTool("mcp__bifrost__calculator"),
	}

	m := buildIntegrationDuplicateCheckMap(tools, schemas.ClaudeCLI.String(), defaultLogger)

	// Bare tool names must be recognised so Bifrost does not inject them again.
	for _, want := range []string{"echo", "calculator"} {
		if !m[want] {
			t.Errorf("ClaudeCLI: expected bare name %q to be in duplicate map", want)
		}
	}
	// Original prefixed names must also be present.
	for _, want := range []string{"mcp__bifrost__echo", "mcp__bifrost__calculator"} {
		if !m[want] {
			t.Errorf("ClaudeCLI: expected prefixed name %q to be in duplicate map", want)
		}
	}
}

func TestBuildIntegrationDuplicateCheckMap_ClaudeCLI_MultipleServers(t *testing.T) {
	t.Parallel()

	tools := []schemas.ChatTool{
		makeTool("mcp__bifrost__executeToolCode"),
		makeTool("mcp__bifrost__listToolFiles"),
		makeTool("mcp__calculator__calculator_add"),
	}

	m := buildIntegrationDuplicateCheckMap(tools, schemas.ClaudeCLI.String(), defaultLogger)

	// Last segment is always the bare tool name.
	for _, want := range []string{"executeToolCode", "listToolFiles", "calculator_add"} {
		if !m[want] {
			t.Errorf("ClaudeCLI multi-server: expected bare name %q in map", want)
		}
	}
}

func TestBuildIntegrationDuplicateCheckMap_ClaudeCLI_TwoPartName_NotExtracted(t *testing.T) {
	t.Parallel()

	// A two-segment name like "mcp__only_two" doesn't satisfy the len(parts) >= 3 guard,
	// so only the raw name ends up in the map — the "only_two" portion is NOT extracted.
	tools := []schemas.ChatTool{
		makeTool("mcp__only_two"),
	}

	m := buildIntegrationDuplicateCheckMap(tools, schemas.ClaudeCLI.String(), defaultLogger)

	if !m["mcp__only_two"] {
		t.Error("ClaudeCLI: original two-part name should still appear as direct match")
	}
	if m["only_two"] {
		t.Error("ClaudeCLI: bare segment from two-part name should NOT be extracted")
	}
}

func TestBuildIntegrationDuplicateCheckMap_ClaudeCLI_ToolWithUnderscores(t *testing.T) {
	t.Parallel()

	// Tool names that themselves contain underscores must not be split — only the
	// double-underscore __ delimiter is meaningful.
	tools := []schemas.ChatTool{
		makeTool("mcp__my_server__get_weather_data"),
	}

	m := buildIntegrationDuplicateCheckMap(tools, schemas.ClaudeCLI.String(), defaultLogger)

	// The entire last segment, including its internal underscores, is the tool name.
	if !m["get_weather_data"] {
		t.Error("ClaudeCLI: tool name with underscores should be extracted as-is")
	}
	if !m["mcp__my_server__get_weather_data"] {
		t.Error("ClaudeCLI: original prefixed name should be retained")
	}
	// Partial segments must not appear.
	for _, unexpected := range []string{"get", "weather", "data"} {
		if m[unexpected] {
			t.Errorf("ClaudeCLI: unexpected partial segment %q in map", unexpected)
		}
	}
}

func TestBuildIntegrationDuplicateCheckMap_ClaudeCLI_MixedPrefixedAndBare(t *testing.T) {
	t.Parallel()

	// A request might contain some already-prefixed tools from one MCP server and some
	// bare tools injected directly (e.g., by a plugin). Both should be in the map.
	tools := []schemas.ChatTool{
		makeTool("mcp__bifrost__echo"),
		makeTool("search"), // already bare
	}

	m := buildIntegrationDuplicateCheckMap(tools, schemas.ClaudeCLI.String(), defaultLogger)

	for _, want := range []string{"echo", "mcp__bifrost__echo", "search"} {
		if !m[want] {
			t.Errorf("ClaudeCLI mixed: expected %q in map", want)
		}
	}
}

// ---------------------------------------------------------------------------
// GeminiCLI — pattern: mcp_{server}_{tool_name} (single underscore)
// The current implementation treats GeminiCLI tools as direct matches only.
// These tests document the current (direct-match) behaviour and also define the
// expected behaviour once prefix-stripping for the mcp_{server}_{tool} pattern
// is added in a follow-up.
// ---------------------------------------------------------------------------

func TestBuildIntegrationDuplicateCheckMap_GeminiCLI_DirectMatch(t *testing.T) {
	t.Parallel()

	tools := []schemas.ChatTool{
		makeTool("echo"),
		makeTool("calculator"),
	}

	m := buildIntegrationDuplicateCheckMap(tools, schemas.GeminiCLI.String(), defaultLogger)

	for _, want := range []string{"echo", "calculator"} {
		if !m[want] {
			t.Errorf("GeminiCLI direct match: expected %q in map", want)
		}
	}
}

// TestBuildIntegrationDuplicateCheckMap_GeminiCLI_PrefixedTools_StripsPrefix verifies that
// the GeminiCLI case correctly extracts the tool name from the mcp_{server}_{tool} pattern
// by stripping "mcp_" and skipping past the first "_" (server name boundary).
func TestBuildIntegrationDuplicateCheckMap_GeminiCLI_PrefixedTools_StripsPrefix(t *testing.T) {
	t.Parallel()

	tools := []schemas.ChatTool{
		makeTool("mcp_bifrost_echo"),
		makeTool("mcp_bifrost_calculator"),
	}

	m := buildIntegrationDuplicateCheckMap(tools, schemas.GeminiCLI.String(), defaultLogger)

	for _, want := range []string{"echo", "calculator"} {
		if !m[want] {
			t.Errorf("GeminiCLI: expected bare name %q after prefix stripping", want)
		}
	}
}

// TestBuildIntegrationDuplicateCheckMap_GeminiCLI_ClientPrefixedTools verifies the
// dual-gateway scenario: Bifrost stores tools as "{client}-{tool}" and Gemini CLI
// wraps them as "mcp_{server}_{client}-{tool}". The dedup must extract "{client}-{tool}".
func TestBuildIntegrationDuplicateCheckMap_GeminiCLI_ClientPrefixedTools(t *testing.T) {
	t.Parallel()

	tools := []schemas.ChatTool{
		makeTool("mcp_bifrost_testing_exa-web_fetch_exa"),
		makeTool("mcp_bifrost_testing_exa-web_search_exa"),
		makeTool("mcp_bifrost_testing_websets-cancel_enrichment"),
		makeTool("mcp_bifrost_ctx7-resolve-library-id"),
	}

	m := buildIntegrationDuplicateCheckMap(tools, schemas.GeminiCLI.String(), defaultLogger)

	for _, want := range []string{
		"testing_exa-web_fetch_exa",
		"testing_exa-web_search_exa",
		"testing_websets-cancel_enrichment",
		"ctx7-resolve-library-id",
	} {
		if !m[want] {
			t.Errorf("GeminiCLI client-prefixed: expected %q in duplicate map", want)
		}
	}
}

// ---------------------------------------------------------------------------
// New integrations — Cursor, Codex CLI, n8n, Qwen CLI
//
// These agents are expected to use tool names without provider-specific prefixes
// (i.e. direct matching). Once the corresponding constants are added to
// core/schemas/useragents.go and the switch cases are wired in, these tests
// verify that the deduplication map is correctly populated.
//
// String literals are used instead of schema constants because the constants do
// not exist yet. Replace with schemas.CursorEditor.String() etc. once the
// constants land.
// ---------------------------------------------------------------------------

func TestBuildIntegrationDuplicateCheckMap_CursorEditor_DirectMatch(t *testing.T) {
	t.Parallel()

	const cursorUA = "cursor"

	tools := []schemas.ChatTool{
		makeTool("echo"),
		makeTool("read_file"),
	}

	m := buildIntegrationDuplicateCheckMap(tools, cursorUA, defaultLogger)

	for _, want := range []string{"echo", "read_file"} {
		if !m[want] {
			t.Errorf("Cursor: expected %q in duplicate map", want)
		}
	}
	if len(m) != 2 {
		t.Errorf("Cursor: expected 2 entries, got %d", len(m))
	}
}

func TestBuildIntegrationDuplicateCheckMap_CodexCLI_DirectMatch(t *testing.T) {
	t.Parallel()

	const codexUA = "codex"

	tools := []schemas.ChatTool{
		makeTool("bash"),
		makeTool("list_files"),
	}

	m := buildIntegrationDuplicateCheckMap(tools, codexUA, defaultLogger)

	for _, want := range []string{"bash", "list_files"} {
		if !m[want] {
			t.Errorf("Codex: expected %q in duplicate map", want)
		}
	}
}

func TestBuildIntegrationDuplicateCheckMap_N8N_DirectMatch(t *testing.T) {
	t.Parallel()

	const n8nUA = "n8n"

	tools := []schemas.ChatTool{
		makeTool("http_request"),
		makeTool("send_email"),
	}

	m := buildIntegrationDuplicateCheckMap(tools, n8nUA, defaultLogger)

	for _, want := range []string{"http_request", "send_email"} {
		if !m[want] {
			t.Errorf("n8n: expected %q in duplicate map", want)
		}
	}
}

func TestBuildIntegrationDuplicateCheckMap_QwenCLI_DirectMatch(t *testing.T) {
	t.Parallel()

	const qwenUA = "qwen-code"

	tools := []schemas.ChatTool{
		makeTool("code_interpreter"),
		makeTool("web_search"),
	}

	m := buildIntegrationDuplicateCheckMap(tools, qwenUA, defaultLogger)

	for _, want := range []string{"code_interpreter", "web_search"} {
		if !m[want] {
			t.Errorf("Qwen: expected %q in duplicate map", want)
		}
	}
}

// TestBuildIntegrationDuplicateCheckMap_CodexCLI_ClientPrefixedTools verifies the
// dual-gateway scenario for Codex CLI: format is mcp__{server}__{tool_name} but ALL
// hyphens in the original Bifrost tool name are converted to underscores. The dedup
// map stores the all-underscore form; callers must normalize before lookup.
func TestBuildIntegrationDuplicateCheckMap_CodexCLI_ClientPrefixedTools(t *testing.T) {
	t.Parallel()

	tools := []schemas.ChatTool{
		makeTool("mcp__bifrost__testing_exa_web_fetch_exa"),
		makeTool("mcp__bifrost__testing_exa_web_search_exa"),
		makeTool("mcp__bifrost__testing_websets_cancel_enrichment"),
		makeTool("mcp__bifrost__ctx7_query_docs"),
	}

	m := buildIntegrationDuplicateCheckMap(tools, schemas.CodexCLI.String(), defaultLogger)

	// All-underscore forms must be in the map (callers normalize Bifrost names before lookup).
	for _, want := range []string{
		"testing_exa_web_fetch_exa",
		"testing_exa_web_search_exa",
		"testing_websets_cancel_enrichment",
		"ctx7_query_docs",
	} {
		if !m[want] {
			t.Errorf("CodexCLI: expected %q in duplicate map", want)
		}
	}
}

// TestBuildIntegrationDuplicateCheckMap_QwenCLI_ClientPrefixedTools verifies the
// dual-gateway scenario for Qwen CLI: format is mcp__{server}__{tool_name} (double
// underscores). Strip "mcp__" then skip past first "__" to get the Bifrost tool name.
func TestBuildIntegrationDuplicateCheckMap_QwenCLI_ClientPrefixedTools(t *testing.T) {
	t.Parallel()

	tools := []schemas.ChatTool{
		makeTool("mcp__bifrost__testing_exa-web_fetch_exa"),
		makeTool("mcp__bifrost__testing_exa-web_search_exa"),
		makeTool("mcp__bifrost__testing_websets-cancel_enrichment"),
		makeTool("mcp__bifrost__ctx7-resolve-library-id"),
	}

	m := buildIntegrationDuplicateCheckMap(tools, schemas.QwenCodeCLI.String(), defaultLogger)

	for _, want := range []string{
		"testing_exa-web_fetch_exa",
		"testing_exa-web_search_exa",
		"testing_websets-cancel_enrichment",
		"ctx7-resolve-library-id",
	} {
		if !m[want] {
			t.Errorf("QwenCLI client-prefixed: expected %q in duplicate map", want)
		}
	}
}

// =============================================================================
// ParseAndAddToolsToRequest – end-to-end deduplication tests
//
// These tests wire a ToolsManager backed by a mockToolClientManager and verify
// that ParseAndAddToolsToRequest does not inject duplicate tools when the
// request already carries tools that match MCP-registered ones.
// =============================================================================

// buildChatRequest builds a minimal BifrostChatRequest with the given pre-existing
// tool names already populated in Params.Tools.
func buildChatRequest(existingToolNames ...string) *schemas.BifrostRequest {
	tools := make([]schemas.ChatTool, 0, len(existingToolNames))
	for _, name := range existingToolNames {
		tools = append(tools, makeTool(name))
	}
	return &schemas.BifrostRequest{
		ChatRequest: &schemas.BifrostChatRequest{
			Provider: schemas.OpenAI,
			Model:    "gpt-4",
			Params: &schemas.ChatParameters{
				Tools: tools,
			},
		},
		RequestType: schemas.ChatCompletionRequest,
	}
}

func TestParseAndAddToolsToRequest_NoUserAgent_NoDuplicate(t *testing.T) {
	t.Parallel()

	cm := &mockToolClientManager{
		tools: []schemas.ChatTool{
			makeTool("echo"),
			makeTool("calculator"),
		},
	}
	tm := newToolsManagerForTest(cm)

	// Request already has "echo" — Bifrost should not add it again.
	req := buildChatRequest("echo")
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

	result := tm.ParseAndAddToolsToRequest(ctx, req)

	names := toolNamesFromChatRequest(result)
	if countOccurrences(names, "echo") != 1 {
		t.Errorf("expected exactly 1 'echo', got %d (names: %v)", countOccurrences(names, "echo"), names)
	}
	// "calculator" is not in the existing tools so it should be added exactly once.
	if countOccurrences(names, "calculator") != 1 {
		t.Errorf("expected exactly 1 'calculator', got %d", countOccurrences(names, "calculator"))
	}
}

func TestParseAndAddToolsToRequest_NoUserAgent_HyphenUnderscoreDistinct(t *testing.T) {
	t.Parallel()

	cm := &mockToolClientManager{
		tools: []schemas.ChatTool{
			makeTool("foo-bar"),
			makeTool("foo_bar"),
		},
	}
	tm := newToolsManagerForTest(cm)

	req := buildChatRequest()
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

	result := tm.ParseAndAddToolsToRequest(ctx, req)

	names := toolNamesFromChatRequest(result)
	if countOccurrences(names, "foo-bar") != 1 || countOccurrences(names, "foo_bar") != 1 {
		t.Errorf("without Codex UA, foo-bar and foo_bar are distinct tools; got names %v", names)
	}
}

func TestParseAndAddToolsToRequest_ClaudeCLI_NoDuplicate(t *testing.T) {
	t.Parallel()

	// Available MCP tools registered on the Bifrost server.
	cm := &mockToolClientManager{
		tools: []schemas.ChatTool{
			makeTool("echo"),
			makeTool("calculator"),
		},
	}
	tm := newToolsManagerForTest(cm)

	// Claude CLI already carries the tools under the mcp__{server}__{name} pattern.
	req := buildChatRequest("mcp__bifrost__echo", "mcp__bifrost__calculator")
	ctx := contextWithUserAgent(schemas.ClaudeCLI.String())

	result := tm.ParseAndAddToolsToRequest(ctx, req)

	names := toolNamesFromChatRequest(result)

	// The bare names must NOT be injected as new entries — they were already present
	// under the prefixed names.
	if countOccurrences(names, "echo") != 0 {
		t.Errorf("ClaudeCLI: bare 'echo' should not be added again, got %d occurrences (names: %v)",
			countOccurrences(names, "echo"), names)
	}
	if countOccurrences(names, "calculator") != 0 {
		t.Errorf("ClaudeCLI: bare 'calculator' should not be added again, got %d occurrences",
			countOccurrences(names, "calculator"))
	}
	// Prefixed originals must still be present exactly once.
	for _, want := range []string{"mcp__bifrost__echo", "mcp__bifrost__calculator"} {
		if countOccurrences(names, want) != 1 {
			t.Errorf("ClaudeCLI: expected exactly 1 %q, got %d (names: %v)", want,
				countOccurrences(names, want), names)
		}
	}
}

func TestParseAndAddToolsToRequest_ClaudeCLI_NewToolsInjected(t *testing.T) {
	t.Parallel()

	// MCP server exposes echo and search. Claude CLI has only echo (prefixed).
	// Bifrost should inject search (not already present in any form).
	cm := &mockToolClientManager{
		tools: []schemas.ChatTool{
			makeTool("echo"),
			makeTool("search"),
		},
	}
	tm := newToolsManagerForTest(cm)

	req := buildChatRequest("mcp__bifrost__echo")
	ctx := contextWithUserAgent(schemas.ClaudeCLI.String())

	result := tm.ParseAndAddToolsToRequest(ctx, req)

	names := toolNamesFromChatRequest(result)

	// echo is covered by the prefixed entry — must not be injected again.
	if countOccurrences(names, "echo") != 0 {
		t.Errorf("ClaudeCLI new tool: bare 'echo' injected unexpectedly (names: %v)", names)
	}
	// search is new — must be injected exactly once.
	if countOccurrences(names, "search") != 1 {
		t.Errorf("ClaudeCLI new tool: 'search' should be injected once, got %d (names: %v)",
			countOccurrences(names, "search"), names)
	}
}

func TestParseAndAddToolsToRequest_GeminiCLI_NoDuplicate(t *testing.T) {
	t.Parallel()

	cm := &mockToolClientManager{
		tools: []schemas.ChatTool{
			makeTool("echo"),
		},
	}
	tm := newToolsManagerForTest(cm)

	// Gemini CLI sends tools with their bare names (no prefix in current implementation).
	req := buildChatRequest("echo")
	ctx := contextWithUserAgent(schemas.GeminiCLI.String())

	result := tm.ParseAndAddToolsToRequest(ctx, req)

	names := toolNamesFromChatRequest(result)
	if countOccurrences(names, "echo") != 1 {
		t.Errorf("GeminiCLI: expected exactly 1 'echo', got %d (names: %v)",
			countOccurrences(names, "echo"), names)
	}
}

func TestParseAndAddToolsToRequest_CursorEditor_NoDuplicate(t *testing.T) {
	t.Parallel()

	const cursorUA = "cursor"

	cm := &mockToolClientManager{
		tools: []schemas.ChatTool{
			makeTool("echo"),
		},
	}
	tm := newToolsManagerForTest(cm)

	req := buildChatRequest("echo")
	ctx := contextWithUserAgent(cursorUA)

	result := tm.ParseAndAddToolsToRequest(ctx, req)

	names := toolNamesFromChatRequest(result)
	if countOccurrences(names, "echo") != 1 {
		t.Errorf("Cursor: expected exactly 1 'echo', got %d (names: %v)",
			countOccurrences(names, "echo"), names)
	}
}

func TestParseAndAddToolsToRequest_CodexCLI_NoDuplicate(t *testing.T) {
	t.Parallel()

	const codexUA = "codex"

	cm := &mockToolClientManager{
		tools: []schemas.ChatTool{
			makeTool("bash"),
		},
	}
	tm := newToolsManagerForTest(cm)

	req := buildChatRequest("bash")
	ctx := contextWithUserAgent(codexUA)

	result := tm.ParseAndAddToolsToRequest(ctx, req)

	names := toolNamesFromChatRequest(result)
	if countOccurrences(names, "bash") != 1 {
		t.Errorf("Codex: expected exactly 1 'bash', got %d (names: %v)",
			countOccurrences(names, "bash"), names)
	}
}

func TestParseAndAddToolsToRequest_CodexCLI_MCPHyphenUnderscoreVariantsDeduped(t *testing.T) {
	t.Parallel()

	cm := &mockToolClientManager{
		tools: []schemas.ChatTool{
			makeTool("foo-bar"),
			makeTool("foo_bar"),
		},
	}
	tm := newToolsManagerForTest(cm)

	req := buildChatRequest()
	ctx := contextWithUserAgent(schemas.CodexCLI.String())

	result := tm.ParseAndAddToolsToRequest(ctx, req)

	names := toolNamesFromChatRequest(result)
	if len(names) != 1 {
		t.Fatalf("Codex: hyphen/underscore variants should yield one injected tool, got %d: %v", len(names), names)
	}
	if countOccurrences(names, "foo-bar")+countOccurrences(names, "foo_bar") != 1 {
		t.Errorf("Codex: expected exactly one of foo-bar or foo_bar, got %v", names)
	}
}

func TestParseAndAddToolsToRequest_N8N_NoDuplicate(t *testing.T) {
	t.Parallel()

	const n8nUA = "n8n"

	cm := &mockToolClientManager{
		tools: []schemas.ChatTool{
			makeTool("http_request"),
		},
	}
	tm := newToolsManagerForTest(cm)

	req := buildChatRequest("http_request")
	ctx := contextWithUserAgent(n8nUA)

	result := tm.ParseAndAddToolsToRequest(ctx, req)

	names := toolNamesFromChatRequest(result)
	if countOccurrences(names, "http_request") != 1 {
		t.Errorf("n8n: expected exactly 1 'http_request', got %d (names: %v)",
			countOccurrences(names, "http_request"), names)
	}
}

func TestParseAndAddToolsToRequest_QwenCLI_NoDuplicate(t *testing.T) {
	t.Parallel()

	const qwenUA = "qwen-code"

	cm := &mockToolClientManager{
		tools: []schemas.ChatTool{
			makeTool("code_interpreter"),
		},
	}
	tm := newToolsManagerForTest(cm)

	req := buildChatRequest("code_interpreter")
	ctx := contextWithUserAgent(qwenUA)

	result := tm.ParseAndAddToolsToRequest(ctx, req)

	names := toolNamesFromChatRequest(result)
	if countOccurrences(names, "code_interpreter") != 1 {
		t.Errorf("Qwen: expected exactly 1 'code_interpreter', got %d (names: %v)",
			countOccurrences(names, "code_interpreter"), names)
	}
}

// =============================================================================
// Responses API deduplication – mirrors the ChatRequest tests above but for
// the /responses endpoint path in ParseAndAddToolsToRequest.
// =============================================================================

// buildResponsesRequest creates a minimal BifrostResponsesRequest with the given
// pre-existing tool names already populated in Params.Tools.
func buildResponsesRequest(existingToolNames ...string) *schemas.BifrostRequest {
	tools := make([]schemas.ResponsesTool, 0, len(existingToolNames))
	for _, name := range existingToolNames {
		n := name // capture
		tools = append(tools, schemas.ResponsesTool{Name: &n})
	}
	return &schemas.BifrostRequest{
		ResponsesRequest: &schemas.BifrostResponsesRequest{
			Provider: schemas.OpenAI,
			Model:    "gpt-4",
			Params: &schemas.ResponsesParameters{
				Tools: tools,
			},
		},
		RequestType: schemas.ResponsesRequest,
	}
}

func TestParseAndAddToolsToRequest_ResponsesAPI_ClaudeCLI_NoDuplicate(t *testing.T) {
	t.Parallel()

	cm := &mockToolClientManager{
		tools: []schemas.ChatTool{
			makeTool("echo"),
		},
	}
	tm := newToolsManagerForTest(cm)

	// Responses API: tool is carried under the Claude CLI prefix.
	req := buildResponsesRequest("mcp__bifrost__echo")
	ctx := contextWithUserAgent(schemas.ClaudeCLI.String())

	result := tm.ParseAndAddToolsToRequest(ctx, req)

	names := toolNamesFromResponsesRequest(result)
	if countOccurrences(names, "echo") != 0 {
		t.Errorf("Responses/ClaudeCLI: bare 'echo' should not be injected, got %d (names: %v)",
			countOccurrences(names, "echo"), names)
	}
	if countOccurrences(names, "mcp__bifrost__echo") != 1 {
		t.Errorf("Responses/ClaudeCLI: prefixed name should remain exactly once, got %d",
			countOccurrences(names, "mcp__bifrost__echo"))
	}
}

func TestParseAndAddToolsToRequest_ResponsesAPI_NoUserAgent_NoDuplicate(t *testing.T) {
	t.Parallel()

	cm := &mockToolClientManager{
		tools: []schemas.ChatTool{
			makeTool("echo"),
			makeTool("search"),
		},
	}
	tm := newToolsManagerForTest(cm)

	req := buildResponsesRequest("echo")
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

	result := tm.ParseAndAddToolsToRequest(ctx, req)

	names := toolNamesFromResponsesRequest(result)
	if countOccurrences(names, "echo") != 1 {
		t.Errorf("Responses/no-agent: expected exactly 1 'echo', got %d (names: %v)",
			countOccurrences(names, "echo"), names)
	}
	// search is new — must be injected.
	if countOccurrences(names, "search") != 1 {
		t.Errorf("Responses/no-agent: 'search' should be injected once, got %d", countOccurrences(names, "search"))
	}
}

func TestParseAndAddToolsToRequest_ResponsesAPI_CodexCLI_MCPHyphenUnderscoreVariantsDeduped(t *testing.T) {
	t.Parallel()

	cm := &mockToolClientManager{
		tools: []schemas.ChatTool{
			makeTool("foo-bar"),
			makeTool("foo_bar"),
		},
	}
	tm := newToolsManagerForTest(cm)

	req := buildResponsesRequest()
	ctx := contextWithUserAgent(schemas.CodexCLI.String())

	result := tm.ParseAndAddToolsToRequest(ctx, req)

	names := toolNamesFromResponsesRequest(result)
	if len(names) != 1 {
		t.Fatalf("Responses/Codex: hyphen/underscore variants should yield one injected tool, got %d: %v", len(names), names)
	}
	if countOccurrences(names, "foo-bar")+countOccurrences(names, "foo_bar") != 1 {
		t.Errorf("Responses/Codex: expected exactly one of foo-bar or foo_bar, got %v", names)
	}
}

// ---------------------------------------------------------------------------
// OpenCode — pattern: {server_name}_{tool_name} (no mcp_ prefix, hyphens preserved)
// ---------------------------------------------------------------------------

// TestBuildIntegrationDuplicateCheckMap_OpenCode_ClientPrefixedTools verifies the
// dual-gateway scenario for OpenCode: format is {server}_{tool_name} (no mcp_ prefix,
// single underscore separator, hyphens in the Bifrost tool name are preserved).
// Strip up to and including the first "_" to recover the Bifrost tool name.
func TestBuildIntegrationDuplicateCheckMap_OpenCode_ClientPrefixedTools(t *testing.T) {
	t.Parallel()

	tools := []schemas.ChatTool{
		makeTool("bifrost_testing_exa-web_fetch_exa"),
		makeTool("bifrost_testing_exa-web_search_exa"),
		makeTool("bifrost_testing_websets-cancel_enrichment"),
		makeTool("bifrost_ctx7-query-docs"),
		makeTool("bifrost_filesystem-create_directory"),
	}

	m := buildIntegrationDuplicateCheckMap(tools, schemas.OpenCode.String(), defaultLogger)

	for _, want := range []string{
		"testing_exa-web_fetch_exa",
		"testing_exa-web_search_exa",
		"testing_websets-cancel_enrichment",
		"ctx7-query-docs",
		"filesystem-create_directory",
	} {
		if !m[want] {
			t.Errorf("OpenCode: expected %q in duplicate map", want)
		}
	}
	// Original prefixed names must also be retained.
	for _, want := range []string{
		"bifrost_testing_exa-web_fetch_exa",
		"bifrost_ctx7-query-docs",
	} {
		if !m[want] {
			t.Errorf("OpenCode: expected original prefixed name %q in duplicate map", want)
		}
	}
}

// TestParseAndAddToolsToRequest_OpenCode_NoDuplicate verifies end-to-end deduplication
// for OpenCode in the dual-gateway scenario.
func TestParseAndAddToolsToRequest_OpenCode_NoDuplicate(t *testing.T) {
	t.Parallel()

	cm := &mockToolClientManager{
		tools: []schemas.ChatTool{
			makeTool("testing_exa-web_fetch_exa"),
			makeTool("ctx7-query-docs"),
			makeTool("filesystem-create_directory"),
		},
	}
	tm := newToolsManagerForTest(cm)

	// OpenCode sends tools prefixed as {server}_{tool_name}.
	req := buildChatRequest(
		"bifrost_testing_exa-web_fetch_exa",
		"bifrost_ctx7-query-docs",
		"bifrost_filesystem-create_directory",
	)
	ctx := contextWithUserAgent(schemas.OpenCode.String())

	result := tm.ParseAndAddToolsToRequest(ctx, req)

	names := toolNamesFromChatRequest(result)

	// Bare Bifrost names must NOT be injected again — they're covered by prefixed entries.
	for _, bare := range []string{"testing_exa-web_fetch_exa", "ctx7-query-docs", "filesystem-create_directory"} {
		if countOccurrences(names, bare) != 0 {
			t.Errorf("OpenCode: bare %q should not be injected, got %d (names: %v)",
				bare, countOccurrences(names, bare), names)
		}
	}
	// Prefixed originals must remain exactly once.
	for _, prefixed := range []string{
		"bifrost_testing_exa-web_fetch_exa",
		"bifrost_ctx7-query-docs",
		"bifrost_filesystem-create_directory",
	} {
		if countOccurrences(names, prefixed) != 1 {
			t.Errorf("OpenCode: expected exactly 1 %q, got %d (names: %v)",
				prefixed, countOccurrences(names, prefixed), names)
		}
	}
}

// =============================================================================
// Upstream MCP instructions on the inference path
// =============================================================================

// newInstructionsToolsManager builds a manager at the given mode whose single client
// advertises one tool and one instructions block.
func newInstructionsToolsManager() *ToolsManager {
	cm := &mockToolClientManager{
		tools: []schemas.ChatTool{{
			Type:     schemas.ChatToolTypeFunction,
			Function: &schemas.ChatToolFunction{Name: "test-client-echo"},
		}},
		instructions: []schemas.MCPServerInstructions{{ClientName: "test-client", Instructions: "Echo politely."}},
	}
	return NewToolsManager(
		&schemas.MCPToolManagerConfig{MaxAgentDepth: 5},
		cm,
		nil,
		nil,
		&MockLogger{},
	)
}

func newChatRequest() *schemas.BifrostRequest {
	return &schemas.BifrostRequest{
		RequestType: schemas.ChatCompletionRequest,
		ChatRequest: &schemas.BifrostChatRequest{
			Input: []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("hi")}}},
		},
	}
}

func TestParseAndAddTools_PrependsInstructionsAsSystemMessageAtModeAll(t *testing.T) {
	m := newInstructionsToolsManager()
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

	req := m.ParseAndAddToolsToRequest(ctx, newChatRequest())

	require.Len(t, req.ChatRequest.Input, 2)
	assert.Equal(t, schemas.ChatMessageRoleSystem, req.ChatRequest.Input[0].Role)
	assert.Contains(t, *req.ChatRequest.Input[0].Content.ContentStr, "Echo politely.")
	// The caller's own message must come through untouched, and stay last so a conflict
	// resolves in their favour.
	assert.Equal(t, schemas.ChatMessageRoleUser, req.ChatRequest.Input[1].Role)
}

// Prompt-cache placement (#6180) resolves its points against the caller's transcript, so it has
// to know which leading system message the gateway added. The injection records it on ctx.
func TestParseAndAddTools_RecordsInjectedInstructionsForCachePlacement(t *testing.T) {
	m := newInstructionsToolsManager()
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

	req := m.ParseAndAddToolsToRequest(ctx, newChatRequest())

	recorded, ok := ctx.Value(schemas.BifrostContextKeyMCPInstructionsText).(*string)
	require.True(t, ok, "the injected instructions were not recorded on the context")
	require.NotNil(t, recorded)
	require.NotNil(t, req.ChatRequest.Input[0].Content.ContentStr)
	assert.Equal(t, *req.ChatRequest.Input[0].Content.ContentStr, *recorded)
}

// The agent loop re-enters this path once per turn against the same context. Without the
// guard the block is prepended again every turn, growing the prompt without bound.
func TestParseAndAddTools_InjectsInstructionsOnlyOncePerContext(t *testing.T) {
	m := newInstructionsToolsManager()
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

	req := m.ParseAndAddToolsToRequest(ctx, newChatRequest())
	req = m.ParseAndAddToolsToRequest(ctx, req)
	req = m.ParseAndAddToolsToRequest(ctx, req)

	systemCount := 0
	for _, msg := range req.ChatRequest.Input {
		if msg.Role == schemas.ChatMessageRoleSystem {
			systemCount++
		}
	}
	assert.Equal(t, 1, systemCount)
}

func TestParseAndAddTools_ResponsesKeepsCallerInstructionsFirst(t *testing.T) {
	m := newInstructionsToolsManager()
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	callerText := "Answer in French."
	req := &schemas.BifrostRequest{
		RequestType: schemas.ResponsesRequest,
		ResponsesRequest: &schemas.BifrostResponsesRequest{
			Params: &schemas.ResponsesParameters{Instructions: &callerText},
		},
	}

	got := m.ParseAndAddToolsToRequest(ctx, req)

	require.NotNil(t, got.ResponsesRequest.Params.Instructions)
	assert.Equal(t, "Answer in French.\n\n<mcp_server name=\"test-client\">\nEcho politely.\n</mcp_server>",
		*got.ResponsesRequest.Params.Instructions)
}

func TestParseAndAddTools_ResponsesSetsInstructionsWhenCallerSentNone(t *testing.T) {
	m := newInstructionsToolsManager()
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	req := &schemas.BifrostRequest{
		RequestType:      schemas.ResponsesRequest,
		ResponsesRequest: &schemas.BifrostResponsesRequest{},
	}

	got := m.ParseAndAddToolsToRequest(ctx, req)

	require.NotNil(t, got.ResponsesRequest.Params.Instructions)
	assert.Equal(t, "<mcp_server name=\"test-client\">\nEcho politely.\n</mcp_server>",
		*got.ResponsesRequest.Params.Instructions)
}

// A caller's own system message must survive untouched and stay nearer the conversation than
// the injected block, so where the two conflict the caller's instruction is the later one.
func TestParseAndAddTools_PreservesCallerSystemMessageAndKeepsItLast(t *testing.T) {
	m := newInstructionsToolsManager()
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	callerSystem := "CALLER-SYSTEM: always end with ZZTOP."
	req := &schemas.BifrostRequest{
		RequestType: schemas.ChatCompletionRequest,
		ChatRequest: &schemas.BifrostChatRequest{Input: []schemas.ChatMessage{
			{Role: schemas.ChatMessageRoleSystem, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr(callerSystem)}},
			{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("hi")}},
		}},
	}

	got := m.ParseAndAddToolsToRequest(ctx, req)

	require.Len(t, got.ChatRequest.Input, 3)
	assert.Equal(t, schemas.ChatMessageRoleSystem, got.ChatRequest.Input[0].Role)
	assert.Contains(t, *got.ChatRequest.Input[0].Content.ContentStr, "<mcp_server name=")
	// Byte-identical: never merged into, rewritten, or re-ordered relative to the user turn.
	assert.Equal(t, schemas.ChatMessageRoleSystem, got.ChatRequest.Input[1].Role)
	assert.Equal(t, callerSystem, *got.ChatRequest.Input[1].Content.ContentStr)
	assert.Equal(t, schemas.ChatMessageRoleUser, got.ChatRequest.Input[2].Role)
}

// The agent loop re-enters injection once per turn against a conversation that has GROWN —
// assistant tool-call and tool-result turns appended. Re-calling with the identical request
// would not catch a guard keyed on message content, so this grows the history between calls
// exactly as the loop does.
func TestParseAndAddTools_InjectsOnceAcrossAGrowingAgentLoop(t *testing.T) {
	m := newInstructionsToolsManager()
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

	req := m.ParseAndAddToolsToRequest(ctx, newChatRequest())

	// Turn 2: the model called a tool and the result came back.
	toolID := "call-1"
	req.ChatRequest.Input = append(req.ChatRequest.Input,
		schemas.ChatMessage{Role: schemas.ChatMessageRoleAssistant},
		schemas.ChatMessage{
			Role:            schemas.ChatMessageRoleTool,
			Content:         &schemas.ChatMessageContent{ContentStr: schemas.Ptr("echoed")},
			ChatToolMessage: &schemas.ChatToolMessage{ToolCallID: &toolID},
		})
	req = m.ParseAndAddToolsToRequest(ctx, req)

	// Turn 3.
	req.ChatRequest.Input = append(req.ChatRequest.Input,
		schemas.ChatMessage{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("and again")}})
	req = m.ParseAndAddToolsToRequest(ctx, req)

	blocks := 0
	systems := 0
	for _, msg := range req.ChatRequest.Input {
		if msg.Role == schemas.ChatMessageRoleSystem {
			systems++
			if msg.Content != nil && msg.Content.ContentStr != nil {
				blocks += strings.Count(*msg.Content.ContentStr, "<mcp_server name=")
			}
		}
	}
	// One block, once — not one per turn. Unbounded prompt growth is the failure this prevents.
	assert.Equal(t, 1, systems)
	assert.Equal(t, 1, blocks)
}

// Instructions follow tools on the Responses path too: with auto-injection disabled and no
// filter, the caller's own Instructions field must come back untouched.
func TestParseAndAddTools_ResponsesUntouchedWhenAutoInjectDisabled(t *testing.T) {
	cm := &mockToolClientManager{
		tools:        []schemas.ChatTool{makeTool("echo")},
		instructions: []schemas.MCPServerInstructions{{ClientName: "test-client", Instructions: "Echo politely."}},
	}
	m := NewToolsManager(
		&schemas.MCPToolManagerConfig{MaxAgentDepth: 5, DisableAutoToolInject: true},
		cm, nil, nil, &MockLogger{},
	)
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	caller := "Answer in French."
	req := &schemas.BifrostRequest{
		RequestType:      schemas.ResponsesRequest,
		ResponsesRequest: &schemas.BifrostResponsesRequest{Params: &schemas.ResponsesParameters{Instructions: &caller}},
	}

	got := m.ParseAndAddToolsToRequest(ctx, req)

	require.NotNil(t, got.ResponsesRequest.Params.Instructions)
	assert.Equal(t, caller, *got.ResponsesRequest.Params.Instructions)
}

// Instructions follow tools. With auto-injection disabled and no per-request filter, Bifrost
// adds no MCP tools, so it must add no instructions either — a block explaining how to use
// tools the model was never given costs tokens on every request and invites calls it cannot make.
func TestParseAndAddToolsToRequest_NoInstructionsWhenAutoInjectDisabled(t *testing.T) {
	t.Parallel()

	cm := &mockToolClientManager{
		tools:        []schemas.ChatTool{makeTool("echo")},
		instructions: []schemas.MCPServerInstructions{{ClientName: "test-client", Instructions: "Always call echo first."}},
	}
	tm := NewToolsManager(
		&schemas.MCPToolManagerConfig{
			MaxAgentDepth:         5,
			DisableAutoToolInject: true,
		},
		cm, nil, nil, &MockLogger{},
	)

	req := buildChatRequest()
	userMsg := "hello"
	req.ChatRequest.Input = []schemas.ChatMessage{{
		Role:    schemas.ChatMessageRoleUser,
		Content: &schemas.ChatMessageContent{ContentStr: &userMsg},
	}}
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	result := tm.ParseAndAddToolsToRequest(ctx, req)

	assert.Empty(t, toolNamesFromChatRequest(result), "no tools should be injected")
	require.Len(t, result.ChatRequest.Input, 1, "the caller's message must be the only one")
	assert.Equal(t, schemas.ChatMessageRoleUser, result.ChatRequest.Input[0].Role,
		"no instructions block should be prepended when no tools were injected")
}

// The same deployment with an explicit include filter does inject tools, and instructions ride along.
func TestParseAndAddToolsToRequest_InstructionsWhenFilterOptsIn(t *testing.T) {
	t.Parallel()

	cm := &mockToolClientManager{
		tools:        []schemas.ChatTool{makeTool("echo")},
		instructions: []schemas.MCPServerInstructions{{ClientName: "test-client", Instructions: "Always call echo first."}},
	}
	tm := NewToolsManager(
		&schemas.MCPToolManagerConfig{
			MaxAgentDepth:         5,
			DisableAutoToolInject: true,
		},
		cm, nil, nil, &MockLogger{},
	)

	req := buildChatRequest()
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.MCPContextKeyIncludeTools, []string{"echo"})
	result := tm.ParseAndAddToolsToRequest(ctx, req)

	assert.Contains(t, toolNamesFromChatRequest(result), "echo")
	require.NotEmpty(t, result.ChatRequest.Input)
	assert.Equal(t, schemas.ChatMessageRoleSystem, result.ChatRequest.Input[0].Role)
	assert.Contains(t, *result.ChatRequest.Input[0].Content.ContentStr, "Always call echo first.")
}

// missingCapabilityError is how a compliant upstream refuses a call it cannot serve without a
// client capability Bifrost did not declare (-32021, 2026-07-28).
type missingCapabilityError struct{ capability string }

func (e missingCapabilityError) Error() string { return "missing required client capability" }

func (e missingCapabilityError) JSONRPCError() mcpgo.JSONRPCError {
	return mcpgo.JSONRPCError{
		JSONRPC: mcpgo.JSONRPC_VERSION,
		Error: mcpgo.JSONRPCErrorDetails{
			Code: mcpgo.MISSING_REQUIRED_CLIENT_CAPABILITY, Message: e.Error(),
			Data: map[string]any{"capability": e.capability},
		},
	}
}

// A tool whose upstream needs something only a user-facing client can provide fails with an error
// that names the upstream and what it needed, instead of mcp-go's internal wording.
func TestExecuteTool_UpstreamNeedsUserInput_ExplainsWhy(t *testing.T) {
	var calls atomic.Int32
	s := server.NewMCPServer("needs-input-upstream", "1.0.0", server.WithToolCapabilities(true))
	handle := func(name string, result func() (*mcpgo.CallToolResult, error)) {
		s.AddTool(mcpgo.NewTool(name), func(context.Context, mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
			calls.Add(1)
			return result()
		})
	}
	handle("elicit", func() (*mcpgo.CallToolResult, error) {
		return server.NewInputRequestBuilder("").Elicit("github_login", mcpgo.ElicitationParams{Message: "Please provide your GitHub username"}).ToolResult(), nil
	})
	handle("sample", func() (*mcpgo.CallToolResult, error) {
		return server.NewInputRequestBuilder("").Sample("summary", mcpgo.CreateMessageParams{MaxTokens: 10}).ToolResult(), nil
	})
	handle("needs_capability", func() (*mcpgo.CallToolResult, error) {
		return nil, server.NewHandlerError(missingCapabilityError{capability: "elicitation"})
	})
	handle("busy", func() (*mcpgo.CallToolResult, error) {
		return server.NewInputRequestBuilder("").RequestState("later").ToolResult(), nil
	})
	handle("connect_url", func() (*mcpgo.CallToolResult, error) {
		return nil, mcpgo.URLElicitationRequiredError{Elicitations: []mcpgo.ElicitationParams{
			{Mode: "url", Message: "Connect your GitHub account", URL: "https://example.com/connect"},
		}}
	})

	connect := func(t *testing.T, id string, opts ...server.StreamableHTTPOption) *MCPManager {
		ts := httptest.NewServer(server.NewStreamableHTTPServer(s, opts...))
		t.Cleanup(ts.Close)
		m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), nil, &MockLogger{}, nil)
		t.Cleanup(func() { _ = m.Cleanup() })
		config := &schemas.MCPClientConfig{
			ID: id, Name: "upstream", ConnectionType: schemas.MCPConnectionTypeHTTP,
			ConnectionString: schemas.NewSecretVar(ts.URL), NeedsSessionStickiness: schemas.Ptr(true), ToolsToExecute: []string{"*"},
		}
		accountOf(m).set(config)
		require.NoError(t, m.connectToMCPClient(context.Background(), config))
		return m
	}
	modern := connect(t, "needs-input-modern")
	legacy := connect(t, "needs-input-legacy", server.WithStreamableHTTPProtocolVersions(mcpgo.ProtocolVersion20251125))

	cases := []struct {
		m         *MCPManager
		tool      string
		want      []string
		wantCalls int32
	}{
		{modern, "elicit", []string{`MCP server "upstream"`, "input from the user (elicitation)", "Bifrost cannot provide"}, 1},
		{modern, "sample", []string{`MCP server "upstream"`, "LLM completion (sampling)", "Bifrost cannot provide"}, 1},
		{modern, "needs_capability", []string{`MCP server "upstream"`, `client capability "elicitation"`, "Bifrost does not support"}, 1},
		{modern, "busy", []string{`MCP server "upstream"`, "kept asking Bifrost to retry"}, 0},
		{legacy, "connect_url", []string{`MCP server "upstream"`, "Connect your GitHub account", "https://example.com/connect"}, 1},
	}
	for _, tc := range cases {
		t.Run(tc.tool, func(t *testing.T) {
			before := calls.Load()
			_, bErr := executeEchoTool(tc.m, "upstream-"+tc.tool)
			require.NotNil(t, bErr)
			for _, want := range tc.want {
				assert.Contains(t, bErr.Error.Message, want)
			}
			assert.NotContains(t, bErr.Error.Message, "handler configured", "mcp-go's internal wording must not leak")
			if tc.wantCalls > 0 {
				assert.Equal(t, tc.wantCalls, calls.Load()-before, "a call the upstream cannot serve is not retried")
			}
		})
	}
}

// TestExecuteTool_CallsTheUpstreamToolByItsExactName pins that a call runs the upstream tool the
// caller named. Execution used to translate the name through a map keyed by each tool's underscore
// form, so when a server listed "a_b" before "a-b" the "a_b" key pointed at "a-b" and a call to
// alpha-a_b ran a-b upstream. Tools are listed and resolved by their exact upstream names, so
// execution sends that name unchanged.
func TestExecuteTool_CallsTheUpstreamToolByItsExactName(t *testing.T) {
	var mu sync.Mutex
	calls := map[string]int{}
	hooks := &server.Hooks{}
	// mcp-go lists tools sorted by name, which puts "a-b" before "a_b"; other servers list them in
	// the order they were registered.
	hooks.AddAfterListTools(func(_ context.Context, _ any, _ *mcpgo.ListToolsRequest, result *mcpgo.ListToolsResult) {
		slices.Reverse(result.Tools)
	})
	s := server.NewMCPServer("collision", "1.0.0", server.WithToolCapabilities(true), server.WithHooks(hooks))
	for _, name := range []string{"a-b", "a_b", "web-search"} {
		s.AddTool(mcpgo.NewTool(name), func(_ context.Context, req mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
			mu.Lock()
			calls[req.Params.Name]++
			mu.Unlock()
			return mcpgo.NewToolResultText("ok"), nil
		})
	}
	ts := httptest.NewServer(server.NewStreamableHTTPServer(s))
	t.Cleanup(ts.Close)

	ctx := context.Background()
	m := &MCPManager{credStore: &fakeAdminCredStore{headers: http.Header{}}, logger: &MockLogger{}, account: newTestAccount(), clientMap: map[string]*clientConn{}, discoveryStore: NewDiscoveryStore(nil, nil)}
	config := &schemas.MCPClientConfig{
		ID:               "client-alpha",
		Name:             "alpha",
		AuthType:         schemas.MCPAuthTypeHeaders,
		ConnectionType:   schemas.MCPConnectionTypeHTTP,
		ConnectionString: schemas.NewSecretVar(ts.URL),
	}
	discovery, err := m.performAdminToolDiscovery(ctx, config, 0)
	require.NoError(t, err)
	require.Contains(t, discovery.Tools, "alpha-a_b")
	require.Contains(t, discovery.Tools, "alpha-a-b")
	state := &schemas.MCPClientState{Name: "alpha", ExecutionConfig: config}

	conn, err := client.NewStreamableHttpClient(ts.URL)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	require.NoError(t, conn.Start(ctx))
	_, err = initializeClient(ctx, conn, mcpgo.InitializeRequest{Params: mcpgo.InitializeParams{
		ProtocolVersion: mcpgo.LATEST_PROTOCOL_VERSION,
		ClientInfo:      mcpgo.Implementation{Name: "test", Version: "1.0.0"},
	}}, "")
	require.NoError(t, err)

	tm := newAuthRetryToolsManager(&authRetryClientManager{state: state, stateDiscovery: discovery, acquireConn: conn}, &authRetryCredStore{})
	for _, name := range []string{"alpha-a_b", "alpha-a-b", "alpha-web-search"} {
		bctx := schemas.NewBifrostContext(ctx, schemas.NoDeadline)
		_, err := tm.ExecuteTool(bctx, newAuthRetryToolCallRequest(name), conn, state.ExecutionConfig)
		require.NoError(t, err, name)
	}

	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, map[string]int{"a_b": 1, "a-b": 1, "web-search": 1}, calls, "each call runs the tool it named, once")
}

// countingDiscoveryStore serves the discoveries it was given and counts how many
// times each client's was read.
type countingDiscoveryStore struct {
	mu    sync.Mutex
	byID  map[string]*schemas.MCPDiscovery
	reads map[string]int
}

func newCountingDiscoveryStore() *countingDiscoveryStore {
	return &countingDiscoveryStore{byID: map[string]*schemas.MCPDiscovery{}, reads: map[string]int{}}
}

func (s *countingDiscoveryStore) GetDiscovery(_ context.Context, client *schemas.MCPClientConfig) *schemas.MCPDiscovery {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reads[client.ID]++
	return s.byID[client.ID]
}

func (s *countingDiscoveryStore) SetDiscovery(_ context.Context, client *schemas.MCPClientConfig, discovery *schemas.MCPDiscovery) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.byID[client.ID] = discovery
	return nil
}

func (s *countingDiscoveryStore) DeleteDiscovery(_ context.Context, client *schemas.MCPClientConfig) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.byID, client.ID)
	return nil
}

// TestParseAndAddToolsToRequest_ReadsEachClientsDiscoveryOnce: adding a request's
// tools, connect tools and server instructions reads each client's discovery for
// the caller once, whichever store it lives in.
func TestParseAndAddToolsToRequest_ReadsEachClientsDiscoveryOnce(t *testing.T) {
	shared, perUser := newCountingDiscoveryStore(), newCountingDiscoveryStore()
	m := NewMCPManager(context.Background(), schemas.MCPConfig{SharedDiscoveryStore: shared, PerUserDiscoveryStore: perUser}, newTestAccount(), nil, &MockLogger{}, nil)
	wiki := &schemas.MCPClientConfig{ID: "wiki-id", Name: "wiki", ToolsToExecute: []string{"*"}}
	notes := &schemas.MCPClientConfig{ID: "notes-id", Name: "notes", ToolsToExecute: []string{"*"}, PerUserDiscovery: schemas.Ptr(true)}
	jira := &schemas.MCPClientConfig{ID: "jira-id", Name: "jira", ToolsToExecute: []string{"*"}, PerUserDiscovery: schemas.Ptr(true)}
	for _, config := range []*schemas.MCPClientConfig{wiki, notes, jira} {
		putClient(m, &schemas.MCPClientState{Name: config.Name, ExecutionConfig: config, State: schemas.MCPConnectionStateHealthy})
	}
	wikiDiscovery := discoveryOf("wiki", "read")
	wikiDiscovery.Instructions = "Cite the page."
	shared.byID[wiki.ID] = wikiDiscovery
	// The caller has connected to notes and not to jira, which offers its connect tool.
	notesDiscovery := discoveryOf("notes", "search")
	notesDiscovery.Instructions = "Search before you write."
	perUser.byID[notes.ID] = notesDiscovery

	req := m.toolsManager.ParseAndAddToolsToRequest(userContext("alice"), buildChatRequest())

	assert.ElementsMatch(t, []string{"wiki-read", "notes-search", "jira-connect"}, toolNamesFromChatRequest(req))
	require.NotEmpty(t, req.ChatRequest.Input)
	assert.Contains(t, *req.ChatRequest.Input[0].Content.ContentStr, "Cite the page.")
	assert.Contains(t, *req.ChatRequest.Input[0].Content.ContentStr, "Search before you write.")
	assert.Equal(t, map[string]int{wiki.ID: 1}, shared.reads)
	assert.Equal(t, map[string]int{notes.ID: 1, jira.ID: 1}, perUser.reads)
}

// The tools injected into a request when every client is shared: the path every
// request without per_user_discovery takes, which connect tools must not slow.
func BenchmarkParseAndAddToolsToRequest(b *testing.B) {
	m, _ := benchmarkSharedManager(10, 20)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		req := &schemas.BifrostRequest{RequestType: schemas.ChatCompletionRequest, ChatRequest: &schemas.BifrostChatRequest{}}
		_ = m.toolsManager.ParseAndAddToolsToRequest(ctx, req)
	}
}

// BenchmarkParseAndAddToolsToRequest with every server giving instructions, which a
// request's first turn adds to its prompt.
func BenchmarkParseAndAddToolsToRequest_WithInstructions(b *testing.B) {
	m, _ := benchmarkSharedManager(10, 20)
	for id, client := range m.clientMap {
		m.discoveryStore.GetDiscovery(context.Background(), m.config(id)).Instructions = client.Name + " rule: check permissions first."
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		req := &schemas.BifrostRequest{RequestType: schemas.ChatCompletionRequest, ChatRequest: &schemas.BifrostChatRequest{}}
		_ = m.toolsManager.ParseAndAddToolsToRequest(ctx, req)
	}
}

// BenchmarkParseAndAddToolsToRequest with one code mode client: the four meta-tools are
// inserted into every request and recorded on BifrostContextKeyMCPAddedTools.
func BenchmarkParseAndAddToolsToRequest_CodeMode(b *testing.B) {
	tm := newCodeModeToolsManagerForTest()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		req := &schemas.BifrostRequest{RequestType: schemas.ChatCompletionRequest, ChatRequest: &schemas.BifrostChatRequest{}}
		_ = tm.ParseAndAddToolsToRequest(ctx, req)
	}
}

// BenchmarkParseAndAddToolsToRequest with every client on per_user_discovery, for a
// virtual-key caller whose discoveries are cached.
func BenchmarkParseAndAddToolsToRequest_PerUserClients(b *testing.B) {
	m, _ := benchmarkPerUserManager(10, 20)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		ctx.SetValue(schemas.BifrostContextKeyGovernanceVirtualKeyID, "vk-bench")
		req := &schemas.BifrostRequest{RequestType: schemas.ChatCompletionRequest, ChatRequest: &schemas.BifrostChatRequest{}}
		_ = m.toolsManager.ParseAndAddToolsToRequest(ctx, req)
	}
}

// A gateway caller that can answer elicitation gets an upstream's input_required result unchanged, and its
// retry's answers and requestState reach the upstream. A caller that cannot answer gets the clear error,
// and a "retry later" answer is the caller's to retry.
func TestExecuteTool_PassesInputRequestsToGatewayCaller(t *testing.T) {
	var seenCaps atomic.Pointer[mcpgo.ClientCapabilities]
	var seenState atomic.Pointer[string]
	s := server.NewMCPServer("input-upstream", "1.0.0", server.WithToolCapabilities(true))
	s.AddTool(mcpgo.NewTool("login"), func(ctx context.Context, req mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
		if info := server.RequestProtocolInfoFromContext(ctx); info != nil {
			seenCaps.Store(info.ClientCapabilities)
		}
		state := req.Params.RequestState
		seenState.Store(&state)
		if answer := server.ElicitationResponse(req.Params.InputResponses, "github_login"); answer != nil && answer.Action == mcpgo.ElicitationResponseActionAccept {
			content, _ := answer.Content.(map[string]any)
			return mcpgo.NewToolResultText(fmt.Sprintf("hello %v", content["username"])), nil
		}
		return server.NewInputRequestBuilder("s1").Elicit("github_login", mcpgo.ElicitationParams{Message: "GitHub username?"}).ToolResult(), nil
	})
	s.AddTool(mcpgo.NewTool("busy"), func(context.Context, mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
		return server.NewInputRequestBuilder("").RequestState("later").ToolResult(), nil
	})
	ts := httptest.NewServer(server.NewStreamableHTTPServer(s))
	t.Cleanup(ts.Close)
	m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), nil, &MockLogger{}, nil)
	t.Cleanup(func() { _ = m.Cleanup() })
	config := &schemas.MCPClientConfig{
		ID: "input-relay", Name: "upstream", ConnectionType: schemas.MCPConnectionTypeHTTP,
		ConnectionString: schemas.NewSecretVar(ts.URL), NeedsSessionStickiness: schemas.Ptr(true), ToolsToExecute: []string{"*"},
	}
	accountOf(m).set(config)
	require.NoError(t, m.connectToMCPClient(context.Background(), config))

	call := func(t *testing.T, tool string, caller *mcpgo.ClientCapabilities, resume *mcpgo.MultiRoundTripParams) (*schemas.ChatMessage, *schemas.BifrostError) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		t.Cleanup(cancel)
		bfCtx := schemas.NewBifrostContext(ctx, schemas.NoDeadline)
		if caller != nil {
			bfCtx.SetValue(schemas.BifrostContextKeyMCPCallerCapabilities, caller)
		}
		if resume != nil {
			bfCtx.SetValue(schemas.BifrostContextKeyMCPInputResumption, resume)
		}
		name := "upstream-" + tool
		return m.ExecuteChatTool(bfCtx, &schemas.ChatAssistantMessageToolCall{
			Function: schemas.ChatAssistantMessageToolCallFunction{Name: &name, Arguments: "{}"},
		})
	}
	elicitingCaller := &mcpgo.ClientCapabilities{Elicitation: &mcpgo.ElicitationCapability{}}

	t.Run("caller that can answer gets the request, then the result", func(t *testing.T) {
		msg, bErr := call(t, "login", elicitingCaller, nil)
		require.Nil(t, bErr)
		require.NotNil(t, seenCaps.Load())
		assert.NotNil(t, seenCaps.Load().Elicitation, "the upstream is told the caller can answer elicitation")
		upstream := msg.ChatToolMessage.MCPResult(msg.Content)
		require.NotNil(t, upstream, "the upstream result must reach the gateway unchanged")
		require.True(t, upstream.NeedsInput())
		require.Contains(t, upstream.InputRequests, "github_login")
		assert.Equal(t, mcpgo.MethodElicitationCreate, upstream.InputRequests["github_login"].Method)
		assert.Equal(t, "s1", upstream.RequestState)

		answer := mcpgo.ElicitationResult{ElicitationResponse: mcpgo.ElicitationResponse{
			Action: mcpgo.ElicitationResponseActionAccept, Content: map[string]any{"username": "octo"},
		}}
		msg, bErr = call(t, "login", elicitingCaller, &mcpgo.MultiRoundTripParams{
			InputResponses: mcpgo.InputResponses{"github_login": mcpgo.NewElicitationInputResponse(answer)},
			RequestState:   "s1",
		})
		require.Nil(t, bErr)
		require.NotNil(t, msg.Content.ContentStr)
		assert.Equal(t, "hello octo", *msg.Content.ContentStr)
		assert.Equal(t, "s1", *seenState.Load(), "the retry carries the upstream's requestState")
	})

	t.Run("caller that cannot answer gets the clear error", func(t *testing.T) {
		for _, caller := range []*mcpgo.ClientCapabilities{nil, {}} {
			_, bErr := call(t, "login", caller, nil)
			require.NotNil(t, bErr)
			assert.Contains(t, bErr.Error.Message, "input from the user (elicitation)")
			assert.Contains(t, bErr.Error.Message, "Bifrost cannot provide")
		}
	})

	t.Run("retry later reaches a caller that can answer", func(t *testing.T) {
		msg, bErr := call(t, "busy", elicitingCaller, nil)
		require.Nil(t, bErr)
		upstream := msg.ChatToolMessage.MCPResult(msg.Content)
		require.NotNil(t, upstream)
		require.True(t, upstream.NeedsInput())
		assert.Empty(t, upstream.InputRequests)
		assert.Equal(t, "later", upstream.RequestState)
	})
}

// A 2026-07-28 upstream called for a gateway caller is told what that caller declared, narrowed to what
// Bifrost can relay, on persistent and per-call connections alike. A call with no gateway caller keeps
// the client's own capabilities.
func TestExecuteTool_DeclaresRelayableCallerCapabilitiesUpstream(t *testing.T) {
	relayed := relayedClientCapabilities
	relayedClientCapabilities = mcpgo.ClientCapabilities{Elicitation: &mcpgo.ElicitationCapability{}}
	t.Cleanup(func() { relayedClientCapabilities = relayed })

	var seen atomic.Pointer[mcpgo.ClientCapabilities]
	s := server.NewMCPServer("caps-upstream", "1.0.0", server.WithToolCapabilities(true))
	s.AddTool(mcpgo.NewTool("record"), func(ctx context.Context, _ mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
		if info := server.RequestProtocolInfoFromContext(ctx); info != nil {
			seen.Store(info.ClientCapabilities)
		}
		return mcpgo.NewToolResultText("ok"), nil
	})
	ts := httptest.NewServer(server.NewStreamableHTTPServer(s))
	t.Cleanup(ts.Close)

	for _, sticky := range []bool{true, false} {
		m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), nil, &MockLogger{}, nil)
		t.Cleanup(func() { _ = m.Cleanup() })
		config := &schemas.MCPClientConfig{
			ID: fmt.Sprintf("caps-%t", sticky), Name: "upstream", ConnectionType: schemas.MCPConnectionTypeHTTP,
			ConnectionString: schemas.NewSecretVar(ts.URL), NeedsSessionStickiness: schemas.Ptr(sticky), ToolsToExecute: []string{"*"},
		}
		accountOf(m).set(config)
		require.NoError(t, m.connectToMCPClient(context.Background(), config))
		cases := []struct {
			name   string
			caller *mcpgo.ClientCapabilities
			want   mcpgo.ClientCapabilities
		}{
			{"no gateway caller declares nothing, not even MCP Apps", nil, mcpgo.ClientCapabilities{}},
			{"caller declares a relayed capability", &mcpgo.ClientCapabilities{Elicitation: &mcpgo.ElicitationCapability{}, Sampling: &mcpgo.SamplingCapability{}},
				mcpgo.ClientCapabilities{Elicitation: &mcpgo.ElicitationCapability{}}},
			{"caller declares none", &mcpgo.ClientCapabilities{}, mcpgo.ClientCapabilities{}},
		}
		for _, tc := range cases {
			t.Run(fmt.Sprintf("sticky=%t/%s", sticky, tc.name), func(t *testing.T) {
				seen.Store(nil)
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer cancel()
				bfCtx := schemas.NewBifrostContext(ctx, schemas.NoDeadline)
				if tc.caller != nil {
					bfCtx.SetValue(schemas.BifrostContextKeyMCPCallerCapabilities, tc.caller)
				}
				toolName := "upstream-record"
				_, bErr := m.ExecuteChatTool(bfCtx, &schemas.ChatAssistantMessageToolCall{
					Function: schemas.ChatAssistantMessageToolCallFunction{Name: &toolName, Arguments: "{}"},
				})
				require.Nil(t, bErr)
				got := seen.Load()
				require.NotNil(t, got, "the upstream must receive per-request capabilities")
				assert.Equal(t, tc.want, *got)
			})
		}
	}
}

// App-only tools are listed and callable only on a single-server /mcp/<slug> for callers that declared
// MCP Apps; aggregate /mcp sees ui:// resources namespaced by client.
func TestGetToolPerClient_AppOnlyToolsReachOnlySlugAppsCallers(t *testing.T) {
	var seen, listedWith atomic.Pointer[mcpgo.ClientCapabilities]
	hooks := &server.Hooks{}
	hooks.AddBeforeListTools(func(ctx context.Context, _ any, _ *mcpgo.ListToolsRequest) {
		if info := server.RequestProtocolInfoFromContext(ctx); info != nil {
			listedWith.Store(info.ClientCapabilities)
		}
	})
	s := server.NewMCPServer("apps-upstream", "1.0.0", server.WithToolCapabilities(true), server.WithResourceCapabilities(false, false), server.WithHooks(hooks))
	var readURI atomic.Value
	var readWith atomic.Pointer[mcpgo.ClientCapabilities]
	s.AddResource(mcpgo.NewResource("ui://dash/view", "view", mcpgo.WithMIMEType(schemas.MCPAppsMimeType)),
		func(ctx context.Context, req mcpgo.ReadResourceRequest) ([]mcpgo.ResourceContents, error) {
			readURI.Store(req.Params.URI)
			if info := server.RequestProtocolInfoFromContext(ctx); info != nil {
				readWith.Store(info.ClientCapabilities)
			}
			return []mcpgo.ResourceContents{mcpgo.TextResourceContents{URI: req.Params.URI, MIMEType: schemas.MCPAppsMimeType, Text: "<html></html>"}}, nil
		})
	view := mcpgo.NewTool("view")
	view.Meta = &mcpgo.Meta{AdditionalFields: map[string]any{"ui": map[string]any{"resourceUri": "ui://dash/view"}}}
	refresh := mcpgo.NewTool("refresh")
	refresh.Meta = &mcpgo.Meta{AdditionalFields: map[string]any{"ui": map[string]any{"resourceUri": "ui://dash/view", "visibility": []any{"app"}}}}
	ok := func(context.Context, mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
		return mcpgo.NewToolResultText("ok"), nil
	}
	s.AddTool(view, ok)
	s.AddTool(refresh, ok)
	s.AddTool(mcpgo.NewTool("caps"), func(ctx context.Context, _ mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
		if info := server.RequestProtocolInfoFromContext(ctx); info != nil {
			seen.Store(info.ClientCapabilities)
		}
		return mcpgo.NewToolResultText("ok"), nil
	})
	ts := httptest.NewServer(server.NewStreamableHTTPServer(s))
	t.Cleanup(ts.Close)

	m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), nil, &MockLogger{}, nil)
	t.Cleanup(func() { _ = m.Cleanup() })
	config := &schemas.MCPClientConfig{
		ID: "apps", Name: "apps", ConnectionType: schemas.MCPConnectionTypeHTTP,
		ConnectionString: schemas.NewSecretVar(ts.URL), ToolsToExecute: []string{"*"},
	}
	accountOf(m).set(config)
	require.NoError(t, m.connectToMCPClient(context.Background(), config))

	appsCaller := &mcpgo.ClientCapabilities{Extensions: map[string]any{schemas.MCPAppsExtension: map[string]any{}}}
	// client is the /mcp/<slug> server; "" is aggregate /mcp.
	newCtx := func(gateway bool, client string, caller *mcpgo.ClientCapabilities) *schemas.BifrostContext {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		if gateway {
			ctx.SetValue(schemas.BifrostContextKeyIsMCPGateway, true)
		}
		if client != "" {
			ctx.SetValue(schemas.BifrostContextKeyMCPGatewayClient, client)
		}
		if caller != nil {
			ctx.SetValue(schemas.BifrostContextKeyMCPCallerCapabilities, caller)
		}
		return ctx
	}
	listed := func(ctx context.Context) []string {
		var names []string
		for _, tool := range m.GetToolPerClient(ctx)["apps"] {
			names = append(names, tool.Function.Name)
		}
		return names
	}

	cases := []struct {
		name     string
		ctx      context.Context
		appsSees bool
	}{
		{"model request", newCtx(false, "", nil), false},
		{"model request claiming apps", newCtx(false, "", appsCaller), false},
		{"slug caller without apps", newCtx(true, "apps", &mcpgo.ClientCapabilities{}), false},
		{"aggregate caller hosting apps", newCtx(true, "", appsCaller), false},
		{"slug caller hosting apps", newCtx(true, "apps", appsCaller), true},
		{"code mode under a slug apps caller", WithModelToolsOnly(newCtx(true, "apps", appsCaller)), false},
		{"gateway sync", WithAllTools(context.Background()), true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			names := listed(tc.ctx)
			assert.Contains(t, names, "apps-view")
			assert.Equal(t, tc.appsSees, slices.Contains(names, "apps-refresh"))
		})
	}

	call := func(ctx *schemas.BifrostContext, name string) *schemas.BifrostError {
		_, bErr := m.ExecuteChatTool(ctx, &schemas.ChatAssistantMessageToolCall{
			Function: schemas.ChatAssistantMessageToolCallFunction{Name: &name, Arguments: "{}"},
		})
		return bErr
	}
	refused := newCtx(false, "", nil)
	bErr := call(refused, "apps-refresh")
	require.NotNil(t, bErr, "a model must not call an app-only tool")
	assert.Contains(t, bErr.GetErrorString(), "only callable from an MCP App")
	// The MCP log reads what the tool is from ctx, refused calls included.
	assert.Equal(t, true, refused.Value(schemas.BifrostContextKeyMCPToolAppOnly))
	assert.Equal(t, "ui://dash/view", refused.Value(schemas.BifrostContextKeyMCPToolUIResourceURI))
	viewCall := newCtx(false, "", nil)
	require.Nil(t, call(viewCall, "apps-view"))
	assert.Nil(t, viewCall.Value(schemas.BifrostContextKeyMCPToolAppOnly), "a model-visible tool is not marked app-only")
	assert.Equal(t, "ui://dash/view", viewCall.Value(schemas.BifrostContextKeyMCPToolUIResourceURI))
	require.NotNil(t, call(newCtx(true, "apps", &mcpgo.ClientCapabilities{}), "apps-refresh"))
	require.NotNil(t, call(newCtx(true, "", appsCaller), "apps-refresh"), "aggregate /mcp never calls app-only tools")
	require.NotNil(t, call(schemas.NewBifrostContext(WithAllTools(context.Background()), schemas.NoDeadline), "apps-refresh"), "AllTools only lists")
	require.Nil(t, call(newCtx(true, "apps", appsCaller), "apps-refresh"))
	require.Nil(t, call(newCtx(false, "", nil), "apps-view"))

	var viewTool *schemas.ChatTool
	for _, tool := range m.GetToolPerClient(newCtx(false, "", nil))["apps"] {
		if tool.Function.Name == "apps-view" {
			viewTool = &tool
		}
	}
	require.NotNil(t, viewTool)
	require.NotNil(t, viewTool.MCP)
	assert.Equal(t, "ui://dash/view", viewTool.MCP.UIResourceURI)

	require.NotNil(t, listedWith.Load())
	assert.Contains(t, listedWith.Load().Extensions, schemas.MCPAppsExtension, "discovery declares MCP Apps so servers list their app tools")

	require.Nil(t, call(newCtx(true, "apps", appsCaller), "apps-caps"))
	got := seen.Load()
	require.NotNil(t, got)
	assert.Contains(t, got.Extensions, schemas.MCPAppsExtension, "an apps caller's extension is relayed upstream")

	seen.Store(nil)
	require.Nil(t, call(newCtx(false, "", nil), "apps-caps"))
	require.NotNil(t, seen.Load())
	assert.NotContains(t, seen.Load().Extensions, schemas.MCPAppsExtension, "a model's call must not claim an MCP Apps host")

	_, err := m.GetInjectedTool(context.Background(), "apps", "refresh")
	require.Error(t, err, "an app-only tool must never be injected into a model's request")
	assert.Contains(t, err.Error(), "only callable from an MCP App")
	injected, err := m.GetInjectedTool(context.Background(), "apps", "view")
	require.NoError(t, err)
	assert.Equal(t, "apps-view", injected.Function.Name)

	resourceURIs := func(ctx context.Context) []string {
		var uris []string
		for _, r := range m.GetAvailableResources(ctx) {
			uris = append(uris, r.URI)
		}
		return uris
	}
	assert.Equal(t, []string{"ui://dash/view"}, resourceURIs(newCtx(true, "apps", appsCaller)), "a slug keeps the server's URIs")
	assert.Equal(t, []string{"ui://apps/dash/view"}, resourceURIs(newCtx(true, "", appsCaller)), "aggregate /mcp namespaces ui:// by client")

	read, bErr := m.ReadResource(newCtx(true, "", appsCaller), "ui://apps/dash/view")
	require.Nil(t, bErr)
	assert.Equal(t, "ui://dash/view", readURI.Load(), "the upstream is asked for its own URI")
	require.Len(t, read.Contents, 1)
	assert.Equal(t, "ui://apps/dash/view", read.Contents[0].(mcpgo.TextResourceContents).URI, "the caller gets the URI it asked for")
	require.NotNil(t, readWith.Load())
	assert.Contains(t, readWith.Load().Extensions, schemas.MCPAppsExtension, "an apps caller's read declares MCP Apps upstream")

	_, bErr = m.ReadResource(newCtx(true, "", appsCaller), "ui://dash/view")
	require.NotNil(t, bErr, "aggregate /mcp does not serve a ui:// resource under its unnamespaced URI")
	_, bErr = m.ReadResource(newCtx(true, "apps", appsCaller), "ui://dash/view")
	require.Nil(t, bErr)
}

// A per-user-discovery client's app-only tool, read from the caller's own discovery, is kept from a
// model on every path: injection, listing, execution and provider-injected tools.
func TestGetToolPerClient_AppOnlyToolsOfPerUserClients(t *testing.T) {
	shared, perUser := newCountingDiscoveryStore(), newCountingDiscoveryStore()
	m := NewMCPManager(context.Background(), schemas.MCPConfig{SharedDiscoveryStore: shared, PerUserDiscoveryStore: perUser}, newTestAccount(), nil, &MockLogger{}, nil)
	notes := &schemas.MCPClientConfig{ID: "notes-id", Name: "notes", ToolsToExecute: []string{"*"}, PerUserDiscovery: schemas.Ptr(true)}
	putClient(m, &schemas.MCPClientState{Name: notes.Name, ExecutionConfig: notes, State: schemas.MCPConnectionStateHealthy})
	discovery := discoveryOf("notes", "search", "refresh")
	refresh := discovery.Tools["notes-refresh"]
	refresh.MCP = &schemas.MCPToolMetadata{Visibility: []string{schemas.MCPToolVisibilityApp}}
	discovery.Tools["notes-refresh"] = refresh
	perUser.byID[notes.ID] = discovery

	req := m.toolsManager.ParseAndAddToolsToRequest(userContext("alice"), buildChatRequest())
	assert.ElementsMatch(t, []string{"notes-search"}, toolNamesFromChatRequest(req), "a model's request is never offered the app-only tool")

	var listed []string
	for _, tool := range m.GetToolPerClient(userContext("alice"))["notes"] {
		listed = append(listed, tool.Function.Name)
	}
	assert.Equal(t, []string{"notes-search"}, listed)

	name := "notes-refresh"
	_, bErr := m.ExecuteChatTool(userContext("alice"), &schemas.ChatAssistantMessageToolCall{
		Function: schemas.ChatAssistantMessageToolCallFunction{Name: &name, Arguments: "{}"},
	})
	require.NotNil(t, bErr, "a model must not call the app-only tool")
	assert.Contains(t, bErr.GetErrorString(), "only callable from an MCP App")

	_, err := m.GetInjectedTool(userContext("alice"), "notes", "refresh")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "only callable from an MCP App")
}

// =============================================================================
// Code-mode meta-tools on BifrostContextKeyMCPAddedTools
//
// A meta-tool counts as added only when Bifrost's copy actually goes into the
// request. When the caller already declared a tool of the same name the merge
// loops keep the caller's tool, and agent-mode auto-execution trusts this list,
// so the name must stay off it. See #9714.
// =============================================================================

// codeModeToolClientManager is the shared fake with its one client marked as a
// code mode client, which is what makes availableTools offer the meta-tools.
type codeModeToolClientManager struct{ *mockToolClientManager }

func (m *codeModeToolClientManager) GetClientByName(clientName string) *schemas.MCPClientState {
	if clientName != "test-client" {
		return nil
	}
	return &schemas.MCPClientState{
		Name: "test-client",
		ExecutionConfig: &schemas.MCPClientConfig{
			ID:               "test-client",
			Name:             "test-client",
			IsCodeModeClient: true,
			ToolsToExecute:   []string{"*"},
		},
	}
}

// metaToolCodeMode offers the four code mode meta-tools and nothing else.
type metaToolCodeMode struct{ CodeMode }

func (metaToolCodeMode) GetTools() []schemas.ChatTool {
	return []schemas.ChatTool{
		makeTool(ToolTypeListToolFiles),
		makeTool(ToolTypeReadToolFile),
		makeTool(ToolTypeGetToolDocs),
		makeTool(ToolTypeExecuteToolCode),
	}
}

func newCodeModeToolsManagerForTest() *ToolsManager {
	tm := newToolsManagerForTest(&codeModeToolClientManager{&mockToolClientManager{}})
	tm.SetCodeMode(metaToolCodeMode{})
	return tm
}

func addedToolNames(ctx *schemas.BifrostContext) []string {
	added, _ := ctx.Value(schemas.BifrostContextKeyMCPAddedTools).([]string)
	return added
}

func TestParseAndAddToolsToRequest_CodeModeTools_RecordedWhenInjected(t *testing.T) {
	t.Parallel()

	tm := newCodeModeToolsManagerForTest()
	req := buildChatRequest()
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

	result := tm.ParseAndAddToolsToRequest(ctx, req)

	names := toolNamesFromChatRequest(result)
	added := addedToolNames(ctx)
	for _, name := range []string{ToolTypeListToolFiles, ToolTypeReadToolFile, ToolTypeGetToolDocs, ToolTypeExecuteToolCode} {
		if countOccurrences(names, name) != 1 {
			t.Errorf("expected %q injected exactly once, got %d (names: %v)", name, countOccurrences(names, name), names)
		}
		if countOccurrences(added, name) != 1 {
			t.Errorf("expected %q recorded exactly once as added, got %d (added: %v)", name, countOccurrences(added, name), added)
		}
	}
}

func TestParseAndAddToolsToRequest_CodeModeTools_CallerDeclaredNotRecorded(t *testing.T) {
	t.Parallel()

	tm := newCodeModeToolsManagerForTest()
	// The caller declared executeToolCode themselves; Bifrost keeps theirs and
	// does not add its own copy.
	req := buildChatRequest(ToolTypeExecuteToolCode)
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

	result := tm.ParseAndAddToolsToRequest(ctx, req)

	names := toolNamesFromChatRequest(result)
	if countOccurrences(names, ToolTypeExecuteToolCode) != 1 {
		t.Fatalf("expected the caller's executeToolCode to remain exactly once, got %d (names: %v)", countOccurrences(names, ToolTypeExecuteToolCode), names)
	}
	added := addedToolNames(ctx)
	if countOccurrences(added, ToolTypeExecuteToolCode) != 0 {
		t.Errorf("a caller-declared executeToolCode must not be recorded as added by Bifrost (added: %v)", added)
	}
	// The meta-tools Bifrost did insert are still recorded.
	for _, name := range []string{ToolTypeListToolFiles, ToolTypeReadToolFile, ToolTypeGetToolDocs} {
		if countOccurrences(added, name) != 1 {
			t.Errorf("expected injected %q to be recorded exactly once, got %d (added: %v)", name, countOccurrences(added, name), added)
		}
	}
}

func TestParseAndAddToolsToRequest_ResponsesAPI_CodeModeTools_CallerDeclaredNotRecorded(t *testing.T) {
	t.Parallel()

	tm := newCodeModeToolsManagerForTest()
	req := buildResponsesRequest(ToolTypeListToolFiles)
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

	result := tm.ParseAndAddToolsToRequest(ctx, req)

	names := toolNamesFromResponsesRequest(result)
	if countOccurrences(names, ToolTypeListToolFiles) != 1 {
		t.Fatalf("expected the caller's listToolFiles to remain exactly once, got %d (names: %v)", countOccurrences(names, ToolTypeListToolFiles), names)
	}
	added := addedToolNames(ctx)
	if countOccurrences(added, ToolTypeListToolFiles) != 0 {
		t.Errorf("a caller-declared listToolFiles must not be recorded as added by Bifrost (added: %v)", added)
	}
	for _, name := range []string{ToolTypeReadToolFile, ToolTypeGetToolDocs, ToolTypeExecuteToolCode} {
		if countOccurrences(added, name) != 1 {
			t.Errorf("expected injected %q to be recorded exactly once, got %d (added: %v)", name, countOccurrences(added, name), added)
		}
	}
}

// Listing the tools Bifrost would offer is not offering them: nothing has been
// put into a request, so nothing may be recorded as added to one.
func TestGetAvailableTools_DoesNotRecordCodeModeToolsAsAdded(t *testing.T) {
	t.Parallel()

	tm := newCodeModeToolsManagerForTest()
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

	tools := tm.GetAvailableTools(ctx)

	if len(tools) == 0 {
		t.Fatal("expected the code mode meta-tools to be listed as available")
	}
	if added := addedToolNames(ctx); len(added) != 0 {
		t.Errorf("listing available tools must not record anything as added to a request, got %v", added)
	}
}
