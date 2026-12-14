package alchemy

import (
	"maps"
	"net/http"

	"github.com/bytedance/sonic"
	"github.com/maximhq/bifrost/core/providers/openai"
	"github.com/maximhq/bifrost/core/providers/typesafe"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	schemas "github.com/maximhq/bifrost/core/schemas"
	"github.com/tidwall/gjson"
	"github.com/valyala/fasthttp"
)

const (
	// alchemyDecisionPath is where Alchemy serves System One decision models.
	alchemyDecisionPath = "/v1/systemone"
	// alchemyDecisionMaxImages is Alchemy's per-request image cap on /v1/systemone.
	alchemyDecisionMaxImages = 120
	// alchemyDecisionMaxQuestions is Alchemy's per-request question cap on /v1/systemone.
	alchemyDecisionMaxQuestions = 4096
	// alchemyDecisionMaxScoreLevels is Alchemy's per-question score criteria cap.
	alchemyDecisionMaxScoreLevels = 10
)

// AlchemyDecisionRequest is the body of Alchemy's POST /v1/systemone endpoint.
// It extends Typesafe's System One request with a top-level images array (up to 120 items)
// and an explicit stream: false flag.
type AlchemyDecisionRequest struct {
	*typesafe.TypesafeDecisionRequest
	Images []any `json:"images,omitempty"` // URL/data URL strings, {type:"image_url",image_url:{url}}, or {url}
	Stream bool  `json:"stream"`           // Alchemy /v1/systemone is non-streaming (const false)
}

// ToAlchemyDecisionRequest converts a normalized decision request into Alchemy's
// System One wire body. Questions and state go through Typesafe's converter; inline
// image parts are moved in order into the top-level images array (max 120), followed
// by any images passed natively in ExtraParams. ExtraParams are read only when
// passthroughExtraParams is set, since they are not sent otherwise. Inputs Alchemy cannot represent
// (empty/null state, images by reference, box questions, streaming, non-text parts,
// or exceeding limits) are rejected with InvalidRequestErrorf before sending.
// The caller's request is not modified.
func ToAlchemyDecisionRequest(request *schemas.BifrostDecisionRequest, passthroughExtraParams bool) (*AlchemyDecisionRequest, error) {
	if request == nil {
		return nil, providerUtils.InvalidRequestErrorf("decision request is nil")
	}
	if request.Input.HasAssetParts() {
		return nil, providerUtils.InvalidRequestErrorf("decision input carries an image sent by reference, which alchemy cannot read; send it inline as an input_image with image_url")
	}
	if request.Input.IsEmpty() {
		return nil, providerUtils.InvalidRequestErrorf("decision input is required")
	}
	if len(request.Questions) > alchemyDecisionMaxQuestions {
		return nil, providerUtils.InvalidRequestErrorf("decision request carries %d questions; alchemy accepts at most %d per request", len(request.Questions), alchemyDecisionMaxQuestions)
	}
	for i, question := range request.Questions {
		switch question.Type {
		case schemas.DecisionTypeBox:
			return nil, providerUtils.InvalidRequestErrorf("question %d has type %q, which alchemy does not support; expected predicate, choice, or score", i, question.Type)
		case schemas.DecisionTypeScore:
			if len(question.Levels) == 0 || len(question.Levels) > alchemyDecisionMaxScoreLevels {
				return nil, providerUtils.InvalidRequestErrorf("score question %d has %d levels; alchemy accepts 1 to %d", i, len(question.Levels), alchemyDecisionMaxScoreLevels)
			}
		}
	}

	extraParams := request.ExtraParams
	var nativeImages []any
	if passthroughExtraParams {
		var err error
		extraParams, nativeImages, err = liftAlchemyDecisionParams(request.ExtraParams)
		if err != nil {
			return nil, err
		}
	}

	input, splitImages, err := providerUtils.SplitDecisionImages(request.Input)
	if err != nil {
		return nil, err
	}

	var images []any
	if total := len(splitImages) + len(nativeImages); total > 0 {
		if total > alchemyDecisionMaxImages {
			return nil, providerUtils.InvalidRequestErrorf("decision input carries %d images; alchemy accepts at most %d per request", total, alchemyDecisionMaxImages)
		}
		images = make([]any, 0, total)
		for _, img := range splitImages {
			images = append(images, img)
		}
		images = append(images, nativeImages...)
	}

	textOnly := *request
	textOnly.Input = input
	textOnly.ExtraParams = extraParams
	native, err := typesafe.ToTypesafeDecisionRequest(&textOnly)
	if err != nil {
		return nil, err
	}

	return &AlchemyDecisionRequest{
		TypesafeDecisionRequest: native,
		Images:                  images,
		Stream:                  false,
	}, nil
}

