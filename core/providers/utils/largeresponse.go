package utils

import (
	"bytes"
	"errors"
	"io"
	"math"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/bytedance/sonic"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/valyala/fasthttp"
)

// LargeResponseReader wraps an io.Reader and releases the fasthttp response on Close.
// Used by providers to keep the response alive while the transport streams it to the client.
// ctx is held to check BifrostContextKeyConnectionClosed in Close, so a mid-stream
// cancellation that already tore down the underlying fasthttp conn does not double-release.
type LargeResponseReader struct {
	io.Reader
	Resp     *fasthttp.Response
	ctx      *schemas.BifrostContext
	cleanup  func()
	consumed bool // true after Read returns io.EOF, body fully consumed through Reader chain
}

// Read delegates to the wrapped Reader and tracks EOF so Close() can skip
// a redundant (and potentially blocking) drain of the body stream.
func (r *LargeResponseReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if err == io.EOF {
		r.consumed = true
	}
	return n, err
}

// Close drains any unconsumed body stream and releases the underlying fasthttp
// response back to the pool. Draining prevents "whitespace in header" errors on
// connection reuse when the client disconnects before the full response is consumed
// (see: fasthttp#1743).
//
// When the body was already fully consumed through the Reader chain (consumed == true),
// the drain is skipped. For identity-encoded responses (no Content-Length), the body
// stream is a fasthttp closeReader that blocks until the TCP connection closes — which
// can take minutes if the upstream server keeps the connection alive.
func (r *LargeResponseReader) Close() error {
	if r == nil || r.Resp == nil {
		return nil
	}
	// Run cleanup first so SetupStreamCancellation's goroutine settles (close(done); <-closed)
	// before we read BifrostContextKeyConnectionClosed. The goroutine's done-branch can set the
	// flag when ctx.Err() != nil, so checking it before cleanup would miss that interleaving and
	// fall through to fasthttp.ReleaseResponse on an already-torn-down conn (nil-deref in connsCleaner).
	if r.cleanup != nil {
		r.cleanup()
		r.cleanup = nil
	}
	if r.ctx != nil {
		if closed, ok := r.ctx.Value(schemas.BifrostContextKeyConnectionClosed).(bool); ok && closed {
			r.Resp = nil
			return nil
		}
	}
	if !r.consumed {
		if bodyStream := r.Resp.BodyStream(); bodyStream != nil {
			_, _ = io.Copy(io.Discard, bodyStream)
			if closer, ok := bodyStream.(io.Closer); ok {
				_ = closer.Close()
			}
		}
	}
	fasthttp.ReleaseResponse(r.Resp)
	r.Resp = nil
	return nil
}

// BuildLargeResponseClient creates a streaming-enabled fasthttp client for large response detection.
// The client caps buffering at the threshold and enables response body streaming.
//
// ReadTimeout/WriteTimeout are kept from base: with response streaming on, the
// context-aware transport applies them to the wait for response headers only and
// lifts them once headers arrive, so a large body may still take arbitrarily long
// to download while a silent upstream times out (maximhq/bifrost#7034). Idle
// detection on stalled streams is handled separately (see NewIdleTimeoutReader /
// SetupStreamingPassthrough). MaxConnDuration is zeroed as before.
func BuildLargeResponseClient(base *fasthttp.Client, responseThreshold int64) *fasthttp.Client {
	client := CloneFastHTTPClientConfig(base)
	if responseThreshold > 0 && responseThreshold <= int64(math.MaxInt) {
		client.MaxResponseBodySize = int(responseThreshold)
	}
	client.StreamResponseBody = true
	client.MaxConnDuration = 0
	if client.Transport == nil {
		client.Transport = NewContextTransport()
	}
	return client
}

// PrepareResponseStreaming configures response body streaming when a large response
// threshold is set in context. Returns the client to use for MakeRequestWithContext.
// When threshold > 0: sets resp.StreamBody = true and returns a streaming-enabled client.
// When threshold <= 0: returns the original client unchanged (no-op for feature-off path).
func PrepareResponseStreaming(ctx *schemas.BifrostContext, client *fasthttp.Client, resp *fasthttp.Response) *fasthttp.Client {
	responseThreshold, _ := ctx.Value(schemas.BifrostContextKeyLargeResponseThreshold).(int64)
	if responseThreshold <= 0 {
		return client
	}
	resp.StreamBody = true
	return BuildLargeResponseClient(client, responseThreshold)
}

