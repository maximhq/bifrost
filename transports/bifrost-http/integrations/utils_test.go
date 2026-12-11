package integrations

import (
	"context"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/bytedance/sonic"
	"github.com/maximhq/bifrost/core/providers/anthropic"
	"github.com/maximhq/bifrost/core/providers/bedrock"
	"github.com/maximhq/bifrost/core/providers/gemini"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/tracing"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

// testLogger implements schemas.Logger for testing (all no-ops)
type testLogger struct{}

func (t *testLogger) Debug(msg string, args ...any)                     {}
func (t *testLogger) Info(msg string, args ...any)                      {}
func (t *testLogger) Warn(msg string, args ...any)                      {}
func (t *testLogger) Error(msg string, args ...any)                     {}
func (t *testLogger) Fatal(msg string, args ...any)                     {}
func (t *testLogger) SetLevel(level schemas.LogLevel)                   {}
func (t *testLogger) SetOutputType(outputType schemas.LoggerOutputType) {}
func (t *testLogger) LogHTTPRequest(level schemas.LogLevel, msg string) schemas.LogEventBuilder {
	return schemas.NoopLogEvent
}

var _ schemas.Logger = (*testLogger)(nil)

func ptr(i int) *int {
	return &i
}

func strPtr(s string) *string {
	return &s
}

func newTestGenericRouter() *GenericRouter {
	return NewGenericRouter(nil, &mockHandlerStore{}, nil, nil, nil, &testLogger{})
}

func newTestBifrostContext() *schemas.BifrostContext {
	return schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
}

func TestExtractAndParseFallbacks_GeminiGenerationRequest(t *testing.T) {
	router := newTestGenericRouter()
	geminiReq := &gemini.GeminiGenerationRequest{
		Model:     "gemini/gemini-3-flash-preview",
		Fallbacks: []string{"vertex/gemini-3-flash-preview"},
	}
	bifrostReq := &schemas.BifrostRequest{
		ResponsesRequest: &schemas.BifrostResponsesRequest{
			Provider: schemas.Gemini,
			Model:    "gemini-3-flash-preview",
		},
	}

	err := router.extractAndParseFallbacks(newTestBifrostContext(), geminiReq, bifrostReq)

	require.NoError(t, err)
	require.NotNil(t, bifrostReq.ResponsesRequest)
	require.Len(t, bifrostReq.ResponsesRequest.Fallbacks, 1)
	assert.Equal(t, schemas.Vertex, bifrostReq.ResponsesRequest.Fallbacks[0].Provider)
	assert.Equal(t, "gemini-3-flash-preview", bifrostReq.ResponsesRequest.Fallbacks[0].Model)
}

// TestSendStreamError_PropagatesProviderStatusCode verifies that sendStreamError
// sets the HTTP status code from the provider's BifrostError.StatusCode field.
// All three providers (OpenAI, Anthropic, Bedrock) return actual HTTP error codes
// for pre-stream errors, so Bifrost must propagate them faithfully.
func TestJSONErrorsPreserveBodyForBodylessStatus(t *testing.T) {
	router := newTestGenericRouter()
	converter := func(_ *schemas.BifrostContext, err *schemas.BifrostError) interface{} {
		return err
	}
	for _, streaming := range []bool{false, true} {
		for _, code := range []int{
			fasthttp.StatusContinue,
			fasthttp.StatusSwitchingProtocols,
			fasthttp.StatusEarlyHints,
			fasthttp.StatusNoContent,
			fasthttp.StatusResetContent,
			fasthttp.StatusNotModified,
		} {
			ctx := &fasthttp.RequestCtx{}
			bifrostCtx := newTestBifrostContext()
			bifrostErr := &schemas.BifrostError{
				StatusCode: ptr(code),
				Error:      &schemas.ErrorField{Message: "provider API error"},
			}
			if streaming {
				router.sendStreamError(ctx, bifrostCtx, RouteConfig{
					ErrorConverter: converter,
				}, bifrostErr)
			} else {
				router.sendError(ctx, bifrostCtx, converter, bifrostErr)
			}
			assert.Equal(t, fasthttp.StatusBadGateway, ctx.Response.StatusCode(),
				"streaming=%v upstream=%d", streaming, code)
			assert.Equal(t, "application/json", string(ctx.Response.Header.ContentType()))
			assert.True(t, sonic.Valid(ctx.Response.Body()))
			assert.Contains(t, ctx.Response.String(), "provider API error",
				"serialized error body missing: streaming=%v upstream=%d", streaming, code)
		}
	}
}

// A governance refusal on an SDK route never opens an llm.call span, so the root
// span is the only place metric connectors can read its error type from.
func TestSendError_StampsRootSpanForGovernanceRefusal(t *testing.T) {
	router := newTestGenericRouter()
	converter := func(_ *schemas.BifrostContext, err *schemas.BifrostError) interface{} {
		return err
	}
	for _, streaming := range []bool{false, true} {
		store := tracing.NewTraceStore(5*time.Minute, nil)
		tracer := tracing.NewTracer(store, nil, nil)

		traceID := tracer.CreateTrace("")
		spanCtx := context.WithValue(context.Background(), schemas.BifrostContextKeyTraceID, traceID)
		_, rootHandle := tracer.StartSpan(spanCtx, "/openai/v1/chat/completions", schemas.SpanKindHTTPRequest)

		ctx := &fasthttp.RequestCtx{}
		ctx.SetUserValue(schemas.BifrostContextKeyTracer, schemas.Tracer(tracer))
		ctx.SetUserValue(schemas.BifrostContextKeyTraceID, traceID)

		bifrostErr := &schemas.BifrostError{
			Type:       schemas.Ptr("budget_exceeded"),
			StatusCode: schemas.Ptr(402),
			Error:      &schemas.ErrorField{Message: "virtual_key budget exceeded: 10.0000 >= 10.0000 dollars"},
		}
		bifrostErr.ExtraFields.ErrorType = schemas.ErrorTypePolicyBudgetExceeded
		bifrostErr.ExtraFields.Provider = schemas.OpenAI
		bifrostErr.ExtraFields.RequestType = schemas.ChatCompletionRequest
		bifrostErr.ExtraFields.OriginalModelRequested = "gpt-4o"

		if streaming {
			router.sendStreamError(ctx, newTestBifrostContext(), RouteConfig{ErrorConverter: converter}, bifrostErr)
		} else {
			router.sendError(ctx, newTestBifrostContext(), converter, bifrostErr)
		}

		root := tracer.SpanFromHandle(rootHandle)
		for key, want := range map[string]any{
			schemas.AttrBifrostErrorType:       string(schemas.ErrorTypePolicyBudgetExceeded),
			schemas.AttrHTTPResponseStatusCode: 402,
			schemas.AttrLegacyRequestType:      string(schemas.ChatCompletionRequest),
			schemas.AttrRequestModel:           "gpt-4o",
			schemas.AttrBifrostProviderName:    string(schemas.OpenAI),
		} {
			got, _ := root.GetAttribute(key)
			assert.Equal(t, want, got, "streaming=%v root span %s", streaming, key)
		}
		tracer.Stop()
		store.Stop()
	}
}

// BenchmarkSendErrorRootSpanStamp measures the error response cost of stamping the root
// span: untraced (no tracer, the stamp returns early), traced_fresh (a governance refusal
// on an unstamped root span) and traced_repeat (a root span already stamped).
func BenchmarkSendErrorRootSpanStamp(b *testing.B) {
	router := newTestGenericRouter()
	converter := func(_ *schemas.BifrostContext, err *schemas.BifrostError) interface{} {
		return err
	}
	newErr := func() *schemas.BifrostError {
		bifrostErr := &schemas.BifrostError{
			Type:       schemas.Ptr("budget_exceeded"),
			StatusCode: schemas.Ptr(402),
			Error:      &schemas.ErrorField{Message: "virtual_key budget exceeded: 10.0000 >= 10.0000 dollars"},
		}
		bifrostErr.ExtraFields.ErrorType = schemas.ErrorTypePolicyBudgetExceeded
		bifrostErr.ExtraFields.Provider = schemas.OpenAI
		bifrostErr.ExtraFields.RequestType = schemas.ChatCompletionRequest
		bifrostErr.ExtraFields.OriginalModelRequested = "gpt-4o"
		return bifrostErr
	}

	b.Run("untraced", func(b *testing.B) {
		ctx := &fasthttp.RequestCtx{}
		bifrostCtx := newTestBifrostContext()
		bifrostErr := newErr()
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			router.sendError(ctx, bifrostCtx, converter, bifrostErr)
		}
	})

	b.Run("traced_fresh", func(b *testing.B) {
		store := tracing.NewTraceStore(5*time.Minute, nil)
		b.Cleanup(store.Stop)
		tracer := tracing.NewTracer(store, nil, nil)
		b.Cleanup(tracer.Stop)
		bifrostCtx := newTestBifrostContext()
		bifrostErr := newErr()
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			// A new trace per sample, so every stamp writes request type, model and provider.
			b.StopTimer()
			traceID := tracer.CreateTrace("")
			spanCtx := context.WithValue(context.Background(), schemas.BifrostContextKeyTraceID, traceID)
			tracer.StartSpan(spanCtx, "/openai/v1/chat/completions", schemas.SpanKindHTTPRequest)
			ctx := &fasthttp.RequestCtx{}
			ctx.SetUserValue(schemas.BifrostContextKeyTracer, schemas.Tracer(tracer))
			ctx.SetUserValue(schemas.BifrostContextKeyTraceID, traceID)
			b.StartTimer()

			router.sendError(ctx, bifrostCtx, converter, bifrostErr)

			b.StopTimer()
			if trace := tracer.EndTrace(traceID); trace != nil {
				tracer.ReleaseTrace(trace)
			}
			b.StartTimer()
		}
	})

	b.Run("traced_repeat", func(b *testing.B) {
		store := tracing.NewTraceStore(5*time.Minute, nil)
		b.Cleanup(store.Stop)
		tracer := tracing.NewTracer(store, nil, nil)
		b.Cleanup(tracer.Stop)
		traceID := tracer.CreateTrace("")
		spanCtx := context.WithValue(context.Background(), schemas.BifrostContextKeyTraceID, traceID)
		tracer.StartSpan(spanCtx, "/openai/v1/chat/completions", schemas.SpanKindHTTPRequest)

		ctx := &fasthttp.RequestCtx{}
		ctx.SetUserValue(schemas.BifrostContextKeyTracer, schemas.Tracer(tracer))
		ctx.SetUserValue(schemas.BifrostContextKeyTraceID, traceID)
		bifrostCtx := newTestBifrostContext()
		bifrostErr := newErr()
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			router.sendError(ctx, bifrostCtx, converter, bifrostErr)
		}
	})
}

