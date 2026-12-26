package schemas

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unsafe"

	"github.com/bytedance/sonic"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// =============================================================================
// OPENAI RESPONSES API SCHEMAS
// =============================================================================
//
// This file contains all the schema definitions for the OpenAI Responses API.
//
// Structure:
// 1. Core API Request/Response Structures
// 2. Input Message Structures
// 3. Output Message Structures
// 4. Tool Call Structures (organized by tool type)
// 5. Tool Configuration Structures
// 6. Tool Choice Configuration
//
// Union Types:
// - Many structs use "union types" where only one field should be set
// - These are implemented with pointer fields and custom JSON marshaling
// =============================================================================

// =============================================================================
// 1. CORE API REQUEST/RESPONSE STRUCTURES
// =============================================================================

type BifrostResponsesRequest struct {
	GatewaySafeguardLog    func(func(map[string]string)) `json:"-"` // Transport completion callback for the generation log.
	GatewaySafeguardReview bool                          `json:"-"` // Strip native fields only on unsupported attempts when gateway review is configured.
	Provider               ModelProvider                 `json:"provider"`
	Model                  string                        `json:"model"`
	Input                  []ResponsesMessage            `json:"input,omitempty"`
	Params                 *ResponsesParameters          `json:"params,omitempty"`
	Fallbacks              []Fallback                    `json:"fallbacks,omitempty"`
	RawRequestBody         []byte                        `json:"-"` // set bifrost-use-raw-request-body to true in ctx to use the raw request body. Bifrost will directly send this to the downstream provider.

	// NamespaceToolAliases maps each flattened tool name back to the namespace and
	// function the caller sent. Core dispatch sets it on the prepared copy when the
	// target wire does not support namespace tools, and the response path reads it to
	// restore function_call items. Never serialized; the shared request never has it.
	NamespaceToolAliases map[string]NamespaceToolAlias `json:"-"`
	// PlaintextToolArgs is set with NamespaceToolAliases when the wire cannot encrypt tool arguments.
	PlaintextToolArgs bool `json:"-"`

	// CustomToolNames holds custom tools sent as function tools, for restoring their calls.
	CustomToolNames map[string]struct{} `json:"-"`

	// Removed at Messages ingress, before Input is shared. Shallow fallback copies
	// retain this private metadata; only Anthropic attempts restore it.
	anthropicBillingHeader *anthropicBillingHeader
}

func (r *BifrostResponsesRequest) GetRawRequestBody() []byte {
	return r.RawRequestBody
}

// MayNameStorageLocation is BifrostChatRequest.MayNameStorageLocation for Responses requests.
func (r *BifrostResponsesRequest) MayNameStorageLocation() bool {
	return !r.RangeStrings(func(s string) bool { return !SpellsStorageScheme(s) })
}

// RangeStrings is BifrostChatRequest.RangeStrings for Responses requests: it reads message text,
// ids and input media, plain output text, refusals and the plain string parameters, and reports
// incomplete for every other part (tools, formats, tool or reasoning items, other block fields).
// O(messages + blocks), no allocation.
func (r *BifrostResponsesRequest) RangeStrings(visit func(string) bool) (complete bool) {
	if p := r.Params; len(r.RawRequestBody) > 0 || len(r.NamespaceToolAliases) > 0 || len(r.CustomToolNames) > 0 || p != nil && (len(p.ExtraParams) > 0 ||
		len(p.Tools) > 0 || p.ToolChoice != nil || p.Text != nil && p.Text.Format != nil || p.Metadata != nil || p.Conversation != nil ||
		len(p.ContextManagement) > 0 || p.AccessPrograms != nil || p.BackgroundOptions != nil || p.PromptCacheOptions != nil ||
		!visitStrings(visit, p.Instructions, p.User, p.SafetyIdentifier, p.PromptCacheKey, p.PreviousResponseID)) {
		return false
	}
	for i := range r.Input {
		m := &r.Input[i]
		if m.ResponsesToolMessage != nil || m.ResponsesReasoning != nil || m.OutputConfig != nil || len(m.Author) > 0 || len(m.Recipient) > 0 ||
			len(m.ToolSearchOutputTools) > 0 || len(m.AdditionalTools) > 0 || len(m.ProviderNativeParts) > 0 || len(m.rawPreserved) > 0 || !visitStrings(visit, m.ID) {
			return false
		}
		if m.Content == nil {
			continue
		} else if !visitStrings(visit, m.Content.ContentStr) {
			return false
		}
		for j := range m.Content.ContentBlocks {
			b := &m.Content.ContentBlocks[j]
			if b.Signature != nil || b.ToolName != nil || b.EncryptedContent != nil || b.VideoID != nil || b.Execution != nil || b.ToolChange != nil ||
				b.Citations != nil || b.VideoMetadata != nil || b.GuardContent != nil || b.ResponsesOutputMessageContentRenderedContent != nil ||
				b.ResponsesOutputMessageContentCompaction != nil || b.ResponsesOutputMessageContentFallback != nil || !visitStrings(visit, b.FileID, b.Text, b.AudioURL) ||
				b.ResponsesOutputMessageContentText != nil && (len(b.Annotations) > 0 || len(b.LogProbs) > 0) ||
				b.ResponsesInputMessageContentBlockImage != nil && !visitStrings(visit, b.ImageURL) || b.Audio != nil && !visit(b.Audio.Data) ||
				b.ResponsesInputMessageContentBlockFile != nil && (len(b.ResponsesInputMessageContentBlockFile.FileContent) > 0 || !visitStrings(visit, b.FileData, b.FileURL, b.Filename)) ||
				b.ResponsesOutputMessageContentRefusal != nil && !visit(b.Refusal) {
				return false
			}
		}
	}
	return true
}

// BifrostResponsesRetrieveRequest retrieves a stored response by ID (OpenAI GET /v1/responses/{id}).
//
// Multi-key note: when multiple API keys are configured for the same provider, pin
// key selection (for example x-bf-api-key-id) on lifecycle calls so they hit the same
// upstream account as the create that produced response_id.
type BifrostResponsesRetrieveRequest struct {
	Provider           ModelProvider `json:"provider"`
	ResponseID         string        `json:"response_id"`
	Include            []string      `json:"include,omitempty"`
	StartingAfter      *int          `json:"starting_after,omitempty"`
	IncludeObfuscation *bool         `json:"include_obfuscation,omitempty"`
	// Stream replays the stored response as an SSE stream (OpenAI GET /v1/responses/{id}?stream=true).
	Stream         *bool   `json:"stream,omitempty"`
	LastEventID    *string `json:"last_event_id,omitempty"` // Gemini Interactions: resume a replayed stream after this event
	RawRequestBody []byte  `json:"-"`
}

// GetRawRequestBody implements raw body passthrough when enabled on context.
func (r *BifrostResponsesRetrieveRequest) GetRawRequestBody() []byte {
	if r == nil {
		return nil
	}
	return r.RawRequestBody
}

// IsStreamingRequested reports whether the caller asked for a streamed retrieve.
func (r *BifrostResponsesRetrieveRequest) IsStreamingRequested() bool {
	return r != nil && r.Stream != nil && *r.Stream
}

// BifrostResponsesDeleteRequest deletes a stored response (OpenAI DELETE /v1/responses/{id}).
// See BifrostResponsesRetrieveRequest for multi-key pinning guidance.
type BifrostResponsesDeleteRequest struct {
	Provider       ModelProvider `json:"provider"`
	ResponseID     string        `json:"response_id"`
	RawRequestBody []byte        `json:"-"`
}

// GetRawRequestBody implements raw body passthrough when enabled on context.
func (r *BifrostResponsesDeleteRequest) GetRawRequestBody() []byte {
	if r == nil {
		return nil
	}
	return r.RawRequestBody
}

// BifrostResponsesCancelRequest cancels an in-flight stored response (OpenAI POST /v1/responses/{id}/cancel).
// See BifrostResponsesRetrieveRequest for multi-key pinning guidance.
type BifrostResponsesCancelRequest struct {
	Provider       ModelProvider `json:"provider"`
	ResponseID     string        `json:"response_id"`
	RawRequestBody []byte        `json:"-"`
}

// GetRawRequestBody implements raw body passthrough when enabled on context.
func (r *BifrostResponsesCancelRequest) GetRawRequestBody() []byte {
	if r == nil {
		return nil
	}
	return r.RawRequestBody
}

// BifrostResponsesInputItemsRequest lists input items for a response (OpenAI GET /v1/responses/{id}/input_items).
// See BifrostResponsesRetrieveRequest for multi-key pinning guidance.
type BifrostResponsesInputItemsRequest struct {
	Provider       ModelProvider `json:"provider"`
	ResponseID     string        `json:"response_id"`
	After          string        `json:"after,omitempty"`
	Include        []string      `json:"include,omitempty"`
	Limit          *int          `json:"limit,omitempty"`
	Order          string        `json:"order,omitempty"`
	RawRequestBody []byte        `json:"-"`
}

// GetRawRequestBody implements raw body passthrough when enabled on context.
func (r *BifrostResponsesInputItemsRequest) GetRawRequestBody() []byte {
	if r == nil {
		return nil
	}
	return r.RawRequestBody
}

// BifrostResponsesDeleteResponse is the wire shape for a successful delete of a stored response.
type BifrostResponsesDeleteResponse struct {
	ID          string                     `json:"id"`
	Object      string                     `json:"object,omitempty"`
	Deleted     bool                       `json:"deleted"`
	ExtraFields BifrostResponseExtraFields `json:"extra_fields"`
}

// BifrostResponsesInputItemsResponse is the list payload for response input items.
type BifrostResponsesInputItemsResponse struct {
	Object      string                     `json:"object"`
	Data        []ResponsesMessage         `json:"data"`
	HasMore     bool                       `json:"has_more"`
	FirstID     string                     `json:"first_id,omitempty"`
	LastID      string                     `json:"last_id,omitempty"`
	ExtraFields BifrostResponseExtraFields `json:"extra_fields"`
}

// BifrostCompactionRequest is the request for the context compaction endpoint (POST /v1/responses/compact).
// It is a strict subset of BifrostResponsesRequest — tools, sampling params, and streaming are not supported.
type BifrostCompactionRequest struct {
	Provider             ModelProvider          `json:"provider"`
	Model                string                 `json:"model"`
	Input                []ResponsesMessage     `json:"input,omitempty"`
	Instructions         *string                `json:"instructions,omitempty"`
	PreviousResponseID   *string                `json:"previous_response_id,omitempty"`
	PromptCacheKey       *string                `json:"prompt_cache_key,omitempty"`
	PromptCacheRetention *string                `json:"prompt_cache_retention,omitempty"`
	PromptCacheOptions   *PromptCacheOptions    `json:"prompt_cache_options,omitempty"`
	ServiceTier          *BifrostServiceTier    `json:"service_tier,omitempty"`
	Fallbacks            []Fallback             `json:"fallbacks,omitempty"`
	ExtraParams          map[string]interface{} `json:"-"`
	RawRequestBody       []byte                 `json:"-"`
}

func (r *BifrostCompactionRequest) GetRawRequestBody() []byte {
	return r.RawRequestBody
}

// BifrostCompactionResponse is the response from the context compaction endpoint.
// object is always "response.compaction". output contains user messages plus one encrypted compaction item.
type BifrostCompactionResponse struct {
	ID          *string                    `json:"id,omitempty"`
	Object      string                     `json:"object"` // always "response.compaction"
	Model       string                     `json:"model,omitempty"`
	CreatedAt   int                        `json:"created_at"`
	Output      []ResponsesMessage         `json:"output"`
	Usage       *ResponsesResponseUsage    `json:"usage,omitempty"`
	ExtraFields BifrostResponseExtraFields `json:"extra_fields"`
}

func (resp *BifrostCompactionResponse) WithDefaults() *BifrostCompactionResponse {
	if resp == nil {
		return nil
	}
	result := &BifrostCompactionResponse{
		ID:          resp.ID,
		Object:      "response.compaction",
		Model:       resp.Model,
		CreatedAt:   resp.CreatedAt,
		Usage:       resp.Usage,
		ExtraFields: resp.ExtraFields,
	}
	if result.CreatedAt == 0 {
		result.CreatedAt = int(time.Now().Unix())
	}
	if resp.Output != nil {
		result.Output = resp.Output
	} else {
		result.Output = []ResponsesMessage{}
	}
	return result
}

// ResponsesResponseContainer is the code-execution sandbox container returned on
// a response that used the code execution tool. The id can be passed back to
// reuse the sandbox across turns.
type ResponsesResponseContainer struct {
	ID        string  `json:"id"`
	ExpiresAt *string `json:"expires_at,omitempty"`
}

type BifrostResponsesResponse struct {
	ID     *string `json:"id,omitempty"` // used for internal conversions
	Object string  `json:"object"`       // "response"

	AccessPrograms       *AccessPrograms                     `json:"access_programs,omitempty"` // OpenAI trusted-access program that served the request (Daybreak)
	Background           *bool                               `json:"background,omitempty"`
	Conversation         *ResponsesResponseConversation      `json:"conversation,omitempty"`
	CreatedAt            int                                 `json:"created_at"`   // Unix timestamp when Response was created
	CompletedAt          *int                                `json:"completed_at"` // Unix timestamp when Response was completed
	Error                *ResponsesResponseError             `json:"error"`
	Include              []string                            `json:"include,omitempty"`  // Supported values: "web_search_call.action.sources", "code_interpreter_call.outputs", "computer_call_output.output.image_url", "file_search_call.results", "message.input_image.image_url", "message.output_text.logprobs", "reasoning.encrypted_content"
	IncompleteDetails    *ResponsesResponseIncompleteDetails `json:"incomplete_details"` // Details about why the response is incomplete
	Instructions         *ResponsesResponseInstructions      `json:"instructions"`
	MaxOutputTokens      *int                                `json:"max_output_tokens"`
	MaxToolCalls         *int                                `json:"max_tool_calls"`
	Metadata             *map[string]any                     `json:"metadata"`
	Model                string                              `json:"model"`
	Output               []ResponsesMessage                  `json:"output"`
	ParallelToolCalls    *bool                               `json:"parallel_tool_calls,omitempty"`
	PreviousResponseID   *string                             `json:"previous_response_id"`
	Prompt               *ResponsesPrompt                    `json:"prompt,omitempty"` // Reference to a prompt template and variables
	PromptCacheKey       *string                             `json:"prompt_cache_key"` // Prompt cache key
	PromptCacheRetention *string                             `json:"prompt_cache_retention,omitempty"`
	PromptCacheOptions   *PromptCacheOptions                 `json:"prompt_cache_options,omitempty"` // Prompt-caching options applied to the response (OpenAI gpt-5.6+)
	PresencePenalty      *float64                            `json:"presence_penalty,omitempty"`
	FrequencyPenalty     *float64                            `json:"frequency_penalty,omitempty"`
	Reasoning            *ResponsesParametersReasoning       `json:"reasoning"`         // Configuration options for reasoning models
	SafetyIdentifier     *string                             `json:"safety_identifier"` // Safety identifier
	ServiceTier          *BifrostServiceTier                 `json:"service_tier"`
	Speed                *string                             `json:"speed,omitempty"`             // "fast" | "standard" — speed actually served (Anthropic fast mode); drives fast-mode billing
	InferenceGeo         *string                             `json:"inference_geo,omitempty"`     // "us" | "global" — inference geography served (Anthropic data residency); drives the 1.1x US multiplier
	Diagnostics          *CacheDiagnostics                   `json:"diagnostics,omitempty"`       // Anthropic cache diagnostics (cache-diagnosis-2026-04-07); first prompt-cache prefix divergence point
	SafeguardResults     json.RawMessage                     `json:"safeguard_results,omitempty"` // Claude Code auto-mode classifier verdicts (opaque; forwarded unchanged per the gateway compatibility guide). Not copied by WithDefaults, so OpenAI-shaped surfaces never see it.
	Container            *ResponsesResponseContainer         `json:"container,omitempty"`         // Code-execution sandbox container (Anthropic surfaces it on the response / final streaming message_delta). The neutral per-call id also lives on ResponsesCodeInterpreterToolCall.ContainerID.
	Status               *string                             `json:"status,omitempty"`            // completed, failed, in_progress, cancelled, queued, or incomplete
	StreamOptions        *ResponsesStreamOptions             `json:"stream_options,omitempty"`
	StopReason           *string                             `json:"stop_reason,omitempty"`   // Not in OpenAI's spec, but sent by other providers
	StopDetails          *ResponsesStopDetails               `json:"stop_details,omitempty"`  // Anthropic refusal detail; null unless stop_reason is "refusal"
	StopSequence         *string                             `json:"stop_sequence,omitempty"` // Anthropic: the custom stop sequence that ended generation (StopReason is "stop")
	Store                *bool                               `json:"store,omitempty"`
	Temperature          *float64                            `json:"temperature,omitempty"`
	Text                 *ResponsesTextConfig                `json:"text,omitempty"`
	TopLogProbs          *int                                `json:"top_logprobs,omitempty"`
	TopP                 *float64                            `json:"top_p,omitempty"`       // Controls diversity via nucleus sampling
	ToolChoice           *ResponsesToolChoice                `json:"tool_choice,omitempty"` // Whether to call a tool
	Tools                []ResponsesTool                     `json:"tools"`                 // Tools to use
	Truncation           *string                             `json:"truncation,omitempty"`
	Usage                *ResponsesResponseUsage             `json:"usage"`
	ToolUsage            *ToolUsage                          `json:"tool_usage,omitempty"` // Top-level like OpenAI; Usage.ToolUsage mirrors it for pricing and logging
	ExtraFields          BifrostResponseExtraFields          `json:"extra_fields,omitzero"`
	ProviderExtraFields  map[string]interface{}              `json:"provider_extra_fields,omitempty"`
	InputTransformations *[]InputTransformation              `json:"input_transformations,omitempty"`
	ProviderJob          *BifrostPassthroughJob              `json:"-"` // a stored run (Gemini Interaction) this response reports on, settled once by job accounting

	// Perplexity-specific fields
	SearchResults []SearchResult `json:"search_results,omitempty"`
	Videos        []VideoResult  `json:"videos,omitempty"`
	Citations     []string       `json:"citations,omitempty"`
}

// CacheDiagnostics is the Anthropic cache-diagnosis response payload
// (cache-diagnosis-2026-04-07 beta). CacheMissReason is null while the comparison
// is still pending and, when set, identifies the first prompt-cache prefix
// divergence point. A nil *CacheDiagnostics means no divergence / not requested.
type CacheDiagnostics struct {
	CacheMissReason *CacheMissReason `json:"cache_miss_reason"`
}

// InputTransformation is one entry of Anthropic's input_transformations
// (thinking-binding-controls-2026-08-01): a thinking block the API dropped, or let
// through, instead of rejecting the request. Path is the block's place as sent.
// BifrostResponsesResponse carries it for the Anthropic egress only: WithDefaults
// does not copy it, so OpenAI-shaped surfaces never see it.
type InputTransformation struct {
	Type   string `json:"type"`
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

// CacheMissReason identifies the first cache-prefix divergence point. The
// *_changed types also carry CacheMissedInputTokens; previous_message_not_found
// and unavailable do not.
type CacheMissReason struct {
	Type                   string `json:"type"`
	CacheMissedInputTokens *int   `json:"cache_missed_input_tokens,omitempty"`
}

// UnmarshalJSON handles providers that return created_at/completed_at as floats (e.g. Bedrock mantle),
// and mirrors the top-level tool_usage onto usage, where pricing and logging read it.
func (r *BifrostResponsesResponse) UnmarshalJSON(data []byte) error {
	type Alias BifrostResponsesResponse
	aux := &struct {
		CreatedAt   float64  `json:"created_at"`
		CompletedAt *float64 `json:"completed_at"`
		*Alias
	}{
		Alias: (*Alias)(r),
	}
	if err := sonic.Unmarshal(data, aux); err != nil {
		return err
	}
	r.CreatedAt = int(aux.CreatedAt)
	if aux.CompletedAt != nil {
		v := int(*aux.CompletedAt)
		r.CompletedAt = &v
	}
	if r.ToolUsage != nil && r.Usage != nil && r.Usage.ToolUsage == nil {
		r.Usage.ToolUsage = r.ToolUsage
	}
	return nil
}

// MarshalJSON sends tool_usage top-level only, as OpenAI's Responses API does, and output as
// [] when nil (a required array clients iterate). r is a copy, so the caller's response is intact.
func (r BifrostResponsesResponse) MarshalJSON() ([]byte, error) {
	type alias BifrostResponsesResponse
	if r.Output == nil {
		r.Output = []ResponsesMessage{}
	}
	if r.Usage != nil && r.Usage.ToolUsage != nil {
		if r.ToolUsage == nil {
			r.ToolUsage = r.Usage.ToolUsage
		}
		usage := *r.Usage
		usage.ToolUsage = nil
		r.Usage = &usage
	}
	r.ToolUsage = r.ToolUsage.withoutDerivedFields()
	return Marshal(alias(r))
}

// BackfillParams populates response fields from the request that are needed
func (resp *BifrostResponsesResponse) BackfillParams(request *BifrostResponsesRequest) {
	if resp == nil || request == nil {
		return
	}
	if resp.Model == "" {
		resp.Model = request.Model
	}
	if resp.Object == "" {
		resp.Object = "response"
	}
	if resp.CreatedAt == 0 {
		resp.CreatedAt = int(time.Now().Unix())
	}
}

func (resp *BifrostResponsesResponse) WithDefaults() *BifrostResponsesResponse {
	if resp == nil {
		return nil
	}

	result := &BifrostResponsesResponse{
		ID:        resp.ID,
		CreatedAt: resp.CreatedAt,
		Model:     resp.Model,
	}

	// Object - default: "response"
	if resp.Object != "" {
		result.Object = resp.Object
	} else {
		result.Object = "response"
	}

	result.Conversation = resp.Conversation
	result.Include = resp.Include
	result.Metadata = resp.Metadata
	result.Prompt = resp.Prompt
	result.StreamOptions = resp.StreamOptions
	result.StopReason = resp.StopReason
	result.ExtraFields = resp.ExtraFields
	result.SearchResults = resp.SearchResults
	result.Videos = resp.Videos
	result.Citations = resp.Citations
	result.IncompleteDetails = resp.IncompleteDetails
	result.PreviousResponseID = resp.PreviousResponseID
	result.PromptCacheKey = resp.PromptCacheKey
	result.PromptCacheRetention = resp.PromptCacheRetention
	result.PromptCacheOptions = resp.PromptCacheOptions
	result.SafetyIdentifier = resp.SafetyIdentifier
	result.AccessPrograms = resp.AccessPrograms
	result.MaxToolCalls = resp.MaxToolCalls
	result.Instructions = resp.Instructions
	result.Error = resp.Error
	result.CompletedAt = resp.CompletedAt
	result.MaxOutputTokens = resp.MaxOutputTokens

	// Status - default: "completed"
	if resp.Status != nil {
		result.Status = resp.Status
	} else {
		result.Status = Ptr("completed")
	}

	// Output array - default: empty array. Strip the Anthropic-only code-execution
	// fidelity carry from the normalized output: code_interpreter_call is a real
	// OpenAI type an OpenAI client drives, so the extra code_execution_* fields are
	// a contract leak on provider-format converters (e.g. openai/v1/responses). The
	// neutral view (code/container_id/outputs) is untouched, and the raw Bifrost
	// superset response keeps the carry. Done on copies so the source response (and
	// the superset path that returns it raw) is not mutated. (Advisor has no OpenAI
	// surface to leak onto, so its carry is left as-is.)
	if resp.Output != nil {
		result.Output = make([]ResponsesMessage, len(resp.Output))
		for i := range resp.Output {
			result.Output[i] = resp.Output[i]
			if tm := resp.Output[i].ResponsesToolMessage; tm != nil && tm.ResponsesCodeExecutionCall != nil {
				tmCopy := *tm
				tmCopy.ResponsesCodeExecutionCall = nil
				result.Output[i].ResponsesToolMessage = &tmCopy
			}
		}
	} else {
		result.Output = []ResponsesMessage{}
	}

	if resp.Reasoning != nil {
		result.Reasoning = resp.Reasoning
	} else {
		result.Reasoning = &ResponsesParametersReasoning{}
	}

	// Sampling parameters - defaults: standard values
	result.Temperature = orDefault(resp.Temperature, 1.0)
	result.TopP = orDefault(resp.TopP, 1.0)
	result.PresencePenalty = orDefault(resp.PresencePenalty, 0.0)
	result.FrequencyPenalty = orDefault(resp.FrequencyPenalty, 0.0)

	// Response configuration - defaults: standard behavior
	result.Store = orDefault(resp.Store, true)
	result.Background = orDefault(resp.Background, false)

	if resp.ServiceTier != nil {
		switch *resp.ServiceTier {
		case BifrostServiceTierAuto, BifrostServiceTierDefault, BifrostServiceTierFlex, BifrostServiceTierPriority, BifrostServiceTierFast, BifrostServiceTierUltrafast, BifrostServiceTierDeferred:
			result.ServiceTier = resp.ServiceTier
		default:
			result.ServiceTier = new(BifrostServiceTierAuto)
		}
	} else {
		result.ServiceTier = new(BifrostServiceTierAuto)
	}
	result.Truncation = orDefault(resp.Truncation, "disabled")
	result.ParallelToolCalls = orDefault(resp.ParallelToolCalls, true)

	// Token limits - defaults: 0 (unlimited)
	result.TopLogProbs = orDefault(resp.TopLogProbs, 0)

	// Tools array - default: empty array
	if resp.Tools != nil {
		result.Tools = resp.Tools
	} else {
		result.Tools = []ResponsesTool{}
	}

	// Tool choice - default: "auto"
	if resp.ToolChoice != nil {
		result.ToolChoice = resp.ToolChoice
	} else {
		autoStr := "auto"
		result.ToolChoice = &ResponsesToolChoice{
			ResponsesToolChoiceStr: &autoStr,
		}
	}

	// Text config - default: text format with medium verbosity
	if resp.Text != nil {
		result.Text = &ResponsesTextConfig{
			Format:    resp.Text.Format,
			Verbosity: resp.Text.Verbosity,
		}
		if result.Text.Format == nil {
			result.Text.Format = &ResponsesTextConfigFormat{Type: "text"}
		}
		if result.Text.Verbosity == nil {
			result.Text.Verbosity = Ptr("medium")
		}
	} else {
		result.Text = &ResponsesTextConfig{
			Format:    &ResponsesTextConfigFormat{Type: "text"},
			Verbosity: Ptr("medium"),
		}
	}

	// Usage - ensure token details exist. Shaped on a copy: governance prices the caller's
	// response concurrently, and its iterations carry the advisor passes.
	if resp.Usage != nil {
		usage := *resp.Usage
		result.Usage = &usage
		result.Usage.Iterations = nil
		result.Usage.Type = nil
		if result.Usage.InputTokensDetails == nil {
			result.Usage.InputTokensDetails = &ResponsesResponseInputTokens{CachedReadTokens: 0, CachedWriteTokens: 0}
		}
		if result.Usage.OutputTokensDetails == nil {
			result.Usage.OutputTokensDetails = &ResponsesResponseOutputTokens{ReasoningTokens: 0}
		}
	}

	return result
}

// orDefault returns src if non-nil, otherwise returns a pointer to defaultVal
func orDefault[T any](src *T, defaultVal T) *T {
	if src != nil {
		return src
	}
	return Ptr(defaultVal)
}

// PromptCacheOptions is the request-wide prompt-caching configuration OpenAI
// added with the gpt-5.6 family (echoed back on the response). Values are
// passed through untouched.
type PromptCacheOptions struct {
	Mode                 *string `json:"mode,omitempty"`                   // "implicit" | "explicit"
	TTL                  *string `json:"ttl,omitempty"`                    // "30m" | "12h"
	Prewarm              *bool   `json:"prewarm,omitempty"`                // Write the cache without generating output
	ComparisonResponseID *string `json:"comparison_response_id,omitempty"` // Response to diff against for cache diagnostics
}

type ResponsesBackgroundOptions struct {
	CompletionWindow *string `json:"completion_window,omitempty"` // "soonest" | "2h" | "8h"
	ContinuationID   *string `json:"continuation_id,omitempty"`   // Caller-chosen ID that prioritizes related runs
}

// AccessPrograms selects the OpenAI trusted-access programs a Responses request
// runs under (developers.openai.com/api/docs/guides/daybreak). Cyber is
// "standard", "daybreak_blue" or "daybreak_red"; values are passed through
// untouched so OpenAI stays the validator. On a response it records the program
// that served the request, and is absent when OpenAI fell back implicitly.
type AccessPrograms struct {
	Cyber   *string                    `json:"cyber,omitempty"`
	Unknown map[string]json.RawMessage `json:"-"` // members not modelled here, forwarded as sent
}

// UnmarshalJSON keeps every member it does not model, and a cyber that is not a
// string, verbatim in Unknown. Dropping them would turn a misspelled member such
// as {"cyebr":"daybreak_red"} into {}, which OpenAI serves under the model's
// default program with no error; forwarded, OpenAI rejects it with a 400.
func (a *AccessPrograms) UnmarshalJSON(data []byte) error {
	var members map[string]json.RawMessage
	if err := Unmarshal(data, &members); err != nil {
		return err
	}
	*a = AccessPrograms{}
	for name, raw := range members {
		if name == "cyber" {
			var cyber string
			if err := Unmarshal(raw, &cyber); err == nil && !bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
				a.Cyber = &cyber
				continue
			}
		}
		if a.Unknown == nil {
			a.Unknown = make(map[string]json.RawMessage, len(members))
		}
		a.Unknown[name] = raw
	}
	return nil
}

// MarshalJSON writes Cyber and the preserved Unknown members, keys sorted so the
// body stays byte-stable. Without Unknown members it is the plain struct encoding.
func (a AccessPrograms) MarshalJSON() ([]byte, error) {
	if len(a.Unknown) == 0 {
		type alias AccessPrograms
		return Marshal(alias(a))
	}
	members := make(map[string]json.RawMessage, len(a.Unknown)+1)
	maps.Copy(members, a.Unknown)
	if a.Cyber != nil {
		cyber, err := Marshal(*a.Cyber)
		if err != nil {
			return nil, err
		}
		members["cyber"] = cyber
	}
	return MarshalSorted(members)
}

// PromptCacheBreakpoint marks the end of a cacheable prompt prefix on a content
// block (OpenAI gpt-5.6+). Only "explicit" is valid for Mode.
type PromptCacheBreakpoint struct {
	Mode *string `json:"mode,omitempty"`
	TTL  *string `json:"ttl,omitempty"` // "30m" or "12h"; defaults to prompt_cache_options.ttl
}

