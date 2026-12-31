package utils

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http/httputil"
	"sync"
	"sync/atomic"
	"time"

	"github.com/valyala/fasthttp"
)

// This file is Bifrost's fasthttp RoundTripper. It exists because fasthttp's
// default transport (github.com/valyala/fasthttp v1.74.0, client.go:3398-3524)
// cannot bound the wait for response headers on a streamed response without
// also bounding the body: the read deadline it sets before parsing headers
// stays on the socket for as long as the caller reads Response.BodyStream.
// Bifrost therefore used to run streaming clients with ReadTimeout=0, which
// left a request to an upstream that accepts the connection and never answers
// pinned until the upstream closed it (maximhq/bifrost#7034). The default
// transport also has no way to observe a context, so cancelling a request
// only stopped Bifrost from waiting; the socket read carried on.
//
// contextTransport owns the socket for the life of the request, so it can:
//   - apply the client's WriteTimeout / ReadTimeout (default_request_timeout_in_seconds)
//     to the request write and to the wait for response headers, tightened by the
//     request context's deadline;
//   - clear those deadlines the moment headers are parsed for a streamed body, so
//     body is governed by stream_idle_timeout_in_seconds and an explicit context
//     deadline, including error reads, gzip initialization and cleanup drains;
//   - close the socket on cancellation while the request owns it, including
//     reads of SSE streams and upstream error bodies.
//
// The request context reaches the transport through bindRequestContext, called by
// DoStreamingRequest and MakeRequestWithContext around client.Do. fasthttp's Request
// carries no user values and Client.Transport is shared by every request, so a
// pointer-keyed map is the only channel available.
//
// Buffered (non-streamed) responses go through resp.ReadLimitBody exactly like the
// default transport. Streamed responses cannot: Response.SetBodyStream resets the
// body first, and that reset returns fasthttp's pooled request stream to its pool,
// so the transport parses headers with ResponseHeader.Read and decodes the body
// itself (chunked via net/http/httputil, Content-Length via contentLengthBody,
// identity until close). The resulting streamBody implements fasthttp's
// ReadCloserWithError contract that NewIdleTimeoutReader, SetupStreamCancellation,
// ReleaseStreamingResponse and Response.Body already rely on.
//
// Not supported, by design: per-request DoTimeout / DoDeadline (their deadline is
// unexported; Bifrost never uses them), Response.SkipBody combined with streaming
// beyond HEAD/204/304, and HTTP pipelining.

// requestContexts maps an in-flight *fasthttp.Request to its context. Requests are
// pooled, so a binding must be removed once client.Do returns and before the
// request is released; bindRequestContext's unbind does that.
var requestContexts sync.Map // *fasthttp.Request -> *requestContextBinding

type requestContextBinding struct{ ctx context.Context }

// bindRequestContext associates ctx with req for the duration of a client.Do call
// so contextTransport can honor its deadline and cancellation. The returned unbind
// is idempotent and must run after client.Do has returned. Context values carry
// body idle and first-token protection even when Done is nil.
func bindRequestContext(req *fasthttp.Request, ctx context.Context) (unbind func()) {
	if req == nil || ctx == nil {
		return func() {}
	}
	binding := &requestContextBinding{ctx: ctx}
	requestContexts.Store(req, binding)
	return func() {
		requestContexts.CompareAndDelete(req, binding)
	}
}

func lookupRequestContext(req *fasthttp.Request) context.Context {
	if v, ok := requestContexts.Load(req); ok {
		return v.(*requestContextBinding).ctx
	}
	return context.Background()
}

// NewContextTransport returns the RoundTripper installed on every fasthttp client
// Bifrost builds (see ConfigureDialer, BuildStreamingClient,
// BuildLargeResponseClient).
func NewContextTransport() fasthttp.RoundTripper {
	return &contextTransport{}
}

type contextTransport struct {
	idleTimeout time.Duration
}

