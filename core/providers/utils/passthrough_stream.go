package utils

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"time"

	"github.com/bytedance/sonic"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/valyala/fasthttp"
)

// PassthroughStreamParams configures StreamPassthrough.
type PassthroughStreamParams struct {
	StatusCode int
	Headers    map[string]string
	Path       string
	// RawRequest is attached to the final chunk only (the streaming accumulator reads it there).
	RawRequest []byte
	// CancellationBody is forwarded to cancellation/timeout handlers.
	CancellationBody []byte
	StartTime        time.Time
	// UseTerminalDetector finalizes the stream early when a terminal marker (finishReason)
	// appears in a framed event — for providers (Gemini/Vertex) that emit it before the HTTP
	// body closes.
	UseTerminalDetector bool
	// EndsStream finalizes the stream early on a provider-specific end event, for clients that
	// hang up on that event before the upstream body closes (Codex on response.completed).
	EndsStream func(event []byte) bool
	// CompletesStream reports whether an event is the provider's last event of a complete stream.
	CompletesStream func(event []byte) bool
	// SkipFraming forwards the bytes without scanning them for SSE frames, for binary or otherwise
	// unframed streams (an AWS event stream) where there is no usage to observe and a "\n\n" byte
	// pair means nothing.
	SkipFraming bool
	Logger      schemas.Logger
	// HasUsage is an optional cheap gjson presence check: it returns true only when an event
	// carries a usage field worth parsing. When set, Observe is skipped (no full unmarshal) for
	// events that fail it — the common case on long streams (content deltas, pings). When nil,
	// every event is passed to Observe.
	HasUsage func(event []byte) bool
	// Observe is called once per complete SSE data event (JSON payload) as it streams, and
	// returns the running usage (nil when the event adds nothing). The last non-nil value is
	// attached to the final chunk. Implementations populate usage directly from the event —
	// no full response body is retained.
	Observe func(event []byte) *schemas.BifrostPassthroughUsage
	// Finalize, when set, completes the final response of a successful stream once it ends: it may
	// name the model the stream reported running, or move the observed usage onto a provider job.
	Finalize func(resp *schemas.BifrostPassthroughResponse)
}

// StreamPassthrough runs the shared passthrough streaming loop. It forwards each raw upstream
// chunk to the client unchanged (byte-exact, unbounded — forwarding never depends on usage
// parsing), and in parallel frames complete SSE events into a bounded buffer, feeding each to
// params.Observe to build usage incrementally. On a terminal marker or EOF it emits the final
// chunk carrying RawRequest + the observed usage. No full response body is accumulated.
//
// When params.CompletesStream is set, a successful stream whose body ends before an event it
// accepts ends with the truncation error instead of the final chunk: an upstream that closes on a
// chunk boundary reads as a plain io.EOF, so the protocol's last event is the only completion signal.
//
// This owns the idle-timeout wrapper, cancellation hookup, response release, and goroutine.
func StreamPassthrough(
	ctx *schemas.BifrostContext,
	postHookRunner schemas.PostHookRunner,
	postHookSpanFinalizer func(context.Context),
	resp *fasthttp.Response,
	rawBodyStream io.Reader,
	params PassthroughStreamParams,
) chan *schemas.BifrostStreamChunk {
	return streamPassthrough(ctx, postHookRunner, postHookSpanFinalizer, func() { ReleaseStreamingResponse(ctx, resp) }, rawBodyStream, params)
}

// StreamPassthroughHTTP is StreamPassthrough for providers built on net/http (Bedrock): the response
// body is closed instead of a fasthttp response being released, and everything else - idle timeout,
// cancellation, byte-exact forwarding, post hooks - is the same loop.
func StreamPassthroughHTTP(
	ctx *schemas.BifrostContext,
	postHookRunner schemas.PostHookRunner,
	postHookSpanFinalizer func(context.Context),
	body io.ReadCloser,
	params PassthroughStreamParams,
) chan *schemas.BifrostStreamChunk {
	return streamPassthrough(ctx, postHookRunner, postHookSpanFinalizer, func() { _ = body.Close() }, body, params)
}

