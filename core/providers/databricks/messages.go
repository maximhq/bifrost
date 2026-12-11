// Claude on Databricks is served through Databricks' Anthropic Messages API instead of chat
// completions. Both surfaces expose it: /ai-gateway/anthropic/v1/messages for Unity AI Gateway
// model services and /serving-endpoints/anthropic/v1/messages for Model Serving endpoints. The
// chat surface converts Claude requests itself and loses what the OpenAI shape cannot carry
// (document blocks, cache_control, context_management, Anthropic tools, cache token usage), so
// Claude requests are converted by the same Anthropic converter the Claude API and the other
// Claude hosts use, gated by the Databricks row in anthropic.ProviderFeatures.
//
// A model can look like Claude and still not be served this way (a custom model service routed
// to another provider). Databricks answers those with "Anthropic API passthrough is not
// supported for model X"; the request is then served through chat completions and the decision
// is remembered per workspace and model, as Responses does for its version of that error.
package databricks

import (
	"context"

	"github.com/maximhq/bifrost/core/providers/anthropic"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	schemas "github.com/maximhq/bifrost/core/schemas"
)

const (
	aiGatewayMessagesPath    = "/ai-gateway/anthropic/v1/messages"
	modelServingMessagesPath = "/serving-endpoints/anthropic/v1/messages"
	anthropicAPIVersion      = "2023-06-01"

	// messagesPassthroughUnsupportedMarker is the fragment of the 400 body Databricks returns
	// when the model behind a name does not serve the Anthropic Messages API.
	messagesPassthroughUnsupportedMarker = "anthropic api passthrough is not supported"
)

// useMessagesAPI reports whether a request goes to the Anthropic Messages API: the model is
// Claude, Databricks has not declined the route for it, and nothing pins the request to the chat
// surface (a raw body in the caller's own format, or a caller-supplied path override).
func (provider *DatabricksProvider) useMessagesAPI(ctx *schemas.BifrostContext, key schemas.Key, model string) bool {
	// Without an alias the family is the name check alone; skipping ResolveFamily keeps
	// non-Claude requests free of its candidate-slice allocation.
	isClaude := schemas.IsAnthropicModel(model)
	if schemas.GetResolvedAlias(ctx) != nil {
		isClaude = schemas.IsAnthropicModelFamily(ctx, model)
	}
	if !isClaude || providerUtils.IsLargePayloadPassthroughEnabled(ctx) {
		return false
	}
	if useRaw, _ := ctx.Value(schemas.BifrostContextKeyUseRawRequestBody).(bool); useRaw {
		return false
	}
	if _, pinned := ctx.Value(schemas.BifrostContextKeyURLPath).(string); pinned {
		return false
	}
	_, declined := provider.messagesUnsupported.Load(provider.routeCacheKey(key, model))
	return !declined
}

// messagesDeclined reports whether Databricks refused the Messages API for this model, and
// remembers the refusal so later requests skip the failing round trip.
func (provider *DatabricksProvider) messagesDeclined(key schemas.Key, model string, bErr *schemas.BifrostError) bool {
	if !isPassthroughUnsupported(bErr, messagesPassthroughUnsupportedMarker) {
		return false
	}
	cacheKey := provider.routeCacheKey(key, model)
	if _, loaded := provider.messagesUnsupported.LoadOrStore(cacheKey, struct{}{}); !loaded {
		provider.logger.Info("[databricks] Anthropic Messages API declined for %s; using chat completions from now on", cacheKey)
	}
	return true
}

// prepareMessagesRequest resolves the Messages URL for the request's surface and the headers
// every call needs: credentials, the API version, and gateway request tags.
func (provider *DatabricksProvider) prepareMessagesRequest(ctx *schemas.BifrostContext, key schemas.Key, model string) (string, map[string]string, *schemas.BifrostError) {
	host, bErr := provider.resolveWorkspaceHost(key)
	if bErr != nil {
		return "", nil, bErr
	}
	path := modelServingMessagesPath
	if resolveAPIFormat(ctx, key, model) == schemas.DatabricksAPIFormatAIGateway {
		path = aiGatewayMessagesPath
	}
	headers, bErr := provider.authHeader(ctx, key)
	if bErr != nil {
		return "", nil, bErr
	}
	headers["anthropic-version"] = anthropicAPIVersion
	if tags := provider.gatewayTagsHeader(ctx, key); tags != "" {
		headers[gatewayRequestTagsHeader] = tags
	}
	return "https://" + host + path, headers, nil
}

