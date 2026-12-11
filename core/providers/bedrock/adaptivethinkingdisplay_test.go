package bedrock

import (
	"context"
	"fmt"
	"maps"
	"strings"
	"testing"

	"github.com/bytedance/sonic"
	"github.com/maximhq/bifrost/core/providers/anthropic"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/tidwall/gjson"
)

// Opus 4.7 rejects `thinking.type: "enabled"` with a 400, so convertChatParameters
// rewrites every reasoning request for these models to `thinking.type: "adaptive"`.
// See "Extended thinking" -> "Migrating to adaptive thinking":
// https://platform.claude.com/docs/en/build-with-claude/extended-thinking
//
//	"You are moving to Claude Opus 4.7, Claude Opus 4.8, Claude Opus 5, Claude
//	 Sonnet 5, Claude Fable 5, or Claude Mythos 5, where `type: "enabled"`
//	 returns a 400 error."
//
// The rewrite is correct, but it has two arms and only one of them sets
// thinking.display. Without display, an adaptive-only model produces no visible
// thinking blocks, so the caller's reasoning request is silently swallowed.
//
// Caught by harness folder "47.6.2 Reasoning streaming", cell
// 47.6.2.F /genai :generateContent -> bedrock/global.anthropic.claude-opus-4-7.
// A genai request carrying thinkingConfig.thinkingBudget maps to
// Reasoning.MaxTokens, lands on the budget arm, and streams back zero
// {"thought":true} parts. The same request expressed as thinkingLevel maps to
// Reasoning.Effort, lands on the effort arm, and streams thinking normally.
const adaptiveOnlyModel = "global.anthropic.claude-opus-4-7"

// thinkingFields returns the `thinking` object convertChatParameters built, or
// fails the test if reasoning never made it into AdditionalModelRequestFields.
func thinkingFields(t *testing.T, reasoning *schemas.ChatReasoning) map[string]any {
	t.Helper()

	bifrostReq := &schemas.BifrostChatRequest{
		Model:  adaptiveOnlyModel,
		Params: &schemas.ChatParameters{Reasoning: reasoning},
	}
	bedrockReq := &BedrockConverseRequest{}
	if err := convertChatParameters(nil, bifrostReq, bedrockReq, schemas.ResolveModelCaps(schemas.Bedrock, adaptiveOnlyModel)); err != nil {
		t.Fatalf("convertChatParameters failed: %v", err)
	}
	if bedrockReq.AdditionalModelRequestFields == nil {
		t.Fatalf("expected AdditionalModelRequestFields to carry the thinking config, got nil")
	}
	raw, ok := bedrockReq.AdditionalModelRequestFields.Get("thinking")
	if !ok {
		t.Fatalf("expected a `thinking` field, got none")
	}
	thinking, ok := raw.(map[string]any)
	if !ok {
		t.Fatalf("expected `thinking` to be a map, got %T: %+v", raw, raw)
	}
	if got := thinking["type"]; got != "adaptive" {
		t.Fatalf("expected thinking.type \"adaptive\" on an adaptive-only model, got %v", got)
	}
	return thinking
}

// TestConvertChatParameters_AdaptiveBudgetSetsDisplay pins the bug: the budget
// arm must default display to "summarized" exactly as the effort arm does.
func TestConvertChatParameters_AdaptiveBudgetSetsDisplay(t *testing.T) {
	thinking := thinkingFields(t, &schemas.ChatReasoning{
		MaxTokens: schemas.Ptr(1024),
	})

	if got, ok := thinking["display"]; !ok || got != "summarized" {
		t.Errorf("budget arm dropped thinking.display: want \"summarized\", got %v (present=%v).\n"+
			"Without it the model returns no visible thinking blocks, so a caller-requested\n"+
			"reasoning budget is silently discarded. Full thinking config: %+v",
			got, ok, thinking)
	}
}

// TestConvertChatParameters_AdaptiveEffortSetsDisplay is the control. It passes
// today and documents the behaviour the budget arm is supposed to match; if this
// ever regresses, the two arms are wrong in the same way rather than differently.
func TestConvertChatParameters_AdaptiveEffortSetsDisplay(t *testing.T) {
	thinking := thinkingFields(t, &schemas.ChatReasoning{
		Effort: schemas.Ptr("medium"),
	})

	if got, ok := thinking["display"]; !ok || got != "summarized" {
		t.Errorf("effort arm dropped thinking.display: want \"summarized\", got %v (present=%v)", got, ok)
	}
}

// TestConvertChatParameters_AdaptiveBudgetHonoursExplicitDisplay guards the fix
// against overreach: defaulting display must not clobber a caller who explicitly
// asked for "omitted".
func TestConvertChatParameters_AdaptiveBudgetHonoursExplicitDisplay(t *testing.T) {
	thinking := thinkingFields(t, &schemas.ChatReasoning{
		MaxTokens: schemas.Ptr(1024),
		Display:   schemas.Ptr("omitted"),
	})

	if got := thinking["display"]; got != "omitted" {
		t.Errorf("explicit thinking.display was not honoured: want \"omitted\", got %v", got)
	}
}

// The Responses converter carries its own copy of the same translation, and the
// /genai drop-in routes through it rather than through convertChatParameters —
// GeminiGenerationRequest.convertGenerationConfigToResponsesParameters produces
// ResponsesParameters. That is the path harness cell 47.6.2.F actually exercises,
// so the display default has to hold on both converters or the fix misses the
// live traffic entirely.
//
// ResponsesParametersReasoning has no Display field; this surface expresses the
// same intent through Summary, which is why these cases drive Summary instead.
func responsesThinkingFields(t *testing.T, reasoning *schemas.ResponsesParametersReasoning) map[string]any {
	t.Helper()

	bifrostReq := &schemas.BifrostResponsesRequest{
		Model:  adaptiveOnlyModel,
		Params: &schemas.ResponsesParameters{Reasoning: reasoning},
	}
	bedrockReq, err := ToBedrockResponsesRequest(nil, bifrostReq)
	if err != nil {
		t.Fatalf("ToBedrockResponsesRequest failed: %v", err)
	}
	if bedrockReq.AdditionalModelRequestFields == nil {
		t.Fatalf("expected AdditionalModelRequestFields to carry the thinking config, got nil")
	}
	raw, ok := bedrockReq.AdditionalModelRequestFields.Get("thinking")
	if !ok {
		t.Fatalf("expected a `thinking` field, got none")
	}
	thinking, ok := raw.(map[string]any)
	if !ok {
		t.Fatalf("expected `thinking` to be a map, got %T: %+v", raw, raw)
	}
	if got := thinking["type"]; got != "adaptive" {
		t.Fatalf("expected thinking.type \"adaptive\" on an adaptive-only model, got %v", got)
	}
	return thinking
}

// TestToBedrockResponsesRequest_AdaptiveBudgetSetsDisplay is the Responses-side
// twin of TestConvertChatParameters_AdaptiveBudgetSetsDisplay, and the one that
// covers the path harness cell 47.6.2.F takes.
func TestToBedrockResponsesRequest_AdaptiveBudgetSetsDisplay(t *testing.T) {
	thinking := responsesThinkingFields(t, &schemas.ResponsesParametersReasoning{
		MaxTokens: schemas.Ptr(1024),
	})

	if got, ok := thinking["display"]; !ok || got != "summarized" {
		t.Errorf("budget arm dropped thinking.display: want \"summarized\", got %v (present=%v).\n"+
			"This is the converter /genai routes through, so without it cell 47.6.2.F\n"+
			"streams zero {\"thought\":true} parts. Full thinking config: %+v", got, ok, thinking)
	}
}