func TestSendStreamError_PropagatesProviderStatusCode(t *testing.T) {
	tests := []struct {
		name               string
		statusCode         *int
		isBifrostError     bool
		expectedStatusCode int
	}{
		{
			name:               "provider 400 - Bedrock ValidationException / OpenAI invalid_request_error",
			statusCode:         ptr(400),
			expectedStatusCode: 400,
		},
		{
			name:               "provider 429 - rate limiting (all providers)",
			statusCode:         ptr(429),
			expectedStatusCode: 429,
		},
		{
			name:               "provider 503 - Bedrock ServiceUnavailableException",
			statusCode:         ptr(503),
			expectedStatusCode: 503,
		},
		{
			name:               "provider 529 - Anthropic overloaded_error",
			statusCode:         ptr(529),
			expectedStatusCode: 529,
		},
		{
			// Same ladder as sendError: provider-attributed is 400, internal is 500.
			name:               "nil StatusCode, provider-attributed, defaults to 400",
			statusCode:         nil,
			expectedStatusCode: 400,
		},
		{
			name:               "nil StatusCode, bifrost-internal, defaults to 500",
			statusCode:         nil,
			isBifrostError:     true,
			expectedStatusCode: 500,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			router := newTestGenericRouter()
			ctx := &fasthttp.RequestCtx{}
			bifrostCtx := newTestBifrostContext()

			bifrostErr := &schemas.BifrostError{
				StatusCode:     tt.statusCode,
				IsBifrostError: tt.isBifrostError,
				Error: &schemas.ErrorField{
					Message: "test error",
				},
			}

			config := RouteConfig{
				ErrorConverter: func(ctx *schemas.BifrostContext, err *schemas.BifrostError) interface{} {
					return err
				},
			}

			router.sendStreamError(ctx, bifrostCtx, config, bifrostErr)

			assert.Equal(t, tt.expectedStatusCode, ctx.Response.StatusCode())
			assert.Equal(t, "application/json", string(ctx.Response.Header.ContentType()))

			body := string(ctx.Response.Body())
			assert.True(t, sonic.Valid(ctx.Response.Body()), "response body should be valid JSON, got: %s", body)
			assert.False(t, strings.HasPrefix(body, "data: "), "response should not be SSE format")
		})
	}
}

