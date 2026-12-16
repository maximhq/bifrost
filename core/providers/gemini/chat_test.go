package gemini_test

import (
	"encoding/json"
	"math"
	"strings"
	"testing"

	"github.com/maximhq/bifrost/core/providers/gemini"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	schemas "github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// Gemini image-generation models (e.g. gemini-2.5-flash-image) return the
// generated image as a Part carrying only InlineData, no text. Bifrost's own
// Responses converter and image converter already preserve this field; the
// Chat Completions converters must too, on both the unary and streaming path.

// TestToBifrostChatResponse_InlineDataImage pins that a unary response whose only
// part is an image InlineData blob yields an image_url content block carrying the
// image as a data URL instead of an empty message.
func TestToBifrostChatResponse_InlineDataImage(t *testing.T) {
	response := &gemini.GenerateContentResponse{
		ResponseID:   "inline-image-test",
		ModelVersion: "gemini-2.5-flash-image",
		Candidates: []*gemini.Candidate{
			{
				FinishReason: gemini.FinishReasonStop,
				Content: &gemini.Content{
					Role: string(gemini.RoleModel),
					Parts: []*gemini.Part{
						{InlineData: &gemini.Blob{MIMEType: "image/png", Data: "cGluZ3BvbmdpbWFnZWJ5dGVz"}},
					},
				},
			},
		},
		UsageMetadata: &gemini.GenerateContentResponseUsageMetadata{
			CandidatesTokenCount: 1290,
		},
	}

	bifrostResp := response.ToBifrostChatResponse()
	require.NotNil(t, bifrostResp)
	require.Len(t, bifrostResp.Choices, 1)

	message := bifrostResp.Choices[0].ChatNonStreamResponseChoice.Message
	require.NotNil(t, message)
	require.NotNil(t, message.Content)
	require.Len(t, message.Content.ContentBlocks, 1,
		"the generated image must appear as a content block instead of being silently dropped")

	block := message.Content.ContentBlocks[0]
	assert.Equal(t, schemas.ChatContentBlockTypeImage, block.Type)
	require.NotNil(t, block.ImageURLStruct)
	assert.Equal(t, "data:image/png;base64,cGluZ3BvbmdpbWFnZWJ5dGVz", block.ImageURLStruct.URL)
}

// TestToBifrostChatResponse_InlineDataAudio pins that a unary response whose only
// part is an audio InlineData blob yields an input_audio content block with the raw
// base64 payload and the format derived from the MIME type.
func TestToBifrostChatResponse_InlineDataAudio(t *testing.T) {
	response := &gemini.GenerateContentResponse{
		ResponseID:   "inline-audio-test",
		ModelVersion: "gemini-2.5-flash-native-audio",
		Candidates: []*gemini.Candidate{
			{
				FinishReason: gemini.FinishReasonStop,
				Content: &gemini.Content{
					Role: string(gemini.RoleModel),
					Parts: []*gemini.Part{
						{InlineData: &gemini.Blob{MIMEType: "audio/wav", Data: "d2F2Ynl0ZXM="}},
					},
				},
			},
		},
	}

	bifrostResp := response.ToBifrostChatResponse()
	require.NotNil(t, bifrostResp)
	message := bifrostResp.Choices[0].ChatNonStreamResponseChoice.Message
	require.NotNil(t, message.Content)
	require.Len(t, message.Content.ContentBlocks, 1)

	block := message.Content.ContentBlocks[0]
	assert.Equal(t, schemas.ChatContentBlockTypeInputAudio, block.Type)
	require.NotNil(t, block.InputAudio)
	assert.Equal(t, "d2F2Ynl0ZXM=", block.InputAudio.Data)
	require.NotNil(t, block.InputAudio.Format)
	assert.Equal(t, "wav", *block.InputAudio.Format)
}

// TestToBifrostChatResponse_InlineDataWithPrecedingText pins that a caption beside
// the image (observed in live traffic as text parts preceding a solo InlineData part)
// keeps both the text block and the image block, in order, rather than collapsing to a
// string or dropping either.
func TestToBifrostChatResponse_InlineDataWithPrecedingText(t *testing.T) {
	response := &gemini.GenerateContentResponse{
		ResponseID:   "inline-image-with-text-test",
		ModelVersion: "gemini-2.5-flash-image",
		Candidates: []*gemini.Candidate{
			{
				FinishReason: gemini.FinishReasonStop,
				Content: &gemini.Content{
					Role: string(gemini.RoleModel),
					Parts: []*gemini.Part{
						{Text: "Here is your image:"},
						{InlineData: &gemini.Blob{MIMEType: "image/png", Data: "aW1hZ2VieXRlcw=="}},
					},
				},
			},
		},
	}

	bifrostResp := response.ToBifrostChatResponse()
	message := bifrostResp.Choices[0].ChatNonStreamResponseChoice.Message
	require.NotNil(t, message.Content)
	require.Len(t, message.Content.ContentBlocks, 2)
	assert.Equal(t, schemas.ChatContentBlockTypeText, message.Content.ContentBlocks[0].Type)
	assert.Equal(t, schemas.ChatContentBlockTypeImage, message.Content.ContentBlocks[1].Type)
}

// TestToBifrostChatResponse_NilPartBeforeText pins that a nil candidate part (a JSON
// null) is skipped and the text after it still becomes the message content.
func TestToBifrostChatResponse_NilPartBeforeText(t *testing.T) {
	response := &gemini.GenerateContentResponse{
		ResponseID:   "nil-part-test",
		ModelVersion: "gemini-2.5-flash",
		Candidates: []*gemini.Candidate{{
			FinishReason: gemini.FinishReasonStop,
			Content:      &gemini.Content{Role: string(gemini.RoleModel), Parts: []*gemini.Part{nil, {Text: "after the nil part"}}},
		}},
	}

	var bifrostResp *schemas.BifrostChatResponse
	require.NotPanics(t, func() { bifrostResp = response.ToBifrostChatResponse() })
	require.Len(t, bifrostResp.Choices, 1)
	message := bifrostResp.Choices[0].ChatNonStreamResponseChoice.Message
	require.NotNil(t, message.Content)
	require.NotNil(t, message.Content.ContentStr)
	assert.Equal(t, "after the nil part", *message.Content.ContentStr)
}

// TestToBifrostChatCompletionStream_NilPartBeforeText pins that a streamed final chunk
// (finishReason plus usage) whose parts open with a nil entry still streams the text
// after it and ends the stream.
func TestToBifrostChatCompletionStream_NilPartBeforeText(t *testing.T) {
	response := &gemini.GenerateContentResponse{
		ResponseID:   "nil-part-stream-test",
		ModelVersion: "gemini-2.5-flash",
		Candidates: []*gemini.Candidate{{
			FinishReason: gemini.FinishReasonStop,
			Content:      &gemini.Content{Role: string(gemini.RoleModel), Parts: []*gemini.Part{nil, {Text: "after the nil part"}}},
		}},
		UsageMetadata: &gemini.GenerateContentResponseUsageMetadata{PromptTokenCount: 3, CandidatesTokenCount: 4, TotalTokenCount: 7},
	}

	var chunks []*schemas.BifrostChatResponse
	var bifrostErr *schemas.BifrostError
	var isLast bool
	require.NotPanics(t, func() {
		chunks, bifrostErr, isLast = response.ToBifrostChatCompletionStream(gemini.NewGeminiStreamState())
	})
	require.Nil(t, bifrostErr)
	assert.True(t, isLast, "a STOP chunk must end the stream")
	var text string
	for _, c := range chunks {
		for _, choice := range c.Choices {
			if choice.ChatStreamResponseChoice != nil && choice.ChatStreamResponseChoice.Delta != nil && choice.ChatStreamResponseChoice.Delta.Content != nil {
				text += *choice.ChatStreamResponseChoice.Delta.Content
			}
		}
	}
	assert.Equal(t, "after the nil part", text, "text after the nil part must be streamed")
}

// TestToBifrostChatCompletionStream_InlineDataImage pins that a streamed chunk whose
// only part is an image InlineData blob converts to exactly one delta whose Content
// carries the image as a data URL, instead of being silently skipped.
func TestToBifrostChatCompletionStream_InlineDataImage(t *testing.T) {
	response := &gemini.GenerateContentResponse{
		ResponseID:   "inline-image-stream-test",
		ModelVersion: "gemini-2.5-flash-image",
		Candidates: []*gemini.Candidate{
			{
				Content: &gemini.Content{
					Role: string(gemini.RoleModel),
					Parts: []*gemini.Part{
						{InlineData: &gemini.Blob{MIMEType: "image/png", Data: "c3RyZWFtaW1hZ2U="}},
					},
				},
			},
		},
	}

	state := gemini.NewGeminiStreamState()
	chunks, bifrostErr, isLast := response.ToBifrostChatCompletionStream(state)
	require.Nil(t, bifrostErr)
	require.Len(t, chunks, 1, "the chunk carrying the image must not be silently skipped")
	assert.False(t, isLast)

	require.Len(t, chunks[0].Choices, 1)
	delta := chunks[0].Choices[0].ChatStreamResponseChoice.Delta
	require.NotNil(t, delta)
	require.NotNil(t, delta.Content, "the image must be recoverable from the streamed delta")
	assert.Equal(t, "data:image/png;base64,c3RyZWFtaW1hZ2U=", *delta.Content)
}

// TestToBifrostChatCompletionStream_InlineDataAudio pins that a streamed chunk whose
// only part is an audio InlineData blob converts to one delta carrying the payload in
// delta.Audio, and that the has-content guard does not skip an audio-only chunk.
func TestToBifrostChatCompletionStream_InlineDataAudio(t *testing.T) {
	response := &gemini.GenerateContentResponse{
		ResponseID:   "inline-audio-stream-test",
		ModelVersion: "gemini-2.5-flash-native-audio",
		Candidates: []*gemini.Candidate{
			{
				Content: &gemini.Content{
					Role: string(gemini.RoleModel),
					Parts: []*gemini.Part{
						{InlineData: &gemini.Blob{MIMEType: "audio/wav", Data: "c3RyZWFtYXVkaW8="}},
					},
				},
			},
		},
	}

	state := gemini.NewGeminiStreamState()
	chunks, bifrostErr, isLast := response.ToBifrostChatCompletionStream(state)
	require.Nil(t, bifrostErr)
	require.Len(t, chunks, 1, "a chunk carrying only inline audio must not be skipped by the has-content guard")
	assert.False(t, isLast)

	delta := chunks[0].Choices[0].ChatStreamResponseChoice.Delta
	require.NotNil(t, delta)
	require.NotNil(t, delta.Audio, "the audio must be recoverable from the streamed delta")
	assert.Equal(t, "c3RyZWFtYXVkaW8=", delta.Audio.Data)
	assert.Nil(t, delta.Content, "audio travels in its own field, not in Content")
}

// TestToBifrostChatCompletionStream_SplitsMixedInlineMedia pins that a single Gemini
// chunk whose parts mix text with inline media is emitted as separate deltas in the
// original part order, one per inline-media part, so an image data URL is never fused
// into surrounding text. Consecutive text parts still share one delta, and the finish
// reason and usage land only on the final delta.
func TestToBifrostChatCompletionStream_SplitsMixedInlineMedia(t *testing.T) {
	const imageDataURL = "data:image/png;base64,bWl4ZWRpbWFnZQ=="
	image := &gemini.Part{InlineData: &gemini.Blob{MIMEType: "image/png", Data: "bWl4ZWRpbWFnZQ=="}}
	audio := &gemini.Part{InlineData: &gemini.Blob{MIMEType: "audio/wav", Data: "bWl4ZWRhdWRpbw=="}}

	type wantDelta struct {
		text      string
		audioData string
	}

	tests := []struct {
		name  string
		parts []*gemini.Part
		want  []wantDelta
	}{
		{
			name:  "text then image",
			parts: []*gemini.Part{{Text: "Here is your image:"}, image},
			want:  []wantDelta{{text: "Here is your image:"}, {text: imageDataURL}},
		},
		{
			name:  "image then text",
			parts: []*gemini.Part{image, {Text: "Done."}},
			want:  []wantDelta{{text: imageDataURL}, {text: "Done."}},
		},
		{
			name:  "text image text",
			parts: []*gemini.Part{{Text: "Before "}, image, {Text: " after"}},
			want:  []wantDelta{{text: "Before "}, {text: imageDataURL}, {text: " after"}},
		},
		{
			name:  "text then audio",
			parts: []*gemini.Part{{Text: "Listen:"}, audio},
			want:  []wantDelta{{text: "Listen:"}, {audioData: "bWl4ZWRhdWRpbw=="}},
		},
		{
			name:  "two text parts stay in one delta",
			parts: []*gemini.Part{{Text: "Hello, "}, {Text: "world"}},
			want:  []wantDelta{{text: "Hello, world"}},
		},
		{
			name:  "image alone needs no split",
			parts: []*gemini.Part{image},
			want:  []wantDelta{{text: imageDataURL}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			response := &gemini.GenerateContentResponse{
				ResponseID:   "mixed-stream-test",
				ModelVersion: "gemini-2.5-flash-image",
				Candidates: []*gemini.Candidate{
					{
						FinishReason: gemini.FinishReasonStop,
						Content: &gemini.Content{
							Role:  string(gemini.RoleModel),
							Parts: tt.parts,
						},
					},
				},
				UsageMetadata: &gemini.GenerateContentResponseUsageMetadata{
					CandidatesTokenCount: 1297,
				},
			}

			chunks, bifrostErr, isLast := response.ToBifrostChatCompletionStream(gemini.NewGeminiStreamState())
			require.Nil(t, bifrostErr)
			assert.True(t, isLast, "a finish reason with usage closes the stream")
			require.Len(t, chunks, len(tt.want), "each inline-media part must be its own delta")

			for i, want := range tt.want {
				require.Len(t, chunks[i].Choices, 1)
				choice := chunks[i].Choices[0]
				delta := choice.ChatStreamResponseChoice.Delta
				require.NotNil(t, delta)

				if want.audioData != "" {
					require.NotNil(t, delta.Audio, "delta %d must carry the audio", i)
					assert.Equal(t, want.audioData, delta.Audio.Data)
					assert.Nil(t, delta.Content, "delta %d must not put audio into Content", i)
				} else {
					require.NotNil(t, delta.Content, "delta %d must carry content", i)
					assert.Equal(t, want.text, *delta.Content)
					if strings.HasPrefix(*delta.Content, "data:image/") {
						assert.Equal(t, imageDataURL, *delta.Content,
							"an image delta must hold the data URL alone, with no text fused around it")
					} else {
						assert.NotContains(t, *delta.Content, "data:image/",
							"a text delta must not have image bytes appended to it")
					}
				}

				if i == len(tt.want)-1 {
					require.NotNil(t, choice.FinishReason, "the final delta carries the finish reason")
					assert.Equal(t, "stop", *choice.FinishReason)
					assert.NotNil(t, chunks[i].Usage, "the final delta carries usage")
				} else {
					assert.Nil(t, choice.FinishReason, "only the final delta may carry the finish reason")
					assert.Nil(t, chunks[i].Usage, "only the final delta may carry usage")
				}
			}
		})
	}
}

// TestToBifrostChatCompletionStream_ErrorFinishReasonIsNotSplit pins that a chunk
// mixing text and inline media on a candidate whose finish reason is an error (here a
// safety block) is not split into pieces: the converter must return the single error
// response and suppress every part, exactly as it does for an unmixed chunk, instead of
// leaking the text or the image ahead of the content-filter error.
func TestToBifrostChatCompletionStream_ErrorFinishReasonIsNotSplit(t *testing.T) {
	tests := []struct {
		name         string
		finishReason gemini.FinishReason
	}{
		{name: "safety", finishReason: gemini.FinishReasonSafety},
		{name: "image safety", finishReason: gemini.FinishReasonImageSafety},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			response := &gemini.GenerateContentResponse{
				ResponseID:   "blocked-mixed-stream-test",
				ModelVersion: "gemini-2.5-flash-image",
				Candidates: []*gemini.Candidate{
					{
						FinishReason: tt.finishReason,
						Content: &gemini.Content{
							Role: string(gemini.RoleModel),
							Parts: []*gemini.Part{
								{Text: "Here is your image:"},
								{InlineData: &gemini.Blob{MIMEType: "image/png", Data: "YmxvY2tlZA=="}},
							},
						},
					},
				},
				UsageMetadata: &gemini.GenerateContentResponseUsageMetadata{CandidatesTokenCount: 12},
			}

			chunks, bifrostErr, isLast := response.ToBifrostChatCompletionStream(gemini.NewGeminiStreamState())
			require.Nil(t, bifrostErr)
			assert.True(t, isLast)
			require.Len(t, chunks, 1, "a filtered candidate must yield the single error response, not split pieces")
			require.Len(t, chunks[0].Choices, 1)

			choice := chunks[0].Choices[0]
			require.NotNil(t, choice.FinishReason)
			assert.Equal(t, gemini.ConvertGeminiFinishReasonToBifrost(tt.finishReason), *choice.FinishReason)
			if delta := choice.ChatStreamResponseChoice.Delta; delta != nil && delta.Content != nil {
				assert.NotContains(t, *delta.Content, "data:image/", "the blocked image must not leak")
				assert.NotContains(t, *delta.Content, "Here is your image", "the blocked text must not leak")
			}
		})
	}
}

