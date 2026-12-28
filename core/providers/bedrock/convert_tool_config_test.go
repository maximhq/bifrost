package bedrock

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/maximhq/bifrost/core/providers/anthropic"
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

func TestConvertToolConfigFromFiltered_UnknownPinRejected(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	model := "global.anthropic.claude-sonnet-4-6"
	params := &schemas.ChatParameters{
		Tools: []schemas.ChatTool{
			{
				Type:     schemas.ChatToolTypeFunction,
				Function: &schemas.ChatToolFunction{Name: "get_weather", Parameters: &schemas.ToolFunctionParameters{Type: "object"}},
			},
		},
		ToolChoice: &schemas.ChatToolChoice{
			ChatToolChoiceStruct: &schemas.ChatToolChoiceStruct{
				Type:     schemas.ChatToolChoiceTypeFunction,
				Function: &schemas.ChatToolChoiceFunction{Name: "nonexistent"},
			},
		},
	}
	caps := schemas.ResolveModelCaps(schemas.Bedrock, model)
	_, _, err := convertToolConfigFromFiltered(ctx, model, caps, params, params.Tools)
	if err == nil {
		t.Fatalf("expected error for unknown tool_choice pin, got nil")
	}
	if _, ok := providerUtils.AsBifrostBadRequestError(err); !ok {
		t.Errorf("expected a 400 invalid-request error, got %v", err)
	}
	if !strings.Contains(err.Error(), "nonexistent") || !strings.Contains(err.Error(), "is not defined in tools") {
		t.Errorf("expected error to name the unknown tool, got %v", err)
	}
}

// TestConvertToolConfigFromFiltered_StrippedPinSilentDrop locks in that a pin
// on a tool present in the client-sent list but stripped by server-tool
// filtering (web_search on Bedrock) keeps the silent-drop behaviour: no error,
// and the pin is not honoured.

func TestConvertToolConfigFromFiltered_StrippedPinSilentDrop(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	model := "global.anthropic.claude-sonnet-4-6"
	params := &schemas.ChatParameters{
		Tools: []schemas.ChatTool{
			{
				Type:     schemas.ChatToolTypeFunction,
				Function: &schemas.ChatToolFunction{Name: "get_weather", Parameters: &schemas.ToolFunctionParameters{Type: "object"}},
			},
			// Server tool — stripped on Bedrock (non-Nova2 Claude).
			{Type: schemas.ChatToolType("web_search_20260209"), Name: "web_search"},
		},
		ToolChoice: &schemas.ChatToolChoice{
			ChatToolChoiceStruct: &schemas.ChatToolChoiceStruct{
				Type:     schemas.ChatToolChoiceTypeFunction,
				Function: &schemas.ChatToolChoiceFunction{Name: "web_search"},
			},
		},
	}
	// Mimic convertChatParameters: ValidateChatToolsForProvider strips web_search,
	// so the filtered set carries only get_weather while params.Tools still
	// contains web_search.
	filtered := []schemas.ChatTool{params.Tools[0]}
	caps := schemas.ResolveModelCaps(schemas.Bedrock, model)
	toolConfig, _, err := convertToolConfigFromFiltered(ctx, model, caps, params, filtered)
	if err != nil {
		t.Fatalf("expected no error for pinned-but-stripped tool, got %v", err)
	}
	if toolConfig == nil {
		t.Fatalf("expected ToolConfig, got nil")
	}
	if toolConfig.ToolChoice != nil {
		t.Errorf("expected silent drop of the stripped pin, got ToolChoice=%+v", toolConfig.ToolChoice)
	}
}

// TestConvertToolConfigFromFiltered_ValidPinHonoured locks in that a pin on a
// valid, present tool is still honoured.

func TestConvertToolConfigFromFiltered_ValidPinHonoured(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	model := "global.anthropic.claude-sonnet-4-6"
	params := &schemas.ChatParameters{
		Tools: []schemas.ChatTool{
			{
				Type:     schemas.ChatToolTypeFunction,
				Function: &schemas.ChatToolFunction{Name: "get_weather", Parameters: &schemas.ToolFunctionParameters{Type: "object"}},
			},
		},
		ToolChoice: &schemas.ChatToolChoice{
			ChatToolChoiceStruct: &schemas.ChatToolChoiceStruct{
				Type:     schemas.ChatToolChoiceTypeFunction,
				Function: &schemas.ChatToolChoiceFunction{Name: "get_weather"},
			},
		},
	}
	caps := schemas.ResolveModelCaps(schemas.Bedrock, model)
	toolConfig, _, err := convertToolConfigFromFiltered(ctx, model, caps, params, params.Tools)
	if err != nil {
		t.Fatalf("expected no error for valid pin, got %v", err)
	}
	if toolConfig == nil || toolConfig.ToolChoice == nil || toolConfig.ToolChoice.Tool == nil {
		t.Fatalf("expected tool_choice to pin get_weather, got %+v", toolConfig)
	}
	if toolConfig.ToolChoice.Tool.Name != "get_weather" {
		t.Errorf("expected ToolChoice.Tool.Name=get_weather, got %q", toolConfig.ToolChoice.Tool.Name)
	}
}

// TestConvertChatParameters_UnknownPinRejected is the handler-level (Chat path)
// counterpart: convertChatParameters must surface the unknown-pin error as a 400.

func TestConvertChatParameters_UnknownPinRejected(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	bifrostReq := &schemas.BifrostChatRequest{
		Provider: schemas.Bedrock,
		Model:    "global.anthropic.claude-sonnet-4-6",
		Params: &schemas.ChatParameters{
			Tools: []schemas.ChatTool{
				{
					Type:     schemas.ChatToolTypeFunction,
					Function: &schemas.ChatToolFunction{Name: "get_weather", Parameters: &schemas.ToolFunctionParameters{Type: "object"}},
				},
			},
			ToolChoice: &schemas.ChatToolChoice{
				ChatToolChoiceStruct: &schemas.ChatToolChoiceStruct{
					Type:     schemas.ChatToolChoiceTypeFunction,
					Function: &schemas.ChatToolChoiceFunction{Name: "nonexistent"},
				},
			},
		},
	}
	bedrockReq := &BedrockConverseRequest{}
	err := convertChatParameters(ctx, bifrostReq, bedrockReq, schemas.ResolveModelCaps(bifrostReq.Provider, bifrostReq.Model))
	if err == nil {
		t.Fatalf("expected error for unknown tool_choice pin, got nil")
	}
	if _, ok := providerUtils.AsBifrostBadRequestError(err); !ok {
		t.Errorf("expected a 400 invalid-request error, got %v", err)
	}
	if !strings.Contains(err.Error(), "nonexistent") || !strings.Contains(err.Error(), "is not defined in tools") {
		t.Errorf("expected error to name the unknown tool, got %v", err)
	}
}

// TestToBedrockResponsesRequest_UnknownPinRejected locks in issue #9797 on the
// Responses path: a tool_choice pin naming a tool the client never sent fails
// with a 400 naming the unknown tool.

func TestToBedrockResponsesRequest_UnknownPinRejected(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	req := &schemas.BifrostResponsesRequest{
		Provider: schemas.Bedrock,
		Model:    "global.anthropic.claude-sonnet-4-6",
		Input:    []schemas.ResponsesMessage{glmUserMessage("What is the weather?")},
		Params: &schemas.ResponsesParameters{
			Tools: []schemas.ResponsesTool{
				{
					Type: schemas.ResponsesToolTypeFunction,
					Name: schemas.Ptr("get_weather"),
					ResponsesToolFunction: &schemas.ResponsesToolFunction{
						Parameters: &schemas.ToolFunctionParameters{Type: "object"},
					},
				},
			},
			ToolChoice: &schemas.ResponsesToolChoice{
				ResponsesToolChoiceStruct: &schemas.ResponsesToolChoiceStruct{
					Type: schemas.ResponsesToolChoiceTypeFunction,
					Name: schemas.Ptr("nonexistent"),
				},
			},
		},
	}
	_, err := ToBedrockResponsesRequest(ctx, req)
	if err == nil {
		t.Fatalf("expected error for unknown tool_choice pin, got nil")
	}
	if _, ok := providerUtils.AsBifrostBadRequestError(err); !ok {
		t.Errorf("expected a 400 invalid-request error, got %v", err)
	}
	if !strings.Contains(err.Error(), "nonexistent") || !strings.Contains(err.Error(), "is not defined in tools") {
		t.Errorf("expected error to name the unknown tool, got %v", err)
	}
}

// TestToBedrockResponsesRequest_StrippedPinSilentDrop locks in that a pin on a
// tool present in the client-sent list but stripped by server-tool filtering
// (web_search on non-Nova2 Claude) keeps the silent-drop behaviour on the
// Responses path.

func TestToBedrockResponsesRequest_StrippedPinSilentDrop(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	req := &schemas.BifrostResponsesRequest{
		Provider: schemas.Bedrock,
		Model:    "global.anthropic.claude-sonnet-4-6",
		Input:    []schemas.ResponsesMessage{glmUserMessage("What is the weather?")},
		Params: &schemas.ResponsesParameters{
			Tools: []schemas.ResponsesTool{
				{
					Type: schemas.ResponsesToolTypeFunction,
					Name: schemas.Ptr("get_weather"),
					ResponsesToolFunction: &schemas.ResponsesToolFunction{
						Parameters: &schemas.ToolFunctionParameters{Type: "object"},
					},
				},
				// Server tool — stripped on Bedrock (non-Nova2 Claude).
				{Type: schemas.ResponsesToolType("web_search_20260209"), Name: schemas.Ptr("web_search")},
			},
			ToolChoice: &schemas.ResponsesToolChoice{
				ResponsesToolChoiceStruct: &schemas.ResponsesToolChoiceStruct{
					Type: schemas.ResponsesToolChoiceTypeFunction,
					Name: schemas.Ptr("web_search"),
				},
			},
		},
	}
	bedrockReq, err := ToBedrockResponsesRequest(ctx, req)
	if err != nil {
		t.Fatalf("expected no error for pinned-but-stripped tool, got %v", err)
	}
	if bedrockReq.ToolConfig != nil && bedrockReq.ToolConfig.ToolChoice != nil {
		t.Errorf("expected silent drop of the stripped pin, got ToolChoice=%+v", bedrockReq.ToolConfig.ToolChoice)
	}
}

