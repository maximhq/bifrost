package gemini

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/maximhq/bifrost/core/providers/anthropic"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// Gemini's streaming and non-streaming egress disagreed about whether
// encrypted_content is already base64.
//
// encrypted_content is a base64 STRING; Part.ThoughtSignature is a []byte that
// Part.MarshalJSON base64-encodes on the way out. The non-streaming converters
// decoded first, so the wire carried base64(signature). The streaming converter
// assigned []byte(encryptedContent) straight through, so the wire carried
// base64(base64(signature)) -- a value Gemini cannot verify, for the same
// conversation, depending only on whether the client streamed.
//
// Both paths now go through thoughtSignatureFromEncryptedContent, so they cannot
// drift apart again.
func TestThoughtSignatureFromEncryptedContent(t *testing.T) {
	raw := []byte{0x01, 0x02, 0xff, 0xfe, 0x7f}
	encoded := base64.StdEncoding.EncodeToString(raw)

	t.Run("decodes to the original bytes", func(t *testing.T) {
		require.Equal(t, raw, thoughtSignatureFromEncryptedContent(&encoded))
	})

	t.Run("serialises to single-encoded base64", func(t *testing.T) {
		part := &Part{ThoughtSignature: thoughtSignatureFromEncryptedContent(&encoded)}
		data, err := part.MarshalJSON()
		require.NoError(t, err)

		onWire := gjson.GetBytes(data, "thoughtSignature").String()
		require.Equal(t, encoded, onWire,
			"thoughtSignature must round-trip to the value the client sent, not a re-encoding of it")

		// The specific corruption this guards against: passing the base64 string
		// through as bytes yields base64(base64(sig)), which is strictly longer
		// and decodes to the base64 TEXT rather than the signature.
		doubled := base64.StdEncoding.EncodeToString([]byte(encoded))
		require.NotEqual(t, doubled, onWire, "signature was double-encoded")
	})

	t.Run("rejects unusable values rather than corrupting them", func(t *testing.T) {
		require.Nil(t, thoughtSignatureFromEncryptedContent(nil))
		require.Nil(t, thoughtSignatureFromEncryptedContent(ptr("")))
		// Not valid base64: dropping it beats shipping a signature Gemini will
		// reject, and beats a partial decode.
		require.Nil(t, thoughtSignatureFromEncryptedContent(ptr("not!valid!base64!")))
	})
}

func ptr(s string) *string { return &s }

// Gemini 3 carries thoughtSignature on the thought part itself, and requires it
// back on replay -- there is a dedicated finish reason for its absence
// (FinishReasonMissingThoughtSignature). The ingress converter read only
// part.Text, so the signature never reached the client and could never be
// replayed; a signature-only thought part produced no message at all.
func TestThoughtPartIngressPreservesSignature(t *testing.T) {
	raw := []byte{0x0a, 0x0b, 0x0c, 0xff}
	encoded := base64.StdEncoding.EncodeToString(raw)

	t.Run("signature survives alongside text", func(t *testing.T) {
		msgs := responsesMessagesForThoughtPart(t, &Part{
			Thought: true, Text: "step by step", ThoughtSignature: raw,
		})
		require.Len(t, msgs, 1)
		require.NotNil(t, msgs[0].ResponsesReasoning, "signature dropped: no reasoning payload")
		require.NotNil(t, msgs[0].ResponsesReasoning.EncryptedContent)
		require.Equal(t, encoded, *msgs[0].ResponsesReasoning.EncryptedContent)
		// Round trip: what egress decodes must equal what Gemini sent.
		require.Equal(t, raw, thoughtSignatureFromEncryptedContent(msgs[0].ResponsesReasoning.EncryptedContent))
	})

	t.Run("signature-only thought part is not dropped", func(t *testing.T) {
		msgs := responsesMessagesForThoughtPart(t, &Part{Thought: true, ThoughtSignature: raw})
		require.Len(t, msgs, 1, "a signature-only thought part must still produce a message")
		require.NotNil(t, msgs[0].ResponsesReasoning)
		require.Equal(t, encoded, *msgs[0].ResponsesReasoning.EncryptedContent)
	})

	t.Run("thought part with neither text nor signature emits nothing", func(t *testing.T) {
		require.Empty(t, responsesMessagesForThoughtPart(t, &Part{Thought: true}))
	})
}

// Non-streamed reasoning items carry an id, like the streaming path and OpenAI. Clients key
// output items by id (opentelemetry-instrumentation-openai drops the span on a null one).
// The id must not look like OpenAI's rs_, which the OpenAI converter keeps on replay and
// OpenAI rejects when it did not issue it.
func TestNonStreamReasoningItemHasID(t *testing.T) {
	for name, part := range map[string]*Part{
		"thought text only":               {Thought: true, Text: "thinking"},
		"thought text and signature":      {Thought: true, Text: "thinking", ThoughtSignature: []byte{0x01, 0x02}},
		"signature on a non-thought part": {ThoughtSignature: []byte{0x03, 0x04}},
	} {
		t.Run(name, func(t *testing.T) {
			reasoning := responsesMessagesForThoughtPart(t, part)
			require.Len(t, reasoning, 1)
			require.NotNil(t, reasoning[0].ID, "reasoning item id is null")
			require.NotEmpty(t, *reasoning[0].ID)
			require.False(t, strings.HasPrefix(*reasoning[0].ID, "rs_"), "id %q mimics an OpenAI id", *reasoning[0].ID)
			require.Regexp(t, `^msg_\w+_reasoning_\d+$`, *reasoning[0].ID, "not the streaming path's generateItemID form")
			wire, err := json.Marshal(reasoning[0])
			require.NoError(t, err)
			require.True(t, gjson.GetBytes(wire, "summary").IsArray(), "reasoning item has no summary array: %s", wire)
		})
	}

	t.Run("items of one response share the message id and differ by index", func(t *testing.T) {
		out := convertGeminiCandidatesToResponsesOutput([]*Candidate{{Content: &Content{Parts: []*Part{
			{Thought: true, Text: "first"}, {Text: "OK"}, {Thought: true, Text: "second"},
		}}}}, "msg_test")
		var ids []string
		for _, msg := range out {
			ids = append(ids, *msg.ID)
		}
		require.Len(t, ids, 3)
		prefix := strings.TrimSuffix(ids[0], "_reasoning_0")
		require.Regexp(t, `^msg_\w+$`, prefix)
		require.Equal(t, []string{prefix + "_reasoning_0", prefix + "_item_1", prefix + "_reasoning_2"}, ids)
	})

	// A text-only thought replays to Gemini through the content-block path; giving it an
	// empty ResponsesReasoning would route it to the summary path and drop the text.
	t.Run("text-only thought still replays to Gemini", func(t *testing.T) {
		contents, _, err := convertResponsesMessagesToGeminiContents(responsesMessagesForThoughtPart(t, &Part{Thought: true, Text: "thinking"}), "gemini-2.5-flash", schemas.Gemini)
		require.NoError(t, err)
		wire, err := json.Marshal(contents)
		require.NoError(t, err)
		require.Contains(t, string(wire), `"thought":true,"text":"thinking"`)
		require.Equal(t, 1, strings.Count(string(wire), `"text":"thinking"`), "thought text must replay exactly once: %s", wire)
	})
}

