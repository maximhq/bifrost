package anthropic

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
)

// TestValidateChatToolsForProvider locks in the partition:
// function/custom tools always survive; server tools survive only when the
// target provider's ProviderFeatures flag is true for that tool type.
func TestValidateChatToolsForProvider(t *testing.T) {
	fnTool := schemas.ChatTool{
		Type:     schemas.ChatToolTypeFunction,
		Function: &schemas.ChatToolFunction{Name: "get_weather"},
	}
	serverTool := func(tpe, name string) schemas.ChatTool {
		return schemas.ChatTool{Type: schemas.ChatToolType(tpe), Name: name}
	}

	cases := []struct {
		name        string
		provider    schemas.ModelProvider
		model       string // defaults to claude-opus-4-5
		input       []schemas.ChatTool
		wantKeep    int
		wantDropped []string
		assertNotes string
	}{
		{
			name:     "function tools always survive on any provider",
			provider: schemas.Bedrock,
			input:    []schemas.ChatTool{fnTool, fnTool},
			wantKeep: 2,
		},
		{
			name:     "bedrock keeps web_search + code_execution via Nova carve-out on nova 2, matching the Responses-path validator",
			provider: schemas.Bedrock,
			model:    "us.amazon.nova-2-lite-v1:0",
			input: []schemas.ChatTool{
				serverTool("web_search_20260209", "web_search"),
				serverTool("code_execution_20250825", "code_execution"),
			},
			// WebSearch/CodeExecution are false for Bedrock, but WebSearchNova/
			// CodeExecNova are true for Nova 2 — the Chat path must match the
			// Responses path, or a Nova2 request loses the tool at validation time
			// before it reaches the Nova-system-tool conversion.
			wantKeep:    2,
			assertNotes: "Bedrock has WebSearch=false, WebSearchNova=true (nova_grounding); CodeExecution=false, CodeExecNova=true (nova_code_interpreter)",
		},
		{
			name:     "bedrock claude drops web_search + code_execution (no Nova carve-out)",
			provider: schemas.Bedrock,
			input: []schemas.ChatTool{
				serverTool("web_search_20250305", "web_search"),
				serverTool("code_execution_20250825", "code_execution"),
			},
			wantKeep:    0,
			wantDropped: []string{"web_search_20250305", "code_execution_20250825"},
		},
		{
			name:     "bedrock drops web_fetch + mcp_toolset",
			provider: schemas.Bedrock,
			input: []schemas.ChatTool{
				serverTool("web_fetch_20260309", "web_fetch"),
				serverTool("mcp_toolset", "notion"),
			},
			wantKeep:    0,
			wantDropped: []string{"web_fetch_20260309", "mcp_toolset"},
		},
		{
			name:     "bedrock keeps computer/bash/memory/text_editor and tool_search",
			provider: schemas.Bedrock,
			input: []schemas.ChatTool{
				serverTool("computer_20251124", "computer"),
				serverTool("bash_20250124", "bash"),
				serverTool("memory_20250818", "memory"),
				serverTool("text_editor_20250728", "str_replace_based_edit_tool"),
				serverTool("tool_search_tool_bm25", "tool_search_tool_bm25"),
			},
			// tool-search-tool-2025-10-19 is InvokeModel-only per AWS's docs; the
			// Bedrock provider routes tool_search requests to InvokeModel (#6825).
			wantKeep: 5,
		},
		{
			name:     "bedrock partial drop mixes function + server tools",
			provider: schemas.Bedrock,
			input: []schemas.ChatTool{
				fnTool,
				serverTool("web_fetch_20260309", "web_fetch"),
				serverTool("bash_20250124", "bash"),
			},
			wantKeep:    2, // fnTool + bash
			wantDropped: []string{"web_fetch_20260309"},
		},
		{
			name:        "vertex drops web_fetch",
			provider:    schemas.Vertex,
			input:       []schemas.ChatTool{serverTool("web_fetch_20260309", "web_fetch")},
			wantKeep:    0,
			wantDropped: []string{"web_fetch_20260309"},
			assertNotes: "Vertex has WebFetch=false per Table 20",
		},
		{
			name:        "vertex drops mcp_toolset",
			provider:    schemas.Vertex,
			input:       []schemas.ChatTool{serverTool("mcp_toolset", "notion")},
			wantKeep:    0,
			wantDropped: []string{"mcp_toolset"},
			assertNotes: "Vertex has MCP=false per MCP-excl (explicit exclusion in Anthropic docs)",
		},
		{
			name:     "anthropic keeps everything",
			provider: schemas.Anthropic,
			input: []schemas.ChatTool{
				serverTool("web_search_20260209", "web_search"),
				serverTool("web_fetch_20260309", "web_fetch"),
				serverTool("code_execution_20250825", "code_execution"),
				serverTool("mcp_toolset", "x"),
				serverTool("computer_20251124", "computer"),
			},
			wantKeep: 5,
		},
		{
			name:     "unknown provider keeps everything (forward-compat)",
			provider: schemas.ModelProvider("custom-new-provider"),
			input:    []schemas.ChatTool{serverTool("web_search_20260209", "web_search")},
			wantKeep: 1,
		},
		{
			name:     "unknown tool type on known provider is kept (forward-compat)",
			provider: schemas.Bedrock,
			input:    []schemas.ChatTool{serverTool("future_tool_20270101", "future")},
			wantKeep: 1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			model := tc.model
			if model == "" {
				model = "claude-opus-4-5"
			}
			keep, dropped := ValidateChatToolsForProvider(tc.input, schemas.ResolveModelCaps(tc.provider, model))
			if len(keep) != tc.wantKeep {
				t.Errorf("keep count: got %d, want %d (%s)", len(keep), tc.wantKeep, tc.assertNotes)
			}
			if len(dropped) != len(tc.wantDropped) {
				t.Errorf("dropped count: got %v, want %v", dropped, tc.wantDropped)
			}
			for i, d := range tc.wantDropped {
				if i >= len(dropped) {
					break
				}
				if dropped[i] != d {
					t.Errorf("dropped[%d]: got %q, want %q", i, dropped[i], d)
				}
			}
		})
	}
}

