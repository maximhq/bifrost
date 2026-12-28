package utils

import (
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
)

// TestMaxInjectedCacheBreakpointsFor pins the budget: one marker for Gemini on OpenRouter
// (#9416), the full four everywhere else.
func TestMaxInjectedCacheBreakpointsFor(t *testing.T) {
	cases := []struct {
		name     string
		provider schemas.ModelProvider
		model    string
		want     int
	}{
		{"openrouter gemini", schemas.OpenRouter, "google/gemini-3.8-flash", 1},
		{"openrouter gemini pro", schemas.OpenRouter, "google/gemini-2.5-pro", 1},
		{"openrouter gemini latest alias", schemas.OpenRouter, "~google/gemini-hydrogen-latest", 1},
		{"openrouter gemini upper case", schemas.OpenRouter, "Google/Gemini-3.8-Flash", 1},
		{"openrouter claude", schemas.OpenRouter, "anthropic/claude-sonnet-4", MaxInjectedCacheBreakpoints},
		{"openrouter gemma is not gemini", schemas.OpenRouter, "google/gemma-3-27b-it", MaxInjectedCacheBreakpoints},
		{"anthropic claude", schemas.Anthropic, "claude-sonnet-4", MaxInjectedCacheBreakpoints},
		{"vertex gemini is not openrouter", schemas.Vertex, "gemini-2.5-pro", MaxInjectedCacheBreakpoints},
		{"bedrock claude", schemas.Bedrock, "anthropic.claude-sonnet-4", MaxInjectedCacheBreakpoints},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, MaxInjectedCacheBreakpointsFor(tc.provider, tc.model))
		})
	}
}

func chatText(role schemas.ChatMessageRole, text string) schemas.ChatMessage {
	return schemas.ChatMessage{
		Role: role,
		Content: &schemas.ChatMessageContent{ContentBlocks: []schemas.ChatContentBlock{{
			Type: schemas.ChatContentBlockTypeText, Text: schemas.Ptr(text),
		}}},
	}
}

func chatMarkers(msgs []schemas.ChatMessage) map[int][]int {
	out := map[int][]int{}
	for i := range msgs {
		if msgs[i].Content == nil {
			continue
		}
		for j := range msgs[i].Content.ContentBlocks {
			if msgs[i].Content.ContentBlocks[j].CacheControl != nil {
				out[i] = append(out[i], j)
			}
		}
	}
	return out
}

// issue9416Points is the multi-turn layout from the report: last, second to last and first.
func issue9416Points() *schemas.PromptCacheConfig {
	idx := func(i int) schemas.CacheControlInjectionPoint {
		return schemas.CacheControlInjectionPoint{Location: schemas.CacheControlInjectionLocationMessage, Index: schemas.Ptr(i)}
	}
	return &schemas.PromptCacheConfig{AutoInject: true, InjectionPoints: []schemas.CacheControlInjectionPoint{idx(-1), idx(-2), idx(0)}}
}

// The report's request: a large system message and a short user turn. With the default
// budget both are marked (unchanged behaviour); with a budget of one only the system
// message, the stable prefix, is marked.
func TestInjectChatLimited_KeepsEarliestTarget(t *testing.T) {
	convo := func() []schemas.ChatMessage {
		return []schemas.ChatMessage{
			chatText(schemas.ChatMessageRoleSystem, "large stable system prompt"),
			chatText(schemas.ChatMessageRoleUser, "Reply OK."),
		}
	}
	assert.Equal(t, map[int][]int{0: {0}, 1: {0}}, chatMarkers(InjectChatCacheBreakpointsLimited(issue9416Points(), convo(), -1, MaxInjectedCacheBreakpoints)))
	assert.Equal(t, map[int][]int{0: {0}}, chatMarkers(InjectChatCacheBreakpointsLimited(issue9416Points(), convo(), -1, 1)))

	long := []schemas.ChatMessage{
		chatText(schemas.ChatMessageRoleSystem, "sys"),
		chatText(schemas.ChatMessageRoleUser, "u1"),
		chatText(schemas.ChatMessageRoleAssistant, "a1"),
		chatText(schemas.ChatMessageRoleUser, "u2"),
	}
	assert.Equal(t, map[int][]int{0: {0}}, chatMarkers(InjectChatCacheBreakpointsLimited(issue9416Points(), long, -1, 1)),
		"the first configured point names the last turn, but the earliest message is the one kept")
	assert.Equal(t, map[int][]int{0: {0}, 2: {0}}, chatMarkers(InjectChatCacheBreakpointsLimited(issue9416Points(), long, -1, 2)))
}

