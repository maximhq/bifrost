// Package handlers provides HTTP request handlers for the Bifrost HTTP transport.
// This file contains completion request handlers for text and chat completions.
package handlers

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/bytedance/sonic"
	"github.com/fasthttp/router"
	bifrost "github.com/maximhq/bifrost/core"
	"github.com/tidwall/gjson"

	"github.com/maximhq/bifrost/core/providers/typesafe"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/valyala/fasthttp"
)

// forwardProviderHeadersFromContext extracts provider response headers from the bifrost context
// and forwards them to the HTTP response. This ensures error responses also include provider headers.
func forwardProviderHeadersFromContext(ctx *fasthttp.RequestCtx, bifrostCtx *schemas.BifrostContext) {
	if headers, ok := bifrostCtx.Value(schemas.BifrostContextKeyProviderResponseHeaders).(map[string]string); ok {
		lib.ForwardProviderResponseHeaders(ctx, headers)
	}
}

// CompletionHandler manages HTTP requests for completion operations
type CompletionHandler struct {
	modelsManager ModelsManager
	client        *bifrost.Bifrost
	config        *lib.Config
}

// NewInferenceHandler creates a new completion handler instance
func NewInferenceHandler(modelsManager ModelsManager, client *bifrost.Bifrost, config *lib.Config) *CompletionHandler {
	return &CompletionHandler{
		modelsManager: modelsManager,
		client:        client,
		config:        config,
	}
}

// resolveModelAndProvider parses the model string. An empty provider is allowed here —
// the ModelCatalogResolver built-in PreRequestHook plugin fills it in as the last routing
// layer when no other routing plugin (governance routing rules, governance VK LB, enterprise
// LB) picked one. The empty-provider validation in handleRequest/handleStreamRequest catches
// the case where catalog resolution also fails.
func resolveModelAndProvider(_ *fasthttp.RequestCtx, _ *lib.Config, model string) (schemas.ModelProvider, string, error) {
	provider, modelName := schemas.ParseModelString(model, "")
	return provider, modelName, nil
}

// prepareRequest is the generic entry point for all JSON-body prepare functions.
// It unmarshals the request body into T, resolves model+provider, parses
// fallbacks, and extracts extra params. Type-specific validation is left to
// the caller.
func prepareRequest[T baseRequest](ctx *fasthttp.RequestCtx, config *lib.Config, knownFields map[string]bool) (*T, *requestBase, error) {
	req := new(T)
	if err := sonic.Unmarshal(ctx.PostBody(), req); err != nil {
		return nil, nil, fmt.Errorf("Invalid request payload")
	}
	provider, modelName, err := resolveModelAndProvider(ctx, config, (*req).getModel())
	if err != nil {
		return nil, nil, err
	}
	fallbacks, err := parseFallbacks((*req).getFallbacks())
	if err != nil {
		return nil, nil, err
	}
	var extraParams map[string]any
	if knownFields != nil {
		ep, epErr := extractExtraParams(ctx.PostBody(), knownFields)
		if epErr != nil {
			logger.Warn("Failed to extract extra params: %v", epErr)
		} else {
			extraParams = ep
		}
	}
	return req, &requestBase{
		Provider:    provider,
		ModelName:   modelName,
		Fallbacks:   fallbacks,
		ExtraParams: extraParams,
	}, nil
}

// Known fields for CompletionRequest
var textParamsKnownFields = map[string]bool{
	"prompt":            true,
	"model":             true,
	"fallbacks":         true,
	"best_of":           true,
	"echo":              true,
	"frequency_penalty": true,
	"logit_bias":        true,
	"logprobs":          true,
	"max_tokens":        true,
	"n":                 true,
	"presence_penalty":  true,
	"seed":              true,
	"stop":              true,
	"suffix":            true,
	"temperature":       true,
	"top_p":             true,
	"user":              true,
}

// Known fields for CompletionRequest
var chatParamsKnownFields = map[string]bool{
	"model":                  true,
	"messages":               true,
	"fallbacks":              true,
	"stream":                 true,
	"frequency_penalty":      true,
	"logit_bias":             true,
	"logprobs":               true,
	"max_completion_tokens":  true,
	"metadata":               true,
	"modalities":             true,
	"parallel_tool_calls":    true,
	"presence_penalty":       true,
	"prompt_cache_key":       true,
	"prompt_cache_options":   true,
	"prompt_cache_retention": true,
	"reasoning":              true,
	"reasoning_effort":       true,
	"reasoning_max_tokens":   true,
	"response_format":        true,
	"safety_identifier":      true,
	"service_tier":           true,
	"stream_options":         true,
	"store":                  true,
	"temperature":            true,
	"tool_choice":            true,
	"tools":                  true,
	"truncation":             true,
	"user":                   true,
	"verbosity":              true,

	"include_server_side_tool_invocations": true,
}

var responsesParamsKnownFields = map[string]bool{
	"model":                  true,
	"access_programs":        true,
	"input":                  true,
	"fallbacks":              true,
	"stream":                 true,
	"background":             true,
	"conversation":           true,
	"include":                true,
	"instructions":           true,
	"max_output_tokens":      true,
	"max_tool_calls":         true,
	"metadata":               true,
	"parallel_tool_calls":    true,
	"previous_response_id":   true,
	"prompt_cache_key":       true,
	"prompt_cache_options":   true,
	"prompt_cache_retention": true,
	"reasoning":              true,
	"safety_identifier":      true,
	"service_tier":           true,
	"stream_options":         true,
	"store":                  true,
	"temperature":            true,
	"text":                   true,
	"top_logprobs":           true,
	"top_p":                  true,
	"tool_choice":            true,
	"tools":                  true,
	"truncation":             true,

	"include_server_side_tool_invocations": true,
}

var compactionParamsKnownFields = map[string]bool{
	"model":                  true,
	"input":                  true,
	"fallbacks":              true,
	"instructions":           true,
	"previous_response_id":   true,
	"prompt_cache_key":       true,
	"prompt_cache_retention": true,
	"service_tier":           true,
}

var embeddingParamsKnownFields = map[string]bool{
	"model":           true,
	"input":           true,
	"fallbacks":       true,
	"encoding_format": true,
	"dimensions":      true,
	"task_type":       true,
	"title":           true,
	"auto_truncate":   true,
}

var rerankParamsKnownFields = map[string]bool{
	"model":              true,
	"query":              true,
	"documents":          true,
	"fallbacks":          true,
	"top_n":              true,
	"max_tokens_per_doc": true,
	"priority":           true,
	"return_documents":   true,
	"next_token":         true,
}

// Known fields for SearchHandlerRequest.
var searchParamsKnownFields = map[string]bool{
	"model":           true,
	"fallbacks":       true,
	"query":           true,
	"max_results":     true,
	"include_content": true,
	// DeepSeek-native aliases for max_results and include_content. A native client
	// changing only its base URL must not have these land in ExtraParams.
	"count":            true,
	"need_content":     true,
	"include_domains":  true,
	"exclude_domains":  true,
	"published_after":  true,
	"published_before": true,
}

// Known fields for FetchHandlerRequest.
var fetchParamsKnownFields = map[string]bool{
	"model":     true,
	"fallbacks": true,
	"url":       true,
}

var decisionParamsKnownFields = map[string]bool{
	"model":             true,
	"input":             true,
	"questions":         true,
	"safety_identifier": true,
	"fallbacks":         true,
	// The deprecated map form's input. Next to "input" it is dropped, not
	// forwarded as a provider extension that could override the real state.
	"state": true,

	"prompt_cache_key":     true,
	"prompt_cache_options": true,
}

// Known fields for DecisionMapFormRequest, the deprecated /v1/decisions body.
var decisionMapFormKnownFields = map[string]bool{
	"model":     true,
	"state":     true,
	"questions": true,
	"fallbacks": true,
}

var ocrParamsKnownFields = map[string]bool{
	"model":                      true,
	"id":                         true,
	"document":                   true,
	"fallbacks":                  true,
	"include_image_base64":       true,
	"pages":                      true,
	"image_limit":                true,
	"image_min_size":             true,
	"table_format":               true,
	"extract_header":             true,
	"extract_footer":             true,
	"bbox_annotation_format":     true,
	"document_annotation_format": true,
	"document_annotation_prompt": true,
}

var speechParamsKnownFields = map[string]bool{
	"model":           true,
	"input":           true,
	"fallbacks":       true,
	"stream_format":   true,
	"voice":           true,
	"instructions":    true,
	"response_format": true,
	"speed":           true,
}

// imageGenerationParamsKnownFields contains known fields for image generation requests
// Based on ImageGenerationInput and ImageGenerationParameters structs
var imageGenerationParamsKnownFields = map[string]bool{
	"model":               true,
	"prompt":              true,
	"fallbacks":           true,
	"stream":              true,
	"n":                   true,
	"background":          true,
	"moderation":          true,
	"partial_images":      true,
	"size":                true,
	"quality":             true,
	"output_compression":  true,
	"output_format":       true,
	"style":               true,
	"response_format":     true,
	"seed":                true,
	"negative_prompt":     true,
	"num_inference_steps": true,
	"user":                true,
	"aspect_ratio":        true,
	"input_images":        true,
	"type":                true,
}

// imageEditParamsKnownFields contains known fields for image edit requests
// Based on ImageEditInput and ImageEditParameters structs
var imageEditParamsKnownFields = map[string]bool{
	"model":               true,
	"prompt":              true,
	"fallbacks":           true,
	"image":               true,
	"image[]":             true,
	"image_url":           true,
	"image_url[]":         true,
	"images":              true, // JSON body form of the above
	"mask":                true,
	"type":                true,
	"background":          true,
	"input_fidelity":      true,
	"n":                   true,
	"output_compression":  true,
	"output_format":       true,
	"partial_images":      true,
	"quality":             true,
	"response_format":     true,
	"size":                true,
	"user":                true,
	"negative_prompt":     true,
	"seed":                true,
	"num_inference_steps": true,
	"upscale_factor":      true,
	"target_megapixels":   true,
	"aspect_ratio":        true,
	"stream":              true,
}

// imageVariationParamsKnownFields contains known fields for image variation requests
// Based on ImageVariationInput and ImageVariationParameters structs
var imageVariationParamsKnownFields = map[string]bool{
	"model":           true,
	"fallbacks":       true,
	"image":           true,
	"image[]":         true,
	"n":               true,
	"response_format": true,
	"size":            true,
	"user":            true,
}

// videoGenerationParamsKnownFields contains known fields for video generation requests
// Based on VideoGenerationInput and VideoGenerationParameters structs
var videoGenerationParamsKnownFields = map[string]bool{
	"model":             true,
	"prompt":            true,
	"input_reference":   true,
	"seconds":           true,
	"size":              true,
	"negative_prompt":   true,
	"seed":              true,
	"type":              true,
	"output_format":     true,
	"upscale_factor":    true,
	"target_megapixels": true,
	"video_uri":         true,
	"audio":             true,
	"fallbacks":         true,
}

var videoRemixParamsKnownFields = map[string]bool{
	"prompt":    true,
	"fallbacks": true,
}

// videoEditParamsKnownFields contains known fields for video edit requests
// Based on VideoEditInput and VideoEditParameters structs
var videoEditParamsKnownFields = map[string]bool{
	"model":             true,
	"prompt":            true,
	"video":             true,
	"video_url":         true,
	"video_id":          true,
	"type":              true,
	"seed":              true,
	"output_format":     true,
	"upscale_factor":    true,
	"target_megapixels": true,
	"fallbacks":         true,
}

var transcriptionParamsKnownFields = map[string]bool{
	"model":           true,
	"file":            true,
	"fallbacks":       true,
	"stream":          true,
	"language":        true,
	"prompt":          true,
	"response_format": true,
	"file_format":     true,

	"timestamp_granularities[]": true,
}

var batchCreateParamsKnownFields = map[string]bool{
	"model":             true,
	"input_file_id":     true,
	"input_blob":        true,
	"output_folder":     true,
	"display_name":      true,
	"requests":          true,
	"endpoint":          true,
	"completion_window": true,
	"metadata":          true,
}

var containerCreateParamsKnownFields = map[string]bool{
	"provider":      true,
	"name":          true,
	"expires_after": true,
	"file_ids":      true,
	"memory_limit":  true,
	"metadata":      true,
}

type BifrostParams struct {
	Model        string   `json:"model"`                   // Model to use in "provider/model" format
	Fallbacks    []string `json:"fallbacks"`               // Fallback providers and models in "provider/model" format
	Stream       *bool    `json:"stream"`                  // Whether to stream the response
	StreamFormat *string  `json:"stream_format,omitempty"` // For speech
}

func (b BifrostParams) getModel() string       { return b.Model }
func (b BifrostParams) getFallbacks() []string { return b.Fallbacks }

// baseRequest is satisfied by any type that embeds BifrostParams.
type baseRequest interface {
	getModel() string
	getFallbacks() []string
}

// requestBase holds the fields common to every JSON-body prepare function
// so that each type-specific prepareXRequest only handles validation.
type requestBase struct {
	Provider    schemas.ModelProvider
	ModelName   string
	Fallbacks   []schemas.Fallback
	ExtraParams map[string]any
}

type TextRequest struct {
	Prompt *schemas.TextCompletionInput `json:"prompt"`
	BifrostParams
	*schemas.TextCompletionParameters
}

type ChatRequest struct {
	Messages []schemas.ChatMessage `json:"messages"`
	BifrostParams
	*schemas.ChatParameters
}

// UnmarshalJSON implements custom JSON unmarshalling for ChatRequest.
// This is needed because ChatParameters has a custom UnmarshalJSON method,
// which interferes with sonic's handling of the embedded BifrostParams struct.
func (cr *ChatRequest) UnmarshalJSON(data []byte) error {
	// First, unmarshal BifrostParams fields directly
	type bifrostAlias BifrostParams
	var bp bifrostAlias
	if err := sonic.Unmarshal(data, &bp); err != nil {
		return err
	}
	cr.BifrostParams = BifrostParams(bp)

	// Unmarshal messages
	var msgStruct struct {
		Messages []schemas.ChatMessage `json:"messages"`
	}
	if err := sonic.Unmarshal(data, &msgStruct); err != nil {
		return err
	}
	cr.Messages = msgStruct.Messages

	// Unmarshal ChatParameters (which has its own custom unmarshaller)
	if cr.ChatParameters == nil {
		cr.ChatParameters = &schemas.ChatParameters{}
	}
	if err := sonic.Unmarshal(data, cr.ChatParameters); err != nil {
		return err
	}

	return nil
}

// ResponsesRequestInput is a union of string and array of responses messages
type ResponsesRequestInput struct {
	ResponsesRequestInputStr   *string
	ResponsesRequestInputArray []schemas.ResponsesMessage
}

type ImageGenerationHTTPRequest struct {
	*schemas.ImageGenerationInput
	*schemas.ImageGenerationParameters
	BifrostParams
}

type ImageEditHTTPRequest struct {
	*schemas.ImageEditInput
	*schemas.ImageEditParameters
	BifrostParams
}

type ImageVariationHTTPRequest struct {
	*schemas.ImageVariationInput
	*schemas.ImageVariationParameters
	BifrostParams
}

type VideoGenerationHTTPRequest struct {
	*schemas.VideoGenerationInput
	*schemas.VideoGenerationParameters
	BifrostParams
}

// UnmarshalJSON unmarshals the responses request input
func (r *ResponsesRequestInput) UnmarshalJSON(data []byte) error {
	// Peek the first non-whitespace byte to select the decode path without a
	// failed-attempt allocation. Strings and null use the string decode path;
	// other values use the array path and preserve the original generic error.
	for _, b := range data {
		switch b {
		case ' ', '\t', '\r', '\n':
			continue
		case '"':
			var str string
			if err := sonic.Unmarshal(data, &str); err != nil {
				return fmt.Errorf("invalid responses request input")
			}
			r.ResponsesRequestInputStr = &str
			r.ResponsesRequestInputArray = nil
			return nil
		case 'n':
			// null decodes to the empty string, matching what the previous
			// try-string-first implementation produced.
			var str string
			if err := sonic.Unmarshal(data, &str); err != nil {
				return fmt.Errorf("invalid responses request input")
			}
			r.ResponsesRequestInputStr = &str
			r.ResponsesRequestInputArray = nil
			return nil
		}
		break
	}
	var array []schemas.ResponsesMessage
	if err := sonic.Unmarshal(data, &array); err != nil {
		return fmt.Errorf("invalid responses request input")
	}
	r.ResponsesRequestInputStr = nil
	r.ResponsesRequestInputArray = array
	return nil
}

// ResponsesRequest is a bifrost responses request
//
// Plain struct decoding handles all fields in one pass. Embed parameters by
// value: Sonic's optdec skips null values reached through an embedded pointer,
// which would retain earlier values when a duplicate parameter is set to null.
type ResponsesRequest struct {
	Input ResponsesRequestInput `json:"input"`
	BifrostParams
	schemas.ResponsesParameters
}

// CompactionHTTPRequest is a bifrost compaction request (subset of responses fields)
type CompactionHTTPRequest struct {
	Input                ResponsesRequestInput       `json:"input"`
	Instructions         *string                     `json:"instructions,omitempty"`
	PreviousResponseID   *string                     `json:"previous_response_id,omitempty"`
	PromptCacheKey       *string                     `json:"prompt_cache_key,omitempty"`
	PromptCacheRetention *string                     `json:"prompt_cache_retention,omitempty"`
	ServiceTier          *schemas.BifrostServiceTier `json:"service_tier,omitempty"`
	BifrostParams
}

// EmbeddingRequest is a bifrost embedding request
// EmbeddingRequestInput is a union of the input shapes /v1/embeddings accepts:
//
//	Str    → "input": "text"                              (single text shorthand)
//	Strs   → "input": ["text1", "text2"]                   (multi-text shorthand)
//	Tokens → "input": [15339, 1917]                        (single pre-tokenized input)
//	TokenB → "input": [[15339, 1917], [9906]]               (several pre-tokenized inputs)
//	Items  → "input": [[{"type":"text",...}], ...]         (multimodal parts)
//	         "input": [{"content": [...], "params": {...}}] (per-item parameter overrides)
//
// The last two are both handled by EmbeddingInputItem, which accepts either shape per entry,
// so one array may mix plain content entries and entries carrying their own params.
type EmbeddingRequestInput struct {
	Str          *string
	Strs         []string
	Tokens       []int
	TokenBatches [][]int
	Items        []schemas.EmbeddingInputItem
}

func (e *EmbeddingRequestInput) UnmarshalJSON(data []byte) error {
	var str string
	if err := sonic.Unmarshal(data, &str); err == nil {
		e.Str = &str
		return nil
	}
	var strs []string
	if err := sonic.Unmarshal(data, &strs); err == nil {
		e.Strs = strs
		return nil
	}
	// Both token forms must precede Items: a bare number array would otherwise be read as
	// an item list and fail to decode.
	var tokens []int
	if err := sonic.Unmarshal(data, &tokens); err == nil {
		e.Tokens = tokens
		return nil
	}
	var tokenBatches [][]int
	if err := sonic.Unmarshal(data, &tokenBatches); err == nil {
		e.TokenBatches = tokenBatches
		return nil
	}
	return sonic.Unmarshal(data, &e.Items)
}

// toEmbeddingInput normalises every input variant into []EmbeddingInputItem.
func (e *EmbeddingRequestInput) toEmbeddingInput() []schemas.EmbeddingInputItem {
	switch {
	case e.Str != nil:
		t := *e.Str
		return []schemas.EmbeddingInputItem{{Content: schemas.EmbeddingContent{{Type: schemas.EmbeddingContentPartTypeText, Text: &t}}}}
	case len(e.Strs) > 0:
		items := make([]schemas.EmbeddingInputItem, len(e.Strs))
		for i, str := range e.Strs {
			sc := str
			items[i] = schemas.EmbeddingInputItem{Content: schemas.EmbeddingContent{{Type: schemas.EmbeddingContentPartTypeText, Text: &sc}}}
		}
		return items
	case len(e.Tokens) > 0:
		return []schemas.EmbeddingInputItem{{Content: schemas.EmbeddingContent{{Type: schemas.EmbeddingContentPartTypeTokens, Tokens: e.Tokens}}}}
	case len(e.TokenBatches) > 0:
		items := make([]schemas.EmbeddingInputItem, len(e.TokenBatches))
		for i, tokens := range e.TokenBatches {
			items[i] = schemas.EmbeddingInputItem{Content: schemas.EmbeddingContent{{Type: schemas.EmbeddingContentPartTypeTokens, Tokens: tokens}}}
		}
		return items
	}
	return e.Items
}

// EmbeddingRequest is a bifrost embedding request.
type EmbeddingRequest struct {
	Input EmbeddingRequestInput `json:"input"`
	BifrostParams
	*schemas.EmbeddingParameters
}

// RerankRequest is a bifrost rerank request
type RerankRequest struct {
	Query     string                   `json:"query"`
	Documents []schemas.RerankDocument `json:"documents"`
	BifrostParams
	*schemas.RerankParameters
}

// SearchHandlerRequest is a bifrost web search request.
type SearchHandlerRequest struct {
	Query           string   `json:"query"`
	MaxResults      *int     `json:"max_results"`
	IncludeContent  *bool    `json:"include_content"`
	Count           *int     `json:"count"`
	NeedContent     *bool    `json:"need_content"`
	IncludeDomains  []string `json:"include_domains"`
	ExcludeDomains  []string `json:"exclude_domains"`
	PublishedAfter  *string  `json:"published_after"`
	PublishedBefore *string  `json:"published_before"`
	BifrostParams
}

// FetchHandlerRequest is a bifrost page fetch request.
type FetchHandlerRequest struct {
	URL string `json:"url"`
	BifrostParams
}

// DecisionHandlerRequest is a bifrost decision request
type DecisionHandlerRequest struct {
	Input            schemas.DecisionInput      `json:"input"`
	Questions        []schemas.DecisionQuestion `json:"questions"`
	SafetyIdentifier *string                    `json:"safety_identifier,omitempty"`
	BifrostParams

	PromptCacheKey     *string                     `json:"prompt_cache_key,omitempty"`
	PromptCacheOptions *schemas.PromptCacheOptions `json:"prompt_cache_options,omitempty"`
}

// DecisionMapFormRequest is a /v1/decisions request in the deprecated map
// form: a state plus questions keyed by name, answered by answers keyed by the
// same names. Its questions are Typesafe's System One questions (written with
// "kind" for "type"), so it is decoded and converted through the Typesafe
// package. It stays served for callers written against it; new callers send
// DecisionHandlerRequest.
type DecisionMapFormRequest struct {
	State     interface{}                          `json:"state"`
	Questions map[string]typesafe.TypesafeQuestion `json:"questions"`
	BifrostParams
}

// OCRHandlerRequest is a bifrost OCR request
type OCRHandlerRequest struct {
	ID       *string             `json:"id,omitempty"`
	Document schemas.OCRDocument `json:"document"`
	BifrostParams
	*schemas.OCRParameters
}

type SpeechRequest struct {
	*schemas.SpeechInput
	BifrostParams
	*schemas.SpeechParameters
}

type TranscriptionRequest struct {
	*schemas.TranscriptionInput
	BifrostParams
	*schemas.TranscriptionParameters
}

type VideoGenerationRequest struct {
	*schemas.VideoGenerationInput
	BifrostParams
	*schemas.VideoGenerationParameters
}
type VideoRemixRequest struct {
	*schemas.VideoGenerationInput
	BifrostParams
	ExtraParams map[string]any `json:"extra_params,omitempty"`
}

type VideoEditHTTPRequest struct {
	*schemas.VideoEditInput
	BifrostParams
	*schemas.VideoEditParameters
}

// BatchCreateRequest is a bifrost batch create request
type BatchCreateRequest struct {
	Model            string                     `json:"model"`                       // Model in "provider/model" format
	InputFileID      string                     `json:"input_file_id,omitempty"`     // OpenAI-style file ID
	Requests         []schemas.BatchRequestItem `json:"requests,omitempty"`          // Anthropic-style inline requests
	InputBlob        *string                    `json:"input_blob,omitempty"`        // Azure-style blob storage input
	OutputFolder     *schemas.BatchOutputFolder `json:"output_folder,omitempty"`     // Azure-style output destination
	DisplayName      *string                    `json:"display_name,omitempty"`      // Human-readable job name (e.g. Vertex displayName)
	Endpoint         string                     `json:"endpoint,omitempty"`          // e.g., "/v1/chat/completions"
	CompletionWindow string                     `json:"completion_window,omitempty"` // e.g., "24h"
	Metadata         map[string]string          `json:"metadata,omitempty"`
}

// BatchListRequest is a bifrost batch list request
type BatchListRequest struct {
	Provider string  `json:"provider"`         // Provider name
	Limit    int     `json:"limit,omitempty"`  // Maximum number of batches to return
	After    *string `json:"after,omitempty"`  // Cursor for pagination
	Before   *string `json:"before,omitempty"` // Cursor for pagination
}

// ContainerCreateRequest is a bifrost container create request
type ContainerCreateRequest struct {
	Provider     string                         `json:"provider"`                // Provider name
	Name         string                         `json:"name"`                    // Name of the container
	ExpiresAfter *schemas.ContainerExpiresAfter `json:"expires_after,omitempty"` // Expiration configuration
	FileIDs      []string                       `json:"file_ids,omitempty"`      // IDs of existing files to copy into this container
	MemoryLimit  string                         `json:"memory_limit,omitempty"`  // Memory limit (e.g., "1g", "4g")
	Metadata     map[string]string              `json:"metadata,omitempty"`      // User-provided metadata
}

// Helper functions

