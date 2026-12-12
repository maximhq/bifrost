package vertex

import (
	"cmp"
	"context"
	"slices"
	"strings"

	"github.com/maximhq/bifrost/core/providers/openai"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/valyala/fasthttp"
)

// openAIEndpointURL keeps the transport method separate from the served model.
// Only explicitly configured endpoints take this path; existing publisher and
// tuned-Gemini routing is unchanged. No endpoint or credential state is built here.
func openAIEndpointURL(ctx *schemas.BifrostContext, key schemas.Key, endpoint *schemas.VertexEndpoint, stream bool) (string, *schemas.BifrostError) {
	if err := endpoint.Validate(); err != nil {
		return "", providerUtils.NewConfigurationError(err.Error())
	}
	project := resolveVertexProjectID(ctx, key)
	region := resolveVertexRegion(ctx, key)
	if project == "" || region == "" {
		return "", providerUtils.NewConfigurationError("project ID and region are required for a Vertex custom endpoint")
	}
	if !vertexRegionRe.MatchString(region) || (region == "global" && endpoint.Format != schemas.VertexEndpointOpenAIResponses) || region == "us" || region == "eu" {
		return "", providerUtils.NewConfigurationError("a Vertex custom endpoint requires a regional location such as us-west1")
	}
	project, err := providerUtils.EscapeResourceID(project, "project_id")
	if err != nil {
		return "", err
	}
	if endpoint.Format == schemas.VertexEndpointOpenAIResponses {
		return getVertexProjectLocationURL(region, "v1", project) + "/publishers/" + endpoint.Publisher + "/v1/responses", nil
	}
	if endpoint.Method == schemas.VertexEndpointChatCompletions {
		return getVertexEndpointURL(region, "v1beta1", project, endpoint.EndpointID+"/chat/completions", ""), nil
	}
	suffix := ":rawPredict"
	if stream {
		suffix = ":streamRawPredict"
	}
	return getVertexEndpointURL(region, "v1", project, endpoint.EndpointID, suffix), nil
}

func (provider *VertexProvider) openAIEndpointAuth(key schemas.Key) (map[string]string, *schemas.BifrostError) {
	if key.VertexKeyConfig == nil {
		return nil, providerUtils.NewConfigurationError("vertex key config is required")
	}
	source, err := provider.getAuthTokenSource(key)
	if err != nil {
		return nil, providerUtils.NewBifrostOperationError("error creating auth token source", err)
	}
	token, err := source.Token()
	if err != nil {
		provider.removeVertexClient(key)
		return nil, providerUtils.NewBifrostOperationError("error getting token", err)
	}
	return map[string]string{"Authorization": "Bearer " + token.AccessToken}, nil
}

// openAIEndpointError handles errors from both the Vertex front door and the
// model container, preserving the existing credential eviction on 401/403.
func (provider *VertexProvider) openAIEndpointError(key schemas.Key) openai.ErrorConverter {
	return func(resp *fasthttp.Response) *schemas.BifrostError {
		if resp.StatusCode() == fasthttp.StatusUnauthorized || resp.StatusCode() == fasthttp.StatusForbidden {
			provider.removeVertexClient(key)
		}
		return parseVertexError(resp)
	}
}

func (provider *VertexProvider) openAIChatCompletion(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostChatRequest, endpoint *schemas.VertexEndpoint) (*schemas.BifrostChatResponse, *schemas.BifrostError) {
	url, err := openAIEndpointURL(ctx, key, endpoint, false)
	if err != nil {
		return nil, err
	}
	headers, err := provider.openAIEndpointAuth(key)
	if err != nil {
		return nil, err
	}
	return openai.HandleOpenAIChatCompletionRequest(
		ctx, provider.client, url, request, headers, provider.networkConfig.ExtraHeaders,
		providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest),
		providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse),
		provider.GetProviderKey(), nil, provider.openAIEndpointError(key), nil, provider.logger,
	)
}

func (provider *VertexProvider) openAIChatCompletionStream(ctx *schemas.BifrostContext, postHookRunner schemas.PostHookRunner, postHookSpanFinalizer func(context.Context), key schemas.Key, request *schemas.BifrostChatRequest, endpoint *schemas.VertexEndpoint) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	url, err := openAIEndpointURL(ctx, key, endpoint, true)
	if err != nil {
		return nil, err
	}
	headers, err := provider.openAIEndpointAuth(key)
	if err != nil {
		return nil, err
	}
	return openai.HandleOpenAIChatCompletionStreaming(
		ctx, provider.streamingClient, url, request, headers, provider.networkConfig.ExtraHeaders,
		provider.networkConfig.StreamIdleTimeoutInSeconds,
		providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest),
		providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse),
		provider.GetProviderKey(), postHookRunner, nil, nil, provider.openAIEndpointError(key), nil, nil, nil,
		provider.logger, postHookSpanFinalizer,
	)
}

