package bedrock

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/providers/anthropic"
	"github.com/maximhq/bifrost/core/providers/openai"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
)

// TestConvertToolConfig_DropsServerToolsOnBedrock locks in the bug fix from
// the user-reported repro: sending `web_search_20260209` via the OpenAI-
// compatible /v1/chat/completions endpoint to Bedrock was producing a
// malformed ToolConfig that Bedrock rejected with 400 "The provided request
// is not valid". The fix strips unsupported server tools before the
// conversion loop so the outbound request is valid.
func TestConvertToolConfig_DropsServerToolsOnBedrock(t *testing.T) {
	params := &schemas.ChatParameters{
		Tools: []schemas.ChatTool{
			{
				Type: schemas.ChatToolTypeFunction,
				Function: &schemas.ChatToolFunction{
					Name:        "get_weather",
					Description: schemas.Ptr("Get weather by city"),
					Parameters: &schemas.ToolFunctionParameters{
						Type: "object",
					},
				},
			},
			{
				// Server tool — Bedrock doesn't support web_search per Table 20.
				// Should be stripped silently.
				Type: schemas.ChatToolType("web_search_20260209"),
				Name: "web_search",
			},
		},
	}

	cfg := convertToolConfig("global.anthropic.claude-sonnet-4-6", params)
	if cfg == nil {
		t.Fatalf("expected ToolConfig, got nil (function tool should have survived)")
	}
	if len(cfg.Tools) != 1 {
		t.Fatalf("expected exactly 1 tool (function), got %d: %+v", len(cfg.Tools), cfg.Tools)
	}
	if cfg.Tools[0].ToolSpec == nil || cfg.Tools[0].ToolSpec.Name != "get_weather" {
		t.Errorf("expected function tool 'get_weather' to survive, got %+v", cfg.Tools[0])
	}
}

// TestConvertToolConfig_ReturnsNilWhenAllDropped locks in the empty-slice
// guard. Bedrock's Converse API rejects `"toolConfig": {"tools": []}` with a
// 400; when every tool is unsupported and gets stripped, convertToolConfig
// must return nil so no ToolConfig ships at all.
func TestConvertToolConfig_ReturnsNilWhenAllDropped(t *testing.T) {
	params := &schemas.ChatParameters{
		Tools: []schemas.ChatTool{
			{
				Type: schemas.ChatToolType("web_search_20260209"),
				Name: "web_search",
			},
			{
				Type: schemas.ChatToolType("web_fetch_20260309"),
				Name: "web_fetch",
			},
			{
				Type: schemas.ChatToolType("code_execution_20250825"),
				Name: "code_execution",
			},
		},
	}

	cfg := convertToolConfig("global.anthropic.claude-sonnet-4-6", params)
	if cfg != nil {
		t.Fatalf("expected nil ToolConfig (all tools unsupported on Bedrock), got %+v", cfg)
	}
}

// TestConvertToolConfig_KeepsBedrockSupportedServerTools — locks in that
// Bedrock-supported server tools (bash, memory, text_editor, computer,
// tool_search) do NOT appear in Converse's typed toolConfig.tools slot —
// they must be tunneled via additionalModelRequestFields (exercised in
// TestCollectBedrockServerTools_*). If the only tool is a server tool,
// toolConfig is nil so we don't ship {"toolConfig": {"tools": []}}.
func TestConvertToolConfig_KeepsBedrockSupportedServerTools(t *testing.T) {
	params := &schemas.ChatParameters{
		Tools: []schemas.ChatTool{
			{
				Type: schemas.ChatToolType("bash_20250124"),
				Name: "bash",
			},
		},
	}

	cfg := convertToolConfig("global.anthropic.claude-sonnet-4-6", params)
	if cfg != nil {
		t.Fatalf("expected nil toolConfig (server tools flow via additionalModelRequestFields, not toolSpec), got %+v", cfg)
	}
}

// TestConvertToolConfig_NovaGetsWebSearchAndCodeExecution is a regression test:
// the chat-completions Bedrock builder had no branch converting web_search/
// code_execution into Bedrock's Nova system-tool shape at all — only the
// Responses-path builder (ToBedrockResponsesRequest) did — so a Nova2 model could
// never receive nova_grounding/nova_code_interpreter via chat completions, even
// though ValidateChatToolsForProvider (once aligned with the Responses-path
// validator) keeps these tool types for Bedrock via the WebSearchNova/CodeExecNova
// carve-out.
func TestConvertToolConfig_NovaGetsWebSearchAndCodeExecution(t *testing.T) {
	params := &schemas.ChatParameters{
		Tools: []schemas.ChatTool{
			{Type: schemas.ChatToolType("web_search_20260209"), Name: "web_search"},
			{Type: schemas.ChatToolType("code_execution_20250825"), Name: "code_execution"},
		},
	}

	cfg := convertToolConfig("amazon.nova-2-lite-v1:0", params)
	if cfg == nil {
		t.Fatalf("expected a ToolConfig with Nova system tools, got nil")
	}
	if len(cfg.Tools) != 2 {
		t.Fatalf("expected 2 Nova system tools, got %d: %+v", len(cfg.Tools), cfg.Tools)
	}
	var gotGrounding, gotCodeInterpreter bool
	for _, tool := range cfg.Tools {
		if tool.SystemTool == nil {
			t.Errorf("expected a SystemTool entry, got %+v", tool)
			continue
		}
		switch tool.SystemTool.Name {
		case BedrockSystemToolNovaGrounding:
			gotGrounding = true
		case BedrockSystemToolNovaCodeInterpreter:
			gotCodeInterpreter = true
		}
	}
	if !gotGrounding {
		t.Error("expected nova_grounding system tool for web_search")
	}
	if !gotCodeInterpreter {
		t.Error("expected nova_code_interpreter system tool for code_execution")
	}
}

// TestToBedrockChatCompletionRequest_NovaAliasGetsWebSearch is a regression test for a
// CodeRabbit finding on PR #5821: convertChatParameters already computes capModel :=
// ResolveCanonicalModel(ctx, bifrostReq.Model) for capability gating, but the call to
// convertToolConfigFromFiltered passed the raw bifrostReq.Model instead — so a model
// alias that resolves to Nova2 but whose raw string doesn't literally contain "nova-2"
// would fail IsNova2Model's substring check and silently drop web_search/code_execution
// instead of converting them to nova_grounding/nova_code_interpreter. The Responses-path
// sibling (ToBedrockResponsesRequest) already passes capModel correctly.
func TestToBedrockChatCompletionRequest_NovaAliasGetsWebSearch(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyResolvedAlias, &schemas.ResolvedAlias{
		Key: "my-nova-alias",
		Config: &schemas.AliasConfig{
			ModelID: "amazon.nova-2-lite-v1:0",
		},
	})
	bifrostReq := &schemas.BifrostChatRequest{
		Provider: schemas.Bedrock,
		Model:    "my-nova-alias", // raw string does not contain "nova-2"
		Input: []schemas.ChatMessage{
			{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("search the web")}},
		},
		Params: &schemas.ChatParameters{
			Tools: []schemas.ChatTool{
				{Type: schemas.ChatToolType("web_search_20260209"), Name: "web_search"},
			},
		},
	}

	bedrockReq, err := ToBedrockChatCompletionRequest(ctx, bifrostReq)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if bedrockReq.ToolConfig == nil || len(bedrockReq.ToolConfig.Tools) != 1 {
		t.Fatalf("expected exactly 1 tool (nova_grounding), got %+v", bedrockReq.ToolConfig)
	}
	tool := bedrockReq.ToolConfig.Tools[0]
	if tool.SystemTool == nil || tool.SystemTool.Name != BedrockSystemToolNovaGrounding {
		t.Errorf("expected nova_grounding system tool via the aliased canonical model, got %+v", tool)
	}
}

// TestToBedrockChatCompletionRequest_DropsUnsupportedToolsSignaled is a regression
// test: tools silently dropped from a Bedrock-bound request (because the target
// provider/model doesn't support them) must be surfaced via
// BifrostContextKeyDroppedUnsupportedTools so ChatCompletion/Responses can populate
// ExtraFields.DroppedUnsupportedTools instead of leaving the caller uninformed.
func TestToBedrockChatCompletionRequest_DropsUnsupportedToolsSignaled(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	bifrostReq := &schemas.BifrostChatRequest{
		Provider: schemas.Bedrock,
		Model:    "global.anthropic.claude-sonnet-4-6", // not Nova2
		Input: []schemas.ChatMessage{
			{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("hello")}},
		},
		Params: &schemas.ChatParameters{
			Tools: []schemas.ChatTool{
				{Type: schemas.ChatToolType("web_fetch_20260309"), Name: "web_fetch"},   // provider-level drop (WebFetch=false)
				{Type: schemas.ChatToolType("web_search_20260209"), Name: "web_search"}, // model-level drop (non-Nova2)
			},
		},
	}

	_, err := ToBedrockChatCompletionRequest(ctx, bifrostReq)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	dropped, ok := ctx.Value(schemas.BifrostContextKeyDroppedUnsupportedTools).([]string)
	if !ok {
		t.Fatalf("expected BifrostContextKeyDroppedUnsupportedTools to be set")
	}
	wantDropped := map[string]bool{"web_fetch_20260309": true, "web_search_20260209": true}
	if len(dropped) != len(wantDropped) {
		t.Fatalf("expected %d dropped tools, got %d: %v", len(wantDropped), len(dropped), dropped)
	}
	for _, d := range dropped {
		if !wantDropped[d] {
			t.Errorf("unexpected dropped tool %q", d)
		}
	}
}

// TestConvertChatParameters_ServerToolNameFromBody is a diagnostic probe for the
// Bedrock managed-tool harness failures (`tools.0.<type>.name: Field required`). It
// reproduces the real inbound seam: the harness body is unmarshaled into
// schemas.ChatParameters (exactly what OpenAIChatRequest.UnmarshalJSON does via sonic),
// then run through convertChatParameters, and the tunneled
// additionalModelRequestFields.tools entry is checked for the `name`. Unlike
// TestCollectBedrockServerTools_BashOnly (which builds the struct directly), this
// exercises the full body -> Unmarshal -> Bedrock convert path where the name is
// suspected to drop.
func TestConvertChatParameters_ServerToolNameFromBody(t *testing.T) {
	cases := []struct {
		name     string
		body     string
		model    string
		wantName string
	}{
		{"bash", `{"tools":[{"type":"bash_20250124","name":"bash"}],"max_tokens":1024}`, "global.anthropic.claude-sonnet-4-6", "bash"},
		{"computer", `{"tools":[{"type":"computer_20251124","name":"computer","display_width_px":1280,"display_height_px":800}],"max_tokens":1024}`, "global.anthropic.claude-sonnet-4-6", "computer"},
		{"text_editor", `{"tools":[{"type":"text_editor_20250728","name":"str_replace_based_edit_tool"}],"max_tokens":1024}`, "global.anthropic.claude-sonnet-4-6", "str_replace_based_edit_tool"},
		{"memory", `{"tools":[{"type":"memory_20250818","name":"memory"}],"max_tokens":1024}`, "global.anthropic.claude-opus-4-7", "memory"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var params schemas.ChatParameters
			if err := schemas.Unmarshal([]byte(tc.body), &params); err != nil {
				t.Fatalf("unmarshal body: %v", err)
			}
			// Sanity: the inbound parse should retain the top-level name.
			if len(params.Tools) != 1 || params.Tools[0].Name != tc.wantName {
				t.Fatalf("inbound ChatParameters dropped name: %+v", params.Tools)
			}

			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			bifrostReq := &schemas.BifrostChatRequest{
				Model:  tc.model,
				Params: &params,
				Input: []schemas.ChatMessage{
					{
						Role:    schemas.ChatMessageRoleUser,
						Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("Run ls")},
					},
				},
			}
			// Go through the real public entrypoint (messages + ensureChatToolConfig
			// + cache-point stripping), not just convertChatParameters.
			bedrockReq, err := ToBedrockChatCompletionRequest(ctx, bifrostReq)
			if err != nil {
				t.Fatalf("ToBedrockChatCompletionRequest: %v", err)
			}

			if bedrockReq.AdditionalModelRequestFields == nil {
				t.Fatalf("expected additionalModelRequestFields.tools to be set")
			}
			raw, ok := bedrockReq.AdditionalModelRequestFields.Get("tools")
			if !ok {
				t.Fatalf("expected tunneled server tools, got none")
			}
			serialized, err := schemas.Marshal(raw)
			if err != nil {
				t.Fatalf("marshal tunneled tools: %v", err)
			}
			if !strings.Contains(string(serialized), `"name":"`+tc.wantName+`"`) {
				t.Errorf("tunneled server tool is missing name (in-memory value); got %s", string(serialized))
			}

			// Wire-level: marshal the FULL request exactly as bedrock.go does
			// (providerUtils.MarshalSorted at bedrock.go:2990). This routes the
			// []json.RawMessage tools value through OrderedMap.MarshalJSON, the
			// suspected drop point for the harness 400s.
			wire, err := schemas.MarshalSorted(bedrockReq)
			if err != nil {
				t.Fatalf("marshal full request: %v", err)
			}
			if !strings.Contains(string(wire), `"name":"`+tc.wantName+`"`) {
				t.Errorf("WIRE request is missing tool name; got %s", string(wire))
			}
		})
	}
}

// TestCollectBedrockServerTools_BashOnly — bash is Bedrock-supported per the
// B-header list; the helper must emit it as a native-JSON tool entry with no
// derived beta header (bash has no high-confidence 1:1 beta-header mapping;
// callers rely on extra-headers for that).
func TestCollectBedrockServerTools_BashOnly(t *testing.T) {
	params := &schemas.ChatParameters{
		Tools: []schemas.ChatTool{
			{
				Type: schemas.ChatToolType("bash_20250124"),
				Name: "bash",
			},
		},
	}
	tools, betas := collectBedrockServerTools("us.anthropic.claude-opus-5", params)
	if len(tools) != 1 {
		t.Fatalf("expected 1 server tool, got %d", len(tools))
	}
	got := string(tools[0])
	if !strings.Contains(got, `"type":"bash_20250124"`) || !strings.Contains(got, `"name":"bash"`) {
		t.Errorf("expected native Anthropic bash shape, got %s", got)
	}
	if len(betas) != 0 {
		t.Errorf("expected no derived beta headers for bash (no 1:1 mapping), got %v", betas)
	}
}

// TestCollectBedrockServerTools_ComputerDerivesBeta — computer_YYYYMMDD must
// derive computer-use-YYYY-MM-DD as the beta header, gated through
// FilterBetaHeadersForProvider(Bedrock) which keeps computer-use-* headers.
func TestCollectBedrockServerTools_ComputerDerivesBeta(t *testing.T) {
	params := &schemas.ChatParameters{
		Tools: []schemas.ChatTool{
			{
				Type:            schemas.ChatToolType("computer_20251124"),
				Name:            "computer",
				DisplayWidthPx:  schemas.Ptr(1280),
				DisplayHeightPx: schemas.Ptr(800),
			},
		},
	}
	tools, betas := collectBedrockServerTools("us.anthropic.claude-opus-5", params)
	if len(tools) != 1 {
		t.Fatalf("expected 1 server tool, got %d", len(tools))
	}
	if !strings.Contains(string(tools[0]), `"display_width_px":1280`) {
		t.Errorf("expected computer variant fields to flow through, got %s", string(tools[0]))
	}
	if len(betas) != 1 || betas[0] != "computer-use-2025-11-24" {
		t.Errorf("expected [computer-use-2025-11-24], got %v", betas)
	}
}

// TestCollectBedrockServerTools_MemoryDerivesContextManagement — memory
// activates via the context-management-2025-06-27 bundle on Bedrock (cite:
// anthropic/types.go:179).
func TestCollectBedrockServerTools_MemoryDerivesContextManagement(t *testing.T) {
	params := &schemas.ChatParameters{
		Tools: []schemas.ChatTool{
			{
				Type: schemas.ChatToolType("memory_20250818"),
				Name: "memory",
			},
		},
	}
	_, betas := collectBedrockServerTools("us.anthropic.claude-opus-5", params)
	if len(betas) != 1 || betas[0] != "context-management-2025-06-27" {
		t.Errorf("expected [context-management-2025-06-27], got %v", betas)
	}
}

// TestCollectBedrockServerTools_StripsUnsupported — web_search isn't in
// Bedrock's ProviderFeatures (WebSearch=false), so ValidateChatToolsForProvider
// drops it and the helper must emit nothing.
func TestCollectBedrockServerTools_StripsUnsupported(t *testing.T) {
	params := &schemas.ChatParameters{
		Tools: []schemas.ChatTool{
			{
				Type: schemas.ChatToolType("web_search_20260209"),
				Name: "web_search",
			},
		},
	}
	tools, betas := collectBedrockServerTools("us.anthropic.claude-opus-5", params)
	if len(tools) != 0 {
		t.Errorf("expected no server tools (web_search unsupported on Bedrock), got %d", len(tools))
	}
	if len(betas) != 0 {
		t.Errorf("expected no betas when all tools filtered, got %v", betas)
	}
}

// TestCollectBedrockServerTools_FunctionToolsIgnored — function/custom tools
// go through convertToolConfig, not this helper.
func TestCollectBedrockServerTools_FunctionToolsIgnored(t *testing.T) {
	params := &schemas.ChatParameters{
		Tools: []schemas.ChatTool{
			{
				Type: schemas.ChatToolTypeFunction,
				Function: &schemas.ChatToolFunction{
					Name: "get_weather",
					Parameters: &schemas.ToolFunctionParameters{
						Type: "object",
					},
				},
			},
		},
	}
	tools, betas := collectBedrockServerTools("us.anthropic.claude-opus-5", params)
	if len(tools) != 0 || len(betas) != 0 {
		t.Errorf("function tools should not flow through server-tool helper, got tools=%d betas=%v", len(tools), betas)
	}
}

// TestBuildBedrockServerToolChoice_PinnedServerTool — caller pins a kept
// server tool (computer) by name. Converse's typed toolConfig.toolChoice path
// can't carry this because toolConfig.tools doesn't include server tools; the
// existing reconciliation silently drops the pin. The tunneled path must
// emit {"type":"tool","name":"computer"} into additionalModelRequestFields.
func TestBuildBedrockServerToolChoice_PinnedServerTool(t *testing.T) {
	computer := schemas.ChatTool{
		Type:           schemas.ChatToolType("computer_20251124"),
		Name:           "computer",
		DisplayWidthPx: schemas.Ptr(1280),
	}
	params := &schemas.ChatParameters{
		Tools: []schemas.ChatTool{computer},
		ToolChoice: &schemas.ChatToolChoice{
			ChatToolChoiceStruct: &schemas.ChatToolChoiceStruct{
				Type:     schemas.ChatToolChoiceTypeFunction,
				Function: &schemas.ChatToolChoiceFunction{Name: "computer"},
			},
		},
	}
	choice, ok := buildBedrockServerToolChoice(params, []schemas.ChatTool{computer})
	if !ok {
		t.Fatalf("expected tunneled tool_choice for pinned server tool, got (nil, false)")
	}
	got := string(choice)
	if !strings.Contains(got, `"type":"tool"`) || !strings.Contains(got, `"name":"computer"`) {
		t.Errorf("expected Anthropic-native {type:tool,name:computer}, got %s", got)
	}
}

// TestBuildBedrockServerToolChoice_PinnedFunctionTool_NotTunneled — function
// tool pins stay on Converse's typed path (toolConfig.toolChoice.tool). The
// helper must not double-emit.
func TestBuildBedrockServerToolChoice_PinnedFunctionTool_NotTunneled(t *testing.T) {
	fn := schemas.ChatTool{
		Type: schemas.ChatToolTypeFunction,
		Function: &schemas.ChatToolFunction{
			Name:       "get_weather",
			Parameters: &schemas.ToolFunctionParameters{Type: "object"},
		},
	}
	params := &schemas.ChatParameters{
		Tools: []schemas.ChatTool{fn},
		ToolChoice: &schemas.ChatToolChoice{
			ChatToolChoiceStruct: &schemas.ChatToolChoiceStruct{
				Type:     schemas.ChatToolChoiceTypeFunction,
				Function: &schemas.ChatToolChoiceFunction{Name: "get_weather"},
			},
		},
	}
	if _, ok := buildBedrockServerToolChoice(params, []schemas.ChatTool{fn}); ok {
		t.Errorf("expected no tunneling for function-tool pin (typed Converse path handles it)")
	}
}

