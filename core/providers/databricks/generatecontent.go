// Gemini on Databricks is served through Databricks' Gemini API instead of chat completions.
// Both surfaces expose it: /ai-gateway/gemini/v1beta/models/{model}:generateContent for Unity AI
// Gateway model services and /serving-endpoints/gemini/v1beta/models/{model}:generateContent for
// Model Serving endpoints, with :streamGenerateContent?alt=sse for streams. The chat surface
// converts Gemini requests itself into Google's OpenAPI subset, which rejects JSON Schema tool
// parameters (exclusiveMinimum, propertyNames) that coding agents send, and loses documents, audio
// and cache token usage. Gemini requests are converted by the same Gemini converter the Gemini
// and Vertex providers use. Databricks forwards the body to Vertex AI, so the fields Vertex
// rejects are removed the same way the Vertex provider removes them.
//
// A model can look like Gemini and still not be served this way (a custom model service routed
// to another provider). Databricks answers those with "Gemini API passthrough is not supported
// for model X"; the request is then served through chat completions and the decision is
// remembered per workspace and model, as Responses does for its version of that error.
package databricks

import (
	"context"
	"net/http"
	"net/url"

	"github.com/maximhq/bifrost/core/providers/gemini"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	schemas "github.com/maximhq/bifrost/core/schemas"
	"github.com/valyala/fasthttp"
)

const (
	aiGatewayGeminiModelsPath    = "/ai-gateway/gemini/v1beta/models/"
	modelServingGeminiModelsPath = "/serving-endpoints/gemini/v1beta/models/"

	// geminiPassthroughUnsupportedMarker is the fragment of the 400 body Databricks returns when
	// the model behind a name does not serve the Gemini API.
	geminiPassthroughUnsupportedMarker = "gemini api passthrough is not supported"
)

// geminiImageURLSchemes are the image URL schemes sent to Gemini as fileData.fileUri, as on
// Vertex. http(s) images are inlined before conversion (see inlineChatImageURLs), as they are on
// the chat surface.
var geminiImageURLSchemes = []string{"http", "https", "gs"}

// useGeminiAPI reports whether a request goes to the Gemini API: the model is Gemini, Databricks
// has not declined the route for it, and nothing pins the request to the chat surface (a raw
// body in the caller's own format, or a caller-supplied path override).
func (provider *DatabricksProvider) useGeminiAPI(ctx *schemas.BifrostContext, key schemas.Key, model string) bool {
	// Without an alias the family is the name check alone; skipping ResolveFamily keeps
	// non-Gemini requests free of its candidate-slice allocation.
	isGemini := schemas.IsGeminiModel(model)
	if schemas.GetResolvedAlias(ctx) != nil {
		isGemini = schemas.IsGeminiModelFamily(ctx, model)
	}
	if !isGemini || providerUtils.IsLargePayloadPassthroughEnabled(ctx) {
		return false
	}
	if useRaw, _ := ctx.Value(schemas.BifrostContextKeyUseRawRequestBody).(bool); useRaw {
		return false
	}
	if _, pinned := ctx.Value(schemas.BifrostContextKeyURLPath).(string); pinned {
		return false
	}
	_, declined := provider.geminiUnsupported.Load(provider.routeCacheKey(key, model))
	return !declined
}

// geminiDeclined reports whether Databricks refused the Gemini API for this model, and remembers
// the refusal so later requests skip the failing round trip.
func (provider *DatabricksProvider) geminiDeclined(key schemas.Key, model string, bErr *schemas.BifrostError) bool {
	if !isPassthroughUnsupported(bErr, geminiPassthroughUnsupportedMarker) {
		return false
	}
	cacheKey := provider.routeCacheKey(key, model)
	if _, loaded := provider.geminiUnsupported.LoadOrStore(cacheKey, struct{}{}); !loaded {
		provider.logger.Info("[databricks] Gemini API declined for %s; using chat completions from now on", cacheKey)
	}
	return true
}