// streamPassthrough is the loop behind StreamPassthrough and StreamPassthroughHTTP; release frees the upstream body.
func streamPassthrough(
	ctx *schemas.BifrostContext,
	postHookRunner schemas.PostHookRunner,
	postHookSpanFinalizer func(context.Context),
	release func(),
	rawBodyStream io.Reader,
	params PassthroughStreamParams,
) chan *schemas.BifrostStreamChunk {
	// Wrap reader with idle timeout to detect stalled streams.
	bodyStream, stopIdleTimeout := NewIdleTimeoutReader(rawBodyStream, rawBodyStream, GetStreamIdleTimeout(ctx), ctx)
	// Cancellation must close the raw stream to unblock reads.
	stopCancellation := SetupStreamCancellation(ctx, rawBodyStream, params.Logger)

	extraFields := schemas.BifrostResponseExtraFields{
		ProviderResponseHeaders: params.Headers,
		PassthroughPath:         params.Path,
	}

	ch := make(chan *schemas.BifrostStreamChunk, schemas.DefaultStreamBufferSize)
	go func() {
		defer EnsureStreamFinalizerCalled(ctx, postHookSpanFinalizer)
		defer func() {
			if ctx.Err() == context.Canceled {
				HandleStreamCancellation(ctx, postHookRunner, ch, params.Logger, postHookSpanFinalizer, params.CancellationBody)
			} else if ctx.Err() == context.DeadlineExceeded {
				HandleStreamTimeout(ctx, postHookRunner, ch, params.Logger, postHookSpanFinalizer, params.CancellationBody)
			}
			CloseStream(ctx, ch)
		}()
		defer RecoverStreamPanic(ctx, postHookRunner, ch, params.Logger, postHookSpanFinalizer)
		defer release()
		defer stopIdleTimeout()
		defer stopCancellation()

		var pending bytes.Buffer
		var usage *schemas.BifrostPassthroughUsage
		completed := false
		// Each forwarded chunk is stamped like a typed stream chunk: accumulators fed by several
		// plugins de-duplicate on ChunkIndex, and telemetry reads per-chunk latency.
		chunkIndex := 0
		lastChunkTime := params.StartTime

		success := params.StatusCode >= 200 && params.StatusCode < 300

		observe := func(payload []byte) (terminal bool) {
			if len(bytes.TrimSpace(payload)) == 0 {
				return false
			}
			if params.CompletesStream != nil && !completed && params.CompletesStream(payload) {
				completed = true
			}
			// Cheap gjson gate: only fully parse events that actually carry usage.
			if success && params.Observe != nil && (params.HasUsage == nil || params.HasUsage(payload)) {
				if u := params.Observe(payload); u != nil {
					usage = u
				}
			}
			if params.EndsStream != nil && params.EndsStream(payload) {
				// Upstream may keep the body open after the end event; release must abandon it, not drain it.
				ctx.SetValue(schemas.BifrostContextKeyStreamParkedAfterFinish, true)
				return true
			}
			return params.UseTerminalDetector && isTerminalSSEPayload(payload)
		}

		// observeUndelimited handles streams that carry no SSE framing. Vertex
		// :streamGenerateContent?alt=json sends the whole response as a single JSON array, so no
		// "\n\n" delimiter ever arrives and drainFrames' loop never fires. Once the buffer holds a
		// complete JSON value, each array element is observed like an SSE event.
		observeUndelimited := func(payload []byte) bool {
			p := bytes.TrimSpace(payload)
			if len(p) == 0 {
				return false
			}
			// Cheap gate before the full parse: a complete JSON value ends in ] or }.
			if last := p[len(p)-1]; last != ']' && last != '}' {
				return false
			}
			if p[0] == '[' {
				var elems []json.RawMessage
				if sonic.Unmarshal(p, &elems) != nil {
					return false
				}
				terminal := false
				for _, elem := range elems {
					if observe(elem) {
						terminal = true
					}
				}
				return terminal
			}
			var obj map[string]any
			if sonic.Unmarshal(p, &obj) != nil {
				return false
			}
			return observe(p)
		}

		// drainFrames extracts every complete SSE event currently buffered and observes each.
		// Returns true when a terminal event is seen.
		drainFrames := func() bool {
			for {
				data := pending.Bytes()
				idx, delimLen := findFirstSSEFrameDelimiter(data)
				if idx < 0 {
					break
				}
				frame := append([]byte(nil), data[:idx]...)
				pending.Next(idx + delimLen)
				if observe(extractSSEDataPayload(frame)) {
					return true
				}
			}
			if params.UseTerminalDetector && observeUndelimited(pending.Bytes()) {
				return true
			}
			// Bound the buffer. A single SSE event can be large — e.g. an
			// image_generation.completed event carries the full base64 image with `usage` at
			// its tail, so the whole event must be buffered to read usage. Match the native SSE
			// scanner's per-line ceiling (sseMaxBufSize). Only when an undelimited event exceeds
			// that do we drop to the last frame boundary (or reset) to stay bounded.
			if pending.Len() > sseMaxBufSize {
				drain := pending.Bytes()
				if idx, delimLen := findLastSSEFrameDelimiter(drain); idx >= 0 {
					pending.Next(idx + delimLen)
				} else {
					pending.Reset()
				}
			}
			return false
		}

		finalize := func() {
			ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
			extraFields.ChunkIndex = chunkIndex
			extraFields.Latency = time.Since(params.StartTime).Milliseconds()
			extraFields.RawRequest = params.RawRequest
			final := &schemas.BifrostPassthroughResponse{
				StatusCode:       params.StatusCode,
				Headers:          params.Headers,
				ExtraFields:      extraFields,
				PassthroughUsage: usage,
			}
			if params.Finalize != nil && success {
				params.Finalize(final)
			}
			ProcessAndSendResponse(ctx, postHookRunner, &schemas.BifrostResponse{PassthroughResponse: final}, ch, postHookSpanFinalizer)
		}

		buf := make([]byte, 4096)
		for {
			n, readErr := bodyStream.Read(buf)
			if n > 0 {
				chunk := make([]byte, n)
				copy(chunk, buf[:n])
				extraFields.ChunkIndex = chunkIndex
				extraFields.Latency = time.Since(lastChunkTime).Milliseconds()
				lastChunkTime = time.Now()
				chunkIndex++
				// Forward the raw chunk to the client unchanged.
				ProcessAndSendResponse(ctx, postHookRunner, &schemas.BifrostResponse{
					PassthroughResponse: &schemas.BifrostPassthroughResponse{
						StatusCode:  params.StatusCode,
						Headers:     params.Headers,
						Body:        chunk,
						ExtraFields: extraFields,
					},
				}, ch, postHookSpanFinalizer)

				if !params.SkipFraming {
					pending.Write(chunk)
					if drainFrames() {
						finalize()
						return
					}
				}
			}
			if readErr == io.EOF {
				// Flush a trailing event not terminated by a delimiter.
				if pending.Len() > 0 {
					observe(extractSSEDataPayload(pending.Bytes()))
				}
				if success && params.CompletesStream != nil && !completed {
					// Bill the usage the relayed events already reported, as a typed stream does, at the
					// tier that served it: the bare usage billed on an error carries speed, inference
					// geography and per-pass usage itself.
					if usage != nil && usage.LLMUsage != nil && ctx.Value(schemas.BifrostContextKeyStreamAccumulatedUsage) == nil {
						billed := *usage.LLMUsage
						if billed.Speed == nil {
							billed.Speed = usage.Speed
						}
						if billed.InferenceGeo == nil {
							billed.InferenceGeo = usage.InferenceGeo
						}
						if len(billed.Iterations) == 0 {
							billed.Iterations = usage.Iterations
						}
						ctx.SetValue(schemas.BifrostContextKeyStreamAccumulatedUsage, &billed)
					}
					SendStreamTruncatedError(ctx, postHookRunner, ch, params.Logger, postHookSpanFinalizer, params.RawRequest)
					return
				}
				finalize()
				return
			}
			if readErr != nil {
				if ctx.Err() != nil {
					return // let defer handle cancel/timeout
				}
				ctx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
				extraFields.Latency = time.Since(params.StartTime).Milliseconds()
				ProcessAndSendError(ctx, postHookRunner, readErr, ch, params.Logger, postHookSpanFinalizer)
				return
			}
		}
	}()

	return ch
}

// isTerminalSSEPayload reports whether a framed SSE data payload signals stream completion
// via [DONE] or a finishReason/usage terminal marker. Passthrough forwards raw bytes and never
// runs the native SSE readers, so [DONE] must be recognized here.
func isTerminalSSEPayload(payload []byte) bool {
	p := bytes.TrimSpace(payload)
	if len(p) == 0 {
		return false
	}
	if bytes.Equal(p, sseDoneMarker) {
		return true
	}
	return hasFinishReasonMarker(p)
}
