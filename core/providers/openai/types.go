package openai

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"unsafe"

	"github.com/bytedance/sonic"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const MinMaxCompletionTokens = 16

const MinReasoningMaxTokens = 1 // Minimum max tokens for reasoning - used for estimation of effort level

const DefaultCompletionMaxTokens = 4096 // Only used for relative reasoning max token calculation - not passed in body by default

// REQUEST TYPES

// OpenAITextCompletionRequest represents an OpenAI text completion request
type OpenAITextCompletionRequest struct {
	Model  string                       `json:"model"`  // Required: Model to use
	Prompt *schemas.TextCompletionInput `json:"prompt"` // Required: String or array of strings

	schemas.TextCompletionParameters
	Stream *bool `json:"stream,omitempty"`

	// PromptCacheIsolationKey is the Fireworks completions field for cache isolation.
	PromptCacheIsolationKey *string `json:"prompt_cache_isolation_key,omitempty"`

	// Bifrost specific field (only parsed when converting from Provider -> Bifrost request)
	Fallbacks   []string               `json:"fallbacks,omitempty"`
	ExtraParams map[string]interface{} `json:"-"` // Optional: Extra parameters
}

// GetExtraParams implements the ExtraParamsGetter interface
func (req *OpenAITextCompletionRequest) GetExtraParams() map[string]interface{} {
	return req.ExtraParams
}

// SetExtraParams implements the ExtraParamsSetter interface
func (req *OpenAITextCompletionRequest) SetExtraParams(params map[string]interface{}) {
	req.ExtraParams = params
	req.TextCompletionParameters.ExtraParams = params
}

// IsStreamingRequested implements the StreamingRequest interface
func (req *OpenAITextCompletionRequest) IsStreamingRequested() bool {
	return req.Stream != nil && *req.Stream
}

type OpenAIEmbeddingInput struct {
	Text       *string
	Texts      []string
	Embedding  []int
	Embeddings [][]int
}

func (e *OpenAIEmbeddingInput) MarshalJSON() ([]byte, error) {
	// enforce one-of
	set := 0
	if e.Text != nil {
		set++
	}
	if e.Texts != nil {
		set++
	}
	if e.Embedding != nil {
		set++
	}
	if e.Embeddings != nil {
		set++
	}
	if set == 0 {
		return nil, fmt.Errorf("embedding input is empty")
	}
	if set > 1 {
		return nil, fmt.Errorf("embedding input must set exactly one of: text, texts, embedding, embeddings")
	}

	if e.Text != nil {
		return providerUtils.MarshalSorted(*e.Text)
	}
	if e.Texts != nil {
		return providerUtils.MarshalSorted(e.Texts)
	}
	if e.Embedding != nil {
		return providerUtils.MarshalSorted(e.Embedding)
	}
	if e.Embeddings != nil {
		return providerUtils.MarshalSorted(e.Embeddings)
	}

	return nil, fmt.Errorf("invalid embedding input")
}

func (e *OpenAIEmbeddingInput) UnmarshalJSON(data []byte) error {
	e.Text = nil
	e.Texts = nil
	e.Embedding = nil
	e.Embeddings = nil
	// Try string
	var s string
	if err := sonic.Unmarshal(data, &s); err == nil {
		e.Text = &s
		return nil
	}
	// Try []string
	var ss []string
	if err := sonic.Unmarshal(data, &ss); err == nil {
		e.Texts = ss
		return nil
	}
	// Try []int
	var i []int
	if err := sonic.Unmarshal(data, &i); err == nil {
		e.Embedding = i
		return nil
	}
	// Try [][]int
	var i2 [][]int
	if err := sonic.Unmarshal(data, &i2); err == nil {
		e.Embeddings = i2
		return nil
	}

	return fmt.Errorf("unsupported embedding input shape")
}

// OpenAIEmbeddingRequest represents an OpenAI embedding request
type OpenAIEmbeddingRequest struct {
	Model string                `json:"model"`
	Input *OpenAIEmbeddingInput `json:"input"` // Can be string or []string

	schemas.EmbeddingParameters

	// Bifrost specific field (only parsed when converting from Provider -> Bifrost request)
	Fallbacks   []string               `json:"fallbacks,omitempty"`
	ExtraParams map[string]interface{} `json:"-"` // Optional: Extra parameters
}

func (r *OpenAIEmbeddingRequest) GetExtraParams() map[string]interface{} {
	return r.ExtraParams
}

func (r *OpenAIEmbeddingRequest) SetExtraParams(params map[string]interface{}) {
	r.ExtraParams = params
	r.EmbeddingParameters.ExtraParams = params
}

// OpenAIDecisionRequest is the body of OpenAI's POST /v1/decisions, and of
// Bifrost's /openai/v1/decisions route. Its input is the shared decision
// input, whose text and message forms are OpenAI's; its questions are OpenAI's
// own, which take text only and have no criteria. A top-level field this type
// does not model is kept in ExtraParams, so a field a newer SDK sends reaches
// the provider rather than being dropped.
type OpenAIDecisionRequest struct {
	Model            string                   `json:"model"`
	Input            schemas.DecisionInput    `json:"input"`
	Questions        []OpenAIDecisionQuestion `json:"questions"`
	SafetyIdentifier *string                  `json:"safety_identifier,omitempty"`
	Fallbacks        []string                 `json:"fallbacks,omitempty"` // Bifrost routing only; never sent upstream
	ExtraParams      map[string]interface{}   `json:"-"`                   // native extensions, merged onto the wire under the passthrough flag

	PromptCacheKey     *string                     `json:"prompt_cache_key,omitempty"`
	PromptCacheOptions *schemas.PromptCacheOptions `json:"prompt_cache_options,omitempty"`
}

// OpenAIDecisionQuestion is one question of OpenAI's decisions request:
// instructions as text or as a list of text, image, and JSON parts, and, by
// type, choices or levels described in text. Unlike the shared question it
// has no criteria and no other structured values, so ToOpenAIDecisionRequest
// renders both as text.
type OpenAIDecisionQuestion struct {
	Type         schemas.DecisionType   `json:"type"`
	Name         *string                `json:"name,omitempty"`
	Instructions *schemas.DecisionText  `json:"instructions"`
	Choices      []OpenAIDecisionChoice `json:"choices,omitempty"`
	Levels       []OpenAIDecisionLevel  `json:"levels,omitempty"`

	unknown []string // fields sent that OpenAI's question does not define
}

// UnmarshalJSON decodes the question and records the fields OpenAI's question
// does not define (Typesafe's criteria, say), so the route can reject them by
// name rather than drop them unseen.
func (q *OpenAIDecisionQuestion) UnmarshalJSON(data []byte) error {
	type alias OpenAIDecisionQuestion
	if err := sonic.Unmarshal(data, (*alias)(q)); err != nil {
		return err
	}
	q.unknown = unknownJSONFields(data, "type", "name", "instructions", "choices", "levels")
	return nil
}

// OpenAIDecisionChoice is one option of a choice question: a string or boolean
// value and an optional text description.
type OpenAIDecisionChoice struct {
	Value       schemas.DecisionScalar `json:"value"`
	Description *string                `json:"description,omitempty"`

	unknown []string // fields sent that OpenAI's choice does not define
}

// UnmarshalJSON decodes the choice and records the fields OpenAI's choice does
// not define.
func (c *OpenAIDecisionChoice) UnmarshalJSON(data []byte) error {
	type alias OpenAIDecisionChoice
	if err := sonic.Unmarshal(data, (*alias)(c)); err != nil {
		return err
	}
	c.unknown = unknownJSONFields(data, "value", "description")
	return nil
}

// OpenAIDecisionLevel is one ordered level of a score question: a label and an
// optional text description.
type OpenAIDecisionLevel struct {
	Label       string  `json:"label"`
	Description *string `json:"description,omitempty"`

	unknown []string // fields sent that OpenAI's level does not define
}

// UnmarshalJSON decodes the level and records the fields OpenAI's level does
// not define.
func (l *OpenAIDecisionLevel) UnmarshalJSON(data []byte) error {
	type alias OpenAIDecisionLevel
	if err := sonic.Unmarshal(data, (*alias)(l)); err != nil {
		return err
	}
	l.unknown = unknownJSONFields(data, "label", "description")
	return nil
}

// unknownJSONFields returns the keys of a JSON object that are not among
// known, in the order sent.
func unknownJSONFields(data []byte, known ...string) []string {
	var unknown []string
	gjson.ParseBytes(data).ForEach(func(key, _ gjson.Result) bool {
		if !slices.Contains(known, key.String()) {
			unknown = append(unknown, key.String())
		}
		return true
	})
	return unknown
}

// openAIDecisionRequestKnownFields are the top-level keys OpenAIDecisionRequest
// models; any other key is kept in ExtraParams.
var openAIDecisionRequestKnownFields = map[string]bool{
	"model":             true,
	"input":             true,
	"questions":         true,
	"safety_identifier": true,
	"fallbacks":         true,

	"prompt_cache_key":     true,
	"prompt_cache_options": true,
}

// UnmarshalJSON decodes the modelled fields and keeps every other top-level
// field, compacted, in ExtraParams.
func (r *OpenAIDecisionRequest) UnmarshalJSON(data []byte) error {
	type alias OpenAIDecisionRequest
	if err := sonic.Unmarshal(data, (*alias)(r)); err != nil {
		return err
	}
	r.ExtraParams = nil
	gjson.ParseBytes(data).ForEach(func(key, value gjson.Result) bool {
		name := key.String()
		if openAIDecisionRequestKnownFields[name] {
			return true
		}
		if r.ExtraParams == nil {
			r.ExtraParams = make(map[string]interface{})
		}
		var compact bytes.Buffer
		if err := json.Compact(&compact, []byte(value.Raw)); err == nil {
			r.ExtraParams[name] = json.RawMessage(compact.Bytes())
		} else {
			r.ExtraParams[name] = json.RawMessage(value.Raw)
		}
		return true
	})
	return nil
}

// GetExtraParams implements providerUtils.RequestBodyWithExtraParams.
func (r *OpenAIDecisionRequest) GetExtraParams() map[string]interface{} {
	return r.ExtraParams
}

// OpenAIDecisionResponse is the body of a successful POST /v1/decisions
// response from OpenAI, its Decision object: it has no id. Answers are the
// shared decision answers, whose JSON is OpenAI's. It is decoded from OpenAI's
// reply; the /openai/v1/decisions route renders OpenAIDecisionRouteResponse
// instead.
type OpenAIDecisionResponse struct {
	Model   string                 `json:"model"`
	Answers []OpenAIDecisionAnswer `json:"answers"`
	Usage   *OpenAIDecisionUsage   `json:"usage,omitempty"`
}

