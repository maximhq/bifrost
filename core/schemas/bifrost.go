// Package schemas defines the core schemas and types used by the Bifrost system.
package schemas

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"
)

const (
	DefaultInitialPoolSize = 5000
)

type KeySelector func(ctx *BifrostContext, keys []Key, providerKey ModelProvider, model string) (Key, error)

// KeyPoolFilter is an optional hook called before key selection to veto keys
// from the available pool.
type KeyPoolFilter func(ctx *BifrostContext, provider ModelProvider, model string, keys []Key) ([]Key, error)

// BifrostConfig represents the configuration for initializing a Bifrost instance.
// It contains the necessary components for setting up the system including account details,
// plugins, logging, and initial pool size.
type BifrostConfig struct {
	Account                  Account
	LLMPlugins               []LLMPlugin
	MCPPlugins               []MCPPlugin
	A2APlugins               []A2APlugin
	RelayPlugins             []RelayPlugin
	OAuth2Provider           OAuth2Provider
	MCPHeadersProvider       MCPHeadersProvider // Backend for MCPAuthTypePerUserHeaders credential storage; nil disables per-user-headers auth (resolver errors at use)
	Logger                   Logger
	Tracer                   Tracer          // Tracer for distributed tracing (nil = NoOpTracer)
	InitialPoolSize          int             // Initial pool size for sync pools in Bifrost. Higher values will reduce memory allocations but will increase memory usage.
	DropExcessRequests       bool            // If true, in cases where the queue is full, requests will not wait for the queue to be empty and will be dropped instead.
	MCPConfig                *MCPConfig      // MCP (Model Context Protocol) configuration for tool integration
	RelayConfig              *RelaysConfig   // Relay runtime over the account's relays (the Bifrost relay methods); nil builds none
	AgentConfig              *AgentsConfig   // Agent runtime over the account's agent registrations (the Bifrost agent methods); nil builds none
	KeySelector              KeySelector     // Custom key selector function
	KeyPoolFilter            KeyPoolFilter   // Optional hook to filter available keys before selection; nil = all keys eligible
	SessionAffinity          SessionAffinity // Decides which route and key a session stays on; nil = Bifrost's default affinity with no store, which binds nothing
	ModelCatalog             ModelInfoProvider
	MCPSharedDiscoveryStore  MCPDiscoveryStore
	MCPPerUserDiscoveryStore MCPDiscoveryStore

	UsageEstimationTokenizers []string // Tokenizer families for cancelled-stream usage estimation; process-wide, see streamusage.Configure
}

// ModelProvider represents the different AI model providers supported by Bifrost.
type ModelProvider string

const (
	OpenAI         ModelProvider = "openai"
	Azure          ModelProvider = "azure"
	Anthropic      ModelProvider = "anthropic"
	Bedrock        ModelProvider = "bedrock"
	BedrockMantle  ModelProvider = "bedrock_mantle"
	SageMaker      ModelProvider = "sagemaker"
	Cohere         ModelProvider = "cohere"
	Vertex         ModelProvider = "vertex"
	Mistral        ModelProvider = "mistral"
	Ollama         ModelProvider = "ollama"
	OpencodeGo     ModelProvider = "opencode-go"
	OpencodeZen    ModelProvider = "opencode-zen"
	Groq           ModelProvider = "groq"
	SGL            ModelProvider = "sgl"
	Parasail       ModelProvider = "parasail"
	Perplexity     ModelProvider = "perplexity"
	Cerebras       ModelProvider = "cerebras"
	DeepSeek       ModelProvider = "deepseek"
	Gemini         ModelProvider = "gemini"
	OpenRouter     ModelProvider = "openrouter"
	Elevenlabs     ModelProvider = "elevenlabs"
	HuggingFace    ModelProvider = "huggingface"
	Nebius         ModelProvider = "nebius"
	XAI            ModelProvider = "xai"
	Replicate      ModelProvider = "replicate"
	VLLM           ModelProvider = "vllm"
	Runway         ModelProvider = "runway"
	Runware        ModelProvider = "runware"
	Fireworks      ModelProvider = "fireworks"
	Sarvam         ModelProvider = "sarvam"
	Wafer          ModelProvider = "wafer"
	GithubCopilot  ModelProvider = "github-copilot"
	Databricks     ModelProvider = "databricks"
	Cloudflare     ModelProvider = "cloudflare"
	Typesafe       ModelProvider = "typesafe"
	MiniMax        ModelProvider = "minimax"
	BytePlus       ModelProvider = "byteplus"
	MachGen        ModelProvider = "machgen"
	Baseten        ModelProvider = "baseten"
	Kimchi         ModelProvider = "kimchi"
	Soniox         ModelProvider = "soniox"
	CoreWeaveForge ModelProvider = "coreweave_forge"
	Alchemy        ModelProvider = "alchemy"
)

// SupportedBaseProviders is the list of base providers allowed for custom providers.
var SupportedBaseProviders = []ModelProvider{
	Anthropic,
	Bedrock,
	Cohere,
	Gemini,
	OpenAI,
	HuggingFace,
	Replicate,
	Typesafe,
}

// StandardProviders is the list of all built-in (non-custom) providers.
var StandardProviders = []ModelProvider{
	Anthropic,
	Azure,
	Bedrock,
	BedrockMantle,
	SageMaker,
	Cerebras,
	Cohere,
	DeepSeek,
	Gemini,
	Groq,
	Mistral,
	Ollama,
	OpencodeGo,
	OpencodeZen,
	OpenAI,
	Parasail,
	Perplexity,
	SGL,
	Vertex,
	OpenRouter,
	Elevenlabs,
	HuggingFace,
	Nebius,
	XAI,
	Replicate,
	VLLM,
	Runway,
	Runware,
	Fireworks,
	Sarvam,
	Wafer,
	GithubCopilot,
	Databricks,
	Cloudflare,
	Typesafe,
	MiniMax,
	BytePlus,
	MachGen,
	Baseten,
	Kimchi,
	Soniox,
	CoreWeaveForge,
	Alchemy,
}

// decisionProviders are the built-in providers whose Decision call can serve a decision request;
// every other provider's Decision returns unsupported_operation for every model. Keep it in step
// with the providers' Decision methods (TestProviderServesDecisionsMatchesProviders).
var decisionProviders = map[ModelProvider]struct{}{
	OpenAI: {}, Azure: {}, Gemini: {}, Vertex: {}, Ollama: {}, Perplexity: {}, SGL: {}, OpenRouter: {}, VLLM: {},
	Fireworks: {}, Sarvam: {}, Databricks: {}, Cloudflare: {}, Typesafe: {}, Baseten: {}, Alchemy: {},
}

// ProviderServesDecisions reports whether the built-in provider (or custom provider base type)
// can serve a decision request natively for at least some model. A provider outside this set
// answers a decision only when compat emulates it through the Responses API.
func ProviderServesDecisions(provider ModelProvider) bool {
	_, ok := decisionProviders[provider]
	return ok
}

// DecisionModelAllowed applies the model check inside a native Decision handler.
// The base selects the handler, but capabilities belong to the requested provider.
// Custom OpenAI providers bypass this check; custom Gemini providers do not.
func DecisionModelAllowed(base, provider ModelProvider, model string) bool {
	var fallback bool
	switch base {
	case OpenAI:
		fallback = DefaultSupportsDecisions(model)
	case Gemini, Vertex:
		fallback = IsGeminiDecisionModel(model)
	case Databricks:
		fallback = IsDatabricksDecisionModel(model)
	default:
		return true
	}
	return ResolveModelCaps(provider, model).SupportsDecisions(fallback)
}

// OpenAIResponsesViaChat reports whether the OpenAI handler translates a disabled
// Responses operation to an allowed Chat Completions operation.
func (c *CustomProviderConfig) OpenAIResponsesViaChat(responsesOp, chatOp RequestType) bool {
	return !c.IsOperationAllowed(responsesOp) && c.IsOperationAllowed(chatOp)
}

// noResponsesProviders are the built-in providers whose Responses call returns unsupported_operation
// for every model, so decision emulation cannot answer through them. Keep it in step with the
// providers' Responses methods (TestProviderServesResponsesMatchesProviders).
var noResponsesProviders = map[ModelProvider]struct{}{
	Elevenlabs: {}, MachGen: {}, Runway: {}, Soniox: {}, Typesafe: {},
}

// ProviderServesResponses reports whether the built-in provider (or custom provider base type)
// can serve a Responses request for at least some model.
func ProviderServesResponses(provider ModelProvider) bool {
	_, ok := noResponsesProviders[provider]
	return !ok
}

// DecisionEmulated reports whether compat's decision emulation (convert_decision_to_responses)
// answers a decision for model on provider through the Responses API, that is whether the
// provider does not serve the model natively. Native is the model's supports_decisions row, or
// without a row the decision model families the providers recognize by name (gpt-6-luna on
// OpenAI, Typesafe's typesafe/ models, Clef on Cloudflare, deciders on Perplexity, System One
// models on Ollama, Microsoft's decision models and gpt-6-luna on Azure, ai_decide and System One
// models on Databricks, decision-models/ on Baseten, Gemini Decision models on Gemini and Vertex,
// Rune on Fireworks). Alchemy's decision model IDs are not public, so only its supports_decisions rows
// count. gpt-6-luna is native by name only on OpenAI and Azure (its /openai/v1/decisions
// route): another provider hosting it (OpenRouter's gpt-6-luna chat models) serves it as a chat
// model, so it is emulated unless that provider's datasheet row says otherwise (OpenRouter's
// openai/gpt-6-luna-decisions). Typesafe, vLLM and SGLang serve every model natively, so they are
// never emulated. Custom providers have no catalog rows and are matched by their own name, so one
// serving a decisions model (on the Typesafe base, or gpt-6-luna on the OpenAI base) is emulated;
// the docs ask users to leave the setting off for them. The compat plugin marks requests by this
// rule and the model-catalog resolver counts a bare decision model's candidates by it.
func DecisionEmulated(provider ModelProvider, model string) bool {
	if provider == Typesafe || provider == VLLM || provider == SGL {
		return false
	}
	fallback := (provider == OpenAI && DefaultSupportsDecisions(model)) || IsTypesafeModel(model) ||
		(provider == Cloudflare && IsClefModel(model)) ||
		(provider == Perplexity && IsPerplexityDeciderModel(model)) ||
		(provider == Ollama && IsOllamaDecisionModel(model)) ||
		(provider == Azure && (IsMicrosoftDecisionModel(model) || DefaultSupportsDecisions(model))) ||
		(provider == Databricks && IsDatabricksDecisionModel(model)) ||
		(provider == Baseten && IsBasetenDecisionModel(model)) ||
		((provider == Gemini || provider == Vertex) && IsGeminiDecisionModel(model)) ||
		(provider == Fireworks && IsFireworksDecisionModel(model))
	// Alchemy has no public decision model names, so a typesafe/ name does not count there.
	if provider == Alchemy {
		fallback = false
	}
	return !ResolveModelCaps(provider, model).SupportsDecisions(fallback)
}

// RequestType represents the type of request being made to a provider.
type RequestType string

// Value implements driver.Valuer so database drivers that append typed
// column values (e.g. clickhouse-go batch inserts) can serialize the type.
func (r RequestType) Value() (driver.Value, error) {
	return string(r), nil
}

const (
	ListModelsRequest              RequestType = "list_models"
	ModelRetrieveRequest           RequestType = "model_retrieve"
	TextCompletionRequest          RequestType = "text_completion"
	TextCompletionStreamRequest    RequestType = "text_completion_stream"
	ChatCompletionRequest          RequestType = "chat_completion"
	ChatCompletionStreamRequest    RequestType = "chat_completion_stream"
	ResponsesRequest               RequestType = "responses"
	ResponsesStreamRequest         RequestType = "responses_stream"
	ResponsesRetrieveRequest       RequestType = "responses_retrieve"
	ResponsesRetrieveStreamRequest RequestType = "responses_retrieve_stream"
	ResponsesDeleteRequest         RequestType = "responses_delete"
	ResponsesCancelRequest         RequestType = "responses_cancel"
	ResponsesInputItemsRequest     RequestType = "responses_input_items"
	EmbeddingRequest               RequestType = "embedding"
	SpeechRequest                  RequestType = "speech"
	SpeechStreamRequest            RequestType = "speech_stream"
	TranscriptionRequest           RequestType = "transcription"
	TranscriptionStreamRequest     RequestType = "transcription_stream"
	ImageGenerationRequest         RequestType = "image_generation"
	ImageGenerationStreamRequest   RequestType = "image_generation_stream"
	ImageEditRequest               RequestType = "image_edit"
	ImageEditStreamRequest         RequestType = "image_edit_stream"
	ImageVariationRequest          RequestType = "image_variation"
	VideoGenerationRequest         RequestType = "video_generation"
	VideoEditRequest               RequestType = "video_edit"
	VideoRetrieveRequest           RequestType = "video_retrieve"
	VideoDownloadRequest           RequestType = "video_download"
	VideoDeleteRequest             RequestType = "video_delete"
	VideoListRequest               RequestType = "video_list"
	VideoRemixRequest              RequestType = "video_remix"
	BatchCreateRequest             RequestType = "batch_create"
	BatchListRequest               RequestType = "batch_list"
	BatchRetrieveRequest           RequestType = "batch_retrieve"
	BatchCancelRequest             RequestType = "batch_cancel"
	BatchResultsRequest            RequestType = "batch_results"
	BatchDeleteRequest             RequestType = "batch_delete"
	FileUploadRequest              RequestType = "file_upload"
	FileListRequest                RequestType = "file_list"
	FileRetrieveRequest            RequestType = "file_retrieve"
	FileDeleteRequest              RequestType = "file_delete"
	CachedContentCreateRequest     RequestType = "cached_content_create"
	CachedContentListRequest       RequestType = "cached_content_list"
	CachedContentRetrieveRequest   RequestType = "cached_content_retrieve"
	CachedContentUpdateRequest     RequestType = "cached_content_update"
	CachedContentDeleteRequest     RequestType = "cached_content_delete"
	FileContentRequest             RequestType = "file_content"
	ContainerCreateRequest         RequestType = "container_create"
	ContainerListRequest           RequestType = "container_list"
	ContainerRetrieveRequest       RequestType = "container_retrieve"
	ContainerDeleteRequest         RequestType = "container_delete"
	ContainerFileCreateRequest     RequestType = "container_file_create"
	ContainerFileListRequest       RequestType = "container_file_list"
	ContainerFileRetrieveRequest   RequestType = "container_file_retrieve"
	ContainerFileContentRequest    RequestType = "container_file_content"
	ContainerFileDeleteRequest     RequestType = "container_file_delete"
	RerankRequest                  RequestType = "rerank"
	DecisionRequest                RequestType = "decisions"
	OCRRequest                     RequestType = "ocr"
	CountTokensRequest             RequestType = "count_tokens"
	CompactionRequest              RequestType = "compaction"
	MCPToolExecutionRequest        RequestType = "mcp_tool_execution"
	RelayRequest                   RequestType = "relay" // a call to a Relay; no provider, no model
	PassthroughRequest             RequestType = "passthrough"
	PassthroughStreamRequest       RequestType = "passthrough_stream"
	UnknownRequest                 RequestType = "unknown"
	WebSocketResponsesRequest      RequestType = "websocket_responses"
	RealtimeRequest                RequestType = "realtime"
	LiveRequest                    RequestType = "live"
	LiveContentRequest             RequestType = "live_content"
	LiveSidebandRequest            RequestType = "live_sideband"
)

// BifrostContextKey is a type for context keys used in Bifrost.
type BifrostContextKey string

const (
	StructuredOutputGrammarRejected = "rejected"   // a native structured-output request hit the provider's grammar limit
	StructuredOutputForceTool       = "force-tool" // the retry must send the schema as the synthetic tool
)

// MCPAuthMode describes which identity dimension a per-user OAuth row is keyed by.
// It is a derived view of context state at the point of token lookup, never
// stored as a context key. Derived via BifrostContext.MCPAuthMode().
type MCPAuthMode string

const (
	// MCPAuthModeUser: identity is a user id populated by an upstream auth
	// middleware or plugin. Token rows keyed by user_id.
	MCPAuthModeUser MCPAuthMode = "user"
	// MCPAuthModeVK: identity is a virtual key. Token rows keyed by vk_id.
	MCPAuthModeVK MCPAuthMode = "vk"
	// MCPAuthModeSession: identity is a client-issued opaque session ID, asserted
	// via the x-bf-mcp-session-id header. Token rows keyed by session_id.
	// Used when there's no VK or user; the caller owns the session ID and must
	// present it on every subsequent request to use the bound OAuth token.
	MCPAuthModeSession MCPAuthMode = "session"
	// MCPAuthModeAdmin: no identity dimension, the flow belongs to an MCP
	// client's shared credential itself, not any caller. Used by
	// InitiateUserOAuthFlow for redoing consent on an already-authorized
	// shared client (see the MCP client reauthorize endpoint); the
	// resulting token is still written with AuthMode "shared" (a
	// TableMCPOauthToken-column distinction from the flow row's FlowMode
	// "admin", see TableMCPOauthFlow's FlowMode field comment for why
	// those two are named differently on purpose).
	MCPAuthModeAdmin MCPAuthMode = "admin"
	// MCPAuthModeNone: no identity dimension is present on the request (no
	// user, no VK, no session header). Lets callers branch on the mode
	// without mistaking an unauthenticated request for a session-mode caller.
	MCPAuthModeNone MCPAuthMode = "none"
)

