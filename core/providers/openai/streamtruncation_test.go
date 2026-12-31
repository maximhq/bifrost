package openai

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/valyala/fasthttp"
	"net"
	"sync"
	"sync/atomic"
)

// An upstream that dies mid-SSE closes its connection on a chunk boundary, which
// fasthttp reports as a plain io.EOF — byte-for-byte the same read result as a
// properly terminated body. These tests pin the semantic detection that replaces
// the impossible transport-level check: without a terminal marker
// ([DONE] / finish_reason / a terminal Responses event), the stream is truncated
// and must surface as an error instead of a synthetic clean completion.
// See https://github.com/maximhq/bifrost/issues/5546.

// truncatingSSEServer serves one streaming response that writes prelude (already
// SSE-framed) and then kills the connection without the terminating chunk.
// panic(http.ErrAbortHandler) is net/http's documented way to drop a connection
// mid-response without logging a stack trace, reproducing what an upstream whose
// generator raised does on the wire.
func truncatingSSEServer(t *testing.T, prelude string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, ok := w.(http.Flusher)
		if !ok {
			t.Error("test server ResponseWriter is not an http.Flusher")
			return
		}
		flusher.Flush()
		if prelude != "" {
			if _, err := w.Write([]byte(prelude)); err != nil {
				t.Errorf("failed writing SSE prelude: %v", err)
				return
			}
			flusher.Flush()
		}
		panic(http.ErrAbortHandler)
	}))
}

// completeSSEServer serves a full, well-formed SSE stream.
func completeSSEServer(t *testing.T, body string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		if _, err := w.Write([]byte(body)); err != nil {
			t.Errorf("failed writing SSE body: %v", err)
		}
	}))
}

func newStreamTestProvider(baseURL string) *OpenAIProvider {
	return NewOpenAIProvider(&schemas.ProviderConfig{
		NetworkConfig: schemas.NetworkConfig{BaseURL: baseURL},
	}, testNoopLogger{})
}

// passthroughPostHook is the identity post-hook: streaming helpers require a
// runner, and these tests assert on what the provider produced, not on plugins.
func passthroughPostHook(_ *schemas.BifrostContext, resp *schemas.BifrostResponse, err *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
	return resp, err
}

func newStreamTestContext() *schemas.BifrostContext {
	return schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
}

func testKey() schemas.Key {
	return schemas.Key{Value: *schemas.NewSecretVar("test-key")}
}

// collectChunks drains a provider stream, failing the test if it does not close
// in time (a stuck stream is itself a regression worth surfacing loudly).
func collectChunks(t *testing.T, stream chan *schemas.BifrostStreamChunk) []*schemas.BifrostStreamChunk {
	t.Helper()
	var chunks []*schemas.BifrostStreamChunk
	timeout := time.NewTimer(20 * time.Second)
	defer timeout.Stop()
	for {
		select {
		case chunk, ok := <-stream:
			if !ok {
				return chunks
			}
			if chunk != nil {
				chunks = append(chunks, chunk)
			}
		case <-timeout.C:
			t.Fatal("timed out waiting for the provider stream to close")
			return chunks
		}
	}
}

// assertTruncationError checks the error carries the retryable upstream-connection
// shape. IsBifrostError must stay false and the status 502 so that
// executeRequestWithRetries retries / falls back instead of breaking out early.
func assertTruncationError(t *testing.T, err *schemas.BifrostError) {
	t.Helper()
	if err == nil {
		t.Fatal("expected a truncation error, got nil")
	}
	if err.IsBifrostError {
		t.Error("truncation error must have IsBifrostError=false so the retry loop does not break early")
	}
	if err.StatusCode == nil || *err.StatusCode != 502 {
		t.Errorf("expected StatusCode 502, got %v", err.StatusCode)
	}
	if err.Error == nil || err.Error.Message != schemas.ErrProviderStreamTruncated {
		t.Errorf("expected message %q, got %+v", schemas.ErrProviderStreamTruncated, err.Error)
	}
	if err.Error != nil && (err.Error.Type == nil || *err.Error.Type != schemas.ProviderConnectionFailed) {
		t.Errorf("expected error type %q, got %v", schemas.ProviderConnectionFailed, err.Error.Type)
	}
}

func basicChatRequest() *schemas.BifrostChatRequest {
	return &schemas.BifrostChatRequest{
		Provider: schemas.OpenAI,
		Model:    "repro-model",
		Input: []schemas.ChatMessage{{
			Role:    schemas.ChatMessageRoleUser,
			Content: &schemas.ChatMessageContent{ContentStr: schemas.Ptr("hi")},
		}},
	}
}

func chatChunk(content string, finishReason *string) string {
	delta := `{}`
	if content != "" {
		delta = `{"content":"` + content + `"}`
	}
	finish := "null"
	if finishReason != nil {
		finish = `"` + *finishReason + `"`
	}
	return `data: {"id":"chatcmpl-repro","object":"chat.completion.chunk","created":1,"model":"repro-model",` +
		`"choices":[{"index":0,"delta":` + delta + `,"finish_reason":` + finish + `}]}` + "\n\n"
}

func TestChatStreamContentLengthTruncationAfterFinishReason(t *testing.T) {
	for _, extraBytes := range []int{0, 100} {
		t.Run(fmt.Sprintf("missing_%d_bytes", extraBytes), func(t *testing.T) {
			body := chatChunk("hello", nil) + chatChunk("", schemas.Ptr("stop"))
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				w.Header().Set("Content-Length", fmt.Sprint(len(body)+extraBytes))
				if _, err := io.WriteString(w, body); err != nil {
					t.Errorf("write body: %v", err)
				}
				w.(http.Flusher).Flush()
				if extraBytes > 0 {
					panic(http.ErrAbortHandler)
				}
			}))
			defer server.Close()

			provider := newStreamTestProvider(server.URL)
			stream, bifrostErr := provider.ChatCompletionStream(newStreamTestContext(), passthroughPostHook, nil, testKey(), basicChatRequest())
			if bifrostErr != nil {
				t.Fatalf("stream setup failed: %v", bifrostErr)
			}
			chunks := collectChunks(t, stream)
			sawContent, sawError := false, false
			for _, chunk := range chunks {
				if chunk.BifrostError != nil {
					sawError = true
					if extraBytes == 0 || chunk.BifrostError.Error == nil || !strings.Contains(chunk.BifrostError.Error.Message, io.ErrUnexpectedEOF.Error()) {
						t.Errorf("unexpected stream error: %+v", chunk.BifrostError)
					}
				}
				if chunk.BifrostChatResponse != nil {
					for _, choice := range chunk.BifrostChatResponse.Choices {
						if choice.ChatStreamResponseChoice != nil && choice.Delta != nil && choice.Delta.Content != nil && *choice.Delta.Content == "hello" {
							sawContent = true
						}
					}
				}
			}
			if !sawContent {
				t.Error("content received before the EOF was not forwarded")
			}
			if sawError != (extraBytes > 0) {
				t.Errorf("stream error present = %v with %d missing bytes: finish_reason cannot prove HTTP body completeness", sawError, extraBytes)
			}
		})
	}
}

// ModelScope-style OpenAI-compatible upstreams put a full `message` object next
// to `delta` in every streaming chunk. BifrostResponseChoice embeds both the
// stream and non-stream choice shapes, so a plain unmarshal allocated
// ChatNonStreamResponseChoice from that key and Bifrost re-emitted the message
// object - with its empty reasoning noise - on every SSE event, violating the
// choice struct's own "only one non-nil at a time" invariant and making
// reasoning-aware clients insert a thinking block per chunk. Streaming chunks
// must carry only delta. See https://github.com/maximhq/bifrost/issues/7294 and
// https://developers.openai.com/api/reference/resources/chat/subresources/completions/streaming-events
// (chat.completion.chunk choices carry `delta`, not `message`).
func TestChatStreamDropsUpstreamMessageObject(t *testing.T) {
	modelScopeChunk := func(deltaJSON string, finish string) string {
		return `data: {"id":"chatcmpl-ms","object":"chat.completion.chunk","created":1,"model":"repro-model",` +
			`"choices":[{"index":0,` +
			`"message":{"role":"assistant","content":"","reasoning":"","reasoning_content":"","reasoning_details":[{"index":0,"type":"reasoning.text","text":""}]},` +
			`"delta":` + deltaJSON + `,"finish_reason":` + finish + `}]}` + "\n\n"
	}
	body := modelScopeChunk(`{"role":"assistant","content":"","reasoning_content":"We"}`, "null") +
		modelScopeChunk(`{"content":"Hello","reasoning_content":""}`, "null") +
		modelScopeChunk(`{"content":"","reasoning_content":""}`, `"stop"`) +
		"data: [DONE]\n\n"

	server := completeSSEServer(t, body)
	defer server.Close()

	provider := newStreamTestProvider(server.URL)
	stream, bifrostErr := provider.ChatCompletionStream(newStreamTestContext(), passthroughPostHook, nil, testKey(), basicChatRequest())
	if bifrostErr != nil {
		t.Fatalf("stream setup failed: %v", bifrostErr)
	}

	chunks := collectChunks(t, stream)
	if len(chunks) == 0 {
		t.Fatal("expected forwarded chunks")
	}
	sawContent := false
	for i, chunk := range chunks {
		if chunk.BifrostError != nil {
			t.Fatalf("chunk %d unexpectedly carried an error: %+v", i, chunk.BifrostError)
		}
		if chunk.BifrostChatResponse == nil {
			continue
		}
		for _, choice := range chunk.BifrostChatResponse.Choices {
			if choice.ChatNonStreamResponseChoice != nil {
				t.Errorf("chunk %d leaked the upstream message object into a streaming choice: %+v", i, choice.ChatNonStreamResponseChoice)
			}
			if choice.ChatStreamResponseChoice != nil && choice.ChatStreamResponseChoice.Delta != nil {
				delta := choice.ChatStreamResponseChoice.Delta
				if delta.Content != nil && *delta.Content == "Hello" {
					sawContent = true
				}
			}
		}
	}
	if !sawContent {
		t.Error("the content delta itself must still be forwarded")
	}
}

// Deltas that carry only extra_content must reach the client, including after finish_reason.
func TestChatStreamForwardsExtraContentOnlyDeltas(t *testing.T) {
	extraChunk := func(extra string) string {
		return `data: {"id":"chatcmpl-repro","object":"chat.completion.chunk","created":1,"model":"repro-model",` +
			`"choices":[{"index":0,"delta":{"extra_content":` + extra + `}}]}` + "\n\n"
	}
	midStream := `{"spans":[[0,5,[1,2,3,4]]]}`
	afterFinish := `{"spans":[[0,5]]}`
	stop := "stop"
	server := completeSSEServer(t, chatChunk("hello", nil)+extraChunk(midStream)+chatChunk("", &stop)+extraChunk(afterFinish)+"data: [DONE]\n\n")
	defer server.Close()

	provider := newStreamTestProvider(server.URL)
	stream, bifrostErr := provider.ChatCompletionStream(newStreamTestContext(), passthroughPostHook, nil, testKey(), basicChatRequest())
	if bifrostErr != nil {
		t.Fatalf("stream setup failed: %v", bifrostErr)
	}

	chunks := collectChunks(t, stream)
	var extras []string
	for i, chunk := range chunks {
		if chunk.BifrostError != nil {
			t.Fatalf("chunk %d unexpectedly carried an error: %+v", i, chunk.BifrostError)
		}
		if chunk.BifrostChatResponse == nil {
			continue
		}
		for _, choice := range chunk.BifrostChatResponse.Choices {
			if choice.ChatStreamResponseChoice != nil && choice.Delta != nil && len(choice.Delta.ExtraContent) > 0 {
				extras = append(extras, string(choice.Delta.ExtraContent))
			}
		}
	}
	if want := []string{midStream, afterFinish}; !slices.Equal(extras, want) {
		t.Errorf("forwarded extra_content = %q, want %q", extras, want)
	}
	final := chunks[len(chunks)-1].BifrostChatResponse
	if final == nil || len(final.Choices) == 0 || final.Choices[0].FinishReason == nil || *final.Choices[0].FinishReason != stop {
		t.Errorf("expected the last chunk to carry finish_reason %q, got %+v", stop, final)
	}
}

// Pre-first-byte death: nothing has reached the client yet, so the error must be
// the very first chunk. That is what lets CheckFirstStreamChunkForError convert it
// into a synchronous error and give the transport a real non-2xx status.
func TestChatStreamTruncatedPreFirstByte(t *testing.T) {
	server := truncatingSSEServer(t, "")
	defer server.Close()

	provider := newStreamTestProvider(server.URL)
	stream, bifrostErr := provider.ChatCompletionStream(newStreamTestContext(), passthroughPostHook, nil, testKey(), basicChatRequest())
	if bifrostErr != nil {
		t.Fatalf("stream setup failed: %v", bifrostErr)
	}

	chunks := collectChunks(t, stream)
	if len(chunks) != 1 {
		t.Fatalf("expected exactly one chunk (the error), got %d: %+v", len(chunks), chunks)
	}
	assertTruncationError(t, chunks[0].BifrostError)
	if chunks[0].BifrostChatResponse != nil {
		t.Error("no synthetic chat chunk may be emitted for a truncated stream")
	}
}

// Mid-stream death: already-forwarded content stays, then the error frame lands.
// Bifrost must not append the content-free terminal chunk that made the failure
// look like a normal short completion.
func TestChatStreamTruncatedMidStream(t *testing.T) {
	server := truncatingSSEServer(t, chatChunk("partial answer", nil))
	defer server.Close()

	provider := newStreamTestProvider(server.URL)
	stream, bifrostErr := provider.ChatCompletionStream(newStreamTestContext(), passthroughPostHook, nil, testKey(), basicChatRequest())
	if bifrostErr != nil {
		t.Fatalf("stream setup failed: %v", bifrostErr)
	}

	chunks := collectChunks(t, stream)
	if len(chunks) != 2 {
		t.Fatalf("expected the content chunk plus one error chunk, got %d: %+v", len(chunks), chunks)
	}
	if chunks[0].BifrostChatResponse == nil {
		t.Fatalf("expected the first chunk to be the forwarded content, got %+v", chunks[0])
	}
	assertTruncationError(t, chunks[1].BifrostError)
}

// Guard against false positives: a well-formed stream must still get its
// synthesized terminal chunk and no error.
func TestChatStreamCleanDoneUnaffected(t *testing.T) {
	stop := "stop"
	server := completeSSEServer(t, chatChunk("hello", nil)+chatChunk("", &stop)+"data: [DONE]\n\n")
	defer server.Close()

	provider := newStreamTestProvider(server.URL)
	stream, bifrostErr := provider.ChatCompletionStream(newStreamTestContext(), passthroughPostHook, nil, testKey(), basicChatRequest())
	if bifrostErr != nil {
		t.Fatalf("stream setup failed: %v", bifrostErr)
	}

	chunks := collectChunks(t, stream)
	if len(chunks) == 0 {
		t.Fatal("expected chunks from a well-formed stream")
	}
	for i, chunk := range chunks {
		if chunk.BifrostError != nil {
			t.Fatalf("chunk %d unexpectedly carried an error: %+v", i, chunk.BifrostError)
		}
	}
	final := chunks[len(chunks)-1]
	if final.BifrostChatResponse == nil {
		t.Fatalf("expected a synthesized final chat chunk, got %+v", final)
	}
	if len(final.BifrostChatResponse.Choices) == 0 ||
		final.BifrostChatResponse.Choices[0].FinishReason == nil ||
		*final.BifrostChatResponse.Choices[0].FinishReason != stop {
		t.Errorf("expected the final chunk to carry finish_reason %q, got %+v", stop, final.BifrostChatResponse.Choices)
	}
}

// [DONE] is a terminal marker in its own right: a provider that ends the stream
// properly but never sets finish_reason is not truncated.
func TestChatStreamDoneWithoutFinishReasonIsNotTruncated(t *testing.T) {
	server := completeSSEServer(t, chatChunk("hello", nil)+"data: [DONE]\n\n")
	defer server.Close()

	provider := newStreamTestProvider(server.URL)
	stream, bifrostErr := provider.ChatCompletionStream(newStreamTestContext(), passthroughPostHook, nil, testKey(), basicChatRequest())
	if bifrostErr != nil {
		t.Fatalf("stream setup failed: %v", bifrostErr)
	}

	for i, chunk := range collectChunks(t, stream) {
		if chunk.BifrostError != nil {
			t.Fatalf("chunk %d unexpectedly carried an error: %+v", i, chunk.BifrostError)
		}
	}
}

// finish_reason alone is terminal too — providers listed as not sending [DONE]
// (Cerebras, Perplexity) rely on exactly this.
func TestChatStreamFinishReasonWithoutDoneIsNotTruncated(t *testing.T) {
	stop := "stop"
	server := completeSSEServer(t, chatChunk("hello", nil)+chatChunk("", &stop))
	defer server.Close()

	provider := newStreamTestProvider(server.URL)
	stream, bifrostErr := provider.ChatCompletionStream(newStreamTestContext(), passthroughPostHook, nil, testKey(), basicChatRequest())
	if bifrostErr != nil {
		t.Fatalf("stream setup failed: %v", bifrostErr)
	}

	for i, chunk := range collectChunks(t, stream) {
		if chunk.BifrostError != nil {
			t.Fatalf("chunk %d unexpectedly carried an error: %+v", i, chunk.BifrostError)
		}
	}
}

// heartbeatSSEServer writes body and then keeps the connection alive with SSE
// comment frames until the client goes away. It never sends [DONE] and never
// closes: the shape an upstream has when it ends generation but leaves the
// connection parked. Write errors are swallowed rather than reported through t,
// since the handler outlives the test body once the client disconnects.
func heartbeatSSEServer(t *testing.T, body string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, ok := w.(http.Flusher)
		if !ok {
			return
		}
		if _, err := w.Write([]byte(body)); err != nil {
			return
		}
		flusher.Flush()

		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-r.Context().Done():
				return
			case <-ticker.C:
				if _, err := w.Write([]byte(": ping\n\n")); err != nil {
					return
				}
				flusher.Flush()
			}
		}
	}))
}

// https://github.com/maximhq/bifrost/issues/6784: heartbeat comments reset the raw-read
// idle timer before SSE framing is interpreted, so an upstream that finishes generating
// and then parks the connection holds the read loop open forever — the client waits on a
// finish_reason chunk that was already received. custom_provider_config.does_not_send_done_marker
// is the operator's declaration that this upstream ends on finish_reason, and core stamps it
// on the context per attempt.
func TestChatStreamHeartbeatAfterFinishReasonEndsOnOptIn(t *testing.T) {
	toolCalls := "tool_calls"
	server := heartbeatSSEServer(t, chatChunk("hello", nil)+chatChunk("", &toolCalls))
	defer server.Close()

	ctx := newStreamTestContext()
	ctx.SetValue(schemas.BifrostContextKeyDoesNotSendDoneMarker, true)

	provider := newStreamTestProvider(server.URL)
	stream, bifrostErr := provider.ChatCompletionStream(ctx, passthroughPostHook, nil, testKey(), basicChatRequest())
	if bifrostErr != nil {
		t.Fatalf("stream setup failed: %v", bifrostErr)
	}

	chunks := collectChunks(t, stream)
	if len(chunks) == 0 {
		t.Fatal("expected chunks from a stream that reached finish_reason")
	}
	for i, chunk := range chunks {
		if chunk.BifrostError != nil {
			t.Fatalf("chunk %d unexpectedly carried an error: %+v", i, chunk.BifrostError)
		}
	}
	final := chunks[len(chunks)-1]
	if final.BifrostChatResponse == nil {
		t.Fatalf("expected a synthesized final chat chunk, got %+v", final)
	}
	if len(final.BifrostChatResponse.Choices) == 0 ||
		final.BifrostChatResponse.Choices[0].FinishReason == nil ||
		*final.BifrostChatResponse.Choices[0].FinishReason != toolCalls {
		t.Errorf("expected the final chunk to carry finish_reason %q, got %+v", toolCalls, final.BifrostChatResponse.Choices)
	}
}

// The opt-in only reaches providers an operator has already diagnosed. The reported
// shape - a built-in or unconfigured custom provider that omits [DONE] and parks -
// has to terminate on its own, so the first heartbeat after finish_reason ends the
// read loop with no configuration at all.
func TestChatStreamHeartbeatAfterFinishReasonEndsWithoutOptIn(t *testing.T) {
	toolCalls := "tool_calls"
	server := heartbeatSSEServer(t, chatChunk("hello", nil)+chatChunk("", &toolCalls))
	defer server.Close()

	provider := newStreamTestProvider(server.URL)
	stream, bifrostErr := provider.ChatCompletionStream(newStreamTestContext(), passthroughPostHook, nil, testKey(), basicChatRequest())
	if bifrostErr != nil {
		t.Fatalf("stream setup failed: %v", bifrostErr)
	}

	chunks := collectChunks(t, stream)
	if len(chunks) == 0 {
		t.Fatal("expected chunks from a stream that reached finish_reason")
	}
	for i, chunk := range chunks {
		if chunk.BifrostError != nil {
			t.Fatalf("chunk %d unexpectedly carried an error: %+v", i, chunk.BifrostError)
		}
	}
	final := chunks[len(chunks)-1]
	if final.BifrostChatResponse == nil {
		t.Fatalf("expected a synthesized final chat chunk, got %+v", final)
	}
	if len(final.BifrostChatResponse.Choices) == 0 ||
		final.BifrostChatResponse.Choices[0].FinishReason == nil ||
		*final.BifrostChatResponse.Choices[0].FinishReason != toolCalls {
		t.Errorf("expected the final chunk to carry finish_reason %q, got %+v", toolCalls, final.BifrostChatResponse.Choices)
	}
}

