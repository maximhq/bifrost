package utils

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"compress/zlib"
	"context"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/andybalholm/brotli"
	"github.com/klauspost/compress/zstd"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/valyala/fasthttp"
)

// stalledErrorResponse returns a response whose streamed body sends prefix and
// then stalls until the returned release function is called.
func stalledErrorResponse(t *testing.T, prefix []byte, gzipEncoded bool) (*fasthttp.Response, func()) {
	t.Helper()
	pr, pw := io.Pipe()
	resp := fasthttp.AcquireResponse()
	resp.SetStatusCode(fasthttp.StatusInternalServerError)
	if gzipEncoded {
		resp.Header.Set("Content-Encoding", "gzip")
	}
	resp.SetBodyStream(pr, -1)
	go func() {
		if len(prefix) > 0 {
			_, _ = pw.Write(prefix)
		}
	}()
	release := func() {
		_ = pw.CloseWithError(io.ErrClosedPipe)
		_ = pr.Close()
	}
	t.Cleanup(release)
	return resp, release
}

// streamingErrorContext returns a context with response streaming on and the
// given stream idle timeout.
func streamingErrorContext(parent context.Context, idle time.Duration) *schemas.BifrostContext {
	ctx := schemas.NewBifrostContext(parent, schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyLargeResponseThreshold, int64(1024))
	ctx.SetValue(schemas.BifrostContextKeyStreamIdleTimeout, idle)
	return ctx
}

// materializeWithin runs MaterializeStreamErrorBody and reports whether it
// returned before the deadline.
func materializeWithin(ctx *schemas.BifrostContext, resp *fasthttp.Response, deadline time.Duration) bool {
	done := make(chan struct{})
	go func() {
		MaterializeStreamErrorBody(ctx, resp)
		close(done)
	}()
	select {
	case <-done:
		return true
	case <-time.After(deadline):
		return false
	}
}

// stallIdle is the idle timeout of the tests that show a stalled body ends at the
// per-read idle timeout.
const stallIdle = 400 * time.Millisecond

// idleOnlyBound is how long such a test waits: half an idle period less than the
// total deadline (errorBodyTotalIdles idle periods), so a read that only the total
// deadline ends fails the test, with room left for scheduling.
func idleOnlyBound(idle time.Duration) time.Duration {
	return time.Duration(errorBodyTotalIdles)*idle - idle/2
}

// TestMaterializeStreamErrorBody_StalledBodyEndsAtTheIdleTimeout: an error
// body that stops sending is given up after the stream idle timeout, before the
// total deadline, and the connection is not reused.
func TestMaterializeStreamErrorBody_StalledBodyEndsAtTheIdleTimeout(t *testing.T) {
	for _, tc := range []struct {
		name   string
		prefix []byte
		gzip   bool
	}{
		{name: "plain, nothing sent", prefix: nil},
		{name: "plain, part of the body sent", prefix: []byte(`{"error":{"message":"par`)},
		{name: "gzip, header never arrives", prefix: nil, gzip: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp, release := stalledErrorResponse(t, tc.prefix, tc.gzip)
			ctx := streamingErrorContext(context.Background(), stallIdle)
			if !materializeWithin(ctx, resp, idleOnlyBound(stallIdle)) {
				release()
				t.Fatalf("the error body read was still blocked %v after a %v idle timeout", idleOnlyBound(stallIdle), stallIdle)
			}
			if !resp.ConnectionClose() {
				t.Errorf("a timed-out error body leaves the connection open for reuse")
			}
			if got := string(resp.Body()); got != streamErrorBodyUnreadable {
				t.Errorf("body = %q, want the fixed message", got)
			}
			if closed, _ := ctx.Value(schemas.BifrostContextKeyConnectionClosed).(bool); closed {
				t.Errorf("the read set the request-wide connection-closed claim")
			}
		})
	}
}

// TestMaterializeStreamErrorBody_CancelledRequestStopsTheRead: cancelling the
// request ends a blocked error body read without waiting for the idle timeout.
func TestMaterializeStreamErrorBody_CancelledRequestStopsTheRead(t *testing.T) {
	resp, release := stalledErrorResponse(t, nil, false)
	parent, cancel := context.WithCancel(context.Background())
	ctx := streamingErrorContext(parent, time.Minute)
	time.AfterFunc(50*time.Millisecond, cancel)
	if !materializeWithin(ctx, resp, 2*time.Second) {
		release()
		t.Fatalf("the error body read was still blocked 2s after the request was cancelled")
	}
}