// enableRawRequestResponseForContainer sets per-request overrides to always capture and
// send back raw request/response for container operations. Container operations don't have
// model-specific content, so raw data is useful for debugging and should be enabled by default.
func enableRawRequestResponseForContainer(bifrostCtx *schemas.BifrostContext) {
	bifrostCtx.SetValue(schemas.BifrostContextKeySendBackRawRequest, true)
	bifrostCtx.SetValue(schemas.BifrostContextKeySendBackRawResponse, true)
	bifrostCtx.SetValue(schemas.BifrostContextKeyStoreRawRequestResponse, true)
}

// parseFallbacks extracts fallbacks from string array and converts to Fallback structs
func parseFallbacks(fallbackStrings []string) ([]schemas.Fallback, error) {
	fallbacks := make([]schemas.Fallback, 0, len(fallbackStrings))
	for _, fallback := range fallbackStrings {
		fallbackProvider, fallbackModelName := schemas.ParseModelString(fallback, "")
		if fallbackProvider != "" && fallbackModelName != "" {
			fallbacks = append(fallbacks, schemas.Fallback{
				Provider: fallbackProvider,
				Model:    fallbackModelName,
			})
		}
	}
	return fallbacks, nil
}

func effectiveStream(bodyStream *bool) bool {
	if bodyStream != nil {
		return *bodyStream
	}
	return false
}

// extractExtraParams processes unknown fields from JSON data into ExtraParams
func extractExtraParams(data []byte, knownFields map[string]bool) (map[string]any, error) {
	// Parse JSON to extract unknown fields
	var rawData map[string]json.RawMessage
	if err := sonic.Unmarshal(data, &rawData); err != nil {
		return nil, err
	}

	// Extract unknown fields
	extraParams := make(map[string]any)
	for key, value := range rawData {
		if !knownFields[key] {
			var v any
			if err := sonic.Unmarshal(value, &v); err != nil {
				continue // Skip fields that can't be unmarshaled
			}
			extraParams[key] = v
		}
	}

	return extraParams, nil
}

const (
	// Maximum file size (25MB)
	MaxFileSize = 25 * 1024 * 1024

	// Primary MIME types for audio formats
	AudioMimeMP3   = "audio/mpeg"   // Covers MP3, MPEG, MPGA
	AudioMimeMP4   = "audio/mp4"    // MP4 audio
	AudioMimeM4A   = "audio/x-m4a"  // M4A specific
	AudioMimeOGG   = "audio/ogg"    // OGG audio
	AudioMimeWAV   = "audio/wav"    // WAV audio
	AudioMimeWEBM  = "audio/webm"   // WEBM audio
	AudioMimeFLAC  = "audio/flac"   // FLAC audio
	AudioMimeFLAC2 = "audio/x-flac" // Alternative FLAC
)

// PathToTypeMapping maps exact paths to request types (only for non-parameterized paths)
// Parameterized paths are set per-route in RegisterRoutes
var PathToTypeMapping = map[string]schemas.RequestType{
	"/v1/completions":            schemas.TextCompletionRequest,
	"/v1/chat/completions":       schemas.ChatCompletionRequest,
	"/v1/responses":              schemas.ResponsesRequest,
	"/v1/embeddings":             schemas.EmbeddingRequest,
	"/v1/rerank":                 schemas.RerankRequest,
	"/v1/tools/search":           schemas.SearchRequest,
	"/v1/tools/fetch":            schemas.FetchRequest,
	"/v1/decisions":              schemas.DecisionRequest,
	"/v1/ocr":                    schemas.OCRRequest,
	"/v1/audio/speech":           schemas.SpeechRequest,
	"/v1/audio/transcriptions":   schemas.TranscriptionRequest,
	"/v1/images/generations":     schemas.ImageGenerationRequest,
	"/v1/responses/input_tokens": schemas.CountTokensRequest,
	"/v1/responses/compact":      schemas.CompactionRequest,
	"/v1/images/edits":           schemas.ImageEditRequest,
	"/v1/images/variations":      schemas.ImageVariationRequest,
	"/v1/videos/edits":           schemas.VideoEditRequest,
	"/v1/models":                 schemas.ListModelsRequest,
}

// createRequestTypeMiddleware creates a middleware that sets the request type for a specific route
func createRequestTypeMiddleware(requestType schemas.RequestType) schemas.BifrostHTTPMiddleware {
	return func(next fasthttp.RequestHandler) fasthttp.RequestHandler {
		return func(ctx *fasthttp.RequestCtx) {
			ctx.SetUserValue(schemas.BifrostContextKeyHTTPRequestType, requestType)
			next(ctx)
		}
	}
}

// RegisterRequestTypeMiddleware handles exact path matching for non-parameterized routes
func RegisterRequestTypeMiddleware(next fasthttp.RequestHandler) fasthttp.RequestHandler {
	return func(ctx *fasthttp.RequestCtx) {
		path := string(ctx.Path())
		if requestType, ok := PathToTypeMapping[path]; ok {
			ctx.SetUserValue(schemas.BifrostContextKeyHTTPRequestType, requestType)
		}
		next(ctx)
	}
}

// RegisterRoutes registers all completion-related routes
func (h *CompletionHandler) RegisterRoutes(r *router.Router, middlewares ...schemas.BifrostHTTPMiddleware) {
	// Base middlewares for all routes
	baseMiddlewares := append([]schemas.BifrostHTTPMiddleware{RegisterRequestTypeMiddleware}, middlewares...)

	// Model endpoints
	r.GET("/v1/models", lib.ChainMiddlewares(h.listModels, baseMiddlewares...))
	// Catch-all so a model can be addressed the way it is everywhere else: "provider/model".
	modelRetrieveMW := append([]schemas.BifrostHTTPMiddleware{createRequestTypeMiddleware(schemas.ModelRetrieveRequest)}, middlewares...)
	r.GET("/v1/models/{model:*}", lib.ChainMiddlewares(h.modelRetrieve, modelRetrieveMW...))

	// Completion endpoints (non-parameterized)
	r.POST("/v1/completions", lib.ChainMiddlewares(h.textCompletion, baseMiddlewares...))
	r.POST("/v1/chat/completions", lib.ChainMiddlewares(h.chatCompletion, baseMiddlewares...))
	r.POST("/v1/responses", lib.ChainMiddlewares(h.responses, baseMiddlewares...))
	responsesRetrieveMW := append([]schemas.BifrostHTTPMiddleware{createRequestTypeMiddleware(schemas.ResponsesRetrieveRequest)}, middlewares...)
	responsesDeleteMW := append([]schemas.BifrostHTTPMiddleware{createRequestTypeMiddleware(schemas.ResponsesDeleteRequest)}, middlewares...)
	responsesCancelMW := append([]schemas.BifrostHTTPMiddleware{createRequestTypeMiddleware(schemas.ResponsesCancelRequest)}, middlewares...)
	responsesInputItemsMW := append([]schemas.BifrostHTTPMiddleware{createRequestTypeMiddleware(schemas.ResponsesInputItemsRequest)}, middlewares...)
	r.GET("/v1/responses/{response_id}", lib.ChainMiddlewares(h.responsesRetrieve, responsesRetrieveMW...))
	r.DELETE("/v1/responses/{response_id}", lib.ChainMiddlewares(h.responsesDelete, responsesDeleteMW...))
	r.POST("/v1/responses/{response_id}/cancel", lib.ChainMiddlewares(h.responsesCancel, responsesCancelMW...))
	r.GET("/v1/responses/{response_id}/input_items", lib.ChainMiddlewares(h.responsesInputItems, responsesInputItemsMW...))
	r.POST("/v1/embeddings", lib.ChainMiddlewares(h.embeddings, baseMiddlewares...))
	r.POST("/v1/rerank", lib.ChainMiddlewares(h.rerank, baseMiddlewares...))
	r.POST("/v1/tools/search", lib.ChainMiddlewares(h.search, baseMiddlewares...))
	r.POST("/v1/tools/fetch", lib.ChainMiddlewares(h.fetch, baseMiddlewares...))
	r.POST("/v1/decisions", lib.ChainMiddlewares(h.evaluation, baseMiddlewares...))
	r.POST("/v1/ocr", lib.ChainMiddlewares(h.ocr, baseMiddlewares...))
	// ElevenLabs sound-effect models also flow through /v1/audio/speech; the
	// provider routes them to /v1/sound-generation by model id, keeping SDK and
	// transport APIs at parity (no separate sound-effects endpoint).
	r.POST("/v1/audio/speech", lib.ChainMiddlewares(h.speech, baseMiddlewares...))
	r.POST("/v1/audio/transcriptions", lib.ChainMiddlewares(h.transcription, baseMiddlewares...))
	r.POST("/v1/images/generations", lib.ChainMiddlewares(h.imageGeneration, baseMiddlewares...))
	r.POST("/v1/responses/input_tokens", lib.ChainMiddlewares(h.countTokens, baseMiddlewares...))
	r.POST("/v1/responses/compact", lib.ChainMiddlewares(h.compaction, baseMiddlewares...))
	r.POST("/v1/images/edits", lib.ChainMiddlewares(h.imageEdit, baseMiddlewares...))
	r.POST("/v1/images/variations", lib.ChainMiddlewares(h.imageVariation, baseMiddlewares...))
	r.POST("/v1/videos", lib.ChainMiddlewares(h.videoGeneration, baseMiddlewares...))
	r.POST("/v1/videos/edits", lib.ChainMiddlewares(h.videoEdit, baseMiddlewares...))

	// Video API endpoints (parameterized routes need explicit request type middleware)
	videoListMW := append([]schemas.BifrostHTTPMiddleware{createRequestTypeMiddleware(schemas.VideoListRequest)}, middlewares...)
	videoRetrieveMW := append([]schemas.BifrostHTTPMiddleware{createRequestTypeMiddleware(schemas.VideoRetrieveRequest)}, middlewares...)
	videoDownloadMW := append([]schemas.BifrostHTTPMiddleware{createRequestTypeMiddleware(schemas.VideoDownloadRequest)}, middlewares...)
	videoDeleteMW := append([]schemas.BifrostHTTPMiddleware{createRequestTypeMiddleware(schemas.VideoDeleteRequest)}, middlewares...)
	videoRemixMW := append([]schemas.BifrostHTTPMiddleware{createRequestTypeMiddleware(schemas.VideoRemixRequest)}, middlewares...)
	r.GET("/v1/videos", lib.ChainMiddlewares(h.videoList, videoListMW...))
	r.GET("/v1/videos/{video_id}", lib.ChainMiddlewares(h.videoRetrieve, videoRetrieveMW...))
	r.GET("/v1/videos/{video_id}/content", lib.ChainMiddlewares(h.videoDownload, videoDownloadMW...))
	r.DELETE("/v1/videos/{video_id}", lib.ChainMiddlewares(h.videoDelete, videoDeleteMW...))
	r.POST("/v1/videos/{video_id}/remix", lib.ChainMiddlewares(h.videoRemix, videoRemixMW...))

	// Batch API endpoints (parameterized routes need explicit request type middleware)
	batchCreateMW := append([]schemas.BifrostHTTPMiddleware{createRequestTypeMiddleware(schemas.BatchCreateRequest)}, middlewares...)
	batchListMW := append([]schemas.BifrostHTTPMiddleware{createRequestTypeMiddleware(schemas.BatchListRequest)}, middlewares...)
	batchRetrieveMW := append([]schemas.BifrostHTTPMiddleware{createRequestTypeMiddleware(schemas.BatchRetrieveRequest)}, middlewares...)
	batchCancelMW := append([]schemas.BifrostHTTPMiddleware{createRequestTypeMiddleware(schemas.BatchCancelRequest)}, middlewares...)
	batchResultsMW := append([]schemas.BifrostHTTPMiddleware{createRequestTypeMiddleware(schemas.BatchResultsRequest)}, middlewares...)

	r.POST("/v1/batches", lib.ChainMiddlewares(h.batchCreate, batchCreateMW...))
	r.GET("/v1/batches", lib.ChainMiddlewares(h.batchList, batchListMW...))
	r.GET("/v1/batches/{batch_id}", lib.ChainMiddlewares(h.batchRetrieve, batchRetrieveMW...))
	r.POST("/v1/batches/{batch_id}/cancel", lib.ChainMiddlewares(h.batchCancel, batchCancelMW...))
	r.GET("/v1/batches/{batch_id}/results", lib.ChainMiddlewares(h.batchResults, batchResultsMW...))

	// File API endpoints (parameterized routes need explicit request type middleware)
	fileUploadMW := append([]schemas.BifrostHTTPMiddleware{createRequestTypeMiddleware(schemas.FileUploadRequest)}, middlewares...)
	fileListMW := append([]schemas.BifrostHTTPMiddleware{createRequestTypeMiddleware(schemas.FileListRequest)}, middlewares...)
	fileRetrieveMW := append([]schemas.BifrostHTTPMiddleware{createRequestTypeMiddleware(schemas.FileRetrieveRequest)}, middlewares...)
	fileDeleteMW := append([]schemas.BifrostHTTPMiddleware{createRequestTypeMiddleware(schemas.FileDeleteRequest)}, middlewares...)
	fileContentMW := append([]schemas.BifrostHTTPMiddleware{createRequestTypeMiddleware(schemas.FileContentRequest)}, middlewares...)

	r.POST("/v1/files", lib.ChainMiddlewares(h.fileUpload, fileUploadMW...))
	r.GET("/v1/files", lib.ChainMiddlewares(h.fileList, fileListMW...))
	r.GET("/v1/files/{file_id}", lib.ChainMiddlewares(h.fileRetrieve, fileRetrieveMW...))
	r.DELETE("/v1/files/{file_id}", lib.ChainMiddlewares(h.fileDelete, fileDeleteMW...))
	r.GET("/v1/files/{file_id}/content", lib.ChainMiddlewares(h.fileContent, fileContentMW...))

	// Container API endpoints (parameterized routes need explicit request type middleware)
	containerCreateMW := append([]schemas.BifrostHTTPMiddleware{createRequestTypeMiddleware(schemas.ContainerCreateRequest)}, middlewares...)
	containerListMW := append([]schemas.BifrostHTTPMiddleware{createRequestTypeMiddleware(schemas.ContainerListRequest)}, middlewares...)
	containerRetrieveMW := append([]schemas.BifrostHTTPMiddleware{createRequestTypeMiddleware(schemas.ContainerRetrieveRequest)}, middlewares...)
	containerDeleteMW := append([]schemas.BifrostHTTPMiddleware{createRequestTypeMiddleware(schemas.ContainerDeleteRequest)}, middlewares...)

	r.POST("/v1/containers", lib.ChainMiddlewares(h.containerCreate, containerCreateMW...))
	r.GET("/v1/containers", lib.ChainMiddlewares(h.containerList, containerListMW...))
	r.GET("/v1/containers/{container_id}", lib.ChainMiddlewares(h.containerRetrieve, containerRetrieveMW...))
	r.DELETE("/v1/containers/{container_id}", lib.ChainMiddlewares(h.containerDelete, containerDeleteMW...))

	// Container Files API endpoints (parameterized routes need explicit request type middleware)
	containerFileCreateMW := append([]schemas.BifrostHTTPMiddleware{createRequestTypeMiddleware(schemas.ContainerFileCreateRequest)}, middlewares...)
	containerFileListMW := append([]schemas.BifrostHTTPMiddleware{createRequestTypeMiddleware(schemas.ContainerFileListRequest)}, middlewares...)
	containerFileRetrieveMW := append([]schemas.BifrostHTTPMiddleware{createRequestTypeMiddleware(schemas.ContainerFileRetrieveRequest)}, middlewares...)
	containerFileContentMW := append([]schemas.BifrostHTTPMiddleware{createRequestTypeMiddleware(schemas.ContainerFileContentRequest)}, middlewares...)
	containerFileDeleteMW := append([]schemas.BifrostHTTPMiddleware{createRequestTypeMiddleware(schemas.ContainerFileDeleteRequest)}, middlewares...)

	r.POST("/v1/containers/{container_id}/files", lib.ChainMiddlewares(h.containerFileCreate, containerFileCreateMW...))
	r.GET("/v1/containers/{container_id}/files", lib.ChainMiddlewares(h.containerFileList, containerFileListMW...))
	r.GET("/v1/containers/{container_id}/files/{file_id}", lib.ChainMiddlewares(h.containerFileRetrieve, containerFileRetrieveMW...))
	r.GET("/v1/containers/{container_id}/files/{file_id}/content", lib.ChainMiddlewares(h.containerFileContent, containerFileContentMW...))
	r.DELETE("/v1/containers/{container_id}/files/{file_id}", lib.ChainMiddlewares(h.containerFileDelete, containerFileDeleteMW...))
}

// applyListModelsProviderFilter narrows the provider fan-out of a models listing to what the
// request may reach. The rule belongs to whoever can answer what that is, shared with the
// integration routes that list models; a handler wired without one leaves the fan-out alone,
// because narrowing is an optimization over the answer and not the check that produces it.
func (h *CompletionHandler) applyListModelsProviderFilter(bifrostCtx *schemas.BifrostContext) {
	if h.modelsManager == nil {
		return
	}
	h.modelsManager.NarrowListModelsProviders(bifrostCtx)
}

// listModels handles GET /v1/models - Process list models requests
// If provider is not specified, lists all models from all configured providers
func (h *CompletionHandler) listModels(ctx *fasthttp.RequestCtx) {
	// Get provider from query parameters
	provider := string(ctx.QueryArgs().Peek("provider"))

	// Convert context
	bifrostCtx, cancel := lib.ConvertToBifrostContext(ctx, h.config)
	defer cancel() // Ensure cleanup on function exit
	if bifrostCtx == nil {
		SendError(ctx, fasthttp.StatusBadRequest, "Failed to convert context")
		return
	}
	if provider == "" {
		h.applyListModelsProviderFilter(bifrostCtx)
	}

	var resp *schemas.BifrostListModelsResponse
	var bifrostErr *schemas.BifrostError

	pageSize := 0
	if pageSizeStr := ctx.QueryArgs().Peek("page_size"); len(pageSizeStr) > 0 {
		if n, err := strconv.Atoi(string(pageSizeStr)); err == nil && n >= 0 {
			pageSize = n
		}
	}
	pageToken := string(ctx.QueryArgs().Peek("page_token"))

	bifrostListModelsReq := &schemas.BifrostListModelsRequest{
		Provider:  schemas.ModelProvider(provider),
		PageSize:  pageSize,
		PageToken: pageToken,
	}

	// Pass-through unknown query params for provider-specific features
	extraParams := map[string]interface{}{}
	for k, v := range ctx.QueryArgs().All() {
		s := string(k)
		if s != "provider" && s != "page_size" && s != "page_token" {
			extraParams[s] = string(v)
		}
	}
	if len(extraParams) > 0 {
		bifrostListModelsReq.ExtraParams = extraParams
	}

	// If provider is empty, list all models from all providers
	if provider == "" {
		resp, bifrostErr = h.client.ListAllModels(bifrostCtx, bifrostListModelsReq)
	} else {
		resp, bifrostErr = h.client.ListModelsRequest(bifrostCtx, bifrostListModelsReq)
	}

	if bifrostErr != nil {
		forwardProviderHeadersFromContext(ctx, bifrostCtx)
		SendBifrostError(ctx, bifrostErr)
		return
	}

	if streamLargeResponseIfActive(ctx, bifrostCtx) {
		return
	}

	h.config.ModelCatalog.EnrichListModelsResponse(resp)
	if resp != nil {
		lib.ApplyBifrostResponseHeaders(ctx, bifrostCtx, resp.ExtraFields)
	}
	// Send successful response
	SendJSON(ctx, resp)
}

// modelRetrieve handles GET /v1/models/{model} - retrieve a single model's metadata
func (h *CompletionHandler) modelRetrieve(ctx *fasthttp.RequestCtx) {
	provider, model, err := modelRetrieveTarget(ctx)
	if err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}

	bifrostCtx, cancel := lib.ConvertToBifrostContext(ctx, h.config)
	defer cancel() // Ensure cleanup on function exit
	if bifrostCtx == nil {
		SendError(ctx, fasthttp.StatusBadRequest, "Failed to convert context")
		return
	}

	resp, bifrostErr := h.client.ModelRetrieveRequest(bifrostCtx, &schemas.BifrostModelRetrieveRequest{
		Provider: provider,
		Model:    model,
	})
	if bifrostErr != nil {
		forwardProviderHeadersFromContext(ctx, bifrostCtx)
		SendBifrostError(ctx, bifrostErr)
		return
	}

	h.config.ModelCatalog.EnrichModelRetrieveResponse(resp)
	if resp != nil {
		lib.ApplyBifrostResponseHeaders(ctx, bifrostCtx, resp.ExtraFields)
	}
	SendJSON(ctx, resp)
}

// modelRetrieveTarget resolves the provider and model a GET /v1/models/{model} request names.
func modelRetrieveTarget(ctx *fasthttp.RequestCtx) (schemas.ModelProvider, string, error) {
	rawModel, _ := ctx.UserValue("model").(string)
	// The router hands the catch-all over still percent-encoded, and OpenAI SDKs send "provider%2Fmodel".
	decodedModel, err := url.PathUnescape(rawModel)
	if err != nil {
		return "", "", errors.New("invalid model encoding")
	}
	rawModel = strings.Trim(strings.TrimSpace(decodedModel), "/")
	if rawModel == "" {
		return "", "", errors.New("model is required")
	}

	// ?provider= wins: ParseModelString only splits on a known provider, so a custom
	// provider's name would otherwise be read as part of the model.
	provider := schemas.ModelProvider(ctx.QueryArgs().Peek("provider"))
	model := rawModel
	if provider != "" {
		model = strings.TrimPrefix(rawModel, string(provider)+"/")
	} else {
		provider, model = schemas.ParseModelString(rawModel, "")
	}
	if provider == "" {
		return "", "", errors.New("provider is required: prefix the model with it or pass ?provider=")
	}
	return provider, model, nil
}

// prepareTextCompletionRequest prepares a BifrostTextCompletionRequest from the HTTP request body
func prepareTextCompletionRequest(ctx *fasthttp.RequestCtx, config *lib.Config) (*TextRequest, *schemas.BifrostTextCompletionRequest, error) {
	req, base, err := prepareRequest[TextRequest](ctx, config, textParamsKnownFields)
	if err != nil {
		return nil, nil, err
	}
	if req.Prompt == nil || (req.Prompt.PromptStr == nil && req.Prompt.PromptArray == nil) {
		return nil, nil, fmt.Errorf("prompt is required for text completion")
	}
	if req.TextCompletionParameters == nil {
		req.TextCompletionParameters = &schemas.TextCompletionParameters{}
	}
	req.TextCompletionParameters.ExtraParams = base.ExtraParams
	return req, &schemas.BifrostTextCompletionRequest{
		Provider:  base.Provider,
		Model:     base.ModelName,
		Input:     req.Prompt,
		Params:    req.TextCompletionParameters,
		Fallbacks: base.Fallbacks,
	}, nil
}

// textCompletion handles POST /v1/completions - Process text completion requests
func (h *CompletionHandler) textCompletion(ctx *fasthttp.RequestCtx) {
	req, bifrostTextReq, err := prepareTextCompletionRequest(ctx, h.config)
	if err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}
	bifrostCtx, cancel := lib.ConvertToBifrostContext(ctx, h.config)
	if bifrostCtx == nil {
		SendError(ctx, fasthttp.StatusBadRequest, "Failed to convert context")
		return
	}
	if req.Stream != nil && *req.Stream {
		h.handleStreamingTextCompletion(ctx, bifrostTextReq, bifrostCtx, cancel)
		return
	}

	// NOTE: these defers wont work as expected when a non-streaming request is cancelled on flight.
	// valyala/fasthttp does not support cancelling a request in the middle of a request.
	// This is a known issue of valyala/fasthttp. And will be fixed here once it is fixed upstream.
	defer cancel() // Ensure cleanup on function exit

	resp, bifrostErr := h.client.TextCompletionRequest(bifrostCtx, bifrostTextReq)
	if bifrostErr != nil {
		forwardProviderHeadersFromContext(ctx, bifrostCtx)
		SendBifrostError(ctx, bifrostErr)
		return
	}

	if resp != nil {
		lib.ApplyBifrostResponseHeaders(ctx, bifrostCtx, resp.ExtraFields)
	}

	if streamLargeResponseIfActive(ctx, bifrostCtx) {
		return
	}
	// Send successful response
	SendJSON(ctx, resp.WithPreservedUsage())
}

// prepareChatCompletionRequest prepares a BifrostChatRequest from a ChatRequest
func prepareChatCompletionRequest(ctx *fasthttp.RequestCtx, config *lib.Config) (*ChatRequest, *schemas.BifrostChatRequest, error) {
	req, base, err := prepareRequest[ChatRequest](ctx, config, chatParamsKnownFields)
	if err != nil {
		return nil, nil, err
	}
	if len(req.Messages) == 0 {
		return nil, nil, fmt.Errorf("messages is required for chat completion")
	}
	if req.ChatParameters == nil {
		req.ChatParameters = &schemas.ChatParameters{}
	}
	// Handle max_tokens -> max_completion_tokens mapping.
	// This supports the legacy max_tokens field still used by some implementations.
	if base.ExtraParams != nil {
		if maxTokensVal, exists := base.ExtraParams["max_tokens"]; exists {
			delete(base.ExtraParams, "max_tokens")
			if req.ChatParameters.MaxCompletionTokens == nil {
				if maxTokensFloat, ok := maxTokensVal.(float64); ok {
					maxTokens := int(maxTokensFloat)
					req.ChatParameters.MaxCompletionTokens = &maxTokens
				} else if maxTokensInt, ok := maxTokensVal.(int); ok {
					req.ChatParameters.MaxCompletionTokens = &maxTokensInt
				}
			}
		}
	}
	req.ChatParameters.ExtraParams = base.ExtraParams
	return req, &schemas.BifrostChatRequest{
		Provider:  base.Provider,
		Model:     base.ModelName,
		Input:     req.Messages,
		Params:    req.ChatParameters,
		Fallbacks: base.Fallbacks,
	}, nil
}

