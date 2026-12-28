// Package anthropic implements the Anthropic provider for the Bifrost API.
package anthropic

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/bytedance/sonic"

	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	schemas "github.com/maximhq/bifrost/core/schemas"
	"github.com/valyala/fasthttp"
)

// AnthropicProvider implements the Provider interface for Anthropic's Claude API.
type AnthropicProvider struct {
	logger               schemas.Logger                // Logger for provider operations
	client               *fasthttp.Client              // HTTP client for unary API requests (ReadTimeout bounds overall response)
	streamingClient      *fasthttp.Client              // HTTP client for streaming API requests (no ReadTimeout; idle governed by NewIdleTimeoutReader)
	apiVersion           string                        // API version for the provider
	networkConfig        schemas.NetworkConfig         // Network configuration including extra headers
	sendBackRawRequest   bool                          // Whether to include raw request in BifrostResponse
	sendBackRawResponse  bool                          // Whether to include raw response in BifrostResponse
	customProviderConfig *schemas.CustomProviderConfig // Custom provider config

	authHTTPClient           *http.Client // Client for workload identity token exchanges, routed through proxy_config
	workloadIdentityTokenURL string       // Token exchange endpoint under the base URL
}

// anthropicMessageResponsePool provides a pool for Anthropic chat response objects.
var anthropicMessageResponsePool = sync.Pool{
	New: func() interface{} {
		return &AnthropicMessageResponse{}
	},
}

// anthropicTextResponsePool provides a pool for Anthropic text response objects.
var anthropicTextResponsePool = sync.Pool{
	New: func() interface{} {
		return &AnthropicTextResponse{}
	},
}

// AcquireAnthropicMessageResponse gets an Anthropic chat response from the pool.
func AcquireAnthropicMessageResponse() *AnthropicMessageResponse {
	resp := anthropicMessageResponsePool.Get().(*AnthropicMessageResponse)
	*resp = AnthropicMessageResponse{} // Reset the struct
	return resp
}

// ReleaseAnthropicMessageResponse returns an Anthropic chat response to the pool.
func ReleaseAnthropicMessageResponse(resp *AnthropicMessageResponse) {
	if resp != nil {
		anthropicMessageResponsePool.Put(resp)
	}
}

// acquireAnthropicTextResponse gets an Anthropic text response from the pool.
func acquireAnthropicTextResponse() *AnthropicTextResponse {
	resp := anthropicTextResponsePool.Get().(*AnthropicTextResponse)
	*resp = AnthropicTextResponse{} // Reset the struct
	return resp
}

// releaseAnthropicTextResponse returns an Anthropic text response to the pool.
func releaseAnthropicTextResponse(resp *AnthropicTextResponse) {
	if resp != nil {
		anthropicTextResponsePool.Put(resp)
	}
}

// NewAnthropicProvider creates a new Anthropic provider instance.
// It initializes the HTTP client with the provided configuration and sets up response pools.
// The client is configured with timeouts, concurrency limits, and optional proxy settings.
func NewAnthropicProvider(config *schemas.ProviderConfig, logger schemas.Logger) *AnthropicProvider {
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

	// Pre-warm response pools
	for i := 0; i < config.ConcurrencyAndBufferSize.Concurrency; i++ {
		anthropicTextResponsePool.Put(&AnthropicTextResponse{})
		anthropicMessageResponsePool.Put(&AnthropicMessageResponse{})
	}

	// Configure proxy and retry policy
	client = providerUtils.ConfigureProxy(client, config.ProxyConfig, logger)
	client = providerUtils.ConfigureDialer(client, config.NetworkConfig.AllowPrivateNetwork)
	client = providerUtils.ConfigureTLS(client, config.NetworkConfig, logger)
	streamingClient := providerUtils.BuildStreamingClient(client)
	// Set default BaseURL if not provided
	if config.NetworkConfig.BaseURL == "" {
		config.NetworkConfig.BaseURL = "https://api.anthropic.com"
	}
	config.NetworkConfig.BaseURL = strings.TrimRight(config.NetworkConfig.BaseURL, "/")

	return &AnthropicProvider{
		logger:               logger,
		client:               client,
		streamingClient:      streamingClient,
		apiVersion:           "2023-06-01",
		networkConfig:        config.NetworkConfig,
		sendBackRawRequest:   config.SendBackRawRequest,
		sendBackRawResponse:  config.SendBackRawResponse,
		customProviderConfig: config.CustomProviderConfig,

		authHTTPClient:           newWorkloadIdentityHTTPClient(config, logger),
		workloadIdentityTokenURL: config.NetworkConfig.BaseURL + workloadIdentityTokenPath,
	}
}

// GetProviderKey returns the provider identifier for Anthropic.
func (provider *AnthropicProvider) GetProviderKey() schemas.ModelProvider {
	return providerUtils.GetProviderName(schemas.Anthropic, provider.customProviderConfig)
}

// buildRequestURL constructs the full request URL using the provider's configuration.
func (provider *AnthropicProvider) buildRequestURL(ctx *schemas.BifrostContext, defaultPath string, requestType schemas.RequestType) string {
	path, isCompleteURL := providerUtils.GetRequestPath(ctx, defaultPath, provider.customProviderConfig, requestType)
	if isCompleteURL {
		return path
	}
	return provider.networkConfig.BaseURL + path
}

func setAnthropicRequestBody(ctx *schemas.BifrostContext, req *fasthttp.Request, body []byte) bool {
	// Keep one request-body path for both modes:
	// - normal mode: send converted JSON/multipart bytes
	// - large payload mode: stream original client body reader
	// Example failure prevented: duplicating large uploads in memory after passthrough
	// was already activated at transport layer.
	usedLargePayloadBody := providerUtils.ApplyLargePayloadRequestBodyWithModelNormalization(ctx, req, schemas.Anthropic)
	if !usedLargePayloadBody {
		// Time the payload copy as "request-marshal" so it lands in the marshal bucket
		// instead of the provider-internal residual.
		mt, mh := providerUtils.StartPhaseSpan(ctx, "request-marshal")
		req.SetBody(body)
		if mt != nil {
			mt.EndSpan(mh, schemas.SpanStatusOk, "")
		}
	}
	return usedLargePayloadBody
}

func extractAnthropicResponsesUsageFromPrefetch(data []byte) *schemas.ResponsesResponseUsage {
	node, err := sonic.Get(data, "usage")
	if err != nil {
		return nil
	}
	raw, _ := node.Raw()
	if raw == "" {
		return nil
	}
	var usage struct {
		InputTokens  int `json:"input_tokens"`
		OutputTokens int `json:"output_tokens"`
	}
	if err := sonic.UnmarshalString(raw, &usage); err != nil {
		return nil
	}
	return &schemas.ResponsesResponseUsage{
		InputTokens:  usage.InputTokens,
		OutputTokens: usage.OutputTokens,
		TotalTokens:  usage.InputTokens + usage.OutputTokens,
	}
}

// anthropicRequestHeaders builds the auth/version headers for an Anthropic request: the API
// version plus the key's credential when a key is present and Claude Code max-mode is off. Shared by the
// provider's unary (completeRequest / HandleAnthropic*Request) and streaming paths.
func (provider *AnthropicProvider) anthropicRequestHeaders(ctx *schemas.BifrostContext, key schemas.Key) map[string]string {
	headers := map[string]string{
		"anthropic-version": provider.apiVersion,
	}
	if key.Value.GetValue() != "" && !IsClaudeCodeMaxMode(ctx) {
		setKeyAuthHeaders(headers, key)
	}
	return headers
}

// setKeyAuthHeaders writes a resolved key's credential into a headers map: a workload identity
// token as an OAuth bearer with the OAuth beta, which the request helpers merge into the computed
// anthropic-beta, otherwise the static value as x-api-key.
func setKeyAuthHeaders(headers map[string]string, key schemas.Key) {
	if key.AnthropicKeyConfig.HasWorkloadIdentity() {
		headers["Authorization"] = "Bearer " + key.Value.GetValue()
		headers[AnthropicBetaHeader] = AnthropicOAuthBetaHeader
		return
	}
	headers["x-api-key"] = key.Value.GetValue()
}

// setKeyAuth is setKeyAuthHeaders for a request built directly. Call it after anything that sets
// anthropic-beta outright, since the OAuth beta is appended to whatever is there.
func setKeyAuth(req *fasthttp.Request, key schemas.Key) {
	if key.AnthropicKeyConfig.HasWorkloadIdentity() {
		req.Header.Set("Authorization", "Bearer "+key.Value.GetValue())
		appendBetaHeader(req, AnthropicOAuthBetaHeader)
		return
	}
	req.Header.Set("x-api-key", key.Value.GetValue())
}

// completeRequest sends a non-streaming Anthropic Messages API request over fasthttp and
// returns the buffered response body, latency, and provider response headers. It is the single
// unary request core for the package: the exported HandleAnthropic*Request handlers call it
// (then parse), and the provider's TextCompletion / CountTokens paths call it directly. It
// mirrors the request shaping of HandleAnthropicChatCompletionStreaming (header application,
// beta filtering, large-payload request body, large-response detection) but reads a full
// response instead of a stream. Auth and version headers are supplied by the caller via the
// headers map. On a large response it returns a nil body and signals via the
// BifrostContextKeyLargeResponseMode context value (set by FinalizeResponseWithLargeDetection).
func completeRequest(
	ctx *schemas.BifrostContext,
	client *fasthttp.Client,
	url string,
	jsonBody []byte,
	headers map[string]string,
	extraHeaders map[string]schemas.SecretVar,
	betaHeaderOverrides map[string]bool,
	providerName schemas.ModelProvider,
	requestType schemas.RequestType,
	signer providerUtils.BodySigner,
	logger schemas.Logger,
) ([]byte, time.Duration, map[string]string, *schemas.BifrostError) {
	req := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseRequest(req)
	respOwned := true
	defer func() {
		if respOwned {
			fasthttp.ReleaseResponse(resp)
		}
	}()

	req.SetRequestURI(url)
	req.Header.SetMethod(http.MethodPost)

	// Set network-config extra headers, excluding anthropic-beta (set explicitly below).
	providerUtils.SetExtraHeaders(ctx, req, extraHeaders, []string{AnthropicBetaHeader})
	// OAuth passthrough: forward the caller's raw headers, whose token is the upstream
	// credential. Skips anthropic-beta — MergeBetaHeaders below owns the final value.
	providerUtils.SetPassthroughHeaders(ctx, req, providerName, []string{AnthropicBetaHeader})

	// Force JSON content type after extra headers so network config can't override it
	// (matches the original per-provider completeRequest ordering).
	req.Header.SetContentType("application/json")

	if betaHeaders := FilterBetaHeadersForProvider(MergeBetaHeaders(ctx, extraHeaders), providerName, betaHeaderOverrides); len(betaHeaders) > 0 {
		req.Header.Set(AnthropicBetaHeader, strings.Join(betaHeaders, ","))
	} else {
		req.Header.Del(AnthropicBetaHeader)
	}

	// Apply caller-supplied auth/version headers last so they win over network-config headers.
	// An anthropic-beta among them (the OAuth beta a bearer needs) is merged, not replaced.
	for key, value := range headers {
		if key == AnthropicBetaHeader {
			appendBetaHeader(req, value)
			continue
		}
		req.Header.Set(key, value)
	}

	usedLargePayloadBody := setAnthropicRequestBody(ctx, req, jsonBody)

	// Sign the exact body bytes set on the request, when a signer is supplied (e.g. AWS SigV4
	// for Bedrock Mantle). Done after the body is set so the signature covers what is actually sent.
	if signer != nil {
		// SigV4 hashes the payload into x-amz-content-sha256 and AWS rejects a request whose
		// body does not match that hash, so the exact bytes must be known before sending.
		// In large payload mode the body is a one-shot stream: req.Body() materializes it into
		// the request buffer, which keeps the signed bytes and the sent bytes identical.
		// Example failure this prevents: signing the converted body while the client body
		// streams upstream, which AWS rejects as 403 SignatureDoesNotMatch.
		signedBody := jsonBody
		if usedLargePayloadBody {
			signedBody = req.Body()
		}
		sigHeaders, bErr := signer(signedBody)
		if bErr != nil {
			return nil, 0, nil, bErr
		}
		for k, v := range sigHeaders {
			req.Header.Set(k, v)
		}
	}

	requestClient := client
	responseThreshold, _ := ctx.Value(schemas.BifrostContextKeyLargeResponseThreshold).(int64)
	isCountTokens := requestType == schemas.CountTokensRequest
	// Count-tokens responses are always tiny — skip the large-response streaming client so the
	// response is buffered normally.
	if responseThreshold > 0 && !isCountTokens {
		resp.StreamBody = true
		requestClient = providerUtils.BuildLargeResponseClient(client, responseThreshold)
	}

	// Send the request
	latency, bifrostErr, wait := providerUtils.MakeRequestWithContext(ctx, requestClient, req, resp)
	defer wait()
	if usedLargePayloadBody {
		providerUtils.DrainLargePayloadRemainder(ctx)
	}
	if bifrostErr != nil {
		return nil, latency, nil, bifrostErr
	}

	// Extract provider response headers before status check so error responses also forward them.
	// Time the header copy as "response-finalize" so it lands in that bucket instead of the
	// provider-internal residual.
	ft, fh := providerUtils.StartPhaseSpan(ctx, "response-finalize")
	providerResponseHeaders := providerUtils.ExtractProviderResponseHeaders(resp)
	if ft != nil {
		ft.EndSpan(fh, schemas.SpanStatusOk, "")
	}

	// Handle error response — materialize stream body for error parsing
	if resp.StatusCode() != fasthttp.StatusOK {
		providerUtils.MaterializeStreamErrorBody(ctx, resp)
		logger.Debug("error from %s provider: status %d", providerName, resp.StatusCode())
		return nil, latency, providerResponseHeaders, providerUtils.SetErrorLatency(ParseAnthropicError(resp), latency)
	}

	// Count-tokens uses a buffered response (large-response streaming skipped above).
	if isCountTokens {
		body, err := providerUtils.CheckAndDecodeBody(resp)
		if err != nil {
			return nil, latency, providerResponseHeaders, providerUtils.NewBifrostOperationError(schemas.ErrProviderResponseDecode, err)
		}
		return body, latency, providerResponseHeaders, nil
	}

	// Delegate large response detection + normal buffered path to shared utility
	body, isLarge, respErr := providerUtils.FinalizeResponseWithLargeDetection(ctx, resp, logger)
	if respErr != nil {
		return nil, latency, providerResponseHeaders, respErr
	}
	if isLarge {
		respOwned = false
		return nil, latency, providerResponseHeaders, nil
	}
	return body, latency, providerResponseHeaders, nil
}

// listModelsByKey performs a list models request for a single key.
// Returns the response and latency, or an error if the request fails.
func (provider *AnthropicProvider) listModelsByKey(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostListModelsRequest) (*schemas.BifrostListModelsResponse, *schemas.BifrostError) {
	// Resolved per key, so a key whose token cannot be minted fails its own listing and is
	// reported in KeyStatuses like any other failing key.
	if keyErr := provider.resolveKey(ctx, &key); keyErr != nil {
		return nil, keyErr
	}

	// Create request
	req := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseRequest(req)
	defer fasthttp.ReleaseResponse(resp)

	// Set any extra headers from network config
	providerUtils.SetExtraHeaders(ctx, req, provider.networkConfig.ExtraHeaders, nil)

	// Build URL using centralized URL construction
	req.SetRequestURI(provider.buildRequestURL(ctx, fmt.Sprintf("/v1/models?limit=%d", schemas.DefaultPageSize), schemas.ListModelsRequest))
	req.Header.SetMethod(http.MethodGet)
	req.Header.SetContentType("application/json")
	if key.Value.GetValue() != "" {
		setKeyAuth(req, key)
	}
	req.Header.Set("anthropic-version", provider.apiVersion)

	// Make request
	latency, bifrostErr, wait := providerUtils.MakeRequestWithContext(ctx, provider.client, req, resp)
	defer wait()
	if bifrostErr != nil {
		return nil, bifrostErr
	}

	// Store provider response headers in context before status check so error responses also forward them
	ctx.SetValue(schemas.BifrostContextKeyProviderResponseHeaders, providerUtils.ExtractProviderResponseHeaders(resp))

	// Handle error response
	if resp.StatusCode() != fasthttp.StatusOK {
		return nil, providerUtils.SetErrorLatency(provider.parseKeyError(key, resp), latency)
	}

	// Parse Anthropic's response
	var anthropicResponse AnthropicListModelsResponse
	rawRequest, rawResponse, bifrostErr := providerUtils.HandleProviderResponse(resp.Body(), &anthropicResponse, nil, providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest), providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse))
	if bifrostErr != nil {
		return nil, bifrostErr
	}

	// Create final response
	response := anthropicResponse.ToBifrostListModelsResponse(provider.GetProviderKey(), key.Models, key.BlacklistedModels, key.Aliases, request.Unfiltered)
	response.ExtraFields.Latency = latency.Milliseconds()

	// Set raw request if enabled
	if providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest) {
		response.ExtraFields.RawRequest = rawRequest
	}

	// Set raw response if enabled
	if providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse) {
		response.ExtraFields.RawResponse = rawResponse
	}

	return response, nil
}

// ListModels performs a list models request to Anthropic's API.
// It fetches models using all provided keys and aggregates the results.
// Uses a best-effort approach: continues with remaining keys even if some fail.
// Requests are made concurrently for improved performance.
func (provider *AnthropicProvider) ListModels(ctx *schemas.BifrostContext, keys []schemas.Key, request *schemas.BifrostListModelsRequest) (*schemas.BifrostListModelsResponse, *schemas.BifrostError) {
	if err := providerUtils.CheckOperationAllowed(schemas.Anthropic, provider.customProviderConfig, schemas.ListModelsRequest); err != nil {
		return nil, err
	}
	if provider.customProviderConfig != nil && provider.customProviderConfig.IsKeyLess {
		return providerUtils.HandleKeylessListModelsRequest(schemas.Anthropic, func() (*schemas.BifrostListModelsResponse, *schemas.BifrostError) {
			return provider.listModelsByKey(ctx, schemas.Key{Models: schemas.WhiteList{"*"}}, request)
		})
	}
	return providerUtils.HandleMultipleListModelsRequests(
		ctx,
		keys,
		request,
		provider.listModelsByKey,
	)
}