// TestSendStreamError_OpenAIErrorFormat verifies the response body matches the
// OpenAI error format. OpenAI's ErrorConverter returns *schemas.BifrostError directly,
// which serializes to {"is_bifrost_error":false,"status_code":400,"error":{...}}.
func TestSendStreamError_OpenAIErrorFormat(t *testing.T) {
	router := newTestGenericRouter()
	ctx := &fasthttp.RequestCtx{}
	bifrostCtx := newTestBifrostContext()

	bifrostErr := &schemas.BifrostError{
		IsBifrostError: false,
		StatusCode:     ptr(400),
		Error: &schemas.ErrorField{
			Type:    strPtr("invalid_request_error"),
			Message: "content is empty",
		},
	}

	config := RouteConfig{
		ErrorConverter: func(ctx *schemas.BifrostContext, err *schemas.BifrostError) interface{} {
			return err
		},
	}

	router.sendStreamError(ctx, bifrostCtx, config, bifrostErr)

	assert.Equal(t, 400, ctx.Response.StatusCode())

	// Unmarshal and verify the structure
	var result map[string]interface{}
	err := sonic.Unmarshal(ctx.Response.Body(), &result)
	require.NoError(t, err)

	assert.Contains(t, result, "is_bifrost_error")
	assert.Contains(t, result, "status_code")
	assert.Contains(t, result, "error")
	assert.Equal(t, false, result["is_bifrost_error"])

	errorObj, ok := result["error"].(map[string]interface{})
	require.True(t, ok)
	assert.Equal(t, "invalid_request_error", errorObj["type"])
	assert.Equal(t, "content is empty", errorObj["message"])
}