// OpenAIDecisionRouteResponse is a normalized decision response on the
// /openai/v1/decisions route: the response itself (model, Laya's routing, and
// Bifrost's extra_fields, as on the other OpenAI routes), with only the fields
// OpenAI shapes differently replaced. It follows the chat route's
// openAIChatResponse, so a field added to BifrostDecisionResponse reaches this
// route without being copied here.
type OpenAIDecisionRouteResponse struct {
	*schemas.BifrostDecisionResponse
	// Answers replaces the shared answers so an unnamed one carries name null.
	Answers []OpenAIDecisionAnswer `json:"answers"`
	// Usage replaces Bifrost's usage with OpenAI's names and token details.
	Usage *OpenAIDecisionUsage `json:"usage,omitempty"`
}

// OpenAIDecisionAnswer is a decision answer on OpenAI's wire, where name is
// always present and null for an unnamed question. The shared answer omits an
// absent name, which is the normalized /v1/decisions shape.
type OpenAIDecisionAnswer struct {
	schemas.DecisionAnswer
}

// MarshalJSON writes the answer with name set to null when the question had
// none.
func (a OpenAIDecisionAnswer) MarshalJSON() ([]byte, error) {
	if a.Name != nil {
		return sonic.Marshal(a.DecisionAnswer)
	}
	type answer schemas.DecisionAnswer
	return sonic.Marshal(struct {
		Type schemas.DecisionType `json:"type"`
		Name *string              `json:"name"`
		answer
	}{Type: a.Type, answer: answer(a.DecisionAnswer)})
}

// OpenAIDecisionUsage is the token usage of a decisions response. The token
// details (cached input tokens among them) are OpenAI's and are kept both ways.
type OpenAIDecisionUsage struct {
	InputTokens         int                                    `json:"input_tokens"`
	InputTokensDetails  *schemas.ResponsesResponseInputTokens  `json:"input_tokens_details,omitempty"`
	OutputTokens        int                                    `json:"output_tokens"`
	OutputTokensDetails *schemas.ResponsesResponseOutputTokens `json:"output_tokens_details,omitempty"`
	TotalTokens         int                                    `json:"total_tokens"`

	// Laya-specific fields
	StateTokens        *int     `json:"state_tokens,omitempty"`
	StateTokensDropped *int     `json:"state_tokens_dropped,omitempty"`
	Truncated          *bool    `json:"truncated,omitempty"`
	TruncatedQuestions []string `json:"truncated_questions,omitempty"`
}

// ToBifrostLLMUsage converts the usage into Bifrost's shape, or nil. The token
// counts and details map as for a Responses usage.
func (u *OpenAIDecisionUsage) ToBifrostLLMUsage() *schemas.BifrostLLMUsage {
	if u == nil {
		return nil
	}
	usage := (&schemas.ResponsesResponseUsage{
		InputTokens:         u.InputTokens,
		InputTokensDetails:  u.InputTokensDetails,
		OutputTokens:        u.OutputTokens,
		OutputTokensDetails: u.OutputTokensDetails,
		TotalTokens:         u.TotalTokens,
	}).ToBifrostLLMUsage()
	usage.StateTokens = u.StateTokens
	usage.StateTokensDropped = u.StateTokensDropped
	usage.Truncated = u.Truncated
	usage.TruncatedQuestions = u.TruncatedQuestions
	return usage
}

// toOpenAIDecisionUsage converts Bifrost's usage into the decisions shape, or
// nil.
func toOpenAIDecisionUsage(u *schemas.BifrostLLMUsage) *OpenAIDecisionUsage {
	if u == nil {
		return nil
	}
	tokens := u.ToResponsesResponseUsage()
	return &OpenAIDecisionUsage{
		InputTokens:         tokens.InputTokens,
		InputTokensDetails:  tokens.InputTokensDetails,
		OutputTokens:        tokens.OutputTokens,
		OutputTokensDetails: tokens.OutputTokensDetails,
		TotalTokens:         tokens.TotalTokens,
		StateTokens:         u.StateTokens,
		StateTokensDropped:  u.StateTokensDropped,
		Truncated:           u.Truncated,
		TruncatedQuestions:  u.TruncatedQuestions,
	}
}

// OpenAIRerankRequest represents an OpenAI-compatible rerank request
type OpenAIRerankRequest struct {
	Model           string                   `json:"model"`
	Query           string                   `json:"query"`
	Documents       []schemas.RerankDocument `json:"documents"`
	TopN            *int                     `json:"top_n,omitempty"`
	MaxTokensPerDoc *int                     `json:"max_tokens_per_doc,omitempty"`
	Priority        *int                     `json:"priority,omitempty"`
	ExtraParams     map[string]interface{}   `json:"-"` // Optional: Extra parameters
}

func (r *OpenAIRerankRequest) GetExtraParams() map[string]interface{} {
	return r.ExtraParams
}

// OpenAIRerankResponse represents an OpenAI-compatible rerank response
type OpenAIRerankResponse struct {
	ID      string                       `json:"id"`
	Results []OpenAIRerankResponseResult `json:"results"`
	Data    []OpenAIRerankResponseResult `json:"data,omitempty"` // Voyage rerank returns ranked results under "data"
	Meta    *OpenAIRerankMeta            `json:"meta,omitempty"`
	Usage   *schemas.BifrostLLMUsage     `json:"usage,omitempty"`
}

// OpenAIRerankResponseResult represents a single ranked document in a rerank response
type OpenAIRerankResponseResult struct {
	Index          int             `json:"index"`
	RelevanceScore float64         `json:"relevance_score"`
	Document       json.RawMessage `json:"document,omitempty"`
}

// OpenAIRerankMeta captures Cohere-style rerank billing/token metadata
type OpenAIRerankMeta struct {
	BilledUnits *OpenAIRerankTokenUsage `json:"billed_units,omitempty"`
	Tokens      *OpenAIRerankTokenUsage `json:"tokens,omitempty"`
}

// OpenAIRerankTokenUsage represents token/billing counts reported by rerank upstreams
type OpenAIRerankTokenUsage struct {
	InputTokens  *int64 `json:"input_tokens,omitempty"`
	OutputTokens *int64 `json:"output_tokens,omitempty"`
	SearchUnits  *int64 `json:"search_units,omitempty"`
}

// OpenAIChatRequest represents an OpenAI chat completion request
type OpenAIChatRequest struct {
	Model    string          `json:"model"`
	Messages []OpenAIMessage `json:"messages"`

	schemas.ChatParameters
	Stream *bool `json:"stream,omitempty"`

	// PromptCacheIsolationKey is the Fireworks chat-completions field for cache isolation.
	PromptCacheIsolationKey *string `json:"prompt_cache_isolation_key,omitempty"`

	// NOTE: MaxCompletionTokens is a new replacement for max_tokens but some providers still use max_tokens.
	// This Field is populated only for such providers and is NOT to be used externally.
	MaxTokens *int `json:"max_tokens,omitempty"`

	// Provider is the originating provider, used for provider-specific marshalling
	// (e.g. preserving cache_control for OpenRouter). Not serialized to wire.
	Provider schemas.ModelProvider `json:"-"`

	// Bifrost specific field (only parsed when converting from Provider -> Bifrost request)
	Fallbacks   []string               `json:"fallbacks,omitempty"`
	ExtraParams map[string]interface{} `json:"-"` // Optional: Extra parameters
}

// GetExtraParams implements the ExtraParamsGetter interface
func (req *OpenAIChatRequest) GetExtraParams() map[string]interface{} {
	return req.ExtraParams
}

// SetExtraParams implements the ExtraParamsSetter interface
func (req *OpenAIChatRequest) SetExtraParams(params map[string]interface{}) {
	req.ExtraParams = params
	req.ChatParameters.ExtraParams = params
}

// OpenAIMessage represents an OpenAI message
type OpenAIMessage struct {
	Name    *string                     `json:"name,omitempty"` // for chat completions
	Role    schemas.ChatMessageRole     `json:"role,omitempty"`
	Content *schemas.ChatMessageContent `json:"content,omitempty"`

	// CacheControl is a breakpoint set on the message object itself, the shape
	// OpenAI-compatible SDKs send. Read on ingress only; outgoing messages carry
	// their markers on content blocks.
	CacheControl *schemas.CacheControl `json:"cache_control,omitempty"`

	// Embedded pointer structs - when non-nil, their exported fields are flattened into the top-level JSON object
	// IMPORTANT: Only one of the following can be non-nil at a time, otherwise the JSON marshalling will override the common fields
	*schemas.ChatToolMessage
	*OpenAIChatAssistantMessage
}

// OpenAIChatAssistantMessage represents an OpenAI chat assistant message
type OpenAIChatAssistantMessage struct {
	Refusal   *string `json:"refusal,omitempty"`
	Reasoning *string `json:"reasoning_content,omitempty"`

	// ReasoningAlias and ReasoningDetails capture the other two spellings callers use to
	// replay assistant reasoning: OpenRouter-style "reasoning" and "reasoning_details".
	//
	// ConvertBifrostMessagesToOpenAIMessages never populates them, so omitempty keeps them
	// off the wire; the one exception is ToOpenAIChatRequest setting signed or encrypted
	// ReasoningDetails for OpenRouter, which replays them upstream. Read them via ConvertOpenAIMessagesToBifrostMessages,
	// which folds them into the Bifrost schema.
	ReasoningAlias   *string                        `json:"reasoning,omitempty"`
	ReasoningDetails []schemas.ChatReasoningDetails `json:"reasoning_details,omitempty"`

	Annotations []schemas.ChatAssistantMessageAnnotation `json:"annotations,omitempty"`
	ToolCalls   []schemas.ChatAssistantMessageToolCall   `json:"tool_calls,omitempty"`
}

