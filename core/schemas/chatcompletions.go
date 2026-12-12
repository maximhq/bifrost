package schemas

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"time"
	"unsafe"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// BifrostChatRequest is the request struct for chat completion requests
type BifrostChatRequest struct {
	SafeguardStage int             `json:"-"` // Internal review request. Never execute tools.
	Provider       ModelProvider   `json:"provider"`
	Model          string          `json:"model"`
	Input          []ChatMessage   `json:"input,omitempty"`
	Params         *ChatParameters `json:"params,omitempty"`
	Fallbacks      []Fallback      `json:"fallbacks,omitempty"`
	RawRequestBody []byte          `json:"-"` // set bifrost-use-raw-request-body to true in ctx to use the raw request body. Bifrost will directly send this to the downstream provider.

	CustomToolNames map[string]struct{} `json:"-"` // custom tools sent as function tools, for restoring their calls
}

// GetRawRequestBody returns the raw request body
func (cr *BifrostChatRequest) GetRawRequestBody() []byte {
	return cr.RawRequestBody
}

func (cr *BifrostChatRequest) GetExtraParams() map[string]interface{} {
	if cr.Params == nil {
		return make(map[string]interface{}, 0)
	}
	return cr.Params.ExtraParams
}

// BifrostChatResponse represents the complete result from a chat completion request.
type BifrostChatResponse struct {
	ID                  string                     `json:"id"`
	Choices             []BifrostResponseChoice    `json:"choices"`
	Created             int                        `json:"created"` // The Unix timestamp (in seconds).
	Model               string                     `json:"model"`
	Object              string                     `json:"object"` // "chat.completion", "chat.completion.chunk", or Perplexity's passthrough terminal "chat.completion.done"
	ServiceTier         *BifrostServiceTier        `json:"service_tier,omitempty"`
	Speed               *string                    `json:"speed,omitempty"`         // "fast" | "standard" — speed actually served (Anthropic fast mode); drives fast-mode billing
	InferenceGeo        *string                    `json:"inference_geo,omitempty"` // "us" | "global" — inference geography served (Anthropic data residency); drives the 1.1x US multiplier
	Diagnostics         *CacheDiagnostics          `json:"diagnostics,omitempty"`   // Anthropic cache diagnostics (cache-diagnosis-2026-04-07); first prompt-cache prefix divergence point
	SystemFingerprint   string                     `json:"system_fingerprint"`
	PromptFilterResults json.RawMessage            `json:"prompt_filter_results,omitempty"` // Azure content-filter annotations for the prompt, passed through untouched
	Usage               *BifrostLLMUsage           `json:"usage"`
	ExtraFields         BifrostResponseExtraFields `json:"extra_fields"`
	ExtraParams         map[string]interface{}     `json:"-"`

	// Perplexity-specific fields
	SearchResults []SearchResult `json:"search_results,omitempty"`
	Videos        []VideoResult  `json:"videos,omitempty"`
	Citations     []string       `json:"citations,omitempty"`
}

// WithPreservedUsage retains explicitly reported zero counts on the completion
// wire without filling in missing counts or mutating the shared usage.
func (cr *BifrostChatResponse) WithPreservedUsage() any {
	if cr == nil || !cr.Usage.hasExplicitZeroTokens() {
		return cr
	}
	return &struct {
		*BifrostChatResponse
		Usage completionUsage `json:"usage"`
	}{
		BifrostChatResponse: cr,
		Usage:               cr.Usage.completionWireUsage(),
	}
}

// BackfillParams populates response fields from the request that are needed
func (cr *BifrostChatResponse) BackfillParams(request *BifrostChatRequest) {
	if cr == nil || request == nil {
		return
	}
	if cr.Model == "" {
		cr.Model = request.Model
	}
	if cr.Object == "" {
		cr.Object = "chat.completion"
	}
	if cr.Created == 0 {
		cr.Created = int(time.Now().Unix())
	}
}

// ToTextCompletionResponse converts a BifrostChatResponse to a BifrostTextCompletionResponse
func (cr *BifrostChatResponse) ToTextCompletionResponse() *BifrostTextCompletionResponse {
	if cr == nil {
		return nil
	}

	if len(cr.Choices) == 0 {
		return &BifrostTextCompletionResponse{
			ID:                cr.ID,
			Model:             cr.Model,
			Object:            "text_completion",
			SystemFingerprint: cr.SystemFingerprint,
			Usage:             cr.Usage,
			ExtraFields: BifrostResponseExtraFields{
				RequestType:             TextCompletionRequest,
				ChunkIndex:              cr.ExtraFields.ChunkIndex,
				Provider:                cr.ExtraFields.Provider,
				OriginalModelRequested:  cr.ExtraFields.OriginalModelRequested,
				ResolvedModelUsed:       cr.ExtraFields.ResolvedModelUsed,
				Latency:                 cr.ExtraFields.Latency,
				RawResponse:             cr.ExtraFields.RawResponse,
				CacheDebug:              cr.ExtraFields.CacheDebug,
				GuardrailDebug:          cr.ExtraFields.GuardrailDebug,
				ProviderResponseHeaders: cr.ExtraFields.ProviderResponseHeaders,
			},
		}
	}

	choice := cr.Choices[0]

	// Handle streaming response choice
	if choice.ChatStreamResponseChoice != nil && choice.ChatStreamResponseChoice.Delta != nil {
		return &BifrostTextCompletionResponse{
			ID:                cr.ID,
			Model:             cr.Model,
			Object:            "text_completion",
			SystemFingerprint: cr.SystemFingerprint,
			Choices: []BifrostResponseChoice{
				{
					Index: 0,
					TextCompletionResponseChoice: &TextCompletionResponseChoice{
						Text: choice.ChatStreamResponseChoice.Delta.Content,
					},
					FinishReason: choice.FinishReason,
					LogProbs:     choice.LogProbs,
				},
			},
			Usage: cr.Usage,
			ExtraFields: BifrostResponseExtraFields{
				RequestType:             TextCompletionRequest,
				ChunkIndex:              cr.ExtraFields.ChunkIndex,
				Provider:                cr.ExtraFields.Provider,
				OriginalModelRequested:  cr.ExtraFields.OriginalModelRequested,
				ResolvedModelUsed:       cr.ExtraFields.ResolvedModelUsed,
				Latency:                 cr.ExtraFields.Latency,
				RawResponse:             cr.ExtraFields.RawResponse,
				CacheDebug:              cr.ExtraFields.CacheDebug,
				GuardrailDebug:          cr.ExtraFields.GuardrailDebug,
				ProviderResponseHeaders: cr.ExtraFields.ProviderResponseHeaders,
			},
		}
	}

	// Handle non-streaming response choice
	if choice.ChatNonStreamResponseChoice != nil {
		msg := choice.ChatNonStreamResponseChoice.Message
		var textContent *string
		if msg != nil && msg.Content != nil && msg.Content.ContentStr != nil {
			textContent = msg.Content.ContentStr
		}
		return &BifrostTextCompletionResponse{
			ID:                cr.ID,
			Model:             cr.Model,
			Object:            "text_completion",
			SystemFingerprint: cr.SystemFingerprint,
			Choices: []BifrostResponseChoice{
				{
					Index: 0,
					TextCompletionResponseChoice: &TextCompletionResponseChoice{
						Text: textContent,
					},
					FinishReason: choice.FinishReason,
					LogProbs:     choice.LogProbs,
				},
			},
			Usage: cr.Usage,
			ExtraFields: BifrostResponseExtraFields{
				RequestType:             TextCompletionRequest,
				ChunkIndex:              cr.ExtraFields.ChunkIndex,
				Provider:                cr.ExtraFields.Provider,
				OriginalModelRequested:  cr.ExtraFields.OriginalModelRequested,
				ResolvedModelUsed:       cr.ExtraFields.ResolvedModelUsed,
				Latency:                 cr.ExtraFields.Latency,
				RawResponse:             cr.ExtraFields.RawResponse,
				CacheDebug:              cr.ExtraFields.CacheDebug,
				GuardrailDebug:          cr.ExtraFields.GuardrailDebug,
				ProviderResponseHeaders: cr.ExtraFields.ProviderResponseHeaders,
			},
		}
	}

	// Fallback case - return basic response structure
	return &BifrostTextCompletionResponse{
		ID:                cr.ID,
		Model:             cr.Model,
		Object:            "text_completion",
		SystemFingerprint: cr.SystemFingerprint,
		Usage:             cr.Usage,
		ExtraFields: BifrostResponseExtraFields{
			RequestType:             TextCompletionRequest,
			ChunkIndex:              cr.ExtraFields.ChunkIndex,
			Provider:                cr.ExtraFields.Provider,
			OriginalModelRequested:  cr.ExtraFields.OriginalModelRequested,
			ResolvedModelUsed:       cr.ExtraFields.ResolvedModelUsed,
			Latency:                 cr.ExtraFields.Latency,
			RawResponse:             cr.ExtraFields.RawResponse,
			CacheDebug:              cr.ExtraFields.CacheDebug,
			GuardrailDebug:          cr.ExtraFields.GuardrailDebug,
			ProviderResponseHeaders: cr.ExtraFields.ProviderResponseHeaders,
		},
	}
}

// ChatParameters represents the parameters for a chat completion.
type ChatParameters struct {
	Audio                *ChatAudioParameters  `json:"audio,omitempty"`                 // Audio parameters
	FrequencyPenalty     *float64              `json:"frequency_penalty,omitempty"`     // Penalizes frequent tokens
	LogitBias            *map[string]float64   `json:"logit_bias,omitempty"`            // Bias for logit values
	LogProbs             *bool                 `json:"logprobs,omitempty"`              // Number of logprobs to return
	MaxCompletionTokens  *int                  `json:"max_completion_tokens,omitempty"` // Maximum number of tokens to generate
	Metadata             *map[string]any       `json:"metadata,omitempty"`              // Metadata to be returned with the response
	Modalities           []string              `json:"modalities,omitempty"`            // Modalities to be returned with the response
	N                    *int                  `json:"n,omitempty"`                     // Number of chat completions to generate when supported
	ParallelToolCalls    *bool                 `json:"parallel_tool_calls,omitempty"`
	Prediction           *ChatPrediction       `json:"prediction,omitempty"`             // Predicted output content (OpenAI only)
	PresencePenalty      *float64              `json:"presence_penalty,omitempty"`       // Penalizes repeated tokens
	PromptCacheKey       *string               `json:"prompt_cache_key,omitempty"`       // Prompt cache key
	PromptCacheRetention *string               `json:"prompt_cache_retention,omitempty"` // Prompt cache retention ("in_memory" or "24h")
	PromptCacheOptions   *PromptCacheOptions   `json:"prompt_cache_options,omitempty"`   // Request-wide prompt cache options (OpenAI gpt-5.6+)
	Reasoning            *ChatReasoning        `json:"reasoning,omitempty"`              // Reasoning parameters
	ResponseFormat       *interface{}          `json:"response_format,omitempty"`        // Format for the response
	SafetyIdentifier     *string               `json:"safety_identifier,omitempty"`      // Safety identifier
	Seed                 *int                  `json:"seed,omitempty"`
	ServiceTier          *BifrostServiceTier   `json:"service_tier,omitempty"`
	StreamOptions        *ChatStreamOptions    `json:"stream_options,omitempty"`
	Stop                 []string              `json:"stop,omitempty"`
	Store                *bool                 `json:"store,omitempty"`
	Temperature          *float64              `json:"temperature,omitempty"`
	TopLogProbs          *int                  `json:"top_logprobs,omitempty"`
	TopP                 *float64              `json:"top_p,omitempty"`              // Controls diversity via nucleus sampling
	ToolChoice           *ChatToolChoice       `json:"tool_choice,omitempty"`        // Whether to call a tool
	Tools                []ChatTool            `json:"tools,omitempty"`              // Tools to use
	User                 *string               `json:"user,omitempty"`               // User identifier for tracking
	Verbosity            *string               `json:"verbosity,omitempty"`          // "low" | "medium" | "high"
	WebSearchOptions     *ChatWebSearchOptions `json:"web_search_options,omitempty"` // Web search options (OpenAI; mapped to Google Search grounding on Gemini)

	// Anthropic-native knobs promoted to the neutral layer. These pass through
	// typed to Anthropic-family providers (honored/stripped per ProviderFeatures
	// in core/providers/anthropic/types.go). Non-Anthropic providers (OpenAI
	// etc.) silently ignore them.
	TopK              *int            `json:"top_k,omitempty"`              // Anthropic top_k sampling
	Speed             *string         `json:"speed,omitempty"`              // "fast" (Anthropic fast-mode-2026-02-01 beta, Opus 4.6 and 4.7+)
	InferenceGeo      *string         `json:"inference_geo,omitempty"`      // Anthropic inference_geo (Claude API only)
	MCPServers        []ChatMCPServer `json:"mcp_servers,omitempty"`        // Anthropic MCP connector (mcp-client-2025-11-20)
	Container         *ChatContainer  `json:"container,omitempty"`          // Anthropic container (string id, or object with skills[] — beta skills-2025-10-02)
	CacheControl      *CacheControl   `json:"cache_control,omitempty"`      // Top-level request cache control (Anthropic family)
	TaskBudget        *ChatTaskBudget `json:"task_budget,omitempty"`        // Anthropic output_config.task_budget (task-budgets-2026-03-13 beta)
	ContextManagement json.RawMessage `json:"context_management,omitempty"` // Anthropic context_management — complex union, passed as raw JSON to the provider layer

	// Opts into running built-in server-side tools (e.g. Google Search) in the same
	// turn as function declarations. Required by Gemini 3+, which otherwise rejects
	// the combination; providers without the concept ignore it.
	IncludeServerSideToolInvocations *bool `json:"include_server_side_tool_invocations,omitempty"`

	// Dynamic parameters that can be provider-specific, they are directly
	// added to the request as is.
	ExtraParams map[string]interface{} `json:"-"`
}

// UnmarshalJSON implements custom JSON unmarshalling for ChatParameters.
func (cp *ChatParameters) UnmarshalJSON(data []byte) error {
	// Alias to avoid recursion
	type Alias ChatParameters

	// Aux struct adds flat reasoning_* shorthands for decoding
	var aux struct {
		*Alias
		ReasoningEffort    *string `json:"reasoning_effort"` // only for input
		ReasoningMaxTokens *int    `json:"reasoning_max_tokens"`
		ReasoningDisplay   *string `json:"reasoning_display"`
	}

	aux.Alias = (*Alias)(cp)

	// Single unmarshal
	if err := Unmarshal(data, &aux); err != nil {
		return err
	}

	// Now aux.Reasoning (from Alias) and aux.ReasoningEffort are filled

	// Clients that mirror the same reasoning directive in both spellings (the
	// flat reasoning_* shorthand and the equivalent reasoning object field)
	// are accepted as long as the two agree; the value canonicalizes to the
	// object form in the merge below. Only contradictory values stay an error,
	// which keeps the union invariant's protective intent: a request that asks
	// for two different efforts is still rejected instead of silently picking
	// a winner. Clients known to send both spellings include ai-sdk-based
	// agents that emit every vendor dialect at once.
	if aux.ReasoningEffort != nil && aux.Reasoning != nil && aux.Reasoning.Effort != nil &&
		*aux.ReasoningEffort != *aux.Reasoning.Effort {
		return fmt.Errorf("reasoning_effort (%q) conflicts with reasoning.effort (%q)", *aux.ReasoningEffort, *aux.Reasoning.Effort)
	}
	if aux.ReasoningMaxTokens != nil && aux.Reasoning != nil && aux.Reasoning.MaxTokens != nil &&
		*aux.ReasoningMaxTokens != *aux.Reasoning.MaxTokens {
		return fmt.Errorf("reasoning_max_tokens (%d) conflicts with reasoning.max_tokens (%d)", *aux.ReasoningMaxTokens, *aux.Reasoning.MaxTokens)
	}
	if aux.ReasoningDisplay != nil && aux.Reasoning != nil && aux.Reasoning.Display != nil &&
		*aux.ReasoningDisplay != *aux.Reasoning.Display {
		return fmt.Errorf("reasoning_display (%q) conflicts with reasoning.display (%q)", *aux.ReasoningDisplay, *aux.Reasoning.Display)
	}

	if aux.ReasoningEffort != nil || aux.ReasoningMaxTokens != nil || aux.ReasoningDisplay != nil {
		if cp.Reasoning == nil {
			cp.Reasoning = &ChatReasoning{}
		}
		// Merge top-level fields into the reasoning object
		if aux.ReasoningEffort != nil {
			cp.Reasoning.Effort = aux.ReasoningEffort
		}
		if aux.ReasoningMaxTokens != nil {
			cp.Reasoning.MaxTokens = aux.ReasoningMaxTokens
		}
		if aux.ReasoningDisplay != nil {
			cp.Reasoning.Display = aux.ReasoningDisplay
		}
	}
	// response_format carries a user-authored JSON Schema, and Bifrost is not
	// entitled to rewrite it. Decoding it into interface{} (what the alias does)
	// yields a map[string]interface{}, which loses two things the provider cares
	// about: key order, because Structured Outputs generates fields in schema key
	// order ("outputs will be produced in the same order as the ordering of keys
	// in the schema", https://developers.openai.com/api/docs/guides/structured-outputs),
	// and numeric literals, because every number becomes a float64 (so an integer
	// above 2^53 comes back corrupted and 1.0 comes back as 1).
	//
	// Keep the object form as raw bytes instead. Providers that forward
	// response_format unchanged then emit exactly what the client sent, and the
	// few that must rewrite it read it on demand via ParseChatResponseFormat.
	// Non-object values (null, or a provider quirk) keep whatever the alias produced.
	if rf := gjson.GetBytes(data, "response_format"); rf.IsObject() {
		var value interface{} = json.RawMessage(rf.Raw)
		cp.ResponseFormat = &value
	}

	// ExtraParams etc. are already handled by the alias
	return nil
}

// ChatAudioParameters represents the parameters for a chat audio completion. (Only supported by OpenAI Models that support audio input)
type ChatAudioParameters struct {
	Format string `json:"format,omitempty"` // Format for the audio completion
	Voice  string `json:"voice,omitempty"`  // Voice to use for the audio completion
}

// Not in OpenAI's spec, but needed to support extra parameters for reasoning.
type ChatReasoning struct {
	Enabled   *bool   `json:"enabled,omitempty"`    // Explicitly enable or disable reasoning (required by OpenRouter to disable reasoning for some models)
	Effort    *string `json:"effort,omitempty"`     // "none" |  "minimal" | "low" | "medium" | "high" (any value other than "none" will enable reasoning)
	MaxTokens *int    `json:"max_tokens,omitempty"` // Maximum number of tokens to generate for the reasoning output (required for anthropic)
	Display   *string `json:"display,omitempty"`    // Anthropic thinking.display: "summarized" | "omitted" (requires model support for adaptive thinking)
	Type      *string `json:"type,omitempty"`       // Anthropic thinking.type: "between_tools" (no up-front thinking); independent of effort
	Mode      *string `json:"mode,omitempty"`       // OpenAI reasoning.mode: "standard" | "pro" (Responses API only; routes OpenAI/Azure chat through Responses)
	Summary   *string `json:"summary,omitempty"`    // OpenAI reasoning.summary: "auto" | "concise" | "detailed" (sent when chat is served by the Responses API)

	BlockBinding *ReasoningBlockBinding `json:"block_binding,omitempty"` // Anthropic thinking.block_binding; sent only to hosts that take it
}

