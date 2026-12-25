package anthropic

import (
	"context"
	"strings"
	"testing"

	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Override-aware variants of SupportsNativeEffort / SupportsFastMode /
// SupportsAdaptiveThinking. The existing TestSupportsAdaptiveThinking
// (utils_test.go:1996) already covers the substring fallback path.
//
// Each helper looks up its bare model name via providerUtils.GetModelCapabilities.
// We seed the cache directly under the test model key, then assert the
// helper returns the override value (and not the substring fallback).
//
// Models are picked so the substring fallback would return the OPPOSITE
// answer — that way the test only passes when the override path is taken.

// setOverride installs a resolver answering for one (Anthropic, model) pair, so
// the helper under test takes its datasheet branch rather than the substring
// fallback.
func setOverride(t *testing.T, model string, ov schemas.ModelCapabilities) {
	t.Helper()
	providerUtils.SetCapabilityResolver(func(provider schemas.ModelProvider, m string) *schemas.ModelCapabilities {
		if provider == schemas.Anthropic && m == model {
			return &ov
		}
		return nil
	})
	t.Cleanup(func() { providerUtils.SetCapabilityResolver(nil) })
}

func TestSupportsNativeEffort_OverrideHit(t *testing.T) {
	model := "non-claude-test-model-effort-yes"
	yes := true
	setOverride(t, model, schemas.ModelCapabilities{SupportsNativeEffort: &yes})

	// Substring fallback would return false (no "opus") — override wins.
	assert.True(t, SupportsNativeEffort(schemas.ResolveModelCaps(schemas.Anthropic, model)))
}

func TestSupportsNativeEffort_OverrideMiss(t *testing.T) {
	// Explicit false override even though the name would fall back true.
	model := "claude-opus-4-6-effort-overridden"
	no := false
	setOverride(t, model, schemas.ModelCapabilities{SupportsNativeEffort: &no})
	assert.False(t, SupportsNativeEffort(schemas.ResolveModelCaps(schemas.Anthropic, model)))
}

func TestSupportsNativeEffort_OverrideAbsent_FallbackTakesOver(t *testing.T) {
	// Derived = accepts effort AND not adaptive. Opus 4.5 accepts effort and
	// predates adaptive → true. Opus 4.6 accepts effort but is adaptive → false.
	// Haiku doesn't accept effort → false.
	assert.True(t, SupportsNativeEffort(schemas.ResolveModelCaps(schemas.Anthropic, "claude-opus-4-5-20251101")))
	assert.False(t, SupportsNativeEffort(schemas.ResolveModelCaps(schemas.Anthropic, "claude-opus-4-6-20250514")))
	assert.False(t, SupportsNativeEffort(schemas.ResolveModelCaps(schemas.Anthropic, "claude-haiku-4-5-20251001")))
}

func TestSupportsNativeEffort_DerivedFalseWhenAdaptive(t *testing.T) {
	// Accepts effort AND supports adaptive → adaptive wins the ladder, so the
	// derived native-effort helper is false even though effort is accepted.
	model := "effort-and-adaptive-model"
	yes := true
	setOverride(t, model, schemas.ModelCapabilities{
		SupportsNativeEffort:     &yes,
		SupportsAdaptiveThinking: &yes,
	})
	assert.True(t, schemas.ResolveModelCaps(schemas.Anthropic, model).SupportsNativeEffort(DefaultSupportsNativeEffort(model)))
	assert.False(t, SupportsNativeEffort(schemas.ResolveModelCaps(schemas.Anthropic, model)))
}

func TestSupportsEffortParameter_OverrideHit(t *testing.T) {
	model := "non-claude-effort-param-yes"
	yes := true
	setOverride(t, model, schemas.ModelCapabilities{SupportsNativeEffort: &yes})
	// Substring fallback would return false — override wins.
	assert.True(t, schemas.ResolveModelCaps(schemas.Anthropic, model).SupportsNativeEffort(DefaultSupportsNativeEffort(model)))
}

func TestSupportsEffortParameter_OverrideExplicitFalse(t *testing.T) {
	// Opus 4.7 name would fall back true, but an explicit false override wins.
	model := "claude-opus-4-7-effort-overridden"
	no := false
	setOverride(t, model, schemas.ModelCapabilities{SupportsNativeEffort: &no})
	assert.False(t, schemas.ResolveModelCaps(schemas.Anthropic, model).SupportsNativeEffort(DefaultSupportsNativeEffort(model)))
}

func TestSupportsEffortParameter_FallbackTakesOver(t *testing.T) {
	// The effort-supported set per the effort docs; sonnet 4.5 / haiku reject it.
	assert.True(t, schemas.ResolveModelCaps(schemas.Anthropic, "claude-opus-4-8-20260601").SupportsNativeEffort(DefaultSupportsNativeEffort("claude-opus-4-8-20260601")))
	assert.True(t, schemas.ResolveModelCaps(schemas.Anthropic, "claude-opus-4-5-20251101").SupportsNativeEffort(DefaultSupportsNativeEffort("claude-opus-4-5-20251101")))
	assert.True(t, schemas.ResolveModelCaps(schemas.Anthropic, "claude-sonnet-4-6-20250514").SupportsNativeEffort(DefaultSupportsNativeEffort("claude-sonnet-4-6-20250514")))
	assert.False(t, schemas.ResolveModelCaps(schemas.Anthropic, "claude-sonnet-4-5-20250929").SupportsNativeEffort(DefaultSupportsNativeEffort("claude-sonnet-4-5-20250929")))
	assert.False(t, schemas.ResolveModelCaps(schemas.Anthropic, "claude-haiku-4-5-20251001").SupportsNativeEffort(DefaultSupportsNativeEffort("claude-haiku-4-5-20251001")))
}

func TestSupportsMidConversationSystem_OverrideHit(t *testing.T) {
	// Anthropic provider + a non-opus-4.8 name (fallback false) → override wins.
	model := "non-opus-midconv-yes"
	yes := true
	setOverride(t, model, schemas.ModelCapabilities{SupportsMidConversationSystem: &yes})
	assert.True(t, schemas.ResolveModelCaps(schemas.Anthropic, model).SupportsMidConversationSystem(DefaultSupportsMidConversationSystem(schemas.Anthropic, model)))
}

func TestSupportsMidConversationSystem_OverrideExplicitFalse(t *testing.T) {
	// Opus 4.8 name would fall back true, but an explicit false override wins.
	model := "claude-opus-4-8-midconv-off"
	no := false
	setOverride(t, model, schemas.ModelCapabilities{SupportsMidConversationSystem: &no})
	assert.False(t, schemas.ResolveModelCaps(schemas.Anthropic, model).SupportsMidConversationSystem(DefaultSupportsMidConversationSystem(schemas.Anthropic, model)))
}

func TestSupportsMidConversationSystem_ProviderGateWins(t *testing.T) {
	// The hardcoded Anthropic-only provider gate runs before the override, so a
	// non-Anthropic provider stays false even with an explicit true override.
	model := "claude-opus-4-8-gatecheck"
	yes := true
	setOverride(t, model, schemas.ModelCapabilities{SupportsMidConversationSystem: &yes})
	assert.True(t, schemas.ResolveModelCaps(schemas.Anthropic, model).SupportsMidConversationSystem(DefaultSupportsMidConversationSystem(schemas.Anthropic, model)))
	assert.False(t, schemas.ResolveModelCaps(schemas.Vertex, model).SupportsMidConversationSystem(DefaultSupportsMidConversationSystem(schemas.Vertex, model)))
	assert.False(t, schemas.ResolveModelCaps(schemas.Bedrock, model).SupportsMidConversationSystem(DefaultSupportsMidConversationSystem(schemas.Bedrock, model)))
	assert.False(t, schemas.ResolveModelCaps(schemas.Azure, model).SupportsMidConversationSystem(DefaultSupportsMidConversationSystem(schemas.Azure, model)))
}

func TestSupportsMidConversationSystem_FallbackTakesOver(t *testing.T) {
	// No override → provider gate + substring model gate.
	assert.True(t, schemas.ResolveModelCaps(schemas.Anthropic, "claude-opus-4-8-20260601").SupportsMidConversationSystem(DefaultSupportsMidConversationSystem(schemas.Anthropic, "claude-opus-4-8-20260601")))
	assert.True(t, schemas.ResolveModelCaps(schemas.Anthropic, "claude-fable-5").SupportsMidConversationSystem(DefaultSupportsMidConversationSystem(schemas.Anthropic, "claude-fable-5")))
	assert.False(t, schemas.ResolveModelCaps(schemas.Anthropic, "claude-opus-4-7-20260401").SupportsMidConversationSystem(DefaultSupportsMidConversationSystem(schemas.Anthropic, "claude-opus-4-7-20260401")))
	assert.False(t, schemas.ResolveModelCaps(schemas.Vertex, "claude-opus-4-8-20260601").SupportsMidConversationSystem(DefaultSupportsMidConversationSystem(schemas.Vertex, "claude-opus-4-8-20260601")))
}

func TestIsAdaptiveOnlyThinkingModel_OverrideHit(t *testing.T) {
	// supports_sampling_params=false ⇒ adaptive-only. Non-opus name so the
	// substring fallback would return false — override wins.
	model := "non-opus-adaptive-only-yes"
	no := false
	setOverride(t, model, schemas.ModelCapabilities{SupportsSamplingParams: &no})
	assert.True(t, schemas.ResolveModelCaps(schemas.Anthropic, model).AdaptiveOnlyThinking(DefaultAdaptiveOnlyThinking(model)))
}

func TestIsAdaptiveOnlyThinkingModel_OverrideExplicitTrue(t *testing.T) {
	// Opus 4.7 name would fall back true, but supports_sampling_params=true
	// (sampling accepted) ⇒ not adaptive-only.
	model := "claude-opus-4-7-sampling-ok"
	yes := true
	setOverride(t, model, schemas.ModelCapabilities{SupportsSamplingParams: &yes})
	assert.False(t, schemas.ResolveModelCaps(schemas.Anthropic, model).AdaptiveOnlyThinking(DefaultAdaptiveOnlyThinking(model)))
}

func TestIsAdaptiveOnlyThinkingModel_FallbackTakesOver(t *testing.T) {
	// No override → substring: Opus 4.7+/Sonnet 5+/Fable are adaptive-only;
	// Opus 4.6 / Opus 4.5 / Sonnet 4.6 are not.
	assert.True(t, schemas.ResolveModelCaps(schemas.Anthropic, "claude-opus-4-8-20260601").AdaptiveOnlyThinking(DefaultAdaptiveOnlyThinking("claude-opus-4-8-20260601")))
	assert.True(t, schemas.ResolveModelCaps(schemas.Anthropic, "claude-sonnet-5").AdaptiveOnlyThinking(DefaultAdaptiveOnlyThinking("claude-sonnet-5")))
	assert.True(t, schemas.ResolveModelCaps(schemas.Anthropic, "claude-fable-5").AdaptiveOnlyThinking(DefaultAdaptiveOnlyThinking("claude-fable-5")))
	assert.False(t, schemas.ResolveModelCaps(schemas.Anthropic, "claude-opus-4-6-20250514").AdaptiveOnlyThinking(DefaultAdaptiveOnlyThinking("claude-opus-4-6-20250514")))
	assert.False(t, schemas.ResolveModelCaps(schemas.Anthropic, "claude-opus-4-5-20251101").AdaptiveOnlyThinking(DefaultAdaptiveOnlyThinking("claude-opus-4-5-20251101")))
	assert.False(t, schemas.ResolveModelCaps(schemas.Anthropic, "claude-sonnet-4-6-20250514").AdaptiveOnlyThinking(DefaultAdaptiveOnlyThinking("claude-sonnet-4-6-20250514")))
}

func TestSupportsFastMode_OverrideHit(t *testing.T) {
	model := "non-opus-test-model-fast-yes"
	yes := true
	setOverride(t, model, schemas.ModelCapabilities{SupportsFastMode: &yes})
	assert.True(t, schemas.ResolveModelCaps(schemas.Anthropic, model).SupportsFastMode(DefaultSupportsFastMode(schemas.Anthropic, model)))
}

func TestSupportsFastMode_OverrideExplicitFalse(t *testing.T) {
	// Even on a name that LOOKS like opus 4.6, an explicit false overrides
	// the substring fallback.
	model := "claude-opus-4-6-test-overridden"
	no := false
	setOverride(t, model, schemas.ModelCapabilities{SupportsFastMode: &no})
	assert.False(t, schemas.ResolveModelCaps(schemas.Anthropic, model).SupportsFastMode(DefaultSupportsFastMode(schemas.Anthropic, model)))
}

func TestSupportsFastMode_OverrideAbsent_FallbackTakesOver(t *testing.T) {
	// Fast mode is supported on Opus 4.6 and every Opus 4.7+ generation.
	assert.True(t, schemas.ResolveModelCaps(schemas.Anthropic, "claude-opus-4-6-20250514").SupportsFastMode(DefaultSupportsFastMode(schemas.Anthropic, "claude-opus-4-6-20250514")))
	assert.True(t, schemas.ResolveModelCaps(schemas.Anthropic, "claude-opus-4-7-20260401").SupportsFastMode(DefaultSupportsFastMode(schemas.Anthropic, "claude-opus-4-7-20260401")))
	assert.False(t, schemas.ResolveModelCaps(schemas.Anthropic, "claude-sonnet-4-5-20250929").SupportsFastMode(DefaultSupportsFastMode(schemas.Anthropic, "claude-sonnet-4-5-20250929")))
}

func TestSupportsSafeguards_OverrideHit(t *testing.T) {
	model := "non-claude-test-model-safeguards-yes"
	yes := true
	setOverride(t, model, schemas.ModelCapabilities{SupportsSafeguards: &yes})
	assert.True(t, schemas.ResolveModelCaps(schemas.Anthropic, model).SupportsSafeguards(DefaultSupportsSafeguards(schemas.Anthropic, model)))
}

func TestSupportsSafeguards_OverrideExplicitFalse(t *testing.T) {
	// Even on a name the substring fallback marks supported (Sonnet 5), an
	// explicit false override wins.
	model := "claude-sonnet-5-test-overridden"
	no := false
	setOverride(t, model, schemas.ModelCapabilities{SupportsSafeguards: &no})
	assert.False(t, schemas.ResolveModelCaps(schemas.Anthropic, model).SupportsSafeguards(DefaultSupportsSafeguards(schemas.Anthropic, model)))
}

// Catalog overrides can enable models outside the default model family gate.
func TestSupportsSafeguards_CloudOverrideEnables(t *testing.T) {
	model := "claude-haiku-4-5-cloud-enabled"
	yes := true
	// setOverride only answers for Anthropic, so register a resolver that covers
	// the cloud pairs this case is about.
	providerUtils.SetCapabilityResolver(func(_ schemas.ModelProvider, m string) *schemas.ModelCapabilities {
		if m == model {
			return &schemas.ModelCapabilities{SupportsSafeguards: &yes}
		}
		return nil
	})
	t.Cleanup(func() { providerUtils.SetCapabilityResolver(nil) })

	for _, provider := range []schemas.ModelProvider{schemas.Bedrock, schemas.Vertex, schemas.Azure} {
		assert.True(t, schemas.ResolveModelCaps(provider, model).SupportsSafeguards(DefaultSupportsSafeguards(provider, model)),
			"datasheet override must enable %s", provider)
	}
}

func TestSupportsSafeguards_OverrideAbsent_FallbackTakesOver(t *testing.T) {
	// Anthropic direct: supported on the auto-mode models (Sonnet 5, Opus 4.7+
	// covering 4.8 and 5, Haiku 5.5, Fable); Haiku 4.5, Sonnet 4.6 and Opus 4.5 are out.
	assert.True(t, schemas.ResolveModelCaps(schemas.Anthropic, "claude-sonnet-5").SupportsSafeguards(DefaultSupportsSafeguards(schemas.Anthropic, "claude-sonnet-5")))
	assert.True(t, schemas.ResolveModelCaps(schemas.Anthropic, "claude-haiku-5-5").SupportsSafeguards(DefaultSupportsSafeguards(schemas.Anthropic, "claude-haiku-5-5")))
	assert.True(t, schemas.ResolveModelCaps(schemas.Anthropic, "claude-opus-4-7-20260401").SupportsSafeguards(DefaultSupportsSafeguards(schemas.Anthropic, "claude-opus-4-7-20260401")))
	assert.True(t, schemas.ResolveModelCaps(schemas.Anthropic, "claude-opus-4-8").SupportsSafeguards(DefaultSupportsSafeguards(schemas.Anthropic, "claude-opus-4-8")))
	assert.True(t, schemas.ResolveModelCaps(schemas.Anthropic, "claude-opus-5").SupportsSafeguards(DefaultSupportsSafeguards(schemas.Anthropic, "claude-opus-5")))
	assert.True(t, schemas.ResolveModelCaps(schemas.Anthropic, "claude-fable-5-1").SupportsSafeguards(DefaultSupportsSafeguards(schemas.Anthropic, "claude-fable-5-1")))
	assert.False(t, schemas.ResolveModelCaps(schemas.Anthropic, "claude-haiku-4-5").SupportsSafeguards(DefaultSupportsSafeguards(schemas.Anthropic, "claude-haiku-4-5")))
	assert.False(t, schemas.ResolveModelCaps(schemas.Anthropic, "claude-sonnet-4-6").SupportsSafeguards(DefaultSupportsSafeguards(schemas.Anthropic, "claude-sonnet-4-6")))
	assert.False(t, schemas.ResolveModelCaps(schemas.Anthropic, "claude-opus-4-5-20251101").SupportsSafeguards(DefaultSupportsSafeguards(schemas.Anthropic, "claude-opus-4-5-20251101")))

	// Claude cloud surfaces share the supported model families.
	for _, provider := range []schemas.ModelProvider{schemas.Bedrock, schemas.BedrockMantle, schemas.Vertex, schemas.Azure} {
		for _, model := range []string{"claude-sonnet-5", "claude-opus-4-8", "claude-haiku-5-5", "claude-fable-5-1", "claude-haiku-4-5"} {
			assert.Equal(t, model != "claude-haiku-4-5", schemas.ResolveModelCaps(provider, model).SupportsSafeguards(DefaultSupportsSafeguards(provider, model)),
				"%s/%s must respect the model gate", provider, model)
		}
	}
}

func TestSupportsAdaptiveThinking_OverrideHit(t *testing.T) {
	model := "non-opus-test-model-adaptive-yes"
	yes := true
	setOverride(t, model, schemas.ModelCapabilities{SupportsAdaptiveThinking: &yes})
	assert.True(t, schemas.ResolveModelCaps(schemas.Anthropic, model).SupportsAdaptiveThinking(DefaultSupportsAdaptiveThinking(model)))
}

func TestSupportsAdaptiveThinking_OverrideMiss(t *testing.T) {
	// Opus 4.6 name (substring fallback would be true) but an explicit false
	// override wins.
	model := "claude-opus-4-6-overridden"
	no := false
	setOverride(t, model, schemas.ModelCapabilities{SupportsAdaptiveThinking: &no})
	assert.False(t, schemas.ResolveModelCaps(schemas.Anthropic, model).SupportsAdaptiveThinking(DefaultSupportsAdaptiveThinking(model)))
}

func TestSupportsAdaptiveThinking_OverrideAbsent_FallbackTakesOver(t *testing.T) {
	// Existing TestSupportsAdaptiveThinking already covers this; one
	// targeted assertion here as a smoke check.
	assert.True(t, schemas.ResolveModelCaps(schemas.Anthropic, "claude-opus-4-7-20260401").SupportsAdaptiveThinking(DefaultSupportsAdaptiveThinking("claude-opus-4-7-20260401")))
}

// ---- Stage 2C: tool-generation helpers ----

func TestComputerUseGeneration_OverrideNewGen(t *testing.T) {
	model := "non-opus-test-model-computer-new"
	setOverride(t, model, schemas.ModelCapabilities{
		ServerTools: map[string]string{"computer_use": string(AnthropicToolTypeComputer20251124)},
	})
	// Substring fallback would return ComputerUseGen20250124 (no opus/sonnet 4.x match).
	assert.Equal(t, ComputerUseGen20251124, ComputerUseGeneration(schemas.ResolveModelCaps(schemas.Anthropic, model)))
}

func TestComputerUseGeneration_OverrideOldGen(t *testing.T) {
	// Substring fallback for opus-4-6 would say new gen, but override
	// pinning it to the old computer_20250124 wins.
	model := "claude-opus-4-6-overridden-old-computer"
	setOverride(t, model, schemas.ModelCapabilities{
		ServerTools: map[string]string{"computer_use": string(AnthropicToolTypeComputer20250124)},
	})
	assert.Equal(t, ComputerUseGen20250124, ComputerUseGeneration(schemas.ResolveModelCaps(schemas.Anthropic, model)))
}

func TestComputerUseGeneration_OverrideAbsent_FallbackTakesOver(t *testing.T) {
	assert.Equal(t, ComputerUseGen20251124, ComputerUseGeneration(schemas.ResolveModelCaps(schemas.Anthropic, "claude-opus-4-7-20260401")))
	assert.Equal(t, ComputerUseGen20251124, ComputerUseGeneration(schemas.ResolveModelCaps(schemas.Anthropic, "claude-sonnet-4-6-20250514")))
	assert.Equal(t, ComputerUseGen20250124, ComputerUseGeneration(schemas.ResolveModelCaps(schemas.Anthropic, "claude-haiku-4-5-20251001")))
}

func TestTextEditorGeneration_OverrideNewGen(t *testing.T) {
	model := "non-opus-test-model-text-editor-new"
	setOverride(t, model, schemas.ModelCapabilities{
		ServerTools: map[string]string{"text_editor": string(AnthropicToolTypeTextEditor20250728)},
	})
	// Substring fallback would return ComputerUseGen20250124.
	assert.Equal(t, ComputerUseGen20251124, TextEditorGeneration(schemas.ResolveModelCaps(schemas.Anthropic, model)))
}

func TestTextEditorGeneration_OverrideOldGen(t *testing.T) {
	// Substring fallback for opus-4-6 would say new gen; override pinning
	// to text_editor_20250124 wins.
	model := "claude-opus-4-6-overridden-old-text-editor"
	setOverride(t, model, schemas.ModelCapabilities{
		ServerTools: map[string]string{"text_editor": string(AnthropicToolTypeTextEditor20250124)},
	})
	assert.Equal(t, ComputerUseGen20250124, TextEditorGeneration(schemas.ResolveModelCaps(schemas.Anthropic, model)))
}

func TestTextEditorGeneration_OverrideAbsent_FallbackTakesOver(t *testing.T) {
	assert.Equal(t, ComputerUseGen20251124, TextEditorGeneration(schemas.ResolveModelCaps(schemas.Anthropic, "claude-opus-4-7-20260401")))
	// sonnet-4-5 deliberately uses new-gen text_editor per docstring.
	assert.Equal(t, ComputerUseGen20251124, TextEditorGeneration(schemas.ResolveModelCaps(schemas.Anthropic, "claude-sonnet-4-5-20241022")))
	assert.Equal(t, ComputerUseGen20250124, TextEditorGeneration(schemas.ResolveModelCaps(schemas.Anthropic, "claude-3-5-sonnet-20241022")))
	// Haiku 5.5 rejects text_editor_20250124; Haiku 4.5 is unchanged.
	assert.Equal(t, ComputerUseGen20251124, TextEditorGeneration(schemas.ResolveModelCaps(schemas.Anthropic, "claude-haiku-5-5")))
	assert.Equal(t, ComputerUseGen20251124, TextEditorGeneration(schemas.ResolveModelCaps(schemas.Anthropic, "claude-haiku-5.5")))
	assert.Equal(t, ComputerUseGen20251124, TextEditorGeneration(schemas.ResolveModelCaps(schemas.Bedrock, "us.anthropic.claude-haiku-5-5")))
	assert.Equal(t, ComputerUseGen20250124, TextEditorGeneration(schemas.ResolveModelCaps(schemas.Anthropic, "claude-haiku-4-5-20251001")))
}

func TestTextEditor_Haiku55KeepsNewGenOnEveryRoute(t *testing.T) {
	const model = "claude-haiku-5-5"
	caps := schemas.ResolveModelCaps(schemas.Anthropic, model)

	t.Run("responses", func(t *testing.T) {
		tool := convertBifrostToolToAnthropic(caps, &schemas.ResponsesTool{
			Type: schemas.ResponsesToolType(AnthropicToolTypeTextEditor20250728),
		}, schemas.Anthropic, false)
		require.NotNil(t, tool)
		require.NotNil(t, tool.Type)
		assert.Equal(t, AnthropicToolTypeTextEditor20250728, *tool.Type)
		assert.Equal(t, "str_replace_based_edit_tool", tool.Name)
	})
	t.Run("chat completions", func(t *testing.T) {
		tool, ok := convertServerToolToAnthropic(schemas.ChatTool{
			Type: schemas.ChatToolType(AnthropicToolTypeTextEditor20250728),
			Name: "str_replace_based_edit_tool",
		}, caps, schemas.Anthropic)
		require.True(t, ok)
		require.NotNil(t, tool.Type)
		assert.Equal(t, AnthropicToolTypeTextEditor20250728, *tool.Type)
		assert.Equal(t, "str_replace_based_edit_tool", tool.Name)
	})
	t.Run("raw messages body", func(t *testing.T) {
		out, err := RemapRawToolVersionsForProvider([]byte(`{"model":"claude-haiku-5-5","tools":[{"type":"text_editor_20250728","name":"str_replace_based_edit_tool"}]}`), schemas.Anthropic, model)
		require.NoError(t, err)
		assert.JSONEq(t, `{"model":"claude-haiku-5-5","tools":[{"type":"text_editor_20250728","name":"str_replace_based_edit_tool"}]}`, string(out))
	})
}

func BenchmarkTextEditorGeneration(b *testing.B) {
	for _, model := range []string{"claude-haiku-5-5", "claude-sonnet-5-5", "claude-haiku-4-5"} {
		caps := schemas.ResolveModelCaps(schemas.Anthropic, model)
		b.Run(model, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				TextEditorGeneration(caps)
			}
		})
	}
}