// chatCompletion handles POST /v1/chat/completions - Process chat completion requests
func (h *CompletionHandler) chatCompletion(ctx *fasthttp.RequestCtx) {
	pt, ph := startTransportSpan(ctx, "request-unmarshal")
	req, bifrostChatReq, err := prepareChatCompletionRequest(ctx, h.config)
	if pt != nil {
		pt.EndSpan(ph, schemas.SpanStatusOk, "")
	}
	if err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}

	// Convert context
	bifrostCtx, cancel := lib.ConvertToBifrostContext(ctx, h.config)
	if bifrostCtx == nil {
		SendError(ctx, fasthttp.StatusBadRequest, "Failed to convert context")
		return
	}
	if effectiveStream(req.Stream) {
		h.handleStreamingChatCompletion(ctx, bifrostChatReq, bifrostCtx, cancel)
		return
	}
	defer cancel() // Ensure cleanup on function exit
	// Complete the request
	resp, bifrostErr := h.client.ChatCompletionRequest(bifrostCtx, bifrostChatReq)
	if bifrostErr != nil {
		forwardProviderHeadersFromContext(ctx, bifrostCtx)
		SendBifrostError(ctx, bifrostErr)
		return
	}
	if resp != nil {
		lib.ApplyBifrostResponseHeaders(ctx, bifrostCtx, resp.ExtraFields)
	}

	if streamLargeResponseIfActive(ctx, bifrostCtx) {
		return
	}
	// Send successful response
	mt, mh := startTransportSpan(ctx, "response-marshal")
	SendJSON(ctx, resp.WithPreservedUsage())
	if mt != nil {
		mt.EndSpan(mh, schemas.SpanStatusOk, "")
	}
}

// prepareResponsesRequest prepares a BifrostResponsesRequest from a ResponsesRequest
func prepareResponsesRequest(ctx *fasthttp.RequestCtx, config *lib.Config) (*ResponsesRequest, *schemas.BifrostResponsesRequest, error) {
	req, base, err := prepareRequest[ResponsesRequest](ctx, config, responsesParamsKnownFields)
	if err != nil {
		return nil, nil, err
	}
	if len(req.Input.ResponsesRequestInputArray) == 0 && req.Input.ResponsesRequestInputStr == nil {
		return nil, nil, fmt.Errorf("input is required for responses")
	}
	req.ResponsesParameters.ExtraParams = base.ExtraParams

	input := req.Input.ResponsesRequestInputArray
	if input == nil {
		input = []schemas.ResponsesMessage{
			{
				Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
				Content: &schemas.ResponsesMessageContent{ContentStr: req.Input.ResponsesRequestInputStr},
			},
		}
	}
	return req, &schemas.BifrostResponsesRequest{
		Provider:  base.Provider,
		Model:     base.ModelName,
		Input:     input,
		Params:    &req.ResponsesParameters,
		Fallbacks: base.Fallbacks,
	}, nil
}

// responses handles POST /v1/responses - Process responses requests
func (h *CompletionHandler) responses(ctx *fasthttp.RequestCtx) {
	req, bifrostResponsesReq, err := prepareResponsesRequest(ctx, h.config)
	if err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}

	// Convert context
	bifrostCtx, cancel := lib.ConvertToBifrostContext(ctx, h.config)
	if bifrostCtx == nil {
		SendError(ctx, fasthttp.StatusBadRequest, "Failed to convert context")
		return
	}

	if effectiveStream(req.Stream) {
		h.handleStreamingResponses(ctx, bifrostResponsesReq, bifrostCtx, cancel)
		return
	}

	defer cancel() // Ensure cleanup on function exit

	resp, bifrostErr := h.client.ResponsesRequest(bifrostCtx, bifrostResponsesReq)
	if bifrostErr != nil {
		forwardProviderHeadersFromContext(ctx, bifrostCtx)
		SendBifrostError(ctx, bifrostErr)
		return
	}

	if resp != nil {
		lib.ApplyBifrostResponseHeaders(ctx, bifrostCtx, resp.ExtraFields)
	}
	if streamLargeResponseIfActive(ctx, bifrostCtx) {
		return
	}
	// Send successful response
	SendJSON(ctx, resp)
}

// prepareEmbeddingRequest prepares a BifrostEmbeddingRequest from the HTTP request body
func prepareEmbeddingRequest(ctx *fasthttp.RequestCtx, config *lib.Config) (*EmbeddingRequest, *schemas.BifrostEmbeddingRequest, error) {
	req, base, err := prepareRequest[EmbeddingRequest](ctx, config, embeddingParamsKnownFields)
	if err != nil {
		return nil, nil, err
	}
	contents := req.Input.toEmbeddingInput()
	if len(contents) == 0 {
		return nil, nil, fmt.Errorf("input is required for embeddings")
	}
	if err := schemas.ValidateEmbeddingInput(contents); err != nil {
		return nil, nil, err
	}
	if req.EmbeddingParameters == nil {
		req.EmbeddingParameters = &schemas.EmbeddingParameters{}
	}
	req.EmbeddingParameters.ExtraParams = base.ExtraParams
	return req, &schemas.BifrostEmbeddingRequest{
		Provider:  base.Provider,
		Model:     base.ModelName,
		Input:     contents,
		Params:    req.EmbeddingParameters,
		Fallbacks: base.Fallbacks,
	}, nil
}

// embeddings handles POST /v1/embeddings - Process embeddings requests
func (h *CompletionHandler) embeddings(ctx *fasthttp.RequestCtx) {
	_, bifrostEmbeddingReq, err := prepareEmbeddingRequest(ctx, h.config)
	if err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}

	bifrostCtx, cancel := lib.ConvertToBifrostContext(ctx, h.config)
	defer cancel()
	if bifrostCtx == nil {
		SendError(ctx, fasthttp.StatusBadRequest, "Failed to convert context")
		return
	}

	resp, bifrostErr := h.client.EmbeddingRequest(bifrostCtx, bifrostEmbeddingReq)
	if bifrostErr != nil {
		forwardProviderHeadersFromContext(ctx, bifrostCtx)
		SendBifrostError(ctx, bifrostErr)
		return
	}

	if resp != nil {
		lib.ApplyBifrostResponseHeaders(ctx, bifrostCtx, resp.ExtraFields)
	}
	if streamLargeResponseIfActive(ctx, bifrostCtx) {
		return
	}
	// Send successful response
	SendJSON(ctx, resp)
}

// prepareRerankRequest prepares a BifrostRerankRequest from the HTTP request body
func prepareRerankRequest(ctx *fasthttp.RequestCtx, config *lib.Config) (*RerankRequest, *schemas.BifrostRerankRequest, error) {
	req, base, err := prepareRequest[RerankRequest](ctx, config, rerankParamsKnownFields)
	if err != nil {
		return nil, nil, err
	}
	if strings.TrimSpace(req.Query) == "" {
		return nil, nil, fmt.Errorf("query is required for rerank")
	}
	if len(req.Documents) == 0 {
		return nil, nil, fmt.Errorf("documents are required for rerank")
	}
	for i, doc := range req.Documents {
		if strings.TrimSpace(doc.Text) == "" && len(doc.Data) == 0 {
			return nil, nil, fmt.Errorf("document text or data is required for rerank at index %d", i)
		}
	}
	if req.RerankParameters == nil {
		req.RerankParameters = &schemas.RerankParameters{}
	}
	if req.RerankParameters.TopN != nil && *req.RerankParameters.TopN < 1 {
		return nil, nil, fmt.Errorf("top_n must be at least 1")
	}
	req.RerankParameters.ExtraParams = base.ExtraParams
	return req, &schemas.BifrostRerankRequest{
		Provider:  base.Provider,
		Model:     base.ModelName,
		Query:     req.Query,
		Documents: req.Documents,
		Params:    req.RerankParameters,
		Fallbacks: base.Fallbacks,
	}, nil
}

// rerank handles POST /v1/rerank - Process rerank requests
func (h *CompletionHandler) rerank(ctx *fasthttp.RequestCtx) {
	_, bifrostRerankReq, err := prepareRerankRequest(ctx, h.config)
	if err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}

	// Convert context
	bifrostCtx, cancel := lib.ConvertToBifrostContext(ctx, h.config)
	defer cancel()
	if bifrostCtx == nil {
		SendError(ctx, fasthttp.StatusBadRequest, "Failed to convert context")
		return
	}

	resp, bifrostErr := h.client.RerankRequest(bifrostCtx, bifrostRerankReq)
	if bifrostErr != nil {
		forwardProviderHeadersFromContext(ctx, bifrostCtx)
		SendBifrostError(ctx, bifrostErr)
		return
	}

	if resp != nil {
		lib.ApplyBifrostResponseHeaders(ctx, bifrostCtx, resp.ExtraFields)
	}

	if streamLargeResponseIfActive(ctx, bifrostCtx) {
		return
	}
	// Send successful response
	SendJSON(ctx, resp)
}

// search handles POST /v1/tools/search - run a web search through the provider's tools API.
func (h *CompletionHandler) search(ctx *fasthttp.RequestCtx) {
	bifrostSearchReq, err := prepareSearchRequest(ctx, h.config)
	if err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}

	bifrostCtx, cancel := lib.ConvertToBifrostContext(ctx, h.config)
	defer cancel()
	if bifrostCtx == nil {
		SendError(ctx, fasthttp.StatusBadRequest, "Failed to convert context")
		return
	}

	resp, bifrostErr := h.client.SearchRequest(bifrostCtx, bifrostSearchReq)
	if bifrostErr != nil {
		forwardProviderHeadersFromContext(ctx, bifrostCtx)
		SendBifrostError(ctx, bifrostErr)
		return
	}

	if resp != nil {
		lib.ApplyBifrostResponseHeaders(ctx, bifrostCtx, resp.ExtraFields)
	}
	if streamLargeResponseIfActive(ctx, bifrostCtx) {
		return
	}
	SendJSON(ctx, resp)
}

// fetch handles POST /v1/tools/fetch - retrieve one page as Markdown through the provider's
// tools API.
func (h *CompletionHandler) fetch(ctx *fasthttp.RequestCtx) {
	bifrostFetchReq, err := prepareFetchRequest(ctx, h.config)
	if err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}

	bifrostCtx, cancel := lib.ConvertToBifrostContext(ctx, h.config)
	defer cancel()
	if bifrostCtx == nil {
		SendError(ctx, fasthttp.StatusBadRequest, "Failed to convert context")
		return
	}

	resp, bifrostErr := h.client.FetchRequest(bifrostCtx, bifrostFetchReq)
	if bifrostErr != nil {
		forwardProviderHeadersFromContext(ctx, bifrostCtx)
		SendBifrostError(ctx, bifrostErr)
		return
	}

	if resp != nil {
		lib.ApplyBifrostResponseHeaders(ctx, bifrostCtx, resp.ExtraFields)
	}
	if streamLargeResponseIfActive(ctx, bifrostCtx) {
		return
	}
	SendJSON(ctx, resp)
}

// prepareSearchRequest builds a BifrostSearchRequest from the HTTP body.
//
// Only what holds for every provider is checked here: a query, and dates a provider can parse.
// Each provider refuses the bounds and filters it cannot honour, because those differ (DeepSeek
// caps a query at 128 characters and has no date filter).
// Fields outside the neutral shape, such as DeepSeek's ori_question, arrive in ExtraParams.
func prepareSearchRequest(ctx *fasthttp.RequestCtx, config *lib.Config) (*schemas.BifrostSearchRequest, error) {
	req, base, err := prepareRequest[SearchHandlerRequest](ctx, config, searchParamsKnownFields)
	if err != nil {
		return nil, err
	}
	query := strings.TrimSpace(req.Query)
	if query == "" {
		return nil, fmt.Errorf("query is required for search")
	}
	for name, value := range map[string]*string{"published_after": req.PublishedAfter, "published_before": req.PublishedBefore} {
		if value != nil && !isSearchDate(*value) {
			return nil, fmt.Errorf("%s must be an RFC 3339 date or date-time", name)
		}
	}
	fallbacks, err := parseToolsFallbacks(req.Fallbacks)
	if err != nil {
		return nil, err
	}
	// DeepSeek's native body names these count and need_content. The neutral field wins
	// when a caller sends both, so a drop-in native body and a neutral body cannot disagree.
	maxResults := req.MaxResults
	if maxResults == nil {
		maxResults = req.Count
	}
	includeContent := req.IncludeContent
	if includeContent == nil {
		includeContent = req.NeedContent
	}
	provider, model, err := resolveToolsRouting(base)
	if err != nil {
		return nil, err
	}
	return &schemas.BifrostSearchRequest{
		Provider:        provider,
		Model:           model,
		Query:           query,
		MaxResults:      maxResults,
		IncludeContent:  includeContent,
		IncludeDomains:  req.IncludeDomains,
		ExcludeDomains:  req.ExcludeDomains,
		PublishedAfter:  req.PublishedAfter,
		PublishedBefore: req.PublishedBefore,
		Fallbacks:       fallbacks,
		ExtraParams:     base.ExtraParams,
	}, nil
}

// isSearchDate reports whether value is an RFC 3339 date (2026-01-02) or date-time.
func isSearchDate(value string) bool {
	if _, err := time.Parse(time.DateOnly, value); err == nil {
		return true
	}
	_, err := time.Parse(time.RFC3339, value)
	return err == nil
}

// prepareFetchRequest builds a BifrostFetchRequest from the HTTP body.
//
// The URL checks are the ones the core SDK entry point applies too (schemas.ValidateFetchURL):
// an absolute HTTP(S) URL with a host and no embedded credentials, at most 8192 characters.
// Validating here keeps an obviously malformed URL from costing a request.
func prepareFetchRequest(ctx *fasthttp.RequestCtx, config *lib.Config) (*schemas.BifrostFetchRequest, error) {
	req, base, err := prepareRequest[FetchHandlerRequest](ctx, config, fetchParamsKnownFields)
	if err != nil {
		return nil, err
	}
	rawURL := strings.TrimSpace(req.URL)
	if err := schemas.ValidateFetchURL(rawURL); err != nil {
		return nil, err
	}
	fallbacks, err := parseToolsFallbacks(req.Fallbacks)
	if err != nil {
		return nil, err
	}
	provider, model, err := resolveToolsRouting(base)
	if err != nil {
		return nil, err
	}
	return &schemas.BifrostFetchRequest{
		Provider:    provider,
		Model:       model,
		URL:         rawURL,
		Fallbacks:   fallbacks,
		ExtraParams: base.ExtraParams,
	}, nil
}

// parseToolsFallbacks reads Search and Fetch fallbacks. These operations carry no model, so a
// fallback may name a provider alone, which parseFallbacks would drop for having no
// model. A provider/model entry still names a routing model, as on the primary. An entry that
// names no known provider is refused rather than dropped, so a typo never quietly removes the
// fallback a caller relied on.
func parseToolsFallbacks(entries []string) ([]schemas.Fallback, error) {
	fallbacks := make([]schemas.Fallback, 0, len(entries))
	for _, entry := range entries {
		entry = strings.TrimSpace(entry)
		if schemas.IsKnownProvider(entry) {
			fallbacks = append(fallbacks, schemas.Fallback{Provider: schemas.ModelProvider(entry)})
			continue
		}
		provider, model := schemas.ParseModelString(entry, "")
		if provider == "" || model == "" {
			return nil, fmt.Errorf("fallback %q must name a provider, or a provider/model", entry)
		}
		fallbacks = append(fallbacks, schemas.Fallback{Provider: provider, Model: model})
	}
	return fallbacks, nil
}

// resolveToolsRouting resolves the provider for a tools request.
//
// Search and Fetch carry no model upstream, so an absent model means DeepSeek, the provider
// that serves these operations. A bare token in "model" is read as a provider name, because
// there is no model for the caller to name. A token that is not a known or custom provider
// is refused: it is almost certainly a model name, and routing it as a provider would fail
// later with a misleading provider-not-found error.
func resolveToolsRouting(base *requestBase) (schemas.ModelProvider, string, error) {
	if base == nil {
		return schemas.DeepSeek, "", nil
	}
	if base.Provider != "" {
		return base.Provider, base.ModelName, nil
	}
	if base.ModelName != "" {
		if !schemas.IsKnownProvider(base.ModelName) {
			return "", "", fmt.Errorf("model %q must be a provider name, or a provider/model", base.ModelName)
		}
		return schemas.ModelProvider(base.ModelName), "", nil
	}
	return schemas.DeepSeek, "", nil
}

// prepareDecisionRequest prepares a BifrostDecisionRequest from the HTTP
// request body. The body is read as the normalized request first; one that does
// not decode as it is read as the deprecated map form, whose questions are an
// object keyed by name rather than a list. mapForm reports which, so the
// response is rendered in the same form.
func prepareDecisionRequest(ctx *fasthttp.RequestCtx, config *lib.Config) (req *schemas.BifrostDecisionRequest, mapForm bool, err error) {
	files, err := readDecisionMultipart(ctx)
	if err != nil {
		return nil, false, err
	}
	handlerReq, base, decodeErr := prepareRequest[DecisionHandlerRequest](ctx, config, decisionParamsKnownFields)
	if decodeErr != nil {
		if files != nil {
			return nil, true, fmt.Errorf("a multipart decision request needs the input form in its request part")
		}
		req, err := prepareDecisionMapFormRequest(ctx, config)
		return req, true, err
	}
	// Decoding reads an absent input and an explicit null the same way. A null
	// input is forwarded as a null state, so only an absent key is rejected.
	if !gjson.GetBytes(ctx.PostBody(), "input").Exists() {
		return nil, false, fmt.Errorf("input is required for decision")
	}
	if len(handlerReq.Questions) == 0 {
		return nil, false, fmt.Errorf("questions are required for decision")
	}
	if err := attachDecisionFiles(&handlerReq.Input, files); err != nil {
		return nil, false, err
	}
	return &schemas.BifrostDecisionRequest{
		Provider:         base.Provider,
		Model:            base.ModelName,
		Input:            handlerReq.Input,
		Questions:        handlerReq.Questions,
		SafetyIdentifier: handlerReq.SafetyIdentifier,
		Fallbacks:        base.Fallbacks,
		ExtraParams:      base.ExtraParams,

		PromptCacheKey:     handlerReq.PromptCacheKey,
		PromptCacheOptions: handlerReq.PromptCacheOptions,
	}, false, nil
}

// readDecisionMultipart reads a multipart decision request: the JSON in its "request"
// part replaces the body, so it decodes exactly as a JSON request does, and the file
// parts are returned for attachDecisionFiles. A JSON request returns no files.
func readDecisionMultipart(ctx *fasthttp.RequestCtx) (map[string][]byte, error) {
	boundary := ctx.Request.Header.MultipartFormBoundary()
	if len(boundary) == 0 {
		return nil, nil
	}
	request, files, err := lib.ReadMultipartRequest(ctx.Request.Body(), string(boundary))
	if err != nil {
		return nil, err
	}
	ctx.Request.SetBody(request)
	ctx.Request.Header.SetContentType("application/json")
	return files, nil
}

// attachDecisionFiles gives each part that names a file part, an image sent by
// reference or an input_file, the bytes of the file part its name points at, so a
// large file arrives as raw bytes rather than base64 in the JSON. files is nil for a
// JSON request, where no part can name a file. Only what the request cannot be built
// from is rejected, each a 400 Typesafe's own multipart rules also give: a name with
// no file part, two parts naming one file, and a file part no part names. An image's
// file part takes precedence over its data; an input_file sends its bytes one way
// only, so naming a file part as well as sending data or a url is rejected.
func attachDecisionFiles(input *schemas.DecisionInput, files map[string][]byte) error {
	used := make(map[string]string, len(files))
	for m := range input.Messages {
		parts := input.Messages[m].Content.Parts
		for i := range parts {
			part := &parts[i]
			if part.Name == nil {
				continue
			}
			var label string
			switch {
			case part.IsAsset():
				label = fmt.Sprintf("input_image part %q", *part.ID)
			case part.Type == schemas.DecisionInputPartTypeFile:
				label = "input_file part"
				if part.Data.File != nil || part.URL != nil {
					return fmt.Errorf("input_file part names file part %q and also sends data or url; send its bytes one way", *part.Name)
				}
			default:
				continue
			}
			if files == nil {
				return fmt.Errorf("%s names file part %q, which needs a multipart request", label, *part.Name)
			}
			data, ok := files[*part.Name]
			if !ok {
				return fmt.Errorf("%s names part %q, which the request does not carry", label, *part.Name)
			}
			if other, taken := used[*part.Name]; taken {
				return fmt.Errorf("%s and %s both name part %q", other, label, *part.Name)
			}
			used[*part.Name] = label
			part.Data.File = data
		}
	}
	for name := range files {
		if _, ok := used[name]; !ok {
			return fmt.Errorf("multipart part %q is not named by any input_image or input_file part", name)
		}
	}
	return nil
}

// prepareDecisionMapFormRequest prepares a BifrostDecisionRequest from a
// map-form body: the state becomes the input and the questions are normalized
// through the Typesafe converter.
func prepareDecisionMapFormRequest(ctx *fasthttp.RequestCtx, config *lib.Config) (*schemas.BifrostDecisionRequest, error) {
	req, base, err := prepareRequest[DecisionMapFormRequest](ctx, config, decisionMapFormKnownFields)
	if err != nil {
		return nil, err
	}
	// An explicit null state is SDK-valid and forwarded; only an absent key is
	// rejected here.
	if req.State == nil && !gjson.GetBytes(ctx.PostBody(), "state").Exists() {
		return nil, fmt.Errorf("state is required for decision")
	}
	if len(req.Questions) == 0 {
		return nil, fmt.Errorf("questions are required for decision")
	}
	questions, err := typesafe.ToBifrostDecisionQuestions(req.Questions)
	if err != nil {
		return nil, err
	}
	return &schemas.BifrostDecisionRequest{
		Provider:    base.Provider,
		Model:       base.ModelName,
		Input:       typesafe.ToBifrostDecisionInput(req.State),
		Questions:   questions,
		Fallbacks:   base.Fallbacks,
		ExtraParams: base.ExtraParams,
	}, nil
}

// evaluation handles POST /v1/decisions - Process decision requests. A
// deprecated map-form request is answered in the map form.
func (h *CompletionHandler) evaluation(ctx *fasthttp.RequestCtx) {
	bifrostDecisionReq, mapForm, err := prepareDecisionRequest(ctx, h.config)
	if err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}

	// Convert context
	bifrostCtx, cancel := lib.ConvertToBifrostContext(ctx, h.config)
	defer cancel()
	if bifrostCtx == nil {
		SendError(ctx, fasthttp.StatusBadRequest, "Failed to convert context")
		return
	}

	resp, bifrostErr := h.client.DecisionRequest(bifrostCtx, bifrostDecisionReq)
	if bifrostErr != nil {
		forwardProviderHeadersFromContext(ctx, bifrostCtx)
		SendBifrostError(ctx, bifrostErr)
		return
	}

	if resp != nil {
		lib.ApplyBifrostResponseHeaders(ctx, bifrostCtx, resp.ExtraFields)
	}

	if streamLargeResponseIfActive(ctx, bifrostCtx) {
		return
	}
	// Send successful response
	if mapForm {
		SendJSON(ctx, toDecisionMapFormResponse(resp))
		return
	}
	SendJSON(ctx, resp)
}

// DecisionMapFormResponse is the response to a map-form request: answers keyed
// by question name.
type DecisionMapFormResponse struct {
	ID          string                             `json:"id,omitempty"`
	Model       string                             `json:"model"`
	Answers     map[string]DecisionMapAnswer       `json:"answers"`
	Usage       *schemas.BifrostLLMUsage           `json:"usage,omitempty"`
	ExtraFields schemas.BifrostResponseExtraFields `json:"extra_fields"`

	// Laya-specific fields
	Routing json.RawMessage `json:"routing,omitempty"`
}

// DecisionMapAnswer is one answer of a map-form response. Value is the noul
// probability, the chosen option, or the score; a refusal has no value.
type DecisionMapAnswer struct {
	Kind          string             `json:"kind"`
	Value         interface{}        `json:"value"`
	Confidence    *float64           `json:"confidence,omitempty"`
	Probabilities map[string]float64 `json:"probabilities,omitempty"`
	Legend        map[string]any     `json:"legend,omitempty"`

	// Laya-specific fields
	AnswerConfidence    *float64        `json:"answer_confidence,omitempty"`
	Action              json.RawMessage `json:"action,omitempty"`
	Abstention          *string         `json:"abstention,omitempty"`
	AbstentionThreshold *float64        `json:"abstention_threshold,omitempty"`
	LowConfidence       *bool           `json:"low_confidence,omitempty"`
}

// toDecisionMapFormResponse renders a normalized response in the map form,
// through Typesafe's answer shape: each answer's noul, choice, or score
// becomes its value.
func toDecisionMapFormResponse(resp *schemas.BifrostDecisionResponse) *DecisionMapFormResponse {
	if resp == nil {
		return nil
	}
	answers := make(map[string]DecisionMapAnswer, len(resp.Answers))
	for name, native := range typesafe.ToTypesafeAnswers(resp.Answers) {
		answer := DecisionMapAnswer{
			Kind:                native.Type,
			Confidence:          native.Confidence,
			Probabilities:       native.Probabilities,
			Legend:              native.Legend,
			AnswerConfidence:    native.AnswerConfidence,
			Action:              native.Action,
			Abstention:          native.Abstention,
			AbstentionThreshold: native.AbstentionThreshold,
			LowConfidence:       native.LowConfidence,
		}
		switch {
		case native.Noul != nil:
			answer.Value = *native.Noul
		case native.Choice != nil:
			answer.Value = *native.Choice
		case native.Score != nil:
			answer.Value = *native.Score
		case native.Box != nil:
			answer.Value = *native.Box
		}
		answers[name] = answer
	}
	return &DecisionMapFormResponse{
		ID:          resp.ID,
		Model:       resp.Model,
		Answers:     answers,
		Usage:       resp.Usage,
		ExtraFields: resp.ExtraFields,
		Routing:     resp.Routing,
	}
}

