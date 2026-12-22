// Package opencode implements the OpenCode Console (Zen) and Go AI gateway
// providers. Both gateways expose OpenAI-compatible and Anthropic Messages
// endpoints and share the same implementation, differing only in default base
// URL and provider key.
package opencode

import (
	"context"
	"strings"
	"time"

	"github.com/maximhq/bifrost/core/providers/anthropic"
	"github.com/maximhq/bifrost/core/providers/openai"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	schemas "github.com/maximhq/bifrost/core/schemas"
	"github.com/valyala/fasthttp"
)

const (
	opencodeInferenceBaseURL   = "https://opencode.ai/inference"
	opencodeGoInferenceBaseURL = "https://opencode.ai/inference/go"
	legacyOpencodeBaseURL      = "https://opencode.ai/zen"
	legacyOpencodeGoBaseURL    = "https://opencode.ai/zen/go"

	opencodeChatCompletionsPath   = "/openai/v1/chat/completions"
	opencodeResponsesPath         = "/openai/v1/responses"
	opencodeEmbeddingsPath        = "/openai/v1/embeddings"
	opencodeAnthropicMessagesPath = "/anthropic/v1/messages"
	opencodeModelsPath            = "/v1/models"

	// Legacy endpoints, preserved for legacy Zen base URLs and arbitrary custom
	// proxy base URLs that still use the /v1/... layout.
	legacyOpencodeChatCompletionsPath   = "/v1/chat/completions"
	legacyOpencodeResponsesPath         = "/v1/responses"
	legacyOpencodeEmbeddingsPath        = "/v1/embeddings"
	legacyOpencodeAnthropicMessagesPath = "/v1/messages"

	opencodeAnthropicVersion = "2023-06-01"
)

type opencodePaths struct {
	models            string
	chatCompletions   string
	responses         string
	embeddings        string
	anthropicMessages string
	// embeddingsBaseURL overrides networkConfig.BaseURL for embedding requests.
	// The legacy Go gateway has no legacy embeddings route, so embeddings use
	// the canonical Go inference base URL instead.
	embeddingsBaseURL string
}

var defaultOpencodePaths = opencodePaths{
	models:            opencodeModelsPath,
	chatCompletions:   opencodeChatCompletionsPath,
	responses:         opencodeResponsesPath,
	embeddings:        opencodeEmbeddingsPath,
	anthropicMessages: opencodeAnthropicMessagesPath,
}

var legacyOpencodePaths = opencodePaths{
	models:            opencodeModelsPath,
	chatCompletions:   legacyOpencodeChatCompletionsPath,
	responses:         legacyOpencodeResponsesPath,
	embeddings:        legacyOpencodeEmbeddingsPath,
	anthropicMessages: legacyOpencodeAnthropicMessagesPath,
}

// legacyGoOpencodePaths keeps the legacy /v1/... paths for the legacy Go base
// URL, except embeddings: https://opencode.ai/zen/go/v1/embeddings returns 404,
// so embeddings route through the canonical Go inference endpoint.
var legacyGoOpencodePaths = opencodePaths{
	models:            opencodeModelsPath,
	chatCompletions:   legacyOpencodeChatCompletionsPath,
	responses:         legacyOpencodeResponsesPath,
	embeddings:        opencodeEmbeddingsPath,
	anthropicMessages: legacyOpencodeAnthropicMessagesPath,
	embeddingsBaseURL: opencodeGoInferenceBaseURL,
}

// resolveOpencodePaths selects the path layout for the configured base URL. The
// canonical OpenCode bases and custom base URLs explicitly ending in /inference
// or /inference/go use the canonical /openai/v1, /anthropic/v1, and /v1 paths.
// Legacy Zen URLs, the legacy Go URL, and arbitrary custom proxy URLs keep the
// legacy /v1/... paths so existing deployments and corporate proxies continue
// to work unchanged. Trailing slashes are ignored.
func resolveOpencodePaths(baseURL string) opencodePaths {
	normalized := strings.TrimRight(baseURL, "/")
	switch {
	case normalized == legacyOpencodeGoBaseURL:
		return legacyGoOpencodePaths
	case normalized == legacyOpencodeBaseURL:
		return legacyOpencodePaths
	case strings.HasSuffix(normalized, "/inference/go"), strings.HasSuffix(normalized, "/inference"):
		return defaultOpencodePaths
	default:
		return legacyOpencodePaths
	}
}