type ResponsesParameters struct {
	AccessPrograms       *AccessPrograms                `json:"access_programs,omitempty"` // OpenAI-only trusted-access program (Daybreak)
	Background           *bool                          `json:"background,omitempty"`
	BackgroundOptions    *ResponsesBackgroundOptions    `json:"background_options,omitempty"` // Completion window and continuation ID for background runs (OpenAI)
	Conversation         *ResponsesResponseConversation `json:"conversation,omitempty"`
	Include              []string                       `json:"include,omitempty"` // Supported values: "web_search_call.action.sources", "code_interpreter_call.outputs", "computer_call_output.output.image_url", "file_search_call.results", "message.input_image.image_url", "message.output_text.logprobs", "reasoning.encrypted_content"
	Instructions         *string                        `json:"instructions,omitempty"`
	MaxOutputTokens      *int                           `json:"max_output_tokens,omitempty"`
	MaxToolCalls         *int                           `json:"max_tool_calls,omitempty"`
	Metadata             *map[string]any                `json:"metadata,omitempty"`
	ParallelToolCalls    *bool                          `json:"parallel_tool_calls,omitempty"`
	PreviousResponseID   *string                        `json:"previous_response_id,omitempty"`
	PromptCacheKey       *string                        `json:"prompt_cache_key,omitempty"` // Prompt cache key
	PromptCacheRetention *string                        `json:"prompt_cache_retention,omitempty"`
	PromptCacheOptions   *PromptCacheOptions            `json:"prompt_cache_options,omitempty"` // Request-wide prompt cache options (OpenAI gpt-5.6+)
	Reasoning            *ResponsesParametersReasoning  `json:"reasoning,omitempty"`            // Configuration options for reasoning models
	SafetyIdentifier     *string                        `json:"safety_identifier,omitempty"`    // Safety identifier
	ServiceTier          *BifrostServiceTier            `json:"service_tier,omitempty"`
	StreamOptions        *ResponsesStreamOptions        `json:"stream_options,omitempty"`
	Store                *bool                          `json:"store,omitempty"`
	Temperature          *float64                       `json:"temperature,omitempty"`
	Text                 *ResponsesTextConfig           `json:"text,omitempty"`
	TopLogProbs          *int                           `json:"top_logprobs,omitempty"`
	TopP                 *float64                       `json:"top_p,omitempty"`       // Controls diversity via nucleus sampling
	ToolChoice           *ResponsesToolChoice           `json:"tool_choice,omitempty"` // Whether to call a tool
	Tools                []ResponsesTool                `json:"tools,omitempty"`       // Tools to use
	Truncation           *string                        `json:"truncation,omitempty"`
	User                 *string                        `json:"user,omitempty"`

	// Opts into running built-in server-side tools (e.g. Google Search) in the same
	// turn as function declarations. Required by Gemini 3+, which otherwise rejects
	// the combination; providers without the concept ignore it.
	IncludeServerSideToolInvocations *bool `json:"include_server_side_tool_invocations,omitempty"`

	// ContextManagement configures automatic context window management.
	ContextManagement json.RawMessage `json:"context_management,omitempty"`

	// Dynamic parameters that can be provider-specific, they are directly
	// added to the request as is.
	ExtraParams map[string]interface{} `json:"-"`
}

type ResponsesStreamOptions struct {
	IncludeObfuscation *bool `json:"include_obfuscation,omitempty"`
}

type ResponsesTextConfig struct {
	Format    *ResponsesTextConfigFormat `json:"format,omitempty"`    // An object specifying the format that the model must output
	Verbosity *string                    `json:"verbosity,omitempty"` // "low" | "medium" | "high" or null
}

type ResponsesTextConfigFormat struct {
	Type        string                               `json:"type"`                  // "text" | "json_schema" | "json_object"
	Name        *string                              `json:"name,omitempty"`        // Name of the format
	Description *string                              `json:"description,omitempty"` // Description of the schema
	JSONSchema  *ResponsesTextConfigFormatJSONSchema `json:"schema,omitempty"`      // when type == "json_schema"
	Strict      *bool                                `json:"strict,omitempty"`
}

// ResponsesTextConfigFormatJSONSchema represents a JSON schema specification
// It supports JSON Schema fields used by various providers for structured outputs.
// Schema-bearing fields use OrderedMap (mirroring ToolFunctionParameters) because
// structured-output generation is sensitive to JSON schema property order: providers
// like OpenAI follow the literal key order of the schema, so decoding into plain Go
// maps (and re-marshaling them sorted) degrades output quality.
type ResponsesTextConfigFormatJSONSchema struct {
	Name                 *string                     `json:"name,omitempty"`
	Schema               *JSONSchemaOrBool           `json:"schema,omitempty"`
	Description          *string                     `json:"description,omitempty"`
	Strict               *bool                       `json:"strict,omitempty"`
	AdditionalProperties *AdditionalPropertiesStruct `json:"additionalProperties,omitempty"`
	Properties           *OrderedMap                 `json:"properties,omitempty"`
	Required             []string                    `json:"required,omitempty"`
	Type                 *string                     `json:"type,omitempty"`

	// JSON Schema definition fields
	Defs        *OrderedMap `json:"$defs,omitempty"`       // JSON Schema draft 2019-09+ definitions
	Definitions *OrderedMap `json:"definitions,omitempty"` // Legacy JSON Schema draft-07 definitions
	Ref         *string     `json:"$ref,omitempty"`        // Reference to definition

	// Array schema fields
	Items    *OrderedMap `json:"items,omitempty"`    // Array element schema
	MinItems *int64      `json:"minItems,omitempty"` // Minimum array length
	MaxItems *int64      `json:"maxItems,omitempty"` // Maximum array length

	// Composition fields (union types)
	AnyOf []OrderedMap `json:"anyOf,omitempty"` // Union types (any of these schemas)
	OneOf []OrderedMap `json:"oneOf,omitempty"` // Exclusive union types (exactly one of these)
	AllOf []OrderedMap `json:"allOf,omitempty"` // Schema intersection (all of these)

	// String validation fields
	Format    *string `json:"format,omitempty"`    // String format (email, date, uri, etc.)
	Pattern   *string `json:"pattern,omitempty"`   // Regex pattern for strings
	MinLength *int64  `json:"minLength,omitempty"` // Minimum string length
	MaxLength *int64  `json:"maxLength,omitempty"` // Maximum string length

	// Number validation fields
	Minimum *float64 `json:"minimum,omitempty"` // Minimum number value
	Maximum *float64 `json:"maximum,omitempty"` // Maximum number value

	// Misc fields
	Title            *string     `json:"title,omitempty"`            // Schema title
	Default          interface{} `json:"default,omitempty"`          // Default value
	Nullable         *bool       `json:"nullable,omitempty"`         // Nullable indicator (OpenAPI 3.0 style)
	Enum             []string    `json:"enum,omitempty"`             // Enum values
	PropertyOrdering []string    `json:"propertyOrdering,omitempty"` // Ordering of properties, specific to Gemini

	// keyOrder records the order in which the schema object's own keys arrived,
	// so re-encoding does not reshuffle them into struct declaration order.
	// Providers generate output in schema key order (see the type doc), and a
	// schema that reads type/title/description before properties must keep
	// reading that way after a round-trip through this struct.
	keyOrder []string
}

// UnmarshalJSON decodes the schema and remembers its key order.
func (s *ResponsesTextConfigFormatJSONSchema) UnmarshalJSON(data []byte) error {
	type Alias ResponsesTextConfigFormatJSONSchema
	var aux Alias
	if err := Unmarshal(data, &aux); err != nil {
		return err
	}
	*s = ResponsesTextConfigFormatJSONSchema(aux)
	s.keyOrder = jsonObjectKeyOrder(data)
	return nil
}

// MarshalJSON encodes the schema, restoring the key order it was decoded with.
// Keys added after decoding (or all keys, for a schema built in Go) follow in
// struct declaration order.
func (s ResponsesTextConfigFormatJSONSchema) MarshalJSON() ([]byte, error) {
	type Alias ResponsesTextConfigFormatJSONSchema
	raw, err := MarshalSorted(Alias(s))
	if err != nil {
		return nil, err
	}
	return reorderJSONObjectKeys(raw, s.keyOrder), nil
}

// KeyOrder returns the schema object's key order as decoded, or nil when the
// schema was built in Go rather than decoded from JSON.
func (s *ResponsesTextConfigFormatJSONSchema) KeyOrder() []string {
	if s == nil || len(s.keyOrder) == 0 {
		return nil
	}
	out := make([]string, len(s.keyOrder))
	copy(out, s.keyOrder)
	return out
}

// SetKeyOrder records the key order to re-encode this schema with. Used when a
// schema crosses APIs (chat response_format <-> responses text.format) and the
// order has to be carried over from the source representation.
func (s *ResponsesTextConfigFormatJSONSchema) SetKeyOrder(order []string) {
	if s == nil {
		return
	}
	if len(order) == 0 {
		s.keyOrder = nil
		return
	}
	s.keyOrder = append([]string(nil), order...)
}

// jsonObjectKeyOrder returns the top-level keys of a JSON object in document order.
func jsonObjectKeyOrder(data []byte) []string {
	parsed := gjson.ParseBytes(data)
	if !parsed.IsObject() {
		return nil
	}
	keys := make([]string, 0, 8)
	parsed.ForEach(func(key, _ gjson.Result) bool {
		keys = append(keys, key.String())
		return true
	})
	if len(keys) == 0 {
		return nil
	}
	return keys
}

// reorderJSONObjectKeys rewrites a JSON object so the keys listed in order come
// first, in that order; any remaining keys keep their existing relative order.
// Values are copied verbatim, so nested ordering is untouched.
func reorderJSONObjectKeys(raw []byte, order []string) []byte {
	if len(order) == 0 {
		return raw
	}
	parsed := gjson.ParseBytes(raw)
	if !parsed.IsObject() {
		return raw
	}

	type jsonPair struct{ key, value string }
	pairs := make([]jsonPair, 0, 8)
	index := make(map[string]int, 8)
	parsed.ForEach(func(key, value gjson.Result) bool {
		keyRaw := key.Raw
		if len(keyRaw) == 0 || keyRaw[0] != '"' {
			keyRaw = strconv.Quote(key.String())
		}
		index[key.String()] = len(pairs)
		pairs = append(pairs, jsonPair{key: keyRaw, value: value.Raw})
		return true
	})
	if len(pairs) == 0 {
		return raw
	}

	written := make([]bool, len(pairs))
	var buf bytes.Buffer
	buf.WriteByte('{')
	writePair := func(p jsonPair) {
		if buf.Len() > 1 {
			buf.WriteByte(',')
		}
		buf.WriteString(p.key)
		buf.WriteByte(':')
		buf.WriteString(p.value)
	}
	for _, key := range order {
		if i, ok := index[key]; ok && !written[i] {
			written[i] = true
			writePair(pairs[i])
		}
	}
	for i, p := range pairs {
		if !written[i] {
			writePair(p)
		}
	}
	buf.WriteByte('}')
	return buf.Bytes()
}

// JSONSchemaOrBool holds a JSON Schema value that is either a boolean schema
// (true/false, valid per JSON Schema draft 6+) or an object schema with key
// order preserved. Mirrors AdditionalPropertiesStruct.
type JSONSchemaOrBool struct {
	SchemaBool *bool
	SchemaMap  *OrderedMap
}

// MarshalJSON implements custom JSON marshalling for JSONSchemaOrBool.
// It marshals either SchemaBool or SchemaMap based on which is set.
func (s JSONSchemaOrBool) MarshalJSON() ([]byte, error) {
	if s.SchemaBool != nil && s.SchemaMap != nil {
		return nil, fmt.Errorf("both SchemaBool and SchemaMap are set; only one should be non-nil")
	}
	if s.SchemaBool != nil {
		return MarshalSorted(*s.SchemaBool)
	}
	if s.SchemaMap != nil {
		return MarshalSorted(s.SchemaMap)
	}
	return nil, fmt.Errorf("schema cannot be null; omit the field instead")
}

// UnmarshalJSON implements custom JSON unmarshalling for JSONSchemaOrBool.
// It handles both boolean and object JSON Schemas.
func (s *JSONSchemaOrBool) UnmarshalJSON(data []byte) error {
	if bytes.Equal(bytes.TrimSpace(data), []byte("null")) {
		s.SchemaBool = nil
		s.SchemaMap = nil
		return nil
	}

	var boolValue bool
	if err := Unmarshal(data, &boolValue); err == nil {
		s.SchemaMap = nil
		s.SchemaBool = &boolValue
		return nil
	}

	var mapValue OrderedMap
	if err := Unmarshal(data, &mapValue); err == nil {
		s.SchemaBool = nil
		s.SchemaMap = &mapValue
		return nil
	}

	return fmt.Errorf("schema must be either a boolean or an object")
}

// ErrUnsatisfiableSchema is returned when a request carries the boolean JSON
// Schema `false`, which no value can satisfy.
var ErrUnsatisfiableSchema = errors.New("json schema is the boolean schema 'false', which no output can satisfy")

// CompositeSchema resolves the composite Schema field (the wrapped
// `format.schema.schema` position). Returns (schemaMap, acceptAll, err):
//   - schemaMap non-nil: an object schema was provided; it takes precedence over
//     the decomposed typed fields
//   - acceptAll true: the boolean schema `true` (accept any value); providers
//     that must re-encode the schema should emit their widest representable form
//   - err non-nil: the boolean schema `false` (ErrUnsatisfiableSchema)
//
// The zero return (nil, false, nil) means no composite schema is set; callers
// should build from the decomposed typed fields (Type, Properties, ...).
func (s *ResponsesTextConfigFormatJSONSchema) CompositeSchema() (*OrderedMap, bool, error) {
	if s == nil || s.Schema == nil {
		return nil, false, nil
	}
	if s.Schema.SchemaMap != nil {
		return s.Schema.SchemaMap, false, nil
	}
	if s.Schema.SchemaBool != nil {
		if *s.Schema.SchemaBool {
			return nil, true, nil
		}
		return nil, false, ErrUnsatisfiableSchema
	}
	return nil, false, nil
}

// JSONSchemaFromMap builds a ResponsesTextConfigFormatJSONSchema from a raw interface{}
func JSONSchemaFromMap(v interface{}) *ResponsesTextConfigFormatJSONSchema {
	var m map[string]interface{}
	var keyOrder []string
	switch src := v.(type) {
	case map[string]interface{}:
		m = src
	case *OrderedMap:
		if src == nil {
			return nil
		}
		m = src.ToMap() // shallow: nested *OrderedMap values keep their order
		keyOrder = src.Keys()
	case OrderedMap:
		m = src.ToMap()
		keyOrder = src.Keys()
	case json.RawMessage:
		decoded := NewOrderedMap()
		if err := decoded.UnmarshalJSON(src); err != nil {
			return nil
		}
		m = decoded.ToMap()
		keyOrder = decoded.Keys()
	case []byte:
		decoded := NewOrderedMap()
		if err := decoded.UnmarshalJSON(src); err != nil {
			return nil
		}
		m = decoded.ToMap()
		keyOrder = decoded.Keys()
	default:
		return nil
	}
	s := &ResponsesTextConfigFormatJSONSchema{keyOrder: keyOrder}
	if t, ok := m["type"].(string); ok {
		s.Type = Ptr(t)
	}
	if props, ok := SafeExtractOrderedMap(m["properties"]); ok {
		s.Properties = props
	}
	if req, ok := m["required"].([]interface{}); ok {
		strs := make([]string, 0, len(req))
		for _, r := range req {
			if str, ok := r.(string); ok {
				strs = append(strs, str)
			}
		}
		s.Required = strs
	} else if req, ok := m["required"].([]string); ok {
		s.Required = req
	}
	if desc, ok := m["description"].(string); ok {
		s.Description = Ptr(desc)
	}
	if title, ok := m["title"].(string); ok {
		s.Title = Ptr(title)
	}
	if ref, ok := m["$ref"].(string); ok {
		s.Ref = Ptr(ref)
	}
	if defs, ok := SafeExtractOrderedMap(m["$defs"]); ok {
		s.Defs = defs
	}
	if defs, ok := SafeExtractOrderedMap(m["definitions"]); ok {
		s.Definitions = defs
	}
	if items, ok := SafeExtractOrderedMap(m["items"]); ok {
		s.Items = items
	}
	if b, ok := m["additionalProperties"].(bool); ok {
		s.AdditionalProperties = &AdditionalPropertiesStruct{AdditionalPropertiesBool: Ptr(b)}
	} else if ap, ok := SafeExtractOrderedMap(m["additionalProperties"]); ok {
		s.AdditionalProperties = &AdditionalPropertiesStruct{AdditionalPropertiesMap: ap}
	}
	if f, ok := m["format"].(string); ok {
		s.Format = Ptr(f)
	}
	if p, ok := m["pattern"].(string); ok {
		s.Pattern = Ptr(p)
	}
	if enums, ok := m["enum"].([]interface{}); ok {
		strs := make([]string, 0, len(enums))
		for _, e := range enums {
			if str, ok := e.(string); ok {
				strs = append(strs, str)
			}
		}
		s.Enum = strs
	}
	if n, ok := m["nullable"].(bool); ok {
		s.Nullable = Ptr(n)
	}
	if extractSliceOfMaps := func(key string) []OrderedMap {
		switch raw := m[key].(type) {
		case []interface{}:
			out := make([]OrderedMap, 0, len(raw))
			for _, item := range raw {
				if om, ok := SafeExtractOrderedMap(item); ok {
					out = append(out, *om)
				}
			}
			return out
		case []OrderedMap:
			return raw
		}
		return nil
	}; true {
		if ao := extractSliceOfMaps("anyOf"); len(ao) > 0 {
			s.AnyOf = ao
		}
		if oo := extractSliceOfMaps("oneOf"); len(oo) > 0 {
			s.OneOf = oo
		}
		if ao := extractSliceOfMaps("allOf"); len(ao) > 0 {
			s.AllOf = ao
		}
	}

	if n, ok := m["minItems"].(float64); ok {
		x := int64(n)
		s.MinItems = Ptr(x)
	}
	if n, ok := m["maxItems"].(float64); ok {
		x := int64(n)
		s.MaxItems = Ptr(x)
	}
	if n, ok := m["minimum"].(float64); ok {
		s.Minimum = Ptr(n)
	}
	if n, ok := m["maximum"].(float64); ok {
		s.Maximum = Ptr(n)
	}
	if n, ok := m["minLength"].(float64); ok {
		x := int64(n)
		s.MinLength = Ptr(x)
	}
	if n, ok := m["maxLength"].(float64); ok {
		x := int64(n)
		s.MaxLength = Ptr(x)
	}
	if d, ok := m["default"]; ok {
		s.Default = d
	}
	if po, ok := m["propertyOrdering"].([]interface{}); ok {
		strs := make([]string, 0, len(po))
		for _, v := range po {
			if str, ok := v.(string); ok {
				strs = append(strs, str)
			}
		}
		s.PropertyOrdering = strs
	}
	return s
}

// RawSchemaJSON returns the schema body as JSON bytes, with the key order this
// schema was decoded with. Prefer it over ToMap when the result is headed
// straight back out to a provider: it avoids rebuilding a Go map only to
// re-encode it, and it keeps numeric literals as written.
//
// `name` and `strict` are dropped: they are wrapper fields that OpenAI carries
// beside the schema, not JSON Schema keywords, which is also why ToMap omits them.
func (s *ResponsesTextConfigFormatJSONSchema) RawSchemaJSON() json.RawMessage {
	if s == nil {
		return nil
	}

	// A composite schema is already a self-contained schema object.
	if s.Schema != nil {
		if s.Schema.SchemaMap != nil {
			encoded, err := MarshalSorted(s.Schema.SchemaMap)
			if err != nil {
				return nil
			}
			return encoded
		}
		if s.Schema.SchemaBool != nil {
			if *s.Schema.SchemaBool {
				return json.RawMessage("true")
			}
			return json.RawMessage("false")
		}
	}

	// Decomposed form: the struct's own encoding already restores key order.
	encoded, err := MarshalSorted(s)
	if err != nil {
		return nil
	}
	for _, key := range []string{"name", "strict", "schema"} {
		encoded, err = sjson.DeleteBytes(encoded, key)
		if err != nil {
			return nil
		}
	}
	if len(gjson.ParseBytes(encoded).Map()) == 0 {
		return nil
	}
	return encoded
}

// ToMap reconstructs the raw schema map from a ResponsesTextConfigFormatJSONSchema.
func (s *ResponsesTextConfigFormatJSONSchema) ToMap() interface{} {
	if s == nil {
		return nil
	}
	if s.Schema != nil {
		if s.Schema.SchemaMap != nil {
			return s.Schema.SchemaMap
		}
		if s.Schema.SchemaBool != nil {
			return *s.Schema.SchemaBool
		}
	}
	m := make(map[string]interface{})
	if s.Type != nil {
		m["type"] = *s.Type
	}
	if s.Properties != nil {
		m["properties"] = s.Properties
	}
	if len(s.Required) > 0 {
		m["required"] = s.Required
	}
	if s.Description != nil {
		m["description"] = *s.Description
	}
	if s.Title != nil {
		m["title"] = *s.Title
	}
	if s.Ref != nil {
		m["$ref"] = *s.Ref
	}
	if s.Defs != nil {
		m["$defs"] = s.Defs
	}
	if s.Definitions != nil {
		m["definitions"] = s.Definitions
	}
	if s.Items != nil {
		m["items"] = s.Items
	}
	if s.AdditionalProperties != nil {
		if s.AdditionalProperties.AdditionalPropertiesBool != nil {
			m["additionalProperties"] = *s.AdditionalProperties.AdditionalPropertiesBool
		} else if s.AdditionalProperties.AdditionalPropertiesMap != nil {
			m["additionalProperties"] = s.AdditionalProperties.AdditionalPropertiesMap
		}
	}
	if s.Format != nil {
		m["format"] = *s.Format
	}
	if s.Pattern != nil {
		m["pattern"] = *s.Pattern
	}
	if len(s.Enum) > 0 {
		m["enum"] = s.Enum
	}
	if s.Nullable != nil {
		m["nullable"] = *s.Nullable
	}
	if s.Default != nil {
		m["default"] = s.Default
	}
	if len(s.AnyOf) > 0 {
		m["anyOf"] = s.AnyOf
	}
	if len(s.OneOf) > 0 {
		m["oneOf"] = s.OneOf
	}
	if len(s.AllOf) > 0 {
		m["allOf"] = s.AllOf
	}
	if s.MinItems != nil {
		m["minItems"] = *s.MinItems
	}
	if s.MaxItems != nil {
		m["maxItems"] = *s.MaxItems
	}
	if s.Minimum != nil {
		m["minimum"] = *s.Minimum
	}
	if s.Maximum != nil {
		m["maximum"] = *s.Maximum
	}
	if s.MinLength != nil {
		m["minLength"] = *s.MinLength
	}
	if s.MaxLength != nil {
		m["maxLength"] = *s.MaxLength
	}
	if len(m) == 0 {
		return nil
	}
	// Hand back an order-preserving map: the caller usually re-encodes this into
	// a provider payload, and the model reads the schema in key order.
	return orderedMapWithKeyOrder(m, s.keyOrder)
}

// orderedMapWithKeyOrder converts a plain map into an OrderedMap, emitting the
// keys named in order first (in that order) and any remaining keys after them,
// alphabetically. Only this map's own key sequence is decided here: values are
// carried over by reference, so nested schemas keep the order they already have.
// (OrderedMap.SortKeys is deliberately not used - it recurses into nested
// *OrderedMap values and sorts them in place, which would reorder the caller's
// `properties` as a side effect.)
func orderedMapWithKeyOrder(m map[string]interface{}, order []string) *OrderedMap {
	if m == nil {
		return nil
	}
	om := NewOrderedMapWithCapacity(len(m))
	for _, key := range order {
		if value, ok := m[key]; ok {
			om.Set(key, value)
		}
	}
	if om.Len() == len(m) {
		return om
	}

	remaining := make([]string, 0, len(m)-om.Len())
	for key := range m {
		if _, taken := om.Get(key); !taken {
			remaining = append(remaining, key)
		}
	}
	sort.Strings(remaining)
	for _, key := range remaining {
		om.Set(key, m[key])
	}
	return om
}

type ResponsesResponseConversation struct {
	ResponsesResponseConversationStr    *string
	ResponsesResponseConversationStruct *ResponsesResponseConversationStruct
}

// MarshalJSON implements custom JSON marshalling for ResponsesMessageContent.
// It marshals either ContentStr or ContentBlocks directly without wrapping.
func (rc ResponsesResponseConversation) MarshalJSON() ([]byte, error) {
	// Validation: ensure only one field is set at a time
	if rc.ResponsesResponseConversationStr != nil && rc.ResponsesResponseConversationStruct != nil {
		return nil, fmt.Errorf("both ResponsesResponseConversationStr and ResponsesResponseConversationStruct are set; only one should be non-nil")
	}

	if rc.ResponsesResponseConversationStr != nil {
		return MarshalSorted(*rc.ResponsesResponseConversationStr)
	}
	if rc.ResponsesResponseConversationStruct != nil {
		return MarshalSorted(rc.ResponsesResponseConversationStruct)
	}
	// If both are nil, return null
	return MarshalSorted(nil)
}

// UnmarshalJSON implements custom JSON unmarshalling for ResponsesMessageContent.
// It determines whether "content" is a string or array and assigns to the appropriate field.
// It also handles direct string/array content without a wrapper object.
func (rc *ResponsesResponseConversation) UnmarshalJSON(data []byte) error {
	// First, try to unmarshal as a direct string
	var stringContent string
	if err := Unmarshal(data, &stringContent); err == nil {
		*rc = ResponsesResponseConversation{ResponsesResponseConversationStr: &stringContent}
		return nil
	}

	// Try to unmarshal as a direct array of ContentBlock
	var structContent ResponsesResponseConversationStruct
	if err := Unmarshal(data, &structContent); err == nil {
		*rc = ResponsesResponseConversation{ResponsesResponseConversationStruct: &structContent}
		return nil
	}

	return fmt.Errorf("content field is neither a string nor a struct")
}

type ResponsesResponseInstructions struct {
	ResponsesResponseInstructionsStr   *string
	ResponsesResponseInstructionsArray []ResponsesMessage
}

// MarshalJSON implements custom JSON marshalling for ResponsesMessageContent.
// It marshals either ContentStr or ContentBlocks directly without wrapping.
func (rc ResponsesResponseInstructions) MarshalJSON() ([]byte, error) {
	// Validation: ensure only one field is set at a time
	if rc.ResponsesResponseInstructionsStr != nil && rc.ResponsesResponseInstructionsArray != nil {
		return nil, fmt.Errorf("both ResponsesMessageContentStr and ResponsesMessageContentBlocks are set; only one should be non-nil")
	}

	if rc.ResponsesResponseInstructionsStr != nil {
		return MarshalSorted(*rc.ResponsesResponseInstructionsStr)
	}
	if rc.ResponsesResponseInstructionsArray != nil {
		return MarshalSorted(rc.ResponsesResponseInstructionsArray)
	}
	// If both are nil, return null
	return MarshalSorted(nil)
}

// UnmarshalJSON implements custom JSON unmarshalling for ResponsesMessageContent.
// It determines whether "content" is a string or array and assigns to the appropriate field.
// It also handles direct string/array content without a wrapper object.
func (rc *ResponsesResponseInstructions) UnmarshalJSON(data []byte) error {
	// First, try to unmarshal as a direct string
	var stringContent string
	if err := Unmarshal(data, &stringContent); err == nil {
		rc.ResponsesResponseInstructionsStr = &stringContent
		return nil
	}

	// Try to unmarshal as a direct array of ContentBlock
	var arrayContent []ResponsesMessage
	if err := Unmarshal(data, &arrayContent); err == nil {
		rc.ResponsesResponseInstructionsArray = arrayContent
		return nil
	}

	return fmt.Errorf("content field is neither a string nor an array of Messages")
}

type ResponsesPrompt struct {
	ID        string         `json:"id"`
	Variables map[string]any `json:"variables"`
	Version   *string        `json:"version,omitempty"`
}

type ResponsesParametersReasoning struct {
	Context         *string `json:"context,omitempty"`          // "auto" | "current_turn" | "all_turns" (which reasoning items are rendered back to the model on later turns)
	Effort          *string `json:"effort"`                     // "none" | "minimal" | "low" | "medium" | "high" | "xhigh" | "max" (any value other than "none" will enable reasoning)
	GenerateSummary *string `json:"generate_summary,omitempty"` // Deprecated: use summary instead
	Mode            *string `json:"mode,omitempty"`             // "standard" | "pro" (reasoning execution mode)
	Summary         *string `json:"summary"`                    // "auto" | "concise" | "detailed"
	MaxTokens       *int    `json:"max_tokens,omitempty"`       // Maximum number of tokens to generate for the reasoning output (required for anthropic)
	Type            *string `json:"type,omitempty"`             // Anthropic thinking.type: "between_tools" (no up-front thinking); independent of effort

	BlockBinding *ReasoningBlockBinding `json:"block_binding,omitempty"` // Anthropic thinking.block_binding; sent only to hosts that take it

	Experimental *ResponsesReasoningExperimental `json:"experimental,omitempty"` // OpenAI reasoning.experimental (persistent reasoning)
}

// ResponsesReasoningExperimental is OpenAI's reasoning.experimental object. Persistent asks the
// model to keep working toward the goal across tool calls until the deadline (gpt-6.3-astra,
// beta, Responses API only); OpenAI requires reasoning.effort to be left unset with it.
type ResponsesReasoningExperimental struct {
	Persistent *ResponsesReasoningPersistent `json:"persistent,omitempty"`
}

// ResponsesReasoningPersistent configures persistent reasoning. "24h" is the only deadline OpenAI
// accepts today; the value is forwarded as sent.
type ResponsesReasoningPersistent struct {
	Deadline *string `json:"deadline,omitempty"`
}

// ReasoningBlockBinding is Anthropic's thinking.block_binding: what the host does with a replayed
// thinking block bound to a different conversation. Anthropic-family hosts with the
// thinking-binding-controls beta receive it with thinking on; every other provider ignores it.
type ReasoningBlockBinding struct {
	PrefixMismatchBehavior *string `json:"prefix_mismatch_behavior,omitempty"` // "error" | "drop_block"
}

type ResponsesResponseConversationStruct struct {
	ID string `json:"id"` // The unique ID of the conversation
}

type ResponsesResponseError struct {
	// Type is present on the top-level `error` stream event used by Azure
	// OpenAI (for example, `too_many_requests`). It is optional on
	// `response.failed`, whose response.error object normally only contains
	// code and message.
	Type    string `json:"type,omitempty"`
	Code    string `json:"code"`    // The error code for the response
	Message string `json:"message"` // A human-readable description of the error
}

type ResponsesResponseIncompleteDetails struct {
	Reason string `json:"reason"` // The reason why the response is incomplete
}

// ResponsesResponse.Status values (OpenAI Responses API).
const (
	ResponsesResponseStatusInProgress = "in_progress"
	ResponsesResponseStatusCompleted  = "completed"
	ResponsesResponseStatusIncomplete = "incomplete"
	ResponsesResponseStatusFailed     = "failed"
	ResponsesResponseStatusCancelled  = "cancelled"
	ResponsesResponseStatusQueued     = "queued"
)

// ResponsesResponseIncompleteDetails.Reason values.
const (
	ResponsesResponseIncompleteReasonMaxOutputTokens = "max_output_tokens"
	ResponsesResponseIncompleteReasonContentFilter   = "content_filter"
	// ResponsesResponseIncompleteReasonReasoningDeadlineExceeded: a persistent-reasoning run
	// (reasoning.experimental.persistent) reached its deadline before finishing.
	ResponsesResponseIncompleteReasonReasoningDeadlineExceeded = "reasoning_deadline_exceeded"
)

// ResponsesStopDetails carries Anthropic's stop_details for a "refusal" stop_reason.
// Category and Explanation are null when the refusal maps to no named category;
// RecommendedModel names a model to retry directly when a fallback attempt was skipped.
type ResponsesStopDetails struct {
	Type             string  `json:"type"`
	Category         *string `json:"category,omitempty"`
	Explanation      *string `json:"explanation,omitempty"`
	RecommendedModel *string `json:"recommended_model,omitempty"`
	// FallbackCreditToken is the one-time credit redeemable on a manual retry to
	// avoid re-paying cache-write rates; null when no credit was minted.
	FallbackCreditToken *string `json:"fallback_credit_token,omitempty"`
	// FallbackHasPrefillClaim selects the retry body shape; absent means "unknown",
	// which callers must not collapse to false.
	FallbackHasPrefillClaim *bool `json:"fallback_has_prefill_claim,omitempty"`
}