// BifrostContextKeyRequestType is a context key for the request type.
const (
	BifrostContextKeySessionToken       BifrostContextKey = "bifrost-session-token" // string (session token for authentication - set by auth middleware)
	BifrostContextKeyAcceptedCredential BifrostContextKey = "bifrost-accepted-credential"
	BifrostContextKeyVirtualKey         BifrostContextKey = "x-bf-vk"               // string
	BifrostContextKeyAPIKeyName         BifrostContextKey = "x-bf-api-key"          // string (explicit key name selection)
	BifrostContextKeyAPIKeyID           BifrostContextKey = "x-bf-api-key-id"       // string (explicit key ID selection, takes priority over name)
	BifrostContextKeyDirectKey          BifrostContextKey = "x-bf-direct-key"       // schemas.Key (raw key supplied via x-bf-direct-key: true header; bypasses registered key pool)
	BifrostContextKeyRequestID          BifrostContextKey = "request-id"            // string
	BifrostContextKeyFallbackRequestID  BifrostContextKey = "fallback-request-id"   // string
	BifrostContextKeyBillingNonce       BifrostContextKey = "bifrost-billing-nonce" // string (internally minted per physical HTTP request; makes the billing-idempotency key unforgeable since request-id may be caller-supplied via x-request-id. Never read from headers, never echoed to the caller - DO NOT SET THIS MANUALLY)

	// NOTE: []string is used for both keys, and by default all clients/tools are included (when nil).
	// If "*" is present, all clients/tools are included, and [] means no clients/tools are included.
	// Request context filtering takes priority over client config - context can override client exclusions.
	MCPContextKeyIncludeClients BifrostContextKey = "mcp-include-clients" // Context key for whitelist client filtering
	MCPContextKeyIncludeTools   BifrostContextKey = "mcp-include-tools"   // Context key for whitelist tool filtering (Note: toolName should be in "clientName-toolName" format for individual tools, or "clientName-*" for wildcard)

	// BifrostContextKeyGovernanceDisableContentLogging is the virtual key layer's content-logging
	// decision (bool): the resolved virtual key's own, or that of a project the request is scoped to,
	// which overrides the key's in both directions. True forces content off, false forces it on for the
	// log store, absent means inherit. It is the virtual key's layer in the content-logging tiers (see
	// contentlogging.go), where it shares the credential tier with the provider key and the access
	// profile. Set by the bifrost governance plugin - DO NOT SET THIS MANUALLY.
	BifrostContextKeyGovernanceDisableContentLogging BifrostContextKey = "bifrost-governance-disable-content-logging"

	BifrostContextKeySelectedKeyID                       BifrostContextKey = "bifrost-selected-key-id"                 // string (to store the selected key ID (set by bifrost governance plugin - DO NOT SET THIS MANUALLY))
	BifrostContextKeySelectedKeyName                     BifrostContextKey = "bifrost-selected-key-name"               // string (to store the selected key name (set by bifrost governance plugin - DO NOT SET THIS MANUALLY))
	BifrostContextKeyGovernanceRequestProvider           BifrostContextKey = "bifrost-governance-request-provider"     // string (the request's model provider, stamped in PreRequestHook so access resolution can apply provider-scoped grants - DO NOT SET THIS MANUALLY)
	BifrostContextKeyGovernanceScopedCustomerID          BifrostContextKey = "bifrost-governance-scoped-customer-id"   // string (resolved customer the request is scoped to via the x-bf-customer-id / x-bf-customer-name header on a team-VK path; set by the enterprise governance plugin - DO NOT SET THIS MANUALLY)
	BifrostContextKeyGovernanceComplexityTier            BifrostContextKey = "bifrost-governance-complexity-tier"      // string (complexity tier computed for routing, e.g. "SIMPLE"/"MEDIUM"/"COMPLEX"; only present when a model router classified the request, and classification produced a tier (set by bifrost routing plugin - DO NOT SET THIS MANUALLY))
	BifrostContextKeyGovernanceComplexityMechanism       BifrostContextKey = "bifrost-governance-complexity-mechanism" // string (how the effective complexity tier was determined: "semantic", "decision", "llm", "session", or "skipped" when classification was demanded but produced no tier; only present when a model router classified the request (set by bifrost routing plugin - DO NOT SET THIS MANUALLY))
	BifrostContextKeyGovernanceComplexityScore           BifrostContextKey = "bifrost-governance-complexity-score"     // float64 (classifier score behind the tier: the semantic classifier's similarity to the nearest reference phrase; only present alongside a computed tier (set by bifrost routing plugin - DO NOT SET THIS MANUALLY))
	BifrostContextKeyModelRouterID                       BifrostContextKey = "bifrost-model-router-id"                 // string (ID of the model router that took the request; unset when none did (set by bifrost routing plugin - DO NOT SET THIS MANUALLY))
	BifrostContextKeyModelRouterName                     BifrostContextKey = "bifrost-model-router-name"               // string (name of the model router in BifrostContextKeyModelRouterID (set by bifrost routing plugin - DO NOT SET THIS MANUALLY))
	BifrostContextKeyRoutingPinnedAPIKeyID               BifrostContextKey = "bifrost-routing-pinned-api-key-id"       // string (provider key ID pinned by a model router target; resolved against the configured key pool during key selection and takes precedence over a caller-supplied pin (set by bifrost governance plugin - DO NOT SET THIS MANUALLY))
	BifrostContextKeySelectedPromptName                  BifrostContextKey = "bifrost-selected-prompt-name"            // string (display name of the selected prompt (set by prompts plugin - DO NOT SET THIS MANUALLY))
	BifrostContextKeySelectedPromptVersion               BifrostContextKey = "bifrost-selected-prompt-version"         // string (numeric version as string, e.g. "3" (set by prompts plugin - DO NOT SET THIS MANUALLY))
	BifrostContextKeySelectedPromptID                    BifrostContextKey = "bifrost-selected-prompt-id"              // string (id of the selected prompt (set by prompts plugin - DO NOT SET THIS MANUALLY))
	BifrostContextKeyGovernanceIncludeOnlyKeys           BifrostContextKey = "bf-governance-include-only-keys"         // []string (to store the include-only key IDs for provider config routing (set by bifrost governance plugin - DO NOT SET THIS MANUALLY))
	BifrostContextKeyNumberOfRetries                     BifrostContextKey = "bifrost-number-of-retries"               // int (to store the number of retries (set by bifrost - DO NOT SET THIS MANUALLY))
	BifrostContextKeyFallbackIndex                       BifrostContextKey = "bifrost-fallback-index"                  // int (to store the fallback index (set by bifrost - DO NOT SET THIS MANUALLY)) 0 for primary, 1 for first fallback, etc.
	BifrostContextKeyResolvedAlias                       BifrostContextKey = "bifrost-resolved-alias"                  // *ResolvedAlias (set by bifrost after key-level alias resolution — providers read this for model_family routing and provider-specific overrides; nil/absent when no alias matched)
	BifrostContextKeyProviderProxyConfig                 BifrostContextKey = "bifrost-provider-proxy-config"           // *ProxyConfig (set by bifrost per attempt from the serving provider's config - DO NOT SET THIS MANUALLY) - lets side fetches made on the provider's behalf (e.g. FetchAndEncodeURL) leave through the same proxy as its inference traffic; nil means direct
	BifrostContextKeyRoutingInfo                         BifrostContextKey = "bifrost-routing-info"                    // RoutingInfo (set by bifrost per stream attempt - DO NOT SET THIS MANUALLY) - streams carry RoutingInfo only on chunks, so the transport reads this snapshot to emit routed-identity response headers before the first chunk
	BifrostContextKeyRequestedProvider                   BifrostContextKey = "bifrost-requested-provider"              // ModelProvider (set by bifrost before PreRequestHooks run - DO NOT SET THIS MANUALLY) - provider the caller sent, before model routers, load balancing or session routing rewrote it; empty when the caller sent a bare model
	BifrostContextKeyRequestedModel                      BifrostContextKey = "bifrost-requested-model"                 // string (set by bifrost before PreRequestHooks run - DO NOT SET THIS MANUALLY) - model the caller sent, before model routers, load balancing or session routing rewrote it
	BifrostContextKeyStreamEndIndicator                  BifrostContextKey = "bifrost-stream-end-indicator"            // bool (set by bifrost - DO NOT SET THIS MANUALLY)
	BifrostContextKeyStreamGated                         BifrostContextKey = "bifrost-stream-gated"                    // bool (set by ctx.PauseStream/ResumeStream/EndStream when a plugin first engages the pause/resume gate; provider helpers use this as a fast-path check to skip Tracer.GateSend on streams that never engage the gate)
	BifrostContextKeyStreamIdleTimeout                   BifrostContextKey = "bifrost-stream-idle-timeout"             // time.Duration (per-chunk idle timeout for streaming)
	BifrostContextKeyStreamFirstTokenTimeout             BifrostContextKey = "bifrost-stream-first-token-timeout"      // time.Duration (TTFT deadline for streaming requests: an attempt with no first token in time is cut off and the next fallback runs; the last attempt is never cut off. Set by the routing plugin or an SDK caller)
	BifrostContextKeyStreamAttemptAbort                  BifrostContextKey = "bifrost-stream-attempt-abort"            // *providerUtils.AttemptAbort (set by bifrost for one stream attempt with a first-token deadline - DO NOT SET THIS MANUALLY)
	BifrostContextKeyStreamCommitWatch                   BifrostContextKey = "bifrost-stream-commit-watch"             // bool (set by bifrost when a held stream attempt produces its first output; consumed by the pause/resume gate - DO NOT SET THIS MANUALLY)
	BifrostContextKeySkipKeySelection                    BifrostContextKey = "bifrost-skip-key-selection"              // bool (will pass an empty key to the provider)
	BifrostContextKeyExtraHeaders                        BifrostContextKey = "bifrost-extra-headers"                   // map[string][]string
	BifrostContextKeyPassthroughHeaders                  BifrostContextKey = "bifrost-anthropic-passthrough-headers"   // map[string][]string (the caller's raw request headers, captured for Anthropic OAuth passthrough where their token is the upstream credential; ONLY the Anthropic provider may forward these — every other provider authenticates with its own configured credentials. Reserved: set by the transport, never by a plugin)
	BifrostContextKeyURLPath                             BifrostContextKey = "bifrost-extra-url-path"                  // string
	BifrostContextKeyUseRawRequestBody                   BifrostContextKey = "bifrost-use-raw-request-body"
	BifrostContextKeyRawRequestBodyTextRewriter          BifrostContextKey = "bifrost-raw-request-body-text-rewriter"           // RawRequestBodyTextRewriter (set by native integrations because raw passthrough bypasses normalized runtime redaction)
	BifrostContextKeyPassthroughModelListFilter          BifrostContextKey = "bifrost-passthrough-model-list-filter"            // PassthroughModelListFilter (set by the transport on a passthrough model-list route; governance trims the listed models to the caller's access. Reserved: set by the transport, never by a plugin)
	BifrostContextKeyAnthropicNativeRequestSurface       BifrostContextKey = "bifrost-anthropic-native-request-surface"         // opaque provider-owned value (set by the Anthropic Messages ingress converter, recording the caller's own thinking and sampling surface so the Anthropic egress can rebuild what the neutral shape cannot carry). The key is exported ONLY so ClearContextForInternalRequest can shed it: a plugin-owned sub-request built on a derived context would otherwise inherit the caller's parameters. The value type is unexported, so nothing outside that provider can forge one.
	BifrostContextKeyChangeRequestType                   BifrostContextKey = "bifrost-change-request-type"                      // RequestType (set by plugins to trigger request type conversion in core, e.g. text->chat or chat->responses)
	BifrostContextKeySendBackRawRequest                  BifrostContextKey = "bifrost-send-back-raw-request"                    // bool (per-request override — read by bifrost.go, never overwritten)
	BifrostContextKeyPromptCacheAutoInject               BifrostContextKey = "bifrost-prompt-cache-auto-inject"                 // bool (per-request override of prompt_cache.auto_inject — read by bifrost.go, never overwritten)
	BifrostContextKeySendBackRawResponse                 BifrostContextKey = "bifrost-send-back-raw-response"                   // bool (per-request override — read by bifrost.go, never overwritten)
	BifrostContextKeyIntegrationType                     BifrostContextKey = "bifrost-integration-type"                         // integration used in gateway (e.g. openai, anthropic, bedrock, etc.)
	BifrostContextKeyIsResponsesToChatCompletionFallback BifrostContextKey = "bifrost-is-responses-to-chat-completion-fallback" // bool (set by bifrost - DO NOT SET THIS MANUALLY)
	BifrostMCPAgentOriginalRequestID                     BifrostContextKey = "bifrost-mcp-agent-original-request-id"            // string (to store the original request ID for MCP agent mode)
	BifrostContextKeyParentMCPRequestID                  BifrostContextKey = "bf-parent-mcp-request-id"                         // string (parent request ID for nested tool calls from executeCode)
	BifrostContextKeyStructuredOutputToolName            BifrostContextKey = "bifrost-structured-output-tool-name"              // string (to store the name of the structured output tool (set by bifrost))
	BifrostContextKeyStructuredOutputGrammarRetry        BifrostContextKey = "bifrost-structured-output-grammar-retry"          // string (StructuredOutputGrammarRejected set by a provider, StructuredOutputForceTool set by bifrost)
	BifrostContextKeyThinkingDropBlockRetry              BifrostContextKey = "bifrost-thinking-drop-block-retry"                // bool (set by bifrost on the retry after a thinking prefix binding 400 - DO NOT SET THIS MANUALLY)
	BifrostContextKeyThinkingDropBlockNoop               BifrostContextKey = "bifrost-thinking-drop-block-noop"                 // bool (set by provider request builders when the thinking config sent takes no block_binding, so a drop_block retry would resend it unchanged - DO NOT SET THIS MANUALLY)
	BifrostContextKeyUserAgent                           BifrostContextKey = "bifrost-user-agent"                               // string (set by bifrost)
	BifrostContextKeyClientIP                            BifrostContextKey = "bifrost-client-ip"                                // string (caller IP: leftmost X-Forwarded-For, else X-Real-IP, else the TCP peer; set by bifrost - DO NOT SET THIS MANUALLY)
	BifrostContextKeyApp                                 BifrostContextKey = "app"                                              // string (canonical app key such as claude-code; set by plugins)
	BifrostContextKeySkipBudgetAndRateLimits             BifrostContextKey = "bifrost-skip-budget-and-rate-limits"              // bool (set by bifrost for read-only requests like list models that don't consume quota)
	BifrostContextKeySessionContinuation                 BifrostContextKey = "bifrost-session-continuation"                     // bool (a billing unit of an already-admitted session, e.g. a GPT Live window; not checked or counted as a request)
	BifrostContextKeyLiveSessionID                       BifrostContextKey = "bifrost-live-session-id"                          // string (set by the live transport on every billing unit: the session the unit belongs to; logging folds units into one row per session)
	BifrostContextKeyLiveUnit                            BifrostContextKey = "bifrost-live-unit"                                // string (set by the live transport: "voice" for a window of voice seconds, "backend" for one delegated Responses call)
	BifrostContextKeyLiveSessionStart                    BifrostContextKey = "bifrost-live-session-start"                       // bool (set by the live transport on the unit that opens the session)
	BifrostContextKeyLiveSessionEnd                      BifrostContextKey = "bifrost-live-session-end"                         // bool (set by the live transport on the unit that closes the session; its response output is the transcript)
	BifrostContextKeyLiveDelegationID                    BifrostContextKey = "bifrost-live-delegation-id"                       // string (set by the live transport on a backend unit: the delegation its response ran)
	BifrostContextKeyLiveDelegationStartMs               BifrostContextKey = "bifrost-live-delegation-start-ms"                 // int64 (set by the live transport on a backend unit: when its delegation began, on the session timeline)
	BifrostContextKeyLiveDelegationFailed                BifrostContextKey = "bifrost-live-delegation-failed"                   // bool (set by the live transport on a backend unit the provider refused to run a delegation on)
	BifrostContextKeySpeechSession                       BifrostContextKey = "bifrost-speech-session"                           // bool (set by the speech session transport on the one request a session is; logging records it as a speech.session row)
	BifrostContextKeySkipProviderCheck                   BifrostContextKey = "bifrost-skip-provider-check"                      // bool (set by the transport for requests that are evaluated but never routed, such as /inspect, where the provider is the intercepted upstream rather than an operator choice; skips the virtual key and access profile provider allowlists)
	BifrostContextKeySkipModelCheck                      BifrostContextKey = "bifrost-skip-model-check"                         // bool (set by the transport for requests that are evaluated but never routed, such as /inspect, where the model is the intercepted upstream model rather than an operator grant; skips the virtual key and access profile model allowlists)
	BifrostContextKeySkipVirtualKeyUsageTracking         BifrostContextKey = "bifrost-skip-virtual-key-usage-tracking"          // bool (set by governance callers to skip VK usage while preserving VK auth/attribution)
	BifrostContextKeyUsageNotCharged                     BifrostContextKey = "bifrost-usage-not-charged"                        // bool (set by the transport for a request paid outside the gateway, such as a ChatGPT sign-in passthrough call: governance charges it to no budget or rate limit and logging marks the row usage_not_charged; pair with BifrostContextKeySkipBudgetAndRateLimits - DO NOT SET THIS MANUALLY)
	BifrostContextKeyAdmitUngrantedUser                  BifrostContextKey = "bifrost-admit-ungranted-user"                     // bool (set by Warp: a signed-in user nothing grants access to is served ungoverned, as a key-less request is, instead of refused; a presented virtual key is still held to what it resolves to)
	BifrostContextKeyTraceID                             BifrostContextKey = "bifrost-trace-id"                                 // string (per-request trace store handle - set by tracing middleware or stream pre-hooks; use BifrostContextKeyExportTraceID for the W3C trace ID)
	BifrostContextKeyExportTraceID                       BifrostContextKey = "bifrost-export-trace-id"                          // string (W3C trace ID advertised to the caller via the x-bifrost-trace-id response header; equals the store handle when no traceparent was inherited - set by tracing middleware)
	BifrostContextKeySpanID                              BifrostContextKey = "bifrost-span-id"                                  // string (current span ID for child span creation - set by tracer)
	BifrostContextKeyParentSpanID                        BifrostContextKey = "bifrost-parent-span-id"                           // string (parent span ID from W3C traceparent header - set by tracing middleware)
	BifrostContextKeyStreamStartTime                     BifrostContextKey = "bifrost-stream-start-time"                        // time.Time (start time for streaming TTFT calculation - set by bifrost)
	BifrostContextKeyMCPRequestStartTime                 BifrostContextKey = "bifrost-mcp-request-start-time"                   // time.Time (MCP request start for logs and usage)
	BifrostContextKeyRequestStartTime                    BifrostContextKey = "bifrost-request-start-time"                       // time.Time (whole-request start for overhead, logs, and usage)
	BifrostContextKeyTracer                              BifrostContextKey = "bifrost-tracer"                                   // Tracer (tracer instance for completing deferred spans - set by bifrost)
	BifrostContextKeyModelCatalog                        BifrostContextKey = "bifrost-model-catalog"                            // ModelInfoProvider (model pricing/capability catalog backing ctx.GetModelInfo, ctx.CalculateCost and ctx.CalculateCostBreakdown - set by bifrost)
	BifrostContextKeyDeferTraceCompletion                BifrostContextKey = "bifrost-defer-trace-completion"                   // bool (signals trace completion should be deferred for streaming - set by streaming handlers)
	BifrostContextKeyTraceCompleter                      BifrostContextKey = "bifrost-trace-completer"                          // func([]PluginLogEntry) (callback to complete trace after streaming, receives transport plugin logs - set by tracing middleware)
	BifrostContextKeyAccumulatorID                       BifrostContextKey = "bifrost-accumulator-id"                           // string (ID for streaming accumulator lookup - set by tracer for accumulator operations)
	BifrostContextKeyMCPSessionID                        BifrostContextKey = "bifrost-mcp-session-id"                           // string (session-mode identity: any opaque value asserted by the caller via x-bf-mcp-session-id; binds the OAuth token row to subsequent /mcp calls when no VK or user is present)
	BifrostContextKeyMCPCallbackBaseURL                  BifrostContextKey = "bifrost-mcp-callback-base-url"                    // string (base URL like "https://host" — set by HTTP middleware. OAuth resolver appends /api/oauth/callback; headers resolver appends the workspace submit path. Used for both per-user OAuth and per-user headers auth flows)
	BifrostContextKeyMCPOAuthFlowBrowserBinding          BifrostContextKey = "bifrost-mcp-oauth-flow-browser-binding"           // string (the browser binding hash a per-user OAuth callback's cookie matched; the flow claim holds it, so a start from another browser after the check leaves the flow pending - set by the OAuth callback handler)
	BifrostContextKeyIsMCPGateway                        BifrostContextKey = "bifrost-is-mcp-gateway"                           // bool (true when request is being handled via the MCP gateway path)
	BifrostContextKeyHasEmittedMessageDelta              BifrostContextKey = "bifrost-has-emitted-message-delta"                // bool (tracks whether message_delta was already emitted during streaming - avoids duplicates)
	BifrostContextKeyAnthropicStreamDeltaPromptUsage     BifrostContextKey = "bifrost-anthropic-stream-delta-prompt-usage"      // string ledger ID (one per upstream Anthropic stream, opened by the shared Anthropic streaming reader and recording, PER CHUNK, which prompt-side usage counters that chunk's raw `message_delta` reported -- payload-blind field-presence evidence only, never a value). The Anthropic egress converter reads it so a terminal frame reports no prompt counter the upstream did not report: `input_tokens: 0` synthesized there overwrites the message_start figure in every accumulating client. Per chunk because the reader hands chunks to the egress over a buffered channel, so a later event's reading is taken while earlier chunks are still queued; per stream because chunk numbering restarts on every attempt. It is applied only to a frame of the request that opened it: Value reads through to a parent, and a derived sub-request's chunk numbering restarts, so a chunk number alone would let a caller's reading strip counters the sub-request's own frame reported. Only the ID is held here: the readings themselves live in a top-level store inside that provider, per AGENTS.md's rule that stream-sized state never sits on the context. The store is unexported, so nothing outside the provider can read or forge an entry.
	BifrostContextKeyGovernancePluginName                BifrostContextKey = "governance-plugin-name"                           // string (name of the governance plugin that processed the request - set by bifrost)
	BifrostContextKeyClusterNodeID                       BifrostContextKey = "bifrost-cluster-node-id"                          // string (cluster node ID for log attribution - set by enterprise server)
	BifrostContextKeyPromptsPluginName                   BifrostContextKey = "prompts-plugin-name"                              // string (name of the prompts plugin to use - set by bifrost - DO NOT SET THIS MANUALLY))
	BifrostContextKeyIsEnterprise                        BifrostContextKey = "is-enterprise"                                    // bool (set by bifrost - DO NOT SET THIS MANUALLY)
	BifrostContextKeyAvailableProviders                  BifrostContextKey = "available-providers"                              // []ModelProvider (set by internal bifrost components - DO NOT SET THIS MANUALLY))
	BifrostContextKeyStoreRawRequestResponse             BifrostContextKey = "bifrost-store-raw-request-response"               // bool (per-request override — read by bifrost.go, never overwritten)
	BifrostContextKeyCaptureRawRequest                   BifrostContextKey = "bifrost-capture-raw-request"                      // bool (set by bifrost - DO NOT SET THIS MANUALLY) — true when providers should capture raw request bytes
	BifrostContextKeyCaptureRawResponse                  BifrostContextKey = "bifrost-capture-raw-response"                     // bool (set by bifrost - DO NOT SET THIS MANUALLY) — true when providers should capture raw response bytes
	BifrostContextKeyCaptureRawErrorsOnly                BifrostContextKey = "bifrost-capture-raw-errors-only"                  // bool (set by bifrost - DO NOT SET THIS MANUALLY) — true when raw bytes are captured only on a failed provider attempt
	BifrostContextKeyDropRawRequestFromClient            BifrostContextKey = "bifrost-drop-raw-request-from-client"             // bool (set by bifrost - DO NOT SET THIS MANUALLY) — true when raw request should be stripped from the client-facing response
	BifrostContextKeyDropRawResponseFromClient           BifrostContextKey = "bifrost-drop-raw-response-from-client"            // bool (set by bifrost - DO NOT SET THIS MANUALLY) — true when raw response should be stripped from the client-facing response
	BifrostContextKeyShouldStoreRawInLogs                BifrostContextKey = "bifrost-should-store-raw-in-logs"                 // bool (set by bifrost - DO NOT SET THIS MANUALLY) — true when raw request/response should be persisted in log records
	BifrostContextKeyRelayContentCapture                 BifrostContextKey = "bifrost-relay-content-capture"                    // bool (set by the logging plugin's PreRelayHook - DO NOT SET THIS MANUALLY) — true when core/relay should keep the streamed reply's bytes for the log row: the plugin's content policy as it stood at the pre-hook, or provisionally while governance has yet to decide, exactly as LLM input capture is gated
	BifrostContextKeyRelayActivity                       BifrostContextKey = "bifrost-relay-activity"                           // *atomic.Int64 (set by the logging plugin's PreRelayHook - DO NOT SET THIS MANUALLY) — unix nanos of the last forwarded stream chunk, stored by core/relay so the plugin's stale sweep keeps a live stream's pending row, as LastActivity does for LLM streams
	BifrostContextKeyRetryDBFetch                        BifrostContextKey = "bifrost-retry-db-fetch"                           // bool (set by bifrost - DO NOT SET THIS MANUALLY)
	BifrostContextKeyIsCustomProvider                    BifrostContextKey = "bifrost-is-custom-provider"                       // bool (set by bifrost - DO NOT SET THIS MANUALLY)
	BifrostContextKeyBaseProviderType                    BifrostContextKey = "bifrost-base-provider-type"                       // ModelProvider (set by bifrost - DO NOT SET THIS MANUALLY) — built-in provider backing this attempt (custom providers resolve to their BaseProviderType)
	BifrostContextKeyDoesNotSendDoneMarker               BifrostContextKey = "bifrost-does-not-send-done-marker"                // bool (set by bifrost from custom_provider_config.does_not_send_done_marker - DO NOT SET THIS MANUALLY) — ends the SSE read loop on finish_reason instead of waiting for [DONE]
	BifrostContextKeyWaitForUsage                        BifrostContextKey = "bifrost-wait-for-usage"                           // bool (set by bifrost from custom_provider_config.wait_for_usage - DO NOT SET THIS MANUALLY) — keeps the SSE read loop open past finish_reason until the trailing usage-only chunk arrives
	BifrostContextKeyCompleteOnClientDisconnect          BifrostContextKey = "bifrost-complete-on-client-disconnect"            // bool (set by bifrost per attempt from on_client_disconnect - DO NOT SET THIS MANUALLY) — the transport lets the upstream call finish when the client leaves
	BifrostContextKeyClientDisconnectOverride            BifrostContextKey = "bifrost-client-disconnect-override"               // ClientDisconnectMode "cancel" or "complete" (settable by plugins) — overrides the provider's on_client_disconnect for this request
	BifrostContextKeyClientDisconnected                  BifrostContextKey = "bifrost-client-disconnected"                      // bool (set by the transport) — the client left and the upstream call was kept running; core skips retries and fallbacks
	BifrostContextKeyHTTPRequestType                     BifrostContextKey = "bifrost-http-request-type"                        // RequestType (set by bifrost - DO NOT SET THIS MANUALLY)
	BifrostContextKeyHTTPRoute                           BifrostContextKey = "bifrost-http-route"                               // string (set by bifrost - DO NOT SET THIS MANUALLY — matched route template, set by HTTP transport; used as the low-cardinality metrics `path` label)
	BifrostContextKeyPassthroughExtraParams              BifrostContextKey = "bifrost-passthrough-extra-params"                 // bool
	BifrostContextKeyInteractionsAPI                     BifrostContextKey = "bifrost-interactions-api"                         // bool (set by the GenAI Interactions route) — Gemini and Vertex serve the Responses request on /interactions instead of generateContent
	BifrostContextKeyInteractionsLocation                BifrostContextKey = "bifrost-interactions-location"                    // string (set by the GenAI Interactions route): the location a Vertex path names, used to choose a key
	BifrostContextKeyInteractionsProject                 BifrostContextKey = "bifrost-interactions-project"                     // string (set by the GenAI Interactions route): the project a Vertex path names, used to choose a key
	BifrostContextKeyGenAITranslationRefusal             BifrostContextKey = "bifrost-genai-translation-refusal"                // string (set by the GenAI Interactions route): why the request cannot be translated for a provider outside Google's family
	BifrostContextKeyResponsesToolPricingContext         BifrostContextKey = "bifrost-responses-tool-pricing-context"           // string (set by the provider - DO NOT SET THIS MANUALLY) - the tool settings of a background Responses create that pricing reads, kept for its settlement
	BifrostContextKeyAzureDeploymentAPIVersion           BifrostContextKey = "bifrost-azure-deployment-api-version"             // string (the api-version the caller sent on the Azure deployments route)
	BifrostContextKeyRoutingEnginesUsed                  BifrostContextKey = "bifrost-routing-engines-used"                     // []string (set by bifrost - DO NOT SET THIS MANUALLY) - list of routing engines used ("model-router", "governance", "loadbalancing", etc.)
	BifrostContextKeyRoutingEngineLogs                   BifrostContextKey = "bifrost-routing-engine-logs"                      // []RoutingEngineLogEntry (set by bifrost - DO NOT SET THIS MANUALLY) - list of routing engine log entries
	BifrostContextKeyTransportPluginLogs                 BifrostContextKey = "bifrost-transport-plugin-logs"                    // []PluginLogEntry (transport-layer plugin logs accumulated during HTTP transport hooks)
	BifrostContextKeyTransportPostHookCompleter          BifrostContextKey = "bifrost-transport-posthook-completer"             // func() (callback to run HTTPTransportPostHook after streaming - set by transport interceptor middleware)
	BifrostContextKeySkipPluginPipeline                  BifrostContextKey = "bifrost-skip-plugin-pipeline"                     // bool - skip plugin pipeline for the request
	BifrostContextKeyParentRequestID                     BifrostContextKey = "bifrost-parent-request-id"                        // string (parent linkage for grouped request logs like realtime turns)
	BifrostContextKeyRealtimeSessionID                   BifrostContextKey = "bifrost-realtime-session-id"                      // string
	BifrostContextKeyRealtimeProviderSessionID           BifrostContextKey = "bifrost-realtime-provider-session-id"             // string
	BifrostContextKeyRealtimeSource                      BifrostContextKey = "bifrost-realtime-source"                          // string ("ei" or "lm")
	BifrostContextKeyRealtimeEventType                   BifrostContextKey = "bifrost-realtime-event-type"                      // string
	BifrostContextKeyRealtimeConnectionID                BifrostContextKey = "bifrost-realtime-connection-id"                   // string; transport-owned connection ID
	BifrostContextKeyRealtimeTransport                   BifrostContextKey = "bifrost-realtime-transport"                       // string ("websocket" or "webrtc")
	BifrostContextKeyProcessingRegion                    BifrostContextKey = "bifrost-processing-region"                        // ProcessingRegion of the upstream connection serving a WebSocket or realtime turn, recorded by the transport that dialed it
	BifrostContextKeyA2ADownstreamTransport              BifrostContextKey = "bifrost-a2a-downstream-transport"                 // string (A2A binding accepted by the gateway)
	BifrostContextKeyA2ARequestOrigin                    BifrostContextKey = "bifrost-a2a-request-origin"                       // string (absolute HTTP origin used to reach the Agent Gateway)
	BifrostContextKeyA2AUpstreamTransport                BifrostContextKey = "bifrost-a2a-upstream-transport"                   // string (A2A binding selected for the upstream agent)
	BifrostContextKeyRealtimeVoice                       BifrostContextKey = "bifrost-realtime-voice"                           // string
	BifrostContextKeyRealtimePricingSurface              BifrostContextKey = "bifrost-realtime-pricing-surface"                 // PricingSurface (set by the provider when it opens the realtime session)
	BifrostIsAsyncRequest                                BifrostContextKey = "bifrost-is-async-request"                         // bool (set by bifrost - DO NOT SET THIS MANUALLY)) - whether the request is an async request (only used in gateway)
	BifrostContextKeyRequestHeaders                      BifrostContextKey = "bifrost-request-headers"                          // map[string]string (all request headers with lowercased keys)
	BifrostContextKeyRequestQuery                        BifrostContextKey = "bifrost-request-query"                            // map[string]string (request query params with lowercased keys; consumed by governance routing CEL rules)
	BifrostContextKeyRoutingAllowedProviders             BifrostContextKey = "bifrost-routing-allowed-providers"                // []ModelProvider; when set, downstream routing layers (enterprise LB, model-catalog-resolver) must intersect their candidate providers with this set. Plugins set this when they have an opinion about which providers are valid for the request — even if they couldn't pick one themselves. Empty slice means "no provider is permitted" (fail-closed).
	BifrostContextKeyAllowPerRequestStorageOverride      BifrostContextKey = "bifrost-allow-per-request-storage-override"       // bool (set by transport from config — gates whether x-bf-disable-content-logging and x-bf-store-raw-request-response per-request overrides are honored)
	BifrostContextKeyAllowPerRequestRawOverride          BifrostContextKey = "bifrost-allow-per-request-raw-override"           // bool (set by transport from config — gates whether x-bf-send-back-raw-request and x-bf-send-back-raw-response per-request overrides are honored)
	BifrostContextKeyGuardrailMetadata                   BifrostContextKey = "bifrost-guardrail-debug"                          // *BifrostGuardrailMetadata (set by enterprise guardrails plugin - DO NOT SET THIS MANUALLY)
	BifrostContextKeyGuardrailHeaders                    BifrostContextKey = "bifrost-guardrail-headers"                        // map[string]string (the headers guardrail rules match against as `headers`; set by the guardrails HTTP pre-hook, or by an in-process caller that sends no HTTP request, such as Warp)
	BifrostContextKeyCacheMetadata                       BifrostContextKey = "bifrost-cache-debug"                              // *BifrostCacheMetadata (set by semantic cache plugin - DO NOT SET THIS MANUALLY)
	BifrostContextKeyCacheLookup                         BifrostContextKey = "bifrost-cache-lookup"                             // *BifrostCacheMetadata (the semantic cache lookup's outcome, known before the response starts; read for stream response headers - set by semantic cache plugin)
	BifrostContextKeyRoutingMetadata                     BifrostContextKey = "bifrost-routing-metadata"                         // *BifrostRoutingMetadata (set by routing plugin - DO NOT SET THIS MANUALLY)
	BifrostContextKeyRedactionData                       BifrostContextKey = "bifrost-redaction-data"                           // RedactionData (set by enterprise guardrails plugin - DO NOT SET THIS MANUALLY)
	BifrostContextKeyDisableContentLogging               BifrostContextKey = "x-bf-disable-content-logging"                     // bool (per-request override for content logging; only honored when BifrostContextKeyAllowPerRequestStorageOverride is true. When retain_content_in_object_storage is on, disabled content is still offloaded to object storage as hidden instead of dropped)
	BifrostContextKeySkipListModelsGovernanceFiltering   BifrostContextKey = "bifrost-skip-list-models-governance-filtering"    // bool (set by bifrost - DO NOT SET THIS MANUALLY))
	BifrostContextKeySCIMClaims                          BifrostContextKey = "scim_claims"
	BifrostContextKeyAuthCredential                      BifrostContextKey = "bifrost-auth-credential"            // schemas.Credential (what the request authenticated by, other than a virtual key presented in a header: set by the middleware that verified it, with the kind it names and the id it verified; read once when the request context settles who the request is)
	BifrostContextKeyMCPInboundBearer                    BifrostContextKey = "bifrost-mcp-inbound-bearer"         // string (the caller's validated identity-provider token, used as the subject of delegated token exchange; set by the upstream auth layer - DO NOT SET THIS MANUALLY. SECURITY: live credential - never log its value)
	BifrostContextKeyMCPInboundBearerOmitted             BifrostContextKey = "bifrost-mcp-inbound-bearer-omitted" // MCPInboundBearerOmittedReason (why a request that presented an identity-provider token carries no delegated-exchange subject; set by the upstream auth layer - DO NOT SET THIS MANUALLY)
	BifrostContextKeyQueryScope                          BifrostContextKey = "bifrost-query-scope"                // configstore.QueryScope (func that mutates a query; set by upstream wrapper - DO NOT SET THIS MANUALLY)
	BifrostContextKeyDimensionScope                      BifrostContextKey = "bifrost-dimension-scope"            // queryscope.DimensionScope (bounds the VALUES of a grouping dimension; set by upstream wrapper - DO NOT SET THIS MANUALLY)
	BifrostContextKeyVisibilityFilterProvider            BifrostContextKey = "bifrost-visibility-filter-provider" // DEPRECATED: replaced by BifrostContextKeyQueryScope. Will be removed once all callers migrate.
	BifrostContextKeyTargetUserID                        BifrostContextKey = "target_user_id"
	BifrostContextKeyIsAzureUserAgent                    BifrostContextKey = "bifrost-is-azure-user-agent" // bool (set by bifrost - DO NOT SET THIS MANUALLY)) - whether the request is an Azure user agent (only used in gateway)
	BifrostContextKeyUserRoleID                          BifrostContextKey = "bifrost-user-role-id"
	BifrostContextKeyRuntimeVersion                      BifrostContextKey = "bifrost-runtime-version" // string (this build's version; set at server bootstrap - DO NOT SET THIS MANUALLY)
	BifrostContextKeyVideoOutputRequested                BifrostContextKey = "bifrost-video-output-requested"
	BifrostContextKeyValidateKeys                        BifrostContextKey = "bifrost-validate-keys"                      // bool (triggers additional key validation during provider add/update)
	BifrostContextKeyProviderResponseHeaders             BifrostContextKey = "bifrost-provider-response-headers"          // map[string]string (set by provider handlers for response header forwarding)
	BifrostContextKeyDroppedUnsupportedTools             BifrostContextKey = "bifrost-dropped-unsupported-tools"          // []string (set by provider request builders — tool type strings silently dropped because the target provider/model doesn't support them)
	BifrostContextKeySafeguardsSent                      BifrostContextKey = "bifrost-safeguards-sent"                    // bool (set by the Anthropic request builder when the body sent upstream carries safeguards; cleared per fallback attempt)
	BifrostContextKeyMCPAddedTools                       BifrostContextKey = "bifrost-mcp-added-tools"                    // []string (set by bifrost - DO NOT SET THIS MANUALLY)) - list of tools added to the request by MCP, all the tool are in the format "clientName-toolName"
	BifrostContextKeyMCPInstructionsInjected             BifrostContextKey = "bifrost-mcp-instructions-injected"          // bool (set by bifrost - DO NOT SET THIS MANUALLY) - guards the agent loop from stacking the instructions block on every turn
	BifrostContextKeyMCPInstructionsText                 BifrostContextKey = "bifrost-mcp-instructions-text"              // *string (set by bifrost - DO NOT SET THIS MANUALLY) - the injected instructions block, so prompt-cache placement can skip it
	BifrostContextKeyMCPAgentServedRoute                 BifrostContextKey = "bifrost-mcp-agent-served-route"             // *RoutingInfo (set by the MCP agent loop - DO NOT SET THIS MANUALLY) - route that served turn 1; marks a continuation turn
	BifrostContextKeyLargePayloadMode                    BifrostContextKey = "bifrost-large-payload-mode"                 // bool (set by bifrost - DO NOT SET THIS MANUALLY)) indicates large payload streaming mode is active
	BifrostContextKeyLargePayloadReader                  BifrostContextKey = "bifrost-large-payload-reader"               // io.Reader (set by bifrost - DO NOT SET THIS MANUALLY)) upstream reader for large payloads
	BifrostContextKeyLargePayloadContentLength           BifrostContextKey = "bifrost-large-payload-content-length"       // int (set by bifrost - DO NOT SET THIS MANUALLY)) content length for large payloads
	BifrostContextKeyLargePayloadContentType             BifrostContextKey = "bifrost-large-payload-content-type"         // string (set by enterprise - DO NOT SET THIS MANUALLY)) original content type for large payload passthrough
	BifrostContextKeyLargePayloadMetadata                BifrostContextKey = "bifrost-large-payload-metadata"             // *LargePayloadMetadata (set by bifrost - DO NOT SET THIS MANUALLY)) routing metadata for large payloads
	BifrostContextKeyLargePayloadRequestThreshold        BifrostContextKey = "bifrost-large-payload-request-threshold"    // int64 (set by enterprise - DO NOT SET THIS MANUALLY)) request threshold used by transport heuristics
	BifrostContextKeyLargeResponseMode                   BifrostContextKey = "bifrost-large-response-mode"                // bool (set by bifrost - DO NOT SET THIS MANUALLY)) indicates large response streaming mode is active
	BifrostContextKeyLargePayloadRequestPreview          BifrostContextKey = "bifrost-large-payload-request-preview"      // string (set by bifrost - DO NOT SET THIS MANUALLY)) truncated request body preview for logging
	BifrostContextKeyLargePayloadResponsePreview         BifrostContextKey = "bifrost-large-payload-response-preview"     // string (set by bifrost - DO NOT SET THIS MANUALLY)) truncated response body preview for logging
	BifrostContextKeyLargeResponseReader                 BifrostContextKey = "bifrost-large-response-reader"              // io.ReadCloser (set by bifrost - DO NOT SET THIS MANUALLY)) upstream reader for large responses
	BifrostContextKeyLargeResponseContentLength          BifrostContextKey = "bifrost-large-response-content-length"      // int (set by bifrost - DO NOT SET THIS MANUALLY)) content length for large responses
	BifrostContextKeyLargeResponseContentType            BifrostContextKey = "bifrost-large-response-content-type"        // string (set by bifrost - DO NOT SET THIS MANUALLY)) upstream content type for large responses
	BifrostContextKeyLargeResponseContentDisposition     BifrostContextKey = "bifrost-large-response-content-disposition" // string (set by bifrost - DO NOT SET THIS MANUALLY)) downstream content disposition for large responses
	BifrostContextKeyLargeResponseThreshold              BifrostContextKey = "bifrost-large-response-threshold"           // int64 (set by enterprise - DO NOT SET THIS MANUALLY)) threshold for response streaming
	BifrostContextKeyLargePayloadPrefetchSize            BifrostContextKey = "bifrost-large-payload-prefetch-size"        // int (set by enterprise - DO NOT SET THIS MANUALLY)) prefetch buffer size for metadata extraction from large responses
	BifrostContextKeyDeferredUsage                       BifrostContextKey = "bifrost-deferred-usage"                     // chan *BifrostLLMUsage (set by provider Phase B — delivers usage after response streaming completes)
	BifrostContextKeyDeferredGuardrail                   BifrostContextKey = "bifrost-deferred-guardrail"                 // *DeferredGuardrailResult (set by enterprise guardrails plugin — output guardrail results that finish after the response was delivered; the log writer holds the row until they land)
	BifrostContextKeyStreamAccumulatedUsage              BifrostContextKey = "bifrost-stream-accumulated-usage"           // *BifrostLLMUsage handle, set ONCE by a streaming provider and mutated in place as usage arrives; read on cancel/timeout to bill partial usage that the provider already consumed
	BifrostContextKeyStreamProviderJob                   BifrostContextKey = "bifrost-stream-provider-job"                // *BifrostPassthroughJob (set by a streaming provider - DO NOT SET THIS MANUALLY) - the stored run a background create started, so an error that ends the stream still reports it
	BifrostContextKeyJobAccounting                       BifrostContextKey = "bifrost-job-accounting"                     // bool (set by the logging plugin) - job accounting settles the runs this request reports, so their usage moves off the request
	BifrostContextKeyStreamUsageProvisional              BifrostContextKey = "bifrost-stream-usage-provisional"           // bool (set by the Anthropic stream handlers - DO NOT SET THIS MANUALLY) - true while only the provisional message_start usage has arrived this attempt
	BifrostContextKeyDeferredLargePayloadMetadata        BifrostContextKey = "bifrost-deferred-large-payload-metadata"    // <-chan *LargePayloadMetadata (set by enterprise Phase B request — delivers metadata after body streaming)
	BifrostContextKeySSEReaderFactory                    BifrostContextKey = "bifrost-sse-reader-factory"                 // *providerUtils.SSEReaderFactory (set by enterprise — replaces default bufio.Scanner SSE readers with streaming readers)
	BifrostContextKeySessionID                           BifrostContextKey = "bifrost-session-id"                         // string session ID for the request (session stickiness)
	BifrostContextKeySessionTTL                          BifrostContextKey = "bifrost-session-ttl"                        // time.Duration session TTL for the request (session stickiness)
	BifrostContextKeyOpencodeSession                     BifrostContextKey = "bifrost-opencode-session"                   // string (resolved x-opencode-session value, namespaced per virtual key ID; set once per request by the egress transport for the OpenCode provider family - DO NOT SET MANUALLY)
	BifrostContextKeySessionAffinity                     BifrostContextKey = "bifrost-session-affinity"                   // bool: whether the request lets its session decide where it goes (default true)
	BifrostContextKeyFileStore                           BifrostContextKey = "bifrost-file-store"                         // FileStore (x-bf-file-store): which of a provider's file stores a file operation addresses
	BifrostContextKeyMCPExtraHeaders                     BifrostContextKey = "bifrost-mcp-extra-headers"                  // map[string][]string (these headers are forwarded only to the MCP while tool execution if they are in the allowlist of the MCP client)
	BifrostContextKeyMCPLogID                            BifrostContextKey = "bifrost-mcp-log-id"                         // string (unique UUID for each MCP tool log entry - set per goroutine by agent executor - DO NOT SET THIS MANUALLY)
	BifrostContextKeyMCPUnattendedExecution              BifrostContextKey = "bifrost-mcp-unattended-execution"           // bool (set by the agent executor - DO NOT SET THIS MANUALLY) - true when a tool call runs without human approval, so Code Mode enforces tools_to_auto_execute on every nested call
	BifrostContextKeyStreamTurnPending                   BifrostContextKey = "bifrost-stream-turn-pending"                // bool (set by bifrost - DO NOT SET THIS MANUALLY) - true while a provider-injected tool loop will start another upstream stream after the current one ends; the request's LLM span stays open until the client stream's last chunk
	BifrostContextKeyInjectedToolsExecuted               BifrostContextKey = "bifrost-injected-tools-executed"            // bool (set by bifrost - DO NOT SET THIS MANUALLY) - the current attempt ran a provider-injected tool: it is not retried, and its response is assembled across turns
	BifrostContextKeyMCPHealthCheckRequest               BifrostContextKey = "bifrost-mcp-health-check-request"           // bool (set by bifrost - DO NOT SET THIS MANUALLY) - true when the MCP connect/ping/list-tools request was generated by bifrost itself (periodic health checks, or the admin connection-verification probe) rather than originating from a caller
	BifrostContextKeyMCPCallerCapabilities               BifrostContextKey = "bifrost-mcp-caller-capabilities"            // *mcp.ClientCapabilities (set by the MCP gateway - DO NOT SET THIS MANUALLY) - what the downstream MCP client declared on this request (2026-07-28 only)
	BifrostContextKeyMCPToolListing                      BifrostContextKey = "bifrost-mcp-tool-listing"                   // string (set by bifrost - DO NOT SET THIS MANUALLY) - overrides which tools an MCP tool listing includes: "model" (code mode), "all" or "gateway" (the gateway's sync)
	BifrostContextKeyMCPGatewayClient                    BifrostContextKey = "bifrost-mcp-gateway-client"                 // string (set by the MCP gateway - DO NOT SET THIS MANUALLY) - the one MCP client a /mcp/<slug> request serves
	BifrostContextKeyMCPInputResumption                  BifrostContextKey = "bifrost-mcp-input-resumption"               // *mcp.MultiRoundTripParams (set by the MCP gateway - DO NOT SET THIS MANUALLY) - the caller's answers and requestState when it retries a tools/call that needed input
	BifrostContextKeyMCPRoundTripID                      BifrostContextKey = "bifrost-mcp-round-trip-id"                  // string (set by the MCP gateway - DO NOT SET THIS MANUALLY) - the round-trip id a caller's retry carried in its requestState
	BifrostContextKeyMCPProgressReporter                 BifrostContextKey = "bifrost-mcp-progress-reporter"              // mcp.ProgressReporter (set by the MCP gateway - DO NOT SET THIS MANUALLY) - relays an upstream's progress on a tools/call to the caller that sent a progressToken
	BifrostContextKeyMCPRequestedToolName                BifrostContextKey = "bifrost-mcp-requested-tool-name"            // string (set by the MCP gateway - DO NOT SET THIS MANUALLY) - the server-given name a caller used when the gateway resolved it to a Bifrost tool name
	BifrostContextKeyMCPToolUIResourceURI                BifrostContextKey = "bifrost-mcp-tool-ui-resource-uri"           // string (set by bifrost - DO NOT SET THIS MANUALLY) - the ui:// resource the MCP Apps tool being executed opens
	BifrostContextKeyMCPToolAppOnly                      BifrostContextKey = "bifrost-mcp-tool-app-only"                  // bool (set by bifrost - DO NOT SET THIS MANUALLY) - the MCP tool being executed is visible only to MCP Apps
	BifrostContextKeyCompatConvertTextToChat             BifrostContextKey = "bifrost-compat-convert-text-to-chat"        // bool (per-request override from x-bf-compat header)
	BifrostContextKeyCompatConvertChatToResponses        BifrostContextKey = "bifrost-compat-convert-chat-to-responses"   // bool (per-request override from x-bf-compat header)
	BifrostContextKeyCompatShouldDropParams              BifrostContextKey = "bifrost-compat-should-drop-params"          // bool (per-request override from x-bf-compat header)
	BifrostContextKeyCompatShouldConvertParams           BifrostContextKey = "bifrost-compat-should-convert-params"       // bool (per-request override from x-bf-compat header)
	BifrostContextKeyCompatAzureDeepseek                 BifrostContextKey = "bifrost-compat-azure-deepseek"              // bool (per-request override from x-bf-compat header)
	BifrostContextKeyCompatForceReasoningOnlyToResponses BifrostContextKey = "bifrost-compat-reasoning-only-to-responses" // bool (per-request override from x-bf-compat header)
	BifrostContextKeyCompatConvertDecisionToResponses    BifrostContextKey = "bifrost-compat-decision-to-responses"       // bool (per-request override from x-bf-compat header)
	BifrostContextKeyCompatConfiguredDecisionEmulation   BifrostContextKey = "bifrost-compat-decision-configured"         // bool (set by compat plugin on every decision request - DO NOT SET THIS MANUALLY) - its convert_decision_to_responses setting for this request, kept apart from the caller's override above
	BifrostContextKeySupportsAssistantPrefill            BifrostContextKey = "bifrost-supports-assistant-prefill"         // bool (set by compat plugin) - if model supports assistant prefill
	BifrostContextKeyDisableStore                        BifrostContextKey = "bifrost-disable-store"                      // bool (set by the provider for its attempt) - forces store=false on the converted OpenAI-compatible chat or Responses request
	BifrostContextKeyCompatDroppedParams                 BifrostContextKey = "bifrost-compat-dropped-params"              // []string (set by compat plugin) - params stripped from the request because the model catalog did not allowlist them; read back in PostLLMHook to populate extra_fields.dropped_compat_plugin_params
	BifrostContextKeyAttemptTrail                        BifrostContextKey = "bifrost-attempt-trail"                      // []KeyAttemptRecord (set by bifrost - DO NOT SET THIS MANUALLY) - per-attempt key selection history
	BifrostContextKeyDimensions                          BifrostContextKey = "bifrost-dimensions"                         // map[string]string (set by HTTP transport from x-bf-dim-* headers) BifrostContextKeyDimensions holds per-request key/value dimensions supplied via x-bf-dim-<key> request headers. These dimensions are forwarded to internal logs (as metadata)
	BifrostContextKeyLoadBalancerAttempt                 BifrostContextKey = "bifrost-lb-attempt"                         // map[string]string (set by the enterprise load balancer plugin - DO NOT SET THIS MANUALLY) - flat, string-valued routing decision for the current attempt, every key prefixed with LoadBalancerMetadataPrefix; the logging plugin merges it into the log row's metadata, and a key-selection decision overwrites the previous attempt's value on the shared context
	IsAPIKeyAuthContextKey                               BifrostContextKey = "is_api_key_auth"
	IsLocalAdminContextKey                               BifrostContextKey = "is_local_admin"                    // bool (set by auth middleware when password-based auth succeeds - local admin user bypasses RBAC)
	BifrostContextKeyAuthBypassed                        BifrostContextKey = "bifrost-auth-bypassed"             // bool (set by auth middleware ONLY when dashboard/admin auth is unconfigured or disabled and the request was let through without any credential check - distinct from IsLocalAdminContextKey, which is also set on genuinely authenticated sessions; handlers gating especially dangerous capabilities (e.g. native plugin/subprocess loading) should check this, not IsLocalAdminContextKey)
	BifrostContextKeySetupTokenAuthenticated             BifrostContextKey = "bifrost-setup-token-authenticated" // bool (set by the OSS setup-lock middleware when dashboard auth is not active and the request carried the operator's setup token - a real credential check, so handlers treat it as genuine auth rather than the fail-open bypass)
	BifrostContextKeyPassthroughOverridesPresent         BifrostContextKey = "passthrough_overrides_present"     // bool (set by HTTP transport) - passthrough raw request requested
	BifrostContextKeyConnectionClosed                    BifrostContextKey = "connection_closed"
	BifrostContextKeyStreamBodyExhausted                 BifrostContextKey = "stream_body_exhausted"          // bool (set by bifrost - DO NOT SET THIS MANUALLY) - upstream body was read to EOF, so cleanup must not drain it again
	BifrostContextKeyStreamParkedAfterFinish             BifrostContextKey = "stream_parked_after_finish"     // bool (set by bifrost - DO NOT SET THIS MANUALLY) - reader stopped on a heartbeat after finish_reason with the body still open, so cleanup must abandon the connection instead of draining it
	BifrostContextKeyTempTokenScope                      BifrostContextKey = "bifrost-temp-token-scope"       // string (set by auth middleware when a temp token authorized the request - names the scope from the temptoken registry)
	BifrostContextKeyTempTokenResourceID                 BifrostContextKey = "bifrost-temp-token-resource-id" // string (set by auth middleware alongside the scope - the resource_id the token is bound to, e.g. an OAuth flow ID for mcp_auth)
	BifrostContextKeyAsyncWebhookEndpoint                BifrostContextKey = "bifrost-async-webhook-endpoint" // string (webhook endpoint name to notify when an async job finishes - carried as-is from the x-bf-async-webhook header; the submit path resolves and validates it before the job is created)
	BifrostContextKeyUpstreamLatency                     BifrostContextKey = "bifrost-upstream-latency"       // *upstreamAccumulator nanoseconds (set by bifrost - DO NOT SET THIS MANUALLY) - cumulative time blocked on provider sockets across every attempt, plus the current attempt's start mark; subtract from total to get Bifrost overhead
	BifrostContextKeyStreamOverhead                      BifrostContextKey = "bifrost-stream-overhead"        // *streamOverhead (set by bifrost - DO NOT SET THIS MANUALLY) - per-chunk stream conversion CPU and downstream backpressure, carved out of the overhead breakdown's "core" bucket
)