// opencodeProvider implements the Provider interface for Opencode Zen and Go gateways.
type opencodeProvider struct {
	providerKey         schemas.ModelProvider
	logger              schemas.Logger
	client              *fasthttp.Client
	streamingClient     *fasthttp.Client
	networkConfig       schemas.NetworkConfig
	listModelsHeaders   map[string]schemas.SecretVar // static ExtraHeaders minus x-opencode-session
	sendBackRawRequest  bool
	sendBackRawResponse bool
	paths               opencodePaths
}

// NewOpencodeZenProvider creates a new Opencode Zen provider instance.
// Zen is the pay-as-you-go gateway at https://opencode.ai/inference.
func NewOpencodeZenProvider(config *schemas.ProviderConfig, logger schemas.Logger) (*opencodeProvider, error) {
	return newOpencodeProvider(config, schemas.OpencodeZen, opencodeInferenceBaseURL, logger)
}

// NewOpencodeGoProvider creates a new Opencode Go provider instance.
// Go is the subscription-based gateway at https://opencode.ai/inference/go.
func NewOpencodeGoProvider(config *schemas.ProviderConfig, logger schemas.Logger) (*opencodeProvider, error) {
	return newOpencodeProvider(config, schemas.OpencodeGo, opencodeGoInferenceBaseURL, logger)
}

// newOpencodeProvider initializes the shared provider infrastructure.
func newOpencodeProvider(
	config *schemas.ProviderConfig,
	providerKey schemas.ModelProvider,
	defaultBaseURL string,
	logger schemas.Logger,
) (*opencodeProvider, error) {
	config.CheckAndSetDefaults()

	requestTimeout := time.Second * time.Duration(config.NetworkConfig.DefaultRequestTimeoutInSeconds)
	client := &fasthttp.Client{
		ReadTimeout:         requestTimeout,
		WriteTimeout:        requestTimeout,
		MaxConnsPerHost:     config.NetworkConfig.MaxConnsPerHost,
		MaxIdleConnDuration: time.Second * time.Duration(config.NetworkConfig.KeepAliveTimeoutInSeconds),
		MaxConnWaitTimeout:  requestTimeout,
		MaxConnDuration:     time.Second * time.Duration(schemas.DefaultMaxConnDurationInSeconds),
		ConnPoolStrategy:    fasthttp.FIFO,
	}

	client = providerUtils.ConfigureProxy(client, config.ProxyConfig, logger)
	client = providerUtils.ConfigureDialer(client, config.NetworkConfig.AllowPrivateNetwork)
	client = providerUtils.ConfigureTLS(client, config.NetworkConfig, logger)
	streamingClient := providerUtils.BuildStreamingClient(client)

	if config.NetworkConfig.BaseURL == "" {
		config.NetworkConfig.BaseURL = defaultBaseURL
	}
	config.NetworkConfig.BaseURL = strings.TrimRight(config.NetworkConfig.BaseURL, "/")

	return &opencodeProvider{
		providerKey:         providerKey,
		logger:              logger,
		client:              client,
		streamingClient:     streamingClient,
		networkConfig:       config.NetworkConfig,
		listModelsHeaders:   withoutOpencodeSessionHeader(config.NetworkConfig.ExtraHeaders),
		sendBackRawRequest:  config.SendBackRawRequest,
		sendBackRawResponse: config.SendBackRawResponse,
		paths:               resolveOpencodePaths(config.NetworkConfig.BaseURL),
	}, nil
}

// withoutOpencodeSessionHeader returns the static extra headers with every case
// variant of x-opencode-session removed, for ListModels: the gateway only takes
// the header on inference calls, where the resolved value replaces any static
// one. It is built once per provider, so ListModels pays nothing per call; the
// original map is returned as-is when it carries no such header.
func withoutOpencodeSessionHeader(headers map[string]schemas.SecretVar) map[string]schemas.SecretVar {
	found := false
	for name := range headers {
		if strings.EqualFold(name, OpencodeSessionHeader) {
			found = true
			break
		}
	}
	if !found {
		return headers
	}
	filtered := make(map[string]schemas.SecretVar, len(headers))
	for name, value := range headers {
		if !strings.EqualFold(name, OpencodeSessionHeader) {
			filtered[name] = value
		}
	}
	return filtered
}

