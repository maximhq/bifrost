// Package integrations provides a generic router framework for handling different LLM provider APIs.
//
// CENTRALIZED STREAMING ARCHITECTURE:
//
// This package implements a centralized streaming approach where all stream handling logic
// is consolidated in the GenericRouter, eliminating the need for provider-specific StreamHandler
// implementations. The key components are:
//
// 1. StreamConfig: Defines streaming configuration for each route, including:
//   - ResponseConverter: Converts BifrostResponse to provider-specific streaming format
//   - ErrorConverter: Converts BifrostError to provider-specific streaming error format
//
// 2. Centralized Stream Processing: The GenericRouter handles all streaming logic:
//   - SSE header management
//   - Stream channel processing
//   - Error handling and conversion
//   - Response formatting and flushing
//   - Stream closure (handled automatically by provider implementation)
//
// 3. Provider-Specific Type Conversion: Integration types.go files only handle type conversion:
//   - Derive{Provider}StreamFromBifrostResponse: Convert responses to streaming format
//   - Derive{Provider}StreamFromBifrostError: Convert errors to streaming error format
//
// BENEFITS:
// - Eliminates code duplication across provider-specific stream handlers
// - Centralizes streaming logic for consistency and maintainability
// - Separates concerns: routing logic vs type conversion
// - Automatic stream closure management by provider implementations
// - Consistent error handling across all providers
//
// USAGE EXAMPLE:
//
//	routes := []RouteConfig{
//	  {
//	    Path: "/openai/chat/completions",
//	    Method: "POST",
//	    // ... other configs ...
//	    StreamConfig: &StreamConfig{
//	      ResponseConverter: func(resp *schemas.BifrostResponse) (interface{}, error) {
//	        return DeriveOpenAIStreamFromBifrostResponse(resp), nil
//	      },
//	      ErrorConverter: func(err *schemas.BifrostError) interface{} {
//	        return DeriveOpenAIStreamFromBifrostError(err)
//	      },
//	    },
//	  },
//	}
package integrations

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws/protocol/eventstream"
	"github.com/bytedance/sonic"
	"github.com/fasthttp/router"
	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/providers/anthropic"
	"github.com/maximhq/bifrost/core/providers/bedrock"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/logstore"
	"github.com/maximhq/bifrost/framework/modelcatalog"
	"github.com/maximhq/bifrost/framework/passthroughparse"
	"github.com/maximhq/bifrost/plugins/governance"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/tidwall/gjson"
	"github.com/valyala/fasthttp"
)

// ExtensionRouter defines the interface that all integration routers must implement
// to register their routes with the main HTTP router.
type ExtensionRouter interface {
	RegisterRoutes(r *router.Router, middlewares ...schemas.BifrostHTTPMiddleware)
}

// StreamingRequest interface for requests that support streaming
type StreamingRequest interface {
	IsStreamingRequested() bool
}

// RequestWithSettableExtraParams is implemented by request types that accept
// provider-specific extra parameters via the extra_params JSON key. The
// integration router extracts extra_params from the raw request body and
// passes them through so they propagate to the downstream provider.
type RequestWithSettableExtraParams interface {
	SetExtraParams(params map[string]interface{})
}

// BatchRequest wraps a Bifrost batch request with its type information.
type BatchRequest struct {
	Type            schemas.RequestType
	CreateRequest   *schemas.BifrostBatchCreateRequest
	ListRequest     *schemas.BifrostBatchListRequest
	RetrieveRequest *schemas.BifrostBatchRetrieveRequest
	CancelRequest   *schemas.BifrostBatchCancelRequest
	DeleteRequest   *schemas.BifrostBatchDeleteRequest
	ResultsRequest  *schemas.BifrostBatchResultsRequest
}

// FileRequest wraps a Bifrost file request with its type information.
type FileRequest struct {
	Type            schemas.RequestType
	UploadRequest   *schemas.BifrostFileUploadRequest
	ListRequest     *schemas.BifrostFileListRequest
	RetrieveRequest *schemas.BifrostFileRetrieveRequest
	DeleteRequest   *schemas.BifrostFileDeleteRequest
	ContentRequest  *schemas.BifrostFileContentRequest
}

// ContainerRequest wraps a Bifrost container request with its type information.
type ContainerRequest struct {
	Type            schemas.RequestType
	CreateRequest   *schemas.BifrostContainerCreateRequest
	ListRequest     *schemas.BifrostContainerListRequest
	RetrieveRequest *schemas.BifrostContainerRetrieveRequest
	DeleteRequest   *schemas.BifrostContainerDeleteRequest
}

// ContainerFileRequest is a wrapper for Bifrost container file requests.
type ContainerFileRequest struct {
	Type            schemas.RequestType
	CreateRequest   *schemas.BifrostContainerFileCreateRequest
	ListRequest     *schemas.BifrostContainerFileListRequest
	RetrieveRequest *schemas.BifrostContainerFileRetrieveRequest
	ContentRequest  *schemas.BifrostContainerFileContentRequest
	DeleteRequest   *schemas.BifrostContainerFileDeleteRequest
}

// CachedContentRequest wraps a Bifrost cached content request with its type information.
// Used by Gemini and Vertex AI integrations for the named cached content lifecycle.
type CachedContentRequest struct {
	Type            schemas.RequestType
	CreateRequest   *schemas.BifrostCachedContentCreateRequest
	ListRequest     *schemas.BifrostCachedContentListRequest
	RetrieveRequest *schemas.BifrostCachedContentRetrieveRequest
	UpdateRequest   *schemas.BifrostCachedContentUpdateRequest
	DeleteRequest   *schemas.BifrostCachedContentDeleteRequest
}

// BatchRequestConverter is a function that converts integration-specific batch requests to Bifrost format.
type BatchRequestConverter func(ctx *schemas.BifrostContext, req interface{}) (*BatchRequest, error)

// FileRequestConverter is a function that converts integration-specific file requests to Bifrost format.
type FileRequestConverter func(ctx *schemas.BifrostContext, req interface{}) (*FileRequest, error)

// ContainerRequestConverter is a function that converts integration-specific container requests to Bifrost format.
type ContainerRequestConverter func(ctx *schemas.BifrostContext, req interface{}) (*ContainerRequest, error)

// ContainerFileRequestConverter is a function that converts integration-specific container file requests to Bifrost format.
type ContainerFileRequestConverter func(ctx *schemas.BifrostContext, req interface{}) (*ContainerFileRequest, error)

// CachedContentRequestConverter is a function that converts integration-specific cached content requests to Bifrost format.
type CachedContentRequestConverter func(ctx *schemas.BifrostContext, req interface{}) (*CachedContentRequest, error)

// CachedContentCreateResponseConverter converts BifrostCachedContentCreateResponse to integration format.
type CachedContentCreateResponseConverter func(ctx *schemas.BifrostContext, resp *schemas.BifrostCachedContentCreateResponse) (interface{}, error)

// CachedContentListResponseConverter converts BifrostCachedContentListResponse to integration format.
type CachedContentListResponseConverter func(ctx *schemas.BifrostContext, resp *schemas.BifrostCachedContentListResponse) (interface{}, error)

// CachedContentRetrieveResponseConverter converts BifrostCachedContentRetrieveResponse to integration format.
type CachedContentRetrieveResponseConverter func(ctx *schemas.BifrostContext, resp *schemas.BifrostCachedContentRetrieveResponse) (interface{}, error)

// CachedContentUpdateResponseConverter converts BifrostCachedContentUpdateResponse to integration format.
type CachedContentUpdateResponseConverter func(ctx *schemas.BifrostContext, resp *schemas.BifrostCachedContentUpdateResponse) (interface{}, error)

// CachedContentDeleteResponseConverter converts BifrostCachedContentDeleteResponse to integration format.
type CachedContentDeleteResponseConverter func(ctx *schemas.BifrostContext, resp *schemas.BifrostCachedContentDeleteResponse) (interface{}, error)

// RequestConverter is a function that converts integration-specific requests to Bifrost format.
// It takes the parsed request object and returns a BifrostRequest ready for processing.
type RequestConverter func(ctx *schemas.BifrostContext, req interface{}) (*schemas.BifrostRequest, error)

// ListModelsResponseConverter is a function that converts BifrostListModelsResponse to integration-specific format.
// It takes a BifrostListModelsResponse and returns the format expected by the specific integration.
type ListModelsResponseConverter func(ctx *schemas.BifrostContext, resp *schemas.BifrostListModelsResponse) (interface{}, error)

// ModelRetrieveResponseConverter is a function that converts BifrostModelRetrieveResponse to integration-specific format.
// It takes a BifrostModelRetrieveResponse and returns the format expected by the specific integration.
type ModelRetrieveResponseConverter func(ctx *schemas.BifrostContext, resp *schemas.BifrostModelRetrieveResponse) (interface{}, error)

// TextResponseConverter is a function that converts BifrostTextCompletionResponse to integration-specific format.
// It takes a BifrostTextCompletionResponse and returns the format expected by the specific integration.
type TextResponseConverter func(ctx *schemas.BifrostContext, resp *schemas.BifrostTextCompletionResponse) (interface{}, error)

// ChatResponseConverter is a function that converts BifrostChatResponse to integration-specific format.
// It takes a BifrostChatResponse and returns the format expected by the specific integration.
type ChatResponseConverter func(ctx *schemas.BifrostContext, resp *schemas.BifrostChatResponse) (interface{}, error)

// AsyncChatResponseConverter is a function that converts an async job response to an integration-specific format.
// It takes an async job response and a method to convert the chat response, and returns the integration-specific format, extra headers, and an error.
type AsyncChatResponseConverter func(ctx *schemas.BifrostContext, resp *schemas.AsyncJobResponse, chatResponseConverter ChatResponseConverter) (interface{}, map[string]string, error)

// ResponsesResponseConverter is a function that converts BifrostResponsesResponse to integration-specific format.
// It takes a BifrostResponsesResponse and returns the format expected by the specific integration.
type ResponsesResponseConverter func(ctx *schemas.BifrostContext, resp *schemas.BifrostResponsesResponse) (interface{}, error)

// ResponsesDeleteResponseConverter renders a Responses delete result in an integration's shape.
type ResponsesDeleteResponseConverter func(ctx *schemas.BifrostContext, resp *schemas.BifrostResponsesDeleteResponse) (interface{}, error)

// AsyncResponsesResponseConverter is a function that converts an async job response to an integration-specific format.
// It takes an async job response and a method to convert the responses response, and returns the integration-specific format, extra headers, and an error.
type AsyncResponsesResponseConverter func(ctx *schemas.BifrostContext, resp *schemas.AsyncJobResponse, responsesResponseConverter ResponsesResponseConverter) (interface{}, map[string]string, error)

// EmbeddingResponseConverter is a function that converts BifrostEmbeddingResponse to integration-specific format.
// It takes a BifrostEmbeddingResponse and returns the format expected by the specific integration.
type EmbeddingResponseConverter func(ctx *schemas.BifrostContext, resp *schemas.BifrostEmbeddingResponse) (interface{}, error)

// RerankResponseConverter is a function that converts BifrostRerankResponse to integration-specific format.
// It takes a BifrostRerankResponse and returns the format expected by the specific integration.
type RerankResponseConverter func(ctx *schemas.BifrostContext, resp *schemas.BifrostRerankResponse) (interface{}, error)

// DecisionResponseConverter is a function that converts BifrostDecisionResponse to integration-specific format.
// It takes a BifrostDecisionResponse and returns the format expected by the specific integration.
type DecisionResponseConverter func(ctx *schemas.BifrostContext, resp *schemas.BifrostDecisionResponse) (interface{}, error)

// OCRResponseConverter is a function that converts BifrostOCRResponse to integration-specific format.
// It takes a BifrostOCRResponse and returns the format expected by the specific integration.
type OCRResponseConverter func(ctx *schemas.BifrostContext, resp *schemas.BifrostOCRResponse) (interface{}, error)

// SpeechResponseConverter is a function that converts BifrostSpeechResponse to integration-specific format.
// It takes a BifrostSpeechResponse and returns the format expected by the specific integration.
type SpeechResponseConverter func(ctx *schemas.BifrostContext, resp *schemas.BifrostSpeechResponse) (interface{}, error)

// TranscriptionResponseConverter is a function that converts BifrostTranscriptionResponse to integration-specific format.
// It takes a BifrostTranscriptionResponse and returns the format expected by the specific integration.
type TranscriptionResponseConverter func(ctx *schemas.BifrostContext, resp *schemas.BifrostTranscriptionResponse) (interface{}, error)

// BatchCreateResponseConverter is a function that converts BifrostBatchCreateResponse to integration-specific format.
// It takes a BifrostBatchCreateResponse and returns the format expected by the specific integration.
type BatchCreateResponseConverter func(ctx *schemas.BifrostContext, resp *schemas.BifrostBatchCreateResponse) (interface{}, error)

// BatchListResponseConverter is a function that converts BifrostBatchListResponse to integration-specific format.
// It takes a BifrostBatchListResponse and returns the format expected by the specific integration.
type BatchListResponseConverter func(ctx *schemas.BifrostContext, resp *schemas.BifrostBatchListResponse) (interface{}, error)

// BatchRetrieveResponseConverter is a function that converts BifrostBatchRetrieveResponse to integration-specific format.
// It takes a BifrostBatchRetrieveResponse and returns the format expected by the specific integration.
type BatchRetrieveResponseConverter func(ctx *schemas.BifrostContext, resp *schemas.BifrostBatchRetrieveResponse) (interface{}, error)

// BatchCancelResponseConverter is a function that converts BifrostBatchCancelResponse to integration-specific format.
// It takes a BifrostBatchCancelResponse and returns the format expected by the specific integration.
type BatchCancelResponseConverter func(ctx *schemas.BifrostContext, resp *schemas.BifrostBatchCancelResponse) (interface{}, error)

// BatchResultsResponseConverter is a function that converts BifrostBatchResultsResponse to integration-specific format.
// It takes a BifrostBatchResultsResponse and returns the format expected by the specific integration.
type BatchResultsResponseConverter func(ctx *schemas.BifrostContext, resp *schemas.BifrostBatchResultsResponse) (interface{}, error)

// BatchDeleteResponseConverter is a function that converts BifrostBatchDeleteResponse to integration-specific format.
// It takes a BifrostBatchDeleteResponse and returns the format expected by the specific integration.
type BatchDeleteResponseConverter func(ctx *schemas.BifrostContext, resp *schemas.BifrostBatchDeleteResponse) (interface{}, error)

// FileUploadResponseConverter is a function that converts BifrostFileUploadResponse to integration-specific format.
// It takes a BifrostFileUploadResponse and returns the format expected by the specific integration.
type FileUploadResponseConverter func(ctx *schemas.BifrostContext, resp *schemas.BifrostFileUploadResponse) (interface{}, error)

// FileListResponseConverter is a function that converts BifrostFileListResponse to integration-specific format.
// It takes a BifrostFileListResponse and returns the format expected by the specific integration.
type FileListResponseConverter func(ctx *schemas.BifrostContext, resp *schemas.BifrostFileListResponse) (interface{}, error)

// FileRetrieveResponseConverter is a function that converts BifrostFileRetrieveResponse to integration-specific format.
// It takes a BifrostFileRetrieveResponse and returns the format expected by the specific integration.
type FileRetrieveResponseConverter func(ctx *schemas.BifrostContext, resp *schemas.BifrostFileRetrieveResponse) (interface{}, error)

// FileDeleteResponseConverter is a function that converts BifrostFileDeleteResponse to integration-specific format.
// It takes a BifrostFileDeleteResponse and returns the format expected by the specific integration.
type FileDeleteResponseConverter func(ctx *schemas.BifrostContext, resp *schemas.BifrostFileDeleteResponse) (interface{}, error)

// FileContentResponseConverter is a function that converts BifrostFileContentResponse to integration-specific format.
// It takes a BifrostFileContentResponse and returns the format expected by the specific integration.
// Note: This may return binary data or a wrapper object depending on the integration.
type FileContentResponseConverter func(ctx *schemas.BifrostContext, resp *schemas.BifrostFileContentResponse) (interface{}, error)

// ContainerCreateResponseConverter is a function that converts BifrostContainerCreateResponse to integration-specific format.
// It takes a BifrostContainerCreateResponse and returns the format expected by the specific integration.
type ContainerCreateResponseConverter func(ctx *schemas.BifrostContext, resp *schemas.BifrostContainerCreateResponse) (interface{}, error)

// ContainerListResponseConverter is a function that converts BifrostContainerListResponse to integration-specific format.
// It takes a BifrostContainerListResponse and returns the format expected by the specific integration.
type ContainerListResponseConverter func(ctx *schemas.BifrostContext, resp *schemas.BifrostContainerListResponse) (interface{}, error)

// ContainerRetrieveResponseConverter is a function that converts BifrostContainerRetrieveResponse to integration-specific format.
// It takes a BifrostContainerRetrieveResponse and returns the format expected by the specific integration.
type ContainerRetrieveResponseConverter func(ctx *schemas.BifrostContext, resp *schemas.BifrostContainerRetrieveResponse) (interface{}, error)

// ContainerDeleteResponseConverter is a function that converts BifrostContainerDeleteResponse to integration-specific format.
// It takes a BifrostContainerDeleteResponse and returns the format expected by the specific integration.
type ContainerDeleteResponseConverter func(ctx *schemas.BifrostContext, resp *schemas.BifrostContainerDeleteResponse) (interface{}, error)

// ContainerFileCreateResponseConverter is a function that converts BifrostContainerFileCreateResponse to integration-specific format.
// It takes a BifrostContainerFileCreateResponse and returns the format expected by the specific integration.
type ContainerFileCreateResponseConverter func(ctx *schemas.BifrostContext, resp *schemas.BifrostContainerFileCreateResponse) (interface{}, error)

// ContainerFileListResponseConverter is a function that converts BifrostContainerFileListResponse to integration-specific format.
// It takes a BifrostContainerFileListResponse and returns the format expected by the specific integration.
type ContainerFileListResponseConverter func(ctx *schemas.BifrostContext, resp *schemas.BifrostContainerFileListResponse) (interface{}, error)

// ContainerFileRetrieveResponseConverter is a function that converts BifrostContainerFileRetrieveResponse to integration-specific format.
// It takes a BifrostContainerFileRetrieveResponse and returns the format expected by the specific integration.
type ContainerFileRetrieveResponseConverter func(ctx *schemas.BifrostContext, resp *schemas.BifrostContainerFileRetrieveResponse) (interface{}, error)

// ContainerFileContentResponseConverter is a function that converts BifrostContainerFileContentResponse to integration-specific format.
// It takes a BifrostContainerFileContentResponse and returns the format expected by the specific integration.
type ContainerFileContentResponseConverter func(ctx *schemas.BifrostContext, resp *schemas.BifrostContainerFileContentResponse) (interface{}, error)

// ContainerFileDeleteResponseConverter is a function that converts BifrostContainerFileDeleteResponse to integration-specific format.
// It takes a BifrostContainerFileDeleteResponse and returns the format expected by the specific integration.
type ContainerFileDeleteResponseConverter func(ctx *schemas.BifrostContext, resp *schemas.BifrostContainerFileDeleteResponse) (interface{}, error)

// CountTokensResponseConverter is a function that converts BifrostCountTokensResponse to integration-specific format.
// It takes a BifrostCountTokensResponse and returns the format expected by the specific integration.
type CountTokensResponseConverter func(ctx *schemas.BifrostContext, resp *schemas.BifrostCountTokensResponse) (interface{}, error)

// CompactionResponseConverter is a function that converts BifrostCompactionResponse to integration-specific format.
type CompactionResponseConverter func(ctx *schemas.BifrostContext, resp *schemas.BifrostCompactionResponse) (interface{}, error)

// TextStreamResponseConverter is a function that converts BifrostTextCompletionResponse to integration-specific streaming format.
// It takes a BifrostTextCompletionResponse and returns the event type and the streaming format expected by the specific integration.
type TextStreamResponseConverter func(ctx *schemas.BifrostContext, resp *schemas.BifrostTextCompletionResponse) (string, interface{}, error)

// ChatStreamResponseConverter is a function that converts BifrostChatResponse to integration-specific streaming format.
// It takes a BifrostChatResponse and returns the event type and the streaming format expected by the specific integration.
type ChatStreamResponseConverter func(ctx *schemas.BifrostContext, resp *schemas.BifrostChatResponse) (string, interface{}, error)

// ResponsesStreamResponseConverter is a function that converts BifrostResponsesStreamResponse to integration-specific streaming format.
// It takes a BifrostResponsesStreamResponse and returns a single event type and payload, which can itself encode one or more SSE events if needed by the integration.
type ResponsesStreamResponseConverter func(ctx *schemas.BifrostContext, resp *schemas.BifrostResponsesStreamResponse) (string, interface{}, error)

// SpeechStreamResponseConverter is a function that converts BifrostSpeechStreamResponse to integration-specific streaming format.
// It takes a BifrostSpeechStreamResponse and returns the event type and the streaming format expected by the specific integration.
type SpeechStreamResponseConverter func(ctx *schemas.BifrostContext, resp *schemas.BifrostSpeechStreamResponse) (string, interface{}, error)

// TranscriptionStreamResponseConverter is a function that converts BifrostTranscriptionStreamResponse to integration-specific streaming format.
// It takes a BifrostTranscriptionStreamResponse and returns the event type and the streaming format expected by the specific integration.
type TranscriptionStreamResponseConverter func(ctx *schemas.BifrostContext, resp *schemas.BifrostTranscriptionStreamResponse) (string, interface{}, error)

// ImageGenerationResponseConverter is a function that converts BifrostImageGenerationResponse to integration-specific format.
// It takes a BifrostImageGenerationResponse and returns the format expected by the specific integration.
type ImageGenerationResponseConverter func(ctx *schemas.BifrostContext, resp *schemas.BifrostImageGenerationResponse) (interface{}, error)

// ImageGenerationStreamResponseConverter is a function that converts BifrostImageGenerationStreamResponse to integration-specific streaming format.
// It takes a BifrostImageGenerationStreamResponse and returns the event type and the streaming format expected by the specific integration.
type ImageGenerationStreamResponseConverter func(ctx *schemas.BifrostContext, resp *schemas.BifrostImageGenerationStreamResponse) (string, interface{}, error)

// ImageEditResponseConverter is a function that converts BifrostImageGenerationResponse to integration-specific format.
// It takes a BifrostImageGenerationResponse and returns the format expected by the specific integration.
type ImageEditResponseConverter func(ctx *schemas.BifrostContext, resp *schemas.BifrostImageGenerationResponse) (interface{}, error)

// VideoGenerationResponseConverter is a function that converts BifrostVideoGenerationResponse to integration-specific format.
// It takes a BifrostVideoGenerationResponse and returns the format expected by the specific integration.
type VideoGenerationResponseConverter func(ctx *schemas.BifrostContext, resp *schemas.BifrostVideoGenerationResponse) (interface{}, error)

// VideoDownloadResponseConverter is a function that converts BifrostVideoDownloadResponse to integration-specific format.
// It takes a BifrostVideoDownloadResponse and returns the format expected by the specific integration.
type VideoDownloadResponseConverter func(ctx *schemas.BifrostContext, resp *schemas.BifrostVideoDownloadResponse) (interface{}, error)

// VideoRetrieveAsDownloadConverter is a function that converts BifrostVideoGenerationResponse to integration-specific format.
// It takes a BifrostVideoGenerationResponse and returns the format expected by the specific integration.
type VideoRetrieveAsDownloadConverter func(ctx *schemas.BifrostContext, resp *schemas.BifrostVideoGenerationResponse) (interface{}, error)

// VideoDeleteResponseConverter is a function that converts BifrostVideoDeleteResponse to integration-specific format.
// It takes a BifrostVideoDeleteResponse and returns the format expected by the specific integration.
type VideoDeleteResponseConverter func(ctx *schemas.BifrostContext, resp *schemas.BifrostVideoDeleteResponse) (interface{}, error)

// VideoListResponseConverter is a function that converts BifrostVideoListResponse to integration-specific format.
// It takes a BifrostVideoListResponse and returns the format expected by the specific integration.
type VideoListResponseConverter func(ctx *schemas.BifrostContext, resp *schemas.BifrostVideoListResponse) (interface{}, error)

// ErrorConverter is a function that converts BifrostError to integration-specific format.
// It takes a BifrostError and returns the format expected by the specific integration.
type ErrorConverter func(ctx *schemas.BifrostContext, err *schemas.BifrostError) interface{}

// StreamErrorConverter is a function that converts BifrostError to integration-specific streaming error format.
// It takes a BifrostError and returns the streaming error format expected by the specific integration.
type StreamErrorConverter func(ctx *schemas.BifrostContext, err *schemas.BifrostError) interface{}

// StreamCleanupFunc releases per-stream provider state once the transport has
// finished converting the stream's chunks. It runs from the producer's deferred
// cleanup, after the chunk loop has drained, so a stream that ends without a
// terminal frame still reclaims what it opened.
type StreamCleanupFunc func(ctx *schemas.BifrostContext)