// TestToBedrockResponsesRequest_AdaptiveEffortSetsDisplay is the control: the
// effort arm of the same converter already defaulted display correctly.
func TestToBedrockResponsesRequest_AdaptiveEffortSetsDisplay(t *testing.T) {
	thinking := responsesThinkingFields(t, &schemas.ResponsesParametersReasoning{
		Effort: schemas.Ptr("medium"),
	})

	if got, ok := thinking["display"]; !ok || got != "summarized" {
		t.Errorf("effort arm dropped thinking.display: want \"summarized\", got %v (present=%v)", got, ok)
	}
}

// TestToBedrockResponsesRequest_AdaptiveBudgetHonoursSummaryNone guards against
// overreach on this surface too: Summary "none" is how a Responses caller asks
// for thinking to stay hidden, and defaulting must not override it.
func TestToBedrockResponsesRequest_AdaptiveBudgetHonoursSummaryNone(t *testing.T) {
	thinking := responsesThinkingFields(t, &schemas.ResponsesParametersReasoning{
		MaxTokens: schemas.Ptr(1024),
		Summary:   schemas.Ptr("none"),
	})

	if got := thinking["display"]; got != "omitted" {
		t.Errorf("summary \"none\" was not honoured: want display \"omitted\", got %v", got)
	}
}

// bedrockReasoningRequest builds the inbound side of the /bedrock drop-in: a
// Converse request carrying reasoning_config, as harness cell 47.6.2.G sends it.
func bedrockReasoningRequest(model string) *BedrockConverseRequest {
	fields := schemas.NewOrderedMap()
	fields.Set("reasoning_config", map[string]any{
		"type":          "enabled",
		"budget_tokens": 1024,
	})
	return &BedrockConverseRequest{
		ModelID:                      model,
		AdditionalModelRequestFields: fields,
		Messages: []BedrockMessage{{
			Role:    "user",
			Content: []BedrockContentBlock{{Text: schemas.Ptr("hi")}},
		}},
	}
}

// Converse has no reasoning-summary field and no reasoning-token field in usage,
// so an OpenAI reasoning model reached through /bedrock is never asked for
// summaries and returns nothing observable — a 200 with the caller's
// reasoning_config silently producing no reasoning at all. Cell
// 47.6.2.G /bedrock converse -> openai/o3-mini caught exactly that: every other
// provider emitted reasoningContent and o3-mini emitted none.
//
// Defaulting Summary mirrors the gemini drop-in, which does the same for the same
// reason in convertGenerationConfigToResponsesParameters.
func TestToBifrostResponsesRequest_DefaultsSummaryForOpenAI(t *testing.T) {
	req := bedrockReasoningRequest("openai/o3-mini")
	bifrostReq, err := req.ToBifrostResponsesRequest(nil)
	if err != nil {
		t.Fatalf("ToBifrostResponsesRequest failed: %v", err)
	}
	if bifrostReq.Params == nil || bifrostReq.Params.Reasoning == nil {
		t.Fatalf("expected reasoning params to survive the conversion, got %+v", bifrostReq.Params)
	}
	summary := bifrostReq.Params.Reasoning.Summary
	if summary == nil {
		t.Fatalf("reasoning.summary was not defaulted for an OpenAI model; without it " +
			"o3-mini returns no reasoning text and Converse has no reasoning-token field " +
			"to fall back on, so the reasoning request vanishes silently")
	}
	if *summary != "auto" {
		t.Errorf("expected reasoning.summary \"auto\", got %q", *summary)
	}
}

// The default must not fire for providers that already return reasoning content
// on their own — those all passed cell 47.6.2.G before this change, and asking
// for summaries there would be a behaviour change with no upside.
func TestToBifrostResponsesRequest_LeavesSummaryUnsetForAnthropic(t *testing.T) {
	req := bedrockReasoningRequest(adaptiveOnlyModel)
	bifrostReq, err := req.ToBifrostResponsesRequest(nil)
	if err != nil {
		t.Fatalf("ToBifrostResponsesRequest failed: %v", err)
	}
	if bifrostReq.Params == nil || bifrostReq.Params.Reasoning == nil {
		t.Fatalf("expected reasoning params to survive the conversion, got %+v", bifrostReq.Params)
	}
	if s := bifrostReq.Params.Reasoning.Summary; s != nil {
		t.Errorf("reasoning.summary should stay unset for a non-OpenAI model, got %q", *s)
	}
}

const betweenToolsModel = "global.anthropic.claude-sonnet-5-5"

// thinking:{type:"between_tools"} is a thinking type independent of effort: it is
// sent as-is on Sonnet 5.5 with the caller's effort, and never with display.
func TestConvertChatParameters_BetweenToolsKeepsEffort(t *testing.T) {
	bifrostReq := &schemas.BifrostChatRequest{
		Model: betweenToolsModel,
		Params: &schemas.ChatParameters{Reasoning: &schemas.ChatReasoning{
			Type:   schemas.Ptr("between_tools"),
			Effort: schemas.Ptr("medium"),
		}},
	}
	bedrockReq := &BedrockConverseRequest{}
	if err := convertChatParameters(nil, bifrostReq, bedrockReq, schemas.ResolveModelCaps(schemas.Bedrock, betweenToolsModel)); err != nil {
		t.Fatalf("convertChatParameters failed: %v", err)
	}
	assertBetweenToolsFields(t, bedrockReq, "medium")
}

func TestToBedrockResponsesRequest_BetweenToolsKeepsEffort(t *testing.T) {
	bedrockReq, err := ToBedrockResponsesRequest(nil, &schemas.BifrostResponsesRequest{
		Model: betweenToolsModel,
		Params: &schemas.ResponsesParameters{Reasoning: &schemas.ResponsesParametersReasoning{
			Type:   schemas.Ptr("between_tools"),
			Effort: schemas.Ptr("low"),
		}},
	})
	if err != nil {
		t.Fatalf("ToBedrockResponsesRequest failed: %v", err)
	}
	assertBetweenToolsFields(t, bedrockReq, "low")
}

// The /bedrock drop-in collapsed thinking:{type:"between_tools"} into effort
// "none", so Sonnet 5.5 ran full adaptive thinking and the effort was lost.
func TestToBifrostResponsesRequest_BetweenToolsKeepsTypeAndEffort(t *testing.T) {
	fields := schemas.NewOrderedMap()
	fields.Set("thinking", map[string]any{"type": "between_tools"})
	fields.Set("output_config", map[string]any{"effort": "medium"})
	req := &BedrockConverseRequest{
		ModelID:                      betweenToolsModel,
		AdditionalModelRequestFields: fields,
		Messages: []BedrockMessage{{
			Role:    "user",
			Content: []BedrockContentBlock{{Text: schemas.Ptr("hi")}},
		}},
	}
	bifrostReq, err := req.ToBifrostResponsesRequest(nil)
	if err != nil {
		t.Fatalf("ToBifrostResponsesRequest failed: %v", err)
	}
	reasoning := bifrostReq.Params.Reasoning
	if reasoning == nil || reasoning.Type == nil || *reasoning.Type != "between_tools" {
		t.Fatalf("reasoning.type = %+v, want \"between_tools\"", reasoning)
	}
	if reasoning.Effort == nil || *reasoning.Effort != "medium" {
		t.Errorf("reasoning.effort = %v, want \"medium\"", reasoning.Effort)
	}
}