// GetProviderKey returns the provider identifier stored at construction time.
func (p *opencodeProvider) GetProviderKey() schemas.ModelProvider {
	return p.providerKey
}

// inferenceAuthHeaders returns the per-request header map for an inference
// call: the bearer auth header plus the resolved x-opencode-session header (see
// ResolveOpencodeSession). Every inference call (chat, responses, Anthropic
// Messages, embeddings, and their streaming variants) carries the same upstream
// session identity, so zen→go fallbacks and retries stay on one session.
//
// The session travels in the auth-header map rather than in the extra headers
// because the OpenAI handlers apply the auth map last with Header.Set. That
// lets the resolved value win over a statically configured header of any case
// and over a client-forwarded x-bf-eh-x-opencode-session, neither of which went
// through validation or namespacing. ListModels does not use this helper: the
// gateway only requires the header on inference calls.
func (p *opencodeProvider) inferenceAuthHeaders(ctx *schemas.BifrostContext, key schemas.Key) map[string]string {
	headers := openai.BearerAuthHeader(key)
	if session := ResolveOpencodeSession(ctx); session != "" {
		headers[OpencodeSessionHeader] = session
	}
	return headers
}

// isAnthropicMessagesRequest reports whether a Responses request arrived through
// the Anthropic Messages integration (/anthropic/v1/messages). That ingress is
// converted to a Responses request and served natively through the upstream
// Anthropic Messages endpoint instead of the OpenAI Responses endpoint.
func isAnthropicMessagesRequest(ctx *schemas.BifrostContext) bool {
	if ctx == nil {
		return false
	}
	integrationType, _ := ctx.Value(schemas.BifrostContextKeyIntegrationType).(string)
	return integrationType == string(schemas.Anthropic)
}

// anthropicHeaders returns the headers for the upstream Anthropic Messages
// endpoint: the shared inference headers (Bearer auth and the resolved session)
// plus the Anthropic API version header. The legacy Zen Messages endpoint does
// not read the Bearer header and requires x-api-key instead.
func (p *opencodeProvider) anthropicHeaders(ctx *schemas.BifrostContext, key schemas.Key) map[string]string {
	headers := p.inferenceAuthHeaders(ctx, key)
	headers["anthropic-version"] = opencodeAnthropicVersion
	if p.paths.anthropicMessages == legacyOpencodeAnthropicMessagesPath {
		if value := key.Value.GetValue(); value != "" {
			headers["x-api-key"] = value
		}
	}
	return headers
}

// anthropicRequestConfig returns the Anthropic request-build config for an
// upstream Messages call.
func (p *opencodeProvider) anthropicRequestConfig(ctx *schemas.BifrostContext, streaming bool) anthropic.AnthropicRequestBuildConfig {
	return anthropic.AnthropicRequestBuildConfig{
		Provider:                  p.providerKey,
		IsStreaming:               streaming,
		BetaHeaderOverrides:       p.networkConfig.BetaHeaderOverrides,
		ShouldSendBackRawRequest:  providerUtils.ShouldSendBackRawRequest(ctx, p.sendBackRawRequest),
		ShouldSendBackRawResponse: providerUtils.ShouldSendBackRawResponse(ctx, p.sendBackRawResponse),
	}
}

// ListModels performs a list models request to the Opencode API.
func (p *opencodeProvider) ListModels(ctx *schemas.BifrostContext, keys []schemas.Key, request *schemas.BifrostListModelsRequest) (*schemas.BifrostListModelsResponse, *schemas.BifrostError) {
	return openai.HandleOpenAIListModelsRequest(
		ctx,
		p.client,
		request,
		p.networkConfig.BaseURL+providerUtils.GetPathFromContext(ctx, p.paths.models),
		keys,
		p.listModelsHeaders,
		p.providerKey,
		providerUtils.ShouldSendBackRawRequest(ctx, p.sendBackRawRequest),
		providerUtils.ShouldSendBackRawResponse(ctx, p.sendBackRawResponse),
	)
}

