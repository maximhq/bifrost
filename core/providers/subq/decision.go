package subq

import (
	"net/http"
	"strings"

	"github.com/maximhq/bifrost/core/providers/openai"
	"github.com/maximhq/bifrost/core/providers/typesafe"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	schemas "github.com/maximhq/bifrost/core/schemas"
	"github.com/valyala/fasthttp"
)

const (
	subqDecisionPath = "/v1/systemone"
	// Limits of Snap 1.3, the oldest model Subq still serves. The retired IDs
	// keep lower limits, which Subq enforces itself.
	maxDecisionImages        = 16
	maxDecisionChoiceOptions = 2500
)

// ToSubqDecisionRequest converts a Bifrost decision request into Subq's
// System One body. Images must be base64 data: URIs; http(s) URLs and asset
// references are rejected.
func ToSubqDecisionRequest(request *schemas.BifrostDecisionRequest) (*SubqDecisionRequest, error) {
	if request.Input.HasAssetParts() {
		return nil, providerUtils.InvalidRequestErrorf("decision input carries an image sent by reference, which this provider cannot read; route the request to a provider that accepts it")
	}
	if request.Input.IsEmpty() {
		return nil, providerUtils.InvalidRequestErrorf("decision input is required")
	}
	input, imageURLs, err := providerUtils.SplitDecisionImages(request.Input)
	if err != nil {
		return nil, err
	}
	if len(imageURLs) > maxDecisionImages {
		return nil, providerUtils.InvalidRequestErrorf("subq decisions accept at most %d images", maxDecisionImages)
	}
	images := make([]SubqImage, 0, len(imageURLs))
	for i, url := range imageURLs {
		img, convErr := parseDecisionImage(url, i)
		if convErr != nil {
			return nil, convErr
		}
		images = append(images, img)
	}
	textOnly := *request
	textOnly.Input = input
	native, err := typesafe.ToTypesafeDecisionRequestWithChoiceLimit(&textOnly, maxDecisionChoiceOptions)
	if err != nil {
		return nil, err
	}
	return &SubqDecisionRequest{TypesafeDecisionRequest: native, Images: images}, nil
}

// hasPrefixFold reports whether s starts with prefix, ignoring case, without
// copying the image payload that follows.
func hasPrefixFold(s, prefix string) bool {
	return len(s) >= len(prefix) && strings.EqualFold(s[:len(prefix)], prefix)
}

// parseDecisionImage converts a Bifrost decision image URL into Subq's
// {mediaType, base64} shape. Only data: URIs are accepted.
func parseDecisionImage(url string, index int) (SubqImage, error) {
	trimmed := strings.TrimSpace(url)
	if trimmed == "" {
		return SubqImage{}, providerUtils.InvalidRequestErrorf("decision input carries an input_image part without an image_url")
	}
	if hasPrefixFold(trimmed, "http://") || hasPrefixFold(trimmed, "https://") {
		return SubqImage{}, providerUtils.InvalidRequestErrorf("subq decisions reject image urls (images/%d); send a data uri", index)
	}
	if !hasPrefixFold(trimmed, "data:") {
		return SubqImage{}, providerUtils.InvalidRequestErrorf("subq decisions require a data uri for images/%d", index)
	}
	// data:[<mediatype>][;base64],<data>
	meta, payload, found := strings.Cut(trimmed[len("data:"):], ",")
	if !found {
		return SubqImage{}, providerUtils.InvalidRequestErrorf("subq decisions require a data uri for images/%d", index)
	}
	meta = strings.ToLower(meta)
	if !strings.Contains(meta, ";base64") {
		return SubqImage{}, providerUtils.InvalidRequestErrorf("subq decisions require base64 data uris for images/%d", index)
	}
	mediaType, _, _ := strings.Cut(meta, ";")
	mediaType = strings.TrimSpace(mediaType)
	switch mediaType {
	case "image/png", "image/jpeg", "image/webp":
	default:
		return SubqImage{}, providerUtils.InvalidRequestErrorf("subq decisions accept image/png, image/jpeg, or image/webp for images/%d", index)
	}
	if payload == "" {
		return SubqImage{}, providerUtils.InvalidRequestErrorf("subq decisions require base64 data for images/%d", index)
	}
	return SubqImage{MediaType: mediaType, Base64: payload}, nil
}

// Decision answers a decision request on Subq's /v1/systemone.
func (provider *SubqProvider) Decision(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostDecisionRequest) (*schemas.BifrostDecisionResponse, *schemas.BifrostError) {
	jsonData, bifrostErr := providerUtils.CheckContextAndGetRequestBody(
		ctx,
		request,
		func() (*SubqDecisionRequest, error) {
			return ToSubqDecisionRequest(request)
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
	req.SetRequestURI(provider.networkConfig.BaseURL + providerUtils.GetPathFromContext(ctx, subqDecisionPath))
	req.Header.SetMethod(http.MethodPost)
	req.Header.SetContentType("application/json")
	for name, value := range openai.BearerAuthHeader(key) {
		req.Header.Set(name, value)
	}
	if !providerUtils.ApplyLargePayloadRequestBodyWithModelNormalization(ctx, req, schemas.Subq) {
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
		return nil, providerUtils.EnrichError(ctx, parseSubqDecisionError(resp), jsonData, nil, sendBackRawRequest, sendBackRawResponse, latency)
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