// RequestParser is a function that handles custom request body parsing.
// It replaces the default JSON parsing when configured (e.g., for multipart/form-data).
// The parser should populate the provided request object from the fasthttp context.
// If it returns an error, the request processing stops.
type RequestParser func(ctx *fasthttp.RequestCtx, req interface{}) error

// rawBodyForRequest returns the raw body to attach to a Bifrost request. rawBody
// aliases fasthttp's pooled body buffer, which the next request on the same
// keep-alive connection reuses; an async job reads it after the 202 is sent, so
// async requests get their own copy. Synchronous requests finish with the body
// before fasthttp resets the ctx, so they keep the zero-copy alias.
func rawBodyForRequest(ctx *fasthttp.RequestCtx, rawBody []byte) []byte {
	if len(ctx.Request.Header.Peek(schemas.AsyncHeaderCreate)) == 0 {
		return rawBody
	}
	return bytes.Clone(rawBody)
}

func parseJSONRequestBody(rawBody []byte, req interface{}) error {
	if len(rawBody) == 0 {
		return nil
	}
	if err := sonic.Unmarshal(rawBody, req); err != nil {
		return fmt.Errorf("invalid JSON request body (length %d): %w", len(rawBody), err)
	}
	return nil
}

// PreRequestCallback is called after parsing the request but before processing through Bifrost.
// It can be used to modify the request object (e.g., extract model from URL parameters)
// or perform validation. If it returns an error, the request processing stops.
// It can also modify the bifrost context based on the request context before it is given to Bifrost.
type PreRequestCallback func(ctx *fasthttp.RequestCtx, bifrostCtx *schemas.BifrostContext, req interface{}) error

// PostRequestCallback is called after processing the request but before sending the response.
// It can be used to modify the response or perform additional logging/metrics.
// If it returns an error, an error response is sent instead of the success response.
type PostRequestCallback func(ctx *fasthttp.RequestCtx, req interface{}, resp interface{}) error

// HTTPRequestTypeGetter is a function type that accepts only a *fasthttp.RequestCtx and
// returns a schemas.RequestType indicating the HTTP request type derived from the context.
type HTTPRequestTypeGetter func(ctx *fasthttp.RequestCtx) schemas.RequestType

// ShortCircuit is a function that determines if the request should be short-circuited.
type ShortCircuit func(ctx *fasthttp.RequestCtx, bifrostCtx *schemas.BifrostContext, req interface{}) (bool, error)

// AccessResolver narrows the provider fan-out of a models listing to what the request may reach:
// a provider reachable only through a grant composed onto the request is asked, one the
// composition removed is not. Without it, every configured provider is asked and governance drops
// the ones the request may not use from the answer, so the upstream calls to them are spent for
// nothing and their failures fill request logs with expected errors.
//
// Narrowing is the whole job, so an implementation must leave the fan-out it was given alone
// whenever it cannot narrow: a request with nothing resolved (no key presented, or no governance
// wired) is unrestricted, and so is a request nothing settled who it is, which is refused where
// that matters and a listing is not that.
//
// Routes that list models take one of these the way the inference handler takes its models
// manager, because both answer the same question about the same request.
type AccessResolver interface {
	NarrowListModelsProviders(bifrostCtx *schemas.BifrostContext)
}

// StreamConfig defines streaming-specific configuration for an integration
//
// SSE FORMAT BEHAVIOR:
//
// The ResponseConverter and ErrorConverter functions in StreamConfig can return either:
//
// 1. OBJECTS (interface{} that's not a string):
//   - Will be JSON marshaled and sent as standard SSE: data: {json}\n\n
//   - Use this for most providers (OpenAI, Google, etc.)
//   - Example: return map[string]interface{}{"delta": {"content": "hello"}}
//   - Result: data: {"delta":{"content":"hello"}}\n\n
//
// 2. STRINGS:
//   - Will be sent directly as-is without any modification
//   - Use this for providers requiring custom SSE event types (Anthropic, etc.)
//   - Example: return "event: content_block_delta\ndata: {\"type\":\"text\"}\n\n"
//   - Result: event: content_block_delta
//     data: {"type":"text"}
//
// Choose the appropriate return type based on your provider's SSE specification.
type StreamConfig struct {
	TextStreamResponseConverter            TextStreamResponseConverter            // Function to convert BifrostTextCompletionResponse to streaming format
	ChatStreamResponseConverter            ChatStreamResponseConverter            // Function to convert BifrostChatResponse to streaming format
	ResponsesStreamResponseConverter       ResponsesStreamResponseConverter       // Function to convert BifrostResponsesResponse to streaming format
	SpeechStreamResponseConverter          SpeechStreamResponseConverter          // Function to convert BifrostSpeechResponse to streaming format
	TranscriptionStreamResponseConverter   TranscriptionStreamResponseConverter   // Function to convert BifrostTranscriptionResponse to streaming format
	ImageGenerationStreamResponseConverter ImageGenerationStreamResponseConverter // Function to convert BifrostImageGenerationStreamResponse to streaming format
	ErrorConverter                         StreamErrorConverter                   // Function to convert BifrostError to streaming error format
	Cleanup                                StreamCleanupFunc                      // Releases per-stream provider state after the chunk loop drains
	HeartbeatFraming                       lib.SSEHeartbeatFraming                // Wire framing for no-op SSE heartbeat comments
	RawAudio                               bool                                   // Stream a speech stream as its audio bytes alone, with no SSE framing
}

type RouteConfigType string

const (
	RouteConfigTypeOpenAI     RouteConfigType = "openai"
	RouteConfigTypeAnthropic  RouteConfigType = "anthropic"
	RouteConfigTypeGenAI      RouteConfigType = "genai"
	RouteConfigTypeBedrock    RouteConfigType = "bedrock"
	RouteConfigTypeCohere     RouteConfigType = "cohere"
	RouteConfigTypeTypesafe   RouteConfigType = "typesafe"
	RouteConfigTypeAzure      RouteConfigType = "azure"
	RouteConfigTypeElevenlabs RouteConfigType = "elevenlabs"
)

// RouteConfig defines the configuration for a single route in an integration.
// It specifies the path, method, and handlers for request/response conversion.
type RouteConfig struct {
	review                                 *safeguardReview                       // Set only on the per-request route copy.
	Type                                   RouteConfigType                        // Type of the route
	Path                                   string                                 // HTTP path pattern (e.g., "/openai/v1/chat/completions")
	Method                                 string                                 // HTTP method (POST, GET, PUT, DELETE)
	GetHTTPRequestType                     HTTPRequestTypeGetter                  // Function to get the HTTP request type from the context (SHOULD NOT BE NIL)
	GetRequestTypeInstance                 func(ctx context.Context) interface{}  // Factory function to create request instance (SHOULD NOT BE NIL)
	RequestParser                          RequestParser                          // Optional: custom request parsing (e.g., multipart/form-data)
	RequestConverter                       RequestConverter                       // Function to convert request to BifrostRequest (for inference requests)
	BatchRequestConverter                  BatchRequestConverter                  // Function to convert request to BatchRequest (for batch operations)
	FileRequestConverter                   FileRequestConverter                   // Function to convert request to FileRequest (for file operations)
	ContainerRequestConverter              ContainerRequestConverter              // Function to convert request to ContainerRequest (for container operations)
	ContainerFileRequestConverter          ContainerFileRequestConverter          // Function to convert request to ContainerFileRequest (for container file operations)
	CachedContentRequestConverter          CachedContentRequestConverter          // Function to convert request to CachedContentRequest (for cached content lifecycle)
	CachedContentCreateResponseConverter   CachedContentCreateResponseConverter   // Optional response converter for cached content create
	CachedContentListResponseConverter     CachedContentListResponseConverter     // Optional response converter for cached content list
	CachedContentRetrieveResponseConverter CachedContentRetrieveResponseConverter // Optional response converter for cached content retrieve
	CachedContentUpdateResponseConverter   CachedContentUpdateResponseConverter   // Optional response converter for cached content update
	CachedContentDeleteResponseConverter   CachedContentDeleteResponseConverter   // Optional response converter for cached content delete
	ListModelsResponseConverter            ListModelsResponseConverter            // Function to convert BifrostListModelsResponse to integration format (SHOULD NOT BE NIL)
	ModelRetrieveResponseConverter         ModelRetrieveResponseConverter         // Function to convert BifrostModelRetrieveResponse to integration format
	TextResponseConverter                  TextResponseConverter                  // Function to convert BifrostTextCompletionResponse to integration format (SHOULD NOT BE NIL)
	ChatResponseConverter                  ChatResponseConverter                  // Function to convert BifrostChatResponse to integration format (SHOULD NOT BE NIL)
	AsyncChatResponseConverter             AsyncChatResponseConverter             // Function to convert AsyncJobResponse to integration format (SHOULD NOT BE NIL)
	ResponsesResponseConverter             ResponsesResponseConverter             // Function to convert BifrostResponsesResponse to integration format (SHOULD NOT BE NIL)
	ResponsesDeleteResponseConverter       ResponsesDeleteResponseConverter       // Optional: converts a Responses delete result; the Bifrost shape is sent when nil
	AsyncResponsesResponseConverter        AsyncResponsesResponseConverter        // Function to convert AsyncJobResponse to integration format (SHOULD NOT BE NIL)
	EmbeddingResponseConverter             EmbeddingResponseConverter             // Function to convert BifrostEmbeddingResponse to integration format (SHOULD NOT BE NIL)
	RerankResponseConverter                RerankResponseConverter                // Function to convert BifrostRerankResponse to integration format
	DecisionResponseConverter              DecisionResponseConverter              // Function to convert BifrostDecisionResponse to integration format
	OCRResponseConverter                   OCRResponseConverter                   // Function to convert BifrostOCRResponse to integration format
	SpeechResponseConverter                SpeechResponseConverter                // Function to convert BifrostSpeechResponse to integration format (SHOULD NOT BE NIL)
	TranscriptionResponseConverter         TranscriptionResponseConverter         // Function to convert BifrostTranscriptionResponse to integration format (SHOULD NOT BE NIL)
	ImageGenerationResponseConverter       ImageGenerationResponseConverter       // Function to convert BifrostImageGenerationResponse to integration format (SHOULD NOT BE NIL)
	VideoGenerationResponseConverter       VideoGenerationResponseConverter       // Function to convert BifrostVideoGenerationResponse to integration format (SHOULD NOT BE NIL)
	VideoDownloadResponseConverter         VideoDownloadResponseConverter         // Function to convert BifrostVideoDownloadResponse to integration format (SHOULD NOT BE NIL)
	VideoDeleteResponseConverter           VideoDeleteResponseConverter           // Function to convert BifrostVideoDeleteResponse to integration format (SHOULD NOT BE NIL)
	VideoListResponseConverter             VideoListResponseConverter             // Function to convert BifrostVideoListResponse to integration format (SHOULD NOT BE NIL)
	BatchCreateResponseConverter           BatchCreateResponseConverter           // Function to convert BifrostBatchCreateResponse to integration format
	BatchListResponseConverter             BatchListResponseConverter             // Function to convert BifrostBatchListResponse to integration format
	BatchRetrieveResponseConverter         BatchRetrieveResponseConverter         // Function to convert BifrostBatchRetrieveResponse to integration format
	BatchCancelResponseConverter           BatchCancelResponseConverter           // Function to convert BifrostBatchCancelResponse to integration format
	BatchDeleteResponseConverter           BatchDeleteResponseConverter           // Function to convert BifrostBatchDeleteResponse to integration format
	BatchResultsResponseConverter          BatchResultsResponseConverter          // Function to convert BifrostBatchResultsResponse to integration format
	FileUploadResponseConverter            FileUploadResponseConverter            // Function to convert BifrostFileUploadResponse to integration format
	FileListResponseConverter              FileListResponseConverter              // Function to convert BifrostFileListResponse to integration format
	FileRetrieveResponseConverter          FileRetrieveResponseConverter          // Function to convert BifrostFileRetrieveResponse to integration format
	FileDeleteResponseConverter            FileDeleteResponseConverter            // Function to convert BifrostFileDeleteResponse to integration format
	FileContentResponseConverter           FileContentResponseConverter           // Function to convert BifrostFileContentResponse to integration format
	ContainerCreateResponseConverter       ContainerCreateResponseConverter       // Function to convert BifrostContainerCreateResponse to integration format
	ContainerListResponseConverter         ContainerListResponseConverter         // Function to convert BifrostContainerListResponse to integration format
	ContainerRetrieveResponseConverter     ContainerRetrieveResponseConverter     // Function to convert BifrostContainerRetrieveResponse to integration format
	ContainerDeleteResponseConverter       ContainerDeleteResponseConverter       // Function to convert BifrostContainerDeleteResponse to integration format
	ContainerFileCreateResponseConverter   ContainerFileCreateResponseConverter   // Function to convert BifrostContainerFileCreateResponse to integration format
	ContainerFileListResponseConverter     ContainerFileListResponseConverter     // Function to convert BifrostContainerFileListResponse to integration format
	ContainerFileRetrieveResponseConverter ContainerFileRetrieveResponseConverter // Function to convert BifrostContainerFileRetrieveResponse to integration format
	ContainerFileContentResponseConverter  ContainerFileContentResponseConverter  // Function to convert BifrostContainerFileContentResponse to integration format
	ContainerFileDeleteResponseConverter   ContainerFileDeleteResponseConverter   // Function to convert BifrostContainerFileDeleteResponse to integration format
	CountTokensResponseConverter           CountTokensResponseConverter           // Function to convert BifrostCountTokensResponse to integration format
	CompactionResponseConverter            CompactionResponseConverter            // Function to convert BifrostCompactionResponse to integration format
	ErrorConverter                         ErrorConverter                         // Function to convert BifrostError to integration format (SHOULD NOT BE NIL)
	StreamConfig                           *StreamConfig                          // Optional: Streaming configuration (if nil, streaming not supported)
	PreCallback                            PreRequestCallback                     // Optional: called after parsing but before Bifrost processing
	PostCallback                           PostRequestCallback                    // Optional: called after request processing
	ShortCircuit                           ShortCircuit
}

type PassthroughConfig struct {
	Provider         schemas.ModelProvider                                              // which provider's key pool to draw from
	ProviderDetector func(ctx *fasthttp.RequestCtx, model string) schemas.ModelProvider // optional: dynamic provider detection
	StripPrefix      []string                                                           // e.g. "/openai" — stripped before forwarding
	UpstreamURL      string                                                             // optional upstream base URL override
	// AllowedRoutes, when non-empty, restricts the passthrough catch-all to exactly
	// these method+path pairs instead of forwarding every request under StripPrefix.
	AllowedRoutes []PassthroughRoute
	// SharesPrefix marks a restricted router whose StripPrefix other routers serve too (the root,
	// /openai). It registers only its AllowedRoutes and leaves every other path under the prefix to
	// those routers instead of answering it with the unmatched-route 404.
	SharesPrefix bool
	// ExternalRoutes are method+path pairs under StripPrefix that another handler registers (a
	// WebSocket upgrade). They are never forwarded here; they only complete the Allow header a
	// restricted router answers a wrong method with.
	ExternalRoutes []PassthroughRoute
	// NestedModelPath reports requests whose body names the model where governance does not read it
	// (a Codex realtime call names it at session.model). Such a request may not also name a model
	// where governance does read it (a top-level "model" or a model form field): governance would
	// admit it on that name while the upstream runs the nested one, so it is refused with a 400.
	NestedModelPath func(method, path string) bool

	StreamingPath func(method, path string) bool   // optional: decides which requests stream, replacing the generic markers
	ModelFreePath func(method, path string) bool   // optional: requests that run no model, so model allowlists are skipped
	PathModel     func(path string) string         // optional: the model a provider-shaped path addresses, used for key selection and governance
	BodyModelKey  func(method, path string) string // optional: a body key that names what the request runs in place of "model" (an agent id)
	NoPathModel   func(method, path string) bool   // optional: paths that never name a model, so the model comes from the body alone

	BodyModelKeyOnly bool // the BodyModelKey is the only body field that names the model, for an upstream that ignores "model"
	// ModelList, when it returns a filter, is a model-list request whose response governance trims to the caller's access.
	ModelList func(method, path string) schemas.PassthroughModelListFilter
	// UsageNotCharged, when it reports true, marks a request that runs on the caller's own forwarded
	// credential as paid outside the gateway: governance neither checks nor charges budgets and rate
	// limits for it, and its log row records the cost anyway. A request the stored key serves is charged.
	UsageNotCharged func(store lib.HandlerStore) bool
	// DropHeaders lists client headers (lowercase) this router never forwards upstream, on top of
	// the ones PassthroughSafeHeaders always drops. They are also withheld when the caller asks
	// for them as extra headers, through x-bf-eh-* or the direct-header allowlist.
	DropHeaders []string
	// RequireModel refuses a request whose body names no model. Governance counts a passthrough
	// against request-rate limits, and checks the virtual key's model allowlist, through the model
	// it names or the usage the provider reports; a route whose responses report no usage sets this
	// so that every request it forwards is counted.
	RequireModel bool
}

// streams reports whether a passthrough request is served by the streaming handler. When the provider
// supplies StreamingPath its answer is final, because a restricted route knows exactly which operations
// stream and an accepted identifier (a knowledge-base id containing "stream") must not change that.
// Without it the path names a stream or the body asks for one.
func (c *PassthroughConfig) streams(method, path string, bodyStream bool) bool {
	if c.StreamingPath != nil {
		return c.StreamingPath(method, path)
	}
	return strings.Contains(strings.ToLower(path), "stream") || bodyStream
}

// PassthroughRoute is an exact method+path pair a restricted passthrough router
// (see PassthroughConfig.AllowedRoutes) will forward; any other request under
// StripPrefix gets a JSON 404 (405 for an allowed path called with another method)
// instead of being forwarded upstream.
type PassthroughRoute struct {
	Method string
	Path   string // full path including the StripPrefix, matched exactly — no wildcard
}

// LargePayloadHook is called before body parsing to detect and set up large payload streaming.
// If it returns skipBodyParse=true, the router skips JSON parsing of the request body.
// The hook is responsible for setting all relevant context keys (BifrostContextKeyLargePayloadMode,
// BifrostContextKeyLargePayloadReader, BifrostContextKeyLargePayloadContentLength,
// BifrostContextKeyLargePayloadMetadata) when activating large payload mode.
type LargePayloadHook func(
	ctx *fasthttp.RequestCtx,
	bifrostCtx *schemas.BifrostContext,
	routeType RouteConfigType,
) (skipBodyParse bool, err error)

// LargeResponseHook is called before streaming a large response body to the client.
// Enterprise uses this to wrap the response reader with Phase B scanning (e.g., usage extraction
// from the full response stream when usage is beyond the Phase A prefetch window).
// The hook receives the bifrost context with BifrostContextKeyLargeResponseReader already set
// and may replace the reader on context with a wrapped version.
type LargeResponseHook func(
	ctx *fasthttp.RequestCtx,
	bifrostCtx *schemas.BifrostContext,
)

// GenericRouter provides a reusable router implementation for all integrations.
// It handles the common flow of: parse request → convert to Bifrost → execute → convert response.
// Integration-specific logic is handled through the RouteConfig callbacks and converters.
type GenericRouter struct {
	client            *bifrost.Bifrost // Bifrost client for executing requests
	handlerStore      lib.HandlerStore // Config provider for the router
	routes            []RouteConfig    // List of route configurations
	passthroughCfg    *PassthroughConfig
	logger            schemas.Logger    // Logger for the router
	largePayloadHook  LargePayloadHook  // Optional: enterprise hook for large payload detection
	largeResponseHook LargeResponseHook // Optional: enterprise hook for large response scanning
	accessResolver    AccessResolver    // What a request may reach, for the models listing. Nil lists as before.
}

type modelCatalogProvider interface {
	GetModelCatalog() *modelcatalog.ModelCatalog
}

// clientSettingsProvider is implemented by lib.Config; the models listing reads whether auth is
// enforced on inference from it.
type clientSettingsProvider interface {
	ClientSettings() *configstore.ClientConfig
}

// SetLargePayloadHook sets the hook for large payload detection and streaming.
// This is used by enterprise to inject large payload optimization without
// embedding the logic in the OSS router.
func (g *GenericRouter) SetLargePayloadHook(hook LargePayloadHook) {
	g.largePayloadHook = hook
}

// SetLargeResponseHook sets the hook for large response scanning.
// Enterprise uses this to inject Phase B usage extraction into the response stream
// without embedding scanning logic in the OSS router.
func (g *GenericRouter) SetLargeResponseHook(hook LargeResponseHook) {
	g.largeResponseHook = hook
}

// NewGenericRouter creates a new generic router with the given bifrost client and route configurations.
// Each integration should create their own routes and pass them to this constructor.
func NewGenericRouter(client *bifrost.Bifrost, handlerStore lib.HandlerStore, accessResolver AccessResolver, routes []RouteConfig, passthroughCfg *PassthroughConfig, logger schemas.Logger) *GenericRouter {
	return &GenericRouter{
		client:         client,
		handlerStore:   handlerStore,
		accessResolver: accessResolver,
		routes:         routes,
		passthroughCfg: passthroughCfg,
		logger:         logger,
	}
}

// RegisterRoutes registers all configured routes on the given fasthttp router.
// This method implements the ExtensionRouter interface.
func (g *GenericRouter) RegisterRoutes(r *router.Router, middlewares ...schemas.BifrostHTTPMiddleware) {
	for _, route := range g.routes {
		// Validate route configuration at startup to fail fast
		method := strings.ToUpper(route.Method)

		if route.GetRequestTypeInstance == nil {
			g.logger.Warn("route configuration is invalid: GetRequestTypeInstance cannot be nil for route " + route.Path)
			continue
		}

		// Test that GetRequestTypeInstance returns a valid instance
		if testInstance := route.GetRequestTypeInstance(context.Background()); testInstance == nil {
			g.logger.Warn("route configuration is invalid: GetRequestTypeInstance returned nil for route " + route.Path)
			continue
		}

		// Determine route type: inference, batch, file, container, container file, or cached content
		isBatchRoute := route.BatchRequestConverter != nil
		isFileRoute := route.FileRequestConverter != nil
		isContainerRoute := route.ContainerRequestConverter != nil
		isContainerFileRoute := route.ContainerFileRequestConverter != nil
		isCachedContentRoute := route.CachedContentRequestConverter != nil
		isInferenceRoute := !isBatchRoute && !isFileRoute && !isContainerRoute && !isContainerFileRoute && !isCachedContentRoute

		// For inference routes, require RequestConverter
		if isInferenceRoute && route.RequestConverter == nil {
			g.logger.Warn("route configuration is invalid: RequestConverter cannot be nil for inference route " + route.Path)
			continue
		}

		if route.ErrorConverter == nil {
			g.logger.Warn("route configuration is invalid: ErrorConverter cannot be nil for route " + route.Path)
			continue
		}

		registerRequestTypeMiddleware := func(next fasthttp.RequestHandler) fasthttp.RequestHandler {
			return func(ctx *fasthttp.RequestCtx) {
				if route.GetHTTPRequestType != nil {
					ctx.SetUserValue(schemas.BifrostContextKeyHTTPRequestType, route.GetHTTPRequestType(ctx))
				}
				next(ctx)
			}
		}

		// Create a fresh middlewares list for this route (don't mutate the original)
		// This ensures each route only has its own middleware plus the originally passed middlewares
		routeMiddlewares := append([]schemas.BifrostHTTPMiddleware{registerRequestTypeMiddleware}, middlewares...)

		handler := g.createHandler(route)
		switch method {
		case fasthttp.MethodPost:
			r.POST(route.Path, lib.ChainMiddlewares(handler, routeMiddlewares...))
		case fasthttp.MethodGet:
			r.GET(route.Path, lib.ChainMiddlewares(handler, routeMiddlewares...))
		case fasthttp.MethodPut:
			r.PUT(route.Path, lib.ChainMiddlewares(handler, routeMiddlewares...))
		case fasthttp.MethodDelete:
			r.DELETE(route.Path, lib.ChainMiddlewares(handler, routeMiddlewares...))
		case fasthttp.MethodPatch:
			r.PATCH(route.Path, lib.ChainMiddlewares(handler, routeMiddlewares...))
		case fasthttp.MethodHead:
			r.HEAD(route.Path, lib.ChainMiddlewares(handler, routeMiddlewares...))
		default:
			r.POST(route.Path, lib.ChainMiddlewares(handler, routeMiddlewares...)) // Default to POST
		}
	}

	if g.passthroughCfg != nil {
		// Marked before the middlewares run, so a transport plugin reading the upload gets the
		// passthrough parse (lib.SharedMultipartForm).
		catchAll := lib.MarkPassthroughRoute(lib.ChainMiddlewares(g.handlePassthrough, middlewares...))
		if len(g.passthroughCfg.AllowedRoutes) > 0 {
			// Restricted mode: only the explicitly allowed method+path pairs are forwarded.
			for _, allowed := range g.passthroughCfg.AllowedRoutes {
				r.Handle(strings.ToUpper(allowed.Method), allowed.Path, catchAll)
			}
			// Without this, a path outside the list falls through to the dashboard's GET catch-all,
			// which answers a GET with the HTML shell and any other method with a plain-text 405.
			// Exact routes, including ones registered elsewhere under the prefix, take precedence.
			// A router that shares its prefix leaves the rest of it to the routers that own it.
			if !g.passthroughCfg.SharesPrefix {
				for _, method := range []string{fasthttp.MethodGet, fasthttp.MethodPost, fasthttp.MethodPut, fasthttp.MethodDelete, fasthttp.MethodPatch, fasthttp.MethodHead} {
					for _, prefix := range g.passthroughCfg.StripPrefix {
						r.Handle(method, prefix, g.handleUnmatchedPassthroughRoute)
						r.Handle(method, prefix+"/{path:*}", g.handleUnmatchedPassthroughRoute)
					}
				}
			}
		} else {
			// Register for all methods that need forwarding
			for _, method := range []string{fasthttp.MethodGet, fasthttp.MethodPost, fasthttp.MethodPut, fasthttp.MethodDelete, fasthttp.MethodPatch, fasthttp.MethodHead} {
				for _, prefix := range g.passthroughCfg.StripPrefix {
					r.Handle(method, prefix+"/{path:*}", catchAll)
				}
			}
		}
	}
}