// MarshalJSON implements custom JSON marshalling for OpenAIChatRequest.
// It excludes the reasoning field and instead marshals reasoning_effort
// with the value of Reasoning.Effort if not nil.
// It also removes cache_control from messages, their content blocks, and tools.
func (req *OpenAIChatRequest) MarshalJSON() ([]byte, error) {
	if req == nil {
		return []byte("null"), nil
	}
	type Alias OpenAIChatRequest

	// OpenRouter forwards Anthropic-style cache_control breakpoints to the
	// underlying model, so we must preserve cache_control (on content blocks
	// and tools) when targeting OpenRouter. Everything else (citations,
	// file types, Anthropic server tools, Anthropic-only tool flags) is still
	// stripped — OpenRouter is otherwise an OpenAI-format endpoint.
	keepCacheControl := req.Provider == schemas.OpenRouter
	// Databricks needs a Gemini tool call's thoughtSignature replayed; no other target knows the field.
	keepThoughtSignature := req.Provider == schemas.Databricks

	// First pass: check if we need to modify any messages
	needsCopy := false
	for _, msg := range req.Messages {
		if hasFieldsToStripInChatMessage(msg, keepCacheControl, keepThoughtSignature) {
			needsCopy = true
			break
		}
	}

	// Process messages if needed
	var processedMessages []OpenAIMessage
	if needsCopy {
		processedMessages = make([]OpenAIMessage, len(req.Messages))
		for i, msg := range req.Messages {
			if !hasFieldsToStripInChatMessage(msg, keepCacheControl, keepThoughtSignature) {
				// No modification needed, use original
				processedMessages[i] = msg
				continue
			}

			// Copy message
			processedMessages[i] = msg

			// Strip the Bifrost-extension citation text from assistant annotations and
			// the Anthropic cache_control marker from tool_calls entries (kept for OpenRouter,
			// like the block and tool markers above).
			if msg.OpenAIChatAssistantMessage != nil {
				needsAnnotationStrip := false
				for _, annotation := range msg.OpenAIChatAssistantMessage.Annotations {
					if annotation.URLCitation.Text != nil {
						needsAnnotationStrip = true
						break
					}
				}
				needsToolCallStrip := false
				for _, toolCall := range msg.OpenAIChatAssistantMessage.ToolCalls {
					if (toolCall.CacheControl != nil && !keepCacheControl) || (toolCall.ThoughtSignature != nil && !keepThoughtSignature) {
						needsToolCallStrip = true
						break
					}
				}
				if needsAnnotationStrip || needsToolCallStrip {
					assistantCopy := *msg.OpenAIChatAssistantMessage
					if needsAnnotationStrip {
						assistantCopy.Annotations = make([]schemas.ChatAssistantMessageAnnotation, len(msg.OpenAIChatAssistantMessage.Annotations))
						for j, annotation := range msg.OpenAIChatAssistantMessage.Annotations {
							annotationCopy := annotation
							annotationCopy.URLCitation.Text = nil
							assistantCopy.Annotations[j] = annotationCopy
						}
					}
					if needsToolCallStrip {
						assistantCopy.ToolCalls = slices.Clone(msg.OpenAIChatAssistantMessage.ToolCalls)
						for j := range assistantCopy.ToolCalls {
							if !keepCacheControl {
								assistantCopy.ToolCalls[j].CacheControl = nil
							}
							if !keepThoughtSignature {
								assistantCopy.ToolCalls[j].ThoughtSignature = nil
							}
						}
					}
					processedMessages[i].OpenAIChatAssistantMessage = &assistantCopy
				}
			}

			// Strip CacheControl and FileType from content blocks if needed
			if msg.Content != nil && msg.Content.ContentBlocks != nil {
				contentCopy := *msg.Content
				contentCopy.ContentBlocks = make([]schemas.ChatContentBlock, 0, len(msg.Content.ContentBlocks))
				dropEmptyTextFiles := chatEmptyTextFilesToDrop(msg.Content.ContentBlocks)
				for _, block := range msg.Content.ContentBlocks {
					if dropEmptyTextFiles && isEmptyChatTextFile(block.File) {
						continue
					}
					block = openAIChatFileContentBlock(block)
					stripBlockCacheControl := block.CacheControl != nil && !keepCacheControl
					needsBlockCopy := stripBlockCacheControl || block.Citations != nil || (block.File != nil && (block.File.FileURL != nil || fileNeedsWireRewrite(block.File.FileData, block.File.Filename, block.File.FileType)))
					if needsBlockCopy {
						blockCopy := block
						if stripBlockCacheControl {
							blockCopy.CacheControl = nil
						}
						blockCopy.Citations = nil
						// Strip file_type: it is a Bifrost extension, not part of any
						// OpenAI-shaped wire format. file_url is deliberately NOT stripped.
						// Dropping it produced {"type":"file","file":{}} and an upstream
						// complaint about a missing file_id, hiding the fact that a source
						// was discarded. Providers that cannot take a URL now say so by
						// name, and any OpenAI-compatible endpoint that does accept one
						// keeps working without a Bifrost change.
						// Fold it into file_data first: the wire has nowhere else to carry
						// the media type, and bare base64 or a nameless inline file is rejected (openAIWireFile).
						if blockCopy.File != nil && fileNeedsWireRewrite(blockCopy.File.FileData, blockCopy.File.Filename, blockCopy.File.FileType) {
							fileCopy := *blockCopy.File
							fileCopy.FileData, fileCopy.Filename = openAIWireFile(fileCopy.FileData, fileCopy.Filename, fileCopy.FileType)
							fileCopy.FileType = nil
							blockCopy.File = &fileCopy
						}
						contentCopy.ContentBlocks = append(contentCopy.ContentBlocks, blockCopy)
					} else {
						contentCopy.ContentBlocks = append(contentCopy.ContentBlocks, block)
					}
				}
				processedMessages[i].Content = &contentCopy
			}
		}
	} else {
		processedMessages = req.Messages
	}

	// Process tools if needed.
	// On outbound to OpenAI we need to:
	//   (a) Strip CacheControl (Anthropic-only, existing behavior).
	//   (b) Drop Anthropic server tools entirely (Function == nil && Custom == nil);
	//       OpenAI won't accept web_search_20260209 etc.
	//   (c) Strip Anthropic-native per-tool flags (DeferLoading, AllowedCallers,
	//       InputExamples, EagerInputStreaming) when they're set on function tools.
	var processedTools []schemas.ChatTool
	if len(req.Tools) > 0 {
		needsToolChange := false
		for _, tool := range req.Tools {
			stripToolCacheControl := tool.CacheControl != nil && !keepCacheControl
			if stripToolCacheControl || isAnthropicServerToolShape(tool) || hasAnthropicOnlyToolFlags(tool) {
				needsToolChange = true
				break
			}
		}

		if needsToolChange {
			processedTools = make([]schemas.ChatTool, 0, len(req.Tools))
			for _, tool := range req.Tools {
				// Drop Anthropic server tools (no function/custom payload).
				// OpenAI would reject the request if we forwarded them.
				if isAnthropicServerToolShape(tool) {
					continue
				}
				stripToolCacheControl := tool.CacheControl != nil && !keepCacheControl
				if !stripToolCacheControl && !hasAnthropicOnlyToolFlags(tool) {
					processedTools = append(processedTools, tool)
					continue
				}
				toolCopy := tool
				if stripToolCacheControl {
					toolCopy.CacheControl = nil
				}
				toolCopy.DeferLoading = nil
				toolCopy.AllowedCallers = nil
				toolCopy.InputExamples = nil
				toolCopy.EagerInputStreaming = nil
				processedTools = append(processedTools, toolCopy)
			}
		} else {
			processedTools = req.Tools
		}
	} else {
		processedTools = req.Tools
	}

	// Aux struct:
	// - Alias embeds all original fields
	// - Messages shadows the embedded Messages field to use processed messages
	// - Tools shadows the embedded Tools field to use processed tools
	// - Reasoning shadows the embedded ChatParameters.Reasoning
	//   so that "reasoning" is not emitted
	// - ReasoningEffort is emitted as "reasoning_effort"
	aux := struct {
		*Alias
		// Shadow the embedded "messages" field to use processed messages
		Messages []OpenAIMessage `json:"messages"`
		// Shadow the embedded "tools" field to use processed tools
		Tools []schemas.ChatTool `json:"tools,omitempty"`
		// Shadow the embedded "reasoning" field and omit it
		Reasoning       *schemas.ChatReasoning `json:"reasoning,omitempty"`
		ReasoningEffort *string                `json:"reasoning_effort,omitempty"`
		// Shadow the embedded "web_search_options" field to strip the Bifrost-extension filters
		WebSearchOptions *schemas.ChatWebSearchOptions `json:"web_search_options,omitempty"`
	}{
		Alias:    (*Alias)(req),
		Messages: processedMessages,
		Tools:    processedTools,
	}

	// DO NOT set aux.Reasoning → it stays nil and is omitted via omitempty, and also due to double reference to the same json field.

	if req.Reasoning != nil && req.Reasoning.Effort != nil {
		aux.ReasoningEffort = req.Reasoning.Effort
	}

	if req.ChatParameters.WebSearchOptions != nil {
		aux.WebSearchOptions = req.ChatParameters.WebSearchOptions
		if aux.WebSearchOptions.Filters != nil {
			optionsCopy := *req.ChatParameters.WebSearchOptions
			optionsCopy.Filters = nil
			aux.WebSearchOptions = &optionsCopy
		}
	}

	return providerUtils.MarshalSorted(aux)
}

// UnmarshalJSON implements custom JSON unmarshalling for OpenAIChatRequest.
// This is needed because ChatParameters has a custom UnmarshalJSON method,
// which would otherwise "hijack" the unmarshalling and ignore the other fields
// (Model, Messages, Stream, MaxTokens, Fallbacks).
func (req *OpenAIChatRequest) UnmarshalJSON(data []byte) error {
	// Unmarshal the request-specific fields directly
	type baseFields struct {
		Model                   string          `json:"model"`
		Messages                []OpenAIMessage `json:"messages"`
		Stream                  *bool           `json:"stream,omitempty"`
		MaxTokens               *int            `json:"max_tokens,omitempty"`
		PromptCacheIsolationKey *string         `json:"prompt_cache_isolation_key,omitempty"`
		Fallbacks               []string        `json:"fallbacks,omitempty"`
	}
	var base baseFields
	if err := sonic.Unmarshal(data, &base); err != nil {
		return err
	}
	req.Model = base.Model
	req.Messages = base.Messages
	req.Stream = base.Stream
	req.MaxTokens = base.MaxTokens
	req.PromptCacheIsolationKey = base.PromptCacheIsolationKey
	req.Fallbacks = base.Fallbacks

	// Unmarshal ChatParameters (which has its own custom unmarshaller)
	var params schemas.ChatParameters
	if err := sonic.Unmarshal(data, &params); err != nil {
		return err
	}
	req.ChatParameters = params

	return nil
}

// openAIChatRequestKnownFields are the top-level keys OpenAIChatRequest decodes,
// read from its JSON tags so a field added to the type is never taken for an
// unknown one, plus the reasoning_* shorthands ChatParameters accepts and
// Bifrost's own extra_params wrapper.
var openAIChatRequestKnownFields = func() map[string]bool {
	known := map[string]bool{
		"reasoning_effort":     true,
		"reasoning_max_tokens": true,
		"reasoning_display":    true,
		"extra_params":         true,
	}
	addJSONFieldNames(reflect.TypeOf(OpenAIChatRequest{}), known)
	return known
}()

// openAIChatRequestKnownFieldsFolded holds the known names lowercased. sonic, like
// encoding/json, matches a key to a field case-insensitively, so "Messages" is decoded
// and must not also be forwarded as an unknown field.
var openAIChatRequestKnownFieldsFolded = func() map[string]bool {
	folded := make(map[string]bool, len(openAIChatRequestKnownFields))
	for name := range openAIChatRequestKnownFields {
		folded[strings.ToLower(name)] = true
	}
	return folded
}()

// isKnownOpenAIChatRequestField reports whether the decoder takes name: an exact match,
// else an ASCII case-folded one, lowered into a stack buffer so the lookup does not allocate.
func isKnownOpenAIChatRequestField(name string) bool {
	if openAIChatRequestKnownFields[name] {
		return true
	}
	var buf [64]byte
	if len(name) > len(buf) {
		return openAIChatRequestKnownFieldsFolded[strings.ToLower(name)]
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if 'A' <= c && c <= 'Z' {
			c += 'a' - 'A'
		}
		buf[i] = c
	}
	return openAIChatRequestKnownFieldsFolded[string(buf[:len(name)])]
}