// TestServerToolGatesHostFlagBoundsCatalog pins that a datasheet record can narrow a
// host's web_search / code_execution support but never widen it past the host flag:
// the catalog marks Claude on Bedrock supports_web_search, and Bedrock rejects
// web_search_20250305 with 400. Nova 2 keeps its carve-out, and a record that says
// false still drops the tool on a host that serves it.
func TestServerToolGatesHostFlagBoundsCatalog(t *testing.T) {
	yes, no := true, false
	record := &schemas.ModelCapabilities{SupportsWebSearch: &yes, SupportsCodeExecution: &yes}
	schemas.SetCapabilityResolver(func(provider schemas.ModelProvider, model string) *schemas.ModelCapabilities {
		return record
	})
	t.Cleanup(func() { schemas.SetCapabilityResolver(nil) })

	chatTools := []schemas.ChatTool{
		{Type: schemas.ChatToolType("web_search_20250305"), Name: "web_search"},
		{Type: schemas.ChatToolType("code_execution_20250825"), Name: "code_execution"},
	}
	responsesTools := []schemas.ResponsesTool{
		{Type: schemas.ResponsesToolTypeWebSearch},
		{Type: schemas.ResponsesToolTypeCodeInterpreter},
	}

	cases := []struct {
		name     string
		provider schemas.ModelProvider
		model    string
		record   *schemas.ModelCapabilities
		wantKeep int
	}{
		{"bedrock claude drops both although the record says supported", schemas.Bedrock, "global.anthropic.claude-sonnet-4-6", record, 0},
		{"bedrock mantle claude drops both although the record says supported", schemas.BedrockMantle, "anthropic.claude-sonnet-4-6", record, 0},
		{"bedrock nova 2 keeps both through the carve-out", schemas.Bedrock, "us.amazon.nova-2-lite-v1:0", record, 2},
		{"anthropic keeps both when the record agrees", schemas.Anthropic, "claude-sonnet-4-6", record, 2},
		{"anthropic drops both when the record says unsupported", schemas.Anthropic, "claude-sonnet-4-6", &schemas.ModelCapabilities{SupportsWebSearch: &no, SupportsCodeExecution: &no}, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			record = tc.record
			caps := schemas.ResolveModelCaps(tc.provider, tc.model)
			if keep, dropped := ValidateChatToolsForProvider(chatTools, caps); len(keep) != tc.wantKeep {
				t.Errorf("chat: kept %d, want %d (dropped %v)", len(keep), tc.wantKeep, dropped)
			}
			if keep, dropped := ValidateResponsesToolsForProvider(responsesTools, caps); len(keep) != tc.wantKeep {
				t.Errorf("responses: kept %d, want %d (dropped %v)", len(keep), tc.wantKeep, dropped)
			}
		})
	}
}