// maxInterimResponses mirrors fasthttp's unexported cap on 1xx responses parsed
// before the final status line.
const maxInterimResponses = 10

var errTooManyInterimResponses = errors.New("too many 1xx interim responses")

// testHookBeforeConnRelease runs on the buffered path right before the
// connection's fate is decided (CloseConn or ReleaseConn). Nil outside tests;
// it lets a test land a cancellation at the one point where a still-running
// watcher could close a socket that is about to be pooled.
var testHookBeforeConnRelease func()

// RoundTrip implements fasthttp.RoundTripper. The retry flag is true only for a
// failure before the response headers were parsed on a connection reused from
// the pool: the upstream may have closed it while idle, and RetryIfErr
// (network.StaleConnectionRetryIfErr) walks past such sockets. The same failure
// on a socket dialed for this request is the upstream failing, so it is
// reported without a fasthttp-level retry and counts against Bifrost's own
// max_retries (maximhq/bifrost#7035). ErrBodyTooLarge never retries.
func (t *contextTransport) RoundTrip(hc *fasthttp.HostClient, req *fasthttp.Request, resp *fasthttp.Response) (retry bool, err error) {
	ctx := lookupRequestContext(req)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return false, ctxErr
	}
	// A stream attempt past its first-token deadline must not dial again when
	// fasthttp retries a pooled socket the abort just closed.
	abort := AttemptAbortFromContext(ctx)
	if abort.Fired() {
		return false, ErrStreamFirstTokenTimeout
	}

	customSkipBody := resp.SkipBody

	cc, err := hc.AcquireConn(0, req.ConnectionClose())
	if err != nil {
		return false, err
	}
	conn := cc.Conn()
	resp.ParseNetConn(conn)
	// fasthttp stamps lastUseTime only when a connection is returned to the
	// pool, so a zero value means this socket was dialed for this request.
	reused := !cc.LastUseTime().IsZero()
	retryOn := func(err error) bool {
		return reused && !errors.Is(err, fasthttp.ErrBodyTooLarge)
	}

	watcher := startCancelWatcher(ctx, abort, conn)
	streamOwnsConnection := false
	defer func() {
		if !streamOwnsConnection {
			watcher.stop()
		}
	}()

	if err = conn.SetWriteDeadline(deadlineFor(hc.WriteTimeout, ctx)); err != nil {
		hc.CloseConn(cc)
		return retryOn(err), watcher.classify(err)
	}

	resetConnection := false
	if hc.MaxConnDuration > 0 && time.Since(cc.CreatedTime()) > hc.MaxConnDuration && !req.ConnectionClose() {
		req.SetConnectionClose()
		resetConnection = true
	}

	bw := hc.AcquireWriter(conn)
	err = req.Write(bw)
	if resetConnection {
		req.Header.ResetConnectionClose()
	}
	if err == nil {
		err = bw.Flush()
	}
	hc.ReleaseWriter(bw)
	if err != nil {
		hc.CloseConn(cc)
		return retryOn(err), watcher.classify(err)
	}

	// Setting a deadline fails with "use of closed network connection" when the
	// watcher closed the socket a moment ago; classify turns that into ctx.Err().
	if err = conn.SetReadDeadline(deadlineFor(hc.ReadTimeout, ctx)); err != nil {
		hc.CloseConn(cc)
		return retryOn(err), watcher.classify(err)
	}

	if customSkipBody || req.Header.IsHead() {
		resp.SkipBody = true
	}
	if hc.DisableHeaderNamesNormalizing {
		resp.Header.DisableNormalizing()
	}

	// Install the socket reader before parsing headers so buffered body bytes
	// survive the handoff. Idle deadlines start only after the final headers.
	var bodyConn *streamConn
	readerConn := conn
	if resp.StreamBody {
		bodyConn = &streamConn{Conn: conn, ctx: ctx, idleTimeout: streamIdleTimeout(ctx, t.idleTimeout)}
		readerConn = bodyConn
	}
	br := hc.AcquireReader(readerConn)

	if !resp.StreamBody {
		// Buffered body: the read deadline covers the whole response, which is
		// what a unary call wants. Headers and body are read as two steps so a
		// failure can be told apart by whether the upstream ever answered: a
		// failure before the status line is parsed is what the stale keep-alive
		// walk (RetryIfErr) exists for, while a body cut short after it means the
		// upstream has processed the request, so the POST surfaces as an error
		// and is never replayed on a new socket.
		resp.ResetBody()
		if err = readResponseHeaders(resp, br); err != nil {
			br.Reset(nil) // do not retain the request context in the reader pool
			hc.ReleaseReader(br)
			hc.CloseConn(cc)
			return retryOn(err), watcher.classify(err)
		}
		err = readBufferedBody(resp, br, hc.MaxResponseBodySize)
		br.Reset(nil) // do not retain the request context in the reader pool
		hc.ReleaseReader(br)
		if err != nil {
			hc.CloseConn(cc)
			return false, watcher.classify(err)
		}
		// The watcher must not outlive our ownership of the socket: once the
		// connection is pooled, a late cancellation would close a connection
		// another request may already hold. Same order as the streamed path.
		watcher.stop()
		if watcher.wasCancelled() {
			hc.CloseConn(cc)
			return false, watcher.cancelErr()
		}
		if testHookBeforeConnRelease != nil {
			testHookBeforeConnRelease()
		}
		if resetConnection || req.ConnectionClose() || resp.ConnectionClose() {
			hc.CloseConn(cc)
		} else {
			hc.ReleaseConn(cc)
		}
		return false, nil
	}

	// Streamed body: parse headers only, then hand the socket to the body.
	resp.ResetBody()
	if err = readResponseHeaders(resp, br); err != nil {
		br.Reset(nil) // do not retain the request context in the reader pool
		hc.ReleaseReader(br)
		hc.CloseConn(cc)
		return retryOn(err), watcher.classify(err)
	}

	// Pass the watcher to the body. The unary entry points detach successful
	// bodies at handoff. The socket enforces the idle budget while reading the body.
	if err = conn.SetDeadline(time.Time{}); err != nil {
		br.Reset(nil) // do not retain the request context in the reader pool
		hc.ReleaseReader(br)
		hc.CloseConn(cc)
		return false, watcher.classify(err)
	}

	// Decide reuse from req now: the caller releases req to fasthttp's pool as
	// soon as the stream is handed over, so reading it later from the body's
	// close path would race with that Reset. resp is still owned by the caller
	// when the stream is closed (ReleaseStreamingResponse closes before it
	// releases), so it is re-checked lazily like fasthttp's default transport
	// does, since a consumer may mark the connection unusable mid-body.
	closeConn := resetConnection || req.ConnectionClose() || resp.ConnectionClose()
	body := &streamBody{
		reader:  newStreamBodyReader(resp, br),
		conn:    bodyConn,
		watcher: watcher,
		release: func(discard bool) {
			br.Reset(nil) // the pooled reader must not retain the request context
			hc.ReleaseReader(br)
			if discard || closeConn || resp.ConnectionClose() {
				hc.CloseConn(cc)
			} else {
				hc.ReleaseConn(cc)
			}
		},
	}
	bodyConn.readingBody = true
	resp.SetBodyStream(body, resp.Header.ContentLength())
	streamOwnsConnection = true
	return false, nil
}