// Request attribution keys the Grant now carries. They are kept only for readers that have not
// moved to the Grant yet; new code reads the Grant.
//
// Nil checks. The replacements below say where each value lives, not code to paste: every step can
// be absent. ctx.Grant() is nil when nothing governs the request, Identity() and Limits() are nil
// until they are settled, VirtualKey(), User() and Project() are nil when unknown, and Teams(),
// Customers() and BusinessUnits() are empty when unknown. Check each before reading through it, and
// check a list's length before taking [0].
//
// Parity. The keys and the Grant's identity are written at different points, so a key can hold a
// value the identity does not:
//   - User() is the user the request authenticated as, through a user token or session. A request
//     made with a virtual key goes by the key: VirtualKey() names the key and User() stays nil, even
//     when the key is assigned to a user and BifrostContextKeyUserID names that user.
//   - Teams() and Customers() hold what the presented virtual key belongs to. The team, customer and
//     business unit keys can also hold entities the request is attributed to through its user, which
//     the identity does not carry, and BusinessUnits() can be empty while a business unit key is set.
//   - The identity is completed only once it has been settled. A context built without a settled
//     identity, or a value learned after it was settled, can reach the keys alone.
//
// A reader that must keep answering for such requests reads the Grant first and falls back to the key
// while the key is still written.
const (
	// string (the virtual key ID (set by governance - DO NOT SET THIS MANUALLY))
	//
	// Deprecated: use ctx.Grant().Identity().VirtualKey().ID instead, checking Grant(), Identity()
	// and VirtualKey() for nil.
	BifrostContextKeyGovernanceVirtualKeyID BifrostContextKey = "bifrost-governance-virtual-key-id"

	// string (the virtual key name (set by governance - DO NOT SET THIS MANUALLY))
	//
	// Deprecated: use ctx.Grant().Identity().VirtualKey().Name instead, checking Grant(), Identity()
	// and VirtualKey() for nil.
	BifrostContextKeyGovernanceVirtualKeyName BifrostContextKey = "bifrost-governance-virtual-key-name"

	// bool (set by governance - DO NOT SET THIS MANUALLY). True when access settled on a resolved
	// virtual key. Providers then accept a caller-named storage location (read or written with the
	// key's own cloud credentials) only when a key lists it, or lists none and sets allow_any_bucket.
	// Read it with RestrictsCallerStorageLocations. No public writer sets or clears it, at any time;
	// only RestrictCallerStorageLocations turns it on, never off.
	BifrostContextKeyRestrictCallerStorageLocations BifrostContextKey = "bifrost-restrict-caller-storage-locations"

	// string (the team ID (set by governance - DO NOT SET THIS MANUALLY))
	//
	// Deprecated: use ctx.Grant().Identity().Teams()[0].ID instead, checking Grant() and Identity()
	// for nil and Teams() for length. Teams() holds the presented virtual key's team only; this key
	// can also name a team the request is attributed to through its user.
	BifrostContextKeyGovernanceTeamID BifrostContextKey = "bifrost-governance-team-id"

	// string (the team name (set by governance - DO NOT SET THIS MANUALLY))
	//
	// Deprecated: use ctx.Grant().Identity().Teams()[0].Name instead, with the same checks and the
	// same caveat as BifrostContextKeyGovernanceTeamID.
	BifrostContextKeyGovernanceTeamName BifrostContextKey = "bifrost-governance-team-name"

	// string (the customer ID (set by governance - DO NOT SET THIS MANUALLY))
	//
	// Deprecated: use ctx.Grant().Identity().Customers()[0].ID instead, checking Grant() and
	// Identity() for nil and Customers() for length. Customers() holds the presented virtual key's
	// customers only; this key can also name a customer the request is attributed to through its user.
	BifrostContextKeyGovernanceCustomerID BifrostContextKey = "bifrost-governance-customer-id"

	// string (the customer name (set by governance - DO NOT SET THIS MANUALLY))
	//
	// Deprecated: use ctx.Grant().Identity().Customers()[0].Name instead, with the same checks and
	// the same caveat as BifrostContextKeyGovernanceCustomerID.
	BifrostContextKeyGovernanceCustomerName BifrostContextKey = "bifrost-governance-customer-name"

	// string (the business unit ID (set by governance - DO NOT SET THIS MANUALLY))
	//
	// Deprecated: use ctx.Grant().Identity().BusinessUnits()[0].ID instead, checking Grant() and
	// Identity() for nil and BusinessUnits() for length. BusinessUnits() can be empty while this key
	// is set.
	BifrostContextKeyGovernanceBusinessUnitID BifrostContextKey = "bifrost-governance-business-unit-id"

	// string (the business unit name (set by governance - DO NOT SET THIS MANUALLY))
	//
	// Deprecated: use ctx.Grant().Identity().BusinessUnits()[0].Name instead, with the same checks
	// and the same caveat as BifrostContextKeyGovernanceBusinessUnitID.
	BifrostContextKeyGovernanceBusinessUnitName BifrostContextKey = "bifrost-governance-business-unit-name"

	// []string (every team the request is attributed to; set by governance - DO NOT SET THIS MANUALLY)
	//
	// Deprecated: use the IDs of ctx.Grant().Identity().Teams() instead, checking Grant() and
	// Identity() for nil. Teams() can hold fewer teams than this key: see BifrostContextKeyGovernanceTeamID.
	BifrostContextKeyGovernanceTeamIDs BifrostContextKey = "bifrost-governance-team-ids"

	// []string (display names, aligned with team-ids; set by governance - DO NOT SET THIS MANUALLY)
	//
	// Deprecated: use the Names of ctx.Grant().Identity().Teams() instead, with the same checks and
	// the same caveat as BifrostContextKeyGovernanceTeamIDs.
	BifrostContextKeyGovernanceTeamNames BifrostContextKey = "bifrost-governance-team-names"

	// []string (every business unit the request is attributed to; set by governance - DO NOT SET THIS MANUALLY)
	//
	// Deprecated: use the IDs of ctx.Grant().Identity().BusinessUnits() instead, checking Grant() and
	// Identity() for nil. BusinessUnits() can be empty while this key is set.
	BifrostContextKeyGovernanceBusinessUnitIDs BifrostContextKey = "bifrost-governance-business-unit-ids"

	// []string (display names, aligned with business-unit-ids; set by governance - DO NOT SET THIS MANUALLY)
	//
	// Deprecated: use the Names of ctx.Grant().Identity().BusinessUnits() instead, with the same
	// checks and the same caveat as BifrostContextKeyGovernanceBusinessUnitIDs.
	BifrostContextKeyGovernanceBusinessUnitNames BifrostContextKey = "bifrost-governance-business-unit-names"

	// []string (every customer the request is attributed to; set by governance - DO NOT SET THIS MANUALLY)
	//
	// Deprecated: use the IDs of ctx.Grant().Identity().Customers() instead, checking Grant() and
	// Identity() for nil. Customers() can hold fewer customers than this key: see
	// BifrostContextKeyGovernanceCustomerID.
	BifrostContextKeyGovernanceCustomerIDs BifrostContextKey = "bifrost-governance-customer-ids"

	// []string (display names, aligned with customer-ids; set by governance - DO NOT SET THIS MANUALLY)
	//
	// Deprecated: use the Names of ctx.Grant().Identity().Customers() instead, with the same checks
	// and the same caveat as BifrostContextKeyGovernanceCustomerIDs.
	BifrostContextKeyGovernanceCustomerNames BifrostContextKey = "bifrost-governance-customer-names"

	// string (the project a request is scoped to, once resolved and checked; every consumer reads the resolved value rather than the caller's header - DO NOT SET THIS MANUALLY)
	//
	// Deprecated: use ctx.Grant().Identity().Project().ID instead, checking Grant(), Identity() and
	// Project() for nil.
	BifrostContextKeyGovernanceProjectID BifrostContextKey = "bifrost-governance-project-id"

	// string (display name, aligned with project-id - DO NOT SET THIS MANUALLY)
	//
	// Deprecated: use ctx.Grant().Identity().Project().Name instead, checking Grant(), Identity()
	// and Project() for nil.
	BifrostContextKeyGovernanceProjectName BifrostContextKey = "bifrost-governance-project-name"

	// []string (budget IDs applicable to this request - set by governance plugin)
	//
	// Deprecated: use the IDs of ctx.Grant().Limits().Budgets() instead, checking Grant() and
	// Limits() for nil. The two differ when the holder's usage is not tracked
	// (BifrostContextKeySkipVirtualKeyUsageTracking): governance then writes only the provider-level
	// and model-config budgets, a user's model configs included, while Budgets() still lists every
	// budget the attempt answers to. A reader recording what an attempt is billed against must apply
	// the same filter (grant.LimitsFrom).
	BifrostContextKeyGovernanceBudgetIDs BifrostContextKey = "bifrost-governance-budget-ids"

	// []string (rate limit IDs applicable to this request - set by governance plugin)
	//
	// Deprecated: use the IDs of ctx.Grant().Limits().RateLimits() instead, checking Grant() and
	// Limits() for nil. The two differ when the holder's usage is not tracked
	// (BifrostContextKeySkipVirtualKeyUsageTracking): governance then writes only the provider-level
	// and model-config rate limits, a user's model configs included, while RateLimits() still lists
	// every rate limit the attempt answers to. A reader recording what an attempt is billed against
	// must apply the same filter (grant.LimitsFrom).
	BifrostContextKeyGovernanceRateLimitIDs BifrostContextKey = "bifrost-governance-rate-limit-ids"

	// string (the user the request is attributed to (set by the layer that resolves the user - DO NOT SET THIS MANUALLY))
	//
	// Deprecated: use ctx.Grant().Identity().User().ID instead, checking Grant(), Identity() and
	// User() for nil. User() is set only when the request authenticated as a user, through a user
	// token or session. For a request made with a virtual key assigned to a user, this key names the
	// user while User() stays nil and VirtualKey() names the key.
	BifrostContextKeyUserID BifrostContextKey = "bifrost-user-id"

	// string (the user's name, aligned with user-id - DO NOT SET THIS MANUALLY)
	//
	// Deprecated: use ctx.Grant().Identity().User().Name instead, with the same checks and the same
	// caveat as BifrostContextKeyUserID.
	BifrostContextKeyUserName BifrostContextKey = "bifrost-user-name"

	// string (the user's email, aligned with user-id - DO NOT SET THIS MANUALLY)
	//
	// Deprecated: use ctx.Grant().Identity().User().Email instead, with the same checks and the same
	// caveat as BifrostContextKeyUserID.
	BifrostContextKeyUserEmail BifrostContextKey = "bifrost-user-email"
)