// prepareOCRRequest prepares a BifrostOCRRequest from the HTTP request body
func prepareOCRRequest(ctx *fasthttp.RequestCtx, config *lib.Config) (*OCRHandlerRequest, *schemas.BifrostOCRRequest, error) {
	req, base, err := prepareRequest[OCRHandlerRequest](ctx, config, ocrParamsKnownFields)
	if err != nil {
		return nil, nil, err
	}
	if req.Document.Type == "" {
		return nil, nil, fmt.Errorf("document type is required for ocr")
	}
	if req.Document.Type == schemas.OCRDocumentTypeDocumentURL && (req.Document.DocumentURL == nil || *req.Document.DocumentURL == "") {
		return nil, nil, fmt.Errorf("document_url is required when document type is document_url")
	}
	if req.Document.Type == schemas.OCRDocumentTypeImageURL && (req.Document.ImageURL == nil || *req.Document.ImageURL == "") {
		return nil, nil, fmt.Errorf("image_url is required when document type is image_url")
	}
	if req.OCRParameters == nil {
		req.OCRParameters = &schemas.OCRParameters{}
	}
	req.OCRParameters.ExtraParams = base.ExtraParams
	return req, &schemas.BifrostOCRRequest{
		Provider:  base.Provider,
		Model:     base.ModelName,
		ID:        req.ID,
		Document:  req.Document,
		Params:    req.OCRParameters,
		Fallbacks: base.Fallbacks,
	}, nil
}

// ocr handles POST /v1/ocr - Process OCR requests
func (h *CompletionHandler) ocr(ctx *fasthttp.RequestCtx) {
	_, bifrostOCRReq, err := prepareOCRRequest(ctx, h.config)
	if err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}

	// Convert context
	bifrostCtx, cancel := lib.ConvertToBifrostContext(ctx, h.config)
	defer cancel()
	if bifrostCtx == nil {
		SendError(ctx, fasthttp.StatusBadRequest, "Failed to convert context")
		return
	}

	resp, bifrostErr := h.client.OCRRequest(bifrostCtx, bifrostOCRReq)
	if bifrostErr != nil {
		forwardProviderHeadersFromContext(ctx, bifrostCtx)
		SendBifrostError(ctx, bifrostErr)
		return
	}

	if resp != nil {
		lib.ApplyBifrostResponseHeaders(ctx, bifrostCtx, resp.ExtraFields)
	}

	if streamLargeResponseIfActive(ctx, bifrostCtx) {
		return
	}
	// Send successful response
	SendJSON(ctx, resp)
}

// prepareSpeechRequest prepares a BifrostSpeechRequest from the HTTP request body
func prepareSpeechRequest(ctx *fasthttp.RequestCtx, config *lib.Config) (*SpeechRequest, *schemas.BifrostSpeechRequest, error) {
	req, base, err := prepareRequest[SpeechRequest](ctx, config, speechParamsKnownFields)
	if err != nil {
		return nil, nil, err
	}
	if req.SpeechInput == nil || req.SpeechInput.Input == "" {
		return nil, nil, fmt.Errorf("input is required for speech completion")
	}
	// Voice is required for text-to-speech, but the transport layer cannot resolve
	// virtual-key aliases, so it cannot distinguish a voice-less ElevenLabs
	// sound-effect model (eleven_text_to_sound_*, including aliases that resolve to
	// one) from a text-to-speech model that simply omitted its voice. A name-based
	// check here (IsElevenlabsSoundModel(base.ModelName)) matches only literal
	// model ids, so an alias like "my-sfx" → "eleven_text_to_sound_v2" would be
	// wrongly rejected before reaching the provider. For ElevenLabs we therefore
	// defer the voice check to ElevenlabsProvider.Speech, which runs after alias
	// resolution: it routes sound models to /v1/sound-generation and still rejects
	// voice-less text-to-speech with "voice parameter is required". Every other
	// provider keeps the original handler-level 400, so TTS behavior is unchanged.
	if base.Provider != schemas.Elevenlabs {
		if req.SpeechParameters == nil || req.VoiceConfig == nil || (req.VoiceConfig.Voice == nil && len(req.VoiceConfig.MultiVoiceConfig) == 0) {
			return nil, nil, fmt.Errorf("voice is required for speech completion")
		}
	}
	if req.SpeechParameters == nil {
		req.SpeechParameters = &schemas.SpeechParameters{}
	}
	req.SpeechParameters.ExtraParams = base.ExtraParams
	return req, &schemas.BifrostSpeechRequest{
		Provider:  base.Provider,
		Model:     base.ModelName,
		Input:     req.SpeechInput,
		Params:    req.SpeechParameters,
		Fallbacks: base.Fallbacks,
	}, nil
}

// speech handles POST /v1/audio/speech - Process speech completion requests.
// ElevenLabs sound-effect models (e.g. "eleven_text_to_sound_v2") also flow
// through here; the provider routes them to /v1/sound-generation by model id,
// so they reuse the speech request type and virtual-key governance unchanged.
func (h *CompletionHandler) speech(ctx *fasthttp.RequestCtx) {
	req, bifrostSpeechReq, err := prepareSpeechRequest(ctx, h.config)
	if err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}
	// Filename tracks the requested audio format (prepareSpeechRequest guarantees
	// req.SpeechParameters is non-nil, so ResponseFormat is safe to read here).
	attachmentFilename := lib.SpeechAttachmentFilename(req.ResponseFormat)

	bifrostCtx, cancel := lib.ConvertToBifrostContext(ctx, h.config)
	if bifrostCtx == nil {
		SendError(ctx, fasthttp.StatusBadRequest, "Failed to convert context")
		return
	}

	if req.StreamFormat != nil && *req.StreamFormat == "sse" {
		h.handleStreamingSpeech(ctx, bifrostSpeechReq, bifrostCtx, cancel)
		return
	}

	defer cancel() // Ensure cleanup on function exit

	resp, bifrostErr := h.client.SpeechRequest(bifrostCtx, bifrostSpeechReq)
	if bifrostErr != nil {
		forwardProviderHeadersFromContext(ctx, bifrostCtx)
		SendBifrostError(ctx, bifrostErr)
		return
	}

	// Preserve the attachment header through the large-response shortcut; the
	// normal binary path sets this explicitly after the stream check.
	if !(bifrostSpeechReq.Provider == schemas.Elevenlabs && req.WithTimestamps != nil && *req.WithTimestamps) {
		bifrostCtx.SetValue(schemas.BifrostContextKeyLargeResponseContentDisposition, "attachment; filename="+attachmentFilename)
	}

	if resp != nil {
		lib.ApplyBifrostResponseHeaders(ctx, bifrostCtx, resp.ExtraFields)
	}

	if streamLargeResponseIfActive(ctx, bifrostCtx) {
		return
	}

	// Send successful response
	// When with_timestamps is true, Elevenlabs returns base64 encoded audio
	hasTimestamps := req.WithTimestamps != nil && *req.WithTimestamps

	if bifrostSpeechReq.Provider == schemas.Elevenlabs && hasTimestamps {
		ctx.Response.Header.Set("Content-Type", "application/json")
		SendJSON(ctx, resp)
		return
	}

	if resp.Audio == nil {
		SendError(ctx, fasthttp.StatusBadRequest, "Speech response is missing audio data")
		return
	}

	ctx.Response.Header.Set("Content-Type", lib.SpeechContentType(req.ResponseFormat, resp.Audio))
	ctx.Response.Header.Set("Content-Disposition", "attachment; filename="+attachmentFilename)
	ctx.Response.Header.Set("Content-Length", strconv.Itoa(len(resp.Audio)))
	ctx.Response.SetBody(resp.Audio)
}

// prepareTranscriptionRequest prepares a BifrostTranscriptionRequest from a multipart form.
// Returns the request, whether streaming was requested, and any error.
func prepareTranscriptionRequest(ctx *fasthttp.RequestCtx, config *lib.Config) (*schemas.BifrostTranscriptionRequest, bool, error) {
	form, err := ctx.MultipartForm()
	if err != nil {
		return nil, false, fmt.Errorf("failed to parse multipart form: %v", err)
	}
	modelValues := form.Value["model"]
	if len(modelValues) == 0 || modelValues[0] == "" {
		return nil, false, fmt.Errorf("model is required")
	}
	provider, modelName, err := resolveModelAndProvider(ctx, config, modelValues[0])
	if err != nil {
		return nil, false, err
	}
	fileHeaders := form.File["file"]
	if len(fileHeaders) == 0 {
		return nil, false, fmt.Errorf("file is required")
	}
	fileHeader := fileHeaders[0]
	file, err := fileHeader.Open()
	if err != nil {
		return nil, false, fmt.Errorf("failed to open uploaded file: %v", err)
	}
	defer file.Close()
	fileData, err := io.ReadAll(file)
	if err != nil {
		return nil, false, fmt.Errorf("failed to read uploaded file: %v", err)
	}
	transcriptionInput := &schemas.TranscriptionInput{
		File:     fileData,
		Filename: fileHeader.Filename,
	}
	transcriptionParams := &schemas.TranscriptionParameters{}
	if languageValues := form.Value["language"]; len(languageValues) > 0 && languageValues[0] != "" {
		transcriptionParams.Language = &languageValues[0]
	}
	if promptValues := form.Value["prompt"]; len(promptValues) > 0 && promptValues[0] != "" {
		transcriptionParams.Prompt = &promptValues[0]
	}
	if responseFormatValues := form.Value["response_format"]; len(responseFormatValues) > 0 && responseFormatValues[0] != "" {
		transcriptionParams.ResponseFormat = &responseFormatValues[0]
	}
	// Repeated "timestamp_granularities[]" fields, matching the OpenAI SDK's encoding and the /openai route.
	if granularityValues := form.Value["timestamp_granularities[]"]; len(granularityValues) > 0 {
		transcriptionParams.TimestampGranularities = granularityValues
	}
	if transcriptionParams.ExtraParams == nil {
		transcriptionParams.ExtraParams = make(map[string]interface{})
	}
	for key, value := range form.Value {
		if len(value) > 0 && value[0] != "" && !transcriptionParamsKnownFields[key] {
			transcriptionParams.ExtraParams[key] = value[0]
		}
	}
	stream := false
	if streamValues := form.Value["stream"]; len(streamValues) > 0 && streamValues[0] == "true" {
		stream = true
	}
	fallbacks, err := parseFallbacks(form.Value["fallbacks"])
	if err != nil {
		return nil, false, err
	}
	bifrostTranscriptionReq := &schemas.BifrostTranscriptionRequest{
		Model:     modelName,
		Provider:  schemas.ModelProvider(provider),
		Input:     transcriptionInput,
		Params:    transcriptionParams,
		Fallbacks: fallbacks,
	}
	return bifrostTranscriptionReq, stream, nil
}

// transcription handles POST /v1/audio/transcriptions - Process transcription requests
func (h *CompletionHandler) transcription(ctx *fasthttp.RequestCtx) {
	bifrostTranscriptionReq, stream, err := prepareTranscriptionRequest(ctx, h.config)
	if err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}

	bifrostCtx, cancel := lib.ConvertToBifrostContext(ctx, h.config)
	if bifrostCtx == nil {
		SendError(ctx, fasthttp.StatusBadRequest, "Failed to convert context")
		return
	}

	if stream {
		h.handleStreamingTranscriptionRequest(ctx, bifrostTranscriptionReq, bifrostCtx, cancel)
		return
	}

	defer cancel()

	resp, bifrostErr := h.client.TranscriptionRequest(bifrostCtx, bifrostTranscriptionReq)

	// Handle response
	if bifrostErr != nil {
		forwardProviderHeadersFromContext(ctx, bifrostCtx)
		SendBifrostError(ctx, bifrostErr)
		return
	}

	if resp != nil {
		lib.ApplyBifrostResponseHeaders(ctx, bifrostCtx, resp.ExtraFields)
	}
	if streamLargeResponseIfActive(ctx, bifrostCtx) {
		return
	}
	// Send successful response
	SendJSON(ctx, resp)
}

// countTokens handles POST /v1/responses/input_tokens - Process count tokens requests
func (h *CompletionHandler) countTokens(ctx *fasthttp.RequestCtx) {
	_, bifrostResponsesReq, err := prepareResponsesRequest(ctx, h.config)
	if err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}

	bifrostCtx, cancel := lib.ConvertToBifrostContext(ctx, h.config)
	if bifrostCtx == nil {
		SendError(ctx, fasthttp.StatusBadRequest, "Failed to convert context")
		return
	}
	defer cancel()

	response, bifrostErr := h.client.CountTokensRequest(bifrostCtx, bifrostResponsesReq)
	if bifrostErr != nil {
		forwardProviderHeadersFromContext(ctx, bifrostCtx)
		SendBifrostError(ctx, bifrostErr)
		return
	}

	lib.ApplyBifrostResponseHeaders(ctx, bifrostCtx, response.ExtraFields)
	// Send successful response
	if streamLargeResponseIfActive(ctx, bifrostCtx) {
		return
	}
	SendJSON(ctx, response)
}

func responsesLifecycleProviderFromQuery(ctx *fasthttp.RequestCtx) schemas.ModelProvider {
	p := schemas.ModelProvider(string(ctx.QueryArgs().Peek("provider")))
	if p == "" {
		return schemas.OpenAI
	}
	return p
}

// prepareCompactionRequest prepares a BifrostCompactionRequest from the HTTP request body
func prepareCompactionRequest(ctx *fasthttp.RequestCtx, config *lib.Config) (*CompactionHTTPRequest, *schemas.BifrostCompactionRequest, error) {
	req, base, err := prepareRequest[CompactionHTTPRequest](ctx, config, compactionParamsKnownFields)
	if err != nil {
		return nil, nil, err
	}

	if len(req.Input.ResponsesRequestInputArray) == 0 && req.Input.ResponsesRequestInputStr == nil && req.PreviousResponseID == nil {
		return nil, nil, fmt.Errorf("input or previous_response_id is required for compaction")
	}

	input := req.Input.ResponsesRequestInputArray
	if input == nil && req.Input.ResponsesRequestInputStr != nil {
		input = []schemas.ResponsesMessage{
			{
				Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
				Content: &schemas.ResponsesMessageContent{ContentStr: req.Input.ResponsesRequestInputStr},
			},
		}
	}

	return req, &schemas.BifrostCompactionRequest{
		Provider:             base.Provider,
		Model:                base.ModelName,
		Input:                input,
		Instructions:         req.Instructions,
		PreviousResponseID:   req.PreviousResponseID,
		PromptCacheKey:       req.PromptCacheKey,
		PromptCacheRetention: req.PromptCacheRetention,
		ServiceTier:          req.ServiceTier,
		Fallbacks:            base.Fallbacks,
		ExtraParams:          base.ExtraParams,
	}, nil
}

// responsesRetrieve handles GET /v1/responses/{response_id}.
func (h *CompletionHandler) responsesRetrieve(ctx *fasthttp.RequestCtx) {
	responseID, ok := ctx.UserValue("response_id").(string)
	if !ok || responseID == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "response_id is required")
		return
	}
	bifrostReq := &schemas.BifrostResponsesRetrieveRequest{
		Provider:   responsesLifecycleProviderFromQuery(ctx),
		ResponseID: responseID,
	}
	ctx.QueryArgs().VisitAll(func(key, value []byte) {
		switch string(key) {
		case "include":
			bifrostReq.Include = append(bifrostReq.Include, string(value))
		}
	})
	if raw := ctx.QueryArgs().Peek("starting_after"); len(raw) > 0 {
		n, err := strconv.Atoi(string(raw))
		if err != nil {
			SendError(ctx, fasthttp.StatusBadRequest, "starting_after must be an integer")
			return
		}
		bifrostReq.StartingAfter = schemas.Ptr(n)
	}
	if raw := ctx.QueryArgs().Peek("include_obfuscation"); len(raw) > 0 {
		b, err := strconv.ParseBool(string(raw))
		if err != nil {
			SendError(ctx, fasthttp.StatusBadRequest, "include_obfuscation must be a boolean")
			return
		}
		bifrostReq.IncludeObfuscation = &b
	}
	streaming := false
	if raw := ctx.QueryArgs().Peek("stream"); len(raw) > 0 {
		b, err := strconv.ParseBool(string(raw))
		if err != nil {
			SendError(ctx, fasthttp.StatusBadRequest, "stream must be a boolean")
			return
		}
		bifrostReq.Stream = &b
		streaming = b
	}
	bifrostCtx, cancel := lib.ConvertToBifrostContext(ctx, h.config)
	if bifrostCtx == nil {
		SendError(ctx, fasthttp.StatusBadRequest, "Failed to convert context")
		return
	}
	if streaming {
		h.handleStreamingResponsesRetrieve(ctx, bifrostReq, bifrostCtx, cancel)
		return
	}
	defer cancel()
	resp, bifrostErr := h.client.ResponsesRetrieveRequest(bifrostCtx, bifrostReq)
	if bifrostErr != nil {
		forwardProviderHeadersFromContext(ctx, bifrostCtx)
		SendBifrostError(ctx, bifrostErr)
		return
	}
	if resp != nil {
		lib.ApplyBifrostResponseHeaders(ctx, bifrostCtx, resp.ExtraFields)
	}
	if streamLargeResponseIfActive(ctx, bifrostCtx) {
		return
	}
	SendJSON(ctx, resp)
}

// compaction handles POST /v1/responses/compact - Compact a conversation context window
func (h *CompletionHandler) compaction(ctx *fasthttp.RequestCtx) {
	_, bifrostCompactionReq, err := prepareCompactionRequest(ctx, h.config)
	if err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}

	bifrostCtx, cancel := lib.ConvertToBifrostContext(ctx, h.config)
	defer cancel()
	if bifrostCtx == nil {
		SendError(ctx, fasthttp.StatusBadRequest, "Failed to convert context")
		return
	}

	response, bifrostErr := h.client.CompactionRequest(bifrostCtx, bifrostCompactionReq)
	if bifrostErr != nil {
		forwardProviderHeadersFromContext(ctx, bifrostCtx)
		SendBifrostError(ctx, bifrostErr)
		return
	}

	if response != nil {
		lib.ApplyBifrostResponseHeaders(ctx, bifrostCtx, response.ExtraFields)
	}
	if streamLargeResponseIfActive(ctx, bifrostCtx) {
		return
	}
	SendJSON(ctx, response)
}

// responsesDelete handles DELETE /v1/responses/{response_id}.
func (h *CompletionHandler) responsesDelete(ctx *fasthttp.RequestCtx) {
	responseID, ok := ctx.UserValue("response_id").(string)
	if !ok || responseID == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "response_id is required")
		return
	}
	bifrostReq := &schemas.BifrostResponsesDeleteRequest{
		Provider:   responsesLifecycleProviderFromQuery(ctx),
		ResponseID: responseID,
	}
	bifrostCtx, cancel := lib.ConvertToBifrostContext(ctx, h.config)
	defer cancel()
	if bifrostCtx == nil {
		SendError(ctx, fasthttp.StatusBadRequest, "Failed to convert context")
		return
	}
	resp, bifrostErr := h.client.ResponsesDeleteRequest(bifrostCtx, bifrostReq)
	if bifrostErr != nil {
		forwardProviderHeadersFromContext(ctx, bifrostCtx)
		SendBifrostError(ctx, bifrostErr)
		return
	}
	if resp != nil {
		lib.ApplyBifrostResponseHeaders(ctx, bifrostCtx, resp.ExtraFields)
	}
	if streamLargeResponseIfActive(ctx, bifrostCtx) {
		return
	}
	SendJSON(ctx, resp)
}

// responsesCancel handles POST /v1/responses/{response_id}/cancel.
func (h *CompletionHandler) responsesCancel(ctx *fasthttp.RequestCtx) {
	responseID, ok := ctx.UserValue("response_id").(string)
	if !ok || responseID == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "response_id is required")
		return
	}
	bifrostReq := &schemas.BifrostResponsesCancelRequest{
		Provider:   responsesLifecycleProviderFromQuery(ctx),
		ResponseID: responseID,
	}
	bifrostCtx, cancel := lib.ConvertToBifrostContext(ctx, h.config)
	defer cancel()
	if bifrostCtx == nil {
		SendError(ctx, fasthttp.StatusBadRequest, "Failed to convert context")
		return
	}
	resp, bifrostErr := h.client.ResponsesCancelRequest(bifrostCtx, bifrostReq)
	if bifrostErr != nil {
		forwardProviderHeadersFromContext(ctx, bifrostCtx)
		SendBifrostError(ctx, bifrostErr)
		return
	}
	if resp != nil {
		lib.ApplyBifrostResponseHeaders(ctx, bifrostCtx, resp.ExtraFields)
	}
	if streamLargeResponseIfActive(ctx, bifrostCtx) {
		return
	}
	SendJSON(ctx, resp)
}

// responsesInputItems handles GET /v1/responses/{response_id}/input_items.
func (h *CompletionHandler) responsesInputItems(ctx *fasthttp.RequestCtx) {
	responseID, ok := ctx.UserValue("response_id").(string)
	if !ok || responseID == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "response_id is required")
		return
	}
	bifrostReq := &schemas.BifrostResponsesInputItemsRequest{
		Provider:   responsesLifecycleProviderFromQuery(ctx),
		ResponseID: responseID,
	}
	ctx.QueryArgs().VisitAll(func(key, value []byte) {
		switch string(key) {
		case "after":
			bifrostReq.After = string(value)
		case "include":
			bifrostReq.Include = append(bifrostReq.Include, string(value))
		case "order":
			bifrostReq.Order = string(value)
		}
	})
	if raw := ctx.QueryArgs().Peek("limit"); len(raw) > 0 {
		n, err := strconv.Atoi(string(raw))
		if err != nil {
			SendError(ctx, fasthttp.StatusBadRequest, "limit must be an integer")
			return
		}
		bifrostReq.Limit = schemas.Ptr(n)
	}
	bifrostCtx, cancel := lib.ConvertToBifrostContext(ctx, h.config)
	defer cancel()
	if bifrostCtx == nil {
		SendError(ctx, fasthttp.StatusBadRequest, "Failed to convert context")
		return
	}
	resp, bifrostErr := h.client.ResponsesInputItemsRequest(bifrostCtx, bifrostReq)
	if bifrostErr != nil {
		forwardProviderHeadersFromContext(ctx, bifrostCtx)
		SendBifrostError(ctx, bifrostErr)
		return
	}
	if resp != nil {
		lib.ApplyBifrostResponseHeaders(ctx, bifrostCtx, resp.ExtraFields)
	}
	if streamLargeResponseIfActive(ctx, bifrostCtx) {
		return
	}
	SendJSON(ctx, resp)
}

// handleStreamingTextCompletion handles streaming text completion requests using Server-Sent Events (SSE)
func (h *CompletionHandler) handleStreamingTextCompletion(ctx *fasthttp.RequestCtx, req *schemas.BifrostTextCompletionRequest, bifrostCtx *schemas.BifrostContext, cancel context.CancelFunc) {
	// Use the cancellable context from ConvertToBifrostContext
	// See router.go for detailed explanation of why we need a cancellable context

	getStream := func() (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
		return h.client.TextCompletionStreamRequest(bifrostCtx, req)
	}

	h.handleStreamingResponse(ctx, bifrostCtx, schemas.TextCompletionStreamRequest, getStream, cancel)
}

// handleStreamingChatCompletion handles streaming chat completion requests using Server-Sent Events (SSE)
func (h *CompletionHandler) handleStreamingChatCompletion(ctx *fasthttp.RequestCtx, req *schemas.BifrostChatRequest, bifrostCtx *schemas.BifrostContext, cancel context.CancelFunc) {
	// Use the cancellable context from ConvertToBifrostContext
	// See router.go for detailed explanation of why we need a cancellable context

	getStream := func() (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
		return h.client.ChatCompletionStreamRequest(bifrostCtx, req)
	}

	h.handleStreamingResponse(ctx, bifrostCtx, schemas.ChatCompletionStreamRequest, getStream, cancel)
}

// handleStreamingResponses handles streaming responses requests using Server-Sent Events (SSE)
func (h *CompletionHandler) handleStreamingResponses(ctx *fasthttp.RequestCtx, req *schemas.BifrostResponsesRequest, bifrostCtx *schemas.BifrostContext, cancel context.CancelFunc) {
	// Use the cancellable context from ConvertToBifrostContext
	// See router.go for detailed explanation of why we need a cancellable context

	getStream := func() (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
		return h.client.ResponsesStreamRequest(bifrostCtx, req)
	}

	h.handleStreamingResponse(ctx, bifrostCtx, schemas.ResponsesStreamRequest, getStream, cancel)
}

// handleStreamingResponsesRetrieve handles streaming retrieval of a stored response (GET
// /v1/responses/{id}?stream=true) using Server-Sent Events (SSE).
func (h *CompletionHandler) handleStreamingResponsesRetrieve(ctx *fasthttp.RequestCtx, req *schemas.BifrostResponsesRetrieveRequest, bifrostCtx *schemas.BifrostContext, cancel context.CancelFunc) {
	getStream := func() (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
		return h.client.ResponsesRetrieveStreamRequest(bifrostCtx, req)
	}

	h.handleStreamingResponse(ctx, bifrostCtx, schemas.ResponsesRetrieveStreamRequest, getStream, cancel)
}

// handleStreamingSpeech handles streaming speech requests using Server-Sent Events (SSE)
func (h *CompletionHandler) handleStreamingSpeech(ctx *fasthttp.RequestCtx, req *schemas.BifrostSpeechRequest, bifrostCtx *schemas.BifrostContext, cancel context.CancelFunc) {
	// Use the cancellable context from ConvertToBifrostContext
	// See router.go for detailed explanation of why we need a cancellable context

	getStream := func() (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
		return h.client.SpeechStreamRequest(bifrostCtx, req)
	}

	h.handleStreamingResponse(ctx, bifrostCtx, schemas.SpeechStreamRequest, getStream, cancel)
}