// addJSONFieldNames adds the JSON names of t's fields to names, descending
// into untagged embedded structs as encoding/json does.
func addJSONFieldNames(t reflect.Type, names map[string]bool) {
	for i := 0; i < t.NumField(); i++ {
		field := t.Field(i)
		tag := field.Tag.Get("json")
		if tag == "-" {
			continue
		}
		name, _, _ := strings.Cut(tag, ",")
		if field.Anonymous && name == "" && field.Type.Kind() == reflect.Struct {
			addJSONFieldNames(field.Type, names)
			continue
		}
		if !field.IsExported() {
			continue
		}
		if name == "" {
			name = field.Name
		}
		names[name] = true
	}
}

// OpenAIChatRequestUnknownFields returns the top-level fields of a chat body
// that OpenAIChatRequest does not decode, each compacted, or nil when there are
// none. A body with only known fields costs a scan and no allocation: the body
// is read in place and only the fields kept are copied out of it.
func OpenAIChatRequestUnknownFields(data []byte) map[string]interface{} {
	if len(data) == 0 {
		return nil
	}
	var unknown map[string]interface{}
	gjson.Parse(unsafe.String(unsafe.SliceData(data), len(data))).ForEach(func(key, value gjson.Result) bool {
		name := key.String()
		if isKnownOpenAIChatRequestField(name) {
			return true
		}
		if unknown == nil {
			unknown = make(map[string]interface{})
		}
		var compact bytes.Buffer
		if err := json.Compact(&compact, []byte(value.Raw)); err == nil {
			unknown[strings.Clone(name)] = json.RawMessage(compact.Bytes())
		} else {
			unknown[strings.Clone(name)] = json.RawMessage(value.Raw)
		}
		return true
	})
	return unknown
}

// IsStreamingRequested implements the StreamingRequest interface
func (req *OpenAIChatRequest) IsStreamingRequested() bool {
	return req.Stream != nil && *req.Stream
}

// OpenAIResponsesRequestInput is a union of string and array of responses messages
type OpenAIResponsesRequestInput struct {
	OpenAIResponsesRequestInputStr   *string
	OpenAIResponsesRequestInputArray []schemas.ResponsesMessage
}

// UnmarshalJSON unmarshals the responses request input
func (r *OpenAIResponsesRequestInput) UnmarshalJSON(data []byte) error {
	var str string
	if err := sonic.Unmarshal(data, &str); err == nil {
		r.OpenAIResponsesRequestInputStr = &str
		r.OpenAIResponsesRequestInputArray = nil
		return nil
	}
	var array []schemas.ResponsesMessage
	if err := sonic.Unmarshal(data, &array); err == nil {
		r.OpenAIResponsesRequestInputStr = nil
		r.OpenAIResponsesRequestInputArray = array
		return nil
	}
	return fmt.Errorf("openai responses request input is neither a string nor an array of responses messages")
}

// MarshalJSON implements custom JSON marshalling for OpenAIResponsesRequestInput
func (r *OpenAIResponsesRequestInput) MarshalJSON() ([]byte, error) {
	if r.OpenAIResponsesRequestInputStr != nil {
		return providerUtils.MarshalSorted(*r.OpenAIResponsesRequestInputStr)
	}
	if r.OpenAIResponsesRequestInputArray != nil {
		// First pass: check if we need to modify anything
		needsCopy := false
		for _, msg := range r.OpenAIResponsesRequestInputArray {
			if hasFieldsToStripInResponsesMessage(msg) {
				needsCopy = true
				break
			}
		}

		// If no CacheControl found anywhere, marshal as-is
		if !needsCopy {
			data, err := providerUtils.MarshalSorted(r.OpenAIResponsesRequestInputArray)
			if err != nil {
				return nil, err
			}
			return stripCompactionItemSummary(data, r.OpenAIResponsesRequestInputArray), nil
		}

		// Only copy messages that have CacheControl
		messagesCopy := make([]schemas.ResponsesMessage, len(r.OpenAIResponsesRequestInputArray))
		for i, msg := range r.OpenAIResponsesRequestInputArray {
			if !hasFieldsToStripInResponsesMessage(msg) {
				// No modification needed, use original
				messagesCopy[i] = msg
				continue
			}

			// Copy only this message
			messagesCopy[i] = msg
			// Strip message-level CacheControl (used by Anthropic for function_call/function_call_output)
			messagesCopy[i].CacheControl = nil

			// Strip CacheControl, FileType, and filter unsupported citation types from content blocks if needed
			if msg.Content != nil && msg.Content.ContentBlocks != nil {
				contentCopy := *msg.Content
				contentCopy.ContentBlocks = make([]schemas.ResponsesMessageContentBlock, 0, len(msg.Content.ContentBlocks))
				hasContentModification := false
				dropEmptyTextFiles := responsesEmptyTextFilesToDrop(msg.Content.ContentBlocks)
				for _, block := range msg.Content.ContentBlocks {
					// Skip rendered_content blocks entirely - OpenAI doesn't support them
					if block.Type == schemas.ResponsesOutputMessageContentTypeRenderedContent {
						hasContentModification = true
						continue
					}
					// An empty text document has nothing to send, and its empty data URL is rejected.
					if dropEmptyTextFiles && isEmptyResponsesTextFile(&block) {
						hasContentModification = true
						continue
					}
					if rewritten, changed := openAIResponsesFileContentBlock(block); changed {
						block = rewritten
						hasContentModification = true
					}

					needsBlockCopy := block.CacheControl != nil || block.Citations != nil || block.MediaResolution != nil || block.VideoMetadata != nil || (block.ResponsesInputMessageContentBlockFile != nil && fileNeedsWireRewrite(block.ResponsesInputMessageContentBlockFile.FileData, block.ResponsesInputMessageContentBlockFile.Filename, block.ResponsesInputMessageContentBlockFile.FileType)) || (block.ResponsesOutputMessageContentText != nil && len(block.ResponsesOutputMessageContentText.Annotations) > 0)
					if needsBlockCopy {
						hasContentModification = true
						blockCopy := block
						blockCopy.CacheControl = nil
						blockCopy.Citations = nil
						blockCopy.MediaResolution = nil
						blockCopy.VideoMetadata = nil

						// Filter out unsupported citation types from annotations
						if blockCopy.ResponsesOutputMessageContentText != nil && len(blockCopy.ResponsesOutputMessageContentText.Annotations) > 0 {
							textCopy := *blockCopy.ResponsesOutputMessageContentText
							filteredAnnotations := filterSupportedAnnotations(textCopy.Annotations)
							if len(filteredAnnotations) > 0 {
								textCopy.Annotations = filteredAnnotations
								blockCopy.ResponsesOutputMessageContentText = &textCopy
							} else {
								// If no supported annotations remain, remove the annotations array
								textCopy.Annotations = nil
								blockCopy.ResponsesOutputMessageContentText = &textCopy
							}
						}

						// Strip FileType from file block
						// Fold it into file_data first: the wire has nowhere else to carry
						// the media type, and bare base64 or a nameless inline file is rejected (openAIWireFile).
						if blockCopy.ResponsesInputMessageContentBlockFile != nil && fileNeedsWireRewrite(blockCopy.ResponsesInputMessageContentBlockFile.FileData, blockCopy.ResponsesInputMessageContentBlockFile.Filename, blockCopy.ResponsesInputMessageContentBlockFile.FileType) {
							fileCopy := *blockCopy.ResponsesInputMessageContentBlockFile
							fileCopy.FileData, fileCopy.Filename = openAIWireFile(fileCopy.FileData, fileCopy.Filename, fileCopy.FileType)
							fileCopy.FileType = nil
							blockCopy.ResponsesInputMessageContentBlockFile = &fileCopy
						}
						contentCopy.ContentBlocks = append(contentCopy.ContentBlocks, blockCopy)
					} else {
						contentCopy.ContentBlocks = append(contentCopy.ContentBlocks, block)
					}
				}
				if hasContentModification {
					messagesCopy[i].Content = &contentCopy
				}
			}

			// Strip unsupported fields from tool message
			if msg.ResponsesToolMessage != nil {
				toolMsgCopy := *msg.ResponsesToolMessage
				toolMsgModified := false

				// Strip unsupported fields from web search sources
				if msg.ResponsesToolMessage.Action != nil && msg.ResponsesToolMessage.Action.ResponsesWebSearchToolCallAction != nil {
					sources := msg.ResponsesToolMessage.Action.ResponsesWebSearchToolCallAction.Sources
					if len(sources) > 0 {
						needsSourceCopy := false
						for _, source := range sources {
							if source.Title != nil || source.EncryptedContent != nil || source.PageAge != nil {
								needsSourceCopy = true
								break
							}
						}

						if needsSourceCopy {
							actionCopy := *msg.ResponsesToolMessage.Action
							webSearchActionCopy := *msg.ResponsesToolMessage.Action.ResponsesWebSearchToolCallAction
							strippedSources := make([]schemas.ResponsesWebSearchToolCallActionSearchSource, len(sources))
							for j, source := range sources {
								// Only keep Type, URL and Name for OpenAI; Name identifies
								// specialized API sources (type "api") that carry no URL.
								strippedSources[j] = schemas.ResponsesWebSearchToolCallActionSearchSource{
									Type: source.Type,
									URL:  source.URL,
									Name: source.Name,
									// Title, EncryptedContent, and PageAge are omitted
								}
							}
							webSearchActionCopy.Sources = strippedSources
							actionCopy.ResponsesWebSearchToolCallAction = &webSearchActionCopy
							toolMsgCopy.Action = &actionCopy
							toolMsgModified = true
						}
					}
				}

				// Collapse text-only tool output blocks into a single string.
				// OpenAI's Responses API defines function_call_output.output as
				// a string; Anthropic's multi-turn tool_result content arrives
				// as an array of content blocks and has to be flattened here.
				// Strict upstream implementations (e.g. Ollama Cloud) return a
				// 400 otherwise.
				// tool_reference is Anthropic-only; OpenAI has no block for it.
				var outputBlocks []schemas.ResponsesMessageContentBlock
				hadToolReferences := false
				if msg.ResponsesToolMessage.Output != nil {
					outputBlocks, hadToolReferences = withoutToolReferenceBlocks(msg.ResponsesToolMessage.Output.ResponsesFunctionToolCallOutputBlocks)
				}
				// Custom documents become text before the flatten check below.
				outputBlocks, rewroteFileContent := rewriteResponsesFileContentBlocks(outputBlocks)
				if hadToolReferences && len(outputBlocks) == 0 {
					empty := ""
					outputCopy := *msg.ResponsesToolMessage.Output
					outputCopy.ResponsesToolCallOutputStr = &empty
					outputCopy.ResponsesFunctionToolCallOutputBlocks = nil
					toolMsgCopy.Output = &outputCopy
					toolMsgModified = true
				} else if outputBlocks != nil && isFunctionCallOutputBlocksFlattenable(outputBlocks) {
					flattened := flattenFunctionCallOutputBlocks(outputBlocks)
					outputCopy := *msg.ResponsesToolMessage.Output
					outputCopy.ResponsesToolCallOutputStr = &flattened
					outputCopy.ResponsesFunctionToolCallOutputBlocks = nil
					toolMsgCopy.Output = &outputCopy
					toolMsgModified = true
				} else if outputBlocks != nil {
					// Strip CacheControl and FileType from tool message output blocks if needed
					hasToolModification := hadToolReferences || rewroteFileContent
					for _, block := range outputBlocks {
						if block.CacheControl != nil || block.Citations != nil || block.MediaResolution != nil || block.VideoMetadata != nil || responsesBlockHasFileContent(&block) || (block.ResponsesInputMessageContentBlockFile != nil && fileNeedsWireRewrite(block.ResponsesInputMessageContentBlockFile.FileData, block.ResponsesInputMessageContentBlockFile.Filename, block.ResponsesInputMessageContentBlockFile.FileType)) {
							hasToolModification = true
							break
						}
					}

					if hasToolModification {
						outputCopy := *msg.ResponsesToolMessage.Output
						outputCopy.ResponsesFunctionToolCallOutputBlocks = make([]schemas.ResponsesMessageContentBlock, len(outputBlocks))
						for j, block := range outputBlocks {
							needsBlockCopy := block.CacheControl != nil || block.Citations != nil || block.MediaResolution != nil || block.VideoMetadata != nil || (block.ResponsesInputMessageContentBlockFile != nil && fileNeedsWireRewrite(block.ResponsesInputMessageContentBlockFile.FileData, block.ResponsesInputMessageContentBlockFile.Filename, block.ResponsesInputMessageContentBlockFile.FileType))
							if needsBlockCopy {
								blockCopy := block
								blockCopy.CacheControl = nil
								blockCopy.Citations = nil
								blockCopy.MediaResolution = nil
								blockCopy.VideoMetadata = nil
								// Strip FileType from file block, folding it into file_data first as for input
								// messages: bare base64 or a nameless inline file is rejected (openAIWireFile).
								if blockCopy.ResponsesInputMessageContentBlockFile != nil && fileNeedsWireRewrite(blockCopy.ResponsesInputMessageContentBlockFile.FileData, blockCopy.ResponsesInputMessageContentBlockFile.Filename, blockCopy.ResponsesInputMessageContentBlockFile.FileType) {
									fileCopy := *blockCopy.ResponsesInputMessageContentBlockFile
									fileCopy.FileData, fileCopy.Filename = openAIWireFile(fileCopy.FileData, fileCopy.Filename, fileCopy.FileType)
									fileCopy.FileType = nil
									blockCopy.ResponsesInputMessageContentBlockFile = &fileCopy
								}
								outputCopy.ResponsesFunctionToolCallOutputBlocks[j] = blockCopy
							} else {
								outputCopy.ResponsesFunctionToolCallOutputBlocks[j] = block
							}
						}
						toolMsgCopy.Output = &outputCopy
						toolMsgModified = true
					}
				}

				if toolMsgModified {
					messagesCopy[i].ResponsesToolMessage = &toolMsgCopy
				}
			}
		}
		data, err := providerUtils.MarshalSorted(messagesCopy)
		if err != nil {
			return nil, err
		}
		return stripCompactionItemSummary(data, messagesCopy), nil
	}
	return providerUtils.MarshalSorted(nil)
}