// Headers a request uses to name the project it asks to be scoped by. The id takes precedence over
// the name.
//
// Declared here rather than wherever projects are resolved, because two things read them: whatever
// resolves the project, and the governance funnel, which refuses a request that named one and ended
// up scoped by none. Two copies of these names would let those two disagree about what a request
// asked for.
const (
	HeaderGovernanceProjectID   = "x-bf-project-id"
	HeaderGovernanceProjectName = "x-bf-project-name"
)

const (
	// Deprecated: use BifrostContextKeyGuardrailMetadata.
	BifrostContextKeyGuardrailDebug = BifrostContextKeyGuardrailMetadata
	// Deprecated: use BifrostContextKeyCacheMetadata.
	BifrostContextKeyCacheDebug = BifrostContextKeyCacheMetadata
)

const (
	// DefaultLargePayloadRequestThresholdBytes is the default request-size heuristic
	// used by transport guards when no enterprise threshold is present on context.
	DefaultLargePayloadRequestThresholdBytes = 10 * 1024 * 1024 // 10MB
)

// RoutingEngine constants
const (
	RoutingEngineGovernance     = "governance"
	RoutingEngineLoadbalancing  = "loadbalancing"
	RoutingEngineModelCatalog   = "model-catalog"
	RoutingEngineCircuitBreaker = "circuit-breaker"
	// RoutingEngineModelRouter marks a model router's decision: a router took
	// the request and one of its targets was applied.
	RoutingEngineModelRouter = "model-router"
	// RoutingEngineSessionAffinity marks decisions a session made for the request:
	// staying on the provider or key that served it before, ahead of what the
	// routing engines proposed. Recorded so the request's trail says why it went
	// where it went.
	RoutingEngineSessionAffinity = "session-affinity"
	// RoutingEngineCore represents the Bifrost core orchestrator's own
	// routing decisions — primarily fallback transitions. Emitted when the
	// primary attempt fails and core advances through the fallback chain so
	// the per-request audit trail closes the loop on what plugin-level
	// engines (governance, loadbalancing, etc.) selected upstream.
	RoutingEngineCore = "core"
)

// LoadBalancerMetadataPrefix prefixes every key the enterprise load balancer records under
// BifrostContextKeyLoadBalancerAttempt. The logging plugin gives keys with this prefix precedence
// over caller-supplied metadata of the same name, so a caller header can never masquerade as a
// routing decision.
const LoadBalancerMetadataPrefix = "bifrost_alb_"

// KeyAttemptRecord captures the outcome of a single request attempt within executeRequestWithRetries.
// One record is appended per attempt regardless of whether the key changed between attempts.
//
// FailureClass and StatusCode are set on every failed attempt the provider answered (retryable or
// terminal), and on an attempt Bifrost ended: a timeout (the provider's, the request's deadline or a
// TTFT miss) is FailureClassTimeout with 504, and a caller's cancellation is FailureClassCancelled
// with 499. They are empty on a successful attempt and on an internal Bifrost error. FailureClass is
// what the retry loop acted on; StatusCode is the raw status it was derived from, kept so a consumer
// can tell a 401 from a 403 within the same class.
//
// FailReason is populated on the same attempts, except a cancelled one, and is nil on the others.
// For the classes that name what the provider refused it is the class's label: `rate_limit_error`,
// `authentication_error`, `billing_error`, `model_access_error`, `model_retired_error`,
// `region_blocked_error`; a timeout is `request_timed_out`, or `ttft_timeout` for a TTFT miss;
// otherwise the provider's error Type is used, falling back to `unknown`. A cancelled attempt has
// none because FailReason says the key failed, and a caller leaving says nothing about the key.
// Use it to inspect what went wrong on a given try.
//
// RetryAfter is the provider's own hint for how long to wait before trying this key again, in
// milliseconds, carried from the error's ExtraFields.RetryAfter (see the retry hint sources in
// providers/utils). It is zero when the provider gave none, which is most failures: only a
// Retry-After or retry-after-ms header, or a google.rpc.RetryInfo error detail, produces one.
// Kept per attempt because a request that rotated away from a rate-limited key still knows how
// long that key asked for, which the request's final error no longer says.
//
// TriggeredRotation is true iff this attempt's per-key failure caused the next attempt to actually
// rotate to a *different* key. It is false on:
//   - the final (terminal) attempt of a request, regardless of outcome,
//   - any successful attempt,
//   - same-key retries (transient 5xx / network errors keep the same key),
//   - non-retryable failures,
//   - fixed-key paths and 429 pool-resets that re-pick the same key (no rotation actually happened).
//
// Use this (not FailReason) to count actual key rotations.
type KeyAttemptRecord struct {
	Attempt           int          `json:"attempt"`
	KeyID             string       `json:"key_id"`
	KeyName           string       `json:"key_name"`
	FailReason        *string      `json:"fail_reason,omitempty"`
	FailureClass      FailureClass `json:"failure_class,omitempty"`
	StatusCode        *int         `json:"status_code,omitempty"`
	RetryAfter        int64        `json:"retry_after_ms,omitempty"`
	TriggeredRotation bool         `json:"triggered_rotation"`
}

// RoutingEngineLogEntry represents a log entry from a routing engine
// format: [timestamp] [engine] - message
type RoutingEngineLogEntry struct {
	Engine    string   `json:"engine"` // e.g., "governance", "model-router", "openrouter"
	Level     LogLevel `json:"level"`
	Message   string   `json:"message"`   // Human-readable decision/action message
	Timestamp int64    `json:"timestamp"` // Unix milliseconds
}

// PluginLogEntry represents a structured log entry emitted by a plugin via ctx.Log().
type PluginLogEntry struct {
	PluginName string   `json:"plugin_name"`
	Level      LogLevel `json:"level"`
	Message    string   `json:"message"`
	Timestamp  int64    `json:"timestamp"` // Unix milliseconds
}

// GroupPluginLogsByName groups a flat slice of plugin log entries by plugin name.
// Returns nil if the input is empty.
func GroupPluginLogsByName(logs []PluginLogEntry) map[string][]PluginLogEntry {
	if len(logs) == 0 {
		return nil
	}
	grouped := make(map[string][]PluginLogEntry, min(len(logs), 4))
	for _, entry := range logs {
		grouped[entry.PluginName] = append(grouped[entry.PluginName], entry)
	}
	return grouped
}

// NOTE: for custom plugin implementation dealing with streaming short circuit,
// make sure to mark BifrostContextKeyStreamEndIndicator as true at the end of the stream.

// LargePayloadMetadata holds routing-relevant metadata selectively extracted from large payloads.
// This is used when the full request body is too large to parse (e.g., 400MB video upload).
// Only small routing/observability fields are extracted; the body itself streams through unchanged.
type LargePayloadMetadata struct {
	ResponseModalities []string // e.g., ["AUDIO"] for speech, ["IMAGE"] for image generation
	SpeechConfig       bool     // true if generationConfig.speechConfig is present
	Model              string   // model extracted without full body parsing (openai/anthropic multipart/json)
	StreamRequested    *bool    // stream flag when available in request payload metadata
	ThreadType         string   // Anthropic thread.type ("create"/"continue") when detected during metadata extraction; empty when absent or unknown. Lets the stateless thread refusal work when body parsing is skipped
}

//* Request Structs

// Fallback represents a fallback model to be used if the primary model is not available.
//
// Inferred marks a fallback Bifrost added on its own (the model-catalog resolver promoting
// every other provider that serves an unprefixed model), as opposed to one the caller or a
// routing config named. It is never read from or written to the wire. See
// Bifrost.shouldTryFallbacks for what it changes.
type Fallback struct {
	Provider ModelProvider `json:"provider"`
	Model    string        `json:"model"`
	KeyID    string        `json:"key_id,omitempty"` // pins a provider key for this attempt; empty means normal key selection
	Inferred bool          `json:"-"`                // added by Bifrost, not named by the caller or a routing config
}

