package openai

import (
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/valyala/fasthttp"
)

func TestResponsesStreamError_NormalizesAzureShapeAndEmptyDetails(t *testing.T) {
	cases := []struct {
		wire, wantMessage string
	}{
		{`{"type":"error","error":{"type":"too_many_requests","code":"no_capacity","message":"capacity"}}`, "capacity"},
		{`{"type":"response.failed","response":{"error":{"code":"context_length_exceeded","message":"input is too large"}}}`, "input is too large"},
		{`{"type":"error","error":{}}`, "provider stream error (error)"},
	}
	for _, tc := range cases {
		var response schemas.BifrostResponsesStreamResponse
		if err := schemas.Unmarshal([]byte(tc.wire), &response); err != nil {
			t.Fatalf("unmarshal stream error: %v", err)
		}
		got := responsesStreamError(&response)
		if got == nil || got.Error == nil || got.Error.Message != tc.wantMessage {
			t.Fatalf("normalized error = %v, want message %q", got, tc.wantMessage)
		}
	}
}

func TestParseOpenAIError_FallbackMessageWhenProviderBodyIsNonOpenAIShape(t *testing.T) {
	var resp fasthttp.Response
	resp.SetStatusCode(fasthttp.StatusUnprocessableEntity)
	resp.SetBodyString(`{"detail":[{"loc":["body","messages",0,"role"],"msg":"value is not a valid enumeration member"}]}`)

	errResp := ParseOpenAIError(&resp)
	if errResp == nil || errResp.Error == nil {
		t.Fatal("expected non-nil error response")
	}
	if errResp.Error.Message == "" {
		t.Fatal("expected non-empty error message")
	}
	if errResp.Error.Message != "provider API error (status 422)" {
		t.Fatalf("expected fallback message, got %q", errResp.Error.Message)
	}
}

func TestParseOpenAIError_PreservesProviderMessageWhenPresent(t *testing.T) {
	var resp fasthttp.Response
	resp.SetStatusCode(fasthttp.StatusUnprocessableEntity)
	resp.SetBodyString(`{"error":{"message":"unsupported role: developer","type":"invalid_request_error","param":"messages.0.role","code":"invalid_value"}}`)

	errResp := ParseOpenAIError(&resp)
	if errResp == nil || errResp.Error == nil {
		t.Fatal("expected non-nil error response")
	}
	if errResp.Error.Message != "unsupported role: developer" {
		t.Fatalf("expected provider message, got %q", errResp.Error.Message)
	}
}

func TestParseOpenAIError_PreservesFastAPIStringDetail(t *testing.T) {
	var resp fasthttp.Response
	resp.SetStatusCode(fasthttp.StatusBadRequest)
	const wantDetail = `Error: 400 - Bad Request - {"object":"error","message":"context length exceeded"}`
	resp.SetBodyString(`{"detail":"Error: 400 - Bad Request - {\"object\":\"error\",\"message\":\"context length exceeded\"}"}`)

	errResp := ParseOpenAIError(&resp)
	if errResp == nil || errResp.Error == nil {
		t.Fatal("expected non-nil error response")
	}
	if errResp.Error.Message != wantDetail {
		t.Fatalf("expected detail message %q, got %q", wantDetail, errResp.Error.Message)
	}
}

func TestParseOpenAIError_PreservesFastAPIDetailWhenNestedMessageIsWhitespace(t *testing.T) {
	var resp fasthttp.Response
	resp.SetStatusCode(fasthttp.StatusBadRequest)
	resp.SetBodyString(`{"detail":"request too large","error":{"message":"   "}}`)

	errResp := ParseOpenAIError(&resp)
	if errResp == nil || errResp.Error == nil {
		t.Fatal("expected non-nil error response")
	}
	expected := "request too large"
	if errResp.Error.Message != expected {
		t.Fatalf("expected detail message %q, got %q", expected, errResp.Error.Message)
	}
}

var benchParseOpenAIErrorSink *schemas.BifrostError

func BenchmarkParseOpenAIError(b *testing.B) {
	cases := []struct {
		name string
		body string
	}{
		{
			name: "nested_message",
			body: `{"error":{"message":"invalid api key","type":"invalid_request_error"}}`,
		},
		{
			name: "blank_nested_message_with_detail",
			body: `{"detail":"request too large","error":{"message":"   "}}`,
		},
		{
			name: "flat_detail",
			body: `{"detail":"context length exceeded"}`,
		},
	}

	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			var resp fasthttp.Response
			resp.SetStatusCode(fasthttp.StatusBadRequest)
			resp.SetBodyString(tc.body)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				benchParseOpenAIErrorSink = ParseOpenAIError(&resp)
			}
		})
	}
}

func TestParseOpenAIError_FallbackMessageWhenBodyIsEmpty(t *testing.T) {
	var resp fasthttp.Response
	resp.SetStatusCode(fasthttp.StatusBadRequest)
	resp.SetBody(nil)

	errResp := ParseOpenAIError(&resp)
	if errResp == nil || errResp.Error == nil {
		t.Fatal("expected non-nil error response")
	}
	// HandleProviderAPIError returns ErrProviderResponseEmpty with HTTP status for empty bodies.
	expectedMsg := schemas.ErrProviderResponseEmpty + " (HTTP 400)"
	if errResp.Error.Message != expectedMsg {
		t.Fatalf("expected %q, got %q", expectedMsg, errResp.Error.Message)
	}
}

