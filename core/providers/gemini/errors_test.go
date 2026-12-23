package gemini

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/valyala/fasthttp"
)

// TestParseGeminiError_SingleObjectPopulatesStatusType verifies the Gemini
// status (e.g. RESOURCE_EXHAUSTED) is surfaced on error.type when the body is a
// single {"error":{...}} object.
func TestParseGeminiError_SingleObjectPopulatesStatusType(t *testing.T) {
	var resp fasthttp.Response
	resp.SetStatusCode(fasthttp.StatusTooManyRequests)
	resp.SetBodyString(`{"error":{"code":429,"message":"Quota exceeded","status":"RESOURCE_EXHAUSTED"}}`)

	bifrostErr := parseGeminiError(&resp)

	if bifrostErr == nil || bifrostErr.Error == nil {
		t.Fatal("expected non-nil error response")
	}
	if bifrostErr.Error.Type == nil || *bifrostErr.Error.Type != "RESOURCE_EXHAUSTED" {
		t.Fatalf("expected error.type RESOURCE_EXHAUSTED, got %v", bifrostErr.Error.Type)
	}
}

// TestParseGeminiError_ArrayPopulatesStatusType verifies the status is surfaced
// on error.type when the body is an array of errors.
func TestParseGeminiError_ArrayPopulatesStatusType(t *testing.T) {
	var resp fasthttp.Response
	resp.SetStatusCode(fasthttp.StatusBadRequest)
	resp.SetBodyString(`[{"error":{"code":400,"message":"bad request","status":"INVALID_ARGUMENT"}}]`)

	bifrostErr := parseGeminiError(&resp)

	if bifrostErr == nil || bifrostErr.Error == nil {
		t.Fatal("expected non-nil error response")
	}
	if bifrostErr.Error.Type == nil || *bifrostErr.Error.Type != "INVALID_ARGUMENT" {
		t.Fatalf("expected error.type INVALID_ARGUMENT, got %v", bifrostErr.Error.Type)
	}
}

// TestParseGeminiError_RoundTripToGeminiError is the regression test for the
// broken passthrough: ToGeminiError reconstructs the status field from
// error.type, so the round trip must preserve the Gemini status rather than
// returning an empty status.
func TestParseGeminiError_RoundTripToGeminiError(t *testing.T) {
	var resp fasthttp.Response
	resp.SetStatusCode(fasthttp.StatusTooManyRequests)
	resp.SetBodyString(`{"error":{"code":429,"message":"Quota exceeded","status":"RESOURCE_EXHAUSTED"}}`)

	bifrostErr := parseGeminiError(&resp)
	geminiErr := ToGeminiError(bifrostErr)

	if geminiErr == nil || geminiErr.Error == nil {
		t.Fatal("expected non-nil gemini error")
	}
	if geminiErr.Error.Status != "RESOURCE_EXHAUSTED" {
		t.Fatalf("expected status RESOURCE_EXHAUSTED to survive round trip, got %q", geminiErr.Error.Status)
	}
}

// TestProcessGeminiStreamChunk_MidStreamError verifies that an error payload
// delivered inside an HTTP 200 stream body (e.g. Vertex aborting with a
// pretty-printed 429 on quota exhaustion) is surfaced as a typed error that
// preserves the upstream code, status, and message.
func TestProcessGeminiStreamChunk_MidStreamError(t *testing.T) {
	chunk := "{\n" +
		"  \"error\": {\n" +
		"    \"code\": 429,\n" +
		"    \"message\": \"Resource exhausted. Please try again later.\",\n" +
		"    \"status\": \"RESOURCE_EXHAUSTED\"\n" +
		"  }\n" +
		"}"

	resp, err := processGeminiStreamChunk([]byte(chunk))
	if resp != nil {
		t.Fatal("expected nil response for error chunk")
	}
	apiErr, ok := err.(*GeminiStreamAPIError)
	if !ok {
		t.Fatalf("expected *GeminiStreamAPIError, got %T: %v", err, err)
	}
	if apiErr.Err.Code != 429 {
		t.Errorf("expected code 429, got %d", apiErr.Err.Code)
	}
	if apiErr.Err.Status != "RESOURCE_EXHAUSTED" {
		t.Errorf("expected status RESOURCE_EXHAUSTED, got %q", apiErr.Err.Status)
	}
	if apiErr.Err.Message != "Resource exhausted. Please try again later." {
		t.Errorf("unexpected message: %q", apiErr.Err.Message)
	}
}