// isOpenAIPublisherModel reports whether model is served by the openai publisher's
// Responses endpoint (GPT-6 and later). gpt-oss stays on the openapi MaaS endpoint.
func isOpenAIPublisherModel(ctx *schemas.BifrostContext, model string) bool {
	return schemas.IsOpenAIModelFamily(ctx, model) &&
		!strings.Contains(strings.ToLower(schemas.ResolveCanonicalModel(ctx, model)), "gpt-oss")
}

// openAIPublisherURL is path under the openai publisher's OpenAI-compatible API, which
// serves /responses, /responses/{id} and /responses/compact.
func openAIPublisherURL(ctx *schemas.BifrostContext, key schemas.Key, path string) (string, *schemas.BifrostError) {
	projectID := resolveVertexProjectID(ctx, key)
	if projectID == "" {
		return "", providerUtils.NewConfigurationError("project ID is not set")
	}
	// A key that names no region serves the publisher at global, as Interactions does.
	region := resolveVertexRegion(ctx, key)
	if region == "" {
		region = "global"
	}
	return getVertexProjectLocationURL(region, "v1", projectID) + "/publishers/openai/v1" + path, nil
}

func publisherResponsesOnly() *schemas.BifrostError {
	return providerUtils.NewBifrostBadRequestError("this Vertex model supports only /v1/responses and /v1/chat/completions")
}

func publisherResponsesURL(ctx *schemas.BifrostContext, key schemas.Key, endpoint *schemas.VertexEndpoint) (string, *schemas.BifrostError) {
	if endpoint == nil {
		return openAIPublisherURL(ctx, key, "/responses")
	}
	if ctx.Value(schemas.BifrostContextKeyIntegrationType) == "anthropic" {
		return "", publisherResponsesOnly()
	}
	return openAIEndpointURL(ctx, key, endpoint, false)
}

func publisherWireModel(model string) string {
	return model[strings.LastIndexByte(model, '/')+1:]
}

func publisherResponsesRequest(request *schemas.BifrostResponsesRequest) *schemas.BifrostResponsesRequest {
	model := publisherWireModel(request.Model)
	if model == request.Model {
		return request
	}
	wire := *request
	wire.Model = model
	return &wire
}

func publisherChatRequest(request *schemas.BifrostChatRequest) (*schemas.BifrostResponsesRequest, *schemas.BifrostError) {
	if p := request.Params; p != nil {
		switch {
		case p.N != nil && *p.N != 1:
			return nil, providerUtils.NewBifrostBadRequestError("n must be 1 for Vertex publisher Chat Completions")
		case len(p.Stop) != 0:
			return nil, providerUtils.NewBifrostBadRequestError("stop is not supported by Vertex publisher Chat Completions")
		case p.LogProbs != nil:
			return nil, providerUtils.NewBifrostBadRequestError("logprobs is not supported by Vertex publisher Chat Completions")
		case p.LogitBias != nil:
			return nil, providerUtils.NewBifrostBadRequestError("logit_bias is not supported by Vertex publisher Chat Completions")
		}
	}
	wire := request.ToResponsesRequest()
	wire.Model = publisherWireModel(wire.Model)
	return wire, nil
}

