package schemas

import (
	"bytes"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDocumentCitationsDeepCopyIsolation(t *testing.T) {
	const content = `[{"type":"text","text":"Budget: $4.2M."}]`
	chat := ChatMessage{Role: ChatMessageRoleUser, Content: &ChatMessageContent{ContentBlocks: []ChatContentBlock{{
		Type: ChatContentBlockTypeFile, File: &ChatInputFile{FileContent: json.RawMessage(content)},
		Citations: &Citations{Enabled: Ptr(true)},
	}}}}
	copiedChat := DeepCopyChatMessage(chat)
	require.Equal(t, chat, copiedChat)
	copiedChat.Content.ContentBlocks[0].File.FileContent[0] = ' '
	require.Equal(t, content, string(chat.Content.ContentBlocks[0].File.FileContent))

	responses := chat.ToResponsesMessages()[0]
	copiedResponses := DeepCopyResponsesMessage(responses)
	require.Equal(t, responses, copiedResponses)
	copiedResponses.Content.ContentBlocks[0].FileContent[0] = ' '
	require.Equal(t, content, string(responses.Content.ContentBlocks[0].FileContent))

	output := ResponsesMessage{Content: &ResponsesMessageContent{ContentBlocks: []ResponsesMessageContentBlock{{
		Type: ResponsesOutputMessageContentTypeText,
		ResponsesOutputMessageContentText: &ResponsesOutputMessageContentText{Annotations: []ResponsesOutputMessageContentTextAnnotation{{
			Type: "content_block_location", Index: Ptr(0), StartBlockIndex: Ptr(0), EndBlockIndex: Ptr(1),
			SourceContent: []string{"Budget: ", "$4.2M."}, Source: Ptr("pack"),
		}}},
	}}}}
	copiedOutput := DeepCopyResponsesMessage(output)
	require.Equal(t, output, copiedOutput)
	annotation := &copiedOutput.Content.ContentBlocks[0].Annotations[0]
	annotation.SourceContent[0] = "changed"
	require.Equal(t, []string{"Budget: ", "$4.2M."}, output.Content.ContentBlocks[0].Annotations[0].SourceContent)
}

func TestSanitizeImageURLDefaultRejectsNonHTTPSchemes(t *testing.T) {
	// The no-args overload must keep the historical http/https-only policy. Providers
	// that legitimately accept other schemes (gs://, file://, ...) must opt in via
	// SanitizeImageURLWithAllowedSchemes — otherwise a future caller silently inherits
	// a wider attack/regression surface.
	_, err := SanitizeImageURL("gs://my-bucket/path/image.png")
	require.Error(t, err)
	assert.Contains(t, err.Error(), `URL scheme "gs" is not allowed`)

	_, err = SanitizeImageURL("file:///etc/passwd")
	require.Error(t, err)
}

func TestSanitizeImageURLWithAllowedSchemesAcceptsOptIn(t *testing.T) {
	sanitizedURL, err := SanitizeImageURLWithAllowedSchemes(" gs://my-bucket/path/image.png ", "http", "https", "gs")
	require.NoError(t, err)
	assert.Equal(t, "gs://my-bucket/path/image.png", sanitizedURL)
}

func TestSanitizeImageURLWithAllowedSchemesRejectsUnlisted(t *testing.T) {
	_, err := SanitizeImageURLWithAllowedSchemes("gs://my-bucket/path/image.png", "http", "https")
	require.Error(t, err)
	assert.Contains(t, err.Error(), `URL scheme "gs" is not allowed`)
}

func TestSanitizeImageURLWithEmptyAllowlistRejects(t *testing.T) {
	// Empty allowlist means "no non-data URL is acceptable" — an explicit denial,
	// not "fall back to defaults".
	_, err := SanitizeImageURLWithAllowedSchemes("https://example.com/foo.png")
	require.Error(t, err)
	assert.Contains(t, err.Error(), `no schemes permitted`)
}

func TestSanitizeImageURLDataURLUnaffectedByAllowlist(t *testing.T) {
	dataURL := "data:image/png;base64,iVBORw0KGgo="
	got, err := SanitizeImageURL(dataURL)
	require.NoError(t, err)
	assert.Equal(t, dataURL, got)

	got, err = SanitizeImageURLWithAllowedSchemes(dataURL)
	require.NoError(t, err)
	assert.Equal(t, dataURL, got)
}

func TestSupportsGrokReasoningEffort(t *testing.T) {
	// Deny-listed: models confirmed to reject reasoning_effort.
	denied := []string{
		"grok-3",
		"grok-4",
		"grok-4-0709",   // dated alias must normalize to grok-4
		"grok-4-latest", // channel alias must normalize to grok-4
		"xai/grok-4",    // routing prefix must be stripped
		"grok-4-fast-reasoning",
		"grok-4-1-fast-reasoning",
		"grok-code-fast-1",
	}
	for _, m := range denied {
		assert.False(t, SupportsGrokReasoningEffort(m), "expected %q to be denied", m)
	}

	// Allowed: current generation, plus anything unrecognized (fail open).
	allowed := []string{
		"grok-3-mini",
		"grok-4.3",
		"grok-4.5",
		"grok-4.6",
		"grok-4.20-0309-reasoning",
		"grok-4.20-multi-agent-0309",
		"grok-5", // unknown future model must not be silently stripped
	}
	for _, m := range allowed {
		assert.True(t, SupportsGrokReasoningEffort(m), "expected %q to be allowed", m)
	}
}
func TestParseDataURL(t *testing.T) {
	tests := []struct {
		name              string
		dataURL           string
		expectedMediaType string
		expectedBase64    bool
		expectedPayload   string
		expectedOK        bool
	}{
		{"Base64", "data:image/png;base64,iVBORw0KGgo=", "image/png", true, "iVBORw0KGgo=", true},
		// Browsers and OpenAI-compatible clients routinely emit a charset parameter;
		// dropping the whole URL on the floor shipped "data:..." as the payload.
		{"MediaTypeParameter", "data:text/plain;charset=utf-8;base64,QUJD", "text/plain", true, "QUJD", true},
		{"ParameterWithoutBase64", "data:text/plain;charset=utf-8,Hello%20World", "text/plain", false, "Hello%20World", true},
		{"Uppercase", "data:IMAGE/PNG;BASE64,iVBORw0KGgo=", "image/png", true, "iVBORw0KGgo=", true},
		{"OfficeDocument", "data:application/vnd.openxmlformats-officedocument.spreadsheetml.sheet;base64,UEsDBBQ", "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet", true, "UEsDBBQ", true},
		{"PayloadWithNewlines", "data:image/png;base64,iVBOR\nw0KGgo=", "image/png", true, "iVBOR\nw0KGgo=", true},
		{"MissingMediaType", "data:;base64,iVBORw0KGgo=", "", false, "", false},
		{"MissingPayload", "data:image/png;base64,", "", false, "", false},
		{"NotADataURL", "https://example.com/image.png", "", false, "", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mediaType, isBase64, payload, ok := ParseDataURL(tt.dataURL)
			assert.Equal(t, tt.expectedOK, ok)
			assert.Equal(t, tt.expectedMediaType, mediaType)
			assert.Equal(t, tt.expectedBase64, isBase64)
			assert.Equal(t, tt.expectedPayload, payload)
		})
	}
}

