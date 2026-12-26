package bedrock

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func headerMetadataCtx(headers map[string]string) *schemas.BifrostContext {
	ctx := testBedrockCtx()
	ctx.SetValue(schemas.BifrostContextKeyRequestHeaders, headers)
	return ctx
}

func TestApplyHeaderRequestMetadata(t *testing.T) {
	tests := []struct {
		name     string
		headers  map[string]string
		existing map[string]string
		want     map[string]string
	}{
		{
			name: "copies prefixed headers only",
			headers: map[string]string{
				"x-bf-bedrock-metadata-tenant_slug": "acme",
				"x-bf-bedrock-metadata-trace-id":    "abc123",
				"x-bf-lh-user-id":                   "user-1",
			},
			want: map[string]string{"tenant_slug": "acme", "trace-id": "abc123"},
		},
		{
			name:     "extra_params value wins",
			headers:  map[string]string{"x-bf-bedrock-metadata-tenant_slug": "header"},
			existing: map[string]string{"tenant_slug": "body"},
			want:     map[string]string{"tenant_slug": "body"},
		},
		{
			name: "skips values bedrock would reject",
			headers: map[string]string{
				"x-bf-bedrock-metadata-user": "auth0|123",
				"x-bf-bedrock-metadata-ok":   "fine",
			},
			want: map[string]string{"ok": "fine"},
		},
		{
			name: "no headers leaves metadata unset",
			want: nil,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := &BedrockConverseRequest{RequestMetadata: tt.existing}
			applyHeaderRequestMetadata(headerMetadataCtx(tt.headers), req)
			assert.Equal(t, tt.want, req.RequestMetadata)
		})
	}
}

// Passthrough ingress keeps requestMetadata as json.RawMessage; it is merged only when headers are present.
func TestApplyHeaderRequestMetadataRawBody(t *testing.T) {
	header := map[string]string{"x-bf-bedrock-metadata-trace_id": "abc"}
	tests := []struct {
		name        string
		raw         string
		headers     map[string]string
		want        map[string]string
		wantInExtra bool
	}{
		{"object merges with headers", `{"tenant_slug":"body"}`, header, map[string]string{"tenant_slug": "body", "trace_id": "abc"}, false},
		{"null keeps header entries", `null`, header, map[string]string{"trace_id": "abc"}, false},
		{"no headers leaves raw for passthrough", `{"tenant_slug":"body"}`, nil, nil, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := &BedrockConverseRequest{ExtraParams: map[string]interface{}{"requestMetadata": json.RawMessage(tt.raw)}}
			applyHeaderRequestMetadata(headerMetadataCtx(tt.headers), req)
			assert.Equal(t, tt.want, req.RequestMetadata)
			assert.Equal(t, tt.wantInExtra, req.ExtraParams["requestMetadata"] != nil)
		})
	}
}

func TestApplyHeaderRequestMetadataCapsEntries(t *testing.T) {
	headers := make(map[string]string)
	for i := range 20 {
		headers[fmt.Sprintf("x-bf-bedrock-metadata-k%02d", i)] = "v"
	}
	req := &BedrockConverseRequest{}
	applyHeaderRequestMetadata(headerMetadataCtx(headers), req)
	want := make(map[string]string, maxRequestMetadataEntries)
	for i := range maxRequestMetadataEntries {
		want[fmt.Sprintf("k%02d", i)] = "v"
	}
	assert.Equal(t, want, req.RequestMetadata)
}

func TestApplyHeaderRequestMetadataLeavesBodyMapAlone(t *testing.T) {
	body := map[string]string{"tenant_slug": "body"}
	for _, trace := range []string{"first", "second"} {
		req := &BedrockConverseRequest{RequestMetadata: body}
		applyHeaderRequestMetadata(headerMetadataCtx(map[string]string{"x-bf-bedrock-metadata-trace_id": trace}), req)
		assert.Equal(t, map[string]string{"tenant_slug": "body", "trace_id": trace}, req.RequestMetadata)
	}
	assert.Equal(t, map[string]string{"tenant_slug": "body"}, body)
}