// BifrostRequest is the request struct for all bifrost requests.
// only ONE of the following fields should be set:
// - ListModelsRequest
// - TextCompletionRequest
// - ChatRequest
// - ResponsesRequest
// - CountTokensRequest
// - EmbeddingRequest
// - RerankRequest
// - SpeechRequest
// - TranscriptionRequest
// - ImageGenerationRequest
// NOTE: Bifrost Request is submitted back to pool after every use so DO NOT keep references to this struct after use, especially in go routines.
type BifrostRequest struct {
	RequestType             RequestType
	ProviderResolutionError string `json:"-"` // why a PreRequestHook left the provider unset; see validateRequestAfterPreRequestHooks

	ListModelsRequest            *BifrostListModelsRequest
	ModelRetrieveRequest         *BifrostModelRetrieveRequest
	TextCompletionRequest        *BifrostTextCompletionRequest
	ChatRequest                  *BifrostChatRequest
	ResponsesRequest             *BifrostResponsesRequest
	ResponsesRetrieveRequest     *BifrostResponsesRetrieveRequest
	ResponsesDeleteRequest       *BifrostResponsesDeleteRequest
	ResponsesCancelRequest       *BifrostResponsesCancelRequest
	ResponsesInputItemsRequest   *BifrostResponsesInputItemsRequest
	CountTokensRequest           *BifrostResponsesRequest
	CompactionRequest            *BifrostCompactionRequest
	EmbeddingRequest             *BifrostEmbeddingRequest
	RerankRequest                *BifrostRerankRequest
	DecisionRequest              *BifrostDecisionRequest
	OCRRequest                   *BifrostOCRRequest
	SpeechRequest                *BifrostSpeechRequest
	TranscriptionRequest         *BifrostTranscriptionRequest
	ImageGenerationRequest       *BifrostImageGenerationRequest
	ImageEditRequest             *BifrostImageEditRequest
	ImageVariationRequest        *BifrostImageVariationRequest
	VideoGenerationRequest       *BifrostVideoGenerationRequest
	VideoEditRequest             *BifrostVideoEditRequest
	VideoRetrieveRequest         *BifrostVideoRetrieveRequest
	VideoDownloadRequest         *BifrostVideoDownloadRequest
	VideoListRequest             *BifrostVideoListRequest
	VideoRemixRequest            *BifrostVideoRemixRequest
	VideoDeleteRequest           *BifrostVideoDeleteRequest
	FileUploadRequest            *BifrostFileUploadRequest
	FileListRequest              *BifrostFileListRequest
	FileRetrieveRequest          *BifrostFileRetrieveRequest
	FileDeleteRequest            *BifrostFileDeleteRequest
	FileContentRequest           *BifrostFileContentRequest
	LiveContentRequest           *BifrostLiveContentRequest
	CachedContentCreateRequest   *BifrostCachedContentCreateRequest
	CachedContentListRequest     *BifrostCachedContentListRequest
	CachedContentRetrieveRequest *BifrostCachedContentRetrieveRequest
	CachedContentUpdateRequest   *BifrostCachedContentUpdateRequest
	CachedContentDeleteRequest   *BifrostCachedContentDeleteRequest
	BatchCreateRequest           *BifrostBatchCreateRequest
	BatchListRequest             *BifrostBatchListRequest
	BatchRetrieveRequest         *BifrostBatchRetrieveRequest
	BatchCancelRequest           *BifrostBatchCancelRequest
	BatchResultsRequest          *BifrostBatchResultsRequest
	BatchDeleteRequest           *BifrostBatchDeleteRequest
	ContainerCreateRequest       *BifrostContainerCreateRequest
	ContainerListRequest         *BifrostContainerListRequest
	ContainerRetrieveRequest     *BifrostContainerRetrieveRequest
	ContainerDeleteRequest       *BifrostContainerDeleteRequest
	ContainerFileCreateRequest   *BifrostContainerFileCreateRequest
	ContainerFileListRequest     *BifrostContainerFileListRequest
	ContainerFileRetrieveRequest *BifrostContainerFileRetrieveRequest
	ContainerFileContentRequest  *BifrostContainerFileContentRequest
	ContainerFileDeleteRequest   *BifrostContainerFileDeleteRequest
	PassthroughRequest           *BifrostPassthroughRequest
}

// SafeguardStage identifies a classifier child request regardless of its inference API.
func (br *BifrostRequest) SafeguardStage() int {
	if br.ChatRequest != nil {
		return br.ChatRequest.SafeguardStage
	}
	if br.DecisionRequest != nil {
		return br.DecisionRequest.SafeguardStage
	}
	return 0
}

// GetRequestFields returns the provider, model, and fallbacks from the request.
func (br *BifrostRequest) GetRequestFields() (provider ModelProvider, model string, fallbacks []Fallback) {
	switch {
	case br.ListModelsRequest != nil:
		return br.ListModelsRequest.Provider, "", nil
	case br.ModelRetrieveRequest != nil:
		return br.ModelRetrieveRequest.Provider, br.ModelRetrieveRequest.Model, nil
	case br.TextCompletionRequest != nil:
		return br.TextCompletionRequest.Provider, br.TextCompletionRequest.Model, br.TextCompletionRequest.Fallbacks
	case br.ChatRequest != nil:
		return br.ChatRequest.Provider, br.ChatRequest.Model, br.ChatRequest.Fallbacks
	case br.ResponsesRequest != nil:
		return br.ResponsesRequest.Provider, br.ResponsesRequest.Model, br.ResponsesRequest.Fallbacks
	case br.ResponsesRetrieveRequest != nil:
		return br.ResponsesRetrieveRequest.Provider, "", nil
	case br.ResponsesDeleteRequest != nil:
		return br.ResponsesDeleteRequest.Provider, "", nil
	case br.ResponsesCancelRequest != nil:
		return br.ResponsesCancelRequest.Provider, "", nil
	case br.ResponsesInputItemsRequest != nil:
		return br.ResponsesInputItemsRequest.Provider, "", nil
	case br.CountTokensRequest != nil:
		return br.CountTokensRequest.Provider, br.CountTokensRequest.Model, br.CountTokensRequest.Fallbacks
	case br.CompactionRequest != nil:
		return br.CompactionRequest.Provider, br.CompactionRequest.Model, br.CompactionRequest.Fallbacks
	case br.EmbeddingRequest != nil:
		return br.EmbeddingRequest.Provider, br.EmbeddingRequest.Model, br.EmbeddingRequest.Fallbacks
	case br.RerankRequest != nil:
		return br.RerankRequest.Provider, br.RerankRequest.Model, br.RerankRequest.Fallbacks
	case br.DecisionRequest != nil:
		return br.DecisionRequest.Provider, br.DecisionRequest.Model, br.DecisionRequest.Fallbacks
	case br.OCRRequest != nil:
		return br.OCRRequest.Provider, br.OCRRequest.Model, br.OCRRequest.Fallbacks
	case br.SpeechRequest != nil:
		return br.SpeechRequest.Provider, br.SpeechRequest.Model, br.SpeechRequest.Fallbacks
	case br.TranscriptionRequest != nil:
		return br.TranscriptionRequest.Provider, br.TranscriptionRequest.Model, br.TranscriptionRequest.Fallbacks
	case br.ImageGenerationRequest != nil:
		return br.ImageGenerationRequest.Provider, br.ImageGenerationRequest.Model, br.ImageGenerationRequest.Fallbacks
	case br.ImageEditRequest != nil:
		return br.ImageEditRequest.Provider, br.ImageEditRequest.Model, br.ImageEditRequest.Fallbacks
	case br.ImageVariationRequest != nil:
		return br.ImageVariationRequest.Provider, br.ImageVariationRequest.Model, br.ImageVariationRequest.Fallbacks
	case br.VideoGenerationRequest != nil:
		return br.VideoGenerationRequest.Provider, br.VideoGenerationRequest.Model, br.VideoGenerationRequest.Fallbacks
	case br.VideoEditRequest != nil:
		return br.VideoEditRequest.Provider, br.VideoEditRequest.Model, br.VideoEditRequest.Fallbacks
	case br.VideoRetrieveRequest != nil:
		return br.VideoRetrieveRequest.Provider, "", nil
	case br.VideoDownloadRequest != nil:
		return br.VideoDownloadRequest.Provider, "", nil
	case br.VideoListRequest != nil:
		return br.VideoListRequest.Provider, "", nil
	case br.VideoDeleteRequest != nil:
		return br.VideoDeleteRequest.Provider, "", nil
	case br.VideoRemixRequest != nil:
		return br.VideoRemixRequest.Provider, "", nil
	case br.FileUploadRequest != nil:
		if br.FileUploadRequest.Model != nil {
			return br.FileUploadRequest.Provider, *br.FileUploadRequest.Model, nil
		}
		return br.FileUploadRequest.Provider, "", nil
	case br.FileListRequest != nil:
		if br.FileListRequest.Model != nil {
			return br.FileListRequest.Provider, *br.FileListRequest.Model, nil
		}
		return br.FileListRequest.Provider, "", nil
	case br.FileRetrieveRequest != nil:
		if br.FileRetrieveRequest.Model != nil {
			return br.FileRetrieveRequest.Provider, *br.FileRetrieveRequest.Model, nil
		}
		return br.FileRetrieveRequest.Provider, "", nil
	case br.FileDeleteRequest != nil:
		if br.FileDeleteRequest.Model != nil {
			return br.FileDeleteRequest.Provider, *br.FileDeleteRequest.Model, nil
		}
		return br.FileDeleteRequest.Provider, "", nil
	case br.FileContentRequest != nil:
		if br.FileContentRequest.Model != nil {
			return br.FileContentRequest.Provider, *br.FileContentRequest.Model, nil
		}
		return br.FileContentRequest.Provider, "", nil
	case br.LiveContentRequest != nil:
		return br.LiveContentRequest.Provider, "", nil
	case br.CachedContentCreateRequest != nil:
		return br.CachedContentCreateRequest.Provider, br.CachedContentCreateRequest.Model, nil
	case br.CachedContentListRequest != nil:
		if br.CachedContentListRequest.Model != nil {
			return br.CachedContentListRequest.Provider, *br.CachedContentListRequest.Model, nil
		}
		return br.CachedContentListRequest.Provider, "", nil
	case br.CachedContentRetrieveRequest != nil:
		if br.CachedContentRetrieveRequest.Model != nil {
			return br.CachedContentRetrieveRequest.Provider, *br.CachedContentRetrieveRequest.Model, nil
		}
		return br.CachedContentRetrieveRequest.Provider, "", nil
	case br.CachedContentUpdateRequest != nil:
		if br.CachedContentUpdateRequest.Model != nil {
			return br.CachedContentUpdateRequest.Provider, *br.CachedContentUpdateRequest.Model, nil
		}
		return br.CachedContentUpdateRequest.Provider, "", nil
	case br.CachedContentDeleteRequest != nil:
		if br.CachedContentDeleteRequest.Model != nil {
			return br.CachedContentDeleteRequest.Provider, *br.CachedContentDeleteRequest.Model, nil
		}
		return br.CachedContentDeleteRequest.Provider, "", nil
	case br.BatchCreateRequest != nil:
		if br.BatchCreateRequest.Model != nil {
			return br.BatchCreateRequest.Provider, *br.BatchCreateRequest.Model, nil
		}
		return br.BatchCreateRequest.Provider, "", nil
	case br.BatchListRequest != nil:
		if br.BatchListRequest.Model != nil {
			return br.BatchListRequest.Provider, *br.BatchListRequest.Model, nil
		}
		return br.BatchListRequest.Provider, "", nil
	case br.BatchRetrieveRequest != nil:
		if br.BatchRetrieveRequest.Model != nil {
			return br.BatchRetrieveRequest.Provider, *br.BatchRetrieveRequest.Model, nil
		}
		return br.BatchRetrieveRequest.Provider, "", nil
	case br.BatchCancelRequest != nil:
		if br.BatchCancelRequest.Model != nil {
			return br.BatchCancelRequest.Provider, *br.BatchCancelRequest.Model, nil
		}
		return br.BatchCancelRequest.Provider, "", nil
	case br.BatchResultsRequest != nil:
		if br.BatchResultsRequest.Model != nil {
			return br.BatchResultsRequest.Provider, *br.BatchResultsRequest.Model, nil
		}
		return br.BatchResultsRequest.Provider, "", nil
	case br.BatchDeleteRequest != nil:
		if br.BatchDeleteRequest.Model != nil {
			return br.BatchDeleteRequest.Provider, *br.BatchDeleteRequest.Model, nil
		}
		return br.BatchDeleteRequest.Provider, "", nil
	case br.ContainerCreateRequest != nil:
		return br.ContainerCreateRequest.Provider, "", nil
	case br.ContainerListRequest != nil:
		return br.ContainerListRequest.Provider, "", nil
	case br.ContainerRetrieveRequest != nil:
		return br.ContainerRetrieveRequest.Provider, "", nil
	case br.ContainerDeleteRequest != nil:
		return br.ContainerDeleteRequest.Provider, "", nil
	case br.ContainerFileCreateRequest != nil:
		return br.ContainerFileCreateRequest.Provider, "", nil
	case br.ContainerFileListRequest != nil:
		return br.ContainerFileListRequest.Provider, "", nil
	case br.ContainerFileRetrieveRequest != nil:
		return br.ContainerFileRetrieveRequest.Provider, "", nil
	case br.ContainerFileContentRequest != nil:
		return br.ContainerFileContentRequest.Provider, "", nil
	case br.ContainerFileDeleteRequest != nil:
		return br.ContainerFileDeleteRequest.Provider, "", nil
	case br.PassthroughRequest != nil:
		return br.PassthroughRequest.Provider, br.PassthroughRequest.Model, nil
	}
	return "", "", nil
}

// SetProvider sets the provider on the active request variant.
func (br *BifrostRequest) SetProvider(provider ModelProvider) {
	switch {
	case br.ListModelsRequest != nil:
		br.ListModelsRequest.Provider = provider
	case br.ModelRetrieveRequest != nil:
		br.ModelRetrieveRequest.Provider = provider
	case br.TextCompletionRequest != nil:
		br.TextCompletionRequest.Provider = provider
	case br.ChatRequest != nil:
		br.ChatRequest.Provider = provider
	case br.ResponsesRequest != nil:
		br.ResponsesRequest.Provider = provider
	case br.ResponsesRetrieveRequest != nil:
		br.ResponsesRetrieveRequest.Provider = provider
	case br.ResponsesDeleteRequest != nil:
		br.ResponsesDeleteRequest.Provider = provider
	case br.ResponsesCancelRequest != nil:
		br.ResponsesCancelRequest.Provider = provider
	case br.ResponsesInputItemsRequest != nil:
		br.ResponsesInputItemsRequest.Provider = provider
	case br.CountTokensRequest != nil:
		br.CountTokensRequest.Provider = provider
	case br.CompactionRequest != nil:
		br.CompactionRequest.Provider = provider
	case br.EmbeddingRequest != nil:
		br.EmbeddingRequest.Provider = provider
	case br.RerankRequest != nil:
		br.RerankRequest.Provider = provider
	case br.DecisionRequest != nil:
		br.DecisionRequest.Provider = provider
	case br.OCRRequest != nil:
		br.OCRRequest.Provider = provider
	case br.SpeechRequest != nil:
		br.SpeechRequest.Provider = provider
	case br.TranscriptionRequest != nil:
		br.TranscriptionRequest.Provider = provider
	case br.ImageGenerationRequest != nil:
		br.ImageGenerationRequest.Provider = provider
	case br.ImageEditRequest != nil:
		br.ImageEditRequest.Provider = provider
	case br.ImageVariationRequest != nil:
		br.ImageVariationRequest.Provider = provider
	case br.VideoGenerationRequest != nil:
		br.VideoGenerationRequest.Provider = provider
	case br.VideoEditRequest != nil:
		br.VideoEditRequest.Provider = provider
	case br.VideoRetrieveRequest != nil:
		br.VideoRetrieveRequest.Provider = provider
	case br.VideoDownloadRequest != nil:
		br.VideoDownloadRequest.Provider = provider
	case br.VideoListRequest != nil:
		br.VideoListRequest.Provider = provider
	case br.VideoDeleteRequest != nil:
		br.VideoDeleteRequest.Provider = provider
	case br.VideoRemixRequest != nil:
		br.VideoRemixRequest.Provider = provider
	case br.CachedContentCreateRequest != nil:
		br.CachedContentCreateRequest.Provider = provider
	case br.CachedContentListRequest != nil:
		br.CachedContentListRequest.Provider = provider
	case br.CachedContentRetrieveRequest != nil:
		br.CachedContentRetrieveRequest.Provider = provider
	case br.CachedContentUpdateRequest != nil:
		br.CachedContentUpdateRequest.Provider = provider
	case br.CachedContentDeleteRequest != nil:
		br.CachedContentDeleteRequest.Provider = provider
	}
}

// SetModel sets the model on the active request variant.
func (br *BifrostRequest) SetModel(model string) {
	switch {
	case br.ModelRetrieveRequest != nil:
		br.ModelRetrieveRequest.Model = model
	case br.TextCompletionRequest != nil:
		br.TextCompletionRequest.Model = model
	case br.ChatRequest != nil:
		br.ChatRequest.Model = model
	case br.ResponsesRequest != nil:
		br.ResponsesRequest.Model = model
	case br.CountTokensRequest != nil:
		br.CountTokensRequest.Model = model
	case br.CompactionRequest != nil:
		br.CompactionRequest.Model = model
	case br.EmbeddingRequest != nil:
		br.EmbeddingRequest.Model = model
	case br.RerankRequest != nil:
		br.RerankRequest.Model = model
	case br.DecisionRequest != nil:
		br.DecisionRequest.Model = model
	case br.OCRRequest != nil:
		br.OCRRequest.Model = model
	case br.SpeechRequest != nil:
		br.SpeechRequest.Model = model
	case br.TranscriptionRequest != nil:
		br.TranscriptionRequest.Model = model
	case br.ImageGenerationRequest != nil:
		br.ImageGenerationRequest.Model = model
	case br.ImageEditRequest != nil:
		br.ImageEditRequest.Model = model
	case br.ImageVariationRequest != nil:
		br.ImageVariationRequest.Model = model
	case br.VideoGenerationRequest != nil:
		br.VideoGenerationRequest.Model = model
	case br.VideoEditRequest != nil:
		br.VideoEditRequest.Model = model
	case br.BatchCreateRequest != nil:
		if br.BatchCreateRequest.Model != nil {
			br.BatchCreateRequest.Model = new(model)
		}
	case br.CachedContentCreateRequest != nil:
		br.CachedContentCreateRequest.Model = model
	case br.CachedContentListRequest != nil:
		if br.CachedContentListRequest.Model != nil {
			br.CachedContentListRequest.Model = new(model)
		}
	case br.CachedContentRetrieveRequest != nil:
		if br.CachedContentRetrieveRequest.Model != nil {
			br.CachedContentRetrieveRequest.Model = new(model)
		}
	case br.CachedContentUpdateRequest != nil:
		if br.CachedContentUpdateRequest.Model != nil {
			br.CachedContentUpdateRequest.Model = new(model)
		}
	case br.CachedContentDeleteRequest != nil:
		if br.CachedContentDeleteRequest.Model != nil {
			br.CachedContentDeleteRequest.Model = new(model)
		}
	}
}

// SetFallbacks sets fallback providers on the active request variant.
func (br *BifrostRequest) SetFallbacks(fallbacks []Fallback) {
	switch {
	case br.TextCompletionRequest != nil:
		br.TextCompletionRequest.Fallbacks = fallbacks
	case br.ChatRequest != nil:
		br.ChatRequest.Fallbacks = fallbacks
	case br.ResponsesRequest != nil:
		br.ResponsesRequest.Fallbacks = fallbacks
	case br.CountTokensRequest != nil:
		br.CountTokensRequest.Fallbacks = fallbacks
	case br.CompactionRequest != nil:
		br.CompactionRequest.Fallbacks = fallbacks
	case br.EmbeddingRequest != nil:
		br.EmbeddingRequest.Fallbacks = fallbacks
	case br.RerankRequest != nil:
		br.RerankRequest.Fallbacks = fallbacks
	case br.DecisionRequest != nil:
		br.DecisionRequest.Fallbacks = fallbacks
	case br.OCRRequest != nil:
		br.OCRRequest.Fallbacks = fallbacks
	case br.SpeechRequest != nil:
		br.SpeechRequest.Fallbacks = fallbacks
	case br.TranscriptionRequest != nil:
		br.TranscriptionRequest.Fallbacks = fallbacks
	case br.ImageGenerationRequest != nil:
		br.ImageGenerationRequest.Fallbacks = fallbacks
	case br.ImageEditRequest != nil:
		br.ImageEditRequest.Fallbacks = fallbacks
	case br.ImageVariationRequest != nil:
		br.ImageVariationRequest.Fallbacks = fallbacks
	case br.VideoGenerationRequest != nil:
		br.VideoGenerationRequest.Fallbacks = fallbacks
	case br.VideoEditRequest != nil:
		br.VideoEditRequest.Fallbacks = fallbacks
	}
}

// SetRawRequestBody stores the original body on the active request variant.
func (br *BifrostRequest) SetRawRequestBody(rawRequestBody []byte) {
	switch {
	case br.TextCompletionRequest != nil:
		br.TextCompletionRequest.RawRequestBody = rawRequestBody
	case br.ChatRequest != nil:
		br.ChatRequest.RawRequestBody = rawRequestBody
	case br.ResponsesRequest != nil:
		br.ResponsesRequest.RawRequestBody = rawRequestBody
	case br.ResponsesRetrieveRequest != nil:
		br.ResponsesRetrieveRequest.RawRequestBody = rawRequestBody
	case br.ResponsesDeleteRequest != nil:
		br.ResponsesDeleteRequest.RawRequestBody = rawRequestBody
	case br.ResponsesCancelRequest != nil:
		br.ResponsesCancelRequest.RawRequestBody = rawRequestBody
	case br.ResponsesInputItemsRequest != nil:
		br.ResponsesInputItemsRequest.RawRequestBody = rawRequestBody
	case br.CountTokensRequest != nil:
		br.CountTokensRequest.RawRequestBody = rawRequestBody
	case br.CompactionRequest != nil:
		br.CompactionRequest.RawRequestBody = rawRequestBody
	case br.EmbeddingRequest != nil:
		br.EmbeddingRequest.RawRequestBody = rawRequestBody
	case br.RerankRequest != nil:
		br.RerankRequest.RawRequestBody = rawRequestBody
	case br.DecisionRequest != nil:
		br.DecisionRequest.RawRequestBody = rawRequestBody
	case br.OCRRequest != nil:
		br.OCRRequest.RawRequestBody = rawRequestBody
	case br.SpeechRequest != nil:
		br.SpeechRequest.RawRequestBody = rawRequestBody
	case br.TranscriptionRequest != nil:
		br.TranscriptionRequest.RawRequestBody = rawRequestBody
	case br.ImageGenerationRequest != nil:
		br.ImageGenerationRequest.RawRequestBody = rawRequestBody
	case br.ImageEditRequest != nil:
		br.ImageEditRequest.RawRequestBody = rawRequestBody
	case br.ImageVariationRequest != nil:
		br.ImageVariationRequest.RawRequestBody = rawRequestBody
	case br.VideoGenerationRequest != nil:
		br.VideoGenerationRequest.RawRequestBody = rawRequestBody
	case br.VideoEditRequest != nil:
		br.VideoEditRequest.RawRequestBody = rawRequestBody
	case br.VideoRemixRequest != nil:
		br.VideoRemixRequest.RawRequestBody = rawRequestBody
	case br.CachedContentCreateRequest != nil:
		br.CachedContentCreateRequest.RawRequestBody = rawRequestBody
	case br.CachedContentListRequest != nil:
		br.CachedContentListRequest.RawRequestBody = rawRequestBody
	case br.CachedContentRetrieveRequest != nil:
		br.CachedContentRetrieveRequest.RawRequestBody = rawRequestBody
	case br.CachedContentUpdateRequest != nil:
		br.CachedContentUpdateRequest.RawRequestBody = rawRequestBody
	case br.CachedContentDeleteRequest != nil:
		br.CachedContentDeleteRequest.RawRequestBody = rawRequestBody
	}
}

