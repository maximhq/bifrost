package gemini_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/bytedance/sonic"
	"github.com/maximhq/bifrost/core/internal/llmtests"
	"github.com/maximhq/bifrost/core/providers/gemini"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/maximhq/bifrost/core/schemas"
)

func TestGemini(t *testing.T) {
	t.Parallel()
	if strings.TrimSpace(os.Getenv("GEMINI_API_KEY")) == "" {
		t.Skip("Skipping Gemini tests because GEMINI_API_KEY is not set")
	}

	client, ctx, cancel, err := llmtests.SetupTest()
	if err != nil {
		t.Fatalf("Error initializing test setup: %v", err)
	}
	defer cancel()
	defer client.Shutdown()

	testConfig := llmtests.ComprehensiveTestConfig{
		Provider:  schemas.Gemini,
		ChatModel: "gemini-2.5-flash",
		Fallbacks: []schemas.Fallback{
			{Provider: schemas.Gemini, Model: "gemini-3.1-flash-lite"},
		},
		VisionModel:              "gemini-2.5-flash",
		EmbeddingModel:           "gemini-embedding-001",
		MultimodalEmbeddingModel: "gemini-embedding-2",
		TranscriptionModel:       "gemini-2.5-flash",
		SpeechSynthesisModel:     "gemini-2.5-flash-preview-tts",
		ImageGenerationModel:     "gemini-2.5-flash-image",
		ImageEditModel:           "gemini-3-pro-image-preview",
		SpeechSynthesisFallbacks: []schemas.Fallback{
			{Provider: schemas.Gemini, Model: "gemini-2.5-pro-preview-tts"},
		},
		ReasoningModel:       "gemini-3.1-pro-preview",
		VideoGenerationModel: "veo-3.1-generate-preview",
		PassthroughModel:     "gemini-2.5-flash",
		RealtimeModel:        "gemini-3.8-live",
		DecisionModel:        "gemini-decision-1",
		Scenarios: llmtests.TestScenarios{
			TextCompletion:             false, // Not supported
			SimpleChat:                 true,
			CompletionStream:           true,
			MultiTurnConversation:      true,
			ToolCalls:                  true,
			ToolCallsStreaming:         true,
			MultipleToolCalls:          true,
			MultipleToolCallsStreaming: true,
			End2EndToolCalling:         true,
			AutomaticFunctionCall:      true,
			WebSearchTool:              true,
			ImageURL:                   false,
			ImageBase64:                true,
			MultipleImages:             false,
			ImageGeneration:            true,
			ImageGenerationStream:      false,
			ImageEdit:                  true,
			VideoGeneration:            false, // disabled for now because of long running operations
			VideoRetrieve:              false,
			VideoDownload:              false,
			FileBase64:                 true,
			FileURL:                    false, // supported files via gemini files api
			CompleteEnd2End:            true,
			Embedding:                  true,
			MultimodalEmbedding:        true,
			Transcription:              false,
			TranscriptionStream:        false,
			SpeechSynthesis:            true,
			SpeechSynthesisStream:      true,
			Reasoning:                  true,
			ListModels:                 true,
			BatchCreate:                true,
			BatchList:                  true,
			BatchRetrieve:              true,
			BatchCancel:                true,
			BatchResults:               true,
			FileUpload:                 true,
			FileList:                   true,
			FileRetrieve:               true,
			FileDelete:                 true,
			FileContent:                false,
			FileBatchInput:             true,
			CountTokens:                true,
			StructuredOutputs:          true, // Structured outputs with nullable enum support
			PassthroughAPI:             true,
			Realtime:                   true,
			Decision:                   true, // native on /v1beta/decisions for gemini-decision-*
		},
	}

	t.Run("GeminiTests", func(t *testing.T) {
		llmtests.RunAllComprehensiveTests(t, client, ctx, testConfig)
	})
}

// TestEmptyCandidatesRegression is a regression test for PR #1018
// Ensures empty/filtered candidates never return empty choices arrays
func TestEmptyCandidatesRegression(t *testing.T) {
	tests := []struct {
		name         string
		response     *gemini.GenerateContentResponse
		isStream     bool
		expectFinish string
	}{
		{
			name: "EmptyCandidates_NonStream",
			response: &gemini.GenerateContentResponse{
				ResponseID:   "test-1",
				ModelVersion: "gemini-2.0-flash",
				Candidates:   []*gemini.Candidate{}, // Empty - the bug case
				UsageMetadata: &gemini.GenerateContentResponseUsageMetadata{
					PromptTokenCount: 10,
					TotalTokenCount:  10,
				},
			},
			isStream:     false,
			expectFinish: "stop",
		},
		{
			name: "EmptyCandidates_Stream",
			response: &gemini.GenerateContentResponse{
				ResponseID:   "test-2",
				ModelVersion: "gemini-2.0-flash",
				Candidates:   []*gemini.Candidate{},
				UsageMetadata: &gemini.GenerateContentResponseUsageMetadata{
					PromptTokenCount: 10,
					TotalTokenCount:  10,
				},
			},
			isStream:     true,
			expectFinish: "stop",
		},
		{
			// A prompt Gemini refuses outright has no candidate; promptFeedback is the only signal.
			name: "PromptBlocked_NonStream",
			response: &gemini.GenerateContentResponse{
				ModelVersion:   "gemini-4-argon",
				PromptFeedback: &gemini.GenerateContentResponsePromptFeedback{BlockReason: "SAFETY", BlockReasonMessage: "The prompt is blocked due to safety"},
			},
			isStream:     false,
			expectFinish: "content_filter",
		},
		{
			name: "PromptBlocked_Stream",
			response: &gemini.GenerateContentResponse{
				ModelVersion:   "gemini-4-argon",
				PromptFeedback: &gemini.GenerateContentResponsePromptFeedback{BlockReason: "PROHIBITED_CONTENT"},
			},
			isStream:     true,
			expectFinish: "content_filter",
		},
		{
			name: "SafetyFilter_NonStream",
			response: &gemini.GenerateContentResponse{
				ResponseID:   "test-3",
				ModelVersion: "gemini-2.0-flash",
				Candidates: []*gemini.Candidate{
					{
						Index:        0,
						FinishReason: gemini.FinishReasonSafety,
						Content:      &gemini.Content{Role: string(gemini.RoleModel), Parts: []*gemini.Part{}},
					},
				},
			},
			isStream:     false,
			expectFinish: "content_filter",
		},
		{
			name: "MalformedFunctionCall_Stream",
			response: &gemini.GenerateContentResponse{
				ResponseID:   "test-4",
				ModelVersion: "gemini-2.0-flash",
				Candidates: []*gemini.Candidate{
					{
						Index:        0,
						FinishReason: gemini.FinishReasonMalformedFunctionCall,
						Content:      &gemini.Content{Role: string(gemini.RoleModel), Parts: []*gemini.Part{}},
					},
				},
			},
			isStream:     true,
			expectFinish: "stop",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var bifrostResp *schemas.BifrostChatResponse

			if tt.isStream {
				chunks, _, _ := tt.response.ToBifrostChatCompletionStream(gemini.NewGeminiStreamState())
				require.Len(t, chunks, 1, "a chunk without inline media converts to exactly one delta")
				bifrostResp = chunks[0]
			} else {
				bifrostResp = tt.response.ToBifrostChatResponse()
			}

			// Critical: Choices must NEVER be empty (this was the PR #1018 bug)
			require.NotNil(t, bifrostResp, "Response should not be nil")
			require.NotEmpty(t, bifrostResp.Choices, "Empty choices array")
			require.Len(t, bifrostResp.Choices, 1, "Should have exactly one error choice")

			// Verify error signal
			choice := bifrostResp.Choices[0]
			require.NotNil(t, choice.FinishReason, "finish_reason must be set")
			assert.Equal(t, tt.expectFinish, *choice.FinishReason, "finish_reason should signal the error type")

			// Verify message structure exists
			if !tt.isStream {
				require.NotNil(t, choice.ChatNonStreamResponseChoice, "Non-stream should have message")
				require.NotNil(t, choice.ChatNonStreamResponseChoice.Message, "Should have message object")
				assert.Equal(t, schemas.ChatMessageRoleAssistant, choice.ChatNonStreamResponseChoice.Message.Role)
			}
		})
	}
}

func TestToBifrostEmbeddingResponsePreservesPrecision(t *testing.T) {
	const want = 0.12345678901234568

	resp := gemini.ToBifrostEmbeddingResponse(&gemini.GeminiEmbeddingResponse{
		Embeddings: []gemini.GeminiEmbedding{
			{
				Values: []float64{want},
			},
		},
	}, "gemini-embedding-001")

	require.NotNil(t, resp)

	got := resp.Data[0].Embedding.EmbeddingArray[0]
	assert.Equal(t, want, got)
	assert.NotEqual(t, float64(float32(want)), got)
}

func TestToBifrostEmbeddingResponseUsage(t *testing.T) {
	// Vertex :embedContent reports usage here and omits Statistics entirely.
	t.Run("usageMetadata is surfaced", func(t *testing.T) {
		resp := gemini.ToBifrostEmbeddingResponse(&gemini.GeminiEmbeddingResponse{
			Embedding: &gemini.GeminiEmbedding{Values: []float64{0.1, 0.2}},
			UsageMetadata: &gemini.GenerateContentResponseUsageMetadata{
				PromptTokenCount: 9,
				TotalTokenCount:  9,
			},
		}, "gemini-embedding-2-preview")

		require.NotNil(t, resp.Usage)
		assert.Equal(t, 9, resp.Usage.PromptTokens)
		assert.Equal(t, 9, resp.Usage.TotalTokens)
	})

	t.Run("usageMetadata without a total falls back to the prompt count", func(t *testing.T) {
		resp := gemini.ToBifrostEmbeddingResponse(&gemini.GeminiEmbeddingResponse{
			Embedding:     &gemini.GeminiEmbedding{Values: []float64{0.1}},
			UsageMetadata: &gemini.GenerateContentResponseUsageMetadata{PromptTokenCount: 4},
		}, "gemini-embedding-2-preview")

		require.NotNil(t, resp.Usage)
		assert.Equal(t, 4, resp.Usage.PromptTokens)
		assert.Equal(t, 4, resp.Usage.TotalTokens)
	})

	// Defensive: no observed Vertex or Gemini response omits promptTokenCount, but a total
	// with a zero prompt would otherwise bill the request as free.
	t.Run("usageMetadata with only a total fills the prompt count from it", func(t *testing.T) {
		resp := gemini.ToBifrostEmbeddingResponse(&gemini.GeminiEmbeddingResponse{
			Embedding:     &gemini.GeminiEmbedding{Values: []float64{0.1}},
			UsageMetadata: &gemini.GenerateContentResponseUsageMetadata{TotalTokenCount: 7},
		}, "gemini-embedding-2-preview")

		require.NotNil(t, resp.Usage)
		assert.Equal(t, 7, resp.Usage.PromptTokens)
		assert.Equal(t, 7, resp.Usage.TotalTokens)
	})

	t.Run("a total-only usageMetadata prefers per-embedding statistics", func(t *testing.T) {
		resp := gemini.ToBifrostEmbeddingResponse(&gemini.GeminiEmbeddingResponse{
			Embeddings: []gemini.GeminiEmbedding{
				{Values: []float64{0.1}, Statistics: &gemini.ContentEmbeddingStatistics{TokenCount: 2}},
				{Values: []float64{0.2}, Statistics: &gemini.ContentEmbeddingStatistics{TokenCount: 3}},
			},
			UsageMetadata: &gemini.GenerateContentResponseUsageMetadata{TotalTokenCount: 5},
		}, "gemini-embedding-2-preview")

		require.NotNil(t, resp.Usage)
		assert.Equal(t, 5, resp.Usage.PromptTokens)
		assert.Equal(t, 5, resp.Usage.TotalTokens)
	})

	t.Run("usageMetadata wins over per-embedding statistics", func(t *testing.T) {
		resp := gemini.ToBifrostEmbeddingResponse(&gemini.GeminiEmbeddingResponse{
			Embedding: &gemini.GeminiEmbedding{
				Values:     []float64{0.1},
				Statistics: &gemini.ContentEmbeddingStatistics{TokenCount: 2},
			},
			UsageMetadata: &gemini.GenerateContentResponseUsageMetadata{PromptTokenCount: 9, TotalTokenCount: 9},
		}, "gemini-embedding-2-preview")

		require.NotNil(t, resp.Usage)
		assert.Equal(t, 9, resp.Usage.PromptTokens)
	})

	t.Run("statistics still drive usage when usageMetadata is absent", func(t *testing.T) {
		resp := gemini.ToBifrostEmbeddingResponse(&gemini.GeminiEmbeddingResponse{
			Embeddings: []gemini.GeminiEmbedding{
				{Values: []float64{0.1}, Statistics: &gemini.ContentEmbeddingStatistics{TokenCount: 2}},
				{Values: []float64{0.2}, Statistics: &gemini.ContentEmbeddingStatistics{TokenCount: 3}},
			},
		}, "gemini-embedding-001")

		require.NotNil(t, resp.Usage)
		assert.Equal(t, 5, resp.Usage.PromptTokens)
	})

	t.Run("no usage reported leaves usage unset", func(t *testing.T) {
		resp := gemini.ToBifrostEmbeddingResponse(&gemini.GeminiEmbeddingResponse{
			Embedding: &gemini.GeminiEmbedding{Values: []float64{0.1}},
		}, "gemini-embedding-001")

		assert.Nil(t, resp.Usage)
	})
}

// TestThoughtSignatureInToolCalls tests that thought signatures are properly embedded in tool call IDs
// for both streaming and non-streaming responses to enable round-trip compatibility
func TestThoughtSignatureInToolCalls(t *testing.T) {
	thoughtSig := []byte{0x01, 0x02, 0x03, 0x04, 0x05} // Sample signature

	tests := []struct {
		name     string
		response *gemini.GenerateContentResponse
		isStream bool
	}{
		{
			name: "NonStream_ToolCallWithThoughtSignature",
			response: &gemini.GenerateContentResponse{
				ResponseID:   "test-non-stream",
				ModelVersion: "gemini-3-pro-preview",
				Candidates: []*gemini.Candidate{
					{
						Index:        0,
						FinishReason: gemini.FinishReasonStop,
						Content: &gemini.Content{
							Role: string(gemini.RoleModel),
							Parts: []*gemini.Part{
								{
									FunctionCall: &gemini.FunctionCall{
										Name: "get_weather",
										ID:   "call_123",
										Args: json.RawMessage(`{"location":"San Francisco"}`),
									},
									ThoughtSignature: thoughtSig,
								},
							},
						},
					},
				},
			},
			isStream: false,
		},
		{
			name: "Stream_ToolCallWithThoughtSignature",
			response: &gemini.GenerateContentResponse{
				ResponseID:   "test-stream",
				ModelVersion: "gemini-3-pro-preview",
				Candidates: []*gemini.Candidate{
					{
						Index:        0,
						FinishReason: gemini.FinishReasonStop,
						Content: &gemini.Content{
							Role: string(gemini.RoleModel),
							Parts: []*gemini.Part{
								{
									FunctionCall: &gemini.FunctionCall{
										Name: "get_weather",
										ID:   "call_456",
										Args: json.RawMessage(`{"location":"New York"}`),
									},
									ThoughtSignature: thoughtSig,
								},
							},
						},
					},
				},
				UsageMetadata: &gemini.GenerateContentResponseUsageMetadata{
					PromptTokenCount: 10,
					TotalTokenCount:  20,
				},
			},
			isStream: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var bifrostResp *schemas.BifrostChatResponse

			if tt.isStream {
				chunks, _, _ := tt.response.ToBifrostChatCompletionStream(gemini.NewGeminiStreamState())
				require.Len(t, chunks, 1, "a chunk without inline media converts to exactly one delta")
				bifrostResp = chunks[0]
			} else {
				bifrostResp = tt.response.ToBifrostChatResponse()
			}

			require.NotNil(t, bifrostResp, "Response should not be nil")
			require.NotEmpty(t, bifrostResp.Choices, "Should have choices")

			choice := bifrostResp.Choices[0]

			// Get tool calls from appropriate response type
			var toolCalls []schemas.ChatAssistantMessageToolCall
			if tt.isStream {
				require.NotNil(t, choice.ChatStreamResponseChoice, "Stream should have delta")
				require.NotNil(t, choice.ChatStreamResponseChoice.Delta, "Should have delta")
				toolCalls = choice.ChatStreamResponseChoice.Delta.ToolCalls
			} else {
				require.NotNil(t, choice.ChatNonStreamResponseChoice, "Non-stream should have message")
				require.NotNil(t, choice.ChatNonStreamResponseChoice.Message, "Should have message")
				require.NotNil(t, choice.ChatNonStreamResponseChoice.Message.ChatAssistantMessage, "Should have assistant message")
				toolCalls = choice.ChatNonStreamResponseChoice.Message.ChatAssistantMessage.ToolCalls
			}

			// Critical: Tool call ID must contain embedded thought signature
			require.Len(t, toolCalls, 1, "Should have exactly one tool call")
			toolCall := toolCalls[0]
			require.NotNil(t, toolCall.ID, "Tool call must have ID")

			// Verify thought signature is embedded in the ID (format: "call_id_ts_base64sig")
			assert.Contains(t, *toolCall.ID, "_ts_", "Tool call ID must contain thought signature separator")

			// Verify we can extract the thought signature from the ID for round-trip
			parts := strings.SplitN(*toolCall.ID, "_ts_", 2)
			require.Len(t, parts, 2, "Should be able to split ID into base and signature")
			assert.NotEmpty(t, parts[1], "Signature part should not be empty")

			// Verify reasoning details also contain the signature (backward compatibility)
			var reasoningDetails []schemas.ChatReasoningDetails
			if tt.isStream {
				reasoningDetails = choice.ChatStreamResponseChoice.Delta.ReasoningDetails
			} else {
				reasoningDetails = choice.ChatNonStreamResponseChoice.Message.ChatAssistantMessage.ReasoningDetails
			}

			assert.NotEmpty(t, reasoningDetails, "Should have reasoning details")
			foundEncrypted := false
			for _, detail := range reasoningDetails {
				if detail.Type == schemas.BifrostReasoningDetailsTypeEncrypted && detail.Signature != nil {
					foundEncrypted = true
					break
				}
			}
			assert.True(t, foundEncrypted, "Should have encrypted reasoning detail with signature")
		})
	}
}

func TestMissingThoughtSignatureUsesBypassSentinel(t *testing.T) {
	result, err := gemini.ToGeminiChatCompletionRequest(nil, &schemas.BifrostChatRequest{
		Model: "gemini-3.1-pro-preview",
		Input: []schemas.ChatMessage{
			{
				Role:    schemas.ChatMessageRoleUser,
				Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("What is the weather?")},
			},
			{
				Role: schemas.ChatMessageRoleAssistant,
				ChatAssistantMessage: &schemas.ChatAssistantMessage{
					ToolCalls: []schemas.ChatAssistantMessageToolCall{{
						ID:   schemas.Ptr("call_1"),
						Type: schemas.Ptr("function"),
						Function: schemas.ChatAssistantMessageToolCallFunction{
							Name:      schemas.Ptr("get_weather"),
							Arguments: `{"location":"Boston"}`,
						},
					}},
				},
			},
			{
				Role:            schemas.ChatMessageRoleTool,
				ChatToolMessage: &schemas.ChatToolMessage{ToolCallID: schemas.Ptr("call_1")},
				Content:         &schemas.ChatMessageContent{ContentStr: schemas.Ptr(`{"temperature":"10C"}`)},
			},
		},
	})

	require.Len(t, result.Contents, 3)
	require.Len(t, result.Contents[1].Parts, 1)
	assert.Equal(t, []byte("skip_thought_signature_validator"), result.Contents[1].Parts[0].ThoughtSignature)

	encoded, err := json.Marshal(result)
	require.NoError(t, err)
	assert.Contains(t, string(encoded), `"thoughtSignature":"skip_thought_signature_validator"`)
	assert.NotContains(t, string(encoded), `"thoughtSignature":"c2tpcF90aG91Z2h0X3NpZ25hdHVyZV92YWxpZGF0b3I="`)
}

func TestGeminiChatCompletionRejectsGCSImageURL(t *testing.T) {
	_, err := gemini.ToGeminiChatCompletionRequest(nil, &schemas.BifrostChatRequest{
		Model: "gemini-3-flash-preview",
		Input: []schemas.ChatMessage{
			{
				Role: schemas.ChatMessageRoleUser,
				Content: &schemas.ChatMessageContent{
					ContentBlocks: []schemas.ChatContentBlock{
						{
							Type: schemas.ChatContentBlockTypeText,
							Text: schemas.Ptr("Describe this image."),
						},
						{
							Type: schemas.ChatContentBlockTypeImage,
							ImageURLStruct: &schemas.ChatInputImage{
								URL: "gs://my-bucket/xxx.png",
							},
						},
					},
				},
			},
		},
	})

	require.Error(t, err)
	assert.Contains(t, err.Error(), `URL scheme "gs" is not allowed`)
}

func TestGeminiResponsesRejectsGCSImageURL(t *testing.T) {
	_, err := gemini.ToGeminiResponsesRequest(nil, &schemas.BifrostResponsesRequest{
		Model: "gemini-3-flash-preview",
		Input: []schemas.ResponsesMessage{
			{
				Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
				Content: &schemas.ResponsesMessageContent{
					ContentBlocks: []schemas.ResponsesMessageContentBlock{
						{
							Type: schemas.ResponsesInputMessageContentBlockTypeText,
							Text: schemas.Ptr("Describe this image."),
						},
						{
							Type: schemas.ResponsesInputMessageContentBlockTypeImage,
							ResponsesInputMessageContentBlockImage: &schemas.ResponsesInputMessageContentBlockImage{
								ImageURL: schemas.Ptr("gs://my-bucket/xxx.png"),
							},
						},
					},
				},
			},
		},
	})

	require.Error(t, err)
	assert.Contains(t, err.Error(), `URL scheme "gs" is not allowed`)
}

func TestEmbeddedThoughtSignatureDoesNotUseBypassSentinel(t *testing.T) {
	thoughtSig := base64.RawURLEncoding.EncodeToString([]byte{0x01, 0x02, 0x03})
	callID := "call_1_ts_" + thoughtSig

	result, err := gemini.ToGeminiChatCompletionRequest(nil, &schemas.BifrostChatRequest{
		Model: "gemini-3.1-pro-preview",
		Input: []schemas.ChatMessage{{
			Role: schemas.ChatMessageRoleAssistant,
			ChatAssistantMessage: &schemas.ChatAssistantMessage{
				ToolCalls: []schemas.ChatAssistantMessageToolCall{{
					ID:   schemas.Ptr(callID),
					Type: schemas.Ptr("function"),
					Function: schemas.ChatAssistantMessageToolCallFunction{
						Name:      schemas.Ptr("get_weather"),
						Arguments: `{"location":"Boston"}`,
					},
				}},
			},
		}},
	})

	require.Len(t, result.Contents, 1)
	require.Len(t, result.Contents[0].Parts, 1)
	assert.NotEqual(t, []byte("skip_thought_signature_validator"), result.Contents[0].Parts[0].ThoughtSignature)

	encoded, err := json.Marshal(result)
	require.NoError(t, err)
	assert.NotContains(t, string(encoded), `"thoughtSignature":"skip_thought_signature_validator"`)
}

func TestThoughtSignatureBypassSentinelRoundTripsThroughJSON(t *testing.T) {
	part := gemini.Part{ThoughtSignature: []byte("skip_thought_signature_validator")}

	encoded, err := json.Marshal(part)
	require.NoError(t, err)
	assert.Contains(t, string(encoded), `"thoughtSignature":"skip_thought_signature_validator"`)

	var decoded gemini.Part
	require.NoError(t, json.Unmarshal(encoded, &decoded))
	assert.Equal(t, []byte("skip_thought_signature_validator"), decoded.ThoughtSignature)
}