// TestToGeminiChatCompletionRequest_MidConversationSystemInlined pins the Chat Completions path
// to what the Responses path already does (inlineGeminiSystemReminder): a role:"system" message
// that arrives after the conversation has started is inlined at its position as a user turn, not
// hoisted into systemInstruction. Gemini's implicit cache is prefix-based, so a systemInstruction
// that grows by one reminder per turn invalidates the whole cached conversation behind it.
func TestToGeminiChatCompletionRequest_MidConversationSystemInlined(t *testing.T) {
	str := func(role schemas.ChatMessageRole, text string) schemas.ChatMessage {
		return schemas.ChatMessage{Role: role, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr(text)}}
	}
	const reminder = "<total_tokens>15000000 tokens left</total_tokens>"
	turn1 := []schemas.ChatMessage{
		str(schemas.ChatMessageRoleSystem, "You are Claude Code."),
		str(schemas.ChatMessageRoleUser, "first user turn"),
		str(schemas.ChatMessageRoleSystem, "Available agent types for the Agent tool: claude, Explore, Plan."),
		str(schemas.ChatMessageRoleAssistant, "ok"),
		str(schemas.ChatMessageRoleUser, "second user turn"),
		str(schemas.ChatMessageRoleSystem, reminder),
	}
	turn2 := append(append([]schemas.ChatMessage{}, turn1...),
		str(schemas.ChatMessageRoleAssistant, "done"),
		str(schemas.ChatMessageRoleUser, "third user turn"),
		str(schemas.ChatMessageRoleSystem, reminder),
	)
	convert := func(msgs []schemas.ChatMessage) *gemini.GeminiGenerationRequest {
		req, err := gemini.ToGeminiChatCompletionRequest(&schemas.BifrostContext{}, &schemas.BifrostChatRequest{
			Provider: schemas.Gemini, Model: "gemini-2.5-flash", Input: msgs,
		})
		require.NoError(t, err)
		return req
	}
	r1, r2 := convert(turn1), convert(turn2)

	require.NotNil(t, r1.SystemInstruction)
	require.Len(t, r1.SystemInstruction.Parts, 1, "only the leading system prompt belongs in systemInstruction")
	assert.Equal(t, r1.SystemInstruction, r2.SystemInstruction, "turn N+1 must not grow systemInstruction with the new trailing reminder")

	require.GreaterOrEqual(t, len(r2.Contents), len(r1.Contents))
	assert.Equal(t, r1.Contents, r2.Contents[:len(r1.Contents)], "contents of turn N must be a prefix of turn N+1")

	inline := 0
	for _, c := range r2.Contents {
		for _, p := range c.Parts {
			if strings.Contains(p.Text, "<system-reminder>\n<total_tokens>") {
				assert.Equal(t, "user", c.Role, "inlined reminder must be a user turn")
				inline++
			}
		}
	}
	assert.Equal(t, 2, inline, "both trailing reminders must be inlined in place, none hoisted")
}

