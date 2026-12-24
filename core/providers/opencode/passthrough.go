package opencode

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/maximhq/bifrost/core/providers/anthropic"
	"github.com/maximhq/bifrost/core/providers/gemini"
	"github.com/maximhq/bifrost/core/providers/openai"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/valyala/fasthttp"
)

// PassthroughCall says what one opencode.ai model call is: the OpenCode service that bills it and the
// API its bodies speak (OpenAI, Anthropic or Gemini).
type PassthroughCall struct {
	Provider schemas.ModelProvider
	Wire     schemas.ModelProvider
}

// passthroughBases are the paths opencode.ai serves model calls under. The /inference paths speak one
// API each; the older /zen paths speak several. No base is a prefix of another followed by a listed
// operation, so their order does not matter.
var passthroughBases = []struct {
	path     string
	provider schemas.ModelProvider
	wires    []schemas.ModelProvider
}{
	{"/inference/openai/v1", schemas.OpencodeZen, []schemas.ModelProvider{schemas.OpenAI}},
	{"/inference/anthropic/v1", schemas.OpencodeZen, []schemas.ModelProvider{schemas.Anthropic}},
	{"/inference/google/v1beta", schemas.OpencodeZen, []schemas.ModelProvider{schemas.Gemini}},
	{"/inference/go/openai/v1", schemas.OpencodeGo, []schemas.ModelProvider{schemas.OpenAI}},
	{"/inference/go/anthropic/v1", schemas.OpencodeGo, []schemas.ModelProvider{schemas.Anthropic}},
	{"/inference/go/google/v1beta", schemas.OpencodeGo, []schemas.ModelProvider{schemas.Gemini}},
	{"/zen/v1", schemas.OpencodeZen, []schemas.ModelProvider{schemas.OpenAI, schemas.Anthropic, schemas.Gemini}},
	{"/zen/go/v1", schemas.OpencodeGo, []schemas.ModelProvider{schemas.OpenAI, schemas.Anthropic}},
}

// ParsePassthroughPath reports which model call a query-free opencode.ai path names. ok is false for
// every other path, such as a model list or the website.
func ParsePassthroughPath(path string) (call PassthroughCall, ok bool) {
	for _, base := range passthroughBases {
		operation, found := strings.CutPrefix(path, base.path)
		if !found {
			continue
		}
		for _, wire := range base.wires {
			if isPassthroughOperation(wire, operation) {
				return PassthroughCall{Provider: base.provider, Wire: wire}, true
			}
		}
	}
	return PassthroughCall{}, false
}

// isPassthroughOperation reports whether operation, the path after a base, runs a model on wire's API.
func isPassthroughOperation(wire schemas.ModelProvider, operation string) bool {
	switch wire {
	case schemas.OpenAI:
		return operation == "/chat/completions" || operation == "/responses"
	case schemas.Anthropic:
		return operation == "/messages"
	case schemas.Gemini:
		rest, found := strings.CutPrefix(operation, "/models/")
		if !found {
			return false
		}
		model, action, _ := strings.Cut(rest, ":")
		return model != "" && !strings.Contains(model, "/") && (action == "generateContent" || action == "streamGenerateContent")
	}
	return false
}

// IsPassthroughCredentialHeader reports whether name is one of the headers the OpenAI, Anthropic and
// Google SDKs send an OpenCode key in.
func IsPassthroughCredentialHeader(name string) bool {
	return strings.EqualFold(name, "authorization") || strings.EqualFold(name, "x-api-key") || strings.EqualFold(name, "x-goog-api-key")
}

