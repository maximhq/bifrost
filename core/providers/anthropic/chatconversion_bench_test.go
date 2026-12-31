package anthropic

// Benchmarks for the Anthropic Messages translation layer.
//
// This is the most expensive provider translation in the gateway: Anthropic's
// wire format differs structurally from the neutral schema (content blocks
// instead of a content string, tool results as user turns, thinking blocks,
// server tools), so the conversion is real work rather than a field copy. It
// runs once per request on the way out and once per response - or once per
// EVENT on a stream, where the state machine below is the hot loop.
//
// The cross-API benchmark is the shape most Bifrost deployments actually serve:
// an OpenAI-format request from the caller, translated to Anthropic on the way
// to the provider.
//
// Run:
//
//	go test ./core/providers/anthropic/ -bench Anthropic -benchmem

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/providers/openai"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/valyala/fasthttp"
)

const benchAnthropicModel = "claude-sonnet-4-5-20250929"

// An OpenAI-shaped request as a caller sends it, with a replayed tool result
// and two tool definitions.
const benchOpenAICompatRequestJSON = `{
	"model": "anthropic/claude-sonnet-4-5-20250929",
	"messages": [
		{"role": "system", "content": "You are a concise assistant. Answer in one sentence."},
		{"role": "user", "content": "What's the weather in San Francisco and Bengaluru?"},
		{
			"role": "assistant",
			"content": "",
			"tool_calls": [
				{
					"id": "call_9xKmNpQrStUvWxYz01",
					"type": "function",
					"function": {"name": "get_weather", "arguments": "{\"location\":\"San Francisco, CA\",\"unit\":\"celsius\"}"}
				}
			]
		},
		{"role": "tool", "tool_call_id": "call_9xKmNpQrStUvWxYz01", "content": "{\"temp_c\":14.4,\"condition\":\"foggy\"}"},
		{
			"role": "user",
			"content": [
				{"type": "text", "text": "And how does that compare to yesterday?"}
			]
		}
	],
	"temperature": 0.2,
	"max_completion_tokens": 1024,
	"tools": [
		{
			"type": "function",
			"function": {
				"name": "get_weather",
				"description": "Get the current weather for a location",
				"parameters": {
					"type": "object",
					"properties": {
						"location": {"type": "string", "description": "City and state, e.g. San Francisco, CA"},
						"unit": {"type": "string", "enum": ["celsius", "fahrenheit"]},
						"days": {"type": "integer", "minimum": 1, "maximum": 14}
					},
					"required": ["location"],
					"additionalProperties": false
				}
			}
		},
		{
			"type": "function",
			"function": {
				"name": "search_docs",
				"description": "Search the internal documentation index",
				"parameters": {
					"type": "object",
					"properties": {
						"query": {"type": "string"},
						"top_k": {"type": "integer", "minimum": 1, "maximum": 50}
					},
					"required": ["query"]
				}
			}
		}
	]
}`

// A Messages response carrying thinking, text and a tool_use block - the three
// block kinds the response converter has to demultiplex into the neutral shape.
const benchAnthropicResponseJSON = `{
	"id": "msg_01XyZaBcDeFgHiJkLmNoPqRs",
	"type": "message",
	"role": "assistant",
	"model": "claude-sonnet-4-5-20250929",
	"stop_reason": "tool_use",
	"stop_sequence": null,
	"content": [
		{
			"type": "thinking",
			"thinking": "The user asked about two cities. I should call the weather tool once per city and compare with yesterday's reading.",
			"signature": "EqoBCkgIARABGAIiQL2ZbW5vcHFy"
		},
		{
			"type": "text",
			"text": "Let me check the current conditions for both cities before comparing them with yesterday."
		},
		{
			"type": "tool_use",
			"id": "toolu_01AbCdEfGhIjKlMnOpQrStUv",
			"name": "get_weather",
			"input": {"location": "Bengaluru, KA", "unit": "celsius", "days": 2}
		}
	],
	"usage": {
		"input_tokens": 1284,
		"output_tokens": 96,
		"cache_creation_input_tokens": 0,
		"cache_read_input_tokens": 1024
	}
}`