func TestExtractURLTypeInfoDropsMediaTypeParameters(t *testing.T) {
	info := ExtractURLTypeInfo("data:text/plain;charset=utf-8;base64,QUJD")
	require.NotNil(t, info.MediaType)
	assert.Equal(t, "text/plain", *info.MediaType)
	assert.Equal(t, ImageContentTypeBase64, info.Type)
	require.NotNil(t, info.DataURLWithoutPrefix)
	assert.Equal(t, "QUJD", *info.DataURLWithoutPrefix)
}

func TestSanitizeImageURLAcceptsDataURLWithParameters(t *testing.T) {
	dataURL := "data:image/png;charset=binary;base64,iVBORw0KGgo="
	got, err := SanitizeImageURL(dataURL)
	require.NoError(t, err)
	assert.Equal(t, dataURL, got)

	// A data URL with no media type stays invalid: providers reject "data:;base64,...".
	_, err = SanitizeImageURL("data:;base64,iVBORw0KGgo=")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "invalid data URL format")
}

// TestIsGPT56ModelRequiresRevisionBoundary pins both halves of the family check.
// The substring form is deliberate - catalog ids carry region and vendor
// namespaces, so a prefix test would miss them - but the needle has to end on a
// revision boundary, or a later dot-revision such as gpt-5.60 is mistaken for a
// member of the family and is handed a prompt_cache_breakpoint it never declared.
func TestIsGPT56ModelRequiresRevisionBoundary(t *testing.T) {
	for _, model := range []string{
		"gpt-5.6",
		"GPT-5.6",
		"azure/eu/gpt-5.6",
		"openai.gpt-5.6-terra",
		"gpt-5.6-mini",
	} {
		assert.True(t, IsGPT56Model(model), "expected %q to resolve as gpt-5.6 family", model)
	}

	for _, model := range []string{
		"gpt-5.60",
		"gpt-5.61-preview",
		"azure/eu/gpt-5.65",
		"gpt-5.5",
		"gpt-5",
	} {
		assert.False(t, IsGPT56Model(model), "expected %q NOT to resolve as gpt-5.6 family", model)
	}
}