// TestMaterializeStreamErrorBody_ReadsCompleteBodies: a complete error body,
// plain or gzip, is materialized as before, capped at 512 KiB.
func TestMaterializeStreamErrorBody_ReadsCompleteBodies(t *testing.T) {
	ctx := streamingErrorContext(context.Background(), 100*time.Millisecond)

	plain := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseResponse(plain)
	plain.SetBodyStream(strings.NewReader(`{"error":"bad"}`), -1)
	MaterializeStreamErrorBody(ctx, plain)
	if got := string(plain.Body()); got != `{"error":"bad"}` {
		t.Errorf("plain body = %q", got)
	}

	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	_, _ = zw.Write([]byte(`{"error":"zipped"}`))
	_ = zw.Close()
	zipped := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseResponse(zipped)
	zipped.Header.Set("Content-Encoding", "gzip")
	zipped.SetBodyStream(bytes.NewReader(buf.Bytes()), -1)
	MaterializeStreamErrorBody(ctx, zipped)
	if got := string(zipped.Body()); got != `{"error":"zipped"}` {
		t.Errorf("gzip body = %q", got)
	}

	large := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseResponse(large)
	large.SetBodyStream(bytes.NewReader(bytes.Repeat([]byte("x"), 600*1024)), -1)
	MaterializeStreamErrorBody(ctx, large)
	if got := len(large.Body()); got != 512*1024 {
		t.Errorf("large body materialized to %d bytes, want 512 KiB", got)
	}
}

// TestMaterializeStreamErrorBody_NoOpWithoutABodyStream: a response whose body
// is already in memory (response streaming off) is left untouched.
func TestMaterializeStreamErrorBody_NoOpWithoutABodyStream(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseResponse(resp)
	resp.SetBody([]byte("kept"))
	MaterializeStreamErrorBody(ctx, resp)
	if got := string(resp.Body()); got != "kept" {
		t.Errorf("body = %q, want it untouched", got)
	}
}

// TestMaterializeStreamErrorBody_ReadsAStreamWithoutTheLargeResponseThreshold:
// a streamed error body (a streaming request) is read through the bounded
// guard even with the large-response threshold off, and capped at 512 KiB.
func TestMaterializeStreamErrorBody_ReadsAStreamWithoutTheLargeResponseThreshold(t *testing.T) {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyStreamIdleTimeout, 100*time.Millisecond)
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseResponse(resp)
	read := 0
	resp.SetBodyStream(byteCountingReader{r: bytes.NewReader(bytes.Repeat([]byte("e"), 600*1024)), n: &read}, -1)
	MaterializeStreamErrorBody(ctx, resp)
	if read == 0 {
		t.Fatal("the stream was not read")
	}
	if got := len(resp.Body()); got != 512*1024 {
		t.Errorf("body is %d bytes, want the 512 KiB cap", got)
	}
	stalled, release := stalledErrorResponse(t, nil, false)
	defer release()
	if !materializeWithin(ctx, stalled, 2*time.Second) {
		t.Fatal("a stalled stream with the threshold off was not bounded by the idle timeout")
	}
}

// byteCountingReader counts the bytes read through it.
type byteCountingReader struct {
	r io.Reader
	n *int
}

// Read reads from r and counts the bytes.
func (c byteCountingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	*c.n += n
	return n, err
}