// liftAlchemyDecisionParams extracts Alchemy-native images and stream fields from
// ExtraParams so passthrough cannot duplicate them, and rejects stream: true.
// The input map is not modified.
func liftAlchemyDecisionParams(extraParams map[string]interface{}) (map[string]interface{}, []any, error) {
	rawImages, hasImages := extraParams["images"]
	rawStream, hasStream := extraParams["stream"]
	if !hasImages && !hasStream {
		return extraParams, nil, nil
	}
	rest := maps.Clone(extraParams)
	delete(rest, "images")
	delete(rest, "stream")

	if hasStream && rawStream != nil {
		var streamVal bool
		if err := decodeAlchemyExtraParam(rawStream, &streamVal); err != nil {
			return nil, nil, providerUtils.InvalidRequestErrorf("stream must be false on alchemy /v1/systemone")
		}
		if streamVal {
			return nil, nil, providerUtils.InvalidRequestErrorf("alchemy /v1/systemone does not support streaming")
		}
	}

	var images []any
	if hasImages && rawImages != nil {
		if err := decodeAlchemyExtraParam(rawImages, &images); err != nil {
			return nil, nil, providerUtils.InvalidRequestErrorf("images must be an array of image URLs or image_url objects")
		}
	}
	return rest, images, nil
}

func decodeAlchemyExtraParam(value any, target any) error {
	data, err := sonic.Marshal(value)
	if err != nil {
		return err
	}
	return sonic.Unmarshal(data, target)
}

// Decision evaluates System One questions against Alchemy's POST /v1/systemone endpoint.
func (provider *AlchemyProvider) Decision(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostDecisionRequest) (*schemas.BifrostDecisionResponse, *schemas.BifrostError) {
	jsonData, bifrostErr := providerUtils.CheckContextAndGetRequestBody(
		ctx,
		request,
		func() (*AlchemyDecisionRequest, error) {
			return ToAlchemyDecisionRequest(request, ctx.Value(schemas.BifrostContextKeyPassthroughExtraParams) == true)
		})
	if bifrostErr != nil {
		return nil, bifrostErr
	}

	sendBackRawRequest := providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest)
	sendBackRawResponse := providerUtils.ShouldSendBackRawResponse(ctx, provider.sendBackRawResponse)

	req := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseRequest(req)
	defer fasthttp.ReleaseResponse(resp)

	providerUtils.SetExtraHeaders(ctx, req, provider.networkConfig.ExtraHeaders, nil)
	req.SetRequestURI(provider.networkConfig.BaseURL + providerUtils.GetPathFromContext(ctx, alchemyDecisionPath))
	req.Header.SetMethod(http.MethodPost)
	req.Header.SetContentType("application/json")
	for name, value := range openai.BearerAuthHeader(key) {
		req.Header.Set(name, value)
	}
	if !providerUtils.ApplyLargePayloadRequestBodyWithModelNormalization(ctx, req, schemas.Alchemy) {
		req.SetBody(jsonData)
	}

	latency, bifrostErr, wait := providerUtils.MakeRequestWithContext(ctx, provider.client, req, resp)
	defer wait()
	if bifrostErr != nil {
		return nil, providerUtils.EnrichError(ctx, bifrostErr, jsonData, nil, sendBackRawRequest, sendBackRawResponse, latency)
	}

	providerResponseHeaders := providerUtils.ExtractProviderResponseHeaders(resp)
	ctx.SetValue(schemas.BifrostContextKeyProviderResponseHeaders, providerResponseHeaders)

	if resp.StatusCode() != fasthttp.StatusOK {
		return nil, providerUtils.EnrichError(ctx, openai.ParseOpenAIError(resp), jsonData, nil, sendBackRawRequest, sendBackRawResponse, latency)
	}

	respBody, err := providerUtils.CheckAndDecodeBody(resp)
	if err != nil {
		rawErrBody := append([]byte(nil), resp.Body()...)
		return nil, providerUtils.EnrichError(ctx, providerUtils.NewBifrostOperationError(schemas.ErrProviderResponseDecode, err), jsonData, rawErrBody, sendBackRawRequest, sendBackRawResponse, latency)
	}

	var decisionResp typesafe.TypesafeDecisionResponse
	rawRequest, rawResponse, bifrostErr := providerUtils.HandleProviderResponseCtx(ctx, respBody, &decisionResp, jsonData, sendBackRawRequest, sendBackRawResponse)
	if bifrostErr != nil {
		return nil, providerUtils.EnrichError(ctx, bifrostErr, jsonData, respBody, sendBackRawRequest, sendBackRawResponse, latency)
	}

	bifrostResp, bifrostErr := typesafe.ToBifrostDecisionResponse(&decisionResp, request)
	if bifrostErr != nil {
		return nil, providerUtils.EnrichError(ctx, bifrostErr, jsonData, respBody, sendBackRawRequest, sendBackRawResponse, latency)
	}

	// Preserve cached prompt tokens from Alchemy's usage.input_tokens_details.cached_tokens.
	if bifrostResp.Usage != nil {
		if cached := gjson.GetBytes(respBody, "usage.input_tokens_details.cached_tokens"); cached.Exists() {
			if bifrostResp.Usage.PromptTokensDetails == nil {
				bifrostResp.Usage.PromptTokensDetails = &schemas.ChatPromptTokensDetails{}
			}
			bifrostResp.Usage.PromptTokensDetails.CachedReadTokens = int(cached.Int())
		}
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