// AvatarUsage is billable time a realtime avatar ran, at one price tier.
type AvatarUsage struct {
	Seconds float64    `json:"seconds"`
	Tier    AvatarTier `json:"tier,omitempty"` // Standard when empty
}

// DeepCopy returns a separate AvatarUsage with the same values, or nil for a nil receiver.
func (a *AvatarUsage) DeepCopy() *AvatarUsage {
	if a == nil {
		return nil
	}
	c := *a
	return &c
}

// AvatarTier names the rate an avatar's time bills at.
type AvatarTier string

const (
	AvatarTierStandard AvatarTier = "standard"
	AvatarTierCustom   AvatarTier = "custom"
)

type ResponsesResponseUsage struct {
	Estimation          *TokenUsageEstimation          `json:"estimation,omitempty"`
	Type                *string                        `json:"type,omitempty"`          // type field is sent by anthropic
	Model               *string                        `json:"model,omitempty"`         // model that produced this (iteration) attempt; sent on iterations[] for Anthropic server-side fallback
	InputTokens         int                            `json:"input_tokens"`            // Number of input tokens (prompt tokens + cached tokens)
	InputTokensDetails  *ResponsesResponseInputTokens  `json:"input_tokens_details"`    // Detailed breakdown of input tokens
	OutputTokens        int                            `json:"output_tokens"`           // Number of output tokens (completion tokens + reasoning tokens)
	OutputTokensDetails *ResponsesResponseOutputTokens `json:"output_tokens_details"`   // Detailed breakdown of output tokens	TotalTokens int `json:"total_tokens"` // Total number of tokens used
	TotalTokens         int                            `json:"total_tokens"`            // Total number of tokens used
	AudioSeconds        *float64                       `json:"audio_seconds,omitempty"` // Duration-based audio usage when tokens are unavailable
	Cost                *BifrostCost                   `json:"cost,omitempty"`          // Only for the providers which support cost calculation
	Iterations          []ResponsesResponseUsage       `json:"iterations,omitempty"`    // iterations field is sent by anthropic
	ToolUsage           *ToolUsage                     `json:"tool_usage,omitempty"`    // Server-side tool call counts; moved to the response's top-level tool_usage on the wire

	Avatar *AvatarUsage `json:"avatar,omitempty"` // Billable realtime avatar time

	// xAI-specific usage fields
	NumSourcesUsed             *int                                 `json:"num_sources_used,omitempty"`
	NumServerSideToolsUsed     *int                                 `json:"num_server_side_tools_used,omitempty"`
	CostInUsdTicks             *int64                               `json:"cost_in_usd_ticks,omitempty"`
	ServerSideToolUsageDetails *ResponsesServerSideToolUsageDetails `json:"server_side_tool_usage_details,omitempty"`
	ContextDetails             *ResponsesContextDetails             `json:"context_details,omitempty"`

	InputTokensExplicitZero  bool `json:"-"` // Preserve reported zeros when converting back to Chat.
	OutputTokensExplicitZero bool `json:"-"`
}

// PreserveTokenCountZeros retains presence for Responses-to-Chat conversion without
// changing the Responses wire format or keeping the provider response buffer.
func (u *ResponsesResponseUsage) PreserveTokenCountZeros(data []byte, inputPath, outputPath string) {
	if u == nil {
		return
	}
	counts := BifrostLLMUsage{PromptTokens: u.InputTokens, CompletionTokens: u.OutputTokens}
	counts.PreserveTokenCountZeros(data, inputPath, outputPath)
	u.InputTokensExplicitZero = counts.PromptTokensExplicitZero
	u.OutputTokensExplicitZero = counts.CompletionTokensExplicitZero
}

// NormalizeProviderCost mirrors BifrostLLMUsage.NormalizeProviderCost for the responses path.
func (u *ResponsesResponseUsage) NormalizeProviderCost() {
	if u == nil || u.Cost != nil {
		return
	}
	u.Cost = costFromUSDTicks(u.CostInUsdTicks)
}

// ResponsesServerSideToolUsageDetails holds per-tool call counts returned by xAI.
type ResponsesServerSideToolUsageDetails struct {
	WebSearchCalls       int `json:"web_search_calls"`
	XSearchCalls         int `json:"x_search_calls"`
	CodeInterpreterCalls int `json:"code_interpreter_calls"`
	FileSearchCalls      int `json:"file_search_calls"`
	MCPCalls             int `json:"mcp_calls"`
	DocumentSearchCalls  int `json:"document_search_calls"`
}

// ResponsesContextDetails holds the per-context token breakdown returned by xAI.
type ResponsesContextDetails struct {
	InputTokens  int `json:"input_tokens"`
	OutputTokens int `json:"output_tokens"`
}

type ResponsesResponseInputTokens struct {
	TextTokens  int `json:"text_tokens,omitempty"`  // Tokens for text input
	AudioTokens int `json:"audio_tokens,omitempty"` // Tokens for audio input
	ImageTokens int `json:"image_tokens,omitempty"` // Tokens for image input

	// For Providers which don't separate between cache creation and cache read tokens (like Openai, Gemini, etc), this is the total number of cached tokens read.
	CachedReadTokens        int                          `json:"cached_read_tokens"`
	CachedWriteTokens       int                          `json:"cached_write_tokens"`
	CachedWriteTokenDetails *ChatCachedWriteTokenDetails `json:"cached_write_token_details,omitempty"`

	// Parts of AudioTokens that Azure Voice Live handled with Azure Speech, which it bills at their own rates.
	StandardSpeechAudioTokens int `json:"standard_speech_audio_tokens,omitempty"`
	CustomSpeechAudioTokens   int `json:"custom_speech_audio_tokens,omitempty"`
}

// openAICacheWriteTokensDetails is OpenAI's per-lifetime cache write split.
type openAICacheWriteTokensDetails struct {
	TTL30mTokens int `json:"ttl_30m_tokens"`
	TTL12hTokens int `json:"ttl_12h_tokens"`
}

// UnmarshalJSON maps OpenAI's cached_tokens into CachedReadTokens for compatibility.
func (d *ResponsesResponseInputTokens) UnmarshalJSON(data []byte) error {
	var raw struct {
		TextTokens              int                            `json:"text_tokens"`
		AudioTokens             int                            `json:"audio_tokens"`
		ImageTokens             int                            `json:"image_tokens"`
		CachedReadTokens        int                            `json:"cached_read_tokens"`
		CachedWriteTokens       int                            `json:"cached_write_tokens"`
		CachedWriteTokenDetails *ChatCachedWriteTokenDetails   `json:"cached_write_token_details"`
		CachedTokens            *int                           `json:"cached_tokens"`
		CacheWriteTokens        *int                           `json:"cache_write_tokens"`
		CacheWriteTokensDetails *openAICacheWriteTokensDetails `json:"cache_write_tokens_details"`

		StandardSpeechAudioTokens int `json:"standard_speech_audio_tokens"`
		CustomSpeechAudioTokens   int `json:"custom_speech_audio_tokens"`
	}
	if err := Unmarshal(data, &raw); err != nil {
		return err
	}
	d.TextTokens = raw.TextTokens
	d.AudioTokens = raw.AudioTokens
	d.ImageTokens = raw.ImageTokens
	d.CachedReadTokens = raw.CachedReadTokens
	d.CachedWriteTokens = raw.CachedWriteTokens
	d.CachedWriteTokenDetails = raw.CachedWriteTokenDetails
	d.StandardSpeechAudioTokens = raw.StandardSpeechAudioTokens
	d.CustomSpeechAudioTokens = raw.CustomSpeechAudioTokens
	// OpenAI spec providers send just cached_tokens, not separate read and write tokens and we handle them as read tokens in pricing calculations.
	if raw.CachedTokens != nil && raw.CachedReadTokens == 0 && raw.CachedWriteTokens == 0 {
		d.CachedReadTokens = *raw.CachedTokens
	}
	// OpenAI's Responses API reports cache writes under cache_write_tokens (distinct from Bifrost's cached_write_tokens).
	if raw.CacheWriteTokens != nil && d.CachedWriteTokens == 0 {
		d.CachedWriteTokens = *raw.CacheWriteTokens
	}
	// OpenAI gpt-5.6+ splits writes by lifetime; fill Bifrost's buckets unless already set.
	if s := raw.CacheWriteTokensDetails; s != nil && (s.TTL30mTokens > 0 || s.TTL12hTokens > 0) {
		if d.CachedWriteTokenDetails == nil {
			d.CachedWriteTokenDetails = &ChatCachedWriteTokenDetails{}
		}
		if wd := d.CachedWriteTokenDetails; wd.CachedWriteTokens30m == 0 && wd.CachedWriteTokens12h == 0 {
			wd.CachedWriteTokens30m, wd.CachedWriteTokens12h = s.TTL30mTokens, s.TTL12hTokens
		}
	}
	return nil
}

// MarshalJSON emits cached_tokens (reads only, per the OpenAI spec and mirroring UnmarshalJSON above) alongside the individual fields.
// Cache writes are reported separately via cached_write_tokens and are excluded from cached_tokens so that
// OpenAI-spec consumers do not price cache writes as cache reads.
func (d ResponsesResponseInputTokens) MarshalJSON() ([]byte, error) {
	var split *openAICacheWriteTokensDetails // only OpenAI lifetimes; Anthropic 5m/1h are never relabelled
	if wd := d.CachedWriteTokenDetails; wd != nil && (wd.CachedWriteTokens30m > 0 || wd.CachedWriteTokens12h > 0) {
		split = &openAICacheWriteTokensDetails{TTL30mTokens: wd.CachedWriteTokens30m, TTL12hTokens: wd.CachedWriteTokens12h}
	}
	type raw struct {
		TextTokens              int                          `json:"text_tokens,omitempty"`
		AudioTokens             int                          `json:"audio_tokens,omitempty"`
		ImageTokens             int                          `json:"image_tokens,omitempty"`
		CachedReadTokens        int                          `json:"cached_read_tokens"`
		CachedWriteTokens       int                          `json:"cached_write_tokens"`
		CachedWriteTokenDetails *ChatCachedWriteTokenDetails `json:"cached_write_token_details,omitempty"`
		CachedTokens            int                          `json:"cached_tokens"`
		// OpenAI's field name for cache writes (mirrors cached_tokens for reads) so the
		// OpenAI SDK — which reads cache_write_tokens, not cached_write_tokens — finds it.
		CacheWriteTokens        int                            `json:"cache_write_tokens"`
		CacheWriteTokensDetails *openAICacheWriteTokensDetails `json:"cache_write_tokens_details,omitempty"`

		StandardSpeechAudioTokens int `json:"standard_speech_audio_tokens,omitempty"`
		CustomSpeechAudioTokens   int `json:"custom_speech_audio_tokens,omitempty"`
	}
	return MarshalSorted(raw{
		TextTokens:              d.TextTokens,
		AudioTokens:             d.AudioTokens,
		ImageTokens:             d.ImageTokens,
		CachedReadTokens:        d.CachedReadTokens,
		CachedWriteTokens:       d.CachedWriteTokens,
		CachedWriteTokenDetails: d.CachedWriteTokenDetails,
		CachedTokens:            d.CachedReadTokens,
		CacheWriteTokens:        d.CachedWriteTokens,
		CacheWriteTokensDetails: split,

		StandardSpeechAudioTokens: d.StandardSpeechAudioTokens,
		CustomSpeechAudioTokens:   d.CustomSpeechAudioTokens,
	})
}

type ResponsesResponseOutputTokens struct {
	TextTokens               int  `json:"text_tokens,omitempty"`
	AcceptedPredictionTokens int  `json:"accepted_prediction_tokens,omitempty"`
	AudioTokens              int  `json:"audio_tokens,omitempty"`
	ImageTokens              *int `json:"image_tokens,omitempty"`
	ReasoningTokens          int  `json:"reasoning_tokens"` // Required for few OpenAI models
	RejectedPredictionTokens int  `json:"rejected_prediction_tokens,omitempty"`
	CitationTokens           *int `json:"citation_tokens,omitempty"`
	// Deprecated: use ResponsesResponseUsage.ToolUsage.WebSearch. Populated, will be removed in 3.0.0.
	NumSearchQueries *int `json:"num_search_queries,omitempty"`

	// Parts of AudioTokens that Azure Voice Live handled with Azure Speech, which it bills at their own rates.
	StandardSpeechAudioTokens int `json:"standard_speech_audio_tokens,omitempty"`
	CustomSpeechAudioTokens   int `json:"custom_speech_audio_tokens,omitempty"`
}

// =============================================================================
// 2. INPUT MESSAGE STRUCTURES
// =============================================================================

type ResponsesMessageType string

const (
	ResponsesMessageTypeMessage              ResponsesMessageType = "message"
	ResponsesMessageTypeFileSearchCall       ResponsesMessageType = "file_search_call"
	ResponsesMessageTypeComputerCall         ResponsesMessageType = "computer_call"
	ResponsesMessageTypeComputerCallOutput   ResponsesMessageType = "computer_call_output"
	ResponsesMessageTypeWebSearchCall        ResponsesMessageType = "web_search_call"
	ResponsesMessageTypeWebFetchCall         ResponsesMessageType = "web_fetch_call"
	ResponsesMessageTypeFunctionCall         ResponsesMessageType = "function_call"
	ResponsesMessageTypeFunctionCallOutput   ResponsesMessageType = "function_call_output"
	ResponsesMessageTypeToolSearchCall       ResponsesMessageType = "tool_search_call"
	ResponsesMessageTypeToolSearchOutput     ResponsesMessageType = "tool_search_output"
	ResponsesMessageTypeCodeInterpreterCall  ResponsesMessageType = "code_interpreter_call"
	ResponsesMessageTypeLocalShellCall       ResponsesMessageType = "local_shell_call"
	ResponsesMessageTypeLocalShellCallOutput ResponsesMessageType = "local_shell_call_output"
	ResponsesMessageTypeShellCall            ResponsesMessageType = "shell_call"
	ResponsesMessageTypeShellCallOutput      ResponsesMessageType = "shell_call_output"
	ResponsesMessageTypeApplyPatchCall       ResponsesMessageType = "apply_patch_call"
	ResponsesMessageTypeApplyPatchCallOutput ResponsesMessageType = "apply_patch_call_output"
	ResponsesMessageTypeMCPCall              ResponsesMessageType = "mcp_call"
	ResponsesMessageTypeCustomToolCall       ResponsesMessageType = "custom_tool_call"
	ResponsesMessageTypeCustomToolCallOutput ResponsesMessageType = "custom_tool_call_output"
	ResponsesMessageTypeImageGenerationCall  ResponsesMessageType = "image_generation_call"
	ResponsesMessageTypeMCPListTools         ResponsesMessageType = "mcp_list_tools"
	ResponsesMessageTypeMCPApprovalRequest   ResponsesMessageType = "mcp_approval_request"
	ResponsesMessageTypeMCPApprovalResponses ResponsesMessageType = "mcp_approval_response"
	ResponsesMessageTypeReasoning            ResponsesMessageType = "reasoning"
	ResponsesMessageTypeItemReference        ResponsesMessageType = "item_reference"
	ResponsesMessageTypeRefusal              ResponsesMessageType = "refusal"
	ResponsesMessageTypeCompaction           ResponsesMessageType = "compaction"
	ResponsesMessageTypeAdditionalTools      ResponsesMessageType = "additional_tools"
	ResponsesMessageTypeAdvisorCall          ResponsesMessageType = "advisor_call"         // Anthropic advisor server tool (server_tool_use + advisor_tool_result)
	ResponsesMessageTypeConfigurationUpdate  ResponsesMessageType = "configuration_update" // OpenAI mid-conversation reasoning effort change
	ResponsesMessageTypeAgentMessage         ResponsesMessageType = "agent_message"        // Codex multi-agent message between agents: author and recipient, no role
)

// OpenAI's persistent-reasoning items (gpt-6.3-astra), carried verbatim (see isPersistentReasoningItem).
const (
	ResponsesMessageTypeReasoningDeadline   ResponsesMessageType = "reasoning_deadline"    // deadline set, renewed or started: deadline, reason
	ResponsesMessageTypeCurrentTimeReminder ResponsesMessageType = "current_time_reminder" // current_time
	ResponsesMessageTypeClockCall           ResponsesMessageType = "clock_call"
	ResponsesMessageTypeClockCallOutput     ResponsesMessageType = "clock_call_output"
)

// OpenAI's video_read items (gpt-6.3-astra), carried verbatim (see isVideoReadItem).
const (
	ResponsesMessageTypeVideoReadCall           ResponsesMessageType = "video_read_call"
	ResponsesMessageTypeVideoReadCallOutput     ResponsesMessageType = "video_read_call_output"     // client-mode result: frames and audio as data URLs
	ResponsesMessageTypeVideoMetadataCall       ResponsesMessageType = "video_metadata_call"        // carries the video's file_id (server) or video_id (client)
	ResponsesMessageTypeVideoMetadataCallOutput ResponsesMessageType = "video_metadata_call_output" // duration, size, fps, has_audio
)

// ResponsesMessage is a union type that can contain different types of input items
// Only one of the fields should be set at a time
type ResponsesMessage struct {
	ID     *string               `json:"id,omitempty"` // Common ID field for most item types
	Type   *ResponsesMessageType `json:"type,omitempty"`
	Status *string               `json:"status,omitempty"` // "in_progress" | "completed" | "incomplete" | "interpreting" | "failed"
	// Phase labels an assistant message as intermediate "commentary" or completed "final_answer".
	// Required on gpt-5.3-codex+ history replay; dropping it causes significant performance degradation.
	// See https://developers.openai.com/api/docs/guides/prompt-guidance
	Phase *string `json:"phase,omitempty"`

	Role    *ResponsesMessageRoleType `json:"role,omitempty"`
	Content *ResponsesMessageContent  `json:"content,omitempty"`

	// OutputConfig carries a per-message effort override on a system item (Anthropic's
	// mid-conversation output_config); providers without the concept drop it.
	OutputConfig *ResponsesMessageOutputConfig `json:"output_config,omitempty"`

	// Author and Recipient are required on multi-agent collab_tool_call items.
	// Preserved as raw JSON to survive bifrost round-trip without schema coupling.
	Author    json.RawMessage `json:"author,omitempty"`
	Recipient json.RawMessage `json:"recipient,omitempty"`

	// Discovered tool_search_output tools. Programmatic callers must set this,
	// not ResponsesMCPListTools.Tools, because the entries are ResponsesTool-shaped.
	ToolSearchOutputTools json.RawMessage `json:"-"`

	// Tools declared by a codex additional_tools item, surfaced so providers that
	// reject the item type can hoist them into the top-level tools param.
	AdditionalTools json.RawMessage `json:"-"`

	// ProviderNativeParts carries a provider's own response fragment for this item when
	// the canonical shape cannot hold it losslessly, so a native-surface integration can
	// re-emit exactly what the provider sent. Currently Gemini's server-side
	// toolCall/toolResponse parts: the web_search_call item keeps their queries, but not
	// the raw tool response or the thoughtSignature bytes Gemini demands back on replay.
	// The non-streaming path carries these on the response's ProviderExtraFields; a
	// per-chunk stream item has no such field, which is what this one supplies.
	//
	// json:"-" like the two above: it rides the in-process item between a provider and an
	// integration and is never part of the public wire shape.
	ProviderNativeParts json.RawMessage `json:"-"`

	*ResponsesToolMessage // For Tool calls and outputs

	CacheControl *CacheControl `json:"cache_control,omitempty"` // Carries cache_control for function_call and function_call_output message types

	// Reasoning
	// gpt-oss models include only reasoning_text content blocks in a message, while other openai models include summaries+encrypted_content
	*ResponsesReasoning

	// rawPreserved preserves codex `tool_search_call` / `tool_search_output` /
	// `additional_tools` items verbatim. OpenAI's Responses API accepts these
	// natively, but Bifrost's typed schema doesn't model them:
	// tool_search_call's `arguments` is a JSON object — unlike function_call's
	// string — and tool_search_output / additional_tools carry `tools` arrays
	// whose entries (per-entry `type` discriminators, function parameters,
	// nested namespace tool lists) don't fit any typed tool shape; a typed
	// decode promotes them into the embedded mcp_list_tools fields and strips
	// required fields. Rather than fail to deserialize the whole input array
	// or drop/mangle these items, we round-trip the original bytes unchanged.
	// OpenAI's `configuration_update` item is preserved the same way: its
	// `reasoning` object has no typed field and OpenAI requires it.
	// Set by UnmarshalJSON, emitted by MarshalJSON; nil for every other type.
	rawPreserved []byte
}

// isRawPreservedItem reports whether t is an item type that Bifrost preserves
// verbatim rather than modelling field-by-field (see rawPreserved).
func isRawPreservedItem(t string) bool {
	return t == string(ResponsesMessageTypeToolSearchCall) ||
		t == string(ResponsesMessageTypeToolSearchOutput) ||
		t == string(ResponsesMessageTypeAdditionalTools) ||
		t == string(ResponsesMessageTypeConfigurationUpdate) ||
		isVideoReadItem(t) ||
		isPersistentReasoningItem(t)
}

// isPersistentReasoningItem reports whether t is one of the items OpenAI emits around a
// persistent-reasoning run. The server runs the clock itself, so Bifrost only replays them.
func isPersistentReasoningItem(t string) bool {
	return t == string(ResponsesMessageTypeReasoningDeadline) ||
		t == string(ResponsesMessageTypeCurrentTimeReminder) ||
		t == string(ResponsesMessageTypeClockCall) ||
		t == string(ResponsesMessageTypeClockCallOutput)
}

// isVideoReadItem reports whether t is one of OpenAI's video_read items. They are carried
// verbatim: Bifrost only routes them, and a client-mode output holds every sampled frame and
// the audio track as data URLs that nothing in the gateway needs to decode.
func isVideoReadItem(t string) bool {
	return t == string(ResponsesMessageTypeVideoReadCall) ||
		t == string(ResponsesMessageTypeVideoReadCallOutput) ||
		t == string(ResponsesMessageTypeVideoMetadataCall) ||
		t == string(ResponsesMessageTypeVideoMetadataCallOutput)
}

// UnmarshalJSON preserves codex tool_search/additional_tools items verbatim
// (see rawPreserved) and otherwise normalizes function/tool-call arguments
// before decoding the rest of the item. OpenAI's Responses API serializes
// `function_call` `arguments` as a JSON string, but `tool_search_call` items
// serialize `arguments` as a JSON object — e.g. {} while in_progress and
// {"query":"...","limit":10} when completed. The embedded
// ResponsesToolMessage.Arguments field is a *string, so an object value makes
// a plain decode fail with "Mismatch type string with value object", which
// silently drops the item mid-stream and hangs streaming clients. We shadow
// `arguments` as raw JSON, decode everything else as usual, then store the
// canonical stringified form.
func (m *ResponsesMessage) UnmarshalJSON(data []byte) error {
	// Clear the receiver first so a reused instance never retains a stale
	// rawPreserved (or other fields) from a prior decode — unmarshalling a
	// non-preserved payload must not leave preserved bytes that MarshalJSON
	// would then re-emit.
	*m = ResponsesMessage{}
	if t := gjson.GetBytes(data, "type").String(); isRawPreservedItem(t) {
		mt := ResponsesMessageType(t)
		m.Type = &mt
		// Surface the identity fields too, so converters can pair a tool_search_call with
		// its output and give the Anthropic blocks they rebuild a stable id.
		if id := gjson.GetBytes(data, "id"); id.Type == gjson.String && id.String() != "" {
			m.ID = Ptr(id.String())
		}
		if status := gjson.GetBytes(data, "status"); status.Type == gjson.String && status.String() != "" {
			m.Status = Ptr(status.String())
		}
		if callID := gjson.GetBytes(data, "call_id"); callID.Type == gjson.String && callID.String() != "" {
			m.ResponsesToolMessage = &ResponsesToolMessage{CallID: Ptr(callID.String())}
		}
		// Anthropic tool_search_call replays carry the search variant and discovered tools; OpenAI items carry neither.
		if t == string(ResponsesMessageTypeToolSearchCall) {
			if name := gjson.GetBytes(data, "name"); name.Type == gjson.String && name.String() != "" {
				if m.ResponsesToolMessage == nil {
					m.ResponsesToolMessage = &ResponsesToolMessage{}
				}
				m.Name = new(name.String())
			}
			var toolReferences []string
			for _, ref := range gjson.GetBytes(data, "tool_references").Array() {
				if ref.Type == gjson.String && ref.String() != "" {
					toolReferences = append(toolReferences, ref.String())
				}
			}
			if len(toolReferences) > 0 {
				if m.ResponsesToolMessage == nil {
					m.ResponsesToolMessage = &ResponsesToolMessage{}
				}
				m.ResponsesToolSearchCall = &ResponsesToolSearchCall{ToolReferences: toolReferences}
			}
		}
		// Also surface `arguments` (a JSON object for tool_search_call) so downstream
		// consumers that read Arguments keep working; MarshalJSON still re-emits the
		// preserved bytes verbatim, so this is additive and does not affect round-trip.
		m.setToolArguments(json.RawMessage(gjson.GetBytes(data, "arguments").Raw))
		// Same rationale for `execution`: Codex reads it to decide whether to
		// dispatch the call client-side, and returning early here skips the
		// field-level decode that would otherwise populate it.
		if execution := gjson.GetBytes(data, "execution"); execution.Type == gjson.String && execution.String() != "" {
			if m.ResponsesToolMessage == nil {
				m.ResponsesToolMessage = &ResponsesToolMessage{}
			}
			m.Execution = Ptr(execution.String())
		}
		// tool_search_output carries the discovered tool list; surface it for the
		// same reason. Held as raw JSON because the embedded ResponsesMCPListTools
		// decode drops the per-tool type discriminator.
		if t == string(ResponsesMessageTypeToolSearchOutput) {
			if tools := gjson.GetBytes(data, "tools"); tools.IsArray() {
				m.ToolSearchOutputTools = json.RawMessage(tools.Raw)
			}
		}
		// A Gemini tool search item carries the signature Google needs back on replay.
		if t == string(ResponsesMessageTypeToolSearchCall) || t == string(ResponsesMessageTypeToolSearchOutput) {
			if ec := gjson.GetBytes(data, "encrypted_content"); ec.Type == gjson.String && ec.String() != "" {
				m.ResponsesReasoning = &ResponsesReasoning{EncryptedContent: Ptr(ec.String())}
			}
		}
		// additional_tools carries the codex tool declarations; same rationale.
		if t == string(ResponsesMessageTypeAdditionalTools) {
			if tools := gjson.GetBytes(data, "tools"); tools.IsArray() {
				m.AdditionalTools = json.RawMessage(tools.Raw)
			}
		}
		m.rawPreserved = append([]byte(nil), data...)
		return nil
	}

	type Alias ResponsesMessage
	aux := &struct {
		Arguments json.RawMessage `json:"arguments,omitempty"`
		*Alias
	}{
		Alias: (*Alias)(m),
	}

	if err := Unmarshal(data, aux); err != nil {
		return err
	}

	m.setToolArguments(aux.Arguments)

	// Gemini-shaped histories can carry a reasoning item's summary under a
	// "reasoning" wrapper instead of OpenAI's top-level field. Lift it so the text
	// survives to the provider; a top-level summary always wins.
	if m.Type != nil && *m.Type == ResponsesMessageTypeReasoning &&
		(m.ResponsesReasoning == nil || m.ResponsesReasoning.Summary == nil) {
		m.liftReasoningWrapper(data)
	}

	// The embedded ResponsesMCPListTools decode of `tools` drops the type
	// discriminator, so capture the raw array and skip that lossy parse.
	if m.Type != nil && *m.Type == ResponsesMessageTypeToolSearchOutput {
		var probe struct {
			Tools json.RawMessage `json:"tools,omitempty"`
		}
		if err := Unmarshal(data, &probe); err == nil && len(probe.Tools) > 0 && string(probe.Tools) != "null" {
			m.ToolSearchOutputTools = probe.Tools
		}
		if m.ResponsesToolMessage != nil {
			m.ResponsesMCPListTools = nil
		}
	}

	return nil
}

// liftReasoningWrapper reads a reasoning item's {"reasoning":{"summary":[...],
// "encrypted_content":"..."}} wrapper into the embedded ResponsesReasoning. Plain
// string summary entries become summary_text blocks; object entries decode as-is
// and default their type to summary_text. Fields already set from the top-level
// shape are left alone. No-op when the wrapper is absent or carries neither field.
func (m *ResponsesMessage) liftReasoningWrapper(data []byte) {
	wrapper := gjson.GetBytes(data, "reasoning")
	if !wrapper.IsObject() {
		return
	}
	summary := wrapper.Get("summary")
	encrypted := wrapper.Get("encrypted_content")
	if !summary.IsArray() && encrypted.Type != gjson.String {
		return
	}
	reasoning := m.ResponsesReasoning
	if reasoning == nil {
		reasoning = &ResponsesReasoning{}
	}
	if summary.IsArray() && reasoning.Summary == nil {
		entries := summary.Array()
		reasoning.Summary = make([]ResponsesReasoningSummary, 0, len(entries))
		for _, entry := range entries {
			switch {
			case entry.Type == gjson.String:
				reasoning.Summary = append(reasoning.Summary, ResponsesReasoningSummary{
					Type: ResponsesReasoningContentBlockTypeSummaryText,
					Text: entry.String(),
				})
			case entry.IsObject():
				var block ResponsesReasoningSummary
				if err := Unmarshal([]byte(entry.Raw), &block); err != nil {
					continue
				}
				if block.Type == "" {
					block.Type = ResponsesReasoningContentBlockTypeSummaryText
				}
				reasoning.Summary = append(reasoning.Summary, block)
			}
		}
	}
	if encrypted.Type == gjson.String && reasoning.EncryptedContent == nil {
		reasoning.EncryptedContent = Ptr(encrypted.String())
	}
	m.ResponsesReasoning = reasoning
}

// setToolArguments normalizes a raw tool-call `arguments` value and records it on
// the message when present and non-null, initializing the tool-message wrapper as
// needed. Shared by the tool_search and function/tool-call decode paths so their
// null handling can't drift apart.
func (m *ResponsesMessage) setToolArguments(raw json.RawMessage) {
	if len(raw) == 0 || string(raw) == "null" {
		return
	}
	args := responsesToolArgumentsToString(raw)
	if m.ResponsesToolMessage == nil {
		m.ResponsesToolMessage = &ResponsesToolMessage{}
	}
	m.Arguments = &args
}

// responsesToolArgumentsToString normalizes a function/tool-call `arguments`
// value into the stringified-JSON form expected downstream. function_call items
// send a JSON string; tool_search_call items send a JSON object. Both are
// accepted, with the object preserved as its raw JSON text.
func responsesToolArgumentsToString(raw json.RawMessage) string {
	var str string
	if err := Unmarshal(raw, &str); err == nil {
		return str
	}
	return string(raw)
}