// TestConverseRequestsCarryHeaderMetadata pins the wiring in each Converse request
// builder, and that CountTokens, whose Converse input has no requestMetadata, stays clean.
func TestConverseRequestsCarryHeaderMetadata(t *testing.T) {
	var mu sync.Mutex
	var sent []byte
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		sent = body
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"message":"captured"}`))
	}))
	defer ts.Close()

	provider := newTestProviderWithServer(t, ts)
	key := testBedrockKey()
	drain := func(stream chan *schemas.BifrostStreamChunk, err *schemas.BifrostError) {
		if err == nil {
			for range stream {
			}
		}
	}
	calls := []struct {
		name string
		call func(ctx *schemas.BifrostContext)
		path func(wire map[string]any) map[string]any
	}{
		{"ChatCompletion", func(ctx *schemas.BifrostContext) { _, _ = provider.ChatCompletion(ctx, key, testChatRequest()) }, nil},
		{"ChatCompletionStream", func(ctx *schemas.BifrostContext) {
			drain(provider.ChatCompletionStream(ctx, noopPostHookRunner, nil, key, testChatRequest()))
		}, nil},
		{"Responses", func(ctx *schemas.BifrostContext) { _, _ = provider.Responses(ctx, key, testResponsesRequest()) }, nil},
		{"ResponsesStream", func(ctx *schemas.BifrostContext) {
			drain(provider.ResponsesStream(ctx, noopPostHookRunner, nil, key, testResponsesRequest()))
		}, nil},
		{"CountTokens", func(ctx *schemas.BifrostContext) { _, _ = provider.CountTokens(ctx, key, testResponsesRequest()) },
			func(wire map[string]any) map[string]any {
				return wire["input"].(map[string]any)["converse"].(map[string]any)
			}},
	}
	for _, tc := range calls {
		t.Run(tc.name, func(t *testing.T) {
			mu.Lock()
			sent = nil
			mu.Unlock()
			tc.call(headerMetadataCtx(map[string]string{"x-bf-bedrock-metadata-tenant_slug": "acme"}))

			mu.Lock()
			defer mu.Unlock()
			var wire map[string]any
			require.NoError(t, json.Unmarshal(sent, &wire), "body sent: %s", sent)
			if tc.path != nil {
				assert.NotContains(t, tc.path(wire), "requestMetadata")
				return
			}
			assert.Equal(t, map[string]any{"tenant_slug": "acme"}, wire["requestMetadata"])
		})
	}
}

// An SDK nil requestMetadata must not erase header entries through the passthrough merge.
func TestNilRequestMetadataKeepsHeaderEntriesOnWire(t *testing.T) {
	var sent []byte
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sent, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"message":"captured"}`))
	}))
	defer ts.Close()

	req := testChatRequest()
	req.Params = &schemas.ChatParameters{ExtraParams: map[string]interface{}{"requestMetadata": nil}}
	ctx := headerMetadataCtx(map[string]string{"x-bf-bedrock-metadata-tenant_slug": "acme"})
	ctx.SetValue(schemas.BifrostContextKeyPassthroughExtraParams, true)
	_, _ = newTestProviderWithServer(t, ts).ChatCompletion(ctx, testBedrockKey(), req)

	var wire map[string]any
	require.NoError(t, json.Unmarshal(sent, &wire), "body sent: %s", sent)
	assert.Equal(t, map[string]any{"tenant_slug": "acme"}, wire["requestMetadata"])
}

// Retries and fallbacks rebuild from the same Bifrost request, so conversion must leave its
// ExtraParams as they were, and copy them only when it has a key to remove.
func TestConverseConversionLeavesExtraParamsAlone(t *testing.T) {
	values := map[string]interface{}{
		"cache_control":                     &schemas.CacheControl{Type: schemas.CacheControlTypeEphemeral},
		"safeguards":                        json.RawMessage(`[]`),
		"stop":                              []string{"END"},
		"guardrailConfig":                   map[string]interface{}{"guardrailIdentifier": "g", "guardrailVersion": "1"},
		"additionalModelRequestFieldPaths":  map[string]interface{}{"top_k": 5},
		"additionalModelResponseFieldPaths": []string{"/stop_sequence"},
		"performanceConfig":                 map[string]interface{}{"latency": "optimized"},
		"promptVariables":                   map[string]interface{}{"v": map[string]interface{}{"text": "x"}},
		"requestMetadata":                   json.RawMessage(`{"tenant_slug":"body"}`),
	}
	ctx := headerMetadataCtx(map[string]string{"x-bf-bedrock-metadata-trace_id": "abc"})
	for _, key := range converseConsumedParams {
		t.Run(key, func(t *testing.T) {
			require.Contains(t, values, key)
			extra := map[string]interface{}{key: values[key], "other": true}
			want := maps.Clone(extra)

			chat := testChatRequest()
			chat.Params = &schemas.ChatParameters{ExtraParams: extra}
			bedrockReq, err := ToBedrockChatCompletionRequest(ctx, chat)
			_, err = withHeaderRequestMetadata(ctx, bedrockReq, err)
			require.NoError(t, err)
			assert.Equal(t, want, extra, "chat")

			responses := testResponsesRequest()
			responses.Params = &schemas.ResponsesParameters{ExtraParams: extra}
			bedrockReq, err = ToBedrockResponsesRequest(ctx, responses)
			_, err = withHeaderRequestMetadata(ctx, bedrockReq, err)
			require.NoError(t, err)
			assert.Equal(t, want, extra, "responses")
		})
	}
	unconsumed := map[string]interface{}{"other": true}
	assert.Zero(t, testing.AllocsPerRun(100, func() { withoutConverseOnlyParams(unconsumed) }))
}

func BenchmarkConverseRequestHeaderMetadata(b *testing.B) {
	headers := map[string]string{
		"content-type":        "application/json",
		"accept":              "application/json",
		"authorization":       "Bearer sk-test",
		"user-agent":          "benchmark",
		"x-bf-lh-tenant-slug": "acme",
		"x-bf-lh-workload":    "chat",
		"x-bf-lh-trace-id":    "abc123",
		"x-request-id":        "req-1",
	}
	tagged := maps.Clone(headers)
	tagged["x-bf-bedrock-metadata-tenant_slug"] = "acme"
	tagged["x-bf-bedrock-metadata-workload"] = "chat"
	tagged["x-bf-bedrock-metadata-trace_id"] = "abc123"

	for _, bc := range []struct {
		name    string
		headers map[string]string
		apply   bool
	}{
		{"builder only (before)", headers, false},
		{"no metadata headers", headers, true},
		{"three metadata headers", tagged, true},
	} {
		b.Run(bc.name, func(b *testing.B) {
			ctx := headerMetadataCtx(bc.headers)
			req := testChatRequest()
			b.ReportAllocs()
			for b.Loop() {
				bedrockReq, err := ToBedrockChatCompletionRequest(ctx, req)
				if bc.apply {
					_, err = withHeaderRequestMetadata(ctx, bedrockReq, err)
				}
				if err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