// The reported upstream sends its usage-only chunk between finish_reason and the
// heartbeats. Ending on the heartbeat rather than on finish_reason is what keeps
// that chunk - and the cost derived from it - on a stream nobody configured.
func TestChatStreamHeartbeatAfterFinishReasonKeepsTrailingUsage(t *testing.T) {
	toolCalls := "tool_calls"
	usageChunk := `data: {"id":"chatcmpl-repro","object":"chat.completion.chunk","created":1,"model":"repro-model",` +
		`"choices":[],"usage":{"prompt_tokens":1000,"completion_tokens":100,"total_tokens":1100}}` + "\n\n"
	server := heartbeatSSEServer(t, chatChunk("hello", nil)+chatChunk("", &toolCalls)+usageChunk)
	defer server.Close()

	provider := newStreamTestProvider(server.URL)
	stream, bifrostErr := provider.ChatCompletionStream(newStreamTestContext(), passthroughPostHook, nil, testKey(), basicChatRequest())
	if bifrostErr != nil {
		t.Fatalf("stream setup failed: %v", bifrostErr)
	}

	chunks := collectChunks(t, stream)
	if len(chunks) == 0 {
		t.Fatal("expected chunks from a stream that reached finish_reason")
	}
	final := chunks[len(chunks)-1]
	if final.BifrostChatResponse == nil || final.BifrostChatResponse.Usage == nil {
		t.Fatalf("expected the final chunk to carry the trailing usage, got %+v", final)
	}
	if final.BifrostChatResponse.Usage.TotalTokens != 1100 {
		t.Errorf("expected total_tokens 1100 from the chunk after finish_reason, got %d", final.BifrostChatResponse.Usage.TotalTokens)
	}
}

// chatUsageOnlyChunk is the frame OpenAI-compatible upstreams send after finish_reason
// when stream_options.include_usage is set - which Bifrost sets unconditionally. It has
// no choices, so it never reaches the finish_reason branch of the read loop.
const chatUsageOnlyChunk = `data: {"id":"chatcmpl-repro","object":"chat.completion.chunk","created":1,"model":"repro-model",` +
	`"choices":[],"usage":{"prompt_tokens":1000,"completion_tokens":100,"total_tokens":1100}}` + "\n\n"

// https://github.com/maximhq/bifrost/issues/7143: does_not_send_done_marker ends the read
// loop on finish_reason, which lands before the trailing usage-only frame and so bills the
// request at zero tokens. custom_provider_config.wait_for_usage is the operator's statement
// that this upstream does send that frame, so the loop keeps reading until it arrives.
func TestChatStreamOptInWithWaitForUsageKeepsTrailingUsage(t *testing.T) {
	toolCalls := "tool_calls"
	server := heartbeatSSEServer(t, chatChunk("hello", nil)+chatChunk("", &toolCalls)+chatUsageOnlyChunk)
	defer server.Close()

	ctx := newStreamTestContext()
	ctx.SetValue(schemas.BifrostContextKeyDoesNotSendDoneMarker, true)
	ctx.SetValue(schemas.BifrostContextKeyWaitForUsage, true)

	provider := newStreamTestProvider(server.URL)
	stream, bifrostErr := provider.ChatCompletionStream(ctx, passthroughPostHook, nil, testKey(), basicChatRequest())
	if bifrostErr != nil {
		t.Fatalf("stream setup failed: %v", bifrostErr)
	}

	chunks := collectChunks(t, stream)
	if len(chunks) == 0 {
		t.Fatal("expected chunks from a stream that reached finish_reason")
	}
	for i, chunk := range chunks {
		if chunk.BifrostError != nil {
			t.Fatalf("chunk %d unexpectedly carried an error: %+v", i, chunk.BifrostError)
		}
	}
	final := chunks[len(chunks)-1]
	if final.BifrostChatResponse == nil || final.BifrostChatResponse.Usage == nil {
		t.Fatalf("expected the final chunk to carry the trailing usage, got %+v", final)
	}
	if final.BifrostChatResponse.Usage.TotalTokens != 1100 {
		t.Errorf("expected total_tokens 1100 from the chunk after finish_reason, got %d", final.BifrostChatResponse.Usage.TotalTokens)
	}
	if len(final.BifrostChatResponse.Choices) == 0 ||
		final.BifrostChatResponse.Choices[0].FinishReason == nil ||
		*final.BifrostChatResponse.Choices[0].FinishReason != toolCalls {
		t.Errorf("expected the final chunk to carry finish_reason %q, got %+v", toolCalls, final.BifrostChatResponse.Choices)
	}
}

// Without wait_for_usage the opt-in keeps breaking on finish_reason. That discards the
// trailing usage frame, which is the documented cost of the flag - pinned here so the
// default can never change silently for operators who did not opt in.
func TestChatStreamOptInWithoutWaitForUsageStillBreaksOnFinishReason(t *testing.T) {
	toolCalls := "tool_calls"
	server := heartbeatSSEServer(t, chatChunk("hello", nil)+chatChunk("", &toolCalls)+chatUsageOnlyChunk)
	defer server.Close()

	ctx := newStreamTestContext()
	ctx.SetValue(schemas.BifrostContextKeyDoesNotSendDoneMarker, true)

	provider := newStreamTestProvider(server.URL)
	stream, bifrostErr := provider.ChatCompletionStream(ctx, passthroughPostHook, nil, testKey(), basicChatRequest())
	if bifrostErr != nil {
		t.Fatalf("stream setup failed: %v", bifrostErr)
	}

	chunks := collectChunks(t, stream)
	if len(chunks) == 0 {
		t.Fatal("expected chunks from a stream that reached finish_reason")
	}
	final := chunks[len(chunks)-1]
	if final.BifrostChatResponse == nil {
		t.Fatalf("expected a synthesized final chat chunk, got %+v", final)
	}
	if final.BifrostChatResponse.Usage != nil && final.BifrostChatResponse.Usage.TotalTokens != 0 {
		t.Errorf("expected the opt-in without wait_for_usage to stop before the usage frame, got total_tokens %d",
			final.BifrostChatResponse.Usage.TotalTokens)
	}
}

// wait_for_usage must not turn into an unbounded wait. An upstream that sends
// finish_reason and then goes completely silent - no usage, no heartbeat, no close -
// ends on network_config.stream_idle_timeout_in_seconds through the #7108 path, with
// the buffered finish_reason and no error chunk.
// A usage-only frame carries choices: [], so it is accumulated and then skipped by the
// empty-choices `continue` - which sits *above* the no-[DONE] termination check. Under
// wait_for_usage that frame is the exact thing the loop is waiting for, so skipping it
// leaves a request that is semantically finished blocked on the next read: termination
// falls through to a heartbeat pair, EOF, or stream_idle_timeout_in_seconds.
//
// Asserting the usage total alone cannot catch this - it passes either way, since the
// usage was accumulated before the stall. The defect is the *wait*, so the assertion has
// to be the wait: this upstream sends every frame and then goes silent forever, so a
// correct loop returns immediately and a stalled one returns only when the idle timer
// fires.
func TestChatStreamWaitForUsageTerminatesOnUsageFrameNotIdleTimeout(t *testing.T) {
	stop := "stop"
	server := silentParkSSEServer(t, chatChunk("hello", nil)+chatChunk("", &stop)+chatUsageOnlyChunk)
	defer server.Close()

	const idleTimeout = 3 * time.Second

	ctx := newStreamTestContext()
	ctx.SetValue(schemas.BifrostContextKeyDoesNotSendDoneMarker, true)
	ctx.SetValue(schemas.BifrostContextKeyWaitForUsage, true)
	ctx.SetValue(schemas.BifrostContextKeyStreamIdleTimeout, idleTimeout)

	provider := newStreamTestProvider(server.URL)
	started := time.Now()
	stream, bifrostErr := provider.ChatCompletionStream(ctx, passthroughPostHook, nil, testKey(), basicChatRequest())
	if bifrostErr != nil {
		t.Fatalf("stream setup failed: %v", bifrostErr)
	}
	chunks := collectChunks(t, stream)
	elapsed := time.Since(started)

	final := chunks[len(chunks)-1]
	if final.BifrostChatResponse == nil || final.BifrostChatResponse.Usage == nil {
		t.Fatalf("expected the final chunk to carry the trailing usage, got %+v", final)
	}
	if final.BifrostChatResponse.Usage.TotalTokens != 1100 {
		t.Errorf("expected total_tokens 1100, got %d", final.BifrostChatResponse.Usage.TotalTokens)
	}
	// Generous bound: the point is idle-timer vs immediate, not a precise budget.
	if elapsed > idleTimeout/3 {
		t.Errorf("stream took %v; the usage frame should end it immediately, not wait out the %v idle timeout", elapsed, idleTimeout)
	}
}

// The text-completion loop skips the termination check on the same empty-choices
// `continue`, so it needs the same guarantee.
func TestTextCompletionStreamWaitForUsageTerminatesOnUsageFrameNotIdleTimeout(t *testing.T) {
	server := silentParkSSEServer(t, `data: {"id":"cmpl-repro","object":"text_completion","created":1,"model":"repro-model","choices":[{"index":0,"text":"hello","finish_reason":null}]}`+"\n\n"+
		`data: {"id":"cmpl-repro","object":"text_completion","created":1,"model":"repro-model","choices":[{"index":0,"text":"","finish_reason":"stop"}]}`+"\n\n"+
		`data: {"id":"cmpl-repro","object":"text_completion","created":1,"model":"repro-model","choices":[],"usage":{"prompt_tokens":1000,"completion_tokens":100,"total_tokens":1100}}`+"\n\n")
	defer server.Close()

	const idleTimeout = 3 * time.Second

	ctx := newStreamTestContext()
	ctx.SetValue(schemas.BifrostContextKeyDoesNotSendDoneMarker, true)
	ctx.SetValue(schemas.BifrostContextKeyWaitForUsage, true)
	ctx.SetValue(schemas.BifrostContextKeyStreamIdleTimeout, idleTimeout)

	provider := newStreamTestProvider(server.URL)
	request := &schemas.BifrostTextCompletionRequest{
		Provider: schemas.OpenAI,
		Model:    "repro-model",
		Input:    &schemas.TextCompletionInput{PromptStr: schemas.Ptr("hi")},
	}
	started := time.Now()
	stream, bifrostErr := provider.TextCompletionStream(ctx, passthroughPostHook, nil, testKey(), request)
	if bifrostErr != nil {
		t.Fatalf("stream setup failed: %v", bifrostErr)
	}
	chunks := collectChunks(t, stream)
	elapsed := time.Since(started)

	final := chunks[len(chunks)-1]
	if final.BifrostTextCompletionResponse == nil || final.BifrostTextCompletionResponse.Usage == nil {
		t.Fatalf("expected the final chunk to carry the trailing usage, got %+v", final)
	}
	if final.BifrostTextCompletionResponse.Usage.TotalTokens != 1100 {
		t.Errorf("expected total_tokens 1100, got %d", final.BifrostTextCompletionResponse.Usage.TotalTokens)
	}
	if elapsed > idleTimeout/3 {
		t.Errorf("stream took %v; the usage frame should end it immediately, not wait out the %v idle timeout", elapsed, idleTimeout)
	}
}

// Some OpenAI-compatible upstreams report usage incrementally rather than only in the
// trailing frame - vLLM exposes stream_continuous_usage_stats for exactly that, and the
// accumulation block above carries a pre-existing comment saying "in some cases usage
// comes before final message". Usage is processed before finish_reason is assigned, so a
// preliminary frame would otherwise satisfy wait_for_usage and let the finish frame end
// the stream before the authoritative trailing total arrives - reintroducing #7143 through
// a different door. Only usage observed at or after finish_reason ends the wait.
func TestChatStreamWaitForUsageIgnoresPreliminaryUsageBeforeFinish(t *testing.T) {
	preliminary := `data: {"id":"chatcmpl-repro","object":"chat.completion.chunk","created":1,"model":"repro-model",` +
		`"choices":[{"index":0,"delta":{"content":"hello"},"finish_reason":null}],` +
		`"usage":{"prompt_tokens":10,"completion_tokens":1,"total_tokens":11}}` + "\n\n"
	stop := "stop"
	server := silentParkSSEServer(t, preliminary+chatChunk("", &stop)+chatUsageOnlyChunk)
	defer server.Close()

	ctx := newStreamTestContext()
	ctx.SetValue(schemas.BifrostContextKeyDoesNotSendDoneMarker, true)
	ctx.SetValue(schemas.BifrostContextKeyWaitForUsage, true)
	ctx.SetValue(schemas.BifrostContextKeyStreamIdleTimeout, 3*time.Second)

	provider := newStreamTestProvider(server.URL)
	stream, bifrostErr := provider.ChatCompletionStream(ctx, passthroughPostHook, nil, testKey(), basicChatRequest())
	if bifrostErr != nil {
		t.Fatalf("stream setup failed: %v", bifrostErr)
	}
	chunks := collectChunks(t, stream)

	final := chunks[len(chunks)-1]
	if final.BifrostChatResponse == nil || final.BifrostChatResponse.Usage == nil {
		t.Fatalf("expected the final chunk to carry usage, got %+v", final)
	}
	if got := final.BifrostChatResponse.Usage.TotalTokens; got != 1100 {
		t.Errorf("expected the authoritative trailing total_tokens 1100, got %d (a preliminary usage frame ended the wait early)", got)
	}
}

// The text-completion loop orders usage before finish_reason identically.
func TestTextCompletionStreamWaitForUsageIgnoresPreliminaryUsageBeforeFinish(t *testing.T) {
	server := silentParkSSEServer(t, `data: {"id":"cmpl-repro","object":"text_completion","created":1,"model":"repro-model","choices":[{"index":0,"text":"hello","finish_reason":null}],"usage":{"prompt_tokens":10,"completion_tokens":1,"total_tokens":11}}`+"\n\n"+
		`data: {"id":"cmpl-repro","object":"text_completion","created":1,"model":"repro-model","choices":[{"index":0,"text":"","finish_reason":"stop"}]}`+"\n\n"+
		`data: {"id":"cmpl-repro","object":"text_completion","created":1,"model":"repro-model","choices":[],"usage":{"prompt_tokens":1000,"completion_tokens":100,"total_tokens":1100}}`+"\n\n")
	defer server.Close()

	ctx := newStreamTestContext()
	ctx.SetValue(schemas.BifrostContextKeyDoesNotSendDoneMarker, true)
	ctx.SetValue(schemas.BifrostContextKeyWaitForUsage, true)
	ctx.SetValue(schemas.BifrostContextKeyStreamIdleTimeout, 3*time.Second)

	provider := newStreamTestProvider(server.URL)
	request := &schemas.BifrostTextCompletionRequest{
		Provider: schemas.OpenAI,
		Model:    "repro-model",
		Input:    &schemas.TextCompletionInput{PromptStr: schemas.Ptr("hi")},
	}
	stream, bifrostErr := provider.TextCompletionStream(ctx, passthroughPostHook, nil, testKey(), request)
	if bifrostErr != nil {
		t.Fatalf("stream setup failed: %v", bifrostErr)
	}
	chunks := collectChunks(t, stream)

	final := chunks[len(chunks)-1]
	if final.BifrostTextCompletionResponse == nil || final.BifrostTextCompletionResponse.Usage == nil {
		t.Fatalf("expected the final chunk to carry usage, got %+v", final)
	}
	if got := final.BifrostTextCompletionResponse.Usage.TotalTokens; got != 1100 {
		t.Errorf("expected the authoritative trailing total_tokens 1100, got %d (a preliminary usage frame ended the wait early)", got)
	}
}

// The mirror of the case above: an upstream that puts usage ON the finish frame has
// nothing further to send, so the wait must end there rather than hold the stream to the
// idle timeout. Green both before and after the gating change - it pins that tightening
// the rule to "at or after finish_reason" did not turn the same-frame shape into a stall.
func TestChatStreamWaitForUsageAcceptsUsageOnTheFinishFrame(t *testing.T) {
	finishWithUsage := `data: {"id":"chatcmpl-repro","object":"chat.completion.chunk","created":1,"model":"repro-model",` +
		`"choices":[{"index":0,"delta":{},"finish_reason":"stop"}],` +
		`"usage":{"prompt_tokens":1000,"completion_tokens":100,"total_tokens":1100}}` + "\n\n"
	const idleTimeout = 3 * time.Second
	server := silentParkSSEServer(t, chatChunk("hello", nil)+finishWithUsage)
	defer server.Close()

	ctx := newStreamTestContext()
	ctx.SetValue(schemas.BifrostContextKeyDoesNotSendDoneMarker, true)
	ctx.SetValue(schemas.BifrostContextKeyWaitForUsage, true)
	ctx.SetValue(schemas.BifrostContextKeyStreamIdleTimeout, idleTimeout)

	provider := newStreamTestProvider(server.URL)
	started := time.Now()
	stream, bifrostErr := provider.ChatCompletionStream(ctx, passthroughPostHook, nil, testKey(), basicChatRequest())
	if bifrostErr != nil {
		t.Fatalf("stream setup failed: %v", bifrostErr)
	}
	chunks := collectChunks(t, stream)
	elapsed := time.Since(started)

	final := chunks[len(chunks)-1]
	if final.BifrostChatResponse == nil || final.BifrostChatResponse.Usage == nil {
		t.Fatalf("expected the final chunk to carry usage, got %+v", final)
	}
	if got := final.BifrostChatResponse.Usage.TotalTokens; got != 1100 {
		t.Errorf("expected total_tokens 1100 from the finish frame, got %d", got)
	}
	if elapsed > idleTimeout/3 {
		t.Errorf("stream took %v; usage on the finish frame should end the wait immediately", elapsed)
	}
}

func TestChatStreamWaitForUsageSilentParkEndsOnIdleTimeout(t *testing.T) {
	stop := "stop"
	server := silentParkSSEServer(t, chatChunk("hello", nil)+chatChunk("", &stop))
	defer server.Close()

	const idleTimeout = 300 * time.Millisecond

	ctx := newStreamTestContext()
	ctx.SetValue(schemas.BifrostContextKeyDoesNotSendDoneMarker, true)
	ctx.SetValue(schemas.BifrostContextKeyWaitForUsage, true)
	ctx.SetValue(schemas.BifrostContextKeyStreamIdleTimeout, idleTimeout)

	provider := newStreamTestProvider(server.URL)
	started := time.Now()
	stream, bifrostErr := provider.ChatCompletionStream(ctx, passthroughPostHook, nil, testKey(), basicChatRequest())
	if bifrostErr != nil {
		t.Fatalf("stream setup failed: %v", bifrostErr)
	}

	chunks := collectChunks(t, stream)
	elapsed := time.Since(started)
	if len(chunks) == 0 {
		t.Fatal("expected chunks from a stream that reached finish_reason")
	}
	for i, chunk := range chunks {
		if chunk.BifrostError != nil {
			t.Fatalf("chunk %d unexpectedly carried an error: %+v", i, chunk.BifrostError.Error)
		}
	}
	final := chunks[len(chunks)-1]
	if final.BifrostChatResponse == nil {
		t.Fatalf("expected a synthesized final chat chunk, got %+v", final)
	}
	if len(final.BifrostChatResponse.Choices) == 0 ||
		final.BifrostChatResponse.Choices[0].FinishReason == nil ||
		*final.BifrostChatResponse.Choices[0].FinishReason != stop {
		t.Errorf("expected the final chunk to carry finish_reason %q, got %+v", stop, final.BifrostChatResponse.Choices)
	}
	// The outcome above is identical whether the stream waited or ended at finish_reason,
	// so assert the wait itself. Lower bound only: a Go timer fires after at least its
	// duration, never early, so this cannot flake on a slow machine - it fails only if
	// something other than the idle timer ended a stream that still had usage to wait for.
	// time.Since subtracts on the monotonic clock, so a wall-clock change cannot fool it.
	if elapsed < idleTimeout/2 {
		t.Errorf("stream returned in %v; with wait_for_usage and no usage frame it must wait out the %v idle timeout, not end at finish_reason", elapsed, idleTimeout)
	}
}