// Item ids are scoped by the response's unique id, so two responses converted in the same
// second (CreatedAt has whole-second precision) never share reasoning or text item ids.
func TestNonStreamItemIDsUniqueAcrossResponsesInSameSecond(t *testing.T) {
	convert := func() *schemas.BifrostResponsesResponse {
		return (&GenerateContentResponse{Candidates: []*Candidate{{Content: &Content{Role: "model", Parts: []*Part{
			{Thought: true, Text: "thinking"}, {Text: "OK"},
		}}}}}).ToResponsesBifrostResponsesResponse()
	}
	first, second := convert(), convert()
	for first.CreatedAt != second.CreatedAt { // crossed a second boundary; retry so the case is exercised
		first, second = convert(), convert()
	}
	seen := map[string]bool{}
	for _, resp := range []*schemas.BifrostResponsesResponse{first, second} {
		require.Len(t, resp.Output, 2)
		for _, item := range resp.Output {
			require.NotNil(t, item.ID, "item without an id: %+v", item)
			require.False(t, seen[*item.ID], "item id %q reused across two responses created in the same second", *item.ID)
			seen[*item.ID] = true
		}
	}
}

// Two streams started in the same second get distinct response ids and item ids. The stream
// state's MessageID is both the response id and the scope of every streamed item id.
func TestStreamIDsUniqueAcrossStreamsInSameSecond(t *testing.T) {
	run := func() (int, []string) {
		state := acquireGeminiResponsesStreamState()
		defer releaseGeminiResponsesStreamState(state)
		chunk := &GenerateContentResponse{Candidates: []*Candidate{{Content: &Content{Role: "model", Parts: []*Part{
			{Thought: true, Text: "thinking"}, {Text: "OK"},
		}}}}}
		events, bifrostErr := chunk.ToBifrostResponsesStream(0, state)
		require.Nil(t, bifrostErr)
		var ids []string
		for _, ev := range events {
			if ev.Type == schemas.ResponsesStreamResponseTypeCreated && ev.Response != nil && ev.Response.ID != nil {
				ids = append(ids, "response:"+*ev.Response.ID)
			}
			if ev.Type == schemas.ResponsesStreamResponseTypeOutputItemAdded && ev.Item != nil && ev.Item.ID != nil {
				ids = append(ids, "item:"+*ev.Item.ID)
			}
		}
		require.GreaterOrEqual(t, len(ids), 3, "expected a response id and two item ids: %v", ids)
		return state.CreatedAt, ids
	}
	createdA, idsA := run()
	createdB, idsB := run()
	for createdA != createdB { // crossed a second boundary; retry so the case is exercised
		createdA, idsA = run()
		createdB, idsB = run()
	}
	seen := map[string]bool{}
	for _, id := range append(idsA, idsB...) {
		require.False(t, seen[id], "%s reused across two streams started in the same second", id)
		seen[id] = true
	}
}

// Server-side ToolCall and ToolResponse parts can carry a thoughtSignature; the reasoning
// item emitted for it needs an id like every other reasoning item.
func TestNonStreamSignatureOnToolPartsHasID(t *testing.T) {
	sig := []byte{0x05, 0x06}
	for name, part := range map[string]*Part{
		"tool call":     {ToolCall: &ToolCall{ToolType: "GOOGLE_SEARCH_WEB", ID: "tc1", Args: map[string]any{"queries": []any{"x"}}}, ThoughtSignature: sig},
		"tool response": {ToolResponse: &ToolResponse{ToolType: "GOOGLE_SEARCH_WEB", ID: "tc1", Response: map[string]any{}}, ThoughtSignature: sig},
	} {
		t.Run(name, func(t *testing.T) {
			resp := (&GenerateContentResponse{Candidates: []*Candidate{{Content: &Content{Role: "model", Parts: []*Part{part}}}}}).ToResponsesBifrostResponsesResponse()
			var found bool
			for _, item := range resp.Output {
				if item.Type != nil && *item.Type == schemas.ResponsesMessageTypeReasoning {
					found = true
					require.NotNil(t, item.ID, "reasoning item for the signature has no id")
					require.Regexp(t, `^msg_\w+_reasoning_\d+$`, *item.ID)
				}
			}
			require.True(t, found, "no reasoning item emitted for the signature: %+v", resp.Output)
		})
	}
}

// Non-streamed item ids are replayed as-is to OpenAI and Azure, which reject any item id
// longer than 64 characters ("Invalid 'input[1].id': string too long"). Scoping them by the
// 55-character response id produced 66-71 character ids; they must fit like streamed ids do.
func TestNonStreamItemIDsFitOpenAIIDLimit(t *testing.T) {
	parts := []*Part{{Thought: true, Text: "thinking"}, {Text: "OK"}}
	for i := 0; i < 10; i++ { // two-digit output indexes
		parts = append(parts, &Part{Thought: true, Text: "more"}, &Part{Text: "more"})
	}
	resp := (&GenerateContentResponse{Candidates: []*Candidate{{
		Content:           &Content{Role: "model", Parts: parts},
		GroundingMetadata: &GroundingMetadata{WebSearchQueries: []string{"bifrost"}},
	}}}).ToResponsesBifrostResponsesResponse()
	require.Greater(t, len(resp.Output), 20)
	for _, item := range resp.Output {
		require.NotNil(t, item.ID, "item without an id: %+v", item)
		require.LessOrEqual(t, len(*item.ID), 64, "item id %q is %d characters", *item.ID, len(*item.ID))
	}
}

// A web_search_call built from groundingMetadata (no server-side toolCall part to take an id
// from) carries an id in the streaming path's generateItemID("ws", index) form, not null.
func TestNonStreamGroundingWebSearchCallHasID(t *testing.T) {
	resp := (&GenerateContentResponse{Candidates: []*Candidate{{
		Content:           &Content{Role: "model", Parts: []*Part{{Text: "OK"}}},
		GroundingMetadata: &GroundingMetadata{WebSearchQueries: []string{"bifrost"}},
	}}}).ToResponsesBifrostResponsesResponse()
	var found bool
	for _, item := range resp.Output {
		if item.Type != nil && *item.Type == schemas.ResponsesMessageTypeWebSearchCall {
			found = true
			require.NotNil(t, item.ID, "web_search_call id is null")
			require.Regexp(t, `^msg_\w+_ws_\d+$`, *item.ID)
		}
	}
	require.True(t, found, "no web_search_call emitted: %+v", resp.Output)
}

// responsesMessagesForThoughtPart runs the real ingress converter over a single
// candidate holding one part, and returns the reasoning messages it produced.
func responsesMessagesForThoughtPart(t *testing.T, part *Part) []schemas.ResponsesMessage {
	t.Helper()
	out := convertGeminiCandidatesToResponsesOutput([]*Candidate{
		{Content: &Content{Parts: []*Part{part}}},
	}, "msg_test")
	var reasoning []schemas.ResponsesMessage
	for _, msg := range out {
		if msg.Type != nil && *msg.Type == schemas.ResponsesMessageTypeReasoning {
			reasoning = append(reasoning, msg)
		}
	}
	return reasoning
}

// Gemini requires thought blocks back verbatim on replay: "You MUST always
// resend all thought blocks exactly as they were received from the model" and
// "You should NOT remove or modify thought blocks from the history"
// (https://ai.google.dev/gemini-api/docs/thinking). Keeping a block's signature
// while discarding its text IS modifying it.
//
// Both converters did exactly that, in two different ways.