// passthroughCall returns the model call req makes. It refuses a request that is not a listed call of
// this service on opencode.ai, or that does not carry the caller's own key: a stored key is never sent
// on this route.
func (p *opencodeProvider) passthroughCall(req *schemas.BifrostPassthroughRequest, requestType schemas.RequestType) (PassthroughCall, *schemas.BifrostError) {
	if req != nil && req.UpstreamURL == schemas.OpenCodeUpstreamURL && req.Method == http.MethodPost {
		if call, ok := ParsePassthroughPath(req.Path); ok && call.Provider == p.providerKey {
			for name, value := range req.SafeHeaders {
				if value != "" && IsPassthroughCredentialHeader(name) {
					return call, nil
				}
			}
		}
	}
	return PassthroughCall{}, providerUtils.NewUnsupportedOperationError(requestType, p.GetProviderKey())
}

// newPassthroughRequest builds the upstream request from the caller's headers and body alone. The
// provider's configured extra headers stay out of it, since they may hold the operator's credentials.
// The caller releases the request.
func newPassthroughRequest(req *schemas.BifrostPassthroughRequest) (*fasthttp.Request, *schemas.BifrostError) {
	url, err := providerUtils.BuildPassthroughURL(req.UpstreamURL, req.Path, req.RawQuery)
	if err != nil {
		return nil, providerUtils.NewBifrostBadRequestError(err.Error())
	}
	fasthttpReq := fasthttp.AcquireRequest()
	fasthttpReq.Header.SetMethod(req.Method)
	fasthttpReq.SetRequestURI(url)
	for name, value := range req.SafeHeaders {
		fasthttpReq.Header.Set(name, value)
	}
	fasthttpReq.SetBody(req.Body)
	return fasthttpReq, nil
}

// Passthrough forwards one model call to opencode.ai on the caller's own OpenCode key and reads token
// usage from the API its path speaks.
func (p *opencodeProvider) Passthrough(ctx *schemas.BifrostContext, _ schemas.Key, req *schemas.BifrostPassthroughRequest) (*schemas.BifrostPassthroughResponse, *schemas.BifrostError) {
	call, bifrostErr := p.passthroughCall(req, schemas.PassthroughRequest)
	if bifrostErr != nil {
		return nil, bifrostErr
	}
	fasthttpReq, bifrostErr := newPassthroughRequest(req)
	if bifrostErr != nil {
		return nil, bifrostErr
	}
	defer fasthttp.ReleaseRequest(fasthttpReq)
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseResponse(resp)

	latency, bifrostErr, wait := providerUtils.MakeRequestWithContext(ctx, p.client, fasthttpReq, resp)
	defer wait()
	if bifrostErr != nil {
		return nil, bifrostErr
	}

	headers := providerUtils.ExtractPassthroughProviderResponseHeaders(resp)
	ctx.SetValue(schemas.BifrostContextKeyProviderResponseHeaders, headers)

	body, err := providerUtils.CheckAndDecodeBody(resp)
	if err != nil {
		return nil, providerUtils.NewBifrostOperationError("failed to decode response body", err)
	}

	var usage *schemas.BifrostPassthroughUsage
	if resp.StatusCode() >= 200 && resp.StatusCode() < 300 {
		switch call.Wire {
		case schemas.Anthropic:
			usage = anthropic.ExtractAnthropicPassthroughUsage(req.Path, req.Body, body)
		case schemas.Gemini:
			usage = gemini.ExtractGeminiPassthroughUsage(req.Path, req.Body, body)
		default:
			usage = openai.ExtractOpenAIPassthroughUsage(req.Method, req.Path, req.Body, body)
		}
	}

	return &schemas.BifrostPassthroughResponse{
		StatusCode: resp.StatusCode(),
		Headers:    headers,
		Body:       body,
		ExtraFields: schemas.BifrostResponseExtraFields{
			Latency:                 latency.Milliseconds(),
			ProviderResponseHeaders: headers,
			PassthroughPath:         req.Path,
		},
		PassthroughUsage: usage,
	}, nil
}