// TextCompletion is not supported by Opencode.
func (p *opencodeProvider) TextCompletion(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostTextCompletionRequest) (*schemas.BifrostTextCompletionResponse, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.TextCompletionRequest, p.GetProviderKey())
}

// TextCompletionStream is not supported by Opencode.
func (p *opencodeProvider) TextCompletionStream(ctx *schemas.BifrostContext, postHookRunner schemas.PostHookRunner, postHookSpanFinalizer func(context.Context), key schemas.Key, request *schemas.BifrostTextCompletionRequest) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.TextCompletionStreamRequest, p.GetProviderKey())
}

// ChatCompletion performs a chat completion request to the Opencode API.
func (p *opencodeProvider) ChatCompletion(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostChatRequest) (*schemas.BifrostChatResponse, *schemas.BifrostError) {
	return openai.HandleOpenAIChatCompletionRequest(
		ctx,
		p.client,
		p.networkConfig.BaseURL+providerUtils.GetPathFromContext(ctx, p.paths.chatCompletions),
		request,
		p.inferenceAuthHeaders(ctx, key),
		p.networkConfig.ExtraHeaders,
		providerUtils.ShouldSendBackRawRequest(ctx, p.sendBackRawRequest),
		providerUtils.ShouldSendBackRawResponse(ctx, p.sendBackRawResponse),
		p.GetProviderKey(),
		nil,
		parseOpencodeError,
		nil,
		p.logger,
	)
}

// ChatCompletionStream performs a streaming chat completion request to the Opencode API.
func (p *opencodeProvider) ChatCompletionStream(ctx *schemas.BifrostContext, postHookRunner schemas.PostHookRunner, postHookSpanFinalizer func(context.Context), key schemas.Key, request *schemas.BifrostChatRequest) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	return openai.HandleOpenAIChatCompletionStreaming(
		ctx,
		p.streamingClient,
		p.networkConfig.BaseURL+providerUtils.GetPathFromContext(ctx, p.paths.chatCompletions),
		request,
		p.inferenceAuthHeaders(ctx, key),
		p.networkConfig.ExtraHeaders,
		p.networkConfig.StreamIdleTimeoutInSeconds,
		providerUtils.ShouldSendBackRawRequest(ctx, p.sendBackRawRequest),
		providerUtils.ShouldSendBackRawResponse(ctx, p.sendBackRawResponse),
		p.providerKey,
		postHookRunner,
		nil,
		nil,
		parseOpencodeError,
		nil,
		nil,
		nil,
		p.logger,
		postHookSpanFinalizer,
	)
}

// Responses performs a responses request to the Opencode API. Requests from the
// Anthropic Messages integration are served through the native Anthropic
// Messages endpoint; all other Responses requests use the native OpenAI
// Responses endpoint.
func (p *opencodeProvider) Responses(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostResponsesRequest) (*schemas.BifrostResponsesResponse, *schemas.BifrostError) {
	if isAnthropicMessagesRequest(ctx) {
		return anthropic.HandleAnthropicResponsesRequest(
			ctx,
			p.client,
			p.networkConfig.BaseURL+providerUtils.GetPathFromContext(ctx, p.paths.anthropicMessages),
			request,
			p.anthropicRequestConfig(ctx, false),
			p.anthropicHeaders(ctx, key),
			p.networkConfig.ExtraHeaders,
			nil,
			p.logger,
		)
	}

	return openai.HandleOpenAIResponsesRequest(
		ctx,
		p.client,
		p.networkConfig.BaseURL+providerUtils.GetPathFromContext(ctx, p.paths.responses),
		request,
		p.inferenceAuthHeaders(ctx, key),
		p.networkConfig.ExtraHeaders,
		providerUtils.ShouldSendBackRawRequest(ctx, p.sendBackRawRequest),
		providerUtils.ShouldSendBackRawResponse(ctx, p.sendBackRawResponse),
		p.providerKey,
		nil,
		parseOpencodeError,
		nil,
		p.logger,
	)
}

