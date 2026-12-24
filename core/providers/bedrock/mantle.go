package bedrock

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"maps"
	"net/http"
	"strings"

	openai "github.com/maximhq/bifrost/core/providers/openai"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	schemas "github.com/maximhq/bifrost/core/schemas"
)

const (
	// MantleOpenAIProjectHeader selects a Bedrock Mantle project on the OpenAI-compatible surface
	// (chat/completions, responses, /models). AWS routes to the account's default project when absent.
	MantleOpenAIProjectHeader = "OpenAI-Project"
	// MantleAnthropicProjectHeader selects a Bedrock Mantle project on the native-Anthropic surface
	// (/anthropic/v1/messages).
	MantleAnthropicProjectHeader = "anthropic-workspace-id"
)

// WithMantleProject returns headers with the given Mantle project header set when projectID is
// non-empty, letting AWS fall back to the account's default project when it is empty. It never
// mutates base (which may be the shared networkConfig.ExtraHeaders map). The project header is a
// plain (non x-amz-*) header, so it does not need to be part of the SigV4 SignedHeaders.
func WithMantleProject(base map[string]schemas.SecretVar, headerName, projectID string) map[string]schemas.SecretVar {
	if projectID == "" {
		return base
	}
	out := maps.Clone(base)
	if out == nil {
		out = make(map[string]schemas.SecretVar, 1)
	}
	out[headerName] = *schemas.NewSecretVar(projectID)
	return out
}

// isMantleModel reports whether a model should be routed via the Bedrock Mantle
// OpenAI-compatible endpoint. OpenAI-family (gpt-*), Gemma 4, and Grok models are
// mantle-only (they have no Converse equivalent). Gemma 3 is intentionally excluded: it
// only supports Chat (not Responses) on mantle, and the Converse path serves both APIs,
// so forcing it to mantle would break Responses.
//
// Deprecated: in-provider Bedrock Mantle routing is retained for backwards compatibility.
// New configurations should use the "bedrock_mantle" provider, which owns the Bedrock Mantle
// surface (Claude native-Anthropic, OpenAI-compatible, and Gemma).
func isMantleModel(ctx *schemas.BifrostContext, model string) bool {
	return schemas.IsOpenAIModelFamily(ctx, model) || strings.Contains(model, "gemma-4") || schemas.IsGrokModel(model)
}

// mantleOpenAIURL builds the Bedrock Mantle OpenAI-compatible endpoint URL for the given
// region, model, and API path (e.g. "chat/completions", "responses"). Pass the canonical
// (capability-resolved) model for correct path gating; the request body still carries the
// wire request.Model. The base path comes from the datasheet, falling back to family
// detection — see schemas.ResolveBedrockMantleBasePath.
func mantleOpenAIURL(endpoints *schemas.BedrockEndpoints, region, model, path string) string {
	base := schemas.ResolveBedrockMantleBasePath(model)
	return fmt.Sprintf("https://%s/%s/%s", resolveBedrockHost(endpoints, bedrockServiceMantle, region), base, path)
}

// SignMantleV4Headers computes SigV4 auth headers for a mantle request by signing a dummy
// net/http.Request. jsonData must be the exact bytes that will be sent. accept must match
// the Accept header the actual request will send, since SigV4 signs all request headers.
// extraHeaders are the static headers the actual request will carry; any x-amz-* among them
// are added to the canonical request before signing so the signature covers them (AWS requires
// every x-amz-* header on the wire to be signed, otherwise verification fails).
func SignMantleV4Headers(
	ctx *schemas.BifrostContext,
	jsonData []byte,
	requestURL, accept string,
	key schemas.Key,
	region string,
	extraHeaders map[string]schemas.SecretVar,
) (map[string]string, *schemas.BifrostError) {
	return signOpenAIV4Headers(ctx, jsonData, requestURL, accept, key, region, extraHeaders, bedrockMantleSigningService)
}

