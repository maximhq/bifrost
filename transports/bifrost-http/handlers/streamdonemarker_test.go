package handlers

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/valyala/fasthttp"
)

// A "data: [DONE]" marker states that the stream finished normally. Emitting it
// after an error frame reproduces, one layer up, the same ambiguity that made
// truncated upstream streams look successful: a client keyed on the marker sees
// a clean end either way. See https://github.com/maximhq/bifrost/issues/5546.

// serveStreamingResponse runs handleStreamingResponse against an in-process
// connection and returns the raw SSE body the client would receive.
func serveStreamingResponse(t *testing.T, chunks []*schemas.BifrostStreamChunk) string {
	t.Helper()
	// A zero Config loads no transport plugins, so no chunk interceptor runs.
	return serveStreamingResponseWithConfig(t, &lib.Config{}, chunks)
}

// serveStreamingResponseWithConfig is serveStreamingResponse with the handler's Config
// supplied, so a test can load transport plugins whose chunk hook runs on the stream.
func serveStreamingResponseWithConfig(t *testing.T, config *lib.Config, chunks []*schemas.BifrostStreamChunk) string {
	t.Helper()
	return serveStreamingResponseWithSetup(t, config, nil, chunks)
}

// serveStreamingResponseWithSetup is serveStreamingResponseWithConfig with a hook that
// runs on the request context before the handler, e.g. to install a trace completer.
func serveStreamingResponseWithSetup(t *testing.T, config *lib.Config, setup func(*fasthttp.RequestCtx), chunks []*schemas.BifrostStreamChunk) string {
	t.Helper()
	return serveStreamingResponseWithOptions(t, config, streamServeOptions{setup: setup, requestType: schemas.ChatCompletionStreamRequest}, chunks)
}

// streamServeOptions configures serveStreamingResponseWithOptions.
type streamServeOptions struct {
	// setup runs on the request context before the handler.
	setup       func(*fasthttp.RequestCtx)
	requestType schemas.RequestType
	// deadline is the request context's deadline, as x-bf-request-timeout sets; zero for none.
	deadline time.Time
	// cutAtDeadline keeps the channel open after the chunks and closes it once the context
	// is done, without a timeout chunk, as core's forwarding does when the deadline passes
	// mid-stream. Otherwise the channel closes after the chunks: a completed stream.
	cutAtDeadline bool
	// postHook is published as the transport post-hook completer once the handler returns,
	// as TransportInterceptorMiddleware does.
	postHook func() ([]schemas.PluginLogEntry, error)
}

// serveStreamingResponseWithDeadline is serveStreamingResponseWithSetup for requestType with a
// deadline on the request context that cuts the stream short when it passes.
func serveStreamingResponseWithDeadline(t *testing.T, config *lib.Config, setup func(*fasthttp.RequestCtx), requestType schemas.RequestType, deadline time.Time, chunks []*schemas.BifrostStreamChunk) string {
	t.Helper()
	return serveStreamingResponseWithOptions(t, config, streamServeOptions{setup: setup, requestType: requestType, deadline: deadline, cutAtDeadline: true}, chunks)
}

func serveStreamingResponseWithOptions(t *testing.T, config *lib.Config, opts streamServeOptions, chunks []*schemas.BifrostStreamChunk) string {
	t.Helper()

	handler := func(reqCtx *fasthttp.RequestCtx) {
		if opts.setup != nil {
			opts.setup(reqCtx)
		}
		h := &CompletionHandler{config: config}

		base, cancel := context.WithCancel(context.Background())
		bifrostCtx := schemas.NewBifrostContext(base, opts.deadline)

		getStream := func() (chan *schemas.BifrostStreamChunk, *schemas.BifrostError) {
			stream := make(chan *schemas.BifrostStreamChunk, len(chunks))
			for _, chunk := range chunks {
				stream <- chunk
			}
			if !opts.cutAtDeadline {
				close(stream)
				return stream, nil
			}
			go func() {
				<-bifrostCtx.Done()
				close(stream)
			}()
			return stream, nil
		}

		h.handleStreamingResponse(reqCtx, bifrostCtx, opts.requestType, getStream, cancel)
		if opts.postHook != nil {
			reqCtx.UserValue(schemas.BifrostContextKeyTransportPostHookCompleter).(*atomic.Value).Store(opts.postHook)
		}
	}

	serverConn, clientConn := net.Pipe()
	defer clientConn.Close()

	go func() {
		_ = fasthttp.ServeConn(serverConn, handler)
	}()

	if err := clientConn.SetDeadline(time.Now().Add(30 * time.Second)); err != nil {
		t.Fatalf("failed to set deadline: %v", err)
	}
	if _, err := clientConn.Write([]byte("POST /v1/chat/completions HTTP/1.1\r\nHost: test\r\n\r\n")); err != nil {
		t.Fatalf("failed to write request: %v", err)
	}

	br := bufio.NewReader(clientConn)
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			t.Fatalf("failed to read response header: %v", err)
		}
		if strings.TrimSpace(line) == "" {
			break
		}
	}

	var body strings.Builder
	for {
		sizeLine, err := br.ReadString('\n')
		if err != nil {
			t.Fatalf("failed to read chunk size: %v", err)
		}
		var chunkSize int
		if _, err := fmt.Sscanf(strings.TrimSpace(sizeLine), "%x", &chunkSize); err != nil {
			t.Fatalf("failed to parse chunk size %q: %v", sizeLine, err)
		}
		if chunkSize == 0 {
			break
		}
		data := make([]byte, chunkSize+2) // +2 for the trailing CRLF
		for n := 0; n < len(data); {
			nn, err := br.Read(data[n:])
			if err != nil {
				t.Fatalf("failed to read chunk data: %v", err)
			}
			n += nn
		}
		body.Write(data[:chunkSize])
	}
	return body.String()
}