// ResponsesStream performs a streaming responses request to the Opencode API.
// Anthropic Messages integration requests stream from the native Anthropic
// Messages endpoint; all other Responses requests use the native OpenAI
// Responses endpoint.
func (p *opencodeProvider) ResponsesStream(ctx *schemas.BifrostContext, postHookRunner schemas.PostHookRunner, postHookSpanFinalizer func(context.Context), key schemas.Key, request *schemas.BifrostResponsesRequest) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	if isAnthropicMessagesRequest(ctx) {
		jsonBody, bifrostErr := anthropic.BuildAnthropicResponsesRequestBody(ctx, request, p.anthropicRequestConfig(ctx, true))
		if bifrostErr != nil {
			return nil, bifrostErr
		}
		return anthropic.HandleAnthropicResponsesStream(
			ctx,
			p.streamingClient,
			p.networkConfig.BaseURL+providerUtils.GetPathFromContext(ctx, p.paths.anthropicMessages),
			jsonBody,
			p.anthropicHeaders(ctx, key),
			p.networkConfig.ExtraHeaders,
			p.networkConfig.StreamIdleTimeoutInSeconds,
			p.networkConfig.BetaHeaderOverrides,
			providerUtils.ShouldSendBackRawRequest(ctx, p.sendBackRawRequest),
			providerUtils.ShouldSendBackRawResponse(ctx, p.sendBackRawResponse),
			p.providerKey,
			postHookRunner,
			nil,
			nil,
			p.logger,
			postHookSpanFinalizer,
		)
	}

	return openai.HandleOpenAIResponsesStreaming(
		ctx,
		p.streamingClient,
		p.networkConfig.BaseURL+providerUtils.GetPathFromContext(ctx, p.paths.responses),
		request,
		p.inferenceAuthHeaders(ctx, key),
		p.networkConfig.ExtraHeaders,
		p.networkConfig.StreamIdleTimeoutInSeconds,
		providerUtils.ShouldSendBackRawRequest(ctx, p.sendBackRawRequest),
		providerUtils.ShouldSendBackRawResponse(ctx, p.sendBackRawResponse),
		p.providerKey,
		postHookRunner,
		nil,
		parseOpencodeError,
		nil,
		nil,
		nil,
		p.logger,
		postHookSpanFinalizer,
	)
}

// embeddingURL resolves the embedding endpoint from the configured base URL,
// applying the legacy Go canonical embeddings override when present.
func (p *opencodeProvider) embeddingURL(ctx *schemas.BifrostContext) string {
	baseURL := p.networkConfig.BaseURL
	if p.paths.embeddingsBaseURL != "" {
		baseURL = p.paths.embeddingsBaseURL
	}
	return baseURL + providerUtils.GetPathFromContext(ctx, p.paths.embeddings)
}

// Embedding performs an embedding request to the Opencode API via the native
// OpenAI Embeddings endpoint.
func (p *opencodeProvider) Embedding(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostEmbeddingRequest) (*schemas.BifrostEmbeddingResponse, *schemas.BifrostError) {
	return openai.HandleOpenAIEmbeddingRequest(
		ctx,
		p.client,
		p.embeddingURL(ctx),
		request,
		p.inferenceAuthHeaders(ctx, key),
		p.networkConfig.ExtraHeaders,
		p.GetProviderKey(),
		providerUtils.ShouldSendBackRawRequest(ctx, p.sendBackRawRequest),
		providerUtils.ShouldSendBackRawResponse(ctx, p.sendBackRawResponse),
		nil,
		parseOpencodeError,
		p.logger,
	)
}

// Rerank is not supported by Opencode.
func (p *opencodeProvider) Rerank(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostRerankRequest) (*schemas.BifrostRerankResponse, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.RerankRequest, p.GetProviderKey())
}

// Decision is not supported by the opencode provider.
func (p *opencodeProvider) Decision(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostDecisionRequest) (*schemas.BifrostDecisionResponse, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.DecisionRequest, p.GetProviderKey())
}

// OCR is not supported by Opencode.
func (p *opencodeProvider) OCR(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostOCRRequest) (*schemas.BifrostOCRResponse, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.OCRRequest, p.GetProviderKey())
}

// Speech is not supported by Opencode.
func (p *opencodeProvider) Speech(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostSpeechRequest) (*schemas.BifrostSpeechResponse, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.SpeechRequest, p.GetProviderKey())
}

