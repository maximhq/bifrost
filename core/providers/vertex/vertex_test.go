package vertex_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/maximhq/bifrost/core/internal/llmtests"
	"github.com/maximhq/bifrost/core/providers/gemini"
	"github.com/maximhq/bifrost/core/providers/vertex"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestVertex(t *testing.T) {
	t.Parallel()
	if strings.TrimSpace(os.Getenv("VERTEX_PROJECT_ID")) == "" || strings.TrimSpace(os.Getenv("VERTEX_CREDENTIALS")) == "" {
		t.Skip("Skipping Vertex tests because VERTEX_PROJECT_ID or VERTEX_CREDENTIALS is not set")
	}

	client, ctx, cancel, err := llmtests.SetupTest()
	if err != nil {
		t.Fatalf("Error initializing test setup: %v", err)
	}
	defer cancel()
	defer client.Shutdown()

	rerankModel := strings.TrimSpace(os.Getenv("VERTEX_RERANK_MODEL"))

	// Vertex file operations are GCS-backed: the bucket/prefix are passed via the typed
	// StorageConfig (VERTEX_GCS_BUCKET, optional VERTEX_GCS_PREFIX), not extra_params.
	var fileStorageConfig *schemas.FileStorageConfig
	var batchOutputFolder *schemas.BatchOutputFolder
	if gcsBucket := strings.TrimSpace(os.Getenv("VERTEX_GCS_BUCKET")); gcsBucket != "" {
		gcsPrefix := strings.TrimSpace(os.Getenv("VERTEX_GCS_PREFIX"))
		fileStorageConfig = &schemas.FileStorageConfig{
			GCS: &schemas.GCSStorageConfig{
				Bucket: gcsBucket,
				Prefix: gcsPrefix,
			},
		}
		// Batch output is a gs:// prefix; Vertex writes results into its own subdirectory under it.
		outputURI := "gs://" + gcsBucket
		if gcsPrefix != "" {
			outputURI += "/" + strings.Trim(gcsPrefix, "/")
		}
		outputURI += "/batch-output"
		batchOutputFolder = &schemas.BatchOutputFolder{URL: outputURI}
	}

	testConfig := llmtests.ComprehensiveTestConfig{
		Provider:                 schemas.Vertex,
		ChatModel:                "gemini-2.5-pro",
		PromptCachingModel:       "claude-sonnet-4-5",
		VisionModel:              "claude-sonnet-4-5",
		TextModel:                "", // Vertex doesn't support text completion in newer models
		EmbeddingModel:           "text-multilingual-embedding-002",
		MultimodalEmbeddingModel: "gemini-embedding-2-preview",
		RerankModel:              rerankModel,
		ReasoningModel:           "claude-4.5-haiku",
		WebSearchChatModel:       "claude-sonnet-4-5", // Anthropic web_search is a Claude-on-Vertex tool; Gemini drops it
		ImageGenerationModel:     "gemini-2.5-flash-image",
		ImageEditModel:           "gemini-2.5-flash-image",
		VideoGenerationModel:     "veo-3.1-generate-preview",
		RealtimeModel:            "gemini-3.8-live",
		FileStorageConfig:        fileStorageConfig,
		BatchOutputFolder:        batchOutputFolder,
		Scenarios: llmtests.TestScenarios{
			TextCompletion:               false, // Not supported
			SimpleChat:                   true,
			CompletionStream:             true,
			MultiTurnConversation:        true,
			ToolCalls:                    true,
			ToolCallsStreaming:           true,
			MultipleToolCalls:            true,
			MultipleToolCallsStreaming:   true,
			End2EndToolCalling:           true,
			AutomaticFunctionCall:        true,
			ImageURL:                     false,
			ImageBase64:                  true,
			ImageGeneration:              true,
			ImageGenerationStream:        false,
			ImageEdit:                    true,
			VideoGeneration:              false, // disabled for now because of long running operations
			VideoRetrieve:                false,
			VideoRemix:                   false,
			VideoDownload:                false,
			VideoList:                    false,
			VideoDelete:                  false,
			MultipleImages:               true,
			CompleteEnd2End:              true,
			FileBase64:                   true,
			Embedding:                    true,
			MultimodalEmbedding:          true,
			Rerank:                       rerankModel != "",
			Reasoning:                    true,
			PromptCaching:                true,
			ListModels:                   false,
			CountTokens:                  true,
			StructuredOutputs:            true, // Structured outputs with nullable enum support
			InterleavedThinking:          true,
			EagerInputStreaming:          true, // fine-grained-tool-streaming-2025-05-14 (GA on Vertex)
			ServerToolsViaOpenAIEndpoint: true, // web_search only on Vertex per Table 20 (web_fetch/code_execution skip)
			FileUpload:                   true,
			FileList:                     true,
			FileRetrieve:                 true,
			FileDelete:                   true,
			FileContent:                  true,
			FileBatchInput:               true,
			BatchCreate:                  true,
			Realtime:                     true, // gemini-3.8-live through the translated Live protocol
			BatchList:                    true,
			BatchRetrieve:                true,
			BatchCancel:                  true,
			BatchResults:                 true,
		},
	}

	t.Run("VertexTests", func(t *testing.T) {
		llmtests.RunAllComprehensiveTests(t, client, ctx, testConfig)
	})
}