// ---- server_tools now drives web_search / web_fetch too ----

// webSearchTypeFor converts a single web_search tool for the model and returns
// the dated Anthropic tool type Bifrost picked.
func webSearchTypeFor(t *testing.T, model string) AnthropicToolType {
	t.Helper()
	caps := schemas.ResolveModelCaps(schemas.Anthropic, model)
	tool := &schemas.ResponsesTool{Type: schemas.ResponsesToolTypeWebSearch}
	out := convertBifrostToolToAnthropic(caps, tool, schemas.Anthropic, false)
	require.NotNil(t, out)
	require.NotNil(t, out.Type)
	return *out.Type
}

func webFetchTypeFor(t *testing.T, model string) AnthropicToolType {
	t.Helper()
	caps := schemas.ResolveModelCaps(schemas.Anthropic, model)
	tool := &schemas.ResponsesTool{Type: schemas.ResponsesToolTypeWebFetch}
	out := convertBifrostToolToAnthropic(caps, tool, schemas.Anthropic, false)
	require.NotNil(t, out)
	require.NotNil(t, out.Type)
	return *out.Type
}

func TestWebSearchVersion_OverrideBeatsNameUpgrade(t *testing.T) {
	// The name fallback would upgrade a 4.6 model to web_search_20260209;
	// an explicit server_tools pin to the GA version must win.
	model := "claude-opus-4-6-pinned-web-search"
	setOverride(t, model, schemas.ModelCapabilities{
		ServerTools: map[string]string{ServerToolWebSearch: string(AnthropicToolTypeWebSearch20250305)},
	})
	assert.Equal(t, AnthropicToolTypeWebSearch20250305, webSearchTypeFor(t, model))
}