func assertBetweenToolsFields(t *testing.T, bedrockReq *BedrockConverseRequest, wantEffort string) {
	t.Helper()
	if bedrockReq.AdditionalModelRequestFields == nil {
		t.Fatalf("expected AdditionalModelRequestFields to carry the thinking config, got nil")
	}
	raw, ok := bedrockReq.AdditionalModelRequestFields.Get("thinking")
	if !ok {
		t.Fatalf("expected a `thinking` field, got none")
	}
	thinking, ok := raw.(map[string]any)
	if !ok {
		t.Fatalf("expected `thinking` to be a map, got %T: %+v", raw, raw)
	}
	if got := thinking["type"]; got != "between_tools" {
		t.Errorf("thinking.type = %v, want \"between_tools\"", got)
	}
	if _, ok := thinking["display"]; ok {
		t.Errorf("between_tools rejects display, got %+v", thinking)
	}
	outputConfig, ok := bedrockReq.AdditionalModelRequestFields.Get("output_config")
	if !ok {
		t.Fatalf("output_config.effort was dropped")
	}
	oc, ok := outputConfig.(*schemas.OrderedMap)
	if !ok {
		t.Fatalf("expected output_config to be an OrderedMap, got %T", outputConfig)
	}
	if effort, _ := oc.Get("effort"); effort != wantEffort {
		t.Errorf("output_config.effort = %v, want %q", effort, wantEffort)
	}
}

// /anthropic/v1/messages -> bedrock/<claude> takes the typed Converse path (the
// raw Claude Code body is not forwarded on Converse), so the ingress mapping and
// the Converse egress must agree end to end.
func TestAnthropicIngressToConverse_BetweenTools(t *testing.T) {
	cases := []struct {
		model    string
		wantType string
	}{
		{betweenToolsModel, "between_tools"},
		{"global.anthropic.claude-sonnet-5", "disabled"},
	}
	for _, tc := range cases {
		t.Run(tc.model, func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			in := &anthropic.AnthropicMessageRequest{
				Model:     tc.model,
				MaxTokens: 64,
				Messages: []anthropic.AnthropicMessage{{
					Role:    anthropic.AnthropicMessageRoleUser,
					Content: anthropic.AnthropicContent{ContentStr: schemas.Ptr("hi")},
				}},
				Thinking:     &anthropic.AnthropicThinking{Type: "between_tools"},
				OutputConfig: &anthropic.AnthropicOutputConfig{Effort: schemas.Ptr("medium")},
			}
			bifrostReq := in.ToBifrostResponsesRequest(ctx)
			bifrostReq.Provider = schemas.Bedrock
			bedrockReq, err := ToBedrockResponsesRequest(ctx, bifrostReq)
			if err != nil {
				t.Fatalf("ToBedrockResponsesRequest failed: %v", err)
			}
			raw, ok := bedrockReq.AdditionalModelRequestFields.Get("thinking")
			if !ok {
				t.Fatalf("thinking dropped: the model runs full adaptive thinking")
			}
			if got := raw.(map[string]any)["type"]; got != tc.wantType {
				t.Errorf("thinking.type = %v, want %q", got, tc.wantType)
			}
			oc, _ := bedrockReq.AdditionalModelRequestFields.Get("output_config")
			if om, ok := oc.(*schemas.OrderedMap); !ok {
				t.Errorf("output_config.effort dropped, got %T", oc)
			} else if effort, _ := om.Get("effort"); effort != "medium" {
				t.Errorf("output_config.effort = %v, want \"medium\"", effort)
			}
		})
	}
}

// InvokeModel (compaction, safeguards, tool search) builds the native Anthropic
// body through the shared builder: typed from reasoning.type, or the caller's raw
// body on Claude Code passthrough, sanitised for Bedrock.
func TestInvokeBody_BetweenTools(t *testing.T) {
	provider := &BedrockProvider{}
	build := func(t *testing.T, model string, rawBody []byte, reasoning *schemas.ResponsesParametersReasoning) string {
		t.Helper()
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		req := &schemas.BifrostResponsesRequest{
			Provider: schemas.Bedrock,
			Model:    model,
			Input: []schemas.ResponsesMessage{{
				Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
				Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hi")},
			}},
			Params: &schemas.ResponsesParameters{MaxOutputTokens: schemas.Ptr(64), Reasoning: reasoning},
		}
		if rawBody != nil {
			ctx.SetValue(schemas.BifrostContextKeyUseRawRequestBody, true)
			req.RawRequestBody = rawBody
		}
		body, bifrostErr := anthropic.BuildAnthropicResponsesRequestBody(ctx, req, provider.invokeBuildConfig(model, false, true, nil))
		if bifrostErr != nil {
			t.Fatalf("build invoke body failed: %v", bifrostErr.Error.Message)
		}
		return providerUtils.GetJSONField(body, "thinking.type").String()
	}

	t.Run("typed", func(t *testing.T) {
		reasoning := &schemas.ResponsesParametersReasoning{Type: schemas.Ptr("between_tools"), Effort: schemas.Ptr("medium")}
		if got := build(t, betweenToolsModel, nil, reasoning); got != "between_tools" {
			t.Errorf("sonnet 5.5: thinking.type = %q, want \"between_tools\"", got)
		}
		if got := build(t, "global.anthropic.claude-sonnet-5", nil, reasoning); got != "disabled" {
			t.Errorf("sonnet 5: thinking.type = %q, want \"disabled\"", got)
		}
	})

	t.Run("raw_claude_code", func(t *testing.T) {
		raw := func(model string) []byte {
			return []byte(`{"model":"` + model + `","max_tokens":64,"messages":[{"role":"user","content":"hi"}],"thinking":{"type":"between_tools"}}`)
		}
		if got := build(t, betweenToolsModel, raw(betweenToolsModel), nil); got != "between_tools" {
			t.Errorf("sonnet 5.5: thinking.type = %q, want \"between_tools\"", got)
		}
		if got := build(t, "global.anthropic.claude-sonnet-5", raw("global.anthropic.claude-sonnet-5"), nil); got != "disabled" {
			t.Errorf("sonnet 5: thinking.type = %q, want \"disabled\"", got)
		}
	})
}

// Opus 5 rejects thinking:{type:"disabled"} above effort high, so the
// between_tools downgrade must omit thinking there instead.
func TestConvertChatParameters_BetweenToolsOpus5Xhigh(t *testing.T) {
	model := "global.anthropic.claude-opus-5"
	bifrostReq := &schemas.BifrostChatRequest{
		Model: model,
		Params: &schemas.ChatParameters{Reasoning: &schemas.ChatReasoning{
			Type:   schemas.Ptr("between_tools"),
			Effort: schemas.Ptr("xhigh"),
		}},
	}
	bedrockReq := &BedrockConverseRequest{}
	if err := convertChatParameters(nil, bifrostReq, bedrockReq, schemas.ResolveModelCaps(schemas.Bedrock, model)); err != nil {
		t.Fatalf("convertChatParameters failed: %v", err)
	}
	if raw, ok := bedrockReq.AdditionalModelRequestFields.Get("thinking"); ok {
		t.Errorf("thinking = %+v, want omitted: Opus 5 rejects disabled at xhigh", raw)
	}
}