// Egress: a reasoning item that follows a function call is scanned for its
// signature and then marked consumed, so the main loop skips it before its
// summary text can be emitted as a thought part. A reasoning item carrying BOTH
// text and a signature therefore reached Gemini as signature-only - and only
// when it happened to sit after a function call, so the same item survived
// intact in any other position.
func TestEgressKeepsThoughtTextAlongsideSignature(t *testing.T) {
	raw := []byte{0x11, 0x22, 0x33}
	encoded := base64.StdEncoding.EncodeToString(raw)
	const summary = "I should call get_time for Tokyo."

	resp := &schemas.BifrostResponsesResponse{
		Output: []schemas.ResponsesMessage{
			{
				Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
				ResponsesToolMessage: &schemas.ResponsesToolMessage{
					Name:      schemas.Ptr("get_time"),
					CallID:    schemas.Ptr("call_1"),
					Arguments: schemas.Ptr(`{"timezone":"Asia/Tokyo"}`),
				},
			},
			{
				Type: schemas.Ptr(schemas.ResponsesMessageTypeReasoning),
				ResponsesReasoning: &schemas.ResponsesReasoning{
					Summary:          []schemas.ResponsesReasoningSummary{{Text: summary}},
					EncryptedContent: &encoded,
				},
			},
		},
	}

	out := ToGeminiResponsesResponse(resp)
	require.NotNil(t, out)

	// Counted, not just observed. A boolean would be satisfied by a converter
	// that emits the text twice or the signature twice, and duplication is the
	// specific hazard here: the reasoning branch further down emits its own
	// signature-only part, so carrying the signature in both places would put
	// the same value on the wire twice - which Gemini would see as a modified
	// history just as surely as a missing one.
	var signatures, thoughtTexts int
	for _, cand := range out.Candidates {
		if cand == nil || cand.Content == nil {
			continue
		}
		for _, p := range cand.Content.Parts {
			if p == nil {
				continue
			}
			if len(p.ThoughtSignature) > 0 {
				signatures++
				require.Equal(t, raw, p.ThoughtSignature)
			}
			if p.Thought && p.Text == summary {
				thoughtTexts++
			}
		}
	}

	require.Equal(t, 1, signatures, "the signature must appear exactly once, on the function call")
	require.Equal(t, 1, thoughtTexts,
		"the thought TEXT must appear exactly once - dropped means the block reached Gemini modified, duplicated means it was rewritten")
}

// Ingress: every standalone reasoning message was skipped outright, so reasoning
// text never reached Gemini on this path at all - independent of any look-ahead,
// and independent of whether a signature was present.
func TestIngressSendsThoughtTextForStandaloneReasoning(t *testing.T) {
	const summary = "Breaking the problem into two steps."
	encoded := base64.StdEncoding.EncodeToString([]byte{0x44, 0x55})

	contents, _, err := convertResponsesMessagesToGeminiContents([]schemas.ResponsesMessage{
		{
			Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
			Type:    schemas.Ptr(schemas.ResponsesMessageTypeMessage),
			Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("Solve it.")},
		},
		{
			Type: schemas.Ptr(schemas.ResponsesMessageTypeReasoning),
			ResponsesReasoning: &schemas.ResponsesReasoning{
				Summary:          []schemas.ResponsesReasoningSummary{{Text: summary}},
				EncryptedContent: &encoded,
			},
		},
	}, "gemini-2.5-flash", schemas.Gemini)
	require.NoError(t, err)

	var thoughtTexts, signatures int
	for _, c := range contents {
		for _, p := range c.Parts {
			if p == nil {
				continue
			}
			if p.Thought && p.Text == summary {
				thoughtTexts++
			}
			if len(p.ThoughtSignature) > 0 {
				signatures++
			}
		}
	}
	require.Equal(t, 1, thoughtTexts,
		"a standalone reasoning message must contribute its thought block exactly once")
	// No function call precedes this item, so nothing else can be carrying its
	// signature - dropping it here loses the value Gemini needs back.
	require.Equal(t, 1, signatures,
		"the standalone reasoning item's signature was lost: no preceding function call consumed it")
}

// BenchmarkNonStreamReasoningOutput measures converting a thought part to a reasoning item.
func BenchmarkNonStreamReasoningOutput(b *testing.B) {
	candidates := []*Candidate{{Content: &Content{Parts: []*Part{{Thought: true, Text: "thinking"}, {Text: "OK"}}}}}
	b.ReportAllocs()
	for b.Loop() {
		_ = convertGeminiCandidatesToResponsesOutput(candidates, "msg_test")
	}
}

// A client that keeps extra_content.google.thought_signature, as Google's OpenAI-compatible
// endpoint emits it, must get that signature replayed, not the skip sentinel.

const testExtraContentSignature = "AQJyZWFsLXNpZ25hdHVyZS1ieXRlcwM="

func toolCallHistory(extraContent json.RawMessage) []schemas.ChatMessage {
	callID := "call_1"
	toolName := "get_weather"
	return []schemas.ChatMessage{
		{
			Role:    schemas.ChatMessageRoleUser,
			Content: &schemas.ChatMessageContent{ContentStr: sptr("weather in Paris?")},
		},
		{
			Role: schemas.ChatMessageRoleAssistant,
			ChatAssistantMessage: &schemas.ChatAssistantMessage{
				ToolCalls: []schemas.ChatAssistantMessageToolCall{{
					ID: &callID,
					Function: schemas.ChatAssistantMessageToolCallFunction{
						Name:      &toolName,
						Arguments: `{"city":"Paris"}`,
					},
					ExtraContent: extraContent,
				}},
			},
		},
		{
			Role:            schemas.ChatMessageRoleTool,
			ChatToolMessage: &schemas.ChatToolMessage{ToolCallID: &callID},
			Content:         &schemas.ChatMessageContent{ContentStr: sptr("sunny")},
		},
	}
}

func replayedSignature(t testing.TB, extraContent json.RawMessage) string {
	t.Helper()
	contents, _, err := convertBifrostMessagesToGemini(toolCallHistory(extraContent))
	require.NoError(t, err)
	require.Len(t, contents, 3)
	require.Len(t, contents[1].Parts, 1)
	require.NotNil(t, contents[1].Parts[0].FunctionCall)
	return string(contents[1].Parts[0].ThoughtSignature)
}

func TestConvertBifrostMessagesToGemini_ExtraContentThoughtSignatureIsReplayed(t *testing.T) {
	got := replayedSignature(t, json.RawMessage(`{"google":{"thought_signature":"`+testExtraContentSignature+`"}}`))

	assert.Equal(t, "\x01\x02real-signature-bytes\x03", got)
}

func TestConvertBifrostMessagesToGemini_NoSignatureStillGetsTheSentinel(t *testing.T) {
	assert.Equal(t, skipThoughtSignatureValidator, replayedSignature(t, nil))
}

func TestConvertBifrostMessagesToGemini_UnusableExtraContentFallsBackToTheSentinel(t *testing.T) {
	for _, extra := range []string{
		`{"google":{}}`,
		`{"google":{"thought_signature":"not base64!"}}`,
		`{"google":{"thought_signature":true}}`,
		`{"google":{"thought_signature":1234}}`,
		`{"google":{"thought_signature":"\n"}}`,
		`{"other":{"thought_signature":"` + testExtraContentSignature + `"}}`,
	} {
		assert.Equal(t, skipThoughtSignatureValidator, replayedSignature(t, json.RawMessage(extra)), extra)
	}
}

func TestConvertBifrostMessagesToGemini_ExtraContentThoughtSignatureAcceptsAnyBase64Variant(t *testing.T) {
	const raw = "\xfb\xff\xfe\x01"
	for _, encoding := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		extra := json.RawMessage(`{"google":{"thought_signature":"` + encoding.EncodeToString([]byte(raw)) + `"}}`)

		assert.Equal(t, raw, replayedSignature(t, extra), string(extra))
	}
}