// TestBuildBedrockServerToolChoice_AnyWithOnlyServerTools — tool_choice:any
// with only server tools: convertToolConfig returns nil (bedrockTools empty),
// so the typed any-contract is lost. The tunneled path must emit
// {"type":"any"} to preserve the forcing semantics.
func TestBuildBedrockServerToolChoice_AnyWithOnlyServerTools(t *testing.T) {
	bash := schemas.ChatTool{
		Type: schemas.ChatToolType("bash_20250124"),
		Name: "bash",
	}
	anyStr := string(schemas.ChatToolChoiceTypeAny)
	params := &schemas.ChatParameters{
		Tools: []schemas.ChatTool{bash},
		ToolChoice: &schemas.ChatToolChoice{
			ChatToolChoiceStr: &anyStr,
		},
	}
	choice, ok := buildBedrockServerToolChoice(params, []schemas.ChatTool{bash})
	if !ok {
		t.Fatalf("expected tunneled any-contract when only server tools are present, got (nil, false)")
	}
	got := string(choice)
	if !strings.Contains(got, `"type":"any"`) {
		t.Errorf("expected {type:any}, got %s", got)
	}
}

// TestBuildBedrockServerToolChoice_AnyWithFunctionTool_NotTunneled — when at
// least one function/custom tool is present, Converse's typed
// toolConfig.toolChoice.any carries the any-contract. Don't double-emit.
func TestBuildBedrockServerToolChoice_AnyWithFunctionTool_NotTunneled(t *testing.T) {
	fn := schemas.ChatTool{
		Type: schemas.ChatToolTypeFunction,
		Function: &schemas.ChatToolFunction{
			Name:       "get_weather",
			Parameters: &schemas.ToolFunctionParameters{Type: "object"},
		},
	}
	bash := schemas.ChatTool{
		Type: schemas.ChatToolType("bash_20250124"),
		Name: "bash",
	}
	anyStr := string(schemas.ChatToolChoiceTypeAny)
	params := &schemas.ChatParameters{
		Tools: []schemas.ChatTool{fn, bash},
		ToolChoice: &schemas.ChatToolChoice{
			ChatToolChoiceStr: &anyStr,
		},
	}
	if _, ok := buildBedrockServerToolChoice(params, []schemas.ChatTool{fn, bash}); ok {
		t.Errorf("expected no tunneling when function/custom tool is present (typed Converse path handles any)")
	}
}

// TestBuildBedrockServerToolChoice_UnsupportedServerToolPin_NotTunneled — the
// caller pins web_search, which ValidateChatToolsForProvider strips on
// Bedrock. The pin name is absent from the filtered set; the helper must not
// fabricate a tunneled tool_choice for a tool that isn't in the request.
func TestBuildBedrockServerToolChoice_UnsupportedServerToolPin_NotTunneled(t *testing.T) {
	// The caller's original request had web_search, but it's been stripped.
	// We pass the filtered slice (empty for the server-tool axis) to mimic
	// the convertChatParameters call path.
	params := &schemas.ChatParameters{
		Tools: []schemas.ChatTool{{Type: schemas.ChatToolType("web_search_20260209"), Name: "web_search"}},
		ToolChoice: &schemas.ChatToolChoice{
			ChatToolChoiceStruct: &schemas.ChatToolChoiceStruct{
				Type:     schemas.ChatToolChoiceTypeFunction,
				Function: &schemas.ChatToolChoiceFunction{Name: "web_search"},
			},
		},
	}
	// Filtered (post-ValidateChatToolsForProvider(Bedrock)) — web_search is dropped.
	filtered := []schemas.ChatTool{}
	if _, ok := buildBedrockServerToolChoice(params, filtered); ok {
		t.Errorf("expected no tunneling when pinned name was stripped by provider validation")
	}
}

// TestConvertChatParameters_PinnedServerToolE2E — end-to-end verification
// that convertChatParameters composes convertToolConfig +
// collectBedrockServerTools + buildBedrockServerToolChoice such that a
// request pinning a kept server tool produces:
//   - AdditionalModelRequestFields.tools containing the server tool
//   - AdditionalModelRequestFields.tool_choice with Anthropic-native shape
//   - ToolConfig nil (no function tools → Converse's typed path is inactive)
func TestConvertChatParameters_PinnedServerToolE2E(t *testing.T) {
	bifrostReq := &schemas.BifrostChatRequest{
		Provider: schemas.Bedrock,
		Model:    "global.anthropic.claude-sonnet-4-6",
		Params: &schemas.ChatParameters{
			Tools: []schemas.ChatTool{
				{
					Type:           schemas.ChatToolType("computer_20251124"),
					Name:           "computer",
					DisplayWidthPx: schemas.Ptr(1280),
				},
			},
			ToolChoice: &schemas.ChatToolChoice{
				ChatToolChoiceStruct: &schemas.ChatToolChoiceStruct{
					Type:     schemas.ChatToolChoiceTypeFunction,
					Function: &schemas.ChatToolChoiceFunction{Name: "computer"},
				},
			},
		},
	}
	bedrockReq := &BedrockConverseRequest{}
	if err := convertChatParameters(nil, bifrostReq, bedrockReq, schemas.ResolveModelCaps(bifrostReq.Provider, bifrostReq.Model)); err != nil {
		t.Fatalf("convertChatParameters failed: %v", err)
	}
	if bedrockReq.ToolConfig != nil {
		t.Errorf("expected nil ToolConfig (no function/custom tools), got %+v", bedrockReq.ToolConfig)
	}
	if bedrockReq.AdditionalModelRequestFields == nil {
		t.Fatalf("expected AdditionalModelRequestFields to carry server-tool payload, got nil")
	}
	tools, ok := bedrockReq.AdditionalModelRequestFields.Get("tools")
	if !ok {
		t.Errorf("expected additionalModelRequestFields.tools to be set for server tool")
	} else if toolsSlice, castOK := tools.([]json.RawMessage); !castOK || len(toolsSlice) != 1 {
		t.Errorf("expected 1 server tool in additionalModelRequestFields.tools, got %+v", tools)
	}
	choice, ok := bedrockReq.AdditionalModelRequestFields.Get("tool_choice")
	if !ok {
		t.Fatalf("expected additionalModelRequestFields.tool_choice to carry pinned server-tool contract")
	}
	choiceRaw, castOK := choice.(json.RawMessage)
	if !castOK {
		t.Fatalf("expected tool_choice value to be json.RawMessage, got %T", choice)
	}
	got := string(choiceRaw)
	if !strings.Contains(got, `"type":"tool"`) || !strings.Contains(got, `"name":"computer"`) {
		t.Errorf("expected {type:tool,name:computer}, got %s", got)
	}
}

// TestConvertChatParameters_ResponseFormatWithPinnedServerTool_NoConflictingChoice
// locks in the fix for the "two conflicting tool-choice directives" hazard:
// when response_format forces the synthetic bf_so_* tool via
// ToolConfig.ToolChoice, the tunneled additionalModelRequestFields.tool_choice
// (which would pin a server tool) must be suppressed so Bedrock doesn't
// receive both pins in the same Converse call. Uses a Nova model since
// Anthropic models route response_format through native output_config.format
// (no synthetic tool), so the conflict only surfaces on non-Anthropic
// Bedrock targets.
func TestConvertChatParameters_ResponseFormatWithPinnedServerTool_NoConflictingChoice(t *testing.T) {
	responseFormat := any(map[string]any{
		"type": "json_schema",
		"json_schema": map[string]any{
			"name": "classification",
			"schema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"topic": map[string]any{"type": "string"},
				},
				"required": []any{"topic"},
			},
		},
	})

	bifrostReq := &schemas.BifrostChatRequest{
		Provider: schemas.Bedrock,
		Model:    "amazon.nova-pro-v1:0",
		Params: &schemas.ChatParameters{
			ResponseFormat: &responseFormat,
			Tools: []schemas.ChatTool{
				{
					Type: schemas.ChatToolType("bash_20250124"),
					Name: "bash",
				},
			},
			ToolChoice: &schemas.ChatToolChoice{
				ChatToolChoiceStruct: &schemas.ChatToolChoiceStruct{
					Type:     schemas.ChatToolChoiceTypeFunction,
					Function: &schemas.ChatToolChoiceFunction{Name: "bash"},
				},
			},
		},
	}

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	bedrockReq := &BedrockConverseRequest{}
	if err := convertChatParameters(ctx, bifrostReq, bedrockReq, schemas.ResolveModelCaps(bifrostReq.Provider, bifrostReq.Model)); err != nil {
		t.Fatalf("convertChatParameters failed: %v", err)
	}

	// Synthetic bf_so_* tool must be injected and pinned via Converse's typed path.
	if bedrockReq.ToolConfig == nil {
		t.Fatalf("expected ToolConfig with synthetic bf_so_* tool, got nil")
	}
	if bedrockReq.ToolConfig.ToolChoice == nil || bedrockReq.ToolConfig.ToolChoice.Tool == nil {
		t.Fatalf("expected ToolConfig.ToolChoice.Tool to pin synthetic structured-output tool, got %+v", bedrockReq.ToolConfig.ToolChoice)
	}
	if !strings.HasPrefix(bedrockReq.ToolConfig.ToolChoice.Tool.Name, "bf_so_") {
		t.Errorf("expected ToolConfig.ToolChoice.Tool.Name to start with bf_so_, got %q", bedrockReq.ToolConfig.ToolChoice.Tool.Name)
	}

	// Server tool must still be tunneled so the model has it available.
	if bedrockReq.AdditionalModelRequestFields == nil {
		t.Fatalf("expected AdditionalModelRequestFields to carry tunneled server-tool payload, got nil")
	}
	if _, ok := bedrockReq.AdditionalModelRequestFields.Get("tools"); !ok {
		t.Errorf("expected additionalModelRequestFields.tools to still carry bash server tool")
	}

	// Guarded field: tunneled tool_choice MUST be absent because response_format
	// forces the synthetic tool. Two tool-choice directives in the same request
	// would let Bedrock pick one and silently violate the structured-output contract.
	if _, ok := bedrockReq.AdditionalModelRequestFields.Get("tool_choice"); ok {
		t.Errorf("expected NO additionalModelRequestFields.tool_choice when response_format pins bf_so_* (conflict hazard)")
	}
}

// converseStopSequenceCases lists models probed live against bedrock-runtime
// Converse in us-east-1 with inferenceConfig.stopSequences set. Most newer
// families 400 with "This model doesn't support the stopSequences field".
var converseStopSequenceCases = []struct {
	model   string
	accepts bool
}{
	{"anthropic.claude-sonnet-4", true},
	{"us.anthropic.claude-opus-4-8", true},
	{"us.amazon.nova-pro-v1:0", true},
	{"us.amazon.nova-2-lite-v1:0", true},
	{"meta.llama3-70b-instruct-v1:0", true},
	{"us.meta.llama4-maverick-17b-instruct-v1:0", true},
	{"us.deepseek.r1-v1:0", true},
	{"mistral.mistral-7b-instruct-v0:2", true},
	{"mistral.mixtral-8x7b-instruct-v0:1", true},
	{"mistral.mistral-large-2402-v1:0", true},
	{"mistral.mistral-small-2402-v1:0", true},
	{"us.mistral.pixtral-large-2502-v1:0", true},
	{"us.writer.palmyra-x5-v1:0", true},
	{"deepseek.v3.2", false},
	{"us.deepseek.v3.2", false},
	{"zai.glm-5", false},
	{"qwen.qwen3-32b-v1:0", false},
	{"google.gemma-3-12b-it", false},
	{"minimax.minimax-m2.5", false},
	{"moonshotai.kimi-k2.5", false},
	{"nvidia.nemotron-super-3-120b", false},
	{"openai.gpt-oss-120b-1:0", false},
	{"us.openai.gpt-6-luna", false},
	{"us.xai.grok-4.6", false},
	{"mistral.mistral-large-3-675b-instruct", false},
	{"mistral.devstral-2-123b", false},
	{"mistral.voxtral-small-24b-2507", false},
	{"writer.palmyra-vision-7b", false},
}

// TestConvertInferenceConfig_StopSequencesByFamily pins which Converse models
// keep stopSequences on the chat path; the rest would 400 if it were sent.
func TestConvertInferenceConfig_StopSequencesByFamily(t *testing.T) {
	params := &schemas.ChatParameters{
		MaxCompletionTokens: schemas.Ptr(12000),
		Stop:                []string{"hi"},
	}
	for _, tc := range converseStopSequenceCases {
		t.Run(tc.model, func(t *testing.T) {
			cfg := convertInferenceConfig(params, schemas.ResolveModelCaps(schemas.Bedrock, tc.model))
			if got := len(cfg.StopSequences) == 1 && cfg.StopSequences[0] == "hi"; got != tc.accepts {
				t.Fatalf("stopSequences sent = %v, want %v (got %v)", got, tc.accepts, cfg.StopSequences)
			}
			// Other inference params must still pass through.
			if cfg.MaxTokens == nil || *cfg.MaxTokens != 12000 {
				t.Fatalf("expected MaxTokens to be preserved, got %v", cfg.MaxTokens)
			}
		})
	}
}

// TestToBedrockResponsesRequest_StopSequencesByFamily covers the Responses path
// (the one /anthropic/v1/messages takes), where `stop` arrives via ExtraParams.
func TestToBedrockResponsesRequest_StopSequencesByFamily(t *testing.T) {
	for _, tc := range converseStopSequenceCases {
		t.Run(tc.model, func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			req := &schemas.BifrostResponsesRequest{
				Provider: schemas.Bedrock,
				Model:    tc.model,
				Input:    []schemas.ResponsesMessage{glmUserMessage("hello")},
				Params: &schemas.ResponsesParameters{
					MaxOutputTokens: schemas.Ptr(32000),
					ExtraParams:     map[string]interface{}{"stop": []string{"hi"}},
				},
			}
			bedrockReq, err := ToBedrockResponsesRequest(ctx, req)
			if err != nil {
				t.Fatalf("ToBedrockResponsesRequest failed: %v", err)
			}
			got := bedrockReq.InferenceConfig != nil && len(bedrockReq.InferenceConfig.StopSequences) == 1
			if got != tc.accepts {
				t.Fatalf("stopSequences sent = %v, want %v", got, tc.accepts)
			}
		})
	}
}

// TestToBedrockResponsesRequest_StopSequencesFollowAliasModelName checks that an
// alias with an opaque wire id is gated on its canonical model_name. The opaque
// id alone would omit stopSequences, so keeping them proves model_name decided.
func TestToBedrockResponsesRequest_StopSequencesFollowAliasModelName(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyResolvedAlias, &schemas.ResolvedAlias{
		Key:    "team-claude",
		Config: &schemas.AliasConfig{ModelID: "abc12xyz", ModelName: schemas.Ptr("anthropic.claude-sonnet-4")},
	})
	req := &schemas.BifrostResponsesRequest{
		Provider: schemas.Bedrock,
		Model:    "abc12xyz",
		Input:    []schemas.ResponsesMessage{glmUserMessage("hello")},
		Params: &schemas.ResponsesParameters{
			MaxOutputTokens: schemas.Ptr(32000),
			ExtraParams:     map[string]interface{}{"stop": []string{"hi"}},
		},
	}
	bedrockReq, err := ToBedrockResponsesRequest(ctx, req)
	if err != nil {
		t.Fatalf("ToBedrockResponsesRequest failed: %v", err)
	}
	if bedrockReq.InferenceConfig == nil || len(bedrockReq.InferenceConfig.StopSequences) != 1 || bedrockReq.InferenceConfig.StopSequences[0] != "hi" {
		t.Fatalf("expected exactly one StopSequence for an alias of anthropic.claude-sonnet-4, got %+v", bedrockReq.InferenceConfig)
	}
}

// TestToBedrockResponsesRequest_OmitsToolChoiceWhenNoTools reproduces the 400
// ("The provided request is not valid"): a web_search tool with tool_choice:auto
// on GLM. Web search is skipped for GLM, so no tools survive — the request must
// not carry a toolConfig that holds a toolChoice with an empty tools list.
func TestToBedrockResponsesRequest_OmitsToolChoiceWhenNoTools(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	autoStr := string(schemas.ResponsesToolChoiceTypeAuto)
	req := &schemas.BifrostResponsesRequest{
		Model: "zai.glm-5",
		Input: []schemas.ResponsesMessage{glmUserMessage("Perform a web search")},
		Params: &schemas.ResponsesParameters{
			MaxOutputTokens: schemas.Ptr(32000),
			Tools:           []schemas.ResponsesTool{{Type: schemas.ResponsesToolTypeWebSearch}},
			ToolChoice: &schemas.ResponsesToolChoice{
				ResponsesToolChoiceStr: &autoStr,
			},
		},
	}

	bedrockReq, err := ToBedrockResponsesRequest(ctx, req)
	if err != nil {
		t.Fatalf("ToBedrockResponsesRequest failed: %v", err)
	}
	if bedrockReq.ToolConfig != nil {
		t.Fatalf("expected no ToolConfig when all tools are skipped, got %+v", bedrockReq.ToolConfig)
	}
}

// TestToBedrockResponsesRequest_WebSearchPreviewGetsNovaGrounding is a regression test
// for a CodeRabbit finding on PR #5821: ValidateResponsesToolsForProvider keeps both
// web_search and web_search_preview for Bedrock (case schemas.ResponsesToolTypeWebSearch,
// schemas.ResponsesToolTypeWebSearchPreview), but the Nova-conversion loop only checked
// tool.Type == ResponsesToolTypeWebSearch — a kept-but-unconverted web_search_preview
// tool would silently disappear: no nova_grounding system tool on Nova2, no
// drop-signal on non-Nova2.
func TestToBedrockResponsesRequest_WebSearchPreviewGetsNovaGrounding(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	req := &schemas.BifrostResponsesRequest{
		Model: "amazon.nova-2-lite-v1:0",
		Input: []schemas.ResponsesMessage{glmUserMessage("search the web")},
		Params: &schemas.ResponsesParameters{
			MaxOutputTokens: schemas.Ptr(2000),
			Tools:           []schemas.ResponsesTool{{Type: schemas.ResponsesToolTypeWebSearchPreview}},
		},
	}

	bedrockReq, err := ToBedrockResponsesRequest(ctx, req)
	if err != nil {
		t.Fatalf("ToBedrockResponsesRequest failed: %v", err)
	}
	if bedrockReq.ToolConfig == nil || len(bedrockReq.ToolConfig.Tools) != 1 {
		t.Fatalf("expected exactly 1 tool (nova_grounding), got %+v", bedrockReq.ToolConfig)
	}
	tool := bedrockReq.ToolConfig.Tools[0]
	if tool.SystemTool == nil || tool.SystemTool.Name != BedrockSystemToolNovaGrounding {
		t.Errorf("expected nova_grounding system tool for web_search_preview, got %+v", tool)
	}
}

func glmUserMessage(text string) schemas.ResponsesMessage {
	return schemas.ResponsesMessage{
		Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage),
		Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
		Content: &schemas.ResponsesMessageContent{
			ContentStr: schemas.Ptr(text),
		},
	}
}

// TestExtractToolsFromConversationHistory_StableOrder locks in the fix for the
// non-deterministic tool ordering that both reconstruction paths had: toolConfig
// was built by ranging a Go map, so identical requests produced different tool
// orders. Tools are the first thing in Bedrock's prompt-cache prefix, so every
// reshuffle was a guaranteed cache miss.
func TestExtractToolsFromConversationHistory_StableOrder(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	names := []string{"Alpha", "Bravo", "Charlie", "Delta", "Echo", "Foxtrot"}

	t.Run("responses", func(t *testing.T) {
		input := []schemas.ResponsesMessage{}
		for i, name := range names {
			input = append(input, schemas.ResponsesMessage{
				Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
				ResponsesToolMessage: &schemas.ResponsesToolMessage{
					CallID: schemas.Ptr(fmt.Sprintf("call_%d", i)),
					Name:   schemas.Ptr(name),
				},
			})
		}
		for i := 0; i < 50; i++ {
			_, tools := extractToolsFromResponsesConversationHistory(ctx, input, "us.anthropic.claude-opus-5")
			assertToolOrder(t, tools, names)
		}
	})

	t.Run("chat", func(t *testing.T) {
		toolCalls := []schemas.ChatAssistantMessageToolCall{}
		for i, name := range names {
			toolCalls = append(toolCalls, schemas.ChatAssistantMessageToolCall{
				ID:       schemas.Ptr(fmt.Sprintf("call_%d", i)),
				Function: schemas.ChatAssistantMessageToolCallFunction{Name: schemas.Ptr(name)},
			})
		}
		input := []schemas.ChatMessage{{
			Role:                 schemas.ChatMessageRoleAssistant,
			ChatAssistantMessage: &schemas.ChatAssistantMessage{ToolCalls: toolCalls},
		}}
		for i := 0; i < 50; i++ {
			_, tools := extractToolsFromConversationHistory(ctx, input)
			assertToolOrder(t, tools, names)
		}
	})
}