func TestParseOpenAIError_WhitespaceProviderMessageFallsBack(t *testing.T) {
	var resp fasthttp.Response
	resp.SetStatusCode(fasthttp.StatusBadRequest)
	resp.SetBodyString(`{"error":{"message":"   ","type":"invalid_request_error"}}`)

	errResp := ParseOpenAIError(&resp)
	if errResp == nil || errResp.Error == nil {
		t.Fatal("expected non-nil error response")
	}
	if errResp.Error.Message != "provider API error (status 400)" {
		t.Fatalf("expected fallback message, got %q", errResp.Error.Message)
	}
}

func TestParseOpenAIError_DefaultStatusCodeFallsBackWithStatusNumber(t *testing.T) {
	var resp fasthttp.Response
	// fasthttp defaults zero-value response status code to 200.
	resp.SetBodyString(`{"error":{"message":""}}`)

	errResp := ParseOpenAIError(&resp)
	if errResp == nil || errResp.Error == nil {
		t.Fatal("expected non-nil error response")
	}
	if errResp.Error.Message != "provider API error (status 200)" {
		t.Fatalf("expected fallback message with default status, got %q", errResp.Error.Message)
	}
}

// An SSE error rides a committed HTTP 200, so the error carries no status of its
// own. Left nil it reaches metrics as a caller 400 and ClassifyFailure has nothing
// to act on.
func TestResponsesStreamError_CarriesGatewayStatus(t *testing.T) {
	cases := []struct {
		name, wire string
		want       int
	}{
		{
			"overload with no recognizable signal defaults to 502",
			`{"type":"response.failed","response":{"error":{"code":"server_error","message":"Our servers are currently overloaded. Please try again later."}}}`,
			fasthttp.StatusBadGateway,
		},
		{
			"empty error object still gets a status",
			`{"type":"error","error":{}}`,
			fasthttp.StatusBadGateway,
		},
		{
			// 502 would read as transient and retry the same key instead of rotating.
			"rate limit by type keeps its 429",
			`{"type":"error","error":{"type":"too_many_requests","code":"no_capacity","message":"capacity"}}`,
			fasthttp.StatusTooManyRequests,
		},
		{
			"quota by code keeps its 429",
			`{"type":"error","error":{"code":"insufficient_quota","message":"quota"}}`,
			fasthttp.StatusTooManyRequests,
		},
		{
			// 502 would retry a request that can never succeed.
			"context length is a caller fault",
			`{"type":"response.failed","response":{"error":{"code":"context_length_exceeded","message":"input is too large"}}}`,
			fasthttp.StatusBadRequest,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var response schemas.BifrostResponsesStreamResponse
			if err := schemas.Unmarshal([]byte(tc.wire), &response); err != nil {
				t.Fatalf("unmarshal stream error: %v", err)
			}
			got := responsesStreamError(&response)
			if got.StatusCode == nil {
				t.Fatalf("StatusCode is nil, want %d", tc.want)
			}
			if *got.StatusCode != tc.want {
				t.Fatalf("StatusCode = %d, want %d", *got.StatusCode, tc.want)
			}
			// The status is what makes this reach 5xx dashboards rather than 400.
			if got.EffectiveHTTPStatus() != tc.want {
				t.Fatalf("EffectiveHTTPStatus() = %d, want %d", got.EffectiveHTTPStatus(), tc.want)
			}
		})
	}
}

// The chat, text, speech, transcription and image streaming paths unmarshal the SSE
// error body straight into a BifrostError. OpenAI's body has no status_code field, so
// every one of them used to resolve to a caller 400 with nothing for ClassifyFailure
// to act on.
func TestApplyStreamErrorStatus(t *testing.T) {
	cases := []struct {
		name, wire string
		want       int
	}{
		{
			"overload gets the gateway default",
			`{"error":{"message":"Our servers are currently overloaded. Please try again later.","type":"server_error"}}`,
			fasthttp.StatusBadGateway,
		},
		{
			"rate limit keeps its 429",
			`{"error":{"message":"Rate limit reached","type":"rate_limit_error","code":"rate_limit_exceeded"}}`,
			fasthttp.StatusTooManyRequests,
		},
		{
			"context length is a caller fault",
			`{"error":{"message":"too long","code":"context_length_exceeded"}}`,
			fasthttp.StatusBadRequest,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var bifrostErr schemas.BifrostError
			if err := schemas.Unmarshal([]byte(tc.wire), &bifrostErr); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if bifrostErr.StatusCode != nil {
				t.Fatalf("precondition: the wire body should carry no status, got %d", *bifrostErr.StatusCode)
			}
			applyStreamErrorStatus(&bifrostErr)
			if bifrostErr.StatusCode == nil || *bifrostErr.StatusCode != tc.want {
				t.Fatalf("StatusCode = %v, want %d", bifrostErr.StatusCode, tc.want)
			}
		})
	}
}

// An upstream status already on the error must not be overwritten.
func TestApplyStreamErrorStatus_PreservesExistingStatus(t *testing.T) {
	bifrostErr := &schemas.BifrostError{StatusCode: schemas.Ptr(429), Error: &schemas.ErrorField{Message: "x"}}
	applyStreamErrorStatus(bifrostErr)
	if *bifrostErr.StatusCode != 429 {
		t.Fatalf("StatusCode = %d, want 429 preserved", *bifrostErr.StatusCode)
	}
}