// thinking.display "updates" needs its beta, and on Converse the beta rides in
// additionalModelRequestFields.anthropic_beta because Bedrock's edge consumes the outer
// header. Where the surface carries it the value is kept and the beta added; otherwise it
// degrades to "omitted" instead of the ValidationException "thinking.adaptive.display:
// Input should be 'summarized', 'omitted'".
func TestConvertChatParameters_DisplayUpdates(t *testing.T) {
	arms := map[string]*schemas.ChatReasoning{
		"effort arm": {Effort: new("medium"), Display: new("updates")},
		"budget arm": {MaxTokens: new(1024), Display: new("updates")},
	}
	for name, reasoning := range arms {
		for _, supported := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/supported=%v", name, supported), func(t *testing.T) {
				prev := anthropic.ProviderFeatures[schemas.Bedrock]
				features := prev
				features.ThinkingDisplayUpdates = supported
				anthropic.ProviderFeatures[schemas.Bedrock] = features
				t.Cleanup(func() { anthropic.ProviderFeatures[schemas.Bedrock] = prev })

				bifrostReq := &schemas.BifrostChatRequest{
					Model:  adaptiveOnlyModel,
					Params: &schemas.ChatParameters{Reasoning: reasoning},
				}
				bedrockReq := &BedrockConverseRequest{}
				if err := convertChatParameters(nil, bifrostReq, bedrockReq, schemas.ResolveModelCaps(schemas.Bedrock, adaptiveOnlyModel)); err != nil {
					t.Fatalf("convertChatParameters failed: %v", err)
				}
				raw, _ := bedrockReq.AdditionalModelRequestFields.Get("thinking")
				thinking, _ := raw.(map[string]any)
				wantDisplay := "omitted"
				if supported {
					wantDisplay = anthropic.AnthropicThinkingDisplayUpdates
				}
				if got := thinking["display"]; got != wantDisplay {
					t.Errorf("thinking.display = %v, want %q; thinking: %+v", got, wantDisplay, thinking)
				}
				betas, _ := bedrockReq.AdditionalModelRequestFields.Get("anthropic_beta")
				if got := strings.Contains(fmt.Sprint(betas), anthropic.AnthropicThinkingDisplayUpdatesBetaHeader); got != supported {
					t.Errorf("anthropic_beta carries %s = %v, want %v", anthropic.AnthropicThinkingDisplayUpdatesBetaHeader, got, supported)
				}
			})
		}
	}
}

// Bedrock takes "updates" with its beta on the adaptive-only generation only: Opus 4.6 (adaptive
// thinking) and the 4.5 generation (enabled thinking) reject it. The enabled branches also carry
// display, which they used to drop for every value, so a caller asking for hidden reasoning got the
// default summaries. "updates" on a model that does not take it degrades to "omitted" (the models
// that write no progress updates return the same thing); a datasheet row overrides either way.
func TestConvertChatParameters_DisplayModelGate(t *testing.T) {
	const (
		opus46   = "global.anthropic.claude-opus-4-6-v1"
		sonnet46 = "global.anthropic.claude-sonnet-4-6"
		opus45   = "global.anthropic.claude-opus-4-5-20251101-v1:0"
	)
	yes, no := true, false
	effort := &schemas.ChatReasoning{Effort: new("high")}
	budget := &schemas.ChatReasoning{MaxTokens: new(2048)}
	with := func(r *schemas.ChatReasoning, display string) *schemas.ChatReasoning {
		c := *r
		if display != "" {
			c.Display = new(display)
		}
		return &c
	}
	cases := []struct {
		name        string
		model       string
		reasoning   *schemas.ChatReasoning
		override    *bool
		wantType    string
		wantDisplay string // "" = display must be absent
		wantBeta    bool
	}{
		{"opus 4.6 adaptive, updates is omitted", opus46, with(effort, "updates"), nil, "adaptive", "omitted", false},
		{"opus 4.6 adaptive, row says yes", opus46, with(effort, "updates"), &yes, "adaptive", "updates", true},
		{"sonnet 4.6 enabled budget, updates is omitted", sonnet46, with(budget, "updates"), nil, "enabled", "omitted", false},
		{"sonnet 4.6 enabled budget, summarized forwarded", sonnet46, with(budget, "summarized"), nil, "enabled", "summarized", false},
		{"sonnet 4.6 enabled budget, omitted forwarded", sonnet46, with(budget, "omitted"), nil, "enabled", "omitted", false},
		{"sonnet 4.6 enabled budget, no display stays absent", sonnet46, with(budget, ""), nil, "enabled", "", false},
		{"sonnet 4.6 enabled budget, row says yes", sonnet46, with(budget, "updates"), &yes, "enabled", "updates", true},
		{"opus 4.5 enabled effort, updates is omitted", opus45, with(effort, "updates"), nil, "enabled", "omitted", false},
		{"opus 4.5 enabled effort, omitted forwarded", opus45, with(effort, "omitted"), nil, "enabled", "omitted", false},
		{"opus 4.5 enabled effort, no display stays absent", opus45, with(effort, ""), nil, "enabled", "", false},
		{"adaptive-only keeps updates", adaptiveOnlyModel, with(effort, "updates"), nil, "adaptive", "updates", true},
		{"adaptive-only, row says no", adaptiveOnlyModel, with(effort, "updates"), &no, "adaptive", "omitted", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			providerUtils.SetCapabilityResolver(func(p schemas.ModelProvider, m string) *schemas.ModelCapabilities {
				if tc.override != nil && p == schemas.Bedrock && m == tc.model {
					return &schemas.ModelCapabilities{SupportsThinkingDisplayUpdates: tc.override}
				}
				return nil
			})
			t.Cleanup(func() { providerUtils.SetCapabilityResolver(nil) })

			bifrostReq := &schemas.BifrostChatRequest{
				Model:  tc.model,
				Params: &schemas.ChatParameters{Reasoning: tc.reasoning, MaxCompletionTokens: new(4096)},
			}
			bedrockReq := &BedrockConverseRequest{}
			if err := convertChatParameters(nil, bifrostReq, bedrockReq, schemas.ResolveModelCaps(schemas.Bedrock, tc.model)); err != nil {
				t.Fatalf("convertChatParameters failed: %v", err)
			}
			raw, _ := bedrockReq.AdditionalModelRequestFields.Get("thinking")
			thinking, _ := raw.(map[string]any)
			if got := thinking["type"]; got != tc.wantType {
				t.Fatalf("thinking.type = %v, want %q; thinking: %+v", got, tc.wantType, thinking)
			}
			display, present := thinking["display"]
			if tc.wantDisplay == "" && present {
				t.Errorf("thinking.display = %v, want it absent", display)
			}
			if tc.wantDisplay != "" && display != tc.wantDisplay {
				t.Errorf("thinking.display = %v, want %q; thinking: %+v", display, tc.wantDisplay, thinking)
			}
			betas, _ := bedrockReq.AdditionalModelRequestFields.Get("anthropic_beta")
			if got := strings.Contains(fmt.Sprint(betas), anthropic.AnthropicThinkingDisplayUpdatesBetaHeader); got != tc.wantBeta {
				t.Errorf("anthropic_beta carries the updates beta = %v, want %v (anthropic_beta: %v)", got, tc.wantBeta, betas)
			}
		})
	}
}

// Haiku 5.5 on Converse takes the adaptive-only arm like the other 5.x models:
// reasoning.effort becomes adaptive thinking plus output_config.effort instead of
// a budget_tokens block, which Haiku 5.5 rejects.
func TestConvertChatParameters_Haiku55EffortIsAdaptive(t *testing.T) {
	const model = "global.anthropic.claude-haiku-5-5"
	bifrostReq := &schemas.BifrostChatRequest{
		Model:  model,
		Params: &schemas.ChatParameters{Reasoning: &schemas.ChatReasoning{Effort: schemas.Ptr("low")}},
	}
	bedrockReq := &BedrockConverseRequest{}
	if err := convertChatParameters(nil, bifrostReq, bedrockReq, schemas.ResolveModelCaps(schemas.Bedrock, model)); err != nil {
		t.Fatalf("convertChatParameters failed: %v", err)
	}
	if bedrockReq.AdditionalModelRequestFields == nil {
		t.Fatalf("expected AdditionalModelRequestFields to carry the thinking config, got nil")
	}
	raw, _ := bedrockReq.AdditionalModelRequestFields.Get("thinking")
	thinking, ok := raw.(map[string]any)
	if !ok || thinking["type"] != "adaptive" {
		t.Fatalf("thinking = %+v, want type \"adaptive\"", raw)
	}
	if _, ok := thinking["budget_tokens"]; ok {
		t.Errorf("budget_tokens sent to Haiku 5.5: %+v", thinking)
	}
	outputConfig, ok := bedrockReq.AdditionalModelRequestFields.Get("output_config")
	if !ok {
		t.Fatalf("output_config.effort was dropped")
	}
	oc, ok := outputConfig.(*schemas.OrderedMap)
	if !ok {
		t.Fatalf("expected output_config to be an OrderedMap, got %T", outputConfig)
	}
	if effort, _ := oc.Get("effort"); effort != "low" {
		t.Errorf("output_config.effort = %v, want \"low\"", effort)
	}
}