// handleStreamingTranscriptionRequest handles streaming transcription requests using Server-Sent Events (SSE)
func (h *CompletionHandler) handleStreamingTranscriptionRequest(ctx *fasthttp.RequestCtx, req *schemas.BifrostTranscriptionRequest, bifrostCtx *schemas.BifrostContext, cancel context.CancelFunc) {
	// Use the cancellable context from ConvertToBifrostContext
	// See router.go for detailed explanation of why we need a cancellable context

	getStream := func() (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
		return h.client.TranscriptionStreamRequest(bifrostCtx, req)
	}

	h.handleStreamingResponse(ctx, bifrostCtx, schemas.TranscriptionStreamRequest, getStream, cancel)
}

// handleStreamingResponse is a generic function to handle streaming responses using Server-Sent Events (SSE)
// The cancel function is called here only when client disconnects are detected via write errors;
// a client that closes its socket before the first write is caught by the socket watcher started
// in lib.ConvertToBifrostContext. Bifrost handles cleanup internally for normal completion and
// errors, so we only cancel upstream streams when the client has disconnected.
func (h *CompletionHandler) handleStreamingResponse(ctx *fasthttp.RequestCtx, bifrostCtx *schemas.BifrostContext, requestType schemas.RequestType, getStream func() (chan *schemas.BifrostStreamChunk, *schemas.BifrostError), cancel context.CancelFunc) {
	// Get the streaming channel — called BEFORE setting SSE headers so that
	// provider errors return proper HTTP status codes + JSON content type.
	stream, bifrostErr := getStream()
	if bifrostErr != nil {
		cancel()
		forwardProviderHeadersFromContext(ctx, bifrostCtx)
		SendBifrostError(ctx, bifrostErr)
		return
	}

	// SSE headers set only after successful stream setup
	ctx.SetContentType("text/event-stream")
	ctx.Response.Header.Set("Cache-Control", "no-cache")
	ctx.Response.Header.Set("Connection", "keep-alive")

	// Forward provider response headers stored in context by streaming handlers
	if headers, ok := bifrostCtx.Value(schemas.BifrostContextKeyProviderResponseHeaders).(map[string]string); ok {
		lib.ForwardProviderResponseHeaders(ctx, headers)
	}

	// Routed-identity headers from the context snapshot — routing is final once
	// the stream channel is returned, before any chunk arrives.
	lib.ApplyBifrostStreamResponseHeaders(ctx, bifrostCtx, requestType)
	// Read once on the handler goroutine: in headers mode every chunk drops extra_fields.
	stripExtraFields := lib.ExtraFieldsInHeaders(ctx)

	// Signal to tracing middleware that trace completion should be deferred
	// The streaming callback will complete the trace after the stream ends
	ctx.SetUserValue(schemas.BifrostContextKeyDeferTraceCompletion, true)

	// Pre-allocate atomic.Value slot for the transport post-hook completer.
	// TransportInterceptorMiddleware stores the completer into this slot after next(ctx)
	// returns. The goroutine reads from the closure-captured pointer, avoiding any ctx
	// access after the handler returns (fasthttp recycles RequestCtx).
	var completerSlot atomic.Value
	ctx.SetUserValue(schemas.BifrostContextKeyTransportPostHookCompleter, &completerSlot)

	// Get the trace completer function for use in the streaming callback.
	// Signature: func([]schemas.PluginLogEntry) — accepts transport plugin logs so it
	// never needs to read from ctx.UserValue (ctx may be recycled).
	traceCompleter, _ := ctx.UserValue(schemas.BifrostContextKeyTraceCompleter).(func([]schemas.PluginLogEntry))

	// Get stream chunk interceptor for plugin hooks
	interceptor := h.config.GetStreamChunkInterceptor()
	var httpReq *schemas.HTTPRequest
	if interceptor != nil {
		httpReq = lib.BuildHTTPRequestFromFastHTTP(ctx)
	}
	// Use SSEStreamReader to bypass fasthttp's internal pipe (fasthttputil.PipeConns)
	// which batches multiple SSE events into single TCP segments.
	// Each event is delivered individually via a channel, ensuring one HTTP chunk per event.
	reader := lib.NewSSEStreamReader()
	ctx.Response.SetBodyStream(reader, -1)

	// Producer goroutine: processes the stream channel, formats SSE events, sends to reader
	go func() {
		var transportLogs []schemas.PluginLogEntry
		// Per-chunk transport-goroutine costs, stamped onto the root span at stream end so
		// the overhead breakdown attributes the outbound relay (chunk marshal = transport
		// CPU -> "convertor.stream-out"; client socket write -> "stream-client-write")
		// instead of folding it into the residual bucket. Mirrors integrations/router.go.
		var streamTransportCPUNs, streamClientWriteNs int64
		completerRan := false
		// runCompleter invokes the transport post-hook completer at most once.
		// sendSSEOnError=true emits plugin errors as SSE "event: error" frames so the
		// client sees them (happy path, before [DONE]); =false logs server-side only
		// (early-return / defer fallback, after stream termination).
		runCompleter := func(sendSSEOnError bool) {
			if completerRan {
				return
			}
			// Bounded wait for TransportInterceptorMiddleware to publish the completer.
			// It calls slot.Store after next(ctx) returns, which races with this goroutine
			// on fast/empty streams. 100ms is ample — the store runs a few instructions
			// after the handler returns.
			var loaded any
			deadline := time.Now().Add(100 * time.Millisecond)
			for {
				if loaded = completerSlot.Load(); loaded != nil {
					break
				}
				if time.Now().After(deadline) {
					break
				}
				time.Sleep(time.Millisecond)
			}
			if loaded == nil {
				return
			}
			postHookCompleter, ok := loaded.(func() ([]schemas.PluginLogEntry, error))
			if !ok {
				return
			}
			completerRan = true
			logs, err := postHookCompleter()
			if err != nil {
				if sendSSEOnError {
					errorJSON, marshalErr := sonic.Marshal(map[string]string{"error": err.Error()})
					if marshalErr == nil {
						reader.SendError(errorJSON)
					}
				} else {
					logger.Warn("transport post-hook failed after stream terminated: %v", err)
				}
			}
			transportLogs = logs
		}

		// Client-disconnect detection is otherwise purely reactive: cancel() only fires when
		// a downstream SendEvent write actually fails, which only happens when this loop
		// attempts one. If the upstream provider delivers its whole response in a few
		// large/fast chunks, this loop may never attempt another write during the window
		// where the client has already disconnected, so the disconnect goes undetected and
		// the request logs as a false success (observed live: Vertex's streamGenerateContent
		// delivers fewer, larger deltas than direct Gemini for the same prompt, giving the
		// write-failure detector too few chances to fire before the stream finished).
		// A periodic no-op heartbeat forces an extra write attempt during otherwise-idle
		// gaps, closing that window without touching fasthttp's connection internals.
		heartbeatDone, heartbeatExited := lib.StartSSEHeartbeat(lib.DefaultSSEHeartbeatInterval, reader.SendHeartbeat, cancel)

		defer func() {
			// Must run before reader.Done(): closing eventCh while the heartbeat goroutine
			// could still be mid-send on it panics ("send on closed channel"). See
			// lib.StopSSEHeartbeat's doc for the full ordering rationale.
			lib.StopSSEHeartbeat(reader, heartbeatDone, heartbeatExited)
			schemas.ReleaseHTTPRequest(httpReq)
			// Stamp the outbound relay costs onto the root span before the trace completes
			// below (traceCompleter), so they reach the overhead breakdown. Runs on every
			// exit path (normal end, client disconnect, interceptor error).
			bifrostCtx.StampStreamTransport(time.Duration(streamTransportCPUNs), time.Duration(streamClientWriteNs))
			// Fallback: on early-return paths (client disconnect, interceptor error)
			// we never reached the pre-[DONE] invocation, so run it now. Any error is
			// logged server-side only — the stream is already closing.
			lib.RunRecovered("stream transport post-hook completer", func() { runCompleter(false) })
			// Safe now: the heartbeat goroutine has fully exited (waited on above), so no
			// other goroutine can be mid-send on eventCh when this closes it. Closing it
			// while a send was still in flight would panic ("send on closed channel").
			reader.Done()
			// Complete the trace after streaming finishes, passing transport plugin logs.
			// This ensures all spans (including llm.call) are properly ended before the trace is sent to OTEL.
			if traceCompleter != nil {
				lib.RunRecovered("stream trace completer", func() { traceCompleter(transportLogs) })
			}
		}()
		// Registered after the teardown above so it runs first: a panic while converting a
		// chunk is logged, an error frame goes to the client, upstream is cancelled and
		// drained, then the teardown closes the stream.
		defer lib.RecoverStreamProducer(cancel, stream, func() {
			if errorJSON, err := sonic.Marshal(lib.SanitizeBifrostErrorForClient(lib.StreamProducerPanicError())); err == nil {
				if stripExtraFields {
					errorJSON = lib.StripExtraFields(errorJSON)
				}
				reader.SendError(errorJSON)
			}
		})

		var includeEventType bool
		var skipDoneMarker bool
		// Set once a hard error frame reaches the client. An error frame is a
		// terminal signal in its own right, so appending [DONE] after it would tell
		// a client keyed on the marker that the stream finished normally — the exact
		// ambiguity that let truncated upstream streams look successful (#5546).
		var sawErrorChunk bool

		// Process streaming responses
		for chunk := range stream {
			if chunk == nil {
				continue
			}

			includeEventType = false
			if chunk.BifrostResponsesStreamResponse != nil ||
				chunk.BifrostImageGenerationStreamResponse != nil ||
				(chunk.BifrostError != nil && (chunk.BifrostError.ExtraFields.RequestType == schemas.ResponsesStreamRequest || chunk.BifrostError.ExtraFields.RequestType == schemas.ResponsesRetrieveStreamRequest || chunk.BifrostError.ExtraFields.RequestType == schemas.ImageGenerationStreamRequest || chunk.BifrostError.ExtraFields.RequestType == schemas.ImageEditStreamRequest)) {
				includeEventType = true
			}

			// Image generation streams don't use [DONE] marker
			if chunk.BifrostImageGenerationStreamResponse != nil {
				skipDoneMarker = true
			}

			// Allow plugins to modify/filter the chunk via StreamChunkInterceptor
			if interceptor != nil {
				var err error
				chunk, err = interceptor.InterceptChunk(bifrostCtx, httpReq, chunk)
				if err != nil {
					if chunk == nil {
						var errorPayload interface{} = map[string]string{"error": err.Error()}
						var structuredErr *schemas.StreamInterceptionError
						if errors.As(err, &structuredErr) && structuredErr != nil {
							if sanitized := lib.SanitizeBifrostErrorForClient(structuredErr.BifrostError); sanitized != nil {
								errorPayload = sanitized
							}
						}
						errorJSON, marshalErr := sonic.Marshal(errorPayload)
						if marshalErr != nil {
							cancel() // Payload invalid
							for range stream {
							}
							return
						}
						if stripExtraFields {
							errorJSON = lib.StripExtraFields(errorJSON)
						}
						// Return error event and stop streaming
						reader.SendError(errorJSON)
						cancel()
						for range stream {
						}
						return
					}
					// Else add warn log and continue
					logger.Warn("%v", err)
				}
				if chunk == nil {
					// Skip chunk if plugin wants to skip it
					continue
				}
			}

			// Convert response to JSON (transport-goroutine CPU).
			cpuStart := time.Now()
			chunkJSON, err := sonic.Marshal(chunk)
			if err == nil && stripExtraFields {
				chunkJSON = lib.StripExtraFields(chunkJSON)
			}
			streamTransportCPUNs += time.Since(cpuStart).Nanoseconds()
			if err != nil {
				logger.Warn("Failed to marshal streaming response: %v", err)
				continue
			}

			// Checked after marshalling so a chunk that never reaches the wire does
			// not suppress the marker.
			if chunk.BifrostError != nil {
				sawErrorChunk = true
			}

			// Format and send as SSE data
			var eventType string
			if includeEventType {
				// For responses and image gen API, use OpenAI-compatible format with event line
				if chunk.BifrostResponsesStreamResponse != nil {
					eventType = string(chunk.BifrostResponsesStreamResponse.Type)
				} else if chunk.BifrostImageGenerationStreamResponse != nil {
					eventType = string(chunk.BifrostImageGenerationStreamResponse.Type)
				} else if chunk.BifrostError != nil {
					eventType = string(schemas.ResponsesStreamResponseTypeError)
				}
			}

			writeStart := time.Now()
			sent := reader.SendEvent(eventType, chunkJSON)
			streamClientWriteNs += time.Since(writeStart).Nanoseconds()
			if !sent {
				cancel() // Client disconnected, cancel upstream stream
				// Drain remaining chunks so the provider goroutine's defer
				// (HandleStreamCancellation -> PostLLMHook -> storeOrEnqueueEntry) finishes
				// before our own defer fires traceCompleter. Without this, Inject runs
				// against an empty pendingLogsToInject and the cancellation log is orphaned.
				for range stream {
				}
				return
			}
		}

		// Run the transport post-hook completer BEFORE the terminal [DONE] marker so
		// that any plugin error can still be delivered to the client as an SSE event.
		// Post-hooks emitted after [DONE] reach the wire but most clients stop reading
		// once they see [DONE], so they'd be silently dropped.
		runCompleter(true)

		// A stream that ended on an error frame is already terminated for the client;
		// only a clean run gets the marker. Note this deliberately ignores an error
		// from runCompleter above: that reports a post-processing/plugin failure, not
		// an incomplete stream, so [DONE] remains an accurate statement about the
		// stream data itself.
		if !includeEventType && !skipDoneMarker && !sawErrorChunk {
			// Send the [DONE] marker to indicate the end of the stream (only for non-responses/image-gen APIs)
			if !reader.SendDone() {
				cancel()
				return
			}
		}
		// Note: OpenAI responses API doesn't use [DONE] marker, it ends when the stream closes
		// Stream completed normally, Bifrost handles cleanup internally
		cancel()
	}()
}

// validateAudioFile checks if the file size and format are valid
func (h *CompletionHandler) validateAudioFile(fileHeader *multipart.FileHeader) error {
	// Check file size
	if fileHeader.Size > MaxFileSize {
		return fmt.Errorf("file size exceeds maximum limit of %d MB", MaxFileSize/1024/1024)
	}

	// Get file extension
	ext := strings.ToLower(filepath.Ext(fileHeader.Filename))

	// Check file extension
	validExtensions := map[string]bool{
		".flac": true,
		".mp3":  true,
		".mp4":  true,
		".mpeg": true,
		".mpga": true,
		".m4a":  true,
		".ogg":  true,
		".wav":  true,
		".webm": true,
	}

	if !validExtensions[ext] {
		return fmt.Errorf("unsupported file format: %s. Supported formats: flac, mp3, mp4, mpeg, mpga, m4a, ogg, wav, webm", ext)
	}

	// Open file to check MIME type
	file, err := fileHeader.Open()
	if err != nil {
		return fmt.Errorf("failed to open file: %v", err)
	}
	defer file.Close()

	// Read first 512 bytes for MIME type detection
	buffer := make([]byte, 512)
	_, err = file.Read(buffer)
	if err != nil && err != io.EOF {
		return fmt.Errorf("failed to read file header: %v", err)
	}

	// Check MIME type
	mimeType := http.DetectContentType(buffer)
	validMimeTypes := map[string]bool{
		// Primary MIME types
		AudioMimeMP3:   true, // Covers MP3, MPEG, MPGA
		AudioMimeMP4:   true,
		AudioMimeM4A:   true,
		AudioMimeOGG:   true,
		AudioMimeWAV:   true,
		AudioMimeWEBM:  true,
		AudioMimeFLAC:  true,
		AudioMimeFLAC2: true,

		// Alternative MIME types
		"audio/mpeg3":       true,
		"audio/x-wav":       true,
		"audio/vnd.wave":    true,
		"audio/x-mpeg":      true,
		"audio/x-mpeg3":     true,
		"audio/x-mpg":       true,
		"audio/x-mpegaudio": true,
	}

	if !validMimeTypes[mimeType] {
		return fmt.Errorf("invalid file type: %s. Supported audio formats: flac, mp3, mp4, mpeg, mpga, m4a, ogg, wav, webm", mimeType)
	}

	// Reset file pointer for subsequent reads
	_, err = file.Seek(0, 0)
	if err != nil {
		return fmt.Errorf("failed to reset file pointer: %v", err)
	}

	return nil
}

// prepareImageGenerationRequest prepares a BifrostImageGenerationRequest from the HTTP request body
func prepareImageGenerationRequest(ctx *fasthttp.RequestCtx, config *lib.Config) (*ImageGenerationHTTPRequest, *schemas.BifrostImageGenerationRequest, error) {
	req, base, err := prepareRequest[ImageGenerationHTTPRequest](ctx, config, imageGenerationParamsKnownFields)
	if err != nil {
		return nil, nil, err
	}
	if req.ImageGenerationInput == nil || req.Prompt == "" {
		return nil, nil, fmt.Errorf("prompt cannot be empty")
	}
	if req.ImageGenerationParameters == nil {
		req.ImageGenerationParameters = &schemas.ImageGenerationParameters{}
	}
	req.ImageGenerationParameters.ExtraParams = base.ExtraParams
	return req, &schemas.BifrostImageGenerationRequest{
		Provider:  base.Provider,
		Model:     base.ModelName,
		Input:     req.ImageGenerationInput,
		Params:    req.ImageGenerationParameters,
		Fallbacks: base.Fallbacks,
	}, nil
}

// imageGeneration handles POST /v1/images/generations - Processes image generation requests
func (h *CompletionHandler) imageGeneration(ctx *fasthttp.RequestCtx) {
	req, bifrostReq, err := prepareImageGenerationRequest(ctx, h.config)
	if err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}

	bifrostCtx, cancel := lib.ConvertToBifrostContext(ctx, h.config)
	if bifrostCtx == nil {
		cancel()
		SendError(ctx, fasthttp.StatusBadRequest, "Failed to convert context")
		return
	}
	bifrostCtx.SetValue(schemas.BifrostContextKeyPassthroughExtraParams, true)

	// Handle streaming image generation
	if req.BifrostParams.Stream != nil && *req.BifrostParams.Stream {
		h.handleStreamingImageGeneration(ctx, bifrostReq, bifrostCtx, cancel)
		return
	}
	defer cancel()

	// Execute request
	resp, bifrostErr := h.client.ImageGenerationRequest(bifrostCtx, bifrostReq)
	if bifrostErr != nil {
		forwardProviderHeadersFromContext(ctx, bifrostCtx)
		SendBifrostError(ctx, bifrostErr)
		return
	}

	if resp != nil {
		lib.ApplyBifrostResponseHeaders(ctx, bifrostCtx, resp.ExtraFields)
	}
	if streamLargeResponseIfActive(ctx, bifrostCtx) {
		return
	}
	SendJSON(ctx, resp)
}

// handleStreamingImageGeneration handles streaming image generation requests using Server-Sent Events (SSE)
func (h *CompletionHandler) handleStreamingImageGeneration(ctx *fasthttp.RequestCtx, req *schemas.BifrostImageGenerationRequest, bifrostCtx *schemas.BifrostContext, cancel context.CancelFunc) {
	// Use the cancellable context from ConvertToBifrostContext
	// See router.go for detailed explanation of why we need a cancellable context
	// Pass the context directly instead of copying to avoid copying lock values

	getStream := func() (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
		return h.client.ImageGenerationStreamRequest(bifrostCtx, req)
	}

	h.handleStreamingResponse(ctx, bifrostCtx, schemas.ImageGenerationStreamRequest, getStream, cancel)
}

// parseImageEditMultipartForm fills req from an OpenAI-style multipart image edit form. Uploaded
// files and the image_url convenience fields both feed Images; scalars are converted here because
// multipart carries every value as a string.
func parseImageEditMultipartForm(form *multipart.Form, req *ImageEditHTTPRequest) error {
	if modelValues := form.Value["model"]; len(modelValues) > 0 {
		req.Model = modelValues[0]
	}
	var imageFiles []*multipart.FileHeader
	if imageFilesArray := form.File["image[]"]; len(imageFilesArray) > 0 {
		imageFiles = imageFilesArray
	} else if imageFilesSingle := form.File["image"]; len(imageFilesSingle) > 0 {
		imageFiles = imageFilesSingle
	}
	// Providers whose upstream fetches the asset itself (e.g. Runware) accept a URL in place of an
	// upload, which avoids round-tripping large images through the gateway as base64.
	imageURLs := form.Value["image_url[]"]
	if len(imageURLs) == 0 {
		imageURLs = form.Value["image_url"]
	}
	// Uploads keep their leading position so a request that sends no URL is ordered exactly as
	// before: providers treat the first image as the primary one (Runware's seed image, Bedrock's
	// style-transfer base), so the order is part of the contract.
	images := make([]schemas.ImageInput, 0, len(imageFiles)+len(imageURLs))
	for _, fh := range imageFiles {
		f, err := fh.Open()
		if err != nil {
			return fmt.Errorf("failed to open uploaded file: %v", err)
		}
		fileData, err := io.ReadAll(f)
		f.Close()
		if err != nil {
			return fmt.Errorf("failed to read uploaded file: %v", err)
		}
		images = append(images, schemas.ImageInput{Image: fileData})
	}
	for _, imageURL := range imageURLs {
		if imageURL != "" {
			images = append(images, schemas.ImageInput{URL: imageURL})
		}
	}
	prompt := ""
	if promptValues := form.Value["prompt"]; len(promptValues) > 0 && promptValues[0] != "" {
		prompt = promptValues[0]
	}
	req.ImageEditInput = &schemas.ImageEditInput{
		Images: images,
		Prompt: prompt,
	}
	req.ImageEditParameters = &schemas.ImageEditParameters{}
	if typeValues := form.Value["type"]; len(typeValues) > 0 && typeValues[0] != "" {
		req.ImageEditParameters.Type = &typeValues[0]
	}
	if nValues := form.Value["n"]; len(nValues) > 0 && nValues[0] != "" {
		n, err := strconv.Atoi(nValues[0])
		if err != nil {
			return fmt.Errorf("invalid n value: %v", err)
		}
		req.ImageEditParameters.N = &n
	}
	if backgroundValues := form.Value["background"]; len(backgroundValues) > 0 && backgroundValues[0] != "" {
		req.ImageEditParameters.Background = &backgroundValues[0]
	}
	if inputFidelityValues := form.Value["input_fidelity"]; len(inputFidelityValues) > 0 && inputFidelityValues[0] != "" {
		req.ImageEditParameters.InputFidelity = &inputFidelityValues[0]
	}
	if partialImagesValues := form.Value["partial_images"]; len(partialImagesValues) > 0 && partialImagesValues[0] != "" {
		partialImages, err := strconv.Atoi(partialImagesValues[0])
		if err != nil {
			return fmt.Errorf("invalid partial_images value: %v", err)
		}
		req.ImageEditParameters.PartialImages = &partialImages
	}
	if sizeValues := form.Value["size"]; len(sizeValues) > 0 && sizeValues[0] != "" {
		req.ImageEditParameters.Size = &sizeValues[0]
	}
	if qualityValues := form.Value["quality"]; len(qualityValues) > 0 && qualityValues[0] != "" {
		req.ImageEditParameters.Quality = &qualityValues[0]
	}
	if outputFormatValues := form.Value["output_format"]; len(outputFormatValues) > 0 && outputFormatValues[0] != "" {
		req.ImageEditParameters.OutputFormat = &outputFormatValues[0]
	}
	if numInferenceStepsValues := form.Value["num_inference_steps"]; len(numInferenceStepsValues) > 0 && numInferenceStepsValues[0] != "" {
		numInferenceSteps, err := strconv.Atoi(numInferenceStepsValues[0])
		if err != nil {
			return fmt.Errorf("invalid num_inference_steps value: %v", err)
		}
		req.ImageEditParameters.NumInferenceSteps = &numInferenceSteps
	}
	if upscaleFactorValues := form.Value["upscale_factor"]; len(upscaleFactorValues) > 0 && upscaleFactorValues[0] != "" {
		upscaleFactor, err := strconv.Atoi(upscaleFactorValues[0])
		if err != nil {
			return fmt.Errorf("invalid upscale_factor value: %v", err)
		}
		req.ImageEditParameters.UpscaleFactor = &upscaleFactor
	}
	if targetMegapixelsValues := form.Value["target_megapixels"]; len(targetMegapixelsValues) > 0 && targetMegapixelsValues[0] != "" {
		targetMegapixels, err := strconv.Atoi(targetMegapixelsValues[0])
		if err != nil {
			return fmt.Errorf("invalid target_megapixels value: %v", err)
		}
		req.ImageEditParameters.TargetMegapixels = &targetMegapixels
	}
	if seedValues := form.Value["seed"]; len(seedValues) > 0 && seedValues[0] != "" {
		seed, err := strconv.Atoi(seedValues[0])
		if err != nil {
			return fmt.Errorf("invalid seed value: %v", err)
		}
		req.ImageEditParameters.Seed = &seed
	}
	if outputCompressionValues := form.Value["output_compression"]; len(outputCompressionValues) > 0 && outputCompressionValues[0] != "" {
		outputCompression, err := strconv.Atoi(outputCompressionValues[0])
		if err != nil {
			return fmt.Errorf("invalid output_compression value: %v", err)
		}
		req.ImageEditParameters.OutputCompression = &outputCompression
	}
	if negativePromptValues := form.Value["negative_prompt"]; len(negativePromptValues) > 0 && negativePromptValues[0] != "" {
		req.ImageEditParameters.NegativePrompt = &negativePromptValues[0]
	}
	if responseFormatValues := form.Value["response_format"]; len(responseFormatValues) > 0 && responseFormatValues[0] != "" {
		req.ImageEditParameters.ResponseFormat = &responseFormatValues[0]
	}
	if userValues := form.Value["user"]; len(userValues) > 0 && userValues[0] != "" {
		req.ImageEditParameters.User = &userValues[0]
	}
	if maskFiles := form.File["mask"]; len(maskFiles) > 0 {
		maskFile := maskFiles[0]
		f, err := maskFile.Open()
		if err != nil {
			return fmt.Errorf("failed to open mask file: %v", err)
		}
		maskData, err := io.ReadAll(f)
		f.Close()
		if err != nil {
			return fmt.Errorf("failed to read mask file: %v", err)
		}
		req.ImageEditParameters.Mask = maskData
	}
	if fallbackValues := form.Value["fallbacks"]; len(fallbackValues) > 0 {
		req.Fallbacks = fallbackValues
	}
	if streamValues := form.Value["stream"]; len(streamValues) > 0 && streamValues[0] != "" {
		stream := streamValues[0] == "true"
		req.Stream = &stream
	}
	return nil
}

