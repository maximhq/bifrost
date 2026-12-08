package openai

import (
	"context"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/require"
)

// glm5Minor backs the GLM version floors: isGLM52OrLater (reasoning_effort
// support incl. "max") and isGLM53OrLaterModel (the max/high/low-only clamp).
func TestGLM5Minor(t *testing.T) {
	tests := []struct {
		model string
		want  int
	}{
		{"glm-5", -1},
		{"glm-5.x", -1},
		{"glm-5.1", 1},
		{"glm-5.2", 2},
		{"glm-5.2[1m]", 2},
		{"glm-5.2-air", 2},
		{"glm-5.3", 3},
		{"glm-5.5", 5},
		{"glm-5.10", 10},
		{"glm-4.7", -1},
		{"kimi-k3", -1},
		{"", -1},
	}
	for _, tt := range tests {
		if got := glm5Minor(tt.model); got != tt.want {
			t.Errorf("glm5Minor(%q) = %d, want %d", tt.model, got, tt.want)
		}
	}
}

// isGLM52OrLater is the version-floor matcher backing both
// supportsMaxReasoningEffort and the zhipu reasoning-effort gate — it must
// cover future GLM revisions (glm-5.3, glm-5.5, ...) and the Coding Plan
// aliases, while staying below the 5.2 floor for GLM-5.0/5.1 and GLM-4.x.
func TestIsGLM52OrLater(t *testing.T) {
	tests := []struct {
		model string
		want  bool
	}{
		{"glm-5.2", true},
		{"glm-5.2[1m]", true},
		{"glm-5.2-air", true},
		{"glm-5.3", true},
		{"glm-5.5", true},
		{"glm-5.10", true},
		{"glm-5.1", false},
		{"glm-5", false},
		{"glm-5.x", false},
		{"glm-4.7", false},
		{"glm-4.5-flash", false},
		{"glm-4.6v", false},
		{"kimi-k3", false},
		{"", false},
	}
	for _, tt := range tests {
		if got := isGLM52OrLater(tt.model); got != tt.want {
			t.Errorf("isGLM52OrLater(%q) = %v, want %v", tt.model, got, tt.want)
		}
	}
}

// isGLM53OrLater gates the GLM-5.3 reasoning_effort clamp — 5.3 narrowed the
// enum to max/high/low and made thinking non-disableable.
func TestIsGLM53OrLater(t *testing.T) {
	tests := []struct {
		model string
		want  bool
	}{
		{"glm-5.3", true},
		{"glm-5.3-air", true},
		{"glm-5.5", true},
		{"glm-5.2", false},
		{"glm-5.2[1m]", false},
		{"glm-5.1", false},
		{"glm-5", false},
		{"glm-4.7", false},
		{"", false},
	}
	for _, tt := range tests {
		if got := isGLM53OrLater(tt.model); got != tt.want {
			t.Errorf("isGLM53OrLater(%q) = %v, want %v", tt.model, got, tt.want)
		}
	}
}

// isGLM53OrLaterModel is the prefix-aware wrapper used by the shared
// normalizer — it strips a registered provider prefix and lowercases before
// applying the 5.3 floor.
func TestIsGLM53OrLaterModel(t *testing.T) {
	tests := []struct {
		model string
		want  bool
	}{
		{"glm-5.3", true},
		{"GLM-5.3", true},
		{"glm-5.3-air", true},
		{"glm-5.5", true},
		{"glm-5.2", false},
		{"glm-5.2[1m]", false},
		{"glm-5.1", false},
		{"glm-5", false},
		{"glm-4.7", false},
		{"gpt-5.6", false},
		{"", false},
	}
	for _, tt := range tests {
		if got := isGLM53OrLaterModel(tt.model); got != tt.want {
			t.Errorf("isGLM53OrLaterModel(%q) = %v, want %v", tt.model, got, tt.want)
		}
	}
}