// stripCompactionItemSummary removes the "summary" field from compaction input items.
// OpenAI's Responses API rejects "summary" on a compaction item ("Unknown parameter:
// input[N].summary"). Bifrost has no first-class compaction item model, so the item's
// encrypted_content rides the embedded *ResponsesReasoning, whose (no-omitempty) Summary
// re-injects "summary": null. Reasoning items legitimately carry summary and are left intact.
func stripCompactionItemSummary(data []byte, items []schemas.ResponsesMessage) []byte {
	// Each item's summary is dropped from that item's own JSON and the array is written
	// back once. Deleting "<i>.summary" through the whole array would reserialise it per
	// compaction item, making this O(items x payload).
	// Pinned by TestStripCompactionItemSummary_AllocationScaling.
	parsed := gjson.ParseBytes(data)
	if !parsed.IsArray() {
		return data
	}

	var rebuilt [][]byte
	changed := false
	index := 0
	parsed.ForEach(func(_, element gjson.Result) bool {
		raw := []byte(element.Raw)
		if index < len(items) {
			if msg := items[index]; msg.Type != nil && *msg.Type == schemas.ResponsesMessageTypeCompaction {
				if updated, err := sjson.DeleteBytes(raw, "summary"); err == nil {
					raw = updated
					changed = true
				}
			}
		}
		rebuilt = append(rebuilt, raw)
		index++
		return true
	})
	if !changed {
		return data
	}

	var joined bytes.Buffer
	joined.Grow(len(data))
	joined.WriteByte('[')
	for i, element := range rebuilt {
		if i > 0 {
			joined.WriteByte(',')
		}
		joined.Write(element)
	}
	joined.WriteByte(']')
	return joined.Bytes()
}

// Helper function to check if a chat message has any CacheControl fields or FileType in file blocks
// isAnthropicServerToolShape reports whether the tool carries the Anthropic
// server-tool shape (Function and Custom both nil). On outbound to OpenAI,
// these must be dropped — OpenAI doesn't accept tool types like
// web_search_20260209, computer_20251124, mcp_toolset, etc.
func isAnthropicServerToolShape(t schemas.ChatTool) bool {
	return t.Function == nil && t.Custom == nil
}

// hasAnthropicOnlyToolFlags reports whether the tool carries any of the
// Anthropic-native flags that OpenAI would reject (DeferLoading,
// AllowedCallers, InputExamples, EagerInputStreaming). Strip these when
// forwarding to OpenAI.
func hasAnthropicOnlyToolFlags(t schemas.ChatTool) bool {
	return t.DeferLoading != nil ||
		len(t.AllowedCallers) > 0 ||
		len(t.InputExamples) > 0 ||
		t.EagerInputStreaming != nil
}

// hasAnthropicOnlyResponsesToolFlags is the ResponsesTool-typed parallel of
// hasAnthropicOnlyToolFlags. The four flags were promoted onto ResponsesTool
// in core/schemas/responses.go for the Anthropic-via-Responses path; the
// OpenAI Responses serializer must strip them so they don't leak to OpenAI
// and trigger a 400 on unknown fields. Two exceptions: defer_loading when
// keepDeferLoading is set (OpenAI's own tool search reads it on functions and
// MCP tools), and allowed_callers, which OpenAI also has on some tool types.
func hasAnthropicOnlyResponsesToolFlags(t schemas.ResponsesTool, keepDeferLoading bool) bool {
	return (t.DeferLoading != nil && !keepDeferLoading) ||
		responsesToolCallersNeedRewrite(t) ||
		len(t.InputExamples) > 0 ||
		t.EagerInputStreaming != nil ||
		(t.ResponsesToolCodeInterpreter != nil && t.ResponsesToolCodeInterpreter.Version != nil) ||
		(t.ResponsesToolWebSearch != nil && t.ResponsesToolWebSearch.Version != nil) ||
		hasAnthropicMCPToolsetConfig(t)
}

// hasAnthropicMCPToolsetConfig reports whether an MCP tool carries the Anthropic mcp_toolset
// configuration (default_config / tool_configs), which OpenAI's mcp tool does not accept.
func hasAnthropicMCPToolsetConfig(t schemas.ResponsesTool) bool {
	return t.ResponsesToolMCP != nil && (t.ResponsesToolMCP.DefaultConfig != nil || len(t.ResponsesToolMCP.ToolConfigs) > 0)
}

// responsesToolCallersNeedRewrite reports whether allowed_callers has to change
// before the tool goes to OpenAI — either stripped or translated.
func responsesToolCallersNeedRewrite(t schemas.ResponsesTool) bool {
	if len(t.AllowedCallers) == 0 {
		return false
	}
	if !responsesToolSupportsAllowedCallers(t.Type) {
		return true
	}
	mapped := openAIAllowedCallers(t.AllowedCallers)
	if len(mapped) != len(t.AllowedCallers) {
		return true
	}
	for i := range mapped {
		if mapped[i] != t.AllowedCallers[i] {
			return true
		}
	}
	return false
}

// openAIAllowedCallers translates caller values into OpenAI's vocabulary. Anthropic
// names the sandbox caller by code execution tool version (code_execution_20260120
// and friends); OpenAI calls the same context "programmatic". Values it does not
// recognize pass through so OpenAI still rejects typos.
func openAIAllowedCallers(callers []string) []string {
	mapped := make([]string, 0, len(callers))
	seen := make(map[string]bool, len(callers))
	for _, caller := range callers {
		if strings.HasPrefix(caller, schemas.ResponsesToolCallerCodeExecutionPrefix) {
			caller = schemas.ResponsesToolCallerProgrammatic
		}
		if seen[caller] {
			continue
		}
		seen[caller] = true
		mapped = append(mapped, caller)
	}
	return mapped
}

// responsesToolSupportsAllowedCallers reports whether OpenAI's Responses API accepts
// allowed_callers on this tool type; OpenAI validates the values itself. Not
// namespace — it carries callers on its nested tools, not on itself.
func responsesToolSupportsAllowedCallers(t schemas.ResponsesToolType) bool {
	switch t {
	case schemas.ResponsesToolTypeFunction,
		schemas.ResponsesToolTypeCustom,
		schemas.ResponsesToolTypeShell,
		schemas.ResponsesToolTypeApplyPatch,
		schemas.ResponsesToolTypeMCP,
		schemas.ResponsesToolTypeCodeInterpreter:
		return true
	default:
		return false
	}
}

// isAnthropicOnlyResponsesToolType reports whether the tool type exists only
// in Anthropic's taxonomy and is not part of OpenAI's Responses API Tool union
// (per OpenAI's OpenAPI spec component.schemas.Tool, which enumerates function,
// file_search, computer[_use_preview], web_search[_preview], mcp,
// code_interpreter, image_generation, local_shell, shell, custom, tool_search, and
// related shell/namespace/apply_patch variants). Forwarding web_fetch or
// memory to OpenAI guarantees a 400 on schema discriminator validation, so
// these get dropped in the Responses→OpenAI serializer — mirroring the Chat
// path's isAnthropicServerToolShape drop behavior for schema parity across
// both endpoints.
func isAnthropicOnlyResponsesToolType(t schemas.ResponsesTool) bool {
	return t.Type == schemas.ResponsesToolTypeWebFetch ||
		t.Type == schemas.ResponsesToolTypeMemory
}