// Responses deltas omit the envelope and index all output items. Chat repeats the
// envelope and numbers only tool calls, including interleaved argument deltas.
func publisherChatStream(next schemas.PostHookRunner, model string, includeUsage bool) schemas.PostHookRunner {
	var id string
	var created int
	var indexes map[int]uint16
	return func(ctx *schemas.BifrostContext, resp *schemas.BifrostResponse, err *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
		if resp != nil && resp.ResponsesStreamResponse != nil {
			event := resp.ResponsesStreamResponse
			chat := event.ToBifrostChatResponse()
			id = cmp.Or(chat.ID, id)
			created = cmp.Or(chat.Created, created)
			model = cmp.Or(chat.Model, model)
			chat.ID, chat.Created, chat.Model = id, created, model
			if event.OutputIndex != nil && len(chat.Choices) > 0 {
				if delta := chat.Choices[0].Delta; delta != nil && len(delta.ToolCalls) > 0 {
					if indexes == nil {
						indexes = make(map[int]uint16)
					}
					index, ok := indexes[*event.OutputIndex]
					if !ok {
						index = uint16(len(indexes))
						indexes[*event.OutputIndex] = index
					}
					delta.ToolCalls[0].Index = index
				}
			}
			resp.ResponsesStreamResponse = nil
			resp.ChatResponse = chat
		}
		resp, err = next(ctx, resp, err)
		// Hooks always see usage for accounting. Strip it only from the client copy.
		if !includeUsage && resp != nil && resp.ChatResponse != nil && resp.ChatResponse.Usage != nil {
			out, chat := *resp, *resp.ChatResponse
			chat.Usage = nil
			out.ChatResponse = &chat
			return &out, err
		}
		return resp, err
	}
}

func (provider *VertexProvider) openAIPublisherResponses(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostResponsesRequest, endpoint *schemas.VertexEndpoint) (*schemas.BifrostResponsesResponse, *schemas.BifrostError) {
	url, err := publisherResponsesURL(ctx, key, endpoint)
	if err != nil {
		return nil, err
	}
	if endpoint != nil && ctx.Value(schemas.BifrostContextKeyUseRawRequestBody) == true {
		ctx.SetValue(schemas.BifrostContextKeyUseRawRequestBody, false)
		defer ctx.SetValue(schemas.BifrostContextKeyUseRawRequestBody, true)
	}
	headers, err := provider.openAIEndpointAuth(key)
	if err != nil {
		return nil, err
	}
	response, bifrostErr := openai.HandleOpenAIResponsesRequest(
		ctx, provider.client, url, request, headers, provider.networkConfig.ExtraHeaders,
		providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest),
		providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse),
		provider.GetProviderKey(), nil, provider.openAIEndpointError(key), nil, provider.logger,
	)
	// Report the hosted tools the converter left out, which Vertex does not run.
	if response != nil {
		if dropped, ok := ctx.Value(schemas.BifrostContextKeyDroppedUnsupportedTools).([]string); ok && len(dropped) > 0 {
			response.ExtraFields.DroppedUnsupportedTools = dropped
		}
	}
	return response, bifrostErr
}

func (provider *VertexProvider) openAIPublisherResponsesStream(ctx *schemas.BifrostContext, postHookRunner schemas.PostHookRunner, postHookSpanFinalizer func(context.Context), key schemas.Key, request *schemas.BifrostResponsesRequest, endpoint *schemas.VertexEndpoint) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	url, err := publisherResponsesURL(ctx, key, endpoint)
	if err != nil {
		return nil, err
	}
	if endpoint != nil && ctx.Value(schemas.BifrostContextKeyUseRawRequestBody) == true {
		ctx.SetValue(schemas.BifrostContextKeyUseRawRequestBody, false)
		defer ctx.SetValue(schemas.BifrostContextKeyUseRawRequestBody, true)
	}
	headers, err := provider.openAIEndpointAuth(key)
	if err != nil {
		return nil, err
	}
	return openai.HandleOpenAIResponsesStreaming(
		ctx, provider.streamingClient, url, request, headers, provider.networkConfig.ExtraHeaders,
		provider.networkConfig.StreamIdleTimeoutInSeconds,
		providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest),
		providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse),
		provider.GetProviderKey(), postHookRunner, nil, provider.openAIEndpointError(key), nil, nil, nil,
		provider.logger, postHookSpanFinalizer,
	)
}

// openAIPublisherCompaction compacts a conversation on the openai publisher's
// /responses/compact endpoint.
func (provider *VertexProvider) openAIPublisherCompaction(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostCompactionRequest) (*schemas.BifrostCompactionResponse, *schemas.BifrostError) {
	url, err := openAIPublisherURL(ctx, key, "/responses/compact")
	if err != nil {
		return nil, err
	}
	headers, err := provider.openAIEndpointAuth(key)
	if err != nil {
		return nil, err
	}
	return openai.HandleOpenAICompactionRequest(
		ctx, provider.client, url, request, headers, provider.networkConfig.ExtraHeaders,
		providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest),
		providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse),
		provider.GetProviderKey(), provider.openAIEndpointError(key), provider.logger,
	)
}

