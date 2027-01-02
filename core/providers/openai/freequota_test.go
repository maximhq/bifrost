package openai

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

type quotaTestGuard struct {
	calls atomic.Int64
	deny  bool
	lease *quotaTestLease
}

func (g *quotaTestGuard) Reserve(ctx context.Context, r schemas.OpenAIQuotaRequest, count schemas.OpenAIInputCounter) ([]byte, schemas.OpenAIQuotaLease, *schemas.BifrostError) {
	g.calls.Add(1)
	if g.deny {
		return nil, nil, schemas.NewFreeOnlyError("free_only_allowance", "test allowance exhausted")
	}
	return r.Body, g.lease, nil
}

type quotaTestLease struct {
	calls  atomic.Int64
	input  atomic.Int64
	output atomic.Int64
}

func (a *quotaTestLease) Settle(input, output int64) error {
	a.input.Store(input)
	a.output.Store(output)
	a.calls.Add(1)
	return nil
}

func quotaWireCall(ctx *schemas.BifrostContext, client *fasthttp.Client, url, mode string) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
	chat := &schemas.BifrostChatRequest{Provider: schemas.OpenAI, Model: "gpt-test", Input: []schemas.ChatMessage{{Role: "user", Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("hi")}}}}
	responses := chat.ToResponsesRequest()
	runner := func(ctx *schemas.BifrostContext, r *schemas.BifrostResponse, e *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
		return r, e
	}
	switch mode {
	case "chat":
		_, e := HandleOpenAIChatCompletionRequest(ctx, client, url, chat, nil, nil, false, false, schemas.OpenAI, nil, nil, nil, testNoopLogger{})
		return nil, e
	case "responses":
		_, e := HandleOpenAIResponsesRequest(ctx, client, url, responses, nil, nil, false, false, schemas.OpenAI, nil, nil, nil, testNoopLogger{})
		return nil, e
	case "chat-stream":
		return HandleOpenAIChatCompletionStreaming(ctx, client, url, chat, nil, nil, 5, false, false, schemas.OpenAI, runner, nil, nil, nil, nil, nil, nil, testNoopLogger{}, nil)
	default:
		return HandleOpenAIResponsesStreaming(ctx, client, url, responses, nil, nil, 5, false, false, schemas.OpenAI, runner, nil, nil, nil, nil, nil, testNoopLogger{}, nil)
	}
}

func TestFreeOnlyAllFourRejectBeforeUpstream(t *testing.T) {
	for _, mode := range []string{"chat", "responses", "chat-stream", "responses-stream"} {
		t.Run(mode, func(t *testing.T) {
			var reached atomic.Int64
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				reached.Add(1)
				w.WriteHeader(400)
				_, _ = io.WriteString(w, `{"error":{"message":"unexpected upstream call"}}`)
			}))
			defer server.Close()
			ctx, cancel := schemas.NewBifrostContextWithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			g := &quotaTestGuard{deny: true}
			ctx.SetValue(schemas.OpenAIQuotaGuardContextKey, g)
			ch, e := quotaWireCall(ctx, &fasthttp.Client{}, server.URL, mode)
			if ch != nil {
				for range ch {
				}
			}
			require.NotNil(t, e)
			require.EqualValues(t, 0, reached.Load(), "a policy refusal must not contact the provider")
			require.EqualValues(t, 1, g.calls.Load(), "every physical inference path must reserve")
			require.Equal(t, "free_only_allowance", *e.Error.Code)
		})
	}
}

func TestFreeOnlyStreamSettlementRequiresTerminalUsage(t *testing.T) {
	ctx, cancel := schemas.NewBifrostContextWithCancel(t.Context())
	defer cancel()
	a := &quotaTestLease{}
	runner := quotaStreamRunner(nil, a, nil)
	r := &schemas.BifrostResponse{ChatResponse: &schemas.BifrostChatResponse{Usage: &schemas.BifrostLLMUsage{PromptTokens: 25, CompletionTokens: 5, TotalTokens: 30}}}
	runner(ctx, r, nil)
	require.Zero(t, a.calls.Load())
	ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
	runner(ctx, r, schemas.NewFreeOnlyError("test", "interrupted"))
	require.Zero(t, a.calls.Load())
	runner(ctx, &schemas.BifrostResponse{ChatResponse: &schemas.BifrostChatResponse{Usage: &schemas.BifrostLLMUsage{}}}, nil)
	require.Zero(t, a.calls.Load())
	runner(ctx, r, nil)
	runner(ctx, r, nil)
	require.EqualValues(t, 1, a.calls.Load())
	require.EqualValues(t, 25, a.input.Load())
	require.EqualValues(t, 5, a.output.Load())
}