func TestWebSearchVersion_OverrideBeatsNameDowngrade(t *testing.T) {
	// The name fallback would leave this model on the GA version; the pin
	// opts it into dynamic filtering.
	model := "some-unrecognised-anthropic-model"
	setOverride(t, model, schemas.ModelCapabilities{
		ServerTools: map[string]string{ServerToolWebSearch: string(AnthropicToolTypeWebSearch20260209)},
	})
	assert.Equal(t, AnthropicToolTypeWebSearch20260209, webSearchTypeFor(t, model))
}

func TestWebSearchVersion_OverrideAbsent_FallbackTakesOver(t *testing.T) {
	assert.Equal(t, AnthropicToolTypeWebSearch20260209, webSearchTypeFor(t, "claude-opus-4-6-20250514"))
	assert.Equal(t, AnthropicToolTypeWebSearch20250305, webSearchTypeFor(t, "claude-haiku-4-5-20251001"))
}

func TestWebFetchVersion_OverrideBeatsNameUpgrade(t *testing.T) {
	model := "claude-opus-4-6-pinned-web-fetch"
	setOverride(t, model, schemas.ModelCapabilities{
		ServerTools: map[string]string{ServerToolWebFetch: string(AnthropicToolTypeWebFetch20250910)},
	})
	assert.Equal(t, AnthropicToolTypeWebFetch20250910, webFetchTypeFor(t, model))
}