func assertToolOrder(t *testing.T, tools []BedrockTool, want []string) {
	t.Helper()
	if len(tools) != len(want) {
		t.Fatalf("got %d tools, want %d", len(tools), len(want))
	}
	for i, tool := range tools {
		if tool.ToolSpec == nil {
			t.Fatalf("tools[%d] has no ToolSpec", i)
		}
		if tool.ToolSpec.Name != want[i] {
			t.Fatalf("tool order drifted: got %s at index %d, want %s", tool.ToolSpec.Name, i, want[i])
		}
	}
}

// installBedrockCapabilityRecord points the capability resolver at one model for
// the duration of the test, so a gate can be driven from the datasheet side.
func installBedrockCapabilityRecord(t *testing.T, model string, record *schemas.ModelCapabilities) {
	t.Helper()
	schemas.SetCapabilityResolver(func(_ schemas.ModelProvider, m string) *schemas.ModelCapabilities {
		if m != model {
			return nil
		}
		return record
	})
	t.Cleanup(func() { schemas.SetCapabilityResolver(nil) })
}

// TestBedrockCapabilityGatesReadDatasheet covers the datasheet side of the gates
// migrated off model-family checks. The name-based fallbacks stay covered by the
// GLM / cache-point / tool-choice tests elsewhere in the package; these pin that
// a record overrides them, in both directions.
func TestBedrockCapabilityGatesReadDatasheet(t *testing.T) {
	t.Run("stop_survives_when_row_marks_it_supported", func(t *testing.T) {
		const model = "zai.glm-5"
		installBedrockCapabilityRecord(t, model, &schemas.ModelCapabilities{
			UnsupportedFields: map[string]bool{schemas.FieldStop: false},
		})

		config := convertInferenceConfig(
			&schemas.ChatParameters{Stop: []string{"hi"}},
			schemas.ResolveModelCaps(schemas.Bedrock, model),
		)
		if len(config.StopSequences) != 1 {
			t.Fatalf("an explicit false must beat the GLM name check, got %v", config.StopSequences)
		}
	})

	t.Run("stop_dropped_when_row_marks_it_unsupported", func(t *testing.T) {
		const model = "anthropic.claude-sonnet-4"
		installBedrockCapabilityRecord(t, model, &schemas.ModelCapabilities{
			UnsupportedFields: map[string]bool{schemas.FieldStop: true},
		})

		config := convertInferenceConfig(
			&schemas.ChatParameters{Stop: []string{"hi"}},
			schemas.ResolveModelCaps(schemas.Bedrock, model),
		)
		if config.StopSequences != nil {
			t.Fatalf("an explicit true must drop stop on a non-GLM model, got %v", config.StopSequences)
		}
	})

	t.Run("tool_choice_pin_dropped_when_row_marks_struct_unsupported", func(t *testing.T) {
		const model = "anthropic.claude-sonnet-4"
		installBedrockCapabilityRecord(t, model, &schemas.ModelCapabilities{
			ToolChoiceStructSupported: new(false),
		})

		params := &schemas.ChatParameters{
			Tools: []schemas.ChatTool{{
				Type:     schemas.ChatToolTypeFunction,
				Function: &schemas.ChatToolFunction{Name: "get_weather"},
			}},
			ToolChoice: &schemas.ChatToolChoice{
				ChatToolChoiceStruct: &schemas.ChatToolChoiceStruct{
					Type:     schemas.ChatToolChoiceTypeFunction,
					Function: &schemas.ChatToolChoiceFunction{Name: "get_weather"},
				},
			},
		}
		config := convertToolConfig(model, params)
		if config == nil {
			t.Fatal("expected a tool config")
		}
		if config.ToolChoice != nil {
			t.Fatalf("the named pin must be dropped, got %+v", config.ToolChoice)
		}
	})

	t.Run("cache_points_stripped_when_row_says_unsupported", func(t *testing.T) {
		const model = "anthropic.claude-sonnet-4"
		installBedrockCapabilityRecord(t, model, &schemas.ModelCapabilities{
			SupportsCachePoint: new(false),
		})

		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		req, err := ToBedrockChatCompletionRequest(ctx, &schemas.BifrostChatRequest{
			Provider: schemas.Bedrock,
			Model:    model,
			Input: []schemas.ChatMessage{{
				Role:    schemas.ChatMessageRoleUser,
				Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("hi")},
			}},
			Params: &schemas.ChatParameters{
				Tools: []schemas.ChatTool{{
					Type:         schemas.ChatToolTypeFunction,
					Function:     &schemas.ChatToolFunction{Name: "get_weather"},
					CacheControl: &schemas.CacheControl{Type: schemas.CacheControlTypeEphemeral},
				}},
			},
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if req.ToolConfig != nil {
			for _, tool := range req.ToolConfig.Tools {
				if tool.CachePoint != nil {
					t.Fatal("cache points must be stripped when the row says unsupported")
				}
			}
		}
	})
}

// codexRootOneOfSchema is the Codex automation_update shape: a tool whose
// input_schema is a root-level oneOf, which Claude rejects on Converse.
const codexRootOneOfSchema = `{"type":"object","oneOf":[{"type":"object","properties":{"mode":{"const":"create"},"name":{"type":"string"}},"required":["mode","name"],"additionalProperties":false},{"type":"object","properties":{"mode":{"const":"update"},"id":{"type":"string"}},"required":["mode","id"],"additionalProperties":false}]}`

func mustToolSchema(t testing.TB, raw string) *schemas.ToolFunctionParameters {
	t.Helper()
	var params schemas.ToolFunctionParameters
	if err := schemas.Unmarshal([]byte(raw), &params); err != nil {
		t.Fatalf("unmarshal tool schema: %v", err)
	}
	return &params
}

// tooManyBranchesSchema exceeds the Anthropic normalizer's branch bound.
func tooManyBranchesSchema(t testing.TB) *schemas.ToolFunctionParameters {
	branches := make([]string, 0, 65)
	for i := range 65 {
		branches = append(branches, fmt.Sprintf(`{"type":"object","properties":{"p%d":{"type":"string"}}}`, i))
	}
	return mustToolSchema(t, `{"type":"object","oneOf":[`+strings.Join(branches, ",")+`]}`)
}

func bedrockChatToolSchemaRequest(model string, params *schemas.ToolFunctionParameters) *schemas.BifrostChatRequest {
	return &schemas.BifrostChatRequest{
		Provider: schemas.Bedrock,
		Model:    model,
		Input: []schemas.ChatMessage{
			{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("hi")}},
		},
		Params: &schemas.ChatParameters{
			Tools: []schemas.ChatTool{{
				Type:     schemas.ChatToolTypeFunction,
				Function: &schemas.ChatToolFunction{Name: "automation_update", Parameters: params},
			}},
		},
	}
}

func bedrockResponsesToolSchemaRequest(model string, params *schemas.ToolFunctionParameters) *schemas.BifrostResponsesRequest {
	return &schemas.BifrostResponsesRequest{
		Provider: schemas.Bedrock,
		Model:    model,
		Input:    []schemas.ResponsesMessage{glmUserMessage("hi")},
		Params: &schemas.ResponsesParameters{
			Tools: []schemas.ResponsesTool{{
				Type:                  schemas.ResponsesToolTypeFunction,
				Name:                  schemas.Ptr("automation_update"),
				ResponsesToolFunction: &schemas.ResponsesToolFunction{Parameters: params},
			}},
		},
	}
}

// convertBedrockToolSchema runs one Converse builder and returns the decoded
// inputSchema of its single function tool.
func convertBedrockToolSchema(t *testing.T, path string, ctx *schemas.BifrostContext, model string, params *schemas.ToolFunctionParameters) (map[string]any, error) {
	t.Helper()
	var toolConfig *BedrockToolConfig
	switch path {
	case "chat":
		req, err := ToBedrockChatCompletionRequest(ctx, bedrockChatToolSchemaRequest(model, params))
		if err != nil {
			return nil, err
		}
		toolConfig = req.ToolConfig
	case "responses":
		req, err := ToBedrockResponsesRequest(ctx, bedrockResponsesToolSchemaRequest(model, params))
		if err != nil {
			return nil, err
		}
		toolConfig = req.ToolConfig
	}
	if toolConfig == nil || len(toolConfig.Tools) == 0 || toolConfig.Tools[0].ToolSpec == nil {
		t.Fatalf("expected a function toolSpec, got %+v", toolConfig)
	}
	var schema map[string]any
	if err := json.Unmarshal(toolConfig.Tools[0].ToolSpec.InputSchema.JSON, &schema); err != nil {
		t.Fatalf("decode inputSchema: %v", err)
	}
	return schema, nil
}

// TestConverseToolSchemaRootCompositionClaude pins the Converse fix for Claude:
// Bedrock forwards toolSpec.inputSchema to Claude, which rejects oneOf/anyOf/allOf
// at the root ("input_schema does not support oneOf, allOf, or anyOf at the top
// level"), so the Chat and Responses builders flatten it the way the Anthropic
// provider does. Other Converse models keep a root composition only when they accept one
// (supports_root_schema_composition, falling back to gpt-5 and later); Nova answers 424 to
// one and Kimi K2.5 invents arguments, so the rest get it flattened.
func TestConverseToolSchemaRootCompositionClaude(t *testing.T) {
	for _, path := range []string{"chat", "responses"} {
		t.Run(path+"/claude_root_oneOf_flattened", func(t *testing.T) {
			params := mustToolSchema(t, codexRootOneOfSchema)
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			schema, err := convertBedrockToolSchema(t, path, ctx, "global.anthropic.claude-sonnet-4-6", params)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			for _, keyword := range []string{"oneOf", "anyOf", "allOf"} {
				if _, ok := schema[keyword]; ok {
					t.Fatalf("root %s must be flattened for Claude, got %v", keyword, schema)
				}
			}
			properties, _ := schema["properties"].(map[string]any)
			for _, name := range []string{"mode", "name", "id"} {
				if _, ok := properties[name]; !ok {
					t.Fatalf("expected merged property %q, got %v", name, properties)
				}
			}
			if required, _ := schema["required"].([]any); len(required) != 1 || required[0] != "mode" {
				t.Fatalf("required = %v, want [mode] (intersection of the alternatives)", schema["required"])
			}
			if len(params.OneOf) != 2 {
				t.Fatalf("caller-owned schema was mutated: oneOf has %d branches", len(params.OneOf))
			}
		})

		t.Run(path+"/claude_alias_root_anyOf_flattened", func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			ctx.SetValue(schemas.BifrostContextKeyResolvedAlias, &schemas.ResolvedAlias{
				Key:    "my-claude-profile",
				Config: &schemas.AliasConfig{ModelID: "45xnvsodrshx", ModelFamily: new(schemas.ModelFamilyAnthropic)},
			})
			params := mustToolSchema(t, strings.Replace(codexRootOneOfSchema, `"oneOf"`, `"anyOf"`, 1))
			schema, err := convertBedrockToolSchema(t, path, ctx, "my-claude-profile", params)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if _, ok := schema["anyOf"]; ok {
				t.Fatalf("root anyOf must be flattened for an Anthropic-family alias, got %v", schema)
			}
		})

		t.Run(path+"/claude_root_allOf_flattened", func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			params := mustToolSchema(t, `{"type":"object","allOf":[{"type":"object","properties":{"left":{"type":"string"}},"required":["left"]},{"type":"object","properties":{"right":{"type":"string"}},"required":["right"]}]}`)
			schema, err := convertBedrockToolSchema(t, path, ctx, "us.anthropic.claude-opus-4-8", params)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if _, ok := schema["allOf"]; ok {
				t.Fatalf("root allOf must be flattened for Claude, got %v", schema)
			}
			if required, _ := schema["required"].([]any); len(required) != 2 {
				t.Fatalf("required = %v, want [left right] (union of allOf members)", schema["required"])
			}
		})

		for _, model := range []string{"us.openai.gpt-5.6-luna", "us.openai.gpt-6-luna"} {
			t.Run(path+"/accepting_model_keeps_root_oneOf/"+model, func(t *testing.T) {
				ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
				schema, err := convertBedrockToolSchema(t, path, ctx, model, mustToolSchema(t, codexRootOneOfSchema))
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if branches, _ := schema["oneOf"].([]any); len(branches) != 2 {
					t.Fatalf("a model that accepts a root union must receive it unchanged, got %v", schema)
				}
				if _, ok := schema["properties"]; ok {
					t.Fatalf("no empty properties may sit beside the root union, got %v", schema)
				}
			})
		}

		for _, model := range []string{"us.amazon.nova-pro-v1:0", "us.amazon.nova-lite-v1:0", "moonshotai.kimi-k2.5", "us.meta.llama4-maverick-17b-instruct-v1:0", "qwen.qwen3-32b-v1:0"} {
			t.Run(path+"/non_claude_root_oneOf_flattened/"+model, func(t *testing.T) {
				ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
				params := mustToolSchema(t, codexRootOneOfSchema)
				schema, err := convertBedrockToolSchema(t, path, ctx, model, params)
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if _, ok := schema["oneOf"]; ok {
					t.Fatalf("root oneOf must be flattened for %s, got %v", model, schema)
				}
				properties, _ := schema["properties"].(map[string]any)
				for _, name := range []string{"mode", "name", "id"} {
					if _, ok := properties[name]; !ok {
						t.Fatalf("expected merged property %q, got %v", name, properties)
					}
				}
				if len(params.OneOf) != 2 {
					t.Fatalf("caller-owned schema was mutated: oneOf has %d branches", len(params.OneOf))
				}
			})
		}

		t.Run(path+"/union_beside_root_properties_is_sent_as_declared", func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			schema, err := convertBedrockToolSchema(t, path, ctx, "us.amazon.nova-pro-v1:0",
				mustToolSchema(t, `{"type":"object","properties":{"query":{"type":"string"}},"anyOf":[{"type":"object","minProperties":1}],"required":["query"]}`))
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if branches, _ := schema["anyOf"].([]any); len(branches) != 1 {
				t.Fatalf("a union beside root properties must be kept, got %v", schema)
			}
		})

		t.Run(path+"/datasheet_row_keeps_root_oneOf", func(t *testing.T) {
			schemas.SetCapabilityResolver(func(_ schemas.ModelProvider, model string) *schemas.ModelCapabilities {
				if model == "us.amazon.nova-pro-v1:0" {
					return &schemas.ModelCapabilities{SupportsRootSchemaComposition: new(true)}
				}
				return nil
			})
			t.Cleanup(func() { schemas.SetCapabilityResolver(nil) })
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			schema, err := convertBedrockToolSchema(t, path, ctx, "us.amazon.nova-pro-v1:0", mustToolSchema(t, codexRootOneOfSchema))
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if branches, _ := schema["oneOf"].([]any); len(branches) != 2 {
				t.Fatalf("a true datasheet row must keep the root union, got %v", schema)
			}
		})

		t.Run(path+"/claude_too_complex_is_bad_request", func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			_, err := convertBedrockToolSchema(t, path, ctx, "global.anthropic.claude-sonnet-4-6", tooManyBranchesSchema(t))
			if err == nil || !providerUtils.IsInvalidRequestError(err) {
				t.Fatalf("expected a caller-facing invalid request error, got %v", err)
			}
		})
	}
}

// BenchmarkConverseToolSchemaClaude measures Claude Chat conversion with a plain
// object tool schema (the common case) and with a root oneOf that gets flattened.
func BenchmarkConverseToolSchemaClaude(b *testing.B) {
	for _, bc := range []struct {
		name string
		raw  string
	}{
		{"plain_object", `{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}`},
		{"root_oneOf", codexRootOneOfSchema},
	} {
		b.Run(bc.name, func(b *testing.B) {
			params := mustToolSchema(b, bc.raw)
			b.ReportAllocs()
			for b.Loop() {
				ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
				if _, err := ToBedrockChatCompletionRequest(ctx, bedrockChatToolSchemaRequest("global.anthropic.claude-sonnet-4-6", params)); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// converseToolChoiceField decodes additionalModelRequestFields.tool_choice, whatever Go type carries it.
func converseToolChoiceField(t *testing.T, req *BedrockConverseRequest) map[string]any {
	t.Helper()
	v, ok := req.AdditionalModelRequestFields.Get("tool_choice")
	if !ok {
		return nil
	}
	raw, err := providerUtils.MarshalSorted(v)
	if err != nil {
		t.Fatalf("marshal tool_choice: %v", err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode tool_choice %s: %v", raw, err)
	}
	return out
}

func parallelChatTools(names ...string) []schemas.ChatTool {
	tools := make([]schemas.ChatTool, 0, len(names))
	for _, n := range names {
		tools = append(tools, schemas.ChatTool{Type: schemas.ChatToolTypeFunction, Function: &schemas.ChatToolFunction{Name: n}})
	}
	return tools
}

// parallel_tool_calls: false reaches Claude on Converse only as a typeless
// additionalModelRequestFields.tool_choice.disable_parallel_tool_use next to
// toolConfig.toolChoice; a type there conflicts with the typed choice (ValidationException).
func TestToBedrockChatCompletionRequest_ParallelToolCalls(t *testing.T) {
	str := func(s schemas.ChatToolChoiceType) *schemas.ChatToolChoice {
		return &schemas.ChatToolChoice{ChatToolChoiceStr: schemas.Ptr(string(s))}
	}
	bash := schemas.ChatTool{Type: schemas.ChatToolType("bash_20250124"), Name: "bash"}
	computer := schemas.ChatTool{Type: schemas.ChatToolType("computer_20251124"), Name: "computer", DisplayWidthPx: schemas.Ptr(1280)}

	tests := []struct {
		name      string
		model     string
		tools     []schemas.ChatTool
		choice    *schemas.ChatToolChoice
		parallel  *bool
		wantTyped string // "auto", "any", "tool" or "" for no typed toolChoice
		wantField map[string]any
	}{
		{"false with no tool choice adds typed auto", "global.anthropic.claude-sonnet-4-6", parallelChatTools("get_weather", "get_time"), nil, schemas.Ptr(false),
			"auto", map[string]any{"disable_parallel_tool_use": true}},
		{"false with auto", "global.anthropic.claude-sonnet-4-6", parallelChatTools("get_weather"), str(schemas.ChatToolChoiceTypeAuto), schemas.Ptr(false),
			"auto", map[string]any{"disable_parallel_tool_use": true}},
		{"false with required keeps typed any", "global.anthropic.claude-sonnet-4-6", parallelChatTools("get_weather"), str(schemas.ChatToolChoiceTypeRequired), schemas.Ptr(false),
			"any", map[string]any{"disable_parallel_tool_use": true}},
		{"false with none sends nothing", "global.anthropic.claude-sonnet-4-6", parallelChatTools("get_weather"), str(schemas.ChatToolChoiceTypeNone), schemas.Ptr(false),
			"", nil},
		{"true sends nothing", "global.anthropic.claude-sonnet-4-6", parallelChatTools("get_weather"), nil, schemas.Ptr(true),
			"", nil},
		{"non-Anthropic model sends nothing", "amazon.nova-pro-v1:0", parallelChatTools("get_weather"), nil, schemas.Ptr(false),
			"", nil},
		{"server tools only carry the type themselves", "global.anthropic.claude-sonnet-4-6", []schemas.ChatTool{bash}, nil, schemas.Ptr(false),
			"", map[string]any{"type": "auto", "disable_parallel_tool_use": true}},
		{"pinned server tool carries the flag in the tunneled choice", "global.anthropic.claude-sonnet-4-6", []schemas.ChatTool{computer},
			&schemas.ChatToolChoice{ChatToolChoiceStruct: &schemas.ChatToolChoiceStruct{Type: schemas.ChatToolChoiceTypeFunction, Function: &schemas.ChatToolChoiceFunction{Name: "computer"}}},
			schemas.Ptr(false), "", map[string]any{"type": "tool", "name": "computer", "disable_parallel_tool_use": true}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			req := &schemas.BifrostChatRequest{
				Provider: schemas.Bedrock,
				Model:    tt.model,
				Input:    []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("Weather in Tokyo, Paris and Lima?")}}},
				Params:   &schemas.ChatParameters{Tools: tt.tools, ToolChoice: tt.choice, ParallelToolCalls: tt.parallel},
			}
			out, err := ToBedrockChatCompletionRequest(ctx, req)
			if err != nil {
				t.Fatalf("ToBedrockChatCompletionRequest failed: %v", err)
			}
			assertConverseParallelToolUse(t, out, tt.wantTyped, tt.wantField)
		})
	}
}

func TestToBedrockResponsesRequest_ParallelToolCalls(t *testing.T) {
	str := func(s schemas.ResponsesToolChoiceType) *schemas.ResponsesToolChoice {
		return &schemas.ResponsesToolChoice{ResponsesToolChoiceStr: schemas.Ptr(string(s))}
	}
	tests := []struct {
		name      string
		model     string
		choice    *schemas.ResponsesToolChoice
		parallel  *bool
		wantTyped string
		wantField map[string]any
	}{
		{"false with no tool choice adds typed auto", "global.anthropic.claude-sonnet-4-6", nil, schemas.Ptr(false), "auto", map[string]any{"disable_parallel_tool_use": true}},
		{"false with required keeps typed any", "global.anthropic.claude-sonnet-4-6", str(schemas.ResponsesToolChoiceTypeRequired), schemas.Ptr(false), "any", map[string]any{"disable_parallel_tool_use": true}},
		{"false with none sends native none", "global.anthropic.claude-sonnet-4-6", str(schemas.ResponsesToolChoiceTypeNone), schemas.Ptr(false), "", map[string]any{"type": "none"}},
		{"true with none sends native none", "global.anthropic.claude-sonnet-4-6", str(schemas.ResponsesToolChoiceTypeNone), schemas.Ptr(true), "", map[string]any{"type": "none"}},
		{"non-Anthropic none sends nothing", "amazon.nova-pro-v1:0", str(schemas.ResponsesToolChoiceTypeNone), schemas.Ptr(false), "", nil},
		{"true sends nothing", "global.anthropic.claude-sonnet-4-6", nil, schemas.Ptr(true), "", nil},
		{"non-Anthropic model sends nothing", "amazon.nova-pro-v1:0", nil, schemas.Ptr(false), "", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			tool := func(name string) schemas.ResponsesTool {
				return schemas.ResponsesTool{Type: schemas.ResponsesToolTypeFunction, Name: schemas.Ptr(name), ResponsesToolFunction: &schemas.ResponsesToolFunction{}}
			}
			req := &schemas.BifrostResponsesRequest{
				Provider: schemas.Bedrock,
				Model:    tt.model,
				Input: []schemas.ResponsesMessage{{
					Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
					Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("Weather in Tokyo, Paris and Lima?")},
				}},
				Params: &schemas.ResponsesParameters{
					Tools:             []schemas.ResponsesTool{tool("get_weather"), tool("get_time")},
					ToolChoice:        tt.choice,
					ParallelToolCalls: tt.parallel,
				},
			}
			out, err := ToBedrockResponsesRequest(ctx, req)
			if err != nil {
				t.Fatalf("ToBedrockResponsesRequest failed: %v", err)
			}
			assertConverseParallelToolUse(t, out, tt.wantTyped, tt.wantField)
		})
	}
}