func benchBifrostChatRequest(b *testing.B, ctx *schemas.BifrostContext) *schemas.BifrostChatRequest {
	b.Helper()
	var openAIReq openai.OpenAIChatRequest
	if err := schemas.Unmarshal([]byte(benchOpenAICompatRequestJSON), &openAIReq); err != nil {
		b.Fatalf("unmarshal OpenAI-compatible request: %v", err)
	}
	return openAIReq.ToBifrostChatRequest(ctx)
}

// BenchmarkToAnthropicChatRequest measures the neutral-to-Anthropic request
// conversion: message re-grouping, tool schema lowering, parameter gating.
func BenchmarkToAnthropicChatRequest(b *testing.B) {
	ctx := schemas.NewBifrostContext(nil, schemas.NoDeadline)
	bifrostReq := benchBifrostChatRequest(b, ctx)
	b.ReportAllocs()
	for b.Loop() {
		out, err := ToAnthropicChatRequest(ctx, bifrostReq)
		if err != nil {
			b.Fatalf("convert to Anthropic request: %v", err)
		}
		if out == nil {
			b.Fatal("nil Anthropic request")
		}
	}
}

// BenchmarkToAnthropicChatRequestReasoning measures the request conversion
// on the thinking branch: a reasoning request for an adaptive-capable model,
// with and without a resolved key alias, and with the alias pinning the
// budget_tokens shape (force_fixed_budget_thinking).
func BenchmarkToAnthropicChatRequestReasoning(b *testing.B) {
	newCtx := func(cfg *schemas.AliasConfig) *schemas.BifrostContext {
		ctx := schemas.NewBifrostContext(nil, schemas.NoDeadline)
		if cfg != nil {
			ctx.SetValue(schemas.BifrostContextKeyResolvedAlias, &schemas.ResolvedAlias{Key: "best-claude", Config: cfg})
		}
		return ctx
	}
	cases := []struct {
		name string
		ctx  *schemas.BifrostContext
	}{
		{"no_alias", newCtx(nil)},
		{"alias_override_unset", newCtx(&schemas.AliasConfig{ModelID: "claude-sonnet-4-6", ModelName: schemas.Ptr("claude-sonnet-4-6")})},
		{"alias_override_true", newCtx(&schemas.AliasConfig{ModelID: "claude-sonnet-4-6", ModelName: schemas.Ptr("claude-sonnet-4-6"), ForceFixedBudgetThinking: schemas.Ptr(true)})},
	}
	for _, c := range cases {
		b.Run(c.name, func(b *testing.B) {
			bifrostReq := benchBifrostChatRequest(b, c.ctx)
			bifrostReq.Model = "claude-sonnet-4-6"
			bifrostReq.Params.MaxCompletionTokens = schemas.Ptr(4096)
			bifrostReq.Params.Reasoning = &schemas.ChatReasoning{Effort: schemas.Ptr("high")}
			b.ReportAllocs()
			for b.Loop() {
				out, err := ToAnthropicChatRequest(c.ctx, bifrostReq)
				if err != nil {
					b.Fatalf("convert to Anthropic request: %v", err)
				}
				if out == nil || out.Thinking == nil {
					b.Fatal("expected a thinking config on the Anthropic request")
				}
			}
		})
	}
}

// BenchmarkAnthropicRequestCrossAPI measures the whole outbound path a
// caller-facing OpenAI request pays for when Anthropic serves it: parse,
// lower to neutral, raise to Messages, serialize.
func BenchmarkAnthropicRequestCrossAPI(b *testing.B) {
	data := []byte(benchOpenAICompatRequestJSON)
	ctx := schemas.NewBifrostContext(nil, schemas.NoDeadline)
	b.ReportAllocs()
	for b.Loop() {
		var openAIReq openai.OpenAIChatRequest
		if err := schemas.Unmarshal(data, &openAIReq); err != nil {
			b.Fatalf("unmarshal OpenAI-compatible request: %v", err)
		}
		anthropicReq, err := ToAnthropicChatRequest(ctx, openAIReq.ToBifrostChatRequest(ctx))
		if err != nil {
			b.Fatalf("convert to Anthropic request: %v", err)
		}
		payload, err := schemas.Marshal(anthropicReq)
		if err != nil {
			b.Fatalf("marshal Anthropic request: %v", err)
		}
		if len(payload) == 0 {
			b.Fatal("empty payload")
		}
	}
}