// SpeechStream is not supported by Opencode.
func (p *opencodeProvider) SpeechStream(ctx *schemas.BifrostContext, postHookRunner schemas.PostHookRunner, postHookSpanFinalizer func(context.Context), key schemas.Key, request *schemas.BifrostSpeechRequest) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.SpeechStreamRequest, p.GetProviderKey())
}

// Transcription is not supported by Opencode.
func (p *opencodeProvider) Transcription(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostTranscriptionRequest) (*schemas.BifrostTranscriptionResponse, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.TranscriptionRequest, p.GetProviderKey())
}

// TranscriptionStream is not supported by Opencode.
func (p *opencodeProvider) TranscriptionStream(ctx *schemas.BifrostContext, postHookRunner schemas.PostHookRunner, postHookSpanFinalizer func(context.Context), key schemas.Key, request *schemas.BifrostTranscriptionRequest) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.TranscriptionStreamRequest, p.GetProviderKey())
}

// ImageGeneration is not supported by Opencode.
func (p *opencodeProvider) ImageGeneration(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostImageGenerationRequest) (*schemas.BifrostImageGenerationResponse, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.ImageGenerationRequest, p.GetProviderKey())
}

// ImageGenerationStream is not supported by Opencode.
func (p *opencodeProvider) ImageGenerationStream(ctx *schemas.BifrostContext, postHookRunner schemas.PostHookRunner, postHookSpanFinalizer func(context.Context), key schemas.Key, request *schemas.BifrostImageGenerationRequest) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.ImageGenerationStreamRequest, p.GetProviderKey())
}

// ImageEdit is not supported by Opencode.
func (p *opencodeProvider) ImageEdit(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostImageEditRequest) (*schemas.BifrostImageGenerationResponse, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.ImageEditRequest, p.GetProviderKey())
}

// ImageEditStream is not supported by Opencode.
func (p *opencodeProvider) ImageEditStream(ctx *schemas.BifrostContext, postHookRunner schemas.PostHookRunner, postHookSpanFinalizer func(context.Context), key schemas.Key, request *schemas.BifrostImageEditRequest) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.ImageEditStreamRequest, p.GetProviderKey())
}

// ImageVariation is not supported by Opencode.
func (p *opencodeProvider) ImageVariation(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostImageVariationRequest) (*schemas.BifrostImageGenerationResponse, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.ImageVariationRequest, p.GetProviderKey())
}

// VideoGeneration is not supported by Opencode.
func (p *opencodeProvider) VideoGeneration(_ *schemas.BifrostContext, _ schemas.Key, _ *schemas.BifrostVideoGenerationRequest) (*schemas.BifrostVideoGenerationResponse, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.VideoGenerationRequest, p.GetProviderKey())
}

// VideoRetrieve is not supported by Opencode.
func (p *opencodeProvider) VideoRetrieve(_ *schemas.BifrostContext, _ schemas.Key, _ *schemas.BifrostVideoRetrieveRequest) (*schemas.BifrostVideoGenerationResponse, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.VideoRetrieveRequest, p.GetProviderKey())
}

// VideoDownload is not supported by Opencode.
func (p *opencodeProvider) VideoDownload(_ *schemas.BifrostContext, _ schemas.Key, _ *schemas.BifrostVideoDownloadRequest) (*schemas.BifrostVideoDownloadResponse, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.VideoDownloadRequest, p.GetProviderKey())
}

// VideoDelete is not supported by Opencode.
func (p *opencodeProvider) VideoDelete(_ *schemas.BifrostContext, _ schemas.Key, _ *schemas.BifrostVideoDeleteRequest) (*schemas.BifrostVideoDeleteResponse, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.VideoDeleteRequest, p.GetProviderKey())
}

// VideoList is not supported by Opencode.
func (p *opencodeProvider) VideoList(_ *schemas.BifrostContext, _ schemas.Key, _ *schemas.BifrostVideoListRequest) (*schemas.BifrostVideoListResponse, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.VideoListRequest, p.GetProviderKey())
}