// maxStreamErrorBodyBytes caps how much of a streamed error body is read: 512 KiB.
const maxStreamErrorBodyBytes = 512 * 1024

// streamErrorBodyUnreadable is the body set on resp when a streamed error body
// could not be read to its end.
const streamErrorBodyUnreadable = "the provider's error response body could not be read: the upstream stopped sending or the request ended"

// errUnboundableEncoding refuses a streamed error body whose Content-Encoding the
// bounded reader cannot decode, so its decoded size cannot be bounded.
var errUnboundableEncoding = errors.New("the error body's content encoding cannot be decoded within the bound")

// MaterializeStreamErrorBody reads a streamed error body into resp so that resp.Body()
// returns the error payload for parsing. No-op when resp has no body stream (response
// streaming off, or a body already read). Every read, a decoder's header read
// included, is bounded by the stream idle timeout and ends when the request is
// cancelled or the attempt's first-token deadline fires. The guard belongs to this read
// alone: it neither consults nor sets the request-wide connection-closed claim, so a
// retry on the same context reads its own body. A gzip, deflate, br or zstd body is
// decoded here, so the bound holds for the decoded bytes the provider parser reads, and
// resp keeps no Content-Encoding; any other encoding is refused. On success at most
// maxStreamErrorBodyBytes decoded bytes are kept. On failure the connection is marked to
// close and the body is a fixed message. The body stream is closed exactly once,
// through resp, which then holds the body bytes and no stream.
func MaterializeStreamErrorBody(ctx *schemas.BifrostContext, resp *fasthttp.Response) {
	bodyStream := resp.BodyStream()
	if bodyStream == nil {
		return
	}
	guard := newErrorBodyGuard(ctx, bodyStream, func() { _ = resp.CloseBodyStream() }, GetStreamIdleTimeout(ctx))
	bodyBytes, readErr := readDecodedErrorBody(resp, guard)
	failed := guard.stop() || readErr != nil
	// The body is plaintext from here, the fixed message included.
	resp.Header.Del("Content-Encoding")
	if failed {
		resp.SetConnectionClose()
		resp.SetBodyString(streamErrorBodyUnreadable)
		return
	}
	resp.SetBody(bodyBytes)
}

// ReadStreamErrorBodyHTTP is MaterializeStreamErrorBody for a net/http response
// body: it reads at most maxStreamErrorBodyBytes of body, each read bounded by the
// stream idle timeout and ended by the request's cancellation or the attempt's
// first-token deadline, without the request-wide connection-closed claim. It closes
// body exactly once, itself or through the guard. When the read fails it returns the
// fixed message streamErrorBodyUnreadable in place of the body. The caller resolves
// the idle timeout (SetStreamIdleTimeoutIfEmpty) before calling it.
func ReadStreamErrorBodyHTTP(ctx *schemas.BifrostContext, body io.ReadCloser) []byte {
	guard := newErrorBodyGuard(ctx, body, func() { _ = body.Close() }, GetStreamIdleTimeout(ctx))
	data, readErr := io.ReadAll(io.LimitReader(guard, maxStreamErrorBodyBytes))
	closedByGuard := guard.stop()
	if !closedByGuard {
		_ = body.Close()
	}
	if closedByGuard || readErr != nil {
		return []byte(streamErrorBodyUnreadable)
	}
	return data
}

// readDecodedErrorBody reads at most maxStreamErrorBodyBytes decoded bytes from r,
// decoding it per resp's Content-Encoding (none, gzip, deflate, br or zstd). Any other
// encoding, a list of several included, is refused with errUnboundableEncoding.
func readDecodedErrorBody(resp *fasthttp.Response, r io.Reader) ([]byte, error) {
	limited := func(src io.Reader) ([]byte, error) {
		return io.ReadAll(io.LimitReader(src, maxStreamErrorBodyBytes))
	}
	switch strings.ToLower(strings.TrimSpace(string(resp.Header.Peek("Content-Encoding")))) {
	case "", "identity":
		return limited(r)
	case "gzip", "x-gzip":
		gz, err := AcquireGzipReader(r)
		defer ReleaseGzipReader(gz)
		if err != nil {
			return nil, err
		}
		return limited(gz)
	case "deflate":
		fr, err := AcquireFlateReader(r)
		defer ReleaseFlateReader(fr)
		if err != nil {
			return nil, err
		}
		return limited(fr)
	case "br":
		br := AcquireBrotliReader(r)
		defer ReleaseBrotliReader(br)
		return limited(br)
	case "zstd":
		dec, err := AcquireZstdDecoder(r)
		defer ReleaseZstdDecoder(dec)
		if err != nil {
			return nil, err
		}
		return limited(dec)
	default:
		return nil, errUnboundableEncoding
	}
}