// prepareGeminiRequest resolves the generateContent (or streamGenerateContent) URL for the
// request's surface, with the wire model name in the path, and the headers every call needs.
func (provider *DatabricksProvider) prepareGeminiRequest(ctx *schemas.BifrostContext, key schemas.Key, model string, stream bool) (string, map[string]string, *schemas.BifrostError) {
	host, bErr := provider.resolveWorkspaceHost(key)
	if bErr != nil {
		return "", nil, bErr
	}
	base := modelServingGeminiModelsPath
	if resolveAPIFormat(ctx, key, model) == schemas.DatabricksAPIFormatAIGateway {
		base = aiGatewayGeminiModelsPath
	}
	method := ":generateContent"
	if stream {
		method = ":streamGenerateContent?alt=sse"
	}
	headers, bErr := provider.authHeader(ctx, key)
	if bErr != nil {
		return "", nil, bErr
	}
	if stream {
		headers["Accept"] = "text/event-stream"
	}
	if tags := provider.gatewayTagsHeader(ctx, key); tags != "" {
		headers[gatewayRequestTagsHeader] = tags
	}
	return "https://" + host + base + url.PathEscape(wireModel(ctx, key, model)) + method, headers, nil
}

// stripVertexRejectedFields removes what Vertex AI rejects from a Gemini body, as the Vertex
// provider does: service_tier (Vertex reads tiers from a header, and Databricks applies its own
// priority mode on chat completions only), and the ids on function calls and responses.
func stripVertexRejectedFields(reqBody *gemini.GeminiGenerationRequest) {
	reqBody.ServiceTier = ""
	for _, content := range reqBody.Contents {
		for _, part := range content.Parts {
			if part == nil {
				continue
			}
			if part.FunctionCall != nil {
				part.FunctionCall.ID = ""
			}
			if part.FunctionResponse != nil {
				part.FunctionResponse.ID = ""
			}
		}
	}
}

// geminiChatBody converts a chat request into a Databricks Gemini body.
func geminiChatBody(ctx *schemas.BifrostContext, request *schemas.BifrostChatRequest) ([]byte, *schemas.BifrostError) {
	request, bErr := inlineChatImageURLs(ctx, request)
	if bErr != nil {
		return nil, bErr
	}
	reqBody, err := gemini.ToGeminiChatCompletionRequestWithImageURLSchemes(ctx, request, geminiImageURLSchemes...)
	if err != nil {
		return nil, geminiConversionError(err)
	}
	if reqBody == nil {
		return nil, providerUtils.NewBifrostOperationError("chat completion input is not provided", nil)
	}
	stripVertexRejectedFields(reqBody)
	return marshalGeminiBody(reqBody)
}

// geminiResponsesBody converts a Responses request into a Databricks Gemini body.
func geminiResponsesBody(ctx *schemas.BifrostContext, request *schemas.BifrostResponsesRequest) ([]byte, *schemas.BifrostError) {
	request, bErr := inlineResponsesImageURLs(ctx, request)
	if bErr != nil {
		return nil, bErr
	}
	reqBody, err := gemini.ToGeminiResponsesRequestWithImageURLSchemes(ctx, request, geminiImageURLSchemes...)
	if err != nil {
		return nil, geminiConversionError(err)
	}
	if reqBody == nil {
		return nil, providerUtils.NewBifrostOperationError("responses input is not provided", nil)
	}
	stripVertexRejectedFields(reqBody)
	return marshalGeminiBody(reqBody)
}

func marshalGeminiBody(reqBody *gemini.GeminiGenerationRequest) ([]byte, *schemas.BifrostError) {
	jsonBody, err := providerUtils.MarshalSorted(reqBody)
	if err != nil {
		return nil, providerUtils.NewBifrostOperationError(schemas.ErrProviderRequestMarshal, err)
	}
	return jsonBody, nil
}