// ChatPrediction represents predicted output content for the model to reference (OpenAI only).
// Providing prediction content can significantly reduce latency for certain models.
type ChatPrediction struct {
	Type    string      `json:"type"`    // Always "content"
	Content interface{} `json:"content"` // String or array of content parts
}

// ChatWebSearchOptions represents web search options for chat completions.
type ChatWebSearchOptions struct {
	SearchContextSize *string                           `json:"search_context_size,omitempty"` // "low" | "medium" | "high"
	UserLocation      *ChatWebSearchOptionsUserLocation `json:"user_location,omitempty"`
	Filters           *ChatWebSearchOptionsFilters      `json:"filters,omitempty"` // Bifrost extension; stripped on the OpenAI wire
}

// ChatWebSearchOptionsFilters represents search filters; mirrors ResponsesToolWebSearchFilters.
type ChatWebSearchOptionsFilters struct {
	AllowedDomains []string `json:"allowed_domains,omitempty"`
	BlockedDomains []string `json:"blocked_domains,omitempty"`

	// Gemini only
	// Filter search results to a specific time range.
	// If users set a start time, they must set an end time (and vice versa).
	TimeRangeFilter *Interval `json:"time_range_filter,omitempty"`
}

// ChatWebSearchOptionsUserLocation represents user location for web search.
type ChatWebSearchOptionsUserLocation struct {
	Type        string                                       `json:"type"` // "approximate"
	Approximate *ChatWebSearchOptionsUserLocationApproximate `json:"approximate,omitempty"`
}

// ChatWebSearchOptionsUserLocationApproximate represents approximate user location details.
type ChatWebSearchOptionsUserLocationApproximate struct {
	City     *string `json:"city,omitempty"`
	Country  *string `json:"country,omitempty"`  // Two-letter ISO country code (e.g., "US")
	Region   *string `json:"region,omitempty"`   // e.g., "California"
	Timezone *string `json:"timezone,omitempty"` // IANA timezone (e.g., "America/Los_Angeles")
}

// ChatStreamOptions represents the stream options for a chat completion.
type ChatStreamOptions struct {
	IncludeObfuscation *bool `json:"include_obfuscation,omitempty"`
	IncludeUsage       *bool `json:"include_usage,omitempty"` // Bifrost marks this as true by default
}

// ChatToolType represents the type of tool.
type ChatToolType string

// ChatToolType values
const (
	ChatToolTypeFunction ChatToolType = "function"
	ChatToolTypeCustom   ChatToolType = "custom"
)

type MCPToolAnnotations struct {
	Title           string `json:"title,omitempty"`           // Human-readable title for the tool
	ReadOnlyHint    *bool  `json:"readOnlyHint,omitempty"`    // If true, the tool does not modify its environment
	DestructiveHint *bool  `json:"destructiveHint,omitempty"` // If true, the tool may perform destructive updates
	IdempotentHint  *bool  `json:"idempotentHint,omitempty"`  // If true, repeated calls with same args have no additional effect
	OpenWorldHint   *bool  `json:"openWorldHint,omitempty"`   // If true, the tool interacts with external entities
}

// ChatTool represents a tool definition.
//
// Three shapes coexist under this type:
//  1. OpenAI function tool:   Type="function", Function non-nil.
//  2. Custom tool:            Type="custom",   Custom non-nil.
//  3. Anthropic server tool:  Type=server-tool version string (e.g.
//     "web_search_20260209", "computer_20251124", "mcp_toolset"), Function/Custom
//     nil, Name populated at top level, and the variant-specific fields
//     (MaxUses, DisplayWidthPx, etc.) populated inline.
//
// JSON shape for (3) matches Anthropic's native tool format directly
// (e.g. {"type":"web_search_20260209","name":"web_search","max_uses":5}).
//
// Custom MarshalJSON/UnmarshalJSON enforce the union invariant:
//   - On marshal, fields that don't match Type are cleared on a copy so the
//     wire format always carries exactly one variant. Mixed caller state
//     (e.g. Type="web_search_20260209" with Function also set) gets
//     canonicalized instead of being forwarded ambiguously to providers.
//   - On unmarshal, tolerantly accept whatever JSON shape comes in, then
//     normalize the decoded struct so downstream code sees a canonical shape.
type ChatTool struct {
	Type         ChatToolType        `json:"type"`
	Function     *ChatToolFunction   `json:"function,omitempty"`      // Function definition (shape 1)
	Custom       *ChatToolCustom     `json:"custom,omitempty"`        // Custom tool definition (shape 2)
	CacheControl *CacheControl       `json:"cache_control,omitempty"` // Cache control for the tool
	Annotations  *MCPToolAnnotations `json:"-"`                       // MCP tool annotations (Bifrost-internal, never forwarded to providers)
	MCP          *MCPToolMetadata    `json:"-"`                       // MCP title, icons and output schema (Bifrost-internal)

	// Anthropic-native tool flags promoted to the neutral layer. All optional;
	// ignored by providers that don't support them. Gating per ProviderFeatures
	// in core/providers/anthropic/types.go.
	DeferLoading        *bool                  `json:"defer_loading,omitempty"`         // Anthropic advanced-tool-use: defer loading of tool definition
	AllowedCallers      []string               `json:"allowed_callers,omitempty"`       // Which callers can invoke this tool; see ResponsesToolCaller* for the two vendor vocabularies
	InputExamples       []ChatToolInputExample `json:"input_examples,omitempty"`        // Anthropic tool-examples-2025-10-29: example inputs for the tool
	EagerInputStreaming *bool                  `json:"eager_input_streaming,omitempty"` // Anthropic fine-grained-tool-streaming-2025-05-14: stream input_json_delta before full args are determined (custom tools only)

	// Anthropic server-tool fields (shape 3). All optional; only populated when
	// Type is a server-tool version string. Function tools carry their name
	// inside Function.Name — use omitempty here so Name doesn't double-emit.
	Name string `json:"name,omitempty"`

	// web_search_* and web_fetch_*:
	MaxUses        *int                  `json:"max_uses,omitempty"`
	AllowedDomains []string              `json:"allowed_domains,omitempty"`
	BlockedDomains []string              `json:"blocked_domains,omitempty"`
	UserLocation   *ChatToolUserLocation `json:"user_location,omitempty"`

	// web_fetch_* only:
	MaxContentTokens *int                     `json:"max_content_tokens,omitempty"`
	Citations        *ChatToolCitationsConfig `json:"citations,omitempty"`
	UseCache         *bool                    `json:"use_cache,omitempty"` // web_fetch_20260309+ only

	// computer_*:
	DisplayWidthPx  *int  `json:"display_width_px,omitempty"`
	DisplayHeightPx *int  `json:"display_height_px,omitempty"`
	DisplayNumber   *int  `json:"display_number,omitempty"`
	EnableZoom      *bool `json:"enable_zoom,omitempty"` // computer_20251124 only

	// text_editor_20250728+:
	MaxCharacters *int `json:"max_characters,omitempty"`

	// mcp_toolset:
	MCPServerName string                           `json:"mcp_server_name,omitempty"`
	DefaultConfig *ChatMCPToolsetConfig            `json:"default_config,omitempty"`
	Configs       map[string]*ChatMCPToolsetConfig `json:"configs,omitempty"`

	// serialized caches this tool's MarshalJSON output. Set only for immutable,
	// shared tools (MCP catalog entries precomputed once per refresh via
	// EnsureSerialized) so logging/marshal reuse the bytes instead of re-running
	// the full tool marshal per request. nil for client-supplied tools, which
	// marshal normally. Unexported so it never appears in JSON.
	serialized []byte
}

// normalizeShape clears fields that don't belong to the ChatTool's active
// variant, encoding the three-way union invariant:
//
//  1. Type="function": keep Function; nil Custom, server-tool Name, and
//     variant metadata (function tools carry their name inside Function.Name).
//  2. Type="custom":   keep Custom and top-level Name; nil Function and
//     server-tool variant metadata.
//  3. Any other Type:  server-tool variant — keep Name and variant fields;
//     nil Function and Custom.
//
// Called by both Marshal (strict wire format) and Unmarshal (canonicalize
// after tolerant decode of potentially mixed input).
func (t *ChatTool) normalizeShape() {
	switch t.Type {
	case ChatToolTypeFunction:
		t.Custom = nil
		t.Name = ""
		t.clearServerToolVariantFields()
	case ChatToolTypeCustom:
		t.Function = nil
		t.clearServerToolVariantFields()
	default:
		t.Function = nil
		t.Custom = nil
	}
}

func (t *ChatTool) clearServerToolVariantFields() {
	t.MaxUses = nil
	t.AllowedDomains = nil
	t.BlockedDomains = nil
	t.UserLocation = nil
	t.MaxContentTokens = nil
	t.Citations = nil
	t.UseCache = nil
	t.DisplayWidthPx = nil
	t.DisplayHeightPx = nil
	t.DisplayNumber = nil
	t.EnableZoom = nil
	t.MaxCharacters = nil
	t.MCPServerName = ""
	t.DefaultConfig = nil
	t.Configs = nil
}

// MarshalJSON enforces the ChatTool union invariant: exactly one variant's
// fields are emitted on the wire, matching Type. A mix-state tool
// (e.g. Type="web_search_20260209" with Function also populated) would
// otherwise serialize both, and downstream provider converters — which
// dispatch on the top-level Type/Name shape — could misinterpret or
// silently forward the stray fields.
func (t ChatTool) MarshalJSON() ([]byte, error) {
	if len(t.serialized) > 0 {
		return t.serialized, nil
	}
	normalized := t
	normalized.normalizeShape()
	type Alias ChatTool
	return MarshalSorted((*Alias)(&normalized))
}

// EnsureSerialized precomputes and caches this tool's MarshalJSON output so later
// marshals (logging especially) reuse the bytes. Call ONLY on immutable, shared
// tools (e.g. MCP catalog entries at refresh time) — a later mutation would leave
// the cache stale. Idempotent; a no-op once cached.
func (t *ChatTool) EnsureSerialized() error {
	if len(t.serialized) > 0 {
		return nil
	}
	b, err := t.MarshalJSON()
	if err != nil {
		return err
	}
	t.serialized = b
	return nil
}

// InvalidateSerialized drops the cached MarshalJSON bytes so the next
// EnsureSerialized (or MarshalJSON) recomputes them. Call after mutating any
// field that changes the wire output (e.g. Function.Name); otherwise the stale
// cache keeps emitting the old bytes.
func (t *ChatTool) InvalidateSerialized() {
	t.serialized = nil
}

// UnmarshalJSON tolerantly decodes whatever JSON shape arrives, then
// canonicalizes the struct via normalizeShape so downstream code sees a
// single-variant result even if the input mixed multiple variants.
// Resets the receiver before decoding so omitted optional fields from a
// prior payload don't survive the new decode; mirrors ChatContainer.UnmarshalJSON.
func (t *ChatTool) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*t = ChatTool{}
		return nil
	}

	type Alias ChatTool
	var temp Alias
	if err := Unmarshal(data, &temp); err != nil {
		return err
	}
	*t = ChatTool(temp)
	t.normalizeShape()
	return nil
}

// ChatToolUserLocation is the neutral user_location for web_search tools.
type ChatToolUserLocation struct {
	Type     *string `json:"type,omitempty"` // "approximate"
	City     *string `json:"city,omitempty"`
	Region   *string `json:"region,omitempty"`
	Country  *string `json:"country,omitempty"`
	Timezone *string `json:"timezone,omitempty"`
}

// ChatToolCitationsConfig is the request-side citations config on web_fetch
// ({"enabled": true/false}). Distinct from response-side text citations.
type ChatToolCitationsConfig struct {
	Enabled *bool `json:"enabled,omitempty"`
}

// ChatMCPToolsetConfig configures an MCP toolset entry (mcp_toolset tool).
type ChatMCPToolsetConfig struct {
	Enabled      *bool `json:"enabled,omitempty"`
	DeferLoading *bool `json:"defer_loading,omitempty"`
}

// ChatToolFunction represents a function definition.
type ChatToolFunction struct {
	Name        string                  `json:"name"`                  // Name of the function
	Description *string                 `json:"description,omitempty"` // Description of the parameters
	Parameters  *ToolFunctionParameters `json:"parameters,omitempty"`  // A JSON schema object describing the parameters
	Strict      *bool                   `json:"strict,omitempty"`      // Whether to enforce strict parameter validation
}

// ToolFunctionParameters represents the parameters for a function definition.
// It supports JSON Schema fields used by various providers (OpenAI, Anthropic, Gemini, etc.).
// Field order follows JSON Schema / OpenAI conventions for consistent serialization.
//
// IMPORTANT: When marshalling to JSON, key order is preserved from the original input
// (captured during UnmarshalJSON). When constructing programmatically, the default
// struct field declaration order is used. This is critical because LLMs are
// sensitive to JSON key ordering in tool schemas.
type ToolFunctionParameters struct {
	Type                 string                      `json:"type"`                           // Type of the parameters
	Description          *string                     `json:"description,omitempty"`          // Description of the parameters
	Properties           *OrderedMap                 `json:"properties"`                     // Parameter properties - always include even if empty (required by JSON Schema and some providers like OpenAI)
	Required             []string                    `json:"required,omitzero"`              // Required parameter names; nil is omitted, [] is kept for strict zero-argument tools
	AdditionalProperties *AdditionalPropertiesStruct `json:"additionalProperties,omitempty"` // Whether to allow additional properties
	Enum                 []string                    `json:"enum,omitempty"`                 // Enum values for the parameters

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
	Title    *string     `json:"title,omitempty"`    // Schema title
	Default  interface{} `json:"default,omitempty"`  // Default value
	Nullable *bool       `json:"nullable,omitempty"` // Nullable indicator (OpenAPI 3.0 style)

	// keyOrder preserves the JSON key order from the original input so that
	// MarshalJSON can emit keys in the same order the client sent them.
	keyOrder JSONKeyOrder         `json:"-"`
	extra    *toolParametersExtra `json:"-"` // what the client's JSON carried beyond the typed fields; nil for most schemas
}

// toolParametersExtra holds the state of ToolFunctionParameters that only some
// schemas have. It sits behind one pointer, so the struct, which is copied for
// every tool of every request, stays in the same allocation size class as it
// would without raw parameter support. A value is never changed once set, so
// copies of the parameters share it.
type toolParametersExtra struct {
	explicitEmptyObject bool            // the client supplied {} as the schema
	rawJSON             json.RawMessage // a validated raw schema, forwarded without materializing the typed fields
	unmodeledMembers    []byte          // root members of a materialized raw schema that have no typed field, as a JSON member list
}

// explicitEmptyToolParameters marks a decoded {} schema without an allocation.
var explicitEmptyToolParameters = &toolParametersExtra{explicitEmptyObject: true}

// rawSchema returns the raw schema bytes, or nil for parameters without one.
func (t *ToolFunctionParameters) rawSchema() json.RawMessage {
	if t == nil || t.extra == nil {
		return nil
	}
	return t.extra.rawJSON
}

// unmodeled returns the root members kept from a materialized raw schema.
func (t *ToolFunctionParameters) unmodeled() []byte {
	if t == nil || t.extra == nil {
		return nil
	}
	return t.extra.unmodeledMembers
}

// explicitEmpty reports whether the client supplied {} as the schema.
func (t *ToolFunctionParameters) explicitEmpty() bool {
	return t != nil && t.extra != nil && t.extra.explicitEmptyObject
}

// toolFunctionParametersKeys holds the JSON names of the root members that
// ToolFunctionParameters models with a typed field.
var toolFunctionParametersKeys = func() map[string]struct{} {
	typ := reflect.TypeFor[ToolFunctionParameters]()
	keys := make(map[string]struct{}, typ.NumField())
	for i := range typ.NumField() {
		name, _, _ := strings.Cut(typ.Field(i).Tag.Get("json"), ",")
		if name != "" && name != "-" {
			keys[name] = struct{}{}
		}
	}
	return keys
}()

// NewRawToolFunctionParameters creates tool parameters backed by validated raw
// JSON. Providers that serialize ToolFunctionParameters can forward the schema
// without first decoding it into OrderedMaps and other intermediate values.
// The JSON document must be an object; an empty object is retained as the
// provider-neutral representation of a parameterless tool.
// Provider-specific JSON Schema restrictions remain the provider's responsibility.
func NewRawToolFunctionParameters(data []byte) (*ToolFunctionParameters, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || !json.Valid(trimmed) || trimmed[0] != '{' {
		return nil, fmt.Errorf("invalid tool function parameters JSON")
	}

	return &ToolFunctionParameters{
		extra: &toolParametersExtra{rawJSON: append(json.RawMessage(nil), trimmed...)},
	}, nil
}

// HasRawJSON reports whether the parameters use the raw passthrough form.
func (t *ToolFunctionParameters) HasRawJSON() bool {
	return len(t.rawSchema()) > 0
}

// RawJSON returns the raw schema that MarshalJSON forwards unchanged, or nil when
// the typed fields describe the schema, which includes raw parameters the caller
// has filled in since. The bytes are shared with the parameters; callers must not
// modify them.
func (t *ToolFunctionParameters) RawJSON() []byte {
	if len(t.rawSchema()) == 0 || t.hasDefinedSchemaFields() {
		return nil
	}
	return t.rawSchema()
}

// IsExplicitEmptyObject reports whether the parameters were explicitly supplied
// as an empty JSON object. It inspects raw parameters without decoding them.
// A {} that the caller filled in afterwards is not empty: MarshalJSON emits the
// typed fields, so this check follows them too.
func (t *ToolFunctionParameters) IsExplicitEmptyObject() bool {
	if t == nil || t.hasDefinedSchemaFields() {
		return false
	}
	if len(t.rawSchema()) == 0 {
		return t.explicitEmpty()
	}

	trimmed := bytes.TrimSpace(t.rawSchema())
	return len(trimmed) >= 2 &&
		trimmed[0] == '{' &&
		trimmed[len(trimmed)-1] == '}' &&
		len(bytes.TrimSpace(trimmed[1:len(trimmed)-1])) == 0
}

// HasRootComposition reports whether the schema has oneOf, anyOf or allOf at
// its root. As in MarshalJSON, typed fields win once they are set; otherwise raw
// parameters are checked with top-level lookups, without decoding them.
func (t *ToolFunctionParameters) HasRootComposition() bool {
	if t == nil {
		return false
	}
	if len(t.OneOf) > 0 || len(t.AnyOf) > 0 || len(t.AllOf) > 0 {
		return true
	}
	raw := t.RawJSON()
	if raw == nil {
		return false
	}
	return gjson.GetBytes(raw, "oneOf").Exists() ||
		gjson.GetBytes(raw, "anyOf").Exists() ||
		gjson.GetBytes(raw, "allOf").Exists()
}