// errorBodyGuard bounds the reads of one streamed error body: a read that waits longer
// than the idle timeout, the whole body taking longer than errorBodyTotalIdles idle
// timeouts (an upstream that trickles bytes just inside the idle timeout), the request
// ending, or the attempt's first-token deadline firing closes the body stream, which
// unblocks the read. It holds its own state, never
// the context's connection-closed claim. It closes through closeStream, which belongs
// to the stream's one owner (resp.CloseBodyStream for a fasthttp response, so a later
// body replacement finds nothing to close), and after stop nothing it started can close
// anything: a timer callback that was already queued, or that belongs to an earlier
// read, finds the guard stopped or the read's deadline not yet reached.
type errorBodyGuard struct {
	closeStream func()
	stream      io.Reader
	idle        time.Duration
	mu          sync.Mutex
	timer       *time.Timer
	deadline    time.Time // when the current read times out
	reading     bool
	stopped     bool
	closed      bool
	done        chan struct{}
	watching    chan struct{}
}

// errorBodyTotalIdles is how many idle timeouts reading a whole error body may take.
const errorBodyTotalIdles = 3

// newErrorBodyGuard starts the guard; stop must be called once the read is over. The
// whole read is given errorBodyTotalIdles times idle from here.
func newErrorBodyGuard(ctx *schemas.BifrostContext, stream io.Reader, closeStream func(), idle time.Duration) *errorBodyGuard {
	g := &errorBodyGuard{closeStream: closeStream, stream: stream, idle: idle, done: make(chan struct{}), watching: make(chan struct{})}
	abort := AttemptAbortFromContext(ctx)
	var totalDone <-chan time.Time
	var total *time.Timer
	if idle > 0 {
		total = time.NewTimer(errorBodyTotalIdles * idle)
		totalDone = total.C
	}
	go func() {
		defer close(g.watching)
		if total != nil {
			defer total.Stop()
		}
		abortDone, abortStopped := abort.Done(), abort.Stopped()
		for {
			select {
			case <-ctx.Done():
				g.close()
			case <-totalDone:
				// The body did not arrive in full within its total deadline.
				g.close()
			case <-abortDone:
				// The attempt missed its first-token deadline; the request stays live for a fallback.
				g.close()
			case <-abortStopped:
				abortDone, abortStopped = nil, nil
				continue
			case <-g.done:
			}
			return
		}
	}()
	return g
}

// Read reads from the stream with the idle timer armed only while the read waits.
func (g *errorBodyGuard) Read(p []byte) (int, error) {
	g.mu.Lock()
	if g.closed || g.stopped {
		g.mu.Unlock()
		return 0, ErrStreamIdleTimeout
	}
	g.reading = true
	g.deadline = time.Now().Add(g.idle)
	if g.timer == nil {
		g.timer = time.AfterFunc(g.idle, g.onTimeout)
	} else {
		g.timer.Reset(g.idle)
	}
	g.mu.Unlock()
	n, err := g.stream.Read(p)
	g.mu.Lock()
	g.reading = false
	g.timer.Stop()
	if g.closed && err == nil {
		err = ErrStreamIdleTimeout
	}
	g.mu.Unlock()
	return n, err
}

// onTimeout closes the stream when a read is still waiting past its deadline. A
// callback queued before the timer was stopped or reset, or after stop, does nothing.
func (g *errorBodyGuard) onTimeout() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.stopped || !g.reading || time.Now().Before(g.deadline) {
		return
	}
	g.closeLocked()
}

// close closes the stream once, unless the guard has stopped.
func (g *errorBodyGuard) close() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.closeLocked()
}

// closeLocked closes the stream through its owner's closeStream. The caller holds g.mu.
func (g *errorBodyGuard) closeLocked() {
	if g.closed || g.stopped {
		return
	}
	g.closed = true
	defer func() {
		if rec := recover(); rec != nil {
			getLogger().Debug("recovered panic closing a stalled error body: %v", rec)
		}
	}()
	g.closeStream()
}