// TestFilterOpenAISpecificParameters_DeepSeekEffortPreservationDoesNotLeak pins that
// DeepSeek accepts its documented effort labels verbatim while the pre-existing
// normalization for OpenAI, Alibaba and Zhipu remains unchanged.
func TestFilterOpenAISpecificParameters_DeepSeekEffortPreservationDoesNotLeak(t *testing.T) {
	tests := []struct {
		name     string
		provider schemas.ModelProvider
		model    string
		effort   string
		want     string
	}{
		{"deepseek flash max", schemas.DeepSeek, "deepseek-flash", schemas.ReasoningEffortMax, schemas.ReasoningEffortMax},
		{"deepseek flash medium", schemas.DeepSeek, "deepseek-flash", schemas.ReasoningEffortMedium, schemas.ReasoningEffortMedium},
		{"deepseek flash minimal", schemas.DeepSeek, "deepseek-flash", schemas.ReasoningEffortMinimal, schemas.ReasoningEffortMinimal},
		{"openai max still clamps", schemas.OpenAI, "gpt-5.1", schemas.ReasoningEffortMax, schemas.ReasoningEffortHigh},
		{"alibaba max still clamps", schemas.Alibaba, "qwen3.8-max", schemas.ReasoningEffortMax, schemas.ReasoningEffortXHigh},
		{"zhipu medium still clamps", schemas.Zhipu, "glm-5.3", schemas.ReasoningEffortMedium, schemas.ReasoningEffortHigh},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := &OpenAIChatRequest{
				Provider: tt.provider,
				Model:    tt.model,
				ChatParameters: schemas.ChatParameters{
					Reasoning: &schemas.ChatReasoning{Effort: schemas.Ptr(tt.effort)},
				},
			}

			req.filterOpenAISpecificParameters(schemas.ResolveModelCaps(tt.provider, tt.model))

			require.NotNil(t, req.Reasoning)
			require.NotNil(t, req.Reasoning.Effort)
			require.Equal(t, tt.want, *req.Reasoning.Effort)
		})
	}
}

// TestToOpenAIChatRequest_CustomDeepSeekPreservesReasoningControls pins the
// custom-provider path: when Bifrost resolves the base provider to DeepSeek, the
// OpenAI converter must not reintroduce the generic effort clamp or drop passthrough
// thinking controls.
func TestToOpenAIChatRequest_CustomDeepSeekPreservesReasoningControls(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyIsCustomProvider, true)
	ctx.SetValue(schemas.BifrostContextKeyBaseProviderType, schemas.DeepSeek)

	effort := schemas.ReasoningEffortMax
	bifrostReq := &schemas.BifrostChatRequest{
		Provider: "custom-deepseek",
		Model:    "deepseek-flash",
		Input:    []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("hi")}}},
		Params: &schemas.ChatParameters{
			Reasoning: &schemas.ChatReasoning{Effort: &effort},
			ExtraParams: map[string]any{
				"thinking":       map[string]any{"type": "enabled"},
				"clear_thinking": false,
			},
		},
	}

	out := ToOpenAIChatRequest(ctx, bifrostReq)
	require.NotNil(t, out)
	require.NotNil(t, out.Reasoning)
	require.NotNil(t, out.Reasoning.Effort)
	require.Equal(t, schemas.ReasoningEffortMax, *out.Reasoning.Effort)
	thinking, ok := out.ExtraParams["thinking"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, "enabled", thinking["type"])
	require.Equal(t, false, out.ExtraParams["clear_thinking"])
}

// BenchmarkToOpenAIChatRequest_DeepSeekReasoningEffort isolates the converter path
// changed by the DeepSeek effort-preservation fix, including the common no-effort arm.
func BenchmarkToOpenAIChatRequest_DeepSeekReasoningEffort(b *testing.B) {
	for _, effort := range []string{"", schemas.ReasoningEffortNone, schemas.ReasoningEffortMedium, schemas.ReasoningEffortMax} {
		b.Run("effort="+effort, func(b *testing.B) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			req := &schemas.BifrostChatRequest{
				Provider: schemas.DeepSeek,
				Model:    "deepseek-flash",
				Input:    []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("hi")}}},
			}
			if effort != "" {
				req.Params = &schemas.ChatParameters{Reasoning: &schemas.ChatReasoning{Effort: schemas.Ptr(effort)}}
			}
			b.ReportAllocs()
			for b.Loop() {
				_ = ToOpenAIChatRequest(ctx, req)
			}
		})
	}
}