// ModelRetrieve retrieves a single model's metadata from Anthropic's API.
// Anthropic resolves an alias here, so the returned ID can differ from the one requested.
func (provider *AnthropicProvider) ModelRetrieve(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostModelRetrieveRequest) (*schemas.BifrostModelRetrieveResponse, *schemas.BifrostError) {
	if err := providerUtils.CheckOperationAllowed(schemas.Anthropic, provider.customProviderConfig, schemas.ModelRetrieveRequest); err != nil {
		return nil, err
	}
	if request == nil || request.Model == "" {
		return nil, providerUtils.NewBifrostOperationError("model is required", nil)
	}
	escapedModel, idErr := providerUtils.EscapeResourceID(request.Model, "model")
	if idErr != nil {
		return nil, idErr
	}
	if keyErr := provider.resolveKey(ctx, &key); keyErr != nil {
		return nil, keyErr
	}

	// Create request
	req := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseRequest(req)
	defer fasthttp.ReleaseResponse(resp)

	// Set any extra headers from network config
	providerUtils.SetExtraHeaders(ctx, req, provider.networkConfig.ExtraHeaders, nil)

	req.SetRequestURI(provider.buildRequestURL(ctx, "/v1/models/"+escapedModel, schemas.ModelRetrieveRequest))
	req.Header.SetMethod(http.MethodGet)
	req.Header.SetContentType("application/json")
	if key.Value.GetValue() != "" {
		setKeyAuth(req, key)
	}
	req.Header.Set("anthropic-version", provider.apiVersion)

	// Make request
	latency, bifrostErr, wait := providerUtils.MakeRequestWithContext(ctx, provider.client, req, resp)
	defer wait()
	if bifrostErr != nil {
		return nil, bifrostErr
	}

	// Store provider response headers in context before status check so error responses also forward them
	providerResponseHeaders := providerUtils.ExtractProviderResponseHeaders(resp)
	ctx.SetValue(schemas.BifrostContextKeyProviderResponseHeaders, providerResponseHeaders)

	// Handle error response
	if resp.StatusCode() != fasthttp.StatusOK {
		return nil, providerUtils.SetErrorLatency(provider.parseKeyError(key, resp), latency)
	}

	sendBackRawRequest := providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest)
	sendBackRawResponse := providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse)

	var anthropicModel AnthropicModel
	rawRequest, rawResponse, bifrostErr := providerUtils.HandleProviderResponse(resp.Body(), &anthropicModel, nil, sendBackRawRequest, sendBackRawResponse)
	if bifrostErr != nil {
		return nil, providerUtils.SetErrorLatency(bifrostErr, latency)
	}

	response := anthropicModel.ToBifrostModelRetrieveResponse(provider.GetProviderKey())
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

// TextCompletion performs a text completion request to Anthropic's API.
// It formats the request, sends it to Anthropic, and processes the response.
// Returns a BifrostResponse containing the completion results or an error if the request fails.
func (provider *AnthropicProvider) TextCompletion(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostTextCompletionRequest) (*schemas.BifrostTextCompletionResponse, *schemas.BifrostError) {
	if err := providerUtils.CheckOperationAllowed(schemas.Anthropic, provider.customProviderConfig, schemas.TextCompletionRequest); err != nil {
		return nil, err
	}
	if keyErr := provider.resolveKey(ctx, &key); keyErr != nil {
		return nil, keyErr
	}

	// Convert to Anthropic format using the centralized converter
	jsonData, err := providerUtils.CheckContextAndGetRequestBody(
		ctx,
		request,
		func() (*AnthropicTextRequest, error) {
			return ToAnthropicTextCompletionRequest(request), nil
		})
	if err != nil {
		return nil, err
	}

	// Use struct directly for JSON marshaling (no beta headers for text completion)
	responseBody, latency, providerResponseHeaders, err := completeRequest(ctx, provider.client, provider.buildRequestURL(ctx, "/v1/complete", schemas.TextCompletionRequest), jsonData, provider.anthropicRequestHeaders(ctx, key), provider.networkConfig.ExtraHeaders, provider.networkConfig.BetaHeaderOverrides, provider.GetProviderKey(), schemas.TextCompletionRequest, nil, provider.logger)
	if providerResponseHeaders != nil {
		ctx.SetValue(schemas.BifrostContextKeyProviderResponseHeaders, providerResponseHeaders)
	}
	if err != nil {
		provider.dropRejectedTokenOnError(key, err)
		return nil, providerUtils.EnrichError(ctx, err, jsonData, nil, provider.sendBackRawRequest, provider.sendBackRawResponse, latency)
	}

	// Large response mode: return lightweight response with metadata only
	if isLargeResp, _ := ctx.Value(schemas.BifrostContextKeyLargeResponseMode).(bool); isLargeResp {
		return &schemas.BifrostTextCompletionResponse{
			Model: request.Model,
			ExtraFields: schemas.BifrostResponseExtraFields{
				Latency:                 latency.Milliseconds(),
				ProviderResponseHeaders: providerResponseHeaders,
			},
		}, nil
	}

	// Create response object from pool
	response := acquireAnthropicTextResponse()
	defer releaseAnthropicTextResponse(response)

	rawRequest, rawResponse, bifrostErr := providerUtils.HandleProviderResponseCtx(ctx, responseBody, response, jsonData, providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest), providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse))
	if bifrostErr != nil {
		return nil, providerUtils.EnrichError(ctx, bifrostErr, jsonData, responseBody, provider.sendBackRawRequest, provider.sendBackRawResponse, latency)
	}

	convTracer, convHandle := providerUtils.StartResponseConvertorSpan(ctx)
	bifrostResponse := response.ToBifrostTextCompletionResponse()
	if convTracer != nil {
		convTracer.EndSpan(convHandle, schemas.SpanStatusOk, "")
	}

	// Set ExtraFields
	bifrostResponse.ExtraFields.Latency = latency.Milliseconds()
	bifrostResponse.ExtraFields.ProviderResponseHeaders = providerResponseHeaders

	// Set raw request if enabled
	if providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest) {
		bifrostResponse.ExtraFields.RawRequest = rawRequest
	}

	// Set raw response if enabled
	if providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse) {
		bifrostResponse.ExtraFields.RawResponse = rawResponse
	}

	return bifrostResponse, nil
}

// TextCompletionStream performs a streaming text completion request to Anthropic's API.
// It formats the request, sends it to Anthropic, and processes the response.
// Returns a channel of BifrostStreamChunk objects or an error if the request fails.
func (provider *AnthropicProvider) TextCompletionStream(ctx *schemas.BifrostContext, postHookRunner schemas.PostHookRunner, postHookSpanFinalizer func(context.Context), key schemas.Key, request *schemas.BifrostTextCompletionRequest) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.TextCompletionStreamRequest, provider.GetProviderKey())
}

// ChatCompletion performs a chat completion request to Anthropic's API.
// It formats the request, sends it to Anthropic, and processes the response.
// Returns a BifrostResponse containing the completion results or an error if the request fails.
func (provider *AnthropicProvider) ChatCompletion(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostChatRequest) (*schemas.BifrostChatResponse, *schemas.BifrostError) {
	if err := providerUtils.CheckOperationAllowed(schemas.Anthropic, provider.customProviderConfig, schemas.ChatCompletionRequest); err != nil {
		return nil, err
	}
	if keyErr := provider.resolveKey(ctx, &key); keyErr != nil {
		return nil, keyErr
	}
	response, bifrostErr := HandleAnthropicChatCompletionRequest(
		ctx,
		provider.client,
		provider.buildRequestURL(ctx, "/v1/messages", schemas.ChatCompletionRequest),
		request,
		AnthropicRequestBuildConfig{
			Provider:                  schemas.Anthropic,
			IsStreaming:               false,
			BetaHeaderOverrides:       provider.networkConfig.BetaHeaderOverrides,
			ShouldSendBackRawRequest:  provider.sendBackRawRequest,
			ShouldSendBackRawResponse: provider.sendBackRawResponse,
		},
		provider.anthropicRequestHeaders(ctx, key),
		provider.networkConfig.ExtraHeaders,
		nil,
		provider.logger,
	)
	provider.dropRejectedTokenOnError(key, bifrostErr)
	return response, bifrostErr
}

// HandleAnthropicChatCompletionRequest builds the Anthropic Messages chat request body from
// config, performs a non-streaming request, and parses the native Anthropic response into a
// BifrostChatResponse. It is the unary counterpart to HandleAnthropicChatCompletionStreaming,
// shared by the Anthropic, Azure, Vertex, and Bedrock providers. Callers supply the request,
// the per-provider build config (Provider, Model, ShouldSendBackRaw*, BetaHeaderOverrides),
// the request URL, and the auth/version headers (x-api-key, Bearer, SigV4, anthropic-version)
// via the headers map; beta headers are filtered for config.Provider.
func HandleAnthropicChatCompletionRequest(
	ctx *schemas.BifrostContext,
	client *fasthttp.Client,
	url string,
	request *schemas.BifrostChatRequest,
	config AnthropicRequestBuildConfig,
	headers map[string]string,
	extraHeaders map[string]schemas.SecretVar,
	signer providerUtils.BodySigner,
	logger schemas.Logger,
) (*schemas.BifrostChatResponse, *schemas.BifrostError) {
	jsonBody, bifrostErr := BuildAnthropicChatRequestBody(ctx, request, config)
	if bifrostErr != nil {
		return nil, bifrostErr
	}

	// Use struct directly for JSON marshaling
	responseBody, latency, providerResponseHeaders, bifrostErr := completeRequest(ctx, client, url, jsonBody, headers, extraHeaders, config.BetaHeaderOverrides, config.Provider, schemas.ChatCompletionRequest, signer, logger)
	if providerResponseHeaders != nil {
		ctx.SetValue(schemas.BifrostContextKeyProviderResponseHeaders, providerResponseHeaders)
	}
	if bifrostErr != nil {
		return nil, providerUtils.EnrichError(ctx, bifrostErr, jsonBody, nil, config.ShouldSendBackRawRequest, config.ShouldSendBackRawResponse, latency)
	}

	// Large response mode: return lightweight response with metadata only.
	if isLargeResp, _ := ctx.Value(schemas.BifrostContextKeyLargeResponseMode).(bool); isLargeResp {
		return &schemas.BifrostChatResponse{
			Model: request.Model,
			ExtraFields: schemas.BifrostResponseExtraFields{
				Latency:                 latency.Milliseconds(),
				ProviderResponseHeaders: providerResponseHeaders,
			},
		}, nil
	}

	// Create response object from pool
	response := AcquireAnthropicMessageResponse()
	defer ReleaseAnthropicMessageResponse(response)

	rawRequest, rawResponse, bifrostErr := providerUtils.HandleProviderResponseCtx(ctx, responseBody, response, jsonBody, providerUtils.ShouldSendBackRawRequest(ctx, config.ShouldSendBackRawRequest), providerUtils.ShouldSendBackRawResponse(ctx, config.ShouldSendBackRawResponse))
	if bifrostErr != nil {
		return nil, providerUtils.EnrichError(ctx, bifrostErr, jsonBody, responseBody, config.ShouldSendBackRawRequest, config.ShouldSendBackRawResponse, latency)
	}
	// Create final response
	convTracer, convHandle := providerUtils.StartResponseConvertorSpan(ctx)
	bifrostResponse := response.ToBifrostChatResponse(ctx)
	if convTracer != nil {
		convTracer.EndSpan(convHandle, schemas.SpanStatusOk, "")
	}
	if bifrostResponse.Usage != nil {
		recordAnthropicContainerSession(&bifrostResponse.Usage.ToolUsage, jsonBody, response.Container)
	}

	// Set ExtraFields
	bifrostResponse.ExtraFields.Latency = latency.Milliseconds()
	bifrostResponse.ExtraFields.ProviderResponseHeaders = providerResponseHeaders
	// Set raw request if enabled
	if providerUtils.ShouldSendBackRawRequest(ctx, config.ShouldSendBackRawRequest) {
		bifrostResponse.ExtraFields.RawRequest = rawRequest
	}
	// Set raw response if enabled
	if providerUtils.ShouldSendBackRawResponse(ctx, config.ShouldSendBackRawResponse) {
		bifrostResponse.ExtraFields.RawResponse = rawResponse
	}
	return bifrostResponse, nil
}

// ChatCompletionStream performs a streaming chat completion request to the Anthropic API.
// It supports real-time streaming of responses using Server-Sent Events (SSE).
// Returns a channel containing BifrostStreamChunk objects representing the stream or an error if the request fails.
func (provider *AnthropicProvider) ChatCompletionStream(ctx *schemas.BifrostContext, postHookRunner schemas.PostHookRunner, postHookSpanFinalizer func(context.Context), key schemas.Key, request *schemas.BifrostChatRequest) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	if err := providerUtils.CheckOperationAllowed(schemas.Anthropic, provider.customProviderConfig, schemas.ChatCompletionStreamRequest); err != nil {
		return nil, err
	}
	if keyErr := provider.resolveKey(ctx, &key); keyErr != nil {
		return nil, keyErr
	}

	jsonData, bifrostErr := BuildAnthropicChatRequestBody(ctx, request, AnthropicRequestBuildConfig{
		Provider:                  schemas.Anthropic,
		IsStreaming:               true,
		ShouldSendBackRawRequest:  provider.sendBackRawRequest,
		ShouldSendBackRawResponse: provider.sendBackRawResponse,
	})
	if bifrostErr != nil {
		return nil, bifrostErr
	}

	// Prepare Anthropic headers
	headers := map[string]string{
		"Content-Type":      "application/json",
		"anthropic-version": provider.apiVersion,
		"Accept":            "text/event-stream",
		"Cache-Control":     "no-cache",
	}

	if key.Value.GetValue() != "" && !IsClaudeCodeMaxMode(ctx) {
		setKeyAuthHeaders(headers, key)
	}

	// Use shared Anthropic streaming logic
	stream, bifrostErr := HandleAnthropicChatCompletionStreaming(
		ctx,
		provider.streamingClient,
		provider.buildRequestURL(ctx, "/v1/messages", schemas.ChatCompletionStreamRequest),
		jsonData,
		headers,
		provider.networkConfig.ExtraHeaders,
		provider.networkConfig.StreamIdleTimeoutInSeconds,
		provider.networkConfig.BetaHeaderOverrides,
		providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest),
		providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse),
		provider.GetProviderKey(),
		postHookRunner,
		nil,
		nil,
		provider.logger,
		postHookSpanFinalizer,
	)
	provider.dropRejectedTokenOnError(key, bifrostErr)
	return stream, bifrostErr
}

// normalizeCachedUsage folds the accumulated cached read/write token counts into
// the top-level prompt and total counters. Anthropic reports these per-request
// totals only after the full stream, so the streaming accumulator must apply the
// same fold before billing - including on a mid-stream cancel/timeout. The += is
// not idempotent; callers guard with a flag to apply it exactly once.
func normalizeCachedUsage(usage *schemas.BifrostLLMUsage) {
	if usage == nil || usage.PromptTokensDetails == nil {
		return
	}
	cached := usage.PromptTokensDetails.CachedReadTokens + usage.PromptTokensDetails.CachedWriteTokens
	usage.PromptTokens += cached
	usage.TotalTokens += cached
}

// anthropicPromptCountersAll marks every prompt-side usage counter as reported.
const anthropicPromptCountersAll = anthropicPromptCounterInputTokens |
	anthropicPromptCounterCacheCreationInputTokens |
	anthropicPromptCounterCacheReadInputTokens |
	anthropicPromptCounterCacheCreation

// reportedAnthropicStreamPromptCounters returns which prompt-side counters a
// stream event's usage object actually carried, so the accumulators can treat
// each usage object as a snapshot that overwrites only what it reports -- the
// rule the official SDK accumulators apply.
//
// Upstreams disagree on how the prompt side is split across the two usage
// frames, and both shapes must bill the same prompt:
//   - Anthropic (and Vertex, Bedrock): message_start carries input_tokens as the
//     uncached part plus the cache counters; message_delta usually carries only
//     output_tokens. Keeping message_start's values is correct.
//   - Some Anthropic-compatible upstreams (kimi-code among them): message_start
//     carries the whole prompt as input_tokens with zero cache counters, and
//     message_delta re-reports input_tokens as the uncached part plus the cache
//     counters. message_delta's values must replace message_start's; keeping the
//     larger input_tokens and then folding the cache counters on top double
//     counts every cached token.
//
// Both reduce to "overwrite what the frame reports", but an omitted key and a
// reported zero decode to the same int, so presence is read from the raw event.
// Nested message.usage (message_start) is the stream's first snapshot, so every
// counter counts as reported there.
func reportedAnthropicStreamPromptCounters(topLevel bool, usage *AnthropicUsage, event []byte) anthropicPromptCounterBit {
	if !topLevel || usage == nil {
		return anthropicPromptCountersAll
	}
	return anthropicPromptCountersAll &^ absentAnthropicPromptCounters(event)
}

// anthropicPromptCounts holds the prompt-side token counters of one stream.
type anthropicPromptCounts struct {
	input, cacheRead, cacheWrite, cacheWrite5m, cacheWrite1h int
}

func (c *anthropicPromptCounts) add(u *AnthropicUsage) {
	c.input += u.InputTokens
	c.cacheRead += u.CacheReadInputTokens
	c.cacheWrite += anthropicCacheCreationTotal(u)
	c.cacheWrite5m += u.CacheCreation.Ephemeral5mInputTokens
	c.cacheWrite1h += u.CacheCreation.Ephemeral1hInputTokens
}

func (c anthropicPromptCounts) hasCache() bool {
	return c.cacheRead != 0 || c.cacheWrite != 0 || c.cacheWrite5m != 0 || c.cacheWrite1h != 0
}

// anthropicStreamPromptUsage tracks one stream's prompt-side usage across its
// usage frames. Top-level counters mirror the reply pass and follow
// reportedAnthropicStreamPromptCounters: a frame overwrites only the counters it
// carried. Compaction passes are billed on top of them (billableAnthropicUsage)
// and are kept apart, because usage.iterations is cumulative: the latest frame
// that lists iterations replaces the compaction share, so a pass repeated on a
// later frame is billed once, and a frame that omits a top-level counter keeps
// the retained count plus the compaction share.
type anthropicStreamPromptUsage struct {
	topLevel, compaction anthropicPromptCounts
}