// TestSendStreamError_AnthropicErrorFormat verifies the response body matches the
// Anthropic error format: {"type":"error","error":{"type":"...","message":"..."}}.
// Critically, it also verifies that the StreamConfig.ErrorConverter (which returns
// raw SSE strings) is NOT used — sendStreamError must use the route-level ErrorConverter.
func TestSendStreamError_AnthropicErrorFormat(t *testing.T) {
	router := newTestGenericRouter()
	ctx := &fasthttp.RequestCtx{}
	bifrostCtx := newTestBifrostContext()

	bifrostErr := &schemas.BifrostError{
		StatusCode: ptr(429),
		Error: &schemas.ErrorField{
			Type:    strPtr("rate_limit_error"),
			Message: "rate limited",
		},
	}

	config := RouteConfig{
		// Route-level: returns JSON-marshallable *AnthropicMessageError
		ErrorConverter: func(ctx *schemas.BifrostContext, err *schemas.BifrostError) interface{} {
			return anthropic.ToAnthropicChatCompletionError(err)
		},
		// Stream-level: returns raw SSE string — should NOT be used by sendStreamError
		StreamConfig: &StreamConfig{
			ErrorConverter: func(ctx *schemas.BifrostContext, err *schemas.BifrostError) interface{} {
				return anthropic.ToAnthropicResponsesStreamError(err)
			},
		},
	}

	router.sendStreamError(ctx, bifrostCtx, config, bifrostErr)

	assert.Equal(t, 429, ctx.Response.StatusCode())
	assert.Equal(t, "application/json", string(ctx.Response.Header.ContentType()))

	body := string(ctx.Response.Body())

	// Must NOT contain SSE markers — that would mean StreamConfig.ErrorConverter was used
	assert.NotContains(t, body, "event: error", "response should not contain SSE event markers")

	// Unmarshal and verify Anthropic error structure
	var result anthropic.AnthropicMessageError
	err := sonic.Unmarshal(ctx.Response.Body(), &result)
	require.NoError(t, err)

	assert.Equal(t, "error", result.Type)
	assert.Equal(t, "rate_limit_error", result.Error.Type)
	assert.Equal(t, "rate limited", result.Error.Message)
}

// TestSendStreamError_BedrockErrorFormat verifies the response body matches the
// Bedrock error format: {"__type":"ValidationException","message":"..."}.
func TestSendStreamError_BedrockErrorFormat(t *testing.T) {
	router := newTestGenericRouter()
	ctx := &fasthttp.RequestCtx{}
	bifrostCtx := newTestBifrostContext()

	bifrostErr := &schemas.BifrostError{
		StatusCode: ptr(400),
		Error: &schemas.ErrorField{
			Code:    strPtr("ValidationException"),
			Message: "validation error",
		},
	}

	config := RouteConfig{
		ErrorConverter: func(ctx *schemas.BifrostContext, err *schemas.BifrostError) interface{} {
			return bedrock.ToBedrockError(err)
		},
	}

	router.sendStreamError(ctx, bifrostCtx, config, bifrostErr)

	assert.Equal(t, 400, ctx.Response.StatusCode())

	// Unmarshal and verify Bedrock error structure
	var result bedrock.BedrockError
	err := sonic.Unmarshal(ctx.Response.Body(), &result)
	require.NoError(t, err)

	assert.Equal(t, "ValidationException", result.Type)
	assert.Equal(t, "validation error", result.Message)
}