func TestVertexGeminiChatCompletionPreservesGCSImageURL(t *testing.T) {
	result, err := gemini.ToGeminiChatCompletionRequestWithImageURLSchemes(nil, &schemas.BifrostChatRequest{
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
	}, "http", "https", "gs")

	require.NoError(t, err)
	require.Len(t, result.Contents, 1)
	require.Len(t, result.Contents[0].Parts, 2)
	require.NotNil(t, result.Contents[0].Parts[1].FileData)
	assert.Equal(t, "gs://my-bucket/xxx.png", result.Contents[0].Parts[1].FileData.FileURI)
	assert.Equal(t, "image/png", result.Contents[0].Parts[1].FileData.MIMEType)
}

func TestVertexGeminiResponsesPreservesGCSImageURL(t *testing.T) {
	result, err := gemini.ToGeminiResponsesRequestWithImageURLSchemes(nil, &schemas.BifrostResponsesRequest{
		Provider: schemas.Vertex,
		Model:    "gemini-3-flash-preview",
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
	}, "http", "https", "gs")

	require.NoError(t, err)
	require.Len(t, result.Contents, 1)
	require.Len(t, result.Contents[0].Parts, 2)
	require.NotNil(t, result.Contents[0].Parts[1].FileData)
	assert.Equal(t, "gs://my-bucket/xxx.png", result.Contents[0].Parts[1].FileData.FileURI)
	assert.Equal(t, "image/png", result.Contents[0].Parts[1].FileData.MIMEType)
}

// TestVertexGeminiRejectsUnsupportedScheme guards the upper bound of the Vertex
// scheme allowlist: even though Vertex extends Gemini's defaults with "gs", schemes
// outside that set (file://, ftp://, ...) must still be rejected.
func TestVertexGeminiRejectsUnsupportedScheme(t *testing.T) {
	_, err := gemini.ToGeminiChatCompletionRequestWithImageURLSchemes(nil, &schemas.BifrostChatRequest{
		Model: "gemini-3-flash-preview",
		Input: []schemas.ChatMessage{
			{
				Role: schemas.ChatMessageRoleUser,
				Content: &schemas.ChatMessageContent{
					ContentBlocks: []schemas.ChatContentBlock{
						{
							Type: schemas.ChatContentBlockTypeImage,
							ImageURLStruct: &schemas.ChatInputImage{
								URL: "file:///etc/passwd",
							},
						},
					},
				},
			},
		},
	}, "http", "https", "gs")

	require.Error(t, err)
	assert.Contains(t, err.Error(), `URL scheme "file" is not allowed`)
}