// observe merges one frame's raw (pre-billable) usage and returns the billable
// prompt counters of the stream so far. topLevel is false for message_start's
// nested message.usage, the stream's first snapshot.
func (s *anthropicStreamPromptUsage) observe(topLevel bool, usage *AnthropicUsage, event []byte) anthropicPromptCounts {
	reported := reportedAnthropicStreamPromptCounters(topLevel, usage, event)
	if reported&anthropicPromptCounterInputTokens != 0 {
		s.topLevel.input = usage.InputTokens
	}
	if reported&anthropicPromptCounterCacheReadInputTokens != 0 {
		s.topLevel.cacheRead = usage.CacheReadInputTokens
	}
	// The 5m/1h split is a breakdown of the write total, so a frame carrying
	// either one sets the total, and the split stands in for an absent total
	// (anthropicCacheCreationTotal), as on every other route.
	if reported&(anthropicPromptCounterCacheCreationInputTokens|anthropicPromptCounterCacheCreation) != 0 {
		s.topLevel.cacheWrite = anthropicCacheCreationTotal(usage)
	}
	if reported&anthropicPromptCounterCacheCreation != 0 {
		s.topLevel.cacheWrite5m = usage.CacheCreation.Ephemeral5mInputTokens
		s.topLevel.cacheWrite1h = usage.CacheCreation.Ephemeral1hInputTokens
	}
	if len(usage.Iterations) > 0 {
		s.compaction = anthropicPromptCounts{}
		for i := range usage.Iterations {
			if it := &usage.Iterations[i]; it.Type != nil && *it.Type == AnthropicUsageIterationTypeCompaction {
				s.compaction.add(it)
			}
		}
	}
	return anthropicPromptCounts{
		input:        s.topLevel.input + s.compaction.input,
		cacheRead:    s.topLevel.cacheRead + s.compaction.cacheRead,
		cacheWrite:   s.topLevel.cacheWrite + s.compaction.cacheWrite,
		cacheWrite5m: s.topLevel.cacheWrite5m + s.compaction.cacheWrite5m,
		cacheWrite1h: s.topLevel.cacheWrite1h + s.compaction.cacheWrite1h,
	}
}

// setAnthropicCacheCounters writes the stream's cache counters onto an
// accumulator's details. A cache-free stream keeps nil details, as before, and
// the 5m/1h split is nil when both parts are zero.
func setAnthropicCacheCounters(read, write *int, split **schemas.ChatCachedWriteTokenDetails, prompt anthropicPromptCounts) {
	*read, *write = prompt.cacheRead, prompt.cacheWrite
	if prompt.cacheWrite5m == 0 && prompt.cacheWrite1h == 0 {
		*split = nil
		return
	}
	*split = &schemas.ChatCachedWriteTokenDetails{CachedWriteTokens5m: prompt.cacheWrite5m, CachedWriteTokens1h: prompt.cacheWrite1h}
}

// accumulateAnthropicStreamUsage merges one stream event's token counters into
// a chat-shaped accumulator. prompt is the stream's prompt-side usage so far
// (see anthropicStreamPromptUsage); the output count is cumulative, so it is
// max-merged. PromptTokens holds the uncached input until normalizeCachedUsage
// folds the cache counters in at stream end.
func accumulateAnthropicStreamUsage(usage *schemas.BifrostLLMUsage, usageToProcess *AnthropicUsage, prompt anthropicPromptCounts) {
	if usage == nil || usageToProcess == nil {
		return
	}
	usage.PromptTokens = prompt.input
	if usageToProcess.OutputTokens > usage.CompletionTokens {
		usage.CompletionTokens = usageToProcess.OutputTokens
	}
	usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
	if usage.PromptTokensDetails == nil {
		if !prompt.hasCache() {
			return
		}
		usage.PromptTokensDetails = &schemas.ChatPromptTokensDetails{}
	}
	details := usage.PromptTokensDetails
	setAnthropicCacheCounters(&details.CachedReadTokens, &details.CachedWriteTokens, &details.CachedWriteTokenDetails, prompt)
}

// accumulateAnthropicResponsesUsage merges one stream event's usage into the
// Responses accumulator and mirrors it onto billedUsage. prompt is the stream's
// prompt-side usage so far (see anthropicStreamPromptUsage).
func accumulateAnthropicResponsesUsage(usage *schemas.ResponsesResponseUsage, billedUsage *schemas.BifrostLLMUsage, usageToProcess *AnthropicUsage, prompt anthropicPromptCounts) {
	if usage == nil || usageToProcess == nil {
		return
	}
	// Keep the per-pass breakdown like the non-streaming converter; billable folding drops it.
	if len(usageToProcess.Iterations) > 0 {
		usage.Iterations = make([]schemas.ResponsesResponseUsage, len(usageToProcess.Iterations))
		for i := range usageToProcess.Iterations {
			if converted := ConvertAnthropicUsageToBifrostUsage(&usageToProcess.Iterations[i]); converted != nil {
				usage.Iterations[i] = *converted
			}
		}
		// Mirrored so a stream cut before its final chunk still bills the advisor passes.
		if billedUsage != nil {
			billedUsage.Iterations = slices.Clone(usage.Iterations)
		}
	}
	usageToProcess = billableAnthropicUsage(usageToProcess)
	// Web search request count → billed as search queries (server tool use). The
	// terminal chunk overwrites Response.Usage with this accumulator, so the count
	// must live here (not only on the per-event message_delta usage).
	if usageToProcess.ServerToolUse != nil && usageToProcess.ServerToolUse.WebSearchRequests > 0 {
		n := usageToProcess.ServerToolUse.WebSearchRequests
		if usage.OutputTokensDetails == nil {
			usage.OutputTokensDetails = &schemas.ResponsesResponseOutputTokens{}
		}
		if usage.OutputTokensDetails.NumSearchQueries == nil || n > *usage.OutputTokensDetails.NumSearchQueries {
			usage.OutputTokensDetails.NumSearchQueries = schemas.Ptr(n)
		}
		if usage.ToolUsage == nil {
			usage.ToolUsage = &schemas.ToolUsage{}
		}
		if usage.ToolUsage.WebSearch == nil || n > usage.ToolUsage.WebSearch.NumRequests {
			usage.ToolUsage.WebSearch = &schemas.WebSearchToolUsage{NumRequests: n}
		}
		if billedUsage != nil {
			if billedUsage.CompletionTokensDetails == nil {
				billedUsage.CompletionTokensDetails = &schemas.ChatCompletionTokensDetails{}
			}
			if billedUsage.CompletionTokensDetails.NumSearchQueries == nil || n > *billedUsage.CompletionTokensDetails.NumSearchQueries {
				billedUsage.CompletionTokensDetails.NumSearchQueries = schemas.Ptr(n)
			}
			if billedUsage.ToolUsage == nil {
				billedUsage.ToolUsage = &schemas.ToolUsage{}
			}
			if billedUsage.ToolUsage.WebSearch == nil || n > billedUsage.ToolUsage.WebSearch.NumRequests {
				billedUsage.ToolUsage.WebSearch = &schemas.WebSearchToolUsage{NumRequests: n}
			}
		}
	}
	// Extended-thinking tokens. Max-merged (per-request total, not per-event
	// increment) and mirrored onto the billing handle so a mid-stream cancel or
	// timeout still reports the reasoning breakdown. An explicit zero (adaptive
	// thinking that chose not to think) is kept on the response usage like the
	// non-streaming converter does; billing only needs a non-zero count.
	if usageToProcess.OutputTokensDetails != nil {
		t := usageToProcess.OutputTokensDetails.ThinkingTokens
		if usage.OutputTokensDetails == nil {
			usage.OutputTokensDetails = &schemas.ResponsesResponseOutputTokens{}
		}
		if t > usage.OutputTokensDetails.ReasoningTokens {
			usage.OutputTokensDetails.ReasoningTokens = t
		}
		if billedUsage != nil && t > 0 {
			if billedUsage.CompletionTokensDetails == nil {
				billedUsage.CompletionTokensDetails = &schemas.ChatCompletionTokensDetails{}
			}
			if t > billedUsage.CompletionTokensDetails.ReasoningTokens {
				billedUsage.CompletionTokensDetails.ReasoningTokens = t
			}
		}
	}
	// The output count is cumulative, so it is max-merged. InputTokens holds the
	// uncached input until the terminal chunk folds the cache counters in.
	usage.InputTokens = prompt.input
	if usageToProcess.OutputTokens > usage.OutputTokens {
		usage.OutputTokens = usageToProcess.OutputTokens
	}
	usage.TotalTokens = usage.InputTokens + usage.OutputTokens
	if usage.InputTokensDetails == nil && prompt.hasCache() {
		usage.InputTokensDetails = &schemas.ResponsesResponseInputTokens{}
	}
	if details := usage.InputTokensDetails; details != nil {
		setAnthropicCacheCounters(&details.CachedReadTokens, &details.CachedWriteTokens, &details.CachedWriteTokenDetails, prompt)
	}
	accumulateAnthropicStreamUsage(billedUsage, usageToProcess, prompt)
}