// TestSendStreamError_ForwardsProviderHeaders verifies that provider response headers
// stored in the BifrostContext are forwarded to the HTTP response. This ensures
// clients receive provider-specific headers (e.g., x-amzn-requestid for Bedrock,
// x-request-id for Anthropic) even in error scenarios.
func TestSendStreamError_ForwardsProviderHeaders(t *testing.T) {
	router := newTestGenericRouter()
	ctx := &fasthttp.RequestCtx{}
	bifrostCtx := newTestBifrostContext()

	// Set provider response headers on the context. The tracing middleware wrote this gateway's
	// request id before the handler ran; a chained upstream Bifrost's own must not replace it.
	ctx.Response.Header.Set("x-bifrost-request-id", "gateway-req")
	bifrostCtx.SetValue(schemas.BifrostContextKeyProviderResponseHeaders, map[string]string{
		"x-amzn-requestid":     "req-123",
		"x-amzn-errortype":     "ValidationException",
		"X-Bifrost-Request-Id": "upstream-req",
	})

	bifrostErr := &schemas.BifrostError{
		StatusCode: ptr(400),
		Error: &schemas.ErrorField{
			Message: "validation error",
		},
	}

	config := RouteConfig{
		ErrorConverter: func(ctx *schemas.BifrostContext, err *schemas.BifrostError) interface{} {
			return err
		},
	}

	router.sendStreamError(ctx, bifrostCtx, config, bifrostErr)

	assert.Equal(t, 400, ctx.Response.StatusCode())
	assert.Equal(t, "req-123", string(ctx.Response.Header.Peek("x-amzn-requestid")))
	assert.Equal(t, "ValidationException", string(ctx.Response.Header.Peek("x-amzn-errortype")))
	assert.Equal(t, "gateway-req", string(ctx.Response.Header.Peek("x-bifrost-request-id")))
}

// TestTryStreamLargeResponse_AppliesRoutedIdentityHeaders verifies that
// large-response early returns (speech audio, transcription, image bytes)
// carry the routed-identity headers even though they skip the common footer
// in handleNonStreamingRequest that normally emits them.
func TestTryStreamLargeResponse_AppliesRoutedIdentityHeaders(t *testing.T) {
	router := newTestGenericRouter()
	ctx := &fasthttp.RequestCtx{}
	bifrostCtx := newTestBifrostContext()
	bifrostCtx.SetValue(schemas.BifrostContextKeyLargeResponseMode, true)
	bifrostCtx.SetValue(schemas.BifrostContextKeyLargeResponseReader, io.NopCloser(strings.NewReader("audio-bytes")))
	// This branch forwards provider headers after writing the routed identity, so a chained
	// upstream Bifrost's x-bifrost-* headers must not replace it.
	bifrostCtx.SetValue(schemas.BifrostContextKeyProviderResponseHeaders, map[string]string{
		"X-Bifrost-Provider":         "upstream-provider",
		"X-Bifrost-Routing-Info-Key": "upstream-key",
		"X-Request-Id":               "req_upstream",
	})

	extra := schemas.BifrostResponseExtraFields{
		Provider:          schemas.OpenAI,
		ResolvedModelUsed: "tts-1",
		RequestType:       schemas.SpeechRequest,
		RoutingInfo: schemas.RoutingInfo{
			Provider: schemas.OpenAI,
			Model:    "tts-1",
			Key:      "openai-key",
		},
	}

	handled := router.tryStreamLargeResponse(ctx, bifrostCtx, extra)

	require.True(t, handled, "large response mode active — call must handle the response")
	assert.Equal(t, "openai", string(ctx.Response.Header.Peek(lib.HeaderBifrostProvider)))
	assert.Equal(t, "tts-1", string(ctx.Response.Header.Peek(lib.HeaderBifrostResolvedModel)))
	assert.Equal(t, string(schemas.SpeechRequest), string(ctx.Response.Header.Peek(lib.HeaderBifrostRequestType)))
	assert.Equal(t, "openai", string(ctx.Response.Header.Peek(lib.HeaderBifrostRoutingInfoProvider)))
	assert.Equal(t, "tts-1", string(ctx.Response.Header.Peek(lib.HeaderBifrostRoutingInfoModel)))
	assert.Equal(t, "openai-key", string(ctx.Response.Header.Peek(lib.HeaderBifrostRoutingInfoKey)))
	assert.Equal(t, "req_upstream", string(ctx.Response.Header.Peek("x-request-id")))
}