// thinking.block_binding (thinking-binding-controls-2026-08-01) reaches Bedrock on both
// APIs. Converse rebuilds the thinking object from the neutral reasoning shape, so the
// caller's binding is reattached from the native request and its beta rides in
// additionalModelRequestFields.anthropic_beta, where Bedrock's edge leaves it for the
// model. A thinking mode that cannot carry it, or a request that never set it, gets
// neither.
func TestAnthropicIngressToConverse_BlockBinding(t *testing.T) {
	const binding = "drop_block"
	cases := []struct {
		name     string
		model    string
		thinking *anthropic.AnthropicThinking
		want     bool
	}{
		{"adaptive carries it", "global.anthropic.claude-sonnet-5-5", &anthropic.AnthropicThinking{Type: "adaptive", BlockBinding: &anthropic.AnthropicThinkingBlockBinding{PrefixMismatchBehavior: new(binding)}}, true},
		{"enabled carries it", "global.anthropic.claude-sonnet-4-6", &anthropic.AnthropicThinking{Type: "enabled", BudgetTokens: new(2048), BlockBinding: &anthropic.AnthropicThinkingBlockBinding{PrefixMismatchBehavior: new(binding)}}, true},
		{"disabled drops it", "global.anthropic.claude-sonnet-4-6", &anthropic.AnthropicThinking{Type: "disabled", BlockBinding: &anthropic.AnthropicThinkingBlockBinding{PrefixMismatchBehavior: new(binding)}}, false},
		{"unset sends neither", "global.anthropic.claude-sonnet-5-5", &anthropic.AnthropicThinking{Type: "adaptive"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			in := &anthropic.AnthropicMessageRequest{
				Model:     tc.model,
				MaxTokens: 4096,
				Messages: []anthropic.AnthropicMessage{{
					Role:    anthropic.AnthropicMessageRoleUser,
					Content: anthropic.AnthropicContent{ContentStr: schemas.Ptr("hi")},
				}},
				Thinking: tc.thinking,
			}
			if tc.thinking.Type == "adaptive" {
				in.OutputConfig = &anthropic.AnthropicOutputConfig{Effort: schemas.Ptr("medium")}
			}
			bifrostReq := in.ToBifrostResponsesRequest(ctx)
			bifrostReq.Provider = schemas.Bedrock
			bedrockReq, err := ToBedrockResponsesRequest(ctx, bifrostReq)
			if err != nil {
				t.Fatalf("ToBedrockResponsesRequest failed: %v", err)
			}
			var thinking map[string]any
			if bedrockReq.AdditionalModelRequestFields != nil {
				raw, _ := bedrockReq.AdditionalModelRequestFields.Get("thinking")
				thinking, _ = raw.(map[string]any)
			}
			got, present := thinking["block_binding"]
			if present != tc.want {
				t.Fatalf("thinking.block_binding present = %v, want %v; thinking: %+v", present, tc.want, thinking)
			}
			if tc.want {
				if fmt.Sprint(got) != fmt.Sprint(map[string]any{"prefix_mismatch_behavior": binding}) {
					t.Errorf("thinking.block_binding = %v, want prefix_mismatch_behavior %q", got, binding)
				}
			}
			var betas any
			if bedrockReq.AdditionalModelRequestFields != nil {
				betas, _ = bedrockReq.AdditionalModelRequestFields.Get("anthropic_beta")
			}
			if hasBeta := strings.Contains(fmt.Sprint(betas), anthropic.AnthropicThinkingBindingControlsBetaHeader); hasBeta != tc.want {
				t.Errorf("anthropic_beta carries %s = %v, want %v (anthropic_beta: %v)", anthropic.AnthropicThinkingBindingControlsBetaHeader, hasBeta, tc.want, betas)
			}
		})
	}
}

// TestConverseCallerBlockBinding pins that a caller's thinking.block_binding reaches Converse on
// every route that is not the native Anthropic one, with the beta it needs: from the neutral
// reasoning.block_binding (/v1/responses, /v1/chat/completions, the Go SDK) whatever the
// passthrough setting, and from a Converse client's own additionalModelRequestFields.thinking,
// which the reasoning conversion used to drop and now carries on the neutral field the drop_block
// retry reads. A thinking mode that takes no binding gets none.
func TestConverseCallerBlockBinding(t *testing.T) {
	const sonnet55 = "global.anthropic.claude-sonnet-5-5"
	sent := func(t *testing.T, req *BedrockConverseRequest) (string, bool) {
		t.Helper()
		if req == nil || req.AdditionalModelRequestFields == nil {
			return "", false
		}
		raw, _ := req.AdditionalModelRequestFields.Get("thinking")
		thinking, _ := raw.(map[string]any)
		bb, _ := thinking["block_binding"].(map[string]any)
		v, _ := bb["prefix_mismatch_behavior"].(string)
		betas, _ := req.AdditionalModelRequestFields.Get("anthropic_beta")
		return v, strings.Contains(fmt.Sprint(betas), anthropic.AnthropicThinkingBindingControlsBetaHeader)
	}
	check := func(t *testing.T, out *BedrockConverseRequest, err error, want string) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		got, beta := sent(t, out)
		if got != want || beta != (want != "") {
			t.Fatalf("block_binding = %q, beta = %v; want %q with beta %v", got, beta, want, want != "")
		}
	}
	binding := &schemas.ReasoningBlockBinding{PrefixMismatchBehavior: schemas.Ptr("error")}
	input := []schemas.ResponsesMessage{{Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser), Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hi")}}}

	for _, passthrough := range []bool{false, true} {
		t.Run(fmt.Sprintf("responses reasoning.block_binding, passthrough=%v", passthrough), func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			ctx.SetValue(schemas.BifrostContextKeyPassthroughExtraParams, passthrough)
			out, err := ToBedrockResponsesRequest(ctx, &schemas.BifrostResponsesRequest{Provider: schemas.Bedrock, Model: sonnet55, Input: input,
				Params: &schemas.ResponsesParameters{Reasoning: &schemas.ResponsesParametersReasoning{Effort: schemas.Ptr("high"), BlockBinding: binding}}})
			check(t, out, err, "error")
		})
		t.Run(fmt.Sprintf("chat reasoning.block_binding, passthrough=%v", passthrough), func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			ctx.SetValue(schemas.BifrostContextKeyPassthroughExtraParams, passthrough)
			out, err := ToBedrockChatCompletionRequest(ctx, &schemas.BifrostChatRequest{Provider: schemas.Bedrock, Model: sonnet55,
				Input:  []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("hi")}}},
				Params: &schemas.ChatParameters{Reasoning: &schemas.ChatReasoning{Effort: schemas.Ptr("high"), BlockBinding: binding}}})
			check(t, out, err, "error")
		})
	}
	t.Run("responses reasoning.block_binding with the caller's thinking in additionalModelRequestFieldPaths", func(t *testing.T) {
		// /v1 extra params arrive as plain maps (extractExtraParams), and the merge replaces thinking whole.
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		callerThinking := map[string]any{"type": "adaptive"}
		out, err := ToBedrockResponsesRequest(ctx, &schemas.BifrostResponsesRequest{Provider: schemas.Bedrock, Model: sonnet55, Input: input,
			Params: &schemas.ResponsesParameters{
				Reasoning:   &schemas.ResponsesParametersReasoning{Effort: new("high"), BlockBinding: &schemas.ReasoningBlockBinding{PrefixMismatchBehavior: new("drop_block")}},
				ExtraParams: map[string]any{"additionalModelRequestFieldPaths": map[string]any{"thinking": callerThinking}},
			}})
		check(t, out, err, "drop_block")
		if _, written := callerThinking["block_binding"]; written {
			t.Error("the caller's thinking map must not be written")
		}
	})
	t.Run("converse client's own additionalModelRequestFields", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		var conv BedrockConverseRequest
		if err := schemas.Unmarshal([]byte(`{"messages":[{"role":"user","content":[{"text":"hi"}]}],"additionalModelRequestFields":{"thinking":{"type":"adaptive","block_binding":{"prefix_mismatch_behavior":"error"}}}}`), &conv); err != nil {
			t.Fatal(err)
		}
		conv.ModelID = "bedrock/" + sonnet55
		req, err := conv.ToBifrostResponsesRequest(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if req.Params.Reasoning == nil || req.Params.Reasoning.BlockBinding == nil {
			t.Fatalf("reasoning.block_binding not carried: %+v", req.Params.Reasoning)
		}
		if _, leaked := req.Params.ExtraParams["thinking"]; leaked {
			t.Error("the thinking object must not be forwarded as an extra param")
		}
		if !anthropic.CallerSetThinkingBlockBinding(ctx, nil, req.Params.Reasoning.BlockBinding, nil) {
			t.Error("the drop_block retry must see the caller's own choice and leave it alone")
		}
		out, err := ToBedrockResponsesRequest(ctx, req)
		check(t, out, err, "error")
	})
	t.Run("claude code invoke body served on InvokeModel", func(t *testing.T) {
		ctx, req := invokeIngressRequest(t, sonnet55, `{"anthropic_version":"bedrock-2023-05-31","max_tokens":1024,"thinking":{"type":"adaptive","block_binding":{"prefix_mismatch_behavior":"drop_block"}},"messages":[{"role":"user","content":"hi"}]}`)
		body, bErr := anthropic.BuildAnthropicResponsesRequestBody(ctx, req, anthropic.AnthropicRequestBuildConfig{Provider: schemas.Bedrock, Model: sonnet55})
		if bErr != nil {
			t.Fatal(bErr.Error.Message)
		}
		if got := providerUtils.GetJSONField(body, "thinking.block_binding.prefix_mismatch_behavior").String(); got != "drop_block" {
			t.Fatalf("prefix_mismatch_behavior = %q, want drop_block; body=%s", got, body)
		}
	})
	t.Run("a thinking mode that takes no binding gets none", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		out, err := ToBedrockResponsesRequest(ctx, &schemas.BifrostResponsesRequest{Provider: schemas.Bedrock, Model: "global.anthropic.claude-sonnet-4-6", Input: input,
			Params: &schemas.ResponsesParameters{Reasoning: &schemas.ResponsesParametersReasoning{Effort: schemas.Ptr("none"), BlockBinding: binding}}})
		check(t, out, err, "")
	})
}

