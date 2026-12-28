package bifrost

import (
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// openRouterCachingDatasheet stands in for the hosted datasheet, which marks most
// OpenRouter Gemini and Claude rows supports_prompt_caching: true. That is what lets
// injection reach Gemini on OpenRouter at all; the name-based fallback alone says no.
func openRouterCachingDatasheet(t *testing.T) {
	t.Helper()
	schemas.SetCapabilityResolver(func(_ schemas.ModelProvider, _ string) *schemas.ModelCapabilities {
		return &schemas.ModelCapabilities{SupportsPromptCaching: schemas.Ptr(true)}
	})
	t.Cleanup(func() { schemas.SetCapabilityResolver(nil) })
}

// issue9416Config is the provider config from #9416: three message injection points.
func issue9416Config() *schemas.ProviderConfig {
	idx := func(i int) schemas.CacheControlInjectionPoint {
		return schemas.CacheControlInjectionPoint{Location: schemas.CacheControlInjectionLocationMessage, Index: schemas.Ptr(i)}
	}
	return &schemas.ProviderConfig{PromptCache: &schemas.PromptCacheConfig{
		AutoInject:      true,
		InjectionPoints: []schemas.CacheControlInjectionPoint{idx(-1), idx(-2), idx(0)},
	}}
}

func systemAndUserChat(model string) *schemas.BifrostChatRequest {
	msg := func(role schemas.ChatMessageRole, text string) schemas.ChatMessage {
		return schemas.ChatMessage{Role: role, Content: &schemas.ChatMessageContent{
			ContentBlocks: []schemas.ChatContentBlock{{Type: schemas.ChatContentBlockTypeText, Text: schemas.Ptr(text)}},
		}}
	}
	return &schemas.BifrostChatRequest{Model: model, Input: []schemas.ChatMessage{
		msg(schemas.ChatMessageRoleSystem, "large stable system prompt"),
		msg(schemas.ChatMessageRoleUser, "Reply OK."),
	}}
}

func chatMarkedMessages(r *schemas.BifrostChatRequest) []int {
	var out []int
	for i, m := range r.Input {
		if m.Content == nil {
			continue
		}
		for _, b := range m.Content.ContentBlocks {
			if b.CacheControl != nil {
				out = append(out, i)
			}
		}
	}
	return out
}

// TestPromptCacheChatRequest_OpenRouterGeminiGetsOneMarker reproduces #9416: with three
// injection points, a Gemini request to OpenRouter carried two cache_control markers,
// which OpenRouter bills as a doubled prompt. Only the system message is marked now.
func TestPromptCacheChatRequest_OpenRouterGeminiGetsOneMarker(t *testing.T) {
	openRouterCachingDatasheet(t)
	req := systemAndUserChat("google/gemini-3.8-flash")

	out := promptCacheChatRequest(nil, issue9416Config(), schemas.OpenRouter, req)

	require.NotNil(t, out)
	assert.Equal(t, []int{0}, chatMarkedMessages(out), "one marker, on the stable system prefix")
	assert.Empty(t, chatMarkedMessages(req), "the shared request must not be written through")
}

// A custom provider whose base is OpenRouter is limited the same way.
func TestPromptCacheChatRequest_CustomOpenRouterGeminiGetsOneMarker(t *testing.T) {
	openRouterCachingDatasheet(t)
	ctx := baseProviderCtx(schemas.OpenRouter)

	out := promptCacheChatRequest(ctx, issue9416Config(), schemas.ModelProvider("my-openrouter"), systemAndUserChat("google/gemini-3.8-flash"))

	assert.Equal(t, []int{0}, chatMarkedMessages(out))
}

// Claude through OpenRouter keeps every configured point: the limit is Gemini-only.
func TestPromptCacheChatRequest_OpenRouterClaudeKeepsAllMarkers(t *testing.T) {
	openRouterCachingDatasheet(t)

	out := promptCacheChatRequest(nil, issue9416Config(), schemas.OpenRouter, systemAndUserChat("anthropic/claude-sonnet-4"))

	assert.Equal(t, []int{0, 1}, chatMarkedMessages(out))
}

// The Responses path is limited the same way.
func TestPromptCacheResponsesRequest_OpenRouterGeminiGetsOneMarker(t *testing.T) {
	openRouterCachingDatasheet(t)
	msg := func(role schemas.ResponsesMessageRoleType, text string) schemas.ResponsesMessage {
		return schemas.ResponsesMessage{Role: schemas.Ptr(role), Content: &schemas.ResponsesMessageContent{
			ContentBlocks: []schemas.ResponsesMessageContentBlock{{Type: schemas.ResponsesInputMessageContentBlockTypeText, Text: schemas.Ptr(text)}},
		}}
	}
	req := &schemas.BifrostResponsesRequest{Model: "google/gemini-3.8-flash", Input: []schemas.ResponsesMessage{
		msg(schemas.ResponsesInputMessageRoleSystem, "large stable system prompt"),
		msg(schemas.ResponsesInputMessageRoleUser, "Reply OK."),
	}}

	out := promptCacheResponsesRequest(nil, issue9416Config(), schemas.OpenRouter, req)

	require.NotNil(t, out)
	assert.NotNil(t, out.Input[0].Content.ContentBlocks[0].CacheControl, "the system prefix is marked")
	assert.Nil(t, out.Input[1].Content.ContentBlocks[0].CacheControl, "the user turn is not")
}