// TestSendHelpers_ExtraFieldsPlacement pins client.extra_fields_placement on the integration
// routes: body mode keeps extra_fields in success and error bodies, headers mode drops it.
func TestSendHelpers_ExtraFieldsPlacement(t *testing.T) {
	router := newTestGenericRouter()
	converter := func(_ *schemas.BifrostContext, err *schemas.BifrostError) interface{} {
		return err
	}
	resp := &schemas.BifrostChatResponse{
		ID:          "chatcmpl-1",
		ExtraFields: schemas.BifrostResponseExtraFields{RequestType: schemas.ChatCompletionRequest, Provider: schemas.OpenAI},
	}
	newErr := func() *schemas.BifrostError {
		return &schemas.BifrostError{
			StatusCode:  ptr(fasthttp.StatusBadRequest),
			Error:       &schemas.ErrorField{Message: "bad"},
			ExtraFields: schemas.BifrostErrorExtraFields{Provider: schemas.OpenAI},
		}
	}

	for _, inHeaders := range []bool{false, true} {
		newCtx := func() *fasthttp.RequestCtx {
			ctx := &fasthttp.RequestCtx{}
			if inHeaders {
				ctx.SetUserValue(lib.FastHTTPUserValueExtraFieldsInHeaders, true)
			}
			return ctx
		}

		success := newCtx()
		router.sendSuccess(success, newTestBifrostContext(), converter, resp, nil)
		assert.Contains(t, string(success.Response.Body()), `"id":"chatcmpl-1"`)
		assert.Equal(t, !inHeaders, strings.Contains(string(success.Response.Body()), `"extra_fields"`), "success headers=%v", inHeaders)

		errCtx := newCtx()
		router.sendError(errCtx, newTestBifrostContext(), converter, newErr())
		assert.Equal(t, !inHeaders, strings.Contains(string(errCtx.Response.Body()), `"extra_fields"`), "error headers=%v", inHeaders)

		streamErrCtx := newCtx()
		router.sendStreamError(streamErrCtx, newTestBifrostContext(), RouteConfig{ErrorConverter: converter}, newErr())
		assert.Equal(t, !inHeaders, strings.Contains(string(streamErrCtx.Response.Body()), `"extra_fields"`), "stream error headers=%v", inHeaders)
		assert.Equal(t, "openai", string(streamErrCtx.Response.Header.Peek(lib.HeaderBifrostProvider)))
	}
}

// TestSyntheticErrorsDropEncodingWithoutMutatingContext keeps synthetic JSON errors unlabeled.
func TestSyntheticErrorsDropEncodingWithoutMutatingContext(t *testing.T) {
	for _, streaming := range []bool{false, true} {
		t.Run(fmt.Sprint(streaming), func(t *testing.T) {
			for _, name := range []string{"Content-Encoding", "content-encoding"} {
				ctx := &fasthttp.RequestCtx{}
				bfCtx := newTestBifrostContext()
				headers := map[string]string{name: "gzip", "X-Request-ID": "upstream", "x-bifrost-provider": "untrusted"}
				bfCtx.SetValue(schemas.BifrostContextKeyProviderResponseHeaders, headers)
				converter := func(_ *schemas.BifrostContext, err *schemas.BifrostError) interface{} { return err }
				bifrostErr := &schemas.BifrostError{StatusCode: ptr(502), Error: &schemas.ErrorField{Message: "read failed"}}
				router := newTestGenericRouter()
				if streaming {
					router.sendStreamError(ctx, bfCtx, RouteConfig{ErrorConverter: converter}, bifrostErr)
				} else {
					router.sendError(ctx, bfCtx, converter, bifrostErr)
				}
				assert.Empty(t, ctx.Response.Header.ContentEncoding())
				assert.Equal(t, 502, ctx.Response.StatusCode())
				assert.True(t, sonic.Valid(ctx.Response.Body()))
				assert.Equal(t, "upstream", string(ctx.Response.Header.Peek("X-Request-ID")))
				assert.NotEqual(t, "untrusted", string(ctx.Response.Header.Peek("x-bifrost-provider")))
				assert.Equal(t, "gzip", headers[name], "raw SDK header context must not change")
			}
		})
	}
}