// The text-completion loop breaks on the same switch and accumulates usage the same
// way, so wait_for_usage has to reach it too.
func TestTextCompletionStreamOptInWithWaitForUsageKeepsTrailingUsage(t *testing.T) {
	server := heartbeatSSEServer(t, `data: {"id":"cmpl-repro","object":"text_completion","created":1,"model":"repro-model","choices":[{"index":0,"text":"hello","finish_reason":null}]}`+"\n\n"+
		`data: {"id":"cmpl-repro","object":"text_completion","created":1,"model":"repro-model","choices":[{"index":0,"text":"","finish_reason":"stop"}]}`+"\n\n"+
		`data: {"id":"cmpl-repro","object":"text_completion","created":1,"model":"repro-model","choices":[],"usage":{"prompt_tokens":1000,"completion_tokens":100,"total_tokens":1100}}`+"\n\n")
	defer server.Close()

	ctx := newStreamTestContext()
	ctx.SetValue(schemas.BifrostContextKeyDoesNotSendDoneMarker, true)
	ctx.SetValue(schemas.BifrostContextKeyWaitForUsage, true)

	provider := newStreamTestProvider(server.URL)
	request := &schemas.BifrostTextCompletionRequest{
		Provider: schemas.OpenAI,
		Model:    "repro-model",
		Input:    &schemas.TextCompletionInput{PromptStr: schemas.Ptr("hi")},
	}
	stream, bifrostErr := provider.TextCompletionStream(ctx, passthroughPostHook, nil, testKey(), request)
	if bifrostErr != nil {
		t.Fatalf("stream setup failed: %v", bifrostErr)
	}

	chunks := collectChunks(t, stream)
	if len(chunks) == 0 {
		t.Fatal("expected chunks from a stream that reached finish_reason")
	}
	for i, chunk := range chunks {
		if chunk.BifrostError != nil {
			t.Fatalf("chunk %d unexpectedly carried an error: %+v", i, chunk.BifrostError)
		}
	}
	final := chunks[len(chunks)-1]
	if final.BifrostTextCompletionResponse == nil || final.BifrostTextCompletionResponse.Usage == nil {
		t.Fatalf("expected the final text completion chunk to carry the trailing usage, got %+v", final)
	}
	if final.BifrostTextCompletionResponse.Usage.TotalTokens != 1100 {
		t.Errorf("expected total_tokens 1100 from the chunk after finish_reason, got %d", final.BifrostTextCompletionResponse.Usage.TotalTokens)
	}
}

// The synthesized final text chunk names the model the upstream served, like the
// chat path, not the requested id.
func TestTextCompletionStreamFinalChunkCarriesServedModel(t *testing.T) {
	server := heartbeatSSEServer(t, `data: {"id":"cmpl-repro","object":"text_completion","created":1,"model":"served-model","choices":[{"index":0,"text":"hello","finish_reason":null}]}`+"\n\n"+
		`data: {"id":"cmpl-repro","object":"text_completion","created":1,"model":"served-model","choices":[{"index":0,"text":"","finish_reason":"stop"}]}`+"\n\n"+
		`data: {"id":"cmpl-repro","object":"text_completion","created":1,"model":"served-model","choices":[],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`+"\n\n"+
		"data: [DONE]\n\n")
	defer server.Close()

	provider := newStreamTestProvider(server.URL)
	request := &schemas.BifrostTextCompletionRequest{
		Provider: schemas.OpenAI,
		Model:    "requested-model",
		Input:    &schemas.TextCompletionInput{PromptStr: schemas.Ptr("hi")},
	}
	stream, bifrostErr := provider.TextCompletionStream(newStreamTestContext(), passthroughPostHook, nil, testKey(), request)
	if bifrostErr != nil {
		t.Fatalf("stream setup failed: %v", bifrostErr)
	}

	chunks := collectChunks(t, stream)
	if len(chunks) == 0 {
		t.Fatal("expected chunks from a completed stream")
	}
	final := chunks[len(chunks)-1]
	if final.BifrostTextCompletionResponse == nil || final.BifrostTextCompletionResponse.Usage == nil {
		t.Fatalf("expected the final text completion chunk to carry usage, got %+v", final)
	}
	if got := final.BifrostTextCompletionResponse.Model; got != "served-model" {
		t.Errorf("final chunk model = %q, want the upstream's %q", got, "served-model")
	}
}

// The text-completion stream falls back to the requested id when the upstream never names a model.
func TestTextCompletionStreamFinalChunkFallsBackToRequestedModel(t *testing.T) {
	server := heartbeatSSEServer(t, `data: {"id":"cmpl-repro","object":"text_completion","created":1,"choices":[{"index":0,"text":"hello","finish_reason":"stop"}]}`+"\n\n"+
		`data: {"id":"cmpl-repro","object":"text_completion","created":1,"choices":[],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`+"\n\n"+
		"data: [DONE]\n\n")
	defer server.Close()

	provider := newStreamTestProvider(server.URL)
	request := &schemas.BifrostTextCompletionRequest{
		Provider: schemas.OpenAI,
		Model:    "requested-model",
		Input:    &schemas.TextCompletionInput{PromptStr: schemas.Ptr("hi")},
	}
	stream, bifrostErr := provider.TextCompletionStream(newStreamTestContext(), passthroughPostHook, nil, testKey(), request)
	if bifrostErr != nil {
		t.Fatalf("stream setup failed: %v", bifrostErr)
	}

	chunks := collectChunks(t, stream)
	if len(chunks) == 0 {
		t.Fatal("expected chunks from a completed stream")
	}
	final := chunks[len(chunks)-1]
	if final.BifrostTextCompletionResponse == nil {
		t.Fatalf("expected a final text completion chunk, got %+v", final)
	}
	if got := final.BifrostTextCompletionResponse.Model; got != "requested-model" {
		t.Errorf("final chunk model = %q, want the requested %q", got, "requested-model")
	}
}

// The text-completion loop terminates on the same switch, so the opt-in has to
// reach it too.
func TestTextCompletionStreamHeartbeatAfterFinishReasonEndsOnOptIn(t *testing.T) {
	server := heartbeatSSEServer(t, `data: {"id":"cmpl-repro","object":"text_completion","created":1,"model":"repro-model","choices":[{"index":0,"text":"hello","finish_reason":null}]}`+"\n\n"+
		`data: {"id":"cmpl-repro","object":"text_completion","created":1,"model":"repro-model","choices":[{"index":0,"text":"","finish_reason":"stop"}]}`+"\n\n")
	defer server.Close()

	ctx := newStreamTestContext()
	ctx.SetValue(schemas.BifrostContextKeyDoesNotSendDoneMarker, true)

	provider := newStreamTestProvider(server.URL)
	request := &schemas.BifrostTextCompletionRequest{
		Provider: schemas.OpenAI,
		Model:    "repro-model",
		Input:    &schemas.TextCompletionInput{PromptStr: schemas.Ptr("hi")},
	}
	stream, bifrostErr := provider.TextCompletionStream(ctx, passthroughPostHook, nil, testKey(), request)
	if bifrostErr != nil {
		t.Fatalf("stream setup failed: %v", bifrostErr)
	}

	chunks := collectChunks(t, stream)
	if len(chunks) == 0 {
		t.Fatal("expected chunks from a stream that reached finish_reason")
	}
	for i, chunk := range chunks {
		if chunk.BifrostError != nil {
			t.Fatalf("chunk %d unexpectedly carried an error: %+v", i, chunk.BifrostError)
		}
	}
	if chunks[len(chunks)-1].BifrostTextCompletionResponse == nil {
		t.Fatalf("expected a synthesized final text completion chunk, got %+v", chunks[len(chunks)-1])
	}
}

func TestTextCompletionStreamTruncated(t *testing.T) {
	server := truncatingSSEServer(t, `data: {"id":"cmpl-repro","object":"text_completion","created":1,"model":"repro-model","choices":[{"index":0,"text":"partial"}]}`+"\n\n")
	defer server.Close()

	provider := newStreamTestProvider(server.URL)
	request := &schemas.BifrostTextCompletionRequest{
		Provider: schemas.OpenAI,
		Model:    "repro-model",
		Input:    &schemas.TextCompletionInput{PromptStr: schemas.Ptr("hi")},
	}
	stream, bifrostErr := provider.TextCompletionStream(newStreamTestContext(), passthroughPostHook, nil, testKey(), request)
	if bifrostErr != nil {
		t.Fatalf("stream setup failed: %v", bifrostErr)
	}

	chunks := collectChunks(t, stream)
	if len(chunks) == 0 {
		t.Fatal("expected at least the error chunk")
	}
	final := chunks[len(chunks)-1]
	assertTruncationError(t, final.BifrostError)
	if final.BifrostTextCompletionResponse != nil {
		t.Error("no synthetic text completion chunk may be emitted for a truncated stream")
	}
}

// A terminal error may arrive without EOF. Processing it longer than the idle
// window must not leave deferred response cleanup draining a parked body forever.
func TestResponsesStreamTerminalErrorClosesParkedBody(t *testing.T) {
	for _, operation := range []string{"create", "retrieve"} {
		for _, event := range []string{
			`{"type":"error","message":"terminal failure","code":"server_error"}`,
			`{"type":"response.failed","response":{"error":{"message":"terminal failure","code":"server_error"}}}`,
		} {
			t.Run(operation+"/"+event, func(t *testing.T) {
				release := make(chan struct{})
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprintf(w, "data: %s\n\n", event)
					w.(http.Flusher).Flush()
					select {
					case <-r.Context().Done():
					case <-release:
					}
				}))
				defer server.Close()
				defer close(release) // also unblock the upstream if the regression returns
				ctx := newStreamTestContext()
				ctx.SetValue(schemas.BifrostContextKeyStreamIdleTimeout, 100*time.Millisecond)
				hook := func(ctx *schemas.BifrostContext, resp *schemas.BifrostResponse, err *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
					time.Sleep(300 * time.Millisecond)
					return resp, err
				}
				provider := newStreamTestProvider(server.URL)
				var stream chan *schemas.BifrostStreamChunk
				var setupErr *schemas.BifrostError
				if operation == "retrieve" {
					stream, setupErr = provider.ResponsesRetrieveStream(ctx, hook, nil, testKey(), &schemas.BifrostResponsesRetrieveRequest{
						Provider: schemas.OpenAI, ResponseID: "resp_repro",
					})
				} else {
					stream, setupErr = provider.ResponsesStream(ctx, hook, nil, testKey(), &schemas.BifrostResponsesRequest{
						Provider: schemas.OpenAI, Model: "repro-model",
						Input: []schemas.ResponsesMessage{{Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage), Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser), Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hi")}}},
					})
				}
				if setupErr != nil {
					t.Fatalf("stream setup: %v", setupErr)
				}
				timer := time.NewTimer(5 * time.Second)
				defer timer.Stop()
				errorCount := 0
				for {
					select {
					case chunk, ok := <-stream:
						if !ok {
							if errorCount != 1 {
								t.Fatalf("got %d terminal errors, want 1", errorCount)
							}
							return
						}
						if chunk.BifrostError != nil {
							errorCount++
							if chunk.BifrostError.Error == nil || chunk.BifrostError.Error.Message != "terminal failure" {
								t.Errorf("provider error was replaced: %+v", chunk.BifrostError)
							}
						}
					case <-timer.C:
						t.Fatal("terminal error stream did not close while upstream body remained open")
					}
				}
			})
		}
	}
}

func BenchmarkResponsesStreamTerminalError(b *testing.B) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"type\":\"error\",\"message\":\"terminal failure\"}\n\n")
	}))
	defer server.Close()
	provider := newStreamTestProvider(server.URL)
	key := testKey()
	request := &schemas.BifrostResponsesRequest{Provider: schemas.OpenAI, Model: "repro-model",
		Input: []schemas.ResponsesMessage{{Type: schemas.Ptr(schemas.ResponsesMessageTypeMessage), Role: schemas.Ptr(schemas.ResponsesInputMessageRoleUser), Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hi")}}},
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		stream, err := provider.ResponsesStream(newStreamTestContext(), passthroughPostHook, nil, key, request)
		if err != nil {
			b.Fatal(err)
		}
		for range stream {
		}
	}
}

// The Responses loop returns as soon as a terminal event arrives, so a stream
// that ends without one previously closed the channel silently — indistinguishable
// to the client from a stream that simply stopped emitting events.
func TestResponsesStreamTruncatedBeforeCompleted(t *testing.T) {
	server := truncatingSSEServer(t, "event: response.output_text.delta\n"+
		`data: {"type":"response.output_text.delta","sequence_number":1,"delta":"partial"}`+"\n\n")
	defer server.Close()

	provider := newStreamTestProvider(server.URL)
	request := &schemas.BifrostResponsesRequest{
		Provider: schemas.OpenAI,
		Model:    "repro-model",
		Input: []schemas.ResponsesMessage{{
			Type:    schemas.Ptr(schemas.ResponsesMessageTypeMessage),
			Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
			Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hi")},
		}},
	}
	stream, bifrostErr := provider.ResponsesStream(newStreamTestContext(), passthroughPostHook, nil, testKey(), request)
	if bifrostErr != nil {
		t.Fatalf("stream setup failed: %v", bifrostErr)
	}

	chunks := collectChunks(t, stream)
	if len(chunks) == 0 {
		t.Fatal("expected at least the error chunk")
	}
	assertTruncationError(t, chunks[len(chunks)-1].BifrostError)
}

// A background response goes on when the stream that created it breaks. The error that ends the
// stream reports the response, so job accounting charges the whole response once instead of the
// partial usage the stream saw. A stream that is not a background response, or whose response
// nothing settles, reports none and keeps the error it had.
func TestResponsesStreamBackgroundRunSurvivesTruncation(t *testing.T) {
	servers := map[bool]string{}
	for _, background := range []bool{true, false} {
		server := truncatingSSEServer(t, "event: response.created\n"+
			fmt.Sprintf(`data: {"type":"response.created","sequence_number":0,"response":{"id":"resp_bg","object":"response","created_at":1,"status":"queued","background":%t,"model":"repro-model","output":[]}}`, background)+"\n\n"+
			"event: response.output_text.delta\n"+
			`data: {"type":"response.output_text.delta","sequence_number":1,"delta":"partial"}`+"\n\n")
		defer server.Close()
		servers[background] = server.URL
	}

	request := func(background bool) *schemas.BifrostResponsesRequest {
		return &schemas.BifrostResponsesRequest{
			Provider: schemas.OpenAI,
			Model:    "repro-model",
			Input: []schemas.ResponsesMessage{{
				Type:    schemas.Ptr(schemas.ResponsesMessageTypeMessage),
				Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
				Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hi")},
			}},
			Params: &schemas.ResponsesParameters{Background: schemas.Ptr(background)},
		}
	}
	lastErrorFor := func(background, settles bool, req *schemas.BifrostResponsesRequest, raw bool) *schemas.BifrostError {
		ctx := newStreamTestContext()
		if settles {
			ctx.SetValue(schemas.BifrostContextKeyJobAccounting, true)
		}
		if raw {
			ctx.SetValue(schemas.BifrostContextKeyUseRawRequestBody, true)
		}
		stream, bifrostErr := newStreamTestProvider(servers[background]).ResponsesStream(ctx, passthroughPostHook, nil, testKey(), req)
		if bifrostErr != nil {
			t.Fatalf("stream setup failed: %v", bifrostErr)
		}
		chunks := collectChunks(t, stream)
		if len(chunks) == 0 {
			t.Fatal("expected at least the error chunk")
		}
		return chunks[len(chunks)-1].BifrostError
	}
	lastError := func(background, settles bool) *schemas.BifrostError {
		return lastErrorFor(background, settles, request(background), false)
	}

	err := lastError(true, true)
	assertTruncationError(t, err)
	run := err.ExtraFields.ProviderJob
	if run == nil {
		t.Fatal("the error that ends a background stream must report the run it started")
	}
	if run.ID != "resp_bg" || run.Status != "queued" || !run.Created || run.Terminal || run.PollPath != "/v1/responses/resp_bg" {
		t.Errorf("unexpected run: %+v", run)
	}
	if err.ExtraFields.BilledUsage != nil {
		t.Errorf("the partial usage is not billed; the run is: %+v", err.ExtraFields.BilledUsage)
	}

	if run := lastError(false, true).ExtraFields.ProviderJob; run != nil {
		t.Errorf("a stream that is not a background run reports none: %+v", run)
	}
	if run := lastError(true, false).ExtraFields.ProviderJob; run != nil {
		t.Errorf("without job accounting nothing would settle the run, so none is reported: %+v", run)
	}

	// A raw body sets background with no Params; the run is still reported.
	raw := &schemas.BifrostResponsesRequest{Provider: schemas.OpenAI, Model: "repro-model",
		RawRequestBody: []byte(`{"model":"repro-model","input":"hi","stream":true,"background":true}`)}
	if run := lastErrorFor(true, true, raw, true).ExtraFields.ProviderJob; run == nil || run.ID != "resp_bg" {
		t.Errorf("a raw-body background stream must report its run: %+v", run)
	}
}

// A Responses body that ends on [DONE] without a terminal event is a clean
// close, not a truncation. While a converted chat stream on the context holds
// text it has not written, the handler sends one last chunk through the
// post-hooks so that text can go out; otherwise it adds nothing.
func TestResponsesStreamCleanDoneSendsHeldOutput(t *testing.T) {
	body := `data: {"type":"response.created","sequence_number":0,"response":{"id":"r1","object":"response","created_at":1,"model":"repro-model","status":"in_progress"}}

` + `data: {"type":"response.output_text.delta","sequence_number":1,"item_id":"msg_1","output_index":0,"content_index":0,"delta":"Hello"}

` + "data: [DONE]\n\n"
	request := &schemas.BifrostResponsesRequest{
		Provider: schemas.OpenAI,
		Model:    "repro-model",
		Input: []schemas.ResponsesMessage{{
			Type:    schemas.Ptr(schemas.ResponsesMessageTypeMessage),
			Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
			Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hi")},
		}},
	}
	for _, holds := range []bool{true, false} {
		t.Run(map[bool]string{true: "holding text", false: "holding nothing"}[holds], func(t *testing.T) {
			server := completeSSEServer(t, body)
			defer server.Close()
			// Stands in for the chat converter: it holds the delta's text.
			hook := func(ctx *schemas.BifrostContext, resp *schemas.BifrostResponse, err *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
				if holds && resp != nil && resp.ResponsesStreamResponse != nil && resp.ResponsesStreamResponse.Delta != nil && *resp.ResponsesStreamResponse.Delta == "Hello" {
					providerUtils.SetStreamHoldsOutput(ctx, true)
				}
				return resp, err
			}
			ctx := newStreamTestContext()
			stream, bifrostErr := newStreamTestProvider(server.URL).ResponsesStream(ctx, hook, nil, testKey(), request)
			if bifrostErr != nil {
				t.Fatalf("stream setup failed: %v", bifrostErr)
			}
			chunks := collectChunks(t, stream)
			for _, chunk := range chunks {
				if chunk.BifrostError != nil {
					t.Fatalf("a [DONE] close must not be reported as an error: %+v", chunk.BifrostError.Error)
				}
			}
			if !holds {
				if len(chunks) != 2 {
					t.Fatalf("a stream holding nothing must get no extra chunk, got %d chunks", len(chunks))
				}
				return
			}
			if len(chunks) != 3 {
				t.Fatalf("expected the two events plus one closing chunk, got %d chunks", len(chunks))
			}
			last := chunks[2].BifrostResponsesStreamResponse
			if last == nil || last.Type != schemas.ResponsesStreamResponseTypeOutputTextDelta || last.Delta != nil {
				t.Fatalf("closing chunk = %+v, want an empty output_text delta", last)
			}
			if ended, _ := ctx.Value(schemas.BifrostContextKeyStreamEndIndicator).(bool); !ended {
				t.Fatal("the closing chunk must be the stream's final chunk")
			}
		})
	}
}

// Azure/OpenAI Responses can accept a request with HTTP 200, emit lifecycle
// events, and then report a semantic failure in a terminal SSE event. The
// transport status is already committed, so the shared decoder must preserve
// the nested provider details in the semantic error event.
func TestResponsesStreamAzureStyleErrorEvent(t *testing.T) {
	server := completeSSEServer(t,
		`data: {"type":"response.created","sequence_number":0,"response":{"id":"r1","object":"response","created_at":1,"model":"repro-model","status":"in_progress"}}

`+
			`data: {"type":"error","sequence_number":1,"error":{"type":"too_many_requests","code":"no_capacity","message":"The service is temporarily unable to process this request."}}

`)
	defer server.Close()

	provider := newStreamTestProvider(server.URL)
	request := &schemas.BifrostResponsesRequest{
		Provider: schemas.OpenAI,
		Model:    "repro-model",
		Input: []schemas.ResponsesMessage{{
			Type:    schemas.Ptr(schemas.ResponsesMessageTypeMessage),
			Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
			Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hi")},
		}},
	}
	stream, bifrostErr := provider.ResponsesStream(newStreamTestContext(), passthroughPostHook, nil, testKey(), request)
	if bifrostErr != nil {
		t.Fatalf("stream setup failed: %v", bifrostErr)
	}

	var got *schemas.BifrostError
	for _, chunk := range collectChunks(t, stream) {
		if chunk.BifrostError != nil {
			got = chunk.BifrostError
			break
		}
	}
	if got == nil || got.Error == nil {
		t.Fatalf("expected an in-band Azure error chunk, got nil")
	}
	if got.Error.Type == nil || *got.Error.Type != "too_many_requests" {
		t.Fatalf("error type = %#v, want too_many_requests", got.Error.Type)
	}
	if got.Error.Code == nil || *got.Error.Code != "no_capacity" {
		t.Fatalf("error code = %#v, want no_capacity", got.Error.Code)
	}
	if got.Error.Message == "" {
		t.Fatal("expected non-empty Azure stream error message")
	}
}

// chatChunkNullDeltaFinish reproduces the terminal-chunk shape some OpenAI-compatible
// upstreams send: "delta" is null (or absent) alongside "finish_reason", rather than
// an empty object. ToBifrostResponsesStreamResponse must not discard finish_reason
// just because delta is nil, or the Responses->Chat-Completions fallback below never
// produces a Completed event and the stream closes with no usage/stop_reason at all.
func chatChunkNullDeltaFinish(finishReason string) string {
	return `data: {"id":"chatcmpl-repro","object":"chat.completion.chunk","created":1,"model":"repro-model",` +
		`"choices":[{"index":0,"delta":null,"finish_reason":"` + finishReason + `"}],` +
		`"usage":{"prompt_tokens":5,"completion_tokens":2,"total_tokens":7}}` + "\n\n"
}

// A Responses request that falls back to Chat Completions (because the custom
// provider config disables native Responses but allows Chat Completions) must still
// produce a completed Responses stream event with usage/stop_reason, even when the
// upstream's terminal chunk carries "delta":null alongside "finish_reason".
func TestResponsesStreamFallbackNullDeltaFinishStillCompletes(t *testing.T) {
	server := completeSSEServer(t, chatChunk("hello", nil)+chatChunkNullDeltaFinish("stop")+"data: [DONE]\n\n")
	defer server.Close()

	provider := NewOpenAIProvider(&schemas.ProviderConfig{
		NetworkConfig: schemas.NetworkConfig{BaseURL: server.URL},
		CustomProviderConfig: &schemas.CustomProviderConfig{
			AllowedRequests: &schemas.AllowedRequests{
				ChatCompletionStream: true,
				ResponsesStream:      false,
			},
		},
	}, testNoopLogger{})

	request := &schemas.BifrostResponsesRequest{
		Provider: schemas.OpenAI,
		Model:    "repro-model",
		Input: []schemas.ResponsesMessage{{
			Type:    schemas.Ptr(schemas.ResponsesMessageTypeMessage),
			Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
			Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hi")},
		}},
	}
	stream, bifrostErr := provider.ResponsesStream(newStreamTestContext(), passthroughPostHook, nil, testKey(), request)
	if bifrostErr != nil {
		t.Fatalf("stream setup failed: %v", bifrostErr)
	}

	var completed *schemas.BifrostResponsesStreamResponse
	for _, chunk := range collectChunks(t, stream) {
		if chunk.BifrostError != nil {
			t.Fatalf("unexpected error chunk: %+v", chunk.BifrostError)
		}
		if chunk.BifrostResponsesStreamResponse != nil && chunk.BifrostResponsesStreamResponse.Type == schemas.ResponsesStreamResponseTypeCompleted {
			completed = chunk.BifrostResponsesStreamResponse
		}
	}

	if completed == nil {
		t.Fatal("expected a completed Responses stream event; stream closed silently instead")
	}
	if completed.Response == nil || completed.Response.Usage == nil {
		t.Fatal("expected completed event to carry usage")
	}
	if completed.Response.StopReason == nil || *completed.Response.StopReason != "stop" {
		t.Fatalf("expected stop_reason stop, got %+v", completed.Response.StopReason)
	}
}

// A non-EOF read error is already a reported failure. The truncation guard that
// follows the read loop must not fire a second time for the same dead stream, or
// the client sees two errors for one request and the retryable 502 synthesized by
// SendStreamTruncatedError muddies which failure the retry logic reacted to. The
// handler signals "already reported" by latching BifrostContextKeyStreamEndIndicator.

// failingSSEDataReader yields queued data lines and then a non-EOF error,
// reproducing an upstream whose SSE framing breaks mid-body (what bufio.Scanner
// surfaces when a line exceeds its ceiling). It deliberately implements
// SSEStreamTerminator returning false, so the post-loop truncation guard is live -
// that is precisely the condition under which a handler that forgets to latch the
// end indicator emits a duplicate.
type failingSSEDataReader struct {
	lines [][]byte
	err   error
}

func (r *failingSSEDataReader) ReadDataLine() ([]byte, error) {
	if len(r.lines) == 0 {
		return nil, r.err
	}
	line := r.lines[0]
	r.lines = r.lines[1:]
	return line, nil
}

func (r *failingSSEDataReader) SawDoneMarker() bool { return false }

// contextWithFailingSSEReader injects a reader that replays lines then fails.
// BifrostContextKeySSEReaderFactory is the same seam enterprise uses to swap in a
// streaming reader, so this drives the real handler loop rather than a stub of it.
func contextWithFailingSSEReader(lines ...string) *schemas.BifrostContext {
	ctx := newStreamTestContext()
	payloads := make([][]byte, 0, len(lines))
	for _, line := range lines {
		payloads = append(payloads, []byte(line))
	}
	ctx.SetValue(schemas.BifrostContextKeySSEReaderFactory, &providerUtils.SSEReaderFactory{
		NewDataReader: func(io.Reader) providerUtils.SSEDataReader {
			return &failingSSEDataReader{
				lines: payloads,
				err:   errors.New("sse framing error"),
			}
		},
	})
	return ctx
}

// assertSingleReadError checks the stream carried exactly one error, and that it
// is the read error rather than the synthesized truncation 502.
func assertSingleReadError(t *testing.T, chunks []*schemas.BifrostStreamChunk) {
	t.Helper()
	var errored []*schemas.BifrostError
	for _, chunk := range chunks {
		if chunk.BifrostError != nil {
			errored = append(errored, chunk.BifrostError)
		}
	}
	if len(errored) != 1 {
		for i, err := range errored {
			t.Logf("error %d: %+v", i, err.Error)
		}
		t.Fatalf("expected exactly one error for one dead stream, got %d", len(errored))
	}
	if errored[0].Error == nil {
		t.Fatal("error chunk carried no error field")
	}
	if errored[0].Error.Message == schemas.ErrProviderStreamTruncated {
		t.Error("expected the read error to be reported, not the synthesized truncation error")
	}
}

const openAIPartialImageEvent = `{"type":"image_generation.partial_image","b64_json":"aGk=","partial_image_index":0,"sequence_number":1}`

const openAIPartialImageEditEvent = `{"type":"image_edit.partial_image","b64_json":"aGk=","partial_image_index":0,"sequence_number":1}`

func TestImageGenerationStreamReadErrorReportsOnce(t *testing.T) {
	server := completeSSEServer(t, "data: "+openAIPartialImageEvent+"\n\n")
	defer server.Close()

	provider := newStreamTestProvider(server.URL)
	request := &schemas.BifrostImageGenerationRequest{
		Provider: schemas.OpenAI,
		Model:    "repro-model",
		Input:    &schemas.ImageGenerationInput{Prompt: "a cat"},
	}
	stream, bifrostErr := provider.ImageGenerationStream(
		contextWithFailingSSEReader(openAIPartialImageEvent), passthroughPostHook, nil, testKey(), request)
	if bifrostErr != nil {
		t.Fatalf("stream setup failed: %v", bifrostErr)
	}

	assertSingleReadError(t, collectChunks(t, stream))
}

func TestImageEditStreamReadErrorReportsOnce(t *testing.T) {
	server := completeSSEServer(t, "data: "+openAIPartialImageEditEvent+"\n\n")
	defer server.Close()

	provider := newStreamTestProvider(server.URL)
	request := &schemas.BifrostImageEditRequest{
		Provider: schemas.OpenAI,
		Model:    "repro-model",
		Input: &schemas.ImageEditInput{
			Prompt: "make it blue",
			Images: []schemas.ImageInput{{Image: []byte("fake-png-bytes")}},
		},
	}
	stream, bifrostErr := provider.ImageEditStream(
		contextWithFailingSSEReader(openAIPartialImageEditEvent), passthroughPostHook, nil, testKey(), request)
	if bifrostErr != nil {
		t.Fatalf("stream setup failed: %v", bifrostErr)
	}

	assertSingleReadError(t, collectChunks(t, stream))
}

// silentParkSSEServer writes body and then holds the connection open without
// sending another byte until the client goes away: no [DONE], no heartbeat
// comments, no close. This is the one parked-upstream shape neither the
// post-finish comment rule nor custom_provider_config.does_not_send_done_marker
// reaches, so stream_idle_timeout_in_seconds is the only thing that can end it.
func silentParkSSEServer(t *testing.T, body string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, ok := w.(http.Flusher)
		if !ok {
			return
		}
		if _, err := w.Write([]byte(body)); err != nil {
			return
		}
		flusher.Flush()
		<-r.Context().Done()
	}))
}