// HasRootProperties reports whether the schema declares at least one root
// property. Providers that send a root composition as declared when it sits
// beside real root properties use it. As in MarshalJSON, typed fields win once
// they are set; otherwise raw parameters are checked without decoding them.
func (t *ToolFunctionParameters) HasRootProperties() bool {
	if t == nil {
		return false
	}
	if t.Properties.Len() > 0 {
		return true
	}
	raw := t.RawJSON()
	if raw == nil {
		return false
	}
	properties := gjson.GetBytes(raw, "properties")
	if !properties.IsObject() {
		return false
	}
	found := false
	properties.ForEach(func(_, _ gjson.Result) bool {
		found = true
		return false
	})
	return found
}

// Materialize returns parameters whose typed fields describe the schema. Raw
// parameters are decoded into a new value; any other value is returned as is.
// Root members the typed fields cannot hold (minProperties, $schema, vendor keys,
// an enum that is not a list of strings, a list of types) are kept as raw JSON and
// written back by MarshalJSON, so a rewrite of the typed fields does not drop them. Decoding gives
// up the raw passthrough, so callers use it only for a schema they must rewrite.
func (t *ToolFunctionParameters) Materialize() (*ToolFunctionParameters, error) {
	raw := t.RawJSON()
	if raw == nil {
		return t, nil
	}
	decode, unmodeled := splitRawRootMembers(raw)
	var typed ToolFunctionParameters
	if err := Unmarshal(decode, &typed); err != nil {
		return nil, err
	}
	if len(unmodeled) > 0 {
		typed.extra = &toolParametersExtra{unmodeledMembers: unmodeled}
	}
	return &typed, nil
}

// RewriteKeptMembers returns parameters whose kept root members, the ones Materialize
// keeps as written because no typed field holds them, are what rewrite makes of them.
// rewrite receives the members as a JSON object and reports whether it changed them.
// Parameters without kept members, or a rewrite that changes nothing or does not return
// an object, are returned as is. Otherwise the result is a shallow copy, so the caller's
// parameters are not changed.
func (t *ToolFunctionParameters) RewriteKeptMembers(rewrite func(object []byte) ([]byte, bool)) (*ToolFunctionParameters, bool) {
	members := t.unmodeled()
	if len(members) == 0 {
		return t, false
	}
	object := make([]byte, 0, len(members)+2)
	object = append(append(append(object, '{'), members...), '}')
	rewritten, changed := rewrite(object)
	if !changed {
		return t, false
	}
	rewritten = bytes.TrimSpace(rewritten)
	if len(rewritten) < 2 || rewritten[0] != '{' || !json.Valid(rewritten) {
		return t, false
	}
	out := *t
	extra := *t.extra
	extra.unmodeledMembers = bytes.TrimSpace(rewritten[1 : len(rewritten)-1])
	out.extra = &extra
	return &out, true
}

// splitRawRootMembers prepares a raw schema for the typed decode. It returns the
// document to decode, and the root members to keep as written as a comma-separated
// member list, or nil when there are none. Members without a typed field, and the
// modeled ones their typed field cannot hold (see rawMemberKept), are kept and left
// out of the decode. A
// boolean member of a root oneOf, anyOf or allOf, which an OrderedMap cannot hold,
// is decoded as its object form: {} for true, and {"not":{}} for false, which
// FlattenRootComposition reads as a member that never matches. The document is
// copied only when a member is left out or rewritten.
func splitRawRootMembers(object json.RawMessage) (decode, unmodeled []byte) {
	root := gjson.ParseBytes(object)
	rewrite := false
	root.ForEach(func(key, value gjson.Result) bool {
		rewrite = rawMemberKept(key.Str, value) || hasBooleanCompositionMember(key.Str, value)
		return !rewrite
	})
	var members []byte
	root.ForEach(func(key, value gjson.Result) bool {
		_, modeled := toolFunctionParametersKeys[key.Str]
		switch {
		case !modeled || rawMemberKept(key.Str, value):
			unmodeled = appendJSONMember(unmodeled, key.Raw, value.Raw)
		case rewrite && hasBooleanCompositionMember(key.Str, value):
			members = appendJSONMember(members, key.Raw, objectCompositionMembers(value))
		case rewrite:
			members = appendJSONMember(members, key.Raw, value.Raw)
		}
		return true
	})
	if !rewrite {
		return object, unmodeled
	}
	decode = make([]byte, 0, len(members)+2)
	decode = append(decode, '{')
	decode = append(decode, members...)
	return append(decode, '}'), unmodeled
}

// appendJSONMember appends key:value to a comma-separated member list.
func appendJSONMember(members []byte, key, value string) []byte {
	if len(members) > 0 {
		members = append(members, ',')
	}
	members = append(members, key...)
	members = append(members, ':')
	return append(members, value...)
}

// rawMemberKept reports whether a modeled root member is one its typed field cannot
// hold: an enum that is not a list of strings, since JSON Schema allows enum values of
// any type, or a type that is not a single string, such as ["object","null"].
func rawMemberKept(key string, value gjson.Result) bool {
	switch key {
	case "type":
		return value.Type != gjson.String
	case "enum":
		if !value.IsArray() {
			return true
		}
		kept := false
		value.ForEach(func(_, element gjson.Result) bool {
			kept = element.Type != gjson.String
			return !kept
		})
		return kept
	}
	return false
}

// hasBooleanCompositionMember reports whether a root oneOf, anyOf or allOf has a
// boolean schema as a member.
func hasBooleanCompositionMember(key string, value gjson.Result) bool {
	if (key != "oneOf" && key != "anyOf" && key != "allOf") || !value.IsArray() {
		return false
	}
	found := false
	value.ForEach(func(_, member gjson.Result) bool {
		found = member.Type == gjson.True || member.Type == gjson.False
		return !found
	})
	return found
}

// objectCompositionMembers returns a composition array with each boolean member
// replaced by its object form; object members are copied as written.
func objectCompositionMembers(value gjson.Result) string {
	var out strings.Builder
	out.WriteByte('[')
	first := true
	value.ForEach(func(_, member gjson.Result) bool {
		if !first {
			out.WriteByte(',')
		}
		first = false
		switch member.Type {
		case gjson.True:
			out.WriteString("{}")
		case gjson.False:
			out.WriteString(`{"not":{}}`)
		default:
			out.WriteString(member.Raw)
		}
		return true
	})
	out.WriteByte(']')
	return out.String()
}

// withoutJSONMember returns a comma-separated member list without the member named
// key, as a new slice; members is left as it is.
func withoutJSONMember(members []byte, key string) []byte {
	var out []byte
	gjson.Parse("{" + string(members) + "}").ForEach(func(name, value gjson.Result) bool {
		if name.Str != key {
			out = appendJSONMember(out, name.Raw, value.Raw)
		}
		return true
	})
	return out
}

// appendObjectMembers adds a comma-separated member list to the end of a
// marshaled JSON object. The typed fields never emit unmodeled keys, so no key
// appears twice.
func appendObjectMembers(object, members []byte) []byte {
	end := bytes.LastIndexByte(object, '}')
	if len(members) == 0 || end < 1 || object[0] != '{' {
		return object
	}
	out := make([]byte, 0, len(object)+len(members)+1)
	out = append(out, object[:end]...)
	if len(bytes.TrimSpace(object[1:end])) > 0 {
		out = append(out, ',')
	}
	out = append(out, members...)
	return append(out, object[end:]...)
}

// MarshalJSON serializes ToolFunctionParameters while preserving the original
// top-level key order when available. A client-supplied raw `{}` stays `{}`;
// otherwise object schemas always emit `properties` as an object, never null.
func (t ToolFunctionParameters) MarshalJSON() ([]byte, error) {
	if raw := t.RawJSON(); raw != nil {
		return raw, nil
	}
	if t.explicitEmpty() && !t.hasDefinedSchemaFields() {
		return []byte("{}"), nil
	}
	type Alias ToolFunctionParameters
	var data []byte
	var err error
	// An empty properties beside a root oneOf/anyOf/allOf constrains nothing and reads
	// as "no parameters" to some models (Gemini 3 calls the tool with {}), so omit it.
	if (len(t.OneOf) > 0 || len(t.AnyOf) > 0 || len(t.AllOf) > 0) && (t.Properties == nil || t.Properties.Len() == 0) {
		data, err = MarshalSorted(struct {
			Alias
			Properties *OrderedMap `json:"properties,omitempty"`
		}{Alias: Alias(t)})
	} else {
		if t.Properties == nil {
			// Initialize with an empty map (not nil values) so it marshals to {} instead of null
			// Required by OpenAI and JSON Schema spec
			t.Properties = &OrderedMap{values: make(map[string]interface{})}
		}
		data, err = MarshalSorted(Alias(t))
	}
	if err != nil {
		return nil, err
	}
	if members := t.unmodeled(); len(members) > 0 {
		// The only modeled keys a member list can hold are an enum or a type the typed
		// field could not; a typed value set since then replaces it.
		if len(t.Enum) > 0 {
			members = withoutJSONMember(members, "enum")
		}
		if t.Type != "" {
			members = withoutJSONMember(members, "type")
		} else if gjson.Get("{"+string(members)+"}", "type").Exists() {
			// The typed field always writes "type", so an empty one would sit beside the kept list.
			if trimmed, err := sjson.DeleteBytes(data, "type"); err == nil {
				data = trimmed
			}
		}
		data = appendObjectMembers(data, members)
	}
	return t.keyOrder.Apply(data)
}

// UnmarshalJSON implements custom JSON unmarshalling for ToolFunctionParameters.
// It handles both JSON object format (standard) and JSON string format (used by some providers like xAI).
// It captures the original key order for order-preserving re-serialization and
// records whether the client provided an explicit empty object schema.
func (t *ToolFunctionParameters) UnmarshalJSON(data []byte) error {
	// Try to unmarshal as a JSON string first (xAI sends parameters as a string)
	var jsonStr string
	if err := Unmarshal(data, &jsonStr); err == nil {
		data = []byte(jsonStr)
	}
	type Alias ToolFunctionParameters
	var temp Alias
	if err := Unmarshal(data, &temp); err != nil {
		return fmt.Errorf("failed to unmarshal ToolFunctionParameters: %w", err)
	}
	*t = ToolFunctionParameters(temp)

	// Normalize additionalProperties: null to omitted field
	if t.AdditionalProperties != nil &&
		t.AdditionalProperties.AdditionalPropertiesBool == nil &&
		t.AdditionalProperties.AdditionalPropertiesMap == nil {
		t.AdditionalProperties = nil
	}

	trimmed := bytes.TrimSpace(data)
	if len(trimmed) >= 2 && trimmed[0] == '{' && trimmed[len(trimmed)-1] == '}' {
		if inner := bytes.TrimSpace(trimmed[1 : len(trimmed)-1]); len(inner) == 0 {
			t.extra = explicitEmptyToolParameters
		}
	}
	t.keyOrder.Capture(data)
	return nil
}

// Normalized returns a shallow copy of the ToolFunctionParameters with JSON
// Schema structural keys sorted by priority (type, description, properties,
// required first, then alphabetically), while preserving the client's original
// ordering of user-defined property names inside "properties" maps. The copy
// shares primitive values with the original but has independent key slices,
// so sorting does not mutate the caller's data.
//
// User-defined property names (e.g., "chain_of_thought", "answer") are kept
// in their original order because LLMs generate structured output fields in
// schema-declared order. Reordering them alphabetically can degrade output
// quality (e.g., forcing the model to write an answer before its reasoning).
//
// The captured keyOrder is cleared so the struct field declaration order is
// used for the top-level keys. This produces deterministic JSON serialization
// regardless of the client's original structural key ordering, which is
// critical for Anthropic's prefix-based prompt caching.
func (t *ToolFunctionParameters) Normalized() *ToolFunctionParameters {
	if t == nil {
		return nil
	}
	out := *t
	out.keyOrder = JSONKeyOrder{}
	// Properties contains user-defined field names whose order is semantically
	// meaningful for LLM structured output generation. Preserve their key order
	// while sorting nested schema structural keys for caching determinism.
	out.Properties = t.Properties.preserveKeysWithPropertyAwareness()
	out.Defs = t.Defs.SortedCopyPreservingProperties()
	out.Definitions = t.Definitions.SortedCopyPreservingProperties()
	out.Items = t.Items.SortedCopyPreservingProperties()
	if len(t.AnyOf) > 0 {
		out.AnyOf = make([]OrderedMap, len(t.AnyOf))
		for i := range t.AnyOf {
			if cp := t.AnyOf[i].SortedCopyPreservingProperties(); cp != nil {
				out.AnyOf[i] = *cp
			}
		}
	}
	if len(t.OneOf) > 0 {
		out.OneOf = make([]OrderedMap, len(t.OneOf))
		for i := range t.OneOf {
			if cp := t.OneOf[i].SortedCopyPreservingProperties(); cp != nil {
				out.OneOf[i] = *cp
			}
		}
	}
	if len(t.AllOf) > 0 {
		out.AllOf = make([]OrderedMap, len(t.AllOf))
		for i := range t.AllOf {
			if cp := t.AllOf[i].SortedCopyPreservingProperties(); cp != nil {
				out.AllOf[i] = *cp
			}
		}
	}
	if t.AdditionalProperties != nil && t.AdditionalProperties.AdditionalPropertiesMap != nil {
		out.AdditionalProperties = &AdditionalPropertiesStruct{
			AdditionalPropertiesBool: t.AdditionalProperties.AdditionalPropertiesBool,
			AdditionalPropertiesMap:  t.AdditionalProperties.AdditionalPropertiesMap.SortedCopyPreservingProperties(),
		}
	}
	switch v := t.Default.(type) {
	case *OrderedMap:
		out.Default = v.SortedCopy()
	case map[string]interface{}:
		out.Default = OrderedMapFromMap(v).SortedCopy()
	case []interface{}:
		out.Default = sortedCopySlice(v)
	}
	if members := t.unmodeled(); len(members) > 0 {
		extra := *t.extra
		extra.unmodeledMembers = sortedObjectMembers(members)
		out.extra = &extra
	}
	return &out
}

// sortedObjectMembers returns a new member list in the key order Normalized gives
// the typed fields. Root members of a materialized raw schema need it, or the
// normalized bytes would follow the order the client sent them in.
func sortedObjectMembers(members []byte) []byte {
	object := gjson.Parse("{" + string(members) + "}")
	sorted := appendSortedJSON(make([]byte, 0, len(members)+2), object, false)
	return sorted[1 : len(sorted)-1]
}

// appendSortedJSON appends value with the key order SortedCopyPreservingProperties
// gives: object keys by schema priority, then alphabetically, except the property
// names of a "properties" object, which keep their order (keepKeyOrder). Scalars
// are copied as written, so nothing is decoded.
func appendSortedJSON(dst []byte, value gjson.Result, keepKeyOrder bool) []byte {
	switch {
	case value.IsArray():
		dst = append(dst, '[')
		first := true
		value.ForEach(func(_, element gjson.Result) bool {
			if !first {
				dst = append(dst, ',')
			}
			first = false
			dst = appendSortedJSON(dst, element, false)
			return true
		})
		return append(dst, ']')
	case value.IsObject():
		type member struct{ key, value gjson.Result }
		var members []member
		value.ForEach(func(key, nested gjson.Result) bool {
			members = append(members, member{key, nested})
			return true
		})
		if !keepKeyOrder {
			slices.SortStableFunc(members, func(a, b member) int { return compareSchemaKeys(a.key.Str, b.key.Str) })
		}
		dst = append(dst, '{')
		for i, m := range members {
			if i > 0 {
				dst = append(dst, ',')
			}
			dst = append(dst, m.key.Raw...)
			dst = append(dst, ':')
			dst = appendSortedJSON(dst, m.value, !keepKeyOrder && m.key.Str == "properties")
		}
		return append(dst, '}')
	}
	return append(dst, value.Raw...)
}

// compareSchemaKeys orders JSON Schema keys as SortKeys does: jsonSchemaPriority
// keys first, in that order, then the rest alphabetically.
func compareSchemaKeys(a, b string) int {
	pa, okA := jsonSchemaPriority[a]
	pb, okB := jsonSchemaPriority[b]
	switch {
	case okA && okB:
		return pa - pb
	case okA:
		return -1
	case okB:
		return 1
	}
	return strings.Compare(a, b)
}

// hasDefinedSchemaFields reports whether the schema contains any real JSON Schema
// fields, allowing MarshalJSON to distinguish an explicit raw `{}` from a
// populated object schema such as `{"type":"object","properties":{}}`.
func (t *ToolFunctionParameters) hasDefinedSchemaFields() bool {
	if t == nil {
		return false
	}
	if t.Type != "" || t.Description != nil || t.Required != nil || t.AdditionalProperties != nil || len(t.Enum) > 0 {
		return true
	}
	if t.Properties != nil || t.Defs != nil || t.Definitions != nil || t.Ref != nil {
		return true
	}
	if t.Items != nil || t.MinItems != nil || t.MaxItems != nil {
		return true
	}
	if len(t.AnyOf) > 0 || len(t.OneOf) > 0 || len(t.AllOf) > 0 {
		return true
	}
	if t.Format != nil || t.Pattern != nil || t.MinLength != nil || t.MaxLength != nil {
		return true
	}
	if t.Minimum != nil || t.Maximum != nil {
		return true
	}
	return t.Title != nil || t.Default != nil || t.Nullable != nil
}

type AdditionalPropertiesStruct struct {
	AdditionalPropertiesBool *bool
	AdditionalPropertiesMap  *OrderedMap
}

// MarshalJSON implements custom JSON marshalling for AdditionalPropertiesStruct.
// It marshals either AdditionalPropertiesBool or AdditionalPropertiesMap based on which is set.
func (a AdditionalPropertiesStruct) MarshalJSON() ([]byte, error) {
	// if both are set, return an error
	if a.AdditionalPropertiesBool != nil && a.AdditionalPropertiesMap != nil {
		return nil, fmt.Errorf("both AdditionalPropertiesBool and AdditionalPropertiesMap are set; only one should be non-nil")
	}

	// If bool is set, marshal as boolean
	if a.AdditionalPropertiesBool != nil {
		return MarshalSorted(*a.AdditionalPropertiesBool)
	}

	// If map is set, marshal as object
	if a.AdditionalPropertiesMap != nil {
		return MarshalSorted(a.AdditionalPropertiesMap)
	}

	// If both are nil, return null
	return nil, fmt.Errorf("additionalProperties cannot be null; omit the field instead")
}