// TestToBedrockResponsesRequest_ToolChoiceNoneKeepsTools: tool_choice "none" must reach
// Claude as a native instruction while the tool definitions stay in the Converse request,
// so replaying earlier toolUse/toolResult blocks still validates. Converse has no typed
// "none", and dropping toolConfig would drop the tools the replay needs. Non-Claude models
// keep the previous behavior and receive no instruction.
func TestToBedrockResponsesRequest_ToolChoiceNoneKeepsTools(t *testing.T) {
	for _, tt := range []struct {
		name      string
		model     string
		choice    *schemas.ResponsesToolChoice
		wantField map[string]any
	}{
		{"Claude carries native none from the string form", "global.anthropic.claude-haiku-5-5",
			&schemas.ResponsesToolChoice{ResponsesToolChoiceStr: schemas.Ptr(string(schemas.ResponsesToolChoiceTypeNone))},
			map[string]any{"type": "none"}},
		{"Claude carries native none from the struct form", "global.anthropic.claude-haiku-5-5",
			&schemas.ResponsesToolChoice{ResponsesToolChoiceStruct: &schemas.ResponsesToolChoiceStruct{Type: schemas.ResponsesToolChoiceTypeNone}},
			map[string]any{"type": "none"}},
		{"Nova sends nothing", "amazon.nova-pro-v1:0",
			&schemas.ResponsesToolChoice{ResponsesToolChoiceStr: schemas.Ptr(string(schemas.ResponsesToolChoiceTypeNone))},
			nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			req := &schemas.BifrostResponsesRequest{
				Provider: schemas.Bedrock,
				Model:    tt.model,
				Input: []schemas.ResponsesMessage{{
					Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
					Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("Answer from the earlier lookup result.")},
				}},
				Params: &schemas.ResponsesParameters{
					Tools: []schemas.ResponsesTool{{
						Type:                  schemas.ResponsesToolTypeFunction,
						Name:                  schemas.Ptr("lookup"),
						ResponsesToolFunction: &schemas.ResponsesToolFunction{},
					}},
					ToolChoice: tt.choice,
				},
			}
			out, err := ToBedrockResponsesRequest(ctx, req)
			if err != nil {
				t.Fatalf("ToBedrockResponsesRequest failed: %v", err)
			}
			if out.ToolConfig == nil || len(out.ToolConfig.Tools) != 1 {
				t.Fatalf("tool definitions must survive tool_choice none, got %+v", out.ToolConfig)
			}
			if out.ToolConfig.ToolChoice != nil {
				t.Errorf("typed toolConfig.toolChoice must stay unset for none, got %+v", out.ToolConfig.ToolChoice)
			}
			gotField := converseToolChoiceField(t, out)
			if (gotField == nil) != (tt.wantField == nil) || fmt.Sprint(gotField) != fmt.Sprint(tt.wantField) {
				t.Errorf("additionalModelRequestFields.tool_choice = %v, want %v", gotField, tt.wantField)
			}
		})
	}
}

// tool_choice "none" must survive the history rebuild as well. When the request carries no
// top-level tools, ensureResponsesToolConfigForConversation rebuilds toolConfig from the
// function_call/function_call_output blocks in the input, and the native instruction is only
// applied after that. Both the rebuilt definition and the instruction therefore have to be on
// the same Converse body, otherwise an ordering regression would pass every supplied-tools case.
func TestToBedrockResponsesRequest_ToolChoiceNoneAfterHistoryRebuild(t *testing.T) {
	const model = "global.anthropic.claude-sonnet-4-6"
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	text := func(s string) *schemas.ResponsesMessageContent {
		return &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr(s)}
	}
	req := &schemas.BifrostResponsesRequest{
		Provider: schemas.Bedrock,
		Model:    model,
		Input: []schemas.ResponsesMessage{
			{Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser), Content: text("Weather in Tokyo?")},
			{Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall), ResponsesToolMessage: &schemas.ResponsesToolMessage{
				CallID: schemas.Ptr("call_1"), Name: schemas.Ptr("get_weather"), Arguments: schemas.Ptr(`{"city":"Tokyo"}`),
			}},
			{Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCallOutput), ResponsesToolMessage: &schemas.ResponsesToolMessage{
				CallID: schemas.Ptr("call_1"), Output: &schemas.ResponsesToolMessageOutputStruct{ResponsesToolCallOutputStr: schemas.Ptr("sunny")},
			}},
			{Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser), Content: text("Summarize that in one line.")},
		},
		Params: &schemas.ResponsesParameters{
			ToolChoice: &schemas.ResponsesToolChoice{ResponsesToolChoiceStr: schemas.Ptr(string(schemas.ResponsesToolChoiceTypeNone))},
		},
	}
	out, err := ToBedrockResponsesRequest(ctx, req)
	if err != nil {
		t.Fatalf("ToBedrockResponsesRequest failed: %v", err)
	}
	if out.ToolConfig == nil || len(out.ToolConfig.Tools) == 0 {
		t.Fatal("expected the tool definition to be rebuilt from the input history")
	}
	rebuilt := false
	for _, tool := range out.ToolConfig.Tools {
		if tool.ToolSpec != nil && tool.ToolSpec.Name == "get_weather" {
			rebuilt = true
		}
	}
	if !rebuilt {
		t.Fatalf("rebuilt toolConfig does not carry get_weather: %+v", out.ToolConfig.Tools)
	}
	if out.ToolConfig.ToolChoice != nil {
		t.Errorf("typed toolConfig.toolChoice must stay unset for none, got %+v", out.ToolConfig.ToolChoice)
	}
	if got := converseToolChoiceField(t, out); fmt.Sprint(got) != fmt.Sprint(map[string]any{"type": "none"}) {
		t.Errorf("additionalModelRequestFields.tool_choice = %v, want map[type:none]", got)
	}
	var toolUses, toolResults int
	for _, msg := range out.Messages {
		for _, block := range msg.Content {
			if block.ToolUse != nil {
				toolUses++
			}
			if block.ToolResult != nil {
				toolResults++
			}
		}
	}
	if toolUses != 1 || toolResults != 1 {
		t.Errorf("history replay kept %d toolUse and %d toolResult blocks, want 1 and 1", toolUses, toolResults)
	}
}

// With no tool definitions anywhere, Anthropic rejects tool_choice outright, so an
// explicit "none" from a client that always sends it must not become a native field.
func TestToBedrockResponsesRequest_ToolChoiceNoneWithoutTools(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	req := &schemas.BifrostResponsesRequest{
		Provider: schemas.Bedrock,
		Model:    "global.anthropic.claude-sonnet-4-6",
		Input: []schemas.ResponsesMessage{{
			Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
			Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("Say hello.")},
		}},
		Params: &schemas.ResponsesParameters{
			ToolChoice: &schemas.ResponsesToolChoice{ResponsesToolChoiceStr: schemas.Ptr(string(schemas.ResponsesToolChoiceTypeNone))},
		},
	}
	out, err := ToBedrockResponsesRequest(ctx, req)
	if err != nil {
		t.Fatalf("ToBedrockResponsesRequest failed: %v", err)
	}
	if out.ToolConfig != nil && len(out.ToolConfig.Tools) > 0 {
		t.Fatalf("expected no tool config, got %d tools", len(out.ToolConfig.Tools))
	}
	if got := converseToolChoiceField(t, out); got != nil {
		t.Errorf("tool_choice = %v on a request with no tools, want the field absent", got)
	}
}

// An empty tunneled tools list carries no definition, so the field must stay absent: the
// tunneled key existing is not enough for Converse to accept tool_choice next to it.
func TestToBedrockResponsesRequest_ToolChoiceNoneSkipsEmptyTunneledTools(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	req := &schemas.BifrostResponsesRequest{
		Provider: schemas.Bedrock,
		Model:    "global.anthropic.claude-sonnet-4-6",
		Input: []schemas.ResponsesMessage{{
			Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
			Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("Say hello.")},
		}},
		Params: &schemas.ResponsesParameters{
			ToolChoice: &schemas.ResponsesToolChoice{ResponsesToolChoiceStr: schemas.Ptr(string(schemas.ResponsesToolChoiceTypeNone))},
			ExtraParams: map[string]any{
				"additionalModelRequestFieldPaths": map[string]any{"tools": []any{}},
			},
		},
	}
	out, err := ToBedrockResponsesRequest(ctx, req)
	if err != nil {
		t.Fatalf("ToBedrockResponsesRequest failed: %v", err)
	}
	if out.ToolConfig != nil && len(out.ToolConfig.Tools) > 0 {
		t.Fatalf("expected no tool config, got %d tools", len(out.ToolConfig.Tools))
	}
	if got := converseToolChoiceField(t, out); got != nil {
		t.Errorf("tool_choice = %v on a request whose only tools list is empty, want the field absent", got)
	}
}

// A tool_choice the caller forwarded through additionalModelRequestFieldPaths wins over
// the synthesized one, the same way applyBedrockParallelToolUse leaves it alone.
func TestToBedrockResponsesRequest_ToolChoiceNoneLeavesCallerField(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	req := &schemas.BifrostResponsesRequest{
		Provider: schemas.Bedrock,
		Model:    "global.anthropic.claude-sonnet-4-6",
		Input: []schemas.ResponsesMessage{{
			Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
			Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("Say hello.")},
		}},
		Params: &schemas.ResponsesParameters{
			Tools: []schemas.ResponsesTool{{
				Type:                  schemas.ResponsesToolTypeFunction,
				Name:                  schemas.Ptr("lookup"),
				ResponsesToolFunction: &schemas.ResponsesToolFunction{},
			}},
			ToolChoice: &schemas.ResponsesToolChoice{ResponsesToolChoiceStr: schemas.Ptr(string(schemas.ResponsesToolChoiceTypeNone))},
			ExtraParams: map[string]any{
				"additionalModelRequestFieldPaths": map[string]any{"tool_choice": map[string]any{"type": "any"}},
			},
		},
	}
	out, err := ToBedrockResponsesRequest(ctx, req)
	if err != nil {
		t.Fatalf("ToBedrockResponsesRequest failed: %v", err)
	}
	if got := converseToolChoiceField(t, out); fmt.Sprint(got) != "map[type:any]" {
		t.Errorf("additionalModelRequestFields.tool_choice = %v, want the caller value", got)
	}
}

// With no declared tools, Converse needs tools rebuilt from the history's tool calls;
// parallel_tool_calls=false must still cover those, so it is applied after the rebuild.
func TestConverseParallelToolCalls_ToolsRebuiltFromHistory(t *testing.T) {
	const model = "global.anthropic.claude-sonnet-4-6"
	text := func(s string) *schemas.ChatMessageContent {
		return &schemas.ChatMessageContent{ContentStr: schemas.Ptr(s)}
	}

	t.Run("chat", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		req := &schemas.BifrostChatRequest{
			Provider: schemas.Bedrock,
			Model:    model,
			Input: []schemas.ChatMessage{
				{Role: schemas.ChatMessageRoleUser, Content: text("Weather in Tokyo?")},
				{Role: schemas.ChatMessageRoleAssistant, ChatAssistantMessage: &schemas.ChatAssistantMessage{ToolCalls: []schemas.ChatAssistantMessageToolCall{{
					ID:       schemas.Ptr("call_1"),
					Type:     schemas.Ptr("function"),
					Function: schemas.ChatAssistantMessageToolCallFunction{Name: schemas.Ptr("get_weather"), Arguments: `{"city":"Tokyo"}`},
				}}}},
				{Role: schemas.ChatMessageRoleTool, ChatToolMessage: &schemas.ChatToolMessage{ToolCallID: schemas.Ptr("call_1")}, Content: text("sunny")},
				{Role: schemas.ChatMessageRoleUser, Content: text("Now Paris and Lima.")},
			},
			Params: &schemas.ChatParameters{ParallelToolCalls: schemas.Ptr(false)},
		}
		out, err := ToBedrockChatCompletionRequest(ctx, req)
		if err != nil {
			t.Fatalf("ToBedrockChatCompletionRequest failed: %v", err)
		}
		if out.ToolConfig == nil || len(out.ToolConfig.Tools) == 0 {
			t.Fatalf("expected tools rebuilt from history")
		}
		assertConverseParallelToolUse(t, out, "auto", map[string]any{"disable_parallel_tool_use": true})
	})

	t.Run("responses", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		user := func(s string) schemas.ResponsesMessage {
			return schemas.ResponsesMessage{Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser), Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr(s)}}
		}
		req := &schemas.BifrostResponsesRequest{
			Provider: schemas.Bedrock,
			Model:    model,
			Input: []schemas.ResponsesMessage{
				user("Weather in Tokyo?"),
				{Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall), ResponsesToolMessage: &schemas.ResponsesToolMessage{
					CallID: schemas.Ptr("call_1"), Name: schemas.Ptr("get_weather"), Arguments: schemas.Ptr(`{"city":"Tokyo"}`),
				}},
				{Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCallOutput), ResponsesToolMessage: &schemas.ResponsesToolMessage{
					CallID: schemas.Ptr("call_1"), Output: &schemas.ResponsesToolMessageOutputStruct{ResponsesToolCallOutputStr: schemas.Ptr("sunny")},
				}},
				user("Now Paris and Lima."),
			},
			Params: &schemas.ResponsesParameters{ParallelToolCalls: schemas.Ptr(false)},
		}
		out, err := ToBedrockResponsesRequest(ctx, req)
		if err != nil {
			t.Fatalf("ToBedrockResponsesRequest failed: %v", err)
		}
		if out.ToolConfig == nil || len(out.ToolConfig.Tools) == 0 {
			t.Fatalf("expected tools rebuilt from history")
		}
		assertConverseParallelToolUse(t, out, "auto", map[string]any{"disable_parallel_tool_use": true})
	})
}

// A /bedrock Converse caller spells the flag the way AWS accepts it; it must become
// ParallelToolCalls (so InvokeModel and other providers see it) and go out exactly once.
func TestBedrockConverseIngress_ParallelToolUseRoundTrip(t *testing.T) {
	body := `{
		"messages": [{"role": "user", "content": [{"text": "Weather in Tokyo, Paris and Lima?"}]}],
		"toolConfig": {
			"tools": [{"toolSpec": {"name": "get_weather", "inputSchema": {"json": {"type": "object"}}}}],
			"toolChoice": {"auto": {}}
		},
		"additionalModelRequestFields": {"tool_choice": {"disable_parallel_tool_use": true}, "top_k": 5}
	}`
	var converseReq BedrockConverseRequest
	if err := json.Unmarshal([]byte(body), &converseReq); err != nil {
		t.Fatalf("decode: %v", err)
	}
	converseReq.ModelID = "bedrock/global.anthropic.claude-sonnet-4-6"

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	bifrostReq, err := converseReq.ToBifrostResponsesRequest(ctx)
	if err != nil {
		t.Fatalf("ingress: %v", err)
	}
	if p := bifrostReq.Params.ParallelToolCalls; p == nil || *p {
		t.Fatalf("ParallelToolCalls = %v, want false", p)
	}
	if fwd, ok := bifrostReq.Params.ExtraParams["additionalModelRequestFieldPaths"].(*schemas.OrderedMap); !ok {
		t.Fatalf("expected top_k to keep forwarding, got %#v", bifrostReq.Params.ExtraParams["additionalModelRequestFieldPaths"])
	} else if _, ok := fwd.Get("tool_choice"); ok {
		t.Errorf("tool_choice must be consumed, not forwarded verbatim next to the re-synthesized one")
	}

	bifrostReq.Provider = schemas.Bedrock
	out, err := ToBedrockResponsesRequest(ctx, bifrostReq)
	if err != nil {
		t.Fatalf("egress: %v", err)
	}
	assertConverseParallelToolUse(t, out, "auto", map[string]any{"disable_parallel_tool_use": true})
	if v, ok := out.AdditionalModelRequestFields.Get("top_k"); !ok || fmt.Sprint(v) != "5" {
		t.Errorf("top_k = %v, want 5", v)
	}
}

func assertConverseParallelToolUse(t *testing.T, out *BedrockConverseRequest, wantTyped string, wantField map[string]any) {
	t.Helper()
	gotTyped := ""
	if out.ToolConfig != nil && out.ToolConfig.ToolChoice != nil {
		switch tc := out.ToolConfig.ToolChoice; {
		case tc.Auto != nil:
			gotTyped = "auto"
		case tc.Any != nil:
			gotTyped = "any"
		case tc.Tool != nil:
			gotTyped = "tool"
		}
	}
	if gotTyped != wantTyped {
		t.Errorf("toolConfig.toolChoice = %q, want %q", gotTyped, wantTyped)
	}
	gotField := converseToolChoiceField(t, out)
	if (gotField == nil) != (wantField == nil) || fmt.Sprint(gotField) != fmt.Sprint(wantField) {
		t.Errorf("additionalModelRequestFields.tool_choice = %v, want %v", gotField, wantField)
	}
}