// HandleAnthropicChatCompletionStreaming handles streaming for Anthropic-compatible APIs.
// This shared function reduces code duplication between providers that use the same SSE event format.
func HandleAnthropicChatCompletionStreaming(
	ctx *schemas.BifrostContext,
	client *fasthttp.Client,
	url string,
	jsonBody []byte,
	headers map[string]string,
	extraHeaders map[string]schemas.SecretVar,
	streamIdleTimeoutInSeconds int,
	betaHeaderOverrides map[string]bool,
	sendBackRawRequest bool,
	sendBackRawResponse bool,
	providerName schemas.ModelProvider,
	postHookRunner schemas.PostHookRunner,
	postResponseConverter func(*schemas.BifrostChatResponse) *schemas.BifrostChatResponse,
	signer providerUtils.BodySigner,
	logger schemas.Logger,
	postHookSpanFinalizer func(context.Context),
) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	providerUtils.SetStreamIdleTimeoutIfEmpty(ctx, streamIdleTimeoutInSeconds)
	req := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()
	resp.StreamBody = true // Initialize for streaming
	defer fasthttp.ReleaseRequest(req)

	req.Header.SetMethod(http.MethodPost)
	req.SetRequestURI(url)
	req.Header.SetContentType("application/json")

	providerUtils.SetExtraHeaders(ctx, req, extraHeaders, []string{AnthropicBetaHeader})
	// OAuth passthrough: forward the caller's raw headers, whose token is the upstream
	// credential. Skips anthropic-beta — MergeBetaHeaders below owns the final value.
	providerUtils.SetPassthroughHeadersForStreaming(ctx, req, providerName, []string{AnthropicBetaHeader})

	if betaHeaders := FilterBetaHeadersForProvider(MergeBetaHeaders(ctx, extraHeaders), providerName, betaHeaderOverrides); len(betaHeaders) > 0 {
		req.Header.Set(AnthropicBetaHeader, strings.Join(betaHeaders, ","))
	} else {
		req.Header.Del(AnthropicBetaHeader)
	}

	// An anthropic-beta among the caller's headers (the OAuth beta a bearer needs) is merged, not replaced.
	for key, value := range headers {
		if key == AnthropicBetaHeader {
			appendBetaHeader(req, value)
			continue
		}
		req.Header.Set(key, value)
	}

	usedLargePayloadBody := setAnthropicRequestBody(ctx, req, jsonBody)

	// Sign the exact body bytes set on the request, when a signer is supplied (e.g. AWS SigV4
	// for Bedrock Mantle). Done after the body is set so the signature covers what is actually sent.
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

	// Use streaming-aware client when large payload optimization is active — ensures
	// MaxResponseBodySize > 0 so ErrBodyTooLarge triggers StreamBody for Content-Length responses.
	// PrepareResponseStreaming clones a one-shot client with an empty pool when a large-response
	// threshold is set, so close the socket at EOS instead of stranding it in that disposable pool.
	activeClient := providerUtils.PrepareResponseStreaming(ctx, client, resp)
	if activeClient != client {
		req.SetConnectionClose()
	}

	startTime := time.Now()
	// Make the request
	err := providerUtils.DoStreamingRequest(ctx, activeClient, req, resp)
	latency := time.Since(startTime)
	if usedLargePayloadBody {
		providerUtils.DrainLargePayloadRemainder(ctx)
	}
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
		// Request failed before the first response byte (server closed an idle/pooled connection,
		// broken pipe, connection refused, DNS failure, etc.). Surface as a retriable upstream
		// connection error (502) so executeRequestWithRetries honors max_retries, matching the
		// non-streaming path - see https://github.com/maximhq/bifrost/issues/4496.
		return nil, providerUtils.EnrichError(ctx, providerUtils.NewBifrostUpstreamConnectionError(schemas.ErrProviderDoRequest, err), jsonBody, nil, sendBackRawRequest, sendBackRawResponse, latency)
	}

	// Store provider response headers in context before status check so error responses also forward them
	ctx.SetValue(schemas.BifrostContextKeyProviderResponseHeaders, providerUtils.ExtractProviderResponseHeaders(resp))

	// Check for HTTP errors
	if resp.StatusCode() != fasthttp.StatusOK {
		defer providerUtils.ReleaseStreamingResponse(ctx, resp)
		providerUtils.MaterializeStreamErrorBody(ctx, resp) // read the error body bounded and cancellable before it is parsed
		return nil, providerUtils.EnrichError(ctx, ParseAnthropicError(resp), jsonBody, nil, sendBackRawRequest, sendBackRawResponse, latency)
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

		if resp.BodyStream() == nil {
			bifrostErr := providerUtils.NewBifrostOperationError(
				"Provider returned an empty response",
				fmt.Errorf("provider returned an empty response"),
			)
			ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
			providerUtils.ProcessAndSendBifrostError(ctx, postHookRunner, providerUtils.EnrichError(ctx, bifrostErr, jsonBody, nil, sendBackRawRequest, sendBackRawResponse, latency), responseChan, logger, postHookSpanFinalizer)
			return
		}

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

		sseReader := providerUtils.GetSSEEventReader(ctx, reader)

		chunkIndex := 0

		lastChunkTime := startTime

		// Track minimal state needed for response format
		var messageID string
		var modelName string
		var finishReason *string
		// Matched stop sequence and refusal detail from message_delta, set on the final chunk.
		var stopSequence *string
		var stopDetails *schemas.ResponsesStopDetails

		usage := &schemas.BifrostLLMUsage{}
		var promptUsage anthropicStreamPromptUsage
		// Served billing modifiers (top-level response fields, not usage) captured
		// across events and set on the final chunk: served tier, fast mode and data
		// residency. Anthropic reports service_tier on the message_start usage, which
		// the per-event converter drops, so it has to be latched here like the rest.
		var servedServiceTier *schemas.BifrostServiceTier
		var servedSpeed *string
		var servedInferenceGeo *string
		// Model that actually served the turn after a server-side fallback handoff.
		// Latched like the two above because it appears only on the usage event's
		// iterations, and the neutral chat usage drops iterations before pricing —
		// so the final chunk's RoutingInfo is the only place it can survive.
		var servedFallbackModel *string
		// Register the accumulating usage handle so a mid-stream cancel/timeout
		// can bill for tokens already processed Mutated in place below;
		// the deferred HandleStreamCancellation/Timeout reads it from context.
		ctx.SetValue(schemas.BifrostContextKeyStreamAccumulatedUsage, usage)
		// The message_start output count stays provisional until a message_delta
		// reports usage, which a cancelled stream's estimate needs to know.
		ctx.SetValue(schemas.BifrostContextKeyStreamUsageProvisional, true)

		// Fold cached tokens into prompt/total exactly once at stream end. The EOF
		// path calls normalizeUsage() after the loop; on a mid-stream cancel/timeout
		// the deferred call below runs first (LIFO, registered after the cancellation
		// handler at the top of the goroutine) so HandleStreamCancellation/Timeout
		// bills the normalized totals.
		usageNormalized := false
		normalizeUsage := func() {
			if usageNormalized {
				return
			}
			usageNormalized = true
			normalizeCachedUsage(usage)
		}
		defer func() {
			if ctx.Err() != nil {
				normalizeUsage()
			}
		}()

		// Check for structured output tool name and track state
		var structuredOutputToolName string
		var isAccumulatingStructuredOutput bool
		var consumedStructuredOutput bool // true once the SO tool block has been fully streamed as content
		if toolName, ok := ctx.Value(schemas.BifrostContextKeyStructuredOutputToolName).(string); ok {
			structuredOutputToolName = toolName
		}

		// Per-response tool-call index state
		streamState := NewAnthropicStreamState()

		// True once message_stop arrives — Anthropic's only completion signal.
		sawTerminalEvent := false

		for {
			// If context was cancelled/timed out, let defer handle it
			if ctx.Err() != nil {
				return
			}
			eventType, eventDataBytes, readErr := sseReader.ReadEvent()
			if readErr != nil {
				// Recheck context cancellation
				if ctx.Err() != nil {
					return
				}
				if readErr != io.EOF {
					// A read error (an idle timeout among them) leaves ctx live, so the
					// deferred normalization would run after the error post-hook.
					normalizeUsage()
					ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
					logger.Warn("Error reading %s stream: %v", providerName, readErr)
					providerUtils.ProcessAndSendError(ctx, postHookRunner, readErr, responseChan, logger, postHookSpanFinalizer)
					return
				}
				break
			}
			eventData := string(eventDataBytes)
			if eventType == "" || eventData == "" {
				continue
			}
			var event AnthropicStreamEvent
			// Per-event decode -> "response-parse" (Serialization) stream phase.
			parseStart := time.Now()
			umErr := sonic.Unmarshal([]byte(eventData), &event)
			schemas.AddStreamParse(ctx, time.Since(parseStart))
			if umErr != nil {
				logger.Warn("Failed to parse message_start event: %v", providerUtils.PayloadParseError(umErr, len(eventData)))
				continue
			}
			if event.Type == AnthropicStreamEventTypeMessageStart && event.Message != nil && event.Message.ID != "" {
				messageID = event.Message.ID
			}
			if event.Delta != nil && event.Delta.Container != nil {
				recordAnthropicContainerSession(&usage.ToolUsage, jsonBody, event.Delta.Container)
			}
			// Check for usage in both top-level event.Usage and nested event.Message.Usage
			// message_start events have usage nested in message.usage, while message_delta has it at top level
			var usageToProcess *AnthropicUsage
			if event.Usage != nil {
				usageToProcess = event.Usage
				// Top-level usage (message_delta) makes the output count authoritative.
				ctx.SetValue(schemas.BifrostContextKeyStreamUsageProvisional, false)
			} else if event.Message != nil && event.Message.Usage != nil {
				usageToProcess = event.Message.Usage
			}
			if usageToProcess != nil {
				if served := usageToProcess.ServerSideFallbackModel(); served != nil {
					servedFallbackModel = served
					usage.ServerSideFallbackModel = served
				}
				// Merge the prompt side from the raw frame, before the billable fold
				// drops the iterations it reads.
				prompt := promptUsage.observe(event.Usage != nil, usageToProcess, eventDataBytes)
				usageToProcess = billableAnthropicUsage(usageToProcess)
				// Web search request count → billed as search queries (server tool use).
				if usageToProcess.ServerToolUse != nil && usageToProcess.ServerToolUse.WebSearchRequests > 0 {
					if usage.CompletionTokensDetails == nil {
						usage.CompletionTokensDetails = &schemas.ChatCompletionTokensDetails{}
					}
					if n := usageToProcess.ServerToolUse.WebSearchRequests; usage.CompletionTokensDetails.NumSearchQueries == nil || n > *usage.CompletionTokensDetails.NumSearchQueries {
						usage.CompletionTokensDetails.NumSearchQueries = &n
					}
					if usage.ToolUsage == nil {
						usage.ToolUsage = &schemas.ToolUsage{}
					}
					if n := usageToProcess.ServerToolUse.WebSearchRequests; usage.ToolUsage.WebSearch == nil || n > usage.ToolUsage.WebSearch.NumRequests {
						usage.ToolUsage.WebSearch = &schemas.WebSearchToolUsage{NumRequests: n}
					}
				}
				// Extended-thinking tokens. Max-merged like the other counters because usage
				// arrives split across message_start and message_delta; the value is a
				// per-request total, not a per-event increment, so summing would inflate it.
				if usageToProcess.OutputTokensDetails != nil && usageToProcess.OutputTokensDetails.ThinkingTokens > 0 {
					if usage.CompletionTokensDetails == nil {
						usage.CompletionTokensDetails = &schemas.ChatCompletionTokensDetails{}
					}
					if t := usageToProcess.OutputTokensDetails.ThinkingTokens; t > usage.CompletionTokensDetails.ReasoningTokens {
						usage.CompletionTokensDetails.ReasoningTokens = t
					}
				}
				// Capture served tier + fast mode + inference geography (top-level response
				// fields). Speed and InferenceGeo are mirrored onto the billing usage handle
				// so a mid-stream cancel/timeout can still apply the served-tier multiplier
				// (billed usage is otherwise bare); BifrostLLMUsage has no service_tier field,
				// so that one can only ride the final chunk's response envelope.
				if usageToProcess.ServiceTier != nil {
					mapped := MapAnthropicServiceTierToBifrost(*usageToProcess.ServiceTier)
					servedServiceTier = &mapped
				}
				if usageToProcess.Speed != nil {
					servedSpeed = usageToProcess.Speed
					usage.Speed = usageToProcess.Speed
				}
				if usageToProcess.InferenceGeo != nil {
					servedInferenceGeo = usageToProcess.InferenceGeo
					usage.InferenceGeo = usageToProcess.InferenceGeo
				}
				// Collect usage information and send at the end of the stream. Each
				// usage object is a snapshot: prompt-side counters are overwritten only
				// when this frame reported them, so an output-only message_delta keeps
				// message_start's prompt figures and one that re-reports the prompt
				// split replaces them (see anthropicStreamPromptUsage).
				accumulateAnthropicStreamUsage(usage, usageToProcess, prompt)
			}
			if event.Message != nil {
				modelName = event.Message.Model
			}

			// Extract finish reason from event delta
			if event.Delta != nil && event.Delta.StopReason != nil {
				mappedReason := ConvertAnthropicFinishReasonToBifrost(*event.Delta.StopReason)
				finishReason = &mappedReason
				if *event.Delta.StopReason == AnthropicStopReasonStopSequence {
					stopSequence = event.Delta.StopSequence
				}
				stopDetails = stopDetailsToBifrost(event.Delta.StopDetails)

				// Override finish reason for structured output only when the SO tool
				// was consumed into content AND no real tool calls were also emitted.
				// streamState.nextToolCallIndex > 0 means real tool_use blocks were seen.
				if consumedStructuredOutput && streamState.nextToolCallIndex == 0 &&
					*finishReason == string(schemas.BifrostFinishReasonToolCalls) {
					stopReason := string(schemas.BifrostFinishReasonStop)
					finishReason = &stopReason
				}
			}

			// Handle structured output: intercept tool calls for the structured output tool
			// and convert them to content instead of forwarding as tool calls
			if structuredOutputToolName != "" {
				// Check for tool use start event
				if event.Type == AnthropicStreamEventTypeContentBlockStart {
					if event.ContentBlock != nil && event.ContentBlock.Type == AnthropicContentBlockTypeToolUse {
						if event.ContentBlock.Name != nil && *event.ContentBlock.Name == structuredOutputToolName {
							isAccumulatingStructuredOutput = true
							continue
						}
					}
				}

				// Check for tool use delta event
				if event.Type == AnthropicStreamEventTypeContentBlockDelta && isAccumulatingStructuredOutput {
					if event.Delta != nil && event.Delta.Type == AnthropicStreamDeltaTypeInputJSON && event.Delta.PartialJSON != nil {
						// Convert tool use delta to content delta
						content := *event.Delta.PartialJSON
						// Keep the content length in step so citation spans on
						// later text blocks stay aligned with the content string.
						streamState.contentLen += len(content)
						response := &schemas.BifrostChatResponse{
							ID:     messageID,
							Object: "chat.completion.chunk",
							Choices: []schemas.BifrostResponseChoice{
								{
									Index: 0,
									ChatStreamResponseChoice: &schemas.ChatStreamResponseChoice{
										Delta: &schemas.ChatStreamResponseChoiceDelta{
											Content: &content,
										},
									},
								},
							},
							ExtraFields: schemas.BifrostResponseExtraFields{
								ChunkIndex: chunkIndex,
								Latency:    time.Since(lastChunkTime).Milliseconds(),
							},
						}
						lastChunkTime = time.Now()
						chunkIndex++

						if sendBackRawResponse {
							response.ExtraFields.RawResponse = eventData
							response.ExtraFields.RawResponseFormat = schemas.RawResponseFormatAnthropicMessagesStreamEvent
						}

						providerUtils.ProcessAndSendResponse(ctx, postHookRunner, providerUtils.GetBifrostResponseForStreamResponse(nil, response, nil, nil, nil, nil), responseChan, postHookSpanFinalizer)
						continue
					}
				}

				// Check for content block stop
				if event.Type == AnthropicStreamEventTypeContentBlockStop && isAccumulatingStructuredOutput {
					isAccumulatingStructuredOutput = false
					consumedStructuredOutput = true
					continue
				}
			}

			// Per-event mapping -> "convertor" (Convertor) stream phase.
			convStart := time.Now()
			response, bifrostErr, isLastChunk := event.ToBifrostChatCompletionStream(ctx, structuredOutputToolName, streamState)
			schemas.AddStreamConvert(ctx, time.Since(convStart))
			if bifrostErr != nil {
				ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
				providerUtils.ApplyProviderRequestIDs(bifrostErr, &resp.Header)
				providerUtils.ProcessAndSendBifrostError(ctx, postHookRunner, providerUtils.EnrichError(ctx, bifrostErr, jsonBody, eventDataBytes, sendBackRawRequest, sendBackRawResponse), responseChan, logger, postHookSpanFinalizer)
				// Already reported; returning (rather than breaking) keeps the
				// post-loop truncation check from reporting the same stream twice.
				return
			}
			if response != nil {
				response.ExtraFields = schemas.BifrostResponseExtraFields{
					ChunkIndex: chunkIndex,
					Latency:    time.Since(lastChunkTime).Milliseconds(),
				}
				if postResponseConverter != nil {
					response = postResponseConverter(response)
					if response == nil {
						logger.Warn("postResponseConverter returned nil; skipping chunk")
						continue
					}
				}
				response.ID = messageID
				lastChunkTime = time.Now()
				chunkIndex++

				if sendBackRawResponse {
					response.ExtraFields.RawResponse = eventData
					response.ExtraFields.RawResponseFormat = schemas.RawResponseFormatAnthropicMessagesStreamEvent
				}

				providerUtils.ProcessAndSendResponse(ctx, postHookRunner, providerUtils.GetBifrostResponseForStreamResponse(nil, response, nil, nil, nil, nil), responseChan, postHookSpanFinalizer)
			}
			if isLastChunk {
				sawTerminalEvent = true
				break
			}
		}

		// Anthropic signals completion with a message_stop event and never sends a
		// [DONE] marker, so message_stop is the only terminal signal available. A
		// dying upstream closes on a chunk boundary, which surfaces as a plain
		// io.EOF — indistinguishable from a healthy close — so without the terminal
		// event the synthesized final chunk below would present a truncated stream
		// to the client as a clean stop.
		if !sawTerminalEvent {
			// Fold cached tokens into the usage handle before the stream ends, as
			// every other exit does. Guarded, so the healthy path below stays unaffected.
			normalizeUsage()
			providerUtils.SendStreamTruncatedError(ctx, postHookRunner, responseChan, logger, postHookSpanFinalizer, jsonBody)
			return
		}

		normalizeUsage()
		response := providerUtils.CreateBifrostChatCompletionChunkResponse(messageID, usage, finishReason, chunkIndex, modelName, 0)
		response.Choices[0].StopSequence = stopSequence
		response.Choices[0].StopDetails = stopDetails
		if postResponseConverter != nil {
			response = postResponseConverter(response)
			if response == nil {
				logger.Warn("postResponseConverter returned nil; skipping chunk")
				// Setting error on the context to signal to the defer that we need to close the stream
				ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
				return
			}
		}
		// Forward served tier + fast mode + data residency so the final chunk bills correctly.
		if servedServiceTier != nil {
			response.ServiceTier = servedServiceTier
		}
		if servedSpeed != nil {
			response.Speed = servedSpeed
		}
		if servedInferenceGeo != nil {
			response.InferenceGeo = servedInferenceGeo
		}
		if servedFallbackModel != nil {
			response.ExtraFields.RoutingInfo.ServerSideFallbackModel = servedFallbackModel
		}
		// Set raw request if enabled
		if sendBackRawRequest {
			providerUtils.ParseAndSetRawRequest(&response.ExtraFields, jsonBody)
		}
		response.ExtraFields.Latency = time.Since(startTime).Milliseconds()
		ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
		providerUtils.ProcessAndSendResponse(ctx, postHookRunner, providerUtils.GetBifrostResponseForStreamResponse(nil, response, nil, nil, nil, nil), responseChan, postHookSpanFinalizer)
	}()

	return responseChan, nil
}

// Responses performs a chat completion request to Anthropic's API.
// It formats the request, sends it to Anthropic, and processes the response.
// Returns a BifrostResponse containing the completion results or an error if the request fails.
func (provider *AnthropicProvider) Responses(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostResponsesRequest) (*schemas.BifrostResponsesResponse, *schemas.BifrostError) {
	if err := providerUtils.CheckOperationAllowed(schemas.Anthropic, provider.customProviderConfig, schemas.ResponsesRequest); err != nil {
		return nil, err
	}
	if keyErr := provider.resolveKey(ctx, &key); keyErr != nil {
		return nil, keyErr
	}
	response, bifrostErr := HandleAnthropicResponsesRequest(
		ctx,
		provider.client,
		provider.buildRequestURL(ctx, "/v1/messages", schemas.ResponsesRequest),
		request,
		AnthropicRequestBuildConfig{
			Provider:                  schemas.Anthropic,
			IsStreaming:               false,
			BetaHeaderOverrides:       provider.networkConfig.BetaHeaderOverrides,
			ShouldSendBackRawRequest:  provider.sendBackRawRequest,
			ShouldSendBackRawResponse: provider.sendBackRawResponse,
		},
		provider.anthropicRequestHeaders(ctx, key),
		provider.networkConfig.ExtraHeaders,
		nil,
		provider.logger,
	)
	provider.dropRejectedTokenOnError(key, bifrostErr)
	return response, bifrostErr
}

// HandleAnthropicResponsesRequest is the Responses-API analogue of
// HandleAnthropicChatCompletionRequest: it builds the Anthropic Messages request body from
// config, performs a non-streaming request, and parses the native Anthropic response into a
// BifrostResponsesResponse. Shared by the Anthropic, Azure, Vertex, and Bedrock providers.
func HandleAnthropicResponsesRequest(
	ctx *schemas.BifrostContext,
	client *fasthttp.Client,
	url string,
	request *schemas.BifrostResponsesRequest,
	config AnthropicRequestBuildConfig,
	headers map[string]string,
	extraHeaders map[string]schemas.SecretVar,
	signer providerUtils.BodySigner,
	logger schemas.Logger,
) (*schemas.BifrostResponsesResponse, *schemas.BifrostError) {
	jsonBody, bifrostErr := BuildAnthropicResponsesRequestBody(ctx, request, config)
	if bifrostErr != nil {
		return nil, bifrostErr
	}

	responseBody, latency, providerResponseHeaders, bifrostErr := completeRequest(ctx, client, url, jsonBody, headers, extraHeaders, config.BetaHeaderOverrides, config.Provider, schemas.ResponsesRequest, signer, logger)
	if providerResponseHeaders != nil {
		ctx.SetValue(schemas.BifrostContextKeyProviderResponseHeaders, providerResponseHeaders)
	}
	if bifrostErr != nil {
		return nil, providerUtils.EnrichError(ctx, bifrostErr, jsonBody, nil, config.ShouldSendBackRawRequest, config.ShouldSendBackRawResponse, latency)
	}

	// Large response mode: return lightweight response with usage from the prefetch preview.
	if isLargeResp, _ := ctx.Value(schemas.BifrostContextKeyLargeResponseMode).(bool); isLargeResp {
		preview, _ := ctx.Value(schemas.BifrostContextKeyLargePayloadResponsePreview).(string)
		return &schemas.BifrostResponsesResponse{
			ID:        schemas.Ptr("resp_" + schemas.GetRandomString(50)),
			Object:    "response",
			CreatedAt: int(time.Now().Unix()),
			Model:     request.Model,
			Usage:     extractAnthropicResponsesUsageFromPrefetch([]byte(preview)),
			ExtraFields: schemas.BifrostResponseExtraFields{
				Latency:                 latency.Milliseconds(),
				ProviderResponseHeaders: providerResponseHeaders,
			},
		}, nil
	}

	// Create response object from pool
	response := AcquireAnthropicMessageResponse()
	defer ReleaseAnthropicMessageResponse(response)

	rawRequest, rawResponse, bifrostErr := providerUtils.HandleProviderResponseCtx(ctx, responseBody, response, jsonBody, providerUtils.ShouldSendBackRawRequest(ctx, config.ShouldSendBackRawRequest), providerUtils.ShouldSendBackRawResponse(ctx, config.ShouldSendBackRawResponse))
	if bifrostErr != nil {
		return nil, providerUtils.EnrichError(ctx, bifrostErr, jsonBody, responseBody, config.ShouldSendBackRawRequest, config.ShouldSendBackRawResponse, latency)
	}

	// Create final response
	convTracer, convHandle := providerUtils.StartResponseConvertorSpan(ctx)
	bifrostResponse := response.ToBifrostResponsesResponse(ctx)
	if convTracer != nil {
		convTracer.EndSpan(convHandle, schemas.SpanStatusOk, "")
	}
	if bifrostResponse.Usage != nil {
		recordAnthropicContainerSession(&bifrostResponse.Usage.ToolUsage, jsonBody, response.Container)
	}

	if config.Provider == schemas.Bedrock {
		action, trace := bedrockInvokeGuardrailOutcome(responseBody)
		setBedrockInvokeGuardrailOutcome(bifrostResponse, action, trace)
	}

	// Set ExtraFields
	bifrostResponse.ExtraFields.Latency = latency.Milliseconds()
	bifrostResponse.ExtraFields.ProviderResponseHeaders = providerResponseHeaders
	// Set raw request if enabled
	if providerUtils.ShouldSendBackRawRequest(ctx, config.ShouldSendBackRawRequest) {
		bifrostResponse.ExtraFields.RawRequest = rawRequest
	}
	// Set raw response if enabled
	if providerUtils.ShouldSendBackRawResponse(ctx, config.ShouldSendBackRawResponse) {
		bifrostResponse.ExtraFields.RawResponse = rawResponse
	}
	return bifrostResponse, nil
}

// ResponsesStream performs a streaming responses request to the Anthropic API.
func (provider *AnthropicProvider) ResponsesStream(ctx *schemas.BifrostContext, postHookRunner schemas.PostHookRunner, postHookSpanFinalizer func(context.Context), key schemas.Key, request *schemas.BifrostResponsesRequest) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	if err := providerUtils.CheckOperationAllowed(schemas.Anthropic, provider.customProviderConfig, schemas.ResponsesStreamRequest); err != nil {
		return nil, err
	}
	if keyErr := provider.resolveKey(ctx, &key); keyErr != nil {
		return nil, keyErr
	}

	jsonBody, err := BuildAnthropicResponsesRequestBody(ctx, request, AnthropicRequestBuildConfig{
		Provider:                  schemas.Anthropic,
		IsStreaming:               true,
		ShouldSendBackRawRequest:  provider.sendBackRawRequest,
		ShouldSendBackRawResponse: provider.sendBackRawResponse,
	})
	if err != nil {
		return nil, err
	}

	// Prepare Anthropic headers
	headers := map[string]string{
		"Content-Type":      "application/json",
		"anthropic-version": provider.apiVersion,
		"Accept":            "text/event-stream",
		"Cache-Control":     "no-cache",
	}

	if key.Value.GetValue() != "" && !IsClaudeCodeMaxMode(ctx) {
		setKeyAuthHeaders(headers, key)
	}

	stream, bifrostErr := HandleAnthropicResponsesStream(
		ctx,
		provider.streamingClient,
		provider.buildRequestURL(ctx, "/v1/messages", schemas.ResponsesStreamRequest),
		jsonBody,
		headers,
		provider.networkConfig.ExtraHeaders,
		provider.networkConfig.StreamIdleTimeoutInSeconds,
		provider.networkConfig.BetaHeaderOverrides,
		providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest),
		providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse),
		provider.GetProviderKey(),
		postHookRunner,
		nil,
		nil,
		provider.logger,
		postHookSpanFinalizer,
	)
	provider.dropRejectedTokenOnError(key, bifrostErr)
	return stream, bifrostErr
}