// UnmarshalJSON implements custom JSON unmarshalling for AdditionalPropertiesStruct.
// It handles both boolean and object types for additionalProperties.
func (a *AdditionalPropertiesStruct) UnmarshalJSON(data []byte) error {
	if bytes.Equal(bytes.TrimSpace(data), []byte("null")) {
		a.AdditionalPropertiesBool = nil
		a.AdditionalPropertiesMap = nil
		return nil
	}

	// First, try to unmarshal as a boolean
	var boolValue bool
	if err := Unmarshal(data, &boolValue); err == nil {
		a.AdditionalPropertiesMap = nil
		a.AdditionalPropertiesBool = &boolValue
		return nil
	}

	// If that fails, try to unmarshal as a map
	var mapValue OrderedMap
	if err := Unmarshal(data, &mapValue); err == nil {
		a.AdditionalPropertiesBool = nil
		a.AdditionalPropertiesMap = &mapValue
		return nil
	}

	// If both fail, return an error
	return fmt.Errorf("additionalProperties must be either a boolean or an object")
}

type ChatToolCustom struct {
	Name        string                `json:"name,omitempty"`        // OpenAI Chat wire nests the custom tool name here
	Description *string               `json:"description,omitempty"` // Description of the custom tool
	Format      *ChatToolCustomFormat `json:"format,omitempty"`      // The input format
}

type ChatToolCustomFormat struct {
	Type    string                       `json:"type"` // always "text"
	Grammar *ChatToolCustomGrammarFormat `json:"grammar,omitempty"`
}

// ChatToolCustomGrammarFormat - A grammar defined by the user
type ChatToolCustomGrammarFormat struct {
	Definition string `json:"definition"` // The grammar definition
	Syntax     string `json:"syntax"`     // "lark" | "regex"
}

// ChatToolChoiceType  for all providers, make sure to check the provider's
// documentation to see which tool choices are supported.
type ChatToolChoiceType string

// ChatToolChoiceType values
const (
	ChatToolChoiceTypeNone     ChatToolChoiceType = "none"
	ChatToolChoiceTypeAuto     ChatToolChoiceType = "auto"
	ChatToolChoiceTypeAny      ChatToolChoiceType = "any"
	ChatToolChoiceTypeRequired ChatToolChoiceType = "required"
	// ChatToolChoiceTypeFunction means a specific tool must be called
	ChatToolChoiceTypeFunction ChatToolChoiceType = "function"
	// ChatToolChoiceTypeAllowedTools means a specific tool must be called
	ChatToolChoiceTypeAllowedTools ChatToolChoiceType = "allowed_tools"
	// ChatToolChoiceTypeCustom means a custom tool must be called
	ChatToolChoiceTypeCustom ChatToolChoiceType = "custom"
)

// ChatToolChoiceStruct represents a tool choice.
type ChatToolChoiceStruct struct {
	Type         ChatToolChoiceType          `json:"type"`                    // Type of tool choice
	Function     *ChatToolChoiceFunction     `json:"function,omitempty"`      // Function to call if type is ToolChoiceTypeFunction
	Custom       *ChatToolChoiceCustom       `json:"custom,omitempty"`        // Custom tool to call if type is ToolChoiceTypeCustom
	AllowedTools *ChatToolChoiceAllowedTools `json:"allowed_tools,omitempty"` // Allowed tools to call if type is ToolChoiceTypeAllowedTools
}

// MarshalJSON serializes ChatToolChoiceStruct to JSON, emitting only the "type"
// field and the active variant. This prevents zero-value fields from unused
// variants (e.g., "custom", "allowed_tools") from appearing in the output,
// and ensures consistent field ordering with "type" always first.
func (s ChatToolChoiceStruct) MarshalJSON() ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteByte('{')

	// Always emit "type" first
	typeBytes, err := MarshalSorted(string(s.Type))
	if err != nil {
		return nil, err
	}
	buf.WriteString(`"type":`)
	buf.Write(typeBytes)

	switch s.Type {
	case ChatToolChoiceTypeFunction:
		if s.Function != nil {
			funcBytes, err := MarshalSorted(s.Function)
			if err != nil {
				return nil, err
			}
			buf.WriteString(`,"function":`)
			buf.Write(funcBytes)
		}
	case ChatToolChoiceTypeCustom:
		if s.Custom != nil {
			customBytes, err := MarshalSorted(s.Custom)
			if err != nil {
				return nil, err
			}
			buf.WriteString(`,"custom":`)
			buf.Write(customBytes)
		}
	case ChatToolChoiceTypeAllowedTools:
		if s.AllowedTools != nil {
			allowedBytes, err := MarshalSorted(s.AllowedTools)
			if err != nil {
				return nil, err
			}
			buf.WriteString(`,"allowed_tools":`)
			buf.Write(allowedBytes)
		}
	}

	buf.WriteByte('}')
	return buf.Bytes(), nil
}

// UnmarshalJSON deserializes JSON into ChatToolChoiceStruct and cleans up
// zero-value pointers that sonic may allocate for absent fields.
func (s *ChatToolChoiceStruct) UnmarshalJSON(data []byte) error {
	type Alias ChatToolChoiceStruct
	var temp Alias
	if err := Unmarshal(data, &temp); err != nil {
		return err
	}
	*s = ChatToolChoiceStruct(temp)

	// Clean up zero-value pointers that sonic may allocate even when the
	// corresponding key was absent from the JSON input.
	switch s.Type {
	case ChatToolChoiceTypeFunction:
		s.Custom = nil
		s.AllowedTools = nil
	case ChatToolChoiceTypeCustom:
		s.Function = nil
		s.AllowedTools = nil
	case ChatToolChoiceTypeAllowedTools:
		s.Function = nil
		s.Custom = nil
	}

	return nil
}

type ChatToolChoice struct {
	ChatToolChoiceStr    *string
	ChatToolChoiceStruct *ChatToolChoiceStruct
}

// IsForced reports whether the choice obliges the model to call a tool, in any
// of its spellings — "any"/"required", a named function or custom tool, a
// pinned server tool, or an allowed-tools set in "required" mode. Only "none"
// and "auto" are unforced. Models that reject forced tool use (Fable 5.1+)
// need the choice dropped; see ModelCaps.SupportsForcedToolChoice.
func (ctc *ChatToolChoice) IsForced() bool {
	if ctc == nil {
		return false
	}
	if ctc.ChatToolChoiceStr != nil {
		switch ChatToolChoiceType(*ctc.ChatToolChoiceStr) {
		case ChatToolChoiceTypeNone, ChatToolChoiceTypeAuto:
			return false
		default:
			return true
		}
	}
	if ctc.ChatToolChoiceStruct != nil {
		switch ctc.ChatToolChoiceStruct.Type {
		case ChatToolChoiceTypeNone, ChatToolChoiceTypeAuto:
			return false
		case ChatToolChoiceTypeAllowedTools:
			// The set is a constraint, not a forcing; only its mode forces.
			return ctc.ChatToolChoiceStruct.AllowedTools != nil &&
				ctc.ChatToolChoiceStruct.AllowedTools.Mode == string(ChatToolChoiceTypeRequired)
		default:
			return true
		}
	}
	return false
}

// MarshalJSON implements custom JSON marshalling for ChatMessageContent.
// It marshals either ContentStr or ContentBlocks directly without wrapping.
func (ctc ChatToolChoice) MarshalJSON() ([]byte, error) {
	// Validation: ensure only one field is set at a time
	if ctc.ChatToolChoiceStr != nil && ctc.ChatToolChoiceStruct != nil {
		return nil, fmt.Errorf("both ChatToolChoiceStr, ChatToolChoiceStruct are set; only one should be non-nil")
	}

	if ctc.ChatToolChoiceStr != nil {
		return MarshalSorted(ctc.ChatToolChoiceStr)
	}
	if ctc.ChatToolChoiceStruct != nil {
		return MarshalSorted(ctc.ChatToolChoiceStruct)
	}
	// If both are nil, return null
	return MarshalSorted(nil)
}

// UnmarshalJSON implements custom JSON unmarshalling for ChatMessageContent.
// It determines whether "content" is a string or array and assigns to the appropriate field.
// It also handles direct string/array content without a wrapper object.
func (ctc *ChatToolChoice) UnmarshalJSON(data []byte) error {
	// First, try to unmarshal as a direct string
	var toolChoiceStr string
	if err := Unmarshal(data, &toolChoiceStr); err == nil {
		ctc.ChatToolChoiceStr = &toolChoiceStr
		ctc.ChatToolChoiceStruct = nil
		return nil
	}

	// Try to unmarshal as a direct array of ContentBlock
	var chatToolChoice ChatToolChoiceStruct
	if err := Unmarshal(data, &chatToolChoice); err == nil {
		ctc.ChatToolChoiceStr = nil
		ctc.ChatToolChoiceStruct = &chatToolChoice
		return nil
	}

	return fmt.Errorf("tool_choice field is neither a string nor a ChatToolChoiceStruct object")
}

// ChatToolChoiceFunction represents a function choice.
type ChatToolChoiceFunction struct {
	Name string `json:"name"`
}

// ChatToolChoiceCustom represents a custom choice.
type ChatToolChoiceCustom struct {
	Name string `json:"name"`
}

// ChatToolChoiceAllowedTools represents a allowed tools choice.
type ChatToolChoiceAllowedTools struct {
	Mode  string                           `json:"mode"` // "auto" | "required"
	Tools []ChatToolChoiceAllowedToolsTool `json:"tools"`
}

// ChatToolChoiceAllowedToolsTool represents a allowed tools tool.
type ChatToolChoiceAllowedToolsTool struct {
	Type     string                 `json:"type"` // "function" | "custom"
	Function ChatToolChoiceFunction `json:"function,omitempty"`
	Custom   *ChatToolChoiceCustom  `json:"custom,omitempty"`
}

// MarshalJSON emits type plus custom for a custom entry, and type plus function otherwise.
func (t ChatToolChoiceAllowedToolsTool) MarshalJSON() ([]byte, error) {
	var buf bytes.Buffer
	typeBytes, err := MarshalSorted(t.Type)
	if err != nil {
		return nil, err
	}
	buf.WriteString(`{"type":`)
	buf.Write(typeBytes)
	if t.Type == string(ChatToolChoiceTypeCustom) {
		if t.Custom != nil {
			customBytes, err := MarshalSorted(t.Custom)
			if err != nil {
				return nil, err
			}
			buf.WriteString(`,"custom":`)
			buf.Write(customBytes)
		}
	} else {
		funcBytes, err := MarshalSorted(t.Function)
		if err != nil {
			return nil, err
		}
		buf.WriteString(`,"function":`)
		buf.Write(funcBytes)
	}
	buf.WriteByte('}')
	return buf.Bytes(), nil
}

// ChatMessageRole represents the role of a chat message
type ChatMessageRole string

// ChatMessageRole values
const (
	ChatMessageRoleAssistant ChatMessageRole = "assistant"
	ChatMessageRoleUser      ChatMessageRole = "user"
	ChatMessageRoleSystem    ChatMessageRole = "system"
	ChatMessageRoleTool      ChatMessageRole = "tool"
	ChatMessageRoleDeveloper ChatMessageRole = "developer"
)

// ChatMessage represents a message in a chat conversation.
type ChatMessage struct {
	Name    *string             `json:"name,omitempty"` // for chat completions
	Role    ChatMessageRole     `json:"role,omitempty"`
	Content *ChatMessageContent `json:"content"`

	// Embedded pointer structs - when non-nil, their exported fields are flattened into the top-level JSON object
	// IMPORTANT: Only one of the following can be non-nil at a time, otherwise the JSON marshalling will override the common fields
	*ChatToolMessage
	*ChatAssistantMessage
}

// MarshalJSON implements custom JSON marshalling for ChatMessage.
//
// The mirror of UnmarshalJSON below, and needed for the same reason: Go promotes
// an embedded type's MarshalJSON to the outer struct, so ChatAssistantMessage's
// marshaller would otherwise serialise a ChatMessage as ONLY its assistant fields,
// silently dropping role, content and name from every message on the wire.
//
// The embedded pointers are flattened by hand rather than by struct embedding,
// because embedding them in the output type would re-promote the same method and
// reintroduce the bug this exists to prevent.
//
// The fragments are spliced textually rather than merged through a map: a Go map
// marshals its keys in sorted order, which silently reorders every message body
// on the wire (payload_ordering_test.go pins that ordering, and providers that
// hash or cache on the raw payload are sensitive to it).
func (cm ChatMessage) MarshalJSON() ([]byte, error) {
	// Base fields first, in declaration order. Marshalled through a plain struct so
	// the omitempty rules and ChatMessageContent's own marshaller are honoured
	// exactly as declared.
	base, err := Marshal(struct {
		Name    *string             `json:"name,omitempty"`
		Role    ChatMessageRole     `json:"role,omitempty"`
		Content *ChatMessageContent `json:"content"`
	}{Name: cm.Name, Role: cm.Role, Content: cm.Content})
	if err != nil {
		return nil, err
	}
	fragments := [][]byte{base}

	// Only one of the embedded pointers is ever set (see the struct comment), but
	// appending both keeps this correct if that ever stops holding.
	if cm.ChatToolMessage != nil {
		encoded, err := Marshal(cm.ChatToolMessage)
		if err != nil {
			return nil, err
		}
		fragments = append(fragments, encoded)
	}
	if cm.ChatAssistantMessage != nil {
		encoded, err := Marshal(cm.ChatAssistantMessage)
		if err != nil {
			return nil, err
		}
		fragments = append(fragments, encoded)
	}

	return spliceJSONObjects(fragments), nil
}

// spliceJSONObjects concatenates the bodies of several JSON objects into one,
// preserving the order the fragments were produced in. Each fragment must be a
// marshalled object; empty ones contribute nothing.
func spliceJSONObjects(fragments [][]byte) []byte {
	var buf bytes.Buffer
	buf.WriteByte('{')
	first := true
	for _, fragment := range fragments {
		trimmed := bytes.TrimSpace(fragment)
		if len(trimmed) < 2 || trimmed[0] != '{' || trimmed[len(trimmed)-1] != '}' {
			continue
		}
		body := bytes.TrimSpace(trimmed[1 : len(trimmed)-1])
		if len(body) == 0 {
			continue
		}
		if !first {
			buf.WriteByte(',')
		}
		buf.Write(body)
		first = false
	}
	buf.WriteByte('}')
	return buf.Bytes()
}

// UnmarshalJSON implements custom JSON unmarshalling for ChatMessage.
// This is needed because ChatAssistantMessage has a custom UnmarshalJSON method,
// which interferes with the JSON library's handling of other fields in ChatMessage.
func (cm *ChatMessage) UnmarshalJSON(data []byte) error {
	// Unmarshal the base fields directly
	type baseFields struct {
		Name         *string             `json:"name,omitempty"`
		Role         ChatMessageRole     `json:"role,omitempty"`
		Content      *ChatMessageContent `json:"content,omitempty"`
		CacheControl *CacheControl       `json:"cache_control,omitempty"`
	}
	var base baseFields
	if err := Unmarshal(data, &base); err != nil {
		return err
	}
	cm.Name = base.Name
	cm.Role = base.Role
	cm.Content = base.Content

	// Unmarshal ChatToolMessage fields
	type toolMsgAlias ChatToolMessage
	var toolMsg toolMsgAlias
	if err := Unmarshal(data, &toolMsg); err != nil {
		return err
	}
	// Gate on every field the struct carries, not just ToolCallID -- keying on one
	// field silently makes the others conditional on it, which would drop a tool
	// message that marks a failure without correlating an id.
	if toolMsg.ToolCallID != nil || toolMsg.IsError != nil {
		cm.ChatToolMessage = (*ChatToolMessage)(&toolMsg)
	}

	// Unmarshal ChatAssistantMessage (which has its own custom unmarshaller)
	var assistantMsg ChatAssistantMessage
	if err := Unmarshal(data, &assistantMsg); err != nil {
		return err
	}
	// Only set if any field is populated
	if assistantMsg.Refusal != nil || assistantMsg.Reasoning != nil ||
		len(assistantMsg.ReasoningDetails) > 0 || len(assistantMsg.Annotations) > 0 ||
		len(assistantMsg.ToolCalls) > 0 || assistantMsg.Audio != nil || len(assistantMsg.Images) > 0 ||
		len(assistantMsg.Context) > 0 {
		cm.ChatAssistantMessage = &assistantMsg
	}

	cm.AttachMessageCacheControl(base.CacheControl)
	return nil
}

// AttachMessageCacheControl places a cache_control the client set on the message
// object (the shape OpenAI-compatible SDKs emit) where every provider converter
// reads it: the last content block, promoting string content to a single text
// block, or the last tool call when the message has no content. A block or tool
// call that already carries its own marker keeps it. Empty string content is left
// alone, since providers reject a breakpoint on an empty text block, and the marker
// falls through to the tool calls. Content and tool calls are copied before they
// are changed, so values shared with the caller are never modified.
func (cm *ChatMessage) AttachMessageCacheControl(marker *CacheControl) {
	if marker == nil {
		return
	}
	if cm.Content != nil {
		if s := cm.Content.ContentStr; s != nil {
			if *s != "" {
				cm.Content = &ChatMessageContent{ContentBlocks: []ChatContentBlock{{
					Type:         ChatContentBlockTypeText,
					Text:         s,
					CacheControl: marker,
				}}}
				return
			}
		} else if n := len(cm.Content.ContentBlocks); n > 0 {
			if cm.Content.ContentBlocks[n-1].CacheControl == nil {
				blocks := slices.Clone(cm.Content.ContentBlocks)
				blocks[n-1].CacheControl = marker
				cm.Content = &ChatMessageContent{ContentBlocks: blocks}
			}
			return
		}
	}
	if cm.ChatAssistantMessage != nil {
		if n := len(cm.ChatAssistantMessage.ToolCalls); n > 0 && cm.ChatAssistantMessage.ToolCalls[n-1].CacheControl == nil {
			assistant := *cm.ChatAssistantMessage
			assistant.ToolCalls = slices.Clone(assistant.ToolCalls)
			assistant.ToolCalls[n-1].CacheControl = marker
			cm.ChatAssistantMessage = &assistant
		}
	}
}

// ChatMessageContent represents a content in a message.
type ChatMessageContent struct {
	ContentStr    *string
	ContentBlocks []ChatContentBlock
}

// MarshalJSON implements custom JSON marshalling for ChatMessageContent.
// It marshals either ContentStr or ContentBlocks directly without wrapping.
func (mc ChatMessageContent) MarshalJSON() ([]byte, error) {
	// Validation: ensure only one field is set at a time
	if mc.ContentStr != nil && mc.ContentBlocks != nil {
		return nil, fmt.Errorf("both Content string and Content blocks are set; only one should be non-nil")
	}

	if mc.ContentStr != nil {
		return MarshalSorted(*mc.ContentStr)
	}
	if mc.ContentBlocks != nil {
		return MarshalSorted(mc.ContentBlocks)
	}
	// If both are nil, return null
	return MarshalSorted(nil)
}

// UnmarshalJSON implements custom JSON unmarshalling for ChatMessageContent.
// It determines whether "content" is a string or array and assigns to the appropriate field.
// It also handles direct string/array content without a wrapper object.
func (mc *ChatMessageContent) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		mc.ContentStr = nil
		mc.ContentBlocks = nil
		return nil
	}

	// First, try to unmarshal as a direct string
	var stringContent string
	if err := Unmarshal(data, &stringContent); err == nil {
		mc.ContentStr = &stringContent
		mc.ContentBlocks = nil
		return nil
	}

	// Try to unmarshal as a direct array of ContentBlock
	var arrayContent []ChatContentBlock
	if err := Unmarshal(data, &arrayContent); err == nil {
		mc.ContentBlocks = arrayContent
		mc.ContentStr = nil
		return nil
	}

	return fmt.Errorf("content field is neither a string nor an array of Content blocks")
}