func TestConvertBifrostMessagesToGemini_ExtraContentThoughtSignatureHasLowerPriority(t *testing.T) {
	const idSignature = "id signature"
	const reasoningSignature = "reasoning signature"
	for _, tc := range []struct {
		name     string
		idSuffix string
		want     string
	}{
		{"tool call ID wins", thoughtSignatureSeparator + base64.RawURLEncoding.EncodeToString([]byte(idSignature)), idSignature},
		{"reasoning details win", "", reasoningSignature},
	} {
		t.Run(tc.name, func(t *testing.T) {
			history := toolCallHistory(json.RawMessage(`{"google":{"thought_signature":"` + testExtraContentSignature + `"}}`))
			assistant := history[1].ChatAssistantMessage
			id := *assistant.ToolCalls[0].ID
			assistant.ReasoningDetails = []schemas.ChatReasoningDetails{{
				ID:        sptr("tool_call_" + id),
				Type:      schemas.BifrostReasoningDetailsTypeEncrypted,
				Signature: sptr(base64.StdEncoding.EncodeToString([]byte(reasoningSignature))),
			}}
			assistant.ToolCalls[0].ID = sptr(id + tc.idSuffix)
			history[2].ChatToolMessage.ToolCallID = assistant.ToolCalls[0].ID

			contents, _, err := convertBifrostMessagesToGemini(history)
			require.NoError(t, err)
			require.Len(t, contents, 3)
			require.NotEmpty(t, contents[1].Parts)
			assert.Equal(t, tc.want, string(contents[1].Parts[0].ThoughtSignature))
		})
	}
}

func BenchmarkConvertBifrostMessagesToGemini_ExtraContentThoughtSignature(b *testing.B) {
	extra := json.RawMessage(`{"google":{"thought_signature":"` + testExtraContentSignature + `"}}`)
	messages := toolCallHistory(extra)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, _, err := convertBifrostMessagesToGemini(messages); err != nil {
			b.Fatal(err)
		}
	}
}

// TestNonStreamThoughtTextRendersOnceInGenAIOutput pins that a non-streamed thought keeps
// its text exactly once when the Responses output is rendered back as a GenAI response. The
// renderer converts every message's content blocks, so reading the reasoning_text block a
// second time from the reasoning branch would send the thought twice.
func TestNonStreamThoughtTextRendersOnceInGenAIOutput(t *testing.T) {
	for name, part := range map[string]*Part{
		"thought text only":          {Thought: true, Text: "thinking"},
		"thought text and signature": {Thought: true, Text: "thinking", ThoughtSignature: []byte{0x01, 0x02}},
	} {
		t.Run(name, func(t *testing.T) {
			bifrostResp := (&GenerateContentResponse{Candidates: []*Candidate{{Content: &Content{Role: "model", Parts: []*Part{
				part, {Text: "OK"},
			}}}}}).ToResponsesBifrostResponsesResponse()
			genai := ToGeminiResponsesResponse(bifrostResp)
			require.NotEmpty(t, genai.Candidates)
			var thoughts int
			for _, p := range genai.Candidates[0].Content.Parts {
				if p.Thought && p.Text == "thinking" {
					thoughts++
				}
			}
			wire, err := json.Marshal(genai.Candidates[0].Content.Parts)
			require.NoError(t, err)
			require.Equal(t, 1, thoughts, "thought text must render exactly once: %s", wire)
		})
	}
}

// A Claude thinking item carries its text in content and summary and its signature on the
// content block and, labelled, in encrypted_content. A /genai client served a Claude turn
// gets the text once, and the signature at most once.
func TestClaudeThinkingRendersOnceInGenAIOutput(t *testing.T) {
	const signature = "Y2xhdWRlLXRoaW5raW5nLXNpZ25hdHVyZQ==" // base64, as Claude's signatures are
	turn := &anthropic.AnthropicMessageResponse{ID: "msg_1", Type: "message", Role: "assistant", Model: "claude-sonnet-5-5",
		Content: []anthropic.AnthropicContentBlock{
			{Type: anthropic.AnthropicContentBlockTypeThinking, Thinking: new("thinking"), Signature: new(signature)},
			{Type: anthropic.AnthropicContentBlockTypeText, Text: new("OK")},
		}}
	genai := ToGeminiResponsesResponse(turn.ToBifrostResponsesResponse(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)))
	require.NotEmpty(t, genai.Candidates)
	wire, err := json.Marshal(genai.Candidates[0].Content.Parts)
	require.NoError(t, err)
	var thoughts int
	var signatures [][]byte
	for _, p := range genai.Candidates[0].Content.Parts {
		if p.Thought && p.Text == "thinking" {
			thoughts++
		}
		if len(p.ThoughtSignature) > 0 {
			signatures = append(signatures, p.ThoughtSignature)
		}
	}
	require.Equal(t, 1, thoughts, "thought text must render exactly once: %s", wire)
	require.Len(t, signatures, 1, "the signature must render exactly once: %s", wire)
	decoded, err := base64.StdEncoding.DecodeString(signature)
	require.NoError(t, err, "the fixture must be a signature Gemini can carry")
	require.Equal(t, decoded, signatures[0], "the rendered signature is Claude's: %s", wire)
}

// TestGenAIOutputRendersClaudeTextAndSignatureOnce pins the Claude item a client may send back
// with its text in content and in summary, and its signature on the block and in its label:
// /genai renders the text as one thought and the signature as one thoughtSignature.
func TestGenAIOutputRendersClaudeTextAndSignatureOnce(t *testing.T) {
	const signature = "Y2xhdWRlLXRoaW5raW5nLXNpZ25hdHVyZQ==" // base64, as Claude's signatures are
	resp := &schemas.BifrostResponsesResponse{Output: []schemas.ResponsesMessage{
		{ID: new("rs_1"), Type: new(schemas.ResponsesMessageTypeReasoning),
			Content: &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{
				{Type: schemas.ResponsesOutputMessageContentTypeReasoning, Text: new("plan"), Signature: new(signature)}}},
			ResponsesReasoning: &schemas.ResponsesReasoning{
				Summary:          []schemas.ResponsesReasoningSummary{{Type: schemas.ResponsesReasoningContentBlockTypeSummaryText, Text: "plan"}},
				EncryptedContent: new(schemas.LabelClaudeReasoningToken(schemas.ReasoningTokenKindSignature, signature)),
			}},
		{Type: new(schemas.ResponsesMessageTypeMessage), Role: new(schemas.ResponsesInputMessageRoleAssistant),
			Content: &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{{Type: schemas.ResponsesOutputMessageContentTypeText, Text: new("OK")}}}},
	}}
	genai := ToGeminiResponsesResponse(resp)
	require.NotEmpty(t, genai.Candidates)
	wire, err := json.Marshal(genai.Candidates[0].Content.Parts)
	require.NoError(t, err)
	var thoughts []string
	var signatures [][]byte
	for _, p := range genai.Candidates[0].Content.Parts {
		if p.Thought {
			thoughts = append(thoughts, p.Text)
		}
		if len(p.ThoughtSignature) > 0 {
			signatures = append(signatures, p.ThoughtSignature)
		}
	}
	require.Equal(t, []string{"plan"}, thoughts, "the thought text must render once: %s", wire)
	require.Len(t, signatures, 1, "the signature must render once: %s", wire)
	decoded, err := base64.StdEncoding.DecodeString(signature)
	require.NoError(t, err)
	require.Equal(t, decoded, signatures[0], "the rendered signature is Claude's: %s", wire)
}

// TestGenAIOutputKeepsSummaryBesideReasoningText pins that /genai renders a reasoning item's
// summary as well as its reasoning text when they are different fields (gpt-oss: raw chain
// of thought in content, a summary beside it). Only a Claude item's summary repeats its text.
func TestGenAIOutputKeepsSummaryBesideReasoningText(t *testing.T) {
	resp := &schemas.BifrostResponsesResponse{Output: []schemas.ResponsesMessage{
		{ID: new("rs_1"), Type: new(schemas.ResponsesMessageTypeReasoning),
			Content:            &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{{Type: schemas.ResponsesOutputMessageContentTypeReasoning, Text: new("raw")}}},
			ResponsesReasoning: &schemas.ResponsesReasoning{Summary: []schemas.ResponsesReasoningSummary{{Type: schemas.ResponsesReasoningContentBlockTypeSummaryText, Text: "brief"}}}},
		{Type: new(schemas.ResponsesMessageTypeMessage), Role: new(schemas.ResponsesInputMessageRoleAssistant),
			Content: &schemas.ResponsesMessageContent{ContentBlocks: []schemas.ResponsesMessageContentBlock{{Type: schemas.ResponsesOutputMessageContentTypeText, Text: new("OK")}}}},
	}}
	genai := ToGeminiResponsesResponse(resp)
	require.NotEmpty(t, genai.Candidates)
	var thoughts []string
	for _, p := range genai.Candidates[0].Content.Parts {
		if p.Thought {
			thoughts = append(thoughts, p.Text)
		}
	}
	require.Equal(t, []string{"raw", "brief"}, thoughts)
}