// HandleAnthropicResponsesStream handles streaming for Anthropic-compatible APIs.
// This shared function reduces code duplication between providers that use the same SSE event format.
func HandleAnthropicResponsesStream(
	ctx *schemas.BifrostContext,
	client *fasthttp.Client,
	url string,
	jsonBody []byte,
	headers map[string]string,
	extraHeaders map[string]schemas.SecretVar,
	streamIdleTimeoutInSeconds int,
	betaHeaderOverrides map[string]bool,
	sendBackRawRequest bool,
	sendBackRawResponse bool,
	providerName schemas.ModelProvider,
	postHookRunner schemas.PostHookRunner,
	postResponseConverter func(*schemas.BifrostResponsesStreamResponse) *schemas.BifrostResponsesStreamResponse,
	signer providerUtils.BodySigner,
	logger schemas.Logger,
	postHookSpanFinalizer func(context.Context),
) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	providerUtils.SetStreamIdleTimeoutIfEmpty(ctx, streamIdleTimeoutInSeconds)
	req := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()
	resp.StreamBody = true
	defer fasthttp.ReleaseRequest(req)

	req.Header.SetMethod(http.MethodPost)
	req.SetRequestURI(url)
	req.Header.SetContentType("application/json")

	providerUtils.SetExtraHeaders(ctx, req, extraHeaders, []string{AnthropicBetaHeader})
	// OAuth passthrough: forward the caller's raw headers, whose token is the upstream
	// credential. Skips anthropic-beta — MergeBetaHeaders below owns the final value.
	providerUtils.SetPassthroughHeadersForStreaming(ctx, req, providerName, []string{AnthropicBetaHeader})

	if betaHeaders := FilterBetaHeadersForProvider(MergeBetaHeaders(ctx, extraHeaders), providerName, betaHeaderOverrides); len(betaHeaders) > 0 {
		req.Header.Set(AnthropicBetaHeader, strings.Join(betaHeaders, ","))
	} else {
		req.Header.Del(AnthropicBetaHeader)
	}

	// Set auth/static headers, applied after extra headers so they always win; an anthropic-beta
	// among them (the OAuth beta a bearer needs) is merged, not replaced.
	for key, value := range headers {
		if key == AnthropicBetaHeader {
			appendBetaHeader(req, value)
			continue
		}
		req.Header.Set(key, value)
	}

	// Set body
	usedLargePayloadBody := setAnthropicRequestBody(ctx, req, jsonBody)

	// Sign the exact body bytes set on the request, when a signer is supplied (e.g. AWS SigV4
	// for Bedrock Mantle). Done after the body is set so the signature covers what is actually sent.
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

	// Use streaming-aware client when large payload optimization is active — ensures
	// MaxResponseBodySize > 0 so ErrBodyTooLarge triggers StreamBody for Content-Length responses.
	// PrepareResponseStreaming clones a one-shot client with an empty pool when a large-response
	// threshold is set, so close the socket at EOS instead of stranding it in that disposable pool.
	activeClient := providerUtils.PrepareResponseStreaming(ctx, client, resp)
	if activeClient != client {
		req.SetConnectionClose()
	}

	startTime := time.Now()
	// Make the request
	err := providerUtils.DoStreamingRequest(ctx, activeClient, req, resp)
	latency := time.Since(startTime)
	if usedLargePayloadBody {
		providerUtils.DrainLargePayloadRemainder(ctx)
	}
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
		// Request failed before the first response byte (server closed an idle/pooled connection,
		// broken pipe, connection refused, DNS failure, etc.). Surface as a retriable upstream
		// connection error (502) so executeRequestWithRetries honors max_retries, matching the
		// non-streaming path - see https://github.com/maximhq/bifrost/issues/4496.
		return nil, providerUtils.EnrichError(ctx, providerUtils.NewBifrostUpstreamConnectionError(schemas.ErrProviderDoRequest, err), jsonBody, nil, sendBackRawRequest, sendBackRawResponse, latency)
	}

	// Store provider response headers in context before status check so error responses also forward them
	ctx.SetValue(schemas.BifrostContextKeyProviderResponseHeaders, providerUtils.ExtractProviderResponseHeaders(resp))

	// Check for HTTP errors
	if resp.StatusCode() != fasthttp.StatusOK {
		defer providerUtils.ReleaseStreamingResponse(ctx, resp)
		providerUtils.MaterializeStreamErrorBody(ctx, resp) // read the error body bounded and cancellable before it is parsed
		return nil, providerUtils.EnrichError(ctx, ParseAnthropicError(resp), jsonBody, nil, sendBackRawRequest, sendBackRawResponse, latency)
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
		// If body stream is nil, return an error
		if resp.BodyStream() == nil {
			bifrostErr := providerUtils.NewBifrostOperationError(
				"Provider returned an empty response",
				fmt.Errorf("provider returned an empty response"),
			)
			ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
			providerUtils.ProcessAndSendBifrostError(ctx, postHookRunner, providerUtils.EnrichError(ctx, bifrostErr, jsonBody, nil, sendBackRawRequest, sendBackRawResponse), responseChan, logger, postHookSpanFinalizer)
			return
		}

		// Decompress gzip-encoded streams on-the-fly. Returns a reader that is either
		// the gzip reader (if gzip-encoded) or the original body stream. Does NOT modify
		// resp, so ReleaseStreamingResponse can properly drain the underlying connection.
		reader, releaseGzip := providerUtils.DecompressStreamBody(resp)
		defer releaseGzip()

		// Wrap reader with idle timeout to detect stalled streams.
		reader, stopIdleTimeout := providerUtils.NewIdleTimeoutReader(reader, resp.BodyStream(), providerUtils.GetStreamIdleTimeout(ctx), ctx)
		defer stopIdleTimeout()

		// Setup cancellation handler to close the raw network stream on ctx cancellation,
		// which immediately unblocks any in-progress read (including reads blocked inside a gzip decompression layer).
		stopCancellation := providerUtils.SetupStreamCancellation(ctx, resp.BodyStream(), logger)
		defer stopCancellation()

		sseReader := providerUtils.GetSSEEventReader(ctx, reader)
		chunkIndex := 0

		// Open this stream's prompt-usage presence ledger. Per stream, because
		// chunkIndex restarts here and a previous attempt's readings must not be
		// read against this one's chunks. See streamdeltausage.go.
		openAnthropicStreamDeltaPromptUsageLedger(ctx)

		lastChunkTime := startTime

		// Track minimal state needed for response format
		usage := &schemas.ResponsesResponseUsage{}
		billedUsage := &schemas.BifrostLLMUsage{}
		var promptUsage anthropicStreamPromptUsage
		// Register the accumulating usage handle so a mid-stream cancel/timeout
		// can bill for Anthropic Responses usage already reported by message_start
		// or message_delta events before the stream was interrupted.
		ctx.SetValue(schemas.BifrostContextKeyStreamAccumulatedUsage, billedUsage)
		// The message_start output count stays provisional until a message_delta
		// reports usage, which a cancelled stream's estimate needs to know.
		ctx.SetValue(schemas.BifrostContextKeyStreamUsageProvisional, true)

		usageNormalized := false
		normalizeBilledUsage := func() {
			if usageNormalized {
				return
			}
			usageNormalized = true
			normalizeCachedUsage(billedUsage)
		}
		defer func() {
			if ctx.Err() != nil {
				normalizeBilledUsage()
			}
		}()

		// Create stream state for stateful conversions
		streamState := AcquireAnthropicResponsesStreamState()
		defer ReleaseAnthropicResponsesStreamState(streamState)

		// Set structured output tool name if present
		if toolName, ok := ctx.Value(schemas.BifrostContextKeyStructuredOutputToolName).(string); ok {
			streamState.StructuredOutputToolName = toolName
		}

		var modelName string
		var servedServiceTier *schemas.BifrostServiceTier
		var servedSpeed *string
		var servedInferenceGeo *string
		// Model that served the turn after a server-side fallback handoff. Latched
		// here rather than stamped in the converter: the per-chunk loop below replaces
		// ExtraFields wholesale, so anything the converter puts there is discarded.
		var servedFallbackModel *string
		// Native InvokeModelWithResponseStream reports the guardrail outcome on its final event
		// as top-level amazon-bedrock-* fields AnthropicStreamEvent cannot hold; latched here and
		// stamped on the terminal response. Gated on the marker rather than the provider name so
		// a custom provider aliasing Bedrock behaves the same.
		var invokeGuardrailAction string
		var invokeGuardrailTrace json.RawMessage
		// A frame that makes no chunk (message_delta off the Anthropic routes) is held for a later one.
		// On the Anthropic routes a chunk's raw is echoed to the client as one SSE event, so nothing is
		// held there.
		captureRaw := providerUtils.ShouldSendBackRawResponse(ctx, sendBackRawResponse)
		holdRaw := captureRaw && ctx.Value(schemas.BifrostContextKeyIntegrationType) != "anthropic"
		held := providerUtils.HeldStreamRaw{Format: schemas.RawResponseFormatAnthropicMessagesStreamEvent}

		for {
			// If context was cancelled/timed out, let defer handle it
			if ctx.Err() != nil {
				return
			}
			eventType, eventDataBytes, readErr := sseReader.ReadEvent()
			if readErr != nil {
				// Recheck context cancellation
				if ctx.Err() != nil {
					return
				}
				if readErr != io.EOF {
					// A read error (an idle timeout among them) leaves ctx live, so the
					// deferred normalization would run after the error post-hook.
					normalizeBilledUsage()
					ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
					logger.Warn("Error reading %s stream: %v", providerName, readErr)
					providerUtils.ProcessAndSendError(ctx, postHookRunner, readErr, responseChan, logger, postHookSpanFinalizer)
					// Already reported; returning (rather than breaking) keeps the
					// post-loop truncation check from reporting the same stream twice.
					return
				}
				break
			}
			eventData := string(eventDataBytes)
			if eventType == "" || eventData == "" {
				continue
			}
			if bytes.Contains(eventDataBytes, []byte(`"amazon-bedrock-`)) {
				if action, trace := bedrockInvokeGuardrailOutcome(eventDataBytes); action != "" || len(trace) > 0 {
					invokeGuardrailAction, invokeGuardrailTrace = action, trace
				}
			}
			var event AnthropicStreamEvent
			parseStart := time.Now()
			umErr := sonic.Unmarshal([]byte(eventData), &event)
			schemas.AddStreamParse(ctx, time.Since(parseStart))
			if umErr != nil {
				logger.Warn("Failed to parse message_start event: %v", providerUtils.PayloadParseError(umErr, len(eventData)))
				continue
			}
			if event.Message != nil && modelName == "" {
				modelName = event.Message.Model
			}
			// Record WHICH prompt-side usage counters this raw message_delta
			// reported, before the neutral conversion below flattens presence into
			// zeros. chunkIndex is the sequence number the converter stamps on the
			// chunk this event produces, so the reading is filed against that chunk
			// and read back only for it -- the egress consumes chunks
			// asynchronously, so a later event's reading must not displace an
			// earlier chunk's. Field presence only -- no value is read. See
			// streamdeltausage.go.
			if event.Type == AnthropicStreamEventTypeMessageDelta {
				recordAnthropicStreamDeltaPromptUsage(ctx, chunkIndex, eventDataBytes)
			}
			if event.Delta != nil && event.Delta.Container != nil {
				recordAnthropicContainerSession(&usage.ToolUsage, jsonBody, event.Delta.Container)
				if billedUsage != nil {
					recordAnthropicContainerSession(&billedUsage.ToolUsage, jsonBody, event.Delta.Container)
				}
			}
			// Note: response.created and response.in_progress are now emitted by ToBifrostResponsesStream
			// from the message_start event, so we don't need to call them manually here

			// Check for usage in both top-level event.Usage and nested event.Message.Usage
			// message_start events have usage nested in message.usage, while message_delta has it at top level
			var usageToProcess *AnthropicUsage
			if event.Usage != nil {
				usageToProcess = event.Usage
				// Top-level usage (message_delta) makes the output count authoritative.
				ctx.SetValue(schemas.BifrostContextKeyStreamUsageProvisional, false)
			} else if event.Message != nil && event.Message.Usage != nil {
				usageToProcess = event.Message.Usage
			}

			if usageToProcess != nil {
				// Collect usage information and send at the end of the stream.
				// Also mirror it into billedUsage so cancellation/timeout paths can
				// charge for provider-reported usage before the final chunk arrives.
				prompt := promptUsage.observe(event.Usage != nil, usageToProcess, eventDataBytes)
				accumulateAnthropicResponsesUsage(usage, billedUsage, usageToProcess, prompt)
				// Mirror served tier onto billedUsage so a mid-stream cancel/timeout can
				// still apply the served-tier multiplier (billed usage is otherwise bare).
				// service_tier has no home on BifrostLLMUsage, so it is latched for the
				// final chunk's response envelope only.
				if usageToProcess.ServiceTier != nil {
					mapped := MapAnthropicServiceTierToBifrost(*usageToProcess.ServiceTier)
					servedServiceTier = &mapped
				}
				if usageToProcess.Speed != nil {
					servedSpeed = usageToProcess.Speed
					if billedUsage != nil {
						billedUsage.Speed = usageToProcess.Speed
					}
				}
				if usageToProcess.InferenceGeo != nil {
					servedInferenceGeo = usageToProcess.InferenceGeo
					if billedUsage != nil {
						billedUsage.InferenceGeo = usageToProcess.InferenceGeo
					}
				}
				if served := usageToProcess.ServerSideFallbackModel(); served != nil {
					servedFallbackModel = served
					if billedUsage != nil {
						billedUsage.ServerSideFallbackModel = served
					}
				}
			}

			convCallStart := time.Now()
			responses, bifrostErr, isLastChunk := event.ToBifrostResponsesStream(ctx, chunkIndex, streamState)
			schemas.AddStreamConvert(ctx, time.Since(convCallStart))
			// Propagate message_delta emission flag to context so the output converter
			// (ToAnthropicResponsesStreamResponse) can skip synthesizing a duplicate.
			if streamState.HasEmittedMessageDelta {
				ctx.SetValue(schemas.BifrostContextKeyHasEmittedMessageDelta, true)
			}
			if bifrostErr != nil {
				// If context was cancelled/timed out, let defer handle it
				if ctx.Err() != nil {
					return
				}
				ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
				providerUtils.ApplyProviderRequestIDs(bifrostErr, &resp.Header)
				providerUtils.ProcessAndSendBifrostError(ctx, postHookRunner, providerUtils.EnrichError(ctx, bifrostErr, jsonBody, eventDataBytes, sendBackRawRequest, sendBackRawResponse), responseChan, logger, postHookSpanFinalizer)
				// Already reported; returning (rather than breaking) keeps the
				// post-loop truncation check from reporting the same stream twice.
				return
			}

			// Attach the upstream raw to exactly one bifrost response. Default to the last,
			// but for the message_start expansion ([created, in_progress]) attach it to
			// response.created
			rawIdx := len(responses) - 1
			for j, r := range responses {
				if r != nil && r.Type == schemas.ResponsesStreamResponseTypeCreated {
					rawIdx = j
					break
				}
			}
			rawAttached := false
			// Handle each response in the slice
			for i, response := range responses {
				if response != nil {
					response.ExtraFields = schemas.BifrostResponseExtraFields{
						ChunkIndex: chunkIndex,
						Latency:    time.Since(lastChunkTime).Milliseconds(),
					}
					if postResponseConverter != nil {
						response = postResponseConverter(response)
						if response == nil {
							logger.Warn("postResponseConverter returned nil; skipping chunk")
							continue
						}
					}
					lastChunkTime = time.Now()
					chunkIndex++

					if captureRaw {
						switch {
						case i == rawIdx:
							response.ExtraFields.RawResponse = eventData
							response.ExtraFields.RawResponseFormat = schemas.RawResponseFormatAnthropicMessagesStreamEvent
							rawAttached = true
							// The stream's last event takes the held ones ahead of its own.
							held.Attach(&response.ExtraFields, isLastChunk)
						case i < rawIdx:
							// Only responses ahead of this event's own frame take held ones, keeping the record in order.
							held.Attach(&response.ExtraFields, false)
						}
					}

					// Carry safeguard_results (Claude Code auto-mode classifier) so the
					// Anthropic egress can restore it on re-rendered frames. Attached to
					// the same single chunk as the raw frame, and not gated on raw capture
					// so the fully typed path benefits too.
					if i == rawIdx && len(event.SafeguardResults) > 0 {
						response.SafeguardResults = event.SafeguardResults
					}

					if isLastChunk && i == len(responses)-1 {
						if response.Response == nil {
							response.Response = &schemas.BifrostResponsesResponse{}
						}
						if usage.InputTokensDetails != nil {
							usage.InputTokens = usage.InputTokens + usage.InputTokensDetails.CachedReadTokens + usage.InputTokensDetails.CachedWriteTokens
							usage.TotalTokens = usage.TotalTokens + usage.InputTokensDetails.CachedReadTokens + usage.InputTokensDetails.CachedWriteTokens
						}
						setBedrockInvokeGuardrailOutcome(response.Response, invokeGuardrailAction, invokeGuardrailTrace)
						response.Response.Usage = usage
						if servedServiceTier != nil {
							response.Response.ServiceTier = servedServiceTier
						}
						if servedSpeed != nil {
							response.Response.Speed = servedSpeed
						}
						if servedInferenceGeo != nil {
							response.Response.InferenceGeo = servedInferenceGeo
						}
						// Applied after the per-chunk ExtraFields reset above, which is
						// what makes this survive to the cost calculation.
						if servedFallbackModel != nil {
							response.ExtraFields.RoutingInfo.ServerSideFallbackModel = servedFallbackModel
						}
						// Set raw request if enabled
						if sendBackRawRequest {
							providerUtils.ParseAndSetRawRequest(&response.ExtraFields, jsonBody)
						}
						response.ExtraFields.Latency = time.Since(startTime).Milliseconds()
						ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
						providerUtils.ProcessAndSendResponse(ctx, postHookRunner, providerUtils.GetBifrostResponseForStreamResponse(nil, nil, response, nil, nil, nil), responseChan, postHookSpanFinalizer)
						return
					}
					providerUtils.ProcessAndSendResponse(ctx, postHookRunner, providerUtils.GetBifrostResponseForStreamResponse(nil, nil, response, nil, nil, nil), responseChan, postHookSpanFinalizer)
				}
			}
			if holdRaw && !rawAttached {
				held.Hold(eventData)
			}

		}

		// The loop returns as soon as the terminal chunk is emitted, so falling out
		// of it means the body ended before message_stop. A plain io.EOF cannot
		// distinguish that from a healthy close, so surface it rather than closing
		// the channel silently.
		//
		// Fold cached tokens into the usage handle before the stream ends, as every
		// other exit does. Guarded, so the ctx.Err() defer above stays a no-op after this.
		normalizeBilledUsage()
		providerUtils.SendStreamTruncatedError(ctx, postHookRunner, responseChan, logger, postHookSpanFinalizer, jsonBody)
	}()

	return responseChan, nil
}