// BenchmarkToBedrockChatCompletionRequestThinking measures a Claude chat request with reasoning,
// the common Converse chat build, which now also looks up a caller's thinking.block_binding.
func BenchmarkToBedrockChatCompletionRequestThinking(b *testing.B) {
	req := &schemas.BifrostChatRequest{Provider: schemas.Bedrock, Model: "global.anthropic.claude-sonnet-5-5",
		Input:  []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("hi")}}},
		Params: &schemas.ChatParameters{Reasoning: &schemas.ChatReasoning{Effort: schemas.Ptr("high")}}}
	b.ReportAllocs()
	for b.Loop() {
		if _, err := ToBedrockChatCompletionRequest(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), req); err != nil {
			b.Fatal(err)
		}
	}
}

// InvokeModel builds the native Anthropic body through the shared builder, on Claude
// Code's raw body too, so thinking.block_binding is kept and its beta lands in the
// body's anthropic_beta.
func TestInvokeBody_BlockBinding(t *testing.T) {
	provider := &BedrockProvider{}
	const model = "global.anthropic.claude-sonnet-5-5"
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyUseRawRequestBody, true)
	req := &schemas.BifrostResponsesRequest{
		Provider: schemas.Bedrock,
		Model:    model,
		Input: []schemas.ResponsesMessage{{
			Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
			Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hi")},
		}},
		RawRequestBody: []byte(`{"model":"` + model + `","max_tokens":64,"messages":[{"role":"user","content":"hi"}],"thinking":{"type":"adaptive","block_binding":{"prefix_mismatch_behavior":"drop_block"}}}`),
	}
	body, bifrostErr := anthropic.BuildAnthropicResponsesRequestBody(ctx, req, provider.invokeBuildConfig(model, false, true, nil))
	if bifrostErr != nil {
		t.Fatalf("build invoke body failed: %v", bifrostErr.Error.Message)
	}
	if got := providerUtils.GetJSONField(body, "thinking.block_binding.prefix_mismatch_behavior").String(); got != "drop_block" {
		t.Errorf("thinking.block_binding dropped on InvokeModel; body=%s", body)
	}
	if !strings.Contains(providerUtils.GetJSONField(body, "anthropic_beta").Raw, anthropic.AnthropicThinkingBindingControlsBetaHeader) {
		t.Errorf("anthropic_beta missing %s; body=%s", anthropic.AnthropicThinkingBindingControlsBetaHeader, body)
	}
}

// On the retry after a "bound to a different conversation" 400, a Claude Converse request
// whose caller set no thinking.block_binding gets prefix_mismatch_behavior "drop_block", with
// its beta in additionalModelRequestFields, on the Responses and chat paths. The first attempt
// is unchanged, a caller's own setting is kept, and thinking off and non-Claude models get none.
func TestConverseDropBlockOnRetry(t *testing.T) {
	binding := func(t *testing.T, req *BedrockConverseRequest) (string, bool) {
		t.Helper()
		if req == nil || req.AdditionalModelRequestFields == nil {
			return "", false
		}
		raw, _ := req.AdditionalModelRequestFields.Get("thinking")
		thinking, _ := raw.(map[string]any)
		bb, _ := thinking["block_binding"].(map[string]any)
		betas, _ := req.AdditionalModelRequestFields.Get("anthropic_beta")
		v, _ := bb["prefix_mismatch_behavior"].(string)
		return v, strings.Contains(fmt.Sprint(betas), anthropic.AnthropicThinkingBindingControlsBetaHeader)
	}
	newCtx := func(retry bool) *schemas.BifrostContext {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		if retry {
			ctx.SetValue(schemas.BifrostContextKeyThinkingDropBlockRetry, true)
		}
		return ctx
	}
	native := func(t *testing.T, retry bool, model string, thinking *anthropic.AnthropicThinking) (*schemas.BifrostContext, *schemas.BifrostResponsesRequest) {
		t.Helper()
		ctx := newCtx(retry)
		in := &anthropic.AnthropicMessageRequest{
			Model:     model,
			MaxTokens: 4096,
			Messages: []anthropic.AnthropicMessage{{
				Role:    anthropic.AnthropicMessageRoleUser,
				Content: anthropic.AnthropicContent{ContentStr: schemas.Ptr("hi")},
			}},
			Thinking: thinking,
		}
		if thinking.Type == "adaptive" {
			in.OutputConfig = &anthropic.AnthropicOutputConfig{Effort: schemas.Ptr("medium")}
		}
		req := in.ToBifrostResponsesRequest(ctx)
		req.Provider = schemas.Bedrock
		return ctx, req
	}
	chat := func(t *testing.T, retry bool, model string) *BedrockConverseRequest {
		t.Helper()
		out, err := ToBedrockChatCompletionRequest(newCtx(retry), &schemas.BifrostChatRequest{
			Provider: schemas.Bedrock,
			Model:    model,
			Input:    []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("hi")}}},
			Params:   &schemas.ChatParameters{Reasoning: &schemas.ChatReasoning{Effort: schemas.Ptr("high")}},
		})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	const sonnet55 = "global.anthropic.claude-sonnet-5-5"
	for _, c := range []struct {
		name     string
		retry    bool
		model    string
		thinking *anthropic.AnthropicThinking
		want     string
	}{
		{"responses first attempt unchanged", false, sonnet55, &anthropic.AnthropicThinking{Type: "adaptive"}, ""},
		{"responses retry drops the block", true, sonnet55, &anthropic.AnthropicThinking{Type: "adaptive"}, "drop_block"},
		{"responses caller error kept on retry", true, sonnet55, &anthropic.AnthropicThinking{Type: "adaptive", BlockBinding: &anthropic.AnthropicThinkingBlockBinding{PrefixMismatchBehavior: new("error")}}, "error"},
		{"responses thinking disabled gets none", true, "global.anthropic.claude-sonnet-4-6", &anthropic.AnthropicThinking{Type: "disabled"}, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx, req := native(t, c.retry, c.model, c.thinking)
			out, err := ToBedrockResponsesRequest(ctx, req)
			if err != nil {
				t.Fatal(err)
			}
			if got, beta := binding(t, out); got != c.want || beta != (c.want != "") {
				t.Fatalf("block_binding = %q, beta = %v; want %q with beta %v", got, beta, c.want, c.want != "")
			}
		})
	}
	for _, c := range []struct {
		name  string
		retry bool
		model string
		want  string
	}{
		{"chat first attempt unchanged", false, sonnet55, ""},
		{"chat retry drops the block", true, sonnet55, "drop_block"},
		{"chat non-claude gets none", true, "us.amazon.nova-pro-v1:0", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got, beta := binding(t, chat(t, c.retry, c.model)); got != c.want || beta != (c.want != "") {
				t.Fatalf("block_binding = %q, beta = %v; want %q with beta %v", got, beta, c.want, c.want != "")
			}
		})
	}
}