// MarshalJSON preserves OpenAI's per-item argument shape after UnmarshalJSON
// normalizes both forms into the internal string field.
func (m ResponsesMessage) MarshalJSON() ([]byte, error) {
	type Alias ResponsesMessage

	// Items decoded through the raw-preserved fast path are re-emitted byte for
	// byte. That path deliberately skips field-level decoding, so the struct holds
	// only Type plus the few fields surfaced for downstream readers — marshalling
	// from those fields would silently drop everything else on the item (id,
	// status, call_id, per-tool type discriminators), which OpenAI then rejects.
	if len(m.rawPreserved) > 0 {
		return append([]byte(nil), m.rawPreserved...), nil
	}

	// Re-emit the raw tools captured during unmarshal so the type discriminator survives.
	if m.Type != nil && *m.Type == ResponsesMessageTypeToolSearchOutput {
		aux := &struct {
			Arguments json.RawMessage `json:"arguments,omitempty"`
			Tools     json.RawMessage `json:"tools,omitempty"`
			Summary   json.RawMessage `json:"summary,omitempty"` // shadows the reasoning summary a signature-only ResponsesReasoning would emit as null
			Error     json.RawMessage `json:"error,omitempty"`   // shadows the in-memory failure text; tool_search_output has no error field
			Output    json.RawMessage `json:"output,omitempty"`  // shadows the in-memory no-match message; it has no output field either
			*Alias
		}{
			Alias: (*Alias)(&m),
		}
		if m.ToolSearchOutputTools != nil {
			aux.Tools = m.ToolSearchOutputTools
		}
		if m.ResponsesToolMessage != nil && m.Arguments != nil {
			aux.Arguments = json.RawMessage(*m.Arguments)
		}
		return MarshalSorted(aux)
	}

	aux := &struct {
		Arguments json.RawMessage `json:"arguments,omitempty"`
		Summary   json.RawMessage `json:"summary,omitempty"`
		*Alias
	}{
		Alias: (*Alias)(&m),
	}

	// summary is a reasoning-item field; OpenAI rejects an empty one on any other item type.
	if m.ResponsesReasoning != nil &&
		(len(m.ResponsesReasoning.Summary) > 0 || m.Type == nil || *m.Type == ResponsesMessageTypeReasoning) {
		encoded, err := Marshal(m.ResponsesReasoning.Summary)
		if err != nil {
			return nil, err
		}
		aux.Summary = encoded
	}

	if m.ResponsesToolMessage != nil && m.Arguments != nil {
		if m.Type != nil && *m.Type == ResponsesMessageTypeToolSearchCall {
			aux.Arguments = json.RawMessage(*m.Arguments)
		} else {
			encoded, err := Marshal(*m.Arguments)
			if err != nil {
				return nil, err
			}
			aux.Arguments = encoded
		}
	}

	return MarshalSorted(aux)
}

// ResponsesMessageOutputConfig is the per-message generation override a system item can
// carry. It mirrors Anthropic's mid-conversation output_config (beta
// mid-conversation-output-config-2026-07-01): a role:"system" item with empty content and
// an effort changes the effort level from that point on without invalidating the cached
// prefix. Effort uses the same vocabulary as ResponsesParametersReasoning.Effort. Only
// providers with a native equivalent forward it; the rest drop the item and run the reply at
// the effort in effect (PerMessageEffortInEffect) instead of the request-level one.
type ResponsesMessageOutputConfig struct {
	Effort *string `json:"effort,omitempty"` // "low" | "medium" | "high" | "xhigh" | "max"
}

// IsEffortOnlySystemItem reports whether m is a system or developer item that exists solely
// to carry a per-message effort override: it has an OutputConfig and no content. Providers
// without a native equivalent drop such an item rather than forwarding an empty system turn.
func (m *ResponsesMessage) IsEffortOnlySystemItem() bool {
	if m == nil || m.OutputConfig == nil || m.Role == nil {
		return false
	}
	if *m.Role != ResponsesInputMessageRoleSystem && *m.Role != ResponsesInputMessageRoleDeveloper {
		return false
	}
	if m.Content == nil {
		return true
	}
	if m.Content.ContentStr != nil && *m.Content.ContentStr != "" {
		return false
	}
	return len(m.Content.ContentBlocks) == 0
}

// PerMessageEffort applies Anthropic's per-message effort rules to messages walked in order:
// a change directly after a user turn with new input sets the level for the reply to that
// turn, and anywhere else it waits for the next such turn. A turn of only tool results is not
// new input. The zero value has no per-message effort in effect.
// https://platform.claude.com/docs/en/build-with-claude/effort-per-message
type PerMessageEffort struct {
	inEffect, pending string
	afterUserInput    bool
}

// Change records a system message carrying output_config.effort.
func (p *PerMessageEffort) Change(effort string) {
	if p.afterUserInput {
		p.inEffect, p.pending = effort, ""
		return
	}
	p.pending = effort
}

// UserInput records a user turn with new input.
func (p *PerMessageEffort) UserInput() {
	if p.pending != "" {
		p.inEffect, p.pending = p.pending, ""
	}
	p.afterUserInput = true
}

// OtherTurn records an assistant turn or a user turn of only tool results.
func (p *PerMessageEffort) OtherTurn() { p.afterUserInput = false }

// InEffect returns the per-message effort that governs the reply, or "" when none does.
func (p *PerMessageEffort) InEffect() string { return p.inEffect }

// HasPerMessageOutputConfig reports whether any item carries OutputConfig. It is the cheap check
// that keeps requests without per-message effort out of the full walk.
func HasPerMessageOutputConfig(input []ResponsesMessage) bool {
	for i := range input {
		if input[i].OutputConfig != nil {
			return true
		}
	}
	return false
}

// PerMessageEffortInEffect returns the per-message effort (ResponsesMessage.OutputConfig) that
// governs the reply to input, or "" when the request-level effort applies.
func PerMessageEffortInEffect(input []ResponsesMessage) string {
	var p PerMessageEffort
	for i := range input {
		m := &input[i]
		if m.Role == nil || (m.Type != nil && *m.Type != ResponsesMessageTypeMessage) {
			p.OtherTurn()
			continue
		}
		switch *m.Role {
		case ResponsesInputMessageRoleSystem, ResponsesInputMessageRoleDeveloper:
			if m.OutputConfig != nil && m.OutputConfig.Effort != nil && *m.OutputConfig.Effort != "" {
				p.Change(*m.OutputConfig.Effort)
			}
		case ResponsesInputMessageRoleUser:
			if m.Content != nil && ((m.Content.ContentStr != nil && *m.Content.ContentStr != "") || len(m.Content.ContentBlocks) > 0) {
				p.UserInput()
			} else {
				p.OtherTurn()
			}
		default:
			p.OtherTurn()
		}
	}
	return p.InEffect()
}

// HoistPerMessageEffort returns r prepared for a wire without per-message effort: effort-only
// system items are dropped, other items lose OutputConfig, and the effort in effect for the reply
// replaces Params.Reasoning.Effort, except with reasoning off or between_tools, where Anthropic
// rejects a per-message change. r is returned as is when no item carries OutputConfig.
func (r *BifrostResponsesRequest) HoistPerMessageEffort() *BifrostResponsesRequest {
	if r == nil || !HasPerMessageOutputConfig(r.Input) {
		return r
	}
	cp := *r
	cp.Input = make([]ResponsesMessage, 0, len(r.Input))
	for _, m := range r.Input {
		if m.OutputConfig != nil {
			if m.IsEffortOnlySystemItem() {
				continue
			}
			m.OutputConfig = nil
		}
		cp.Input = append(cp.Input, m)
	}
	effort := PerMessageEffortInEffect(r.Input)
	if effort == "" || effort == "none" {
		return &cp
	}
	var params ResponsesParameters
	if r.Params != nil {
		params = *r.Params
	}
	var reasoning ResponsesParametersReasoning
	if params.Reasoning != nil {
		reasoning = *params.Reasoning
		if (reasoning.Effort != nil && *reasoning.Effort == "none") || (reasoning.Type != nil && *reasoning.Type == "between_tools") {
			return &cp
		}
	}
	reasoning.Effort = &effort
	params.Reasoning = &reasoning
	cp.Params = &params
	return &cp
}

type ResponsesMessageRoleType string

const (
	ResponsesInputMessageRoleAssistant ResponsesMessageRoleType = "assistant"
	ResponsesInputMessageRoleUser      ResponsesMessageRoleType = "user"
	ResponsesInputMessageRoleSystem    ResponsesMessageRoleType = "system"
	ResponsesInputMessageRoleDeveloper ResponsesMessageRoleType = "developer"
)

// ResponsesMessageContent is a union type that can be either a string or array of content blocks
type ResponsesMessageContent struct {
	ContentStr *string // Simple text content

	// Output will ALWAYS be an array of content blocks
	ContentBlocks []ResponsesMessageContentBlock // Rich content with multiple media types
}

// MarshalJSON implements custom JSON marshalling for ResponsesMessageContent.
// It marshals either ContentStr or ContentBlocks directly without wrapping.
func (rc ResponsesMessageContent) MarshalJSON() ([]byte, error) {
	// Validation: ensure only one field is set at a time
	if rc.ContentStr != nil && rc.ContentBlocks != nil {
		return nil, fmt.Errorf("both ResponsesMessageContentStr and ResponsesMessageContentBlocks are set; only one should be non-nil")
	}

	if rc.ContentStr != nil {
		return MarshalSorted(*rc.ContentStr)
	}
	if rc.ContentBlocks != nil {
		return MarshalSorted(rc.ContentBlocks)
	}
	// Empty content: emit "" rather than null. The OpenAI Responses API rejects
	// null content (it must be a string or array), and "" is a valid string.
	return MarshalSorted("")
}

// UnmarshalJSON implements custom JSON unmarshalling for ResponsesMessageContent.
// It determines whether "content" is a string or array and assigns to the appropriate field.
// It also handles direct string/array content without a wrapper object.
func (rc *ResponsesMessageContent) UnmarshalJSON(data []byte) error {
	// Peek the first non-whitespace byte to pick the decode path directly: a
	// failed whole-value unmarshal attempt still builds and discards a full DOM,
	// and content is the largest field in a multimodal request.
	for _, b := range data {
		switch b {
		case ' ', '\t', '\r', '\n':
			continue
		case '"':
			var stringContent string
			if err := Unmarshal(data, &stringContent); err != nil {
				return fmt.Errorf("content field is neither a string nor an array of Content blocks")
			}
			rc.ContentStr = &stringContent
			return nil
		case '[':
			var arrayContent []ResponsesMessageContentBlock
			if err := Unmarshal(data, &arrayContent); err != nil {
				return fmt.Errorf("content field is neither a string nor an array of Content blocks")
			}
			rc.ContentBlocks = arrayContent
			return nil
		case 'n':
			// A null content is valid per the OpenAI spec. Decoding null into a
			// string yields "", matching what the previous try-string-first
			// implementation produced.
			var nullContent string
			if err := Unmarshal(data, &nullContent); err != nil {
				return fmt.Errorf("content field is neither a string nor an array of Content blocks")
			}
			rc.ContentStr = &nullContent
			return nil
		}
		break
	}
	return fmt.Errorf("content field is neither a string nor an array of Content blocks")
}

type ResponsesMessageContentBlockType string

// ResponsesInputMessageContentBlockTypeVideoReference is OpenAI's input_video_reference: a video
// for the video_read tool, by file_id (server execution) or video_id (client execution).
const ResponsesInputMessageContentBlockTypeVideoReference ResponsesMessageContentBlockType = "input_video_reference"

const (
	ResponsesInputMessageContentBlockTypeText          ResponsesMessageContentBlockType = "input_text"
	ResponsesInputMessageContentBlockTypeImage         ResponsesMessageContentBlockType = "input_image"
	ResponsesInputMessageContentBlockTypeFile          ResponsesMessageContentBlockType = "input_file"
	ResponsesInputMessageContentBlockTypeAudio         ResponsesMessageContentBlockType = "input_audio"
	ResponsesInputMessageContentBlockTypeContainer     ResponsesMessageContentBlockType = "input_container" // Anthropic-only: file staged into the code-execution container input dir
	ResponsesInputMessageContentBlockTypeToolReference ResponsesMessageContentBlockType = "tool_reference"  // Anthropic-only: deferred tool loaded by a client tool_result (custom tool search)

	ResponsesOutputMessageContentTypeText      ResponsesMessageContentBlockType = "output_text"
	ResponsesOutputMessageContentTypeRefusal   ResponsesMessageContentBlockType = "refusal"
	ResponsesOutputMessageContentTypeReasoning ResponsesMessageContentBlockType = "reasoning_text"

	// Part type on response.reasoning_summary_part.{added,done}, where the event's
	// part field is required.
	ResponsesOutputMessageContentTypeSummaryText ResponsesMessageContentBlockType = "summary_text"

	// gemini sends rendered content in google search results
	ResponsesOutputMessageContentTypeRenderedContent ResponsesMessageContentBlockType = "rendered_content"

	ResponsesOutputMessageContentTypeCompaction ResponsesMessageContentBlockType = "compaction"

	// ResponsesOutputMessageContentTypeFallback marks a server-side fallback handoff
	// boundary in the output (Anthropic server-side-fallback-2026-06-01).
	ResponsesOutputMessageContentTypeFallback ResponsesMessageContentBlockType = "fallback"

	// Mid-conversation tool changes (Anthropic beta mid-conversation-tool-changes /
	// inline-tools): blocks on a role:"system" input item that add or withdraw one tool
	// from that point onward without touching the tools array. The block's ToolChange
	// names or defines the tool.
	ResponsesInputMessageContentBlockTypeToolAddition ResponsesMessageContentBlockType = "tool_addition"
	ResponsesInputMessageContentBlockTypeToolRemoval  ResponsesMessageContentBlockType = "tool_removal"
)

// ResponsesToolChangeTarget is the `tool` of a tool_addition / tool_removal block: a
// discriminated union on Type. tool_reference names a tools[] entry (Name);
// mcp_tool_reference names one MCP tool (ServerName, Name); mcp_toolset_reference names a
// whole MCP server (ServerName); tool_definition carries the tool itself (Definition), the
// same object a tools[] entry holds. A tool_removal is always a reference.
type ResponsesToolChangeTarget struct {
	Type       string         `json:"type"`
	Name       *string        `json:"name,omitempty"`
	ServerName *string        `json:"server_name,omitempty"`
	Definition *ResponsesTool `json:"definition,omitempty"`
}

const (
	ResponsesToolChangeTargetTypeToolReference       = "tool_reference"
	ResponsesToolChangeTargetTypeMCPToolReference    = "mcp_tool_reference"
	ResponsesToolChangeTargetTypeMCPToolsetReference = "mcp_toolset_reference"
	ResponsesToolChangeTargetTypeToolDefinition      = "tool_definition"
)

// ResponsesMessageContentBlock represents different types of content (text, image, file, audio)
// Only one of the content type fields should be set
type ResponsesMessageContentBlock struct {
	Type      ResponsesMessageContentBlockType `json:"type"`
	FileID    *string                          `json:"file_id,omitempty"` // Reference to uploaded file
	Text      *string                          `json:"text,omitempty"`
	Signature *string                          `json:"signature,omitempty"` // Signature of the content (for reasoning)
	ToolName  *string                          `json:"tool_name,omitempty"` // Deferred tool named by a tool_reference block
	// EncryptedContent is required on reasoning content blocks during history replay.
	// OpenAI returns it alongside summary_text blocks; it must be echoed back verbatim.
	EncryptedContent *string `json:"encrypted_content,omitempty"`

	*ResponsesInputMessageContentBlockImage
	*ResponsesInputMessageContentBlockFile
	Audio *ResponsesInputMessageContentBlockAudio `json:"input_audio,omitempty"`
	// AudioURL and AudioFormat are the flat input_audio shape (OpenAI gpt-6.3-astra): a data URL,
	// or file_id, instead of the nested input_audio object. AudioFormat is set for raw PCM only.
	AudioURL    *string                    `json:"audio_url,omitempty"`
	AudioFormat *ResponsesInputAudioFormat `json:"format,omitempty"`
	// VideoID and Execution belong to input_video_reference: a server-run video_read takes the
	// video by FileID, a client-run one by the caller's own VideoID.
	VideoID   *string `json:"video_id,omitempty"`
	Execution *string `json:"execution,omitempty"`

	*ResponsesOutputMessageContentText            // Normal text output from the model
	*ResponsesOutputMessageContentRefusal         // Model refusal to answer
	*ResponsesOutputMessageContentRenderedContent // Rendered content from search entry point
	*ResponsesOutputMessageContentCompaction      // Compaction content from the model
	*ResponsesOutputMessageContentFallback        // Server-side fallback handoff boundary (from/to model)

	ToolChange *ResponsesToolChangeTarget `json:"tool,omitempty"` // tool_addition / tool_removal: the tool named or defined

	// Not in OpenAI's schemas, but sent by a few providers (Anthropic, Bedrock are some of them)
	CacheControl *CacheControl `json:"cache_control,omitempty"`
	Citations    *Citations    `json:"citations,omitempty"`

	// MediaResolution carries Gemini's per-part Part.mediaResolution, which overrides the
	// request-level generationConfig.mediaResolution for this block alone. It lives on the
	// block rather than on the image sub-struct because per-part resolution applies to PDFs
	// and file URIs too, which arrive as file blocks. Providers that have no equivalent
	// simply never read it, so it drops itself on a cross-provider fallback.
	MediaResolution *MediaResolution `json:"media_resolution,omitempty"`

	// VideoMetadata carries Gemini's per-part Part.videoMetadata (clip range, frame rate) for a video block.
	VideoMetadata *VideoMetadata `json:"video_metadata,omitempty"`

	// PromptCacheBreakpoint marks an explicit prompt-cache breakpoint on this block (OpenAI gpt-5.6+).
	PromptCacheBreakpoint *PromptCacheBreakpoint `json:"prompt_cache_breakpoint,omitempty"`

	// GuardContent marks this text block for selective guardrail evaluation (Bedrock).
	GuardContent *GuardContent `json:"guard_content,omitempty"`
}

// GuardContent scopes a guardrail to the text block it annotates. Bedrock Converse renders
// the block as a guardContent entry and InvokeModel as an inline
// <amazon-bedrock-guardrails-guardContent_{suffix}> span; once any block in a request is
// marked, AWS evaluates only the marked blocks. Qualifiers are the AWS content qualifiers
// ("grounding_source", "query") and are forwarded verbatim. Providers with no equivalent
// never read the marker, so the block degrades to plain text on a cross-provider fallback.
type GuardContent struct {
	Qualifiers []string `json:"qualifiers,omitempty"`
}

type ResponsesOutputMessageContentCompaction struct {
	Summary string `json:"summary,omitempty"` // The compaction summary text
	// ToolChanges is the server-recorded net tool set of the compacted range: tool_addition /
	// tool_removal blocks (type + tool), replayed unchanged. Absent when the server did not compute it.
	ToolChanges []ResponsesMessageContentBlock `json:"tool_changes,omitempty"`
}

// ResponsesOutputMessageContentFallback carries the model boundary of a server-side
// fallback handoff (Anthropic's fallback content block: from/to model).
type ResponsesOutputMessageContentFallback struct {
	FromModel string `json:"from_model,omitempty"` // model that declined
	ToModel   string `json:"to_model,omitempty"`   // model that continues
	// TriggerType names why the handoff happened (e.g. "refusal"); TriggerCategory
	// is the policy area ("cyber", "bio", ...), absent when unnamed.
	TriggerType     string  `json:"trigger_type,omitempty"`
	TriggerCategory *string `json:"trigger_category,omitempty"`
}
type ResponsesOutputMessageContentRenderedContent struct {
	RenderedContent string `json:"rendered_content"` // HTML/styled content from search entry point
}

type Citations struct {
	Enabled *bool `json:"enabled,omitempty"`
}

// MediaResolution is the per-part media resolution for an input media block (Gemini 3+).
// Level is a provider enum string (e.g. MEDIA_RESOLUTION_HIGH) forwarded verbatim; NumTokens
// is accepted by the Gemini API surface only.
type MediaResolution struct {
	Level     string `json:"level,omitempty"`
	NumTokens *int32 `json:"num_tokens,omitempty"`
}

// VideoMetadata clips or resamples an input video block (Gemini). Offsets are protobuf Duration
// strings such as "60s" or "2.5s", forwarded verbatim; fps is in (0, 24].
type VideoMetadata struct {
	FPS         *float64 `json:"fps,omitempty"`
	StartOffset *string  `json:"start_offset,omitempty"`
	EndOffset   *string  `json:"end_offset,omitempty"`
}
type ResponsesInputMessageContentBlockImage struct {
	ImageURL *string `json:"image_url,omitempty"`
	Detail   *string `json:"detail,omitempty"` // "low" | "high" | "auto"
}

type ResponsesInputMessageContentBlockFile struct {
	FileContent json.RawMessage `json:"file_content,omitempty"` // Custom document content: a string or array of text blocks, preserving citation boundaries
	FileData    *string         `json:"file_data,omitempty"`    // Base64 encoded file data or plain text
	FileURL     *string         `json:"file_url,omitempty"`     // Direct URL to file
	Filename    *string         `json:"filename,omitempty"`     // Name of the file
	FileType    *string         `json:"file_type,omitempty"`    // MIME type (e.g., "application/pdf", "text/plain")
}

type ResponsesInputMessageContentBlockAudio struct {
	Format string `json:"format"` // "mp3" or "wav"
	Data   string `json:"data"`   // base64 encoded audio data
}

// ResponsesInputAudioFormat describes raw PCM sent as a flat input_audio block's audio_url
// ("audio/pcm", mono signed 16-bit little-endian at SampleRate Hz, 8000-48000).
type ResponsesInputAudioFormat struct {
	Type       string `json:"type"`
	SampleRate *int   `json:"sample_rate,omitempty"`
}

// HasFlatAudio reports whether an input_audio block uses the flat shape (audio_url, format,
// or a bare file_id) rather than the nested input_audio object.
func (b *ResponsesMessageContentBlock) HasFlatAudio() bool {
	if b.Type != ResponsesInputMessageContentBlockTypeAudio {
		return false
	}
	return b.AudioURL != nil || b.AudioFormat != nil || (b.Audio == nil && b.FileID != nil)
}

// InlineAudio returns the block's audio as base64 data plus a short format ("wav", "mp3",
// "pcm", ...), from either the nested input_audio object or a base64 audio_url data URL.
// ok is true whenever the nested object is present (its data is returned as is), and false for
// a file_id-only block, an audio_url that is not a base64 audio data URL, and raw PCM (a format
// object or an audio/pcm data URL): the first two carry no bytes a provider without file
// references can take, and PCM bytes mean nothing without the sample rate an inline form drops.
func (b *ResponsesMessageContentBlock) InlineAudio() (data, format string, ok bool) {
	if b.Audio != nil {
		return b.Audio.Data, b.Audio.Format, true
	}
	if b.AudioURL == nil || b.AudioFormat != nil {
		return "", "", false
	}
	mediaType, isBase64, payload, parsed := ParseDataURL(*b.AudioURL)
	if !parsed || !isBase64 || payload == "" || !strings.HasPrefix(mediaType, "audio/") || mediaType == "audio/pcm" {
		return "", "", false
	}
	return payload, audioFormatFromMediaType(mediaType), true
}

// audioFormatFromMediaType maps an audio media type to the short format name the nested
// input_audio shape and chat input_audio use: audio/mpeg is "mp3" and the wav aliases are
// "wav"; any other subtype is returned as is.
func audioFormatFromMediaType(mediaType string) string {
	switch sub := strings.TrimPrefix(mediaType, "audio/"); sub {
	case "mpeg", "mp3":
		return "mp3"
	case "wav", "x-wav", "wave", "vnd.wave":
		return "wav"
	default:
		return sub
	}
}

// =============================================================================
// 3. OUTPUT MESSAGE STRUCTURES
// =============================================================================

type ResponsesOutputMessageContentText struct {
	Annotations []ResponsesOutputMessageContentTextAnnotation `json:"annotations"`       // Citations and references
	LogProbs    []ResponsesOutputMessageContentTextLogProb    `json:"logprobs,omitzero"` // Token log probabilities; nil is omitted, [] is kept
}

type ResponsesOutputMessageContentTextAnnotation struct {
	SourceContent []string `json:"source_content,omitempty"` // Bedrock citation source fragments, retained for native round trips
	Type          string   `json:"type"`                     // "file_citation" | "url_citation" | "container_file_citation" | "file_path"
	Index         *int     `json:"index,omitempty"`          // Common index field (FileCitation, FilePath)
	FileID        *string  `json:"file_id,omitempty"`        // Common file ID field (FileCitation, ContainerFileCitation, FilePath)
	Text          *string  `json:"text,omitempty"`           // Text of the citation
	StartIndex    *int     `json:"start_index,omitempty"`    // Common start index field (URLCitation, ContainerFileCitation)
	EndIndex      *int     `json:"end_index,omitempty"`      // Common end index field (URLCitation, ContainerFileCitation)
	Filename      *string  `json:"filename,omitempty"`
	Title         *string  `json:"title,omitempty"`
	URL           *string  `json:"url,omitempty"`
	ContainerID   *string  `json:"container_id,omitempty"`

	// Anthropic specific fields
	StartCharIndex  *int    `json:"start_char_index,omitempty"`
	EndCharIndex    *int    `json:"end_char_index,omitempty"`
	StartPageNumber *int    `json:"start_page_number,omitempty"`
	EndPageNumber   *int    `json:"end_page_number,omitempty"`
	StartBlockIndex *int    `json:"start_block_index,omitempty"`
	EndBlockIndex   *int    `json:"end_block_index,omitempty"`
	Source          *string `json:"source,omitempty"`
	EncryptedIndex  *string `json:"encrypted_index,omitempty"`
}

// ResponsesOutputMessageContentTextLogProb represents log probability information for content.
type ResponsesOutputMessageContentTextLogProb struct {
	Bytes       []int     `json:"bytes"`
	LogProb     float64   `json:"logprob"`
	Token       string    `json:"token"`
	TopLogProbs []LogProb `json:"top_logprobs"`
}
type ResponsesOutputMessageContentRefusal struct {
	Refusal string `json:"refusal"`
}

type ResponsesToolMessage struct {
	CallID    *string                           `json:"call_id,omitempty"`   // Common call ID for tool calls and outputs
	Name      *string                           `json:"name,omitempty"`      // Common name field for tool calls
	Namespace *string                           `json:"namespace,omitempty"` // Namespace for function_call items (set by OpenAI when namespace tools are used)
	Arguments *string                           `json:"arguments,omitempty"`
	Execution *string                           `json:"execution,omitempty"` // "client" on deferred calls (e.g. tool_search_call); Codex needs it to dispatch the call
	Async     *bool                             `json:"async,omitempty"`     // true on function/custom calls to async tools; must survive replay or OpenAI 400s
	Output    *ResponsesToolMessageOutputStruct `json:"output,omitempty"`
	Action    *ResponsesToolMessageActionStruct `json:"action,omitempty"`
	Error     *ResponsesToolMessageError        `json:"error,omitempty"`
	// EncryptedFunctionArgs is OpenAI's encrypted-arguments list; Codex reads [] as "none encrypted".
	EncryptedFunctionArgs *[]string `json:"encrypted_function_args,omitempty"`
	// Caller is the neutral form of Anthropic's "caller" union on server-tool blocks
	Caller *ResponsesToolCaller `json:"tool_caller,omitempty"`
	// ToolsetName is the client toolset a member call belongs to ("computer" for
	// computer_toolset_20260801). Anthropic requires it on both halves of a
	// call/result pair or neither, so it rides the call and the output alike.
	ToolsetName *string `json:"toolset_name,omitempty"`
	// ItemCaller and CreatedBy are shared by the shell and apply_patch items; they sit
	// here because duplicate json keys across embedded structs are silently dropped.
	ItemCaller  *ResponsesShellCaller `json:"caller,omitempty"`
	CreatedBy   *string               `json:"created_by,omitempty"`
	ServerLabel *string               `json:"server_label,omitempty"` // shared by the mcp_* items; hoisted for the same reason

	// Tool calls and outputs
	*ResponsesFileSearchToolCall
	*ResponsesComputerToolCall
	*ResponsesComputerToolCallOutput
	*ResponsesCodeInterpreterToolCall
	*ResponsesCustomToolCall
	*ResponsesImageGenerationCall

	// MCP-specific
	*ResponsesMCPListTools
	*ResponsesMCPApprovalResponse

	// Shell-specific (shell_call / shell_call_output): environment and limits
	*ResponsesShellCall

	// apply_patch-specific (apply_patch_call): the file operation
	*ResponsesApplyPatchCall

	// Anthropic advisor-specific (advisor_call): carries the advisor_tool_result payload
	*ResponsesAdvisorCall

	// Anthropic tool_search-specific (tool_search_call): carries the discovered tool references
	*ResponsesToolSearchCall

	// Anthropic web-fetch-specific (web_fetch_call): carries the web_fetch_tool_result payload
	*ResponsesWebFetchCall

	// Anthropic code-execution-specific (code_interpreter_call): carries the
	// server_tool_use input + *_code_execution_tool_result payload that the
	// neutral ResponsesCodeInterpreterToolCall cannot represent.
	*ResponsesCodeExecutionCall
}

// ResponsesAdvisorCall carries the Anthropic advisor_tool_result content
// (a discriminated union) alongside an advisor_call. Anthropic-only.
type ResponsesAdvisorCall struct {
	ResultType       string  `json:"result_type,omitempty"`               // "advisor_result" | "advisor_redacted_result" | "advisor_tool_result_error"
	Text             *string `json:"advisor_text,omitempty"`              // advisor_result variant
	EncryptedContent *string `json:"advisor_encrypted_content,omitempty"` // advisor_redacted_result variant
	ErrorCode        *string `json:"advisor_error_code,omitempty"`        // advisor_tool_result_error variant
	StopReason       *string `json:"advisor_stop_reason,omitempty"`       // present when max_tokens is set on the tool
}

// ResponsesToolSearchCall carries the payload of an Anthropic server-side
// tool_search (server_tool_use + tool_search_tool_result). ToolReferences holds
// the names of the deferred tools the search discovered (from the result block's
// tool_references); the model then emits a normal tool_use to call one of them.
type ResponsesToolSearchCall struct {
	ToolReferences []string `json:"tool_references,omitempty"` // names of discovered (deferred) tools
}

// ToolSearchExecutionClient marks a tool_search tool or item the caller runs itself.
const ToolSearchExecutionClient = "client"

// IsVerbatimItem reports whether m was decoded from an item Bifrost round-trips byte
// for byte (an OpenAI tool_search_call, tool_search_output or additional_tools item).
func (m *ResponsesMessage) IsVerbatimItem() bool {
	return len(m.rawPreserved) > 0
}

// WithoutEncryptedContent returns m without its encrypted_content, in the decoded field and in the
// bytes a verbatim item is re-emitted from, and whether either held one. m is not modified.
func (m ResponsesMessage) WithoutEncryptedContent() (ResponsesMessage, bool) {
	changed := false
	if m.ResponsesReasoning != nil && m.ResponsesReasoning.EncryptedContent != nil {
		reasoning := *m.ResponsesReasoning
		reasoning.EncryptedContent = nil
		m.ResponsesReasoning = &reasoning
		changed = true
	}
	if len(m.rawPreserved) > 0 && gjson.GetBytes(m.rawPreserved, "encrypted_content").Exists() {
		if stripped, err := sjson.DeleteBytes(append([]byte(nil), m.rawPreserved...), "encrypted_content"); err == nil {
			m.rawPreserved = stripped
			changed = true
		}
	}
	return m, changed
}