// ChatContentBlockType represents the type of content block in a message.
type ChatContentBlockType string

// ChatContentBlockType values
const (
	ChatContentBlockTypeText       ChatContentBlockType = "text"
	ChatContentBlockTypeImage      ChatContentBlockType = "image_url"
	ChatContentBlockTypeInputAudio ChatContentBlockType = "input_audio"
	ChatContentBlockTypeFile       ChatContentBlockType = "file"
	ChatContentBlockTypeRefusal    ChatContentBlockType = "refusal"
)

// ChatContentBlock represents a content block in a message.
type ChatContentBlock struct {
	Type           ChatContentBlockType `json:"type"`
	Text           *string              `json:"text,omitempty"`
	Refusal        *string              `json:"refusal,omitempty"`
	ImageURLStruct *ChatInputImage      `json:"image_url,omitempty"`
	InputAudio     *ChatInputAudio      `json:"input_audio,omitempty"`
	File           *ChatInputFile       `json:"file,omitempty"`

	// Not in OpenAI's schemas, but sent by a few providers (Anthropic, Bedrock are some of them)
	CacheControl *CacheControl `json:"cache_control,omitempty"`
	Citations    *Citations    `json:"citations,omitempty"`

	// PromptCacheBreakpoint marks an explicit prompt-cache breakpoint on this block (OpenAI gpt-5.6+).
	PromptCacheBreakpoint *PromptCacheBreakpoint `json:"prompt_cache_breakpoint,omitempty"`

	// CachePoint is a Bedrock-specific field for standalone cache point blocks
	// When present without other content, this indicates a cache point marker
	CachePoint *CachePoint `json:"cachePoint,omitempty"`

	// GuardContent marks this text or image block for selective guardrail evaluation (Bedrock).
	GuardContent *GuardContent `json:"guard_content,omitempty"`
}

// UnmarshalJSON normalizes Anthropic-style document content blocks
// (`{"type":"document","source":{...}}`) into bifrost's canonical file shape
// (`{"type":"file","file":{file_data|file_url, file_type}}`) before the default
// unmarshal runs. This lets every code path - native /v1/chat/completions, drop-in
// routes, programmatic JSON callers - reuse the existing ChatContentBlockTypeFile
// branch in provider converters without per-handler shims.
//
// Source variants mapped:
//   - {type:"base64", media_type, data}  -> File.FileData (raw base64), File.FileType (media_type)
//   - {type:"url",    url}               -> File.FileURL,               provider fetches at convert time
//   - {type:"text",   media_type, data}  -> File.FileData (plain text), File.FileType (media_type)
//   - {type:"file",   file_id}           -> File.FileID
//
// Sibling fields (citations, cache_control, cachePoint, title) are preserved.
// Other type values pass through to the default unmarshal unchanged.
func (c *ChatContentBlock) UnmarshalJSON(data []byte) error {
	// Alias type avoids infinite recursion when delegating to default unmarshal.
	type alias ChatContentBlock

	if blockType := gjson.GetBytes(data, "type"); blockType.Type == gjson.String && blockType.String() == "document" {
		rewritten, err := rewriteDocumentBlock(data)
		if err != nil {
			return err
		}
		data = rewritten
	}

	var a alias
	if err := Unmarshal(data, &a); err != nil {
		return err
	}
	*c = ChatContentBlock(a)
	return nil
}

// rewriteDocumentBlock converts an Anthropic-style document content block into
// the canonical {type:"file", file:{...}} shape. Sibling fields (citations,
// cache_control, cachePoint) survive untouched.
func rewriteDocumentBlock(data []byte) ([]byte, error) {
	srcType := gjson.GetBytes(data, "source.type").String()

	out, err := sjson.SetBytes(data, "type", "file")
	if err != nil {
		return nil, fmt.Errorf("document rewrite: set type: %w", err)
	}
	out, err = sjson.DeleteBytes(out, "source")
	if err != nil {
		return nil, fmt.Errorf("document rewrite: drop source: %w", err)
	}

	switch srcType {
	case "base64", "text":
		mediaType := gjson.GetBytes(data, "source.media_type").String()
		dataField := gjson.GetBytes(data, "source.data").String()
		if dataField == "" {
			return nil, fmt.Errorf("document rewrite: source.data is required for source.type=%q", srcType)
		}
		if out, err = sjson.SetBytes(out, "file.file_data", dataField); err != nil {
			return nil, fmt.Errorf("document rewrite: set file_data: %w", err)
		}
		if mediaType != "" {
			if out, err = sjson.SetBytes(out, "file.file_type", mediaType); err != nil {
				return nil, fmt.Errorf("document rewrite: set file_type: %w", err)
			}
		}
	case "url":
		urlField := gjson.GetBytes(data, "source.url").String()
		if urlField == "" {
			return nil, fmt.Errorf("document rewrite: source.url is required for source.type=url")
		}
		if out, err = sjson.SetBytes(out, "file.file_url", urlField); err != nil {
			return nil, fmt.Errorf("document rewrite: set file_url: %w", err)
		}
	case "file":
		fileID := gjson.GetBytes(data, "source.file_id").String()
		if fileID == "" {
			return nil, fmt.Errorf("document rewrite: source.file_id is required for source.type=file")
		}
		if out, err = sjson.SetBytes(out, "file.file_id", fileID); err != nil {
			return nil, fmt.Errorf("document rewrite: set file_id: %w", err)
		}
	case "content":
		return nil, fmt.Errorf("document rewrite: source.type=content (Anthropic inline content array) is not supported; use base64/text/url/file")
	default:
		return nil, fmt.Errorf("document rewrite: unsupported source.type %q", srcType)
	}

	if name := gjson.GetBytes(data, "title"); name.Exists() {
		if out, err = sjson.SetBytes(out, "file.filename", name.String()); err != nil {
			return nil, fmt.Errorf("document rewrite: set filename: %w", err)
		}
	}

	return out, nil
}

// CachePoint represents a cache point marker (Bedrock-specific)
type CachePoint struct {
	Type string  `json:"type"`          // "default"
	TTL  *string `json:"ttl,omitempty"` // "5m" | "1h"
}

type CacheControlType string

const (
	CacheControlTypeEphemeral CacheControlType = "ephemeral"
)

type CacheControl struct {
	Type  CacheControlType `json:"type"`
	TTL   *string          `json:"ttl,omitempty"`   // "1m" | "1h"
	Scope *string          `json:"scope,omitempty"` // "user" | "global"
}

// ---------------------------------------------------------------------------
// Neutral mirror types for Anthropic-native knobs promoted onto ChatParameters
// ---------------------------------------------------------------------------
// These live in schemas/ (not provider-specific) so ChatParameters stays
// import-free of provider packages. The anthropic provider reads them in
// ToAnthropicChatRequest and maps them to AnthropicMessageRequest fields.

// ChatContainerSkill describes one skill attached to a container.
// Origin: Anthropic container.skills[] (beta skills-2025-10-02).
type ChatContainerSkill struct {
	SkillID string  `json:"skill_id"`
	Type    string  `json:"type"`              // "anthropic" | "custom"
	Version *string `json:"version,omitempty"` // Optional version pin
}

// ChatContainerObject is the object form of ChatContainer.
// Both fields are optional — ID alone is a bare container reference;
// adding Skills makes it beta-gated.
type ChatContainerObject struct {
	ID     *string              `json:"id,omitempty"`
	Skills []ChatContainerSkill `json:"skills,omitempty"`
}

// ChatContainer is the union "container" field on a chat request.
// Anthropic's API accepts either a plain string (container id) or an object
// with id + skills[]. Mirrors AnthropicContainer in the provider package.
type ChatContainer struct {
	ContainerStr    *string
	ContainerObject *ChatContainerObject
}

// MarshalJSON emits the raw string or the object form directly.
func (c ChatContainer) MarshalJSON() ([]byte, error) {
	if c.ContainerStr != nil && c.ContainerObject != nil {
		return nil, fmt.Errorf("both ContainerStr and ContainerObject are set; only one should be non-nil")
	}
	if c.ContainerStr != nil {
		return MarshalSorted(*c.ContainerStr)
	}
	if c.ContainerObject != nil {
		return MarshalSorted(c.ContainerObject)
	}
	return MarshalSorted(nil)
}

// UnmarshalJSON accepts either a plain string or the object form.
// Uses the build-tag-aware package-level Unmarshal (sonic on native, stdlib
// json on wasm/tinygo) and clears the inactive union arm on each success so
// repeated decodes into the same value don't leave both arms populated.
// JSON null clears both arms. Follows the ChatToolChoice.UnmarshalJSON pattern.
func (c *ChatContainer) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		c.ContainerStr = nil
		c.ContainerObject = nil
		return nil
	}

	var s string
	if err := Unmarshal(data, &s); err == nil {
		c.ContainerStr = &s
		c.ContainerObject = nil
		return nil
	}
	var obj ChatContainerObject
	if err := Unmarshal(data, &obj); err == nil {
		c.ContainerStr = nil
		c.ContainerObject = &obj
		return nil
	}
	return fmt.Errorf("container field is neither a string nor an object")
}

// ChatTaskBudget advises the model of a full-loop token budget.
// Origin: Anthropic output_config.task_budget (beta task-budgets-2026-03-13).
type ChatTaskBudget struct {
	Type      string `json:"type"`                // Always "tokens"
	Total     int    `json:"total"`               // Total advisory budget
	Remaining *int   `json:"remaining,omitempty"` // Optional client-side counter
}

// ChatToolInputExample is one example input for a tool, shown to the model.
// Origin: Anthropic tool.input_examples (beta tool-examples-2025-10-29).
type ChatToolInputExample struct {
	Input       json.RawMessage `json:"input"`
	Description *string         `json:"description,omitempty"`
}

// ChatMCPServer is an MCP server definition attached to a chat request.
// Origin: Anthropic mcp_servers[] (mcp-client-2025-11-20 format).
type ChatMCPServer struct {
	Type               string  `json:"type"` // "url"
	URL                string  `json:"url"`
	Name               string  `json:"name"`
	AuthorizationToken *string `json:"authorization_token,omitempty"`
}

// ChatInputImage represents image data in a message.
type ChatInputImage struct {
	URL    string  `json:"url,omitempty"`
	FileID *string `json:"file_id,omitempty"` // Reference to an uploaded file (in place of URL)
	Detail *string `json:"detail,omitempty"`
}

// ChatInputAudio represents audio data in a message.
// Data carries the audio payload as a string (e.g., data URL or provider-accepted encoded content).
// Format is optional (e.g., "wav", "mp3"); when nil, providers may attempt auto-detection.
type ChatInputAudio struct {
	Data   string  `json:"data"`
	Format *string `json:"format,omitempty"`
}

// ChatInputFile represents a file in a message.
type ChatInputFile struct {
	FileContent json.RawMessage `json:"file_content,omitempty"` // Custom document content: a string or array of text blocks, preserving citation boundaries
	FileData    *string         `json:"file_data,omitempty"`    // Base64 encoded file data
	FileURL     *string         `json:"file_url,omitempty"`     // Direct URL to file
	FileID      *string         `json:"file_id,omitempty"`      // Reference to uploaded file
	Filename    *string         `json:"filename,omitempty"`     // Name of the file
	FileType    *string         `json:"file_type,omitempty"`    // Type of the file
}

// ChatToolMessage represents a tool message in a chat conversation.
type ChatToolMessage struct {
	ToolCallID *string `json:"tool_call_id,omitempty"`
	// IsError marks the tool execution as failed. Not part of the OpenAI wire
	// format — converters for providers whose wire supports an error marker map
	// it (Anthropic tool_result.is_error, Bedrock toolResult.status), and
	// OpenAI-wire converters strip it before serialization so providers that
	// reject unknown message parameters never see it.
	IsError *bool `json:"is_error,omitempty"`

	mcpResult        *mcp.CallToolResult // the MCP server's own result; see SetMCPResult
	mcpResultIsText  bool                // whether the content made from it is mcpResultText
	mcpResultText    string              // that text, copied so in-place edits show
	mcpResultContent []string            // else its content blocks, as toolContentFields lists them
}

// ChatAssistantMessage represents a message in a chat conversation.
type ChatAssistantMessage struct {
	Refusal          *string                          `json:"refusal"`
	Audio            *ChatAudioMessageAudio           `json:"audio,omitempty"`
	Images           []ChatAssistantMessageImage      `json:"images,omitempty"`
	Reasoning        *string                          `json:"reasoning,omitempty"`
	ReasoningDetails []ChatReasoningDetails           `json:"reasoning_details,omitempty"`
	Annotations      []ChatAssistantMessageAnnotation `json:"annotations,omitempty"`
	ToolCalls        []ChatAssistantMessageToolCall   `json:"tool_calls,omitempty"`
	Context          json.RawMessage                  `json:"context,omitempty"` // Azure On Your Data citations and intent, passed through untouched
}

// MarshalJSON emits reasoning under both spellings the ecosystem uses.
//
// OpenRouter defines them as interchangeable: reasoning text "will appear in the
// `reasoning` field of each message", and "you can also use `reasoning_content`
// as an alias - it functions identically to `reasoning`"
// (https://openrouter.ai/docs/use-cases/reasoning-tokens). DeepSeek and xAI spell
// it reasoning_content; OpenRouter-shaped clients read reasoning. UnmarshalJSON
// below already accepts either on the way in, so emitting only one on the way out
// left a client written against the other spelling seeing no reasoning at all -
// the text was present the whole time, under a key it never looked at.
//
// The alias is derived from Reasoning at marshal time rather than stored, so the
// two can never disagree, and a message with no reasoning gains no empty key.
//
// This does NOT reach provider requests. The outbound OpenAI-family wire type is
// openai.OpenAIChatAssistantMessage, which has its own field set (and already
// spells the outbound field reasoning_content); the other providers build their
// own message types. This type is the internal/response shape.
//
// NOTE: ChatMessage embeds *ChatAssistantMessage, and Go promotes an embedded
// type's MarshalJSON to the outer struct - so ChatMessage carries its own
// MarshalJSON to stop this one swallowing role/content/name. Same reason
// ChatMessage.UnmarshalJSON exists. Do not remove one without the other.
func (cm ChatAssistantMessage) MarshalJSON() ([]byte, error) {
	type Alias ChatAssistantMessage
	if wire := customToolCallsWire(cm.ToolCalls); wire != nil {
		return Marshal(struct {
			Alias
			ToolCalls        []customToolCallWire `json:"tool_calls,omitempty"`
			ReasoningContent *string              `json:"reasoning_content,omitempty"`
		}{Alias: Alias(cm), ToolCalls: wire, ReasoningContent: cm.Reasoning})
	}
	if cm.Reasoning == nil {
		return Marshal(Alias(cm))
	}
	return Marshal(struct {
		Alias
		ReasoningContent *string `json:"reasoning_content,omitempty"`
	}{
		Alias:            Alias(cm),
		ReasoningContent: cm.Reasoning,
	})
}

// UnmarshalJSON implements custom unmarshalling for ChatAssistantMessage.
// If Reasoning is non-nil and ReasoningDetails is nil/empty, it adds a single
// ChatReasoningDetails entry of type "reasoning.text" with the text set to Reasoning.
func (cm *ChatAssistantMessage) UnmarshalJSON(data []byte) error {
	if cm == nil {
		return nil
	}

	// Alias to avoid infinite recursion
	type Alias ChatAssistantMessage

	// Auxiliary struct to capture xAI's reasoning_content field
	var aux struct {
		Alias
		ReasoningContent *string `json:"reasoning_content,omitempty"` // xAI uses this field name
	}

	if err := Unmarshal(data, &aux); err != nil {
		return err
	}

	// Copy decoded data back into the original type
	*cm = ChatAssistantMessage(aux.Alias)
	// The raw context may alias the decoder's input buffer, which a provider can reuse.
	if len(cm.Context) > 0 {
		cm.Context = bytes.Clone(cm.Context)
	}

	// Map xAI's reasoning_content to Bifrost's Reasoning field
	// This allows both OpenAI's "reasoning" and xAI's "reasoning_content" to work
	if aux.ReasoningContent != nil && cm.Reasoning == nil {
		cm.Reasoning = aux.ReasoningContent
	}

	// DeepSeek-shaped upstreams (ModelScope) keep sending empty reasoning fields
	// on every content-phase frame once thinking has ended. Folding "" into a
	// non-nil Reasoning made MarshalJSON re-emit it under both spellings and
	// synthesize an empty details entry below, which reasoning-aware clients
	// render as a fresh thinking block per chunk (#7294). Empty means absent.
	cm.ReasoningDetails = pruneEmptyReasoningDetails(cm.ReasoningDetails)
	if cm.Reasoning != nil && *cm.Reasoning == "" {
		cm.Reasoning = nil
	}

	// If Reasoning is present and there are no reasoning_details,
	// synthesize a text reasoning_details entry.
	if cm.Reasoning != nil && len(cm.ReasoningDetails) == 0 {
		text := *cm.Reasoning
		cm.ReasoningDetails = []ChatReasoningDetails{
			{
				Index: 0,
				Type:  BifrostReasoningDetailsTypeText,
				Text:  &text,
			},
		}
	}

	return nil
}

// pruneEmptyReasoningDetails drops reasoning detail entries that carry no
// payload at all: no text, summary, signature, or data. An entry with empty
// text but a signature (or summary/data) is payload, not noise, and survives.
// Returns the input slice untouched when nothing prunes; nil when nothing
// survives, so len()==0 checks and omitempty both see absence (#7294).
func pruneEmptyReasoningDetails(details []ChatReasoningDetails) []ChatReasoningDetails {
	isEmpty := func(d ChatReasoningDetails) bool {
		return (d.Text == nil || *d.Text == "") && d.Summary == nil && d.Signature == nil && d.Data == nil
	}
	needsPrune := false
	for _, d := range details {
		if isEmpty(d) {
			needsPrune = true
			break
		}
	}
	if !needsPrune {
		return details
	}
	kept := make([]ChatReasoningDetails, 0, len(details))
	for _, d := range details {
		if !isEmpty(d) {
			kept = append(kept, d)
		}
	}
	if len(kept) == 0 {
		return nil
	}
	return kept
}

// ChatAssistantMessageImage is a model-generated image, in OpenRouter's message.images shape.
type ChatAssistantMessageImage struct {
	Type     string         `json:"type"`
	ImageURL ChatInputImage `json:"image_url"`
}

// ChatAssistantMessageAnnotation represents an annotation in a response.
type ChatAssistantMessageAnnotation struct {
	Type        string                                 `json:"type"`
	URLCitation ChatAssistantMessageAnnotationCitation `json:"url_citation"`
}