// markedCallSignature is the encrypted_content of the reasoning item that carries a function
// call's thoughtSignature: "bfts_<call id>:<base64 signature>".
func markedCallSignature(callID string, sig []byte) string {
	return "bfts_" + callID + ":" + base64.StdEncoding.EncodeToString(sig)
}

// signedCallItems lists the signature-carrying reasoning items and the function calls of items,
// in order, as "reasoning:<encrypted_content>" and "function_call:<call_id>".
func signedCallItems(items []schemas.ResponsesMessage) []string {
	var out []string
	for _, item := range items {
		if item.Type == nil {
			continue
		}
		switch *item.Type {
		case schemas.ResponsesMessageTypeReasoning:
			if item.ResponsesReasoning != nil && item.ResponsesReasoning.EncryptedContent != nil {
				out = append(out, "reasoning:"+*item.ResponsesReasoning.EncryptedContent)
			}
		case schemas.ResponsesMessageTypeFunctionCall:
			out = append(out, "function_call:"+*item.ResponsesToolMessage.CallID)
		}
	}
	return out
}

// geminiCallParts returns the function call parts of contents by call ID, and fails on a
// signature-only part: a signature Bifrost paired with a call must not also travel alone.
func geminiCallParts(t *testing.T, contents []Content) map[string]*Part {
	t.Helper()
	calls := map[string]*Part{}
	for _, content := range contents {
		for _, p := range content.Parts {
			if p.FunctionCall != nil {
				calls[p.FunctionCall.ID] = p
				continue
			}
			if len(p.ThoughtSignature) > 0 && p.Text == "" && !p.Thought {
				t.Fatalf("signature-only part %q reached Gemini", p.ThoughtSignature)
			}
		}
	}
	return calls
}

// Codex refuses a tool call ID over 256 bytes, and "<id>_ts_<signature>" ran to 340-500+. A
// signed Gemini call now keeps its own ID, and the signature travels in a reasoning item
// placed before the call, naming the call it belongs to.
func TestGeminiCallSignatureTravelsInReasoningItem(t *testing.T) {
	sig := bytes.Repeat([]byte{0xA5}, 400)
	resp, _ := geminiSignedFunctionCallFixture(sig, 16)
	want := []string{"reasoning:" + markedCallSignature("call_a", sig), "function_call:call_a", "function_call:call_b"}

	replay := func(t *testing.T, items []schemas.ResponsesMessage) {
		t.Helper()
		input := append([]schemas.ResponsesMessage{{
			Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage), Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
			Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("go")},
		}}, items...)
		for _, id := range []string{"call_a", "call_b"} {
			input = append(input, schemas.ResponsesMessage{
				Type:                 schemas.Ptr(schemas.ResponsesMessageTypeFunctionCallOutput),
				ResponsesToolMessage: &schemas.ResponsesToolMessage{CallID: schemas.Ptr(id), Output: &schemas.ResponsesToolMessageOutputStruct{ResponsesToolCallOutputStr: schemas.Ptr("ok")}},
			})
		}
		out, err := ToGeminiResponsesRequest(nil, &schemas.BifrostResponsesRequest{Provider: schemas.Gemini, Model: "gemini-3-flash-preview", Input: input})
		require.NoError(t, err)
		calls := geminiCallParts(t, out.Contents)
		require.Contains(t, calls, "call_a")
		assert.Equal(t, sig, calls["call_a"].ThoughtSignature, "the replayed call carries the signature Gemini issued for it")
	}

	t.Run("non-streaming", func(t *testing.T) {
		out := resp.ToResponsesBifrostResponsesResponse().Output
		assert.Equal(t, want, signedCallItems(out))
		replay(t, out)
	})

	t.Run("streaming", func(t *testing.T) {
		state := &GeminiResponsesStreamState{}
		state.flush()
		events, bErr := resp.ToBifrostResponsesStream(0, state)
		require.Nil(t, bErr)
		var added, done []schemas.ResponsesMessage
		for _, ev := range events {
			switch {
			case ev.Type == schemas.ResponsesStreamResponseTypeOutputItemAdded && ev.Item != nil:
				added = append(added, *ev.Item)
			case ev.Type == schemas.ResponsesStreamResponseTypeOutputItemDone && ev.Item != nil:
				done = append(done, *ev.Item)
			}
		}
		assert.Equal(t, want, signedCallItems(done), "output_item.done is what Codex records")
		require.Len(t, added, 3)
		assert.Equal(t, schemas.ResponsesMessageTypeReasoning, *added[0].Type, "the signature opens before its call")
		replay(t, done)
	})

	t.Run("streamed arguments", func(t *testing.T) {
		events := replayGeminiResponsesStream(t, geminiStreamedArgsThoughtsThenCall, "")
		var done []schemas.ResponsesMessage
		for _, ev := range events {
			if ev.Type == schemas.ResponsesStreamResponseTypeOutputItemDone && ev.Item != nil {
				done = append(done, *ev.Item)
			}
		}
		assert.Equal(t, []string{"reasoning:" + markedCallSignature("0fcrVDvs", []byte("signature")), "function_call:0fcrVDvs"}, signedCallItems(done))
	})
}

