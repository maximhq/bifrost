package vertex

import (
	"bytes"
	"context"
	"testing"

	"github.com/bytedance/sonic"
	"github.com/maximhq/bifrost/core/providers/gemini"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// parseVertexJSONLLines splits the JSONL output into one decoded map per line.
func parseVertexJSONLLines(t *testing.T, data []byte) []map[string]interface{} {
	t.Helper()
	var lines []map[string]interface{}
	for _, raw := range bytes.Split(data, []byte("\n")) {
		if len(bytes.TrimSpace(raw)) == 0 {
			continue
		}
		var m map[string]interface{}
		require.NoError(t, sonic.Unmarshal(raw, &m))
		lines = append(lines, m)
	}
	return lines
}

// TestVertexConvertRequestsToJSONL verifies inline batch requests are converted into Vertex's
// native {"request": {contents...}} shape (via the shared Gemini converter), and that each
// custom_id is carried in the request labels for round-trip correlation.
func TestVertexConvertRequestsToJSONL(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

	t.Run("ConvertsOpenAIMessagesAndCarriesCustomIDLabel", func(t *testing.T) {
		requests := []schemas.BatchRequestItem{
			{
				CustomID: "req-1",
				Body: map[string]interface{}{
					"messages": []interface{}{
						map[string]interface{}{"role": "user", "content": "Hello"},
					},
				},
			},
		}

		data, err := vertexConvertRequestsToJSONL(ctx, requests, "gemini-1.5-flash")
		require.NoError(t, err)

		lines := parseVertexJSONLLines(t, data)
		require.Len(t, lines, 1)

		request, ok := lines[0]["request"].(map[string]interface{})
		require.True(t, ok, "each line must be wrapped in a top-level \"request\" key")

		// OpenAI "messages" must have become Gemini "contents", not passed through verbatim.
		assert.NotContains(t, request, "messages")
		contents, ok := request["contents"].([]interface{})
		require.True(t, ok, "converted request must contain Gemini \"contents\"")
		require.Len(t, contents, 1)

		labels, ok := request["labels"].(map[string]interface{})
		require.True(t, ok, "custom_id must be carried in request labels")
		assert.Equal(t, "req-1", labels[vertexBatchCustomIDLabel])
	})

	t.Run("OmitsLabelsWhenNoCustomID", func(t *testing.T) {
		requests := []schemas.BatchRequestItem{
			{
				Body: map[string]interface{}{
					"messages": []interface{}{
						map[string]interface{}{"role": "user", "content": "Hi"},
					},
				},
			},
		}

		data, err := vertexConvertRequestsToJSONL(ctx, requests, "gemini-1.5-flash")
		require.NoError(t, err)

		lines := parseVertexJSONLLines(t, data)
		require.Len(t, lines, 1)
		request := lines[0]["request"].(map[string]interface{})
		assert.NotContains(t, request, "labels")
	})

	t.Run("PassesThroughNativeBodyVerbatim", func(t *testing.T) {
		requests := []schemas.BatchRequestItem{
			{
				CustomID: "req-native",
				Body: map[string]interface{}{
					"contents": []interface{}{
						map[string]interface{}{
							"role":  "user",
							"parts": []interface{}{map[string]interface{}{"text": "Native"}},
						},
					},
					"tools":         []interface{}{map[string]interface{}{"googleSearch": map[string]interface{}{}}},
					"cachedContent": "cachedContents/abc",
					"labels":        map[string]interface{}{"team": "research"},
				},
			},
		}

		data, err := vertexConvertRequestsToJSONL(ctx, requests, "gemini-1.5-flash")
		require.NoError(t, err)

		lines := parseVertexJSONLLines(t, data)
		require.Len(t, lines, 1)
		request := lines[0]["request"].(map[string]interface{})

		// Native fields outside the Gemini batch struct must survive the conversion.
		assert.Contains(t, request, "tools")
		assert.Equal(t, "cachedContents/abc", request["cachedContent"])
		require.Contains(t, request, "contents")

		// Caller labels are preserved and the custom_id label is merged in.
		labels := request["labels"].(map[string]interface{})
		assert.Equal(t, "research", labels["team"])
		assert.Equal(t, "req-native", labels[vertexBatchCustomIDLabel])
	})

	t.Run("FallsBackToParamsWhenBodyNil", func(t *testing.T) {
		requests := []schemas.BatchRequestItem{
			{
				CustomID: "req-params",
				Params: map[string]interface{}{
					"contents": []interface{}{
						map[string]interface{}{
							"role":  "user",
							"parts": []interface{}{map[string]interface{}{"text": "Native"}},
						},
					},
				},
			},
		}

		data, err := vertexConvertRequestsToJSONL(ctx, requests, "gemini-1.5-flash")
		require.NoError(t, err)

		lines := parseVertexJSONLLines(t, data)
		require.Len(t, lines, 1)
		request := lines[0]["request"].(map[string]interface{})
		contents, ok := request["contents"].([]interface{})
		require.True(t, ok)
		require.Len(t, contents, 1)
	})

	t.Run("EmitsOneLinePerRequest", func(t *testing.T) {
		requests := []schemas.BatchRequestItem{
			{CustomID: "a", Body: map[string]interface{}{"messages": []interface{}{map[string]interface{}{"role": "user", "content": "1"}}}},
			{CustomID: "b", Body: map[string]interface{}{"messages": []interface{}{map[string]interface{}{"role": "user", "content": "2"}}}},
		}

		data, err := vertexConvertRequestsToJSONL(ctx, requests, "gemini-1.5-flash")
		require.NoError(t, err)

		lines := parseVertexJSONLLines(t, data)
		require.Len(t, lines, 2)
		assert.Equal(t, "a", lines[0]["request"].(map[string]interface{})["labels"].(map[string]interface{})[vertexBatchCustomIDLabel])
		assert.Equal(t, "b", lines[1]["request"].(map[string]interface{})["labels"].(map[string]interface{})[vertexBatchCustomIDLabel])
	})

	t.Run("ErrorsWhenItemHasNoBody", func(t *testing.T) {
		requests := []schemas.BatchRequestItem{{CustomID: "empty"}}
		_, err := vertexConvertRequestsToJSONL(ctx, requests, "gemini-1.5-flash")
		require.Error(t, err)
	})

	t.Run("AnthropicConvertsOpenAIBodyAndUsesNativeCustomID", func(t *testing.T) {
		requests := []schemas.BatchRequestItem{
			{
				CustomID: "req-1",
				Body: map[string]interface{}{
					// A system-role message marks this as an OpenAI body needing conversion.
					"messages": []interface{}{
						map[string]interface{}{"role": "system", "content": "You are helpful"},
						map[string]interface{}{"role": "user", "content": "Hello"},
					},
					"max_tokens": 50,
				},
			},
		}

		data, err := vertexConvertRequestsToJSONL(ctx, requests, "claude-3-5-haiku")
		require.NoError(t, err)

		lines := parseVertexJSONLLines(t, data)
		require.Len(t, lines, 1)

		// custom_id is a native top-level field for Claude batch, not Gemini labels.
		assert.Equal(t, "req-1", lines[0]["custom_id"])

		request, ok := lines[0]["request"].(map[string]interface{})
		require.True(t, ok)
		assert.Equal(t, "vertex-2023-10-16", request["anthropic_version"])
		assert.Contains(t, request, "messages")
		assert.NotContains(t, request, "labels")
		assert.NotContains(t, request, "model") // model lives at the job level
	})

	t.Run("AnthropicConvertsOpenAIOnlyFields", func(t *testing.T) {
		// Keys OpenAI has and Anthropic does not: passing them through verbatim makes
		// Claude reject every record, so each one must force conversion on its own.
		for field, value := range map[string]interface{}{
			"stop":             []interface{}{"END"},
			"seed":             42,
			"user":             "u1",
			"store":            true,
			"reasoning_effort": "low",
		} {
			requests := []schemas.BatchRequestItem{
				{
					CustomID: "req-" + field,
					Body: map[string]interface{}{
						"messages": []interface{}{map[string]interface{}{"role": "user", "content": "Hello"}},
						// Comfortably above the thinking floor so reasoning_effort converts cleanly.
						"max_tokens": 4096,
						field:        value,
					},
				},
			}

			data, err := vertexConvertRequestsToJSONL(ctx, requests, "claude-3-5-haiku")
			require.NoError(t, err)

			lines := parseVertexJSONLLines(t, data)
			require.Len(t, lines, 1)
			request := lines[0]["request"].(map[string]interface{})
			assert.NotContains(t, request, field, "%s must not survive into the Anthropic body", field)
			assert.Equal(t, "vertex-2023-10-16", request["anthropic_version"])
		}

		// A bare string tool_choice is OpenAI-only; Anthropic's is always an object.
		requests := []schemas.BatchRequestItem{
			{
				CustomID: "req-tool-choice",
				Body: map[string]interface{}{
					"messages":    []interface{}{map[string]interface{}{"role": "user", "content": "Hello"}},
					"max_tokens":  50,
					"tool_choice": "auto",
				},
			},
		}
		data, err := vertexConvertRequestsToJSONL(ctx, requests, "claude-3-5-haiku")
		require.NoError(t, err)
		lines := parseVertexJSONLLines(t, data)
		require.Len(t, lines, 1)
		request := lines[0]["request"].(map[string]interface{})
		assert.NotEqual(t, "auto", request["tool_choice"])
	})

	t.Run("AnthropicKeepsSharedFieldsAsNative", func(t *testing.T) {
		// stream/metadata/service_tier exist on both APIs, so they must not be read as
		// OpenAI markers — that would send a native body through the lossy converter.
		requests := []schemas.BatchRequestItem{
			{
				CustomID: "req-shared",
				Body: map[string]interface{}{
					"messages":       []interface{}{map[string]interface{}{"role": "user", "content": "Hello"}},
					"max_tokens":     50,
					"metadata":       map[string]interface{}{"user_id": "u1"},
					"service_tier":   "auto",
					"stop_sequences": []interface{}{"END"},
				},
			},
		}

		data, err := vertexConvertRequestsToJSONL(ctx, requests, "claude-3-5-haiku")
		require.NoError(t, err)

		lines := parseVertexJSONLLines(t, data)
		require.Len(t, lines, 1)
		request := lines[0]["request"].(map[string]interface{})
		assert.Equal(t, "auto", request["service_tier"])
		assert.Equal(t, []interface{}{"END"}, request["stop_sequences"])
	})

	t.Run("AnthropicPassesThroughNativeBodyAndDropsModel", func(t *testing.T) {
		requests := []schemas.BatchRequestItem{
			{
				CustomID: "req-native",
				Body: map[string]interface{}{
					"messages":   []interface{}{map[string]interface{}{"role": "user", "content": "Hi"}},
					"system":     "be brief",
					"max_tokens": 64,
					"model":      "claude-3-5-haiku",
				},
			},
		}

		data, err := vertexConvertRequestsToJSONL(ctx, requests, "claude-3-5-haiku")
		require.NoError(t, err)

		lines := parseVertexJSONLLines(t, data)
		require.Len(t, lines, 1)
		assert.Equal(t, "req-native", lines[0]["custom_id"])

		request := lines[0]["request"].(map[string]interface{})
		assert.Equal(t, "vertex-2023-10-16", request["anthropic_version"])
		assert.Equal(t, "be brief", request["system"])
		assert.EqualValues(t, 64, request["max_tokens"])
		assert.NotContains(t, request, "model")
	})

	t.Run("AnthropicPreservesExistingAnthropicVersion", func(t *testing.T) {
		requests := []schemas.BatchRequestItem{
			{
				CustomID: "req-ver",
				Body: map[string]interface{}{
					"messages":          []interface{}{map[string]interface{}{"role": "user", "content": "Hi"}},
					"max_tokens":        16,
					"anthropic_version": "vertex-2023-10-16",
				},
			},
		}

		data, err := vertexConvertRequestsToJSONL(ctx, requests, "claude-3-5-haiku")
		require.NoError(t, err)

		lines := parseVertexJSONLLines(t, data)
		request := lines[0]["request"].(map[string]interface{})
		assert.Equal(t, "vertex-2023-10-16", request["anthropic_version"])
	})
}

// TestToVertexBatchCreateRequestPublisher verifies the batch job model is resolved to the
// correct publisher path per model family, and that already-qualified paths pass through.
func TestToVertexBatchCreateRequestPublisher(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

	cases := []struct {
		name     string
		model    string
		expected string
	}{
		{"AnthropicBareName", "claude-3-5-haiku", "publishers/anthropic/models/claude-3-5-haiku"},
		{"GeminiBareName", "gemini-1.5-flash", "publishers/google/models/gemini-1.5-flash"},
		{"AlreadyQualifiedPassesThrough", "publishers/anthropic/models/claude-3-5-haiku", "publishers/anthropic/models/claude-3-5-haiku"},
		{"PublisherPrefixedName", "meta/llama-3.3-70b-instruct-maas", "publishers/meta/models/llama-3.3-70b-instruct-maas"},
		{"ResourcePathPassesThrough", "projects/p/locations/us-central1/models/123", "projects/p/locations/us-central1/models/123"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := &schemas.BifrostBatchCreateRequest{Model: schemas.Ptr(tc.model)}
			out := ToVertexBatchCreateRequest(ctx, req, "job", "gs://in/input.jsonl", "gs://out/")
			assert.Equal(t, tc.expected, out.Model)
		})
	}
}