// TestModelSupportsPromptCacheBreakpointCoversGPT6 pins that the breakpoint fallback,
// and the prompt-caching fallback built on it, include the gpt-6 family.
func TestModelSupportsPromptCacheBreakpointCoversGPT6(t *testing.T) {
	for _, model := range []string{"gpt-5.6-sol", "gpt-6-astra", "azure/gpt-6-astra", "openai.gpt-6-astra"} {
		assert.True(t, ModelSupportsPromptCacheBreakpoint(model), model)
	}
	for _, model := range []string{"gpt-5.5", "gpt-5", "gpt-4o"} {
		assert.False(t, ModelSupportsPromptCacheBreakpoint(model), model)
	}
	assert.True(t, ModelSupportsPromptCaching(OpenAI, "gpt-6-astra"))
	assert.True(t, ModelSupportsPromptCaching(BedrockMantle, "openai.gpt-6-astra"))
	assert.False(t, ModelSupportsPromptCaching(OpenAI, "gpt-5.5"))
}

func TestSplitModelAndVersion(t *testing.T) {
	for _, tc := range []struct{ id, base, version string }{
		{"", "", ""},
		{"gpt-4.1-mini-2024-09-12", "gpt-4.1-mini", "2024-09-12"},
		{"2024-09-12", "", "2024-09-12"},
		{"prefix2024-09-12", "prefix2024-09-12", ""},
		{"claude-sonnet-4-20250514", "claude-sonnet-4", "20250514"},
		{"provider/my--model-v1.2.3", "provider/my--model", "v1.2.3"},
		{"gemini-2.5-flash-preview", "gemini-2.5-flash", "preview"},
		{"claude-sonnet-4.5", "claude-sonnet-4.5", ""},
		{"alpha", "alpha", ""},
		{"trailing-", "trailing-", ""},
	} {
		if base, version := SplitModelAndVersion(tc.id); base != tc.base || version != tc.version {
			t.Errorf("SplitModelAndVersion(%q) = (%q, %q), want (%q, %q)", tc.id, base, version, tc.base, tc.version)
		}
	}
}

func BenchmarkSplitModelAndVersion(b *testing.B) {
	for _, id := range []string{"gpt-4o-mini", "gpt-4.1-mini-2024-09-12", "gemini-2.5-flash-preview"} {
		b.Run(id, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				SplitModelAndVersion(id)
			}
		})
	}
}

func BenchmarkParseModelString(b *testing.B) {
	for _, id := range []string{"gpt-4o", "openai/gpt-4o", "openrouter/openai/gpt-4o", "meta-llama/Llama-3.1-8B"} {
		b.Run(id, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				ParseModelString(id, Gemini)
			}
		})
	}
}

