package vertex

import (
	"net/http"
	"strings"

	"github.com/maximhq/bifrost/core/providers/gemini"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/valyala/fasthttp"
)

// vertexDecisionsAPIVersion is the API version Vertex AI serves Decisions on.
const vertexDecisionsAPIVersion = "v1beta1"

// Decision answers a decision request on Vertex AI's
// POST /v1beta1/projects/{project}/locations/{location}/decisions, which serves
// Gemini Decision models. Its body, answers and errors are the Gemini API's
// Decisions body, answers and errors, so the Gemini converters build and read
// them. The datasheet's supports_decisions row decides which models are served
// there, and with no row the model's name does (schemas.IsGeminiDecisionModel).
// Any other model, a chat model such as gemini-3-flash, is reported as
// unsupported, so the compat plugin keeps emulating it on the model's Responses
// API. The key's region is the location as it is: Vertex serves Decisions in
// the global, us and eu locations and answers any other one itself. Vertex
// takes only OAuth credentials here, so a key's API key is never sent.
func (provider *VertexProvider) Decision(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostDecisionRequest) (*schemas.BifrostDecisionResponse, *schemas.BifrostError) {
	capModel := schemas.ResolveCanonicalModel(ctx, request.Model)
	if !schemas.ResolveModelCaps(request.Provider, capModel).SupportsDecisions(schemas.IsGeminiDecisionModel(capModel)) {
		return nil, providerUtils.NewUnsupportedOperationError(schemas.DecisionRequest, provider.GetProviderKey())
	}

	projectID := strings.TrimSpace(resolveVertexProjectID(ctx, key))
	if projectID == "" {
		return nil, providerUtils.NewConfigurationError("project ID is not set")
	}
	region := resolveVertexRegion(ctx, key)
	if region == "" {
		return nil, providerUtils.NewConfigurationError("region is not set in key config")
	}

	sendBackRawRequest := providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest)
	sendBackRawResponse := providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse)

	jsonData, bifrostErr := providerUtils.CheckContextAndGetRequestBody(
		ctx,
		request,
		func() (*gemini.GeminiDecisionRequest, error) {
			return toVertexDecisionRequest(request)
		})
	if bifrostErr != nil {
		return nil, bifrostErr
	}

	tokenSource, err := provider.getAuthTokenSource(key)
	if err != nil {
		return nil, providerUtils.NewBifrostOperationError("error creating auth token source", err)
	}
	token, err := tokenSource.Token()
	if err != nil {
		return nil, providerUtils.NewBifrostOperationError("error getting token", err)
	}

	req := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseRequest(req)
	defer fasthttp.ReleaseResponse(resp)

	req.SetRequestURI(getVertexProjectLocationURL(region, vertexDecisionsAPIVersion, projectID) + "/decisions")
	req.Header.SetMethod(http.MethodPost)
	req.Header.SetContentType("application/json")
	providerUtils.SetExtraHeaders(ctx, req, provider.networkConfig.ExtraHeaders, nil)
	req.Header.Set("Authorization", "Bearer "+token.AccessToken)
	// Large-payload passthrough never covers decisions (no route streams a body in
	// the Decisions shape), so there is no staged body to apply here.
	req.SetBody(jsonData)

	latency, bifrostErr, wait := providerUtils.MakeRequestWithContext(ctx, provider.client, req, resp)
	defer wait()
	if bifrostErr != nil {
		return nil, providerUtils.EnrichError(ctx, bifrostErr, jsonData, nil, sendBackRawRequest, sendBackRawResponse, latency)
	}

	// Captured before the status check so error responses forward them too.
	providerResponseHeaders := providerUtils.ExtractProviderResponseHeaders(resp)
	ctx.SetValue(schemas.BifrostContextKeyProviderResponseHeaders, providerResponseHeaders)

	if resp.StatusCode() != fasthttp.StatusOK {
		if resp.StatusCode() == fasthttp.StatusUnauthorized || resp.StatusCode() == fasthttp.StatusForbidden {
			provider.removeVertexClient(key)
		}
		return nil, providerUtils.EnrichError(ctx, parseVertexDecisionError(resp), jsonData, nil, sendBackRawRequest, sendBackRawResponse, latency)
	}

	respBody, err := providerUtils.CheckAndDecodeBody(resp)
	if err != nil {
		rawErrBody := append([]byte(nil), resp.Body()...)
		return nil, providerUtils.EnrichError(ctx, providerUtils.NewBifrostOperationError(schemas.ErrProviderResponseDecode, err), jsonData, rawErrBody, sendBackRawRequest, sendBackRawResponse, latency)
	}

	var decisionResp gemini.GeminiDecisionResponse
	rawRequest, rawResponse, bifrostErr := providerUtils.HandleProviderResponseCtx(ctx, respBody, &decisionResp, jsonData, sendBackRawRequest, sendBackRawResponse)
	if bifrostErr != nil {
		return nil, providerUtils.EnrichError(ctx, bifrostErr, jsonData, respBody, sendBackRawRequest, sendBackRawResponse, latency)
	}

	bifrostResp, bifrostErr := gemini.ToBifrostDecisionResponse(&decisionResp, request)
	if bifrostErr != nil {
		return nil, providerUtils.EnrichError(ctx, bifrostErr, jsonData, respBody, sendBackRawRequest, sendBackRawResponse, latency)
	}

	bifrostResp.ExtraFields.Latency = latency.Milliseconds()
	bifrostResp.ExtraFields.ProviderResponseHeaders = providerResponseHeaders
	if sendBackRawRequest {
		bifrostResp.ExtraFields.RawRequest = rawRequest
	}
	if sendBackRawResponse {
		bifrostResp.ExtraFields.RawResponse = rawResponse
	}
	return bifrostResp, nil
}

// toVertexDecisionRequest builds the Gemini API's Decisions body, which Vertex
// takes as it is, naming the model by its bare ID: Vertex refuses the models/
// prefix that the Gemini API and schemas.IsGeminiDecisionModel accept.
func toVertexDecisionRequest(request *schemas.BifrostDecisionRequest) (*gemini.GeminiDecisionRequest, error) {
	native, err := gemini.ToGeminiDecisionRequest(request)
	if err != nil {
		return nil, err
	}
	if model := native.Model; len(model) >= len("models/") && strings.EqualFold(model[:len("models/")], "models/") {
		native.Model = model[len("models/"):]
	}
	return native, nil
}

// parseVertexDecisionError parses a Decisions error: the Decisions body with
// its string code ("invalid_request", "not_found", "permission_denied"), or,
// for an error Google answers before the request reaches Decisions (a refused
// credential, an unsupported location's host), Vertex's usual error body. Both
// carry the response's retry hint and the provider's request IDs.
func parseVertexDecisionError(resp *fasthttp.Response) *schemas.BifrostError {
	if bifrostErr, ok := gemini.ParseDecisionErrorBody(resp); ok {
		return bifrostErr
	}
	return parseVertexError(resp)
}