// WithoutReasoningExperimental returns a configuration_update item with the experimental block
// removed from every reasoning object it holds, for a model that does not take persistent
// reasoning. changed reports whether there was one; keep is false when no reasoning setting is
// left, since OpenAI requires the item's reasoning object and the item then has nothing to say.
// Every key is walked, so a repeated reasoning or experimental key cannot keep its block. Other
// bytes are copied as they are, m is not modified, and any other item is returned as is.
func (m ResponsesMessage) WithoutReasoningExperimental() (out ResponsesMessage, changed, keep bool) {
	if m.Type == nil || *m.Type != ResponsesMessageTypeConfigurationUpdate || len(m.rawPreserved) == 0 {
		return m, false, true
	}
	// Keys are compared decoded, so an escaped spelling of either key is caught too. The first
	// pass only looks, over a zero-copy view, so an item without the block is not copied.
	root := gjson.Parse(unsafe.String(unsafe.SliceData(m.rawPreserved), len(m.rawPreserved)))
	if !root.IsObject() {
		return m, false, true
	}
	found := false
	root.ForEach(func(key, value gjson.Result) bool {
		if key.String() == "reasoning" && value.IsObject() {
			value.ForEach(func(k, _ gjson.Result) bool {
				found = k.String() == "experimental"
				return !found
			})
		}
		return !found
	})
	if !found {
		return m, false, true
	}
	var b strings.Builder
	b.Grow(len(m.rawPreserved))
	b.WriteByte('{')
	fields, reasoningLeft := 0, false
	write := func(key, value string) {
		if fields > 0 {
			b.WriteByte(',')
		}
		b.WriteString(key)
		b.WriteByte(':')
		b.WriteString(value)
		fields++
	}
	root.ForEach(func(key, value gjson.Result) bool {
		if key.String() != "reasoning" || !value.IsObject() {
			write(key.Raw, value.Raw)
			return true
		}
		var inner strings.Builder
		inner.WriteByte('{')
		kept := 0
		value.ForEach(func(k, v gjson.Result) bool {
			if k.String() == "experimental" {
				changed = true
				return true
			}
			if kept > 0 {
				inner.WriteByte(',')
			}
			inner.WriteString(k.Raw)
			inner.WriteByte(':')
			inner.WriteString(v.Raw)
			kept++
			return true
		})
		if kept > 0 {
			inner.WriteByte('}')
			write(key.Raw, inner.String())
			reasoningLeft = true
		}
		return true
	})
	if !changed {
		return m, false, true
	}
	b.WriteByte('}')
	m.rawPreserved = []byte(b.String())
	return m, true, reasoningLeft
}

// WithoutVideoReadMedia returns m with the frame and audio data URLs of a video_read_call_output
// replaced by "<image omitted: N bytes>" / "<audio omitted: N bytes>", and whether any were. The
// item is otherwise byte for byte the same, so its timestamps, call_id and status stay readable.
// Repeated keys are redacted too. The stripped item is built in one pass over the original, whatever the number of frames. m is
// not modified. Any other item is returned as is with false, without copying.
func (m ResponsesMessage) WithoutVideoReadMedia() (ResponsesMessage, bool) {
	if m.Type == nil || *m.Type != ResponsesMessageTypeVideoReadCallOutput || len(m.rawPreserved) == 0 {
		return m, false
	}
	raw := m.rawPreserved
	type mediaSpan struct {
		start, end int    // the quoted JSON string in raw
		kind       string // "image" or "audio"
		size       int    // length of the decoded URL
	}
	var spans []mediaSpan
	add := func(value gjson.Result, index int, kind string) {
		if value.Type != gjson.String || value.String() == "" || index <= 0 ||
			index+len(value.Raw) > len(raw) || string(raw[index:index+len(value.Raw)]) != value.Raw {
			return
		}
		spans = append(spans, mediaSpan{start: index, end: index + len(value.Raw), kind: kind, size: len(value.String())})
	}
	// raw is only read, so a zero-copy view keeps gjson from copying the item; every offset is
	// checked against raw before it is used. Every key is walked rather than looked up, so a
	// repeated output, frames, audio, image_url or audio_url key cannot keep its media.
	view := unsafe.String(unsafe.SliceData(raw), len(raw))
	eachKey := func(object gjson.Result, name string, visit func(gjson.Result)) {
		object.ForEach(func(key, value gjson.Result) bool {
			if key.String() == name {
				visit(value)
			}
			return true
		})
	}
	eachKey(gjson.Parse(view), "output", func(output gjson.Result) {
		eachKey(output, "frames", func(frames gjson.Result) {
			frames.ForEach(func(_, frame gjson.Result) bool {
				eachKey(frame, "image_url", func(url gjson.Result) { add(url, url.Index, "image") })
				return true
			})
		})
		eachKey(output, "audio", func(audio gjson.Result) {
			eachKey(audio, "audio_url", func(url gjson.Result) { add(url, url.Index, "audio") })
		})
	})
	if len(spans) == 0 {
		return m, false
	}
	sort.Slice(spans, func(i, j int) bool { return spans[i].start < spans[j].start })

	stripped := make([]byte, 0, len(raw))
	prev := 0
	for _, span := range spans {
		stripped = append(stripped, raw[prev:span.start]...)
		stripped = fmt.Appendf(stripped, `"<%s omitted: %d bytes>"`, span.kind, span.size)
		prev = span.end
	}
	m.rawPreserved = append(stripped, raw[prev:]...)
	return m, true
}

// WithoutPreservedBytes returns m without the bytes it was decoded from, so it is re-emitted, and can be
// rebuilt, from its decoded fields. m is not modified.
func (m ResponsesMessage) WithoutPreservedBytes() ResponsesMessage {
	m.rawPreserved = nil
	return m
}

// SignedToolSearchCalls returns the call ids of the hosted tool searches in input of which an item carries a
// signature, so a converter treats a call and its output alike when only one does. It does not allocate when
// there are none.
func SignedToolSearchCalls(input []ResponsesMessage) map[string]struct{} {
	var signed map[string]struct{}
	for i := range input {
		m := &input[i]
		if m.Type == nil || (*m.Type != ResponsesMessageTypeToolSearchCall && *m.Type != ResponsesMessageTypeToolSearchOutput) ||
			m.ResponsesReasoning == nil || m.ResponsesReasoning.EncryptedContent == nil ||
			m.ResponsesToolMessage == nil || m.CallID == nil || m.IsClientToolSearchItem() {
			continue
		}
		if signed == nil {
			signed = make(map[string]struct{})
		}
		signed[*m.CallID] = struct{}{}
	}
	return signed
}

// IsClientToolSearchItem reports whether m is a tool_search_call or tool_search_output
// the caller executes itself (execution "client").
func (m *ResponsesMessage) IsClientToolSearchItem() bool {
	return m.ResponsesToolMessage != nil && m.Execution != nil && *m.Execution == ToolSearchExecutionClient
}

// IsClientToolSearch reports whether t is a tool_search the caller runs itself.
func (t *ResponsesTool) IsClientToolSearch() bool {
	return t.Type == ResponsesToolTypeToolSearch && t.ResponsesToolToolSearch != nil &&
		t.ResponsesToolToolSearch.Execution != nil && *t.ResponsesToolToolSearch.Execution == ToolSearchExecutionClient
}

// ForEachInlineToolDefinition calls fn with every tool a tool_addition block in input
// defines by value, stopping when fn returns false. Compaction tool_changes are not
// visited: the provider writes them, and they go back unchanged.
func ForEachInlineToolDefinition(input []ResponsesMessage, fn func(def *ResponsesTool) bool) {
	for i := range input {
		if input[i].Content == nil {
			continue
		}
		for j := range input[i].Content.ContentBlocks {
			block := &input[i].Content.ContentBlocks[j]
			if block.Type == ResponsesInputMessageContentBlockTypeToolAddition && block.ToolChange != nil &&
				block.ToolChange.Definition != nil && !fn(block.ToolChange.Definition) {
				return
			}
		}
	}
}

// ToolSearchOutputToolNames returns the names of the tools a tool_search_output
// loaded, flattening namespaces into their member tools.
func (m *ResponsesMessage) ToolSearchOutputToolNames() []string {
	if len(m.ToolSearchOutputTools) == 0 {
		return nil
	}
	var names []string
	for _, tool := range gjson.ParseBytes(m.ToolSearchOutputTools).Array() {
		if tool.Get("type").String() == string(ResponsesToolTypeNamespace) {
			for _, member := range tool.Get("tools").Array() {
				if name := member.Get("name").String(); name != "" {
					names = append(names, name)
				}
			}
			continue
		}
		if name := tool.Get("name").String(); name != "" {
			names = append(names, name)
		}
	}
	return names
}

// DefersLoading reports whether tool holds a tool back until it is searched for: a
// namespace when any member is deferred (IsDeferredNamespaceMember), any other tool
// when its own defer_loading is true.
func DefersLoading(tool *ResponsesTool) bool {
	if tool.Type != ResponsesToolTypeNamespace || tool.ResponsesToolNamespace == nil {
		return tool.DeferLoading != nil && *tool.DeferLoading
	}
	for i := range tool.ResponsesToolNamespace.Tools {
		if IsDeferredNamespaceMember(tool, &tool.ResponsesToolNamespace.Tools[i]) {
			return true
		}
	}
	return false
}

// IsDeferredNamespaceMember reports whether a namespace member is deferred: its own
// defer_loading when set, otherwise the namespace's.
func IsDeferredNamespaceMember(namespace, member *ResponsesTool) bool {
	if member.DeferLoading != nil {
		return *member.DeferLoading
	}
	return namespace.DeferLoading != nil && *namespace.DeferLoading
}

// defaultToolNamespace is the namespace whose members are top-level functions under
// another spelling (providerUtils.DefaultToolNamespace, which schemas cannot import).
const defaultToolNamespace = "functions"

// clientToolSearchNames are the function names clients give their own tool search
// (Claude Code registers ToolSearch; the Anthropic docs example uses tool_search).
var clientToolSearchNames = []string{"tool_search", "ToolSearch"}

// ClientToolSearchFunctionName returns the name of the function tool the caller runs
// as its own tool search, or "" when there is none. It only looks when some tool is
// deferred (DefersLoading). A non-deferred function named tool_search or ToolSearch
// qualifies, as does a function whose earlier result in input carried tool_reference
// blocks; a member of the default "functions" namespace counts as a function.
func ClientToolSearchFunctionName(tools []ResponsesTool, input []ResponsesMessage) string {
	if !slices.ContainsFunc(tools, func(t ResponsesTool) bool { return DefersLoading(&t) }) {
		return ""
	}
	isFunction := func(t *ResponsesTool, name string) bool {
		return t.Type == ResponsesToolTypeFunction && t.Name != nil && *t.Name == name
	}
	isEagerFunction := func(name string) bool {
		for i := range tools {
			t := &tools[i]
			if isFunction(t, name) && !DefersLoading(t) {
				return true
			}
			if t.Type == ResponsesToolTypeNamespace && t.Name != nil && *t.Name == defaultToolNamespace && t.ResponsesToolNamespace != nil &&
				slices.ContainsFunc(t.ResponsesToolNamespace.Tools, func(m ResponsesTool) bool {
					return isFunction(&m, name) && !IsDeferredNamespaceMember(t, &m)
				}) {
				return true
			}
		}
		return false
	}
	for _, name := range clientToolSearchNames {
		if isEagerFunction(name) {
			return name
		}
	}
	for i := range input {
		output := &input[i]
		if output.Type == nil || *output.Type != ResponsesMessageTypeFunctionCallOutput ||
			output.ResponsesToolMessage == nil || output.CallID == nil || output.Output == nil ||
			!slices.ContainsFunc(output.Output.ResponsesFunctionToolCallOutputBlocks, func(b ResponsesMessageContentBlock) bool {
				return b.Type == ResponsesInputMessageContentBlockTypeToolReference
			}) {
			continue
		}
		for j := range input[:i] {
			call := &input[j]
			if call.Type != nil && *call.Type == ResponsesMessageTypeFunctionCall &&
				call.ResponsesToolMessage != nil && call.CallID != nil && *call.CallID == *output.CallID &&
				call.Name != nil && isEagerFunction(*call.Name) {
				return *call.Name
			}
		}
	}
	return ""
}

// ResponsesWebFetchCall carries the Anthropic web_fetch_tool_result payload
// alongside a web_fetch_call. Anthropic-only; the request URL lives on
// ResponsesWebFetchToolCallAction.
type ResponsesWebFetchCall struct {
	ResultType  string                     `json:"web_fetch_result_type,omitempty"` // "web_fetch_result" | "web_fetch_tool_result_error"
	URL         *string                    `json:"web_fetch_result_url,omitempty"`
	RetrievedAt *string                    `json:"web_fetch_retrieved_at,omitempty"`
	Document    *ResponsesWebFetchDocument `json:"web_fetch_document,omitempty"`
	ErrorCode   *string                    `json:"web_fetch_error_code,omitempty"`
}

type ResponsesWebFetchDocument struct {
	Type      string                   `json:"type,omitempty"` // "document"
	Text      *string                  `json:"text,omitempty"`
	Title     *string                  `json:"title,omitempty"`
	Source    *ResponsesWebFetchSource `json:"source,omitempty"`
	Citations *Citations               `json:"citations,omitempty"`
	Context   *string                  `json:"context,omitempty"`
}

type ResponsesWebFetchSource struct {
	Type      string  `json:"type,omitempty"` // "text" | "base64" | "url" | "file"
	MediaType *string `json:"media_type,omitempty"`
	Data      *string `json:"data,omitempty"`
	URL       *string `json:"url,omitempty"`
	FileID    *string `json:"file_id,omitempty"`
}

// allowed_callers vocabulary. Anthropic names the sandbox caller by code execution
// tool version (code_execution_20250825 | _20260120 | _20260521, and it must match the
// version the request declares); OpenAI calls the same context "programmatic". Both
// accept "direct". The provider serializers translate between the two.
const (
	ResponsesToolCallerDirect              = "direct"
	ResponsesToolCallerProgrammatic        = "programmatic"
	ResponsesToolCallerCodeExecutionPrefix = "code_execution_"
)

// ResponsesToolCaller is the neutral form of Anthropic's "caller" union on
// server_tool_use / *_tool_result blocks. It links a tool call to the agentic
// caller that produced it (e.g. programmatic tool calling from inside the code
// execution sandbox). Nil for direct top-level calls.
type ResponsesToolCaller struct {
	Type   string  `json:"type"`              // "direct" | "code_execution_20250825" | "code_execution_20260120"
	ToolID *string `json:"tool_id,omitempty"` // required for code_execution_* caller types
}

// ResponsesCodeExecutionFileOutput is a file produced during a code execution
// run, referenced by Files API id. Mirrors Anthropic's *_code_execution_output block.
type ResponsesCodeExecutionFileOutput struct {
	FileID string `json:"file_id"`
}

// ResponsesCodeExecutionCall carries the Anthropic code-execution fidelity that
// the neutral ResponsesCodeInterpreterToolCall (code/container_id/outputs) cannot
// represent, so an Anthropic -> Bifrost -> Anthropic round trip can reconstruct
// the original server_tool_use + *_code_execution_tool_result blocks exactly.
// Sibling to ResponsesAdvisorCall; Anthropic-only. The code string and container
// id live on the neutral ResponsesCodeInterpreterToolCall.
type ResponsesCodeExecutionCall struct {
	// ToolName is the sub-tool that produced the call:
	// "code_execution" (legacy Python) | "bash_code_execution" | "text_editor_code_execution".
	ToolName string `json:"code_execution_tool_name,omitempty"`
	// Input is the verbatim server_tool_use input JSON (code / command / path /
	// file_text / old_str / new_str), kept as a string to preserve key ordering.
	Input *string `json:"code_execution_input,omitempty"`
	// ResultType is the inner result-content discriminator, e.g.
	// "bash_code_execution_result" | "code_execution_result" |
	// "text_editor_code_execution_result" | "*_tool_result_error".
	ResultType string `json:"code_execution_result_type,omitempty"`

	// Execution result fields (bash / python variants).
	Stdout          *string `json:"code_execution_stdout,omitempty"`
	Stderr          *string `json:"code_execution_stderr,omitempty"`
	ReturnCode      *int    `json:"code_execution_return_code,omitempty"`
	EncryptedStdout *string `json:"code_execution_encrypted_stdout,omitempty"`

	// File-operation result fields (text_editor variant).
	FileType     *string  `json:"code_execution_file_type,omitempty"`      // view: "text" | "image" | "pdf"
	FileContent  *string  `json:"code_execution_file_content,omitempty"`   // view: file contents
	StartLine    *int     `json:"code_execution_start_line,omitempty"`     // view
	NumLines     *int     `json:"code_execution_num_lines,omitempty"`      // view
	TotalLines   *int     `json:"code_execution_total_lines,omitempty"`    // view
	IsFileUpdate *bool    `json:"code_execution_is_file_update,omitempty"` // create
	OldStart     *int     `json:"code_execution_old_start,omitempty"`      // str_replace
	OldLines     *int     `json:"code_execution_old_lines,omitempty"`      // str_replace
	NewStart     *int     `json:"code_execution_new_start,omitempty"`      // str_replace
	NewLines     *int     `json:"code_execution_new_lines,omitempty"`      // str_replace
	Lines        []string `json:"code_execution_lines,omitempty"`          // str_replace diff

	// ErrorCode is set for *_tool_result_error variants (e.g. "unavailable",
	// "execution_time_exceeded", "container_expired", "file_not_found").
	ErrorCode *string `json:"code_execution_error_code,omitempty"`

	// Files lists outputs created during execution (charts, generated files).
	Files []ResponsesCodeExecutionFileOutput `json:"code_execution_files,omitempty"`

	// ContainerExpiresAt is the sandbox container expiry; its id lives on the
	// neutral ResponsesCodeInterpreterToolCall.ContainerID.
	ContainerExpiresAt *string `json:"code_execution_container_expires_at,omitempty"`

	ResultOnly bool `json:"code_execution_result_only,omitempty"` // Late result of a deferred call: no server_tool_use on replay.

	// Caller links this call to the agentic caller that produced it (programmatic
	// tool calling). Nil for direct top-level calls.
	Caller *ResponsesToolCaller `json:"code_execution_caller,omitempty"`
}

type ResponsesToolMessageActionStruct struct {
	ResponsesToolCallActionStr        *string // Bare-string action (e.g. image_generation_call's "generate")
	ResponsesComputerToolCallAction   *ResponsesComputerToolCallAction
	ResponsesWebSearchToolCallAction  *ResponsesWebSearchToolCallAction
	ResponsesWebFetchToolCallAction   *ResponsesWebFetchToolCallAction
	ResponsesLocalShellToolCallAction *ResponsesLocalShellToolCallAction
	ResponsesShellToolCallAction      *ResponsesShellToolCallAction
	ResponsesMCPApprovalRequestAction *ResponsesMCPApprovalRequestAction
}

func (action ResponsesToolMessageActionStruct) MarshalJSON() ([]byte, error) {
	if action.ResponsesToolCallActionStr != nil {
		return MarshalSorted(*action.ResponsesToolCallActionStr)
	}
	if action.ResponsesComputerToolCallAction != nil {
		return MarshalSorted(action.ResponsesComputerToolCallAction)
	}
	if action.ResponsesWebSearchToolCallAction != nil {
		return MarshalSorted(action.ResponsesWebSearchToolCallAction)
	}
	if action.ResponsesWebFetchToolCallAction != nil {
		return MarshalSorted(action.ResponsesWebFetchToolCallAction)
	}
	if action.ResponsesLocalShellToolCallAction != nil {
		return MarshalSorted(action.ResponsesLocalShellToolCallAction)
	}
	if action.ResponsesShellToolCallAction != nil {
		return MarshalSorted(action.ResponsesShellToolCallAction)
	}
	if action.ResponsesMCPApprovalRequestAction != nil {
		return MarshalSorted(action.ResponsesMCPApprovalRequestAction)
	}
	return nil, fmt.Errorf("responses tool message action struct is empty")
}

func (action *ResponsesToolMessageActionStruct) UnmarshalJSON(data []byte) error {
	// Some actions are bare strings, not objects (e.g. image_generation_call's "generate")
	var str string
	if err := Unmarshal(data, &str); err == nil {
		action.ResponsesToolCallActionStr = &str
		return nil
	}

	// A shell_call action has no "type", only commands[] — probe for it before the
	// type switch, whose default lands on the computer action.
	if !gjson.GetBytes(data, "type").Exists() && gjson.GetBytes(data, "commands").IsArray() {
		var shellToolCallAction ResponsesShellToolCallAction
		if err := Unmarshal(data, &shellToolCallAction); err != nil {
			return fmt.Errorf("failed to unmarshal shell tool call action: %w", err)
		}
		action.ResponsesShellToolCallAction = &shellToolCallAction
		return nil
	}

	// First, peek at the type field to determine which variant to unmarshal
	var typeStruct struct {
		Type string `json:"type"`
	}
	if err := Unmarshal(data, &typeStruct); err != nil {
		return fmt.Errorf("failed to peek at type field: %w", err)
	}

	// Based on the type, unmarshal into the appropriate variant
	switch typeStruct.Type {
	case "exec":
		var localShellToolCallAction ResponsesLocalShellToolCallAction
		if err := Unmarshal(data, &localShellToolCallAction); err != nil {
			return fmt.Errorf("failed to unmarshal local shell tool call action: %w", err)
		}
		action.ResponsesLocalShellToolCallAction = &localShellToolCallAction
		return nil

	case "mcp_approval_request":
		var mcpApprovalRequestAction ResponsesMCPApprovalRequestAction
		if err := Unmarshal(data, &mcpApprovalRequestAction); err != nil {
			return fmt.Errorf("failed to unmarshal mcp approval request action: %w", err)
		}
		action.ResponsesMCPApprovalRequestAction = &mcpApprovalRequestAction
		return nil

	case "search", "open_page", "find":
		var webSearchToolCallAction ResponsesWebSearchToolCallAction
		if err := Unmarshal(data, &webSearchToolCallAction); err != nil {
			return fmt.Errorf("failed to unmarshal web search tool call action: %w", err)
		}
		action.ResponsesWebSearchToolCallAction = &webSearchToolCallAction
		return nil

	case "fetch":
		var webFetchToolCallAction ResponsesWebFetchToolCallAction
		if err := Unmarshal(data, &webFetchToolCallAction); err != nil {
			return fmt.Errorf("failed to unmarshal web fetch tool call action: %w", err)
		}
		action.ResponsesWebFetchToolCallAction = &webFetchToolCallAction
		return nil

	case "click", "double_click", "drag", "keypress", "move", "screenshot", "scroll", "type", "wait", "zoom":
		var computerToolCallAction ResponsesComputerToolCallAction
		if err := Unmarshal(data, &computerToolCallAction); err != nil {
			return fmt.Errorf("failed to unmarshal computer tool call action: %w", err)
		}
		action.ResponsesComputerToolCallAction = &computerToolCallAction
		return nil

	default:
		// use computer tool, as it can have many possible actions
		var computerToolCallAction ResponsesComputerToolCallAction
		if err := Unmarshal(data, &computerToolCallAction); err != nil {
			return fmt.Errorf("failed to unmarshal computer tool call action: %w", err)
		}
		action.ResponsesComputerToolCallAction = &computerToolCallAction
		return nil
	}
}

type ResponsesToolMessageOutputStruct struct {
	ResponsesToolCallOutputStr            *string // Common output string for tool calls and outputs (used by function, custom and local shell tool calls)
	ResponsesFunctionToolCallOutputBlocks []ResponsesMessageContentBlock
	ResponsesComputerToolCallOutput       *ResponsesComputerToolCallOutputData
	ResponsesShellCallOutput              []ResponsesShellCallOutputContent
}

func (output ResponsesToolMessageOutputStruct) MarshalJSON() ([]byte, error) {
	if output.ResponsesToolCallOutputStr != nil {
		return MarshalSorted(*output.ResponsesToolCallOutputStr)
	}
	if output.ResponsesShellCallOutput != nil {
		return MarshalSorted(output.ResponsesShellCallOutput)
	}
	if output.ResponsesFunctionToolCallOutputBlocks != nil {
		return MarshalSorted(output.ResponsesFunctionToolCallOutputBlocks)
	}
	if output.ResponsesComputerToolCallOutput != nil {
		return MarshalSorted(output.ResponsesComputerToolCallOutput)
	}
	// All variants nil: a tool legitimately produced no output (e.g. an
	// Anthropic tool_result with empty content). Serialize as an empty string
	// rather than erroring, since an error here aborts marshaling of any
	// enclosing structure (conversation histories, log rows).
	return MarshalSorted("")
}

func (output *ResponsesToolMessageOutputStruct) UnmarshalJSON(data []byte) error {
	var str string
	if err := Unmarshal(data, &str); err == nil {
		output.ResponsesToolCallOutputStr = &str
		return nil
	}
	if isShellCallOutputArray(data) {
		var shellOutput []ResponsesShellCallOutputContent
		if err := Unmarshal(data, &shellOutput); err == nil {
			output.ResponsesShellCallOutput = shellOutput
			return nil
		}
	}
	var array []ResponsesMessageContentBlock
	if err := Unmarshal(data, &array); err == nil {
		output.ResponsesFunctionToolCallOutputBlocks = array
		return nil
	}
	// Only a computer screenshot decodes into the typed variant (OpenAI always sends
	// type "computer_screenshot"; tolerate a typeless object that carries a file
	// reference). Any other object - e.g. a Gemini-shaped function_call_output whose
	// output is the tool's raw JSON result - is kept as its JSON text, which is what a
	// string output would have carried and what OpenAI accepts. Decoding such an
	// object as a screenshot used to put {"type":""} on the wire.
	objectType := gjson.GetBytes(data, "type")
	isScreenshot := objectType.String() == "computer_screenshot" ||
		(!objectType.Exists() && (gjson.GetBytes(data, "image_url").Exists() || gjson.GetBytes(data, "file_id").Exists()))
	if isScreenshot {
		var computerToolCallOutput ResponsesComputerToolCallOutputData
		if err := Unmarshal(data, &computerToolCallOutput); err == nil {
			output.ResponsesComputerToolCallOutput = &computerToolCallOutput
			return nil
		}
	}
	var object map[string]interface{}
	if err := Unmarshal(data, &object); err == nil && object != nil {
		encoded, err := MarshalSorted(object)
		if err != nil {
			return fmt.Errorf("responses tool message output object could not be re-encoded: %w", err)
		}
		str := string(encoded)
		output.ResponsesToolCallOutputStr = &str
		return nil
	}
	return fmt.Errorf("responses tool message output struct is neither a string nor an array of responses message content blocks nor a computer tool call output data nor an image generation call output")
}

// ResponsesToolMessageError is a tool item's error: a plain string (mcp_list_tools,
// and mcp_call before OpenAI structured it) or a structured mcp_call error object.
type ResponsesToolMessageError struct {
	ResponsesToolMessageErrorStr    *string
	ResponsesToolMessageErrorStruct *ResponsesToolMessageErrorStruct
}

// ResponsesToolMessageErrorStruct is the structured mcp_call error: mcp_protocol_error
// and http_error carry code and message, mcp_tool_execution_error carries content.
type ResponsesToolMessageErrorStruct struct {
	Type    string          `json:"type"`
	Code    *int            `json:"code,omitempty"`
	Message *string         `json:"message,omitempty"`
	Content json.RawMessage `json:"content,omitempty"` // untyped in OpenAI's spec, kept verbatim
}

func (e ResponsesToolMessageError) MarshalJSON() ([]byte, error) {
	if e.ResponsesToolMessageErrorStr != nil && e.ResponsesToolMessageErrorStruct != nil {
		return nil, fmt.Errorf("both ResponsesToolMessageErrorStr and ResponsesToolMessageErrorStruct are set; only one should be non-nil")
	}
	if e.ResponsesToolMessageErrorStr != nil {
		return MarshalSorted(*e.ResponsesToolMessageErrorStr)
	}
	if e.ResponsesToolMessageErrorStruct != nil {
		return MarshalSorted(e.ResponsesToolMessageErrorStruct)
	}
	return MarshalSorted(nil)
}

func (e *ResponsesToolMessageError) UnmarshalJSON(data []byte) error {
	var str string
	if err := Unmarshal(data, &str); err == nil {
		*e = ResponsesToolMessageError{ResponsesToolMessageErrorStr: &str}
		return nil
	}
	var errStruct ResponsesToolMessageErrorStruct
	if err := Unmarshal(data, &errStruct); err == nil {
		*e = ResponsesToolMessageError{ResponsesToolMessageErrorStruct: &errStruct}
		return nil
	}
	return fmt.Errorf("responses tool message error is neither a string nor an error object")
}

// IsError reports whether the union represents a failed tool call. A structured
// error is a failure even when it carries no renderable text. The legacy string
// form preserves its historical empty-string-is-success behavior.
func (e *ResponsesToolMessageError) IsError() bool {
	if e == nil {
		return false
	}
	if e.ResponsesToolMessageErrorStruct != nil {
		return true
	}
	return e.ResponsesToolMessageErrorStr != nil && *e.ResponsesToolMessageErrorStr != ""
}

// Text returns the error as plain text; nil-safe, "" when there is no error.
func (e *ResponsesToolMessageError) Text() string {
	if e == nil {
		return ""
	}
	if e.ResponsesToolMessageErrorStr != nil {
		return *e.ResponsesToolMessageErrorStr
	}
	if s := e.ResponsesToolMessageErrorStruct; s != nil {
		if s.Message != nil {
			return *s.Message
		}
		if len(s.Content) > 0 && string(s.Content) != "null" {
			var str string
			if err := Unmarshal(s.Content, &str); err == nil {
				return str
			}
			return string(s.Content)
		}
		return s.Type
	}
	return ""
}

// =============================================================================
// 4. TOOL CALL STRUCTURES (organized by tool type)
// =============================================================================

// -----------------------------------------------------------------------------
// File Search Tool
// -----------------------------------------------------------------------------

type ResponsesFileSearchToolCall struct {
	Queries []string                            `json:"queries"`
	Results []ResponsesFileSearchToolCallResult `json:"results,omitempty"`
}

type ResponsesFileSearchToolCallResult struct {
	Attributes *map[string]any `json:"attributes,omitempty"`
	FileID     *string         `json:"file_id,omitempty"`
	Filename   *string         `json:"filename,omitempty"`
	Score      *float64        `json:"score,omitempty"`
	Text       *string         `json:"text,omitempty"`
}

// ResponsesComputerToolCall represents a computer tool call
type ResponsesComputerToolCall struct {
	PendingSafetyChecks []ResponsesComputerToolCallPendingSafetyCheck `json:"pending_safety_checks,omitempty"`
	Actions             []ResponsesComputerToolCallAction             `json:"actions,omitempty"`
}