// TestParseModelString pins how a model string is split into a provider and a model: only on the
// first slash, and only when what precedes it is a provider Bifrost knows, so a namespaced model
// keeps its namespace. A custom provider splits while it is registered, and a standard provider
// stays known even when something tries to unregister it.
func TestParseModelString(t *testing.T) {
	for _, tc := range []struct {
		name         string
		model        string
		fallback     ModelProvider
		wantProvider ModelProvider
		wantModel    string
	}{
		{"a provider prefix", "openai/gpt-4o", "", OpenAI, "gpt-4o"},
		{"a bare model", "gpt-4o", "", "", "gpt-4o"},
		{"a bare model takes the default provider", "gpt-4o", Anthropic, Anthropic, "gpt-4o"},
		{"a namespace is not a provider", "meta-llama/Llama-3.1-8B", "", "", "meta-llama/Llama-3.1-8B"},
		{"a namespace keeps the default provider", "meta-llama/Llama-3.1-8B", HuggingFace, HuggingFace, "meta-llama/Llama-3.1-8B"},
		{"only the first slash splits", "openrouter/anthropic/claude-3.5-sonnet", "", OpenRouter, "anthropic/claude-3.5-sonnet"},
		{"a deep model path", "fireworks/accounts/fireworks/models/llama-v3p1-8b-instruct", "", Fireworks, "accounts/fireworks/models/llama-v3p1-8b-instruct"},
		{"a prefixed model beats the default provider", "vertex/gemini-2.5-flash", OpenAI, Vertex, "gemini-2.5-flash"},
		{"a provider with nothing after it", "anthropic/", "", Anthropic, ""},
		{"provider names are case-sensitive", "OpenAI/gpt-4o", "", "", "OpenAI/gpt-4o"},
		{"a leading slash names no provider", "/gpt-4o", "", "", "/gpt-4o"},
		{"an unregistered custom provider is a namespace", "harness-parse-custom/gpt-4o", "", "", "harness-parse-custom/gpt-4o"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provider, model := ParseModelString(tc.model, tc.fallback)
			assert.Equal(t, tc.wantProvider, provider)
			assert.Equal(t, tc.wantModel, model)
		})
	}

	t.Run("a custom provider splits only while it is registered", func(t *testing.T) {
		custom := ModelProvider("harness-parse-custom")
		RegisterKnownProvider(custom)
		t.Cleanup(func() { UnregisterKnownProvider(custom) })
		provider, model := ParseModelString("harness-parse-custom/gpt-4o", "")
		assert.Equal(t, custom, provider)
		assert.Equal(t, "gpt-4o", model)

		UnregisterKnownProvider(custom)
		provider, model = ParseModelString("harness-parse-custom/gpt-4o", "")
		assert.Equal(t, ModelProvider(""), provider)
		assert.Equal(t, "harness-parse-custom/gpt-4o", model)
	})

	t.Run("a standard provider cannot be unregistered", func(t *testing.T) {
		UnregisterKnownProvider(OpenAI)
		provider, model := ParseModelString("openai/gpt-4o", "")
		require.Equal(t, OpenAI, provider)
		assert.Equal(t, "gpt-4o", model)
	})
}

func TestIsClefModel(t *testing.T) {
	for _, model := range []string{"clef", "clef-flash", "clef-omni", "@cf/cloudflare/clef", "@cf/cloudflare/clef-flash", "@cf/cloudflare/clef-omni"} {
		assert.True(t, IsClefModel(model), model)
	}
	for _, model := range []string{"Clef-Flash", "cloudflare/clef", "@cf/meta/llama-4-scout-17b-16e-instruct", ""} {
		assert.False(t, IsClefModel(model), model)
	}
}

func TestIsAmazonErgoModel(t *testing.T) {
	for _, model := range []string{"amazon.ergo-1.0", "global.amazon.ergo-1.0", "us.amazon.ergo-1.0", "Global.Amazon.Ergo-1.0"} {
		assert.True(t, IsAmazonErgoModel(model), model)
	}
	for _, model := range []string{"amazon.nova-pro-v1:0", "ergo-1.0", "openrouter/amazon/ergo-1.0", ""} {
		assert.False(t, IsAmazonErgoModel(model), model)
	}
}