func TestWebFetchVersion_OverrideAbsent_FallbackTakesOver(t *testing.T) {
	assert.Equal(t, AnthropicToolTypeWebFetch20260309, webFetchTypeFor(t, "claude-opus-4-6-20250514"))
	assert.Equal(t, AnthropicToolTypeWebFetch20250910, webFetchTypeFor(t, "claude-haiku-4-5-20251001"))
}

// Forced tool choice: Claude Fable 5.1 and Mythos 5.1 removed it, so
// tool_choice "any" and "tool" return a 400. Both converters drop a forced
// choice instead, leaving the model on the default "auto". The Responses
// converter is shared with the count_tokens path, which enforces the same
// validation upstream.

func forcedToolChoiceResponsesRequest(model string, tc *schemas.ResponsesToolChoice) *schemas.BifrostResponsesRequest {
	return &schemas.BifrostResponsesRequest{
		Provider: schemas.Anthropic,
		Model:    model,
		Input: []schemas.ResponsesMessage{{
			Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
			Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("What is the weather in Tokyo?")},
		}},
		Params: &schemas.ResponsesParameters{ToolChoice: tc},
	}
}

func forcedToolChoiceChatRequest(model string, tc *schemas.ChatToolChoice) *schemas.BifrostChatRequest {
	return &schemas.BifrostChatRequest{
		Provider: schemas.Anthropic,
		Model:    model,
		Input: []schemas.ChatMessage{{
			Role:    schemas.ChatMessageRoleUser,
			Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("What is the weather in Tokyo?")},
		}},
		Params: &schemas.ChatParameters{ToolChoice: tc},
	}
}

