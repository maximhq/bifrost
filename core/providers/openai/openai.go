// Package openai provides the OpenAI provider implementation for the Bifrost framework.
package openai

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"maps"
	"mime/multipart"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/bytedance/sonic"

	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/providers/utils/tokencache"
	schemas "github.com/maximhq/bifrost/core/schemas"
	"github.com/valyala/fasthttp"
)

// OpenAIProvider implements the Provider interface for OpenAI's GPT API.
type OpenAIProvider struct {
	logger               schemas.Logger                // Logger for provider operations
	client               *fasthttp.Client              // HTTP client for unary API requests (ReadTimeout bounds overall response)
	streamingClient      *fasthttp.Client              // HTTP client for streaming API requests (no ReadTimeout; idle governed by NewIdleTimeoutReader)
	networkConfig        schemas.NetworkConfig         // Network configuration including extra headers
	sendBackRawRequest   bool                          // Whether to include raw request in BifrostResponse
	sendBackRawResponse  bool                          // Whether to include raw response in BifrostResponse
	customProviderConfig *schemas.CustomProviderConfig // Custom provider config
	disableStore         bool                          // Whether to force store=false on outgoing requests
	authHTTPClient       *http.Client                  // Client for oauth_key_config token exchanges, routed through proxy_config
	tokens               *tokencache.Cache[string]     // Tokens minted from oauth_key_config, one slot per credential
	processingRegion     schemas.ProcessingRegion      // Processing region the base URL serves from; none for the global endpoint
}

// regionalProcessingHosts maps OpenAI's data residency endpoints to the processing
// region they serve requests from. A request sent to one of them bills the model's
// regional processing uplift.
var regionalProcessingHosts = map[string]schemas.ProcessingRegion{
	"us.api.openai.com": schemas.ProcessingRegionUS,
	"eu.api.openai.com": schemas.ProcessingRegionEU,
}

// processingRegionFromBaseURL returns the processing region baseURL's host serves
// requests from, or none when it is not one of OpenAI's data residency endpoints.
func processingRegionFromBaseURL(baseURL string) schemas.ProcessingRegion {
	parsed, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil {
		return schemas.ProcessingRegionNone
	}
	return regionalProcessingHosts[strings.ToLower(parsed.Hostname())]
}

// NewOpenAIProvider creates a new OpenAI provider instance.
// It initializes the HTTP client with the provided configuration and sets up response pools.
// The client is configured with timeouts, concurrency limits, and optional proxy settings.
func NewOpenAIProvider(config *schemas.ProviderConfig, logger schemas.Logger) *OpenAIProvider {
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

	// // Pre-warm response pools
	// for range config.ConcurrencyAndBufferSize.Concurrency {
	// 	openAIResponsePool.Put(&schemas.BifrostResponse{})
	// }

	// Configure proxy and retry policy
	client = providerUtils.ConfigureProxy(client, config.ProxyConfig, logger)
	client = providerUtils.ConfigureProviderDialer(client, config.NetworkConfig)
	client = providerUtils.ConfigureTLS(client, config.NetworkConfig, logger)
	streamingClient := providerUtils.BuildStreamingClient(client)
	// Set default BaseURL if not provided
	if config.NetworkConfig.BaseURL == "" {
		config.NetworkConfig.BaseURL = "https://api.openai.com"
	}
	config.NetworkConfig.BaseURL = strings.TrimRight(config.NetworkConfig.BaseURL, "/")

	return &OpenAIProvider{
		logger:               logger,
		client:               client,
		streamingClient:      streamingClient,
		networkConfig:        config.NetworkConfig,
		sendBackRawRequest:   config.SendBackRawRequest,
		sendBackRawResponse:  config.SendBackRawResponse,
		customProviderConfig: config.CustomProviderConfig,
		disableStore:         config.OpenAIConfig != nil && config.OpenAIConfig.DisableStore,
		authHTTPClient:       providerUtils.NewProviderHTTPClient(config.ProxyConfig, config.NetworkConfig, logger),
		tokens:               tokencache.New[string](tokencache.Options{}),
		processingRegion:     processingRegionFromBaseURL(config.NetworkConfig.BaseURL),
	}
}

// ProcessingRegion returns the processing region the provider's base URL sends
// requests to, so pricing can apply the model's regional processing uplift.
func (provider *OpenAIProvider) ProcessingRegion() schemas.ProcessingRegion {
	return provider.processingRegion
}

// resolveKey returns key unchanged when it carries a value or no oauth_key_config, otherwise a
// copy whose Value is the bearer minted (or served from cache) for that config. Every method
// resolves at entry, so the rest of the provider, including the shared HandleOpenAI* helpers
// and BearerAuthHeader, keeps reading key.Value and needs no knowledge of OAuth. A static key
// costs two comparisons here; a minted one costs the token cache's warm path.
func (provider *OpenAIProvider) resolveKey(ctx context.Context, key schemas.Key) (schemas.Key, *schemas.BifrostError) {
	// Trimmed, as validateKey and key selection treat a whitespace-only value as no value.
	if key.OAuthKeyConfig == nil || strings.TrimSpace(key.Value.GetValue()) != "" {
		return key, nil
	}
	headers, bErr := tokencache.ResolveBearer(ctx, provider.tokens, "", key.OAuthKeyConfig, provider.authHTTPClient)
	if bErr != nil {
		return key, bErr
	}
	key.Value = *schemas.NewSecretVar(strings.TrimPrefix(headers["Authorization"], "Bearer "))
	return key, nil
}

// GetProviderKey returns the provider identifier for OpenAI.
func (provider *OpenAIProvider) GetProviderKey() schemas.ModelProvider {
	return providerUtils.GetProviderName(schemas.OpenAI, provider.customProviderConfig)
}

// buildRequestURL constructs the full request URL using the provider's configuration.
func (provider *OpenAIProvider) buildRequestURL(ctx *schemas.BifrostContext, defaultPath string, requestType schemas.RequestType) string {
	path, isCompleteURL := providerUtils.GetRequestPath(ctx, defaultPath, provider.customProviderConfig, requestType)
	if isCompleteURL {
		return path
	}
	return provider.networkConfig.BaseURL + path
}

func (provider *OpenAIProvider) ListModels(ctx *schemas.BifrostContext, keys []schemas.Key, request *schemas.BifrostListModelsRequest) (*schemas.BifrostListModelsResponse, *schemas.BifrostError) {
	if err := providerUtils.CheckOperationAllowed(schemas.OpenAI, provider.customProviderConfig, schemas.ListModelsRequest); err != nil {
		return nil, err
	}
	providerName := provider.GetProviderKey()

	if provider.customProviderConfig != nil && provider.customProviderConfig.IsKeyLess {
		return providerUtils.HandleKeylessListModelsRequest(providerName, func() (*schemas.BifrostListModelsResponse, *schemas.BifrostError) {
			return ListModelsByKey(
				ctx,
				provider.client,
				provider.buildRequestURL(ctx, "/v1/models", schemas.ListModelsRequest),
				schemas.Key{Models: schemas.WhiteList{"*"}},
				request.Unfiltered,
				provider.networkConfig.ExtraHeaders,
				providerName,
				providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest),
				providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse),
			)
		})
	}

	url := provider.buildRequestURL(ctx, "/v1/models", schemas.ListModelsRequest)
	sendRawRequest := providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest)
	sendRawResponse := providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse)
	if len(keys) == 0 {
		return ListModelsByKey(ctx, provider.client, url, schemas.Key{}, request.Unfiltered, provider.networkConfig.ExtraHeaders, providerName, sendRawRequest, sendRawResponse)
	}
	// Each key is resolved inside its own list call rather than up front, so a key whose token
	// cannot be minted fails that call and is reported in KeyStatuses like any other failing key.
	// Dropping it beforehand would leave its stored health at the last successful listing.
	return providerUtils.HandleMultipleListModelsRequests(ctx, keys, request,
		func(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostListModelsRequest) (*schemas.BifrostListModelsResponse, *schemas.BifrostError) {
			key, keyErr := provider.resolveKey(ctx, key)
			if keyErr != nil {
				return nil, keyErr
			}
			return ListModelsByKey(ctx, provider.client, url, key, request.Unfiltered, provider.networkConfig.ExtraHeaders, providerName, sendRawRequest, sendRawResponse)
		})
}

// ListModelsByKey performs a list models request for a single key.
// Returns the list-models response, or an error if the request fails.
func ListModelsByKey(
	ctx *schemas.BifrostContext,
	client *fasthttp.Client,
	url string,
	key schemas.Key,
	unfiltered bool,
	extraHeaders map[string]schemas.SecretVar,
	providerName schemas.ModelProvider,
	sendBackRawRequest bool,
	sendBackRawResponse bool,
) (*schemas.BifrostListModelsResponse, *schemas.BifrostError) {
	// Create request
	req := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseRequest(req)
	defer fasthttp.ReleaseResponse(resp)

	// Set any extra headers from network config
	providerUtils.SetExtraHeaders(ctx, req, extraHeaders, nil)

	req.SetRequestURI(url)
	req.Header.SetMethod(http.MethodGet)
	req.Header.SetContentType("application/json")

	if key.Value.GetValue() != "" {
		req.Header.Set("Authorization", "Bearer "+key.Value.GetValue())
	}

	// Make request
	latency, bifrostErr, wait := providerUtils.MakeRequestWithContext(ctx, client, req, resp)
	defer wait()
	if bifrostErr != nil {
		return nil, bifrostErr
	}
	// Extract provider response headers early so they're available on error paths too
	providerResponseHeaders := providerUtils.ExtractProviderResponseHeaders(resp)
	ctx.SetValue(schemas.BifrostContextKeyProviderResponseHeaders, providerResponseHeaders)

	// Handle error response
	if resp.StatusCode() != fasthttp.StatusOK {
		bifrostErr := ParseOpenAIError(resp)
		return nil, providerUtils.SetErrorLatency(bifrostErr, latency)
	}

	// Copy response body before releasing
	responseBody := append([]byte(nil), resp.Body()...)

	openaiResponse := &OpenAIListModelsResponse{}

	// Use enhanced response handler with pre-allocated response
	rawRequest, rawResponse, bifrostErr := providerUtils.HandleProviderResponse(responseBody, openaiResponse, nil, sendBackRawRequest, sendBackRawResponse)
	if bifrostErr != nil {
		return nil, providerUtils.SetErrorLatency(bifrostErr, latency)
	}

	response := openaiResponse.ToBifrostListModelsResponse(providerName, key.Models, key.BlacklistedModels, key.Aliases, unfiltered)

	response.ExtraFields.Latency = latency.Milliseconds()
	response.ExtraFields.ProviderResponseHeaders = providerResponseHeaders

	// Set raw request if enabled
	if providerUtils.ShouldSendBackRawRequest(ctx, sendBackRawRequest) {
		response.ExtraFields.RawRequest = rawRequest
	}

	// Set raw response if enabled
	if sendBackRawResponse {
		response.ExtraFields.RawResponse = rawResponse
	}

	return response, nil
}

// BearerAuthHeader builds the auth header map for OpenAI-compatible providers that authenticate
// with a bearer token. It returns an empty (non-nil) map when the key carries no value (e.g.
// SigV4 / header-based auth supplied via extraHeaders), so callers can pass it directly to the
// Handle*Request functions that take an authHeader map.
func BearerAuthHeader(key schemas.Key) map[string]string {
	headers := map[string]string{}
	if key.Value.GetValue() != "" {
		headers["Authorization"] = "Bearer " + key.Value.GetValue()
	}
	return headers
}

// HandleOpenAIListModelsRequest handles a list models request to OpenAI's API.
func HandleOpenAIListModelsRequest(
	ctx *schemas.BifrostContext,
	client *fasthttp.Client,
	request *schemas.BifrostListModelsRequest,
	url string,
	keys []schemas.Key,
	extraHeaders map[string]schemas.SecretVar,
	providerName schemas.ModelProvider,
	sendBackRawRequest bool,
	sendBackRawResponse bool,
) (*schemas.BifrostListModelsResponse, *schemas.BifrostError) {
	if len(keys) == 0 {
		return ListModelsByKey(ctx, client, url, schemas.Key{}, request.Unfiltered, extraHeaders, providerName, sendBackRawRequest, sendBackRawResponse)
	}
	listModelsByKeyWrapper := func(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostListModelsRequest) (*schemas.BifrostListModelsResponse, *schemas.BifrostError) {
		return ListModelsByKey(ctx, client, url, key, request.Unfiltered, extraHeaders, providerName, sendBackRawRequest, sendBackRawResponse)
	}
	return providerUtils.HandleMultipleListModelsRequests(
		ctx,
		keys,
		request,
		listModelsByKeyWrapper,
	)
}

// ModelRetrieve retrieves a single model's metadata from the OpenAI API.
func (provider *OpenAIProvider) ModelRetrieve(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostModelRetrieveRequest) (*schemas.BifrostModelRetrieveResponse, *schemas.BifrostError) {
	if err := providerUtils.CheckOperationAllowed(schemas.OpenAI, provider.customProviderConfig, schemas.ModelRetrieveRequest); err != nil {
		return nil, err
	}
	key, keyErr := provider.resolveKey(ctx, key)
	if keyErr != nil {
		return nil, keyErr
	}
	if request == nil || request.Model == "" {
		return nil, providerUtils.NewBifrostOperationError("model is required", nil)
	}
	escapedModel, idErr := providerUtils.EscapeResourceID(request.Model, "model")
	if idErr != nil {
		return nil, idErr
	}

	return HandleOpenAIModelRetrieveRequest(
		ctx,
		provider.client,
		provider.buildRequestURL(ctx, "/v1/models/"+escapedModel, schemas.ModelRetrieveRequest),
		key,
		provider.networkConfig.ExtraHeaders,
		provider.GetProviderKey(),
		providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest),
		providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse),
	)
}

// HandleOpenAIModelRetrieveRequest handles a model retrieve request to OpenAI's API.
func HandleOpenAIModelRetrieveRequest(
	ctx *schemas.BifrostContext,
	client *fasthttp.Client,
	url string,
	key schemas.Key,
	extraHeaders map[string]schemas.SecretVar,
	providerName schemas.ModelProvider,
	sendBackRawRequest bool,
	sendBackRawResponse bool,
) (*schemas.BifrostModelRetrieveResponse, *schemas.BifrostError) {
	req := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseRequest(req)
	defer fasthttp.ReleaseResponse(resp)

	// Set any extra headers from network config
	providerUtils.SetExtraHeaders(ctx, req, extraHeaders, nil)

	req.SetRequestURI(url)
	req.Header.SetMethod(http.MethodGet)
	req.Header.SetContentType("application/json")

	if key.Value.GetValue() != "" {
		req.Header.Set("Authorization", "Bearer "+key.Value.GetValue())
	}

	// Make request
	latency, bifrostErr, wait := providerUtils.MakeRequestWithContext(ctx, client, req, resp)
	defer wait()
	if bifrostErr != nil {
		return nil, bifrostErr
	}
	// Extract provider response headers early so they're available on error paths too
	providerResponseHeaders := providerUtils.ExtractProviderResponseHeaders(resp)
	ctx.SetValue(schemas.BifrostContextKeyProviderResponseHeaders, providerResponseHeaders)

	// Handle error response
	if resp.StatusCode() != fasthttp.StatusOK {
		return nil, providerUtils.SetErrorLatency(ParseOpenAIError(resp), latency)
	}

	// Copy response body before releasing
	responseBody := append([]byte(nil), resp.Body()...)

	openaiModel := &OpenAIModel{}

	rawRequest, rawResponse, bifrostErr := providerUtils.HandleProviderResponse(responseBody, openaiModel, nil, sendBackRawRequest, sendBackRawResponse)
	if bifrostErr != nil {
		return nil, providerUtils.SetErrorLatency(bifrostErr, latency)
	}

	response := openaiModel.ToBifrostModelRetrieveResponse(providerName)

	response.ExtraFields.Latency = latency.Milliseconds()
	response.ExtraFields.ProviderResponseHeaders = providerResponseHeaders

	if sendBackRawRequest {
		response.ExtraFields.RawRequest = rawRequest
	}

	if sendBackRawResponse {
		response.ExtraFields.RawResponse = rawResponse
	}

	return response, nil
}

// TextCompletion is not supported by the OpenAI provider.
// Returns an error indicating that text completion is not available.
func (provider *OpenAIProvider) TextCompletion(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostTextCompletionRequest) (*schemas.BifrostTextCompletionResponse, *schemas.BifrostError) {
	if err := providerUtils.CheckOperationAllowed(schemas.OpenAI, provider.customProviderConfig, schemas.TextCompletionRequest); err != nil {
		return nil, err
	}
	key, keyErr := provider.resolveKey(ctx, key)
	if keyErr != nil {
		return nil, keyErr
	}
	return HandleOpenAITextCompletionRequest(
		ctx,
		provider.client,
		provider.buildRequestURL(ctx, "/v1/completions", schemas.TextCompletionRequest),
		request,
		BearerAuthHeader(key),
		provider.networkConfig.ExtraHeaders,
		provider.GetProviderKey(),
		providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest),
		providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse),
		nil,
		nil,
		provider.logger,
	)
}

// HandleOpenAITextCompletionRequest handles a text completion request to OpenAI's API.
func HandleOpenAITextCompletionRequest(
	ctx *schemas.BifrostContext,
	client *fasthttp.Client,
	url string,
	request *schemas.BifrostTextCompletionRequest,
	authHeader map[string]string,
	extraHeaders map[string]schemas.SecretVar,
	providerName schemas.ModelProvider,
	sendBackRawRequest bool,
	sendBackRawResponse bool,
	customResponseHandler responseHandler[schemas.BifrostTextCompletionResponse],
	customErrorConverter ErrorConverter,
	logger schemas.Logger,
) (*schemas.BifrostTextCompletionResponse, *schemas.BifrostError) {
	// Create request
	req := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseRequest(req)
	// resp lifecycle: managed by finalizeOpenAIResponse or released on error paths
	respOwned := true
	defer func() {
		if respOwned {
			fasthttp.ReleaseResponse(resp)
		}
	}()
	activeClient := providerUtils.PrepareResponseStreaming(ctx, client, resp)

	// Set any extra headers from network config
	providerUtils.SetExtraHeaders(ctx, req, extraHeaders, nil)

	req.SetRequestURI(url)
	req.Header.SetMethod(http.MethodPost)
	req.Header.SetContentType("application/json")

	for k, v := range authHeader {
		req.Header.Set(k, v)
	}

	// Large payload passthrough: stream body directly without JSON marshaling
	if lpResult, lpErr, handled := handleOpenAILargePayloadPassthrough(ctx, client, url, authHeader, extraHeaders, providerName, logger); handled {
		if lpErr != nil {
			return nil, lpErr
		}
		if len(lpResult.ResponseBody) > 0 {
			response := &schemas.BifrostTextCompletionResponse{}
			if err := sonic.Unmarshal(lpResult.ResponseBody, response); err != nil {
				return nil, providerUtils.NewBifrostOperationError(schemas.ErrProviderResponseUnmarshal, err)
			}
			response.Usage.PreserveTokenCountZeros(lpResult.ResponseBody, "usage.prompt_tokens", "usage.completion_tokens")
			response.ExtraFields = schemas.BifrostResponseExtraFields{Latency: lpResult.Latency}
			return response, nil
		}
		return &schemas.BifrostTextCompletionResponse{
			Model:       request.Model,
			Usage:       lpResult.Usage,
			ExtraFields: schemas.BifrostResponseExtraFields{Latency: lpResult.Latency},
		}, nil
	}

	jsonData, bifrostErr := providerUtils.CheckContextAndGetRequestBody(
		ctx,
		request,
		func() (*OpenAITextCompletionRequest, error) {
			return ToOpenAITextCompletionRequest(request), nil
		})
	if bifrostErr != nil {
		return nil, bifrostErr
	}

	timedSetBody(ctx, req, jsonData)

	// Make request
	latency, bifrostErr, wait := providerUtils.MakeRequestWithContext(ctx, activeClient, req, resp)
	defer wait()
	if bifrostErr != nil {
		return nil, providerUtils.EnrichError(ctx, bifrostErr, jsonData, nil, sendBackRawRequest, sendBackRawResponse, latency)
	}
	// Extract provider response headers early so they're available on error paths too
	providerResponseHeaders := timedExtractResponseHeaders(ctx, resp)
	ctx.SetValue(schemas.BifrostContextKeyProviderResponseHeaders, providerResponseHeaders)

	// Handle error response
	if resp.StatusCode() != fasthttp.StatusOK {
		if readErr := materializeErrorBody(ctx, resp, customErrorConverter); readErr != nil {
			return nil, providerUtils.EnrichError(ctx, readErr, jsonData, nil, sendBackRawRequest, sendBackRawResponse, latency)
		}
		if customErrorConverter != nil {
			return nil, providerUtils.EnrichError(ctx, customErrorConverter(resp), jsonData, nil, sendBackRawRequest, sendBackRawResponse, latency)
		}
		return nil, providerUtils.EnrichError(ctx, ParseOpenAIError(resp), jsonData, nil, sendBackRawRequest, sendBackRawResponse, latency)
	}

	body, lpResult, finalErr := finalizeOpenAIResponse(ctx, resp, latency, providerName, logger)
	respOwned = false // ownership transferred
	if finalErr != nil {
		return nil, providerUtils.EnrichError(ctx, finalErr, jsonData, nil, sendBackRawRequest, sendBackRawResponse, latency)
	}
	if lpResult != nil {
		return &schemas.BifrostTextCompletionResponse{
			Model:       request.Model,
			Usage:       lpResult.Usage,
			ExtraFields: schemas.BifrostResponseExtraFields{Latency: lpResult.Latency},
		}, nil
	}

	response := &schemas.BifrostTextCompletionResponse{}

	var rawRequest, rawResponse interface{}

	if customResponseHandler != nil {
		// Time the custom handler's decode as the response-parse phase.
		pt, ph := providerUtils.StartResponseParseSpan(ctx)
		rawRequest, rawResponse, bifrostErr = customResponseHandler(body, response, jsonData, sendBackRawRequest, sendBackRawResponse)
		if pt != nil {
			if bifrostErr != nil {
				pt.EndSpan(ph, schemas.SpanStatusError, "response parse failed")
			} else {
				pt.EndSpan(ph, schemas.SpanStatusOk, "")
			}
		}
	} else {
		rawRequest, rawResponse, bifrostErr = providerUtils.HandleProviderResponseCtx(ctx, body, response, jsonData, sendBackRawRequest, sendBackRawResponse)
	}

	if bifrostErr != nil {
		return nil, providerUtils.EnrichError(ctx, bifrostErr, jsonData, body, sendBackRawRequest, sendBackRawResponse, latency)
	}

	response.Usage.PreserveTokenCountZeros(body, "usage.prompt_tokens", "usage.completion_tokens")
	response.ExtraFields.Latency = latency.Milliseconds()
	response.ExtraFields.ProviderResponseHeaders = providerResponseHeaders

	// Set raw request if enabled
	if providerUtils.ShouldSendBackRawRequest(ctx, sendBackRawRequest) {
		response.ExtraFields.RawRequest = rawRequest
	}

	// Set raw response if enabled
	if sendBackRawResponse {
		response.ExtraFields.RawResponse = rawResponse
	}

	return response, nil
}

// TextCompletionStream performs a streaming text completion request to OpenAI's API.
// It formats the request, sends it to OpenAI, and processes the response.
// Returns a channel of BifrostStreamChunk objects or an error if the request fails.
func (provider *OpenAIProvider) TextCompletionStream(ctx *schemas.BifrostContext, postHookRunner schemas.PostHookRunner, postHookSpanFinalizer func(context.Context), key schemas.Key, request *schemas.BifrostTextCompletionRequest) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	if err := providerUtils.CheckOperationAllowed(schemas.OpenAI, provider.customProviderConfig, schemas.TextCompletionStreamRequest); err != nil {
		return nil, err
	}
	key, keyErr := provider.resolveKey(ctx, key)
	if keyErr != nil {
		return nil, keyErr
	}
	return HandleOpenAITextCompletionStreaming(
		ctx,
		provider.streamingClient,
		provider.buildRequestURL(ctx, "/v1/completions", schemas.TextCompletionStreamRequest),
		request,
		BearerAuthHeader(key),
		provider.networkConfig.ExtraHeaders,
		provider.networkConfig.StreamIdleTimeoutInSeconds,
		providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest),
		providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse),
		provider.GetProviderKey(),
		nil,
		postHookRunner,
		nil,
		nil,
		provider.logger,
		postHookSpanFinalizer,
	)
}

// HandleOpenAITextCompletionStreaming handles text completion streaming for OpenAI-compatible APIs.
// This shared function reduces code duplication between providers that use the same SSE format.
func HandleOpenAITextCompletionStreaming(
	ctx *schemas.BifrostContext,
	client *fasthttp.Client,
	url string,
	request *schemas.BifrostTextCompletionRequest,
	authHeader map[string]string,
	extraHeaders map[string]schemas.SecretVar,
	streamIdleTimeoutInSeconds int,
	sendBackRawRequest bool,
	sendBackRawResponse bool,
	providerName schemas.ModelProvider,
	customErrorConverter ErrorConverter,
	postHookRunner schemas.PostHookRunner,
	customResponseHandler responseHandler[schemas.BifrostTextCompletionResponse],
	postResponseConverter func(*schemas.BifrostTextCompletionResponse) *schemas.BifrostTextCompletionResponse,
	logger schemas.Logger,
	postHookSpanFinalizer func(context.Context),
) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	providerUtils.SetStreamIdleTimeoutIfEmpty(ctx, streamIdleTimeoutInSeconds)
	headers := map[string]string{
		"Content-Type":  "application/json",
		"Accept":        "text/event-stream",
		"Cache-Control": "no-cache",
	}

	if authHeader != nil {
		maps.Copy(headers, authHeader)
	}

	jsonBody, bifrostErr := providerUtils.CheckContextAndGetRequestBody(
		ctx,
		request,
		func() (*OpenAITextCompletionRequest, error) {
			reqBody := ToOpenAITextCompletionRequest(request)
			if reqBody != nil {
				reqBody.Stream = schemas.Ptr(true)
				reqBody.StreamOptions = &schemas.ChatStreamOptions{
					IncludeUsage: schemas.Ptr(true),
				}
			}
			return reqBody, nil
		})

	if bifrostErr != nil {
		return nil, bifrostErr
	}

	// Create HTTP request for streaming
	req := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()
	resp.StreamBody = true
	defer fasthttp.ReleaseRequest(req)

	req.Header.SetMethod(http.MethodPost)
	req.SetRequestURI(url)
	req.Header.SetContentType("application/json")

	// Set any extra headers from network config
	providerUtils.SetExtraHeaders(ctx, req, extraHeaders, nil)

	// Set headers
	for key, value := range headers {
		req.Header.Set(key, value)
	}

	setStreamingRequestBody(ctx, req, jsonBody, providerName)

	// Use streaming-aware client when large payload optimization is active — ensures
	// MaxResponseBodySize > 0 so ErrBodyTooLarge triggers StreamBody for Content-Length responses.
	// When PrepareResponseStreaming returns a one-shot per-request client clone, close the
	// socket at EOS instead of returning an idle connection to a pool nothing reuses.
	activeClient := providerUtils.PrepareResponseStreaming(ctx, client, resp)
	if activeClient != client {
		req.SetConnectionClose()
	}

	startTime := time.Now()
	// Make the request
	err := providerUtils.DoStreamingRequest(ctx, activeClient, req, resp)
	if err != nil {
		defer providerUtils.ReleaseStreamingResponse(ctx, resp)
		latency := time.Since(startTime)
		if errors.Is(err, context.Canceled) {
			return nil, providerUtils.EnrichError(ctx, &schemas.BifrostError{
				IsBifrostError: false,
				Error: &schemas.ErrorField{
					Type:    schemas.Ptr(schemas.RequestCancelled),
					Message: schemas.ErrRequestCancelled,
					Error:   err,
				},
			}, jsonBody, nil, sendBackRawRequest, sendBackRawResponse, latency)
		}
		if errors.Is(err, fasthttp.ErrTimeout) || errors.Is(err, context.DeadlineExceeded) {
			return nil, providerUtils.EnrichError(ctx, providerUtils.NewBifrostTimeoutError(schemas.ErrProviderRequestTimedOut, err), jsonBody, nil, sendBackRawRequest, sendBackRawResponse, latency)
		}
		// The request failed before the first response byte (connection refused, server
		// closed an idle/pooled connection, broken pipe, DNS failure, etc.). Mirror the
		// non-streaming path (makeRequestWithDoFunc) and surface this as a retriable upstream
		// connection error (502, IsBifrostError=false) rather than NewBifrostOperationError
		// (500, IsBifrostError=true). The latter caused the retry loop in executeRequestWithRetries
		// to break early on IsBifrostError, so max_retries never applied to streaming connection
		// failures - see https://github.com/maximhq/bifrost/issues/4496.
		return nil, providerUtils.EnrichError(ctx, providerUtils.NewBifrostUpstreamConnectionError(schemas.ErrProviderDoRequest, err), jsonBody, nil, sendBackRawRequest, sendBackRawResponse, latency)
	}

	// Store provider response headers in context before status check so error responses also forward them
	ctx.SetValue(schemas.BifrostContextKeyProviderResponseHeaders, providerUtils.ExtractProviderResponseHeaders(resp))

	// Check for HTTP errors
	if resp.StatusCode() != fasthttp.StatusOK {
		defer providerUtils.ReleaseStreamingResponse(ctx, resp)
		if readErr := materializeErrorBody(ctx, resp, customErrorConverter); readErr != nil {
			return nil, providerUtils.EnrichError(ctx, readErr, jsonBody, nil, sendBackRawRequest, sendBackRawResponse, time.Since(startTime))
		}
		latency := time.Since(startTime)
		if customErrorConverter != nil {
			return nil, providerUtils.EnrichError(ctx, customErrorConverter(resp), jsonBody, nil, sendBackRawRequest, sendBackRawResponse, latency)
		}
		return nil, providerUtils.EnrichError(ctx, ParseOpenAIError(resp), jsonBody, nil, sendBackRawRequest, sendBackRawResponse, latency)
	}

	latency := time.Since(startTime)

	// Large payload streaming passthrough — pipe raw upstream SSE to client
	if providerUtils.SetupStreamingPassthrough(ctx, resp) {
		responseChan := make(chan *schemas.BifrostStreamChunk)
		providerUtils.CloseStream(ctx, responseChan)
		return responseChan, nil
	}

	// Create response channel
	responseChan := make(chan *schemas.BifrostStreamChunk, schemas.DefaultStreamBufferSize)

	// Start streaming in a goroutine
	go func() {
		defer providerUtils.EnsureStreamFinalizerCalled(ctx, postHookSpanFinalizer)
		defer func() {
			if ctx.Err() == context.Canceled {
				providerUtils.HandleStreamCancellation(ctx, postHookRunner, responseChan, logger, postHookSpanFinalizer, jsonBody)
			} else if ctx.Err() == context.DeadlineExceeded {
				providerUtils.HandleStreamTimeout(ctx, postHookRunner, responseChan, logger, postHookSpanFinalizer, jsonBody)
			}
			providerUtils.CloseStream(ctx, responseChan)
		}()
		defer providerUtils.RecoverStreamPanic(ctx, postHookRunner, responseChan, logger, postHookSpanFinalizer)
		defer providerUtils.ReleaseStreamingResponse(ctx, resp)
		// Decompress gzip-encoded streams transparently (no-op for non-gzip)
		reader, releaseGzip := providerUtils.DecompressStreamBody(resp)
		defer releaseGzip()

		// Wrap reader with idle timeout to detect stalled streams.
		reader, stopIdleTimeout := providerUtils.NewIdleTimeoutReader(reader, resp.BodyStream(), providerUtils.GetStreamIdleTimeout(ctx), ctx)
		defer stopIdleTimeout()

		// Setup cancellation handler to close the raw network stream on ctx cancellation,
		// which immediately unblocks any in-progress read (including reads blocked inside a gzip decompression layer).
		stopCancellation := providerUtils.SetupStreamCancellation(ctx, resp.BodyStream(), logger)
		defer stopCancellation()

		// Skip scanner for non-SSE responses — avoids bufio.Scanner buffer bloat
		// on non-line-delimited data (e.g. provider returned JSON instead of SSE).
		reader, nonSSE := providerUtils.DrainNonSSEStreamReader(resp, reader)
		if nonSSE != nil {
			ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
			providerUtils.ProcessAndSendNonSSEStreamError(ctx, postHookRunner, nonSSE, responseChan, logger, postHookSpanFinalizer)
			return
		}

		sseReader := providerUtils.GetSSEDataReader(ctx, reader)

		chunkIndex := -1
		usage := &schemas.BifrostLLMUsage{}
		// Register the accumulating usage handle so a mid-stream
		// cancel/timeout can bill for tokens the provider already processed.
		ctx.SetValue(schemas.BifrostContextKeyStreamAccumulatedUsage, usage)
		// Whether a usage frame has arrived at or after finish_reason; gates the
		// wait_for_usage break. A bool rather than a usage.TotalTokens test, so an upstream
		// that legitimately reports zero tokens still terminates.
		trailingUsageSeen := false

		var choiceZeroFinishReason *string // the synthetic final chunk is choice 0, so it carries only choice 0's reason
		var choicesFinished streamChoiceFinishTracker
		var messageID string
		var created int
		modelName := request.Model
		lastChunkTime := startTime

		for {
			// If context was cancelled/timed out, let defer handle it
			if ctx.Err() != nil {
				return
			}
			data, readErr := sseReader.ReadDataLine()
			if readErr != nil {
				if ctx.Err() != nil {
					return
				}
				// A silent park after finish_reason (#7108): the response is complete, so the
				// idle timeout that finally unblocked the read ends the stream cleanly instead
				// of failing a response the client already has. The timer closed the socket
				// and claimed ConnectionClosed, so the deferred release skips the drain.
				if errors.Is(readErr, providerUtils.ErrStreamIdleTimeout) && choicesFinished.all() {
					ctx.SetValue(schemas.BifrostContextKeyStreamParkedAfterFinish, true)
					if usage.TotalTokens == 0 {
						logger.Warn("provider %s went silent after finish_reason without sending usage; token counts and cost are unavailable for this request", providerName)
					}
					break
				}
				if readErr != io.EOF {
					ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
					logger.Warn("Error reading stream: %v", readErr)
					providerUtils.ProcessAndSendError(ctx, postHookRunner, readErr, responseChan, logger, postHookSpanFinalizer)
					return
				}
				if providerUtils.SSEEndedOnComment(sseReader) {
					// Stopped on a heartbeat: the body is still open, so cleanup must abandon it.
					ctx.SetValue(schemas.BifrostContextKeyStreamParkedAfterFinish, true)
					// Bifrost defaults stream_options.include_usage, so no usage by now means the
					// upstream parked before sending it and this request cannot be costed.
					if usage.TotalTokens == 0 {
						logger.Warn("provider %s ended the stream on heartbeats after finish_reason without sending usage; token counts and cost are unavailable for this request", providerName)
					}
				} else if !providerUtils.SSEStreamEndedOnMarker(sseReader) {
					// The body is fully consumed, so the deferred release must not drain it again.
					ctx.SetValue(schemas.BifrostContextKeyStreamBodyExhausted, true)
				}
				break
			}
			jsonData := string(data)
			var response schemas.BifrostTextCompletionResponse
			if customResponseHandler != nil {
				// Custom handler decodes the raw event itself -> time as "response-parse" stream phase.
				parseStart := time.Now()
				rawRequest, rawResponse, handlerErr := customResponseHandler([]byte(jsonData), &response, nil, sendBackRawRequest, sendBackRawResponse)
				schemas.AddStreamParse(ctx, time.Since(parseStart))
				if handlerErr != nil {
					// TODO fix this
					if sendBackRawRequest {
						handlerErr.ExtraFields.RawRequest = rawRequest
					}
					if sendBackRawResponse {
						handlerErr.ExtraFields.RawResponse = rawResponse
					}
					ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
					providerUtils.ProcessAndSendBifrostError(ctx, postHookRunner, providerUtils.EnrichError(ctx, handlerErr, jsonBody, nil, sendBackRawRequest, sendBackRawResponse, latency), responseChan, logger, postHookSpanFinalizer)
					return
				}
			} else {

				// Quick check for error field (allocation-free using sonic.GetFromString)
				if errorNode, _ := sonic.GetFromString(jsonData, "error"); errorNode.Exists() {
					// Only unmarshal when we know there's an error
					var bifrostErr schemas.BifrostError
					if err := sonic.UnmarshalString(jsonData, &bifrostErr); err == nil {
						if bifrostErr.Error != nil && bifrostErr.Error.Message != "" {
							applyStreamErrorStatus(&bifrostErr)
							ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
							providerUtils.ProcessAndSendBifrostError(ctx, postHookRunner, providerUtils.EnrichError(ctx, &bifrostErr, jsonBody, nil, sendBackRawRequest, sendBackRawResponse, latency), responseChan, logger, postHookSpanFinalizer)
							return
						}
					}
				}

				// Parse into bifrost response. Timed as the "response-parse" stream phase
				// (per-event JSON decode).
				parseStart := time.Now()
				umErr := sonic.UnmarshalString(jsonData, &response)
				schemas.AddStreamParse(ctx, time.Since(parseStart))
				if umErr != nil {
					logger.Warn("Failed to parse stream response: %v", umErr)
					continue
				}
			}

			response.Usage.PreserveTokenCountZeros(data, "usage.prompt_tokens", "usage.completion_tokens")

			// choices be array if nil
			if response.Choices == nil {
				response.Choices = []schemas.BifrostResponseChoice{}
			}

			if postResponseConverter != nil {
				// Per-event mapping -> "convertor" (Convertor) stream phase.
				convStart := time.Now()
				converted := postResponseConverter(&response)
				schemas.AddStreamConvert(ctx, time.Since(convStart))
				if converted != nil {
					response = *converted
				} else {
					logger.Warn("postResponseConverter returned nil; leaving chunk unmodified")
				}
			}

			if response.Model != "" {
				modelName = response.Model
			}

			// Only usage observed once every choice has finished ends a wait_for_usage wait.
			// Some OpenAI-compatible upstreams report usage incrementally (vLLM's
			// stream_continuous_usage_stats; see the "usage comes before final message" note
			// below), and a preliminary frame satisfying the wait would let the finish frame
			// end the stream before the authoritative trailing total arrives - which is #7143
			// again. Decided after this frame's choices are recorded, so a frame carrying BOTH
			// usage and the last finish_reason still counts: that upstream has nothing further to send.
			usageInFrame := false

			// Handle usage-only chunks (when stream_options include_usage is true)
			if response.Usage != nil {
				// Collect usage information and send at the end of the stream
				// Here in some cases usage comes before final message
				// So we need to check if the response.Usage is nil and then if usage != nil
				// then add up all tokens
				// Presence is sticky once any frame reports zero; counts still merge by max.
				usage.PromptTokensExplicitZero = usage.PromptTokensExplicitZero || response.Usage.PromptTokensExplicitZero
				usage.CompletionTokensExplicitZero = usage.CompletionTokensExplicitZero || response.Usage.CompletionTokensExplicitZero
				if response.Usage.PromptTokens > usage.PromptTokens {
					usage.PromptTokens = response.Usage.PromptTokens
				}
				if response.Usage.CompletionTokens > usage.CompletionTokens {
					usage.CompletionTokens = response.Usage.CompletionTokens
				}
				if response.Usage.TotalTokens > usage.TotalTokens {
					usage.TotalTokens = response.Usage.TotalTokens
				}
				calculatedTotal := usage.PromptTokens + usage.CompletionTokens
				if calculatedTotal > usage.TotalTokens {
					usage.TotalTokens = calculatedTotal
				}
				if response.Usage.CompletionTokensDetails != nil {
					usage.CompletionTokensDetails = response.Usage.CompletionTokensDetails
				}
				if response.Usage.PromptTokensDetails != nil {
					usage.PromptTokensDetails = response.Usage.PromptTokensDetails
				}
				usageInFrame = true
				response.Usage = nil
			}

			// Skip empty responses or responses without choices. A usage-only frame lands
			// here, so under wait_for_usage termination has to be evaluated before skipping
			// it: that frame is the exact thing the loop stayed open for, and the check at
			// the bottom of the loop is unreachable once we continue. Guarded and added
			// rather than relocated - the finish state is recorded below this point, so moving
			// the shared check up would stop plain does_not_send_done_marker from breaking
			// on finish_reason at all.
			if len(response.Choices) == 0 {
				if usageInFrame && choicesFinished.all() {
					trailingUsageSeen = true
				}
				if !providerUtils.ProviderSendsDoneMarker(ctx, providerName) && choicesFinished.all() &&
					providerUtils.WaitForStreamUsage(ctx) && trailingUsageSeen {
					break
				}
				continue
			}

			// Handle finish reason, usually in the final chunk. With n>1 every choice ends on its
			// own, and an event may bundle several choices, so every choice is checked. Choice 0's
			// reason moves to the synthetic final chunk; any other choice keeps its reason on its
			// own frame, forwarded below.
			forwardEvent := false
			eventFinished := false
			for i := range response.Choices {
				choice := &response.Choices[i]
				choiceFinished := choice.FinishReason != nil && *choice.FinishReason != ""
				if choiceFinished {
					eventFinished = true
					if choice.Index == 0 {
						choiceZeroFinishReason = choice.FinishReason
						choice.FinishReason = nil
					}
				}
				choicesFinished.observe(choice.Index, choiceFinished)
				if (choice.TextCompletionResponseChoice != nil && choice.TextCompletionResponseChoice.Text != nil) ||
					(choiceFinished && choice.Index != 0) {
					forwardEvent = true
				}
			}
			if usageInFrame && choicesFinished.all() {
				trailingUsageSeen = true
			}
			if eventFinished && choicesFinished.all() {
				// An upstream that parks instead of sending [DONE] can only heartbeat now.
				providerUtils.SSEEndOnCommentAfterFinish(sseReader)
			}

			if response.ID != "" && messageID == "" {
				messageID = response.ID
			}
			if response.Created != 0 && created == 0 {
				created = response.Created
			}

			// Handle regular content chunks
			if forwardEvent {
				chunkIndex++

				response.ExtraFields.ChunkIndex = chunkIndex
				response.ExtraFields.Latency = time.Since(lastChunkTime).Milliseconds()
				lastChunkTime = time.Now()

				if sendBackRawResponse {
					response.ExtraFields.RawResponse = jsonData
					response.ExtraFields.RawResponseFormat = schemas.RawResponseFormatOpenAITextCompletionChunk
				}

				providerUtils.ProcessAndSendResponse(ctx, postHookRunner, providerUtils.GetBifrostResponseForStreamResponse(&response, nil, nil, nil, nil, nil), responseChan, postHookSpanFinalizer)
			}

			// For providers that don't send [DONE] marker break on finish_reason.
			// wait_for_usage is the operator's statement that this upstream still sends the
			// trailing usage-only frame Bifrost asks for via stream_options.include_usage, so
			// hold the loop open for it - breaking here bills the request at zero tokens
			// (#7143). The wait stays bounded: the usage frame above, the two post-finish
			// heartbeat comments armed on finish_reason, EOF, or the stream idle timeout.
			if !providerUtils.ProviderSendsDoneMarker(ctx, providerName) && choicesFinished.all() &&
				(!providerUtils.WaitForStreamUsage(ctx) || trailingUsageSeen) {
				break
			}
		}

		// See HandleOpenAIChatCompletionStreaming: a plain io.EOF cannot distinguish a
		// finished provider from a dead connection, so a terminal marker is required
		// before synthesizing the final chunk.
		if !providerUtils.SSEStreamEndedOnMarker(sseReader) && !choicesFinished.all() {
			providerUtils.SendStreamTruncatedError(ctx, postHookRunner, responseChan, logger, postHookSpanFinalizer, jsonBody)
			return
		}

		response := providerUtils.CreateBifrostTextCompletionChunkResponse(messageID, usage, choiceZeroFinishReason, chunkIndex, schemas.TextCompletionStreamRequest, modelName, created)
		if postResponseConverter != nil {
			response = postResponseConverter(response)
			if response == nil {
				logger.Warn("postResponseConverter returned nil; leaving chunk unmodified")
				return
			}
		}
		// Set raw request if enabled
		if sendBackRawRequest {
			providerUtils.ParseAndSetRawRequest(&response.ExtraFields, jsonBody)
		}
		response.ExtraFields.Latency = time.Since(startTime).Milliseconds()
		ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
		providerUtils.ProcessAndSendResponse(ctx, postHookRunner, providerUtils.GetBifrostResponseForStreamResponse(response, nil, nil, nil, nil, nil), responseChan, postHookSpanFinalizer)
	}()

	return responseChan, nil
}

// ChatCompletion performs a chat completion request to the OpenAI API.
// It supports both text and image content in messages.
// Returns a BifrostResponse containing the completion results or an error if the request fails.
func (provider *OpenAIProvider) ChatCompletion(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostChatRequest) (*schemas.BifrostChatResponse, *schemas.BifrostError) {
	// Check if chat completion is allowed for this provider
	if err := providerUtils.CheckOperationAllowed(schemas.OpenAI, provider.customProviderConfig, schemas.ChatCompletionRequest); err != nil {
		return nil, err
	}
	key, keyErr := provider.resolveKey(ctx, key)
	if keyErr != nil {
		return nil, keyErr
	}

	if provider.disableStore {
		ctx.SetValue(schemas.BifrostContextKeyDisableStore, true)
	}

	return HandleOpenAIChatCompletionRequest(
		ctx,
		provider.client,
		provider.buildRequestURL(ctx, "/v1/chat/completions", schemas.ChatCompletionRequest),
		request,
		BearerAuthHeader(key),
		provider.networkConfig.ExtraHeaders,
		providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest),
		providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse),
		provider.GetProviderKey(),
		nil,
		nil,
		nil,
		provider.logger,
	)
}

// timedSetBody copies the serialized request body onto the fasthttp request inside a
// "request-marshal" span, so the payload copy is attributed to the marshal bucket
// instead of the provider-internal residual.
func timedSetBody(ctx *schemas.BifrostContext, req *fasthttp.Request, body []byte) {
	mt, mh := providerUtils.StartPhaseSpan(ctx, "request-marshal")
	req.SetBody(body)
	if mt != nil {
		mt.EndSpan(mh, schemas.SpanStatusOk, "")
	}
}

// timedExtractResponseHeaders reads the upstream response headers inside a
// "response-finalize" span, so the header copy is attributed to that bucket instead of
// the provider-internal residual.
func timedExtractResponseHeaders(ctx *schemas.BifrostContext, resp *fasthttp.Response) map[string]string {
	ft, fh := providerUtils.StartPhaseSpan(ctx, "response-finalize")
	headers := providerUtils.ExtractProviderResponseHeaders(resp)
	if ft != nil {
		ft.EndSpan(fh, schemas.SpanStatusOk, "")
	}
	return headers
}

// HandleOpenAIChatCompletionRequest handles a chat completion request to OpenAI's API.
func HandleOpenAIChatCompletionRequest(
	ctx *schemas.BifrostContext,
	client *fasthttp.Client,
	url string,
	request *schemas.BifrostChatRequest,
	authHeader map[string]string,
	extraHeaders map[string]schemas.SecretVar,
	sendBackRawRequest bool,
	sendBackRawResponse bool,
	providerName schemas.ModelProvider,
	customResponseHandler responseHandler[schemas.BifrostChatResponse],
	customErrorConverter ErrorConverter,
	signer providerUtils.BodySigner,
	logger schemas.Logger,
) (*schemas.BifrostChatResponse, *schemas.BifrostError) {
	// Create request
	req := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseRequest(req)
	// resp lifecycle: managed by finalizeOpenAIResponse or released on error paths
	respOwned := true
	defer func() {
		if respOwned {
			fasthttp.ReleaseResponse(resp)
		}
	}()
	activeClient := providerUtils.PrepareResponseStreaming(ctx, client, resp)

	// Set any extra headers from network config
	providerUtils.SetExtraHeaders(ctx, req, extraHeaders, nil)

	req.SetRequestURI(url)
	req.Header.SetMethod(http.MethodPost)
	req.Header.SetContentType("application/json")

	for k, v := range authHeader {
		req.Header.Set(k, v)
	}

	// Large payload passthrough: stream body directly without JSON marshaling
	if lpResult, lpErr, handled := handleOpenAILargePayloadPassthrough(ctx, client, url, authHeader, extraHeaders, providerName, logger); handled {
		if lpErr != nil {
			return nil, lpErr
		}
		if len(lpResult.ResponseBody) > 0 {
			response := &schemas.BifrostChatResponse{}
			if err := sonic.Unmarshal(lpResult.ResponseBody, response); err != nil {
				return nil, providerUtils.NewBifrostOperationError(schemas.ErrProviderResponseUnmarshal, err)
			}
			response.Usage.PreserveTokenCountZeros(lpResult.ResponseBody, "usage.prompt_tokens", "usage.completion_tokens")
			response.ExtraFields = schemas.BifrostResponseExtraFields{Latency: lpResult.Latency}
			return response, nil
		}
		return &schemas.BifrostChatResponse{
			Model:       request.Model,
			Usage:       lpResult.Usage,
			ExtraFields: schemas.BifrostResponseExtraFields{Latency: lpResult.Latency},
		}, nil
	}

	jsonData, bifrostErr := providerUtils.CheckContextAndGetRequestBody(
		ctx,
		request,
		func() (*OpenAIChatRequest, error) {
			reqBody := ToOpenAIChatRequest(ctx, request)
			// Resolved here rather than inside the converter, so a failed document fetch surfaces
			// as itself instead of as a provider 400 about a missing file_id.
			if err := ResolveChatFileURLs(ctx, request.Provider, reqBody); err != nil {
				return nil, err
			}
			return reqBody, nil
		})
	if bifrostErr != nil {
		return nil, bifrostErr
	}

	if signer != nil {
		sigHeaders, bErr := signer(jsonData)
		if bErr != nil {
			return nil, bErr
		}
		for k, v := range sigHeaders {
			req.Header.Set(k, v)
		}
	}

	timedSetBody(ctx, req, jsonData)

	// Make request
	latency, bifrostErr, wait := providerUtils.MakeRequestWithContext(ctx, activeClient, req, resp)
	defer wait()
	if bifrostErr != nil {
		return nil, providerUtils.EnrichError(ctx, bifrostErr, jsonData, nil, sendBackRawRequest, sendBackRawResponse, latency)
	}
	// Extract provider response headers early so they're available on error paths too
	providerResponseHeaders := timedExtractResponseHeaders(ctx, resp)
	ctx.SetValue(schemas.BifrostContextKeyProviderResponseHeaders, providerResponseHeaders)

	// Handle error response
	if resp.StatusCode() != fasthttp.StatusOK {
		if readErr := materializeErrorBody(ctx, resp, customErrorConverter); readErr != nil {
			return nil, providerUtils.EnrichError(ctx, readErr, jsonData, nil, sendBackRawRequest, sendBackRawResponse, latency)
		}
		logger.Debug("error from %s provider: status %d", providerName, resp.StatusCode())
		if customErrorConverter != nil {
			return nil, providerUtils.EnrichError(ctx, customErrorConverter(resp), jsonData, nil, sendBackRawRequest, sendBackRawResponse, latency)
		}
		return nil, providerUtils.EnrichError(ctx, ParseOpenAIError(resp), jsonData, nil, sendBackRawRequest, sendBackRawResponse, latency)
	}

	body, lpResult, finalErr := finalizeOpenAIResponse(ctx, resp, latency, providerName, logger)
	respOwned = false // ownership transferred
	if finalErr != nil {
		return nil, providerUtils.EnrichError(ctx, finalErr, jsonData, nil, sendBackRawRequest, sendBackRawResponse, latency)
	}
	if lpResult != nil {
		return &schemas.BifrostChatResponse{
			Model:       request.Model,
			Usage:       lpResult.Usage,
			ExtraFields: schemas.BifrostResponseExtraFields{Latency: lpResult.Latency},
		}, nil
	}
	response := &schemas.BifrostChatResponse{}
	response.ExtraFields.ProviderResponseHeaders = providerResponseHeaders

	var rawRequest, rawResponse interface{}

	if customResponseHandler != nil {
		// The custom handler decodes the body itself; time it as the "response-parse" phase.
		pt, ph := providerUtils.StartResponseParseSpan(ctx)
		rawRequest, rawResponse, bifrostErr = customResponseHandler(body, response, jsonData, sendBackRawRequest, sendBackRawResponse)
		if pt != nil {
			if bifrostErr != nil {
				pt.EndSpan(ph, schemas.SpanStatusError, "response parse failed")
			} else {
				pt.EndSpan(ph, schemas.SpanStatusOk, "")
			}
		}
	} else {
		rawRequest, rawResponse, bifrostErr = providerUtils.HandleProviderResponseCtx(ctx, body, response, jsonData, sendBackRawRequest, sendBackRawResponse)
	}

	if bifrostErr != nil {
		return nil, providerUtils.EnrichError(ctx, bifrostErr, jsonData, body, sendBackRawRequest, sendBackRawResponse, latency)
	}
	response.Usage.PreserveTokenCountZeros(body, "usage.prompt_tokens", "usage.completion_tokens")
	response.Usage.NormalizeReasoningTokens()

	// A 200 is not proof of success on every OpenAI-compatible provider: some report
	// failures in-band once the status line is already committed. Left unchecked those
	// surface to the caller as a 200 with null choices and null usage.
	// The non-custom path already validated body via HandleProviderResponse's
	// sonic.Unmarshal, so it skips the redundant gjson.ValidBytes rescan. A custom
	// handler makes no such guarantee, so validate before scanning to avoid reading an
	// "error" object out of malformed JSON.
	var inBandErr *schemas.BifrostError
	if customResponseHandler != nil {
		inBandErr = ErrorInSuccessfulChatBody(body)
	} else {
		inBandErr = errorInValidatedChatBody(body)
	}
	if inBandErr != nil {
		logger.Debug("in-band error on a 200 from %s provider: %s", providerName, inBandErr.Error.Message)
		return nil, providerUtils.EnrichError(ctx, inBandErr, jsonData, body, sendBackRawRequest, sendBackRawResponse, latency)
	}

	response.ExtraFields.Latency = latency.Milliseconds()

	// Set raw request if enabled
	if providerUtils.ShouldSendBackRawRequest(ctx, sendBackRawRequest) {
		response.ExtraFields.RawRequest = rawRequest
	}

	// Set raw response if enabled
	if providerUtils.ShouldSendBackRawResponse(ctx, sendBackRawResponse) {
		response.ExtraFields.RawResponse = rawResponse
	}

	return response, nil
}

// ChatCompletionStream handles streaming for OpenAI chat completions.
// It formats messages, prepares request body, and uses shared streaming logic.
// Returns a channel for streaming responses and any error that occurred.
func (provider *OpenAIProvider) ChatCompletionStream(ctx *schemas.BifrostContext, postHookRunner schemas.PostHookRunner, postHookSpanFinalizer func(context.Context), key schemas.Key, request *schemas.BifrostChatRequest) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	// Check if chat completion stream is allowed for this provider
	if err := providerUtils.CheckOperationAllowed(schemas.OpenAI, provider.customProviderConfig, schemas.ChatCompletionStreamRequest); err != nil {
		return nil, err
	}
	key, keyErr := provider.resolveKey(ctx, key)
	if keyErr != nil {
		return nil, keyErr
	}
	if provider.disableStore {
		ctx.SetValue(schemas.BifrostContextKeyDisableStore, true)
	}

	// Use shared streaming logic
	return HandleOpenAIChatCompletionStreaming(
		ctx,
		provider.streamingClient,
		provider.buildRequestURL(ctx, "/v1/chat/completions", schemas.ChatCompletionStreamRequest),
		request,
		BearerAuthHeader(key),
		provider.networkConfig.ExtraHeaders,
		provider.networkConfig.StreamIdleTimeoutInSeconds,
		providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest),
		providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse),
		provider.GetProviderKey(),
		postHookRunner,
		nil,
		nil,
		nil,
		nil,
		nil,
		nil,
		provider.logger,
		postHookSpanFinalizer,
	)
}

// streamChoiceFinishTracker reports when every choice a stream has shown has finished. With n>1 each choice
// ends on its own, so the first finish_reason must not end the stream for the choices still generating. It
// counts the choices the upstream actually sends rather than the requested n, which a provider may drop
// (Perplexity's request has no n) or cap. Single-choice streams allocate nothing.
type streamChoiceFinishTracker struct {
	others      map[int]bool // finished state of choices other than 0, allocated when the first one appears
	unfinished  int          // choices seen that have not finished yet
	zeroSeen    bool
	zeroDone    bool
	anyFinished bool
}

// observe records one choice of a stream event and whether it carries the choice's finish_reason.
func (t *streamChoiceFinishTracker) observe(index int, finished bool) {
	if finished {
		t.anyFinished = true
	}
	if index == 0 {
		if !t.zeroSeen {
			t.zeroSeen = true
			t.unfinished++
		}
		if finished && !t.zeroDone {
			t.zeroDone = true
			t.unfinished--
		}
		return
	}
	if t.others == nil {
		t.others = make(map[int]bool)
	}
	done, seen := t.others[index]
	if !seen {
		t.unfinished++
	}
	if finished && !done {
		t.unfinished--
		t.others[index] = true
	} else if !seen {
		t.others[index] = false
	}
}

// all reports whether at least one choice finished and no choice seen so far is still generating.
func (t *streamChoiceFinishTracker) all() bool {
	return t.anyFinished && t.unfinished == 0
}

// chatStreamChoiceCarriesDelta reports whether a streamed chat choice carries anything a client must
// see, including the initial role-only delta. OpenAI commonly sends role:"assistant" with empty content
// first; dropping it leaves strict streaming clients unable to reconstruct a valid message. Refusal and
// Annotations are answer-bearing delta fields just like Content: a refusal IS the model's reply, and
// annotations carry the URL citations behind a web-search answer. Omitting them dropped those chunks
// entirely - the client saw a content-free completion, and the framework's ChatAssistantMessage.Refusal
// / .Annotations assembly (framework/streaming/chat.go) could never fire for any OpenAI-compatible provider.
func chatStreamChoiceCarriesDelta(choice *schemas.BifrostResponseChoice) bool {
	if choice.ChatStreamResponseChoice == nil || choice.ChatStreamResponseChoice.Delta == nil {
		return false
	}
	delta := choice.ChatStreamResponseChoice.Delta
	return delta.Role != nil ||
		(delta.Content != nil && *delta.Content != "") ||
		(delta.Refusal != nil && *delta.Refusal != "") ||
		len(delta.Annotations) > 0 ||
		delta.Reasoning != nil ||
		len(delta.ReasoningDetails) > 0 ||
		delta.Audio != nil ||
		len(delta.Images) > 0 ||
		len(delta.ToolCalls) > 0 ||
		len(delta.ExtraContent) > 0
}

// HandleOpenAIChatCompletionStreaming handles streaming for OpenAI-compatible APIs.
// This shared function reduces code duplication between providers that use the same SSE format.
func HandleOpenAIChatCompletionStreaming(
	ctx *schemas.BifrostContext,
	client *fasthttp.Client,
	url string,
	request *schemas.BifrostChatRequest,
	authHeader map[string]string,
	extraHeaders map[string]schemas.SecretVar,
	streamIdleTimeoutInSeconds int,
	sendBackRawRequest bool,
	sendBackRawResponse bool,
	providerName schemas.ModelProvider,
	postHookRunner schemas.PostHookRunner,
	customRequestConverter func(*schemas.BifrostChatRequest) (providerUtils.RequestBodyWithExtraParams, error),
	customResponseHandler responseHandler[schemas.BifrostChatResponse],
	customErrorConverter ErrorConverter,
	postRequestConverter func(*OpenAIChatRequest) *OpenAIChatRequest,
	postResponseConverter func(*schemas.BifrostChatResponse) *schemas.BifrostChatResponse,
	signer providerUtils.BodySigner,
	logger schemas.Logger,
	postHookSpanFinalizer func(context.Context),
) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	providerUtils.SetStreamIdleTimeoutIfEmpty(ctx, streamIdleTimeoutInSeconds)
	// Check if the request is a redirect from ResponsesStream to ChatCompletionStream
	isResponsesToChatCompletionsFallback := false
	var responsesStreamState *schemas.ChatToResponsesStreamState
	if ctx.Value(schemas.BifrostContextKeyIsResponsesToChatCompletionFallback) != nil {
		isResponsesToChatCompletionsFallbackValue, ok := ctx.Value(schemas.BifrostContextKeyIsResponsesToChatCompletionFallback).(bool)
		if ok && isResponsesToChatCompletionsFallbackValue {
			isResponsesToChatCompletionsFallback = true
			responsesStreamState = schemas.AcquireChatToResponsesStreamState()
		}
	}

	headers := map[string]string{
		"Content-Type":  "application/json",
		"Accept":        "text/event-stream",
		"Cache-Control": "no-cache",
	}

	if authHeader != nil {
		// Copy auth header to headers
		maps.Copy(headers, authHeader)
	}

	// A custom converter can return any concrete body type, so it goes through the
	// interface variant; the default converter keeps its concrete pointer type.
	var jsonBody []byte
	var bifrostErr *schemas.BifrostError
	if customRequestConverter != nil {
		jsonBody, bifrostErr = providerUtils.CheckContextAndGetRequestBodyFromInterface(
			ctx,
			request,
			func() (providerUtils.RequestBodyWithExtraParams, error) {
				return customRequestConverter(request)
			})
	} else {
		jsonBody, bifrostErr = providerUtils.CheckContextAndGetRequestBody(
			ctx,
			request,
			func() (*OpenAIChatRequest, error) {
				reqBody := ToOpenAIChatRequest(ctx, request)
				// Same resolution the non-streaming path does: streaming rejects file_url just as
				// hard, so a URL-sourced document has to be inlined here too.
				if err := ResolveChatFileURLs(ctx, request.Provider, reqBody); err != nil {
					return nil, err
				}
				if reqBody != nil {
					reqBody.Stream = new(true)
					reqBody.StreamOptions = &schemas.ChatStreamOptions{
						IncludeUsage: new(true),
					}
					if postRequestConverter != nil {
						reqBody = postRequestConverter(reqBody)
					}
				}
				return reqBody, nil
			})
	}
	if bifrostErr != nil {
		return nil, bifrostErr
	}

	// Create HTTP request for streaming
	req := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()
	resp.StreamBody = true
	defer fasthttp.ReleaseRequest(req)

	// Updating request
	req.Header.SetMethod(http.MethodPost)
	req.SetRequestURI(url)
	req.Header.SetContentType("application/json")

	// Set any extra headers from network config
	providerUtils.SetExtraHeaders(ctx, req, extraHeaders, nil)

	// Set headers
	for key, value := range headers {
		req.Header.Set(key, value)
	}

	if signer != nil {
		sigHeaders, bErr := signer(jsonBody)
		if bErr != nil {
			defer providerUtils.ReleaseStreamingResponse(ctx, resp)
			return nil, bErr
		}
		for k, v := range sigHeaders {
			req.Header.Set(k, v)
		}
	}

	setStreamingRequestBody(ctx, req, jsonBody, providerName)

	// Use streaming-aware client when large payload optimization is active — ensures
	// MaxResponseBodySize > 0 so ErrBodyTooLarge triggers StreamBody for Content-Length responses.
	// When PrepareResponseStreaming returns a one-shot per-request client clone, close the
	// socket at EOS instead of returning an idle connection to a pool nothing reuses.
	activeClient := providerUtils.PrepareResponseStreaming(ctx, client, resp)
	if activeClient != client {
		req.SetConnectionClose()
	}

	startTime := time.Now()
	// Make the request
	err := providerUtils.DoStreamingRequest(ctx, activeClient, req, resp)
	latency := time.Since(startTime)
	if err != nil {
		defer providerUtils.ReleaseStreamingResponse(ctx, resp)
		if errors.Is(err, context.Canceled) {
			return nil, providerUtils.EnrichError(ctx, &schemas.BifrostError{
				IsBifrostError: false,
				Error: &schemas.ErrorField{
					Type:    schemas.Ptr(schemas.RequestCancelled),
					Message: schemas.ErrRequestCancelled,
					Error:   err,
				},
			}, jsonBody, nil, sendBackRawRequest, sendBackRawResponse, latency)
		}
		if errors.Is(err, fasthttp.ErrTimeout) || errors.Is(err, context.DeadlineExceeded) {
			return nil, providerUtils.EnrichError(ctx, providerUtils.NewBifrostTimeoutError(schemas.ErrProviderRequestTimedOut, err), jsonBody, nil, sendBackRawRequest, sendBackRawResponse, latency)
		}
		// The request failed before the first response byte (connection refused, server
		// closed an idle/pooled connection, broken pipe, DNS failure, etc.). Mirror the
		// non-streaming path (makeRequestWithDoFunc) and surface this as a retriable upstream
		// connection error (502, IsBifrostError=false) rather than NewBifrostOperationError
		// (500, IsBifrostError=true). The latter caused the retry loop in executeRequestWithRetries
		// to break early on IsBifrostError, so max_retries never applied to streaming connection
		// failures - see https://github.com/maximhq/bifrost/issues/4496.
		return nil, providerUtils.EnrichError(ctx, providerUtils.NewBifrostUpstreamConnectionError(schemas.ErrProviderDoRequest, err), jsonBody, nil, sendBackRawRequest, sendBackRawResponse, latency)
	}

	// Store provider response headers in context before status check so error responses also forward them
	ctx.SetValue(schemas.BifrostContextKeyProviderResponseHeaders, providerUtils.ExtractProviderResponseHeaders(resp))

	// Check for HTTP errors
	if resp.StatusCode() != fasthttp.StatusOK {
		defer providerUtils.ReleaseStreamingResponse(ctx, resp)
		if readErr := materializeErrorBody(ctx, resp, customErrorConverter); readErr != nil {
			return nil, providerUtils.EnrichError(ctx, readErr, jsonBody, nil, sendBackRawRequest, sendBackRawResponse, latency)
		}
		if customErrorConverter != nil {
			return nil, providerUtils.EnrichError(ctx, customErrorConverter(resp), jsonBody, nil, sendBackRawRequest, sendBackRawResponse, latency)
		}
		return nil, providerUtils.EnrichError(ctx, ParseOpenAIError(resp), jsonBody, nil, sendBackRawRequest, sendBackRawResponse, latency)
	}

	// Large payload streaming passthrough — pipe raw upstream SSE to client
	if providerUtils.SetupStreamingPassthrough(ctx, resp) {
		responseChan := make(chan *schemas.BifrostStreamChunk)
		providerUtils.CloseStream(ctx, responseChan)
		return responseChan, nil
	}

	// Create response channel
	responseChan := make(chan *schemas.BifrostStreamChunk, schemas.DefaultStreamBufferSize)

	// Start streaming in a goroutine
	go func() {
		defer providerUtils.EnsureStreamFinalizerCalled(ctx, postHookSpanFinalizer)
		defer func() {
			if ctx.Err() == context.Canceled {
				providerUtils.HandleStreamCancellation(ctx, postHookRunner, responseChan, logger, postHookSpanFinalizer, jsonBody)
			} else if ctx.Err() == context.DeadlineExceeded {
				providerUtils.HandleStreamTimeout(ctx, postHookRunner, responseChan, logger, postHookSpanFinalizer, jsonBody)
			}
			// Release the responses stream state if it was acquired (for ResponsesToChatCompletions fallback)
			schemas.ReleaseChatToResponsesStreamState(responsesStreamState)
			providerUtils.CloseStream(ctx, responseChan)
		}()
		defer providerUtils.RecoverStreamPanic(ctx, postHookRunner, responseChan, logger, postHookSpanFinalizer)
		defer providerUtils.ReleaseStreamingResponse(ctx, resp)
		// Decompress gzip-encoded streams transparently (no-op for non-gzip)
		reader, releaseGzip := providerUtils.DecompressStreamBody(resp)
		defer releaseGzip()

		// Wrap reader with idle timeout to detect stalled streams.
		reader, stopIdleTimeout := providerUtils.NewIdleTimeoutReader(reader, resp.BodyStream(), providerUtils.GetStreamIdleTimeout(ctx), ctx)
		defer stopIdleTimeout()

		// Setup cancellation handler to close the raw network stream on ctx cancellation,
		// which immediately unblocks any in-progress read (including reads blocked inside a gzip decompression layer).
		stopCancellation := providerUtils.SetupStreamCancellation(ctx, resp.BodyStream(), logger)
		defer stopCancellation()

		// Skip scanner for non-SSE responses — avoids bufio.Scanner buffer bloat
		// on non-line-delimited data (e.g. provider returned JSON instead of SSE).
		reader, nonSSE := providerUtils.DrainNonSSEStreamReader(resp, reader)
		if nonSSE != nil {
			ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
			providerUtils.ProcessAndSendNonSSEStreamError(ctx, postHookRunner, nonSSE, responseChan, logger, postHookSpanFinalizer)
			return
		}

		sseReader := providerUtils.GetSSEDataReader(ctx, reader)

		chunkIndex := -1
		usage := &schemas.BifrostLLMUsage{}
		// Register the accumulating usage handle so a mid-stream
		// cancel/timeout can bill for tokens the provider already processed.
		ctx.SetValue(schemas.BifrostContextKeyStreamAccumulatedUsage, usage)

		lastChunkTime := startTime

		var choiceZeroFinishReason *string // the synthetic final chunk is choice 0, so it carries only choice 0's reason
		// Choice 0's stop metadata from its finish frame, which is usually not forwarded, so the final chunk carries it.
		var stopSequence *string
		var stopDetails *schemas.ResponsesStopDetails
		var choicesFinished streamChoiceFinishTracker
		var messageID string
		var modelName string
		var created int
		// service_tier is echoed on chunks; propagate to the final chunk for priority/flex billing
		var serviceTier *schemas.BifrostServiceTier
		forwardedTerminalFinishReason := false
		// Upstream frames read but not yet handed to a chunk. Raw capture must not
		// depend on whether a frame becomes a forwarded chunk: finish-only and
		// usage-only frames are documented parts of an OpenAI stream - and the usage
		// frame is the one Bifrost bills from - yet neither reaches the semantic
		// chunk-forwarding branch. Buffering here and draining on the next forwarded
		// chunk (or the synthetic terminal chunk) keeps every frame in upstream
		// order. See
		// https://github.com/maximhq/bifrost/issues/7144.
		//
		// Only populated when sendBackRawResponse is set, and drained on every chunk
		// handed to the client, so a healthy stream holds one to three frames here.
		//
		// A misbehaving upstream is the case that needs a ceiling: nothing drains this
		// queue until a chunk is actually forwarded, and every frame read resets the
		// idle-timeout reader, so a peer that streams only non-forwarding frames keeps
		// the connection alive while growing this without bound. Past the ceiling the
		// queue stops accepting frames and says so once. Truncating an audit trail is
		// unpleasant, but it beats an upstream-driven allocation with no limit, and a
		// healthy stream never approaches it.
		var pendingRawFrames []string
		pendingRawBytes := 0
		rawCaptureTruncated := false
		const maxPendingRawBytes = 1 << 20 // 1 MiB
		queueRawFrame := func(frame string) {
			if pendingRawBytes+len(frame) > maxPendingRawBytes {
				if !rawCaptureTruncated {
					rawCaptureTruncated = true
					logger.Warn("provider %s streamed over %d bytes of frames that produce no client chunk; raw response capture is truncated for this request", providerName, maxPendingRawBytes)
				}
				return
			}
			pendingRawFrames = append(pendingRawFrames, frame)
			pendingRawBytes += len(frame)
		}
		drainPendingRawFrames := func() string {
			joined := strings.Join(pendingRawFrames, "\n\n")
			pendingRawFrames = pendingRawFrames[:0]
			pendingRawBytes = 0
			return joined
		}
		// Defer final completed/incomplete event until usage chunk arrives (fallback path only).
		var pendingFinalEvent *schemas.BifrostResponsesStreamResponse
		usageSeen := false
		// Set only by usage seen at or after finish_reason; gates the wait_for_usage break.
		// Kept separate from usageSeen, which the Bedrock Mantle fallback path also reads.
		trailingUsageSeen := false
		// Fallback path only: tracks whether the upstream ever sent a finish_reason,
		// so a finish_reason that fails to produce a terminal event (e.g. a future
		// regression in ToBifrostResponsesStreamResponse) is treated as truncation
		// instead of a silent stream close.
		fallbackFinishReasonSeen := false

		for {
			// If context was cancelled/timed out, let defer handle it
			if ctx.Err() != nil {
				return
			}
			data, readErr := sseReader.ReadDataLine()
			if readErr != nil {
				if ctx.Err() != nil {
					return
				}
				// A silent park after finish_reason (#7108): the response is complete, so the
				// idle timeout that finally unblocked the read ends the stream cleanly instead
				// of failing a response the client already has. On the Responses fallback path
				// the terminal signal is the pending completed/incomplete event. The timer
				// closed the socket and claimed ConnectionClosed, so the deferred release
				// skips the drain.
				if errors.Is(readErr, providerUtils.ErrStreamIdleTimeout) && (choicesFinished.all() || pendingFinalEvent != nil) {
					ctx.SetValue(schemas.BifrostContextKeyStreamParkedAfterFinish, true)
					if usage.TotalTokens == 0 {
						logger.Warn("provider %s went silent after finish_reason without sending usage; token counts and cost are unavailable for this request", providerName)
					}
					break
				}
				if readErr != io.EOF {
					ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
					logger.Warn("Error reading stream: %v", readErr)
					providerUtils.ProcessAndSendError(ctx, postHookRunner, readErr, responseChan, logger, postHookSpanFinalizer)
					return
				}
				if providerUtils.SSEEndedOnComment(sseReader) {
					// Stopped on a heartbeat: the body is still open, so cleanup must abandon it.
					ctx.SetValue(schemas.BifrostContextKeyStreamParkedAfterFinish, true)
					// Bifrost defaults stream_options.include_usage, so no usage by now means the
					// upstream parked before sending it and this request cannot be costed.
					if usage.TotalTokens == 0 {
						logger.Warn("provider %s ended the stream on heartbeats after finish_reason without sending usage; token counts and cost are unavailable for this request", providerName)
					}
				} else if !providerUtils.SSEStreamEndedOnMarker(sseReader) {
					// The body is fully consumed, so the deferred release must not drain it again.
					ctx.SetValue(schemas.BifrostContextKeyStreamBodyExhausted, true)
				}
				break
			}
			jsonData := string(data)

			// Quick check for error field (allocation-free using sonic.GetFromString)
			if errorNode, _ := sonic.GetFromString(jsonData, "error"); errorNode.Exists() {
				// Only unmarshal when we know there's an error
				var bifrostErr schemas.BifrostError
				if err := sonic.UnmarshalString(jsonData, &bifrostErr); err == nil {
					if bifrostErr.Error != nil && bifrostErr.Error.Message != "" {
						applyStreamErrorStatus(&bifrostErr)
						ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
						providerUtils.ProcessAndSendBifrostError(ctx, postHookRunner, providerUtils.EnrichError(ctx, &bifrostErr, jsonBody, nil, sendBackRawRequest, sendBackRawResponse, latency), responseChan, logger, postHookSpanFinalizer)
						return
					}
				}
			}

			// Parse into bifrost response
			var response schemas.BifrostChatResponse
			if customResponseHandler != nil {
				// Custom handler decodes the raw event itself -> time as "response-parse" stream phase.
				parseStart := time.Now()
				rawRequest, rawResponse, handlerErr := customResponseHandler([]byte(jsonData), &response, nil, sendBackRawRequest, sendBackRawResponse)
				schemas.AddStreamParse(ctx, time.Since(parseStart))
				if handlerErr != nil {
					if sendBackRawRequest {
						handlerErr.ExtraFields.RawRequest = rawRequest
					}
					if sendBackRawResponse {
						handlerErr.ExtraFields.RawResponse = rawResponse
					}
					ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
					providerUtils.ProcessAndSendBifrostError(ctx, postHookRunner, providerUtils.EnrichError(ctx, handlerErr, jsonBody, nil, sendBackRawRequest, sendBackRawResponse, latency), responseChan, logger, postHookSpanFinalizer)
					return
				}
			} else {
				// Per-event decode -> "response-parse" (Serialization) stream phase.
				parseStart := time.Now()
				umErr := sonic.UnmarshalString(jsonData, &response)
				schemas.AddStreamParse(ctx, time.Since(parseStart))
				if umErr != nil {
					logger.Warn("Failed to parse stream response: %v", umErr)
					continue
				}
			}

			response.Usage.PreserveTokenCountZeros(data, "usage.prompt_tokens", "usage.completion_tokens")

			// choices be array if nil
			if response.Choices == nil {
				response.Choices = []schemas.BifrostResponseChoice{}
			}
			response.Usage.NormalizeReasoningTokens()

			// ModelScope-style upstreams put a full `message` object next to
			// `delta` in every stream chunk, and BifrostResponseChoice decodes
			// both embedded shapes. chat.completion.chunk choices carry only
			// delta, so drop the non-stream shape whenever a delta is present
			// (#7294). A message-only frame (no delta) is left untouched.
			for i := range response.Choices {
				if response.Choices[i].ChatStreamResponseChoice != nil {
					response.Choices[i].ChatNonStreamResponseChoice = nil
				}
			}

			// Capture every frame read, on both ingresses. The fallback path cannot do
			// this inside its spread loop: a usage-only frame has choices: [], and
			// ToBifrostResponsesStreamResponse returns nil for that (mux.go:1710), so
			// the loop body never runs and the frame would be lost exactly as #7144
			// describes. Queued frames ride on the next emitted event instead.
			if sendBackRawResponse {
				queueRawFrame(jsonData)
			}

			if isResponsesToChatCompletionsFallback {
				if len(response.Choices) > 0 && response.Choices[0].FinishReason != nil && *response.Choices[0].FinishReason != "" {
					fallbackFinishReasonSeen = true
				}

				// Accumulate usage across chunks; attached to final event below.
				if response.Usage != nil {
					usageSeen = true
					// Presence is sticky once any frame reports zero; counts still merge by max.
					usage.PromptTokensExplicitZero = usage.PromptTokensExplicitZero || response.Usage.PromptTokensExplicitZero
					usage.CompletionTokensExplicitZero = usage.CompletionTokensExplicitZero || response.Usage.CompletionTokensExplicitZero
					if response.Usage.PromptTokens > usage.PromptTokens {
						usage.PromptTokens = response.Usage.PromptTokens
					}
					if response.Usage.CompletionTokens > usage.CompletionTokens {
						usage.CompletionTokens = response.Usage.CompletionTokens
					}
					if response.Usage.TotalTokens > usage.TotalTokens {
						usage.TotalTokens = response.Usage.TotalTokens
					}
					if calculatedTotal := usage.PromptTokens + usage.CompletionTokens; calculatedTotal > usage.TotalTokens {
						usage.TotalTokens = calculatedTotal
					}
					if response.Usage.PromptTokensDetails != nil {
						usage.PromptTokensDetails = response.Usage.PromptTokensDetails
					}
					if response.Usage.CompletionTokensDetails != nil {
						usage.CompletionTokensDetails = response.Usage.CompletionTokensDetails
					}
					if response.Usage.Cost != nil {
						usage.Cost = response.Usage.Cost
					}
				}

				// Per-event mapping (chat->responses) -> "convertor" (Convertor) stream phase.
				convStart := time.Now()
				spreadResponses := response.ToBifrostResponsesStreamResponse(responsesStreamState)
				schemas.AddStreamConvert(ctx, time.Since(convStart))
				rawIdx := providerUtils.ResponsesStreamRawIndex(spreadResponses, 0)
				for i, response := range spreadResponses {
					if response.Type == schemas.ResponsesStreamResponseTypeError {
						bifrostErr := &schemas.BifrostError{
							Type:           schemas.Ptr(string(schemas.ResponsesStreamResponseTypeError)),
							IsBifrostError: false,
							Error:          &schemas.ErrorField{},
						}

						if response.Message != nil {
							bifrostErr.Error.Message = *response.Message
						}
						if response.Param != nil {
							bifrostErr.Error.Param = *response.Param
						}
						if response.Code != nil {
							bifrostErr.Error.Code = response.Code
						}

						ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
						providerUtils.ProcessAndSendBifrostError(ctx, postHookRunner, providerUtils.EnrichError(ctx, bifrostErr, jsonBody, nil, sendBackRawRequest, sendBackRawResponse, latency), responseChan, logger, postHookSpanFinalizer)
						return
					}

					response.ExtraFields.ChunkIndex = response.SequenceNumber
					// RawResponse below is the chat frame; integrations must not echo it as Responses.
					response.ExtraFields.ConvertedRequestType = schemas.ChatCompletionRequest

					// One upstream chat frame spreads into several Responses events.
					// Stamping every one of them made framework/streaming/responses.go
					// concatenate that single frame once per event, so the captured raw
					// response reported frames the provider never sent twice over. Only
					// one event drains, and it carries every frame queued since the last
					// emitted event - including frames that produced no event of their
					// own. It is the event streaming the frame's text or arguments, so the
					// raw text never travels ahead of the normalized text it backs.
					if sendBackRawResponse && i == rawIdx {
						response.ExtraFields.RawResponse = drainPendingRawFrames()
						response.ExtraFields.RawResponseFormat = schemas.RawResponseFormatOpenAIChatCompletionChunk
					}

					if response.Type == schemas.ResponsesStreamResponseTypeCompleted || response.Type == schemas.ResponsesStreamResponseTypeIncomplete {
						// Defer sending until stream end so usage can be attached.
						pendingFinalEvent = response
						continue
					}

					response.ExtraFields.Latency = time.Since(lastChunkTime).Milliseconds()
					lastChunkTime = time.Now()

					providerUtils.ProcessAndSendResponse(ctx, postHookRunner, providerUtils.GetBifrostResponseForStreamResponse(nil, nil, response, nil, nil, nil), responseChan, postHookSpanFinalizer)
				}

				// Mantle sends usage in the chunk *after* the one carrying finish_reason and then
				// [DONE]. Usage is attached to the terminal event at stream end, so this exits as
				// soon as both have been seen instead of waiting for the marker; breaking on
				// finish_reason alone would drop the usage and with it the cost.
				if fallbackFinishReasonSeen && usageSeen &&
					(providerName == schemas.BedrockMantle || providerName == schemas.Bedrock) {
					break
				}
			} else {
				if postResponseConverter != nil {
					// Per-event mapping -> "convertor" (Convertor) stream phase.
					convStart := time.Now()
					converted := postResponseConverter(&response)
					schemas.AddStreamConvert(ctx, time.Since(convStart))
					if converted != nil {
						response = *converted
					} else {
						logger.Warn("postResponseConverter returned nil; leaving chunk unmodified")
					}
				}

				if response.ServiceTier != nil {
					serviceTier = response.ServiceTier
				}

				// Only usage observed once every choice has finished ends a wait_for_usage wait.
				// Some OpenAI-compatible upstreams report usage incrementally (vLLM's
				// stream_continuous_usage_stats; see the "usage comes before final message" note
				// below), and a preliminary frame satisfying the wait would let the finish frame
				// end the stream before the authoritative trailing total arrives - which is #7143
				// again. Decided after this frame's choices are recorded, so a frame carrying BOTH
				// usage and the last finish_reason still counts: that upstream has nothing further to send.
				usageInFrame := false

				// Handle usage-only chunks (when stream_options include_usage is true)
				if response.Usage != nil {
					// Collect usage information and send at the end of the stream
					// Here in some cases usage comes before final message
					// So we need to check if the response.Usage is nil and then if usage != nil
					// then add up all tokens
					// Presence is sticky once any frame reports zero; counts still merge by max.
					usage.PromptTokensExplicitZero = usage.PromptTokensExplicitZero || response.Usage.PromptTokensExplicitZero
					usage.CompletionTokensExplicitZero = usage.CompletionTokensExplicitZero || response.Usage.CompletionTokensExplicitZero
					if response.Usage.PromptTokens > usage.PromptTokens {
						usage.PromptTokens = response.Usage.PromptTokens
					}
					if response.Usage.CompletionTokens > usage.CompletionTokens {
						usage.CompletionTokens = response.Usage.CompletionTokens
					}
					if response.Usage.TotalTokens > usage.TotalTokens {
						usage.TotalTokens = response.Usage.TotalTokens
					}
					calculatedTotal := usage.PromptTokens + usage.CompletionTokens
					if calculatedTotal > usage.TotalTokens {
						usage.TotalTokens = calculatedTotal
					}
					if response.Usage.PromptTokensDetails != nil {
						usage.PromptTokensDetails = response.Usage.PromptTokensDetails
					}
					if response.Usage.CompletionTokensDetails != nil {
						usage.CompletionTokensDetails = response.Usage.CompletionTokensDetails
					}
					if response.Usage.Cost != nil {
						usage.Cost = response.Usage.Cost
					}
					// usageSeen is deliberately not set here: it belongs to the Responses
					// fallback branch above, which is the only reader (the Mantle exit and the
					// terminal-event usage attach). This branch gates on trailingUsageSeen.
					usageInFrame = true
					response.Usage = nil
				}

				if response.Model != "" {
					modelName = response.Model
				}

				// Skip empty responses or responses without choices. A usage-only frame lands
				// here, so under wait_for_usage termination has to be evaluated before skipping
				// it: that frame is the exact thing the loop stayed open for, and the check at
				// the bottom of the loop is unreachable once we continue. Guarded and added
				// rather than relocated - the finish state is recorded below this point, so moving
				// the shared check up would stop plain does_not_send_done_marker from breaking
				// on finish_reason at all.
				if len(response.Choices) == 0 {
					if usageInFrame && choicesFinished.all() {
						trailingUsageSeen = true
					}
					if !providerUtils.ProviderSendsDoneMarker(ctx, providerName) && choicesFinished.all() &&
						providerUtils.WaitForStreamUsage(ctx) && trailingUsageSeen {
						break
					}
					continue
				}

				// Handle finish reason, usually in the final chunk. With n>1 every choice ends
				// on its own, and an event may bundle several choices, so every choice is
				// checked. Choice 0's reason rides the synthetic final chunk unless the event is
				// forwarded; any other choice's finish is forwarded so it stays on its index.
				forwardEvent := false
				eventFinished := false
				choiceZeroFinishedInEvent := false
				for i := range response.Choices {
					choice := &response.Choices[i]
					choiceFinished := choice.FinishReason != nil && *choice.FinishReason != ""
					if choiceFinished {
						eventFinished = true
						if choice.Index == 0 {
							choiceZeroFinishReason = choice.FinishReason
							stopSequence, stopDetails = choice.StopSequence, choice.StopDetails
							choiceZeroFinishedInEvent = true
						}
					}
					choicesFinished.observe(choice.Index, choiceFinished)
					if chatStreamChoiceCarriesDelta(choice) || (choiceFinished && choice.Index != 0) {
						forwardEvent = true
					}
				}
				if usageInFrame && choicesFinished.all() {
					trailingUsageSeen = true
				}
				if eventFinished && choicesFinished.all() {
					// An upstream that parks instead of sending [DONE] can only heartbeat now.
					providerUtils.SSEEndOnCommentAfterFinish(sseReader)
				}

				if response.ID != "" && messageID == "" {
					messageID = response.ID
				}
				if response.Created != 0 && created == 0 {
					created = response.Created
				}

				// Handle regular content chunks, including the initial role-only delta.
				if forwardEvent {
					if choiceZeroFinishedInEvent {
						forwardedTerminalFinishReason = true
					}
					chunkIndex++

					response.ExtraFields.ChunkIndex = chunkIndex
					response.ExtraFields.Latency = time.Since(lastChunkTime).Milliseconds()
					lastChunkTime = time.Now()

					if sendBackRawResponse {
						response.ExtraFields.RawResponse = drainPendingRawFrames()
						response.ExtraFields.RawResponseFormat = schemas.RawResponseFormatOpenAIChatCompletionChunk
					}

					providerUtils.ProcessAndSendResponse(ctx, postHookRunner, providerUtils.GetBifrostResponseForStreamResponse(nil, &response, nil, nil, nil, nil), responseChan, postHookSpanFinalizer)
				}

				// For providers that don't send [DONE] marker break on finish_reason.
				// wait_for_usage is the operator's statement that this upstream still sends the
				// trailing usage-only frame Bifrost asks for via stream_options.include_usage, so
				// hold the loop open for it - breaking here bills the request at zero tokens
				// (#7143). The wait stays bounded: the usage frame above, the two post-finish
				// heartbeat comments armed on finish_reason, EOF, or the stream idle timeout.
				if !providerUtils.ProviderSendsDoneMarker(ctx, providerName) && choicesFinished.all() &&
					(!providerUtils.WaitForStreamUsage(ctx) || trailingUsageSeen) {
					break
				}
			}
		}

		// A dying upstream closes the connection on a chunk boundary, which fasthttp
		// reports as a plain io.EOF — the same read result as a properly terminated
		// body. Truncation is therefore only detectable semantically: require an
		// explicit [DONE], a finish_reason, or (on the fallback path) a terminal
		// Responses event before synthesizing a final chunk. Without one, emitting
		// the synthetic chunk would hand the client a clean, content-free completion
		// that is indistinguishable from a provider that generated zero tokens.
		terminalSignalSeen := providerUtils.SSEStreamEndedOnMarker(sseReader)
		if isResponsesToChatCompletionsFallback {
			// A finish_reason without a resulting terminal event means the conversion
			// path failed to synthesize Completed/Incomplete — treat that as truncation
			// rather than a silent stream close, even though [DONE] may have arrived.
			terminalSignalSeen = pendingFinalEvent != nil || (terminalSignalSeen && !fallbackFinishReasonSeen)
		} else {
			terminalSignalSeen = terminalSignalSeen || choicesFinished.all()
		}
		if !terminalSignalSeen {
			providerUtils.SendStreamTruncatedError(ctx, postHookRunner, responseChan, logger, postHookSpanFinalizer, jsonBody)
			return
		}

		if isResponsesToChatCompletionsFallback {
			if pendingFinalEvent != nil {
				if usageSeen && pendingFinalEvent.Response != nil {
					pendingFinalEvent.Response.Usage = usage.ToResponsesResponseUsage()
				}
				if sendBackRawRequest {
					providerUtils.ParseAndSetRawRequest(&pendingFinalEvent.ExtraFields, jsonBody)
				}
				// The usage-only frame produces no event of its own and arrives after
				// the finish frame that created pendingFinalEvent, so the terminal
				// event is the only carrier it will ever get.
				if sendBackRawResponse && len(pendingRawFrames) > 0 {
					trailing := drainPendingRawFrames()
					if existing, ok := pendingFinalEvent.ExtraFields.RawResponse.(string); ok && existing != "" {
						trailing = existing + "\n\n" + trailing
					}
					pendingFinalEvent.ExtraFields.RawResponse = trailing
					pendingFinalEvent.ExtraFields.RawResponseFormat = schemas.RawResponseFormatOpenAIChatCompletionChunk
				}
				pendingFinalEvent.ExtraFields.Latency = time.Since(startTime).Milliseconds()
				ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
				providerUtils.ProcessAndSendResponse(ctx, postHookRunner, providerUtils.GetBifrostResponseForStreamResponse(nil, nil, pendingFinalEvent, nil, nil, nil), responseChan, postHookSpanFinalizer)
			}
		} else {
			finalFinishReason := choiceZeroFinishReason
			if forwardedTerminalFinishReason {
				finalFinishReason = nil
			}
			response := providerUtils.CreateBifrostChatCompletionChunkResponse(messageID, usage, finalFinishReason, chunkIndex, modelName, created)
			if finalFinishReason != nil {
				response.Choices[0].StopSequence, response.Choices[0].StopDetails = stopSequence, stopDetails
			}
			if postResponseConverter != nil {
				response = postResponseConverter(response)
			}
			// Preserve captured tier so priority/flex billing applies to the streamed response
			if serviceTier != nil {
				response.ServiceTier = serviceTier
			}
			// Set raw request if enabled
			if sendBackRawRequest {
				providerUtils.ParseAndSetRawRequest(&response.ExtraFields, jsonBody)
			}
			// The finish-only and usage-only frames always arrive after the last
			// forwarded content chunk, so this synthetic terminal chunk is the only
			// carrier they will ever get.
			if sendBackRawResponse && len(pendingRawFrames) > 0 {
				response.ExtraFields.RawResponse = drainPendingRawFrames()
				response.ExtraFields.RawResponseFormat = schemas.RawResponseFormatOpenAIChatCompletionChunk
			}
			response.ExtraFields.Latency = time.Since(startTime).Milliseconds()
			ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
			providerUtils.ProcessAndSendResponse(ctx, postHookRunner, providerUtils.GetBifrostResponseForStreamResponse(nil, response, nil, nil, nil, nil), responseChan, postHookSpanFinalizer)
		}
	}()

	return responseChan, nil
}

// Responses performs a responses request to the OpenAI API.
func (provider *OpenAIProvider) Responses(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostResponsesRequest) (*schemas.BifrostResponsesResponse, *schemas.BifrostError) {
	if provider.shouldFallbackResponsesToChat(schemas.ResponsesRequest, schemas.ChatCompletionRequest) {
		chatResponse, err := provider.ChatCompletion(ctx, key, request.ToChatRequest())
		if err != nil {
			return nil, err
		}
		responsesResponse := chatResponse.ToBifrostResponsesResponse()
		// RawResponse is still the chat body; integrations must not echo it as Responses.
		responsesResponse.ExtraFields.ConvertedRequestType = schemas.ChatCompletionRequest
		return responsesResponse, nil
	}

	// Check if chat completion is allowed for this provider
	if err := providerUtils.CheckOperationAllowed(schemas.OpenAI, provider.customProviderConfig, schemas.ResponsesRequest); err != nil {
		return nil, err
	}
	key, keyErr := provider.resolveKey(ctx, key)
	if keyErr != nil {
		return nil, keyErr
	}

	if provider.disableStore {
		ctx.SetValue(schemas.BifrostContextKeyDisableStore, true)
	}

	return HandleOpenAIResponsesRequest(
		ctx,
		provider.client,
		provider.buildRequestURL(ctx, "/v1/responses", schemas.ResponsesRequest),
		request,
		BearerAuthHeader(key),
		provider.networkConfig.ExtraHeaders,
		providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest),
		providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse),
		provider.GetProviderKey(),
		nil,
		nil,
		nil,
		provider.logger,
	)
}

// HandleOpenAIResponsesRequest handles a responses request to OpenAI's API.
func HandleOpenAIResponsesRequest(
	ctx *schemas.BifrostContext,
	client *fasthttp.Client,
	url string,
	request *schemas.BifrostResponsesRequest,
	authHeader map[string]string,
	extraHeaders map[string]schemas.SecretVar,
	sendBackRawRequest bool,
	sendBackRawResponse bool,
	providerName schemas.ModelProvider,
	customResponseHandler responseHandler[schemas.BifrostResponsesResponse],
	customErrorConverter ErrorConverter,
	signer providerUtils.BodySigner,
	logger schemas.Logger,
) (*schemas.BifrostResponsesResponse, *schemas.BifrostError) {
	// Create request
	req := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseRequest(req)
	// resp lifecycle: managed by finalizeOpenAIResponse or released on error paths
	respOwned := true
	defer func() {
		if respOwned {
			fasthttp.ReleaseResponse(resp)
		}
	}()
	activeClient := providerUtils.PrepareResponseStreaming(ctx, client, resp)

	// Set any extra headers from network config
	providerUtils.SetExtraHeaders(ctx, req, extraHeaders, nil)

	req.SetRequestURI(url)
	req.Header.SetMethod(http.MethodPost)
	req.Header.SetContentType("application/json")

	for k, v := range authHeader {
		req.Header.Set(k, v)
	}

	// Large payload passthrough: stream body directly without JSON marshaling
	if lpResult, lpErr, handled := handleOpenAILargePayloadPassthrough(ctx, client, url, authHeader, extraHeaders, providerName, logger); handled {
		if lpErr != nil {
			return nil, lpErr
		}
		if len(lpResult.ResponseBody) > 0 {
			response := &schemas.BifrostResponsesResponse{}
			if err := sonic.Unmarshal(lpResult.ResponseBody, response); err != nil {
				return nil, providerUtils.NewBifrostOperationError(schemas.ErrProviderResponseUnmarshal, err)
			}
			response.Usage.PreserveTokenCountZeros(lpResult.ResponseBody, "usage.input_tokens", "usage.output_tokens")
			response.ExtraFields = schemas.BifrostResponseExtraFields{Latency: lpResult.Latency}
			return response, nil
		}
		return &schemas.BifrostResponsesResponse{
			Model:       request.Model,
			ExtraFields: schemas.BifrostResponseExtraFields{Latency: lpResult.Latency},
		}, nil
	}

	// Use centralized converter
	jsonData, bifrostErr := providerUtils.CheckContextAndGetRequestBody(
		ctx,
		request,
		func() (*OpenAIResponsesRequest, error) {
			if err := checkResponsesInputMedia(ctx, request); err != nil {
				return nil, err
			}
			return ToOpenAIResponsesRequest(ctx, request), nil
		})
	if bifrostErr != nil {
		return nil, bifrostErr
	}

	if signer != nil {
		sigHeaders, bErr := signer(jsonData)
		if bErr != nil {
			return nil, bErr
		}
		for k, v := range sigHeaders {
			req.Header.Set(k, v)
		}
	}

	timedSetBody(ctx, req, jsonData)

	// Make request
	latency, bifrostErr, wait := providerUtils.MakeRequestWithContext(ctx, activeClient, req, resp)
	defer wait()
	if bifrostErr != nil {
		return nil, providerUtils.EnrichError(ctx, bifrostErr, jsonData, nil, sendBackRawRequest, sendBackRawResponse, latency)
	}
	// Extract provider response headers early so they're available on error paths too
	providerResponseHeaders := timedExtractResponseHeaders(ctx, resp)
	ctx.SetValue(schemas.BifrostContextKeyProviderResponseHeaders, providerResponseHeaders)

	// Handle error response
	if resp.StatusCode() != fasthttp.StatusOK {
		if readErr := materializeErrorBody(ctx, resp, customErrorConverter); readErr != nil {
			return nil, providerUtils.EnrichError(ctx, readErr, jsonData, nil, sendBackRawRequest, sendBackRawResponse, latency)
		}
		logger.Debug("error from %s provider: status %d", providerName, resp.StatusCode())
		if customErrorConverter != nil {
			return nil, providerUtils.EnrichError(ctx, customErrorConverter(resp), jsonData, nil, sendBackRawRequest, sendBackRawResponse, latency)
		}
		return nil, providerUtils.EnrichError(ctx, ParseOpenAIError(resp), jsonData, nil, sendBackRawRequest, sendBackRawResponse, latency)
	}

	body, lpResult, finalErr := finalizeOpenAIResponse(ctx, resp, latency, providerName, logger)
	respOwned = false // ownership transferred
	if finalErr != nil {
		return nil, providerUtils.EnrichError(ctx, finalErr, jsonData, nil, sendBackRawRequest, sendBackRawResponse, latency)
	}
	if lpResult != nil {
		return &schemas.BifrostResponsesResponse{
			Model:       request.Model,
			ExtraFields: schemas.BifrostResponseExtraFields{Latency: lpResult.Latency},
		}, nil
	}

	response := &schemas.BifrostResponsesResponse{}

	var rawRequest, rawResponse interface{}

	if customResponseHandler != nil {
		// Time the custom handler's decode as the response-parse phase.
		pt, ph := providerUtils.StartResponseParseSpan(ctx)
		rawRequest, rawResponse, bifrostErr = customResponseHandler(body, response, jsonData, sendBackRawRequest, sendBackRawResponse)
		if pt != nil {
			if bifrostErr != nil {
				pt.EndSpan(ph, schemas.SpanStatusError, "response parse failed")
			} else {
				pt.EndSpan(ph, schemas.SpanStatusOk, "")
			}
		}
	} else {
		rawRequest, rawResponse, bifrostErr = providerUtils.HandleProviderResponseCtx(ctx, body, response, jsonData, sendBackRawRequest, sendBackRawResponse)
	}

	if bifrostErr != nil {
		return nil, providerUtils.EnrichError(ctx, bifrostErr, jsonData, body, sendBackRawRequest, sendBackRawResponse, latency)
	}

	response.Usage.PreserveTokenCountZeros(body, "usage.input_tokens", "usage.output_tokens")

	recordResponsesServerToolUsage(response, jsonData)
	// A background response has no usage yet. It is priced when a later read finds it finished,
	// and that read carries no request, so the tool settings pricing reads are left for whoever
	// records the response. They are a few hundred bytes and hold no message content.
	if response.Background != nil && *response.Background {
		if kept := ResponsesToolPricingContext(jsonData); kept != nil {
			ctx.SetValue(schemas.BifrostContextKeyResponsesToolPricingContext, string(kept))
		}
	}

	response.ExtraFields.Latency = latency.Milliseconds()
	response.ExtraFields.ProviderResponseHeaders = providerResponseHeaders
	// Report the tools the converter dropped for this target (x-bifrost-dropped-unsupported-tools).
	if dropped, ok := ctx.Value(schemas.BifrostContextKeyDroppedUnsupportedTools).([]string); ok && len(dropped) > 0 {
		response.ExtraFields.DroppedUnsupportedTools = dropped
	}
	// And the parameters it dropped (x-bifrost-dropped-compat-params); the compat plugin, when
	// enabled, reports the same list, since it appends to this context key too.
	if dropped, ok := ctx.Value(schemas.BifrostContextKeyCompatDroppedParams).([]string); ok && len(dropped) > 0 {
		response.ExtraFields.DroppedCompatPluginParams = dropped
	}

	// Set raw request if enabled
	if sendBackRawRequest {
		response.ExtraFields.RawRequest = rawRequest
	}

	// Set raw response if enabled
	if sendBackRawResponse {
		response.ExtraFields.RawResponse = rawResponse
	}

	return response, nil
}

// ResponsesStream performs a streaming responses request to the OpenAI API.
func (provider *OpenAIProvider) ResponsesStream(ctx *schemas.BifrostContext, postHookRunner schemas.PostHookRunner, postHookSpanFinalizer func(context.Context), key schemas.Key, request *schemas.BifrostResponsesRequest) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	if provider.shouldFallbackResponsesToChat(schemas.ResponsesStreamRequest, schemas.ChatCompletionStreamRequest) {
		ctx.SetValue(schemas.BifrostContextKeyIsResponsesToChatCompletionFallback, true)
		return provider.ChatCompletionStream(ctx, postHookRunner, postHookSpanFinalizer, key, request.ToChatRequest())
	}

	// Check if chat completion stream is allowed for this provider
	if err := providerUtils.CheckOperationAllowed(schemas.OpenAI, provider.customProviderConfig, schemas.ResponsesStreamRequest); err != nil {
		return nil, err
	}
	key, keyErr := provider.resolveKey(ctx, key)
	if keyErr != nil {
		return nil, keyErr
	}
	if provider.disableStore {
		ctx.SetValue(schemas.BifrostContextKeyDisableStore, true)
	}

	// Use shared streaming logic
	return HandleOpenAIResponsesStreaming(
		ctx,
		provider.streamingClient,
		provider.buildRequestURL(ctx, "/v1/responses", schemas.ResponsesStreamRequest),
		request,
		BearerAuthHeader(key),
		provider.networkConfig.ExtraHeaders,
		provider.networkConfig.StreamIdleTimeoutInSeconds,
		providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest),
		providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse),
		provider.GetProviderKey(),
		postHookRunner,
		nil,
		nil,
		nil,
		backgroundStreamReporter(ctx),
		nil,
		provider.logger,
		postHookSpanFinalizer,
	)
}

// HandleOpenAIResponsesStreaming handles streaming for OpenAI-compatible APIs.
// This shared function reduces code duplication between providers that use the same SSE format.
func HandleOpenAIResponsesStreaming(
	ctx *schemas.BifrostContext,
	client *fasthttp.Client,
	url string,
	request *schemas.BifrostResponsesRequest,
	authHeader map[string]string,
	extraHeaders map[string]schemas.SecretVar,
	streamIdleTimeoutInSeconds int,
	sendBackRawRequest bool,
	sendBackRawResponse bool,
	providerName schemas.ModelProvider,
	postHookRunner schemas.PostHookRunner,
	customResponseHandler responseHandler[schemas.BifrostResponsesStreamResponse],
	customErrorConverter ErrorConverter,
	postRequestConverter func(*OpenAIResponsesRequest) *OpenAIResponsesRequest,
	postResponseConverter func(*schemas.BifrostResponsesStreamResponse) *schemas.BifrostResponsesStreamResponse,
	signer providerUtils.BodySigner,
	logger schemas.Logger,
	postHookSpanFinalizer func(context.Context),
) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	providerUtils.SetStreamIdleTimeoutIfEmpty(ctx, streamIdleTimeoutInSeconds)
	// Prepare SGL headers (SGL typically doesn't require authorization, but we include it if provided)
	headers := map[string]string{
		"Content-Type":  "application/json",
		"Accept":        "text/event-stream",
		"Cache-Control": "no-cache",
	}

	if authHeader != nil {
		// Copy auth header to headers
		maps.Copy(headers, authHeader)
	}

	jsonBody, bifrostErr := providerUtils.CheckContextAndGetRequestBody(
		ctx,
		request,
		func() (*OpenAIResponsesRequest, error) {
			if err := checkResponsesInputMedia(ctx, request); err != nil {
				return nil, err
			}
			reqBody := ToOpenAIResponsesRequest(ctx, request)
			if reqBody != nil {
				reqBody.Stream = schemas.Ptr(true)
				if postRequestConverter != nil {
					reqBody = postRequestConverter(reqBody)
				}
			}
			return reqBody, nil
		})
	if bifrostErr != nil {
		return nil, bifrostErr
	}
	// Create HTTP request for streaming
	req := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()
	resp.StreamBody = true
	defer fasthttp.ReleaseRequest(req)

	req.Header.SetMethod(http.MethodPost)
	req.SetRequestURI(url)
	req.Header.SetContentType("application/json")

	// Set any extra headers from network config
	providerUtils.SetExtraHeaders(ctx, req, extraHeaders, nil)

	// Set headers
	for key, value := range headers {
		req.Header.Set(key, value)
	}

	if signer != nil {
		sigHeaders, bErr := signer(jsonBody)
		if bErr != nil {
			defer providerUtils.ReleaseStreamingResponse(ctx, resp)
			return nil, bErr
		}
		for k, v := range sigHeaders {
			req.Header.Set(k, v)
		}
	}

	setStreamingRequestBody(ctx, req, jsonBody, providerName)

	// Use streaming-aware client when large payload optimization is active — ensures
	// MaxResponseBodySize > 0 so ErrBodyTooLarge triggers StreamBody for Content-Length responses.
	// When PrepareResponseStreaming returns a one-shot per-request client clone, close the
	// socket at EOS instead of returning an idle connection to a pool nothing reuses.
	activeClient := providerUtils.PrepareResponseStreaming(ctx, client, resp)
	if activeClient != client {
		req.SetConnectionClose()
	}

	startTime := time.Now()
	// Make the request
	err := providerUtils.DoStreamingRequest(ctx, activeClient, req, resp)
	latency := time.Since(startTime)
	if err != nil {
		defer providerUtils.ReleaseStreamingResponse(ctx, resp)
		if errors.Is(err, context.Canceled) {
			return nil, providerUtils.EnrichError(ctx, &schemas.BifrostError{
				IsBifrostError: false,
				Error: &schemas.ErrorField{
					Type:    schemas.Ptr(schemas.RequestCancelled),
					Message: schemas.ErrRequestCancelled,
					Error:   err,
				},
			}, jsonBody, nil, sendBackRawRequest, sendBackRawResponse, latency)
		}
		if errors.Is(err, fasthttp.ErrTimeout) || errors.Is(err, context.DeadlineExceeded) {
			return nil, providerUtils.EnrichError(ctx, providerUtils.NewBifrostTimeoutError(schemas.ErrProviderRequestTimedOut, err), jsonBody, nil, sendBackRawRequest, sendBackRawResponse, latency)
		}
		// The request failed before the first response byte (connection refused, server
		// closed an idle/pooled connection, broken pipe, DNS failure, etc.). Mirror the
		// non-streaming path (makeRequestWithDoFunc) and surface this as a retriable upstream
		// connection error (502, IsBifrostError=false) rather than NewBifrostOperationError
		// (500, IsBifrostError=true). The latter caused the retry loop in executeRequestWithRetries
		// to break early on IsBifrostError, so max_retries never applied to streaming connection
		// failures - see https://github.com/maximhq/bifrost/issues/4496.
		return nil, providerUtils.EnrichError(ctx, providerUtils.NewBifrostUpstreamConnectionError(schemas.ErrProviderDoRequest, err), jsonBody, nil, sendBackRawRequest, sendBackRawResponse, latency)
	}

	// Store provider response headers in context before status check so error responses also forward them
	ctx.SetValue(schemas.BifrostContextKeyProviderResponseHeaders, providerUtils.ExtractProviderResponseHeaders(resp))

	// Check for HTTP errors
	if resp.StatusCode() != fasthttp.StatusOK {
		defer providerUtils.ReleaseStreamingResponse(ctx, resp)
		if readErr := materializeErrorBody(ctx, resp, customErrorConverter); readErr != nil {
			return nil, providerUtils.EnrichError(ctx, readErr, jsonBody, nil, sendBackRawRequest, sendBackRawResponse, latency)
		}
		if customErrorConverter != nil {
			return nil, providerUtils.EnrichError(ctx, customErrorConverter(resp), jsonBody, nil, sendBackRawRequest, sendBackRawResponse, latency)
		}
		return nil, providerUtils.EnrichError(ctx, ParseOpenAIError(resp), jsonBody, nil, sendBackRawRequest, sendBackRawResponse, latency)
	}

	// Large payload streaming passthrough — pipe raw upstream SSE to client
	if providerUtils.SetupStreamingPassthrough(ctx, resp) {
		responseChan := make(chan *schemas.BifrostStreamChunk)
		providerUtils.CloseStream(ctx, responseChan)
		return responseChan, nil
	}

	// Create response channel
	responseChan := make(chan *schemas.BifrostStreamChunk, schemas.DefaultStreamBufferSize)

	// Start streaming in a goroutine
	go func() {
		defer providerUtils.EnsureStreamFinalizerCalled(ctx, postHookSpanFinalizer)
		defer func() {
			if ctx.Err() == context.Canceled {
				providerUtils.HandleStreamCancellation(ctx, postHookRunner, responseChan, logger, postHookSpanFinalizer, jsonBody)
			} else if ctx.Err() == context.DeadlineExceeded {
				providerUtils.HandleStreamTimeout(ctx, postHookRunner, responseChan, logger, postHookSpanFinalizer, jsonBody)
			}
			providerUtils.CloseStream(ctx, responseChan)
		}()
		defer providerUtils.RecoverStreamPanic(ctx, postHookRunner, responseChan, logger, postHookSpanFinalizer)
		defer providerUtils.ReleaseStreamingResponse(ctx, resp)
		// Decompress gzip-encoded streams transparently (no-op for non-gzip)
		reader, releaseGzip := providerUtils.DecompressStreamBody(resp)
		defer releaseGzip()

		// Wrap reader with idle timeout to detect stalled streams.
		reader, stopIdleTimeout := providerUtils.NewIdleTimeoutReader(reader, resp.BodyStream(), providerUtils.GetStreamIdleTimeout(ctx), ctx)
		defer stopIdleTimeout()

		// Setup cancellation handler to close the raw network stream on ctx cancellation,
		// which immediately unblocks any in-progress read (including reads blocked inside a gzip decompression layer).
		stopCancellation := providerUtils.SetupStreamCancellation(ctx, resp.BodyStream(), logger)
		defer stopCancellation()

		// Skip scanner for non-SSE responses — avoids bufio.Scanner buffer bloat
		// on non-line-delimited data (e.g. provider returned JSON instead of SSE).
		reader, nonSSE := providerUtils.DrainNonSSEStreamReader(resp, reader)
		if nonSSE != nil {
			ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
			providerUtils.ProcessAndSendNonSSEStreamError(ctx, postHookRunner, nonSSE, responseChan, logger, postHookSpanFinalizer)
			return
		}

		sseReader := providerUtils.GetSSEDataReader(ctx, reader)

		lastChunkTime := startTime
		backgroundToolPricingKept := false

		for {
			// If context was cancelled/timed out, let defer handle it
			if ctx.Err() != nil {
				return
			}
			data, readErr := sseReader.ReadDataLine()
			if readErr != nil {
				if ctx.Err() != nil {
					return
				}
				if readErr != io.EOF {
					ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
					logger.Warn("Error reading stream: %v", readErr)
					providerUtils.ProcessAndSendError(ctx, postHookRunner, readErr, responseChan, logger, postHookSpanFinalizer)
					// The read error is already reported; returning (rather than
					// breaking) keeps the post-loop truncation check from reporting
					// the same dead stream a second time.
					return
				}
				break
			}
			jsonData := string(data)

			// Parse into bifrost response
			var response schemas.BifrostResponsesStreamResponse
			if customResponseHandler != nil {
				// Custom handler decodes the raw event itself -> time as "response-parse" stream phase.
				parseStart := time.Now()
				rawRequest, rawResponse, bifrostErr := customResponseHandler([]byte(jsonData), &response, nil, sendBackRawRequest, sendBackRawResponse)
				schemas.AddStreamParse(ctx, time.Since(parseStart))
				if bifrostErr != nil {
					if sendBackRawRequest {
						bifrostErr.ExtraFields.RawRequest = rawRequest
					}
					if sendBackRawResponse {
						bifrostErr.ExtraFields.RawResponse = rawResponse
					}
					ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
					providerUtils.ProcessAndSendBifrostError(ctx, postHookRunner, providerUtils.EnrichError(ctx, bifrostErr, jsonBody, nil, sendBackRawRequest, sendBackRawResponse, latency), responseChan, logger, postHookSpanFinalizer)
					return
				}
				if sendBackRawResponse {
					response.ExtraFields.RawResponse = jsonData
					response.ExtraFields.RawResponseFormat = schemas.RawResponseFormatOpenAIResponsesStreamEvent
				}
			} else {
				// Per-event decode -> "response-parse" (Serialization) stream phase.
				parseStart := time.Now()
				umErr := sonic.UnmarshalString(jsonData, &response)
				if umErr != nil {
					// shell_call_output_content.delta sends `delta` as an object, which the
					// string field rejects; without this fallback the event is dropped.
					response = schemas.BifrostResponsesStreamResponse{}
					umErr = schemas.UnmarshalResponsesStreamObjectDelta([]byte(jsonData), &response)
				}
				schemas.AddStreamParse(ctx, time.Since(parseStart))
				if umErr != nil {
					logger.Warn("Failed to parse stream response: %v", umErr)
					continue
				}

				if postResponseConverter != nil {
					// Per-event mapping -> "convertor" (Convertor) stream phase.
					convStart := time.Now()
					converted := postResponseConverter(&response)
					schemas.AddStreamConvert(ctx, time.Since(convStart))
					if converted != nil {
						response = *converted
					} else {
						logger.Warn("postResponseConverter returned nil; leaving chunk unmodified")
					}
				}

				if sendBackRawResponse {
					response.ExtraFields.RawResponse = jsonData
					response.ExtraFields.RawResponseFormat = schemas.RawResponseFormatOpenAIResponsesStreamEvent
				}
			}

			if response.Response != nil {
				response.Response.Usage.PreserveTokenCountZeros(data, "response.usage.input_tokens", "response.usage.output_tokens")
			}

			// A background response has no usage until it finishes. When the stream ends first, it
			// is priced from a later read that carries no request, so the tool settings pricing reads
			// are left for whoever records the response, as a unary background create leaves them.
			if !backgroundToolPricingKept && response.Response != nil && response.Response.Background != nil && *response.Response.Background {
				backgroundToolPricingKept = true
				if kept := ResponsesToolPricingContext(jsonBody); kept != nil {
					ctx.SetValue(schemas.BifrostContextKeyResponsesToolPricingContext, string(kept))
				}
			}

			if response.Type == schemas.ResponsesStreamResponseTypeError {
				bifrostErr := responsesStreamError(&response)

				ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
				providerUtils.ProcessAndSendBifrostError(ctx, postHookRunner, providerUtils.EnrichError(ctx, bifrostErr, jsonBody, []byte(jsonData), sendBackRawRequest, sendBackRawResponse, latency), responseChan, logger, postHookSpanFinalizer)
				return
			}

			// Some providers (e.g. Fireworks) send response.failed on HTTP 200 streams
			// instead of a pre-stream 4xx. Convert to BifrostError for consistent handling.
			if response.Type == schemas.ResponsesStreamResponseTypeFailed {
				bifrostErr := responsesStreamError(&response)
				ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
				providerUtils.ProcessAndSendBifrostError(ctx, postHookRunner, providerUtils.EnrichError(ctx, bifrostErr, jsonBody, []byte(jsonData), sendBackRawRequest, sendBackRawResponse, latency), responseChan, logger, postHookSpanFinalizer)
				return
			}

			response.ExtraFields.ChunkIndex = response.SequenceNumber
			if response.Type == schemas.ResponsesStreamResponseTypeCompleted || response.Type == schemas.ResponsesStreamResponseTypeIncomplete {
				recordResponsesServerToolUsage(response.Response, jsonBody)
				// Set raw request if enabled
				if sendBackRawRequest {
					providerUtils.ParseAndSetRawRequest(&response.ExtraFields, jsonBody)
				}
				response.ExtraFields.Latency = time.Since(startTime).Milliseconds()
				// Report the tools and parameters the converter dropped, as the unary response does.
				response.ExtraFields.DroppedUnsupportedTools, _ = ctx.Value(schemas.BifrostContextKeyDroppedUnsupportedTools).([]string)
				if dropped, ok := ctx.Value(schemas.BifrostContextKeyCompatDroppedParams).([]string); ok && len(dropped) > 0 {
					response.ExtraFields.DroppedCompatPluginParams = dropped
				}
				ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
				providerUtils.ProcessAndSendResponse(ctx, postHookRunner, providerUtils.GetBifrostResponseForStreamResponse(nil, nil, &response, nil, nil, nil), responseChan, postHookSpanFinalizer)
				return
			}

			response.ExtraFields.Latency = time.Since(lastChunkTime).Milliseconds()
			lastChunkTime = time.Now()

			providerUtils.ProcessAndSendResponse(ctx, postHookRunner, providerUtils.GetBifrostResponseForStreamResponse(nil, nil, &response, nil, nil, nil), responseChan, postHookSpanFinalizer)
		}

		// The loop returns as soon as a terminal event (completed / incomplete /
		// failed / error) arrives, so falling out of it means the body ended without
		// one. A plain io.EOF cannot distinguish that from a healthy close, so
		// surface it rather than closing the channel silently — a silent close is
		// indistinguishable to the client from a stream that just stopped emitting.
		// A body that ended on [DONE] closed cleanly: a converted chat stream still
		// holding text gets it written on one last chunk.
		if !providerUtils.SSEStreamEndedOnMarker(sseReader) {
			providerUtils.SendStreamTruncatedError(ctx, postHookRunner, responseChan, logger, postHookSpanFinalizer, jsonBody)
		} else {
			providerUtils.SendHeldStreamOutput(ctx, postHookRunner, responseChan, postHookSpanFinalizer, time.Since(startTime))
		}
	}()

	return responseChan, nil
}

// Embedding generates embeddings for the given input text(s).
// The input can be either a single string or a slice of strings for batch embedding.
// Returns a BifrostResponse containing the embedding(s) and any error that occurred.
func (provider *OpenAIProvider) Embedding(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostEmbeddingRequest) (*schemas.BifrostEmbeddingResponse, *schemas.BifrostError) {
	// Check if embedding is allowed for this provider
	if err := providerUtils.CheckOperationAllowed(schemas.OpenAI, provider.customProviderConfig, schemas.EmbeddingRequest); err != nil {
		return nil, err
	}
	key, keyErr := provider.resolveKey(ctx, key)
	if keyErr != nil {
		return nil, keyErr
	}

	// Use the shared embedding request handler
	return HandleOpenAIEmbeddingRequest(
		ctx,
		provider.client,
		provider.buildRequestURL(ctx, "/v1/embeddings", schemas.EmbeddingRequest),
		request,
		BearerAuthHeader(key),
		provider.networkConfig.ExtraHeaders,
		provider.GetProviderKey(),
		providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest),
		providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse),
		nil,
		nil,
		provider.logger,
	)
}

// HandleOpenAIEmbeddingRequest handles embedding requests for OpenAI-compatible APIs.
// This shared function reduces code duplication between providers that use the same embedding request format.
func HandleOpenAIEmbeddingRequest(
	ctx *schemas.BifrostContext,
	client *fasthttp.Client,
	url string,
	request *schemas.BifrostEmbeddingRequest,
	authHeader map[string]string,
	extraHeaders map[string]schemas.SecretVar,
	providerName schemas.ModelProvider,
	sendBackRawRequest bool,
	sendBackRawResponse bool,
	customResponseHandler responseHandler[schemas.BifrostEmbeddingResponse],
	customErrorConverter ErrorConverter,
	logger schemas.Logger,
) (*schemas.BifrostEmbeddingResponse, *schemas.BifrostError) {
	// Create request
	req := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseRequest(req)
	// resp lifecycle: managed by finalizeOpenAIResponse or released on error paths
	respOwned := true
	defer func() {
		if respOwned {
			fasthttp.ReleaseResponse(resp)
		}
	}()
	activeClient := providerUtils.PrepareResponseStreaming(ctx, client, resp)

	// Set any extra headers from network config
	providerUtils.SetExtraHeaders(ctx, req, extraHeaders, nil)

	req.SetRequestURI(url)
	req.Header.SetMethod(http.MethodPost)
	req.Header.SetContentType("application/json")

	for k, v := range authHeader {
		req.Header.Set(k, v)
	}

	// Large payload passthrough: stream body directly without JSON marshaling
	if lpResult, lpErr, handled := handleOpenAILargePayloadPassthrough(ctx, client, url, authHeader, extraHeaders, providerName, logger); handled {
		if lpErr != nil {
			return nil, lpErr
		}
		if len(lpResult.ResponseBody) > 0 {
			response := &schemas.BifrostEmbeddingResponse{}
			if err := sonic.Unmarshal(lpResult.ResponseBody, response); err != nil {
				return nil, providerUtils.NewBifrostOperationError(schemas.ErrProviderResponseUnmarshal, err)
			}
			response.ExtraFields = schemas.BifrostResponseExtraFields{Latency: lpResult.Latency}
			return response, nil
		}
		return &schemas.BifrostEmbeddingResponse{
			Model:       request.Model,
			Usage:       lpResult.Usage,
			ExtraFields: schemas.BifrostResponseExtraFields{Latency: lpResult.Latency},
		}, nil
	}

	// Use centralized converter
	jsonData, bifrostErr := providerUtils.CheckContextAndGetRequestBody(
		ctx,
		request,
		func() (*OpenAIEmbeddingRequest, error) {
			return ToOpenAIEmbeddingRequest(request, providerName)
		})
	if bifrostErr != nil {
		return nil, bifrostErr
	}

	timedSetBody(ctx, req, jsonData)

	// Make request
	latency, bifrostErr, wait := providerUtils.MakeRequestWithContext(ctx, activeClient, req, resp)
	defer wait()
	if bifrostErr != nil {
		return nil, providerUtils.EnrichError(ctx, bifrostErr, jsonData, nil, sendBackRawRequest, sendBackRawResponse, latency)
	}
	// Extract provider response headers early so they're available on error paths too
	providerResponseHeaders := timedExtractResponseHeaders(ctx, resp)
	ctx.SetValue(schemas.BifrostContextKeyProviderResponseHeaders, providerResponseHeaders)

	// Handle error response
	if resp.StatusCode() != fasthttp.StatusOK {
		if readErr := materializeErrorBody(ctx, resp, customErrorConverter); readErr != nil {
			return nil, providerUtils.EnrichError(ctx, readErr, jsonData, nil, sendBackRawRequest, sendBackRawResponse, latency)
		}
		logger.Debug(fmt.Sprintf("error from %s provider: status %d", providerName, resp.StatusCode()))
		if customErrorConverter != nil {
			return nil, providerUtils.EnrichError(ctx, customErrorConverter(resp), jsonData, nil, sendBackRawRequest, sendBackRawResponse, latency)
		}
		return nil, providerUtils.EnrichError(ctx, ParseOpenAIError(resp), jsonData, nil, sendBackRawRequest, sendBackRawResponse, latency)
	}

	body, lpResult, finalErr := finalizeOpenAIResponse(ctx, resp, latency, providerName, logger)
	respOwned = false // ownership transferred
	if finalErr != nil {
		return nil, providerUtils.EnrichError(ctx, finalErr, jsonData, nil, sendBackRawRequest, sendBackRawResponse, latency)
	}
	if lpResult != nil {
		return &schemas.BifrostEmbeddingResponse{
			Model:       request.Model,
			Usage:       lpResult.Usage,
			ExtraFields: schemas.BifrostResponseExtraFields{Latency: lpResult.Latency},
		}, nil
	}

	response := &schemas.BifrostEmbeddingResponse{}

	var rawRequest, rawResponse interface{}

	if customResponseHandler != nil {
		// Time the custom handler's decode as the response-parse phase.
		pt, ph := providerUtils.StartResponseParseSpan(ctx)
		rawRequest, rawResponse, bifrostErr = customResponseHandler(body, response, jsonData, sendBackRawRequest, sendBackRawResponse)
		if pt != nil {
			if bifrostErr != nil {
				pt.EndSpan(ph, schemas.SpanStatusError, "response parse failed")
			} else {
				pt.EndSpan(ph, schemas.SpanStatusOk, "")
			}
		}
	} else {
		rawRequest, rawResponse, bifrostErr = providerUtils.HandleProviderResponseCtx(ctx, body, response, jsonData, sendBackRawRequest, sendBackRawResponse)
	}

	if bifrostErr != nil {
		return nil, providerUtils.EnrichError(ctx, bifrostErr, jsonData, body, sendBackRawRequest, sendBackRawResponse, latency)
	}

	response.ExtraFields.Latency = latency.Milliseconds()
	response.ExtraFields.ProviderResponseHeaders = providerResponseHeaders

	// Set raw request if enabled
	if sendBackRawRequest {
		response.ExtraFields.RawRequest = rawRequest
	}

	// Set raw response if enabled
	if sendBackRawResponse {
		response.ExtraFields.RawResponse = rawResponse
	}

	return response, nil
}

// shouldFallbackResponsesToChat reports whether a Responses call should be
// transparently translated into Chat Completions. This applies when a custom
// provider disables the Responses operation but still allows Chat Completions.
func (provider *OpenAIProvider) shouldFallbackResponsesToChat(responsesOp, chatOp schemas.RequestType) bool {
	cfg := provider.customProviderConfig
	if cfg == nil || cfg.AllowedRequests == nil {
		return false
	}
	return !cfg.IsOperationAllowed(responsesOp) && cfg.IsOperationAllowed(chatOp)
}

// Speech handles non-streaming speech synthesis requests.
// It formats the request body, makes the API call, and returns the response.
// Returns the response and any error that occurred.
func (provider *OpenAIProvider) Speech(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostSpeechRequest) (*schemas.BifrostSpeechResponse, *schemas.BifrostError) {
	if err := providerUtils.CheckOperationAllowed(schemas.OpenAI, provider.customProviderConfig, schemas.SpeechRequest); err != nil {
		return nil, err
	}
	key, keyErr := provider.resolveKey(ctx, key)
	if keyErr != nil {
		return nil, keyErr
	}

	return HandleOpenAISpeechRequest(
		ctx,
		provider.client,
		provider.buildRequestURL(ctx, "/v1/audio/speech", schemas.SpeechRequest),
		request,
		key,
		provider.networkConfig.ExtraHeaders,
		nil,
		provider.GetProviderKey(),
		providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest),
		providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse),
		nil,
		provider.logger,
	)
}

// HandleOpenAISpeechRequest handles speech requests for OpenAI-compatible APIs.
// This shared function reduces code duplication between providers that use the same speech request format.
func HandleOpenAISpeechRequest(
	ctx *schemas.BifrostContext,
	client *fasthttp.Client,
	url string,
	request *schemas.BifrostSpeechRequest,
	key schemas.Key,
	extraHeaders map[string]schemas.SecretVar,
	authHeaders map[string]string,
	providerName schemas.ModelProvider,
	sendBackRawRequest bool,
	sendBackRawResponse bool,
	customResponseHandler responseHandler[schemas.BifrostSpeechResponse],
	logger schemas.Logger,
) (*schemas.BifrostSpeechResponse, *schemas.BifrostError) {
	// Create request
	req := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseRequest(req)
	// resp lifecycle: managed by finalizeOpenAIResponse or released on error paths
	respOwned := true
	defer func() {
		if respOwned {
			fasthttp.ReleaseResponse(resp)
		}
	}()
	activeClient := providerUtils.PrepareResponseStreaming(ctx, client, resp)

	// Set any extra headers from network config
	providerUtils.SetExtraHeaders(ctx, req, extraHeaders, nil)

	req.SetRequestURI(url)
	req.Header.SetMethod(http.MethodPost)
	req.Header.SetContentType("application/json")
	// Prefer provider-supplied auth headers (e.g. Azure service principal / api-key); else Bearer from key.
	if len(authHeaders) == 0 {
		authHeaders = BearerAuthHeader(key)
	}
	for k, v := range authHeaders {
		req.Header.Set(k, v)
	}

	// Large payload passthrough: stream body directly without JSON marshaling
	if lpResult, lpErr, handled := handleOpenAILargePayloadPassthrough(ctx, client, url, authHeaders, extraHeaders, providerName, logger); handled {
		if lpErr != nil {
			return nil, lpErr
		}
		// Speech response is raw audio bytes (MP3/WAV), not JSON
		return &schemas.BifrostSpeechResponse{
			Audio:       lpResult.ResponseBody,
			ExtraFields: schemas.BifrostResponseExtraFields{Latency: lpResult.Latency},
		}, nil
	}

	jsonData, bifrostErr := providerUtils.CheckContextAndGetRequestBody(
		ctx,
		request,
		func() (*OpenAISpeechRequest, error) { return ToOpenAISpeechRequest(request), nil })
	if bifrostErr != nil {
		return nil, bifrostErr
	}

	timedSetBody(ctx, req, jsonData)

	// Make request
	latency, bifrostErr, wait := providerUtils.MakeRequestWithContext(ctx, activeClient, req, resp)
	defer wait()
	if bifrostErr != nil {
		return nil, providerUtils.EnrichError(ctx, bifrostErr, jsonData, nil, sendBackRawRequest, sendBackRawResponse, latency)
	}
	// Extract provider response headers early so they're available on error paths too
	providerResponseHeaders := timedExtractResponseHeaders(ctx, resp)
	ctx.SetValue(schemas.BifrostContextKeyProviderResponseHeaders, providerResponseHeaders)

	// Handle error response
	if resp.StatusCode() != fasthttp.StatusOK {
		if readErr := providerUtils.MaterializeStreamErrorBody(ctx, resp); readErr != nil {
			return nil, providerUtils.EnrichError(ctx, readErr, jsonData, nil, sendBackRawRequest, sendBackRawResponse, latency)
		}
		logger.Debug(fmt.Sprintf("error from %s provider: status %d", providerName, resp.StatusCode()))
		return nil, providerUtils.EnrichError(ctx, ParseOpenAIError(resp), jsonData, nil, sendBackRawRequest, sendBackRawResponse, latency)
	}

	// Get the binary audio data from the response body
	body, lpResult, finalErr := finalizeOpenAIResponse(ctx, resp, latency, providerName, logger)
	respOwned = false // ownership transferred
	if finalErr != nil {
		return nil, providerUtils.EnrichError(ctx, finalErr, jsonData, nil, sendBackRawRequest, sendBackRawResponse, latency)
	}
	if lpResult != nil {
		return &schemas.BifrostSpeechResponse{
			ExtraFields: schemas.BifrostResponseExtraFields{Latency: lpResult.Latency},
		}, nil
	}

	// Create final response with the audio data
	// Note: For speech synthesis, we return the binary audio data in the raw response
	// The audio data is typically in MP3, WAV, or other audio formats as specified by response_format
	bifrostResponse := &schemas.BifrostSpeechResponse{
		Audio: body,
		ExtraFields: schemas.BifrostResponseExtraFields{
			Latency:                 latency.Milliseconds(),
			ProviderResponseHeaders: providerResponseHeaders,
		},
	}

	if sendBackRawRequest {
		providerUtils.ParseAndSetRawRequest(&bifrostResponse.ExtraFields, jsonData)
	}

	return bifrostResponse, nil
}

// SpeechStream handles streaming for speech synthesis.
// It formats the request body, creates HTTP request, and uses shared streaming logic.
// Returns a channel for streaming responses and any error that occurred.
func (provider *OpenAIProvider) SpeechStream(ctx *schemas.BifrostContext, postHookRunner schemas.PostHookRunner, postHookSpanFinalizer func(context.Context), key schemas.Key, request *schemas.BifrostSpeechRequest) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	if err := providerUtils.CheckOperationAllowed(schemas.OpenAI, provider.customProviderConfig, schemas.SpeechStreamRequest); err != nil {
		return nil, err
	}
	key, keyErr := provider.resolveKey(ctx, key)
	if keyErr != nil {
		return nil, keyErr
	}

	for _, model := range providerUtils.UnsupportedSpeechStreamModels {
		if model == request.Model {
			return nil, providerUtils.NewBifrostBadRequestError(fmt.Sprintf("model %s is not supported for streaming speech synthesis", model))
		}
	}

	return HandleOpenAISpeechStreamRequest(
		ctx,
		provider.streamingClient,
		provider.buildRequestURL(ctx, "/v1/audio/speech", schemas.SpeechStreamRequest),
		request,
		BearerAuthHeader(key),
		provider.networkConfig.ExtraHeaders,
		provider.networkConfig.StreamIdleTimeoutInSeconds,
		providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest),
		providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse),
		provider.GetProviderKey(),
		postHookRunner,
		nil,
		nil,
		provider.logger,
		postHookSpanFinalizer,
	)
}

// HandleOpenAISpeechStreamRequest handles speech stream requests for OpenAI-compatible APIs.
// This shared function reduces code duplication between providers that use the same speech stream request format.
func HandleOpenAISpeechStreamRequest(
	ctx *schemas.BifrostContext,
	client *fasthttp.Client,
	url string,
	request *schemas.BifrostSpeechRequest,
	authHeader map[string]string,
	extraHeaders map[string]schemas.SecretVar,
	streamIdleTimeoutInSeconds int,
	sendBackRawRequest bool,
	sendBackRawResponse bool,
	providerName schemas.ModelProvider,
	postHookRunner schemas.PostHookRunner,
	postRequestConverter func(*OpenAISpeechRequest) *OpenAISpeechRequest,
	postResponseConverter func(*schemas.BifrostSpeechStreamResponse) *schemas.BifrostSpeechStreamResponse,
	logger schemas.Logger,
	postHookSpanFinalizer func(context.Context),
) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	providerUtils.SetStreamIdleTimeoutIfEmpty(ctx, streamIdleTimeoutInSeconds)
	// Create HTTP request for streaming
	req := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()
	resp.StreamBody = true
	defer fasthttp.ReleaseRequest(req)

	// Prepare OpenAI headers
	headers := map[string]string{
		"Content-Type":  "application/json",
		"Accept":        "text/event-stream",
		"Cache-Control": "no-cache",
	}

	if authHeader != nil {
		maps.Copy(headers, authHeader)
	}

	req.Header.SetMethod(http.MethodPost)
	req.SetRequestURI(url)
	req.Header.SetContentType("application/json")

	providerUtils.SetExtraHeaders(ctx, req, extraHeaders, nil)

	// Set any extra headers from network config
	// Set headers
	for key, value := range headers {
		req.Header.Set(key, value)
	}

	// Use centralized converter
	jsonBody, bifrostErr := providerUtils.CheckContextAndGetRequestBody(
		ctx,
		request,
		func() (*OpenAISpeechRequest, error) {
			reqBody := ToOpenAISpeechRequest(request)
			if reqBody != nil {
				reqBody.StreamFormat = schemas.Ptr("sse")
				if postRequestConverter != nil {
					reqBody = postRequestConverter(reqBody)
				}
			}
			return reqBody, nil
		})
	if bifrostErr != nil {
		return nil, bifrostErr
	}

	setStreamingRequestBody(ctx, req, jsonBody, providerName)

	// Use streaming-aware client when large payload optimization is active — ensures
	// MaxResponseBodySize > 0 so ErrBodyTooLarge triggers StreamBody for Content-Length responses.
	// When PrepareResponseStreaming returns a one-shot per-request client clone, close the
	// socket at EOS instead of returning an idle connection to a pool nothing reuses.
	activeClient := providerUtils.PrepareResponseStreaming(ctx, client, resp)
	if activeClient != client {
		req.SetConnectionClose()
	}

	startTime := time.Now()
	// Make the request
	err := providerUtils.DoStreamingRequest(ctx, activeClient, req, resp)
	latency := time.Since(startTime)
	if err != nil {
		defer providerUtils.ReleaseStreamingResponse(ctx, resp)
		if errors.Is(err, context.Canceled) {
			return nil, providerUtils.EnrichError(ctx, &schemas.BifrostError{
				IsBifrostError: false,
				Error: &schemas.ErrorField{
					Type:    schemas.Ptr(schemas.RequestCancelled),
					Message: schemas.ErrRequestCancelled,
					Error:   err,
				},
			}, jsonBody, nil, sendBackRawRequest, sendBackRawResponse, latency)
		}
		if errors.Is(err, fasthttp.ErrTimeout) || errors.Is(err, context.DeadlineExceeded) {
			return nil, providerUtils.EnrichError(ctx, providerUtils.NewBifrostTimeoutError(schemas.ErrProviderRequestTimedOut, err), jsonBody, nil, sendBackRawRequest, sendBackRawResponse, latency)
		}
		// The request failed before the first response byte (connection refused, server
		// closed an idle/pooled connection, broken pipe, DNS failure, etc.). Mirror the
		// non-streaming path (makeRequestWithDoFunc) and surface this as a retriable upstream
		// connection error (502, IsBifrostError=false) rather than NewBifrostOperationError
		// (500, IsBifrostError=true). The latter caused the retry loop in executeRequestWithRetries
		// to break early on IsBifrostError, so max_retries never applied to streaming connection
		// failures - see https://github.com/maximhq/bifrost/issues/4496.
		return nil, providerUtils.EnrichError(ctx, providerUtils.NewBifrostUpstreamConnectionError(schemas.ErrProviderDoRequest, err), jsonBody, nil, sendBackRawRequest, sendBackRawResponse, latency)
	}

	// Store provider response headers in context before status check so error responses also forward them
	ctx.SetValue(schemas.BifrostContextKeyProviderResponseHeaders, providerUtils.ExtractProviderResponseHeaders(resp))

	// Check for HTTP errors
	if resp.StatusCode() != fasthttp.StatusOK {
		defer providerUtils.ReleaseStreamingResponse(ctx, resp)
		if readErr := providerUtils.MaterializeStreamErrorBody(ctx, resp); readErr != nil {
			return nil, providerUtils.EnrichError(ctx, readErr, jsonBody, nil, sendBackRawRequest, sendBackRawResponse, latency)
		}
		return nil, providerUtils.EnrichError(ctx, ParseOpenAIError(resp), jsonBody, nil, sendBackRawRequest, sendBackRawResponse, latency)
	}

	// Large payload streaming passthrough — pipe raw upstream SSE to client
	if providerUtils.SetupStreamingPassthrough(ctx, resp) {
		responseChan := make(chan *schemas.BifrostStreamChunk)
		providerUtils.CloseStream(ctx, responseChan)
		return responseChan, nil
	}

	// Create response channel
	responseChan := make(chan *schemas.BifrostStreamChunk, schemas.DefaultStreamBufferSize)

	// Start streaming in a goroutine
	go func() {
		defer providerUtils.EnsureStreamFinalizerCalled(ctx, postHookSpanFinalizer)
		defer func() {
			if ctx.Err() == context.Canceled {
				providerUtils.HandleStreamCancellation(ctx, postHookRunner, responseChan, logger, postHookSpanFinalizer, jsonBody)
			} else if ctx.Err() == context.DeadlineExceeded {
				providerUtils.HandleStreamTimeout(ctx, postHookRunner, responseChan, logger, postHookSpanFinalizer, jsonBody)
			}
			providerUtils.CloseStream(ctx, responseChan)
		}()
		defer providerUtils.RecoverStreamPanic(ctx, postHookRunner, responseChan, logger, postHookSpanFinalizer)
		defer providerUtils.ReleaseStreamingResponse(ctx, resp)
		// Decompress gzip-encoded streams transparently (no-op for non-gzip)
		reader, releaseGzip := providerUtils.DecompressStreamBody(resp)
		defer releaseGzip()

		// Wrap reader with idle timeout to detect stalled streams.
		reader, stopIdleTimeout := providerUtils.NewIdleTimeoutReader(reader, resp.BodyStream(), providerUtils.GetStreamIdleTimeout(ctx), ctx)
		defer stopIdleTimeout()

		// Setup cancellation handler to close the raw network stream on ctx cancellation,
		// which immediately unblocks any in-progress read (including reads blocked inside a gzip decompression layer).
		stopCancellation := providerUtils.SetupStreamCancellation(ctx, resp.BodyStream(), logger)
		defer stopCancellation()

		// Skip scanner for non-SSE responses — avoids bufio.Scanner buffer bloat
		// on non-line-delimited data (e.g. provider returned JSON instead of SSE).
		reader, nonSSE := providerUtils.DrainNonSSEStreamReader(resp, reader)
		if nonSSE != nil {
			ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
			providerUtils.ProcessAndSendNonSSEStreamError(ctx, postHookRunner, nonSSE, responseChan, logger, postHookSpanFinalizer)
			return
		}

		sseReader := providerUtils.GetSSEDataReader(ctx, reader)
		chunkIndex := -1

		lastChunkTime := startTime

		for {
			// If context was cancelled/timed out, let defer handle it
			if ctx.Err() != nil {
				return
			}

			data, readErr := sseReader.ReadDataLine()
			if readErr != nil {
				if ctx.Err() != nil {
					return
				}
				if readErr != io.EOF {
					ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
					logger.Warn("Error reading stream: %v", readErr)
					providerUtils.ProcessAndSendError(ctx, postHookRunner, readErr, responseChan, logger, postHookSpanFinalizer)
				}
				break
			}
			jsonData := string(data)

			// Quick check for error field (allocation-free using sonic.GetFromString)
			if errorNode, _ := sonic.GetFromString(jsonData, "error"); errorNode.Exists() {
				// Only unmarshal when we know there's an error
				var bifrostErr schemas.BifrostError
				if err := sonic.UnmarshalString(jsonData, &bifrostErr); err == nil {
					if bifrostErr.Error != nil && bifrostErr.Error.Message != "" {
						applyStreamErrorStatus(&bifrostErr)
						ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
						providerUtils.ProcessAndSendBifrostError(ctx, postHookRunner, providerUtils.EnrichError(ctx, &bifrostErr, jsonBody, nil, sendBackRawRequest, sendBackRawResponse, latency), responseChan, logger, postHookSpanFinalizer)
						return
					}
				}
			}

			// Parse into bifrost response. Timed as the "response-parse" stream phase.
			var response schemas.BifrostSpeechStreamResponse
			parseStart := time.Now()
			umErr := sonic.UnmarshalString(jsonData, &response)
			schemas.AddStreamParse(ctx, time.Since(parseStart))
			if umErr != nil {
				logger.Warn("Failed to parse stream response: %v", umErr)
				continue
			}

			if postResponseConverter != nil {
				// Per-event mapping -> "convertor" (Convertor) stream phase.
				convStart := time.Now()
				converted := postResponseConverter(&response)
				schemas.AddStreamConvert(ctx, time.Since(convStart))
				if converted != nil {
					response = *converted
				} else {
					logger.Warn("postResponseConverter returned nil; leaving chunk unmodified")
				}
			}

			chunkIndex++

			response.ExtraFields = schemas.BifrostResponseExtraFields{
				ChunkIndex: chunkIndex,
				Latency:    time.Since(lastChunkTime).Milliseconds(),
			}
			lastChunkTime = time.Now()

			if sendBackRawResponse {
				response.ExtraFields.RawResponse = jsonData
			}

			if response.Usage != nil {
				response.ExtraFields.Latency = time.Since(startTime).Milliseconds()
				if sendBackRawRequest {
					providerUtils.ParseAndSetRawRequest(&response.ExtraFields, jsonBody)
				}
				response.BackfillParams(request)
				ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
				providerUtils.ProcessAndSendResponse(ctx, postHookRunner, providerUtils.GetBifrostResponseForStreamResponse(nil, nil, nil, &response, nil, nil), responseChan, postHookSpanFinalizer)
				return
			}

			providerUtils.ProcessAndSendResponse(ctx, postHookRunner, providerUtils.GetBifrostResponseForStreamResponse(nil, nil, nil, &response, nil, nil), responseChan, postHookSpanFinalizer)
		}

		// The loop returns on speech.audio.done (the usage-bearing terminal event),
		// so falling out means the body ended early — a plain io.EOF that cannot be
		// told from a healthy close. Without this the caller receives a silently
		// truncated audio clip. Stay quiet when a read error was already reported
		// (it sets the indicator) or when the provider at least sent [DONE].
		if ended, _ := ctx.Value(schemas.BifrostContextKeyStreamEndIndicator).(bool); !ended && !providerUtils.SSEStreamEndedOnMarker(sseReader) {
			providerUtils.SendStreamTruncatedError(ctx, postHookRunner, responseChan, logger, postHookSpanFinalizer, jsonBody)
		}
	}()

	return responseChan, nil
}

// Transcription handles non-streaming transcription requests.
// It creates a multipart form, adds fields, makes the API call, and returns the response.
// Returns the response and any error that occurred.
func (provider *OpenAIProvider) Transcription(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostTranscriptionRequest) (*schemas.BifrostTranscriptionResponse, *schemas.BifrostError) {
	if err := providerUtils.CheckOperationAllowed(schemas.OpenAI, provider.customProviderConfig, schemas.TranscriptionRequest); err != nil {
		return nil, err
	}
	key, keyErr := provider.resolveKey(ctx, key)
	if keyErr != nil {
		return nil, keyErr
	}

	return HandleOpenAITranscriptionRequest(
		ctx,
		provider.client,
		provider.buildRequestURL(ctx, "/v1/audio/transcriptions", schemas.TranscriptionRequest),
		request,
		key,
		provider.networkConfig.ExtraHeaders,
		nil,
		provider.GetProviderKey(),
		providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse),
		nil,
		provider.logger,
	)
}

// openAIDiarizedTranscriptionResponse mirrors OpenAI's response_format=diarized_json
// wire shape (e.g. gpt-4o-transcribe-diarize), which uses a distinct segment
// shape (string id, speaker, type) that doesn't fit TranscriptionSegment, so
// it's decoded separately instead of directly into BifrostTranscriptionResponse.
// Duration/Task are pointers because OpenAI's actual responses omit them
// entirely (despite the openai-python SDK's TranscriptionDiarized model
// listing both as required), and a zero-value default would fabricate data
// that never existed upstream.
type openAIDiarizedTranscriptionResponse struct {
	Duration *float64                               `json:"duration,omitempty"`
	Segments []schemas.TranscriptionDiarizedSegment `json:"segments"`
	Task     *string                                `json:"task,omitempty"`
	Text     string                                 `json:"text"`
	Usage    *schemas.TranscriptionUsage            `json:"usage,omitempty"`
}

func HandleOpenAITranscriptionRequest(
	ctx *schemas.BifrostContext,
	client *fasthttp.Client,
	url string,
	request *schemas.BifrostTranscriptionRequest,
	key schemas.Key,
	extraHeaders map[string]schemas.SecretVar,
	authHeaders map[string]string,
	providerName schemas.ModelProvider,
	sendBackRawResponse bool,
	customResponseHandler responseHandler[schemas.BifrostTranscriptionResponse],
	logger schemas.Logger,
) (*schemas.BifrostTranscriptionResponse, *schemas.BifrostError) {
	// Prefer provider-supplied auth headers (e.g. Azure service principal / api-key); else Bearer from key.
	if len(authHeaders) == 0 {
		authHeaders = BearerAuthHeader(key)
	}
	// Large payload passthrough: stream multipart body directly without parsing
	if lpResult, lpErr, handled := handleOpenAILargePayloadPassthrough(ctx, client, url, authHeaders, extraHeaders, providerName, logger); handled {
		if lpErr != nil {
			return nil, lpErr
		}
		// Unmarshal the upstream response body to preserve transcription text and fields
		if len(lpResult.ResponseBody) > 0 {
			response := &schemas.BifrostTranscriptionResponse{}
			if request.Params != nil && schemas.IsDiarizedTranscriptionFormat(request.Params.ResponseFormat) {
				var diarized openAIDiarizedTranscriptionResponse
				if err := sonic.Unmarshal(lpResult.ResponseBody, &diarized); err != nil {
					return nil, providerUtils.NewBifrostOperationError(schemas.ErrProviderResponseUnmarshal, err)
				}
				response.Duration = diarized.Duration
				response.Task = diarized.Task
				response.Text = diarized.Text
				response.DiarizedSegments = diarized.Segments
				response.Usage = diarized.Usage
			} else if err := sonic.Unmarshal(lpResult.ResponseBody, response); err != nil {
				return nil, providerUtils.NewBifrostOperationError(schemas.ErrProviderResponseUnmarshal, err)
			}
			response.ExtraFields = schemas.BifrostResponseExtraFields{Latency: lpResult.Latency}
			return response, nil
		}
		return &schemas.BifrostTranscriptionResponse{
			ExtraFields: schemas.BifrostResponseExtraFields{Latency: lpResult.Latency},
		}, nil
	}

	// Create request
	req := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseRequest(req)
	// resp lifecycle: managed by finalizeOpenAIResponse or released on error paths
	respOwned := true
	defer func() {
		if respOwned {
			fasthttp.ReleaseResponse(resp)
		}
	}()
	activeClient := providerUtils.PrepareResponseStreaming(ctx, client, resp)

	// Set any extra headers from network config
	providerUtils.SetExtraHeaders(ctx, req, extraHeaders, nil)

	req.SetRequestURI(url)
	req.Header.SetMethod(http.MethodPost)
	for k, v := range authHeaders {
		req.Header.Set(k, v)
	}

	// Use centralized converter
	// Time the request conversion as the convertor phase.
	ct, ch := providerUtils.StartPhaseSpan(ctx, "convertor")
	reqBody := ToOpenAITranscriptionRequest(request)
	if ct != nil {
		if reqBody == nil {
			ct.EndSpan(ch, schemas.SpanStatusError, "transcription input is not provided")
		} else {
			ct.EndSpan(ch, schemas.SpanStatusOk, "")
		}
	}
	if reqBody == nil {
		return nil, providerUtils.NewBifrostOperationError("transcription input is not provided", nil)
	}

	// Create multipart form
	// Time the multipart encode as the request-marshal phase.
	mt, mh := providerUtils.StartPhaseSpan(ctx, "request-marshal")
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	if err := ParseTranscriptionFormDataBodyFromRequest(writer, reqBody, providerName); err != nil {
		if mt != nil {
			mt.EndSpan(mh, schemas.SpanStatusError, "multipart encode failed")
		}
		return nil, err
	}
	if mt != nil {
		mt.EndSpan(mh, schemas.SpanStatusOk, "")
	}

	req.Header.SetContentType(writer.FormDataContentType()) // This sets multipart/form-data with boundary
	timedSetBody(ctx, req, body.Bytes())

	// Make request
	latency, bifrostErr, wait := providerUtils.MakeRequestWithContext(ctx, activeClient, req, resp)
	defer wait()
	if bifrostErr != nil {
		return nil, providerUtils.SetErrorLatency(bifrostErr, latency)
	}
	// Extract provider response headers early so they're available on error paths too
	providerResponseHeaders := timedExtractResponseHeaders(ctx, resp)
	ctx.SetValue(schemas.BifrostContextKeyProviderResponseHeaders, providerResponseHeaders)

	// Handle error response
	if resp.StatusCode() != fasthttp.StatusOK {
		if readErr := providerUtils.MaterializeStreamErrorBody(ctx, resp); readErr != nil {
			return nil, providerUtils.SetErrorLatency(readErr, latency)
		}
		logger.Debug("error from %s provider: status %d", providerName, resp.StatusCode())
		return nil, providerUtils.SetErrorLatency(ParseOpenAIError(resp), latency)
	}

	responseBody, lpResult, finalErr := finalizeOpenAIResponse(ctx, resp, latency, providerName, logger)
	respOwned = false // ownership transferred
	if finalErr != nil {
		return nil, providerUtils.SetErrorLatency(finalErr, latency)
	}
	if lpResult != nil {
		return &schemas.BifrostTranscriptionResponse{
			ExtraFields: schemas.BifrostResponseExtraFields{Latency: lpResult.Latency},
		}, nil
	}

	// An empty body is only a failure when there is JSON to decode. For the
	// plain-text formats (text, srt, vtt) it is the transcript of audio with no
	// speech (silence, noise, music), which OpenAI answers with 200 and "" or "\n".
	isPlainText := request.Params != nil && schemas.IsPlainTextTranscriptionFormat(request.Params.ResponseFormat)
	if !isPlainText && len(bytes.TrimSpace(responseBody)) == 0 {
		return nil, providerUtils.SetErrorLatency(&schemas.BifrostError{
			IsBifrostError: true,
			Error: &schemas.ErrorField{
				Message: schemas.ErrProviderResponseEmpty,
			},
		}, latency)
	}

	copiedResponseBody := append([]byte(nil), responseBody...)

	// Parse OpenAI's transcription response directly into BifrostTranscribe
	response := &schemas.BifrostTranscriptionResponse{}
	var rawResponse interface{}
	if isPlainText {
		response.Text = string(copiedResponseBody)
		if sendBackRawResponse {
			rawResponse = string(copiedResponseBody)
		}
	} else if request.Params != nil && schemas.IsDiarizedTranscriptionFormat(request.Params.ResponseFormat) {
		var diarized openAIDiarizedTranscriptionResponse
		// Time the decode as the response-parse phase.
		pt, ph := providerUtils.StartResponseParseSpan(ctx)
		umErr := sonic.Unmarshal(copiedResponseBody, &diarized)
		if pt != nil {
			if umErr != nil {
				pt.EndSpan(ph, schemas.SpanStatusError, "response parse failed")
			} else {
				pt.EndSpan(ph, schemas.SpanStatusOk, "")
			}
		}
		if umErr != nil {
			if providerUtils.IsHTMLResponse(resp, copiedResponseBody) {
				return nil, providerUtils.SetErrorLatency(&schemas.BifrostError{
					IsBifrostError: false,
					Error: &schemas.ErrorField{
						Message: schemas.ErrProviderResponseHTML,
						Error:   errors.New(string(copiedResponseBody)),
					},
				}, latency)
			}
			return nil, providerUtils.SetErrorLatency(providerUtils.NewBifrostOperationError(schemas.ErrProviderResponseUnmarshal, umErr), latency)
		}

		// Duration/Task are decoded as pointers so an upstream response that
		// omits them (as OpenAI's diarized_json actually does today, despite
		// the SDK's TranscriptionDiarized model listing both as required)
		// stays omitted here too, instead of fabricating "duration":0 /
		// "task":"" that never existed in the real response.
		response.Duration = diarized.Duration
		response.Task = diarized.Task
		response.Text = diarized.Text
		response.DiarizedSegments = diarized.Segments
		response.Usage = diarized.Usage

		if sendBackRawResponse {
			if err := sonic.Unmarshal(copiedResponseBody, &rawResponse); err != nil {
				return nil, providerUtils.SetErrorLatency(providerUtils.NewBifrostOperationError(schemas.ErrProviderRawResponseUnmarshal, err), latency)
			}
		}
	} else if customResponseHandler != nil {
		_, rawResponse, bifrostErr = customResponseHandler(copiedResponseBody, response, nil, false, sendBackRawResponse)
	} else {
		// Time the decode as the response-parse phase.
		pt, ph := providerUtils.StartResponseParseSpan(ctx)
		umErr := sonic.Unmarshal(copiedResponseBody, response)
		if pt != nil {
			if umErr != nil {
				pt.EndSpan(ph, schemas.SpanStatusError, "response parse failed")
			} else {
				pt.EndSpan(ph, schemas.SpanStatusOk, "")
			}
		}
		if umErr != nil {
			// Check if it's an HTML response
			if providerUtils.IsHTMLResponse(resp, copiedResponseBody) {
				return nil, providerUtils.SetErrorLatency(&schemas.BifrostError{
					IsBifrostError: false,
					Error: &schemas.ErrorField{
						Message: schemas.ErrProviderResponseHTML,
						Error:   errors.New(string(copiedResponseBody)),
					},
				}, latency)
			}
			return nil, providerUtils.SetErrorLatency(providerUtils.NewBifrostOperationError(schemas.ErrProviderResponseUnmarshal, umErr), latency)
		}

		// TODO: add HandleProviderResponse here

		// Parse raw response for RawResponse field
		if sendBackRawResponse {
			if err := sonic.Unmarshal(copiedResponseBody, &rawResponse); err != nil {
				return nil, providerUtils.SetErrorLatency(providerUtils.NewBifrostOperationError(schemas.ErrProviderRawResponseUnmarshal, err), latency)
			}
		}
	}

	if bifrostErr != nil {
		return nil, providerUtils.SetErrorLatency(bifrostErr, latency)
	}

	response.ExtraFields = schemas.BifrostResponseExtraFields{
		Latency:                 latency.Milliseconds(),
		ProviderResponseHeaders: providerResponseHeaders,
	}

	if sendBackRawResponse {
		response.ExtraFields.RawResponse = rawResponse
	}

	return response, nil
}

// TranscriptionStream performs a streaming transcription request to the OpenAI API.
func (provider *OpenAIProvider) TranscriptionStream(ctx *schemas.BifrostContext, postHookRunner schemas.PostHookRunner, postHookSpanFinalizer func(context.Context), key schemas.Key, request *schemas.BifrostTranscriptionRequest) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	if err := providerUtils.CheckOperationAllowed(schemas.OpenAI, provider.customProviderConfig, schemas.TranscriptionStreamRequest); err != nil {
		return nil, err
	}
	key, keyErr := provider.resolveKey(ctx, key)
	if keyErr != nil {
		return nil, keyErr
	}

	return HandleOpenAITranscriptionStreamRequest(
		ctx,
		provider.streamingClient,
		provider.buildRequestURL(ctx, "/v1/audio/transcriptions", schemas.TranscriptionStreamRequest),
		request,
		BearerAuthHeader(key),
		provider.networkConfig.ExtraHeaders,
		provider.networkConfig.StreamIdleTimeoutInSeconds,
		providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse),
		false,
		provider.GetProviderKey(),
		postHookRunner,
		nil,
		nil,
		nil,
		provider.logger,
		postHookSpanFinalizer,
	)
}

// HandleOpenAITranscriptionStreamRequest handles transcription stream requests for OpenAI-compatible APIs.
// This shared function reduces code duplication between providers that use the same transcription stream request format.
func HandleOpenAITranscriptionStreamRequest(
	ctx *schemas.BifrostContext,
	client *fasthttp.Client,
	url string,
	request *schemas.BifrostTranscriptionRequest,
	authHeader map[string]string,
	extraHeaders map[string]schemas.SecretVar,
	streamIdleTimeoutInSeconds int,
	sendBackRawResponse bool,
	accumulateText bool,
	providerName schemas.ModelProvider,
	postHookRunner schemas.PostHookRunner,
	customResponseHandler responseHandler[schemas.BifrostTranscriptionStreamResponse],
	postRequestConverter func(*OpenAITranscriptionRequest) *OpenAITranscriptionRequest,
	postResponseConverter func(*schemas.BifrostTranscriptionStreamResponse) *schemas.BifrostTranscriptionStreamResponse,
	logger schemas.Logger,
	postHookSpanFinalizer func(context.Context),
) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	providerUtils.SetStreamIdleTimeoutIfEmpty(ctx, streamIdleTimeoutInSeconds)
	// Use centralized converter
	// Time the request conversion as the convertor phase.
	ct, ch := providerUtils.StartPhaseSpan(ctx, "convertor")
	reqBody := ToOpenAITranscriptionRequest(request)
	if ct != nil {
		if reqBody == nil {
			ct.EndSpan(ch, schemas.SpanStatusError, "transcription input is not provided")
		} else {
			ct.EndSpan(ch, schemas.SpanStatusOk, "")
		}
	}
	if reqBody == nil {
		return nil, providerUtils.NewBifrostOperationError("transcription input is not provided", nil)
	}
	reqBody.Stream = schemas.Ptr(true)
	if postRequestConverter != nil {
		reqBody = postRequestConverter(reqBody)
	}

	// Create multipart form
	// Time the multipart encode as the request-marshal phase.
	mt, mh := providerUtils.StartPhaseSpan(ctx, "request-marshal")
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)

	if bifrostErr := ParseTranscriptionFormDataBodyFromRequest(writer, reqBody, providerName); bifrostErr != nil {
		if mt != nil {
			mt.EndSpan(mh, schemas.SpanStatusError, "multipart encode failed")
		}
		return nil, bifrostErr
	}
	if mt != nil {
		mt.EndSpan(mh, schemas.SpanStatusOk, "")
	}

	// Prepare OpenAI headers
	headers := map[string]string{
		"Content-Type":  writer.FormDataContentType(),
		"Accept":        "text/event-stream",
		"Cache-Control": "no-cache",
	}

	if authHeader != nil {
		maps.Copy(headers, authHeader)
	}

	// Create HTTP request for streaming
	req := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()
	resp.StreamBody = true
	defer fasthttp.ReleaseRequest(req)

	// Set any extra headers from network config
	providerUtils.SetExtraHeaders(ctx, req, extraHeaders, nil)

	req.Header.SetMethod(http.MethodPost)
	req.SetRequestURI(url)
	req.Header.SetContentType("application/json")

	// Set headers
	for key, value := range headers {
		req.Header.Set(key, value)
	}

	req.SetBody(body.Bytes())

	startTime := time.Now()
	// Make the request
	err := providerUtils.DoStreamingRequest(ctx, client, req, resp)
	latency := time.Since(startTime)
	if err != nil {
		defer providerUtils.ReleaseStreamingResponse(ctx, resp)
		if errors.Is(err, context.Canceled) {
			return nil, providerUtils.SetErrorLatency(&schemas.BifrostError{
				IsBifrostError: false,
				Error: &schemas.ErrorField{
					Type:    schemas.Ptr(schemas.RequestCancelled),
					Message: schemas.ErrRequestCancelled,
					Error:   err,
				},
			}, latency)
		}
		if errors.Is(err, fasthttp.ErrTimeout) || errors.Is(err, context.DeadlineExceeded) {
			return nil, providerUtils.SetErrorLatency(providerUtils.NewBifrostTimeoutError(schemas.ErrProviderRequestTimedOut, err), latency)
		}
		return nil, providerUtils.SetErrorLatency(providerUtils.NewBifrostOperationError(schemas.ErrProviderDoRequest, err), latency)
	}

	// Store provider response headers in context before status check so error responses also forward them
	ctx.SetValue(schemas.BifrostContextKeyProviderResponseHeaders, providerUtils.ExtractProviderResponseHeaders(resp))

	// Check for HTTP errors
	if resp.StatusCode() != fasthttp.StatusOK {
		defer providerUtils.ReleaseStreamingResponse(ctx, resp)
		if readErr := providerUtils.MaterializeStreamErrorBody(ctx, resp); readErr != nil {
			return nil, providerUtils.SetErrorLatency(readErr, latency)
		}
		return nil, providerUtils.SetErrorLatency(ParseOpenAIError(resp), latency)
	}

	// Large payload streaming passthrough — pipe raw upstream SSE to client
	if providerUtils.SetupStreamingPassthrough(ctx, resp) {
		responseChan := make(chan *schemas.BifrostStreamChunk)
		providerUtils.CloseStream(ctx, responseChan)
		return responseChan, nil
	}

	// Create response channel
	responseChan := make(chan *schemas.BifrostStreamChunk, schemas.DefaultStreamBufferSize)

	// Start streaming in a goroutine
	go func() {
		defer providerUtils.EnsureStreamFinalizerCalled(ctx, postHookSpanFinalizer)
		defer func() {
			if ctx.Err() == context.Canceled {
				providerUtils.HandleStreamCancellation(ctx, postHookRunner, responseChan, logger, postHookSpanFinalizer, nil)
			} else if ctx.Err() == context.DeadlineExceeded {
				providerUtils.HandleStreamTimeout(ctx, postHookRunner, responseChan, logger, postHookSpanFinalizer, nil)
			}
			providerUtils.CloseStream(ctx, responseChan)
		}()
		defer providerUtils.RecoverStreamPanic(ctx, postHookRunner, responseChan, logger, postHookSpanFinalizer)
		defer providerUtils.ReleaseStreamingResponse(ctx, resp)
		// Decompress gzip-encoded streams transparently (no-op for non-gzip)
		reader, releaseGzip := providerUtils.DecompressStreamBody(resp)
		defer releaseGzip()

		// Wrap reader with idle timeout to detect stalled streams.
		reader, stopIdleTimeout := providerUtils.NewIdleTimeoutReader(reader, resp.BodyStream(), providerUtils.GetStreamIdleTimeout(ctx), ctx)
		defer stopIdleTimeout()

		// Setup cancellation handler to close the raw network stream on ctx cancellation,
		// which immediately unblocks any in-progress read (including reads blocked inside a gzip decompression layer).
		stopCancellation := providerUtils.SetupStreamCancellation(ctx, resp.BodyStream(), logger)
		defer stopCancellation()

		// Skip scanner for non-SSE responses — avoids bufio.Scanner buffer bloat
		// on non-line-delimited data (e.g. provider returned JSON instead of SSE).
		reader, nonSSE := providerUtils.DrainNonSSEStreamReader(resp, reader)
		if nonSSE != nil {
			ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
			providerUtils.ProcessAndSendNonSSEStreamError(ctx, postHookRunner, nonSSE, responseChan, logger, postHookSpanFinalizer)
			return
		}

		sseReader := providerUtils.GetSSEDataReader(ctx, reader)
		chunkIndex := -1

		lastChunkTime := startTime
		var fullTranscriptionText string

		for {
			// If context was cancelled/timed out, let defer handle it
			if ctx.Err() != nil {
				return
			}

			data, readErr := sseReader.ReadDataLine()
			if readErr != nil {
				if ctx.Err() != nil {
					return
				}
				if readErr != io.EOF {
					ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
					logger.Warn("Error reading stream: %v", readErr)
					providerUtils.ProcessAndSendError(ctx, postHookRunner, readErr, responseChan, logger, postHookSpanFinalizer)
				}
				break
			}
			jsonData := string(data)
			// TODo fix this
			response := &schemas.BifrostTranscriptionStreamResponse{}
			var bifrostErr *schemas.BifrostError
			if customResponseHandler != nil {
				// Custom handler decodes the raw event itself -> time as "response-parse" stream phase.
				parseStart := time.Now()
				_, _, bifrostErr = customResponseHandler([]byte(jsonData), response, nil, false, false)
				schemas.AddStreamParse(ctx, time.Since(parseStart))
				if bifrostErr != nil {
					if providerUtils.ShouldCaptureRawResponseOnError(ctx, sendBackRawResponse) {
						bifrostErr.ExtraFields.RawResponse = jsonData
					}
					ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
					providerUtils.ProcessAndSendBifrostError(ctx, postHookRunner, providerUtils.EnrichError(ctx, bifrostErr, body.Bytes(), []byte(jsonData), false, sendBackRawResponse, latency), responseChan, logger, postHookSpanFinalizer)
					return
				}
			} else {
				// Quick check for error field (allocation-free using sonic.GetFromString)
				if errorNode, _ := sonic.GetFromString(jsonData, "error"); errorNode.Exists() {
					// Only unmarshal when we know there's an error
					var bifrostErrVal schemas.BifrostError
					if err := sonic.UnmarshalString(jsonData, &bifrostErrVal); err == nil {
						if bifrostErrVal.Error != nil && bifrostErrVal.Error.Message != "" {
							applyStreamErrorStatus(&bifrostErrVal)
							ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
							respBody := append([]byte(nil), resp.Body()...)
							providerUtils.ProcessAndSendBifrostError(ctx, postHookRunner, providerUtils.EnrichError(ctx, &bifrostErrVal, body.Bytes(), respBody, false, sendBackRawResponse, latency), responseChan, logger, postHookSpanFinalizer)
							return
						}
					}
				}

				// Parse into bifrost response. Timed as the "response-parse" stream phase.
				parseStart := time.Now()
				umErr := sonic.UnmarshalString(jsonData, response)
				schemas.AddStreamParse(ctx, time.Since(parseStart))
				if umErr != nil {
					logger.Warn("Failed to parse stream response: %v", umErr)
					continue

				}
			}

			if postResponseConverter != nil {
				// Per-event mapping -> "convertor" (Convertor) stream phase.
				convStart := time.Now()
				converted := postResponseConverter(response)
				schemas.AddStreamConvert(ctx, time.Since(convStart))
				if converted != nil {
					response = converted
				} else {
					logger.Warn("postResponseConverter returned nil; leaving chunk unmodified")
				}
			}

			chunkIndex++

			response.ExtraFields = schemas.BifrostResponseExtraFields{
				ChunkIndex: chunkIndex,
				Latency:    time.Since(lastChunkTime).Milliseconds(),
			}
			lastChunkTime = time.Now()

			if sendBackRawResponse {
				response.ExtraFields.RawResponse = jsonData
			}

			if response.Usage != nil || response.Type == schemas.TranscriptionStreamResponseTypeDone {
				response.ExtraFields.Latency = time.Since(startTime).Milliseconds()
				ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)

				if accumulateText {
					response.Text = fullTranscriptionText
				}

				providerUtils.ProcessAndSendResponse(ctx, postHookRunner, providerUtils.GetBifrostResponseForStreamResponse(nil, nil, nil, nil, response, nil), responseChan, postHookSpanFinalizer)
				return
			}

			providerUtils.ProcessAndSendResponse(ctx, postHookRunner, providerUtils.GetBifrostResponseForStreamResponse(nil, nil, nil, nil, response, nil), responseChan, postHookSpanFinalizer)
		}

		// The loop returns on transcript.text.done (or the usage-bearing chunk), so
		// falling out means the body ended early — a plain io.EOF that cannot be told
		// from a healthy close, leaving the caller with a silently truncated
		// transcript. No raw request is attached: this endpoint sends multipart form
		// data, not JSON.
		if ended, _ := ctx.Value(schemas.BifrostContextKeyStreamEndIndicator).(bool); !ended && !providerUtils.SSEStreamEndedOnMarker(sseReader) {
			providerUtils.SendStreamTruncatedError(ctx, postHookRunner, responseChan, logger, postHookSpanFinalizer, nil)
		}
	}()

	return responseChan, nil
}

// ImageGeneration performs an Image Generation request to OpenAI's API.
// It formats the request, sends it to OpenAI, and processes the response.
// Returns a BifrostResponse containing the bifrost response or an error if the request fails.
func (provider *OpenAIProvider) ImageGeneration(ctx *schemas.BifrostContext, key schemas.Key,
	req *schemas.BifrostImageGenerationRequest,
) (*schemas.BifrostImageGenerationResponse, *schemas.BifrostError) {
	if err := providerUtils.CheckOperationAllowed(schemas.OpenAI, provider.customProviderConfig, schemas.ImageGenerationRequest); err != nil {
		return nil, err
	}
	key, keyErr := provider.resolveKey(ctx, key)
	if keyErr != nil {
		return nil, keyErr
	}

	return HandleOpenAIImageGenerationRequest(
		ctx,
		provider.client,
		provider.buildRequestURL(ctx, "/v1/images/generations", schemas.ImageGenerationRequest),
		req,
		key,
		provider.networkConfig.ExtraHeaders,
		nil,
		provider.GetProviderKey(),
		providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest),
		providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse),
		provider.logger,
	)
}

// HandleOpenAIImageGenerationRequest handles image generation requests for OpenAI-compatible APIs.
// This shared function reduces code duplication between providers that use the same image generation request format.
func HandleOpenAIImageGenerationRequest(
	ctx *schemas.BifrostContext,
	client *fasthttp.Client,
	url string,
	request *schemas.BifrostImageGenerationRequest,
	key schemas.Key,
	extraHeaders map[string]schemas.SecretVar,
	authHeaders map[string]string,
	providerName schemas.ModelProvider,
	sendBackRawRequest bool,
	sendBackRawResponse bool,
	logger schemas.Logger,
) (*schemas.BifrostImageGenerationResponse, *schemas.BifrostError) {
	// Create request
	req := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseRequest(req)
	// resp lifecycle: managed by finalizeOpenAIResponse or released on error paths
	respOwned := true
	defer func() {
		if respOwned {
			fasthttp.ReleaseResponse(resp)
		}
	}()
	activeClient := providerUtils.PrepareResponseStreaming(ctx, client, resp)

	// Set any extra headers from network config
	providerUtils.SetExtraHeaders(ctx, req, extraHeaders, nil)

	req.SetRequestURI(url)
	req.Header.SetMethod(http.MethodPost)
	req.Header.SetContentType("application/json")

	// Prefer provider-supplied auth headers (e.g. Azure service principal / api-key); else Bearer from key.
	if len(authHeaders) == 0 {
		authHeaders = BearerAuthHeader(key)
	}
	for k, v := range authHeaders {
		req.Header.Set(k, v)
	}

	// Large payload passthrough: stream body directly without JSON marshaling
	if lpResult, lpErr, handled := handleOpenAILargePayloadPassthrough(ctx, client, url, authHeaders, extraHeaders, providerName, logger); handled {
		if lpErr != nil {
			return nil, lpErr
		}
		if len(lpResult.ResponseBody) > 0 {
			response := &schemas.BifrostImageGenerationResponse{}
			if err := sonic.Unmarshal(lpResult.ResponseBody, response); err != nil {
				return nil, providerUtils.NewBifrostOperationError(schemas.ErrProviderResponseUnmarshal, err)
			}
			response.ExtraFields = schemas.BifrostResponseExtraFields{Latency: lpResult.Latency}
			return response, nil
		}
		return &schemas.BifrostImageGenerationResponse{
			ExtraFields: schemas.BifrostResponseExtraFields{Latency: lpResult.Latency},
		}, nil
	}

	// Use centralized converter
	jsonData, bifrostErr := providerUtils.CheckContextAndGetRequestBody(
		ctx,
		request,
		func() (*OpenAIImageGenerationRequest, error) {
			return ToOpenAIImageGenerationRequest(request), nil
		})
	if bifrostErr != nil {
		return nil, bifrostErr
	}

	timedSetBody(ctx, req, jsonData)

	// Make request
	latency, bifrostErr, wait := providerUtils.MakeRequestWithContext(ctx, activeClient, req, resp)
	defer wait()
	if bifrostErr != nil {
		return nil, providerUtils.EnrichError(ctx, bifrostErr, jsonData, nil, sendBackRawRequest, sendBackRawResponse, latency)
	}
	// Extract provider response headers early so they're available on error paths too
	providerResponseHeaders := timedExtractResponseHeaders(ctx, resp)
	ctx.SetValue(schemas.BifrostContextKeyProviderResponseHeaders, providerResponseHeaders)

	// Handle error response
	if resp.StatusCode() != fasthttp.StatusOK {
		if readErr := providerUtils.MaterializeStreamErrorBody(ctx, resp); readErr != nil {
			return nil, providerUtils.EnrichError(ctx, readErr, jsonData, nil, sendBackRawRequest, sendBackRawResponse, latency)
		}
		logger.Debug(fmt.Sprintf("error from %s provider: status %d", providerName, resp.StatusCode()))
		return nil, providerUtils.EnrichError(ctx, ParseOpenAIError(resp), jsonData, nil, sendBackRawRequest, sendBackRawResponse, latency)
	}

	body, lpResult, finalErr := finalizeOpenAIResponse(ctx, resp, latency, providerName, logger)
	respOwned = false // ownership transferred
	if finalErr != nil {
		return nil, finalErr
	}
	if lpResult != nil {
		return &schemas.BifrostImageGenerationResponse{
			ExtraFields: schemas.BifrostResponseExtraFields{Latency: lpResult.Latency},
		}, nil
	}

	response := &schemas.BifrostImageGenerationResponse{}

	// Use enhanced response handler with pre-allocated response
	rawRequest, rawResponse, bifrostErr := providerUtils.HandleProviderResponseCtx(ctx, body, response, jsonData, sendBackRawRequest, sendBackRawResponse)
	if bifrostErr != nil {
		return nil, bifrostErr
	}

	response.ExtraFields.Latency = latency.Milliseconds()
	response.ExtraFields.ProviderResponseHeaders = providerResponseHeaders

	// Set raw request if enabled
	if sendBackRawRequest {
		response.ExtraFields.RawRequest = rawRequest
	}

	// Set raw response if enabled
	if sendBackRawResponse {
		response.ExtraFields.RawResponse = rawResponse
	}

	return response, nil
}

// ImageGenerationStream handles streaming for image generation.
// It formats the request body, creates HTTP request, and uses shared streaming logic.
// Returns a channel for streaming responses and any error that occurred.
func (provider *OpenAIProvider) ImageGenerationStream(
	ctx *schemas.BifrostContext,
	postHookRunner schemas.PostHookRunner,
	postHookSpanFinalizer func(context.Context),
	key schemas.Key,
	request *schemas.BifrostImageGenerationRequest,
) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	if request == nil {
		return nil, providerUtils.NewBifrostOperationError("invalid request: nil", nil)
	}

	// Check if image generation stream is allowed for this provider
	if err := providerUtils.CheckOperationAllowed(schemas.OpenAI, provider.customProviderConfig, schemas.ImageGenerationStreamRequest); err != nil {
		return nil, err
	}
	key, keyErr := provider.resolveKey(ctx, key)
	if keyErr != nil {
		return nil, keyErr
	}

	// Use shared streaming logic
	return HandleOpenAIImageGenerationStreaming(
		ctx,
		provider.streamingClient,
		provider.buildRequestURL(ctx, "/v1/images/generations", schemas.ImageGenerationStreamRequest),
		request,
		BearerAuthHeader(key),
		provider.networkConfig.ExtraHeaders,
		provider.networkConfig.StreamIdleTimeoutInSeconds,
		providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest),
		providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse),
		provider.GetProviderKey(),
		postHookRunner,
		nil,
		nil,
		nil,
		provider.logger,
		postHookSpanFinalizer,
	)
}

func HandleOpenAIImageGenerationStreaming(
	ctx *schemas.BifrostContext,
	client *fasthttp.Client,
	url string,
	request *schemas.BifrostImageGenerationRequest,
	authHeader map[string]string,
	extraHeaders map[string]schemas.SecretVar,
	streamIdleTimeoutInSeconds int,
	sendBackRawRequest bool,
	sendBackRawResponse bool,
	providerName schemas.ModelProvider,
	postHookRunner schemas.PostHookRunner,
	customRequestConverter func(*schemas.BifrostImageGenerationRequest) (providerUtils.RequestBodyWithExtraParams, error),
	postRequestConverter func(*OpenAIImageGenerationRequest) *OpenAIImageGenerationRequest,
	postResponseConverter func(*schemas.BifrostImageGenerationStreamResponse) *schemas.BifrostImageGenerationStreamResponse,
	logger schemas.Logger,
	postHookSpanFinalizer func(context.Context),
) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	providerUtils.SetStreamIdleTimeoutIfEmpty(ctx, streamIdleTimeoutInSeconds)
	// Set headers
	headers := map[string]string{
		"Content-Type":  "application/json",
		"Accept":        "text/event-stream",
		"Cache-Control": "no-cache",
	}

	if authHeader != nil {
		// Copy auth header to headers
		maps.Copy(headers, authHeader)
	}

	// A custom converter can return any concrete body type, so it goes through the
	// interface variant; the default converter keeps its concrete pointer type.
	var jsonBody []byte
	var bifrostErr *schemas.BifrostError
	if customRequestConverter != nil {
		jsonBody, bifrostErr = providerUtils.CheckContextAndGetRequestBodyFromInterface(
			ctx,
			request,
			func() (providerUtils.RequestBodyWithExtraParams, error) {
				return customRequestConverter(request)
			})
	} else {
		jsonBody, bifrostErr = providerUtils.CheckContextAndGetRequestBody(
			ctx,
			request,
			func() (*OpenAIImageGenerationRequest, error) {
				reqBody := ToOpenAIImageGenerationRequest(request)
				if reqBody != nil {
					reqBody.Stream = schemas.Ptr(true)
					if postRequestConverter != nil {
						reqBody = postRequestConverter(reqBody)
					}
				}
				return reqBody, nil
			})
	}
	if bifrostErr != nil {
		return nil, bifrostErr
	}

	// Create HTTP request for streaming
	req := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()
	resp.StreamBody = true
	defer fasthttp.ReleaseRequest(req)

	// Updating request
	req.Header.SetMethod(http.MethodPost)
	req.SetRequestURI(url)
	req.Header.SetContentType("application/json")

	// Set any extra headers from network config
	providerUtils.SetExtraHeaders(ctx, req, extraHeaders, nil)

	// Set headers
	for key, value := range headers {
		req.Header.Set(key, value)
	}

	setStreamingRequestBody(ctx, req, jsonBody, providerName)

	// Use streaming-aware client when large payload optimization is active — ensures
	// MaxResponseBodySize > 0 so ErrBodyTooLarge triggers StreamBody for Content-Length responses.
	// When PrepareResponseStreaming returns a one-shot per-request client clone, close the
	// socket at EOS instead of returning an idle connection to a pool nothing reuses.
	activeClient := providerUtils.PrepareResponseStreaming(ctx, client, resp)
	if activeClient != client {
		req.SetConnectionClose()
	}

	startTime := time.Now()
	// Make the request
	err := providerUtils.DoStreamingRequest(ctx, activeClient, req, resp)
	latency := time.Since(startTime)
	if err != nil {
		defer providerUtils.ReleaseStreamingResponse(ctx, resp)
		if errors.Is(err, context.Canceled) {
			return nil, providerUtils.SetErrorLatency(&schemas.BifrostError{
				IsBifrostError: false,
				Error: &schemas.ErrorField{
					Type:    schemas.Ptr(schemas.RequestCancelled),
					Message: schemas.ErrRequestCancelled,
					Error:   err,
				},
			}, latency)
		}
		if errors.Is(err, fasthttp.ErrTimeout) || errors.Is(err, context.DeadlineExceeded) {
			return nil, providerUtils.SetErrorLatency(providerUtils.NewBifrostTimeoutError(schemas.ErrProviderRequestTimedOut, err), latency)
		}
		return nil, providerUtils.SetErrorLatency(providerUtils.NewBifrostOperationError(schemas.ErrProviderDoRequest, err), latency)
	}

	// Store provider response headers in context before status check so error responses also forward them
	ctx.SetValue(schemas.BifrostContextKeyProviderResponseHeaders, providerUtils.ExtractProviderResponseHeaders(resp))

	// Check for HTTP errors
	if resp.StatusCode() != fasthttp.StatusOK {
		defer providerUtils.ReleaseStreamingResponse(ctx, resp)
		if readErr := providerUtils.MaterializeStreamErrorBody(ctx, resp); readErr != nil {
			return nil, providerUtils.EnrichError(ctx, readErr, jsonBody, nil, sendBackRawRequest, sendBackRawResponse, latency)
		}
		return nil, providerUtils.EnrichError(ctx, ParseOpenAIError(resp), jsonBody, nil, sendBackRawRequest, sendBackRawResponse, latency)
	}

	// Large payload streaming passthrough — pipe raw upstream SSE to client
	if providerUtils.SetupStreamingPassthrough(ctx, resp) {
		responseChan := make(chan *schemas.BifrostStreamChunk)
		providerUtils.CloseStream(ctx, responseChan)
		return responseChan, nil
	}

	// Create response channel
	responseChan := make(chan *schemas.BifrostStreamChunk, schemas.DefaultStreamBufferSize)

	// Start streaming in a goroutine
	go func() {
		defer providerUtils.EnsureStreamFinalizerCalled(ctx, postHookSpanFinalizer)
		defer func() {
			if ctx.Err() == context.Canceled {
				providerUtils.HandleStreamCancellation(ctx, postHookRunner, responseChan, logger, postHookSpanFinalizer, jsonBody)
			} else if ctx.Err() == context.DeadlineExceeded {
				providerUtils.HandleStreamTimeout(ctx, postHookRunner, responseChan, logger, postHookSpanFinalizer, jsonBody)
			}
			providerUtils.CloseStream(ctx, responseChan)
		}()
		defer providerUtils.RecoverStreamPanic(ctx, postHookRunner, responseChan, logger, postHookSpanFinalizer)
		defer providerUtils.ReleaseStreamingResponse(ctx, resp)
		// Decompress gzip-encoded streams transparently (no-op for non-gzip)
		reader, releaseGzip := providerUtils.DecompressStreamBody(resp)
		defer releaseGzip()

		// Wrap reader with idle timeout to detect stalled streams.
		reader, stopIdleTimeout := providerUtils.NewIdleTimeoutReader(reader, resp.BodyStream(), providerUtils.GetStreamIdleTimeout(ctx), ctx)
		defer stopIdleTimeout()

		// Setup cancellation handler to close the raw network stream on ctx cancellation,
		// which immediately unblocks any in-progress read (including reads blocked inside a gzip decompression layer).
		stopCancellation := providerUtils.SetupStreamCancellation(ctx, resp.BodyStream(), logger)
		defer stopCancellation()

		// Skip scanner for non-SSE responses — avoids bufio.Scanner buffer bloat
		// on non-line-delimited data (e.g. provider returned JSON instead of SSE).
		reader, nonSSE := providerUtils.DrainNonSSEStreamReader(resp, reader)
		if nonSSE != nil {
			ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
			providerUtils.ProcessAndSendNonSSEStreamError(ctx, postHookRunner, nonSSE, responseChan, logger, postHookSpanFinalizer)
			return
		}

		sseReader := providerUtils.GetSSEDataReader(ctx, reader)

		lastChunkTime := startTime
		// Track chunk indices per image - similar to how speech/transcription track chunkIndex
		imageChunkIndices := make(map[int]int) // image index -> chunk index
		// Track images that have started (via partial chunks) but not yet completed
		// This allows us to correctly match completed events to images even if chunks are interleaved
		incompleteImages := make(map[int]bool)
		maxImageIndex := -1 // Track maximum image index for NImages calculation

		for {
			select {
			case <-ctx.Done():
				return
			default:
			}

			data, readErr := sseReader.ReadDataLine()
			if readErr != nil {
				if ctx.Err() != nil {
					return
				}
				if readErr != io.EOF {
					ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
					logger.Warn("Error reading stream: %v", readErr)
					providerUtils.ProcessAndSendError(ctx, postHookRunner, readErr, responseChan, logger, postHookSpanFinalizer)
					// The read error is already reported; returning (rather than
					// breaking) keeps the post-loop truncation check from reporting
					// the same dead stream a second time.
					return
				}
				break
			}
			jsonData := string(data)

			// Quick check for error field (allocation-free using sonic.GetFromString)
			if errorNode, _ := sonic.GetFromString(jsonData, "error"); errorNode.Exists() {
				// Only unmarshal when we know there's an error
				var bifrostErr schemas.BifrostError
				if err := sonic.UnmarshalString(jsonData, &bifrostErr); err == nil {
					if bifrostErr.Error != nil && bifrostErr.Error.Message != "" {
						applyStreamErrorStatus(&bifrostErr)
						ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
						providerUtils.ProcessAndSendBifrostError(ctx, postHookRunner, providerUtils.EnrichError(ctx, &bifrostErr, jsonBody, nil, sendBackRawRequest, sendBackRawResponse, latency), responseChan, logger, postHookSpanFinalizer)
						return
					}
				}
			}

			// Parse minimally to extract usage and check for errors.
			// Timed as the "response-parse" stream phase (per-event JSON decode).
			var response OpenAIImageStreamResponse
			parseStart := time.Now()
			umErr := sonic.UnmarshalString(jsonData, &response)
			schemas.AddStreamParse(ctx, time.Since(parseStart))
			if umErr != nil {
				logger.Warn("Failed to parse stream response: %v", umErr)
				continue
			}

			// Check if response type indicates an error
			if response.Type == "error" {
				bifrostErr := &schemas.BifrostError{
					IsBifrostError: false,
					Error:          &schemas.ErrorField{},
				}
				// Guard access to response.Error fields
				if response.Error != nil {
					bifrostErr.Error.Message = response.Error.Message
					if response.Error.Code != nil {
						bifrostErr.Error.Code = response.Error.Code
					}
					if response.Error.Param != nil {
						bifrostErr.Error.Param = response.Error.Param
					}
					if response.Error.Type != nil {
						bifrostErr.Error.Type = response.Error.Type
					}
				}
				applyStreamErrorStatus(bifrostErr)
				ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
				providerUtils.ProcessAndSendBifrostError(ctx, postHookRunner, bifrostErr, responseChan, logger, postHookSpanFinalizer)
				return
			}

			// Determine if this is the final chunk
			isCompleted := response.Type == schemas.ImageGenerationEventTypeCompleted

			// Determine image index with robust tracking for interleaved chunks
			// Both partial and completed chunks should use PartialImageIndex when available
			var imageIndex int
			if response.PartialImageIndex != nil {
				// Use explicit index from response
				imageIndex = *response.PartialImageIndex
				if isCompleted {
					// Mark this image as completed
					delete(incompleteImages, imageIndex)
				} else {
					// Mark this image as started (incomplete)
					incompleteImages[imageIndex] = true
				}
			} else {
				// Fallback: PartialImageIndex is nil, use tracked state
				if isCompleted {
					// For completed chunks, match to the oldest incomplete image
					// This handles interleaved chunks correctly
					if len(incompleteImages) == 0 {
						// Fallback: if no incomplete images tracked, this shouldn't happen in normal flow
						// but we'll default to 0 to prevent panics
						imageIndex = 0
						logger.Warn("Received completed event but no incomplete images tracked, defaulting to index 0")
					} else {
						// Find the minimum (oldest) incomplete image index
						// Completed events should match the oldest image that was started
						minIndex := -1
						for idx := range incompleteImages {
							if minIndex == -1 || idx < minIndex {
								minIndex = idx
							}
						}
						imageIndex = minIndex
						// Mark this image as completed
						delete(incompleteImages, imageIndex)
						logger.Warn("Completed event missing PartialImageIndex, using oldest incomplete image index %d", imageIndex)
					}
				} else {
					// For partial chunks without PartialImageIndex, allocate a new unique index
					// Use maxImageIndex + 1 to ensure uniqueness
					imageIndex = maxImageIndex + 1
					// Mark this image as started (incomplete)
					incompleteImages[imageIndex] = true
				}
			}

			// Update maximum image index for NImages calculation
			if imageIndex > maxImageIndex {
				maxImageIndex = imageIndex
			}

			// Increment chunk index for this image
			if _, exists := imageChunkIndices[imageIndex]; !exists {
				imageChunkIndices[imageIndex] = 0
			} else {
				imageChunkIndices[imageIndex]++
			}
			chunkIndex := imageChunkIndices[imageIndex]
			// Build chunk with all OpenAI fields.
			// Per-event mapping -> "convertor" (Convertor) stream phase.
			convStart := time.Now()
			chunk := &schemas.BifrostImageGenerationStreamResponse{
				Type:         response.Type,
				Index:        imageIndex, // Which image (0-N)
				ChunkIndex:   chunkIndex, // Chunk order within this image (top-level)
				CreatedAt:    response.CreatedAt,
				Size:         response.Size,
				Quality:      response.Quality,
				Background:   response.Background,
				OutputFormat: response.OutputFormat,
				ExtraFields: schemas.BifrostResponseExtraFields{
					ChunkIndex: chunkIndex, // Chunk order within this image
					Latency:    time.Since(lastChunkTime).Milliseconds(),
				},
			}
			if postResponseConverter != nil {
				if converted := postResponseConverter(chunk); converted != nil {
					chunk = converted
				} else {
					logger.Warn("postResponseConverter returned nil; leaving chunk unmodified")
				}
			}
			schemas.AddStreamConvert(ctx, time.Since(convStart))

			// Only set PartialImageIndex for partial images, not for completed events
			if !isCompleted {
				chunk.PartialImageIndex = response.PartialImageIndex
			}
			// Set SequenceNumber if present
			if response.SequenceNumber != nil {
				chunk.SequenceNumber = *response.SequenceNumber
			}
			lastChunkTime = time.Now()

			// Copy b64_json if present
			if response.B64JSON != nil {
				chunk.B64JSON = *response.B64JSON
			}

			// Set raw response on every chunk if enabled
			if sendBackRawResponse {
				chunk.ExtraFields.RawResponse = jsonData
			}

			if isCompleted {
				if response.Usage != nil && maxImageIndex >= 0 {
					if response.Usage.OutputTokensDetails == nil {
						response.Usage.OutputTokensDetails = &schemas.ImageTokenDetails{}
					}
					if response.Usage.OutputTokensDetails.NImages == 0 {
						response.Usage.OutputTokensDetails.NImages = maxImageIndex + 1
					}
				}
				chunk.Usage = response.Usage
				// For completed chunk, use total latency from start
				chunk.ExtraFields.Latency = time.Since(startTime).Milliseconds()
				chunk.BackfillParams(&schemas.BifrostRequest{
					ImageGenerationRequest: request,
				})
				// Set raw request only on final chunk if enabled
				if sendBackRawRequest {
					providerUtils.ParseAndSetRawRequest(&chunk.ExtraFields, jsonBody)
				}
				ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
			}

			providerUtils.ProcessAndSendResponse(ctx, postHookRunner,
				providerUtils.GetBifrostResponseForStreamResponse(nil, nil, nil, nil, nil, chunk),
				responseChan, postHookSpanFinalizer)

			if isCompleted {
				return
			}
		}

		// The loop returns on image_generation.completed, so falling out means the
		// body ended early — a plain io.EOF that cannot be told from a healthy
		// close. Without this the caller keeps only the partial images and never
		// learns the final one is missing.
		if ended, _ := ctx.Value(schemas.BifrostContextKeyStreamEndIndicator).(bool); !ended && !providerUtils.SSEStreamEndedOnMarker(sseReader) {
			providerUtils.SendStreamTruncatedError(ctx, postHookRunner, responseChan, logger, postHookSpanFinalizer, jsonBody)
		}
	}()

	return responseChan, nil
}

// Rerank performs a rerank request for custom OpenAI-compatible providers.
func (provider *OpenAIProvider) Rerank(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostRerankRequest) (*schemas.BifrostRerankResponse, *schemas.BifrostError) {
	if provider.customProviderConfig == nil {
		return nil, providerUtils.NewUnsupportedOperationError(schemas.RerankRequest, schemas.OpenAI)
	}
	if err := providerUtils.CheckOperationAllowed(schemas.OpenAI, provider.customProviderConfig, schemas.RerankRequest); err != nil {
		return nil, err
	}
	key, keyErr := provider.resolveKey(ctx, key)
	if keyErr != nil {
		return nil, keyErr
	}

	return HandleOpenAIRerankRequest(
		ctx,
		provider.client,
		provider.buildRequestURL(ctx, "/v1/rerank", schemas.RerankRequest),
		request,
		key,
		provider.networkConfig.ExtraHeaders,
		provider.GetProviderKey(),
		providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest),
		providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse),
		provider.logger,
	)
}

// Decision answers a decision request on OpenAI's POST /v1/decisions when the
// model is served there: the datasheet's supports_decisions row decides, and
// with no row a known decisions family (DefaultSupportsDecisions, such as
// gpt-6-luna) does. Any other model is reported as unsupported, so core
// answers the request through emulation on the model's chat API instead.
// A custom provider is gated by its allowed requests alone, as on the Typesafe
// base: the server it points at rejects a model it does not serve.
func (provider *OpenAIProvider) Decision(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostDecisionRequest) (*schemas.BifrostDecisionResponse, *schemas.BifrostError) {
	if err := providerUtils.CheckOperationAllowed(schemas.OpenAI, provider.customProviderConfig, schemas.DecisionRequest); err != nil {
		return nil, err
	}
	if provider.customProviderConfig == nil {
		capModel := schemas.ResolveCanonicalModel(ctx, request.Model)
		if !schemas.ResolveModelCaps(request.Provider, capModel).SupportsDecisions(schemas.DefaultSupportsDecisions(capModel)) {
			return nil, providerUtils.NewUnsupportedOperationError(schemas.DecisionRequest, provider.GetProviderKey())
		}
	}
	key, keyErr := provider.resolveKey(ctx, key)
	if keyErr != nil {
		return nil, keyErr
	}

	return HandleOpenAIDecisionRequest(
		ctx,
		provider.client,
		provider.buildRequestURL(ctx, openAIDecisionsPath, schemas.DecisionRequest),
		request,
		BearerAuthHeader(key),
		provider.networkConfig.ExtraHeaders,
		provider.GetProviderKey(),
		providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest),
		providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse),
		provider.logger,
	)
}

// HandleOpenAIRerankRequest handles rerank requests for custom OpenAI-compatible APIs.
func HandleOpenAIRerankRequest(
	ctx *schemas.BifrostContext,
	client *fasthttp.Client,
	url string,
	request *schemas.BifrostRerankRequest,
	key schemas.Key,
	extraHeaders map[string]schemas.SecretVar,
	providerName schemas.ModelProvider,
	sendBackRawRequest bool,
	sendBackRawResponse bool,
	logger schemas.Logger,
) (*schemas.BifrostRerankResponse, *schemas.BifrostError) {
	req := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseRequest(req)
	respOwned := true
	defer func() {
		if respOwned {
			fasthttp.ReleaseResponse(resp)
		}
	}()
	// Rerank JSON is always parsed in-process (no transport streaming). Skip
	// PrepareResponseStreaming so large-response threshold mode never leaves the body
	// on a stream-only path that finalizeOpenAIResponse would treat as unsupported here.
	activeClient := client

	providerUtils.SetExtraHeaders(ctx, req, extraHeaders, nil)
	req.SetRequestURI(url)
	req.Header.SetMethod(http.MethodPost)
	req.Header.SetContentType("application/json")
	for k, v := range BearerAuthHeader(key) {
		req.Header.Set(k, v)
	}

	jsonData, bifrostErr := providerUtils.CheckContextAndGetRequestBody(
		ctx,
		request,
		func() (*OpenAIRerankRequest, error) {
			return ToOpenAIRerankRequest(request), nil
		},
	)
	if bifrostErr != nil {
		return nil, bifrostErr
	}
	// CheckContextAndGetRequestBody returns nil jsonData when large-payload passthrough
	// staged the request body as a stream. Mirror the other OpenAI-compatible handlers and
	// apply that stream instead of sending an empty body; the normal JSON path is unchanged.
	if !providerUtils.ApplyLargePayloadRequestBodyWithModelNormalization(ctx, req, providerName) {
		req.SetBody(jsonData)
	}

	latency, bifrostErr, wait := providerUtils.MakeRequestWithContext(ctx, activeClient, req, resp)
	defer wait()
	if bifrostErr != nil {
		return nil, providerUtils.EnrichError(ctx, bifrostErr, jsonData, nil, sendBackRawRequest, sendBackRawResponse, latency)
	}
	providerResponseHeaders := providerUtils.ExtractProviderResponseHeaders(resp)
	ctx.SetValue(schemas.BifrostContextKeyProviderResponseHeaders, providerResponseHeaders)

	if resp.StatusCode() != fasthttp.StatusOK {
		if readErr := providerUtils.MaterializeStreamErrorBody(ctx, resp); readErr != nil {
			return nil, providerUtils.EnrichError(ctx, readErr, jsonData, nil, sendBackRawRequest, sendBackRawResponse, latency)
		}
		logger.Debug(fmt.Sprintf("error from %s provider: status %d", providerName, resp.StatusCode()))
		return nil, providerUtils.EnrichError(ctx, ParseOpenAIError(resp), jsonData, nil, sendBackRawRequest, sendBackRawResponse, latency)
	}

	body, _, finalErr := finalizeOpenAIResponse(ctx, resp, latency, providerName, logger)
	respOwned = false
	if finalErr != nil {
		return nil, providerUtils.EnrichError(ctx, finalErr, jsonData, nil, sendBackRawRequest, sendBackRawResponse, latency)
	}

	response := &OpenAIRerankResponse{}
	rawRequest, rawResponse, bifrostErr := providerUtils.HandleProviderResponse(body, response, jsonData, sendBackRawRequest, sendBackRawResponse)
	if bifrostErr != nil {
		return nil, providerUtils.EnrichError(ctx, bifrostErr, jsonData, body, sendBackRawRequest, sendBackRawResponse, latency)
	}

	returnDocuments := request.Params != nil && request.Params.ReturnDocuments != nil && *request.Params.ReturnDocuments
	bifrostResponse := response.ToBifrostRerankResponse(request.Documents, returnDocuments)
	bifrostResponse.Model = request.Model
	bifrostResponse.ExtraFields.Latency = latency.Milliseconds()
	bifrostResponse.ExtraFields.ProviderResponseHeaders = providerResponseHeaders
	if sendBackRawRequest {
		bifrostResponse.ExtraFields.RawRequest = rawRequest
	}
	if sendBackRawResponse {
		bifrostResponse.ExtraFields.RawResponse = rawResponse
	}
	return bifrostResponse, nil
}

// OCR is not supported by the Openai provider.
func (provider *OpenAIProvider) OCR(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostOCRRequest) (*schemas.BifrostOCRResponse, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.OCRRequest, provider.GetProviderKey())
}

// VideoGeneration performs a video generation request via the OpenAI API.
func (provider *OpenAIProvider) VideoGeneration(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostVideoGenerationRequest) (*schemas.BifrostVideoGenerationResponse, *schemas.BifrostError) {
	if err := providerUtils.CheckOperationAllowed(schemas.OpenAI, provider.customProviderConfig, schemas.VideoGenerationRequest); err != nil {
		return nil, err
	}
	key, keyErr := provider.resolveKey(ctx, key)
	if keyErr != nil {
		return nil, keyErr
	}

	return HandleOpenAIVideoGenerationRequest(
		ctx,
		provider.client,
		provider.buildRequestURL(ctx, "/v1/videos", schemas.VideoGenerationRequest),
		request,
		key,
		provider.networkConfig.ExtraHeaders,
		nil,
		provider.GetProviderKey(),
		providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest),
		providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse),
		provider.logger,
	)
}

// VideoRetrieve retrieves a video generation job from the OpenAI API.
func (provider *OpenAIProvider) VideoRetrieve(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostVideoRetrieveRequest) (*schemas.BifrostVideoGenerationResponse, *schemas.BifrostError) {
	if err := providerUtils.CheckOperationAllowed(schemas.OpenAI, provider.customProviderConfig, schemas.VideoRetrieveRequest); err != nil {
		return nil, err
	}
	key, keyErr := provider.resolveKey(ctx, key)
	if keyErr != nil {
		return nil, keyErr
	}

	providerName := provider.GetProviderKey()
	if request.ID == "" {
		return nil, providerUtils.NewBifrostOperationError("video_id is required", nil)
	}
	videoID := providerUtils.StripVideoIDProviderSuffix(request.ID, providerName)
	escapedVideoID, idErr := providerUtils.EscapeResourceID(videoID, "video_id")
	if idErr != nil {
		return nil, idErr
	}

	return HandleOpenAIVideoRetrieveRequest(
		ctx,
		provider.client,
		provider.buildRequestURL(ctx, "/v1/videos/"+escapedVideoID, schemas.VideoRetrieveRequest),
		request,
		key,
		provider.networkConfig.ExtraHeaders,
		nil, // OpenAI uses Bearer from key
		providerName,
		providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest),
		providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse),
		provider.VideoDownload,
		provider.logger,
	)
}

// VideoDownload downloads video content from OpenAI.
func (provider *OpenAIProvider) VideoDownload(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostVideoDownloadRequest) (*schemas.BifrostVideoDownloadResponse, *schemas.BifrostError) {
	if err := providerUtils.CheckOperationAllowed(schemas.OpenAI, provider.customProviderConfig, schemas.VideoDownloadRequest); err != nil {
		return nil, err
	}
	key, keyErr := provider.resolveKey(ctx, key)
	if keyErr != nil {
		return nil, keyErr
	}

	providerName := provider.GetProviderKey()

	if request.ID == "" {
		return nil, providerUtils.NewBifrostOperationError("video_id is required", nil)
	}
	videoID := providerUtils.StripVideoIDProviderSuffix(request.ID, providerName)
	escapedVideoID, idErr := providerUtils.EscapeResourceID(videoID, "video_id")
	if idErr != nil {
		return nil, idErr
	}

	// Create request
	req := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseRequest(req)
	defer fasthttp.ReleaseResponse(resp)

	// Set headers
	providerUtils.SetExtraHeaders(ctx, req, provider.networkConfig.ExtraHeaders, nil)

	// Build URL: /v1/videos/{video_id}/content
	requestURL := provider.buildRequestURL(ctx, "/v1/videos/"+escapedVideoID+"/content", schemas.VideoDownloadRequest)

	if request.Variant != nil && *request.Variant != "" {
		// attach variant to url if present
		requestURL = fmt.Sprintf("%s?variant=%s", requestURL, url.QueryEscape(string(*request.Variant)))
	}

	req.SetRequestURI(requestURL)
	req.Header.SetMethod(http.MethodGet)

	if key.Value.GetValue() != "" {
		req.Header.Set("Authorization", "Bearer "+key.Value.GetValue())
	}

	// Make request
	latency, bifrostErr, wait := providerUtils.MakeRequestWithContext(ctx, provider.client, req, resp)
	defer wait()
	if bifrostErr != nil {
		return nil, bifrostErr
	}
	// Extract provider response headers early so they're available on error paths too
	providerResponseHeaders := providerUtils.ExtractProviderResponseHeaders(resp)
	ctx.SetValue(schemas.BifrostContextKeyProviderResponseHeaders, providerResponseHeaders)

	// Handle error response
	if resp.StatusCode() != fasthttp.StatusOK {
		provider.logger.Debug("error from %s provider: status %d", providerName, resp.StatusCode())
		return nil, providerUtils.SetErrorLatency(ParseOpenAIError(resp), latency)
	}

	body, err := providerUtils.CheckAndDecodeBody(resp)
	if err != nil {
		return nil, providerUtils.NewBifrostOperationError(schemas.ErrProviderResponseDecode, err)
	}

	// Get content type from response
	contentType := string(resp.Header.ContentType())
	if contentType == "" {
		// Default to video/mp4 if not specified
		contentType = "video/mp4"
	}

	// Copy the binary content
	content := append([]byte(nil), body...)

	return &schemas.BifrostVideoDownloadResponse{
		VideoID:     providerUtils.AddVideoIDProviderSuffix(videoID, providerName),
		Content:     content,
		ContentType: contentType,
		ExtraFields: schemas.BifrostResponseExtraFields{
			Latency:                 latency.Milliseconds(),
			ProviderResponseHeaders: providerResponseHeaders,
		},
	}, nil
}

// VideoDelete deletes a video generation job from the OpenAI API.
func (provider *OpenAIProvider) VideoDelete(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostVideoDeleteRequest) (*schemas.BifrostVideoDeleteResponse, *schemas.BifrostError) {
	if err := providerUtils.CheckOperationAllowed(schemas.OpenAI, provider.customProviderConfig, schemas.VideoDeleteRequest); err != nil {
		return nil, err
	}
	key, keyErr := provider.resolveKey(ctx, key)
	if keyErr != nil {
		return nil, keyErr
	}

	providerName := provider.GetProviderKey()

	if request.ID == "" {
		return nil, providerUtils.NewBifrostOperationError("video_id is required", nil)
	}
	videoID := providerUtils.StripVideoIDProviderSuffix(request.ID, providerName)
	escapedVideoID, idErr := providerUtils.EscapeResourceID(videoID, "video_id")
	if idErr != nil {
		return nil, idErr
	}

	return HandleOpenAIVideoDeleteRequest(
		ctx,
		provider.client,
		provider.buildRequestURL(ctx, "/v1/videos/"+escapedVideoID, schemas.VideoDeleteRequest),
		videoID,
		key,
		provider.networkConfig.ExtraHeaders,
		nil, // OpenAI uses Bearer from key
		providerName,
		providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest),
		providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse),
		provider.logger,
	)
}

// VideoList lists videos from OpenAI.
func (provider *OpenAIProvider) VideoList(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostVideoListRequest) (*schemas.BifrostVideoListResponse, *schemas.BifrostError) {
	if err := providerUtils.CheckOperationAllowed(schemas.OpenAI, provider.customProviderConfig, schemas.VideoListRequest); err != nil {
		return nil, err
	}
	key, keyErr := provider.resolveKey(ctx, key)
	if keyErr != nil {
		return nil, keyErr
	}

	return HandleOpenAIVideoListRequest(
		ctx,
		provider.client,
		provider.buildRequestURL(ctx, "/v1/videos", schemas.VideoListRequest),
		request,
		key,
		provider.networkConfig.ExtraHeaders,
		nil, // OpenAI uses Bearer from key
		provider.GetProviderKey(),
		providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest),
		providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse),
		provider.logger,
	)
}

// HandleOpenAIVideoGenerationRequest handles video generation requests for OpenAI-compatible APIs.
// It creates a multipart form, adds fields, makes the API call, and returns the response.
func HandleOpenAIVideoGenerationRequest(
	ctx *schemas.BifrostContext,
	client *fasthttp.Client,
	url string,
	request *schemas.BifrostVideoGenerationRequest,
	key schemas.Key,
	extraHeaders map[string]schemas.SecretVar,
	authHeaders map[string]string,
	providerName schemas.ModelProvider,
	sendBackRawRequest bool,
	sendBackRawResponse bool,
	logger schemas.Logger,
) (*schemas.BifrostVideoGenerationResponse, *schemas.BifrostError) {
	// Create request
	req := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseRequest(req)
	defer fasthttp.ReleaseResponse(resp)

	// Set any extra headers from network config
	providerUtils.SetExtraHeaders(ctx, req, extraHeaders, nil)

	req.SetRequestURI(url)
	req.Header.SetMethod(http.MethodPost)
	// Prefer provider-supplied auth headers (e.g. Azure service principal / api-key); else Bearer from key.
	if len(authHeaders) == 0 {
		authHeaders = BearerAuthHeader(key)
	}
	for k, v := range authHeaders {
		req.Header.Set(k, v)
	}

	// Use centralized converter
	reqBody, err := ToOpenAIVideoGenerationRequest(request)
	if err != nil {
		return nil, providerUtils.NewBifrostOperationError("failed to convert video generation request to openai format", err)
	}
	if reqBody == nil {
		return nil, providerUtils.NewBifrostOperationError("video generation input is not provided", nil)
	}

	// Create multipart form
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	if err := parseVideoGenerationFormDataBodyFromRequest(writer, reqBody, providerName); err != nil {
		return nil, err
	}

	req.Header.SetContentType(writer.FormDataContentType()) // This sets multipart/form-data with boundary
	req.SetBody(body.Bytes())

	// Make request
	latency, bifrostErr, wait := providerUtils.MakeRequestWithContext(ctx, client, req, resp)
	defer wait()
	if bifrostErr != nil {
		return nil, bifrostErr
	}
	// Extract provider response headers early so they're available on error paths too
	providerResponseHeaders := providerUtils.ExtractProviderResponseHeaders(resp)
	ctx.SetValue(schemas.BifrostContextKeyProviderResponseHeaders, providerResponseHeaders)

	// Handle error response
	if resp.StatusCode() != fasthttp.StatusOK {
		logger.Debug("error from %s provider: status %d", providerName, resp.StatusCode())
		return nil, providerUtils.SetErrorLatency(ParseOpenAIError(resp), latency)
	}

	responseBody, err := providerUtils.CheckAndDecodeBody(resp)
	if err != nil {
		return nil, providerUtils.NewBifrostOperationError(schemas.ErrProviderResponseDecode, err)
	}

	// Check for empty response
	trimmed := strings.TrimSpace(string(responseBody))
	if len(trimmed) == 0 {
		return nil, &schemas.BifrostError{
			IsBifrostError: true,
			Error: &schemas.ErrorField{
				Message: schemas.ErrProviderResponseEmpty,
			},
		}
	}

	// Parse OpenAI's video generation response
	response := &schemas.BifrostVideoGenerationResponse{}
	rawRequest, rawResponse, bifrostErr := providerUtils.HandleProviderResponse(responseBody, response, nil, sendBackRawRequest, sendBackRawResponse)
	if bifrostErr != nil {
		return nil, bifrostErr
	}

	if response.ID != "" {
		response.ID = providerUtils.AddVideoIDProviderSuffix(response.ID, providerName)
	}

	response.ExtraFields = schemas.BifrostResponseExtraFields{
		Latency:                 latency.Milliseconds(),
		ProviderResponseHeaders: providerResponseHeaders,
	}

	if sendBackRawResponse {
		response.ExtraFields.RawResponse = rawResponse
	}

	if sendBackRawRequest {
		response.ExtraFields.RawRequest = rawRequest
	}

	return response, nil
}

// HandleOpenAIVideoEditRequest handles video edit requests for OpenAI-compatible APIs. The encoding
// follows the source: an uploaded video is sent as multipart, a referenced one as JSON.
func HandleOpenAIVideoEditRequest(
	ctx *schemas.BifrostContext,
	client *fasthttp.Client,
	url string,
	request *schemas.BifrostVideoEditRequest,
	key schemas.Key,
	extraHeaders map[string]schemas.SecretVar,
	authHeaders map[string]string,
	providerName schemas.ModelProvider,
	sendBackRawRequest bool,
	sendBackRawResponse bool,
	logger schemas.Logger,
) (*schemas.BifrostVideoEditResponse, *schemas.BifrostError) {
	req := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseRequest(req)
	defer fasthttp.ReleaseResponse(resp)

	providerUtils.SetExtraHeaders(ctx, req, extraHeaders, nil)

	req.SetRequestURI(url)
	req.Header.SetMethod(http.MethodPost)
	// Prefer provider-supplied auth headers (e.g. Azure service principal / api-key); else Bearer from key.
	if len(authHeaders) == 0 {
		authHeaders = BearerAuthHeader(key)
	}
	for k, v := range authHeaders {
		req.Header.Set(k, v)
	}

	reqBody, err := ToOpenAIVideoEditRequest(request)
	if err != nil {
		return nil, providerUtils.NewBifrostOperationError("failed to convert video edit request to openai format", err)
	}

	if len(reqBody.Video.Bytes) > 0 {
		var body bytes.Buffer
		writer := multipart.NewWriter(&body)
		if bifrostErr := parseVideoEditFormDataBodyFromRequest(writer, reqBody); bifrostErr != nil {
			return nil, bifrostErr
		}
		req.Header.SetContentType(writer.FormDataContentType())
		req.SetBody(body.Bytes())
	} else {
		jsonBody, err := providerUtils.MarshalSorted(reqBody)
		if err != nil {
			return nil, providerUtils.NewBifrostOperationError(schemas.ErrProviderRequestMarshal, err)
		}
		req.Header.SetContentType("application/json")
		req.SetBody(jsonBody)
	}

	latency, bifrostErr, wait := providerUtils.MakeRequestWithContext(ctx, client, req, resp)
	defer wait()
	if bifrostErr != nil {
		return nil, bifrostErr
	}
	providerResponseHeaders := providerUtils.ExtractProviderResponseHeaders(resp)
	ctx.SetValue(schemas.BifrostContextKeyProviderResponseHeaders, providerResponseHeaders)

	if resp.StatusCode() != fasthttp.StatusOK {
		logger.Debug("error from %s provider: status %d", providerName, resp.StatusCode())
		return nil, providerUtils.SetErrorLatency(ParseOpenAIError(resp), latency)
	}

	responseBody, err := providerUtils.CheckAndDecodeBody(resp)
	if err != nil {
		return nil, providerUtils.NewBifrostOperationError(schemas.ErrProviderResponseDecode, err)
	}

	if len(strings.TrimSpace(string(responseBody))) == 0 {
		return nil, &schemas.BifrostError{
			IsBifrostError: true,
			Error: &schemas.ErrorField{
				Message: schemas.ErrProviderResponseEmpty,
			},
		}
	}

	response := &schemas.BifrostVideoEditResponse{}
	rawRequest, rawResponse, bifrostErr := providerUtils.HandleProviderResponse(responseBody, response, req.Body(), sendBackRawRequest, sendBackRawResponse)
	if bifrostErr != nil {
		return nil, bifrostErr
	}

	if response.ID != "" {
		response.ID = providerUtils.AddVideoIDProviderSuffix(response.ID, providerName)
	}

	response.ExtraFields = schemas.BifrostResponseExtraFields{
		Latency:                 latency.Milliseconds(),
		ProviderResponseHeaders: providerResponseHeaders,
	}

	if sendBackRawResponse {
		response.ExtraFields.RawResponse = rawResponse
	}

	if sendBackRawRequest {
		response.ExtraFields.RawRequest = rawRequest
	}

	return response, nil
}

// VideoDownloadFunc downloads video content. Used by HandleOpenAIVideoRetrieveRequest for enrichment.
type VideoDownloadHandler func(ctx *schemas.BifrostContext, key schemas.Key, req *schemas.BifrostVideoDownloadRequest) (*schemas.BifrostVideoDownloadResponse, *schemas.BifrostError)

// HandleOpenAIVideoRetrieveRequest handles video retrieve requests for OpenAI-compatible APIs.
// When authHeaders is non-nil, they are applied for authentication (e.g. Azure api-key); otherwise Bearer from key is used.
// When videoDownloadFunc is non-nil and ctx has VideoOutputRequested with status completed, the handler fetches video content and appends to response.
func HandleOpenAIVideoRetrieveRequest(
	ctx *schemas.BifrostContext,
	client *fasthttp.Client,
	url string,
	request *schemas.BifrostVideoRetrieveRequest,
	key schemas.Key,
	extraHeaders map[string]schemas.SecretVar,
	authHeaders map[string]string,
	providerName schemas.ModelProvider,
	sendBackRawRequest bool,
	sendBackRawResponse bool,
	videoDownloaddHandler VideoDownloadHandler,
	logger schemas.Logger,
) (*schemas.BifrostVideoGenerationResponse, *schemas.BifrostError) {
	req := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseRequest(req)
	defer fasthttp.ReleaseResponse(resp)

	providerUtils.SetExtraHeaders(ctx, req, extraHeaders, nil)
	req.SetRequestURI(url)
	req.Header.SetMethod(http.MethodGet)
	req.Header.SetContentType("application/json")

	if len(authHeaders) > 0 {
		for k, v := range authHeaders {
			req.Header.Set(k, v)
		}
	} else if key.Value.GetValue() != "" {
		req.Header.Set("Authorization", "Bearer "+key.Value.GetValue())
	}

	latency, bifrostErr, wait := providerUtils.MakeRequestWithContext(ctx, client, req, resp)
	defer wait()
	if bifrostErr != nil {
		return nil, bifrostErr
	}
	// Extract provider response headers early so they're available on error paths too
	providerResponseHeaders := providerUtils.ExtractProviderResponseHeaders(resp)
	ctx.SetValue(schemas.BifrostContextKeyProviderResponseHeaders, providerResponseHeaders)

	if resp.StatusCode() != fasthttp.StatusOK {
		logger.Debug("error from %s provider: status %d", providerName, resp.StatusCode())
		return nil, providerUtils.SetErrorLatency(ParseOpenAIError(resp), latency)
	}

	body, err := providerUtils.CheckAndDecodeBody(resp)
	if err != nil {
		return nil, providerUtils.NewBifrostOperationError(schemas.ErrProviderResponseDecode, err)
	}

	response := &schemas.BifrostVideoGenerationResponse{}
	_, rawResponse, bifrostErr := providerUtils.HandleProviderResponse(body, response, nil, sendBackRawRequest, sendBackRawResponse)
	if bifrostErr != nil {
		return nil, bifrostErr
	}
	if response.ID != "" {
		response.ID = providerUtils.AddVideoIDProviderSuffix(response.ID, providerName)
	}
	if response.RemixedFromVideoID != nil && *response.RemixedFromVideoID != "" {
		remixID := providerUtils.AddVideoIDProviderSuffix(*response.RemixedFromVideoID, providerName)
		response.RemixedFromVideoID = &remixID
	}

	if videoDownloaddHandler != nil {
		downloadVideo, ok := ctx.Value(schemas.BifrostContextKeyVideoOutputRequested).(bool)
		if ok && downloadVideo && response.Status == schemas.VideoStatusCompleted {
			videoDownloadRequest := &schemas.BifrostVideoDownloadRequest{
				Provider: providerName,
				ID:       response.ID,
			}
			videoDownloadResponse, bifrostErr := videoDownloaddHandler(ctx, key, videoDownloadRequest)
			if bifrostErr != nil {
				return nil, bifrostErr
			}
			if len(videoDownloadResponse.Content) > 0 {
				output := schemas.VideoOutput{
					Type:        schemas.VideoOutputTypeBase64,
					ContentType: videoDownloadResponse.ContentType,
				}
				base64Data := base64.StdEncoding.EncodeToString(videoDownloadResponse.Content)
				output.Base64Data = &base64Data
				response.Videos = append(response.Videos, output)
			} else {
				logger.Warn("no content found for video download request for %s video retrieve request", providerName)
			}
		}
	}

	response.ExtraFields = schemas.BifrostResponseExtraFields{
		Latency:                 latency.Milliseconds(),
		ProviderResponseHeaders: providerResponseHeaders,
	}
	if sendBackRawResponse {
		response.ExtraFields.RawResponse = rawResponse
	}
	return response, nil
}

// HandleOpenAIVideoDeleteRequest handles video deletion requests for OpenAI-compatible APIs.
func HandleOpenAIVideoDeleteRequest(
	ctx *schemas.BifrostContext,
	client *fasthttp.Client,
	url string,
	videoID string,
	key schemas.Key,
	extraHeaders map[string]schemas.SecretVar,
	authHeaders map[string]string,
	providerName schemas.ModelProvider,
	sendBackRawRequest bool,
	sendBackRawResponse bool,
	logger schemas.Logger,
) (*schemas.BifrostVideoDeleteResponse, *schemas.BifrostError) {
	// Create request
	req := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseRequest(req)
	defer fasthttp.ReleaseResponse(resp)

	// Set headers
	providerUtils.SetExtraHeaders(ctx, req, extraHeaders, nil)
	req.SetRequestURI(url)
	req.Header.SetMethod(http.MethodDelete)
	req.Header.SetContentType("application/json")

	if len(authHeaders) > 0 {
		for k, v := range authHeaders {
			req.Header.Set(k, v)
		}
	} else if key.Value.GetValue() != "" {
		req.Header.Set("Authorization", "Bearer "+key.Value.GetValue())
	}

	// Make request
	latency, bifrostErr, wait := providerUtils.MakeRequestWithContext(ctx, client, req, resp)
	defer wait()
	if bifrostErr != nil {
		return nil, bifrostErr
	}
	// Extract provider response headers early so they're available on error paths too
	providerResponseHeaders := providerUtils.ExtractProviderResponseHeaders(resp)
	ctx.SetValue(schemas.BifrostContextKeyProviderResponseHeaders, providerResponseHeaders)

	// Handle error response
	if resp.StatusCode() != fasthttp.StatusOK {
		logger.Debug("error from %s provider: status %d", providerName, resp.StatusCode())
		return nil, providerUtils.SetErrorLatency(ParseOpenAIError(resp), latency)
	}

	body, err := providerUtils.CheckAndDecodeBody(resp)
	if err != nil {
		return nil, providerUtils.NewBifrostOperationError(schemas.ErrProviderResponseDecode, err)
	}

	// Parse OpenAI's video response
	response := &schemas.BifrostVideoDeleteResponse{}
	rawRequest, rawResponse, bifrostErr := providerUtils.HandleProviderResponse(body, response, nil, sendBackRawRequest, sendBackRawResponse)
	if bifrostErr != nil {
		return nil, bifrostErr
	}
	if response.ID != "" {
		response.ID = providerUtils.AddVideoIDProviderSuffix(response.ID, providerName)
	}

	response.ExtraFields = schemas.BifrostResponseExtraFields{
		Latency:                 latency.Milliseconds(),
		ProviderResponseHeaders: providerResponseHeaders,
	}

	if sendBackRawResponse {
		response.ExtraFields.RawResponse = rawResponse
	}
	if sendBackRawRequest {
		response.ExtraFields.RawRequest = rawRequest
	}

	return response, nil
}

// HandleOpenAIVideoListRequest handles video list requests for OpenAI-compatible APIs.
func HandleOpenAIVideoListRequest(
	ctx *schemas.BifrostContext,
	client *fasthttp.Client,
	baseURL string,
	request *schemas.BifrostVideoListRequest,
	key schemas.Key,
	extraHeaders map[string]schemas.SecretVar,
	authHeaders map[string]string,
	providerName schemas.ModelProvider,
	sendBackRawRequest bool,
	sendBackRawResponse bool,
	logger schemas.Logger,
) (*schemas.BifrostVideoListResponse, *schemas.BifrostError) {
	// Create request
	req := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseRequest(req)
	defer fasthttp.ReleaseResponse(resp)

	// Build URL with query parameters
	values := url.Values{}
	if request.After != nil && *request.After != "" {
		values.Set("after", providerUtils.StripVideoIDProviderSuffix(*request.After, providerName))
	}
	if request.Limit != nil {
		values.Set("limit", fmt.Sprintf("%d", *request.Limit))
	}
	if request.Order != nil && *request.Order != "" {
		values.Set("order", *request.Order)
	}
	finalURL := baseURL
	if encoded := values.Encode(); encoded != "" {
		finalURL = baseURL + "?" + encoded
	}

	// Set headers
	providerUtils.SetExtraHeaders(ctx, req, extraHeaders, nil)
	req.SetRequestURI(finalURL)
	req.Header.SetMethod(http.MethodGet)
	req.Header.SetContentType("application/json")

	if len(authHeaders) > 0 {
		for k, v := range authHeaders {
			req.Header.Set(k, v)
		}
	} else if key.Value.GetValue() != "" {
		req.Header.Set("Authorization", "Bearer "+key.Value.GetValue())
	}

	// Make request
	latency, bifrostErr, wait := providerUtils.MakeRequestWithContext(ctx, client, req, resp)
	defer wait()
	if bifrostErr != nil {
		return nil, bifrostErr
	}
	// Extract provider response headers early so they're available on error paths too
	providerResponseHeaders := providerUtils.ExtractProviderResponseHeaders(resp)
	ctx.SetValue(schemas.BifrostContextKeyProviderResponseHeaders, providerResponseHeaders)

	// Handle error response
	if resp.StatusCode() != fasthttp.StatusOK {
		logger.Debug("error from %s provider: status %d", providerName, resp.StatusCode())
		return nil, providerUtils.SetErrorLatency(ParseOpenAIError(resp), latency)
	}

	body, err := providerUtils.CheckAndDecodeBody(resp)
	if err != nil {
		return nil, providerUtils.NewBifrostOperationError(schemas.ErrProviderResponseDecode, err)
	}

	response := &schemas.BifrostVideoListResponse{}
	_, rawResponse, bifrostErr := providerUtils.HandleProviderResponse(body, response, nil, sendBackRawRequest, sendBackRawResponse)
	if bifrostErr != nil {
		return nil, bifrostErr
	}
	for i := range response.Data {
		if response.Data[i].ID != "" {
			response.Data[i].ID = providerUtils.AddVideoIDProviderSuffix(response.Data[i].ID, providerName)
		}
		if response.Data[i].RemixedFromVideoID != nil && *response.Data[i].RemixedFromVideoID != "" {
			remixID := providerUtils.AddVideoIDProviderSuffix(*response.Data[i].RemixedFromVideoID, providerName)
			response.Data[i].RemixedFromVideoID = &remixID
		}
	}
	if response.FirstID != nil && *response.FirstID != "" {
		firstID := providerUtils.AddVideoIDProviderSuffix(*response.FirstID, providerName)
		response.FirstID = &firstID
	}
	if response.LastID != nil && *response.LastID != "" {
		lastID := providerUtils.AddVideoIDProviderSuffix(*response.LastID, providerName)
		response.LastID = &lastID
	}

	response.ExtraFields = schemas.BifrostResponseExtraFields{
		Latency:                 latency.Milliseconds(),
		ProviderResponseHeaders: providerResponseHeaders,
	}

	if sendBackRawResponse {
		response.ExtraFields.RawResponse = rawResponse
	}

	return response, nil
}

// CountTokens performs a count tokens request to the OpenAI API.
func (provider *OpenAIProvider) CountTokens(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostResponsesRequest) (*schemas.BifrostCountTokensResponse, *schemas.BifrostError) {
	if err := providerUtils.CheckOperationAllowed(schemas.OpenAI, provider.customProviderConfig, schemas.CountTokensRequest); err != nil {
		return nil, err
	}
	key, keyErr := provider.resolveKey(ctx, key)
	if keyErr != nil {
		return nil, keyErr
	}

	return HandleOpenAICountTokensRequest(
		ctx,
		provider.client,
		provider.buildRequestURL(ctx, "/v1/responses/input_tokens", schemas.CountTokensRequest),
		request,
		key,
		provider.networkConfig.ExtraHeaders,
		providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest),
		providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse),
		provider.GetProviderKey(),
		provider.logger,
	)
}

// Compaction compacts a conversation context window using OpenAI's /v1/responses/compact endpoint.
func (provider *OpenAIProvider) Compaction(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostCompactionRequest) (*schemas.BifrostCompactionResponse, *schemas.BifrostError) {
	if err := providerUtils.CheckOperationAllowed(schemas.OpenAI, provider.customProviderConfig, schemas.CompactionRequest); err != nil {
		return nil, err
	}
	key, keyErr := provider.resolveKey(ctx, key)
	if keyErr != nil {
		return nil, keyErr
	}

	return HandleOpenAICompactionRequest(
		ctx,
		provider.client,
		provider.buildRequestURL(ctx, "/v1/responses/compact", schemas.CompactionRequest),
		request,
		BearerAuthHeader(key),
		provider.networkConfig.ExtraHeaders,
		providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest),
		providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse),
		provider.GetProviderKey(),
		nil,
		provider.logger,
	)
}

// HandleOpenAICompactionRequest handles a compaction request to OpenAI's /v1/responses/compact endpoint.
// customErrorConverter parses a non-200 reply; nil uses ParseOpenAIError.
func HandleOpenAICompactionRequest(
	ctx *schemas.BifrostContext,
	client *fasthttp.Client,
	url string,
	request *schemas.BifrostCompactionRequest,
	authHeader map[string]string,
	extraHeaders map[string]schemas.SecretVar,
	sendBackRawRequest bool,
	sendBackRawResponse bool,
	providerName schemas.ModelProvider,
	customErrorConverter ErrorConverter,
	logger schemas.Logger,
) (*schemas.BifrostCompactionResponse, *schemas.BifrostError) {
	req := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseRequest(req)
	respOwned := true
	defer func() {
		if respOwned {
			fasthttp.ReleaseResponse(resp)
		}
	}()
	activeClient := providerUtils.PrepareResponseStreaming(ctx, client, resp)

	providerUtils.SetExtraHeaders(ctx, req, extraHeaders, nil)
	req.SetRequestURI(url)
	req.Header.SetMethod(http.MethodPost)
	req.Header.SetContentType("application/json")

	for k, v := range authHeader {
		req.Header.Set(k, v)
	}

	if lpResult, lpErr, handled := handleOpenAILargePayloadPassthrough(ctx, client, url, authHeader, extraHeaders, providerName, logger); handled {
		if lpErr != nil {
			return nil, lpErr
		}
		if len(lpResult.ResponseBody) > 0 {
			response := &schemas.BifrostCompactionResponse{}
			if err := sonic.Unmarshal(lpResult.ResponseBody, response); err != nil {
				return nil, providerUtils.NewBifrostOperationError(schemas.ErrProviderResponseUnmarshal, err)
			}
			response.ExtraFields = schemas.BifrostResponseExtraFields{Latency: lpResult.Latency}
			return response, nil
		}
		return &schemas.BifrostCompactionResponse{
			ExtraFields: schemas.BifrostResponseExtraFields{Latency: lpResult.Latency},
		}, nil
	}

	jsonData, bifrostErr := providerUtils.CheckContextAndGetRequestBody(
		ctx,
		request,
		func() (*OpenAICompactionRequest, error) {
			return ToOpenAICompactionRequest(ctx, request), nil
		})
	if bifrostErr != nil {
		return nil, bifrostErr
	}

	req.SetBody(jsonData)

	latency, bifrostErr, wait := providerUtils.MakeRequestWithContext(ctx, activeClient, req, resp)
	defer wait()
	if bifrostErr != nil {
		return nil, providerUtils.EnrichError(ctx, bifrostErr, jsonData, nil, sendBackRawRequest, sendBackRawResponse, latency)
	}

	providerResponseHeaders := providerUtils.ExtractProviderResponseHeaders(resp)
	ctx.SetValue(schemas.BifrostContextKeyProviderResponseHeaders, providerResponseHeaders)

	if resp.StatusCode() != fasthttp.StatusOK {
		if readErr := materializeErrorBody(ctx, resp, customErrorConverter); readErr != nil {
			return nil, providerUtils.EnrichError(ctx, readErr, jsonData, nil, sendBackRawRequest, sendBackRawResponse, latency)
		}
		logger.Debug("error from %s provider with status %d", providerName, resp.StatusCode())
		if customErrorConverter != nil {
			return nil, providerUtils.EnrichError(ctx, customErrorConverter(resp), jsonData, nil, sendBackRawRequest, sendBackRawResponse, latency)
		}
		return nil, providerUtils.EnrichError(ctx, ParseOpenAIError(resp), jsonData, nil, sendBackRawRequest, sendBackRawResponse, latency)
	}

	body, lpResult, finalErr := finalizeOpenAIResponse(ctx, resp, latency, providerName, logger)
	respOwned = false
	if finalErr != nil {
		return nil, providerUtils.EnrichError(ctx, finalErr, jsonData, nil, sendBackRawRequest, sendBackRawResponse, latency)
	}
	if lpResult != nil {
		return &schemas.BifrostCompactionResponse{
			ExtraFields: schemas.BifrostResponseExtraFields{Latency: lpResult.Latency},
		}, nil
	}

	response := &schemas.BifrostCompactionResponse{}
	rawRequest, rawResponse, bifrostErr := providerUtils.HandleProviderResponse(body, response, jsonData, sendBackRawRequest, sendBackRawResponse)
	if bifrostErr != nil {
		return nil, providerUtils.EnrichError(ctx, bifrostErr, jsonData, body, sendBackRawRequest, sendBackRawResponse, latency)
	}

	response.ExtraFields.Latency = latency.Milliseconds()
	response.ExtraFields.ProviderResponseHeaders = providerResponseHeaders

	if providerUtils.ShouldSendBackRawRequest(ctx, sendBackRawRequest) {
		response.ExtraFields.RawRequest = rawRequest
	}
	if providerUtils.ShouldSendBackRawResponse(ctx, sendBackRawResponse) {
		response.ExtraFields.RawResponse = rawResponse
	}

	return response, nil
}

// HandleOpenAICountTokensRequest handles a count tokens request to OpenAI's API.
func HandleOpenAICountTokensRequest(
	ctx *schemas.BifrostContext,
	client *fasthttp.Client,
	url string,
	request *schemas.BifrostResponsesRequest,
	key schemas.Key,
	extraHeaders map[string]schemas.SecretVar,
	sendBackRawRequest bool,
	sendBackRawResponse bool,
	providerName schemas.ModelProvider,
	logger schemas.Logger,
) (*schemas.BifrostCountTokensResponse, *schemas.BifrostError) {
	// Create request
	req := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseRequest(req)
	// resp lifecycle: managed by finalizeOpenAIResponse or released on error paths
	respOwned := true
	defer func() {
		if respOwned {
			fasthttp.ReleaseResponse(resp)
		}
	}()
	activeClient := providerUtils.PrepareResponseStreaming(ctx, client, resp)

	// Set any extra headers from network config
	providerUtils.SetExtraHeaders(ctx, req, extraHeaders, nil)

	req.SetRequestURI(url)
	req.Header.SetMethod(http.MethodPost)
	req.Header.SetContentType("application/json")

	if key.Value.GetValue() != "" {
		req.Header.Set("Authorization", "Bearer "+key.Value.GetValue())
	}

	// Large payload passthrough: stream body directly without JSON marshaling
	if lpResult, lpErr, handled := handleOpenAILargePayloadPassthrough(ctx, client, url, BearerAuthHeader(key), extraHeaders, providerName, logger); handled {
		if lpErr != nil {
			return nil, lpErr
		}
		if len(lpResult.ResponseBody) > 0 {
			response := &schemas.BifrostCountTokensResponse{}
			if err := sonic.Unmarshal(lpResult.ResponseBody, response); err != nil {
				return nil, providerUtils.NewBifrostOperationError(schemas.ErrProviderResponseUnmarshal, err)
			}
			response.ExtraFields = schemas.BifrostResponseExtraFields{Latency: lpResult.Latency}
			return response, nil
		}
		return &schemas.BifrostCountTokensResponse{
			ExtraFields: schemas.BifrostResponseExtraFields{Latency: lpResult.Latency},
		}, nil
	}

	jsonData, bifrostErr := providerUtils.CheckContextAndGetRequestBody(
		ctx,
		request,
		func() (*OpenAIResponsesRequest, error) {
			if err := checkResponsesInputMedia(ctx, request); err != nil {
				return nil, err
			}
			return ToOpenAIResponsesRequest(ctx, request), nil
		})
	if bifrostErr != nil {
		return nil, bifrostErr
	}

	req.SetBody(jsonData)

	// Make request
	latency, bifrostErr, wait := providerUtils.MakeRequestWithContext(ctx, activeClient, req, resp)
	defer wait()
	if bifrostErr != nil {
		return nil, providerUtils.EnrichError(ctx, bifrostErr, jsonData, nil, sendBackRawRequest, sendBackRawResponse, latency)
	}
	// Extract provider response headers early so they're available on error paths too
	providerResponseHeaders := providerUtils.ExtractProviderResponseHeaders(resp)
	ctx.SetValue(schemas.BifrostContextKeyProviderResponseHeaders, providerResponseHeaders)

	// Handle error response
	if resp.StatusCode() != fasthttp.StatusOK {
		if readErr := providerUtils.MaterializeStreamErrorBody(ctx, resp); readErr != nil {
			return nil, providerUtils.EnrichError(ctx, readErr, jsonData, nil, sendBackRawRequest, sendBackRawResponse, latency)
		}
		logger.Debug(fmt.Sprintf("error from %s provider: status %d", providerName, resp.StatusCode()))
		return nil, providerUtils.EnrichError(ctx, ParseOpenAIError(resp), jsonData, nil, sendBackRawRequest, sendBackRawResponse, latency)
	}

	body, lpResult, finalErr := finalizeOpenAIResponse(ctx, resp, latency, providerName, logger)
	respOwned = false // ownership transferred
	if finalErr != nil {
		return nil, finalErr
	}
	if lpResult != nil {
		return &schemas.BifrostCountTokensResponse{
			ExtraFields: schemas.BifrostResponseExtraFields{Latency: lpResult.Latency},
		}, nil
	}

	response := &schemas.BifrostCountTokensResponse{}

	// Use enhanced response handler with pre-allocated response
	rawRequest, rawResponse, bifrostErr := providerUtils.HandleProviderResponse(body, response, jsonData, sendBackRawRequest, sendBackRawResponse)
	if bifrostErr != nil {
		return nil, bifrostErr
	}

	response.Model = request.Model
	response.ExtraFields.Latency = latency.Milliseconds()
	response.ExtraFields.ProviderResponseHeaders = providerResponseHeaders

	if providerUtils.ShouldSendBackRawRequest(ctx, sendBackRawRequest) {
		response.ExtraFields.RawRequest = rawRequest
	}

	if providerUtils.ShouldSendBackRawResponse(ctx, sendBackRawResponse) {
		response.ExtraFields.RawResponse = rawResponse
	}

	return response, nil
}

// ImageEdit performs image editing via the OpenAI Images API.
func (provider *OpenAIProvider) ImageEdit(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostImageEditRequest) (*schemas.BifrostImageGenerationResponse, *schemas.BifrostError) {
	if err := providerUtils.CheckOperationAllowed(schemas.OpenAI, provider.customProviderConfig, schemas.ImageEditRequest); err != nil {
		return nil, err
	}
	key, keyErr := provider.resolveKey(ctx, key)
	if keyErr != nil {
		return nil, keyErr
	}

	return HandleOpenAIImageEditRequest(
		ctx,
		provider.client,
		provider.buildRequestURL(ctx, "/v1/images/edits", schemas.ImageEditRequest),
		request,
		key,
		provider.networkConfig.ExtraHeaders,
		nil,
		false,
		providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse),
		provider.GetProviderKey(),
		provider.logger,
	)
}

func HandleOpenAIImageEditRequest(
	ctx *schemas.BifrostContext,
	client *fasthttp.Client,
	url string,
	request *schemas.BifrostImageEditRequest,
	key schemas.Key,
	extraHeaders map[string]schemas.SecretVar,
	authHeaders map[string]string,
	sendBackRawRequest bool,
	sendBackRawResponse bool,
	providerName schemas.ModelProvider,
	logger schemas.Logger,
) (*schemas.BifrostImageGenerationResponse, *schemas.BifrostError) {
	// Prefer provider-supplied auth headers (e.g. Azure service principal / api-key); else Bearer from key.
	if len(authHeaders) == 0 {
		authHeaders = BearerAuthHeader(key)
	}
	// Large payload passthrough: stream multipart body directly without parsing
	if lpResult, lpErr, handled := handleOpenAILargePayloadPassthrough(ctx, client, url, authHeaders, extraHeaders, providerName, logger); handled {
		if lpErr != nil {
			return nil, lpErr
		}
		if len(lpResult.ResponseBody) > 0 {
			response := &schemas.BifrostImageGenerationResponse{}
			if err := sonic.Unmarshal(lpResult.ResponseBody, response); err != nil {
				return nil, providerUtils.NewBifrostOperationError(schemas.ErrProviderResponseUnmarshal, err)
			}
			response.ExtraFields = schemas.BifrostResponseExtraFields{Latency: lpResult.Latency}
			return response, nil
		}
		return &schemas.BifrostImageGenerationResponse{
			ExtraFields: schemas.BifrostResponseExtraFields{Latency: lpResult.Latency},
		}, nil
	}

	// Time the request conversion as the convertor phase.
	ct, ch := providerUtils.StartPhaseSpan(ctx, "convertor")
	openaiReq := ToOpenAIImageEditRequest(request)
	if ct != nil {
		if openaiReq == nil {
			ct.EndSpan(ch, schemas.SpanStatusError, "failed to convert request to OpenAI format")
		} else {
			ct.EndSpan(ch, schemas.SpanStatusOk, "")
		}
	}
	if openaiReq == nil {
		return nil, providerUtils.NewBifrostOperationError("failed to convert request to OpenAI format", nil)
	}

	// Create request
	req := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseRequest(req)
	// resp lifecycle: managed by finalizeOpenAIResponse or released on error paths
	respOwned := true
	defer func() {
		if respOwned {
			fasthttp.ReleaseResponse(resp)
		}
	}()
	activeClient := providerUtils.PrepareResponseStreaming(ctx, client, resp)

	providerUtils.SetExtraHeaders(ctx, req, extraHeaders, nil)
	req.SetRequestURI(url)
	req.Header.SetMethod(http.MethodPost)

	for k, v := range authHeaders {
		req.Header.Set(k, v)
	}

	// Time the body encode as the request-marshal phase.
	mt, mh := providerUtils.StartPhaseSpan(ctx, "request-marshal")
	bodyData, contentType, err := buildImageEditBody(ctx, openaiReq, providerName)
	if err != nil {
		if mt != nil {
			mt.EndSpan(mh, schemas.SpanStatusError, "image edit body encode failed")
		}
		return nil, err
	}
	if mt != nil {
		mt.EndSpan(mh, schemas.SpanStatusOk, "")
	}

	req.Header.SetContentType(contentType)
	timedSetBody(ctx, req, bodyData)

	latency, bifrostErr, wait := providerUtils.MakeRequestWithContext(ctx, activeClient, req, resp)
	defer wait()
	if bifrostErr != nil {
		return nil, providerUtils.EnrichError(ctx, bifrostErr, nil, nil, sendBackRawRequest, sendBackRawResponse, latency)
	}
	// Extract provider response headers early so they're available on error paths too
	providerResponseHeaders := timedExtractResponseHeaders(ctx, resp)
	ctx.SetValue(schemas.BifrostContextKeyProviderResponseHeaders, providerResponseHeaders)

	if resp.StatusCode() != fasthttp.StatusOK {
		if readErr := providerUtils.MaterializeStreamErrorBody(ctx, resp); readErr != nil {
			return nil, providerUtils.EnrichError(ctx, readErr, nil, nil, sendBackRawRequest, sendBackRawResponse, latency)
		}
		return nil, providerUtils.EnrichError(ctx, ParseOpenAIError(resp), nil, nil, sendBackRawRequest, sendBackRawResponse, latency)
	}

	bodyBytes, lpResult, finalErr := finalizeOpenAIResponse(ctx, resp, latency, providerName, logger)
	respOwned = false // ownership transferred
	if finalErr != nil {
		return nil, finalErr
	}
	if lpResult != nil {
		return &schemas.BifrostImageGenerationResponse{
			ExtraFields: schemas.BifrostResponseExtraFields{Latency: lpResult.Latency},
		}, nil
	}

	response := &schemas.BifrostImageGenerationResponse{}
	rawRequest, rawResponse, bifrostErr := providerUtils.HandleProviderResponseCtx(ctx, bodyBytes, response, nil, false, sendBackRawResponse)
	if bifrostErr != nil {
		return nil, bifrostErr
	}
	response.ExtraFields.Latency = latency.Milliseconds()
	response.ExtraFields.ProviderResponseHeaders = providerResponseHeaders

	// Set raw request if enabled
	if sendBackRawRequest {
		response.ExtraFields.RawRequest = rawRequest
	}

	// Set raw response if enabled
	if sendBackRawResponse {
		response.ExtraFields.RawResponse = rawResponse
	}
	return response, nil
}

// ImageEditStream streams image edits via the OpenAI Images API.
func (provider *OpenAIProvider) ImageEditStream(ctx *schemas.BifrostContext, postHookRunner schemas.PostHookRunner, postHookSpanFinalizer func(context.Context), key schemas.Key, request *schemas.BifrostImageEditRequest) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	// Check if image generation stream is allowed for this provider
	if err := providerUtils.CheckOperationAllowed(schemas.OpenAI, provider.customProviderConfig, schemas.ImageEditStreamRequest); err != nil {
		return nil, err
	}
	key, keyErr := provider.resolveKey(ctx, key)
	if keyErr != nil {
		return nil, keyErr
	}

	return HandleOpenAIImageEditStreamRequest(
		ctx,
		provider.streamingClient,
		provider.buildRequestURL(ctx, "/v1/images/edits", schemas.ImageEditStreamRequest),
		request,
		BearerAuthHeader(key),
		provider.networkConfig.ExtraHeaders,
		provider.networkConfig.StreamIdleTimeoutInSeconds,
		false,
		providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse),
		provider.GetProviderKey(),
		postHookRunner,
		nil,
		nil,
		nil,
		provider.logger,
		postHookSpanFinalizer,
	)
}

func HandleOpenAIImageEditStreamRequest(
	ctx *schemas.BifrostContext,
	client *fasthttp.Client,
	url string,
	request *schemas.BifrostImageEditRequest,
	authHeader map[string]string,
	extraHeaders map[string]schemas.SecretVar,
	streamIdleTimeoutInSeconds int,
	sendBackRawRequest bool,
	sendBackRawResponse bool,
	providerName schemas.ModelProvider,
	postHookRunner schemas.PostHookRunner,
	customRequestConverter func(*schemas.BifrostImageEditRequest) (providerUtils.RequestBodyWithExtraParams, error),
	postRequestConverter func(*OpenAIImageEditRequest) *OpenAIImageEditRequest,
	postResponseConverter func(*schemas.BifrostImageGenerationStreamResponse) *schemas.BifrostImageGenerationStreamResponse,
	logger schemas.Logger,
	postHookSpanFinalizer func(context.Context),
) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	providerUtils.SetStreamIdleTimeoutIfEmpty(ctx, streamIdleTimeoutInSeconds)
	// Time the request conversion as the convertor phase.
	ct, ch := providerUtils.StartPhaseSpan(ctx, "convertor")
	reqBody := ToOpenAIImageEditRequest(request)
	if ct != nil {
		if reqBody == nil {
			ct.EndSpan(ch, schemas.SpanStatusError, "image edit input is not provided")
		} else {
			ct.EndSpan(ch, schemas.SpanStatusOk, "")
		}
	}
	if reqBody == nil {
		return nil, providerUtils.NewBifrostOperationError("image edit input is not provided", nil)
	}

	reqBody.Stream = schemas.Ptr(true)
	if postRequestConverter != nil {
		reqBody = postRequestConverter(reqBody)
	}
	// Time the body encode as the request-marshal phase.
	mt, mh := providerUtils.StartPhaseSpan(ctx, "request-marshal")
	bodyData, contentType, bifrostErr := buildImageEditBody(ctx, reqBody, providerName)
	if bifrostErr != nil {
		if mt != nil {
			mt.EndSpan(mh, schemas.SpanStatusError, "image edit body encode failed")
		}
		return nil, bifrostErr
	}
	if mt != nil {
		mt.EndSpan(mh, schemas.SpanStatusOk, "")
	}

	// Prepare OpenAI headers
	headers := map[string]string{
		"Content-Type":  contentType,
		"Accept":        "text/event-stream",
		"Cache-Control": "no-cache",
	}

	if authHeader != nil {
		maps.Copy(headers, authHeader)
	}

	// Create HTTP request for streaming
	req := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()
	resp.StreamBody = true
	defer fasthttp.ReleaseRequest(req)

	// Set any extra headers from network config
	providerUtils.SetExtraHeaders(ctx, req, extraHeaders, nil)

	req.Header.SetMethod(http.MethodPost)
	req.SetRequestURI(url)

	// Set headers
	for key, value := range headers {
		req.Header.Set(key, value)
	}

	req.SetBody(bodyData)

	startTime := time.Now()
	// Make the request
	err := providerUtils.DoStreamingRequest(ctx, client, req, resp)
	latency := time.Since(startTime)
	if err != nil {
		defer providerUtils.ReleaseStreamingResponse(ctx, resp)
		if errors.Is(err, context.Canceled) {
			return nil, providerUtils.SetErrorLatency(&schemas.BifrostError{
				IsBifrostError: false,
				Error: &schemas.ErrorField{
					Type:    schemas.Ptr(schemas.RequestCancelled),
					Message: schemas.ErrRequestCancelled,
					Error:   err,
				},
			}, latency)
		}
		if errors.Is(err, fasthttp.ErrTimeout) || errors.Is(err, context.DeadlineExceeded) {
			return nil, providerUtils.SetErrorLatency(providerUtils.NewBifrostTimeoutError(schemas.ErrProviderRequestTimedOut, err), latency)
		}
		return nil, providerUtils.SetErrorLatency(providerUtils.NewBifrostOperationError(schemas.ErrProviderDoRequest, err), latency)
	}
	// Store provider response headers in context before status check so error responses also forward them
	ctx.SetValue(schemas.BifrostContextKeyProviderResponseHeaders, providerUtils.ExtractProviderResponseHeaders(resp))

	// Check for HTTP errors
	if resp.StatusCode() != fasthttp.StatusOK {
		defer providerUtils.ReleaseStreamingResponse(ctx, resp)
		if readErr := providerUtils.MaterializeStreamErrorBody(ctx, resp); readErr != nil {
			return nil, providerUtils.EnrichError(ctx, readErr, nil, nil, sendBackRawRequest, sendBackRawResponse, latency)
		}
		return nil, providerUtils.EnrichError(ctx, ParseOpenAIError(resp), nil, nil, sendBackRawRequest, sendBackRawResponse, latency)
	}

	// Large payload streaming passthrough — pipe raw upstream SSE to client
	if providerUtils.SetupStreamingPassthrough(ctx, resp) {
		responseChan := make(chan *schemas.BifrostStreamChunk)
		providerUtils.CloseStream(ctx, responseChan)
		return responseChan, nil
	}

	// Create response channel
	responseChan := make(chan *schemas.BifrostStreamChunk, schemas.DefaultStreamBufferSize)

	// Start streaming in a goroutine
	go func() {
		defer providerUtils.EnsureStreamFinalizerCalled(ctx, postHookSpanFinalizer)
		defer func() {
			if ctx.Err() == context.Canceled {
				providerUtils.HandleStreamCancellation(ctx, postHookRunner, responseChan, logger, postHookSpanFinalizer, nil)
			} else if ctx.Err() == context.DeadlineExceeded {
				providerUtils.HandleStreamTimeout(ctx, postHookRunner, responseChan, logger, postHookSpanFinalizer, nil)
			}
			providerUtils.CloseStream(ctx, responseChan)
		}()
		defer providerUtils.RecoverStreamPanic(ctx, postHookRunner, responseChan, logger, postHookSpanFinalizer)
		defer providerUtils.ReleaseStreamingResponse(ctx, resp)
		// Decompress gzip-encoded streams transparently (no-op for non-gzip)
		reader, releaseGzip := providerUtils.DecompressStreamBody(resp)
		defer releaseGzip()

		// Wrap reader with idle timeout to detect stalled streams.
		reader, stopIdleTimeout := providerUtils.NewIdleTimeoutReader(reader, resp.BodyStream(), providerUtils.GetStreamIdleTimeout(ctx), ctx)
		defer stopIdleTimeout()

		// Setup cancellation handler to close the raw network stream on ctx cancellation,
		// which immediately unblocks any in-progress read (including reads blocked inside a gzip decompression layer).
		stopCancellation := providerUtils.SetupStreamCancellation(ctx, resp.BodyStream(), logger)
		defer stopCancellation()

		// Skip scanner for non-SSE responses — avoids bufio.Scanner buffer bloat
		// on non-line-delimited data (e.g. provider returned JSON instead of SSE).
		reader, nonSSE := providerUtils.DrainNonSSEStreamReader(resp, reader)
		if nonSSE != nil {
			ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
			providerUtils.ProcessAndSendNonSSEStreamError(ctx, postHookRunner, nonSSE, responseChan, logger, postHookSpanFinalizer)
			return
		}

		sseReader := providerUtils.GetSSEDataReader(ctx, reader)

		lastChunkTime := startTime
		// Track chunk indices per image - similar to how speech/transcription track chunkIndex
		imageChunkIndices := make(map[int]int) // image index -> chunk index
		// Track images that have started (via partial chunks) but not yet completed
		// This allows us to correctly match completed events to images even if chunks are interleaved
		incompleteImages := make(map[int]bool)
		maxImageIndex := -1 // Track maximum image index for NImages calculation

		for {
			select {
			case <-ctx.Done():
				return
			default:
			}

			data, readErr := sseReader.ReadDataLine()
			if readErr != nil {
				if ctx.Err() != nil {
					return
				}
				if readErr != io.EOF {
					ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
					logger.Warn("Error reading stream: %v", readErr)
					providerUtils.ProcessAndSendError(ctx, postHookRunner, readErr, responseChan, logger, postHookSpanFinalizer)
					// The read error is already reported; returning (rather than
					// breaking) keeps the post-loop truncation check from reporting
					// the same dead stream a second time.
					return
				}
				break
			}
			jsonData := string(data)

			// Quick check for error field (allocation-free using sonic.GetFromString)
			if errorNode, _ := sonic.GetFromString(jsonData, "error"); errorNode.Exists() {
				// Only unmarshal when we know there's an error
				var bifrostErr schemas.BifrostError
				if err := sonic.UnmarshalString(jsonData, &bifrostErr); err == nil {
					if bifrostErr.Error != nil && bifrostErr.Error.Message != "" {
						applyStreamErrorStatus(&bifrostErr)
						ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
						providerUtils.ProcessAndSendBifrostError(ctx, postHookRunner, providerUtils.EnrichError(ctx, &bifrostErr, nil, nil, sendBackRawRequest, sendBackRawResponse, latency), responseChan, logger, postHookSpanFinalizer)
						return
					}
				}
			}

			// Parse minimally to extract usage and check for errors.
			// Timed as the "response-parse" stream phase (per-event JSON decode).
			var response OpenAIImageStreamResponse
			parseStart := time.Now()
			umErr := sonic.UnmarshalString(jsonData, &response)
			schemas.AddStreamParse(ctx, time.Since(parseStart))
			if umErr != nil {
				logger.Warn("Failed to parse stream response: %v", umErr)
				continue
			}

			// Check if response type indicates an error
			if response.Type == "error" {
				bifrostErr := &schemas.BifrostError{
					IsBifrostError: false,
					Error:          &schemas.ErrorField{},
				}
				// Guard access to response.Error fields
				if response.Error != nil {
					bifrostErr.Error.Message = response.Error.Message
					if response.Error.Code != nil {
						bifrostErr.Error.Code = response.Error.Code
					}
					if response.Error.Param != nil {
						bifrostErr.Error.Param = response.Error.Param
					}
					if response.Error.Type != nil {
						bifrostErr.Error.Type = response.Error.Type
					}
				}
				applyStreamErrorStatus(bifrostErr)
				ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
				providerUtils.ProcessAndSendBifrostError(ctx, postHookRunner, bifrostErr, responseChan, logger, postHookSpanFinalizer)
				return
			}

			// Determine if this is the final chunk
			isCompleted := response.Type == schemas.ImageGenerationEventTypeCompleted || response.Type == schemas.ImageEditEventTypeCompleted

			// Determine image index with robust tracking for interleaved chunks
			// Both partial and completed chunks should use PartialImageIndex when available
			var imageIndex int
			if response.PartialImageIndex != nil {
				// Use explicit index from response
				imageIndex = *response.PartialImageIndex
				if isCompleted {
					// Mark this image as completed
					delete(incompleteImages, imageIndex)
				} else {
					// Mark this image as started (incomplete)
					incompleteImages[imageIndex] = true
				}
			} else {
				// Fallback: PartialImageIndex is nil, use tracked state
				if isCompleted {
					// For completed chunks, match to the oldest incomplete image
					// This handles interleaved chunks correctly
					if len(incompleteImages) == 0 {
						// Fallback: if no incomplete images tracked, this shouldn't happen in normal flow
						// but we'll default to 0 to prevent panics
						imageIndex = 0
						logger.Warn("Received completed event but no incomplete images tracked, defaulting to index 0")
					} else {
						// Find the minimum (oldest) incomplete image index
						// Completed events should match the oldest image that was started
						minIndex := -1
						for idx := range incompleteImages {
							if minIndex == -1 || idx < minIndex {
								minIndex = idx
							}
						}
						imageIndex = minIndex
						// Mark this image as completed
						delete(incompleteImages, imageIndex)
						logger.Warn(fmt.Sprintf("Completed event missing PartialImageIndex, using oldest incomplete image index %d", imageIndex))
					}
				} else {
					// For partial chunks without PartialImageIndex, allocate a new unique index
					// Use maxImageIndex + 1 to ensure uniqueness
					imageIndex = maxImageIndex + 1
					// Mark this image as started (incomplete)
					incompleteImages[imageIndex] = true
				}
			}

			// Update maximum image index for NImages calculation
			if imageIndex > maxImageIndex {
				maxImageIndex = imageIndex
			}

			// Increment chunk index for this image
			if _, exists := imageChunkIndices[imageIndex]; !exists {
				imageChunkIndices[imageIndex] = 0
			} else {
				imageChunkIndices[imageIndex]++
			}
			chunkIndex := imageChunkIndices[imageIndex]
			// Build chunk with all OpenAI fields.
			// Per-event mapping -> "convertor" (Convertor) stream phase.
			convStart := time.Now()
			chunk := &schemas.BifrostImageGenerationStreamResponse{
				Type:         response.Type,
				Index:        imageIndex, // Which image (0-N)
				ChunkIndex:   chunkIndex, // Chunk order within this image (top-level)
				CreatedAt:    response.CreatedAt,
				Size:         response.Size,
				Quality:      response.Quality,
				Background:   response.Background,
				OutputFormat: response.OutputFormat,
				ExtraFields: schemas.BifrostResponseExtraFields{
					ChunkIndex: chunkIndex, // Chunk order within this image
					Latency:    time.Since(lastChunkTime).Milliseconds(),
				},
			}
			if postResponseConverter != nil {
				if converted := postResponseConverter(chunk); converted != nil {
					chunk = converted
				} else {
					logger.Warn("postResponseConverter returned nil; leaving chunk unmodified")
				}
			}
			schemas.AddStreamConvert(ctx, time.Since(convStart))

			// Only set PartialImageIndex for partial images, not for completed events
			if !isCompleted {
				chunk.PartialImageIndex = response.PartialImageIndex
			}
			// Set SequenceNumber if present
			if response.SequenceNumber != nil {
				chunk.SequenceNumber = *response.SequenceNumber
			}
			lastChunkTime = time.Now()

			// Copy b64_json if present
			if response.B64JSON != nil {
				chunk.B64JSON = *response.B64JSON
			}

			// Set raw response on every chunk if enabled
			if sendBackRawResponse {
				chunk.ExtraFields.RawResponse = jsonData
			}

			if isCompleted {
				if response.Usage != nil && maxImageIndex >= 0 {
					if response.Usage.OutputTokensDetails == nil {
						response.Usage.OutputTokensDetails = &schemas.ImageTokenDetails{}
					}
					if response.Usage.OutputTokensDetails.NImages == 0 {
						response.Usage.OutputTokensDetails.NImages = maxImageIndex + 1
					}
				}
				chunk.Usage = response.Usage
				// For completed chunk, use total latency from start
				chunk.ExtraFields.Latency = time.Since(startTime).Milliseconds()
				chunk.BackfillParams(&schemas.BifrostRequest{
					ImageEditRequest: request,
				})
				ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
			}

			providerUtils.ProcessAndSendResponse(ctx, postHookRunner,
				providerUtils.GetBifrostResponseForStreamResponse(nil, nil, nil, nil, nil, chunk),
				responseChan, postHookSpanFinalizer)

			if isCompleted {
				return
			}
		}

		// The loop returns on image_edit.completed, so falling out means the body
		// ended early — a plain io.EOF that cannot be told from a healthy close.
		// Without this the caller keeps only the partial images and never learns the
		// final one is missing. No raw request is attached: this endpoint sends
		// multipart form data, not JSON.
		if ended, _ := ctx.Value(schemas.BifrostContextKeyStreamEndIndicator).(bool); !ended && !providerUtils.SSEStreamEndedOnMarker(sseReader) {
			providerUtils.SendStreamTruncatedError(ctx, postHookRunner, responseChan, logger, postHookSpanFinalizer, nil)
		}
	}()

	return responseChan, nil
}

// ImageVariation performs an image variation request to openai's images api.
func (provider *OpenAIProvider) ImageVariation(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostImageVariationRequest) (*schemas.BifrostImageGenerationResponse, *schemas.BifrostError) {
	if err := providerUtils.CheckOperationAllowed(schemas.OpenAI, provider.customProviderConfig, schemas.ImageVariationRequest); err != nil {
		return nil, err
	}
	key, keyErr := provider.resolveKey(ctx, key)
	if keyErr != nil {
		return nil, keyErr
	}

	response, err := HandleOpenAIImageVariationRequest(
		ctx,
		provider.client,
		provider.buildRequestURL(ctx, "/v1/images/variations", schemas.ImageVariationRequest),
		request,
		key,
		provider.networkConfig.ExtraHeaders,
		false,
		providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse),
		provider.GetProviderKey(),
		provider.logger,
	)
	return response, err
}

// ImageVariation performs an image variation request
// HandleOpenAIImageVariationRequest handles image variation requests for OpenAI-compatible providers
func HandleOpenAIImageVariationRequest(
	ctx *schemas.BifrostContext,
	client *fasthttp.Client,
	url string,
	request *schemas.BifrostImageVariationRequest,
	key schemas.Key,
	extraHeaders map[string]schemas.SecretVar,
	sendBackRawRequest bool,
	sendBackRawResponse bool,
	providerName schemas.ModelProvider,
	logger schemas.Logger,
) (*schemas.BifrostImageGenerationResponse, *schemas.BifrostError) {
	// Large payload passthrough: stream multipart body directly without parsing
	if lpResult, lpErr, handled := handleOpenAILargePayloadPassthrough(ctx, client, url, BearerAuthHeader(key), extraHeaders, providerName, logger); handled {
		if lpErr != nil {
			return nil, lpErr
		}
		if len(lpResult.ResponseBody) > 0 {
			response := &schemas.BifrostImageGenerationResponse{}
			if err := sonic.Unmarshal(lpResult.ResponseBody, response); err != nil {
				return nil, providerUtils.NewBifrostOperationError(schemas.ErrProviderResponseUnmarshal, err)
			}
			response.ExtraFields = schemas.BifrostResponseExtraFields{Latency: lpResult.Latency}
			return response, nil
		}
		return &schemas.BifrostImageGenerationResponse{
			ExtraFields: schemas.BifrostResponseExtraFields{Latency: lpResult.Latency},
		}, nil
	}

	// Time the request conversion as the convertor phase.
	ct, ch := providerUtils.StartPhaseSpan(ctx, "convertor")
	openaiReq := ToOpenAIImageVariationRequest(request)
	if ct != nil {
		if openaiReq == nil {
			ct.EndSpan(ch, schemas.SpanStatusError, "failed to convert request to OpenAI format")
		} else {
			ct.EndSpan(ch, schemas.SpanStatusOk, "")
		}
	}
	if openaiReq == nil {
		return nil, providerUtils.NewBifrostOperationError("failed to convert request to OpenAI format", nil)
	}

	// Create request
	req := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseRequest(req)
	// resp lifecycle: managed by finalizeOpenAIResponse or released on error paths
	respOwned := true
	defer func() {
		if respOwned {
			fasthttp.ReleaseResponse(resp)
		}
	}()
	activeClient := providerUtils.PrepareResponseStreaming(ctx, client, resp)

	providerUtils.SetExtraHeaders(ctx, req, extraHeaders, nil)
	req.SetRequestURI(url)
	req.Header.SetMethod(http.MethodPost)

	if key.Value.GetValue() != "" {
		req.Header.Set("Authorization", "Bearer "+key.Value.GetValue())
	}

	// Create multipart form
	// Time the multipart encode as the request-marshal phase.
	mt, mh := providerUtils.StartPhaseSpan(ctx, "request-marshal")
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	if err := parseImageVariationFormDataBodyFromRequest(writer, openaiReq, providerName); err != nil {
		if mt != nil {
			mt.EndSpan(mh, schemas.SpanStatusError, "multipart encode failed")
		}
		return nil, err
	}
	if mt != nil {
		mt.EndSpan(mh, schemas.SpanStatusOk, "")
	}

	req.Header.SetContentType(writer.FormDataContentType())
	bodyData := body.Bytes()
	timedSetBody(ctx, req, bodyData)

	latency, bifrostErr, wait := providerUtils.MakeRequestWithContext(ctx, activeClient, req, resp)
	defer wait()
	if bifrostErr != nil {
		return nil, providerUtils.EnrichError(ctx, bifrostErr, nil, nil, sendBackRawRequest, sendBackRawResponse, latency)
	}
	// Extract provider response headers early so they're available on error paths too
	providerResponseHeaders := timedExtractResponseHeaders(ctx, resp)
	ctx.SetValue(schemas.BifrostContextKeyProviderResponseHeaders, providerResponseHeaders)

	if resp.StatusCode() != fasthttp.StatusOK {
		if readErr := providerUtils.MaterializeStreamErrorBody(ctx, resp); readErr != nil {
			return nil, providerUtils.EnrichError(ctx, readErr, nil, nil, sendBackRawRequest, sendBackRawResponse, latency)
		}
		return nil, providerUtils.EnrichError(ctx, ParseOpenAIError(resp), nil, nil, sendBackRawRequest, sendBackRawResponse, latency)
	}

	bodyBytes, lpResult, finalErr := finalizeOpenAIResponse(ctx, resp, latency, providerName, logger)
	respOwned = false // ownership transferred
	if finalErr != nil {
		return nil, finalErr
	}
	if lpResult != nil {
		return &schemas.BifrostImageGenerationResponse{
			ExtraFields: schemas.BifrostResponseExtraFields{Latency: lpResult.Latency},
		}, nil
	}

	response := &schemas.BifrostImageGenerationResponse{}
	_, rawResponse, bifrostErr := providerUtils.HandleProviderResponseCtx(ctx, bodyBytes, response, nil, false, sendBackRawResponse)
	if bifrostErr != nil {
		return nil, bifrostErr
	}
	response.ExtraFields.Latency = latency.Milliseconds()
	response.ExtraFields.ProviderResponseHeaders = providerResponseHeaders

	// Set raw response if enabled
	if sendBackRawResponse {
		response.ExtraFields.RawResponse = rawResponse
	}
	return response, nil
}

// UploadsFileSource marks OpenAIProvider as streaming BifrostFileUploadRequest.FileSource
// (schemas.FileSourceUploader), so Bifrost does not read the upload into memory first.
func (provider *OpenAIProvider) UploadsFileSource() {}

// FileUpload uploads a file to OpenAI.
func (provider *OpenAIProvider) FileUpload(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostFileUploadRequest) (*schemas.BifrostFileUploadResponse, *schemas.BifrostError) {
	if err := providerUtils.CheckOperationAllowed(schemas.OpenAI, provider.customProviderConfig, schemas.FileUploadRequest); err != nil {
		return nil, err
	}
	key, keyErr := provider.resolveKey(ctx, key)
	if keyErr != nil {
		return nil, keyErr
	}

	if len(request.File) == 0 && request.FileSource == nil {
		return nil, providerUtils.NewBifrostOperationError("file content is required", nil)
	}

	if request.Purpose == "" {
		return nil, providerUtils.NewBifrostOperationError("purpose is required", nil)
	}

	fields := []providerUtils.MultipartField{{Name: "purpose", Value: string(request.Purpose)}}
	if request.ExpiresAfter != nil {
		fields = append(fields,
			providerUtils.MultipartField{Name: "expires_after[anchor]", Value: request.ExpiresAfter.Anchor},
			providerUtils.MultipartField{Name: "expires_after[seconds]", Value: strconv.Itoa(request.ExpiresAfter.Seconds)},
		)
	}
	filename := request.Filename
	if filename == "" {
		filename = "file.jsonl"
	}

	// Create request
	req := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseRequest(req)
	defer fasthttp.ReleaseResponse(resp)

	// The file is streamed from its source while the request is written, never copied into a
	// buffer: uploads run to hundreds of MB. ReleaseRequest closes the body stream.
	upload, err := providerUtils.NewMultipartFileUpload(fields, "file", filename, providerUtils.FileUploadSource(request))
	if err != nil {
		return nil, providerUtils.NewBifrostOperationError("failed to build multipart upload body", err)
	}

	// Set headers
	providerUtils.SetExtraHeaders(ctx, req, provider.networkConfig.ExtraHeaders, nil)
	req.SetRequestURI(provider.buildRequestURL(ctx, "/v1/files", schemas.FileUploadRequest))
	req.Header.SetMethod(http.MethodPost)
	req.Header.SetContentType(upload.ContentType)

	if key.Value.GetValue() != "" {
		req.Header.Set("Authorization", "Bearer "+key.Value.GetValue())
	}

	req.SetBodyStream(upload.Body, upload.Size)

	// Make request
	latency, bifrostErr, wait := providerUtils.MakeRequestWithContext(ctx, provider.client, req, resp)
	defer wait()
	if bifrostErr != nil {
		return nil, bifrostErr
	}

	// Handle error response
	if resp.StatusCode() != fasthttp.StatusOK {
		provider.logger.Debug("error from %s provider: status %d", provider.GetProviderKey(), resp.StatusCode())
		return nil, providerUtils.SetErrorLatency(ParseOpenAIError(resp), latency)
	}

	body, err := providerUtils.CheckAndDecodeBody(resp)
	if err != nil {
		return nil, providerUtils.NewBifrostOperationError(schemas.ErrProviderResponseDecode, err)
	}

	var openAIResp OpenAIFileResponse
	sendBackRawRequest := providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest)
	sendBackRawResponse := providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse)
	rawRequest, rawResponse, bifrostErr := providerUtils.HandleProviderResponse(body, &openAIResp, nil, sendBackRawRequest, sendBackRawResponse)
	if bifrostErr != nil {
		return nil, bifrostErr
	}

	fileResponse := openAIResp.ToBifrostFileUploadResponse(latency, sendBackRawRequest, sendBackRawResponse, rawRequest, rawResponse)
	fileResponse.ExtraFields.ProviderResponseHeaders = providerUtils.ExtractProviderResponseHeaders(resp)
	return fileResponse, nil
}

// FileList lists files using serial pagination across keys.
// Exhausts all pages from one key before moving to the next.
func (provider *OpenAIProvider) FileList(ctx *schemas.BifrostContext, keys []schemas.Key, request *schemas.BifrostFileListRequest) (*schemas.BifrostFileListResponse, *schemas.BifrostError) {
	if err := providerUtils.CheckOperationAllowed(schemas.OpenAI, provider.customProviderConfig, schemas.FileListRequest); err != nil {
		return nil, err
	}

	providerName := provider.GetProviderKey()
	sendBackRawResponse := providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse)
	sendBackRawRequest := providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest)

	// Initialize serial pagination helper
	helper, err := providerUtils.NewSerialListHelper(keys, request.After, provider.logger, true)
	if err != nil {
		return nil, providerUtils.NewBifrostOperationError("invalid pagination cursor", err)
	}

	// Get current key to query
	key, nativeCursor, ok := helper.GetCurrentKey()
	if !ok {
		// All keys exhausted
		return &schemas.BifrostFileListResponse{
			Object:  "list",
			Data:    []schemas.FileObject{},
			HasMore: false,
		}, nil
	}
	// Resolve only the key the cursor selects: the cursor stores a position, so filtering
	// failed OAuth keys out first would shift every later key and misdirect saved cursors.
	key, keyErr := provider.resolveKey(ctx, key)
	if keyErr != nil {
		return nil, keyErr
	}

	// Create request
	req := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseRequest(req)
	defer fasthttp.ReleaseResponse(resp)

	// Build URL with query params
	requestURL := provider.buildRequestURL(ctx, "/v1/files", schemas.FileListRequest)
	values := url.Values{}
	if request.Purpose != "" {
		values.Set("purpose", string(request.Purpose))
	}
	if request.Limit > 0 {
		values.Set("limit", fmt.Sprintf("%d", request.Limit))
	}
	// Use native cursor from serial helper instead of request.After
	if nativeCursor != "" {
		values.Set("after", nativeCursor)
	}
	if request.Order != nil && *request.Order != "" {
		values.Set("order", *request.Order)
	}
	if encoded := values.Encode(); encoded != "" {
		requestURL += "?" + encoded
	}

	// Set headers
	providerUtils.SetExtraHeaders(ctx, req, provider.networkConfig.ExtraHeaders, nil)
	req.SetRequestURI(requestURL)
	req.Header.SetMethod(http.MethodGet)
	req.Header.SetContentType("application/json")

	if key.Value.GetValue() != "" {
		req.Header.Set("Authorization", "Bearer "+key.Value.GetValue())
	}

	// Make request
	latency, bifrostErr, wait := providerUtils.MakeRequestWithContext(ctx, provider.client, req, resp)
	defer wait()
	if bifrostErr != nil {
		return nil, bifrostErr
	}

	// Handle error response
	if resp.StatusCode() != fasthttp.StatusOK {
		provider.logger.Debug("error from %s provider: status %d", providerName, resp.StatusCode())
		return nil, providerUtils.SetErrorLatency(ParseOpenAIError(resp), latency)
	}

	body, decodeErr := providerUtils.CheckAndDecodeBody(resp)
	if decodeErr != nil {
		return nil, providerUtils.NewBifrostOperationError(schemas.ErrProviderResponseDecode, decodeErr)
	}

	var openAIResp OpenAIFileListResponse
	_, _, bifrostErr = providerUtils.HandleProviderResponse(body, &openAIResp, nil, sendBackRawRequest, sendBackRawResponse)
	if bifrostErr != nil {
		return nil, bifrostErr
	}

	// Convert files to Bifrost format
	files := make([]schemas.FileObject, 0, len(openAIResp.Data))
	var lastFileID string
	for _, file := range openAIResp.Data {
		files = append(files, schemas.FileObject{
			ID:            file.ID,
			Object:        file.Object,
			Bytes:         file.Bytes,
			CreatedAt:     file.CreatedAt,
			ExpiresAt:     file.ExpiresAt,
			Filename:      file.Filename,
			Purpose:       schemas.FilePurpose(file.Purpose),
			Status:        ToBifrostFileStatus(file.Status),
			StatusDetails: file.StatusDetails,
		})
		lastFileID = file.ID
	}

	// Build cursor for next request
	// OpenAI uses LastID as the cursor for pagination
	nextCursor, hasMore := helper.BuildNextCursor(openAIResp.HasMore, lastFileID)

	// Convert to Bifrost response
	bifrostResp := &schemas.BifrostFileListResponse{
		Object:  "list",
		Data:    files,
		HasMore: hasMore,
		ExtraFields: schemas.BifrostResponseExtraFields{
			Latency:                 latency.Milliseconds(),
			ProviderResponseHeaders: providerUtils.ExtractProviderResponseHeaders(resp),
		},
	}
	if nextCursor != "" {
		bifrostResp.After = &nextCursor
	}

	return bifrostResp, nil
}

// FileRetrieve retrieves file metadata from OpenAI by trying each key until found.
func (provider *OpenAIProvider) FileRetrieve(ctx *schemas.BifrostContext, keys []schemas.Key, request *schemas.BifrostFileRetrieveRequest) (*schemas.BifrostFileRetrieveResponse, *schemas.BifrostError) {
	if err := providerUtils.CheckOperationAllowed(schemas.OpenAI, provider.customProviderConfig, schemas.FileRetrieveRequest); err != nil {
		return nil, err
	}

	providerName := provider.GetProviderKey()

	if request.FileID == "" {
		return nil, providerUtils.NewBifrostOperationError("file_id is required", nil)
	}
	escapedFileID, idErr := providerUtils.EscapeResourceID(request.FileID, "file_id")
	if idErr != nil {
		return nil, idErr
	}

	sendBackRawRequest := providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest)
	sendBackRawResponse := providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse)

	var lastErr *schemas.BifrostError
	for _, key := range keys {
		// Minted only when the loop reaches it, so a working earlier key never waits on this
		// key's token endpoint; a mint failure is this key's error and the next key is tried.
		key, keyErr := provider.resolveKey(ctx, key)
		if keyErr != nil {
			lastErr = keyErr
			continue
		}
		// Create request
		req := fasthttp.AcquireRequest()
		resp := fasthttp.AcquireResponse()

		// Set headers
		providerUtils.SetExtraHeaders(ctx, req, provider.networkConfig.ExtraHeaders, nil)
		req.SetRequestURI(provider.networkConfig.BaseURL + "/v1/files/" + escapedFileID)
		req.Header.SetMethod(http.MethodGet)
		req.Header.SetContentType("application/json")

		if key.Value.GetValue() != "" {
			req.Header.Set("Authorization", "Bearer "+key.Value.GetValue())
		}

		// Make request
		latency, bifrostErr, wait := providerUtils.MakeRequestWithContext(ctx, provider.client, req, resp)
		wait()
		if bifrostErr != nil {
			fasthttp.ReleaseRequest(req)
			fasthttp.ReleaseResponse(resp)
			lastErr = bifrostErr
			continue
		}

		// Handle error response
		if resp.StatusCode() != fasthttp.StatusOK {
			provider.logger.Debug("error from %s provider: status %d", providerName, resp.StatusCode())
			lastErr = ParseOpenAIError(resp)
			fasthttp.ReleaseRequest(req)
			fasthttp.ReleaseResponse(resp)
			continue
		}

		body, err := providerUtils.CheckAndDecodeBody(resp)
		if err != nil {
			fasthttp.ReleaseRequest(req)
			fasthttp.ReleaseResponse(resp)
			lastErr = providerUtils.NewBifrostOperationError(schemas.ErrProviderResponseDecode, err)
			continue
		}

		var openAIResp OpenAIFileResponse
		rawRequest, rawResponse, bifrostErr := providerUtils.HandleProviderResponse(body, &openAIResp, nil, sendBackRawRequest, sendBackRawResponse)
		if bifrostErr != nil {
			fasthttp.ReleaseRequest(req)
			fasthttp.ReleaseResponse(resp)
			lastErr = bifrostErr
			continue
		}

		fasthttp.ReleaseRequest(req)
		fasthttp.ReleaseResponse(resp)

		return openAIResp.ToBifrostFileRetrieveResponse(providerName, latency, sendBackRawRequest, sendBackRawResponse, rawRequest, rawResponse), nil
	}

	return nil, lastErr
}

// FileDelete deletes a file from OpenAI by trying each key until successful.
func (provider *OpenAIProvider) FileDelete(ctx *schemas.BifrostContext, keys []schemas.Key, request *schemas.BifrostFileDeleteRequest) (*schemas.BifrostFileDeleteResponse, *schemas.BifrostError) {
	if err := providerUtils.CheckOperationAllowed(schemas.OpenAI, provider.customProviderConfig, schemas.FileDeleteRequest); err != nil {
		return nil, err
	}

	providerName := provider.GetProviderKey()

	if request.FileID == "" {
		return nil, providerUtils.NewBifrostOperationError("file_id is required", nil)
	}
	escapedFileID, idErr := providerUtils.EscapeResourceID(request.FileID, "file_id")
	if idErr != nil {
		return nil, idErr
	}

	sendBackRawRequest := providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest)
	sendBackRawResponse := providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse)

	var lastErr *schemas.BifrostError
	for _, key := range keys {
		// Minted only when the loop reaches it, so a working earlier key never waits on this
		// key's token endpoint; a mint failure is this key's error and the next key is tried.
		key, keyErr := provider.resolveKey(ctx, key)
		if keyErr != nil {
			lastErr = keyErr
			continue
		}
		// Create request
		req := fasthttp.AcquireRequest()
		resp := fasthttp.AcquireResponse()

		// Set headers
		providerUtils.SetExtraHeaders(ctx, req, provider.networkConfig.ExtraHeaders, nil)
		req.SetRequestURI(provider.networkConfig.BaseURL + "/v1/files/" + escapedFileID)
		req.Header.SetMethod(http.MethodDelete)
		req.Header.SetContentType("application/json")

		if key.Value.GetValue() != "" {
			req.Header.Set("Authorization", "Bearer "+key.Value.GetValue())
		}

		// Make request
		latency, bifrostErr, wait := providerUtils.MakeRequestWithContext(ctx, provider.client, req, resp)
		wait()
		if bifrostErr != nil {
			fasthttp.ReleaseRequest(req)
			fasthttp.ReleaseResponse(resp)
			lastErr = bifrostErr
			continue
		}

		// Handle error response
		if resp.StatusCode() != fasthttp.StatusOK {
			provider.logger.Debug("error from %s provider: status %d", providerName, resp.StatusCode())
			lastErr = ParseOpenAIError(resp)
			fasthttp.ReleaseRequest(req)
			fasthttp.ReleaseResponse(resp)
			continue
		}

		body, err := providerUtils.CheckAndDecodeBody(resp)
		if err != nil {
			fasthttp.ReleaseRequest(req)
			fasthttp.ReleaseResponse(resp)
			lastErr = providerUtils.NewBifrostOperationError(schemas.ErrProviderResponseDecode, err)
			continue
		}

		var openAIResp OpenAIFileDeleteResponse
		rawRequest, rawResponse, bifrostErr := providerUtils.HandleProviderResponse(body, &openAIResp, nil, sendBackRawRequest, sendBackRawResponse)
		if bifrostErr != nil {
			fasthttp.ReleaseRequest(req)
			fasthttp.ReleaseResponse(resp)
			lastErr = bifrostErr
			continue
		}

		fasthttp.ReleaseRequest(req)
		fasthttp.ReleaseResponse(resp)

		result := &schemas.BifrostFileDeleteResponse{
			ID:      openAIResp.ID,
			Object:  openAIResp.Object,
			Deleted: openAIResp.Deleted,
			ExtraFields: schemas.BifrostResponseExtraFields{
				Latency: latency.Milliseconds(),
			},
		}

		if sendBackRawRequest {
			result.ExtraFields.RawRequest = rawRequest
		}

		if sendBackRawResponse {
			result.ExtraFields.RawResponse = rawResponse
		}

		return result, nil
	}

	return nil, lastErr
}

// FileContent downloads file content from OpenAI by trying each key until found.
func (provider *OpenAIProvider) FileContent(ctx *schemas.BifrostContext, keys []schemas.Key, request *schemas.BifrostFileContentRequest) (*schemas.BifrostFileContentResponse, *schemas.BifrostError) {
	if err := providerUtils.CheckOperationAllowed(schemas.OpenAI, provider.customProviderConfig, schemas.FileContentRequest); err != nil {
		return nil, err
	}

	providerName := provider.GetProviderKey()

	if request.FileID == "" {
		return nil, providerUtils.NewBifrostOperationError("file_id is required", nil)
	}
	escapedFileID, idErr := providerUtils.EscapeResourceID(request.FileID, "file_id")
	if idErr != nil {
		return nil, idErr
	}

	var lastErr *schemas.BifrostError
	for _, key := range keys {
		// Minted only when the loop reaches it, so a working earlier key never waits on this
		// key's token endpoint; a mint failure is this key's error and the next key is tried.
		key, keyErr := provider.resolveKey(ctx, key)
		if keyErr != nil {
			lastErr = keyErr
			continue
		}
		// Create request
		req := fasthttp.AcquireRequest()
		resp := fasthttp.AcquireResponse()

		// Set headers
		providerUtils.SetExtraHeaders(ctx, req, provider.networkConfig.ExtraHeaders, nil)
		req.SetRequestURI(provider.networkConfig.BaseURL + "/v1/files/" + escapedFileID + "/content")
		req.Header.SetMethod(http.MethodGet)

		if key.Value.GetValue() != "" {
			req.Header.Set("Authorization", "Bearer "+key.Value.GetValue())
		}

		// Make request
		latency, bifrostErr, wait := providerUtils.MakeRequestWithContext(ctx, provider.client, req, resp)
		wait()
		if bifrostErr != nil {
			fasthttp.ReleaseRequest(req)
			fasthttp.ReleaseResponse(resp)
			lastErr = bifrostErr
			continue
		}

		// Handle error response
		if resp.StatusCode() != fasthttp.StatusOK {
			provider.logger.Debug("error from %s provider: status %d", providerName, resp.StatusCode())
			lastErr = ParseOpenAIError(resp)
			fasthttp.ReleaseRequest(req)
			fasthttp.ReleaseResponse(resp)
			continue
		}

		body, err := providerUtils.CheckAndDecodeBody(resp)
		if err != nil {
			fasthttp.ReleaseRequest(req)
			fasthttp.ReleaseResponse(resp)
			lastErr = providerUtils.NewBifrostOperationError(schemas.ErrProviderResponseDecode, err)
			continue
		}

		// Get content type from response
		contentType := string(resp.Header.ContentType())
		if contentType == "" {
			contentType = "application/octet-stream"
		}
		content := append([]byte(nil), body...)

		fasthttp.ReleaseRequest(req)
		fasthttp.ReleaseResponse(resp)

		return &schemas.BifrostFileContentResponse{
			FileID:      request.FileID,
			Content:     content,
			ContentType: contentType,
			ExtraFields: schemas.BifrostResponseExtraFields{
				Latency: latency.Milliseconds(),
			},
		}, nil
	}

	return nil, lastErr
}

// VideoEdit edits an existing video via the OpenAI API.
func (provider *OpenAIProvider) VideoEdit(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostVideoEditRequest) (*schemas.BifrostVideoEditResponse, *schemas.BifrostError) {
	if err := providerUtils.CheckOperationAllowed(schemas.OpenAI, provider.customProviderConfig, schemas.VideoEditRequest); err != nil {
		return nil, err
	}
	key, keyErr := provider.resolveKey(ctx, key)
	if keyErr != nil {
		return nil, keyErr
	}

	return HandleOpenAIVideoEditRequest(
		ctx,
		provider.client,
		provider.buildRequestURL(ctx, "/v1/videos/edits", schemas.VideoEditRequest),
		request,
		key,
		provider.networkConfig.ExtraHeaders,
		nil, // OpenAI uses Bearer from key
		provider.GetProviderKey(),
		providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest),
		providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse),
		provider.logger,
	)
}

// VideoRemix remixes an existing video from the OpenAI provider.
func (provider *OpenAIProvider) VideoRemix(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostVideoRemixRequest) (*schemas.BifrostVideoGenerationResponse, *schemas.BifrostError) {
	if err := providerUtils.CheckOperationAllowed(schemas.OpenAI, provider.customProviderConfig, schemas.VideoRemixRequest); err != nil {
		return nil, err
	}
	key, keyErr := provider.resolveKey(ctx, key)
	if keyErr != nil {
		return nil, keyErr
	}

	providerName := provider.GetProviderKey()

	if request.ID == "" {
		return nil, providerUtils.NewBifrostOperationError("video_id is required", nil)
	}
	if request.Input == nil || request.Input.Prompt == "" {
		return nil, providerUtils.NewBifrostOperationError("prompt is required", nil)
	}

	jsonData, bifrostErr := providerUtils.CheckContextAndGetRequestBody(
		ctx,
		request,
		func() (*OpenAIVideoRemixRequest, error) {
			return ToOpenAIVideoRemixRequest(request)
		})
	if bifrostErr != nil {
		return nil, bifrostErr
	}

	videoID := providerUtils.StripVideoIDProviderSuffix(request.ID, providerName)
	escapedVideoID, idErr := providerUtils.EscapeResourceID(videoID, "video_id")
	if idErr != nil {
		return nil, idErr
	}

	sendBackRawResponse := providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse)
	sendBackRawRequest := providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest)

	// Create request
	req := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseRequest(req)
	defer fasthttp.ReleaseResponse(resp)

	// Set headers
	providerUtils.SetExtraHeaders(ctx, req, provider.networkConfig.ExtraHeaders, nil)
	req.SetRequestURI(provider.buildRequestURL(ctx, "/v1/videos/"+escapedVideoID+"/remix", schemas.VideoRemixRequest))
	req.Header.SetMethod(http.MethodPost)
	req.Header.SetContentType("application/json")

	if key.Value.GetValue() != "" {
		req.Header.Set("Authorization", "Bearer "+key.Value.GetValue())
	}

	req.SetBody(jsonData)

	// Make request
	latency, bifrostErr, wait := providerUtils.MakeRequestWithContext(ctx, provider.client, req, resp)
	defer wait()
	if bifrostErr != nil {
		return nil, bifrostErr
	}

	// Handle error response
	if resp.StatusCode() != fasthttp.StatusOK {
		provider.logger.Debug("error from %s provider: status %d", providerName, resp.StatusCode())
		return nil, providerUtils.SetErrorLatency(ParseOpenAIError(resp), latency)
	}

	body, err := providerUtils.CheckAndDecodeBody(resp)
	if err != nil {
		return nil, providerUtils.EnrichError(ctx, providerUtils.NewBifrostOperationError(schemas.ErrProviderResponseDecode, err), jsonData, nil, sendBackRawRequest, sendBackRawResponse, latency)
	}

	// Parse OpenAI's video response
	response := &schemas.BifrostVideoGenerationResponse{}
	rawRequest, rawResponse, bifrostErr := providerUtils.HandleProviderResponse(body, response, jsonData, sendBackRawRequest, sendBackRawResponse)
	if bifrostErr != nil {
		return nil, bifrostErr
	}
	if response.ID != "" {
		response.ID = providerUtils.AddVideoIDProviderSuffix(response.ID, providerName)
	}
	if response.RemixedFromVideoID != nil && *response.RemixedFromVideoID != "" {
		remixID := providerUtils.AddVideoIDProviderSuffix(*response.RemixedFromVideoID, providerName)
		response.RemixedFromVideoID = &remixID
	}

	response.ExtraFields = schemas.BifrostResponseExtraFields{
		Latency: latency.Milliseconds(),
	}

	if sendBackRawResponse {
		response.ExtraFields.RawResponse = rawResponse
	}
	if sendBackRawRequest {
		response.ExtraFields.RawRequest = rawRequest
	}

	return response, nil
}

// BatchCreate creates a new batch job.
func (provider *OpenAIProvider) BatchCreate(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostBatchCreateRequest) (*schemas.BifrostBatchCreateResponse, *schemas.BifrostError) {
	if err := providerUtils.CheckOperationAllowed(schemas.OpenAI, provider.customProviderConfig, schemas.BatchCreateRequest); err != nil {
		return nil, err
	}
	key, keyErr := provider.resolveKey(ctx, key)
	if keyErr != nil {
		return nil, keyErr
	}

	inputFileID := request.InputFileID

	// If no file_id provided but inline requests are available, upload them first
	if inputFileID == "" && len(request.Requests) > 0 {
		// Convert inline requests to JSONL format
		jsonlData, err := ConvertRequestsToJSONL(request.Requests)
		if err != nil {
			return nil, providerUtils.NewBifrostOperationError("failed to convert requests to JSONL", err)
		}

		// Upload the file with purpose "batch"
		uploadResp, bifrostErr := provider.FileUpload(ctx, key, &schemas.BifrostFileUploadRequest{
			Provider: schemas.OpenAI,
			File:     jsonlData,
			Filename: "batch_requests.jsonl",
			Purpose:  "batch",
		})
		if bifrostErr != nil {
			return nil, bifrostErr
		}

		inputFileID = uploadResp.ID
	}

	// Validate that we have a file ID (either provided or uploaded)
	if inputFileID == "" {
		return nil, providerUtils.NewBifrostOperationError("either input_file_id or requests array is required for OpenAI batch API", nil)
	}

	// Validate that we have an endpoint
	if request.Endpoint == "" {
		return nil, providerUtils.NewBifrostOperationError("endpoint is required for OpenAI batch API", nil)
	}

	// Create request
	req := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseRequest(req)
	defer fasthttp.ReleaseResponse(resp)

	// Set headers
	providerUtils.SetExtraHeaders(ctx, req, provider.networkConfig.ExtraHeaders, nil)
	req.SetRequestURI(provider.buildRequestURL(ctx, "/v1/batches", schemas.BatchCreateRequest))
	req.Header.SetMethod(http.MethodPost)
	req.Header.SetContentType("application/json")

	if key.Value.GetValue() != "" {
		req.Header.Set("Authorization", "Bearer "+key.Value.GetValue())
	}

	// Build request body
	openAIReq := &OpenAIBatchRequest{
		InputFileID:        schemas.Ptr(inputFileID),
		Endpoint:           string(request.Endpoint),
		CompletionWindow:   request.CompletionWindow,
		Metadata:           request.Metadata,
		OutputExpiresAfter: request.OutputExpiresAfter,
	}

	// Set default completion window if not provided
	if openAIReq.CompletionWindow == "" {
		openAIReq.CompletionWindow = "24h"
	}

	jsonData, err := providerUtils.MarshalSorted(openAIReq)
	if err != nil {
		return nil, providerUtils.NewBifrostOperationError(schemas.ErrProviderRequestMarshal, err)
	}
	req.SetBody(jsonData)

	sendBackRawRequest := providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest)
	sendBackRawResponse := providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse)

	// Make request
	latency, bifrostErr, wait := providerUtils.MakeRequestWithContext(ctx, provider.client, req, resp)
	defer wait()
	if bifrostErr != nil {
		return nil, providerUtils.EnrichError(ctx, bifrostErr, jsonData, nil, sendBackRawRequest, sendBackRawResponse, latency)
	}

	// Handle error response
	if resp.StatusCode() != fasthttp.StatusOK {
		return nil, providerUtils.EnrichError(ctx, ParseOpenAIError(resp), jsonData, nil, sendBackRawRequest, sendBackRawResponse, latency)
	}

	body, err := providerUtils.CheckAndDecodeBody(resp)
	if err != nil {
		return nil, providerUtils.EnrichError(ctx, providerUtils.NewBifrostOperationError(schemas.ErrProviderResponseDecode, err), jsonData, nil, sendBackRawRequest, sendBackRawResponse, latency)
	}

	var openAIResp OpenAIBatchResponse
	rawRequest, rawResponse, bifrostErr := providerUtils.HandleProviderResponse(body, &openAIResp, jsonData, sendBackRawRequest, sendBackRawResponse)
	if bifrostErr != nil {
		return nil, providerUtils.EnrichError(ctx, bifrostErr, jsonData, body, sendBackRawRequest, sendBackRawResponse, latency)
	}

	return openAIResp.ToBifrostBatchCreateResponse(latency, sendBackRawRequest, sendBackRawResponse, rawRequest, rawResponse), nil
}

// BatchList lists batch jobs using serial pagination across keys.
// Exhausts all pages from one key before moving to the next.
func (provider *OpenAIProvider) BatchList(ctx *schemas.BifrostContext, keys []schemas.Key, request *schemas.BifrostBatchListRequest) (*schemas.BifrostBatchListResponse, *schemas.BifrostError) {
	if err := providerUtils.CheckOperationAllowed(schemas.OpenAI, provider.customProviderConfig, schemas.BatchListRequest); err != nil {
		return nil, err
	}

	sendBackRawRequest := providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest)
	sendBackRawResponse := providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse)

	// Initialize serial pagination helper
	helper, err := providerUtils.NewSerialListHelper(keys, request.After, provider.logger, true)
	if err != nil {
		return nil, providerUtils.NewBifrostOperationError("invalid pagination cursor", err)
	}

	// Get current key to query
	key, nativeCursor, ok := helper.GetCurrentKey()
	if !ok {
		// All keys exhausted
		return &schemas.BifrostBatchListResponse{
			Object:  "list",
			Data:    []schemas.BifrostBatchRetrieveResponse{},
			HasMore: false,
		}, nil
	}
	// Resolve only the key the cursor selects: the cursor stores a position, so filtering
	// failed OAuth keys out first would shift every later key and misdirect saved cursors.
	key, keyErr := provider.resolveKey(ctx, key)
	if keyErr != nil {
		return nil, keyErr
	}

	// Create request
	req := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseRequest(req)
	defer fasthttp.ReleaseResponse(resp)

	// Build URL with query params
	baseURL := provider.buildRequestURL(ctx, "/v1/batches", schemas.BatchListRequest)
	values := url.Values{}
	if request.Limit > 0 {
		values.Set("limit", fmt.Sprintf("%d", request.Limit))
	}
	// Use native cursor from serial helper instead of request.After
	if nativeCursor != "" {
		values.Set("after", nativeCursor)
	}
	requestURL := baseURL
	if encodedValues := values.Encode(); encodedValues != "" {
		requestURL += "?" + encodedValues
	}

	// Set headers
	providerUtils.SetExtraHeaders(ctx, req, provider.networkConfig.ExtraHeaders, nil)
	req.SetRequestURI(requestURL)
	req.Header.SetMethod(http.MethodGet)
	req.Header.SetContentType("application/json")

	if key.Value.GetValue() != "" {
		req.Header.Set("Authorization", "Bearer "+key.Value.GetValue())
	}

	// Make request
	latency, bifrostErr, wait := providerUtils.MakeRequestWithContext(ctx, provider.client, req, resp)
	defer wait()
	if bifrostErr != nil {
		return nil, bifrostErr
	}

	// Handle error response
	if resp.StatusCode() != fasthttp.StatusOK {
		return nil, providerUtils.SetErrorLatency(ParseOpenAIError(resp), latency)
	}

	body, decodeErr := providerUtils.CheckAndDecodeBody(resp)
	if decodeErr != nil {
		return nil, providerUtils.NewBifrostOperationError(schemas.ErrProviderResponseDecode, decodeErr)
	}

	var openAIResp OpenAIBatchListResponse
	rawRequest, rawResponse, bifrostErr := providerUtils.HandleProviderResponse(body, &openAIResp, nil, sendBackRawRequest, sendBackRawResponse)
	if bifrostErr != nil {
		return nil, bifrostErr
	}

	// Convert batches to Bifrost format
	batches := make([]schemas.BifrostBatchRetrieveResponse, 0, len(openAIResp.Data))
	var lastBatchID string
	for _, batch := range openAIResp.Data {
		batches = append(batches, *batch.ToBifrostBatchRetrieveResponse(latency, sendBackRawRequest, sendBackRawResponse, rawRequest, rawResponse))
		lastBatchID = batch.ID
	}

	// Build cursor for next request
	// OpenAI uses LastID as the cursor for pagination
	nextCursor, hasMore := helper.BuildNextCursor(openAIResp.HasMore, lastBatchID)

	// Convert to Bifrost response
	bifrostResp := &schemas.BifrostBatchListResponse{
		Object:  "list",
		Data:    batches,
		HasMore: hasMore,
		ExtraFields: schemas.BifrostResponseExtraFields{
			Latency: latency.Milliseconds(),
		},
	}
	if nextCursor != "" {
		bifrostResp.NextCursor = &nextCursor
	}

	return bifrostResp, nil
}

// BatchRetrieve retrieves a specific batch job by trying each key until found.
func (provider *OpenAIProvider) BatchRetrieve(ctx *schemas.BifrostContext, keys []schemas.Key, request *schemas.BifrostBatchRetrieveRequest) (*schemas.BifrostBatchRetrieveResponse, *schemas.BifrostError) {
	if err := providerUtils.CheckOperationAllowed(schemas.OpenAI, provider.customProviderConfig, schemas.BatchRetrieveRequest); err != nil {
		return nil, err
	}

	if request.BatchID == "" {
		return nil, providerUtils.NewBifrostOperationError("batch_id is required", nil)
	}
	escapedBatchID, idErr := providerUtils.EscapeResourceID(request.BatchID, "batch_id")
	if idErr != nil {
		return nil, idErr
	}

	sendBackRawRequest := providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest)
	sendBackRawResponse := providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse)

	var lastErr *schemas.BifrostError
	for _, key := range keys {
		// Minted only when the loop reaches it, so a working earlier key never waits on this
		// key's token endpoint; a mint failure is this key's error and the next key is tried.
		key, keyErr := provider.resolveKey(ctx, key)
		if keyErr != nil {
			lastErr = keyErr
			continue
		}
		// Create request
		req := fasthttp.AcquireRequest()
		resp := fasthttp.AcquireResponse()

		// Set headers
		providerUtils.SetExtraHeaders(ctx, req, provider.networkConfig.ExtraHeaders, nil)
		req.SetRequestURI(provider.networkConfig.BaseURL + "/v1/batches/" + escapedBatchID)
		req.Header.SetMethod(http.MethodGet)
		req.Header.SetContentType("application/json")

		if key.Value.GetValue() != "" {
			req.Header.Set("Authorization", "Bearer "+key.Value.GetValue())
		}

		// Make request
		latency, bifrostErr, wait := providerUtils.MakeRequestWithContext(ctx, provider.client, req, resp)
		wait()
		if bifrostErr != nil {
			fasthttp.ReleaseRequest(req)
			fasthttp.ReleaseResponse(resp)
			lastErr = bifrostErr
			continue
		}

		// Handle error response
		if resp.StatusCode() != fasthttp.StatusOK {
			lastErr = ParseOpenAIError(resp)
			fasthttp.ReleaseRequest(req)
			fasthttp.ReleaseResponse(resp)
			continue
		}

		body, err := providerUtils.CheckAndDecodeBody(resp)
		if err != nil {
			fasthttp.ReleaseRequest(req)
			fasthttp.ReleaseResponse(resp)
			lastErr = providerUtils.NewBifrostOperationError(schemas.ErrProviderResponseDecode, err)
			continue
		}

		var openAIResp OpenAIBatchResponse
		rawRequest, rawResponse, bifrostErr := providerUtils.HandleProviderResponse(body, &openAIResp, nil, sendBackRawRequest, sendBackRawResponse)
		if bifrostErr != nil {
			fasthttp.ReleaseRequest(req)
			fasthttp.ReleaseResponse(resp)
			lastErr = bifrostErr
			continue
		}

		fasthttp.ReleaseRequest(req)
		fasthttp.ReleaseResponse(resp)

		result := openAIResp.ToBifrostBatchRetrieveResponse(latency, sendBackRawRequest, sendBackRawResponse, rawRequest, rawResponse)
		return result, nil
	}

	return nil, lastErr
}

// BatchCancel cancels a batch job by trying each key until successful.
func (provider *OpenAIProvider) BatchCancel(ctx *schemas.BifrostContext, keys []schemas.Key, request *schemas.BifrostBatchCancelRequest) (*schemas.BifrostBatchCancelResponse, *schemas.BifrostError) {
	if err := providerUtils.CheckOperationAllowed(schemas.OpenAI, provider.customProviderConfig, schemas.BatchCancelRequest); err != nil {
		return nil, err
	}

	if request.BatchID == "" {
		return nil, providerUtils.NewBifrostOperationError("batch_id is required", nil)
	}
	escapedBatchID, idErr := providerUtils.EscapeResourceID(request.BatchID, "batch_id")
	if idErr != nil {
		return nil, idErr
	}

	sendBackRawRequest := providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest)
	sendBackRawResponse := providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse)

	var lastErr *schemas.BifrostError
	for _, key := range keys {
		// Minted only when the loop reaches it, so a working earlier key never waits on this
		// key's token endpoint; a mint failure is this key's error and the next key is tried.
		key, keyErr := provider.resolveKey(ctx, key)
		if keyErr != nil {
			lastErr = keyErr
			continue
		}
		// Create request
		req := fasthttp.AcquireRequest()
		resp := fasthttp.AcquireResponse()

		// Set headers
		providerUtils.SetExtraHeaders(ctx, req, provider.networkConfig.ExtraHeaders, nil)
		req.SetRequestURI(provider.networkConfig.BaseURL + "/v1/batches/" + escapedBatchID + "/cancel")
		req.Header.SetMethod(http.MethodPost)
		req.Header.SetContentType("application/json")

		if key.Value.GetValue() != "" {
			req.Header.Set("Authorization", "Bearer "+key.Value.GetValue())
		}

		// Make request
		latency, bifrostErr, wait := providerUtils.MakeRequestWithContext(ctx, provider.client, req, resp)
		wait()
		if bifrostErr != nil {
			fasthttp.ReleaseRequest(req)
			fasthttp.ReleaseResponse(resp)
			lastErr = bifrostErr
			continue
		}

		// Handle error response
		if resp.StatusCode() != fasthttp.StatusOK {
			lastErr = ParseOpenAIError(resp)
			fasthttp.ReleaseRequest(req)
			fasthttp.ReleaseResponse(resp)
			continue
		}

		body, err := providerUtils.CheckAndDecodeBody(resp)
		if err != nil {
			fasthttp.ReleaseRequest(req)
			fasthttp.ReleaseResponse(resp)
			lastErr = providerUtils.NewBifrostOperationError(schemas.ErrProviderResponseDecode, err)
			continue
		}

		var openAIResp OpenAIBatchResponse
		rawRequest, rawResponse, bifrostErr := providerUtils.HandleProviderResponse(body, &openAIResp, nil, sendBackRawRequest, sendBackRawResponse)
		if bifrostErr != nil {
			fasthttp.ReleaseRequest(req)
			fasthttp.ReleaseResponse(resp)
			lastErr = bifrostErr
			continue
		}

		fasthttp.ReleaseRequest(req)
		fasthttp.ReleaseResponse(resp)

		result := &schemas.BifrostBatchCancelResponse{
			ID:           openAIResp.ID,
			Object:       openAIResp.Object,
			Status:       ToBifrostBatchStatus(openAIResp.Status),
			CancellingAt: openAIResp.CancellingAt,
			CancelledAt:  openAIResp.CancelledAt,
			ExtraFields: schemas.BifrostResponseExtraFields{
				Latency: latency.Milliseconds(),
			},
		}

		if openAIResp.RequestCounts != nil {
			result.RequestCounts = schemas.BatchRequestCounts{
				Total:     openAIResp.RequestCounts.Total,
				Completed: openAIResp.RequestCounts.Completed,
				Failed:    openAIResp.RequestCounts.Failed,
			}
		}

		if sendBackRawRequest {
			result.ExtraFields.RawRequest = rawRequest
		}

		if sendBackRawResponse {
			result.ExtraFields.RawResponse = rawResponse
		}

		return result, nil
	}

	return nil, lastErr
}

// BatchDelete is not supported by the OpenAI provider.
func (provider *OpenAIProvider) BatchDelete(ctx *schemas.BifrostContext, keys []schemas.Key, request *schemas.BifrostBatchDeleteRequest) (*schemas.BifrostBatchDeleteResponse, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.BatchDeleteRequest, provider.GetProviderKey())
}

// BatchResults retrieves batch results by trying each key until successful.
// Note: For OpenAI, batch results are obtained by downloading the output_file_id.
// This method returns the file content parsed as batch results.
func (provider *OpenAIProvider) BatchResults(ctx *schemas.BifrostContext, keys []schemas.Key, request *schemas.BifrostBatchResultsRequest) (*schemas.BifrostBatchResultsResponse, *schemas.BifrostError) {
	if err := providerUtils.CheckOperationAllowed(schemas.OpenAI, provider.customProviderConfig, schemas.BatchResultsRequest); err != nil {
		return nil, err
	}

	if request.BatchID == "" {
		return nil, providerUtils.NewBifrostOperationError("batch_id is required", nil)
	}

	// First, retrieve the batch to get the output_file_id (this already iterates over keys)
	batchResp, bifrostErr := provider.BatchRetrieve(ctx, keys, &schemas.BifrostBatchRetrieveRequest{
		Provider: request.Provider,
		BatchID:  request.BatchID,
	})
	if bifrostErr != nil {
		return nil, bifrostErr
	}

	if batchResp.OutputFileID == nil || *batchResp.OutputFileID == "" {
		return nil, providerUtils.NewBifrostOperationError("batch results not available: output_file_id is empty (batch may not be completed)", nil)
	}
	escapedOutputFileID, idErr := providerUtils.EscapeResourceID(*batchResp.OutputFileID, "output_file_id")
	if idErr != nil {
		return nil, providerUtils.NewBifrostOperationError("provider returned an invalid output_file_id", nil)
	}

	// Download the output file - try each key
	var lastErr *schemas.BifrostError
	for _, key := range keys {
		// Minted only when the loop reaches it, so a working earlier key never waits on this
		// key's token endpoint; a mint failure is this key's error and the next key is tried.
		key, keyErr := provider.resolveKey(ctx, key)
		if keyErr != nil {
			lastErr = keyErr
			continue
		}
		req := fasthttp.AcquireRequest()
		resp := fasthttp.AcquireResponse()

		// Set headers
		providerUtils.SetExtraHeaders(ctx, req, provider.networkConfig.ExtraHeaders, nil)
		req.SetRequestURI(provider.networkConfig.BaseURL + "/v1/files/" + escapedOutputFileID + "/content")
		req.Header.SetMethod(http.MethodGet)

		if key.Value.GetValue() != "" {
			req.Header.Set("Authorization", "Bearer "+key.Value.GetValue())
		}

		// Make request
		latency, bifrostErr, wait := providerUtils.MakeRequestWithContext(ctx, provider.client, req, resp)
		wait()
		if bifrostErr != nil {
			fasthttp.ReleaseRequest(req)
			fasthttp.ReleaseResponse(resp)
			lastErr = bifrostErr
			continue
		}

		// Handle error response
		if resp.StatusCode() != fasthttp.StatusOK {
			lastErr = ParseOpenAIError(resp)
			fasthttp.ReleaseRequest(req)
			fasthttp.ReleaseResponse(resp)
			continue
		}

		body, err := providerUtils.CheckAndDecodeBody(resp)
		if err != nil {
			fasthttp.ReleaseRequest(req)
			fasthttp.ReleaseResponse(resp)
			lastErr = providerUtils.NewBifrostOperationError(schemas.ErrProviderResponseDecode, err)
			continue
		}

		fasthttp.ReleaseRequest(req)
		fasthttp.ReleaseResponse(resp)

		// Parse JSONL content - each line is a separate result
		var results []schemas.BatchResultItem

		parseResult := providerUtils.ParseJSONL(body, func(line []byte) error {
			var resultItem schemas.BatchResultItem
			if err := sonic.Unmarshal(line, &resultItem); err != nil {
				provider.logger.Warn("failed to parse batch result line: %v", err)
				return err
			}
			results = append(results, resultItem)
			return nil
		})

		batchResultsResp := &schemas.BifrostBatchResultsResponse{
			BatchID:  request.BatchID,
			Endpoint: schemas.BatchEndpoint(batchResp.Endpoint),
			Results:  results,
			ExtraFields: schemas.BifrostResponseExtraFields{
				Latency: latency.Milliseconds(),
			},
		}

		if providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse) {
			batchResultsResp.ExtraFields.RawResponse = results
		}

		if len(parseResult.Errors) > 0 {
			batchResultsResp.ExtraFields.ParseErrors = parseResult.Errors
		}

		return batchResultsResp, nil
	}

	return nil, lastErr
}

// ContainerCreate creates a new container via OpenAI's API.
func (provider *OpenAIProvider) ContainerCreate(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostContainerCreateRequest) (*schemas.BifrostContainerCreateResponse, *schemas.BifrostError) {
	if err := providerUtils.CheckOperationAllowed(schemas.OpenAI, provider.customProviderConfig, schemas.ContainerCreateRequest); err != nil {
		return nil, err
	}
	key, keyErr := provider.resolveKey(ctx, key)
	if keyErr != nil {
		return nil, keyErr
	}

	if request == nil {
		return nil, providerUtils.NewBifrostOperationError("invalid request: nil", nil)
	}

	if request.Name == "" {
		return nil, providerUtils.NewBifrostOperationError("invalid request: name is required", nil)
	}

	// Build request body
	reqBody := map[string]interface{}{
		"name": request.Name,
	}

	if request.ExpiresAfter != nil {
		reqBody["expires_after"] = map[string]interface{}{
			"anchor":  request.ExpiresAfter.Anchor,
			"minutes": request.ExpiresAfter.Minutes,
		}
	}

	if len(request.FileIDs) > 0 {
		reqBody["file_ids"] = request.FileIDs
	}

	if request.MemoryLimit != "" {
		reqBody["memory_limit"] = request.MemoryLimit
	}

	if len(request.Metadata) > 0 {
		reqBody["metadata"] = request.Metadata
	}

	// Merge ExtraParams into reqBody (do not overwrite mandatory keys)
	for k, v := range request.ExtraParams {
		if _, exists := reqBody[k]; !exists {
			reqBody[k] = v
		}
	}

	jsonBody, err := providerUtils.MarshalSorted(reqBody)
	if err != nil {
		return nil, providerUtils.NewBifrostOperationError(schemas.ErrProviderRequestMarshal, err)
	}

	// Create request
	req := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseRequest(req)
	defer fasthttp.ReleaseResponse(resp)

	providerUtils.SetExtraHeaders(ctx, req, provider.networkConfig.ExtraHeaders, nil)

	req.SetRequestURI(provider.buildRequestURL(ctx, "/v1/containers", schemas.ContainerCreateRequest))
	req.Header.SetMethod(http.MethodPost)
	req.Header.SetContentType("application/json")
	req.SetBody(jsonBody)

	if key.Value.GetValue() != "" {
		req.Header.Set("Authorization", "Bearer "+key.Value.GetValue())
	}

	// Make request
	latency, bifrostErr, wait := providerUtils.MakeRequestWithContext(ctx, provider.client, req, resp)
	defer wait()
	if bifrostErr != nil {
		return nil, bifrostErr
	}

	// Handle error response
	if resp.StatusCode() != fasthttp.StatusOK && resp.StatusCode() != fasthttp.StatusCreated {
		return nil, providerUtils.SetErrorLatency(ParseOpenAIError(resp), latency)
	}

	// Parse response
	responseBody := append([]byte(nil), resp.Body()...)

	var containerResp struct {
		ID           string                         `json:"id"`
		Object       string                         `json:"object"`
		Name         string                         `json:"name"`
		CreatedAt    int64                          `json:"created_at"`
		Status       schemas.ContainerStatus        `json:"status"`
		ExpiresAfter *schemas.ContainerExpiresAfter `json:"expires_after"`
		LastActiveAt *int64                         `json:"last_active_at"`
		MemoryLimit  string                         `json:"memory_limit"`
		Metadata     map[string]string              `json:"metadata"`
	}

	rawRequest, rawResponse, bifrostErr := providerUtils.HandleProviderResponse(responseBody, &containerResp, jsonBody, providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest), providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse))
	if bifrostErr != nil {
		return nil, bifrostErr
	}

	response := &schemas.BifrostContainerCreateResponse{
		ID:           containerResp.ID,
		Object:       containerResp.Object,
		Name:         containerResp.Name,
		CreatedAt:    containerResp.CreatedAt,
		Status:       containerResp.Status,
		ExpiresAfter: containerResp.ExpiresAfter,
		LastActiveAt: containerResp.LastActiveAt,
		MemoryLimit:  containerResp.MemoryLimit,
		Metadata:     containerResp.Metadata,
		ExtraFields: schemas.BifrostResponseExtraFields{
			Latency: latency.Milliseconds(),
		},
	}

	if providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest) {
		response.ExtraFields.RawRequest = rawRequest
	}
	if providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse) {
		response.ExtraFields.RawResponse = rawResponse
	}

	return response, nil
}

// ContainerList lists containers via OpenAI's API.
// Uses SerialListHelper for multi-key pagination - exhausts all pages from one key before moving to next.
func (provider *OpenAIProvider) ContainerList(ctx *schemas.BifrostContext, keys []schemas.Key, request *schemas.BifrostContainerListRequest) (*schemas.BifrostContainerListResponse, *schemas.BifrostError) {
	if request == nil {
		return nil, providerUtils.NewBifrostOperationError("invalid request: nil", nil)
	}
	if len(keys) == 0 {
		if provider.customProviderConfig != nil && provider.customProviderConfig.IsKeyLess {
			keys = []schemas.Key{{}}
		} else {
			return nil, providerUtils.NewBifrostOperationError("provider config not found", nil)
		}
	}

	if err := providerUtils.CheckOperationAllowed(schemas.OpenAI, provider.customProviderConfig, schemas.ContainerListRequest); err != nil {
		return nil, err
	}

	sendBackRawRequest := providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest)
	sendBackRawResponse := providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse)

	// Initialize serial pagination helper for multi-key support
	helper, err := providerUtils.NewSerialListHelper(keys, request.After, provider.logger, true)
	if err != nil {
		return nil, providerUtils.NewBifrostOperationError("invalid pagination cursor", err)
	}

	// Get current key to query
	key, nativeCursor, ok := helper.GetCurrentKey()
	if !ok {
		// All keys exhausted
		return &schemas.BifrostContainerListResponse{
			Object:  "list",
			Data:    []schemas.ContainerObject{},
			HasMore: false,
		}, nil
	}
	// Resolve only the key the cursor selects: the cursor stores a position, so filtering
	// failed OAuth keys out first would shift every later key and misdirect saved cursors.
	key, keyErr := provider.resolveKey(ctx, key)
	if keyErr != nil {
		return nil, keyErr
	}

	// Build query string
	queryParams := url.Values{}
	if request.Limit > 0 {
		queryParams.Set("limit", fmt.Sprintf("%d", request.Limit))
	}
	// Use native cursor from helper instead of request.After
	if nativeCursor != "" {
		queryParams.Set("after", nativeCursor)
	}
	if request.Order != nil {
		queryParams.Set("order", *request.Order)
	}

	requestURL := provider.buildRequestURL(ctx, "/v1/containers", schemas.ContainerListRequest)
	if len(queryParams) > 0 {
		requestURL += "?" + queryParams.Encode()
	}

	// Create request
	req := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseRequest(req)
	defer fasthttp.ReleaseResponse(resp)

	providerUtils.SetExtraHeaders(ctx, req, provider.networkConfig.ExtraHeaders, nil)

	req.SetRequestURI(requestURL)
	req.Header.SetMethod(http.MethodGet)
	req.Header.SetContentType("application/json")

	if key.Value.GetValue() != "" {
		req.Header.Set("Authorization", "Bearer "+key.Value.GetValue())
	}

	// Make request
	latency, bifrostErr, wait := providerUtils.MakeRequestWithContext(ctx, provider.client, req, resp)
	defer wait()
	if bifrostErr != nil {
		return nil, bifrostErr
	}

	// Handle error response
	if resp.StatusCode() != fasthttp.StatusOK {
		return nil, providerUtils.SetErrorLatency(ParseOpenAIError(resp), latency)
	}

	// Parse response
	responseBody := append([]byte(nil), resp.Body()...)

	var listResp struct {
		Object  string                    `json:"object"`
		Data    []schemas.ContainerObject `json:"data"`
		FirstID *string                   `json:"first_id"`
		LastID  *string                   `json:"last_id"`
		HasMore bool                      `json:"has_more"`
	}

	rawRequest, rawResponse, bifrostErr := providerUtils.HandleProviderResponse(responseBody, &listResp, nil, sendBackRawRequest, sendBackRawResponse)
	if bifrostErr != nil {
		return nil, bifrostErr
	}

	// Track last container ID for pagination cursor
	var lastContainerID string
	for _, container := range listResp.Data {
		lastContainerID = container.ID
	}

	// Build cursor for next request (handles cross-key pagination)
	nextCursor, hasMore := helper.BuildNextCursor(listResp.HasMore, lastContainerID)

	response := &schemas.BifrostContainerListResponse{
		Object:  listResp.Object,
		Data:    listResp.Data,
		FirstID: listResp.FirstID,
		LastID:  listResp.LastID,
		HasMore: hasMore,
		ExtraFields: schemas.BifrostResponseExtraFields{
			Latency: latency.Milliseconds(),
		},
	}

	// Set encoded cursor for next page
	if nextCursor != "" {
		response.After = &nextCursor
	}

	if sendBackRawRequest {
		response.ExtraFields.RawRequest = rawRequest
	}
	if sendBackRawResponse {
		response.ExtraFields.RawResponse = rawResponse
	}

	return response, nil
}

// ContainerRetrieve retrieves a specific container via OpenAI's API.
func (provider *OpenAIProvider) ContainerRetrieve(ctx *schemas.BifrostContext, keys []schemas.Key, request *schemas.BifrostContainerRetrieveRequest) (*schemas.BifrostContainerRetrieveResponse, *schemas.BifrostError) {
	if request == nil {
		return nil, providerUtils.NewBifrostOperationError("invalid request: nil", nil)
	}
	if len(keys) == 0 {
		if provider.customProviderConfig != nil && provider.customProviderConfig.IsKeyLess {
			keys = []schemas.Key{{}}
		} else {
			return nil, providerUtils.NewBifrostOperationError("provider config not found", nil)
		}
	}
	if request.ContainerID == "" {
		return nil, providerUtils.NewBifrostOperationError("container_id is required", nil)
	}
	escapedContainerID, idErr := providerUtils.EscapeResourceID(request.ContainerID, "container_id")
	if idErr != nil {
		return nil, idErr
	}

	if err := providerUtils.CheckOperationAllowed(schemas.OpenAI, provider.customProviderConfig, schemas.ContainerRetrieveRequest); err != nil {
		return nil, err
	}

	var lastErr *schemas.BifrostError
	for _, key := range keys {
		// Minted only when the loop reaches it, so a working earlier key never waits on this
		// key's token endpoint; a mint failure is this key's error and the next key is tried.
		key, keyErr := provider.resolveKey(ctx, key)
		if keyErr != nil {
			lastErr = keyErr
			continue
		}
		// Create request
		req := fasthttp.AcquireRequest()
		resp := fasthttp.AcquireResponse()

		providerUtils.SetExtraHeaders(ctx, req, provider.networkConfig.ExtraHeaders, nil)

		req.SetRequestURI(provider.buildRequestURL(ctx, "/v1/containers/"+escapedContainerID, schemas.ContainerRetrieveRequest))
		req.Header.SetMethod(http.MethodGet)
		req.Header.SetContentType("application/json")

		if key.Value.GetValue() != "" {
			req.Header.Set("Authorization", "Bearer "+key.Value.GetValue())
		}

		// Make request
		latency, bifrostErr, wait := providerUtils.MakeRequestWithContext(ctx, provider.client, req, resp)
		wait()
		if bifrostErr != nil {
			fasthttp.ReleaseRequest(req)
			fasthttp.ReleaseResponse(resp)
			lastErr = bifrostErr
			continue
		}

		// Handle error response
		if resp.StatusCode() != fasthttp.StatusOK {
			lastErr = ParseOpenAIError(resp)
			fasthttp.ReleaseRequest(req)
			fasthttp.ReleaseResponse(resp)
			continue
		}

		// Parse response
		responseBody := append([]byte(nil), resp.Body()...)

		var containerResp struct {
			ID           string                         `json:"id"`
			Object       string                         `json:"object"`
			Name         string                         `json:"name"`
			CreatedAt    int64                          `json:"created_at"`
			Status       schemas.ContainerStatus        `json:"status"`
			ExpiresAfter *schemas.ContainerExpiresAfter `json:"expires_after"`
			LastActiveAt *int64                         `json:"last_active_at"`
			MemoryLimit  string                         `json:"memory_limit"`
			Metadata     map[string]string              `json:"metadata"`
		}

		rawRequest, rawResponse, bifrostErr := providerUtils.HandleProviderResponse(responseBody, &containerResp, nil, providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest), providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse))
		if bifrostErr != nil {
			fasthttp.ReleaseRequest(req)
			fasthttp.ReleaseResponse(resp)
			lastErr = bifrostErr
			continue
		}

		response := &schemas.BifrostContainerRetrieveResponse{
			ID:           containerResp.ID,
			Object:       containerResp.Object,
			Name:         containerResp.Name,
			CreatedAt:    containerResp.CreatedAt,
			Status:       containerResp.Status,
			ExpiresAfter: containerResp.ExpiresAfter,
			LastActiveAt: containerResp.LastActiveAt,
			MemoryLimit:  containerResp.MemoryLimit,
			Metadata:     containerResp.Metadata,
			ExtraFields: schemas.BifrostResponseExtraFields{
				Latency: latency.Milliseconds(),
			},
		}

		if providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest) {
			response.ExtraFields.RawRequest = rawRequest
		}
		if providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse) {
			response.ExtraFields.RawResponse = rawResponse
		}

		fasthttp.ReleaseRequest(req)
		fasthttp.ReleaseResponse(resp)
		return response, nil
	}

	return nil, lastErr
}

// ContainerDelete deletes a container via OpenAI's API.
func (provider *OpenAIProvider) ContainerDelete(ctx *schemas.BifrostContext, keys []schemas.Key, request *schemas.BifrostContainerDeleteRequest) (*schemas.BifrostContainerDeleteResponse, *schemas.BifrostError) {
	if request == nil {
		return nil, providerUtils.NewBifrostOperationError("invalid request: nil", nil)
	}
	if len(keys) == 0 {
		if provider.customProviderConfig != nil && provider.customProviderConfig.IsKeyLess {
			keys = []schemas.Key{{}}
		} else {
			return nil, providerUtils.NewBifrostOperationError("provider config not found", nil)
		}
	}
	if request.ContainerID == "" {
		return nil, providerUtils.NewBifrostOperationError("container_id is required", nil)
	}
	escapedContainerID, idErr := providerUtils.EscapeResourceID(request.ContainerID, "container_id")
	if idErr != nil {
		return nil, idErr
	}

	if err := providerUtils.CheckOperationAllowed(schemas.OpenAI, provider.customProviderConfig, schemas.ContainerDeleteRequest); err != nil {
		return nil, err
	}

	var lastErr *schemas.BifrostError
	for _, key := range keys {
		// Minted only when the loop reaches it, so a working earlier key never waits on this
		// key's token endpoint; a mint failure is this key's error and the next key is tried.
		key, keyErr := provider.resolveKey(ctx, key)
		if keyErr != nil {
			lastErr = keyErr
			continue
		}
		// Create request
		req := fasthttp.AcquireRequest()
		resp := fasthttp.AcquireResponse()

		providerUtils.SetExtraHeaders(ctx, req, provider.networkConfig.ExtraHeaders, nil)

		req.SetRequestURI(provider.buildRequestURL(ctx, "/v1/containers/"+escapedContainerID, schemas.ContainerDeleteRequest))
		req.Header.SetMethod(http.MethodDelete)
		req.Header.SetContentType("application/json")

		if key.Value.GetValue() != "" {
			req.Header.Set("Authorization", "Bearer "+key.Value.GetValue())
		}

		// Make request
		latency, bifrostErr, wait := providerUtils.MakeRequestWithContext(ctx, provider.client, req, resp)
		wait()
		if bifrostErr != nil {
			fasthttp.ReleaseRequest(req)
			fasthttp.ReleaseResponse(resp)
			lastErr = bifrostErr
			continue
		}

		// Handle error response
		if resp.StatusCode() != fasthttp.StatusOK {
			lastErr = ParseOpenAIError(resp)
			fasthttp.ReleaseRequest(req)
			fasthttp.ReleaseResponse(resp)
			continue
		}

		// Parse response
		responseBody := append([]byte(nil), resp.Body()...)

		var deleteResp struct {
			ID      string `json:"id"`
			Object  string `json:"object"`
			Deleted bool   `json:"deleted"`
		}

		rawRequest, rawResponse, bifrostErr := providerUtils.HandleProviderResponse(responseBody, &deleteResp, nil, providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest), providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse))
		if bifrostErr != nil {
			fasthttp.ReleaseRequest(req)
			fasthttp.ReleaseResponse(resp)
			lastErr = bifrostErr
			continue
		}

		response := &schemas.BifrostContainerDeleteResponse{
			ID:      deleteResp.ID,
			Object:  deleteResp.Object,
			Deleted: deleteResp.Deleted,
			ExtraFields: schemas.BifrostResponseExtraFields{
				Latency: latency.Milliseconds(),
			},
		}

		if providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest) {
			response.ExtraFields.RawRequest = rawRequest
		}
		if providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse) {
			response.ExtraFields.RawResponse = rawResponse
		}

		fasthttp.ReleaseRequest(req)
		fasthttp.ReleaseResponse(resp)
		return response, nil
	}

	return nil, lastErr
}

// =============================================================================
// CONTAINER FILES API
// =============================================================================

// ContainerFileCreate creates a file in a container via OpenAI's API.
func (provider *OpenAIProvider) ContainerFileCreate(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostContainerFileCreateRequest) (*schemas.BifrostContainerFileCreateResponse, *schemas.BifrostError) {
	if err := providerUtils.CheckOperationAllowed(schemas.OpenAI, provider.customProviderConfig, schemas.ContainerFileCreateRequest); err != nil {
		return nil, err
	}
	key, keyErr := provider.resolveKey(ctx, key)
	if keyErr != nil {
		return nil, keyErr
	}

	if request == nil {
		return nil, providerUtils.NewBifrostOperationError("invalid request: nil", nil)
	}

	if request.ContainerID == "" {
		return nil, providerUtils.NewBifrostOperationError("invalid request: container_id is required", nil)
	}
	escapedContainerID, idErr := providerUtils.EscapeResourceID(request.ContainerID, "container_id")
	if idErr != nil {
		return nil, idErr
	}

	// Create request
	req := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseRequest(req)
	defer fasthttp.ReleaseResponse(resp)

	providerUtils.SetExtraHeaders(ctx, req, provider.networkConfig.ExtraHeaders, nil)

	endpoint := fmt.Sprintf("/v1/containers/%s/files", escapedContainerID)
	req.SetRequestURI(provider.buildRequestURL(ctx, endpoint, schemas.ContainerFileCreateRequest))
	req.Header.SetMethod(http.MethodPost)

	// Handle file upload (multipart only)
	if len(request.File) == 0 {
		return nil, providerUtils.NewBifrostOperationError("invalid request: file is required", nil)
	}

	// Multipart file upload
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)

	// Add file
	part, err := writer.CreateFormFile("file", "file")
	if err != nil {
		return nil, providerUtils.NewBifrostOperationError("failed to create multipart form", err)
	}
	if _, err = part.Write(request.File); err != nil {
		return nil, providerUtils.NewBifrostOperationError("failed to write file to multipart form", err)
	}
	if err := writer.Close(); err != nil {
		return nil, providerUtils.NewBifrostOperationError("failed to close multipart form", err)
	}
	req.Header.Set("Content-Type", writer.FormDataContentType())
	req.SetBody(body.Bytes())

	if key.Value.GetValue() != "" {
		req.Header.Set("Authorization", "Bearer "+key.Value.GetValue())
	}

	// Make request
	latency, bifrostErr, wait := providerUtils.MakeRequestWithContext(ctx, provider.client, req, resp)
	defer wait()
	if bifrostErr != nil {
		return nil, bifrostErr
	}

	// Handle error response
	if resp.StatusCode() >= 400 {
		return nil, providerUtils.SetErrorLatency(ParseOpenAIError(resp), latency)
	}

	// Decode response body (handles content-encoding like gzip)
	responseBody, err := providerUtils.CheckAndDecodeBody(resp)
	if err != nil {
		return nil, providerUtils.NewBifrostOperationError(schemas.ErrProviderResponseDecode, err)
	}
	sendBackRawRequest := providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest)
	sendBackRawResponse := providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse)

	var fileResp struct {
		ID          string `json:"id"`
		Object      string `json:"object"`
		Bytes       int64  `json:"bytes"`
		CreatedAt   int64  `json:"created_at"`
		ContainerID string `json:"container_id"`
		Path        string `json:"path"`
		Source      string `json:"source"`
	}

	_, rawResponse, bifrostErr := providerUtils.HandleProviderResponse(responseBody, &fileResp, nil, false, sendBackRawResponse)
	if bifrostErr != nil {
		return nil, bifrostErr
	}

	containerFileCreateResponse := &schemas.BifrostContainerFileCreateResponse{
		ID:          fileResp.ID,
		Object:      fileResp.Object,
		Bytes:       fileResp.Bytes,
		CreatedAt:   fileResp.CreatedAt,
		ContainerID: fileResp.ContainerID,
		Path:        fileResp.Path,
		Source:      fileResp.Source,
		ExtraFields: schemas.BifrostResponseExtraFields{
			Latency: latency.Milliseconds(),
		},
	}

	// We don't capture payload for security reasons
	if sendBackRawRequest {
		containerFileCreateResponse.ExtraFields.RawRequest = "<REDACTED>"
	}
	if sendBackRawResponse {
		containerFileCreateResponse.ExtraFields.RawResponse = rawResponse
	}

	return containerFileCreateResponse, nil
}

// ContainerFileList lists files in a container via OpenAI's API.
// Uses SerialListHelper for multi-key pagination - exhausts all pages from one key before moving to next.
func (provider *OpenAIProvider) ContainerFileList(ctx *schemas.BifrostContext, keys []schemas.Key, request *schemas.BifrostContainerFileListRequest) (*schemas.BifrostContainerFileListResponse, *schemas.BifrostError) {
	if request == nil {
		return nil, providerUtils.NewBifrostOperationError("invalid request: nil", nil)
	}

	if request.ContainerID == "" {
		return nil, providerUtils.NewBifrostOperationError("invalid request: container_id is required", nil)
	}
	escapedContainerID, idErr := providerUtils.EscapeResourceID(request.ContainerID, "container_id")
	if idErr != nil {
		return nil, idErr
	}

	if len(keys) == 0 {
		if provider.customProviderConfig != nil && provider.customProviderConfig.IsKeyLess {
			keys = []schemas.Key{{}}
		} else {
			return nil, providerUtils.NewBifrostOperationError("no keys provided", nil)
		}
	}

	if err := providerUtils.CheckOperationAllowed(schemas.OpenAI, provider.customProviderConfig, schemas.ContainerFileListRequest); err != nil {
		return nil, err
	}

	sendBackRawRequest := providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest)
	sendBackRawResponse := providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse)

	// A container lives on one key's account: the first page finds that key, and the cursor keeps later pages on it.
	helper, err := providerUtils.NewSerialListHelper(keys, request.After, provider.logger, true)
	if err != nil {
		return nil, providerUtils.NewBifrostOperationError("invalid pagination cursor", err)
	}

	type containerFilePage struct {
		resp       *schemas.BifrostContainerFileListResponse
		lastFileID string
	}
	fetchPage := func(key schemas.Key, nativeCursor string) (containerFilePage, *schemas.BifrostError) {
		key, keyErr := provider.resolveKey(ctx, key)
		if keyErr != nil {
			return containerFilePage{}, keyErr
		}

		endpoint := fmt.Sprintf("/v1/containers/%s/files", escapedContainerID)
		requestURL := provider.buildRequestURL(ctx, endpoint, schemas.ContainerFileListRequest)

		queryParams := url.Values{}
		if request.Limit > 0 {
			queryParams.Set("limit", fmt.Sprintf("%d", request.Limit))
		}
		if nativeCursor != "" {
			queryParams.Set("after", nativeCursor)
		}
		if request.Order != nil {
			queryParams.Set("order", *request.Order)
		}
		if len(queryParams) > 0 {
			requestURL = requestURL + "?" + queryParams.Encode()
		}

		req := fasthttp.AcquireRequest()
		resp := fasthttp.AcquireResponse()
		defer fasthttp.ReleaseRequest(req)
		defer fasthttp.ReleaseResponse(resp)

		providerUtils.SetExtraHeaders(ctx, req, provider.networkConfig.ExtraHeaders, nil)

		req.SetRequestURI(requestURL)
		req.Header.SetMethod(http.MethodGet)

		if key.Value.GetValue() != "" {
			req.Header.Set("Authorization", "Bearer "+key.Value.GetValue())
		}

		latency, bifrostErr, wait := providerUtils.MakeRequestWithContext(ctx, provider.client, req, resp)
		defer wait()
		if bifrostErr != nil {
			return containerFilePage{}, bifrostErr
		}

		if resp.StatusCode() >= 400 {
			return containerFilePage{}, providerUtils.SetErrorLatency(ParseOpenAIError(resp), latency)
		}

		responseBody, err := providerUtils.CheckAndDecodeBody(resp)
		if err != nil {
			return containerFilePage{}, providerUtils.NewBifrostOperationError(schemas.ErrProviderResponseDecode, err)
		}

		var listResp struct {
			Object  string                        `json:"object"`
			Data    []schemas.ContainerFileObject `json:"data"`
			FirstID *string                       `json:"first_id"`
			LastID  *string                       `json:"last_id"`
			HasMore bool                          `json:"has_more"`
		}

		rawRequest, rawResponse, bifrostErr := providerUtils.HandleProviderResponse(responseBody, &listResp, nil, sendBackRawRequest, sendBackRawResponse)
		if bifrostErr != nil {
			return containerFilePage{}, bifrostErr
		}

		var lastFileID string
		for _, file := range listResp.Data {
			lastFileID = file.ID
		}

		containerFileListResponse := &schemas.BifrostContainerFileListResponse{
			Object:  listResp.Object,
			Data:    listResp.Data,
			FirstID: listResp.FirstID,
			LastID:  listResp.LastID,
			HasMore: listResp.HasMore,
			ExtraFields: schemas.BifrostResponseExtraFields{
				Latency: latency.Milliseconds(),
			},
		}
		if sendBackRawRequest {
			containerFileListResponse.ExtraFields.RawRequest = rawRequest
		}
		if sendBackRawResponse {
			containerFileListResponse.ExtraFields.RawResponse = rawResponse
		}
		return containerFilePage{resp: containerFileListResponse, lastFileID: lastFileID}, nil
	}

	var page containerFilePage
	var keyIndex int
	var bifrostErr *schemas.BifrostError
	if helper.Cursor != nil {
		key, nativeCursor, ok := helper.GetCurrentKey()
		if !ok {
			return &schemas.BifrostContainerFileListResponse{
				Object:  "list",
				Data:    []schemas.ContainerFileObject{},
				HasMore: false,
			}, nil
		}
		keyIndex = helper.GetCurrentKeyIndex()
		page, bifrostErr = fetchPage(key, nativeCursor)
	} else {
		page, keyIndex, bifrostErr = providerUtils.LookupAcrossKeys(ctx, keys, func(key schemas.Key) (containerFilePage, *schemas.BifrostError) {
			return fetchPage(key, "")
		})
	}
	if bifrostErr != nil {
		return nil, bifrostErr
	}

	nextCursor, hasMore := providerUtils.BuildNextCursorWithinKey(keyIndex, page.resp.HasMore, page.lastFileID)
	page.resp.HasMore = hasMore
	if nextCursor != "" {
		page.resp.After = &nextCursor
	}
	return page.resp, nil
}

// ContainerFileRetrieve retrieves a file from a container via OpenAI's API.
func (provider *OpenAIProvider) ContainerFileRetrieve(ctx *schemas.BifrostContext, keys []schemas.Key, request *schemas.BifrostContainerFileRetrieveRequest) (*schemas.BifrostContainerFileRetrieveResponse, *schemas.BifrostError) {
	if len(keys) == 0 {
		if provider.customProviderConfig != nil && provider.customProviderConfig.IsKeyLess {
			keys = []schemas.Key{{}}
		} else {
			return nil, providerUtils.NewBifrostOperationError("no keys provided", nil)
		}
	}

	if err := providerUtils.CheckOperationAllowed(schemas.OpenAI, provider.customProviderConfig, schemas.ContainerFileRetrieveRequest); err != nil {
		return nil, err
	}

	if request == nil {
		return nil, providerUtils.NewBifrostOperationError("invalid request: nil", nil)
	}

	if request.ContainerID == "" {
		return nil, providerUtils.NewBifrostOperationError("invalid request: container_id is required", nil)
	}

	if request.FileID == "" {
		return nil, providerUtils.NewBifrostOperationError("invalid request: file_id is required", nil)
	}
	escapedContainerID, idErr := providerUtils.EscapeResourceID(request.ContainerID, "container_id")
	if idErr != nil {
		return nil, idErr
	}
	escapedFileID, idErr := providerUtils.EscapeResourceID(request.FileID, "file_id")
	if idErr != nil {
		return nil, idErr
	}

	var lastErr *schemas.BifrostError
	for _, key := range keys {
		// Minted only when the loop reaches it, so a working earlier key never waits on this
		// key's token endpoint; a mint failure is this key's error and the next key is tried.
		key, keyErr := provider.resolveKey(ctx, key)
		if keyErr != nil {
			lastErr = keyErr
			continue
		}
		req := fasthttp.AcquireRequest()
		resp := fasthttp.AcquireResponse()

		providerUtils.SetExtraHeaders(ctx, req, provider.networkConfig.ExtraHeaders, nil)

		endpoint := fmt.Sprintf("/v1/containers/%s/files/%s", escapedContainerID, escapedFileID)
		req.SetRequestURI(provider.buildRequestURL(ctx, endpoint, schemas.ContainerFileRetrieveRequest))
		req.Header.SetMethod(http.MethodGet)

		if key.Value.GetValue() != "" {
			req.Header.Set("Authorization", "Bearer "+key.Value.GetValue())
		}

		latency, bifrostErr, wait := providerUtils.MakeRequestWithContext(ctx, provider.client, req, resp)
		wait()
		if bifrostErr != nil {
			lastErr = bifrostErr
			fasthttp.ReleaseRequest(req)
			fasthttp.ReleaseResponse(resp)
			continue
		}

		if resp.StatusCode() >= 400 {
			lastErr = ParseOpenAIError(resp)
			fasthttp.ReleaseRequest(req)
			fasthttp.ReleaseResponse(resp)
			continue
		}

		// Decode response body (handles content-encoding like gzip)
		responseBody, err := providerUtils.CheckAndDecodeBody(resp)
		if err != nil {
			lastErr = providerUtils.NewBifrostOperationError(schemas.ErrProviderResponseDecode, err)
			fasthttp.ReleaseRequest(req)
			fasthttp.ReleaseResponse(resp)
			continue
		}
		sendBackRawRequest := providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest)
		sendBackRawResponse := providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse)

		var fileResp struct {
			ID          string `json:"id"`
			Object      string `json:"object"`
			Bytes       int64  `json:"bytes"`
			CreatedAt   int64  `json:"created_at"`
			ContainerID string `json:"container_id"`
			Path        string `json:"path"`
			Source      string `json:"source"`
		}

		rawRequest, rawResponse, bifrostErr := providerUtils.HandleProviderResponse(responseBody, &fileResp, nil, sendBackRawRequest, sendBackRawResponse)
		if bifrostErr != nil {
			lastErr = bifrostErr
			fasthttp.ReleaseRequest(req)
			fasthttp.ReleaseResponse(resp)
			continue
		}

		containerFileRetrieveResponse := &schemas.BifrostContainerFileRetrieveResponse{
			ID:          fileResp.ID,
			Object:      fileResp.Object,
			Bytes:       fileResp.Bytes,
			CreatedAt:   fileResp.CreatedAt,
			ContainerID: fileResp.ContainerID,
			Path:        fileResp.Path,
			Source:      fileResp.Source,
			ExtraFields: schemas.BifrostResponseExtraFields{
				Latency: latency.Milliseconds(),
			},
		}

		if sendBackRawRequest {
			containerFileRetrieveResponse.ExtraFields.RawRequest = rawRequest
		}
		if sendBackRawResponse {
			containerFileRetrieveResponse.ExtraFields.RawResponse = rawResponse
		}

		fasthttp.ReleaseRequest(req)
		fasthttp.ReleaseResponse(resp)
		return containerFileRetrieveResponse, nil
	}

	return nil, lastErr
}

// ContainerFileContent retrieves the content of a file from a container via OpenAI's API.
func (provider *OpenAIProvider) ContainerFileContent(ctx *schemas.BifrostContext, keys []schemas.Key, request *schemas.BifrostContainerFileContentRequest) (*schemas.BifrostContainerFileContentResponse, *schemas.BifrostError) {
	if len(keys) == 0 {
		if provider.customProviderConfig != nil && provider.customProviderConfig.IsKeyLess {
			keys = []schemas.Key{{}}
		} else {
			return nil, providerUtils.NewBifrostOperationError("no keys provided", nil)
		}
	}

	if err := providerUtils.CheckOperationAllowed(schemas.OpenAI, provider.customProviderConfig, schemas.ContainerFileContentRequest); err != nil {
		return nil, err
	}

	if request == nil {
		return nil, providerUtils.NewBifrostOperationError("invalid request: nil", nil)
	}

	if request.ContainerID == "" {
		return nil, providerUtils.NewBifrostOperationError("invalid request: container_id is required", nil)
	}

	if request.FileID == "" {
		return nil, providerUtils.NewBifrostOperationError("invalid request: file_id is required", nil)
	}
	escapedContainerID, idErr := providerUtils.EscapeResourceID(request.ContainerID, "container_id")
	if idErr != nil {
		return nil, idErr
	}
	escapedFileID, idErr := providerUtils.EscapeResourceID(request.FileID, "file_id")
	if idErr != nil {
		return nil, idErr
	}

	var lastErr *schemas.BifrostError
	for _, key := range keys {
		// Minted only when the loop reaches it, so a working earlier key never waits on this
		// key's token endpoint; a mint failure is this key's error and the next key is tried.
		key, keyErr := provider.resolveKey(ctx, key)
		if keyErr != nil {
			lastErr = keyErr
			continue
		}
		req := fasthttp.AcquireRequest()
		resp := fasthttp.AcquireResponse()

		providerUtils.SetExtraHeaders(ctx, req, provider.networkConfig.ExtraHeaders, nil)

		endpoint := fmt.Sprintf("/v1/containers/%s/files/%s/content", escapedContainerID, escapedFileID)
		req.SetRequestURI(provider.buildRequestURL(ctx, endpoint, schemas.ContainerFileContentRequest))
		req.Header.SetMethod(http.MethodGet)

		if key.Value.GetValue() != "" {
			req.Header.Set("Authorization", "Bearer "+key.Value.GetValue())
		}

		latency, bifrostErr, wait := providerUtils.MakeRequestWithContext(ctx, provider.client, req, resp)
		wait()
		if bifrostErr != nil {
			lastErr = bifrostErr
			fasthttp.ReleaseRequest(req)
			fasthttp.ReleaseResponse(resp)
			continue
		}

		if resp.StatusCode() >= 400 {
			lastErr = ParseOpenAIError(resp)
			fasthttp.ReleaseRequest(req)
			fasthttp.ReleaseResponse(resp)
			continue
		}

		// Get content type from response header
		contentType := string(resp.Header.ContentType())
		if contentType == "" {
			contentType = "application/octet-stream"
		}

		// Decode response body (handles content-encoding like gzip)
		body, err := providerUtils.CheckAndDecodeBody(resp)
		if err != nil {
			fasthttp.ReleaseRequest(req)
			fasthttp.ReleaseResponse(resp)
			lastErr = providerUtils.NewBifrostOperationError(schemas.ErrProviderResponseDecode, err)
			continue
		}
		content := append([]byte(nil), body...)

		containerFileContentResponse := &schemas.BifrostContainerFileContentResponse{
			Content:     content,
			ContentType: contentType,
			ExtraFields: schemas.BifrostResponseExtraFields{
				Latency: latency.Milliseconds(),
			},
		}

		if providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest) {
			containerFileContentResponse.ExtraFields.RawRequest = map[string]string{
				"container_id": request.ContainerID,
				"file_id":      request.FileID,
			}
		}
		if providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse) {
			containerFileContentResponse.ExtraFields.RawResponse = "<REDACTED>"
		}

		fasthttp.ReleaseRequest(req)
		fasthttp.ReleaseResponse(resp)
		return containerFileContentResponse, nil
	}

	return nil, lastErr
}

// ContainerFileDelete deletes a file from a container via OpenAI's API.
func (provider *OpenAIProvider) ContainerFileDelete(ctx *schemas.BifrostContext, keys []schemas.Key, request *schemas.BifrostContainerFileDeleteRequest) (*schemas.BifrostContainerFileDeleteResponse, *schemas.BifrostError) {
	if len(keys) == 0 {
		if provider.customProviderConfig != nil && provider.customProviderConfig.IsKeyLess {
			keys = []schemas.Key{{}}
		} else {
			return nil, providerUtils.NewBifrostOperationError("no keys provided", nil)
		}
	}

	if err := providerUtils.CheckOperationAllowed(schemas.OpenAI, provider.customProviderConfig, schemas.ContainerFileDeleteRequest); err != nil {
		return nil, err
	}

	if request == nil {
		return nil, providerUtils.NewBifrostOperationError("invalid request: nil", nil)
	}

	if request.ContainerID == "" {
		return nil, providerUtils.NewBifrostOperationError("invalid request: container_id is required", nil)
	}

	if request.FileID == "" {
		return nil, providerUtils.NewBifrostOperationError("invalid request: file_id is required", nil)
	}
	escapedContainerID, idErr := providerUtils.EscapeResourceID(request.ContainerID, "container_id")
	if idErr != nil {
		return nil, idErr
	}
	escapedFileID, idErr := providerUtils.EscapeResourceID(request.FileID, "file_id")
	if idErr != nil {
		return nil, idErr
	}

	var lastErr *schemas.BifrostError
	for _, key := range keys {
		// Minted only when the loop reaches it, so a working earlier key never waits on this
		// key's token endpoint; a mint failure is this key's error and the next key is tried.
		key, keyErr := provider.resolveKey(ctx, key)
		if keyErr != nil {
			lastErr = keyErr
			continue
		}
		req := fasthttp.AcquireRequest()
		resp := fasthttp.AcquireResponse()

		providerUtils.SetExtraHeaders(ctx, req, provider.networkConfig.ExtraHeaders, nil)

		endpoint := fmt.Sprintf("/v1/containers/%s/files/%s", escapedContainerID, escapedFileID)
		req.SetRequestURI(provider.buildRequestURL(ctx, endpoint, schemas.ContainerFileDeleteRequest))
		req.Header.SetMethod(http.MethodDelete)
		req.Header.SetContentType("application/json")

		if key.Value.GetValue() != "" {
			req.Header.Set("Authorization", "Bearer "+key.Value.GetValue())
		}

		latency, bifrostErr, wait := providerUtils.MakeRequestWithContext(ctx, provider.client, req, resp)
		wait()
		if bifrostErr != nil {
			lastErr = bifrostErr
			fasthttp.ReleaseRequest(req)
			fasthttp.ReleaseResponse(resp)
			continue
		}

		if resp.StatusCode() >= 400 {
			lastErr = ParseOpenAIError(resp)
			fasthttp.ReleaseRequest(req)
			fasthttp.ReleaseResponse(resp)
			continue
		}

		// Decode response body (handles content-encoding like gzip)
		responseBody, err := providerUtils.CheckAndDecodeBody(resp)
		if err != nil {
			lastErr = providerUtils.NewBifrostOperationError(schemas.ErrProviderResponseDecode, err)
			fasthttp.ReleaseRequest(req)
			fasthttp.ReleaseResponse(resp)
			continue
		}
		sendBackRawRequest := providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest)
		sendBackRawResponse := providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse)

		var deleteResp struct {
			ID      string `json:"id"`
			Object  string `json:"object"`
			Deleted bool   `json:"deleted"`
		}

		rawRequest, rawResponse, bifrostErr := providerUtils.HandleProviderResponse(responseBody, &deleteResp, nil, sendBackRawRequest, sendBackRawResponse)
		if bifrostErr != nil {
			lastErr = bifrostErr
			fasthttp.ReleaseRequest(req)
			fasthttp.ReleaseResponse(resp)
			continue
		}

		containerFileDeleteResponse := &schemas.BifrostContainerFileDeleteResponse{
			ID:      deleteResp.ID,
			Object:  deleteResp.Object,
			Deleted: deleteResp.Deleted,
			ExtraFields: schemas.BifrostResponseExtraFields{
				Latency: latency.Milliseconds(),
			},
		}

		if sendBackRawRequest {
			containerFileDeleteResponse.ExtraFields.RawRequest = rawRequest
		}
		if sendBackRawResponse {
			containerFileDeleteResponse.ExtraFields.RawResponse = rawResponse
		}

		fasthttp.ReleaseRequest(req)
		fasthttp.ReleaseResponse(resp)
		return containerFileDeleteResponse, nil
	}

	return nil, lastErr
}

// SendsPassthroughBodySource marks OpenAIProvider as streaming BifrostPassthroughRequest.BodySource
// (schemas.PassthroughBodySourceSender), so Bifrost does not read a multipart upload into memory first.
func (provider *OpenAIProvider) SendsPassthroughBodySource() {}

func (provider *OpenAIProvider) Passthrough(
	ctx *schemas.BifrostContext,
	key schemas.Key,
	req *schemas.BifrostPassthroughRequest,
) (*schemas.BifrostPassthroughResponse, *schemas.BifrostError) {
	if err := providerUtils.CheckOperationAllowed(schemas.OpenAI, provider.customProviderConfig, schemas.PassthroughRequest); err != nil {
		return nil, err
	}
	key, keyErr := provider.resolveKey(ctx, key)
	if keyErr != nil {
		return nil, keyErr
	}

	url, err := provider.buildPassthroughURL(req)
	if err != nil {
		return nil, providerUtils.NewBifrostBadRequestError(err.Error())
	}

	fasthttpReq := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseResponse(resp)
	defer fasthttp.ReleaseRequest(fasthttpReq)

	fasthttpReq.Header.SetMethod(req.Method)
	fasthttpReq.SetRequestURI(url)

	providerUtils.SetExtraHeaders(ctx, fasthttpReq, provider.networkConfig.ExtraHeaders, nil)

	providerUtils.StripCallerAuthForInsecureURL(url, req.SafeHeaders)
	for k, v := range req.SafeHeaders {
		fasthttpReq.Header.Set(k, v)
	}

	if key.Value.GetValue() != "" {
		fasthttpReq.Header.Set("Authorization", "Bearer "+key.Value.GetValue())
	}

	if err := providerUtils.SetPassthroughRequestBody(fasthttpReq, req); err != nil {
		return nil, providerUtils.NewBifrostOperationError(err.Error(), err)
	}

	latency, bifrostErr, wait := providerUtils.MakeRequestWithContext(ctx, provider.client, fasthttpReq, resp)
	defer wait()
	if bifrostErr != nil {
		return nil, bifrostErr
	}

	headers := providerUtils.ExtractPassthroughProviderResponseHeaders(resp)
	ctx.SetValue(schemas.BifrostContextKeyProviderResponseHeaders, headers)

	body, err := providerUtils.CheckAndDecodeBody(resp)
	if err != nil {
		return nil, providerUtils.NewBifrostOperationError("failed to decode response body", err)
	}

	var passthroughUsage *schemas.BifrostPassthroughUsage
	if resp.StatusCode() >= 200 && resp.StatusCode() < 300 {
		passthroughUsage = ExtractOpenAIPassthroughUsage(req.Method, req.Path, providerUtils.PassthroughUsageRequestBody(req), body)
	}

	bifrostResponse := &schemas.BifrostPassthroughResponse{
		StatusCode: resp.StatusCode(),
		Headers:    headers,
		Body:       body,
		ExtraFields: schemas.BifrostResponseExtraFields{
			Latency:                 latency.Milliseconds(),
			ProviderResponseHeaders: headers,
			PassthroughPath:         req.Path,
		},
		PassthroughUsage: passthroughUsage,
	}

	return bifrostResponse, nil
}

// buildPassthroughURL returns the upstream URL for raw passthrough requests. The resolved
// URL is checked against the base URL's authority (see providerUtils.BuildPassthroughURL).
func (provider *OpenAIProvider) buildPassthroughURL(req *schemas.BifrostPassthroughRequest) (string, error) {
	path := req.Path
	baseURL := provider.networkConfig.BaseURL
	if req.UpstreamURL != "" {
		baseURL = req.UpstreamURL
		if !strings.HasPrefix(path, "/") {
			path = "/" + path
		}
		return providerUtils.BuildPassthroughURL(baseURL, path, req.RawQuery)
	}

	// if path has v1 or v1/ remove it
	if after, ok := strings.CutPrefix(path, "/v1"); ok {
		path = after
	}

	return providerUtils.BuildPassthroughURL(baseURL, "/v1"+path, req.RawQuery)
}

// withPassthroughStreamUsage returns the request to send upstream for a streamed passthrough
// call. When EnsurePassthroughStreamUsage changes the body, the result is a copy carrying the new
// body, so the caller's request (reused across retries and fallbacks) is left as it was.
func withPassthroughStreamUsage(req *schemas.BifrostPassthroughRequest) *schemas.BifrostPassthroughRequest {
	if req == nil || req.BodySource != nil || len(req.Body) == 0 {
		return req
	}
	body := EnsurePassthroughStreamUsage(req.Method, req.Path, req.Body)
	if bytes.Equal(body, req.Body) {
		return req
	}
	upstream := *req
	upstream.Body = body
	return &upstream
}

// WithPassthroughStreamUsage is withPassthroughStreamUsage for providers that speak the OpenAI
// wire format on their own passthrough route.
func WithPassthroughStreamUsage(req *schemas.BifrostPassthroughRequest) *schemas.BifrostPassthroughRequest {
	return withPassthroughStreamUsage(req)
}

func (provider *OpenAIProvider) PassthroughStream(
	ctx *schemas.BifrostContext,
	postHookRunner schemas.PostHookRunner,
	postHookSpanFinalizer func(context.Context),
	key schemas.Key,
	req *schemas.BifrostPassthroughRequest,
) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	if err := providerUtils.CheckOperationAllowed(schemas.OpenAI, provider.customProviderConfig, schemas.PassthroughStreamRequest); err != nil {
		return nil, err
	}
	key, keyErr := provider.resolveKey(ctx, key)
	if keyErr != nil {
		return nil, keyErr
	}

	providerUtils.SetStreamIdleTimeoutIfEmpty(ctx, provider.networkConfig.StreamIdleTimeoutInSeconds)
	url, err := provider.buildPassthroughURL(req)
	if err != nil {
		return nil, providerUtils.NewBifrostBadRequestError(err.Error())
	}

	fasthttpReq := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()
	resp.StreamBody = true
	defer fasthttp.ReleaseRequest(fasthttpReq)

	fasthttpReq.Header.SetMethod(req.Method)
	fasthttpReq.SetRequestURI(url)

	providerUtils.SetExtraHeaders(ctx, fasthttpReq, provider.networkConfig.ExtraHeaders, nil)

	providerUtils.StripCallerAuthForInsecureURL(url, req.SafeHeaders)
	for k, v := range req.SafeHeaders {
		fasthttpReq.Header.Set(k, v)
	}

	fasthttpReq.Header.Set("Connection", "close")

	if key.Value.GetValue() != "" {
		fasthttpReq.Header.Set("Authorization", "Bearer "+key.Value.GetValue())
	}

	req = withPassthroughStreamUsage(req)
	if err := providerUtils.SetPassthroughRequestBody(fasthttpReq, req); err != nil {
		return nil, providerUtils.NewBifrostOperationError(err.Error(), err)
	}

	activeClient := providerUtils.PrepareResponseStreaming(ctx, provider.streamingClient, resp)

	startTime := time.Now()

	err = providerUtils.DoStreamingRequest(ctx, activeClient, fasthttpReq, resp)
	latency := time.Since(startTime)
	if err != nil {
		providerUtils.ReleaseStreamingResponse(ctx, resp)
		if errors.Is(err, context.Canceled) {
			return nil, providerUtils.SetErrorLatency(&schemas.BifrostError{
				IsBifrostError: false,
				Error: &schemas.ErrorField{
					Type:    schemas.Ptr(schemas.RequestCancelled),
					Message: schemas.ErrRequestCancelled,
					Error:   err,
				},
			}, latency)
		}
		if errors.Is(err, fasthttp.ErrTimeout) || errors.Is(err, context.DeadlineExceeded) {
			return nil, providerUtils.SetErrorLatency(providerUtils.NewBifrostTimeoutError(schemas.ErrProviderRequestTimedOut, err), latency)
		}
		return nil, providerUtils.SetErrorLatency(providerUtils.NewBifrostOperationError(schemas.ErrProviderDoRequest, err), latency)
	}

	headers := providerUtils.ExtractPassthroughProviderResponseHeaders(resp)
	ctx.SetValue(schemas.BifrostContextKeyProviderResponseHeaders, headers)

	rawBodyStream := resp.BodyStream()
	if rawBodyStream == nil {
		providerUtils.ReleaseStreamingResponse(ctx, resp)
		return nil, providerUtils.NewBifrostOperationError(
			"provider returned an empty stream body",
			fmt.Errorf("provider returned an empty stream body"))
	}

	usageRequestBody := providerUtils.PassthroughUsageRequestBody(req)
	// Forward raw chunks to the client and extract usage incrementally per SSE event —
	return providerUtils.StreamPassthrough(
		ctx, postHookRunner, postHookSpanFinalizer, resp, rawBodyStream,
		providerUtils.PassthroughStreamParams{
			StatusCode:       resp.StatusCode(),
			Headers:          headers,
			Path:             req.Path,
			RawRequest:       req.Body,
			CancellationBody: providerUtils.PassthroughJSONBody(fasthttpReq, req.Body),
			StartTime:        startTime,
			Logger:           provider.logger,
			HasUsage:         HasOpenAIPassthroughUsage,
			EndsStream:       EndsOpenAIPassthroughStream,
			Observe: func(event []byte) *schemas.BifrostPassthroughUsage {
				return ExtractOpenAIPassthroughUsage(req.Method, req.Path, usageRequestBody, event)
			},
		},
	), nil
}