// deadlineFor returns now+timeout, tightened by ctx's deadline when that comes
// first. A zero time means no deadline.
func deadlineFor(timeout time.Duration, ctx context.Context) time.Time {
	var deadline time.Time
	if timeout > 0 {
		deadline = time.Now().Add(timeout)
	}
	if ctxDeadline, ok := ctx.Deadline(); ok && (deadline.IsZero() || ctxDeadline.Before(deadline)) {
		deadline = ctxDeadline
	}
	return deadline
}

// readResponseHeaders parses the status line and headers, skipping 1xx interim
// responses the way Response.ReadLimitBody does.
func readResponseHeaders(resp *fasthttp.Response, br *bufio.Reader) error {
	if err := resp.Header.Read(br); err != nil {
		return err
	}
	for n := 0; ; n++ {
		status := resp.Header.StatusCode()
		if status < 100 || status > 199 || status == fasthttp.StatusSwitchingProtocols {
			return nil
		}
		if n >= maxInterimResponses {
			return errTooManyInterimResponses
		}
		if err := resp.Header.Read(br); err != nil {
			return err
		}
	}
}

// readBufferedBody mirrors the body half of Response.ReadLimitBody (fasthttp
// v1.74.0 http.go:1657-1673) once readResponseHeaders has parsed the headers:
// bodies that HTTP forbids are skipped, and a chunked body's trailer is consumed
// so a keep-alive connection is left aligned for reuse.
func readBufferedBody(resp *fasthttp.Response, br *bufio.Reader, maxBodySize int) error {
	status := resp.Header.StatusCode()
	if resp.SkipBody || status == fasthttp.StatusNoContent || status == fasthttp.StatusNotModified || (status >= 100 && status <= 199) {
		return nil
	}
	if err := resp.ReadBody(br, maxBodySize); err != nil {
		return err
	}
	if resp.Header.ContentLength() == -1 {
		if err := resp.Header.ReadTrailer(br); err != nil {
			if errors.Is(err, io.EOF) {
				return io.ErrUnexpectedEOF
			}
			return err
		}
	}
	return nil
}