// TestMaterializeStreamErrorBody_RetryOnTheSameContextReadsItsOwnBody: after one
// attempt's error body stalled and was given up, a retry on the same context
// reads its error body, and a 200 large response on that context is read too.
func TestMaterializeStreamErrorBody_RetryOnTheSameContextReadsItsOwnBody(t *testing.T) {
	ctx := streamingErrorContext(context.Background(), 100*time.Millisecond)
	first, release := stalledErrorResponse(t, nil, false)
	defer release()
	if !materializeWithin(ctx, first, 2*time.Second) {
		t.Fatal("the first attempt's stalled body was not given up")
	}
	// Its body stream is detached, so the first response is released once, here.
	if first.BodyStream() != nil {
		t.Fatal("the first response still holds its body stream")
	}
	fasthttp.ReleaseResponse(first)

	second := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseResponse(second)
	second.SetBodyStream(strings.NewReader(`{"error":"rate limited"}`), -1)
	MaterializeStreamErrorBody(ctx, second)
	if got := string(second.Body()); got != `{"error":"rate limited"}` {
		t.Fatalf("the retry's error body = %q, want the provider's message", got)
	}

	// A 200 reply above the 1024-byte threshold is handed off as a large response,
	// whose reader is read to the end and closed; it then owns and releases the response.
	large := bytes.Repeat([]byte("L"), 4096)
	third := fasthttp.AcquireResponse()
	third.SetStatusCode(fasthttp.StatusOK)
	third.SetBodyStream(bytes.NewReader(large), len(large))
	body, isLarge, finalizeErr := FinalizeResponseWithLargeDetection(ctx, third, nil)
	if finalizeErr != nil || !isLarge || body != nil {
		t.Fatalf("a 200 large response after the stalled attempt: body %d bytes, large %v, err %+v", len(body), isLarge, finalizeErr)
	}
	reader, ok := ctx.Value(schemas.BifrostContextKeyLargeResponseReader).(io.ReadCloser)
	if !ok {
		t.Fatal("no large response reader was handed over")
	}
	got, err := io.ReadAll(reader)
	if err != nil || !bytes.Equal(got, large) {
		t.Fatalf("the large response read %d bytes (err %v), want %d", len(got), err, len(large))
	}
	if err := reader.Close(); err != nil {
		t.Fatalf("closing the large response reader: %v", err)
	}
}

// TestMaterializeStreamErrorBody_StreamingRetryAfterARelease: on a streaming
// call, an earlier attempt's ReleaseStreamingResponse leaves the request-wide
// claim set; the retry's error body is still read, not replaced by the fixed text.
func TestMaterializeStreamErrorBody_StreamingRetryAfterARelease(t *testing.T) {
	ctx := streamingErrorContext(context.Background(), 100*time.Millisecond)
	first := fasthttp.AcquireResponse()
	first.SetBodyStream(strings.NewReader("first attempt"), -1)
	ReleaseStreamingResponse(ctx, first)

	second := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseResponse(second)
	second.SetBodyStream(strings.NewReader(`{"error":"overloaded"}`), -1)
	MaterializeStreamErrorBody(ctx, second)
	if got := string(second.Body()); got != `{"error":"overloaded"}` {
		t.Fatalf("the retry's error body = %q, want the provider's message", got)
	}
}

// TestMaterializeStreamErrorBody_StalledConnectionIsNotReused: against a real
// server, a connection whose error body stalled is closed, so the next request
// on the same client opens a new connection instead of reading the old one.
func TestMaterializeStreamErrorBody_StalledConnectionIsNotReused(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	var accepted atomic.Int32
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			n := accepted.Add(1)
			go func(conn net.Conn, n int32) {
				defer conn.Close()
				reader := bufio.NewReader(conn)
				for {
					req, err := http.ReadRequest(reader)
					if err != nil {
						return
					}
					_, _ = io.Copy(io.Discard, req.Body)
					if n == 1 {
						// Headers and part of the body, then silence.
						_, _ = io.WriteString(conn, "HTTP/1.1 500 Internal Server Error\r\nContent-Type: application/json\r\nContent-Length: 100\r\n\r\n{\"error\":")
						time.Sleep(3 * time.Second)
						return
					}
					_, _ = io.WriteString(conn, "HTTP/1.1 500 Internal Server Error\r\nContent-Type: application/json\r\nContent-Length: 14\r\n\r\n{\"error\":\"no\"}")
				}
			}(conn, n)
		}
	}()
	client := &fasthttp.Client{StreamResponseBody: true}
	ctx := streamingErrorContext(context.Background(), 100*time.Millisecond)
	do := func() string {
		req := fasthttp.AcquireRequest()
		resp := fasthttp.AcquireResponse()
		defer fasthttp.ReleaseRequest(req)
		defer fasthttp.ReleaseResponse(resp)
		req.SetRequestURI("http://" + ln.Addr().String() + "/")
		if err := client.Do(req, resp); err != nil {
			t.Fatalf("request: %v", err)
		}
		if !materializeWithin(ctx, resp, 2*time.Second) {
			t.Fatal("the error body read was not bounded")
		}
		return string(resp.Body())
	}
	if got := do(); got != streamErrorBodyUnreadable {
		t.Fatalf("first body = %q, want the fixed message", got)
	}
	if got := do(); got != `{"error":"no"}` {
		t.Fatalf("second body = %q, want the second server reply", got)
	}
	if accepted.Load() != 2 {
		t.Errorf("%d connections accepted, want 2: the stalled connection was reused", accepted.Load())
	}
}