// A reasoning item names the call its signature belongs to, so the signature reaches that
// call wherever the client placed the item, and is dropped when the call is not there.
func TestGeminiPairsCallSignatureByCallID(t *testing.T) {
	sig := []byte("sig-for-a")
	user := schemas.ResponsesMessage{
		Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage), Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
		Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("go")},
	}
	reasoning := func(enc string) schemas.ResponsesMessage {
		return schemas.ResponsesMessage{
			Type:               schemas.Ptr(schemas.ResponsesMessageTypeReasoning),
			ResponsesReasoning: &schemas.ResponsesReasoning{Summary: []schemas.ResponsesReasoningSummary{}, EncryptedContent: schemas.Ptr(enc)},
		}
	}
	call := func(id string) schemas.ResponsesMessage {
		return schemas.ResponsesMessage{
			Type:                 schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
			ResponsesToolMessage: &schemas.ResponsesToolMessage{CallID: schemas.Ptr(id), Name: schemas.Ptr("exec"), Arguments: schemas.Ptr("{}")},
		}
	}
	output := func(id string) schemas.ResponsesMessage {
		return schemas.ResponsesMessage{
			Type:                 schemas.Ptr(schemas.ResponsesMessageTypeFunctionCallOutput),
			ResponsesToolMessage: &schemas.ResponsesToolMessage{CallID: schemas.Ptr(id), Output: &schemas.ResponsesToolMessageOutputStruct{ResponsesToolCallOutputStr: schemas.Ptr("ok")}},
		}
	}
	t.Run("exact call wins over a parallel sanitized lookalike", func(t *testing.T) {
		raw := "call:a.1"
		safe := providerUtils.SanitizeAnthropicToolUseID(raw)
		items := []schemas.ResponsesMessage{reasoning(markedCallSignature(raw, sig)), call(safe), call(raw)}
		got := callSignatures(items, nil)
		require.Equal(t, map[string][]byte{raw: sig}, got)
	})

	marked := markedCallSignature("call_a", sig)
	for name, tc := range map[string]struct {
		input []schemas.ResponsesMessage
		want  []byte
	}{
		"before its call":         {[]schemas.ResponsesMessage{user, reasoning(marked), call("call_a"), output("call_a")}, sig},
		"after its call":          {[]schemas.ResponsesMessage{user, call("call_a"), reasoning(marked), output("call_a")}, sig},
		"before another call":     {[]schemas.ResponsesMessage{user, reasoning(marked), call("call_b"), call("call_a"), output("call_b"), output("call_a")}, sig},
		"naming a call not there": {[]schemas.ResponsesMessage{user, reasoning(markedCallSignature("call_z", sig)), call("call_a"), output("call_a")}, []byte(skipThoughtSignatureValidator)},
	} {
		t.Run(name, func(t *testing.T) {
			out, err := ToGeminiResponsesRequest(nil, &schemas.BifrostResponsesRequest{Provider: schemas.Gemini, Model: "gemini-3-flash-preview", Input: tc.input})
			require.NoError(t, err)
			calls := geminiCallParts(t, out.Contents)
			require.Contains(t, calls, "call_a")
			assert.Equal(t, tc.want, calls["call_a"].ThoughtSignature)
			if b, ok := calls["call_b"]; ok {
				assert.Equal(t, []byte(skipThoughtSignatureValidator), b.ThoughtSignature, "call_b's signature is not call_a's")
			}
		})
	}

	second := reasoning(markedCallSignature("call_a", []byte("second")))
	legacyID := "call_a_ts_" + base64.RawURLEncoding.EncodeToString(sig)
	for _, tc := range []struct {
		name     string
		items    []schemas.ResponsesMessage
		adjacent []byte
	}{
		{"legacy duplicate", []schemas.ResponsesMessage{call(legacyID)}, sig},
		{"named duplicate", []schemas.ResponsesMessage{reasoning(marked), call("call_a")}, sig},
		{"different standalone signature", []schemas.ResponsesMessage{call(legacyID)}, []byte("other")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			extra := reasoning(base64.StdEncoding.EncodeToString(tc.adjacent))
			extra.ResponsesReasoning.Summary = []schemas.ResponsesReasoningSummary{{Text: "keep me"}}
			items := append(tc.items, extra, output(*tc.items[len(tc.items)-1].ResponsesToolMessage.CallID))
			contents, _, err := convertResponsesMessagesToGeminiContents(items, "gemini-3-flash-preview", schemas.Gemini)
			require.NoError(t, err)
			var signatures [][]byte
			var thoughts []string
			for _, c := range contents {
				for _, p := range c.Parts {
					if p.Thought {
						thoughts = append(thoughts, p.Text)
					}
					if p.FunctionCall != nil {
						assert.Equal(t, sig, p.ThoughtSignature)
					} else if len(p.ThoughtSignature) > 0 {
						signatures = append(signatures, p.ThoughtSignature)
					}
				}
			}
			assert.Equal(t, []string{"keep me"}, thoughts)
			if bytes.Equal(sig, tc.adjacent) {
				assert.Empty(t, signatures)
			} else {
				assert.Equal(t, [][]byte{tc.adjacent}, signatures)
			}
		})
	}

	for _, tc := range []struct {
		name  string
		input []schemas.ResponsesMessage
		want  []string
	}{
		{"reused ID with reordered signature", []schemas.ResponsesMessage{user, reasoning(marked), call("call_a"), output("call_a"), call("call_a"), second, output("call_a")}, []string{string(sig), "second"}},
		{"legacy then new", []schemas.ResponsesMessage{user, call(legacyID), output(legacyID), second, call("call_a"), output("call_a")}, []string{string(sig), "second"}},
		{"signed then unsigned", []schemas.ResponsesMessage{user, reasoning(marked), call("call_a"), output("call_a"), call("call_a"), output("call_a")}, []string{string(sig), skipThoughtSignatureValidator}},
		{"unsigned then signed", []schemas.ResponsesMessage{user, call("call_a"), output("call_a"), second, call("call_a"), output("call_a")}, []string{skipThoughtSignatureValidator, "second"}},
		{"orphan before user", []schemas.ResponsesMessage{reasoning(marked), user, call("call_a"), output("call_a")}, []string{skipThoughtSignatureValidator}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			contents, _, err := convertResponsesMessagesToGeminiContents(tc.input, "gemini-3-flash-preview", schemas.Gemini)
			require.NoError(t, err)
			var got []string
			for _, content := range contents {
				for _, part := range content.Parts {
					if part.FunctionCall != nil {
						got = append(got, string(part.ThoughtSignature))
					}
				}
			}
			assert.Equal(t, tc.want, got)
		})
	}
}