// newStreamBodyReader builds the body decoder for a streamed response from its
// parsed headers. The returned reader ends with io.EOF once the body, including
// any chunked trailer, has been consumed, which is what lets streamBody return
// the connection to the pool.
func newStreamBodyReader(resp *fasthttp.Response, br *bufio.Reader) io.Reader {
	status := resp.Header.StatusCode()
	if resp.SkipBody || status == fasthttp.StatusNoContent || status == fasthttp.StatusNotModified || (status >= 100 && status <= 199) {
		return eofReader{}
	}
	switch contentLength := resp.Header.ContentLength(); {
	case contentLength == -1:
		return &chunkedBody{chunked: httputil.NewChunkedReader(br), br: br, resp: resp}
	case contentLength >= 0:
		return &contentLengthBody{reader: io.LimitedReader{R: br, N: int64(contentLength)}}
	default:
		// Identity encoding without a length: the body ends when the peer closes.
		return br
	}
}

type eofReader struct{}

func (eofReader) Read([]byte) (int, error) { return 0, io.EOF }

// contentLengthBody bounds reads to the declared length and reports an early
// EOF as truncation, even when the final read returns both bytes and EOF.
type contentLengthBody struct {
	reader io.LimitedReader
}

func (c *contentLengthBody) Read(p []byte) (int, error) {
	n, err := c.reader.Read(p)
	if errors.Is(err, io.EOF) && c.reader.N > 0 {
		err = io.ErrUnexpectedEOF
	}
	return n, err
}

// chunkedBody decodes a chunked body and consumes the trailer section after the
// terminating chunk, so a keep-alive connection is left positioned at the next
// response. net/http's chunked reader stops at the 0-length chunk and leaves the
// trailer and its final CRLF in br; ResponseHeader.ReadTrailer reads exactly that.
type chunkedBody struct {
	chunked io.Reader
	br      *bufio.Reader
	resp    *fasthttp.Response
	done    bool
}