// closeCountingStream is a body stream that serves data, then stalls until it is
// closed, and counts how often it is closed.
type closeCountingStream struct {
	data   []byte
	closed chan struct{}
	once   sync.Once
	closes atomic.Int32
}

// newCloseCountingStream returns a stream serving data; stall makes it block after data.
func newCloseCountingStream(data []byte) *closeCountingStream {
	return &closeCountingStream{data: data, closed: make(chan struct{})}
}

// Read serves the data, then blocks until Close (or EOF when nothing remains and
// the stream was given no stall).
func (s *closeCountingStream) Read(p []byte) (int, error) {
	if len(s.data) > 0 {
		n := copy(p, s.data)
		s.data = s.data[n:]
		return n, nil
	}
	<-s.closed
	return 0, io.ErrClosedPipe
}

// Close counts the call and unblocks a waiting Read.
func (s *closeCountingStream) Close() error {
	s.closes.Add(1)
	s.once.Do(func() { close(s.closed) })
	return nil
}

// TestMaterializeStreamErrorBody_ClosesTheStreamOnce: a stalled body is closed
// exactly once, whether the response is then released as a unary response or as
// a streaming one.
func TestMaterializeStreamErrorBody_ClosesTheStreamOnce(t *testing.T) {
	for name, release := range map[string]func(*schemas.BifrostContext, *fasthttp.Response){
		"unary release":     func(_ *schemas.BifrostContext, resp *fasthttp.Response) { fasthttp.ReleaseResponse(resp) },
		"streaming release": ReleaseStreamingResponse,
	} {
		t.Run(name, func(t *testing.T) {
			ctx := streamingErrorContext(context.Background(), 50*time.Millisecond)
			stream := newCloseCountingStream([]byte(`{"error":"par`))
			resp := fasthttp.AcquireResponse()
			resp.SetBodyStream(stream, -1)
			if !materializeWithin(ctx, resp, 2*time.Second) {
				t.Fatal("the stalled body was not given up")
			}
			if got := string(resp.Body()); got != streamErrorBodyUnreadable {
				t.Fatalf("body = %q", got)
			}
			release(ctx, resp)
			if got := stream.closes.Load(); got != 1 {
				t.Errorf("the stream was closed %d times, want exactly once", got)
			}
		})
	}
}

// TestErrorBodyGuardLateCallbacksCloseNothing: a timer callback that runs after
// stop, or while a later read is still within its deadline, and a cancellation
// after stop, close nothing.
func TestErrorBodyGuardLateCallbacksCloseNothing(t *testing.T) {
	ctx := streamingErrorContext(context.Background(), time.Hour)
	stream := newCloseCountingStream([]byte("payload"))
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseResponse(resp)
	resp.SetBodyStream(stream, -1)
	guard := newErrorBodyGuard(ctx, stream, func() { _ = resp.CloseBodyStream() }, time.Hour)
	buf := make([]byte, 7)
	if _, err := guard.Read(buf); err != nil {
		t.Fatal(err)
	}

	// A read in progress whose deadline is an hour away: a stale callback leaves it alone.
	reading := make(chan struct{})
	go func() {
		close(reading)
		_, _ = guard.Read(buf)
	}()
	<-reading
	time.Sleep(20 * time.Millisecond)
	guard.onTimeout()
	if got := stream.closes.Load(); got != 0 {
		t.Fatalf("a callback before the read's deadline closed the stream (%d closes)", got)
	}

	stream.Close() // ends the blocked read
	stream.closes.Store(0)
	if guard.stop() {
		t.Fatal("stop reports a close the guard never made")
	}
	guard.onTimeout()
	guard.close()
	if got := stream.closes.Load(); got != 0 {
		t.Errorf("a callback after stop closed the stream (%d closes)", got)
	}
	if resp.BodyStream() == nil {
		t.Errorf("a callback after stop detached the response's body stream")
	}
}