// TestConverseDropBlockNoopRecordedOnFirstAttempt pins the verdict the Converse builder leaves
// for core's drop_block retry: set exactly when the thinking config it built takes no binding,
// so core returns the binding 400 instead of resending the same body, and cleared otherwise.
func TestConverseDropBlockNoopRecordedOnFirstAttempt(t *testing.T) {
	build := func(t *testing.T, model string, thinking *anthropic.AnthropicThinking, stale bool) (bool, string) {
		t.Helper()
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		if stale {
			ctx.SetValue(schemas.BifrostContextKeyThinkingDropBlockNoop, true)
		}
		in := &anthropic.AnthropicMessageRequest{
			Model:     model,
			MaxTokens: 4096,
			Messages:  []anthropic.AnthropicMessage{{Role: anthropic.AnthropicMessageRoleUser, Content: anthropic.AnthropicContent{ContentStr: schemas.Ptr("hi")}}},
			Thinking:  thinking,
		}
		req := in.ToBifrostResponsesRequest(ctx)
		req.Provider = schemas.Bedrock
		out, err := ToBedrockResponsesRequest(ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		sent := ""
		if out.AdditionalModelRequestFields != nil {
			raw, _ := out.AdditionalModelRequestFields.Get("thinking")
			fields, _ := raw.(map[string]any)
			sent, _ = fields["type"].(string)
		}
		noop, _ := ctx.Value(schemas.BifrostContextKeyThinkingDropBlockNoop).(bool)
		return noop, sent
	}
	const sonnet55, sonnet46 = "global.anthropic.claude-sonnet-5-5", "global.anthropic.claude-sonnet-4-6"
	for _, c := range []struct {
		name     string
		model    string
		thinking string
		wantNoop bool
	}{
		{"between_tools", sonnet55, "between_tools", true},
		{"disabled", sonnet46, "disabled", true},
		{"adaptive", sonnet55, "adaptive", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			noop, sent := build(t, c.model, &anthropic.AnthropicThinking{Type: c.thinking}, false)
			if takes := sent == "" || sent == "adaptive" || sent == "enabled"; noop == takes {
				t.Fatalf("noop = %v for a body sending thinking.type %q", noop, sent)
			}
			if noop != c.wantNoop {
				t.Fatalf("noop = %v, want %v (thinking.type sent %q)", noop, c.wantNoop, sent)
			}
		})
	}
	t.Run("a verdict left by an earlier attempt is cleared", func(t *testing.T) {
		if noop, sent := build(t, sonnet55, &anthropic.AnthropicThinking{Type: "adaptive"}, true); noop {
			t.Fatalf("stale noop kept for a body sending thinking.type %q", sent)
		}
	})
}

// Fable and Mythos think with no thinking config. Their binding 400 needs the retry to send the
// adaptive default with the binding, since Converse refuses block_binding without thinking.type.
func TestConverseDropBlockOnRetryWithThinkingOmitted(t *testing.T) {
	const fable = "global.anthropic.claude-fable-5-2"
	input := []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("hi")}}}
	for _, retry := range []bool{false, true} {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		if retry {
			ctx.SetValue(schemas.BifrostContextKeyThinkingDropBlockRetry, true)
		}
		responsesReq, err := ToBedrockResponsesRequest(ctx, &schemas.BifrostResponsesRequest{Provider: schemas.Bedrock, Model: fable, Input: []schemas.ResponsesMessage{{
			Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
			Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hi")},
		}}})
		if err != nil {
			t.Fatal(err)
		}
		chatReq, err := ToBedrockChatCompletionRequest(ctx, &schemas.BifrostChatRequest{Provider: schemas.Bedrock, Model: fable, Input: input})
		if err != nil {
			t.Fatal(err)
		}
		for name, req := range map[string]*BedrockConverseRequest{"responses": responsesReq, "chat": chatReq} {
			var thinking map[string]any
			var betas any
			if req.AdditionalModelRequestFields != nil {
				raw, _ := req.AdditionalModelRequestFields.Get("thinking")
				thinking, _ = raw.(map[string]any)
				betas, _ = req.AdditionalModelRequestFields.Get("anthropic_beta")
			}
			bb, _ := thinking["block_binding"].(map[string]any)
			hasBeta := strings.Contains(fmt.Sprint(betas), anthropic.AnthropicThinkingBindingControlsBetaHeader)
			if !retry {
				if bb != nil || hasBeta {
					t.Errorf("%s first attempt: thinking = %v, betas = %v; want no binding", name, thinking, betas)
				}
				continue
			}
			if thinking["type"] != "adaptive" || bb["prefix_mismatch_behavior"] != "drop_block" || !hasBeta {
				t.Errorf("%s retry: thinking = %v, betas = %v; want adaptive with drop_block and its beta", name, thinking, betas)
			}
		}
	}
}