// Kimi routes reasoning.effort to top-level reasoning_effort only for K3-class
// models (kimi-k3 and the Kimi Code aliases k3 / k3-256k); every other Kimi model
// rejects the field. K3 accepts low/high/max — "none" is dropped (K3 always
// thinks) and "medium" maps to "high". Regression: effort "max" on kimi-k3 must
// arrive as "max" (not silently downgraded to "high").
func TestToOpenAIChatRequest_KimiReasoningRouting(t *testing.T) {
	ctx, cancel := schemas.NewBifrostContextWithCancel(nil)
	defer cancel()

	tests := []struct {
		name       string
		model      string
		effort     string
		wantEffort *string // nil = reasoning must be stripped entirely
	}{
		{name: "kimi-k3 keeps max", model: "kimi-k3", effort: "max", wantEffort: schemas.Ptr("max")},
		{name: "kimi-k3 keeps low", model: "kimi-k3", effort: "low", wantEffort: schemas.Ptr("low")},
		{name: "kimi-k3 maps medium to high", model: "kimi-k3", effort: "medium", wantEffort: schemas.Ptr("high")},
		{name: "kimi-k3 maps minimal to low", model: "kimi-k3", effort: "minimal", wantEffort: schemas.Ptr("low")},
		{name: "kimi-k3 drops none", model: "kimi-k3", effort: "none", wantEffort: nil},
		{name: "Kimi Code alias k3 keeps max", model: "k3", effort: "max", wantEffort: schemas.Ptr("max")},
		{name: "Kimi Code alias k3-256k keeps high", model: "k3-256k", effort: "high", wantEffort: schemas.Ptr("high")},
		{name: "provider-prefixed model still routes", model: "kimi/kimi-k3", effort: "high", wantEffort: schemas.Ptr("high")},
		{name: "kimi-k2.7-code strips effort", model: "kimi-k2.7-code", effort: "high", wantEffort: nil},
		{name: "kimi-k2.6 strips effort", model: "kimi-k2.6", effort: "max", wantEffort: nil},
		{name: "kimi-k2.5 strips effort", model: "kimi-k2.5", effort: "low", wantEffort: nil},
		{name: "moonshot-v1 strips effort", model: "moonshot-v1-8k", effort: "high", wantEffort: nil},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out := ToOpenAIChatRequest(ctx, &schemas.BifrostChatRequest{
				Provider: schemas.Kimi,
				Model:    tt.model,
				Input: []schemas.ChatMessage{{
					Role:    schemas.ChatMessageRoleUser,
					Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("hello")},
				}},
				Params: &schemas.ChatParameters{
					Reasoning: &schemas.ChatReasoning{Effort: schemas.Ptr(tt.effort)},
				},
			})
			require.NotNil(t, out)

			if tt.wantEffort == nil {
				if out.ChatParameters.Reasoning != nil && out.ChatParameters.Reasoning.Effort != nil {
					t.Fatalf("expected reasoning to be stripped, got effort %q", *out.ChatParameters.Reasoning.Effort)
				}
				return
			}
			require.NotNil(t, out.ChatParameters.Reasoning, "expected reasoning to be kept")
			require.NotNil(t, out.ChatParameters.Reasoning.Effort, "expected effort to be kept")
			require.Equal(t, *tt.wantEffort, *out.ChatParameters.Reasoning.Effort)
		})
	}
}

// Kimi natively supports prediction and prompt_cache_key; the generic
// OpenAI-specific filter would strip both, so the Kimi case must preserve them.
func TestToOpenAIChatRequest_KimiPreservesPredictionAndCacheKey(t *testing.T) {
	ctx, cancel := schemas.NewBifrostContextWithCancel(nil)
	defer cancel()

	prediction := &schemas.ChatPrediction{Type: "content", Content: "the capital of France is"}
	cacheKey := "session-42"
	safety := "user-hash-7"

	out := ToOpenAIChatRequest(ctx, &schemas.BifrostChatRequest{
		Provider: schemas.Kimi,
		Model:    "kimi-k2.6",
		Input: []schemas.ChatMessage{{
			Role:    schemas.ChatMessageRoleUser,
			Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("hello")},
		}},
		Params: &schemas.ChatParameters{
			Prediction:       prediction,
			PromptCacheKey:   &cacheKey,
			SafetyIdentifier: &safety,
		},
	})
	require.NotNil(t, out)
	require.Same(t, prediction, out.ChatParameters.Prediction, "prediction must survive the Kimi case")
	require.NotNil(t, out.ChatParameters.PromptCacheKey)
	require.Equal(t, cacheKey, *out.ChatParameters.PromptCacheKey)
	require.NotNil(t, out.ChatParameters.SafetyIdentifier, "safety_identifier is first-class and must pass through")
	require.Equal(t, safety, *out.ChatParameters.SafetyIdentifier)
}