// BenchmarkAnthropicResponseUnmarshal measures parsing the Messages response.
func BenchmarkAnthropicResponseUnmarshal(b *testing.B) {
	data := []byte(benchAnthropicResponseJSON)
	b.ReportAllocs()
	for b.Loop() {
		var resp AnthropicMessageResponse
		if err := schemas.Unmarshal(data, &resp); err != nil {
			b.Fatalf("unmarshal Anthropic response: %v", err)
		}
	}
}

// BenchmarkAnthropicResponseToBifrost measures demultiplexing the content
// blocks (thinking, text, tool_use) into the neutral response.
func BenchmarkAnthropicResponseToBifrost(b *testing.B) {
	var resp AnthropicMessageResponse
	if err := schemas.Unmarshal([]byte(benchAnthropicResponseJSON), &resp); err != nil {
		b.Fatalf("unmarshal Anthropic response: %v", err)
	}
	ctx := schemas.NewBifrostContext(nil, schemas.NoDeadline)
	b.ReportAllocs()
	for b.Loop() {
		if out := resp.ToBifrostChatResponse(ctx); out == nil {
			b.Fatal("nil Bifrost response")
		}
	}
}

// benchAnthropicStreamEvents is one complete streaming turn: message_start,
// a text block with deltas, a tool_use block whose arguments stream as JSON
// fragments, then the terminal events.
func benchAnthropicStreamEvents() []string {
	events := []string{
		`{"type":"message_start","message":{"id":"msg_01XyZaBcDeFgHiJkLmNoPqRs","type":"message","role":"assistant","model":"claude-sonnet-4-5-20250929","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":1284,"output_tokens":1,"cache_read_input_tokens":1024}}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
	}
	for range 24 {
		events = append(events, `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":" incrementally streamed token"}}`)
	}
	events = append(events,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"toolu_01AbCdEfGhIjKlMnOpQrStUv","name":"get_weather","input":{}}}`,
		`{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"location\":"}}`,
		`{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"\"Bengaluru, KA\"}"}}`,
		`{"type":"content_block_stop","index":1}`,
		`{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":96}}`,
		`{"type":"message_stop"}`,
	)
	return events
}

// BenchmarkAnthropicStreamTurnToBifrost measures converting a full streaming
// turn event by event, including the block-index state the converter carries
// across events. This is the per-token cost of every Anthropic stream.
func BenchmarkAnthropicStreamTurnToBifrost(b *testing.B) {
	raw := benchAnthropicStreamEvents()
	events := make([]AnthropicStreamEvent, len(raw))
	for i, payload := range raw {
		if err := schemas.Unmarshal([]byte(payload), &events[i]); err != nil {
			b.Fatalf("unmarshal stream event %d: %v", i, err)
		}
	}
	ctx := schemas.NewBifrostContext(nil, schemas.NoDeadline)
	b.ReportAllocs()
	for b.Loop() {
		state := NewAnthropicStreamState()
		for i := range events {
			_, bifrostErr, _ := events[i].ToBifrostChatCompletionStream(ctx, "", state)
			if bifrostErr != nil {
				b.Fatalf("convert stream event %d: %v", i, bifrostErr)
			}
		}
	}
}

// BenchmarkAnthropicStreamTurnParseAndConvert adds the per-event JSON parse
// that the provider loop pays before the conversion above.
func BenchmarkAnthropicStreamTurnParseAndConvert(b *testing.B) {
	raw := benchAnthropicStreamEvents()
	payloads := make([][]byte, len(raw))
	for i, payload := range raw {
		payloads[i] = []byte(payload)
	}
	ctx := schemas.NewBifrostContext(nil, schemas.NoDeadline)
	b.ReportAllocs()
	for b.Loop() {
		state := NewAnthropicStreamState()
		for i, payload := range payloads {
			var event AnthropicStreamEvent
			if err := schemas.Unmarshal(payload, &event); err != nil {
				b.Fatalf("unmarshal stream event %d: %v", i, err)
			}
			_, bifrostErr, _ := event.ToBifrostChatCompletionStream(ctx, "", state)
			if bifrostErr != nil {
				b.Fatalf("convert stream event %d: %v", i, bifrostErr)
			}
		}
	}
}