func TestIsFireworksDecisionModel(t *testing.T) {
	for _, model := range []string{"accounts/fireworks/models/rune", "fireworks/rune", "rune", "Accounts/Fireworks/Models/Rune", "accounts/fireworks/models/rune-flash"} {
		assert.True(t, IsFireworksDecisionModel(model), model)
	}
	for _, model := range []string{"accounts/fireworks/models/glm-5p3-flash", "accounts/acme/models/rune", "accounts/fireworks/models/runebook", "fireworks/accounts/fireworks/models/rune", "run", ""} {
		assert.False(t, IsFireworksDecisionModel(model), model)
	}
}

func TestIsBasetenDecisionModel(t *testing.T) {
	for _, model := range []string{"decision-models/baseten-joey-2b-latest", "decision-models/baseten-elephant-9b-latest", "Decision-Models/baseten-mammoth-27b-latest"} {
		assert.True(t, IsBasetenDecisionModel(model), model)
	}
	for _, model := range []string{"zai-org/GLM-5.3", "baseten/decision-models/baseten-joey-2b-latest", "decision-models", ""} {
		assert.False(t, IsBasetenDecisionModel(model), model)
	}
}

func TestIsGeminiDecisionModel(t *testing.T) {
	for _, model := range []string{"gemini-decision-1", "models/gemini-decision-1", "Gemini-Decision-2-preview"} {
		assert.True(t, IsGeminiDecisionModel(model), model)
	}
	for _, model := range []string{"gemini-3-flash", "gemini-2.5-flash-lite", "gemini/gemini-decision-1", "gemini-decision", ""} {
		assert.False(t, IsGeminiDecisionModel(model), model)
	}
}

func TestIsPerplexityDeciderModel(t *testing.T) {
	for _, model := range []string{"pplx-decider-v1-27b", "pplx-decider-v1.1-27b", "pplx-decider-v1.1-27b-20261006", "PPLX-Decider-v1.1-27b"} {
		assert.True(t, IsPerplexityDeciderModel(model), model)
	}
	for _, model := range []string{"sonar-pro", "perplexity/pplx-decider-v1.1-27b", "decider", ""} {
		assert.False(t, IsPerplexityDeciderModel(model), model)
	}
}

func TestIsMicrosoftDecisionModel(t *testing.T) {
	for _, model := range []string{"Microsoft-Decision-1", "microsoft-decision-1", "Microsoft-Decision-2"} {
		assert.True(t, IsMicrosoftDecisionModel(model), model)
	}
	for _, model := range []string{"Decision-1", "azure/Microsoft-Decision-1", "gpt-6-luna", "decision", ""} {
		assert.False(t, IsMicrosoftDecisionModel(model), model)
	}
}

func TestIsDatabricksDecisionModel(t *testing.T) {
	for _, model := range []string{"ai_decide", "AI_DECIDE", "system.ai.openjev-qwen35-4b", "system.ai.typesafeai-jev-1-14-0"} {
		assert.True(t, IsDatabricksDecisionModel(model), model)
	}
	for _, model := range []string{"databricks/ai_decide", "ai-decide", "ai_decide_v2", "ai_classify", "databricks-claude-sonnet-4", ""} {
		assert.False(t, IsDatabricksDecisionModel(model), model)
	}
}

func TestIsDatabricksSystemOneModel(t *testing.T) {
	for _, model := range []string{
		"system.ai.openjev-qwen35-4b", "System.AI.OpenJev-Qwen35-4B",
		"system.ai.typesafeai-jev-1-14-0", "system.ai.typesafeai-jev-1-15-0",
	} {
		assert.True(t, IsDatabricksSystemOneModel(model), model)
	}
	// Serving endpoint names and bare names are not Unity Catalog model services, the only
	// names the systemone endpoint takes.
	for _, model := range []string{
		"databricks-openjev-qwen35-4b", "databricks-typesafeai-jev-1-14-0", "openjev-qwen35-4b",
		"main.default.openjev-qwen35-4b", "system.ai.claude-sonnet-4-5",
		"ai_decide", "databricks-claude-sonnet-4", "jev-1.13", "typesafe/jev-latest", "",
	} {
		assert.False(t, IsDatabricksSystemOneModel(model), model)
	}
}