func hasFieldsToStripInChatMessage(msg OpenAIMessage, keepCacheControl, keepThoughtSignature bool) bool {
	if msg.Content != nil && msg.Content.ContentBlocks != nil {
		for _, block := range msg.Content.ContentBlocks {
			if block.CacheControl != nil && !keepCacheControl {
				return true
			}
			if block.Citations != nil {
				return true
			}
			if block.File != nil && fileNeedsWireRewrite(block.File.FileData, block.File.Filename, block.File.FileType) {
				return true
			}
			if chatBlockHasFileContent(&block) {
				return true
			}
		}
		// An empty text document needs no wire rewrite of its own, but is dropped beside other content.
		if chatEmptyTextFilesToDrop(msg.Content.ContentBlocks) {
			return true
		}
	}
	if msg.OpenAIChatAssistantMessage != nil {
		for _, annotation := range msg.OpenAIChatAssistantMessage.Annotations {
			if annotation.URLCitation.Text != nil {
				return true
			}
		}
		for _, toolCall := range msg.OpenAIChatAssistantMessage.ToolCalls {
			if (toolCall.CacheControl != nil && !keepCacheControl) || (toolCall.ThoughtSignature != nil && !keepThoughtSignature) {
				return true
			}
		}
	}
	return false
}

// Helper function to check if a responses message has any CacheControl fields or FileType in file blocks
func hasFieldsToStripInResponsesMessage(msg schemas.ResponsesMessage) bool {
	// Check message-level CacheControl (used by Anthropic for function_call/function_call_output messages)
	if msg.CacheControl != nil {
		return true
	}
	if msg.Content != nil && msg.Content.ContentBlocks != nil {
		for _, block := range msg.Content.ContentBlocks {
			if block.CacheControl != nil {
				return true
			}
			if block.Citations != nil {
				return true
			}
			// Gemini's per-part media resolution and video metadata; OpenAI 400s on the unknown parameters.
			if block.MediaResolution != nil || block.VideoMetadata != nil {
				return true
			}
			if block.ResponsesInputMessageContentBlockFile != nil && fileNeedsWireRewrite(block.ResponsesInputMessageContentBlockFile.FileData, block.ResponsesInputMessageContentBlockFile.Filename, block.ResponsesInputMessageContentBlockFile.FileType) {
				return true
			}
			if responsesBlockHasFileContent(&block) {
				return true
			}
			if block.ResponsesOutputMessageContentText != nil && len(block.ResponsesOutputMessageContentText.Annotations) > 0 {
				return true
			}
			// OpenAI doesn't support rendered_content blocks
			if block.Type == schemas.ResponsesOutputMessageContentTypeRenderedContent {
				return true
			}
		}
		// An empty text document needs no wire rewrite of its own, but is dropped beside other content.
		if responsesEmptyTextFilesToDrop(msg.Content.ContentBlocks) {
			return true
		}
	}
	if msg.ResponsesToolMessage != nil {
		// Check if we need to strip fields from web search sources
		if msg.ResponsesToolMessage.Action != nil && msg.ResponsesToolMessage.Action.ResponsesWebSearchToolCallAction != nil {
			for _, source := range msg.ResponsesToolMessage.Action.ResponsesWebSearchToolCallAction.Sources {
				if source.Title != nil || source.EncryptedContent != nil || source.PageAge != nil {
					return true
				}
			}
		}
		// Check output blocks
		if msg.ResponsesToolMessage.Output != nil && msg.ResponsesToolMessage.Output.ResponsesFunctionToolCallOutputBlocks != nil {
			// Text-only block arrays must be flattened to a string — OpenAI's
			// Responses API defines function_call_output.output as a string
			// and strict upstreams reject the array form.
			if isFunctionCallOutputBlocksFlattenable(msg.ResponsesToolMessage.Output.ResponsesFunctionToolCallOutputBlocks) {
				return true
			}
			for _, block := range msg.ResponsesToolMessage.Output.ResponsesFunctionToolCallOutputBlocks {
				if block.Type == schemas.ResponsesInputMessageContentBlockTypeToolReference {
					return true
				}
				if block.CacheControl != nil {
					return true
				}
				// Citations and MediaResolution are stripped from these blocks further down,
				// but this probe gates whether that stripping runs at all, so it has to look
				// for everything the strip removes.
				if block.Citations != nil {
					return true
				}
				if block.MediaResolution != nil || block.VideoMetadata != nil {
					return true
				}
				if block.ResponsesInputMessageContentBlockFile != nil && fileNeedsWireRewrite(block.ResponsesInputMessageContentBlockFile.FileData, block.ResponsesInputMessageContentBlockFile.Filename, block.ResponsesInputMessageContentBlockFile.FileType) {
					return true
				}
				if responsesBlockHasFileContent(&block) {
					return true
				}
			}
		}
	}
	return false
}

// isFunctionCallOutputBlocksFlattenable reports whether a function_call_output
// content block slice contains only text blocks and can therefore be collapsed
// into a single string for the OpenAI Responses API wire format.
func isFunctionCallOutputBlocksFlattenable(blocks []schemas.ResponsesMessageContentBlock) bool {
	if len(blocks) == 0 {
		return false
	}
	for _, block := range blocks {
		if block.Type != schemas.ResponsesInputMessageContentBlockTypeText &&
			block.Type != schemas.ResponsesOutputMessageContentTypeText {
			return false
		}
		if block.Text == nil {
			return false
		}
		// A string has nowhere to carry a prompt_cache_breakpoint; the array
		// form is the documented home for it on a function_call_output.
		if block.PromptCacheBreakpoint != nil {
			return false
		}
	}
	return true
}

// withoutToolReferenceBlocks returns blocks minus any tool_reference blocks and
// whether any were removed. The input slice is returned unchanged when none are.
func withoutToolReferenceBlocks(blocks []schemas.ResponsesMessageContentBlock) ([]schemas.ResponsesMessageContentBlock, bool) {
	if !slices.ContainsFunc(blocks, func(b schemas.ResponsesMessageContentBlock) bool {
		return b.Type == schemas.ResponsesInputMessageContentBlockTypeToolReference
	}) {
		return blocks, false
	}
	filtered := make([]schemas.ResponsesMessageContentBlock, 0, len(blocks))
	for _, block := range blocks {
		if block.Type != schemas.ResponsesInputMessageContentBlockTypeToolReference {
			filtered = append(filtered, block)
		}
	}
	return filtered, true
}

// flattenFunctionCallOutputBlocks concatenates the text of every block in the
// slice. Callers must first verify flattenability via
// isFunctionCallOutputBlocksFlattenable.
func flattenFunctionCallOutputBlocks(blocks []schemas.ResponsesMessageContentBlock) string {
	var b strings.Builder
	for i, block := range blocks {
		if i > 0 {
			b.WriteByte('\n')
		}
		if block.Text != nil {
			b.WriteString(*block.Text)
		}
	}
	return b.String()
}

// filterSupportedAnnotations filters out unsupported (non-OpenAI native) citation types
// OpenAI supports: file_citation, url_citation, container_file_citation, file_path
func filterSupportedAnnotations(annotations []schemas.ResponsesOutputMessageContentTextAnnotation) []schemas.ResponsesOutputMessageContentTextAnnotation {
	if len(annotations) == 0 {
		return annotations
	}

	supportedAnnotations := make([]schemas.ResponsesOutputMessageContentTextAnnotation, 0, len(annotations))
	for _, annotation := range annotations {
		switch annotation.Type {
		case "url_citation":
			supportedAnnotations = append(supportedAnnotations, schemas.ResponsesOutputMessageContentTextAnnotation{
				Type:       "url_citation",
				URL:        annotation.URL,
				Title:      annotation.Title,
				StartIndex: annotation.StartIndex,
				EndIndex:   annotation.EndIndex,
			})
		case "file_citation", "container_file_citation", "file_path", "text_annotation":
			// OpenAI native types - keep them
			supportedAnnotations = append(supportedAnnotations, annotation)
		default:
			continue
		}
	}

	return supportedAnnotations
}

// GetExtraParams implements the ExtraParamsGetter interface
func (resp *OpenAIResponsesRequest) GetExtraParams() map[string]interface{} {
	return resp.ExtraParams
}

// SetExtraParams implements the ExtraParamsSetter interface
func (resp *OpenAIResponsesRequest) SetExtraParams(params map[string]interface{}) {
	resp.ExtraParams = params
	resp.ResponsesParameters.ExtraParams = params
}

// OpenAIResponsesRequest represents an OpenAI responses request
type OpenAIResponsesRequest struct {
	Model string                      `json:"model"`
	Input OpenAIResponsesRequestInput `json:"input"`

	schemas.ResponsesParameters
	Stream *bool `json:"stream,omitempty"`

	// Bifrost specific fields (not serialized to wire)
	Provider    schemas.ModelProvider  `json:"-"` // originating provider, used for provider-specific filtering
	Fallbacks   []string               `json:"fallbacks,omitempty"`
	ExtraParams map[string]interface{} `json:"-"` // Optional: Extra parameters

	// keepDeferLoading lets tool defer_loading reach the wire. Set by
	// ToOpenAIResponsesRequest when the target supports tool search; without it
	// every deferred tool loads eagerly and the model never searches.
	keepDeferLoading bool
}