// TestParseGeminiError_RetryInfo verifies a google.rpc.RetryInfo detail becomes the
// retry hint for both body shapes, and wins over a Retry-After header.
func TestParseGeminiError_RetryInfo(t *testing.T) {
	body := `{"error":{"code":429,"message":"You exceeded your current quota.","status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.QuotaFailure","violations":[{"quotaId":"GenerateRequestsPerDayPerProjectPerModel-FreeTier"}]},{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"39.844676573s"}]}}`
	cases := []struct {
		name       string
		body       string
		retryAfter string
		want       int64
	}{
		{name: "object body", body: body, want: 39844},
		{name: "array body", body: "[" + body + "]", want: 39844},
		{name: "retry info beats the header", body: body, retryAfter: "5", want: 39844},
		{name: "header without retry info", body: `{"error":{"code":429,"message":"Quota exceeded","status":"RESOURCE_EXHAUSTED"}}`, retryAfter: "5", want: 5000},
		{name: "no hint", body: `{"error":{"code":400,"message":"bad request","status":"INVALID_ARGUMENT","details":[{"@type":"type.googleapis.com/google.rpc.BadRequest"}]}}`},
		// The RetryInfo path is clamped like the header path, which is the [1000, 300000]
		// range the OpenAPI schema declares for retry_after_ms.
		{name: "retry info below the floor clamps up to 1000", body: strings.Replace(body, "39.844676573s", "0.5s", 1), want: 1000},
		{name: "retry info above the ceiling clamps down to 300000", body: strings.Replace(body, "39.844676573s", "24h", 1), want: 300000},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var resp fasthttp.Response
			resp.SetStatusCode(fasthttp.StatusTooManyRequests)
			if tc.retryAfter != "" {
				resp.Header.Set("Retry-After", tc.retryAfter)
			}
			resp.SetBodyString(tc.body)

			if got := parseGeminiError(&resp).ExtraFields.RetryAfter; got != tc.want {
				t.Errorf("expected RetryAfter %d, got %d", tc.want, got)
			}
		})
	}
}

// TestToGeminiStreamBifrostError_RetryInfo verifies a mid-stream error event keeps
// the RetryInfo delay it carries as the retry hint.
func TestToGeminiStreamBifrostError_RetryInfo(t *testing.T) {
	_, err := processGeminiStreamChunk([]byte(`{"error":{"code":429,"message":"Resource exhausted.","status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"39s"}]}}`))
	bifrostErr := toGeminiStreamBifrostError(err)
	if bifrostErr.StatusCode == nil || *bifrostErr.StatusCode != 429 {
		t.Fatalf("expected status 429, got %v", bifrostErr.StatusCode)
	}
	if bifrostErr.ExtraFields.RetryAfter != 39000 {
		t.Errorf("expected RetryAfter 39000, got %d", bifrostErr.ExtraFields.RetryAfter)
	}

	_, err = processGeminiStreamChunk([]byte(`{"error":{"code":429,"message":"Resource exhausted.","status":"RESOURCE_EXHAUSTED"}}`))
	if got := toGeminiStreamBifrostError(err).ExtraFields.RetryAfter; got != 0 {
		t.Errorf("expected no RetryAfter without RetryInfo, got %d", got)
	}
}

