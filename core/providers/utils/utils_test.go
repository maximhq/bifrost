package utils

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bytedance/sonic"
	"github.com/cespare/xxhash/v2"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/tidwall/gjson"
	"github.com/valyala/fasthttp"
)

func TestRewriteJSONModelValue(t *testing.T) {
	in := []byte(`{"model":"openai/gpt-5","messages":[{"role":"user","content":"x"}]}`)
	out, changed := rewriteJSONModelValue(in, "openai/gpt-5", "gpt-5")
	if !changed {
		t.Fatal("expected model rewrite to occur")
	}
	if strings.Contains(string(out), `"model":"openai/gpt-5"`) {
		t.Fatalf("expected prefixed model to be removed, got: %s", string(out))
	}
	if !strings.Contains(string(out), `"model":"gpt-5"`) {
		t.Fatalf("expected rewritten model, got: %s", string(out))
	}
}

func TestApplyLargePayloadRequestBodyWithModelNormalization(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	payload := `{"model":"openai/gpt-5","messages":[{"role":"user","content":"hello"}]}`
	ctx.SetValue(schemas.BifrostContextKeyLargePayloadMode, true)
	ctx.SetValue(
		schemas.BifrostContextKeyLargePayloadReader,
		strings.NewReader(payload),
	)
	ctx.SetValue(schemas.BifrostContextKeyLargePayloadContentLength, len(payload))
	ctx.SetValue(schemas.BifrostContextKeyLargePayloadContentType, "application/json")
	ctx.SetValue(schemas.BifrostContextKeyLargePayloadMetadata, &schemas.LargePayloadMetadata{
		Model: "openai/gpt-5",
	})

	req := &fasthttp.Request{}
	if !ApplyLargePayloadRequestBodyWithModelNormalization(ctx, req, schemas.OpenAI) {
		t.Fatal("expected large payload body to be applied")
	}

	body := string(req.Body())
	if strings.Contains(body, "openai/gpt-5") {
		t.Fatalf("expected rewritten model in body, got: %s", body)
	}
	if !strings.Contains(body, `"model":"gpt-5"`) {
		t.Fatalf("expected normalized model in body, got: %s", body)
	}
}

// TestHandleProviderAPIError_RawResponseIncluded verifies that HandleProviderAPIError
// always includes the raw response body in BifrostError.ExtraFields.RawResponse
func TestHandleProviderAPIError_RawResponseIncluded(t *testing.T) {
	tests := []struct {
		name        string
		statusCode  int
		body        []byte
		contentType string
		description string
	}{
		{
			name:        "Decode failure",
			statusCode:  500,
			body:        []byte{0xFF, 0xFE}, // Invalid gzip-compressed data
			contentType: "application/json",
			description: "Should include raw response when decode fails",
		},
		{
			name:        "Empty response",
			statusCode:  502,
			body:        []byte(""),
			contentType: "application/json",
			description: "Should include empty raw response",
		},
		{
			name:        "Valid JSON error",
			statusCode:  400,
			body:        []byte(`{"error": {"message": "Invalid API key"}}`),
			contentType: "application/json",
			description: "Should include raw response for valid JSON",
		},
		{
			name:        "HTML error response",
			statusCode:  503,
			body:        []byte(`<html><body><h1>Service Unavailable</h1></body></html>`),
			contentType: "text/html",
			description: "Should include raw response for HTML errors",
		},
		{
			name:        "Unparseable non-HTML response",
			statusCode:  400,
			body:        []byte(`This is not JSON or HTML`),
			contentType: "text/plain",
			description: "Should include raw response for unparseable content",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp := &fasthttp.Response{}
			resp.SetStatusCode(tt.statusCode)
			resp.Header.Set("Content-Type", tt.contentType)
			// Set Content-Encoding: gzip for decode failure test to trigger BodyGunzip() error
			if tt.name == "Decode failure" {
				resp.Header.Set("Content-Encoding", "gzip")
			}
			resp.SetBody(tt.body)

			var errorResp map[string]interface{}
			bifrostErr := HandleProviderAPIError(resp, &errorResp)

			if bifrostErr == nil {
				t.Fatal("HandleProviderAPIError() returned nil")
			}

			if bifrostErr.ExtraFields.RawResponse == nil {
				t.Errorf("%s: RawResponse is nil, expected it to be set", tt.description)
			}

			// Verify the raw response matches the body (for non-decode-failure cases)
			if tt.name != "Decode failure" {
				rawResponseBytes, err := sonic.Marshal(bifrostErr.ExtraFields.RawResponse)
				if err != nil {
					t.Errorf("Failed to marshal RawResponse: %v", err)
				}

				// The RawResponse should contain the body content
				if len(rawResponseBytes) == 0 {
					t.Errorf("%s: RawResponse is empty", tt.description)
				}
			}

			t.Logf("✓ %s: RawResponse is set", tt.name)
		})
	}
}

// TestEnrichError_PreservesExistingRawResponse verifies that EnrichError preserves
// existing RawResponse from the error's ExtraFields when responseBody parameter is nil
func TestEnrichError_PreservesExistingRawResponse(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

	existingRawResponse := map[string]interface{}{
		"error": map[string]interface{}{
			"message": "Original error from provider",
			"code":    "invalid_api_key",
		},
	}

	bifrostErr := &schemas.BifrostError{
		IsBifrostError: false,
		StatusCode:     schemas.Ptr(401),
		Error: &schemas.ErrorField{
			Message: "Authentication failed",
		},
		ExtraFields: schemas.BifrostErrorExtraFields{
			RawResponse: existingRawResponse,
		},
	}

	requestBody := []byte(`{"model": "gpt-4", "messages": []}`)

	// Call EnrichError with nil responseBody - should preserve existing RawResponse
	enrichedErr := EnrichError(ctx, bifrostErr, requestBody, nil, true, true)

	if enrichedErr == nil {
		t.Fatal("EnrichError() returned nil")
	}

	if enrichedErr.ExtraFields.RawResponse == nil {
		t.Error("RawResponse was cleared when it should have been preserved")
	} else {
		// Verify it's still the original
		if rawMap, ok := enrichedErr.ExtraFields.RawResponse.(map[string]interface{}); ok {
			if errorMap, ok := rawMap["error"].(map[string]interface{}); ok {
				if errorMap["code"] != "invalid_api_key" {
					t.Error("RawResponse was modified, expected it to be preserved")
				}
			}
		}
	}

	t.Log("✓ EnrichError preserves existing RawResponse when responseBody is nil")
}

// TestEnrichError_OverwritesWithProvidedResponse verifies that EnrichError sets
// RawResponse when a responseBody is provided
func TestEnrichError_OverwritesWithProvidedResponse(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

	bifrostErr := &schemas.BifrostError{
		IsBifrostError: false,
		StatusCode:     schemas.Ptr(400),
		Error: &schemas.ErrorField{
			Message: "Bad request",
		},
		ExtraFields: schemas.BifrostErrorExtraFields{},
	}

	requestBody := []byte(`{"model": "gpt-4"}`)
	responseBody := []byte(`{"error": {"message": "Model not found"}}`)

	enrichedErr := EnrichError(ctx, bifrostErr, requestBody, responseBody, true, true)

	if enrichedErr == nil {
		t.Fatal("EnrichError() returned nil")
	}

	if enrichedErr.ExtraFields.RawResponse == nil {
		t.Error("RawResponse should be set from responseBody parameter")
	}

	if enrichedErr.ExtraFields.RawRequest == nil {
		t.Error("RawRequest should be set from requestBody parameter")
	}

	t.Log("✓ EnrichError sets RawRequest and RawResponse from provided bodies")
}

func TestEnrichError_SetsLatency(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	bifrostErr := &schemas.BifrostError{
		IsBifrostError: false,
		Error: &schemas.ErrorField{
			Message: "provider failed",
		},
	}

	enrichedErr := EnrichError(ctx, bifrostErr, nil, nil, false, false, 42*time.Millisecond)

	if enrichedErr == nil {
		t.Fatal("EnrichError() returned nil")
	}
	if enrichedErr.ExtraFields.Latency != 42 {
		t.Fatalf("latency = %d, want 42", enrichedErr.ExtraFields.Latency)
	}
}

func TestEnrichError_DoesNotSetLatencyWithoutExplicitValue(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	bifrostErr := &schemas.BifrostError{
		IsBifrostError: false,
		Error: &schemas.ErrorField{
			Message: "provider failed",
		},
	}

	enrichedErr := EnrichError(ctx, bifrostErr, nil, nil, false, false)

	if enrichedErr == nil {
		t.Fatal("EnrichError() returned nil")
	}
	if enrichedErr.ExtraFields.Latency != 0 {
		t.Fatalf("latency = %d, want 0", bifrostErr.ExtraFields.Latency)
	}
}

// TestEnrichError_RespectsFlags verifies that EnrichError respects
// sendBackRawRequest and sendBackRawResponse flags
// TestEnrichError_ErrorsOnlyMode pins that errors_only attaches raw bodies to a failure
// while the success-path capture checks stay off, except for a side the request asked for.
func TestEnrichError_ErrorsOnlyMode(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyCaptureRawRequest, true)
	ctx.SetValue(schemas.BifrostContextKeyCaptureRawResponse, true)
	ctx.SetValue(schemas.BifrostContextKeyCaptureRawErrorsOnly, true)

	if ShouldSendBackRawRequest(ctx, true) || ShouldSendBackRawResponse(ctx, true) {
		t.Fatal("success-path capture is on, want off in errors_only mode")
	}

	// A header-requested side is captured on success only when overrides are allowed.
	ctx.SetValue(schemas.BifrostContextKeySendBackRawResponse, true)
	if ShouldSendBackRawResponse(ctx, false) {
		t.Fatal("success-path capture follows a header that is not allowed")
	}
	ctx.SetValue(schemas.BifrostContextKeyAllowPerRequestRawOverride, true)
	if !ShouldSendBackRawResponse(ctx, false) || ShouldSendBackRawRequest(ctx, false) {
		t.Fatal("want only the header-requested response side captured on success")
	}

	bifrostErr := EnrichError(ctx, &schemas.BifrostError{Error: &schemas.ErrorField{Message: "Error"}},
		[]byte(`{"model": "m"}`), []byte(`{"error": "boom"}`), false, false)
	if got, _ := bifrostErr.ExtraFields.RawRequest.(json.RawMessage); string(got) != `{"model":"m"}` {
		t.Errorf("RawRequest = %s, want the compacted request body", got)
	}
	if got, _ := bifrostErr.ExtraFields.RawResponse.(json.RawMessage); string(got) != `{"error":"boom"}` {
		t.Errorf("RawResponse = %s, want the compacted error body", got)
	}

	// With both sides off, the same call strips them.
	ctx.SetValue(schemas.BifrostContextKeyCaptureRawRequest, false)
	ctx.SetValue(schemas.BifrostContextKeyCaptureRawResponse, false)
	bifrostErr = EnrichError(ctx, bifrostErr, []byte(`{"model": "m"}`), []byte(`{"error": "boom"}`), false, false)
	if bifrostErr.ExtraFields.RawRequest != nil || bifrostErr.ExtraFields.RawResponse != nil {
		t.Errorf("raw fields kept with every signal off: %v / %v", bifrostErr.ExtraFields.RawRequest, bifrostErr.ExtraFields.RawResponse)
	}
}

func TestEnrichError_RespectsFlags(t *testing.T) {
	tests := []struct {
		name                string
		sendBackRawRequest  bool
		sendBackRawResponse bool
		expectRequest       bool
		expectResponse      bool
	}{
		{
			name:                "Both enabled",
			sendBackRawRequest:  true,
			sendBackRawResponse: true,
			expectRequest:       true,
			expectResponse:      true,
		},
		{
			name:                "Only request enabled",
			sendBackRawRequest:  true,
			sendBackRawResponse: false,
			expectRequest:       true,
			expectResponse:      false,
		},
		{
			name:                "Only response enabled",
			sendBackRawRequest:  false,
			sendBackRawResponse: true,
			expectRequest:       false,
			expectResponse:      true,
		},
		{
			name:                "Both disabled",
			sendBackRawRequest:  false,
			sendBackRawResponse: false,
			expectRequest:       false,
			expectResponse:      false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

			bifrostErr := &schemas.BifrostError{
				IsBifrostError: false,
				StatusCode:     schemas.Ptr(500),
				Error:          &schemas.ErrorField{Message: "Error"},
				ExtraFields:    schemas.BifrostErrorExtraFields{},
			}

			requestBody := []byte(`{"model": "test"}`)
			responseBody := []byte(`{"error": "test error"}`)

			enrichedErr := EnrichError(ctx, bifrostErr, requestBody, responseBody, tt.sendBackRawRequest, tt.sendBackRawResponse)

			hasRequest := enrichedErr.ExtraFields.RawRequest != nil
			hasResponse := enrichedErr.ExtraFields.RawResponse != nil

			if hasRequest != tt.expectRequest {
				t.Errorf("RawRequest: got %v, want %v", hasRequest, tt.expectRequest)
			}

			if hasResponse != tt.expectResponse {
				t.Errorf("RawResponse: got %v, want %v", hasResponse, tt.expectResponse)
			}
		})
	}
}

// TestProviderErrorFlow_EndToEnd simulates the full flow of a provider error
// being captured and enriched with raw request/response
func TestProviderErrorFlow_EndToEnd(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

	// Simulate provider error response
	errorBody := []byte(`{"error": {"message": "Rate limit exceeded", "type": "rate_limit_error", "code": "rate_limit"}}`)

	resp := &fasthttp.Response{}
	resp.SetStatusCode(429)
	resp.Header.Set("Content-Type", "application/json")
	resp.SetBody(errorBody)

	// Step 1: Parse the error (like ParseOpenAIError does)
	var errorResp map[string]interface{}
	bifrostErr := HandleProviderAPIError(resp, &errorResp)

	if bifrostErr == nil {
		t.Fatal("HandleProviderAPIError returned nil")
	}

	// Verify raw response is captured by HandleProviderAPIError
	if bifrostErr.ExtraFields.RawResponse == nil {
		t.Error("HandleProviderAPIError should have set RawResponse")
	}

	// Step 2: Enrich with request (like providers do)
	requestBody := []byte(`{"model": "gpt-4", "messages": [{"role": "user", "content": "Hello"}]}`)

	enrichedErr := EnrichError(ctx, bifrostErr, requestBody, nil, true, true)

	// Verify both raw request and raw response are present
	if enrichedErr.ExtraFields.RawRequest == nil {
		t.Error("EnrichError should have set RawRequest")
	}

	if enrichedErr.ExtraFields.RawResponse == nil {
		t.Error("EnrichError should have preserved RawResponse from HandleProviderAPIError")
	}

	t.Log("✓ End-to-end: Raw request and error response captured successfully")
}

// TestHandleProviderAPIError_AllPathsSetRawResponse verifies that all error return
// paths in HandleProviderAPIError include RawResponse
func TestHandleProviderAPIError_AllPathsSetRawResponse(t *testing.T) {
	testCases := []struct {
		name       string
		statusCode int
		body       []byte
		setupResp  func(*fasthttp.Response)
		errorType  string
	}{
		{
			name:       "Path 1: Decode error",
			statusCode: 500,
			body:       []byte{0xFF, 0xFE, 0xFD}, // Invalid gzip-compressed data
			setupResp: func(r *fasthttp.Response) {
				r.Header.Set("Content-Type", "application/json")
				// Set Content-Encoding: gzip to trigger BodyGunzip() error on invalid gzip data
				r.Header.Set("Content-Encoding", "gzip")
			},
			errorType: "decode_failure",
		},
		{
			name:       "Path 2: Empty response",
			statusCode: 502,
			body:       []byte("   "), // Only whitespace
			setupResp: func(r *fasthttp.Response) {
				r.Header.Set("Content-Type", "application/json")
			},
			errorType: "empty_response",
		},
		{
			name:       "Path 3: Valid JSON",
			statusCode: 400,
			body:       []byte(`{"error": {"message": "Bad request"}}`),
			setupResp: func(r *fasthttp.Response) {
				r.Header.Set("Content-Type", "application/json")
			},
			errorType: "valid_json",
		},
		{
			name:       "Path 4: HTML response",
			statusCode: 503,
			body:       []byte(`<!DOCTYPE html><html><head><title>Error</title></head><body><h1>Service Error</h1></body></html>`),
			setupResp: func(r *fasthttp.Response) {
				r.Header.Set("Content-Type", "text/html")
			},
			errorType: "html",
		},
		{
			name:       "Path 5: Unparseable non-HTML",
			statusCode: 500,
			body:       []byte(`This is plain text that's not JSON`),
			setupResp: func(r *fasthttp.Response) {
				r.Header.Set("Content-Type", "text/plain")
			},
			errorType: "unparseable",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			resp := &fasthttp.Response{}
			resp.SetStatusCode(tc.statusCode)
			resp.SetBody(tc.body)
			tc.setupResp(resp)

			var errorResp map[string]interface{}
			bifrostErr := HandleProviderAPIError(resp, &errorResp)

			if bifrostErr == nil {
				t.Fatalf("%s: HandleProviderAPIError returned nil", tc.name)
			}

			if bifrostErr.ExtraFields.RawResponse == nil {
				t.Errorf("%s [%s]: RawResponse is nil - MISSING raw error body!", tc.name, tc.errorType)
			} else {
				t.Logf("✓ %s [%s]: RawResponse is set", tc.name, tc.errorType)
			}
		})
	}
}

// TestGetRequestPath verifies GetRequestPath handles all path resolution scenarios correctly
func TestGetRequestPath(t *testing.T) {
	tests := []struct {
		name                 string
		contextPath          *string
		customProviderConfig *schemas.CustomProviderConfig
		defaultPath          string
		requestType          schemas.RequestType
		expectedPath         string
		expectedIsURL        bool
	}{
		{
			name:          "Returns default path when nothing is set",
			defaultPath:   "/v1/chat/completions",
			requestType:   schemas.ChatCompletionRequest,
			expectedPath:  "/v1/chat/completions",
			expectedIsURL: false,
		},
		{
			name:          "Returns path from context when present",
			contextPath:   schemas.Ptr("/custom/path"),
			defaultPath:   "/v1/chat/completions",
			requestType:   schemas.ChatCompletionRequest,
			expectedPath:  "/custom/path",
			expectedIsURL: false,
		},
		{
			name: "Returns full URL from config override",
			customProviderConfig: &schemas.CustomProviderConfig{
				RequestPathOverrides: map[schemas.RequestType]string{
					schemas.ChatCompletionRequest: "https://custom.api.com/v1/completions",
				},
			},
			defaultPath:   "/v1/chat/completions",
			requestType:   schemas.ChatCompletionRequest,
			expectedPath:  "https://custom.api.com/v1/completions",
			expectedIsURL: true,
		},
		{
			name: "Returns path override with leading slash",
			customProviderConfig: &schemas.CustomProviderConfig{
				RequestPathOverrides: map[schemas.RequestType]string{
					schemas.ChatCompletionRequest: "/custom/endpoint",
				},
			},
			defaultPath:   "/v1/chat/completions",
			requestType:   schemas.ChatCompletionRequest,
			expectedPath:  "/custom/endpoint",
			expectedIsURL: false,
		},
		{
			name: "Adds leading slash to path override without one",
			customProviderConfig: &schemas.CustomProviderConfig{
				RequestPathOverrides: map[schemas.RequestType]string{
					schemas.ChatCompletionRequest: "custom/endpoint",
				},
			},
			defaultPath:   "/v1/chat/completions",
			requestType:   schemas.ChatCompletionRequest,
			expectedPath:  "/custom/endpoint",
			expectedIsURL: false,
		},
		{
			name: "Returns default path for empty override",
			customProviderConfig: &schemas.CustomProviderConfig{
				RequestPathOverrides: map[schemas.RequestType]string{
					schemas.ChatCompletionRequest: "   ",
				},
			},
			defaultPath:   "/v1/chat/completions",
			requestType:   schemas.ChatCompletionRequest,
			expectedPath:  "/v1/chat/completions",
			expectedIsURL: false,
		},
		{
			name: "Returns default when override exists for different request type",
			customProviderConfig: &schemas.CustomProviderConfig{
				RequestPathOverrides: map[schemas.RequestType]string{
					schemas.EmbeddingRequest: "/custom/embeddings",
				},
			},
			defaultPath:   "/v1/chat/completions",
			requestType:   schemas.ChatCompletionRequest,
			expectedPath:  "/v1/chat/completions",
			expectedIsURL: false,
		},
		{
			name: "Handles URL with http scheme",
			customProviderConfig: &schemas.CustomProviderConfig{
				RequestPathOverrides: map[schemas.RequestType]string{
					schemas.ChatCompletionRequest: "http://internal.api:8080/completions",
				},
			},
			defaultPath:   "/v1/chat/completions",
			requestType:   schemas.ChatCompletionRequest,
			expectedPath:  "http://internal.api:8080/completions",
			expectedIsURL: true,
		},
		{
			name:        "Context path takes precedence over config override",
			contextPath: schemas.Ptr("/context/path"),
			customProviderConfig: &schemas.CustomProviderConfig{
				RequestPathOverrides: map[schemas.RequestType]string{
					schemas.ChatCompletionRequest: "/config/path",
				},
			},
			defaultPath:   "/v1/chat/completions",
			requestType:   schemas.ChatCompletionRequest,
			expectedPath:  "/context/path",
			expectedIsURL: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			if tt.contextPath != nil {
				ctx = context.WithValue(ctx, schemas.BifrostContextKeyURLPath, *tt.contextPath)
			}

			path, isURL := GetRequestPath(ctx, tt.defaultPath, tt.customProviderConfig, tt.requestType)

			if path != tt.expectedPath {
				t.Errorf("GetRequestPath() path = %q, want %q", path, tt.expectedPath)
			}

			if isURL != tt.expectedIsURL {
				t.Errorf("GetRequestPath() isURL = %v, want %v", isURL, tt.expectedIsURL)
			}
		})
	}
}

// TestMarshalSorted_Deterministic verifies that MarshalSorted produces identical
// output across multiple calls with the same map, despite Go's randomized map iteration.
func TestMarshalSorted_Deterministic(t *testing.T) {
	// Build a map with enough keys to make random ordering statistically certain
	m := map[string]interface{}{
		"zulu":    1,
		"alpha":   2,
		"mike":    3,
		"bravo":   4,
		"yankee":  5,
		"charlie": 6,
		"nested": map[string]interface{}{
			"zebra":   "z",
			"apple":   "a",
			"mango":   "m",
			"banana":  "b",
			"cherry":  "c",
			"date":    "d",
			"fig":     "f",
			"grape":   "g",
			"kiwi":    "k",
			"lemon":   "l",
			"orange":  "o",
			"papaya":  "p",
			"quince":  "q",
			"raisin":  "r",
			"satsuma": "s",
		},
	}

	first, err := MarshalSorted(m)
	if err != nil {
		t.Fatalf("MarshalSorted() error: %v", err)
	}

	// Run 50 iterations to be confident about determinism
	for i := 0; i < 50; i++ {
		got, err := MarshalSorted(m)
		if err != nil {
			t.Fatalf("MarshalSorted() iteration %d error: %v", i, err)
		}
		if string(got) != string(first) {
			t.Fatalf("MarshalSorted() produced different output on iteration %d:\nfirst: %s\ngot:   %s", i, first, got)
		}
	}

	// Also verify MarshalSortedIndent
	firstIndent, err := MarshalSortedIndent(m, "", "  ")
	if err != nil {
		t.Fatalf("MarshalSortedIndent() error: %v", err)
	}

	for i := 0; i < 50; i++ {
		got, err := MarshalSortedIndent(m, "", "  ")
		if err != nil {
			t.Fatalf("MarshalSortedIndent() iteration %d error: %v", i, err)
		}
		if string(got) != string(firstIndent) {
			t.Fatalf("MarshalSortedIndent() produced different output on iteration %d:\nfirst: %s\ngot:   %s", i, firstIndent, got)
		}
	}
}

// TestCheckAndDecodeBody_ContentEncodings verifies that unary provider responses
// are decoded with the shared pooled readers before JSON parsing.
func TestCheckAndDecodeBody_ContentEncodings(t *testing.T) {
	chainedPayload := gzipCompress([]byte(`{"message":"chained"}`))
	tests := []struct {
		name            string
		body            []byte
		contentEncoding string
		wantBody        string
		wantErr         bool
	}{
		{
			name:            "gzip encoded body",
			body:            gzipCompress([]byte(`{"message":"hello world"}`)),
			contentEncoding: "gzip",
			wantBody:        `{"message":"hello world"}`,
			wantErr:         false,
		},
		{
			name:            "gzip with uppercase header",
			body:            gzipCompress([]byte(`test data`)),
			contentEncoding: "GZIP",
			wantBody:        `test data`,
			wantErr:         false,
		},
		{
			name:            "gzip with whitespace in header",
			body:            gzipCompress([]byte(`trimmed`)),
			contentEncoding: "  gzip  ",
			wantBody:        `trimmed`,
			wantErr:         false,
		},
		{
			name:            "brotli encoded body",
			body:            compressBrotli([]byte(`{"input_tokens":16998}`)),
			contentEncoding: "br",
			wantBody:        `{"input_tokens":16998}`,
		},
		{
			name:            "deflate encoded body",
			body:            compressFlate([]byte(`{"message":"deflate"}`)),
			contentEncoding: "deflate",
			wantBody:        `{"message":"deflate"}`,
		},
		{
			name:            "zstd encoded body",
			body:            compressZstd([]byte(`{"message":"zstd"}`)),
			contentEncoding: "zstd",
			wantBody:        `{"message":"zstd"}`,
		},
		{
			name:            "identity encoded body",
			body:            []byte(`{"message":"identity"}`),
			contentEncoding: "identity",
			wantBody:        `{"message":"identity"}`,
		},
		{
			name:            "chained gzip then brotli body",
			body:            compressBrotli(chainedPayload),
			contentEncoding: "gzip, br",
			wantBody:        `{"message":"chained"}`,
		},
		{
			name:            "no encoding - plain body",
			body:            []byte(`plain text`),
			contentEncoding: "",
			wantBody:        `plain text`,
			wantErr:         false,
		},
		{
			name:            "empty gzip body",
			body:            []byte{},
			contentEncoding: "gzip",
			wantBody:        "",
			wantErr:         false,
		},
		{
			name:            "invalid gzip data",
			body:            []byte{0xFF, 0xFE, 0xFD},
			contentEncoding: "gzip",
			wantErr:         true,
		},
		{
			name:            "invalid brotli data",
			body:            []byte{0xFF, 0xFE, 0xFD},
			contentEncoding: "br",
			wantErr:         true,
		},
		{
			name:            "invalid deflate data",
			body:            []byte{0xFF, 0xFE, 0xFD},
			contentEncoding: "deflate",
			wantErr:         true,
		},
		{
			name:            "invalid zstd data",
			body:            []byte{0xFF, 0xFE, 0xFD},
			contentEncoding: "zstd",
			wantErr:         true,
		},
		{
			name:            "unsupported encoding",
			body:            []byte(`encoded somehow`),
			contentEncoding: "snappy",
			wantErr:         true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp := fasthttp.AcquireResponse()
			defer fasthttp.ReleaseResponse(resp)
			resp.SetBody(tt.body)
			if tt.contentEncoding != "" {
				resp.Header.Set("Content-Encoding", tt.contentEncoding)
			}

			got, err := CheckAndDecodeBody(resp)
			if tt.wantErr {
				if err == nil {
					t.Errorf("CheckAndDecodeBody() expected error, got nil")
				}
				return
			}
			if err != nil {
				t.Errorf("CheckAndDecodeBody() unexpected error: %v", err)
				return
			}
			if string(got) != tt.wantBody {
				t.Errorf("CheckAndDecodeBody() = %q, want %q", string(got), tt.wantBody)
			}
		})
	}
}

// TestCheckAndDecodeBody_Concurrent verifies no data races with concurrent access.
func TestCheckAndDecodeBody_Concurrent(t *testing.T) {
	testData := []byte(`{"concurrent":"test"}`)
	compressed := gzipCompress(testData)

	done := make(chan bool)
	for i := 0; i < 100; i++ {
		go func() {
			resp := fasthttp.AcquireResponse()
			defer fasthttp.ReleaseResponse(resp)
			resp.SetBody(compressed)
			resp.Header.Set("Content-Encoding", "gzip")

			got, err := CheckAndDecodeBody(resp)
			if err != nil {
				t.Errorf("CheckAndDecodeBody() error: %v", err)
			}
			if string(got) != string(testData) {
				t.Errorf("CheckAndDecodeBody() = %q, want %q", string(got), string(testData))
			}
			done <- true
		}()
	}

	for i := 0; i < 100; i++ {
		<-done
	}
}

