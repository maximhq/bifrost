package vertex

import (
	"context"
	"io"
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
		return "", providerUtils.NewConfigurationError("project ID and location are required for a Vertex endpoint")
	}
	if !vertexRegionRe.MatchString(region) {
		return "", providerUtils.NewConfigurationError("invalid Vertex endpoint location")
	}
	project, err := providerUtils.EscapeResourceID(project, "project_id")
	if err != nil {
		return "", err
	}
	if endpoint.Format == schemas.VertexEndpointOpenAIResponses {
		return getVertexProjectLocationURL(region, "v1", project) + "/publishers/" + endpoint.Publisher + "/v1/responses", nil
	}
	if region == "global" || isVertexMultiRegionEndpoint(region) {
		return "", providerUtils.NewConfigurationError("a Vertex deployment requires a regional location such as us-west1")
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

func publisherResponsesURL(ctx *schemas.BifrostContext, key schemas.Key, endpoint *schemas.VertexEndpoint, model string) (string, *schemas.BifrostError) {
	if endpoint == nil {
		return openAIPublisherURL(ctx, key, "/responses")
	}
	if ctx.Value(schemas.BifrostContextKeyIntegrationType) == "anthropic" {
		return "", publisherResponsesOnly()
	}
	if strings.TrimSpace(model) == "" {
		return "", providerUtils.NewBifrostBadRequestError("model_id must end in a nonempty Vertex publisher model")
	}
	return openAIEndpointURL(ctx, key, endpoint, false)
}

func publisherResponsesRequest(request *schemas.BifrostResponsesRequest) *schemas.BifrostResponsesRequest {
	model := schemas.VertexPublisherModel(request.Model)
	if model == request.Model {
		return request
	}
	wire := *request
	wire.Model = model
	return &wire
}

// PreparePublisherChat selects Responses for one publisher Chat attempt and returns a function to restore its routing and payload settings.
func PreparePublisherChat(ctx *schemas.BifrostContext, request *schemas.BifrostChatRequest) (*schemas.BifrostChatRequest, func(), *schemas.BifrostError) {
	var original *schemas.ChatParameters
	if request.Params != nil {
		original = request.Params.BeforeCompat
	}
	for _, p := range []*schemas.ChatParameters{original, request.Params} {
		if p == nil {
			continue
		}
		if p.N != nil && *p.N != 1 {
			return nil, nil, providerUtils.NewBifrostBadRequestError("n must be 1 for Vertex publisher Chat Completions")
		}
		if unsupported := schemas.ChatParamsWithoutResponsesEquivalent(p); len(unsupported) > 0 {
			return nil, nil, providerUtils.NewBifrostBadRequestError("Vertex publisher Chat Completions does not support " + strings.Join(unsupported, ", "))
		}
	}
	large := ctx.Value(schemas.BifrostContextKeyLargePayloadMode) == true
	if large && len(request.Input) == 0 {
		return nil, nil, providerUtils.NewBifrostBadRequestError("Vertex publisher Chat Completions requires parsed messages for conversion to Responses")
	}
	if original != nil && (original.LogProbs != nil && request.Params.LogProbs == nil || original.TopLogProbs != nil && request.Params.TopLogProbs == nil) {
		turn, params := *request, *request.Params
		if params.LogProbs == nil {
			params.LogProbs = original.LogProbs
		}
		if params.TopLogProbs == nil {
			params.TopLogProbs = original.TopLogProbs
		}
		turn.Params = &params
		request = &turn
	}
	prior := ctx.Value(schemas.BifrostContextKeyChangeRequestType)
	ctx.SetValue(schemas.BifrostContextKeyChangeRequestType, schemas.ResponsesRequest)
	threshold, _ := ctx.Value(schemas.BifrostContextKeyLargeResponseThreshold).(int64)
	if large {
		ctx.SetValue(schemas.BifrostContextKeyLargePayloadMode, false)
	}
	if threshold > 0 {
		ctx.SetValue(schemas.BifrostContextKeyLargeResponseThreshold, int64(0))
	}
	return request, func() {
		ctx.SetValue(schemas.BifrostContextKeyChangeRequestType, prior)
		if large {
			ctx.SetValue(schemas.BifrostContextKeyLargePayloadMode, true)
		}
		if threshold > 0 {
			ctx.SetValue(schemas.BifrostContextKeyLargeResponseThreshold, threshold)
		}
	}, nil
}

// PublisherChatResponse projects a single Vertex publisher generation onto Chat Completions.
func PublisherChatResponse(response *schemas.BifrostResponsesResponse) (*schemas.BifrostChatResponse, *schemas.BifrostError) {
	if failure := openai.ResponsesFailure(response); failure != nil {
		return nil, failure
	}
	incomplete := response.Status != nil && *response.Status == schemas.ResponsesResponseStatusIncomplete
	projected := *response
	var refusal string
	projected.Output, refusal = publisherChatOutput(response.Output, incomplete)
	chat := projected.ToBifrostChatResponse()
	chat.ExtraFields.ConvertedRequestType = schemas.ResponsesRequest
	if len(chat.Choices) == 0 {
		return chat, nil
	}
	choice := &chat.Choices[0]
	if incomplete && choice.FinishReason == nil {
		choice.FinishReason = new(string(schemas.BifrostFinishReasonLength))
	}
	msg := choice.Message
	if refusal != "" {
		if msg.ChatAssistantMessage == nil {
			msg.ChatAssistantMessage = &schemas.ChatAssistantMessage{}
		}
		msg.Refusal = new(refusal)
	}
	if content := msg.Content; content != nil && len(content.ContentBlocks) > 0 &&
		!slices.ContainsFunc(content.ContentBlocks, func(b schemas.ChatContentBlock) bool { return b.Type != schemas.ChatContentBlockTypeText }) {
		msg.Content = &schemas.ChatMessageContent{ContentStr: new(schemas.ExtractChatContentText(content))}
	}
	return chat, nil
}

func publisherChatOutput(output []schemas.ResponsesMessage, incomplete bool) ([]schemas.ResponsesMessage, string) {
	if len(output) == 1 && output[0].Type != nil && *output[0].Type == schemas.ResponsesMessageTypeMessage {
		content := output[0].Content
		if content != nil && (content.ContentStr != nil || len(content.ContentBlocks) == 1 && content.ContentBlocks[0].Type == schemas.ResponsesOutputMessageContentTypeText) {
			return output, ""
		}
	}
	items := make([]schemas.ResponsesMessage, 0, len(output))
	var blocks []schemas.ResponsesMessageContentBlock
	var refusal strings.Builder
	hasCalls := false
	for i := range output {
		item := &output[i]
		typ := schemas.ResponsesMessageTypeMessage
		if item.Type != nil {
			typ = *item.Type
		}
		switch typ {
		case schemas.ResponsesMessageTypeReasoning:
			items = append(items, *item)
		case schemas.ResponsesMessageTypeFunctionCall, schemas.ResponsesMessageTypeCustomToolCall:
			hasCalls = true
		case schemas.ResponsesMessageTypeMessage, schemas.ResponsesMessageTypeRefusal:
			if item.Content == nil {
				continue
			}
			if text := item.Content.ContentStr; text != nil {
				if typ == schemas.ResponsesMessageTypeRefusal {
					refusal.WriteString(*text)
				} else {
					blocks = append(blocks, schemas.ResponsesMessageContentBlock{Type: schemas.ResponsesOutputMessageContentTypeText, Text: text})
				}
			}
			for _, part := range item.Content.ContentBlocks {
				if part.Type == schemas.ResponsesOutputMessageContentTypeRefusal && part.ResponsesOutputMessageContentRefusal != nil {
					refusal.WriteString(part.Refusal)
				} else {
					blocks = append(blocks, part)
				}
			}
		}
	}
	if len(blocks) > 0 || refusal.Len() > 0 || incomplete && !hasCalls {
		msg := schemas.ResponsesMessage{Type: new(schemas.ResponsesMessageTypeMessage), Role: new(schemas.ResponsesInputMessageRoleAssistant)}
		if len(blocks) > 0 {
			msg.Content = &schemas.ResponsesMessageContent{ContentBlocks: blocks}
		} else if refusal.Len() == 0 {
			msg.Content = &schemas.ResponsesMessageContent{ContentStr: new("")}
		}
		items = append(items, msg)
	}
	for i := range output {
		if typ := output[i].Type; typ != nil && (*typ == schemas.ResponsesMessageTypeFunctionCall || *typ == schemas.ResponsesMessageTypeCustomToolCall) {
			items = append(items, output[i])
		}
	}
	return items, refusal.String()
}

func preparePublisherBody(ctx *schemas.BifrostContext, model string) (func(), *schemas.BifrostError) {
	if reader, _ := ctx.Value(schemas.BifrostContextKeyLargePayloadReader).(io.Reader); reader != nil && ctx.Value(schemas.BifrostContextKeyLargePayloadMode) == true {
		wire, delta, err := providerUtils.ReplaceLargePayloadJSONModel(reader, model)
		if err != nil {
			return nil, providerUtils.NewBifrostBadRequestError("cannot rewrite Vertex publisher model: " + err.Error())
		}
		size := ctx.Value(schemas.BifrostContextKeyLargePayloadContentLength)
		if n, ok := size.(int); ok && n >= 0 {
			ctx.SetValue(schemas.BifrostContextKeyLargePayloadContentLength, n+delta)
		}
		metadata := ctx.GetAndSetValue(schemas.BifrostContextKeyLargePayloadMetadata, nil)
		ctx.SetValue(schemas.BifrostContextKeyLargePayloadReader, wire)
		return func() {
			ctx.SetValue(schemas.BifrostContextKeyLargePayloadReader, reader)
			ctx.SetValue(schemas.BifrostContextKeyLargePayloadContentLength, size)
			ctx.SetValue(schemas.BifrostContextKeyLargePayloadMetadata, metadata)
		}, nil
	}
	if ctx.Value(schemas.BifrostContextKeyUseRawRequestBody) == true {
		ctx.SetValue(schemas.BifrostContextKeyUseRawRequestBody, false)
		return func() { ctx.SetValue(schemas.BifrostContextKeyUseRawRequestBody, true) }, nil
	}
	return nil, nil
}

func (provider *VertexProvider) openAIPublisherResponses(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostResponsesRequest, endpoint *schemas.VertexEndpoint) (*schemas.BifrostResponsesResponse, *schemas.BifrostError) {
	url, err := publisherResponsesURL(ctx, key, endpoint, request.Model)
	if err != nil {
		return nil, err
	}
	headers, err := provider.openAIEndpointAuth(key)
	if err != nil {
		return nil, err
	}
	if endpoint != nil {
		restore, err := preparePublisherBody(ctx, request.Model)
		if err != nil {
			return nil, err
		}
		if restore != nil {
			defer restore()
		}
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
	url, err := publisherResponsesURL(ctx, key, endpoint, request.Model)
	if err != nil {
		return nil, err
	}
	headers, err := provider.openAIEndpointAuth(key)
	if err != nil {
		return nil, err
	}
	if endpoint != nil {
		restore, err := preparePublisherBody(ctx, request.Model)
		if err != nil {
			return nil, err
		}
		if restore != nil {
			defer restore()
		}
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