// stop ends the guard: from here neither the timer nor the watcher closes anything. It
// waits for the watcher and reports whether the guard closed the stream (the read timed
// out, the request ended or the attempt's deadline fired).
func (g *errorBodyGuard) stop() bool {
	g.mu.Lock()
	g.stopped = true
	if g.timer != nil {
		g.timer.Stop()
	}
	closed := g.closed
	g.mu.Unlock()
	close(g.done)
	<-g.watching
	return closed
}

// FinalizeResponseWithLargeDetection processes the response body with optional large response
// detection. Takes ownership semantics: when isLargeResponse is true, the caller must NOT
// release resp (it's wrapped in a reader stored in context). When false, resp is unchanged
// and the caller should release as normal.
//
// Returns:
//   - (body, false, nil) — normal path; body ready for parsing; resp NOT released.
//   - (nil, true, nil) — large response detected; context keys set for streaming;
//     caller must set respOwned = false.
//   - (nil, false, err) — error; resp NOT released.
func FinalizeResponseWithLargeDetection(
	ctx *schemas.BifrostContext,
	resp *fasthttp.Response,
	logger schemas.Logger,
) (body []byte, isLarge bool, finalizeErr *schemas.BifrostError) {
	// "response-finalize" overhead phase: reading, decompressing (gzip/br/zstd), and
	// copying the provider response body is payload-scaled work. Nil-safe; folds away
	// when no trace is active.
	if ft, fh := startPhaseSpan(ctx, "response-finalize"); ft != nil {
		defer func() {
			if finalizeErr != nil {
				ft.EndSpan(fh, schemas.SpanStatusError, "response finalize failed")
			} else {
				ft.EndSpan(fh, schemas.SpanStatusOk, "")
			}
		}()
	}

	responseThreshold, _ := ctx.Value(schemas.BifrostContextKeyLargeResponseThreshold).(int64)

	// No threshold — normal buffered read (feature-off path)
	if responseThreshold <= 0 {
		body, err := CheckAndDecodeBody(resp)
		if err != nil {
			return nil, false, NewBifrostOperationError(schemas.ErrProviderResponseDecode, err)
		}
		// CheckAndDecodeBody already returns an owned copy, safe after release.
		return body, false, nil
	}

	contentLength := resp.Header.ContentLength()

	bodyStream := resp.BodyStream()
	if bodyStream == nil {
		// No stream available — fall back to buffered read
		if logger != nil && contentLength > 0 && int64(contentLength) > responseThreshold {
			logger.Warn("large-response fallback to buffered path: content_length=%d threshold=%d body_stream_nil=true", contentLength, responseThreshold)
		}
		body, err := CheckAndDecodeBody(resp)
		if err != nil {
			return nil, false, NewBifrostOperationError(schemas.ErrProviderResponseDecode, err)
		}
		return body, false, nil
	}

	// Every read below touches the upstream socket, whose deadline the transport
	// lifted once the headers arrived (see contextTransport). Bound each read with
	// the stream idle timeout and close the socket on cancellation, exactly as
	// SetupStreamingPassthrough does for streamed bodies, so a stalled upstream can
	// pin neither the provider worker during the prefetch nor the transport writer
	// draining the LargeResponseReader afterwards. Decompression is set up once so
	// the prefetched bytes and the streamed remainder share one gzip reader.
	gz, reader, wasGzip := decompressBodyStreamIfGzip(resp, bodyStream)
	if wasGzip {
		// Content-Length describes the compressed body. Classify by decompressed
		// size through the bounded unknown-length path below, so a payload that is
		// small on the wire cannot be materialized in full past the threshold. The
		// transport then serves it chunked, as it always did for gzip bodies.
		contentLength = -1
	}
	reader, stopIdleTimeout := NewIdleTimeoutReader(reader, bodyStream, GetStreamIdleTimeout(ctx), ctx)
	stopCancellation := SetupStreamCancellation(ctx, bodyStream, logger)
	cleanup := func() {
		stopCancellation()
		stopIdleTimeout()
		if wasGzip {
			ReleaseGzipReader(gz)
		}
	}

	// Known small response — read from stream, return body for normal parsing
	if contentLength > 0 && int64(contentLength) <= responseThreshold {
		bodyBytes, readErr := io.ReadAll(reader)
		cleanup()
		if readErr != nil {
			return nil, false, largeResponseReadError(readErr)
		}
		return bodyBytes, false, nil
	}

	// Unknown Content-Length (chunked transfer encoding) — buffer up to responseThreshold
	// to determine if response is truly large. Responses within threshold are returned
	// buffered for normal parsing/logging; only responses exceeding threshold are streamed.
	if contentLength <= 0 {
		bodyBytes, readErr := io.ReadAll(io.LimitReader(reader, responseThreshold+1))
		if readErr != nil {
			cleanup()
			return nil, false, largeResponseReadError(readErr)
		}
		if int64(len(bodyBytes)) <= responseThreshold {
			cleanup()
			return bodyBytes, false, nil
		}
		// Exceeds threshold without Content-Length — set up large response streaming.
		combinedReader := io.MultiReader(bytes.NewReader(bodyBytes), reader)
		closableReader := &LargeResponseReader{
			Reader:  combinedReader,
			Resp:    resp,
			ctx:     ctx,
			cleanup: cleanup,
		}
		ctx.SetValue(schemas.BifrostContextKeyLargeResponseMode, true)
		ctx.SetValue(schemas.BifrostContextKeyLargeResponseReader, closableReader)
		ctx.SetValue(schemas.BifrostContextKeyLargeResponseContentLength, contentLength)
		if ct := string(resp.Header.ContentType()); ct != "" {
			ctx.SetValue(schemas.BifrostContextKeyLargeResponseContentType, ct)
		}
		previewLen := min(len(bodyBytes), 1048576)
		ctx.SetValue(schemas.BifrostContextKeyLargePayloadResponsePreview, string(trimIncompleteRune(bodyBytes[:previewLen])))
		return nil, true, nil
	}

	// Known large response (Content-Length > threshold, never gzip: that was
	// reclassified above) — prefetch first 64KB for metadata extraction, then
	// stream the rest without full materialization.
	prefetchSize := 64 * 1024 // default
	if ps, ok := ctx.Value(schemas.BifrostContextKeyLargePayloadPrefetchSize).(int); ok && ps > 0 {
		prefetchSize = ps
	}
	prefetchBuf := make([]byte, prefetchSize)
	n, readErr := io.ReadFull(reader, prefetchBuf)
	if readErr != nil && readErr != io.EOF && readErr != io.ErrUnexpectedEOF {
		cleanup()
		return nil, false, largeResponseReadError(readErr)
	}
	prefetchBuf = prefetchBuf[:n]

	combinedReader := io.MultiReader(bytes.NewReader(prefetchBuf), reader)
	closableReader := &LargeResponseReader{
		Reader:  combinedReader,
		Resp:    resp,
		ctx:     ctx,
		cleanup: cleanup,
	}

	ctx.SetValue(schemas.BifrostContextKeyLargeResponseMode, true)
	ctx.SetValue(schemas.BifrostContextKeyLargeResponseReader, closableReader)
	ctx.SetValue(schemas.BifrostContextKeyLargeResponseContentLength, contentLength)
	if ct := string(resp.Header.ContentType()); ct != "" {
		ctx.SetValue(schemas.BifrostContextKeyLargeResponseContentType, ct)
	}
	previewLen := min(n, 1048576)
	ctx.SetValue(schemas.BifrostContextKeyLargePayloadResponsePreview, string(trimIncompleteRune(prefetchBuf[:previewLen])))

	return nil, true, nil
}