func TestToGeminiChatCompletionRequest_NMapsToCandidateCount(t *testing.T) {
	cases := []struct {
		name    string
		n       int
		want    int32
		wantErr string
	}{
		{name: "normal", n: 3, want: 3},
		{name: "maximum int32", n: math.MaxInt32, want: math.MaxInt32},
		{name: "above maximum int32", n: math.MaxInt32 + 1, wantErr: "n must be between 1 and 2147483647"},
		{name: "zero", n: 0, wantErr: "n must be between 1 and 2147483647"},
		{name: "negative", n: -1, wantErr: "n must be between 1 and 2147483647"},
	}

	for _, provider := range []schemas.ModelProvider{schemas.Gemini, schemas.Vertex} {
		for _, tt := range cases {
			t.Run(string(provider)+"/"+tt.name, func(t *testing.T) {
				result, err := gemini.ToGeminiChatCompletionRequest(nil, &schemas.BifrostChatRequest{
					Provider: provider,
					Model:    "gemini-2.5-flash",
					Input: []schemas.ChatMessage{{
						Role:    schemas.ChatMessageRoleUser,
						Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("Hello")},
					}},
					Params: &schemas.ChatParameters{N: schemas.Ptr(tt.n)},
				})
				if tt.wantErr != "" {
					require.ErrorContains(t, err, tt.wantErr)
					return
				}
				require.NoError(t, err)
				require.NotNil(t, result)
				assert.Equal(t, tt.want, result.GenerationConfig.CandidateCount)
			})
		}
	}
}