func (c *chunkedBody) Read(p []byte) (int, error) {
	if c.done {
		return 0, io.EOF
	}
	n, err := c.chunked.Read(p)
	if errors.Is(err, io.EOF) {
		// fasthttp can turn a socket error before the first trailer byte or
		// after a lone CR into EOF. Peek through that prefix before parsing.
		first, trailerErr := c.br.Peek(1)
		if trailerErr == nil && first[0] == '\r' {
			_, trailerErr = c.br.Peek(2)
		}
		if trailerErr == nil {
			trailerErr = c.resp.Header.ReadTrailer(c.br)
		}
		if trailerErr != nil {
			if errors.Is(trailerErr, io.EOF) {
				trailerErr = io.ErrUnexpectedEOF
			}
			return n, trailerErr
		}
		c.done = true
	}
	return n, err
}

// streamConn bounds each network read after headers, rather than each decoded
// body Read. Burst reads share a socket deadline. If it fires during a later
// read, that read can use the rest of its own idle budget. Header and body
// share one buffered reader, preserving bytes read ahead with the headers.
type streamConn struct {
	net.Conn
	ctx          context.Context
	idleTimeout  time.Duration
	idleDeadline time.Time // last installed body deadline before the context clamp
	readingBody  bool
}

func (c *streamConn) Read(p []byte) (int, error) {
	if !c.readingBody {
		return c.Conn.Read(p)
	}
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	idleDeadline := time.Now().Add(c.idleTimeout)
	refresh := idleDeadline.Sub(c.idleDeadline) >= c.idleTimeout/4
	for {
		if refresh {
			deadline := idleDeadline
			if ctxDeadline, ok := c.ctx.Deadline(); ok && ctxDeadline.Before(deadline) {
				deadline = ctxDeadline
			}
			if err := c.Conn.SetReadDeadline(deadline); err != nil {
				return 0, err
			}
			c.idleDeadline = idleDeadline
		}
		n, err := c.Conn.Read(p)
		if err == nil {
			return n, nil
		}
		var timeoutErr interface{ Timeout() bool }
		if !errors.As(err, &timeoutErr) || !timeoutErr.Timeout() {
			return n, err
		}
		if ctxDeadline, ok := c.ctx.Deadline(); ok && !ctxDeadline.After(c.idleDeadline) {
			return n, context.DeadlineExceeded
		}
		if !c.idleDeadline.Before(idleDeadline) {
			return n, ErrStreamIdleTimeout
		}
		// Only the shared deadline expired. Return any bytes already received,
		// or retry once with this read's original deadline.
		if n > 0 {
			return n, nil
		}
		refresh = true
	}
}

// streamBody is the io.Reader handed out as Response.BodyStream for a streamed
// response. It mirrors fasthttp's clientStreamBody (client.go:3351-3396):
// reads are serialized, CloseWithError interrupts an in-flight read by closing
// the socket, and the pooled reader and connection are released only once no
// read is running. Only CloseWithError is implemented, never io.Closer, because
// fasthttp's closeBodyStreamReader would call both.
type streamBody struct {
	reader    io.Reader
	conn      *streamConn
	watcher   *cancelWatcher
	readErr   error
	release   func(discard bool)
	closed    atomic.Bool
	fullyRead bool
	errorBody bool
	readLock  sync.Mutex
	closeOnce sync.Once
}

// A successful unary response may be written by fasthttp after the handler
// returns and cancels its context. Join the watcher before handing the body
// to that writer. The socket's per-read idle timeout follows the body.
func finishUnaryRequest(resp *fasthttp.Response, err error) error {
	if err != nil || resp == nil {
		return err
	}
	body, ok := resp.BodyStream().(*streamBody)
	if !ok || resp.StatusCode() < 200 || resp.StatusCode() >= 300 {
		return nil
	}
	body.watcher.stop()
	if body.watcher.wasCancelled() {
		return body.watcher.cancelErr()
	}
	if err := body.conn.ctx.Err(); err != nil {
		return err
	}
	body.watcher = nil
	body.conn.ctx = context.Background()
	body.conn.idleDeadline = time.Time{}
	return nil
}