func BenchmarkGeminiCallSignatureReplay(b *testing.B) {
	user := schemas.ResponsesMessage{Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser), Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("go")}}
	call := schemas.ResponsesMessage{Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall), ResponsesToolMessage: &schemas.ResponsesToolMessage{CallID: schemas.Ptr("lookup"), Name: schemas.Ptr("lookup")}}
	result := schemas.ResponsesMessage{Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCallOutput), ResponsesToolMessage: &schemas.ResponsesToolMessage{CallID: schemas.Ptr("lookup")}}
	input := []schemas.ResponsesMessage{user}
	for i := 0; i < 8; i++ {
		input = append(input, callSignatureReasoning("rs", "lookup", bytes.Repeat([]byte{byte(i)}, 330)), call, result)
	}
	for name, history := range map[string][]schemas.ResponsesMessage{"text": input[:1], "eight_turns": input} {
		b.Run(name, func(b *testing.B) {
			for b.Loop() {
				if _, _, err := convertResponsesMessagesToGeminiContents(history, "gemini-3-flash-preview", schemas.Gemini); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// A /genai client gets the signature back on the functionCall part it came on, not as a
// signature-only part next to it, which Gemini would not accept for the call on replay.
func TestGenAIEgressPutsCallSignatureOnItsCall(t *testing.T) {
	sig := bytes.Repeat([]byte{0xA5}, 400)
	resp, _ := geminiSignedFunctionCallFixture(sig, 16)
	check := func(t *testing.T, parts []*Part) {
		t.Helper()
		calls := geminiCallParts(t, []Content{{Parts: parts}})
		require.Contains(t, calls, "call_a")
		assert.Equal(t, sig, calls["call_a"].ThoughtSignature)
		require.Contains(t, calls, "call_b")
		assert.Empty(t, calls["call_b"].ThoughtSignature)
	}

	t.Run("non-streaming", func(t *testing.T) {
		check(t, ToGeminiResponsesResponse(resp.ToResponsesBifrostResponsesResponse()).Candidates[0].Content.Parts)
	})
	for _, partialArgs := range []bool{false, true} {
		t.Run(fmt.Sprintf("streaming partialArgs=%v", partialArgs), func(t *testing.T) {
			state := &GeminiResponsesStreamState{}
			state.flush()
			events, bErr := resp.ToBifrostResponsesStream(0, state)
			require.Nil(t, bErr)
			var parts []*Part
			for _, chunk := range geminiGenAIChunks(events, partialArgs) {
				for _, c := range chunk.Candidates {
					if c.Content != nil {
						parts = append(parts, c.Content.Parts...)
					}
				}
			}
			check(t, parts)
		})
	}
}

// Claude Code on /anthropic gets the signature as a redacted_thinking block before the
// tool_use, replays the turn as it received it, and Gemini gets the signature on its call.
func TestAnthropicRouteCarriesCallSignatureInRedactedThinking(t *testing.T) {
	for _, rawID := range []string{"call_a", "call:a.b", "call:a:b", "call.a", "call.ts.1", "工具/a"} {
		t.Run(rawID, func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			sig := bytes.Repeat([]byte{0xA5}, 400)
			resp, _ := geminiSignedFunctionCallFixture(sig, 16)

			resp.Candidates[0].Content.Parts[0].FunctionCall.ID = rawID
			id := providerUtils.SanitizeAnthropicToolUseID(rawID)
			blocks := anthropic.ToAnthropicResponsesResponse(ctx, resp.ToResponsesBifrostResponsesResponse()).Content
			require.Len(t, blocks, 3)
			assert.Equal(t, anthropic.AnthropicContentBlockTypeRedactedThinking, blocks[0].Type)
			require.NotNil(t, blocks[0].Data)
			assert.Equal(t, markedCallSignature(rawID, sig), *blocks[0].Data)
			for i, wantID := range []string{id, "call_b"} {
				assert.Equal(t, anthropic.AnthropicContentBlockTypeToolUse, blocks[i+1].Type)
				require.NotNil(t, blocks[i+1].ID)
				assert.Equal(t, wantID, *blocks[i+1].ID)
			}

			toolResult := func(id string) anthropic.AnthropicContentBlock {
				return anthropic.AnthropicContentBlock{Type: anthropic.AnthropicContentBlockTypeToolResult, ToolUseID: schemas.Ptr(id),
					Content: &anthropic.AnthropicContent{ContentStr: schemas.Ptr("ok")}}
			}
			out := buildGeminiRequestFromAnthropic(t, []anthropic.AnthropicMessage{
				anthropicTextMessage(anthropic.AnthropicMessageRoleUser, "go"),
				{Role: anthropic.AnthropicMessageRoleAssistant, Content: anthropic.AnthropicContent{ContentBlocks: blocks}},
				{Role: anthropic.AnthropicMessageRoleUser, Content: anthropic.AnthropicContent{ContentBlocks: []anthropic.AnthropicContentBlock{toolResult(id), toolResult("call_b")}}},
			}, nil)
			calls := geminiCallParts(t, out.Contents)
			replayedID := providerUtils.StripThoughtSignature(id)
			require.Contains(t, calls, replayedID)
			assert.Equal(t, sig, calls[replayedID].ThoughtSignature)
		})
	}
}

// A text answer whose signature Gemini sends on a trailing empty part, as live Vertex streams do.
const geminiSignedTextTurn = `data: {"candidates":[{"content":{"role":"model","parts":[{"text":"**Greeting in Korean**","thought":true}]}}],"modelVersion":"gemini-4-neon"}
data: {"candidates":[{"content":{"role":"model","parts":[{"text":"안녕하세요"}]}}],"modelVersion":"gemini-4-neon"}
data: {"candidates":[{"content":{"role":"model","parts":[{"text":" (annyeonghaseyo)"}]}}],"modelVersion":"gemini-4-neon"}
data: {"candidates":[{"content":{"role":"model","parts":[{"text":"","thoughtSignature":"c2lnbmF0dXJl"}]},"finishReason":"STOP"}],"modelVersion":"gemini-4-neon"}`

// Text, then a bare signature part, then a call: the signature is not the last thing in the turn.
const geminiSignedTextThenCall = `data: {"candidates":[{"content":{"role":"model","parts":[{"text":"Checking."}]}}],"modelVersion":"gemini-4-neon"}
data: {"candidates":[{"content":{"role":"model","parts":[{"text":"","thoughtSignature":"c2lnbmF0dXJl"}]}}],"modelVersion":"gemini-4-neon"}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"get_time","id":"call_t","args":{}}}]},"finishReason":"STOP"}],"modelVersion":"gemini-4-neon"}`

// anthropicStreamBlocks converts Responses stream events to Anthropic frames and lists each
// block's type in start order, failing on a start that skips or reuses an index.
func anthropicStreamBlocks(t *testing.T, events []*schemas.BifrostResponsesStreamResponse) []anthropic.AnthropicContentBlockType {
	t.Helper()
	ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
	defer cancel()
	var blocks []anthropic.AnthropicContentBlockType
	for _, ev := range events {
		for _, out := range anthropic.ToAnthropicResponsesStreamResponse(ctx, ev) {
			if out.Type != anthropic.AnthropicStreamEventTypeContentBlockStart {
				continue
			}
			require.NotNil(t, out.Index)
			require.Equal(t, len(blocks), *out.Index, "content block indices run without gaps")
			blocks = append(blocks, out.ContentBlock.Type)
		}
	}
	return blocks
}

// Claude Code takes a headless answer from the last content block, so an Anthropic message must
// not end on the redacted_thinking that carries a text turn's trailing signature (#5820).
func TestAnthropicRouteEndsTextTurnOnText(t *testing.T) {
	t.Run("streaming", func(t *testing.T) {
		blocks := anthropicStreamBlocks(t, replayGeminiResponsesStream(t, geminiSignedTextTurn, ""))
		require.NotEmpty(t, blocks)
		assert.Equal(t, anthropic.AnthropicContentBlockTypeText, blocks[len(blocks)-1], "blocks: %v", blocks)
		assert.NotContains(t, blocks, anthropic.AnthropicContentBlockTypeRedactedThinking)
	})

	t.Run("streaming signature followed by a call keeps it, in order", func(t *testing.T) {
		blocks := anthropicStreamBlocks(t, replayGeminiResponsesStream(t, geminiSignedTextThenCall, ""))
		assert.Equal(t, []anthropic.AnthropicContentBlockType{
			anthropic.AnthropicContentBlockTypeText,
			anthropic.AnthropicContentBlockTypeRedactedThinking,
			anthropic.AnthropicContentBlockTypeToolUse,
		}, blocks)
	})

	for name, parts := range map[string][]*Part{
		"non-streaming signature on its own part":  {{Text: "안녕하세요"}, {ThoughtSignature: []byte("signature")}},
		"non-streaming signature on the text part": {{Text: "안녕하세요", ThoughtSignature: []byte("signature")}},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			resp := &GenerateContentResponse{ModelVersion: "gemini-4-neon", Candidates: []*Candidate{{
				Content: &Content{Role: "model", Parts: parts}, FinishReason: FinishReasonStop,
			}}}
			blocks := anthropic.ToAnthropicResponsesResponse(ctx, resp.ToResponsesBifrostResponsesResponse()).Content
			require.NotEmpty(t, blocks)
			last := blocks[len(blocks)-1]
			assert.Equal(t, anthropic.AnthropicContentBlockTypeText, last.Type)
			for _, b := range blocks {
				assert.NotEqual(t, anthropic.AnthropicContentBlockTypeRedactedThinking, b.Type)
			}

			// The answer replays to Gemini without its signature, which Gemini accepts for text turns.
			out := buildGeminiRequestFromAnthropic(t, []anthropic.AnthropicMessage{
				anthropicTextMessage(anthropic.AnthropicMessageRoleUser, "Say hello in Korean."),
				{Role: anthropic.AnthropicMessageRoleAssistant, Content: anthropic.AnthropicContent{ContentBlocks: blocks}},
				anthropicTextMessage(anthropic.AnthropicMessageRoleUser, "Again."),
			}, nil)
			require.Len(t, out.Contents, 3)
			assert.Equal(t, "model", out.Contents[1].Role)
		})
	}
}

func TestGeminiStreamCallIDCollision(t *testing.T) {
	const first = `data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"lookup","args":{}},"thoughtSignature":"YQ=="}]}}]}`
	const last = `data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"id":"lookup_2","name":"lookup","args":{}}}]}, "finishReason":"STOP"}]}`
	for name, middle := range map[string]string{
		"whole": `data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"id":"lookup","name":"lookup","args":{}},"thoughtSignature":"Yg=="}]}}]}`,
		"partial": `data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"id":"lookup","name":"lookup","willContinue":true},"thoughtSignature":"Yg=="}]}}]}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.q","stringValue":"x"}]}}]}}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			sse := strings.Join([]string{first, middle, last}, "\n")
			events := replayGeminiResponsesStream(t, sse, "")
			calls, order := geminiResponsesCalls(t, events)
			chat := replayGeminiChatStream(t, sse)
			require.Len(t, order, 3)
			require.Len(t, chat.calls, 3)
			for i, want := range []string{"lookup", "lookup_2", "lookup_2_2"} {
				c := calls[order[i]]
				require.Equal(t, want, c.callID)
				require.Equal(t, want, *c.item.CallID)
				assert.Equal(t, want, geminiCallIDWithoutSignature(chat.calls[i].id))
			}
			assert.Equal(t, []string{"reasoning:bfts_lookup:YQ==", "function_call:lookup", "reasoning:bfts_lookup_2:Yg==", "function_call:lookup_2", "function_call:lookup_2_2"}, signedCallItems(geminiTerminalEvent(t, events).Response.Output))
		})
	}
}

func TestGeminiResultIDsFollowAssignedCalls(t *testing.T) {
	parts := []*Part{
		{FunctionCall: &FunctionCall{Name: "lookup"}},
		{FunctionCall: &FunctionCall{Name: "lookup", ID: "lookup"}},
		{FunctionResponse: &FunctionResponse{Name: "lookup", ID: "lookup", WillContinue: schemas.Ptr(true)}},
		{FunctionResponse: &FunctionResponse{Name: "lookup", ID: "lookup"}},
		{FunctionResponse: &FunctionResponse{Name: "lookup"}},
	}
	state := AcquireGeminiResponsesStreamState()
	defer ReleaseGeminiResponsesStreamState(state)
	var ids []string
	for _, p := range parts {
		if p.FunctionCall != nil {
			processGeminiFunctionCallPart(p, state, 0)
		} else {
			events := processGeminiFunctionResponsePart(p, state, 0)
			ids = append(ids, *events[0].Item.CallID)
		}
	}
	assert.Equal(t, []string{"lookup_2", "lookup_2", "lookup"}, ids)
	state.flush()
	assert.Empty(t, state.callAliases)
	out := convertGeminiCandidatesToResponsesOutput([]*Candidate{{Content: &Content{Role: "model", Parts: parts}}}, "msg")
	require.Len(t, out, 5)
	assert.Equal(t, "lookup_2", *out[0].CallID)
	assert.Equal(t, "lookup", *out[1].CallID)
	assert.Equal(t, *out[1].CallID, *out[2].CallID)
	assert.Equal(t, *out[1].CallID, *out[3].CallID)
	assert.Equal(t, *out[0].CallID, *out[4].CallID)
}

func TestGeminiResultIDsMatchPendingCalls(t *testing.T) {
	for _, tc := range []struct {
		name, first, second, result string
		want                        []string
	}{
		{"explicit then missing", "lookup", "", "", []string{"lookup", "lookup", "lookup_2"}},
		{"both explicit", "a", "b", "", []string{"a", "a", "b"}},
		{"reverse explicit", "a", "b", "b", []string{"b", "b", "a"}},
		{"missing then explicit", "", "b", "", []string{"lookup", "lookup", "b"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parts := []*Part{
				{FunctionCall: &FunctionCall{Name: "lookup", ID: tc.first}},
				{FunctionCall: &FunctionCall{Name: "lookup", ID: tc.second}},
				{FunctionResponse: &FunctionResponse{Name: "lookup", ID: tc.result, WillContinue: schemas.Ptr(true)}},
				{FunctionResponse: &FunctionResponse{Name: "lookup", ID: tc.result}},
				{FunctionResponse: &FunctionResponse{Name: "lookup"}},
			}
			out := convertGeminiCandidatesToResponsesOutput([]*Candidate{{Content: &Content{Role: "model", Parts: parts}}}, "msg")
			require.Len(t, out, 5)
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			blocks := anthropic.ToAnthropicResponsesResponse(ctx, &schemas.BifrostResponsesResponse{Output: out}).Content
			require.Len(t, blocks, 5)
			state := AcquireGeminiResponsesStreamState()
			defer ReleaseGeminiResponsesStreamState(state)
			for _, p := range parts[:2] {
				processGeminiFunctionCallPart(p, state, 0)
			}
			for i, p := range parts[2:] {
				assert.Equal(t, tc.want[i], *out[2+i].CallID, "unary")
				assert.Equal(t, tc.want[i], *blocks[2+i].ToolUseID, "messages")
				events := processGeminiFunctionResponsePart(p, state, 0)
				assert.Equal(t, tc.want[i], *events[0].Item.CallID, "stream")
			}
		})
	}
}

func TestGeminiGeneratedCallIDLength(t *testing.T) {
	for _, n := range []int{62, 63, 64, 65} {
		name := strings.Repeat("X", n)
		taken := map[string]bool{}
		for i := 1; i <= 12; i++ {
			id := uniqueFallbackCallID(name, func(id string) bool { return taken[id] })
			require.LessOrEqual(t, len(id), 64)
			require.False(t, taken[id])
			taken[id] = true
		}
	}
	for _, base := range []string{strings.Repeat("X", 61) + "_ts", strings.Repeat("X", 63) + "é"} {
		id := uniqueFallbackCallID(base, func(string) bool { return false })
		assert.LessOrEqual(t, len(id), 64)
		assert.False(t, hasSignatureSeparator(id))
		assert.True(t, utf8.ValidString(id))
	}
	name := strings.Repeat("X", 64)
	expected := name[:62] + "_2"
	parts := []*Part{{FunctionCall: &FunctionCall{Name: name}}, {FunctionCall: &FunctionCall{Name: name, ID: name}}}
	out := convertGeminiCandidatesToResponsesOutput([]*Candidate{{Content: &Content{Role: "model", Parts: parts}}}, "msg")
	require.Equal(t, expected, *out[0].CallID)
	require.Equal(t, name, *out[1].CallID)
	sse := fmt.Sprintf(`data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":%[1]q,"args":{}}}]}}]}
data: {"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":%[1]q,"id":%[1]q,"args":{}},"thoughtSignature":"YQ=="}]},"finishReason":"STOP"}]}`, name)
	events := replayGeminiResponsesStream(t, sse, "")
	assert.Equal(t, []string{"function_call:" + name, "reasoning:bfts_" + expected + ":YQ==", "function_call:" + expected}, signedCallItems(geminiTerminalEvent(t, events).Response.Output))
	chat := replayGeminiChatStream(t, sse)
	require.Len(t, chat.calls, 2)
	assert.Equal(t, expected, geminiCallIDWithoutSignature(chat.calls[1].id))
}

func BenchmarkGeminiCallIDPairing(b *testing.B) {
	for _, id := range []string{"explicit", "", strings.Repeat("X", 64)} {
		parts := []*Part{{FunctionCall: &FunctionCall{Name: "lookup", ID: id}}}
		if len(id) == 64 {
			parts = append([]*Part{{FunctionCall: &FunctionCall{Name: id}}}, parts...)
		}
		candidates := []*Candidate{{Content: &Content{Role: "model", Parts: parts}}}
		b.Run(fmt.Sprintf("unary-%d", len(id)), func(b *testing.B) {
			for b.Loop() {
				convertGeminiCandidatesToResponsesOutput(candidates, "msg")
			}
		})
		b.Run(fmt.Sprintf("stream-%d", len(id)), func(b *testing.B) {
			state := AcquireGeminiResponsesStreamState()
			defer ReleaseGeminiResponsesStreamState(state)
			for b.Loop() {
				for _, p := range parts {
					processGeminiFunctionCallPart(p, state, 0)
				}
				state.flush()
			}
		})
	}
}