type MCPRequestType string

const (
	MCPRequestTypePing                  MCPRequestType = "ping"
	MCPRequestTypeListTools             MCPRequestType = "list_tools"
	MCPRequestTypeListResources         MCPRequestType = "list_resources"
	MCPRequestTypeListResourceTemplates MCPRequestType = "list_resource_templates"
	MCPRequestTypeListPrompts           MCPRequestType = "list_prompts"
	MCPRequestTypeGetPrompt             MCPRequestType = "get_prompt"
	MCPRequestTypeReadResource          MCPRequestType = "read_resource"
	MCPRequestTypeComplete              MCPRequestType = "complete"

	// [DEPRECATED] these will be replaced by MCPRequestTypeExecuteTool in the next major bump, but are kept for backward compatibility for now since some tools still rely on the old fields
	MCPRequestTypeChatToolCall      MCPRequestType = "chat_tool_call"      // Chat API format
	MCPRequestTypeResponsesToolCall MCPRequestType = "responses_tool_call" // Responses API format

	// Will be used in from the next major bump
	MCPRequestTypeExecuteTool MCPRequestType = "execute_tool"
)

// IsExecuteTool reports whether this is one of the execute-tool request variants
// (Chat, Responses, or the future unified ExecuteTool). Used by MCPPlugin pre/post
// hooks to skip non-tool envelope ops (Ping/ListTools) without sniffing pointer
// fields on the request/response.
//
// NOTE: this helper exists because three execute-tool request types currently
// coexist for backwards compat (ChatToolCall + ResponsesToolCall are deprecated).
// Once callers fully migrate to MCPRequestTypeExecuteTool, this method will be
// removed and consumers should switch to `t == MCPRequestTypeExecuteTool` directly.
func (t MCPRequestType) IsExecuteTool() bool {
	switch t {
	case MCPRequestTypeChatToolCall,
		MCPRequestTypeResponsesToolCall,
		MCPRequestTypeExecuteTool:
		return true
	}
	return false
}

// IsPromptOrResourceRead reports whether this is a prompts/get or resources/read, which plugins log
// and govern per call like a tool execution.
func (t MCPRequestType) IsPromptOrResourceRead() bool {
	return t == MCPRequestTypeGetPrompt || t == MCPRequestTypeReadResource
}

// OTelMethodName returns the OTel semconv mcp.method.name for this request type
// (tools/call, tools/list, ping). Unknown types fall back to the raw string.
func (t MCPRequestType) OTelMethodName() string {
	switch {
	case t.IsExecuteTool():
		return "tools/call"
	case t == MCPRequestTypeListTools:
		return "tools/list"
	case t == MCPRequestTypeListResources:
		return "resources/list"
	case t == MCPRequestTypeListResourceTemplates:
		return "resources/templates/list"
	case t == MCPRequestTypeListPrompts:
		return "prompts/list"
	case t == MCPRequestTypeGetPrompt:
		return "prompts/get"
	case t == MCPRequestTypeReadResource:
		return "resources/read"
	case t == MCPRequestTypeComplete:
		return "completion/complete"
	case t == MCPRequestTypePing:
		return "ping"
	default:
		return string(t)
	}
}

// BifrostMCPRequest is the envelope for MCP requests that flow through the generic
// PreMCPHook/PostMCPHook pipeline (Ping, ListTools, ExecuteTool variants). Connect
// requests do NOT use this envelope — they are dispatched via the typed
// MCPConnectionPlugin interface using *BifrostMCPConnectRequest directly.
//
// Exactly one of the embedded sub-request pointers is populated, matched by RequestType:
//   - RequestType == MCPRequestTypePing       → BifrostMCPPingRequest
//   - RequestType == MCPRequestTypeListTools  → BifrostMCPListToolsRequest
//   - RequestType == MCPRequestTypeListResources / ListResourceTemplates / ListPrompts → the matching empty request
//   - RequestType == MCPRequestTypeGetPrompt / ReadResource / Complete → the matching request
//   - RequestType == MCPRequestTypeExecuteTool / MCPRequestTypeChatToolCall / MCPRequestTypeResponsesToolCall → BifrostMCPExecuteToolRequest
type BifrostMCPRequest struct {
	RequestType MCPRequestType
	ClientName  string // MCP client this request targets (always set, regardless of request type)

	*BifrostMCPPingRequest
	*BifrostMCPListToolsRequest
	*BifrostMCPListResourcesRequest
	*BifrostMCPListResourceTemplatesRequest
	*BifrostMCPListPromptsRequest
	*BifrostMCPGetPromptRequest
	*BifrostMCPReadResourceRequest
	*BifrostMCPCompleteRequest

	// [DEPRECATED] these will be replaced by BifrostMCPExecuteToolRequest in the next major bump, but are kept for backward compatibility for now since some tools still rely on the old fields
	*ChatAssistantMessageToolCall
	*ResponsesToolMessage

	// Will be used in from the next major bump
	*BifrostMCPExecuteToolRequest
}

// BifrostMCPConnectRequest carries the prepared inputs for an MCP connect operation.
// Fields marked "mutable" may be modified by a plugin's PreMCPHook and the mutated values
// will be used for the actual transport creation; "observe-only" fields are passed to plugins
// for context but mutations are ignored (changing the transport type mid-flight would break
// the rest of the connect codepath).
type BifrostMCPConnectRequest struct {
	ClientName       string            // observe-only — name of the client being connected
	ConnectionType   MCPConnectionType // observe-only — transport type being established (http/stdio/sse/inprocess)
	AuthType         MCPAuthType       // observe-only — authentication mode configured on the client
	ConnectionString *string           // mutable — URL for http/sse, nil for stdio/inprocess
	Headers          map[string]string // mutable — transport-level headers (http/sse only; stdio/inprocess ignore)
	StdioCommand     *string           // mutable — command for stdio connections (nil otherwise)
	StdioArgs        []string          // mutable — argv for stdio connections (nil otherwise)
}

// BifrostMCPPingRequest is intentionally empty: the wire ping rides over the existing
// transport and has no per-call headers or parameters. Plugins observe via ClientName on
// the parent BifrostMCPRequest and may short-circuit (synthetic healthy/unhealthy).
type BifrostMCPPingRequest struct{}

// BifrostMCPListToolsRequest is intentionally empty for the same reason as ping: list_tools
// reuses the existing transport's headers. Plugins observe via ClientName and may short-circuit
// (e.g. cached tool list).
type BifrostMCPListToolsRequest struct{}

// BifrostMCPListResourcesRequest, BifrostMCPListResourceTemplatesRequest and
// BifrostMCPListPromptsRequest are empty for the same reason as list_tools.
type BifrostMCPListResourcesRequest struct{}

type BifrostMCPListResourceTemplatesRequest struct{}

type BifrostMCPListPromptsRequest struct{}

// BifrostMCPGetPromptRequest is a prompts/get forwarded to the client that owns the prompt.
type BifrostMCPGetPromptRequest struct {
	Name      string            // Prefixed with the client name
	Arguments map[string]string // mutable
}

// BifrostMCPReadResourceRequest is a resources/read forwarded to the client that owns the URI.
type BifrostMCPReadResourceRequest struct {
	URI string
}

// BifrostMCPCompleteRequest is a completion/complete forwarded to the client that owns the reference.
type BifrostMCPCompleteRequest struct {
	Params mcp.CompleteParams // A prompt reference carries the prefixed prompt name
}

// Keeping the stub for now, will be used from the next major bump when we remove the old ChatToolCall and ResponsesToolMessage fields.
// Note that the tool name and arguments are not standardized in this struct yet since they are still being pulled from the old fields for backward compatibility,
// but they will be standardized in the future when we remove the old fields.
type BifrostMCPExecuteToolRequest struct{}

// GetToolName returns the tool name from the active MCP request variant.
func (r *BifrostMCPRequest) GetToolName() string {
	if r.ChatAssistantMessageToolCall != nil {
		if r.ChatAssistantMessageToolCall.Function.Name != nil {
			return *r.ChatAssistantMessageToolCall.Function.Name
		}
	}
	if r.ResponsesToolMessage != nil {
		if r.ResponsesToolMessage.Name != nil {
			return *r.ResponsesToolMessage.Name
		}
	}
	return ""
}

// ReadTarget returns the prompt name, without its client prefix, or the resource URI a read targets.
func (r *BifrostMCPRequest) ReadTarget() string {
	switch {
	case r.BifrostMCPGetPromptRequest != nil:
		return strings.TrimPrefix(r.BifrostMCPGetPromptRequest.Name, r.ClientName+"-")
	case r.BifrostMCPReadResourceRequest != nil:
		return r.BifrostMCPReadResourceRequest.URI
	}
	return ""
}

// GetToolArguments returns arguments from the active MCP request variant.
func (r *BifrostMCPRequest) GetToolArguments() interface{} {
	if r.ChatAssistantMessageToolCall != nil {
		return r.ChatAssistantMessageToolCall.Function.Arguments
	}
	if r.ResponsesToolMessage != nil {
		return r.ResponsesToolMessage.Arguments
	}
	return nil
}

//* Response Structs

// BifrostResponse represents the complete result from any bifrost request.
type BifrostResponse struct {
	ListModelsResponse            *BifrostListModelsResponse
	ModelRetrieveResponse         *BifrostModelRetrieveResponse
	TextCompletionResponse        *BifrostTextCompletionResponse
	ChatResponse                  *BifrostChatResponse
	ResponsesResponse             *BifrostResponsesResponse
	ResponsesStreamResponse       *BifrostResponsesStreamResponse
	ResponsesDeleteResponse       *BifrostResponsesDeleteResponse
	ResponsesInputItemsResponse   *BifrostResponsesInputItemsResponse
	CountTokensResponse           *BifrostCountTokensResponse
	CompactionResponse            *BifrostCompactionResponse
	EmbeddingResponse             *BifrostEmbeddingResponse
	RerankResponse                *BifrostRerankResponse
	DecisionResponse              *BifrostDecisionResponse
	OCRResponse                   *BifrostOCRResponse
	SpeechResponse                *BifrostSpeechResponse
	SpeechStreamResponse          *BifrostSpeechStreamResponse
	TranscriptionResponse         *BifrostTranscriptionResponse
	TranscriptionStreamResponse   *BifrostTranscriptionStreamResponse
	ImageGenerationResponse       *BifrostImageGenerationResponse
	ImageGenerationStreamResponse *BifrostImageGenerationStreamResponse
	VideoGenerationResponse       *BifrostVideoGenerationResponse
	VideoDownloadResponse         *BifrostVideoDownloadResponse
	VideoListResponse             *BifrostVideoListResponse
	LiveSession                   *LiveSessionLog // GPT Live: what a session's closing unit reports for its log row
	VideoDeleteResponse           *BifrostVideoDeleteResponse
	FileUploadResponse            *BifrostFileUploadResponse
	FileListResponse              *BifrostFileListResponse
	FileRetrieveResponse          *BifrostFileRetrieveResponse
	FileDeleteResponse            *BifrostFileDeleteResponse
	FileContentResponse           *BifrostFileContentResponse
	LiveContentResponse           *LiveContentResponse
	CachedContentCreateResponse   *BifrostCachedContentCreateResponse
	CachedContentListResponse     *BifrostCachedContentListResponse
	CachedContentRetrieveResponse *BifrostCachedContentRetrieveResponse
	CachedContentUpdateResponse   *BifrostCachedContentUpdateResponse
	CachedContentDeleteResponse   *BifrostCachedContentDeleteResponse
	BatchCreateResponse           *BifrostBatchCreateResponse
	BatchListResponse             *BifrostBatchListResponse
	BatchRetrieveResponse         *BifrostBatchRetrieveResponse
	BatchCancelResponse           *BifrostBatchCancelResponse
	BatchResultsResponse          *BifrostBatchResultsResponse
	BatchDeleteResponse           *BifrostBatchDeleteResponse
	ContainerCreateResponse       *BifrostContainerCreateResponse
	ContainerListResponse         *BifrostContainerListResponse
	ContainerRetrieveResponse     *BifrostContainerRetrieveResponse
	ContainerDeleteResponse       *BifrostContainerDeleteResponse
	ContainerFileCreateResponse   *BifrostContainerFileCreateResponse
	ContainerFileListResponse     *BifrostContainerFileListResponse
	ContainerFileRetrieveResponse *BifrostContainerFileRetrieveResponse
	ContainerFileContentResponse  *BifrostContainerFileContentResponse
	ContainerFileDeleteResponse   *BifrostContainerFileDeleteResponse
	PassthroughResponse           *BifrostPassthroughResponse
}

// GetExtraFields returns metadata from the active response variant.
func (r *BifrostResponse) GetExtraFields() *BifrostResponseExtraFields {
	switch {
	case r.ListModelsResponse != nil:
		return &r.ListModelsResponse.ExtraFields
	case r.ModelRetrieveResponse != nil:
		return &r.ModelRetrieveResponse.ExtraFields
	case r.TextCompletionResponse != nil:
		return &r.TextCompletionResponse.ExtraFields
	case r.ChatResponse != nil:
		return &r.ChatResponse.ExtraFields
	case r.ResponsesResponse != nil:
		return &r.ResponsesResponse.ExtraFields
	case r.ResponsesStreamResponse != nil:
		return &r.ResponsesStreamResponse.ExtraFields
	case r.ResponsesDeleteResponse != nil:
		return &r.ResponsesDeleteResponse.ExtraFields
	case r.ResponsesInputItemsResponse != nil:
		return &r.ResponsesInputItemsResponse.ExtraFields
	case r.CountTokensResponse != nil:
		return &r.CountTokensResponse.ExtraFields
	case r.CompactionResponse != nil:
		return &r.CompactionResponse.ExtraFields
	case r.EmbeddingResponse != nil:
		return &r.EmbeddingResponse.ExtraFields
	case r.RerankResponse != nil:
		return &r.RerankResponse.ExtraFields
	case r.DecisionResponse != nil:
		return &r.DecisionResponse.ExtraFields
	case r.OCRResponse != nil:
		return &r.OCRResponse.ExtraFields
	case r.SpeechResponse != nil:
		return &r.SpeechResponse.ExtraFields
	case r.SpeechStreamResponse != nil:
		return &r.SpeechStreamResponse.ExtraFields
	case r.TranscriptionResponse != nil:
		return &r.TranscriptionResponse.ExtraFields
	case r.TranscriptionStreamResponse != nil:
		return &r.TranscriptionStreamResponse.ExtraFields
	case r.ImageGenerationResponse != nil:
		return &r.ImageGenerationResponse.ExtraFields
	case r.ImageGenerationStreamResponse != nil:
		return &r.ImageGenerationStreamResponse.ExtraFields
	case r.FileUploadResponse != nil:
		return &r.FileUploadResponse.ExtraFields
	case r.FileListResponse != nil:
		return &r.FileListResponse.ExtraFields
	case r.FileRetrieveResponse != nil:
		return &r.FileRetrieveResponse.ExtraFields
	case r.FileDeleteResponse != nil:
		return &r.FileDeleteResponse.ExtraFields
	case r.FileContentResponse != nil:
		return &r.FileContentResponse.ExtraFields
	case r.LiveContentResponse != nil:
		return &r.LiveContentResponse.ExtraFields
	case r.VideoGenerationResponse != nil:
		return &r.VideoGenerationResponse.ExtraFields
	case r.VideoDownloadResponse != nil:
		return &r.VideoDownloadResponse.ExtraFields
	case r.VideoListResponse != nil:
		return &r.VideoListResponse.ExtraFields
	case r.VideoDeleteResponse != nil:
		return &r.VideoDeleteResponse.ExtraFields
	case r.BatchCreateResponse != nil:
		return &r.BatchCreateResponse.ExtraFields
	case r.BatchListResponse != nil:
		return &r.BatchListResponse.ExtraFields
	case r.BatchRetrieveResponse != nil:
		return &r.BatchRetrieveResponse.ExtraFields
	case r.BatchCancelResponse != nil:
		return &r.BatchCancelResponse.ExtraFields
	case r.BatchDeleteResponse != nil:
		return &r.BatchDeleteResponse.ExtraFields
	case r.BatchResultsResponse != nil:
		return &r.BatchResultsResponse.ExtraFields
	case r.ContainerCreateResponse != nil:
		return &r.ContainerCreateResponse.ExtraFields
	case r.ContainerListResponse != nil:
		return &r.ContainerListResponse.ExtraFields
	case r.ContainerRetrieveResponse != nil:
		return &r.ContainerRetrieveResponse.ExtraFields
	case r.ContainerDeleteResponse != nil:
		return &r.ContainerDeleteResponse.ExtraFields
	case r.ContainerFileCreateResponse != nil:
		return &r.ContainerFileCreateResponse.ExtraFields
	case r.ContainerFileListResponse != nil:
		return &r.ContainerFileListResponse.ExtraFields
	case r.ContainerFileRetrieveResponse != nil:
		return &r.ContainerFileRetrieveResponse.ExtraFields
	case r.ContainerFileContentResponse != nil:
		return &r.ContainerFileContentResponse.ExtraFields
	case r.ContainerFileDeleteResponse != nil:
		return &r.ContainerFileDeleteResponse.ExtraFields
	case r.PassthroughResponse != nil:
		return &r.PassthroughResponse.ExtraFields
	case r.CachedContentCreateResponse != nil:
		return &r.CachedContentCreateResponse.ExtraFields
	case r.CachedContentListResponse != nil:
		return &r.CachedContentListResponse.ExtraFields
	case r.CachedContentRetrieveResponse != nil:
		return &r.CachedContentRetrieveResponse.ExtraFields
	case r.CachedContentUpdateResponse != nil:
		return &r.CachedContentUpdateResponse.ExtraFields
	case r.CachedContentDeleteResponse != nil:
		return &r.CachedContentDeleteResponse.ExtraFields
	}

	return &BifrostResponseExtraFields{}
}

// syncDeprecatedFromRoutingInfo backfills the deprecated Provider /
// OriginalModelRequested / ResolvedModelUsed triplet on an ExtraFields-like
// target from a finalized RoutingInfo, applying the rules documented on each
// deprecated field. Centralized so PopulateRoutingInfo and
// SetFallbackRoutingInfo cannot drift apart.
func syncDeprecatedFromRoutingInfo(info RoutingInfo, provider *ModelProvider, originalModelRequested, resolvedModelUsed *string) {
	if provider != nil && info.Provider != "" {
		*provider = info.Provider
	}
	// OriginalModelRequested: collapses to the caller-sent model. On a fallback
	// attempt that's the primary's model (the user never asked for the fallback's);
	// otherwise it's this attempt's model.
	if originalModelRequested != nil {
		if info.IsFallback && info.PrimaryModel != nil && *info.PrimaryModel != "" {
			*originalModelRequested = *info.PrimaryModel
		} else if info.Model != "" {
			*originalModelRequested = info.Model
		}
	}
	// ResolvedModelUsed: the wire model. Alias's ModelID when an alias matched,
	// otherwise the attempt's Model.
	if resolvedModelUsed != nil {
		if info.ResolvedKeyAlias != nil && info.ResolvedKeyAlias.ModelID != "" {
			*resolvedModelUsed = info.ResolvedKeyAlias.ModelID
		} else if info.Model != "" {
			*resolvedModelUsed = info.Model
		}
	}
}

// PopulateRoutingInfo sets ExtraFields.RoutingInfo on the active sub-response
// and keeps the deprecated Provider/OriginalModelRequested/ResolvedModelUsed
// triplet in sync per their documented derivation rules.
// Core always calls this both before and after RunPostLLMHooks so any plugin
// modifications are no-ops — tampering with RoutingInfo inside plugins is
// discouraged.
func (r *BifrostResponse) PopulateRoutingInfo(info RoutingInfo) {
	if r == nil {
		return
	}
	if ef := r.GetExtraFields(); ef != nil {
		// ServerSideFallbackModel is the one provider-owned field on RoutingInfo:
		// the orchestrator cannot see a model swap that happened inside a single
		// upstream call, so carry the provider's value across this overwrite.
		// Streaming relies on this too — the closure's snapshot predates the final
		// usage chunk that reveals the handoff.
		if info.ServerSideFallbackModel == nil {
			info.ServerSideFallbackModel = ef.RoutingInfo.ServerSideFallbackModel
		}
		ef.RoutingInfo = info
		syncDeprecatedFromRoutingInfo(info, &ef.Provider, &ef.OriginalModelRequested, &ef.ResolvedModelUsed)
	}
}

// PopulateRoutingInfo sets ExtraFields.RoutingInfo on the error and syncs the
// deprecated triplet. Core calls this both before and after RunPostLLMHooks
// alongside PopulateExtraFields.
func (e *BifrostError) PopulateRoutingInfo(info RoutingInfo) {
	if e == nil {
		return
	}
	e.ExtraFields.RoutingInfo = info
	syncDeprecatedFromRoutingInfo(info, &e.ExtraFields.Provider, &e.ExtraFields.OriginalModelRequested, &e.ExtraFields.ResolvedModelUsed)
	e.applyBilledUsageProcessingRegion(info.ProcessingRegion)
}

// ApplyProcessingRegion records region, the processing region the provider's
// configuration sends requests to, on the response's routing info unless one is
// already set. For paths that settle a response without core's per-attempt routing
// info (WebSocket streams, realtime turns).
func (r *BifrostResponse) ApplyProcessingRegion(region ProcessingRegion) {
	if r == nil || region == ProcessingRegionNone {
		return
	}
	if ef := r.GetExtraFields(); ef != nil && ef.RoutingInfo.ProcessingRegion == ProcessingRegionNone {
		ef.RoutingInfo.ProcessingRegion = region
	}
}

// ApplyProcessingRegion records region on the error's routing info and billed usage
// unless they already carry one. See BifrostResponse.ApplyProcessingRegion.
func (e *BifrostError) ApplyProcessingRegion(region ProcessingRegion) {
	if e == nil || region == ProcessingRegionNone {
		return
	}
	if e.ExtraFields.RoutingInfo.ProcessingRegion == ProcessingRegionNone {
		e.ExtraFields.RoutingInfo.ProcessingRegion = region
	}
	e.applyBilledUsageProcessingRegion(region)
}