func TestIsOllamaDecisionModel(t *testing.T) {
	for _, model := range []string{"nimble", "nimble:latest", "nimble-2", "tev1:0.8b", "tev1-mini", "clef", "clef-flash", "clef-omni", "Clef-Flash:9b", "laya", "laya-multilingual"} {
		assert.True(t, IsOllamaDecisionModel(model), model)
	}
	for _, model := range []string{"llama3.1:latest", "ollama/nimble", "", ":nimble", "tev2"} {
		assert.False(t, IsOllamaDecisionModel(model), model)
	}
}

// Deep copies feed prompt-cache injection and provider converters; a dropped ttl
// silently turns a 12h breakpoint into 30m.
func TestDeepCopy_PromptCacheBreakpointTTL(t *testing.T) {
	bp := func() *PromptCacheBreakpoint { return &PromptCacheBreakpoint{Mode: Ptr("explicit"), TTL: Ptr("12h")} }

	chat := ChatMessage{Role: ChatMessageRoleSystem, Content: &ChatMessageContent{ContentBlocks: []ChatContentBlock{
		{Type: ChatContentBlockTypeText, Text: Ptr("p"), PromptCacheBreakpoint: bp()},
	}}}
	chatCopy := DeepCopyChatMessage(chat)
	got := chatCopy.Content.ContentBlocks[0].PromptCacheBreakpoint
	require.NotNil(t, got.TTL)
	assert.Equal(t, "12h", *got.TTL)
	assert.NotSame(t, chat.Content.ContentBlocks[0].PromptCacheBreakpoint.TTL, got.TTL)

	resp := ResponsesMessage{Role: Ptr(ResponsesInputMessageRoleDeveloper), Content: &ResponsesMessageContent{ContentBlocks: []ResponsesMessageContentBlock{
		{Type: ResponsesInputMessageContentBlockTypeText, Text: Ptr("p"), PromptCacheBreakpoint: bp()},
	}}}
	respCopy := DeepCopyResponsesMessage(resp)
	gotResp := respCopy.Content.ContentBlocks[0].PromptCacheBreakpoint
	require.NotNil(t, gotResp.TTL)
	assert.Equal(t, "12h", *gotResp.TTL)
	assert.NotSame(t, resp.Content.ContentBlocks[0].PromptCacheBreakpoint.TTL, gotResp.TTL)
}

// TestModelSupportsRootSchemaComposition pins the name-based cutoff probed on OpenAI,
// Azure and OpenRouter 2026-11-27: gpt-5 and later take a root oneOf in function
// parameters, gpt-4.x, gpt-4o and o3 answer 400, and every other model falls back to
// flattening.
func TestModelSupportsRootSchemaComposition(t *testing.T) {
	for _, model := range []string{"gpt-5", "gpt-5-mini", "gpt-5-nano", "gpt-5.1", "gpt-5.2", "gpt-5.3-codex", "gpt-5.4-mini",
		"gpt-5.6-luna", "openai.gpt-5.6-luna", "us.openai.gpt-5.6-luna", "azure/gpt-5.4", "openai/gpt-5", "databricks-gpt-5", "gpt-6-luna"} {
		assert.True(t, ModelSupportsRootSchemaComposition(model), model)
	}
	for _, model := range []string{"gpt-4o-mini", "gpt-4o", "gpt-4.1", "gpt-4.1-mini", "gpt-35-turbo", "chatgpt-4o-latest", "o3", "o4-mini",
		"gpt-oss-20b", "openai/gpt-oss-120b", "claude-sonnet-4-6", "gemini-2.5-flash", ""} {
		assert.False(t, ModelSupportsRootSchemaComposition(model), model)
	}
}

func TestSafeguardModelNames(t *testing.T) {
	const canonical = `{"classifier":{"provider":"openai","model":"quick"},"reviewer":{"provider":"openrouter","model":"anthropic/deep"}}`
	const qualified = `{"classifier_model":"openai/quick","reviewer_model":"openrouter/anthropic/deep"}`
	const legacy = `{"stage1_model":"openai/quick","stage2_model":"openrouter/anthropic/deep"}`
	var models SafeguardsClassifier
	require.NoError(t, json.Unmarshal([]byte(canonical), &models))
	output, err := json.Marshal(models)
	require.NoError(t, err)
	require.JSONEq(t, canonical, string(output))
	for _, input := range []string{qualified, legacy} {
		assert.Error(t, json.Unmarshal([]byte(input), &models))
	}
}