func TestGeminiGenerationRequestUnmarshalAcceptsSchemaIntegerConstraints(t *testing.T) {
	tests := []struct {
		name string
		body string
	}{
		{
			name: "numeric constraints",
			body: `{
				"contents": [{"role": "user", "parts": [{"text": "Search docs"}]}],
				"tools": [{
					"functionDeclarations": [{
						"name": "exa_web_search_exa",
						"description": "Search project docs",
						"parameters": {
							"type": "object",
							"minProperties": 1,
							"maxProperties": 3,
							"properties": {
								"query": {"type": "string", "description": "Search query", "minLength": 1, "maxLength": 100},
								"tags": {"type": "array", "items": {"type": "string"}, "minItems": 1, "maxItems": 5}
							},
							"required": ["query"]
						}
					}]
				}]
			}`,
		},
		{
			name: "quoted constraints",
			body: `{
				"contents": [{"role": "user", "parts": [{"text": "Search docs"}]}],
				"tools": [{
					"functionDeclarations": [{
						"name": "exa_web_search_exa",
						"description": "Search project docs",
						"parameters": {
							"type": "object",
							"minProperties": "1",
							"maxProperties": "3",
							"properties": {
								"query": {"type": "string", "description": "Search query", "minLength": "1", "maxLength": "100"},
								"tags": {"type": "array", "items": {"type": "string"}, "minItems": "1", "maxItems": "5"}
							},
							"required": ["query"]
						}
					}]
				}]
			}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var req gemini.GeminiGenerationRequest
			require.NoError(t, sonic.Unmarshal([]byte(tt.body), &req))
			require.Len(t, req.Tools, 1)
			require.Len(t, req.Tools[0].FunctionDeclarations, 1)

			params := req.Tools[0].FunctionDeclarations[0].Parameters
			require.NotNil(t, params)
			require.NotNil(t, params.MinProperties)
			require.NotNil(t, params.MaxProperties)
			assert.Equal(t, int64(1), *params.MinProperties)
			assert.Equal(t, int64(3), *params.MaxProperties)

			query := params.Properties["query"]
			require.NotNil(t, query)
			require.NotNil(t, query.MinLength)
			require.NotNil(t, query.MaxLength)
			assert.Equal(t, int64(1), *query.MinLength)
			assert.Equal(t, int64(100), *query.MaxLength)

			tags := params.Properties["tags"]
			require.NotNil(t, tags)
			require.NotNil(t, tags.MinItems)
			require.NotNil(t, tags.MaxItems)
			assert.Equal(t, int64(1), *tags.MinItems)
			assert.Equal(t, int64(5), *tags.MaxItems)
		})
	}

	t.Run("invalid string constraint", func(t *testing.T) {
		var req gemini.GeminiGenerationRequest
		err := sonic.Unmarshal([]byte(`{
			"tools": [{
				"functionDeclarations": [{
					"name": "exa_web_search_exa",
					"parameters": {
						"type": "object",
						"properties": {
							"query": {"type": "string", "minLength": "many"}
						}
					}
				}]
			}]
		}`), &req)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid schema integer constraint")
	})

	t.Run("max int64 numeric constraint", func(t *testing.T) {
		var req gemini.GeminiGenerationRequest
		require.NoError(t, sonic.Unmarshal([]byte(`{
			"tools": [{
				"functionDeclarations": [{
					"name": "exa_web_search_exa",
					"parameters": {
						"type": "object",
						"properties": {
							"query": {"type": "string", "maxLength": 9223372036854775807}
						}
					}
				}]
			}]
		}`), &req))

		query := req.Tools[0].FunctionDeclarations[0].Parameters.Properties["query"]
		require.NotNil(t, query.MaxLength)
		assert.Equal(t, int64(9223372036854775807), *query.MaxLength)
	})

	t.Run("null constraint remains unset", func(t *testing.T) {
		var req gemini.GeminiGenerationRequest
		require.NoError(t, sonic.Unmarshal([]byte(`{
			"tools": [{
				"functionDeclarations": [{
					"name": "exa_web_search_exa",
					"parameters": {
						"type": "object",
						"properties": {
							"query": {"type": "string", "minLength": null}
						}
					}
				}]
			}]
		}`), &req))

		query := req.Tools[0].FunctionDeclarations[0].Parameters.Properties["query"]
		assert.Nil(t, query.MinLength)
	})

	invalidConstraints := []struct {
		name       string
		constraint string
	}{
		{name: "float", constraint: `1.5`},
		{name: "bool", constraint: `true`},
		{name: "object", constraint: `{}`},
		{name: "array", constraint: `[]`},
		{name: "overflow string", constraint: `"9223372036854775808"`},
	}

	for _, tt := range invalidConstraints {
		t.Run("invalid "+tt.name+" constraint", func(t *testing.T) {
			var req gemini.GeminiGenerationRequest
			err := sonic.Unmarshal([]byte(`{
				"tools": [{
					"functionDeclarations": [{
						"name": "exa_web_search_exa",
						"parameters": {
							"type": "object",
							"properties": {
								"query": {"type": "string", "minLength": `+tt.constraint+`}
							}
						}
					}]
				}]
			}`), &req)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "invalid schema integer constraint")
		})
	}
}

// TestGenAIToolSchemaConstraintsRoundTripAsNumbers verifies integer constraints (string,
// array, and object-property) survive the genai -> Bifrost -> Gemini round trip as JSON
// numbers, since parametersJsonSchema is validated as strict JSON Schema upstream (issue #5433).
func TestGenAIToolSchemaConstraintsRoundTripAsNumbers(t *testing.T) {
	bodyTemplate := `{
		"contents": [{"role": "user", "parts": [{"text": "test"}]}],
		"tools": [{
			"functionDeclarations": [{
				"name": "test_tool",
				"description": "test",
				"parameters": {
					"type": "object",
					"properties": {
						"query": {"type": "string", "description": "text", "minLength": %[1]s, "maxLength": %[2]s},
						"tags": {"type": "array", "items": {"type": "string"}, "minItems": %[3]s, "maxItems": %[4]s}
					},
					"anyOf": [{
						"type": "object",
						"minProperties": %[5]s,
						"maxProperties": %[6]s,
						"properties": {
							"meta": {"type": "object", "minProperties": %[7]s}
						}
					}],
					"required": ["query"]
				}
			}]
		}]
	}`

	tests := []struct {
		name string
		body string
	}{
		{name: "numeric constraints", body: fmt.Sprintf(bodyTemplate, "1", "100", "1", "5", "1", "3", "2")},
		{name: "quoted constraints", body: fmt.Sprintf(bodyTemplate, `"1"`, `"100"`, `"1"`, `"5"`, `"1"`, `"3"`, `"2"`)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var req gemini.GeminiGenerationRequest
			require.NoError(t, sonic.Unmarshal([]byte(tt.body), &req))

			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			bifrostReq := req.ToBifrostResponsesRequest(ctx)
			require.NotNil(t, bifrostReq)

			out, err := gemini.ToGeminiResponsesRequest(ctx, bifrostReq)
			require.NoError(t, err)
			require.Len(t, out.Tools, 1)
			require.Len(t, out.Tools[0].FunctionDeclarations, 1)

			params := parseToolParams(t, out.Tools[0].FunctionDeclarations[0])
			query := getSchemaProperty(t, params, "query")
			assert.Equal(t, float64(1), query["minLength"], "minLength must be a JSON number")
			assert.Equal(t, float64(100), query["maxLength"], "maxLength must be a JSON number")
			tags := getSchemaProperty(t, params, "tags")
			assert.Equal(t, float64(1), tags["minItems"], "minItems must be a JSON number")
			assert.Equal(t, float64(5), tags["maxItems"], "maxItems must be a JSON number")

			// Object-property constraints flow through convertSchemaToOrderedMap (anyOf/items)
			anyOf, ok := params["anyOf"].([]interface{})
			require.True(t, ok, "anyOf must survive the round trip")
			require.Len(t, anyOf, 1)
			variant, ok := anyOf[0].(map[string]interface{})
			require.True(t, ok, "anyOf variant must be an object")
			assert.Equal(t, float64(1), variant["minProperties"], "minProperties must be a JSON number")
			assert.Equal(t, float64(3), variant["maxProperties"], "maxProperties must be a JSON number")
			meta := getSchemaProperty(t, variant, "meta")
			assert.Equal(t, float64(2), meta["minProperties"], "nested minProperties must be a JSON number")
		})
	}
}

// TestGeminiFunctionDeclarationAcceptsSnakeCaseJSONSchemas pins the snake_case spellings of
// parametersJsonSchema and responseJsonSchema that the google-genai Python SDK sends. Google's API
// accepts both, so a /genai request carrying only the snake_case field used to reach the model with
// no tool schema at all. camelCase wins when both are present.
func TestGeminiFunctionDeclarationAcceptsSnakeCaseJSONSchemas(t *testing.T) {
	var fd gemini.FunctionDeclaration
	require.NoError(t, sonic.Unmarshal([]byte(`{
		"name": "record_ticket",
		"parameters_json_schema": {"type": "object", "properties": {"zq_ticket_code": {"type": "string"}}, "required": ["zq_ticket_code"]},
		"response_json_schema": {"type": "string"}
	}`), &fd))
	params := parseToolParams(t, &fd)
	assert.Equal(t, []interface{}{"zq_ticket_code"}, params["required"])
	require.NotNil(t, fd.ResponseJSONSchema, "response_json_schema dropped")
	assert.Equal(t, map[string]interface{}{"type": "string"}, fd.ResponseJSONSchema)

	var both gemini.FunctionDeclaration
	require.NoError(t, sonic.Unmarshal([]byte(`{
		"name": "f",
		"parametersJsonSchema": {"type": "object", "properties": {"camel": {"type": "string"}}},
		"parameters_json_schema": {"type": "object", "properties": {"snake": {"type": "string"}}},
		"responseJsonSchema": {"type": "integer"},
		"response_json_schema": {"type": "string"}
	}`), &both))
	getSchemaProperty(t, parseToolParams(t, &both), "camel")
	assert.Equal(t, map[string]interface{}{"type": "integer"}, both.ResponseJSONSchema)
}

// TestGeminiSchemaAcceptsSnakeCaseKeywords pins the snake_case schema keywords Google ADK and the
// google-genai SDK send in tool parameters and generationConfig.responseSchema, at every nesting
// level. camelCase wins when both are present, and an explicit camelCase null still counts as present.
func TestGeminiSchemaAcceptsSnakeCaseKeywords(t *testing.T) {
	var s gemini.Schema
	require.NoError(t, sonic.Unmarshal([]byte(`{
		"type": "OBJECT",
		"min_properties": 1,
		"max_properties": 3,
		"property_ordering": ["tags", "name"],
		"properties": {
			"tags": {"type": "ARRAY", "min_items": 4, "max_items": 6, "items": {"type": "STRING", "min_length": 2, "max_length": 8}},
			"name": {"any_of": [{"type": "STRING", "min_length": "3"}, {"type": "NULL"}]}
		}
	}`), &s))
	require.NotNil(t, s.MinProperties)
	require.NotNil(t, s.MaxProperties)
	assert.Equal(t, int64(1), *s.MinProperties)
	assert.Equal(t, int64(3), *s.MaxProperties)
	assert.Equal(t, []string{"tags", "name"}, s.PropertyOrdering)
	tags := s.Properties["tags"]
	require.NotNil(t, tags.MinItems)
	require.NotNil(t, tags.MaxItems)
	assert.Equal(t, int64(4), *tags.MinItems)
	assert.Equal(t, int64(6), *tags.MaxItems)
	require.NotNil(t, tags.Items.MinLength)
	require.NotNil(t, tags.Items.MaxLength)
	assert.Equal(t, int64(2), *tags.Items.MinLength)
	assert.Equal(t, int64(8), *tags.Items.MaxLength)
	name := s.Properties["name"]
	require.Len(t, name.AnyOf, 2)
	require.NotNil(t, name.AnyOf[0].MinLength)
	assert.Equal(t, int64(3), *name.AnyOf[0].MinLength)

	var both gemini.Schema
	require.NoError(t, sonic.Unmarshal([]byte(`{
		"type": "ARRAY",
		"minItems": 2, "min_items": 4,
		"maxItems": null, "max_items": 9,
		"anyOf": [{"type": "STRING"}], "any_of": [{"type": "INTEGER"}, {"type": "NULL"}],
		"propertyOrdering": ["a"], "property_ordering": ["b"]
	}`), &both))
	require.NotNil(t, both.MinItems)
	assert.Equal(t, int64(2), *both.MinItems)
	assert.Nil(t, both.MaxItems, "an explicit camelCase null must not be overwritten by the snake_case sibling")
	require.Len(t, both.AnyOf, 1)
	assert.Equal(t, gemini.TypeString, both.AnyOf[0].Type)
	assert.Equal(t, []string{"a"}, both.PropertyOrdering)
}

// TestGenAISnakeCaseSchemaFieldsSurviveRoundTrip drives a /genai body written the way the
// google-genai Python SDK and Google ADK write it (snake_case schema field names and keywords, topK
// as a float) through genai -> Bifrost -> Gemini, the path a Vertex-bound /genai request takes.
// Before the fix the tool reached the model with no schema, the constraints were gone, and the
// float topK failed the decode.
func TestGenAISnakeCaseSchemaFieldsSurviveRoundTrip(t *testing.T) {
	body := `{
		"contents": [{"role": "user", "parts": [{"text": "Record ticket ZQ-4471."}]}],
		"tools": [{"function_declarations": [
			{
				"name": "record_ticket",
				"description": "Record a support ticket.",
				"parameters_json_schema": {
					"type": "object",
					"properties": {"zq_ticket_code": {"type": "string", "minLength": 3}},
					"required": ["zq_ticket_code"]
				}
			},
			{
				"name": "tag_items",
				"parameters": {
					"type": "OBJECT",
					"properties": {
						"tags": {"type": "ARRAY", "min_items": 4, "max_items": 6, "items": {"type": "STRING", "min_length": 2}}
					},
					"required": ["tags"]
				}
			}
		]}],
		"generationConfig": {
			"topK": 5.0,
			"responseMimeType": "application/json",
			"responseSchema": {
				"type": "OBJECT",
				"properties": {"colors": {"type": "ARRAY", "min_items": 4, "items": {"type": "STRING"}}},
				"required": ["colors"]
			}
		}
	}`

	var req gemini.GeminiGenerationRequest
	require.NoError(t, sonic.Unmarshal([]byte(body), &req))

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	bifrostReq := req.ToBifrostResponsesRequest(ctx)
	require.NotNil(t, bifrostReq)
	bifrostReq.Model = "gemini-3.7-flash" // tools beside a JSON response format need Gemini 3+

	out, err := gemini.ToGeminiResponsesRequest(ctx, bifrostReq)
	require.NoError(t, err)
	require.Len(t, out.Tools, 1)
	require.Len(t, out.Tools[0].FunctionDeclarations, 2)

	ticket := parseToolParams(t, out.Tools[0].FunctionDeclarations[0])
	assert.Equal(t, []interface{}{"zq_ticket_code"}, ticket["required"], "parameters_json_schema must reach the model")
	assert.Equal(t, float64(3), getSchemaProperty(t, ticket, "zq_ticket_code")["minLength"])

	tags := getSchemaProperty(t, parseToolParams(t, out.Tools[0].FunctionDeclarations[1]), "tags")
	assert.Equal(t, float64(4), tags["minItems"], "min_items must reach the model")
	assert.Equal(t, float64(6), tags["maxItems"], "max_items must reach the model")
	items, ok := tags["items"].(map[string]interface{})
	require.True(t, ok)
	assert.Equal(t, float64(2), items["minLength"], "nested min_length must reach the model")

	require.NotNil(t, out.GenerationConfig.TopK)
	assert.Equal(t, 5, *out.GenerationConfig.TopK)

	raw, err := sonic.Marshal(out.GenerationConfig)
	require.NoError(t, err)
	var cfg map[string]interface{}
	require.NoError(t, json.Unmarshal(raw, &cfg))
	responseSchema, ok := cfg["responseJsonSchema"].(map[string]interface{})
	require.True(t, ok, "response schema must reach the model, got %s", raw)
	assert.Equal(t, float64(4), getSchemaProperty(t, responseSchema, "colors")["minItems"], "responseSchema min_items must reach the model")
}

// parseToolParams parses fd.ParametersJSONSchema (raw JSON Schema passthrough) into a
// map for assertions. All tool conversion paths now use ParametersJSONSchema; fd.Parameters
// is always nil.
func parseToolParams(t *testing.T, fd *gemini.FunctionDeclaration) map[string]interface{} {
	t.Helper()
	require.NotNil(t, fd.ParametersJSONSchema, "ParametersJSONSchema must be set")
	raw, err := json.Marshal(fd.ParametersJSONSchema)
	require.NoError(t, err)
	var m map[string]interface{}
	require.NoError(t, json.Unmarshal(raw, &m))
	return m
}

// getSchemaProperty returns the named property from a schema map's "properties" object.
func getSchemaProperty(t *testing.T, schema map[string]interface{}, key string) map[string]interface{} {
	t.Helper()
	props, ok := schema["properties"].(map[string]interface{})
	require.True(t, ok, "schema must have a properties map")
	prop, ok := props[key].(map[string]interface{})
	require.True(t, ok, "property %q must be an object", key)
	return prop
}

// TestBifrostToGeminiToolConversion tests the conversion of tools from Bifrost to Gemini format
func TestBifrostToGeminiToolConversion(t *testing.T) {
	tests := []struct {
		name     string
		input    *schemas.BifrostChatRequest
		validate func(t *testing.T, result *gemini.GeminiGenerationRequest)
	}{
		{
			name: "ComprehensiveToolWithArrayAndEnum",
			input: &schemas.BifrostChatRequest{
				Model: "gemini-2.0-flash",
				Input: []schemas.ChatMessage{
					{
						Role: schemas.ChatMessageRoleUser,
						Content: &schemas.ChatMessageContent{
							ContentStr: schemas.Ptr("Test comprehensive tool"),
						},
					},
				},
				Params: &schemas.ChatParameters{
					Tools: []schemas.ChatTool{
						{
							Type: schemas.ChatToolTypeFunction,
							Function: &schemas.ChatToolFunction{
								Name:        "search_products",
								Description: schemas.Ptr("Search for products with filters"),
								Parameters: &schemas.ToolFunctionParameters{
									Type: "object",
									Properties: schemas.NewOrderedMapFromPairs(
										schemas.KV("query", map[string]interface{}{
											"type":        "string",
											"description": "Search query",
										}),
										schemas.KV("category", map[string]interface{}{
											"type":        "string",
											"description": "Product category",
											"enum":        []interface{}{"electronics", "books", "clothing"},
										}),
										schemas.KV("tags", map[string]interface{}{
											"type":        "array",
											"description": "Filter tags",
											"items": map[string]interface{}{
												"type":        "string",
												"description": "A tag",
											},
										}),
									),
									Required: []string{"query"},
								},
							},
						},
					},
				},
			},
			validate: func(t *testing.T, result *gemini.GeminiGenerationRequest) {
				require.Len(t, result.Tools, 1)
				fd := result.Tools[0].FunctionDeclarations[0]

				assert.Equal(t, "search_products", fd.Name)
				assert.Equal(t, "Search for products with filters", fd.Description)

				params := parseToolParams(t, fd)
				required := params["required"].([]interface{})
				assert.Contains(t, required, "query")

				queryProp := getSchemaProperty(t, params, "query")
				assert.Equal(t, "string", queryProp["type"])

				categoryProp := getSchemaProperty(t, params, "category")
				assert.Equal(t, "string", categoryProp["type"])
				assert.Equal(t, []interface{}{"electronics", "books", "clothing"}, categoryProp["enum"])

				// Array with items (the critical bug fix)
				tagsProp := getSchemaProperty(t, params, "tags")
				assert.Equal(t, "array", tagsProp["type"])
				items, ok := tagsProp["items"].(map[string]interface{})
				require.True(t, ok, "items field must be present - this was the bug")
				assert.Equal(t, "string", items["type"])
			},
		},
		{
			name: "ComplexNestedStructures",
			input: &schemas.BifrostChatRequest{
				Model: "gemini-2.0-flash",
				Input: []schemas.ChatMessage{
					{
						Role: schemas.ChatMessageRoleUser,
						Content: &schemas.ChatMessageContent{
							ContentStr: schemas.Ptr("Test nested structures"),
						},
					},
				},
				Params: &schemas.ChatParameters{
					Tools: []schemas.ChatTool{
						{
							Type: schemas.ChatToolTypeFunction,
							Function: &schemas.ChatToolFunction{
								Name:        "process_order",
								Description: schemas.Ptr("Process customer order"),
								Parameters: &schemas.ToolFunctionParameters{
									Type: "object",
									Properties: schemas.NewOrderedMapFromPairs(
										schemas.KV("customer", map[string]interface{}{
											"type": "object",
											"properties": map[string]interface{}{
												"name": map[string]interface{}{
													"type": "string",
												},
												"email": map[string]interface{}{
													"type": "string",
												},
											},
											"required": []string{"name", "email"},
										}),
										schemas.KV("items", map[string]interface{}{
											"type": "array",
											"items": map[string]interface{}{
												"type": "object",
												"properties": map[string]interface{}{
													"product_id": map[string]interface{}{
														"type": "string",
													},
													"quantity": map[string]interface{}{
														"type": "integer",
													},
												},
												"required": []string{"product_id", "quantity"},
											},
										}),
									),
									Required: []string{"customer", "items"},
								},
							},
						},
					},
				},
			},
			validate: func(t *testing.T, result *gemini.GeminiGenerationRequest) {
				require.Len(t, result.Tools, 1)
				fd := result.Tools[0].FunctionDeclarations[0]
				params := parseToolParams(t, fd)

				customerProp := getSchemaProperty(t, params, "customer")
				assert.Equal(t, "object", customerProp["type"])
				customerProps := customerProp["properties"].(map[string]interface{})
				assert.Contains(t, customerProps, "name")
				assert.Contains(t, customerProps, "email")
				customerRequired := customerProp["required"].([]interface{})
				assert.Equal(t, []interface{}{"name", "email"}, customerRequired)

				itemsProp := getSchemaProperty(t, params, "items")
				assert.Equal(t, "array", itemsProp["type"])
				itemsItems, ok := itemsProp["items"].(map[string]interface{})
				require.True(t, ok, "array items must be present")
				assert.Equal(t, "object", itemsItems["type"])
				itemsProps := itemsItems["properties"].(map[string]interface{})
				assert.Contains(t, itemsProps, "product_id")
				assert.Contains(t, itemsProps, "quantity")
				itemsRequired := itemsItems["required"].([]interface{})
				assert.Equal(t, []interface{}{"product_id", "quantity"}, itemsRequired)
			},
		},
		{
			// This test reproduces the bug where nested properties inside array items
			// are *OrderedMap (from JSON deserialization) instead of map[string]interface{}.
			// The old code only handled map[string]interface{}, silently dropping properties
			// while keeping required, causing Gemini to reject with "property is not defined".
			name: "NestedOrderedMapPropertiesInArrayItems",
			input: &schemas.BifrostChatRequest{
				Model: "gemini-2.0-flash",
				Input: []schemas.ChatMessage{
					{
						Role: schemas.ChatMessageRoleUser,
						Content: &schemas.ChatMessageContent{
							ContentStr: schemas.Ptr("Test nested OrderedMap properties"),
						},
					},
				},
				Params: &schemas.ChatParameters{
					Tools: []schemas.ChatTool{
						{
							Type: schemas.ChatToolTypeFunction,
							Function: &schemas.ChatToolFunction{
								Name:        "browser_fill_form",
								Description: schemas.Ptr("Fill form fields"),
								Parameters: &schemas.ToolFunctionParameters{
									Type: "object",
									// Use OrderedMap for the nested items.properties to simulate
									// JSON deserialization, which stores nested objects as *OrderedMap
									Properties: schemas.NewOrderedMapFromPairs(
										schemas.KV("fields", map[string]interface{}{
											"type":        "array",
											"description": "Fields to fill in",
											"items": schemas.NewOrderedMapFromPairs(
												schemas.KV("type", "object"),
												schemas.KV("properties", schemas.NewOrderedMapFromPairs(
													schemas.KV("name", map[string]interface{}{
														"type":        "string",
														"description": "Human-readable field name",
													}),
													schemas.KV("ref", map[string]interface{}{
														"type":        "string",
														"description": "Target field reference",
													}),
													schemas.KV("value", map[string]interface{}{
														"type":        "string",
														"description": "Value to fill",
													}),
												)),
												schemas.KV("required", []interface{}{"name", "ref", "value"}),
												schemas.KV("additionalProperties", false),
											),
										}),
									),
									Required: []string{"fields"},
								},
							},
						},
					},
				},
			},
			validate: func(t *testing.T, result *gemini.GeminiGenerationRequest) {
				require.Len(t, result.Tools, 1)
				fd := result.Tools[0].FunctionDeclarations[0]
				assert.Equal(t, "browser_fill_form", fd.Name)
				params := parseToolParams(t, fd)

				fieldsProp := getSchemaProperty(t, params, "fields")
				assert.Equal(t, "array", fieldsProp["type"])
				fieldsItems, ok := fieldsProp["items"].(map[string]interface{})
				require.True(t, ok, "array items must be present")
				assert.Equal(t, "object", fieldsItems["type"])

				// Nested properties inside items must be preserved even when they
				// come as *OrderedMap from JSON deserialization.
				nestedProps, ok := fieldsItems["properties"].(map[string]interface{})
				require.True(t, ok, "nested properties must not be nil - this was the bug")
				assert.Contains(t, nestedProps, "name")
				assert.Contains(t, nestedProps, "ref")
				assert.Contains(t, nestedProps, "value")
				fieldsRequired := fieldsItems["required"].([]interface{})
				assert.Equal(t, []interface{}{"name", "ref", "value"}, fieldsRequired)
			},
		},
		{
			name: "EmptyItemsObject",
			input: &schemas.BifrostChatRequest{
				Model: "gemini-2.0-flash",
				Input: []schemas.ChatMessage{
					{
						Role: schemas.ChatMessageRoleUser,
						Content: &schemas.ChatMessageContent{
							ContentStr: schemas.Ptr("Edge case test"),
						},
					},
				},
				Params: &schemas.ChatParameters{
					Tools: []schemas.ChatTool{
						{
							Type: schemas.ChatToolTypeFunction,
							Function: &schemas.ChatToolFunction{
								Name: "test_tool",
								Parameters: &schemas.ToolFunctionParameters{
									Type: "object",
									Properties: schemas.NewOrderedMapFromPairs(
										schemas.KV("data", map[string]interface{}{
											"type":  "array",
											"items": map[string]interface{}{}, // Empty items object
										}),
									),
								},
							},
						},
					},
				},
			},
			validate: func(t *testing.T, result *gemini.GeminiGenerationRequest) {
				fd := result.Tools[0].FunctionDeclarations[0]
				params := parseToolParams(t, fd)
				dataProp := getSchemaProperty(t, params, "data")
				assert.Contains(t, dataProp, "items", "empty items object should still be present")
			},
		},
		{
			name: "ToolWithValidationConstraints",
			input: &schemas.BifrostChatRequest{
				Model: "gemini-2.0-flash",
				Input: []schemas.ChatMessage{
					{
						Role: schemas.ChatMessageRoleUser,
						Content: &schemas.ChatMessageContent{
							ContentStr: schemas.Ptr("Test validation constraints"),
						},
					},
				},
				Params: &schemas.ChatParameters{
					Tools: []schemas.ChatTool{
						{
							Type: schemas.ChatToolTypeFunction,
							Function: &schemas.ChatToolFunction{
								Name:        "validate_input",
								Description: schemas.Ptr("Validate input with constraints"),
								Parameters: &schemas.ToolFunctionParameters{
									Type: "object",
									Properties: schemas.NewOrderedMapFromPairs(
										schemas.KV("username", map[string]interface{}{
											"type":        "string",
											"description": "Username with length constraints",
											"minLength":   float64(3),
											"maxLength":   float64(20),
											"pattern":     "^[a-zA-Z0-9_]+$",
										}),
										schemas.KV("age", map[string]interface{}{
											"type":    "integer",
											"minimum": float64(0),
											"maximum": float64(150),
										}),
										schemas.KV("tags", map[string]interface{}{
											"type":     "array",
											"minItems": float64(1),
											"maxItems": float64(5),
											"items": map[string]interface{}{
												"type": "string",
											},
										}),
									),
									Required: []string{"username"},
								},
							},
						},
					},
				},
			},
			validate: func(t *testing.T, result *gemini.GeminiGenerationRequest) {
				require.Len(t, result.Tools, 1)
				fd := result.Tools[0].FunctionDeclarations[0]
				params := parseToolParams(t, fd)

				usernameProp := getSchemaProperty(t, params, "username")
				assert.Equal(t, "string", usernameProp["type"])
				assert.Equal(t, float64(3), usernameProp["minLength"])
				assert.Equal(t, float64(20), usernameProp["maxLength"])
				assert.Equal(t, "^[a-zA-Z0-9_]+$", usernameProp["pattern"])

				ageProp := getSchemaProperty(t, params, "age")
				assert.Equal(t, "integer", ageProp["type"])
				assert.Equal(t, float64(0), ageProp["minimum"])
				assert.Equal(t, float64(150), ageProp["maximum"])

				tagsProp := getSchemaProperty(t, params, "tags")
				assert.Equal(t, "array", tagsProp["type"])
				assert.Equal(t, float64(1), tagsProp["minItems"])
				assert.Equal(t, float64(5), tagsProp["maxItems"])
			},
		},
		{
			name: "ToolWithAnyOfUnionTypes",
			input: &schemas.BifrostChatRequest{
				Model: "gemini-2.0-flash",
				Input: []schemas.ChatMessage{
					{
						Role: schemas.ChatMessageRoleUser,
						Content: &schemas.ChatMessageContent{
							ContentStr: schemas.Ptr("Test anyOf union types"),
						},
					},
				},
				Params: &schemas.ChatParameters{
					Tools: []schemas.ChatTool{
						{
							Type: schemas.ChatToolTypeFunction,
							Function: &schemas.ChatToolFunction{
								Name:        "process_id",
								Description: schemas.Ptr("Process ID that can be string or number"),
								Parameters: &schemas.ToolFunctionParameters{
									Type: "object",
									Properties: schemas.NewOrderedMapFromPairs(
										schemas.KV("id", map[string]interface{}{
											"anyOf": []interface{}{
												map[string]interface{}{"type": "string"},
												map[string]interface{}{"type": "integer"},
											},
											"description": "ID that can be string or integer",
										}),
									),
									Required: []string{"id"},
								},
							},
						},
					},
				},
			},
			validate: func(t *testing.T, result *gemini.GeminiGenerationRequest) {
				require.Len(t, result.Tools, 1)
				fd := result.Tools[0].FunctionDeclarations[0]
				params := parseToolParams(t, fd)

				idProp := getSchemaProperty(t, params, "id")
				anyOf, ok := idProp["anyOf"].([]interface{})
				require.True(t, ok, "anyOf should be set")
				require.Len(t, anyOf, 2, "anyOf should have 2 options")
				assert.Equal(t, "string", anyOf[0].(map[string]interface{})["type"])
				assert.Equal(t, "integer", anyOf[1].(map[string]interface{})["type"])
				// With passthrough, sibling fields alongside anyOf are preserved
				assert.Equal(t, "ID that can be string or integer", idProp["description"])
			},
		},
		{
			name: "ToolWithTopLevelItems",
			input: &schemas.BifrostChatRequest{
				Model: "gemini-2.0-flash",
				Input: []schemas.ChatMessage{
					{
						Role: schemas.ChatMessageRoleUser,
						Content: &schemas.ChatMessageContent{
							ContentStr: schemas.Ptr("Test top-level items field"),
						},
					},
				},
				Params: &schemas.ChatParameters{
					Tools: []schemas.ChatTool{
						{
							Type: schemas.ChatToolTypeFunction,
							Function: &schemas.ChatToolFunction{
								Name:        "process_list",
								Description: schemas.Ptr("Process a list of items"),
								Parameters: &schemas.ToolFunctionParameters{
									Type: "array",
									Items: schemas.NewOrderedMapFromPairs(
										schemas.KV("type", "string"),
										schemas.KV("description", "Item in the list"),
									),
									MinItems: schemas.Ptr(int64(1)),
									MaxItems: schemas.Ptr(int64(10)),
								},
							},
						},
					},
				},
			},
			validate: func(t *testing.T, result *gemini.GeminiGenerationRequest) {
				require.Len(t, result.Tools, 1)
				fd := result.Tools[0].FunctionDeclarations[0]
				params := parseToolParams(t, fd)

				assert.Equal(t, "array", params["type"])
				items, ok := params["items"].(map[string]interface{})
				require.True(t, ok, "items should be set on top-level array")
				assert.Equal(t, "string", items["type"])
				assert.Equal(t, float64(1), params["minItems"])
				assert.Equal(t, float64(10), params["maxItems"])
			},
		},
		{
			name: "ToolWithMiscFields",
			input: &schemas.BifrostChatRequest{
				Model: "gemini-2.0-flash",
				Input: []schemas.ChatMessage{
					{
						Role: schemas.ChatMessageRoleUser,
						Content: &schemas.ChatMessageContent{
							ContentStr: schemas.Ptr("Test misc fields"),
						},
					},
				},
				Params: &schemas.ChatParameters{
					Tools: []schemas.ChatTool{
						{
							Type: schemas.ChatToolTypeFunction,
							Function: &schemas.ChatToolFunction{
								Name:        "config_tool",
								Description: schemas.Ptr("Tool with misc schema fields"),
								Parameters: &schemas.ToolFunctionParameters{
									Type:  "object",
									Title: schemas.Ptr("ConfigParameters"),
									Properties: schemas.NewOrderedMapFromPairs(
										schemas.KV("enabled", map[string]interface{}{
											"type":     "boolean",
											"default":  true,
											"nullable": true,
											"title":    "Enabled Flag",
										}),
										schemas.KV("format_type", map[string]interface{}{
											"type":   "string",
											"format": "email",
										}),
									),
								},
							},
						},
					},
				},
			},
			validate: func(t *testing.T, result *gemini.GeminiGenerationRequest) {
				require.Len(t, result.Tools, 1)
				fd := result.Tools[0].FunctionDeclarations[0]
				params := parseToolParams(t, fd)

				assert.Equal(t, "ConfigParameters", params["title"])

				enabledProp := getSchemaProperty(t, params, "enabled")
				assert.Equal(t, true, enabledProp["default"])
				assert.Equal(t, true, enabledProp["nullable"])
				assert.Equal(t, "Enabled Flag", enabledProp["title"])

				formatTypeProp := getSchemaProperty(t, params, "format_type")
				assert.Equal(t, "email", formatTypeProp["format"])
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := gemini.ToGeminiChatCompletionRequest(nil, tt.input)
			require.NoError(t, err)
			require.NotNil(t, result, "Conversion should not return nil")
			tt.validate(t, result)
		})
	}
}

func TestBifrostToGeminiToolConversion_PropertyOrdering(t *testing.T) {
	input := &schemas.BifrostChatRequest{
		Model: "gemini-2.0-flash",
		Input: []schemas.ChatMessage{{
			Role:    schemas.ChatMessageRoleUser,
			Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("test")},
		}},
		Params: &schemas.ChatParameters{
			Tools: []schemas.ChatTool{{
				Type: schemas.ChatToolTypeFunction,
				Function: &schemas.ChatToolFunction{
					Name:        "AnswerResponseModel",
					Description: schemas.Ptr("Extract answer"),
					Parameters: &schemas.ToolFunctionParameters{
						Type: "object",
						Properties: schemas.NewOrderedMapFromPairs(
							schemas.KV("chain_of_thought", map[string]interface{}{"type": "string", "description": "Reasoning"}),
							schemas.KV("answer", map[string]interface{}{"type": "string", "description": "The answer"}),
							schemas.KV("citations", map[string]interface{}{"type": "array"}),
						),
						Required: []string{"chain_of_thought", "answer"},
					},
				},
			}},
		},
	}

	result, err := gemini.ToGeminiChatCompletionRequest(nil, input)
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Len(t, result.Tools, 1)
	fd := result.Tools[0].FunctionDeclarations[0]

	// With ParametersJSONSchema passthrough, propertyOrdering is not emitted as a
	// separate field. Property order is preserved by the OrderedMap key order in the
	// serialized JSON.
	params := parseToolParams(t, fd)
	props, ok := params["properties"].(map[string]interface{})
	require.True(t, ok, "parameters must have properties")
	assert.Len(t, props, 3)
	assert.Contains(t, props, "chain_of_thought")
	assert.Contains(t, props, "answer")
	assert.Contains(t, props, "citations")
}

func TestBifrostToGeminiToolConversion_NestedPropertyOrdering(t *testing.T) {
	input := &schemas.BifrostChatRequest{
		Model: "gemini-2.0-flash",
		Input: []schemas.ChatMessage{{
			Role:    schemas.ChatMessageRoleUser,
			Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("test")},
		}},
		Params: &schemas.ChatParameters{
			Tools: []schemas.ChatTool{{
				Type: schemas.ChatToolTypeFunction,
				Function: &schemas.ChatToolFunction{
					Name: "nested_tool",
					Parameters: &schemas.ToolFunctionParameters{
						Type: "object",
						Properties: schemas.NewOrderedMapFromPairs(
							schemas.KV("output", schemas.NewOrderedMapFromPairs(
								schemas.KV("type", "object"),
								schemas.KV("properties", schemas.NewOrderedMapFromPairs(
									schemas.KV("verdict", schemas.NewOrderedMapFromPairs(schemas.KV("type", "string"))),
									schemas.KV("score", schemas.NewOrderedMapFromPairs(schemas.KV("type", "number"))),
									schemas.KV("explanation", schemas.NewOrderedMapFromPairs(schemas.KV("type", "string"))),
								)),
							)),
							schemas.KV("reasoning", map[string]interface{}{"type": "string"}),
						),
					},
				},
			}},
		},
	}

	result, err := gemini.ToGeminiChatCompletionRequest(nil, input)
	require.NoError(t, err)
	require.NotNil(t, result)
	require.Len(t, result.Tools, 1)
	fd := result.Tools[0].FunctionDeclarations[0]

	// With ParametersJSONSchema passthrough, propertyOrdering is not emitted as a
	// separate field. Verify all top-level and nested properties are present.
	params := parseToolParams(t, fd)
	props, ok := params["properties"].(map[string]interface{})
	require.True(t, ok)
	assert.Contains(t, props, "output")
	assert.Contains(t, props, "reasoning")

	outputProp, ok := props["output"].(map[string]interface{})
	require.True(t, ok)
	nestedProps, ok := outputProp["properties"].(map[string]interface{})
	require.True(t, ok, "nested properties must be present")
	assert.Contains(t, nestedProps, "verdict")
	assert.Contains(t, nestedProps, "score")
	assert.Contains(t, nestedProps, "explanation")
}

// TestStructuredOutputConversion tests that response_format with json_schema is properly converted to Gemini's responseJsonSchema
func TestStructuredOutputConversion(t *testing.T) {
	tests := []struct {
		name     string
		input    *schemas.BifrostChatRequest
		validate func(t *testing.T, result *gemini.GeminiGenerationRequest)
	}{
		{
			name: "JSONSchemaWithUnionTypes_ConvertedToAnyOf",
			input: &schemas.BifrostChatRequest{
				Model: "gemini-2.5-pro",
				Input: []schemas.ChatMessage{
					{
						Role: schemas.ChatMessageRoleUser,
						Content: &schemas.ChatMessageContent{
							ContentStr: schemas.Ptr("Extract information: User ID is 12345, Status is \"active\""),
						},
					},
				},
				Params: &schemas.ChatParameters{
					ResponseFormat: schemas.Ptr[interface{}](map[string]interface{}{
						"type": "json_schema",
						"json_schema": map[string]interface{}{
							"name": "UserInfo",
							"schema": map[string]interface{}{
								"type": "object",
								"properties": map[string]interface{}{
									"user_id": map[string]interface{}{
										"type":        []interface{}{"string", "integer"},
										"description": "User ID as string or integer",
									},
									"status": map[string]interface{}{
										"type": "string",
										"enum": []interface{}{"active", "inactive"},
									},
								},
								"required":             []interface{}{"user_id", "status"},
								"additionalProperties": false,
							},
						},
					}),
				},
			},
			validate: func(t *testing.T, result *gemini.GeminiGenerationRequest) {
				// Verify ResponseMIMEType is set
				assert.Equal(t, "application/json", result.GenerationConfig.ResponseMIMEType, "responseMimeType should be application/json")

				// Verify ResponseJSONSchema is set
				assert.NotNil(t, result.GenerationConfig.ResponseJSONSchema, "responseJsonSchema should be set")

				// Validate the schema structure
				schemaMap, ok := result.GenerationConfig.ResponseJSONSchema.(map[string]interface{})
				require.True(t, ok, "ResponseJSONSchema should be a map")

				// Check properties
				properties, ok := schemaMap["properties"].(map[string]interface{})
				require.True(t, ok, "properties should be a map")

				// Validate user_id property - should be converted to anyOf
				userID, ok := properties["user_id"].(map[string]interface{})
				require.True(t, ok, "user_id should exist in properties")

				// user_id should have anyOf instead of type array
				anyOf, hasAnyOf := userID["anyOf"]
				assert.True(t, hasAnyOf, "user_id should have anyOf for union types")

				anyOfSlice, ok := anyOf.([]interface{})
				require.True(t, ok, "anyOf should be a slice")
				require.Len(t, anyOfSlice, 2, "anyOf should have 2 branches for string and integer")

				// Verify the anyOf branches
				stringBranch, ok := asPlainMap(t, anyOfSlice[0])
				require.True(t, ok, "anyOf branch should be a map")
				assert.Equal(t, "string", stringBranch["type"])

				integerBranch, ok := asPlainMap(t, anyOfSlice[1])
				require.True(t, ok, "anyOf branch should be a map")
				assert.Equal(t, "integer", integerBranch["type"])

				// Validate status property - should remain unchanged
				status, ok := properties["status"].(map[string]interface{})
				require.True(t, ok, "status should exist in properties")
				assert.Equal(t, "string", status["type"])
				enum := status["enum"].([]interface{})
				assert.Len(t, enum, 2)
			},
		},
		{
			name: "JSONSchemaWithNullableType_KeptAsArray",
			input: &schemas.BifrostChatRequest{
				Model: "gemini-2.5-pro",
				Input: []schemas.ChatMessage{
					{
						Role: schemas.ChatMessageRoleUser,
						Content: &schemas.ChatMessageContent{
							ContentStr: schemas.Ptr("Extract nullable field"),
						},
					},
				},
				Params: &schemas.ChatParameters{
					ResponseFormat: schemas.Ptr[interface{}](map[string]interface{}{
						"type": "json_schema",
						"json_schema": map[string]interface{}{
							"name": "NullableData",
							"schema": map[string]interface{}{
								"type": "object",
								"properties": map[string]interface{}{
									"name": map[string]interface{}{
										"type": []interface{}{"string", "null"},
									},
								},
							},
						},
					}),
				},
			},
			validate: func(t *testing.T, result *gemini.GeminiGenerationRequest) {
				schemaMap, ok := asPlainMap(t, result.GenerationConfig.ResponseJSONSchema)
				require.True(t, ok, "ResponseJSONSchema should be a map")
				properties, ok := asPlainMap(t, schemaMap["properties"])
				require.True(t, ok, "properties should be a map")
				name, ok := asPlainMap(t, properties["name"])
				require.True(t, ok, "name should be a map")

				// Nullable types should be kept as array (Gemini supports this)
				typeVal := name["type"]
				typeSlice, ok := typeVal.([]interface{})
				require.True(t, ok, "type should remain as array for nullable types")
				require.Len(t, typeSlice, 2)
				assert.Contains(t, typeSlice, "string")
				assert.Contains(t, typeSlice, "null")
			},
		},
		{
			name: "JSONSchemaComplex",
			input: &schemas.BifrostChatRequest{
				Model: "gemini-2.5-pro",
				Input: []schemas.ChatMessage{
					{
						Role: schemas.ChatMessageRoleUser,
						Content: &schemas.ChatMessageContent{
							ContentStr: schemas.Ptr("Extract nested data"),
						},
					},
				},
				Params: &schemas.ChatParameters{
					ResponseFormat: schemas.Ptr[interface{}](map[string]interface{}{
						"type": "json_schema",
						"json_schema": map[string]interface{}{
							"name": "ComplexData",
							"schema": map[string]interface{}{
								"type": "object",
								"properties": map[string]interface{}{
									"items": map[string]interface{}{
										"type": "array",
										"items": map[string]interface{}{
											"type": "object",
											"properties": map[string]interface{}{
												"id": map[string]interface{}{
													"type": "integer",
												},
												"name": map[string]interface{}{
													"type": "string",
												},
											},
											"required": []interface{}{"id", "name"},
										},
									},
								},
								"required": []interface{}{"items"},
							},
						},
					}),
				},
			},
			validate: func(t *testing.T, result *gemini.GeminiGenerationRequest) {
				assert.Equal(t, "application/json", result.GenerationConfig.ResponseMIMEType)
				assert.NotNil(t, result.GenerationConfig.ResponseJSONSchema)

				schemaMap, ok := asPlainMap(t, result.GenerationConfig.ResponseJSONSchema)
				require.True(t, ok, "ResponseJSONSchema should be a schema object")
				properties, ok := asPlainMap(t, schemaMap["properties"])
				require.True(t, ok, "properties should be a schema object")
				items, ok := asPlainMap(t, properties["items"])
				require.True(t, ok, "items should be a schema object")

				// Validate array items
				assert.Equal(t, "array", items["type"])
				itemsSchema, ok := asPlainMap(t, items["items"])
				require.True(t, ok, "items.items should be a schema object")
				assert.Equal(t, "object", itemsSchema["type"])

				// Validate nested properties
				nestedProps, ok := asPlainMap(t, itemsSchema["properties"])
				require.True(t, ok, "nested properties should be a schema object")
				assert.Contains(t, nestedProps, "id")
				assert.Contains(t, nestedProps, "name")
			},
		},
		{
			name: "JSONObjectFormat",
			input: &schemas.BifrostChatRequest{
				Model: "gemini-2.5-pro",
				Input: []schemas.ChatMessage{
					{
						Role: schemas.ChatMessageRoleUser,
						Content: &schemas.ChatMessageContent{
							ContentStr: schemas.Ptr("Return JSON"),
						},
					},
				},
				Params: &schemas.ChatParameters{
					ResponseFormat: schemas.Ptr[interface{}](map[string]interface{}{
						"type": "json_object",
					}),
				},
			},
			validate: func(t *testing.T, result *gemini.GeminiGenerationRequest) {
				// json_object should only set ResponseMIMEType without schema
				assert.Equal(t, "application/json", result.GenerationConfig.ResponseMIMEType)
				assert.Nil(t, result.GenerationConfig.ResponseJSONSchema)
				assert.Nil(t, result.GenerationConfig.ResponseSchema)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := gemini.ToGeminiChatCompletionRequest(nil, tt.input)
			require.NoError(t, err)
			require.NotNil(t, result, "Conversion should not return nil")
			tt.validate(t, result)
		})
	}
}

// TestStructuredOutputWithToolsConflict verifies that responseMimeType
// "application/json" is dropped for Gemini 2.5 and earlier when tools are present
// (those models reject that pairing), while responseJsonSchema is still
// forwarded. Gemini 3.x keeps both since it supports the combination.
func TestStructuredOutputWithToolsConflict(t *testing.T) {
	makeTool := func() []schemas.ChatTool {
		return []schemas.ChatTool{
			{
				Type: schemas.ChatToolTypeFunction,
				Function: &schemas.ChatToolFunction{
					Name:        "get_weather",
					Description: schemas.Ptr("Get the weather for a city"),
					Parameters: &schemas.ToolFunctionParameters{
						Type: "object",
						Properties: schemas.NewOrderedMapFromPairs(
							schemas.KV("city", map[string]interface{}{
								"type": "string",
							}),
						),
						Required: []string{"city"},
					},
				},
			},
		}
	}
	jsonObjectFormat := func() *interface{} {
		return schemas.Ptr[interface{}](map[string]interface{}{
			"type": "json_object",
		})
	}
	jsonSchemaFormat := func() *interface{} {
		return schemas.Ptr[interface{}](map[string]interface{}{
			"type": "json_schema",
			"json_schema": map[string]interface{}{
				"name": "Result",
				"schema": map[string]interface{}{
					"type": "object",
					"properties": map[string]interface{}{
						"answer": map[string]interface{}{"type": "string"},
					},
				},
			},
		})
	}
	userMsg := []schemas.ChatMessage{
		{
			Role: schemas.ChatMessageRoleUser,
			Content: &schemas.ChatMessageContent{
				ContentStr: schemas.Ptr("What's the weather?"),
			},
		},
	}

	tests := []struct {
		name     string
		input    *schemas.BifrostChatRequest
		validate func(t *testing.T, result *gemini.GeminiGenerationRequest)
	}{
		{
			name: "Gemini2.5_ToolsWithJSONObject_DropsResponseMimeType",
			input: &schemas.BifrostChatRequest{
				Model: "gemini-2.5-flash",
				Input: userMsg,
				Params: &schemas.ChatParameters{
					Tools:          makeTool(),
					ResponseFormat: jsonObjectFormat(),
				},
			},
			validate: func(t *testing.T, result *gemini.GeminiGenerationRequest) {
				assert.Empty(t, result.GenerationConfig.ResponseMIMEType, "responseMimeType should be dropped for Gemini 2.5 when tools are present")
				// json_object carries no schema, so there is nothing to forward.
				assert.Nil(t, result.GenerationConfig.ResponseJSONSchema)
				assert.NotEmpty(t, result.Tools, "tools should be retained")
			},
		},
		{
			name: "Gemini2.5_ToolsWithJSONSchema_DropsResponseMimeType",
			input: &schemas.BifrostChatRequest{
				Model: "gemini-2.5-flash",
				Input: userMsg,
				Params: &schemas.ChatParameters{
					Tools:          makeTool(),
					ResponseFormat: jsonSchemaFormat(),
				},
			},
			validate: func(t *testing.T, result *gemini.GeminiGenerationRequest) {
				assert.Empty(t, result.GenerationConfig.ResponseMIMEType, "responseMimeType should be dropped for Gemini 2.5 when tools are present")
				assert.Nil(t, result.GenerationConfig.ResponseJSONSchema, "responseJsonSchema should also be dropped for Gemini 2.5 when tools are present")
				assert.NotEmpty(t, result.Tools, "tools should be retained")
			},
		},
		{
			name: "Gemini3_ToolsWithJSONSchema_KeepsResponseFormat",
			input: &schemas.BifrostChatRequest{
				Model: "gemini-3.5-flash",
				Input: userMsg,
				Params: &schemas.ChatParameters{
					Tools:          makeTool(),
					ResponseFormat: jsonSchemaFormat(),
				},
			},
			validate: func(t *testing.T, result *gemini.GeminiGenerationRequest) {
				assert.Equal(t, "application/json", result.GenerationConfig.ResponseMIMEType, "Gemini 3.x supports tools + structured output")
				assert.NotNil(t, result.GenerationConfig.ResponseJSONSchema)
				assert.NotEmpty(t, result.Tools)
			},
		},
		{
			name: "Gemini2.5_JSONSchemaWithoutTools_KeepsResponseFormat",
			input: &schemas.BifrostChatRequest{
				Model: "gemini-2.5-flash",
				Input: userMsg,
				Params: &schemas.ChatParameters{
					ResponseFormat: jsonSchemaFormat(),
				},
			},
			validate: func(t *testing.T, result *gemini.GeminiGenerationRequest) {
				assert.Equal(t, "application/json", result.GenerationConfig.ResponseMIMEType, "structured output is fine when no tools are present")
				assert.NotNil(t, result.GenerationConfig.ResponseJSONSchema)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := gemini.ToGeminiChatCompletionRequest(nil, tt.input)
			require.NoError(t, err)
			require.NotNil(t, result, "Conversion should not return nil")
			tt.validate(t, result)
		})
	}
}

// TestResponsesStructuredOutputWithToolsConflict is the Responses-path twin of
// TestStructuredOutputWithToolsConflict: /v1/responses (and the /genai and Vertex
// routes that reuse ToGeminiResponsesRequest) must not send responseMimeType
// "application/json" next to function tools to a pre-Gemini-3 model, which Google
// rejects with "Function calling with a response mime type: 'application/json' is
// unsupported".
func TestResponsesStructuredOutputWithToolsConflict(t *testing.T) {
	functionTool := func() []schemas.ResponsesTool {
		return []schemas.ResponsesTool{{
			Type: schemas.ResponsesToolTypeFunction,
			Name: schemas.Ptr("get_weather"),
			ResponsesToolFunction: &schemas.ResponsesToolFunction{
				Parameters: &schemas.ToolFunctionParameters{Type: "object"},
			},
		}}
	}
	jsonSchemaText := func() *schemas.ResponsesTextConfig {
		return &schemas.ResponsesTextConfig{
			Format: &schemas.ResponsesTextConfigFormat{
				Type: "json_schema",
				JSONSchema: &schemas.ResponsesTextConfigFormatJSONSchema{
					Name:       schemas.Ptr("Result"),
					Type:       schemas.Ptr("object"),
					Properties: schemas.NewOrderedMapFromPairs(schemas.KV("answer", map[string]interface{}{"type": "string"})),
				},
			},
		}
	}
	jsonObjectText := func() *schemas.ResponsesTextConfig {
		return &schemas.ResponsesTextConfig{Format: &schemas.ResponsesTextConfigFormat{Type: "json_object"}}
	}
	input := []schemas.ResponsesMessage{{
		Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
		Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("What's the weather?")},
	}}

	tests := []struct {
		name         string
		model        string
		tools        []schemas.ResponsesTool
		text         *schemas.ResponsesTextConfig
		wantMIMEType string
		wantSchema   bool
	}{
		{name: "Gemini2.5_ToolsWithJSONSchema_DropsResponseMimeType", model: "gemini-2.5-flash", tools: functionTool(), text: jsonSchemaText()},
		{name: "Gemini2.5_ToolsWithJSONObject_DropsResponseMimeType", model: "gemini-2.5-flash", tools: functionTool(), text: jsonObjectText()},
		{name: "Gemini3_ToolsWithJSONSchema_KeepsResponseFormat", model: "gemini-3.5-flash", tools: functionTool(), text: jsonSchemaText(), wantMIMEType: "application/json", wantSchema: true},
		{name: "Gemini2.5_JSONSchemaWithoutTools_KeepsResponseFormat", model: "gemini-2.5-flash", text: jsonSchemaText(), wantMIMEType: "application/json", wantSchema: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := gemini.ToGeminiResponsesRequest(nil, &schemas.BifrostResponsesRequest{
				Provider: schemas.Gemini,
				Model:    tt.model,
				Input:    input,
				Params:   &schemas.ResponsesParameters{Tools: tt.tools, Text: tt.text},
			})
			require.NoError(t, err)
			require.NotNil(t, result)
			assert.Equal(t, tt.wantMIMEType, result.GenerationConfig.ResponseMIMEType)
			if tt.wantSchema {
				assert.NotNil(t, result.GenerationConfig.ResponseJSONSchema)
			} else {
				assert.Nil(t, result.GenerationConfig.ResponseJSONSchema)
			}
			if len(tt.tools) > 0 {
				assert.NotEmpty(t, result.Tools, "function tools must be retained")
			}
		})
	}
}

// TestResponsesStructuredOutputConversion tests that Responses API text config with union types is properly handled

// asPlainMap normalizes schema objects that may be either plain maps or
// order-preserving OrderedMaps (schema fields preserve client key order).
func asPlainMap(t *testing.T, v interface{}) (map[string]interface{}, bool) {
	t.Helper()
	switch m := v.(type) {
	case map[string]interface{}:
		return m, true
	case *schemas.OrderedMap:
		if m == nil {
			return nil, false
		}
		return m.ToMap(), true
	case schemas.OrderedMap:
		return m.ToMap(), true
	case json.RawMessage:
		// A schema Gemini needs no rewrites on is forwarded as the client's own
		// raw bytes, so decode it here to inspect it.
		var decoded map[string]interface{}
		if err := schemas.Unmarshal(m, &decoded); err != nil {
			return nil, false
		}
		return decoded, true
	}
	return nil, false
}

func TestResponsesStructuredOutputConversion(t *testing.T) {
	tests := []struct {
		name     string
		input    *schemas.BifrostResponsesRequest
		validate func(t *testing.T, result *gemini.GeminiGenerationRequest)
	}{
		{
			name: "ResponsesAPI_UnionTypes_ConvertedToAnyOf",
			input: &schemas.BifrostResponsesRequest{
				Provider: schemas.Gemini,
				Model:    "gemini-2.5-pro",
				Input: []schemas.ResponsesMessage{
					{
						Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
						Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage),
						Content: &schemas.ResponsesMessageContent{
							ContentStr: schemas.Ptr("Extract info with union types"),
						},
					},
				},
				Params: &schemas.ResponsesParameters{
					Text: &schemas.ResponsesTextConfig{
						Format: &schemas.ResponsesTextConfigFormat{
							Type: "json_schema",
							Name: schemas.Ptr("UserInfo"),
							JSONSchema: &schemas.ResponsesTextConfigFormatJSONSchema{
								Type: schemas.Ptr("object"),
								Properties: schemas.OrderedMapFromMap(map[string]interface{}{
									"user_id": map[string]interface{}{
										"type":        []interface{}{"string", "integer"},
										"description": "User ID as string or integer",
									},
									"status": map[string]interface{}{
										"type": "string",
										"enum": []interface{}{"active", "inactive"},
									},
								}),
								Required: []string{"user_id", "status"},
								AdditionalProperties: &schemas.AdditionalPropertiesStruct{
									AdditionalPropertiesBool: schemas.Ptr(false),
								},
							},
						},
					},
				},
			},
			validate: func(t *testing.T, result *gemini.GeminiGenerationRequest) {
				// Verify ResponseMIMEType is set
				assert.Equal(t, "application/json", result.GenerationConfig.ResponseMIMEType)
				assert.NotNil(t, result.GenerationConfig.ResponseJSONSchema)

				// Validate the schema structure
				schemaMap, ok := asPlainMap(t, result.GenerationConfig.ResponseJSONSchema)
				require.True(t, ok, "ResponseJSONSchema should be a map")

				properties, ok := asPlainMap(t, schemaMap["properties"])
				require.True(t, ok, "properties should be a map")

				// Validate user_id property - should be converted to anyOf
				userID, ok := asPlainMap(t, properties["user_id"])
				require.True(t, ok, "user_id should exist in properties")

				// user_id should have anyOf instead of type array
				anyOf, hasAnyOf := userID["anyOf"]
				assert.True(t, hasAnyOf, "user_id should have anyOf for union types in Responses API")

				anyOfSlice, ok := anyOf.([]interface{})
				require.True(t, ok, "anyOf should be a slice")
				require.Len(t, anyOfSlice, 2, "anyOf should have 2 branches for string and integer")

				// Verify the anyOf branches
				stringBranch, ok := asPlainMap(t, anyOfSlice[0])
				require.True(t, ok, "anyOf branch should be a map")
				assert.Equal(t, "string", stringBranch["type"])

				integerBranch, ok := asPlainMap(t, anyOfSlice[1])
				require.True(t, ok, "anyOf branch should be a map")
				assert.Equal(t, "integer", integerBranch["type"])
			},
		},
		{
			name: "ResponsesAPI_NullableType_KeptAsArray",
			input: &schemas.BifrostResponsesRequest{
				Provider: schemas.Gemini,
				Model:    "gemini-2.5-pro",
				Input: []schemas.ResponsesMessage{
					{
						Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
						Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage),
						Content: &schemas.ResponsesMessageContent{
							ContentStr: schemas.Ptr("Extract nullable field"),
						},
					},
				},
				Params: &schemas.ResponsesParameters{
					Text: &schemas.ResponsesTextConfig{
						Format: &schemas.ResponsesTextConfigFormat{
							Type: "json_schema",
							Name: schemas.Ptr("NullableData"),
							JSONSchema: &schemas.ResponsesTextConfigFormatJSONSchema{
								Type: schemas.Ptr("object"),
								Properties: schemas.OrderedMapFromMap(map[string]interface{}{
									"name": map[string]interface{}{
										"type": []interface{}{"string", "null"},
									},
								}),
							},
						},
					},
				},
			},
			validate: func(t *testing.T, result *gemini.GeminiGenerationRequest) {
				schemaMap, ok := asPlainMap(t, result.GenerationConfig.ResponseJSONSchema)
				require.True(t, ok, "ResponseJSONSchema should be a map")
				properties, ok := asPlainMap(t, schemaMap["properties"])
				require.True(t, ok, "properties should be a map")
				name, ok := asPlainMap(t, properties["name"])
				require.True(t, ok, "name should be a map")

				// Nullable types should be kept as array (Gemini supports this)
				typeVal := name["type"]
				typeSlice, ok := typeVal.([]interface{})
				require.True(t, ok, "type should remain as array for nullable types in Responses API")
				require.Len(t, typeSlice, 2)
				assert.Contains(t, typeSlice, "string")
				assert.Contains(t, typeSlice, "null")
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := gemini.ToGeminiResponsesRequest(nil, tt.input)
			require.NoError(t, err)
			require.NotNil(t, result, "Responses API conversion should not return nil")
			tt.validate(t, result)
		})
	}
}

func TestServiceTierMappingChat(t *testing.T) {
	tests := []struct {
		name           string
		inputTier      *schemas.BifrostServiceTier
		expectedGemini gemini.ServiceTier
	}{
		{
			name:           "flex maps to flex",
			inputTier:      schemas.Ptr(schemas.BifrostServiceTierFlex),
			expectedGemini: gemini.ServiceTierFlex,
		},
		{
			name:           "priority maps to priority",
			inputTier:      schemas.Ptr(schemas.BifrostServiceTierPriority),
			expectedGemini: gemini.ServiceTierPriority,
		},
		{
			name:           "default maps to standard",
			inputTier:      schemas.Ptr(schemas.BifrostServiceTierDefault),
			expectedGemini: gemini.ServiceTierStandard,
		},
		{
			name:           "auto maps to unspecified",
			inputTier:      schemas.Ptr(schemas.BifrostServiceTierAuto),
			expectedGemini: gemini.ServiceTierUnspecified,
		},
		{
			name:           "nil leaves service tier unset",
			inputTier:      nil,
			expectedGemini: gemini.ServiceTier(""),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := &schemas.BifrostChatRequest{
				Model: "gemini-2.0-flash",
				Input: []schemas.ChatMessage{
					{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("hello")}},
				},
				Params: &schemas.ChatParameters{
					ServiceTier: tt.inputTier,
				},
			}
			result, err := gemini.ToGeminiChatCompletionRequest(nil, req)
			require.NoError(t, err)
			assert.Equal(t, tt.expectedGemini, result.ServiceTier)
		})
	}
}

func TestServiceTierMappingResponses(t *testing.T) {
	tests := []struct {
		name           string
		inputTier      *schemas.BifrostServiceTier
		expectedGemini gemini.ServiceTier
	}{
		{
			name:           "flex maps to flex",
			inputTier:      schemas.Ptr(schemas.BifrostServiceTierFlex),
			expectedGemini: gemini.ServiceTierFlex,
		},
		{
			name:           "priority maps to priority",
			inputTier:      schemas.Ptr(schemas.BifrostServiceTierPriority),
			expectedGemini: gemini.ServiceTierPriority,
		},
		{
			name:           "default maps to standard",
			inputTier:      schemas.Ptr(schemas.BifrostServiceTierDefault),
			expectedGemini: gemini.ServiceTierStandard,
		},
		{
			name:           "auto maps to unspecified",
			inputTier:      schemas.Ptr(schemas.BifrostServiceTierAuto),
			expectedGemini: gemini.ServiceTierUnspecified,
		},
		{
			name:           "nil leaves service tier unset",
			inputTier:      nil,
			expectedGemini: gemini.ServiceTier(""),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := &schemas.BifrostResponsesRequest{
				Provider: schemas.Gemini,
				Model:    "gemini-2.0-flash",
				Input: []schemas.ResponsesMessage{
					{
						Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
						Type:    schemas.Ptr(schemas.ResponsesMessageTypeMessage),
						Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hello")},
					},
				},
				Params: &schemas.ResponsesParameters{
					ServiceTier: tt.inputTier,
				},
			}
			result, err := gemini.ToGeminiResponsesRequest(nil, req)
			require.NoError(t, err)
			assert.Equal(t, tt.expectedGemini, result.ServiceTier)
		})
	}
}

func TestServiceTierReverseMapping(t *testing.T) {
	tests := []struct {
		name         string
		geminiTier   gemini.ServiceTier
		expectedTier *schemas.BifrostServiceTier
	}{
		{
			name:         "standard maps to default",
			geminiTier:   gemini.ServiceTierStandard,
			expectedTier: schemas.Ptr(schemas.BifrostServiceTierDefault),
		},
		{
			name:         "flex maps to flex",
			geminiTier:   gemini.ServiceTierFlex,
			expectedTier: schemas.Ptr(schemas.BifrostServiceTierFlex),
		},
		{
			name:         "priority maps to priority",
			geminiTier:   gemini.ServiceTierPriority,
			expectedTier: schemas.Ptr(schemas.BifrostServiceTierPriority),
		},
		{
			name:         "unspecified maps to auto",
			geminiTier:   gemini.ServiceTierUnspecified,
			expectedTier: schemas.Ptr(schemas.BifrostServiceTierAuto),
		},
		{
			name:         "empty leaves service tier nil",
			geminiTier:   gemini.ServiceTier(""),
			expectedTier: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			geminiReq := &gemini.GeminiGenerationRequest{
				Model: "gemini-2.0-flash",
				Contents: []gemini.Content{
					{Role: "user", Parts: []*gemini.Part{{Text: "hello"}}},
				},
				ServiceTier: tt.geminiTier,
			}
			ctx := &schemas.BifrostContext{}
			bifrostReq := geminiReq.ToBifrostResponsesRequest(ctx)
			require.NotNil(t, bifrostReq)
			require.NotNil(t, bifrostReq.Params)
			assert.Equal(t, tt.expectedTier, bifrostReq.Params.ServiceTier)
		})
	}
}

// TestParallelFunctionCallingConversion tests that multiple consecutive tool responses are properly grouped
func TestParallelFunctionCallingConversion(t *testing.T) {
	tests := []struct {
		name     string
		input    *schemas.BifrostChatRequest
		validate func(t *testing.T, result *gemini.GeminiGenerationRequest)
	}{
		{
			name: "SingleToolResponse_NotGrouped",
			input: &schemas.BifrostChatRequest{
				Model: "gemini-2.0-flash",
				Input: []schemas.ChatMessage{
					{
						Role: schemas.ChatMessageRoleUser,
						Content: &schemas.ChatMessageContent{
							ContentStr: schemas.Ptr("What's the weather?"),
						},
					},
					{
						Role: schemas.ChatMessageRoleAssistant,
						ChatAssistantMessage: &schemas.ChatAssistantMessage{
							ToolCalls: []schemas.ChatAssistantMessageToolCall{
								{
									ID:   schemas.Ptr("call_1"),
									Type: schemas.Ptr("function"),
									Function: schemas.ChatAssistantMessageToolCallFunction{
										Name:      schemas.Ptr("get_weather"),
										Arguments: `{"location":"Tokyo"}`,
									},
								},
							},
						},
					},
					{
						Role: schemas.ChatMessageRoleTool,
						ChatToolMessage: &schemas.ChatToolMessage{
							ToolCallID: schemas.Ptr("call_1"),
						},
						Content: &schemas.ChatMessageContent{
							ContentStr: schemas.Ptr(`{"temperature":22,"condition":"sunny"}`),
						},
					},
				},
			},
			validate: func(t *testing.T, result *gemini.GeminiGenerationRequest) {
				require.NotNil(t, result)
				require.Len(t, result.Contents, 3, "Should have 3 Contents: user, assistant with tool calls, tool response")

				// Validate tool response content (last Content)
				toolResponseContent := result.Contents[2]
				assert.Equal(t, "user", toolResponseContent.Role, "Tool responses use 'user' role in Gemini")
				require.Len(t, toolResponseContent.Parts, 1, "Should have exactly 1 part for single tool response")

				// Verify ONLY functionResponse part (no text part)
				part := toolResponseContent.Parts[0]
				assert.Empty(t, part.Text, "Tool response should NOT have text part")
				require.NotNil(t, part.FunctionResponse, "Tool response must have functionResponse")
				assert.Equal(t, "call_1", part.FunctionResponse.ID)
				assert.Equal(t, "get_weather", part.FunctionResponse.Name)
			},
		},
		{
			name: "ParallelFunctionCalling_TwoToolResponses_Grouped",
			input: &schemas.BifrostChatRequest{
				Model: "gemini-2.0-flash",
				Input: []schemas.ChatMessage{
					{
						Role: schemas.ChatMessageRoleUser,
						Content: &schemas.ChatMessageContent{
							ContentStr: schemas.Ptr("What's the weather and time in Tokyo?"),
						},
					},
					{
						Role: schemas.ChatMessageRoleAssistant,
						ChatAssistantMessage: &schemas.ChatAssistantMessage{
							ToolCalls: []schemas.ChatAssistantMessageToolCall{
								{
									ID:   schemas.Ptr("call_1"),
									Type: schemas.Ptr("function"),
									Function: schemas.ChatAssistantMessageToolCallFunction{
										Name:      schemas.Ptr("get_weather"),
										Arguments: `{"location":"Tokyo"}`,
									},
								},
								{
									ID:   schemas.Ptr("call_2"),
									Type: schemas.Ptr("function"),
									Function: schemas.ChatAssistantMessageToolCallFunction{
										Name:      schemas.Ptr("get_time"),
										Arguments: `{"timezone":"Asia/Tokyo"}`,
									},
								},
							},
						},
					},
					{
						Role: schemas.ChatMessageRoleTool,
						ChatToolMessage: &schemas.ChatToolMessage{
							ToolCallID: schemas.Ptr("call_1"),
						},
						Content: &schemas.ChatMessageContent{
							ContentStr: schemas.Ptr(`{"temperature":22,"condition":"sunny"}`),
						},
					},
					{
						Role: schemas.ChatMessageRoleTool,
						ChatToolMessage: &schemas.ChatToolMessage{
							ToolCallID: schemas.Ptr("call_2"),
						},
						Content: &schemas.ChatMessageContent{
							ContentStr: schemas.Ptr(`{"time":"10:30 AM","date":"2026-01-20"}`),
						},
					},
				},
			},
			validate: func(t *testing.T, result *gemini.GeminiGenerationRequest) {
				require.NotNil(t, result)
				require.Len(t, result.Contents, 3, "Should have 3 Contents: user, assistant with tool calls, grouped tool responses")

				// Validate grouped tool responses (last Content)
				toolResponseContent := result.Contents[2]
				assert.Equal(t, "user", toolResponseContent.Role, "Grouped tool responses use 'user' role")
				require.Len(t, toolResponseContent.Parts, 2, "Should have exactly 2 parts for 2 tool responses (parallel calling)")

				// Verify first tool response - ONLY functionResponse
				part1 := toolResponseContent.Parts[0]
				assert.Empty(t, part1.Text, "Tool response 1 should NOT have text part")
				require.NotNil(t, part1.FunctionResponse, "Tool response 1 must have functionResponse")
				assert.Equal(t, "call_1", part1.FunctionResponse.ID)
				assert.Equal(t, "get_weather", part1.FunctionResponse.Name)

				// Verify second tool response - ONLY functionResponse
				part2 := toolResponseContent.Parts[1]
				assert.Empty(t, part2.Text, "Tool response 2 should NOT have text part")
				require.NotNil(t, part2.FunctionResponse, "Tool response 2 must have functionResponse")
				assert.Equal(t, "call_2", part2.FunctionResponse.ID)
				assert.Equal(t, "get_time", part2.FunctionResponse.Name)
			},
		},
		{
			name: "ParallelFunctionCalling_ThreeToolResponses_AllGrouped",
			input: &schemas.BifrostChatRequest{
				Model: "gemini-2.0-flash",
				Input: []schemas.ChatMessage{
					{
						Role: schemas.ChatMessageRoleUser,
						Content: &schemas.ChatMessageContent{
							ContentStr: schemas.Ptr("Get weather, time, and news for Tokyo"),
						},
					},
					{
						Role: schemas.ChatMessageRoleAssistant,
						ChatAssistantMessage: &schemas.ChatAssistantMessage{
							ToolCalls: []schemas.ChatAssistantMessageToolCall{
								{ID: schemas.Ptr("call_1"), Type: schemas.Ptr("function"), Function: schemas.ChatAssistantMessageToolCallFunction{Name: schemas.Ptr("get_weather"), Arguments: `{}`}},
								{ID: schemas.Ptr("call_2"), Type: schemas.Ptr("function"), Function: schemas.ChatAssistantMessageToolCallFunction{Name: schemas.Ptr("get_time"), Arguments: `{}`}},
								{ID: schemas.Ptr("call_3"), Type: schemas.Ptr("function"), Function: schemas.ChatAssistantMessageToolCallFunction{Name: schemas.Ptr("get_news"), Arguments: `{}`}},
							},
						},
					},
					{
						Role:            schemas.ChatMessageRoleTool,
						ChatToolMessage: &schemas.ChatToolMessage{ToolCallID: schemas.Ptr("call_1")},
						Content:         &schemas.ChatMessageContent{ContentStr: schemas.Ptr(`{"temperature":22}`)},
					},
					{
						Role:            schemas.ChatMessageRoleTool,
						ChatToolMessage: &schemas.ChatToolMessage{ToolCallID: schemas.Ptr("call_2")},
						Content:         &schemas.ChatMessageContent{ContentStr: schemas.Ptr(`{"time":"10:30"}`)},
					},
					{
						Role:            schemas.ChatMessageRoleTool,
						ChatToolMessage: &schemas.ChatToolMessage{ToolCallID: schemas.Ptr("call_3")},
						Content:         &schemas.ChatMessageContent{ContentStr: schemas.Ptr(`{"headline":"Breaking"}`)},
					},
				},
			},
			validate: func(t *testing.T, result *gemini.GeminiGenerationRequest) {
				require.Len(t, result.Contents, 3, "Should have 3 Contents: user, assistant with tool calls, grouped tool responses")

				toolResponseContent := result.Contents[2]
				assert.Equal(t, "user", toolResponseContent.Role)
				require.Len(t, toolResponseContent.Parts, 3, "Should have exactly 3 parts for 3 tool responses")

				// Verify all are functionResponse only (no text)
				for i, part := range toolResponseContent.Parts {
					assert.Empty(t, part.Text, "Tool response %d should NOT have text part", i+1)
					require.NotNil(t, part.FunctionResponse, "Tool response %d must have functionResponse", i+1)
				}
			},
		},
		{
			name: "MixedMessages_ToolResponsesFollowedByUser_ProperGrouping",
			input: &schemas.BifrostChatRequest{
				Model: "gemini-2.0-flash",
				Input: []schemas.ChatMessage{
					{
						Role: schemas.ChatMessageRoleUser,
						Content: &schemas.ChatMessageContent{
							ContentStr: schemas.Ptr("First question"),
						},
					},
					{
						Role: schemas.ChatMessageRoleAssistant,
						ChatAssistantMessage: &schemas.ChatAssistantMessage{
							ToolCalls: []schemas.ChatAssistantMessageToolCall{
								{ID: schemas.Ptr("call_1"), Type: schemas.Ptr("function"), Function: schemas.ChatAssistantMessageToolCallFunction{Name: schemas.Ptr("tool1"), Arguments: `{}`}},
								{ID: schemas.Ptr("call_2"), Type: schemas.Ptr("function"), Function: schemas.ChatAssistantMessageToolCallFunction{Name: schemas.Ptr("tool2"), Arguments: `{}`}},
							},
						},
					},
					{
						Role:            schemas.ChatMessageRoleTool,
						ChatToolMessage: &schemas.ChatToolMessage{ToolCallID: schemas.Ptr("call_1")},
						Content:         &schemas.ChatMessageContent{ContentStr: schemas.Ptr(`{"result":"1"}`)},
					},
					{
						Role:            schemas.ChatMessageRoleTool,
						ChatToolMessage: &schemas.ChatToolMessage{ToolCallID: schemas.Ptr("call_2")},
						Content:         &schemas.ChatMessageContent{ContentStr: schemas.Ptr(`{"result":"2"}`)},
					},
					{
						Role: schemas.ChatMessageRoleUser,
						Content: &schemas.ChatMessageContent{
							ContentStr: schemas.Ptr("Follow up question"),
						},
					},
				},
			},
			validate: func(t *testing.T, result *gemini.GeminiGenerationRequest) {
				require.Len(t, result.Contents, 4, "Should have 4 Contents: user, assistant with tool calls, grouped tool responses, user")

				// First user message
				assert.Equal(t, "user", result.Contents[0].Role)

				// Assistant with tool calls
				assert.Equal(t, "model", result.Contents[1].Role)

				// Grouped tool responses
				toolContent := result.Contents[2]
				assert.Equal(t, "user", toolContent.Role)
				require.Len(t, toolContent.Parts, 2, "Tool responses should be grouped")
				for _, part := range toolContent.Parts {
					assert.NotNil(t, part.FunctionResponse)
					assert.Empty(t, part.Text)
				}

				// Second user message (should trigger flushing of tool responses)
				assert.Equal(t, "user", result.Contents[3].Role)
			},
		},
		{
			name: "ToolResponsesAtEnd_ProperlyFlushed",
			input: &schemas.BifrostChatRequest{
				Model: "gemini-2.0-flash",
				Input: []schemas.ChatMessage{
					{
						Role: schemas.ChatMessageRoleUser,
						Content: &schemas.ChatMessageContent{
							ContentStr: schemas.Ptr("Question"),
						},
					},
					{
						Role: schemas.ChatMessageRoleAssistant,
						ChatAssistantMessage: &schemas.ChatAssistantMessage{
							ToolCalls: []schemas.ChatAssistantMessageToolCall{
								{ID: schemas.Ptr("call_1"), Type: schemas.Ptr("function"), Function: schemas.ChatAssistantMessageToolCallFunction{Name: schemas.Ptr("tool1"), Arguments: `{}`}},
								{ID: schemas.Ptr("call_2"), Type: schemas.Ptr("function"), Function: schemas.ChatAssistantMessageToolCallFunction{Name: schemas.Ptr("tool2"), Arguments: `{}`}},
							},
						},
					},
					{
						Role:            schemas.ChatMessageRoleTool,
						ChatToolMessage: &schemas.ChatToolMessage{ToolCallID: schemas.Ptr("call_1")},
						Content:         &schemas.ChatMessageContent{ContentStr: schemas.Ptr(`{"result":"1"}`)},
					},
					{
						Role:            schemas.ChatMessageRoleTool,
						ChatToolMessage: &schemas.ChatToolMessage{ToolCallID: schemas.Ptr("call_2")},
						Content:         &schemas.ChatMessageContent{ContentStr: schemas.Ptr(`{"result":"2"}`)},
					},
					// No message after tool responses - they're at the end
				},
			},
			validate: func(t *testing.T, result *gemini.GeminiGenerationRequest) {
				require.Len(t, result.Contents, 3, "Should have 3 Contents: user, assistant with tool calls, grouped tool responses")

				// Grouped tool responses at the end should still be flushed
				toolContent := result.Contents[2]
				assert.Equal(t, "user", toolContent.Role)
				require.Len(t, toolContent.Parts, 2, "Tool responses at end should be grouped and flushed")
				for _, part := range toolContent.Parts {
					assert.NotNil(t, part.FunctionResponse)
					assert.Empty(t, part.Text)
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := gemini.ToGeminiChatCompletionRequest(nil, tt.input)
			require.NoError(t, err)
			require.NotNil(t, result, "Conversion should not return nil")
			tt.validate(t, result)
		})
	}
}

// TestResponsesAPIParallelFunctionCalling tests parallel function calling for Responses API
func TestResponsesAPIParallelFunctionCalling(t *testing.T) {
	tests := []struct {
		name     string
		input    *schemas.BifrostResponsesRequest
		validate func(t *testing.T, result *gemini.GeminiGenerationRequest)
	}{
		{
			name: "ResponsesAPI_ParallelFunctionCalling_TwoOutputs_Grouped",
			input: &schemas.BifrostResponsesRequest{
				Provider: schemas.Gemini,
				Model:    "gemini-2.0-flash",
				Input: []schemas.ResponsesMessage{
					{
						Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
						Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage),
						Content: &schemas.ResponsesMessageContent{
							ContentStr: schemas.Ptr("What's the weather and time?"),
						},
					},
					{
						Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
						ResponsesToolMessage: &schemas.ResponsesToolMessage{
							CallID:    schemas.Ptr("call_1"),
							Name:      schemas.Ptr("get_weather"),
							Arguments: schemas.Ptr(`{"location":"Tokyo"}`),
						},
					},
					{
						Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
						ResponsesToolMessage: &schemas.ResponsesToolMessage{
							CallID:    schemas.Ptr("call_2"),
							Name:      schemas.Ptr("get_time"),
							Arguments: schemas.Ptr(`{"timezone":"Asia/Tokyo"}`),
						},
					},
					{
						Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCallOutput),
						ResponsesToolMessage: &schemas.ResponsesToolMessage{
							CallID: schemas.Ptr("call_1"),
							Name:   schemas.Ptr("get_weather"),
							Output: &schemas.ResponsesToolMessageOutputStruct{
								ResponsesToolCallOutputStr: schemas.Ptr(`{"temperature":22,"condition":"sunny"}`),
							},
						},
					},
					{
						Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCallOutput),
						ResponsesToolMessage: &schemas.ResponsesToolMessage{
							CallID: schemas.Ptr("call_2"),
							Name:   schemas.Ptr("get_time"),
							Output: &schemas.ResponsesToolMessageOutputStruct{
								ResponsesToolCallOutputStr: schemas.Ptr(`{"time":"10:30 AM"}`),
							},
						},
					},
				},
			},
			validate: func(t *testing.T, result *gemini.GeminiGenerationRequest) {
				require.NotNil(t, result)

				// Find the Content with function responses
				var toolResponseContent *gemini.Content
				for i := range result.Contents {
					content := &result.Contents[i]
					if len(content.Parts) > 0 && content.Parts[0].FunctionResponse != nil {
						toolResponseContent = content
						break
					}
				}

				require.NotNil(t, toolResponseContent, "Should have a Content with function responses")
				assert.Equal(t, "user", toolResponseContent.Role, "Function responses use 'user' role")
				require.Len(t, toolResponseContent.Parts, 2, "Should have exactly 2 parts for 2 function outputs (parallel calling)")

				// Verify first function response - ONLY functionResponse
				part1 := toolResponseContent.Parts[0]
				assert.Empty(t, part1.Text, "Function response 1 should NOT have text part")
				require.NotNil(t, part1.FunctionResponse, "Function response 1 must have functionResponse")
				assert.Equal(t, "call_1", part1.FunctionResponse.ID)
				assert.Equal(t, "get_weather", part1.FunctionResponse.Name)

				// Verify second function response - ONLY functionResponse
				part2 := toolResponseContent.Parts[1]
				assert.Empty(t, part2.Text, "Function response 2 should NOT have text part")
				require.NotNil(t, part2.FunctionResponse, "Function response 2 must have functionResponse")
				assert.Equal(t, "call_2", part2.FunctionResponse.ID)
				assert.Equal(t, "get_time", part2.FunctionResponse.Name)
			},
		},
		{
			name: "ResponsesAPI_SingleFunctionOutput_NotGrouped",
			input: &schemas.BifrostResponsesRequest{
				Provider: schemas.Gemini,
				Model:    "gemini-2.0-flash",
				Input: []schemas.ResponsesMessage{
					{
						Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
						Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage),
						Content: &schemas.ResponsesMessageContent{
							ContentStr: schemas.Ptr("What's the weather?"),
						},
					},
					{
						Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
						ResponsesToolMessage: &schemas.ResponsesToolMessage{
							CallID:    schemas.Ptr("call_1"),
							Name:      schemas.Ptr("get_weather"),
							Arguments: schemas.Ptr(`{}`),
						},
					},
					{
						Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCallOutput),
						ResponsesToolMessage: &schemas.ResponsesToolMessage{
							CallID: schemas.Ptr("call_1"),
							Name:   schemas.Ptr("get_weather"),
							Output: &schemas.ResponsesToolMessageOutputStruct{
								ResponsesToolCallOutputStr: schemas.Ptr(`{"temperature":22}`),
							},
						},
					},
				},
			},
			validate: func(t *testing.T, result *gemini.GeminiGenerationRequest) {
				// Find the Content with function response
				var toolResponseContent *gemini.Content
				for i := range result.Contents {
					content := &result.Contents[i]
					if len(content.Parts) > 0 && content.Parts[0].FunctionResponse != nil {
						toolResponseContent = content
						break
					}
				}

				require.NotNil(t, toolResponseContent)
				assert.Equal(t, "user", toolResponseContent.Role)
				require.Len(t, toolResponseContent.Parts, 1, "Single function output should have 1 part")

				// Verify ONLY functionResponse part (no text/content)
				part := toolResponseContent.Parts[0]
				assert.Empty(t, part.Text, "Function response should NOT have text part")
				require.NotNil(t, part.FunctionResponse, "Function response must have functionResponse")
			},
		},
		{
			name: "ResponsesAPI_MixedMessages_ProperGrouping",
			input: &schemas.BifrostResponsesRequest{
				Provider: schemas.Gemini,
				Model:    "gemini-2.0-flash",
				Input: []schemas.ResponsesMessage{
					{
						Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
						Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage),
						Content: &schemas.ResponsesMessageContent{
							ContentStr: schemas.Ptr("First question"),
						},
					},
					{
						Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
						ResponsesToolMessage: &schemas.ResponsesToolMessage{
							CallID:    schemas.Ptr("call_1"),
							Name:      schemas.Ptr("tool1"),
							Arguments: schemas.Ptr(`{}`),
						},
					},
					{
						Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
						ResponsesToolMessage: &schemas.ResponsesToolMessage{
							CallID:    schemas.Ptr("call_2"),
							Name:      schemas.Ptr("tool2"),
							Arguments: schemas.Ptr(`{}`),
						},
					},
					{
						Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCallOutput),
						ResponsesToolMessage: &schemas.ResponsesToolMessage{
							CallID: schemas.Ptr("call_1"),
							Output: &schemas.ResponsesToolMessageOutputStruct{
								ResponsesToolCallOutputStr: schemas.Ptr(`{"result":"1"}`),
							},
						},
					},
					{
						Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCallOutput),
						ResponsesToolMessage: &schemas.ResponsesToolMessage{
							CallID: schemas.Ptr("call_2"),
							Output: &schemas.ResponsesToolMessageOutputStruct{
								ResponsesToolCallOutputStr: schemas.Ptr(`{"result":"2"}`),
							},
						},
					},
					{
						Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
						Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage),
						Content: &schemas.ResponsesMessageContent{
							ContentStr: schemas.Ptr("Follow up question"),
						},
					},
				},
			},
			validate: func(t *testing.T, result *gemini.GeminiGenerationRequest) {
				// Find grouped function responses
				var groupedToolContent *gemini.Content
				for i := range result.Contents {
					content := &result.Contents[i]
					if len(content.Parts) >= 2 && content.Parts[0].FunctionResponse != nil {
						groupedToolContent = content
						break
					}
				}

				require.NotNil(t, groupedToolContent, "Should have grouped function responses")
				assert.Equal(t, "user", groupedToolContent.Role)
				require.Len(t, groupedToolContent.Parts, 2, "Function outputs should be grouped before user message")

				// Verify both are functionResponse only
				for _, part := range groupedToolContent.Parts {
					assert.Empty(t, part.Text)
					assert.NotNil(t, part.FunctionResponse)
				}
			},
		},
		{
			name: "ResponsesAPI_FunctionCallOutput_ContentBlocks",
			input: &schemas.BifrostResponsesRequest{
				Provider: schemas.Gemini,
				Model:    "gemini-2.0-flash",
				Input: []schemas.ResponsesMessage{
					{
						Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
						Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage),
						Content: &schemas.ResponsesMessageContent{
							ContentStr: schemas.Ptr("List browser tabs"),
						},
					},
					{
						Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
						ResponsesToolMessage: &schemas.ResponsesToolMessage{
							CallID:    schemas.Ptr("call_tabs"),
							Name:      schemas.Ptr("browser_tabs"),
							Arguments: schemas.Ptr(`{"action":"list"}`),
						},
					},
					{
						Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCallOutput),
						ResponsesToolMessage: &schemas.ResponsesToolMessage{
							CallID: schemas.Ptr("call_tabs"),
							Output: &schemas.ResponsesToolMessageOutputStruct{
								// Output as content blocks (Anthropic Responses API format)
								ResponsesFunctionToolCallOutputBlocks: []schemas.ResponsesMessageContentBlock{
									{
										Type: schemas.ResponsesInputMessageContentBlockTypeText,
										Text: schemas.Ptr("### Open tabs\n- 0: (current) [Google] (https://google.com)\n- 1: [GitHub] (https://github.com)\n"),
									},
								},
							},
						},
					},
				},
			},
			validate: func(t *testing.T, result *gemini.GeminiGenerationRequest) {
				// Find the Content with function response
				var toolResponseContent *gemini.Content
				for i := range result.Contents {
					content := &result.Contents[i]
					if len(content.Parts) > 0 && content.Parts[0].FunctionResponse != nil {
						toolResponseContent = content
						break
					}
				}

				require.NotNil(t, toolResponseContent, "Should have a content with functionResponse")
				require.Len(t, toolResponseContent.Parts, 1)

				part := toolResponseContent.Parts[0]
				require.NotNil(t, part.FunctionResponse, "Part must have functionResponse")
				assert.Equal(t, "call_tabs", part.FunctionResponse.ID)
				assert.Equal(t, "browser_tabs", part.FunctionResponse.Name)

				// Verify the response data contains the tool output (not empty)
				require.NotNil(t, part.FunctionResponse.Response, "FunctionResponse.Response must not be nil")
				responseStr := string(part.FunctionResponse.Response)
				assert.Contains(t, responseStr, "Open tabs", "Response should contain the tool output text")
				assert.Contains(t, responseStr, "Google", "Response should contain tab content")
			},
		},
		{
			name: "ResponsesAPI_FunctionCallOutput_MultimodalBlocks_ImagePreserved",
			input: &schemas.BifrostResponsesRequest{
				Provider: schemas.Gemini,
				Model:    "gemini-3-pro-preview",
				Input: []schemas.ResponsesMessage{
					{
						Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
						Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage),
						Content: &schemas.ResponsesMessageContent{
							ContentStr: schemas.Ptr("What color is the image the tool returned?"),
						},
					},
					{
						Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
						ResponsesToolMessage: &schemas.ResponsesToolMessage{
							CallID:    schemas.Ptr("c1"),
							Name:      schemas.Ptr("read_file"),
							Arguments: schemas.Ptr(`{}`),
						},
					},
					{
						Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCallOutput),
						ResponsesToolMessage: &schemas.ResponsesToolMessage{
							CallID: schemas.Ptr("c1"),
							Output: &schemas.ResponsesToolMessageOutputStruct{
								// Mixed text + image blocks (OpenAI Responses API format)
								ResponsesFunctionToolCallOutputBlocks: []schemas.ResponsesMessageContentBlock{
									{
										Type: schemas.ResponsesInputMessageContentBlockTypeText,
										Text: schemas.Ptr("result:"),
									},
									{
										Type: schemas.ResponsesInputMessageContentBlockTypeImage,
										ResponsesInputMessageContentBlockImage: &schemas.ResponsesInputMessageContentBlockImage{
											// 1x1 red PNG
											ImageURL: schemas.Ptr("data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAAC0lEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg=="),
										},
									},
								},
							},
						},
					},
				},
			},
			validate: func(t *testing.T, result *gemini.GeminiGenerationRequest) {
				var fr *gemini.FunctionResponse
				for i := range result.Contents {
					for _, p := range result.Contents[i].Parts {
						if p.FunctionResponse != nil {
							fr = p.FunctionResponse
							break
						}
					}
				}
				require.NotNil(t, fr, "Should have a functionResponse")
				assert.Equal(t, "read_file", fr.Name)

				// Text block preserved in the structured response
				responseStr := string(fr.Response)
				assert.Contains(t, responseStr, "result:", "Text output should be preserved")

				// Image block preserved as a nested inlineData part (NOT dropped) on Gemini 3+
				require.Len(t, fr.Parts, 1, "Image block should be attached as a functionResponse part")
				require.NotNil(t, fr.Parts[0].InlineData, "Media part must carry inlineData")
				assert.Equal(t, "image/png", fr.Parts[0].InlineData.MIMEType)
				assert.NotEmpty(t, fr.Parts[0].InlineData.Data, "Image base64 data must be present")
				assert.NotEmpty(t, fr.Parts[0].InlineData.DisplayName, "Blob should have a displayName")

				// No $ref must be emitted: the Gemini Developer API rejects the $ref form
				// ("does not match to a display_name"); Gemini 3 reads media directly from parts.
				assert.NotContains(t, responseStr, "$ref", "Response must NOT contain a $ref placeholder")
			},
		},
		{
			name: "ResponsesAPI_FunctionCallOutput_MultimodalBlocks_DroppedForOlderModel",
			input: &schemas.BifrostResponsesRequest{
				Provider: schemas.Gemini,
				Model:    "gemini-2.5-flash", // not Gemini 3 → multimodal tool output unsupported
				Input: []schemas.ResponsesMessage{
					{
						Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
						ResponsesToolMessage: &schemas.ResponsesToolMessage{
							CallID:    schemas.Ptr("c1"),
							Name:      schemas.Ptr("read_file"),
							Arguments: schemas.Ptr(`{}`),
						},
					},
					{
						Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCallOutput),
						ResponsesToolMessage: &schemas.ResponsesToolMessage{
							CallID: schemas.Ptr("c1"),
							Output: &schemas.ResponsesToolMessageOutputStruct{
								ResponsesFunctionToolCallOutputBlocks: []schemas.ResponsesMessageContentBlock{
									{
										Type: schemas.ResponsesInputMessageContentBlockTypeText,
										Text: schemas.Ptr("result:"),
									},
									{
										Type: schemas.ResponsesInputMessageContentBlockTypeImage,
										ResponsesInputMessageContentBlockImage: &schemas.ResponsesInputMessageContentBlockImage{
											ImageURL: schemas.Ptr("data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAAC0lEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg=="),
										},
									},
								},
							},
						},
					},
				},
			},
			validate: func(t *testing.T, result *gemini.GeminiGenerationRequest) {
				var fr *gemini.FunctionResponse
				for i := range result.Contents {
					for _, p := range result.Contents[i].Parts {
						if p.FunctionResponse != nil {
							fr = p.FunctionResponse
							break
						}
					}
				}
				require.NotNil(t, fr, "Should have a functionResponse")
				// Text is kept; the image is dropped (older models reject multimodal function
				// responses with a 400) and named in the text output instead.
				assert.Contains(t, string(fr.Response), "result:", "Text output should be preserved")
				assert.Empty(t, fr.Parts, "Media must be dropped for non-Gemini-3 models (no 400)")
				assert.Contains(t, string(fr.Response), "image/png", "the dropped image is named in the output, not lost silently")
				assert.Contains(t, string(fr.Response), "returned by the tool, not shown")
			},
		},
		{
			name: "ResponsesAPI_FunctionCallOutput_MultimodalBlocks_VertexEmitsRef",
			input: &schemas.BifrostResponsesRequest{
				Provider: schemas.Vertex, // Vertex AI supports (and requires) the $ref form
				Model:    "gemini-3-pro-preview",
				Input: []schemas.ResponsesMessage{
					{
						Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCall),
						ResponsesToolMessage: &schemas.ResponsesToolMessage{
							CallID:    schemas.Ptr("c1"),
							Name:      schemas.Ptr("read_file"),
							Arguments: schemas.Ptr(`{}`),
						},
					},
					{
						Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCallOutput),
						ResponsesToolMessage: &schemas.ResponsesToolMessage{
							CallID: schemas.Ptr("c1"),
							Output: &schemas.ResponsesToolMessageOutputStruct{
								ResponsesFunctionToolCallOutputBlocks: []schemas.ResponsesMessageContentBlock{
									{
										Type: schemas.ResponsesInputMessageContentBlockTypeText,
										Text: schemas.Ptr("result:"),
									},
									{
										Type: schemas.ResponsesInputMessageContentBlockTypeImage,
										ResponsesInputMessageContentBlockImage: &schemas.ResponsesInputMessageContentBlockImage{
											ImageURL: schemas.Ptr("data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAAC0lEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg=="),
										},
									},
								},
							},
						},
					},
				},
			},
			validate: func(t *testing.T, result *gemini.GeminiGenerationRequest) {
				var fr *gemini.FunctionResponse
				for i := range result.Contents {
					for _, p := range result.Contents[i].Parts {
						if p.FunctionResponse != nil {
							fr = p.FunctionResponse
							break
						}
					}
				}
				require.NotNil(t, fr, "Should have a functionResponse")
				require.Len(t, fr.Parts, 1, "Image must be attached as a functionResponse part on Vertex")
				require.NotNil(t, fr.Parts[0].InlineData)
				dn := fr.Parts[0].InlineData.DisplayName
				require.NotEmpty(t, dn, "Blob must have a displayName")

				// Vertex DOES emit the $ref, pointing at the blob's displayName.
				responseStr := string(fr.Response)
				assert.Contains(t, responseStr, "result:", "Text output should be preserved")
				assert.Contains(t, responseStr, "$ref", "Vertex must emit a $ref into the response")
				assert.Contains(t, responseStr, dn, "The $ref must point at the blob displayName")
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := gemini.ToGeminiResponsesRequest(nil, tt.input)
			require.NoError(t, err)
			require.NotNil(t, result, "Responses API conversion should not return nil")
			tt.validate(t, result)
		})
	}
}

// TestBifrostResponsesToGeminiToolConversion tests the conversion of tools from Bifrost Responses API to Gemini format
func TestBifrostResponsesToGeminiToolConversion(t *testing.T) {
	tests := []struct {
		name     string
		input    *schemas.BifrostResponsesRequest
		validate func(t *testing.T, result *gemini.GeminiGenerationRequest)
	}{
		{
			name: "ResponsesAPI_ArrayWithItems",
			input: &schemas.BifrostResponsesRequest{
				Provider: schemas.Gemini,
				Model:    "gemini-2.0-flash",
				Input: []schemas.ResponsesMessage{
					{
						Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
						Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage),
						Content: &schemas.ResponsesMessageContent{
							ContentStr: schemas.Ptr("Test array items"),
						},
					},
				},
				Params: &schemas.ResponsesParameters{
					Tools: []schemas.ResponsesTool{
						{
							Type:        schemas.ResponsesToolTypeFunction,
							Name:        schemas.Ptr("filter_data"),
							Description: schemas.Ptr("Filter data with criteria"),
							ResponsesToolFunction: &schemas.ResponsesToolFunction{
								Parameters: &schemas.ToolFunctionParameters{
									Type: "object",
									Properties: schemas.NewOrderedMapFromPairs(
										schemas.KV("filters", map[string]interface{}{
											"type":        "array",
											"description": "List of filters",
											"items": map[string]interface{}{
												"type":        "string",
												"description": "Filter criterion",
											},
										}),
										schemas.KV("sort_order", map[string]interface{}{
											"type": "string",
											"enum": []interface{}{"asc", "desc"},
										}),
									),
									Required: []string{"filters"},
								},
							},
						},
					},
				},
			},
			validate: func(t *testing.T, result *gemini.GeminiGenerationRequest) {
				require.Len(t, result.Tools, 1)
				fd := result.Tools[0].FunctionDeclarations[0]

				assert.Equal(t, "filter_data", fd.Name)
				assert.Equal(t, "Filter data with criteria", fd.Description)

				params := parseToolParams(t, fd)
				filtersProp := getSchemaProperty(t, params, "filters")
				assert.Equal(t, "array", filtersProp["type"])
				items, ok := filtersProp["items"].(map[string]interface{})
				require.True(t, ok, "items field must be present in Responses API conversion")
				assert.Equal(t, "string", items["type"])
				assert.Equal(t, "Filter criterion", items["description"])

				sortProp := getSchemaProperty(t, params, "sort_order")
				assert.Equal(t, []interface{}{"asc", "desc"}, sortProp["enum"])
			},
		},
		{
			name: "ResponsesAPI_ToolAnyOfWithSiblingFields",
			input: &schemas.BifrostResponsesRequest{
				Provider: schemas.Gemini,
				Model:    "gemini-2.0-flash",
				Input: []schemas.ResponsesMessage{
					{
						Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
						Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage),
						Content: &schemas.ResponsesMessageContent{
							ContentStr: schemas.Ptr("Call the tool with a nullable parameter"),
						},
					},
				},
				Params: &schemas.ResponsesParameters{
					Tools: []schemas.ResponsesTool{
						{
							Type:        schemas.ResponsesToolTypeFunction,
							Name:        schemas.Ptr("get_process"),
							Description: schemas.Ptr("Get process info"),
							ResponsesToolFunction: &schemas.ResponsesToolFunction{
								Parameters: &schemas.ToolFunctionParameters{
									Type: "object",
									Properties: schemas.NewOrderedMapFromPairs(
										schemas.KV("pid", map[string]interface{}{
											"type": "integer",
										}),
										schemas.KV("timeout_secs", map[string]interface{}{
											"anyOf": []interface{}{
												map[string]interface{}{"type": "integer"},
												map[string]interface{}{"type": "null"},
											},
											"description": "Optional timeout",
										}),
									),
									Required: []string{"pid"},
								},
							},
						},
					},
				},
			},
			validate: func(t *testing.T, result *gemini.GeminiGenerationRequest) {
				require.Len(t, result.Tools, 1)
				fd := result.Tools[0].FunctionDeclarations[0]
				require.NotNil(t, fd.ParametersJSONSchema, "ParametersJSONSchema must be set")

				params := parseToolParams(t, fd)
				timeoutProp := getSchemaProperty(t, params, "timeout_secs")
				anyOf, ok := timeoutProp["anyOf"].([]interface{})
				require.True(t, ok, "anyOf should be preserved")
				require.Len(t, anyOf, 2)
				assert.Equal(t, "integer", anyOf[0].(map[string]interface{})["type"])
				assert.Equal(t, "null", anyOf[1].(map[string]interface{})["type"])
				// With passthrough, sibling fields alongside anyOf are preserved
				assert.Equal(t, "Optional timeout", timeoutProp["description"])

				// Wire JSON: parametersJsonSchema key (not "parameters")
				payload, err := json.Marshal(result)
				require.NoError(t, err)

				var raw map[string]interface{}
				require.NoError(t, json.Unmarshal(payload, &raw))
				tools, ok := raw["tools"].([]interface{})
				require.True(t, ok)
				tool, ok := tools[0].(map[string]interface{})
				require.True(t, ok)
				functionDeclarations, ok := tool["functionDeclarations"].([]interface{})
				require.True(t, ok)
				functionDeclaration, ok := functionDeclarations[0].(map[string]interface{})
				require.True(t, ok)
				parameters, ok := functionDeclaration["parametersJsonSchema"].(map[string]interface{})
				require.True(t, ok, "key must be parametersJsonSchema, not parameters")
				properties, ok := parameters["properties"].(map[string]interface{})
				require.True(t, ok)
				timeoutSchema, ok := properties["timeout_secs"].(map[string]interface{})
				require.True(t, ok)

				assert.Contains(t, timeoutSchema, "anyOf")
				// description is preserved with passthrough
				assert.Contains(t, timeoutSchema, "description")
			},
		},
		{
			name: "ResponsesAPI_ComplexNestedArrayOfObjects",
			input: &schemas.BifrostResponsesRequest{
				Provider: schemas.Gemini,
				Model:    "gemini-2.0-flash",
				Input: []schemas.ResponsesMessage{
					{
						Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
						Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage),
						Content: &schemas.ResponsesMessageContent{
							ContentStr: schemas.Ptr("Complex test"),
						},
					},
				},
				Params: &schemas.ResponsesParameters{
					Tools: []schemas.ResponsesTool{
						{
							Type:        schemas.ResponsesToolTypeFunction,
							Name:        schemas.Ptr("batch_update"),
							Description: schemas.Ptr("Update multiple records"),
							ResponsesToolFunction: &schemas.ResponsesToolFunction{
								Parameters: &schemas.ToolFunctionParameters{
									Type: "object",
									Properties: schemas.NewOrderedMapFromPairs(
										schemas.KV("updates", map[string]interface{}{
											"type": "array",
											"items": map[string]interface{}{
												"type": "object",
												"properties": map[string]interface{}{
													"id": map[string]interface{}{
														"type": "string",
													},
													"fields": map[string]interface{}{
														"type": "object",
														"properties": map[string]interface{}{
															"name": map[string]interface{}{
																"type": "string",
															},
															"status": map[string]interface{}{
																"type": "string",
																"enum": []string{"active", "inactive"},
															},
														},
													},
												},
												"required": []string{"id", "fields"},
											},
										}),
									),
									Required: []string{"updates"},
								},
							},
						},
					},
				},
			},
			validate: func(t *testing.T, result *gemini.GeminiGenerationRequest) {
				require.Len(t, result.Tools, 1)
				fd := result.Tools[0].FunctionDeclarations[0]
				params := parseToolParams(t, fd)

				updatesProp := getSchemaProperty(t, params, "updates")
				assert.Equal(t, "array", updatesProp["type"])

				updatesItems, ok := updatesProp["items"].(map[string]interface{})
				require.True(t, ok, "array items must be present")
				assert.Equal(t, "object", updatesItems["type"])
				itemsProps := updatesItems["properties"].(map[string]interface{})
				assert.Contains(t, itemsProps, "id")
				assert.Contains(t, itemsProps, "fields")
				itemsRequired := updatesItems["required"].([]interface{})
				assert.Equal(t, []interface{}{"id", "fields"}, itemsRequired)

				fieldsProp := itemsProps["fields"].(map[string]interface{})
				assert.Equal(t, "object", fieldsProp["type"])
				fieldsProps := fieldsProp["properties"].(map[string]interface{})
				assert.Contains(t, fieldsProps, "name")
				assert.Contains(t, fieldsProps, "status")

				statusProp := fieldsProps["status"].(map[string]interface{})
				assert.Equal(t, []interface{}{"active", "inactive"}, statusProp["enum"])
			},
		},
		{
			name: "ResponsesAPI_EmptyItems",
			input: &schemas.BifrostResponsesRequest{
				Provider: schemas.Gemini,
				Model:    "gemini-2.0-flash",
				Input: []schemas.ResponsesMessage{
					{
						Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
						Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage),
						Content: &schemas.ResponsesMessageContent{
							ContentStr: schemas.Ptr("Edge case"),
						},
					},
				},
				Params: &schemas.ResponsesParameters{
					Tools: []schemas.ResponsesTool{
						{
							Type: schemas.ResponsesToolTypeFunction,
							Name: schemas.Ptr("edge_case_tool"),
							ResponsesToolFunction: &schemas.ResponsesToolFunction{
								Parameters: &schemas.ToolFunctionParameters{
									Type: "object",
									Properties: schemas.NewOrderedMapFromPairs(
										schemas.KV("any_array", map[string]interface{}{
											"type":  "array",
											"items": map[string]interface{}{}, // Empty items
										}),
									),
								},
							},
						},
					},
				},
			},
			validate: func(t *testing.T, result *gemini.GeminiGenerationRequest) {
				fd := result.Tools[0].FunctionDeclarations[0]
				params := parseToolParams(t, fd)
				arrayProp := getSchemaProperty(t, params, "any_array")
				assert.Contains(t, arrayProp, "items", "empty items must be present in Responses API")
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := gemini.ToGeminiResponsesRequest(nil, tt.input)
			require.NoError(t, err)
			require.NotNil(t, result, "Responses API conversion should not return nil")
			tt.validate(t, result)
		})
	}
}

func TestConvertGeminiUsageMetadataToChatUsage(t *testing.T) {
	tests := []struct {
		name     string
		metadata *gemini.GenerateContentResponseUsageMetadata
		expected *schemas.BifrostLLMUsage
	}{
		{
			name: "CompleteModalityBreakdown",
			metadata: &gemini.GenerateContentResponseUsageMetadata{
				PromptTokenCount:     6,
				CandidatesTokenCount: 42,
				TotalTokenCount:      48,
				PromptTokensDetails: []*gemini.ModalityTokenCount{
					{Modality: gemini.ModalityText, TokenCount: 6},
					{Modality: gemini.ModalityAudio, TokenCount: 0},
					{Modality: gemini.ModalityImage, TokenCount: 0},
				},
				CandidatesTokensDetails: []*gemini.ModalityTokenCount{
					{Modality: gemini.ModalityText, TokenCount: 1},
				},
				ThoughtsTokenCount: 41,
			},
			expected: &schemas.BifrostLLMUsage{
				PromptTokens:     6,
				CompletionTokens: 83,
				TotalTokens:      48,
				PromptTokensDetails: &schemas.ChatPromptTokensDetails{
					TextTokens:  6,
					AudioTokens: 0,
					ImageTokens: 0,
				},
				CompletionTokensDetails: &schemas.ChatCompletionTokensDetails{
					TextTokens:      1,
					ReasoningTokens: 41,
				},
			},
		},
		{
			name: "MultimodalInputWithCache",
			metadata: &gemini.GenerateContentResponseUsageMetadata{
				PromptTokenCount:        150,
				CandidatesTokenCount:    50,
				TotalTokenCount:         200,
				CachedContentTokenCount: 100,
				PromptTokensDetails: []*gemini.ModalityTokenCount{
					{Modality: gemini.ModalityText, TokenCount: 50},
					{Modality: gemini.ModalityImage, TokenCount: 100},
				},
				CandidatesTokensDetails: []*gemini.ModalityTokenCount{
					{Modality: gemini.ModalityText, TokenCount: 50},
				},
			},
			expected: &schemas.BifrostLLMUsage{
				PromptTokens:     150,
				CompletionTokens: 50,
				TotalTokens:      200,
				PromptTokensDetails: &schemas.ChatPromptTokensDetails{
					TextTokens:       50,
					ImageTokens:      100,
					CachedReadTokens: 100,
				},
				CompletionTokensDetails: &schemas.ChatCompletionTokensDetails{
					TextTokens: 50,
				},
			},
		},
		{
			name: "AudioOutputGeneration",
			metadata: &gemini.GenerateContentResponseUsageMetadata{
				PromptTokenCount:     20,
				CandidatesTokenCount: 80,
				TotalTokenCount:      100,
				PromptTokensDetails: []*gemini.ModalityTokenCount{
					{Modality: gemini.ModalityText, TokenCount: 20},
				},
				CandidatesTokensDetails: []*gemini.ModalityTokenCount{
					{Modality: gemini.ModalityAudio, TokenCount: 80},
				},
			},
			expected: &schemas.BifrostLLMUsage{
				PromptTokens:     20,
				CompletionTokens: 80,
				TotalTokens:      100,
				PromptTokensDetails: &schemas.ChatPromptTokensDetails{
					TextTokens: 20,
				},
				CompletionTokensDetails: &schemas.ChatCompletionTokensDetails{
					AudioTokens: 80,
				},
			},
		},
		{
			name: "ImageOutputGeneration",
			metadata: &gemini.GenerateContentResponseUsageMetadata{
				PromptTokenCount:     30,
				CandidatesTokenCount: 120,
				TotalTokenCount:      150,
				PromptTokensDetails: []*gemini.ModalityTokenCount{
					{Modality: gemini.ModalityText, TokenCount: 30},
				},
				CandidatesTokensDetails: []*gemini.ModalityTokenCount{
					{Modality: gemini.ModalityImage, TokenCount: 120},
				},
			},
			expected: &schemas.BifrostLLMUsage{
				PromptTokens:     30,
				CompletionTokens: 120,
				TotalTokens:      150,
				PromptTokensDetails: &schemas.ChatPromptTokensDetails{
					TextTokens: 30,
				},
				CompletionTokensDetails: &schemas.ChatCompletionTokensDetails{
					ImageTokens: func() *int { v := 120; return &v }(),
				},
			},
		},
		{
			name: "BasicUsageNoDetails",
			metadata: &gemini.GenerateContentResponseUsageMetadata{
				PromptTokenCount:     10,
				CandidatesTokenCount: 20,
				TotalTokenCount:      30,
			},
			expected: &schemas.BifrostLLMUsage{
				PromptTokens:     10,
				CompletionTokens: 20,
				TotalTokens:      30,
			},
		},
		{
			name:     "NilMetadata",
			metadata: nil,
			expected: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := gemini.ConvertGeminiUsageMetadataToChatUsage(tt.metadata)
			if tt.expected == nil {
				assert.Nil(t, result)
				return
			}

			require.NotNil(t, result)
			assert.Equal(t, tt.expected.PromptTokens, result.PromptTokens)
			assert.Equal(t, tt.expected.CompletionTokens, result.CompletionTokens)
			assert.Equal(t, tt.expected.TotalTokens, result.TotalTokens)

			// Check prompt token details
			if tt.expected.PromptTokensDetails != nil {
				require.NotNil(t, result.PromptTokensDetails)
				assert.Equal(t, tt.expected.PromptTokensDetails.TextTokens, result.PromptTokensDetails.TextTokens)
				assert.Equal(t, tt.expected.PromptTokensDetails.AudioTokens, result.PromptTokensDetails.AudioTokens)
				assert.Equal(t, tt.expected.PromptTokensDetails.ImageTokens, result.PromptTokensDetails.ImageTokens)
				assert.Equal(t, tt.expected.PromptTokensDetails.CachedReadTokens, result.PromptTokensDetails.CachedReadTokens)
			} else {
				assert.Nil(t, result.PromptTokensDetails)
			}

			// Check completion token details
			if tt.expected.CompletionTokensDetails != nil {
				require.NotNil(t, result.CompletionTokensDetails)
				assert.Equal(t, tt.expected.CompletionTokensDetails.TextTokens, result.CompletionTokensDetails.TextTokens)
				assert.Equal(t, tt.expected.CompletionTokensDetails.AudioTokens, result.CompletionTokensDetails.AudioTokens)
				assert.Equal(t, tt.expected.CompletionTokensDetails.ReasoningTokens, result.CompletionTokensDetails.ReasoningTokens)

				if tt.expected.CompletionTokensDetails.ImageTokens != nil {
					require.NotNil(t, result.CompletionTokensDetails.ImageTokens)
					assert.Equal(t, *tt.expected.CompletionTokensDetails.ImageTokens, *result.CompletionTokensDetails.ImageTokens)
				} else {
					assert.Nil(t, result.CompletionTokensDetails.ImageTokens)
				}
			} else {
				assert.Nil(t, result.CompletionTokensDetails)
			}
		})
	}
}

// TestConvertGeminiUsageMetadataToResponsesUsage tests the conversion of Gemini usage metadata to Bifrost responses usage
func TestConvertGeminiUsageMetadataToResponsesUsage(t *testing.T) {
	tests := []struct {
		name     string
		metadata *gemini.GenerateContentResponseUsageMetadata
		expected *schemas.ResponsesResponseUsage
	}{
		{
			name: "CompleteModalityBreakdown",
			metadata: &gemini.GenerateContentResponseUsageMetadata{
				PromptTokenCount:     100,
				CandidatesTokenCount: 50,
				TotalTokenCount:      150,
				PromptTokensDetails: []*gemini.ModalityTokenCount{
					{Modality: gemini.ModalityText, TokenCount: 60},
					{Modality: gemini.ModalityAudio, TokenCount: 20},
					{Modality: gemini.ModalityImage, TokenCount: 20},
				},
				CandidatesTokensDetails: []*gemini.ModalityTokenCount{
					{Modality: gemini.ModalityText, TokenCount: 40},
					{Modality: gemini.ModalityAudio, TokenCount: 10},
				},
				ThoughtsTokenCount: 5,
			},
			expected: &schemas.ResponsesResponseUsage{
				TotalTokens:  150,
				InputTokens:  100,
				OutputTokens: 55,
				InputTokensDetails: &schemas.ResponsesResponseInputTokens{
					TextTokens:  60,
					AudioTokens: 20,
					ImageTokens: 20,
				},
				OutputTokensDetails: &schemas.ResponsesResponseOutputTokens{
					TextTokens:      40,
					AudioTokens:     10,
					ReasoningTokens: 5,
				},
			},
		},
		{
			name: "WithCachedTokens",
			metadata: &gemini.GenerateContentResponseUsageMetadata{
				PromptTokenCount:        200,
				CandidatesTokenCount:    100,
				TotalTokenCount:         300,
				CachedContentTokenCount: 150,
				PromptTokensDetails: []*gemini.ModalityTokenCount{
					{Modality: gemini.ModalityText, TokenCount: 200},
				},
				CandidatesTokensDetails: []*gemini.ModalityTokenCount{
					{Modality: gemini.ModalityText, TokenCount: 100},
				},
			},
			expected: &schemas.ResponsesResponseUsage{
				TotalTokens:  300,
				InputTokens:  200,
				OutputTokens: 100,
				InputTokensDetails: &schemas.ResponsesResponseInputTokens{
					TextTokens:       200,
					CachedReadTokens: 150,
				},
				OutputTokensDetails: &schemas.ResponsesResponseOutputTokens{
					TextTokens: 100,
				},
			},
		},
		{
			name: "AudioOnlyOutput",
			metadata: &gemini.GenerateContentResponseUsageMetadata{
				PromptTokenCount:     50,
				CandidatesTokenCount: 200,
				TotalTokenCount:      250,
				PromptTokensDetails: []*gemini.ModalityTokenCount{
					{Modality: gemini.ModalityText, TokenCount: 50},
				},
				CandidatesTokensDetails: []*gemini.ModalityTokenCount{
					{Modality: gemini.ModalityAudio, TokenCount: 200},
				},
			},
			expected: &schemas.ResponsesResponseUsage{
				TotalTokens:  250,
				InputTokens:  50,
				OutputTokens: 200,
				InputTokensDetails: &schemas.ResponsesResponseInputTokens{
					TextTokens: 50,
				},
				OutputTokensDetails: &schemas.ResponsesResponseOutputTokens{
					AudioTokens: 200,
				},
			},
		},
		{
			name: "BasicUsageNoDetails",
			metadata: &gemini.GenerateContentResponseUsageMetadata{
				PromptTokenCount:     10,
				CandidatesTokenCount: 20,
				TotalTokenCount:      30,
			},
			expected: &schemas.ResponsesResponseUsage{
				TotalTokens:         30,
				InputTokens:         10,
				OutputTokens:        20,
				InputTokensDetails:  &schemas.ResponsesResponseInputTokens{},
				OutputTokensDetails: &schemas.ResponsesResponseOutputTokens{},
			},
		},
		{
			name:     "NilMetadata",
			metadata: nil,
			expected: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := gemini.ConvertGeminiUsageMetadataToResponsesUsage(tt.metadata)
			if tt.expected == nil {
				assert.Nil(t, result)
				return
			}

			require.NotNil(t, result)
			assert.Equal(t, tt.expected.TotalTokens, result.TotalTokens)
			assert.Equal(t, tt.expected.InputTokens, result.InputTokens)
			assert.Equal(t, tt.expected.OutputTokens, result.OutputTokens)

			// Check input token details
			if tt.expected.InputTokensDetails != nil {
				require.NotNil(t, result.InputTokensDetails)
				assert.Equal(t, tt.expected.InputTokensDetails.TextTokens, result.InputTokensDetails.TextTokens)
				assert.Equal(t, tt.expected.InputTokensDetails.AudioTokens, result.InputTokensDetails.AudioTokens)
				assert.Equal(t, tt.expected.InputTokensDetails.ImageTokens, result.InputTokensDetails.ImageTokens)
				assert.Equal(t, tt.expected.InputTokensDetails.CachedReadTokens, result.InputTokensDetails.CachedReadTokens)
			}

			// Check output token details
			if tt.expected.OutputTokensDetails != nil {
				require.NotNil(t, result.OutputTokensDetails)
				assert.Equal(t, tt.expected.OutputTokensDetails.TextTokens, result.OutputTokensDetails.TextTokens)
				assert.Equal(t, tt.expected.OutputTokensDetails.AudioTokens, result.OutputTokensDetails.AudioTokens)
				assert.Equal(t, tt.expected.OutputTokensDetails.ReasoningTokens, result.OutputTokensDetails.ReasoningTokens)
			}
		})
	}
}

func TestGeminiImageUsage_ThoughtsTokenCountRoundTrip(t *testing.T) {
	// Gemini reports thinking in thoughtsTokenCount, separate from candidatesTokenCount
	resp := &gemini.GenerateContentResponse{
		Candidates: []*gemini.Candidate{{Content: &gemini.Content{Parts: []*gemini.Part{
			{InlineData: &gemini.Blob{MIMEType: "image/png", Data: "aW1n"}},
		}}}},
		UsageMetadata: &gemini.GenerateContentResponseUsageMetadata{
			PromptTokenCount:     8,
			CandidatesTokenCount: 1120,
			ThoughtsTokenCount:   283,
			TotalTokenCount:      1411,
			CandidatesTokensDetails: []*gemini.ModalityTokenCount{
				{Modality: gemini.ModalityImage, TokenCount: 1120},
			},
		},
	}

	bifrostResp, bifrostErr := resp.ToBifrostImageGenerationResponse()
	require.Nil(t, bifrostErr)
	require.NotNil(t, bifrostResp.Usage)
	assert.Equal(t, 1403, bifrostResp.Usage.OutputTokens)
	require.NotNil(t, bifrostResp.Usage.OutputTokensDetails)
	assert.Equal(t, 1120, bifrostResp.Usage.OutputTokensDetails.ImageTokens)
	assert.Equal(t, 283, bifrostResp.Usage.OutputTokensDetails.ReasoningTokens)

	geminiResp, err := gemini.ToGeminiImageGenerationResponse(context.Background(), bifrostResp)
	require.NoError(t, err)
	require.NotNil(t, geminiResp.UsageMetadata)
	assert.Equal(t, int32(1120), geminiResp.UsageMetadata.CandidatesTokenCount)
	assert.Equal(t, int32(283), geminiResp.UsageMetadata.ThoughtsTokenCount)
	assert.Equal(t, int32(1411), geminiResp.UsageMetadata.TotalTokenCount)
}

// TestGeminiToolInputKeyOrderPreservation verifies that multiple parallel tool calls
// preserve the client's original key ordering after conversion to Gemini format.
func TestGeminiToolInputKeyOrderPreservation(t *testing.T) {
	bifrostReq := &schemas.BifrostChatRequest{
		Provider: schemas.Gemini,
		Model:    "gemini-2.0-flash",
		Input: []schemas.ChatMessage{
			{
				Role:    schemas.ChatMessageRoleUser,
				Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("test")},
			},
			{
				Role: schemas.ChatMessageRoleAssistant,
				ChatAssistantMessage: &schemas.ChatAssistantMessage{
					ToolCalls: []schemas.ChatAssistantMessageToolCall{
						{
							Index: 0,
							Type:  schemas.Ptr("function"),
							ID:    schemas.Ptr("toolu_001"),
							Function: schemas.ChatAssistantMessageToolCallFunction{
								Name:      schemas.Ptr("bash"),
								Arguments: `{"description":"Find references quickly","timeout":30000,"command":"grep -r auth_injector ."}`,
							},
						},
						{
							Index: 1,
							Type:  schemas.Ptr("function"),
							ID:    schemas.Ptr("toolu_002"),
							Function: schemas.ChatAssistantMessageToolCallFunction{
								Name:      schemas.Ptr("bash"),
								Arguments: `{"command":"git diff main...HEAD --stat","description":"Show diff"}`,
							},
						},
					},
				},
			},
		},
	}

	result, err := gemini.ToGeminiChatCompletionRequest(nil, bifrostReq)
	require.NoError(t, err)
	require.NotNil(t, result)

	// Collect all FunctionCall parts
	var argsList []json.RawMessage
	for _, content := range result.Contents {
		for _, part := range content.Parts {
			if part.FunctionCall != nil {
				argsList = append(argsList, part.FunctionCall.Args)
			}
		}
	}

	require.Len(t, argsList, 2, "expected 2 FunctionCall parts")

	// Block 0: keys should be description, timeout, command (NOT alphabetical)
	s0 := string(argsList[0])
	descIdx := strings.Index(s0, `"description"`)
	timeoutIdx := strings.Index(s0, `"timeout"`)
	commandIdx := strings.Index(s0, `"command"`)
	require.NotEqual(t, -1, descIdx, "block 0: missing description key in: %s", s0)
	require.NotEqual(t, -1, timeoutIdx, "block 0: missing timeout key in: %s", s0)
	require.NotEqual(t, -1, commandIdx, "block 0: missing command key in: %s", s0)
	assert.True(t, descIdx < timeoutIdx && timeoutIdx < commandIdx,
		"block 0: key order not preserved, expected description < timeout < command in: %s", s0)

	// Block 1: keys should be command, description (NOT alphabetical)
	s1 := string(argsList[1])
	commandIdx = strings.Index(s1, `"command"`)
	descIdx = strings.Index(s1, `"description"`)
	require.NotEqual(t, -1, commandIdx, "block 1: missing command key in: %s", s1)
	require.NotEqual(t, -1, descIdx, "block 1: missing description key in: %s", s1)
	assert.True(t, commandIdx < descIdx,
		"block 1: key order not preserved, expected command < description in: %s", s1)
}

// minimalChatInput returns a single user message for use in budget tests.
func minimalChatInput() []schemas.ChatMessage {
	return []schemas.ChatMessage{
		{
			Role:    schemas.ChatMessageRoleUser,
			Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("Hello")},
		},
	}
}

// TestThinkingBudgetValidation_Chat verifies that ToGeminiChatCompletionRequest
// enforces per-model thinking budget bounds when max_tokens is set explicitly.
func TestThinkingBudgetValidation_Chat(t *testing.T) {
	tests := []struct {
		name         string
		model        string
		budget       int
		wantErr      bool
		wantDisabled bool   // budget=0: expect IncludeThoughts=false
		wantDynamic  bool   // budget=-1: expect ThinkingBudget=-1
		wantBudget   *int32 // expected ThinkingBudget value when no error
		wantNoConfig bool
	}{
		// gemini-2.5-pro: valid range [128, 32768]
		{
			name:       "pro_valid_budget",
			model:      "gemini-2.5-pro",
			budget:     1000,
			wantBudget: func() *int32 { v := int32(1000); return &v }(),
		},
		{
			name:       "pro_at_minimum",
			model:      "gemini-2.5-pro",
			budget:     128,
			wantBudget: func() *int32 { v := int32(128); return &v }(),
		},
		{
			name:       "pro_at_maximum",
			model:      "gemini-2.5-pro",
			budget:     32768,
			wantBudget: func() *int32 { v := int32(32768); return &v }(),
		},
		{
			name:    "pro_below_minimum",
			model:   "gemini-2.5-pro",
			budget:  50,
			wantErr: true,
		},
		{
			name:    "pro_above_maximum",
			model:   "gemini-2.5-pro",
			budget:  40000,
			wantErr: true,
		},

		// gemini-2.5-flash: valid range [0, 24576]
		{
			name:       "flash_valid_budget",
			model:      "gemini-2.5-flash",
			budget:     5000,
			wantBudget: func() *int32 { v := int32(5000); return &v }(),
		},
		{
			name:    "flash_above_maximum",
			model:   "gemini-2.5-flash",
			budget:  30000,
			wantErr: true,
		},
		// budget=300 is valid for flash (min=0) — this is the key disambiguation test:
		// the same budget is rejected for flash-lite (min=512) but accepted for flash.
		{
			name:       "flash_budget_300_valid",
			model:      "gemini-2.5-flash",
			budget:     300,
			wantBudget: func() *int32 { v := int32(300); return &v }(),
		},

		// gemini-2.5-flash-lite: valid range [512, 24576]
		// budget=300 must be rejected here even though it passes for flash.
		{
			name:    "flash_lite_below_minimum",
			model:   "gemini-2.5-flash-lite",
			budget:  300,
			wantErr: true,
		},
		{
			name:       "flash_lite_valid_budget",
			model:      "gemini-2.5-flash-lite",
			budget:     1000,
			wantBudget: func() *int32 { v := int32(1000); return &v }(),
		},
		{
			name:    "flash_lite_above_maximum",
			model:   "gemini-2.5-flash-lite",
			budget:  30000,
			wantErr: true,
		},

		// Unknown model — no entry in thinkingBudgetRanges, validation is skipped.
		{
			name:       "unknown_model_skips_validation",
			model:      "gemini-2.0-flash-thinking",
			budget:     50, // would be rejected for pro (min=128) but unknown model is not validated
			wantBudget: func() *int32 { v := int32(50); return &v }(),
		},

		// Special values — exempt from range checks on any model.
		{
			name:         "flash_budget_zero_disables_thinking",
			model:        "gemini-2.5-flash",
			budget:       0,
			wantDisabled: true,
		},
		{
			name:         "pro_budget_zero_omits_thinking_config",
			model:        "gemini-2.5-pro",
			budget:       0,
			wantNoConfig: true,
		},
		{
			name:        "budget_minus_one_dynamic",
			model:       "gemini-2.5-flash",
			budget:      -1,
			wantDynamic: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := &schemas.BifrostChatRequest{
				Model: tt.model,
				Input: minimalChatInput(),
				Params: &schemas.ChatParameters{
					Reasoning: &schemas.ChatReasoning{
						MaxTokens: &tt.budget,
					},
				},
			}

			result, err := gemini.ToGeminiChatCompletionRequest(nil, req)

			if tt.wantErr {
				require.Error(t, err, "expected error for budget %d on model %s", tt.budget, tt.model)
				return
			}

			require.NoError(t, err)
			require.NotNil(t, result)
			if tt.wantNoConfig {
				assert.Nil(t, result.GenerationConfig.ThinkingConfig)
				return
			}
			require.NotNil(t, result.GenerationConfig.ThinkingConfig, "ThinkingConfig should be set")

			tc := result.GenerationConfig.ThinkingConfig
			switch {
			case tt.wantDisabled:
				require.NotNil(t, tc.IncludeThoughts)
				assert.False(t, *tc.IncludeThoughts, "IncludeThoughts should be false for budget=0")
				require.NotNil(t, tc.ThinkingBudget)
				assert.Equal(t, int32(0), *tc.ThinkingBudget)
			case tt.wantDynamic:
				require.NotNil(t, tc.ThinkingBudget)
				assert.Equal(t, int32(-1), *tc.ThinkingBudget)
			default:
				require.NotNil(t, tc.ThinkingBudget)
				assert.Equal(t, *tt.wantBudget, *tc.ThinkingBudget)
			}
		})
	}
}

// TestThinkingBudgetValidation_Responses verifies the same budget validation
// for the Responses API path (ToGeminiResponsesRequest).
func TestThinkingBudgetValidation_Responses(t *testing.T) {
	tests := []struct {
		name         string
		model        string
		budget       int
		wantErr      bool
		wantDisabled bool
		wantDynamic  bool
		wantBudget   *int32
		wantNoConfig bool
	}{
		// gemini-2.5-pro
		{
			name:       "pro_valid_budget",
			model:      "gemini-2.5-pro",
			budget:     2000,
			wantBudget: func() *int32 { v := int32(2000); return &v }(),
		},
		{
			name:    "pro_below_minimum",
			model:   "gemini-2.5-pro",
			budget:  100,
			wantErr: true,
		},
		{
			name:    "pro_above_maximum",
			model:   "gemini-2.5-pro",
			budget:  33000,
			wantErr: true,
		},

		// gemini-2.5-flash-lite vs gemini-2.5-flash disambiguation
		{
			name:    "flash_lite_below_minimum",
			model:   "gemini-2.5-flash-lite",
			budget:  300,
			wantErr: true,
		},
		{
			name:       "flash_budget_300_valid",
			model:      "gemini-2.5-flash",
			budget:     300,
			wantBudget: func() *int32 { v := int32(300); return &v }(),
		},

		// Special values
		{
			name:         "budget_zero_disables_thinking",
			model:        "gemini-2.5-flash",
			budget:       0,
			wantDisabled: true,
		},
		{
			name:         "pro_budget_zero_omits_thinking_config",
			model:        "gemini-2.5-pro",
			budget:       0,
			wantNoConfig: true,
		},
		{
			name:        "budget_minus_one_dynamic",
			model:       "gemini-2.5-pro",
			budget:      -1,
			wantDynamic: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := &schemas.BifrostResponsesRequest{
				Model: tt.model,
				Params: &schemas.ResponsesParameters{
					Reasoning: &schemas.ResponsesParametersReasoning{
						MaxTokens: &tt.budget,
					},
				},
			}

			result, err := gemini.ToGeminiResponsesRequest(nil, req)

			if tt.wantErr {
				require.Error(t, err, "expected error for budget %d on model %s", tt.budget, tt.model)
				return
			}

			require.NoError(t, err)
			require.NotNil(t, result)
			if tt.wantNoConfig {
				assert.Nil(t, result.GenerationConfig.ThinkingConfig)
				return
			}
			require.NotNil(t, result.GenerationConfig.ThinkingConfig, "ThinkingConfig should be set")

			tc := result.GenerationConfig.ThinkingConfig
			switch {
			case tt.wantDisabled:
				require.NotNil(t, tc.IncludeThoughts)
				assert.False(t, *tc.IncludeThoughts)
				require.NotNil(t, tc.ThinkingBudget)
				assert.Equal(t, int32(0), *tc.ThinkingBudget)
			case tt.wantDynamic:
				require.NotNil(t, tc.ThinkingBudget)
				assert.Equal(t, int32(-1), *tc.ThinkingBudget)
			default:
				require.NotNil(t, tc.ThinkingBudget)
				assert.Equal(t, *tt.wantBudget, *tc.ThinkingBudget)
			}
		})
	}
}

func TestThinkingBudgetZeroUnsupportedForProResponses(t *testing.T) {
	effortNone := "none"

	req := &schemas.BifrostResponsesRequest{
		Model: "gemini-2.5-pro",
		Params: &schemas.ResponsesParameters{
			Reasoning: &schemas.ResponsesParametersReasoning{
				Effort: &effortNone,
			},
		},
	}

	result, err := gemini.ToGeminiResponsesRequest(nil, req)

	require.NoError(t, err)
	require.NotNil(t, result)
	assert.Nil(t, result.GenerationConfig.ThinkingConfig)
}

// TestThinkingBudgetEffortUsesModelRange verifies that effort-based budget
// calculation uses the correct model-specific range, not a global default.
// In particular, gemini-2.5-flash-lite (min=512) must not use gemini-2.5-flash's
// range (min=0), which would produce budgets below the model's minimum.
func TestThinkingBudgetEffortUsesModelRange(t *testing.T) {
	effort := "low"

	t.Run("flash_lite_budget_respects_min_512", func(t *testing.T) {
		req := &schemas.BifrostChatRequest{
			Model: "gemini-2.5-flash-lite",
			Input: minimalChatInput(),
			Params: &schemas.ChatParameters{
				Reasoning: &schemas.ChatReasoning{Effort: &effort},
			},
		}
		result, err := gemini.ToGeminiChatCompletionRequest(nil, req)
		require.NoError(t, err)
		require.NotNil(t, result)
		require.NotNil(t, result.GenerationConfig.ThinkingConfig)
		require.NotNil(t, result.GenerationConfig.ThinkingConfig.ThinkingBudget)
		assert.GreaterOrEqual(t, *result.GenerationConfig.ThinkingConfig.ThinkingBudget, int32(512),
			"flash-lite effort budget must be >= model minimum 512")
	})

	t.Run("flash_budget_may_start_from_zero", func(t *testing.T) {
		req := &schemas.BifrostChatRequest{
			Model: "gemini-2.5-flash",
			Input: minimalChatInput(),
			Params: &schemas.ChatParameters{
				Reasoning: &schemas.ChatReasoning{Effort: &effort},
			},
		}
		result, err := gemini.ToGeminiChatCompletionRequest(nil, req)
		require.NoError(t, err)
		require.NotNil(t, result)
		require.NotNil(t, result.GenerationConfig.ThinkingConfig)
		require.NotNil(t, result.GenerationConfig.ThinkingConfig.ThinkingBudget)
		assert.GreaterOrEqual(t, *result.GenerationConfig.ThinkingConfig.ThinkingBudget, int32(0))
		assert.LessOrEqual(t, *result.GenerationConfig.ThinkingConfig.ThinkingBudget, int32(24576),
			"flash effort budget must not exceed model maximum 24576")
	})
}

// TestThinkingLevelFromEffort covers the effort → thinkingLevel mapping on
// Gemini 3+. Pro accepts low/high only, so minimal and medium fold onto them;
// other models also accept minimal.
func TestThinkingLevelFromEffort(t *testing.T) {
	tests := []struct {
		model  string
		effort string
		want   string
	}{
		{"gemini-3-pro-preview", "minimal", "low"},
		{"gemini-3-pro-preview", "low", "low"},
		{"gemini-3-pro-preview", "medium", "high"},
		{"gemini-3-pro-preview", "high", "high"},
		{"gemini-3-pro-preview", "xhigh", "high"},
		{"gemini-3-pro-preview", "max", "high"},
		{"gemini-3-flash-preview", "minimal", "minimal"},
		{"gemini-3-flash-preview", "low", "low"},
		{"gemini-3-flash-preview", "medium", "medium"},
		{"gemini-3-flash-preview", "high", "high"},
		{"gemini-3-flash-preview", "xhigh", "high"},
		{"gemini-3-flash-preview", "max", "high"},
	}

	for _, tt := range tests {
		t.Run(tt.model+"_"+tt.effort, func(t *testing.T) {
			req := &schemas.BifrostChatRequest{
				Model: tt.model,
				Input: minimalChatInput(),
				Params: &schemas.ChatParameters{
					Reasoning: &schemas.ChatReasoning{Effort: &tt.effort},
				},
			}
			result, err := gemini.ToGeminiChatCompletionRequest(nil, req)
			require.NoError(t, err)
			require.NotNil(t, result.GenerationConfig.ThinkingConfig)
			require.NotNil(t, result.GenerationConfig.ThinkingConfig.ThinkingLevel)
			assert.Equal(t, tt.want, *result.GenerationConfig.ThinkingConfig.ThinkingLevel)
			assert.Nil(t, result.GenerationConfig.ThinkingConfig.ThinkingBudget)
		})
	}
}

// TestThinkingConfigResolvesPerProvider verifies capability lookups carry the
// request's provider, so a Vertex request reads the vertex_ai row instead of the
// Gemini one. The datasheet keys these separately and the rows can disagree.
func TestThinkingConfigResolvesPerProvider(t *testing.T) {
	const model = "gemini-capability-probe"
	schemas.SetCapabilityResolver(func(provider schemas.ModelProvider, m string) *schemas.ModelCapabilities {
		if m != model || provider != schemas.Vertex {
			return nil
		}
		return &schemas.ModelCapabilities{SupportsReasoning: new(true)}
	})
	t.Cleanup(func() { schemas.SetCapabilityResolver(nil) })

	effort := "low"
	for _, tt := range []struct {
		provider     schemas.ModelProvider
		wantThinking bool
	}{
		{schemas.Gemini, false},
		{schemas.Vertex, true},
	} {
		t.Run(string(tt.provider), func(t *testing.T) {
			req := &schemas.BifrostChatRequest{
				Provider: tt.provider,
				Model:    model,
				Input:    minimalChatInput(),
				Params: &schemas.ChatParameters{
					Reasoning: &schemas.ChatReasoning{Effort: &effort},
				},
			}
			result, err := gemini.ToGeminiChatCompletionRequest(nil, req)
			require.NoError(t, err)
			if tt.wantThinking {
				assert.NotNil(t, result.GenerationConfig.ThinkingConfig)
			} else {
				assert.Nil(t, result.GenerationConfig.ThinkingConfig)
			}
		})
	}
}

// TestGemini3CapabilityGatesReadDatasheet covers the three model gates that used
// to be Gemini-3 name checks. Each subtest pins a 2.5-era model, which the name
// fallback answers false, and asserts the datasheet record flips it. The
// fallback side is covered by TestStructuredOutputWithToolsConflict,
// TestThinkingLevelFromEffort and TestMultimodalFunctionResponse_RoundTrip.
func TestGemini3CapabilityGatesReadDatasheet(t *testing.T) {
	const model = "gemini-2.5-flash"

	withCaps := func(t *testing.T, record *schemas.ModelCapabilities) {
		schemas.SetCapabilityResolver(func(_ schemas.ModelProvider, m string) *schemas.ModelCapabilities {
			if m != model {
				return nil
			}
			return record
		})
		t.Cleanup(func() { schemas.SetCapabilityResolver(nil) })
	}

	t.Run("effort_control_selects_thinking_level", func(t *testing.T) {
		withCaps(t, &schemas.ModelCapabilities{
			SupportsReasoning:     new(true),
			ReasoningEffortLevels: []string{"low", "high"},
		})

		effort := "low"
		result, err := gemini.ToGeminiChatCompletionRequest(nil, &schemas.BifrostChatRequest{
			Model: model,
			Input: minimalChatInput(),
			Params: &schemas.ChatParameters{
				Reasoning: &schemas.ChatReasoning{Effort: &effort},
			},
		})
		require.NoError(t, err)
		require.NotNil(t, result.GenerationConfig.ThinkingConfig)
		require.NotNil(t, result.GenerationConfig.ThinkingConfig.ThinkingLevel)
		assert.Equal(t, "low", *result.GenerationConfig.ThinkingConfig.ThinkingLevel)
		assert.Nil(t, result.GenerationConfig.ThinkingConfig.ThinkingBudget,
			"an effort control must send thinkingLevel rather than convert to a budget")
	})

	t.Run("response_schema_survives_alongside_tools", func(t *testing.T) {
		withCaps(t, &schemas.ModelCapabilities{SupportsResponseSchemaWithTools: new(true)})

		result, err := gemini.ToGeminiChatCompletionRequest(nil, &schemas.BifrostChatRequest{
			Model: model,
			Input: minimalChatInput(),
			Params: &schemas.ChatParameters{
				Tools: []schemas.ChatTool{{
					Type: schemas.ChatToolTypeFunction,
					Function: &schemas.ChatToolFunction{
						Name:       "get_weather",
						Parameters: &schemas.ToolFunctionParameters{Type: "object"},
					},
				}},
				ResponseFormat: schemas.Ptr[interface{}](map[string]interface{}{"type": "json_object"}),
			},
		})
		require.NoError(t, err)
		assert.Equal(t, "application/json", result.GenerationConfig.ResponseMIMEType)
		assert.NotEmpty(t, result.Tools)
	})

	t.Run("multimodal_tool_output_keeps_media_parts", func(t *testing.T) {
		withCaps(t, &schemas.ModelCapabilities{SupportsMultimodalToolOutput: new(true)})

		result, err := gemini.ToGeminiResponsesRequest(nil, &schemas.BifrostResponsesRequest{
			Model: model,
			Input: multimodalToolOutputInput(),
		})
		require.NoError(t, err)
		assert.NotEmpty(t, mediaPartsInFunctionResponse(result),
			"media blocks must ride along as functionResponse.parts when the model supports them")
	})

	t.Run("multimodal_tool_output_drops_media_when_unsupported", func(t *testing.T) {
		withCaps(t, &schemas.ModelCapabilities{SupportsMultimodalToolOutput: new(false)})

		result, err := gemini.ToGeminiResponsesRequest(nil, &schemas.BifrostResponsesRequest{
			Model: model,
			Input: multimodalToolOutputInput(),
		})
		require.NoError(t, err)
		assert.Empty(t, mediaPartsInFunctionResponse(result),
			"media blocks must be dropped rather than sent to a model that rejects them")
	})
}

// multimodalToolOutputInput builds a function_call_output carrying one text and
// one image block, the shape the multimodal tool-output gate acts on.
func multimodalToolOutputInput() []schemas.ResponsesMessage {
	const redPNG = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAAC0lEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg=="
	return []schemas.ResponsesMessage{{
		Type: schemas.Ptr(schemas.ResponsesMessageTypeFunctionCallOutput),
		ResponsesToolMessage: &schemas.ResponsesToolMessage{
			CallID: schemas.Ptr("c1"),
			Name:   schemas.Ptr("read_file"),
			Output: &schemas.ResponsesToolMessageOutputStruct{
				ResponsesFunctionToolCallOutputBlocks: []schemas.ResponsesMessageContentBlock{
					{
						Type: schemas.ResponsesInputMessageContentBlockTypeText,
						Text: schemas.Ptr("result:"),
					},
					{
						Type: schemas.ResponsesInputMessageContentBlockTypeImage,
						ResponsesInputMessageContentBlockImage: &schemas.ResponsesInputMessageContentBlockImage{
							ImageURL: schemas.Ptr("data:image/png;base64," + redPNG),
						},
					},
				},
			},
		},
	}}
}

// mediaPartsInFunctionResponse returns the media parts hanging off the first
// functionResponse in the request.
func mediaPartsInFunctionResponse(req *gemini.GeminiGenerationRequest) []*gemini.Part {
	for _, content := range req.Contents {
		for _, part := range content.Parts {
			if part.FunctionResponse != nil {
				return part.FunctionResponse.Parts
			}
		}
	}
	return nil
}

// Regression: GenAI /generateContent path must not turn thinkingLevel into a derived
// thinkingBudget (which changes Gemini 3.x behavior). Inbound should set effort only;
// outbound for Gemini 3+ should emit thinkingLevel again.
func TestGenAIThinkingLevel_RoundTripPreservesLevelNotBudget(t *testing.T) {
	level := "MiNiMaL"
	geminiReq := &gemini.GeminiGenerationRequest{
		Model: "gemini-3-flash-preview",
		GenerationConfig: gemini.GenerationConfig{
			ThinkingConfig: &gemini.GenerationConfigThinkingConfig{
				IncludeThoughts: schemas.Ptr(true),
				ThinkingLevel:   &level,
			},
		},
	}

	bifrostCtx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	bifrostReq := geminiReq.ToBifrostResponsesRequest(bifrostCtx)
	require.NotNil(t, bifrostReq.Params)
	require.NotNil(t, bifrostReq.Params.Reasoning)
	require.NotNil(t, bifrostReq.Params.Reasoning.Effort)
	assert.Equal(t, "minimal", *bifrostReq.Params.Reasoning.Effort)
	assert.Nil(t, bifrostReq.Params.Reasoning.MaxTokens, "thinkingLevel must not populate reasoning max_tokens")

	roundTrip, err := gemini.ToGeminiResponsesRequest(nil, bifrostReq)
	require.NoError(t, err)
	require.NotNil(t, roundTrip)
	require.NotNil(t, roundTrip.GenerationConfig.ThinkingConfig)
	tc := roundTrip.GenerationConfig.ThinkingConfig
	require.NotNil(t, tc.ThinkingLevel)
	assert.Equal(t, "minimal", *tc.ThinkingLevel)
	assert.Nil(t, tc.ThinkingBudget, "round-trip must not synthesize thinkingBudget from level-only config")
}

// Regression: generationConfig.mediaResolution must survive Gemini → Bifrost → Gemini on the
// GenAI generateContent path. It used to be dropped, so image token counts ignored the field.
func TestGenAIMediaResolution_PreservedThroughBifrostRoundTrip(t *testing.T) {
	geminiReq := &gemini.GeminiGenerationRequest{
		Model: "gemini-2.5-flash",
		GenerationConfig: gemini.GenerationConfig{
			MediaResolution: "MEDIA_RESOLUTION_LOW",
		},
	}

	bifrostCtx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	bifrostReq := geminiReq.ToBifrostResponsesRequest(bifrostCtx)
	require.NotNil(t, bifrostReq.Params)
	assert.Equal(t, "MEDIA_RESOLUTION_LOW", bifrostReq.Params.ExtraParams["media_resolution"])

	roundTrip, err := gemini.ToGeminiResponsesRequest(nil, bifrostReq)
	require.NoError(t, err)
	require.NotNil(t, roundTrip)
	assert.Equal(t, "MEDIA_RESOLUTION_LOW", roundTrip.GenerationConfig.MediaResolution,
		"mediaResolution must round-trip into the outbound generationConfig")
}

// --- per-part mediaResolution ---------------------------------------------------------------
//
// Google models media resolution twice: once request-wide on generationConfig (covered above) and
// once per Part (Vertex AI v1 Part field 12, outside the data/metadata oneofs; Gemini 3+ only).
// The per-part value overrides the request-level one for that part, so dropping it silently
// downgrades image/PDF tokenization. Bifrost's Part had no such field, and Part.UnmarshalJSON
// decodes into a closed alias, so the key was discarded before any conversion ran.

const testPixelJPEG = "/9j/4AAQSkZJRg=="

func geminiImagePartRequest(mr *gemini.PartMediaResolution) *gemini.GeminiGenerationRequest {
	return &gemini.GeminiGenerationRequest{
		Model: "gemini-3.1-flash-lite",
		Contents: []gemini.Content{{
			Role: "user",
			Parts: []*gemini.Part{
				{Text: "what is in this image?"},
				{
					InlineData:      &gemini.Blob{MIMEType: "image/jpeg", Data: testPixelJPEG},
					MediaResolution: mr,
				},
			},
		}},
	}
}

// roundTripGeminiRequest runs the full /genai conversion: Gemini → Bifrost → Gemini.
func roundTripGeminiRequest(t *testing.T, req *gemini.GeminiGenerationRequest) *gemini.GeminiGenerationRequest {
	t.Helper()
	bifrostCtx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	bifrostReq := req.ToBifrostResponsesRequest(bifrostCtx)
	require.NotNil(t, bifrostReq)
	out, err := gemini.ToGeminiResponsesRequest(nil, bifrostReq)
	require.NoError(t, err)
	require.NotNil(t, out)
	return out
}

// findPartWithMediaResolution returns the first part carrying a media resolution.
func findPartWithMediaResolution(req *gemini.GeminiGenerationRequest) *gemini.PartMediaResolution {
	for _, c := range req.Contents {
		for _, p := range c.Parts {
			if p != nil && p.MediaResolution != nil {
				return p.MediaResolution
			}
		}
	}
	return nil
}

// Regression: a per-part mediaResolution on an inline image must survive Gemini → Bifrost → Gemini.
// It used to be dropped at Part.UnmarshalJSON, so image tokens were billed at the model default
// (~21k instead of ~22.1k for MEDIA_RESOLUTION_ULTRA_HIGH).
func TestGenAIPartMediaResolution_PreservedThroughBifrostRoundTrip(t *testing.T) {
	req := geminiImagePartRequest(&gemini.PartMediaResolution{Level: "MEDIA_RESOLUTION_ULTRA_HIGH"})

	got := findPartWithMediaResolution(roundTripGeminiRequest(t, req))
	require.NotNil(t, got, "per-part mediaResolution must survive the round trip")
	assert.Equal(t, "MEDIA_RESOLUTION_ULTRA_HIGH", got.Level)
	assert.Nil(t, got.NumTokens, "numTokens must stay unset when the caller omitted it")
}

// numTokens is Gemini-API-only (Vertex v1's nested message carries level alone), but when a caller
// sends it we must pass it through rather than normalize it away.
func TestGenAIPartMediaResolution_NumTokensRoundTrips(t *testing.T) {
	numTokens := int32(512)
	req := geminiImagePartRequest(&gemini.PartMediaResolution{NumTokens: &numTokens})

	got := findPartWithMediaResolution(roundTripGeminiRequest(t, req))
	require.NotNil(t, got)
	require.NotNil(t, got.NumTokens)
	assert.Equal(t, int32(512), *got.NumTokens)
}

// "Omitted settings should remain omitted": a part without a media resolution must not grow one,
// and must not emit an empty mediaResolution object on the wire.
func TestGenAIPartMediaResolution_OmittedStaysOmitted(t *testing.T) {
	out := roundTripGeminiRequest(t, geminiImagePartRequest(nil))
	assert.Nil(t, findPartWithMediaResolution(out), "no part may gain a media resolution")

	encoded, err := sonic.Marshal(out.Contents)
	require.NoError(t, err)
	assert.NotContains(t, string(encoded), "mediaResolution",
		"an unset media resolution must not be serialized")
}

// Google's own REST example uses the snake_case key, and the google-genai SDK emits snake_case
// inside functionResponse.parts, so Part must accept both spellings — camelCase winning when both
// are present, matching the existing inlineData/fileData and generationConfig precedence.
func TestGenAIPartMediaResolution_AcceptsSnakeCaseKey(t *testing.T) {
	t.Run("snake_case only", func(t *testing.T) {
		var part gemini.Part
		require.NoError(t, sonic.Unmarshal([]byte(
			`{"inline_data":{"mime_type":"image/jpeg","data":"`+testPixelJPEG+`"},`+
				`"media_resolution":{"level":"MEDIA_RESOLUTION_HIGH"}}`), &part))
		require.NotNil(t, part.MediaResolution)
		assert.Equal(t, "MEDIA_RESOLUTION_HIGH", part.MediaResolution.Level)
	})

	t.Run("camelCase wins over snake_case", func(t *testing.T) {
		var part gemini.Part
		require.NoError(t, sonic.Unmarshal([]byte(
			`{"text":"hi","mediaResolution":{"level":"MEDIA_RESOLUTION_LOW"},`+
				`"media_resolution":{"level":"MEDIA_RESOLUTION_ULTRA_HIGH"}}`), &part))
		require.NotNil(t, part.MediaResolution)
		assert.Equal(t, "MEDIA_RESOLUTION_LOW", part.MediaResolution.Level)
	})

	t.Run("num_tokens snake_case", func(t *testing.T) {
		var part gemini.Part
		require.NoError(t, sonic.Unmarshal([]byte(
			`{"text":"hi","mediaResolution":{"num_tokens":256}}`), &part))
		require.NotNil(t, part.MediaResolution)
		require.NotNil(t, part.MediaResolution.NumTokens)
		assert.Equal(t, int32(256), *part.MediaResolution.NumTokens)
	})

	t.Run("marshals back as camelCase", func(t *testing.T) {
		numTokens := int32(256)
		encoded, err := sonic.Marshal(gemini.Part{
			Text:            "hi",
			MediaResolution: &gemini.PartMediaResolution{Level: "MEDIA_RESOLUTION_LOW", NumTokens: &numTokens},
		})
		require.NoError(t, err)
		assert.Contains(t, string(encoded), `"mediaResolution":{"level":"MEDIA_RESOLUTION_LOW","numTokens":256}`)
	})
}

// Regression: videoMetadata offsets are protobuf Durations, sent as "60s" by Google's SDKs and as
// {"seconds":60} in the Vertex REST reference. Typed as time.Duration they failed to decode (/genai
// answered 400 "Invalid JSON") and would have re-encoded as nanosecond integers.
func TestGenAIPartVideoMetadata_OffsetsPassThroughInBothForms(t *testing.T) {
	t.Run("string form from the reported request", func(t *testing.T) {
		var req gemini.GeminiGenerationRequest
		require.NoError(t, sonic.Unmarshal([]byte(`{"contents":[{"role":"user","parts":[`+
			`{"fileData":{"fileUri":"https://www.youtube.com/watch?v=abc","mimeType":"video/*"},`+
			`"videoMetadata":{"startOffset":"60s","endOffset":"120s"}},`+
			`{"text":"Transcribe this clip verbatim."}]}],"generationConfig":{"maxOutputTokens":2000}}`), &req))

		encoded, err := sonic.Marshal(req.Contents)
		require.NoError(t, err)
		assert.Contains(t, string(encoded), `"startOffset":"60s"`)
		assert.Contains(t, string(encoded), `"endOffset":"120s"`)
	})

	t.Run("fractional seconds and fps are kept verbatim", func(t *testing.T) {
		var part gemini.Part
		require.NoError(t, sonic.Unmarshal([]byte(
			`{"fileData":{"fileUri":"gs://b/clip.mp4","mimeType":"video/mp4"},`+
				`"videoMetadata":{"startOffset":"1.5s","endOffset":"10.25s","fps":2.5}}`), &part))

		encoded, err := sonic.Marshal(part)
		require.NoError(t, err)
		assert.Contains(t, string(encoded), `"startOffset":"1.5s"`)
		assert.Contains(t, string(encoded), `"endOffset":"10.25s"`)
		assert.Contains(t, string(encoded), `"fps":2.5`)
	})

	t.Run("object form from the Vertex reference", func(t *testing.T) {
		var part gemini.Part
		require.NoError(t, sonic.Unmarshal([]byte(
			`{"fileData":{"fileUri":"gs://b/clip.mp4","mimeType":"video/mp4"},`+
				`"videoMetadata":{"startOffset":{"seconds":60},"endOffset":{"seconds":70,"nanos":500000000}}}`), &part))

		encoded, err := sonic.Marshal(part)
		require.NoError(t, err)
		assert.Contains(t, string(encoded), `"startOffset":{"seconds":60}`)
		assert.Contains(t, string(encoded), `"endOffset":{"seconds":70,"nanos":500000000}`)
	})

	// The decoder reuses the offset for a repeated key, so an earlier object must not outlive a later string.
	t.Run("a repeated offset key keeps the last value", func(t *testing.T) {
		const youtube = `{"fileData":{"fileUri":"https://www.youtube.com/watch?v=abc","mimeType":"video/*"},`
		for _, c := range []struct{ offsets, want string }{
			{`"startOffset":{"seconds":1},"startOffset":"5s"`, `"startOffset":"5s"`},
			{`"startOffset":"5s","startOffset":{"seconds":1}`, `"startOffset":{"seconds":1}`},
		} {
			var part gemini.Part
			require.NoError(t, sonic.Unmarshal([]byte(youtube+`"videoMetadata":{`+c.offsets+`}}`), &part))
			encoded, err := sonic.Marshal(part)
			require.NoError(t, err)
			assert.Contains(t, string(encoded), c.want, "re-emitted for %s", c.offsets)

			out := roundTripGeminiJSON(t, `{"contents":[{"role":"user","parts":[`+youtube+`"videoMetadata":{`+c.offsets+`}}]}]}`)
			want := `"startOffset":"5s"`
			if strings.Contains(c.want, "seconds") {
				want = `"startOffset":"1s"`
			}
			assert.Contains(t, out, want, "through Bifrost for %s", c.offsets)
		}
	})
}

// roundTripGeminiJSON runs a raw /genai body through Gemini → Bifrost → Gemini and returns the
// outgoing contents as JSON.
func roundTripGeminiJSON(t *testing.T, body string) string {
	t.Helper()
	var req gemini.GeminiGenerationRequest
	require.NoError(t, sonic.Unmarshal([]byte(body), &req))
	encoded, err := sonic.Marshal(roundTripGeminiRequest(t, &req).Contents)
	require.NoError(t, err)
	return string(encoded)
}

// Regression: a /genai YouTube fileData sent without mimeType reached Vertex typeless, and Vertex
// rejects that ("empty mimeType parameter in fileData") while the Gemini API infers it.
func TestGenAIYouTubeFileDataWithoutMimeType_GetsVideoMIME(t *testing.T) {
	out := roundTripGeminiJSON(t, `{"contents":[{"role":"user","parts":[`+
		`{"fileData":{"fileUri":"https://www.youtube.com/watch?v=abc"}},{"text":"describe"}]}]}`)
	assert.Contains(t, out, `"mimeType":"video/mp4"`)
}

// Regression: videoMetadata decoded on /genai but had no carrier on the Bifrost block, so the
// clip range and frame rate were dropped and Google billed and answered on the whole video.
func TestGenAIPartVideoMetadata_PreservedThroughBifrostRoundTrip(t *testing.T) {
	const youtube = `{"fileData":{"fileUri":"https://www.youtube.com/watch?v=abc","mimeType":"video/*"},`

	t.Run("string offsets and fps on a fileData part", func(t *testing.T) {
		out := roundTripGeminiJSON(t, `{"contents":[{"role":"user","parts":[`+youtube+
			`"videoMetadata":{"startOffset":"2s","endOffset":"12s","fps":2}},{"text":"describe"}]}]}`)
		assert.Contains(t, out, `"startOffset":"2s"`)
		assert.Contains(t, out, `"endOffset":"12s"`)
		assert.Contains(t, out, `"fps":2`)
		assert.Equal(t, 1, strings.Count(out, "videoMetadata"), "only the video part may carry videoMetadata: %s", out)
	})

	t.Run("object offsets arrive as the equivalent string", func(t *testing.T) {
		out := roundTripGeminiJSON(t, `{"contents":[{"role":"user","parts":[`+youtube+
			`"videoMetadata":{"startOffset":{"seconds":2,"nanos":500000000},"endOffset":{"seconds":12}}}]}]}`)
		assert.Contains(t, out, `"startOffset":"2.5s"`)
		assert.Contains(t, out, `"endOffset":"12s"`)
	})

	t.Run("inline video part", func(t *testing.T) {
		out := roundTripGeminiJSON(t, `{"contents":[{"role":"user","parts":[`+
			`{"inlineData":{"mimeType":"video/mp4","data":"AAAAIGZ0eXBpc29t"},"videoMetadata":{"startOffset":"1.5s"}}]}]}`)
		assert.Contains(t, out, `"startOffset":"1.5s"`)
	})

	t.Run("omitted stays omitted", func(t *testing.T) {
		out := roundTripGeminiJSON(t, `{"contents":[{"role":"user","parts":[`+youtube[:len(youtube)-1]+`}]}]}`)
		assert.NotContains(t, out, "videoMetadata")
	})
}

// /v1/responses and the Go SDK enter at the Bifrost block, so video_metadata sent there must
// reach Gemini as Part.videoMetadata.
func TestResponsesVideoMetadata_ReachesGeminiPart(t *testing.T) {
	var input []schemas.ResponsesMessage
	require.NoError(t, sonic.Unmarshal([]byte(`[{"role":"user","content":[`+
		`{"type":"input_file","file_url":"https://www.youtube.com/watch?v=abc","file_type":"video/mp4",`+
		`"video_metadata":{"fps":1.5,"start_offset":"2s","end_offset":"12s"}},`+
		`{"type":"input_text","text":"describe","video_metadata":{"start_offset":"2s"}}]}]`), &input))

	out, err := gemini.ToGeminiResponsesRequest(nil, &schemas.BifrostResponsesRequest{Model: "gemini-2.5-flash", Input: input})
	require.NoError(t, err)
	encoded, err := sonic.Marshal(out.Contents)
	require.NoError(t, err)
	assert.Contains(t, string(encoded), `"startOffset":"2s"`)
	assert.Contains(t, string(encoded), `"endOffset":"12s"`)
	assert.Contains(t, string(encoded), `"fps":1.5`)
	assert.Equal(t, 1, strings.Count(string(encoded), "videoMetadata"), "a text part must not carry videoMetadata: %s", encoded)
}

// Per-part media resolution applies to PDFs and file URIs too, not just inline images. Those take
// different branches of the Gemini↔Bifrost part conversion (File block rather than Image block),
// so each needs its own coverage.
func TestGenAIPartMediaResolution_NonImageParts(t *testing.T) {
	t.Run("inline pdf", func(t *testing.T) {
		req := &gemini.GeminiGenerationRequest{
			Model: "gemini-3.1-flash-lite",
			Contents: []gemini.Content{{Role: "user", Parts: []*gemini.Part{{
				InlineData:      &gemini.Blob{MIMEType: "application/pdf", Data: "JVBERi0xLjQK"},
				MediaResolution: &gemini.PartMediaResolution{Level: "MEDIA_RESOLUTION_HIGH"},
			}}}},
		}
		got := findPartWithMediaResolution(roundTripGeminiRequest(t, req))
		require.NotNil(t, got, "media resolution must survive on an inline PDF part")
		assert.Equal(t, "MEDIA_RESOLUTION_HIGH", got.Level)
	})

	t.Run("file uri", func(t *testing.T) {
		req := &gemini.GeminiGenerationRequest{
			Model: "gemini-3.1-flash-lite",
			Contents: []gemini.Content{{Role: "user", Parts: []*gemini.Part{{
				FileData:        &gemini.FileData{MIMEType: "image/png", FileURI: "https://example.com/a.png"},
				MediaResolution: &gemini.PartMediaResolution{Level: "MEDIA_RESOLUTION_MEDIUM"},
			}}}},
		}
		got := findPartWithMediaResolution(roundTripGeminiRequest(t, req))
		require.NotNil(t, got, "media resolution must survive on a fileData part")
		assert.Equal(t, "MEDIA_RESOLUTION_MEDIUM", got.Level)
	})
}

// Retry/fallback guarantee. Unlike generationConfig.mediaResolution — which is tunnelled through the
// shared ExtraParams map and was consumed by the first attempt (#7138) — the per-part value lives on
// a typed field that is read, never popped. Converting the same Bifrost request repeatedly, as a
// retry or a provider fallback does, must yield the identical media resolution every time.
func TestGenAIPartMediaResolution_StableAcrossRepeatedConversions(t *testing.T) {
	bifrostCtx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	bifrostReq := geminiImagePartRequest(
		&gemini.PartMediaResolution{Level: "MEDIA_RESOLUTION_ULTRA_HIGH"}).ToBifrostResponsesRequest(bifrostCtx)

	for attempt := 1; attempt <= 3; attempt++ {
		out, err := gemini.ToGeminiResponsesRequest(nil, bifrostReq)
		require.NoError(t, err, "attempt %d", attempt)
		got := findPartWithMediaResolution(out)
		require.NotNil(t, got, "attempt %d lost the per-part media resolution", attempt)
		assert.Equal(t, "MEDIA_RESOLUTION_ULTRA_HIGH", got.Level, "attempt %d", attempt)
	}
}

// Regression: MAX_TOKENS from Gemini must survive Gemini → Bifrost → Gemini on the GenAI path
// (StopReason used to be dropped, so clients saw STOP instead of MAX_TOKENS).
func TestGenAIFinishReasonMaxTokens_PersistsThroughBifrostRoundTrip(t *testing.T) {
	geminiResp := &gemini.GenerateContentResponse{
		ModelVersion: "gemini-2.5-flash",
		Candidates: []*gemini.Candidate{
			{
				Index:        0,
				FinishReason: gemini.FinishReasonMaxTokens,
				Content: &gemini.Content{
					Role: "model",
					Parts: []*gemini.Part{
						{Text: "partial essay..."},
					},
				},
			},
		},
	}

	bifrostResp := geminiResp.ToResponsesBifrostResponsesResponse()
	require.NotNil(t, bifrostResp)
	require.NotNil(t, bifrostResp.StopReason)
	assert.Equal(t, "length", *bifrostResp.StopReason)

	out := gemini.ToGeminiResponsesResponse(bifrostResp)
	require.NotNil(t, out)
	require.Len(t, out.Candidates, 1)
	assert.Equal(t, gemini.FinishReasonMaxTokens, out.Candidates[0].FinishReason)
}

// Regression: candidates[0].safetyRatings, candidates[0].avgLogprobs, and the native
// responseId must survive Gemini/Vertex → Bifrost → Gemini on the GenAI generateContent
// path. These fields have no home in Bifrost's OpenAI-shaped Responses schema, so they
// must be preserved via ProviderExtraFields rather than silently dropped.
// See https://github.com/maximhq/bifrost/issues/5843
func TestGenAISafetyRatingsAvgLogprobsResponseID_PersistThroughBifrostRoundTrip(t *testing.T) {
	geminiResp := &gemini.GenerateContentResponse{
		ResponseID:   "abcd1234",
		ModelVersion: "gemini-2.5-flash",
		Candidates: []*gemini.Candidate{
			{
				Index:        0,
				FinishReason: gemini.FinishReasonStop,
				AvgLogprobs:  -0.1234,
				Content: &gemini.Content{
					Role: "model",
					Parts: []*gemini.Part{
						{Text: "hello there"},
					},
				},
				SafetyRatings: []*gemini.SafetyRating{
					{
						Category:    "HARM_CATEGORY_HARASSMENT",
						Probability: "NEGLIGIBLE",
					},
					{
						Category:    "HARM_CATEGORY_DANGEROUS_CONTENT",
						Probability: "LOW",
						Blocked:     false,
					},
				},
			},
		},
	}

	bifrostResp := geminiResp.ToResponsesBifrostResponsesResponse()
	require.NotNil(t, bifrostResp)
	require.NotNil(t, bifrostResp.ProviderExtraFields, "safetyRatings/avgLogprobs/responseId must be captured in ProviderExtraFields since Bifrost's Responses schema has no field for them")
	assert.Equal(t, "abcd1234", bifrostResp.ProviderExtraFields["responseId"])
	assert.NotNil(t, bifrostResp.ProviderExtraFields["safetyRatings"])
	assert.Equal(t, -0.1234, bifrostResp.ProviderExtraFields["avgLogprobs"])

	out := gemini.ToGeminiResponsesResponse(bifrostResp)
	require.NotNil(t, out)
	require.Len(t, out.Candidates, 1)

	assert.Equal(t, "abcd1234", out.ResponseID, "native responseId must be restored, not the synthesized resp_... internal ID")
	assert.InDelta(t, -0.1234, out.Candidates[0].AvgLogprobs, 0.0001)
	require.Len(t, out.Candidates[0].SafetyRatings, 2)
	assert.Equal(t, "HARM_CATEGORY_HARASSMENT", out.Candidates[0].SafetyRatings[0].Category)
	assert.Equal(t, "NEGLIGIBLE", out.Candidates[0].SafetyRatings[0].Probability)
	assert.Equal(t, "HARM_CATEGORY_DANGEROUS_CONTENT", out.Candidates[0].SafetyRatings[1].Category)
	assert.Equal(t, "LOW", out.Candidates[0].SafetyRatings[1].Probability)
}

// Regression: a /genai generateContent call with candidateCount=2 and responseLogprobs
// must come back with both candidates and the logprobsResult. The Responses schema has
// one output and no logprobsResult field, so the extra candidates and the first
// candidate's logprobsResult ride on ProviderExtraFields and are restored verbatim on the
// GenAI egress, instead of the second candidate's text being merged into the first.
func TestGenAIMultipleCandidatesAndLogprobsResult_PersistThroughBifrostRoundTrip(t *testing.T) {
	logprobs := &gemini.LogprobsResult{
		ChosenCandidates: []*gemini.LogprobsResultCandidate{{Token: "Red", LogProbability: -0.5}},
	}
	geminiResp := &gemini.GenerateContentResponse{
		ModelVersion: "gemini-2.5-flash",
		Candidates: []*gemini.Candidate{
			{
				Index:          0,
				FinishReason:   gemini.FinishReasonStop,
				LogprobsResult: logprobs,
				Content:        &gemini.Content{Role: "model", Parts: []*gemini.Part{{Text: "Red"}}},
			},
			{
				Index:        1,
				FinishReason: gemini.FinishReasonStop,
				Content:      &gemini.Content{Role: "model", Parts: []*gemini.Part{{Text: "Blue"}}},
			},
		},
	}

	bifrostResp := geminiResp.ToResponsesBifrostResponsesResponse()
	require.NotNil(t, bifrostResp)
	// The neutral output describes the first candidate only.
	require.Len(t, bifrostResp.Output, 1)

	out := gemini.ToGeminiResponsesResponse(bifrostResp)
	require.NotNil(t, out)
	require.Len(t, out.Candidates, 2, "both candidates must reach the GenAI client")
	require.Len(t, out.Candidates[0].Content.Parts, 1)
	assert.Equal(t, "Red", out.Candidates[0].Content.Parts[0].Text)
	assert.Equal(t, int32(0), out.Candidates[0].Index)
	require.NotNil(t, out.Candidates[0].LogprobsResult)
	assert.Equal(t, "Red", out.Candidates[0].LogprobsResult.ChosenCandidates[0].Token)
	require.Len(t, out.Candidates[1].Content.Parts, 1)
	assert.Equal(t, "Blue", out.Candidates[1].Content.Parts[0].Text)
	assert.Equal(t, int32(1), out.Candidates[1].Index)
}

// Regression: when the first candidate stops on an error finish reason (SAFETY) the
// Responses conversion fails the response early, and the further candidates must still
// ride along so the GenAI egress returns them; a blocked first candidate does not mean
// the others were blocked.
func TestGenAIAdditionalCandidatesSurviveFailedFirstCandidate(t *testing.T) {
	geminiResp := &gemini.GenerateContentResponse{
		ModelVersion: "gemini-2.5-flash",
		Candidates: []*gemini.Candidate{
			{Index: 0, FinishReason: gemini.FinishReasonSafety},
			{
				Index:        1,
				FinishReason: gemini.FinishReasonStop,
				Content:      &gemini.Content{Role: "model", Parts: []*gemini.Part{{Text: "Blue"}}},
			},
		},
	}

	bifrostResp := geminiResp.ToResponsesBifrostResponsesResponse()
	require.NotNil(t, bifrostResp)
	require.NotNil(t, bifrostResp.Status)
	assert.Equal(t, "failed", *bifrostResp.Status)

	out := gemini.ToGeminiResponsesResponse(bifrostResp)
	require.NotNil(t, out)
	require.Len(t, out.Candidates, 2, "the candidate after a SAFETY-blocked first candidate must reach the GenAI client")
	assert.Equal(t, gemini.FinishReasonSafety, out.Candidates[0].FinishReason)
	require.NotNil(t, out.Candidates[1].Content)
	require.Len(t, out.Candidates[1].Content.Parts, 1)
	assert.Equal(t, "Blue", out.Candidates[1].Content.Parts[0].Text)
	assert.Equal(t, int32(1), out.Candidates[1].Index)
}

// Regression: GenAI usageMetadata modality details must include tokenCount even when zero.
// Some clients (e.g. @ai-sdk/google) validate tokenCount as required and reject missing fields.
func TestGenAIUsageMetadata_IncludesZeroTokenCountInModalityDetails(t *testing.T) {
	bifrostResp := &schemas.BifrostResponsesResponse{
		Model: "google/gemini-2.5-flash",
		Usage: &schemas.ResponsesResponseUsage{
			InputTokens:  0,
			OutputTokens: 0,
			TotalTokens:  0,
			InputTokensDetails: &schemas.ResponsesResponseInputTokens{
				TextTokens:  0,
				AudioTokens: 0,
			},
			OutputTokensDetails: &schemas.ResponsesResponseOutputTokens{
				TextTokens: 0,
			},
		},
	}

	out := gemini.ToGeminiResponsesResponse(bifrostResp)
	require.NotNil(t, out)
	require.NotNil(t, out.UsageMetadata)

	encoded, err := json.Marshal(out)
	require.NoError(t, err)

	var payload map[string]any
	require.NoError(t, json.Unmarshal(encoded, &payload))

	usageMetadata, ok := payload["usageMetadata"].(map[string]any)
	require.True(t, ok, "usageMetadata should be present")

	candidatesTokensDetails, ok := usageMetadata["candidatesTokensDetails"].([]any)
	require.True(t, ok, "candidatesTokensDetails should be present")
	require.NotEmpty(t, candidatesTokensDetails, "candidatesTokensDetails should not be empty")

	firstDetail, ok := candidatesTokensDetails[0].(map[string]any)
	require.True(t, ok, "first candidatesTokensDetails entry should be an object")

	tokenCount, exists := firstDetail["tokenCount"]
	require.True(t, exists, "tokenCount should be present even when zero")
	assert.Equal(t, float64(0), tokenCount)

	promptTokensDetails, ok := usageMetadata["promptTokensDetails"].([]any)
	require.True(t, ok, "promptTokensDetails should be present")
	require.NotEmpty(t, promptTokensDetails, "promptTokensDetails should not be empty")

	for i, detail := range promptTokensDetails {
		detailObj, ok := detail.(map[string]any)
		require.True(t, ok, "promptTokensDetails entry %d should be an object", i)

		promptTokenCount, exists := detailObj["tokenCount"]
		require.True(t, exists, "promptTokensDetails entry %d should include tokenCount", i)
		assert.Equal(t, float64(0), promptTokenCount)
	}
}

func TestGenAIFallbacks_PreservedInBifrostResponsesRequest(t *testing.T) {
	geminiReq := &gemini.GeminiGenerationRequest{
		Model:     "gemini/gemini-3-flash-preview",
		Fallbacks: []string{"vertex/gemini-3-flash-preview"},
	}

	bifrostCtx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	bifrostReq := geminiReq.ToBifrostResponsesRequest(bifrostCtx)

	require.NotNil(t, bifrostReq)
	require.Len(t, bifrostReq.Fallbacks, 1)
	assert.Equal(t, schemas.Vertex, bifrostReq.Fallbacks[0].Provider)
	assert.Equal(t, "gemini-3-flash-preview", bifrostReq.Fallbacks[0].Model)
}

// TestNormalizeRawGenerateContentRequestForCompatibility tests that Bifrost-internal fields
// (fallbacks) and provider-incompatible OpenAI fields (responseLogprobs, logprobs, presencePenalty,
// frequencyPenalty) are stripped before the raw body is forwarded to the Gemini API.
//
// Regression: fallbacks was forwarded verbatim, causing Gemini to return 400
// "Unknown name \"fallbacks\": Cannot find field."
func TestNormalizeRawGenerateContentRequestForCompatibility(t *testing.T) {
	parseBody := func(t *testing.T, b []byte) map[string]interface{} {
		t.Helper()
		var m map[string]interface{}
		require.NoError(t, json.Unmarshal(b, &m))
		return m
	}
	genConfig := func(m map[string]interface{}) map[string]interface{} {
		gc, _ := m["generationConfig"].(map[string]interface{})
		return gc
	}

	tests := []struct {
		name     string
		input    string
		validate func(t *testing.T, result map[string]interface{})
	}{
		{
			name:  "StripsFallbacksField",
			input: `{"contents":[{"parts":[{"text":"Hello"}]}],"fallbacks":["openai/gpt-4o","vertex/gemini-2-flash"]}`,
			validate: func(t *testing.T, m map[string]interface{}) {
				assert.NotContains(t, m, "fallbacks", "fallbacks must not be forwarded to Gemini")
				assert.Contains(t, m, "contents", "contents must be preserved")
			},
		},
		{
			// Logprobs reach Google as sent, as they do on the typed path: Google validates the
			// range and answers with logprobsResult, so stripping them hid both the 400 and the result.
			name:  "KeepsLogprobsAndStripsPenalties",
			input: `{"contents":[{"parts":[{"text":"Hi"}]}],"generationConfig":{"temperature":0.7,"responseLogprobs":true,"logprobs":5,"presencePenalty":0.5,"frequencyPenalty":0.3}}`,
			validate: func(t *testing.T, m map[string]interface{}) {
				gc := genConfig(m)
				require.NotNil(t, gc)
				assert.Equal(t, true, gc["responseLogprobs"], "responseLogprobs must reach Google")
				assert.Equal(t, float64(5), gc["logprobs"], "logprobs must reach Google unclamped")
				assert.NotContains(t, gc, "presencePenalty")
				assert.NotContains(t, gc, "frequencyPenalty")
				assert.Contains(t, gc, "temperature", "valid fields must be preserved")
			},
		},
		{
			name:  "StripsFallbacksAlongsideCompatFields",
			input: `{"contents":[{"parts":[{"text":"Hi"}]}],"fallbacks":["openai/gpt-4o"],"generationConfig":{"temperature":0.5,"presencePenalty":0.2}}`,
			validate: func(t *testing.T, m map[string]interface{}) {
				assert.NotContains(t, m, "fallbacks")
				gc := genConfig(m)
				require.NotNil(t, gc)
				assert.NotContains(t, gc, "presencePenalty")
				assert.Contains(t, gc, "temperature")
			},
		},
		{
			name:  "PreservesValidBodyWithNoStrippableFields",
			input: `{"contents":[{"parts":[{"text":"Hi"}]}],"generationConfig":{"temperature":0.7,"maxOutputTokens":1000}}`,
			validate: func(t *testing.T, m map[string]interface{}) {
				assert.Contains(t, m, "contents")
				gc := genConfig(m)
				require.NotNil(t, gc)
				assert.Contains(t, gc, "temperature")
				assert.Contains(t, gc, "maxOutputTokens")
			},
		},
		{
			name:  "HandlesBodyWithOnlyFallbacks",
			input: `{"fallbacks":["openai/gpt-4o"]}`,
			validate: func(t *testing.T, m map[string]interface{}) {
				assert.NotContains(t, m, "fallbacks")
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := gemini.NormalizeRawGenerateContentRequestForCompatibility(nil, []byte(tt.input), schemas.Gemini, "")
			require.NotEmpty(t, result)
			tt.validate(t, parseBody(t, result))
		})
	}

	t.Run("EmptyBodyReturnsEmpty", func(t *testing.T) {
		assert.Empty(t, gemini.NormalizeRawGenerateContentRequestForCompatibility(nil, nil, schemas.Gemini, ""))
		assert.Empty(t, gemini.NormalizeRawGenerateContentRequestForCompatibility(nil, []byte{}, schemas.Gemini, ""))
	})
}

// TestFunctionCallingConfigModeAny_RoundTrip verifies that FunctionCallingConfigMode.ANY and
// AllowedFunctionNames survive the Gemini→Bifrost→Gemini round-trip on the GenAI passthrough path.
// Regression: ANY was silently downgraded to AUTO (missing case in convertGeminiToolConfigToToolChoice)
// and AllowedFunctionNames were dropped (ext.Tools not read in convertResponsesToolChoiceToGemini).
func TestFunctionCallingConfigModeAny_RoundTrip(t *testing.T) {
	tests := []struct {
		name                 string
		mode                 gemini.FunctionCallingConfigMode
		allowedFunctionNames []string
		wantMode             gemini.FunctionCallingConfigMode
		wantAllowedNames     []string
	}{
		{
			name:                 "ANY_with_single_allowed_function",
			mode:                 gemini.FunctionCallingConfigModeAny,
			allowedFunctionNames: []string{"create_component"},
			wantMode:             gemini.FunctionCallingConfigModeAny,
			wantAllowedNames:     []string{"create_component"},
		},
		{
			name:                 "ANY_with_multiple_allowed_functions",
			mode:                 gemini.FunctionCallingConfigModeAny,
			allowedFunctionNames: []string{"create_component", "delete_component"},
			wantMode:             gemini.FunctionCallingConfigModeAny,
			wantAllowedNames:     []string{"create_component", "delete_component"},
		},
		{
			name:                 "ANY_without_allowed_functions",
			mode:                 gemini.FunctionCallingConfigModeAny,
			allowedFunctionNames: nil,
			wantMode:             gemini.FunctionCallingConfigModeAny,
			wantAllowedNames:     nil,
		},
		{
			name:             "AUTO_unaffected",
			mode:             gemini.FunctionCallingConfigModeAuto,
			wantMode:         gemini.FunctionCallingConfigModeAuto,
			wantAllowedNames: nil,
		},
		{
			name:             "NONE_unaffected",
			mode:             gemini.FunctionCallingConfigModeNone,
			wantMode:         gemini.FunctionCallingConfigModeNone,
			wantAllowedNames: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			geminiReq := &gemini.GeminiGenerationRequest{
				Model: "gemini-2.5-flash",
				Contents: []gemini.Content{
					{Role: "user", Parts: []*gemini.Part{{Text: "call the function"}}},
				},
				Tools: []gemini.Tool{
					{FunctionDeclarations: []*gemini.FunctionDeclaration{{Name: "create_component"}}},
				},
				ToolConfig: &gemini.ToolConfig{
					FunctionCallingConfig: &gemini.FunctionCallingConfig{
						Mode:                 tt.mode,
						AllowedFunctionNames: tt.allowedFunctionNames,
					},
				},
			}

			bifrostCtx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			bifrostReq := geminiReq.ToBifrostResponsesRequest(bifrostCtx)
			require.NotNil(t, bifrostReq)
			require.NotNil(t, bifrostReq.Params)
			require.NotNil(t, bifrostReq.Params.ToolChoice, "ToolChoice must be set")

			roundTrip, err := gemini.ToGeminiResponsesRequest(nil, bifrostReq)
			require.NoError(t, err)
			require.NotNil(t, roundTrip)
			require.NotNil(t, roundTrip.ToolConfig)
			require.NotNil(t, roundTrip.ToolConfig.FunctionCallingConfig)

			got := roundTrip.ToolConfig.FunctionCallingConfig
			assert.Equal(t, tt.wantMode, got.Mode, "FunctionCallingConfig.Mode must survive round-trip")
			assert.Equal(t, tt.wantAllowedNames, got.AllowedFunctionNames, "AllowedFunctionNames must survive round-trip")
		})
	}
}

// TestMultimodalFunctionResponse_RoundTrip verifies that an image returned by a tool
// inside functionResponse.parts survives the full
// GeminiGenerationRequest → BifrostResponsesRequest → GeminiGenerationRequest round-trip
// (Gemini 3 multimodal function responses), instead of being dropped or collapsed to text.
func TestMultimodalFunctionResponse_RoundTrip(t *testing.T) {
	const redPNG = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAAC0lEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg=="

	geminiReq := &gemini.GeminiGenerationRequest{
		Model: "gemini-3-flash-preview",
		Contents: []gemini.Content{
			{Role: "user", Parts: []*gemini.Part{{Text: "What color is the tool image?"}}},
			{Role: "model", Parts: []*gemini.Part{{
				FunctionCall: &gemini.FunctionCall{ID: "c1", Name: "read_file", Args: json.RawMessage(`{}`)},
			}}},
			{Role: "user", Parts: []*gemini.Part{{
				FunctionResponse: &gemini.FunctionResponse{
					ID:       "c1",
					Name:     "read_file",
					Response: json.RawMessage(`{"media_0":{"$ref":"media_0"},"output":"result:"}`),
					Parts: []*gemini.Part{{
						InlineData: &gemini.Blob{MIMEType: "image/png", DisplayName: "media_0", Data: redPNG},
					}},
				},
			}}},
		},
	}

	// --- Gemini -> Bifrost: image must be reconstructed as content blocks ---
	bifrostCtx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	bifrostReq := geminiReq.ToBifrostResponsesRequest(bifrostCtx)
	require.NotNil(t, bifrostReq)

	var outputMsg *schemas.ResponsesMessage
	for i := range bifrostReq.Input {
		m := &bifrostReq.Input[i]
		if m.Type != nil && *m.Type == schemas.ResponsesMessageTypeFunctionCallOutput {
			outputMsg = m
			break
		}
	}
	require.NotNil(t, outputMsg, "Should have a function_call_output message")
	require.NotNil(t, outputMsg.ResponsesToolMessage.Output)
	blocks := outputMsg.ResponsesToolMessage.Output.ResponsesFunctionToolCallOutputBlocks
	require.NotEmpty(t, blocks, "Output must be reconstructed as content blocks (not collapsed to a string)")

	var hasText, hasImage bool
	for _, b := range blocks {
		if b.Type == schemas.ResponsesInputMessageContentBlockTypeText && b.Text != nil {
			assert.Equal(t, "result:", *b.Text)
			hasText = true
		}
		if b.Type == schemas.ResponsesInputMessageContentBlockTypeImage &&
			b.ResponsesInputMessageContentBlockImage != nil &&
			b.ResponsesInputMessageContentBlockImage.ImageURL != nil {
			assert.Contains(t, *b.ResponsesInputMessageContentBlockImage.ImageURL, redPNG, "Image base64 must be preserved")
			hasImage = true
		}
	}
	assert.True(t, hasText, "Text block must be preserved")
	assert.True(t, hasImage, "Image block must be preserved")

	// --- Bifrost -> Gemini: image must land back in functionResponse.parts ---
	roundTrip, err := gemini.ToGeminiResponsesRequest(nil, bifrostReq)
	require.NoError(t, err)
	require.NotNil(t, roundTrip)

	var fr *gemini.FunctionResponse
	for i := range roundTrip.Contents {
		for _, p := range roundTrip.Contents[i].Parts {
			if p.FunctionResponse != nil {
				fr = p.FunctionResponse
				break
			}
		}
	}
	require.NotNil(t, fr, "Round-trip must still have a functionResponse")
	require.Len(t, fr.Parts, 1, "Image must round-trip back into functionResponse.parts")
	require.NotNil(t, fr.Parts[0].InlineData)
	assert.Equal(t, "image/png", fr.Parts[0].InlineData.MIMEType)
	assert.NotEmpty(t, fr.Parts[0].InlineData.Data, "Image data must survive the full round-trip")
	assert.Contains(t, string(fr.Response), "result:", "Text output must survive the full round-trip")
}

// TestMultimodalFunctionResponse_PreservesNonRefFields verifies that non-$ref fields in a
// multimodal functionResponse.response (the Gemini spec allows any keys, not just "output")
// survive the Gemini -> Bifrost -> Gemini round-trip instead of being dropped, while the
// $ref placeholders (which point at the media parts) are not re-emitted.
func TestMultimodalFunctionResponse_PreservesNonRefFields(t *testing.T) {
	const redPNG = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAAC0lEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg=="

	geminiReq := &gemini.GeminiGenerationRequest{
		Model: "gemini-3-flash-preview",
		Contents: []gemini.Content{
			{Role: "user", Parts: []*gemini.Part{{Text: "weather?"}}},
			{Role: "model", Parts: []*gemini.Part{{
				FunctionCall: &gemini.FunctionCall{ID: "c1", Name: "get_weather", Args: json.RawMessage(`{}`)},
			}}},
			{Role: "user", Parts: []*gemini.Part{{
				FunctionResponse: &gemini.FunctionResponse{
					ID:   "c1",
					Name: "get_weather",
					// Tool returns real data fields (temp, unit) plus an image reference.
					Response: json.RawMessage(`{"temp":72,"unit":"F","chart_ref":{"$ref":"chart.png"}}`),
					Parts: []*gemini.Part{{
						InlineData: &gemini.Blob{MIMEType: "image/png", DisplayName: "chart.png", Data: redPNG},
					}},
				},
			}}},
		},
	}

	bifrostCtx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	bifrostReq := geminiReq.ToBifrostResponsesRequest(bifrostCtx)
	require.NotNil(t, bifrostReq)

	roundTrip, err := gemini.ToGeminiResponsesRequest(nil, bifrostReq)
	require.NoError(t, err)
	require.NotNil(t, roundTrip)

	var fr *gemini.FunctionResponse
	for i := range roundTrip.Contents {
		for _, p := range roundTrip.Contents[i].Parts {
			if p.FunctionResponse != nil {
				fr = p.FunctionResponse
				break
			}
		}
	}
	require.NotNil(t, fr, "Round-trip must still have a functionResponse")

	// Image survives as a part.
	require.Len(t, fr.Parts, 1, "Image must round-trip into functionResponse.parts")
	require.NotNil(t, fr.Parts[0].InlineData)

	// Non-$ref data fields survive; the $ref placeholder is not re-emitted.
	responseStr := string(fr.Response)
	assert.Contains(t, responseStr, "72", "temp must survive the round-trip")
	assert.Contains(t, responseStr, `"F"`, "unit must survive the round-trip")
	assert.NotContains(t, responseStr, "$ref", "the $ref placeholder must not be re-emitted (Gemini provider)")
	assert.NotContains(t, responseStr, "chart_ref", "the media-ref key must not leak into the response")
}

// TestImageSizeRoundtrip verifies that imageSize and aspectRatio survive the
// GeminiGenerationRequest → BifrostImageGenerationRequest → GeminiGenerationRequest round-trip
// and that the outbound imageSize is always uppercase ("2K" not "2k").
func TestImageSizeRoundtrip(t *testing.T) {
	tests := []struct {
		name            string
		inImageSize     string
		inAspectRatio   string
		wantSize        string // expected Bifrost WxH
		wantImageSize   string // expected outbound Gemini imageSize
		wantAspectRatio string
	}{
		{"1K_square", "1K", "1:1", "1024x1024", "1K", "1:1"},
		{"2K_square", "2K", "1:1", "2048x2048", "2K", "1:1"},
		{"4K_square", "4K", "1:1", "4096x4096", "4K", "1:1"},
		{"2K_portrait", "2K", "3:4", "1536x2048", "2K", "3:4"},
		{"2K_landscape", "2K", "4:3", "2048x1536", "2K", "4:3"},
		{"lowercase_normalised", "2k", "1:1", "2048x2048", "2K", "1:1"},
	}

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inReq := &gemini.GeminiGenerationRequest{
				Model: "gemini-3.1-flash-image-preview",
				GenerationConfig: gemini.GenerationConfig{
					ResponseModalities: []gemini.Modality{gemini.ModalityImage},
					ImageConfig: &gemini.GeminiImageConfig{
						ImageSize:   tt.inImageSize,
						AspectRatio: tt.inAspectRatio,
					},
				},
				Contents: []gemini.Content{{
					Role:  "user",
					Parts: []*gemini.Part{{Text: "hello kitty"}},
				}},
			}

			bifrostReq := inReq.ToBifrostImageGenerationRequest(ctx)
			require.NotNil(t, bifrostReq)
			require.NotNil(t, bifrostReq.Params.Size, "Size must be extracted from ImageConfig")
			assert.Equal(t, tt.wantSize, *bifrostReq.Params.Size)

			outReq := gemini.ToGeminiImageGenerationRequest(bifrostReq)
			require.NotNil(t, outReq)
			require.NotNil(t, outReq.GenerationConfig.ImageConfig, "ImageConfig must be set on outbound request")
			assert.Equal(t, tt.wantImageSize, outReq.GenerationConfig.ImageConfig.ImageSize, "imageSize must be uppercase")
			assert.Equal(t, tt.wantAspectRatio, outReq.GenerationConfig.ImageConfig.AspectRatio)
		})
	}
}

// TestImageEditSizeRoundtrip mirrors TestImageSizeRoundtrip for the image-edit path.
func TestImageEditSizeRoundtrip(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

	// minimal 1x1 PNG for inline image data
	pngPixel, _ := base64.StdEncoding.DecodeString(
		"iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg==",
	)

	inReq := &gemini.GeminiGenerationRequest{
		Model: "gemini-3.1-flash-image-preview",
		GenerationConfig: gemini.GenerationConfig{
			ResponseModalities: []gemini.Modality{gemini.ModalityImage},
			ImageConfig: &gemini.GeminiImageConfig{
				ImageSize:   "2K",
				AspectRatio: "1:1",
			},
		},
		Contents: []gemini.Content{{
			Role: "user",
			Parts: []*gemini.Part{
				{Text: "make it pop"},
				{InlineData: &gemini.Blob{MIMEType: "image/png", Data: base64.StdEncoding.EncodeToString(pngPixel)}},
			},
		}},
	}

	bifrostReq := inReq.ToBifrostImageEditRequest(ctx)
	require.NotNil(t, bifrostReq)
	require.NotNil(t, bifrostReq.Params.Size, "Size must be extracted from ImageConfig in edit path")
	assert.Equal(t, "2048x2048", *bifrostReq.Params.Size)

	outReq := gemini.ToGeminiImageEditRequest(bifrostReq)
	require.NotNil(t, outReq)
	require.NotNil(t, outReq.GenerationConfig.ImageConfig, "ImageConfig must be set on outbound edit request")
	assert.Equal(t, "2K", outReq.GenerationConfig.ImageConfig.ImageSize, "imageSize must be uppercase on edit path")
	assert.Equal(t, "1:1", outReq.GenerationConfig.ImageConfig.AspectRatio)
}

// TestImageAspectRatioPassthrough verifies imageConfig.aspectRatio values that size cannot express
// reach the outbound generateContent request unchanged on both image paths.
func TestImageAspectRatioPassthrough(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	pngPixel := "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg=="

	for _, aspectRatio := range []string{"3:2", "2:3", "21:9"} {
		t.Run(aspectRatio, func(t *testing.T) {
			inReq := &gemini.GeminiGenerationRequest{
				Model: "gemini-3-pro-image",
				GenerationConfig: gemini.GenerationConfig{
					ResponseModalities: []gemini.Modality{gemini.ModalityImage},
					ImageConfig:        &gemini.GeminiImageConfig{ImageSize: "2K", AspectRatio: aspectRatio},
				},
				Contents: []gemini.Content{{
					Role:  "user",
					Parts: []*gemini.Part{{Text: "hello kitty"}},
				}},
			}

			genReq := gemini.ToGeminiImageGenerationRequest(inReq.ToBifrostImageGenerationRequest(ctx))
			require.NotNil(t, genReq)
			require.NotNil(t, genReq.GenerationConfig.ImageConfig)
			assert.Equal(t, aspectRatio, genReq.GenerationConfig.ImageConfig.AspectRatio)
			assert.Equal(t, "2K", genReq.GenerationConfig.ImageConfig.ImageSize)

			inReq.Contents[0].Parts = append(inReq.Contents[0].Parts, &gemini.Part{InlineData: &gemini.Blob{MIMEType: "image/png", Data: pngPixel}})
			editReq := gemini.ToGeminiImageEditRequest(inReq.ToBifrostImageEditRequest(ctx))
			require.NotNil(t, editReq)
			require.NotNil(t, editReq.GenerationConfig.ImageConfig)
			assert.Equal(t, aspectRatio, editReq.GenerationConfig.ImageConfig.AspectRatio)
			assert.Equal(t, "2K", editReq.GenerationConfig.ImageConfig.ImageSize)
		})
	}
}

// TestImagenImageSizeCasing verifies that the Imagen :predict path sends uppercase imageSize.
func TestImagenImageSizeCasing(t *testing.T) {
	tests := []struct {
		wxh           string
		wantImageSize string
	}{
		{"1024x1024", "1K"},
		{"2048x2048", "2K"},
		{"4096x4096", "4K"},
	}

	for _, tt := range tests {
		t.Run(tt.wantImageSize, func(t *testing.T) {
			bifrostReq := &schemas.BifrostImageGenerationRequest{
				Provider: schemas.Gemini,
				Model:    "imagen-4.0-generate-preview-05-20",
				Input:    &schemas.ImageGenerationInput{Prompt: "test"},
				Params:   &schemas.ImageGenerationParameters{Size: &tt.wxh},
			}
			imagenReq := gemini.ToImagenImageGenerationRequest(bifrostReq)
			require.NotNil(t, imagenReq)
			require.NotNil(t, imagenReq.Parameters.SampleImageSize, "SampleImageSize must be set")
			assert.Equal(t, tt.wantImageSize, *imagenReq.Parameters.SampleImageSize, "Imagen imageSize must be uppercase")
		})
	}
}

// TestGeminiImageGenerationAspectRatio verifies the explicit aspect_ratio branch on the
// Gemini :generateContent path: aspect_ratio alone sets the ratio with no imageSize, and
// aspect_ratio overrides the ratio derived from size.
func TestGeminiImageGenerationAspectRatio(t *testing.T) {
	t.Run("aspect_ratio_only", func(t *testing.T) {
		bifrostReq := &schemas.BifrostImageGenerationRequest{
			Provider: schemas.Gemini,
			Model:    "gemini-3.1-flash-image-preview",
			Input:    &schemas.ImageGenerationInput{Prompt: "test"},
			Params:   &schemas.ImageGenerationParameters{AspectRatio: schemas.Ptr("16:9")},
		}
		outReq := gemini.ToGeminiImageGenerationRequest(bifrostReq)
		require.NotNil(t, outReq)
		require.NotNil(t, outReq.GenerationConfig.ImageConfig, "ImageConfig must be set from aspect_ratio alone")
		assert.Equal(t, "16:9", outReq.GenerationConfig.ImageConfig.AspectRatio)
		assert.Equal(t, "", outReq.GenerationConfig.ImageConfig.ImageSize, "imageSize must be empty when only aspect_ratio is set")
	})

	t.Run("aspect_ratio_overrides_size", func(t *testing.T) {
		bifrostReq := &schemas.BifrostImageGenerationRequest{
			Provider: schemas.Gemini,
			Model:    "gemini-3.1-flash-image-preview",
			Input:    &schemas.ImageGenerationInput{Prompt: "test"},
			Params: &schemas.ImageGenerationParameters{
				Size:        schemas.Ptr("1024x1024"),
				AspectRatio: schemas.Ptr("16:9"),
			},
		}
		outReq := gemini.ToGeminiImageGenerationRequest(bifrostReq)
		require.NotNil(t, outReq)
		require.NotNil(t, outReq.GenerationConfig.ImageConfig)
		assert.Equal(t, "16:9", outReq.GenerationConfig.ImageConfig.AspectRatio, "explicit aspect_ratio must override size-derived ratio")
		assert.Equal(t, "1K", outReq.GenerationConfig.ImageConfig.ImageSize, "imageSize stays derived from size")
	})
}

// TestImagenImageGenerationAspectRatio verifies the explicit aspect_ratio branch on the
// Imagen :predict path.
func TestImagenImageGenerationAspectRatio(t *testing.T) {
	t.Run("aspect_ratio_only", func(t *testing.T) {
		bifrostReq := &schemas.BifrostImageGenerationRequest{
			Provider: schemas.Gemini,
			Model:    "imagen-4.0-generate-preview-05-20",
			Input:    &schemas.ImageGenerationInput{Prompt: "test"},
			Params:   &schemas.ImageGenerationParameters{AspectRatio: schemas.Ptr("16:9")},
		}
		imagenReq := gemini.ToImagenImageGenerationRequest(bifrostReq)
		require.NotNil(t, imagenReq)
		require.NotNil(t, imagenReq.Parameters.AspectRatio, "AspectRatio must be set from aspect_ratio alone")
		assert.Equal(t, "16:9", *imagenReq.Parameters.AspectRatio)
		assert.Nil(t, imagenReq.Parameters.SampleImageSize, "SampleImageSize must be nil when only aspect_ratio is set")
	})

	t.Run("aspect_ratio_overrides_size", func(t *testing.T) {
		bifrostReq := &schemas.BifrostImageGenerationRequest{
			Provider: schemas.Gemini,
			Model:    "imagen-4.0-generate-preview-05-20",
			Input:    &schemas.ImageGenerationInput{Prompt: "test"},
			Params: &schemas.ImageGenerationParameters{
				Size:        schemas.Ptr("1024x1024"),
				AspectRatio: schemas.Ptr("16:9"),
			},
		}
		imagenReq := gemini.ToImagenImageGenerationRequest(bifrostReq)
		require.NotNil(t, imagenReq)
		require.NotNil(t, imagenReq.Parameters.AspectRatio)
		assert.Equal(t, "16:9", *imagenReq.Parameters.AspectRatio, "explicit aspect_ratio must override size-derived ratio")
		require.NotNil(t, imagenReq.Parameters.SampleImageSize)
		assert.Equal(t, "1K", *imagenReq.Parameters.SampleImageSize, "SampleImageSize stays derived from size")
	})
}

// TestImagenImageEditSizeRoundtrip mirrors TestImagenImageSizeCasing for the Imagen edit path:
// a Size on the edit request derives both SampleImageSize and AspectRatio.
func TestImagenImageEditSizeRoundtrip(t *testing.T) {
	// minimal 1x1 PNG for inline image data
	pngPixel, _ := base64.StdEncoding.DecodeString(
		"iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg==",
	)

	bifrostReq := &schemas.BifrostImageEditRequest{
		Provider: schemas.Gemini,
		Model:    "imagen-3.0-capability-001",
		Input: &schemas.ImageEditInput{
			Prompt: "make it pop",
			Images: []schemas.ImageInput{{Image: pngPixel}},
		},
		Params: &schemas.ImageEditParameters{Size: schemas.Ptr("2048x2048")},
	}

	imagenReq := gemini.ToImagenImageEditRequest(bifrostReq)
	require.NotNil(t, imagenReq)
	require.NotNil(t, imagenReq.Parameters.SampleImageSize, "SampleImageSize must be derived from Size on edit path")
	assert.Equal(t, "2K", *imagenReq.Parameters.SampleImageSize)
	require.NotNil(t, imagenReq.Parameters.AspectRatio, "AspectRatio must be derived from Size on edit path")
	assert.Equal(t, "1:1", *imagenReq.Parameters.AspectRatio)
}

func TestWebSearchOptionsMapsToGoogleSearchTool(t *testing.T) {
	baseReq := func(params *schemas.ChatParameters) *schemas.BifrostChatRequest {
		return &schemas.BifrostChatRequest{
			Model: "gemini-2.5-flash",
			Input: []schemas.ChatMessage{
				{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("who won the euro 2024?")}},
			},
			Params: params,
		}
	}

	t.Run("web_search_options adds googleSearch tool", func(t *testing.T) {
		result, err := gemini.ToGeminiChatCompletionRequest(nil, baseReq(&schemas.ChatParameters{
			WebSearchOptions: &schemas.ChatWebSearchOptions{},
		}))
		require.NoError(t, err)
		require.Len(t, result.Tools, 1)
		assert.NotNil(t, result.Tools[0].GoogleSearch)
	})

	t.Run("appends alongside function tools", func(t *testing.T) {
		result, err := gemini.ToGeminiChatCompletionRequest(nil, baseReq(&schemas.ChatParameters{
			WebSearchOptions: &schemas.ChatWebSearchOptions{SearchContextSize: schemas.Ptr("high")},
			Tools: []schemas.ChatTool{
				{
					Type: schemas.ChatToolTypeFunction,
					Function: &schemas.ChatToolFunction{
						Name:       "get_weather",
						Parameters: &schemas.ToolFunctionParameters{Type: "object"},
					},
				},
			},
		}))
		require.NoError(t, err)
		require.Len(t, result.Tools, 2)
		assert.NotEmpty(t, result.Tools[0].FunctionDeclarations)
		assert.NotNil(t, result.Tools[1].GoogleSearch)
	})

	t.Run("filters map to excludeDomains and timeRangeFilter", func(t *testing.T) {
		start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		end := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)
		result, err := gemini.ToGeminiChatCompletionRequest(nil, baseReq(&schemas.ChatParameters{
			WebSearchOptions: &schemas.ChatWebSearchOptions{
				Filters: &schemas.ChatWebSearchOptionsFilters{
					AllowedDomains:  []string{"uefa.com"}, // no Gemini equivalent — dropped
					BlockedDomains:  []string{"pinterest.com", "reddit.com"},
					TimeRangeFilter: &schemas.Interval{StartTime: start, EndTime: end},
				},
			},
		}))
		require.NoError(t, err)
		require.Len(t, result.Tools, 1)
		require.NotNil(t, result.Tools[0].GoogleSearch)
		assert.Equal(t, []string{"pinterest.com", "reddit.com"}, result.Tools[0].GoogleSearch.ExcludeDomains)
		require.NotNil(t, result.Tools[0].GoogleSearch.TimeRangeFilter)
		assert.Equal(t, start, result.Tools[0].GoogleSearch.TimeRangeFilter.StartTime)
		assert.Equal(t, end, result.Tools[0].GoogleSearch.TimeRangeFilter.EndTime)
	})

	t.Run("absent web_search_options adds no tool", func(t *testing.T) {
		result, err := gemini.ToGeminiChatCompletionRequest(nil, baseReq(&schemas.ChatParameters{}))
		require.NoError(t, err)
		assert.Empty(t, result.Tools)
	})
}

func TestGroundingMetadataToChatAnnotations(t *testing.T) {
	groundingMetadata := &gemini.GroundingMetadata{
		WebSearchQueries: []string{"euro 2024 winner"},
		GroundingChunks: []*gemini.GroundingChunk{
			{Web: &gemini.GroundingChunkWeb{URI: "https://example.com/spain", Title: "uefa.com"}},
			{Web: &gemini.GroundingChunkWeb{URI: "https://example.com/final", Title: "wikipedia.org"}},
			{RetrievedContext: &gemini.GroundingChunkRetrievedContext{URI: "ctx://ignored"}}, // no Web — skipped
		},
		GroundingSupports: []*gemini.GroundingSupport{
			{
				Segment:               &gemini.Segment{StartIndex: 0, EndIndex: 34, Text: "Spain won Euro 2024"},
				GroundingChunkIndices: []int32{0},
			},
			{
				Segment:               &gemini.Segment{StartIndex: 35, EndIndex: 80, Text: "beating England 2-1 in the final"},
				GroundingChunkIndices: []int32{0, 1, 2, 99}, // 2 has no Web, 99 out of range
			},
			{
				GroundingChunkIndices: []int32{1}, // no segment — skipped
			},
		},
	}

	response := &gemini.GenerateContentResponse{
		ResponseID:   "grounding-test",
		ModelVersion: "gemini-2.5-flash",
		Candidates: []*gemini.Candidate{
			{
				FinishReason:      gemini.FinishReasonStop,
				GroundingMetadata: groundingMetadata,
				Content: &gemini.Content{
					Role:  string(gemini.RoleModel),
					Parts: []*gemini.Part{{Text: "Spain won Euro 2024, beating England 2-1 in the final."}},
				},
			},
		},
		UsageMetadata: &gemini.GenerateContentResponseUsageMetadata{TotalTokenCount: 10},
	}

	t.Run("non-stream", func(t *testing.T) {
		bifrostResp := response.ToBifrostChatResponse()
		require.Len(t, bifrostResp.Choices, 1)
		message := bifrostResp.Choices[0].ChatNonStreamResponseChoice.Message
		require.NotNil(t, message.ChatAssistantMessage)

		annotations := message.ChatAssistantMessage.Annotations
		require.Len(t, annotations, 3, "one annotation per valid (support, chunk) pair")
		for _, annotation := range annotations {
			assert.Equal(t, "url_citation", annotation.Type)
		}
		assert.Equal(t, 0, annotations[0].URLCitation.StartIndex)
		assert.Equal(t, 34, annotations[0].URLCitation.EndIndex)
		assert.Equal(t, "uefa.com", annotations[0].URLCitation.Title)
		require.NotNil(t, annotations[0].URLCitation.URL)
		assert.Equal(t, "https://example.com/spain", *annotations[0].URLCitation.URL)
		require.NotNil(t, annotations[0].URLCitation.Text)
		assert.Equal(t, "Spain won Euro 2024", *annotations[0].URLCitation.Text)
		// Second support fans out to both web chunks
		assert.Equal(t, 35, annotations[1].URLCitation.StartIndex)
		assert.Equal(t, "https://example.com/spain", *annotations[1].URLCitation.URL)
		assert.Equal(t, "https://example.com/final", *annotations[2].URLCitation.URL)
		assert.Equal(t, "wikipedia.org", annotations[2].URLCitation.Title)
	})

	t.Run("stream emits annotations on the finish-reason chunk", func(t *testing.T) {
		state := gemini.NewGeminiStreamState()
		chunks, bifrostErr, isLast := response.ToBifrostChatCompletionStream(state)
		require.Nil(t, bifrostErr)
		assert.True(t, isLast)
		require.Len(t, chunks, 1)
		bifrostResp := chunks[0]
		require.Len(t, bifrostResp.Choices, 1)
		delta := bifrostResp.Choices[0].ChatStreamResponseChoice.Delta
		require.Len(t, delta.Annotations, 3)
		assert.Equal(t, "url_citation", delta.Annotations[0].Type)
		assert.Equal(t, "https://example.com/spain", *delta.Annotations[0].URLCitation.URL)
	})

	t.Run("stream ignores grounding before the finish chunk", func(t *testing.T) {
		intermediate := &gemini.GenerateContentResponse{
			ResponseID:   "grounding-intermediate",
			ModelVersion: "gemini-2.5-flash",
			Candidates: []*gemini.Candidate{
				{
					GroundingMetadata: groundingMetadata,
					Content: &gemini.Content{
						Role:  string(gemini.RoleModel),
						Parts: []*gemini.Part{{Text: "Spain won"}},
					},
				},
			},
		}
		chunks, bifrostErr, isLast := intermediate.ToBifrostChatCompletionStream(gemini.NewGeminiStreamState())
		require.Nil(t, bifrostErr)
		assert.False(t, isLast)
		require.Len(t, chunks, 1)
		bifrostResp := chunks[0]
		require.Len(t, bifrostResp.Choices, 1)
		assert.Empty(t, bifrostResp.Choices[0].ChatStreamResponseChoice.Delta.Annotations)
	})
}

// TestIncludeServerSideToolInvocations covers Gemini's tool-combination opt-in:
// without it Gemini rejects function declarations sent alongside Google Search, so
// Google Search is dropped and the declarations are preserved; with it both go on the wire.
func TestIncludeServerSideToolInvocations(t *testing.T) {
	responsesReq := func(include *bool) *schemas.BifrostResponsesRequest {
		return &schemas.BifrostResponsesRequest{
			Model: "gemini-3.6-flash",
			Input: []schemas.ResponsesMessage{
				{Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser), Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("weather in tokyo?")}},
			},
			Params: &schemas.ResponsesParameters{
				IncludeServerSideToolInvocations: include,
				Tools: []schemas.ResponsesTool{
					{Type: schemas.ResponsesToolTypeWebSearch, ResponsesToolWebSearch: &schemas.ResponsesToolWebSearch{}},
					{
						Type:                  schemas.ResponsesToolTypeFunction,
						Name:                  schemas.Ptr("get_weather"),
						ResponsesToolFunction: &schemas.ResponsesToolFunction{Parameters: &schemas.ToolFunctionParameters{Type: "object"}},
					},
				},
			},
		}
	}

	t.Run("flag absent drops google search, keeps function declarations", func(t *testing.T) {
		out, err := gemini.ToGeminiResponsesRequest(nil, responsesReq(nil))
		require.NoError(t, err)
		require.Len(t, out.Tools, 1)
		assert.Nil(t, out.Tools[0].GoogleSearch)
		require.Len(t, out.Tools[0].FunctionDeclarations, 1)
		assert.Equal(t, "get_weather", out.Tools[0].FunctionDeclarations[0].Name)
	})

	t.Run("flag false drops google search, keeps function declarations", func(t *testing.T) {
		out, err := gemini.ToGeminiResponsesRequest(nil, responsesReq(schemas.Ptr(false)))
		require.NoError(t, err)
		require.Len(t, out.Tools, 1)
		assert.Nil(t, out.Tools[0].GoogleSearch)
		require.Len(t, out.Tools[0].FunctionDeclarations, 1)
	})

	t.Run("vertex sends both without the flag", func(t *testing.T) {
		req := responsesReq(nil)
		req.Provider = schemas.Vertex
		out, err := gemini.ToGeminiResponsesRequest(nil, req)
		require.NoError(t, err)
		require.Len(t, out.Tools, 2, "vertex accepts built-in and function tools together")
		require.Len(t, out.Tools[0].FunctionDeclarations, 1)
		assert.Equal(t, "get_weather", out.Tools[0].FunctionDeclarations[0].Name)
		assert.NotNil(t, out.Tools[1].GoogleSearch)
	})

	// Tool combination arrived with Gemini 3. Sending both tool kinds to an older model
	// makes Vertex reject the whole request with
	// "Multiple tools are supported only when they are all search tools", so the
	// declarations-win drop still has to apply there -- a degraded answer beats a 400.
	t.Run("vertex drops google search for models without tool combination", func(t *testing.T) {
		for _, model := range []string{"gemini-2.5-flash", "gemini-2.5-pro", "gemini-2.0-flash"} {
			t.Run(model, func(t *testing.T) {
				req := responsesReq(nil)
				req.Provider = schemas.Vertex
				req.Model = model
				out, err := gemini.ToGeminiResponsesRequest(nil, req)
				require.NoError(t, err)
				require.Len(t, out.Tools, 1, "pre-Gemini-3 models cannot combine tool kinds")
				assert.Nil(t, out.Tools[0].GoogleSearch)
				require.Len(t, out.Tools[0].FunctionDeclarations, 1)
				assert.Equal(t, "get_weather", out.Tools[0].FunctionDeclarations[0].Name)
			})
		}
	})

	t.Run("vertex sends both for gemini 3 and newer", func(t *testing.T) {
		for _, model := range []string{"gemini-3-flash-preview", "gemini-3.6-flash", "gemini-4-pro"} {
			t.Run(model, func(t *testing.T) {
				req := responsesReq(nil)
				req.Provider = schemas.Vertex
				req.Model = model
				out, err := gemini.ToGeminiResponsesRequest(nil, req)
				require.NoError(t, err)
				require.Len(t, out.Tools, 2, "gemini 3+ accepts both tool kinds on vertex")
				require.Len(t, out.Tools[0].FunctionDeclarations, 1)
				assert.NotNil(t, out.Tools[1].GoogleSearch)
			})
		}
	})

	// An unrecognised model must not be assumed capable: dropping google search yields a
	// degraded answer, sending both yields a hard 400.
	t.Run("vertex drops google search for unrecognised models", func(t *testing.T) {
		req := responsesReq(nil)
		req.Provider = schemas.Vertex
		req.Model = "some-tuned-endpoint"
		out, err := gemini.ToGeminiResponsesRequest(nil, req)
		require.NoError(t, err)
		require.Len(t, out.Tools, 1)
		assert.Nil(t, out.Tools[0].GoogleSearch)
	})

	t.Run("vertex keeps search localization alongside declarations", func(t *testing.T) {
		req := responsesReq(nil)
		req.Provider = schemas.Vertex
		req.Params.Tools[0].ResponsesToolWebSearch = &schemas.ResponsesToolWebSearch{
			UserLocation: &schemas.ResponsesToolWebSearchUserLocation{
				Latitude:  schemas.Ptr(48.85),
				Longitude: schemas.Ptr(2.35),
			},
		}
		out, err := gemini.ToGeminiResponsesRequest(nil, req)
		require.NoError(t, err)
		require.Len(t, out.Tools, 2)
		require.NotNil(t, out.ToolConfig)
		require.NotNil(t, out.ToolConfig.RetrievalConfig)
		require.NotNil(t, out.ToolConfig.RetrievalConfig.LatLng)
		require.NotNil(t, out.ToolConfig.RetrievalConfig.LatLng.Latitude)
		assert.Equal(t, 48.85, *out.ToolConfig.RetrievalConfig.LatLng.Latitude)
		// Both coordinates have to survive: a half-populated LatLng points at the wrong
		// place rather than at no place, which Gemini accepts without complaint.
		require.NotNil(t, out.ToolConfig.RetrievalConfig.LatLng.Longitude)
		assert.Equal(t, 2.35, *out.ToolConfig.RetrievalConfig.LatLng.Longitude)
	})

	t.Run("vertex does not force the server-side invocation flag on", func(t *testing.T) {
		req := responsesReq(nil)
		req.Provider = schemas.Vertex
		out, err := gemini.ToGeminiResponsesRequest(nil, req)
		require.NoError(t, err)
		if out.ToolConfig != nil {
			assert.Nil(t, out.ToolConfig.IncludeServerSideToolInvocations,
				"vertex needs no opt-in; the flag must not be synthesized")
		}
	})

	t.Run("surviving declarations carry the tool choice through", func(t *testing.T) {
		req := responsesReq(nil)
		req.Params.ToolChoice = &schemas.ResponsesToolChoice{ResponsesToolChoiceStr: schemas.Ptr("required")}
		out, err := gemini.ToGeminiResponsesRequest(nil, req)
		require.NoError(t, err)
		require.NotNil(t, out.ToolConfig, "toolConfig must survive alongside the declarations")
		require.NotNil(t, out.ToolConfig.FunctionCallingConfig)
		assert.Equal(t, gemini.FunctionCallingConfigModeAny, out.ToolConfig.FunctionCallingConfig.Mode)
	})

	t.Run("web search alone is untouched", func(t *testing.T) {
		req := responsesReq(nil)
		req.Params.Tools = req.Params.Tools[:1]
		out, err := gemini.ToGeminiResponsesRequest(nil, req)
		require.NoError(t, err)
		require.Len(t, out.Tools, 1)
		assert.NotNil(t, out.Tools[0].GoogleSearch)
	})

	t.Run("dropped google search takes its localization with it", func(t *testing.T) {
		req := responsesReq(nil)
		req.Params.Tools[0].ResponsesToolWebSearch = &schemas.ResponsesToolWebSearch{
			UserLocation: &schemas.ResponsesToolWebSearchUserLocation{
				Latitude:  schemas.Ptr(48.85),
				Longitude: schemas.Ptr(2.35),
			},
		}
		out, err := gemini.ToGeminiResponsesRequest(nil, req)
		require.NoError(t, err)
		require.Len(t, out.Tools, 1)
		assert.Nil(t, out.Tools[0].GoogleSearch)
		if out.ToolConfig != nil {
			assert.Nil(t, out.ToolConfig.RetrievalConfig, "retrievalConfig is meaningless without googleSearch")
		}
	})

	t.Run("flag true sends both as separate tool entries", func(t *testing.T) {
		out, err := gemini.ToGeminiResponsesRequest(nil, responsesReq(schemas.Ptr(true)))
		require.NoError(t, err)
		require.Len(t, out.Tools, 2)
		require.Len(t, out.Tools[0].FunctionDeclarations, 1)
		assert.Equal(t, "get_weather", out.Tools[0].FunctionDeclarations[0].Name)
		assert.NotNil(t, out.Tools[1].GoogleSearch)
		require.NotNil(t, out.ToolConfig)
		require.NotNil(t, out.ToolConfig.IncludeServerSideToolInvocations)
		assert.True(t, *out.ToolConfig.IncludeServerSideToolInvocations)
	})

	t.Run("flag true promotes auto tool choice to VALIDATED", func(t *testing.T) {
		req := responsesReq(schemas.Ptr(true))
		req.Params.ToolChoice = &schemas.ResponsesToolChoice{ResponsesToolChoiceStr: schemas.Ptr("auto")}
		out, err := gemini.ToGeminiResponsesRequest(nil, req)
		require.NoError(t, err)
		require.NotNil(t, out.ToolConfig)
		require.NotNil(t, out.ToolConfig.FunctionCallingConfig)
		assert.Equal(t, gemini.FunctionCallingConfigModeValidated, out.ToolConfig.FunctionCallingConfig.Mode)
	})

	t.Run("flag true leaves an explicit required tool choice alone", func(t *testing.T) {
		req := responsesReq(schemas.Ptr(true))
		req.Params.ToolChoice = &schemas.ResponsesToolChoice{ResponsesToolChoiceStr: schemas.Ptr("required")}
		out, err := gemini.ToGeminiResponsesRequest(nil, req)
		require.NoError(t, err)
		require.NotNil(t, out.ToolConfig)
		require.NotNil(t, out.ToolConfig.FunctionCallingConfig)
		assert.Equal(t, gemini.FunctionCallingConfigModeAny, out.ToolConfig.FunctionCallingConfig.Mode)
	})

	t.Run("chat path sets the flag on toolConfig", func(t *testing.T) {
		out, err := gemini.ToGeminiChatCompletionRequest(nil, &schemas.BifrostChatRequest{
			Model: "gemini-3.6-flash",
			Input: []schemas.ChatMessage{
				{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("weather in tokyo?")}},
			},
			Params: &schemas.ChatParameters{
				IncludeServerSideToolInvocations: schemas.Ptr(true),
				WebSearchOptions:                 &schemas.ChatWebSearchOptions{},
				Tools: []schemas.ChatTool{
					{Type: schemas.ChatToolTypeFunction, Function: &schemas.ChatToolFunction{Name: "get_weather", Parameters: &schemas.ToolFunctionParameters{Type: "object"}}},
				},
			},
		})
		require.NoError(t, err)
		require.Len(t, out.Tools, 2)
		assert.NotEmpty(t, out.Tools[0].FunctionDeclarations)
		assert.NotNil(t, out.Tools[1].GoogleSearch)
		require.NotNil(t, out.ToolConfig)
		require.NotNil(t, out.ToolConfig.IncludeServerSideToolInvocations)
		assert.True(t, *out.ToolConfig.IncludeServerSideToolInvocations)
	})
}

// TestIncludeServerSideToolInvocationsGenAIRoundTrip verifies the native genai path
// (/v1beta/models/*:generateContent) preserves the flag through the Bifrost Responses
// schema, in both camelCase and snake_case spellings.
func TestIncludeServerSideToolInvocationsGenAIRoundTrip(t *testing.T) {
	bodyTemplate := `{
		"contents": [{"role": "user", "parts": [{"text": "weather in tokyo?"}]}],
		"tools": [
			{"functionDeclarations": [{"name": "get_weather", "parametersJsonSchema": {"type": "object"}}]},
			{"googleSearch": {}}
		],
		"toolConfig": {%s}
	}`

	tests := []struct {
		name string
		body string
		want bool
	}{
		{name: "camelCase", body: fmt.Sprintf(bodyTemplate, `"includeServerSideToolInvocations": true`), want: true},
		{name: "snake_case", body: fmt.Sprintf(bodyTemplate, `"include_server_side_tool_invocations": true`), want: true},
		{name: "explicitly false", body: fmt.Sprintf(bodyTemplate, `"includeServerSideToolInvocations": false`), want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var req gemini.GeminiGenerationRequest
			require.NoError(t, sonic.Unmarshal([]byte(tt.body), &req))

			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			bifrostReq := req.ToBifrostResponsesRequest(ctx)
			require.NotNil(t, bifrostReq)
			require.NotNil(t, bifrostReq.Params.IncludeServerSideToolInvocations)
			assert.Equal(t, tt.want, *bifrostReq.Params.IncludeServerSideToolInvocations)

			out, err := gemini.ToGeminiResponsesRequest(ctx, bifrostReq)
			require.NoError(t, err)

			if !tt.want {
				// Combination not requested: declarations win, googleSearch is dropped.
				require.Len(t, out.Tools, 1)
				assert.Nil(t, out.Tools[0].GoogleSearch)
				require.Len(t, out.Tools[0].FunctionDeclarations, 1)
				assert.Equal(t, "get_weather", out.Tools[0].FunctionDeclarations[0].Name)
				return
			}

			require.Len(t, out.Tools, 2)
			require.Len(t, out.Tools[0].FunctionDeclarations, 1)
			assert.Equal(t, "get_weather", out.Tools[0].FunctionDeclarations[0].Name)
			assert.NotNil(t, out.Tools[1].GoogleSearch)
			require.NotNil(t, out.ToolConfig)
			require.NotNil(t, out.ToolConfig.IncludeServerSideToolInvocations)
			assert.True(t, *out.ToolConfig.IncludeServerSideToolInvocations)
		})
	}
}

// TestGenAICombinedToolEntryKeepsDeclarations covers a single tools[] entry carrying both
// googleSearch and functionDeclarations (legal on Gemini 3+): the declarations must reach
// the wire, since they may be MCP-derived tools the caller has to be able to invoke.
func TestGenAICombinedToolEntryKeepsDeclarations(t *testing.T) {
	body := `{
		"contents": [{"role": "user", "parts": [{"text": "weather in tokyo?"}]}],
		"toolConfig": {"functionCallingConfig": {"mode": "ANY"}},
		"tools": [{
			"googleSearch": {},
			"functionDeclarations": [{"name": "get_weather", "parametersJsonSchema": {"type": "object"}}]
		}]
	}`

	var req gemini.GeminiGenerationRequest
	require.NoError(t, sonic.Unmarshal([]byte(body), &req))

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	bifrostReq := req.ToBifrostResponsesRequest(ctx)
	require.NotNil(t, bifrostReq)
	require.Len(t, bifrostReq.Params.Tools, 2, "both tool kinds must survive ingest")

	out, err := gemini.ToGeminiResponsesRequest(ctx, bifrostReq)
	require.NoError(t, err)
	require.Len(t, out.Tools, 1)
	require.Len(t, out.Tools[0].FunctionDeclarations, 1)
	assert.Equal(t, "get_weather", out.Tools[0].FunctionDeclarations[0].Name)
	require.NotNil(t, out.ToolConfig)
	require.NotNil(t, out.ToolConfig.FunctionCallingConfig)
	assert.Equal(t, gemini.FunctionCallingConfigModeAny, out.ToolConfig.FunctionCallingConfig.Mode)
}

// TestGroundingMultiSourceCitationsResponses covers the non-streaming Responses path
// emitting one url_citation per (support, chunk) pair, matching the chat path, so a
// segment backed by several sources keeps every source.
func TestGroundingMultiSourceCitationsResponses(t *testing.T) {
	response := &gemini.GenerateContentResponse{
		ResponseID:   "grounding-multi",
		ModelVersion: "gemini-2.5-flash",
		Candidates: []*gemini.Candidate{{
			FinishReason: gemini.FinishReasonStop,
			Content: &gemini.Content{
				Role:  "model",
				Parts: []*gemini.Part{{Text: "Spain won Euro 2024"}},
			},
			GroundingMetadata: &gemini.GroundingMetadata{
				WebSearchQueries: []string{"euro 2024 winner"},
				GroundingChunks: []*gemini.GroundingChunk{
					{Web: &gemini.GroundingChunkWeb{URI: "https://example.com/spain", Title: "uefa.com"}},
					{Web: &gemini.GroundingChunkWeb{URI: "https://example.com/final", Title: "wikipedia.org"}},
					{RetrievedContext: &gemini.GroundingChunkRetrievedContext{URI: "ctx://ignored"}}, // no Web — skipped
					{Web: &gemini.GroundingChunkWeb{URI: ""}},                                        // empty URI — skipped
				},
				GroundingSupports: []*gemini.GroundingSupport{
					{
						Segment:               &gemini.Segment{StartIndex: 0, EndIndex: 19, Text: "Spain won Euro 2024"},
						GroundingChunkIndices: []int32{0, 1, 2, 3, 99, -1}, // 2/3 unusable, 99 and -1 out of range
					},
					{
						GroundingChunkIndices: []int32{1}, // no segment — skipped
					},
				},
			},
		}},
		UsageMetadata: &gemini.GenerateContentResponseUsageMetadata{PromptTokenCount: 5, CandidatesTokenCount: 5, TotalTokenCount: 10},
	}

	bifrostResp := response.ToResponsesBifrostResponsesResponse()
	require.NotNil(t, bifrostResp)

	// Citations must land on the assistant text block they annotate — never on a
	// separate empty message, whose text the segment offsets would not index into.
	var annotations []schemas.ResponsesOutputMessageContentTextAnnotation
	for _, msg := range bifrostResp.Output {
		if msg.Content == nil {
			continue
		}
		for _, block := range msg.Content.ContentBlocks {
			if block.ResponsesOutputMessageContentText == nil {
				continue
			}
			if len(block.ResponsesOutputMessageContentText.Annotations) > 0 {
				require.NotNil(t, block.Text)
				assert.Equal(t, "Spain won Euro 2024", *block.Text,
					"annotations must be attached to the block holding the annotated text")
			}
			annotations = append(annotations, block.ResponsesOutputMessageContentText.Annotations...)
		}
	}

	for _, msg := range bifrostResp.Output {
		if msg.Content == nil || msg.Type == nil || *msg.Type != schemas.ResponsesMessageTypeMessage {
			continue
		}
		for _, block := range msg.Content.ContentBlocks {
			if block.Type == schemas.ResponsesOutputMessageContentTypeText && block.Text != nil {
				assert.NotEmpty(t, *block.Text, "no empty phantom text message should be emitted")
			}
		}
	}

	require.Len(t, annotations, 2, "both usable chunks should produce a citation")
	assert.Equal(t, "https://example.com/spain", *annotations[0].URL)
	assert.Equal(t, "uefa.com", *annotations[0].Title)
	assert.Equal(t, "https://example.com/final", *annotations[1].URL)
	assert.Equal(t, "wikipedia.org", *annotations[1].Title)
	// Both cite the same segment.
	assert.Equal(t, 0, *annotations[0].StartIndex)
	assert.Equal(t, 19, *annotations[1].EndIndex)
}

// TestGroundingAnnotationsFallbackWithoutText covers the edge case where a grounded
// candidate produced no text part: the segment offsets index into nothing, so the
// citations are kept on a standalone message rather than dropped.
func TestGroundingAnnotationsFallbackWithoutText(t *testing.T) {
	response := &gemini.GenerateContentResponse{
		ResponseID:   "grounding-no-text",
		ModelVersion: "gemini-2.5-flash",
		Candidates: []*gemini.Candidate{{
			FinishReason: gemini.FinishReasonStop,
			Content: &gemini.Content{
				Role: "model",
				Parts: []*gemini.Part{{
					FunctionCall: &gemini.FunctionCall{Name: "get_weather", Args: []byte(`{}`)},
				}},
			},
			GroundingMetadata: &gemini.GroundingMetadata{
				WebSearchQueries: []string{"euro 2024 winner"},
				GroundingChunks: []*gemini.GroundingChunk{
					{Web: &gemini.GroundingChunkWeb{URI: "https://example.com/spain", Title: "uefa.com"}},
				},
				GroundingSupports: []*gemini.GroundingSupport{{
					Segment:               &gemini.Segment{StartIndex: 0, EndIndex: 19, Text: "Spain won Euro 2024"},
					GroundingChunkIndices: []int32{0},
				}},
			},
		}},
	}

	bifrostResp := response.ToResponsesBifrostResponsesResponse()
	require.NotNil(t, bifrostResp)

	var annotations []schemas.ResponsesOutputMessageContentTextAnnotation
	for _, msg := range bifrostResp.Output {
		if msg.Content == nil {
			continue
		}
		for _, block := range msg.Content.ContentBlocks {
			if block.ResponsesOutputMessageContentText != nil {
				annotations = append(annotations, block.ResponsesOutputMessageContentText.Annotations...)
			}
		}
	}

	require.Len(t, annotations, 1, "citations must survive even with no text block to attach to")
	assert.Equal(t, "https://example.com/spain", *annotations[0].URL)
}

// TestGoogleSearchBillingUnits pins how Google Search grounding is metered. Google bills
// Gemini 3+ per search query executed ($14/1K) and Gemini 2.5 and older per grounded
// prompt ($35/1K), so NumSearchQueries — the multiplier CalculateCost applies against
// search_context_cost_per_query — must differ by model generation.
func TestGoogleSearchBillingUnits(t *testing.T) {
	grounded := func(queries ...string) *gemini.GroundingMetadata {
		return &gemini.GroundingMetadata{
			WebSearchQueries: queries,
			GroundingChunks: []*gemini.GroundingChunk{
				{Web: &gemini.GroundingChunkWeb{URI: "https://example.com/a", Title: "example.com"}},
			},
			GroundingSupports: []*gemini.GroundingSupport{{
				Segment:               &gemini.Segment{StartIndex: 0, EndIndex: 5, Text: "hello"},
				GroundingChunkIndices: []int32{0},
			}},
		}
	}

	response := func(model string, metadata *gemini.GroundingMetadata) *gemini.GenerateContentResponse {
		return &gemini.GenerateContentResponse{
			ResponseID:   "billing",
			ModelVersion: model,
			Candidates: []*gemini.Candidate{{
				FinishReason:      gemini.FinishReasonStop,
				GroundingMetadata: metadata,
				Content: &gemini.Content{
					Role:  "model",
					Parts: []*gemini.Part{{Text: "hello"}},
				},
			}},
			UsageMetadata: &gemini.GenerateContentResponseUsageMetadata{
				PromptTokenCount: 5, CandidatesTokenCount: 5, TotalTokenCount: 10,
			},
		}
	}

	chatQueries := func(r *gemini.GenerateContentResponse) *int {
		u := r.ToBifrostChatResponse().Usage
		if u == nil || u.ToolUsage == nil {
			return nil
		}
		return schemas.Ptr(u.ToolUsage.WebSearch.NumRequests)
	}
	responsesQueries := func(r *gemini.GenerateContentResponse) *int {
		u := r.ToResponsesBifrostResponsesResponse().Usage
		if u == nil || u.ToolUsage == nil {
			return nil
		}
		return schemas.Ptr(u.ToolUsage.WebSearch.NumRequests)
	}

	t.Run("gemini 3 bills per search query executed", func(t *testing.T) {
		r := response("gemini-3.6-flash", grounded("euro 2024 winner", "euro 2024 final score"))
		require.NotNil(t, chatQueries(r))
		assert.Equal(t, 2, *chatQueries(r))
		require.NotNil(t, responsesQueries(r))
		assert.Equal(t, 2, *responsesQueries(r))
	})

	t.Run("gemini 2.5 bills once per grounded prompt regardless of query count", func(t *testing.T) {
		r := response("gemini-2.5-flash", grounded("euro 2024 winner", "euro 2024 final score"))
		require.NotNil(t, chatQueries(r))
		assert.Equal(t, 1, *chatQueries(r))
		require.NotNil(t, responsesQueries(r))
		assert.Equal(t, 1, *responsesQueries(r))
	})

	t.Run("empty and duplicate queries are not billed twice", func(t *testing.T) {
		r := response("gemini-3.6-flash", grounded("euro 2024 winner", "", "  ", "euro 2024 winner"))
		require.NotNil(t, chatQueries(r))
		assert.Equal(t, 1, *chatQueries(r))
	})

	t.Run("ungrounded response is not billed for search", func(t *testing.T) {
		assert.Nil(t, chatQueries(response("gemini-3.6-flash", nil)))
		assert.Nil(t, responsesQueries(response("gemini-3.6-flash", nil)))
		// Grounding metadata present but no queries executed (e.g. url_context only).
		assert.Nil(t, chatQueries(response("gemini-3.6-flash", grounded())))
	})

	t.Run("chat streaming bills on the finish chunk", func(t *testing.T) {
		state := gemini.NewGeminiStreamState()
		chunks := []*gemini.GenerateContentResponse{
			{
				ResponseID: "billing", ModelVersion: "gemini-3.6-flash",
				Candidates: []*gemini.Candidate{{
					Content: &gemini.Content{Role: "model", Parts: []*gemini.Part{{Text: "hello"}}},
				}},
			},
			response("gemini-3.6-flash", grounded("q1", "q2", "q3")),
		}

		var billed *int
		for _, chunk := range chunks {
			resps, bifrostErr, _ := chunk.ToBifrostChatCompletionStream(state)
			require.Nil(t, bifrostErr)
			for _, resp := range resps {
				if resp.Usage != nil && resp.Usage.ToolUsage != nil {
					billed = schemas.Ptr(resp.Usage.ToolUsage.WebSearch.NumRequests)
				}
			}
		}
		require.NotNil(t, billed, "streaming must bill search queries on the finish chunk")
		assert.Equal(t, 3, *billed)
	})
}

// TestChatToolConfigRequiresFunctionDeclarations pins that a Gemini chat request only
// carries functionCallingConfig when function declarations were actually produced.
// Gemini rejects the config on its own, and a tools list holding only non-function
// types yields no declarations. Mirrors the guard on the Responses path.
func TestChatToolConfigRequiresFunctionDeclarations(t *testing.T) {
	baseReq := func(tools []schemas.ChatTool) *schemas.BifrostChatRequest {
		return &schemas.BifrostChatRequest{
			Model: "gemini-2.5-flash",
			Input: []schemas.ChatMessage{
				{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("hi")}},
			},
			Params: &schemas.ChatParameters{
				Tools:      tools,
				ToolChoice: &schemas.ChatToolChoice{ChatToolChoiceStr: schemas.Ptr("auto")},
			},
		}
	}

	t.Run("function tool produces tool config", func(t *testing.T) {
		out, err := gemini.ToGeminiChatCompletionRequest(nil, baseReq([]schemas.ChatTool{
			{Type: schemas.ChatToolTypeFunction, Function: &schemas.ChatToolFunction{
				Name:       "get_weather",
				Parameters: &schemas.ToolFunctionParameters{Type: "object"},
			}},
		}))
		require.NoError(t, err)
		require.NotEmpty(t, out.Tools)
		require.NotNil(t, out.ToolConfig)
		require.NotNil(t, out.ToolConfig.FunctionCallingConfig)
		assert.Equal(t, gemini.FunctionCallingConfigModeAuto, out.ToolConfig.FunctionCallingConfig.Mode)
	})

	t.Run("non-function tool yields no orphan tool config", func(t *testing.T) {
		out, err := gemini.ToGeminiChatCompletionRequest(nil, baseReq([]schemas.ChatTool{
			{Type: schemas.ChatToolTypeCustom, Custom: &schemas.ChatToolCustom{}},
		}))
		require.NoError(t, err)
		assert.Empty(t, out.Tools, "custom tools produce no Gemini declarations")
		assert.Nil(t, out.ToolConfig, "functionCallingConfig without function_declarations is rejected by Gemini")
	})
}

// The outbound converter stamps media resolution only onto parts that actually carry media.
// A text, reasoning or refusal part has nothing to resolve, and Gemini rejects the field there,
// so a block that somehow carries one must not leak it onto a text part.
func TestGenAIPartMediaResolution_NeverStampedOnTextParts(t *testing.T) {
	text := "hello"
	bifrostReq := &schemas.BifrostResponsesRequest{
		Model: "gemini-3.1-flash-lite",
		Input: []schemas.ResponsesMessage{{
			Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
			Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage),
			Content: &schemas.ResponsesMessageContent{
				ContentBlocks: []schemas.ResponsesMessageContentBlock{{
					Type:            schemas.ResponsesInputMessageContentBlockTypeText,
					Text:            &text,
					MediaResolution: &schemas.MediaResolution{Level: "MEDIA_RESOLUTION_HIGH"},
				}},
			},
		}},
	}

	out, err := gemini.ToGeminiResponsesRequest(nil, bifrostReq)
	require.NoError(t, err)
	assert.Nil(t, findPartWithMediaResolution(out),
		"a text part must never carry a media resolution")
}

// The batch path re-marshals each inline body through GeminiBatchGenerateContentRequest, which
// reuses the same Part type, so per-part media resolution was dropped there too.
func TestGenAIPartMediaResolution_SurvivesBatchConversion(t *testing.T) {
	body := map[string]interface{}{
		"contents": []interface{}{map[string]interface{}{
			"role": "user",
			"parts": []interface{}{map[string]interface{}{
				"inlineData":      map[string]interface{}{"mimeType": "image/jpeg", "data": testPixelJPEG},
				"mediaResolution": map[string]interface{}{"level": "MEDIA_RESOLUTION_ULTRA_HIGH"},
			}},
		}},
	}

	batchReq, err := gemini.ToGeminiBatchGenerateContentRequest(body)
	require.NoError(t, err)
	require.NotEmpty(t, batchReq.Contents)
	require.NotEmpty(t, batchReq.Contents[0].Parts)
	got := batchReq.Contents[0].Parts[0].MediaResolution
	require.NotNil(t, got, "batch conversion must preserve per-part media resolution")
	assert.Equal(t, "MEDIA_RESOLUTION_ULTRA_HIGH", got.Level)
}

// BenchmarkGenAIVideoPartRoundTrip measures a /genai video part through decode, Gemini → Bifrost →
// Gemini and encode, without and with videoMetadata (the second case 400'd before it was carried).
func BenchmarkGenAIVideoPartRoundTrip(b *testing.B) {
	const part = `{"fileData":{"fileUri":"https://www.youtube.com/watch?v=abc","mimeType":"video/mp4"}`
	for _, c := range []struct{ name, body string }{
		{"no_video_metadata", `{"contents":[{"role":"user","parts":[` + part + `},{"text":"describe"}]}]}`},
		{"video_metadata", `{"contents":[{"role":"user","parts":[` + part + `,"videoMetadata":{"startOffset":"2s","endOffset":"12s","fps":2}},{"text":"describe"}]}]}`},
	} {
		body := []byte(c.body)
		b.Run(c.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				var req gemini.GeminiGenerationRequest
				if err := sonic.Unmarshal(body, &req); err != nil {
					b.Fatal(err)
				}
				ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
				out, err := gemini.ToGeminiResponsesRequest(nil, req.ToBifrostResponsesRequest(ctx))
				if err != nil {
					b.Fatal(err)
				}
				if _, err := sonic.Marshal(out); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