func TestForcedToolChoice_DroppedWhenUnsupported(t *testing.T) {
	ctx := schemas.NewBifrostContext(nil, schemas.NoDeadline)

	for _, model := range []string{"claude-fable-5-1", "claude-mythos-5-1", "claude-opus-5-5"} {
		t.Run(model+" responses any", func(t *testing.T) {
			req, err := ToAnthropicResponsesRequest(ctx, forcedToolChoiceResponsesRequest(model,
				&schemas.ResponsesToolChoice{ResponsesToolChoiceStr: schemas.Ptr("any")}))
			require.NoError(t, err)
			assert.Nil(t, req.ToolChoice, "forced tool choice must be dropped on %s", model)
		})

		t.Run(model+" responses named tool", func(t *testing.T) {
			req, err := ToAnthropicResponsesRequest(ctx, forcedToolChoiceResponsesRequest(model,
				&schemas.ResponsesToolChoice{ResponsesToolChoiceStruct: &schemas.ResponsesToolChoiceStruct{
					Type: schemas.ResponsesToolChoiceTypeFunction, Name: schemas.Ptr("get_weather")}}))
			require.NoError(t, err)
			assert.Nil(t, req.ToolChoice, "forced tool pin must be dropped on %s", model)
		})

		t.Run(model+" chat required", func(t *testing.T) {
			req, err := ToAnthropicChatRequest(ctx, forcedToolChoiceChatRequest(model,
				&schemas.ChatToolChoice{ChatToolChoiceStr: schemas.Ptr("required")}))
			require.NoError(t, err)
			assert.Nil(t, req.ToolChoice, "forced tool choice must be dropped on %s", model)
		})
	}

	t.Run("auto survives", func(t *testing.T) {
		req, err := ToAnthropicResponsesRequest(ctx, forcedToolChoiceResponsesRequest("claude-fable-5-1",
			&schemas.ResponsesToolChoice{ResponsesToolChoiceStr: schemas.Ptr("auto")}))
		require.NoError(t, err)
		require.NotNil(t, req.ToolChoice)
		assert.Equal(t, "auto", req.ToolChoice.Type)
	})

	t.Run("none survives", func(t *testing.T) {
		req, err := ToAnthropicResponsesRequest(ctx, forcedToolChoiceResponsesRequest("claude-fable-5-1",
			&schemas.ResponsesToolChoice{ResponsesToolChoiceStr: schemas.Ptr("none")}))
		require.NoError(t, err)
		require.NotNil(t, req.ToolChoice)
		assert.Equal(t, "none", req.ToolChoice.Type)
	})
}

