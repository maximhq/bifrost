package utils

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math"
	"net"
	"strings"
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

const maxStreamErrorBodySize = 512 << 10

var errStreamErrorBodyTooLarge = errors.New("provider error response body exceeds 512 KiB")

// MaterializeStreamErrorBody buffers a streamed error response up to 512 KiB.
// It returns I/O and decompression failures and detaches the failed stream so
// even a caller that ignores the error cannot read the same body again.
// Buffered responses are unchanged, regardless of the large-response threshold.
func MaterializeStreamErrorBody(ctx *schemas.BifrostContext, resp *fasthttp.Response) *schemas.BifrostError {
	bodyStream := resp.BodyStream()
	if bodyStream == nil {
		return nil
	}
	if body, ok := bodyStream.(*streamBody); ok {
		// A truncated chunked rejection must report its read failure to the
		// error converter. SSE consumers use plain EOF to detect a missing event.
		body.errorBody = true
		// A provider may reject a 2xx response (for example, chat accepts only 200).
		// Rebind a unary body returned for downstream use before reading any bytes.
		if ctx != nil {
			if body.conn.ctx == context.Background() {
				body.conn.ctx = ctx
				body.watcher = startCancelWatcher(ctx, AttemptAbortFromContext(ctx), body.conn.Conn)
			}
			responseBodyIdleTimeout(ctx, body)
		}
	}
	encoding := strings.ToLower(strings.TrimSpace(string(resp.Header.Peek("Content-Encoding"))))
	// Decode a single gzip stream directly. A coding list must be decoded in
	// reverse order, with the same size bound on each intermediate buffer.
	var bodyBytes []byte
	var readErr error
	if encoding == "gzip" || encoding == "x-gzip" {
		encoded := &io.LimitedReader{R: bodyStream, N: maxStreamErrorBodySize + 1}
		gz, err := AcquireGzipReader(encoded)
		if err == nil {
			bodyBytes, err = readLimitedErrorBody(gz)
		} else if err == io.EOF && encoded.N == maxStreamErrorBodySize+1 {
			// The provider labelled an empty rejection as gzip. Let its status parser handle it.
			err = nil
		}
		if encoded.N == 0 {
			err = errStreamErrorBodyTooLarge
		}
		encoded.R = nil
		ReleaseGzipReader(gz)
		readErr = err
	} else {
		bodyBytes, readErr = readLimitedErrorBody(bodyStream)
		if readErr == nil && len(bodyBytes) > 0 && encoding != "" && encoding != "identity" {
			bodyBytes, readErr = decodeContentEncodings(bodyBytes, encoding, readLimitedErrorBody)
		}
	}
	if readErr != nil {
		_ = resp.CloseBodyStream()
		return streamErrorBodyReadError(resp, readErr)
	}
	if encoding != "" && encoding != "identity" {
		resp.Header.Del("Content-Encoding")
	}
	resp.SetBody(bodyBytes)
	return nil
}

func readLimitedErrorBody(r io.Reader) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(r, maxStreamErrorBodySize+1))
	if err == nil && len(body) > maxStreamErrorBodySize {
		return nil, errStreamErrorBodyTooLarge
	}
	return body, err
}