// BenchmarkConverseParallelToolCalls measures Claude Converse conversion with
// parallel_tool_calls unset (the common case), false, and an explicit
// tool_choice "none" on Responses, where Converse has no typed equivalent.
func BenchmarkConverseParallelToolCalls(b *testing.B) {
	for _, bc := range []struct {
		name     string
		parallel *bool
	}{
		{"unset", nil},
		{"false", schemas.Ptr(false)},
	} {
		b.Run("chat_"+bc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
				req := &schemas.BifrostChatRequest{
					Provider: schemas.Bedrock,
					Model:    "global.anthropic.claude-sonnet-4-6",
					Input:    []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("Weather in Tokyo?")}}},
					Params:   &schemas.ChatParameters{Tools: parallelChatTools("get_weather", "get_time"), ParallelToolCalls: bc.parallel},
				}
				if _, err := ToBedrockChatCompletionRequest(ctx, req); err != nil {
					b.Fatal(err)
				}
			}
		})
		b.Run("responses_"+bc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
				req := &schemas.BifrostResponsesRequest{
					Provider: schemas.Bedrock,
					Model:    "global.anthropic.claude-sonnet-4-6",
					Input: []schemas.ResponsesMessage{{
						Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
						Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("Weather in Tokyo?")},
					}},
					Params: &schemas.ResponsesParameters{
						Tools:             []schemas.ResponsesTool{{Type: schemas.ResponsesToolTypeFunction, Name: schemas.Ptr("get_weather"), ResponsesToolFunction: &schemas.ResponsesToolFunction{}}},
						ParallelToolCalls: bc.parallel,
					},
				}
				if _, err := ToBedrockResponsesRequest(ctx, req); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
	// The tool_choice "none" branch is a request-path change in this PR, so it
	// gets its own numbers next to the no-choice control above.
	for _, bc := range []struct {
		name     string
		parallel *bool
	}{
		{"unset", nil},
		{"false", schemas.Ptr(false)},
	} {
		b.Run("responses_tool_choice_none_"+bc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
				req := &schemas.BifrostResponsesRequest{
					Provider: schemas.Bedrock,
					Model:    "global.anthropic.claude-sonnet-4-6",
					Input: []schemas.ResponsesMessage{{
						Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
						Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("Weather in Tokyo?")},
					}},
					Params: &schemas.ResponsesParameters{
						Tools:             []schemas.ResponsesTool{{Type: schemas.ResponsesToolTypeFunction, Name: schemas.Ptr("get_weather"), ResponsesToolFunction: &schemas.ResponsesToolFunction{}}},
						ToolChoice:        &schemas.ResponsesToolChoice{ResponsesToolChoiceStr: schemas.Ptr(string(schemas.ResponsesToolChoiceTypeNone))},
						ParallelToolCalls: bc.parallel,
					},
				}
				if _, err := ToBedrockResponsesRequest(ctx, req); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// converseToolStrict returns toolConfig.tools[i].toolSpec.strict as it goes on
// the Converse wire, so a field the struct cannot carry fails the assertion.
func converseToolStrict(t *testing.T, out *BedrockConverseRequest, i int) (value, present bool) {
	t.Helper()
	if out == nil || out.ToolConfig == nil {
		t.Fatalf("expected a toolConfig, got %+v", out)
	}
	raw, err := json.Marshal(out.ToolConfig)
	if err != nil {
		t.Fatalf("marshal toolConfig: %v", err)
	}
	res := providerUtils.GetJSONField(raw, fmt.Sprintf("tools.%d.toolSpec.strict", i))
	return res.Bool(), res.Exists()
}

// strictWeatherSchema is a schema Bedrock accepts under strict tool use:
// every property required and additionalProperties false.
func strictWeatherSchema() *schemas.ToolFunctionParameters {
	return &schemas.ToolFunctionParameters{
		Type: "object",
		Properties: schemas.NewOrderedMapFromPairs(
			schemas.KV("city", schemas.NewOrderedMapFromPairs(schemas.KV("type", "string"))),
		),
		Required:             []string{"city"},
		AdditionalProperties: &schemas.AdditionalPropertiesStruct{AdditionalPropertiesBool: schemas.Ptr(false)},
	}
}

// TestToBedrockChatCompletionRequest_ForwardsToolStrict covers /v1/chat/completions
// to Claude on Bedrock: Converse ToolSpecification has a strict member ("Flag to
// enable structured output enforcement on a tool usage response",
// https://docs.aws.amazon.com/bedrock/latest/APIReference/API_runtime_ToolSpecification.html),
// so function.strict must reach toolSpec.strict instead of being dropped.
// strict:false is the default and stays off the wire, so a client that never
// asked for enforcement (Codex flags every tool false) sends the pre-strict
// bytes even to a profile without structured outputs, such as in.anthropic
// Claude Haiku 4.5; an explicit true is forwarded for Bedrock to accept or 400.
func TestToBedrockChatCompletionRequest_ForwardsToolStrict(t *testing.T) {
	tests := []struct {
		name        string
		model       string
		strict      *bool
		wantPresent bool
		wantValue   bool
	}{
		{"claude strict true", "global.anthropic.claude-sonnet-4-6", schemas.Ptr(true), true, true},
		{"claude strict false omitted", "global.anthropic.claude-sonnet-4-6", schemas.Ptr(false), false, false},
		{"claude strict unset", "global.anthropic.claude-sonnet-4-6", nil, false, false},
		{"in.anthropic haiku 4.5 strict false omitted", "in.anthropic.claude-haiku-4-5-20251001-v1:0", schemas.Ptr(false), false, false},
		{"in.anthropic haiku 4.5 strict true forwarded", "in.anthropic.claude-haiku-4-5-20251001-v1:0", schemas.Ptr(true), true, true},
		{"non-Anthropic model drops strict", "meta.llama3-3-70b-instruct-v1:0", schemas.Ptr(true), false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			req := &schemas.BifrostChatRequest{
				Provider: schemas.Bedrock,
				Model:    tt.model,
				Input:    []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("Weather in Paris?")}}},
				Params: &schemas.ChatParameters{Tools: []schemas.ChatTool{{
					Type: schemas.ChatToolTypeFunction,
					Function: &schemas.ChatToolFunction{
						Name:       "get_weather",
						Parameters: strictWeatherSchema(),
						Strict:     tt.strict,
					},
				}}},
			}
			out, err := ToBedrockChatCompletionRequest(ctx, req)
			if err != nil {
				t.Fatalf("ToBedrockChatCompletionRequest failed: %v", err)
			}
			got, present := converseToolStrict(t, out, 0)
			if present != tt.wantPresent || got != tt.wantValue {
				t.Errorf("toolSpec.strict = (present=%v, value=%v), want (present=%v, value=%v)", present, got, tt.wantPresent, tt.wantValue)
			}
		})
	}
}

// TestToBedrockResponsesRequest_ForwardsToolStrict is the /v1/responses (and Go
// SDK) twin of TestToBedrockChatCompletionRequest_ForwardsToolStrict.
func TestToBedrockResponsesRequest_ForwardsToolStrict(t *testing.T) {
	tests := []struct {
		name        string
		model       string
		strict      *bool
		wantPresent bool
		wantValue   bool
	}{
		{"claude strict true", "global.anthropic.claude-sonnet-4-6", schemas.Ptr(true), true, true},
		{"claude strict false omitted", "global.anthropic.claude-sonnet-4-6", schemas.Ptr(false), false, false},
		{"claude strict unset", "global.anthropic.claude-sonnet-4-6", nil, false, false},
		{"in.anthropic haiku 4.5 strict false omitted", "in.anthropic.claude-haiku-4-5-20251001-v1:0", schemas.Ptr(false), false, false},
		{"in.anthropic haiku 4.5 strict true forwarded", "in.anthropic.claude-haiku-4-5-20251001-v1:0", schemas.Ptr(true), true, true},
		{"non-Anthropic model drops strict", "meta.llama3-3-70b-instruct-v1:0", schemas.Ptr(true), false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			req := &schemas.BifrostResponsesRequest{
				Provider: schemas.Bedrock,
				Model:    tt.model,
				Input: []schemas.ResponsesMessage{{
					Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
					Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("Weather in Paris?")},
				}},
				Params: &schemas.ResponsesParameters{Tools: []schemas.ResponsesTool{{
					Type: schemas.ResponsesToolTypeFunction,
					Name: schemas.Ptr("get_weather"),
					ResponsesToolFunction: &schemas.ResponsesToolFunction{
						Parameters: strictWeatherSchema(),
						Strict:     tt.strict,
					},
				}}},
			}
			out, err := ToBedrockResponsesRequest(ctx, req)
			if err != nil {
				t.Fatalf("ToBedrockResponsesRequest failed: %v", err)
			}
			got, present := converseToolStrict(t, out, 0)
			if present != tt.wantPresent || got != tt.wantValue {
				t.Errorf("toolSpec.strict = (present=%v, value=%v), want (present=%v, value=%v)", present, got, tt.wantPresent, tt.wantValue)
			}
		})
	}
}

// TestBedrockConverseIngress_ToolStrictRoundTrip covers the native
// /bedrock/model/{modelId}/converse route: AWS's own strict tool example must
// keep toolSpec.strict through ingress decode, the neutral request, and egress.
func TestBedrockConverseIngress_ToolStrictRoundTrip(t *testing.T) {
	body := `{
		"messages": [{"role": "user", "content": [{"text": "What's the weather like in New York?"}]}],
		"toolConfig": {
			"tools": [{"toolSpec": {
				"name": "get_weather",
				"description": "Get the current weather for a specified location",
				"strict": true,
				"inputSchema": {"json": {"type": "object", "properties": {"location": {"type": "string"}}, "required": ["location"], "additionalProperties": false}}
			}}]
		}
	}`
	var converseReq BedrockConverseRequest
	if err := json.Unmarshal([]byte(body), &converseReq); err != nil {
		t.Fatalf("decode: %v", err)
	}
	converseReq.ModelID = "bedrock/global.anthropic.claude-sonnet-4-6"

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	bifrostReq, err := converseReq.ToBifrostResponsesRequest(ctx)
	if err != nil {
		t.Fatalf("ingress: %v", err)
	}
	if len(bifrostReq.Params.Tools) != 1 || bifrostReq.Params.Tools[0].ResponsesToolFunction == nil {
		t.Fatalf("expected one function tool, got %+v", bifrostReq.Params.Tools)
	}
	if s := bifrostReq.Params.Tools[0].ResponsesToolFunction.Strict; s == nil || !*s {
		t.Errorf("ingress ResponsesToolFunction.Strict = %v, want true", s)
	}

	bifrostReq.Provider = schemas.Bedrock
	out, err := ToBedrockResponsesRequest(ctx, bifrostReq)
	if err != nil {
		t.Fatalf("egress: %v", err)
	}
	if got, present := converseToolStrict(t, out, 0); !present || !got {
		t.Errorf("egress toolSpec.strict = (present=%v, value=%v), want (present=true, value=true)", present, got)
	}
}

// BenchmarkConverseToolStrict measures the chat egress with and without tool
// strict flags. Forwarding reuses the inbound pointer and resolves the model
// family once per request, so a flagged request costs at most one extra
// allocation however many tools carry the flag.
func BenchmarkConverseToolStrict(b *testing.B) {
	for _, bc := range []struct {
		name   string
		strict *bool
		tools  int
	}{
		{"strict_unset", nil, 1},
		{"strict_true", schemas.Ptr(true), 1},
		{"strict_unset_30_tools", nil, 30},
		{"strict_false_30_tools", schemas.Ptr(false), 30},
	} {
		b.Run(bc.name, func(b *testing.B) {
			params := &schemas.ChatParameters{}
			for i := range bc.tools {
				params.Tools = append(params.Tools, schemas.ChatTool{
					Type:     schemas.ChatToolTypeFunction,
					Function: &schemas.ChatToolFunction{Name: fmt.Sprintf("tool_%d", i), Parameters: strictWeatherSchema(), Strict: bc.strict},
				})
			}
			b.ReportAllocs()
			for b.Loop() {
				ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
				req := &schemas.BifrostChatRequest{
					Provider: schemas.Bedrock,
					Model:    "global.anthropic.claude-sonnet-4-6",
					Input:    []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("Weather in Paris?")}}},
					Params:   params,
				}
				if _, err := ToBedrockChatCompletionRequest(ctx, req); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// TestBedrockToolSpecPreservesExplicitEmptyRequired checks that an explicit required: []
// reaches toolSpec.inputSchema.json on both Converse routes, which serialize the tool
// schema verbatim.
func TestBedrockToolSpecPreservesExplicitEmptyRequired(t *testing.T) {
	newParams := func(t *testing.T) *schemas.ToolFunctionParameters {
		var params schemas.ToolFunctionParameters
		if err := schemas.Unmarshal([]byte(`{"type":"object","properties":{},"required":[],"additionalProperties":false}`), &params); err != nil {
			t.Fatal(err)
		}
		return &params
	}
	assertRequired := func(t *testing.T, req *BedrockConverseRequest) {
		if req.ToolConfig == nil || len(req.ToolConfig.Tools) != 1 || req.ToolConfig.Tools[0].ToolSpec == nil {
			t.Fatalf("expected one toolSpec, got %+v", req.ToolConfig)
		}
		if got := string(req.ToolConfig.Tools[0].ToolSpec.InputSchema.JSON); !strings.Contains(got, `"required":[]`) {
			t.Fatalf("inputSchema.json lost required: []: %s", got)
		}
	}

	t.Run("chat", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		req, err := ToBedrockChatCompletionRequest(ctx, &schemas.BifrostChatRequest{
			Provider: schemas.Bedrock,
			Model:    "global.anthropic.claude-sonnet-4-6",
			Input:    []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("Take a screenshot.")}}},
			Params: &schemas.ChatParameters{
				Tools: []schemas.ChatTool{{
					Type:     schemas.ChatToolTypeFunction,
					Function: &schemas.ChatToolFunction{Name: "take_screenshot", Parameters: newParams(t)},
				}},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		assertRequired(t, req)
	})

	t.Run("responses", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		req, err := ToBedrockResponsesRequest(ctx, &schemas.BifrostResponsesRequest{
			Provider: schemas.Bedrock,
			Model:    "global.anthropic.claude-sonnet-4-6",
			Input:    []schemas.ResponsesMessage{glmUserMessage("Take a screenshot.")},
			Params: &schemas.ResponsesParameters{
				Tools: []schemas.ResponsesTool{{
					Type:                  schemas.ResponsesToolTypeFunction,
					Name:                  schemas.Ptr("take_screenshot"),
					ResponsesToolFunction: &schemas.ResponsesToolFunction{Parameters: newParams(t)},
				}},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		assertRequired(t, req)
	})
}

// TestConverseToolDescriptionNeverEmpty checks that no tool Bifrost sends to Converse has an
// empty description. Converse rejects toolSpec.description "" with "Member must have length
// greater than or equal to 1", and a client's tool can carry one (an MCP tool without a
// description, through Claude Code). An empty description gets the same generic text as a
// missing one. The table covers every route that builds Converse tools: /anthropic (inference
// and count_tokens), /v1/responses and the Go SDK, /v1/chat/completions, and the native
// /bedrock converse route, plus the structured-output tool built from text.format.
func TestConverseToolDescriptionNeverEmpty(t *testing.T) {
	const model = "global.anthropic.claude-sonnet-4-6"
	routes := []struct {
		name  string
		build func(t *testing.T, ctx *schemas.BifrostContext) (*BedrockConverseRequest, error)
	}{
		{"/anthropic/v1/messages and count_tokens", func(t *testing.T, ctx *schemas.BifrostContext) (*BedrockConverseRequest, error) {
			body := `{"model":"` + model + `","max_tokens":256,"messages":[{"role":"user","content":"hi"}],` +
				`"tools":[{"name":"Read","description":"Read a file","input_schema":{"type":"object"}},` +
				`{"name":"mcp__probe__ping","description":"","input_schema":{"type":"object"}}]}`
			var in anthropic.AnthropicMessageRequest
			if err := json.Unmarshal([]byte(body), &in); err != nil {
				t.Fatalf("decode: %v", err)
			}
			req := in.ToBifrostResponsesRequest(ctx)
			req.Provider = schemas.Bedrock
			return ToBedrockResponsesRequest(ctx, req)
		}},
		{"/v1/responses and the Go SDK", func(t *testing.T, ctx *schemas.BifrostContext) (*BedrockConverseRequest, error) {
			fn := func(name, description string) schemas.ResponsesTool {
				return schemas.ResponsesTool{Type: schemas.ResponsesToolTypeFunction, Name: new(name), Description: new(description),
					ResponsesToolFunction: &schemas.ResponsesToolFunction{Parameters: strictWeatherSchema()}}
			}
			return ToBedrockResponsesRequest(ctx, &schemas.BifrostResponsesRequest{
				Provider: schemas.Bedrock,
				Model:    model,
				Input:    []schemas.ResponsesMessage{{Role: new(schemas.ResponsesInputMessageRoleUser), Content: &schemas.ResponsesMessageContent{ContentStr: new("hi")}}},
				Params:   &schemas.ResponsesParameters{Tools: []schemas.ResponsesTool{fn("Read", "Read a file"), fn("ping", "")}},
			})
		}},
		{"/v1/chat/completions", func(t *testing.T, ctx *schemas.BifrostContext) (*BedrockConverseRequest, error) {
			fn := func(name, description string) schemas.ChatTool {
				return schemas.ChatTool{Type: schemas.ChatToolTypeFunction,
					Function: &schemas.ChatToolFunction{Name: name, Description: new(description), Parameters: strictWeatherSchema()}}
			}
			return ToBedrockChatCompletionRequest(ctx, &schemas.BifrostChatRequest{
				Provider: schemas.Bedrock,
				Model:    model,
				Input:    []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: new("hi")}}},
				Params:   &schemas.ChatParameters{Tools: []schemas.ChatTool{fn("Read", "Read a file"), fn("ping", "")}},
			})
		}},
		{"/bedrock/model/{id}/converse", func(t *testing.T, ctx *schemas.BifrostContext) (*BedrockConverseRequest, error) {
			body := `{"messages":[{"role":"user","content":[{"text":"hi"}]}],"toolConfig":{"tools":[` +
				`{"toolSpec":{"name":"Read","description":"Read a file","inputSchema":{"json":{"type":"object"}}}},` +
				`{"toolSpec":{"name":"ping","description":"","inputSchema":{"json":{"type":"object"}}}}]}}`
			var in BedrockConverseRequest
			if err := json.Unmarshal([]byte(body), &in); err != nil {
				t.Fatalf("decode: %v", err)
			}
			in.ModelID = "bedrock/" + model
			req, err := in.ToBifrostResponsesRequest(ctx)
			if err != nil {
				t.Fatalf("ingress: %v", err)
			}
			req.Provider = schemas.Bedrock
			return ToBedrockResponsesRequest(ctx, req)
		}},
	}
	for _, r := range routes {
		t.Run(r.name, func(t *testing.T) {
			out, err := r.build(t, schemas.NewBifrostContext(context.Background(), schemas.NoDeadline))
			if err != nil {
				t.Fatalf("conversion failed: %v", err)
			}
			if out.ToolConfig == nil {
				t.Fatal("no toolConfig")
			}
			var descriptions []string
			for _, tool := range out.ToolConfig.Tools {
				if tool.ToolSpec == nil {
					continue
				}
				if tool.ToolSpec.Description == nil || *tool.ToolSpec.Description == "" {
					t.Errorf("toolSpec %q has an empty description, which Converse rejects", tool.ToolSpec.Name)
					continue
				}
				descriptions = append(descriptions, *tool.ToolSpec.Description)
			}
			if want := []string{"Read a file", "Function tool"}; strings.Join(descriptions, "|") != strings.Join(want, "|") {
				t.Errorf("descriptions = %q, want %q (a real description kept, an empty one replaced like a missing one)", descriptions, want)
			}
		})
	}

	t.Run("text.format json_schema structured-output tool", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		tool, _, err := convertTextFormatToTool(ctx, model, &schemas.ResponsesTextConfig{Format: &schemas.ResponsesTextConfigFormat{
			Type:       "json_schema",
			Name:       new("answer"),
			JSONSchema: &schemas.ResponsesTextConfigFormatJSONSchema{Description: new(""), Schema: &schemas.JSONSchemaOrBool{SchemaBool: new(true)}},
		}})
		if err != nil || tool == nil || tool.ToolSpec == nil {
			t.Fatalf("convertTextFormatToTool = (%v, %v)", tool, err)
		}
		if d := tool.ToolSpec.Description; d == nil || *d == "" {
			t.Errorf("structured-output toolSpec has an empty description, which Converse rejects")
		}
	})
}