// BenchmarkToAnthropicChatResponse measures the reverse response conversion,
// used when a non-Anthropic provider serves a caller on the Messages surface.
func BenchmarkToAnthropicChatResponse(b *testing.B) {
	var resp AnthropicMessageResponse
	if err := schemas.Unmarshal([]byte(benchAnthropicResponseJSON), &resp); err != nil {
		b.Fatalf("unmarshal Anthropic response: %v", err)
	}
	ctx := schemas.NewBifrostContext(nil, schemas.NoDeadline)
	bifrostResp := resp.ToBifrostChatResponse(ctx)
	if bifrostResp == nil {
		b.Fatal("nil Bifrost response")
	}
	bifrostResp.Model = benchAnthropicModel
	b.ReportAllocs()
	for b.Loop() {
		if out := ToAnthropicChatResponse(bifrostResp); out == nil {
			b.Fatal("nil Anthropic response")
		}
	}
}

func newBenchAnthropicSSEServer(b *testing.B) *httptest.Server {
	b.Helper()
	payload := []byte(anthropicMessageStart + anthropicTextDelta + anthropicMessageStop)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher := w.(http.Flusher)
		_, _ = w.Write(payload)
		flusher.Flush()
	}))
	b.Cleanup(srv.Close)
	return srv
}

func newBenchAnthropicStreamingClient() *fasthttp.Client {
	base := &fasthttp.Client{
		ReadTimeout:         30 * time.Second,
		WriteTimeout:        30 * time.Second,
		MaxConnsPerHost:     64,
		MaxIdleConnDuration: 30 * time.Second,
		MaxConnWaitTimeout:  30 * time.Second,
		MaxConnDuration:     300 * time.Second,
		ConnPoolStrategy:    fasthttp.FIFO,
	}
	base = providerUtils.ConfigureDialer(base, true)
	return providerUtils.BuildStreamingClient(base)
}

// BenchmarkHandleAnthropicChatCompletionStreaming measures sequential chat SSE
// streams over a shared streaming client (including pooled connection reuse).
func BenchmarkHandleAnthropicChatCompletionStreaming(b *testing.B) {
	srv := newBenchAnthropicSSEServer(b)
	client := newBenchAnthropicStreamingClient()
	body := []byte(`{"model":"claude-sonnet-4-5-20250929","max_tokens":64,"messages":[{"role":"user","content":"hi"}],"stream":true}`)
	headers := map[string]string{"Accept": "text/event-stream"}

	b.ReportAllocs()
	for b.Loop() {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		stream, bifrostErr := HandleAnthropicChatCompletionStreaming(
			ctx, client, srv.URL, body, headers, nil, 30, nil,
			false, false, schemas.Anthropic, truncationPassthroughPostHook,
			nil, nil, truncationTestLogger{}, nil,
		)
		if bifrostErr != nil {
			b.Fatalf("stream setup failed: %v", bifrostErr)
		}
		for chunk := range stream {
			if chunk != nil && chunk.BifrostError != nil {
				b.Fatalf("stream chunk error: %v", chunk.BifrostError)
			}
		}
	}
}