// streamErrorBodyReadError retains the upstream rejection and retry hint when
// its error body cannot be decoded. Interruptions keep their existing classification.
func streamErrorBodyReadError(resp *fasthttp.Response, readErr error) *schemas.BifrostError {
	bifrostErr := largeResponseReadError(readErr)
	if errors.Is(readErr, context.Canceled) || errors.Is(readErr, context.DeadlineExceeded) ||
		errors.Is(readErr, ErrStreamIdleTimeout) || errors.Is(readErr, ErrStreamFirstTokenTimeout) {
		return bifrostErr
	}
	bifrostErr.IsBifrostError = false
	bifrostErr.StatusCode = schemas.Ptr(resp.StatusCode())
	if errors.Is(readErr, errStreamErrorBodyTooLarge) {
		bifrostErr.Error.Message = errStreamErrorBodyTooLarge.Error()
	}
	ApplyRetryAfter(bifrostErr, &resp.Header)
	return bifrostErr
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

	// The provider owns gzip initialization and prefetch. Once it returns a
	// large reader, the HTTP writer owns the remaining reads and can outlive
	// the handler's context. Only the idle bound follows that reader.
	// Configure the socket before cancellation can close it and drop its references.
	idleTimeout := responseBodyIdleTimeout(ctx, bodyStream)
	stopCancellation := SetupStreamCancellation(ctx, bodyStream, logger)
	defer func() {
		if stopCancellation != nil {
			stopCancellation()
		}
	}()
	// Closing the socket to interrupt a prefetch can return a network error.
	// Report the caller's cancellation or deadline in that case.
	readError := func(err error) *schemas.BifrostError {
		closed, _ := ctx.Value(schemas.BifrostContextKeyConnectionClosed).(bool)
		if closed && (errors.Is(err, net.ErrClosed) || errors.Is(err, io.ErrClosedPipe) || errors.Is(err, ErrStreamClosed)) {
			if ctxErr := ctx.Err(); ctxErr != nil {
				err = ctxErr
			} else if AttemptAbortFromContext(ctx).Fired() {
				err = ErrStreamFirstTokenTimeout
			}
		}
		return largeResponseReadError(err)
	}
	gz, reader, wasGzip, decompressErr := decompressBodyStreamIfGzip(resp, bodyStream)
	if decompressErr != nil {
		return nil, false, readError(decompressErr)
	}
	if wasGzip {
		// Content-Length describes the compressed body. Classify by decompressed
		// size through the bounded unknown-length path below, so a payload that is
		// small on the wire cannot be materialized in full past the threshold. The
		// transport then serves it chunked, as it always did for gzip bodies.
		contentLength = -1
	}
	reader, stopIdleTimeout := NewIdleTimeoutReader(reader, bodyStream, idleTimeout, ctx)
	cleanup := func() {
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
			return nil, false, readError(readErr)
		}
		return bodyBytes, false, nil
	}

	// Unknown Content-Length (chunked transfer encoding) — buffer up to responseThreshold
	// to determine if response is truly large. Responses within threshold are returned
	// buffered for normal parsing/logging; only responses exceeding threshold are streamed.
	var prefetchBuf []byte
	if contentLength <= 0 {
		bodyBytes, readErr := io.ReadAll(io.LimitReader(reader, responseThreshold+1))
		if readErr != nil {
			cleanup()
			return nil, false, readError(readErr)
		}
		if int64(len(bodyBytes)) <= responseThreshold {
			cleanup()
			return bodyBytes, false, nil
		}
		prefetchBuf = bodyBytes
	} else {
		// Known large response: prefetch up to 64 KiB for metadata extraction.
		prefetchSize := 64 * 1024
		if ps, ok := ctx.Value(schemas.BifrostContextKeyLargePayloadPrefetchSize).(int); ok && ps > 0 {
			prefetchSize = ps
		}
		prefetchBuf = make([]byte, min(prefetchSize, contentLength))
		// A read can finish the prefix and report a terminal error together.
		// Plain EOF is complete only at the declared end of the whole body.
		for offset := 0; offset < len(prefetchBuf); {
			n, readErr := reader.Read(prefetchBuf[offset:])
			offset += n
			if readErr == nil {
				continue
			}
			if readErr == io.EOF && offset == contentLength {
				break
			}
			cleanup()
			if readErr == io.EOF {
				readErr = io.ErrUnexpectedEOF
			}
			return nil, false, readError(readErr)
		}
	}

	// Complete the ownership transfer before publishing the reader. Cancellation
	// can close the body even when the last prefetch read returned enough bytes.
	stopCancellation()
	stopCancellation = nil
	handoffErr := ctx.Err()
	if handoffErr == nil && AttemptAbortFromContext(ctx).Fired() {
		handoffErr = ErrStreamFirstTokenTimeout
	}
	if idle, ok := reader.(*idleTimeoutReader); ok && idle.fired.Load() && handoffErr == nil {
		handoffErr = ErrStreamIdleTimeout
	}
	if handoffErr != nil {
		cleanup()
		return nil, false, largeResponseReadError(handoffErr)
	}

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
	previewLen := min(len(prefetchBuf), 1048576)
	ctx.SetValue(schemas.BifrostContextKeyLargePayloadResponsePreview, string(trimIncompleteRune(prefetchBuf[:previewLen])))

	return nil, true, nil
}

// largeResponseReadError classifies a failed read of a large-response body. A
// stall caught by the idle timeout is a 504 like any other upstream timeout;
// everything else is the decode error this path always returned.
func largeResponseReadError(readErr error) *schemas.BifrostError {
	if errors.Is(readErr, ErrStreamIdleTimeout) || errors.Is(readErr, context.DeadlineExceeded) {
		return NewBifrostTimeoutError(schemas.ErrProviderRequestTimedOut, readErr)
	}
	if errors.Is(readErr, context.Canceled) {
		return &schemas.BifrostError{
			StatusCode: schemas.Ptr(499),
			Error:      &schemas.ErrorField{Message: schemas.ErrRequestCancelled, Type: schemas.Ptr(schemas.RequestCancelled), Error: readErr},
		}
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

// responseBodyIdleTimeout keeps decoded reads on the same budget as the raw
// socket. An override supplied before the first body read applies to both.
func responseBodyIdleTimeout(ctx *schemas.BifrostContext, stream io.Reader) time.Duration {
	if body, ok := stream.(*streamBody); ok {
		if ctx != nil {
			body.conn.idleTimeout = streamIdleTimeout(ctx, body.conn.idleTimeout)
		}
		return body.conn.idleTimeout
	}
	if ctx == nil {
		return DefaultStreamIdleTimeout
	}
	return GetStreamIdleTimeout(ctx)
}

// WrapStreamingResponseBody hands a streamed response body to the transport as one reader:
// decompressed, failing after the stream idle timeout when the provider stalls, closed when the
// request context ends, and releasing resp on Close. The caller must not release resp itself.
func WrapStreamingResponseBody(ctx *schemas.BifrostContext, resp *fasthttp.Response) *LargeResponseReader {
	idleTimeout := responseBodyIdleTimeout(ctx, resp.BodyStream())
	stopCancellation := SetupStreamCancellation(ctx, resp.BodyStream(), nil)
	reader, releaseGzip := DecompressStreamBody(resp)
	reader, stopIdleTimeout := NewIdleTimeoutReader(reader, resp.BodyStream(), idleTimeout, ctx)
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

	idleTimeout := responseBodyIdleTimeout(ctx, resp.BodyStream())
	reader, releaseGzip := DecompressStreamBody(resp)

	// Wrap reader with idle timeout to detect stalled streams.
	reader, stopIdleTimeout := NewIdleTimeoutReader(reader, resp.BodyStream(), idleTimeout, ctx)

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