func TestDrainNonSSEStreamReader_SSEWithoutContentTypeStillReadable(t *testing.T) {
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseResponse(resp)

	body := []byte("event: response.created\n\ndata: {\"type\":\"response.completed\"}\n\n")
	reader, nonSSE := DrainNonSSEStreamReader(resp, bytes.NewReader(body))
	if nonSSE != nil {
		t.Fatal("expected SSE-looking response without content type to remain readable")
	}

	remaining, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("failed to read SSE body after guard: %v", err)
	}
	if string(remaining) != string(body) {
		t.Fatalf("expected SSE body to remain intact, got %q", string(remaining))
	}
}

func TestDrainNonSSEStreamReader_GzipSSEWithoutContentTypeStillReadable(t *testing.T) {
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseResponse(resp)

	body := []byte("data: {\"type\":\"response.completed\"}\n\n")
	compressed := gzipCompress(body)
	resp.Header.Set("Content-Encoding", "gzip")
	resp.SetBodyStream(bytes.NewReader(compressed), len(compressed))

	decompressed, releaseGzip := DecompressStreamBody(resp)
	defer releaseGzip()

	reader, nonSSE := DrainNonSSEStreamReader(resp, decompressed)
	if nonSSE != nil {
		t.Fatal("expected decompressed SSE-looking response without content type to remain readable")
	}

	remaining, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("failed to read decompressed SSE body after guard: %v", err)
	}
	if string(remaining) != string(body) {
		t.Fatalf("expected decompressed SSE body %q, got %q", string(body), string(remaining))
	}
}

func TestDrainNonSSEStreamReader_JSONWithoutContentTypeDrains(t *testing.T) {
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseResponse(resp)

	body := []byte(`{"error":"not stream"}`)
	reader, nonSSE := DrainNonSSEStreamReader(resp, bytes.NewReader(body))
	if nonSSE == nil {
		t.Fatal("expected JSON response without content type to be drained")
	}
	if reader != nil {
		t.Fatal("expected drained response to return nil reader")
	}
}

func TestDrainNonSSEStreamReader_UppercaseSSEPrefixIsReadable(t *testing.T) {
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseResponse(resp)

	// Case folding was added deliberately: an upstream that capitalises its field
	// names still sends usable SSE, and discarding it lost a working stream.
	body := []byte("DATA: {\"type\":\"response.completed\"}\n\n")
	reader, nonSSE := DrainNonSSEStreamReader(resp, bytes.NewReader(body))
	if nonSSE != nil {
		t.Fatalf("expected uppercase SSE prefix to remain readable, drained as %v", nonSSE.Kind)
	}
	remaining, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("failed to read body: %v", err)
	}
	if string(remaining) != string(body) {
		t.Fatalf("expected body %q, got %q", body, remaining)
	}
}

func TestDrainNonSSEStreamReader_ShortReadSSEPrefix(t *testing.T) {
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseResponse(resp)

	body := []byte("event: response.created\n\ndata: {}\n\n")
	reader, nonSSE := DrainNonSSEStreamReader(resp, &shortReadReader{data: body, chunkSize: 3})
	if nonSSE != nil {
		t.Fatal("expected SSE stream with short-read prefix to remain readable")
	}

	remaining, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("failed to read after short-read guard: %v", err)
	}
	if string(remaining) != string(body) {
		t.Fatalf("expected body %q, got %q", body, remaining)
	}
}

// TestDrainNonSSEStreamReader_TrimmableOnlyFirstReadIsStillSSE covers an
// upstream whose first read carries nothing but a UTF-8 BOM or leading
// horizontal whitespace. hasSSEPrefix only inspects what Peek(1) happened to
// buffer, so trimSSELeading emptied that window and the stream was written off
// as non-SSE - draining a perfectly valid SSE body and reporting
// StreamBodyNonSSE.
func TestDrainNonSSEStreamReader_TrimmableOnlyFirstReadIsStillSSE(t *testing.T) {
	tests := []struct {
		name string
		body []byte
		// chunkSize 3 makes the first Read deliver exactly the trimmable bytes
		// and nothing else, which is what an upstream flushing the BOM
		// separately from the first field name looks like on the wire.
		// chunkSize 1 goes further and splits the BOM itself: trimSSELeading
		// cannot strip a 3-byte prefix it has only seen one byte of, so the
		// window is neither empty nor conclusive and a single extra Peek is not
		// enough to resolve it.
		chunkSize int
	}{
		{
			name:      "bom alone in the first read",
			body:      append([]byte{0xEF, 0xBB, 0xBF}, []byte("data: {\"id\":\"1\"}\n\n")...),
			chunkSize: 3,
		},
		{
			name:      "whitespace alone in the first read",
			body:      []byte("   data: {\"id\":\"1\"}\n\n"),
			chunkSize: 3,
		},
		{
			name:      "bom fragmented one byte at a time",
			body:      append([]byte{0xEF, 0xBB, 0xBF}, []byte("data: {\"id\":\"1\"}\n\n")...),
			chunkSize: 1,
		},
		{
			name:      "bom then whitespace fragmented one byte at a time",
			body:      append([]byte{0xEF, 0xBB, 0xBF}, []byte("  data: {\"id\":\"1\"}\n\n")...),
			chunkSize: 1,
		},
		{
			name:      "whitespace fragmented one byte at a time",
			body:      []byte("   data: {\"id\":\"1\"}\n\n"),
			chunkSize: 1,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			resp := fasthttp.AcquireResponse()
			defer fasthttp.ReleaseResponse(resp)

			reader, nonSSE := DrainNonSSEStreamReader(resp, &shortReadReader{data: tc.body, chunkSize: tc.chunkSize})
			if nonSSE != nil {
				t.Fatalf("expected a readable SSE stream, got non-SSE verdict %v with sample %q", nonSSE.Kind, nonSSE.Sample)
			}

			remaining, err := io.ReadAll(reader)
			if err != nil {
				t.Fatalf("failed to read after the trimmable-prefix guard: %v", err)
			}
			if string(remaining) != string(tc.body) {
				t.Fatalf("expected body %q, got %q", tc.body, remaining)
			}
		})
	}
}

func TestDrainNonSSEStreamReader_TinyOpenSSEPrefixReturnsPromptly(t *testing.T) {
	tests := []struct {
		name     string
		fragment string
	}{
		{name: "comment", fragment: ":\n\n"},
		{name: "id field", fragment: "id:"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp := fasthttp.AcquireResponse()
			defer fasthttp.ReleaseResponse(resp)

			pr, pw := io.Pipe()
			defer pr.Close()

			writeErr := make(chan error, 1)
			go func() {
				_, err := pw.Write([]byte(tt.fragment))
				writeErr <- err
			}()

			result := make(chan struct {
				reader  io.Reader
				drained bool
			}, 1)
			go func() {
				reader, nonSSE := DrainNonSSEStreamReader(resp, pr)
				result <- struct {
					reader  io.Reader
					drained bool
				}{reader: reader, drained: nonSSE != nil}
			}()

			var got struct {
				reader  io.Reader
				drained bool
			}
			select {
			case got = <-result:
			case <-time.After(200 * time.Millisecond):
				_ = pw.Close()
				t.Fatal("DrainNonSSEStreamReader blocked waiting for a larger prefix")
			}

			if got.drained {
				_ = pw.Close()
				t.Fatal("expected tiny SSE prefix to remain readable")
			}

			preserved := make([]byte, len(tt.fragment))
			if _, err := io.ReadFull(got.reader, preserved); err != nil {
				_ = pw.Close()
				t.Fatalf("failed to read preserved SSE prefix: %v", err)
			}
			if string(preserved) != tt.fragment {
				_ = pw.Close()
				t.Fatalf("expected preserved prefix %q, got %q", tt.fragment, string(preserved))
			}

			if err := pw.Close(); err != nil {
				t.Fatalf("failed to close pipe writer: %v", err)
			}
			if err := <-writeErr; err != nil {
				t.Fatalf("failed to write prefix: %v", err)
			}
		})
	}
}

func TestDrainNonSSEStreamReader_FragmentedFieldPrefixReturnsPromptly(t *testing.T) {
	tests := []struct {
		name   string
		first  string
		suffix string
	}{
		{name: "data field", first: "d", suffix: "ata: {}\n\n"},
		{name: "event field", first: "e", suffix: "vent: response.completed\n\n"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp := fasthttp.AcquireResponse()
			defer fasthttp.ReleaseResponse(resp)

			pr, pw := io.Pipe()
			defer pr.Close()

			firstWriteErr := make(chan error, 1)
			go func() {
				_, err := pw.Write([]byte(tt.first))
				firstWriteErr <- err
			}()

			result := make(chan struct {
				reader  io.Reader
				drained bool
			}, 1)
			go func() {
				reader, nonSSE := DrainNonSSEStreamReader(resp, pr)
				result <- struct {
					reader  io.Reader
					drained bool
				}{reader: reader, drained: nonSSE != nil}
			}()

			var got struct {
				reader  io.Reader
				drained bool
			}
			select {
			case got = <-result:
			case <-time.After(200 * time.Millisecond):
				_ = pw.Close()
				t.Fatal("DrainNonSSEStreamReader blocked waiting for a full SSE field name")
			}
			if got.drained {
				_ = pw.Close()
				t.Fatal("expected fragmented SSE field prefix to remain readable")
			}
			if err := <-firstWriteErr; err != nil {
				_ = pw.Close()
				t.Fatalf("failed to write first byte: %v", err)
			}

			suffixWriteErr := make(chan error, 1)
			go func() {
				_, err := pw.Write([]byte(tt.suffix))
				if err == nil {
					err = pw.Close()
				}
				suffixWriteErr <- err
			}()

			remaining, err := io.ReadAll(got.reader)
			if err != nil {
				t.Fatalf("failed to read preserved fragmented SSE stream: %v", err)
			}
			if string(remaining) != tt.first+tt.suffix {
				t.Fatalf("expected preserved stream %q, got %q", tt.first+tt.suffix, string(remaining))
			}
			if err := <-suffixWriteErr; err != nil {
				t.Fatalf("failed to write suffix: %v", err)
			}
		})
	}
}

// shortReadReader returns at most chunkSize bytes per Read call, simulating
// a network reader that delivers data in small segments (short reads).
type shortReadReader struct {
	data      []byte
	chunkSize int
	pos       int
}

func (r *shortReadReader) Read(p []byte) (int, error) {
	if r.pos >= len(r.data) {
		return 0, io.EOF
	}
	end := r.pos + r.chunkSize
	if end > len(r.data) {
		end = len(r.data)
	}
	n := copy(p, r.data[r.pos:end])
	r.pos += n
	return n, nil
}

// TestDrainNonSSEStreamReader_CodexNoContentType reproduces the original Codex hang:
// a real HTTP server streams valid SSE events but omits Content-Type: text/event-stream.
// Before the fix, DrainNonSSEStreamResponse would drain the body to /dev/null and the
// client would hang waiting for events that never arrived.
func TestDrainNonSSEStreamReader_CodexNoContentType(t *testing.T) {
	const sseBody = "event: response.created\n\ndata: {\"type\":\"response.created\"}\n\nevent: response.completed\n\ndata: {\"type\":\"response.completed\"}\n\n"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Codex backend: valid SSE, but Content-Type is application/json — not text/event-stream.
		// Setting it explicitly prevents Go's httptest from auto-detecting text/plain.
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-cache")
		w.WriteHeader(http.StatusOK)
		flusher, ok := w.(http.Flusher)
		fmt.Fprint(w, sseBody)
		if ok {
			flusher.Flush()
		}
	}))
	defer srv.Close()

	req := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseRequest(req)
	defer fasthttp.ReleaseResponse(resp)
	req.SetRequestURI(srv.URL)
	req.Header.SetMethod(http.MethodGet)
	resp.StreamBody = true

	if err := (&fasthttp.Client{}).Do(req, resp); err != nil {
		t.Fatalf("request failed: %v", err)
	}
	if resp.StatusCode() != http.StatusOK {
		t.Fatalf("unexpected status: %d", resp.StatusCode())
	}

	// Mirror the streaming goroutine path in openai.go
	reader, releaseGzip := DecompressStreamBody(resp)
	defer releaseGzip()

	reader, nonSSE := DrainNonSSEStreamReader(resp, reader)
	if nonSSE != nil {
		t.Fatal("SSE body without Content-Type was drained — reproduces the original Codex hang")
	}

	all, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("reading SSE body failed: %v", err)
	}
	if string(all) != sseBody {
		t.Fatalf("SSE body corrupted\nwant: %q\n got: %q", sseBody, string(all))
	}
}

// gzipCompress compresses data using gzip for testing.
func gzipCompress(data []byte) []byte {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	if _, err := gz.Write(data); err != nil {
		panic(fmt.Errorf("gzip write: %w", err))
	}
	if err := gz.Close(); err != nil {
		panic(fmt.Errorf("gzip close: %w", err))
	}
	return buf.Bytes()
}

func TestMergeExtraParamsIntoJSON_PreservesKeyOrder(t *testing.T) {
	// JSON with a specific key order that must be preserved
	jsonBody := []byte(`{
  "model": "gpt-4",
  "messages": [],
  "tool_choice": {"type": "function", "function": {"name": "test"}},
  "tools": []
}`)

	extraParams := map[string]interface{}{
		"custom_field": "value",
	}

	result, err := MergeExtraParamsIntoJSON(jsonBody, extraParams)
	if err != nil {
		t.Fatalf("MergeExtraParamsIntoJSON() error: %v", err)
	}

	// Verify original key order is preserved and custom_field is appended
	resultStr := string(result)
	modelIdx := bytes.Index(result, []byte(`"model"`))
	messagesIdx := bytes.Index(result, []byte(`"messages"`))
	toolChoiceIdx := bytes.Index(result, []byte(`"tool_choice"`))
	toolsIdx := bytes.Index(result, []byte(`"tools"`))
	customIdx := bytes.Index(result, []byte(`"custom_field"`))

	if modelIdx >= messagesIdx || messagesIdx >= toolChoiceIdx || toolChoiceIdx >= toolsIdx || toolsIdx >= customIdx {
		t.Fatalf("Key order not preserved. Result:\n%s", resultStr)
	}
}

func TestMergeExtraParamsIntoJSON_OverwriteExistingKey(t *testing.T) {
	jsonBody := []byte(`{"z_first": "original", "a_second": "original"}`)

	extraParams := map[string]interface{}{
		"z_first": "overwritten",
	}

	result, err := MergeExtraParamsIntoJSON(jsonBody, extraParams)
	if err != nil {
		t.Fatalf("MergeExtraParamsIntoJSON() error: %v", err)
	}

	// z_first should still come before a_second (preserving original position)
	zIdx := bytes.Index(result, []byte(`"z_first"`))
	aIdx := bytes.Index(result, []byte(`"a_second"`))
	if zIdx >= aIdx {
		t.Fatalf("Overwritten key should preserve its position. Result: %s", string(result))
	}

	// z_first should have the new value
	if !bytes.Contains(result, []byte(`"overwritten"`)) {
		t.Fatalf("Value should be overwritten. Result: %s", string(result))
	}
}

func TestMergeExtraParamsIntoJSON_DeepMerge(t *testing.T) {
	jsonBody := []byte(`{"outer": {"a": 1, "b": 2}}`)

	extraParams := map[string]interface{}{
		"outer": map[string]interface{}{
			"c": 3,
		},
	}

	result, err := MergeExtraParamsIntoJSON(jsonBody, extraParams)
	if err != nil {
		t.Fatalf("MergeExtraParamsIntoJSON() error: %v", err)
	}

	// Verify the merge happened
	var parsed map[string]interface{}
	if err := sonic.Unmarshal(result, &parsed); err != nil {
		t.Fatalf("Failed to parse result: %v", err)
	}

	outer, ok := parsed["outer"].(map[string]interface{})
	if !ok {
		t.Fatal("outer should be a map")
	}
	if len(outer) != 3 {
		t.Fatalf("outer should have 3 keys after merge, got %d: %v", len(outer), outer)
	}
}

func TestMergeExtraParamsIntoJSON_EmptyExtraParams(t *testing.T) {
	jsonBody := []byte(`{"a": 1, "b": 2}`)
	result, err := MergeExtraParamsIntoJSON(jsonBody, map[string]interface{}{})
	if err != nil {
		t.Fatalf("MergeExtraParamsIntoJSON() error: %v", err)
	}

	// Should be valid JSON with same content
	var parsed map[string]interface{}
	if err := sonic.Unmarshal(result, &parsed); err != nil {
		t.Fatalf("Failed to parse result: %v", err)
	}
	if len(parsed) != 2 {
		t.Fatalf("Expected 2 keys, got %d", len(parsed))
	}
}

// TestParseAndSetRawRequest_CompactsJSON verifies that indented JSON input
// (with literal newlines from MarshalIndent) is compacted to a single line.
// This is critical for SSE streaming where newlines break data-line framing.
func TestParseAndSetRawRequest_CompactsJSON(t *testing.T) {
	indentedJSON := []byte(`{
  "model": "gpt-4",
  "messages": [
    {
      "role": "user",
      "content": "Hello"
    }
  ],
  "temperature": 0.7
}`)

	var extraFields schemas.BifrostResponseExtraFields
	ParseAndSetRawRequest(&extraFields, indentedJSON)

	if extraFields.RawRequest == nil {
		t.Fatal("RawRequest should be set")
	}

	raw, ok := extraFields.RawRequest.(json.RawMessage)
	if !ok {
		t.Fatalf("RawRequest should be json.RawMessage, got %T", extraFields.RawRequest)
	}

	// The compacted output must not contain any literal newlines
	if strings.Contains(string(raw), "\n") {
		t.Errorf("Compacted RawRequest should not contain newlines, got:\n%s", string(raw))
	}

	// Verify it's still valid JSON with the same content
	var parsed map[string]interface{}
	if err := sonic.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("Compacted RawRequest is not valid JSON: %v", err)
	}

	if parsed["model"] != "gpt-4" {
		t.Errorf("Expected model=gpt-4, got %v", parsed["model"])
	}
}

// TestParseAndSetRawRequest_PreservesKeyOrdering verifies that JSON key order
// is maintained after compaction. This is essential for LLM prompt caching
// where key ordering affects cache hit rates.
func TestParseAndSetRawRequest_PreservesKeyOrdering(t *testing.T) {
	// Keys are intentionally not alphabetically sorted
	jsonBody := []byte(`{"z_last":"z","a_first":"a","m_middle":"m"}`)

	var extraFields schemas.BifrostResponseExtraFields
	ParseAndSetRawRequest(&extraFields, jsonBody)

	raw := extraFields.RawRequest.(json.RawMessage)
	result := string(raw)

	zIdx := strings.Index(result, `"z_last"`)
	aIdx := strings.Index(result, `"a_first"`)
	mIdx := strings.Index(result, `"m_middle"`)

	if zIdx >= aIdx || aIdx >= mIdx {
		t.Errorf("Key ordering not preserved. Got: %s", result)
	}
}

// TestParseAndSetRawRequest_EmptyBody verifies that empty input is a no-op.
func TestParseAndSetRawRequest_EmptyBody(t *testing.T) {
	var extraFields schemas.BifrostResponseExtraFields
	ParseAndSetRawRequest(&extraFields, []byte{})

	if extraFields.RawRequest != nil {
		t.Error("RawRequest should be nil for empty body")
	}

	ParseAndSetRawRequest(&extraFields, nil)

	if extraFields.RawRequest != nil {
		t.Error("RawRequest should be nil for nil body")
	}
}

// TestParseAndSetRawRequest_SSEStreamingChunks simulates the actual SSE streaming
// flow end-to-end: a response chunk with raw_request containing indented JSON is
// marshaled, framed as SSE "data: <json>\n\n", and then each SSE data line is
// parsed back. This is the exact scenario that caused issue #1905 — pretty-printed
// JSON in raw_request introduced literal newlines that broke SSE data-line framing.
func TestParseAndSetRawRequest_SSEStreamingChunks(t *testing.T) {
	// Simulate indented request body (as produced by MarshalSortedIndent)
	indentedRequest := []byte(`{
  "model": "gpt-4",
  "messages": [
    {
      "role": "user",
      "content": "Hello"
    }
  ],
  "stream": true,
  "temperature": 0.7
}`)

	// Build a response chunk with raw_request set via ParseAndSetRawRequest.
	// Uses BifrostChatResponse which is the actual type marshaled in the streaming path.
	chunk := schemas.BifrostChatResponse{
		ID:     "chatcmpl-test",
		Model:  "gpt-4",
		Object: "chat.completion.chunk",
		Choices: []schemas.BifrostResponseChoice{
			{
				Index: 0,
				ChatStreamResponseChoice: &schemas.ChatStreamResponseChoice{
					Delta: &schemas.ChatStreamResponseChoiceDelta{
						Content: schemas.Ptr("Hello"),
					},
				},
			},
		},
	}
	ParseAndSetRawRequest(&chunk.ExtraFields, indentedRequest)

	// Marshal the chunk (exactly like the transport layer does: sonic.Marshal)
	chunkJSON, err := sonic.Marshal(chunk)
	if err != nil {
		t.Fatalf("Failed to marshal chunk: %v", err)
	}

	// Frame as SSE: "data: <json>\n\n" (exactly as in inference.go:1591)
	sseFrame := fmt.Sprintf("data: %s\n\n", chunkJSON)

	// Parse the SSE frame line-by-line as a real SSE client would.
	// Split on \n and check that there is exactly one "data:" line.
	lines := strings.Split(strings.TrimRight(sseFrame, "\n"), "\n")

	var dataLines []string
	for _, line := range lines {
		if strings.HasPrefix(line, "data: ") {
			dataLines = append(dataLines, line)
		} else if line != "" {
			// Any non-empty, non-data line means SSE framing is broken —
			// this is exactly what happened in #1905
			t.Errorf("Unexpected non-data line in SSE frame (broken framing): %q", line)
		}
	}

	if len(dataLines) != 1 {
		t.Fatalf("Expected exactly 1 SSE data line, got %d:\n%s", len(dataLines), sseFrame)
	}

	// Parse the JSON payload from the single data line
	jsonPayload := strings.TrimPrefix(dataLines[0], "data: ")
	var parsed schemas.BifrostChatResponse
	if err := sonic.Unmarshal([]byte(jsonPayload), &parsed); err != nil {
		t.Fatalf("Failed to parse SSE data line as JSON (this is the #1905 bug): %v\nPayload: %s", err, jsonPayload)
	}

	// Verify the parsed response has the correct content
	if parsed.ID != "chatcmpl-test" {
		t.Errorf("Expected ID=chatcmpl-test, got %s", parsed.ID)
	}
	if parsed.ExtraFields.RawRequest == nil {
		t.Error("RawRequest should be present in parsed chunk")
	}

	// Verify raw_request round-trips correctly — the client should be able
	// to parse it back into the original request structure
	rawBytes, err := sonic.Marshal(parsed.ExtraFields.RawRequest)
	if err != nil {
		t.Fatalf("Failed to marshal raw_request: %v", err)
	}
	var rawParsed map[string]interface{}
	if err := sonic.Unmarshal(rawBytes, &rawParsed); err != nil {
		t.Fatalf("raw_request is not valid JSON after round-trip: %v", err)
	}
	if rawParsed["model"] != "gpt-4" {
		t.Errorf("Expected raw_request.model=gpt-4, got %v", rawParsed["model"])
	}
}

// TestBuildClientStreamChunk_ImageGenerationStripping verifies that
// BuildClientStreamChunk correctly handles BifrostImageGenerationStreamResponse:
// strips raw fields when in logging-only mode and never mutates the original.
func TestBuildClientStreamChunk_ImageGenerationStripping(t *testing.T) {
	rawReq := json.RawMessage(`{"model":"dall-e-3"}`)
	rawResp := json.RawMessage(`{"data":[{"url":"https://example.com/img.png"}]}`)

	imgResp := &schemas.BifrostImageGenerationStreamResponse{
		ExtraFields: schemas.BifrostResponseExtraFields{
			RawRequest:  rawReq,
			RawResponse: rawResp,
		},
	}

	response := &schemas.BifrostResponse{ImageGenerationStreamResponse: imgResp}

	t.Run("logging-only: raw fields stripped from image gen chunk, original preserved", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		ctx.SetValue(schemas.BifrostContextKeyDropRawRequestFromClient, true)
		ctx.SetValue(schemas.BifrostContextKeyDropRawResponseFromClient, true)

		chunk := BuildClientStreamChunk(ctx, response, nil)
		if chunk.BifrostImageGenerationStreamResponse == nil {
			t.Fatal("expected BifrostImageGenerationStreamResponse in chunk")
		}
		if chunk.BifrostImageGenerationStreamResponse.ExtraFields.RawRequest != nil {
			t.Error("expected RawRequest stripped from chunk, but it was present")
		}
		if chunk.BifrostImageGenerationStreamResponse.ExtraFields.RawResponse != nil {
			t.Error("expected RawResponse stripped from chunk, but it was present")
		}
		// Original must not be mutated.
		if imgResp.ExtraFields.RawRequest == nil {
			t.Error("original BifrostImageGenerationStreamResponse.ExtraFields.RawRequest was mutated")
		}
		if imgResp.ExtraFields.RawResponse == nil {
			t.Error("original BifrostImageGenerationStreamResponse.ExtraFields.RawResponse was mutated")
		}
		if chunk.BifrostImageGenerationStreamResponse == imgResp {
			t.Error("chunk contains same pointer as original; it must be a copy")
		}
	})

	t.Run("no logging flag: raw fields preserved in image gen chunk", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

		chunk := BuildClientStreamChunk(ctx, response, nil)
		if chunk.BifrostImageGenerationStreamResponse == nil {
			t.Fatal("expected BifrostImageGenerationStreamResponse in chunk")
		}
		if chunk.BifrostImageGenerationStreamResponse.ExtraFields.RawRequest == nil {
			t.Error("expected RawRequest present in chunk, but it was nil")
		}
		if chunk.BifrostImageGenerationStreamResponse.ExtraFields.RawResponse == nil {
			t.Error("expected RawResponse present in chunk, but it was nil")
		}
	})
}

// TestProcessAndSendResponse_StoreRawLoggingOnly_StripsRawDataFromResponseChunk verifies
// that when drop-raw context flags are set, ProcessAndSendResponse strips RawRequest and
// RawResponse from the outgoing stream chunk, while leaving other ExtraFields intact.
// It also verifies that the original BifrostResponse is not mutated
// (shared object safety for PostLLMHook goroutines).
func TestProcessAndSendResponse_StoreRawLoggingOnly_StripsRawDataFromResponseChunk(t *testing.T) {
	rawReq := json.RawMessage(`{"model":"gpt-4","messages":[]}`)
	rawResp := json.RawMessage(`{"id":"chatcmpl-001"}`)

	tests := []struct {
		name           string
		loggingOnly    bool
		expectStripped bool
	}{
		{
			name:           "logging-only flag set: raw data stripped from chunk",
			loggingOnly:    true,
			expectStripped: true,
		},
		{
			name:           "logging-only flag not set: raw data preserved in chunk",
			loggingOnly:    false,
			expectStripped: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			if tt.loggingOnly {
				ctx.SetValue(schemas.BifrostContextKeyDropRawRequestFromClient, true)
				ctx.SetValue(schemas.BifrostContextKeyDropRawResponseFromClient, true)
			}

			response := &schemas.BifrostResponse{
				ChatResponse: &schemas.BifrostChatResponse{
					ID:    "chatcmpl-001",
					Model: "gpt-4",
					ExtraFields: schemas.BifrostResponseExtraFields{
						RawRequest:  rawReq,
						RawResponse: rawResp,
					},
				},
			}

			passThrough := func(ctx *schemas.BifrostContext, resp *schemas.BifrostResponse, err *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
				return resp, err
			}

			responseChan := make(chan *schemas.BifrostStreamChunk, 1)
			ProcessAndSendResponse(ctx, passThrough, response, responseChan, nil)

			chunk := <-responseChan
			if chunk.BifrostChatResponse == nil {
				t.Fatal("expected non-nil BifrostChatResponse in stream chunk")
			}

			hasRawReq := chunk.BifrostChatResponse.ExtraFields.RawRequest != nil
			hasRawResp := chunk.BifrostChatResponse.ExtraFields.RawResponse != nil

			if tt.expectStripped {
				if hasRawReq {
					t.Error("expected RawRequest to be nil (stripped) in chunk, but it was present")
				}
				if hasRawResp {
					t.Error("expected RawResponse to be nil (stripped) in chunk, but it was present")
				}
				// Critical: the original shared object must NOT have been mutated.
				if response.ChatResponse.ExtraFields.RawRequest == nil {
					t.Error("original BifrostResponse.ChatResponse.ExtraFields.RawRequest was mutated (nil); shared object must be preserved")
				}
				if response.ChatResponse.ExtraFields.RawResponse == nil {
					t.Error("original BifrostResponse.ChatResponse.ExtraFields.RawResponse was mutated (nil); shared object must be preserved")
				}
				// The chunk must be a copy, not the same pointer as the original.
				if chunk.BifrostChatResponse == response.ChatResponse {
					t.Error("chunk.BifrostChatResponse is the same pointer as the original; it must be a copy to avoid data races")
				}
			} else {
				if !hasRawReq {
					t.Error("expected RawRequest to be present in chunk, but it was nil")
				}
				if !hasRawResp {
					t.Error("expected RawResponse to be present in chunk, but it was nil")
				}
			}
		})
	}
}