// TestToBedrockResponsesRequest_ValidPinHonoured locks in that a pin on a valid,
// present tool is still honoured on the Responses path.

func TestToBedrockResponsesRequest_ValidPinHonoured(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	req := &schemas.BifrostResponsesRequest{
		Provider: schemas.Bedrock,
		Model:    "global.anthropic.claude-sonnet-4-6",
		Input:    []schemas.ResponsesMessage{glmUserMessage("What is the weather?")},
		Params: &schemas.ResponsesParameters{
			Tools: []schemas.ResponsesTool{
				{
					Type: schemas.ResponsesToolTypeFunction,
					Name: schemas.Ptr("get_weather"),
					ResponsesToolFunction: &schemas.ResponsesToolFunction{
						Parameters: &schemas.ToolFunctionParameters{Type: "object"},
					},
				},
			},
			ToolChoice: &schemas.ResponsesToolChoice{
				ResponsesToolChoiceStruct: &schemas.ResponsesToolChoiceStruct{
					Type: schemas.ResponsesToolChoiceTypeFunction,
					Name: schemas.Ptr("get_weather"),
				},
			},
		},
	}
	bedrockReq, err := ToBedrockResponsesRequest(ctx, req)
	if err != nil {
		t.Fatalf("expected no error for valid pin, got %v", err)
	}
	if bedrockReq.ToolConfig == nil || bedrockReq.ToolConfig.ToolChoice == nil || bedrockReq.ToolConfig.ToolChoice.Tool == nil {
		t.Fatalf("expected tool_choice to pin get_weather, got %+v", bedrockReq.ToolConfig)
	}
	if bedrockReq.ToolConfig.ToolChoice.Tool.Name != "get_weather" {
		t.Errorf("expected ToolChoice.Tool.Name=get_weather, got %q", bedrockReq.ToolConfig.ToolChoice.Tool.Name)
	}
}

// TestToBedrockResponsesRequest_AnthropicRoute_WebSearchPinSilentDrop tests
// the Anthropic /v1/messages route where web_search_20250305 arrives without
// a Name field. The pin on "web_search" must be silently dropped (not 400).

func TestToBedrockResponsesRequest_AnthropicRoute_WebSearchPinSilentDrop(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	webSearchType := anthropic.AnthropicToolTypeWebSearch20250305
	toolType := anthropic.AnthropicToolTypeCustom
	toolChoiceType := "tool"

	anthropicReq := &anthropic.AnthropicMessageRequest{
		Model: "global.anthropic.claude-sonnet-4-6",
		Messages: []anthropic.AnthropicMessage{
			{Role: "user", Content: anthropic.AnthropicContent{ContentStr: schemas.Ptr("What's the weather?")}},
		},
		Tools: []anthropic.AnthropicTool{
			{Type: &toolType, Name: "get_weather", InputSchema: &schemas.ToolFunctionParameters{Type: "object"}},
			{Type: &webSearchType, Name: "web_search"},
		},
		ToolChoice: &anthropic.AnthropicToolChoice{
			Type: toolChoiceType,
			Name: "web_search",
		},
		MaxTokens: 1024,
	}

	bifrostReq := anthropicReq.ToBifrostResponsesRequest(ctx)
	// Verify the Anthropic converter drops the Name for web_search
	foundWebSearch := false
	for _, tool := range bifrostReq.Params.Tools {
		if tool.Type == schemas.ResponsesToolTypeWebSearch {
			foundWebSearch = true
			if tool.Name != nil {
				t.Fatalf("expected web_search tool to have nil Name from Anthropic converter, got %q", *tool.Name)
			}
		}
	}
	if !foundWebSearch {
		t.Fatalf("expected web_search tool in converted request")
	}

	bedrockReq, err := ToBedrockResponsesRequest(ctx, bifrostReq)
	if err != nil {
		t.Fatalf("expected no error for web_search pin (silent drop), got %v", err)
	}
	if bedrockReq.ToolConfig != nil && bedrockReq.ToolConfig.ToolChoice != nil {
		t.Errorf("expected silent drop of web_search pin, got ToolChoice=%+v", bedrockReq.ToolConfig.ToolChoice)
	}
}

// TestToBedrockResponsesRequest_AnthropicRoute_BashPinSilentDrop tests the
// Anthropic route where bash_20250124 arrives without a Name field. The pin
// on "bash" must be silently dropped (not 400).

func TestToBedrockResponsesRequest_AnthropicRoute_BashPinSilentDrop(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	bashType := anthropic.AnthropicToolTypeBash20250124
	toolType := anthropic.AnthropicToolTypeCustom
	toolChoiceType := "tool"

	anthropicReq := &anthropic.AnthropicMessageRequest{
		Model: "global.anthropic.claude-sonnet-4-6",
		Messages: []anthropic.AnthropicMessage{
			{Role: "user", Content: anthropic.AnthropicContent{ContentStr: schemas.Ptr("Run ls")}},
		},
		Tools: []anthropic.AnthropicTool{
			{Type: &toolType, Name: "get_weather", InputSchema: &schemas.ToolFunctionParameters{Type: "object"}},
			{Type: &bashType, Name: "bash"},
		},
		ToolChoice: &anthropic.AnthropicToolChoice{
			Type: toolChoiceType,
			Name: "bash",
		},
		MaxTokens: 1024,
	}

	bifrostReq := anthropicReq.ToBifrostResponsesRequest(ctx)
	// Verify the Anthropic converter drops the Name for bash
	foundBash := false
	for _, tool := range bifrostReq.Params.Tools {
		if tool.Type == schemas.ResponsesToolTypeLocalShell {
			foundBash = true
			if tool.Name != nil {
				t.Fatalf("expected bash tool to have nil Name from Anthropic converter, got %q", *tool.Name)
			}
		}
	}
	if !foundBash {
		t.Fatalf("expected bash tool in converted request")
	}

	bedrockReq, err := ToBedrockResponsesRequest(ctx, bifrostReq)
	if err != nil {
		t.Fatalf("expected no error for bash pin (silent drop), got %v", err)
	}
	if bedrockReq.ToolConfig != nil && bedrockReq.ToolConfig.ToolChoice != nil {
		t.Errorf("expected silent drop of bash pin, got ToolChoice=%+v", bedrockReq.ToolConfig.ToolChoice)
	}
}

// TestToBedrockResponsesRequest_AnthropicRoute_UnknownPinRejected tests that
// an unknown pin on the Anthropic route (where all sent tools have names)
// is rejected with a 400 naming the raw pin.

func TestToBedrockResponsesRequest_AnthropicRoute_UnknownPinRejected(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	toolType := anthropic.AnthropicToolTypeCustom
	toolChoiceType := "tool"

	anthropicReq := &anthropic.AnthropicMessageRequest{
		Model: "global.anthropic.claude-sonnet-4-6",
		Messages: []anthropic.AnthropicMessage{
			{Role: "user", Content: anthropic.AnthropicContent{ContentStr: schemas.Ptr("What's the weather?")}},
		},
		Tools: []anthropic.AnthropicTool{
			{Type: &toolType, Name: "get_weather", InputSchema: &schemas.ToolFunctionParameters{Type: "object"}},
			{Type: &toolType, Name: "get_time", InputSchema: &schemas.ToolFunctionParameters{Type: "object"}},
		},
		ToolChoice: &anthropic.AnthropicToolChoice{
			Type: toolChoiceType,
			Name: "nonexistent_tool",
		},
		MaxTokens: 1024,
	}

	bifrostReq := anthropicReq.ToBifrostResponsesRequest(ctx)
	// All tools should have names
	for _, tool := range bifrostReq.Params.Tools {
		if tool.Name == nil {
			t.Fatalf("expected all function tools to have names, got nil for %s", tool.Type)
		}
	}

	_, err := ToBedrockResponsesRequest(ctx, bifrostReq)
	if err == nil {
		t.Fatalf("expected error for unknown tool_choice pin, got nil")
	}
	if _, ok := providerUtils.AsBifrostBadRequestError(err); !ok {
		t.Errorf("expected a 400 invalid-request error, got %v", err)
	}
	if !strings.Contains(err.Error(), "nonexistent_tool") || !strings.Contains(err.Error(), "is not defined in tools") {
		t.Errorf("expected error to name the unknown tool, got %v", err)
	}
}

// TestToBedrockResponsesRequest_AnthropicRoute_TypoPinWithWebSearchRejected
// reproduces the case where a nameless server tool (web_search_20250305) is
// sent alongside a function tool and tool_choice has a typo in the function
// name. The nameless server tool must not disable pin validation.

func TestToBedrockResponsesRequest_AnthropicRoute_TypoPinWithWebSearchRejected(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	webSearchType := anthropic.AnthropicToolTypeWebSearch20250305
	toolType := anthropic.AnthropicToolTypeCustom
	toolChoiceType := "tool"

	anthropicReq := &anthropic.AnthropicMessageRequest{
		Model: "global.anthropic.claude-sonnet-4-6",
		Messages: []anthropic.AnthropicMessage{
			{Role: "user", Content: anthropic.AnthropicContent{ContentStr: schemas.Ptr("What's the weather?")}},
		},
		Tools: []anthropic.AnthropicTool{
			{Type: &toolType, Name: "get_weather", InputSchema: &schemas.ToolFunctionParameters{Type: "object"}},
			{Type: &webSearchType, Name: "web_search"},
		},
		ToolChoice: &anthropic.AnthropicToolChoice{
			Type: toolChoiceType,
			Name: "get_weatherr",
		},
		MaxTokens: 1024,
	}

	bifrostReq := anthropicReq.ToBifrostResponsesRequest(ctx)
	_, err := ToBedrockResponsesRequest(ctx, bifrostReq)
	if err == nil {
		t.Fatalf("expected error for typo tool_choice pin alongside web_search, got nil")
	}
	if _, ok := providerUtils.AsBifrostBadRequestError(err); !ok {
		t.Errorf("expected a 400 invalid-request error, got %v", err)
	}
	if !strings.Contains(err.Error(), "get_weatherr") || !strings.Contains(err.Error(), "is not defined in tools") {
		t.Errorf("expected error to name the unknown tool, got %v", err)
	}
}