// chatToolResultHasRefKey reports whether any object at any depth of raw has a "$ref" key.
// Gemini reads {"$ref": "<displayName>"} inside function_response.response as a pointer to
// a multimodal part, so a caller's JSON Schema / OpenAPI tool output must never reach the
// wire with one (#7694).
func chatToolResultHasRefKey(raw []byte) bool {
	var found bool
	var walk func(v gjson.Result)
	walk = func(v gjson.Result) {
		v.ForEach(func(key, value gjson.Result) bool {
			if v.IsObject() && key.String() == "$ref" {
				found = true
				return false
			}
			if value.IsObject() || value.IsArray() {
				walk(value)
			}
			return !found
		})
	}
	walk(gjson.ParseBytes(raw))
	return found
}

// TestToGeminiChatCompletionRequest_ToolResultRefKeyStaysOpaque pins that a role:"tool"
// message whose content is a JSON object containing a "$ref" key anywhere is sent to
// Gemini as opaque string content ({"content": "<verbatim text>"}), never as a structured
// function_response.response. Gemini reserves "$ref" there for multimodal part references
// and rejects the request with 400 "does not match to a display_name in the
// function_response.parts" otherwise (#7694). Tool output without "$ref" keeps the
// structured fast path.
func TestToGeminiChatCompletionRequest_ToolResultRefKeyStaysOpaque(t *testing.T) {
	const refOutput = `{"schema":{"$ref":"#/components/schemas/SOM_computer_post_response"}}`
	const plainOutput = `{"temperature":22,"condition":"sunny"}`

	build := func(content *schemas.ChatMessageContent) *schemas.BifrostChatRequest {
		return &schemas.BifrostChatRequest{
			Provider: schemas.Gemini,
			Model:    "gemini-flash-latest",
			Input: []schemas.ChatMessage{
				{
					Role:    schemas.ChatMessageRoleUser,
					Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("Fetch the spec, then reply ok.")},
				},
				{
					Role: schemas.ChatMessageRoleAssistant,
					ChatAssistantMessage: &schemas.ChatAssistantMessage{
						ToolCalls: []schemas.ChatAssistantMessageToolCall{{
							ID:   schemas.Ptr("c1"),
							Type: schemas.Ptr("function"),
							Function: schemas.ChatAssistantMessageToolCallFunction{
								Name:      schemas.Ptr("bash"),
								Arguments: `{"command":"cat spec.json"}`,
							},
						}},
					},
				},
				{
					Role:            schemas.ChatMessageRoleTool,
					ChatToolMessage: &schemas.ChatToolMessage{ToolCallID: schemas.Ptr("c1")},
					Content:         content,
				},
			},
		}
	}

	functionResponse := func(t *testing.T, req *schemas.BifrostChatRequest) []byte {
		t.Helper()
		out, err := gemini.ToGeminiChatCompletionRequest(nil, req)
		require.NoError(t, err)
		require.Len(t, out.Contents, 3)
		require.Len(t, out.Contents[2].Parts, 1)
		require.NotNil(t, out.Contents[2].Parts[0].FunctionResponse)
		return out.Contents[2].Parts[0].FunctionResponse.Response
	}

	t.Run("string content with nested $ref is wrapped as opaque text", func(t *testing.T) {
		resp := functionResponse(t, build(&schemas.ChatMessageContent{ContentStr: schemas.Ptr(refOutput)}))
		assert.False(t, chatToolResultHasRefKey(resp), "function_response.response must not carry a $ref key: %s", resp)
		assert.Equal(t, refOutput, gjson.GetBytes(resp, "content").String(), "tool text must survive verbatim under \"content\"")
	})

	t.Run("text block content with nested $ref is wrapped as opaque text", func(t *testing.T) {
		resp := functionResponse(t, build(&schemas.ChatMessageContent{ContentBlocks: []schemas.ChatContentBlock{{
			Type: schemas.ChatContentBlockTypeText,
			Text: schemas.Ptr(refOutput),
		}}}))
		assert.False(t, chatToolResultHasRefKey(resp), "function_response.response must not carry a $ref key: %s", resp)
		assert.Equal(t, refOutput, gjson.GetBytes(resp, "content").String(), "tool text must survive verbatim under \"content\"")
	})

	t.Run("top-level $ref is wrapped as opaque text", func(t *testing.T) {
		const topLevel = `{"$ref":"#/definitions/Thing"}`
		resp := functionResponse(t, build(&schemas.ChatMessageContent{ContentStr: schemas.Ptr(topLevel)}))
		assert.False(t, chatToolResultHasRefKey(resp), "function_response.response must not carry a $ref key: %s", resp)
		assert.Equal(t, topLevel, gjson.GetBytes(resp, "content").String())
	})

	t.Run("unicode-escaped $ref key is wrapped as opaque text", func(t *testing.T) {
		// JSON allows any character of a key to be escaped; "$r\u0065f" decodes to "$ref".
		escaped := `{"schema":{"$r\u0065f":"#/x"}}`
		resp := functionResponse(t, build(&schemas.ChatMessageContent{ContentStr: schemas.Ptr(escaped)}))
		assert.False(t, chatToolResultHasRefKey(resp), "function_response.response must not carry a $ref key: %s", resp)
		assert.Equal(t, escaped, gjson.GetBytes(resp, "content").String())
	})

	t.Run("JSON object without $ref keeps the structured fast path", func(t *testing.T) {
		resp := functionResponse(t, build(&schemas.ChatMessageContent{ContentStr: schemas.Ptr(plainOutput)}))
		assert.JSONEq(t, plainOutput, string(resp), "plain JSON tool output must still be forwarded as a structured object")
	})
}