// TestProcessAndSendResponse_StoreRawLoggingOnly_StripsRawDataFromErrorChunk verifies
// that when drop-raw context flags are set, raw data is stripped from BifrostError
// payloads embedded in stream chunks, without mutating the shared BifrostError object
// (shared object safety for PostLLMHook goroutines).
func TestProcessAndSendResponse_StoreRawLoggingOnly_StripsRawDataFromErrorChunk(t *testing.T) {
	rawReq := json.RawMessage(`{"model":"gpt-4"}`)
	rawResp := json.RawMessage(`{"error":"rate limit exceeded"}`)

	tests := []struct {
		name           string
		loggingOnly    bool
		expectStripped bool
	}{
		{
			name:           "logging-only flag set: raw data stripped from error chunk",
			loggingOnly:    true,
			expectStripped: true,
		},
		{
			name:           "logging-only flag not set: raw data preserved in error chunk",
			loggingOnly:    false,
			expectStripped: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			if tt.loggingOnly {
				ctx.SetValue(schemas.BifrostContextKeyDropRawRequestFromClient, true)
				ctx.SetValue(schemas.BifrostContextKeyDropRawResponseFromClient, true)
			}

			// Use a postHookRunner that converts the response to a BifrostError with raw data
			bifrostErr := &schemas.BifrostError{
				IsBifrostError: false,
				StatusCode:     schemas.Ptr(429),
				Error:          &schemas.ErrorField{Message: "rate limit exceeded"},
				ExtraFields: schemas.BifrostErrorExtraFields{
					RawRequest:  rawReq,
					RawResponse: rawResp,
				},
			}

			errorRunner := func(ctx *schemas.BifrostContext, resp *schemas.BifrostResponse, err *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
				return nil, bifrostErr
			}

			responseChan := make(chan *schemas.BifrostStreamChunk, 1)
			ProcessAndSendResponse(ctx, errorRunner, &schemas.BifrostResponse{
				ChatResponse: &schemas.BifrostChatResponse{ID: "chatcmpl-001"},
			}, responseChan, nil)

			chunk := <-responseChan
			if chunk.BifrostError == nil {
				t.Fatal("expected non-nil BifrostError in stream chunk")
			}

			hasRawReq := chunk.BifrostError.ExtraFields.RawRequest != nil
			hasRawResp := chunk.BifrostError.ExtraFields.RawResponse != nil

			if tt.expectStripped {
				if hasRawReq {
					t.Error("expected RawRequest to be nil (stripped) in error chunk, but it was present")
				}
				if hasRawResp {
					t.Error("expected RawResponse to be nil (stripped) in error chunk, but it was present")
				}
				// Critical: the original shared BifrostError must NOT have been mutated.
				if bifrostErr.ExtraFields.RawRequest == nil {
					t.Error("original BifrostError.ExtraFields.RawRequest was mutated (nil); shared object must be preserved")
				}
				if bifrostErr.ExtraFields.RawResponse == nil {
					t.Error("original BifrostError.ExtraFields.RawResponse was mutated (nil); shared object must be preserved")
				}
				// The chunk must hold a copy, not the same pointer as the original.
				if chunk.BifrostError == bifrostErr {
					t.Error("chunk.BifrostError is the same pointer as the original; it must be a copy to avoid data races")
				}
			} else {
				if !hasRawReq {
					t.Error("expected RawRequest to be present in error chunk, but it was nil")
				}
				if !hasRawResp {
					t.Error("expected RawResponse to be present in error chunk, but it was nil")
				}
			}
		})
	}
}