// TestMaterializeStreamErrorBody_FirstTokenAbortEndsTheRead: the attempt's
// first-token deadline ends a stalled error body read while the request itself
// stays live for a fallback, and the request-wide claim stays unset.
func TestMaterializeStreamErrorBody_FirstTokenAbortEndsTheRead(t *testing.T) {
	ctx := streamingErrorContext(context.Background(), time.Hour)
	ctx.SetValue(schemas.BifrostContextKeyStreamAttemptAbort, NewAttemptAbort(50*time.Millisecond))
	resp, release := stalledErrorResponse(t, nil, false)
	defer release()
	if !materializeWithin(ctx, resp, 2*time.Second) {
		t.Fatal("the attempt's first-token deadline did not end the error body read")
	}
	if ctx.Err() != nil {
		t.Errorf("the request context ended: %v", ctx.Err())
	}
	if closed, _ := ctx.Value(schemas.BifrostContextKeyConnectionClosed).(bool); closed {
		t.Errorf("the read set the request-wide connection-closed claim")
	}
	if got := string(resp.Body()); got != streamErrorBodyUnreadable {
		t.Errorf("body = %q, want the fixed message", got)
	}
}

// TestMaterializeStreamErrorBody_BoundsEveryDecodedEncoding: for gzip, deflate,
// br and zstd the 512 KiB bound applies to the decoded bytes the provider parser
// reads, and the response is left without a Content-Encoding; an encoding the
// reader cannot decode, and a body that is not what its encoding says, get the
// fixed message with no encoding left on it.
func TestMaterializeStreamErrorBody_BoundsEveryDecodedEncoding(t *testing.T) {
	plain := bytes.Repeat([]byte("e"), 600*1024)
	encode := map[string]func([]byte) []byte{
		"gzip": func(b []byte) []byte {
			var buf bytes.Buffer
			w := gzip.NewWriter(&buf)
			_, _ = w.Write(b)
			_ = w.Close()
			return buf.Bytes()
		},
		"deflate": func(b []byte) []byte {
			var buf bytes.Buffer
			w := zlib.NewWriter(&buf)
			_, _ = w.Write(b)
			_ = w.Close()
			return buf.Bytes()
		},
		"br": func(b []byte) []byte {
			var buf bytes.Buffer
			w := brotli.NewWriter(&buf)
			_, _ = w.Write(b)
			_ = w.Close()
			return buf.Bytes()
		},
		"zstd": func(b []byte) []byte {
			var buf bytes.Buffer
			w, _ := zstd.NewWriter(&buf)
			_, _ = w.Write(b)
			_ = w.Close()
			return buf.Bytes()
		},
	}
	ctx := streamingErrorContext(context.Background(), time.Second)
	for encoding, enc := range encode {
		t.Run(encoding, func(t *testing.T) {
			resp := fasthttp.AcquireResponse()
			defer fasthttp.ReleaseResponse(resp)
			resp.Header.Set("Content-Encoding", encoding)
			resp.SetBodyStream(bytes.NewReader(enc(plain)), -1)
			MaterializeStreamErrorBody(ctx, resp)
			if got := len(resp.Body()); got != 512*1024 {
				t.Errorf("decoded body is %d bytes, want the 512 KiB bound", got)
			}
			if ce := resp.Header.Peek("Content-Encoding"); len(ce) != 0 {
				t.Errorf("Content-Encoding %q is left on a decoded body", ce)
			}
			decoded, err := CheckAndDecodeBody(resp)
			if err != nil || len(decoded) != 512*1024 {
				t.Errorf("the parser reads %d bytes (err %v), want the bounded body", len(decoded), err)
			}
		})
	}
	for name, tc := range map[string]struct{ encoding, body string }{
		"an encoding the reader cannot decode": {"compress", "anything"},
		"a gzip label on a plaintext body":     {"gzip", `{"error":"plain"}`},
		"several encodings":                    {"gzip, br", "anything"},
	} {
		t.Run(name, func(t *testing.T) {
			resp := fasthttp.AcquireResponse()
			defer fasthttp.ReleaseResponse(resp)
			resp.Header.Set("Content-Encoding", tc.encoding)
			resp.SetBodyStream(strings.NewReader(tc.body), -1)
			MaterializeStreamErrorBody(ctx, resp)
			if got := string(resp.Body()); got != streamErrorBodyUnreadable {
				t.Errorf("body = %q, want the fixed message", got)
			}
			if ce := resp.Header.Peek("Content-Encoding"); len(ce) != 0 {
				t.Errorf("Content-Encoding %q is left on the plaintext fallback", ce)
			}
		})
	}
}