func (s *streamBody) Read(p []byte) (int, error) {
	if s.closed.Load() {
		return 0, io.ErrClosedPipe
	}
	s.readLock.Lock()
	defer s.readLock.Unlock()
	if s.closed.Load() {
		return 0, io.ErrClosedPipe
	}
	if s.readErr != nil {
		return 0, s.readErr
	}
	if err := s.conn.ctx.Err(); err != nil {
		s.readErr = err
		return 0, s.readErr
	}
	n, err := s.reader.Read(p)
	if err != nil && !errors.Is(err, ErrStreamIdleTimeout) {
		if ctxErr := s.conn.ctx.Err(); ctxErr != nil {
			err = ctxErr
		} else {
			err = s.watcher.classify(err)
		}
	}
	if errors.Is(err, io.EOF) {
		s.fullyRead = true
	} else if errors.Is(err, io.ErrUnexpectedEOF) {
		// The peer closed before the terminating 0-length chunk. fasthttp's own
		// streaming reader reports that as a plain io.EOF, and every provider read
		// loop plus the semantic truncation check (#5546) is built on that contract:
		// an EOF without a terminal marker becomes the retryable 502 truncation
		// error, while any other read error is a generic stream failure. The
		// standard-library chunked reader says io.ErrUnexpectedEOF for the same
		// close, so restore that contract only for chunked bodies. Fixed-length
		// bodies must preserve the truncation error. fullyRead stays false: the
		// half-read connection is closed on release, never returned to the pool.
		if _, chunked := s.reader.(*chunkedBody); chunked && !s.errorBody {
			err = io.EOF
		}
	}
	s.readErr = err
	return n, err
}

// CloseWithError implements fasthttp.ReadCloserWithError. A non-nil err, a read
// still in flight, or a body that was not read to EOF all mean the connection
// cannot be reused: it is closed rather than returned to the pool. Idempotent.
func (s *streamBody) CloseWithError(err error) error {
	s.closeOnce.Do(func() {
		s.closed.Store(true)
		locked := s.readLock.TryLock()
		discard := err != nil || !locked
		if discard || !s.fullyRead {
			discard = true
			_ = s.conn.Close() // unblocks a Read parked on the socket
		}
		if !locked {
			s.readLock.Lock()
		}
		defer s.readLock.Unlock()
		// Cancellation only interrupts I/O. This is the sole resource release
		// path, and it joins the watcher before the connection can be reused.
		s.watcher.stop()
		if s.watcher.wasCancelled() || (s.readErr != nil && !errors.Is(s.readErr, io.EOF)) {
			discard = true
		}
		if !discard {
			if deadlineErr := s.conn.SetDeadline(time.Time{}); deadlineErr != nil {
				discard = true
			}
		}
		s.release(discard)
		// A pooled decoder can still point at this closed body after cleanup.
		s.reader = nil
		s.conn = nil
		s.watcher = nil
		s.release = nil
		s.readErr = nil
	})
	return nil
}

const (
	// defaultStreamDrainTimeout caps how long ReleaseStreamingResponse waits for
	// the trailing chunk terminator (0\r\n\r\n + optional trailer) after a
	// semantic stream marker ([DONE], message_stop, response.completed). Back-to-
	// back server writes arrive within milliseconds; an upstream that holds the
	// body open after the marker expires this fixed deadline and has its socket
	// closed and discarded instead of blocking stream closure forever.
	defaultStreamDrainTimeout = 250 * time.Millisecond
	// maxStreamDrainBytes caps trailing bytes read after a semantic stream marker
	// so an upstream streaming heartbeats or garbage faster than the deadline
	// cannot keep the drain running indefinitely.
	maxStreamDrainBytes = 8 * 1024
)

var errStreamDrainIncomplete = errors.New("streaming response body did not reach EOF within release drain budget")

// testHookStreamDrainStart runs in (*streamBody).drainForReuse right before the
// bounded io.Copy begins. Nil outside tests; lets a test synchronize on drain entry.
var testHookStreamDrainStart atomic.Pointer[func()]