// TestVertexCountTokensRejectsUnsupportedModelBeforeDownloadingAudio pins the ordering
// in CountTokens: a model whose publisher has no count-tokens endpoint (Mistral, ...)
// must be rejected before any URL resolution runs, so its remote media is never
// downloaded for a request that can only fail. The input_audio URL points at a live
// server that counts hits; a regression that resolves URLs first surfaces a download
// error instead of the configuration error, and the hit count must stay at zero.
func TestVertexCountTokensRejectsUnsupportedModelBeforeDownloadingAudio(t *testing.T) {
	var audioHits atomic.Int32
	audioServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		audioHits.Add(1)
		w.Header().Set("Content-Type", "audio/mpeg")
		_, _ = w.Write([]byte("audio-bytes"))
	}))
	defer audioServer.Close()

	config := &schemas.ProviderConfig{NetworkConfig: schemas.NetworkConfig{DefaultRequestTimeoutInSeconds: 10}}
	config.CheckAndSetDefaults()
	provider, err := vertex.NewVertexProvider(config, nil)
	if err != nil {
		t.Fatalf("NewVertexProvider: %v", err)
	}

	key := schemas.Key{VertexKeyConfig: &schemas.VertexKeyConfig{
		ProjectID:       *schemas.NewSecretVar("proj"),
		Region:          *schemas.NewSecretVar("global"),
		AuthCredentials: *schemas.NewSecretVar("test-credentials"),
	}}
	request := &schemas.BifrostResponsesRequest{
		Provider: schemas.Vertex,
		Model:    "mistral-small-2503",
		Input: []schemas.ResponsesMessage{
			{
				Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
				Content: &schemas.ResponsesMessageContent{
					ContentBlocks: []schemas.ResponsesMessageContentBlock{
						{
							Type: schemas.ResponsesInputMessageContentBlockTypeAudio,
							Audio: &schemas.ResponsesInputMessageContentBlockAudio{
								Format: "mp3",
								URL:    audioServer.URL + "/clip.mp3",
							},
						},
					},
				},
			},
		},
	}

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	_, bifrostErr := provider.CountTokens(ctx, key, request)
	require.NotNil(t, bifrostErr, "CountTokens for an unsupported model must fail")
	assert.Contains(t, bifrostErr.GetErrorString(), "count tokens is not supported for model: mistral-small-2503")
	assert.Equal(t, int32(0), audioHits.Load(), "audio URL must not be downloaded for a rejected model")
}

// TestVertexCountTokensNormalizesPaddedNumericModel pins that CountTokens normalizes
// the model the same way the Gemini converter does before its family check and
// endpoint selection, so a fine-tuned numeric ID with surrounding whitespace is
// routed to the numeric countTokens endpoint (which needs a project number) instead
// of being rejected as an unsupported publisher.
func TestVertexCountTokensNormalizesPaddedNumericModel(t *testing.T) {
	config := &schemas.ProviderConfig{NetworkConfig: schemas.NetworkConfig{DefaultRequestTimeoutInSeconds: 10}}
	config.CheckAndSetDefaults()
	provider, err := vertex.NewVertexProvider(config, nil)
	if err != nil {
		t.Fatalf("NewVertexProvider: %v", err)
	}

	key := schemas.Key{VertexKeyConfig: &schemas.VertexKeyConfig{
		ProjectID:       *schemas.NewSecretVar("proj"),
		Region:          *schemas.NewSecretVar("us-central1"),
		AuthCredentials: *schemas.NewSecretVar("test-credentials"),
	}}
	request := &schemas.BifrostResponsesRequest{
		Provider: schemas.Vertex,
		Model:    " 123 ",
		Input: []schemas.ResponsesMessage{
			{
				Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
				Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hello")},
			},
		},
	}

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	_, bifrostErr := provider.CountTokens(ctx, key, request)
	require.NotNil(t, bifrostErr, "no project number is configured, so the numeric endpoint must refuse")
	assert.NotContains(t, bifrostErr.GetErrorString(), "count tokens is not supported")
	assert.Contains(t, bifrostErr.GetErrorString(), "project number is not set for fine-tuned models")
}