// ResponsesComputerToolCallPendingSafetyCheck represents a pending safety check
type ResponsesComputerToolCallPendingSafetyCheck struct {
	ID      string `json:"id"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

// ResponsesComputerToolCallAction represents the different types of computer actions
type ResponsesComputerToolCallAction struct {
	Type    string                                `json:"type"`             // "click" | "double_click" | "drag" | "keypress" | "move" | "screenshot" | "scroll" | "type" | "wait" | "zoom"
	X       *int                                  `json:"x,omitempty"`      // Common X coordinate field (Click, DoubleClick, Move, Scroll)
	Y       *int                                  `json:"y,omitempty"`      // Common Y coordinate field (Click, DoubleClick, Move, Scroll)
	Button  *string                               `json:"button,omitempty"` // "left" | "right" | "wheel" | "back" | "forward"
	Path    []ResponsesComputerToolCallActionPath `json:"path,omitempty"`
	Keys    []string                              `json:"keys,omitempty"`
	ScrollX *int                                  `json:"scroll_x,omitempty"`
	ScrollY *int                                  `json:"scroll_y,omitempty"`
	Text    *string                               `json:"text,omitempty"`
	Region  []int                                 `json:"region,omitempty"` // [x1, y1, x2, y2] for zoom action (Anthropic Opus 4.5)
}

type ResponsesComputerToolCallActionPath struct {
	X int `json:"x"`
	Y int `json:"y"`
}

// ResponsesComputerToolCallOutput represents a computer tool call output
type ResponsesComputerToolCallOutput struct {
	AcknowledgedSafetyChecks []ResponsesComputerToolCallAcknowledgedSafetyCheck `json:"acknowledged_safety_checks,omitempty"`
}

// ResponsesComputerToolCallOutputData represents a computer screenshot image used with the computer use tool
type ResponsesComputerToolCallOutputData struct {
	Type     string  `json:"type"` // always "computer_screenshot"
	FileID   *string `json:"file_id,omitempty"`
	ImageURL *string `json:"image_url,omitempty"`
}

// ResponsesComputerToolCallAcknowledgedSafetyCheck represents a safety check that has been acknowledged by the developer
type ResponsesComputerToolCallAcknowledgedSafetyCheck struct {
	ID      string  `json:"id"`
	Code    *string `json:"code,omitempty"`
	Message *string `json:"message,omitempty"`
}

// -----------------------------------------------------------------------------
// Web Search Tool
// -----------------------------------------------------------------------------

// ResponsesWebSearchToolCallAction represents the different types of web search actions
type ResponsesWebSearchToolCallAction struct {
	Type    string                                         `json:"type"`          // "search" | "open_page" | "find"
	URL     *string                                        `json:"url,omitempty"` // Common URL field (OpenPage, Find)
	Query   *string                                        `json:"query,omitempty"`
	Queries []string                                       `json:"queries,omitempty"`
	Sources []ResponsesWebSearchToolCallActionSearchSource `json:"sources,omitempty"`
	Pattern *string                                        `json:"pattern,omitempty"`

	// Gemini only
	ImageQueries []string `json:"image_queries,omitempty"` // Queries run against image search, kept apart from Queries
}

// ResponsesWebSearchToolCallActionSearchSource represents a web search action search source
type ResponsesWebSearchToolCallActionSearchSource struct {
	Type string `json:"type"` // "url" for web pages, "api" for specialized API sources
	URL  string `json:"url,omitempty"`
	Name string `json:"name,omitempty"` // Identifies specialized API sources (type "api"), which carry no URL

	// Anthropic specific fields
	Title            *string `json:"title,omitempty"`
	EncryptedContent *string `json:"encrypted_content,omitempty"`
	PageAge          *string `json:"page_age,omitempty"`

	// Gemini only
	ImageURL *string `json:"image_url,omitempty"` // Image asset; URL stays the page to attribute
	Domain   *string `json:"domain,omitempty"`    // Root domain of the source page
}

// -----------------------------------------------------------------------------
// Web Fetch Tool
// -----------------------------------------------------------------------------

// ResponsesWebFetchToolCallAction represents a web fetch action
type ResponsesWebFetchToolCallAction struct {
	Type string `json:"type,omitempty"` // "fetch"
	URL  string `json:"url"`
}

// -----------------------------------------------------------------------------
// Function Tool
// -----------------------------------------------------------------------------

// ResponsesFunctionToolCallOutput represents a function tool call output
type ResponsesFunctionToolCallOutput struct {
	ResponsesFunctionToolCallOutputStr    *string // A JSON string of the output of the function tool call.
	ResponsesFunctionToolCallOutputBlocks []ResponsesMessageContentBlock
}

// MarshalJSON implements custom JSON marshalling for ResponsesFunctionToolCallOutput.
// It marshals either ContentStr or ContentBlocks directly without wrapping.
func (rf ResponsesFunctionToolCallOutput) MarshalJSON() ([]byte, error) {
	// Validation: ensure only one field is set at a time
	if rf.ResponsesFunctionToolCallOutputStr != nil && rf.ResponsesFunctionToolCallOutputBlocks != nil {
		return nil, fmt.Errorf("both ResponsesFunctionToolCallOutputStr and ResponsesFunctionToolCallOutputBlocks are set; only one should be non-nil")
	}

	if rf.ResponsesFunctionToolCallOutputStr != nil {
		return MarshalSorted(*rf.ResponsesFunctionToolCallOutputStr)
	}
	if rf.ResponsesFunctionToolCallOutputBlocks != nil {
		return MarshalSorted(rf.ResponsesFunctionToolCallOutputBlocks)
	}
	// If both are nil, return null
	return MarshalSorted(nil)
}

// UnmarshalJSON implements custom JSON unmarshalling for ResponsesFunctionToolCallOutput.
// It determines whether "content" is a string or array and assigns to the appropriate field.
// It also handles direct string/array content without a wrapper object.
func (rf *ResponsesFunctionToolCallOutput) UnmarshalJSON(data []byte) error {
	// Parse as generic object to check if it contains content-like fields
	var genericObj map[string]interface{}
	if err := Unmarshal(data, &genericObj); err != nil {
		return err
	}

	// If the object doesn't contain typical content fields, it's probably not meant for this struct
	// (e.g., it's a tool call, not a tool call output)
	hasContentFields := false
	for key := range genericObj {
		if key == "content" || key == "output" || key == "result" {
			hasContentFields = true
			break
		}
	}

	if !hasContentFields {
		return nil // Skip unmarshaling if no relevant content fields
	}

	// First, try to unmarshal as a direct string
	var stringContent string
	if err := Unmarshal(data, &stringContent); err == nil {
		rf.ResponsesFunctionToolCallOutputStr = &stringContent
		return nil
	}

	// Try to unmarshal as a direct array of ContentBlock
	var arrayContent []ResponsesMessageContentBlock
	if err := Unmarshal(data, &arrayContent); err == nil {
		rf.ResponsesFunctionToolCallOutputBlocks = arrayContent
		return nil
	}

	return fmt.Errorf("content field is neither a string nor an array of Content blocks")
}

// -----------------------------------------------------------------------------
// Reasoning
// -----------------------------------------------------------------------------

// ResponsesReasoning represents a reasoning output
type ResponsesReasoning struct {
	Summary          []ResponsesReasoningSummary `json:"summary"`
	EncryptedContent *string                     `json:"encrypted_content,omitempty"`
}

// ResponsesReasoningContentBlockType represents the type of reasoning content
type ResponsesReasoningContentBlockType string

// ResponsesReasoningContentBlockType values
const (
	ResponsesReasoningContentBlockTypeSummaryText ResponsesReasoningContentBlockType = "summary_text"
)

// ResponsesReasoningSummary represents a reasoning content block
type ResponsesReasoningSummary struct {
	Type ResponsesReasoningContentBlockType `json:"type"`
	Text string                             `json:"text"`
}

// -----------------------------------------------------------------------------
// Image Generation Tool
// -----------------------------------------------------------------------------

// ResponsesImageGenerationCall represents an image generation tool call
type ResponsesImageGenerationCall struct {
	Result string `json:"result"`

	// Generation settings echoed back on the completed item.
	Background    *string `json:"background,omitempty"`
	OutputFormat  *string `json:"output_format,omitempty"`
	Quality       *string `json:"quality,omitempty"`
	RevisedPrompt *string `json:"revised_prompt,omitempty"`
	Size          *string `json:"size,omitempty"`
}

// -----------------------------------------------------------------------------
// Code Interpreter Tool
// -----------------------------------------------------------------------------

// ResponsesCodeInterpreterToolCall represents a code interpreter tool call
type ResponsesCodeInterpreterToolCall struct {
	Code        *string                          `json:"code"`         // The code to run, or null if not available
	ContainerID string                           `json:"container_id"` // The ID of the container used to run the code
	Outputs     []ResponsesCodeInterpreterOutput `json:"outputs"`      // The outputs generated by the code interpreter, can be null
}

// ResponsesCodeInterpreterOutput represents a code interpreter output
type ResponsesCodeInterpreterOutput struct {
	*ResponsesCodeInterpreterOutputLogs
	*ResponsesCodeInterpreterOutputImage
}

// MarshalJSON implements custom JSON marshaling for ResponsesCodeInterpreterOutput
func (o ResponsesCodeInterpreterOutput) MarshalJSON() ([]byte, error) {
	// Error if both variants are set
	if o.ResponsesCodeInterpreterOutputLogs != nil && o.ResponsesCodeInterpreterOutputImage != nil {
		return nil, fmt.Errorf("ResponsesCodeInterpreterOutput cannot have both Logs and Image set")
	}

	// Marshal whichever one is present
	if o.ResponsesCodeInterpreterOutputLogs != nil {
		return MarshalSorted(o.ResponsesCodeInterpreterOutputLogs)
	}
	if o.ResponsesCodeInterpreterOutputImage != nil {
		return MarshalSorted(o.ResponsesCodeInterpreterOutputImage)
	}

	// Return null if neither is set
	return []byte("null"), nil
}

// UnmarshalJSON implements custom JSON unmarshaling for ResponsesCodeInterpreterOutput
func (o *ResponsesCodeInterpreterOutput) UnmarshalJSON(data []byte) error {
	// Handle null case
	if string(data) == "null" {
		return nil
	}

	// First, peek at the type field to determine which variant to unmarshal
	var typeStruct struct {
		Type string `json:"type"`
	}
	if err := Unmarshal(data, &typeStruct); err != nil {
		return fmt.Errorf("failed to read type field: %w", err)
	}

	// Unmarshal into the appropriate concrete type based on the type field
	switch typeStruct.Type {
	case "logs":
		var logs ResponsesCodeInterpreterOutputLogs
		if err := Unmarshal(data, &logs); err != nil {
			return fmt.Errorf("failed to unmarshal logs output: %w", err)
		}
		o.ResponsesCodeInterpreterOutputLogs = &logs
		o.ResponsesCodeInterpreterOutputImage = nil
		return nil

	case "image":
		var image ResponsesCodeInterpreterOutputImage
		if err := Unmarshal(data, &image); err != nil {
			return fmt.Errorf("failed to unmarshal image output: %w", err)
		}
		o.ResponsesCodeInterpreterOutputImage = &image
		o.ResponsesCodeInterpreterOutputLogs = nil
		return nil

	default:
		return fmt.Errorf("unknown ResponsesCodeInterpreterOutput type: %s", typeStruct.Type)
	}
}

// ResponsesCodeInterpreterOutputLogs represents the logs output from the code interpreter
type ResponsesCodeInterpreterOutputLogs struct {
	Logs string `json:"logs"`
	Type string `json:"type"` // always "logs"
}

// ResponsesCodeInterpreterOutputImage represents the image output from the code interpreter
type ResponsesCodeInterpreterOutputImage struct {
	Type string `json:"type"` // always "image"
	URL  string `json:"url"`
}

// -----------------------------------------------------------------------------
// Local Shell Tool
// -----------------------------------------------------------------------------

// ResponsesLocalShellCallAction represents the different types of local shell actions
type ResponsesLocalShellToolCallAction struct {
	Command          []string `json:"command"`
	Env              []string `json:"env"`
	Type             string   `json:"type"` // always "exec"
	TimeoutMS        *int     `json:"timeout_ms,omitempty"`
	User             *string  `json:"user,omitempty"`
	WorkingDirectory *string  `json:"working_directory,omitempty"`
}

// -----------------------------------------------------------------------------
// Shell Tool
// -----------------------------------------------------------------------------

// ResponsesShellToolCallAction is a shell_call's action. Unlike every other action
// it carries no "type" discriminator, only the commands and their limits.
type ResponsesShellToolCallAction struct {
	Commands        []string `json:"commands"`
	TimeoutMS       *int     `json:"timeout_ms,omitempty"`
	MaxOutputLength *int     `json:"max_output_length,omitempty"`
}

// ResponsesShellCallOutputContent is one captured chunk of a shell_call_output.
type ResponsesShellCallOutputContent struct {
	Stdout    string                    `json:"stdout"`
	Stderr    string                    `json:"stderr"`
	Outcome   ResponsesShellCallOutcome `json:"outcome"`
	CreatedBy *string                   `json:"created_by,omitempty"`
}

// ResponsesShellCallOutcome is how a shell command ended.
type ResponsesShellCallOutcome struct {
	Type     string `json:"type"`                // "exit" | "timeout"
	ExitCode *int   `json:"exit_code,omitempty"` // exit only
}

// ResponsesShellCall carries the shell_call / shell_call_output fields that the
// neutral tool-message shape has no home for.
type ResponsesShellCall struct {
	Environment     *ResponsesShellCallEnvironment `json:"environment,omitempty"`       // shell_call
	MaxOutputLength *int                           `json:"max_output_length,omitempty"` // shell_call_output
}

// ResponsesApplyPatchCall carries the apply_patch_call field that the neutral
// tool-message shape has no home for.
type ResponsesApplyPatchCall struct {
	Operation *ResponsesApplyPatchOperation `json:"operation,omitempty"`
}

// ResponsesApplyPatchOperation is an apply_patch_call's file instruction. OpenAI
// rejects a replayed item without it, so it has to survive the round trip.
type ResponsesApplyPatchOperation struct {
	Type string  `json:"type"` // "create_file" | "delete_file" | "update_file"
	Path string  `json:"path"`
	Diff *string `json:"diff,omitempty"` // absent on delete_file
}

// ResponsesShellCallEnvironment is where a shell_call ran.
type ResponsesShellCallEnvironment struct {
	Type        string  `json:"type"` // "local" | "container_reference"
	ContainerID *string `json:"container_id,omitempty"`
}

// ResponsesShellCaller is the execution context that produced a shell call.
type ResponsesShellCaller struct {
	Type     string  `json:"type"`                // "direct" | "program"
	CallerID *string `json:"caller_id,omitempty"` // program only
}

// ShellCallOutputText renders a shell_call_output's chunks as plain text.
func ShellCallOutputText(output []ResponsesShellCallOutputContent) string {
	var sb strings.Builder
	for _, content := range output {
		for _, stream := range []string{content.Stdout, content.Stderr} {
			if stream == "" {
				continue
			}
			if sb.Len() > 0 {
				sb.WriteString("\n")
			}
			sb.WriteString(stream)
		}
	}
	return sb.String()
}

// isShellCallOutputArray reports whether data is a shell_call_output "output" array,
// which would otherwise decode as content blocks.
func isShellCallOutputArray(data []byte) bool {
	parsed := gjson.ParseBytes(data)
	if !parsed.IsArray() {
		return false
	}
	items := parsed.Array()
	if len(items) == 0 {
		return false
	}
	for _, item := range items {
		if !item.IsObject() || !item.Get("outcome").IsObject() {
			return false
		}
		if !item.Get("stdout").Exists() && !item.Get("stderr").Exists() {
			return false
		}
	}
	return true
}

// -----------------------------------------------------------------------------
// MCP (Model Context Protocol) Tools
// -----------------------------------------------------------------------------

// ResponsesMCPListTools represents a list of MCP tools
// (its server_label lives on ResponsesToolMessage.ServerLabel).
type ResponsesMCPListTools struct {
	Tools []ResponsesMCPTool `json:"tools"`
}

// ResponsesMCPTool represents an MCP tool
type ResponsesMCPTool struct {
	Name        string          `json:"name"`
	InputSchema map[string]any  `json:"input_schema"`
	Description *string         `json:"description,omitempty"`
	Annotations *map[string]any `json:"annotations,omitempty"`
}

// ResponsesMCPApprovalRequestAction represents the different types of MCP approval request actions
type ResponsesMCPApprovalRequestAction struct {
	ID          string `json:"id"`
	Type        string `json:"type"` // always "mcp_approval_request"
	Name        string `json:"name"`
	ServerLabel string `json:"server_label"`
	Arguments   string `json:"arguments"`
}

// ResponsesMCPApprovalResponse represents a MCP approval response
type ResponsesMCPApprovalResponse struct {
	ApprovalRequestID string  `json:"approval_request_id"`
	Approve           bool    `json:"approve"`
	Reason            *string `json:"reason,omitempty"`
}

// -----------------------------------------------------------------------------
// Custom Tools
// -----------------------------------------------------------------------------

// ResponsesCustomToolCall represents a custom tool call
type ResponsesCustomToolCall struct {
	Input string `json:"input"` // The input for the custom tool call generated by the model
}

// =============================================================================
// 5. TOOL CHOICE CONFIGURATION
// =============================================================================

// Combined tool choices for all providers, make sure to check the provider's
// documentation to see which tool choices are supported

// ResponsesToolChoiceType represents the type of tool choice
type ResponsesToolChoiceType string

// ResponsesToolChoiceType values
const (
	// ResponsesToolChoiceTypeNone means no tool should be called
	ResponsesToolChoiceTypeNone ResponsesToolChoiceType = "none"
	// ResponsesToolChoiceTypeAuto means an automatic tool should be called
	ResponsesToolChoiceTypeAuto ResponsesToolChoiceType = "auto"
	// ResponsesToolChoiceTypeAny means any tool can be called
	ResponsesToolChoiceTypeAny ResponsesToolChoiceType = "any"
	// ResponsesToolChoiceTypeRequired means a specific tool must be called
	ResponsesToolChoiceTypeRequired ResponsesToolChoiceType = "required"
	// ResponsesToolChoiceTypeFunction means a specific tool must be called
	ResponsesToolChoiceTypeFunction ResponsesToolChoiceType = "function"
	// ResponsesToolChoiceTypeAllowedTools means a specific tool must be called
	ResponsesToolChoiceTypeAllowedTools ResponsesToolChoiceType = "allowed_tools"
	// ResponsesToolChoiceTypeFileSearch means a file search tool must be called
	ResponsesToolChoiceTypeFileSearch ResponsesToolChoiceType = "file_search"
	// ResponsesToolChoiceTypeWebSearchPreview means a web search preview tool must be called
	ResponsesToolChoiceTypeWebSearchPreview ResponsesToolChoiceType = "web_search_preview"
	// ResponsesToolChoiceTypeComputerUsePreview means a computer use preview tool must be called
	ResponsesToolChoiceTypeComputerUsePreview ResponsesToolChoiceType = "computer_use_preview"
	// ResponsesToolChoiceTypeCodeInterpreter means a code interpreter tool must be called
	ResponsesToolChoiceTypeCodeInterpreter ResponsesToolChoiceType = "code_interpreter"
	// ResponsesToolChoiceTypeImageGeneration means an image generation tool must be called
	ResponsesToolChoiceTypeImageGeneration ResponsesToolChoiceType = "image_generation"
	// ResponsesToolChoiceTypeMCP means an MCP tool must be called
	ResponsesToolChoiceTypeMCP ResponsesToolChoiceType = "mcp"
	// ResponsesToolChoiceTypeCustom means a custom tool must be called
	ResponsesToolChoiceTypeCustom ResponsesToolChoiceType = "custom"
)

// ResponsesToolChoiceStruct represents a tool choice struct
type ResponsesToolChoiceStruct struct {
	Type        ResponsesToolChoiceType             `json:"type"`                   // Type of tool choice
	Mode        *string                             `json:"mode,omitempty"`         //"none" | "auto" | "required"
	Name        *string                             `json:"name,omitempty"`         // Common name field for function/MCP/custom tools
	ServerLabel *string                             `json:"server_label,omitempty"` // Common server label field for MCP tools
	Tools       []ResponsesToolChoiceAllowedToolDef `json:"tools,omitempty"`
}

// ResponsesToolChoice represents a tool choice
type ResponsesToolChoice struct {
	ResponsesToolChoiceStr    *string
	ResponsesToolChoiceStruct *ResponsesToolChoiceStruct
}

// IsForced reports whether the choice obliges the model to call a tool, in any
// of its spellings — "any"/"required", a named function or custom tool, a
// pinned server tool, or an allowed-tools set in "required" mode. Only "none"
// and "auto" are unforced. Models that reject forced tool use (Fable 5.1+)
// need the choice dropped; see ModelCaps.SupportsForcedToolChoice.
func (tc *ResponsesToolChoice) IsForced() bool {
	if tc == nil {
		return false
	}
	if tc.ResponsesToolChoiceStr != nil {
		return forcedResponsesToolChoiceMode(*tc.ResponsesToolChoiceStr)
	}
	if s := tc.ResponsesToolChoiceStruct; s != nil {
		switch s.Type {
		case ResponsesToolChoiceTypeNone, ResponsesToolChoiceTypeAuto:
			return false
		case ResponsesToolChoiceTypeAllowedTools:
			// The set is a constraint, not a forcing; only its mode forces.
			return s.Mode != nil && forcedResponsesToolChoiceMode(*s.Mode)
		case "":
			// Mode-only choice; it serializes as the bare mode string.
			return s.Mode != nil && forcedResponsesToolChoiceMode(*s.Mode)
		default:
			return true
		}
	}
	return false
}

// forcedResponsesToolChoiceMode reports whether a bare mode string forces a call.
func forcedResponsesToolChoiceMode(mode string) bool {
	switch ResponsesToolChoiceType(mode) {
	case ResponsesToolChoiceTypeNone, ResponsesToolChoiceTypeAuto:
		return false
	default:
		return true
	}
}

// MarshalJSON implements custom JSON marshalling for ChatMessageContent.
// It marshals either ContentStr or ContentBlocks directly without wrapping.
func (tc ResponsesToolChoice) MarshalJSON() ([]byte, error) {
	// Validation: ensure only one field is set at a time
	if tc.ResponsesToolChoiceStr != nil && tc.ResponsesToolChoiceStruct != nil {
		return nil, fmt.Errorf("both ResponsesToolChoiceStr, ResponsesToolChoiceStruct are set; only one should be non-nil")
	}

	if tc.ResponsesToolChoiceStr != nil {
		return MarshalSorted(tc.ResponsesToolChoiceStr)
	}
	if tc.ResponsesToolChoiceStruct != nil {
		// A choice that carries only a mode - no function name, no server label, no allowed-tools
		// list - is a bare string on the wire. The object form's `type` names a TOOL TYPE
		// ("function", "code_interpreter", ...), so serializing {"type":"auto"} is rejected with
		// Invalid value: 'auto'. Supported values are: 'function', 'code_interpreter', ...
		// Normalizing here rather than in each inbound converter keeps every drop-in shape
		// consistent; the struct form remains Bifrost's internal representation.
		if s := tc.ResponsesToolChoiceStruct; s.Name == nil && s.ServerLabel == nil && len(s.Tools) == 0 {
			switch s.Type {
			case ResponsesToolChoiceTypeAuto, ResponsesToolChoiceTypeNone,
				ResponsesToolChoiceTypeRequired, ResponsesToolChoiceTypeAny:
				return MarshalSorted(string(s.Type))
			}
			if s.Mode != nil && s.Type == "" {
				return MarshalSorted(*s.Mode)
			}
		}
		return MarshalSorted(tc.ResponsesToolChoiceStruct)
	}
	// If both are nil, return null
	return MarshalSorted(nil)
}

// UnmarshalJSON implements custom JSON unmarshalling for ChatMessageContent.
// It determines whether "content" is a string or array and assigns to the appropriate field.
// It also handles direct string/array content without a wrapper object.
func (tc *ResponsesToolChoice) UnmarshalJSON(data []byte) error {
	// First, try to unmarshal as a direct string
	var toolChoiceStr string
	if err := Unmarshal(data, &toolChoiceStr); err == nil {
		tc.ResponsesToolChoiceStr = &toolChoiceStr
		return nil
	}

	// Try to unmarshal as a direct array of ContentBlock
	var responsesToolChoiceStruct ResponsesToolChoiceStruct
	if err := Unmarshal(data, &responsesToolChoiceStruct); err == nil {
		tc.ResponsesToolChoiceStruct = &responsesToolChoiceStruct
		return nil
	}

	return fmt.Errorf("tool_choice field is neither a string nor a ResponsesToolChoiceStruct object")
}

// ResponsesToolChoiceAllowedToolDef represents a tool choice allowed tool definition
type ResponsesToolChoiceAllowedToolDef struct {
	Type        string  `json:"type"`                   // "function" | "mcp" | "image_generation"
	Name        *string `json:"name,omitempty"`         // for function tools
	ServerLabel *string `json:"server_label,omitempty"` // for MCP tools
}

// =============================================================================
// 7. TOOL CONFIGURATION STRUCTURES
// =============================================================================

type ResponsesToolType string

const (
	ResponsesToolTypeFunction                ResponsesToolType = "function"
	ResponsesToolTypeFileSearch              ResponsesToolType = "file_search"
	ResponsesToolTypeComputerUsePreview      ResponsesToolType = "computer_use_preview"
	ResponsesToolTypeComputer                ResponsesToolType = "computer" // OpenAI computer tool for GPT-6 Astra / GPT-5.6 (no display or environment fields)
	ResponsesToolTypeWebSearch               ResponsesToolType = "web_search"
	ResponsesToolTypeWebFetch                ResponsesToolType = "web_fetch"
	ResponsesToolTypeMCP                     ResponsesToolType = "mcp"
	ResponsesToolTypeCodeInterpreter         ResponsesToolType = "code_interpreter"
	ResponsesToolTypeImageGeneration         ResponsesToolType = "image_generation"
	ResponsesToolTypeLocalShell              ResponsesToolType = "local_shell"
	ResponsesToolTypeShell                   ResponsesToolType = "shell"
	ResponsesToolTypeProgrammaticToolCalling ResponsesToolType = "programmatic_tool_calling"
	ResponsesToolTypeApplyPatch              ResponsesToolType = "apply_patch"
	ResponsesToolTypeCustom                  ResponsesToolType = "custom"
	ResponsesToolTypeWebSearchPreview        ResponsesToolType = "web_search_preview"
	ResponsesToolTypeMemory                  ResponsesToolType = "memory"
	ResponsesToolTypeToolSearch              ResponsesToolType = "tool_search"
	ResponsesToolTypeNamespace               ResponsesToolType = "namespace"
	ResponsesToolTypeXSearch                 ResponsesToolType = "x_search"
	ResponsesToolTypeAdvisor                 ResponsesToolType = "advisor"
	ResponsesToolTypeVideoRead               ResponsesToolType = "video_read"
	ResponsesToolTypeClock                   ResponsesToolType = "clock" // OpenAI persistent reasoning's server-run clock; no config
)

// ResponsesToolTypeOpenRouterPrefix is the namespace prefix for OpenRouter server
// tools (e.g. "openrouter:web_search", "openrouter:web_fetch", "openrouter:datetime",
// "openrouter:image_generation", "openrouter:apply_patch", "openrouter:subagent").
// These are executed server-side by OpenRouter and are not part of the OpenAI spec.
const ResponsesToolTypeOpenRouterPrefix = "openrouter:"

// normalizeResponsesToolType maps versioned/provider-specific tool type strings
// to their canonical ResponsesToolType. For example, "web_search_20250305" → "web_search".
// Returns the input unchanged if it's already canonical or unrecognized.
func normalizeResponsesToolType(t ResponsesToolType) ResponsesToolType {
	s := string(t)
	switch {
	// web_search_preview must be checked before web_search (prefix overlap)
	case t == ResponsesToolTypeWebSearchPreview:
		return t
	case strings.HasPrefix(s, "web_search_preview"):
		return ResponsesToolTypeWebSearchPreview
	case t == ResponsesToolTypeWebSearch:
		return t
	case strings.HasPrefix(s, "web_search"):
		return ResponsesToolTypeWebSearch
	case t == ResponsesToolTypeWebFetch:
		return t
	case strings.HasPrefix(s, "web_fetch"):
		return ResponsesToolTypeWebFetch
	case t == ResponsesToolTypeComputer:
		return t
	case strings.HasPrefix(s, "computer") && t != ResponsesToolTypeComputerUsePreview:
		// Covers "computer_20250124", "computer_20251124", etc.
		return ResponsesToolTypeComputerUsePreview
	case strings.HasPrefix(s, "code_execution"):
		return ResponsesToolTypeCodeInterpreter
	case strings.HasPrefix(s, "memory") && t != ResponsesToolTypeMemory:
		return ResponsesToolTypeMemory
	case strings.HasPrefix(s, "advisor") && t != ResponsesToolTypeAdvisor:
		// Covers "advisor_20260301" and future dated versions.
		return ResponsesToolTypeAdvisor
	case ToolSearchVariantName(s) != "":
		// Covers Anthropic's server-side tool-search meta-tool in both variants
		// and both spellings: "tool_search_tool_regex_20251119",
		// "tool_search_tool_bm25_20251119" and their undated forms. Without this
		// the dated type reached the providers verbatim, missed every switch on
		// ResponsesToolTypeToolSearch, and got downcast to a plain custom tool —
		// so Anthropic treated tool_search as a client tool and never ran the
		// server-side search. The regex/bm25 variant is preserved on Name (see
		// ToolSearchVariantName), which is what the Anthropic converter reads.
		//
		// Matching on the recognized variants rather than a bare "tool_search"
		// prefix keeps an unrecognized sibling type out of the server-tool
		// converter and provider feature gate: it should reach unknown-tool
		// handling instead of silently becoming a variant-less tool_search.
		return ResponsesToolTypeToolSearch
	default:
		return t
	}
}

// ToolSearchVariantName recovers the tool-search variant name from a raw tool
// type string. normalizeResponsesToolType collapses every tool_search_tool_*
// spelling to the canonical "tool_search", which erases the regex-vs-bm25
// distinction from Type — but the two are not interchangeable: regex expects
// Python re.search() patterns and bm25 expects natural language, so a silent
// downgrade hands the model the wrong query grammar. The Anthropic converter
// recovers the variant from Name, so the decoder backfills it here when the
// caller declared the tool by type alone (as Anthropic's own Go and C# SDK
// examples do). Returns "" when the type carries no variant.
//
// Cite: https://platform.claude.com/docs/en/agents-and-tools/tool-use/tool-search-tool
// It is exported so a provider ingress that rebuilds a tool_search tool outside
// ResponsesTool.UnmarshalJSON resolves the variant the same way. Regex and bm25 are
// not interchangeable, so a second spelling of this rule elsewhere is a drift bug
// waiting to happen.
func ToolSearchVariantName(rawType string) string {
	const prefix = "tool_search_tool_"
	if !strings.HasPrefix(rawType, prefix) {
		return ""
	}
	// Anthropic documents exactly two variants, dated and undated. Anchoring on
	// the variant token (rather than searching anywhere in the string) keeps an
	// unrelated type that merely contains "regex"/"bm25" from being claimed, and
	// keeps a future sibling variant from being misreported as one of these two.
	variant := strings.TrimPrefix(rawType, prefix)
	switch {
	case variant == "regex" || strings.HasPrefix(variant, "regex_"):
		return "tool_search_tool_regex"
	case variant == "bm25" || strings.HasPrefix(variant, "bm25_"):
		return "tool_search_tool_bm25"
	default:
		return ""
	}
}

// ResponsesTool represents a tool
type ResponsesTool struct {
	Type        ResponsesToolType `json:"type"`                  // "function" | "file_search" | "computer_use_preview" | "web_search" | "web_search_2025_08_26" | "mcp" | "code_interpreter" | "image_generation" | "local_shell" | "custom" | "web_search_preview" | "web_search_preview_2025_03_11" | "x_search"
	Name        *string           `json:"name,omitempty"`        // Common name field (Function, Custom tools)
	Description *string           `json:"description,omitempty"` // Common description field (Function, Custom tools)
	Async       *bool             `json:"async,omitempty"`       // OpenAI async tool calling (Function, Custom tools)

	// Not in OpenAI's schemas, but sent by a few providers (Anthropic, Bedrock are some of them)
	CacheControl *CacheControl `json:"cache_control,omitempty"`

	// Anthropic-native tool flags promoted to the neutral layer. All optional;
	// ignored by providers that don't support them. Gated per ProviderFeatures
	// in core/providers/anthropic/types.go.
	DeferLoading        *bool                  `json:"defer_loading,omitempty"`         // Anthropic advanced-tool-use: defer loading of tool definition
	AllowedCallers      []string               `json:"allowed_callers,omitempty"`       // Which callers can invoke this tool; see ResponsesToolCaller* for the two vendor vocabularies
	InputExamples       []ChatToolInputExample `json:"input_examples,omitempty"`        // Anthropic tool-examples-2025-10-29: example inputs for the tool
	EagerInputStreaming *bool                  `json:"eager_input_streaming,omitempty"` // Anthropic fine-grained-tool-streaming-2025-05-14
	MaxCharacters       *int                   `json:"max_characters,omitempty"`        // Anthropic text_editor_20250728+: view size limit

	*ResponsesToolFunction
	*ResponsesToolFileSearch
	*ResponsesToolComputerUsePreview
	*ResponsesToolWebSearch
	*ResponsesToolWebFetch
	*ResponsesToolMCP
	*ResponsesToolCodeInterpreter
	*ResponsesToolImageGeneration
	*ResponsesToolLocalShell
	*ResponsesToolShell
	*ResponsesToolCustom
	*ResponsesToolWebSearchPreview
	*ResponsesToolToolSearch
	*ResponsesToolNamespace
	*ResponsesToolXSearch
	*ResponsesToolAdvisor
	*ResponsesToolVideoRead
}

// mergeJSONFields merges all top-level fields from src into dst using sjson,
// preserving the key order from src. This avoids map[string]interface{} which
// has non-deterministic iteration order in Go, breaking prompt caching.
func mergeJSONFields(dst, src []byte) ([]byte, error) {
	var mergeErr error
	gjson.ParseBytes(src).ForEach(func(key, value gjson.Result) bool {
		dst, mergeErr = sjson.SetRawBytes(dst, key.String(), []byte(value.Raw))
		return mergeErr == nil
	})
	return dst, mergeErr
}

// MarshalJSON implements custom JSON marshaling for ResponsesTool.
// It merges common fields with the appropriate embedded struct based on type.
// Uses sjson to build JSON bytes incrementally, ensuring deterministic key
// ordering critical for prompt caching (OpenAI caches based on request prefix).
func (t ResponsesTool) MarshalJSON() ([]byte, error) {
	// Build JSON bytes with deterministic key order using sjson
	data := []byte(`{}`)
	var err error

	// Set common fields in a fixed order
	if data, err = sjson.SetBytes(data, "type", t.Type); err != nil {
		return nil, err
	}
	if t.Name != nil {
		if data, err = sjson.SetBytes(data, "name", *t.Name); err != nil {
			return nil, err
		}
	}
	if t.Description != nil {
		if data, err = sjson.SetBytes(data, "description", *t.Description); err != nil {
			return nil, err
		}
	}
	if t.Async != nil {
		if data, err = sjson.SetBytes(data, "async", *t.Async); err != nil {
			return nil, err
		}
	}
	if t.CacheControl != nil {
		ccBytes, ccErr := MarshalSorted(t.CacheControl)
		if ccErr != nil {
			return nil, ccErr
		}
		if data, err = sjson.SetRawBytes(data, "cache_control", ccBytes); err != nil {
			return nil, err
		}
	}
	// Anthropic-native tool flags promoted to the neutral layer. Must be
	// emitted here (before the type-specific merge) so the wire format carries
	// them to providers that gate features on these keys. Without this block
	// MarshalJSON silently drops the fields despite their json tags.
	if t.DeferLoading != nil {
		if data, err = sjson.SetBytes(data, "defer_loading", *t.DeferLoading); err != nil {
			return nil, err
		}
	}
	if len(t.AllowedCallers) > 0 {
		callersBytes, callersErr := MarshalSorted(t.AllowedCallers)
		if callersErr != nil {
			return nil, callersErr
		}
		if data, err = sjson.SetRawBytes(data, "allowed_callers", callersBytes); err != nil {
			return nil, err
		}
	}
	if len(t.InputExamples) > 0 {
		examplesBytes, examplesErr := MarshalSorted(t.InputExamples)
		if examplesErr != nil {
			return nil, examplesErr
		}
		if data, err = sjson.SetRawBytes(data, "input_examples", examplesBytes); err != nil {
			return nil, err
		}
	}
	if t.EagerInputStreaming != nil {
		if data, err = sjson.SetBytes(data, "eager_input_streaming", *t.EagerInputStreaming); err != nil {
			return nil, err
		}
	}
	if t.MaxCharacters != nil {
		if data, err = sjson.SetBytes(data, "max_characters", *t.MaxCharacters); err != nil {
			return nil, err
		}
	}

	// Marshal the type-specific embedded struct and merge its fields
	var typeBytes []byte
	switch t.Type {
	case ResponsesToolTypeFunction:
		if t.ResponsesToolFunction != nil {
			typeBytes, err = MarshalSorted(t.ResponsesToolFunction)
		}
	case ResponsesToolTypeFileSearch:
		if t.ResponsesToolFileSearch != nil {
			typeBytes, err = MarshalSorted(t.ResponsesToolFileSearch)
		}
	case ResponsesToolTypeComputerUsePreview:
		if t.ResponsesToolComputerUsePreview != nil {
			typeBytes, err = MarshalSorted(t.ResponsesToolComputerUsePreview)
		}
	case ResponsesToolTypeWebSearch:
		if t.ResponsesToolWebSearch != nil {
			typeBytes, err = MarshalSorted(t.ResponsesToolWebSearch)
		}
	case ResponsesToolTypeWebFetch:
		if t.ResponsesToolWebFetch != nil {
			typeBytes, err = MarshalSorted(t.ResponsesToolWebFetch)
		}
	case ResponsesToolTypeMCP:
		if t.ResponsesToolMCP != nil {
			typeBytes, err = MarshalSorted(t.ResponsesToolMCP)
		}
	case ResponsesToolTypeCodeInterpreter:
		if t.ResponsesToolCodeInterpreter != nil {
			typeBytes, err = MarshalSorted(t.ResponsesToolCodeInterpreter)
		}
	case ResponsesToolTypeImageGeneration:
		if t.ResponsesToolImageGeneration != nil {
			typeBytes, err = MarshalSorted(t.ResponsesToolImageGeneration)
		}
	case ResponsesToolTypeLocalShell:
		if t.ResponsesToolLocalShell != nil {
			typeBytes, err = MarshalSorted(t.ResponsesToolLocalShell)
		}
	case ResponsesToolTypeShell:
		if t.ResponsesToolShell != nil {
			typeBytes, err = MarshalSorted(t.ResponsesToolShell)
		}
	case ResponsesToolTypeCustom:
		if t.ResponsesToolCustom != nil {
			typeBytes, err = MarshalSorted(t.ResponsesToolCustom)
		}
	case ResponsesToolTypeWebSearchPreview:
		if t.ResponsesToolWebSearchPreview != nil {
			typeBytes, err = MarshalSorted(t.ResponsesToolWebSearchPreview)
		}
	case ResponsesToolTypeToolSearch:
		if t.ResponsesToolToolSearch != nil {
			typeBytes, err = MarshalSorted(t.ResponsesToolToolSearch)
		}
	case ResponsesToolTypeNamespace:
		if t.ResponsesToolNamespace != nil {
			typeBytes, err = MarshalSorted(t.ResponsesToolNamespace)
		}
	case ResponsesToolTypeXSearch:
		if t.ResponsesToolXSearch != nil {
			typeBytes, err = MarshalSorted(t.ResponsesToolXSearch)
		}
	case ResponsesToolTypeAdvisor: // Anthropic advisor server tool
		if t.ResponsesToolAdvisor != nil {
			typeBytes, err = MarshalSorted(t.ResponsesToolAdvisor)
		}
	case ResponsesToolTypeVideoRead:
		if t.ResponsesToolVideoRead != nil {
			typeBytes, err = MarshalSorted(t.ResponsesToolVideoRead)
		}
	}
	if err != nil {
		return nil, err
	}

	// Merge type-specific fields into data preserving their serialization order
	if typeBytes != nil {
		data, err = mergeJSONFields(data, typeBytes)
		if err != nil {
			return nil, err
		}
	}

	return data, nil
}

// UnmarshalJSON implements custom JSON unmarshaling for ResponsesTool
// It unmarshals common fields first, then the appropriate embedded struct based on type
func (t *ResponsesTool) UnmarshalJSON(data []byte) error {
	// gjson never validates its input, so the malformed-JSON rejection the
	// previous map decode gave us for free has to be explicit here.
	if !gjson.ValidBytes(data) {
		return fmt.Errorf("invalid JSON in ResponsesTool")
	}

	// One pass over the object for every common field. This replaces a decode
	// into map[string]interface{} (which parsed the whole tool a second time
	// just to read the type discriminator) plus a MarshalSorted/Unmarshal
	// round-trip per structured field to convert interface{} back to a struct.
	// The indices below must stay aligned with this path list.
	fields := gjson.GetManyBytes(data,
		"type",                  // 0
		"name",                  // 1
		"description",           // 2
		"cache_control",         // 3
		"defer_loading",         // 4
		"allowed_callers",       // 5
		"input_examples",        // 6
		"eager_input_streaming", // 7
		"function",              // 8 — Chat Completions wrapper, lifted below
		"async",                 // 9
		"max_characters",        // 10
	)

	// Extract type field
	typeField := fields[0]
	if !typeField.Exists() {
		return fmt.Errorf("missing required 'type' field in ResponsesTool")
	}
	if typeField.Type != gjson.String {
		return fmt.Errorf("'type' field must be a string")
	}
	typeStr := typeField.String()
	t.Type = normalizeResponsesToolType(ResponsesToolType(typeStr))

	// Unmarshal common fields. Values of the wrong JSON type are skipped rather
	// than rejected, preserving the tolerance of the `raw[k].(string)` /
	// `raw[k].(bool)` type assertions this replaced — clients in the wild send
	// e.g. "defer_loading": "true", and that has always been a no-op, not a 400.
	if v := fields[1]; v.Type == gjson.String {
		t.Name = new(v.String())
	}
	if v := fields[2]; v.Type == gjson.String {
		t.Description = new(v.String())
	}
	if v := fields[9]; v.IsBool() {
		t.Async = new(v.Bool())
	}
	if v := fields[3]; v.Exists() {
		var cc CacheControl
		if err := Unmarshal([]byte(v.Raw), &cc); err != nil {
			return err
		}
		t.CacheControl = &cc
	}
	// Anthropic-native tool flags. Mirror the emit side in MarshalJSON above —
	// without these reads, a round-trip silently drops the fields.
	if v := fields[4]; v.IsBool() {
		t.DeferLoading = new(v.Bool())
	}
	if v := fields[5]; v.Exists() {
		if err := Unmarshal([]byte(v.Raw), &t.AllowedCallers); err != nil {
			return err
		}
	}
	if v := fields[6]; v.Exists() {
		if err := Unmarshal([]byte(v.Raw), &t.InputExamples); err != nil {
			return err
		}
	}
	if v := fields[7]; v.IsBool() {
		t.EagerInputStreaming = new(v.Bool())
	}
	if v := fields[10]; v.Type == gjson.Number {
		t.MaxCharacters = new(int(v.Int()))
	}

	// Anthropic's tool-search meta-tool identifies its variant (regex vs bm25)
	// in the type, which normalizeResponsesToolType has just collapsed to the
	// canonical "tool_search". Backfill the variant onto Name so it survives —
	// an explicitly supplied name always wins.
	if t.Type == ResponsesToolTypeToolSearch && t.Name == nil {
		if variant := ToolSearchVariantName(typeStr); variant != "" {
			t.Name = new(variant)
		}
	}

	// Based on type, unmarshal into the appropriate embedded struct
	switch t.Type {
	case ResponsesToolTypeFunction:
		var funcTool ResponsesToolFunction
		if err := Unmarshal(data, &funcTool); err != nil {
			return err
		}
		// Chat Completions format nests the definition under "function":
		//   {"type":"function","function":{"name":...,"parameters":...}}
		// Clients like Cursor send this shape to Responses endpoints; without
		// lifting the nested fields the tool parses with a nil name and
		// providers that require one (e.g. Bedrock) reject the request.
		// Top-level (Responses format) fields win when both are present.
		//
		// Only the wrapper subobject is decoded, not the whole tool again. A
		// JSON null matches the old map decoder's behaviour: the key is present
		// but the wrapper stays nil, so nothing is lifted and nothing errors.
		if wrapper := fields[8]; wrapper.Exists() && wrapper.Type != gjson.Null {
			var nested struct {
				Name        *string                 `json:"name"`
				Description *string                 `json:"description"`
				Parameters  *ToolFunctionParameters `json:"parameters"`
				Strict      *bool                   `json:"strict"`
			}
			if err := Unmarshal([]byte(wrapper.Raw), &nested); err != nil {
				return fmt.Errorf("invalid 'function' object in ResponsesTool: %w", err)
			}
			if t.Name == nil {
				t.Name = nested.Name
			}
			if t.Description == nil {
				t.Description = nested.Description
			}
			if funcTool.Parameters == nil {
				funcTool.Parameters = nested.Parameters
			}
			if funcTool.Strict == nil {
				funcTool.Strict = nested.Strict
			}
		}
		t.ResponsesToolFunction = &funcTool

	case ResponsesToolTypeFileSearch:
		var fileSearchTool ResponsesToolFileSearch
		if err := Unmarshal(data, &fileSearchTool); err != nil {
			return err
		}
		t.ResponsesToolFileSearch = &fileSearchTool

	case ResponsesToolTypeComputerUsePreview:
		var computerTool ResponsesToolComputerUsePreview
		if err := Unmarshal(data, &computerTool); err != nil {
			return err
		}
		t.ResponsesToolComputerUsePreview = &computerTool

	case ResponsesToolTypeWebSearch:
		var webSearchTool ResponsesToolWebSearch
		if err := Unmarshal(data, &webSearchTool); err != nil {
			return err
		}
		t.ResponsesToolWebSearch = &webSearchTool

	case ResponsesToolTypeWebFetch:
		var webFetchTool ResponsesToolWebFetch
		if err := Unmarshal(data, &webFetchTool); err != nil {
			return err
		}
		t.ResponsesToolWebFetch = &webFetchTool

	case ResponsesToolTypeMCP:
		var mcpTool ResponsesToolMCP
		if err := Unmarshal(data, &mcpTool); err != nil {
			return err
		}
		t.ResponsesToolMCP = &mcpTool

	case ResponsesToolTypeCodeInterpreter:
		var codeInterpreterTool ResponsesToolCodeInterpreter
		if err := Unmarshal(data, &codeInterpreterTool); err != nil {
			return err
		}
		t.ResponsesToolCodeInterpreter = &codeInterpreterTool

	case ResponsesToolTypeImageGeneration:
		var imageGenTool ResponsesToolImageGeneration
		if err := Unmarshal(data, &imageGenTool); err != nil {
			return err
		}
		t.ResponsesToolImageGeneration = &imageGenTool

	case ResponsesToolTypeLocalShell:
		var localShellTool ResponsesToolLocalShell
		if err := Unmarshal(data, &localShellTool); err != nil {
			return err
		}
		t.ResponsesToolLocalShell = &localShellTool

	case ResponsesToolTypeShell:
		var shellTool ResponsesToolShell
		if err := Unmarshal(data, &shellTool); err != nil {
			return err
		}
		t.ResponsesToolShell = &shellTool

	case ResponsesToolTypeCustom:
		var customTool ResponsesToolCustom
		if err := Unmarshal(data, &customTool); err != nil {
			return err
		}
		t.ResponsesToolCustom = &customTool

	case ResponsesToolTypeWebSearchPreview:
		var webSearchPreviewTool ResponsesToolWebSearchPreview
		if err := Unmarshal(data, &webSearchPreviewTool); err != nil {
			return err
		}
		t.ResponsesToolWebSearchPreview = &webSearchPreviewTool

	case ResponsesToolTypeToolSearch:
		var toolSearchTool ResponsesToolToolSearch
		if err := Unmarshal(data, &toolSearchTool); err != nil {
			return err
		}
		t.ResponsesToolToolSearch = &toolSearchTool

	case ResponsesToolTypeNamespace:
		var namespaceTool ResponsesToolNamespace
		if err := Unmarshal(data, &namespaceTool); err != nil {
			return err
		}
		t.ResponsesToolNamespace = &namespaceTool

	case ResponsesToolTypeXSearch:
		var xSearchTool ResponsesToolXSearch
		if err := Unmarshal(data, &xSearchTool); err != nil {
			return err
		}
		t.ResponsesToolXSearch = &xSearchTool

	case ResponsesToolTypeAdvisor: // Anthropic advisor server tool
		var advisorTool ResponsesToolAdvisor
		if err := Unmarshal(data, &advisorTool); err != nil {
			return err
		}
		t.ResponsesToolAdvisor = &advisorTool

	case ResponsesToolTypeVideoRead:
		var videoReadTool ResponsesToolVideoRead
		if err := Unmarshal(data, &videoReadTool); err != nil {
			return err
		}
		t.ResponsesToolVideoRead = &videoReadTool
	}

	return nil
}

// ResponsesToolFunction represents a tool function
type ResponsesToolFunction struct {
	Parameters   *ToolFunctionParameters `json:"parameters,omitempty"`    // A JSON schema object describing the parameters
	Strict       *bool                   `json:"strict"`                  // Whether to enforce strict parameter validation
	OutputSchema *OrderedMap             `json:"output_schema,omitempty"` // JSON schema of the value encoded in string outputs (OpenAI)
}

// ResponsesToolFileSearch represents a tool file search
type ResponsesToolFileSearch struct {
	VectorStoreIDs []string                               `json:"vector_store_ids"`          // The IDs of the vector stores to search
	Filters        *ResponsesToolFileSearchFilter         `json:"filters,omitempty"`         // A filter to apply
	MaxNumResults  *int                                   `json:"max_num_results,omitempty"` // Maximum results (1-50)
	RankingOptions *ResponsesToolFileSearchRankingOptions `json:"ranking_options,omitempty"` // Ranking options for search
}

// ResponsesToolFileSearchFilter represents a file search filter
type ResponsesToolFileSearchFilter struct {
	Type string `json:"type"` // "eq" | "ne" | "gt" | "gte" | "lt" | "lte" | "in" | "nin" | "and" | "or"

	// Filter types - only one should be set
	*ResponsesToolFileSearchComparisonFilter
	*ResponsesToolFileSearchCompoundFilter
}

// MarshalJSON implements custom JSON marshaling for ResponsesToolFileSearchFilter
func (f *ResponsesToolFileSearchFilter) MarshalJSON() ([]byte, error) {
	// Validate that exactly one filter type is set
	if f.ResponsesToolFileSearchComparisonFilter != nil && f.ResponsesToolFileSearchCompoundFilter != nil {
		return nil, fmt.Errorf("both comparison and compound filters are set; only one should be non-nil")
	}
	if f.ResponsesToolFileSearchComparisonFilter == nil && f.ResponsesToolFileSearchCompoundFilter == nil {
		return nil, fmt.Errorf("neither comparison nor compound filter is set; exactly one must be non-nil")
	}

	// Build JSON bytes with deterministic key order using sjson
	data := []byte(`{}`)
	var err error

	if data, err = sjson.SetBytes(data, "type", f.Type); err != nil {
		return nil, err
	}

	switch f.Type {
	case "eq", "ne", "gt", "gte", "lt", "lte", "in", "nin":
		if f.ResponsesToolFileSearchComparisonFilter == nil {
			return nil, fmt.Errorf("comparison filter is nil but type is %s", f.Type)
		}
		if data, err = sjson.SetBytes(data, "key", f.ResponsesToolFileSearchComparisonFilter.Key); err != nil {
			return nil, err
		}
		if data, err = sjson.SetBytes(data, "value", f.ResponsesToolFileSearchComparisonFilter.Value); err != nil {
			return nil, err
		}
	case "and", "or":
		if f.ResponsesToolFileSearchCompoundFilter == nil {
			return nil, fmt.Errorf("compound filter is nil but type is %s", f.Type)
		}
		filtersBytes, fErr := MarshalSorted(f.ResponsesToolFileSearchCompoundFilter.Filters)
		if fErr != nil {
			return nil, fErr
		}
		if data, err = sjson.SetRawBytes(data, "filters", filtersBytes); err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("unknown filter type: %s", f.Type)
	}

	return data, nil
}

// UnmarshalJSON implements custom JSON unmarshaling for ResponsesToolFileSearchFilter
func (f *ResponsesToolFileSearchFilter) UnmarshalJSON(data []byte) error {
	// First, unmarshal into a map to inspect the type field
	var raw map[string]interface{}
	if err := Unmarshal(data, &raw); err != nil {
		return fmt.Errorf("failed to unmarshal filter JSON: %w", err)
	}

	// Extract the type field
	typeValue, ok := raw["type"]
	if !ok {
		return fmt.Errorf("missing required 'type' field in filter")
	}

	typeStr, ok := typeValue.(string)
	if !ok {
		return fmt.Errorf("'type' field must be a string, got %T", typeValue)
	}

	f.Type = typeStr

	// Initialize the appropriate embedded struct based on type
	switch typeStr {
	case "eq", "ne", "gt", "gte", "lt", "lte", "in", "nin":
		// This is a comparison filter
		f.ResponsesToolFileSearchComparisonFilter = &ResponsesToolFileSearchComparisonFilter{}
		f.ResponsesToolFileSearchCompoundFilter = nil

		// Unmarshal into the comparison filter
		if err := Unmarshal(data, f.ResponsesToolFileSearchComparisonFilter); err != nil {
			return fmt.Errorf("failed to unmarshal comparison filter: %w", err)
		}

		// Validate required fields
		if f.ResponsesToolFileSearchComparisonFilter.Key == "" {
			return fmt.Errorf("comparison filter missing required 'key' field")
		}
		if f.ResponsesToolFileSearchComparisonFilter.Value == nil {
			return fmt.Errorf("comparison filter missing required 'value' field")
		}

	case "and", "or":
		// This is a compound filter
		f.ResponsesToolFileSearchCompoundFilter = &ResponsesToolFileSearchCompoundFilter{}
		f.ResponsesToolFileSearchComparisonFilter = nil

		// Unmarshal into the compound filter
		if err := Unmarshal(data, f.ResponsesToolFileSearchCompoundFilter); err != nil {
			return fmt.Errorf("failed to unmarshal compound filter: %w", err)
		}

		// Validate required fields
		if f.ResponsesToolFileSearchCompoundFilter.Filters == nil {
			return fmt.Errorf("compound filter missing required 'filters' field")
		}
		if len(f.ResponsesToolFileSearchCompoundFilter.Filters) == 0 {
			return fmt.Errorf("compound filter 'filters' array cannot be empty")
		}

	default:
		return fmt.Errorf("unknown filter type: %s (supported types: eq, ne, gt, gte, lt, lte, in, nin, and, or)", typeStr)
	}

	return nil
}

// ResponsesToolFileSearchComparisonFilter represents a file search comparison filter
type ResponsesToolFileSearchComparisonFilter struct {
	Key   string      `json:"key"`   // The key to compare against the value
	Type  string      `json:"type"`  //
	Value interface{} `json:"value"` // The value to compare (string, number, boolean, or an array for in/nin)
}

// ResponsesToolFileSearchCompoundFilter represents a file search compound filter
type ResponsesToolFileSearchCompoundFilter struct {
	Filters []ResponsesToolFileSearchFilter `json:"filters"` // Array of filters to combine
}

// ResponsesToolFileSearchRankingOptions represents a file search ranking options
type ResponsesToolFileSearchRankingOptions struct {
	Ranker         *string  `json:"ranker,omitempty"`          // The ranker to use
	ScoreThreshold *float64 `json:"score_threshold,omitempty"` // Score threshold (0-1)
}

// ResponsesToolComputerUsePreview represents a tool computer use preview
type ResponsesToolComputerUsePreview struct {
	DisplayHeight int    `json:"display_height"` // The height of the computer display
	DisplayWidth  int    `json:"display_width"`  // The width of the computer display
	Environment   string `json:"environment"`    // The type of computer environment to control

	EnableZoom *bool `json:"enable_zoom,omitempty"` // for computer tool in anthropic only
}

// ResponsesToolWebSearch represents a tool web search
type ResponsesToolWebSearch struct {
	ExternalWebAccess  *bool                               `json:"external_web_access,omitempty"`
	Filters            *ResponsesToolWebSearchFilters      `json:"filters,omitempty"`              // Filters for the search
	SearchContentTypes []string                            `json:"search_content_types,omitempty"` // "text" | "image"
	SearchContextSize  *string                             `json:"search_context_size,omitempty"`  // "low" | "medium" | "high"
	UserLocation       *ResponsesToolWebSearchUserLocation `json:"user_location,omitempty"`        // The approximate location of the user

	// Anthropic only
	MaxUses *int    `json:"max_uses,omitempty"`           // Maximum number of uses for the search
	Version *string `json:"web_search_version,omitempty"` // Preserve an explicit Anthropic tool version
}

// ResponsesToolWebSearchFilters represents filters for web search
type ResponsesToolWebSearchFilters struct {
	AllowedDomains []string `json:"allowed_domains,omitempty"` // Allowed domains for the search
	BlockedDomains []string `json:"blocked_domains,omitempty"` // Blocked domains for the search, only used in anthropic

	// Gemini only
	// Filter search results to a specific time range.
	// If users set a start time, they must set an end time (and vice versa).
	TimeRangeFilter *Interval `json:"time_range_filter,omitempty"`
}

// Interval represents a time interval, encoded as a start time (inclusive) and an end time (exclusive).
// The start time must be less than or equal to the end time.
// When the start equals the end time, the interval is an empty interval.
// (matches no time)
// When both start and end are unspecified, the interval matches any time.
type Interval struct {
	// Optional. The start time of the interval.
	StartTime time.Time `json:"start_time,omitempty"`
	// Optional. The end time of the interval.
	EndTime time.Time `json:"end_time,omitempty"`
}

func (i *Interval) UnmarshalJSON(data []byte) error {
	type Alias Interval
	aux := &struct {
		StartTime *time.Time `json:"start_time,omitempty"`
		EndTime   *time.Time `json:"end_time,omitempty"`
		*Alias
	}{
		Alias: (*Alias)(i),
	}

	if err := Unmarshal(data, &aux); err != nil {
		return err
	}

	if !reflect.ValueOf(aux.StartTime).IsZero() {
		i.StartTime = time.Time(*aux.StartTime)
	}

	if !reflect.ValueOf(aux.EndTime).IsZero() {
		i.EndTime = time.Time(*aux.EndTime)
	}

	return nil
}

func (i *Interval) MarshalJSON() ([]byte, error) {
	type Alias Interval
	aux := &struct {
		StartTime *time.Time `json:"start_time,omitempty"`
		EndTime   *time.Time `json:"end_time,omitempty"`
		*Alias
	}{
		Alias: (*Alias)(i),
	}

	if !reflect.ValueOf(i.StartTime).IsZero() {
		aux.StartTime = (*time.Time)(&i.StartTime)
	}

	if !reflect.ValueOf(i.EndTime).IsZero() {
		aux.EndTime = (*time.Time)(&i.EndTime)
	}

	return MarshalSorted(aux)
}

// ResponsesToolWebSearchUserLocation - The approximate location of the user
type ResponsesToolWebSearchUserLocation struct {
	City     *string `json:"city,omitempty"`     // Free text input for the city
	Country  *string `json:"country,omitempty"`  // Two-letter ISO country code
	Region   *string `json:"region,omitempty"`   // Free text input for the region
	Timezone *string `json:"timezone,omitempty"` // IANA timezone
	Type     *string `json:"type,omitempty"`     // always "approximate"

	// Gemini only
	Latitude  *float64 `json:"latitude,omitempty"`  // Degrees, [-90.0, +90.0]
	Longitude *float64 `json:"longitude,omitempty"` // Degrees, [-180.0, +180.0]
}

// ResponsesToolMCP - Give the model access to additional tools via remote MCP servers
type ResponsesToolMCP struct {
	ServerLabel       string                                       `json:"server_label"`                 // A label for this MCP server
	AllowedTools      *ResponsesToolMCPAllowedTools                `json:"allowed_tools,omitempty"`      // List of allowed tool names or filter
	Authorization     *string                                      `json:"authorization,omitempty"`      // OAuth access token
	ConnectorID       *string                                      `json:"connector_id,omitempty"`       // Service connector ID
	Headers           *map[string]string                           `json:"headers,omitempty"`            // Optional HTTP headers
	RequireApproval   *ResponsesToolMCPAllowedToolsApprovalSetting `json:"require_approval,omitempty"`   // Tool approval settings
	ServerDescription *string                                      `json:"server_description,omitempty"` // Optional server description
	ServerURL         *string                                      `json:"server_url,omitempty"`         // The URL for the MCP server
	TunnelID          *string                                      `json:"tunnel_id,omitempty"`          // Secure MCP Tunnel ID used instead of server_url

	// Anthropic mcp_toolset configuration carried verbatim (default_config / configs). Not an OpenAI field.
	DefaultConfig *ResponsesToolMCPToolConfig            `json:"default_config,omitempty"`
	ToolConfigs   map[string]*ResponsesToolMCPToolConfig `json:"tool_configs,omitempty"`
}

// ResponsesToolMCPToolConfig is one Anthropic mcp_toolset tool config: the default for every
// tool on the server, or the override for one named tool.
type ResponsesToolMCPToolConfig struct {
	Enabled      *bool `json:"enabled,omitempty"`
	DeferLoading *bool `json:"defer_loading,omitempty"`
}

// ResponsesToolMCPAllowedTools - List of allowed tool names or a filter object
type ResponsesToolMCPAllowedTools struct {
	// Either a simple array of tool names or a filter object
	ToolNames []string
	Filter    *ResponsesToolMCPAllowedToolsFilter
}

func (a ResponsesToolMCPAllowedTools) MarshalJSON() ([]byte, error) {
	if a.ToolNames != nil && a.Filter != nil {
		return nil, fmt.Errorf("both ToolNames and Filter are set; only one should be non-nil")
	}
	if a.ToolNames != nil {
		return MarshalSorted(a.ToolNames)
	}
	if a.Filter != nil {
		return MarshalSorted(a.Filter)
	}
	return MarshalSorted(nil)
}

func (a *ResponsesToolMCPAllowedTools) UnmarshalJSON(data []byte) error {
	var toolNames []string
	if err := Unmarshal(data, &toolNames); err == nil {
		*a = ResponsesToolMCPAllowedTools{ToolNames: toolNames}
		return nil
	}
	var filter ResponsesToolMCPAllowedToolsFilter
	if err := Unmarshal(data, &filter); err == nil {
		*a = ResponsesToolMCPAllowedTools{Filter: &filter}
		return nil
	}
	return fmt.Errorf("mcp allowed_tools is neither an array of tool names nor a filter object")
}

// ResponsesToolMCPAllowedToolsFilter - A filter object to specify which tools are allowed
type ResponsesToolMCPAllowedToolsFilter struct {
	ReadOnly  *bool    `json:"read_only,omitempty"`  // Whether tool is read-only
	ToolNames []string `json:"tool_names,omitempty"` // List of allowed tool names
}

// ResponsesToolMCPAllowedToolsApprovalSetting - Specify which tools require approval
type ResponsesToolMCPAllowedToolsApprovalSetting struct {
	// Either a string setting or filter objects
	Setting *string                                     `json:",omitempty"` // "always" | "never"
	Always  *ResponsesToolMCPAllowedToolsApprovalFilter `json:"always,omitempty"`
	Never   *ResponsesToolMCPAllowedToolsApprovalFilter `json:"never,omitempty"`
}

// MarshalJSON implements custom JSON marshalling for ResponsesToolMCPAllowedToolsApprovalSetting
func (as ResponsesToolMCPAllowedToolsApprovalSetting) MarshalJSON() ([]byte, error) {
	// Validation: ensure only one representation is set
	if as.Setting != nil && (as.Always != nil || as.Never != nil) {
		return nil, fmt.Errorf("only one of 'Setting' or ('Always'/'Never') can be set")
	}

	if as.Setting != nil {
		return MarshalSorted(*as.Setting)
	}
	if as.Always != nil || as.Never != nil {
		// Build JSON bytes with deterministic key order using sjson
		data := []byte(`{}`)
		var err error
		if as.Always != nil {
			alwaysBytes, aErr := MarshalSorted(as.Always)
			if aErr != nil {
				return nil, aErr
			}
			if data, err = sjson.SetRawBytes(data, "always", alwaysBytes); err != nil {
				return nil, err
			}
		}
		if as.Never != nil {
			neverBytes, nErr := MarshalSorted(as.Never)
			if nErr != nil {
				return nil, nErr
			}
			if data, err = sjson.SetRawBytes(data, "never", neverBytes); err != nil {
				return nil, err
			}
		}
		return data, nil
	}
	// If all are nil, return null
	return MarshalSorted(nil)
}

// UnmarshalJSON implements custom JSON unmarshalling for ResponsesToolMCPAllowedToolsApprovalSetting
func (as *ResponsesToolMCPAllowedToolsApprovalSetting) UnmarshalJSON(data []byte) error {
	// First, try to unmarshal as a direct string
	var settingStr string
	if err := Unmarshal(data, &settingStr); err == nil {
		as.Setting = &settingStr
		return nil
	}

	// Try to unmarshal as an object with always/never fields
	var obj struct {
		Always *ResponsesToolMCPAllowedToolsApprovalFilter `json:"always,omitempty"`
		Never  *ResponsesToolMCPAllowedToolsApprovalFilter `json:"never,omitempty"`
	}
	if err := Unmarshal(data, &obj); err == nil {
		as.Always = obj.Always
		as.Never = obj.Never
		return nil
	}

	return fmt.Errorf("require_approval field is neither a string nor an object with always/never filters")
}

// ResponsesToolMCPAllowedToolsApprovalFilter - Filter for approval settings
type ResponsesToolMCPAllowedToolsApprovalFilter struct {
	ReadOnly  *bool    `json:"read_only,omitempty"`  // Whether tool is read-only
	ToolNames []string `json:"tool_names,omitempty"` // List of tool names
}

// ResponsesToolCodeInterpreter represents a tool code interpreter
type ResponsesToolCodeInterpreter struct {
	Container interface{} `json:"container"` // Container ID or object with file IDs
	// Anthropic code_execution tool version (code_execution_20250825 |
	// _20260120 | _20260521 | legacy _20250522). Preserved verbatim so the
	// requested capability tier round-trips; ignored by other providers and
	// stripped before any OpenAI-compatible request (see openai/types.go).
	Version *string `json:"code_execution_version,omitempty"`
}

// ResponsesToolImageGeneration represents a tool image generation
type ResponsesToolImageGeneration struct {
	Action            *string                                     `json:"action,omitempty"`             // "generate" | "edit" | "auto"
	Background        *string                                     `json:"background,omitempty"`         // "transparent" | "opaque" | "auto"
	InputFidelity     *string                                     `json:"input_fidelity,omitempty"`     // "high" | "low"
	InputImageMask    *ResponsesToolImageGenerationInputImageMask `json:"input_image_mask,omitempty"`   // Optional mask for inpainting
	Model             *string                                     `json:"model,omitempty"`              // Image generation model
	Moderation        *string                                     `json:"moderation,omitempty"`         // Moderation level
	OutputCompression *int                                        `json:"output_compression,omitempty"` // Compression level (0-100)
	OutputFormat      *string                                     `json:"output_format,omitempty"`      // "png" | "webp" | "jpeg"
	PartialImages     *int                                        `json:"partial_images,omitempty"`     // Number of partial images (0-3)
	Quality           *string                                     `json:"quality,omitempty"`            // "low" | "medium" | "high" | "auto"
	Size              *string                                     `json:"size,omitempty"`               // Image size
}

// ResponsesToolImageGenerationInputImageMask represents a image generation input image mask
type ResponsesToolImageGenerationInputImageMask struct {
	FileID   *string `json:"file_id,omitempty"`   // File ID for the mask image
	ImageURL *string `json:"image_url,omitempty"` // Base64-encoded mask image
}

// ResponsesToolLocalShell represents a tool local shell
type ResponsesToolLocalShell struct {
	// No unique fields needed since Type is now in the top-level struct
}

// ResponsesToolShell represents OpenAI's shell tool, the successor to local_shell.
type ResponsesToolShell struct {
	Environment *ResponsesToolShellEnvironment `json:"environment,omitempty"`
}

// ResponsesToolShellEnvironment says where the commands run.
type ResponsesToolShellEnvironment struct {
	Type string `json:"type"` // "local" | "container_auto" | "container_reference"

	// container_auto
	FileIDs       []string                         `json:"file_ids,omitempty"`
	MemoryLimit   *string                          `json:"memory_limit,omitempty"` // "1g" | "4g" | "16g" | "64g"
	NetworkPolicy *ResponsesToolShellNetworkPolicy `json:"network_policy,omitempty"`

	// Skills are carried by both local and container_auto, in different shapes
	Skills []ResponsesToolShellSkill `json:"skills,omitempty"`

	// container_reference
	ContainerID *string `json:"container_id,omitempty"`
}

// ResponsesToolShellNetworkPolicy is the outbound network policy of a container_auto environment.
type ResponsesToolShellNetworkPolicy struct {
	Type           string                           `json:"type"` // "disabled" | "allowlist"
	AllowedDomains []string                         `json:"allowed_domains,omitempty"`
	DomainSecrets  []ResponsesToolShellDomainSecret `json:"domain_secrets,omitempty"`
}

// ResponsesToolShellDomainSecret is a secret injected for an allowlisted domain.
type ResponsesToolShellDomainSecret struct {
	Domain string `json:"domain"`
	Name   string `json:"name"`
	Value  string `json:"value"`
}

// ResponsesToolShellSkill is a local skill (name/description/path), a skill_reference
// or an inline skill bundle.
type ResponsesToolShellSkill struct {
	Type        *string                        `json:"type,omitempty"` // "skill_reference" | "inline"; absent on local skills
	Name        *string                        `json:"name,omitempty"`
	Description *string                        `json:"description,omitempty"`
	Path        *string                        `json:"path,omitempty"`     // local
	SkillID     *string                        `json:"skill_id,omitempty"` // skill_reference
	Version     *string                        `json:"version,omitempty"`  // skill_reference
	Source      *ResponsesToolShellSkillSource `json:"source,omitempty"`   // inline
}

// ResponsesToolShellSkillSource is the payload of an inline skill.
type ResponsesToolShellSkillSource struct {
	Type      string `json:"type"`       // always "base64"
	MediaType string `json:"media_type"` // always "application/zip"
	Data      string `json:"data"`       // base64-encoded zip bundle
}

// ResponsesToolCustom represents a custom tool
type ResponsesToolCustom struct {
	Format *ResponsesToolCustomFormat `json:"format,omitempty"` // The input format
}

// ResponsesToolCustomFormat represents the input format for the custom tool
type ResponsesToolCustomFormat struct {
	Type string `json:"type"` // always "text"

	// For Grammar
	Definition *string `json:"definition,omitempty"` // The grammar definition
	Syntax     *string `json:"syntax,omitempty"`     // "lark" | "regex"
}

// ResponsesToolWebSearchPreview represents a web search preview
type ResponsesToolWebSearchPreview struct {
	SearchContextSize *string                             `json:"search_context_size,omitempty"` // "low" | "medium" | "high"
	UserLocation      *ResponsesToolWebSearchUserLocation `json:"user_location,omitempty"`       // The user's location
}

// ResponsesToolVideoRead is OpenAI's video_read tool (gpt-6.3-astra). With Execution "server"
// OpenAI reads the video named by an input_video_reference file_id; with "client" the model
// emits video_read_call items and the caller answers with video_read_call_output.
type ResponsesToolVideoRead struct {
	Execution *string `json:"execution,omitempty"` // "server" | "client"
}

// ResponsesToolToolSearch represents a Responses API tool_search tool.
type ResponsesToolToolSearch struct {
	Execution  *string                 `json:"execution,omitempty"`
	Parameters *ToolFunctionParameters `json:"parameters,omitempty"`
}

// ResponsesToolWebFetch represents a web fetch tool
type ResponsesToolWebFetch struct {
	Version           *string                        `json:"web_fetch_version,omitempty"` // Preserve an explicit Anthropic tool version
	MaxUses           *int                           `json:"max_uses,omitempty"`
	Filters           *ResponsesToolWebSearchFilters `json:"filters,omitempty"`
	MaxContentTokens  *int                           `json:"max_content_tokens,omitempty"`
	UseCache          *bool                          `json:"use_cache,omitempty"`
	ResponseInclusion *string                        `json:"response_inclusion,omitempty"` // "full" | "excluded" (web_fetch_20260318+)
}

// ResponsesToolAdvisorCaching toggles advisor-side prompt caching.
type ResponsesToolAdvisorCaching struct {
	Type string `json:"type"`          // "ephemeral"
	TTL  string `json:"ttl,omitempty"` // "5m" | "1h"
}

// ResponsesToolAdvisor carries the Anthropic advisor_20260301 server-tool
// config. Anthropic-only; ignored by providers that don't support it.
type ResponsesToolAdvisor struct {
	Model     string                       `json:"model,omitempty"`      // advisor model id (required by Anthropic)
	MaxUses   *int                         `json:"max_uses,omitempty"`   // per-request cap on advisor calls
	MaxTokens *int                         `json:"max_tokens,omitempty"` // caps advisor output per call; minimum 1024
	Caching   *ResponsesToolAdvisorCaching `json:"caching,omitempty"`    // advisor-side prompt caching toggle
}

// ResponsesToolNamespace represents a namespace tool that groups related function tools.
type ResponsesToolNamespace struct {
	Tools []ResponsesTool `json:"tools,omitempty"`
}

// NamespaceToolAlias is what a flattened tool name stands for: the namespace and the
// bare function name the caller sent. Bifrost flattens namespace tools to
// "<namespace>__<function>" for wires that do not understand the namespace type, keeps
// one of these per alias on the request context, and uses it to hand the caller back
// a function_call item with the OpenAI shape (bare name plus a separate namespace).
type NamespaceToolAlias struct {
	Namespace string
	Name      string
}

// ResponsesToolXSearch represents the xAI-native x_search server-side tool.
// All fields are optional; when omitted xAI searches without restrictions.
// See https://docs.x.ai/developers/tools/x-search#x-search-parameters
type ResponsesToolXSearch struct {
	// AllowedXHandles restricts search to posts from these X accounts (max 10).
	// Mutually exclusive with ExcludedXHandles.
	AllowedXHandles []string `json:"allowed_x_handles,omitempty"`
	// ExcludedXHandles excludes posts from these X accounts from results.
	// Mutually exclusive with AllowedXHandles.
	ExcludedXHandles []string `json:"excluded_x_handles,omitempty"`
	// FromDate is the start date for tweet search (ISO 8601 date or datetime string).
	FromDate *string `json:"from_date,omitempty"`
	// ToDate is the end date for tweet search (ISO 8601 date or datetime string).
	ToDate *string `json:"to_date,omitempty"`
	// EnableImageUnderstanding controls whether images in tweets are analyzed.
	EnableImageUnderstanding *bool `json:"enable_image_understanding,omitempty"`
	// EnableVideoUnderstanding controls whether videos in tweets are analyzed.
	EnableVideoUnderstanding *bool `json:"enable_video_understanding,omitempty"`
}

// ======================================================= Streaming Structs =======================================================

type ResponsesStreamResponseType string

const (
	// Ping events are just keepalive (sent by very few providers, Anthropic is one of them)
	ResponsesStreamResponseTypePing ResponsesStreamResponseType = "response.ping"

	// Deprecated: retained for source compatibility. Providers no longer synthesize
	// generic raw events; supported provider events have explicit types.
	ResponsesStreamResponseTypeProviderRawEvent ResponsesStreamResponseType = "response.provider_raw_event"
	// SafeguardsUpdate carries an Anthropic classifier event, omitted on OpenAI surfaces.
	ResponsesStreamResponseTypeSafeguardsUpdate ResponsesStreamResponseType = "response.safeguards_update"
	// InteractionEvent carries a Gemini Interactions event with no Responses form to the native /genai
	// route, omitted on OpenAI surfaces.
	ResponsesStreamResponseTypeInteractionEvent ResponsesStreamResponseType = "response.interaction_event"

	ResponsesStreamResponseTypeCreated    ResponsesStreamResponseType = "response.created"
	ResponsesStreamResponseTypeInProgress ResponsesStreamResponseType = "response.in_progress"
	ResponsesStreamResponseTypeCompleted  ResponsesStreamResponseType = "response.completed"
	ResponsesStreamResponseTypeFailed     ResponsesStreamResponseType = "response.failed"
	ResponsesStreamResponseTypeIncomplete ResponsesStreamResponseType = "response.incomplete"

	ResponsesStreamResponseTypeOutputItemAdded ResponsesStreamResponseType = "response.output_item.added"
	ResponsesStreamResponseTypeOutputItemDone  ResponsesStreamResponseType = "response.output_item.done"

	ResponsesStreamResponseTypeContentPartAdded ResponsesStreamResponseType = "response.content_part.added"
	ResponsesStreamResponseTypeContentPartDone  ResponsesStreamResponseType = "response.content_part.done"

	ResponsesStreamResponseTypeOutputTextDelta ResponsesStreamResponseType = "response.output_text.delta"
	ResponsesStreamResponseTypeOutputTextDone  ResponsesStreamResponseType = "response.output_text.done"

	ResponsesStreamResponseTypeRefusalDelta ResponsesStreamResponseType = "response.refusal.delta"
	ResponsesStreamResponseTypeRefusalDone  ResponsesStreamResponseType = "response.refusal.done"

	ResponsesStreamResponseTypeFunctionCallArgumentsDelta     ResponsesStreamResponseType = "response.function_call_arguments.delta"
	ResponsesStreamResponseTypeFunctionCallArgumentsDone      ResponsesStreamResponseType = "response.function_call_arguments.done"
	ResponsesStreamResponseTypeFileSearchCallInProgress       ResponsesStreamResponseType = "response.file_search_call.in_progress"
	ResponsesStreamResponseTypeFileSearchCallSearching        ResponsesStreamResponseType = "response.file_search_call.searching"
	ResponsesStreamResponseTypeFileSearchCallResultsAdded     ResponsesStreamResponseType = "response.file_search_call.results.added"
	ResponsesStreamResponseTypeFileSearchCallResultsCompleted ResponsesStreamResponseType = "response.file_search_call.results.completed"
	ResponsesStreamResponseTypeWebSearchCallInProgress        ResponsesStreamResponseType = "response.web_search_call.in_progress"
	ResponsesStreamResponseTypeWebSearchCallSearching         ResponsesStreamResponseType = "response.web_search_call.searching"
	ResponsesStreamResponseTypeWebSearchCallCompleted         ResponsesStreamResponseType = "response.web_search_call.completed"
	ResponsesStreamResponseTypeWebSearchCallResultsAdded      ResponsesStreamResponseType = "response.web_search_call.results.added"
	ResponsesStreamResponseTypeWebSearchCallResultsCompleted  ResponsesStreamResponseType = "response.web_search_call.results.completed"

	ResponsesStreamResponseTypeWebFetchCallInProgress ResponsesStreamResponseType = "response.web_fetch_call.in_progress"
	ResponsesStreamResponseTypeWebFetchCallFetching   ResponsesStreamResponseType = "response.web_fetch_call.fetching"
	ResponsesStreamResponseTypeWebFetchCallCompleted  ResponsesStreamResponseType = "response.web_fetch_call.completed"

	ResponsesStreamResponseTypeReasoningSummaryPartAdded ResponsesStreamResponseType = "response.reasoning_summary_part.added"
	ResponsesStreamResponseTypeReasoningSummaryPartDone  ResponsesStreamResponseType = "response.reasoning_summary_part.done"
	ResponsesStreamResponseTypeReasoningSummaryTextDelta ResponsesStreamResponseType = "response.reasoning_summary_text.delta"
	ResponsesStreamResponseTypeReasoningSummaryTextDone  ResponsesStreamResponseType = "response.reasoning_summary_text.done"
	ResponsesStreamResponseTypeReasoningTextDelta        ResponsesStreamResponseType = "response.reasoning_text.delta"
	ResponsesStreamResponseTypeReasoningTextDone         ResponsesStreamResponseType = "response.reasoning_text.done"

	ResponsesStreamResponseTypeImageGenerationCallCompleted    ResponsesStreamResponseType = "response.image_generation_call.completed"
	ResponsesStreamResponseTypeImageGenerationCallGenerating   ResponsesStreamResponseType = "response.image_generation_call.generating"
	ResponsesStreamResponseTypeImageGenerationCallInProgress   ResponsesStreamResponseType = "response.image_generation_call.in_progress"
	ResponsesStreamResponseTypeImageGenerationCallPartialImage ResponsesStreamResponseType = "response.image_generation_call.partial_image"

	ResponsesStreamResponseTypeMCPCallArgumentsDelta  ResponsesStreamResponseType = "response.mcp_call_arguments.delta"
	ResponsesStreamResponseTypeMCPCallArgumentsDone   ResponsesStreamResponseType = "response.mcp_call_arguments.done"
	ResponsesStreamResponseTypeMCPCallCompleted       ResponsesStreamResponseType = "response.mcp_call.completed"
	ResponsesStreamResponseTypeMCPCallFailed          ResponsesStreamResponseType = "response.mcp_call.failed"
	ResponsesStreamResponseTypeMCPCallInProgress      ResponsesStreamResponseType = "response.mcp_call.in_progress"
	ResponsesStreamResponseTypeMCPListToolsCompleted  ResponsesStreamResponseType = "response.mcp_list_tools.completed"
	ResponsesStreamResponseTypeMCPListToolsFailed     ResponsesStreamResponseType = "response.mcp_list_tools.failed"
	ResponsesStreamResponseTypeMCPListToolsInProgress ResponsesStreamResponseType = "response.mcp_list_tools.in_progress"

	ResponsesStreamResponseTypeCodeInterpreterCallInProgress   ResponsesStreamResponseType = "response.code_interpreter_call.in_progress"
	ResponsesStreamResponseTypeCodeInterpreterCallInterpreting ResponsesStreamResponseType = "response.code_interpreter_call.interpreting"
	ResponsesStreamResponseTypeCodeInterpreterCallCompleted    ResponsesStreamResponseType = "response.code_interpreter_call.completed"
	ResponsesStreamResponseTypeCodeInterpreterCallCodeDelta    ResponsesStreamResponseType = "response.code_interpreter_call_code.delta"
	ResponsesStreamResponseTypeCodeInterpreterCallCodeDone     ResponsesStreamResponseType = "response.code_interpreter_call_code.done"

	ResponsesStreamResponseTypeOutputTextAnnotationAdded ResponsesStreamResponseType = "response.output_text.annotation.added"
	ResponsesStreamResponseTypeOutputTextAnnotationDone  ResponsesStreamResponseType = "response.output_text.annotation.done"

	ResponsesStreamResponseTypeQueued ResponsesStreamResponseType = "response.queued"

	ResponsesStreamResponseTypeCustomToolCallInputDelta ResponsesStreamResponseType = "response.custom_tool_call_input.delta"
	ResponsesStreamResponseTypeCustomToolCallInputDone  ResponsesStreamResponseType = "response.custom_tool_call_input.done"

	ResponsesStreamResponseTypeShellCallCommandAdded       ResponsesStreamResponseType = "response.shell_call_command.added"
	ResponsesStreamResponseTypeShellCallCommandDelta       ResponsesStreamResponseType = "response.shell_call_command.delta"
	ResponsesStreamResponseTypeShellCallCommandDone        ResponsesStreamResponseType = "response.shell_call_command.done"
	ResponsesStreamResponseTypeShellCallOutputContentDelta ResponsesStreamResponseType = "response.shell_call_output_content.delta"
	ResponsesStreamResponseTypeShellCallOutputContentDone  ResponsesStreamResponseType = "response.shell_call_output_content.done"

	ResponsesStreamResponseTypeApplyPatchCallOperationDiffDelta ResponsesStreamResponseType = "response.apply_patch_call_operation_diff.delta"
	ResponsesStreamResponseTypeApplyPatchCallOperationDiffDone  ResponsesStreamResponseType = "response.apply_patch_call_operation_diff.done"

	ResponsesStreamResponseTypeError ResponsesStreamResponseType = "error"
)

type BifrostResponsesStreamResponse struct {
	Type           ResponsesStreamResponseType `json:"type"`
	SequenceNumber int                         `json:"sequence_number"`

	Response *BifrostResponsesResponse `json:"response,omitempty"`

	OutputIndex *int `json:"output_index,omitempty"`
	// Item is only emitted on output_item.added / output_item.done. omitempty is
	// required: other event types must not serialize "item": null — strict
	// Responses clients (opencode open-responses protocol) reject null there.
	Item *ResponsesMessage `json:"item,omitempty"`
	// SummaryIndex identifies which summary block within an item a delta belongs to.
	// Emitted on response.reasoning_summary_text.{delta,done} and
	// response.reasoning_summary_part.{added,done}.
	// See https://platform.openai.com/docs/api-reference/responses-streaming
	SummaryIndex *int `json:"summary_index,omitempty"`

	ContentIndex *int                          `json:"content_index,omitempty"`
	ItemID       *string                       `json:"item_id,omitempty"`
	Part         *ResponsesMessageContentBlock `json:"part,omitempty"`

	Delta     *string `json:"delta,omitempty"`
	Signature *string `json:"signature,omitempty"` // Not in OpenAI's spec, but sent by other providers
	// Obfuscation is random padding added to delta events to normalize payload size as a
	// side-channel mitigation. Toggle via StreamOptions.IncludeObfuscation.
	// See https://platform.openai.com/docs/api-reference/responses-streaming
	Obfuscation *string                                    `json:"obfuscation,omitempty"`
	LogProbs    []ResponsesOutputMessageContentTextLogProb `json:"logprobs"`

	Text *string `json:"text,omitempty"` // Full text of the output item, comes with event "response.output_text.done"

	Refusal *string `json:"refusal,omitempty"`

	Arguments *string `json:"arguments,omitempty"`
	// Input carries the full custom-tool payload on custom_tool_call_input.done.
	Input *string `json:"input,omitempty"`

	// Shell tool events. ShellOutputDelta holds the object-shaped `delta` of
	// shell_call_output_content.delta, the only event whose delta is not a string.
	Command          *string                           `json:"command,omitempty"`
	CommandIndex     *int                              `json:"command_index,omitempty"`
	Output           []ResponsesShellCallOutputContent `json:"output,omitempty"`
	ShellOutputDelta *ResponsesShellCallOutputDelta    `json:"-"`

	// Diff carries the assembled patch on response.apply_patch_call_operation_diff.done.
	Diff *string `json:"diff,omitempty"`

	PartialImageB64   *string `json:"partial_image_b64,omitempty"`
	PartialImageIndex *int    `json:"partial_image_index,omitempty"`

	Annotation      *ResponsesOutputMessageContentTextAnnotation `json:"annotation,omitempty"`
	AnnotationIndex *int                                         `json:"annotation_index,omitempty"`

	Error   *ResponsesResponseError `json:"error,omitempty"`
	Code    *string                 `json:"code,omitempty"`
	Message *string                 `json:"message,omitempty"`
	Param   *string                 `json:"param,omitempty"`

	EventID *string `json:"event_id,omitempty"` // Gemini Interactions: the cursor last_event_id resumes after

	ExtraFields BifrostResponseExtraFields `json:"extra_fields"`

	// SafeguardResults carries the Claude Code auto-mode classifier verdicts found
	// top-level on a provider stream event (opaque; forwarded unchanged per the
	// gateway compatibility guide), so the provider-native egress can restore them
	// on the re-rendered frame. Deliberately NOT copied by WithDefaults: OpenAI-shaped
	// surfaces never see it.
	SafeguardResults         json.RawMessage `json:"safeguard_results,omitempty"`
	BedrockContentBlockIndex *int            `json:"-"` // Native Converse index, distinct from the item-local content_index

	// Perplexity-specific fields
	SearchResults []SearchResult `json:"search_results,omitempty"`
	Videos        []VideoResult  `json:"videos,omitempty"`
	Citations     []string       `json:"citations,omitempty"`
}

// ResponsesShellCallOutputDelta is the object-shaped `delta` of
// response.shell_call_output_content.delta.
type ResponsesShellCallOutputDelta struct {
	Stdout *string `json:"stdout,omitempty"`
	Stderr *string `json:"stderr,omitempty"`
}

// MarshalJSON omits event-scoped fields that are nil so strict Responses
// clients do not see explicit nulls on unrelated event types. Some event types
// still intentionally emit empty arrays after WithDefaults populates them.
// resp is a copy, so defaults set here never reach the caller's event.
func (resp BifrostResponsesStreamResponse) MarshalJSON() ([]byte, error) {
	type alias BifrostResponsesStreamResponse
	// Anthropic/Bedrock carry the thinking signature on a text-less delta; delta is required on the wire.
	if resp.Type == ResponsesStreamResponseTypeReasoningSummaryTextDelta && resp.Delta == nil {
		resp.Delta = new("")
	}
	encoded, err := Marshal(alias(resp))
	if err != nil {
		return nil, err
	}
	if resp.LogProbs == nil && gjson.GetBytes(encoded, "logprobs").Exists() {
		if encoded, err = sjson.DeleteBytes(encoded, "logprobs"); err != nil {
			return nil, err
		}
	}
	if resp.ShellOutputDelta != nil {
		deltaBytes, deltaErr := MarshalSorted(resp.ShellOutputDelta)
		if deltaErr != nil {
			return nil, deltaErr
		}
		return sjson.SetRawBytes(encoded, "delta", deltaBytes)
	}
	return encoded, nil
}

// UnmarshalResponsesStreamObjectDelta decodes an event whose `delta` is an object
// rather than a string — shell_call_output_content.delta's {stdout, stderr}, which
// the string Delta field cannot hold. Callers use it as a fallback after a failed
// decode, so the common path keeps the generated (faster) decoder.
func UnmarshalResponsesStreamObjectDelta(data []byte, resp *BifrostResponsesStreamResponse) error {
	delta := gjson.GetBytes(data, "delta")
	if !delta.IsObject() {
		return fmt.Errorf("stream event delta is not an object")
	}
	stripped, err := sjson.DeleteBytes(append([]byte(nil), data...), "delta")
	if err != nil {
		return err
	}
	if err := Unmarshal(stripped, resp); err != nil {
		return err
	}
	var shellDelta ResponsesShellCallOutputDelta
	if err := Unmarshal([]byte(delta.Raw), &shellDelta); err != nil {
		return err
	}
	resp.ShellOutputDelta = &shellDelta
	return nil
}

func (resp *BifrostResponsesStreamResponse) WithDefaults() *BifrostResponsesStreamResponse {
	if resp == nil {
		return nil
	}

	// Filter out non-OpenAI response types
	if resp.Type == ResponsesStreamResponseTypePing || resp.Type == ResponsesStreamResponseTypeProviderRawEvent || resp.Type == ResponsesStreamResponseTypeSafeguardsUpdate || resp.Type == ResponsesStreamResponseTypeInteractionEvent {
		return nil
	}

	result := &BifrostResponsesStreamResponse{
		Type:           resp.Type,
		SequenceNumber: resp.SequenceNumber,
		EventID:        resp.EventID,
	}

	// Copy nested response (applies defaults)
	result.Response = resp.Response.WithDefaults()
	// OpenAI Responses API requires usage=null on response.created; final usage is on response.completed only
	if resp.Type == ResponsesStreamResponseTypeCreated && result.Response != nil {
		result.Response.Usage = nil
	}

	// Copy all streaming-specific fields
	result.OutputIndex = resp.OutputIndex
	result.Item = resp.Item
	// Strip the Anthropic-only code-execution carry from the streamed item, matching
	// the non-streaming Output path: it must not leak onto the code_interpreter_call
	// items of output_item.added / output_item.done on provider-format converters
	// (e.g. openai/v1/responses). Done on a copy so the source item is not mutated
	// (the raw Bifrost superset stream keeps the carry).
	if result.Item != nil && result.Item.ResponsesToolMessage != nil &&
		result.Item.ResponsesToolMessage.ResponsesCodeExecutionCall != nil {
		itemCopy := *result.Item
		tmCopy := *result.Item.ResponsesToolMessage
		tmCopy.ResponsesCodeExecutionCall = nil
		itemCopy.ResponsesToolMessage = &tmCopy
		result.Item = &itemCopy
	}
	result.SummaryIndex = resp.SummaryIndex
	result.ContentIndex = resp.ContentIndex
	result.ItemID = resp.ItemID
	result.Part = resp.Part
	result.Delta = resp.Delta
	result.Signature = resp.Signature
	result.Obfuscation = resp.Obfuscation
	result.Text = resp.Text
	result.Refusal = resp.Refusal
	result.Arguments = resp.Arguments
	result.Input = resp.Input
	result.Command = resp.Command
	result.CommandIndex = resp.CommandIndex
	result.Diff = resp.Diff
	result.Output = resp.Output
	result.ShellOutputDelta = resp.ShellOutputDelta
	result.PartialImageB64 = resp.PartialImageB64
	result.PartialImageIndex = resp.PartialImageIndex
	result.Annotation = resp.Annotation
	result.AnnotationIndex = resp.AnnotationIndex
	result.Error = resp.Error
	result.Code = resp.Code
	result.Message = resp.Message
	result.Param = resp.Param
	result.LogProbs = resp.LogProbs
	result.ExtraFields = resp.ExtraFields

	// Apply event-specific defaults
	switch resp.Type {
	case ResponsesStreamResponseTypeOutputItemAdded:
		// Default item status to "in_progress"
		if result.Item != nil && result.Item.Status == nil {
			result.Item.Status = Ptr("in_progress")
		}

	case ResponsesStreamResponseTypeOutputTextDelta, ResponsesStreamResponseTypeOutputTextDone:
		// Ensure logprobs array exists
		if result.LogProbs == nil {
			result.LogProbs = []ResponsesOutputMessageContentTextLogProb{}
		}

	case ResponsesStreamResponseTypeContentPartAdded, ResponsesStreamResponseTypeContentPartDone:
		// Ensure part has proper structure
		if result.Part == nil {
			result.Part = &ResponsesMessageContentBlock{
				Type: ResponsesOutputMessageContentTypeText,
				Text: Ptr(""),
				ResponsesOutputMessageContentText: &ResponsesOutputMessageContentText{
					LogProbs:    []ResponsesOutputMessageContentTextLogProb{},
					Annotations: []ResponsesOutputMessageContentTextAnnotation{},
				},
			}
		} else if result.Part.ResponsesOutputMessageContentText == nil {
			result.Part.ResponsesOutputMessageContentText = &ResponsesOutputMessageContentText{
				LogProbs:    []ResponsesOutputMessageContentTextLogProb{},
				Annotations: []ResponsesOutputMessageContentTextAnnotation{},
			}
		} else {
			// Ensure nested arrays exist
			if result.Part.ResponsesOutputMessageContentText.LogProbs == nil {
				result.Part.ResponsesOutputMessageContentText.LogProbs = []ResponsesOutputMessageContentTextLogProb{}
			}
			if result.Part.ResponsesOutputMessageContentText.Annotations == nil {
				result.Part.ResponsesOutputMessageContentText.Annotations = []ResponsesOutputMessageContentTextAnnotation{}
			}
		}
	}

	return result
}