// TestToBifrostBatchCreateRequestModelLookup verifies the native batchPredictionJobs body's
// model is reduced to the bare id that key/catalog/pricing lookups match on, while the
// caller's exact publisher path is preserved for a rebuilt job body.
func TestToBifrostBatchCreateRequestModelLookup(t *testing.T) {
	cases := []struct {
		name      string
		model     string
		wantModel string
		wantExtra interface{} // nil when no publisher path was stripped
	}{
		{
			name:      "PublisherPathReducedToBareID",
			model:     "publishers/anthropic/models/claude-3-5-haiku",
			wantModel: "claude-3-5-haiku",
			wantExtra: "publishers/anthropic/models/claude-3-5-haiku",
		},
		{
			name:      "BareNamePassesThrough",
			model:     "claude-3-5-haiku",
			wantModel: "claude-3-5-haiku",
		},
		{
			// Fine-tuned models are addressed by resource path, not publisher path.
			name:      "FineTunedResourcePathPassesThrough",
			model:     "projects/p/locations/us-central1/models/1234",
			wantModel: "projects/p/locations/us-central1/models/1234",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			job := &VertexBatchPredictionJob{Model: tc.model}
			req := ToBifrostBatchCreateRequest(job)

			require.NotNil(t, req.Model)
			assert.Equal(t, tc.wantModel, *req.Model)
			if tc.wantExtra == nil {
				assert.NotContains(t, req.ExtraParams, "model")
			} else {
				assert.Equal(t, tc.wantExtra, req.ExtraParams["model"])
			}
		})
	}

	t.Run("RebuiltBodyReEmitsCallerPublisherPath", func(t *testing.T) {
		// A publisher Bifrost cannot re-derive from the model family: the reduced id must not
		// come back as publishers/google/... when the outbound body is rebuilt.
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		job := &VertexBatchPredictionJob{Model: "publishers/meta/models/llama-3.1-405b-instruct-maas"}
		req := ToBifrostBatchCreateRequest(job)
		assert.Equal(t, "llama-3.1-405b-instruct-maas", *req.Model)

		out := ToVertexBatchCreateRequest(ctx, req, "job", "gs://in/input.jsonl", "gs://out/")
		body, err := providerUtils.MergeExtraParamsIntoJSON(mustMarshal(t, out), out.GetExtraParams())
		require.NoError(t, err)

		var decoded map[string]interface{}
		require.NoError(t, sonic.Unmarshal(body, &decoded))
		assert.Equal(t, "publishers/meta/models/llama-3.1-405b-instruct-maas", decoded["model"])
	})
}