// TestToBedrockResponsesRequest_TypoPinWithNamelessWebSearchRejected covers the
// plain /v1/responses shape where {"type":"web_search"} has a nil Name and
// tool_choice has a typo in a sibling function tool name.

func TestToBedrockResponsesRequest_TypoPinWithNamelessWebSearchRejected(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	req := &schemas.BifrostResponsesRequest{
		Provider: schemas.Bedrock,
		Model:    "global.anthropic.claude-sonnet-4-6",
		Input:    []schemas.ResponsesMessage{glmUserMessage("What is the weather?")},
		Params: &schemas.ResponsesParameters{
			Tools: []schemas.ResponsesTool{
				{
					Type: schemas.ResponsesToolTypeFunction,
					Name: schemas.Ptr("get_weather"),
					ResponsesToolFunction: &schemas.ResponsesToolFunction{
						Parameters: &schemas.ToolFunctionParameters{Type: "object"},
					},
				},
				{Type: schemas.ResponsesToolTypeWebSearch},
			},
			ToolChoice: &schemas.ResponsesToolChoice{
				ResponsesToolChoiceStruct: &schemas.ResponsesToolChoiceStruct{
					Type: schemas.ResponsesToolChoiceTypeFunction,
					Name: schemas.Ptr("get_weatherr"),
				},
			},
		},
	}
	_, err := ToBedrockResponsesRequest(ctx, req)
	if err == nil {
		t.Fatalf("expected error for typo tool_choice pin alongside nameless web_search, got nil")
	}
	if _, ok := providerUtils.AsBifrostBadRequestError(err); !ok {
		t.Errorf("expected a 400 invalid-request error, got %v", err)
	}
	if !strings.Contains(err.Error(), "get_weatherr") || !strings.Contains(err.Error(), "is not defined in tools") {
		t.Errorf("expected error to name the unknown tool, got %v", err)
	}
}

// TestConvertToolConfigFromFiltered_TypoPinWithNamelessWebSearchRejected covers
// the ChatCompletions path where a nameless server tool sits alongside a
// function tool and tool_choice has a typo.

func TestConvertToolConfigFromFiltered_TypoPinWithNamelessWebSearchRejected(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	model := "global.anthropic.claude-sonnet-4-6"
	params := &schemas.ChatParameters{
		Tools: []schemas.ChatTool{
			{
				Type:     schemas.ChatToolTypeFunction,
				Function: &schemas.ChatToolFunction{Name: "get_weather", Parameters: &schemas.ToolFunctionParameters{Type: "object"}},
			},
			{Type: schemas.ChatToolType("web_search_20260209")},
		},
		ToolChoice: &schemas.ChatToolChoice{
			ChatToolChoiceStruct: &schemas.ChatToolChoiceStruct{
				Type:     schemas.ChatToolChoiceTypeFunction,
				Function: &schemas.ChatToolChoiceFunction{Name: "get_weatherr"},
			},
		},
	}
	filtered := []schemas.ChatTool{params.Tools[0]}
	caps := schemas.ResolveModelCaps(schemas.Bedrock, model)
	_, _, err := convertToolConfigFromFiltered(ctx, model, caps, params, filtered)
	if err == nil {
		t.Fatalf("expected error for typo tool_choice pin alongside nameless web_search, got nil")
	}
	if _, ok := providerUtils.AsBifrostBadRequestError(err); !ok {
		t.Errorf("expected a 400 invalid-request error, got %v", err)
	}
	if !strings.Contains(err.Error(), "get_weatherr") || !strings.Contains(err.Error(), "is not defined in tools") {
		t.Errorf("expected error to name the unknown tool, got %v", err)
	}
}

// TestToBedrockResponsesRequest_TypoPinWithNamelessFileSearchRejected covers the
// /v1/responses shape where {"type":"file_search"} has a nil Name and
// tool_choice has a typo in a sibling function tool name.

func TestToBedrockResponsesRequest_TypoPinWithNamelessFileSearchRejected(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	req := &schemas.BifrostResponsesRequest{
		Provider: schemas.Bedrock,
		Model:    "global.anthropic.claude-sonnet-4-6",
		Input:    []schemas.ResponsesMessage{glmUserMessage("What is the weather?")},
		Params: &schemas.ResponsesParameters{
			Tools: []schemas.ResponsesTool{
				{
					Type: schemas.ResponsesToolTypeFunction,
					Name: schemas.Ptr("get_weather"),
					ResponsesToolFunction: &schemas.ResponsesToolFunction{
						Parameters: &schemas.ToolFunctionParameters{Type: "object"},
					},
				},
				{Type: schemas.ResponsesToolTypeFileSearch},
			},
			ToolChoice: &schemas.ResponsesToolChoice{
				ResponsesToolChoiceStruct: &schemas.ResponsesToolChoiceStruct{
					Type: schemas.ResponsesToolChoiceTypeFunction,
					Name: schemas.Ptr("get_weatherr"),
				},
			},
		},
	}
	_, err := ToBedrockResponsesRequest(ctx, req)
	if err == nil {
		t.Fatalf("expected error for typo tool_choice pin alongside nameless file_search, got nil")
	}
	if _, ok := providerUtils.AsBifrostBadRequestError(err); !ok {
		t.Errorf("expected a 400 invalid-request error, got %v", err)
	}
	if !strings.Contains(err.Error(), "get_weatherr") || !strings.Contains(err.Error(), "is not defined in tools") {
		t.Errorf("expected error to name the unknown tool, got %v", err)
	}
}

// TestConvertToolConfigFromFiltered_TypoPinWithNamelessFileSearchRejected covers
// the ChatCompletions path where a nameless file_search tool sits alongside a
// function tool and tool_choice has a typo.

func TestConvertToolConfigFromFiltered_TypoPinWithNamelessFileSearchRejected(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	model := "global.anthropic.claude-sonnet-4-6"
	params := &schemas.ChatParameters{
		Tools: []schemas.ChatTool{
			{
				Type:     schemas.ChatToolTypeFunction,
				Function: &schemas.ChatToolFunction{Name: "get_weather", Parameters: &schemas.ToolFunctionParameters{Type: "object"}},
			},
			{Type: schemas.ChatToolType("file_search")},
		},
		ToolChoice: &schemas.ChatToolChoice{
			ChatToolChoiceStruct: &schemas.ChatToolChoiceStruct{
				Type:     schemas.ChatToolChoiceTypeFunction,
				Function: &schemas.ChatToolChoiceFunction{Name: "get_weatherr"},
			},
		},
	}
	filtered := []schemas.ChatTool{params.Tools[0]}
	caps := schemas.ResolveModelCaps(schemas.Bedrock, model)
	_, _, err := convertToolConfigFromFiltered(ctx, model, caps, params, filtered)
	if err == nil {
		t.Fatalf("expected error for typo tool_choice pin alongside nameless file_search, got nil")
	}
	if _, ok := providerUtils.AsBifrostBadRequestError(err); !ok {
		t.Errorf("expected a 400 invalid-request error, got %v", err)
	}
	if !strings.Contains(err.Error(), "get_weatherr") || !strings.Contains(err.Error(), "is not defined in tools") {
		t.Errorf("expected error to name the unknown tool, got %v", err)
	}
}

// TestToBedrockResponsesRequest_TypoPinWithNamelessServerToolsRejected covers
// the remaining known nameless built-in server tool types so none of them
// disable unknown-pin validation on a sibling tool.

func TestToBedrockResponsesRequest_TypoPinWithNamelessServerToolsRejected(t *testing.T) {
	toolTypes := []schemas.ResponsesToolType{
		schemas.ResponsesToolTypeFileSearch,
		schemas.ResponsesToolType("file_search_20250101"),
		schemas.ResponsesToolTypeImageGeneration,
		schemas.ResponsesToolTypeAdvisor,
		schemas.ResponsesToolType("advisor_20260301"),
		schemas.ResponsesToolTypeMemory,
		schemas.ResponsesToolTypeShell,
		schemas.ResponsesToolTypeApplyPatch,
		schemas.ResponsesToolTypeXSearch,
	}
	for _, tt := range toolTypes {
		t.Run(string(tt), func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			req := &schemas.BifrostResponsesRequest{
				Provider: schemas.Bedrock,
				Model:    "global.anthropic.claude-sonnet-4-6",
				Input:    []schemas.ResponsesMessage{glmUserMessage("What is the weather?")},
				Params: &schemas.ResponsesParameters{
					Tools: []schemas.ResponsesTool{
						{
							Type: schemas.ResponsesToolTypeFunction,
							Name: schemas.Ptr("get_weather"),
							ResponsesToolFunction: &schemas.ResponsesToolFunction{
								Parameters: &schemas.ToolFunctionParameters{Type: "object"},
							},
						},
						{Type: tt},
					},
					ToolChoice: &schemas.ResponsesToolChoice{
						ResponsesToolChoiceStruct: &schemas.ResponsesToolChoiceStruct{
							Type: schemas.ResponsesToolChoiceTypeFunction,
							Name: schemas.Ptr("get_weatherr"),
						},
					},
				},
			}
			_, err := ToBedrockResponsesRequest(ctx, req)
			if err == nil {
				t.Fatalf("expected error for typo tool_choice pin alongside nameless %s, got nil", tt)
			}
			if _, ok := providerUtils.AsBifrostBadRequestError(err); !ok {
				t.Errorf("expected a 400 invalid-request error, got %v", err)
			}
			if !strings.Contains(err.Error(), "get_weatherr") || !strings.Contains(err.Error(), "is not defined in tools") {
				t.Errorf("expected error to name the unknown tool, got %v", err)
			}
		})
	}
}