func TestForcedToolChoice_KeptOnFable5(t *testing.T) {
	ctx := schemas.NewBifrostContext(nil, schemas.NoDeadline)

	// Fable 5 (and every earlier Claude) still supports forced tool use.
	req, err := ToAnthropicResponsesRequest(ctx, forcedToolChoiceResponsesRequest("claude-fable-5",
		&schemas.ResponsesToolChoice{ResponsesToolChoiceStr: schemas.Ptr("any")}))
	require.NoError(t, err)
	require.NotNil(t, req.ToolChoice)
	assert.Equal(t, "any", req.ToolChoice.Type)

	req, err = ToAnthropicResponsesRequest(ctx, forcedToolChoiceResponsesRequest("claude-opus-5",
		&schemas.ResponsesToolChoice{ResponsesToolChoiceStr: schemas.Ptr("required")}))
	require.NoError(t, err)
	require.NotNil(t, req.ToolChoice)
	assert.Equal(t, "any", req.ToolChoice.Type)
}

func TestForcedToolChoice_DatasheetOutranksFallback(t *testing.T) {
	ctx := schemas.NewBifrostContext(nil, schemas.NoDeadline)

	t.Run("row re-enables forced tool use on fable 5.1", func(t *testing.T) {
		yes := true
		setOverride(t, "claude-fable-5-1", schemas.ModelCapabilities{SupportsForcedToolChoice: &yes})

		req, err := ToAnthropicResponsesRequest(ctx, forcedToolChoiceResponsesRequest("claude-fable-5-1",
			&schemas.ResponsesToolChoice{ResponsesToolChoiceStr: schemas.Ptr("any")}))
		require.NoError(t, err)
		require.NotNil(t, req.ToolChoice)
		assert.Equal(t, "any", req.ToolChoice.Type)
	})

	t.Run("row disables forced tool use on a model the fallback allows", func(t *testing.T) {
		no := false
		setOverride(t, "claude-opus-5", schemas.ModelCapabilities{SupportsForcedToolChoice: &no})

		req, err := ToAnthropicResponsesRequest(ctx, forcedToolChoiceResponsesRequest("claude-opus-5",
			&schemas.ResponsesToolChoice{ResponsesToolChoiceStr: schemas.Ptr("any")}))
		require.NoError(t, err)
		assert.Nil(t, req.ToolChoice)
	})
}