// A typed error whose payload omitted "code" stores Code's int zero value, which is
// indistinguishable from a real status. Normalization still answers 502 to the caller,
// but ClassifyFailure reads the raw 0 and never retries, so the zero must be replaced.
func TestToGeminiStreamBifrostError_ZeroCodeGetsGatewayStatus(t *testing.T) {
	_, err := processGeminiStreamChunk([]byte(`{"error":{"message":"Resource exhausted."}}`))
	bifrostErr := toGeminiStreamBifrostError(err)
	if bifrostErr.StatusCode == nil {
		t.Fatal("StatusCode is nil, want 502")
	}
	if *bifrostErr.StatusCode != fasthttp.StatusBadGateway {
		t.Fatalf("StatusCode = %d, want %d", *bifrostErr.StatusCode, fasthttp.StatusBadGateway)
	}
}

// A stream error whose payload does not parse as a typed API error carries no status.
// Left nil it reached metrics as a caller 400 and the retry loop could not classify it.
func TestToGeminiStreamBifrostError_UnparsedPayloadGetsGatewayStatus(t *testing.T) {
	err := toGeminiStreamBifrostError(errors.New("malformed stream payload"))
	if err.StatusCode == nil {
		t.Fatal("StatusCode is nil, want 502")
	}
	if *err.StatusCode != fasthttp.StatusBadGateway {
		t.Fatalf("StatusCode = %d, want %d", *err.StatusCode, fasthttp.StatusBadGateway)
	}
}

// TestParseGeminiDecisionError pins the decisions endpoint's errors: a safety
// block, whose code is a reason string, keeps that reason as the error's code
// and its message and status, and any other error, in Google's usual shape
// with a numeric code, reads exactly as parseGeminiError reads it.
func TestParseGeminiDecisionError(t *testing.T) {
	var blocked fasthttp.Response
	blocked.SetStatusCode(fasthttp.StatusBadRequest)
	blocked.SetBodyString(`{"error":{"code":"safety","message":"Request blocked due to safety violations (harmful content). Please modify your input and retry."}}`)
	bifrostErr := parseGeminiDecisionError(&blocked)
	if bifrostErr == nil || bifrostErr.Error == nil || bifrostErr.Error.Code == nil || *bifrostErr.Error.Code != "safety" {
		t.Fatalf("code = %+v, want safety", bifrostErr)
	}
	if !strings.HasPrefix(bifrostErr.Error.Message, "Request blocked due to safety violations") {
		t.Fatalf("message = %q", bifrostErr.Error.Message)
	}
	if bifrostErr.StatusCode == nil || *bifrostErr.StatusCode != fasthttp.StatusBadRequest {
		t.Fatalf("status = %v, want 400", bifrostErr.StatusCode)
	}

	var notFound fasthttp.Response
	notFound.SetStatusCode(fasthttp.StatusNotFound)
	notFound.SetBodyString(`{"error":{"code":"not_found","message":"Model gemini-3-flash is not supported by the Decisions API."}}`)
	bifrostErr = parseGeminiDecisionError(&notFound)
	if bifrostErr.Error == nil || bifrostErr.Error.Code == nil || *bifrostErr.Error.Code != "not_found" {
		t.Fatalf("code = %+v, want not_found", bifrostErr.Error)
	}
	if bifrostErr.StatusCode == nil || *bifrostErr.StatusCode != fasthttp.StatusNotFound {
		t.Fatalf("status = %v, want 404", bifrostErr.StatusCode)
	}

	var quota fasthttp.Response
	quota.SetStatusCode(fasthttp.StatusTooManyRequests)
	quota.SetBodyString(`{"error":{"code":429,"message":"Quota exceeded","status":"RESOURCE_EXHAUSTED"}}`)
	bifrostErr = parseGeminiDecisionError(&quota)
	if bifrostErr.Error.Code == nil || *bifrostErr.Error.Code != "429" || bifrostErr.Error.Type == nil || *bifrostErr.Error.Type != "RESOURCE_EXHAUSTED" {
		t.Fatalf("a usual Google error must read as parseGeminiError reads it, got %+v", bifrostErr.Error)
	}
}