// BatchCreate creates a new batch job.
func (provider *AnthropicProvider) BatchCreate(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostBatchCreateRequest) (*schemas.BifrostBatchCreateResponse, *schemas.BifrostError) {
	if err := providerUtils.CheckOperationAllowed(schemas.Anthropic, provider.customProviderConfig, schemas.BatchCreateRequest); err != nil {
		return nil, err
	}

	providerName := provider.GetProviderKey()

	if len(request.Requests) == 0 {
		return nil, providerUtils.NewBifrostOperationError("requests array is required for Anthropic batch API", nil)
	}
	if keyErr := provider.resolveKey(ctx, &key); keyErr != nil {
		return nil, keyErr
	}

	// Create request
	req := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseRequest(req)
	defer fasthttp.ReleaseResponse(resp)

	// Set headers
	providerUtils.SetExtraHeaders(ctx, req, provider.networkConfig.ExtraHeaders, nil)
	req.SetRequestURI(provider.buildRequestURL(ctx, "/v1/messages/batches", schemas.BatchCreateRequest))
	req.Header.SetMethod(http.MethodPost)
	req.Header.SetContentType("application/json")

	if key.Value.GetValue() != "" {
		setKeyAuth(req, key)
	}
	req.Header.Set("anthropic-version", provider.apiVersion)

	// Build request body
	anthropicReq := &AnthropicBatchCreateRequest{
		Requests: make([]AnthropicBatchRequestItem, len(request.Requests)),
	}

	for i, r := range request.Requests {
		anthropicReq.Requests[i] = AnthropicBatchRequestItem{
			CustomID: r.CustomID,
			Params:   r.Params,
		}
		// Use Body if Params is empty
		if anthropicReq.Requests[i].Params == nil && r.Body != nil {
			anthropicReq.Requests[i].Params = r.Body
		}
	}

	jsonData, err := providerUtils.MarshalSorted(anthropicReq)
	if err != nil {
		return nil, providerUtils.NewBifrostOperationError(schemas.ErrProviderRequestMarshal, err)
	}
	usedLargePayloadBody := setAnthropicRequestBody(ctx, req, jsonData)

	sendBackRawRequest := providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest)
	sendBackRawResponse := providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse)

	// Make request
	latency, bifrostErr, wait := providerUtils.MakeRequestWithContext(ctx, provider.client, req, resp)
	defer wait()
	if usedLargePayloadBody {
		providerUtils.DrainLargePayloadRemainder(ctx)
	}
	if bifrostErr != nil {
		return nil, providerUtils.EnrichError(ctx, bifrostErr, jsonData, nil, sendBackRawRequest, sendBackRawResponse, latency)
	}

	// Handle error response
	if resp.StatusCode() != fasthttp.StatusOK {
		provider.logger.Debug("error from %s provider: status %d", providerName, resp.StatusCode())
		return nil, providerUtils.SetErrorLatency(provider.parseKeyError(key, resp), latency)
	}

	body, err := providerUtils.CheckAndDecodeBody(resp)
	if err != nil {
		return nil, providerUtils.EnrichError(ctx, providerUtils.NewBifrostOperationError(schemas.ErrProviderResponseDecode, err), jsonData, nil, sendBackRawRequest, sendBackRawResponse, latency)
	}

	var anthropicResp AnthropicBatchResponse
	rawRequest, rawResponse, bifrostErr := providerUtils.HandleProviderResponse(body, &anthropicResp, jsonData, sendBackRawRequest, sendBackRawResponse)
	if bifrostErr != nil {
		return nil, providerUtils.EnrichError(ctx, bifrostErr, jsonData, body, sendBackRawRequest, sendBackRawResponse, latency)
	}

	return anthropicResp.ToBifrostBatchCreateResponse(latency, sendBackRawRequest, sendBackRawResponse, rawRequest, rawResponse), nil
}

// BatchList lists batch jobs using serial pagination across keys.
// Exhausts all pages from one key before moving to the next.
func (provider *AnthropicProvider) BatchList(ctx *schemas.BifrostContext, keys []schemas.Key, request *schemas.BifrostBatchListRequest) (*schemas.BifrostBatchListResponse, *schemas.BifrostError) {
	if err := providerUtils.CheckOperationAllowed(schemas.Anthropic, provider.customProviderConfig, schemas.BatchListRequest); err != nil {
		return nil, err
	}

	providerName := provider.GetProviderKey()
	sendBackRawResponse := providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse)

	// Initialize serial pagination helper (Anthropic uses AfterID for pagination)
	helper, err := providerUtils.NewSerialListHelper(keys, request.AfterID, provider.logger, true)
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
	// failed federated keys out first would shift every later key and misdirect saved cursors.
	if keyErr := provider.resolveKey(ctx, &key); keyErr != nil {
		return nil, keyErr
	}

	// Create request
	req := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseRequest(req)
	defer fasthttp.ReleaseResponse(resp)

	// Build URL with query params
	baseURL := provider.buildRequestURL(ctx, "/v1/messages/batches", schemas.BatchListRequest)
	values := url.Values{}
	if request.Limit > 0 {
		values.Set("limit", fmt.Sprintf("%d", request.Limit))
	}
	if request.BeforeID != nil && *request.BeforeID != "" {
		values.Set("before_id", *request.BeforeID)
	}
	// Use native cursor from serial helper instead of request.AfterID
	if nativeCursor != "" {
		values.Set("after_id", nativeCursor)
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
		setKeyAuth(req, key)
	}
	req.Header.Set("anthropic-version", provider.apiVersion)

	// Make request
	latency, bifrostErr, wait := providerUtils.MakeRequestWithContext(ctx, provider.client, req, resp)
	defer wait()
	if bifrostErr != nil {
		return nil, bifrostErr
	}

	// Handle error response
	if resp.StatusCode() != fasthttp.StatusOK {
		provider.logger.Debug("error from %s provider: status %d", providerName, resp.StatusCode())
		return nil, providerUtils.SetErrorLatency(provider.parseKeyError(key, resp), latency)
	}

	body, decodeErr := providerUtils.CheckAndDecodeBody(resp)
	if decodeErr != nil {
		return nil, providerUtils.NewBifrostOperationError(schemas.ErrProviderResponseDecode, decodeErr)
	}

	var anthropicResp AnthropicBatchListResponse
	_, _, bifrostErr = providerUtils.HandleProviderResponse(body, &anthropicResp, nil, false, sendBackRawResponse)
	if bifrostErr != nil {
		return nil, bifrostErr
	}

	// Convert batches to Bifrost format
	batches := make([]schemas.BifrostBatchRetrieveResponse, 0, len(anthropicResp.Data))
	var lastBatchID string
	for _, batch := range anthropicResp.Data {
		batches = append(batches, *batch.ToBifrostBatchRetrieveResponse(latency, false, false, nil, nil))
		lastBatchID = batch.ID
	}

	// Build cursor for next request
	// Anthropic uses LastID as the cursor for pagination
	nextCursor, hasMore := helper.BuildNextCursor(anthropicResp.HasMore, lastBatchID)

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
func (provider *AnthropicProvider) BatchRetrieve(ctx *schemas.BifrostContext, keys []schemas.Key, request *schemas.BifrostBatchRetrieveRequest) (*schemas.BifrostBatchRetrieveResponse, *schemas.BifrostError) {
	if err := providerUtils.CheckOperationAllowed(schemas.Anthropic, provider.customProviderConfig, schemas.BatchRetrieveRequest); err != nil {
		return nil, err
	}

	// batch id is required
	if request.BatchID == "" {
		return nil, providerUtils.NewBifrostOperationError("batch_id is required", nil)
	}
	escapedBatchID, idErr := providerUtils.EscapeResourceID(request.BatchID, "batch_id")
	if idErr != nil {
		return nil, idErr
	}

	providerName := provider.GetProviderKey()
	sendBackRawRequest := providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest)
	sendBackRawResponse := providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse)

	var lastErr *schemas.BifrostError
	for _, key := range keys {
		// Minted only when the loop reaches it, so a working earlier key never waits on this
		// key's token endpoint; a mint failure is this key's error and the next key is tried.
		if keyErr := provider.resolveKey(ctx, &key); keyErr != nil {
			lastErr = keyErr
			continue
		}
		// Create request
		req := fasthttp.AcquireRequest()
		resp := fasthttp.AcquireResponse()

		// Set headers
		providerUtils.SetExtraHeaders(ctx, req, provider.networkConfig.ExtraHeaders, nil)
		req.SetRequestURI(provider.buildRequestURL(
			ctx,
			"/v1/messages/batches/"+escapedBatchID,
			schemas.BatchRetrieveRequest,
		))
		req.Header.SetMethod(http.MethodGet)
		req.Header.SetContentType("application/json")

		if key.Value.GetValue() != "" {
			setKeyAuth(req, key)
		}
		req.Header.Set("anthropic-version", provider.apiVersion)

		// Make request
		latency, bifrostErr, wait := providerUtils.MakeRequestWithContext(ctx, provider.client, req, resp)
		if bifrostErr != nil {
			wait()
			fasthttp.ReleaseRequest(req)
			fasthttp.ReleaseResponse(resp)
			lastErr = bifrostErr
			continue
		}

		// Handle error response
		if resp.StatusCode() != fasthttp.StatusOK {
			provider.logger.Debug("error from %s provider: status %d", providerName, resp.StatusCode())
			lastErr = provider.parseKeyError(key, resp)
			wait()
			fasthttp.ReleaseRequest(req)
			fasthttp.ReleaseResponse(resp)
			continue
		}

		body, err := providerUtils.CheckAndDecodeBody(resp)
		if err != nil {
			wait()
			fasthttp.ReleaseRequest(req)
			fasthttp.ReleaseResponse(resp)
			lastErr = providerUtils.NewBifrostOperationError(schemas.ErrProviderResponseDecode, err)
			continue
		}

		var anthropicResp AnthropicBatchResponse
		rawRequest, rawResponse, bifrostErr := providerUtils.HandleProviderResponse(body, &anthropicResp, nil, sendBackRawRequest, sendBackRawResponse)
		if bifrostErr != nil {
			wait()
			fasthttp.ReleaseRequest(req)
			fasthttp.ReleaseResponse(resp)
			lastErr = bifrostErr
			continue
		}

		wait()
		fasthttp.ReleaseRequest(req)
		fasthttp.ReleaseResponse(resp)

		result := anthropicResp.ToBifrostBatchRetrieveResponse(latency, sendBackRawRequest, sendBackRawResponse, rawRequest, rawResponse)
		return result, nil
	}

	return nil, lastErr
}

// BatchCancel cancels a batch job by trying each key until successful.
func (provider *AnthropicProvider) BatchCancel(ctx *schemas.BifrostContext, keys []schemas.Key, request *schemas.BifrostBatchCancelRequest) (*schemas.BifrostBatchCancelResponse, *schemas.BifrostError) {
	if err := providerUtils.CheckOperationAllowed(schemas.Anthropic, provider.customProviderConfig, schemas.BatchCancelRequest); err != nil {
		return nil, err
	}

	// batch id is required
	if request.BatchID == "" {
		return nil, providerUtils.NewBifrostOperationError("batch_id is required", nil)
	}
	escapedBatchID, idErr := providerUtils.EscapeResourceID(request.BatchID, "batch_id")
	if idErr != nil {
		return nil, idErr
	}

	providerName := provider.GetProviderKey()
	sendBackRawRequest := providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest)
	sendBackRawResponse := providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse)

	var lastErr *schemas.BifrostError
	for _, key := range keys {
		// Minted only when the loop reaches it, so a working earlier key never waits on this
		// key's token endpoint; a mint failure is this key's error and the next key is tried.
		if keyErr := provider.resolveKey(ctx, &key); keyErr != nil {
			lastErr = keyErr
			continue
		}
		// Create request
		req := fasthttp.AcquireRequest()
		resp := fasthttp.AcquireResponse()

		// Set headers
		providerUtils.SetExtraHeaders(ctx, req, provider.networkConfig.ExtraHeaders, nil)
		req.SetRequestURI(provider.networkConfig.BaseURL + "/v1/messages/batches/" + escapedBatchID + "/cancel")
		req.Header.SetMethod(http.MethodPost)
		req.Header.SetContentType("application/json")

		if key.Value.GetValue() != "" {
			setKeyAuth(req, key)
		}
		req.Header.Set("anthropic-version", provider.apiVersion)

		// Make request
		latency, bifrostErr, wait := providerUtils.MakeRequestWithContext(ctx, provider.client, req, resp)
		if bifrostErr != nil {
			wait()
			fasthttp.ReleaseRequest(req)
			fasthttp.ReleaseResponse(resp)
			lastErr = bifrostErr
			continue
		}

		// Handle error response
		if resp.StatusCode() != fasthttp.StatusOK {
			provider.logger.Debug("error from %s provider: status %d", providerName, resp.StatusCode())
			lastErr = provider.parseKeyError(key, resp)
			wait()
			fasthttp.ReleaseRequest(req)
			fasthttp.ReleaseResponse(resp)
			continue
		}

		body, err := providerUtils.CheckAndDecodeBody(resp)
		if err != nil {
			wait()
			fasthttp.ReleaseRequest(req)
			fasthttp.ReleaseResponse(resp)
			lastErr = providerUtils.NewBifrostOperationError(schemas.ErrProviderResponseDecode, err)
			continue
		}

		var anthropicResp AnthropicBatchResponse
		rawRequest, rawResponse, bifrostErr := providerUtils.HandleProviderResponse(body, &anthropicResp, nil, sendBackRawRequest, sendBackRawResponse)
		if bifrostErr != nil {
			wait()
			fasthttp.ReleaseRequest(req)
			fasthttp.ReleaseResponse(resp)
			lastErr = bifrostErr
			continue
		}

		wait()
		fasthttp.ReleaseRequest(req)
		fasthttp.ReleaseResponse(resp)

		result := &schemas.BifrostBatchCancelResponse{
			ID:     anthropicResp.ID,
			Object: anthropicResp.Type,
			Status: ToBifrostBatchStatus(anthropicResp.ProcessingStatus),
			ExtraFields: schemas.BifrostResponseExtraFields{
				Latency: latency.Milliseconds(),
			},
		}

		if sendBackRawRequest {
			result.ExtraFields.RawRequest = rawRequest
		}

		if anthropicResp.CancelInitiatedAt != nil {
			cancellingAt := parseAnthropicTimestamp(*anthropicResp.CancelInitiatedAt)
			result.CancellingAt = &cancellingAt
		}

		if anthropicResp.RequestCounts != nil {
			result.RequestCounts = schemas.BatchRequestCounts{
				Total:     anthropicResp.RequestCounts.Processing + anthropicResp.RequestCounts.Succeeded + anthropicResp.RequestCounts.Errored + anthropicResp.RequestCounts.Canceled + anthropicResp.RequestCounts.Expired,
				Completed: anthropicResp.RequestCounts.Succeeded,
				Failed:    anthropicResp.RequestCounts.Errored,
			}
		}

		if sendBackRawResponse {
			result.ExtraFields.RawResponse = rawResponse
		}

		return result, nil
	}

	return nil, lastErr
}

// BatchDelete is not supported by the Anthropic provider.
func (provider *AnthropicProvider) BatchDelete(ctx *schemas.BifrostContext, keys []schemas.Key, request *schemas.BifrostBatchDeleteRequest) (*schemas.BifrostBatchDeleteResponse, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.BatchDeleteRequest, provider.GetProviderKey())
}