// drainForReuse consumes any unread chunk terminator / trailer within a fixed
// wall-clock deadline and byte cap, while keeping ctx cancellation wired so a
// caller disconnect interrupts the drain immediately. If the body reaches true
// EOF within budget, the socket's read deadline is cleared so CloseWithError(nil)
// can return the connection to the keep-alive pool; otherwise s.fullyRead stays
// false and CloseWithError closes and discards the socket.
func (s *streamBody) drainForReuse(ctx context.Context, timeout time.Duration, maxBytes int64) error {
	if s.closed.Load() {
		return io.ErrClosedPipe
	}
	s.readLock.Lock()
	if s.closed.Load() {
		s.readLock.Unlock()
		return io.ErrClosedPipe
	}
	if s.fullyRead {
		s.readLock.Unlock()
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		s.readLock.Unlock()
		return ctxErr
	}
	if err := s.conn.SetReadDeadline(deadlineFor(timeout, ctx)); err != nil {
		s.readLock.Unlock()
		return err
	}
	// The whole drain shares this deadline, including reads that make partial progress.
	s.conn.readingBody = false
	s.readLock.Unlock()

	var stopCancel func() bool
	if ctx.Done() != nil {
		stopCancel = context.AfterFunc(ctx, func() {
			_ = s.CloseWithError(ctx.Err())
		})
	}
	if hook := testHookStreamDrainStart.Load(); hook != nil {
		(*hook)()
	}
	_, copyErr := io.Copy(io.Discard, io.LimitReader(s, maxBytes))
	if stopCancel != nil {
		stopCancel()
	}

	s.readLock.Lock()
	defer s.readLock.Unlock()
	if s.closed.Load() {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return io.ErrClosedPipe
	}
	if !s.fullyRead {
		if copyErr != nil {
			return copyErr
		}
		return errStreamDrainIncomplete
	}
	if err := s.conn.SetReadDeadline(time.Time{}); err != nil {
		s.fullyRead = false
		return err
	}
	return nil
}

// testHookGenericDrainGuardStart runs at the start of drainStreamingBody's
// generic timeout/cancel callback before its ownership CAS. Nil outside tests;
// lets a test pause an already-dispatched callback while io.Copy finishes.
var testHookGenericDrainGuardStart atomic.Pointer[func()]

// testHookGenericDrainCompleted runs immediately after drainStreamingBody wins
// the completion CAS (drainRunning -> drainCompleted), before waiting on
// guardDone. Nil outside tests; lets a test release a paused guard callback
// only once completion ownership is established.
var testHookGenericDrainCompleted atomic.Pointer[func()]

// drainStreamingBody bounds the post-stream body drain by both wall-clock time
// and byte count while honoring ctx cancellation. Returns abandoned=true when a
// non-streamBody reader had to be force-closed with an error so the caller skips
// fasthttp.ReleaseResponse (avoiding a second close callback on requestStream).
func drainStreamingBody(ctx context.Context, timeout time.Duration, bodyStream io.Reader) (abandoned bool, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if sb, ok := bodyStream.(*streamBody); ok {
		return false, sb.drainForReuse(ctx, timeout, maxStreamDrainBytes)
	}

	const (
		drainRunning   = 0
		drainCompleted = 1 // io.Copy returned first; caller owns close/release
		drainAborted   = 2 // guard won; callback owns closeBodyStream
	)
	var state atomic.Int32
	guardDone := make(chan struct{})
	guardHook := testHookGenericDrainGuardStart.Load()
	completedHook := testHookGenericDrainCompleted.Load()
	closeOnce := sync.OnceFunc(func() {
		defer close(guardDone)
		if guardHook != nil {
			(*guardHook)()
		}
		if !state.CompareAndSwap(drainRunning, drainAborted) {
			return
		}
		closeErr := errStreamDrainIncomplete
		if ctxErr := ctx.Err(); ctxErr != nil {
			closeErr = ctxErr
		}
		closeBodyStream(bodyStream, closeErr)
	})
	timer := time.AfterFunc(timeout, closeOnce)
	var stopCancel func() bool
	if ctx.Done() != nil {
		stopCancel = context.AfterFunc(ctx, closeOnce)
	}

	n, copyErr := io.Copy(io.Discard, io.LimitReader(bodyStream, maxStreamDrainBytes+1))
	timerStopped := timer.Stop()
	cancelStopped := stopCancel == nil || stopCancel()

	if !state.CompareAndSwap(drainRunning, drainCompleted) {
		<-guardDone
		return true, errStreamDrainIncomplete
	}
	if completedHook != nil {
		(*completedHook)()
	}
	if !timerStopped || !cancelStopped {
		<-guardDone
	}
	if copyErr != nil {
		closeBodyStream(bodyStream, copyErr)
		return true, copyErr
	}
	if n > maxStreamDrainBytes {
		closeBodyStream(bodyStream, errStreamDrainIncomplete)
		return true, errStreamDrainIncomplete
	}
	return false, nil
}