func TestBetweenToolsThinking_OverrideHit(t *testing.T) {
	yes := true
	setOverride(t, "claude-sonnet-5", schemas.ModelCapabilities{SupportsBetweenToolsThinking: &yes})
	got := BetweenToolsThinking(schemas.ResolveModelCaps(schemas.Anthropic, "claude-sonnet-5"), nil)
	require.NotNil(t, got)
	assert.Equal(t, "between_tools", got.Type)
}

func TestBetweenToolsThinking_OverrideAbsent_FallbackTakesOver(t *testing.T) {
	providerUtils.SetCapabilityResolver(nil)
	assert.True(t, DefaultSupportsBetweenToolsThinking("global.anthropic.claude-sonnet-5-5"))
	assert.True(t, DefaultSupportsBetweenToolsThinking("claude-sonnet-5-5@20260901"))
	assert.False(t, DefaultSupportsBetweenToolsThinking("claude-sonnet-5"))
	assert.False(t, DefaultSupportsBetweenToolsThinking("claude-sonnet-4-5"))
	assert.False(t, DefaultSupportsBetweenToolsThinking("claude-opus-5-5"))
}

// setProviderOverride installs a resolver answering for one (provider, model) pair. Datasheet
// records are keyed per provider, so a Vertex record must not leak onto Anthropic or Bedrock.
func setProviderOverride(t *testing.T, provider schemas.ModelProvider, model string, ov schemas.ModelCapabilities) {
	t.Helper()
	providerUtils.SetCapabilityResolver(func(p schemas.ModelProvider, m string) *schemas.ModelCapabilities {
		if p == provider && m == model {
			return &ov
		}
		return nil
	})
	t.Cleanup(func() { providerUtils.SetCapabilityResolver(nil) })
}

// perMessageEffortRawBody is the Claude Code 2.1.285 shape: a text-bearing role:"system"
// message carrying output_config next to the top-level output_config.
const perMessageEffortRawBody = `{"model":"claude-opus-5-5","max_tokens":64,"output_config":{"effort":"medium"},"messages":[` +
	`{"role":"user","content":[{"type":"text","text":"hi"}]},` +
	`{"role":"system","content":[{"type":"text","text":"reminder"}],"output_config":{"effort":"medium"}}]}`

func TestSupportsPerMessageOutputConfig_FallbackIsHardcodedState(t *testing.T) {
	// No datasheet record: the docs' availability table per surface.
	// https://platform.claude.com/docs/en/build-with-claude/effort-per-message
	for _, tc := range []struct {
		provider schemas.ModelProvider
		model    string
		want     bool
	}{
		{schemas.Anthropic, "claude-opus-5-5", true},
		{schemas.Anthropic, "claude-opus-5", true},
		{schemas.Anthropic, "claude-sonnet-5-5", true},
		{schemas.Anthropic, "claude-haiku-5-5", true},
		{schemas.Anthropic, "claude-fable-5-1", true},
		{schemas.Anthropic, "claude-mythos-5-1", true},
		{schemas.Anthropic, "claude-fable-5-2", true},
		{schemas.Anthropic, "claude-mythos-5-2", true},
		{schemas.Anthropic, "claude-fable-5", false},
		{schemas.Anthropic, "claude-mythos-5", false},
		{schemas.Anthropic, "claude-sonnet-5", false},
		{schemas.Anthropic, "claude-opus-4-8", false},
		{schemas.Anthropic, "claude-haiku-4-5", false},
		{schemas.Vertex, "claude-opus-5-5", true},
		{schemas.Vertex, "claude-sonnet-5-5", true},
		{schemas.Vertex, "claude-haiku-5-5", true},
		{schemas.Vertex, "claude-fable-5-2", true},
		{schemas.Vertex, "claude-sonnet-5", false},
		{schemas.Azure, "claude-opus-5-5", true},
		{schemas.Azure, "claude-sonnet-5-5", true},
		{schemas.Azure, "claude-opus-4-8", false},
		{schemas.BedrockMantle, "anthropic.claude-opus-5-5", true},
		{schemas.BedrockMantle, "anthropic.claude-fable-5-1", true},
		{schemas.BedrockMantle, "anthropic.claude-mythos-5-1", true},
		{schemas.BedrockMantle, "anthropic.claude-opus-5", false},
		{schemas.BedrockMantle, "anthropic.claude-sonnet-5-5", false},
		{schemas.BedrockMantle, "anthropic.claude-fable-5-2", false},
		{schemas.Bedrock, "global.anthropic.claude-opus-5-5", true},
		{schemas.Bedrock, "us.anthropic.claude-fable-5-1", true},
		{schemas.Bedrock, "global.anthropic.claude-fable-5-2", true},
		{schemas.Bedrock, "global.anthropic.claude-mythos-5-2", true},
		{schemas.Bedrock, "global.anthropic.claude-mythos-5-1", false},
		{schemas.Bedrock, "global.anthropic.claude-opus-5", false},
		{schemas.Bedrock, "global.anthropic.claude-haiku-5-5", false},
		{schemas.DeepSeek, "claude-opus-5-5", false},
	} {
		assert.Equal(t, tc.want, supportsPerMessageOutputConfig(schemas.ResolveModelCaps(tc.provider, tc.model)), "%s %s", tc.provider, tc.model)
	}
}