// geminiConversionError keeps a converter's bad-request error a 400.
func geminiConversionError(err error) *schemas.BifrostError {
	if badRequest, ok := providerUtils.AsBifrostBadRequestError(err); ok {
		return badRequest
	}
	return providerUtils.NewBifrostOperationError(schemas.ErrProviderRequestMarshal, err)
}

// generateContent sends a unary Gemini request and decodes the reply into geminiResponse. Errors
// are parsed as Databricks errors, the envelope every Databricks route uses.
func (provider *DatabricksProvider) generateContent(ctx *schemas.BifrostContext, url string, headers map[string]string, jsonBody []byte, geminiResponse *gemini.GenerateContentResponse) (schemas.BifrostResponseExtraFields, *schemas.BifrostError) {
	sendBackRawRequest := providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest)
	sendBackRawResponse := providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse)

	req := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseRequest(req)
	defer fasthttp.ReleaseResponse(resp)

	providerUtils.SetExtraHeaders(ctx, req, provider.networkConfig.ExtraHeaders, nil)
	req.SetRequestURI(url)
	req.Header.SetMethod(http.MethodPost)
	req.Header.SetContentType("application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	req.SetBody(jsonBody)

	var extra schemas.BifrostResponseExtraFields
	latency, bErr, wait := providerUtils.MakeRequestWithContext(ctx, provider.client, req, resp)
	defer wait()
	if bErr != nil {
		return extra, providerUtils.EnrichError(ctx, bErr, jsonBody, nil, sendBackRawRequest, sendBackRawResponse, latency)
	}
	extra.Latency = latency.Milliseconds()
	extra.ProviderResponseHeaders = providerUtils.ExtractProviderResponseHeaders(resp)
	ctx.SetValue(schemas.BifrostContextKeyProviderResponseHeaders, extra.ProviderResponseHeaders)

	if resp.StatusCode() != fasthttp.StatusOK {
		return extra, providerUtils.EnrichError(ctx, parseDatabricksError(resp), jsonBody, nil, sendBackRawRequest, sendBackRawResponse, latency)
	}
	respBody, err := providerUtils.CheckAndDecodeBody(resp)
	if err != nil {
		rawErrBody := append([]byte(nil), resp.Body()...)
		return extra, providerUtils.EnrichError(ctx, providerUtils.NewBifrostOperationError(schemas.ErrProviderResponseDecode, err), jsonBody, rawErrBody, sendBackRawRequest, sendBackRawResponse, latency)
	}
	rawRequest, rawResponse, bErr := providerUtils.HandleProviderResponseCtx(ctx, respBody, geminiResponse, jsonBody, sendBackRawRequest, sendBackRawResponse)
	if bErr != nil {
		return extra, providerUtils.EnrichError(ctx, bErr, jsonBody, respBody, sendBackRawRequest, sendBackRawResponse, latency)
	}
	if sendBackRawRequest {
		extra.RawRequest = rawRequest
	}
	if sendBackRawResponse {
		extra.RawResponse = rawResponse
	}
	return extra, nil
}

// geminiChatCompletion serves a chat request through the Gemini API.
func (provider *DatabricksProvider) geminiChatCompletion(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostChatRequest) (*schemas.BifrostChatResponse, *schemas.BifrostError) {
	url, headers, bErr := provider.prepareGeminiRequest(ctx, key, request.Model, false)
	if bErr != nil {
		return nil, bErr
	}
	jsonBody, bErr := geminiChatBody(ctx, request)
	if bErr != nil {
		return nil, bErr
	}
	var geminiResponse gemini.GenerateContentResponse
	extra, bErr := provider.generateContent(ctx, url, headers, jsonBody, &geminiResponse)
	if bErr != nil {
		return nil, bErr
	}
	response := geminiResponse.ToBifrostChatResponse()
	response.ExtraFields.Latency = extra.Latency
	response.ExtraFields.ProviderResponseHeaders = extra.ProviderResponseHeaders
	response.ExtraFields.RawRequest = extra.RawRequest
	response.ExtraFields.RawResponse = extra.RawResponse
	return response, nil
}