// createHandler creates a fasthttp handler for the given route configuration.
// The handler follows this flow:
// 1. Parse JSON request body into the configured request type (for methods that expect bodies)
// 2. Execute pre-callback (if configured) for request modification/validation
// 3. Convert request to BifrostRequest using the configured converter
// 4. Execute the request through Bifrost (streaming or non-streaming)
// 5. Execute post-callback (if configured) for response modification
// 6. Convert and send the response using the configured response converter
func (g *GenericRouter) createHandler(route RouteConfig) fasthttp.RequestHandler {
	return func(ctx *fasthttp.RequestCtx) {
		config := route
		method := string(ctx.Method())

		// Parse request body into the integration-specific request type
		// Note: config validation is performed at startup in RegisterRoutes
		req := config.GetRequestTypeInstance(ctx)
		var rawBody []byte

		// Consume the gateway-only header before collecting headers for upstream forwarding.
		var classifierHeaders classifierHeaders
		if _, ok := req.(*anthropic.AnthropicMessageRequest); ok && config.ResponsesResponseConverter != nil {
			classifierHeaders = takeClassifierHeaders(&ctx.Request.Header)
		}
		bifrostCtx, cancel := lib.ConvertToBifrostContext(ctx, g.handlerStore)
		// Centralized cleanup. The streaming branch below transfers ownership via
		// streamingOwnsCancel because its producer goroutine outlives this lambda.
		streamingOwnsCancel := false
		defer func() {
			if !streamingOwnsCancel {
				cancel()
			}
		}()

		// Set integration type to context. Used by the ModelCatalogResolver built-in
		// PreRequestHook (last routing layer) to prefer this integration's canonical
		// provider when the model is unprefixed and the catalog returns multiple options.
		bifrostCtx.SetValue(schemas.BifrostContextKeyIntegrationType, string(config.Type))

		// Async retrieve: check x-bf-async-id header early (before body parsing)
		if asyncID := string(ctx.Request.Header.Peek(schemas.AsyncHeaderGetID)); asyncID != "" {
			g.handleAsyncRetrieve(ctx, config, bifrostCtx)
			return
		}

		// Parse request body based on configuration
		if method != fasthttp.MethodGet && method != fasthttp.MethodHead {
			// Hook executes before JSON parsing so large requests can remain streaming.
			isLargePayload := false
			if g.largePayloadHook != nil {
				var err error
				isLargePayload, err = g.largePayloadHook(ctx, bifrostCtx, config.Type)
				if err != nil {
					g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(err, "large payload detection failed"))
					return
				}
			}

			if isLargePayload {
				// Large payload mode: body streams directly to provider via
				// BifrostContextKeyLargePayloadReader. Skip all body parsing
				// (JSON and multipart) — metadata was already extracted by the hook.
			} else if config.RequestParser != nil {
				// Use custom parser (e.g., for multipart/form-data)
				if err := config.RequestParser(ctx, req); err != nil {
					ctx.SetConnectionClose()
					g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostErrorWithCode(err, "failed to parse request", fasthttp.StatusBadRequest))
					return
				}
			} else {
				// Use default JSON parsing
				rawBody = ctx.Request.Body()
				if len(rawBody) > 0 {
					if err := parseJSONRequestBody(rawBody, req); err != nil {
						ctx.SetConnectionClose()
						g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostErrorWithCode(err, "Invalid JSON", fasthttp.StatusBadRequest))
						return
					}
				}
			}

			// Extract the "extra_params" JSON key when passthrough is
			// explicitly enabled via x-bf-passthrough-extra-params: true.
			// Provider-specific fields (e.g. Bedrock guardrailConfig)
			// must be nested under "extra_params" in the request body.
			// Runs after both RequestParser and default JSON paths.
			if !isLargePayload && bifrostCtx.Value(schemas.BifrostContextKeyPassthroughExtraParams) == true {
				if rws, ok := req.(RequestWithSettableExtraParams); ok {
					if rawBody == nil {
						rawBody = ctx.Request.Body()
					}
					if len(rawBody) > 0 {
						var wrapper struct {
							ExtraParams map[string]interface{} `json:"extra_params"`
						}
						if err := sonic.Unmarshal(rawBody, &wrapper); err == nil && len(wrapper.ExtraParams) > 0 {
							rws.SetExtraParams(wrapper.ExtraParams)
						}
					}
				}
			}
		}

		if msg, ok := req.(*anthropic.AnthropicMessageRequest); ok && len(msg.Safeguards) > 0 && config.ResponsesResponseConverter != nil {
			config.review = newSafeguardReview(msg, classifierHeaders, g)
		}

		// Execute pre-request callback if configured
		// This is typically used for extracting data from URL parameters
		// or performing request validation after parsing
		if config.PreCallback != nil {
			if err := config.PreCallback(ctx, bifrostCtx, req); err != nil {
				g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(err, "failed to execute pre-request callback: "+err.Error()))
				return
			}
		}

		// Execute short-circuit handler if configured.
		// If it returns handled=true the callback has already written a response
		// to ctx and we return immediately, bypassing the Bifrost flow entirely.
		if config.ShortCircuit != nil {
			handled, err := config.ShortCircuit(ctx, bifrostCtx, req)
			if err != nil {
				g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(err, "short-circuit handler error: "+err.Error()))
				return
			}
			if handled {
				return
			}
		}

		// Handle batch requests if BatchRequestConverter is set
		// GenAI has two cases: (1) Dedicated batch routes (list/retrieve) have only BatchRequestConverter — always use batch path.
		// (2) The models path has both BatchRequestConverter and RequestConverter — use batch path only for batch create.
		isGenAIBatchCreate := config.Type == RouteConfigTypeGenAI && bifrostCtx.Value(isGeminiBatchCreateRequestContextKey) != nil
		useBatchPath := config.BatchRequestConverter != nil && (config.RequestConverter == nil || config.Type != RouteConfigTypeGenAI || isGenAIBatchCreate)
		if useBatchPath {
			batchReq, err := config.BatchRequestConverter(bifrostCtx, req)
			if err != nil {
				g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(err, "failed to convert batch request"))
				return
			}
			if batchReq == nil {
				g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(nil, "invalid batch request"))
				return
			}
			g.handleBatchRequest(ctx, config, req, batchReq, bifrostCtx)
			return
		}
		// Handle file requests if FileRequestConverter is set
		if config.FileRequestConverter != nil {
			fileReq, err := config.FileRequestConverter(bifrostCtx, req)
			if err != nil {
				g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(err, "failed to convert file request"))
				return
			}
			if fileReq == nil {
				g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(nil, "invalid file request"))
				return
			}
			g.handleFileRequest(ctx, config, req, fileReq, bifrostCtx)
			return
		}

		// Handle container requests if ContainerRequestConverter is set
		if config.ContainerRequestConverter != nil {
			containerReq, err := config.ContainerRequestConverter(bifrostCtx, req)
			if err != nil {
				g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(err, "failed to convert container request"))
				return
			}
			if containerReq == nil {
				g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(nil, "invalid container request"))
				return
			}
			g.handleContainerRequest(ctx, config, req, containerReq, bifrostCtx)
			return
		}

		// Handle container file requests if ContainerFileRequestConverter is set
		if config.ContainerFileRequestConverter != nil {
			containerFileReq, err := config.ContainerFileRequestConverter(bifrostCtx, req)
			if err != nil {
				g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(err, "failed to convert container file request"))
				return
			}
			if containerFileReq == nil {
				g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(nil, "invalid container file request"))
				return
			}
			g.handleContainerFileRequest(ctx, config, req, containerFileReq, bifrostCtx)
			return
		}

		// Handle cached content requests if CachedContentRequestConverter is set
		if config.CachedContentRequestConverter != nil {
			cachedContentReq, err := config.CachedContentRequestConverter(bifrostCtx, req)
			if err != nil {
				g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(err, "failed to convert cached content request"))
				return
			}
			if cachedContentReq == nil {
				g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(nil, "invalid cached content request"))
				return
			}
			g.handleCachedContentRequest(ctx, config, req, cachedContentReq, bifrostCtx)
			return
		}

		// Convert the integration-specific request to Bifrost format (inference requests).
		// Timed as a "convertor" overhead phase (nests under the root span via the tracer
		// on the request ctx); folds into core when no trace is active.
		convTracer, _ := ctx.UserValue(schemas.BifrostContextKeyTracer).(schemas.Tracer)
		var convHandle schemas.SpanHandle
		if convTracer != nil {
			_, convHandle = convTracer.StartSpanID(ctx, "convertor", schemas.SpanKindInternal)
		}
		bifrostReq, err := config.RequestConverter(bifrostCtx, req)
		if err != nil {
			if convTracer != nil {
				convTracer.EndSpan(convHandle, schemas.SpanStatusError, err.Error())
			}
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(err, "failed to convert request to Bifrost format"))
			return
		}
		if convTracer != nil {
			convTracer.EndSpan(convHandle, schemas.SpanStatusOk, "")
		}
		if bifrostReq == nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(nil, "invalid request"))
			return
		}
		if config.review != nil && bifrostReq.ResponsesRequest != nil {
			bifrostReq.ResponsesRequest.GatewaySafeguardReview = true
			bifrostReq.ResponsesRequest.GatewaySafeguardLog = config.review.log.subscribe
		}
		if sendRawRequestBody, ok := (*bifrostCtx).Value(schemas.BifrostContextKeyUseRawRequestBody).(bool); ok && sendRawRequestBody {
			bifrostReq.SetRawRequestBody(rawBodyForRequest(ctx, rawBody))
		}

		// Extract and parse fallbacks from the request if present
		if err := g.extractAndParseFallbacks(bifrostCtx, req, bifrostReq); err != nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(err, "failed to parse fallbacks: "+err.Error()))
			return
		}

		// Async create: check x-bf-async header (needs parsed bifrostReq)
		if string(ctx.Request.Header.Peek(schemas.AsyncHeaderCreate)) != "" {
			g.handleAsyncCreate(ctx, config, req, bifrostReq, bifrostCtx)
			return
		}

		if config.review != nil {
			log, originalCancel := config.review.log, cancel
			cancel = func() { log.finish(nil); originalCancel() }
		}
		// Check if streaming is requested
		isStreaming := false
		if streamingReq, ok := req.(StreamingRequest); ok {
			isStreaming = streamingReq.IsStreamingRequested()
		}

		if isStreaming {
			// Hand cancel ownership to the streaming path; its producer goroutine
			// fires cancel on client-disconnect (handleStreaming) and on pre-stream
			// errors (handleStreamingRequest).
			streamingOwnsCancel = true
			g.handleStreamingRequest(ctx, config, bifrostReq, bifrostCtx, cancel)
		} else {
			g.handleNonStreamingRequest(ctx, config, req, bifrostReq, bifrostCtx)
		}
	}
}

// directKeyListModelsProvider is the provider a drop-in model listing asks when the caller sent a
// direct key and named no provider. The key is the caller's credential for the provider whose SDK
// called the route; listing every provider would send it to each of them, which ListAllModels
// refuses. A route type that implies no single provider returns "", so that listing needs
// x-bf-model-provider.
func directKeyListModelsProvider(routeType RouteConfigType) schemas.ModelProvider {
	switch routeType {
	case RouteConfigTypeOpenAI:
		return schemas.OpenAI
	case RouteConfigTypeAnthropic:
		return schemas.Anthropic
	case RouteConfigTypeGenAI:
		return schemas.Gemini
	}
	return ""
}