// MarshalJSON implements custom JSON marshalling for OpenAIResponsesRequest.
// It sets parameters.reasoning.max_tokens to nil before marshaling.
func (resp *OpenAIResponsesRequest) MarshalJSON() ([]byte, error) {
	type Alias OpenAIResponsesRequest

	// Manually marshal Input using its custom MarshalJSON method
	inputBytes, err := resp.Input.MarshalJSON()
	if err != nil {
		return nil, err
	}

	// Process tools if needed.
	// Mirrors the Chat path (see ChatRequest.MarshalJSON) so the same
	// Anthropic-flavored tool payload doesn't leak via the Responses serializer:
	//   (a) Drop Anthropic-only tool TYPES entirely (web_fetch, memory) since
	//       OpenAI's Responses Tool union doesn't include them — forwarding
	//       would 400 on the discriminator.
	//   (b) Strip CacheControl (Anthropic-only schema field).
	//   (c) Strip the four Anthropic-native per-tool flags (DeferLoading,
	//       AllowedCallers, InputExamples, EagerInputStreaming).
	var processedTools []schemas.ResponsesTool
	if len(resp.Tools) > 0 {
		needsReshape := false
		for _, tool := range resp.Tools {
			if isAnthropicOnlyResponsesToolType(tool) ||
				tool.CacheControl != nil ||
				hasAnthropicOnlyResponsesToolFlags(tool, resp.keepDeferLoading) {
				needsReshape = true
				break
			}
		}

		if needsReshape {
			processedTools = make([]schemas.ResponsesTool, 0, len(resp.Tools))
			for _, tool := range resp.Tools {
				if isAnthropicOnlyResponsesToolType(tool) {
					// Drop — OpenAI Responses has no web_fetch or memory.
					continue
				}
				if tool.CacheControl == nil && !hasAnthropicOnlyResponsesToolFlags(tool, resp.keepDeferLoading) {
					processedTools = append(processedTools, tool)
					continue
				}
				toolCopy := tool
				toolCopy.CacheControl = nil
				if !resp.keepDeferLoading {
					toolCopy.DeferLoading = nil
				}
				if !responsesToolSupportsAllowedCallers(toolCopy.Type) {
					toolCopy.AllowedCallers = nil
				} else if len(toolCopy.AllowedCallers) > 0 {
					toolCopy.AllowedCallers = openAIAllowedCallers(toolCopy.AllowedCallers)
				}
				toolCopy.InputExamples = nil
				toolCopy.EagerInputStreaming = nil
				if hasAnthropicMCPToolsetConfig(toolCopy) {
					mcpCopy := *toolCopy.ResponsesToolMCP
					mcpCopy.DefaultConfig = nil
					mcpCopy.ToolConfigs = nil
					toolCopy.ResponsesToolMCP = &mcpCopy
				}
				if toolCopy.ResponsesToolCodeInterpreter != nil && toolCopy.ResponsesToolCodeInterpreter.Version != nil {
					ciCopy := *toolCopy.ResponsesToolCodeInterpreter
					ciCopy.Version = nil
					toolCopy.ResponsesToolCodeInterpreter = &ciCopy
				}
				if toolCopy.ResponsesToolWebSearch != nil && toolCopy.ResponsesToolWebSearch.Version != nil {
					searchCopy := *toolCopy.ResponsesToolWebSearch
					searchCopy.Version = nil
					toolCopy.ResponsesToolWebSearch = &searchCopy
				}
				processedTools = append(processedTools, toolCopy)
			}
		} else {
			processedTools = resp.Tools
		}
	} else {
		processedTools = resp.Tools
	}

	// Aux struct:
	// - Alias embeds all original fields
	// - Input shadows the embedded Input field and uses json.RawMessage to preserve custom marshaling
	// - Reasoning shadows the embedded ResponsesParameters.Reasoning
	//   so that we can modify max_tokens before marshaling
	aux := struct {
		*Alias
		// Shadow the embedded "input" field to use custom marshaling
		Input json.RawMessage `json:"input"`
		// Shadow the embedded "reasoning" field to modify it
		Reasoning *schemas.ResponsesParametersReasoning `json:"reasoning,omitempty"`
		// Shadow the embedded "tools" field to use processed tools
		Tools []schemas.ResponsesTool `json:"tools,omitempty"`
	}{
		Alias: (*Alias)(resp),
		Input: json.RawMessage(inputBytes),
		Tools: processedTools,
	}

	// Copy reasoning but set MaxTokens to nil
	if resp.Reasoning != nil {
		aux.Reasoning = &schemas.ResponsesParametersReasoning{
			Effort:          resp.Reasoning.Effort,
			GenerateSummary: resp.Reasoning.GenerateSummary,
			Summary:         resp.Reasoning.Summary,
			Context:         resp.Reasoning.Context,
			Mode:            resp.Reasoning.Mode,
			MaxTokens:       nil, // Always set to nil
			Experimental:    resp.Reasoning.Experimental,
		}
	}

	data, err := providerUtils.MarshalSorted(aux)
	if err != nil || resp.Reasoning == nil {
		return data, err
	}
	// Persistent reasoning requires reasoning.effort to be left unset, and Effort has no
	// omitempty, so an unset effort is removed from the encoded body rather than sent as null.
	if resp.Reasoning.Experimental != nil && resp.Reasoning.Effort == nil {
		if data, err = providerUtils.DeleteJSONField(data, "reasoning.effort"); err != nil {
			return nil, err
		}
	}
	if resp.Provider != schemas.BytePlus {
		return data, nil
	}
	// Ark's Responses decoder rejects reasoning.summary as an unknown field, even when it is null,
	// and Summary has no omitempty, so the key is removed from the encoded body instead.
	return providerUtils.DeleteJSONField(data, "reasoning.summary")
}

// IsStreamingRequested implements the StreamingRequest interface
func (resp *OpenAIResponsesRequest) IsStreamingRequested() bool {
	return resp.Stream != nil && *resp.Stream
}

// OpenAISpeechRequest represents an OpenAI speech synthesis request
type OpenAISpeechRequest struct {
	Model string `json:"model"`
	Input string `json:"input"`

	schemas.SpeechParameters
	StreamFormat *string `json:"stream_format,omitempty"`

	// Bifrost specific field (only parsed when converting from Provider -> Bifrost request)
	Fallbacks   []string               `json:"fallbacks,omitempty"`
	ExtraParams map[string]interface{} `json:"-"` // Optional: Extra parameters
}

func (r *OpenAISpeechRequest) GetExtraParams() map[string]interface{} {
	return r.ExtraParams
}

func (r *OpenAISpeechRequest) SetExtraParams(params map[string]interface{}) {
	r.ExtraParams = params
	r.SpeechParameters.ExtraParams = params
}

// OpenAITranscriptionRequest represents an OpenAI transcription request
// Note: This is used for JSON body parsing, actual form parsing is handled in the router
type OpenAITranscriptionRequest struct {
	Model    string `json:"model"`
	File     []byte `json:"file"`     // Binary audio data
	Filename string `json:"filename"` // Original filename, used to preserve file format extension

	schemas.TranscriptionParameters
	Stream *bool `json:"stream,omitempty"`

	// Bifrost specific field (only parsed when converting from Provider -> Bifrost request)
	Fallbacks []string `json:"fallbacks,omitempty"`
}

// IsStreamingRequested implements the StreamingRequest interface for speech
func (r *OpenAISpeechRequest) IsStreamingRequested() bool {
	return r.StreamFormat != nil && *r.StreamFormat == "sse"
}

// IsStreamingRequested implements the StreamingRequest interface for transcription
func (r *OpenAITranscriptionRequest) IsStreamingRequested() bool {
	return r.Stream != nil && *r.Stream
}

// OpenAIModel represents an OpenAI model
type OpenAIModel struct {
	ID      string `json:"id"`
	Object  string `json:"object"`
	OwnedBy string `json:"owned_by"`
	Created *int64 `json:"created,omitempty"`

	// Retirement date announced by the provider, returned by model retrieve
	ShutdownDate *string `json:"shutdown_date,omitempty"`

	// Catalog metadata OpenAI-compatible gateways publish on list-models rows in the
	// OpenRouter shape. Each decodes leniently: a value in another shape is dropped
	// instead of failing the whole model list.
	Architecture        *OpenAIModelArchitecture `json:"architecture,omitempty"`
	Pricing             *OpenAIModelPricing      `json:"pricing,omitempty"`
	SupportedParameters OpenAIModelParameters    `json:"supported_parameters,omitempty"`

	// GROQ specific fields
	Active        *bool `json:"active,omitempty"`
	ContextWindow *int  `json:"context_window,omitempty"`
}

// OpenAIModelPricing is the OpenRouter-style per-token rate card (decimal USD strings) a
// gateway publishes on a list-models row. Other catalogs reuse the "pricing" key for their
// own shapes (numeric rates, different keys); those carry no rate Bifrost can read, so they
// decode as no pricing instead of failing the whole model list.
type OpenAIModelPricing schemas.Pricing

// UnmarshalJSON implements json.Unmarshaler.
func (p *OpenAIModelPricing) UnmarshalJSON(data []byte) error {
	var rates schemas.Pricing
	if err := sonic.Unmarshal(data, &rates); err != nil {
		*p = OpenAIModelPricing{}
		return nil
	}
	for _, rate := range []**string{&rates.Prompt, &rates.Completion, &rates.Request, &rates.Image,
		&rates.WebSearch, &rates.InternalReasoning, &rates.InputCacheRead, &rates.InputCacheWrite} {
		*rate = nonEmpty(*rate)
	}
	*p = OpenAIModelPricing(rates)
	return nil
}

// bifrostPricing returns the row's rate card, or nil when it names no rate, so a blank or
// foreign-shaped pricing block never masks the model catalog's pricing.
func (p *OpenAIModelPricing) bifrostPricing() *schemas.Pricing {
	if p == nil || *p == (OpenAIModelPricing{}) {
		return nil
	}
	return (*schemas.Pricing)(p)
}

// OpenAIModelArchitecture is the OpenRouter-style architecture block on a list-models row.
// A value in another shape (a bare string, a differently typed field) decodes as no
// architecture instead of failing the whole model list.
type OpenAIModelArchitecture schemas.Architecture

// UnmarshalJSON implements json.Unmarshaler.
func (a *OpenAIModelArchitecture) UnmarshalJSON(data []byte) error {
	var arch schemas.Architecture
	if err := sonic.Unmarshal(data, &arch); err != nil {
		*a = OpenAIModelArchitecture{}
		return nil
	}
	arch.Modality = nonEmpty(arch.Modality)
	arch.Tokenizer = nonEmpty(arch.Tokenizer)
	arch.InstructType = nonEmpty(arch.InstructType)
	*a = OpenAIModelArchitecture(arch)
	return nil
}

// nonEmpty returns nil for an empty string: a blank rate or architecture value names nothing.
func nonEmpty(s *string) *string {
	if s == nil || *s == "" {
		return nil
	}
	return s
}

// isBlank reports whether s is unset or empty.
func isBlank(s *string) bool {
	return s == nil || *s == ""
}

// toOpenAIModelPricing returns the rate card for an OpenAI-compatible model row, or nil when it
// names no rate, so an empty block from catalog enrichment is omitted instead of sent as {}.
func toOpenAIModelPricing(p *schemas.Pricing) *OpenAIModelPricing {
	if p == nil || (isBlank(p.Prompt) && isBlank(p.Completion) && isBlank(p.Request) && isBlank(p.Image) &&
		isBlank(p.WebSearch) && isBlank(p.InternalReasoning) && isBlank(p.InputCacheRead) && isBlank(p.InputCacheWrite)) {
		return nil
	}
	return (*OpenAIModelPricing)(p)
}

// toOpenAIModelArchitecture returns the architecture for an OpenAI-compatible model row, or nil
// when it names nothing, so a blank block is omitted instead of sent as {}.
func toOpenAIModelArchitecture(a *schemas.Architecture) *OpenAIModelArchitecture {
	if a == nil || (isBlank(a.Modality) && isBlank(a.Tokenizer) && isBlank(a.InstructType) &&
		len(a.InputModalities) == 0 && len(a.OutputModalities) == 0) {
		return nil
	}
	return (*OpenAIModelArchitecture)(a)
}

// bifrostArchitecture returns the row's architecture, or nil when it names nothing, so a
// blank or foreign-shaped block never masks the model catalog's architecture.
func (a *OpenAIModelArchitecture) bifrostArchitecture() *schemas.Architecture {
	if a == nil || (a.Modality == nil && a.Tokenizer == nil && a.InstructType == nil &&
		len(a.InputModalities) == 0 && len(a.OutputModalities) == 0) {
		return nil
	}
	return (*schemas.Architecture)(a)
}