// TestChatRequestRecordsDroppedUnsupportedTools pins that the typed chat path, which
// strips a server tool the host cannot run and lets the request go on, records the
// drop on ctx (BifrostContextKeyDroppedUnsupportedTools) so the response can say so
// in extra_fields.dropped_unsupported_tools, the way Bedrock does. Before this a
// Vertex request declaring web_fetch returned 200 with no trace of the drop (#11447).
func TestChatRequestRecordsDroppedUnsupportedTools(t *testing.T) {
	serverTool := func(tpe, name string) schemas.ChatTool {
		return schemas.ChatTool{Type: schemas.ChatToolType(tpe), Name: name}
	}
	fnTool := schemas.ChatTool{Type: schemas.ChatToolTypeFunction, Function: &schemas.ChatToolFunction{Name: "get_weather"}}
	input := []schemas.ChatMessage{{
		Role:    schemas.ChatMessageRoleUser,
		Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("hi")},
	}}
	cases := []struct {
		name        string
		provider    schemas.ModelProvider
		tools       []schemas.ChatTool
		wantWire    int
		wantDropped []string
	}{
		{
			name:        "vertex strips web_fetch and code_execution and records both",
			provider:    schemas.Vertex,
			tools:       []schemas.ChatTool{fnTool, serverTool("web_fetch_20250910", "web_fetch"), serverTool("code_execution_20250825", "code_execution")},
			wantWire:    1,
			wantDropped: []string{"web_fetch_20250910", "code_execution_20250825"},
		},
		{
			name:        "vertex strips mcp_toolset and records it",
			provider:    schemas.Vertex,
			tools:       []schemas.ChatTool{serverTool("mcp_toolset", "mcp_toolset")},
			wantWire:    0,
			wantDropped: []string{"mcp_toolset"},
		},
		{
			name:     "anthropic keeps web_fetch and records nothing",
			provider: schemas.Anthropic,
			tools:    []schemas.ChatTool{serverTool("web_fetch_20250910", "web_fetch")},
			wantWire: 1,
		},
		{
			name:     "vertex keeps web_search and records nothing",
			provider: schemas.Vertex,
			tools:    []schemas.ChatTool{serverTool("web_search_20250305", "web_search")},
			wantWire: 1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
			req, err := ToAnthropicChatRequest(ctx, &schemas.BifrostChatRequest{
				Provider: tc.provider,
				Model:    "claude-opus-4-5",
				Input:    input,
				Params:   &schemas.ChatParameters{Tools: tc.tools},
			})
			if err != nil {
				t.Fatalf("convert: %v", err)
			}
			if got := len(req.Tools); got != tc.wantWire {
				t.Fatalf("tools on the wire = %d, want %d", got, tc.wantWire)
			}
			got, _ := ctx.Value(schemas.BifrostContextKeyDroppedUnsupportedTools).([]string)
			if len(tc.wantDropped) == 0 {
				if len(got) != 0 {
					t.Fatalf("recorded drops = %v, want none", got)
				}
				return
			}
			if !slices.Equal(got, tc.wantDropped) {
				t.Fatalf("recorded drops = %v, want %v", got, tc.wantDropped)
			}
		})
	}
}