// ChatAssistantMessageAnnotationCitation represents a citation in a response.
type ChatAssistantMessageAnnotationCitation struct {
	StartIndex int          `json:"start_index"`
	EndIndex   int          `json:"end_index"`
	Title      string       `json:"title"`
	URL        *string      `json:"url,omitempty"`
	Text       *string      `json:"text,omitempty"` // Cited text snippet (Bifrost extension; stripped on the OpenAI wire)
	Sources    *interface{} `json:"sources,omitempty"`
	Type       *string      `json:"type,omitempty"`
}

// ChatAssistantMessageToolCall represents a tool call in a message.
// ExtraContent preserves provider-specific metadata (e.g. Gemini's
// thought_signature for multi-turn continuation when extended thinking
// is active). Stored as json.RawMessage so unknown nested fields are
// forwarded verbatim through any proxy/gateway layer without loss.
type ChatAssistantMessageToolCall struct {
	Index        uint16                               `json:"index"`
	Type         *string                              `json:"type,omitempty"`
	ID           *string                              `json:"id,omitempty"`
	Function     ChatAssistantMessageToolCallFunction `json:"function"`
	Custom       *ChatAssistantMessageToolCallCustom  `json:"custom,omitempty"` // set for type "custom"; Function is then omitted on the wire
	ExtraContent json.RawMessage                      `json:"extra_content,omitempty"`
	CacheControl *CacheControl                        `json:"cache_control,omitempty"` // Anthropic-family cache breakpoint on the tool_use block

	ThoughtSignature *string `json:"thoughtSignature,omitempty"` // Databricks' wire field for a Gemini signature; Bifrost carries it in ID after "_ts_"
}

// customToolCallWire encodes a tool call without its function object when it is a custom call.
// Only messages that carry a custom call pay for it; see customToolCallsWire.
type customToolCallWire ChatAssistantMessageToolCall

func (tc customToolCallWire) MarshalJSON() ([]byte, error) {
	type Alias customToolCallWire
	if tc.Custom == nil {
		return Marshal(Alias(tc))
	}
	return Marshal(struct {
		Alias
		Function *ChatAssistantMessageToolCallFunction `json:"function,omitempty"`
	}{Alias: Alias(tc)})
}

// customToolCallsWire returns calls as wire values when any is a custom call, else nil.
func customToolCallsWire(calls []ChatAssistantMessageToolCall) []customToolCallWire {
	if !slices.ContainsFunc(calls, func(tc ChatAssistantMessageToolCall) bool { return tc.Custom != nil }) {
		return nil
	}
	wire := make([]customToolCallWire, len(calls))
	for i, tc := range calls {
		wire[i] = customToolCallWire(tc)
	}
	return wire
}

// ChatAssistantMessageToolCallCustom is a call to a custom (freeform) tool.
type ChatAssistantMessageToolCallCustom struct {
	Name  *string `json:"name,omitempty"` // omitted on streaming continuation deltas
	Input string  `json:"input"`
}

// ChatAssistantMessageToolCallFunction represents a call to a function.
type ChatAssistantMessageToolCallFunction struct {
	Name      *string `json:"name,omitempty"` // omitted on streaming continuation deltas; strict clients reject an explicit null (issue #5900)
	Arguments string  `json:"arguments"`      // stringified json as retured by OpenAI, might not be a valid JSON always
}

// ChatAudioMessageAudio represents audio data in a message.
type ChatAudioMessageAudio struct {
	ID         string `json:"id"`
	Data       string `json:"data"`
	ExpiresAt  int    `json:"expires_at"`
	Transcript string `json:"transcript"`
}

// BifrostResponseChoice represents a choice in the completion result.
// This struct can represent either a streaming or non-streaming response choice.
// IMPORTANT: Only one of TextCompletionResponseChoice, NonStreamResponseChoice or StreamResponseChoice
// should be non-nil at a time.
type BifrostResponseChoice struct {
	Index                int              `json:"index"`
	FinishReason         *string          `json:"finish_reason"`
	LogProbs             *BifrostLogProbs `json:"logprobs"`
	ContentFilterResults json.RawMessage  `json:"content_filter_results,omitempty"` // Azure content-filter annotations for this choice, passed through untouched

	*TextCompletionResponseChoice
	*ChatNonStreamResponseChoice
	*ChatStreamResponseChoice
}

// BifrostFinishReason represents the reason why the model stopped generating.
type BifrostFinishReason string

// BifrostFinishReason values
const (
	BifrostFinishReasonStop      BifrostFinishReason = "stop"
	BifrostFinishReasonLength    BifrostFinishReason = "length"
	BifrostFinishReasonToolCalls BifrostFinishReason = "tool_calls"
)

// BifrostServiceTier represents the service tier for a request/response.
type BifrostServiceTier string

// BifrostServiceTier values
const (
	BifrostServiceTierAuto        BifrostServiceTier = "auto"
	BifrostServiceTierDefault     BifrostServiceTier = "default"
	BifrostServiceTierFlex        BifrostServiceTier = "flex"
	BifrostServiceTierPriority    BifrostServiceTier = "priority"
	BifrostServiceTierUltrafast   BifrostServiceTier = "ultrafast"
	BifrostServiceTierProvisioned BifrostServiceTier = "provisioned"
	// BifrostServiceTierFast is OpenAI Fast mode, the Priority tier renamed on
	// 2026-07-30. OpenAI accepts "priority" and "fast" interchangeably and bills
	// both at the same rates, so the two values share the priority pricing columns.
	BifrostServiceTierFast BifrostServiceTier = "fast"
)

type BifrostReasoningDetailsType string

const (
	BifrostReasoningDetailsTypeSummary       BifrostReasoningDetailsType = "reasoning.summary"
	BifrostReasoningDetailsTypeEncrypted     BifrostReasoningDetailsType = "reasoning.encrypted"
	BifrostReasoningDetailsTypeText          BifrostReasoningDetailsType = "reasoning.text"
	BifrostReasoningDetailsTypeContentBlocks BifrostReasoningDetailsType = "reasoning.content_blocks"
)

// Not in OpenAI's spec, but needed to support inter provider reasoning capabilities.
type ChatReasoningDetails struct {
	ID        *string                     `json:"id,omitempty"`
	Index     int                         `json:"index"`
	Type      BifrostReasoningDetailsType `json:"type"`
	Summary   *string                     `json:"summary,omitempty"`
	Text      *string                     `json:"text,omitempty"`
	Signature *string                     `json:"signature,omitempty"`
	Data      *string                     `json:"data,omitempty"` // for encrypted data
}

// BifrostLogProbs represents the log probabilities for different aspects of a response.
type BifrostLogProbs struct {
	Content []ContentLogProb `json:"content,omitempty"`
	Refusal []LogProb        `json:"refusal,omitempty"`

	*TextCompletionLogProb
}

type TextCompletionResponseChoice struct {
	Text *string `json:"text,omitempty"`
}

// ChatNonStreamResponseChoice represents a choice in the non-stream response
type ChatNonStreamResponseChoice struct {
	Message    *ChatMessage `json:"message"`
	StopString *string      `json:"stop,omitempty"`
}

// ChatStreamResponseChoice represents a choice in the stream response
type ChatStreamResponseChoice struct {
	Delta *ChatStreamResponseChoiceDelta `json:"delta,omitempty"` // Partial message info
}

// ChatStreamResponseChoiceDelta represents a delta in the stream response
type ChatStreamResponseChoiceDelta struct {
	Role             *string                          `json:"role,omitempty"`      // Only in the first chunk
	Content          *string                          `json:"content,omitempty"`   // May be empty string or null
	Refusal          *string                          `json:"refusal,omitempty"`   // Refusal content if any
	Audio            *ChatAudioMessageAudio           `json:"audio,omitempty"`     // Audio data if any
	Images           []ChatAssistantMessageImage      `json:"images,omitempty"`    // Generated images, whole per chunk
	Reasoning        *string                          `json:"reasoning,omitempty"` // May be empty string or null
	ReasoningDetails []ChatReasoningDetails           `json:"reasoning_details,omitempty"`
	Annotations      []ChatAssistantMessageAnnotation `json:"annotations,omitempty"`   // URL citations from web search
	ToolCalls        []ChatAssistantMessageToolCall   `json:"tool_calls,omitempty"`    // If tool calls used (supports incremental updates)
	ExtraContent     json.RawMessage                  `json:"extra_content,omitempty"` // Provider-specific metadata (e.g. Gemini thought markers, thought_signature)
	Context          json.RawMessage                  `json:"context,omitempty"`       // Azure On Your Data citations and intent, passed through untouched
}

// MarshalJSON emits reasoning under both spellings, matching
// ChatAssistantMessage.MarshalJSON. See that method for why the alias exists.
//
// Streaming needs this independently of the non-streaming path: DeepSeek streams
// its thinking phase under reasoning_content, so a client written against that
// wire watched a Bifrost stream emit the entire reasoning phase under a key it
// never read. Unlike ChatAssistantMessage this type is not embedded anywhere, so
// no companion marshaller is required.
func (d ChatStreamResponseChoiceDelta) MarshalJSON() ([]byte, error) {
	type Alias ChatStreamResponseChoiceDelta
	if wire := customToolCallsWire(d.ToolCalls); wire != nil {
		return Marshal(struct {
			Alias
			ToolCalls        []customToolCallWire `json:"tool_calls,omitempty"`
			ReasoningContent *string              `json:"reasoning_content,omitempty"`
		}{Alias: Alias(d), ToolCalls: wire, ReasoningContent: d.Reasoning})
	}
	if d.Reasoning == nil {
		return Marshal(Alias(d))
	}
	return Marshal(struct {
		Alias
		ReasoningContent *string `json:"reasoning_content,omitempty"`
	}{
		Alias:            Alias(d),
		ReasoningContent: d.Reasoning,
	})
}

// UnmarshalJSON implements custom unmarshalling for ChatStreamResponseChoiceDelta.
// If Reasoning is non-nil and ReasoningDetails is nil/empty, it adds a single
// ChatReasoningDetails entry of type "reasoning.text" with the text set to Reasoning.
func (d *ChatStreamResponseChoiceDelta) UnmarshalJSON(data []byte) error {
	// Alias to avoid infinite recursion
	type Alias ChatStreamResponseChoiceDelta

	// Auxiliary struct to capture xAI's reasoning_content field
	var aux struct {
		Alias
		ReasoningContent *string `json:"reasoning_content,omitempty"` // xAI uses this field name
	}

	if err := Unmarshal(data, &aux); err != nil {
		return err
	}

	// Copy decoded data back into the original type
	*d = ChatStreamResponseChoiceDelta(aux.Alias)
	// Stream frames come out of a reused scanner buffer, so the raw context is copied.
	if len(d.Context) > 0 {
		d.Context = bytes.Clone(d.Context)
	}

	// Map xAI's reasoning_content to Bifrost's Reasoning field
	// This allows both OpenAI's "reasoning" and xAI's "reasoning_content" to work
	if aux.ReasoningContent != nil && d.Reasoning == nil {
		d.Reasoning = aux.ReasoningContent
	}

	// Same normalization as ChatAssistantMessage.UnmarshalJSON above: an empty
	// reasoning string on a content-phase delta is upstream noise, and
	// re-emitting it (plus a synthesized empty details entry) opened a fresh
	// thinking block per chunk in reasoning-aware clients (#7294).
	d.ReasoningDetails = pruneEmptyReasoningDetails(d.ReasoningDetails)
	if d.Reasoning != nil && *d.Reasoning == "" {
		d.Reasoning = nil
	}

	// If Reasoning is present and there are no reasoning_details,
	// synthesize a text reasoning_details entry.
	if d.Reasoning != nil && len(d.ReasoningDetails) == 0 {
		text := *d.Reasoning
		d.ReasoningDetails = []ChatReasoningDetails{
			{
				Index: 0,
				Type:  BifrostReasoningDetailsTypeText,
				Text:  &text,
			},
		}
	}

	return nil
}

// LogProb represents the log probability of a token.
type LogProb struct {
	Bytes   []int   `json:"bytes,omitempty"`
	LogProb float64 `json:"logprob"`
	Token   string  `json:"token"`
}

// ContentLogProb represents log probability information for content.
type ContentLogProb struct {
	Bytes       []int     `json:"bytes"`
	LogProb     float64   `json:"logprob"`
	Token       string    `json:"token"`
	TopLogProbs []LogProb `json:"top_logprobs"`
}

// BifrostLLMUsage represents token usage information
// TokenUsageEstimation identifies locally estimated fields of interrupted usage.
// Provider-reported fields and successfully completed responses are unchanged.
type TokenUsageEstimation struct {
	Prompt     bool   `json:"prompt,omitempty"`
	Completion bool   `json:"completion,omitempty"`
	Tokenizer  string `json:"tokenizer"`
}

type BifrostLLMUsage struct {
	Estimation              *TokenUsageEstimation        `json:"estimation,omitempty"`
	PromptTokens            int                          `json:"prompt_tokens,omitempty"`
	PromptTokensDetails     *ChatPromptTokensDetails     `json:"prompt_tokens_details,omitempty"`
	CompletionTokens        int                          `json:"completion_tokens,omitempty"`
	CompletionTokensDetails *ChatCompletionTokensDetails `json:"completion_tokens_details,omitempty"`
	ReasoningTokens         int                          `json:"reasoning_tokens,omitempty"` // SGLang's top-level spelling; folded by NormalizeReasoningTokens
	TotalTokens             int                          `json:"total_tokens"`
	// AudioSeconds carries duration-based audio usage when a provider reports
	// seconds instead of tokens.
	AudioSeconds *float64 `json:"audio_seconds,omitempty"`
	// Avatar is billable realtime avatar time, kept from the Responses usage it came from.
	Avatar *AvatarUsage `json:"avatar,omitempty"`
	// SearchUnits is the billable unit for rerank: Cohere and Bedrock both define one unit as
	// a single query against up to 100 document chunks, so a request over that many chunks
	// bills as several. Distinct from ChatCompletionTokensDetails.NumSearchQueries, which
	// counts web-search calls made during a chat turn.
	SearchUnits *int         `json:"search_units,omitempty"`
	ToolUsage   *ToolUsage   `json:"tool_usage,omitempty"`
	Cost        *BifrostCost `json:"cost,omitempty"` // Only for the providers which support cost calculation
	// xAI-specific usage field, normalized into Cost by NormalizeProviderCost.
	CostInUsdTicks *int64 `json:"cost_in_usd_ticks,omitempty"`
	// Laya decision usage: state token accounting and truncation, reported on /v1/decisions.
	StateTokens        *int     `json:"state_tokens,omitempty"`
	StateTokensDropped *int     `json:"state_tokens_dropped,omitempty"`
	Truncated          *bool    `json:"truncated,omitempty"`
	TruncatedQuestions []string `json:"truncated_questions,omitempty"`
	// Served Anthropic tier (fast mode / data residency), carried internally so
	// cancel/timeout billing (which reads a bare usage via BilledUsage) can apply
	// the tier multiplier. json:"-" keeps them out of every serialized usage payload.
	Speed        *string `json:"-"`
	InferenceGeo *string `json:"-"`
	// Model that actually served the turn after a server-side fallback handoff.
	// Carried here for the same reason as the two above: the bare-usage billing path
	// (CalculateCostForUsage) never sees RoutingInfo, so without it a fallback-served
	// turn is priced at the requested model's rates.
	ServerSideFallbackModel *string                  `json:"-"`
	Iterations              []ResponsesResponseUsage `json:"-"` // Anthropic per-pass usage, so an interrupted stream still bills its advisor passes

	PromptTokensExplicitZero     bool `json:"-"` // Completion wire: zero was reported, not missing/null.
	CompletionTokensExplicitZero bool `json:"-"` // Completion wire: zero was reported, not missing/null.
}

// PreserveTokenCountZeros records numeric zeros at the given JSON field paths.
// Used when decoding completion responses from providers or cached snapshots.
// Nil/nonzero usage needs no JSON lookup; no response buffer is retained.
func (u *BifrostLLMUsage) PreserveTokenCountZeros(data []byte, promptPath, completionPath string) {
	if u == nil {
		return
	}
	u.PromptTokensExplicitZero = false
	u.CompletionTokensExplicitZero = false
	if u.PromptTokens != 0 && u.CompletionTokens != 0 {
		return
	}
	// Sibling paths (every caller's "usage.*") scan the body once for the parent
	// object, then read both keys from that small sub-document. The string view
	// avoids copying data; no result outlives this call.
	promptParent, promptKey := splitJSONFieldPath(promptPath)
	completionParent, completionKey := splitJSONFieldPath(completionPath)
	if promptParent != "" && promptParent == completionParent {
		parent := gjson.Get(unsafe.String(unsafe.SliceData(data), len(data)), promptParent)
		if !parent.IsObject() {
			return
		}
		if u.PromptTokens == 0 {
			u.PromptTokensExplicitZero = isJSONNumberZero(gjson.Get(parent.Raw, promptKey))
		}
		if u.CompletionTokens == 0 {
			u.CompletionTokensExplicitZero = isJSONNumberZero(gjson.Get(parent.Raw, completionKey))
		}
		return
	}
	if u.PromptTokens == 0 {
		u.PromptTokensExplicitZero = isJSONNumberZero(gjson.GetBytes(data, promptPath))
	}
	if u.CompletionTokens == 0 {
		u.CompletionTokensExplicitZero = isJSONNumberZero(gjson.GetBytes(data, completionPath))
	}
}

// splitJSONFieldPath splits a plain dotted gjson path into parent and last key.
// Paths with escapes or no parent return an empty parent so callers look up the full path.
func splitJSONFieldPath(path string) (parent, key string) {
	idx := strings.LastIndexByte(path, '.')
	if idx <= 0 || strings.IndexByte(path, '\\') >= 0 {
		return "", path
	}
	return path[:idx], path[idx+1:]
}

func isJSONNumberZero(value gjson.Result) bool {
	return value.Type == gjson.Number && value.Num == 0
}

// completionUsage preserves prompt/completion presence; total_tokens serialization is unchanged.
type completionUsage struct {
	*BifrostLLMUsage
	PromptTokens     *int `json:"prompt_tokens,omitempty"`
	CompletionTokens *int `json:"completion_tokens,omitempty"`
}

func (u *BifrostLLMUsage) hasExplicitZeroTokens() bool {
	return u != nil && ((u.PromptTokensExplicitZero && u.PromptTokens == 0) ||
		(u.CompletionTokensExplicitZero && u.CompletionTokens == 0))
}

func (u *BifrostLLMUsage) completionWireUsage() completionUsage {
	wire := completionUsage{BifrostLLMUsage: u}
	if u.PromptTokens != 0 || u.PromptTokensExplicitZero {
		wire.PromptTokens = &u.PromptTokens
	}
	if u.CompletionTokens != 0 || u.CompletionTokensExplicitZero {
		wire.CompletionTokens = &u.CompletionTokens
	}
	return wire
}