func contentChunk(text string) *schemas.BifrostStreamChunk {
	return &schemas.BifrostStreamChunk{
		BifrostChatResponse: &schemas.BifrostChatResponse{
			ID:     "chatcmpl-repro",
			Object: "chat.completion.chunk",
			Model:  "repro-model",
			Choices: []schemas.BifrostResponseChoice{{
				Index: 0,
				ChatStreamResponseChoice: &schemas.ChatStreamResponseChoice{
					Delta: &schemas.ChatStreamResponseChoiceDelta{Content: schemas.Ptr(text)},
				},
			}},
		},
	}
}

func truncationErrorChunk() *schemas.BifrostStreamChunk {
	statusCode := 502
	errorType := schemas.ProviderConnectionFailed
	return &schemas.BifrostStreamChunk{
		BifrostError: &schemas.BifrostError{
			IsBifrostError: false,
			StatusCode:     &statusCode,
			Error: &schemas.ErrorField{
				Message: schemas.ErrProviderStreamTruncated,
				Type:    &errorType,
			},
		},
	}
}

// A stream that ends on an error frame is already terminated for the client;
// appending [DONE] would report it as a clean finish.
func TestStreamingResponseSkipsDoneAfterErrorChunk(t *testing.T) {
	body := serveStreamingResponse(t, []*schemas.BifrostStreamChunk{
		contentChunk("partial answer"),
		truncationErrorChunk(),
	})

	if !strings.Contains(body, schemas.ErrProviderStreamTruncated) {
		t.Errorf("expected the error frame to reach the client, got:\n%s", body)
	}
	if strings.Contains(body, "data: [DONE]") {
		t.Errorf("[DONE] must not follow an error frame, got:\n%s", body)
	}
}

// Guard against over-suppression: a clean stream still gets its marker.
func TestStreamingResponseSendsDoneOnCleanStream(t *testing.T) {
	body := serveStreamingResponse(t, []*schemas.BifrostStreamChunk{
		contentChunk("hello"),
		contentChunk(" world"),
	})

	if !strings.Contains(body, "data: [DONE]") {
		t.Errorf("expected [DONE] to terminate a clean stream, got:\n%s", body)
	}
}

// x-bf-request-timeout passing after the first chunk: core's forwarding stops on the done
// context and closes the channel without the provider's timeout chunk. The client must get a
// request_timed_out error frame, not [DONE], so partial output does not look complete.
func TestStreamingResponseDeadlineAfterFirstChunkEndsWithTimeoutError(t *testing.T) {
	body := serveStreamingResponseWithDeadline(t, &lib.Config{}, nil, schemas.ChatCompletionStreamRequest, time.Now().Add(100*time.Millisecond), []*schemas.BifrostStreamChunk{
		contentChunk("partial answer"),
	})

	if !strings.Contains(body, "partial answer") {
		t.Errorf("expected the chunk sent before the deadline to reach the client, got:\n%s", body)
	}
	if !strings.Contains(body, string(schemas.RequestTimedOut)) || !strings.Contains(body, lib.StreamDeadlineMessage) {
		t.Errorf("expected a request_timed_out error frame after the deadline, got:\n%s", body)
	}
	if strings.Contains(body, "data: [DONE]") {
		t.Errorf("[DONE] must not end a stream cut short by the deadline, got:\n%s", body)
	}
	if strings.Contains(body, "event: ") {
		t.Errorf("a chat completion timeout frame must stay an untyped data frame, got:\n%s", body)
	}
}

// An image stream whose deadline passes before its first chunk still ends with a typed
// `event: error` frame, as every other image stream error does: includeEventType is only set
// by a chunk, so the request type decides here.
func TestStreamingResponseImageDeadlineBeforeFirstChunkEndsWithTypedTimeoutError(t *testing.T) {
	for _, requestType := range []schemas.RequestType{schemas.ImageGenerationStreamRequest, schemas.ImageEditStreamRequest} {
		t.Run(string(requestType), func(t *testing.T) {
			body := serveStreamingResponseWithDeadline(t, &lib.Config{}, nil, requestType, time.Now().Add(100*time.Millisecond), nil)

			if !strings.Contains(body, "event: error\ndata: ") || !strings.Contains(body, lib.StreamDeadlineMessage) {
				t.Errorf("expected a typed event: error frame carrying request_timed_out, got:\n%s", body)
			}
			if strings.Contains(body, "data: [DONE]") {
				t.Errorf("[DONE] must not end an image stream cut by the deadline, got:\n%s", body)
			}
		})
	}
}