// TestSafeguardsClassifierKeepsTheFieldsEveryReleaseReads pins the stored pair's JSON fields.
// Released versions decode the pair with unknown fields refused, in config.json and in the
// client and provider config rows, so one more field here stops an older node from starting or
// from loading any provider. A new review setting goes beside the pair instead.
func TestSafeguardsClassifierKeepsTheFieldsEveryReleaseReads(t *testing.T) {
	jsonFields := func(v any) []string {
		var names []string
		typ := reflect.TypeOf(v)
		for i := 0; i < typ.NumField(); i++ {
			if tag := typ.Field(i).Tag.Get("json"); tag != "-" {
				names = append(names, strings.Split(tag, ",")[0])
			}
		}
		return names
	}
	assert.Equal(t, []string{"classifier", "reviewer"}, jsonFields(SafeguardsClassifier{}))
	assert.Equal(t, []string{"provider", "model"}, jsonFields(ProviderModel{}))

	// The released decoder: the same shape, unknown fields refused.
	type releasedModel struct {
		Provider string `json:"provider"`
		Model    string `json:"model"`
	}
	type releasedPair struct {
		Classifier releasedModel `json:"classifier"`
		Reviewer   releasedModel `json:"reviewer"`
	}
	stored, err := json.Marshal(&SafeguardsClassifier{
		Classifier: ProviderModel{Provider: "openai", Model: "quick"},
		Reviewer:   ProviderModel{Provider: "openrouter", Model: "anthropic/deep"},
	})
	require.NoError(t, err)
	decoder := json.NewDecoder(bytes.NewReader(stored))
	decoder.DisallowUnknownFields()
	var released releasedPair
	require.NoError(t, decoder.Decode(&released), string(stored))
	assert.Equal(t, "anthropic/deep", released.Reviewer.Model)
}

func TestSafeguardModelWhitespace(t *testing.T) {
	for _, model := range []string{"qu\vick", "qu\fick", "qu\u00a0ick", "qu\u2003ick"} {
		assert.False(t, ProviderModel{Provider: "openai", Model: model}.Valid(), "%q", model)
		assert.False(t, ProviderModel{Provider: ModelProvider("open" + model), Model: "m"}.Valid(), "%q", model)
	}
	assert.True(t, ProviderModel{Provider: "openrouter", Model: "anthropic/claude/deep"}.Valid())
}