// messagesBuildConfig is the Anthropic request-build config for a Databricks call. The body
// carries the wire model name (system.ai.* on the AI Gateway) while capability gating reads the
// caller's model.
func (provider *DatabricksProvider) messagesBuildConfig(ctx *schemas.BifrostContext, key schemas.Key, model string, streaming, responses bool) anthropic.AnthropicRequestBuildConfig {
	return anthropic.AnthropicRequestBuildConfig{
		Provider:                  schemas.Databricks,
		Model:                     wireModel(ctx, key, model),
		IsStreaming:               streaming,
		ValidateTools:             responses,
		BetaHeaderOverrides:       provider.networkConfig.BetaHeaderOverrides,
		ShouldSendBackRawRequest:  provider.sendBackRawRequest,
		ShouldSendBackRawResponse: provider.sendBackRawResponse,
	}
}

// messagesChatCompletion serves a chat request through the Messages API.
func (provider *DatabricksProvider) messagesChatCompletion(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostChatRequest) (*schemas.BifrostChatResponse, *schemas.BifrostError) {
	url, headers, bErr := provider.prepareMessagesRequest(ctx, key, request.Model)
	if bErr != nil {
		return nil, bErr
	}
	response, bErr := anthropic.HandleAnthropicChatCompletionRequest(
		ctx,
		provider.client,
		url,
		request,
		provider.messagesBuildConfig(ctx, key, request.Model, false, false),
		headers,
		provider.networkConfig.ExtraHeaders,
		nil,
		provider.logger,
	)
	surfacePlainTextError(bErr)
	return response, bErr
}

// messagesChatCompletionStream serves a streaming chat request through the Messages API. An
// upstream refusal returns before any chunk is produced, so the caller can still fall back.
func (provider *DatabricksProvider) messagesChatCompletionStream(ctx *schemas.BifrostContext, postHookRunner schemas.PostHookRunner, postHookSpanFinalizer func(context.Context), key schemas.Key, request *schemas.BifrostChatRequest) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	url, headers, bErr := provider.prepareMessagesRequest(ctx, key, request.Model)
	if bErr != nil {
		return nil, bErr
	}
	jsonBody, bErr := anthropic.BuildAnthropicChatRequestBody(ctx, request, provider.messagesBuildConfig(ctx, key, request.Model, true, false))
	if bErr != nil {
		return nil, bErr
	}
	stream, bErr := anthropic.HandleAnthropicChatCompletionStreaming(
		ctx,
		provider.streamingClient,
		url,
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
	surfacePlainTextError(bErr)
	return stream, bErr
}

// messagesResponses serves a Responses request through the Messages API.
func (provider *DatabricksProvider) messagesResponses(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostResponsesRequest) (*schemas.BifrostResponsesResponse, *schemas.BifrostError) {
	url, headers, bErr := provider.prepareMessagesRequest(ctx, key, request.Model)
	if bErr != nil {
		return nil, bErr
	}
	response, bErr := anthropic.HandleAnthropicResponsesRequest(
		ctx,
		provider.client,
		url,
		request,
		provider.messagesBuildConfig(ctx, key, request.Model, false, true),
		headers,
		provider.networkConfig.ExtraHeaders,
		nil,
		provider.logger,
	)
	surfacePlainTextError(bErr)
	return response, bErr
}

// messagesResponsesStream serves a streaming Responses request through the Messages API.
func (provider *DatabricksProvider) messagesResponsesStream(ctx *schemas.BifrostContext, postHookRunner schemas.PostHookRunner, postHookSpanFinalizer func(context.Context), key schemas.Key, request *schemas.BifrostResponsesRequest) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	url, headers, bErr := provider.prepareMessagesRequest(ctx, key, request.Model)
	if bErr != nil {
		return nil, bErr
	}
	jsonBody, bErr := anthropic.BuildAnthropicResponsesRequestBody(ctx, request, provider.messagesBuildConfig(ctx, key, request.Model, true, true))
	if bErr != nil {
		return nil, bErr
	}
	stream, bErr := anthropic.HandleAnthropicResponsesStream(
		ctx,
		provider.streamingClient,
		url,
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
	surfacePlainTextError(bErr)
	return stream, bErr
}