// mustMarshal serializes v to JSON bytes, failing the test if serialization fails.
func mustMarshal(t *testing.T, v interface{}) []byte {
	t.Helper()
	b, err := sonic.Marshal(v)
	require.NoError(t, err)
	return b
}

// TestVertexNormalizeBatchUsage_ThinkingTokens verifies that vertexNormalizeBatchUsage
// accounts for thinking tokens by adding thoughtsTokenCount to completion_tokens
// and creating completion_tokens_details.reasoning_tokens.
func TestVertexNormalizeBatchUsage_ThinkingTokens(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name                 string
		body                 map[string]any
		wantPromptTokens     int
		wantCompletionTokens int
		wantTotalTokens      int
		wantReasoningTokens  int
		wantCachedTokens     int
	}{
		{
			name: "WithThinkingTokens",
			body: map[string]any{
				"usageMetadata": map[string]any{
					"promptTokenCount":     100,
					"candidatesTokenCount": 50,
					"thoughtsTokenCount":   400,
					"totalTokenCount":      550,
				},
			},
			wantPromptTokens:     100,
			wantCompletionTokens: 450, // 50 candidates + 400 thoughts
			wantTotalTokens:      550,
			wantReasoningTokens:  400,
		},
		{
			name: "WithThinkingTokensAndCachedTokens",
			body: map[string]any{
				"usageMetadata": map[string]any{
					"promptTokenCount":        150,
					"candidatesTokenCount":    75,
					"thoughtsTokenCount":      225,
					"totalTokenCount":         450,
					"cachedContentTokenCount": 50,
				},
			},
			wantPromptTokens:     150,
			wantCompletionTokens: 300, // 75 candidates + 225 thoughts
			wantTotalTokens:      450,
			wantReasoningTokens:  225,
			wantCachedTokens:     50,
		},
		{
			name: "ZeroThinkingTokensUnchanged",
			body: map[string]any{
				"usageMetadata": map[string]any{
					"promptTokenCount":     15,
					"candidatesTokenCount": 25,
					"thoughtsTokenCount":   0,
					"totalTokenCount":      40,
				},
			},
			wantPromptTokens:     15,
			wantCompletionTokens: 25,
			wantTotalTokens:      40,
			wantReasoningTokens:  0,
		},
		{
			name: "NoUsageMetadataPassesThrough",
			body: map[string]any{
				"response": "ok",
			},
		},
	}

	for _, tt := range tests {
		tt := tt
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			normalized := vertexNormalizeBatchUsage(tt.body)
			if tt.wantPromptTokens == 0 && tt.wantCompletionTokens == 0 {
				assert.NotContains(t, normalized, "usage")
				return
			}

			usage, ok := normalized["usage"].(map[string]any)
			require.True(t, ok)
			assert.EqualValues(t, tt.wantPromptTokens, usage["prompt_tokens"])
			assert.EqualValues(t, tt.wantCompletionTokens, usage["completion_tokens"])
			assert.EqualValues(t, tt.wantTotalTokens, usage["total_tokens"])

			if tt.wantReasoningTokens > 0 {
				details, ok := usage["completion_tokens_details"].(map[string]any)
				require.True(t, ok, "completion_tokens_details should be present")
				assert.EqualValues(t, tt.wantReasoningTokens, details["reasoning_tokens"])
			} else {
				assert.Nil(t, usage["completion_tokens_details"])
			}

			if tt.wantCachedTokens > 0 {
				details, ok := usage["prompt_tokens_details"].(map[string]any)
				require.True(t, ok, "prompt_tokens_details should be present")
				assert.EqualValues(t, tt.wantCachedTokens, details["cached_tokens"])
			}
		})
	}
}