// codexRootOneOfSchema is the Codex automation_update shape: a tool whose
// input_schema is a root-level oneOf, which Claude rejects on Converse.

func TestConvertToolConfigFromFiltered_EmptyToolsUnknownPinRejected(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	model := "global.anthropic.claude-sonnet-4-6"
	params := &schemas.ChatParameters{
		ToolChoice: &schemas.ChatToolChoice{
			ChatToolChoiceStruct: &schemas.ChatToolChoiceStruct{
				Type:     schemas.ChatToolChoiceTypeFunction,
				Function: &schemas.ChatToolChoiceFunction{Name: "nonexistent"},
			},
		},
	}
	caps := schemas.ResolveModelCaps(schemas.Bedrock, model)
	_, _, err := convertToolConfigFromFiltered(ctx, model, caps, params, nil)
	if err == nil {
		t.Fatalf("expected error for unknown tool_choice pin with empty tools, got nil")
	}
	if _, ok := providerUtils.AsBifrostBadRequestError(err); !ok {
		t.Errorf("expected a 400 invalid-request error, got %v", err)
	}
	if !strings.Contains(err.Error(), "nonexistent") || !strings.Contains(err.Error(), "is not defined in tools") {
		t.Errorf("expected error to name the unknown tool, got %v", err)
	}
}

// TestConvertToolConfigFromFiltered_FilteredOnlyUnknownPinRejected covers the
// case where every submitted tool is filtered out by model capabilities and a
// named pin targets a tool that was never sent. The unknown pin must be
// rejected before the empty-tool early return.

func TestConvertToolConfigFromFiltered_FilteredOnlyUnknownPinRejected(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	model := "global.anthropic.claude-sonnet-4-6"
	params := &schemas.ChatParameters{
		Tools: []schemas.ChatTool{
			{Type: schemas.ChatToolType("web_search_20260209"), Name: "web_search"},
		},
		ToolChoice: &schemas.ChatToolChoice{
			ChatToolChoiceStruct: &schemas.ChatToolChoiceStruct{
				Type:     schemas.ChatToolChoiceTypeFunction,
				Function: &schemas.ChatToolChoiceFunction{Name: "never_sent"},
			},
		},
	}
	// All submitted tools are filtered out (web_search stripped on Bedrock),
	// so the filtered set is empty.
	filtered := []schemas.ChatTool{}
	caps := schemas.ResolveModelCaps(schemas.Bedrock, model)
	_, _, err := convertToolConfigFromFiltered(ctx, model, caps, params, filtered)
	if err == nil {
		t.Fatalf("expected error for unknown pin when all tools filtered, got nil")
	}
	if _, ok := providerUtils.AsBifrostBadRequestError(err); !ok {
		t.Errorf("expected a 400 invalid-request error, got %v", err)
	}
	if !strings.Contains(err.Error(), "never_sent") || !strings.Contains(err.Error(), "is not defined in tools") {
		t.Errorf("expected error to name the unknown tool, got %v", err)
	}
}

// TestConvertToolConfigFromFiltered_FilteredOnlySubmittedPinSilentDrop covers
// the case where every submitted tool is filtered out and the named pin
// targets a tool that was submitted but stripped. The pin must be silently
// dropped with no error and no ToolConfig.

func TestConvertToolConfigFromFiltered_FilteredOnlySubmittedPinSilentDrop(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	model := "global.anthropic.claude-sonnet-4-6"
	params := &schemas.ChatParameters{
		Tools: []schemas.ChatTool{
			{Type: schemas.ChatToolType("web_search_20260209"), Name: "web_search"},
		},
		ToolChoice: &schemas.ChatToolChoice{
			ChatToolChoiceStruct: &schemas.ChatToolChoiceStruct{
				Type:     schemas.ChatToolChoiceTypeFunction,
				Function: &schemas.ChatToolChoiceFunction{Name: "web_search"},
			},
		},
	}
	// All submitted tools are filtered out (web_search stripped), so the
	// filtered set is empty.
	filtered := []schemas.ChatTool{}
	caps := schemas.ResolveModelCaps(schemas.Bedrock, model)
	toolConfig, _, err := convertToolConfigFromFiltered(ctx, model, caps, params, filtered)
	if err != nil {
		t.Fatalf("expected no error for submitted-but-filtered pin, got %v", err)
	}
	if toolConfig != nil {
		t.Fatalf("expected nil ToolConfig when all tools filtered and pin dropped, got %+v", toolConfig)
	}
}

// TestBedrockConverseIngress_UnknownPinRejected covers the native Bedrock
// Converse route (/bedrock/model/{modelId}/converse): a toolConfig.toolChoice.tool
// naming a tool absent from toolConfig.tools must be rejected with a 400 that
// names the raw pin, after the Converse ingress is converted to the neutral
// Responses request and back out through ToBedrockResponsesRequest (the egress
// that runs validateResponsesToolChoicePin).