// VideoEdit is not supported by the opencode provider.
func (p *opencodeProvider) VideoEdit(_ *schemas.BifrostContext, _ schemas.Key, _ *schemas.BifrostVideoEditRequest) (*schemas.BifrostVideoEditResponse, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.VideoEditRequest, p.GetProviderKey())
}

// VideoRemix is not supported by Opencode.
func (p *opencodeProvider) VideoRemix(_ *schemas.BifrostContext, _ schemas.Key, _ *schemas.BifrostVideoRemixRequest) (*schemas.BifrostVideoGenerationResponse, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.VideoRemixRequest, p.GetProviderKey())
}

// BatchCreate is not supported by Opencode.
func (p *opencodeProvider) BatchCreate(_ *schemas.BifrostContext, _ schemas.Key, _ *schemas.BifrostBatchCreateRequest) (*schemas.BifrostBatchCreateResponse, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.BatchCreateRequest, p.GetProviderKey())
}

// BatchList is not supported by Opencode.
func (p *opencodeProvider) BatchList(_ *schemas.BifrostContext, _ []schemas.Key, _ *schemas.BifrostBatchListRequest) (*schemas.BifrostBatchListResponse, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.BatchListRequest, p.GetProviderKey())
}

// BatchRetrieve is not supported by Opencode.
func (p *opencodeProvider) BatchRetrieve(_ *schemas.BifrostContext, _ []schemas.Key, _ *schemas.BifrostBatchRetrieveRequest) (*schemas.BifrostBatchRetrieveResponse, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.BatchRetrieveRequest, p.GetProviderKey())
}

// BatchCancel is not supported by Opencode.
func (p *opencodeProvider) BatchCancel(_ *schemas.BifrostContext, _ []schemas.Key, _ *schemas.BifrostBatchCancelRequest) (*schemas.BifrostBatchCancelResponse, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.BatchCancelRequest, p.GetProviderKey())
}

// BatchDelete is not supported by Opencode.
func (p *opencodeProvider) BatchDelete(_ *schemas.BifrostContext, _ []schemas.Key, _ *schemas.BifrostBatchDeleteRequest) (*schemas.BifrostBatchDeleteResponse, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.BatchDeleteRequest, p.GetProviderKey())
}

// BatchResults is not supported by Opencode.
func (p *opencodeProvider) BatchResults(_ *schemas.BifrostContext, _ []schemas.Key, _ *schemas.BifrostBatchResultsRequest) (*schemas.BifrostBatchResultsResponse, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.BatchResultsRequest, p.GetProviderKey())
}

// FileUpload is not supported by Opencode.
func (p *opencodeProvider) FileUpload(_ *schemas.BifrostContext, _ schemas.Key, _ *schemas.BifrostFileUploadRequest) (*schemas.BifrostFileUploadResponse, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.FileUploadRequest, p.GetProviderKey())
}

// FileList is not supported by Opencode.
func (p *opencodeProvider) FileList(_ *schemas.BifrostContext, _ []schemas.Key, _ *schemas.BifrostFileListRequest) (*schemas.BifrostFileListResponse, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.FileListRequest, p.GetProviderKey())
}

// FileRetrieve is not supported by Opencode.
func (p *opencodeProvider) FileRetrieve(_ *schemas.BifrostContext, _ []schemas.Key, _ *schemas.BifrostFileRetrieveRequest) (*schemas.BifrostFileRetrieveResponse, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.FileRetrieveRequest, p.GetProviderKey())
}

// FileDelete is not supported by Opencode.
func (p *opencodeProvider) FileDelete(_ *schemas.BifrostContext, _ []schemas.Key, _ *schemas.BifrostFileDeleteRequest) (*schemas.BifrostFileDeleteResponse, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.FileDeleteRequest, p.GetProviderKey())
}

// FileContent is not supported by Opencode.
func (p *opencodeProvider) FileContent(_ *schemas.BifrostContext, _ []schemas.Key, _ *schemas.BifrostFileContentRequest) (*schemas.BifrostFileContentResponse, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.FileContentRequest, p.GetProviderKey())
}

// CountTokens is not supported by Opencode.
func (p *opencodeProvider) CountTokens(_ *schemas.BifrostContext, _ schemas.Key, _ *schemas.BifrostResponsesRequest) (*schemas.BifrostCountTokensResponse, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.CountTokensRequest, p.GetProviderKey())
}