// https://github.com/maximhq/bifrost/issues/7108: an upstream that omits [DONE] and
// parks silently after finish_reason has already delivered a complete response, so
// the idle timeout that finally unblocks the read must end the stream cleanly with
// the buffered finish_reason. Surfacing it as a read error tells the client a
// response it has fully received failed.
func TestChatStreamSilentParkAfterFinishReasonEndsCleanlyOnIdleTimeout(t *testing.T) {
	stop := "stop"
	server := silentParkSSEServer(t, chatChunk("hello", nil)+chatChunk("", &stop))
	defer server.Close()

	ctx := newStreamTestContext()
	ctx.SetValue(schemas.BifrostContextKeyStreamIdleTimeout, 300*time.Millisecond)

	provider := newStreamTestProvider(server.URL)
	stream, bifrostErr := provider.ChatCompletionStream(ctx, passthroughPostHook, nil, testKey(), basicChatRequest())
	if bifrostErr != nil {
		t.Fatalf("stream setup failed: %v", bifrostErr)
	}

	chunks := collectChunks(t, stream)
	if len(chunks) == 0 {
		t.Fatal("expected chunks from a stream that reached finish_reason")
	}
	for i, chunk := range chunks {
		if chunk.BifrostError != nil {
			t.Fatalf("chunk %d unexpectedly carried an error: %+v", i, chunk.BifrostError.Error)
		}
	}
	final := chunks[len(chunks)-1]
	if final.BifrostChatResponse == nil {
		t.Fatalf("expected a synthesized final chat chunk, got %+v", final)
	}
	if len(final.BifrostChatResponse.Choices) == 0 ||
		final.BifrostChatResponse.Choices[0].FinishReason == nil ||
		*final.BifrostChatResponse.Choices[0].FinishReason != stop {
		t.Errorf("expected the final chunk to carry finish_reason %q, got %+v", stop, final.BifrostChatResponse.Choices)
	}
}

// The text-completion loop handles the idle-timeout read error on the same switch.
func TestTextCompletionStreamSilentParkAfterFinishReasonEndsCleanlyOnIdleTimeout(t *testing.T) {
	server := silentParkSSEServer(t, `data: {"id":"cmpl-repro","object":"text_completion","created":1,"model":"repro-model","choices":[{"index":0,"text":"hello","finish_reason":null}]}`+"\n\n"+
		`data: {"id":"cmpl-repro","object":"text_completion","created":1,"model":"repro-model","choices":[{"index":0,"text":"","finish_reason":"stop"}]}`+"\n\n")
	defer server.Close()

	ctx := newStreamTestContext()
	ctx.SetValue(schemas.BifrostContextKeyStreamIdleTimeout, 300*time.Millisecond)

	provider := newStreamTestProvider(server.URL)
	request := &schemas.BifrostTextCompletionRequest{
		Provider: schemas.OpenAI,
		Model:    "repro-model",
		Input:    &schemas.TextCompletionInput{PromptStr: schemas.Ptr("hi")},
	}
	stream, bifrostErr := provider.TextCompletionStream(ctx, passthroughPostHook, nil, testKey(), request)
	if bifrostErr != nil {
		t.Fatalf("stream setup failed: %v", bifrostErr)
	}

	chunks := collectChunks(t, stream)
	if len(chunks) == 0 {
		t.Fatal("expected chunks from a stream that reached finish_reason")
	}
	for i, chunk := range chunks {
		if chunk.BifrostError != nil {
			t.Fatalf("chunk %d unexpectedly carried an error: %+v", i, chunk.BifrostError.Error)
		}
	}
	final := chunks[len(chunks)-1]
	if final.BifrostTextCompletionResponse == nil {
		t.Fatalf("expected a synthesized final text completion chunk, got %+v", final)
	}
	if len(final.BifrostTextCompletionResponse.Choices) == 0 ||
		final.BifrostTextCompletionResponse.Choices[0].FinishReason == nil ||
		*final.BifrostTextCompletionResponse.Choices[0].FinishReason != "stop" {
		t.Errorf("expected the final chunk to carry finish_reason \"stop\", got %+v", final.BifrostTextCompletionResponse.Choices)
	}
}

// The Responses-to-Chat fallback reaches the same loop through ResponsesStream with native
// Responses disabled. There the terminal signal is the pending completed event synthesized
// from finish_reason, not finishReason itself, so the idle-timeout branch has to honour it
// too or the parked stream is reported as an error and the completed event is never flushed.
func TestResponsesStreamFallbackSilentParkAfterFinishReasonEndsCleanlyOnIdleTimeout(t *testing.T) {
	server := silentParkSSEServer(t, chatChunk("hello", nil)+chatChunkNullDeltaFinish("stop"))
	defer server.Close()

	provider := NewOpenAIProvider(&schemas.ProviderConfig{
		NetworkConfig: schemas.NetworkConfig{BaseURL: server.URL},
		CustomProviderConfig: &schemas.CustomProviderConfig{
			AllowedRequests: &schemas.AllowedRequests{
				ChatCompletionStream: true,
				ResponsesStream:      false,
			},
		},
	}, testNoopLogger{})

	ctx := newStreamTestContext()
	ctx.SetValue(schemas.BifrostContextKeyStreamIdleTimeout, 300*time.Millisecond)

	request := &schemas.BifrostResponsesRequest{
		Provider: schemas.OpenAI,
		Model:    "repro-model",
		Input: []schemas.ResponsesMessage{{
			Type:    schemas.Ptr(schemas.ResponsesMessageTypeMessage),
			Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
			Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hi")},
		}},
	}
	stream, bifrostErr := provider.ResponsesStream(ctx, passthroughPostHook, nil, testKey(), request)
	if bifrostErr != nil {
		t.Fatalf("stream setup failed: %v", bifrostErr)
	}

	var completed *schemas.BifrostResponsesStreamResponse
	for i, chunk := range collectChunks(t, stream) {
		if chunk.BifrostError != nil {
			t.Fatalf("chunk %d unexpectedly carried an error: %+v", i, chunk.BifrostError.Error)
		}
		if chunk.BifrostResponsesStreamResponse != nil && chunk.BifrostResponsesStreamResponse.Type == schemas.ResponsesStreamResponseTypeCompleted {
			completed = chunk.BifrostResponsesStreamResponse
		}
	}
	if completed == nil {
		t.Fatal("expected a completed Responses stream event from a parked fallback stream")
	}
	if completed.Response == nil || completed.Response.StopReason == nil || *completed.Response.StopReason != "stop" {
		t.Fatalf("expected stop_reason stop on the completed event, got %+v", completed.Response)
	}
}

// Raw-response capture must be independent of semantic chunk forwarding.
//
// The OpenAI chat streaming loop only attaches ExtraFields.RawResponse inside the
// branch that forwards a semantic chunk. Some documented, perfectly normal frame
// shapes never enter that branch and so their bytes would be discarded before the
// framework's accumulator (which reconstructs raw_response purely by concatenating
// chunk.RawResponse) could ever see them:
//
//   - finish-only delta {} with finish_reason set
//   - usage-only  choices: [] with the authoritative token counts
//
// OpenAI documents the last two explicitly: with stream_options.include_usage the
// usage arrives on a final chunk whose choices array is empty, preceded by a chunk
// whose delta is {} and which carries finish_reason.
// https://developers.openai.com/api/reference/resources/chat/subresources/completions/streaming-events
//
// Losing them contradicts the documented raw_response contract ("the exact response
// body received from the provider") and specifically hides the provider's own
// billing numbers from audit, even though Bifrost reads and bills from them.
// See https://github.com/maximhq/bifrost/issues/7144.

// rawCaptureStreamProvider is newStreamTestProvider with raw-response capture on.
func rawCaptureStreamProvider(baseURL string) *OpenAIProvider {
	return NewOpenAIProvider(&schemas.ProviderConfig{
		NetworkConfig:       schemas.NetworkConfig{BaseURL: baseURL},
		SendBackRawResponse: true,
	}, testNoopLogger{})
}

// reconstructRawResponse mirrors what framework/streaming reconstructs for logging
// and plugins: sort the chunks by ChunkIndex and concatenate their RawResponse with
// a blank line between them. Asserting here keeps the test inside core while still
// pinning exactly the string the framework would persist.
func reconstructRawResponse(t *testing.T, chunks []*schemas.BifrostStreamChunk) string {
	t.Helper()
	type indexedRaw struct {
		index int
		raw   string
	}
	var raws []indexedRaw
	for _, chunk := range chunks {
		if chunk.BifrostChatResponse == nil {
			continue
		}
		raw := chunk.BifrostChatResponse.ExtraFields.RawResponse
		if raw == nil {
			continue
		}
		raws = append(raws, indexedRaw{
			index: chunk.BifrostChatResponse.ExtraFields.ChunkIndex,
			raw:   fmt.Sprintf("%v", raw),
		})
	}
	sort.SliceStable(raws, func(i, j int) bool { return raws[i].index < raws[j].index })
	parts := make([]string, 0, len(raws))
	for _, r := range raws {
		parts = append(parts, r.raw)
	}
	return strings.Join(parts, "\n\n")
}

// fullShapeSSEBody is the frame sequence from issue #7144: role-only, content,
// finish-only, usage-only, [DONE].
const (
	rawRoleOnlyFrame   = `{"id":"chatcmpl-repro","object":"chat.completion.chunk","created":1,"model":"repro-model","choices":[{"index":0,"delta":{"role":"assistant","content":""},"finish_reason":null}],"usage":null}`
	rawContentFrame    = `{"id":"chatcmpl-repro","object":"chat.completion.chunk","created":1,"model":"repro-model","choices":[{"index":0,"delta":{"content":"hello"},"finish_reason":null}],"usage":null}`
	rawFinishOnlyFrame = `{"id":"chatcmpl-repro","object":"chat.completion.chunk","created":1,"model":"repro-model","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":null}`
	rawUsageOnlyFrame  = `{"id":"chatcmpl-repro","object":"chat.completion.chunk","created":1,"model":"repro-model","choices":[],"usage":{"prompt_tokens":1000,"completion_tokens":100,"total_tokens":1100}}`
)

func fullShapeSSEBody() string {
	return "data: " + rawRoleOnlyFrame + "\n\n" +
		"data: " + rawContentFrame + "\n\n" +
		"data: " + rawFinishOnlyFrame + "\n\n" +
		"data: " + rawUsageOnlyFrame + "\n\n" +
		"data: [DONE]\n\n"
}

// The usage-only frame carries the provider's authoritative token counts. Bifrost
// reads them (the normalized usage below proves it) and bills from them, so
// dropping their bytes leaves an audit trail that cannot be reconciled against the
// invoice.
func TestChatStreamRawResponseKeepsUsageOnlyFrame(t *testing.T) {
	server := completeSSEServer(t, fullShapeSSEBody())
	defer server.Close()

	provider := rawCaptureStreamProvider(server.URL)
	stream, bifrostErr := provider.ChatCompletionStream(newStreamTestContext(), passthroughPostHook, nil, testKey(), basicChatRequest())
	if bifrostErr != nil {
		t.Fatalf("stream setup failed: %v", bifrostErr)
	}
	chunks := collectChunks(t, stream)

	// Guard: the usage really was read, so this is a raw-capture gap and not a
	// parsing failure that would make the assertion below trivially true.
	var total int
	for _, chunk := range chunks {
		if chunk.BifrostChatResponse != nil && chunk.BifrostChatResponse.Usage != nil {
			total = chunk.BifrostChatResponse.Usage.TotalTokens
		}
	}
	if total != 1100 {
		t.Fatalf("expected normalized total_tokens 1100 (proving the usage frame was read), got %d", total)
	}

	raw := reconstructRawResponse(t, chunks)
	if !strings.Contains(raw, rawUsageOnlyFrame) {
		t.Errorf("captured raw response is missing the usage-only frame.\nwant to contain:\n%s\ngot:\n%s", rawUsageOnlyFrame, raw)
	}
}

// A chunk whose delta is {} and which carries finish_reason is how OpenAI ends a
// completion. It never reaches the content-forwarding branch, so its bytes vanish.
func TestChatStreamRawResponseKeepsFinishOnlyFrame(t *testing.T) {
	server := completeSSEServer(t, fullShapeSSEBody())
	defer server.Close()

	provider := rawCaptureStreamProvider(server.URL)
	stream, bifrostErr := provider.ChatCompletionStream(newStreamTestContext(), passthroughPostHook, nil, testKey(), basicChatRequest())
	if bifrostErr != nil {
		t.Fatalf("stream setup failed: %v", bifrostErr)
	}

	raw := reconstructRawResponse(t, collectChunks(t, stream))
	if !strings.Contains(raw, rawFinishOnlyFrame) {
		t.Errorf("captured raw response is missing the finish-only frame.\nwant to contain:\n%s\ngot:\n%s", rawFinishOnlyFrame, raw)
	}
}