// signOpenAIV4Headers is SignMantleV4Headers parameterised by signing service, so the
// same OpenAI-compatible surface can be signed on bedrock-runtime ("bedrock") as on
// mantle ("bedrock-mantle"). The two endpoints require different credential scopes.
// The Bedrock InvokeModel path (bedrock.go, InvokeModel section) signs its native
// Anthropic Messages body through it as well: the anthropic HTTP handlers send exactly
// the headers this returns, so the signature covers the bytes and Accept on the wire.
func signOpenAIV4Headers(
	ctx *schemas.BifrostContext,
	jsonData []byte,
	requestURL, accept string,
	key schemas.Key,
	region string,
	extraHeaders map[string]schemas.SecretVar,
	signingService string,
) (map[string]string, *schemas.BifrostError) {
	method := http.MethodPost
	if jsonData == nil {
		method = http.MethodGet
	}
	var body io.Reader
	if jsonData != nil {
		body = bytes.NewReader(jsonData)
	}

	req, err := http.NewRequestWithContext(ctx, method, requestURL, body)
	if err != nil {
		return nil, providerUtils.NewBifrostOperationError("failed to create signing request", err)
	}
	req.Header.Set("Accept", accept)
	for k, v := range extraHeaders {
		if strings.HasPrefix(strings.ToLower(k), "x-amz-") {
			req.Header.Set(k, v.GetValue())
		}
	}
	addRequestAmzHeaders(ctx, req)

	keyCfg := key.BedrockKeyConfig
	// Create a synthetic BedrockKeyConfig in case of bedrock_mantle: its
	// BedrockMantleKeyConfig carries the same credential fields, so map them across
	// (Region is passed separately; ARN/batch config are not used for signing).
	if key.BedrockMantleKeyConfig != nil && key.BedrockKeyConfig == nil {
		keyCfg = &schemas.BedrockKeyConfig{
			AccessKey:       key.BedrockMantleKeyConfig.AccessKey,
			SecretKey:       key.BedrockMantleKeyConfig.SecretKey,
			SessionToken:    key.BedrockMantleKeyConfig.SessionToken,
			RoleARN:         key.BedrockMantleKeyConfig.RoleARN,
			ExternalID:      key.BedrockMantleKeyConfig.ExternalID,
			RoleSessionName: key.BedrockMantleKeyConfig.RoleSessionName,
		}
	}
	if bifrostErr := signAWSRequest(ctx, req, keyCfg, region, signingService); bifrostErr != nil {
		return nil, bifrostErr
	}
	// Return the headers exactly as signed: signAWSRequest defaults an empty Accept/Content-Type
	// to "application/json" and includes them in SignedHeaders, so the caller must send those same
	// values (not the original, possibly-empty, accept) or the signature won't match.
	headers := map[string]string{
		"Authorization":        req.Header.Get("Authorization"),
		"X-Amz-Date":           req.Header.Get("X-Amz-Date"),
		"x-amz-content-sha256": req.Header.Get("x-amz-content-sha256"),
		"Accept":               req.Header.Get("Accept"),
		"Content-Type":         req.Header.Get("Content-Type"),
	}
	if token := req.Header.Get("X-Amz-Security-Token"); token != "" {
		headers["X-Amz-Security-Token"] = token
	}
	// The caller sets these last, so every x-amz-* header goes out with the value signed here
	// (SigV4 signs several values of one name joined with commas).
	for name, values := range req.Header {
		if name == "X-Amz-Date" || name == "X-Amz-Security-Token" || name == "X-Amz-Content-Sha256" || !strings.HasPrefix(name, "X-Amz-") {
			continue
		}
		headers[name] = strings.Join(values, ",")
	}
	return headers, nil
}

// bedrockSigningInputs are the x-amz-* headers the SigV4 signer computes itself; a forwarded or
// per-request value for them is never put on the request it signs.
var bedrockSigningInputs = map[string]struct{}{"x-amz-date": {}, "x-amz-security-token": {}, "x-amz-content-sha256": {}}

// addRequestAmzHeaders puts on req, the request a body signer signs, the x-amz-* headers the
// provider request will also carry from the client headers selected by forward_headers and from
// the per-request extra headers, with the precedence SetExtraHeaders applies on the wire: a
// per-request value replaces a forwarded one, and a name held with no values leaves the static
// value. The signing inputs stay the signer's own whatever the selection or the per-request
// headers hold. AWS refuses an x-amz-* header it was not asked to sign; other headers stay
// unsigned. O(F + E) in the forwarded and per-request names; with neither present it allocates
// nothing.
func addRequestAmzHeaders(ctx *schemas.BifrostContext, req *http.Request) {
	forwarded := schemas.ForwardedHeadersFromContext(ctx)
	perRequest, _ := ctx.Value(schemas.BifrostContextKeyExtraHeaders).(map[string][]string)
	if forwarded == nil && len(perRequest) == 0 {
		return
	}
	if forwarded != nil {
		for _, name := range forwarded.Names() {
			if _, signing := bedrockSigningInputs[name]; signing || !strings.HasPrefix(name, "x-amz-") || hasHeaderFold(perRequest, name) {
				continue
			}
			req.Header.Del(name)
			for _, v := range forwarded.Values(name) {
				req.Header.Add(name, v)
			}
		}
	}
	for name, values := range perRequest {
		lower := strings.ToLower(name)
		if _, signing := bedrockSigningInputs[lower]; signing || len(values) == 0 || !strings.HasPrefix(lower, "x-amz-") || hasEarlierSpelling(perRequest, name) {
			continue
		}
		req.Header.Del(name)
		for _, v := range values {
			req.Header.Add(name, v)
		}
	}
}