// A limit at or above the target count, or below one, changes nothing.
func TestInjectChatLimited_NoOpLimits(t *testing.T) {
	convo := []schemas.ChatMessage{
		chatText(schemas.ChatMessageRoleSystem, "sys"),
		chatText(schemas.ChatMessageRoleUser, "u1"),
	}
	want := chatMarkers(InjectChatCacheBreakpointsSkipping(issue9416Points(), convo, -1))
	for _, limit := range []int{0, -1, 2, 3, MaxInjectedCacheBreakpoints, 10} {
		assert.Equal(t, want, chatMarkers(InjectChatCacheBreakpointsLimited(issue9416Points(), convo, -1, limit)), "limit %d", limit)
	}
}

// Auto injection already places a single marker; a budget of one keeps it where it was.
func TestInjectChatLimited_AutoInjectUnchanged(t *testing.T) {
	convo := []schemas.ChatMessage{
		chatText(schemas.ChatMessageRoleSystem, "sys"),
		chatText(schemas.ChatMessageRoleUser, "u1"),
	}
	cfg := &schemas.PromptCacheConfig{AutoInject: true}
	assert.Equal(t, chatMarkers(InjectChatCacheBreakpoints(cfg, convo)), chatMarkers(InjectChatCacheBreakpointsLimited(cfg, convo, -1, 1)))
}

// The gateway's MCP instructions message is skipped before the limit applies: the kept
// marker is the earliest of the caller's messages, never the gateway's own text.
func TestInjectChatLimited_RespectsSkippedMessage(t *testing.T) {
	convo := []schemas.ChatMessage{
		chatText(schemas.ChatMessageRoleSystem, "gateway MCP instructions"),
		chatText(schemas.ChatMessageRoleSystem, "caller system prompt"),
		chatText(schemas.ChatMessageRoleUser, "u1"),
	}
	assert.Equal(t, map[int][]int{1: {0}}, chatMarkers(InjectChatCacheBreakpointsLimited(issue9416Points(), convo, 0, 1)))
}

// The limit applies after the caller-marker check: a caller that sent its own marker is
// still left completely alone.
func TestInjectChatLimited_CallerMarkerStillWins(t *testing.T) {
	convo := []schemas.ChatMessage{
		chatText(schemas.ChatMessageRoleSystem, "sys"),
		chatText(schemas.ChatMessageRoleUser, "u1"),
	}
	convo[1].Content.ContentBlocks[0].CacheControl = &schemas.CacheControl{Type: schemas.CacheControlTypeEphemeral}
	assert.Equal(t, map[int][]int{1: {0}}, chatMarkers(InjectChatCacheBreakpointsLimited(issue9416Points(), convo, -1, 1)))
}

// The Responses path applies the same limit.
func TestInjectResponsesLimited_KeepsEarliestTarget(t *testing.T) {
	convo := func() []schemas.ResponsesMessage {
		return []schemas.ResponsesMessage{
			blockMsg(schemas.ResponsesInputMessageRoleSystem, textBlock("sys")),
			blockMsg(schemas.ResponsesInputMessageRoleUser, textBlock("u1")),
			blockMsg(schemas.ResponsesInputMessageRoleAssistant, textBlock("a1")),
			blockMsg(schemas.ResponsesInputMessageRoleUser, textBlock("u2")),
		}
	}
	assert.Equal(t, 3, countMarkers(InjectResponsesCacheBreakpointsLimited(issue9416Points(), convo(), -1, MaxInjectedCacheBreakpoints)))
	assert.Equal(t, map[int][]int{0: {0}}, markers(InjectResponsesCacheBreakpointsLimited(issue9416Points(), convo(), -1, 1)))
}

// Limiting never writes through to the caller's input.
func TestInjectChatLimited_DoesNotMutateInput(t *testing.T) {
	convo := []schemas.ChatMessage{
		chatText(schemas.ChatMessageRoleSystem, "sys"),
		chatText(schemas.ChatMessageRoleUser, "u1"),
	}
	_ = InjectChatCacheBreakpointsLimited(issue9416Points(), convo, -1, 1)
	assert.Empty(t, chatMarkers(convo))
}