// Gemini's function response is text: media a tool returned is named, not silently dropped.
func TestToGeminiChatCompletionRequest_ToolResultNamesMedia(t *testing.T) {
	out, err := gemini.ToGeminiChatCompletionRequest(nil, &schemas.BifrostChatRequest{
		Provider: schemas.Gemini,
		Model:    "gemini-flash-latest",
		Input: []schemas.ChatMessage{
			{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("plot it")}},
			{Role: schemas.ChatMessageRoleAssistant, ChatAssistantMessage: &schemas.ChatAssistantMessage{ToolCalls: []schemas.ChatAssistantMessageToolCall{{
				ID: schemas.Ptr("c1"), Type: schemas.Ptr("function"),
				Function: schemas.ChatAssistantMessageToolCallFunction{Name: schemas.Ptr("plot"), Arguments: `{}`},
			}}}},
			{Role: schemas.ChatMessageRoleTool, ChatToolMessage: &schemas.ChatToolMessage{ToolCallID: schemas.Ptr("c1")}, Content: &schemas.ChatMessageContent{ContentBlocks: []schemas.ChatContentBlock{
		{Type: schemas.ChatContentBlockTypeText, Text: schemas.Ptr("chart below")},
		{Type: schemas.ChatContentBlockTypeImage, ImageURLStruct: &schemas.ChatInputImage{URL: "data:image/png;base64,iVBORw0KGgo="}},
		{Type: schemas.ChatContentBlockTypeInputAudio, InputAudio: &schemas.ChatInputAudio{Data: "SUQz", Format: schemas.Ptr("mp3")}},
	}}},
		},
	})
	require.NoError(t, err)
	response := gjson.GetBytes(out.Contents[2].Parts[0].FunctionResponse.Response, "content").String()
	assert.Contains(t, response, "chart below")
	assert.Contains(t, response, "[image/png")
	assert.Contains(t, response, "[audio/mp3")
}