// handleNonStreamingRequest handles regular (non-streaming) requests
func (g *GenericRouter) handleNonStreamingRequest(ctx *fasthttp.RequestCtx, config RouteConfig, req interface{}, bifrostReq *schemas.BifrostRequest, bifrostCtx *schemas.BifrostContext) {
	// Use the cancellable context from ConvertToBifrostContext
	// While we can't detect client disconnects until we try to write, having a cancellable context
	// allows providers that check ctx.Done() to cancel early if needed. This is less critical than
	// streaming requests (where we actively detect write errors), but still provides a mechanism
	// for providers to respect cancellation.
	var response interface{}
	var err error
	// bifrostExtraFields snapshots the routed identity (provider, original/resolved
	// model) plus the upstream provider's response headers from whichever Bifrost
	// response variant the case below populates. The common footer below surfaces
	// the routed identity as `x-bifrost-*` response headers and forwards the
	// upstream provider headers verbatim.
	var bifrostExtraFields schemas.BifrostResponseExtraFields

	switch {
	case bifrostReq.ListModelsRequest != nil:
		// Determine provider: explicit header overrides request field; otherwise
		// fall back to the request field and finally to list-all behavior.
		listModelsProvider := strings.ToLower(string(ctx.Request.Header.Peek("x-bf-model-provider")))
		switch listModelsProvider {
		case "":
			// keep any provider already set on the request; a direct key with none asks the
			// route's own provider (see directKeyListModelsProvider)
			if bifrostReq.ListModelsRequest.Provider == "" {
				if _, ok := bifrostCtx.Value(schemas.BifrostContextKeyDirectKey).(schemas.Key); ok {
					if provider := directKeyListModelsProvider(config.Type); provider != "" {
						if !g.handlerStore.IsProviderConfigured(provider) {
							g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostErrorWithCode(nil,
								fmt.Sprintf("provider %s is not configured: a model listing with a direct key asks only this route's provider; name a configured one with x-bf-model-provider", provider),
								fasthttp.StatusBadRequest))
							return
						}
						bifrostReq.ListModelsRequest.Provider = provider
					}
				}
			}
		case "all":
			bifrostReq.ListModelsRequest.Provider = ""
		default:
			bifrostReq.ListModelsRequest.Provider = schemas.ModelProvider(listModelsProvider)
		}

		// Refuse an anonymous listing once, as the native models route does: past this point
		// governance refuses it again for every configured provider and core logs one warning
		// per provider.
		if settings, ok := g.handlerStore.(clientSettingsProvider); ok {
			if refusal := governance.AnonymousListingRefusal(bifrostCtx, settings.ClientSettings().EnforceAuthOnInference); refusal != nil {
				g.sendError(ctx, bifrostCtx, config.ErrorConverter, refusal)
				return
			}
		}

		var listModelsResponse *schemas.BifrostListModelsResponse
		var bifrostErr *schemas.BifrostError

		if bifrostReq.ListModelsRequest.Provider != "" {
			listModelsResponse, bifrostErr = g.client.ListModelsRequest(bifrostCtx, bifrostReq.ListModelsRequest)
		} else {
			// Ask only the providers this request may reach, the same way the native models
			// route does, instead of asking every configured provider for models that are
			// dropped from the answer anyway.
			if g.accessResolver != nil {
				g.accessResolver.NarrowListModelsProviders(bifrostCtx)
			}
			listModelsResponse, bifrostErr = g.client.ListAllModels(bifrostCtx, bifrostReq.ListModelsRequest)
		}

		if bifrostErr != nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, bifrostErr)
			return
		}

		if config.PostCallback != nil {
			if err := config.PostCallback(ctx, req, listModelsResponse); err != nil {
				g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(err, "failed to execute post-request callback"))
				return
			}
		}

		if listModelsResponse == nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(nil, "Bifrost response is nil after post-request callback"))
			return
		}
		g.modelCatalog().EnrichListModelsResponse(listModelsResponse)

		response, err = config.ListModelsResponseConverter(bifrostCtx, listModelsResponse)
		bifrostExtraFields = listModelsResponse.ExtraFields
	case bifrostReq.ModelRetrieveRequest != nil:
		modelRetrieveResponse, bifrostErr := g.client.ModelRetrieveRequest(bifrostCtx, bifrostReq.ModelRetrieveRequest)
		if bifrostErr != nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, bifrostErr)
			return
		}

		if config.PostCallback != nil {
			if err := config.PostCallback(ctx, req, modelRetrieveResponse); err != nil {
				g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(err, "failed to execute post-request callback"))
				return
			}
		}

		if modelRetrieveResponse == nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(nil, "Bifrost response is nil after post-request callback"))
			return
		}

		g.modelCatalog().EnrichModelRetrieveResponse(modelRetrieveResponse)

		response, err = config.ModelRetrieveResponseConverter(bifrostCtx, modelRetrieveResponse)
		bifrostExtraFields = modelRetrieveResponse.ExtraFields
	case bifrostReq.TextCompletionRequest != nil:
		textCompletionResponse, bifrostErr := g.client.TextCompletionRequest(bifrostCtx, bifrostReq.TextCompletionRequest)
		if bifrostErr != nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, bifrostErr)
			return
		}

		// Execute post-request callback if configured
		// This is typically used for response modification or additional processing
		if config.PostCallback != nil {
			if err := config.PostCallback(ctx, req, textCompletionResponse); err != nil {
				g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(err, "failed to execute post-request callback"))
				return
			}
		}

		if textCompletionResponse == nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(nil, "Bifrost response is nil after post-request callback"))
			return
		}

		// Convert Bifrost response to integration-specific format and send
		response, err = config.TextResponseConverter(bifrostCtx, textCompletionResponse)
		bifrostExtraFields = textCompletionResponse.ExtraFields
	case bifrostReq.ChatRequest != nil:
		chatResponse, bifrostErr := g.client.ChatCompletionRequest(bifrostCtx, bifrostReq.ChatRequest)
		if bifrostErr != nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, bifrostErr)
			return
		}

		// Execute post-request callback if configured
		// This is typically used for response modification or additional processing
		if config.PostCallback != nil {
			if err := config.PostCallback(ctx, req, chatResponse); err != nil {
				g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(err, "failed to execute post-request callback"))
				return
			}
		}

		if chatResponse == nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(nil, "Bifrost response is nil after post-request callback"))
			return
		}

		// Convert Bifrost response to integration-specific format and send
		response, err = config.ChatResponseConverter(bifrostCtx, chatResponseForConverter(bifrostCtx, chatResponse))
		bifrostExtraFields = chatResponse.ExtraFields
	case bifrostReq.ResponsesRequest != nil:
		responsesResponse, bifrostErr := g.client.ResponsesRequest(bifrostCtx, bifrostReq.ResponsesRequest)
		if bifrostErr != nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, bifrostErr)
			return
		}

		// Execute post-request callback if configured
		// This is typically used for response modification or additional processing
		if config.PostCallback != nil {
			if err := config.PostCallback(ctx, req, responsesResponse); err != nil {
				g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(err, "failed to execute post-request callback"))
				return
			}
		}

		if responsesResponse == nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(nil, "Bifrost response is nil after post-request callback"))
			return
		}

		// Convert Bifrost response to integration-specific format and send
		response, err = config.ResponsesResponseConverter(bifrostCtx, responsesResponseForConverter(bifrostCtx, responsesResponse))
		bifrostExtraFields = responsesResponse.ExtraFields
		if err == nil && config.review != nil && config.review.activate(bifrostCtx, bifrostExtraFields) {
			response, err = config.review.unary(bifrostCtx, response)
		}
	case bifrostReq.EmbeddingRequest != nil:
		embeddingResponse, bifrostErr := g.client.EmbeddingRequest(bifrostCtx, bifrostReq.EmbeddingRequest)
		if bifrostErr != nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, bifrostErr)
			return
		}

		// Execute post-request callback if configured
		// This is typically used for response modification or additional processing
		if config.PostCallback != nil {
			if err := config.PostCallback(ctx, req, embeddingResponse); err != nil {
				g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(err, "failed to execute post-request callback"))
				return
			}
		}

		if embeddingResponse == nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(nil, "Bifrost response is nil after post-request callback"))
			return
		}
		bifrostExtraFields = embeddingResponse.ExtraFields
		// Convert Bifrost response to integration-specific format and send
		response, err = config.EmbeddingResponseConverter(bifrostCtx, embeddingResponse)
	case bifrostReq.RerankRequest != nil:
		rerankResponse, bifrostErr := g.client.RerankRequest(bifrostCtx, bifrostReq.RerankRequest)
		if bifrostErr != nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, bifrostErr)
			return
		}
		if config.PostCallback != nil {
			if err := config.PostCallback(ctx, req, rerankResponse); err != nil {
				g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(err, "failed to execute post-request callback"))
				return
			}
		}
		if rerankResponse == nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(nil, "Bifrost response is nil after post-request callback"))
			return
		}
		bifrostExtraFields = rerankResponse.ExtraFields
		if config.RerankResponseConverter != nil {
			response, err = config.RerankResponseConverter(bifrostCtx, rerankResponse)
		} else {
			response = rerankResponse
		}

	case bifrostReq.DecisionRequest != nil:
		decisionResponse, bifrostErr := g.client.DecisionRequest(bifrostCtx, bifrostReq.DecisionRequest)
		if bifrostErr != nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, bifrostErr)
			return
		}
		if config.PostCallback != nil {
			if err := config.PostCallback(ctx, req, decisionResponse); err != nil {
				g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(err, "failed to execute post-request callback"))
				return
			}
		}
		if decisionResponse == nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(nil, "Bifrost response is nil after post-request callback"))
			return
		}
		bifrostExtraFields = decisionResponse.ExtraFields
		if config.DecisionResponseConverter != nil {
			response, err = config.DecisionResponseConverter(bifrostCtx, decisionResponse)
		} else {
			response = decisionResponse
		}

	case bifrostReq.OCRRequest != nil:
		ocrResponse, bifrostErr := g.client.OCRRequest(bifrostCtx, bifrostReq.OCRRequest)
		if bifrostErr != nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, bifrostErr)
			return
		}
		if config.PostCallback != nil {
			if err := config.PostCallback(ctx, req, ocrResponse); err != nil {
				g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(err, "failed to execute post-request callback"))
				return
			}
		}
		if ocrResponse == nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(nil, "bifrost response is nil after post-request callback"))
			return
		}
		bifrostExtraFields = ocrResponse.ExtraFields
		if config.OCRResponseConverter != nil {
			response, err = config.OCRResponseConverter(bifrostCtx, ocrResponse)
		} else {
			response = ocrResponse
		}

	case bifrostReq.SpeechRequest != nil:
		speechResponse, bifrostErr := g.client.SpeechRequest(bifrostCtx, bifrostReq.SpeechRequest)
		if bifrostErr != nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, bifrostErr)
			return
		}

		if config.PostCallback != nil {
			if err := config.PostCallback(ctx, req, speechResponse); err != nil {
				g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(err, "failed to execute post-request callback"))
				return
			}
		}

		if speechResponse == nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(nil, "Bifrost response is nil after post-request callback"))
			return
		}

		bifrostExtraFields = speechResponse.ExtraFields

		if g.tryStreamLargeResponse(ctx, bifrostCtx, bifrostExtraFields) {
			return
		}

		if config.SpeechResponseConverter != nil {
			response, err = config.SpeechResponseConverter(bifrostCtx, speechResponse)
			if err != nil {
				g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(err, "failed to convert speech response"))
				return
			}
			// Early return skips the common footer — apply routed-identity headers here.
			lib.ApplyBifrostResponseHeaders(ctx, bifrostCtx, bifrostExtraFields)
			// Raw bytes are the audio itself, under the Content-Type the PostCallback set.
			if rawBytes, ok := response.([]byte); ok {
				ctx.Response.Header.Set("Content-Length", strconv.Itoa(len(rawBytes)))
				ctx.Response.SetBody(rawBytes)
				return
			}
			g.sendSuccess(ctx, bifrostCtx, config.ErrorConverter, response, nil)
			return
		} else {
			lib.ApplyBifrostResponseHeaders(ctx, bifrostCtx, bifrostExtraFields)
			responseFormat := ""
			if params := bifrostReq.SpeechRequest.Params; params != nil {
				responseFormat = params.ResponseFormat
			}
			ctx.Response.Header.Set("Content-Type", lib.SpeechContentType(responseFormat, speechResponse.Audio))
			ctx.Response.Header.Set("Content-Disposition", "attachment; filename="+lib.SpeechAttachmentFilename(responseFormat))
			ctx.Response.Header.Set("Content-Length", strconv.Itoa(len(speechResponse.Audio)))
			ctx.Response.SetBody(speechResponse.Audio)
			return
		}
	case bifrostReq.TranscriptionRequest != nil:
		transcriptionResponse, bifrostErr := g.client.TranscriptionRequest(bifrostCtx, bifrostReq.TranscriptionRequest)
		if bifrostErr != nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, bifrostErr)
			return
		}

		// Execute post-request callback if configured
		// This is typically used for response modification or additional processing
		if config.PostCallback != nil {
			if err := config.PostCallback(ctx, req, transcriptionResponse); err != nil {
				g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(err, "failed to execute post-request callback"))
				return
			}
		}

		if transcriptionResponse == nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(nil, "Bifrost response is nil after post-request callback"))
			return
		}

		if g.tryStreamLargeResponse(ctx, bifrostCtx, transcriptionResponse.ExtraFields) {
			return
		}

		// Convert Bifrost response to integration-specific format and send
		response, err = config.TranscriptionResponseConverter(bifrostCtx, transcriptionResponse)
		bifrostExtraFields = transcriptionResponse.ExtraFields

		// If converter returns raw bytes, write directly with provider headers.
		// Used for plain-text transcription formats (text, srt, vtt).
		if err == nil {
			if rawBytes, ok := response.([]byte); ok {
				lib.ApplyBifrostResponseHeaders(ctx, bifrostCtx, bifrostExtraFields)
				ctx.SetStatusCode(fasthttp.StatusOK)
				ctx.SetBody(rawBytes)
				return
			}
		}
	case bifrostReq.ImageGenerationRequest != nil:
		imageGenerationResponse, bifrostErr := g.client.ImageGenerationRequest(bifrostCtx, bifrostReq.ImageGenerationRequest)
		if bifrostErr != nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, bifrostErr)
			return
		}

		// Execute post-request callback if configured
		// This is typically used for response modification or additional processing
		if config.PostCallback != nil {
			if err := config.PostCallback(ctx, req, imageGenerationResponse); err != nil {
				g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(err, "failed to execute post-request callback"))
				return
			}
		}

		if imageGenerationResponse == nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(nil, "Bifrost response is nil after post-request callback"))
			return
		}

		if config.ImageGenerationResponseConverter == nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(nil, "missing ImageGenerationResponseConverter for integration"))
			return
		}

		if g.tryStreamLargeResponse(ctx, bifrostCtx, imageGenerationResponse.ExtraFields) {
			return
		}

		// Convert Bifrost response to integration-specific format and send
		response, err = config.ImageGenerationResponseConverter(bifrostCtx, imageGenerationResponse)
		bifrostExtraFields = imageGenerationResponse.ExtraFields
	case bifrostReq.ImageEditRequest != nil:
		imageEditResponse, bifrostErr := g.client.ImageEditRequest(bifrostCtx, bifrostReq.ImageEditRequest)
		if bifrostErr != nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, bifrostErr)
			return
		}

		// Execute post-request callback if configured
		// This is typically used for response modification or additional processing
		if config.PostCallback != nil {
			if err := config.PostCallback(ctx, req, imageEditResponse); err != nil {
				g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(err, "failed to execute post-request callback"))
				return
			}
		}

		if imageEditResponse == nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(nil, "Bifrost response is nil after post-request callback"))
			return
		}

		if config.ImageGenerationResponseConverter == nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(nil, "missing ImageGenerationResponseConverter for integration"))
			return
		}

		if g.tryStreamLargeResponse(ctx, bifrostCtx, imageEditResponse.ExtraFields) {
			return
		}

		// Convert Bifrost response to integration-specific format and send
		response, err = config.ImageGenerationResponseConverter(bifrostCtx, imageEditResponse)
		bifrostExtraFields = imageEditResponse.ExtraFields
	case bifrostReq.ImageVariationRequest != nil:
		imageVariationResponse, bifrostErr := g.client.ImageVariationRequest(bifrostCtx, bifrostReq.ImageVariationRequest)
		if bifrostErr != nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, bifrostErr)
			return
		}

		// Execute post-request callback if configured
		// This is typically used for response modification or additional processing
		if config.PostCallback != nil {
			if err := config.PostCallback(ctx, req, imageVariationResponse); err != nil {
				g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(err, "failed to execute post-request callback"))
				return
			}
		}

		if imageVariationResponse == nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(nil, "Bifrost response is nil after post-request callback"))
			return
		}

		if config.ImageGenerationResponseConverter == nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(nil, "missing ImageGenerationResponseConverter for integration"))
			return
		}

		if g.tryStreamLargeResponse(ctx, bifrostCtx, imageVariationResponse.ExtraFields) {
			return
		}

		// Convert Bifrost response to integration-specific format and send
		response, err = config.ImageGenerationResponseConverter(bifrostCtx, imageVariationResponse)
		bifrostExtraFields = imageVariationResponse.ExtraFields
	case bifrostReq.VideoGenerationRequest != nil:
		videoGenerationResponse, bifrostErr := g.client.VideoGenerationRequest(bifrostCtx, bifrostReq.VideoGenerationRequest)
		if bifrostErr != nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, bifrostErr)
			return
		}

		if config.PostCallback != nil {
			if err := config.PostCallback(ctx, req, videoGenerationResponse); err != nil {
				g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(err, "failed to execute post-request callback"))
				return
			}
		}

		if videoGenerationResponse == nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(nil, "Bifrost response is nil after post-request callback"))
			return
		}

		if config.VideoGenerationResponseConverter == nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(nil, "missing VideoGenerationResponseConverter for integration"))
			return
		}

		response, err = config.VideoGenerationResponseConverter(bifrostCtx, videoGenerationResponse)
		bifrostExtraFields = videoGenerationResponse.ExtraFields
	case bifrostReq.VideoEditRequest != nil:
		videoEditResponse, bifrostErr := g.client.VideoEditRequest(bifrostCtx, bifrostReq.VideoEditRequest)
		if bifrostErr != nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, bifrostErr)
			return
		}

		if config.PostCallback != nil {
			if err := config.PostCallback(ctx, req, videoEditResponse); err != nil {
				g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(err, "failed to execute post-request callback"))
				return
			}
		}

		if videoEditResponse == nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(nil, "Bifrost response is nil after post-request callback"))
			return
		}

		if config.VideoGenerationResponseConverter == nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(nil, "missing VideoGenerationResponseConverter for integration"))
			return
		}

		response, err = config.VideoGenerationResponseConverter(bifrostCtx, videoEditResponse)
		bifrostExtraFields = videoEditResponse.ExtraFields
	case bifrostReq.VideoRetrieveRequest != nil:
		videoRetrieveResponse, bifrostErr := g.client.VideoRetrieveRequest(bifrostCtx, bifrostReq.VideoRetrieveRequest)
		if bifrostErr != nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, bifrostErr)
			return
		}

		if config.PostCallback != nil {
			if err := config.PostCallback(ctx, req, videoRetrieveResponse); err != nil {
				g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(err, "failed to execute post-request callback"))
				return
			}
		}

		if videoRetrieveResponse == nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(nil, "Bifrost response is nil after post-request callback"))
			return
		}

		if config.VideoGenerationResponseConverter == nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(nil, "missing VideoGenerationResponseConverter for integration"))
			return
		}
		response, err = config.VideoGenerationResponseConverter(bifrostCtx, videoRetrieveResponse)
		bifrostExtraFields = videoRetrieveResponse.ExtraFields
	case bifrostReq.VideoDownloadRequest != nil:
		videoDownloadResponse, bifrostErr := g.client.VideoDownloadRequest(bifrostCtx, bifrostReq.VideoDownloadRequest)
		if bifrostErr != nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, bifrostErr)
			return
		}

		if config.PostCallback != nil {
			if err := config.PostCallback(ctx, req, videoDownloadResponse); err != nil {
				g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(err, "failed to execute post-request callback"))
				return
			}
		}

		if videoDownloadResponse == nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(nil, "Bifrost response is nil after post-request callback"))
			return
		}

		if config.VideoDownloadResponseConverter == nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(nil, "missing VideoDownloadResponseConverter for integration"))
			return
		}

		response, err = config.VideoDownloadResponseConverter(bifrostCtx, videoDownloadResponse)
		bifrostExtraFields = videoDownloadResponse.ExtraFields

		// If converter returns binary content, write directly with content-type.
		if err == nil {
			if rawBytes, ok := response.([]byte); ok {
				lib.ApplyBifrostResponseHeaders(ctx, bifrostCtx, bifrostExtraFields)
				contentType := videoDownloadResponse.ContentType
				if contentType == "" {
					contentType = "application/octet-stream"
				}
				ctx.Response.Header.Set("Content-Type", contentType)
				ctx.Response.Header.Set("Content-Length", strconv.Itoa(len(rawBytes)))
				ctx.Response.SetBody(rawBytes)
				return
			}
		}
	case bifrostReq.VideoDeleteRequest != nil:
		videoDeleteResponse, bifrostErr := g.client.VideoDeleteRequest(bifrostCtx, bifrostReq.VideoDeleteRequest)
		if bifrostErr != nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, bifrostErr)
			return
		}

		if config.PostCallback != nil {
			if err := config.PostCallback(ctx, req, videoDeleteResponse); err != nil {
				g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(err, "failed to execute post-request callback"))
				return
			}
		}

		if videoDeleteResponse == nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(nil, "Bifrost response is nil after post-request callback"))
			return
		}

		if config.VideoDeleteResponseConverter == nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(nil, "missing VideoDeleteResponseConverter for integration"))
			return
		}

		response, err = config.VideoDeleteResponseConverter(bifrostCtx, videoDeleteResponse)
		bifrostExtraFields = videoDeleteResponse.ExtraFields
	case bifrostReq.VideoRemixRequest != nil:
		videoRemixResponse, bifrostErr := g.client.VideoRemixRequest(bifrostCtx, bifrostReq.VideoRemixRequest)
		if bifrostErr != nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, bifrostErr)
			return
		}

		if config.PostCallback != nil {
			if err := config.PostCallback(ctx, req, videoRemixResponse); err != nil {
				g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(err, "failed to execute post-request callback"))
				return
			}
		}

		if videoRemixResponse == nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(nil, "Bifrost response is nil after post-request callback"))
			return
		}

		if config.VideoGenerationResponseConverter == nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(nil, "missing VideoGenerationResponseConverter for integration"))
			return
		}

		response, err = config.VideoGenerationResponseConverter(bifrostCtx, videoRemixResponse)
		bifrostExtraFields = videoRemixResponse.ExtraFields
	case bifrostReq.VideoListRequest != nil:

		// extract provider from header
		providerHeader := strings.ToLower(string(ctx.Request.Header.Peek("x-bf-video-list-provider")))
		if providerHeader != "" {
			bifrostReq.VideoListRequest.Provider = schemas.ModelProvider(providerHeader)
		} else if bifrostReq.VideoListRequest.Provider == "" {
			bifrostReq.VideoListRequest.Provider = schemas.OpenAI
		}
		videoListResponse, bifrostErr := g.client.VideoListRequest(bifrostCtx, bifrostReq.VideoListRequest)
		if bifrostErr != nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, bifrostErr)
			return
		}

		if config.PostCallback != nil {
			if err := config.PostCallback(ctx, req, videoListResponse); err != nil {
				g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(err, "failed to execute post-request callback"))
				return
			}
		}

		if videoListResponse == nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(nil, "Bifrost response is nil after post-request callback"))
			return
		}

		if config.VideoListResponseConverter == nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(nil, "missing VideoListResponseConverter for integration"))
			return
		}

		response, err = config.VideoListResponseConverter(bifrostCtx, videoListResponse)
		bifrostExtraFields = videoListResponse.ExtraFields

	case bifrostReq.ResponsesRetrieveRequest != nil:
		responsesRetrieveResponse, bifrostErr := g.client.ResponsesRetrieveRequest(bifrostCtx, bifrostReq.ResponsesRetrieveRequest)
		if bifrostErr != nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, bifrostErr)
			return
		}
		if config.PostCallback != nil {
			if err := config.PostCallback(ctx, req, responsesRetrieveResponse); err != nil {
				g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(err, "failed to execute post-request callback"))
				return
			}
		}
		if responsesRetrieveResponse == nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(nil, "Bifrost response is nil after post-request callback"))
			return
		}
		if config.ResponsesResponseConverter == nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(nil, "missing ResponsesResponseConverter for integration"))
			return
		}
		response, err = config.ResponsesResponseConverter(bifrostCtx, responsesRetrieveResponse)
		bifrostExtraFields = responsesRetrieveResponse.ExtraFields

	case bifrostReq.ResponsesDeleteRequest != nil:
		responsesDeleteResponse, bifrostErr := g.client.ResponsesDeleteRequest(bifrostCtx, bifrostReq.ResponsesDeleteRequest)
		if bifrostErr != nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, bifrostErr)
			return
		}
		if config.PostCallback != nil {
			if err := config.PostCallback(ctx, req, responsesDeleteResponse); err != nil {
				g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(err, "failed to execute post-request callback"))
				return
			}
		}
		if responsesDeleteResponse == nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(nil, "Bifrost response is nil after post-request callback"))
			return
		}
		if config.ResponsesDeleteResponseConverter != nil {
			response, err = config.ResponsesDeleteResponseConverter(bifrostCtx, responsesDeleteResponse)
		} else {
			response = responsesDeleteResponse
		}
		bifrostExtraFields = responsesDeleteResponse.ExtraFields

	case bifrostReq.ResponsesCancelRequest != nil:
		responsesCancelResponse, bifrostErr := g.client.ResponsesCancelRequest(bifrostCtx, bifrostReq.ResponsesCancelRequest)
		if bifrostErr != nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, bifrostErr)
			return
		}
		if config.PostCallback != nil {
			if err := config.PostCallback(ctx, req, responsesCancelResponse); err != nil {
				g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(err, "failed to execute post-request callback"))
				return
			}
		}
		if responsesCancelResponse == nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(nil, "Bifrost response is nil after post-request callback"))
			return
		}
		if config.ResponsesResponseConverter == nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(nil, "missing ResponsesResponseConverter for integration"))
			return
		}
		response, err = config.ResponsesResponseConverter(bifrostCtx, responsesCancelResponse)
		bifrostExtraFields = responsesCancelResponse.ExtraFields

	case bifrostReq.ResponsesInputItemsRequest != nil:
		inputItemsResponse, bifrostErr := g.client.ResponsesInputItemsRequest(bifrostCtx, bifrostReq.ResponsesInputItemsRequest)
		if bifrostErr != nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, bifrostErr)
			return
		}
		if config.PostCallback != nil {
			if err := config.PostCallback(ctx, req, inputItemsResponse); err != nil {
				g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(err, "failed to execute post-request callback"))
				return
			}
		}
		if inputItemsResponse == nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(nil, "Bifrost response is nil after post-request callback"))
			return
		}
		response = inputItemsResponse
		bifrostExtraFields = inputItemsResponse.ExtraFields

	case bifrostReq.CountTokensRequest != nil:
		countTokensResponse, bifrostErr := g.client.CountTokensRequest(bifrostCtx, bifrostReq.CountTokensRequest)
		if bifrostErr != nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, bifrostErr)
			return
		}

		// Execute post-request callback if configured
		// This is typically used for response modification or additional processing
		if config.PostCallback != nil {
			if err := config.PostCallback(ctx, req, countTokensResponse); err != nil {
				g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(err, "failed to execute post-request callback"))
				return
			}
		}

		if countTokensResponse == nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(nil, "Bifrost response is nil after post-request callback"))
			return
		}

		// Convert Bifrost response to integration-specific format and send
		if config.CountTokensResponseConverter == nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(nil, "CountTokensResponseConverter not configured"))
			return
		}
		response, err = config.CountTokensResponseConverter(bifrostCtx, countTokensResponse)
		bifrostExtraFields = countTokensResponse.ExtraFields

	case bifrostReq.CompactionRequest != nil:
		compactionResponse, bifrostErr := g.client.CompactionRequest(bifrostCtx, bifrostReq.CompactionRequest)
		if bifrostErr != nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, bifrostErr)
			return
		}

		if config.PostCallback != nil {
			if err := config.PostCallback(ctx, req, compactionResponse); err != nil {
				g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(err, "failed to execute post-request callback"))
				return
			}
		}

		if compactionResponse == nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(nil, "Bifrost response is nil after post-request callback"))
			return
		}

		if config.CompactionResponseConverter == nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(nil, "CompactionResponseConverter not configured"))
			return
		}
		response, err = config.CompactionResponseConverter(bifrostCtx, compactionResponse)
		bifrostExtraFields = compactionResponse.ExtraFields

	default:
		g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(nil, "Invalid request type"))
		return
	}

	if err != nil {
		g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(err, "failed to encode response"))
		return
	}

	// Forward upstream provider response headers (filtered) plus the bifrost-level
	// `x-bifrost-*` routing identity headers, only after conversion succeeds.
	lib.ApplyBifrostResponseHeaders(ctx, bifrostCtx, bifrostExtraFields)

	if g.tryStreamLargeResponse(ctx, bifrostCtx, bifrostExtraFields) {
		return
	}

	g.sendSuccess(ctx, bifrostCtx, config.ErrorConverter, response, nil)
}

// --- Async integration handlers ---

func (r *safeguardReview) asyncResponse(bgCtx *schemas.BifrostContext, resp *schemas.BifrostResponsesResponse, convert ResponsesResponseConverter) (*schemas.BifrostResponsesResponse, *schemas.BifrostError) {
	converted, convErr := convert(bgCtx, responsesResponseForConverter(bgCtx, resp))
	if convErr != nil {
		return nil, newBifrostError(convErr, "safeguard response conversion failed")
	}
	body, convErr := reviewJSON(converted)
	if convErr != nil {
		return nil, newBifrostError(convErr, "safeguard response serialization failed")
	}
	results, convErr := r.unaryResults(bgCtx, body)
	if convErr != nil {
		return nil, newBifrostError(convErr, "safeguard review failed")
	}
	if results != nil {
		reviewed := *resp
		reviewed.SafeguardResults = results
		// Retrieval re-renders the message. Its raw upstream copy predates review.
		reviewed.ExtraFields.RawResponse = nil
		return &reviewed, nil
	}
	return resp, nil
}

// handleAsyncCreate submits an async job for the current inference request.
// It stores the raw Bifrost response in the DB; the response converter is applied at retrieval time.
func (g *GenericRouter) handleAsyncCreate(
	ctx *fasthttp.RequestCtx,
	config RouteConfig,
	req interface{},
	bifrostReq *schemas.BifrostRequest,
	bifrostCtx *schemas.BifrostContext,
) {
	executor := g.handlerStore.GetAsyncJobExecutor()
	if executor == nil {
		g.sendError(ctx, bifrostCtx, config.ErrorConverter,
			newBifrostError(nil, "async operations not available: logs store not configured"))
		return
	}

	// Reject streaming + async
	if streamingReq, ok := req.(StreamingRequest); ok && streamingReq.IsStreamingRequested() {
		g.sendError(ctx, bifrostCtx, config.ErrorConverter,
			newBifrostErrorWithCode(nil, "streaming is not supported for async requests", fasthttp.StatusBadRequest))
		return
	}

	// Reject non-inference routes (batch, file, container)
	if config.BatchRequestConverter != nil || config.FileRequestConverter != nil ||
		config.ContainerRequestConverter != nil || config.ContainerFileRequestConverter != nil {
		g.sendError(ctx, bifrostCtx, config.ErrorConverter,
			newBifrostError(nil, "async is not supported for batch, file, or container operations"))
		return
	}

	switch config.GetHTTPRequestType(ctx) {
	case schemas.ChatCompletionRequest:
		if config.AsyncChatResponseConverter == nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(nil, "async operation is not supported on this route"))
			return
		}
	case schemas.ResponsesRequest:
		if config.AsyncResponsesResponseConverter == nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(nil, "async operation is not supported on this route"))
			return
		}
	default:
		g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(nil, "async operation is not supported on this route"))
		return
	}

	operationType := config.GetHTTPRequestType(ctx)
	resultTTL := getResultTTLFromHeaderWithDefault(ctx, g.handlerStore.GetAsyncJobResultTTL())

	// The operation closure runs the Bifrost client call in the background.
	// It returns the raw typed Bifrost response (NOT provider-converted).
	// The response converter is applied at retrieval time via handleAsyncRetrieve.
	review, convert := config.review, config.ResponsesResponseConverter // Captured alone so config stays on the stack.
	operation := func(bgCtx *schemas.BifrostContext) (interface{}, *schemas.BifrostError) {
		if review != nil {
			defer review.log.finish(nil)
		}
		switch {
		case bifrostReq.ChatRequest != nil:
			return g.client.ChatCompletionRequest(bgCtx, bifrostReq.ChatRequest)
		case bifrostReq.ResponsesRequest != nil:
			resp, err := g.client.ResponsesRequest(bgCtx, bifrostReq.ResponsesRequest)
			if err != nil || resp == nil || review == nil || !review.activate(bgCtx, resp.ExtraFields) {
				return resp, err
			}
			return review.asyncResponse(bgCtx, resp, convert)
		default:
			return nil, newBifrostError(nil, "unsupported request type for async execution")
		}
	}

	job, err := executor.SubmitJob(bifrostCtx, resultTTL, operation, operationType)
	if err != nil {
		// An unusable webhook reference is the caller's mistake, not a
		// server failure.
		if errors.Is(err, logstore.ErrInvalidWebhookReference) {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter,
				newBifrostErrorWithCode(err, "failed to create async job", fasthttp.StatusBadRequest))
			return
		}
		// The deployment requires a credential and the submit carried none.
		if errors.Is(err, logstore.ErrAsyncJobNotAdmitted) {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter,
				newBifrostErrorWithCode(err, "authentication is required to create an async job", fasthttp.StatusUnauthorized))
			return
		}
		g.sendError(ctx, bifrostCtx, config.ErrorConverter,
			newBifrostError(err, "failed to create async job"))
		return
	}

	g.handleAsyncJobResponse(ctx, bifrostCtx, config, job)
}

// handleAsyncRetrieve retrieves an async job by ID and returns the response
// using the route's response converter for completed jobs.
func (g *GenericRouter) handleAsyncRetrieve(
	ctx *fasthttp.RequestCtx,
	config RouteConfig,
	bifrostCtx *schemas.BifrostContext,
) {
	executor := g.handlerStore.GetAsyncJobExecutor()
	if executor == nil {
		g.sendError(ctx, bifrostCtx, config.ErrorConverter,
			newBifrostError(nil, "async operations not available: logs store not configured"))
		return
	}

	jobID := string(ctx.Request.Header.Peek(schemas.AsyncHeaderGetID))
	if jobID == "" {
		g.sendError(ctx, bifrostCtx, config.ErrorConverter,
			newBifrostError(nil, "x-bf-async-id header value is empty"))
		return
	}

	vkValue := getVirtualKeyFromBifrostContext(bifrostCtx)

	job, err := executor.RetrieveJob(bifrostCtx, jobID, vkValue, config.GetHTTPRequestType(ctx))
	if err != nil {
		if errors.Is(err, logstore.ErrJobInternal) {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter,
				newBifrostErrorWithCode(err, "failed to retrieve async job", fasthttp.StatusInternalServerError))
		} else {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter,
				newBifrostErrorWithCode(err, "job not found or expired", fasthttp.StatusNotFound))
		}
		return
	}

	g.handleAsyncJobResponse(ctx, bifrostCtx, config, job)
}

func (g *GenericRouter) handleAsyncJobResponse(ctx *fasthttp.RequestCtx, bifrostCtx *schemas.BifrostContext, config RouteConfig, job *logstore.AsyncJob) {
	ctx.SetContentType("application/json")

	resp := job.ToResponse()

	switch job.Status {
	case schemas.AsyncJobStatusPending, schemas.AsyncJobStatusProcessing, schemas.AsyncJobStatusCompleted:
		switch job.RequestType {
		case schemas.ChatCompletionRequest:
			if config.AsyncChatResponseConverter == nil || config.ChatResponseConverter == nil {
				g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(nil, "async operation is not supported on this route"))
				return
			}
			response, extraHeaders, err := config.AsyncChatResponseConverter(bifrostCtx, resp, config.ChatResponseConverter)
			if err != nil {
				g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(err, "failed to convert async chat response"))
				return
			}
			g.sendSuccess(ctx, bifrostCtx, config.ErrorConverter, response, extraHeaders)
			return
		case schemas.ResponsesRequest:
			if config.AsyncResponsesResponseConverter == nil || config.ResponsesResponseConverter == nil {
				g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(nil, "either async responses response converter or responses response converter not configured"))
				return
			}
			response, extraHeaders, err := config.AsyncResponsesResponseConverter(bifrostCtx, resp, config.ResponsesResponseConverter)
			if err != nil {
				g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(err, "failed to convert async responses response"))
				return
			}
			g.sendSuccess(ctx, bifrostCtx, config.ErrorConverter, response, extraHeaders)
			return
		default:
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(nil, "unknown request type"))
			return
		}

	case schemas.AsyncJobStatusFailed:
		var err schemas.BifrostError
		// Deserialize the stored BifrostError and send through provider error converter
		if job.Error != "" {
			if unmarshalErr := sonic.Unmarshal([]byte(job.Error), &err); unmarshalErr != nil {
				// If unmarshal fails, create a basic error with the raw error string
				err = schemas.BifrostError{
					Error: &schemas.ErrorField{
						Message: job.Error,
					},
				}
			}
		}
		g.sendError(ctx, bifrostCtx, config.ErrorConverter, &err)
	}
}