// prepareImageEditRequest builds a BifrostImageEditRequest from either a multipart form (uploaded
// image bytes, matching OpenAI's /v1/images/edits) or a JSON body (images referenced by URL or
// base64 under "images"). JSON is the only form that carries typed provider-native extra params:
// multipart values are always strings, so a nested object or a number reaches the provider with
// its type intact only through the JSON body.
func prepareImageEditRequest(ctx *fasthttp.RequestCtx, config *lib.Config) (*ImageEditHTTPRequest, *schemas.BifrostImageEditRequest, error) {
	var req ImageEditHTTPRequest
	var extraParams map[string]any

	if isMultipartRequest(ctx) {
		form, err := ctx.MultipartForm()
		if err != nil {
			return nil, nil, fmt.Errorf("failed to parse multipart form: %v", err)
		}
		if err := parseImageEditMultipartForm(form, &req); err != nil {
			return nil, nil, err
		}
		extraParams = make(map[string]any)
		for key, value := range form.Value {
			if len(value) > 0 && value[0] != "" && !imageEditParamsKnownFields[key] {
				extraParams[key] = value[0]
			}
		}
	} else {
		if err := sonic.Unmarshal(ctx.PostBody(), &req); err != nil {
			return nil, nil, fmt.Errorf("Invalid request payload")
		}
		ep, epErr := extractExtraParams(ctx.PostBody(), imageEditParamsKnownFields)
		if epErr != nil {
			logger.Warn("Failed to extract extra params: %v", epErr)
		} else {
			extraParams = ep
		}
	}

	if req.Model == "" {
		return nil, nil, fmt.Errorf("model is required")
	}
	provider, modelName, err := resolveModelAndProvider(ctx, config, req.Model)
	if err != nil {
		return nil, nil, err
	}
	if req.ImageEditInput != nil {
		// An entry carrying neither bytes nor a URL is meaningless to every provider, and JSON has
		// several ways to produce one (null, {}, {"url":""}). Drop them the way the multipart path
		// already drops empty image_url values, so the count below is the count that can be sent.
		kept := req.ImageEditInput.Images[:0]
		for _, img := range req.ImageEditInput.Images {
			if len(img.Image) > 0 || strings.TrimSpace(img.URL) != "" {
				kept = append(kept, img)
			}
		}
		req.ImageEditInput.Images = kept
	}
	if req.ImageEditInput == nil || len(req.ImageEditInput.Images) == 0 {
		return nil, nil, fmt.Errorf("at least one image or image_url is required")
	}
	if req.ImageEditParameters == nil {
		req.ImageEditParameters = &schemas.ImageEditParameters{}
	}
	req.ImageEditParameters.ExtraParams = extraParams
	fallbacks, err := parseFallbacks(req.Fallbacks)
	if err != nil {
		return nil, nil, err
	}
	bifrostReq := &schemas.BifrostImageEditRequest{
		Provider:  schemas.ModelProvider(provider),
		Model:     modelName,
		Input:     req.ImageEditInput,
		Params:    req.ImageEditParameters,
		Fallbacks: fallbacks,
	}
	return &req, bifrostReq, nil
}

// imageEdit handles POST /v1/images/edits - Processes image edit requests
func (h *CompletionHandler) imageEdit(ctx *fasthttp.RequestCtx) {
	req, bifrostReq, err := prepareImageEditRequest(ctx, h.config)
	if err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}

	bifrostCtx, cancel := lib.ConvertToBifrostContext(ctx, h.config)
	if bifrostCtx == nil {
		SendError(ctx, fasthttp.StatusBadRequest, "Failed to convert context")
		return
	}
	bifrostCtx.SetValue(schemas.BifrostContextKeyPassthroughExtraParams, true)

	// Handle streaming image edit
	if req.Stream != nil && *req.Stream {
		h.handleStreamingImageEditRequest(ctx, bifrostReq, bifrostCtx, cancel)
		return
	}
	defer cancel()

	// Execute request
	resp, bifrostErr := h.client.ImageEditRequest(bifrostCtx, bifrostReq)
	if bifrostErr != nil {
		forwardProviderHeadersFromContext(ctx, bifrostCtx)
		SendBifrostError(ctx, bifrostErr)
		return
	}

	if resp != nil {
		lib.ApplyBifrostResponseHeaders(ctx, bifrostCtx, resp.ExtraFields)
	}
	if streamLargeResponseIfActive(ctx, bifrostCtx) {
		return
	}
	SendJSON(ctx, resp)
}

// handleStreamingImageEditRequest handles streaming image edit requests using Server-Sent Events (SSE)
func (h *CompletionHandler) handleStreamingImageEditRequest(ctx *fasthttp.RequestCtx, req *schemas.BifrostImageEditRequest, bifrostCtx *schemas.BifrostContext, cancel context.CancelFunc) {
	// Use the cancellable context from ConvertToBifrostContext
	// See router.go for detailed explanation of why we need a cancellable context

	getStream := func() (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
		return h.client.ImageEditStreamRequest(bifrostCtx, req)
	}

	h.handleStreamingResponse(ctx, bifrostCtx, schemas.ImageEditStreamRequest, getStream, cancel)
}

// prepareImageVariationRequest prepares a BifrostImageVariationRequest from a multipart form
func prepareImageVariationRequest(ctx *fasthttp.RequestCtx, config *lib.Config) (*schemas.BifrostImageVariationRequest, error) {
	rawBody := ctx.Request.Body()
	form, err := ctx.MultipartForm()
	if err != nil {
		return nil, fmt.Errorf("failed to parse multipart form: %v", err)
	}
	modelValues := form.Value["model"]
	if len(modelValues) == 0 || modelValues[0] == "" {
		return nil, fmt.Errorf("model is required")
	}
	provider, modelName, err := resolveModelAndProvider(ctx, config, modelValues[0])
	if err != nil {
		return nil, err
	}
	var imageFiles []*multipart.FileHeader
	if imageFilesArray := form.File["image[]"]; len(imageFilesArray) > 0 {
		imageFiles = imageFilesArray
	} else if imageFilesSingle := form.File["image"]; len(imageFilesSingle) > 0 {
		imageFiles = imageFilesSingle
	}
	if len(imageFiles) == 0 {
		return nil, fmt.Errorf("at least one image is required")
	}
	images := make([][]byte, 0, len(imageFiles))
	for _, fileHeader := range imageFiles {
		file, err := fileHeader.Open()
		if err != nil {
			return nil, fmt.Errorf("failed to open uploaded file: %v", err)
		}
		fileData, err := io.ReadAll(file)
		file.Close()
		if err != nil {
			return nil, fmt.Errorf("failed to read uploaded file: %v", err)
		}
		images = append(images, fileData)
	}
	variationInput := &schemas.ImageVariationInput{
		Image: schemas.ImageInput{
			Image: images[0],
		},
	}
	variationParams := &schemas.ImageVariationParameters{}
	if nValues := form.Value["n"]; len(nValues) > 0 && nValues[0] != "" {
		n, err := strconv.Atoi(nValues[0])
		if err != nil {
			return nil, fmt.Errorf("invalid n value: %v", err)
		}
		variationParams.N = &n
	}
	if responseFormatValues := form.Value["response_format"]; len(responseFormatValues) > 0 && responseFormatValues[0] != "" {
		variationParams.ResponseFormat = &responseFormatValues[0]
	}
	if sizeValues := form.Value["size"]; len(sizeValues) > 0 && sizeValues[0] != "" {
		variationParams.Size = &sizeValues[0]
	}
	if userValues := form.Value["user"]; len(userValues) > 0 && userValues[0] != "" {
		variationParams.User = &userValues[0]
	}
	if variationParams.ExtraParams == nil {
		variationParams.ExtraParams = make(map[string]interface{})
	}
	if len(images) > 1 {
		variationParams.ExtraParams["images"] = images[1:]
	}
	for key, value := range form.Value {
		if len(value) > 0 && value[0] != "" && !imageVariationParamsKnownFields[key] {
			variationParams.ExtraParams[key] = value[0]
		}
	}
	if fallbackValues := form.Value["fallbacks"]; len(fallbackValues) > 0 {
		fallbacks, err := parseFallbacks(fallbackValues)
		if err != nil {
			return nil, err
		}
		return &schemas.BifrostImageVariationRequest{
			Provider:       schemas.ModelProvider(provider),
			Model:          modelName,
			Input:          variationInput,
			Params:         variationParams,
			Fallbacks:      fallbacks,
			RawRequestBody: rawBody,
		}, nil
	}
	return &schemas.BifrostImageVariationRequest{
		Provider:       schemas.ModelProvider(provider),
		Model:          modelName,
		Input:          variationInput,
		Params:         variationParams,
		RawRequestBody: rawBody,
	}, nil
}

// imageVariation handles POST /v1/images/variations - Processes image variation requests
func (h *CompletionHandler) imageVariation(ctx *fasthttp.RequestCtx) {
	bifrostReq, err := prepareImageVariationRequest(ctx, h.config)
	if err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}

	bifrostCtx, cancel := lib.ConvertToBifrostContext(ctx, h.config)
	if bifrostCtx == nil {
		SendError(ctx, fasthttp.StatusBadRequest, "Failed to convert context")
		return
	}
	defer cancel()

	// Execute request (no streaming for variations)
	resp, bifrostErr := h.client.ImageVariationRequest(bifrostCtx, bifrostReq)
	if bifrostErr != nil {
		forwardProviderHeadersFromContext(ctx, bifrostCtx)
		SendBifrostError(ctx, bifrostErr)
		return
	}

	if resp != nil {
		lib.ApplyBifrostResponseHeaders(ctx, bifrostCtx, resp.ExtraFields)
	}
	if streamLargeResponseIfActive(ctx, bifrostCtx) {
		return
	}
	SendJSON(ctx, resp)
}

// videoGeneration handles POST /v1/videos - Processes video generation requests
func (h *CompletionHandler) videoGeneration(ctx *fasthttp.RequestCtx) {
	var req VideoGenerationRequest
	if err := sonic.Unmarshal(ctx.PostBody(), &req); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, "Invalid request payload")
		return
	}

	provider, modelName, err := resolveModelAndProvider(ctx, h.config, req.Model)
	if err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}

	fallbacks, err := parseFallbacks(req.Fallbacks)
	if err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}

	if req.VideoGenerationParameters == nil {
		req.VideoGenerationParameters = &schemas.VideoGenerationParameters{}
	}

	// Operations driven by an input asset (video upscale, image-to-3D) carry no prompt.
	if req.VideoGenerationInput == nil ||
		(req.Prompt == "" && req.InputReference == nil && req.VideoURI == nil) {
		SendError(ctx, fasthttp.StatusBadRequest, "prompt, input_reference or video_uri is required")
		return
	}

	extraParams, err := extractExtraParams(ctx.PostBody(), videoGenerationParamsKnownFields)
	if err != nil {
		logger.Warn("Failed to extract extra params: %v", err)
	} else {
		req.VideoGenerationParameters.ExtraParams = extraParams
	}

	bifrostReq := &schemas.BifrostVideoGenerationRequest{
		Provider:  schemas.ModelProvider(provider),
		Model:     modelName,
		Input:     req.VideoGenerationInput,
		Params:    req.VideoGenerationParameters,
		Fallbacks: fallbacks,
	}

	bifrostCtx, cancel := lib.ConvertToBifrostContext(ctx, h.config)
	if bifrostCtx == nil {
		cancel()
		SendError(ctx, fasthttp.StatusBadRequest, "Failed to convert context")
		return
	}
	defer cancel()

	resp, bifrostErr := h.client.VideoGenerationRequest(bifrostCtx, bifrostReq)
	if bifrostErr != nil {
		forwardProviderHeadersFromContext(ctx, bifrostCtx)
		SendBifrostError(ctx, bifrostErr)
		return
	}

	if resp != nil {
		lib.ApplyBifrostResponseHeaders(ctx, bifrostCtx, resp.ExtraFields)
	}
	if streamLargeResponseIfActive(ctx, bifrostCtx) {
		return
	}
	SendJSON(ctx, resp)
}

// isMultipartRequest reports whether the request body is a multipart form.
func isMultipartRequest(ctx *fasthttp.RequestCtx) bool {
	return strings.HasPrefix(strings.ToLower(string(ctx.Request.Header.ContentType())), "multipart/form-data")
}

// resolveVideoEditProvider resolves the provider and model for a video edit request. Model is
// optional here — an edit of an existing video is identified by an ID that already names its
// provider, and the upstream infers the model from that video — so the provider can instead come
// from the ?provider= query param, the x-model-provider header, or that ID suffix.
//
// A provider prefix on the model wins, then the explicit sources, then the ID suffix, which is
// inferred rather than stated. A bare model name with no provider anywhere is left for the model
// catalogue and routing plugins to resolve, as on every other inference endpoint.
func resolveVideoEditProvider(ctx *fasthttp.RequestCtx, config *lib.Config, model string, videoID string) (schemas.ModelProvider, string, error) {
	provider, modelName, err := resolveModelAndProvider(ctx, config, model)
	if err != nil {
		return "", "", err
	}
	if provider != "" {
		return provider, modelName, nil
	}

	for _, candidate := range []string{
		string(ctx.QueryArgs().Peek("provider")),
		string(ctx.Request.Header.Peek("x-model-provider")),
		videoIDProviderSuffix(videoID),
	} {
		if candidate != "" {
			return schemas.ModelProvider(candidate), modelName, nil
		}
	}

	if modelName != "" {
		return "", modelName, nil
	}
	return "", "", fmt.Errorf("model is required unless the source video id carries a provider suffix, or a provider query parameter or x-model-provider header is set")
}

// videoIDProviderSuffix returns the provider a video ID is scoped to, if it carries one. The suffix
// counts only when it names a real provider, so an ID that merely contains a colon is left alone.
func videoIDProviderSuffix(videoID string) string {
	idx := strings.LastIndex(videoID, ":")
	if idx <= 0 || idx == len(videoID)-1 {
		return ""
	}
	if suffix := videoID[idx+1:]; schemas.IsKnownProvider(suffix) {
		return suffix
	}
	return ""
}

// prepareVideoEditRequest builds a BifrostVideoEditRequest from either a multipart form (uploaded
// source video, matching OpenAI's /v1/videos/edits) or a JSON body (source referenced by id or url).
func prepareVideoEditRequest(ctx *fasthttp.RequestCtx, config *lib.Config) (*schemas.BifrostVideoEditRequest, error) {
	var req VideoEditHTTPRequest
	var extraParams map[string]any

	if isMultipartRequest(ctx) {
		form, err := ctx.MultipartForm()
		if err != nil {
			return nil, fmt.Errorf("failed to parse multipart form: %v", err)
		}
		if err := parseVideoEditMultipartForm(&req, form); err != nil {
			return nil, err
		}
		extraParams = make(map[string]any)
		for key, value := range form.Value {
			if len(value) > 0 && value[0] != "" && !videoEditParamsKnownFields[key] {
				extraParams[key] = value[0]
			}
		}
	} else {
		if err := sonic.Unmarshal(ctx.PostBody(), &req); err != nil {
			return nil, fmt.Errorf("Invalid request payload")
		}
		ep, epErr := extractExtraParams(ctx.PostBody(), videoEditParamsKnownFields)
		if epErr != nil {
			logger.Warn("Failed to extract extra params: %v", epErr)
		} else {
			extraParams = ep
		}
	}

	if req.VideoEditInput == nil {
		return nil, fmt.Errorf("video is required")
	}
	source := req.VideoEditInput.Video
	if len(source.Video) == 0 && source.URL == "" && source.ID == "" {
		return nil, fmt.Errorf("video is required")
	}

	provider, modelName, err := resolveVideoEditProvider(ctx, config, req.Model, source.ID)
	if err != nil {
		return nil, err
	}

	fallbacks, err := parseFallbacks(req.Fallbacks)
	if err != nil {
		return nil, err
	}

	if req.VideoEditParameters == nil {
		req.VideoEditParameters = &schemas.VideoEditParameters{}
	}
	req.VideoEditParameters.ExtraParams = extraParams

	return &schemas.BifrostVideoEditRequest{
		Provider:  provider,
		Model:     modelName,
		Input:     req.VideoEditInput,
		Params:    req.VideoEditParameters,
		Fallbacks: fallbacks,
	}, nil
}

// parseVideoEditMultipartForm fills req from an OpenAI-style multipart video edit form.
func parseVideoEditMultipartForm(req *VideoEditHTTPRequest, form *multipart.Form) error {
	req.VideoEditInput = &schemas.VideoEditInput{}
	req.VideoEditParameters = &schemas.VideoEditParameters{}

	if modelValues := form.Value["model"]; len(modelValues) > 0 {
		req.Model = modelValues[0]
	}
	if promptValues := form.Value["prompt"]; len(promptValues) > 0 {
		req.VideoEditInput.Prompt = promptValues[0]
	}

	// The source arrives as an upload, or as a reference the upstream resolves itself.
	if videoFiles := form.File["video"]; len(videoFiles) > 0 {
		f, err := videoFiles[0].Open()
		if err != nil {
			return fmt.Errorf("failed to open uploaded file: %v", err)
		}
		fileData, err := io.ReadAll(f)
		f.Close()
		if err != nil {
			return fmt.Errorf("failed to read uploaded file: %v", err)
		}
		req.VideoEditInput.Video.Video = fileData
	}
	// "video[id]" / "video[url]" are how the official OpenAI SDKs flatten a reference source into a
	// multipart body; the underscore forms are the plain-form equivalents.
	for _, key := range []string{"video_url", "video[url]"} {
		if values := form.Value[key]; len(values) > 0 && values[0] != "" {
			req.VideoEditInput.Video.URL = values[0]
			break
		}
	}
	for _, key := range []string{"video_id", "video[id]"} {
		if values := form.Value[key]; len(values) > 0 && values[0] != "" {
			req.VideoEditInput.Video.ID = values[0]
			break
		}
	}

	if typeValues := form.Value["type"]; len(typeValues) > 0 && typeValues[0] != "" {
		req.VideoEditParameters.Type = &typeValues[0]
	}
	if outputFormatValues := form.Value["output_format"]; len(outputFormatValues) > 0 && outputFormatValues[0] != "" {
		req.VideoEditParameters.OutputFormat = &outputFormatValues[0]
	}
	if seedValues := form.Value["seed"]; len(seedValues) > 0 && seedValues[0] != "" {
		seed, err := strconv.Atoi(seedValues[0])
		if err != nil {
			return fmt.Errorf("invalid seed value: %v", err)
		}
		req.VideoEditParameters.Seed = &seed
	}
	if upscaleFactorValues := form.Value["upscale_factor"]; len(upscaleFactorValues) > 0 && upscaleFactorValues[0] != "" {
		upscaleFactor, err := strconv.Atoi(upscaleFactorValues[0])
		if err != nil {
			return fmt.Errorf("invalid upscale_factor value: %v", err)
		}
		req.VideoEditParameters.UpscaleFactor = &upscaleFactor
	}
	if targetMegapixelsValues := form.Value["target_megapixels"]; len(targetMegapixelsValues) > 0 && targetMegapixelsValues[0] != "" {
		targetMegapixels, err := strconv.Atoi(targetMegapixelsValues[0])
		if err != nil {
			return fmt.Errorf("invalid target_megapixels value: %v", err)
		}
		req.VideoEditParameters.TargetMegapixels = &targetMegapixels
	}
	if fallbackValues := form.Value["fallbacks"]; len(fallbackValues) > 0 {
		req.Fallbacks = fallbackValues
	}

	return nil
}

// videoEdit handles POST /v1/videos/edits - Edit an existing video
func (h *CompletionHandler) videoEdit(ctx *fasthttp.RequestCtx) {
	bifrostReq, err := prepareVideoEditRequest(ctx, h.config)
	if err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}

	bifrostCtx, cancel := lib.ConvertToBifrostContext(ctx, h.config)
	if bifrostCtx == nil {
		cancel()
		SendError(ctx, fasthttp.StatusBadRequest, "Failed to convert context")
		return
	}
	defer cancel()

	resp, bifrostErr := h.client.VideoEditRequest(bifrostCtx, bifrostReq)
	if bifrostErr != nil {
		forwardProviderHeadersFromContext(ctx, bifrostCtx)
		SendBifrostError(ctx, bifrostErr)
		return
	}

	if resp != nil {
		lib.ApplyBifrostResponseHeaders(ctx, bifrostCtx, resp.ExtraFields)
	}
	if streamLargeResponseIfActive(ctx, bifrostCtx) {
		return
	}
	SendJSON(ctx, resp)
}

// videoRetrieve handles GET /v1/videos/{video_id} - Retrieve a video generation job
func (h *CompletionHandler) videoRetrieve(ctx *fasthttp.RequestCtx) {
	// Get video ID from URL parameter
	videoID, ok := ctx.UserValue("video_id").(string)
	if !ok || videoID == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "video_id is required")
		return
	}

	// Decode URL-encoded video ID
	decodedID, err := url.PathUnescape(videoID)
	if err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, "invalid video_id encoding")
		return
	}
	idParts := strings.SplitN(decodedID, ":", 2)
	if len(idParts) != 2 || idParts[0] == "" || idParts[1] == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "video_id must be in id:provider format")
		return
	}

	provider := schemas.ModelProvider(idParts[1])

	// Build Bifrost video retrieve request
	bifrostVideoReq := &schemas.BifrostVideoRetrieveRequest{
		Provider: provider,
		ID:       idParts[0],
	}

	// Convert context
	bifrostCtx, cancel := lib.ConvertToBifrostContext(ctx, h.config)
	defer cancel()
	if bifrostCtx == nil {
		SendError(ctx, fasthttp.StatusBadRequest, "Failed to convert context")
		return
	}

	resp, bifrostErr := h.client.VideoRetrieveRequest(bifrostCtx, bifrostVideoReq)
	if bifrostErr != nil {
		forwardProviderHeadersFromContext(ctx, bifrostCtx)
		SendBifrostError(ctx, bifrostErr)
		return
	}

	if resp != nil {
		lib.ApplyBifrostResponseHeaders(ctx, bifrostCtx, resp.ExtraFields)
	}
	if streamLargeResponseIfActive(ctx, bifrostCtx) {
		return
	}
	SendJSON(ctx, resp)
}

// videoDownload handles GET /v1/videos/{video_id}/content - Download video content
func (h *CompletionHandler) videoDownload(ctx *fasthttp.RequestCtx) {
	// Get video ID from URL parameter
	videoID, ok := ctx.UserValue("video_id").(string)
	if !ok || videoID == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "video_id is required")
		return
	}

	// Decode URL-encoded video ID
	decodedID, err := url.PathUnescape(videoID)
	if err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, "invalid video_id encoding")
		return
	}
	idParts := strings.SplitN(decodedID, ":", 2)
	if len(idParts) != 2 || idParts[0] == "" || idParts[1] == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "video_id must be in id:provider format")
		return
	}

	// take variant from query parameters
	variant := string(ctx.QueryArgs().Peek("variant"))

	// Build Bifrost video download request
	bifrostVideoReq := &schemas.BifrostVideoDownloadRequest{
		Provider: schemas.ModelProvider(idParts[1]),
		ID:       idParts[0],
	}

	if variant != "" {
		bifrostVideoReq.Variant = schemas.Ptr(schemas.VideoDownloadVariant(variant))
	}

	// Convert context
	bifrostCtx, cancel := lib.ConvertToBifrostContext(ctx, h.config)
	defer cancel()
	if bifrostCtx == nil {
		SendError(ctx, fasthttp.StatusBadRequest, "Failed to convert context")
		return
	}

	resp, bifrostErr := h.client.VideoDownloadRequest(bifrostCtx, bifrostVideoReq)
	if bifrostErr != nil {
		forwardProviderHeadersFromContext(ctx, bifrostCtx)
		SendBifrostError(ctx, bifrostErr)
		return
	}

	if resp != nil {
		lib.ApplyBifrostResponseHeaders(ctx, bifrostCtx, resp.ExtraFields)
	}
	if streamLargeResponseIfActive(ctx, bifrostCtx) {
		return
	}

	// Set appropriate headers for binary download
	ctx.Response.Header.Set("Content-Type", resp.ContentType)
	ctx.Response.Header.Set("Content-Length", strconv.Itoa(len(resp.Content)))
	ctx.Response.SetBody(resp.Content)
}