// isOpenAIPublisherResponseID reports whether id names a response the openai publisher stored
// (resp_…). Gemini Interactions ids never take that form; Bifrost's generateContent responses do,
// but store nothing, so the publisher lookup is the only one that can find a resp_ id.
func isOpenAIPublisherResponseID(id string) bool {
	return strings.HasPrefix(id, "resp_")
}

// openAIPublisherResponseURL is a stored response on the openai publisher.
func openAIPublisherResponseURL(ctx *schemas.BifrostContext, key schemas.Key, responseID string) (string, *schemas.BifrostError) {
	escaped, err := providerUtils.EscapeResourceID(responseID, "response_id")
	if err != nil {
		return "", err
	}
	return openAIPublisherURL(ctx, key, "/responses/"+escaped)
}

// vertexOpenAIPublisherLocations are the locations Google serves the openai publisher in.
var vertexOpenAIPublisherLocations = []string{"global", "us"}

// openAIPublisherPlaces returns key as it stands for each place a stored response can live: its own
// project and region, then those its aliases override, since a lookup by id names no model to resolve
// an alias with. A request whose alias is already resolved names the one place. Any other location
// answers 5xx, which would end the lookup, so such places are left out (the key as it stands when none
// serves) and global places come first.
func openAIPublisherPlaces(ctx *schemas.BifrostContext, key schemas.Key) []schemas.Key {
	if schemas.GetResolvedAlias(ctx) != nil {
		return []schemas.Key{key}
	}
	all := interactionsPlaceKeys(key, "")
	places := make([]schemas.Key, 0, len(all))
	for _, place := range all {
		if slices.Contains(vertexOpenAIPublisherLocations, interactionsRegion(place)) {
			places = append(places, place)
		}
	}
	if len(places) == 0 {
		places = all[:1]
	}
	ordered := make([]schemas.Key, 0, len(places))
	for _, place := range places {
		if interactionsRegion(place) == "global" {
			ordered = append(ordered, place)
		}
	}
	for _, place := range places {
		if interactionsRegion(place) != "global" {
			ordered = append(ordered, place)
		}
	}
	return ordered
}

// openAIPublisherRetrieve fetches a stored response. Vertex's front end binds no query parameters
// on this route and answers 400 to any, so include and its siblings are not forwarded.
func (provider *VertexProvider) openAIPublisherRetrieve(ctx *schemas.BifrostContext, key schemas.Key, req *schemas.BifrostResponsesRetrieveRequest) (*schemas.BifrostResponsesResponse, *schemas.BifrostError) {
	response, _, bifrostErr := providerUtils.LookupAcrossKeys(ctx, openAIPublisherPlaces(ctx, key), func(place schemas.Key) (*schemas.BifrostResponsesResponse, *schemas.BifrostError) {
		url, err := openAIPublisherResponseURL(ctx, place, req.ResponseID)
		if err != nil {
			return nil, err
		}
		headers, err := provider.openAIEndpointAuth(place)
		if err != nil {
			return nil, err
		}
		return openai.HandleOpenAIResponsesRetrieveRequest(ctx, provider.client, url, headers, provider.networkConfig.ExtraHeaders,
			providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest),
			providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse),
			provider.GetProviderKey(), provider.openAIEndpointError(place), provider.logger)
	})
	return response, bifrostErr
}

// openAIPublisherDelete deletes a stored response, searching the same places as openAIPublisherRetrieve.
func (provider *VertexProvider) openAIPublisherDelete(ctx *schemas.BifrostContext, key schemas.Key, req *schemas.BifrostResponsesDeleteRequest) (*schemas.BifrostResponsesDeleteResponse, *schemas.BifrostError) {
	response, _, bifrostErr := providerUtils.LookupAcrossKeys(ctx, openAIPublisherPlaces(ctx, key), func(place schemas.Key) (*schemas.BifrostResponsesDeleteResponse, *schemas.BifrostError) {
		url, err := openAIPublisherResponseURL(ctx, place, req.ResponseID)
		if err != nil {
			return nil, err
		}
		headers, err := provider.openAIEndpointAuth(place)
		if err != nil {
			return nil, err
		}
		return openai.HandleOpenAIResponsesDeleteRequest(ctx, provider.client, url, headers, provider.networkConfig.ExtraHeaders,
			providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest),
			providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse),
			provider.GetProviderKey(), provider.openAIEndpointError(place), provider.logger)
	})
	return response, bifrostErr
}