func TestBedrockConverseIngress_NovaSystemTools_OpenAIRouteNoName(t *testing.T) {
	for _, tc := range []struct {
		name           string
		systemTool     BedrockSystemToolType
		wantOpenAIType string
	}{
		{
			name:           "nova_grounding",
			systemTool:     BedrockSystemToolNovaGrounding,
			wantOpenAIType: string(schemas.ResponsesToolTypeWebSearch),
		},
		{
			name:           "nova_code_interpreter",
			systemTool:     BedrockSystemToolNovaCodeInterpreter,
			wantOpenAIType: string(schemas.ResponsesToolTypeCodeInterpreter),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := fmt.Sprintf(`{
				"messages": [{"role": "user", "content": [{"text": "Search for today's news"}]}],
				"toolConfig": {
					"tools": [{"systemTool": {"name": %q}}],
					"toolChoice": {"tool": {"name": %q}}
				},
				"inferenceConfig": {"maxTokens": 500}
			}`, tc.systemTool, tc.systemTool)
			var converseReq BedrockConverseRequest
			if err := json.Unmarshal([]byte(body), &converseReq); err != nil {
				t.Fatalf("decode: %v", err)
			}
			converseReq.ModelID = "openai/gpt-4o"

			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			bifrostReq, err := converseReq.ToBifrostResponsesRequest(ctx)
			if err != nil {
				t.Fatalf("ingress: %v", err)
			}
			bifrostReq.Provider = schemas.OpenAI
			bifrostReq.Model = "gpt-4o"

			openAIReq := openai.ToOpenAIResponsesRequest(ctx, bifrostReq)
			if openAIReq == nil {
				t.Fatal("expected non-nil OpenAIResponsesRequest")
			}
			raw, err := openAIReq.MarshalJSON()
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			var decoded struct {
				Tools []map[string]any `json:"tools"`
			}
			if err := json.Unmarshal(raw, &decoded); err != nil {
				t.Fatalf("unmarshal marshaled OpenAI request: %v", err)
			}
			if len(decoded.Tools) != 1 {
				t.Fatalf("expected 1 tool in OpenAI payload, got %d (%s)", len(decoded.Tools), string(raw))
			}
			if decoded.Tools[0]["type"] != tc.wantOpenAIType {
				t.Errorf("expected tool type %q, got %v", tc.wantOpenAIType, decoded.Tools[0]["type"])
			}
			if _, hasName := decoded.Tools[0]["name"]; hasName {
				t.Errorf("expected no top-level name on OpenAI %s tool, got %v (raw=%s)", tc.wantOpenAIType, decoded.Tools[0]["name"], string(raw))
			}
			if bifrostReq.Params.Tools[0].Name != nil {
				t.Errorf("expected ingress tool Name to be nil, got %q", *bifrostReq.Params.Tools[0].Name)
			}
			if tc.systemTool == BedrockSystemToolNovaCodeInterpreter {
				container, ok := decoded.Tools[0]["container"].(map[string]any)
				if !ok || container["type"] != "auto" {
					t.Errorf("expected OpenAI code_interpreter container {\"type\":\"auto\"}, got %#v (raw=%s)", decoded.Tools[0]["container"], string(raw))
				}
			}
		})
	}
}

func TestToBedrockConverseResponse_NovaServerToolBlocks(t *testing.T) {
	assistantTextMsg := func(text string) schemas.ResponsesMessage {
		return schemas.ResponsesMessage{
			Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage),
			Role: schemas.Ptr(schemas.ResponsesInputMessageRoleAssistant),
			Content: &schemas.ResponsesMessageContent{
				ContentStr: schemas.Ptr(text),
			},
		}
	}

	hasServerToolBlocks := func(resp *BedrockConverseResponse, wantName, wantResultType string) (bool, bool) {
		if resp == nil || resp.Output == nil || resp.Output.Message == nil {
			return false, false
		}
		var hasUse, hasResult bool
		for _, block := range resp.Output.Message.Content {
			if block.ToolUse != nil && block.ToolUse.Name == wantName && block.ToolUse.Type == "server_tool_use" {
				hasUse = true
			}
			if block.ToolResult != nil && block.ToolResult.Type != nil && *block.ToolResult.Type == wantResultType {
				hasResult = true
			}
		}
		return hasUse, hasResult
	}

	t.Run("nova_grounding_with_web_search_call", func(t *testing.T) {
		bifrostResp := &schemas.BifrostResponsesResponse{
			Model: "gpt-4o",
			Output: []schemas.ResponsesMessage{
				{
					Type: schemas.Ptr(schemas.ResponsesMessageTypeWebSearchCall),
					ResponsesToolMessage: &schemas.ResponsesToolMessage{
						CallID: schemas.Ptr("ws_123"),
						Action: &schemas.ResponsesToolMessageActionStruct{
							ResponsesWebSearchToolCallAction: &schemas.ResponsesWebSearchToolCallAction{
								Query: schemas.Ptr("current weather in Tokyo"),
							},
						},
					},
				},
				assistantTextMsg("It is currently 18C in Tokyo."),
			},
		}
		converseResp, err := ToBedrockConverseResponseWithContext(nil, bifrostResp)
		if err != nil {
			t.Fatalf("ToBedrockConverseResponseWithContext failed: %v", err)
		}
		hasUse, hasResult := hasServerToolBlocks(converseResp, string(BedrockSystemToolNovaGrounding), BedrockNovaGroundingResultType)
		if !hasUse || !hasResult {
			t.Fatalf("expected nova_grounding server_tool_use and nova_grounding_result, got hasUse=%v hasResult=%v content=%+v", hasUse, hasResult, converseResp.Output.Message.Content)
		}
	})

	t.Run("nova_code_interpreter_with_code_interpreter_call", func(t *testing.T) {
		bifrostResp := &schemas.BifrostResponsesResponse{
			Model: "gpt-4o",
			Output: []schemas.ResponsesMessage{
				{
					Type: schemas.Ptr(schemas.ResponsesMessageTypeCodeInterpreterCall),
					ID:   schemas.Ptr("ci_123"),
					ResponsesToolMessage: &schemas.ResponsesToolMessage{
						ResponsesCodeInterpreterToolCall: &schemas.ResponsesCodeInterpreterToolCall{
							ContainerID: "cntr_123",
							Code:        schemas.Ptr("print(127 * 389)"),
							Outputs: []schemas.ResponsesCodeInterpreterOutput{
								{ResponsesCodeInterpreterOutputLogs: &schemas.ResponsesCodeInterpreterOutputLogs{Logs: "49403\n"}},
							},
						},
					},
				},
				assistantTextMsg("127 * 389 = 49403."),
			},
		}
		converseResp, err := ToBedrockConverseResponseWithContext(nil, bifrostResp)
		if err != nil {
			t.Fatalf("ToBedrockConverseResponseWithContext failed: %v", err)
		}
		hasUse, hasResult := hasServerToolBlocks(converseResp, string(BedrockSystemToolNovaCodeInterpreter), BedrockNovaCodeInterpreterResultType)
		if !hasUse || !hasResult {
			t.Fatalf("expected nova_code_interpreter server_tool_use and nova_code_interpreter_result, got hasUse=%v hasResult=%v content=%+v", hasUse, hasResult, converseResp.Output.Message.Content)
		}
	})

	t.Run("dropped_tool_plain_text_response_lacks_server_tool_blocks", func(t *testing.T) {
		// When the hosted tool is dropped before reaching OpenAI, OpenAI returns only
		// an assistant text message, so the Converse response has no server_tool_use
		// or *_result blocks and the folder 430 assertions fail.
		bifrostResp := &schemas.BifrostResponsesResponse{
			Model:  "gpt-4o",
			Output: []schemas.ResponsesMessage{assistantTextMsg("127 * 389 = 49403.")},
		}
		converseResp, err := ToBedrockConverseResponseWithContext(nil, bifrostResp)
		if err != nil {
			t.Fatalf("ToBedrockConverseResponseWithContext failed: %v", err)
		}
		for _, tc := range []struct {
			toolName   string
			resultType string
		}{
			{string(BedrockSystemToolNovaGrounding), BedrockNovaGroundingResultType},
			{string(BedrockSystemToolNovaCodeInterpreter), BedrockNovaCodeInterpreterResultType},
		} {
			hasUse, hasResult := hasServerToolBlocks(converseResp, tc.toolName, tc.resultType)
			if hasUse || hasResult {
				t.Errorf("expected no %s/%s blocks when tool was dropped, got hasUse=%v hasResult=%v", tc.toolName, tc.resultType, hasUse, hasResult)
			}
		}
	})

	t.Run("nova_grounding_with_native_openai_web_search_call", func(t *testing.T) {
		rawJSON := `{
			"model": "gpt-4o",
			"output": [
				{
					"id": "ws_123",
					"type": "web_search_call",
					"status": "completed",
					"action": {
						"type": "search",
						"query": "current weather in Tokyo"
					}
				},
				{
					"id": "msg_123",
					"type": "message",
					"role": "assistant",
					"content": [{"type": "output_text", "text": "It is currently 18C in Tokyo."}]
				}
			]
		}`
		var bifrostResp schemas.BifrostResponsesResponse
		if err := json.Unmarshal([]byte(rawJSON), &bifrostResp); err != nil {
			t.Fatalf("failed to unmarshal native OpenAI web_search_call response: %v", err)
		}
		if bifrostResp.Output[0].ID == nil || *bifrostResp.Output[0].ID != "ws_123" {
			t.Fatalf("expected Output[0].ID == ws_123, got %v", bifrostResp.Output[0].ID)
		}
		if bifrostResp.Output[0].ResponsesToolMessage != nil && bifrostResp.Output[0].ResponsesToolMessage.CallID != nil {
			t.Fatalf("expected native OpenAI web_search_call to have nil CallID, got %v", *bifrostResp.Output[0].ResponsesToolMessage.CallID)
		}
		converseResp, err := ToBedrockConverseResponseWithContext(nil, &bifrostResp)
		if err != nil {
			t.Fatalf("ToBedrockConverseResponseWithContext failed: %v", err)
		}
		hasUse, hasResult := hasServerToolBlocks(converseResp, string(BedrockSystemToolNovaGrounding), BedrockNovaGroundingResultType)
		if !hasUse || !hasResult {
			t.Fatalf("expected nova_grounding server_tool_use and nova_grounding_result for native web_search_call, got hasUse=%v hasResult=%v content=%+v", hasUse, hasResult, converseResp.Output.Message.Content)
		}
	})
}

func TestToBedrockConverseStreamResponse_NativeOpenAIWebSearchCallIDFallback(t *testing.T) {
	t.Run("native_openai_web_search_call_uses_item_id", func(t *testing.T) {
		rawEvent := `{"type":"response.output_item.added","sequence_number":2,"output_index":0,"item":{"id":"ws_123","type":"web_search_call","status":"in_progress","action":{"type":"search"}}}`
		var streamResp schemas.BifrostResponsesStreamResponse
		if err := json.Unmarshal([]byte(rawEvent), &streamResp); err != nil {
			t.Fatalf("failed to unmarshal output_item.added event: %v", err)
		}
		event, err := ToBedrockConverseStreamResponse(&streamResp)
		if err != nil {
			t.Fatalf("ToBedrockConverseStreamResponse failed: %v", err)
		}
		if event == nil || event.Start == nil || event.Start.ToolUse == nil {
			t.Fatalf("expected ToolUse start event for native web_search_call, got %+v", event)
		}
		if event.Start.ToolUse.Name != string(BedrockSystemToolNovaGrounding) {
			t.Fatalf("expected ToolUse.Name=%s, got %s", BedrockSystemToolNovaGrounding, event.Start.ToolUse.Name)
		}
		if event.Start.ToolUse.ToolUseID != "ws_123" {
			t.Fatalf("expected ToolUse.ToolUseID=ws_123, got %s", event.Start.ToolUse.ToolUseID)
		}
	})

	t.Run("call_id_takes_precedence_over_item_id", func(t *testing.T) {
		streamResp := &schemas.BifrostResponsesStreamResponse{
			Type: schemas.ResponsesStreamResponseTypeOutputItemAdded,
			Item: &schemas.ResponsesMessage{
				ID:   schemas.Ptr("ws_item"),
				Type: schemas.Ptr(schemas.ResponsesMessageTypeWebSearchCall),
				ResponsesToolMessage: &schemas.ResponsesToolMessage{
					CallID: schemas.Ptr("call_preferred"),
					Action: &schemas.ResponsesToolMessageActionStruct{
						ResponsesWebSearchToolCallAction: &schemas.ResponsesWebSearchToolCallAction{
							Type: "search",
						},
					},
				},
			},
		}
		event, err := ToBedrockConverseStreamResponse(streamResp)
		if err != nil {
			t.Fatalf("ToBedrockConverseStreamResponse failed: %v", err)
		}
		if event == nil || event.Start == nil || event.Start.ToolUse == nil {
			t.Fatalf("expected ToolUse start event, got %+v", event)
		}
		if event.Start.ToolUse.ToolUseID != "call_preferred" {
			t.Fatalf("expected CallID precedence (call_preferred), got %s", event.Start.ToolUse.ToolUseID)
		}
	})

	t.Run("missing_both_call_id_and_item_id_skips", func(t *testing.T) {
		streamResp := &schemas.BifrostResponsesStreamResponse{
			Type: schemas.ResponsesStreamResponseTypeOutputItemAdded,
			Item: &schemas.ResponsesMessage{
				Type:                 schemas.Ptr(schemas.ResponsesMessageTypeWebSearchCall),
				ResponsesToolMessage: &schemas.ResponsesToolMessage{},
			},
		}
		event, err := ToBedrockConverseStreamResponse(streamResp)
		if err != nil {
			t.Fatalf("ToBedrockConverseStreamResponse failed: %v", err)
		}
		if event != nil {
			t.Fatalf("expected nil event when both CallID and ID are nil, got %+v", event)
		}
	})
}

func TestToBedrockConverseStreamResponse_WebSearchCallBlockIndexNoCollision(t *testing.T) {
	t.Run("text_then_native_web_search_call", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

		textEv := convertNovaStreamChunk(t, ctx, &schemas.BifrostResponsesStreamResponse{
			Type:         schemas.ResponsesStreamResponseTypeOutputTextDelta,
			OutputIndex:  schemas.Ptr(0),
			ContentIndex: schemas.Ptr(0),
			ItemID:       schemas.Ptr("msg_1"),
			Delta:        schemas.Ptr("Searching..."),
		})
		if textEv == nil || textEv.ContentBlockIndex == nil || *textEv.ContentBlockIndex != 0 {
			t.Fatalf("expected text delta at block index 0, got %+v", textEv)
		}

		wsStart := convertNovaStreamChunk(t, ctx, &schemas.BifrostResponsesStreamResponse{
			Type:        schemas.ResponsesStreamResponseTypeOutputItemAdded,
			OutputIndex: schemas.Ptr(1),
			Item: &schemas.ResponsesMessage{
				ID:   schemas.Ptr("ws_123"),
				Type: schemas.Ptr(schemas.ResponsesMessageTypeWebSearchCall),
				ResponsesToolMessage: &schemas.ResponsesToolMessage{
					Action: &schemas.ResponsesToolMessageActionStruct{
						ResponsesWebSearchToolCallAction: &schemas.ResponsesWebSearchToolCallAction{
							Type: "search",
						},
					},
				},
			},
		})
		if wsStart == nil || wsStart.Start == nil || wsStart.Start.ToolUse == nil || wsStart.ContentBlockIndex == nil {
			t.Fatalf("expected toolUse start with ContentBlockIndex, got %+v", wsStart)
		}
		if *wsStart.ContentBlockIndex == *textEv.ContentBlockIndex {
			t.Fatalf("nova_grounding start collided with text block index %d", *textEv.ContentBlockIndex)
		}

		wsDone := convertNovaStreamChunk(t, ctx, &schemas.BifrostResponsesStreamResponse{
			Type:        schemas.ResponsesStreamResponseTypeOutputItemDone,
			OutputIndex: schemas.Ptr(1),
			Item: &schemas.ResponsesMessage{
				ID:   schemas.Ptr("ws_123"),
				Type: schemas.Ptr(schemas.ResponsesMessageTypeWebSearchCall),
				ResponsesToolMessage: &schemas.ResponsesToolMessage{
					Action: &schemas.ResponsesToolMessageActionStruct{
						ResponsesWebSearchToolCallAction: &schemas.ResponsesWebSearchToolCallAction{
							Query: schemas.Ptr("bifrost bedrock"),
						},
					},
				},
			},
		})
		if wsDone == nil || !wsDone.ContentBlockStop || wsDone.ContentBlockIndex == nil {
			t.Fatalf("expected contentBlockStop with ContentBlockIndex, got %+v", wsDone)
		}
		if *wsDone.ContentBlockIndex != *wsStart.ContentBlockIndex {
			t.Fatalf("nova_grounding stop index %d != start index %d", *wsDone.ContentBlockIndex, *wsStart.ContentBlockIndex)
		}
		if *wsDone.ContentBlockIndex == *textEv.ContentBlockIndex {
			t.Fatalf("nova_grounding stop collided with text block index %d", *textEv.ContentBlockIndex)
		}

		// Text block remains at index 0 on subsequent deltas and stop.
		textEv2 := convertNovaStreamChunk(t, ctx, &schemas.BifrostResponsesStreamResponse{
			Type:         schemas.ResponsesStreamResponseTypeOutputTextDelta,
			OutputIndex:  schemas.Ptr(0),
			ContentIndex: schemas.Ptr(0),
			ItemID:       schemas.Ptr("msg_1"),
			Delta:        schemas.Ptr(" done."),
		})
		if textEv2 == nil || textEv2.ContentBlockIndex == nil || *textEv2.ContentBlockIndex != 0 {
			t.Fatalf("expected subsequent text delta at block index 0, got %+v", textEv2)
		}
	})

	t.Run("native_web_search_call_then_text", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

		wsStart := convertNovaStreamChunk(t, ctx, &schemas.BifrostResponsesStreamResponse{
			Type:        schemas.ResponsesStreamResponseTypeOutputItemAdded,
			OutputIndex: schemas.Ptr(0),
			Item: &schemas.ResponsesMessage{
				ID:   schemas.Ptr("ws_first"),
				Type: schemas.Ptr(schemas.ResponsesMessageTypeWebSearchCall),
				ResponsesToolMessage: &schemas.ResponsesToolMessage{
					Action: &schemas.ResponsesToolMessageActionStruct{
						ResponsesWebSearchToolCallAction: &schemas.ResponsesWebSearchToolCallAction{
							Type: "search",
						},
					},
				},
			},
		})
		if wsStart == nil || wsStart.ContentBlockIndex == nil {
			t.Fatalf("expected toolUse start with ContentBlockIndex, got %+v", wsStart)
		}
		wsDone := convertNovaStreamChunk(t, ctx, &schemas.BifrostResponsesStreamResponse{
			Type:        schemas.ResponsesStreamResponseTypeOutputItemDone,
			OutputIndex: schemas.Ptr(0),
			Item: &schemas.ResponsesMessage{
				ID:   schemas.Ptr("ws_first"),
				Type: schemas.Ptr(schemas.ResponsesMessageTypeWebSearchCall),
			},
		})
		if wsDone == nil || !wsDone.ContentBlockStop || wsDone.ContentBlockIndex == nil || *wsDone.ContentBlockIndex != *wsStart.ContentBlockIndex {
			t.Fatalf("expected ContentBlockStop=true with index %d == start index %d, got %+v", *wsStart.ContentBlockIndex, *wsStart.ContentBlockIndex, wsDone)
		}

		textEv := convertNovaStreamChunk(t, ctx, &schemas.BifrostResponsesStreamResponse{
			Type:         schemas.ResponsesStreamResponseTypeOutputTextDelta,
			OutputIndex:  schemas.Ptr(1),
			ContentIndex: schemas.Ptr(0),
			ItemID:       schemas.Ptr("msg_after"),
			Delta:        schemas.Ptr("Answer"),
		})
		if textEv == nil || textEv.ContentBlockIndex == nil {
			t.Fatalf("expected text delta with ContentBlockIndex, got %+v", textEv)
		}
		if *textEv.ContentBlockIndex == *wsStart.ContentBlockIndex {
			t.Fatalf("text block collided with preceding web_search_call at index %d", *wsStart.ContentBlockIndex)
		}
	})

	t.Run("bedrock_content_block_index_override_wins", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

		wsStart := convertNovaStreamChunk(t, ctx, &schemas.BifrostResponsesStreamResponse{
			Type:                     schemas.ResponsesStreamResponseTypeOutputItemAdded,
			OutputIndex:              schemas.Ptr(0),
			ContentIndex:             schemas.Ptr(0),
			BedrockContentBlockIndex: schemas.Ptr(7),
			Item: &schemas.ResponsesMessage{
				ID:   schemas.Ptr("tu_bedrock"),
				Type: schemas.Ptr(schemas.ResponsesMessageTypeWebSearchCall),
				ResponsesToolMessage: &schemas.ResponsesToolMessage{
					CallID: schemas.Ptr("tu_bedrock"),
					Action: &schemas.ResponsesToolMessageActionStruct{
						ResponsesWebSearchToolCallAction: &schemas.ResponsesWebSearchToolCallAction{
							Type: "search",
						},
					},
				},
			},
		})
		if wsStart == nil || wsStart.ContentBlockIndex == nil || *wsStart.ContentBlockIndex != 7 {
			t.Fatalf("expected BedrockContentBlockIndex override 7 on start, got %+v", wsStart)
		}

		wsDone := convertNovaStreamChunk(t, ctx, &schemas.BifrostResponsesStreamResponse{
			Type:                     schemas.ResponsesStreamResponseTypeOutputItemDone,
			OutputIndex:              schemas.Ptr(0),
			ContentIndex:             schemas.Ptr(0),
			BedrockContentBlockIndex: schemas.Ptr(7),
			Item: &schemas.ResponsesMessage{
				ID:   schemas.Ptr("tu_bedrock"),
				Type: schemas.Ptr(schemas.ResponsesMessageTypeWebSearchCall),
				ResponsesToolMessage: &schemas.ResponsesToolMessage{
					CallID: schemas.Ptr("tu_bedrock"),
					Action: &schemas.ResponsesToolMessageActionStruct{
						ResponsesWebSearchToolCallAction: &schemas.ResponsesWebSearchToolCallAction{
							Type: "search",
						},
					},
				},
			},
		})
		if wsDone == nil || wsDone.ContentBlockIndex == nil || *wsDone.ContentBlockIndex != 7 {
			t.Fatalf("expected BedrockContentBlockIndex override 7 on stop, got %+v", wsDone)
		}
	})
}