// hasEarlierSpelling reports whether headers holds name in a letter case that sorts first in byte
// order, so a name given in several spellings resolves the same way every time. O(len(headers)).
func hasEarlierSpelling(headers map[string][]string, name string) bool {
	for k, values := range headers {
		if len(values) > 0 && k < name && strings.EqualFold(k, name) {
			return true
		}
	}
	return false
}

// hasHeaderFold reports whether headers holds name in any letter case. O(len(headers)).
func hasHeaderFold(headers map[string][]string, name string) bool {
	for k := range headers {
		if strings.EqualFold(k, name) {
			return true
		}
	}
	return false
}

// mantleChatCompletions handles non-streaming chat completions for mantle models (gpt-*
// and Gemma 4) via the Bedrock Mantle OpenAI-compatible endpoint.
func (provider *BedrockProvider) mantleChatCompletions(
	ctx *schemas.BifrostContext,
	key schemas.Key,
	request *schemas.BifrostChatRequest,
) (*schemas.BifrostChatResponse, *schemas.BifrostError) {
	region := resolveBedrockRegion(ctx, key, request.Model)
	url := mantleOpenAIURL(bedrockEndpoints(key.BedrockKeyConfig), region, schemas.ResolveCanonicalModel(ctx, request.Model), "chat/completions")
	_, request.Model = parseBedrockRegionAndModel(request.Model)

	// SigV4 (empty key value): sign the exact body the handler builds via a signer closure.
	// Bearer (key has a value): no signer; auth flows through the Authorization header.
	var signer providerUtils.BodySigner
	if key.Value.GetValue() == "" {
		signer = func(body []byte) (map[string]string, *schemas.BifrostError) {
			return SignMantleV4Headers(ctx, body, url, "application/json", key, region, provider.networkConfig.ExtraHeaders)
		}
	}

	if provider.disableStore {
		ctx.SetValue(schemas.BifrostContextKeyDisableStore, true)
	}

	return openai.HandleOpenAIChatCompletionRequest(
		ctx,
		provider.mantleClient,
		url,
		request,
		openai.BearerAuthHeader(key),
		WithMantleProject(provider.networkConfig.ExtraHeaders, MantleOpenAIProjectHeader, resolveMantleProjectID(ctx, key)),
		providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest),
		providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse),
		provider.GetProviderKey(),
		nil,
		nil,
		signer,
		provider.logger,
	)
}

// mantleChatCompletionsStream handles streaming chat completions for mantle models (gpt-*
// and Gemma 4) via the Bedrock Mantle OpenAI-compatible endpoint.
func (provider *BedrockProvider) mantleChatCompletionsStream(
	ctx *schemas.BifrostContext,
	postHookRunner schemas.PostHookRunner,
	postHookSpanFinalizer func(context.Context),
	key schemas.Key,
	request *schemas.BifrostChatRequest,
) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	region := resolveBedrockRegion(ctx, key, request.Model)
	url := mantleOpenAIURL(bedrockEndpoints(key.BedrockKeyConfig), region, schemas.ResolveCanonicalModel(ctx, request.Model), "chat/completions")
	_, request.Model = parseBedrockRegionAndModel(request.Model)

	// SigV4 (empty key value): sign the exact body the handler builds via a signer closure.
	// Bearer (key has a value): no signer; auth flows through the Authorization header.
	var signer providerUtils.BodySigner
	if key.Value.GetValue() == "" {
		signer = func(body []byte) (map[string]string, *schemas.BifrostError) {
			return SignMantleV4Headers(ctx, body, url, "text/event-stream", key, region, provider.networkConfig.ExtraHeaders)
		}
	}

	if provider.disableStore {
		ctx.SetValue(schemas.BifrostContextKeyDisableStore, true)
	}

	return openai.HandleOpenAIChatCompletionStreaming(
		ctx, provider.mantleStreamingClient, url, request,
		openai.BearerAuthHeader(key), WithMantleProject(provider.networkConfig.ExtraHeaders, MantleOpenAIProjectHeader, resolveMantleProjectID(ctx, key)),
		provider.networkConfig.StreamIdleTimeoutInSeconds,
		providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest),
		providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse),
		provider.GetProviderKey(), postHookRunner,
		nil,
		nil,
		nil,
		nil,
		nil,
		signer,
		provider.logger,
		postHookSpanFinalizer,
	)
}

