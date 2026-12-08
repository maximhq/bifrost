// Package gnani implements the Gnani AI provider.
package gnani

import (
	"context"
	"strings"
	"time"

	"github.com/maximhq/bifrost/core/providers/openai"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/valyala/fasthttp"
)

// GnaniProvider implements the Provider interface for Gnani AI's API.
type GnaniProvider struct {
	logger              schemas.Logger        // Logger for provider operations
	client              *fasthttp.Client      // HTTP client for unary API requests (ReadTimeout bounds overall response)
	streamingClient     *fasthttp.Client      // HTTP client for streaming API requests (no ReadTimeout; idle governed by NewIdleTimeoutReader)
	networkConfig       schemas.NetworkConfig // Network configuration including extra headers
	sendBackRawRequest  bool                  // Whether to include raw request in BifrostResponse
	sendBackRawResponse bool                  // Whether to include raw response in BifrostResponse
}

// NewGnaniProvider creates a new Gnani provider instance.
func NewGnaniProvider(config *schemas.ProviderConfig, logger schemas.Logger) (*GnaniProvider, error) {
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

	// Configure proxy and retry policy
	client = providerUtils.ConfigureProxy(client, config.ProxyConfig, logger)
	client = providerUtils.ConfigureDialer(client, config.NetworkConfig.AllowPrivateNetwork)
	client = providerUtils.ConfigureTLS(client, config.NetworkConfig, logger)
	streamingClient := providerUtils.BuildStreamingClient(client)
	// Set default BaseURL if not provided
	if config.NetworkConfig.BaseURL == "" {
		config.NetworkConfig.BaseURL = "https://api.vachana.ai"
	}
	config.NetworkConfig.BaseURL = strings.TrimRight(config.NetworkConfig.BaseURL, "/")

	return &GnaniProvider{
		logger:              logger,
		client:              client,
		streamingClient:     streamingClient,
		networkConfig:       config.NetworkConfig,
		sendBackRawRequest:  config.SendBackRawRequest,
		sendBackRawResponse: config.SendBackRawResponse,
	}, nil
}

// GetProviderKey returns the provider identifier for Gnani.
func (provider *GnaniProvider) GetProviderKey() schemas.ModelProvider {
	return schemas.Gnani
}

// Evon accepts the common Gnani key header and the OpenAI-compatible Bearer header.
func chatAuthHeader(key schemas.Key) map[string]string {
	if key.UseOpenAIEndpoints != nil && *key.UseOpenAIEndpoints {
		return openai.BearerAuthHeader(key)
	}
	return map[string]string{"X-API-Key-ID": key.Value.GetValue()}
}

// ChatCompletion performs a chat completion request to the Gnani API.
func (provider *GnaniProvider) ChatCompletion(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostChatRequest) (*schemas.BifrostChatResponse, *schemas.BifrostError) {
	if request == nil || request.Model != "evon-v3.5" {
		return nil, providerUtils.NewBifrostBadRequestError("Gnani chat requires model evon-v3.5")
	}
	return openai.HandleOpenAIChatCompletionRequest(
		ctx,
		provider.client,
		provider.networkConfig.BaseURL+providerUtils.GetPathFromContext(ctx, "/v1/chat/completions"),
		request,
		chatAuthHeader(key),
		provider.networkConfig.ExtraHeaders,
		providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest),
		providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse),
		provider.GetProviderKey(),
		decodeChatResponse,
		nil,
		nil,
		provider.logger,
	)
}

// ChatCompletionStream performs a streaming chat completion request to the Gnani API.
func (provider *GnaniProvider) ChatCompletionStream(ctx *schemas.BifrostContext, postHookRunner schemas.PostHookRunner, postHookSpanFinalizer func(context.Context), key schemas.Key, request *schemas.BifrostChatRequest) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	if request == nil || request.Model != "evon-v3.5" {
		return nil, providerUtils.NewBifrostBadRequestError("Gnani chat requires model evon-v3.5")
	}
	return openai.HandleOpenAIChatCompletionStreaming(
		ctx,
		provider.streamingClient,
		provider.networkConfig.BaseURL+providerUtils.GetPathFromContext(ctx, "/v1/chat/completions"),
		request,
		chatAuthHeader(key),
		provider.networkConfig.ExtraHeaders,
		provider.networkConfig.StreamIdleTimeoutInSeconds,
		providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest),
		providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse),
		provider.GetProviderKey(),
		postHookRunner,
		nil,
		decodeChatResponse,
		nil,
		nil,
		nil,
		nil,
		provider.logger,
		postHookSpanFinalizer,
	)
}

func (provider *GnaniProvider) Responses(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostResponsesRequest) (*schemas.BifrostResponsesResponse, *schemas.BifrostError) {
	chat, err := evonResponsesToChat(request)
	if err != nil {
		return nil, err
	}
	chatResponse, err := provider.ChatCompletion(ctx, key, chat)
	if err != nil {
		return nil, err
	}

	response := chatResponse.ToBifrostResponsesResponse()

	return response, nil
}

// ResponsesStream performs a streaming responses request to the Gnani API.
func (provider *GnaniProvider) ResponsesStream(ctx *schemas.BifrostContext, postHookRunner schemas.PostHookRunner, postHookSpanFinalizer func(context.Context), key schemas.Key, request *schemas.BifrostResponsesRequest) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	chat, err := evonResponsesToChat(request)
	if err != nil {
		return nil, err
	}
	ctx.SetValue(schemas.BifrostContextKeyIsResponsesToChatCompletionFallback, true)
	return provider.ChatCompletionStream(
		ctx,
		postHookRunner,
		postHookSpanFinalizer,
		key,
		chat,
	)
}

func evonResponsesToChat(request *schemas.BifrostResponsesRequest) (*schemas.BifrostChatRequest, *schemas.BifrostError) {
	if request == nil {
		return nil, providerUtils.NewBifrostBadRequestError("responses request is required")
	}
	p := request.Params
	if p != nil && (p.PreviousResponseID != nil || p.Conversation != nil || (p.Store != nil && *p.Store) || (p.Background != nil && *p.Background) || p.BackgroundOptions != nil) {
		return nil, providerUtils.NewBifrostBadRequestError("Evon supports stateless Responses requests only")
	}
	chat := request.ToChatRequest()
	if p == nil {
		return chat, nil
	}
	for _, tool := range p.Tools {
		switch tool.Type {
		case schemas.ResponsesToolTypeFunction:
			// ToChatRequest already converted these.
		case schemas.ResponsesToolTypeWebSearch:
			if opts := tool.ResponsesToolWebSearch; opts != nil && (opts.ExternalWebAccess != nil || opts.Filters != nil ||
				len(opts.SearchContentTypes) > 0 || opts.SearchContextSize != nil || opts.UserLocation != nil ||
				opts.MaxUses != nil || opts.Version != nil) {
				return nil, providerUtils.NewBifrostBadRequestError("Evon web_search accepts only the tool type")
			}
			chat.Params.Tools = append(chat.Params.Tools, schemas.ChatTool{Type: "web_search"})
			if p.ToolChoice != nil {
				choice := p.ToolChoice.ToChatToolChoice()
				if choice == nil || choice.ChatToolChoiceStr == nil || (*choice.ChatToolChoiceStr != "none" && *choice.ChatToolChoiceStr != "auto") {
					return nil, providerUtils.NewBifrostBadRequestError("Evon web_search accepts only auto or none for tool_choice")
				}
				chat.Params.ToolChoice = choice
			}
		default:
			return nil, providerUtils.NewBifrostBadRequestError("Evon supports function and web_search tools")
		}
	}
	return chat, nil
}