// TestVertexBatchGCSAudioURLForwardedAsFileURI pins that a chat-shaped inline batch item
// with gs:// input_audio is sent to Gemini-on-Vertex as fileData.fileUri, the way the chat
// path forwards it, instead of reaching the batch audio resolver, which only downloads
// over http(s) and would fail the whole batch.
func TestVertexBatchGCSAudioURLForwardedAsFileURI(t *testing.T) {
	t.Parallel()

	const gcsURI = "gs://bucket/audio/clip.wav"
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

	audioBody := func(audioURL string) map[string]interface{} {
		return map[string]interface{}{
			"messages": []interface{}{
				map[string]interface{}{
					"role": "user",
					"content": []interface{}{
						map[string]interface{}{
							"type":        "input_audio",
							"input_audio": map[string]interface{}{"url": audioURL},
						},
					},
				},
			},
		}
	}

	t.Run("gemini gs audio becomes fileData", func(t *testing.T) {
		original := audioBody(gcsURI)
		requests := []schemas.BatchRequestItem{{CustomID: "audio-1", Body: original}}

		resolved, bifrostErr := resolveVertexBatchAudio(ctx, requests, "gemini-2.5-flash")
		require.Nil(t, bifrostErr)
		require.Len(t, resolved, 1)
		assert.Equal(t, audioBody(gcsURI), original, "the caller's batch body must not be modified")
		assert.Equal(t, audioBody(gcsURI), requests[0].Body, "the caller's batch items must not be modified")

		data, err := vertexConvertRequestsToJSONL(ctx, resolved, "gemini-2.5-flash")
		require.NoError(t, err)
		lines := parseVertexJSONLLines(t, data)
		require.Len(t, lines, 1)

		request := lines[0]["request"].(map[string]interface{})
		contents := request["contents"].([]interface{})
		require.Len(t, contents, 1)
		parts := contents[0].(map[string]interface{})["parts"].([]interface{})
		require.Len(t, parts, 1)
		fileData, ok := parts[0].(map[string]interface{})["fileData"].(map[string]interface{})
		require.True(t, ok, "gs:// audio must be sent as fileData, got %#v", parts[0])
		assert.Equal(t, gcsURI, fileData["fileUri"])
		assert.Equal(t, "audio/wav", fileData["mimeType"])
	})

	t.Run("http audio and Anthropic family left for existing paths", func(t *testing.T) {
		httpBody := audioBody("https://example.com/clip.wav")
		got, err := forwardGCSAudioBatchBody(httpBody, false)
		require.NoError(t, err)
		assert.Equal(t, httpBody, got)

		gcsBody := audioBody(gcsURI)
		got, err = forwardGCSAudioBatchBody(gcsBody, true)
		require.NoError(t, err)
		assert.Equal(t, gcsBody, got)

		requests := []schemas.BatchRequestItem{{CustomID: "claude-1", Body: gcsBody}}
		resolved, bifrostErr := resolveVertexBatchAudio(ctx, requests, "claude-sonnet-4-5")
		require.Nil(t, bifrostErr)
		assert.Equal(t, requests, resolved)
	})

	t.Run("items with nothing to resolve keep the caller's slice", func(t *testing.T) {
		inlineAudio := map[string]interface{}{
			"messages": []interface{}{
				map[string]interface{}{
					"role": "user",
					"content": []interface{}{
						map[string]interface{}{
							"type":        "input_audio",
							"input_audio": map[string]interface{}{"data": "AAAA", "format": "wav"},
						},
					},
				},
			},
		}
		requests := []schemas.BatchRequestItem{
			{CustomID: "text-1", Body: textOnlyBatchBody()},
			{CustomID: "inline-audio-1", Params: inlineAudio},
		}
		resolved, bifrostErr := resolveVertexBatchAudio(ctx, requests, "gemini-2.5-flash")
		require.Nil(t, bifrostErr)
		require.Len(t, resolved, len(requests))
		assert.Same(t, &requests[0], &resolved[0], "no item changed, so the slice must not be copied")
	})

	t.Run("a changed item copies the slice and leaves the caller's intact", func(t *testing.T) {
		text := textOnlyBatchBody()
		requests := []schemas.BatchRequestItem{
			{CustomID: "text-1", Body: text},
			{CustomID: "audio-1", Body: audioBody(gcsURI)},
		}
		resolved, bifrostErr := resolveVertexBatchAudio(ctx, requests, "gemini-2.5-flash")
		require.Nil(t, bifrostErr)
		require.Len(t, resolved, len(requests))
		assert.NotSame(t, &requests[0], &resolved[0])
		assert.Equal(t, textOnlyBatchBody(), resolved[0].Body)
		assert.Equal(t, audioBody(gcsURI), requests[1].Body, "the caller's batch items must not be modified")
		assert.NotEqual(t, requests[1].Body, resolved[1].Body)
	})
}