func chatRequestWithSeed(seed *int) *schemas.BifrostChatRequest {
	return &schemas.BifrostChatRequest{
		Provider: schemas.Gemini,
		Model:    "gemini-2.5-flash",
		Input: []schemas.ChatMessage{
			{
				Role:    schemas.ChatMessageRoleUser,
				Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("Hello")},
			},
		},
		Params: &schemas.ChatParameters{Seed: seed},
	}
}

func TestToGeminiChatCompletionRequest_ForwardsSeed(t *testing.T) {
	geminiReq, err := gemini.ToGeminiChatCompletionRequest(nil, chatRequestWithSeed(schemas.Ptr(42)))
	require.NoError(t, err)
	require.NotNil(t, geminiReq)
	require.NotNil(t, geminiReq.GenerationConfig.Seed)
	assert.Equal(t, int32(42), *geminiReq.GenerationConfig.Seed)
}

func TestToGeminiChatCompletionRequest_ForwardsZeroSeed(t *testing.T) {
	geminiReq, err := gemini.ToGeminiChatCompletionRequest(nil, chatRequestWithSeed(schemas.Ptr(0)))
	require.NoError(t, err)
	require.NotNil(t, geminiReq.GenerationConfig.Seed)
	assert.Equal(t, int32(0), *geminiReq.GenerationConfig.Seed)
}

func TestToGeminiChatCompletionRequest_OmitsSeedWhenUnset(t *testing.T) {
	geminiReq, err := gemini.ToGeminiChatCompletionRequest(nil, chatRequestWithSeed(nil))
	require.NoError(t, err)
	assert.Nil(t, geminiReq.GenerationConfig.Seed)
}

func TestToGeminiChatCompletionRequest_RejectsSeedOutsideInt32(t *testing.T) {
	for _, seed := range []int{math.MaxInt32 + 1, math.MinInt32 - 1} {
		_, err := gemini.ToGeminiChatCompletionRequest(nil, chatRequestWithSeed(schemas.Ptr(seed)))
		require.Error(t, err, "seed %d", seed)
		assert.Contains(t, err.Error(), "seed must be between")
		assert.True(t, providerUtils.IsInvalidRequestError(err), "seed %d must be a caller error, not an internal one", seed)
	}
}

func BenchmarkToGeminiChatCompletionRequest_Seed(b *testing.B) {
	req := chatRequestWithSeed(schemas.Ptr(42))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := gemini.ToGeminiChatCompletionRequest(nil, req); err != nil {
			b.Fatal(err)
		}
	}
}

func responsesRequestWithSeed(seed any) *schemas.BifrostResponsesRequest {
	return &schemas.BifrostResponsesRequest{
		Provider: schemas.Gemini,
		Model:    "gemini-2.5-flash",
		Input: []schemas.ResponsesMessage{{
			Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
			Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("Hello")},
		}},
		Params: &schemas.ResponsesParameters{ExtraParams: map[string]any{"seed": seed}},
	}
}

func TestToGeminiResponsesRequest_ForwardsSeed(t *testing.T) {
	for _, seed := range []int{0, 42, math.MaxInt32, math.MinInt32} {
		geminiReq, err := gemini.ToGeminiResponsesRequest(nil, responsesRequestWithSeed(float64(seed)))
		require.NoError(t, err, "seed %d", seed)
		require.NotNil(t, geminiReq.GenerationConfig.Seed, "seed %d", seed)
		assert.Equal(t, int32(seed), *geminiReq.GenerationConfig.Seed)
	}
}

func TestToGeminiResponsesRequest_RejectsSeedOutsideInt32(t *testing.T) {
	for _, seed := range []int{math.MaxInt32 + 1, math.MinInt32 - 1} {
		_, err := gemini.ToGeminiResponsesRequest(nil, responsesRequestWithSeed(seed))
		require.Error(t, err, "seed %d", seed)
		assert.Contains(t, err.Error(), "seed must be between")
		assert.True(t, providerUtils.IsInvalidRequestError(err), "seed %d must be a caller error, not an internal one", seed)
	}
}