// A model a surface starts serving is enabled from the datasheet, and the beta reaches the wire:
// the provider-level flag that gates the header is on for every Claude surface.
func TestSupportsPerMessageOutputConfig_DatasheetTrueEnablesMantleModel(t *testing.T) {
	const model = "anthropic.claude-sonnet-5-5"
	yes := true
	setProviderOverride(t, schemas.BedrockMantle, model, schemas.ModelCapabilities{SupportsMidConvOutputConfig: &yes})
	body := []byte(strings.Replace(perMessageEffortRawBody, "claude-opus-5-5", model, 1))

	assert.True(t, supportsPerMessageOutputConfig(schemas.ResolveModelCaps(schemas.BedrockMantle, model)))
	// The record is per provider: Bedrock keeps the hardcoded answer.
	assert.False(t, supportsPerMessageOutputConfig(schemas.ResolveModelCaps(schemas.Bedrock, model)))

	t.Run("raw strip keeps the field", func(t *testing.T) {
		out, err := StripUnsupportedFieldsFromRawBody(body, schemas.BedrockMantle, model)
		require.NoError(t, err)
		assert.Equal(t, "medium", providerUtils.GetJSONField(out, "messages.1.output_config.effort").String(), "body=%s", out)
	})

	t.Run("conversion forwards the override", func(t *testing.T) {
		var input []schemas.ResponsesMessage
		require.NoError(t, schemas.Unmarshal([]byte(`[
			{"type":"message","role":"user","content":"Say hello."},
			{"type":"message","role":"system","content":[],"output_config":{"effort":"low"}}
		]`), &input))
		out, err := ToAnthropicResponsesRequest(effortTestCtx(t), &schemas.BifrostResponsesRequest{
			Provider: schemas.BedrockMantle,
			Model:    model,
			Input:    input,
			Params:   &schemas.ResponsesParameters{MaxOutputTokens: schemas.Ptr(128)},
		})
		require.NoError(t, err)
		msgs, wire := jsonArrayOfObjects(t, out.Messages)
		require.Len(t, msgs, 2, "override dropped although the datasheet enables it: %s", wire)
		assertEffortOnlySystemMessage(t, msgs[1], "low", wire)
	})

	t.Run("beta header injected and forwarded", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		require.NoError(t, AddMissingBetaHeadersToContextFromRawBody(ctx, body, schemas.BedrockMantle))
		assert.Contains(t, FilterBetaHeadersForProvider(MergeBetaHeaders(ctx, nil), schemas.BedrockMantle), AnthropicMidConversationOutputConfigBetaHeader)
	})
}

func TestSupportsPerMessageOutputConfig_DatasheetFalseDisablesAnthropic(t *testing.T) {
	no := false
	setProviderOverride(t, schemas.Anthropic, "claude-opus-5-5", schemas.ModelCapabilities{SupportsMidConvOutputConfig: &no})

	assert.False(t, supportsPerMessageOutputConfig(schemas.ResolveModelCaps(schemas.Anthropic, "claude-opus-5-5")))
	out, err := StripUnsupportedFieldsFromRawBody([]byte(perMessageEffortRawBody), schemas.Anthropic, "claude-opus-5-5")
	require.NoError(t, err)
	assert.False(t, providerUtils.JSONFieldExists(out, "messages.1.output_config"), "body=%s", out)
	assert.Equal(t, "medium", providerUtils.GetJSONField(out, "output_config.effort").String(), "top-level effort must survive")
}

// The Anthropic converter ignores the older supports_mid_conversation_system_messages key, which
// production holds false so released gateways keep inlining: with it false on every row, this
// build still takes the native form wherever DefaultSupportsMidConversationSystem says so,
// including a Claude 5.x version the datasheet has not seen yet.
func TestMidConversationSystemSupported_IgnoresOlderKey(t *testing.T) {
	no := false
	providerUtils.SetCapabilityResolver(func(schemas.ModelProvider, string) *schemas.ModelCapabilities {
		return &schemas.ModelCapabilities{SupportsMidConversationSystem: &no}
	})
	t.Cleanup(func() { providerUtils.SetCapabilityResolver(nil) })

	for _, tc := range []struct {
		provider schemas.ModelProvider
		model    string
		want     bool
	}{
		{schemas.Bedrock, "us.anthropic.claude-opus-5-5", true},
		{schemas.Bedrock, "anthropic.claude-opus-5-20261001-v1:0", true},
		{schemas.Bedrock, "us.anthropic.claude-opus-5-6", true},
		{schemas.Bedrock, "us-gov.anthropic.claude-sonnet-5-5", true},
		{schemas.Vertex, "claude-opus-5-5@20261101", true},
		{schemas.Vertex, "claude-fable-5-1", true},
		{schemas.Azure, "claude-opus-5", true},
		{schemas.BedrockMantle, "anthropic.claude-haiku-5-5", true},
		{schemas.Anthropic, "claude-opus-5-5", true},
		{schemas.Bedrock, "us.anthropic.claude-opus-6", false},
		{schemas.Bedrock, "us.anthropic.claude-sonnet-5", false},
		{schemas.Vertex, "claude-mythos-5", false},
		{schemas.Bedrock, "anthropic.claude-opus-4-8", false},
		{schemas.OpenRouter, "anthropic/claude-opus-5-5", false},
	} {
		assert.Equal(t, tc.want, midConversationSystemSupported(schemas.ResolveModelCaps(tc.provider, tc.model)), "%s/%s", tc.provider, tc.model)
	}
}

// supports_native_mid_conversation_system wins over the default both ways: false turns the
// native form off for a model the default enables, and true turns it on for a model the default
// does not know yet (a new Claude generation needs no release).
func TestMidConversationSystemSupported_NativeKeyWins(t *testing.T) {
	no, yes := false, true
	t.Cleanup(func() { providerUtils.SetCapabilityResolver(nil) })
	for _, tc := range []struct {
		provider schemas.ModelProvider
		model    string
		native   bool
	}{
		{schemas.Bedrock, "us.anthropic.claude-opus-5-5", false},
		{schemas.Anthropic, "claude-opus-5-5", false},
		{schemas.Bedrock, "us.anthropic.claude-opus-6", true},
		{schemas.Vertex, "claude-opus-6", true},
	} {
		native := &no
		if tc.native {
			native = &yes
		}
		providerUtils.SetCapabilityResolver(func(schemas.ModelProvider, string) *schemas.ModelCapabilities {
			return &schemas.ModelCapabilities{SupportsMidConversationSystem: &no, SupportsNativeMidConversationSystem: native}
		})
		assert.Equal(t, tc.native, midConversationSystemSupported(schemas.ResolveModelCaps(tc.provider, tc.model)), "%s/%s native=%v", tc.provider, tc.model, tc.native)
	}
}