// modelCatalog returns the server's model catalog, or nil when the handler store
// has none. The catalog's enrich methods are nil-safe, so callers need no check.
// Drop-in models routes enrich through it exactly as the native /v1/models
// route does, so an SDK listing reports the same limits, pricing and
// deprecation as the native one.
func (g *GenericRouter) modelCatalog() *modelcatalog.ModelCatalog {
	if provider, ok := g.handlerStore.(modelCatalogProvider); ok {
		return provider.GetModelCatalog()
	}
	return nil
}

// handleBatchRequest handles batch API requests (create, list, retrieve, cancel, results)
func (g *GenericRouter) handleBatchRequest(ctx *fasthttp.RequestCtx, config RouteConfig, req interface{}, batchReq *BatchRequest, bifrostCtx *schemas.BifrostContext) {
	var response interface{}
	var err error
	var bifrostExtraFields schemas.BifrostResponseExtraFields

	switch batchReq.Type {
	case schemas.BatchCreateRequest:
		if batchReq.CreateRequest == nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(nil, "invalid batch create request"))
			return
		}
		batchResponse, bifrostErr := g.client.BatchCreateRequest(bifrostCtx, batchReq.CreateRequest)
		if bifrostErr != nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, bifrostErr)
			return
		}
		if config.PostCallback != nil {
			if err := config.PostCallback(ctx, req, batchResponse); err != nil {
				g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(err, "failed to execute post-request callback"))
				return
			}
		}
		bifrostExtraFields = batchResponse.ExtraFields
		if config.BatchCreateResponseConverter != nil {
			response, err = config.BatchCreateResponseConverter(bifrostCtx, batchResponse)
		} else {
			response = batchResponse
		}

	case schemas.BatchListRequest:
		if batchReq.ListRequest == nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(nil, "invalid batch list request"))
			return
		}
		batchResponse, bifrostErr := g.client.BatchListRequest(bifrostCtx, batchReq.ListRequest)
		if bifrostErr != nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, bifrostErr)
			return
		}
		if config.PostCallback != nil {
			if err := config.PostCallback(ctx, req, batchResponse); err != nil {
				g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(err, "failed to execute post-request callback"))
				return
			}
		}
		bifrostExtraFields = batchResponse.ExtraFields
		if config.BatchListResponseConverter != nil {
			response, err = config.BatchListResponseConverter(bifrostCtx, batchResponse)
		} else {
			response = batchResponse
		}

	case schemas.BatchRetrieveRequest:
		if batchReq.RetrieveRequest == nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(nil, "invalid batch retrieve request"))
			return
		}
		batchResponse, bifrostErr := g.client.BatchRetrieveRequest(bifrostCtx, batchReq.RetrieveRequest)
		if bifrostErr != nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, bifrostErr)
			return
		}
		if config.PostCallback != nil {
			if err := config.PostCallback(ctx, req, batchResponse); err != nil {
				g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(err, "failed to execute post-request callback"))
				return
			}
		}
		bifrostExtraFields = batchResponse.ExtraFields
		if config.BatchRetrieveResponseConverter != nil {
			response, err = config.BatchRetrieveResponseConverter(bifrostCtx, batchResponse)
		} else {
			response = batchResponse
		}

	case schemas.BatchCancelRequest:
		if batchReq.CancelRequest == nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(nil, "invalid batch cancel request"))
			return
		}
		batchResponse, bifrostErr := g.client.BatchCancelRequest(bifrostCtx, batchReq.CancelRequest)
		if bifrostErr != nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, bifrostErr)
			return
		}
		if config.PostCallback != nil {
			if err := config.PostCallback(ctx, req, batchResponse); err != nil {
				g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(err, "failed to execute post-request callback"))
				return
			}
		}
		bifrostExtraFields = batchResponse.ExtraFields
		if config.BatchCancelResponseConverter != nil {
			response, err = config.BatchCancelResponseConverter(bifrostCtx, batchResponse)
		} else {
			response = batchResponse
		}
	case schemas.BatchDeleteRequest:
		if batchReq.DeleteRequest == nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(nil, "invalid batch delete request"))
			return
		}
		batchResponse, bifrostErr := g.client.BatchDeleteRequest(bifrostCtx, batchReq.DeleteRequest)
		if bifrostErr != nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, bifrostErr)
			return
		}
		if config.PostCallback != nil {
			if err := config.PostCallback(ctx, req, batchResponse); err != nil {
				g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(err, "failed to execute post-request callback"))
				return
			}
		}
		bifrostExtraFields = batchResponse.ExtraFields
		if config.BatchDeleteResponseConverter != nil {
			response, err = config.BatchDeleteResponseConverter(bifrostCtx, batchResponse)
		} else {
			response = batchResponse
		}

	case schemas.BatchResultsRequest:
		if batchReq.ResultsRequest == nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(nil, "invalid batch results request"))
			return
		}
		batchResponse, bifrostErr := g.client.BatchResultsRequest(bifrostCtx, batchReq.ResultsRequest)
		if bifrostErr != nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, bifrostErr)
			return
		}
		if config.PostCallback != nil {
			if err := config.PostCallback(ctx, req, batchResponse); err != nil {
				g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(err, "failed to execute post-request callback"))
				return
			}
		}
		bifrostExtraFields = batchResponse.ExtraFields
		if config.BatchResultsResponseConverter != nil {
			response, err = config.BatchResultsResponseConverter(bifrostCtx, batchResponse)
		} else {
			response = batchResponse
		}

	default:
		g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(nil, "Unknown batch request type"))
		return
	}

	if err != nil {
		g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(err, "failed to convert batch response"))
		return
	}

	lib.ApplyBifrostResponseHeaders(ctx, bifrostCtx, bifrostExtraFields)
	g.sendSuccess(ctx, bifrostCtx, config.ErrorConverter, response, nil)
}

// handleFileRequest handles file API requests (upload, list, retrieve, delete, content)
func (g *GenericRouter) handleFileRequest(ctx *fasthttp.RequestCtx, config RouteConfig, req interface{}, fileReq *FileRequest, bifrostCtx *schemas.BifrostContext) {
	var response interface{}
	var err error
	var bifrostExtraFields schemas.BifrostResponseExtraFields

	switch fileReq.Type {
	case schemas.FileUploadRequest:
		if fileReq.UploadRequest == nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(nil, "invalid file upload request"))
			return
		}
		fileResponse, bifrostErr := g.client.FileUploadRequest(bifrostCtx, fileReq.UploadRequest)
		if bifrostErr != nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, bifrostErr)
			return
		}
		if config.PostCallback != nil {
			if err := config.PostCallback(ctx, req, fileResponse); err != nil {
				g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(err, "failed to execute post-request callback"))
				return
			}
		}
		bifrostExtraFields = fileResponse.ExtraFields
		if config.FileUploadResponseConverter != nil {
			response, err = config.FileUploadResponseConverter(bifrostCtx, fileResponse)
		} else {
			response = fileResponse
		}

	case schemas.FileListRequest:
		if fileReq.ListRequest == nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(nil, "invalid file list request"))
			return
		}
		fileResponse, bifrostErr := g.client.FileListRequest(bifrostCtx, fileReq.ListRequest)
		if bifrostErr != nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, bifrostErr)
			return
		}
		if config.PostCallback != nil {
			if err := config.PostCallback(ctx, req, fileResponse); err != nil {
				g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(err, "failed to execute post-request callback"))
				return
			}
		}
		bifrostExtraFields = fileResponse.ExtraFields
		if config.FileListResponseConverter != nil {
			response, err = config.FileListResponseConverter(bifrostCtx, fileResponse)
			if err != nil {
				g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(err, "failed to convert file list response"))
				return
			}
			// Handle raw byte responses (e.g., XML for S3 APIs)
			if rawBytes, ok := response.([]byte); ok {
				lib.ApplyBifrostResponseHeaders(ctx, bifrostCtx, bifrostExtraFields)
				ctx.SetBody(rawBytes)
				return
			}
		} else {
			response = fileResponse
		}

	case schemas.FileRetrieveRequest:
		if fileReq.RetrieveRequest == nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(nil, "invalid file retrieve request"))
			return
		}
		fileResponse, bifrostErr := g.client.FileRetrieveRequest(bifrostCtx, fileReq.RetrieveRequest)
		if bifrostErr != nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, bifrostErr)
			return
		}
		if config.PostCallback != nil {
			if err := config.PostCallback(ctx, req, fileResponse); err != nil {
				g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(err, "failed to execute post-request callback"))
				return
			}
		}
		bifrostExtraFields = fileResponse.ExtraFields
		if config.FileRetrieveResponseConverter != nil {
			response, err = config.FileRetrieveResponseConverter(bifrostCtx, fileResponse)
		} else {
			response = fileResponse
		}

	case schemas.FileDeleteRequest:
		if fileReq.DeleteRequest == nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(nil, "invalid file delete request"))
			return
		}
		fileResponse, bifrostErr := g.client.FileDeleteRequest(bifrostCtx, fileReq.DeleteRequest)
		if bifrostErr != nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, bifrostErr)
			return
		}
		if config.PostCallback != nil {
			if err := config.PostCallback(ctx, req, fileResponse); err != nil {
				g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(err, "failed to execute post-request callback"))
				return
			}
		}
		bifrostExtraFields = fileResponse.ExtraFields
		if config.FileDeleteResponseConverter != nil {
			response, err = config.FileDeleteResponseConverter(bifrostCtx, fileResponse)
		} else {
			response = fileResponse
		}

	case schemas.FileContentRequest:
		if fileReq.ContentRequest == nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(nil, "invalid file content request"))
			return
		}
		fileResponse, bifrostErr := g.client.FileContentRequest(bifrostCtx, fileReq.ContentRequest)
		if bifrostErr != nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, bifrostErr)
			return
		}
		if config.PostCallback != nil {
			if err := config.PostCallback(ctx, req, fileResponse); err != nil {
				g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(err, "failed to execute post-request callback"))
				return
			}
		}
		// For file content, handle binary response specially if no converter is set
		bifrostExtraFields = fileResponse.ExtraFields
		if config.FileContentResponseConverter != nil {
			response, err = config.FileContentResponseConverter(bifrostCtx, fileResponse)
			if err != nil {
				g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(err, "failed to convert file content response"))
				return
			}
			// Early return skips the common footer — apply routed-identity headers here.
			lib.ApplyBifrostResponseHeaders(ctx, bifrostCtx, bifrostExtraFields)
			// Check if response is raw bytes - write directly without JSON encoding
			if rawBytes, ok := response.([]byte); ok {
				ctx.Response.Header.Set("Content-Type", fileResponse.ContentType)
				ctx.Response.Header.Set("Content-Length", strconv.Itoa(len(rawBytes)))
				ctx.Response.SetBody(rawBytes)
			} else {
				g.sendSuccess(ctx, bifrostCtx, config.ErrorConverter, response, nil)
			}
		} else {
			// Return raw file content
			lib.ApplyBifrostResponseHeaders(ctx, bifrostCtx, bifrostExtraFields)
			ctx.Response.Header.Set("Content-Type", fileResponse.ContentType)
			ctx.Response.Header.Set("Content-Length", strconv.Itoa(len(fileResponse.Content)))
			ctx.Response.SetBody(fileResponse.Content)
		}
		return

	default:
		g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(nil, "Unknown file request type"))
		return
	}

	if err != nil {
		g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(err, "failed to convert file response"))
		return
	}

	// If response is nil, PostCallback has set headers/status - return without body
	if response == nil {
		return
	}

	lib.ApplyBifrostResponseHeaders(ctx, bifrostCtx, bifrostExtraFields)
	g.sendSuccess(ctx, bifrostCtx, config.ErrorConverter, response, nil)
}

// handleContainerRequest handles container API requests (create, list, retrieve, delete)
func (g *GenericRouter) handleContainerRequest(ctx *fasthttp.RequestCtx, config RouteConfig, req interface{}, containerReq *ContainerRequest, bifrostCtx *schemas.BifrostContext) {
	var response interface{}
	var err error
	var bifrostExtraFields schemas.BifrostResponseExtraFields

	switch containerReq.Type {
	case schemas.ContainerCreateRequest:
		if containerReq.CreateRequest == nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(nil, "invalid container create request"))
			return
		}
		containerResponse, bifrostErr := g.client.ContainerCreateRequest(bifrostCtx, containerReq.CreateRequest)
		if bifrostErr != nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, bifrostErr)
			return
		}
		if config.PostCallback != nil {
			if err := config.PostCallback(ctx, req, containerResponse); err != nil {
				g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(err, "failed to execute post-request callback"))
				return
			}
		}
		bifrostExtraFields = containerResponse.ExtraFields
		if config.ContainerCreateResponseConverter != nil {
			response, err = config.ContainerCreateResponseConverter(bifrostCtx, containerResponse)
		} else {
			response = containerResponse
		}

	case schemas.ContainerListRequest:
		if containerReq.ListRequest == nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(nil, "invalid container list request"))
			return
		}
		containerResponse, bifrostErr := g.client.ContainerListRequest(bifrostCtx, containerReq.ListRequest)
		if bifrostErr != nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, bifrostErr)
			return
		}
		if config.PostCallback != nil {
			if err := config.PostCallback(ctx, req, containerResponse); err != nil {
				g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(err, "failed to execute post-request callback"))
				return
			}
		}
		bifrostExtraFields = containerResponse.ExtraFields
		if config.ContainerListResponseConverter != nil {
			response, err = config.ContainerListResponseConverter(bifrostCtx, containerResponse)
		} else {
			response = containerResponse
		}

	case schemas.ContainerRetrieveRequest:
		if containerReq.RetrieveRequest == nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(nil, "invalid container retrieve request"))
			return
		}
		containerResponse, bifrostErr := g.client.ContainerRetrieveRequest(bifrostCtx, containerReq.RetrieveRequest)
		if bifrostErr != nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, bifrostErr)
			return
		}
		if config.PostCallback != nil {
			if err := config.PostCallback(ctx, req, containerResponse); err != nil {
				g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(err, "failed to execute post-request callback"))
				return
			}
		}
		bifrostExtraFields = containerResponse.ExtraFields
		if config.ContainerRetrieveResponseConverter != nil {
			response, err = config.ContainerRetrieveResponseConverter(bifrostCtx, containerResponse)
		} else {
			response = containerResponse
		}

	case schemas.ContainerDeleteRequest:
		if containerReq.DeleteRequest == nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(nil, "invalid container delete request"))
			return
		}
		containerResponse, bifrostErr := g.client.ContainerDeleteRequest(bifrostCtx, containerReq.DeleteRequest)
		if bifrostErr != nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, bifrostErr)
			return
		}
		if config.PostCallback != nil {
			if err := config.PostCallback(ctx, req, containerResponse); err != nil {
				g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(err, "failed to execute post-request callback"))
				return
			}
		}
		bifrostExtraFields = containerResponse.ExtraFields
		if config.ContainerDeleteResponseConverter != nil {
			response, err = config.ContainerDeleteResponseConverter(bifrostCtx, containerResponse)
		} else {
			response = containerResponse
		}

	default:
		g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(nil, "Unknown container request type"))
		return
	}

	if err != nil {
		g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(err, "failed to convert container response"))
		return
	}

	lib.ApplyBifrostResponseHeaders(ctx, bifrostCtx, bifrostExtraFields)
	g.sendSuccess(ctx, bifrostCtx, config.ErrorConverter, response, nil)
}

// handleContainerFileRequest handles container file API requests (create, list, retrieve, content, delete)
func (g *GenericRouter) handleContainerFileRequest(ctx *fasthttp.RequestCtx, config RouteConfig, req interface{}, containerFileReq *ContainerFileRequest, bifrostCtx *schemas.BifrostContext) {
	var response interface{}
	var err error
	var bifrostExtraFields schemas.BifrostResponseExtraFields

	switch containerFileReq.Type {
	case schemas.ContainerFileCreateRequest:
		if containerFileReq.CreateRequest == nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(nil, "invalid container file create request"))
			return
		}
		containerFileResponse, bifrostErr := g.client.ContainerFileCreateRequest(bifrostCtx, containerFileReq.CreateRequest)
		if bifrostErr != nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, bifrostErr)
			return
		}
		if config.PostCallback != nil {
			if err := config.PostCallback(ctx, req, containerFileResponse); err != nil {
				g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(err, "failed to execute post-request callback"))
				return
			}
		}
		bifrostExtraFields = containerFileResponse.ExtraFields
		if config.ContainerFileCreateResponseConverter != nil {
			response, err = config.ContainerFileCreateResponseConverter(bifrostCtx, containerFileResponse)
		} else {
			response = containerFileResponse
		}

	case schemas.ContainerFileListRequest:
		if containerFileReq.ListRequest == nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(nil, "invalid container file list request"))
			return
		}
		containerFileResponse, bifrostErr := g.client.ContainerFileListRequest(bifrostCtx, containerFileReq.ListRequest)
		if bifrostErr != nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, bifrostErr)
			return
		}
		if config.PostCallback != nil {
			if err := config.PostCallback(ctx, req, containerFileResponse); err != nil {
				g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(err, "failed to execute post-request callback"))
				return
			}
		}
		bifrostExtraFields = containerFileResponse.ExtraFields
		if config.ContainerFileListResponseConverter != nil {
			response, err = config.ContainerFileListResponseConverter(bifrostCtx, containerFileResponse)
		} else {
			response = containerFileResponse
		}

	case schemas.ContainerFileRetrieveRequest:
		if containerFileReq.RetrieveRequest == nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(nil, "invalid container file retrieve request"))
			return
		}
		containerFileResponse, bifrostErr := g.client.ContainerFileRetrieveRequest(bifrostCtx, containerFileReq.RetrieveRequest)
		if bifrostErr != nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, bifrostErr)
			return
		}
		if config.PostCallback != nil {
			if err := config.PostCallback(ctx, req, containerFileResponse); err != nil {
				g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(err, "failed to execute post-request callback"))
				return
			}
		}
		bifrostExtraFields = containerFileResponse.ExtraFields
		if config.ContainerFileRetrieveResponseConverter != nil {
			response, err = config.ContainerFileRetrieveResponseConverter(bifrostCtx, containerFileResponse)
		} else {
			response = containerFileResponse
		}

	case schemas.ContainerFileContentRequest:
		if containerFileReq.ContentRequest == nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(nil, "invalid container file content request"))
			return
		}
		containerFileResponse, bifrostErr := g.client.ContainerFileContentRequest(bifrostCtx, containerFileReq.ContentRequest)
		if bifrostErr != nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, bifrostErr)
			return
		}
		if config.PostCallback != nil {
			if err := config.PostCallback(ctx, req, containerFileResponse); err != nil {
				g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(err, "failed to execute post-request callback"))
				return
			}
		}
		// For content requests, handle binary response specially if converter is set
		bifrostExtraFields = containerFileResponse.ExtraFields
		if config.ContainerFileContentResponseConverter != nil {
			response, err = config.ContainerFileContentResponseConverter(bifrostCtx, containerFileResponse)
			if err != nil {
				g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(err, "failed to convert container file content response"))
				return
			}
			// Early return skips the common footer — apply routed-identity headers here.
			lib.ApplyBifrostResponseHeaders(ctx, bifrostCtx, bifrostExtraFields)
			// Check if response is raw bytes - write directly without JSON encoding
			if rawBytes, ok := response.([]byte); ok {
				ctx.Response.Header.Set("Content-Type", containerFileResponse.ContentType)
				ctx.Response.Header.Set("Content-Length", strconv.Itoa(len(rawBytes)))
				ctx.Response.SetBody(rawBytes)
			} else {
				g.sendSuccess(ctx, bifrostCtx, config.ErrorConverter, response, nil)
			}
		} else {
			// Return raw binary content
			lib.ApplyBifrostResponseHeaders(ctx, bifrostCtx, bifrostExtraFields)
			ctx.Response.Header.Set("Content-Type", containerFileResponse.ContentType)
			ctx.Response.Header.Set("Content-Length", strconv.Itoa(len(containerFileResponse.Content)))
			ctx.Response.SetBody(containerFileResponse.Content)
		}
		return

	case schemas.ContainerFileDeleteRequest:
		if containerFileReq.DeleteRequest == nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(nil, "invalid container file delete request"))
			return
		}
		containerFileResponse, bifrostErr := g.client.ContainerFileDeleteRequest(bifrostCtx, containerFileReq.DeleteRequest)
		if bifrostErr != nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, bifrostErr)
			return
		}
		if config.PostCallback != nil {
			if err := config.PostCallback(ctx, req, containerFileResponse); err != nil {
				g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(err, "failed to execute post-request callback"))
				return
			}
		}
		bifrostExtraFields = containerFileResponse.ExtraFields
		if config.ContainerFileDeleteResponseConverter != nil {
			response, err = config.ContainerFileDeleteResponseConverter(bifrostCtx, containerFileResponse)
		} else {
			response = containerFileResponse
		}

	default:
		g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(nil, "Unknown container file request type"))
		return
	}

	if err != nil {
		g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(err, "failed to convert container file response"))
		return
	}

	lib.ApplyBifrostResponseHeaders(ctx, bifrostCtx, bifrostExtraFields)
	g.sendSuccess(ctx, bifrostCtx, config.ErrorConverter, response, nil)
}

// handleCachedContentRequest handles cached content API requests
// (create, list, retrieve, update, delete) for Gemini and Vertex AI.
func (g *GenericRouter) handleCachedContentRequest(ctx *fasthttp.RequestCtx, config RouteConfig, req interface{}, cachedReq *CachedContentRequest, bifrostCtx *schemas.BifrostContext) {
	var response interface{}
	var err error
	var bifrostExtraFields schemas.BifrostResponseExtraFields

	switch cachedReq.Type {
	case schemas.CachedContentCreateRequest:
		if cachedReq.CreateRequest == nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(nil, "invalid cached content create request"))
			return
		}
		bifrostResp, bifrostErr := g.client.CachedContentCreateRequest(bifrostCtx, cachedReq.CreateRequest)
		if bifrostErr != nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, bifrostErr)
			return
		}
		if config.PostCallback != nil {
			if perr := config.PostCallback(ctx, req, bifrostResp); perr != nil {
				g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(perr, "failed to execute post-request callback"))
				return
			}
		}
		bifrostExtraFields = bifrostResp.ExtraFields
		if config.CachedContentCreateResponseConverter != nil {
			response, err = config.CachedContentCreateResponseConverter(bifrostCtx, bifrostResp)
		} else {
			response = bifrostResp
		}

	case schemas.CachedContentListRequest:
		if cachedReq.ListRequest == nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(nil, "invalid cached content list request"))
			return
		}
		bifrostResp, bifrostErr := g.client.CachedContentListRequest(bifrostCtx, cachedReq.ListRequest)
		if bifrostErr != nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, bifrostErr)
			return
		}
		if config.PostCallback != nil {
			if perr := config.PostCallback(ctx, req, bifrostResp); perr != nil {
				g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(perr, "failed to execute post-request callback"))
				return
			}
		}
		bifrostExtraFields = bifrostResp.ExtraFields
		if config.CachedContentListResponseConverter != nil {
			response, err = config.CachedContentListResponseConverter(bifrostCtx, bifrostResp)
		} else {
			response = bifrostResp
		}

	case schemas.CachedContentRetrieveRequest:
		if cachedReq.RetrieveRequest == nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(nil, "invalid cached content retrieve request"))
			return
		}
		bifrostResp, bifrostErr := g.client.CachedContentRetrieveRequest(bifrostCtx, cachedReq.RetrieveRequest)
		if bifrostErr != nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, bifrostErr)
			return
		}
		if config.PostCallback != nil {
			if perr := config.PostCallback(ctx, req, bifrostResp); perr != nil {
				g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(perr, "failed to execute post-request callback"))
				return
			}
		}
		bifrostExtraFields = bifrostResp.ExtraFields
		if config.CachedContentRetrieveResponseConverter != nil {
			response, err = config.CachedContentRetrieveResponseConverter(bifrostCtx, bifrostResp)
		} else {
			response = bifrostResp
		}

	case schemas.CachedContentUpdateRequest:
		if cachedReq.UpdateRequest == nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(nil, "invalid cached content update request"))
			return
		}
		bifrostResp, bifrostErr := g.client.CachedContentUpdateRequest(bifrostCtx, cachedReq.UpdateRequest)
		if bifrostErr != nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, bifrostErr)
			return
		}
		if config.PostCallback != nil {
			if perr := config.PostCallback(ctx, req, bifrostResp); perr != nil {
				g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(perr, "failed to execute post-request callback"))
				return
			}
		}
		bifrostExtraFields = bifrostResp.ExtraFields
		if config.CachedContentUpdateResponseConverter != nil {
			response, err = config.CachedContentUpdateResponseConverter(bifrostCtx, bifrostResp)
		} else {
			response = bifrostResp
		}

	case schemas.CachedContentDeleteRequest:
		if cachedReq.DeleteRequest == nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(nil, "invalid cached content delete request"))
			return
		}
		bifrostResp, bifrostErr := g.client.CachedContentDeleteRequest(bifrostCtx, cachedReq.DeleteRequest)
		if bifrostErr != nil {
			g.sendError(ctx, bifrostCtx, config.ErrorConverter, bifrostErr)
			return
		}
		if config.PostCallback != nil {
			if perr := config.PostCallback(ctx, req, bifrostResp); perr != nil {
				g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(perr, "failed to execute post-request callback"))
				return
			}
		}
		bifrostExtraFields = bifrostResp.ExtraFields
		if config.CachedContentDeleteResponseConverter != nil {
			response, err = config.CachedContentDeleteResponseConverter(bifrostCtx, bifrostResp)
		} else {
			response = bifrostResp
		}

	default:
		g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(nil, "unsupported cached content request type"))
		return
	}

	if err != nil {
		g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(err, "failed to convert cached content response"))
		return
	}

	lib.ApplyBifrostResponseHeaders(ctx, bifrostCtx, bifrostExtraFields)
	g.sendSuccess(ctx, bifrostCtx, config.ErrorConverter, response, nil)
}

