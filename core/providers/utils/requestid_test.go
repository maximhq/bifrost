package utils

import (
	"maps"
	"strings"
	"testing"

	"github.com/bytedance/sonic"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/valyala/fasthttp"
)

// The provider's own request IDs ride on the error keyed by lowercase header name, whatever case
// the upstream sent them in; other headers are not request IDs.
func TestApplyProviderRequestIDs(t *testing.T) {
	cases := []struct {
		name    string
		headers map[string]string
		want    map[string]string
	}{
		{"anthropic", map[string]string{"request-id": "req_011abc"}, map[string]string{"request-id": "req_011abc"}},
		{"claude on azure foundry", map[string]string{"Request-Id": "req_011abc", "Apim-Request-Id": "4f1c-apim", "X-Ms-Region": "East US 2"},
			map[string]string{"request-id": "req_011abc", "apim-request-id": "4f1c-apim"}},
		{"openai", map[string]string{"x-request-id": "req_9f2"}, map[string]string{"x-request-id": "req_9f2"}},
		{"bedrock", map[string]string{"X-Amzn-RequestId": "1b7e-aws"}, map[string]string{"x-amzn-requestid": "1b7e-aws"}},
		{"no request id", map[string]string{"x-ratelimit-remaining-requests": "0"}, nil},
		{"empty value", map[string]string{"request-id": ""}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var headers fasthttp.ResponseHeader
			for k, v := range tc.headers {
				headers.Set(k, v)
			}
			bifrostErr := &schemas.BifrostError{}
			ApplyProviderRequestIDs(bifrostErr, &headers)
			got := bifrostErr.ExtraFields.ProviderRequestIDs
			if !maps.Equal(got, tc.want) || (tc.want == nil && got != nil) {
				t.Errorf("ProviderRequestIDs = %v, want %v", got, tc.want)
			}
		})
	}
	ApplyProviderRequestIDs(nil, &fasthttp.ResponseHeader{})
}

// Logs name the IDs in header order, so a line reads the same for every request.
func TestFormatProviderRequestIDs(t *testing.T) {
	ids := map[string]string{"x-amzn-requestid": "1b7e", "apim-request-id": "4f1c", "request-id": "req_1", "x-request-id": "req_2"}
	if got, want := FormatProviderRequestIDs(ids), "upstream request-id=req_1 x-request-id=req_2 apim-request-id=4f1c x-amzn-requestid=1b7e"; got != want {
		t.Errorf("FormatProviderRequestIDs = %q, want %q", got, want)
	}
	if got := FormatProviderRequestIDs(nil); got != "" {
		t.Errorf("FormatProviderRequestIDs(nil) = %q, want empty", got)
	}
}

// Every error the shared handler builds carries the IDs, whatever shape the body took, and they
// stay out of the error's JSON so no client sees a new field.
func TestHandleProviderAPIError_ProviderRequestIDs(t *testing.T) {
	bodies := map[string]string{
		"json":  `{"type":"error","error":{"type":"invalid_request_error","message":"Content that preceded this block when it was created is missing from this request"}}`,
		"empty": ``,
		"html":  `<html><body>Bad Request</body></html>`,
		"text":  `bad request`,
		"gzip":  "invalid gzip header",
	}
	want := map[string]string{"request-id": "req_011abc", "apim-request-id": "4f1c-apim"}
	for name, body := range bodies {
		t.Run(name, func(t *testing.T) {
			resp := fasthttp.AcquireResponse()
			defer fasthttp.ReleaseResponse(resp)
			resp.SetStatusCode(fasthttp.StatusBadRequest)
			resp.Header.Set("request-id", "req_011abc")
			resp.Header.Set("apim-request-id", "4f1c-apim")
			if name == "html" {
				resp.Header.Set("Content-Type", "text/html")
			}
			if name == "gzip" {
				resp.Header.Set("Content-Encoding", "gzip")
				resp.SetBodyStream(strings.NewReader(body), -1)
			} else {
				resp.SetBody([]byte(body))
			}
			var target map[string]any
			bifrostErr := HandleProviderAPIError(resp, &target)
			if bifrostErr == nil {
				t.Fatal("missing provider error")
			}
			if !maps.Equal(bifrostErr.ExtraFields.ProviderRequestIDs, want) {
				t.Fatalf("ProviderRequestIDs = %v, want %v", bifrostErr.ExtraFields.ProviderRequestIDs, want)
			}
			b, err := sonic.Marshal(bifrostErr)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(b), "req_011abc") {
				t.Errorf("the error's JSON carries the request ID: %s", b)
			}
		})
	}
}