func TestToBedrockConverseStreamResponse_WebSearchCallInputDelta(t *testing.T) {
	runOpenAIWebSearchLifecycle := func(t *testing.T, itemAdded, itemDone *schemas.ResponsesMessage) {
		t.Helper()
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

		startEv := convertNovaStreamChunk(t, ctx, &schemas.BifrostResponsesStreamResponse{
			Type:        schemas.ResponsesStreamResponseTypeOutputItemAdded,
			OutputIndex: schemas.Ptr(0),
			Item:        itemAdded,
		})
		if startEv != nil {
			t.Fatalf("expected nil on actionless OutputItemAdded (lazy open), got %+v", startEv)
		}

		completedEv := convertNovaStreamChunk(t, ctx, &schemas.BifrostResponsesStreamResponse{
			Type:        schemas.ResponsesStreamResponseTypeWebSearchCallCompleted,
			OutputIndex: schemas.Ptr(0),
			ItemID:      itemAdded.ID,
		})
		if completedEv != nil {
			t.Fatalf("expected nil for WebSearchCallCompleted, got %+v", completedEv)
		}

		doneEv := convertNovaStreamChunk(t, ctx, &schemas.BifrostResponsesStreamResponse{
			Type:        schemas.ResponsesStreamResponseTypeOutputItemDone,
			OutputIndex: schemas.Ptr(0),
			Item:        itemDone,
		})
		if doneEv == nil || doneEv.Start == nil || doneEv.Start.ToolUse == nil || doneEv.Delta == nil || doneEv.Delta.ToolUse == nil {
			t.Fatalf("expected lazy ToolUse start + input delta on OutputItemDone, got %+v", doneEv)
		}
		var gotInput map[string]string
		if err := json.Unmarshal([]byte(doneEv.Delta.ToolUse.Input), &gotInput); err != nil {
			t.Fatalf("expected valid JSON toolUse.input, got %q: %v", doneEv.Delta.ToolUse.Input, err)
		}
		if gotInput["query"] != "bifrost gateway" {
			t.Fatalf("expected query %q, got %+v", "bifrost gateway", gotInput)
		}
		if !doneEv.ContentBlockStop {
			t.Fatalf("expected ContentBlockStop=true on OutputItemDone")
		}

		encoded := doneEv.ToEncodedEvents()
		if len(encoded) != 3 || encoded[0].EventType != "contentBlockStart" || encoded[1].EventType != "contentBlockDelta" || encoded[2].EventType != "contentBlockStop" {
			t.Fatalf("expected [contentBlockStart, contentBlockDelta, contentBlockStop], got %+v", encoded)
		}
	}

	t.Run("native_openai_id_without_call_id", func(t *testing.T) {
		runOpenAIWebSearchLifecycle(t,
			&schemas.ResponsesMessage{
				ID:   schemas.Ptr("ws_nocal"),
				Type: schemas.Ptr(schemas.ResponsesMessageTypeWebSearchCall),
			},
			&schemas.ResponsesMessage{
				ID:   schemas.Ptr("ws_nocal"),
				Type: schemas.Ptr(schemas.ResponsesMessageTypeWebSearchCall),
				ResponsesToolMessage: &schemas.ResponsesToolMessage{
					Action: &schemas.ResponsesToolMessageActionStruct{
						ResponsesWebSearchToolCallAction: &schemas.ResponsesWebSearchToolCallAction{
							Type:  "search",
							Query: schemas.Ptr("bifrost gateway"),
						},
					},
				},
			},
		)
	})

	t.Run("call_id_branch", func(t *testing.T) {
		runOpenAIWebSearchLifecycle(t,
			&schemas.ResponsesMessage{
				ID:   schemas.Ptr("ws_withcal"),
				Type: schemas.Ptr(schemas.ResponsesMessageTypeWebSearchCall),
				ResponsesToolMessage: &schemas.ResponsesToolMessage{
					CallID: schemas.Ptr("call_ws_1"),
				},
			},
			&schemas.ResponsesMessage{
				ID:   schemas.Ptr("ws_withcal"),
				Type: schemas.Ptr(schemas.ResponsesMessageTypeWebSearchCall),
				ResponsesToolMessage: &schemas.ResponsesToolMessage{
					CallID: schemas.Ptr("call_ws_1"),
					Action: &schemas.ResponsesToolMessageActionStruct{
						ResponsesWebSearchToolCallAction: &schemas.ResponsesWebSearchToolCallAction{
							Type:  "search",
							Query: schemas.Ptr("bifrost gateway"),
						},
					},
				},
			},
		)
	})

	t.Run("native_bedrock_argument_delta_no_duplicate", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

		_ = convertNovaStreamChunk(t, ctx, &schemas.BifrostResponsesStreamResponse{
			Type:                     schemas.ResponsesStreamResponseTypeOutputItemAdded,
			OutputIndex:              schemas.Ptr(0),
			ContentIndex:             schemas.Ptr(0),
			BedrockContentBlockIndex: schemas.Ptr(1),
			Item: &schemas.ResponsesMessage{
				ID:   schemas.Ptr("tu_nova"),
				Type: schemas.Ptr(schemas.ResponsesMessageTypeWebSearchCall),
				ResponsesToolMessage: &schemas.ResponsesToolMessage{
					CallID: schemas.Ptr("tu_nova"),
					Action: &schemas.ResponsesToolMessageActionStruct{
						ResponsesWebSearchToolCallAction: &schemas.ResponsesWebSearchToolCallAction{
							Type: "search",
						},
					},
				},
			},
		})

		deltaEv := convertNovaStreamChunk(t, ctx, &schemas.BifrostResponsesStreamResponse{
			Type:                     schemas.ResponsesStreamResponseTypeFunctionCallArgumentsDelta,
			OutputIndex:              schemas.Ptr(0),
			ContentIndex:             schemas.Ptr(0),
			BedrockContentBlockIndex: schemas.Ptr(1),
			ItemID:                   schemas.Ptr("tu_nova"),
			Delta:                    schemas.Ptr(`{"query":"bifrost gateway"}`),
		})
		if deltaEv == nil || deltaEv.Delta == nil || deltaEv.Delta.ToolUse == nil {
			t.Fatalf("expected ToolUse input delta from FunctionCallArgumentsDelta, got %+v", deltaEv)
		}

		doneEv := convertNovaStreamChunk(t, ctx, &schemas.BifrostResponsesStreamResponse{
			Type:                     schemas.ResponsesStreamResponseTypeOutputItemDone,
			OutputIndex:              schemas.Ptr(0),
			ContentIndex:             schemas.Ptr(0),
			BedrockContentBlockIndex: schemas.Ptr(1),
			ItemID:                   schemas.Ptr("tu_nova"),
			Item: &schemas.ResponsesMessage{
				ID:   schemas.Ptr("tu_nova"),
				Type: schemas.Ptr(schemas.ResponsesMessageTypeWebSearchCall),
				ResponsesToolMessage: &schemas.ResponsesToolMessage{
					CallID: schemas.Ptr("tu_nova"),
					Action: &schemas.ResponsesToolMessageActionStruct{
						ResponsesWebSearchToolCallAction: &schemas.ResponsesWebSearchToolCallAction{
							Type:  "search",
							Query: schemas.Ptr("bifrost gateway"),
						},
					},
				},
			},
		})
		if doneEv == nil || !doneEv.ContentBlockStop {
			t.Fatalf("expected ContentBlockStop=true, got %+v", doneEv)
		}
		if doneEv.Delta != nil {
			t.Fatalf("expected no duplicate delta on OutputItemDone for native Bedrock stream, got %+v", doneEv.Delta)
		}
	})
}

func TestToBedrockConverseStreamResponse_AnthropicWebSearchContentIndexShift(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

	wsStart := convertNovaStreamChunk(t, ctx, &schemas.BifrostResponsesStreamResponse{
		Type:         schemas.ResponsesStreamResponseTypeOutputItemAdded,
		OutputIndex:  schemas.Ptr(0),
		ContentIndex: schemas.Ptr(0),
		Item: &schemas.ResponsesMessage{
			ID:   schemas.Ptr("srvtoolu_01Shift"),
			Type: schemas.Ptr(schemas.ResponsesMessageTypeWebSearchCall),
			ResponsesToolMessage: &schemas.ResponsesToolMessage{
				CallID: schemas.Ptr("srvtoolu_01Shift"),
				Action: &schemas.ResponsesToolMessageActionStruct{
					ResponsesWebSearchToolCallAction: &schemas.ResponsesWebSearchToolCallAction{
						Type: "search",
					},
				},
			},
		},
	})
	if wsStart == nil || wsStart.ContentBlockIndex == nil || wsStart.Start == nil || wsStart.Start.ToolUse == nil {
		t.Fatalf("expected toolUse start event, got %+v", wsStart)
	}

	wsDone := convertNovaStreamChunk(t, ctx, &schemas.BifrostResponsesStreamResponse{
		Type:         schemas.ResponsesStreamResponseTypeOutputItemDone,
		OutputIndex:  schemas.Ptr(0),
		ContentIndex: schemas.Ptr(1),
		ItemID:       schemas.Ptr("srvtoolu_01Shift"),
		Item: &schemas.ResponsesMessage{
			ID:   schemas.Ptr("srvtoolu_01Shift"),
			Type: schemas.Ptr(schemas.ResponsesMessageTypeWebSearchCall),
			ResponsesToolMessage: &schemas.ResponsesToolMessage{
				CallID: schemas.Ptr("srvtoolu_01Shift"),
				Action: &schemas.ResponsesToolMessageActionStruct{
					ResponsesWebSearchToolCallAction: &schemas.ResponsesWebSearchToolCallAction{
						Type:  "search",
						Query: schemas.Ptr("anthropic content index shift"),
					},
				},
			},
		},
	})
	if wsDone == nil || wsDone.ContentBlockIndex == nil {
		t.Fatalf("expected done event with ContentBlockIndex, got %+v", wsDone)
	}
	if *wsDone.ContentBlockIndex != *wsStart.ContentBlockIndex {
		t.Fatalf("expected done index %d == start index %d, got %d", *wsDone.ContentBlockIndex, *wsStart.ContentBlockIndex, *wsDone.ContentBlockIndex)
	}
	if !wsDone.ContentBlockStop {
		t.Fatalf("expected ContentBlockStop=true on OutputItemDone, got %+v", wsDone)
	}
	if wsDone.Delta == nil || wsDone.Delta.ToolUse == nil {
		t.Fatalf("expected ToolUse query delta on OutputItemDone, got %+v", wsDone)
	}
}

func TestToBedrockConverseStreamResponse_NativeBedrockIndex0NoDuplicateDelta(t *testing.T) {
	newFixture := func() []*schemas.BifrostResponsesStreamResponse {
		return []*schemas.BifrostResponsesStreamResponse{
			{
				Type:                     schemas.ResponsesStreamResponseTypeOutputItemAdded,
				OutputIndex:              schemas.Ptr(0),
				ContentIndex:             schemas.Ptr(0),
				BedrockContentBlockIndex: schemas.Ptr(0),
				Item: &schemas.ResponsesMessage{
					ID:   schemas.Ptr("tu_idx0"),
					Type: schemas.Ptr(schemas.ResponsesMessageTypeWebSearchCall),
					ResponsesToolMessage: &schemas.ResponsesToolMessage{
						CallID: schemas.Ptr("tu_idx0"),
						Action: &schemas.ResponsesToolMessageActionStruct{
							ResponsesWebSearchToolCallAction: &schemas.ResponsesWebSearchToolCallAction{
								Type: "search",
							},
						},
					},
				},
			},
			{
				Type:                     schemas.ResponsesStreamResponseTypeFunctionCallArgumentsDelta,
				OutputIndex:              schemas.Ptr(0),
				ContentIndex:             schemas.Ptr(0),
				BedrockContentBlockIndex: schemas.Ptr(0),
				ItemID:                   schemas.Ptr("tu_idx0"),
				Delta:                    schemas.Ptr(`{"query":"native index zero"}`),
			},
			{
				Type:                     schemas.ResponsesStreamResponseTypeOutputItemDone,
				OutputIndex:              schemas.Ptr(0),
				ContentIndex:             schemas.Ptr(0),
				BedrockContentBlockIndex: schemas.Ptr(0),
				ItemID:                   schemas.Ptr("tu_idx0"),
				Item: &schemas.ResponsesMessage{
					ID:   schemas.Ptr("tu_idx0"),
					Type: schemas.Ptr(schemas.ResponsesMessageTypeWebSearchCall),
					ResponsesToolMessage: &schemas.ResponsesToolMessage{
						CallID: schemas.Ptr("tu_idx0"),
						Action: &schemas.ResponsesToolMessageActionStruct{
							ResponsesWebSearchToolCallAction: &schemas.ResponsesWebSearchToolCallAction{
								Type:  "search",
								Query: schemas.Ptr("native index zero"),
							},
						},
					},
				},
			},
		}
	}

	assertOrderedStream := func(t *testing.T, outs []*BedrockStreamEvent) {
		t.Helper()
		var startCount, deltaCount, stopCount int
		var step int
		for _, out := range outs {
			if out == nil {
				continue
			}
			if out.Start != nil {
				startCount++
				if step != 0 {
					t.Fatalf("unexpected start at step %d", step)
				}
				if out.ContentBlockIndex == nil || *out.ContentBlockIndex != 0 {
					t.Fatalf("expected start at index 0, got %v", out.ContentBlockIndex)
				}
				if out.Start.ToolUse == nil || out.Start.ToolUse.Name != string(BedrockSystemToolNovaGrounding) {
					t.Fatalf("expected nova_grounding toolUse start, got %+v", out.Start)
				}
				step = 1
			}
			if out.Delta != nil && out.Delta.ToolUse != nil {
				deltaCount++
				if step != 1 {
					t.Fatalf("unexpected delta at step %d (must follow start before stop)", step)
				}
				if out.ContentBlockIndex == nil || *out.ContentBlockIndex != 0 {
					t.Fatalf("expected delta at index 0, got %v", out.ContentBlockIndex)
				}
				if out.Delta.ToolUse.Input != `{"query":"native index zero"}` {
					t.Fatalf("unexpected delta input %q", out.Delta.ToolUse.Input)
				}
				step = 2
			}
			if out.ContentBlockStop {
				stopCount++
				if step != 2 {
					t.Fatalf("unexpected stop at step %d (must follow delta)", step)
				}
				if out.ContentBlockIndex == nil || *out.ContentBlockIndex != 0 {
					t.Fatalf("expected stop at index 0, got %v", out.ContentBlockIndex)
				}
				step = 3
			}
		}
		if startCount != 1 || deltaCount != 1 || stopCount != 1 {
			t.Fatalf("expected 1 start, 1 delta, 1 stop; got start=%d delta=%d stop=%d", startCount, deltaCount, stopCount)
		}
	}

	t.Run("context_free", func(t *testing.T) {
		recState := NewBedrockResponsesStreamState()
		events := newFixture()
		recordBedrockOutputItems(recState, events)

		var outs []*BedrockStreamEvent
		for i, ev := range events {
			out, err := ToBedrockConverseStreamResponse(ev)
			if err != nil {
				t.Fatalf("event %d conversion failed: %v", i, err)
			}
			outs = append(outs, out)
		}
		assertOrderedStream(t, outs)
	})

	t.Run("context_aware", func(t *testing.T) {
		recState := NewBedrockResponsesStreamState()
		events := newFixture()
		recordBedrockOutputItems(recState, events)

		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		defer ReleaseBedrockConverseStreamState(ctx)
		var outs []*BedrockStreamEvent
		for i, ev := range events {
			out, err := ToBedrockConverseStreamResponseWithContext(ctx, ev)
			if err != nil {
				t.Fatalf("event %d conversion failed: %v", i, err)
			}
			outs = append(outs, out)
		}
		assertOrderedStream(t, outs)
	})
}

func TestToBedrockConverseStreamResponse_WebSearchOpenPageNoBlockOpened(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	openPageAction := &schemas.ResponsesToolMessageActionStruct{
		ResponsesWebSearchToolCallAction: &schemas.ResponsesWebSearchToolCallAction{
			Type: "open_page",
			URL:  schemas.Ptr("https://example.com"),
		},
	}

	startEv, err := ToBedrockConverseStreamResponseWithContext(ctx, &schemas.BifrostResponsesStreamResponse{
		Type:        schemas.ResponsesStreamResponseTypeOutputItemAdded,
		OutputIndex: schemas.Ptr(0),
		Item: &schemas.ResponsesMessage{
			ID:   schemas.Ptr("ws_open_page"),
			Type: schemas.Ptr(schemas.ResponsesMessageTypeWebSearchCall),
			ResponsesToolMessage: &schemas.ResponsesToolMessage{
				Action: openPageAction,
			},
		},
	})
	if err != nil {
		t.Fatalf("unexpected error on OutputItemAdded: %v", err)
	}
	if startEv != nil && startEv.Start != nil {
		t.Fatalf("expected no tool-use block opened for open_page without query, got %+v", startEv)
	}

	doneEv, err := ToBedrockConverseStreamResponseWithContext(ctx, &schemas.BifrostResponsesStreamResponse{
		Type:        schemas.ResponsesStreamResponseTypeOutputItemDone,
		OutputIndex: schemas.Ptr(0),
		Item: &schemas.ResponsesMessage{
			ID:   schemas.Ptr("ws_open_page"),
			Type: schemas.Ptr(schemas.ResponsesMessageTypeWebSearchCall),
			ResponsesToolMessage: &schemas.ResponsesToolMessage{
				Action: openPageAction,
			},
		},
	})
	if err != nil {
		t.Fatalf("unexpected error on OutputItemDone: %v", err)
	}
	if doneEv != nil && doneEv.ContentBlockStop {
		t.Fatalf("expected no contentBlockStop for unopened open_page block, got %+v", doneEv)
	}
}