// Zhipu keeps reasoning_effort only for GLM-5.2+ (full enum, incl. the Coding
// Plan 1M-context alias glm-5.2[1m]); every other GLM model ignores or 400s
// the field. The 5.2+ family is version-floored, so future revisions
// (glm-5.3, glm-5.5, ...) are covered on day one.
func TestToOpenAIChatRequest_ZhipuReasoningRouting(t *testing.T) {
	ctx, cancel := schemas.NewBifrostContextWithCancel(nil)
	defer cancel()

	tests := []struct {
		name       string
		model      string
		effort     string
		wantEffort *string
	}{
		{name: "glm-5.2 keeps max", model: "glm-5.2", effort: "max", wantEffort: schemas.Ptr("max")},
		{name: "glm-5.2 keeps none", model: "glm-5.2", effort: "none", wantEffort: schemas.Ptr("none")},
		{name: "glm-5.2[1m] keeps high", model: "glm-5.2[1m]", effort: "high", wantEffort: schemas.Ptr("high")},
		{name: "glm-5.2 keeps medium (vendor maps it)", model: "glm-5.2", effort: "medium", wantEffort: schemas.Ptr("medium")},
		{name: "glm-5.3 keeps max", model: "glm-5.3", effort: "max", wantEffort: schemas.Ptr("max")},
		{name: "glm-5.3 keeps high", model: "glm-5.3", effort: "high", wantEffort: schemas.Ptr("high")},
		{name: "glm-5.3 keeps low", model: "glm-5.3", effort: "low", wantEffort: schemas.Ptr("low")},
		{name: "glm-5.3 maps medium to high", model: "glm-5.3", effort: "medium", wantEffort: schemas.Ptr("high")},
		{name: "glm-5.3 maps none to low", model: "glm-5.3", effort: "none", wantEffort: schemas.Ptr("low")},
		{name: "glm-5.3 maps minimal to low", model: "glm-5.3", effort: "minimal", wantEffort: schemas.Ptr("low")},
		{name: "glm-5.3 maps xhigh to max", model: "glm-5.3", effort: "xhigh", wantEffort: schemas.Ptr("max")},
		{name: "glm-5.5 maps medium to high", model: "glm-5.5", effort: "medium", wantEffort: schemas.Ptr("high")},
		{name: "glm-5.2-air keeps medium", model: "glm-5.2-air", effort: "medium", wantEffort: schemas.Ptr("medium")},
		{name: "glm-5.1 strips effort", model: "glm-5.1", effort: "high", wantEffort: nil},
		{name: "glm-4.7 strips effort", model: "glm-4.7", effort: "high", wantEffort: nil},
		{name: "glm-4.5-flash strips effort", model: "glm-4.5-flash", effort: "low", wantEffort: nil},
		{name: "glm-4.6v strips effort", model: "glm-4.6v", effort: "medium", wantEffort: nil},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out := ToOpenAIChatRequest(ctx, &schemas.BifrostChatRequest{
				Provider: schemas.Zhipu,
				Model:    tt.model,
				Input: []schemas.ChatMessage{{
					Role:    schemas.ChatMessageRoleUser,
					Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("hello")},
				}},
				Params: &schemas.ChatParameters{
					Reasoning: &schemas.ChatReasoning{Effort: schemas.Ptr(tt.effort)},
				},
			})
			require.NotNil(t, out)

			if tt.wantEffort == nil {
				if out.ChatParameters.Reasoning != nil && out.ChatParameters.Reasoning.Effort != nil {
					t.Fatalf("expected reasoning to be stripped, got effort %q", *out.ChatParameters.Reasoning.Effort)
				}
				return
			}
			require.NotNil(t, out.ChatParameters.Reasoning, "expected reasoning to be kept")
			require.NotNil(t, out.ChatParameters.Reasoning.Effort, "expected effort to be kept")
			require.Equal(t, *tt.wantEffort, *out.ChatParameters.Reasoning.Effort)
		})
	}
}