// TestReadStreamErrorBodyHTTP: a net/http error body is read up to 512 KiB and
// closed once; one that stalls is given up at the idle timeout (before the total
// deadline), closed once, and replaced by the fixed message.
func TestReadStreamErrorBodyHTTP(t *testing.T) {
	ctx := streamingErrorContext(context.Background(), stallIdle)

	whole := &closeCountingBody{Reader: strings.NewReader(`{"message":"throttled"}`)}
	if got := string(ReadStreamErrorBodyHTTP(ctx, whole)); got != `{"message":"throttled"}` {
		t.Errorf("body = %q, want the provider's message", got)
	}
	if whole.closes.Load() != 1 {
		t.Errorf("a complete body was closed %d times, want once", whole.closes.Load())
	}

	large := &closeCountingBody{Reader: bytes.NewReader(bytes.Repeat([]byte("e"), 600*1024))}
	if got := len(ReadStreamErrorBodyHTTP(ctx, large)); got != 512*1024 {
		t.Errorf("body is %d bytes, want the 512 KiB bound", got)
	}

	stalled := newCloseCountingStream([]byte(`{"message":"par`))
	done := make(chan []byte, 1)
	go func() { done <- ReadStreamErrorBodyHTTP(ctx, stalled) }()
	select {
	case got := <-done:
		if string(got) != streamErrorBodyUnreadable {
			t.Errorf("body = %q, want the fixed message", got)
		}
	case <-time.After(idleOnlyBound(stallIdle)):
		t.Fatal("a stalled net/http error body was not given up at the idle timeout")
	}
	if got := stalled.closes.Load(); got != 1 {
		t.Errorf("a stalled body was closed %d times, want once", got)
	}
}

// closeCountingBody is an io.ReadCloser over a reader that counts its closes.
type closeCountingBody struct {
	io.Reader
	closes atomic.Int32
}

// Close counts the call.
func (b *closeCountingBody) Close() error {
	b.closes.Add(1)
	return nil
}

// tricklingBody serves one byte at a time, each just inside the idle timeout, for
// far longer than any total deadline, until it is closed; it counts its closes.
type tricklingBody struct {
	every  time.Duration
	closed chan struct{}
	once   sync.Once
	closes atomic.Int32
}

// newTricklingBody returns a body that serves one byte every interval.
func newTricklingBody(every time.Duration) *tricklingBody {
	return &tricklingBody{every: every, closed: make(chan struct{})}
}

// Read waits one interval and serves one byte, or fails once the body is closed.
func (b *tricklingBody) Read(p []byte) (int, error) {
	select {
	case <-b.closed:
		return 0, io.ErrClosedPipe
	case <-time.After(b.every):
	}
	if len(p) == 0 {
		return 0, nil
	}
	p[0] = 'e'
	return 1, nil
}

// Close counts the call and makes later reads fail.
func (b *tricklingBody) Close() error {
	b.closes.Add(1)
	b.once.Do(func() { close(b.closed) })
	return nil
}

// TestStreamErrorBodyReadHasATotalDeadline: an error body that trickles one
// byte just inside the idle timeout is given up once the whole read passes a
// small multiple of the idle timeout, on the fasthttp and the net/http path,
// instead of being read until 512 KiB arrive; the body is closed once and
// replaced by the fixed message.
func TestStreamErrorBodyReadHasATotalDeadline(t *testing.T) {
	const idle = 100 * time.Millisecond
	t.Run("net/http", func(t *testing.T) {
		body := newTricklingBody(idle / 4)
		done := make(chan []byte, 1)
		go func() { done <- ReadStreamErrorBodyHTTP(streamingErrorContext(context.Background(), idle), body) }()
		select {
		case got := <-done:
			if string(got) != streamErrorBodyUnreadable {
				t.Errorf("body = %q, want the fixed message", got)
			}
		case <-time.After(3 * time.Second):
			_ = body.Close()
			t.Fatal("a trickling error body held the read past its total deadline")
		}
		if got := body.closes.Load(); got != 1 {
			t.Errorf("closed %d times, want once", got)
		}
	})
	t.Run("fasthttp", func(t *testing.T) {
		body := newTricklingBody(idle / 4)
		resp := fasthttp.AcquireResponse()
		defer fasthttp.ReleaseResponse(resp)
		resp.SetStatusCode(fasthttp.StatusBadGateway)
		resp.SetBodyStream(body, -1)
		if !materializeWithin(streamingErrorContext(context.Background(), idle), resp, 3*time.Second) {
			_ = body.Close()
			t.Fatal("a trickling error body held the read past its total deadline")
		}
		if got := string(resp.Body()); got != streamErrorBodyUnreadable {
			t.Errorf("body = %q, want the fixed message", got)
		}
		if got := body.closes.Load(); got != 1 {
			t.Errorf("closed %d times, want once", got)
		}
	})
}