// BatchResults retrieves batch results by trying each key until found.
func (provider *AnthropicProvider) BatchResults(ctx *schemas.BifrostContext, keys []schemas.Key, request *schemas.BifrostBatchResultsRequest) (*schemas.BifrostBatchResultsResponse, *schemas.BifrostError) {
	if err := providerUtils.CheckOperationAllowed(schemas.Anthropic, provider.customProviderConfig, schemas.BatchResultsRequest); err != nil {
		return nil, err
	}

	if request.BatchID == "" {
		return nil, providerUtils.NewBifrostOperationError("batch_id is required", nil)
	}
	escapedBatchID, idErr := providerUtils.EscapeResourceID(request.BatchID, "batch_id")
	if idErr != nil {
		return nil, idErr
	}

	providerName := provider.GetProviderKey()

	var lastErr *schemas.BifrostError
	for _, key := range keys {
		// Minted only when the loop reaches it, so a working earlier key never waits on this
		// key's token endpoint; a mint failure is this key's error and the next key is tried.
		if keyErr := provider.resolveKey(ctx, &key); keyErr != nil {
			lastErr = keyErr
			continue
		}
		// Create request
		req := fasthttp.AcquireRequest()
		resp := fasthttp.AcquireResponse()

		// Set headers
		providerUtils.SetExtraHeaders(ctx, req, provider.networkConfig.ExtraHeaders, nil)
		req.SetRequestURI(provider.networkConfig.BaseURL + "/v1/messages/batches/" + escapedBatchID + "/results")
		req.Header.SetMethod(http.MethodGet)

		if key.Value.GetValue() != "" {
			setKeyAuth(req, key)
		}
		req.Header.Set("anthropic-version", provider.apiVersion)

		// Make request
		latency, bifrostErr, wait := providerUtils.MakeRequestWithContext(ctx, provider.client, req, resp)
		if bifrostErr != nil {
			wait()
			fasthttp.ReleaseRequest(req)
			fasthttp.ReleaseResponse(resp)
			lastErr = bifrostErr
			continue
		}

		// Handle error response
		if resp.StatusCode() != fasthttp.StatusOK {
			provider.logger.Debug("error from %s provider: status %d", providerName, resp.StatusCode())
			lastErr = provider.parseKeyError(key, resp)
			wait()
			fasthttp.ReleaseRequest(req)
			fasthttp.ReleaseResponse(resp)
			continue
		}

		body, err := providerUtils.CheckAndDecodeBody(resp)
		if err != nil {
			wait()
			fasthttp.ReleaseRequest(req)
			fasthttp.ReleaseResponse(resp)
			lastErr = providerUtils.NewBifrostOperationError(schemas.ErrProviderResponseDecode, err)
			continue
		}

		wait()
		fasthttp.ReleaseRequest(req)
		fasthttp.ReleaseResponse(resp)

		// Parse JSONL content - each line is a separate result
		var results []schemas.BatchResultItem

		parseResult := providerUtils.ParseJSONL(body, func(line []byte) error {
			var anthropicResult AnthropicBatchResultItem
			if err := sonic.Unmarshal(line, &anthropicResult); err != nil {
				// The parser's text quotes the line; the logged and returned error carry only its kind and length.
				parseErr := providerUtils.PayloadParseError(err, len(line))
				provider.logger.Warn("failed to parse batch result line: %v", parseErr)
				return parseErr
			}

			// Convert to Bifrost format
			resultItem := schemas.BatchResultItem{
				CustomID: anthropicResult.CustomID,
				Result: &schemas.BatchResultData{
					Type:    anthropicResult.Result.Type,
					Message: anthropicResult.Result.Message,
				},
			}

			if anthropicResult.Result.Error != nil {
				resultItem.Error = &schemas.BatchResultError{
					Code:    anthropicResult.Result.Error.Type,
					Message: anthropicResult.Result.Error.Message,
				}
			}

			results = append(results, resultItem)
			return nil
		})

		batchResultsResp := &schemas.BifrostBatchResultsResponse{
			BatchID:  request.BatchID,
			Endpoint: schemas.BatchEndpointMessages,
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

// Embedding is not supported by the Anthropic provider.
func (provider *AnthropicProvider) Embedding(ctx *schemas.BifrostContext, key schemas.Key, input *schemas.BifrostEmbeddingRequest) (*schemas.BifrostEmbeddingResponse, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.EmbeddingRequest, provider.GetProviderKey())
}

// Speech is not supported by the Anthropic provider.
func (provider *AnthropicProvider) Speech(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostSpeechRequest) (*schemas.BifrostSpeechResponse, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.SpeechRequest, provider.GetProviderKey())
}

// SpeechStream is not supported by the Anthropic provider.
func (provider *AnthropicProvider) SpeechStream(ctx *schemas.BifrostContext, postHookRunner schemas.PostHookRunner, postHookSpanFinalizer func(context.Context), key schemas.Key, request *schemas.BifrostSpeechRequest) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.SpeechStreamRequest, provider.GetProviderKey())
}

// Transcription is not supported by the Anthropic provider.
func (provider *AnthropicProvider) Transcription(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostTranscriptionRequest) (*schemas.BifrostTranscriptionResponse, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.TranscriptionRequest, provider.GetProviderKey())
}

// TranscriptionStream is not supported by the Anthropic provider.
func (provider *AnthropicProvider) TranscriptionStream(ctx *schemas.BifrostContext, postHookRunner schemas.PostHookRunner, postHookSpanFinalizer func(context.Context), key schemas.Key, request *schemas.BifrostTranscriptionRequest) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.TranscriptionStreamRequest, provider.GetProviderKey())
}

// ImageGeneration is not supported by the Anthropic provider.
func (provider *AnthropicProvider) ImageGeneration(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostImageGenerationRequest) (*schemas.BifrostImageGenerationResponse, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.ImageGenerationRequest, provider.GetProviderKey())
}

// ImageGenerationStream is not supported by the Anthropic provider.
func (provider *AnthropicProvider) ImageGenerationStream(ctx *schemas.BifrostContext, postHookRunner schemas.PostHookRunner, postHookSpanFinalizer func(context.Context), key schemas.Key, request *schemas.BifrostImageGenerationRequest) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.ImageGenerationStreamRequest, provider.GetProviderKey())
}

// ImageEdit is not supported by the Anthropic provider.
func (provider *AnthropicProvider) ImageEdit(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostImageEditRequest) (*schemas.BifrostImageGenerationResponse, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.ImageEditRequest, provider.GetProviderKey())
}

// ImageEditStream is not supported by the Anthropic provider.
func (provider *AnthropicProvider) ImageEditStream(ctx *schemas.BifrostContext, postHookRunner schemas.PostHookRunner, postHookSpanFinalizer func(context.Context), key schemas.Key, request *schemas.BifrostImageEditRequest) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.ImageEditStreamRequest, provider.GetProviderKey())
}

// ImageVariation is not supported by the Anthropic provider.
func (provider *AnthropicProvider) ImageVariation(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostImageVariationRequest) (*schemas.BifrostImageGenerationResponse, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.ImageVariationRequest, provider.GetProviderKey())
}

// Rerank is not supported by the Anthropic provider.
func (provider *AnthropicProvider) Rerank(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostRerankRequest) (*schemas.BifrostRerankResponse, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.RerankRequest, provider.GetProviderKey())
}

// Decision is not supported by the Anthropic provider.
func (provider *AnthropicProvider) Decision(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostDecisionRequest) (*schemas.BifrostDecisionResponse, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.DecisionRequest, provider.GetProviderKey())
}

// OCR is not supported by the Anthropic provider.
func (provider *AnthropicProvider) OCR(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostOCRRequest) (*schemas.BifrostOCRResponse, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.OCRRequest, provider.GetProviderKey())
}

// FileUpload uploads a file to Anthropic's Files API.
func (provider *AnthropicProvider) FileUpload(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostFileUploadRequest) (*schemas.BifrostFileUploadResponse, *schemas.BifrostError) {
	if err := providerUtils.CheckOperationAllowed(schemas.Anthropic, provider.customProviderConfig, schemas.FileUploadRequest); err != nil {
		return nil, err
	}

	providerName := provider.GetProviderKey()

	if len(request.File) == 0 {
		return nil, providerUtils.NewBifrostOperationError("file content is required", nil)
	}
	if keyErr := provider.resolveKey(ctx, &key); keyErr != nil {
		return nil, keyErr
	}

	// Create multipart form data
	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)

	// Add file field
	filename := request.Filename
	if filename == "" {
		filename = "file"
	}
	contentType := ""
	if request.ContentType != nil {
		contentType = strings.TrimSpace(*request.ContentType)
	}
	if request.ContentType != nil {
		ct := strings.TrimSpace(*request.ContentType)
		if strings.ContainsAny(ct, "\r\n") {
			return nil, providerUtils.NewBifrostOperationError("invalid content type: %s", fmt.Errorf("contains CR or LF characters"))
		}
		contentType = ct
	}
	var part io.Writer
	var err error
	if contentType != "" {
		header := make(textproto.MIMEHeader)
		header.Set("Content-Disposition", multipart.FileContentDisposition("file", filename))
		header.Set("Content-Type", contentType)
		part, err = writer.CreatePart(header)
	} else {
		part, err = writer.CreateFormFile("file", filename)
	}
	if err != nil {
		return nil, providerUtils.NewBifrostOperationError("failed to create form file", err)
	}
	if _, err := part.Write(request.File); err != nil {
		return nil, providerUtils.NewBifrostOperationError("failed to write file content", err)
	}

	if err := writer.Close(); err != nil {
		return nil, providerUtils.NewBifrostOperationError("failed to close multipart writer", err)
	}

	// Create request
	req := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseRequest(req)
	defer fasthttp.ReleaseResponse(resp)

	// Set headers
	providerUtils.SetExtraHeaders(ctx, req, provider.networkConfig.ExtraHeaders, nil)
	req.SetRequestURI(provider.buildRequestURL(ctx, "/v1/files", schemas.FileUploadRequest))
	req.Header.SetMethod(http.MethodPost)
	req.Header.SetContentType(writer.FormDataContentType())

	if key.Value.GetValue() != "" {
		setKeyAuth(req, key)
	}
	req.Header.Set("anthropic-version", provider.apiVersion)
	appendBetaHeader(req, AnthropicFilesAPIBetaHeader)
	req.SetBody(buf.Bytes())

	// Make request
	latency, bifrostErr, wait := providerUtils.MakeRequestWithContext(ctx, provider.client, req, resp)
	defer wait()
	if bifrostErr != nil {
		return nil, bifrostErr
	}

	// Handle error response
	if resp.StatusCode() != fasthttp.StatusOK && resp.StatusCode() != fasthttp.StatusCreated {
		provider.logger.Debug("error from %s provider: status %d", providerName, resp.StatusCode())
		return nil, providerUtils.SetErrorLatency(provider.parseKeyError(key, resp), latency)
	}

	body, err := providerUtils.CheckAndDecodeBody(resp)
	if err != nil {
		return nil, providerUtils.NewBifrostOperationError(schemas.ErrProviderResponseDecode, err)
	}

	var anthropicResp AnthropicFileResponse
	sendBackRawRequest := providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest)
	sendBackRawResponse := providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse)
	rawRequest, rawResponse, bifrostErr := providerUtils.HandleProviderResponse(body, &anthropicResp, nil, sendBackRawRequest, sendBackRawResponse)
	if bifrostErr != nil {
		return nil, bifrostErr
	}

	return anthropicResp.ToBifrostFileUploadResponse(latency, sendBackRawRequest, sendBackRawResponse, rawRequest, rawResponse), nil
}

// FileList lists files from all provided keys and aggregates results.
// FileList lists files using serial pagination across keys.
// Exhausts all pages from one key before moving to the next.
func (provider *AnthropicProvider) FileList(ctx *schemas.BifrostContext, keys []schemas.Key, request *schemas.BifrostFileListRequest) (*schemas.BifrostFileListResponse, *schemas.BifrostError) {
	if err := providerUtils.CheckOperationAllowed(schemas.Anthropic, provider.customProviderConfig, schemas.FileListRequest); err != nil {
		return nil, err
	}

	providerName := provider.GetProviderKey()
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
		return &schemas.BifrostFileListResponse{
			Object:  "list",
			Data:    []schemas.FileObject{},
			HasMore: false,
		}, nil
	}
	// Resolve only the key the cursor selects: the cursor stores a position, so filtering
	// failed federated keys out first would shift every later key and misdirect saved cursors.
	if keyErr := provider.resolveKey(ctx, &key); keyErr != nil {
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
	if request.Limit > 0 {
		values.Set("limit", fmt.Sprintf("%d", request.Limit))
	}
	// Use native cursor from serial helper instead of request.After
	if nativeCursor != "" {
		values.Set("after_id", nativeCursor)
	}
	if encodedValues := values.Encode(); encodedValues != "" {
		requestURL += "?" + encodedValues
	}

	// Set headers
	providerUtils.SetExtraHeaders(ctx, req, provider.networkConfig.ExtraHeaders, nil)
	req.SetRequestURI(requestURL)
	req.Header.SetMethod(http.MethodGet)
	req.Header.SetContentType("application/json")

	if key.Value.GetValue() != "" {
		setKeyAuth(req, key)
	}
	req.Header.Set("anthropic-version", provider.apiVersion)
	appendBetaHeader(req, AnthropicFilesAPIBetaHeader)

	// Make request
	latency, bifrostErr, wait := providerUtils.MakeRequestWithContext(ctx, provider.client, req, resp)
	defer wait()
	if bifrostErr != nil {
		return nil, bifrostErr
	}

	// Handle error response
	if resp.StatusCode() != fasthttp.StatusOK {
		provider.logger.Debug("error from %s provider: status %d", providerName, resp.StatusCode())
		return nil, providerUtils.SetErrorLatency(provider.parseKeyError(key, resp), latency)
	}

	body, decodeErr := providerUtils.CheckAndDecodeBody(resp)
	if decodeErr != nil {
		return nil, providerUtils.NewBifrostOperationError(schemas.ErrProviderResponseDecode, decodeErr)
	}

	var anthropicResp AnthropicFileListResponse
	_, _, bifrostErr = providerUtils.HandleProviderResponse(body, &anthropicResp, nil, sendBackRawRequest, sendBackRawResponse)
	if bifrostErr != nil {
		return nil, bifrostErr
	}

	// Convert files to Bifrost format
	files := make([]schemas.FileObject, 0, len(anthropicResp.Data))
	var lastFileID string
	for _, file := range anthropicResp.Data {
		files = append(files, schemas.FileObject{
			ID:           file.ID,
			Object:       file.Type,
			Bytes:        file.SizeBytes,
			CreatedAt:    parseAnthropicFileTimestamp(file.CreatedAt),
			Filename:     file.Filename,
			ContentType:  file.MimeType,
			Downloadable: file.Downloadable,
			Purpose:      schemas.FilePurposeBatch,
			Status:       schemas.FileStatusProcessed,
		})
		lastFileID = file.ID
	}

	// Build cursor for next request
	// Anthropic uses LastID as the cursor for pagination
	nextCursor, hasMore := helper.BuildNextCursor(anthropicResp.HasMore, lastFileID)

	// Convert to Bifrost response
	bifrostResp := &schemas.BifrostFileListResponse{
		Object:  "list",
		Data:    files,
		HasMore: hasMore,
		ExtraFields: schemas.BifrostResponseExtraFields{
			Latency: latency.Milliseconds(),
		},
	}
	if nextCursor != "" {
		bifrostResp.After = &nextCursor
	}

	return bifrostResp, nil
}

// FileRetrieve retrieves file metadata from Anthropic's Files API by trying each key until found.
func (provider *AnthropicProvider) FileRetrieve(ctx *schemas.BifrostContext, keys []schemas.Key, request *schemas.BifrostFileRetrieveRequest) (*schemas.BifrostFileRetrieveResponse, *schemas.BifrostError) {
	if err := providerUtils.CheckOperationAllowed(schemas.Anthropic, provider.customProviderConfig, schemas.FileRetrieveRequest); err != nil {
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
		if keyErr := provider.resolveKey(ctx, &key); keyErr != nil {
			lastErr = keyErr
			continue
		}
		// Create request
		req := fasthttp.AcquireRequest()
		resp := fasthttp.AcquireResponse()

		// Set headers
		providerUtils.SetExtraHeaders(ctx, req, provider.networkConfig.ExtraHeaders, nil)
		req.SetRequestURI(provider.buildRequestURL(
			ctx,
			"/v1/files/"+escapedFileID,
			schemas.FileRetrieveRequest,
		))
		req.Header.SetMethod(http.MethodGet)
		req.Header.SetContentType("application/json")

		if key.Value.GetValue() != "" {
			setKeyAuth(req, key)
		}
		req.Header.Set("anthropic-version", provider.apiVersion)
		appendBetaHeader(req, AnthropicFilesAPIBetaHeader)

		// Make request
		latency, bifrostErr, wait := providerUtils.MakeRequestWithContext(ctx, provider.client, req, resp)
		if bifrostErr != nil {
			wait()
			fasthttp.ReleaseRequest(req)
			fasthttp.ReleaseResponse(resp)
			lastErr = bifrostErr
			continue
		}

		// Handle error response
		if resp.StatusCode() != fasthttp.StatusOK {
			provider.logger.Debug("error from %s provider: status %d", providerName, resp.StatusCode())
			lastErr = provider.parseKeyError(key, resp)
			wait()
			fasthttp.ReleaseRequest(req)
			fasthttp.ReleaseResponse(resp)
			continue
		}

		body, err := providerUtils.CheckAndDecodeBody(resp)
		if err != nil {
			wait()
			fasthttp.ReleaseRequest(req)
			fasthttp.ReleaseResponse(resp)
			lastErr = providerUtils.NewBifrostOperationError(schemas.ErrProviderResponseDecode, err)
			continue
		}

		var anthropicResp AnthropicFileResponse
		rawRequest, rawResponse, bifrostErr := providerUtils.HandleProviderResponse(body, &anthropicResp, nil, sendBackRawRequest, sendBackRawResponse)
		if bifrostErr != nil {
			wait()
			fasthttp.ReleaseRequest(req)
			fasthttp.ReleaseResponse(resp)
			lastErr = bifrostErr
			continue
		}

		wait()
		fasthttp.ReleaseRequest(req)
		fasthttp.ReleaseResponse(resp)

		return anthropicResp.ToBifrostFileRetrieveResponse(latency, sendBackRawRequest, sendBackRawResponse, rawRequest, rawResponse), nil
	}

	return nil, lastErr
}

