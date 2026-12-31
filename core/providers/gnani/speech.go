package gnani

import (
	"bytes"
	"fmt"
	"net/http"
	"strings"
	"unicode/utf8"

	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/valyala/fasthttp"
)

func newTimbreRequest(req *schemas.BifrostSpeechRequest) (*timbreRequest, error) {
	if req == nil || req.Input == nil || strings.TrimSpace(req.Input.Input) == "" {
		return nil, fmt.Errorf("speech input is required")
	}
	if !utf8.ValidString(req.Input.Input) || utf8.RuneCountInString(req.Input.Input) > timbreSegmentChars {
		return nil, fmt.Errorf("speech text must be valid UTF-8 with at most 2048 characters")
	}
	options, err := timbreOptions(req)
	if err != nil {
		return nil, err
	}
	options.Text = req.Input.Input
	return options, nil
}

func (provider *GnaniProvider) timbreHTTP(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostSpeechRequest, path string) (*fasthttp.Request, string, *schemas.BifrostError) {
	payload, err := newTimbreRequest(request)
	if err != nil {
		return nil, "", providerUtils.NewBifrostBadRequestError(err.Error())
	}
	data, err := providerUtils.MarshalProviderRequest(payload)
	if err != nil {
		return nil, "", providerUtils.NewBifrostOperationError("encode Timbre request", err)
	}
	req := fasthttp.AcquireRequest()
	providerUtils.SetExtraHeaders(ctx, req, provider.networkConfig.ExtraHeaders, nil)
	req.SetRequestURI(provider.networkConfig.BaseURL + providerUtils.GetPathFromContext(ctx, path))
	req.Header.SetMethod(http.MethodPost)
	req.Header.SetContentType("application/json")
	req.Header.Set("X-API-Key-ID", key.Value.GetValue())
	req.SetBodyRaw(data)
	return req, payload.AudioConfig.Container, nil
}

func (provider *GnaniProvider) Speech(ctx *schemas.BifrostContext, key schemas.Key, request *schemas.BifrostSpeechRequest) (*schemas.BifrostSpeechResponse, *schemas.BifrostError) {
	req, format, bErr := provider.timbreHTTP(ctx, key, request, "/api/v1/tts/inference")
	if bErr != nil {
		return nil, bErr
	}
	defer fasthttp.ReleaseRequest(req)
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseResponse(resp)
	latency, bErr, wait := providerUtils.MakeRequestWithContext(ctx, provider.client, req, resp)
	defer wait()
	if bErr != nil {
		return nil, bErr
	}
	headers := providerUtils.ExtractPassthroughProviderResponseHeaders(resp)
	ctx.SetValue(schemas.BifrostContextKeyProviderResponseHeaders, headers)
	if resp.StatusCode() != http.StatusOK {
		return nil, providerUtils.EnrichError(ctx, speechAPIError(resp), nil, nil, false, provider.sendBackRawResponse, latency)
	}
	audio, err := providerUtils.CheckAndDecodeBody(resp)
	if err != nil {
		return nil, providerUtils.NewBifrostOperationError(schemas.ErrProviderResponseDecode, err)
	}
	if len(audio) == 0 || bytes.HasPrefix(resp.Header.ContentType(), []byte("application/json")) {
		return nil, providerUtils.NewBifrostOperationError("Timbre returned no audio", nil)
	}
	result := &schemas.BifrostSpeechResponse{ResponseFormat: format, Audio: bytes.Clone(audio), ExtraFields: schemas.BifrostResponseExtraFields{Latency: latency.Milliseconds(), ProviderResponseHeaders: headers}}
	result.BackfillParams(request)
	if request.Model != "vachana-vc-v1" && providerUtils.ShouldSendBackRawRequest(ctx, provider.sendBackRawRequest) {
		providerUtils.ParseAndSetRawRequest(&result.ExtraFields, req.Body())
	}
	return result, nil
}
