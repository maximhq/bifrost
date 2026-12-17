package anthropic

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
)

// TestValidateResponsesToolsForProvider locks in the Responses-path partition:
// function/custom tools always survive; server tools (incl. mcp) survive only
// when the target provider's ProviderFeatures flag is true for that tool type.
// This is the strip-silently mirror of ValidateToolsForProvider and must keep
// identical per-type gating — only the control flow differs.
func TestValidateResponsesToolsForProvider(t *testing.T) {
	fnTool := schemas.ResponsesTool{Type: schemas.ResponsesToolTypeFunction}
	serverTool := func(tpe schemas.ResponsesToolType) schemas.ResponsesTool {
		return schemas.ResponsesTool{Type: tpe}
	}

	cases := []struct {
		name        string
		provider    schemas.ModelProvider
		model       string // defaults to claude-opus-4-5
		input       []schemas.ResponsesTool
		wantKeep    int
		wantDropped []string
		assertNotes string
	}{
		{
			name:        "bedrock drops mcp (the reported regression)",
			provider:    schemas.Bedrock,
			input:       []schemas.ResponsesTool{serverTool(schemas.ResponsesToolTypeMCP)},
			wantKeep:    0,
			wantDropped: []string{string(schemas.ResponsesToolTypeMCP)},
			assertNotes: "Bedrock Converse has no remote-MCP connector (MCP=false)",
		},
		{
			name:     "bedrock keeps function tool alongside dropped mcp",
			provider: schemas.Bedrock,
			input: []schemas.ResponsesTool{
				fnTool,
				serverTool(schemas.ResponsesToolTypeMCP),
			},
			wantKeep:    1, // fnTool survives; mcp dropped
			wantDropped: []string{string(schemas.ResponsesToolTypeMCP)},
		},
		{
			name:        "vertex drops mcp",
			provider:    schemas.Vertex,
			input:       []schemas.ResponsesTool{serverTool(schemas.ResponsesToolTypeMCP)},
			wantKeep:    0,
			wantDropped: []string{string(schemas.ResponsesToolTypeMCP)},
			assertNotes: "Vertex has MCP=false (explicit exclusion)",
		},
		{
			name:     "anthropic keeps mcp (MCP=true)",
			provider: schemas.Anthropic,
			input:    []schemas.ResponsesTool{serverTool(schemas.ResponsesToolTypeMCP)},
			wantKeep: 1,
		},
		{
			name:     "azure keeps mcp (MCP=true)",
			provider: schemas.Azure,
			input:    []schemas.ResponsesTool{serverTool(schemas.ResponsesToolTypeMCP)},
			wantKeep: 1,
		},
		{
			name:     "bedrock keeps computer_use",
			provider: schemas.Bedrock,
			input:    []schemas.ResponsesTool{serverTool(schemas.ResponsesToolTypeComputerUsePreview)},
			wantKeep: 1,
		},
		{
			name:     "bedrock keeps web_search via nova_grounding on nova 2",
			provider: schemas.Bedrock,
			model:    "us.amazon.nova-2-lite-v1:0",
			input: []schemas.ResponsesTool{
				serverTool(schemas.ResponsesToolTypeWebSearch),
				serverTool(schemas.ResponsesToolTypeCodeInterpreter),
			},
			wantKeep: 2,
		},
		{
			// The Nova carve-out must not keep these for Claude: on the InvokeModel
			// route they go out as web_search_20250305 / code_execution_* and Bedrock
			// answers 400 "tool type ... is not supported for this model".
			name:     "bedrock claude drops web_search and code_interpreter",
			provider: schemas.Bedrock,
			model:    "global.anthropic.claude-sonnet-5-5",
			input: []schemas.ResponsesTool{
				fnTool,
				serverTool(schemas.ResponsesToolTypeWebSearch),
				serverTool(schemas.ResponsesToolTypeWebSearchPreview),
				serverTool(schemas.ResponsesToolTypeCodeInterpreter),
			},
			wantKeep: 1,
			wantDropped: []string{
				string(schemas.ResponsesToolTypeWebSearch),
				string(schemas.ResponsesToolTypeWebSearchPreview),
				string(schemas.ResponsesToolTypeCodeInterpreter),
			},
		},
		{
			name:        "bedrock drops web_fetch",
			provider:    schemas.Bedrock,
			input:       []schemas.ResponsesTool{serverTool(schemas.ResponsesToolTypeWebFetch)},
			wantKeep:    0,
			wantDropped: []string{string(schemas.ResponsesToolTypeWebFetch)},
		},
		{
			name:     "function tools always survive on any provider",
			provider: schemas.Bedrock,
			input:    []schemas.ResponsesTool{fnTool, fnTool},
			wantKeep: 2,
		},
		{
			// The reported Fireworks failure: its Anthropic-compatible endpoint
			// answers a server web_search tool with 400 "server-side web search
			// is not supported on this endpoint", so the tool has to be dropped
			// before the request leaves Bifrost.
			name:        "fireworks drops web_search",
			provider:    schemas.Fireworks,
			input:       []schemas.ResponsesTool{serverTool(schemas.ResponsesToolTypeWebSearch)},
			wantKeep:    0,
			wantDropped: []string{string(schemas.ResponsesToolTypeWebSearch)},
			assertNotes: "Anthropic-hosted server tools do not exist on Fireworks",
		},
		{
			name:     "fireworks keeps the caller's function tools",
			provider: schemas.Fireworks,
			input:    []schemas.ResponsesTool{fnTool, serverTool(schemas.ResponsesToolTypeWebSearch), fnTool},
			wantKeep: 2,
			wantDropped: []string{
				string(schemas.ResponsesToolTypeWebSearch),
			},
		},
		{
			name:        "vllm drops web_search",
			provider:    schemas.VLLM,
			input:       []schemas.ResponsesTool{serverTool(schemas.ResponsesToolTypeWebSearch)},
			wantKeep:    0,
			wantDropped: []string{string(schemas.ResponsesToolTypeWebSearch)},
		},
		{
			name:        "sgl drops web_search",
			provider:    schemas.SGL,
			input:       []schemas.ResponsesTool{serverTool(schemas.ResponsesToolTypeWebSearch)},
			wantKeep:    0,
			wantDropped: []string{string(schemas.ResponsesToolTypeWebSearch)},
		},
		{
			// DeepSeek's endpoint does serve web search, so its entry keeps the
			// tool. Guards the three entries above against a copy-paste that
			// would silently disable a working feature.
			name:     "deepseek keeps web_search",
			provider: schemas.DeepSeek,
			input:    []schemas.ResponsesTool{serverTool(schemas.ResponsesToolTypeWebSearch)},
			wantKeep: 1,
		},
		{
			name:     "unknown provider keeps everything (forward-compat)",
			provider: schemas.ModelProvider("custom-new-provider"),
			input:    []schemas.ResponsesTool{serverTool(schemas.ResponsesToolTypeMCP)},
			wantKeep: 1,
		},
		{
			name:     "unknown tool type on known provider is kept (forward-compat)",
			provider: schemas.Bedrock,
			input:    []schemas.ResponsesTool{serverTool(schemas.ResponsesToolType("future_tool"))},
			wantKeep: 1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			model := tc.model
			if model == "" {
				model = "claude-opus-4-5"
			}
			keep, dropped := ValidateResponsesToolsForProvider(tc.input, schemas.ResolveModelCaps(tc.provider, model))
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

// BenchmarkValidateResponsesToolsForProviderBedrockClaude measures the per-request tool
// filter on the Codex tool set (tool_search + web_search + functions) for Bedrock Claude.
func BenchmarkValidateResponsesToolsForProviderBedrockClaude(b *testing.B) {
	tools := []schemas.ResponsesTool{
		{Type: schemas.ResponsesToolTypeToolSearch},
		{Type: schemas.ResponsesToolTypeWebSearch},
		{Type: schemas.ResponsesToolTypeFunction},
		{Type: schemas.ResponsesToolTypeFunction},
	}
	caps := schemas.ResolveModelCaps(schemas.Bedrock, "global.anthropic.claude-sonnet-5-5")
	b.ReportAllocs()
	for b.Loop() {
		ValidateResponsesToolsForProvider(tools, caps)
	}
}

// TestResponsesRequestBuilderRecordsDroppedUnsupportedTools is the Responses-path twin
// of TestChatRequestRecordsDroppedUnsupportedTools: the typed builder (ValidateTools)
// strips a server tool the host cannot run, builds the request anyway, and records the
// drop on ctx for extra_fields.dropped_unsupported_tools (#11447).
func TestResponsesRequestBuilderRecordsDroppedUnsupportedTools(t *testing.T) {
	cases := []struct {
		name        string
		provider    schemas.ModelProvider
		tools       []schemas.ResponsesTool
		wantDropped []string
	}{
		{
			name:        "vertex strips web_fetch and code_interpreter and records both",
			provider:    schemas.Vertex,
			tools:       []schemas.ResponsesTool{{Type: schemas.ResponsesToolTypeFunction}, {Type: schemas.ResponsesToolTypeWebFetch}, {Type: schemas.ResponsesToolTypeCodeInterpreter}},
			wantDropped: []string{"web_fetch", "code_interpreter"},
		},
		{
			name:        "vertex strips mcp and records it",
			provider:    schemas.Vertex,
			tools:       []schemas.ResponsesTool{{Type: schemas.ResponsesToolTypeMCP}},
			wantDropped: []string{"mcp"},
		},
		{
			name:     "anthropic keeps web_fetch and records nothing",
			provider: schemas.Anthropic,
			tools:    []schemas.ResponsesTool{{Type: schemas.ResponsesToolTypeWebFetch}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), time.Time{})
			req := &schemas.BifrostResponsesRequest{
				Provider: tc.provider,
				Model:    "claude-opus-4-8",
				Input:    makeSimpleInput("hi"),
				Params:   &schemas.ResponsesParameters{Tools: tc.tools},
			}
			cfg := AnthropicRequestBuildConfig{Provider: tc.provider, Model: "claude-opus-4-8", ValidateTools: true}
			out, err := BuildAnthropicResponsesRequestBody(ctx, req, cfg)
			if err != nil {
				t.Fatalf("build: %v", err)
			}
			if len(out) == 0 {
				t.Fatal("empty body")
			}
			if len(req.Params.Tools) != len(tc.tools) {
				t.Fatalf("the shared request's tools were mutated: %d, want %d", len(req.Params.Tools), len(tc.tools))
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