// applyBilledUsageProcessingRegion stamps region on the error's billed usage unless
// the provider reported a region there. Usage billed on a failed or cancelled
// request is priced from the usage alone, so it has to carry the region itself.
func (e *BifrostError) applyBilledUsageProcessingRegion(region ProcessingRegion) {
	if billed := e.ExtraFields.BilledUsage; billed != nil && billed.InferenceGeo == nil && region != ProcessingRegionNone {
		geo := region.InferenceGeo()
		billed.InferenceGeo = &geo
	}
}

// ToExtraFields builds a response-shaped ExtraFields snapshot from a finalized
// RoutingInfo, deriving the deprecated triplet via the same rules as the
// response path. Used by the transport to emit routed-identity headers for
// streams, where per-chunk ExtraFields don't exist yet at header-write time.
func (ri RoutingInfo) ToExtraFields(requestType RequestType) BifrostResponseExtraFields {
	extra := BifrostResponseExtraFields{
		RequestType: requestType,
		RoutingInfo: ri,
	}
	syncDeprecatedFromRoutingInfo(ri, &extra.Provider, &extra.OriginalModelRequested, &extra.ResolvedModelUsed)
	return extra
}

// SetFallbackRoutingInfo marks the active sub-response's RoutingInfo as a
// fallback attempt and records the primary attempt's provider/model. Also
// re-syncs the deprecated OriginalModelRequested to the primary model per
// its documented derivation rule.
// Called by the orchestrator (handleRequest) on each fallback attempt's
// result/error — the per-attempt code never sets these fields itself.
func (r *BifrostResponse) SetFallbackRoutingInfo(primaryProvider ModelProvider, primaryModel string) {
	if r == nil {
		return
	}
	ef := r.GetExtraFields()
	if ef == nil {
		return
	}
	ef.RoutingInfo.IsFallback = true
	if primaryProvider != "" {
		p := primaryProvider
		ef.RoutingInfo.PrimaryProvider = &p
	}
	if primaryModel != "" {
		m := primaryModel
		ef.RoutingInfo.PrimaryModel = &m
	}
	syncDeprecatedFromRoutingInfo(ef.RoutingInfo, &ef.Provider, &ef.OriginalModelRequested, &ef.ResolvedModelUsed)
}

// SetFallbackRoutingInfo is the BifrostError counterpart — see the
// BifrostResponse method for semantics.
func (e *BifrostError) SetFallbackRoutingInfo(primaryProvider ModelProvider, primaryModel string) {
	if e == nil {
		return
	}
	e.ExtraFields.RoutingInfo.IsFallback = true
	if primaryProvider != "" {
		p := primaryProvider
		e.ExtraFields.RoutingInfo.PrimaryProvider = &p
	}
	if primaryModel != "" {
		m := primaryModel
		e.ExtraFields.RoutingInfo.PrimaryModel = &m
	}
	syncDeprecatedFromRoutingInfo(e.ExtraFields.RoutingInfo, &e.ExtraFields.Provider, &e.ExtraFields.OriginalModelRequested, &e.ExtraFields.ResolvedModelUsed)
}

// PopulateExtraFields sets RequestType, Provider, OriginalModelRequested, and ResolvedModelUsed on the
// active sub-response. Core always calls this both before and after RunPostLLMHooks, so any plugin
// modifications to these 4 fields are no-ops — tampering with them inside plugins is discouraged.
func (r *BifrostResponse) PopulateExtraFields(requestType RequestType, provider ModelProvider, originalModelRequested string, resolvedModelUsed string) {
	if r == nil {
		return
	}
	resolvedModel := resolvedModelUsed
	if resolvedModel == "" {
		resolvedModel = originalModelRequested
	}
	switch {
	case r.ListModelsResponse != nil:
		setCoreExtraFields(&r.ListModelsResponse.ExtraFields, requestType, provider, originalModelRequested, resolvedModel)
	case r.ModelRetrieveResponse != nil:
		setCoreExtraFields(&r.ModelRetrieveResponse.ExtraFields, requestType, provider, originalModelRequested, resolvedModel)
	case r.TextCompletionResponse != nil:
		setCoreExtraFields(&r.TextCompletionResponse.ExtraFields, requestType, provider, originalModelRequested, resolvedModel)
	case r.ChatResponse != nil:
		setCoreExtraFields(&r.ChatResponse.ExtraFields, requestType, provider, originalModelRequested, resolvedModel)
	case r.ResponsesResponse != nil:
		setCoreExtraFields(&r.ResponsesResponse.ExtraFields, requestType, provider, originalModelRequested, resolvedModel)
	case r.ResponsesDeleteResponse != nil:
		setCoreExtraFields(&r.ResponsesDeleteResponse.ExtraFields, requestType, provider, originalModelRequested, resolvedModel)
	case r.ResponsesInputItemsResponse != nil:
		setCoreExtraFields(&r.ResponsesInputItemsResponse.ExtraFields, requestType, provider, originalModelRequested, resolvedModel)
	case r.ResponsesStreamResponse != nil:
		setCoreExtraFields(&r.ResponsesStreamResponse.ExtraFields, requestType, provider, originalModelRequested, resolvedModel)
	case r.CountTokensResponse != nil:
		setCoreExtraFields(&r.CountTokensResponse.ExtraFields, requestType, provider, originalModelRequested, resolvedModel)
	case r.CompactionResponse != nil:
		setCoreExtraFields(&r.CompactionResponse.ExtraFields, requestType, provider, originalModelRequested, resolvedModel)
	case r.EmbeddingResponse != nil:
		setCoreExtraFields(&r.EmbeddingResponse.ExtraFields, requestType, provider, originalModelRequested, resolvedModel)
	case r.RerankResponse != nil:
		setCoreExtraFields(&r.RerankResponse.ExtraFields, requestType, provider, originalModelRequested, resolvedModel)
	case r.DecisionResponse != nil:
		setCoreExtraFields(&r.DecisionResponse.ExtraFields, requestType, provider, originalModelRequested, resolvedModel)
	case r.SpeechResponse != nil:
		setCoreExtraFields(&r.SpeechResponse.ExtraFields, requestType, provider, originalModelRequested, resolvedModel)
	case r.SpeechStreamResponse != nil:
		setCoreExtraFields(&r.SpeechStreamResponse.ExtraFields, requestType, provider, originalModelRequested, resolvedModel)
	case r.TranscriptionResponse != nil:
		setCoreExtraFields(&r.TranscriptionResponse.ExtraFields, requestType, provider, originalModelRequested, resolvedModel)
	case r.TranscriptionStreamResponse != nil:
		setCoreExtraFields(&r.TranscriptionStreamResponse.ExtraFields, requestType, provider, originalModelRequested, resolvedModel)
	case r.ImageGenerationResponse != nil:
		setCoreExtraFields(&r.ImageGenerationResponse.ExtraFields, requestType, provider, originalModelRequested, resolvedModel)
	case r.ImageGenerationStreamResponse != nil:
		setCoreExtraFields(&r.ImageGenerationStreamResponse.ExtraFields, requestType, provider, originalModelRequested, resolvedModel)
	case r.VideoGenerationResponse != nil:
		setCoreExtraFields(&r.VideoGenerationResponse.ExtraFields, requestType, provider, originalModelRequested, resolvedModel)
	case r.VideoDownloadResponse != nil:
		setCoreExtraFields(&r.VideoDownloadResponse.ExtraFields, requestType, provider, originalModelRequested, resolvedModel)
	case r.VideoListResponse != nil:
		setCoreExtraFields(&r.VideoListResponse.ExtraFields, requestType, provider, originalModelRequested, resolvedModel)
	case r.VideoDeleteResponse != nil:
		setCoreExtraFields(&r.VideoDeleteResponse.ExtraFields, requestType, provider, originalModelRequested, resolvedModel)
	case r.FileUploadResponse != nil:
		setCoreExtraFields(&r.FileUploadResponse.ExtraFields, requestType, provider, originalModelRequested, resolvedModel)
	case r.FileListResponse != nil:
		setCoreExtraFields(&r.FileListResponse.ExtraFields, requestType, provider, originalModelRequested, resolvedModel)
	case r.FileRetrieveResponse != nil:
		setCoreExtraFields(&r.FileRetrieveResponse.ExtraFields, requestType, provider, originalModelRequested, resolvedModel)
	case r.FileDeleteResponse != nil:
		setCoreExtraFields(&r.FileDeleteResponse.ExtraFields, requestType, provider, originalModelRequested, resolvedModel)
	case r.FileContentResponse != nil:
		setCoreExtraFields(&r.FileContentResponse.ExtraFields, requestType, provider, originalModelRequested, resolvedModel)
	case r.LiveContentResponse != nil:
		setCoreExtraFields(&r.LiveContentResponse.ExtraFields, requestType, provider, originalModelRequested, resolvedModel)
	case r.BatchCreateResponse != nil:
		setCoreExtraFields(&r.BatchCreateResponse.ExtraFields, requestType, provider, originalModelRequested, resolvedModel)
	case r.BatchListResponse != nil:
		setCoreExtraFields(&r.BatchListResponse.ExtraFields, requestType, provider, originalModelRequested, resolvedModel)
	case r.BatchRetrieveResponse != nil:
		setCoreExtraFields(&r.BatchRetrieveResponse.ExtraFields, requestType, provider, originalModelRequested, resolvedModel)
	case r.BatchCancelResponse != nil:
		setCoreExtraFields(&r.BatchCancelResponse.ExtraFields, requestType, provider, originalModelRequested, resolvedModel)
	case r.BatchDeleteResponse != nil:
		setCoreExtraFields(&r.BatchDeleteResponse.ExtraFields, requestType, provider, originalModelRequested, resolvedModel)
	case r.BatchResultsResponse != nil:
		setCoreExtraFields(&r.BatchResultsResponse.ExtraFields, requestType, provider, originalModelRequested, resolvedModel)
	case r.ContainerCreateResponse != nil:
		setCoreExtraFields(&r.ContainerCreateResponse.ExtraFields, requestType, provider, originalModelRequested, resolvedModel)
	case r.ContainerListResponse != nil:
		setCoreExtraFields(&r.ContainerListResponse.ExtraFields, requestType, provider, originalModelRequested, resolvedModel)
	case r.ContainerRetrieveResponse != nil:
		setCoreExtraFields(&r.ContainerRetrieveResponse.ExtraFields, requestType, provider, originalModelRequested, resolvedModel)
	case r.ContainerDeleteResponse != nil:
		setCoreExtraFields(&r.ContainerDeleteResponse.ExtraFields, requestType, provider, originalModelRequested, resolvedModel)
	case r.ContainerFileCreateResponse != nil:
		setCoreExtraFields(&r.ContainerFileCreateResponse.ExtraFields, requestType, provider, originalModelRequested, resolvedModel)
	case r.ContainerFileListResponse != nil:
		setCoreExtraFields(&r.ContainerFileListResponse.ExtraFields, requestType, provider, originalModelRequested, resolvedModel)
	case r.ContainerFileRetrieveResponse != nil:
		setCoreExtraFields(&r.ContainerFileRetrieveResponse.ExtraFields, requestType, provider, originalModelRequested, resolvedModel)
	case r.ContainerFileContentResponse != nil:
		setCoreExtraFields(&r.ContainerFileContentResponse.ExtraFields, requestType, provider, originalModelRequested, resolvedModel)
	case r.ContainerFileDeleteResponse != nil:
		setCoreExtraFields(&r.ContainerFileDeleteResponse.ExtraFields, requestType, provider, originalModelRequested, resolvedModel)
	case r.OCRResponse != nil:
		setCoreExtraFields(&r.OCRResponse.ExtraFields, requestType, provider, originalModelRequested, resolvedModel)
	case r.PassthroughResponse != nil:
		setCoreExtraFields(&r.PassthroughResponse.ExtraFields, requestType, provider, originalModelRequested, resolvedModel)
	case r.CachedContentCreateResponse != nil:
		setCoreExtraFields(&r.CachedContentCreateResponse.ExtraFields, requestType, provider, originalModelRequested, resolvedModel)
	case r.CachedContentListResponse != nil:
		setCoreExtraFields(&r.CachedContentListResponse.ExtraFields, requestType, provider, originalModelRequested, resolvedModel)
	case r.CachedContentRetrieveResponse != nil:
		setCoreExtraFields(&r.CachedContentRetrieveResponse.ExtraFields, requestType, provider, originalModelRequested, resolvedModel)
	case r.CachedContentUpdateResponse != nil:
		setCoreExtraFields(&r.CachedContentUpdateResponse.ExtraFields, requestType, provider, originalModelRequested, resolvedModel)
	case r.CachedContentDeleteResponse != nil:
		setCoreExtraFields(&r.CachedContentDeleteResponse.ExtraFields, requestType, provider, originalModelRequested, resolvedModel)
	}
}

// setCoreExtraFields writes the four core-owned fields, skipping any that already hold the
// value. Core calls PopulateExtraFields again after RunPostLLMHooks, while plugins (governance,
// logging, telemetry) may still be reading the same response from goroutines their post-hooks
// started. The values almost always match the pre-hook population, so writing only on change
// keeps that second pass read-only and race-free without changing the result.
func setCoreExtraFields(ef *BifrostResponseExtraFields, requestType RequestType, provider ModelProvider, originalModelRequested, resolvedModelUsed string) {
	if ef.RequestType != requestType {
		ef.RequestType = requestType
	}
	if ef.Provider != provider {
		ef.Provider = provider
	}
	if ef.OriginalModelRequested != originalModelRequested {
		ef.OriginalModelRequested = originalModelRequested
	}
	if ef.ResolvedModelUsed != resolvedModelUsed {
		ef.ResolvedModelUsed = resolvedModelUsed
	}
}

// BifrostMCPResponse is the envelope for MCP responses that flow through the generic
// PostMCPHook pipeline (Ping, ListTools, ExecuteTool variants). Connect responses do
// NOT use this envelope — they are dispatched via the typed MCPConnectionPlugin
// interface using *BifrostMCPConnectResponse directly.
//
// Exactly one of the embedded sub-response pointers is populated, matched by the
// originating request's RequestType. ExtraFields (ClientName / ToolName / Latency)
// applies to all envelope variants. For execute-tool requests in the back-compat
// window, the direct ChatMessage / ResponsesMessage fields are populated instead of
// any embedded sub-response.
type BifrostMCPResponse struct {
	*BifrostMCPPingResponse
	*BifrostMCPListToolsResponse
	*BifrostMCPListResourcesResponse
	*BifrostMCPListResourceTemplatesResponse
	*BifrostMCPListPromptsResponse
	*BifrostMCPGetPromptResponse
	*BifrostMCPReadResourceResponse
	*BifrostMCPCompleteResponse

	// [DEPRECATED] back-compat fields for execute-tool requests; will move into
	// BifrostMCPExecuteToolResponse in the next major bump.
	ChatMessage      *ChatMessage
	ResponsesMessage *ResponsesMessage

	// Empty stub today; will hold ChatMessage/ResponsesMessage in the next major bump.
	*BifrostMCPExecuteToolResponse

	ExtraFields BifrostMCPResponseExtraFields
}

// Latency for envelope MCP responses (ping, list_tools, execute_tool) is reported via
// BifrostMCPResponse.ExtraFields.Latency (milliseconds). Connect carries its own
// ExtraFields on BifrostMCPConnectResponse below — see typed Connect path.

type BifrostMCPConnectResponse struct {
	ConnectionInfo     *MCPClientConnectionInfo // Connection metadata after the handshake completes
	ServerInfo         *MCPServerInfo           // Name + version from the initialize handshake
	ProtocolVersion    string                   // Negotiated MCP protocol version
	ServerCapabilities *MCPServerCapabilities   // Which MCP feature groups the server claims to support
	// Instructions is the server's usage guidance from the initialize result. A sibling of
	// ServerInfo on the wire, not nested inside it. Empty when the server sent none.
	Instructions string
	ExtraFields  BifrostMCPResponseExtraFields
}

// PopulateExtraFields backfills ClientName on the Connect response when it's not
// already set. Mirrors BifrostMCPResponse.PopulateExtraFields. Connect has no tool
// name, so only ClientName is populated.
func (r *BifrostMCPConnectResponse) PopulateExtraFields(clientName string) {
	if r == nil {
		return
	}
	if r.ExtraFields.ClientName == "" {
		r.ExtraFields.ClientName = clientName
	}
}

// MCPServerInfo mirrors the ServerInfo portion of the MCP initialize handshake.
type MCPServerInfo struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

// MCPServerCapabilities mirrors the high-level capability flags from the MCP initialize handshake.
// Only the booleans Bifrost cares about today; can grow as needed.
type MCPServerCapabilities struct {
	Tools     bool `json:"tools"`     // server supports tools/list + tools/call
	Resources bool `json:"resources"` // server supports resources
	Prompts   bool `json:"prompts"`   // server supports prompts
	Logging   bool `json:"logging"`   // server supports logging
}

type BifrostMCPPingResponse struct{}

type BifrostMCPListToolsResponse struct {
	Tools        map[string]ChatTool // Discovered tools keyed by client-prefixed name
	RawToolCount int                 // Count returned by the MCP server before Bifrost-side filtering
	SkippedTools []SkippedMCPTool    // Tools Bifrost dropped during conversion + reason
}

type BifrostMCPListResourcesResponse struct {
	Resources []mcp.Resource // As the server lists them
}

type BifrostMCPListResourceTemplatesResponse struct {
	ResourceTemplates []mcp.ResourceTemplate // As the server lists them
}

type BifrostMCPListPromptsResponse struct {
	Prompts []mcp.Prompt // Names prefixed with the client name
}

type BifrostMCPGetPromptResponse struct {
	Prompt *mcp.GetPromptResult
}

type BifrostMCPReadResourceResponse struct {
	Resource *mcp.ReadResourceResult
}

type BifrostMCPCompleteResponse struct {
	Completion *mcp.CompleteResult
}

// SkippedMCPTool describes a tool that the MCP server returned but Bifrost did not include
// in the final tool map (e.g. invalid normalized name).
type SkippedMCPTool struct {
	OriginalName string `json:"original_name"`
	Reason       string `json:"reason"`
}

// Keeping the stub for now, will be used from the next major bump when we move ChatMessage
// and ResponsesMessage into this struct.
type BifrostMCPExecuteToolResponse struct{}

// PopulateExtraFields backfills ExtraFields.{MCPRequestType, ClientName, ToolName}
// when they aren't already set on the response. Mirrors BifrostResponse.PopulateExtraFields
// and is used by every MCP gate to ensure short-circuit responses carry the same
// attribution as real wire-call responses.
func (r *BifrostMCPResponse) PopulateExtraFields(mcpRequestType MCPRequestType, clientName, toolName string) {
	if r == nil {
		return
	}
	if r.ExtraFields.MCPRequestType == "" {
		r.ExtraFields.MCPRequestType = mcpRequestType
	}
	if r.ExtraFields.ClientName == "" {
		r.ExtraFields.ClientName = clientName
	}
	if r.ExtraFields.ToolName == "" {
		r.ExtraFields.ToolName = toolName
	}
}

// PopulateMCPExtraFields backfills ExtraFields.{MCPRequestType, MCPClientName, MCPToolName}
// when they aren't already set: the error counterpart of BifrostMCPResponse.PopulateExtraFields,
// used by the MCP gate so a PostMCPHook can tell which call failed.
func (e *BifrostError) PopulateMCPExtraFields(mcpRequestType MCPRequestType, clientName, toolName string) {
	if e == nil {
		return
	}
	if e.ExtraFields.MCPRequestType == "" {
		e.ExtraFields.MCPRequestType = mcpRequestType
	}
	if e.ExtraFields.MCPClientName == "" {
		e.ExtraFields.MCPClientName = clientName
	}
	if e.ExtraFields.MCPToolName == "" {
		e.ExtraFields.MCPToolName = toolName
	}
}

// PricingSurface names the product surface whose price list applies to a request.
type PricingSurface string

// PricingSurfaceVoiceLive prices an Azure Voice Live turn at the model's _voice_live rates.
const PricingSurfaceVoiceLive PricingSurface = "voice_live"

// BifrostResponseExtraFields contains additional fields in a response.
type BifrostResponseExtraFields struct {
	RequestType RequestType `json:"request_type"`
	// PricingRequestType selects a catalog mode without changing the request type
	// exposed to plugins and logs.
	PricingRequestType RequestType `json:"pricing_request_type,omitempty"`
	RoutingInfo        RoutingInfo `json:"routing_info"`
	// PricingSurface selects a model's rates for the product that served the request, without
	// changing the request type or service tier exposed to plugins and logs.
	PricingSurface PricingSurface `json:"pricing_surface,omitempty"`
	// Deprecated: use RoutingInfo.Provider. Still populated for backward
	// compatibility; new consumers should read from RoutingInfo.
	Provider ModelProvider `json:"provider,omitempty"`
	// Deprecated: use RoutingInfo.PrimaryModel when RoutingInfo.IsFallback
	// is true, otherwise RoutingInfo.Model — both branches collapse to the
	// primary model after model routers and load balancing ran, which is not
	// the caller's model when a router rewrote it (see RoutingInfo.RequestedModel).
	// Still populated for backward compatibility; new consumers should read
	// from RoutingInfo.
	OriginalModelRequested string `json:"original_model_requested,omitempty"`
	// Deprecated: use RoutingInfo.ResolvedKeyAlias.ModelID when an alias
	// matched (i.e. RoutingInfo.ResolvedKeyAlias != nil), otherwise
	// RoutingInfo.Model. Still populated for backward compatibility; new
	// consumers should read from RoutingInfo.
	ResolvedModelUsed string `json:"resolved_model_used,omitempty"`
	Latency           int64  `json:"latency"` // in milliseconds (for streaming responses this will be each chunk latency, and the last chunk latency will be the total latency)
	// UpstreamLatency is the total time spent blocked on upstream sockets across
	// every attempt, in milliseconds. Unlike Latency it survives retries and
	// fallbacks, so total-UpstreamLatency is Bifrost's own cost. Nil when the
	// request never accumulated one; nil means unknown, not zero.
	UpstreamLatency *int64 `json:"upstream_latency,omitempty"`
	// OverheadLatency is Bifrost's own cost (total minus UpstreamLatency), in ms.
	// Not serialized (json:"-"): at response time it can only be an estimate, since
	// serializing this response is itself overhead. The authoritative value is
	// stamped on the trace and logged at completion; this is only the untraced
	// fallback. Nil means unknown.
	OverheadLatency *int64      `json:"-"`
	ChunkIndex      int         `json:"chunk_index"` // used for streaming responses to identify the chunk index, will be 0 for non-streaming responses
	RawRequest      interface{} `json:"raw_request,omitempty"`
	RawResponse     interface{} `json:"raw_response,omitempty"`
	// RawResponseFormat declares the wire shape of RawResponse on a streamed chunk so a plugin that
	// changes the chunk's normalized text can apply the same change with SyncRawResponseText.
	// Not serialized; empty means the producer did not declare a shape.
	RawResponseFormat RawResponseFormat `json:"-"`
	// CustomToolsRestored marks stream frames whose raw function wrappers no
	// longer match the emitted deltas. Unary responses retain raw passthrough.
	CustomToolsRestored bool `json:"-"`
	// Debug spelling is retained for the cache and guardrail Go/JSON contracts.
	CacheDebug                *BifrostCacheMetadata     `json:"cache_debug,omitempty"`
	RoutingMetadata           *BifrostRoutingMetadata   `json:"routing_metadata,omitempty"`
	GuardrailDebug            *BifrostGuardrailMetadata `json:"guardrail_debug,omitempty"`
	ParseErrors               []BatchError              `json:"parse_errors,omitempty"` // errors encountered while parsing JSONL batch results
	ConvertedRequestType      RequestType               `json:"converted_request_type,omitempty"`
	DroppedCompatPluginParams []string                  `json:"dropped_compat_plugin_params,omitempty"` // params dropped by the compat plugin based on model catalog
	// DroppedUnsupportedTools lists tool type strings silently stripped from the
	// request because the target provider/model doesn't support them (e.g.
	// web_search requested against a non-Nova Bedrock model). Currently populated
	// only by the Bedrock provider.
	DroppedUnsupportedTools []string          `json:"dropped_unsupported_tools,omitempty"`
	ProviderResponseHeaders map[string]string `json:"provider_response_headers,omitempty"` // HTTP response headers from the provider (filtered to exclude transport-level headers)
	PassthroughPath         string            `json:"passthrough_path,omitempty"`          // Stripped provider path for passthrough requests, e.g. "/v1/chat/completions"
}