// geminiChatCompletionStream serves a streaming chat request through the Gemini API. An upstream
// refusal returns before any chunk is produced, so the caller can still fall back.
func (provider *DatabricksProvider) geminiChatCompletionStream(ctx *schemas.BifrostContext, postHookRunner schemas.PostHookRunner, postHookSpanFinalizer func(context.Context), key schemas.Key, request *schemas.BifrostChatRequest) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	url, headers, bErr := provider.prepareGeminiRequest(ctx, key, request.Model, true)
	if bErr != nil {
		return nil, bErr
	}
	jsonBody, bErr := geminiChatBody(ctx, request)
	if bErr != nil {
		return nil, bErr
	}
	stream, bErr := gemini.HandleGeminiChatCompletionStream(
		ctx,
		provider.streamingClient,
		url,
		jsonBody,
		headers,
		provider.networkConfig.ExtraHeaders,
		provider.networkConfig.StreamIdleTimeoutInSeconds,
		providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest),
		providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse),
		provider.GetProviderKey(),
		request.Model,
		postHookRunner,
		nil,
		provider.logger,
		postHookSpanFinalizer,
	)
	surfacePlainTextError(bErr)
	return stream, bErr
}

// geminiResponses serves a Responses request through the Gemini API.
func (provider *DatabricksProvider) geminiResponses(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostResponsesRequest) (*schemas.BifrostResponsesResponse, *schemas.BifrostError) {
	url, headers, bErr := provider.prepareGeminiRequest(ctx, key, request.Model, false)
	if bErr != nil {
		return nil, bErr
	}
	gemini.RecordGeminiClientToolSearch(ctx, request)
	jsonBody, bErr := geminiResponsesBody(ctx, request)
	if bErr != nil {
		return nil, bErr
	}
	var geminiResponse gemini.GenerateContentResponse
	extra, bErr := provider.generateContent(ctx, url, headers, jsonBody, &geminiResponse)
	if bErr != nil {
		return nil, bErr
	}
	response := geminiResponse.ToResponsesBifrostResponsesResponse()
	gemini.MarkGeminiClientToolSearchCalls(ctx, response)
	response.ExtraFields.Latency = extra.Latency
	response.ExtraFields.ProviderResponseHeaders = extra.ProviderResponseHeaders
	response.ExtraFields.RawRequest = extra.RawRequest
	response.ExtraFields.RawResponse = extra.RawResponse
	return response, nil
}

// geminiResponsesStream serves a streaming Responses request through the Gemini API.
func (provider *DatabricksProvider) geminiResponsesStream(ctx *schemas.BifrostContext, postHookRunner schemas.PostHookRunner, postHookSpanFinalizer func(context.Context), key schemas.Key, request *schemas.BifrostResponsesRequest) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	url, headers, bErr := provider.prepareGeminiRequest(ctx, key, request.Model, true)
	if bErr != nil {
		return nil, bErr
	}
	gemini.RecordGeminiClientToolSearch(ctx, request)
	jsonBody, bErr := geminiResponsesBody(ctx, request)
	if bErr != nil {
		return nil, bErr
	}
	stream, bErr := gemini.HandleGeminiResponsesStream(
		ctx,
		provider.streamingClient,
		url,
		jsonBody,
		headers,
		provider.networkConfig.ExtraHeaders,
		provider.networkConfig.StreamIdleTimeoutInSeconds,
		providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest),
		providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse),
		provider.GetProviderKey(),
		request.Model,
		postHookRunner,
		nil,
		provider.logger,
		postHookSpanFinalizer,
	)
	surfacePlainTextError(bErr)
	return stream, bErr
}