// cancelWatcher closes the connection when the request context ends, or when
// the stream attempt misses its first-token deadline. On the streamed path it
// stays live until streamBody.CloseWithError joins it before releasing resources;
// cancellation itself never returns a reader or connection to the pool.
type cancelWatcher struct {
	ctx       context.Context
	cancelled atomic.Bool
	aborted   atomic.Bool
	stopCh    chan struct{}
	done      chan struct{}
	stopOnce  sync.Once
}

func startCancelWatcher(ctx context.Context, abort *AttemptAbort, conn net.Conn) *cancelWatcher {
	if ctx.Done() == nil && abort == nil {
		return nil
	}
	w := &cancelWatcher{ctx: ctx, stopCh: make(chan struct{}), done: make(chan struct{})}
	go func() {
		defer close(w.done)
		abortDone, abortStopped := abort.Done(), abort.Stopped()
		for {
			select {
			case <-ctx.Done():
				w.cancelled.Store(true)
				_ = conn.Close()
				return
			case <-abortDone:
				w.aborted.Store(true)
				w.cancelled.Store(true)
				_ = conn.Close()
				return
			case <-abortStopped:
				// The attempt produced output; keep watching ctx only.
				abortDone, abortStopped = nil, nil
			case <-w.stopCh:
				return
			}
		}
	}()
	return w
}

// stop ends the watcher and waits for its goroutine, so wasCancelled is
// authoritative afterwards. Safe on a nil watcher and when called twice.
func (w *cancelWatcher) stop() {
	if w == nil {
		return
	}
	w.stopOnce.Do(func() {
		close(w.stopCh)
		<-w.done
	})
}

func (w *cancelWatcher) wasCancelled() bool {
	return w != nil && w.cancelled.Load()
}

// cancelErr is the error for a socket the watcher closed.
func (w *cancelWatcher) cancelErr() error {
	if w != nil && w.aborted.Load() {
		return ErrStreamFirstTokenTimeout
	}
	return w.ctx.Err()
}

// classify turns a socket error into what callers already expect: the context
// error when the watcher closed the socket, fasthttp.ErrTimeout for a deadline
// expiry, and the raw error otherwise (io.EOF stays io.EOF so HostClient.Do can
// report ErrConnectionClosed and StaleConnectionRetryIfErr can retry).
func (w *cancelWatcher) classify(err error) error {
	if w != nil && w.aborted.Load() {
		return ErrStreamFirstTokenTimeout
	}
	if w != nil && w.cancelled.Load() {
		if ctxErr := w.ctx.Err(); ctxErr != nil {
			return ctxErr
		}
	}
	// streamConn can identify the context deadline before the context timer
	// updates Err or the watcher observes Done. Preserve that cause: it also
	// implements net.Error, but is not an unclassified socket timeout.
	if errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return fasthttp.ErrTimeout
	}
	return err
}