// NormalizeReasoningTokens folds a top-level reasoning_tokens into CompletionTokensDetails, keeping a nested value if set.
// (sglang sets reasoning tokens in usage.reasoning_tokens instead of usage.completion_tokens_details.reasoning_tokens).
func (u *BifrostLLMUsage) NormalizeReasoningTokens() {
	if u == nil || u.ReasoningTokens == 0 {
		return
	}
	if u.CompletionTokensDetails == nil {
		u.CompletionTokensDetails = &ChatCompletionTokensDetails{}
	}
	if u.CompletionTokensDetails.ReasoningTokens == 0 {
		u.CompletionTokensDetails.ReasoningTokens = u.ReasoningTokens
	}
	u.ReasoningTokens = 0
}

type ChatPromptTokensDetails struct {
	TextTokens  int `json:"text_tokens,omitempty"`
	AudioTokens int `json:"audio_tokens,omitempty"`
	ImageTokens int `json:"image_tokens,omitempty"`

	// For Providers which don't separate between cache creation and cache read tokens (like Openai, Gemini, etc), this is the total number of cached tokens read.
	CachedReadTokens        int                          `json:"cached_read_tokens,omitempty"`
	CachedWriteTokens       int                          `json:"cached_write_tokens,omitempty"`
	CachedWriteTokenDetails *ChatCachedWriteTokenDetails `json:"cached_write_token_details,omitempty"`

	// Parts of AudioTokens that Azure Voice Live handled with Azure Speech, which it bills at their own rates.
	StandardSpeechAudioTokens int `json:"standard_speech_audio_tokens,omitempty"`
	CustomSpeechAudioTokens   int `json:"custom_speech_audio_tokens,omitempty"`
}

type ChatCachedWriteTokenDetails struct {
	CachedWriteTokens5m  int `json:"cached_write_tokens_5m"`
	CachedWriteTokens1h  int `json:"cached_write_tokens_1h"`
	CachedWriteTokens30m int `json:"cached_write_tokens_30m"` // OpenAI gpt-5.6+ ttl_30m_tokens
	CachedWriteTokens12h int `json:"cached_write_tokens_12h"` // OpenAI gpt-5.6+ ttl_12h_tokens
}

// UnmarshalJSON maps OpenAI's cached_tokens into CachedReadTokens for compatibility.
func (d *ChatPromptTokensDetails) UnmarshalJSON(data []byte) error {
	var raw struct {
		TextTokens              int                          `json:"text_tokens"`
		AudioTokens             int                          `json:"audio_tokens"`
		ImageTokens             int                          `json:"image_tokens"`
		CachedReadTokens        int                          `json:"cached_read_tokens"`
		CachedWriteTokens       int                          `json:"cached_write_tokens"`
		CachedWriteTokenDetails *ChatCachedWriteTokenDetails `json:"cached_write_token_details"`
		CachedTokens            *int                         `json:"cached_tokens"`
		CacheWriteTokens        *int                         `json:"cache_write_tokens"`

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
	return nil
}

// MarshalJSON emits cached_tokens (reads only, per the OpenAI spec and mirroring UnmarshalJSON above) alongside the individual fields.
// Cache writes are reported separately via cached_write_tokens and are excluded from cached_tokens so that
// OpenAI-spec consumers do not price cache writes as cache reads.
func (d ChatPromptTokensDetails) MarshalJSON() ([]byte, error) {
	type raw struct {
		TextTokens              int                          `json:"text_tokens,omitempty"`
		AudioTokens             int                          `json:"audio_tokens,omitempty"`
		ImageTokens             int                          `json:"image_tokens,omitempty"`
		CachedReadTokens        int                          `json:"cached_read_tokens,omitempty"`
		CachedWriteTokens       int                          `json:"cached_write_tokens,omitempty"`
		CachedWriteTokenDetails *ChatCachedWriteTokenDetails `json:"cached_write_token_details,omitempty"`
		CachedTokens            int                          `json:"cached_tokens"`
		// OpenAI's field name for cache writes (mirrors cached_tokens for reads) so the
		// OpenAI SDK — which reads cache_write_tokens, not cached_write_tokens — finds it.
		CacheWriteTokens int `json:"cache_write_tokens"`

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

		StandardSpeechAudioTokens: d.StandardSpeechAudioTokens,
		CustomSpeechAudioTokens:   d.CustomSpeechAudioTokens,
	})
}

type ChatCompletionTokensDetails struct {
	TextTokens               int  `json:"text_tokens,omitempty"`
	AcceptedPredictionTokens int  `json:"accepted_prediction_tokens,omitempty"`
	AudioTokens              int  `json:"audio_tokens,omitempty"`
	CitationTokens           *int `json:"citation_tokens,omitempty"`
	// Deprecated: use BifrostLLMUsage.ToolUsage.WebSearch. Populated, will be removed in 3.0.0.
	NumSearchQueries         *int `json:"num_search_queries,omitempty"`
	ReasoningTokens          int  `json:"reasoning_tokens,omitempty"`
	ImageTokens              *int `json:"image_tokens,omitempty"`
	RejectedPredictionTokens int  `json:"rejected_prediction_tokens,omitempty"`

	// Parts of AudioTokens that Azure Voice Live handled with Azure Speech, which it bills at their own rates.
	StandardSpeechAudioTokens int `json:"standard_speech_audio_tokens,omitempty"`
	CustomSpeechAudioTokens   int `json:"custom_speech_audio_tokens,omitempty"`
}

// BifrostCost splits a request's cost into an input side, an output side, and an
// additional side, each with an optional per-category detail breakdown, mirroring
// the token-usage shape (BifrostLLMUsage's PromptTokens/PromptTokensDetails +
// CompletionTokens/CompletionTokensDetails). InputCost + OutputCost +
// AdditionalCost == TotalCost. Flat, non-token request costs (per-request
// surcharge, OCR per-page, container per-session) fold into the input side as
// InputCostDetails.RequestCost. Internal sidecar costs that map to no token
// category (guardrail judge calls, MCP tool executions, semantic cache embedding
// lookups) go on the additional side as AdditionalCostDetails.
type BifrostCost struct {
	InputCost             float64                `json:"input_cost,omitempty"`
	InputCostDetails      *InputCostDetails      `json:"input_cost_details,omitempty"`
	OutputCost            float64                `json:"output_cost,omitempty"`
	OutputCostDetails     *OutputCostDetails     `json:"output_cost_details,omitempty"`
	AdditionalCost        float64                `json:"additional_cost,omitempty"`
	AdditionalCostDetails *AdditionalCostDetails `json:"additional_cost_details,omitempty"`
	TotalCost             float64                `json:"total_cost"`
}

// MergeBifrostLLMUsage returns a usage value containing the sum of base and add.
// Nil inputs are treated as absent values; if both inputs are nil, nil is returned.
func MergeBifrostLLMUsage(base, add *BifrostLLMUsage) *BifrostLLMUsage {
	if add == nil {
		return base
	}
	if base == nil {
		return add
	}

	merged := &BifrostLLMUsage{
		PromptTokens:     base.PromptTokens + add.PromptTokens,
		CompletionTokens: base.CompletionTokens + add.CompletionTokens,
		TotalTokens:      base.TotalTokens + add.TotalTokens,
		// A sum is known to be zero only if both contributing turns reported
		// zero. An unreported count in either turn must not become a known zero.
		PromptTokensExplicitZero:     base.PromptTokensExplicitZero && add.PromptTokensExplicitZero,
		CompletionTokensExplicitZero: base.CompletionTokensExplicitZero && add.CompletionTokensExplicitZero,
	}

	if base.PromptTokensDetails != nil || add.PromptTokensDetails != nil {
		baseDetails := base.PromptTokensDetails
		addDetails := add.PromptTokensDetails
		if baseDetails == nil {
			baseDetails = &ChatPromptTokensDetails{}
		}
		if addDetails == nil {
			addDetails = &ChatPromptTokensDetails{}
		}
		merged.PromptTokensDetails = &ChatPromptTokensDetails{
			TextTokens:        baseDetails.TextTokens + addDetails.TextTokens,
			AudioTokens:       baseDetails.AudioTokens + addDetails.AudioTokens,
			ImageTokens:       baseDetails.ImageTokens + addDetails.ImageTokens,
			CachedReadTokens:  baseDetails.CachedReadTokens + addDetails.CachedReadTokens,
			CachedWriteTokens: baseDetails.CachedWriteTokens + addDetails.CachedWriteTokens,

			StandardSpeechAudioTokens: baseDetails.StandardSpeechAudioTokens + addDetails.StandardSpeechAudioTokens,
			CustomSpeechAudioTokens:   baseDetails.CustomSpeechAudioTokens + addDetails.CustomSpeechAudioTokens,
		}
		if baseDetails.CachedWriteTokenDetails != nil || addDetails.CachedWriteTokenDetails != nil {
			merged.PromptTokensDetails.CachedWriteTokenDetails = &ChatCachedWriteTokenDetails{
				CachedWriteTokens5m: cachedWriteTokens5m(baseDetails) + cachedWriteTokens5m(addDetails),
				CachedWriteTokens1h: cachedWriteTokens1h(baseDetails) + cachedWriteTokens1h(addDetails),
			}
			for _, d := range []*ChatCachedWriteTokenDetails{baseDetails.CachedWriteTokenDetails, addDetails.CachedWriteTokenDetails} {
				if d != nil {
					merged.PromptTokensDetails.CachedWriteTokenDetails.CachedWriteTokens30m += d.CachedWriteTokens30m
					merged.PromptTokensDetails.CachedWriteTokenDetails.CachedWriteTokens12h += d.CachedWriteTokens12h
				}
			}
		}
	}

	if base.CompletionTokensDetails != nil || add.CompletionTokensDetails != nil {
		baseDetails := base.CompletionTokensDetails
		addDetails := add.CompletionTokensDetails
		if baseDetails == nil {
			baseDetails = &ChatCompletionTokensDetails{}
		}
		if addDetails == nil {
			addDetails = &ChatCompletionTokensDetails{}
		}
		merged.CompletionTokensDetails = &ChatCompletionTokensDetails{
			TextTokens:               baseDetails.TextTokens + addDetails.TextTokens,
			AcceptedPredictionTokens: baseDetails.AcceptedPredictionTokens + addDetails.AcceptedPredictionTokens,
			AudioTokens:              baseDetails.AudioTokens + addDetails.AudioTokens,
			ReasoningTokens:          baseDetails.ReasoningTokens + addDetails.ReasoningTokens,
			RejectedPredictionTokens: baseDetails.RejectedPredictionTokens + addDetails.RejectedPredictionTokens,

			StandardSpeechAudioTokens: baseDetails.StandardSpeechAudioTokens + addDetails.StandardSpeechAudioTokens,
			CustomSpeechAudioTokens:   baseDetails.CustomSpeechAudioTokens + addDetails.CustomSpeechAudioTokens,
		}
		merged.CompletionTokensDetails.CitationTokens = sumOptionalInts(baseDetails.CitationTokens, addDetails.CitationTokens)
		merged.CompletionTokensDetails.NumSearchQueries = sumOptionalInts(baseDetails.NumSearchQueries, addDetails.NumSearchQueries)
		merged.CompletionTokensDetails.ImageTokens = sumOptionalInts(baseDetails.ImageTokens, addDetails.ImageTokens)
	}

	merged.ToolUsage = base.ToolUsage.Add(add.ToolUsage)
	merged.Cost = base.Cost.Add(add.Cost)
	merged.Estimation = mergeTokenUsageEstimation(base.Estimation, add.Estimation)
	if len(base.Iterations)+len(add.Iterations) > 0 {
		merged.Iterations = append(slices.Clone(base.Iterations), add.Iterations...)
	}

	return merged
}

// mixedTokenizerEstimation names the tokenizer of a sum whose estimated turns used different ones.
const mixedTokenizerEstimation = "mixed"

// mergeTokenUsageEstimation carries the estimation marker into a sum of usages. A count is
// estimated when either turn's count was. It returns nil when neither turn was estimated.
func mergeTokenUsageEstimation(base, add *TokenUsageEstimation) *TokenUsageEstimation {
	if base == nil && add == nil {
		return nil
	}
	if base == nil {
		return new(*add)
	}
	if add == nil {
		return new(*base)
	}
	merged := &TokenUsageEstimation{
		Prompt:     base.Prompt || add.Prompt,
		Completion: base.Completion || add.Completion,
		Tokenizer:  base.Tokenizer,
	}
	if base.Tokenizer != add.Tokenizer {
		merged.Tokenizer = mixedTokenizerEstimation
	}
	return merged
}

type ToolUsage struct {
	WebSearch *WebSearchToolUsage `json:"web_search,omitempty"`
	ImageGen  *ImageGenToolUsage  `json:"image_gen,omitempty"`
	// ImageGenModel is the image model the request's tool asked for. Bifrost derives it; no provider reports it.
	ImageGenModel string `json:"image_gen_model,omitempty"`
	// ContainerSessions counts containers a request started, by memory tier. Bifrost derives it; no provider reports it.
	ContainerSessions map[string]int `json:"container_sessions,omitempty"`
}

// UnmarshalJSON keeps a malformed image_gen block from failing the response it arrives on: it loses
// only the image charge. Well-formed usage decodes once; the second pass runs only after a failure.
func (t *ToolUsage) UnmarshalJSON(data []byte) error {
	type alias ToolUsage
	var parsed alias
	if Unmarshal(data, &parsed) == nil {
		*t = ToolUsage(parsed)
		return nil
	}
	parsed = alias{}
	aux := struct {
		*alias
		ImageGen json.RawMessage `json:"image_gen"`
	}{alias: &parsed}
	if err := Unmarshal(data, &aux); err != nil {
		return err
	}
	*t = ToolUsage(parsed)
	var imageGen *ImageGenToolUsage
	if Unmarshal(aux.ImageGen, &imageGen) == nil {
		t.ImageGen = imageGen
	}
	return nil
}

// withoutZeroImageGen drops OpenAI's all-zero image_gen block from t, which the caller must own. Chat usage
// never carried it. Generated images stay, because pricing reads them from this usage.
func (t *ToolUsage) withoutZeroImageGen() *ToolUsage {
	if t == nil || t.ImageGen == nil || t.ImageGen.HasTokens() {
		return t
	}
	t.ImageGen = nil
	if t.WebSearch == nil && len(t.ContainerSessions) == 0 {
		return nil
	}
	return t
}

// ContainerTierDefault is the ContainerSessions key for a container with no explicit memory tier.
const ContainerTierDefault = "default"

// ContainerPricingModel returns the datasheet model that prices a session of the given tier.
func ContainerPricingModel(tier string) string {
	if tier == "" || tier == ContainerTierDefault {
		return "container"
	}
	return "container-" + tier
}

// SetContainerSessions records sessions on *t, allocating it when needed; a no-op when sessions is empty.
func SetContainerSessions(t **ToolUsage, sessions map[string]int) {
	if len(sessions) == 0 {
		return
	}
	if *t == nil {
		*t = &ToolUsage{}
	}
	(*t).ContainerSessions = sessions
}

// withoutDerivedFields returns t without the fields Bifrost derives, for the provider-shaped tool_usage clients see.
func (t *ToolUsage) withoutDerivedFields() *ToolUsage {
	if t == nil || (t.ContainerSessions == nil && t.ImageGenModel == "") {
		return t
	}
	if t.WebSearch == nil && t.ImageGen == nil {
		return nil
	}
	c := *t
	c.ContainerSessions = nil
	c.ImageGenModel = ""
	return &c
}

// ImageGenToolUsage is OpenAI's tool_usage.image_gen: token counts summed across image generation calls.
type ImageGenToolUsage struct {
	InputTokens         int                         `json:"input_tokens"`
	InputTokensDetails  *ImageGenTokenDetails       `json:"input_tokens_details,omitempty"`
	OutputTokens        int                         `json:"output_tokens"`
	OutputTokensDetails *ImageGenTokenDetails       `json:"output_tokens_details,omitempty"`
	TotalTokens         int                         `json:"total_tokens"`
	CachedTokens        *int                        `json:"cached_tokens,omitempty"`
	CachedTokensDetails *ImageGenCachedTokenDetails `json:"cached_tokens_details,omitempty"`
}

// ImageGenTokenDetails splits an image generation token count by modality.
type ImageGenTokenDetails struct {
	ImageTokens int `json:"image_tokens"`
	TextTokens  int `json:"text_tokens"`
}

// ImageGenCachedTokenDetails splits cached input tokens by modality.
type ImageGenCachedTokenDetails struct {
	CachedImageTokens int `json:"cached_image_tokens"`
	CachedTextTokens  int `json:"cached_text_tokens"`
}

// HasTokens reports whether any image was generated; OpenAI sends zero counts on every response.
func (u *ImageGenToolUsage) HasTokens() bool {
	return u != nil && (u.TotalTokens > 0 || u.InputTokens > 0 || u.OutputTokens > 0)
}

// deepCopy returns an owned copy of u.
func (u *ImageGenToolUsage) deepCopy() *ImageGenToolUsage {
	if u == nil {
		return nil
	}
	c := *u
	if u.InputTokensDetails != nil {
		d := *u.InputTokensDetails
		c.InputTokensDetails = &d
	}
	if u.OutputTokensDetails != nil {
		d := *u.OutputTokensDetails
		c.OutputTokensDetails = &d
	}
	if u.CachedTokens != nil {
		n := *u.CachedTokens
		c.CachedTokens = &n
	}
	if u.CachedTokensDetails != nil {
		d := *u.CachedTokensDetails
		c.CachedTokensDetails = &d
	}
	return &c
}

// add returns the sum of u and o; details missing on one side stay missing, since a partial split cannot be priced.
func (u *ImageGenToolUsage) add(o *ImageGenToolUsage) *ImageGenToolUsage {
	if u == nil {
		return o.deepCopy()
	}
	if o == nil {
		return u.deepCopy()
	}
	sum := &ImageGenToolUsage{
		InputTokens:  u.InputTokens + o.InputTokens,
		OutputTokens: u.OutputTokens + o.OutputTokens,
		TotalTokens:  u.TotalTokens + o.TotalTokens,
	}
	if u.InputTokensDetails != nil && o.InputTokensDetails != nil {
		sum.InputTokensDetails = &ImageGenTokenDetails{
			ImageTokens: u.InputTokensDetails.ImageTokens + o.InputTokensDetails.ImageTokens,
			TextTokens:  u.InputTokensDetails.TextTokens + o.InputTokensDetails.TextTokens,
		}
	}
	if u.OutputTokensDetails != nil && o.OutputTokensDetails != nil {
		sum.OutputTokensDetails = &ImageGenTokenDetails{
			ImageTokens: u.OutputTokensDetails.ImageTokens + o.OutputTokensDetails.ImageTokens,
			TextTokens:  u.OutputTokensDetails.TextTokens + o.OutputTokensDetails.TextTokens,
		}
	}
	if u.CachedTokens != nil && o.CachedTokens != nil {
		n := *u.CachedTokens + *o.CachedTokens
		sum.CachedTokens = &n
	}
	if u.CachedTokensDetails != nil && o.CachedTokensDetails != nil {
		sum.CachedTokensDetails = &ImageGenCachedTokenDetails{
			CachedImageTokens: u.CachedTokensDetails.CachedImageTokens + o.CachedTokensDetails.CachedImageTokens,
			CachedTextTokens:  u.CachedTokensDetails.CachedTextTokens + o.CachedTokensDetails.CachedTextTokens,
		}
	}
	return sum
}