// textOnlyBatchBody is a decoded inline batch item with no audio, the common case.
func textOnlyBatchBody() map[string]interface{} {
	return map[string]interface{}{
		"messages": []interface{}{
			map[string]interface{}{"role": "system", "content": "You are a helpful assistant."},
			map[string]interface{}{
				"role": "user",
				"content": []interface{}{
					map[string]interface{}{"type": "text", "text": "Summarize the attached notes in three bullet points."},
				},
			},
		},
	}
}

// Text-only inline batch items must pass both audio passes without serializing messages.
func TestVertexBatchAudioPassesTextOnlyItemWithoutAllocating(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	body := textOnlyBatchBody()
	budget := gemini.NewAudioURLBudget()
	allocs := testing.AllocsPerRun(100, func() {
		forwarded, err := forwardGCSAudioBatchBody(body, false)
		require.NoError(t, err)
		_, err = gemini.ResolveBatchAudioURLs(ctx, forwarded, budget)
		require.NoError(t, err)
	})
	require.Zero(t, allocs)
}

// BenchmarkVertexBatchAudioTextOnlyItem measures the per-item cost of the gs:// forward and
// http(s) resolve passes on an inline batch item that carries no audio.
func BenchmarkVertexBatchAudioTextOnlyItem(b *testing.B) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	body := textOnlyBatchBody()
	budget := gemini.NewAudioURLBudget()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		forwarded, err := forwardGCSAudioBatchBody(body, false)
		if err != nil {
			b.Fatal(err)
		}
		if _, err := gemini.ResolveBatchAudioURLs(ctx, forwarded, budget); err != nil {
			b.Fatal(err)
		}
	}
}