// The opening role-only frame arrives before the content frames. Keeping it in this
// ordering assertion prevents raw-response capture from silently moving it to the
// final synthetic chunk.
func TestChatStreamRawResponseKeepsEveryFrameInUpstreamOrder(t *testing.T) {
	server := completeSSEServer(t, fullShapeSSEBody())
	defer server.Close()

	provider := rawCaptureStreamProvider(server.URL)
	stream, bifrostErr := provider.ChatCompletionStream(newStreamTestContext(), passthroughPostHook, nil, testKey(), basicChatRequest())
	if bifrostErr != nil {
		t.Fatalf("stream setup failed: %v", bifrostErr)
	}

	raw := reconstructRawResponse(t, collectChunks(t, stream))

	want := []struct {
		name  string
		frame string
	}{
		{"role-only", rawRoleOnlyFrame},
		{"content", rawContentFrame},
		{"finish-only", rawFinishOnlyFrame},
		{"usage-only", rawUsageOnlyFrame},
	}
	prev := -1
	for _, w := range want {
		// Order alone is not enough: strings.Index reports only the first match, so a
		// frame emitted twice still reads as correctly ordered. Exactly-once is the
		// other half of the contract this path claims - the drain resets the queue
		// after every forwarded chunk precisely so a frame cannot be replayed.
		if n := strings.Count(raw, w.frame); n != 1 {
			t.Errorf("%s frame appears %d times in the captured raw response; expected exactly 1", w.name, n)
		}
		at := strings.Index(raw, w.frame)
		if at < 0 {
			t.Errorf("captured raw response is missing the %s frame:\n%s", w.name, w.frame)
			continue
		}
		if at <= prev {
			t.Errorf("%s frame is out of upstream order (found at %d, previous frame at %d)", w.name, at, prev)
		}
		prev = at
	}
	if t.Failed() {
		t.Logf("reconstructed raw response was:\n%s", raw)
	}
}

// The chunk-forwarding predicate checks Content, Reasoning, ReasoningDetails,
// Audio and ToolCalls - but not Refusal or Annotations, both of which are fields
// on ChatStreamResponseChoiceDelta. A frame carrying only one of those is
// therefore dropped outright: the client never receives it, and because
// framework/streaming assembles ChatAssistantMessage.Refusal (chat.go:298) and
// .Annotations (chat.go:356) purely from forwarded chunk deltas, the accumulated
// message loses them too. That assembly code is unreachable for every
// OpenAI-compatible provider until the predicate lets these chunks through.
//
// OpenAI documents delta.refusal as "The refusal message generated by the model":
// https://developers.openai.com/api/reference/resources/chat/subresources/completions/streaming-events
// Annotations are Bifrost's delta field for streamed URL citations.

const (
	rawRefusalFrame    = `{"id":"chatcmpl-repro","object":"chat.completion.chunk","created":1,"model":"repro-model","choices":[{"index":0,"delta":{"refusal":"I cannot help with that."},"finish_reason":null}],"usage":null}`
	rawAnnotationFrame = `{"id":"chatcmpl-repro","object":"chat.completion.chunk","created":1,"model":"repro-model","choices":[{"index":0,"delta":{"annotations":[{"type":"url_citation","url_citation":{"start_index":0,"end_index":5,"title":"Example","url":"https://example.com"}}]},"finish_reason":null}],"usage":null}`
)

// collectChatDeltas returns the deltas of every forwarded chat chunk, which is
// exactly what a streaming client sees and what the framework accumulates from.
func collectChatDeltas(chunks []*schemas.BifrostStreamChunk) []*schemas.ChatStreamResponseChoiceDelta {
	var deltas []*schemas.ChatStreamResponseChoiceDelta
	for _, chunk := range chunks {
		if chunk.BifrostChatResponse == nil || len(chunk.BifrostChatResponse.Choices) == 0 {
			continue
		}
		choice := chunk.BifrostChatResponse.Choices[0]
		if choice.ChatStreamResponseChoice != nil && choice.ChatStreamResponseChoice.Delta != nil {
			deltas = append(deltas, choice.ChatStreamResponseChoice.Delta)
		}
	}
	return deltas
}

// OpenAI begins many streams with role:"assistant" and empty content. Strict
// clients use that delta to assign the role of the accumulated message, so it must
// reach the client even though it carries no text.
func TestChatStreamForwardsRoleOnlyDelta(t *testing.T) {
	server := completeSSEServer(t, fullShapeSSEBody())
	defer server.Close()

	provider := newStreamTestProvider(server.URL)
	stream, bifrostErr := provider.ChatCompletionStream(newStreamTestContext(), passthroughPostHook, nil, testKey(), basicChatRequest())
	if bifrostErr != nil {
		t.Fatalf("stream setup failed: %v", bifrostErr)
	}

	deltas := collectChatDeltas(collectChunks(t, stream))
	if len(deltas) < 2 {
		t.Fatalf("expected role and content deltas, got %d", len(deltas))
	}
	if deltas[0].Role == nil || *deltas[0].Role != "assistant" {
		t.Fatalf("expected first delta role assistant, got %+v", deltas[0].Role)
	}
	if deltas[0].Content == nil || *deltas[0].Content != "" {
		t.Fatalf("expected empty content on first delta, got %+v", deltas[0].Content)
	}
	if deltas[1].Content == nil || *deltas[1].Content != "hello" {
		t.Fatalf("expected content delta after role, got %+v", deltas[1].Content)
	}
}

// A refusal is the model's answer. Dropping it hands the client an empty stream
// that looks like a successful, content-free completion.
func TestChatStreamForwardsRefusalOnlyDelta(t *testing.T) {
	body := "data: " + rawRefusalFrame + "\n\n" +
		"data: " + rawFinishOnlyFrame + "\n\n" +
		"data: [DONE]\n\n"
	server := completeSSEServer(t, body)
	defer server.Close()

	provider := newStreamTestProvider(server.URL)
	stream, bifrostErr := provider.ChatCompletionStream(newStreamTestContext(), passthroughPostHook, nil, testKey(), basicChatRequest())
	if bifrostErr != nil {
		t.Fatalf("stream setup failed: %v", bifrostErr)
	}

	for _, delta := range collectChatDeltas(collectChunks(t, stream)) {
		if delta.Refusal != nil && *delta.Refusal == "I cannot help with that." {
			return
		}
	}
	t.Error("the refusal-only chunk was never forwarded; the client sees an empty completion and the accumulated message has no refusal")
}

// Streamed URL citations travel on delta.annotations. Dropping them silently
// strips every source from a web-search answer.
func TestChatStreamForwardsAnnotationOnlyDelta(t *testing.T) {
	body := "data: " + rawAnnotationFrame + "\n\n" +
		"data: " + rawFinishOnlyFrame + "\n\n" +
		"data: [DONE]\n\n"
	server := completeSSEServer(t, body)
	defer server.Close()

	provider := newStreamTestProvider(server.URL)
	stream, bifrostErr := provider.ChatCompletionStream(newStreamTestContext(), passthroughPostHook, nil, testKey(), basicChatRequest())
	if bifrostErr != nil {
		t.Fatalf("stream setup failed: %v", bifrostErr)
	}

	for _, delta := range collectChatDeltas(collectChunks(t, stream)) {
		for _, a := range delta.Annotations {
			if a.URLCitation.URL != nil && *a.URLCitation.URL == "https://example.com" {
				return
			}
		}
	}
	t.Error("the annotation-only chunk was never forwarded; streamed citations are lost")
}

// OpenRouter streams a generated image as its own delta.images frame.
func TestChatStreamForwardsImageOnlyDelta(t *testing.T) {
	const imageURL = "data:image/png;base64,iVBORw0KGgo="
	rawImageFrame := `{"id":"gen-repro","object":"chat.completion.chunk","created":1,"model":"repro-model","choices":[{"index":0,"delta":{"images":[{"type":"image_url","image_url":{"url":"` + imageURL + `"}}]},"finish_reason":null}],"usage":null}`
	body := "data: " + rawImageFrame + "\n\n" +
		"data: " + rawFinishOnlyFrame + "\n\n" +
		"data: [DONE]\n\n"
	server := completeSSEServer(t, body)
	defer server.Close()

	provider := newStreamTestProvider(server.URL)
	stream, bifrostErr := provider.ChatCompletionStream(newStreamTestContext(), passthroughPostHook, nil, testKey(), basicChatRequest())
	if bifrostErr != nil {
		t.Fatalf("stream setup failed: %v", bifrostErr)
	}

	for _, delta := range collectChatDeltas(collectChunks(t, stream)) {
		encoded, err := schemas.Marshal(delta)
		if err != nil {
			t.Fatalf("encode delta: %v", err)
		}
		if strings.Contains(string(encoded), `"images":[{"type":"image_url","image_url":{"url":"`+imageURL+`"}}]`) {
			return
		}
	}
	t.Error("the image-only chunk was never forwarded; the generated image is lost")
}

// The fallback ingress owes the same contract as the direct chat path: every frame
// the provider sent, exactly once, in order. It broke that contract in BOTH
// directions.
//
// Too many: one upstream chat frame spreads into several Responses events and each
// was stamped with the same jsonData, so framework/streaming/responses.go:1039
// concatenated a single frame N times.
//
// Too few: a usage-only frame has choices: [], and
// ToBifrostResponsesStreamResponse returns nil for that (core/schemas/mux.go:1710),
// so the spread loop body never runs and the frame is dropped outright - #7144's
// own omission, surviving on the second ingress.
//
// Counting occurrences rather than merely capping them is what catches the second
// case: an earlier version of this test asserted only "not more than once" and was
// blind to a frame that was missing entirely.
func TestResponsesFallbackRawResponseKeepsEveryFrameExactlyOnce(t *testing.T) {
	server := completeSSEServer(t, fullShapeSSEBody())
	defer server.Close()

	provider := NewOpenAIProvider(&schemas.ProviderConfig{
		NetworkConfig:       schemas.NetworkConfig{BaseURL: server.URL},
		SendBackRawResponse: true,
		CustomProviderConfig: &schemas.CustomProviderConfig{
			AllowedRequests: &schemas.AllowedRequests{
				ChatCompletionStream: true,
				ResponsesStream:      false,
			},
		},
	}, testNoopLogger{})

	request := &schemas.BifrostResponsesRequest{
		Provider: schemas.OpenAI,
		Model:    "repro-model",
		Input: []schemas.ResponsesMessage{{
			Type:    schemas.Ptr(schemas.ResponsesMessageTypeMessage),
			Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
			Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hi")},
		}},
	}
	stream, bifrostErr := provider.ResponsesStream(newStreamTestContext(), passthroughPostHook, nil, testKey(), request)
	if bifrostErr != nil {
		t.Fatalf("stream setup failed: %v", bifrostErr)
	}

	var raws []string
	for _, chunk := range collectChunks(t, stream) {
		if chunk.BifrostResponsesStreamResponse == nil {
			continue
		}
		if raw := chunk.BifrostResponsesStreamResponse.ExtraFields.RawResponse; raw != nil {
			raws = append(raws, fmt.Sprintf("%v", raw))
		}
	}
	joined := strings.Join(raws, "\n\n")

	prev := -1
	for _, w := range []struct {
		name  string
		frame string
	}{
		{"role-only", rawRoleOnlyFrame},
		{"content", rawContentFrame},
		{"finish-only", rawFinishOnlyFrame},
		{"usage-only", rawUsageOnlyFrame},
	} {
		if n := strings.Count(joined, w.frame); n != 1 {
			t.Errorf("%s frame appears %d times in the captured raw response; expected exactly 1", w.name, n)
		}
		// Exactly-once says nothing about sequence, so assert order here too, exactly as
		// the direct chat path does. On this fixture every drain happens to carry a single
		// frame, so ordering is enforced structurally and no production change can make
		// this particular assertion fail today. It guards the case where pendingRawFrames
		// actually batches - which it does as soon as several non-forwarding frames arrive
		// back to back (see TestChatStreamRawCaptureIsBoundedByBytes, which queues
		// hundreds) - because a drain that emitted a batch out of order would go unnoticed
		// by the exactly-once check above.
		at := strings.Index(joined, w.frame)
		if at < 0 {
			continue // the count assertion above already reported the miss
		}
		if at <= prev {
			t.Errorf("%s frame is out of upstream order (found at %d, previous frame at %d)", w.name, at, prev)
		}
		prev = at
	}
	if t.Failed() {
		t.Logf("captured raw response was:\n%s", joined)
	}
}

// TestResponsesFallbackRawRidesWithItsText verifies a chat frame carrying text is attached to the Responses delta that
// streams that text, never to an earlier lifecycle event of its expansion, and follows a change to that delta.
func TestResponsesFallbackRawRidesWithItsText(t *testing.T) {
	server := completeSSEServer(t, fullShapeSSEBody())
	defer server.Close()

	provider := NewOpenAIProvider(&schemas.ProviderConfig{
		NetworkConfig:       schemas.NetworkConfig{BaseURL: server.URL},
		SendBackRawResponse: true,
		CustomProviderConfig: &schemas.CustomProviderConfig{
			AllowedRequests: &schemas.AllowedRequests{ChatCompletionStream: true, ResponsesStream: false},
		},
	}, testNoopLogger{})
	request := &schemas.BifrostResponsesRequest{
		Provider: schemas.OpenAI,
		Model:    "repro-model",
		Input: []schemas.ResponsesMessage{{
			Type:    schemas.Ptr(schemas.ResponsesMessageTypeMessage),
			Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
			Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hi")},
		}},
	}
	stream, bifrostErr := provider.ResponsesStream(newStreamTestContext(), passthroughPostHook, nil, testKey(), request)
	if bifrostErr != nil {
		t.Fatalf("stream setup failed: %v", bifrostErr)
	}

	var carrier *schemas.BifrostResponsesStreamResponse
	for _, chunk := range collectChunks(t, stream) {
		event := chunk.BifrostResponsesStreamResponse
		if event == nil {
			continue
		}
		if raw, _ := event.ExtraFields.RawResponse.(string); strings.Contains(raw, rawContentFrame) {
			carrier = event
		}
	}
	if carrier == nil {
		t.Fatal("no event carried the content frame")
	}
	if carrier.Type != schemas.ResponsesStreamResponseTypeOutputTextDelta || carrier.Delta == nil || *carrier.Delta != "hello" {
		t.Fatalf("content frame rides on %s (delta %v), want the output_text.delta streaming its text", carrier.Type, carrier.Delta)
	}

	redacted := *carrier
	redacted.Delta = schemas.Ptr("[REDACTED]")
	synced, err := schemas.SyncRawResponseText(carrier.ExtraFields.RawResponse, carrier.ExtraFields.RawResponseFormat, carrier, &redacted)
	if err != nil {
		t.Fatalf("raw payload did not follow the delta: %v", err)
	}
	if strings.Contains(synced.(string), `"content":"hello"`) || !strings.Contains(synced.(string), `"content":"[REDACTED]"`) {
		t.Fatalf("raw payload after sync = %s", synced)
	}
}

// Raw capture queues every frame that produces no client chunk, and nothing drains
// that queue until a chunk is actually forwarded. An upstream that streams only
// such frames therefore grows it for the life of the connection - and because every
// frame read resets the idle-timeout reader, that connection stays alive
// indefinitely. Before the byte ceiling this was an unbounded allocation driven
// entirely by the upstream.
//
// The bound has to hold without damaging the stream: usage, content and the
// terminal chunk must all still be correct, because a ceiling that corrupts the
// response is worse than the growth it prevents.
func TestChatStreamRawCaptureIsBoundedByBytes(t *testing.T) {
	// Padding rides in system_fingerprint: a real OpenAI chunk field that the
	// forwarding predicate ignores, so each frame is large, parses cleanly, and
	// still produces no client chunk.
	pad := strings.Repeat("p", 3500)
	var body strings.Builder
	const padFrames = 400 // ~1.4 MiB, comfortably past the 1 MiB ceiling
	for i := 0; i < padFrames; i++ {
		body.WriteString(`data: {"id":"chatcmpl-repro","object":"chat.completion.chunk","created":1,"model":"repro-model","system_fingerprint":"` + pad +
			`","choices":[{"index":0,"delta":{},"finish_reason":null}],"usage":null}` + "\n\n")
	}
	body.WriteString("data: " + rawContentFrame + "\n\n")
	body.WriteString("data: " + rawFinishOnlyFrame + "\n\n")
	body.WriteString("data: " + rawUsageOnlyFrame + "\n\n")
	body.WriteString("data: [DONE]\n\n")

	server := completeSSEServer(t, body.String())
	defer server.Close()

	provider := rawCaptureStreamProvider(server.URL)
	stream, bifrostErr := provider.ChatCompletionStream(newStreamTestContext(), passthroughPostHook, nil, testKey(), basicChatRequest())
	if bifrostErr != nil {
		t.Fatalf("stream setup failed: %v", bifrostErr)
	}
	chunks := collectChunks(t, stream)

	var capturedBytes, total int
	var sawContent bool
	for _, chunk := range chunks {
		if chunk.BifrostError != nil {
			t.Fatalf("unexpected error chunk: %+v", chunk.BifrostError)
		}
		if chunk.BifrostChatResponse == nil {
			continue
		}
		if raw := chunk.BifrostChatResponse.ExtraFields.RawResponse; raw != nil {
			capturedBytes += len(fmt.Sprintf("%v", raw))
		}
		if chunk.BifrostChatResponse.Usage != nil {
			total = chunk.BifrostChatResponse.Usage.TotalTokens
		}
		for _, delta := range collectChatDeltas([]*schemas.BifrostStreamChunk{chunk}) {
			if delta.Content != nil && *delta.Content == "hello" {
				sawContent = true
			}
		}
	}

	// The ceiling must not cost correctness.
	if total != 1100 {
		t.Errorf("expected normalized total_tokens 1100, got %d", total)
	}
	if !sawContent {
		t.Error("expected the content chunk to still be forwarded")
	}

	// 1 MiB ceiling, plus one frame of slack for the frame that crosses it.
	const limit = (1 << 20) + (8 << 10)
	if capturedBytes > limit {
		t.Errorf("captured raw response is %d bytes, above the %d byte ceiling; an upstream streaming non-forwarding frames can grow this without bound", capturedBytes, limit)
	}
}

// Responses stream events in the OpenAI wire shape, ending with a completed response.
const (
	rawResponsesCreatedEvent   = `{"type":"response.created","sequence_number":0,"response":{"id":"resp_1","object":"response","status":"in_progress","output":[]}}`
	rawResponsesItemAdded      = `{"type":"response.output_item.added","sequence_number":1,"output_index":0,"item":{"id":"msg_1","type":"message","status":"in_progress","role":"assistant","content":[]}}`
	rawResponsesTextDelta      = `{"type":"response.output_text.delta","sequence_number":2,"item_id":"msg_1","output_index":0,"content_index":0,"delta":"hello"}`
	rawResponsesTextDone       = `{"type":"response.output_text.done","sequence_number":3,"item_id":"msg_1","output_index":0,"content_index":0,"text":"hello"}`
	rawResponsesCompletedEvent = `{"type":"response.completed","sequence_number":4,"response":{"id":"resp_1","object":"response","status":"completed","output":[{"id":"msg_1","type":"message","status":"completed","role":"assistant","content":[{"type":"output_text","text":"hello","annotations":[]}]}]}}`
)

// TestStreamRawResponseDeclaresOpenAIFormat verifies every chunk that carries a raw payload also declares the
// OpenAI wire shape of that payload, so plugins can keep it consistent when they change normalized text.
func TestStreamRawResponseDeclaresOpenAIFormat(t *testing.T) {
	assertDeclared := func(t *testing.T, chunks []*schemas.BifrostStreamChunk, want schemas.RawResponseFormat) {
		t.Helper()
		withRaw := 0
		for _, chunk := range chunks {
			var extra *schemas.BifrostResponseExtraFields
			switch {
			case chunk.BifrostChatResponse != nil:
				extra = &chunk.BifrostChatResponse.ExtraFields
			case chunk.BifrostTextCompletionResponse != nil:
				extra = &chunk.BifrostTextCompletionResponse.ExtraFields
			case chunk.BifrostResponsesStreamResponse != nil:
				extra = &chunk.BifrostResponsesStreamResponse.ExtraFields
			default:
				continue
			}
			if extra.RawResponse == nil {
				continue
			}
			withRaw++
			if extra.RawResponseFormat != want {
				t.Errorf("chunk %d carries raw %v with format %q, want %q", extra.ChunkIndex, extra.RawResponse, extra.RawResponseFormat, want)
			}
		}
		if withRaw == 0 {
			t.Fatal("no chunk carried a raw response; the assertion would be vacuous")
		}
	}

	t.Run("chat", func(t *testing.T) {
		server := completeSSEServer(t, fullShapeSSEBody())
		defer server.Close()
		stream, bifrostErr := rawCaptureStreamProvider(server.URL).ChatCompletionStream(newStreamTestContext(), passthroughPostHook, nil, testKey(), basicChatRequest())
		if bifrostErr != nil {
			t.Fatalf("stream setup failed: %v", bifrostErr)
		}
		assertDeclared(t, collectChunks(t, stream), schemas.RawResponseFormatOpenAIChatCompletionChunk)
	})

	t.Run("text completion", func(t *testing.T) {
		server := completeSSEServer(t, `data: {"id":"cmpl-1","object":"text_completion","created":1,"model":"m","choices":[{"index":0,"text":"hello","finish_reason":null}]}`+"\n\n"+"data: [DONE]\n\n")
		defer server.Close()
		request := &schemas.BifrostTextCompletionRequest{Provider: schemas.OpenAI, Model: "m", Input: &schemas.TextCompletionInput{PromptStr: schemas.Ptr("hi")}}
		stream, bifrostErr := rawCaptureStreamProvider(server.URL).TextCompletionStream(newStreamTestContext(), passthroughPostHook, nil, testKey(), request)
		if bifrostErr != nil {
			t.Fatalf("stream setup failed: %v", bifrostErr)
		}
		assertDeclared(t, collectChunks(t, stream), schemas.RawResponseFormatOpenAITextCompletionChunk)
	})

	t.Run("responses", func(t *testing.T) {
		body := ""
		for _, event := range []string{rawResponsesCreatedEvent, rawResponsesItemAdded, rawResponsesTextDelta, rawResponsesTextDone, rawResponsesCompletedEvent} {
			body += "data: " + event + "\n\n"
		}
		server := completeSSEServer(t, body)
		defer server.Close()
		request := &schemas.BifrostResponsesRequest{
			Provider: schemas.OpenAI,
			Model:    "m",
			Input: []schemas.ResponsesMessage{{
				Type:    schemas.Ptr(schemas.ResponsesMessageTypeMessage),
				Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
				Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hi")},
			}},
		}
		stream, bifrostErr := rawCaptureStreamProvider(server.URL).ResponsesStream(newStreamTestContext(), passthroughPostHook, nil, testKey(), request)
		if bifrostErr != nil {
			t.Fatalf("stream setup failed: %v", bifrostErr)
		}
		assertDeclared(t, collectChunks(t, stream), schemas.RawResponseFormatOpenAIResponsesStreamEvent)
	})
}