// handleStreamingRequest handles streaming requests using Server-Sent Events (SSE)
func (g *GenericRouter) handleStreamingRequest(ctx *fasthttp.RequestCtx, config RouteConfig, bifrostReq *schemas.BifrostRequest, bifrostCtx *schemas.BifrostContext, cancel context.CancelFunc) {
	// Use the cancellable context from ConvertToBifrostContext
	// ctx.Done() never fires here in practice: fasthttp.RequestCtx.Done only closes when the whole server shuts down, not when an individual connection drops.
	// As a result we'll leave the provider stream running until it naturally completes, even if the client went away (write error, network drop, etc.).
	// That keeps goroutines and upstream tokens alive long after the SSE writer has exited.
	//
	// We now get a cancellable context from ConvertToBifrostContext so we can cancel the upstream stream immediately when the client disconnects.
	var stream chan *schemas.BifrostStreamChunk
	var bifrostErr *schemas.BifrostError
	var requestType schemas.RequestType

	// Handle different request types
	if bifrostReq.TextCompletionRequest != nil {
		requestType = schemas.TextCompletionStreamRequest
		stream, bifrostErr = g.client.TextCompletionStreamRequest(bifrostCtx, bifrostReq.TextCompletionRequest)
	} else if bifrostReq.ChatRequest != nil {
		requestType = schemas.ChatCompletionStreamRequest
		stream, bifrostErr = g.client.ChatCompletionStreamRequest(bifrostCtx, bifrostReq.ChatRequest)
	} else if bifrostReq.ResponsesRequest != nil {
		requestType = schemas.ResponsesStreamRequest
		stream, bifrostErr = g.client.ResponsesStreamRequest(bifrostCtx, bifrostReq.ResponsesRequest)
	} else if bifrostReq.ResponsesRetrieveRequest != nil {
		requestType = schemas.ResponsesRetrieveStreamRequest
		stream, bifrostErr = g.client.ResponsesRetrieveStreamRequest(bifrostCtx, bifrostReq.ResponsesRetrieveRequest)
	} else if bifrostReq.SpeechRequest != nil {
		requestType = schemas.SpeechStreamRequest
		stream, bifrostErr = g.client.SpeechStreamRequest(bifrostCtx, bifrostReq.SpeechRequest)
	} else if bifrostReq.TranscriptionRequest != nil {
		requestType = schemas.TranscriptionStreamRequest
		stream, bifrostErr = g.client.TranscriptionStreamRequest(bifrostCtx, bifrostReq.TranscriptionRequest)
	} else if bifrostReq.ImageGenerationRequest != nil {
		requestType = schemas.ImageGenerationStreamRequest
		stream, bifrostErr = g.client.ImageGenerationStreamRequest(bifrostCtx, bifrostReq.ImageGenerationRequest)
	} else if bifrostReq.ImageEditRequest != nil {
		requestType = schemas.ImageEditStreamRequest
		stream, bifrostErr = g.client.ImageEditStreamRequest(bifrostCtx, bifrostReq.ImageEditRequest)
	}

	// Provider error before streaming started — return proper HTTP error status
	// (SSE headers not yet committed, so we can still set status code + JSON body)
	if bifrostErr != nil {
		cancel()
		g.sendError(ctx, bifrostCtx, config.ErrorConverter, bifrostErr)
		return
	}

	// No request type matched — stream is nil. Return error without spawning
	// a drain goroutine (for-range on nil channel blocks forever).
	if stream == nil {
		cancel()
		g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(nil, "streaming is not supported for this request type"))
		return
	}

	// Forward provider response headers stored in context by streaming handlers
	if headers, ok := bifrostCtx.Value(schemas.BifrostContextKeyProviderResponseHeaders).(map[string]string); ok {
		lib.ForwardProviderResponseHeaders(ctx, headers)
	}

	// Routed-identity headers from the context snapshot — routing is final once
	// the stream channel is returned, before any chunk arrives.
	lib.ApplyBifrostStreamResponseHeaders(ctx, bifrostCtx, requestType)

	// Large payload streaming passthrough — bypass SSE event processing, pipe raw upstream
	if g.tryStreamLargeResponse(ctx, bifrostCtx, schemas.BifrostResponseExtraFields{}) {
		ctx.Response.Header.Set("Cache-Control", "no-cache")
		ctx.Response.Header.Set("Connection", "keep-alive")
		ctx.Response.Header.Set("Access-Control-Allow-Origin", "*")
		cancel()
		go func() {
			for range stream {
			}
		}()
		return
	}

	// Check if streaming is configured for this route
	if config.StreamConfig == nil {
		cancel()
		// Drain the stream channel to prevent goroutine leaks
		go func() {
			for range stream {
			}
		}()
		g.sendError(ctx, bifrostCtx, config.ErrorConverter, newBifrostError(nil, "streaming is not supported for this integration"))
		return
	}

	// SSE headers set only after successful stream setup — errors above get proper HTTP status codes
	if config.Type == RouteConfigTypeBedrock {
		ctx.SetContentType("application/vnd.amazon.eventstream")
		ctx.Response.Header.Set("x-amzn-bedrock-content-type", "application/json")
	} else if config.StreamConfig.RawAudio {
		responseFormat := ""
		if speech := bifrostReq.SpeechRequest; speech != nil && speech.Params != nil {
			responseFormat = speech.Params.ResponseFormat
		}
		ctx.SetContentType(lib.SpeechContentType(responseFormat, nil))
	} else {
		ctx.SetContentType("text/event-stream")
	}

	ctx.Response.Header.Set("Cache-Control", "no-cache")
	ctx.Response.Header.Set("Connection", "keep-alive")
	ctx.Response.Header.Set("Access-Control-Allow-Origin", "*")

	// Handle streaming using the centralized approach
	// Pass cancel function so it can be called when the writer exits (errors, completion, etc.)
	g.handleStreaming(ctx, bifrostCtx, config, requestType, stream, cancel)
}

// streamErrorEventType names the SSE event line for a mid-stream error object.
// OpenAI Responses streams type every frame, and both the OpenAI API and the
// native /v1/responses handler send a failure as "event: error", so the OpenAI
// integration's Responses routes do the same. The error's request type decides it
// (the Azure deployments route serves chat and responses on one path); an error
// with none takes the request type of the stream it ends, and only when that is
// unknown too does the route path decide. Chat and text completion streams keep
// bare data frames.
func streamErrorEventType(config RouteConfig, bifrostErr *schemas.BifrostError, streamRequestType schemas.RequestType) string {
	if config.Type != RouteConfigTypeOpenAI || bifrostErr == nil {
		return ""
	}
	requestType := bifrostErr.ExtraFields.RequestType
	if requestType == "" {
		requestType = streamRequestType
	}
	switch requestType {
	case schemas.ResponsesStreamRequest, schemas.ResponsesRetrieveStreamRequest:
		return string(schemas.ResponsesStreamResponseTypeError)
	case "":
		if strings.Contains(config.Path, "/responses") {
			return string(schemas.ResponsesStreamResponseTypeError)
		}
	}
	return ""
}

// handleStreaming processes a stream of BifrostResponse objects and sends them as Server-Sent Events (SSE).
// It handles both successful responses and errors in the streaming format.
//
// SSE FORMAT HANDLING:
//
// By default, all responses and errors are sent in the standard SSE format:
//
//	data: {"response": "content"}\n\n
//
// However, some providers (like Anthropic) require custom SSE event formats with explicit event types:
//
//	event: content_block_delta
//	data: {"type": "content_block_delta", "delta": {...}}
//
//	event: message_stop
//	data: {"type": "message_stop"}
//
// STREAMCONFIG CONVERTER BEHAVIOR:
//
// The StreamConfig.ResponseConverter and StreamConfig.ErrorConverter functions can return:
//
// 1. OBJECTS (default behavior):
//   - Return any Go struct/map/interface{}
//   - Will be JSON marshaled and wrapped as: data: {json}\n\n
//   - Example: return map[string]interface{}{"content": "hello"}
//   - Result: data: {"content":"hello"}\n\n
//
// 2. STRINGS (custom SSE format):
//   - Return a complete SSE string with custom event types and formatting
//   - Will be sent directly without any wrapping or modification
//   - Example: return "event: content_block_delta\ndata: {\"type\":\"text\"}\n\n"
//   - Result: event: content_block_delta
//     data: {"type":"text"}
//
// IMPLEMENTATION GUIDELINES:
//
// For standard providers (OpenAI, etc.): Return objects from converters
// For custom SSE providers (Anthropic, etc.): Return pre-formatted SSE strings
//
// When returning strings, ensure they:
// - Include proper event: lines (if needed)
// - Include data: lines with JSON content
// - End with \n\n for proper SSE formatting
// - Follow the provider's specific SSE event specification
//
// CONTEXT CANCELLATION:
//
// The producer goroutine owns the cancel function and calls it on every exit path: eagerly
// when a write error reveals the client has disconnected (so the upstream stream is torn down
// at once), and otherwise from its deferred cleanup once the stream has finished.
//
// Cancelling on normal completion is not optional. ConvertToBifrostContext starts a
// client-disconnect watcher per request (lib.startClientDisconnectWatcher), and that goroutine
// only stops when this context is cancelled or the client socket dies. Returning without
// cancelling leaks the watcher and the entire request-scoped BifrostContext for as long as the
// client keeps its connection open.
func (g *GenericRouter) handleStreaming(ctx *fasthttp.RequestCtx, bifrostCtx *schemas.BifrostContext, config RouteConfig, streamRequestType schemas.RequestType, streamChan chan *schemas.BifrostStreamChunk, cancel context.CancelFunc) {
	// Signal to tracing middleware that trace completion should be deferred
	// The streaming callback will complete the trace after the stream ends
	ctx.SetUserValue(schemas.BifrostContextKeyDeferTraceCompletion, true)

	// Get the trace completer function for use in the streaming callback.
	// Signature is func([]schemas.PluginLogEntry) so the callback never reads from
	// ctx.UserValue (ctx may be recycled by fasthttp by the time this fires).
	// Router path has no transport post-hook phase, so we always pass nil.
	traceCompleter, _ := ctx.UserValue(schemas.BifrostContextKeyTraceCompleter).(func([]schemas.PluginLogEntry))

	// Read here for the same reason: in headers mode every chunk drops extra_fields.
	stripExtraFields := lib.ExtraFieldsInHeaders(ctx)

	// A raw audio stream is the audio alone, so nothing else may be written into it: no SSE event, heartbeat,
	// error frame or [DONE] marker.
	rawAudio := config.StreamConfig != nil && config.StreamConfig.RawAudio

	// Get stream chunk interceptor for plugin hooks
	interceptor := g.handlerStore.GetStreamChunkInterceptor()
	var httpReq *schemas.HTTPRequest
	if interceptor != nil {
		httpReq = lib.BuildHTTPRequestFromFastHTTP(ctx)
	}

	// Use SSEStreamReader to bypass fasthttp's internal pipe (fasthttputil.PipeConns)
	// which batches multiple SSE events into single TCP segments.
	reader := lib.NewSSEStreamReader()
	ctx.Response.SetBodyStream(reader, -1)

	// Producer goroutine: processes the stream channel, formats events, sends to reader
	go func() {
		// Transport-side overhead split (streaming): (B) outbound convert+marshal CPU
		// and (A) client-socket write wait. Accumulated across the send loop below and
		// stamped on the root span before trace completion; the breakdown uses their
		// ratio to split the provider-side backpressure into its client vs Bifrost parts.
		var transportCPUNs, clientWriteNs int64

		// Create encoder for AWS Event Stream if needed
		var eventStreamEncoder *eventstream.Encoder
		if config.Type == RouteConfigTypeBedrock {
			eventStreamEncoder = eventstream.NewEncoder()
		}

		// Client-disconnect detection below is otherwise purely reactive: cancel() only
		// fires when a downstream write actually fails, which only happens when this loop
		// attempts one. A periodic no-op heartbeat forces an extra write attempt during
		// otherwise-idle gaps, closing the window where a fast/bursty upstream finishes
		// before a disconnect is ever discovered (see lib.StartSSEHeartbeat's doc).
		//
		// Bedrock uses binary AWS EventStream framing, not SSE, and has no safe no-op frame:
		// real AWS Bedrock never emits synthetic frames, and unlike botocore, other official
		// AWS SDKs (e.g. Go SDK v2) don't silently drop an unmodeled `:event-type` -- they
		// surface it to the caller as a typed union member (types.UnknownUnionMember). So
		// Bedrock streams stay on purely reactive (write-failure-based) disconnect detection.
		// An integration can opt out the same way by declaring lib.SSEHeartbeatNone (GenAI
		// does: its official Python SDK rejects any SSE comment line). Raw audio has no
		// comment syntax at all, so it never runs one.
		var heartbeatDone chan struct{}
		var heartbeatExited <-chan struct{}
		heartbeatFraming := lib.SSEHeartbeatBareCommentLine
		if config.StreamConfig != nil {
			heartbeatFraming = config.StreamConfig.HeartbeatFraming
		}
		if config.Type != RouteConfigTypeBedrock && !rawAudio && heartbeatFraming != lib.SSEHeartbeatNone {
			sendHeartbeat := func() bool {
				return reader.SendHeartbeatWithFraming(heartbeatFraming)
			}
			heartbeatDone, heartbeatExited = lib.StartSSEHeartbeat(lib.DefaultSSEHeartbeatInterval, sendHeartbeat, func() { lib.CancelOnClientDisconnect(bifrostCtx, cancel) })
		}

		defer func() {
			// Ends the client-disconnect watcher ConvertToBifrostContext started for this
			// request. The watcher's only other exits are the client socket dying or an
			// explicit cancel, and its parent (fasthttp's RequestCtx) fires Done only on
			// server shutdown, so a stream that completed normally used to leave the
			// watcher polling forever and pinning this whole BifrostContext until the
			// client's keep-alive connection closed. Registered first so it runs last,
			// leaving traceCompleter and the post-hooks below an uncancelled context.
			// cancel is idempotent, so the explicit error-path calls still stand.
			defer cancel()
			// The chunk loop below has drained by the time this runs, so every queued
			// chunk is already converted -- the one ordering a stream cleanup needs.
			// The error path has its own release in ErrorConverter; this is the normal
			// close, including a stream that ended without a terminal frame.
			if config.StreamConfig != nil && config.StreamConfig.Cleanup != nil {
				lib.RunRecovered("stream cleanup", func() { config.StreamConfig.Cleanup(bifrostCtx) })
			}
			// Must run before reader.Done(): closing eventCh while the heartbeat goroutine
			// could still be mid-send on it panics ("send on closed channel"). See
			// lib.StopSSEHeartbeat's doc for the full ordering rationale.
			if heartbeatDone != nil {
				lib.StopSSEHeartbeat(reader, heartbeatDone, heartbeatExited)
			}
			schemas.ReleaseHTTPRequest(httpReq)
			reader.Done()
			// Split the provider-side backpressure into (A) client-write vs (B) transport
			// CPU using what the send loop just measured. Before traceCompleter so the
			// attributes are on the root span when the trace exports.
			bifrostCtx.StampStreamTransport(time.Duration(transportCPUNs), time.Duration(clientWriteNs))
			// Complete the trace after streaming finishes
			// This ensures all spans (including llm.call) are properly ended before the trace is sent to OTEL
			if traceCompleter != nil {
				lib.RunRecovered("stream trace completer", func() { traceCompleter(nil) })
			}
		}()
		// Registered after the teardown above so it runs first: a panic while converting a
		// chunk is logged, an error frame in the route's format goes to the client, upstream
		// is cancelled and drained, then the teardown closes the stream. sendPanicError is
		// assigned once sendConvertedStreamError exists below.
		var sendPanicError func()
		defer lib.RecoverStreamProducer(cancel, streamChan, func() {
			if sendPanicError != nil {
				sendPanicError()
			}
		})

		// sendConvertedStreamError converts a sanitized BifrostError through the
		// integration's error converter and emits it in the route's native SSE
		// format. Callers decide how to terminate the stream afterwards, with
		// one carve-out: on Bedrock event-stream write failures (client
		// disconnect) it calls cancel() itself, preserving the pre-existing
		// upstream-error behavior. cancel() is idempotent, so callers may
		// still cancel unconditionally.
		sendConvertedStreamError := func(bifrostErr *schemas.BifrostError) {
			if rawAudio {
				// A frame after audio already sent would be played as sound, so the stream just ends.
				g.logger.Warn("speech stream ended with an error after its audio started: %s", bifrostErr.GetErrorString())
				return
			}
			var errorResponse interface{}

			// Use stream error converter if available, otherwise fallback to regular error converter
			if config.StreamConfig != nil && config.StreamConfig.ErrorConverter != nil {
				errorResponse = config.StreamConfig.ErrorConverter(bifrostCtx, bifrostErr)
			} else if config.ErrorConverter != nil {
				errorResponse = config.ErrorConverter(bifrostCtx, bifrostErr)
			} else {
				// Default error response
				errorResponse = map[string]interface{}{
					"error": map[string]interface{}{
						"type":    "internal_error",
						"message": "An error occurred while processing your request",
					},
				}
			}

			// Check if the error converter returned a raw SSE string or JSON object
			if sseErrorString, ok := errorResponse.(string); ok {
				// CUSTOM SSE FORMAT: The converter returned a complete SSE string
				// This is used by providers like Anthropic that need custom event types
				reader.Send([]byte(sseErrorString))
			} else if config.Type == RouteConfigTypeBedrock && eventStreamEncoder != nil {
				if bedrockException, ok := toBedrockEventStreamException(errorResponse); ok {
					if !sendBedrockEventStreamException(reader, eventStreamEncoder, bedrockException, g.logger) {
						cancel()
					}
					return
				}
				if bedrockEvent, ok := errorResponse.(*bedrock.BedrockStreamEvent); ok {
					if !sendBedrockEventStream(reader, eventStreamEncoder, bedrockEvent, g.logger) {
						cancel()
					}
					return
				}
				if !sendBedrockEventStreamException(reader, eventStreamEncoder, newBedrockEventStreamException("", ""), g.logger) {
					cancel()
				}
			} else {
				// STANDARD SSE FORMAT: The converter returned an object
				errorJSON, err := sonic.Marshal(errorResponse)
				if err != nil {
					// Fallback to basic error if marshaling fails
					basicError := map[string]interface{}{
						"error": map[string]interface{}{
							"type":    "internal_error",
							"message": "An error occurred while processing your request",
						},
					}
					if errorJSON, err = sonic.Marshal(basicError); err != nil {
						cancel()
						return
					}
				}

				if stripExtraFields {
					errorJSON = lib.StripExtraFields(errorJSON)
				}
				// Send error as SSE data, typed for routes whose frames carry an event line
				reader.SendEvent(streamErrorEventType(config, bifrostErr, streamRequestType), errorJSON)
			}
		}

		sendPanicError = func() { sendConvertedStreamError(lib.StreamProducerPanicError()) }

		shouldSendDoneMarker := true
		if rawAudio || config.Type == RouteConfigTypeAnthropic || strings.Contains(config.Path, "/responses") || strings.Contains(config.Path, "/images/generations") {
			shouldSendDoneMarker = false
		}

		// Drain before trace completion and the deferred review cleanup, which
		// cancels the context. A kept generation still needs to report final usage.
		drainDisconnected := func() {
			lib.CancelOnClientDisconnect(bifrostCtx, cancel)
			for range streamChan {
			}
		}

		// Process streaming responses
		var reviewStream *safeguardStream
		reviewChecked := false
		// Keep draining the provider while reviews run, including when the generation
		// and classifier share a single worker. Only the final verdict waits.
		chunks := streamChan
		var completed <-chan reviewResults
		for chunks != nil || completed != nil {
			var chunk *schemas.BifrostStreamChunk
			if reviewStream == nil {
				var ok bool
				chunk, ok = <-chunks
				if !ok {
					break
				}
			} else {
				select {
				case <-bifrostCtx.Done():
					return
				case <-reader.Closed():
					drainDisconnected()
					return
				case verdicts := <-completed:
					if err := reviewStream.settled(verdicts); err != nil {
						if errors.Is(err, context.Canceled) {
							drainDisconnected()
						} else {
							cancel()
						}
						return
					}
					completed = reviewStream.complete
					continue
				case item, ok := <-chunks:
					if !ok {
						chunks = nil
						if !reviewStream.completeAtEOF() {
							sendConvertedStreamError(newBifrostError(nil, "incomplete safeguard stream"))
							cancel()
							return
						}
						continue
					}
					chunk = item
				}
			}
			if chunk == nil {
				continue
			}

			// Note: We no longer check ctx.Done() here because fasthttp.RequestCtx.Done()
			// only closes when the whole server shuts down, not when an individual client disconnects.
			// Client disconnects are detected via write errors on reader.Send(), which returns false.

			// Handle errors
			if chunk.BifrostError != nil {
				bifrostErr := lib.SanitizeBifrostErrorForClient(chunk.BifrostError)
				if bifrostErr == nil {
					bifrostErr = newBifrostErrorWithCode(nil, lib.ClientSafeInternalErrorMessage, fasthttp.StatusInternalServerError)
				}

				sendConvertedStreamError(bifrostErr)

				return // End stream on error, Bifrost handles cleanup internally
			} else {
				// Allow plugins to modify/filter the chunk via StreamChunkInterceptor
				if interceptor != nil {
					var err error
					chunk, err = interceptor.InterceptChunk(bifrostCtx, httpReq, chunk)
					if err != nil {
						if chunk == nil {
							// A StreamInterceptionError carries a structured client error —
							// emit it through the integration's error converter, the same
							// as upstream provider errors.
							var structuredErr *schemas.StreamInterceptionError
							if errors.As(err, &structuredErr) && structuredErr != nil && structuredErr.BifrostError != nil {
								bifrostErr := lib.SanitizeBifrostErrorForClient(structuredErr.BifrostError)
								if bifrostErr == nil {
									bifrostErr = newBifrostErrorWithCode(nil, lib.ClientSafeInternalErrorMessage, fasthttp.StatusInternalServerError)
								}
								sendConvertedStreamError(bifrostErr)
							} else {
								errorJSON, marshalErr := sonic.Marshal(map[string]string{"error": err.Error()})
								if marshalErr != nil {
									cancel()
									for range streamChan {
									}
									return
								}
								// Return error event and stop streaming; raw audio has no event to carry it
								if !rawAudio {
									reader.SendError(errorJSON)
								}
							}
							cancel()
							for range streamChan {
							}
							return
						}
						// Else add warn log and continue
						g.logger.Warn("%v", err)
					}
					if chunk == nil {
						// Skip chunk if plugin wants to skip it
						continue
					}
				}
				// Handle successful responses
				// Convert response to integration-specific streaming format
				var eventType string
				var convertedResponse interface{}
				var err error
				converterMissing := false

				cpuStart := time.Now()
				switch {
				case chunk.BifrostTextCompletionResponse != nil:
					if config.StreamConfig.TextStreamResponseConverter == nil {
						converterMissing = true
						err = fmt.Errorf("text stream response converter is not configured")
					} else {
						eventType, convertedResponse, err = config.StreamConfig.TextStreamResponseConverter(bifrostCtx, chunk.BifrostTextCompletionResponse)
					}
				case chunk.BifrostChatResponse != nil:
					if config.StreamConfig.ChatStreamResponseConverter == nil {
						converterMissing = true
						err = fmt.Errorf("chat stream response converter is not configured")
					} else {
						eventType, convertedResponse, err = config.StreamConfig.ChatStreamResponseConverter(bifrostCtx, chunk.BifrostChatResponse)
					}
				case chunk.BifrostResponsesStreamResponse != nil:
					if config.StreamConfig.ResponsesStreamResponseConverter == nil {
						converterMissing = true
						err = fmt.Errorf("responses stream response converter is not configured")
					} else {
						eventType, convertedResponse, err = config.StreamConfig.ResponsesStreamResponseConverter(bifrostCtx, chunk.BifrostResponsesStreamResponse)
					}
				case chunk.BifrostSpeechStreamResponse != nil:
					if config.StreamConfig.SpeechStreamResponseConverter == nil {
						converterMissing = true
						err = fmt.Errorf("speech stream response converter is not configured")
					} else {
						eventType, convertedResponse, err = config.StreamConfig.SpeechStreamResponseConverter(bifrostCtx, chunk.BifrostSpeechStreamResponse)
					}
				case chunk.BifrostTranscriptionStreamResponse != nil:
					if config.StreamConfig.TranscriptionStreamResponseConverter == nil {
						converterMissing = true
						err = fmt.Errorf("transcription stream response converter is not configured")
					} else {
						eventType, convertedResponse, err = config.StreamConfig.TranscriptionStreamResponseConverter(bifrostCtx, chunk.BifrostTranscriptionStreamResponse)
					}
				case chunk.BifrostImageGenerationStreamResponse != nil:
					if config.StreamConfig.ImageGenerationStreamResponseConverter == nil {
						converterMissing = true
						err = fmt.Errorf("image generation stream response converter is not configured")
					} else {
						eventType, convertedResponse, err = config.StreamConfig.ImageGenerationStreamResponseConverter(bifrostCtx, chunk.BifrostImageGenerationStreamResponse)
					}
				default:
					requestType := safeGetRequestType(chunk)
					convertedResponse, err = nil, fmt.Errorf("no response converter found for request type: %s", requestType)
				}
				transportCPUNs += time.Since(cpuStart).Nanoseconds()

				if convertedResponse == nil && err == nil {
					// Skip streaming chunk if no response is available and no error is returned
					continue
				}

				if err != nil {
					g.logger.Warn("Failed to convert streaming response: %v", err)
					if converterMissing {
						sendConvertedStreamError(newBifrostErrorWithCode(nil, lib.ClientSafeInternalErrorMessage, fasthttp.StatusInternalServerError))
						cancel()
						for range streamChan {
						}
						return
					}
					// Log ordinary conversion errors and continue processing subsequent chunks.
					continue
				}

				if !reviewChecked && config.review != nil && chunk.BifrostResponsesStreamResponse != nil {
					reviewChecked = true
					if config.review.activate(bifrostCtx, chunk.BifrostResponsesStreamResponse.ExtraFields) {
						reviewStream = newSafeguardStream(config.review, bifrostCtx, reader.SendEvent)
						defer reviewStream.close(cancel, streamChan)
					}
				}
				if reviewStream != nil {
					if err := reviewStream.converted(eventType, convertedResponse, stripExtraFields); err != nil {
						if errors.Is(err, context.Canceled) {
							drainDisconnected()
							return
						}
						sendConvertedStreamError(newBifrostError(err, "safeguard stream failed"))
						cancel()
						return
					}
					completed = reviewStream.complete
					continue
				}

				// Handle Bedrock Event Stream format
				if config.Type == RouteConfigTypeBedrock && eventStreamEncoder != nil {
					// We need to cast to BedrockStreamEvent to determine event type and structure
					if bedrockEvent, ok := convertedResponse.(*bedrock.BedrockStreamEvent); ok {
						if !sendBedrockEventStream(reader, eventStreamEncoder, bedrockEvent, g.logger) {
							select {
							case <-reader.Closed():
								drainDisconnected()
							default:
								cancel() // encoder failure
							}
							return
						}
					}
					// Continue to next chunk (we handled sending internally)
					continue
				}

				// Build and send SSE event. Time the whole build+send: for the common
				// pre-formatted-SSE path (Anthropic) the buf build is trivial and this is
				// essentially the reader.Send socket-write wait; integrations that marshal
				// here fold a small marshal CPU into this figure, which is acceptable for
				// the A/B ratio the breakdown derives from it.
				writeStart := time.Now()
				var buf []byte
				var sent bool
				if audio, ok := convertedResponse.([]byte); ok && rawAudio {
					// Bytes are the audio itself, as on the unary path: written as they are, not as an SSE event.
					sent = reader.Send(audio)
				} else if sseString, ok := convertedResponse.(string); ok {
					if strings.HasPrefix(sseString, "data: ") || strings.HasPrefix(sseString, "event: ") {
						// Pre-formatted SSE string (e.g. Anthropic custom event types)
						if eventType != "" {
							// Prepend event type line to pre-formatted data
							buf = make([]byte, 0, 7+len(eventType)+1+len(sseString))
							buf = append(buf, "event: "...)
							buf = append(buf, eventType...)
							buf = append(buf, '\n')
							buf = append(buf, sseString...)
							sent = reader.Send(buf)
						} else {
							sent = reader.Send([]byte(sseString))
						}
					} else {
						sent = reader.SendEvent(eventType, []byte(sseString))
					}
				} else {
					responseJSON, err := sonic.Marshal(convertedResponse)
					if err != nil {
						g.logger.Warn("Failed to marshal streaming response: %v", err)
						continue
					}
					if stripExtraFields {
						responseJSON = lib.StripExtraFields(responseJSON)
					}
					sent = reader.SendEvent(eventType, responseJSON)
				}

				if !sent {
					drainDisconnected()
					return
				}
				clientWriteNs += time.Since(writeStart).Nanoseconds()
			}
		}

		// Only send the [DONE] marker for plain SSE APIs that expect it.
		// Do NOT send [DONE] for the following cases:
		//   - OpenAI "responses" API and Anthropic messages API: they signal completion by simply closing the stream, not sending [DONE].
		//   - Bedrock: uses AWS Event Stream format rather than SSE with [DONE].
		// Bifrost handles any additional cleanup internally on normal stream completion.
		if shouldSendDoneMarker && config.Type != RouteConfigTypeGenAI && config.Type != RouteConfigTypeBedrock {
			if !reader.SendDone() {
				g.logger.Warn("Failed to write SSE done marker: client disconnected")
				cancel()
				return
			}
		}
	}()
}