func TestToBedrockConverseStreamResponse_StreamStateReleasedByRequestID(t *testing.T) {
	t.Run("released_on_completed", func(t *testing.T) {
		reqID := "req-converse-completed-" + t.Name()
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		ctx.SetValue(schemas.BifrostContextKeyRequestID, reqID)

		_ = convertNovaStreamChunk(t, ctx, &schemas.BifrostResponsesStreamResponse{
			Type:         schemas.ResponsesStreamResponseTypeOutputTextDelta,
			OutputIndex:  schemas.Ptr(0),
			ContentIndex: schemas.Ptr(0),
			ItemID:       schemas.Ptr("msg_1"),
			Delta:        schemas.Ptr("hi"),
		})
		if _, ok := bedrockConverseStreamStates.Load(reqID); !ok {
			t.Fatalf("expected stream state registered under RequestID %q", reqID)
		}

		_ = convertNovaStreamChunk(t, ctx, &schemas.BifrostResponsesStreamResponse{
			Type: schemas.ResponsesStreamResponseTypeCompleted,
		})
		if _, ok := bedrockConverseStreamStates.Load(reqID); ok {
			t.Fatalf("expected stream state removed on Completed for RequestID %q", reqID)
		}
	})

	t.Run("released_on_explicit_cleanup", func(t *testing.T) {
		reqID := "req-converse-cleanup-" + t.Name()
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		ctx.SetValue(schemas.BifrostContextKeyRequestID, reqID)

		_ = convertNovaStreamChunk(t, ctx, &schemas.BifrostResponsesStreamResponse{
			Type:         schemas.ResponsesStreamResponseTypeOutputTextDelta,
			OutputIndex:  schemas.Ptr(0),
			ContentIndex: schemas.Ptr(0),
			ItemID:       schemas.Ptr("msg_2"),
			Delta:        schemas.Ptr("hi"),
		})
		if _, ok := bedrockConverseStreamStates.Load(reqID); !ok {
			t.Fatalf("expected stream state registered under RequestID %q", reqID)
		}

		ReleaseBedrockConverseStreamState(ctx)
		if _, ok := bedrockConverseStreamStates.Load(reqID); ok {
			t.Fatalf("expected stream state removed by ReleaseBedrockConverseStreamState for RequestID %q", reqID)
		}
	})
}

func TestToBedrockConverseStreamResponse_WebSearchLazyOpen(t *testing.T) {
	t.Run("added_without_action_then_open_page_done", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		defer ReleaseBedrockConverseStreamState(ctx)

		startEv, err := ToBedrockConverseStreamResponseWithContext(ctx, &schemas.BifrostResponsesStreamResponse{
			Type:        schemas.ResponsesStreamResponseTypeOutputItemAdded,
			OutputIndex: schemas.Ptr(0),
			Item: &schemas.ResponsesMessage{
				ID:   schemas.Ptr("ws_lazy_open_page"),
				Type: schemas.Ptr(schemas.ResponsesMessageTypeWebSearchCall),
			},
		})
		if err != nil {
			t.Fatalf("unexpected error on OutputItemAdded: %v", err)
		}
		if startEv != nil {
			t.Fatalf("expected nil event when action is absent at OutputItemAdded, got %+v", startEv)
		}

		doneEv, err := ToBedrockConverseStreamResponseWithContext(ctx, &schemas.BifrostResponsesStreamResponse{
			Type:        schemas.ResponsesStreamResponseTypeOutputItemDone,
			OutputIndex: schemas.Ptr(0),
			Item: &schemas.ResponsesMessage{
				ID:   schemas.Ptr("ws_lazy_open_page"),
				Type: schemas.Ptr(schemas.ResponsesMessageTypeWebSearchCall),
				ResponsesToolMessage: &schemas.ResponsesToolMessage{
					Action: &schemas.ResponsesToolMessageActionStruct{
						ResponsesWebSearchToolCallAction: &schemas.ResponsesWebSearchToolCallAction{
							Type: "open_page",
							URL:  schemas.Ptr("https://example.com"),
						},
					},
				},
			},
		})
		if err != nil {
			t.Fatalf("unexpected error on OutputItemDone: %v", err)
		}
		if doneEv != nil {
			t.Fatalf("expected nil event for open_page done after actionless added, got %+v", doneEv)
		}
	})

	t.Run("added_without_action_then_search_done_with_query", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		defer ReleaseBedrockConverseStreamState(ctx)

		startEv, err := ToBedrockConverseStreamResponseWithContext(ctx, &schemas.BifrostResponsesStreamResponse{
			Type:        schemas.ResponsesStreamResponseTypeOutputItemAdded,
			OutputIndex: schemas.Ptr(0),
			Item: &schemas.ResponsesMessage{
				ID:   schemas.Ptr("ws_lazy_search"),
				Type: schemas.Ptr(schemas.ResponsesMessageTypeWebSearchCall),
			},
		})
		if err != nil {
			t.Fatalf("unexpected error on OutputItemAdded: %v", err)
		}
		if startEv != nil {
			t.Fatalf("expected nil event when action is absent at OutputItemAdded, got %+v", startEv)
		}

		doneEv, err := ToBedrockConverseStreamResponseWithContext(ctx, &schemas.BifrostResponsesStreamResponse{
			Type:        schemas.ResponsesStreamResponseTypeOutputItemDone,
			OutputIndex: schemas.Ptr(0),
			Item: &schemas.ResponsesMessage{
				ID:   schemas.Ptr("ws_lazy_search"),
				Type: schemas.Ptr(schemas.ResponsesMessageTypeWebSearchCall),
				ResponsesToolMessage: &schemas.ResponsesToolMessage{
					Action: &schemas.ResponsesToolMessageActionStruct{
						ResponsesWebSearchToolCallAction: &schemas.ResponsesWebSearchToolCallAction{
							Type:  "search",
							Query: schemas.Ptr("latest news"),
						},
					},
				},
			},
		})
		if err != nil {
			t.Fatalf("unexpected error on OutputItemDone: %v", err)
		}
		if doneEv == nil {
			t.Fatalf("expected non-nil done event")
		}
		encoded := doneEv.ToEncodedEvents()
		if len(encoded) != 3 ||
			encoded[0].EventType != "contentBlockStart" ||
			encoded[1].EventType != "contentBlockDelta" ||
			encoded[2].EventType != "contentBlockStop" {
			t.Fatalf("expected [contentBlockStart, contentBlockDelta, contentBlockStop], got %+v", encoded)
		}
		if doneEv.Delta == nil || doneEv.Delta.ToolUse == nil || doneEv.Delta.ToolUse.Input != `{"query":"latest news"}` {
			t.Fatalf("unexpected delta %+v", doneEv.Delta)
		}
	})
}

func TestFinalizeBedrockStream_ReasoningAtNativeIndex1TargetsIndex1(t *testing.T) {
	state := NewBedrockResponsesStreamState()
	seq := 0
	var allResponses []*schemas.BifrostResponsesStreamResponse

	role := "assistant"
	resps, bErr, _ := (&BedrockStreamEvent{Role: &role}).ToBifrostResponsesStream(seq, state)
	if bErr != nil {
		t.Fatalf("unexpected error: %v", bErr)
	}
	allResponses = append(allResponses, resps...)
	seq += len(resps)

	// Text block at native index 0
	resps, bErr, _ = (&BedrockStreamEvent{
		ContentBlockIndex: schemas.Ptr(0),
		Delta:             &BedrockContentBlockDelta{Text: schemas.Ptr("hello")},
	}).ToBifrostResponsesStream(seq, state)
	if bErr != nil {
		t.Fatalf("unexpected error: %v", bErr)
	}
	allResponses = append(allResponses, resps...)
	seq += len(resps)

	resps, bErr, _ = (&BedrockStreamEvent{
		ContentBlockIndex: schemas.Ptr(0),
		ContentBlockStop:  true,
	}).ToBifrostResponsesStream(seq, state)
	if bErr != nil {
		t.Fatalf("unexpected error: %v", bErr)
	}
	allResponses = append(allResponses, resps...)
	seq += len(resps)

	// Reasoning block at native index 1
	resps, bErr, _ = (&BedrockStreamEvent{
		ContentBlockIndex: schemas.Ptr(1),
		Delta: &BedrockContentBlockDelta{
			ReasoningContent: &BedrockReasoningContentText{Text: schemas.Ptr("thinking")},
		},
	}).ToBifrostResponsesStream(seq, state)
	if bErr != nil {
		t.Fatalf("unexpected error: %v", bErr)
	}
	allResponses = append(allResponses, resps...)
	seq += len(resps)

	finalized := FinalizeBedrockStream(state, seq, &schemas.ResponsesResponseUsage{}, nil)
	allResponses = append(allResponses, finalized...)

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	defer ReleaseBedrockConverseStreamState(ctx)

	var reasoningStopIdx *int
	for _, r := range allResponses {
		ev, err := ToBedrockConverseStreamResponseWithContext(ctx, r)
		if err != nil {
			t.Fatalf("conversion error: %v", err)
		}
		if r.Type == schemas.ResponsesStreamResponseTypeOutputItemDone &&
			r.Item != nil && r.Item.Type != nil &&
			*r.Item.Type == schemas.ResponsesMessageTypeReasoning &&
			ev != nil && ev.ContentBlockStop {
			reasoningStopIdx = ev.ContentBlockIndex
		}
	}
	if reasoningStopIdx == nil || *reasoningStopIdx != 1 {
		t.Fatalf("expected reasoning contentBlockStop at native index 1, got %v", reasoningStopIdx)
	}
}

func TestToBedrockConverseStreamResponse_CancelledOwnerRemovesStateWithoutLaterStream(t *testing.T) {
	reqID := "req-converse-cancel-" + t.Name()
	baseCtx, cancel := context.WithCancel(context.Background())
	ctx := schemas.NewBifrostContext(baseCtx, schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyRequestID, reqID)

	_ = convertNovaStreamChunk(t, ctx, &schemas.BifrostResponsesStreamResponse{
		Type: schemas.ResponsesStreamResponseTypeCreated,
	})
	if _, ok := bedrockConverseStreamStates.Load(reqID); !ok {
		t.Fatalf("expected stream state registered under %q", reqID)
	}

	cancel()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if _, ok := bedrockConverseStreamStates.Load(reqID); !ok {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("expected stream state for %q to be removed on owner cancel without creating a later stream", reqID)
}

func TestBedrockConverseStreamState_CompareAndDeletePreservesReplacement(t *testing.T) {
	t.Run("sweep_preserves_replacement", func(t *testing.T) {
		reqID := "req-sweep-replace-" + t.Name()
		base1, cancel1 := context.WithCancel(context.Background())
		ctx1 := schemas.NewBifrostContext(base1, schemas.NoDeadline)
		ctx1.SetValue(schemas.BifrostContextKeyRequestID, reqID)
		state1 := getOrCreateBedrockConverseStreamState(ctx1)
		cancel1()

		ctx2 := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		ctx2.SetValue(schemas.BifrostContextKeyRequestID, reqID)
		state2 := &bedrockConverseStreamState{
			owner:                 ctx2.Root(),
			blockIndices:          make(map[string]int),
			webSearchStartIndices: make(map[string]int),
			sawToolInputDelta:     make(map[int]bool),
		}
		bedrockConverseStreamStates.Store(reqID, state2)
		defer bedrockConverseStreamStates.CompareAndDelete(reqID, state2)

		// Even if state1 was inspected before replacement, CompareAndDelete(reqID, state1) must not remove state2.
		bedrockConverseStreamLastSweep.Store(0)
		sweepFinishedBedrockConverseStreamStates()

		got, ok := bedrockConverseStreamStates.Load(reqID)
		if !ok || got != state2 {
			t.Fatalf("expected replacement state2 to remain intact after sweep, got ok=%v state=%p", ok, got)
		}
		_ = state1
	})

	t.Run("explicit_release_preserves_replacement", func(t *testing.T) {
		reqID := "req-release-replace-" + t.Name()
		ctx1 := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		ctx1.SetValue(schemas.BifrostContextKeyRequestID, reqID)
		_ = getOrCreateBedrockConverseStreamState(ctx1)

		ctx2 := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		ctx2.SetValue(schemas.BifrostContextKeyRequestID, reqID)
		state2 := &bedrockConverseStreamState{
			owner:                 ctx2.Root(),
			blockIndices:          make(map[string]int),
			webSearchStartIndices: make(map[string]int),
			sawToolInputDelta:     make(map[int]bool),
		}
		bedrockConverseStreamStates.Store(reqID, state2)
		defer bedrockConverseStreamStates.CompareAndDelete(reqID, state2)

		ReleaseBedrockConverseStreamState(ctx1)
		got, ok := bedrockConverseStreamStates.Load(reqID)
		if !ok || got != state2 {
			t.Fatalf("expected replacement state2 to remain intact after old ctx release, got ok=%v state=%p", ok, got)
		}
	})
}

func TestToBedrockResponsesRequest_WebSearchCallReplay(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

	t.Run("open_page_with_id_and_no_call_id_skipped", func(t *testing.T) {
		req := &schemas.BifrostResponsesRequest{
			Model: "amazon.nova-pro-v1:0",
			Input: []schemas.ResponsesMessage{
				{
					Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
					Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hi")},
				},
				{
					ID:   schemas.Ptr("ws_open_1"),
					Type: schemas.Ptr(schemas.ResponsesMessageTypeWebSearchCall),
					ResponsesToolMessage: &schemas.ResponsesToolMessage{
						Action: &schemas.ResponsesToolMessageActionStruct{
							ResponsesWebSearchToolCallAction: &schemas.ResponsesWebSearchToolCallAction{
								Type: "open_page",
								URL:  schemas.Ptr("https://example.com"),
							},
						},
					},
				},
			},
		}
		bedrockReq, err := ToBedrockResponsesRequest(ctx, req)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		for _, msg := range bedrockReq.Messages {
			for _, block := range msg.Content {
				if block.ToolUse != nil && block.ToolUse.Name == string(BedrockSystemToolNovaGrounding) {
					t.Fatalf("expected no nova_grounding toolUse for open_page replay, got %+v", block.ToolUse)
				}
			}
		}
	})

	t.Run("search_with_id_and_no_call_id_emits", func(t *testing.T) {
		req := &schemas.BifrostResponsesRequest{
			Model: "amazon.nova-pro-v1:0",
			Input: []schemas.ResponsesMessage{
				{
					Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
					Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hi")},
				},
				{
					ID:   schemas.Ptr("ws_search_1"),
					Type: schemas.Ptr(schemas.ResponsesMessageTypeWebSearchCall),
					ResponsesToolMessage: &schemas.ResponsesToolMessage{
						Action: &schemas.ResponsesToolMessageActionStruct{
							ResponsesWebSearchToolCallAction: &schemas.ResponsesWebSearchToolCallAction{
								Type:  "search",
								Query: schemas.Ptr("weather"),
							},
						},
					},
				},
			},
		}
		bedrockReq, err := ToBedrockResponsesRequest(ctx, req)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		found := false
		for _, msg := range bedrockReq.Messages {
			for _, block := range msg.Content {
				if block.ToolUse != nil && block.ToolUse.Name == string(BedrockSystemToolNovaGrounding) {
					found = true
				}
			}
		}
		if !found {
			t.Fatalf("expected nova_grounding toolUse for query-bearing search replay")
		}
	})
}

func convertNovaStreamChunk(t *testing.T, ctx *schemas.BifrostContext, resp *schemas.BifrostResponsesStreamResponse) *BedrockStreamEvent {
	t.Helper()
	resp.Response = &schemas.BifrostResponsesResponse{Model: "amazon.nova-pro-v1:0"}
	_, out, err := ToBedrockInvokeMessagesStreamResponse(ctx, resp)
	if err != nil {
		t.Fatalf("ToBedrockInvokeMessagesStreamResponse failed: %v", err)
	}
	if out == nil {
		return nil
	}
	ev, ok := out.(*BedrockStreamEvent)
	if !ok {
		t.Fatalf("expected *BedrockStreamEvent, got %T", out)
	}
	return ev
}

func TestToBedrockConverseStreamResponse_ContextFreeNativeNovaGroundingStop(t *testing.T) {
	t.Run("queryless_native_nova_grounding_emits_stop", func(t *testing.T) {
		wsType := schemas.ResponsesMessageTypeWebSearchCall
		startEv, err := ToBedrockConverseStreamResponse(&schemas.BifrostResponsesStreamResponse{
			Type:                     schemas.ResponsesStreamResponseTypeOutputItemAdded,
			OutputIndex:              schemas.Ptr(0),
			ContentIndex:             schemas.Ptr(1),
			BedrockContentBlockIndex: schemas.Ptr(1),
			ItemID:                   schemas.Ptr("tooluse_native_1"),
			Item: &schemas.ResponsesMessage{
				ID:   schemas.Ptr("tooluse_native_1"),
				Type: &wsType,
				ResponsesToolMessage: &schemas.ResponsesToolMessage{
					CallID: schemas.Ptr("tooluse_native_1"),
					Action: &schemas.ResponsesToolMessageActionStruct{
						ResponsesWebSearchToolCallAction: &schemas.ResponsesWebSearchToolCallAction{
							Type: "search",
						},
					},
				},
			},
		})
		if err != nil {
			t.Fatalf("OutputItemAdded failed: %v", err)
		}
		if startEv == nil || startEv.Start == nil || startEv.Start.ToolUse == nil {
			t.Fatalf("expected contentBlockStart for native nova_grounding, got %+v", startEv)
		}
		if startEv.ContentBlockIndex == nil || *startEv.ContentBlockIndex != 1 {
			t.Fatalf("expected start ContentBlockIndex=1, got %v", startEv.ContentBlockIndex)
		}

		doneEvents := emitNovaGroundingDoneEvents(0, 1, "tooluse_native_1", nil, "", 2)
		var doneEv *BedrockStreamEvent
		for _, ev := range doneEvents {
			out, err := ToBedrockConverseStreamResponse(ev)
			if err != nil {
				t.Fatalf("ToBedrockConverseStreamResponse(%s) failed: %v", ev.Type, err)
			}
			if ev.Type == schemas.ResponsesStreamResponseTypeOutputItemDone {
				doneEv = out
			}
		}
		if doneEv == nil || !doneEv.ContentBlockStop {
			t.Fatalf("expected contentBlockStop for context-free native nova_grounding, got %+v", doneEv)
		}
		if doneEv.ContentBlockIndex == nil || *doneEv.ContentBlockIndex != 1 {
			t.Fatalf("expected stop ContentBlockIndex=1, got %v", doneEv.ContentBlockIndex)
		}
	})

	t.Run("context_free_queryless_open_page_remains_omitted", func(t *testing.T) {
		openPageAction := &schemas.ResponsesToolMessageActionStruct{
			ResponsesWebSearchToolCallAction: &schemas.ResponsesWebSearchToolCallAction{
				Type: "open_page",
				URL:  schemas.Ptr("https://example.com"),
			},
		}
		startEv, err := ToBedrockConverseStreamResponse(&schemas.BifrostResponsesStreamResponse{
			Type:        schemas.ResponsesStreamResponseTypeOutputItemAdded,
			OutputIndex: schemas.Ptr(0),
			Item: &schemas.ResponsesMessage{
				ID:   schemas.Ptr("ws_open_page_nil_ctx"),
				Type: schemas.Ptr(schemas.ResponsesMessageTypeWebSearchCall),
				ResponsesToolMessage: &schemas.ResponsesToolMessage{
					Action: openPageAction,
				},
			},
		})
		if err != nil {
			t.Fatalf("OutputItemAdded failed: %v", err)
		}
		if startEv != nil && startEv.Start != nil {
			t.Fatalf("expected no start for queryless open_page, got %+v", startEv)
		}

		doneEv, err := ToBedrockConverseStreamResponse(&schemas.BifrostResponsesStreamResponse{
			Type:        schemas.ResponsesStreamResponseTypeOutputItemDone,
			OutputIndex: schemas.Ptr(0),
			Item: &schemas.ResponsesMessage{
				ID:   schemas.Ptr("ws_open_page_nil_ctx"),
				Type: schemas.Ptr(schemas.ResponsesMessageTypeWebSearchCall),
				ResponsesToolMessage: &schemas.ResponsesToolMessage{
					Action: openPageAction,
				},
			},
		})
		if err != nil {
			t.Fatalf("OutputItemDone failed: %v", err)
		}
		if doneEv != nil && doneEv.ContentBlockStop {
			t.Fatalf("expected no contentBlockStop for queryless open_page, got %+v", doneEv)
		}
	})
}

func TestBedrockConverseStreamState_ConcurrentCreateCancelRelease(t *testing.T) {
	const workers = 16
	const iterations = 100
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				baseCtx, cancel := context.WithCancel(context.Background())
				ctx := schemas.NewBifrostContext(baseCtx, schemas.NoDeadline)
				reqID := fmt.Sprintf("req-concurrent-%d-%d", worker%4, i%5)
				ctx.SetValue(schemas.BifrostContextKeyRequestID, reqID)

				var inner sync.WaitGroup
				inner.Add(3)
				go func() {
					defer inner.Done()
					_ = getOrCreateBedrockConverseStreamState(ctx)
				}()
				go func() {
					defer inner.Done()
					cancel()
					bedrockConverseStreamLastSweep.Store(0)
					sweepFinishedBedrockConverseStreamStates()
				}()
				go func() {
					defer inner.Done()
					ReleaseBedrockConverseStreamState(ctx)
				}()
				inner.Wait()
				ReleaseBedrockConverseStreamState(ctx)
			}
		}(w)
	}
	wg.Wait()
}