// TestChatStreamRawResponseFollowsNormalizedTextChanges runs the raw synchronizer over the chunks this handler
// really produces (role, content, and the finish+usage bundle on the terminal chunk). It mirrors what a plugin
// that holds text back does: the content chunk's text is emptied and released on the terminal chunk, and the
// reconstructed raw response must carry the text exactly once, in the finish frame.
func TestChatStreamRawResponseFollowsNormalizedTextChanges(t *testing.T) {
	server := completeSSEServer(t, fullShapeSSEBody())
	defer server.Close()
	stream, bifrostErr := rawCaptureStreamProvider(server.URL).ChatCompletionStream(newStreamTestContext(), passthroughPostHook, nil, testKey(), basicChatRequest())
	if bifrostErr != nil {
		t.Fatalf("stream setup failed: %v", bifrostErr)
	}
	chunks := collectChunks(t, stream)

	var contentChunk, terminalChunk *schemas.BifrostChatResponse
	for _, chunk := range chunks {
		response := chunk.BifrostChatResponse
		if response == nil || len(response.Choices) == 0 || response.Choices[0].ChatStreamResponseChoice == nil {
			continue
		}
		if delta := response.Choices[0].Delta; delta != nil && delta.Content != nil && *delta.Content == "hello" {
			contentChunk = response
		}
		if response.Choices[0].FinishReason != nil {
			terminalChunk = response
		}
	}
	if contentChunk == nil || terminalChunk == nil {
		t.Fatalf("expected a content chunk and a terminal chunk, got content=%v terminal=%v", contentChunk != nil, terminalChunk != nil)
	}

	sync := func(before *schemas.BifrostChatResponse, mutate func(*schemas.BifrostChatResponse)) {
		t.Helper()
		after := *before
		after.Choices = []schemas.BifrostResponseChoice{before.Choices[0]}
		streamChoice := *before.Choices[0].ChatStreamResponseChoice
		delta := schemas.ChatStreamResponseChoiceDelta{}
		if before.Choices[0].Delta != nil {
			delta = *before.Choices[0].Delta
		}
		streamChoice.Delta = &delta
		after.Choices[0].ChatStreamResponseChoice = &streamChoice
		mutate(&after)
		synced, err := schemas.SyncRawResponseText(before.ExtraFields.RawResponse, before.ExtraFields.RawResponseFormat, before, &after)
		if err != nil {
			t.Fatalf("raw synchronization failed: %v", err)
		}
		before.ExtraFields.RawResponse = synced
	}
	sync(contentChunk, func(after *schemas.BifrostChatResponse) { after.Choices[0].Delta.Content = schemas.Ptr("") })
	sync(terminalChunk, func(after *schemas.BifrostChatResponse) { after.Choices[0].Delta.Content = schemas.Ptr("hello") })

	raw := reconstructRawResponse(t, chunks)
	if strings.Count(raw, `"content":"hello"`) != 1 {
		t.Fatalf("expected the text exactly once in the raw response, got:\n%s", raw)
	}
	if !strings.Contains(raw, `"delta":{"content":"hello"},"finish_reason":"stop"`) {
		t.Errorf("expected the text in the finish frame, got:\n%s", raw)
	}
	if !strings.Contains(raw, rawUsageOnlyFrame) || !strings.Contains(raw, rawRoleOnlyFrame) {
		t.Errorf("frames the synchronizer did not need to touch must stay byte-identical, got:\n%s", raw)
	}
}

// panicOnResponsePostHook panics on every chunk that carries a response, the way a
// buggy converter or plugin hook on the provider goroutine does, and passes errors.
func panicOnResponsePostHook(_ *schemas.BifrostContext, resp *schemas.BifrostResponse, err *schemas.BifrostError) (*schemas.BifrostResponse, *schemas.BifrostError) {
	if resp != nil {
		var chunk *schemas.BifrostChatResponse
		_ = chunk.ID // nil dereference: a runtime.Error panic
	}
	return resp, err
}

// TestStreamPanicOnProviderGoroutineEndsWithErrorChunk pins that a panic on the
// provider's streaming goroutine is recovered there: nothing above that goroutine can
// catch it, so without its own recover it ends the process. The client must get one
// terminal error chunk and then a closed stream, never a silently truncated one.
func TestStreamPanicOnProviderGoroutineEndsWithErrorChunk(t *testing.T) {
	stop := "stop"
	cases := map[string]struct {
		body string
		open func(p *OpenAIProvider) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError)
	}{
		"chat": {
			body: chatChunk("hello", nil) + chatChunk("", &stop) + "data: [DONE]\n\n",
			open: func(p *OpenAIProvider) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
				return p.ChatCompletionStream(newStreamTestContext(), panicOnResponsePostHook, nil, testKey(), basicChatRequest())
			},
		},
		"responses": {
			body: "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"sequence_number\":1,\"item_id\":\"m1\",\"output_index\":0,\"content_index\":0,\"delta\":\"hello\"}\n\n" +
				"event: response.completed\ndata: {\"type\":\"response.completed\",\"sequence_number\":2,\"response\":{\"id\":\"r1\",\"object\":\"response\",\"created_at\":1,\"status\":\"completed\",\"output\":[]}}\n\n",
			open: func(p *OpenAIProvider) (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
				return p.ResponsesStream(newStreamTestContext(), panicOnResponsePostHook, nil, testKey(), &schemas.BifrostResponsesRequest{
					Provider: schemas.OpenAI,
					Model:    "repro-model",
					Input: []schemas.ResponsesMessage{{
						Role:    schemas.Ptr(schemas.ResponsesInputMessageRoleUser),
						Content: &schemas.ResponsesMessageContent{ContentStr: schemas.Ptr("hi")},
					}},
				})
			},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			server := completeSSEServer(t, tc.body)
			defer server.Close()

			stream, bifrostErr := tc.open(newStreamTestProvider(server.URL))
			if bifrostErr != nil {
				t.Fatalf("stream setup failed: %v", bifrostErr)
			}
			chunks := collectChunks(t, stream)
			if len(chunks) != 1 {
				t.Fatalf("got %d chunks, want exactly the terminal error chunk", len(chunks))
			}
			got := chunks[0].BifrostError
			if got == nil || got.Error == nil {
				t.Fatalf("terminal chunk carries no error: %+v", chunks[0])
			}
			if got.Error.Message != providerUtils.ErrStreamPanicMessage {
				t.Errorf("error message = %q, want %q", got.Error.Message, providerUtils.ErrStreamPanicMessage)
			}
			if got.StatusCode == nil || *got.StatusCode != 500 {
				t.Errorf("status = %v, want 500", got.StatusCode)
			}
		})
	}
}

// openAIConnCounter tracks dialed and closed upstream TCP sockets, matching
// the connCounter / countedConn pattern in core/providers/utils/streampoison_test.go.
type openAIConnCounter struct {
	mu     sync.Mutex
	dialed int
	closed int
}

func (c *openAIConnCounter) open() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.dialed - c.closed
}

func (c *openAIConnCounter) totalDialed() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.dialed
}

type openAICountedConn struct {
	net.Conn
	counter *openAIConnCounter
	once    sync.Once
}

func (c *openAICountedConn) Close() error {
	c.once.Do(func() {
		c.counter.mu.Lock()
		c.counter.closed++
		c.counter.mu.Unlock()
	})
	return c.Conn.Close()
}

func newOpenAITestStreamingClient(maxConnsPerHost int) (*fasthttp.Client, *openAIConnCounter) {
	base := &fasthttp.Client{
		ReadTimeout:         30 * time.Second,
		WriteTimeout:        30 * time.Second,
		MaxConnsPerHost:     maxConnsPerHost,
		MaxIdleConnDuration: 30 * time.Second,
		MaxConnWaitTimeout:  30 * time.Second,
		MaxConnDuration:     300 * time.Second,
		ConnPoolStrategy:    fasthttp.FIFO,
	}
	base = providerUtils.ConfigureDialer(base, true)

	counter := &openAIConnCounter{}
	inner := base.Dial
	base.Dial = func(addr string) (net.Conn, error) {
		conn, err := inner(addr)
		if err != nil {
			return nil, err
		}
		counter.mu.Lock()
		counter.dialed++
		counter.mu.Unlock()
		return &openAICountedConn{Conn: conn, counter: counter}, nil
	}
	return providerUtils.BuildStreamingClient(base), counter
}

// TestOpenAIStreamingSequentialConnectionReuse verifies that sequential chunked
// SSE streams ending with "data: [DONE]\n\n" drain the trailing 0-length chunk
// terminator and reuse a single pooled keep-alive connection across both
// HandleOpenAIChatCompletionStreaming and HandleOpenAITextCompletionStreaming.
func TestOpenAIStreamingSequentialConnectionReuse(t *testing.T) {
	const iterations = 15

	t.Run("HandleOpenAIChatCompletionStreaming", func(t *testing.T) {
		var reqCount atomic.Int32
		release := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := reqCount.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Cache-Control", "no-cache")
			w.WriteHeader(http.StatusOK)
			flusher, ok := w.(http.Flusher)
			if !ok {
				t.Error("ResponseWriter does not implement http.Flusher")
				return
			}
			flusher.Flush()

			stop := "stop"
			frames := []string{
				chatChunk(fmt.Sprintf("turn-%d", n), nil),
				chatChunk("", &stop),
				chatUsageOnlyChunk,
				"data: [DONE]\n\n",
			}
			for _, f := range frames {
				if _, err := io.WriteString(w, f); err != nil {
					return
				}
				flusher.Flush()
			}
			// Delay returning briefly after flushing [DONE] so the terminating 0-length
			// chunk lands in a separate socket read after ReadDataLine stops on [DONE].
			select {
			case <-release:
			case <-r.Context().Done():
			case <-time.After(3 * time.Millisecond):
			}
		}))
		t.Cleanup(srv.Close)
		t.Cleanup(func() { close(release) })

		client, counter := newOpenAITestStreamingClient(8)
		auth := BearerAuthHeader(testKey())

		for i := 1; i <= iterations; i++ {
			ctx := newStreamTestContext()
			stream, bifrostErr := HandleOpenAIChatCompletionStreaming(
				ctx, client, srv.URL, basicChatRequest(), auth, nil, 30,
				false, false, schemas.OpenAI, passthroughPostHook,
				nil, nil, nil, nil, nil, nil, testNoopLogger{}, nil,
			)
			if bifrostErr != nil {
				t.Fatalf("iteration %d setup failed: %v", i, bifrostErr)
			}
			chunks := collectChunks(t, stream)
			var got strings.Builder
			sawUsage := false
			for idx, c := range chunks {
				if c.BifrostError != nil {
					t.Fatalf("iteration %d chunk %d error: %+v", i, idx, c.BifrostError)
				}
				if c.BifrostChatResponse == nil {
					continue
				}
				for _, choice := range c.BifrostChatResponse.Choices {
					if choice.ChatStreamResponseChoice != nil && choice.Delta != nil && choice.Delta.Content != nil {
						got.WriteString(*choice.Delta.Content)
					}
				}
				if c.BifrostChatResponse.Usage != nil && c.BifrostChatResponse.Usage.TotalTokens == 1100 {
					sawUsage = true
				}
			}
			want := fmt.Sprintf("turn-%d", i)
			if got.String() != want {
				t.Fatalf("iteration %d content = %q, want %q", i, got.String(), want)
			}
			if !sawUsage {
				t.Fatalf("iteration %d missing expected usage chunk", i)
			}
		}

		if got := reqCount.Load(); got != iterations {
			t.Fatalf("server received %d requests, want %d", got, iterations)
		}
		if got := counter.totalDialed(); got != 1 {
			t.Fatalf("totalDialed = %d across %d sequential chat streams, want 1", got, iterations)
		}
		if got := counter.open(); got != 1 {
			t.Fatalf("open pooled connections = %d, want 1", got)
		}
	})

	t.Run("HandleOpenAITextCompletionStreaming", func(t *testing.T) {
		var reqCount atomic.Int32
		release := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := reqCount.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Cache-Control", "no-cache")
			w.WriteHeader(http.StatusOK)
			flusher, ok := w.(http.Flusher)
			if !ok {
				t.Error("ResponseWriter does not implement http.Flusher")
				return
			}
			flusher.Flush()

			frames := []string{
				fmt.Sprintf(`data: {"id":"cmpl-%d","object":"text_completion","created":1,"model":"repro-model","choices":[{"index":0,"text":"turn-%d","finish_reason":null}]}`+"\n\n", n, n),
				fmt.Sprintf(`data: {"id":"cmpl-%d","object":"text_completion","created":1,"model":"repro-model","choices":[{"index":0,"text":"","finish_reason":"stop"}]}`+"\n\n", n),
				fmt.Sprintf(`data: {"id":"cmpl-%d","object":"text_completion","created":1,"model":"repro-model","choices":[],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`+"\n\n", n),
				"data: [DONE]\n\n",
			}
			for _, f := range frames {
				if _, err := io.WriteString(w, f); err != nil {
					return
				}
				flusher.Flush()
			}
			// Delay returning briefly after flushing [DONE] so the terminating 0-length
			// chunk lands in a separate socket read after ReadDataLine stops on [DONE],
			// ensuring this subtest fails on base rather than riding a coalesced read.
			select {
			case <-release:
			case <-r.Context().Done():
			case <-time.After(3 * time.Millisecond):
			}
		}))
		t.Cleanup(srv.Close)
		t.Cleanup(func() { close(release) })

		client, counter := newOpenAITestStreamingClient(8)
		auth := BearerAuthHeader(testKey())
		req := &schemas.BifrostTextCompletionRequest{
			Provider: schemas.OpenAI,
			Model:    "repro-model",
			Input:    &schemas.TextCompletionInput{PromptStr: schemas.Ptr("hi")},
		}

		for i := 1; i <= iterations; i++ {
			ctx := newStreamTestContext()
			stream, bifrostErr := HandleOpenAITextCompletionStreaming(
				ctx, client, srv.URL, req, auth, nil, 30,
				false, false, schemas.OpenAI, nil, passthroughPostHook,
				nil, nil, testNoopLogger{}, nil,
			)
			if bifrostErr != nil {
				t.Fatalf("iteration %d setup failed: %v", i, bifrostErr)
			}
			chunks := collectChunks(t, stream)
			var got strings.Builder
			sawUsage := false
			for idx, c := range chunks {
				if c.BifrostError != nil {
					t.Fatalf("iteration %d chunk %d error: %+v", i, idx, c.BifrostError)
				}
				resp := c.BifrostTextCompletionResponse
				if resp == nil {
					continue
				}
				for _, choice := range resp.Choices {
					if choice.TextCompletionResponseChoice != nil && choice.Text != nil {
						got.WriteString(*choice.Text)
					}
				}
				if resp.Usage != nil && resp.Usage.TotalTokens == 15 {
					sawUsage = true
				}
			}
			want := fmt.Sprintf("turn-%d", i)
			if got.String() != want {
				t.Fatalf("iteration %d text = %q, want %q", i, got.String(), want)
			}
			if !sawUsage {
				t.Fatalf("iteration %d missing expected usage chunk", i)
			}
		}

		if got := reqCount.Load(); got != iterations {
			t.Fatalf("server received %d requests, want %d", got, iterations)
		}
		if got := counter.totalDialed(); got != 1 {
			t.Fatalf("totalDialed = %d across %d sequential text streams, want 1", got, iterations)
		}
		if got := counter.open(); got != 1 {
			t.Fatalf("open pooled connections = %d, want 1", got)
		}
	})

	t.Run("LargeResponseThresholdClosesConnection", func(t *testing.T) {
		const thresholdStreams = 20
		var connCloseSeen atomic.Int32
		stop := "stop"
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.EqualFold(r.Header.Get("Connection"), "close") {
				connCloseSeen.Add(1)
			}
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			flusher := w.(http.Flusher)
			_, _ = io.WriteString(w, chatChunk("hello", nil)+chatChunk("", &stop)+chatUsageOnlyChunk+"data: [DONE]\n\n")
			flusher.Flush()
		}))
		t.Cleanup(srv.Close)

		client, counter := newOpenAITestStreamingClient(32)
		auth := BearerAuthHeader(testKey())

		for i := 1; i <= thresholdStreams; i++ {
			ctx := newStreamTestContext()
			ctx.SetValue(schemas.BifrostContextKeyLargeResponseThreshold, int64(1024))
			stream, bifrostErr := HandleOpenAIChatCompletionStreaming(
				ctx, client, srv.URL, basicChatRequest(), auth, nil, 30,
				false, false, schemas.OpenAI, passthroughPostHook,
				nil, nil, nil, nil, nil, nil, testNoopLogger{}, nil,
			)
			if bifrostErr != nil {
				t.Fatalf("iteration %d setup failed: %v", i, bifrostErr)
			}
			for c := range stream {
				if c != nil && c.BifrostError != nil {
					t.Fatalf("iteration %d chunk error: %+v", i, c.BifrostError)
				}
			}
		}

		if got := connCloseSeen.Load(); got != thresholdStreams {
			t.Fatalf("server observed Connection: close on %d requests, want %d", got, thresholdStreams)
		}
		if got := counter.totalDialed(); got != thresholdStreams {
			t.Fatalf("totalDialed = %d, want %d", got, thresholdStreams)
		}
		if got := counter.open(); got != 0 {
			t.Fatalf("open connections = %d after large-response streams, want 0 (leaked into per-request client pools)", got)
		}
	})
}