// OpenAIModelParameters is the supported_parameters list on a list-models row. Anything
// but an array of strings decodes as no list instead of failing the whole model list.
type OpenAIModelParameters []string

// UnmarshalJSON implements json.Unmarshaler.
func (p *OpenAIModelParameters) UnmarshalJSON(data []byte) error {
	var params []string
	if err := sonic.Unmarshal(data, &params); err != nil {
		*p = nil
		return nil
	}
	*p = params
	return nil
}

// OpenAIListModelsResponse represents an OpenAI list models response
type OpenAIListModelsResponse struct {
	Object string        `json:"object"`
	Data   []OpenAIModel `json:"data"`
}

// UnmarshalJSON accepts both OpenAI envelopes and compatible top-level model arrays.
func (response *OpenAIListModelsResponse) UnmarshalJSON(data []byte) error {
	type envelope OpenAIListModelsResponse

	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != '[' {
		return sonic.Unmarshal(trimmed, (*envelope)(response))
	}

	var models []struct {
		OpenAIModel
		Organization  string `json:"organization"`
		ContextLength *int   `json:"context_length,omitempty"`
	}
	if err := sonic.Unmarshal(trimmed, &models); err != nil {
		return err
	}

	response.Data = make([]OpenAIModel, len(models))
	for i, model := range models {
		response.Data[i] = model.OpenAIModel
		if response.Data[i].OwnedBy == "" {
			response.Data[i].OwnedBy = model.Organization
		}
		if response.Data[i].ContextWindow == nil {
			response.Data[i].ContextWindow = model.ContextLength
		}
	}
	return nil
}

// OpenAIImageGenerationRequest is the struct for Image Generation requests by OpenAI.
type OpenAIImageGenerationRequest struct {
	Model  string `json:"model"`
	Prompt string `json:"prompt"`

	schemas.ImageGenerationParameters

	Stream    *bool    `json:"stream,omitempty"`
	Fallbacks []string `json:"fallbacks,omitempty"`

	// Bifrost specific field (only parsed when converting from Provider -> Bifrost request)
	ExtraParams map[string]interface{} `json:"-"` // Optional: Extra parameters
}

func (r *OpenAIImageGenerationRequest) GetExtraParams() map[string]interface{} {
	return r.ExtraParams
}

func (r *OpenAIImageGenerationRequest) SetExtraParams(params map[string]interface{}) {
	r.ExtraParams = params
	r.ImageGenerationParameters.ExtraParams = params
}

// IsStreamingRequested implements the StreamingRequest interface
func (r *OpenAIImageGenerationRequest) IsStreamingRequested() bool {
	return r.Stream != nil && *r.Stream
}

// OpenAIImageStreamResponse is the struct for Image Generation streaming responses by OpenAI.
type OpenAIImageStreamResponse struct {
	Type              schemas.ImageEventType `json:"type,omitempty"`
	SequenceNumber    *int                   `json:"sequence_number,omitempty"`
	B64JSON           *string                `json:"b64_json,omitempty"`
	PartialImageIndex *int                   `json:"partial_image_index,omitempty"`
	CreatedAt         int64                  `json:"created_at,omitempty"`
	Size              string                 `json:"size,omitempty"`
	Quality           string                 `json:"quality,omitempty"`
	Background        string                 `json:"background,omitempty"`
	OutputFormat      string                 `json:"output_format,omitempty"`
	RawSSE            string                 `json:"-"` // For internal use
	Usage             *schemas.ImageUsage    `json:"usage,omitempty"`
	// Error fields for error events
	Error *struct {
		Code    *string `json:"code,omitempty"`
		Message string  `json:"message,omitempty"`
		Param   *string `json:"param,omitempty"`
		Type    *string `json:"type,omitempty"`
	} `json:"error,omitempty"`
}

// OpenAIImageEditRequest is the struct for Image Edit requests in OpenAI format.
type OpenAIImageEditRequest struct {
	Model string                  `json:"model"`
	Input *schemas.ImageEditInput `json:"input"`

	schemas.ImageEditParameters

	Stream      *bool                  `json:"stream,omitempty"`
	Fallbacks   []string               `json:"fallbacks,omitempty"`
	ExtraParams map[string]interface{} `json:"-"` // Optional: Extra parameters
}

func (r *OpenAIImageEditRequest) GetExtraParams() map[string]interface{} {
	return r.ExtraParams
}

func (r *OpenAIImageEditRequest) SetExtraParams(params map[string]interface{}) {
	r.ExtraParams = params
	r.ImageEditParameters.ExtraParams = params
}

// OpenAIImageReference is one image or mask in the application/json form of /v1/images/edits.
type OpenAIImageReference struct {
	ImageURL string `json:"image_url,omitempty"` // http(s) URL or base64 data URL
	FileID   string `json:"file_id,omitempty"`
}

// OpenAIImageEditJSONRequest is the application/json body of /v1/images/edits, the only form that takes image URLs.
type OpenAIImageEditJSONRequest struct {
	Model             string                 `json:"model"`
	Prompt            string                 `json:"prompt"`
	Images            []OpenAIImageReference `json:"images"`
	Mask              *OpenAIImageReference  `json:"mask,omitempty"`
	Stream            *bool                  `json:"stream,omitempty"`
	N                 *int                   `json:"n,omitempty"`
	Size              *string                `json:"size,omitempty"`
	ResponseFormat    *string                `json:"response_format,omitempty"`
	Quality           *string                `json:"quality,omitempty"`
	Background        *string                `json:"background,omitempty"`
	InputFidelity     *string                `json:"input_fidelity,omitempty"`
	PartialImages     *int                   `json:"partial_images,omitempty"`
	OutputFormat      *string                `json:"output_format,omitempty"`
	OutputCompression *int                   `json:"output_compression,omitempty"`
	User              *string                `json:"user,omitempty"`
	Fallbacks         []string               `json:"fallbacks,omitempty"`
	ExtraParams       map[string]interface{} `json:"-"`
}

func (r *OpenAIImageEditJSONRequest) GetExtraParams() map[string]interface{} {
	return r.ExtraParams
}

// OpenAIImageVariationRequest is the struct for Image Variation requests in OpenAI format.
type OpenAIImageVariationRequest struct {
	Model string                       `json:"model"`
	Input *schemas.ImageVariationInput `json:"input"`

	schemas.ImageVariationParameters

	Fallbacks   []string               `json:"fallbacks,omitempty"`
	ExtraParams map[string]interface{} `json:"-"` // Optional: Extra parameters
}

func (r *OpenAIImageVariationRequest) GetExtraParams() map[string]interface{} {
	return r.ExtraParams
}

func (r *OpenAIImageVariationRequest) SetExtraParams(params map[string]interface{}) {
	r.ExtraParams = params
	r.ImageVariationParameters.ExtraParams = params
}

// IsStreamingRequested implements the StreamingRequest interface
func (r *OpenAIImageEditRequest) IsStreamingRequested() bool {
	return r.Stream != nil && *r.Stream
}

// OpenAIVideoSize is the output resolution (width x height). Defaults to 720x1280.
type OpenAIVideoSize string

const (
	OpenAIVideoSize720x1280  OpenAIVideoSize = "720x1280"
	OpenAIVideoSize1280x720  OpenAIVideoSize = "1280x720"
	OpenAIVideoSize1024x1792 OpenAIVideoSize = "1024x1792"
	OpenAIVideoSize1792x1024 OpenAIVideoSize = "1792x1024"
)

// Default video size
const DefaultOpenAIVideoSize = OpenAIVideoSize720x1280

// ValidOpenAIVideoSizes is a map of all valid video sizes
var ValidOpenAIVideoSizes = map[string]bool{
	string(OpenAIVideoSize720x1280):  true,
	string(OpenAIVideoSize1280x720):  true,
	string(OpenAIVideoSize1024x1792): true,
	string(OpenAIVideoSize1792x1024): true,
}

// OpenAIVideoGenerationRequest is the request body for OpenAI video generation.
type OpenAIVideoGenerationRequest struct {
	Prompt         string  `json:"prompt"`                    // Text prompt that describes the video to generate (max 32000, min 1)
	InputReference []byte  `json:"input_reference,omitempty"` // Optional image reference file that guides generation
	VideoURI       *string `json:"video_uri,omitempty"`       // Optional source video for video-to-video

	Model string `json:"model"` // Video generation model (defaults to sora-2)

	schemas.VideoGenerationParameters

	Fallbacks   []string               `json:"fallbacks,omitempty"`
	ExtraParams map[string]interface{} `json:"-"`
}

// GetExtraParams implements the ExtraParamsGetter interface
func (req *OpenAIVideoGenerationRequest) GetExtraParams() map[string]interface{} {
	return req.ExtraParams
}

// OpenAIVideoEditRequest is the request body for OpenAI video edits. The source video is either an
// uploaded file, sent as multipart, or a reference to a completed video, sent as JSON.
type OpenAIVideoEditRequest struct {
	Prompt string                    `json:"prompt"` // Text prompt describing how to edit the source video
	Video  OpenAIVideoEditVideoInput `json:"video"`  // Source video: uploaded bytes or a video reference

	Model string `json:"model,omitempty"` // Inferred from the source video when it is referenced by ID

	// Provider is resolved by the transport from the provider query parameter, the x-model-provider
	// header, or a provider suffix on the source video ID. The official SDKs send no model on this
	// route, so it is often the only routing signal available.
	Provider schemas.ModelProvider `json:"-"`

	Fallbacks   []string               `json:"fallbacks,omitempty"`
	ExtraParams map[string]interface{} `json:"-"`
}

// OpenAIVideoEditVideoInput is the "video" field, which is overloaded: a file part on a multipart
// request, or an object carrying the ID of a completed video on a JSON one.
type OpenAIVideoEditVideoInput struct {
	ID    string `json:"id,omitempty"`
	Bytes []byte `json:"-"`
}

// GetExtraParams implements the ExtraParamsGetter interface
func (r *OpenAIVideoEditRequest) GetExtraParams() map[string]interface{} {
	return r.ExtraParams
}

// OpenAIVideoRemixRequest represents an OpenAI video remix request
type OpenAIVideoRemixRequest struct {
	Prompt string `json:"prompt"`
	// ID/Provider are populated from URL path params by integration pre-callbacks.
	ID       string                `json:"-"`
	Provider schemas.ModelProvider `json:"-"`

	Fallbacks   []string               `json:"fallbacks,omitempty"`
	ExtraParams map[string]interface{} `json:"-"`
}

// GetExtraParams implements the ExtraParamsGetter interface
func (r *OpenAIVideoRemixRequest) GetExtraParams() map[string]interface{} {
	return r.ExtraParams
}

// ErrVideoNotReady is an error that is returned when a video is not ready yet
var ErrVideoNotReady = errors.New("video is not ready yet, use GET /v1/videos/{video_id} to check status")