// ModelRetrieve is not supported by Opencode.
func (p *opencodeProvider) ModelRetrieve(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostModelRetrieveRequest) (*schemas.BifrostModelRetrieveResponse, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.ModelRetrieveRequest, p.GetProviderKey())
}

// Compaction is not supported by Opencode.
func (p *opencodeProvider) Compaction(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostCompactionRequest) (*schemas.BifrostCompactionResponse, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.CompactionRequest, p.GetProviderKey())
}

// ContainerCreate is not supported by Opencode.
func (p *opencodeProvider) ContainerCreate(_ *schemas.BifrostContext, _ schemas.Key, _ *schemas.BifrostContainerCreateRequest) (*schemas.BifrostContainerCreateResponse, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.ContainerCreateRequest, p.GetProviderKey())
}

// ContainerList is not supported by Opencode.
func (p *opencodeProvider) ContainerList(_ *schemas.BifrostContext, _ []schemas.Key, _ *schemas.BifrostContainerListRequest) (*schemas.BifrostContainerListResponse, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.ContainerListRequest, p.GetProviderKey())
}

// ContainerRetrieve is not supported by Opencode.
func (p *opencodeProvider) ContainerRetrieve(_ *schemas.BifrostContext, _ []schemas.Key, _ *schemas.BifrostContainerRetrieveRequest) (*schemas.BifrostContainerRetrieveResponse, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.ContainerRetrieveRequest, p.GetProviderKey())
}

// ContainerDelete is not supported by Opencode.
func (p *opencodeProvider) ContainerDelete(_ *schemas.BifrostContext, _ []schemas.Key, _ *schemas.BifrostContainerDeleteRequest) (*schemas.BifrostContainerDeleteResponse, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.ContainerDeleteRequest, p.GetProviderKey())
}

// ContainerFileCreate is not supported by Opencode.
func (p *opencodeProvider) ContainerFileCreate(_ *schemas.BifrostContext, _ schemas.Key, _ *schemas.BifrostContainerFileCreateRequest) (*schemas.BifrostContainerFileCreateResponse, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.ContainerFileCreateRequest, p.GetProviderKey())
}

// ContainerFileList is not supported by Opencode.
func (p *opencodeProvider) ContainerFileList(_ *schemas.BifrostContext, _ []schemas.Key, _ *schemas.BifrostContainerFileListRequest) (*schemas.BifrostContainerFileListResponse, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.ContainerFileListRequest, p.GetProviderKey())
}

// ContainerFileRetrieve is not supported by Opencode.
func (p *opencodeProvider) ContainerFileRetrieve(_ *schemas.BifrostContext, _ []schemas.Key, _ *schemas.BifrostContainerFileRetrieveRequest) (*schemas.BifrostContainerFileRetrieveResponse, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.ContainerFileRetrieveRequest, p.GetProviderKey())
}

// ContainerFileContent is not supported by Opencode.
func (p *opencodeProvider) ContainerFileContent(_ *schemas.BifrostContext, _ []schemas.Key, _ *schemas.BifrostContainerFileContentRequest) (*schemas.BifrostContainerFileContentResponse, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.ContainerFileContentRequest, p.GetProviderKey())
}

// ContainerFileDelete is not supported by Opencode.
func (p *opencodeProvider) ContainerFileDelete(_ *schemas.BifrostContext, _ []schemas.Key, _ *schemas.BifrostContainerFileDeleteRequest) (*schemas.BifrostContainerFileDeleteResponse, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.ContainerFileDeleteRequest, p.GetProviderKey())
}

// Passthrough is not supported by Opencode.
func (p *opencodeProvider) Passthrough(_ *schemas.BifrostContext, _ schemas.Key, _ *schemas.BifrostPassthroughRequest) (*schemas.BifrostPassthroughResponse, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.PassthroughRequest, p.GetProviderKey())
}

// PassthroughStream is not supported by Opencode.
func (p *opencodeProvider) PassthroughStream(_ *schemas.BifrostContext, _ schemas.PostHookRunner, _ func(context.Context), _ schemas.Key, _ *schemas.BifrostPassthroughRequest) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.PassthroughStreamRequest, p.GetProviderKey())
}