// geminiSSEServer serves events as one SSE stream.
func geminiSSEServer(t *testing.T, events ...string) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		for _, event := range events {
			_, _ = io.WriteString(w, "data: "+event+"\n\n")
		}
	}))
	t.Cleanup(server.Close)
	return server
}

// runGeminiChatStream streams from server and returns the text of the chunks the
// caller received, the terminal errors the caller received and the errors the
// post-hooks saw.
func runGeminiChatStream(t *testing.T, server *httptest.Server) (content string, clientErrs, hookErrs []*schemas.BifrostError) {
	t.Helper()
	var mu sync.Mutex
	postHook := func(_ *schemas.BifrostContext, result *schemas.BifrostResponse, err *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
		if err != nil {
			mu.Lock()
			hookErrs = append(hookErrs, err)
			mu.Unlock()
		}
		return result, err
	}
	ctx, cancel := schemas.NewBifrostContextWithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	stream, bifrostErr := HandleGeminiChatCompletionStream(ctx, &fasthttp.Client{}, server.URL, []byte(`{}`), map[string]string{}, nil, 30, false, false, schemas.Gemini, "gemini-2.5-pro", postHook, nil, testNoopLogger{}, func(context.Context) {})
	if bifrostErr != nil {
		t.Fatalf("stream did not start: %+v", bifrostErr.Error)
	}
	var text strings.Builder
	for chunk := range stream {
		if chunk.BifrostError != nil {
			clientErrs = append(clientErrs, chunk.BifrostError)
		}
		if r := chunk.BifrostChatResponse; r != nil {
			for _, c := range r.Choices {
				if c.ChatStreamResponseChoice != nil && c.ChatStreamResponseChoice.Delta != nil && c.ChatStreamResponseChoice.Delta.Content != nil {
					text.WriteString(*c.ChatStreamResponseChoice.Delta.Content)
				}
			}
		}
	}
	mu.Lock()
	defer mu.Unlock()
	return text.String(), clientErrs, hookErrs
}

// TestGeminiStreamTellsAPIErrorsFromDecodeFailuresByType: a chunk that fails to
// decode is never taken for an upstream API error, even when its text holds the
// words "gemini api error": it is skipped, so the stream goes on to its next frame
// and neither the caller nor the post-hooks see an error or its payload; an
// upstream error chunk, structured or not, still ends the stream as an API error.
func TestGeminiStreamTellsAPIErrorsFromDecodeFailuresByType(t *testing.T) {
	const marker = "zq82"
	final := `{"candidates":[{"content":{"parts":[{"text":"ok"}],"role":"model"},"finishReason":"STOP"}]}`
	content, clientErrs, hookErrs := runGeminiChatStream(t, geminiSSEServer(t, `{"c": gemini api error `+marker+`}`, final))
	for _, errs := range [][]*schemas.BifrostError{clientErrs, hookErrs} {
		for _, err := range errs {
			if strings.Contains(err.Error.Message, marker) || (err.Error.Error != nil && strings.Contains(err.Error.Error.Error(), marker)) {
				t.Fatalf("an error reached the caller or the post-hooks with the chunk's payload: %+v", err.Error)
			}
		}
	}
	if len(clientErrs) != 0 || len(hookErrs) != 0 {
		t.Errorf("the undecodable chunk ended the stream: %d errors to the caller, %d to the post-hooks", len(clientErrs), len(hookErrs))
	}
	if !strings.Contains(content, "ok") {
		t.Errorf("the frame after the undecodable chunk was not delivered: content %q", content)
	}

	_, clientErrs, _ = runGeminiChatStream(t, geminiSSEServer(t, `{"error":"quota exhausted"}`))
	if len(clientErrs) == 0 {
		t.Fatal("an unstructured upstream error chunk did not end the stream")
	}
	if got := clientErrs[0]; got.Type == nil || *got.Type != "gemini_api_error" || !strings.Contains(got.Error.Message, "quota exhausted") {
		t.Errorf("unstructured upstream error = %+v, want a gemini_api_error naming it", got.Error)
	}
}