// Alibaba Model Studio honors reasoning_effort only on qwen3.8-max and hosted
// DeepSeek-V4 / GLM-5 series; all other models reject it (thinking is controlled
// via enable_thinking / thinking_budget extra params there). qwen3.8-max's
// OpenAI-compatible ladder tops out at xhigh (vendor enum: none/minimal/low/
// medium/high/xhigh — the vendor 400'd "max" until ~2026-08-22), so the gateway
// forwards xhigh verbatim and clamps max down to xhigh via the shared
// normalizer.
func TestToOpenAIChatRequest_AlibabaReasoningRouting(t *testing.T) {
	ctx, cancel := schemas.NewBifrostContextWithCancel(nil)
	defer cancel()

	tests := []struct {
		name       string
		model      string
		effort     string
		wantEffort *string
	}{
		{name: "qwen3.8-max keeps xhigh", model: "qwen3.8-max", effort: "xhigh", wantEffort: schemas.Ptr("xhigh")},
		{name: "qwen3.8-max clamps max to xhigh", model: "qwen3.8-max", effort: "max", wantEffort: schemas.Ptr("xhigh")},
		{name: "qwen3.8-max keeps high", model: "qwen3.8-max", effort: "high", wantEffort: schemas.Ptr("high")},
		{name: "qwen3.8-max keeps medium", model: "qwen3.8-max", effort: "medium", wantEffort: schemas.Ptr("medium")},
		{name: "qwen3.8-max maps minimal to low", model: "qwen3.8-max", effort: "minimal", wantEffort: schemas.Ptr("low")},
		{name: "prefixed qwen3.8-max keeps xhigh", model: "alibaba/qwen3.8-max", effort: "xhigh", wantEffort: schemas.Ptr("xhigh")},
		{name: "prefixed qwen3.8-max clamps max to xhigh", model: "alibaba/qwen3.8-max", effort: "max", wantEffort: schemas.Ptr("xhigh")},
		{name: "qwen3.8-max-preview keeps medium", model: "qwen3.8-max-preview", effort: "medium", wantEffort: schemas.Ptr("medium")},
		{name: "hosted deepseek-v4-pro keeps high", model: "deepseek-v4-pro", effort: "high", wantEffort: schemas.Ptr("high")},
		{name: "hosted deepseek-v4-pro keeps max", model: "deepseek-v4-pro", effort: "max", wantEffort: schemas.Ptr("max")},
		{name: "hosted glm-5.2 keeps max", model: "glm-5.2", effort: "max", wantEffort: schemas.Ptr("max")},
		{name: "hosted glm-5.1 keeps high", model: "glm-5.1", effort: "high", wantEffort: schemas.Ptr("high")},
		{name: "hosted glm-5.3 keeps max", model: "glm-5.3", effort: "max", wantEffort: schemas.Ptr("max")},
		{name: "hosted glm-5.5 keeps max", model: "glm-5.5", effort: "max", wantEffort: schemas.Ptr("max")},
		{name: "qwen3.6-flash strips effort", model: "qwen3.6-flash", effort: "high", wantEffort: nil},
		{name: "qwen-max strips effort", model: "qwen-max", effort: "low", wantEffort: nil},
		{name: "qwen3-coder-plus strips effort", model: "qwen3-coder-plus", effort: "medium", wantEffort: nil},
		{name: "qwen-turbo strips effort", model: "qwen-turbo", effort: "high", wantEffort: nil},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out := ToOpenAIChatRequest(ctx, &schemas.BifrostChatRequest{
				Provider: schemas.Alibaba,
				Model:    tt.model,
				Input: []schemas.ChatMessage{{
					Role:    schemas.ChatMessageRoleUser,
					Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("hello")},
				}},
				Params: &schemas.ChatParameters{
					Reasoning: &schemas.ChatReasoning{Effort: schemas.Ptr(tt.effort)},
				},
			})
			require.NotNil(t, out)

			if tt.wantEffort == nil {
				if out.ChatParameters.Reasoning != nil && out.ChatParameters.Reasoning.Effort != nil {
					t.Fatalf("expected reasoning to be stripped, got effort %q", *out.ChatParameters.Reasoning.Effort)
				}
				return
			}
			require.NotNil(t, out.ChatParameters.Reasoning, "expected reasoning to be kept")
			require.NotNil(t, out.ChatParameters.Reasoning.Effort, "expected effort to be kept")
			require.Equal(t, *tt.wantEffort, *out.ChatParameters.Reasoning.Effort)
		})
	}
}