// BenchmarkHandleAnthropicResponsesStream measures sequential Responses SSE
// streams over a shared streaming client (including pooled connection reuse).
func BenchmarkHandleAnthropicResponsesStream(b *testing.B) {
	srv := newBenchAnthropicSSEServer(b)
	client := newBenchAnthropicStreamingClient()
	body := []byte(`{"model":"claude-sonnet-4-5-20250929","max_tokens":64,"messages":[{"role":"user","content":"hi"}],"stream":true}`)
	headers := map[string]string{"Accept": "text/event-stream"}

	b.ReportAllocs()
	for b.Loop() {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		stream, bifrostErr := HandleAnthropicResponsesStream(
			ctx, client, srv.URL, body, headers, nil, 30, nil,
			false, false, schemas.Anthropic, truncationPassthroughPostHook,
			nil, nil, truncationTestLogger{}, nil,
		)
		if bifrostErr != nil {
			b.Fatalf("stream setup failed: %v", bifrostErr)
		}
		for chunk := range stream {
			if chunk != nil && chunk.BifrostError != nil {
				b.Fatalf("stream chunk error: %v", chunk.BifrostError)
			}
		}
	}
}

// BenchmarkHandleAnthropicResponsesStreamRawCapture is BenchmarkHandleAnthropicResponsesStream with
// raw responses captured, off the Anthropic routes: the stream's message_delta frame makes no chunk
// and is held for the closing one.
func BenchmarkHandleAnthropicResponsesStreamRawCapture(b *testing.B) {
	srv := newBenchAnthropicSSEServer(b)
	client := newBenchAnthropicStreamingClient()
	body := []byte(`{"model":"claude-sonnet-4-5-20250929","max_tokens":64,"messages":[{"role":"user","content":"hi"}],"stream":true}`)
	headers := map[string]string{"Accept": "text/event-stream"}

	b.ReportAllocs()
	for b.Loop() {
		ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		stream, bifrostErr := HandleAnthropicResponsesStream(
			ctx, client, srv.URL, body, headers, nil, 30, nil,
			false, true, schemas.Anthropic, truncationPassthroughPostHook,
			nil, nil, truncationTestLogger{}, nil,
		)
		if bifrostErr != nil {
			b.Fatalf("stream setup failed: %v", bifrostErr)
		}
		for chunk := range stream {
			if chunk != nil && chunk.BifrostError != nil {
				b.Fatalf("stream chunk error: %v", chunk.BifrostError)
			}
		}
	}
}

// BenchmarkStructuredOutputRequestBody measures building a structured-output request body on the
// synthetic-tool path (Vertex default), the Vertex native opt-in, and Anthropic direct.
func BenchmarkStructuredOutputRequestBody(b *testing.B) {
	rf := makeSOResponseFormat("my_schema")
	chat := &schemas.BifrostChatRequest{
		Model:  "claude-sonnet-5-5",
		Input:  []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: new("Hello")}}},
		Params: &schemas.ChatParameters{ResponseFormat: &rf},
	}
	responses := &schemas.BifrostResponsesRequest{
		Model:  "claude-sonnet-5-5",
		Input:  []schemas.ResponsesMessage{{Role: new(schemas.ResponsesInputMessageRoleUser), Content: &schemas.ResponsesMessageContent{ContentStr: new("Hello")}}},
		Params: &schemas.ResponsesParameters{Text: makeResponsesTextFormat("my_schema")},
	}
	for _, bc := range []struct {
		name     string
		provider schemas.ModelProvider
		native   bool
	}{
		{"vertex tool", schemas.Vertex, false},
		{"vertex native", schemas.Vertex, true},
		{"anthropic", schemas.Anthropic, false},
	} {
		cfg := AnthropicRequestBuildConfig{Provider: bc.provider, Model: "claude-sonnet-5-5", NativeStructuredOutput: bc.native}
		b.Run("chat/"+bc.name, func(b *testing.B) {
			req := *chat
			req.Provider = bc.provider
			b.ReportAllocs()
			for b.Loop() {
				if _, bifrostErr := BuildAnthropicChatRequestBody(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), &req, cfg); bifrostErr != nil {
					b.Fatal(bifrostErr.GetErrorString())
				}
			}
		})
		b.Run("responses/"+bc.name, func(b *testing.B) {
			req := *responses
			req.Provider = bc.provider
			b.ReportAllocs()
			for b.Loop() {
				if _, bifrostErr := BuildAnthropicResponsesRequestBody(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), &req, cfg); bifrostErr != nil {
					b.Fatal(bifrostErr.GetErrorString())
				}
			}
		})
	}
}