// TestOpenAIStreamingTrueEOFWithoutDoneMarker verifies that when an SSE body
// hits true EOF without "data: [DONE]", BifrostContextKeyStreamBodyExhausted
// prevents ReleaseStreamingResponse from blocking on an already-exhausted
// keep-alive stream, while preserving completion (when finish_reason arrived)
// and truncation detection (when neither finish_reason nor [DONE] arrived).
func TestOpenAIStreamingTrueEOFWithoutDoneMarker(t *testing.T) {
	t.Run("ChatCompletion_TrueEOFWithFinishReasonCompletesAndReusesConn", func(t *testing.T) {
		stop := "stop"
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			flusher := w.(http.Flusher)
			_, _ = io.WriteString(w, chatChunk("hello", nil)+chatChunk("", &stop))
			flusher.Flush()
		}))
		t.Cleanup(srv.Close)

		client, counter := newOpenAITestStreamingClient(4)
		for i := range 3 {
			ctx := newStreamTestContext()
			stream, bifrostErr := HandleOpenAIChatCompletionStreaming(
				ctx, client, srv.URL, basicChatRequest(), nil, nil, 30,
				false, false, schemas.OpenAI, passthroughPostHook,
				nil, nil, nil, nil, nil, nil, testNoopLogger{}, nil,
			)
			if bifrostErr != nil {
				t.Fatalf("attempt %d setup failed: %v", i, bifrostErr)
			}
			chunks := collectChunks(t, stream)
			for idx, c := range chunks {
				if c.BifrostError != nil {
					t.Fatalf("attempt %d chunk %d unexpected error: %+v", i, idx, c.BifrostError)
				}
			}
			final := chunks[len(chunks)-1].BifrostChatResponse
			if final == nil || len(final.Choices) == 0 || final.Choices[0].FinishReason == nil || *final.Choices[0].FinishReason != stop {
				t.Fatalf("attempt %d missing finish_reason=%q on terminal chunk: %+v", i, stop, final)
			}
		}
		if got := counter.totalDialed(); got != 1 {
			t.Fatalf("totalDialed = %d on true-EOF keep-alive chat streams, want 1", got)
		}
	})

	t.Run("ChatCompletion_TrueEOFWithoutTerminalMarkerReportsTruncation", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			flusher := w.(http.Flusher)
			_, _ = io.WriteString(w, chatChunk("partial", nil))
			flusher.Flush()
		}))
		t.Cleanup(srv.Close)

		client, _ := newOpenAITestStreamingClient(4)
		ctx := newStreamTestContext()
		stream, bifrostErr := HandleOpenAIChatCompletionStreaming(
			ctx, client, srv.URL, basicChatRequest(), nil, nil, 30,
			false, false, schemas.OpenAI, passthroughPostHook,
			nil, nil, nil, nil, nil, nil, testNoopLogger{}, nil,
		)
		if bifrostErr != nil {
			t.Fatalf("setup failed: %v", bifrostErr)
		}
		chunks := collectChunks(t, stream)
		if len(chunks) != 2 {
			t.Fatalf("got %d chunks, want content chunk + truncation error", len(chunks))
		}
		assertTruncationError(t, chunks[1].BifrostError)
	})

	t.Run("TextCompletion_TrueEOFWithFinishReasonCompletesAndReusesConn", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			flusher := w.(http.Flusher)
			_, _ = io.WriteString(w,
				`data: {"id":"cmpl-eof","object":"text_completion","created":1,"model":"repro-model","choices":[{"index":0,"text":"hello","finish_reason":null}]}`+"\n\n"+
					`data: {"id":"cmpl-eof","object":"text_completion","created":1,"model":"repro-model","choices":[{"index":0,"text":"","finish_reason":"stop"}]}`+"\n\n")
			flusher.Flush()
		}))
		t.Cleanup(srv.Close)

		client, counter := newOpenAITestStreamingClient(4)
		req := &schemas.BifrostTextCompletionRequest{
			Provider: schemas.OpenAI,
			Model:    "repro-model",
			Input:    &schemas.TextCompletionInput{PromptStr: schemas.Ptr("hi")},
		}
		for i := range 3 {
			ctx := newStreamTestContext()
			stream, bifrostErr := HandleOpenAITextCompletionStreaming(
				ctx, client, srv.URL, req, nil, nil, 30,
				false, false, schemas.OpenAI, nil, passthroughPostHook,
				nil, nil, testNoopLogger{}, nil,
			)
			if bifrostErr != nil {
				t.Fatalf("attempt %d setup failed: %v", i, bifrostErr)
			}
			chunks := collectChunks(t, stream)
			for idx, c := range chunks {
				if c.BifrostError != nil {
					t.Fatalf("attempt %d chunk %d unexpected error: %+v", i, idx, c.BifrostError)
				}
			}
			final := chunks[len(chunks)-1].BifrostTextCompletionResponse
			if final == nil || len(final.Choices) == 0 || final.Choices[0].FinishReason == nil || *final.Choices[0].FinishReason != "stop" {
				t.Fatalf("attempt %d missing finish_reason=stop on terminal chunk: %+v", i, final)
			}
		}
		if got := counter.totalDialed(); got != 1 {
			t.Fatalf("totalDialed = %d on true-EOF keep-alive chat streams, want 1", got)
		}
	})

	t.Run("TextCompletion_TrueEOFWithoutTerminalMarkerReportsTruncation", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			flusher := w.(http.Flusher)
			_, _ = io.WriteString(w, `data: {"id":"cmpl-trunc","object":"text_completion","created":1,"model":"repro-model","choices":[{"index":0,"text":"partial","finish_reason":null}]}`+"\n\n")
			flusher.Flush()
		}))
		t.Cleanup(srv.Close)

		client, _ := newOpenAITestStreamingClient(4)
		req := &schemas.BifrostTextCompletionRequest{
			Provider: schemas.OpenAI,
			Model:    "repro-model",
			Input:    &schemas.TextCompletionInput{PromptStr: schemas.Ptr("hi")},
		}
		ctx := newStreamTestContext()
		stream, bifrostErr := HandleOpenAITextCompletionStreaming(
			ctx, client, srv.URL, req, nil, nil, 30,
			false, false, schemas.OpenAI, nil, passthroughPostHook,
			nil, nil, testNoopLogger{}, nil,
		)
		if bifrostErr != nil {
			t.Fatalf("setup failed: %v", bifrostErr)
		}
		chunks := collectChunks(t, stream)
		if len(chunks) != 2 {
			t.Fatalf("got %d chunks, want content chunk + truncation error", len(chunks))
		}
		assertTruncationError(t, chunks[1].BifrostError)
	})
}

// TestOpenAIStreamingDoneWithOpenBodyDoesNotHang verifies that when an upstream
// sends "data: [DONE]" and holds the HTTP body open without sending the final
// 0-length chunk, both HandleOpenAIChatCompletionStreaming and
// HandleOpenAITextCompletionStreaming close their output channel within the
// bounded release drain, discard the half-open socket rather than pooling it,
// and remain usable for subsequent streams.
func TestOpenAIStreamingDoneWithOpenBodyDoesNotHang(t *testing.T) {
	t.Run("ChatCompletion_SilentOpenBodyAfterDone", func(t *testing.T) {
		var holdOpen atomic.Bool
		holdOpen.Store(true)
		release := make(chan struct{})
		stop := "stop"
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			flusher := w.(http.Flusher)
			_, _ = io.WriteString(w, chatChunk("hello", nil)+chatChunk("", &stop)+chatUsageOnlyChunk+"data: [DONE]\n\n")
			flusher.Flush()
			if holdOpen.Load() {
				select {
				case <-release:
				case <-r.Context().Done():
				}
			}
		}))
		t.Cleanup(srv.Close)
		t.Cleanup(func() { close(release) })

		client, counter := newOpenAITestStreamingClient(4)
		start := time.Now()
		stream, bifrostErr := HandleOpenAIChatCompletionStreaming(
			newStreamTestContext(), client, srv.URL, basicChatRequest(), nil, nil, 30,
			false, false, schemas.OpenAI, passthroughPostHook,
			nil, nil, nil, nil, nil, nil, testNoopLogger{}, nil,
		)
		if bifrostErr != nil {
			t.Fatalf("setup failed: %v", bifrostErr)
		}
		chunks := collectChunks(t, stream)
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("stream took %v to close after [DONE] on open body; expected bounded drain", elapsed)
		}
		for i, c := range chunks {
			if c.BifrostError != nil {
				t.Fatalf("chunk %d unexpected error: %+v", i, c.BifrostError)
			}
		}
		if got := counter.open(); got != 0 {
			t.Fatalf("open connections = %d, want 0 (unterminated socket must be discarded)", got)
		}

		// Next clean request dials fresh and pools normally.
		holdOpen.Store(false)
		stream2, bifrostErr := HandleOpenAIChatCompletionStreaming(
			newStreamTestContext(), client, srv.URL, basicChatRequest(), nil, nil, 30,
			false, false, schemas.OpenAI, passthroughPostHook,
			nil, nil, nil, nil, nil, nil, testNoopLogger{}, nil,
		)
		if bifrostErr != nil {
			t.Fatalf("follow-up setup failed: %v", bifrostErr)
		}
		for _, c := range collectChunks(t, stream2) {
			if c.BifrostError != nil {
				t.Fatalf("follow-up unexpected error: %+v", c.BifrostError)
			}
		}
		if got := counter.open(); got != 1 {
			t.Fatalf("open connections after clean stream = %d, want 1", got)
		}
	})

	t.Run("TextCompletion_SilentOpenBodyAfterDone", func(t *testing.T) {
		release := make(chan struct{})
		body := `data: {"id":"cmpl-open","object":"text_completion","created":1,"model":"repro-model","choices":[{"index":0,"text":"hello","finish_reason":"stop"}]}` + "\n\n" +
			`data: {"id":"cmpl-open","object":"text_completion","created":1,"model":"repro-model","choices":[],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}` + "\n\n" +
			"data: [DONE]\n\n"
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			flusher := w.(http.Flusher)
			_, _ = io.WriteString(w, body)
			flusher.Flush()
			select {
			case <-release:
			case <-r.Context().Done():
			}
		}))
		t.Cleanup(srv.Close)
		t.Cleanup(func() { close(release) })

		client, counter := newOpenAITestStreamingClient(4)
		req := &schemas.BifrostTextCompletionRequest{
			Provider: schemas.OpenAI,
			Model:    "repro-model",
			Input:    &schemas.TextCompletionInput{PromptStr: schemas.Ptr("hi")},
		}
		start := time.Now()
		stream, bifrostErr := HandleOpenAITextCompletionStreaming(
			newStreamTestContext(), client, srv.URL, req, nil, nil, 30,
			false, false, schemas.OpenAI, nil, passthroughPostHook,
			nil, nil, testNoopLogger{}, nil,
		)
		if bifrostErr != nil {
			t.Fatalf("setup failed: %v", bifrostErr)
		}
		chunks := collectChunks(t, stream)
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("stream took %v to close after [DONE] on open body; expected bounded drain", elapsed)
		}
		for i, c := range chunks {
			if c.BifrostError != nil {
				t.Fatalf("chunk %d unexpected error: %+v", i, c.BifrostError)
			}
		}
		if got := counter.open(); got != 0 {
			t.Fatalf("open connections = %d, want 0 (unterminated socket must be discarded)", got)
		}
	})
}

// streamFinishReasonsByChoice collects every finish_reason the client receives, keyed by
// choice index, in arrival order.
func streamFinishReasonsByChoice(t *testing.T, chunks []*schemas.BifrostStreamChunk) map[int][]string {
	t.Helper()
	reasons := map[int][]string{}
	for i, chunk := range chunks {
		if chunk.BifrostError != nil {
			t.Fatalf("chunk %d unexpectedly carried an error: %+v", i, chunk.BifrostError)
		}
		var choices []schemas.BifrostResponseChoice
		switch {
		case chunk.BifrostChatResponse != nil:
			choices = chunk.BifrostChatResponse.Choices
		case chunk.BifrostTextCompletionResponse != nil:
			choices = chunk.BifrostTextCompletionResponse.Choices
		}
		for _, choice := range choices {
			if choice.FinishReason != nil && *choice.FinishReason != "" {
				reasons[choice.Index] = append(reasons[choice.Index], *choice.FinishReason)
			}
		}
	}
	return reasons
}

// With n>1 OpenAI ends each choice in its own finish-only frame. Each choice must keep
// its own finish_reason on its own index: choice 0 ending on stop and choice 1 later
// ending on length must not collapse into one "length" on choice 0.
func TestChatStreamMultipleChoicesKeepTheirOwnFinishReasons(t *testing.T) {
	frame := func(index int, delta, finish string) string {
		return `data: {"id":"chatcmpl-repro","object":"chat.completion.chunk","created":1,"model":"repro-model",` +
			fmt.Sprintf(`"choices":[{"index":%d,"delta":%s,"finish_reason":%s}]}`, index, delta, finish) + "\n\n"
	}
	server := completeSSEServer(t, frame(0, `{"role":"assistant","content":"a"}`, "null")+
		frame(1, `{"role":"assistant","content":"b"}`, "null")+
		frame(0, `{}`, `"stop"`)+
		frame(1, `{}`, `"length"`)+
		`data: {"id":"chatcmpl-repro","object":"chat.completion.chunk","created":1,"model":"repro-model","choices":[],"usage":{"prompt_tokens":1,"completion_tokens":2,"total_tokens":3}}`+"\n\n"+
		"data: [DONE]\n\n")
	defer server.Close()

	provider := newStreamTestProvider(server.URL)
	stream, bifrostErr := provider.ChatCompletionStream(newStreamTestContext(), passthroughPostHook, nil, testKey(), basicChatRequest())
	if bifrostErr != nil {
		t.Fatalf("stream setup failed: %v", bifrostErr)
	}

	got := streamFinishReasonsByChoice(t, collectChunks(t, stream))
	want := map[int][]string{0: {"stop"}, 1: {"length"}}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("finish reasons by choice = %v, want %v", got, want)
	}
}

// The text completion mirror of the chat case above.
func TestTextCompletionStreamMultipleChoicesKeepTheirOwnFinishReasons(t *testing.T) {
	frame := func(index int, text, finish string) string {
		return `data: {"id":"cmpl-repro","object":"text_completion","created":1,"model":"repro-model",` +
			fmt.Sprintf(`"choices":[{"index":%d,"text":%q,"finish_reason":%s}]}`, index, text, finish) + "\n\n"
	}
	server := completeSSEServer(t, frame(0, "a", "null")+
		frame(1, "b", "null")+
		frame(0, "", `"stop"`)+
		frame(1, "", `"length"`)+
		"data: [DONE]\n\n")
	defer server.Close()

	provider := newStreamTestProvider(server.URL)
	request := &schemas.BifrostTextCompletionRequest{
		Provider: schemas.OpenAI,
		Model:    "repro-model",
		Input:    &schemas.TextCompletionInput{PromptStr: schemas.Ptr("hi")},
	}
	stream, bifrostErr := provider.TextCompletionStream(newStreamTestContext(), passthroughPostHook, nil, testKey(), request)
	if bifrostErr != nil {
		t.Fatalf("stream setup failed: %v", bifrostErr)
	}

	got := streamFinishReasonsByChoice(t, collectChunks(t, stream))
	want := map[int][]string{0: {"stop"}, 1: {"length"}}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("finish reasons by choice = %v, want %v", got, want)
	}
}

// streamContentByChoice concatenates the content the client receives for each choice index.
func streamContentByChoice(chunks []*schemas.BifrostStreamChunk) map[int]string {
	content := map[int]string{}
	for _, chunk := range chunks {
		if chunk.BifrostChatResponse != nil {
			for _, choice := range chunk.BifrostChatResponse.Choices {
				if choice.ChatStreamResponseChoice != nil && choice.ChatStreamResponseChoice.Delta != nil && choice.ChatStreamResponseChoice.Delta.Content != nil {
					content[choice.Index] += *choice.ChatStreamResponseChoice.Delta.Content
				}
			}
		}
		if chunk.BifrostTextCompletionResponse != nil {
			for _, choice := range chunk.BifrostTextCompletionResponse.Choices {
				if choice.TextCompletionResponseChoice != nil && choice.TextCompletionResponseChoice.Text != nil {
					content[choice.Index] += *choice.TextCompletionResponseChoice.Text
				}
			}
		}
	}
	return content
}

// An event may bundle several choices. A finish-only choice 0 next to a content-bearing
// choice 1 must not get the event dropped: choice 1's content and choice 0's finish
// reason both have to reach the client, each on its own index, exactly once.
func TestChatStreamBundledFinishOnlyChoiceZeroKeepsChoiceOneContent(t *testing.T) {
	event := func(choices string) string {
		return `data: {"id":"chatcmpl-repro","object":"chat.completion.chunk","created":1,"model":"repro-model","choices":[` + choices + `]}` + "\n\n"
	}
	server := completeSSEServer(t, event(`{"index":0,"delta":{"role":"assistant","content":"a"},"finish_reason":null}`)+
		event(`{"index":1,"delta":{"role":"assistant","content":"b"},"finish_reason":null}`)+
		event(`{"index":0,"delta":{},"finish_reason":"stop"},{"index":1,"delta":{"content":"c"},"finish_reason":null}`)+
		event(`{"index":1,"delta":{},"finish_reason":"length"}`)+
		"data: [DONE]\n\n")
	defer server.Close()

	provider := newStreamTestProvider(server.URL)
	stream, bifrostErr := provider.ChatCompletionStream(newStreamTestContext(), passthroughPostHook, nil, testKey(), basicChatRequest())
	if bifrostErr != nil {
		t.Fatalf("stream setup failed: %v", bifrostErr)
	}

	chunks := collectChunks(t, stream)
	if got, want := streamContentByChoice(chunks), map[int]string{0: "a", 1: "bc"}; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("content by choice = %v, want %v", got, want)
	}
	if got, want := streamFinishReasonsByChoice(t, chunks), map[int][]string{0: {"stop"}, 1: {"length"}}; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("finish reasons by choice = %v, want %v", got, want)
	}
}

// The text completion mirror of the chat case above.
func TestTextCompletionStreamBundledFinishOnlyChoiceZeroKeepsChoiceOneContent(t *testing.T) {
	event := func(choices string) string {
		return `data: {"id":"cmpl-repro","object":"text_completion","created":1,"model":"repro-model","choices":[` + choices + `]}` + "\n\n"
	}
	server := completeSSEServer(t, event(`{"index":0,"text":"a","finish_reason":null}`)+
		event(`{"index":1,"text":"b","finish_reason":null}`)+
		event(`{"index":0,"finish_reason":"stop"},{"index":1,"text":"c","finish_reason":null}`)+
		event(`{"index":1,"text":"","finish_reason":"length"}`)+
		"data: [DONE]\n\n")
	defer server.Close()

	provider := newStreamTestProvider(server.URL)
	request := &schemas.BifrostTextCompletionRequest{
		Provider: schemas.OpenAI,
		Model:    "repro-model",
		Input:    &schemas.TextCompletionInput{PromptStr: schemas.Ptr("hi")},
	}
	stream, bifrostErr := provider.TextCompletionStream(newStreamTestContext(), passthroughPostHook, nil, testKey(), request)
	if bifrostErr != nil {
		t.Fatalf("stream setup failed: %v", bifrostErr)
	}

	chunks := collectChunks(t, stream)
	if got, want := streamContentByChoice(chunks), map[int]string{0: "a", 1: "bc"}; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("content by choice = %v, want %v", got, want)
	}
	if got, want := streamFinishReasonsByChoice(t, chunks), map[int][]string{0: {"stop"}, 1: {"length"}}; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("finish reasons by choice = %v, want %v", got, want)
	}
}

// n2ChatStreamBody is an n=2 chat stream where choice 1 finishes in an event bundled with choice 0's
// content, while choice 0 keeps generating afterwards. between is written right after that event.
func n2ChatStreamBody(between string) string {
	event := func(choices string) string {
		return `data: {"id":"chatcmpl-repro","object":"chat.completion.chunk","created":1,"model":"repro-model","choices":[` + choices + `]}` + "\n\n"
	}
	return event(`{"index":0,"delta":{"role":"assistant","content":"a"},"finish_reason":null},{"index":1,"delta":{"role":"assistant","content":"x"},"finish_reason":null}`) +
		event(`{"index":0,"delta":{"content":"b"},"finish_reason":null},{"index":1,"delta":{},"finish_reason":"length"}`) +
		between +
		event(`{"index":0,"delta":{"content":"c"},"finish_reason":null}`) +
		event(`{"index":0,"delta":{},"finish_reason":"stop"}`)
}

func n2ChatRequest() *schemas.BifrostChatRequest {
	request := basicChatRequest()
	request.Params = &schemas.ChatParameters{N: schemas.Ptr(2)}
	return request
}

func assertN2ChatStreamComplete(t *testing.T, chunks []*schemas.BifrostStreamChunk) {
	t.Helper()
	if got, want := streamContentByChoice(chunks), map[int]string{0: "abc", 1: "x"}; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("content by choice = %v, want %v (a choice was cut off when another finished)", got, want)
	}
	if got, want := streamFinishReasonsByChoice(t, chunks), map[int][]string{0: {"stop"}, 1: {"length"}}; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("finish reasons by choice = %v, want %v", got, want)
	}
}

// An upstream without a [DONE] marker ends on finish_reason, but with n>1 only once every
// requested choice has finished: choice 1 finishing must not cut choice 0 off.
func TestChatStreamWithoutDoneMarkerWaitsForEveryChoice(t *testing.T) {
	server := completeSSEServer(t, n2ChatStreamBody(""))
	defer server.Close()

	ctx := newStreamTestContext()
	ctx.SetValue(schemas.BifrostContextKeyDoesNotSendDoneMarker, true)
	provider := newStreamTestProvider(server.URL)
	stream, bifrostErr := provider.ChatCompletionStream(ctx, passthroughPostHook, nil, testKey(), n2ChatRequest())
	if bifrostErr != nil {
		t.Fatalf("stream setup failed: %v", bifrostErr)
	}
	assertN2ChatStreamComplete(t, collectChunks(t, stream))
}

// Heartbeat comments after one choice finished must not end an n>1 stream whose other
// choices are still generating; the post-finish comment rule applies once all are done.
func TestChatStreamHeartbeatBetweenChoiceFinishesKeepsStreaming(t *testing.T) {
	server := completeSSEServer(t, n2ChatStreamBody(": ping\n\n: ping\n\n")+"data: [DONE]\n\n")
	defer server.Close()

	provider := newStreamTestProvider(server.URL)
	stream, bifrostErr := provider.ChatCompletionStream(newStreamTestContext(), passthroughPostHook, nil, testKey(), n2ChatRequest())
	if bifrostErr != nil {
		t.Fatalf("stream setup failed: %v", bifrostErr)
	}
	assertN2ChatStreamComplete(t, collectChunks(t, stream))
}

// The text completion mirror of TestChatStreamWithoutDoneMarkerWaitsForEveryChoice.
func TestTextCompletionStreamWithoutDoneMarkerWaitsForEveryChoice(t *testing.T) {
	event := func(choices string) string {
		return `data: {"id":"cmpl-repro","object":"text_completion","created":1,"model":"repro-model","choices":[` + choices + `]}` + "\n\n"
	}
	server := completeSSEServer(t, event(`{"index":0,"text":"a","finish_reason":null},{"index":1,"text":"x","finish_reason":null}`)+
		event(`{"index":0,"text":"b","finish_reason":null},{"index":1,"text":"","finish_reason":"length"}`)+
		event(`{"index":0,"text":"c","finish_reason":null}`)+
		event(`{"index":0,"text":"","finish_reason":"stop"}`))
	defer server.Close()

	ctx := newStreamTestContext()
	ctx.SetValue(schemas.BifrostContextKeyDoesNotSendDoneMarker, true)
	provider := newStreamTestProvider(server.URL)
	request := &schemas.BifrostTextCompletionRequest{
		Provider: schemas.OpenAI,
		Model:    "repro-model",
		Input:    &schemas.TextCompletionInput{PromptStr: schemas.Ptr("hi")},
		Params:   &schemas.TextCompletionParameters{N: schemas.Ptr(2)},
	}
	stream, bifrostErr := provider.TextCompletionStream(ctx, passthroughPostHook, nil, testKey(), request)
	if bifrostErr != nil {
		t.Fatalf("stream setup failed: %v", bifrostErr)
	}
	chunks := collectChunks(t, stream)
	if got, want := streamContentByChoice(chunks), map[int]string{0: "abc", 1: "x"}; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("content by choice = %v, want %v (a choice was cut off when another finished)", got, want)
	}
	if got, want := streamFinishReasonsByChoice(t, chunks), map[int][]string{0: {"stop"}, 1: {"length"}}; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("finish reasons by choice = %v, want %v", got, want)
	}
}