type bedrockEventStreamException struct {
	exceptionType string
	payload       []byte
}

func toBedrockEventStreamException(errorResponse interface{}) (*bedrockEventStreamException, bool) {
	switch response := errorResponse.(type) {
	case *bedrockEventStreamException:
		return response, true
	case *bedrock.BedrockError:
		return newBedrockEventStreamException(response.Type, response.Message), true
	default:
		return nil, false
	}
}

func newBedrockEventStreamException(exceptionType, message string) *bedrockEventStreamException {
	if message == "" {
		message = "An error occurred while processing your request"
	}
	if exceptionType == "" {
		exceptionType = "InternalServerException"
	}

	payloadJSON, err := sonic.Marshal(map[string]string{
		"__type":  exceptionType,
		"message": message,
	})
	if err != nil {
		payloadJSON = []byte(fmt.Sprintf(`{"__type":%q,"message":"An error occurred while processing your request"}`, exceptionType))
	}

	return &bedrockEventStreamException{
		exceptionType: exceptionType,
		payload:       payloadJSON,
	}
}

func sendBedrockEventStream(reader *lib.SSEStreamReader, encoder *eventstream.Encoder, bedrockEvent *bedrock.BedrockStreamEvent, logger schemas.Logger) bool {
	// Convert to sequence of specific Bedrock events
	events := bedrockEvent.ToEncodedEvents()

	// Send all collected events
	for _, evt := range events {
		jsonData, err := sonic.Marshal(evt.Payload)
		if err != nil {
			logger.Warn("Failed to marshal bedrock payload: %v", err)
			continue
		}

		headers := eventstream.Headers{
			{
				Name:  ":content-type",
				Value: eventstream.StringValue("application/json"),
			},
			{
				Name:  ":event-type",
				Value: eventstream.StringValue(evt.EventType),
			},
			{
				Name:  ":message-type",
				Value: eventstream.StringValue("event"),
			},
		}

		message := eventstream.Message{
			Headers: headers,
			Payload: jsonData,
		}

		var msgBuf bytes.Buffer
		if err := encoder.Encode(&msgBuf, message); err != nil {
			logger.Warn("[Bedrock Stream] Failed to encode message: %v", err)
			return false
		}

		if !reader.Send(msgBuf.Bytes()) {
			logger.Warn("[Bedrock Stream] Client disconnected")
			return false
		}
	}

	return true
}

func sendBedrockEventStreamException(reader *lib.SSEStreamReader, encoder *eventstream.Encoder, exception *bedrockEventStreamException, logger schemas.Logger) bool {
	headers := eventstream.Headers{
		{
			Name:  ":content-type",
			Value: eventstream.StringValue("application/json"),
		},
		{
			Name:  ":exception-type",
			Value: eventstream.StringValue(exception.exceptionType),
		},
		{
			Name:  ":message-type",
			Value: eventstream.StringValue("exception"),
		},
	}

	message := eventstream.Message{
		Headers: headers,
		Payload: exception.payload,
	}

	var msgBuf bytes.Buffer
	if err := encoder.Encode(&msgBuf, message); err != nil {
		logger.Warn("[Bedrock Stream] Failed to encode exception: %v", err)
		return false
	}

	if !reader.Send(msgBuf.Bytes()) {
		logger.Warn("[Bedrock Stream] Client disconnected")
		return false
	}

	return true
}

// extractPassthroughModel extracts the model from the passthrough request path and/or body.
// Path patterns: models/{model}, models/{model}:suffix (GenAI), .../models/{model} (Vertex), tunedModels/{model}.
// Body is pre-parsed by parsePassthroughBody to avoid redundant unmarshaling.
func extractPassthroughModel(path string, bodyModel string) string {
	if model := extractModelFromPath(path); model != "" {
		return model
	}
	return normalizeResourceModel(bodyModel)
}

// normalizeResourceModel reduces a GenAI/Vertex model resource name
// ("models/gemini-2.5-flash", "projects/{p}/locations/{l}/publishers/google/models/gemini-2.5-flash")
// to its bare model id, which is what governance allowlists and key selection match on.
// Slash-bearing ids that are not resource names (e.g. "openai/gpt-4o") pass through unchanged.
func normalizeResourceModel(model string) string {
	switch {
	case strings.HasPrefix(model, "models/"), strings.HasPrefix(model, "tunedModels/"),
		strings.HasPrefix(model, "projects/"), strings.HasPrefix(model, "publishers/"):
		if extracted := extractModelFromPath(model); extracted != "" {
			return extracted
		}
	}
	return model
}

func extractModelFromPath(path string) string {
	path = strings.TrimPrefix(path, "/")
	parts := strings.Split(path, "/")
	for i, p := range parts {
		// GenAI uses models/{model} and tunedModels/{model}; Azure OpenAI uses
		// deployments/{deployment}, where the deployment name is the model identifier
		// (deployment-based Azure routes usually omit "model" from the request body).
		if p == "models" || p == "tunedModels" || p == "deployments" {
			if i+1 < len(parts) {
				model := parts[i+1]
				// Strip :suffix for GenAI (e.g. :generateContent, :streamGenerateContent)
				if idx := strings.Index(model, ":"); idx > 0 {
					model = model[:idx]
				}
				return strings.TrimSpace(model)
			}
			break
		}
	}
	return ""
}

// parsePassthroughBody extracts model and streaming flag from the request body.
// Pass the raw Content-Type header value so multipart boundaries are resolved from
// the header rather than scraped from the body bytes.
//
// The body is forwarded upstream byte for byte, so the model this reports is what
// governance checks while the upstream decides for itself what it executes. The two
// must agree: a JSON body may carry the model key at most once, spelled exactly
// "model", holding a string. A body that breaks that rule is refused with an error
// rather than guessed at, because a different decoder's guess (case-folded key,
// last duplicate wins, whole decode dropped on an unrelated field) is exactly what
// would let one model be checked while another runs. Bodies with no model key are
// fine; many passthrough endpoints have none.
func parsePassthroughBody(contentType string, body []byte) (model string, isStream bool, err error) {
	if len(body) == 0 {
		return
	}
	mediaType, params, mimeErr := mime.ParseMediaType(contentType)
	if mimeErr == nil && strings.HasPrefix(mediaType, "multipart/") {
		if boundary := params["boundary"]; boundary != "" {
			model, isStream = parseMultipartPassthroughBody(body, boundary)
			return
		}
	}
	if !gjson.ValidBytes(body) {
		if mimeErr == nil && isJSONMediaType(mediaType) {
			return "", false, errors.New("passthrough request body is not valid JSON")
		}
		// Not JSON and not declared as JSON: nothing here to govern or stream on.
		return
	}
	root := gjson.ParseBytes(body)
	if root.IsArray() {
		// A task array (Runware) names a model per task. One agreed model is the request's, so key
		// selection sees it; tasks naming different models leave it empty, and governance reads the
		// models from the body instead.
		// Every task is checked, even after two have disagreed: a later task with a malformed
		// model key is refused the same way, since governance reads every model from the body.
		var taskErr error
		var disagree bool
		root.ForEach(func(_, task gjson.Result) bool {
			if !task.IsObject() {
				return true
			}
			taskModel, err := passthroughObjectModel(task)
			if err != nil {
				taskErr = err
				return false
			}
			switch {
			case taskModel == "":
			case model == "":
				model = taskModel
			case model != taskModel:
				disagree = true
			}
			return true
		})
		if taskErr != nil {
			return "", false, taskErr
		}
		if disagree {
			model = ""
		}
		return model, false, nil
	}
	if !root.IsObject() {
		return
	}
	model, err = passthroughObjectModel(root)
	if err != nil {
		return "", false, err
	}
	isStream = root.Get("stream").Type == gjson.True
	return
}

// passthroughObjectModel reads the model a JSON object names, strictly: the key spelled "model",
// once, with a string value. A missing key is no model, not an error.
func passthroughObjectModel(object gjson.Result) (string, error) {
	return passthroughObjectKey(object, "model")
}

// passthroughObjectKey reads a model-naming key from a JSON object with the same strictness as
// "model": spelled exactly, present at most once, holding a string. A missing key is not an error.
func passthroughObjectKey(object gjson.Result, name string) (string, error) {
	var keys int
	var value gjson.Result
	object.ForEach(func(key, v gjson.Result) bool {
		if strings.EqualFold(key.Str, name) {
			keys++
			if key.Str == name {
				value = v
			}
		}
		return true
	})
	switch {
	case keys > 1:
		return "", fmt.Errorf("passthrough request body must carry the %s key at most once", name)
	case keys == 1 && !value.Exists():
		return "", fmt.Errorf("passthrough request body %s key must be spelled %q", name, name)
	case keys == 1 && value.Type != gjson.String:
		return "", fmt.Errorf("passthrough request body %s must be a string", name)
	case keys == 1:
		return strings.TrimSpace(value.Str), nil
	}
	return "", nil
}

// passthroughBodyKeyModel reads the model a JSON object body names under key, for agent-style
// endpoints whose body names an agent instead of a model. A body that is not a JSON object names none.
func passthroughBodyKeyModel(body []byte, key string) (string, error) {
	if len(body) == 0 || !gjson.ValidBytes(body) {
		return "", nil
	}
	root := gjson.ParseBytes(body)
	if !root.IsObject() {
		return "", nil
	}
	return passthroughObjectKey(root, key)
}

// isJSONMediaType reports whether a parsed media type declares a JSON body.
func isJSONMediaType(mediaType string) bool {
	return mediaType == "application/json" || strings.HasSuffix(mediaType, "+json")
}

// passthroughMultipartBody returns a multipart request's parsed form and an exact-length stream
// of it. It returns nils for a request that is not multipart; the caller reads the body as bytes.
// A multipart body whose form does not parse is an error: the body is streamed and the failed parse
// has read part of it, so Body() would return only the unread rest. A form that parses but cannot
// be streamed (a boundary multipart.Writer does not accept) returns nils too: Body() then rebuilds
// the whole parsed form.
func passthroughMultipartBody(ctx *fasthttp.RequestCtx) (*multipart.Form, map[string][]string, schemas.BodySource, error) {
	boundary := ctx.Request.Header.MultipartFormBoundary()
	if len(boundary) == 0 {
		return nil, nil, nil, nil
	}
	form, types, err := lib.PassthroughMultipartForm(ctx)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("invalid multipart/form-data body: %w", err)
	}
	source, err := schemas.NewMultipartFormBodySource(form, string(boundary), types)
	if err != nil {
		return nil, nil, nil, nil
	}
	return form, types, source, nil
}

// multipartFormModelAndStream reads the model and stream fields of a parsed multipart form. The
// model field is as strict as a JSON body's model key (passthroughObjectKey): at most one, spelled
// "model", since the forwarded body carries every value and the upstream may read another one than
// routing and governance checked.
func multipartFormModelAndStream(form *multipart.Form) (model string, isStream bool, err error) {
	var values []string
	spelled := false
	for name, v := range form.Value {
		if strings.EqualFold(name, "model") {
			values = append(values, v...)
			spelled = spelled || name == "model"
		}
	}
	switch {
	case len(values) > 1:
		return "", false, errors.New("passthrough request body must carry the model field at most once")
	case len(values) == 1 && !spelled:
		return "", false, fmt.Errorf("passthrough request body model field must be spelled %q", "model")
	case len(values) == 1:
		model = strings.TrimSpace(values[0])
	}
	if v := form.Value["stream"]; len(v) > 0 {
		s := strings.TrimSpace(strings.ToLower(v[0]))
		isStream = s == "true" || s == "1"
	}
	return model, isStream, nil
}

// parseMultipartPassthroughBody scans multipart parts and extracts model and stream.
//   - Form fields (Content-Disposition name="model"/"stream"): read as plain text.
func parseMultipartPassthroughBody(body []byte, boundary string) (model string, isStream bool) {
	mr := multipart.NewReader(bytes.NewReader(body), boundary)
	for {
		part, err := mr.NextPart()
		if err != nil {
			break
		}
		// Plain form field — check by name.
		switch part.FormName() {
		case "model":
			val, _ := io.ReadAll(part)
			part.Close()
			model = strings.TrimSpace(string(val))
		case "stream":
			val, _ := io.ReadAll(part)
			part.Close()
			s := strings.TrimSpace(strings.ToLower(string(val)))
			isStream = s == "true" || s == "1"
		default:
			part.Close()
		}

		if model != "" && isStream {
			break
		}
	}
	return
}

// applyPassthroughCallerAuth forwards the caller's Authorization header upstream when
// it is an OAuth/JWT bearer token that is itself the provider credential (Claude Code
// sk-ant-oat tokens on Anthropic, ChatGPT/Codex JWTs on OpenAI). Key selection is
// skipped so a stored provider key never overrides the token: providers only inject
// their key when key.Value is non-empty, so the forwarded header survives as-is.
// Every other provider keeps strip-and-inject; Bedrock signs with SigV4 and a stray
// Authorization header would corrupt the signature.
// The token is only forwarded to a TLS upstream (RFC 6750 section 5.3): a non-https
// UpstreamURL override never receives it. An empty override means the provider's
// operator-configured BaseURL, which carries the same trust as its stored keys.
// It reports whether the caller's token was forwarded, so the call runs on the caller's credential.
func applyPassthroughCallerAuth(bifrostCtx *schemas.BifrostContext, safeHeaders map[string]string, provider schemas.ModelProvider, authHeader string, upstreamURL string) bool {
	if authHeader == "" {
		return false
	}
	if upstreamURL != "" && !strings.HasPrefix(strings.ToLower(upstreamURL), "https://") {
		return false
	}
	forward := false
	switch provider {
	case schemas.Anthropic:
		forward = isAnthropicOAuthBearer(authHeader)
	case schemas.OpenAI:
		// Only the ChatGPT backend takes a caller token, and only one ChatGPT issued; everything else keeps the stored key.
		forward = upstreamURL == chatGPTUpstreamURL && isChatGPTBearer(authHeader)
	}
	if !forward {
		return false
	}
	safeHeaders["authorization"] = authHeader
	bifrostCtx.SetValue(schemas.BifrostContextKeySkipKeySelection, true)
	return true
}

// PassthroughSafeHeaders returns the client headers a passthrough call may send upstream, lowercased,
// and the caller's Authorization value separately. Headers excluded by the passthrough policy never
// leave the gateway. Authorization is returned on its own because whether it is forwarded depends on
// the upstream (applyPassthroughCallerAuth).
func PassthroughSafeHeaders(ctx *fasthttp.RequestCtx) (map[string]string, string) {
	safeHeaders := make(map[string]string)
	var extraHeaderValues map[string][]string
	var callerAuth string
	ctx.Request.Header.All()(func(key, value []byte) bool {
		keyStr := strings.ToLower(string(key))
		switch keyStr {
		case "authorization":
			callerAuth = string(value)
		case "api-key", "x-api-key", "x-goog-api-key", "xi-api-key", "ocp-apim-subscription-key",
			"host", "connection", "transfer-encoding", "cookie", "set-cookie", "proxy-authorization", "accept-encoding":
		default:
			if strings.HasPrefix(keyStr, "x-bf-") {
				return true // drop internal gateway headers
			}
			if _, ok := safeHeaders[keyStr]; ok {
				if extraHeaderValues == nil {
					extraHeaderValues = make(map[string][]string)
				}
				extraHeaderValues[keyStr] = append(extraHeaderValues[keyStr], string(value))
				return true
			}
			safeHeaders[keyStr] = string(value)
		}
		return true
	})
	for key, values := range extraHeaderValues {
		safeHeaders[key] += ", " + strings.Join(values, ", ")
	}
	return safeHeaders, callerAuth
}

// handleUnmatchedPassthroughRoute answers a request under a restricted passthrough prefix
// that matches none of its AllowedRoutes. Nothing is forwarded. The path is compared as the router
// matched it (the raw path), so a non-canonical spelling of a listed path gets the 404, not a 405
// naming the method it was sent with. The request's own method is never advertised: it reached this
// handler, so nothing serves it on this server.
func (g *GenericRouter) handleUnmatchedPassthroughRoute(ctx *fasthttp.RequestCtx) {
	passthroughErr := func(_ *schemas.BifrostContext, err *schemas.BifrostError) interface{} {
		return err
	}
	path := string(ctx.Request.URI().PathOriginal())
	method := string(ctx.Method())
	var allow []string
	for _, routes := range [][]PassthroughRoute{g.passthroughCfg.AllowedRoutes, g.passthroughCfg.ExternalRoutes} {
		for _, route := range routes {
			routeMethod := strings.ToUpper(route.Method)
			if route.Path == path && routeMethod != method && !slices.Contains(allow, routeMethod) {
				allow = append(allow, routeMethod)
			}
		}
	}
	if len(allow) > 0 {
		ctx.Response.Header.Set(fasthttp.HeaderAllow, strings.Join(allow, ", "))
		g.sendError(ctx, nil, passthroughErr, newBifrostErrorWithCode(nil, "method "+method+" is not allowed on this passthrough route", fasthttp.StatusMethodNotAllowed))
		return
	}
	g.sendError(ctx, nil, passthroughErr, newBifrostErrorWithCode(nil, "no passthrough route matches the request path", fasthttp.StatusNotFound))
}