// PassthroughStream is Passthrough for a streamed model call: chunks reach the caller as they arrive
// and usage is read from the stream's events.
func (p *opencodeProvider) PassthroughStream(ctx *schemas.BifrostContext, postHookRunner schemas.PostHookRunner, postHookSpanFinalizer func(context.Context), _ schemas.Key, req *schemas.BifrostPassthroughRequest) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	call, bifrostErr := p.passthroughCall(req, schemas.PassthroughStreamRequest)
	if bifrostErr != nil {
		return nil, bifrostErr
	}
	if call.Wire == schemas.OpenAI {
		req = openai.WithPassthroughStreamUsage(req)
	}
	fasthttpReq, bifrostErr := newPassthroughRequest(req)
	if bifrostErr != nil {
		return nil, bifrostErr
	}
	defer fasthttp.ReleaseRequest(fasthttpReq)
	fasthttpReq.Header.Set("Connection", "close")
	resp := fasthttp.AcquireResponse()
	resp.StreamBody = true

	startTime := time.Now()
	activeClient := providerUtils.PrepareResponseStreaming(ctx, p.streamingClient, resp)
	err := providerUtils.DoStreamingRequest(ctx, activeClient, fasthttpReq, resp)
	latency := time.Since(startTime)
	if err != nil {
		providerUtils.ReleaseStreamingResponse(ctx, resp)
		if errors.Is(err, context.Canceled) {
			return nil, providerUtils.SetErrorLatency(&schemas.BifrostError{
				Error: &schemas.ErrorField{
					Type:    schemas.Ptr(schemas.RequestCancelled),
					Message: schemas.ErrRequestCancelled,
					Error:   err,
				},
			}, latency)
		}
		if errors.Is(err, fasthttp.ErrTimeout) || errors.Is(err, context.DeadlineExceeded) {
			return nil, providerUtils.SetErrorLatency(providerUtils.NewBifrostTimeoutError(schemas.ErrProviderRequestTimedOut, err), latency)
		}
		return nil, providerUtils.SetErrorLatency(providerUtils.NewBifrostUpstreamConnectionError(schemas.ErrProviderDoRequest, err), latency)
	}

	headers := providerUtils.ExtractPassthroughProviderResponseHeaders(resp)
	ctx.SetValue(schemas.BifrostContextKeyProviderResponseHeaders, headers)

	bodyStream := resp.BodyStream()
	if bodyStream == nil {
		providerUtils.ReleaseStreamingResponse(ctx, resp)
		return nil, providerUtils.NewBifrostOperationError("provider returned an empty stream body", fmt.Errorf("provider returned an empty stream body"))
	}

	providerUtils.SetStreamIdleTimeoutIfEmpty(ctx, p.networkConfig.StreamIdleTimeoutInSeconds)
	params := providerUtils.PassthroughStreamParams{
		StatusCode:       resp.StatusCode(),
		Headers:          headers,
		Path:             req.Path,
		RawRequest:       req.Body,
		CancellationBody: providerUtils.PassthroughJSONBody(fasthttpReq, req.Body),
		StartTime:        startTime,
		Logger:           p.logger,
	}
	switch call.Wire {
	case schemas.Anthropic:
		messages := &anthropic.AnthropicPassthroughStreamUsage{RequestBody: req.Body}
		params.HasUsage = anthropic.HasAnthropicPassthroughUsage
		params.Observe = messages.ObserveEvent
	case schemas.Gemini:
		params.UseTerminalDetector = true
		params.HasUsage = gemini.HasGeminiPassthroughUsage
		params.Observe = func(event []byte) *schemas.BifrostPassthroughUsage {
			return gemini.ExtractGeminiPassthroughUsage(req.Path, req.Body, event)
		}
	default:
		params.EndsStream = openai.EndsOpenAIPassthroughStream
		params.HasUsage = openai.HasOpenAIPassthroughUsage
		params.Observe = func(event []byte) *schemas.BifrostPassthroughUsage {
			return openai.ExtractOpenAIPassthroughUsage(req.Method, req.Path, req.Body, event)
		}
	}
	return providerUtils.StreamPassthrough(ctx, postHookRunner, postHookSpanFinalizer, resp, bodyStream, params), nil
}