// A provider can drop or cap n (Perplexity's request has no n field), so an n=2 request may get
// a single-choice stream. An upstream without [DONE] that then parks must still end on that one
// choice's finish_reason, not wait for a choice that never comes until the idle timeout.
func TestChatStreamWithoutDoneMarkerEndsWhenUpstreamIgnoresN(t *testing.T) {
	stop := "stop"
	server := heartbeatSSEServer(t, chatChunk("hello", nil)+chatChunk("", &stop))
	defer server.Close()

	ctx := newStreamTestContext()
	ctx.SetValue(schemas.BifrostContextKeyDoesNotSendDoneMarker, true)
	provider := newStreamTestProvider(server.URL)
	stream, bifrostErr := provider.ChatCompletionStream(ctx, passthroughPostHook, nil, testKey(), n2ChatRequest())
	if bifrostErr != nil {
		t.Fatalf("stream setup failed: %v", bifrostErr)
	}
	started := time.Now()
	chunks := collectChunks(t, stream)
	if elapsed := time.Since(started); elapsed > 5*time.Second {
		t.Errorf("stream took %v to end; it should end on the only choice's finish_reason", elapsed)
	}
	if got, want := streamFinishReasonsByChoice(t, chunks), map[int][]string{0: {"stop"}}; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("finish reasons by choice = %v, want %v", got, want)
	}
}

// One finished choice does not make an n>1 stream complete: an upstream that dies while
// another choice is still generating is truncated, not a clean completion.
func TestChatStreamTruncatedWhileAnotherChoiceIsGeneratingIsAnError(t *testing.T) {
	event := func(choices string) string {
		return `data: {"id":"chatcmpl-repro","object":"chat.completion.chunk","created":1,"model":"repro-model","choices":[` + choices + `]}` + "\n\n"
	}
	server := truncatingSSEServer(t, event(`{"index":0,"delta":{"role":"assistant","content":"a"},"finish_reason":null}`)+
		event(`{"index":1,"delta":{"role":"assistant","content":"x"},"finish_reason":null}`)+
		event(`{"index":1,"delta":{},"finish_reason":"length"}`))
	defer server.Close()

	provider := newStreamTestProvider(server.URL)
	stream, bifrostErr := provider.ChatCompletionStream(newStreamTestContext(), passthroughPostHook, nil, testKey(), n2ChatRequest())
	if bifrostErr != nil {
		t.Fatalf("stream setup failed: %v", bifrostErr)
	}
	chunks := collectChunks(t, stream)
	if len(chunks) == 0 {
		t.Fatal("expected chunks before the truncation error")
	}
	assertTruncationError(t, chunks[len(chunks)-1].BifrostError)
}

// The text completion mirror of the chat truncation case above.
func TestTextCompletionStreamTruncatedWhileAnotherChoiceIsGeneratingIsAnError(t *testing.T) {
	event := func(choices string) string {
		return `data: {"id":"cmpl-repro","object":"text_completion","created":1,"model":"repro-model","choices":[` + choices + `]}` + "\n\n"
	}
	server := truncatingSSEServer(t, event(`{"index":0,"text":"a","finish_reason":null}`)+
		event(`{"index":1,"text":"x","finish_reason":null}`)+
		event(`{"index":1,"text":"","finish_reason":"length"}`))
	defer server.Close()

	provider := newStreamTestProvider(server.URL)
	request := &schemas.BifrostTextCompletionRequest{
		Provider: schemas.OpenAI,
		Model:    "repro-model",
		Input:    &schemas.TextCompletionInput{PromptStr: schemas.Ptr("hi")},
		Params:   &schemas.TextCompletionParameters{N: schemas.Ptr(2)},
	}
	stream, bifrostErr := provider.TextCompletionStream(newStreamTestContext(), passthroughPostHook, nil, testKey(), request)
	if bifrostErr != nil {
		t.Fatalf("stream setup failed: %v", bifrostErr)
	}
	chunks := collectChunks(t, stream)
	if len(chunks) == 0 {
		t.Fatal("expected chunks before the truncation error")
	}
	assertTruncationError(t, chunks[len(chunks)-1].BifrostError)
}

// With n>1 and an upstream reporting usage on every frame, usage seen after only one choice
// finished is still preliminary: wait_for_usage must hold for the trailing total (#7143).
func TestChatStreamWaitForUsageWaitsForEveryChoiceBeforeTrailingUsage(t *testing.T) {
	event := func(choices, usage string) string {
		return `data: {"id":"chatcmpl-repro","object":"chat.completion.chunk","created":1,"model":"repro-model","choices":[` + choices + `]` + usage + `}` + "\n\n"
	}
	interim := `,"usage":{"prompt_tokens":10,"completion_tokens":2,"total_tokens":12}`
	server := completeSSEServer(t, event(`{"index":0,"delta":{"role":"assistant","content":"a"},"finish_reason":null},{"index":1,"delta":{"role":"assistant","content":"x"},"finish_reason":null}`, "")+
		event(`{"index":1,"delta":{},"finish_reason":"length"}`, "")+
		event(`{"index":0,"delta":{"content":"b"},"finish_reason":null}`, interim)+
		event(`{"index":0,"delta":{},"finish_reason":"stop"}`, "")+
		event(``, `,"usage":{"prompt_tokens":1000,"completion_tokens":100,"total_tokens":1100}`))
	defer server.Close()

	ctx := newStreamTestContext()
	ctx.SetValue(schemas.BifrostContextKeyDoesNotSendDoneMarker, true)
	ctx.SetValue(schemas.BifrostContextKeyWaitForUsage, true)
	provider := newStreamTestProvider(server.URL)
	stream, bifrostErr := provider.ChatCompletionStream(ctx, passthroughPostHook, nil, testKey(), n2ChatRequest())
	if bifrostErr != nil {
		t.Fatalf("stream setup failed: %v", bifrostErr)
	}
	chunks := collectChunks(t, stream)
	final := chunks[len(chunks)-1]
	if final.BifrostChatResponse == nil || final.BifrostChatResponse.Usage == nil {
		t.Fatalf("expected the final chunk to carry usage, got %+v", final)
	}
	if got := final.BifrostChatResponse.Usage.TotalTokens; got != 1100 {
		t.Errorf("total_tokens = %d, want the trailing 1100 (usage after only one choice finished ended the wait)", got)
	}
}

// A prompt_progress frame carries NO choices by design — the llama.cpp/vLLM
// convention is an empty choices array beside the top-level prompt_progress
// object. The chat-stream rebuild skips choiceless frames before the delta
// machinery, so without an explicit pass-through the frames die here and a
// client rendering a prefill bar (pi-prefill) never sees them through the
// gateway. Usage-only tails stay skipped: only PromptProgress-bearing frames
// are forwarded.
func TestChatStreamForwardsPromptProgressFrames(t *testing.T) {
	const frame = `{"id":"chatcmpl-repro","object":"chat.completion.chunk","created":1,"model":"repro-model",`
	body :=
		`data: ` + frame + `"choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":null}]}` + "\n\n" +
			`data: ` + frame + `"choices":[],"prompt_progress":{"total":100,"cache":20,"processed":60,"time_ms":300}}` + "\n\n" +
			`data: ` + frame + `"choices":[{"index":0,"delta":{"content":"hi"},"finish_reason":null}]}` + "\n\n" +
			`data: ` + frame + `"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\n" +
			`data: ` + frame + `"choices":[],"usage":{"prompt_tokens":10,"completion_tokens":1,"total_tokens":11}}` + "\n\n" +
			`data: [DONE]` + "\n\n"

	server := completeSSEServer(t, body)
	defer server.Close()

	provider := newStreamTestProvider(server.URL)
	stream, bifrostErr := provider.ChatCompletionStream(newStreamTestContext(), passthroughPostHook, nil, testKey(), basicChatRequest())
	if bifrostErr != nil {
		t.Fatalf("stream setup failed: %v", bifrostErr)
	}
	chunks := collectChunks(t, stream)

	var roleIdx, progressIdx, contentIdx = -1, -1, -1
	progressCount := 0
	for i, chunk := range chunks {
		if chunk.BifrostError != nil {
			t.Fatalf("unexpected stream error at chunk %d: %+v", i, chunk.BifrostError)
		}
		resp := chunk.BifrostChatResponse
		if resp == nil {
			continue
		}
		if resp.PromptProgress != nil {
			progressCount++
			progressIdx = i
			pp := resp.PromptProgress
			if pp.Total == nil || *pp.Total != 100 ||
				pp.Cache == nil || *pp.Cache != 20 ||
				pp.Processed == nil || *pp.Processed != 60 ||
				pp.TimeMs == nil || *pp.TimeMs != 300 {
				t.Errorf("prompt_progress values not preserved verbatim: total=%v cache=%v processed=%v time_ms=%v",
					pp.Total, pp.Cache, pp.Processed, pp.TimeMs)
			}
			if len(resp.Choices) != 0 {
				t.Errorf("progress frame grew choices: %d", len(resp.Choices))
			}
			continue
		}
		// Only progress frames may travel choiceless; a usage-only tail must
		// stay skipped exactly as before.
		if len(resp.Choices) == 0 {
			t.Errorf("chunk %d: choiceless frame leaked through (only prompt_progress frames may)", i)
			continue
		}
		delta := resp.Choices[0].ChatStreamResponseChoice
		if delta != nil && delta.Delta != nil {
			if delta.Delta.Role != nil && roleIdx < 0 {
				roleIdx = i
			}
			if delta.Delta.Content != nil && *delta.Delta.Content == "hi" && contentIdx < 0 {
				contentIdx = i
			}
		}
	}

	if progressCount != 1 {
		t.Fatalf("expected exactly 1 prompt_progress frame through the stream, got %d (chunks: %d)", progressCount, len(chunks))
	}
	if !(roleIdx >= 0 && roleIdx < progressIdx && progressIdx < contentIdx) {
		t.Errorf("progress frame out of order: role=%d progress=%d content=%d", roleIdx, progressIdx, contentIdx)
	}
	if contentIdx < 0 {
		t.Errorf("the content frame after the progress frame never arrived")
	}
}

// A progress-first stream used to lose its first content delta from the
// accumulated and logged answer: the forwarding bypass skipped the emission
// bookkeeping, so the progress frame went out with no ChunkIndex assigned and
// the next content frame then reused index 0. Regular bookkeeping applies -
// progress frames consume an index like any other emitted frame, keeping
// indexes unique and increasing across the stream.
func TestChatStreamProgressFramesConsumeUniqueChunkIndexes(t *testing.T) {
	const frame = `{"id":"chatcmpl-idx","object":"chat.completion.chunk","created":1,"model":"repro-model",`
	body :=
		`data: ` + frame + `"choices":[],"prompt_progress":{"total":50,"cache":0,"processed":10,"time_ms":100}}` + "\n\n" +
			`data: ` + frame + `"choices":[{"index":0,"delta":{"content":"hello"},"finish_reason":null}]}` + "\n\n" +
			`data: ` + frame + `"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\n" +
			`data: [DONE]` + "\n\n"

	server := completeSSEServer(t, body)
	defer server.Close()

	provider := newStreamTestProvider(server.URL)
	stream, bifrostErr := provider.ChatCompletionStream(newStreamTestContext(), passthroughPostHook, nil, testKey(), basicChatRequest())
	if bifrostErr != nil {
		t.Fatalf("stream setup failed: %v", bifrostErr)
	}
	chunks := collectChunks(t, stream)

	progressIdxSeen, contentIdxSeen := -1, -1
	for _, chunk := range chunks {
		resp := chunk.BifrostChatResponse
		if resp == nil {
			continue
		}
		if resp.PromptProgress != nil && progressIdxSeen < 0 {
			progressIdxSeen = resp.ExtraFields.ChunkIndex
		}
		if len(resp.Choices) > 0 {
			delta := resp.Choices[0].ChatStreamResponseChoice
			if delta != nil && delta.Delta != nil && delta.Delta.Content != nil &&
				*delta.Delta.Content == "hello" && contentIdxSeen < 0 {
				contentIdxSeen = resp.ExtraFields.ChunkIndex
			}
		}
	}
	if progressIdxSeen < 0 || contentIdxSeen < 0 {
		t.Fatalf("expected a progress frame and the content delta, got progress=%d content=%d", progressIdxSeen, contentIdxSeen)
	}
	if contentIdxSeen <= progressIdxSeen {
		t.Errorf("chunk indexes not unique/increasing: progress=%d content=%d (a progress-first stream must not reuse index 0 for the first content delta)", progressIdxSeen, contentIdxSeen)
	}
}

// Review findings on this check: (1) the original fix recorded Latency but the
// first cut of this test left timing bookkeeping unverified below the retry
// loop; (2) a sleep-only fixture is scheduler-dependent - the provider's
// 256-slot channel lets it enqueue progress and content back to back, and a
// descheduled receiver then timestamps both within the asserted gap and fails
// spuriously. The fixture therefore HANDSHAKES with the consumer, the same
// determinism scheme as the core-pipeline hold test: content is written only
// after the consumer has observed the progress frame, so the incremental
// delivery assertion is structural - those bytes cannot exist on the wire
// earlier. The role-first row acknowledges the role frame before the
// producer-side delay starts: without it a late-starting provider could
// batch-read role and progress from the socket buffer and process them back
// to back, resetting lastChunkTime for the role just before measuring the
// progress latency and collapsing the floor. Every latency lower bound rests on a producer-side sleep between
// controlled points (which only ever ADDS time, never subtracts), waits are
// bounded, and cleanup order (defers run LIFO) unblocks the gated handler
// before the server closes.
func TestChatStreamProgressFramesRecordTiming(t *testing.T) {
	const frame = `{"id":"chatcmpl-timing","object":"chat.completion.chunk","created":1,"model":"repro-model",`
	roleFrame := `"choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":null}]}`
	progressFrame := `"choices":[],"prompt_progress":{"total":100,"cache":0,"processed":50,"time_ms":500}}`
	contentFrame := `"choices":[{"index":0,"delta":{"content":"hello"},"finish_reason":null}]}`
	finishFrame := `"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`
	usageFrame := `"choices":[],"usage":{"prompt_tokens":10,"completion_tokens":1,"total_tokens":11}}`

	run := func(t *testing.T, withRole bool) {
		release := make(chan struct{})
		var releaseOnce sync.Once
		closeRelease := func() { releaseOnce.Do(func() { close(release) }) }
		roleSeen := make(chan struct{})
		var roleOnce sync.Once
		closeRoleSeen := func() { roleOnce.Do(func() { close(roleSeen) }) }

		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			flusher, ok := w.(http.Flusher)
			if !ok {
				t.Error("test server ResponseWriter must support Flush")
				return
			}
			w.WriteHeader(http.StatusOK)
			write := func(payload string) bool {
				if _, err := fmt.Fprintf(w, "data: %s\n\n", payload); err != nil {
					return false
				}
				flusher.Flush()
				return true
			}
			if withRole {
				if !write(frame + roleFrame) {
					return
				}
				// The delay starts only once the consumer has observed the role:
				// batched reading must not be able to reset lastChunkTime for the
				// role after the progress bytes already exist.
				select {
				case <-roleSeen:
				case <-r.Context().Done():
					return
				case <-time.After(15 * time.Second): // bounded wait; the test fails far sooner
					return
				}
			}
			time.Sleep(40 * time.Millisecond) // pins the progress frame's Latency floor
			if !write(frame + progressFrame) {
				return
			}
			select {
			case <-release:
			case <-r.Context().Done():
				return
			case <-time.After(15 * time.Second): // bounded wait; the test fails far sooner
				return
			}
			time.Sleep(40 * time.Millisecond) // pins the content frame's Latency floor
			if !write(frame+contentFrame) || !write(frame+finishFrame) || !write(frame+usageFrame) {
				return
			}
			write("[DONE]")
		}))
		defer server.Close()
		defer closeRelease()  // unblock a still-gated handler before Close waits
		defer closeRoleSeen() // likewise for the role handshake

		provider := newStreamTestProvider(server.URL)
		stream, bifrostErr := provider.ChatCompletionStream(newStreamTestContext(), passthroughPostHook, nil, testKey(), basicChatRequest())
		if bifrostErr != nil {
			t.Fatalf("stream setup failed: %v", bifrostErr)
		}

		// Receive-time stamping: the assertions measure what the consumer saw,
		// not what the provider enqueued.
		var progressWall, contentWall time.Time
		progressLatency, contentLatency := int64(-1), int64(-1)
		released := false
		deadline := time.After(15 * time.Second)
	collect:
		for {
			select {
			case chunk, ok := <-stream:
				if !ok {
					break collect
				}
				if chunk == nil {
					continue
				}
				if chunk.BifrostError != nil {
					t.Fatalf("unexpected stream error: %+v", chunk.BifrostError)
				}
				if chunk.BifrostChatResponse == nil {
					continue
				}
				resp := chunk.BifrostChatResponse
				now := time.Now()
				if resp.PromptProgress != nil && progressLatency < 0 {
					progressLatency = resp.ExtraFields.Latency
					progressWall = now
					if !released {
						released = true
						closeRelease() // content is released ONLY after progress was observed
					}
				}
				if len(resp.Choices) > 0 {
					delta := resp.Choices[0].ChatStreamResponseChoice
					if delta != nil && delta.Delta != nil {
						if delta.Delta.Role != nil {
							closeRoleSeen() // release the producer-side delay
						}
						if delta.Delta.Content != nil &&
							*delta.Delta.Content == "hello" && contentLatency < 0 {
							contentLatency = resp.ExtraFields.Latency
							contentWall = now
						}
					}
				}
			case <-deadline:
				t.Fatal("timed out waiting for the progress/content chunks through the provider loop")
			}
		}
		if progressLatency < 0 || contentLatency < 0 {
			t.Fatalf("expected a progress frame and the content delta (progress=%d content=%d)", progressLatency, contentLatency)
		}
		if progressLatency < 25 || contentLatency < 25 {
			t.Errorf("timing bookkeeping missing on progress frames: progress.Latency=%dms content.Latency=%dms (want >= 25 behind the fixture's producer-side gaps)", progressLatency, contentLatency)
		}
		if gap := contentWall.Sub(progressWall); gap < 25*time.Millisecond {
			t.Errorf("progress and content surfaced %v apart - the provider loop batched them instead of delivering incrementally", gap)
		}
	}
	t.Run("progress first", func(t *testing.T) { run(t, false) })
	t.Run("role first", func(t *testing.T) { run(t, true) })
}

// With raw capture on, every frame is queued before it is dispatched. The progress branch
// must drain that queue before it sends: otherwise the next content chunk attaches the
// queued progress frame to its own raw bundle and the integration emits the progress frame
// twice - once as the normalized progress response and again inside the content raw bundle.
func TestChatStreamProgressRawResponseIsDrainedByTheProgressChunk(t *testing.T) {
	frame := func(payload string) string {
		return `data: {"id":"chatcmpl-raw","object":"chat.completion.chunk","created":1,"model":"repro-model",` + payload + `}` + "\n\n"
	}
	server := completeSSEServer(t, frame(`"choices":[],"prompt_progress":{"total":100,"cache":0,"processed":50,"time_ms":500}`)+
		frame(`"choices":[{"index":0,"delta":{"content":"hello"},"finish_reason":null}]`)+
		frame(`"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]`)+
		"data: [DONE]\n\n")
	defer server.Close()

	provider := rawCaptureStreamProvider(server.URL)
	stream, bifrostErr := provider.ChatCompletionStream(newStreamTestContext(), passthroughPostHook, nil, testKey(), basicChatRequest())
	if bifrostErr != nil {
		t.Fatalf("stream setup failed: %v", bifrostErr)
	}

	var progressRaw string
	var allRaw []string
	for _, chunk := range collectChunks(t, stream) {
		if chunk.BifrostChatResponse == nil || chunk.BifrostChatResponse.ExtraFields.RawResponse == nil {
			continue
		}
		raw := fmt.Sprintf("%v", chunk.BifrostChatResponse.ExtraFields.RawResponse)
		allRaw = append(allRaw, raw)
		if chunk.BifrostChatResponse.PromptProgress != nil {
			progressRaw = raw
		}
	}

	if progressRaw == "" {
		t.Fatal("the progress chunk carried no raw response: the progress branch did not drain the queued frame")
	}
	if !strings.Contains(progressRaw, "prompt_progress") {
		t.Errorf("the progress chunk's raw response does not carry the progress frame: %s", progressRaw)
	}
	// Each upstream frame must appear exactly once across all raw responses: a progress
	// frame left queued would ride on the next content chunk and be emitted twice.
	joined := strings.Join(allRaw, "\n\n")
	if n := strings.Count(joined, "prompt_progress"); n != 1 {
		t.Errorf("the progress frame should appear exactly once across all raw responses, got %d: %s", n, joined)
	}
	if n := strings.Count(joined, `"content":"hello"`); n != 1 {
		t.Errorf("the content frame should appear exactly once across all raw responses, got %d: %s", n, joined)
	}
}