// largeResponseReadError classifies a failed read of a large-response body. A
// stall caught by the idle timeout is a 504 like any other upstream timeout;
// everything else is the decode error this path always returned.
func largeResponseReadError(readErr error) *schemas.BifrostError {
	if errors.Is(readErr, ErrStreamIdleTimeout) {
		return NewBifrostTimeoutError(schemas.ErrProviderRequestTimedOut, readErr)
	}
	return NewBifrostOperationError(schemas.ErrProviderResponseDecode, readErr)
}

// ParseOpenAIUsageFromBytes parses OpenAI-format usage from raw JSON bytes into BifrostLLMUsage.
// Handles both Chat Completions (prompt_tokens/completion_tokens) and Responses API
// (input_tokens/output_tokens) field names. Expects the "usage" object bytes directly,
// not the full response body.
func ParseOpenAIUsageFromBytes(data []byte) *schemas.BifrostLLMUsage {
	var usage struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
		TotalTokens      int `json:"total_tokens"`
		// Responses API uses different field names
		InputTokens  int `json:"input_tokens"`
		OutputTokens int `json:"output_tokens"`
	}
	if err := sonic.Unmarshal(data, &usage); err != nil {
		return nil
	}

	result := &schemas.BifrostLLMUsage{}
	if usage.PromptTokens > 0 {
		result.PromptTokens = usage.PromptTokens
	} else if usage.InputTokens > 0 {
		result.PromptTokens = usage.InputTokens
	}
	if usage.CompletionTokens > 0 {
		result.CompletionTokens = usage.CompletionTokens
	} else if usage.OutputTokens > 0 {
		result.CompletionTokens = usage.OutputTokens
	}
	if usage.TotalTokens > 0 {
		result.TotalTokens = usage.TotalTokens
	} else {
		result.TotalTokens = result.PromptTokens + result.CompletionTokens
	}

	if result.TotalTokens == 0 {
		return nil
	}
	return result
}