// videoList handles GET /v1/videos - List video generation jobs
func (h *CompletionHandler) videoList(ctx *fasthttp.RequestCtx) {
	// Get provider from query parameters
	provider := string(ctx.QueryArgs().Peek("provider"))
	if provider == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "provider query parameter is required")
		return
	}

	// Build Bifrost video list request
	bifrostVideoReq := &schemas.BifrostVideoListRequest{
		Provider: schemas.ModelProvider(provider),
	}

	// Parse optional query parameters
	if afterBytes := ctx.QueryArgs().Peek("after"); len(afterBytes) > 0 {
		after := string(afterBytes)
		bifrostVideoReq.After = &after
	}

	if limitBytes := ctx.QueryArgs().Peek("limit"); len(limitBytes) > 0 {
		limit, err := strconv.Atoi(string(limitBytes))
		if err != nil {
			SendError(ctx, fasthttp.StatusBadRequest, "invalid limit parameter")
			return
		}
		bifrostVideoReq.Limit = &limit
	}

	if orderBytes := ctx.QueryArgs().Peek("order"); len(orderBytes) > 0 {
		order := string(orderBytes)
		bifrostVideoReq.Order = &order
	}

	// Convert context
	bifrostCtx, cancel := lib.ConvertToBifrostContext(ctx, h.config)
	defer cancel()
	if bifrostCtx == nil {
		SendError(ctx, fasthttp.StatusBadRequest, "Failed to convert context")
		return
	}

	resp, bifrostErr := h.client.VideoListRequest(bifrostCtx, bifrostVideoReq)
	if bifrostErr != nil {
		forwardProviderHeadersFromContext(ctx, bifrostCtx)
		SendBifrostError(ctx, bifrostErr)
		return
	}

	if resp != nil {
		lib.ApplyBifrostResponseHeaders(ctx, bifrostCtx, resp.ExtraFields)
	}
	if streamLargeResponseIfActive(ctx, bifrostCtx) {
		return
	}
	SendJSON(ctx, resp)
}

// videoDelete handles DELETE /v1/videos/{video_id} - Delete a video generation job
func (h *CompletionHandler) videoDelete(ctx *fasthttp.RequestCtx) {
	// Get video ID from URL parameter
	videoID, ok := ctx.UserValue("video_id").(string)
	if !ok || videoID == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "video_id is required")
		return
	}

	// Decode URL-encoded video ID
	decodedID, err := url.PathUnescape(videoID)
	if err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, "invalid video_id encoding")
		return
	}
	idParts := strings.SplitN(decodedID, ":", 2)
	if len(idParts) != 2 || idParts[0] == "" || idParts[1] == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "video_id must be in id:provider format")
		return
	}

	// Build Bifrost video delete request
	bifrostVideoReq := &schemas.BifrostVideoDeleteRequest{
		Provider: schemas.ModelProvider(idParts[1]),
		ID:       idParts[0],
	}

	// Convert context
	bifrostCtx, cancel := lib.ConvertToBifrostContext(ctx, h.config)
	defer cancel()
	if bifrostCtx == nil {
		SendError(ctx, fasthttp.StatusBadRequest, "Failed to convert context")
		return
	}

	resp, bifrostErr := h.client.VideoDeleteRequest(bifrostCtx, bifrostVideoReq)
	if bifrostErr != nil {
		forwardProviderHeadersFromContext(ctx, bifrostCtx)
		SendBifrostError(ctx, bifrostErr)
		return
	}

	if resp != nil {
		lib.ApplyBifrostResponseHeaders(ctx, bifrostCtx, resp.ExtraFields)
	}
	if streamLargeResponseIfActive(ctx, bifrostCtx) {
		return
	}
	SendJSON(ctx, resp)
}

// videoRemix handles POST /v1/videos/{video_id}/remix - Remix an existing video
func (h *CompletionHandler) videoRemix(ctx *fasthttp.RequestCtx) {
	// Get video ID from URL parameter
	videoID, ok := ctx.UserValue("video_id").(string)
	if !ok || videoID == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "video_id is required")
		return
	}

	// Decode URL-encoded video ID
	decodedID, err := url.PathUnescape(videoID)
	if err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, "invalid video_id encoding")
		return
	}
	idParts := strings.SplitN(decodedID, ":", 2)
	if len(idParts) != 2 || idParts[0] == "" || idParts[1] == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "video_id must be in id:provider format")
		return
	}

	// Parse request body
	var req VideoRemixRequest
	if err := sonic.Unmarshal(ctx.PostBody(), &req); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, "Invalid request payload")
		return
	}

	// Validate prompt
	if req.VideoGenerationInput == nil || req.VideoGenerationInput.Prompt == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "prompt is required")
		return
	}

	provider := schemas.ModelProvider(idParts[1])

	extraParams, err := extractExtraParams(ctx.PostBody(), videoRemixParamsKnownFields)
	if err != nil {
		logger.Warn("Failed to extract extra params: %v", err)
	} else {
		req.ExtraParams = extraParams
	}

	// Build Bifrost video remix request
	bifrostVideoReq := &schemas.BifrostVideoRemixRequest{
		Provider: provider,
		ID:       idParts[0],
		Input: &schemas.VideoGenerationInput{
			Prompt: req.VideoGenerationInput.Prompt,
		},
		ExtraParams: req.ExtraParams,
	}

	// Convert context
	bifrostCtx, cancel := lib.ConvertToBifrostContext(ctx, h.config)
	defer cancel()
	if bifrostCtx == nil {
		SendError(ctx, fasthttp.StatusBadRequest, "Failed to convert context")
		return
	}

	resp, bifrostErr := h.client.VideoRemixRequest(bifrostCtx, bifrostVideoReq)
	if bifrostErr != nil {
		forwardProviderHeadersFromContext(ctx, bifrostCtx)
		SendBifrostError(ctx, bifrostErr)
		return
	}

	if resp != nil {
		lib.ApplyBifrostResponseHeaders(ctx, bifrostCtx, resp.ExtraFields)
	}
	if streamLargeResponseIfActive(ctx, bifrostCtx) {
		return
	}
	SendJSON(ctx, resp)
}

// resolveBatchProvider resolves the provider (and optional model) for a batch
// create request. Per the OpenAI spec, model is optional on POST /v1/batches —
// it lives inside each JSONL request body. When model is present it is parsed
// via resolveModelAndProvider; when absent the provider is taken from the
// ?provider= query param or x-model-provider header (same as fileUpload).
func resolveBatchProvider(ctx *fasthttp.RequestCtx, config *lib.Config, model string) (schemas.ModelProvider, string, error) {
	if model != "" {
		return resolveModelAndProvider(ctx, config, model)
	}
	p := string(ctx.QueryArgs().Peek("provider"))
	if p == "" {
		p = string(ctx.Request.Header.Peek("x-model-provider"))
	}
	if p == "" {
		return "", "", fmt.Errorf("provider query parameter or x-model-provider header is required when model is not specified")
	}
	return schemas.ModelProvider(p), "", nil
}

// batchCreate handles POST /v1/batches - Create a new batch job
func (h *CompletionHandler) batchCreate(ctx *fasthttp.RequestCtx) {
	var req BatchCreateRequest
	if err := sonic.Unmarshal(ctx.PostBody(), &req); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, "Invalid request payload")
		return
	}

	// model is optional on POST /v1/batches per the OpenAI spec — the model lives
	// inside each JSONL request body. When omitted, resolve the provider from the
	// x-model-provider header or ?provider= query param (same as fileUpload).
	provider, modelName, err := resolveBatchProvider(ctx, h.config, req.Model)
	if err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return
	}

	// Validate that at least one of InputFileID or InputBlob or Requests is provided
	hasInputBlob := req.InputBlob != nil && strings.TrimSpace(*req.InputBlob) != ""
	if req.InputFileID == "" && len(req.Requests) == 0 && !hasInputBlob {
		SendError(ctx, fasthttp.StatusBadRequest, "either input_file_id, input_blob, or requests is required")
		return
	}
	// A batch's work is named once. No provider runs inline requests beside a file: OpenAI, Azure
	// and Bedrock submit the file and drop them, Gemini and Vertex refuse the mix. Refusing it here
	// keeps a client from losing its inline requests, and keeps the file batch rule in governance
	// from being judged on items that would never run.
	if (req.InputFileID != "" || hasInputBlob) && len(req.Requests) > 0 {
		SendError(ctx, fasthttp.StatusBadRequest, "input_file_id or input_blob and requests are exclusive: name the batch's work as a file, a blob, or inline requests, not both")
		return
	}

	// Extract extra params
	extraParams, err := extractExtraParams(ctx.PostBody(), batchCreateParamsKnownFields)
	if err != nil {
		logger.Warn("Failed to extract extra params: %v", err)
	}

	// Model is optional at the batch level per OpenAI spec — it lives inside
	// each JSONL request body. When absent, lift it from the first inline request
	// so the sweeper has a fallback model for pricing lookups.
	//
	// Taking Requests[0] is deliberate, not a mixed-model hazard. It is only ever
	// a fallback: accounting prefers the model echoed on each result row, and the
	// providers where the fallback actually decides pricing run one model per job
	// anyway — Gemini carries it in the URL (models/%s:batchGenerateContent) and
	// Bedrock requires a job-level model. Leaving it unset when inline models
	// differ would break Bedrock batch creation and make Gemini silently run its
	// default model.
	var model *string
	if modelName != "" {
		model = schemas.Ptr(modelName)
	} else if len(req.Requests) > 0 {
		for _, body := range []map[string]any{req.Requests[0].Body, req.Requests[0].Params} {
			if m, ok := body["model"].(string); ok && m != "" {
				model = schemas.Ptr(m)
				break
			}
		}
	}

	// Build Bifrost batch create request
	bifrostBatchReq := &schemas.BifrostBatchCreateRequest{
		Provider:         schemas.ModelProvider(provider),
		Model:            model,
		InputFileID:      req.InputFileID,
		InputBlob:        req.InputBlob,
		OutputFolder:     req.OutputFolder,
		DisplayName:      req.DisplayName,
		Requests:         req.Requests,
		Endpoint:         schemas.BatchEndpoint(req.Endpoint),
		CompletionWindow: req.CompletionWindow,
		Metadata:         req.Metadata,
		ExtraParams:      extraParams,
	}

	// Convert context
	bifrostCtx, cancel := lib.ConvertToBifrostContext(ctx, h.config)
	defer cancel()
	if bifrostCtx == nil {
		SendError(ctx, fasthttp.StatusBadRequest, "Failed to convert context")
		return
	}

	resp, bifrostErr := h.client.BatchCreateRequest(bifrostCtx, bifrostBatchReq)
	if bifrostErr != nil {
		forwardProviderHeadersFromContext(ctx, bifrostCtx)
		SendBifrostError(ctx, bifrostErr)
		return
	}

	if resp != nil {
		lib.ApplyBifrostResponseHeaders(ctx, bifrostCtx, resp.ExtraFields)
	}
	if streamLargeResponseIfActive(ctx, bifrostCtx) {
		return
	}
	SendJSON(ctx, resp)
}

// batchList handles GET /v1/batches - List batch jobs
func (h *CompletionHandler) batchList(ctx *fasthttp.RequestCtx) {
	// Get provider from query parameters
	provider := string(ctx.QueryArgs().Peek("provider"))
	if provider == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "provider query parameter is required")
		return
	}

	// Parse limit parameter
	limit := 0
	if limitStr := ctx.QueryArgs().Peek("limit"); len(limitStr) > 0 {
		if n, err := strconv.Atoi(string(limitStr)); err == nil && n > 0 {
			limit = n
		}
	}

	// Parse pagination parameters
	var after, before *string
	if afterStr := ctx.QueryArgs().Peek("after"); len(afterStr) > 0 {
		s := string(afterStr)
		after = &s
	}
	if beforeStr := ctx.QueryArgs().Peek("before"); len(beforeStr) > 0 {
		s := string(beforeStr)
		before = &s
	}

	// Build Bifrost batch list request
	bifrostBatchReq := &schemas.BifrostBatchListRequest{
		Provider: schemas.ModelProvider(provider),
		Limit:    limit,
		After:    after,
		BeforeID: before,
	}

	// Convert context
	bifrostCtx, cancel := lib.ConvertToBifrostContext(ctx, h.config)
	defer cancel()
	if bifrostCtx == nil {
		SendError(ctx, fasthttp.StatusBadRequest, "Failed to convert context")
		return
	}

	resp, bifrostErr := h.client.BatchListRequest(bifrostCtx, bifrostBatchReq)
	if bifrostErr != nil {
		forwardProviderHeadersFromContext(ctx, bifrostCtx)
		SendBifrostError(ctx, bifrostErr)
		return
	}

	if resp != nil {
		lib.ApplyBifrostResponseHeaders(ctx, bifrostCtx, resp.ExtraFields)
	}
	if streamLargeResponseIfActive(ctx, bifrostCtx) {
		return
	}
	SendJSON(ctx, resp)
}

// batchRetrieve handles GET /v1/batches/{batch_id} - Retrieve a batch job
func (h *CompletionHandler) batchRetrieve(ctx *fasthttp.RequestCtx) {
	// Get batch ID from URL parameter
	batchID, ok := ctx.UserValue("batch_id").(string)
	if !ok || batchID == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "batch_id is required")
		return
	}
	// Decode percent-encoding so ARN ids (e.g. Bedrock job ARNs containing a
	// slash sent as %2F) reach the provider raw, not double-encoded.
	if decoded, err := url.PathUnescape(batchID); err == nil {
		batchID = decoded
	}

	// Get provider from query parameters
	provider := string(ctx.QueryArgs().Peek("provider"))
	if provider == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "provider query parameter is required")
		return
	}

	// Build Bifrost batch retrieve request
	bifrostBatchReq := &schemas.BifrostBatchRetrieveRequest{
		Provider: schemas.ModelProvider(provider),
		BatchID:  batchID,
	}

	// Convert context
	bifrostCtx, cancel := lib.ConvertToBifrostContext(ctx, h.config)
	defer cancel()
	if bifrostCtx == nil {
		SendError(ctx, fasthttp.StatusBadRequest, "Failed to convert context")
		return
	}

	resp, bifrostErr := h.client.BatchRetrieveRequest(bifrostCtx, bifrostBatchReq)
	if bifrostErr != nil {
		forwardProviderHeadersFromContext(ctx, bifrostCtx)
		SendBifrostError(ctx, bifrostErr)
		return
	}

	if resp != nil {
		lib.ApplyBifrostResponseHeaders(ctx, bifrostCtx, resp.ExtraFields)
	}
	if streamLargeResponseIfActive(ctx, bifrostCtx) {
		return
	}
	SendJSON(ctx, resp)
}

// batchCancel handles POST /v1/batches/{batch_id}/cancel - Cancel a batch job
func (h *CompletionHandler) batchCancel(ctx *fasthttp.RequestCtx) {
	// Get batch ID from URL parameter
	batchID := ctx.UserValue("batch_id").(string)
	if batchID == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "batch_id is required")
		return
	}
	// Decode percent-encoding so ARN ids (e.g. Bedrock job ARNs containing a
	// slash sent as %2F) reach the provider raw, not double-encoded.
	if decoded, err := url.PathUnescape(batchID); err == nil {
		batchID = decoded
	}

	// Get provider from query parameters
	provider := string(ctx.QueryArgs().Peek("provider"))
	if provider == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "provider query parameter is required")
		return
	}

	// Build Bifrost batch cancel request
	bifrostBatchReq := &schemas.BifrostBatchCancelRequest{
		Provider: schemas.ModelProvider(provider),
		BatchID:  batchID,
	}

	// Convert context
	bifrostCtx, cancel := lib.ConvertToBifrostContext(ctx, h.config)
	defer cancel()
	if bifrostCtx == nil {
		SendError(ctx, fasthttp.StatusBadRequest, "Failed to convert context")
		return
	}

	resp, bifrostErr := h.client.BatchCancelRequest(bifrostCtx, bifrostBatchReq)
	if bifrostErr != nil {
		forwardProviderHeadersFromContext(ctx, bifrostCtx)
		SendBifrostError(ctx, bifrostErr)
		return
	}

	if resp != nil {
		lib.ApplyBifrostResponseHeaders(ctx, bifrostCtx, resp.ExtraFields)
	}
	if streamLargeResponseIfActive(ctx, bifrostCtx) {
		return
	}
	SendJSON(ctx, resp)
}

// batchResults handles GET /v1/batches/{batch_id}/results - Get batch results
func (h *CompletionHandler) batchResults(ctx *fasthttp.RequestCtx) {
	// Get batch ID from URL parameter
	batchID := ctx.UserValue("batch_id").(string)
	if batchID == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "batch_id is required")
		return
	}
	// Decode percent-encoding so ARN ids (e.g. Bedrock job ARNs containing a
	// slash sent as %2F) reach the provider raw, not double-encoded.
	if decoded, err := url.PathUnescape(batchID); err == nil {
		batchID = decoded
	}

	// Get provider from query parameters
	provider := string(ctx.QueryArgs().Peek("provider"))
	if provider == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "provider query parameter is required")
		return
	}

	// Build Bifrost batch results request
	bifrostBatchReq := &schemas.BifrostBatchResultsRequest{
		Provider: schemas.ModelProvider(provider),
		BatchID:  batchID,
	}

	// Convert context
	bifrostCtx, cancel := lib.ConvertToBifrostContext(ctx, h.config)
	defer cancel()
	if bifrostCtx == nil {
		SendError(ctx, fasthttp.StatusBadRequest, "Failed to convert context")
		return
	}

	resp, bifrostErr := h.client.BatchResultsRequest(bifrostCtx, bifrostBatchReq)
	if bifrostErr != nil {
		forwardProviderHeadersFromContext(ctx, bifrostCtx)
		SendBifrostError(ctx, bifrostErr)
		return
	}

	if resp != nil {
		lib.ApplyBifrostResponseHeaders(ctx, bifrostCtx, resp.ExtraFields)
	}
	if streamLargeResponseIfActive(ctx, bifrostCtx) {
		return
	}
	SendJSON(ctx, resp)
}

// encodeStorageFileID makes a storage-URI file id (gs://...) opaque and path-safe so
// callers can use it in retrieve/delete/content without percent-encoding slashes.
// Non-URI ids (OpenAI/Gemini/Anthropic) pass through unchanged. The response's
// storage_uri still carries the raw gs:// URI for direct use (e.g. inference).
func encodeStorageFileID(id string) string {
	if strings.HasPrefix(id, "gs://") {
		return base64.RawURLEncoding.EncodeToString([]byte(id))
	}
	return id
}

// decodeStorageFileID reverses encodeStorageFileID. PathUnescape first (harmless for
// the unreserved RawURL alphabet, and tolerant of callers that percent-encode), then
// base64-decode the opaque gs:// id. Raw or percent-encoded gs:// ids passed directly
// also work: PathUnescape yields the gs:// URI and the base64 step is skipped (a
// gs:// string is not valid base64).
func decodeStorageFileID(id string) string {
	if unescaped, err := url.PathUnescape(id); err == nil {
		id = unescaped
	}
	if decoded, err := base64.RawURLEncoding.DecodeString(id); err == nil && strings.HasPrefix(string(decoded), "gs://") {
		return string(decoded)
	}
	return id
}

// prepareFileUploadRequest parses a POST /v1/files multipart form into a BifrostFileUploadRequest.
// On failure it returns the HTTP status and the message to send.
func prepareFileUploadRequest(ctx *fasthttp.RequestCtx) (*schemas.BifrostFileUploadRequest, int, error) {
	// Parse multipart form
	form, err := ctx.MultipartForm()
	if err != nil {
		return nil, fasthttp.StatusBadRequest, fmt.Errorf("Failed to parse multipart form: %v", err)
	}

	// Get provider from query parameters or header
	provider := string(ctx.QueryArgs().Peek("provider"))
	if provider == "" {
		// Try to get from header (for OpenAI SDK compatibility)
		provider = string(ctx.Request.Header.Peek("x-model-provider"))
		// Try to get from extra_body
		if provider == "" && len(form.Value["provider"]) > 0 {
			provider = string(form.Value["provider"][0])
		}
	}

	if provider == "" {
		return nil, fasthttp.StatusBadRequest, errors.New("provider query parameter or x-model-provider header is required")
	}

	// Extract purpose (required)
	purposeValues := form.Value["purpose"]
	if len(purposeValues) == 0 || purposeValues[0] == "" {
		return nil, fasthttp.StatusBadRequest, errors.New("purpose is required")
	}
	purpose := purposeValues[0]

	// Extract file (optional for providers that support resumable uploads, e.g. Vertex/GCS;
	// when omitted, the provider mints an upload session URL instead of receiving bytes)
	var fileData []byte
	var filename string
	var filePartContentType string
	fileHeaders := form.File["file"]
	if len(fileHeaders) > 0 {
		fileHeader := fileHeaders[0]
		filename = fileHeader.Filename
		filePartContentType = strings.TrimSpace(fileHeader.Header.Get("Content-Type"))

		// Open and read the file
		file, err := fileHeader.Open()
		if err != nil {
			logger.Warn("Failed to open uploaded file: %v", err)
			return nil, fasthttp.StatusInternalServerError, errors.New("Internal Server Error")
		}
		defer file.Close()

		// Read file data
		fileData, err = io.ReadAll(file)
		if err != nil {
			logger.Warn("Failed to read uploaded file: %v", err)
			return nil, fasthttp.StatusInternalServerError, errors.New("Internal Server Error")
		}
	} else if len(form.Value["filename"]) > 0 {
		filename = form.Value["filename"][0]
	}

	// Extract content type (used for resumable upload sessions and stored object metadata)
	var contentType *string
	if len(form.Value["content_type"]) > 0 && form.Value["content_type"][0] != "" {
		contentType = &form.Value["content_type"][0]
	} else if filePartContentType != "" {
		contentType = &filePartContentType
	}

	// GCS storage location for Vertex uploads: sent as individual multipart fields,
	// parsed into the typed StorageConfig rather than passed opaquely via extra_params.
	var storageConfig *schemas.FileStorageConfig
	if len(form.Value["gcs_bucket"]) > 0 && form.Value["gcs_bucket"][0] != "" {
		gcs := &schemas.GCSStorageConfig{Bucket: form.Value["gcs_bucket"][0]}
		if len(form.Value["gcs_prefix"]) > 0 {
			gcs.Prefix = form.Value["gcs_prefix"][0]
		}
		storageConfig = &schemas.FileStorageConfig{GCS: gcs}
	}

	// Expiration config in bracket notation, read the same way as the /openai route.
	var expiresAfter *schemas.FileExpiresAfter
	if anchorValues := form.Value["expires_after[anchor]"]; len(anchorValues) > 0 && anchorValues[0] != "" {
		expiresAfter = &schemas.FileExpiresAfter{Anchor: anchorValues[0]}
	}
	if secondsValues := form.Value["expires_after[seconds]"]; len(secondsValues) > 0 && secondsValues[0] != "" {
		seconds, err := strconv.Atoi(secondsValues[0])
		if err != nil {
			return nil, fasthttp.StatusBadRequest, errors.New("invalid expires_after[seconds] value: " + secondsValues[0])
		}
		if expiresAfter == nil {
			expiresAfter = &schemas.FileExpiresAfter{}
		}
		expiresAfter.Seconds = seconds
	}

	// Collect unknown form fields as extra params (multipart — cannot use extractExtraParams which expects JSON).
	// gcs_bucket/gcs_prefix are consumed into StorageConfig above; other providers (e.g. Bedrock s3_bucket) still flow through here.
	fileUploadKnownFields := map[string]bool{"file": true, "purpose": true, "provider": true, "filename": true, "content_type": true, "gcs_bucket": true, "gcs_prefix": true, "expires_after[anchor]": true, "expires_after[seconds]": true}
	extraParams := map[string]interface{}{}
	for k, vals := range form.Value {
		if !fileUploadKnownFields[k] && len(vals) > 0 && vals[0] != "" {
			extraParams[k] = vals[0]
		}
	}

	// Build Bifrost file upload request
	return &schemas.BifrostFileUploadRequest{
		Provider:      schemas.ModelProvider(provider),
		File:          fileData,
		Filename:      filename,
		Purpose:       schemas.FilePurpose(purpose),
		ContentType:   contentType,
		StorageConfig: storageConfig,
		ExpiresAfter:  expiresAfter,
		ExtraParams:   extraParams,
	}, 0, nil
}

// fileUpload handles POST /v1/files - Upload a file
func (h *CompletionHandler) fileUpload(ctx *fasthttp.RequestCtx) {
	bifrostFileReq, status, err := prepareFileUploadRequest(ctx)
	if err != nil {
		SendError(ctx, status, err.Error())
		return
	}

	// Convert context
	bifrostCtx, cancel := lib.ConvertToBifrostContext(ctx, h.config)
	defer cancel()
	if bifrostCtx == nil {
		SendError(ctx, fasthttp.StatusBadRequest, "Failed to convert context")
		return
	}

	resp, bifrostErr := h.client.FileUploadRequest(bifrostCtx, bifrostFileReq)
	if bifrostErr != nil {
		forwardProviderHeadersFromContext(ctx, bifrostCtx)
		SendBifrostError(ctx, bifrostErr)
		return
	}

	if resp != nil {
		resp.ID = encodeStorageFileID(resp.ID)
		lib.ApplyBifrostResponseHeaders(ctx, bifrostCtx, resp.ExtraFields)
	}
	if streamLargeResponseIfActive(ctx, bifrostCtx) {
		return
	}
	SendJSON(ctx, resp)
}

