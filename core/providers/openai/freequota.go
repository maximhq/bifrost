package openai

import (
	"context"
	"fmt"
	"io"
	"slices"
	"sync"
	"time"

	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
	"github.com/valyala/fasthttp"
)

// reserveOpenAIQuota runs on the final wire request, after aliases, raw-body
// handling, output parameters, provider headers and key selection have settled.
func reserveOpenAIQuota(ctx *schemas.BifrostContext, client *fasthttp.Client, req *fasthttp.Request, provider schemas.ModelProvider) (schemas.OpenAIQuotaLease, *schemas.BifrostError) {
	if provider != schemas.OpenAI || ctx.Value(schemas.OpenAIQuotaGuardContextKey) == nil {
		return nil, nil
	}
	guard, ok := ctx.Value(schemas.OpenAIQuotaGuardContextKey).(schemas.OpenAIQuotaGuard)
	if !ok || req.IsBodyStream() {
		return nil, schemas.NewFreeOnlyError("free_only_request", "unbounded request or unavailable quota guard")
	}
	schemas.ProtectOpenAIQuota(ctx)
	keyID, _ := ctx.Value(schemas.BifrostContextKeySelectedKeyID).(string)
	wire := schemas.OpenAIQuotaRequest{URL: string(req.URI().FullURI()), Method: string(req.Header.Method()), KeyID: keyID,
		Organization: string(req.Header.Peek("OpenAI-Organization")), Project: string(req.Header.Peek("OpenAI-Project")), Body: req.Body()}
	body, lease, err := guard.Reserve(ctx, wire, func(parent context.Context, body []byte) (int64, error) {
		return countFreeOnlyInput(parent, client, req, body)
	})
	if err != nil {
		return nil, err
	}
	if lease == nil {
		return nil, schemas.NewFreeOnlyError("free_only_accounting", "quota guard returned no durable reservation")
	}
	req.SetBody(body)
	return lease, nil
}

func countFreeOnlyInput(parent context.Context, client *fasthttp.Client, source *fasthttp.Request, body []byte) (int64, error) {
	// Keep every input-affecting field accepted by the documented count endpoint.
	// Dropping output-only controls avoids validation failures without approximating
	// any of the input, schemas, tools, instructions or reasoning configuration.
	countBody := body // DeleteBytes allocates rather than mutating the inference body.
	var editErr error
	gjson.ParseBytes(body).ForEach(func(k, v gjson.Result) bool {
		if !slices.Contains([]string{"model", "input", "instructions", "parallel_tool_calls", "reasoning", "text", "tool_choice", "tools", "truncation"}, k.String()) {
			countBody, editErr = sjson.DeleteBytes(countBody, k.String())
		}
		return editErr == nil
	})
	if editErr != nil {
		return 0, editErr
	}
	ctx, cancel := schemas.NewBifrostContextWithTimeout(parent, 15*time.Second)
	defer cancel()
	req := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseRequest(req)
	defer fasthttp.ReleaseResponse(resp)
	source.Header.CopyTo(&req.Header)
	req.SetRequestURI("https://api.openai.com/v1/responses/input_tokens")
	req.Header.SetMethod("POST")
	req.Header.SetContentType("application/json")
	req.Header.Set("Accept", "application/json")
	req.SetBody(countBody)
	_, bErr, wait := providerUtils.MakeRequestWithContext(ctx, client, req, resp)
	defer wait()
	if bErr != nil || resp.StatusCode() != 200 {
		return 0, fmt.Errorf("authoritative input counting failed")
	}
	payload, err := readCountResponse(ctx, resp)
	if err != nil {
		return 0, err
	}
	if !gjson.ValidBytes(payload) {
		return 0, fmt.Errorf("invalid token count response")
	}
	n := gjson.GetBytes(payload, "input_tokens")
	if gjson.GetBytes(payload, "object").String() != "response.input_tokens" || n.Type != gjson.Number || n.Float() != float64(n.Int()) || n.Int() <= 0 {
		return 0, fmt.Errorf("invalid authoritative input token count")
	}
	return n.Int(), nil
}

// maxCountResponseBytes bounds the counter's reply, a single small JSON object.
const maxCountResponseBytes = 64 << 10

// readCountResponse keeps the counter's body read inside ctx. Protected Responses
// streams hand the streaming client to the counter, and a streamed body has no
// socket deadline once headers arrive, so a stalled reply is closed on ctx end.
func readCountResponse(ctx context.Context, resp *fasthttp.Response) ([]byte, error) {
	stream := resp.BodyStream()
	if stream == nil {
		return resp.Body(), nil
	}
	closer, ok := stream.(interface{ CloseWithError(error) error })
	if !ok {
		return nil, fmt.Errorf("token count response cannot be bounded")
	}
	stop := context.AfterFunc(ctx, func() { _ = closer.CloseWithError(context.Cause(ctx)) })
	payload, err := io.ReadAll(io.LimitReader(stream, maxCountResponseBytes+1))
	stop()
	if err != nil || ctx.Err() != nil || len(payload) > maxCountResponseBytes {
		return nil, fmt.Errorf("authoritative input counting failed")
	}
	return payload, nil
}

// Missing, partial and zero-count usage keeps the full reservation. In
// particular, synthetic terminal stream frames must never refund unknown usage.
func settleOpenAIQuota(a schemas.OpenAIQuotaLease, input, output int) *schemas.BifrostError {
	if a == nil || input <= 0 || output <= 0 {
		return nil
	}
	if err := a.Settle(int64(input), int64(output)); err != nil {
		return schemas.NewFreeOnlyError("free_only_accounting", "usage reconciliation failed; reservation retained or accounting blocked")
	}
	return nil
}

// finalUsage gates Chat's synthetic terminal frame on actual trailing upstream usage.
// Responses terminal events carry authoritative usage directly and pass nil.
func quotaStreamRunner(next schemas.PostHookRunner, a schemas.OpenAIQuotaLease, finalUsage *bool) schemas.PostHookRunner {
	if a == nil {
		return next
	}
	var once sync.Once
	var settlementError *schemas.BifrostError
	return func(ctx *schemas.BifrostContext, result *schemas.BifrostResponse, bErr *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
		terminal, _ := ctx.Value(schemas.BifrostContextKeyStreamEndIndicator).(bool)
		if bErr == nil && terminal && ctx.Err() == nil && result != nil && (finalUsage == nil || *finalUsage) {
			input, output := 0, 0
			switch {
			case result.ChatResponse != nil && result.ChatResponse.Usage != nil:
				input = result.ChatResponse.Usage.PromptTokens
				output = result.ChatResponse.Usage.CompletionTokens
			case result.ResponsesResponse != nil && result.ResponsesResponse.Usage != nil:
				input = result.ResponsesResponse.Usage.InputTokens
				output = result.ResponsesResponse.Usage.OutputTokens
			case result.ResponsesStreamResponse != nil && result.ResponsesStreamResponse.Response != nil && result.ResponsesStreamResponse.Response.Usage != nil:
				input = result.ResponsesStreamResponse.Response.Usage.InputTokens
				output = result.ResponsesStreamResponse.Response.Usage.OutputTokens
			}
			if input > 0 && output > 0 {
				once.Do(func() { settlementError = settleOpenAIQuota(a, input, output) })
			}
			if settlementError != nil {
				result = nil
				bErr = settlementError
			}
		}
		if bErr != nil {
			bErr.AllowFallbacks = schemas.Ptr(false)
		}
		if next != nil {
			return next(ctx, result, bErr)
		}
		return result, bErr
	}
}