func (g *GenericRouter) handlePassthrough(ctx *fasthttp.RequestCtx) {
	cfg := g.passthroughCfg

	safeHeaders, callerAuth := PassthroughSafeHeaders(ctx)
	for _, h := range cfg.DropHeaders {
		delete(safeHeaders, h)
	}

	passthroughErr := func(_ *schemas.BifrostContext, err *schemas.BifrostError) interface{} {
		return err
	}

	// The remainder after the prefix is concatenated onto the provider BaseURL by the
	// provider, so it must be anchored at a segment boundary and shaped like a rooted path
	// before anything else happens. Both checks run before the Bifrost context exists so a
	// rejected request never reaches key selection or the upstream.
	path, apiVersion, ok := stripPassthroughPrefix(string(ctx.Path()), cfg.StripPrefix)
	if !ok {
		g.sendError(ctx, nil, passthroughErr, newBifrostErrorWithCode(nil, "no passthrough route matches the request path", fasthttp.StatusNotFound))
		return
	}
	if err := validatePassthroughPath(path); err != nil {
		g.sendError(ctx, nil, passthroughErr, newBifrostErrorWithCode(err, err.Error(), fasthttp.StatusBadRequest))
		return
	}

	// A multipart upload is passed on as its parsed form and a stream of it, never as bytes:
	// fasthttp parsed it while reading the request and keeps large files in temp files, and
	// Body() would rebuild the whole form in memory. Anything else is read as bytes.
	form, formTypes, bodySource, err := passthroughMultipartBody(ctx)
	if err != nil {
		g.sendError(ctx, nil, passthroughErr, newBifrostErrorWithCode(err, err.Error(), fasthttp.StatusBadRequest))
		return
	}
	var body []byte
	var bodyModel string
	var bodyStream bool
	if form != nil {
		bodyModel, bodyStream, err = multipartFormModelAndStream(form)
		if err != nil {
			g.sendError(ctx, nil, passthroughErr, newBifrostErrorWithCode(err, err.Error(), fasthttp.StatusBadRequest))
			return
		}
	} else {
		body = ctx.Request.Body()
		// Parse body once to get both model and stream flag.
		bodyModel, bodyStream, err = parsePassthroughBody(string(ctx.Request.Header.ContentType()), body)
		if err != nil {
			g.sendError(ctx, nil, passthroughErr, newBifrostErrorWithCode(err, err.Error(), fasthttp.StatusBadRequest))
			return
		}
	}
	if bodyModel != "" && cfg.NestedModelPath != nil && cfg.NestedModelPath(string(ctx.Method()), path) {
		err := fmt.Errorf("passthrough request body for %s names the model it runs inside the body, where it is not checked against a top-level model; remove the top-level model", path)
		g.sendError(ctx, nil, passthroughErr, newBifrostErrorWithCode(err, err.Error(), fasthttp.StatusBadRequest))
		return
	}
	if cfg.BodyModelKey != nil {
		if key := cfg.BodyModelKey(string(ctx.Method()), path); key != "" {
			keyModel, err := passthroughBodyKeyModel(body, key)
			if err != nil {
				g.sendError(ctx, nil, passthroughErr, newBifrostErrorWithCode(err, err.Error(), fasthttp.StatusBadRequest))
				return
			}
			if keyModel != "" || cfg.BodyModelKeyOnly {
				bodyModel = keyModel
			}
		}
	}
	var resolvedModel string
	if cfg.NoPathModel != nil && cfg.NoPathModel(string(ctx.Method()), path) {
		// A segment such as a Vertex project id may read as "models/{x}" here, so the path is not parsed.
		resolvedModel = normalizeResourceModel(bodyModel)
	} else {
		resolvedModel = extractPassthroughModel(path, bodyModel)
	}
	if cfg.PathModel != nil {
		resolvedModel = cfg.PathModel(path)
	}
	if cfg.RequireModel && resolvedModel == "" {
		err := errors.New("passthrough request body must name a model on this route")
		g.sendError(ctx, nil, passthroughErr, newBifrostErrorWithCode(err, err.Error(), fasthttp.StatusBadRequest))
		return
	}
	provider := cfg.Provider
	if cfg.ProviderDetector != nil {
		provider = cfg.ProviderDetector(ctx, bodyModel)
	}
	// The route's provider is the API its bodies speak: a custom provider is accepted below only when it is based on it.
	baseProvider := provider
	// Host-backed routes have a fixed upstream and route list, so only their own provider serves them.
	provider, err = getPassthroughProvider(ctx, g.handlerStore, provider, cfg.UpstreamURL == "")
	if err != nil {
		status := fasthttp.StatusBadRequest
		if errors.Is(err, errPassthroughNotEnabled) {
			status = fasthttp.StatusForbidden
		}
		g.sendError(ctx, nil, passthroughErr, newBifrostErrorWithCode(err, err.Error(), status))
		return
	}

	bifrostCtx, cancel := lib.ConvertToBifrostContext(ctx, g.handlerStore)
	dropPassthroughExtraHeaders(bifrostCtx, cfg.DropHeaders)
	callerPays := applyPassthroughCallerAuth(bifrostCtx, safeHeaders, provider, callerAuth, cfg.UpstreamURL)
	// Only a call that runs on the caller's own credential can be left out of limits: without one the
	// gateway's stored key serves it, and that spend is the gateway's.
	if callerPays && cfg.UsageNotCharged != nil && cfg.UsageNotCharged(g.handlerStore) {
		markUsageNotCharged(bifrostCtx)
	}
	if cfg.ModelFreePath != nil && cfg.ModelFreePath(string(ctx.Method()), path) {
		bifrostCtx.SetValue(schemas.BifrostContextKeySkipModelCheck, true)
	}
	if cfg.ModelList != nil {
		if filter := cfg.ModelList(string(ctx.Method()), path); filter != nil {
			bifrostCtx.SetValue(schemas.BifrostContextKeyPassthroughModelListFilter, filter)
			// A 304 would leave the client on a list filtered under an older access.
			delete(safeHeaders, "if-none-match")
		}
	}
	isStreaming := cfg.streams(string(ctx.Method()), path, bodyStream || passthroughQueryStreams(string(ctx.Method()), string(ctx.URI().QueryString())))

	passthroughReq := &schemas.BifrostPassthroughRequest{
		Method:       string(ctx.Method()),
		Path:         path,
		APIVersion:   apiVersion,
		RawQuery:     passthroughSafeQuery(baseProvider, string(ctx.URI().QueryString())),
		UpstreamURL:  cfg.UpstreamURL,
		Body:         body,
		BodySource:   bodySource,
		Form:         form,
		FormTypes:    formTypes,
		SafeHeaders:  safeHeaders,
		Provider:     provider,
		BaseProvider: baseProvider,
		Model:        resolvedModel,
	}
	registerPassthroughTextRewriters(bifrostCtx, passthroughparse.Classify(baseProvider, resolvedModel, passthroughReq.Method, path))

	if isStreaming {
		g.handlePassthroughStream(ctx, bifrostCtx, cancel, provider, passthroughReq)
	} else {
		g.handlePassthroughNonStream(ctx, bifrostCtx, cancel, provider, passthroughReq)
	}
}

// dropPassthroughExtraHeaders removes drop from the extra headers the request asked Bifrost to
// forward (x-bf-eh-* or the direct-header allowlist). The provider sets those on the upstream
// request on top of the copied client headers, so a header a router withholds must leave both.
// The map is replaced, not edited, and left alone when it holds none of drop.
func dropPassthroughExtraHeaders(bifrostCtx *schemas.BifrostContext, drop []string) {
	if len(drop) == 0 {
		return
	}
	extra, ok := bifrostCtx.Value(schemas.BifrostContextKeyExtraHeaders).(map[string][]string)
	if !ok || len(extra) == 0 {
		return
	}
	dropped := func(name string) bool {
		return slices.ContainsFunc(drop, func(d string) bool { return strings.EqualFold(d, name) })
	}
	found := false
	for name := range extra {
		if dropped(name) {
			found = true
			break
		}
	}
	if !found {
		return
	}
	kept := make(map[string][]string, len(extra))
	for name, values := range extra {
		if !dropped(name) {
			kept[name] = values
		}
	}
	bifrostCtx.SetValue(schemas.BifrostContextKeyExtraHeaders, kept)
}

func (g *GenericRouter) handlePassthroughNonStream(
	ctx *fasthttp.RequestCtx,
	bifrostCtx *schemas.BifrostContext,
	cancel context.CancelFunc,
	provider schemas.ModelProvider,
	req *schemas.BifrostPassthroughRequest,
) {
	defer cancel()

	resp, bifrostErr := g.client.Passthrough(bifrostCtx, provider, req)
	if bifrostErr != nil {
		g.sendError(ctx, bifrostCtx, func(_ *schemas.BifrostContext, err *schemas.BifrostError) interface{} {
			return err
		}, bifrostErr)
		return
	}

	ctx.SetStatusCode(resp.StatusCode)
	for k, v := range resp.Headers {
		if lib.IsGatewayOwnedResponseHeader(k) {
			continue
		}
		switch strings.ToLower(k) {
		case "connection", "transfer-encoding", "set-cookie", "proxy-authenticate", "www-authenticate":
			// drop
		default:
			ctx.Response.Header.Set(k, v)
		}
	}
	// Passthrough forwards provider bytes 1:1, so extra_fields can't ride the body —
	identityFields := resp.ExtraFields
	identityFields.ProviderResponseHeaders = nil
	lib.ApplyBifrostResponseHeaders(ctx, bifrostCtx, identityFields)
	ctx.Response.SetBody(resp.Body)
}

// passthroughHeartbeatEligible reports whether a passthrough stream is safe for the
// SSE-comment heartbeat. handlePassthroughStream proxies raw upstream bytes 1:1, and
// content-type isn't always SSE -- e.g. Vertex/Gemini's non-alt=sse mode returns an
// incrementally-delivered JSON array with Content-Type: application/json. The media type is
// compared exactly (case-insensitively, ignoring parameters like "; charset=utf-8") so
// lookalikes such as "text/event-stream+json" or "text/event-streaming" aren't treated as
// SSE. Gemini and Vertex are excluded even for real SSE: their official Python SDK
// (google-genai, also used by LangChain) json.loads any non-"data:" line and aborts the
// stream on a comment, see lib.SSEHeartbeatNone.
func passthroughHeartbeatEligible(provider schemas.ModelProvider, contentType string) bool {
	if provider == schemas.Gemini || provider == schemas.Vertex {
		return false
	}
	mediaType, _, _ := strings.Cut(contentType, ";")
	return strings.EqualFold(strings.TrimSpace(mediaType), "text/event-stream")
}

// passthroughEndsWithResponsesFailed reports whether a passthrough stream speaks OpenAI's Responses
// SSE protocol, where a stream that fails ends with a response.failed event. Every other stream is
// raw bytes in a protocol the relay does not own, so it keeps ending without a frame of ours.
func passthroughEndsWithResponsesFailed(ctx *schemas.BifrostContext, provider schemas.ModelProvider, path, contentType string) bool {
	switch schemas.ResolveBaseProvider(ctx, provider) {
	case schemas.OpenAI, schemas.Azure:
	default:
		return false
	}
	mediaType, _, _ := strings.Cut(contentType, ";")
	if !strings.EqualFold(strings.TrimSpace(mediaType), "text/event-stream") {
		return false
	}
	return strings.HasSuffix(strings.TrimRight(path, "/"), "/responses")
}

// passthroughResponsesFailedFrame renders a mid-stream failure as the response.failed event OpenAI
// ends a failed Responses stream with (developers.openai.com/api/reference/resources/responses/streaming-events),
// with the error under response.error where clients read it. responseID is the id the upstream's
// response.created carried, omitted when none was seen, and seq continues the upstream sequence.
func passthroughResponsesFailedFrame(bifrostErr *schemas.BifrostError, responseID string, seq int) []byte {
	code, message := "server_error", "upstream stream failed"
	if bifrostErr == nil {
		message = "upstream closed the stream before response.completed"
	}
	// A gateway-side failure ("Error reading stream: read tcp 10.0.0.5:...") stays in the
	// server log; only an upstream's own error text reaches the client.
	if bifrostErr != nil && !bifrostErr.IsBifrostError {
		if sanitized := lib.SanitizeBifrostErrorForClient(bifrostErr); sanitized != nil && sanitized.Error != nil {
			if sanitized.Error.Code != nil && *sanitized.Error.Code != "" {
				code = *sanitized.Error.Code
			}
			if sanitized.Error.Message != "" {
				message = sanitized.Error.Message
			}
		}
	}
	response := map[string]any{
		"object": "response",
		"status": "failed",
		"error":  map[string]any{"code": code, "message": message},
	}
	if responseID != "" {
		response["id"] = responseID
	}
	data, err := schemas.MarshalSorted(map[string]any{
		"type":            "response.failed",
		"sequence_number": seq,
		"response":        response,
	})
	if err != nil {
		return nil
	}
	frame := make([]byte, 0, len(data)+40)
	frame = append(frame, "event: response.failed\ndata: "...)
	frame = append(frame, data...)
	return append(frame, "\n\n"...)
}

// responsesFrameRelayMaxPending bounds one unterminated frame at the per-event ceiling core's native
// SSE reader uses (sseMaxBufSize), so passthrough accepts exactly what the native path does.
const responsesFrameRelayMaxPending = 10 << 20

// responsesFrameRelay forwards a Responses SSE stream one whole frame at a time and notes whether a
// terminal event went by. SSE cannot cancel a half-sent line, so a failure frame written after one
// would be glued onto it; holding the unterminated tail costs clients nothing, since the SSE spec
// has them discard an unterminated frame at end of stream anyway.
type responsesFrameRelay struct {
	pending     []byte // bytes after the last complete frame
	sawTerminal bool   // a response.completed/incomplete/failed or error event was forwarded
	overflowed  bool   // an unterminated frame passed the cap; its tail was discarded
	responseID  string // id from the forwarded response.created, "" until one went by
	lastSeq     int    // sequence_number of the last forwarded event
	sawSeq      bool   // lastSeq was read from a forwarded event
}

// failedFrame renders the response.failed that ends this stream, naming the response the client
// already received and continuing its sequence.
func (r *responsesFrameRelay) failedFrame(bifrostErr *schemas.BifrostError) []byte {
	seq := 0
	if r.sawSeq {
		seq = r.lastSeq + 1
	}
	return passthroughResponsesFailedFrame(bifrostErr, r.responseID, seq)
}

// complete appends body and returns the complete frames now available, keeping the remainder.
func (r *responsesFrameRelay) complete(body []byte) []byte {
	// Upstreams flush whole events, so a chunk that ends on a frame boundary goes out as is.
	if len(r.pending) == 0 && lastSSEFrameEnd(body) == len(body) {
		r.observe(body)
		return body
	}
	// pending holds no blank line, so only the new bytes (plus a 3-byte overlap for a split
	// "\r\n\r\n") can complete a frame; rescanning the whole tail is quadratic on large events.
	from := max(0, len(r.pending)-3)
	r.pending = append(r.pending, body...)
	end := lastSSEFrameEnd(r.pending[from:])
	if end < 0 {
		if len(r.pending) > responsesFrameRelayMaxPending {
			r.pending, r.overflowed = nil, true
		}
		return nil
	}
	end += from
	frames := r.pending[:end]
	r.observe(frames)
	r.pending = append([]byte(nil), r.pending[end:]...)
	return frames
}

// lastSSEFrameEnd returns the offset just past the last blank line (LF or CRLF) in data, or -1.
func lastSSEFrameEnd(data []byte) int {
	lf := bytes.LastIndex(data, []byte("\n\n"))
	crlf := bytes.LastIndex(data, []byte("\r\n\r\n"))
	switch {
	case crlf >= 0 && crlf+4 > lf+2:
		return crlf + 4
	case lf >= 0:
		return lf + 2
	}
	return -1
}

// observe records what the client has now been sent: whether a terminal event went by, the id from
// response.created, and the last sequence number. Nothing is recorded once a terminal event has
// passed, since no synthetic failure can follow it.
func (r *responsesFrameRelay) observe(frames []byte) {
	for len(frames) > 0 && !r.sawTerminal {
		line := frames
		if i := bytes.IndexByte(frames, '\n'); i >= 0 {
			line, frames = frames[:i], frames[i+1:]
		} else {
			frames = nil
		}
		payload, ok := bytes.CutPrefix(bytes.TrimRight(line, "\r"), []byte("data:"))
		if !ok {
			continue
		}
		if seq, ok := sseSequenceNumber(payload); ok {
			r.lastSeq, r.sawSeq = seq, true
		}
		if r.responseID == "" && bytes.Contains(payload, []byte("response.created")) {
			r.responseID = gjson.GetBytes(payload, "response.id").Str
		}
		// Only a payload naming a terminal type is parsed; a delta frame skips the parse.
		if !(bytes.Contains(payload, []byte("response.completed")) || bytes.Contains(payload, []byte("response.incomplete")) ||
			bytes.Contains(payload, []byte("response.failed")) || bytes.Contains(payload, []byte(`"error"`))) {
			continue
		}
		switch gjson.GetBytes(bytes.TrimSpace(payload), "type").Str {
		case "response.completed", "response.incomplete", "response.failed", "error":
			r.sawTerminal = true
		}
	}
}

// sseSequenceNumber reads the first "sequence_number" value in an event payload without parsing
// the event; every Responses streaming event carries it at the top level.
func sseSequenceNumber(payload []byte) (int, bool) {
	i := bytes.Index(payload, []byte(`"sequence_number"`))
	if i < 0 {
		return 0, false
	}
	rest := bytes.TrimLeft(payload[i+len(`"sequence_number"`):], " \t")
	rest, ok := bytes.CutPrefix(rest, []byte(":"))
	if !ok {
		return 0, false
	}
	rest = bytes.TrimLeft(rest, " \t")
	n, digits := 0, 0
	for digits < len(rest) && digits < 18 && rest[digits] >= '0' && rest[digits] <= '9' {
		n = n*10 + int(rest[digits]-'0')
		digits++
	}
	return n, digits > 0
}

func (g *GenericRouter) handlePassthroughStream(
	ctx *fasthttp.RequestCtx,
	bifrostCtx *schemas.BifrostContext,
	cancel context.CancelFunc,
	provider schemas.ModelProvider,
	req *schemas.BifrostPassthroughRequest,
) {
	// Deferred trace completion must be explicitly finalized after streaming ends.
	// Without this, observability injectors (including logging) never flush final state.
	traceCompleter, _ := ctx.UserValue(schemas.BifrostContextKeyTraceCompleter).(func([]schemas.PluginLogEntry))

	stream, bifrostErr := g.client.PassthroughStream(bifrostCtx, provider, req)
	if bifrostErr != nil {
		cancel()
		g.sendError(ctx, bifrostCtx, func(_ *schemas.BifrostContext, err *schemas.BifrostError) interface{} {
			return err
		}, bifrostErr)
		return
	}

	// Read the first chunk to extract status code and headers before streaming begins.
	firstChunk, ok := <-stream
	if !ok {
		cancel()
		g.sendError(ctx, bifrostCtx, func(_ *schemas.BifrostContext, err *schemas.BifrostError) interface{} {
			return err
		}, newBifrostError(nil, "passthrough stream ended before headers were received"))
		return
	}
	if firstChunk == nil {
		cancel()
		g.sendError(ctx, bifrostCtx, func(_ *schemas.BifrostContext, err *schemas.BifrostError) interface{} {
			return err
		}, newBifrostError(nil, "passthrough stream returned nil first chunk"))
		return
	}
	if firstChunk.BifrostError != nil {
		cancel()
		g.sendError(ctx, bifrostCtx, func(_ *schemas.BifrostContext, err *schemas.BifrostError) interface{} {
			return err
		}, firstChunk.BifrostError)
		return
	}

	passthroughResp := firstChunk.BifrostPassthroughResponse
	if passthroughResp == nil {
		cancel()
		g.sendError(ctx, bifrostCtx, func(_ *schemas.BifrostContext, err *schemas.BifrostError) interface{} {
			return err
		}, newBifrostError(nil, "passthrough stream returned empty first chunk"))
		return
	}

	// Skip post-hook body materialization — ctx.Response.Body() would buffer the entire stream.
	ctx.SetUserValue(schemas.BifrostContextKeyDeferTraceCompletion, true)

	ctx.SetStatusCode(passthroughResp.StatusCode)
	// Preserve the upstream Content-Type. Passthrough streams aren't always SSE — e.g.
	// Vertex/Gemini :streamGenerateContent without ?alt=sse returns an incrementally-delivered
	// JSON array with Content-Type: application/json. Forcing text/event-stream mislabels that
	// stream, so clients that dispatch on content-type run an SSE parser over a non-SSE body and
	// hang. Fall back to text/event-stream only when the upstream didn't provide a Content-Type.
	contentType := ""
	for k, v := range passthroughResp.Headers {
		if strings.EqualFold(k, "content-type") {
			contentType = v
			break
		}
	}
	if contentType == "" {
		contentType = "text/event-stream"
	}
	ctx.SetContentType(contentType)
	ctx.Response.Header.Set("Cache-Control", "no-cache")
	ctx.Response.Header.Set("Connection", "keep-alive")
	ctx.Response.Header.Set("X-Accel-Buffering", "no")
	for k, v := range passthroughResp.Headers {
		if lib.IsGatewayOwnedResponseHeader(k) {
			continue
		}
		switch strings.ToLower(k) {
		case "connection", "transfer-encoding", "content-length", "content-type",
			"cache-control", "x-accel-buffering",
			"set-cookie", "proxy-authenticate", "www-authenticate":
			// drop — streaming invariants are set explicitly above (Content-Type is set from the
			// upstream value before this loop); upstream must not override them here
		default:
			ctx.Response.Header.Set(k, v)
		}
	}
	// Routed identity via headers (passthrough body is provider bytes 1:1).
	identityFields := passthroughResp.ExtraFields
	identityFields.ProviderResponseHeaders = nil
	lib.ApplyBifrostResponseHeaders(ctx, bifrostCtx, identityFields)

	// Use SSEStreamReader to bypass fasthttp's internal pipe batching
	reader := lib.NewSSEStreamReader()
	ctx.Response.SetBodyStream(reader, -1)

	// This path proxies raw upstream bytes 1:1, and content-type isn't always SSE (see the
	// resolution above) -- e.g. Vertex/Gemini's non-alt=sse mode returns an incrementally
	// delivered JSON array. Injecting an SSE comment or any other bytes into a non-SSE stream
	// whose framing we don't control would corrupt it: unlike an SSE comment line or an
	// unrecognized Bedrock EventStream event-type, there is no protocol guarantee that extra
	// bytes here are safely ignorable. So the heartbeat only runs when the resolved
	// content-type is actually SSE.
	endsWithResponsesFailed := passthroughEndsWithResponsesFailed(bifrostCtx, provider, req.Path, contentType)
	var heartbeatDone chan struct{}
	var heartbeatExited <-chan struct{}
	if passthroughHeartbeatEligible(provider, contentType) {
		heartbeatDone, heartbeatExited = lib.StartSSEHeartbeat(lib.DefaultSSEHeartbeatInterval, reader.SendHeartbeat, cancel)
	}

	go func() {
		defer func() {
			if heartbeatDone != nil {
				// Must run before reader.Done(): closing eventCh while the heartbeat
				// goroutine could still be mid-send on it panics ("send on closed channel").
				lib.StopSSEHeartbeat(reader, heartbeatDone, heartbeatExited)
			}
			if traceCompleter != nil {
				lib.RunRecovered("passthrough stream trace completer", func() { traceCompleter(nil) })
			}
			reader.Done()
			cancel()
		}()

		var frames *responsesFrameRelay
		if endsWithResponsesFailed {
			frames = &responsesFrameRelay{}
		}
		// Runs before the teardown above. Raw passthrough bytes are not always SSE, so a
		// terminal frame is written only on a Responses relay that has not ended yet.
		defer lib.RecoverStreamProducer(cancel, stream, func() {
			if frames != nil && !frames.sawTerminal {
				if frame := frames.failedFrame(lib.StreamProducerPanicError()); frame != nil {
					reader.Send(frame)
				}
			}
		})
		send := func(body []byte) bool {
			if frames != nil {
				body = frames.complete(body)
			}
			return len(body) == 0 || reader.Send(body)
		}

		// Write the first chunk's data.
		if len(passthroughResp.Body) > 0 {
			if !send(passthroughResp.Body) {
				cancel()
				return
			}
		}

		var streamErr *schemas.BifrostError
		for chunk := range stream {
			if chunk == nil {
				continue
			}
			if chunk.BifrostError != nil {
				streamErr = chunk.BifrostError
				break
			}
			if chunk.BifrostPassthroughResponse != nil && len(chunk.BifrostPassthroughResponse.Body) > 0 {
				if !send(chunk.BifrostPassthroughResponse.Body) {
					cancel()
					return
				}
			}
			// An unterminated frame passed the cap: stop forwarding rather than leak a partial frame.
			if frames != nil && frames.overflowed {
				streamErr = &schemas.BifrostError{Error: &schemas.ErrorField{Code: schemas.Ptr("server_error"), Message: "upstream event exceeded the 10 MB frame limit"}}
				break
			}
		}

		// Headers and earlier events are already on the wire, so a Responses stream that ended,
		// by an error or by a clean close, without a terminal event can only be reported in the
		// stream. Without one the client sees a bare close and retries blind.
		if frames != nil {
			if frames.sawTerminal {
				if len(frames.pending) > 0 && !frames.overflowed {
					reader.Send(frames.pending)
				}
			} else if frame := frames.failedFrame(streamErr); frame != nil {
				reader.Send(frame)
			}
		}
	}()
}

// chatResponseForConverter is the response an integration converter gets. Several
// converters answer with the raw upstream bytes when they are present. After
// provider-injected tools ran, the response is assembled from several model turns and
// RawResponse holds only the last one, so the converter gets a copy without it. The
// original keeps the raw bytes; logging has already read them in the post-hooks.
func chatResponseForConverter(ctx *schemas.BifrostContext, resp *schemas.BifrostChatResponse) *schemas.BifrostChatResponse {
	if executed, _ := ctx.Value(schemas.BifrostContextKeyInjectedToolsExecuted).(bool); !executed || resp == nil || resp.ExtraFields.RawResponse == nil {
		return resp
	}
	assembled := *resp
	assembled.ExtraFields.RawResponse = nil
	return &assembled
}

// responsesResponseForConverter is the Responses API counterpart of chatResponseForConverter.
func responsesResponseForConverter(ctx *schemas.BifrostContext, resp *schemas.BifrostResponsesResponse) *schemas.BifrostResponsesResponse {
	if executed, _ := ctx.Value(schemas.BifrostContextKeyInjectedToolsExecuted).(bool); !executed || resp == nil || resp.ExtraFields.RawResponse == nil {
		return resp
	}
	assembled := *resp
	assembled.ExtraFields.RawResponse = nil
	return &assembled
}