func TestDeepCopyAudioURLPreservation(t *testing.T) {
	cases := []struct {
		name   string
		data   string
		url    string
		format string
	}{
		{
			name:   "url only",
			url:    "https://audio.example/clip.wav",
			format: "wav",
		},
		{
			name:   "data plus url",
			data:   "UklGRg==",
			url:    "https://audio.example/shadowed.wav",
			format: "mp3",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			origChatFmt := tc.format
			origChat := ChatMessage{
				Role: ChatMessageRoleUser,
				Content: &ChatMessageContent{
					ContentBlocks: []ChatContentBlock{{
						Type: ChatContentBlockTypeInputAudio,
						InputAudio: &ChatInputAudio{
							Data:   tc.data,
							URL:    tc.url,
							Format: &origChatFmt,
						},
					}},
				},
			}
			chatCopy := DeepCopyChatMessage(origChat)
			copiedChatAudio := chatCopy.Content.ContentBlocks[0].InputAudio
			require.NotNil(t, copiedChatAudio)
			assert.Equal(t, tc.data, copiedChatAudio.Data)
			assert.Equal(t, tc.url, copiedChatAudio.URL)
			require.NotNil(t, copiedChatAudio.Format)
			assert.Equal(t, tc.format, *copiedChatAudio.Format)
			assert.NotSame(t, origChat.Content.ContentBlocks[0].InputAudio, copiedChatAudio)
			assert.NotSame(t, origChat.Content.ContentBlocks[0].InputAudio.Format, copiedChatAudio.Format)

			copiedChatAudio.Data = "mutated-data"
			copiedChatAudio.URL = "https://mutated.example/other.wav"
			*copiedChatAudio.Format = "ogg"
			assert.Equal(t, tc.data, origChat.Content.ContentBlocks[0].InputAudio.Data)
			assert.Equal(t, tc.url, origChat.Content.ContentBlocks[0].InputAudio.URL)
			assert.Equal(t, tc.format, *origChat.Content.ContentBlocks[0].InputAudio.Format)

			// Responses regular message
			origResp := ResponsesMessage{
				Role: Ptr(ResponsesInputMessageRoleUser),
				Content: &ResponsesMessageContent{
					ContentBlocks: []ResponsesMessageContentBlock{{
						Type: ResponsesInputMessageContentBlockTypeAudio,
						Audio: &ResponsesInputMessageContentBlockAudio{
							Format: tc.format,
							Data:   tc.data,
							URL:    tc.url,
						},
					}},
				},
			}
			respCopy := DeepCopyResponsesMessage(origResp)
			copiedRespAudio := respCopy.Content.ContentBlocks[0].Audio
			require.NotNil(t, copiedRespAudio)
			assert.Equal(t, tc.data, copiedRespAudio.Data)
			assert.Equal(t, tc.url, copiedRespAudio.URL)
			assert.Equal(t, tc.format, copiedRespAudio.Format)
			assert.NotSame(t, origResp.Content.ContentBlocks[0].Audio, copiedRespAudio)

			copiedRespAudio.Data = "mutated-data"
			copiedRespAudio.URL = "https://mutated.example/other.wav"
			copiedRespAudio.Format = "ogg"
			assert.Equal(t, tc.data, origResp.Content.ContentBlocks[0].Audio.Data)
			assert.Equal(t, tc.url, origResp.Content.ContentBlocks[0].Audio.URL)
			assert.Equal(t, tc.format, origResp.Content.ContentBlocks[0].Audio.Format)

			// Responses tool output message
			origToolResp := ResponsesMessage{
				Type: Ptr(ResponsesMessageTypeFunctionCallOutput),
				ResponsesToolMessage: &ResponsesToolMessage{
					CallID: Ptr("call_1"),
					Output: &ResponsesToolMessageOutputStruct{
						ResponsesFunctionToolCallOutputBlocks: []ResponsesMessageContentBlock{{
							Type: ResponsesInputMessageContentBlockTypeAudio,
							Audio: &ResponsesInputMessageContentBlockAudio{
								Format: tc.format,
								Data:   tc.data,
								URL:    tc.url,
							},
						}},
					},
				},
			}
			toolRespCopy := DeepCopyResponsesMessage(origToolResp)
			copiedToolAudio := toolRespCopy.ResponsesToolMessage.Output.ResponsesFunctionToolCallOutputBlocks[0].Audio
			require.NotNil(t, copiedToolAudio)
			assert.Equal(t, tc.data, copiedToolAudio.Data)
			assert.Equal(t, tc.url, copiedToolAudio.URL)
			assert.Equal(t, tc.format, copiedToolAudio.Format)
			assert.NotSame(t, origToolResp.ResponsesToolMessage.Output.ResponsesFunctionToolCallOutputBlocks[0].Audio, copiedToolAudio)

			copiedToolAudio.Data = "mutated-data"
			copiedToolAudio.URL = "https://mutated.example/other.wav"
			copiedToolAudio.Format = "ogg"
			assert.Equal(t, tc.data, origToolResp.ResponsesToolMessage.Output.ResponsesFunctionToolCallOutputBlocks[0].Audio.Data)
			assert.Equal(t, tc.url, origToolResp.ResponsesToolMessage.Output.ResponsesFunctionToolCallOutputBlocks[0].Audio.URL)
			assert.Equal(t, tc.format, origToolResp.ResponsesToolMessage.Output.ResponsesFunctionToolCallOutputBlocks[0].Audio.Format)
		})
	}
}
