package alchemy

import (
	"net/http"
	"strings"
	"time"

	"github.com/bytedance/sonic"
	"github.com/maximhq/bifrost/core/providers/openai"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	schemas "github.com/maximhq/bifrost/core/schemas"
	"github.com/valyala/fasthttp"
)

// alchemyModelLimits holds the fields Alchemy's model objects carry beyond the OpenAI shape:
// max_context (context window) and max_output (output token limit). The OpenAI model type
// reads neither, so they are parsed here and copied onto the converted Bifrost models.
type alchemyModelLimits struct {
	ID         string `json:"id"`
	MaxContext *int   `json:"max_context,omitempty"`
	MaxOutput  *int   `json:"max_output,omitempty"`
}

// apply fills the context length and output limit Alchemy reported, keeping any value
// the OpenAI conversion already set.
func (limits alchemyModelLimits) apply(model *schemas.Model) {
	if model.ContextLength == nil {
		model.ContextLength = limits.MaxContext
	}
	if model.MaxOutputTokens == nil {
		model.MaxOutputTokens = limits.MaxOutput
	}
}

// getModels sends an authenticated GET to an Alchemy models endpoint and returns the decoded
// body, the request latency and the provider response headers.
func (provider *AlchemyProvider) getModels(ctx *schemas.BifrostContext, key schemas.Key, url string) ([]byte, time.Duration, map[string]string, *schemas.BifrostError) {
	req := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseRequest(req)
	defer fasthttp.ReleaseResponse(resp)

	providerUtils.SetExtraHeaders(ctx, req, provider.networkConfig.ExtraHeaders, nil)
	req.SetRequestURI(url)
	req.Header.SetMethod(http.MethodGet)
	req.Header.SetContentType("application/json")
	for name, value := range openai.BearerAuthHeader(key) {
		req.Header.Set(name, value)
	}

	latency, bifrostErr, wait := providerUtils.MakeRequestWithContext(ctx, provider.client, req, resp)
	defer wait()
	if bifrostErr != nil {
		return nil, latency, nil, bifrostErr
	}

	headers := providerUtils.ExtractProviderResponseHeaders(resp)
	ctx.SetValue(schemas.BifrostContextKeyProviderResponseHeaders, headers)

	if resp.StatusCode() != fasthttp.StatusOK {
		return nil, latency, headers, providerUtils.SetErrorLatency(openai.ParseOpenAIError(resp), latency)
	}

	decoded, err := providerUtils.CheckAndDecodeBody(resp)
	if err != nil {
		return nil, latency, headers, providerUtils.SetErrorLatency(providerUtils.NewBifrostOperationError(schemas.ErrProviderResponseDecode, err), latency)
	}
	// Copy before resp goes back to the pool: the decoded body may alias resp.Body().
	return append([]byte(nil), decoded...), latency, headers, nil
}

// listModelsByKey lists one key's models from GET /v1/models and adds Alchemy's
// max_context and max_output to each listed model.
func (provider *AlchemyProvider) listModelsByKey(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostListModelsRequest) (*schemas.BifrostListModelsResponse, *schemas.BifrostError) {
	body, latency, headers, bifrostErr := provider.getModels(ctx, key, provider.networkConfig.BaseURL+providerUtils.GetPathFromContext(ctx, "/v1/models"))
	if bifrostErr != nil {
		return nil, bifrostErr
	}

	sendBackRawRequest := providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest)
	sendBackRawResponse := providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse)

	openaiResponse := &openai.OpenAIListModelsResponse{}
	rawRequest, rawResponse, bifrostErr := providerUtils.HandleProviderResponse(body, openaiResponse, nil, sendBackRawRequest, sendBackRawResponse)
	if bifrostErr != nil {
		return nil, providerUtils.SetErrorLatency(bifrostErr, latency)
	}
	response := openaiResponse.ToBifrostListModelsResponse(provider.GetProviderKey(), key.Models, key.BlacklistedModels, key.Aliases, request.Unfiltered)
	if err := applyListedModelLimits(body, provider.GetProviderKey(), response.Data); err != nil {
		return nil, providerUtils.SetErrorLatency(providerUtils.NewBifrostOperationError(schemas.ErrProviderResponseUnmarshal, err), latency)
	}

	response.ExtraFields.Latency = latency.Milliseconds()
	response.ExtraFields.ProviderResponseHeaders = headers
	if sendBackRawRequest {
		response.ExtraFields.RawRequest = rawRequest
	}
	if sendBackRawResponse {
		response.ExtraFields.RawResponse = rawResponse
	}
	return response, nil
}

// applyListedModelLimits copies max_context and max_output from a /v1/models body onto the
// converted models. An aliased entry is named after the alias, and its Alias holds the
// upstream model ID the limits are listed under.
func applyListedModelLimits(body []byte, providerKey schemas.ModelProvider, models []schemas.Model) error {
	var listed struct {
		Data []alchemyModelLimits `json:"data"`
	}
	if err := sonic.Unmarshal(body, &listed); err != nil {
		return err
	}
	limitsByID := make(map[string]alchemyModelLimits, len(listed.Data))
	for _, limits := range listed.Data {
		limitsByID[strings.ToLower(limits.ID)] = limits
	}
	prefix := string(providerKey) + "/"
	for i := range models {
		upstreamID := strings.TrimPrefix(models[i].ID, prefix)
		if models[i].Alias != nil {
			upstreamID = *models[i].Alias
		}
		if limits, ok := limitsByID[strings.ToLower(upstreamID)]; ok {
			limits.apply(&models[i])
		}
	}
	return nil
}

// retrieveModel reads one model from GET /v1/models/{model} and adds Alchemy's
// max_context and max_output.
func (provider *AlchemyProvider) retrieveModel(ctx *schemas.BifrostContext, key schemas.Key, url string) (*schemas.BifrostModelRetrieveResponse, *schemas.BifrostError) {
	body, latency, headers, bifrostErr := provider.getModels(ctx, key, url)
	if bifrostErr != nil {
		return nil, bifrostErr
	}

	sendBackRawRequest := providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest)
	sendBackRawResponse := providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse)

	openaiModel := &openai.OpenAIModel{}
	rawRequest, rawResponse, bifrostErr := providerUtils.HandleProviderResponse(body, openaiModel, nil, sendBackRawRequest, sendBackRawResponse)
	if bifrostErr != nil {
		return nil, providerUtils.SetErrorLatency(bifrostErr, latency)
	}
	var limits alchemyModelLimits
	if err := sonic.Unmarshal(body, &limits); err != nil {
		return nil, providerUtils.SetErrorLatency(providerUtils.NewBifrostOperationError(schemas.ErrProviderResponseUnmarshal, err), latency)
	}

	response := openaiModel.ToBifrostModelRetrieveResponse(provider.GetProviderKey())
	limits.apply(&response.Model)

	response.ExtraFields.Latency = latency.Milliseconds()
	response.ExtraFields.ProviderResponseHeaders = headers
	if sendBackRawRequest {
		response.ExtraFields.RawRequest = rawRequest
	}
	if sendBackRawResponse {
		response.ExtraFields.RawResponse = rawResponse
	}
	return response, nil
}