// WrapStreamingResponseBody hands a streamed response body to the transport as one reader:
// decompressed, failing after the stream idle timeout when the provider stalls, closed when the
// request context ends, and releasing resp on Close. The caller must not release resp itself.
func WrapStreamingResponseBody(ctx *schemas.BifrostContext, resp *fasthttp.Response) *LargeResponseReader {
	reader, releaseGzip := DecompressStreamBody(resp)
	reader, stopIdleTimeout := NewIdleTimeoutReader(reader, resp.BodyStream(), GetStreamIdleTimeout(ctx), ctx)
	stopCancellation := SetupStreamCancellation(ctx, resp.BodyStream(), nil)
	return &LargeResponseReader{
		Reader: reader,
		Resp:   resp,
		ctx:    ctx,
		cleanup: func() {
			stopCancellation()
			stopIdleTimeout()
			releaseGzip()
		},
	}
}

// SetupStreamingPassthrough configures large response passthrough for streaming
// responses when large payload mode is active. Wraps the response body stream
// in a LargeResponseReader and sets context keys for the transport layer.
// Returns true if passthrough was set up. When true, the caller should return
// a closed channel and must NOT release resp — it's owned by the reader in context.
func SetupStreamingPassthrough(ctx *schemas.BifrostContext, resp *fasthttp.Response) bool {
	isLargePayload, _ := ctx.Value(schemas.BifrostContextKeyLargePayloadMode).(bool)
	if !isLargePayload {
		return false
	}

	reader, releaseGzip := DecompressStreamBody(resp)

	// Wrap reader with idle timeout to detect stalled streams.
	reader, stopIdleTimeout := NewIdleTimeoutReader(reader, resp.BodyStream(), GetStreamIdleTimeout(ctx), ctx)

	// Wire cancellation to the raw fasthttp body. On a mid-stream client disconnect this fires
	// wce.CloseWithError(ctx.Err()) to unblock the transport's Read and sets
	// BifrostContextKeyConnectionClosed so LargeResponseReader.Close skips the double release.
	// logger arg is unused inside SetupStreamCancellation (uses package getLogger), nil is safe.
	stopCancellation := SetupStreamCancellation(ctx, resp.BodyStream(), nil)

	closableReader := &LargeResponseReader{
		Reader: reader,
		Resp:   resp,
		ctx:    ctx,
		cleanup: func() {
			stopCancellation()
			stopIdleTimeout()
			releaseGzip()
		},
	}

	ctx.SetValue(schemas.BifrostContextKeyLargeResponseMode, true)
	ctx.SetValue(schemas.BifrostContextKeyLargeResponseReader, closableReader)
	if ct := string(resp.Header.ContentType()); ct != "" {
		ctx.SetValue(schemas.BifrostContextKeyLargeResponseContentType, ct)
	}
	return true
}

// trimIncompleteRune drops a trailing partial UTF-8 sequence that a cut by byte
// count left behind, so a preview of text ends on a character boundary. Bytes
// that were never valid UTF-8 (binary bodies) are left alone.
func trimIncompleteRune(b []byte) []byte {
	for i := len(b) - 1; i >= 0 && i >= len(b)-utf8.UTFMax; i-- {
		if utf8.RuneStart(b[i]) {
			if !utf8.FullRune(b[i:]) {
				return b[:i]
			}
			return b
		}
	}
	return b
}