func TestFreeOnlyAllFourSettleSuccessfulUsage(t *testing.T) {
	chatBody := `{"id":"chatcmpl_test","object":"chat.completion","created":1,"model":"gpt-test","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":20,"completion_tokens":3,"total_tokens":23}}`
	responseBody := `{"id":"resp_test","object":"response","created_at":1,"status":"completed","model":"gpt-test","output":[{"id":"msg_test","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"ok","annotations":[]}]}],"usage":{"input_tokens":20,"output_tokens":3,"total_tokens":23}}`
	for _, mode := range []string{"chat", "responses", "chat-stream", "responses-stream"} {
		t.Run(mode, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if mode == "chat" {
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, chatBody)
					return
				}
				if mode == "responses" {
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, responseBody)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				if mode == "chat-stream" {
					fmt.Fprintln(w, `data: {"id":"chatcmpl_test","object":"chat.completion.chunk","created":1,"model":"gpt-test","choices":[{"index":0,"delta":{"role":"assistant","content":"ok"},"finish_reason":null}]}`)
					fmt.Fprintln(w)
					fmt.Fprintln(w, `data: {"id":"chatcmpl_test","object":"chat.completion.chunk","created":1,"model":"gpt-test","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":20,"completion_tokens":3,"total_tokens":23}}`)
					fmt.Fprintln(w)
					fmt.Fprintln(w, "data: [DONE]")
					fmt.Fprintln(w)
				} else {
					b, _ := json.Marshal(map[string]any{"type": "response.completed", "sequence_number": 0, "response": json.RawMessage(responseBody)})
					fmt.Fprintln(w, "data: "+string(b))
					fmt.Fprintln(w)
				}
			}))
			defer server.Close()
			ctx, cancel := schemas.NewBifrostContextWithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			a := &quotaTestLease{}
			g := &quotaTestGuard{lease: a}
			ctx.SetValue(schemas.OpenAIQuotaGuardContextKey, g)
			ch, e := quotaWireCall(ctx, &fasthttp.Client{}, server.URL, mode)
			require.Nil(t, e)
			if ch != nil {
				for range ch {
				}
			}
			require.EqualValues(t, 1, g.calls.Load())
			require.EqualValues(t, 1, a.calls.Load())
			require.EqualValues(t, 20, a.input.Load())
			require.EqualValues(t, 3, a.output.Load())
		})
	}
}

func TestFreeOnlyCounterRejectsUnusableCounts(t *testing.T) {
	for _, body := range []string{
		`not json`,
		`{"object":"response.input_tokens"}`,
		`{"object":"response","input_tokens":42}`,
		`{"object":"response.input_tokens","input_tokens":"42"}`,
		`{"object":"response.input_tokens","input_tokens":0}`,
		`{"object":"response.input_tokens","input_tokens":-1}`,
		`{"object":"response.input_tokens","input_tokens":1.5}`,
	} {
		t.Run(body, func(t *testing.T) {
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, body)
			}))
			defer server.Close()
			client := &fasthttp.Client{TLSConfig: &tls.Config{InsecureSkipVerify: true}, Dial: func(addr string) (net.Conn, error) { return net.Dial("tcp", server.Listener.Addr().String()) }}
			source := fasthttp.AcquireRequest()
			defer fasthttp.ReleaseRequest(source)
			source.SetRequestURI("https://api.openai.com/v1/responses")
			n, err := countFreeOnlyInput(t.Context(), client, source, []byte(`{"model":"gpt-4o-mini-2024-07-18","input":"hello"}`))
			require.Error(t, err)
			require.Zero(t, n, "an unusable authoritative count must never admit inference")
		})
	}
}

func TestFreeOnlyChatStreamRetainsReservationForPreliminaryUsage(t *testing.T) {
	for _, end := range []string{"done", "finish-only", "truncated", "partial-trailing"} {
		t.Run(end, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprintln(w, `data: {"id":"chatcmpl_test","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"partial"}}],"usage":{"prompt_tokens":20,"completion_tokens":1,"total_tokens":21}}`)
				fmt.Fprintln(w)
				if end == "truncated" {
					return
				}
				fmt.Fprintln(w, `data: {"id":"chatcmpl_test","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":" more output"},"finish_reason":"stop"}]}`)
				fmt.Fprintln(w)
				if end == "partial-trailing" {
					fmt.Fprintln(w, `data: {"id":"chatcmpl_test","object":"chat.completion.chunk","choices":[],"usage":{"prompt_tokens":20}}`)
					fmt.Fprintln(w)
				}
				if end != "finish-only" {
					fmt.Fprint(w, "data: [DONE]\n\n")
				}
			}))
			defer server.Close()
			ctx, cancel := schemas.NewBifrostContextWithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			lease := &quotaTestLease{}
			ctx.SetValue(schemas.OpenAIQuotaGuardContextKey, &quotaTestGuard{lease: lease})
			ch, err := quotaWireCall(ctx, &fasthttp.Client{}, server.URL, "chat-stream")
			require.Nil(t, err)
			for range ch {
			}
			require.Zero(t, lease.calls.Load(), "a synthetic terminal frame cannot turn preliminary usage into authoritative totals")
		})
	}
}

// A protected Responses stream hands the streaming client to the counter. Once
// headers arrive that client has no socket deadline, so a counter that sends
// part of its JSON and stalls must still be cut off by the request context.
func TestFreeOnlyCounterBodyReadHonorsDeadline(t *testing.T) {
	release := make(chan struct{})
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"object":"response.input_tokens",`)
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer server.Close()
	defer close(release)
	client := providerUtils.BuildStreamingClient(&fasthttp.Client{TLSConfig: &tls.Config{InsecureSkipVerify: true}, Dial: func(addr string) (net.Conn, error) { return net.Dial("tcp", server.Listener.Addr().String()) }})
	source := fasthttp.AcquireRequest()
	defer fasthttp.ReleaseRequest(source)
	source.SetRequestURI("https://api.openai.com/v1/responses")
	parent, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := countFreeOnlyInput(parent, client, source, []byte(`{"model":"gpt-4o-mini-2024-07-18","input":"hello"}`))
		done <- err
	}()
	select {
	case err := <-done:
		require.Error(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("counter body read outlived its deadline")
	}
}