// TestShouldSendBackRawRequest verifies that ShouldSendBackRawRequest correctly resolves
// whether providers should capture the raw request body. It covers:
//   - Default (no context flags): returns the provider default
//   - BifrostContextKeyCaptureRawRequest=true in context: always returns true
//   - Logging-only mode: requestWorker sets BifrostContextKeyCaptureRawRequest=true,
//     so the function sees a single flag (no second check needed).
func TestShouldSendBackRawRequest(t *testing.T) {
	tests := []struct {
		name            string
		contextSendBack bool
		providerDefault bool
		want            bool
	}{
		{
			name: "provider default false, no context flag",
			want: false,
		},
		{
			name:            "provider default true, no context flag",
			providerDefault: true,
			want:            true,
		},
		{
			name:            "context SendBack=true overrides provider default false",
			contextSendBack: true,
			want:            true,
		},
		{
			name:            "context SendBack=true with provider default true",
			contextSendBack: true,
			providerDefault: true,
			want:            true,
		},
		{
			// requestWorker sets BifrostContextKeyCaptureRawRequest=true in logging-only
			// mode so a single flag covers both full send-back and logging-only cases.
			name:            "logging-only: context SendBack=true set by requestWorker",
			contextSendBack: true,
			providerDefault: false,
			want:            true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			if tt.contextSendBack {
				ctx.SetValue(schemas.BifrostContextKeyCaptureRawRequest, true)
			}

			got := ShouldSendBackRawRequest(ctx, tt.providerDefault)
			if got != tt.want {
				t.Errorf("ShouldSendBackRawRequest() = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestShouldSendBackRawResponse mirrors TestShouldSendBackRawRequest for the response side.
func TestShouldSendBackRawResponse(t *testing.T) {
	tests := []struct {
		name            string
		contextSendBack bool
		providerDefault bool
		want            bool
	}{
		{
			name: "provider default false, no context flag",
			want: false,
		},
		{
			name:            "provider default true, no context flag",
			providerDefault: true,
			want:            true,
		},
		{
			name:            "context SendBack=true overrides provider default false",
			contextSendBack: true,
			want:            true,
		},
		{
			name:            "context SendBack=true with provider default true",
			contextSendBack: true,
			providerDefault: true,
			want:            true,
		},
		{
			// requestWorker sets BifrostContextKeyCaptureRawResponse=true in logging-only
			// mode so a single flag covers both full send-back and logging-only cases.
			name:            "logging-only: context SendBack=true set by requestWorker",
			contextSendBack: true,
			providerDefault: false,
			want:            true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			if tt.contextSendBack {
				ctx.SetValue(schemas.BifrostContextKeyCaptureRawResponse, true)
			}

			got := ShouldSendBackRawResponse(ctx, tt.providerDefault)
			if got != tt.want {
				t.Errorf("ShouldSendBackRawResponse() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestGetBudgetTokensFromReasoningEffort(t *testing.T) {
	const min = 1024
	const max = 16000

	tests := []struct {
		effort  string
		wantErr bool
		check   func(t *testing.T, budget int)
	}{
		{
			effort: "none",
			check:  func(t *testing.T, budget int) { assertEqual(t, 0, budget, "none effort") },
		},
		{
			effort: "minimal",
			check: func(t *testing.T, budget int) {
				assertRange(t, min, max-1, budget, "minimal")
			},
		},
		{
			effort: "low",
			check: func(t *testing.T, budget int) {
				assertRange(t, min, max-1, budget, "low")
			},
		},
		{
			effort: "medium",
			check: func(t *testing.T, budget int) {
				assertRange(t, min, max-1, budget, "medium")
			},
		},
		{
			effort: "high",
			check: func(t *testing.T, budget int) {
				assertRange(t, min, max-1, budget, "high")
			},
		},
		{
			effort: "xhigh",
			check: func(t *testing.T, budget int) {
				assertRange(t, min, max-1, budget, "xhigh")
			},
		},
		{
			// "max" with ratio=1.0 would produce budget==maxTokens without the cap.
			// Bedrock and Anthropic both require budget_tokens < max_tokens (strict).
			effort: "max",
			check: func(t *testing.T, budget int) {
				if budget >= max {
					t.Errorf("max effort: budget %d must be < maxTokens %d", budget, max)
				}
				assertEqual(t, max-1, budget, "max effort caps at maxTokens-1")
			},
		},
		{
			effort: "unknown",
			check: func(t *testing.T, budget int) {
				assertRange(t, min, max-1, budget, "unknown effort uses safe default")
			},
		},
		{
			// minBudgetTokens > maxTokens — always an error
			effort:  "high",
			wantErr: true,
		},
	}

	for i, tt := range tests {
		t.Run(fmt.Sprintf("%d_%s", i, tt.effort), func(t *testing.T) {
			maxTokens := max
			minTokens := min
			if tt.wantErr {
				minTokens = max + 1
			}
			budget, err := GetBudgetTokensFromReasoningEffort(tt.effort, minTokens, maxTokens)
			if tt.wantErr {
				if err == nil {
					t.Errorf("expected error when minBudgetTokens > maxTokens, got none")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			tt.check(t, budget)
		})
	}
}

func assertEqual(t *testing.T, want, got int, label string) {
	t.Helper()
	if got != want {
		t.Errorf("%s: got %d, want %d", label, got, want)
	}
}

func assertRange(t *testing.T, low, high, got int, label string) {
	t.Helper()
	if got < low || got > high {
		t.Errorf("%s: got %d, want in [%d, %d]", label, got, low, high)
	}
}

// TestExtractProviderResponseHeaders_StripsProviderSecrets verifies that provider auth headers
// Bifrost injects upstream (and some upstreams echo back, e.g. Google's file-download 302) are
// never forwarded to clients via the response header map, while normal headers pass through.
// Regression test for the /genai_passthrough x-goog-api-key leak.
func TestExtractProviderResponseHeaders_StripsProviderSecrets(t *testing.T) {
	resp := &fasthttp.Response{}
	// Provider secrets that must be stripped (case-insensitive).
	resp.Header.Set("x-goog-api-key", "AIzaSyEXAMPLE_SECRET")
	resp.Header.Set("X-Api-Key", "sk-ant-secret")
	resp.Header.Set("Api-Key", "azure-secret")
	resp.Header.Set("Authorization", "Bearer secret-token")
	// Benign headers that must be preserved.
	resp.Header.Set("x-request-id", "req-123")

	headers := ExtractProviderResponseHeaders(resp)

	// fasthttp canonicalizes header keys, so look these up case-insensitively.
	lookup := func(name string) (string, bool) {
		for k, v := range headers {
			if strings.EqualFold(k, name) {
				return v, true
			}
		}
		return "", false
	}

	for _, secret := range []string{"x-goog-api-key", "x-api-key", "api-key", "authorization"} {
		if _, ok := lookup(secret); ok {
			t.Fatalf("provider secret header %q leaked in response headers: %v", secret, headers)
		}
	}
	if v, ok := lookup("x-request-id"); !ok || v != "req-123" {
		t.Fatalf("benign header x-request-id was dropped: %v", headers)
	}
}

// TestExtractPassthroughProviderResponseHeaders verifies that the passthrough
// variant preserves content-type while still blocking transport headers and
// provider secrets. Regression guard for the providerResponseFilterHeaders[kLower] &&
// kLower != "content-type" carve-out.
func TestExtractPassthroughProviderResponseHeaders(t *testing.T) {
	resp := &fasthttp.Response{}
	// content-type must be forwarded.
	resp.Header.Set("Content-Type", "application/json")
	// transport headers that must still be stripped.
	resp.Header.Set("Content-Encoding", "gzip")
	resp.Header.Set("Transfer-Encoding", "chunked")
	resp.Header.Set("Content-Length", "42")
	// provider secrets that must still be stripped.
	resp.Header.Set("x-goog-api-key", "AIzaSyEXAMPLE_SECRET")
	resp.Header.Set("X-Api-Key", "sk-secret")
	resp.Header.Set("Authorization", "Bearer token")
	// benign headers that must be preserved.
	resp.Header.Set("x-request-id", "req-456")

	headers := ExtractPassthroughProviderResponseHeaders(resp)

	lookup := func(name string) (string, bool) {
		for k, v := range headers {
			if strings.EqualFold(k, name) {
				return v, true
			}
		}
		return "", false
	}

	// content-type must pass through.
	if v, ok := lookup("content-type"); !ok || v != "application/json" {
		t.Fatalf("content-type should be forwarded by passthrough extractor, got %q ok=%v", v, ok)
	}
	// transport headers must still be stripped.
	for _, stripped := range []string{"content-encoding", "transfer-encoding", "content-length"} {
		if _, ok := lookup(stripped); ok {
			t.Fatalf("transport header %q should be stripped by passthrough extractor", stripped)
		}
	}
	// provider secrets must still be stripped.
	for _, secret := range []string{"x-goog-api-key", "x-api-key", "authorization"} {
		if _, ok := lookup(secret); ok {
			t.Fatalf("provider secret %q should be stripped by passthrough extractor", secret)
		}
	}
	// benign header must pass through.
	if v, ok := lookup("x-request-id"); !ok || v != "req-456" {
		t.Fatalf("benign header x-request-id was dropped: %v", headers)
	}
}

// providerResponseSensitiveHeaderCases is shared by the three extractor tests below so the
// paths cannot drift apart again. Every "drop" name is credential-bearing under
// schemas.IsSensitiveHeader but absent from providerResponseFilterHeaders, which is exactly the
// gap that let an operator's network_config.extra_headers credential reach inference callers.
var providerResponseSensitiveHeaderCases = []struct {
	name  string
	value string
	drop  bool
	why   string
}{
	// Credential names the fixed list does not enumerate.
	{"X-Provider-Secret", "provider-secret-value", true, "contains \"secret\""},
	{"X-Auth-Token", "auth-token-value", true, "suffix \"-token\""},
	{"X-Session_Token", "session-token-value", true, "suffix \"_token\""},
	{"X-Custom-Api-Key", "custom-api-key-value", true, "contains \"api-key\""},
	{"X-Proxy-Authorization-Hint", "proxy-auth-value", true, "contains \"authorization\""},
	{"Cf-Access-Jwt-Assertion", "signed-jwt-value", true, "prefix \"cf-access-\""},
	{"X-Amzn-Oidc-Data", "oidc-data-value", true, "prefix \"x-amzn-oidc-\""},
	// Names already covered by the fixed list, which must keep working.
	{"X-Goog-Api-Key", "goog-api-key-value", true, "existing denylist entry"},
	{"Authorization", "Bearer token-value", true, "existing denylist entry"},
	// Benign provider headers that callers rely on and must survive.
	{"X-Request-Id", "req-789", false, "benign correlation header"},
	{"Retry-After", "30", false, "benign retry hint"},
	{"X-Ratelimit-Remaining-Requests", "42", false, "benign rate-limit hint"},
}

// lookupHeaderFold finds a header case-insensitively, since fasthttp canonicalizes keys.
func lookupHeaderFold(headers map[string]string, name string) (string, bool) {
	for k, v := range headers {
		if strings.EqualFold(k, name) {
			return v, true
		}
	}
	return "", false
}

// assertSensitiveHeaderCases checks one extractor's output against the shared table.
func assertSensitiveHeaderCases(t *testing.T, extractor string, headers map[string]string) {
	t.Helper()
	for _, tc := range providerResponseSensitiveHeaderCases {
		got, ok := lookupHeaderFold(headers, tc.name)
		if tc.drop && ok {
			t.Errorf("%s: header %q (%s) leaked to the client with value %q", extractor, tc.name, tc.why, got)
		}
		if !tc.drop && (!ok || got != tc.value) {
			t.Errorf("%s: benign header %q (%s) should be forwarded as %q, got %q ok=%v",
				extractor, tc.name, tc.why, tc.value, got, ok)
		}
	}
}

// TestProviderResponseSensitiveHeaderCases_MatchClassifier guards the table itself: every name
// marked drop must really be rejected by shouldFilterProviderResponseHeader, and every name
// marked keep must really be accepted. Without this, a typo in the table would silently weaken
// the three extractor tests below into asserting nothing.
func TestProviderResponseSensitiveHeaderCases_MatchClassifier(t *testing.T) {
	for _, tc := range providerResponseSensitiveHeaderCases {
		lower := strings.ToLower(tc.name)
		if got := shouldFilterProviderResponseHeader(lower); got != tc.drop {
			t.Errorf("shouldFilterProviderResponseHeader(%q) = %v, want %v (%s)", lower, got, tc.drop, tc.why)
		}
	}
}

// TestExtractProviderResponseHeaders_StripsSensitiveCustomHeaders verifies that the response
// filter consults schemas.IsSensitiveHeader and not just the fixed name list, so credential
// headers the list does not enumerate stop reaching inference callers.
func TestExtractProviderResponseHeaders_StripsSensitiveCustomHeaders(t *testing.T) {
	resp := &fasthttp.Response{}
	for _, tc := range providerResponseSensitiveHeaderCases {
		resp.Header.Set(tc.name, tc.value)
	}

	assertSensitiveHeaderCases(t, "ExtractProviderResponseHeaders", ExtractProviderResponseHeaders(resp))
}

// TestExtractPassthroughProviderResponseHeaders_StripsSensitiveCustomHeaders verifies the same
// for the passthrough variant, and that its content-type carve-out is unaffected: content-type
// is not credential-bearing, so the added rule must not change its verdict.
func TestExtractPassthroughProviderResponseHeaders_StripsSensitiveCustomHeaders(t *testing.T) {
	resp := &fasthttp.Response{}
	for _, tc := range providerResponseSensitiveHeaderCases {
		resp.Header.Set(tc.name, tc.value)
	}
	resp.Header.Set("Content-Type", "application/json")

	headers := ExtractPassthroughProviderResponseHeaders(resp)
	assertSensitiveHeaderCases(t, "ExtractPassthroughProviderResponseHeaders", headers)

	if v, ok := lookupHeaderFold(headers, "content-type"); !ok || v != "application/json" {
		t.Fatalf("passthrough content-type carve-out regressed: got %q ok=%v", v, ok)
	}
}

// TestExtractPassthroughProviderResponseHeaders_OmitsMissingContentType verifies that an upstream
// response without content-type yields no content-type, so the stream handler applies its
// text/event-stream fallback instead of fasthttp's text/plain default.
func TestExtractPassthroughProviderResponseHeaders_OmitsMissingContentType(t *testing.T) {
	resp := &fasthttp.Response{}
	raw := "HTTP/1.1 200 OK\r\nX-Request-Id: req-789\r\nContent-Length: 0\r\n\r\n"
	if err := resp.Read(bufio.NewReader(strings.NewReader(raw))); err != nil {
		t.Fatalf("parse response: %v", err)
	}

	headers := ExtractPassthroughProviderResponseHeaders(resp)
	if v, ok := lookupHeaderFold(headers, "content-type"); ok {
		t.Fatalf("missing upstream content-type was reported as %q", v)
	}
	if v, ok := lookupHeaderFold(headers, "x-request-id"); !ok || v != "req-789" {
		t.Fatalf("benign header x-request-id was dropped: %v", headers)
	}

	sent := &fasthttp.Response{}
	raw = "HTTP/1.1 200 OK\r\nContent-Type: text/plain; charset=utf-8\r\nContent-Length: 0\r\n\r\n"
	if err := sent.Read(bufio.NewReader(strings.NewReader(raw))); err != nil {
		t.Fatalf("parse response: %v", err)
	}
	if v, ok := lookupHeaderFold(ExtractPassthroughProviderResponseHeaders(sent), "content-type"); !ok || v != "text/plain; charset=utf-8" {
		t.Fatalf("explicit upstream content-type was not preserved: got %q ok=%v", v, ok)
	}
}

// TestExtractProviderResponseHeadersFromHTTP_StripsSensitiveCustomHeaders verifies the same for
// the net/http extractor used by providers such as Bedrock, which shares the identical filter.
func TestExtractProviderResponseHeadersFromHTTP_StripsSensitiveCustomHeaders(t *testing.T) {
	resp := &http.Response{Header: http.Header{}}
	for _, tc := range providerResponseSensitiveHeaderCases {
		resp.Header.Set(tc.name, tc.value)
	}

	assertSensitiveHeaderCases(t, "ExtractProviderResponseHeadersFromHTTP", ExtractProviderResponseHeadersFromHTTP(resp))
}

// TestProviderResponseExtractors_AgreeOnSensitiveHeaders pins the three extractors to the same
// verdict for every name in the table. They previously shared only a map literal, which is how
// the credential rule could be added to one definition of "sensitive" (telemetry redaction) and
// not to this one. This test fails if any future change filters one path but not the others.
func TestProviderResponseExtractors_AgreeOnSensitiveHeaders(t *testing.T) {
	fastResp := &fasthttp.Response{}
	httpResp := &http.Response{Header: http.Header{}}
	for _, tc := range providerResponseSensitiveHeaderCases {
		fastResp.Header.Set(tc.name, tc.value)
		httpResp.Header.Set(tc.name, tc.value)
	}

	standard := ExtractProviderResponseHeaders(fastResp)
	passthrough := ExtractPassthroughProviderResponseHeaders(fastResp)
	fromHTTP := ExtractProviderResponseHeadersFromHTTP(httpResp)

	for _, tc := range providerResponseSensitiveHeaderCases {
		_, inStandard := lookupHeaderFold(standard, tc.name)
		_, inPassthrough := lookupHeaderFold(passthrough, tc.name)
		_, inFromHTTP := lookupHeaderFold(fromHTTP, tc.name)
		if inStandard != inPassthrough || inStandard != inFromHTTP {
			t.Errorf("extractors disagree on %q (%s): standard=%v passthrough=%v fromHTTP=%v",
				tc.name, tc.why, inStandard, inPassthrough, inFromHTTP)
		}
	}
}

func TestStripThoughtSignature(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"no separator", "call_abc123", "call_abc123"},
		{"gemini embedded signature", "search_ts_QUJDREVG", "search"},
		{"base id is also a gemini id", "fc_123_ts_QUJD", "fc_123"},
		{"separator only", "_ts_QUJD", ""},
		{"empty", "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := StripThoughtSignature(tc.in); got != tc.want {
				t.Errorf("StripThoughtSignature(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestSanitizeAnthropicToolUseID(t *testing.T) {
	cases := []struct {
		name string
		in   string
	}{
		{"empty", ""},
		{"already valid", "call_abc123_XYZ-9"},
		{"kimi-style colon and dot", "functions.Bash:0"},
		{"gemini-style slash", "projects/foo/tool/1"},
		{"only unsafe chars", "::.."},
		{"long id with one unsafe char", "a-very-long-tool-call-identifier-that-goes-on-and-on:0"},
		{"long id with many unsafe chars", strings.Repeat("segment.with.dots/and:colons/", 5)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := SanitizeAnthropicToolUseID(tc.in)

			// Anthropic's pattern requires at least one character, so an already-valid,
			// non-empty id is the only case left unchanged; everything else (including
			// the empty string) must be rewritten to a non-empty, conforming id.
			if tc.in != "" && !anthropicUnsafeToolUseIDCharRegex.MatchString(tc.in) {
				if got != tc.in {
					t.Errorf("SanitizeAnthropicToolUseID(%q) = %q, want unchanged", tc.in, got)
				}
				return
			}
			if got == "" {
				t.Errorf("SanitizeAnthropicToolUseID(%q) = empty, want a non-empty conforming id", tc.in)
			}
			if anthropicUnsafeToolUseIDCharRegex.MatchString(got) {
				t.Errorf("SanitizeAnthropicToolUseID(%q) = %q, still contains unsafe characters", tc.in, got)
			}
			if len(got) > maxSanitizedAnthropicToolUseIDLen {
				t.Errorf("SanitizeAnthropicToolUseID(%q) = %q (len %d), exceeds %d-char cap", tc.in, got, len(got), maxSanitizedAnthropicToolUseIDLen)
			}
			if got2 := SanitizeAnthropicToolUseID(tc.in); got2 != got {
				t.Errorf("SanitizeAnthropicToolUseID(%q) is not deterministic: %q != %q", tc.in, got, got2)
			}
		})
	}

	// A tool_use id and its matching tool_result id must sanitize identically,
	// since Anthropic requires them to reference the same value.
	toolUseID := "functions.get_weather:0"
	if SanitizeAnthropicToolUseID(toolUseID) != SanitizeAnthropicToolUseID(toolUseID) {
		t.Error("matching tool_use/tool_result ids diverged after sanitization")
	}

	// Distinct ids that collapse to the same replaced-character skeleton must
	// still sanitize to distinct values (hash is computed on the original id).
	if SanitizeAnthropicToolUseID("functions.Bash:0") == SanitizeAnthropicToolUseID("functions.Bash:1") {
		t.Error("distinct tool ids sanitized to the same value")
	}
}

func TestSanitizeAnthropicToolUseIDPtr(t *testing.T) {
	if got := SanitizeAnthropicToolUseIDPtr(nil); got != nil {
		t.Errorf("SanitizeAnthropicToolUseIDPtr(nil) = %v, want nil", got)
	}

	id := "functions.Bash:0"
	got := SanitizeAnthropicToolUseIDPtr(&id)
	if got == nil {
		t.Fatal("SanitizeAnthropicToolUseIDPtr returned nil for non-nil input")
	}
	if *got != SanitizeAnthropicToolUseID(id) {
		t.Errorf("SanitizeAnthropicToolUseIDPtr(%q) = %q, want %q", id, *got, SanitizeAnthropicToolUseID(id))
	}
}

// finalizerTestTracer is a minimal schemas.Tracer that models only the
// deferred-span lifecycle: a span stays parked until ClearDeferredSpan runs.
// It records the status passed to EndSpan so tests can assert span outcomes,
// and reports chunks as the parked span's counted chunks.
type finalizerTestTracer struct {
	schemas.NoOpTracer
	parked    bool
	chunks    int
	endStatus schemas.SpanStatus
}

func (t *finalizerTestTracer) GetDeferredSpanHandle(_ string) schemas.SpanHandle {
	if t.parked {
		return struct{}{} // any non-nil handle
	}
	return nil
}

func (t *finalizerTestTracer) GetAccumulatedChunks(_ string) (*schemas.BifrostResponse, int64, int) {
	return nil, 0, t.chunks
}

func (t *finalizerTestTracer) ClearDeferredSpan(_ string) { t.parked = false }

func (t *finalizerTestTracer) EndSpan(_ schemas.SpanHandle, status schemas.SpanStatus, _ string) {
	t.endStatus = status
}

func newFinalizerTestContext(tracer *finalizerTestTracer) *schemas.BifrostContext {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyTracer, tracer)
	ctx.SetValue(schemas.BifrostContextKeyTraceID, "trace-1")
	return ctx
}

// A streaming goroutine that exits without reaching the final-chunk path (a
// failed final send with a live context, or a mid-stream death) must not leak
// its deferred span. CloseStream runs on every goroutine exit and clears it.
func TestCloseStream_ClearsOrphanedDeferredSpan(t *testing.T) {
	tracer := &finalizerTestTracer{parked: true, chunks: 1}
	ctx := newFinalizerTestContext(tracer)

	CloseStream(ctx, make(chan *schemas.BifrostStreamChunk))

	if tracer.GetDeferredSpanHandle("trace-1") != nil {
		t.Error("deferred span should be cleared when the streaming goroutine closes its stream")
	}
}

// After the close the trace's deferred span may already be the next attempt's,
// so the finalizer safety net must leave spans alone and only run the finalizer.
func TestEnsureStreamFinalizerCalled_LeavesDeferredSpanAlone(t *testing.T) {
	tracer := &finalizerTestTracer{parked: true, chunks: 1}
	ctx := newFinalizerTestContext(tracer)

	calls := 0
	EnsureStreamFinalizerCalled(ctx, func(context.Context) { calls++ })

	if tracer.GetDeferredSpanHandle("trace-1") == nil || tracer.endStatus != "" {
		t.Error("EnsureStreamFinalizerCalled must not complete a deferred span")
	}
	if calls != 1 {
		t.Errorf("finalizer should run exactly once, ran %d times", calls)
	}
}

// A stream that exits with its span parked and no terminal chunk
// (StreamEndIndicator unset) died mid-flight and must be marked failed — not OK.
func TestCloseStream_IncompleteStreamMarkedError(t *testing.T) {
	tracer := &finalizerTestTracer{parked: true, chunks: 1}
	ctx := newFinalizerTestContext(tracer)
	// StreamEndIndicator deliberately unset: the stream never reached its end.

	CloseStream(ctx, make(chan *schemas.BifrostStreamChunk))

	if tracer.endStatus != schemas.SpanStatusError {
		t.Errorf("incomplete stream should end as %q, got %q", schemas.SpanStatusError, tracer.endStatus)
	}
}

// An unended stream that produced no chunk is the retry loop's empty stream: its
// span is left for the retry loop to end, without a fabricated error.
func TestCloseStream_LeavesChunklessStreamToRetryLoop(t *testing.T) {
	tracer := &finalizerTestTracer{parked: true}
	ctx := newFinalizerTestContext(tracer)

	CloseStream(ctx, make(chan *schemas.BifrostStreamChunk))

	if tracer.GetDeferredSpanHandle("trace-1") == nil || tracer.endStatus != "" {
		t.Errorf("a chunkless stream's span must stay for the retry loop, got status %q", tracer.endStatus)
	}
}

// A stream that reached its terminal chunk (StreamEndIndicator set) but was left
// parked — e.g. the final send failed — succeeded at the LLM level and must keep
// its OK status, never a fabricated error.
func TestCloseStream_CompletedStreamKeepsOkStatus(t *testing.T) {
	tracer := &finalizerTestTracer{parked: true, chunks: 1}
	ctx := newFinalizerTestContext(tracer)
	ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)

	CloseStream(ctx, make(chan *schemas.BifrostStreamChunk))

	if tracer.endStatus != schemas.SpanStatusOk {
		t.Errorf("completed-but-undelivered stream should end as %q, got %q", schemas.SpanStatusOk, tracer.endStatus)
	}
}

// When the terminal path already cleared the span (the common case), the
// finalizer must still run exactly once.
func TestEnsureStreamFinalizerCalled_NoParkedSpan_StillRunsFinalizerOnce(t *testing.T) {
	tracer := &finalizerTestTracer{parked: false}
	ctx := newFinalizerTestContext(tracer)

	calls := 0
	EnsureStreamFinalizerCalled(ctx, func(context.Context) { calls++ })

	if calls != 1 {
		t.Errorf("finalizer should run exactly once on the no-op path, ran %d times", calls)
	}
}

// Fix A: when the final chunk's send fails with the context still alive (a closed
// consumer channel), ProcessAndSendResponse must still complete the deferred span
// with its real (success) outcome rather than strand it.
func TestProcessAndSendResponse_CompletesSpanWhenFinalSendFails(t *testing.T) {
	tracer := &finalizerTestTracer{parked: true}

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyTracer, tracer)
	ctx.SetValue(schemas.BifrostContextKeyTraceID, "trace-1")
	ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true) // final chunk

	// A closed channel makes GateSendChunk fail while the context is still alive.
	responseChan := make(chan *schemas.BifrostStreamChunk)
	close(responseChan)

	passthrough := func(_ *schemas.BifrostContext, resp *schemas.BifrostResponse, err *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
		return resp, err
	}

	ProcessAndSendResponse(ctx, passthrough, &schemas.BifrostResponse{}, responseChan, func(context.Context) {})

	if tracer.GetDeferredSpanHandle("trace-1") != nil {
		t.Error("deferred span must be completed even when the final chunk send fails")
	}
	if tracer.endStatus != schemas.SpanStatusOk {
		t.Errorf("successful stream whose delivery failed should end as %q, got %q", schemas.SpanStatusOk, tracer.endStatus)
	}
}

// A read error (an idle timeout) on the final chunk ends the span as failed and runs
// the post-hook finalizer before CloseStream, not as OK from CloseStream's safety net.
func TestProcessAndSendError_CompletesSpanAsError(t *testing.T) {
	for name, skip := range map[string]bool{"sent": false, "skipped by a plugin": true} {
		t.Run(name, func(t *testing.T) {
			tracer := &finalizerTestTracer{parked: true, chunks: 1}
			ctx := newFinalizerTestContext(tracer)
			ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
			hook := func(_ *schemas.BifrostContext, resp *schemas.BifrostResponse, err *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
				if skip {
					err.StreamControl = &schemas.StreamControl{SkipStream: schemas.Ptr(true)}
				}
				return resp, err
			}
			calls := 0
			finalizer := func(context.Context) { calls++ }
			responseChan := make(chan *schemas.BifrostStreamChunk, 1)

			ProcessAndSendError(ctx, hook, ErrStreamIdleTimeout, responseChan, nil, finalizer)

			if tracer.GetDeferredSpanHandle("trace-1") != nil {
				t.Fatal("deferred span must be completed by ProcessAndSendError, not left for CloseStream")
			}
			if tracer.endStatus != schemas.SpanStatusError {
				t.Fatalf("read error should end the span as %q, got %q", schemas.SpanStatusError, tracer.endStatus)
			}
			if calls != 1 {
				t.Fatalf("post-hook finalizer should run before the stream closes, ran %d times", calls)
			}

			CloseStream(ctx, responseChan)
			if tracer.endStatus != schemas.SpanStatusError {
				t.Errorf("CloseStream overwrote the span status with %q", tracer.endStatus)
			}
		})
	}
}

// TestProviderSendsDoneMarker guards the stream termination switch: a provider
// missing from the non-DONE case would make the stream loop in
// core/providers/openai/openai.go wait indefinitely for a [DONE] marker it never sends.
func TestProviderSendsDoneMarker(t *testing.T) {
	tests := []struct {
		provider schemas.ModelProvider
		want     bool
	}{
		// Providers that don't send a [DONE] marker; stream ends on finish_reason.
		{schemas.Cerebras, false},
		{schemas.Perplexity, false},
		// Providers that do send a [DONE] marker.
		{schemas.OpenAI, true},
		// Bedrock Mantle sends [DONE] and, with include_usage, a usage-only chunk after
		// finish_reason. schemas.Bedrock only reaches this loop via the legacy Mantle route.
		{schemas.Bedrock, true},
		{schemas.BedrockMantle, true},
		{schemas.Azure, true},
		{schemas.Anthropic, true},
		{schemas.Groq, true},
		{schemas.OpenRouter, true},
		// HuggingFace's router does send [DONE]. It was previously listed as not
		// sending one, which made the stream loop break on finish_reason and drop
		// the trailing usage-only chunk that several inference providers emit
		// after it, leaving the stream with zero tokens and zero cost.
		{schemas.HuggingFace, true},
	}

	for _, tt := range tests {
		t.Run(string(tt.provider), func(t *testing.T) {
			if got := ProviderSendsDoneMarker(nil, tt.provider); got != tt.want {
				t.Errorf("ProviderSendsDoneMarker(%s) = %v, want %v", tt.provider, got, tt.want)
			}
		})
	}
}

// TestProviderSendsDoneMarkerCustomProviderOptIn covers custom_provider_config.does_not_send_done_marker,
// which core stamps on the context per attempt. An OpenAI-compatible upstream that ends its stream on
// finish_reason without [DONE] otherwise keeps the read loop open for as long as it sends SSE heartbeats,
// since heartbeat bytes reset the idle timeout without making semantic progress.
func TestProviderSendsDoneMarkerCustomProviderOptIn(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

	if !ProviderSendsDoneMarker(ctx, schemas.OpenAI) {
		t.Fatal("without the opt-in, an OpenAI-based custom provider must still wait for [DONE]")
	}

	ctx.SetValue(schemas.BifrostContextKeyDoesNotSendDoneMarker, true)
	if ProviderSendsDoneMarker(ctx, schemas.OpenAI) {
		t.Error("opt-in must end the stream on finish_reason instead of waiting for [DONE]")
	}
	// The opt-in only ever ends the loop earlier; it can never make a provider that
	// already terminates on finish_reason start waiting for a marker it never sends.
	if ProviderSendsDoneMarker(ctx, schemas.Cerebras) {
		t.Error("opt-in must not flip a provider that never sends [DONE] back to waiting for one")
	}

	// A fallback attempt onto a provider without the opt-in clears the key.
	ctx.ClearValue(schemas.BifrostContextKeyDoesNotSendDoneMarker)
	if !ProviderSendsDoneMarker(ctx, schemas.OpenAI) {
		t.Error("cleared opt-in must fall back to the built-in provider default")
	}
}

// namespaceFunctionTool builds a nested function tool for a namespace fixture.
func namespaceFunctionTool(name string) schemas.ResponsesTool {
	return schemas.ResponsesTool{
		Type:                  schemas.ResponsesToolTypeFunction,
		Name:                  new(name),
		Description:           new("Run JavaScript"),
		ResponsesToolFunction: &schemas.ResponsesToolFunction{},
	}
}

// namespaceTool builds a namespace tool wrapping the given nested tools.
func namespaceTool(name string, nested ...schemas.ResponsesTool) schemas.ResponsesTool {
	return schemas.ResponsesTool{
		Type:                   schemas.ResponsesToolTypeNamespace,
		Name:                   new(name),
		ResponsesToolNamespace: &schemas.ResponsesToolNamespace{Tools: nested},
	}
}

// issue7048Request is the reproduction from GitHub issue #7048: two namespaces that
// both contain a function named "js". Flattening without a prefix produces two
// top-level tools named "js", which the upstream rejects with "Tool names must be
// unique".
func issue7048Request() *schemas.BifrostResponsesRequest {
	return &schemas.BifrostResponsesRequest{
		Provider: schemas.DeepSeek,
		Model:    "deepseek-v4.1-flash",
		Input: []schemas.ResponsesMessage{{
			Role:    new(schemas.ResponsesInputMessageRoleUser),
			Content: &schemas.ResponsesMessageContent{ContentStr: new("Test the tools")},
		}},
		Params: &schemas.ResponsesParameters{
			Tools: []schemas.ResponsesTool{
				namespaceTool("namespace_a", namespaceFunctionTool("js")),
				namespaceTool("namespace_b", namespaceFunctionTool("js")),
			},
		},
	}
}

func toolNames(tools []schemas.ResponsesTool) []string {
	names := make([]string, 0, len(tools))
	for _, tool := range tools {
		if tool.Name != nil {
			names = append(names, *tool.Name)
		} else {
			names = append(names, "")
		}
	}
	return names
}

func TestFlattenResponsesNamespaceTools_IssuePayloadGetsUniquePrefixedNames(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	req := issue7048Request()

	out, bifrostErr := FlattenResponsesNamespaceTools(ctx, req)
	if bifrostErr != nil {
		t.Fatalf("unexpected error: %v", bifrostErr.Error.Message)
	}
	if out == req {
		t.Fatal("a flattening attempt must dispatch a copy, not the shared request")
	}

	got := toolNames(out.Params.Tools)
	want := []string{"namespace_a__js", "namespace_b__js"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("flattened tool names = %v, want %v", got, want)
	}
	for _, tool := range out.Params.Tools {
		if tool.Type != schemas.ResponsesToolTypeFunction {
			t.Errorf("flattened tool %q has type %q, want function", *tool.Name, tool.Type)
		}
	}

	aliases := out.NamespaceToolAliases
	if aliases["namespace_a__js"] != (schemas.NamespaceToolAlias{Namespace: "namespace_a", Name: "js"}) {
		t.Errorf("alias map missing namespace_a__js, got %+v", aliases)
	}
	if aliases["namespace_b__js"] != (schemas.NamespaceToolAlias{Namespace: "namespace_b", Name: "js"}) {
		t.Errorf("alias map missing namespace_b__js, got %+v", aliases)
	}

	// Fallback isolation: the shared request still carries the caller's namespaces.
	if len(req.Params.Tools) != 2 || req.Params.Tools[0].Type != schemas.ResponsesToolTypeNamespace {
		t.Fatalf("the shared request was mutated: %v", toolNames(req.Params.Tools))
	}
}

func TestFlattenResponsesNamespaceTools_NoNamespaceReturnsSamePointer(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	req := issue7048Request()
	req.Params.Tools = []schemas.ResponsesTool{namespaceFunctionTool("plain")}

	out, bifrostErr := FlattenResponsesNamespaceTools(ctx, req)
	if bifrostErr != nil {
		t.Fatalf("unexpected error: %v", bifrostErr.Error.Message)
	}
	if out != req {
		t.Fatal("a request without namespace tools must pass through untouched")
	}
	if out.NamespaceToolAliases != nil {
		t.Fatal("no alias map may be set when nothing was flattened")
	}
}

// The alias map rides on the prepared copy only. The shared request, which survives
// across retries and fallbacks, never carries one, so a later attempt on a wire that
// accepts namespaces has nothing to restore.
func TestFlattenResponsesNamespaceTools_AliasesLiveOnThePreparedCopyOnly(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	req := issue7048Request()

	out, bifrostErr := FlattenResponsesNamespaceTools(ctx, req)
	if bifrostErr != nil {
		t.Fatalf("unexpected error: %v", bifrostErr.Error.Message)
	}
	if len(out.NamespaceToolAliases) != 2 {
		t.Fatalf("the prepared copy must carry the alias map, got %v", out.NamespaceToolAliases)
	}
	if req.NamespaceToolAliases != nil {
		t.Fatal("the shared request must never carry an alias map")
	}
}

func TestFlattenResponsesNamespaceTools_RewritesInputHistoryAndToolChoice(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	req := issue7048Request()
	req.Params.Tools = []schemas.ResponsesTool{
		namespaceTool("namespace_a", namespaceFunctionTool("js")),
		namespaceTool("namespace_b", namespaceFunctionTool("js_reset")),
	}
	// Second turn: the caller echoes the namespaced call OpenAI-style, plus its output.
	req.Input = append(req.Input,
		schemas.ResponsesMessage{
			Type: new(schemas.ResponsesMessageTypeFunctionCall),
			ResponsesToolMessage: &schemas.ResponsesToolMessage{
				CallID:    new("call_1"),
				Name:      new("js"),
				Namespace: new("namespace_a"),
				Arguments: new("{}"),
			},
		},
		schemas.ResponsesMessage{
			Type: new(schemas.ResponsesMessageTypeFunctionCallOutput),
			ResponsesToolMessage: &schemas.ResponsesToolMessage{
				CallID: new("call_1"),
				Output: &schemas.ResponsesToolMessageOutputStruct{ResponsesToolCallOutputStr: new("ok")},
			},
		},
	)
	req.Params.ToolChoice = &schemas.ResponsesToolChoice{ResponsesToolChoiceStruct: &schemas.ResponsesToolChoiceStruct{
		Type: schemas.ResponsesToolChoiceTypeFunction,
		Name: new("js_reset"),
	}}

	out, bifrostErr := FlattenResponsesNamespaceTools(ctx, req)
	if bifrostErr != nil {
		t.Fatalf("unexpected error: %v", bifrostErr.Error.Message)
	}

	call := out.Input[1].ResponsesToolMessage
	if call.Name == nil || *call.Name != "namespace_a__js" || call.Namespace != nil {
		t.Fatalf("history function_call not re-aliased: name=%v namespace=%v", call.Name, call.Namespace)
	}
	if out.Input[2].ResponsesToolMessage.Output == nil {
		t.Fatal("function_call_output must pass through untouched")
	}
	if got := *out.Params.ToolChoice.ResponsesToolChoiceStruct.Name; got != "namespace_b__js_reset" {
		t.Fatalf("tool_choice name = %q, want namespace_b__js_reset", got)
	}

	// The shared request keeps the caller's shape.
	orig := req.Input[1].ResponsesToolMessage
	if *orig.Name != "js" || orig.Namespace == nil || *orig.Namespace != "namespace_a" {
		t.Fatal("the shared request's history was mutated")
	}
	if *req.Params.ToolChoice.ResponsesToolChoiceStruct.Name != "js_reset" {
		t.Fatal("the shared request's tool_choice was mutated")
	}
}

func TestFlattenResponsesNamespaceTools_ResidualDuplicateReturns400(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	req := issue7048Request()
	req.Params.Tools = []schemas.ResponsesTool{
		namespaceTool("a", namespaceFunctionTool("x")),
		namespaceFunctionTool("a__x"),
	}

	out, bifrostErr := FlattenResponsesNamespaceTools(ctx, req)
	if bifrostErr == nil {
		t.Fatalf("expected a 400, got tools %v", toolNames(out.Params.Tools))
	}
	if bifrostErr.StatusCode == nil || *bifrostErr.StatusCode != 400 {
		t.Fatalf("status = %v, want 400", bifrostErr.StatusCode)
	}
	if !strings.Contains(bifrostErr.Error.Message, `"a__x"`) {
		t.Fatalf("error message should name the colliding tool, got %q", bifrostErr.Error.Message)
	}
}

func TestFlattenResponsesNamespaceTools_AmbiguousToolChoiceReturns400(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	req := issue7048Request()
	req.Params.ToolChoice = &schemas.ResponsesToolChoice{ResponsesToolChoiceStruct: &schemas.ResponsesToolChoiceStruct{
		Type: schemas.ResponsesToolChoiceTypeFunction,
		Name: new("js"),
	}}

	_, bifrostErr := FlattenResponsesNamespaceTools(ctx, req)
	if bifrostErr == nil || bifrostErr.StatusCode == nil || *bifrostErr.StatusCode != 400 {
		t.Fatalf("expected a 400 for a tool_choice that matches two namespaces, got %+v", bifrostErr)
	}
	if !strings.Contains(bifrostErr.Error.Message, "namespace_a") || !strings.Contains(bifrostErr.Error.Message, "namespace_b") {
		t.Fatalf("error should list both namespaces, got %q", bifrostErr.Error.Message)
	}
}

func TestFlattenResponsesNamespaceTools_DropsNonFunctionNestedTools(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	req := issue7048Request()
	req.Params.Tools = []schemas.ResponsesTool{
		namespaceTool("a", namespaceFunctionTool("x"), schemas.ResponsesTool{Type: schemas.ResponsesToolTypeWebSearch}),
		namespaceTool("", namespaceFunctionTool("orphan")),
	}

	out, bifrostErr := FlattenResponsesNamespaceTools(ctx, req)
	if bifrostErr != nil {
		t.Fatalf("unexpected error: %v", bifrostErr.Error.Message)
	}
	if got := toolNames(out.Params.Tools); strings.Join(got, ",") != "a__x" {
		t.Fatalf("flattened tool names = %v, want [a__x]", got)
	}
	dropped, _ := ctx.Value(schemas.BifrostContextKeyDroppedUnsupportedTools).([]string)
	if len(dropped) != 2 {
		t.Fatalf("dropped tools = %v, want the nested web_search and the nameless namespace", dropped)
	}
}

// Codex >= 0.147 wraps its default tools in a namespace literally named
// "functions" (openai/codex#37022), which it treats as identical to no namespace.
// Bedrock Mantle reserves that name and 400s. Unwrapping is identity-preserving,
// so it runs for every provider, before the support check.
func TestUnwrapDefaultNamespaceTools(t *testing.T) {
	codexExec := schemas.ResponsesTool{
		Type:                schemas.ResponsesToolTypeCustom,
		Name:                new("exec"),
		ResponsesToolCustom: &schemas.ResponsesToolCustom{},
	}
	functionsNS := namespaceTool("functions", codexExec, namespaceFunctionTool("wait"))
	collab := namespaceTool("collaboration", namespaceFunctionTool("spawn"))

	t.Run("hoists nested tools verbatim and keeps other namespaces", func(t *testing.T) {
		req := issue7048Request()
		req.Params.Tools = []schemas.ResponsesTool{functionsNS, collab, namespaceFunctionTool("plain")}

		out, bifrostErr := UnwrapDefaultNamespaceTools(req)
		if bifrostErr != nil {
			t.Fatalf("unexpected error: %v", bifrostErr.Error.Message)
		}
		if out == req {
			t.Fatal("an unwrapping attempt must dispatch a copy, not the shared request")
		}
		got := toolNames(out.Params.Tools)
		if strings.Join(got, ",") != "exec,wait,collaboration,plain" {
			t.Fatalf("tool names = %v, want [exec wait collaboration plain]", got)
		}
		if out.Params.Tools[0].Type != schemas.ResponsesToolTypeCustom {
			t.Errorf("custom nested tool must keep its type, got %q", out.Params.Tools[0].Type)
		}
		if out.Params.Tools[2].Type != schemas.ResponsesToolTypeNamespace {
			t.Errorf("a non-default namespace must be left intact, got %q", out.Params.Tools[2].Type)
		}
		if len(req.Params.Tools) != 3 || req.Params.Tools[0].Type != schemas.ResponsesToolTypeNamespace {
			t.Fatal("the shared request was mutated")
		}
	})

	t.Run("no functions namespace returns the same pointer", func(t *testing.T) {
		req := issue7048Request()
		req.Params.Tools = []schemas.ResponsesTool{collab}
		out, bifrostErr := UnwrapDefaultNamespaceTools(req)
		if bifrostErr != nil || out != req {
			t.Fatal("a request without a functions namespace must pass through untouched")
		}
	})

	t.Run("prepends the namespace description like flatten does", func(t *testing.T) {
		described := functionsNS
		described.Description = new("Default tools for this session")
		req := issue7048Request()
		req.Params.Tools = []schemas.ResponsesTool{described}

		out, bifrostErr := UnwrapDefaultNamespaceTools(req)
		if bifrostErr != nil {
			t.Fatalf("unexpected error: %v", bifrostErr.Error.Message)
		}
		wait := out.Params.Tools[1]
		if wait.Description == nil || *wait.Description != "Default tools for this session\n\nRun JavaScript" {
			t.Fatalf("hoisted member description = %v, want the namespace description prepended", wait.Description)
		}
		if orig := req.Params.Tools[0].ResponsesToolNamespace.Tools[1].Description; orig == nil || *orig != "Run JavaScript" {
			t.Fatal("the shared request's nested tool description was mutated")
		}
	})

	t.Run("duplicate against a top-level tool is a 400", func(t *testing.T) {
		req := issue7048Request()
		req.Params.Tools = []schemas.ResponsesTool{functionsNS, namespaceFunctionTool("wait")}
		_, bifrostErr := UnwrapDefaultNamespaceTools(req)
		if bifrostErr == nil || bifrostErr.StatusCode == nil || *bifrostErr.StatusCode != 400 {
			t.Fatalf("expected a 400 for a name duplicated after unwrapping, got %+v", bifrostErr)
		}
	})
}

// The namespace's own description is context the nested tool loses when it is
// hoisted, so it is prepended, blank-line separated, the way LiteLLM does it.
func TestFlattenResponsesNamespaceTools_PrependsNamespaceDescription(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	described := namespaceTool("crm", namespaceFunctionTool("lookup"))
	described.Description = new("CRM tools for customer lookup")
	bare := namespaceFunctionTool("undescribed")
	bare.Description = nil
	describedOnlyNS := namespaceTool("billing", bare)
	describedOnlyNS.Description = new("Billing tools")
	req := issue7048Request()
	req.Params.Tools = []schemas.ResponsesTool{
		described,
		describedOnlyNS,
		namespaceTool("nodesc", namespaceFunctionTool("run")),
	}

	out, bifrostErr := FlattenResponsesNamespaceTools(ctx, req)
	if bifrostErr != nil {
		t.Fatalf("unexpected error: %v", bifrostErr.Error.Message)
	}
	want := map[string]string{
		"crm__lookup":          "CRM tools for customer lookup\n\nRun JavaScript",
		"billing__undescribed": "Billing tools",
		"nodesc__run":          "Run JavaScript",
	}
	for _, tool := range out.Params.Tools {
		if tool.Description == nil {
			t.Errorf("%s: description is nil", *tool.Name)
			continue
		}
		if *tool.Description != want[*tool.Name] {
			t.Errorf("%s: description = %q, want %q", *tool.Name, *tool.Description, want[*tool.Name])
		}
	}
	if *req.Params.Tools[0].ResponsesToolNamespace.Tools[0].Description != "Run JavaScript" {
		t.Fatal("the shared request's nested tool description was mutated")
	}
}

// A model sometimes calls the bare nested name even though the definition was
// prefixed. When that bare name lives in exactly one namespace and is not a
// top-level tool, it is restored to that namespace; otherwise it is left alone.
func TestRestoreResponsesNamespaceToolCalls_BareNameFallback(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	req := issue7048Request()
	req.Params.Tools = []schemas.ResponsesTool{
		namespaceTool("namespace_a", namespaceFunctionTool("js"), namespaceFunctionTool("unique_fn")),
		namespaceTool("namespace_b", namespaceFunctionTool("js"), namespaceFunctionTool("shadowed")),
		namespaceFunctionTool("shadowed"),
	}
	prepared, bifrostErr := FlattenResponsesNamespaceTools(ctx, req)
	if bifrostErr != nil {
		t.Fatalf("unexpected error: %v", bifrostErr.Error.Message)
	}
	call := func(name string) schemas.ResponsesMessage {
		return schemas.ResponsesMessage{
			Type:                 new(schemas.ResponsesMessageTypeFunctionCall),
			ResponsesToolMessage: &schemas.ResponsesToolMessage{CallID: new("c"), Name: new(name), Arguments: new("{}")},
		}
	}
	resp := &schemas.BifrostResponse{ResponsesResponse: &schemas.BifrostResponsesResponse{
		Output: []schemas.ResponsesMessage{call("unique_fn"), call("js"), call("shadowed")},
	}}

	restoreResponsesNamespaceToolCalls(prepared.NamespaceToolAliases, prepared.PlaintextToolArgs, resp)

	out := resp.ResponsesResponse.Output
	if *out[0].Name != "unique_fn" || out[0].Namespace == nil || *out[0].Namespace != "namespace_a" {
		t.Errorf("unique bare name: got name=%q namespace=%v, want unique_fn in namespace_a", *out[0].Name, out[0].Namespace)
	}
	if out[1].Namespace != nil {
		t.Errorf("ambiguous bare name js must not be assigned a namespace, got %q", *out[1].Namespace)
	}
	if out[2].Namespace != nil {
		t.Errorf("a bare name that is also a top-level tool must not be assigned a namespace, got %q", *out[2].Namespace)
	}
}

func TestRestoreResponsesNamespaceToolCalls(t *testing.T) {
	aliasesFor := func(withAliases bool) map[string]schemas.NamespaceToolAlias {
		if !withAliases {
			return nil
		}
		return map[string]schemas.NamespaceToolAlias{"namespace_a__js": {Namespace: "namespace_a", Name: "js"}}
	}
	functionCall := func(name string) schemas.ResponsesMessage {
		return schemas.ResponsesMessage{
			Type:                 new(schemas.ResponsesMessageTypeFunctionCall),
			ResponsesToolMessage: &schemas.ResponsesToolMessage{CallID: new("call_1"), Name: new(name), Arguments: new("{}")},
		}
	}
	assertRestored := func(t *testing.T, msg *schemas.ResponsesMessage) {
		t.Helper()
		if msg.Name == nil || *msg.Name != "js" || msg.Namespace == nil || *msg.Namespace != "namespace_a" {
			t.Fatalf("function_call not restored: name=%v namespace=%v", msg.Name, msg.Namespace)
		}
	}

	t.Run("unary output", func(t *testing.T) {
		resp := &schemas.BifrostResponse{ResponsesResponse: &schemas.BifrostResponsesResponse{
			Output: []schemas.ResponsesMessage{functionCall("namespace_a__js"), functionCall("plain")},
		}}
		restoreResponsesNamespaceToolCalls(aliasesFor(true), false, resp)
		assertRestored(t, &resp.ResponsesResponse.Output[0])
		if plain := resp.ResponsesResponse.Output[1]; *plain.Name != "plain" || plain.Namespace != nil {
			t.Fatal("a tool that was never aliased must not be touched")
		}
	})

	t.Run("stream output_item.added", func(t *testing.T) {
		item := functionCall("namespace_a__js")
		resp := &schemas.BifrostResponse{ResponsesStreamResponse: &schemas.BifrostResponsesStreamResponse{
			Type: schemas.ResponsesStreamResponseTypeOutputItemAdded,
			Item: &item,
		}}
		restoreResponsesNamespaceToolCalls(aliasesFor(true), false, resp)
		assertRestored(t, resp.ResponsesStreamResponse.Item)
	})

	t.Run("stream response.completed", func(t *testing.T) {
		resp := &schemas.BifrostResponse{ResponsesStreamResponse: &schemas.BifrostResponsesStreamResponse{
			Type:     schemas.ResponsesStreamResponseTypeCompleted,
			Response: &schemas.BifrostResponsesResponse{Output: []schemas.ResponsesMessage{functionCall("namespace_a__js")}},
		}}
		restoreResponsesNamespaceToolCalls(aliasesFor(true), false, resp)
		assertRestored(t, &resp.ResponsesStreamResponse.Response.Output[0])
	})

	t.Run("no alias map is a no-op", func(t *testing.T) {
		resp := &schemas.BifrostResponse{ResponsesResponse: &schemas.BifrostResponsesResponse{
			Output: []schemas.ResponsesMessage{functionCall("namespace_a__js")},
		}}
		restoreResponsesNamespaceToolCalls(aliasesFor(false), false, resp)
		if got := resp.ResponsesResponse.Output[0]; *got.Name != "namespace_a__js" || got.Namespace != nil {
			t.Fatal("without an alias map nothing may be rewritten")
		}
	})
}

// Codex hands a collaboration message to the subagent as plain text only when the call
// carries encrypted_function_args: []. Wires Bifrost translates cannot encrypt arguments,
// so their restored calls say so; OpenAI models, wherever hosted, and third-party wires don't.
func TestRestoreResponsesToolCalls_MarksArgsUnencryptedOnTranslatedWires(t *testing.T) {
	cases := []struct {
		provider schemas.ModelProvider
		model    string
		want     bool
	}{
		{schemas.Gemini, "gemini-4-neon", true},
		{schemas.Vertex, "gemini-4-neon", true},
		{schemas.Vertex, "claude-sonnet-5-5", true},
		{schemas.Anthropic, "claude-sonnet-5-5", true},
		{schemas.Bedrock, "anthropic.claude-sonnet-5-5", true},
		{schemas.Azure, "claude-sonnet-5-5", true},
		{schemas.BedrockMantle, "claude-sonnet-5-5", true},
		{schemas.Vertex, "gpt-6.2-sol", false},
		{schemas.Bedrock, "openai.gpt-5.6-sol", false},
		{schemas.Azure, "gpt-5.6-sol", false},
		{schemas.DeepSeek, "deepseek-v4.1-flash", false},
		{schemas.OpenRouter, "openai/gpt-5.6-sol", false},
	}
	passthrough := func(_ *schemas.BifrostContext, r *schemas.BifrostResponse, e *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
		return r, e
	}
	for _, tc := range cases {
		t.Run(string(tc.provider)+"/"+tc.model, func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			req := issue7048Request()
			req.Provider, req.Model = tc.provider, tc.model
			req.Params.Tools = []schemas.ResponsesTool{namespaceTool("collaboration", namespaceFunctionTool("spawn_agent"))}
			prepared, bifrostErr := FlattenResponsesNamespaceTools(ctx, req)
			if bifrostErr != nil {
				t.Fatalf("unexpected error: %v", bifrostErr.Error.Message)
			}
			call := func() *schemas.ResponsesMessage {
				return &schemas.ResponsesMessage{
					Type: new(schemas.ResponsesMessageTypeFunctionCall),
					ResponsesToolMessage: &schemas.ResponsesToolMessage{
						CallID: new("call_1"), Name: prepared.Params.Tools[0].Name, Arguments: new(`{"message":"Fix the login test"}`),
					},
				}
			}

			unary := &schemas.BifrostResponsesResponse{Output: []schemas.ResponsesMessage{*call()}}
			RestoreResponsesToolCalls(prepared, unary)
			stream := &schemas.BifrostResponse{ResponsesStreamResponse: &schemas.BifrostResponsesStreamResponse{
				Type: schemas.ResponsesStreamResponseTypeOutputItemDone,
				Item: call(),
			}}
			WrapResponsesToolRestorePostHookRunner(passthrough, prepared)(ctx, stream, nil)

			for route, item := range map[string]*schemas.ResponsesMessage{"unary": &unary.Output[0], "stream": stream.ResponsesStreamResponse.Item} {
				if item.Namespace == nil || *item.Namespace != "collaboration" || *item.Name != "spawn_agent" {
					t.Fatalf("%s: call not restored: name=%q namespace=%v", route, *item.Name, item.Namespace)
				}
				encoded, err := json.Marshal(item)
				if err != nil {
					t.Fatalf("%s: marshal: %v", route, err)
				}
				if got := strings.Contains(string(encoded), `"encrypted_function_args":[]`); got != tc.want {
					t.Errorf("%s: encrypted_function_args:[] present = %v, want %v in %s", route, got, tc.want, encoded)
				}
			}
		})
	}
}

// namespaceBenchCases are the Codex collaboration namespace on a marked wire (Gemini, Vertex Gemini),
// on an unmarked one (DeepSeek), and a request without namespaces as the control.
var namespaceBenchCases = []struct {
	name     string
	provider schemas.ModelProvider
	model    string
	tool     schemas.ResponsesTool
}{
	{"gemini_marked", schemas.Gemini, "gemini-4-neon", namespaceTool("collaboration", namespaceFunctionTool("spawn_agent"))},
	{"vertex_gemini_marked", schemas.Vertex, "gemini-4-neon", namespaceTool("collaboration", namespaceFunctionTool("spawn_agent"))},
	{"deepseek_unmarked", schemas.DeepSeek, "deepseek-v4.1-flash", namespaceTool("collaboration", namespaceFunctionTool("spawn_agent"))},
	{"no_namespace", schemas.Gemini, "gemini-4-neon", namespaceFunctionTool("spawn_agent")},
}

// BenchmarkFlattenResponsesNamespaceTools measures preparing a request's namespaced tools.
func BenchmarkFlattenResponsesNamespaceTools(b *testing.B) {
	for _, c := range namespaceBenchCases {
		b.Run(c.name, func(b *testing.B) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			req := issue7048Request()
			req.Provider, req.Model = c.provider, c.model
			req.Params.Tools = []schemas.ResponsesTool{c.tool}
			b.ReportAllocs()
			for b.Loop() {
				_, _ = FlattenResponsesNamespaceTools(ctx, req)
			}
		})
	}
}

// BenchmarkNamespaceStreamRestore measures restoring one streamed output_item.done call.
func BenchmarkNamespaceStreamRestore(b *testing.B) {
	passthrough := func(_ *schemas.BifrostContext, r *schemas.BifrostResponse, e *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
		return r, e
	}
	for _, c := range namespaceBenchCases {
		b.Run(c.name, func(b *testing.B) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			req := issue7048Request()
			req.Provider, req.Model = c.provider, c.model
			req.Params.Tools = []schemas.ResponsesTool{c.tool}
			prepared, bifrostErr := FlattenResponsesNamespaceTools(ctx, req)
			if bifrostErr != nil {
				b.Fatalf("unexpected error: %v", bifrostErr.Error.Message)
			}
			runner := WrapResponsesToolRestorePostHookRunner(passthrough, prepared)
			name := *prepared.Params.Tools[0].Name
			b.ReportAllocs()
			for b.Loop() {
				item := &schemas.ResponsesMessage{
					Type:                 new(schemas.ResponsesMessageTypeFunctionCall),
					ResponsesToolMessage: &schemas.ResponsesToolMessage{CallID: new("call_1"), Name: new(name)},
				}
				_, _ = runner(ctx, &schemas.BifrostResponse{ResponsesStreamResponse: &schemas.BifrostResponsesStreamResponse{
					Type: schemas.ResponsesStreamResponseTypeOutputItemDone,
					Item: item,
				}}, nil)
			}
		})
	}
}

func TestResponsesNamespaceToolsSupported(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	cases := []struct {
		name     string
		provider schemas.ModelProvider
		model    string
		want     bool
	}{
		{"openai", schemas.OpenAI, "gpt-5.4", true},
		{"azure openai", schemas.Azure, "gpt-5.4", true},
		{"azure claude goes to the anthropic wire", schemas.Azure, "claude-sonnet-4", false},
		{"bedrock mantle gpt", schemas.BedrockMantle, "openai.gpt-oss-120b", true},
		{"bedrock mantle claude goes to the anthropic wire", schemas.BedrockMantle, "anthropic.claude-opus-5", false},
		{"anthropic", schemas.Anthropic, "claude-sonnet-4", false},
		{"gemini", schemas.Gemini, "gemini-2.5-pro", false},
		{"deepseek (the issue)", schemas.DeepSeek, "deepseek-v4.1-flash", false},
		{"unknown custom base", schemas.ModelProvider("my-custom"), "whatever", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ResponsesNamespaceToolsSupported(ctx, tc.provider, tc.model); got != tc.want {
				t.Fatalf("ResponsesNamespaceToolsSupported(%s, %s) = %v, want %v", tc.provider, tc.model, got, tc.want)
			}
		})
	}
}

// A datasheet row overrides the per-provider default in either direction, and is
// looked up by the canonical model so an alias resolves to its real row.
func TestResponsesNamespaceToolsSupported_DatasheetRowWins(t *testing.T) {
	rows := map[schemas.ModelProvider]map[string]bool{
		schemas.DeepSeek: {"deepseek-v4.1-flash": true},
		schemas.OpenAI:   {"gpt-legacy": false},
	}
	schemas.SetCapabilityResolver(func(provider schemas.ModelProvider, model string) *schemas.ModelCapabilities {
		supported, ok := rows[provider][model]
		if !ok {
			return nil
		}
		return &schemas.ModelCapabilities{SupportsNamespaceTools: new(supported)}
	})
	t.Cleanup(func() { schemas.SetCapabilityResolver(nil) })
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

	if !ResponsesNamespaceToolsSupported(ctx, schemas.DeepSeek, "deepseek-v4.1-flash") {
		t.Error("a row saying supported must override the third-party default of false")
	}
	if ResponsesNamespaceToolsSupported(ctx, schemas.OpenAI, "gpt-legacy") {
		t.Error("a row saying unsupported must override the OpenAI default of true")
	}
	if ResponsesNamespaceToolsSupported(ctx, schemas.DeepSeek, "deepseek-flash") {
		t.Error("a model with no row must fall back to the per-provider default")
	}

	aliasCtx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	aliasCtx.SetValue(schemas.BifrostContextKeyResolvedAlias, &schemas.ResolvedAlias{Key: "fast", Config: &schemas.AliasConfig{ModelID: "deepseek-v4.1-flash"}})
	if !ResponsesNamespaceToolsSupported(aliasCtx, schemas.DeepSeek, "fast") {
		t.Error("the row must be looked up by the canonical model behind an alias")
	}
}

// Every wire the flatten serves caps tool names: OpenAI-compatible and Bedrock Converse
// at 64 characters of [A-Za-z0-9_-], Anthropic and Gemini at 128. A Codex MCP namespace
// plus a tool name can exceed 64, so the alias must be capped and still deterministic:
// history re-alias and tool_choice re-alias recompute it from (namespace, name) with no
// state, so the same inputs must yield the same string every time.
func TestFlattenResponsesNamespaceTools_CapsAliasLength(t *testing.T) {
	validToolName := regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	longNamespace := "mcp__" + strings.Repeat("server_with_a_very_long_name_", 2) // 63 chars
	longFunction := "read_repository_file_contents_v2"                            // 32 chars
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	req := issue7048Request()
	req.Params.Tools = []schemas.ResponsesTool{
		namespaceTool(longNamespace, namespaceFunctionTool(longFunction)),
		namespaceTool(longNamespace+"_two", namespaceFunctionTool(longFunction)),
	}
	req.Input = append(req.Input, schemas.ResponsesMessage{
		Type: new(schemas.ResponsesMessageTypeFunctionCall),
		ResponsesToolMessage: &schemas.ResponsesToolMessage{
			CallID: new("call_1"), Name: new(longFunction), Namespace: new(longNamespace), Arguments: new("{}"),
		},
	})

	out, bifrostErr := FlattenResponsesNamespaceTools(ctx, req)
	if bifrostErr != nil {
		t.Fatalf("unexpected error: %v", bifrostErr.Error.Message)
	}
	names := toolNames(out.Params.Tools)
	if len(names) != 2 || names[0] == names[1] {
		t.Fatalf("two long namespaces sharing a function must flatten to two distinct names, got %v", names)
	}
	for _, name := range names {
		if !validToolName.MatchString(name) {
			t.Errorf("flattened name %q (len %d) is outside the 64-char [A-Za-z0-9_-] wire contract", name, len(name))
		}
		if !strings.HasSuffix(name, longFunction) && !strings.Contains(name, longFunction[:20]) {
			t.Errorf("flattened name %q must keep the function name readable", name)
		}
	}

	aliases := out.NamespaceToolAliases
	if got := aliases[names[0]]; got != (schemas.NamespaceToolAlias{Namespace: longNamespace, Name: longFunction}) {
		t.Fatalf("alias map for %q = %+v, want the original namespace and name", names[0], got)
	}

	// Determinism: the history item re-aliases to the very same string.
	call := out.Input[1].ResponsesToolMessage
	if call.Name == nil || *call.Name != names[0] || call.Namespace != nil {
		t.Fatalf("history function_call re-aliased to %v, want %q with namespace cleared", call.Name, names[0])
	}

	// And the response side maps it back.
	resp := &schemas.BifrostResponse{ResponsesResponse: &schemas.BifrostResponsesResponse{Output: []schemas.ResponsesMessage{{
		Type:                 new(schemas.ResponsesMessageTypeFunctionCall),
		ResponsesToolMessage: &schemas.ResponsesToolMessage{CallID: new("c"), Name: new(names[0]), Arguments: new("{}")},
	}}}}
	restoreResponsesNamespaceToolCalls(out.NamespaceToolAliases, out.PlaintextToolArgs, resp)
	restored := resp.ResponsesResponse.Output[0]
	if *restored.Name != longFunction || restored.Namespace == nil || *restored.Namespace != longNamespace {
		t.Fatalf("restore gave name=%q namespace=%v", *restored.Name, restored.Namespace)
	}
}

// Characters outside [A-Za-z0-9_-] are rejected by OpenAI-compatible wires and Bedrock,
// so an alias built from an MCP-style namespace such as "mcp:cua.repl" must be sanitized
// even when it is short enough.
func TestFlattenResponsesNamespaceTools_SanitizesAliasCharacters(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	req := issue7048Request()
	req.Params.Tools = []schemas.ResponsesTool{namespaceTool("mcp:cua.repl", namespaceFunctionTool("js"))}

	out, bifrostErr := FlattenResponsesNamespaceTools(ctx, req)
	if bifrostErr != nil {
		t.Fatalf("unexpected error: %v", bifrostErr.Error.Message)
	}
	if got := toolNames(out.Params.Tools); strings.Join(got, ",") != "mcp_cua_repl__js" {
		t.Fatalf("flattened names = %v, want [mcp_cua_repl__js]", got)
	}
	aliases := out.NamespaceToolAliases
	if aliases["mcp_cua_repl__js"] != (schemas.NamespaceToolAlias{Namespace: "mcp:cua.repl", Name: "js"}) {
		t.Fatalf("alias map must restore the caller's unsanitized namespace, got %+v", aliases)
	}
}

// Tool-name limits differ per wire, so the alias cap is per provider. Documented
// limits: OpenAI, Bedrock Converse and Fireworks 64 chars of [A-Za-z0-9_-]; Anthropic
// 128 of the same charset; Gemini and Vertex 128 with "." and ":" also allowed.
// Providers that document no limit (Mistral, Groq, xAI, Cohere, DeepSeek, Cerebras,
// Ollama, custom) fall back to the OpenAI-compatible 64.
func TestToolNameLimitForProvider(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	cases := []struct {
		provider     schemas.ModelProvider
		wantMax      int
		dotAllowed   bool
		colonAllowed bool
	}{
		{schemas.OpenAI, 64, false, false},
		{schemas.Bedrock, 64, false, false},
		{schemas.BedrockMantle, 64, false, false},
		{schemas.Fireworks, 64, false, false},
		{schemas.Anthropic, 128, false, false},
		{schemas.Gemini, 128, true, true},
		{schemas.Vertex, 128, true, true},
		{schemas.DeepSeek, 64, false, false},
		{schemas.Mistral, 64, false, false},
		{schemas.ModelProvider("my-custom"), 64, false, false},
	}
	for _, tc := range cases {
		t.Run(string(tc.provider), func(t *testing.T) {
			limit := ResolveToolNameLimit(ctx, tc.provider, "any-model")
			if limit.MaxLength != tc.wantMax {
				t.Errorf("max = %d, want %d", limit.MaxLength, tc.wantMax)
			}
			if got := limit.Sanitize("a.b:c-d_e"); (strings.Contains(got, ".") != tc.dotAllowed) || (strings.Contains(got, ":") != tc.colonAllowed) {
				t.Errorf("sanitize(a.b:c-d_e) = %q, dotAllowed=%v colonAllowed=%v", got, tc.dotAllowed, tc.colonAllowed)
			}
		})
	}
}

// A datasheet row's tool_name_max_length overrides the per-provider default, in either
// direction; absent keeps the default.
func TestResolveToolNameLimit_DatasheetRowWins(t *testing.T) {
	schemas.SetCapabilityResolver(func(provider schemas.ModelProvider, model string) *schemas.ModelCapabilities {
		if provider == schemas.Anthropic && model == "claude-short-names" {
			return &schemas.ModelCapabilities{ToolNameMaxLength: new(40)}
		}
		return nil
	})
	t.Cleanup(func() { schemas.SetCapabilityResolver(nil) })
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	if got := ResolveToolNameLimit(ctx, schemas.Anthropic, "claude-short-names").MaxLength; got != 40 {
		t.Fatalf("row must override the Anthropic default, got %d", got)
	}
	if got := ResolveToolNameLimit(ctx, schemas.Anthropic, "claude-no-row").MaxLength; got != 128 {
		t.Fatalf("no row must keep the Anthropic default 128, got %d", got)
	}
}

// The same long alias is kept plain on a 128-char wire and hashed on a 64-char wire,
// and Gemini keeps a "." that Anthropic must replace.
func TestFlattenResponsesNamespaceTools_AppliesProviderLimit(t *testing.T) {
	longNamespace := "mcp__" + strings.Repeat("server_with_a_very_long_name_", 2) // 63 chars
	longFunction := "read_repository_file_contents_v2"                            // 32 chars; full alias 97 chars
	flatten := func(provider schemas.ModelProvider, ns string) []string {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		req := issue7048Request()
		req.Provider = provider
		req.Params.Tools = []schemas.ResponsesTool{namespaceTool(ns, namespaceFunctionTool(longFunction))}
		out, bifrostErr := FlattenResponsesNamespaceTools(ctx, req)
		if bifrostErr != nil {
			t.Fatalf("%s: unexpected error: %v", provider, bifrostErr.Error.Message)
		}
		return toolNames(out.Params.Tools)
	}

	if got := flatten(schemas.Anthropic, longNamespace); got[0] != longNamespace+"__"+longFunction {
		t.Errorf("Anthropic allows 128 chars; a 97-char alias must stay plain, got %q", got[0])
	}
	if got := flatten(schemas.DeepSeek, longNamespace); len(got[0]) > 64 || got[0] == longNamespace+"__"+longFunction {
		t.Errorf("DeepSeek falls back to 64; a 97-char alias must be hashed, got %q (len %d)", got[0], len(got[0]))
	}
	if got := flatten(schemas.Gemini, "mcp.cua"); got[0] != "mcp.cua__"+longFunction {
		t.Errorf("Gemini allows '.'; got %q", got[0])
	}
	if got := flatten(schemas.Anthropic, "mcp.cua"); got[0] != "mcp_cua__"+longFunction {
		t.Errorf("Anthropic rejects '.'; got %q", got[0])
	}
}

// A datasheet row can only enable namespace tools on a wire that can carry them. Where
// Bifrost itself picks a converter with no namespace container (the Anthropic Messages
// API for Anthropic, Claude on Azure and Claude on Bedrock Mantle; the Gemini API for
// Gemini and Vertex), a row saying "supported" must be ignored or the container would
// reach a wire that rejects it. Third-party OpenAI-shaped wires remain row-enableable.
func TestResponsesNamespaceToolsSupported_RowCannotEnableAWireWithoutNamespaces(t *testing.T) {
	rows := map[schemas.ModelProvider]map[string]bool{
		schemas.Anthropic:     {"claude-sonnet-4": true},
		schemas.Azure:         {"claude-sonnet-4": true},
		schemas.BedrockMantle: {"anthropic.claude-opus-5": true},
		schemas.Gemini:        {"gemini-2.5-pro": true},
		schemas.Vertex:        {"gemini-2.5-pro": true},
		schemas.DeepSeek:      {"deepseek-v4.1-flash": true},
	}
	schemas.SetCapabilityResolver(func(provider schemas.ModelProvider, model string) *schemas.ModelCapabilities {
		supported, ok := rows[provider][model]
		if !ok {
			return nil
		}
		return &schemas.ModelCapabilities{SupportsNamespaceTools: new(supported)}
	})
	t.Cleanup(func() { schemas.SetCapabilityResolver(nil) })
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

	for _, tc := range []struct {
		provider schemas.ModelProvider
		model    string
		want     bool
	}{
		{schemas.Anthropic, "claude-sonnet-4", false},
		{schemas.Azure, "claude-sonnet-4", false},
		{schemas.BedrockMantle, "anthropic.claude-opus-5", false},
		{schemas.Gemini, "gemini-2.5-pro", false},
		{schemas.Vertex, "gemini-2.5-pro", false},
		{schemas.DeepSeek, "deepseek-v4.1-flash", true},
	} {
		if got := ResponsesNamespaceToolsSupported(ctx, tc.provider, tc.model); got != tc.want {
			t.Errorf("%s/%s with a row saying supported: got %v, want %v", tc.provider, tc.model, got, tc.want)
		}
	}
}

// A datasheet row cannot make the hashed alias form impossible. The over-limit
// alias is "t<8-hex hash>_<function>", so any row below 11 leaves no room for a
// readable tail (and a negative slice window). Such a row is ignored in favour of
// the provider default; a hand-built limit still never panics or exceeds itself.
func TestResolveToolNameLimit_RowBelowHashFloorKeepsDefault(t *testing.T) {
	schemas.SetCapabilityResolver(func(_ schemas.ModelProvider, _ string) *schemas.ModelCapabilities {
		return &schemas.ModelCapabilities{ToolNameMaxLength: new(5)}
	})
	t.Cleanup(func() { schemas.SetCapabilityResolver(nil) })
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

	if got := ResolveToolNameLimit(ctx, schemas.OpenAI, "gpt-5-mini").MaxLength; got != 64 {
		t.Fatalf("a row of 5 must be ignored in favour of the 64 default, got %d", got)
	}

	req := issue7048Request()
	req.Params.Tools = []schemas.ResponsesTool{namespaceTool("mcp__"+strings.Repeat("long_", 12), namespaceFunctionTool("read_repository_file_contents_v2"))}
	out, bifrostErr := FlattenResponsesNamespaceTools(ctx, req)
	if bifrostErr != nil {
		t.Fatalf("unexpected error: %v", bifrostErr.Error.Message)
	}
	if name := toolNames(out.Params.Tools)[0]; len(name) > 64 {
		t.Errorf("flattened name must honour the default limit, got %q (len %d)", name, len(name))
	}
}

func TestNamespaceToolAlias_TinyLimitNeverPanicsOrExceeds(t *testing.T) {
	for _, max := range []int{1, 5, 8, 9, 10} {
		limit := ToolNameLimit{MaxLength: max, unsafe: toolNameUnsafeStrict}
		got := NamespaceToolAlias("mcp__"+strings.Repeat("long_", 12), "read_repository_file_contents_v2", limit)
		if got == "" || len(got) > max {
			t.Errorf("limit %d: alias %q (len %d) must be non-empty and within the limit", max, got, len(got))
		}
	}
}

// moonshotai.kimi-k3 on Bedrock answers a request carrying any tool whose name starts
// with a digit with HTTP 200 and an empty stream, and a bare 8-hex hash starts with a
// digit 10 times in 16. Codex's long MCP namespaces land on the hashed form, so every
// hashed alias must start with a letter, at every limit including the tiny ones.
func TestNamespaceToolAlias_HashedFormStartsWithLetter(t *testing.T) {
	letterFirst := regexp.MustCompile(`^[A-Za-z]`)
	sawDigitHash := false
	for i := range 64 {
		namespace := fmt.Sprintf("mcp__codex_apps__codex_document_control_%02d_with_a_long_suffix", i)
		function := "execute_document_command"
		if full := namespace + namespaceToolSeparator + function; fmt.Sprintf("%08x", uint32(xxhash.Sum64String(full)))[0] <= '9' {
			sawDigitHash = true
		}
		for _, max := range []int{64, 128, 12, 10, 9, 1} {
			limit := ToolNameLimit{MaxLength: max, unsafe: toolNameUnsafeStrict}
			got := NamespaceToolAlias(namespace, function, limit)
			if len(namespace)+len(namespaceToolSeparator)+len(function) <= max {
				continue
			}
			if !letterFirst.MatchString(got) {
				t.Errorf("limit %d: hashed alias %q must start with a letter", max, got)
			}
		}
	}
	if !sawDigitHash {
		t.Fatal("sweep never produced a digit-leading raw hash, so it cannot prove the prefix")
	}
}

// Sanitization is many-to-one on strict wires: "a:b" and "a.b" both flatten to "a_b".
// Alias existence alone therefore does not prove a history call belongs to the tool
// that owns the alias. A call from a namespace that merely collides must keep its own
// name and namespace; only the exact (namespace, function) owner is rewritten.
func TestRealiasNamespacedFunctionCalls_RequiresExactNamespaceOwner(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	call := func(namespace string) schemas.ResponsesMessage {
		return schemas.ResponsesMessage{
			Type: new(schemas.ResponsesMessageTypeFunctionCall),
			ResponsesToolMessage: &schemas.ResponsesToolMessage{
				CallID: new("c1"), Name: new("x"), Arguments: new("{}"), Namespace: new(namespace),
			},
		}
	}
	req := issue7048Request()
	req.Provider = schemas.Anthropic // strict charset: ':' and '.' both sanitize to '_'
	req.Params.Tools = []schemas.ResponsesTool{namespaceTool("a:b", namespaceFunctionTool("x"))}
	req.Input = []schemas.ResponsesMessage{call("a.b"), call("a:b")}

	out, bifrostErr := FlattenResponsesNamespaceTools(ctx, req)
	if bifrostErr != nil {
		t.Fatalf("unexpected error: %v", bifrostErr.Error.Message)
	}
	collided := out.Input[0].ResponsesToolMessage
	if *collided.Name != "x" || collided.Namespace == nil || *collided.Namespace != "a.b" {
		t.Errorf("a call from the colliding namespace a.b must not be re-attributed to a:b, got name=%q namespace=%v", *collided.Name, collided.Namespace)
	}
	owner := out.Input[1].ResponsesToolMessage
	if *owner.Name != "a_b__x" || owner.Namespace != nil {
		t.Errorf("the exact owner a:b must still be rewritten to its alias, got name=%q namespace=%v", *owner.Name, owner.Namespace)
	}
}

// TestHandleProviderAPIErrorRootMessage covers AWS's flat error shape, which every Bedrock
// surface answers with. The shared Anthropic and OpenAI handlers serve those surfaces and
// their own parsers only read a nested error object, so without this seeding the failure
// reason is dropped and the log shows an error with no message.
func TestHandleProviderAPIErrorRootMessage(t *testing.T) {
	tests := []struct {
		name            string
		body            string
		expectedMessage string
	}{
		{
			name:            "AWS flat error shape",
			body:            `{"message":"data retention mode 'default' is not available for this model"}`,
			expectedMessage: "data retention mode 'default' is not available for this model",
		},
		{
			name:            "AWS flat error shape with exception type",
			body:            `{"message":"rate exceeded","__type":"ThrottlingException"}`,
			expectedMessage: "rate exceeded",
		},
		{
			name:            "nested error envelope is left to the caller's parser",
			body:            `{"type":"error","error":{"type":"invalid_request_error","message":"bad request"}}`,
			expectedMessage: "",
		},
		{
			name:            "blank root message is ignored",
			body:            `{"message":"   "}`,
			expectedMessage: "",
		},
		{
			name:            "FastAPI flat string detail",
			body:            `{"detail":"Error: 400 - Bad Request - context length exceeded"}`,
			expectedMessage: "Error: 400 - Bad Request - context length exceeded",
		},
		{
			name:            "blank root message falls back to detail",
			body:            `{"message":"   ","detail":"  downstream timeout  "}`,
			expectedMessage: "downstream timeout",
		},
		{
			name:            "non-string detail is ignored",
			body:            `{"detail":[{"loc":["body"],"msg":"field required"}]}`,
			expectedMessage: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp := &fasthttp.Response{}
			resp.SetStatusCode(400)
			resp.Header.Set("Content-Type", "application/json")
			resp.SetBodyString(tt.body)

			var errorResp map[string]interface{}
			bifrostErr := HandleProviderAPIError(resp, &errorResp)

			if bifrostErr == nil || bifrostErr.Error == nil {
				t.Fatal("expected a non-nil error with an error field")
			}
			if bifrostErr.Error.Message != tt.expectedMessage {
				t.Errorf("expected message %q, got %q", tt.expectedMessage, bifrostErr.Error.Message)
			}
		})
	}
}

// TestStripCallerAuthForInsecureURL verifies that a forwarded caller Authorization
// header only survives to HTTPS or loopback upstreams (RFC 6750 section 5.3, with
// the RFC 8252 section 8.3 loopback rationale).
func TestStripCallerAuthForInsecureURL(t *testing.T) {
	for name, tc := range map[string]struct {
		url      string
		header   string
		wantKept bool
	}{
		"https kept":              {"https://api.openai.com/v1/responses", "authorization", true},
		"http stripped":           {"http://api.internal.example/v1/responses", "authorization", false},
		"http localhost kept":     {"http://localhost:8080/v1/responses", "authorization", true},
		"http 127.0.0.1 kept":     {"http://127.0.0.1:9090/v1/messages", "authorization", true},
		"http ::1 kept":           {"http://[::1]:9090/v1/messages", "authorization", true},
		"unparsable stripped":     {"http://bad url\x00", "authorization", false},
		"mixed case key stripped": {"http://api.internal.example/v1/messages", "Authorization", false},
	} {
		t.Run(name, func(t *testing.T) {
			safeHeaders := map[string]string{
				tc.header:        "Bearer sk-ant-oat01-token",
				"anthropic-beta": "context-1m",
			}
			StripCallerAuthForInsecureURL(tc.url, safeHeaders)
			_, kept := safeHeaders[tc.header]
			if kept != tc.wantKept {
				t.Fatalf("StripCallerAuthForInsecureURL(%q): authorization kept = %v, want %v", tc.url, kept, tc.wantKept)
			}
			if _, ok := safeHeaders["anthropic-beta"]; !ok {
				t.Fatal("non-auth safe header must never be stripped")
			}
		})
	}
}

func TestNormalizeRegexNULEscape(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		// The pattern Claude Code's Artifact tool ships, which DeepSeek rejects with
		// a 400 and kimi-k3 on Bedrock answers with an empty 200 stream.
		{"NUL escape in a negated class", `^[^\0]*$`, `^[^\x00]*$`},
		{"bare NUL escape", `^\0$`, `^\x00$`},
		{"NUL escape among other escapes", `^\d+\0\w+$`, `^\d+\x00\w+$`},

		// Must not fire.
		{"already normalized", `^[^\x00]*$`, `^[^\x00]*$`},
		{"legacy octal escape is not a NUL escape", `^\012$`, `^\012$`},
		// 8 and 9 are not octal digits, so `\08` is a NUL escape then a literal 8.
		{"NUL escape followed by 8", `^\08$`, `^\x008$`},
		{"NUL escape followed by 9 inside a class", `^[^\09]*$`, `^[^\x009]*$`},
		{"octal escape inside a class", `^[\0123]$`, `^[\0123]$`},
		{"escaped backslash then a zero digit", `^\\0$`, `^\\0$`},
		{"digit and word escapes", `^\d+\w+$`, `^\d+\w+$`},
		{"no escapes at all", `^[a-z]+$`, `^[a-z]+$`},
		{"literal zero", `^0$`, `^0$`},
		{"trailing lone backslash is left intact", `^a\`, `^a\`},
		{"empty", "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := NormalizeRegexNULEscape(tc.in); got != tc.want {
				t.Fatalf("NormalizeRegexNULEscape(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

// normalizeSchemaFromJSON round-trips a schema through ToolFunctionParameters so
// the test exercises the same nested shapes a real tool arrives as.
func normalizeSchemaFromJSON(t *testing.T, raw string) (*schemas.ToolFunctionParameters, *schemas.ToolFunctionParameters, bool) {
	t.Helper()
	var params schemas.ToolFunctionParameters
	if err := json.Unmarshal([]byte(raw), &params); err != nil {
		t.Fatalf("failed to unmarshal schema: %v", err)
	}
	normalized, changed := ApplyToolSchemaPolicy(&params, ToolSchemaPolicy{NormalizeNULEscape: true})
	return &params, normalized, changed
}

func TestNormalizeToolSchemaPatterns_RewritesEveryNestedPattern(t *testing.T) {
	raw := `{
		"type": "object",
		"properties": {
			"file_paths": {"type": "array", "items": {"type": "string", "pattern": "^[^\\0]*$"}},
			"after": {"type": "string", "pattern": "^[A-Za-z0-9_=-]{1,4096}$"},
			"nested": {"type": "object", "properties": {"deep": {"type": "string", "pattern": "^\\0$"}}}
		},
		"required": ["file_paths"]
	}`
	_, normalized, changed := normalizeSchemaFromJSON(t, raw)
	if !changed {
		t.Fatal("expected the schema to be rewritten")
	}
	out, err := json.Marshal(normalized)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	rendered := string(out)
	if strings.Contains(rendered, `\\0]`) || strings.Contains(rendered, `^\\0$`) {
		t.Fatalf("a NUL escape survived normalization: %s", rendered)
	}
	for _, want := range []string{`^[^\\x00]*$`, `^\\x00$`, `^[A-Za-z0-9_=-]{1,4096}$`} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("expected %s in the normalized schema, got %s", want, rendered)
		}
	}
}

// The rewrite must not reach back into the caller's schema. OrderedMap.Clone is
// shallow, so a clone taken at the wrong level would leave nested maps shared and
// silently mutate the request the caller still holds.
func TestNormalizeToolSchemaPatterns_LeavesTheCallerSchemaUntouched(t *testing.T) {
	raw := `{"type":"object","properties":{"p":{"type":"string","pattern":"^[^\\0]*$"}}}`
	original, normalized, changed := normalizeSchemaFromJSON(t, raw)
	if !changed {
		t.Fatal("expected the schema to be rewritten")
	}
	if normalized == original {
		t.Fatal("a rewritten schema must be a copy, not the caller's schema")
	}
	before, err := json.Marshal(original)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(before), `\\0]`) {
		t.Fatalf("the caller's schema was mutated in place: %s", before)
	}
}

// A schema with nothing to rewrite must come back as the very same pointer: this
// is what keeps tool bytes, and therefore prompt cache keys, identical for every
// request that already works.
func TestNormalizeToolSchemaPatterns_UnchangedSchemaIsNotCopied(t *testing.T) {
	raw := `{"type":"object","properties":{"p":{"type":"string","pattern":"^[a-z]+$"}},"required":["p"]}`
	original, normalized, changed := normalizeSchemaFromJSON(t, raw)
	if changed {
		t.Fatal("a schema with no NUL escape must not report a change")
	}
	if normalized != original {
		t.Fatal("a schema with no NUL escape must be returned as-is, not copied")
	}
}

// Key order feeds the prompt cache key, so a rewrite must not reorder anything.
func TestNormalizeToolSchemaPatterns_PreservesKeyOrder(t *testing.T) {
	raw := `{"type":"object","properties":{"zulu":{"type":"string","pattern":"^[^\\0]*$"},"alpha":{"type":"string"}},"required":["zulu"]}`
	_, normalized, changed := normalizeSchemaFromJSON(t, raw)
	if !changed {
		t.Fatal("expected the schema to be rewritten")
	}
	out, err := json.Marshal(normalized)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	rendered := string(out)
	if strings.Index(rendered, `"zulu"`) > strings.Index(rendered, `"alpha"`) {
		t.Fatalf("property order changed during normalization: %s", rendered)
	}
}

func TestNormalizeResponsesToolSchemas_CopiesOnlyTheRewrittenTool(t *testing.T) {
	withNUL := schemas.ToolFunctionParameters{Type: "object", Pattern: schemas.Ptr(`^[^\0]*$`)}
	clean := schemas.ToolFunctionParameters{Type: "object", Pattern: schemas.Ptr(`^[a-z]+$`)}
	tools := []schemas.ResponsesTool{
		{Type: schemas.ResponsesToolTypeFunction, Name: schemas.Ptr("clean"),
			ResponsesToolFunction: &schemas.ResponsesToolFunction{Parameters: &clean}},
		{Type: schemas.ResponsesToolTypeFunction, Name: schemas.Ptr("dirty"),
			ResponsesToolFunction: &schemas.ResponsesToolFunction{Parameters: &withNUL}},
	}

	updated, changed := ApplyResponsesToolSchemaPolicy(tools, ToolSchemaPolicy{NormalizeNULEscape: true})
	if !changed {
		t.Fatal("expected the tool slice to be rewritten")
	}
	if *withNUL.Pattern != `^[^\0]*$` {
		t.Fatalf("the caller's tool schema was mutated in place: %q", *withNUL.Pattern)
	}
	if got := *updated[1].ResponsesToolFunction.Parameters.Pattern; got != `^[^\x00]*$` {
		t.Fatalf("dirty tool not normalized, got %q", got)
	}
	if updated[0].ResponsesToolFunction != tools[0].ResponsesToolFunction {
		t.Fatal("a tool with no NUL escape must not be copied")
	}
}

func TestNormalizeToolSchemas_NoToolsIsANoOp(t *testing.T) {
	if tools, changed := ApplyResponsesToolSchemaPolicy(nil, ToolSchemaPolicy{NormalizeNULEscape: true}); changed || tools != nil {
		t.Fatal("nil responses tools must be returned unchanged")
	}
	if params, changed := ApplyToolSchemaPolicy(nil, ToolSchemaPolicy{NormalizeNULEscape: true}); changed || params != nil {
		t.Fatal("a nil schema must be returned unchanged")
	}
}

func TestStripRegexLookaround(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		// The four ArtifactData patterns that made every Claude Code request to
		// kimi-k3 come back as an empty stream.
		{"ArtifactData doc_id", `^(?!\.\.?(?:\/|$))[A-Za-z0-9_\-.~:@+]{1,200}$`, `^[A-Za-z0-9_\-.~:@+]{1,200}$`},
		{"ArtifactData collection", `^(?!\.\.?(?:\/|$))[A-Za-z0-9_\-.~:@+]{1,200}(?:\/(?!\.\.?(?:\/|$))[A-Za-z0-9_\-.~:@+]{1,200}){0,14}$`,
			`^[A-Za-z0-9_\-.~:@+]{1,200}(?:\/[A-Za-z0-9_\-.~:@+]{1,200}){0,14}$`},

		{"positive lookahead", `^(?=.*\d).{8,}$`, `^.{8,}$`},
		{"positive lookbehind", `(?<=\$)\d+`, `\d+`},
		{"negative lookbehind", `(?<!x)y`, `y`},
		{"nested group inside lookahead", `(?!(a|b)c)d`, `d`},
		{"escaped paren inside lookahead", `(?!\))x`, `x`},
		{"class holding a paren inside lookahead", `(?![)])x`, `x`},
		{"class with leading literal bracket", `(?![]a])x`, `x`},

		// Not lookaround: must be untouched.
		{"non-capturing group", `^(?:a|b)$`, `^(?:a|b)$`},
		{"named group", `(?<year>\d{4})`, `(?<year>\d{4})`},
		{"inline flags", `(?i)abc`, `(?i)abc`},
		{"paren literal inside a class", `[(?!]x`, `[(?!]x`},
		{"escaped lookaround-looking text", `\(\?!x`, `\(\?!x`},
		{"plain", `^[a-z]+$`, `^[a-z]+$`},
		{"empty", ``, ``},

		// A quantifier attached to the assertion goes with it: left behind it would
		// lead the pattern (RE2: "missing argument to repetition operator") or bind
		// to the previous atom and change its meaning.
		{"leading quantified lookahead", `(?=b)+a`, `a`},
		{"trailing quantified lookahead", `a(?=b)+`, `a`},
		{"lazy counted quantifier", `(?!x){2,3}?y`, `y`},
		{"open-ended counted quantifier", `(?!x){2,}y`, `y`},
		{"exact counted quantifier", `(?!x){2}y`, `y`},
		{"malformed brace is not a quantifier", `(?!x){2,y`, `{2,y`},

		// Never truncate a pattern that does not balance.
		{"unbalanced lookahead", `(?!abc`, `(?!abc`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := StripRegexLookaround(tc.in); got != tc.want {
				t.Fatalf("StripRegexLookaround(%q)\n got %q\nwant %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestToolSchemaPolicy_RewritesPatternInOrderAndStaysNoOpWhenIdle(t *testing.T) {
	both := ToolSchemaPolicy{NormalizeNULEscape: true, StripLookaround: true}
	if got := both.rewritePattern(`^(?!\0)[^\0]*$`); got != `^[^\x00]*$` {
		t.Fatalf("policy rewrite = %q, want %q", got, `^[^\x00]*$`)
	}
	if in := `^[a-z]+$`; both.rewritePattern(in) != in {
		t.Fatal("a policy must return a pattern unchanged when nothing applies")
	}
	if !(ToolSchemaPolicy{}).IsZero() || both.IsZero() || (ToolSchemaPolicy{StringFormats: []string{"uuid"}}).IsZero() {
		t.Fatal("IsZero must hold only for the policy that changes nothing")
	}
}

// The lossy rewrite must go through the same copy-on-write walker as the
// lossless one: nothing copied unless a pattern actually changed, and the
// caller's schema never written through.
func TestApplyToolSchemaPolicy_LookaroundIsCopyOnWrite(t *testing.T) {
	raw := `{"type":"object","properties":{"doc_id":{"type":"string","pattern":"^(?!\\.\\.?$)[A-Za-z0-9_.]{1,200}$"},"note":{"type":"string","pattern":"^[a-z]+$"}}}`
	var params schemas.ToolFunctionParameters
	if err := json.Unmarshal([]byte(raw), &params); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	updated, changed := ApplyToolSchemaPolicy(&params, ToolSchemaPolicy{StripLookaround: true})
	if !changed || updated == &params {
		t.Fatal("expected a rewritten copy")
	}
	before, _ := json.Marshal(&params)
	if !strings.Contains(string(before), `(?!`) {
		t.Fatalf("caller's schema was mutated in place: %s", before)
	}
	after, _ := json.Marshal(updated)
	if strings.Contains(string(after), `(?!`) || !strings.Contains(string(after), `^[A-Za-z0-9_.]{1,200}$`) {
		t.Fatalf("lookahead not stripped: %s", after)
	}
	// The untouched property keeps the caller's nested map: Clone is shallow and
	// only the changed spine may be copied.
	origNote, _ := params.Properties.Get("note")
	newNote, _ := updated.Properties.Get("note")
	if origNote != newNote {
		t.Fatal("an unchanged nested schema was copied")
	}
}

// A model that rejects tool-schema patterns loses the keyword wherever a schema can
// carry one, and nothing else: sibling constraints, a property that is merely named
// "pattern" and instance data stay, the caller's schema is never written through,
// and an untouched subtree is shared rather than copied.
func TestApplyToolSchemaPolicy_DropPatternRemovesEveryKeyword(t *testing.T) {
	raw := `{
		"type": "object",
		"properties": {
			"collection": {"type": "string", "minLength": 1, "pattern": "^[a-z]{1,200}(?:\\/[a-z]{1,200}){0,14}$"},
			"pattern": {"type": "string", "pattern": "^x$", "default": {"pattern": "kept"}},
			"rows": {"type": "array", "items": {"type": "object", "properties": {"name": {"type": "string", "pattern": "^[a-z]+$"}}}},
			"either": {"anyOf": [{"type": "string", "pattern": "^a$"}, {"type": "null"}]},
			"plain": {"type": "string", "enum": ["a", "b"]}
		},
		"additionalProperties": {"type": "string", "pattern": "^extra$"},
		"$defs": {"Id": {"type": "string", "pattern": "^id$"}}
	}`
	var params schemas.ToolFunctionParameters
	if err := json.Unmarshal([]byte(raw), &params); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	policy := ToolSchemaPolicy{DropPattern: true}
	if policy.IsZero() {
		t.Fatal("a policy that drops patterns must not be the zero policy")
	}

	updated, changed := ApplyToolSchemaPolicy(&params, policy)
	if !changed || updated == &params {
		t.Fatal("expected a rewritten copy")
	}
	out, err := json.Marshal(updated)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("unmarshal output: %v", err)
	}
	props := got["properties"].(map[string]any)
	collection := props["collection"].(map[string]any)
	if _, ok := collection["pattern"]; ok || collection["minLength"] != float64(1) {
		t.Fatalf("collection should lose only its pattern: %v", collection)
	}
	named := props["pattern"].(map[string]any)
	if kept, _ := named["default"].(map[string]any); named["type"] != "string" || kept["pattern"] != "kept" || len(named) != 2 {
		t.Fatalf("a property named pattern keeps itself and its default, loses its keyword: %v", named)
	}
	name := props["rows"].(map[string]any)["items"].(map[string]any)["properties"].(map[string]any)["name"].(map[string]any)
	either := props["either"].(map[string]any)["anyOf"].([]any)[0].(map[string]any)
	extra := got["additionalProperties"].(map[string]any)
	id := got["$defs"].(map[string]any)["Id"].(map[string]any)
	for label, node := range map[string]map[string]any{"items": name, "anyOf": either, "additionalProperties": extra, "$defs": id} {
		if _, ok := node["pattern"]; ok {
			t.Fatalf("%s kept its pattern: %s", label, out)
		}
	}

	if before, _ := json.Marshal(&params); !strings.Contains(string(before), `(?:`) || !strings.Contains(string(before), `^extra$`) {
		t.Fatalf("caller's schema was mutated in place: %s", before)
	}
	origPlain, _ := params.Properties.Get("plain")
	newPlain, _ := updated.Properties.Get("plain")
	if origPlain != newPlain {
		t.Fatal("an unchanged nested schema was copied")
	}

	clean := schemas.ToolFunctionParameters{Type: "object", Properties: schemas.NewOrderedMap()}
	if out, changed := ApplyToolSchemaPolicy(&clean, policy); changed || out != &clean {
		t.Fatal("a schema with no pattern must be returned as-is")
	}
	top := schemas.ToolFunctionParameters{Type: "string", Pattern: new("^[a-z]+$")}
	if out, changed := ApplyToolSchemaPolicy(&top, policy); !changed || out.Pattern != nil || top.Pattern == nil {
		t.Fatal("a root-level pattern must be dropped from the copy only")
	}
}

// Only models whose row drops patterns pay for the walk: a schema with no pattern must
// stay allocation-free, and one with patterns copies just the spine that changed.
func BenchmarkApplyToolSchemaPolicy_DropPattern(b *testing.B) {
	policy := ToolSchemaPolicy{DropPattern: true}
	for name, raw := range map[string]string{
		"no_pattern": `{"type":"object","properties":{"collection":{"type":"string","minLength":1},"doc_id":{"type":"string"}}}`,
		"patterns": `{"type":"object","properties":{` +
			`"collection":{"type":"string","pattern":"^[a-z]{1,200}(?:\\/[a-z]{1,200}){0,14}$"},` +
			`"doc_id":{"type":"string","pattern":"^[a-z]{1,200}$"},` +
			`"writes":{"type":"array","items":{"type":"object","properties":{"collection":{"type":"string","pattern":"^[a-z]+$"}}}}}}`,
	} {
		var params schemas.ToolFunctionParameters
		if err := json.Unmarshal([]byte(raw), &params); err != nil {
			b.Fatalf("unmarshal: %v", err)
		}
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				ApplyToolSchemaPolicy(&params, policy)
			}
		})
	}
}

// additionalProperties may itself be a schema (JSON Schema: "the value of the
// additionalProperties keyword is a schema"), so a pattern under it is reachable
// by the model and must be rewritten like any other. The boolean form has no
// schema and must pass through as the caller's own pointer.
func TestApplyToolSchemaPolicy_CoversTopLevelAdditionalProperties(t *testing.T) {
	extra := schemas.NewOrderedMap()
	extra.Set("type", "string")
	extra.Set("pattern", `^[^\0]*$`)
	params := schemas.ToolFunctionParameters{
		Type:                 "object",
		Properties:           schemas.NewOrderedMap(),
		AdditionalProperties: &schemas.AdditionalPropertiesStruct{AdditionalPropertiesMap: extra},
	}

	updated, changed := ApplyToolSchemaPolicy(&params, ToolSchemaPolicy{NormalizeNULEscape: true})
	if !changed {
		t.Fatal("a pattern under additionalProperties was not rewritten")
	}
	if updated.AdditionalProperties == params.AdditionalProperties {
		t.Fatal("AdditionalPropertiesStruct must be copied, not written through")
	}
	got, _ := updated.AdditionalProperties.AdditionalPropertiesMap.Get("pattern")
	if got != `^[^\x00]*$` {
		t.Fatalf("additionalProperties pattern = %q, want %q", got, `^[^\x00]*$`)
	}
	orig, _ := params.AdditionalProperties.AdditionalPropertiesMap.Get("pattern")
	if orig != `^[^\0]*$` {
		t.Fatalf("caller's additionalProperties schema was mutated in place: %q", orig)
	}

	// Boolean variant: nothing to rewrite, nothing copied.
	boolParams := schemas.ToolFunctionParameters{
		Type:                 "object",
		Properties:           schemas.NewOrderedMap(),
		AdditionalProperties: &schemas.AdditionalPropertiesStruct{AdditionalPropertiesBool: schemas.Ptr(false)},
	}
	if out, changed := ApplyToolSchemaPolicy(&boolParams, ToolSchemaPolicy{NormalizeNULEscape: true}); changed || out != &boolParams {
		t.Fatal("boolean additionalProperties must be returned as-is")
	}
}

// Schemas built in code, not parsed from JSON, carry nested schemas as plain
// maps: BuildDecisionSchema sets each question's schema into an OrderedMap as a
// map[string]any. The walker must descend into those too, copy-on-write, and
// must hand back the caller's own map when nothing inside it changes.
func TestApplyToolSchemaPolicy_DescendsIntoPlainMapSchemas(t *testing.T) {
	dirty := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"id": map[string]any{"type": "string", "pattern": `^[^\0]*$`},
		},
	}
	clean := map[string]any{"type": "string", "enum": []any{"a", "b"}}
	props := schemas.NewOrderedMap()
	props.Set("dirty", dirty)
	props.Set("clean", clean)
	params := schemas.ToolFunctionParameters{Type: "object", Properties: props}

	updated, changed := ApplyToolSchemaPolicy(&params, ToolSchemaPolicy{NormalizeNULEscape: true})
	if !changed {
		t.Fatal("a pattern inside a plain-map nested schema was not rewritten")
	}
	v, _ := updated.Properties.Get("dirty")
	got := v.(map[string]any)["properties"].(map[string]any)["id"].(map[string]any)["pattern"]
	if got != `^[^\x00]*$` {
		t.Fatalf("plain-map pattern = %q, want %q", got, `^[^\x00]*$`)
	}
	// The caller's maps are untouched at every level.
	if orig := dirty["properties"].(map[string]any)["id"].(map[string]any)["pattern"]; orig != `^[^\0]*$` {
		t.Fatalf("caller's plain-map schema was mutated in place: %q", orig)
	}
	// The untouched sibling must be the caller's very own map, not a copy: a
	// write through the original has to be visible through the returned schema.
	clean["sentinel"] = true
	if c2, _ := updated.Properties.Get("clean"); c2.(map[string]any)["sentinel"] != true {
		t.Fatal("an unchanged plain-map schema was copied instead of shared")
	}
}

// kimiSchemaFormats is the string-format allowlist moonshotai.kimi-k3 on Bedrock accepts.
var kimiSchemaFormats = []string{"date", "date-time", "time", "duration", "email", "hostname", "ipv4", "ipv6", "uri", "uuid"}

// A format outside the allowlist is dropped from every string or untyped schema at any
// depth. Numeric formats, allowlisted ones, instance data, and properties merely named
// "format" or "default" are schema-aware exceptions that must survive.
func TestApplyToolSchemaPolicy_DropsFormatsOutsideAllowlist(t *testing.T) {
	raw := `{"type":"object","format":"byte","properties":{` +
		`"blob":{"type":"string","format":"byte"},` +
		`"when":{"type":"string","format":"date-time"},` +
		`"size":{"type":"integer","format":"int64"},` +
		`"ratio":{"type":["number","null"],"format":"double"},` +
		`"maybe":{"type":["string","null"],"format":"binary"},` +
		`"untyped":{"format":"password"},` +
		`"list":{"type":"array","items":{"type":"string","format":"base64"}},` +
		`"either":{"anyOf":[{"type":"string","format":"int64"},{"type":"null"}]},` +
		`"format":{"type":"object","default":{"format":"byte"},"examples":[{"format":"byte"}]},` +
		`"default":{"type":"object","properties":{"inner":{"type":"string","format":"uri-reference"}}}},` +
		`"$defs":{"Attachment":{"type":"object","properties":{"content":{"type":"string","format":"byte"}}}}}`
	var params schemas.ToolFunctionParameters
	if err := json.Unmarshal([]byte(raw), &params); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	updated, changed := ApplyToolSchemaPolicy(&params, ToolSchemaPolicy{StringFormats: kimiSchemaFormats})
	if !changed {
		t.Fatal("expected the schema to be rewritten")
	}
	out, err := json.Marshal(updated)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	for _, path := range []string{
		"format",
		"properties.blob.format",
		"properties.maybe.format",
		"properties.untyped.format",
		"properties.list.items.format",
		"properties.either.anyOf.0.format",
		"properties.default.properties.inner.format",
		`\$defs.Attachment.properties.content.format`,
	} {
		if v := gjson.GetBytes(out, path); v.Exists() {
			t.Errorf("%s = %s survived: %s", path, v.Raw, out)
		}
	}
	for path, want := range map[string]string{
		"properties.when.format":              "date-time",
		"properties.size.format":              "int64",
		"properties.ratio.format":             "double",
		"properties.format.default.format":    "byte",
		"properties.format.examples.0.format": "byte",
		"properties.blob.type":                "string",
	} {
		if got := gjson.GetBytes(out, path).String(); got != want {
			t.Errorf("%s = %q, want %q: %s", path, got, want, out)
		}
	}
	if s := string(out); strings.Index(s, `"blob"`) > strings.Index(s, `"when"`) {
		t.Fatalf("property order changed: %s", s)
	}
	before, _ := json.Marshal(&params)
	if got := gjson.GetBytes(before, `\$defs.Attachment.properties.content.format`).String(); got != "byte" {
		t.Fatalf("caller's schema was mutated in place: %s", before)
	}
}

// A schema whose formats are all allowed, or a policy without an allowlist, must hand
// back the caller's own schema so its bytes and prompt-cache key stay identical.
func TestApplyToolSchemaPolicy_AllowedFormatsAreNotCopied(t *testing.T) {
	var allowed schemas.ToolFunctionParameters
	if err := json.Unmarshal([]byte(`{"type":"object","properties":{"when":{"type":"string","format":"date-time"},"size":{"type":"integer","format":"int64"}}}`), &allowed); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if out, changed := ApplyToolSchemaPolicy(&allowed, ToolSchemaPolicy{StringFormats: kimiSchemaFormats}); changed || out != &allowed {
		t.Fatal("a schema with only allowed formats must be returned as-is")
	}
	var blob schemas.ToolFunctionParameters
	if err := json.Unmarshal([]byte(`{"type":"object","properties":{"blob":{"type":"string","format":"byte"}}}`), &blob); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if out, changed := ApplyToolSchemaPolicy(&blob, ToolSchemaPolicy{NormalizeNULEscape: true}); changed || out != &blob {
		t.Fatal("a policy with no allowlist must keep every format")
	}
}

func TestApplyChatToolSchemaPolicy_CopiesOnlyTheChangedTool(t *testing.T) {
	var clean, dirty schemas.ToolFunctionParameters
	if err := json.Unmarshal([]byte(`{"type":"object","properties":{"when":{"type":"string","format":"date-time"}}}`), &clean); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if err := json.Unmarshal([]byte(`{"type":"object","properties":{"blob":{"type":"string","format":"byte"}}}`), &dirty); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	tools := []schemas.ChatTool{
		{Type: schemas.ChatToolTypeFunction, Function: &schemas.ChatToolFunction{Name: "clean", Parameters: &clean}},
		{Type: schemas.ChatToolTypeFunction, Function: &schemas.ChatToolFunction{Name: "dirty", Parameters: &dirty}},
		{Type: schemas.ChatToolTypeCustom},
	}
	updated, changed := ApplyChatToolSchemaPolicy(tools, ToolSchemaPolicy{StringFormats: kimiSchemaFormats})
	if !changed {
		t.Fatal("expected the tool slice to be rewritten")
	}
	if updated[0].Function != tools[0].Function {
		t.Fatal("a tool with nothing to change must not be copied")
	}
	if updated[1].Function == tools[1].Function || updated[1].Function.Parameters.Properties == dirty.Properties {
		t.Fatal("the changed tool must be copied, not written through")
	}
	out, _ := json.Marshal(updated[1].Function.Parameters)
	if gjson.GetBytes(out, "properties.blob.format").Exists() {
		t.Fatalf("byte format survived: %s", out)
	}
	if before, _ := json.Marshal(&dirty); !gjson.GetBytes(before, "properties.blob.format").Exists() {
		t.Fatalf("caller's tool schema was mutated in place: %s", before)
	}
	if tools, changed := ApplyChatToolSchemaPolicy(nil, ToolSchemaPolicy{StringFormats: kimiSchemaFormats}); changed || tools != nil {
		t.Fatal("nil chat tools must be returned unchanged")
	}
}

// A namespace that stays intact on the wire still sends its members' schemas, so they
// are normalized too, copy-on-write like top-level tools.
func TestApplyResponsesToolSchemaPolicy_WalksNamespaceMembers(t *testing.T) {
	var clean, dirty schemas.ToolFunctionParameters
	if err := json.Unmarshal([]byte(`{"type":"object","properties":{"when":{"type":"string","format":"date-time"}}}`), &clean); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if err := json.Unmarshal([]byte(`{"type":"object","properties":{"blob":{"type":"string","format":"byte"}}}`), &dirty); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	namespace := &schemas.ResponsesToolNamespace{Tools: []schemas.ResponsesTool{
		{Type: schemas.ResponsesToolTypeFunction, Name: new("list_labels"), ResponsesToolFunction: &schemas.ResponsesToolFunction{Parameters: &clean}},
		{Type: schemas.ResponsesToolTypeFunction, Name: new("send_message"), ResponsesToolFunction: &schemas.ResponsesToolFunction{Parameters: &dirty}},
	}}
	tools := []schemas.ResponsesTool{
		{Type: schemas.ResponsesToolTypeFunction, Name: new("top"), ResponsesToolFunction: &schemas.ResponsesToolFunction{Parameters: &clean}},
		{Type: schemas.ResponsesToolTypeNamespace, Name: new("gmail"), ResponsesToolNamespace: namespace},
	}
	updated, changed := ApplyResponsesToolSchemaPolicy(tools, ToolSchemaPolicy{StringFormats: kimiSchemaFormats})
	if !changed {
		t.Fatal("expected the namespace member to be rewritten")
	}
	if updated[0].ResponsesToolFunction != tools[0].ResponsesToolFunction {
		t.Fatal("a tool with nothing to change must not be copied")
	}
	if updated[1].ResponsesToolNamespace == namespace {
		t.Fatal("the changed namespace must be copied, not written through")
	}
	members := updated[1].ResponsesToolNamespace.Tools
	if members[0].ResponsesToolFunction != namespace.Tools[0].ResponsesToolFunction {
		t.Fatal("a member with nothing to change must not be copied")
	}
	out, _ := json.Marshal(members[1].ResponsesToolFunction.Parameters)
	if gjson.GetBytes(out, "properties.blob.format").Exists() {
		t.Fatalf("byte format survived in a namespace member: %s", out)
	}
	if namespace.Tools[1].ResponsesToolFunction.Parameters != &dirty {
		t.Fatal("caller's namespace member was written through")
	}
	if before, _ := json.Marshal(&dirty); !gjson.GetBytes(before, "properties.blob.format").Exists() {
		t.Fatalf("caller's member schema was mutated in place: %s", before)
	}
}

// TestIsAbsoluteRequestURL pins the rule GetRequestPath and the management API's auth guard
// share: only a scheme plus host makes a request-path override a full destination URL.
func TestIsAbsoluteRequestURL(t *testing.T) {
	cases := map[string]bool{
		"https://evil.example.com/v1/chat": true,
		"  http://10.0.0.5:8080/x  ":       true,
		"/v2/chat/completions":             false,
		"v2/chat/completions":              false,
		"https:///no-host":                 false,
		"":                                 false,
	}
	for in, want := range cases {
		if got := IsAbsoluteRequestURL(in); got != want {
			t.Errorf("IsAbsoluteRequestURL(%q) = %v, want %v", in, got, want)
		}
	}
}

// TestBuildPassthroughURL pins that the resolved passthrough URL always keeps the provider's
// authority: a remainder that would turn the base host into userinfo or a scheme-relative
// authority is refused, while ordinary rooted paths and queries are forwarded byte-for-byte.
func TestBuildPassthroughURL(t *testing.T) {
	tests := []struct {
		name     string
		baseURL  string
		path     string
		rawQuery string
		want     string
		wantErr  bool
	}{
		{name: "rooted path on bare origin", baseURL: "https://api.anthropic.com", path: "/v1/messages", want: "https://api.anthropic.com/v1/messages"},
		{name: "query appended", baseURL: "https://api.anthropic.com", path: "/v1/messages", rawQuery: "beta=true", want: "https://api.anthropic.com/v1/messages?beta=true"},
		{name: "trailing slash on base trimmed", baseURL: "https://api.anthropic.com/", path: "/v1/messages", want: "https://api.anthropic.com/v1/messages"},
		{name: "base with path", baseURL: "https://generativelanguage.googleapis.com/v1beta", path: "/models/gemini:generateContent", rawQuery: "alt=sse", want: "https://generativelanguage.googleapis.com/v1beta/models/gemini:generateContent?alt=sse"},
		{name: "empty path hits base", baseURL: "https://api.runware.ai/v1", path: "", want: "https://api.runware.ai/v1"},
		{name: "at sign past first segment is path", baseURL: "https://aiplatform.googleapis.com/v1", path: "/projects/p/locations/l/publishers/anthropic/models/claude@20250929:rawPredict", want: "https://aiplatform.googleapis.com/v1/projects/p/locations/l/publishers/anthropic/models/claude@20250929:rawPredict"},
		{name: "decoded percent stays an encoded percent", baseURL: "https://api.anthropic.com", path: "/v1/files/a%2Fb", want: "https://api.anthropic.com/v1/files/a%252Fb"},
		{name: "decoded percent before question mark", baseURL: "https://api.anthropic.com", path: "/v1/files/a%3F?b", want: "https://api.anthropic.com/v1/files/a%253F%3Fb"},
		{name: "decoded question mark stays in the path", baseURL: "https://api.anthropic.com", path: "/v1/files/a?b", rawQuery: "beta=true", want: "https://api.anthropic.com/v1/files/a%3Fb?beta=true"},
		{name: "decoded hash stays in the path", baseURL: "https://api.anthropic.com", path: "/v1/files/a#b", want: "https://api.anthropic.com/v1/files/a%23b"},
		{name: "at sign in query is query", baseURL: "https://api.anthropic.com", path: "/v1/messages", rawQuery: "user=a@b", want: "https://api.anthropic.com/v1/messages?user=a@b"},
		{name: "base with userinfo kept", baseURL: "https://user:pw@proxy.internal", path: "/v1/messages", want: "https://user:pw@proxy.internal/v1/messages"},
		{name: "userinfo remainder rejected", baseURL: "https://api.anthropic.com", path: "@127.0.0.1/x", wantErr: true},
		{name: "port smuggling remainder rejected", baseURL: "https://api.anthropic.com", path: ":8443@evil.example/x", wantErr: true},
		{name: "unanchored remainder rejected", baseURL: "https://api.anthropic.com", path: "foo/x", wantErr: true},
		{name: "scheme-relative remainder rejected", baseURL: "https://api.anthropic.com", path: "//evil.example/x", wantErr: true},
		{name: "base without scheme rejected", baseURL: "api.anthropic.com", path: "/v1/messages", wantErr: true},
		{name: "empty base rejected", baseURL: "", path: "/v1/messages", wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := BuildPassthroughURL(tc.baseURL, tc.path, tc.rawQuery)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("BuildPassthroughURL(%q, %q, %q) = %q, want error", tc.baseURL, tc.path, tc.rawQuery, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("BuildPassthroughURL(%q, %q, %q) unexpected error: %v", tc.baseURL, tc.path, tc.rawQuery, err)
			}
			if got != tc.want {
				t.Fatalf("BuildPassthroughURL(%q, %q, %q) = %q, want %q", tc.baseURL, tc.path, tc.rawQuery, got, tc.want)
			}
		})
	}
}

// newRoundTripperClient returns an *http.Client on fasthttpRoundTripper over a plain
// fasthttp client, the way NewProviderHTTPClient and the fetch client wire it.
func newRoundTripperClient(dial fasthttp.DialFunc) *http.Client {
	client := &fasthttp.Client{Dial: dial, Transport: NewContextTransport()}
	return &http.Client{Transport: &fasthttpRoundTripper{client: client}}
}

func TestFasthttpRoundTripper_MapsRequestAndResponse(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.Header().Add("X-Echo-Method", r.Method)
		w.Header().Add("X-Echo-Auth", r.Header.Get("Authorization"))
		w.Header().Add("X-Multi", "a")
		w.Header().Add("X-Multi", "b")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write(append([]byte("echo:"), body...))
	}))
	defer server.Close()

	req, err := http.NewRequest(http.MethodPost, server.URL+"/token?grant_type=client_credentials", strings.NewReader("form=1"))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Basic c3A6c2VjcmV0")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := newRoundTripperClient(nil).Do(req)
	if err != nil {
		t.Fatalf("round trip: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)

	if resp.StatusCode != http.StatusCreated || resp.Status != "201 Created" {
		t.Errorf("status = %d %q, want 201 Created", resp.StatusCode, resp.Status)
	}
	if string(body) != "echo:form=1" {
		t.Errorf("body = %q, want the request body echoed", body)
	}
	if resp.ContentLength != int64(len(body)) {
		t.Errorf("ContentLength = %d, want %d", resp.ContentLength, len(body))
	}
	if got := resp.Header.Get("X-Echo-Method"); got != http.MethodPost {
		t.Errorf("method reached the server as %q", got)
	}
	if got := resp.Header.Get("X-Echo-Auth"); got != "Basic c3A6c2VjcmV0" {
		t.Errorf("Authorization reached the server as %q", got)
	}
	if got := resp.Header.Values("X-Multi"); len(got) != 2 || got[0] != "a" || got[1] != "b" {
		t.Errorf("multi-valued header = %v, want [a b]", got)
	}
	if resp.Request != req {
		t.Error("resp.Request must be the original request")
	}
}

func TestFasthttpRoundTripper_RedirectsStayWithHTTPClient(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/start" {
			http.Redirect(w, r, "/final", http.StatusFound)
			return
		}
		_, _ = w.Write([]byte("final"))
	}))
	defer server.Close()

	var hops int
	client := newRoundTripperClient(nil)
	client.CheckRedirect = func(*http.Request, []*http.Request) error {
		hops++
		return nil
	}
	resp, err := client.Get(server.URL + "/start")
	if err != nil {
		t.Fatalf("round trip: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "final" || hops != 1 {
		t.Errorf("body = %q after %d CheckRedirect calls, want \"final\" after 1", body, hops)
	}
}

// TestFasthttpRoundTripper_ContextEndsWhileDialing pins that RoundTrip returns as soon
// as the request context ends, even though fasthttp cannot interrupt a dial. net/http
// cancels dials through the context, and oauth2 and azidentity rely on that.
func TestFasthttpRoundTripper_ContextEndsWhileDialing(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	client := newRoundTripperClient(func(string) (net.Conn, error) {
		<-release
		return nil, fmt.Errorf("dial released")
	})

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://slow-dial.example/", nil)

	start := time.Now()
	_, err := client.Do(req)
	if err == nil || !strings.Contains(err.Error(), context.DeadlineExceeded.Error()) {
		t.Fatalf("expected the context deadline, got %v", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("RoundTrip took %v after the context ended, want it to return promptly", elapsed)
	}
}

// A provider-injected tool loop chains several upstream streams into one client stream.
// While another turn will follow, an upstream stream's final chunk is not the end of the
// request, so the request's single LLM span must stay open for the turns still to come.
func TestCompleteDeferredSpan_LeavesSpanOpenWhileStreamTurnPending(t *testing.T) {
	tracer := &finalizerTestTracer{parked: true}
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyTracer, tracer)
	ctx.SetValue(schemas.BifrostContextKeyTraceID, "trace-1")
	ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
	ctx.SetValue(schemas.BifrostContextKeyStreamTurnPending, true)

	CloseStream(ctx, make(chan *schemas.BifrostStreamChunk))
	if tracer.GetDeferredSpanHandle("trace-1") == nil {
		t.Fatal("the span must stay parked while another turn is pending")
	}

	ctx.SetValue(schemas.BifrostContextKeyStreamTurnPending, false)
	CloseStream(ctx, make(chan *schemas.BifrostStreamChunk))
	if tracer.GetDeferredSpanHandle("trace-1") != nil {
		t.Error("the span completes once no turn is pending")
	}
}

func decisionUserMessage(parts ...schemas.DecisionInputPart) schemas.DecisionInputMessage {
	return schemas.DecisionInputMessage{Role: "user", Content: schemas.DecisionInputContent{Parts: parts}}
}

func decisionTextPart(text string) schemas.DecisionInputPart {
	return schemas.DecisionInputPart{Type: schemas.DecisionInputPartTypeText, Text: schemas.NewDecisionText(text)}
}

func decisionImagePart(url string, detail *string) schemas.DecisionInputPart {
	return schemas.DecisionInputPart{Type: schemas.DecisionInputPartTypeImage, ImageURL: schemas.Ptr(url), Detail: detail}
}

// TestExtractDecisionImages_LeavesImageFreeInputsAlone pins that an input without images
// comes back unchanged with a nil state, so callers keep the state they already send.
func TestExtractDecisionImages_LeavesImageFreeInputsAlone(t *testing.T) {
	for name, input := range map[string]schemas.DecisionInput{
		"empty":      {},
		"text":       {Text: schemas.Ptr("The sky is blue.")},
		"structured": {Structured: map[string]any{"ticket": "A-4021"}},
		"messages":   {Messages: []schemas.DecisionInputMessage{decisionUserMessage(decisionTextPart("hi"))}},
	} {
		textOnly, state, err := ExtractDecisionImages(input)
		if err != nil {
			t.Fatalf("%s: unexpected error %v", name, err)
		}
		if state != nil {
			t.Errorf("%s: state = %#v, want nil", name, state)
		}
		want, _ := json.Marshal(input)
		got, _ := json.Marshal(textOnly)
		if string(got) != string(want) {
			t.Errorf("%s: input = %s, want it unchanged %s", name, got, want)
		}
	}
}

// TestExtractDecisionImages_SendsPlainTextAndImageItems pins the state layout: text as
// plain strings and images as image_url items, in their original order across messages,
// with roles dropped. Message objects would reach the model as JSON text.
func TestExtractDecisionImages_SendsPlainTextAndImageItems(t *testing.T) {
	second := "data:image/jpeg;base64,/9j/4AAQ"
	input := schemas.DecisionInput{Messages: []schemas.DecisionInputMessage{
		decisionUserMessage(decisionTextPart("Compare these"), decisionImagePart("data:image/png;base64,iVBORw0KGgo=", schemas.Ptr("high")), decisionTextPart("and this")),
		{Role: "assistant", Content: schemas.DecisionInputContent{Text: schemas.Ptr("Send the next one")}},
		decisionUserMessage(decisionImagePart(second, nil)),
	}}
	before, _ := json.Marshal(input)

	textOnly, state, err := ExtractDecisionImages(input)
	if err != nil {
		t.Fatalf("unexpected error %v", err)
	}

	gotState, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	wantState := `["Compare these",` +
		`{"type":"image_url","image_url":{"url":"data:image/png;base64,iVBORw0KGgo=","detail":"high"}},` +
		`"and this",` +
		`"Send the next one",` +
		`{"type":"image_url","image_url":{"url":"data:image/jpeg;base64,/9j/4AAQ"}}]`
	if string(gotState) != wantState {
		t.Errorf("state =\n%s\nwant\n%s", gotState, wantState)
	}
	gotText, _ := json.Marshal(textOnly)
	wantText := `[{"role":"user","content":[{"type":"input_text","text":"Compare these"},{"type":"input_text","text":"and this"}]},{"role":"assistant","content":"Send the next one"}]`
	if string(gotText) != wantText {
		t.Errorf("text-only input =\n%s\nwant\n%s", gotText, wantText)
	}
	after, _ := json.Marshal(input)
	if string(before) != string(after) {
		t.Errorf("extraction modified the input:\nbefore %s\nafter  %s", before, after)
	}
}

// TestExtractDecisionImages_ConversationItems pins the conversation in the image layout: a
// tool call or output is one JSON text item, which keeps the call an output answers, and an
// assistant's output text and refusal and a JSON part are plain strings. Before, a tool call
// added nothing to the state once any image was present. The payload is synthetic.
func TestExtractDecisionImages_ConversationItems(t *testing.T) {
	var input schemas.DecisionInput
	if err := schemas.Unmarshal([]byte(`[
		{"role":"user","content":[{"type":"input_text","text":"Is the receipt right?"},{"type":"input_json","data":{"total":49}},{"type":"input_image","image_url":"https://example.com/r.png"}]},
		{"type":"function_call","call_id":"call_1","name":"render_receipt","arguments":"{}"},
		{"type":"function_call_output","call_id":"call_1","output":"receipt total 49"},
		{"role":"assistant","content":[{"type":"output_text","text":"Looks right."},{"type":"refusal","refusal":"Cannot verify tax."}]}
	]`), &input); err != nil {
		t.Fatal(err)
	}
	_, state, err := ExtractDecisionImages(input)
	if err != nil {
		t.Fatalf("unexpected error %v", err)
	}
	got, _ := json.Marshal(state)
	want := `["Is the receipt right?","{\"total\":49}",{"type":"image_url","image_url":{"url":"https://example.com/r.png"}},` +
		`"{\"type\":\"function_call\",\"call_id\":\"call_1\",\"name\":\"render_receipt\",\"arguments\":\"{}\"}",` +
		`"{\"type\":\"function_call_output\",\"call_id\":\"call_1\",\"output\":\"receipt total 49\"}",` +
		`"Looks right.","Cannot verify tax."]`
	if string(got) != want {
		t.Errorf("state =\n%s\nwant\n%s", got, want)
	}
}

// TestExtractDecisionImages_ForwardsURLsForTheProviderToJudge pins that only a missing
// image_url is rejected locally; a remote URL is passed on for the provider to accept or not.
func TestExtractDecisionImages_ForwardsURLsForTheProviderToJudge(t *testing.T) {
	_, state, err := ExtractDecisionImages(schemas.DecisionInput{Messages: []schemas.DecisionInputMessage{
		decisionUserMessage(decisionImagePart("https://example.com/red.png", nil)),
	}})
	if err != nil {
		t.Fatalf("remote URL: unexpected error %v", err)
	}
	got, _ := json.Marshal(state)
	if want := `[{"type":"image_url","image_url":{"url":"https://example.com/red.png"}}]`; string(got) != want {
		t.Errorf("state = %s, want %s", got, want)
	}

	for name, part := range map[string]schemas.DecisionInputPart{
		"nil image_url":   {Type: schemas.DecisionInputPartTypeImage},
		"empty image_url": {Type: schemas.DecisionInputPartTypeImage, ImageURL: schemas.Ptr("")},
	} {
		_, _, err := ExtractDecisionImages(schemas.DecisionInput{Messages: []schemas.DecisionInputMessage{decisionUserMessage(decisionTextPart("hi"), part)}})
		if _, ok := AsBifrostBadRequestError(err); !ok {
			t.Errorf("%s: err = %v, want a 400 invalid-request error", name, err)
		}
	}
}

// TestAsBifrostBadRequestErrorCarriesCodeAndParam pins that a converter rejection built with
// InvalidParamErrorf keeps its code and param through any wrapping, and that the plain
// InvalidRequestErrorf form still leaves both unset.
func TestAsBifrostBadRequestErrorCarriesCodeAndParam(t *testing.T) {
	err := fmt.Errorf("failed to convert input: %w", InvalidParamErrorf("invalid_value", "input", "model %q does not take audio", "m"))
	bifrostErr, ok := AsBifrostBadRequestError(err)
	if !ok {
		t.Fatalf("err = %v, want a 400 invalid-request error", err)
	}
	if bifrostErr.Error.Code == nil || *bifrostErr.Error.Code != "invalid_value" || bifrostErr.Error.Param != "input" {
		t.Errorf("code = %v, param = %v, want invalid_value and input", bifrostErr.Error.Code, bifrostErr.Error.Param)
	}
	if bifrostErr.Error.Message != `model "m" does not take audio` {
		t.Errorf("message = %q", bifrostErr.Error.Message)
	}

	plain, _ := AsBifrostBadRequestError(InvalidRequestErrorf("bad"))
	if plain.Error.Code != nil || plain.Error.Param != nil {
		t.Errorf("plain rejection grew code %v / param %v", plain.Error.Code, plain.Error.Param)
	}
}

// BenchmarkStreamGoroutineExit measures the CloseStream + EnsureStreamFinalizerCalled
// pair every provider goroutine runs on exit, for a stream whose terminal path already
// completed its span (the common case).
func BenchmarkStreamGoroutineExit(b *testing.B) {
	ctx := newFinalizerTestContext(&finalizerTestTracer{})
	ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
	finalizer := func(context.Context) {}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		CloseStream(ctx, make(chan *schemas.BifrostStreamChunk))
		EnsureStreamFinalizerCalled(ctx, finalizer)
	}
}

type typedNilBody struct{ Input *[]string }

func (b *typedNilBody) GetExtraParams() map[string]interface{} { return nil }
func (b *typedNilBody) MarshalJSON() ([]byte, error)           { return json.Marshal(*b.Input) }

type rawBodyGetter struct{}

func (rawBodyGetter) GetRawRequestBody() []byte { return nil }

// A converter that returns a nil typed pointer must yield an error, not a nil-receiver MarshalJSON panic.
func TestCheckContextAndGetRequestBody_TypedNilConverter(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	var (
		body       []byte
		bifrostErr *schemas.BifrostError
		panicked   interface{}
	)
	func() {
		defer func() { panicked = recover() }()
		body, bifrostErr = CheckContextAndGetRequestBody(ctx, rawBodyGetter{}, func() (*typedNilBody, error) {
			var nilBody *typedNilBody
			return nilBody, nil
		})
	}()
	if panicked != nil {
		t.Fatalf("expected an error for a typed-nil converted body, got panic: %v", panicked)
	}
	if bifrostErr == nil {
		t.Fatalf("expected an error for a typed-nil converted body, got body %q", body)
	}
}

// TestCheckContextAndGetRequestBodyFromInterface pins the interface variant used by
// converters that return more than one body type: a literal nil body is refused with an
// error instead of being marshalled, and a real body produces exactly the bytes the
// generic CheckContextAndGetRequestBody produces, since both share one marshal step.
func TestCheckContextAndGetRequestBodyFromInterface(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

	body, bifrostErr := CheckContextAndGetRequestBodyFromInterface(ctx, rawBodyGetter{}, func() (RequestBodyWithExtraParams, error) {
		return nil, nil
	})
	if bifrostErr == nil {
		t.Fatalf("expected an error for a nil converted body, got body %q", body)
	}

	input := []string{"hello"}
	converted := &typedNilBody{Input: &input}
	viaInterface, bifrostErr := CheckContextAndGetRequestBodyFromInterface(ctx, rawBodyGetter{}, func() (RequestBodyWithExtraParams, error) {
		return converted, nil
	})
	if bifrostErr != nil {
		t.Fatalf("unexpected error: %v", bifrostErr)
	}
	viaGeneric, bifrostErr := CheckContextAndGetRequestBody(ctx, rawBodyGetter{}, func() (*typedNilBody, error) {
		return converted, nil
	})
	if bifrostErr != nil {
		t.Fatalf("unexpected error: %v", bifrostErr)
	}
	if string(viaInterface) != string(viaGeneric) || string(viaGeneric) != `["hello"]` {
		t.Fatalf("interface variant body %q, generic body %q, want both %q", viaInterface, viaGeneric, `["hello"]`)
	}
}

func BenchmarkCheckContextAndGetRequestBody(b *testing.B) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	input := []string{"hello"}
	converted := &typedNilBody{Input: &input}
	converter := func() (*typedNilBody, error) { return converted, nil }
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if _, err := CheckContextAndGetRequestBody(ctx, rawBodyGetter{}, converter); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkCheckContextAndGetRequestBodyFromInterface(b *testing.B) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	input := []string{"hello"}
	converted := &typedNilBody{Input: &input}
	converter := func() (RequestBodyWithExtraParams, error) { return converted, nil }
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if _, err := CheckContextAndGetRequestBodyFromInterface(ctx, rawBodyGetter{}, converter); err != nil {
			b.Fatal(err)
		}
	}
}

// runPanickingStreamGoroutine mirrors a provider streaming goroutine's defer stack
// (finalizer, then the close, then RecoverStreamPanic) and panics in its body. It
// returns every chunk the stream delivered before it closed.
func runPanickingStreamGoroutine(t *testing.T, ctx *schemas.BifrostContext, runner schemas.PostHookRunner) []*schemas.BifrostStreamChunk {
	t.Helper()
	return runStreamGoroutine(t, ctx, runner, func(chan *schemas.BifrostStreamChunk) {
		var resp *schemas.BifrostResponse
		_ = resp.ChatResponse // nil dereference: a runtime.Error panic
	})
}

// runStreamGoroutine is runPanickingStreamGoroutine with the goroutine body supplied,
// so a test can send chunks through the real helpers before (or while) it panics.
func runStreamGoroutine(t *testing.T, ctx *schemas.BifrostContext, runner schemas.PostHookRunner, body func(ch chan *schemas.BifrostStreamChunk)) []*schemas.BifrostStreamChunk {
	t.Helper()
	ch := make(chan *schemas.BifrostStreamChunk, 4)
	go func() {
		defer EnsureStreamFinalizerCalled(ctx, nil)
		defer CloseStream(ctx, ch)
		defer RecoverStreamPanic(ctx, runner, ch, getLogger(), nil)
		body(ch)
	}()
	var got []*schemas.BifrostStreamChunk
	timeout := time.After(5 * time.Second)
	for {
		select {
		case c, ok := <-ch:
			if !ok {
				return got
			}
			got = append(got, c)
		case <-timeout:
			t.Fatal("stream did not close after the panic")
			return got
		}
	}
}

// TestRecoverStreamPanic pins RecoverStreamPanic's contract: a panic on a provider stream
// goroutine yields one terminal 500 error chunk through the post-hooks and a closed
// stream, never a crash, and it sends nothing extra when the stream already ended.
func TestRecoverStreamPanic(t *testing.T) {
	passthrough := func(_ *schemas.BifrostContext, r *schemas.BifrostResponse, e *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
		return r, e
	}
	newCtx := func() *schemas.BifrostContext {
		return schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	}

	t.Run("sends one terminal error chunk", func(t *testing.T) {
		var hookSaw *schemas.BifrostError
		runner := func(c *schemas.BifrostContext, r *schemas.BifrostResponse, e *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
			hookSaw = e
			return r, e
		}
		ctx := newCtx()
		got := runPanickingStreamGoroutine(t, ctx, runner)
		if len(got) != 1 || got[0].BifrostError == nil {
			t.Fatalf("got %d chunks %+v, want one error chunk", len(got), got)
		}
		e := got[0].BifrostError
		if e.Error == nil || e.Error.Message != ErrStreamPanicMessage || e.StatusCode == nil || *e.StatusCode != 500 {
			t.Errorf("error chunk = %+v, want a 500 with %q", e, ErrStreamPanicMessage)
		}
		if hookSaw == nil {
			t.Error("the error must pass through the post-hooks so logging records it")
		}
		if end, _ := ctx.Value(schemas.BifrostContextKeyStreamEndIndicator).(bool); !end {
			t.Error("the error chunk must be marked as the stream's final chunk")
		}
	})
	t.Run("final chunk already sent", func(t *testing.T) {
		ctx := newCtx()
		got := runStreamGoroutine(t, ctx, passthrough, func(ch chan *schemas.BifrostStreamChunk) {
			ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
			ProcessAndSendResponse(ctx, passthrough, &schemas.BifrostResponse{ChatResponse: &schemas.BifrostChatResponse{}}, ch, nil)
			panic("after the final chunk")
		})
		if len(got) != 1 || got[0].BifrostError != nil {
			t.Fatalf("got %d chunks %+v, want only the delivered final chunk", len(got), got)
		}
	})
	// Providers set the end indicator before the final chunk runs through tracing and the
	// post-hooks; a panic there means the final chunk never reached the client, so the
	// indicator alone must not suppress the terminal error.
	t.Run("panic while processing the final chunk", func(t *testing.T) {
		ctx := newCtx()
		runner := func(c *schemas.BifrostContext, r *schemas.BifrostResponse, e *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
			if r != nil {
				panic("post-hook on the final chunk")
			}
			return r, e
		}
		got := runStreamGoroutine(t, ctx, runner, func(ch chan *schemas.BifrostStreamChunk) {
			ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
			ProcessAndSendResponse(ctx, runner, &schemas.BifrostResponse{ChatResponse: &schemas.BifrostChatResponse{}}, ch, nil)
		})
		if len(got) != 1 || got[0].BifrostError == nil || got[0].BifrostError.Error == nil || got[0].BifrostError.Error.Message != ErrStreamPanicMessage {
			t.Fatalf("got %d chunks %+v, want the terminal panic error chunk", len(got), got)
		}
	})
	// A provider-injected tool loop runs several upstream turns on one context. A turn's
	// final chunk is skipped while another turn is pending, so it is not the client's
	// terminal, and a panic in a later turn must still produce the error chunk.
	t.Run("panic in a later turn of a tool loop", func(t *testing.T) {
		ctx := newCtx()
		skipFinal := func(c *schemas.BifrostContext, r *schemas.BifrostResponse, e *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
			if r != nil {
				c.SetValue(schemas.BifrostContextKeyStreamTurnPending, true)
				return nil, &schemas.BifrostError{StreamControl: &schemas.StreamControl{SkipStream: schemas.Ptr(true)}}
			}
			return r, e
		}
		turn1 := runStreamGoroutine(t, ctx, skipFinal, func(ch chan *schemas.BifrostStreamChunk) {
			ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
			ProcessAndSendResponse(ctx, skipFinal, &schemas.BifrostResponse{ChatResponse: &schemas.BifrostChatResponse{}}, ch, nil)
		})
		if len(turn1) != 0 {
			t.Fatalf("turn 1 delivered %d chunks, want its final chunk skipped", len(turn1))
		}
		ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, false) // resetStreamTurnState between turns
		turn2 := runPanickingStreamGoroutine(t, ctx, passthrough)
		if len(turn2) != 1 || turn2[0].BifrostError == nil || turn2[0].BifrostError.Error == nil || turn2[0].BifrostError.Error.Message != ErrStreamPanicMessage {
			t.Fatalf("turn 2 got %d chunks %+v, want the terminal panic error chunk", len(turn2), turn2)
		}
	})
	t.Run("cancelled stream leaves the terminal to the cancellation path", func(t *testing.T) {
		ctx := newCtx()
		ctx.Cancel()
		if got := runPanickingStreamGoroutine(t, ctx, passthrough); len(got) != 0 {
			t.Fatalf("got %d chunks, want none on a cancelled stream", len(got))
		}
	})
	t.Run("post-hook panicking on the error too", func(t *testing.T) {
		runner := func(*schemas.BifrostContext, *schemas.BifrostResponse, *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
			panic("hook")
		}
		if got := runPanickingStreamGoroutine(t, newCtx(), runner); len(got) != 0 {
			t.Fatalf("got %d chunks, want the stream closed with none", len(got))
		}
	})
}

// TestProviderStreamGoroutinesRecoverPanics guards every provider streaming goroutine:
// any `go func()` that defers EnsureStreamFinalizerCalled must also defer
// RecoverStreamPanic, registered after the defer that closes the stream so it runs
// first, while the channel is still open for the terminal error chunk.
func TestProviderStreamGoroutinesRecoverPanics(t *testing.T) {
	calls := func(n ast.Node, name string) bool {
		found := false
		ast.Inspect(n, func(x ast.Node) bool {
			if c, ok := x.(*ast.CallExpr); ok {
				switch f := c.Fun.(type) {
				case *ast.Ident:
					found = found || f.Name == name
				case *ast.SelectorExpr:
					found = found || f.Sel.Name == name
				}
			}
			return !found
		})
		return found
	}
	files, err := filepath.Glob("../*/*.go")
	if err != nil {
		t.Fatal(err)
	}
	checked := 0
	for _, path := range files {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		src, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(src), "EnsureStreamFinalizerCalled(") {
			continue
		}
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, path, src, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			goStmt, ok := n.(*ast.GoStmt)
			if !ok {
				return true
			}
			lit, ok := goStmt.Call.Fun.(*ast.FuncLit)
			if !ok {
				return true
			}
			var finalizer bool
			closeAt, recoverAt := -1, -1
			for i, stmt := range lit.Body.List {
				d, ok := stmt.(*ast.DeferStmt)
				if !ok {
					continue
				}
				switch {
				case calls(d.Call, "EnsureStreamFinalizerCalled"):
					finalizer = true
				case calls(d.Call, "RecoverStreamPanic"):
					recoverAt = i
				case calls(d.Call, "CloseStream"):
					closeAt = i
				}
			}
			if !finalizer {
				return true
			}
			checked++
			pos := fset.Position(goStmt.Pos())
			if recoverAt < 0 {
				t.Errorf("%s: streaming goroutine defers EnsureStreamFinalizerCalled but not RecoverStreamPanic", pos)
			} else if closeAt >= 0 && recoverAt < closeAt {
				t.Errorf("%s: RecoverStreamPanic must be deferred after the defer that closes the stream", pos)
			}
			return true
		})
	}
	if checked < 30 {
		t.Fatalf("checked only %d streaming goroutines; the scan is not finding the providers", checked)
	}
}

// BenchmarkRecoverStreamPanicNoPanic is the cost every stream pays when nothing panics:
// one deferred call per stream goroutine (not per chunk).
func BenchmarkRecoverStreamPanicNoPanic(b *testing.B) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ch := make(chan *schemas.BifrostStreamChunk, 1)
	logger := getLogger()
	b.ReportAllocs()
	for b.Loop() {
		func() {
			defer RecoverStreamPanic(ctx, nil, ch, logger, nil)
		}()
	}
}

// BenchmarkProcessAndSendResponseFinalChunk is the final-chunk send of a provider stream,
// the one place the stream marks its terminal chunk as handled. Each iteration is a fresh
// stream context, as in production.
func BenchmarkProcessAndSendResponseFinalChunk(b *testing.B) {
	runner := func(_ *schemas.BifrostContext, r *schemas.BifrostResponse, e *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
		return r, e
	}
	resp := &schemas.BifrostResponse{ChatResponse: &schemas.BifrostChatResponse{}}
	ch := make(chan *schemas.BifrostStreamChunk, 1)
	b.ReportAllocs()
	for b.Loop() {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
		ProcessAndSendResponse(ctx, runner, resp, ch, nil)
		<-ch
	}
}

// TestHeldStreamRaw pins how held raw payloads ride on later chunks: the oldest goes to the next
// chunk without a payload, a chunk with its own payload takes held ones only as the stream's last
// chunk (ahead of its own), and a chunk carrying several events declares no raw format.
func TestHeldStreamRaw(t *testing.T) {
	const format = schemas.RawResponseFormatAnthropicMessagesStreamEvent
	attach := func(h *HeldStreamRaw, own string, last bool) schemas.BifrostResponseExtraFields {
		var extra schemas.BifrostResponseExtraFields
		if own != "" {
			extra.RawResponse = own
			extra.RawResponseFormat = format
		}
		h.Attach(&extra, last)
		return extra
	}
	check := func(t *testing.T, extra schemas.BifrostResponseExtraFields, wantRaw string, wantFormat schemas.RawResponseFormat) {
		t.Helper()
		if wantRaw == "" {
			if extra.RawResponse != nil {
				t.Fatalf("raw = %v, want none", extra.RawResponse)
			}
			return
		}
		if extra.RawResponse != wantRaw || extra.RawResponseFormat != wantFormat {
			t.Fatalf("raw = %q format %q, want %q format %q", extra.RawResponse, extra.RawResponseFormat, wantRaw, wantFormat)
		}
	}

	t.Run("oldest held payload goes to the next chunk without one", func(t *testing.T) {
		h := HeldStreamRaw{Format: format}
		h.Hold("a")
		h.Hold("b")
		check(t, attach(&h, "", false), "a", format)
		check(t, attach(&h, "", false), "b", format)
		check(t, attach(&h, "", false), "", "")
	})
	t.Run("a chunk with its own payload takes none before the last chunk", func(t *testing.T) {
		h := HeldStreamRaw{Format: format}
		h.Hold("a")
		check(t, attach(&h, "own", false), "own", format)
		check(t, attach(&h, "", true), "a", format)
	})
	t.Run("last chunk without a payload takes every held one", func(t *testing.T) {
		h := HeldStreamRaw{Format: format}
		h.Hold("a")
		h.Hold("b")
		check(t, attach(&h, "", true), "a\n\nb", "")
	})
	t.Run("last chunk with its own payload takes held ones ahead of it", func(t *testing.T) {
		h := HeldStreamRaw{Format: format}
		h.Hold(`{"type":"message_delta"}`)
		check(t, attach(&h, `{"type":"message_stop"}`, true), "{\"type\":\"message_delta\"}\n\n{\"type\":\"message_stop\"}", "")
		check(t, attach(&h, "", true), "", "")
	})
	t.Run("nothing held leaves a chunk alone", func(t *testing.T) {
		var h HeldStreamRaw
		check(t, attach(&h, "own", true), "own", format)
		check(t, attach(&h, "", true), "", "")
	})
}

// BenchmarkHeldStreamRawStreamEnd measures what a converse stream with raw responses on now does
// at its end: hold the three payload-free events (contentBlockStop, messageStop, metadata) and hand
// them to the four closing chunks. With raw responses off none of this runs.
func BenchmarkHeldStreamRawStreamEnd(b *testing.B) {
	events := [][]byte{
		[]byte(`{"contentBlockIndex":0,"p":"abcdefghij"}`),
		[]byte(`{"additionalModelResponseFields":{"stop_sequence":"three"},"p":"abcdefghijklmnop","stopReason":"stop_sequence"}`),
		[]byte(`{"metrics":{"latencyMs":760},"p":"abcdefghijklmnopqrstuvwxyzABCDEF","usage":{"inputTokens":32,"outputTokens":5,"totalTokens":37}}`),
	}
	b.ReportAllocs()
	for b.Loop() {
		held := HeldStreamRaw{Format: schemas.RawResponseFormatBedrockConverseStreamEvent}
		for _, e := range events {
			held.Hold(string(e))
		}
		for i := 0; i < 4; i++ {
			var extra schemas.BifrostResponseExtraFields
			held.Attach(&extra, i == 3)
		}
	}
}

// BenchmarkRootErrorMessage measures root-level "message" / "detail" extraction from
// parsed error bodies along the provider error handling path.
func BenchmarkRootErrorMessage(b *testing.B) {
	cases := []struct {
		name string
		raw  interface{}
	}{
		{"Message", map[string]interface{}{"message": "rate limit exceeded"}},
		{"Detail", map[string]interface{}{"detail": "Error: 400 - Bad Request - context length exceeded"}},
		{"NestedError", map[string]interface{}{"error": map[string]interface{}{"message": "bad request"}}},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_ = rootErrorMessage(tc.raw)
			}
		})
	}
}

// BenchmarkHandleProviderAPIError measures building the error for an upstream 400, with and without
// the provider's request-ID headers.
func BenchmarkHandleProviderAPIError(b *testing.B) {
	body := []byte(`{"type":"error","error":{"type":"invalid_request_error","message":"messages.2.content.0: Content that preceded this block when it was created is missing from this request"}}`)
	for _, tc := range []struct {
		name    string
		headers map[string]string
	}{
		{"NoRequestID", nil},
		{"AzureFoundry", map[string]string{"request-id": "req_011CVxA7Lw6nWm2y8Pq3dXzR", "apim-request-id": "4f1c2a7e-9d0b-4c61-8f3e-2b7a5d9e1c04"}},
	} {
		b.Run(tc.name, func(b *testing.B) {
			resp := fasthttp.AcquireResponse()
			defer fasthttp.ReleaseResponse(resp)
			resp.SetStatusCode(fasthttp.StatusBadRequest)
			resp.Header.SetContentType("application/json")
			for k, v := range tc.headers {
				resp.Header.Set(k, v)
			}
			resp.SetBody(body)
			b.ReportAllocs()
			for b.Loop() {
				var target map[string]any
				_ = HandleProviderAPIError(resp, &target)
			}
		})
	}
}

// forwardedTestContext returns a context whose selection forwards x-team-id (two values),
// x-shared and connection-free names, with ctxExtra as the context extra headers.
func forwardedTestContext(t testing.TB, ctxExtra map[string][]string) *schemas.BifrostContext {
	t.Helper()
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	c := schemas.NewForwardCandidates(4)
	c.Add("x-team-id", "t1")
	c.Add("x-team-id", "t2")
	c.Add("x-shared", "from-client")
	c.Add("x-static", "from-client")
	c.Add("x-skipped", "from-client")
	ctx.SetForwardCandidates(c)
	m, err := schemas.NewForwardHeaderMatcher([]string{"x-team-id", "x-shared", "x-static", "x-skipped"}, schemas.OpenAI)
	if err != nil {
		t.Fatal(err)
	}
	ctx = ctx.ForDelivery()
	ctx.SelectForwardedHeaders(m)
	if ctxExtra != nil {
		ctx.SetValue(schemas.BifrostContextKeyExtraHeaders, ctxExtra)
	}
	return ctx
}

// forwardRefusedEgressNames are the names no egress path may take from a client, whatever a
// provider's list says: gateway credentials in every form the gateway reads one (headers, the
// WebSocket subprotocol, gateway tokens), WebSocket protocol headers, origin and transport framing.
var forwardRefusedEgressNames = []string{
	"authorization", "proxy-authorization", "api-key", "x-api-key", "x-goog-api-key", "xi-api-key",
	"ocp-apim-subscription-key", "cookie", "x-bf-vk", "x-bf-direct-key", "x-bf-api-key", "x-bifrost-temp-token",
	"x-bifrost-setup-token", "sec-websocket-protocol", "sec-websocket-key", "sec-websocket-version",
	"sec-websocket-extensions", "origin", "host", "connection", "keep-alive", "transfer-encoding", "upgrade",
}

// forwardEgressPaths applies the context's forward selection the way each provider-request egress
// does and returns the values the upstream request carries for a name. A pooled request is
// released when the test ends.
var forwardEgressPaths = map[string]func(t *testing.T, ctx *schemas.BifrostContext) func(name string) []string{
	"SetExtraHeaders": func(t *testing.T, ctx *schemas.BifrostContext) func(string) []string {
		req := fasthttp.AcquireRequest()
		t.Cleanup(func() { fasthttp.ReleaseRequest(req) })
		SetExtraHeaders(ctx, req, nil, nil)
		return func(name string) []string {
			var out []string
			for _, v := range req.Header.PeekAll(name) {
				out = append(out, string(v))
			}
			return out
		}
	},
	"SetExtraHeadersHTTP": func(_ *testing.T, ctx *schemas.BifrostContext) func(string) []string {
		req, _ := http.NewRequest(http.MethodPost, "http://upstream.invalid", nil)
		SetExtraHeadersHTTP(ctx, req, nil, nil)
		return func(name string) []string { return req.Header.Values(name) }
	},
	// SetForwardedHeaders serves the realtime setup requests: the WebRTC SDP exchanges, Live session
	// create and realtime client secrets.
	"SetForwardedHeaders": func(t *testing.T, ctx *schemas.BifrostContext) func(string) []string {
		req := fasthttp.AcquireRequest()
		t.Cleanup(func() { fasthttp.ReleaseRequest(req) })
		SetForwardedHeaders(ctx, req)
		return func(name string) []string {
			var out []string
			for _, v := range req.Header.PeekAll(name) {
				out = append(out, string(v))
			}
			return out
		}
	},
}

// TestEveryEgressDropsRefusedAndCredentialHeaders runs every refused and credential-bearing name
// through every provider-request egress with a list whose prefixes cover every name (a* to z*),
// and fails when one reaches the upstream request. An ordinary sec- header still forwards.
func TestEveryEgressDropsRefusedAndCredentialHeaders(t *testing.T) {
	patterns := make([]string, 0, 26)
	for c := 'a'; c <= 'z'; c++ {
		patterns = append(patterns, string(c)+"*")
	}
	matcher, err := schemas.NewForwardHeaderMatcher(patterns, schemas.OpenAI)
	if err != nil {
		t.Fatal(err)
	}
	for path, apply := range forwardEgressPaths {
		t.Run(path, func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			c := schemas.NewForwardCandidates(len(forwardRefusedEgressNames) + 1)
			for _, name := range forwardRefusedEgressNames {
				c.Add(name, "client-secret")
			}
			c.Add("sec-ch-ua", "browser")
			ctx.SetForwardCandidates(c)
			ctx = ctx.ForDelivery()
			ctx.SelectForwardedHeaders(matcher)
			values := apply(t, ctx)
			for _, name := range forwardRefusedEgressNames {
				for _, v := range values(name) {
					if v == "client-secret" {
						t.Errorf("%s forwarded the client's %s", path, name)
					}
				}
			}
			if got := values("sec-ch-ua"); len(got) != 1 || got[0] != "browser" {
				t.Errorf("%s: sec-ch-ua = %v, an ordinary listed header still forwards", path, got)
			}
		})
	}
}

// TestSetExtraHeadersForwardedPrecedence pins static < provider-forwarded < context extra headers
// on both setters, the skip list, and that a name the context extra headers hold is applied once.
// TestSetExtraHeadersNeverForwardProtocolOwnedHeaders pins that a forward_headers wildcard
// covering content negotiation and framing names never lets a client value replace what the
// provider set before calling either setter with no skip list.
func TestSetExtraHeadersNeverForwardProtocolOwnedHeaders(t *testing.T) {
	owned := []string{"content-type", "content-encoding", "accept-encoding", "accept", "te", "upgrade", "trailer", "expect", "range"}
	newCtx := func(t *testing.T) *schemas.BifrostContext {
		t.Helper()
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		c := schemas.NewForwardCandidates(len(owned) + 1)
		for _, name := range owned {
			c.Add(name, "client-"+name)
		}
		c.Add("x-team-id", "t1")
		ctx.SetForwardCandidates(c)
		m, err := schemas.NewForwardHeaderMatcher([]string{"content-*", "accept*", "t*", "u*", "e*", "r*", "x-*"}, schemas.OpenAI)
		if err != nil {
			t.Fatal(err)
		}
		ctx = ctx.ForDelivery()
		ctx.SelectForwardedHeaders(m)
		return ctx
	}
	t.Run("fasthttp", func(t *testing.T) {
		req := fasthttp.AcquireRequest()
		defer fasthttp.ReleaseRequest(req)
		req.Header.SetContentType("application/json")
		req.Header.Set("Accept", "text/event-stream")
		SetExtraHeaders(newCtx(t), req, nil, nil)
		if got := string(req.Header.ContentType()); got != "application/json" {
			t.Fatalf("content-type = %q", got)
		}
		if got := string(req.Header.Peek("Accept")); got != "text/event-stream" {
			t.Fatalf("accept = %q", got)
		}
		for _, name := range owned {
			if strings.HasPrefix(string(req.Header.Peek(name)), "client-") {
				t.Fatalf("%s took the client value", name)
			}
		}
		if got := string(req.Header.Peek("x-team-id")); got != "t1" {
			t.Fatalf("an ordinary listed header is still forwarded, got %q", got)
		}
	})
	t.Run("net_http", func(t *testing.T) {
		req, _ := http.NewRequest(http.MethodPost, "http://upstream.invalid", nil)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "text/event-stream")
		SetExtraHeadersHTTP(newCtx(t), req, nil, nil)
		if got := strings.Join(req.Header.Values("Content-Type"), ","); got != "application/json" {
			t.Fatalf("content-type = %q", got)
		}
		if got := strings.Join(req.Header.Values("Accept"), ","); got != "text/event-stream" {
			t.Fatalf("accept = %q", got)
		}
		for _, name := range owned {
			for _, v := range req.Header.Values(name) {
				if strings.HasPrefix(v, "client-") {
					t.Fatalf("%s took the client value", name)
				}
			}
		}
		if got := req.Header.Get("X-Team-Id"); got != "t1" {
			t.Fatalf("an ordinary listed header is still forwarded, got %q", got)
		}
	})
}

func TestSetExtraHeadersForwardedPrecedence(t *testing.T) {
	static := schemas.NewSecretVarMap(map[string]string{"x-static": "static", "x-only-static": "s"})
	ctxExtra := map[string][]string{"X-Shared": {"from-ctx"}}

	t.Run("fasthttp", func(t *testing.T) {
		req := fasthttp.AcquireRequest()
		defer fasthttp.ReleaseRequest(req)
		SetExtraHeaders(forwardedTestContext(t, ctxExtra), req, static, []string{"X-Skipped"})
		var team []string
		req.Header.VisitAll(func(k, v []byte) {
			if strings.EqualFold(string(k), "x-team-id") {
				team = append(team, string(v))
			}
		})
		if strings.Join(team, ",") != "t1,t2" {
			t.Fatalf("x-team-id = %v", team)
		}
		if got := string(req.Header.Peek("x-static")); got != "from-client" {
			t.Fatalf("forwarded must win over static, got %q", got)
		}
		if got := string(req.Header.Peek("x-only-static")); got != "s" {
			t.Fatalf("static header lost, got %q", got)
		}
		var shared []string
		req.Header.VisitAll(func(k, v []byte) {
			if strings.EqualFold(string(k), "x-shared") {
				shared = append(shared, string(v))
			}
		})
		if strings.Join(shared, ",") != "from-ctx" {
			t.Fatalf("context extra headers win and the name is applied once, got %v", shared)
		}
		if len(req.Header.Peek("x-skipped")) != 0 {
			t.Fatal("the provider skip list applies to forwarded headers")
		}
	})

	t.Run("net_http", func(t *testing.T) {
		req, _ := http.NewRequest(http.MethodPost, "http://upstream.invalid", nil)
		SetExtraHeadersHTTP(forwardedTestContext(t, ctxExtra), req, static, []string{"X-Skipped"})
		if got := req.Header.Values("X-Team-Id"); strings.Join(got, ",") != "t1,t2" {
			t.Fatalf("x-team-id = %v", got)
		}
		if got := req.Header.Get("X-Static"); got != "from-client" {
			t.Fatalf("forwarded must win over static, got %q", got)
		}
		if got := req.Header.Values("X-Shared"); strings.Join(got, ",") != "from-ctx" {
			t.Fatalf("context extra headers win and the name is applied once, got %v", got)
		}
		if req.Header.Get("X-Skipped") != "" {
			t.Fatal("the provider skip list applies to forwarded headers")
		}
	})

	t.Run("no_selection_changes_nothing", func(t *testing.T) {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		req := fasthttp.AcquireRequest()
		defer fasthttp.ReleaseRequest(req)
		SetExtraHeaders(ctx, req, static, nil)
		if len(req.Header.Peek("x-team-id")) != 0 || string(req.Header.Peek("x-static")) != "static" {
			t.Fatal("with no selection only the static headers apply")
		}
	})
}

// TestForwardRefusedSetHoldsEveryHopByHopHeader pins that the provider-level refused set covers
// every hop-by-hop name, so the shared setters that skip a selected name by the refused check
// alone never write a hop-by-hop header.
func TestForwardRefusedSetHoldsEveryHopByHopHeader(t *testing.T) {
	for name := range hopByHopHeaders {
		if !schemas.IsForwardRefusedHeader(name) {
			t.Errorf("%s is hop-by-hop but not in the provider-level refused set", name)
		}
	}
}

// BenchmarkSetExtraHeadersForwarded measures both setters with forwarding off and on.
func BenchmarkSetExtraHeadersForwarded(b *testing.B) {
	static := schemas.NewSecretVarMap(map[string]string{"x-static": "static"})
	off := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	on := forwardedTestContext(b, nil)
	for _, tc := range []struct {
		name string
		ctx  *schemas.BifrostContext
	}{{"off", off}, {"on", on}} {
		b.Run("fasthttp_"+tc.name, func(b *testing.B) {
			req := fasthttp.AcquireRequest()
			defer fasthttp.ReleaseRequest(req)
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				req.Header.Reset()
				SetExtraHeaders(tc.ctx, req, static, nil)
			}
		})
		b.Run("net_http_"+tc.name, func(b *testing.B) {
			req, _ := http.NewRequest(http.MethodPost, "http://upstream.invalid", nil)
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				req.Header = make(http.Header, 4)
				SetExtraHeadersHTTP(tc.ctx, req, static, nil)
			}
		})
	}
}

// TestPassthroughAndExtraHeaderSetsIgnoreUnselectedForwardCandidates pins that captured client
// headers no forward_headers list selected change nothing on the wire: the Anthropic OAuth
// passthrough set and the context extra-header set come out exactly as they do with no
// candidates at all, on both the buffered and the streaming passthrough paths.
func TestPassthroughAndExtraHeaderSetsIgnoreUnselectedForwardCandidates(t *testing.T) {
	build := func(withCandidates, streaming bool) string {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		ctx.SetValue(schemas.BifrostContextKeyPassthroughHeaders, map[string][]string{
			"authorization":   {"Bearer oauth-token"},
			"anthropic-beta":  {"oauth-2025-04-20"},
			"x-app":           {"cli"},
			"accept-encoding": {"gzip, br"},
			"x-bf-vk":         {"sk-bf-vk"},
		})
		ctx.SetValue(schemas.BifrostContextKeyExtraHeaders, map[string][]string{"x-trace": {"t-1"}})
		if withCandidates {
			candidates := schemas.NewForwardCandidates(2)
			candidates.Add("x-team-id", "t1")
			candidates.Add("x-app", "other")
			ctx.SetForwardCandidates(candidates)
			matcher, err := schemas.NewForwardHeaderMatcher([]string{"x-not-sent"}, schemas.Anthropic)
			if err != nil {
				t.Fatal(err)
			}
			ctx = ctx.ForDelivery()
			ctx.SelectForwardedHeaders(matcher)
		}
		req := fasthttp.AcquireRequest()
		defer fasthttp.ReleaseRequest(req)
		SetExtraHeaders(ctx, req, nil, nil)
		if streaming {
			SetPassthroughHeadersForStreaming(ctx, req, schemas.Anthropic, nil)
		} else {
			SetPassthroughHeaders(ctx, req, schemas.Anthropic, nil)
		}
		var lines []string
		for k, v := range req.Header.All() {
			lines = append(lines, strings.ToLower(string(k))+": "+string(v))
		}
		slices.Sort(lines)
		return strings.Join(lines, "\n")
	}
	for _, streaming := range []bool{false, true} {
		without, with := build(false, streaming), build(true, streaming)
		if without != with {
			t.Fatalf("streaming=%v: headers changed by unselected candidates\nwithout:\n%s\nwith:\n%s", streaming, without, with)
		}
		if strings.Contains(with, "x-team-id") || strings.Contains(with, "x-bf-vk") {
			t.Fatalf("streaming=%v: unexpected header on the wire:\n%s", streaming, with)
		}
	}
}

// TestSetForwardedHeadersOnSetupRequest pins the hand-built setup request path: the selection is
// applied after static headers, content negotiation headers are never set from it, and a name the
// context extra headers hold is left to them.
func TestSetForwardedHeadersOnSetupRequest(t *testing.T) {
	ctx := forwardedTestContext(t, map[string][]string{"x-shared": {"from-ctx"}})
	req := fasthttp.AcquireRequest()
	defer fasthttp.ReleaseRequest(req)
	req.Header.SetContentType("multipart/form-data; boundary=b")
	req.Header.Set("x-static", "from-provider")
	SetForwardedHeaders(ctx, req)
	var teams []string
	for _, v := range req.Header.PeekAll("x-team-id") {
		teams = append(teams, string(v))
	}
	if strings.Join(teams, ",") != "t1,t2" {
		t.Fatalf("x-team-id = %v", teams)
	}
	if got := req.Header.PeekAll("x-shared"); len(got) != 1 || string(got[0]) != "from-ctx" {
		t.Fatalf("a name the context extra headers also hold carries their value, once, got %q", got)
	}
	if got := req.Header.PeekAll("x-static"); len(got) != 1 || string(got[0]) != "from-client" {
		t.Fatalf("the forwarded value replaces the provider's static one, once, got %q", got)
	}
	if got := string(req.Header.ContentType()); got != "multipart/form-data; boundary=b" {
		t.Fatalf("content type changed to %q", got)
	}

	// Membership decides: a name the context extra headers hold with no values suppresses the
	// forwarded value, and the provider's static value stays.
	suppressed := fasthttp.AcquireRequest()
	defer fasthttp.ReleaseRequest(suppressed)
	suppressed.Header.Set("x-static", "from-provider")
	SetForwardedHeaders(forwardedTestContext(t, map[string][]string{"X-Static": {}}), suppressed)
	if got := suppressed.Header.PeekAll("x-static"); len(got) != 1 || string(got[0]) != "from-provider" {
		t.Fatalf("an empty context extra header must suppress the forwarded value, got %q", got)
	}

	plain := fasthttp.AcquireRequest()
	defer fasthttp.ReleaseRequest(plain)
	SetForwardedHeaders(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), plain)
	if plain.Header.Peek("x-team-id") != nil {
		t.Fatal("no selection: nothing applied")
	}
}

// BenchmarkSetForwardedHeaders measures the setup request setter with no selection and with one.
func BenchmarkSetForwardedHeaders(b *testing.B) {
	req := fasthttp.AcquireRequest()
	defer fasthttp.ReleaseRequest(req)
	off := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	on := forwardedTestContext(b, nil)
	b.Run("off", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			SetForwardedHeaders(off, req)
		}
	})
	b.Run("on", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			req.Header.Reset()
			SetForwardedHeaders(on, req)
		}
	})
}
