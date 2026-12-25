package openai

import (
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/require"
)

// customProviderCtx mirrors what core dispatch stamps for a custom provider whose
// base type is OpenAI: the base type is the wire dialect, the custom key is the
// provider's own name.
func customProviderCtx(t *testing.T) *schemas.BifrostContext {
	t.Helper()
	ctx, cancel := schemas.NewBifrostContextWithCancel(nil)
	t.Cleanup(cancel)
	ctx.SetValue(schemas.BifrostContextKeyIsCustomProvider, false)
	ctx.SetValue(schemas.BifrostContextKeyBaseProviderType, schemas.OpenAI)
	ctx.SetValue(schemas.BifrostContextKeyCustomProviderKey, "my-server")
	return ctx
}

// The effort ladder is OpenAI's catalog. A custom OpenAI-compatible upstream is not
// OpenAI and judges its own values, so every level the client sent reaches it
// unchanged — "max" is not clamped to "xhigh", "minimal" not to "low".
func TestCustomProviderKeepsClientReasoningEffort(t *testing.T) {
	ctx := customProviderCtx(t)
	caps := schemas.ResolveModelCaps(schemas.OpenAI, "my-model")
	for _, effort := range []string{"none", "minimal", "low", "medium", "high", "xhigh", "max", "ultra"} {
		require.Equal(t, effort, normalizeReasoningEffortForRequest(ctx, schemas.OpenAI, caps, effort),
			"custom provider must receive %q unchanged", effort)
	}
}

// "none" asks for reasoning off. A name-based "this model always reasons" rule is
// about OpenAI's catalogue, so it must not turn reasoning back on for a custom
// upstream that has no datasheet row.
func TestCustomProviderResponsesKeepsReasoningNone(t *testing.T) {
	ctx := customProviderCtx(t)
	user := "hi"
	req := &schemas.BifrostResponsesRequest{
		Provider: schemas.OpenAI,
		Model:    "o3-local",
		Input: []schemas.ResponsesMessage{{
			Type:    schemas.Ptr(schemas.ResponsesMessageTypeMessage),
			Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
			Content: &schemas.ResponsesMessageContent{ContentStr: &user},
		}},
		Params: &schemas.ResponsesParameters{
			Reasoning: &schemas.ResponsesParametersReasoning{Effort: schemas.Ptr("none")},
		},
	}
	out := ToOpenAIResponsesRequest(ctx, req)
	require.NotNil(t, out)
	require.NotNil(t, out.ResponsesParameters.Reasoning)
	require.NotNil(t, out.ResponsesParameters.Reasoning.Effort)
	require.Equal(t, "none", *out.ResponsesParameters.Reasoning.Effort)
}

// A non-custom destination still normalizes: that is what the ladder is for.
func TestBuiltinProviderStillNormalizesReasoningEffort(t *testing.T) {
	caps := schemas.ResolveModelCaps(schemas.OpenAI, "gpt-4o")
	require.Equal(t, "low", normalizeReasoningEffortForRequest(nil, schemas.OpenAI, caps, "minimal"))
}

// Request-path change, so it carries a benchmark (AGENTS.md).
func BenchmarkNormalizeReasoningEffortForRequest(b *testing.B) {
	caps := schemas.ResolveModelCaps(schemas.OpenAI, "my-model")
	ctx, cancel := schemas.NewBifrostContextWithCancel(nil)
	defer cancel()
	ctx.SetValue(schemas.BifrostContextKeyBaseProviderType, schemas.OpenAI)
	ctx.SetValue(schemas.BifrostContextKeyCustomProviderKey, "my-server")
	for _, tc := range []struct {
		name string
		ctx  *schemas.BifrostContext
	}{
		{"custom", ctx},
		{"builtin", nil},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				_ = normalizeReasoningEffortForRequest(tc.ctx, schemas.OpenAI, caps, "max")
			}
		})
	}
}