// FileDelete deletes a file from Anthropic's Files API by trying each key until successful.
func (provider *AnthropicProvider) FileDelete(ctx *schemas.BifrostContext, keys []schemas.Key, request *schemas.BifrostFileDeleteRequest) (*schemas.BifrostFileDeleteResponse, *schemas.BifrostError) {
	if err := providerUtils.CheckOperationAllowed(schemas.Anthropic, provider.customProviderConfig, schemas.FileDeleteRequest); err != nil {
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
		if keyErr := provider.resolveKey(ctx, &key); keyErr != nil {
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
			setKeyAuth(req, key)
		}
		req.Header.Set("anthropic-version", provider.apiVersion)
		appendBetaHeader(req, AnthropicFilesAPIBetaHeader)

		// Make request
		latency, bifrostErr, wait := providerUtils.MakeRequestWithContext(ctx, provider.client, req, resp)
		if bifrostErr != nil {
			wait()
			fasthttp.ReleaseRequest(req)
			fasthttp.ReleaseResponse(resp)
			lastErr = bifrostErr
			continue
		}

		// Handle error response
		if resp.StatusCode() != fasthttp.StatusOK && resp.StatusCode() != fasthttp.StatusNoContent {
			provider.logger.Debug("error from %s provider: status %d", providerName, resp.StatusCode())
			lastErr = provider.parseKeyError(key, resp)
			wait()
			fasthttp.ReleaseRequest(req)
			fasthttp.ReleaseResponse(resp)
			continue
		}

		// For 204 No Content, return success without parsing body
		if resp.StatusCode() == fasthttp.StatusNoContent {
			wait()
			fasthttp.ReleaseRequest(req)
			fasthttp.ReleaseResponse(resp)
			return &schemas.BifrostFileDeleteResponse{
				ID:      request.FileID,
				Object:  "file",
				Deleted: true,
				ExtraFields: schemas.BifrostResponseExtraFields{
					Latency: latency.Milliseconds(),
				},
			}, nil
		}

		body, err := providerUtils.CheckAndDecodeBody(resp)
		if err != nil {
			wait()
			fasthttp.ReleaseRequest(req)
			fasthttp.ReleaseResponse(resp)
			lastErr = providerUtils.NewBifrostOperationError(schemas.ErrProviderResponseDecode, err)
			continue
		}

		var anthropicResp AnthropicFileDeleteResponse
		rawRequest, rawResponse, bifrostErr := providerUtils.HandleProviderResponse(body, &anthropicResp, nil, sendBackRawRequest, sendBackRawResponse)
		if bifrostErr != nil {
			wait()
			fasthttp.ReleaseRequest(req)
			fasthttp.ReleaseResponse(resp)
			lastErr = bifrostErr
			continue
		}

		wait()
		fasthttp.ReleaseRequest(req)
		fasthttp.ReleaseResponse(resp)

		result := &schemas.BifrostFileDeleteResponse{
			ID:      anthropicResp.ID,
			Object:  "file",
			Deleted: anthropicResp.Type == "file_deleted",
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

// FileContent downloads file content from Anthropic's Files API by trying each key until found.
// Note: Only files created by skills or the code execution tool can be downloaded.
func (provider *AnthropicProvider) FileContent(ctx *schemas.BifrostContext, keys []schemas.Key, request *schemas.BifrostFileContentRequest) (*schemas.BifrostFileContentResponse, *schemas.BifrostError) {
	if err := providerUtils.CheckOperationAllowed(schemas.Anthropic, provider.customProviderConfig, schemas.FileContentRequest); err != nil {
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
		if keyErr := provider.resolveKey(ctx, &key); keyErr != nil {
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
			setKeyAuth(req, key)
		}
		req.Header.Set("anthropic-version", provider.apiVersion)
		appendBetaHeader(req, AnthropicFilesAPIBetaHeader)
		// Make request
		latency, bifrostErr, wait := providerUtils.MakeRequestWithContext(ctx, provider.client, req, resp)
		if bifrostErr != nil {
			wait()
			fasthttp.ReleaseRequest(req)
			fasthttp.ReleaseResponse(resp)
			lastErr = bifrostErr
			continue
		}

		// Handle error response
		if resp.StatusCode() != fasthttp.StatusOK {
			provider.logger.Debug("error from %s provider: status %d", providerName, resp.StatusCode())
			lastErr = provider.parseKeyError(key, resp)
			wait()
			fasthttp.ReleaseRequest(req)
			fasthttp.ReleaseResponse(resp)
			continue
		}

		body, err := providerUtils.CheckAndDecodeBody(resp)
		if err != nil {
			wait()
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
		wait()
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

// CountTokens counts tokens for a given request using Anthropic's API.
func (provider *AnthropicProvider) CountTokens(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostResponsesRequest) (*schemas.BifrostCountTokensResponse, *schemas.BifrostError) {
	if err := providerUtils.CheckOperationAllowed(schemas.Anthropic, provider.customProviderConfig, schemas.CountTokensRequest); err != nil {
		return nil, err
	}
	if keyErr := provider.resolveKey(ctx, &key); keyErr != nil {
		return nil, keyErr
	}
	response, bifrostErr := HandleAnthropicCountTokensRequest(
		ctx,
		provider.client,
		provider.buildRequestURL(ctx, "/v1/messages/count_tokens", schemas.CountTokensRequest),
		request,
		AnthropicRequestBuildConfig{
			Provider:                  schemas.Anthropic,
			Model:                     request.Model,
			IsCountTokens:             true,
			IsStreaming:               false,
			BetaHeaderOverrides:       provider.networkConfig.BetaHeaderOverrides,
			ShouldSendBackRawRequest:  provider.sendBackRawRequest,
			ShouldSendBackRawResponse: provider.sendBackRawResponse,
		},
		provider.anthropicRequestHeaders(ctx, key),
		provider.networkConfig.ExtraHeaders,
		nil,
		provider.logger,
	)
	provider.dropRejectedTokenOnError(key, bifrostErr)
	return response, bifrostErr
}

// HandleAnthropicCountTokensRequest counts tokens for a Responses-shaped request against an
// Anthropic-compatible /v1/messages/count_tokens endpoint. The signer is optional and mirrors
// HandleAnthropicChatCompletionRequest: providers whose endpoint needs a request-body signature
// (AWS SigV4 for Bedrock Mantle) supply one, and everyone else passes nil.
func HandleAnthropicCountTokensRequest(
	ctx *schemas.BifrostContext,
	client *fasthttp.Client,
	url string,
	request *schemas.BifrostResponsesRequest,
	config AnthropicRequestBuildConfig,
	headers map[string]string,
	extraHeaders map[string]schemas.SecretVar,
	signer providerUtils.BodySigner,
	logger schemas.Logger,
) (*schemas.BifrostCountTokensResponse, *schemas.BifrostError) {
	config.IsStreaming = false
	config.ExcludeFields = append(append([]string{}, config.ExcludeFields...), "max_tokens", "temperature")

	jsonBody, err := BuildAnthropicResponsesRequestBody(ctx, request, config)
	if err != nil {
		return nil, err
	}

	responseBody, latency, providerResponseHeaders, bifrostErr := completeRequest(ctx, client, url, jsonBody, headers, extraHeaders, config.BetaHeaderOverrides, config.Provider, schemas.CountTokensRequest, signer, logger)
	if providerResponseHeaders != nil {
		ctx.SetValue(schemas.BifrostContextKeyProviderResponseHeaders, providerResponseHeaders)
	}
	if bifrostErr != nil {
		return nil, providerUtils.EnrichError(ctx, bifrostErr, jsonBody, responseBody, config.ShouldSendBackRawRequest, config.ShouldSendBackRawResponse, latency)
	}

	anthropicResponse := &AnthropicCountTokensResponse{}
	rawRequest, rawResponse, bifrostErr := providerUtils.HandleProviderResponse(
		responseBody,
		anthropicResponse,
		jsonBody,
		providerUtils.ShouldSendBackRawRequest(ctx, config.ShouldSendBackRawRequest),
		providerUtils.ShouldSendBackRawResponse(ctx, config.ShouldSendBackRawResponse),
	)

	if bifrostErr != nil {
		return nil, providerUtils.EnrichError(ctx, bifrostErr, jsonBody, responseBody, config.ShouldSendBackRawRequest, config.ShouldSendBackRawResponse, latency)
	}

	response := anthropicResponse.ToBifrostCountTokensResponse(request.Model)
	response.Model = request.Model

	response.ExtraFields.Latency = latency.Milliseconds()
	response.ExtraFields.ProviderResponseHeaders = providerResponseHeaders

	if providerUtils.ShouldSendBackRawRequest(ctx, config.ShouldSendBackRawRequest) {
		response.ExtraFields.RawRequest = rawRequest
	}

	if providerUtils.ShouldSendBackRawResponse(ctx, config.ShouldSendBackRawResponse) {
		response.ExtraFields.RawResponse = rawResponse
	}

	return response, nil
}

// Compaction is not supported by the Anthropic provider.
func (provider *AnthropicProvider) Compaction(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostCompactionRequest) (*schemas.BifrostCompactionResponse, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.CompactionRequest, provider.GetProviderKey())
}

// VideoGeneration is not supported by the Anthropic provider.
func (provider *AnthropicProvider) VideoGeneration(_ *schemas.BifrostContext, _ schemas.Key, _ *schemas.BifrostVideoGenerationRequest) (*schemas.BifrostVideoGenerationResponse, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.VideoGenerationRequest, provider.GetProviderKey())
}

// VideoRetrieve is not supported by the Anthropic provider.
func (provider *AnthropicProvider) VideoRetrieve(_ *schemas.BifrostContext, _ schemas.Key, _ *schemas.BifrostVideoRetrieveRequest) (*schemas.BifrostVideoGenerationResponse, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.VideoRetrieveRequest, provider.GetProviderKey())
}

// VideoDownload is not supported by the Anthropic provider.
func (provider *AnthropicProvider) VideoDownload(_ *schemas.BifrostContext, _ schemas.Key, _ *schemas.BifrostVideoDownloadRequest) (*schemas.BifrostVideoDownloadResponse, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.VideoDownloadRequest, provider.GetProviderKey())
}

// VideoDelete is not supported by the Anthropic provider.
func (provider *AnthropicProvider) VideoDelete(_ *schemas.BifrostContext, _ schemas.Key, _ *schemas.BifrostVideoDeleteRequest) (*schemas.BifrostVideoDeleteResponse, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.VideoDeleteRequest, provider.GetProviderKey())
}

// VideoList is not supported by the Anthropic provider.
func (provider *AnthropicProvider) VideoList(_ *schemas.BifrostContext, _ schemas.Key, _ *schemas.BifrostVideoListRequest) (*schemas.BifrostVideoListResponse, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.VideoListRequest, provider.GetProviderKey())
}

// VideoEdit is not supported by the Anthropic provider.
func (provider *AnthropicProvider) VideoEdit(_ *schemas.BifrostContext, _ schemas.Key, _ *schemas.BifrostVideoEditRequest) (*schemas.BifrostVideoEditResponse, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.VideoEditRequest, provider.GetProviderKey())
}

// VideoRemix is not supported by the Anthropic provider.
func (provider *AnthropicProvider) VideoRemix(_ *schemas.BifrostContext, _ schemas.Key, _ *schemas.BifrostVideoRemixRequest) (*schemas.BifrostVideoGenerationResponse, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.VideoRemixRequest, provider.GetProviderKey())
}

// ContainerCreate is not supported by the Anthropic provider.
func (provider *AnthropicProvider) ContainerCreate(_ *schemas.BifrostContext, _ schemas.Key, _ *schemas.BifrostContainerCreateRequest) (*schemas.BifrostContainerCreateResponse, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.ContainerCreateRequest, provider.GetProviderKey())
}

// ContainerList is not supported by the Anthropic provider.
func (provider *AnthropicProvider) ContainerList(_ *schemas.BifrostContext, _ []schemas.Key, _ *schemas.BifrostContainerListRequest) (*schemas.BifrostContainerListResponse, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.ContainerListRequest, provider.GetProviderKey())
}

// ContainerRetrieve is not supported by the Anthropic provider.
func (provider *AnthropicProvider) ContainerRetrieve(_ *schemas.BifrostContext, _ []schemas.Key, _ *schemas.BifrostContainerRetrieveRequest) (*schemas.BifrostContainerRetrieveResponse, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.ContainerRetrieveRequest, provider.GetProviderKey())
}

// ContainerDelete is not supported by the Anthropic provider.
func (provider *AnthropicProvider) ContainerDelete(_ *schemas.BifrostContext, _ []schemas.Key, _ *schemas.BifrostContainerDeleteRequest) (*schemas.BifrostContainerDeleteResponse, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.ContainerDeleteRequest, provider.GetProviderKey())
}

// ContainerFileCreate is not supported by the Anthropic provider.
func (provider *AnthropicProvider) ContainerFileCreate(_ *schemas.BifrostContext, _ schemas.Key, _ *schemas.BifrostContainerFileCreateRequest) (*schemas.BifrostContainerFileCreateResponse, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.ContainerFileCreateRequest, provider.GetProviderKey())
}

// ContainerFileList is not supported by the Anthropic provider.
func (provider *AnthropicProvider) ContainerFileList(_ *schemas.BifrostContext, _ []schemas.Key, _ *schemas.BifrostContainerFileListRequest) (*schemas.BifrostContainerFileListResponse, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.ContainerFileListRequest, provider.GetProviderKey())
}

// ContainerFileRetrieve is not supported by the Anthropic provider.
func (provider *AnthropicProvider) ContainerFileRetrieve(_ *schemas.BifrostContext, _ []schemas.Key, _ *schemas.BifrostContainerFileRetrieveRequest) (*schemas.BifrostContainerFileRetrieveResponse, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.ContainerFileRetrieveRequest, provider.GetProviderKey())
}

// ContainerFileContent is not supported by the Anthropic provider.
func (provider *AnthropicProvider) ContainerFileContent(_ *schemas.BifrostContext, _ []schemas.Key, _ *schemas.BifrostContainerFileContentRequest) (*schemas.BifrostContainerFileContentResponse, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.ContainerFileContentRequest, provider.GetProviderKey())
}

// ContainerFileDelete is not supported by the Anthropic provider.
func (provider *AnthropicProvider) ContainerFileDelete(_ *schemas.BifrostContext, _ []schemas.Key, _ *schemas.BifrostContainerFileDeleteRequest) (*schemas.BifrostContainerFileDeleteResponse, *schemas.BifrostError) {
	return nil, providerUtils.NewUnsupportedOperationError(schemas.ContainerFileDeleteRequest, provider.GetProviderKey())
}

func (provider *AnthropicProvider) Passthrough(
	ctx *schemas.BifrostContext,
	key schemas.Key,
	req *schemas.BifrostPassthroughRequest,
) (*schemas.BifrostPassthroughResponse, *schemas.BifrostError) {
	if err := providerUtils.CheckOperationAllowed(schemas.Anthropic, provider.customProviderConfig, schemas.PassthroughRequest); err != nil {
		return nil, err
	}
	if keyErr := provider.resolveKey(ctx, &key); keyErr != nil {
		return nil, keyErr
	}

	url, err := providerUtils.BuildPassthroughURL(provider.networkConfig.BaseURL, req.Path, req.RawQuery)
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
		setKeyAuth(fasthttpReq, key)
	}
	fasthttpReq.Header.Set("anthropic-version", provider.apiVersion)

	fasthttpReq.SetBody(req.Body)

	latency, bifrostErr, wait := providerUtils.MakeRequestWithContext(ctx, provider.client, fasthttpReq, resp)
	defer wait()
	if bifrostErr != nil {
		return nil, bifrostErr
	}

	headers := providerUtils.ExtractPassthroughProviderResponseHeaders(resp)
	ctx.SetValue(schemas.BifrostContextKeyProviderResponseHeaders, headers)
	provider.dropRejectedToken(key, resp.StatusCode())

	body, err := providerUtils.CheckAndDecodeBody(resp)
	if err != nil {
		return nil, providerUtils.NewBifrostOperationError("failed to decode response body", err)
	}

	var passthroughUsage *schemas.BifrostPassthroughUsage
	if resp.StatusCode() >= 200 && resp.StatusCode() < 300 {
		passthroughUsage = ExtractAnthropicPassthroughUsage(req.Path, req.Body, body)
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

func (provider *AnthropicProvider) PassthroughStream(
	ctx *schemas.BifrostContext,
	postHookRunner schemas.PostHookRunner,
	postHookSpanFinalizer func(context.Context),
	key schemas.Key,
	req *schemas.BifrostPassthroughRequest,
) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	if err := providerUtils.CheckOperationAllowed(schemas.Anthropic, provider.customProviderConfig, schemas.PassthroughStreamRequest); err != nil {
		return nil, err
	}
	if keyErr := provider.resolveKey(ctx, &key); keyErr != nil {
		return nil, keyErr
	}

	url, err := providerUtils.BuildPassthroughURL(provider.networkConfig.BaseURL, req.Path, req.RawQuery)
	if err != nil {
		return nil, providerUtils.NewBifrostBadRequestError(err.Error())
	}

	startTime := time.Now()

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
		setKeyAuth(fasthttpReq, key)
	}
	fasthttpReq.Header.Set("anthropic-version", provider.apiVersion)

	fasthttpReq.SetBody(req.Body)

	activeClient := providerUtils.PrepareResponseStreaming(ctx, provider.streamingClient, resp)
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
		return nil, providerUtils.SetErrorLatency(providerUtils.NewBifrostUpstreamConnectionError(schemas.ErrProviderDoRequest, err), latency)
	}

	headers := providerUtils.ExtractPassthroughProviderResponseHeaders(resp)
	ctx.SetValue(schemas.BifrostContextKeyProviderResponseHeaders, headers)
	provider.dropRejectedToken(key, resp.StatusCode())

	bodyStream := resp.BodyStream()
	if bodyStream == nil {
		providerUtils.ReleaseStreamingResponse(ctx, resp)
		return nil, providerUtils.NewBifrostOperationError(
			"provider returned an empty stream body",
			fmt.Errorf("provider returned an empty stream body"),
		)
	}

	providerUtils.SetStreamIdleTimeoutIfEmpty(ctx, provider.networkConfig.StreamIdleTimeoutInSeconds)
	strippedPath := req.Path
	if idx := strings.IndexByte(strippedPath, '?'); idx >= 0 {
		strippedPath = strippedPath[:idx]
	}
	var messagesUsage *AnthropicPassthroughStreamUsage
	if strings.HasSuffix(strippedPath, "/messages") {
		messagesUsage = &AnthropicPassthroughStreamUsage{RequestBody: req.Body}
	}
	return providerUtils.StreamPassthrough(
		ctx, postHookRunner, postHookSpanFinalizer, resp, bodyStream,
		providerUtils.PassthroughStreamParams{
			StatusCode:       resp.StatusCode(),
			Headers:          headers,
			Path:             req.Path,
			RawRequest:       req.Body,
			CancellationBody: req.Body,
			StartTime:        startTime,
			Logger:           provider.logger,
			HasUsage:         HasAnthropicPassthroughUsage,
			Observe: func(event []byte) *schemas.BifrostPassthroughUsage {
				if messagesUsage != nil {
					return messagesUsage.ObserveEvent(event)
				}
				return ExtractAnthropicPassthroughUsage(req.Path, req.Body, event)
			},
		},
	), nil
}