// mantleResponses handles non-streaming Responses API requests for mantle models (gpt-*
// and Gemma 4) via the Bedrock Mantle OpenAI-compatible endpoint.
func (provider *BedrockProvider) mantleResponses(
	ctx *schemas.BifrostContext,
	key schemas.Key,
	request *schemas.BifrostResponsesRequest,
) (*schemas.BifrostResponsesResponse, *schemas.BifrostError) {
	canonicalModel := schemas.ResolveCanonicalModel(ctx, request.Model)
	if !schemas.ResolveModelCaps(provider.GetProviderKey(), canonicalModel).SupportsResponsesEndpoint(true) {
		chatResponse, bifrostErr := provider.mantleChatCompletions(ctx, key, request.ToChatRequest())
		if bifrostErr != nil {
			return nil, bifrostErr
		}
		return chatResponse.ToBifrostResponsesResponse(), nil
	}

	region := resolveBedrockRegion(ctx, key, request.Model)
	url := mantleOpenAIURL(bedrockEndpoints(key.BedrockKeyConfig), region, canonicalModel, "responses")
	_, request.Model = parseBedrockRegionAndModel(request.Model)

	// SigV4 (empty key value): sign the exact body the handler builds via a signer closure.
	// Bearer (key has a value): no signer; auth flows through the Authorization header.
	var signer providerUtils.BodySigner
	if key.Value.GetValue() == "" {
		signer = func(body []byte) (map[string]string, *schemas.BifrostError) {
			return SignMantleV4Headers(ctx, body, url, "application/json", key, region, provider.networkConfig.ExtraHeaders)
		}
	}

	if provider.disableStore {
		ctx.SetValue(schemas.BifrostContextKeyDisableStore, true)
	}

	return openai.HandleOpenAIResponsesRequest(
		ctx,
		provider.mantleClient,
		url,
		request,
		openai.BearerAuthHeader(key),
		WithMantleProject(provider.networkConfig.ExtraHeaders, MantleOpenAIProjectHeader, resolveMantleProjectID(ctx, key)),
		providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest),
		providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse),
		provider.GetProviderKey(),
		nil,
		nil,
		signer,
		provider.logger,
	)
}

// mantleResponsesStream handles streaming Responses API requests for mantle models (gpt-*
// and Gemma 4) via the Bedrock Mantle OpenAI-compatible endpoint.
func (provider *BedrockProvider) mantleResponsesStream(
	ctx *schemas.BifrostContext,
	postHookRunner schemas.PostHookRunner,
	postHookSpanFinalizer func(context.Context),
	key schemas.Key,
	request *schemas.BifrostResponsesRequest,
) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	canonicalModel := schemas.ResolveCanonicalModel(ctx, request.Model)
	if !schemas.ResolveModelCaps(provider.GetProviderKey(), canonicalModel).SupportsResponsesEndpoint(true) {
		ctx.SetValue(schemas.BifrostContextKeyIsResponsesToChatCompletionFallback, true)
		return provider.mantleChatCompletionsStream(ctx, postHookRunner, postHookSpanFinalizer, key, request.ToChatRequest())
	}

	region := resolveBedrockRegion(ctx, key, request.Model)
	url := mantleOpenAIURL(bedrockEndpoints(key.BedrockKeyConfig), region, canonicalModel, "responses")
	_, request.Model = parseBedrockRegionAndModel(request.Model)

	// SigV4 (empty key value): sign the exact body the handler builds via a signer closure.
	// Bearer (key has a value): no signer; auth flows through the Authorization header.
	var signer providerUtils.BodySigner
	if key.Value.GetValue() == "" {
		signer = func(body []byte) (map[string]string, *schemas.BifrostError) {
			return SignMantleV4Headers(ctx, body, url, "text/event-stream", key, region, provider.networkConfig.ExtraHeaders)
		}
	}

	if provider.disableStore {
		ctx.SetValue(schemas.BifrostContextKeyDisableStore, true)
	}

	return openai.HandleOpenAIResponsesStreaming(
		ctx, provider.mantleStreamingClient, url, request,
		openai.BearerAuthHeader(key), WithMantleProject(provider.networkConfig.ExtraHeaders, MantleOpenAIProjectHeader, resolveMantleProjectID(ctx, key)),
		provider.networkConfig.StreamIdleTimeoutInSeconds,
		providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest),
		providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse),
		provider.GetProviderKey(), postHookRunner,
		nil,
		nil,
		nil,
		nil,
		signer,
		provider.logger,
		postHookSpanFinalizer,
	)
}