// Gemini 2.x sees no parameters in a root oneOf, and Gemini 3 reads one only in AUTO mode
// (ANY and VALIDATED answer 400), so a union carrying every parameter is flattened unless a
// datasheet row says the model accepts it; then it goes as declared, with no empty
// properties beside it. Probed against the Gemini API 2026-11-27.
func TestToGeminiRequests_RootSchemaComposition(t *testing.T) {
	const union = `{"type":"object","oneOf":[
		{"type":"object","properties":{"kind":{"type":"string","const":"sales"},"region":{"type":"string"}},"required":["kind"]},
		{"type":"object","properties":{"kind":{"type":"string","const":"inventory"},"warehouse":{"type":"string"}},"required":["kind"]}]}`
	params := func(t *testing.T) *schemas.ToolFunctionParameters {
		var p schemas.ToolFunctionParameters
		require.NoError(t, schemas.Unmarshal([]byte(union), &p))
		return &p
	}
	requireSchema := func(t *testing.T, raw []byte, kept bool) {
		t.Helper()
		if kept {
			require.Equal(t, int64(2), gjson.GetBytes(raw, "oneOf.#").Int(), "the union must reach Gemini as declared: %s", raw)
			require.False(t, gjson.GetBytes(raw, "properties").Exists(), "an empty properties beside the union hides it from Gemini: %s", raw)
			return
		}
		require.False(t, gjson.GetBytes(raw, "oneOf").Exists(), "the union must be flattened: %s", raw)
		require.Equal(t, `["kind","region","warehouse"]`, gjson.GetBytes(raw, "@this.properties|@keys").Raw)
	}
	chat := func(t *testing.T, provider schemas.ModelProvider, model string) []byte {
		req, err := gemini.ToGeminiChatCompletionRequest(nil, &schemas.BifrostChatRequest{
			Provider: provider, Model: model,
			Input:  []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: new("hi")}}},
			Params: &schemas.ChatParameters{Tools: []schemas.ChatTool{{Type: schemas.ChatToolTypeFunction, Function: &schemas.ChatToolFunction{Name: "fetch_report", Parameters: params(t)}}}},
		})
		require.NoError(t, err)
		raw, ok := req.Tools[0].FunctionDeclarations[0].ParametersJSONSchema.(json.RawMessage)
		require.True(t, ok, "parametersJsonSchema is not raw JSON")
		return raw
	}
	responses := func(t *testing.T, provider schemas.ModelProvider, model string) []byte {
		req, err := gemini.ToGeminiResponsesRequest(nil, &schemas.BifrostResponsesRequest{
			Provider: provider, Model: model,
			Input: []schemas.ResponsesMessage{{Role: new(schemas.ResponsesInputMessageRoleUser), Content: &schemas.ResponsesMessageContent{ContentStr: new("hi")}}},
			Params: &schemas.ResponsesParameters{Tools: []schemas.ResponsesTool{{
				Type: schemas.ResponsesToolTypeFunction, Name: new("fetch_report"),
				ResponsesToolFunction: &schemas.ResponsesToolFunction{Parameters: params(t)},
			}}},
		})
		require.NoError(t, err)
		raw, ok := req.Tools[0].FunctionDeclarations[0].ParametersJSONSchema.(json.RawMessage)
		require.True(t, ok, "parametersJsonSchema is not raw JSON")
		return raw
	}
	for _, tc := range []struct {
		provider schemas.ModelProvider
		model    string
		kept     bool
	}{
		{schemas.Gemini, "gemini-2.5-flash", false},
		{schemas.Vertex, "gemini-2.5-pro", false},
		{schemas.Gemini, "gemini-3.8-flash", false},
		{schemas.Vertex, "gemini-3.7-flash", false},
	} {
		t.Run(string(tc.provider)+"/"+tc.model, func(t *testing.T) {
			requireSchema(t, chat(t, tc.provider, tc.model), tc.kept)
			requireSchema(t, responses(t, tc.provider, tc.model), tc.kept)
		})
	}

	t.Run("a union beside root properties is sent as declared", func(t *testing.T) {
		var p schemas.ToolFunctionParameters
		require.NoError(t, schemas.Unmarshal([]byte(`{"type":"object","properties":{"query":{"type":"string"}},"anyOf":[{"type":"object","minProperties":1}],"required":["query"]}`), &p))
		req, err := gemini.ToGeminiChatCompletionRequest(nil, &schemas.BifrostChatRequest{
			Provider: schemas.Gemini, Model: "gemini-2.5-flash",
			Input:  []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: new("hi")}}},
			Params: &schemas.ChatParameters{Tools: []schemas.ChatTool{{Type: schemas.ChatToolTypeFunction, Function: &schemas.ChatToolFunction{Name: "search", Parameters: &p}}}},
		})
		require.NoError(t, err)
		raw, _ := req.Tools[0].FunctionDeclarations[0].ParametersJSONSchema.(json.RawMessage)
		require.Equal(t, int64(1), gjson.GetBytes(raw, "anyOf.#").Int(), "%s", raw)
		require.True(t, gjson.GetBytes(raw, "properties.query").Exists(), "%s", raw)
	})

	// Raw parameters (Go SDK) follow the same rules; their properties live only in their bytes.
	rawSchema := func(t *testing.T, path, schema string) []byte {
		t.Helper()
		p, err := schemas.NewRawToolFunctionParameters([]byte(schema))
		require.NoError(t, err)
		var declarations []*gemini.FunctionDeclaration
		if path == "responses" {
			req, err := gemini.ToGeminiResponsesRequest(nil, &schemas.BifrostResponsesRequest{
				Provider: schemas.Gemini, Model: "gemini-2.5-flash",
				Input: []schemas.ResponsesMessage{{Role: new(schemas.ResponsesInputMessageRoleUser), Content: &schemas.ResponsesMessageContent{ContentStr: new("hi")}}},
				Params: &schemas.ResponsesParameters{Tools: []schemas.ResponsesTool{{
					Type: schemas.ResponsesToolTypeFunction, Name: new("fetch_report"),
					ResponsesToolFunction: &schemas.ResponsesToolFunction{Parameters: p},
				}}},
			})
			require.NoError(t, err)
			declarations = req.Tools[0].FunctionDeclarations
		} else {
			req, err := gemini.ToGeminiChatCompletionRequest(nil, &schemas.BifrostChatRequest{
				Provider: schemas.Gemini, Model: "gemini-2.5-flash",
				Input:  []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: new("hi")}}},
				Params: &schemas.ChatParameters{Tools: []schemas.ChatTool{{Type: schemas.ChatToolTypeFunction, Function: &schemas.ChatToolFunction{Name: "fetch_report", Parameters: p}}}},
			})
			require.NoError(t, err)
			declarations = req.Tools[0].FunctionDeclarations
		}
		require.True(t, p.HasRawJSON(), "the caller's schema must not be changed")
		raw, ok := declarations[0].ParametersJSONSchema.(json.RawMessage)
		require.True(t, ok, "parametersJsonSchema is not raw JSON")
		return raw
	}
	for _, path := range []string{"chat", "responses"} {
		t.Run(path+"/raw root union is flattened", func(t *testing.T) {
			requireSchema(t, rawSchema(t, path, union), false)
		})
		t.Run(path+"/raw union beside root properties is sent as declared", func(t *testing.T) {
			raw := rawSchema(t, path, `{"type":"object","properties":{"query":{"type":"string"}},"anyOf":[{"type":"object","minProperties":1}],"required":["query"]}`)
			require.Equal(t, int64(1), gjson.GetBytes(raw, "anyOf.#").Int(), "%s", raw)
			require.True(t, gjson.GetBytes(raw, "properties.query").Exists(), "%s", raw)
		})
	}

	t.Run("datasheet row overrides the fallback", func(t *testing.T) {
		rows := map[string]bool{"gemini-2.5-flash": true, "gemini-3.8-flash": true}
		schemas.SetCapabilityResolver(func(_ schemas.ModelProvider, model string) *schemas.ModelCapabilities {
			if supported, ok := rows[model]; ok {
				return &schemas.ModelCapabilities{SupportsRootSchemaComposition: new(supported)}
			}
			return nil
		})
		t.Cleanup(func() { schemas.SetCapabilityResolver(nil) })
		requireSchema(t, chat(t, schemas.Gemini, "gemini-2.5-flash"), true)
		requireSchema(t, responses(t, schemas.Vertex, "gemini-3.8-flash"), true)
		requireSchema(t, chat(t, schemas.Gemini, "gemini-3.7-flash"), false)
	})
}