// WebSearchToolUsage counts billable web search calls.
type WebSearchToolUsage struct {
	NumRequests int `json:"num_requests"`
}

// Add returns the per-tool sum of t and o; nil when both are nil.
func (t *ToolUsage) Add(o *ToolUsage) *ToolUsage {
	if t == nil && o == nil {
		return nil
	}
	sum := &ToolUsage{}
	if t != nil && t.WebSearch != nil {
		sum.WebSearch = &WebSearchToolUsage{NumRequests: t.WebSearch.NumRequests}
	}
	if o != nil && o.WebSearch != nil {
		if sum.WebSearch == nil {
			sum.WebSearch = &WebSearchToolUsage{}
		}
		sum.WebSearch.NumRequests += o.WebSearch.NumRequests
	}
	for _, u := range []*ToolUsage{t, o} {
		if u == nil {
			continue
		}
		sum.ImageGen = sum.ImageGen.add(u.ImageGen)
		if sum.ImageGenModel == "" {
			sum.ImageGenModel = u.ImageGenModel
		}
		for tier, n := range u.ContainerSessions {
			if sum.ContainerSessions == nil {
				sum.ContainerSessions = make(map[string]int, len(u.ContainerSessions))
			}
			sum.ContainerSessions[tier] += n
		}
	}
	return sum
}

// DeepCopy returns an owned copy of t.
func (t *ToolUsage) DeepCopy() *ToolUsage {
	if t == nil {
		return nil
	}
	c := *t
	if t.WebSearch != nil {
		ws := *t.WebSearch
		c.WebSearch = &ws
	}
	c.ImageGen = t.ImageGen.deepCopy()
	c.ContainerSessions = maps.Clone(t.ContainerSessions)
	return &c
}

func cachedWriteTokens5m(details *ChatPromptTokensDetails) int {
	if details == nil || details.CachedWriteTokenDetails == nil {
		return 0
	}
	return details.CachedWriteTokenDetails.CachedWriteTokens5m
}

func cachedWriteTokens1h(details *ChatPromptTokensDetails) int {
	if details == nil || details.CachedWriteTokenDetails == nil {
		return 0
	}
	return details.CachedWriteTokenDetails.CachedWriteTokens1h
}

func sumOptionalInts(base, add *int) *int {
	if base == nil && add == nil {
		return nil
	}
	sum := 0
	if base != nil {
		sum += *base
	}
	if add != nil {
		sum += *add
	}
	return &sum
}

// InputCostDetails breaks InputCost down by category; sub-fields sum to InputCost.
type InputCostDetails struct {
	TextCost        float64 `json:"text_cost,omitempty"`
	AudioCost       float64 `json:"audio_cost,omitempty"`
	ImageCost       float64 `json:"image_cost,omitempty"`
	CachedReadCost  float64 `json:"cached_read_cost,omitempty"`
	CachedWriteCost float64 `json:"cached_write_cost,omitempty"`
	// RequestCost is a flat per-request surcharge (also OCR per-page and
	// container per-session), folded into the input side since it maps to no
	// token category.
	RequestCost float64 `json:"request_cost,omitempty"`
}

// OutputCostDetails breaks OutputCost down by category; sub-fields sum to OutputCost.
type OutputCostDetails struct {
	TextCost          float64 `json:"text_cost,omitempty"`
	AudioCost         float64 `json:"audio_cost,omitempty"`
	ImageCost         float64 `json:"image_cost,omitempty"`
	ReasoningCost     float64 `json:"reasoning_cost,omitempty"`
	CitationCost      float64 `json:"citation_cost,omitempty"`
	SearchQueriesCost float64 `json:"search_queries_cost,omitempty"`
	AvatarCost        float64 `json:"avatar_cost,omitempty"` // Realtime avatar time
}

// AdditionalCostDetails breaks AdditionalCost down by category; sub-fields sum to
// AdditionalCost. These are internal sidecar costs with no input/output token
// category. Extend with new fields as more such cost sources are billed.
type AdditionalCostDetails struct {
	GuardrailCost     float64 `json:"guardrail_cost,omitempty"`      // Guardrail judge-call cost
	MCPCost           float64 `json:"mcp_cost,omitempty"`            // MCP tool-execution cost
	SemanticCacheCost float64 `json:"semantic_cache_cost,omitempty"` // Semantic-cache embedding-lookup cost
	// RoutingCost is the cost of the internal classification calls the routing
	// plugin makes for a request, covering every such call the request opted into
	// budget attribution — today the semantic classification embed. It matches the
	// AdditionalCost those calls contribute.
	RoutingCost float64 `json:"routing_cost,omitempty"`
}

// UnmarshalJSON implements custom JSON unmarshalling for BifrostCost. It accepts
// a bare float (treated as the total), the current nested shape, and the legacy
// flat shape (input_tokens_cost, output_tokens_cost, ...) still emitted by
// Perplexity and present in logs written before the nested shape existed.
func (bc *BifrostCost) UnmarshalJSON(data []byte) error {
	// First, try to unmarshal as a direct float
	var costFloat float64
	if err := Unmarshal(data, &costFloat); err == nil {
		bc.TotalCost = costFloat
		return nil
	}

	// Nested shape. Use a type alias to avoid infinite recursion.
	type Alias BifrostCost
	var nested Alias
	if err := Unmarshal(data, &nested); err != nil {
		return fmt.Errorf("cost field is neither a float nor an object: %w", err)
	}
	*bc = BifrostCost(nested)

	// Legacy flat shape backfill, only when the nested keys were absent.
	if bc.InputCost == 0 && bc.OutputCost == 0 && bc.InputCostDetails == nil && bc.OutputCostDetails == nil {
		var legacy legacyBifrostCost
		if err := Unmarshal(data, &legacy); err == nil {
			legacy.mergeInto(bc)
		}
	}
	return nil
}

// legacyBifrostCost is the pre-nested flat cost shape, kept for deserializing
// older logs and Perplexity's response. Pointers distinguish absent from zero.
type legacyBifrostCost struct {
	InputTokensCost     *float64 `json:"input_tokens_cost"`
	OutputTokensCost    *float64 `json:"output_tokens_cost"`
	CacheReadTokensCost *float64 `json:"cache_read_tokens_cost"`
	ReasoningTokensCost *float64 `json:"reasoning_tokens_cost"`
	CitationTokensCost  *float64 `json:"citation_tokens_cost"`
	SearchQueriesCost   *float64 `json:"search_queries_cost"`
	RequestCost         *float64 `json:"request_cost"`
}

// mergeInto maps the flat fields onto the nested shape: the per-request
// surcharge folds into the input side; search/reasoning/citation are output-side
// categories. TotalCost is left untouched (its "total_cost" key is unchanged).
func (l legacyBifrostCost) mergeInto(bc *BifrostCost) {
	if l.InputTokensCost == nil && l.OutputTokensCost == nil && l.RequestCost == nil &&
		l.CacheReadTokensCost == nil && l.ReasoningTokensCost == nil &&
		l.CitationTokensCost == nil && l.SearchQueriesCost == nil {
		return // no legacy keys present
	}
	val := func(p *float64) float64 {
		if p != nil {
			return *p
		}
		return 0
	}
	inTok, outTok := val(l.InputTokensCost), val(l.OutputTokensCost)
	cacheRead, request := val(l.CacheReadTokensCost), val(l.RequestCost)
	reasoning, citation, search := val(l.ReasoningTokensCost), val(l.CitationTokensCost), val(l.SearchQueriesCost)

	bc.InputCost = inTok + request
	bc.OutputCost = outTok + reasoning + citation + search
	if bc.InputCost != 0 || cacheRead != 0 {
		bc.InputCostDetails = &InputCostDetails{
			TextCost:       inTok - cacheRead,
			CachedReadCost: cacheRead,
			RequestCost:    request,
		}
	}
	if bc.OutputCost != 0 {
		bc.OutputCostDetails = &OutputCostDetails{
			TextCost:          outTok,
			ReasoningCost:     reasoning,
			CitationCost:      citation,
			SearchQueriesCost: search,
		}
	}
}

// DeepCopy returns a copy whose detail pointers are all cloned, so a caller can
// edit any category without mutating a cost shared with the client-facing
// response. Returns nil for a nil receiver.
//
// Every field is copied explicitly. TestBifrostCost_DeepCopyCoversEveryField
// fails when a field is added to BifrostCost or any of its detail structs
// without being added here.
func (bc *BifrostCost) DeepCopy() *BifrostCost {
	if bc == nil {
		return nil
	}
	return &BifrostCost{
		InputCost:             bc.InputCost,
		InputCostDetails:      bc.InputCostDetails.deepCopy(),
		OutputCost:            bc.OutputCost,
		OutputCostDetails:     bc.OutputCostDetails.deepCopy(),
		AdditionalCost:        bc.AdditionalCost,
		AdditionalCostDetails: bc.AdditionalCostDetails.deepCopy(),
		TotalCost:             bc.TotalCost,
	}
}

func (a *InputCostDetails) deepCopy() *InputCostDetails {
	if a == nil {
		return nil
	}
	return &InputCostDetails{
		TextCost:        a.TextCost,
		AudioCost:       a.AudioCost,
		ImageCost:       a.ImageCost,
		CachedReadCost:  a.CachedReadCost,
		CachedWriteCost: a.CachedWriteCost,
		RequestCost:     a.RequestCost,
	}
}

func (a *OutputCostDetails) deepCopy() *OutputCostDetails {
	if a == nil {
		return nil
	}
	return &OutputCostDetails{
		TextCost:          a.TextCost,
		AudioCost:         a.AudioCost,
		ImageCost:         a.ImageCost,
		ReasoningCost:     a.ReasoningCost,
		CitationCost:      a.CitationCost,
		SearchQueriesCost: a.SearchQueriesCost,
		AvatarCost:        a.AvatarCost,
	}
}

func (a *AdditionalCostDetails) deepCopy() *AdditionalCostDetails {
	if a == nil {
		return nil
	}
	return &AdditionalCostDetails{
		GuardrailCost:     a.GuardrailCost,
		MCPCost:           a.MCPCost,
		SemanticCacheCost: a.SemanticCacheCost,
		RoutingCost:       a.RoutingCost,
	}
}

// Add returns the component-wise sum of two cost breakdowns, treating a nil
// operand as zero. Returns nil only when both are nil.
func (bc *BifrostCost) Add(other *BifrostCost) *BifrostCost {
	if bc == nil {
		return other
	}
	if other == nil {
		return bc
	}
	return &BifrostCost{
		InputCost:             bc.InputCost + other.InputCost,
		InputCostDetails:      bc.InputCostDetails.add(other.InputCostDetails),
		OutputCost:            bc.OutputCost + other.OutputCost,
		OutputCostDetails:     bc.OutputCostDetails.add(other.OutputCostDetails),
		AdditionalCost:        bc.AdditionalCost + other.AdditionalCost,
		AdditionalCostDetails: bc.AdditionalCostDetails.add(other.AdditionalCostDetails),
		TotalCost:             bc.TotalCost + other.TotalCost,
	}
}

func (a *InputCostDetails) add(b *InputCostDetails) *InputCostDetails {
	if a == nil {
		return b
	}
	if b == nil {
		return a
	}
	return &InputCostDetails{
		TextCost:        a.TextCost + b.TextCost,
		AudioCost:       a.AudioCost + b.AudioCost,
		ImageCost:       a.ImageCost + b.ImageCost,
		CachedReadCost:  a.CachedReadCost + b.CachedReadCost,
		CachedWriteCost: a.CachedWriteCost + b.CachedWriteCost,
		RequestCost:     a.RequestCost + b.RequestCost,
	}
}

func (a *OutputCostDetails) add(b *OutputCostDetails) *OutputCostDetails {
	if a == nil {
		return b
	}
	if b == nil {
		return a
	}
	return &OutputCostDetails{
		TextCost:          a.TextCost + b.TextCost,
		AudioCost:         a.AudioCost + b.AudioCost,
		ImageCost:         a.ImageCost + b.ImageCost,
		ReasoningCost:     a.ReasoningCost + b.ReasoningCost,
		CitationCost:      a.CitationCost + b.CitationCost,
		SearchQueriesCost: a.SearchQueriesCost + b.SearchQueriesCost,
		AvatarCost:        a.AvatarCost + b.AvatarCost,
	}
}

func (a *AdditionalCostDetails) add(b *AdditionalCostDetails) *AdditionalCostDetails {
	if a == nil {
		return b
	}
	if b == nil {
		return a
	}
	return &AdditionalCostDetails{
		GuardrailCost:     a.GuardrailCost + b.GuardrailCost,
		MCPCost:           a.MCPCost + b.MCPCost,
		SemanticCacheCost: a.SemanticCacheCost + b.SemanticCacheCost,
		RoutingCost:       a.RoutingCost + b.RoutingCost,
	}
}

// xAI reports request cost as cost_in_usd_ticks, where TICKS_IN_USD_CENT = 100_000_000, so 1 USD = 1e10 ticks.
const usdTicksPerUSD = 1e10

// costFromUSDTicks converts a tick count to a cost object, nil for missing or non-positive ticks.
func costFromUSDTicks(ticks *int64) *BifrostCost {
	if ticks == nil || *ticks <= 0 {
		return nil
	}
	return &BifrostCost{TotalCost: float64(*ticks) / usdTicksPerUSD}
}

// NormalizeProviderCost derives the neutral Cost object from a provider-reported
// cost_in_usd_ticks so cost calculation only ever reads Cost. No-op when the
// provider already sent a cost or reported no ticks.
func (u *BifrostLLMUsage) NormalizeProviderCost() {
	if u == nil || u.Cost != nil {
		return
	}
	u.Cost = costFromUSDTicks(u.CostInUsdTicks)
}

// AddTokenCounts adds the token counters of other, details included, to u, for a total built from the
// generations of one response. Cost, tool usage and the cache-write breakdown are not summed.
func (u *BifrostLLMUsage) AddTokenCounts(other *BifrostLLMUsage) {
	if other == nil {
		return
	}
	u.PromptTokens += other.PromptTokens
	u.CompletionTokens += other.CompletionTokens
	u.TotalTokens += other.TotalTokens
	if d := other.PromptTokensDetails; d != nil {
		if u.PromptTokensDetails == nil {
			u.PromptTokensDetails = &ChatPromptTokensDetails{}
		}
		u.PromptTokensDetails.TextTokens += d.TextTokens
		u.PromptTokensDetails.AudioTokens += d.AudioTokens
		u.PromptTokensDetails.ImageTokens += d.ImageTokens
		u.PromptTokensDetails.CachedReadTokens += d.CachedReadTokens
		u.PromptTokensDetails.CachedWriteTokens += d.CachedWriteTokens
		u.PromptTokensDetails.StandardSpeechAudioTokens += d.StandardSpeechAudioTokens
		u.PromptTokensDetails.CustomSpeechAudioTokens += d.CustomSpeechAudioTokens
	}
	if d := other.CompletionTokensDetails; d != nil {
		if u.CompletionTokensDetails == nil {
			u.CompletionTokensDetails = &ChatCompletionTokensDetails{}
		}
		u.CompletionTokensDetails.TextTokens += d.TextTokens
		u.CompletionTokensDetails.AudioTokens += d.AudioTokens
		u.CompletionTokensDetails.ReasoningTokens += d.ReasoningTokens
		u.CompletionTokensDetails.AcceptedPredictionTokens += d.AcceptedPredictionTokens
		u.CompletionTokensDetails.RejectedPredictionTokens += d.RejectedPredictionTokens
		u.CompletionTokensDetails.StandardSpeechAudioTokens += d.StandardSpeechAudioTokens
		u.CompletionTokensDetails.CustomSpeechAudioTokens += d.CustomSpeechAudioTokens
	}
}

// DeepCopy returns a copy whose mutable pointer children are all cloned, so a
// caller can attach cost or edit any nested field without mutating a usage shared
// with the client-facing response. Returns nil for a nil receiver.
func (u *BifrostLLMUsage) DeepCopy() *BifrostLLMUsage {
	if u == nil {
		return nil
	}
	c := *u
	if u.Estimation != nil {
		e := *u.Estimation
		c.Estimation = &e
	}
	if u.PromptTokensDetails != nil {
		pd := *u.PromptTokensDetails
		if u.PromptTokensDetails.CachedWriteTokenDetails != nil {
			cw := *u.PromptTokensDetails.CachedWriteTokenDetails
			pd.CachedWriteTokenDetails = &cw
		}
		c.PromptTokensDetails = &pd
	}
	if u.CompletionTokensDetails != nil {
		cd := *u.CompletionTokensDetails
		cd.CitationTokens = copyIntPtr(u.CompletionTokensDetails.CitationTokens)
		cd.NumSearchQueries = copyIntPtr(u.CompletionTokensDetails.NumSearchQueries)
		cd.ImageTokens = copyIntPtr(u.CompletionTokensDetails.ImageTokens)
		c.CompletionTokensDetails = &cd
	}
	if u.SearchUnits != nil {
		su := *u.SearchUnits
		c.SearchUnits = &su
	}
	c.ToolUsage = u.ToolUsage.DeepCopy()
	c.Avatar = u.Avatar.DeepCopy()
	c.Cost = u.Cost.DeepCopy()
	if u.CostInUsdTicks != nil {
		t := *u.CostInUsdTicks
		c.CostInUsdTicks = &t
	}
	if u.Speed != nil {
		s := *u.Speed
		c.Speed = &s
	}
	c.StateTokens = copyIntPtr(u.StateTokens)
	c.StateTokensDropped = copyIntPtr(u.StateTokensDropped)
	if u.Truncated != nil {
		tr := *u.Truncated
		c.Truncated = &tr
	}
	if u.TruncatedQuestions != nil {
		c.TruncatedQuestions = append([]string(nil), u.TruncatedQuestions...)
	}
	if u.InferenceGeo != nil {
		g := *u.InferenceGeo
		c.InferenceGeo = &g
	}
	if u.ServerSideFallbackModel != nil {
		m := *u.ServerSideFallbackModel
		c.ServerSideFallbackModel = &m
	}
	return &c
}

// copyIntPtr returns an independent copy of an *int (nil-safe), for deep-copying
// the optional token-detail counters.
func copyIntPtr(p *int) *int {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

type SearchResult struct {
	Title       string  `json:"title"`
	URL         string  `json:"url"`
	Date        *string `json:"date,omitempty"`
	LastUpdated *string `json:"last_updated,omitempty"`
	Snippet     *string `json:"snippet,omitempty"`
	Source      *string `json:"source,omitempty"`
}

type VideoResult struct {
	URL             string   `json:"url"`
	ThumbnailURL    *string  `json:"thumbnail_url,omitempty"`
	ThumbnailWidth  *int     `json:"thumbnail_width,omitempty"`
	ThumbnailHeight *int     `json:"thumbnail_height,omitempty"`
	Duration        *float64 `json:"duration,omitempty"`
}