// fileList handles GET /v1/files - List files
func (h *CompletionHandler) fileList(ctx *fasthttp.RequestCtx) {
	// Get provider from query parameters or header; accept both ?provider= and
	// ?x-model-provider= for consistency with other file endpoints (#3963).
	provider := string(ctx.QueryArgs().Peek("provider"))
	if provider == "" {
		provider = string(ctx.QueryArgs().Peek("x-model-provider"))
	}
	if provider == "" {
		provider = string(ctx.Request.Header.Peek("x-model-provider"))
	}
	if provider == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "provider query parameter or x-model-provider header is required")
		return
	}

	// Parse optional parameters
	purpose := string(ctx.QueryArgs().Peek("purpose"))

	limit := 0
	if limitStr := ctx.QueryArgs().Peek("limit"); len(limitStr) > 0 {
		if n, err := strconv.Atoi(string(limitStr)); err == nil && n > 0 {
			limit = n
		}
	}

	var after, order *string
	if afterStr := ctx.QueryArgs().Peek("after"); len(afterStr) > 0 {
		s := string(afterStr)
		after = &s
	}
	if orderStr := ctx.QueryArgs().Peek("order"); len(orderStr) > 0 {
		s := string(orderStr)
		order = &s
	}

	// GCS storage location for Vertex listing: parsed into the typed StorageConfig
	// rather than passed opaquely via extra_params.
	var storageConfig *schemas.FileStorageConfig
	if gcsBucket := string(ctx.QueryArgs().Peek("gcs_bucket")); gcsBucket != "" {
		storageConfig = &schemas.FileStorageConfig{GCS: &schemas.GCSStorageConfig{
			Bucket: gcsBucket,
			Prefix: string(ctx.QueryArgs().Peek("gcs_prefix")),
		}}
	}

	// Collect unknown query args as extra params. gcs_bucket/gcs_prefix are consumed into
	// StorageConfig above; other providers (e.g. Bedrock s3_bucket) still flow through here.
	fileListKnownArgs := map[string]bool{"provider": true, "x-model-provider": true, "purpose": true, "limit": true, "after": true, "order": true, "gcs_bucket": true, "gcs_prefix": true}
	extraParams := map[string]interface{}{}
	ctx.QueryArgs().VisitAll(func(k, v []byte) {
		if argKey := string(k); !fileListKnownArgs[argKey] && len(v) > 0 {
			extraParams[argKey] = string(v)
		}
	})

	// Build Bifrost file list request
	bifrostFileReq := &schemas.BifrostFileListRequest{
		Provider:      schemas.ModelProvider(provider),
		Purpose:       schemas.FilePurpose(purpose),
		Limit:         limit,
		After:         after,
		Order:         order,
		StorageConfig: storageConfig,
		ExtraParams:   extraParams,
	}

	// Convert context
	bifrostCtx, cancel := lib.ConvertToBifrostContext(ctx, h.config)
	defer cancel()
	if bifrostCtx == nil {
		SendError(ctx, fasthttp.StatusBadRequest, "Failed to convert context")
		return
	}

	resp, bifrostErr := h.client.FileListRequest(bifrostCtx, bifrostFileReq)
	if bifrostErr != nil {
		forwardProviderHeadersFromContext(ctx, bifrostCtx)
		SendBifrostError(ctx, bifrostErr)
		return
	}

	if resp != nil {
		for i := range resp.Data {
			resp.Data[i].ID = encodeStorageFileID(resp.Data[i].ID)
		}
		lib.ApplyBifrostResponseHeaders(ctx, bifrostCtx, resp.ExtraFields)
	}
	if streamLargeResponseIfActive(ctx, bifrostCtx) {
		return
	}
	SendJSON(ctx, resp)
}

// fileRetrieve handles GET /v1/files/{file_id} - Retrieve file metadata
func (h *CompletionHandler) fileRetrieve(ctx *fasthttp.RequestCtx) {
	// Get file ID from URL parameter
	fileID := ctx.UserValue("file_id").(string)
	if fileID == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "file_id is required")
		return
	}

	// Vertex returns an opaque base64(gs://) id so callers don't percent-encode
	// slashes in the path; decode it back (falls back to percent-decoding for raw
	// or percent-encoded gs:// / s3:// ids passed directly).
	fileID = decodeStorageFileID(fileID)

	// Get provider from query parameters
	provider := string(ctx.QueryArgs().Peek("provider"))
	if provider == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "provider query parameter is required")
		return
	}

	// Build Bifrost file retrieve request
	bifrostFileReq := &schemas.BifrostFileRetrieveRequest{
		Provider: schemas.ModelProvider(provider),
		FileID:   fileID,
	}

	// Convert context
	bifrostCtx, cancel := lib.ConvertToBifrostContext(ctx, h.config)
	defer cancel()
	if bifrostCtx == nil {
		SendError(ctx, fasthttp.StatusBadRequest, "Failed to convert context")
		return
	}

	resp, bifrostErr := h.client.FileRetrieveRequest(bifrostCtx, bifrostFileReq)
	if bifrostErr != nil {
		forwardProviderHeadersFromContext(ctx, bifrostCtx)
		SendBifrostError(ctx, bifrostErr)
		return
	}

	if resp != nil {
		resp.ID = encodeStorageFileID(resp.ID)
		lib.ApplyBifrostResponseHeaders(ctx, bifrostCtx, resp.ExtraFields)
	}
	if streamLargeResponseIfActive(ctx, bifrostCtx) {
		return
	}
	SendJSON(ctx, resp)
}

// fileDelete handles DELETE /v1/files/{file_id} - Delete a file
func (h *CompletionHandler) fileDelete(ctx *fasthttp.RequestCtx) {
	// Get file ID from URL parameter
	fileID := ctx.UserValue("file_id").(string)
	if fileID == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "file_id is required")
		return
	}

	// Vertex returns an opaque base64(gs://) id so callers don't percent-encode
	// slashes in the path; decode it back (falls back to percent-decoding for raw
	// or percent-encoded gs:// / s3:// ids passed directly).
	fileID = decodeStorageFileID(fileID)

	// Get provider from query parameters
	provider := string(ctx.QueryArgs().Peek("provider"))
	if provider == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "provider query parameter is required")
		return
	}

	// Build Bifrost file delete request
	bifrostFileReq := &schemas.BifrostFileDeleteRequest{
		Provider: schemas.ModelProvider(provider),
		FileID:   fileID,
	}

	// Convert context
	bifrostCtx, cancel := lib.ConvertToBifrostContext(ctx, h.config)
	defer cancel()
	if bifrostCtx == nil {
		SendError(ctx, fasthttp.StatusBadRequest, "Failed to convert context")
		return
	}

	resp, bifrostErr := h.client.FileDeleteRequest(bifrostCtx, bifrostFileReq)
	if bifrostErr != nil {
		forwardProviderHeadersFromContext(ctx, bifrostCtx)
		SendBifrostError(ctx, bifrostErr)
		return
	}

	if resp != nil {
		resp.ID = encodeStorageFileID(resp.ID)
		lib.ApplyBifrostResponseHeaders(ctx, bifrostCtx, resp.ExtraFields)
	}
	if streamLargeResponseIfActive(ctx, bifrostCtx) {
		return
	}
	SendJSON(ctx, resp)
}

// fileContent handles GET /v1/files/{file_id}/content - Download file content
func (h *CompletionHandler) fileContent(ctx *fasthttp.RequestCtx) {
	// Get file ID from URL parameter
	fileID := ctx.UserValue("file_id").(string)
	if fileID == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "file_id is required")
		return
	}

	// Vertex returns an opaque base64(gs://) id so callers don't percent-encode
	// slashes in the path; decode it back (falls back to percent-decoding for raw
	// or percent-encoded gs:// / s3:// ids passed directly).
	fileID = decodeStorageFileID(fileID)

	// Get provider from query parameters
	provider := string(ctx.QueryArgs().Peek("provider"))
	if provider == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "provider query parameter is required")
		return
	}

	// Build Bifrost file content request
	bifrostFileReq := &schemas.BifrostFileContentRequest{
		Provider: schemas.ModelProvider(provider),
		FileID:   fileID,
	}

	// Convert context
	bifrostCtx, cancel := lib.ConvertToBifrostContext(ctx, h.config)
	defer cancel()
	if bifrostCtx == nil {
		SendError(ctx, fasthttp.StatusBadRequest, "Failed to convert context")
		return
	}

	resp, bifrostErr := h.client.FileContentRequest(bifrostCtx, bifrostFileReq)
	if bifrostErr != nil {
		forwardProviderHeadersFromContext(ctx, bifrostCtx)
		SendBifrostError(ctx, bifrostErr)
		return
	}

	if streamLargeResponseIfActive(ctx, bifrostCtx) {
		return
	}

	// Set appropriate headers for file download
	ctx.Response.Header.Set("Content-Type", resp.ContentType)
	ctx.Response.Header.Set("Content-Length", strconv.Itoa(len(resp.Content)))
	ctx.Response.SetBody(resp.Content)
}

// containerCreate handles POST /v1/containers - Create a new container
func (h *CompletionHandler) containerCreate(ctx *fasthttp.RequestCtx) {
	var req ContainerCreateRequest
	if err := sonic.Unmarshal(ctx.PostBody(), &req); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, "Invalid request payload")
		return
	}

	// Validate required fields
	if req.Provider == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "provider is required")
		return
	}

	if req.Name == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "name is required")
		return
	}

	// Extract extra params
	extraParams, err := extractExtraParams(ctx.PostBody(), containerCreateParamsKnownFields)
	if err != nil {
		logger.Warn("Failed to extract extra params: %v", err)
	}

	// Build Bifrost container create request
	bifrostContainerReq := &schemas.BifrostContainerCreateRequest{
		Provider:     schemas.ModelProvider(req.Provider),
		Name:         req.Name,
		ExpiresAfter: req.ExpiresAfter,
		FileIDs:      req.FileIDs,
		MemoryLimit:  req.MemoryLimit,
		Metadata:     req.Metadata,
		ExtraParams:  extraParams,
	}

	// Convert context
	bifrostCtx, cancel := lib.ConvertToBifrostContext(ctx, h.config)
	defer cancel()
	if bifrostCtx == nil {
		SendError(ctx, fasthttp.StatusBadRequest, "Failed to convert context")
		return
	}
	enableRawRequestResponseForContainer(bifrostCtx)

	resp, bifrostErr := h.client.ContainerCreateRequest(bifrostCtx, bifrostContainerReq)
	if bifrostErr != nil {
		forwardProviderHeadersFromContext(ctx, bifrostCtx)
		SendBifrostError(ctx, bifrostErr)
		return
	}

	if resp != nil {
		lib.ApplyBifrostResponseHeaders(ctx, bifrostCtx, resp.ExtraFields)
	}
	if streamLargeResponseIfActive(ctx, bifrostCtx) {
		return
	}
	SendJSON(ctx, resp)
}

// containerList handles GET /v1/containers - List containers
func (h *CompletionHandler) containerList(ctx *fasthttp.RequestCtx) {
	// Get provider from query parameters
	provider := string(ctx.QueryArgs().Peek("provider"))
	if provider == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "provider query parameter is required")
		return
	}

	// Parse limit parameter
	limit := 0
	if limitStr := ctx.QueryArgs().Peek("limit"); len(limitStr) > 0 {
		if n, err := strconv.Atoi(string(limitStr)); err == nil && n > 0 {
			limit = n
		}
	}

	// Parse pagination parameters
	var after, order *string
	if afterStr := ctx.QueryArgs().Peek("after"); len(afterStr) > 0 {
		after = bifrost.Ptr(string(afterStr))
	}
	if orderStr := ctx.QueryArgs().Peek("order"); len(orderStr) > 0 {
		order = bifrost.Ptr(string(orderStr))
	}

	// Build Bifrost container list request
	bifrostContainerReq := &schemas.BifrostContainerListRequest{
		Provider: schemas.ModelProvider(provider),
		Limit:    limit,
		After:    after,
		Order:    order,
	}

	// Convert context
	bifrostCtx, cancel := lib.ConvertToBifrostContext(ctx, h.config)
	defer cancel()
	if bifrostCtx == nil {
		SendError(ctx, fasthttp.StatusBadRequest, "Failed to convert context")
		return
	}
	enableRawRequestResponseForContainer(bifrostCtx)

	resp, bifrostErr := h.client.ContainerListRequest(bifrostCtx, bifrostContainerReq)
	if bifrostErr != nil {
		forwardProviderHeadersFromContext(ctx, bifrostCtx)
		SendBifrostError(ctx, bifrostErr)
		return
	}

	if resp != nil {
		lib.ApplyBifrostResponseHeaders(ctx, bifrostCtx, resp.ExtraFields)
	}
	if streamLargeResponseIfActive(ctx, bifrostCtx) {
		return
	}
	SendJSON(ctx, resp)
}

// containerRetrieve handles GET /v1/containers/{container_id} - Retrieve a container
func (h *CompletionHandler) containerRetrieve(ctx *fasthttp.RequestCtx) {
	// Get container ID from URL parameter
	containerID, ok := ctx.UserValue("container_id").(string)
	if !ok || containerID == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "container_id is required")
		return
	}

	// Get provider from query parameters
	provider := string(ctx.QueryArgs().Peek("provider"))
	if provider == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "provider query parameter is required")
		return
	}

	// Build Bifrost container retrieve request
	bifrostContainerReq := &schemas.BifrostContainerRetrieveRequest{
		Provider:    schemas.ModelProvider(provider),
		ContainerID: containerID,
	}

	// Convert context
	bifrostCtx, cancel := lib.ConvertToBifrostContext(ctx, h.config)
	defer cancel()
	if bifrostCtx == nil {
		SendError(ctx, fasthttp.StatusBadRequest, "Failed to convert context")
		return
	}
	enableRawRequestResponseForContainer(bifrostCtx)

	resp, bifrostErr := h.client.ContainerRetrieveRequest(bifrostCtx, bifrostContainerReq)
	if bifrostErr != nil {
		forwardProviderHeadersFromContext(ctx, bifrostCtx)
		SendBifrostError(ctx, bifrostErr)
		return
	}

	if resp != nil {
		lib.ApplyBifrostResponseHeaders(ctx, bifrostCtx, resp.ExtraFields)
	}
	if streamLargeResponseIfActive(ctx, bifrostCtx) {
		return
	}
	SendJSON(ctx, resp)
}

// containerDelete handles DELETE /v1/containers/{container_id} - Delete a container
func (h *CompletionHandler) containerDelete(ctx *fasthttp.RequestCtx) {
	// Get container ID from URL parameter
	containerID, ok := ctx.UserValue("container_id").(string)
	if !ok || containerID == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "container_id is required")
		return
	}

	// Get provider from query parameters
	provider := string(ctx.QueryArgs().Peek("provider"))
	if provider == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "provider query parameter is required")
		return
	}

	// Build Bifrost container delete request
	bifrostContainerReq := &schemas.BifrostContainerDeleteRequest{
		Provider:    schemas.ModelProvider(provider),
		ContainerID: containerID,
	}

	// Convert context
	bifrostCtx, cancel := lib.ConvertToBifrostContext(ctx, h.config)
	defer cancel()
	if bifrostCtx == nil {
		SendError(ctx, fasthttp.StatusBadRequest, "Failed to convert context")
		return
	}
	enableRawRequestResponseForContainer(bifrostCtx)

	resp, bifrostErr := h.client.ContainerDeleteRequest(bifrostCtx, bifrostContainerReq)
	if bifrostErr != nil {
		forwardProviderHeadersFromContext(ctx, bifrostCtx)
		SendBifrostError(ctx, bifrostErr)
		return
	}

	if resp != nil {
		lib.ApplyBifrostResponseHeaders(ctx, bifrostCtx, resp.ExtraFields)
	}
	if streamLargeResponseIfActive(ctx, bifrostCtx) {
		return
	}
	SendJSON(ctx, resp)
}

// =============================================================================
// CONTAINER FILES HANDLERS
// =============================================================================

// containerFileCreate handles POST /v1/containers/{container_id}/files - Create a file in a container
func (h *CompletionHandler) containerFileCreate(ctx *fasthttp.RequestCtx) {
	// Get container ID from URL parameter
	containerID, ok := ctx.UserValue("container_id").(string)
	if !ok || containerID == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "container_id is required")
		return
	}

	// Get provider from query parameters
	provider := string(ctx.QueryArgs().Peek("provider"))
	if provider == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "provider query parameter is required")
		return
	}

	// Build Bifrost container file create request
	bifrostContainerFileReq := &schemas.BifrostContainerFileCreateRequest{
		Provider:    schemas.ModelProvider(provider),
		ContainerID: containerID,
	}

	// Check if this is a multipart request or JSON request
	contentType := string(ctx.Request.Header.ContentType())
	if strings.HasPrefix(contentType, "multipart/form-data") {
		// Handle multipart file upload
		fileHeader, err := ctx.FormFile("file")
		if err != nil {
			SendError(ctx, fasthttp.StatusBadRequest, "file is required for multipart upload")
			return
		}
		file, err := fileHeader.Open()
		if err != nil {
			SendError(ctx, fasthttp.StatusInternalServerError, "Internal Server Error")
			return
		}
		defer file.Close()

		fileContent, err := io.ReadAll(file)
		if err != nil {
			SendError(ctx, fasthttp.StatusInternalServerError, "Internal Server Error")
			return
		}
		bifrostContainerFileReq.File = fileContent
		// Extract optional file_path from multipart form
		if filePath := ctx.FormValue("file_path"); len(filePath) > 0 {
			bifrostContainerFileReq.Path = bifrost.Ptr(string(filePath))
		}
	} else {
		// Handle JSON request with file_id
		var reqBody struct {
			FileID   string `json:"file_id"`
			FilePath string `json:"file_path,omitempty"`
		}
		if err := sonic.Unmarshal(ctx.PostBody(), &reqBody); err != nil {
			SendError(ctx, fasthttp.StatusBadRequest, "Invalid JSON body")
			return
		}
		if reqBody.FileID == "" {
			SendError(ctx, fasthttp.StatusBadRequest, "file_id is required in JSON body")
			return
		}
		bifrostContainerFileReq.FileID = bifrost.Ptr(reqBody.FileID)
		if reqBody.FilePath != "" {
			bifrostContainerFileReq.Path = bifrost.Ptr(reqBody.FilePath)
		}
	}

	// Convert context
	bifrostCtx, cancel := lib.ConvertToBifrostContext(ctx, h.config)
	defer cancel()
	if bifrostCtx == nil {
		SendError(ctx, fasthttp.StatusBadRequest, "Failed to convert context")
		return
	}
	enableRawRequestResponseForContainer(bifrostCtx)

	resp, bifrostErr := h.client.ContainerFileCreateRequest(bifrostCtx, bifrostContainerFileReq)
	if bifrostErr != nil {
		forwardProviderHeadersFromContext(ctx, bifrostCtx)
		SendBifrostError(ctx, bifrostErr)
		return
	}

	if resp != nil {
		lib.ApplyBifrostResponseHeaders(ctx, bifrostCtx, resp.ExtraFields)
	}
	if streamLargeResponseIfActive(ctx, bifrostCtx) {
		return
	}
	SendJSON(ctx, resp)
}

// containerFileList handles GET /v1/containers/{container_id}/files - List files in a container
func (h *CompletionHandler) containerFileList(ctx *fasthttp.RequestCtx) {
	// Get container ID from URL parameter
	containerID, ok := ctx.UserValue("container_id").(string)
	if !ok || containerID == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "container_id is required")
		return
	}

	// Get provider from query parameters
	provider := string(ctx.QueryArgs().Peek("provider"))
	if provider == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "provider query parameter is required")
		return
	}

	// Build Bifrost container file list request
	bifrostContainerFileReq := &schemas.BifrostContainerFileListRequest{
		Provider:    schemas.ModelProvider(provider),
		ContainerID: containerID,
	}

	// Parse pagination parameters
	if limit := ctx.QueryArgs().Peek("limit"); len(limit) > 0 {
		if limitInt, err := strconv.Atoi(string(limit)); err == nil && limitInt > 0 {
			bifrostContainerFileReq.Limit = limitInt
		}
	}
	if after := string(ctx.QueryArgs().Peek("after")); after != "" {
		bifrostContainerFileReq.After = bifrost.Ptr(after)
	}
	if order := string(ctx.QueryArgs().Peek("order")); order != "" {
		bifrostContainerFileReq.Order = bifrost.Ptr(order)
	}

	// Convert context
	bifrostCtx, cancel := lib.ConvertToBifrostContext(ctx, h.config)
	defer cancel()
	if bifrostCtx == nil {
		SendError(ctx, fasthttp.StatusBadRequest, "Failed to convert context")
		return
	}
	enableRawRequestResponseForContainer(bifrostCtx)

	resp, bifrostErr := h.client.ContainerFileListRequest(bifrostCtx, bifrostContainerFileReq)
	if bifrostErr != nil {
		forwardProviderHeadersFromContext(ctx, bifrostCtx)
		SendBifrostError(ctx, bifrostErr)
		return
	}

	if resp != nil {
		lib.ApplyBifrostResponseHeaders(ctx, bifrostCtx, resp.ExtraFields)
	}
	if streamLargeResponseIfActive(ctx, bifrostCtx) {
		return
	}
	SendJSON(ctx, resp)
}

// containerFileRetrieve handles GET /v1/containers/{container_id}/files/{file_id} - Retrieve a file from a container
func (h *CompletionHandler) containerFileRetrieve(ctx *fasthttp.RequestCtx) {
	// Get container ID from URL parameter
	containerID, ok := ctx.UserValue("container_id").(string)
	if !ok || containerID == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "container_id is required")
		return
	}

	// Get file ID from URL parameter
	fileID, ok := ctx.UserValue("file_id").(string)
	if !ok || fileID == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "file_id is required")
		return
	}

	// Get provider from query parameters
	provider := string(ctx.QueryArgs().Peek("provider"))
	if provider == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "provider query parameter is required")
		return
	}

	// Build Bifrost container file retrieve request
	bifrostContainerFileReq := &schemas.BifrostContainerFileRetrieveRequest{
		Provider:    schemas.ModelProvider(provider),
		ContainerID: containerID,
		FileID:      fileID,
	}

	// Convert context
	bifrostCtx, cancel := lib.ConvertToBifrostContext(ctx, h.config)
	defer cancel()
	if bifrostCtx == nil {
		SendError(ctx, fasthttp.StatusBadRequest, "Failed to convert context")
		return
	}
	enableRawRequestResponseForContainer(bifrostCtx)

	resp, bifrostErr := h.client.ContainerFileRetrieveRequest(bifrostCtx, bifrostContainerFileReq)
	if bifrostErr != nil {
		forwardProviderHeadersFromContext(ctx, bifrostCtx)
		SendBifrostError(ctx, bifrostErr)
		return
	}

	if resp != nil {
		lib.ApplyBifrostResponseHeaders(ctx, bifrostCtx, resp.ExtraFields)
	}
	if streamLargeResponseIfActive(ctx, bifrostCtx) {
		return
	}
	SendJSON(ctx, resp)
}

// containerFileContent handles GET /v1/containers/{container_id}/files/{file_id}/content - Retrieve file content from a container
func (h *CompletionHandler) containerFileContent(ctx *fasthttp.RequestCtx) {
	// Get container ID from URL parameter
	containerID, ok := ctx.UserValue("container_id").(string)
	if !ok || containerID == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "container_id is required")
		return
	}

	// Get file ID from URL parameter
	fileID, ok := ctx.UserValue("file_id").(string)
	if !ok || fileID == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "file_id is required")
		return
	}

	// Get provider from query parameters
	provider := string(ctx.QueryArgs().Peek("provider"))
	if provider == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "provider query parameter is required")
		return
	}

	// Build Bifrost container file content request
	bifrostContainerFileReq := &schemas.BifrostContainerFileContentRequest{
		Provider:    schemas.ModelProvider(provider),
		ContainerID: containerID,
		FileID:      fileID,
	}

	// Convert context
	bifrostCtx, cancel := lib.ConvertToBifrostContext(ctx, h.config)
	defer cancel()
	if bifrostCtx == nil {
		SendError(ctx, fasthttp.StatusBadRequest, "Failed to convert context")
		return
	}
	enableRawRequestResponseForContainer(bifrostCtx)

	resp, bifrostErr := h.client.ContainerFileContentRequest(bifrostCtx, bifrostContainerFileReq)
	if bifrostErr != nil {
		forwardProviderHeadersFromContext(ctx, bifrostCtx)
		SendBifrostError(ctx, bifrostErr)
		return
	}

	if streamLargeResponseIfActive(ctx, bifrostCtx) {
		return
	}

	// Send binary content with appropriate content type
	ctx.SetContentType(resp.ContentType)
	ctx.SetBody(resp.Content)
}

// containerFileDelete handles DELETE /v1/containers/{container_id}/files/{file_id} - Delete a file from a container
func (h *CompletionHandler) containerFileDelete(ctx *fasthttp.RequestCtx) {
	// Get container ID from URL parameter
	containerID, ok := ctx.UserValue("container_id").(string)
	if !ok || containerID == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "container_id is required")
		return
	}

	// Get file ID from URL parameter
	fileID, ok := ctx.UserValue("file_id").(string)
	if !ok || fileID == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "file_id is required")
		return
	}

	// Get provider from query parameters
	provider := string(ctx.QueryArgs().Peek("provider"))
	if provider == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "provider query parameter is required")
		return
	}

	// Build Bifrost container file delete request
	bifrostContainerFileReq := &schemas.BifrostContainerFileDeleteRequest{
		Provider:    schemas.ModelProvider(provider),
		ContainerID: containerID,
		FileID:      fileID,
	}

	// Convert context
	bifrostCtx, cancel := lib.ConvertToBifrostContext(ctx, h.config)
	defer cancel()
	if bifrostCtx == nil {
		SendError(ctx, fasthttp.StatusBadRequest, "Failed to convert context")
		return
	}
	enableRawRequestResponseForContainer(bifrostCtx)

	resp, bifrostErr := h.client.ContainerFileDeleteRequest(bifrostCtx, bifrostContainerFileReq)
	if bifrostErr != nil {
		forwardProviderHeadersFromContext(ctx, bifrostCtx)
		SendBifrostError(ctx, bifrostErr)
		return
	}

	if resp != nil {
		lib.ApplyBifrostResponseHeaders(ctx, bifrostCtx, resp.ExtraFields)
	}
	if streamLargeResponseIfActive(ctx, bifrostCtx) {
		return
	}
	SendJSON(ctx, resp)
}