func TestVertexChatRecursiveToolParameters(t *testing.T) {
	const parameters = `{"type":"object","required":["filter"],"properties":{"filter":{"$ref":"#/$defs/Filter"}},"$defs":{"Filter":{"anyOf":[{"type":"string"},{"type":"object","additionalProperties":{"$ref":"#/$defs/Filter"}}]}}}`
	for _, tc := range []struct {
		provider schemas.ModelProvider
		bounded  bool
	}{{schemas.Vertex, true}, {schemas.Gemini, true}} {
		t.Run(string(tc.provider), func(t *testing.T) {
			var params schemas.ChatParameters
			require.NoError(t, schemas.Unmarshal([]byte(`{"tools":[{"type":"function","function":{"name":"search_records","parameters":`+parameters+`}}]}`), &params))
			req := &schemas.BifrostChatRequest{
				Provider: tc.provider,
				Model:    "gemini-4-carbon",
				Input:    []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("find records")}}},
				Params:   &params,
			}
			out, err := gemini.ToGeminiChatCompletionRequest(nil, req)
			require.NoError(t, err)
			wire := string(out.Tools[0].FunctionDeclarations[0].ParametersJSONSchema.(json.RawMessage))
			if !tc.bounded {
				assert.Contains(t, wire, `"$ref"`)
				return
			}
			assert.NotContains(t, wire, `"$ref"`)
			assert.JSONEq(t, `["filter"]`, gjson.Get(wire, "required").Raw)
			assert.Equal(t, "string", gjson.Get(wire, "properties.filter.anyOf.1.additionalProperties.anyOf.0.type").String())
		})
	}
}

// BenchmarkToBifrostChatCompletionStreamWholeFunctionCall measures the common stream shape:
// thought text, then a function call sent whole, then the finish chunk.
func BenchmarkToBifrostChatCompletionStreamWholeFunctionCall(b *testing.B) {
	var chunks []*gemini.GenerateContentResponse
	for _, raw := range []string{
		`{"candidates":[{"content":{"role":"model","parts":[{"text":"Looking up the weather.","thought":true}]}}],"modelVersion":"gemini-3.7-flash"}`,
		`{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"get_weather","id":"c1","args":{"city":"Paris","days":3}},"thoughtSignature":"c2lnbmF0dXJl"}]}}],"modelVersion":"gemini-3.7-flash"}`,
		`{"candidates":[{"content":{"role":"model","parts":[{"text":""}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":5,"totalTokenCount":10},"modelVersion":"gemini-3.7-flash"}`,
	} {
		var chunk gemini.GenerateContentResponse
		require.NoError(b, json.Unmarshal([]byte(raw), &chunk))
		chunks = append(chunks, &chunk)
	}
	b.ReportAllocs()
	for b.Loop() {
		state := gemini.NewGeminiStreamState()
		for _, chunk := range chunks {
			if _, bErr, _ := chunk.ToBifrostChatCompletionStream(state); bErr != nil {
				b.Fatal(bErr)
			}
		}
	}
}