// The retry's binding is written into this request's Converse fields, never into a thinking
// map the caller passed in additionalModelRequestFieldPaths: the merge copies only the top
// level, so writing in place would make a fallback or a reused params object send
// block_binding on its first attempt without the beta.
func TestConverseDropBlockRetryLeavesCallerThinkingMapAlone(t *testing.T) {
	const sonnet55 = "global.anthropic.claude-sonnet-5-5"
	callerThinking := map[string]any{"type": "adaptive"}
	extra := map[string]any{"additionalModelRequestFieldPaths": map[string]any{"thinking": callerThinking}}
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyThinkingDropBlockRetry, true)
	for name, convert := range map[string]func() (*BedrockConverseRequest, error){
		"responses": func() (*BedrockConverseRequest, error) {
			return ToBedrockResponsesRequest(ctx, &schemas.BifrostResponsesRequest{Provider: schemas.Bedrock, Model: sonnet55, Input: []schemas.ResponsesMessage{{
				Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
				Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hi")},
			}}, Params: &schemas.ResponsesParameters{ExtraParams: maps.Clone(extra)}})
		},
		"chat": func() (*BedrockConverseRequest, error) {
			return ToBedrockChatCompletionRequest(ctx, &schemas.BifrostChatRequest{Provider: schemas.Bedrock, Model: sonnet55,
				Input:  []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("hi")}}},
				Params: &schemas.ChatParameters{ExtraParams: maps.Clone(extra)}})
		},
	} {
		out, err := convert()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		raw, _ := out.AdditionalModelRequestFields.Get("thinking")
		thinking, _ := raw.(map[string]any)
		if bb, _ := thinking["block_binding"].(map[string]any); bb["prefix_mismatch_behavior"] != "drop_block" {
			t.Errorf("%s: retry thinking = %v, want drop_block", name, thinking)
		}
		if _, leaked := callerThinking["block_binding"]; leaked {
			t.Fatalf("%s: the retry wrote block_binding into the caller's thinking map: %v", name, callerThinking)
		}
	}
}

// A caller's thinking reaches the Converse fields as a plain map (HTTP extra params) or as an
// *OrderedMap (a Go SDK caller's additionalModelRequestFieldPaths). The neutral binding, the
// first attempt's drop_block verdict, and the retry's binding all read either form, and none
// writes into the caller's object.
func TestConverseBlockBindingReadsOrderedMapThinking(t *testing.T) {
	const sonnet55 = "global.anthropic.claude-sonnet-5-5"
	// sent reads the binding and its beta as they go on the wire, whatever map type holds thinking.
	sent := func(t *testing.T, req *BedrockConverseRequest) (string, bool) {
		t.Helper()
		body, err := sonic.Marshal(req.AdditionalModelRequestFields)
		if err != nil {
			t.Fatal(err)
		}
		return gjson.GetBytes(body, "thinking.block_binding.prefix_mismatch_behavior").String(),
			strings.Contains(gjson.GetBytes(body, "anthropic_beta").Raw, anthropic.AnthropicThinkingBindingControlsBetaHeader)
	}
	convert := func(t *testing.T, ctx *schemas.BifrostContext, path string, thinking *schemas.OrderedMap, binding *schemas.ReasoningBlockBinding) *BedrockConverseRequest {
		t.Helper()
		extra := map[string]any{"additionalModelRequestFieldPaths": map[string]any{"thinking": thinking}}
		var out *BedrockConverseRequest
		var err error
		switch path {
		case "responses":
			params := &schemas.ResponsesParameters{ExtraParams: extra}
			if binding != nil {
				params.Reasoning = &schemas.ResponsesParametersReasoning{BlockBinding: binding}
			}
			out, err = ToBedrockResponsesRequest(ctx, &schemas.BifrostResponsesRequest{Provider: schemas.Bedrock, Model: sonnet55, Params: params, Input: []schemas.ResponsesMessage{{
				Role:    new(schemas.ResponsesInputMessageRoleUser),
				Content: &schemas.ResponsesMessageContent{ContentStr: new("hi")},
			}}})
		case "chat":
			params := &schemas.ChatParameters{ExtraParams: extra}
			if binding != nil {
				params.Reasoning = &schemas.ChatReasoning{BlockBinding: binding}
			}
			out, err = ToBedrockChatCompletionRequest(ctx, &schemas.BifrostChatRequest{Provider: schemas.Bedrock, Model: sonnet55, Params: params,
				Input: []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: new("hi")}}}})
		}
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	adaptive := func() *schemas.OrderedMap { return schemas.NewOrderedMapFromPairs(schemas.KV("type", "adaptive")) }
	unwritten := func(t *testing.T, caller *schemas.OrderedMap, keys int) {
		t.Helper()
		if caller.Len() != keys {
			t.Fatalf("the caller's thinking object was written: %v", caller)
		}
	}
	for _, path := range []string{"responses", "chat"} {
		t.Run(path+" neutral binding", func(t *testing.T) {
			caller := adaptive()
			got, beta := sent(t, convert(t, schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), path, caller,
				&schemas.ReasoningBlockBinding{PrefixMismatchBehavior: new("drop_block")}))
			if got != "drop_block" || !beta {
				t.Fatalf("block_binding = %q, beta = %v; want drop_block with its beta", got, beta)
			}
			unwritten(t, caller, 1)
		})
		t.Run(path+" first attempt keeps the retry", func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			convert(t, ctx, path, adaptive(), nil)
			if noop, _ := ctx.Value(schemas.BifrostContextKeyThinkingDropBlockNoop).(bool); noop {
				t.Fatal("adaptive thinking takes a binding, so the drop_block retry must stay available")
			}
		})
		t.Run(path+" retry drops the block", func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			ctx.SetValue(schemas.BifrostContextKeyThinkingDropBlockRetry, true)
			caller := adaptive()
			if got, beta := sent(t, convert(t, ctx, path, caller, nil)); got != "drop_block" || !beta {
				t.Fatalf("block_binding = %q, beta = %v; want drop_block with its beta", got, beta)
			}
			unwritten(t, caller, 1)
		})
		t.Run(path+" retry keeps the caller's own binding", func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			ctx.SetValue(schemas.BifrostContextKeyThinkingDropBlockRetry, true)
			caller := schemas.NewOrderedMapFromPairs(schemas.KV("type", "adaptive"),
				schemas.KV("block_binding", schemas.NewOrderedMapFromPairs(schemas.KV("prefix_mismatch_behavior", "error"))))
			if got, _ := sent(t, convert(t, ctx, path, caller, nil)); got != "error" {
				t.Fatalf("block_binding = %q, want the caller's error", got)
			}
			unwritten(t, caller, 2)
		})
	}
}

// InvokeModel bodies get drop_block from the shared Anthropic builder on the retry only.
func TestInvokeBody_BlockBindingDropBlockOnRetry(t *testing.T) {
	provider := &BedrockProvider{}
	const model = "global.anthropic.claude-sonnet-5-5"
	for _, retry := range []bool{false, true} {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		ctx.SetValue(schemas.BifrostContextKeyUseRawRequestBody, true)
		if retry {
			ctx.SetValue(schemas.BifrostContextKeyThinkingDropBlockRetry, true)
		}
		req := &schemas.BifrostResponsesRequest{
			Provider: schemas.Bedrock,
			Model:    model,
			Input: []schemas.ResponsesMessage{{
				Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
				Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hi")},
			}},
			RawRequestBody: []byte(`{"model":"` + model + `","max_tokens":64,"messages":[{"role":"user","content":"hi"}],"thinking":{"type":"adaptive"}}`),
		}
		body, bifrostErr := anthropic.BuildAnthropicResponsesRequestBody(ctx, req, provider.invokeBuildConfig(model, false, true, nil))
		if bifrostErr != nil {
			t.Fatalf("build invoke body failed: %v", bifrostErr.Error.Message)
		}
		want := ""
		if retry {
			want = "drop_block"
		}
		if got := providerUtils.GetJSONField(body, "thinking.block_binding.prefix_mismatch_behavior").String(); got != want {
			t.Errorf("retry=%v: block_binding = %q, want %q; body=%s", retry, got, want, body)
		}
		if hasBeta := strings.Contains(providerUtils.GetJSONField(body, "anthropic_beta").Raw, anthropic.AnthropicThinkingBindingControlsBetaHeader); hasBeta != retry {
			t.Errorf("retry=%v: anthropic_beta has %s = %v; body=%s", retry, anthropic.AnthropicThinkingBindingControlsBetaHeader, hasBeta, body)
		}
	}
}