// A stream that completed before the deadline must not gain a timeout frame because the
// deadline then passed while the transport post-hook ran: the client already has the whole
// output, so the stream ends on [DONE] with nothing after it.
func TestStreamingResponseDeadlineDuringPostHookAfterCompletedStreamEndsWithDone(t *testing.T) {
	deadline := time.Now().Add(300 * time.Millisecond)
	body := serveStreamingResponseWithOptions(t, &lib.Config{}, streamServeOptions{
		requestType: schemas.ChatCompletionStreamRequest,
		deadline:    deadline,
		postHook: func() ([]schemas.PluginLogEntry, error) {
			time.Sleep(time.Until(deadline) + 50*time.Millisecond)
			return nil, nil
		},
	}, []*schemas.BifrostStreamChunk{contentChunk("whole answer")})

	if !strings.Contains(body, "whole answer") {
		t.Errorf("expected the streamed chunk to reach the client, got:\n%s", body)
	}
	if strings.Contains(body, string(schemas.RequestTimedOut)) {
		t.Errorf("a stream that completed before the deadline must not end with a timeout frame, got:\n%s", body)
	}
	if !strings.HasSuffix(strings.TrimRight(body, "\n"), "data: [DONE]") {
		t.Errorf("expected [DONE] to end the completed stream, got:\n%s", body)
	}
}

// panickingChunkPlugin is a transport plugin whose stream-chunk hook panics.
type panickingChunkPlugin struct{ fakeResponseHeadersPlugin }

func (p *panickingChunkPlugin) HTTPTransportStreamChunkHook(_ *schemas.BifrostContext, _ *schemas.HTTPRequest, chunk *schemas.BifrostStreamChunk) (*schemas.BifrostStreamChunk, error) {
	var resp *schemas.BifrostChatResponse
	_ = resp.ID // nil dereference, as a plugin bug would
	return chunk, nil
}

// A panic in a transport plugin's stream-chunk hook runs on the SSE producer goroutine,
// after the handler has returned and outside RecoveryMiddleware. It must end only this
// stream; without the producer's own recover it ends the process (and this test binary).
func TestStreamingResponsePluginChunkHookPanicIsRecovered(t *testing.T) {
	plugin := &panickingChunkPlugin{fakeResponseHeadersPlugin{name: "panicking-chunk-hook"}}
	config := responseHeadersTestConfig(t, plugin)

	body := serveStreamingResponseWithConfig(t, config, []*schemas.BifrostStreamChunk{
		contentChunk("first"),
		contentChunk("second"),
	})

	if strings.Contains(body, "data: [DONE]") {
		t.Errorf("a stream cut short by a panic must not end with [DONE], got:\n%s", body)
	}
	if !strings.Contains(body, "event: error\n") || !strings.Contains(body, lib.StreamProducerPanicMessage) {
		t.Errorf("a stream cut short by a panic must end with an error frame, got:\n%s", body)
	}
}

// In headers mode every frame on this stream drops extra_fields, and the error frame a
// recovered panic writes must follow the same rule as the other error frames.
func TestStreamingResponsePanicErrorFrameStripsExtraFieldsInHeadersMode(t *testing.T) {
	plugin := &panickingChunkPlugin{fakeResponseHeadersPlugin{name: "panicking-chunk-hook"}}
	config := responseHeadersTestConfig(t, plugin)

	body := serveStreamingResponseWithSetup(t, config, func(reqCtx *fasthttp.RequestCtx) {
		reqCtx.SetUserValue(lib.FastHTTPUserValueExtraFieldsInHeaders, true)
	}, []*schemas.BifrostStreamChunk{contentChunk("first")})

	if !strings.Contains(body, "event: error\n") || !strings.Contains(body, lib.StreamProducerPanicMessage) {
		t.Fatalf("expected the panic error frame, got:\n%s", body)
	}
	if strings.Contains(body, "extra_fields") {
		t.Errorf("headers mode must strip extra_fields from the panic error frame, got:\n%s", body)
	}
}

// A panic in the producer's deferred teardown (the trace completer runs observability
// plugins) happens after the producer's recover, so it is a new panic nothing else
// catches. It must be contained: the stream still ends normally for the client.
func TestStreamingResponseTeardownPanicIsRecovered(t *testing.T) {
	traceRan := make(chan struct{})
	body := serveStreamingResponseWithSetup(t, &lib.Config{}, func(reqCtx *fasthttp.RequestCtx) {
		reqCtx.SetUserValue(schemas.BifrostContextKeyTraceCompleter, func([]schemas.PluginLogEntry) {
			close(traceRan)
			panic("trace completer")
		})
	}, []*schemas.BifrostStreamChunk{contentChunk("hello")})

	if !strings.Contains(body, "data: [DONE]") {
		t.Errorf("a clean stream still ends with [DONE], got:\n%s", body)
	}
	select {
	case <-traceRan:
	case <-time.After(5 * time.Second):
		t.Fatal("trace completer never ran")
	}
}