func TestBedrockConverseIngress_UnknownPinRejected(t *testing.T) {
	body := `{
		"messages": [{"role": "user", "content": [{"text": "What's the weather?"}]}],
		"toolConfig": {
			"tools": [{"toolSpec": {"name": "get_weather", "description": "Get weather", "inputSchema": {"json": {"type": "object", "properties": {"city": {"type": "string"}}, "required": ["city"]}}}}],
			"toolChoice": {"tool": {"name": "nonexistent_tool"}}
		},
		"inferenceConfig": {"maxTokens": 500}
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
	// The ingress must carry the raw pin through to the neutral request so the
	// egress validator sees the exact name the client sent.
	if bifrostReq.Params == nil || bifrostReq.Params.ToolChoice == nil ||
		bifrostReq.Params.ToolChoice.ResponsesToolChoiceStruct == nil ||
		bifrostReq.Params.ToolChoice.ResponsesToolChoiceStruct.Name == nil ||
		*bifrostReq.Params.ToolChoice.ResponsesToolChoiceStruct.Name != "nonexistent_tool" {
		t.Fatalf("expected the raw pin to survive ingress, got %+v", bifrostReq.Params)
	}

	bifrostReq.Provider = schemas.Bedrock
	_, err = ToBedrockResponsesRequest(ctx, bifrostReq)
	if err == nil {
		t.Fatalf("expected error for unknown tool_choice pin on the Converse route, got nil")
	}
	if _, ok := providerUtils.AsBifrostBadRequestError(err); !ok {
		t.Errorf("expected a 400 invalid-request error, got %v", err)
	}
	if !strings.Contains(err.Error(), "nonexistent_tool") || !strings.Contains(err.Error(), "is not defined in tools") {
		t.Errorf("expected error to name the unknown tool, got %v", err)
	}
}

// BenchmarkToolChoicePinValidation measures the request-path cost of the
// tool_choice pin validation on both Bedrock egress converters, pinned (a named
// pin that passes validation, so the validator runs its full loop) and unpinned
// (no tool_choice, the common case where the validator is never reached). Run
// with -benchmem; the pinned case is the one the plain-loop rewrite makes
// cheaper than the previous map + per-tool aliasing.

func BenchmarkToolChoicePinValidation(b *testing.B) {
	chatTools := []schemas.ChatTool{{
		Type:     schemas.ChatToolTypeFunction,
		Function: &schemas.ChatToolFunction{Name: "get_weather", Parameters: &schemas.ToolFunctionParameters{Type: "object"}},
	}}
	chatPinned := &schemas.ChatToolChoice{
		ChatToolChoiceStruct: &schemas.ChatToolChoiceStruct{
			Type:     schemas.ChatToolChoiceTypeFunction,
			Function: &schemas.ChatToolChoiceFunction{Name: "get_weather"},
		},
	}
	responsesTools := []schemas.ResponsesTool{{
		Type:                  schemas.ResponsesToolTypeFunction,
		Name:                  schemas.Ptr("get_weather"),
		ResponsesToolFunction: &schemas.ResponsesToolFunction{Parameters: &schemas.ToolFunctionParameters{Type: "object"}},
	}}
	responsesPinned := &schemas.ResponsesToolChoice{
		ResponsesToolChoiceStruct: &schemas.ResponsesToolChoiceStruct{
			Type: schemas.ResponsesToolChoiceTypeFunction,
			Name: schemas.Ptr("get_weather"),
		},
	}

	b.Run("chat_pinned", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			req := &schemas.BifrostChatRequest{
				Provider: schemas.Bedrock,
				Model:    "global.anthropic.claude-sonnet-4-6",
				Input:    []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("What's the weather?")}}},
				Params:   &schemas.ChatParameters{Tools: chatTools, ToolChoice: chatPinned},
			}
			if _, err := ToBedrockChatCompletionRequest(ctx, req); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("chat_unpinned", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			req := &schemas.BifrostChatRequest{
				Provider: schemas.Bedrock,
				Model:    "global.anthropic.claude-sonnet-4-6",
				Input:    []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("What's the weather?")}}},
				Params:   &schemas.ChatParameters{Tools: chatTools},
			}
			if _, err := ToBedrockChatCompletionRequest(ctx, req); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("responses_pinned", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			req := &schemas.BifrostResponsesRequest{
				Provider: schemas.Bedrock,
				Model:    "global.anthropic.claude-sonnet-4-6",
				Input:    []schemas.ResponsesMessage{glmUserMessage("What's the weather?")},
				Params:   &schemas.ResponsesParameters{Tools: responsesTools, ToolChoice: responsesPinned},
			}
			if _, err := ToBedrockResponsesRequest(ctx, req); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("responses_unpinned", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			req := &schemas.BifrostResponsesRequest{
				Provider: schemas.Bedrock,
				Model:    "global.anthropic.claude-sonnet-4-6",
				Input:    []schemas.ResponsesMessage{glmUserMessage("What's the weather?")},
				Params:   &schemas.ResponsesParameters{Tools: responsesTools},
			}
			if _, err := ToBedrockResponsesRequest(ctx, req); err != nil {
				b.Fatal(err)
			}
		}
	})
}

// TestBedrockToolSpecPreservesExplicitEmptyRequired checks that an explicit required: []
// reaches toolSpec.inputSchema.json on both Converse routes, which serialize the tool
// schema verbatim.

func TestBedrockConverseIngress_NovaSystemToolPins(t *testing.T) {
	runIngress := func(t *testing.T, systemTool, pinName string, stream bool) (*schemas.BifrostResponsesRequest, *BedrockConverseRequest, error) {
		t.Helper()
		body := fmt.Sprintf(`{
			"messages": [{"role": "user", "content": [{"text": "Search for today's news"}]}],
			"toolConfig": {
				"tools": [{"systemTool": {"name": %q}}],
				"toolChoice": {"tool": {"name": %q}}
			},
			"inferenceConfig": {"maxTokens": 500}
		}`, systemTool, pinName)
		var converseReq BedrockConverseRequest
		if err := json.Unmarshal([]byte(body), &converseReq); err != nil {
			t.Fatalf("decode: %v", err)
		}
		converseReq.ModelID = "bedrock/amazon.nova-2-lite-v1:0"
		converseReq.Stream = stream

		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		bifrostReq, err := converseReq.ToBifrostResponsesRequest(ctx)
		if err != nil {
			t.Fatalf("ingress: %v", err)
		}
		bifrostReq.Provider = schemas.Bedrock
		bedrockReq, err := ToBedrockResponsesRequest(ctx, bifrostReq)
		return bifrostReq, bedrockReq, err
	}

	t.Run("nova_grounding", func(t *testing.T) {
		bifrostReq, req, err := runIngress(t, string(BedrockSystemToolNovaGrounding), string(BedrockSystemToolNovaGrounding), false)
		if err != nil {
			t.Fatalf("expected nova_grounding system-tool pin to succeed, got %v", err)
		}
		if len(bifrostReq.Params.Tools) != 1 || bifrostReq.Params.Tools[0].Name != nil {
			t.Fatalf("expected nameless converted neutral tool, got %+v", bifrostReq.Params.Tools)
		}
		if req.ToolConfig == nil || len(req.ToolConfig.Tools) != 1 || req.ToolConfig.Tools[0].SystemTool == nil || req.ToolConfig.Tools[0].SystemTool.Name != BedrockSystemToolNovaGrounding {
			t.Fatalf("expected nova_grounding systemTool in output, got %+v", req.ToolConfig)
		}
		if req.ToolConfig.ToolChoice != nil {
			t.Errorf("expected systemTool pin to be dropped after validation, got ToolChoice=%+v", req.ToolConfig.ToolChoice)
		}
	})

	t.Run("nova_code_interpreter", func(t *testing.T) {
		bifrostReq, req, err := runIngress(t, string(BedrockSystemToolNovaCodeInterpreter), string(BedrockSystemToolNovaCodeInterpreter), false)
		if err != nil {
			t.Fatalf("expected nova_code_interpreter system-tool pin to succeed, got %v", err)
		}
		if len(bifrostReq.Params.Tools) != 1 || bifrostReq.Params.Tools[0].Name != nil {
			t.Fatalf("expected nameless converted neutral tool, got %+v", bifrostReq.Params.Tools)
		}
		if req.ToolConfig == nil || len(req.ToolConfig.Tools) != 1 || req.ToolConfig.Tools[0].SystemTool == nil || req.ToolConfig.Tools[0].SystemTool.Name != BedrockSystemToolNovaCodeInterpreter {
			t.Fatalf("expected nova_code_interpreter systemTool in output, got %+v", req.ToolConfig)
		}
		if req.ToolConfig.ToolChoice != nil {
			t.Errorf("expected systemTool pin to be dropped after validation, got ToolChoice=%+v", req.ToolConfig.ToolChoice)
		}
	})

	t.Run("nova_grounding_converse_stream", func(t *testing.T) {
		bifrostReq, req, err := runIngress(t, string(BedrockSystemToolNovaGrounding), string(BedrockSystemToolNovaGrounding), true)
		if err != nil {
			t.Fatalf("expected nova_grounding system-tool pin on converse-stream to succeed, got %v", err)
		}
		if len(bifrostReq.Params.Tools) != 1 || bifrostReq.Params.Tools[0].Name != nil {
			t.Fatalf("expected nameless converted neutral tool, got %+v", bifrostReq.Params.Tools)
		}
		if req.ToolConfig == nil || len(req.ToolConfig.Tools) != 1 || req.ToolConfig.Tools[0].SystemTool == nil || req.ToolConfig.Tools[0].SystemTool.Name != BedrockSystemToolNovaGrounding {
			t.Fatalf("expected nova_grounding systemTool in output, got %+v", req.ToolConfig)
		}
		if req.ToolConfig.ToolChoice != nil {
			t.Errorf("expected systemTool pin to be dropped after validation, got ToolChoice=%+v", req.ToolConfig.ToolChoice)
		}
	})

	t.Run("unknown_pin_with_nova_grounding_rejected", func(t *testing.T) {
		_, _, err := runIngress(t, string(BedrockSystemToolNovaGrounding), "nonexistent_tool", false)
		if err == nil {
			t.Fatalf("expected error for unknown tool_choice pin, got nil")
		}
		if _, ok := providerUtils.AsBifrostBadRequestError(err); !ok {
			t.Errorf("expected a 400 invalid-request error, got %v", err)
		}
		if !strings.Contains(err.Error(), "nonexistent_tool") || !strings.Contains(err.Error(), "is not defined in tools") {
			t.Errorf("expected error to name the unknown tool, got %v", err)
		}
	})
}

// TestBedrockConverseIngress_NovaNeutralNamePins checks that a pin on a native Converse
// request is matched against the names the client sent: a Nova system tool answers to its
// own name, not to the name of the neutral tool it is converted to.
func TestBedrockConverseIngress_NovaNeutralNamePins(t *testing.T) {
	const (
		systemTools = `{"systemTool":{"name":"nova_grounding"}},{"systemTool":{"name":"nova_code_interpreter"}}`
		namedSpec   = `{"systemTool":{"name":"nova_grounding"}},{"toolSpec":{"name":"web_search","description":"Client search","inputSchema":{"json":{"type":"object","properties":{}}}}}`
	)
	for _, tc := range []struct {
		name, tools, pin string
		rejected         bool
		sentChoice       string // toolChoice.tool.name on the wire, "" when it is dropped
	}{
		{name: "web_search_with_system_tools_only", tools: systemTools, pin: "web_search", rejected: true},
		{name: "code_execution_with_system_tools_only", tools: systemTools, pin: "code_execution", rejected: true},
		{name: "nova_grounding", tools: systemTools, pin: "nova_grounding"},
		{name: "nova_code_interpreter", tools: systemTools, pin: "nova_code_interpreter"},
		{name: "client_tool_named_web_search", tools: namedSpec, pin: "web_search", sentChoice: "web_search"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var converseReq BedrockConverseRequest
			body := fmt.Sprintf(`{
				"messages": [{"role": "user", "content": [{"text": "hello"}]}],
				"toolConfig": {"tools": [%s], "toolChoice": {"tool": {"name": %q}}}
			}`, tc.tools, tc.pin)
			if err := json.Unmarshal([]byte(body), &converseReq); err != nil {
				t.Fatalf("decode: %v", err)
			}
			converseReq.ModelID = "bedrock/amazon.nova-2-lite-v1:0"
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			bifrostReq, err := converseReq.ToBifrostResponsesRequest(ctx)
			if err != nil {
				t.Fatalf("ingress: %v", err)
			}
			if len(bifrostReq.Params.Tools) != 2 || bifrostReq.Params.Tools[0].Type != schemas.ResponsesToolTypeWebSearch || bifrostReq.Params.Tools[0].Name != nil {
				t.Fatalf("expected both tools, the system tool as a nameless web_search, got %+v", bifrostReq.Params.Tools)
			}
			req, err := ToBedrockResponsesRequest(ctx, bifrostReq)
			if tc.rejected {
				if err == nil {
					t.Fatalf("expected a 400 for a pin on %s, which the client never sent", tc.pin)
				}
				badRequest, ok := providerUtils.AsBifrostBadRequestError(err)
				if !ok || badRequest.StatusCode == nil || *badRequest.StatusCode != 400 {
					t.Fatalf("expected a 400 invalid-request error, got %v", err)
				}
				if !strings.Contains(err.Error(), "The tool "+tc.pin+" at") {
					t.Errorf("expected the error to name %s, got %v", tc.pin, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("expected the %s pin to be accepted, got %v", tc.pin, err)
			}
			if req.ToolConfig == nil || len(req.ToolConfig.Tools) != 2 {
				t.Fatalf("expected both tools on the wire, got %+v", req.ToolConfig)
			}
			sent := ""
			if choice := req.ToolConfig.ToolChoice; choice != nil && choice.Tool != nil {
				sent = choice.Tool.Name
			}
			if sent != tc.sentChoice {
				t.Errorf("toolChoice.tool.name = %q, want %q", sent, tc.sentChoice)
			}
		})
	}
}

func TestValidateResponsesToolChoicePin_NovaAliases(t *testing.T) {
	t.Run("nameless_web_search_matches_nova_grounding_with_converse_provenance", func(t *testing.T) {
		err := validateResponsesToolChoicePin(
			string(BedrockSystemToolNovaGrounding),
			[]schemas.ResponsesTool{{Type: schemas.ResponsesToolTypeWebSearch}},
			bedrockNovaSystemToolGrounding,
		)
		if err != nil {
			t.Fatalf("expected nameless web_search with Converse provenance to match nova_grounding pin, got %v", err)
		}
	})

	t.Run("nameless_web_search_without_provenance_rejects_nova_grounding", func(t *testing.T) {
		err := validateResponsesToolChoicePin(
			string(BedrockSystemToolNovaGrounding),
			[]schemas.ResponsesTool{{Type: schemas.ResponsesToolTypeWebSearch}},
			0,
		)
		if err == nil {
			t.Fatalf("expected direct web_search without Converse provenance to reject nova_grounding pin")
		}
	})

	t.Run("nameless_code_interpreter_matches_nova_code_interpreter_with_converse_provenance", func(t *testing.T) {
		err := validateResponsesToolChoicePin(
			string(BedrockSystemToolNovaCodeInterpreter),
			[]schemas.ResponsesTool{{Type: schemas.ResponsesToolTypeCodeInterpreter}},
			bedrockNovaSystemToolCodeInterpreter,
		)
		if err != nil {
			t.Fatalf("expected nameless code_interpreter with Converse provenance to match nova_code_interpreter pin, got %v", err)
		}
	})

	t.Run("nameless_code_interpreter_without_provenance_rejects_nova_code_interpreter", func(t *testing.T) {
		err := validateResponsesToolChoicePin(
			string(BedrockSystemToolNovaCodeInterpreter),
			[]schemas.ResponsesTool{{Type: schemas.ResponsesToolTypeCodeInterpreter}},
			0,
		)
		if err == nil {
			t.Fatalf("expected direct code_interpreter without Converse provenance to reject nova_code_interpreter pin")
		}
	})

	t.Run("nameless_web_search_rejects_unknown_pin", func(t *testing.T) {
		err := validateResponsesToolChoicePin(
			"nonexistent_tool",
			[]schemas.ResponsesTool{{Type: schemas.ResponsesToolTypeWebSearch}},
			bedrockNovaSystemToolGrounding,
		)
		if err == nil {
			t.Fatalf("expected unknown pin error, got nil")
		}
		if !strings.Contains(err.Error(), "nonexistent_tool") || !strings.Contains(err.Error(), "is not defined in tools") {
			t.Errorf("expected error to name nonexistent_tool, got %v", err)
		}
	})
}

func TestConvertToolConfigFromFiltered_CustomPin(t *testing.T) {
	model := "global.anthropic.claude-sonnet-4-6"
	caps := schemas.ResolveModelCaps(schemas.Bedrock, model)

	t.Run("unknown_pin_rejected", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		params := &schemas.ChatParameters{
			Tools: []schemas.ChatTool{
				{
					Type:   schemas.ChatToolTypeCustom,
					Custom: &schemas.ChatToolCustom{Name: "lookup"},
				},
			},
			ToolChoice: &schemas.ChatToolChoice{
				ChatToolChoiceStruct: &schemas.ChatToolChoiceStruct{
					Type:   schemas.ChatToolChoiceTypeCustom,
					Custom: &schemas.ChatToolChoiceCustom{Name: "lookupp"},
				},
			},
		}
		_, _, err := convertToolConfigFromFiltered(ctx, model, caps, params, params.Tools)
		if err == nil {
			t.Fatalf("expected error for unknown custom tool_choice pin, got nil")
		}
		if _, ok := providerUtils.AsBifrostBadRequestError(err); !ok {
			t.Errorf("expected a 400 invalid-request error, got %v", err)
		}
		if !strings.Contains(err.Error(), "lookupp") || !strings.Contains(err.Error(), "is not defined in tools") {
			t.Errorf("expected error to name the unknown tool, got %v", err)
		}
	})

	t.Run("valid_pin_preserved", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		params := &schemas.ChatParameters{
			Tools: []schemas.ChatTool{
				{
					Type:     schemas.ChatToolTypeFunction,
					Function: &schemas.ChatToolFunction{Name: "lookup", Parameters: &schemas.ToolFunctionParameters{Type: "object"}},
				},
			},
			ToolChoice: &schemas.ChatToolChoice{
				ChatToolChoiceStruct: &schemas.ChatToolChoiceStruct{
					Type:   schemas.ChatToolChoiceTypeCustom,
					Custom: &schemas.ChatToolChoiceCustom{Name: "lookup"},
				},
			},
		}
		toolConfig, _, err := convertToolConfigFromFiltered(ctx, model, caps, params, params.Tools)
		if err != nil {
			t.Fatalf("expected no error for valid custom pin, got %v", err)
		}
		if toolConfig == nil || toolConfig.ToolChoice == nil || toolConfig.ToolChoice.Tool == nil {
			t.Fatalf("expected tool_choice to pin lookup, got %+v", toolConfig)
		}
		if toolConfig.ToolChoice.Tool.Name != "lookup" {
			t.Errorf("expected ToolChoice.Tool.Name=lookup, got %q", toolConfig.ToolChoice.Tool.Name)
		}
	})

	t.Run("custom_tool_silent_drop", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		params := &schemas.ChatParameters{
			Tools: []schemas.ChatTool{
				{
					Type:   schemas.ChatToolTypeCustom,
					Custom: &schemas.ChatToolCustom{Name: "lookup"},
				},
			},
			ToolChoice: &schemas.ChatToolChoice{
				ChatToolChoiceStruct: &schemas.ChatToolChoiceStruct{
					Type:   schemas.ChatToolChoiceTypeCustom,
					Custom: &schemas.ChatToolChoiceCustom{Name: "lookup"},
				},
			},
		}
		toolConfig, _, err := convertToolConfigFromFiltered(ctx, model, caps, params, params.Tools)
		if err != nil {
			t.Fatalf("expected no error for valid custom pin on custom tool, got %v", err)
		}
		if toolConfig != nil && toolConfig.ToolChoice != nil {
			t.Errorf("expected silent drop of custom pin on unforwarded custom tool, got ToolChoice=%+v", toolConfig.ToolChoice)
		}
	})

	t.Run("stripped_server_tool_silent_drop", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		params := &schemas.ChatParameters{
			Tools: []schemas.ChatTool{
				{
					Type:     schemas.ChatToolTypeFunction,
					Function: &schemas.ChatToolFunction{Name: "get_weather", Parameters: &schemas.ToolFunctionParameters{Type: "object"}},
				},
				{Type: schemas.ChatToolType("web_search_20260209"), Name: "web_search"},
			},
			ToolChoice: &schemas.ChatToolChoice{
				ChatToolChoiceStruct: &schemas.ChatToolChoiceStruct{
					Type:   schemas.ChatToolChoiceTypeCustom,
					Custom: &schemas.ChatToolChoiceCustom{Name: "web_search"},
				},
			},
		}
		filtered := []schemas.ChatTool{params.Tools[0]}
		toolConfig, _, err := convertToolConfigFromFiltered(ctx, model, caps, params, filtered)
		if err != nil {
			t.Fatalf("expected no error for pinned-but-stripped tool, got %v", err)
		}
		if toolConfig == nil {
			t.Fatalf("expected ToolConfig, got nil")
		}
		if toolConfig.ToolChoice != nil {
			t.Errorf("expected silent drop of the stripped custom pin, got ToolChoice=%+v", toolConfig.ToolChoice)
		}
	})
}

func TestToBedrockResponsesRequest_CustomPin(t *testing.T) {
	model := "global.anthropic.claude-sonnet-4-6"

	t.Run("unknown_pin_rejected", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		req := &schemas.BifrostResponsesRequest{
			Provider: schemas.Bedrock,
			Model:    model,
			Input:    []schemas.ResponsesMessage{glmUserMessage("Run lookup")},
			Params: &schemas.ResponsesParameters{
				Tools: []schemas.ResponsesTool{
					{
						Type:                schemas.ResponsesToolTypeCustom,
						Name:                schemas.Ptr("lookup"),
						ResponsesToolCustom: &schemas.ResponsesToolCustom{},
					},
				},
				ToolChoice: &schemas.ResponsesToolChoice{
					ResponsesToolChoiceStruct: &schemas.ResponsesToolChoiceStruct{
						Type: schemas.ResponsesToolChoiceTypeCustom,
						Name: schemas.Ptr("lookupp"),
					},
				},
			},
		}
		_, err := ToBedrockResponsesRequest(ctx, req)
		if err == nil {
			t.Fatalf("expected error for unknown custom tool_choice pin, got nil")
		}
		if _, ok := providerUtils.AsBifrostBadRequestError(err); !ok {
			t.Errorf("expected a 400 invalid-request error, got %v", err)
		}
		if !strings.Contains(err.Error(), "lookupp") || !strings.Contains(err.Error(), "is not defined in tools") {
			t.Errorf("expected error to name the unknown tool, got %v", err)
		}
	})

	t.Run("valid_pin_preserved", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		req := &schemas.BifrostResponsesRequest{
			Provider: schemas.Bedrock,
			Model:    model,
			Input:    []schemas.ResponsesMessage{glmUserMessage("Run lookup")},
			Params: &schemas.ResponsesParameters{
				Tools: []schemas.ResponsesTool{
					{
						Type:                  schemas.ResponsesToolTypeFunction,
						Name:                  schemas.Ptr("lookup"),
						ResponsesToolFunction: &schemas.ResponsesToolFunction{Parameters: &schemas.ToolFunctionParameters{Type: "object"}},
					},
				},
				ToolChoice: &schemas.ResponsesToolChoice{
					ResponsesToolChoiceStruct: &schemas.ResponsesToolChoiceStruct{
						Type: schemas.ResponsesToolChoiceTypeCustom,
						Name: schemas.Ptr("lookup"),
					},
				},
			},
		}
		bedrockReq, err := ToBedrockResponsesRequest(ctx, req)
		if err != nil {
			t.Fatalf("expected no error for valid custom pin, got %v", err)
		}
		if bedrockReq.ToolConfig == nil || bedrockReq.ToolConfig.ToolChoice == nil || bedrockReq.ToolConfig.ToolChoice.Tool == nil {
			t.Fatalf("expected tool_choice to pin lookup, got %+v", bedrockReq.ToolConfig)
		}
		if bedrockReq.ToolConfig.ToolChoice.Tool.Name != "lookup" {
			t.Errorf("expected ToolChoice.Tool.Name=lookup, got %q", bedrockReq.ToolConfig.ToolChoice.Tool.Name)
		}
	})

	t.Run("stripped_server_tool_silent_drop", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		req := &schemas.BifrostResponsesRequest{
			Provider: schemas.Bedrock,
			Model:    model,
			Input:    []schemas.ResponsesMessage{glmUserMessage("Search")},
			Params: &schemas.ResponsesParameters{
				Tools: []schemas.ResponsesTool{
					{
						Type:                  schemas.ResponsesToolTypeFunction,
						Name:                  schemas.Ptr("get_weather"),
						ResponsesToolFunction: &schemas.ResponsesToolFunction{Parameters: &schemas.ToolFunctionParameters{Type: "object"}},
					},
					{Type: schemas.ResponsesToolType("web_search_20260209"), Name: schemas.Ptr("web_search")},
				},
				ToolChoice: &schemas.ResponsesToolChoice{
					ResponsesToolChoiceStruct: &schemas.ResponsesToolChoiceStruct{
						Type: schemas.ResponsesToolChoiceTypeCustom,
						Name: schemas.Ptr("web_search"),
					},
				},
			},
		}
		bedrockReq, err := ToBedrockResponsesRequest(ctx, req)
		if err != nil {
			t.Fatalf("expected no error for pinned-but-stripped tool, got %v", err)
		}
		if bedrockReq.ToolConfig != nil && bedrockReq.ToolConfig.ToolChoice != nil {
			t.Errorf("expected silent drop of the stripped custom pin, got ToolChoice=%+v", bedrockReq.ToolConfig.ToolChoice)
		}
	})
}

func TestToBedrockResponsesRequest_DirectWebSearchRejectsNovaPin(t *testing.T) {
	tests := []struct {
		name     string
		toolType schemas.ResponsesToolType
		pinName  string
	}{
		{
			name:     "direct_web_search_rejects_nova_grounding_pin",
			toolType: schemas.ResponsesToolTypeWebSearch,
			pinName:  string(BedrockSystemToolNovaGrounding),
		},
		{
			name:     "direct_code_interpreter_rejects_nova_code_interpreter_pin",
			toolType: schemas.ResponsesToolTypeCodeInterpreter,
			pinName:  string(BedrockSystemToolNovaCodeInterpreter),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			bifrostReq := &schemas.BifrostResponsesRequest{
				Model: "amazon.nova-pro-v1:0",
				Input: []schemas.ResponsesMessage{
					{
						Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
						Content: &schemas.ResponsesMessageContent{
							ContentStr: schemas.Ptr("hello"),
						},
					},
				},
				Params: &schemas.ResponsesParameters{
					Tools: []schemas.ResponsesTool{
						{Type: tt.toolType},
					},
					ToolChoice: &schemas.ResponsesToolChoice{
						ResponsesToolChoiceStruct: &schemas.ResponsesToolChoiceStruct{
							Type: schemas.ResponsesToolChoiceTypeFunction,
							Name: schemas.Ptr(tt.pinName),
						},
					},
				},
			}
			_, err := ToBedrockResponsesRequest(ctx, bifrostReq)
			if err == nil {
				t.Fatalf("expected 400 error rejecting pin %q on direct %s request, got nil", tt.pinName, tt.toolType)
			}
			if _, ok := providerUtils.AsBifrostBadRequestError(err); !ok {
				t.Fatalf("expected 400 BifrostBadRequestError, got %T: %v", err, err)
			}
			if !strings.Contains(err.Error(), tt.pinName) {
				t.Fatalf("expected error to name %q, got %v", tt.pinName, err)
			}
		})
	}
}

func TestToBedrockResponsesRequest_MCPToolDoesNotBypassPinValidation(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	req := &schemas.BifrostResponsesRequest{
		Model: "anthropic.claude-sonnet-4-5-20250929-v1:0",
		Input: []schemas.ResponsesMessage{
			{
				Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
				Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hi")},
			},
		},
		Params: &schemas.ResponsesParameters{
			Tools: []schemas.ResponsesTool{
				{
					Type:                  schemas.ResponsesToolTypeFunction,
					Name:                  schemas.Ptr("lookup"),
					ResponsesToolFunction: &schemas.ResponsesToolFunction{},
				},
				{
					Type: schemas.ResponsesToolTypeMCP,
				},
			},
			ToolChoice: &schemas.ResponsesToolChoice{
				ResponsesToolChoiceStruct: &schemas.ResponsesToolChoiceStruct{
					Type: schemas.ResponsesToolChoiceTypeFunction,
					Name: schemas.Ptr("lookupp"),
				},
			},
		},
	}
	_, err := ToBedrockResponsesRequest(ctx, req)
	if err == nil {
		t.Fatalf("expected 400 error for unmatched pin 'lookupp' even with nameless mcp tool, got nil")
	}
	if _, ok := providerUtils.AsBifrostBadRequestError(err); !ok {
		t.Fatalf("expected 400 BifrostBadRequestError, got %T: %v", err, err)
	}
	if !strings.Contains(err.Error(), "lookupp") {
		t.Fatalf("expected error to name 'lookupp', got %v", err)
	}
}

func TestToBedrockResponsesRequest_ToolSearchDoesNotBypassPinValidation(t *testing.T) {
	baseInput := []schemas.ResponsesMessage{
		{
			Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
			Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hi")},
		},
	}

	t.Run("nameless_tool_search_with_typo_pin_400s", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		req := &schemas.BifrostResponsesRequest{
			Model: "anthropic.claude-sonnet-4-5-20250929-v1:0",
			Input: baseInput,
			Params: &schemas.ResponsesParameters{
				Tools: []schemas.ResponsesTool{
					{
						Type:                  schemas.ResponsesToolTypeFunction,
						Name:                  schemas.Ptr("lookup"),
						ResponsesToolFunction: &schemas.ResponsesToolFunction{},
					},
					{
						Type: schemas.ResponsesToolTypeToolSearch,
					},
				},
				ToolChoice: &schemas.ResponsesToolChoice{
					ResponsesToolChoiceStruct: &schemas.ResponsesToolChoiceStruct{
						Type: schemas.ResponsesToolChoiceTypeFunction,
						Name: schemas.Ptr("lookupp"),
					},
				},
			},
		}
		_, err := ToBedrockResponsesRequest(ctx, req)
		if err == nil {
			t.Fatalf("expected 400 error for unmatched pin 'lookupp' with nameless tool_search, got nil")
		}
		if _, ok := providerUtils.AsBifrostBadRequestError(err); !ok {
			t.Fatalf("expected 400 BifrostBadRequestError, got %T: %v", err, err)
		}
		if !strings.Contains(err.Error(), "lookupp") {
			t.Fatalf("expected error to name 'lookupp', got %v", err)
		}
	})

	t.Run("nameless_tool_search_with_valid_pin_passes", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		req := &schemas.BifrostResponsesRequest{
			Model: "anthropic.claude-sonnet-4-5-20250929-v1:0",
			Input: baseInput,
			Params: &schemas.ResponsesParameters{
				Tools: []schemas.ResponsesTool{
					{
						Type:                  schemas.ResponsesToolTypeFunction,
						Name:                  schemas.Ptr("lookup"),
						ResponsesToolFunction: &schemas.ResponsesToolFunction{},
					},
					{
						Type: schemas.ResponsesToolTypeToolSearch,
					},
				},
				ToolChoice: &schemas.ResponsesToolChoice{
					ResponsesToolChoiceStruct: &schemas.ResponsesToolChoiceStruct{
						Type: schemas.ResponsesToolChoiceTypeFunction,
						Name: schemas.Ptr("lookup"),
					},
				},
			},
		}
		bedrockReq, err := ToBedrockResponsesRequest(ctx, req)
		if err != nil {
			t.Fatalf("expected no error for valid pin 'lookup' with nameless tool_search, got %v", err)
		}
		if bedrockReq.ToolConfig == nil || bedrockReq.ToolConfig.ToolChoice == nil || bedrockReq.ToolConfig.ToolChoice.Tool == nil {
			t.Fatalf("expected toolChoice.tool to be set, got %+v", bedrockReq.ToolConfig)
		}
		if bedrockReq.ToolConfig.ToolChoice.Tool.Name != "lookup" {
			t.Fatalf("expected toolChoice.tool.name 'lookup', got %q", bedrockReq.ToolConfig.ToolChoice.Tool.Name)
		}
	})

	t.Run("named_tool_search_variant_pin_silently_dropped", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		req := &schemas.BifrostResponsesRequest{
			Model: "anthropic.claude-sonnet-4-5-20250929-v1:0",
			Input: baseInput,
			Params: &schemas.ResponsesParameters{
				Tools: []schemas.ResponsesTool{
					{
						Type:                  schemas.ResponsesToolTypeFunction,
						Name:                  schemas.Ptr("lookup"),
						ResponsesToolFunction: &schemas.ResponsesToolFunction{},
					},
					{
						Type: schemas.ResponsesToolTypeToolSearch,
						Name: schemas.Ptr("tool_search_tool_regex"),
					},
				},
				ToolChoice: &schemas.ResponsesToolChoice{
					ResponsesToolChoiceStruct: &schemas.ResponsesToolChoiceStruct{
						Type: schemas.ResponsesToolChoiceTypeFunction,
						Name: schemas.Ptr("tool_search_tool_regex"),
					},
				},
			},
		}
		bedrockReq, err := ToBedrockResponsesRequest(ctx, req)
		if err != nil {
			t.Fatalf("expected no error for pinned-but-filtered tool_search variant, got %v", err)
		}
		if bedrockReq.ToolConfig != nil && bedrockReq.ToolConfig.ToolChoice != nil {
			t.Fatalf("expected silent drop of filtered tool_search_tool_regex pin, got %+v", bedrockReq.ToolConfig.ToolChoice)
		}
	})

	t.Run("unknown_nameless_tool_lenient_preserved", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		req := &schemas.BifrostResponsesRequest{
			Model: "anthropic.claude-sonnet-4-5-20250929-v1:0",
			Input: baseInput,
			Params: &schemas.ResponsesParameters{
				Tools: []schemas.ResponsesTool{
					{
						Type:                  schemas.ResponsesToolTypeFunction,
						Name:                  schemas.Ptr("lookup"),
						ResponsesToolFunction: &schemas.ResponsesToolFunction{},
					},
					{
						Type: schemas.ResponsesToolType("custom_unknown_type"),
					},
				},
				ToolChoice: &schemas.ResponsesToolChoice{
					ResponsesToolChoiceStruct: &schemas.ResponsesToolChoiceStruct{
						Type: schemas.ResponsesToolChoiceTypeFunction,
						Name: schemas.Ptr("lookupp"),
					},
				},
			},
		}
		bedrockReq, err := ToBedrockResponsesRequest(ctx, req)
		if err != nil {
			t.Fatalf("expected lenient pass for unknown nameless tool type, got %v", err)
		}
		if bedrockReq.ToolConfig != nil && bedrockReq.ToolConfig.ToolChoice != nil {
			t.Fatalf("expected silent drop of unmatched pin under unknown-type leniency, got %+v", bedrockReq.ToolConfig.ToolChoice)
		}
	})
}

func TestCollectResponsesToolNames_SkipsNamelessToolSearch(t *testing.T) {
	t.Run("nameless_tool_search_keeps_allHaveNames_true", func(t *testing.T) {
		names, allHaveNames := collectResponsesToolNames([]schemas.ResponsesTool{
			{
				Type:                  schemas.ResponsesToolTypeFunction,
				Name:                  schemas.Ptr("lookup"),
				ResponsesToolFunction: &schemas.ResponsesToolFunction{},
			},
			{
				Type: schemas.ResponsesToolTypeToolSearch,
			},
		})
		if !allHaveNames {
			t.Fatalf("expected allHaveNames=true when only nameless tool is tool_search")
		}
		if len(names) != 1 || names[0] != "lookup" {
			t.Fatalf("expected names=[lookup], got %v", names)
		}
		err := validateResponsesToolChoicePinNames("lookupp", names, allHaveNames, 0)
		if err == nil {
			t.Fatalf("expected 400 error for unmatched pin 'lookupp', got nil")
		}
		if _, ok := providerUtils.AsBifrostBadRequestError(err); !ok {
			t.Fatalf("expected 400 BifrostBadRequestError, got %T: %v", err, err)
		}
	})

	t.Run("named_tool_search_variant_preserved", func(t *testing.T) {
		names, allHaveNames := collectResponsesToolNames([]schemas.ResponsesTool{
			{
				Type: schemas.ResponsesToolTypeToolSearch,
				Name: schemas.Ptr("tool_search_tool_regex"),
			},
		})
		if !allHaveNames {
			t.Fatalf("expected allHaveNames=true")
		}
		if len(names) != 1 || names[0] != "tool_search_tool_regex" {
			t.Fatalf("expected names=[tool_search_tool_regex], got %v", names)
		}
	})

	t.Run("unknown_nameless_tool_sets_allHaveNames_false", func(t *testing.T) {
		_, allHaveNames := collectResponsesToolNames([]schemas.ResponsesTool{
			{
				Type: schemas.ResponsesToolType("custom_unknown_type"),
			},
		})
		if allHaveNames {
			t.Fatalf("expected allHaveNames=false for unknown nameless tool")
		}
	})
}

func TestCollectResponsesToolNames_NamedNamespaceCustomMembers(t *testing.T) {
	t.Run("named_namespace_custom_member_collected_bare_and_qualified", func(t *testing.T) {
		tools := []schemas.ResponsesTool{
			{
				Type: schemas.ResponsesToolTypeNamespace,
				Name: schemas.Ptr("shell"),
				ResponsesToolNamespace: &schemas.ResponsesToolNamespace{
					Tools: []schemas.ResponsesTool{
						{
							Type:                schemas.ResponsesToolTypeCustom,
							Name:                schemas.Ptr("run"),
							ResponsesToolCustom: &schemas.ResponsesToolCustom{},
						},
					},
				},
			},
		}
		limit := providerUtils.ResolveToolNameLimit(nil, schemas.Bedrock, "global.anthropic.claude-sonnet-4-6")
		names, allHaveNames := providerUtils.CollectResponsesToolNames(tools, limit)
		if !allHaveNames {
			t.Fatalf("expected allHaveNames=true")
		}
		if len(names) != 2 || names[0] != "run" || names[1] != "shell__run" {
			t.Fatalf("expected [run shell__run], got %v", names)
		}
		if err := validateResponsesToolChoicePinNames("shell", names, allHaveNames, 0); err == nil {
			t.Fatalf("expected 400 error for container name 'shell', got nil")
		}
		bareNames, bareAll := collectResponsesToolNames(tools)
		if !bareAll || len(bareNames) != 1 || bareNames[0] != "run" {
			t.Fatalf("expected [run] without limit, got %v (all=%v)", bareNames, bareAll)
		}
	})

	t.Run("default_functions_namespace_custom_member_collected_verbatim", func(t *testing.T) {
		names, allHaveNames := collectResponsesToolNames([]schemas.ResponsesTool{
			{
				Type: schemas.ResponsesToolTypeNamespace,
				Name: schemas.Ptr("functions"),
				ResponsesToolNamespace: &schemas.ResponsesToolNamespace{
					Tools: []schemas.ResponsesTool{
						{
							Type:                schemas.ResponsesToolTypeCustom,
							Name:                schemas.Ptr("run"),
							ResponsesToolCustom: &schemas.ResponsesToolCustom{},
						},
					},
				},
			},
		})
		if !allHaveNames {
			t.Fatalf("expected allHaveNames=true")
		}
		if len(names) != 1 || names[0] != "run" {
			t.Fatalf("expected [run], got %v", names)
		}
	})
}

func TestConvertToolConfigFromFiltered_MCPToolsetDoesNotBypassPinValidation(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	model := "global.anthropic.claude-sonnet-4-6"
	caps := schemas.ResolveModelCaps(schemas.Bedrock, model)

	lookupTool := schemas.ChatTool{
		Type: schemas.ChatToolTypeFunction,
		Function: &schemas.ChatToolFunction{
			Name:        "lookup",
			Description: schemas.Ptr("Lookup"),
			Parameters:  &schemas.ToolFunctionParameters{Type: "object"},
		},
	}

	t.Run("nameless_mcp_toolset_with_typo_pin_400s", func(t *testing.T) {
		params := &schemas.ChatParameters{
			Tools: []schemas.ChatTool{
				lookupTool,
				{
					Type:          schemas.ChatToolType("mcp_toolset"),
					MCPServerName: "notion",
				},
			},
			ToolChoice: &schemas.ChatToolChoice{
				ChatToolChoiceStruct: &schemas.ChatToolChoiceStruct{
					Type:     schemas.ChatToolChoiceTypeFunction,
					Function: &schemas.ChatToolChoiceFunction{Name: "lookupp"},
				},
			},
		}
		_, _, err := convertToolConfigFromFiltered(ctx, model, caps, params, []schemas.ChatTool{lookupTool})
		if err == nil {
			t.Fatalf("expected 400 error for unmatched pin 'lookupp' alongside nameless mcp_toolset, got nil")
		}
		if _, ok := providerUtils.AsBifrostBadRequestError(err); !ok {
			t.Fatalf("expected 400 BifrostBadRequestError, got %T: %v", err, err)
		}
		if !strings.Contains(err.Error(), "lookupp") {
			t.Fatalf("expected error to mention 'lookupp', got %v", err)
		}
	})

	t.Run("explicit_name_mcp_toolset_matches", func(t *testing.T) {
		params := &schemas.ChatParameters{
			Tools: []schemas.ChatTool{
				lookupTool,
				{
					Type:          schemas.ChatToolType("mcp_toolset"),
					Name:          "my_mcp",
					MCPServerName: "notion",
				},
			},
			ToolChoice: &schemas.ChatToolChoice{
				ChatToolChoiceStruct: &schemas.ChatToolChoiceStruct{
					Type:     schemas.ChatToolChoiceTypeFunction,
					Function: &schemas.ChatToolChoiceFunction{Name: "my_mcp"},
				},
			},
		}
		cfg, _, err := convertToolConfigFromFiltered(ctx, model, caps, params, []schemas.ChatTool{lookupTool})
		if err != nil {
			t.Fatalf("expected explicit-name mcp_toolset pin to pass validation, got %v", err)
		}
		if cfg != nil && cfg.ToolChoice != nil {
			t.Fatalf("expected reconciliation to drop unsendable mcp_toolset pin, got %+v", cfg.ToolChoice)
		}
	})

	t.Run("unknown_nameless_tool_keeps_leniency", func(t *testing.T) {
		params := &schemas.ChatParameters{
			Tools: []schemas.ChatTool{
				lookupTool,
				{
					Type: schemas.ChatToolType("some_unknown_tool"),
				},
			},
			ToolChoice: &schemas.ChatToolChoice{
				ChatToolChoiceStruct: &schemas.ChatToolChoiceStruct{
					Type:     schemas.ChatToolChoiceTypeFunction,
					Function: &schemas.ChatToolChoiceFunction{Name: "lookupp"},
				},
			},
		}
		cfg, _, err := convertToolConfigFromFiltered(ctx, model, caps, params, []schemas.ChatTool{lookupTool})
		if err != nil {
			t.Fatalf("expected lenient pass for unknown nameless tool type, got %v", err)
		}
		if cfg != nil && cfg.ToolChoice != nil {
			t.Fatalf("expected silent drop of unmatched pin under unknown-type leniency, got %+v", cfg.ToolChoice)
		}
	})
}