type RoutingInfo struct {
	// What actually handled this attempt
	Provider ModelProvider `json:"provider,omitempty"`
	Model    string        `json:"model,omitempty"` // model name passed to this attempt's key
	Key      string        `json:"key,omitempty"`   // KeyName of the key used

	// Populated only when Model matched an entry in this key's Aliases map
	ResolvedKeyAlias *ResolvedKeyAlias `json:"resolved_key_alias,omitempty"`

	IsFallback bool `json:"is_fallback,omitempty"`
	// ProcessingRegion is the region the attempt's provider configuration sends
	// requests to; pricing applies the model's regional uplift for it. Internal:
	// never serialized.
	ProcessingRegion ProcessingRegion `json:"-"`

	// What the caller asked for, before any fallback resolution (populated only when fallback resolution occurred)
	PrimaryProvider *ModelProvider `json:"primary_provider,omitempty"`
	PrimaryModel    *string        `json:"primary_model,omitempty"`

	// What the caller sent, before any PreRequestHook (model routers, governance
	// load balancing, session routing) rewrote it. PrimaryProvider/PrimaryModel
	// name the head of the fallback chain those hooks produced; these name the
	// input to them. RequestedProvider is empty when the caller sent a bare model.
	RequestedProvider ModelProvider `json:"requested_provider,omitempty"`
	RequestedModel    string        `json:"requested_model,omitempty"`

	// ServerSideFallbackModel names the model that actually produced the response
	// when the provider swapped models *inside* a single upstream call — today only
	// Anthropic's server-side fallback (server-side-fallback-2026-06-01). Model
	// still names what the caller asked for, since routing never saw the swap.
	//
	// Unlike every other field here this one is provider-owned, not written by the
	// orchestrator: only the provider can see a handoff that happened within its own
	// response. PopulateRoutingInfo preserves it across core's overwrite. Nil on
	// every ordinary response, so pricing behaviour is unchanged when it is absent.
	ServerSideFallbackModel *string `json:"server_side_fallback_model,omitempty"`
}

// Processing region names, as usage.inference_geo and the inference_geo log column
// spell them.
const (
	InferenceGeoUS = "us"
	InferenceGeoEU = "eu"
)

// ProcessingRegion is the provider processing region a request was sent to, which
// selects the model's regional processing uplift. One byte, so RoutingInfo keeps
// the size core copies into every attempt's closures by value.
type ProcessingRegion uint8

const (
	ProcessingRegionNone ProcessingRegion = iota
	ProcessingRegionUS
	ProcessingRegionEU
)

// InferenceGeo returns the region's name as pricing and the logs spell it, or ""
// for ProcessingRegionNone.
func (r ProcessingRegion) InferenceGeo() string {
	switch r {
	case ProcessingRegionUS:
		return InferenceGeoUS
	case ProcessingRegionEU:
		return InferenceGeoEU
	}
	return ""
}

// ProcessingRegionFromContext returns the processing region the transport recorded on ctx for
// the upstream connection serving the request, and whether it recorded one.
// ProcessingRegionNone with true means the connection is known to serve from no region.
func ProcessingRegionFromContext(ctx context.Context) (ProcessingRegion, bool) {
	if ctx == nil {
		return ProcessingRegionNone, false
	}
	region, ok := ctx.Value(BifrostContextKeyProcessingRegion).(ProcessingRegion)
	return region, ok
}

// ProcessingRegionReporter is implemented by a provider whose configuration fixes
// the processing region every request it sends is served from, such as an OpenAI
// provider pointed at a regional data residency endpoint.
type ProcessingRegionReporter interface {
	ProcessingRegion() ProcessingRegion
}

// ProviderProcessingRegion returns the processing region provider's configuration
// sends requests to, or ProcessingRegionNone when the provider reports none.
func ProviderProcessingRegion(provider any) ProcessingRegion {
	if reporter, ok := provider.(ProcessingRegionReporter); ok {
		return reporter.ProcessingRegion()
	}
	return ProcessingRegionNone
}

type ResolvedKeyAlias struct {
	ModelID     string       `json:"model_id"`               // wire model identifier actually sent to the provider
	ModelName   *string      `json:"model_name,omitempty"`   // canonical name (used for pricing/logs)
	ModelFamily *ModelFamily `json:"model_family,omitempty"` // resolved family for routing
}

type BifrostMCPResponseExtraFields struct {
	MCPRequestType MCPRequestType `json:"mcp_request_type"` // request type this response corresponds to — lets PostMCPHook discriminate ping/list_tools from tool execute on success too
	ClientName     string         `json:"client_name"`
	ToolName       string         `json:"tool_name"` // empty for all but MCPRequestTypeExecuteTool requests for backwards compat, will be a pointer from next major bump.
	Latency        int64          `json:"latency"`   // in milliseconds
}

// BifrostCacheMetadata represents cache execution metadata.
type BifrostCacheMetadata struct {
	CacheHit bool `json:"cache_hit"`

	CacheID *string `json:"cache_id,omitempty"`
	HitType *string `json:"hit_type,omitempty"`

	RequestedProvider *string `json:"requested_provider,omitempty"`
	RequestedModel    *string `json:"requested_model,omitempty"`

	// Semantic cache only (provider, model, and input tokens will be present for semantic cache, even if cache is not hit)
	ProviderUsed *string `json:"provider_used,omitempty"`
	ModelUsed    *string `json:"model_used,omitempty"`
	InputTokens  *int    `json:"input_tokens,omitempty"`

	// Semantic cache only (only when cache is hit)
	Threshold  *float64 `json:"threshold,omitempty"`
	Similarity *float64 `json:"similarity,omitempty"`

	// CacheHitLatency is the time in milliseconds spent serving the cache hit
	// (lookup + response build). Only set when CacheHit is true.
	CacheHitLatency *int64 `json:"cache_hit_latency,omitempty"`
}

// Deprecated: use BifrostCacheMetadata.
type BifrostCacheDebug = BifrostCacheMetadata

// BifrostRoutingMetadata records billable internal calls made by the routing
// plugin during complexity classification. It is not general routing-decision
// metadata; tier, mechanism, selected rule, provider, and model are exposed
// through their dedicated routing fields.
type BifrostRoutingMetadata struct {
	// Calls holds each billable internal classification call. A request may run
	// a semantic embed and, when it produces no tier, one LLM or decision-model fallback.
	// Both calls are retained so pricing, telemetry, and logs account for each.
	Calls []BifrostRoutingCall `json:"calls,omitempty"`
}

// BifrostRoutingCall records one billable routing-classification call.
type BifrostRoutingCall struct {
	// RequestType selects the provider pricing mode when token shape alone is
	// ambiguous, as it is for the decision-model classifier's request.
	RequestType  RequestType `json:"request_type,omitempty"`
	ProviderUsed *string     `json:"provider_used,omitempty"`
	ModelUsed    *string     `json:"model_used,omitempty"`
	InputTokens  *int        `json:"input_tokens,omitempty"`
	// OutputTokens is present for token-generating classification calls. When
	// RequestType is empty, its presence distinguishes chat from embedding costs.
	OutputTokens *int `json:"output_tokens,omitempty"`

	// CountTowardBudgets carries the governance count_toward_budgets flag to
	// cost calculation, which cannot see governance config. When true, this
	// call's cost is added to the request's calculated cost (and so to its
	// budget attribution); it is never budget-enforced.
	CountTowardBudgets bool `json:"count_toward_budgets,omitempty"`
}

// BifrostStreamChunk represents a stream of responses from the Bifrost system.
// Either BifrostResponse or BifrostError will be non-nil.
type BifrostStreamChunk struct {
	*BifrostTextCompletionResponse
	*BifrostChatResponse
	*BifrostResponsesStreamResponse
	*BifrostSpeechStreamResponse
	*BifrostTranscriptionStreamResponse
	*BifrostImageGenerationStreamResponse
	*BifrostPassthroughResponse
	*BifrostError
}

// streamCommitMarker is the sentinel returned by StreamCommitMarker. It carries no payload.
var streamCommitMarker = &BifrostStreamChunk{}

// StreamCommitMarker returns the sentinel chunk the pause/resume gate sends when a plugin
// holds a stream whose upstream has already produced valid output. The first-chunk check
// treats it as the stream having started, so the transport commits its response and starts
// heartbeats while the plugin keeps the content buffered, and never forwards it to consumers.
func StreamCommitMarker() *BifrostStreamChunk { return streamCommitMarker }

// IsStreamCommitMarker reports whether chunk is the StreamCommitMarker sentinel.
func IsStreamCommitMarker(chunk *BifrostStreamChunk) bool { return chunk == streamCommitMarker }

// MarshalJSON implements custom JSON marshaling for BifrostStreamChunk.
// This ensures that only the non-nil embedded struct is marshaled,
func (bs BifrostStreamChunk) MarshalJSON() ([]byte, error) {
	if bs.BifrostTextCompletionResponse != nil {
		return MarshalSorted(bs.BifrostTextCompletionResponse.WithPreservedUsage())
	} else if bs.BifrostChatResponse != nil {
		return MarshalSorted(bs.BifrostChatResponse.WithPreservedUsage())
	} else if bs.BifrostResponsesStreamResponse != nil {
		return MarshalSorted(bs.BifrostResponsesStreamResponse)
	} else if bs.BifrostSpeechStreamResponse != nil {
		return MarshalSorted(bs.BifrostSpeechStreamResponse)
	} else if bs.BifrostTranscriptionStreamResponse != nil {
		return MarshalSorted(bs.BifrostTranscriptionStreamResponse)
	} else if bs.BifrostImageGenerationStreamResponse != nil {
		return MarshalSorted(bs.BifrostImageGenerationStreamResponse)
	} else if bs.BifrostPassthroughResponse != nil {
		return MarshalSorted(bs.BifrostPassthroughResponse)
	} else if bs.BifrostError != nil {
		return MarshalSorted(bs.BifrostError)
	}
	// Return empty object if both are nil (shouldn't happen in practice)
	return []byte("{}"), nil
}

// BifrostError represents an error from the Bifrost system.
//
// PLUGIN DEVELOPERS: When creating BifrostError in PreLLMHook or PostLLMHook, you can set AllowFallbacks:
// - AllowFallbacks = &true: Bifrost will try fallback providers if available
// - AllowFallbacks = &false: Bifrost will return this error immediately, no fallbacks
// - AllowFallbacks = nil: Treated as true by default (fallbacks allowed for resilience)
type BifrostError struct {
	EventID        *string                 `json:"event_id,omitempty"`
	Type           *string                 `json:"type,omitempty"`
	IsBifrostError bool                    `json:"is_bifrost_error"`
	StatusCode     *int                    `json:"status_code,omitempty"`
	Error          *ErrorField             `json:"error"`
	AllowFallbacks *bool                   `json:"-"` // Optional: Controls fallback behavior (nil = true by default)
	StreamControl  *StreamControl          `json:"-"` // Optional: Controls stream behavior
	ExtraFields    BifrostErrorExtraFields `json:"extra_fields"`
}

// PopulateExtraFields sets RequestType, Provider, OriginalModelRequested, and ResolvedModelUsed on the
// error's ExtraFields. Core always calls this both before and after RunPostLLMHooks, so any plugin
// modifications to these 4 fields are no-ops — tampering with them inside plugins is discouraged.
func (e *BifrostError) PopulateExtraFields(requestType RequestType, provider ModelProvider, originalModelRequested string, resolvedModelUsed string) {
	if e == nil {
		return
	}
	e.ExtraFields.RequestType = requestType
	e.ExtraFields.Provider = provider
	e.ExtraFields.OriginalModelRequested = originalModelRequested
	if resolvedModelUsed != "" {
		e.ExtraFields.ResolvedModelUsed = resolvedModelUsed
	} else {
		e.ExtraFields.ResolvedModelUsed = originalModelRequested
	}
}

// Here, not in package bifrost, so EffectiveHTTPStatus can match them without a cycle.
const (
	ProviderAutoResolveErrorMessage = "could not auto resolve a provider for the request, please specify a provider explicitly"
	ModelAutoResolveErrorMessage    = "could not auto resolve a model for the request, please specify a model explicitly"
)

// NormalizeJSONErrorStatus maps statuses that forbid response content to 502.
func NormalizeJSONErrorStatus(code int) int {
	if code < 200 || code == http.StatusNoContent ||
		code == http.StatusResetContent || code == http.StatusNotModified {
		return http.StatusBadGateway
	}
	return code
}

// EffectiveHTTPStatus returns the HTTP status this error resolves to. Single source of
// truth for the response, the span attribute and the metric dimension.
func (e *BifrostError) EffectiveHTTPStatus() int {
	if e == nil {
		return http.StatusInternalServerError
	}
	if e.StatusCode != nil {
		return NormalizeJSONErrorStatus(*e.StatusCode)
	}
	if !e.IsBifrostError {
		return http.StatusBadRequest
	}
	// Auto-resolve failures are caller mistakes, not Bifrost faults.
	if e.Error != nil &&
		(e.Error.Message == ProviderAutoResolveErrorMessage ||
			e.Error.Message == ModelAutoResolveErrorMessage) {
		return http.StatusBadRequest
	}
	return http.StatusInternalServerError
}

// String renders the error as JSON for logging and test diagnostics.
// Without this, fmt's reflection printer walks ExtraFields.RawRequest /
// RawResponse (which typically hold json.RawMessage = []byte) and dumps
// every byte as a decimal, producing unreadable output.
func (e *BifrostError) String() string {
	if e == nil {
		return "<nil>"
	}
	b, err := MarshalSorted(e)
	if err != nil {
		return fmt.Sprintf("BifrostError{marshal_err=%v}", err)
	}
	return string(b)
}

// GetErrorString returns the most useful human-readable error detail.
func (e *BifrostError) GetErrorString() string {
	if e == nil {
		return ""
	}
	if e.Error != nil && e.Error.Message != "" {
		return e.Error.Message
	} else if e.StatusCode != nil {
		switch *e.StatusCode {
		case 401:
			return "unauthorized"
		case 403:
			return "forbidden"
		case 404:
			return "endpoint not found"
		case 405:
			return "method not allowed"
		case 429:
			return "rate limit exceeded"
		case 500:
			return "internal server error"
		case 502:
			return "bad gateway"
		case 503:
			return "service unavailable"
		case 504:
			return "gateway timeout"
		default:
			if e.Error != nil && e.Error.Message != "" {
				return e.Error.Message
			}
			return fmt.Sprintf("HTTP %d error", *e.StatusCode)
		}
	} else if e.Type != nil {
		return *e.Type
	} else {
		return "unknown error"
	}
}

// StreamControl represents stream control options.
type StreamControl struct {
	LogError   *bool `json:"log_error,omitempty"`   // Optional: Controls logging of error
	SkipStream *bool `json:"skip_stream,omitempty"` // Optional: Controls skipping of stream chunk
}

// ErrorField represents detailed error information.
type ErrorField struct {
	Type    *string     `json:"type,omitempty"`
	Code    *string     `json:"code,omitempty"`
	Message string      `json:"message"`
	Error   error       `json:"-"`
	Param   interface{} `json:"param,omitempty"`
	EventID *string     `json:"event_id,omitempty"`
}

// MarshalJSON implements custom JSON marshaling for ErrorField.
// It converts the Error field (error interface) to a string.
func (e *ErrorField) MarshalJSON() ([]byte, error) {
	type Alias ErrorField
	aux := &struct {
		Error *string `json:"error,omitempty"`
		*Alias
	}{
		Alias: (*Alias)(e),
	}

	if e.Error != nil {
		errStr := e.Error.Error()
		aux.Error = &errStr
	}

	return json.Marshal(aux)
}

// UnmarshalJSON normalizes provider error fields whose code or message shapes vary.
func (e *ErrorField) UnmarshalJSON(data []byte) error {
	aux := &struct {
		Type    *string     `json:"type,omitempty"`
		Code    interface{} `json:"code,omitempty"`
		Message string      `json:"message"`
		Error   *string     `json:"error,omitempty"`
		Param   interface{} `json:"param,omitempty"`
		EventID *string     `json:"event_id,omitempty"`
	}{}

	if err := json.Unmarshal(data, aux); err != nil {
		return err
	}

	e.Type = aux.Type
	e.Message = aux.Message
	e.Param = aux.Param
	e.EventID = aux.EventID
	if aux.Error != nil {
		e.Error = errors.New(*aux.Error)
	}
	if aux.Code != nil {
		switch v := aux.Code.(type) {
		case string:
			e.Code = &v
		case float64:
			s := strconv.FormatInt(int64(v), 10)
			e.Code = &s
		default:
			s := fmt.Sprint(aux.Code)
			e.Code = &s
		}
	}
	return nil
}

// FallbackAttempt is what became of one fallback when every attempt of a request failed. The
// caller is answered with the primary's error, so this is the only place a fallback that was
// refused before reaching its provider (a virtual key that does not allow it, a provider with no
// config) is visible to them. It carries the error's classification and message only, never the
// fallback's full error, whose raw request can hold provider credentials.
type FallbackAttempt struct {
	Provider   ModelProvider `json:"provider"`
	Model      string        `json:"model"`
	StatusCode *int          `json:"status_code,omitempty"`
	Type       string        `json:"type,omitempty"`
	Message    string        `json:"message,omitempty"`
	Skipped    bool          `json:"skipped,omitempty"` // never attempted: no provider config, or the request type has no fallback support
}

// BifrostErrorExtraFields contains additional fields in an error response.
type BifrostErrorExtraFields struct {
	RoutingInfo RoutingInfo `json:"routing_info"`
	// Deprecated: use RoutingInfo.Provider. Still populated for backward
	// compatibility; new consumers should read from RoutingInfo.
	Provider ModelProvider `json:"provider,omitempty"`
	// Deprecated: use RoutingInfo.PrimaryModel when RoutingInfo.IsFallback
	// is true, otherwise RoutingInfo.Model — both branches collapse to the
	// primary model after model routers and load balancing ran, which is not
	// the caller's model when a router rewrote it (see RoutingInfo.RequestedModel).
	// Still populated for backward compatibility; new consumers should read
	// from RoutingInfo.
	OriginalModelRequested string `json:"original_model_requested,omitempty"`
	// Deprecated: use RoutingInfo.ResolvedKeyAlias.ModelID when an alias
	// matched (i.e. RoutingInfo.ResolvedKeyAlias != nil), otherwise
	// RoutingInfo.Model. Still populated for backward compatibility; new
	// consumers should read from RoutingInfo.
	ResolvedModelUsed string         `json:"resolved_model_used,omitempty"`
	RequestType       RequestType    `json:"request_type,omitempty"`
	MCPRequestType    MCPRequestType `json:"mcp_request_type,omitempty"`
	// MCPClientName and MCPToolName are stamped by the MCP plugin gate on every
	// error it hands PostMCPHook, as the request named them (the tool with its
	// client prefix), so a hook can tell which call failed. In-process only.
	MCPClientName string `json:"-"`
	MCPToolName   string `json:"-"`
	// A2ARequestType and A2AAgentName are stamped by the Agent Gateway plugin gate
	// on every wrapped error so PostA2AHook can discriminate the operation and its
	// authorization resource from the failure path too, exactly as MCPRequestType does.
	A2ARequestType            A2ARequestType        `json:"a2a_request_type,omitempty"`
	A2AAgentName              string                `json:"a2a_agent_name,omitempty"`
	RawRequest                interface{}           `json:"raw_request,omitempty"`
	RawResponse               interface{}           `json:"raw_response,omitempty"`
	ConvertedRequestType      RequestType           `json:"converted_request_type,omitempty"`
	DroppedCompatPluginParams []string              `json:"dropped_compat_plugin_params,omitempty"`
	Latency                   int64                 `json:"latency,omitempty"`        // in milliseconds
	RetryAfter                int64                 `json:"retry_after_ms,omitempty"` // provider's retry hint in milliseconds, clamped to 1s..5m; zero when it gave none
	ProviderRequestIDs        map[string]string     `json:"-"`                        // provider's own IDs for the request, by lowercase response header name; for logs
	KeyStatuses               []KeyStatus           `json:"key_statuses,omitempty"`
	FallbackAttempts          []FallbackAttempt     `json:"fallback_attempts,omitempty"` // fallbacks that failed or were skipped, set when the primary's error is returned after the chain ran out
	MCPAuthRequired           *MCPAuthRequiredError `json:"mcp_auth_required,omitempty"` // Set when a per-user MCP tool requires the caller to complete an inline auth flow (OAuth or headers)
	// BilledUsage carries provider-reported token usage that was consumed even
	// though the request ultimately failed or was cancelled (e.g. a stream
	// aborted mid-response, or a 5xx returned after input tokens were
	// processed). Providers populate it on cancel/error paths so downstream
	// post-LLM hooks (governance billing, logging cost) can charge for tokens
	// the provider actually billed us for. Nil when the failure consumed no
	// tokens (e.g. 401/403/429 before the model ran).
	BilledUsage         *BifrostLLMUsage       `json:"billed_usage,omitempty"`
	ProviderJob         *BifrostPassthroughJob `json:"-"` // a stored run the failed request started, settled by job accounting in place of BilledUsage
	NativeErrorResponse json.RawMessage        `json:"-"` // provider error body verbatim for native drop-in routes; never serialized

	// ErrorType is this failure's normalized classification, declared by whoever
	// produced the error. ClassifyErrorType returns it verbatim when set and infers
	// only when it is not, so a refusal that forgets to declare lands in
	// ErrorTypeOther rather than in a wrong bucket. Empty is normal for provider
	// errors, which are still inferred.
	ErrorType ErrorType `json:"error_type,omitempty"`
}
