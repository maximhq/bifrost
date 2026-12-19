package utils

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
	"unicode/utf8"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/valyala/fasthttp"
	"github.com/valyala/fasthttp/fasthttputil"
)

// TestBuildStreamingClient_KeepsHeaderTimeouts verifies the streaming client
// keeps the base ReadTimeout / WriteTimeout and carries a Transport, while
// preserving other config from the base. The timeouts bound dial, TLS
// handshake, request write and the wait for response headers only; the
// transport lifts them once headers arrive (issue #7034). MaxConnDuration is
// covered separately by TestBuildStreamingClient_PreservesMaxConnDuration.
func TestBuildStreamingClient_KeepsHeaderTimeouts(t *testing.T) {
	base := &fasthttp.Client{
		ReadTimeout:        30 * time.Second,
		WriteTimeout:       30 * time.Second,
		MaxConnDuration:    5 * time.Minute,
		MaxConnWaitTimeout: 15 * time.Second,
		MaxConnsPerHost:    123,
	}
	ConfigureDialer(base, false)

	stream := BuildStreamingClient(base)

	if stream.ReadTimeout != base.ReadTimeout {
		t.Errorf("ReadTimeout: got %v, want %v (header wait must be bounded)", stream.ReadTimeout, base.ReadTimeout)
	}
	if stream.WriteTimeout != base.WriteTimeout {
		t.Errorf("WriteTimeout: got %v, want %v (request write must be bounded)", stream.WriteTimeout, base.WriteTimeout)
	}
	if stream.Transport == nil {
		t.Error("Transport: got nil, want the context-aware transport that lifts the deadline after headers")
	}
	if !stream.StreamResponseBody {
		t.Error("StreamResponseBody: got false, want true")
	}
	if stream.MaxConnWaitTimeout != base.MaxConnWaitTimeout {
		t.Errorf("MaxConnWaitTimeout should be preserved: got %v, want %v",
			stream.MaxConnWaitTimeout, base.MaxConnWaitTimeout)
	}
	if stream.MaxConnsPerHost != base.MaxConnsPerHost {
		t.Errorf("MaxConnsPerHost should be preserved: got %v, want %v",
			stream.MaxConnsPerHost, base.MaxConnsPerHost)
	}
}

// TestBuildStreamingClient_BaseUnchanged verifies BuildStreamingClient does not
// mutate the base client (since unary callers still need the 30s timeout).
func TestBuildStreamingClient_BaseUnchanged(t *testing.T) {
	base := &fasthttp.Client{
		ReadTimeout:     30 * time.Second,
		WriteTimeout:    30 * time.Second,
		MaxConnDuration: 5 * time.Minute,
	}
	_ = BuildStreamingClient(base)

	if base.ReadTimeout != 30*time.Second {
		t.Errorf("base ReadTimeout mutated: got %v, want 30s", base.ReadTimeout)
	}
	if base.MaxConnDuration != 5*time.Minute {
		t.Errorf("base MaxConnDuration mutated: got %v, want 5m", base.MaxConnDuration)
	}
}

func TestProviderBodyIdleTimeoutPreservesBufferedUnaryBudget(t *testing.T) {
	base := &fasthttp.Client{ReadTimeout: 30 * time.Second}
	ConfigureProviderDialer(base, schemas.NetworkConfig{AllowPrivateNetwork: true, StreamIdleTimeoutInSeconds: 1})
	if base.StreamResponseBody || base.ReadTimeout != 30*time.Second {
		t.Fatal("buffered unary request budget changed")
	}
	for _, client := range []*fasthttp.Client{BuildStreamingClient(base), BuildLargeResponseClient(base, 1024)} {
		if client.Transport.(*contextTransport).idleTimeout != time.Second || !client.StreamResponseBody {
			t.Fatal("streamed response body did not inherit the provider idle timeout")
		}
	}
}

// TestBuildStreamingClient_LongStreamSurvives verifies that a stream sending
// chunks every 500ms for 2.5s (total) is not killed by the base client's 1s
// ReadTimeout. The request goes through DoStreamingRequest, which is the
// contract for streaming clients: the ReadTimeout bounds the wait for
// response headers and is lifted once they arrive, so it can never cut a
// healthy body.
func TestBuildStreamingClient_LongStreamSurvives(t *testing.T) {
	const chunkInterval = 500 * time.Millisecond
	const totalChunks = 5 // 2.5s total, well past base ReadTimeout=1s

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		for i := 0; i < totalChunks; i++ {
			fmt.Fprintf(w, "data: chunk-%d\n\n", i)
			if flusher != nil {
				flusher.Flush()
			}
			time.Sleep(chunkInterval)
		}
	}))
	defer srv.Close()

	base := &fasthttp.Client{
		ReadTimeout:  1 * time.Second, // would abort the stream without the fix
		WriteTimeout: 1 * time.Second,
	}
	ConfigureDialer(base, false)
	stream := BuildStreamingClient(base)

	req := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseRequest(req)
	defer fasthttp.ReleaseResponse(resp)

	req.SetRequestURI(srv.URL)
	req.Header.SetMethod(http.MethodGet)
	resp.StreamBody = true

	if err := DoStreamingRequest(context.Background(), stream, req, resp); err != nil {
		t.Fatalf("DoStreamingRequest: %v", err)
	}
	if resp.StatusCode() != http.StatusOK {
		t.Fatalf("status: %d", resp.StatusCode())
	}

	scanner := bufio.NewScanner(resp.BodyStream())
	got := 0
	for scanner.Scan() {
		if line := scanner.Text(); len(line) >= 5 && line[:5] == "data:" {
			got++
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("scanner: %v", err)
	}
	if got != totalChunks {
		t.Errorf("chunks received: got %d, want %d (stream was likely killed early)", got, totalChunks)
	}
}

// TestBuildStreamingHTTPClient_ZerosTimeout verifies the net/http streaming
// client has Timeout=0 and shares the base's Transport.
func TestBuildStreamingHTTPClient_ZerosTimeout(t *testing.T) {
	transport := &http.Transport{ResponseHeaderTimeout: 10 * time.Second}
	base := &http.Client{
		Transport: transport,
		Timeout:   30 * time.Second,
	}

	stream := BuildStreamingHTTPClient(base)

	if stream.Timeout != 0 {
		t.Errorf("Timeout: got %v, want 0", stream.Timeout)
	}
	if stream.Transport != base.Transport {
		t.Error("Transport: streaming client should share base's Transport")
	}
	if base.Timeout != 30*time.Second {
		t.Errorf("base Timeout mutated: got %v, want 30s", base.Timeout)
	}
}

// TestBuildStreamingHTTPClient_Nil verifies nil base returns empty client
// (not a panic).
func TestBuildStreamingHTTPClient_Nil(t *testing.T) {
	stream := BuildStreamingHTTPClient(nil)
	if stream == nil {
		t.Fatal("BuildStreamingHTTPClient(nil) returned nil")
	}
	if stream.Timeout != 0 {
		t.Errorf("Timeout: got %v, want 0", stream.Timeout)
	}
}

// TestBuildStreamingHTTPClient_LongStreamSurvives verifies that the streaming
// client can read a response body that takes longer than the base client's
// Timeout — proving Timeout=0 actually lifts the whole-request deadline.
func TestBuildStreamingHTTPClient_LongStreamSurvives(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		for i := 0; i < 4; i++ {
			fmt.Fprintf(w, "data: chunk-%d\n\n", i)
			if flusher != nil {
				flusher.Flush()
			}
			time.Sleep(400 * time.Millisecond)
		}
	}))
	defer srv.Close()

	base := &http.Client{
		Transport: &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			DialContext:           (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
			ResponseHeaderTimeout: 5 * time.Second,
		},
		Timeout: 500 * time.Millisecond, // would abort the stream without the fix
	}
	stream := BuildStreamingHTTPClient(base)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, nil)
	if err != nil {
		t.Fatalf("NewRequestWithContext: %v", err)
	}
	resp, err := stream.Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	defer resp.Body.Close()

	scanner := bufio.NewScanner(resp.Body)
	got := 0
	for scanner.Scan() {
		if line := scanner.Text(); len(line) >= 5 && line[:5] == "data:" {
			got++
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("scanner: %v", err)
	}
	if got != 4 {
		t.Errorf("chunks received: got %d, want 4 (stream was likely killed by Timeout)", got)
	}
}

// TestBuildStreamingClient_PreservesMaxConnDuration pins the one property that
// lets a poisoned streaming pool recover without a process restart.
//
// MaxConnDuration is checked once per request, before the request is written
// (fasthttp client.go:3110): an over-age connection gets Connection: close set
// on the outgoing request, which makes the streaming close callback take
// CloseConn instead of ReleaseConn. It therefore cannot cut a live stream, and
// it is the only age-based eviction the streaming pool has. Zeroing it left a
// bad connection in HostClient.conns indefinitely, because the idle cleaner only
// evicts on lastUseTime and a connection that keeps being handed out never goes
// idle. ReadTimeout and WriteTimeout are kept as well: the transport applies
// them to the header phase only and lifts them before the body streams.
func TestBuildStreamingClient_PreservesMaxConnDuration(t *testing.T) {
	base := &fasthttp.Client{
		ReadTimeout:     30 * time.Second,
		WriteTimeout:    30 * time.Second,
		MaxConnDuration: 5 * time.Minute,
	}
	ConfigureDialer(base, false)

	stream := BuildStreamingClient(base)

	if stream.MaxConnDuration != base.MaxConnDuration {
		t.Errorf("MaxConnDuration: got %v, want %v (streaming connections must still age out)",
			stream.MaxConnDuration, base.MaxConnDuration)
	}
	if stream.ReadTimeout != base.ReadTimeout {
		t.Errorf("ReadTimeout: got %v, want %v", stream.ReadTimeout, base.ReadTimeout)
	}
	if stream.WriteTimeout != base.WriteTimeout {
		t.Errorf("WriteTimeout: got %v, want %v", stream.WriteTimeout, base.WriteTimeout)
	}
}

// silentUpstream accepts TCP connections, consumes whatever the client sends and
// never writes a byte back. It models Failover Bench scenario S06 from issue
// #7034: the upstream is alive, the connection is established, and no response
// headers ever arrive. Every accepted connection is closed on test cleanup so a
// goroutine that is still blocked on it (the pre-fix behaviour) can exit.
type silentUpstream struct {
	ln         net.Listener
	mu         sync.Mutex
	conns      []net.Conn
	accepted   atomic.Int32
	acceptedCh chan struct{} // one send per accepted connection
	hangups    chan struct{} // one send per accepted connection the client closed
}

// awaitAccept blocks until the upstream has accepted a connection, so a test
// asserts on the accepted-connection header wait rather than on a connect that
// is still queued. Safe from any goroutine; returns false on timeout.
func (s *silentUpstream) awaitAccept(timeout time.Duration) bool {
	select {
	case <-s.acceptedCh:
		return true
	case <-time.After(timeout):
		return false
	}
}

func (s *silentUpstream) waitAccepted(t *testing.T) {
	t.Helper()
	if !s.awaitAccept(2 * time.Second) {
		t.Fatal("upstream never accepted the client connection")
	}
}

func newSilentUpstream(t *testing.T) *silentUpstream {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	s := &silentUpstream{ln: ln, acceptedCh: make(chan struct{}, 64), hangups: make(chan struct{}, 64)}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			s.accepted.Add(1)
			s.mu.Lock()
			s.conns = append(s.conns, conn)
			s.mu.Unlock()
			select {
			case s.acceptedCh <- struct{}{}:
			default:
			}
			go func() {
				buf := make([]byte, 4096)
				for {
					if _, err := conn.Read(buf); err != nil {
						// Read only fails once the client hangs up or cleanup closes
						// the socket; the server itself never writes.
						select {
						case s.hangups <- struct{}{}:
						default:
						}
						return
					}
				}
			}()
		}
	}()
	t.Cleanup(func() {
		ln.Close()
		s.mu.Lock()
		defer s.mu.Unlock()
		for _, c := range s.conns {
			c.Close()
		}
	})
	return s
}

func (s *silentUpstream) URL() string { return "http://" + s.ln.Addr().String() }

func newSilentStreamingRequest(target string) (*fasthttp.Request, *fasthttp.Response) {
	req := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()
	req.SetRequestURI(target + "/v1/chat/completions")
	req.Header.SetMethod(http.MethodPost)
	req.Header.SetContentType("application/json")
	req.SetBodyString(`{"model":"fb-s06-no-response","stream":true}`)
	return req, resp
}

// TestDoStreamingRequest_SilentUpstreamTimesOutAtHeaderWait is the regression
// test for issue #7034. A streaming request to an upstream that accepts the
// connection and never sends headers must fail with fasthttp.ErrTimeout once
// the client's ReadTimeout (default_request_timeout_in_seconds) elapses, so the
// core retry/fallback loop regains control. Before the fix the streaming client
// had ReadTimeout=0 and DoStreamingRequest blocked until the upstream closed.
func TestDoStreamingRequest_SilentUpstreamTimesOutAtHeaderWait(t *testing.T) {
	upstream := newSilentUpstream(t)

	base := &fasthttp.Client{
		ReadTimeout:  300 * time.Millisecond,
		WriteTimeout: 300 * time.Millisecond,
	}
	ConfigureDialer(base, true)
	stream := BuildStreamingClient(base)

	req, resp := newSilentStreamingRequest(upstream.URL())

	errCh := make(chan error, 1)
	start := time.Now()
	go func() { errCh <- DoStreamingRequest(context.Background(), stream, req, resp) }()
	upstream.waitAccepted(t)

	select {
	case err := <-errCh:
		elapsed := time.Since(start)
		if !errors.Is(err, fasthttp.ErrTimeout) {
			t.Fatalf("DoStreamingRequest error = %v, want fasthttp.ErrTimeout", err)
		}
		if elapsed > 2*time.Second {
			t.Fatalf("timed out after %v, want roughly the 300ms ReadTimeout", elapsed)
		}
		fasthttp.ReleaseRequest(req)
		fasthttp.ReleaseResponse(resp)
	case <-time.After(3 * time.Second):
		t.Fatalf("header wait is unbounded: DoStreamingRequest did not return within 3s while the upstream stayed silent (accepted %d conn(s)); issue #7034", upstream.accepted.Load())
	}
}

// TestDoStreamingRequest_CtxCancelClosesSocketDuringHeaderWait verifies that
// cancelling the request context while waiting for response headers unblocks
// DoStreamingRequest promptly and closes the upstream socket, instead of
// leaving a goroutine parked on the read until the client's ReadTimeout.
func TestDoStreamingRequest_CtxCancelClosesSocketDuringHeaderWait(t *testing.T) {
	upstream := newSilentUpstream(t)

	base := &fasthttp.Client{
		ReadTimeout:  10 * time.Second,
		WriteTimeout: 10 * time.Second,
	}
	ConfigureDialer(base, true)
	stream := BuildStreamingClient(base)

	req, resp := newSilentStreamingRequest(upstream.URL())

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	start := time.Now()
	go func() { errCh <- DoStreamingRequest(ctx, stream, req, resp) }()
	upstream.waitAccepted(t) // cancel lands on an accepted connection in its header wait
	cancel()

	select {
	case err := <-errCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("DoStreamingRequest error = %v, want context.Canceled", err)
		}
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("cancellation took %v to unblock the header wait", elapsed)
		}
		fasthttp.ReleaseRequest(req)
		fasthttp.ReleaseResponse(resp)
	case <-time.After(3 * time.Second):
		t.Fatal("context cancellation does not reach the socket: DoStreamingRequest still blocked 3s after cancel()")
	}

	select {
	case <-upstream.hangups:
		// The client closed its end of the connection: nothing is leaked.
	case <-time.After(2 * time.Second):
		t.Fatal("upstream never observed the client hanging up: the cancelled request's socket is still open")
	}
}

// TestBuildLargeResponseClient_SilentUpstreamTimesOutAtHeaderWait covers the
// large-response variant of #7034: PrepareResponseStreaming swaps in a client
// built by BuildLargeResponseClient, which also used to zero ReadTimeout, so a
// unary request with a large-response threshold hung on a silent upstream.
func TestBuildLargeResponseClient_SilentUpstreamTimesOutAtHeaderWait(t *testing.T) {
	upstream := newSilentUpstream(t)

	base := &fasthttp.Client{
		ReadTimeout:  300 * time.Millisecond,
		WriteTimeout: 300 * time.Millisecond,
	}
	ConfigureDialer(base, true)

	req, resp := newSilentStreamingRequest(upstream.URL())

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyLargeResponseThreshold, int64(1024))
	active := PrepareResponseStreaming(ctx, base, resp)
	if active == base {
		t.Fatal("PrepareResponseStreaming did not build a large-response client")
	}

	type result struct {
		err  *schemas.BifrostError
		wait func()
	}
	resCh := make(chan result, 1)
	start := time.Now()
	go func() {
		_, bifrostErr, wait := MakeRequestWithContext(ctx, active, req, resp)
		resCh <- result{err: bifrostErr, wait: wait}
	}()
	upstream.waitAccepted(t)

	select {
	case res := <-resCh:
		res.wait()
		if res.err == nil {
			t.Fatal("expected a timeout error from a silent upstream")
		}
		if res.err.Error.Type == nil || *res.err.Error.Type != schemas.RequestTimedOut {
			t.Fatalf("error type = %v, want RequestTimedOut", res.err.Error.Type)
		}
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("timed out after %v, want roughly the 300ms ReadTimeout", elapsed)
		}
		fasthttp.ReleaseRequest(req)
		fasthttp.ReleaseResponse(resp)
	case <-time.After(3 * time.Second):
		t.Fatal("header wait is unbounded on the large-response client: MakeRequestWithContext did not return within 3s")
	}
}

// TestBuildLargeResponseClient_HeaderDeadlineDoesNotCapBody is the guard for
// the opposite direction: once headers have arrived, a large body that takes
// longer than ReadTimeout to download must still be readable to the end.
func TestBuildLargeResponseClient_HeaderDeadlineDoesNotCapBody(t *testing.T) {
	const chunks = 5
	const chunkInterval = 400 * time.Millisecond // 2s total, past the 1s ReadTimeout
	payload := make([]byte, 2048)
	for i := range payload {
		payload[i] = 'x'
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", fmt.Sprint(len(payload)*chunks))
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		for range chunks {
			w.Write(payload) //nolint:errcheck
			if flusher != nil {
				flusher.Flush()
			}
			time.Sleep(chunkInterval)
		}
	}))
	defer srv.Close()

	base := &fasthttp.Client{
		ReadTimeout:  1 * time.Second,
		WriteTimeout: 1 * time.Second,
	}
	ConfigureDialer(base, true)

	req := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseRequest(req)
	req.SetRequestURI(srv.URL)
	req.Header.SetMethod(http.MethodGet)

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyLargeResponseThreshold, int64(1024))
	active := PrepareResponseStreaming(ctx, base, resp)

	_, bifrostErr, wait := MakeRequestWithContext(ctx, active, req, resp)
	defer wait()
	if bifrostErr != nil {
		t.Fatalf("MakeRequestWithContext: %s", bifrostErr.Error.Message)
	}
	defer ReleaseStreamingResponse(ctx, resp)
	if resp.StatusCode() != http.StatusOK {
		t.Fatalf("status: %d", resp.StatusCode())
	}
	body := resp.BodyStream()
	if body == nil {
		t.Fatal("expected a streamed body on the large-response client")
	}
	got, err := io.ReadAll(body)
	if err != nil {
		t.Fatalf("reading body: %v (stream was likely killed by ReadTimeout)", err)
	}
	if len(got) != len(payload)*chunks {
		t.Fatalf("body bytes: got %d, want %d", len(got), len(payload)*chunks)
	}
}

// fasthttp writes the unary response after the handler's deferred cancel runs.
func TestMakeRequestWithContext_UnaryBodySurvivesHandlerCancel(t *testing.T) {
	payload := bytes.Repeat([]byte("x"), 2<<20)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, "/raw", http.StatusTemporaryRedirect)
			return
		}
		if r.URL.Path == "/chunked" {
			w.(http.Flusher).Flush()
		} else {
			w.Header().Set("Content-Length", fmt.Sprint(len(payload)))
		}
		_, _ = w.Write(payload)
	}))
	t.Cleanup(srv.Close)

	for _, path := range []string{"raw", "redirect", "known_length", "chunked"} {
		t.Run(path, func(t *testing.T) {
			ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
			defer cancel()
			ctx.SetValue(schemas.BifrostContextKeyLargeResponseThreshold, int64(1024))
			req, resp := fasthttp.AcquireRequest(), fasthttp.AcquireResponse()
			defer fasthttp.ReleaseRequest(req)
			req.SetRequestURI(srv.URL + "/" + path)
			client := PrepareResponseStreaming(ctx, &fasthttp.Client{}, resp)
			defer client.CloseIdleConnections()
			var requestErr *schemas.BifrostError
			var wait func()
			if path == "redirect" {
				_, requestErr, wait = MakeRequestWithContextFollowRedirects(ctx, client, req, resp, 1)
			} else {
				_, requestErr, wait = MakeRequestWithContext(ctx, client, req, resp)
			}
			wait()
			if requestErr != nil {
				fasthttp.ReleaseResponse(resp)
				t.Fatal(requestErr)
			}
			body := resp.BodyStream()
			if path == "known_length" || path == "chunked" {
				_, large, err := FinalizeResponseWithLargeDetection(ctx, resp, nil)
				if err != nil || !large {
					fasthttp.ReleaseResponse(resp)
					t.Fatalf("finalize: large=%t err=%v", large, err)
				}
				reader := ctx.Value(schemas.BifrostContextKeyLargeResponseReader).(io.ReadCloser)
				defer reader.Close()
				body = reader
			} else {
				defer fasthttp.ReleaseResponse(resp)
			}

			cancel()
			got, err := io.ReadAll(body)
			if err != nil || !bytes.Equal(got, payload) {
				t.Fatalf("after handler cancel: got %d of %d bytes, err=%v", len(got), len(payload), err)
			}
		})
	}
}

func TestLargeUnaryCloseSkipsUninterruptibleReader(t *testing.T) {
	resp := fasthttp.AcquireResponse()
	resp.SetBodyStream(prefetchReadFunc(func([]byte) (int, error) {
		t.Error("Close read from a stream it cannot interrupt")
		return 0, io.EOF
	}), -1)
	reader := &LargeResponseReader{Resp: resp}
	if err := reader.Close(); err != nil || reader.Resp != nil {
		t.Fatalf("Close returned %v, retained response %t", err, reader.Resp != nil)
	}
}

func TestLargeUnaryCloseBoundsUnreadBody(t *testing.T) {
	for _, mode := range []string{"trickle", "byte_cap", "handler_cancelled"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				defer waitForFastHTTPClientCleaner()
				conn, peer := net.Pipe()
				defer conn.Close()
				defer peer.Close()
				go func() {
					defer peer.Close()
					if !readRequest(bufio.NewReader(peer)) {
						return
					}
					_, err := io.WriteString(peer, "HTTP/1.1 200 OK\r\nContent-Length: 1048576\r\n\r\nx")
					payload := []byte("x")
					if mode == "byte_cap" {
						payload = make([]byte, maxStreamDrainBytes)
					}
					for i := 0; i < 32 && err == nil; i++ {
						time.Sleep(20 * time.Millisecond)
						_, err = peer.Write(payload)
					}
				}()
				ctx, resp, put := largeResponseRequestWithTimeouts(t, "http://scripted/large", func(string) (net.Conn, error) { return conn, nil }, time.Second, 0)
				defer put()
				defer ctx.Cancel()
				ctx.SetValue(schemas.BifrostContextKeyLargePayloadPrefetchSize, 1)
				raw := resp.BodyStream().(*streamBody)
				_, large, err := FinalizeResponseWithLargeDetection(ctx, resp, nil)
				if err != nil || !large {
					fasthttp.ReleaseResponse(resp)
					t.Fatalf("expected a large unary handoff, got large=%t err=%v", large, err)
				}
				reader := ctx.Value(schemas.BifrostContextKeyLargeResponseReader).(*LargeResponseReader)
				const limit = 1 << 20
				remaining := &io.LimitedReader{R: raw.reader, N: limit}
				raw.reader = remaining
				var discarded bool
				release := raw.release
				raw.release = func(discard bool) { discarded = discard; release(discard) }
				if mode == "handler_cancelled" {
					ctx.Cancel()
				}
				start := time.Now()
				if err := reader.Close(); err != nil {
					t.Fatal(err)
				}
				elapsed, drained := time.Since(start), limit-remaining.N
				if !discarded || elapsed > defaultStreamDrainTimeout || drained > maxStreamDrainBytes {
					t.Fatalf("early Close: discarded=%t, elapsed=%v, drained=%d", discarded, elapsed, drained)
				}
				if mode == "trickle" && (drained == 0 || elapsed != defaultStreamDrainTimeout) {
					t.Fatalf("trickling drain: read %d bytes in %v", drained, elapsed)
				}
				if mode == "byte_cap" && drained != maxStreamDrainBytes {
					t.Fatalf("byte-limited drain read %d bytes", drained)
				}
			})
		})
	}
}

// stallingLargeServer advertises a large Content-Length, writes prelude bytes,
// flushes, then holds the connection open without writing anything else until
// the test ends. It models an upstream that stalls mid-body on a unary
// large-response download.
func stallingLargeServer(t *testing.T, contentLength, prelude int) *httptest.Server {
	t.Helper()
	hold := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Length", fmt.Sprint(contentLength))
		w.WriteHeader(http.StatusOK)
		chunk := make([]byte, prelude)
		for i := range chunk {
			chunk[i] = 'x'
		}
		w.Write(chunk) //nolint:errcheck
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		<-hold
	}))
	// Cleanups run last-in first-out: release the handler before srv.Close waits
	// for it, otherwise a test that failed while the upstream was stalled hangs.
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(hold) })
	return srv
}

// largeResponseRequest returns a context with the large-response threshold and a
// short stream idle timeout, and performs the unary request through the
// large-response client the way a provider does.
func largeResponseRequest(t *testing.T, srv *httptest.Server, idle time.Duration) (*schemas.BifrostContext, *fasthttp.Response, func()) {
	t.Helper()
	return largeResponseRequestWithTimeouts(t, srv.URL, nil, idle, 0)
}

func largeResponseRequestWithTimeouts(t *testing.T, uri string, dial fasthttp.DialFunc, override time.Duration, providerSeconds int) (*schemas.BifrostContext, *fasthttp.Response, func()) {
	t.Helper()
	base := &fasthttp.Client{Dial: dial, ReadTimeout: 5 * time.Second, WriteTimeout: 5 * time.Second}
	ConfigureProviderDialer(base, schemas.NetworkConfig{AllowPrivateNetwork: true, StreamIdleTimeoutInSeconds: providerSeconds})

	req := fasthttp.AcquireRequest()
	resp := fasthttp.AcquireResponse()
	req.SetRequestURI(uri)
	req.Header.SetMethod(http.MethodGet)

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyLargeResponseThreshold, int64(1024))
	if override > 0 {
		ctx.SetValue(schemas.BifrostContextKeyStreamIdleTimeout, override)
	}
	active := PrepareResponseStreaming(ctx, base, resp)

	_, bifrostErr, wait := MakeRequestWithContext(ctx, active, req, resp)
	wait()
	if bifrostErr != nil {
		t.Fatalf("MakeRequestWithContext: %s", bifrostErr.Error.Message)
	}
	return ctx, resp, func() {
		fasthttp.ReleaseRequest(req)
		active.CloseIdleConnections()
	}
}

// TestFinalizeResponseWithLargeDetection_StallDuringPrefetchReturnsError covers
// an upstream that stalls before the 64KB prefetch completes. The prefetch runs
// inside the provider call, so without an idle bound the provider worker is
// pinned for as long as the upstream keeps the socket open (PR #7104 review).
func TestFinalizeResponseWithLargeDetection_StallDuringPrefetchReturnsError(t *testing.T) {
	srv := stallingLargeServer(t, 256*1024, 10) // 10 bytes, then silence
	ctx, resp, release := largeResponseRequest(t, srv, 300*time.Millisecond)
	defer release()

	type result struct {
		isLarge bool
		err     *schemas.BifrostError
	}
	done := make(chan result, 1)
	start := time.Now()
	go func() {
		_, isLarge, err := FinalizeResponseWithLargeDetection(ctx, resp, nil)
		done <- result{isLarge: isLarge, err: err}
	}()
	select {
	case res := <-done:
		if res.isLarge || res.err == nil {
			t.Fatalf("expected a decode error from the stalled prefetch, got isLarge=%v err=%v", res.isLarge, res.err)
		}
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("prefetch stall took %v to surface, want roughly the 300ms idle timeout", elapsed)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("large-response prefetch has no idle bound: FinalizeResponseWithLargeDetection did not return within 3s on a stalled upstream")
	}
}

type readStartedConn struct {
	net.Conn
	started chan struct{}
	once    sync.Once
}

type noReadDeadlineConn struct{ net.Conn }

func (noReadDeadlineConn) SetReadDeadline(time.Time) error { return nil }

// Let fasthttp's idle-connection and host-client cleaners observe the empty
// pool on their next virtual ticks before the test exits.
func waitForFastHTTPClientCleaner() {
	time.Sleep(fasthttp.DefaultMaxIdleConnDuration + time.Second)
	synctest.Wait()
}

func TestLargeResponseConfiguredIdleTimeout(t *testing.T) {
	for _, phase := range []string{"gzip_header", "decoded_prefetch", "after_handoff"} {
		for _, override := range []time.Duration{0, 30 * time.Millisecond} {
			run := func(t *testing.T) {
				defer waitForFastHTTPClientCleaner()
				conn, peer := net.Pipe()
				defer conn.Close()
				defer peer.Close()
				var prefix bytes.Buffer
				encoding := "Content-Encoding: gzip\r\n"
				switch phase {
				case "after_handoff":
					encoding = ""
					prefix.WriteString("ok")
				case "decoded_prefetch":
					// Finish the gzip header and leave the member open without decoded data.
					if err := gzip.NewWriter(&prefix).Flush(); err != nil {
						t.Fatal(err)
					}
				}
				go func() {
					if readRequest(bufio.NewReader(peer)) {
						_, _ = fmt.Fprintf(peer, "HTTP/1.1 200 OK\r\nContent-Length: 2097152\r\n%s\r\n%s", encoding, prefix.Bytes())
					}
				}()
				probe := &recordingReadDeadlineConn{Conn: conn}
				dial := func(string) (net.Conn, error) { return probe, nil }
				ctx, resp, putRequest := largeResponseRequestWithTimeouts(t, "http://scripted/large", dial, override, 1)
				defer putRequest()
				defer ctx.Cancel()
				ctx.SetValue(schemas.BifrostContextKeyLargePayloadPrefetchSize, 2)
				if phase == "decoded_prefetch" {
					// Only the decoded idle timer can end this read.
					raw := resp.BodyStream().(*streamBody).conn
					raw.Conn = noReadDeadlineConn{raw.Conn}
				}

				budget := time.Second
				if override > 0 {
					budget = override
				}
				// Unblock the read if both timeout mechanisms regress. Virtual time
				// advances only when the test and the reader are blocked.
				watchdog := time.AfterFunc(3*budget, func() { _ = peer.Close() })
				defer watchdog.Stop()
				probe.deadline = time.Time{}
				started := time.Now()
				_, large, err := FinalizeResponseWithLargeDetection(ctx, resp, nil)
				var cause error
				if large {
					body := ctx.Value(schemas.BifrostContextKeyLargeResponseReader).(*LargeResponseReader)
					defer body.Close()
					ctx.Cancel()
					// Only a deadline armed by the downstream read can satisfy the check.
					probe.deadline = time.Time{}
					started = time.Now()
					_, cause = io.Copy(io.Discard, body)
				} else {
					defer fasthttp.ReleaseResponse(resp)
					if err != nil && err.Error != nil {
						cause = err.Error.Error
					}
				}
				if large != (phase == "after_handoff") || !errors.Is(cause, ErrStreamIdleTimeout) {
					t.Fatalf("large=%t cause=%v, want the configured body idle timeout during %s", large, cause, phase)
				}
				if elapsed := time.Since(started); elapsed != budget {
					t.Errorf("%s timed out after %v, want %v", phase, elapsed, budget)
				}
				if phase == "decoded_prefetch" {
					if ctx.Value(schemas.BifrostContextKeyConnectionClosed) != true {
						t.Fatal("decoded idle timer did not close the stalled read")
					}
				} else if !probe.setAt.Equal(started) || !probe.deadline.Equal(started.Add(budget)) {
					t.Errorf("%s socket deadline armed at %v for %v, want %v for %v", phase, probe.setAt, probe.deadline, started, started.Add(budget))
				}
			}
			t.Run(phase+"/"+override.String(), func(t *testing.T) { synctest.Test(t, run) })
		}
	}
}

type prefetchReadFunc func([]byte) (int, error)

func (f prefetchReadFunc) Read(p []byte) (int, error) { return f(p) }

func TestFinalizeResponseWithLargeDetection_FixedLengthPrefetch(t *testing.T) {
	const declared = 4096
	for _, sent := range []int{0, declared / 2, declared} {
		t.Run(fmt.Sprint(sent), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Length", fmt.Sprint(declared))
				w.WriteHeader(http.StatusOK)
				w.(http.Flusher).Flush()
				_, _ = io.WriteString(w, strings.Repeat("x", sent))
			}))
			defer srv.Close()
			ctx, resp, release := largeResponseRequest(t, srv, time.Second)
			defer release()
			defer ctx.Cancel()
			_, large, err := FinalizeResponseWithLargeDetection(ctx, resp, nil)
			body, _ := ctx.Value(schemas.BifrostContextKeyLargeResponseReader).(*LargeResponseReader)
			if body != nil {
				defer body.Close()
			} else {
				defer fasthttp.ReleaseResponse(resp)
			}
			if sent < declared {
				if err == nil || err.Error == nil || !errors.Is(err.Error.Error, io.ErrUnexpectedEOF) || large || body != nil {
					t.Fatalf("handed off a truncated response: sent=%d large=%v error=%v", sent, large, err)
				}
				return
			}
			if err != nil || !large || body == nil {
				t.Fatalf("expected complete large response, got large=%v error=%v", large, err)
			}
			got, readErr := io.ReadAll(body)
			if readErr != nil || string(got) != strings.Repeat("x", declared) {
				t.Fatalf("delivered %d of %d bytes: %v", len(got), declared, readErr)
			}
		})
	}
}

func TestFinalizeResponseWithLargeDetection_PrefetchEndsWithDataAndError(t *testing.T) {
	for _, tc := range []struct {
		name     string
		declared int
		terminal error
		wantErr  error
	}{
		{"complete", 4, io.EOF, nil},
		{"short", 8, io.EOF, io.ErrUnexpectedEOF},
		{"read_failure", 4, io.ErrUnexpectedEOF, io.ErrUnexpectedEOF},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			defer ctx.Cancel()
			ctx.SetValue(schemas.BifrostContextKeyLargeResponseThreshold, int64(1))
			ctx.SetValue(schemas.BifrostContextKeyLargePayloadPrefetchSize, 4)
			resp := fasthttp.AcquireResponse()
			src := strings.NewReader("body")
			resp.SetBodyStream(prefetchReadFunc(func(p []byte) (int, error) {
				n, _ := src.Read(p)
				return n, tc.terminal
			}), tc.declared)
			_, large, err := FinalizeResponseWithLargeDetection(ctx, resp, nil)
			body, _ := ctx.Value(schemas.BifrostContextKeyLargeResponseReader).(*LargeResponseReader)
			if body != nil {
				defer body.Close()
			} else {
				defer fasthttp.ReleaseResponse(resp)
			}
			if tc.wantErr == nil {
				if err != nil || !large || body == nil {
					t.Fatalf("complete response was rejected: large=%v err=%v", large, err)
				}
				if data, readErr := io.ReadAll(body); readErr != nil || string(data) != "body" {
					t.Fatalf("complete response = %q, err=%v", data, readErr)
				}
			} else if err == nil || err.Error == nil || !errors.Is(err.Error.Error, tc.wantErr) || large || body != nil {
				t.Fatalf("expected %v before handoff, got large=%v err=%v", tc.wantErr, large, err)
			}
		})
	}
}

func TestFinalizeResponseWithLargeDetection_InterruptedHandoff(t *testing.T) {
	for _, tc := range []struct {
		name string
		size int
		gzip bool
	}{
		{"fixed", 32, false}, {"chunked", -1, false}, {"first_token", 32, false}, {"invalid_gzip", 32, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
			defer cancel()
			ctx.SetValue(schemas.BifrostContextKeyLargeResponseThreshold, int64(1))
			ctx.SetValue(schemas.BifrostContextKeyLargePayloadPrefetchSize, 2)
			var abort *AttemptAbort
			if tc.name == "first_token" {
				abort = NewAttemptAbort(time.Hour)
				defer abort.Disarm()
				ctx.SetValue(schemas.BifrostContextKeyStreamAttemptAbort, abort)
			}
			src := strings.NewReader(strings.Repeat("x", 32))
			resp := fasthttp.AcquireResponse()
			resp.SetBodyStream(prefetchReadFunc(func(p []byte) (int, error) {
				n, err := src.Read(p)
				if abort != nil {
					abort.Expire()
				} else {
					cancel()
				}
				return n, err
			}), tc.size)
			if tc.gzip {
				resp.Header.Set("Content-Encoding", "gzip")
			}
			_, large, err := FinalizeResponseWithLargeDetection(ctx, resp, nil)
			if r, ok := ctx.Value(schemas.BifrostContextKeyLargeResponseReader).(*LargeResponseReader); ok {
				r.Close()
				t.Fatal("published the interrupted reader")
			}
			defer fasthttp.ReleaseResponse(resp)
			want := error(context.Canceled)
			if abort != nil {
				want = ErrStreamFirstTokenTimeout
			}
			if tc.gzip {
				want = gzip.ErrHeader
			}
			if large || err == nil || err.Error == nil || !errors.Is(err.Error.Error, want) {
				t.Fatalf("large=%v error=%v, want %v", large, err, want)
			}
		})
	}
}

func (c *readStartedConn) Read(p []byte) (int, error) {
	if c.started != nil {
		c.once.Do(func() { close(c.started) })
	}
	return c.Conn.Read(p)
}

// A failed watchdog can interrupt the socket, but a worker stuck elsewhere
// must keep ownership of its response instead of racing a pool reset.
func releaseResponseAfterBodyWorker(t *testing.T, resp *fasthttp.Response, done <-chan struct{}, interrupt func()) {
	t.Helper()
	select {
	case <-done:
	default:
		interrupt()
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Error("body worker did not exit after interrupt")
			return
		}
	}
	fasthttp.ReleaseResponse(resp)
}

type waitOnIdleTimeoutLookup struct{ context.Context }

func (c waitOnIdleTimeoutLookup) Value(key any) any {
	if key == schemas.BifrostContextKeyStreamIdleTimeout {
		// Let any cancellation watcher installed before this lookup finish closing the body.
		synctest.Wait()
	}
	return c.Context.Value(key)
}

func TestFinalizeResponseWithLargeDetection_CancelBeforePrefetch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := schemas.NewBifrostContext(waitOnIdleTimeoutLookup{context.Background()}, schemas.NoDeadline)
		ctx.SetValue(schemas.BifrostContextKeyLargeResponseThreshold, int64(1))
		ctx.Cancel()
		client, peer := net.Pipe()
		defer client.Close()
		defer peer.Close()
		socket := &streamConn{Conn: client, ctx: context.Background(), readingBody: true}
		var resp fasthttp.Response
		resp.SetBodyStream(&streamBody{conn: socket, reader: socket, release: func(bool) {}}, 2)
		defer resp.CloseBodyStream()
		_, large, err := FinalizeResponseWithLargeDetection(ctx, &resp, nil)
		if large || err == nil || err.Error == nil || !errors.Is(err.Error.Error, context.Canceled) {
			t.Fatalf("expected cancellation before prefetch, got large=%t, err=%v", large, err)
		}
	})
}

// Cancellation still owns the provider's prefetch, including the first gzip read.
func TestFinalizeResponseWithLargeDetection_CancelDuringPrefetch(t *testing.T) {
	for _, encoding := range []string{"identity", "gzip"} {
		t.Run(encoding, func(t *testing.T) {
			hold := make(chan struct{})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Encoding", encoding)
				w.Header().Set("Content-Length", "2097152")
				w.(http.Flusher).Flush()
				<-hold
			}))
			defer srv.Close()
			defer close(hold)
			ctx, resp, release := largeResponseRequest(t, srv, 5*time.Second)
			defer release()
			defer ctx.Cancel()
			started := make(chan struct{})
			socket := resp.BodyStream().(*streamBody).conn
			socket.Conn = &readStartedConn{Conn: socket.Conn, started: started}
			done := make(chan struct{})
			defer releaseResponseAfterBodyWorker(t, resp, done, srv.CloseClientConnections)
			var result *schemas.BifrostError
			go func() {
				defer close(done)
				_, _, result = FinalizeResponseWithLargeDetection(ctx, resp, nil)
			}()
			select {
			case <-started:
			case <-done:
				t.Fatal("prefetch returned before reading the stalled body")
			case <-time.After(time.Second):
				t.Fatal("prefetch never entered the socket read")
			}
			ctx.Cancel()
			select {
			case <-done:
				if result == nil || result.Error == nil || !errors.Is(result.Error.Error, context.Canceled) {
					t.Fatalf("read error = %v, want context.Canceled", result)
				}
			case <-time.After(time.Second):
				t.Fatal("cancellation did not interrupt prefetch")
			}
		})
	}
}

// TestFinalizeResponseWithLargeDetection_StallAfterPrefetchUnblocksReader covers
// an upstream that stalls after the prefetch, while the transport is draining
// the LargeResponseReader to the client. The reader must fail with
// ErrStreamIdleTimeout instead of blocking the transport writer forever, and
// Close must not hang afterwards.
func TestFinalizeResponseWithLargeDetection_StallAfterPrefetchUnblocksReader(t *testing.T) {
	srv := stallingLargeServer(t, 256*1024, 96*1024) // more than the 64KB prefetch, then silence
	ctx, resp, release := largeResponseRequest(t, srv, 300*time.Millisecond)
	defer release()

	_, isLarge, bifrostErr := FinalizeResponseWithLargeDetection(ctx, resp, nil)
	if bifrostErr != nil {
		t.Fatalf("FinalizeResponseWithLargeDetection: %s", bifrostErr.Error.Message)
	}
	if !isLarge {
		t.Fatal("expected large-response mode")
	}
	reader, ok := ctx.Value(schemas.BifrostContextKeyLargeResponseReader).(io.ReadCloser)
	if !ok || reader == nil {
		t.Fatal("large response reader missing from context")
	}

	ctx.Cancel() // the handler has handed the body to the HTTP writer
	readErr := make(chan error, 1)
	start := time.Now()
	go func() {
		buf := make([]byte, 32*1024)
		for {
			if _, err := reader.Read(buf); err != nil {
				readErr <- err
				return
			}
		}
	}()
	select {
	case err := <-readErr:
		if !errors.Is(err, ErrStreamIdleTimeout) {
			t.Fatalf("reader error = %v, want ErrStreamIdleTimeout", err)
		}
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("stall took %v to surface, want roughly the 300ms idle timeout", elapsed)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("large-response reader has no idle bound: Read did not return within 3s on a stalled upstream")
	}

	closed := make(chan struct{})
	go func() {
		reader.Close() //nolint:errcheck
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("LargeResponseReader.Close hung after the idle timeout closed the stream")
	}
}

// TestFinalizeResponseWithLargeDetection_GzipClassifiedByDecompressedSize guards
// the size bound against compressed bodies: Content-Length describes the
// compressed bytes, so a gzip response that is small on the wire but large once
// decompressed must still enter large-response mode instead of being
// materialized in full through the "known small" branch (PR #7104 review).
func TestFinalizeResponseWithLargeDetection_GzipClassifiedByDecompressedSize(t *testing.T) {
	plain := bytes.Repeat([]byte("a"), 200*1024)
	var compressed bytes.Buffer
	zw := gzip.NewWriter(&compressed)
	if _, err := zw.Write(plain); err != nil {
		t.Fatalf("gzip write: %v", err)
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	if compressed.Len() > 1024 {
		t.Fatalf("fixture compressed to %d bytes, want under the 1KB threshold", compressed.Len())
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Set("Content-Length", fmt.Sprint(compressed.Len()))
		w.WriteHeader(http.StatusOK)
		w.Write(compressed.Bytes()) //nolint:errcheck
	}))
	defer srv.Close()

	ctx, resp, release := largeResponseRequest(t, srv, 5*time.Second)
	defer release()

	body, isLarge, bifrostErr := FinalizeResponseWithLargeDetection(ctx, resp, nil)
	if bifrostErr != nil {
		t.Fatalf("FinalizeResponseWithLargeDetection: %s", bifrostErr.Error.Message)
	}
	if !isLarge {
		t.Fatalf("gzip response of %d compressed bytes decompressing to %d bytes was buffered in full (len(body)=%d) past the 1KB threshold; large-response mode must be decided by decompressed size", compressed.Len(), len(plain), len(body))
	}
	reader, ok := ctx.Value(schemas.BifrostContextKeyLargeResponseReader).(io.ReadCloser)
	if !ok || reader == nil {
		t.Fatal("large response reader missing from context")
	}
	ctx.Cancel() // compressed bytes are still owned by the HTTP writer
	got, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("reading large response: %v", err)
	}
	if err := reader.Close(); err != nil {
		t.Fatalf("closing large response: %v", err)
	}
	if !bytes.Equal(got, plain) {
		t.Fatalf("decompressed body: got %d bytes, want %d", len(got), len(plain))
	}
}

// closingUpstream accepts connections, reads the request once, then closes the
// socket without sending a single response byte: the shape of Failover Bench
// S05 ("TCP reset before headers") and of any upstream that dies mid-request.
type closingUpstream struct {
	ln       net.Listener
	accepted atomic.Int32
}

func newClosingUpstream(t *testing.T) *closingUpstream {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	s := &closingUpstream{ln: ln}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			s.accepted.Add(1)
			go func() {
				buf := make([]byte, 64*1024)
				_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
				_, _ = conn.Read(buf)
				_ = conn.Close()
			}()
		}
	}()
	t.Cleanup(func() { ln.Close() })
	return s
}

func (s *closingUpstream) URL() string { return "http://" + s.ln.Addr().String() }

// TestContextTransport_FreshDialCloseBeforeHeadersNotRetried is a regression
// test for issue #7035. fasthttp's RetryIfErr hook (StaleConnectionRetryIfErr)
// exists to walk past pooled keep-alive sockets the upstream already closed. A
// socket dialed for this very request and then closed before any response byte
// is not stale, it is the upstream failing; fasthttp must not retry it on its
// own, so that Bifrost's max_retries stays the only retry budget.
func TestContextTransport_FreshDialCloseBeforeHeadersNotRetried(t *testing.T) {
	upstream := newClosingUpstream(t)

	base := &fasthttp.Client{ReadTimeout: 2 * time.Second, WriteTimeout: 2 * time.Second}
	ConfigureDialer(base, true)
	stream := BuildStreamingClient(base)

	req, resp := newSilentStreamingRequest(upstream.URL())
	defer fasthttp.ReleaseRequest(req)
	defer fasthttp.ReleaseResponse(resp)

	if err := DoStreamingRequest(context.Background(), stream, req, resp); err == nil {
		t.Fatal("DoStreamingRequest succeeded against an upstream that never answers")
	}
	if got := upstream.accepted.Load(); got != 1 {
		t.Fatalf("upstream accepted %d connection(s) for one request, want 1: fasthttp retried a fresh dial on its own (issue #7035)", got)
	}
}

// TestContextTransport_PooledStaleConnStillRetried guards what the fresh-dial
// rule must not take away (issue #4496): a request that lands on a pooled
// keep-alive socket the upstream has since closed is retried by fasthttp on a
// new socket, transparently to the caller.
func TestContextTransport_PooledStaleConnStillRetried(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { ln.Close() })
	var accepted atomic.Int32
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			n := accepted.Add(1)
			go func() {
				defer conn.Close()
				br := bufio.NewReader(conn)
				for {
					httpReq, err := http.ReadRequest(br)
					if err != nil {
						return
					}
					_, _ = io.Copy(io.Discard, httpReq.Body)
					_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: 2\r\n\r\n{}")
					if n == 1 {
						// The upstream's keep-alive expires while the client still
						// holds the socket in its pool.
						time.Sleep(50 * time.Millisecond)
						return
					}
				}
			}()
		}
	}()

	client := ConfigureDialer(&fasthttp.Client{ReadTimeout: 2 * time.Second, WriteTimeout: 2 * time.Second}, true)
	target := "http://" + ln.Addr().String()
	for i := 1; i <= 2; i++ {
		req, resp := newSilentStreamingRequest(target)
		if err := client.Do(req, resp); err != nil {
			t.Fatalf("request %d failed: %v (upstream accepted %d)", i, err, accepted.Load())
		}
		if resp.StatusCode() != http.StatusOK {
			t.Fatalf("request %d status = %d, want 200", i, resp.StatusCode())
		}
		fasthttp.ReleaseRequest(req)
		fasthttp.ReleaseResponse(resp)
		if i == 1 {
			time.Sleep(150 * time.Millisecond)
		}
	}
	if got := accepted.Load(); got != 2 {
		t.Fatalf("upstream accepted %d connection(s), want 2 (pooled socket found dead, one redial)", got)
	}
}

// TestContextTransport_PooledConnTruncatedBodyNotRetried: once a status line
// has been parsed the upstream has processed the request, so a body that is
// cut short must surface as an error rather than replay the POST on a new
// socket. The stale-connection walk is for sockets that fail before any
// response byte.
func TestContextTransport_PooledConnTruncatedBodyNotRetried(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { ln.Close() })
	var requests atomic.Int32
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				br := bufio.NewReader(conn)
				for {
					httpReq, err := http.ReadRequest(br)
					if err != nil {
						return
					}
					_, _ = io.Copy(io.Discard, httpReq.Body)
					if requests.Add(1) == 2 {
						// Headers promise 100 bytes; the socket dies after two.
						_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: 100\r\n\r\n{}")
						return
					}
					_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: 2\r\n\r\n{}")
				}
			}()
		}
	}()

	client := ConfigureDialer(&fasthttp.Client{ReadTimeout: 2 * time.Second, WriteTimeout: 2 * time.Second}, true)
	target := "http://" + ln.Addr().String()

	req, resp := newSilentStreamingRequest(target)
	if err := client.Do(req, resp); err != nil {
		t.Fatalf("first request failed: %v", err)
	}
	fasthttp.ReleaseRequest(req)
	fasthttp.ReleaseResponse(resp)

	req, resp = newSilentStreamingRequest(target)
	defer fasthttp.ReleaseRequest(req)
	defer fasthttp.ReleaseResponse(resp)
	err = client.Do(req, resp)
	if got := requests.Load(); got != 2 {
		t.Fatalf("upstream served %d request(s), want 2: the truncated response was replayed on a new socket (err=%v)", got, err)
	}
	if err == nil {
		t.Fatal("second request succeeded despite a truncated body")
	}
}

// TestDoStreamingRequest_FirstTokenDeadlineClosesSocketDuringHeaderWait: a
// stream attempt whose upstream never answers is cut off at its first-token
// deadline. The socket closes and the call returns ErrStreamFirstTokenTimeout,
// while the request context itself stays live for the fallback that follows.
func TestDoStreamingRequest_FirstTokenDeadlineClosesSocketDuringHeaderWait(t *testing.T) {
	upstream := newSilentUpstream(t)

	base := &fasthttp.Client{
		ReadTimeout:  10 * time.Second,
		WriteTimeout: 10 * time.Second,
	}
	ConfigureDialer(base, true)
	stream := BuildStreamingClient(base)

	req, resp := newSilentStreamingRequest(upstream.URL())

	parent, cancel := context.WithCancel(context.Background())
	defer cancel()
	abort := NewAttemptAbort(200 * time.Millisecond)
	ctx := context.WithValue(parent, schemas.BifrostContextKeyStreamAttemptAbort, abort)

	errCh := make(chan error, 1)
	start := time.Now()
	go func() { errCh <- DoStreamingRequest(ctx, stream, req, resp) }()

	select {
	case err := <-errCh:
		if !errors.Is(err, ErrStreamFirstTokenTimeout) {
			t.Fatalf("DoStreamingRequest error = %v, want ErrStreamFirstTokenTimeout", err)
		}
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("deadline took %v to unblock the header wait", elapsed)
		}
		fasthttp.ReleaseRequest(req)
		fasthttp.ReleaseResponse(resp)
	case <-time.After(3 * time.Second):
		t.Fatal("first-token deadline does not reach the socket: DoStreamingRequest still blocked after 3s")
	}
	if parent.Err() != nil {
		t.Fatal("a TTFT miss must not cancel the request context")
	}

	select {
	case <-upstream.hangups:
	case <-time.After(2 * time.Second):
		t.Fatal("upstream never observed the client hanging up: the cut-off attempt's socket is still open")
	}
}

// TestDoHTTPRequest_FirstTokenDeadlineEndsHeaderWait covers the net/http path
// (Bedrock): a missed first-token deadline ends the header wait without
// cancelling the request context.
func TestDoHTTPRequest_FirstTokenDeadlineEndsHeaderWait(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	defer close(release)

	parent, cancel := context.WithCancel(context.Background())
	defer cancel()
	abort := NewAttemptAbort(200 * time.Millisecond)
	ctx := context.WithValue(parent, schemas.BifrostContextKeyStreamAttemptAbort, abort)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL, nil)
	if err != nil {
		t.Fatalf("NewRequestWithContext: %v", err)
	}

	start := time.Now()
	resp, err := DoHTTPRequest(srv.Client(), req)
	if err == nil {
		resp.Body.Close()
		t.Fatal("expected the header wait to end with an error")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("deadline took %v to unblock the header wait", elapsed)
	}
	if !abort.Fired() {
		t.Fatal("abort did not fire")
	}
	if parent.Err() != nil {
		t.Fatal("a TTFT miss must not cancel the request context")
	}
}

// TestDoHTTPRequest_DisarmedDeadlineKeepsBody: once the first token arrived
// (Disarm), the attempt's child context must never cancel the body.
func TestDoHTTPRequest_DisarmedDeadlineKeepsBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		time.Sleep(300 * time.Millisecond)
		fmt.Fprint(w, "tail")
	}))
	defer srv.Close()

	abort := NewAttemptAbort(100 * time.Millisecond)
	ctx := context.WithValue(context.Background(), schemas.BifrostContextKeyStreamAttemptAbort, abort)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, nil)
	if err != nil {
		t.Fatalf("NewRequestWithContext: %v", err)
	}
	resp, err := DoHTTPRequest(srv.Client(), req)
	if err != nil {
		t.Fatalf("DoHTTPRequest: %v", err)
	}
	defer resp.Body.Close()
	if !abort.Disarm() {
		t.Fatal("disarm lost to a 100ms deadline right after headers")
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil || string(body) != "tail" {
		t.Fatalf("body = %q err = %v, want the full body after disarm", body, err)
	}
}

// A test can deliver deadline expiry after the socket enters its body read.
// The separate socket-deadline test covers expiry before Done is closed.
type signalledDeadline struct{ context.Context }

func (c signalledDeadline) Err() error {
	if c.Context.Err() != nil {
		return context.DeadlineExceeded
	}
	return nil
}

// A peer sends headers and then leaves the response body unfinished. Every
// read path, including deferred cleanup, must retain cancellation and idle protection.
func TestContextTransport_StreamBodyLifecycle(t *testing.T) {
	for _, path := range []string{"raw_body", "error_body_default", "error_materialization", "unary_error_materialization", "unary_rejected_201", "gzip_initialization", "stream_cleanup", "large_reader_close"} {
		for _, tc := range []struct {
			trigger string
			cause   error
		}{
			{"cancel", context.Canceled},
			{"deadline", context.DeadlineExceeded},
			{"idle", ErrStreamIdleTimeout},
			{"first_token", ErrStreamFirstTokenTimeout},
		} {
			trigger := tc.trigger
			run := func(t *testing.T) {
				const prefix = "data: [DONE]\n\n"
				cleanup := path == "stream_cleanup" || path == "large_reader_close"
				conn, peer := net.Pipe()
				socket := &readStartedConn{Conn: conn}
				defer peer.Close()
				defer socket.Close()
				go func() {
					if !readRequest(bufio.NewReader(peer)) {
						return
					}
					status := http.StatusOK
					switch path {
					case "unary_rejected_201":
						status = http.StatusCreated
					case "error_body_default", "error_materialization", "unary_error_materialization":
						status = http.StatusBadRequest
					}
					var headers, data string
					if path == "gzip_initialization" {
						headers = "Content-Encoding: gzip\r\n"
					}
					if cleanup {
						data = prefix
					}
					_, _ = fmt.Fprintf(peer, "HTTP/1.1 %d %s\r\nContent-Length: 1024\r\n%s\r\n%s", status, http.StatusText(status), headers, data)
				}()
				parent, cancel := context.WithCancel(context.Background())
				if trigger == "deadline" {
					parent = signalledDeadline{parent}
				}
				defer cancel()
				ctx := schemas.NewBifrostContext(parent, schemas.NoDeadline)
				idleTimeout := 100 * time.Millisecond
				if trigger != "idle" {
					idleTimeout = 5 * time.Second
				}
				ctx.SetValue(schemas.BifrostContextKeyStreamIdleTimeout, idleTimeout)
				var abort *AttemptAbort
				if trigger == "first_token" {
					abort = NewAttemptAbort(time.Hour)
					defer abort.Disarm()
					ctx.SetValue(schemas.BifrostContextKeyStreamAttemptAbort, abort)
				}
				if path == "error_materialization" {
					ctx.SetValue(schemas.BifrostContextKeyLargeResponseThreshold, int64(1))
				}
				client := BuildStreamingClient(&fasthttp.Client{
					Dial:         func(string) (net.Conn, error) { return socket, nil },
					ReadTimeout:  100 * time.Millisecond,
					WriteTimeout: 100 * time.Millisecond,
				})
				defer waitForFastHTTPClientCleaner()
				defer client.CloseIdleConnections()
				req, resp := fasthttp.AcquireRequest(), fasthttp.AcquireResponse()
				defer fasthttp.ReleaseRequest(req)
				req.SetRequestURI("http://scripted/lifecycle")
				req.Header.SetConnectionClose()
				resp.StreamBody = true
				if path == "unary_error_materialization" || path == "unary_rejected_201" {
					_, err, wait := MakeRequestWithContext(ctx, client, req, resp)
					wait()
					if err != nil {
						fasthttp.ReleaseResponse(resp)
						t.Fatalf("unary header setup: %v", err)
					}
				} else if err := DoStreamingRequest(ctx, client, req, resp); err != nil {
					fasthttp.ReleaseResponse(resp)
					t.Fatalf("header setup: %v", err)
				}
				var releaseCalls atomic.Int32
				var discarded atomic.Bool
				if cleanup {
					body := resp.BodyStream().(*streamBody)
					release := body.release
					body.release = func(discard bool) {
						releaseCalls.Add(1)
						discarded.Store(discard)
						release(discard)
					}
				}
				var large *LargeResponseReader
				switch path {
				case "stream_cleanup":
					reader, stopIdle := NewIdleTimeoutReader(resp.BodyStream(), resp.BodyStream(), GetStreamIdleTimeout(ctx), ctx)
					stopCancel := SetupStreamCancellation(ctx, resp.BodyStream(), nil)
					buf := make([]byte, len(prefix))
					if _, err := io.ReadFull(reader, buf); err != nil {
						t.Fatalf("prefix: %v", err)
					}
					stopCancel()
					stopIdle()
				case "large_reader_close":
					large = WrapStreamingResponseBody(ctx, resp)
					buf := make([]byte, len(prefix))
					if _, err := io.ReadFull(large, buf); err != nil {
						t.Fatalf("prefix: %v", err)
					}
				}
				done := make(chan struct{})
				started := make(chan struct{})
				// Only the next read counts. Header and prefix reads are complete,
				// and virtual time cannot advance while this goroutine is running.
				socket.started = started
				var readErr error
				go func() {
					defer close(done)
					switch path {
					case "raw_body":
						var buf [1]byte
						_, readErr = resp.BodyStream().Read(buf[:])
					case "error_body_default":
						var parsed schemas.BifrostError
						if result := HandleProviderAPIError(resp, &parsed); result.Error != nil {
							readErr = result.Error.Error
						}
					case "error_materialization", "unary_error_materialization", "unary_rejected_201":
						if err := MaterializeStreamErrorBody(ctx, resp); err != nil {
							readErr = err.Error.Error
						}
					case "gzip_initialization":
						r, cleanup := DecompressStreamBody(resp)
						var buf [1]byte
						_, readErr = r.Read(buf[:])
						cleanup()
					case "stream_cleanup":
						ReleaseStreamingResponse(ctx, resp)
					case "large_reader_close":
						_ = large.Close()
					}
				}()
				defer func() {
					_ = peer.Close()
					select {
					case <-done:
						if !cleanup {
							_ = resp.CloseBodyStream()
							fasthttp.ReleaseResponse(resp)
						}
					case <-time.After(time.Second):
						t.Error("peer release did not unblock operation")
					}
				}()
				// Wait for the stalled read while the virtual clock is held still.
				synctest.Wait()
				select {
				case <-started:
				default:
					t.Fatal("body operation never entered the socket read")
				}
				select {
				case <-done:
					t.Fatal("body operation returned before cancellation or idle expiry")
				default:
				}
				stalledAt := time.Now()
				switch trigger {
				case "cancel", "deadline":
					cancel()
				case "first_token":
					abort.Expire()
				}
				// Allow 350ms after cancellation/deadline/abort, or without
				// cancellation for idle. The peer remains blocked throughout.
				select {
				case <-done:
					if trigger == "idle" {
						if elapsed := time.Since(stalledAt); elapsed != idleTimeout {
							t.Errorf("idle read lasted %v, want %v", elapsed, idleTimeout)
						}
					}
					if cleanup {
						if calls := releaseCalls.Load(); calls != 1 || !discarded.Load() {
							t.Errorf("unfinished socket release count=%d, discard=%t", calls, discarded.Load())
						}
					} else if !errors.Is(readErr, tc.cause) {
						t.Errorf("body read error = %v, want %v", readErr, tc.cause)
					}
				case <-time.After(350 * time.Millisecond):
					t.Errorf("body operation still blocked: trigger=%s ctx.Err=%v ReadTimeout=100ms idle=%s observation=350ms", trigger, ctx.Err(), GetStreamIdleTimeout(ctx))
				}
			}
			t.Run(path+"/"+trigger, func(t *testing.T) { synctest.Test(t, run) })
		}
	}
}

// pendingDeadlineContext holds cancellation delivery pending after its deadline.
// This fixes the interleaving where the socket deadline fires before the context
// timer goroutine updates Err and closes Done, without relying on scheduler timing.
type pendingDeadlineContext struct {
	context.Context
	deadline time.Time
}

func (c pendingDeadlineContext) Deadline() (time.Time, bool) { return c.deadline, true }

// The underlying connection does no allocation, so every allocation here is
// attributable to the deadline and error handling on a successful socket read.
type successfulReadConn struct{ net.Conn }

func (successfulReadConn) Read(p []byte) (int, error)      { return len(p), nil }
func (successfulReadConn) SetReadDeadline(time.Time) error { return nil }

// A timed-out read can resume after another deadline also expires.
type delayedTimeoutConn struct{ successfulReadConn }

func (delayedTimeoutConn) Read([]byte) (int, error) {
	time.Sleep(2 * time.Second)
	return 0, os.ErrDeadlineExceeded
}

func TestStreamBodyClassifiesArmedIdleDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		socket := &streamConn{Conn: delayedTimeoutConn{}, ctx: ctx, idleTimeout: time.Millisecond, readingBody: true}
		body := &streamBody{reader: socket, conn: socket}
		var buf [1]byte
		if _, err := body.Read(buf[:]); !errors.Is(err, ErrStreamIdleTimeout) {
			t.Fatalf("body read error = %v, want the earlier idle timeout", err)
		}
	})
}

func TestStreamConnCoalescesReadDeadlines(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const idle = 100 * time.Millisecond
		wire := &recordingReadDeadlineConn{Conn: successfulReadConn{}}
		conn := &streamConn{Conn: wire, ctx: context.Background(), readingBody: true, idleTimeout: idle}
		var buf [1]byte
		for i := 0; i < 100; i++ {
			if _, err := conn.Read(buf[:]); err != nil {
				t.Fatal(err)
			}
			remaining := time.Until(wire.deadline)
			if remaining < idle-idle/4 || remaining > idle {
				t.Fatalf("read %d: remaining idle budget = %v", i, remaining)
			}
			time.Sleep(time.Millisecond)
		}
		if wire.writes != 4 {
			t.Fatalf("100 reads over one idle window installed %d deadlines, want 4", wire.writes)
		}
	})
}

func TestStreamConnSharedDeadlinePreservesReadBudget(t *testing.T) {
	const idle = 100 * time.Millisecond
	for _, outcome := range []string{"idle", "request_deadline", "data"} {
		t.Run(outcome, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				wire, peer := net.Pipe()
				defer wire.Close()
				defer peer.Close()
				ctx := context.Background()
				if outcome == "request_deadline" {
					ctx = pendingDeadlineContext{Context: ctx, deadline: time.Now().Add(110 * time.Millisecond)}
				}
				conn := &streamConn{Conn: wire, ctx: ctx, readingBody: true, idleTimeout: idle}
				go func() {
					_, _ = peer.Write([]byte("a"))
					if outcome == "data" {
						time.Sleep(110 * time.Millisecond)
						_, _ = peer.Write([]byte("b"))
					}
				}()
				var buf [1]byte
				if _, err := conn.Read(buf[:]); err != nil {
					t.Fatal(err)
				}
				// The second read starts inside the coalescing window. The first
				// socket deadline expires 80 ms into its 100 ms idle budget.
				time.Sleep(20 * time.Millisecond)
				start := time.Now()
				n, err := conn.Read(buf[:])
				wantErr, wantElapsed := ErrStreamIdleTimeout, idle
				switch outcome {
				case "data":
					wantErr, wantElapsed = nil, 90*time.Millisecond
					if n != 1 || buf[0] != 'b' {
						t.Errorf("second read = %d, %q", n, buf[:])
					}
				case "request_deadline":
					wantErr, wantElapsed = context.DeadlineExceeded, 90*time.Millisecond
				}
				if elapsed := time.Since(start); !errors.Is(err, wantErr) || elapsed != wantElapsed {
					t.Errorf("second read took %v with %v, want %v with %v", elapsed, err, wantElapsed, wantErr)
				}
			})
		})
	}
}

func TestStreamConnSuccessfulReadAllocs(t *testing.T) {
	conn := &streamConn{Conn: successfulReadConn{}, ctx: context.Background(), readingBody: true, idleTimeout: time.Second}
	buf := make([]byte, 4096)
	allocs := testing.AllocsPerRun(1000, func() {
		if n, err := conn.Read(buf); n != len(buf) || err != nil {
			t.Fatalf("read = %d, %v", n, err)
		}
	})
	if allocs != 0 {
		t.Fatalf("successful socket read allocated %g times, want 0", allocs)
	}
}

func BenchmarkStreamBodySocketReads(b *testing.B) {
	for _, mib := range []int{1, 50} {
		b.Run(fmt.Sprintf("%dMiB", mib), func(b *testing.B) {
			payload := make([]byte, mib<<20)
			ln := fasthttputil.NewInmemoryListener()
			server := &fasthttp.Server{Handler: func(ctx *fasthttp.RequestCtx) {
				ctx.Response.SetBodyRaw(payload)
			}}
			go server.Serve(ln) //nolint:errcheck
			b.Cleanup(func() { ln.Close() })
			client := benchClient(ln, NewContextTransport(), true)
			b.Cleanup(client.CloseIdleConnections)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			req, resp := fasthttp.AcquireRequest(), fasthttp.AcquireResponse()
			defer fasthttp.ReleaseRequest(req)
			defer fasthttp.ReleaseResponse(resp)
			req.SetRequestURI("http://bench/")
			buf := make([]byte, 4096)
			b.SetBytes(int64(len(payload)))
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if err := DoStreamingRequest(ctx, client, req, resp); err != nil {
					b.Fatal(err)
				}
				body := resp.BodyStream()
				total := 0
				for {
					n, err := body.Read(buf)
					total += n
					if err == io.EOF {
						break
					}
					if err != nil {
						b.Fatal(err)
					}
				}
				if total != len(payload) {
					b.Fatalf("read %d of %d bytes", total, len(payload))
				}
				if err := resp.CloseBodyStream(); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func TestContextTransport_StreamBodyDeadlineBeforeContextCancellation(t *testing.T) {
	for _, path := range []string{"raw_body", "error_materialization", "gzip_error_materialization"} {
		t.Run(path, func(t *testing.T) {
			baseCtx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			defer baseCtx.Cancel()
			ctx := pendingDeadlineContext{Context: baseCtx, deadline: time.Now().Add(-time.Millisecond)}
			conn, peer := net.Pipe()
			defer peer.Close()
			defer conn.Close()
			watcher := startCancelWatcher(ctx, nil, conn)
			defer watcher.stop()
			socket := &streamConn{Conn: conn, ctx: ctx, idleTimeout: time.Second, readingBody: true}
			body := &streamBody{
				reader: socket, conn: socket, watcher: watcher,
				release: func(bool) { _ = conn.Close() },
			}
			resp := fasthttp.AcquireResponse()
			defer fasthttp.ReleaseResponse(resp)
			resp.SetStatusCode(http.StatusBadRequest)
			resp.SetBodyStream(body, 1024)
			if path == "gzip_error_materialization" {
				resp.Header.Set("Content-Encoding", "gzip")
			}
			if path == "raw_body" {
				var buf [1]byte
				_, err := resp.BodyStream().Read(buf[:])
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Errorf("body read error = %v, want context.DeadlineExceeded", err)
				}
			} else {
				err := MaterializeStreamErrorBody(baseCtx, resp)
				if err == nil || err.Error == nil {
					t.Fatalf("materialization error = %+v, want a deadline error", err)
				}
				if !errors.Is(err.Error.Error, context.DeadlineExceeded) {
					t.Errorf("materialization cause = %v, want context.DeadlineExceeded", err.Error.Error)
				}
				if status := err.EffectiveHTTPStatus(); status != http.StatusGatewayTimeout {
					t.Errorf("materialization status = %d, want 504: %s", status, err.Error.Message)
				}
			}
			if ctx.Err() != nil {
				t.Fatalf("cancellation was delivered before classification: %v", ctx.Err())
			}
		})
	}
}

type failedMaterializationReader struct {
	reads   int
	readErr error
}

func TestMaterializeStreamErrorBody_TruncatedChunkedRejection(t *testing.T) {
	for _, tc := range []struct {
		name, ending string
		stall        bool
		wantErr      error
	}{
		{"missing_final_chunk", "", false, io.ErrUnexpectedEOF},
		{"missing_trailer", "0\r\n", false, io.ErrUnexpectedEOF},
		{"stalled_trailer", "0\r\n", true, ErrStreamIdleTimeout},
		{"stalled_terminator", "0\r\n\r", true, ErrStreamIdleTimeout},
		{"stalled_field", "0\r\nX-Done: yes\r\n", true, ErrStreamIdleTimeout},
		{"complete_trailer", "0\r\nX-Done: yes\r\n\r\n", false, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			release := make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			defer unblock()
			srv := newScriptedServer(t, func(conn net.Conn, br *bufio.Reader) {
				if readRequest(br) {
					writeAll(t, conn, "HTTP/1.1 429 Too Many Requests\r\nTransfer-Encoding: chunked\r\nRetry-After: 7\r\nX-Request-ID: req_429\r\n\r\n4\r\nfail\r\n"+tc.ending)
					if tc.stall {
						<-release
					}
				}
			})
			client := BuildStreamingClient(srv.client(time.Second))
			defer client.CloseIdleConnections()
			ctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
			defer cancel()
			ctx.SetValue(schemas.BifrostContextKeyStreamIdleTimeout, 50*time.Millisecond)
			req, resp := fasthttp.AcquireRequest(), fasthttp.AcquireResponse()
			defer fasthttp.ReleaseRequest(req)
			defer fasthttp.ReleaseResponse(resp)
			req.SetRequestURI("http://scripted/rejection")
			if err := DoStreamingRequest(ctx, client, req, resp); err != nil {
				t.Fatal(err)
			}
			body := resp.BodyStream().(*streamBody)
			releaseConn := body.release
			var released, discarded bool
			body.release = func(discard bool) {
				released, discarded = true, discard
				releaseConn(discard)
			}
			watchdog := time.AfterFunc(time.Second, unblock)
			defer watchdog.Stop()
			err := MaterializeStreamErrorBody(ctx, resp)
			if !released || discarded != (tc.wantErr != nil) || resp.BodyStream() != nil {
				t.Fatalf("released=%t discarded=%t still streaming=%t, err=%v", released, discarded, resp.BodyStream() != nil, err)
			}
			if tc.wantErr == nil {
				if err != nil || string(resp.Body()) != "fail" || string(resp.Header.Peek("X-Done")) != "yes" {
					t.Fatalf("complete trailer was not consumed: %v", err)
				}
				return
			}
			if err == nil || err.Error == nil || !errors.Is(err.Error.Error, tc.wantErr) {
				t.Fatalf("expected %v, got %+v", tc.wantErr, err)
			}
			wantStatus, wantRetry := 429, int64(7000)
			if tc.stall {
				wantStatus, wantRetry = 504, 0
			}
			if err.EffectiveHTTPStatus() != wantStatus || err.ExtraFields.RetryAfter != wantRetry {
				t.Fatalf("wrong rejection status or retry hint: %+v", err)
			}
			if got := err.ExtraFields.ProviderRequestIDs["x-request-id"]; got != "req_429" {
				t.Errorf("upstream request ID = %q, want req_429", got)
			}
		})
	}
}

func TestRequestContextBindingSupportsNonComparableContext(t *testing.T) {
	type sliceContext struct {
		context.Context
		values []int
	}
	ctx := sliceContext{context.Background(), []int{1}}
	var req fasthttp.Request
	old := bindRequestContext(&req, ctx)
	current := bindRequestContext(&req, ctx)
	old()
	if _, ok := lookupRequestContext(&req).(sliceContext); !ok {
		t.Fatal("stale cleanup removed the replacement binding")
	}
	current()
	current()
	if _, ok := requestContexts.Load(&req); ok {
		t.Fatal("binding retained the completed request")
	}
}

func (r *failedMaterializationReader) Read(p []byte) (int, error) {
	r.reads++
	if r.reads == 1 {
		readErr := r.readErr
		if readErr == nil {
			readErr = io.ErrUnexpectedEOF
		}
		return copy(p, "partial"), readErr
	}
	return copy(p, `{"error":{"message":"second read"}}`), io.EOF
}
func TestMaterializeStreamErrorBody_DoesNotRereadFailedBody(t *testing.T) {
	for _, threshold := range []int64{0, 1} {
		for _, encoding := range []string{"identity", "gzip"} {
			t.Run(fmt.Sprintf("threshold_%d/%s", threshold, encoding), func(t *testing.T) {
				ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
				defer ctx.Cancel()
				ctx.SetValue(schemas.BifrostContextKeyLargeResponseThreshold, threshold)
				body := &failedMaterializationReader{}
				resp := fasthttp.AcquireResponse()
				defer fasthttp.ReleaseResponse(resp)
				resp.SetStatusCode(http.StatusBadRequest)
				resp.Header.Set("Content-Encoding", encoding)
				resp.SetBodyStream(body, -1)
				readErr := MaterializeStreamErrorBody(ctx, resp)
				if readErr == nil || readErr.Error == nil || !errors.Is(readErr.Error.Error, io.ErrUnexpectedEOF) {
					t.Fatalf("materialization lost the body read error: %+v", readErr)
				}
				before := body.reads
				if before != 1 {
					t.Fatalf("failed materialization read the body %d times, want 1", before)
				}
				var parsed schemas.BifrostError
				result := HandleProviderAPIError(resp, &parsed)
				if body.reads != before {
					t.Errorf("error parser read body again after materialization failed: reads before=%d after=%d returned=%q", before, body.reads, result.Error.Message)
				}
			})
		}
	}
}

func TestHandleProviderAPIError_EmptyGzipRejection(t *testing.T) {
	var resp fasthttp.Response
	resp.SetStatusCode(http.StatusUnauthorized)
	resp.Header.Set("Content-Encoding", "gzip")
	resp.SetBodyStream(bytes.NewReader(nil), 0)
	got := HandleProviderAPIError(&resp, nil)
	if got.EffectiveHTTPStatus() != http.StatusUnauthorized || got.Error == nil || !strings.Contains(got.Error.Message, "unauthorized (401)") || resp.IsBodyStream() {
		t.Fatalf("expected the empty 401 diagnostic, got %+v", got)
	}
}

func TestHandleProviderAPIError_StreamedBodyLimit(t *testing.T) {
	const limit = 512 << 10
	for _, encoding := range []string{"identity", "gzip", "x-gzip", "gzip, br", "br, gzip"} {
		for _, size := range []int{limit - 1024, limit - 1, limit, limit + 1} {
			t.Run(fmt.Sprintf("%s/%d", encoding, size), func(t *testing.T) {
				const prefix, suffix = `{"message":"`, `"}`
				message := strings.Repeat("x", size-len(prefix)-len(suffix))
				wire := []byte(prefix + message + suffix)
				var intermediateSize int
				switch encoding {
				case "gzip", "gzip, br":
					// Stored blocks can make the gzip representation larger than its JSON.
					var encoded bytes.Buffer
					gz, err := gzip.NewWriterLevel(&encoded, gzip.NoCompression)
					if err != nil {
						t.Fatal(err)
					}
					if _, err := gz.Write(wire); err != nil {
						t.Fatal(err)
					}
					if err := gz.Close(); err != nil {
						t.Fatal(err)
					}
					wire = encoded.Bytes()
					if encoding == "gzip, br" {
						intermediateSize = len(wire)
						wire = compressBrotli(wire)
						if size == limit && (intermediateSize <= limit || len(wire) > limit) {
							t.Fatalf("expected only the intermediate gzip to exceed %d bytes: wire=%d intermediate=%d JSON=%d", limit, len(wire), intermediateSize, size)
						}
					}
				case "x-gzip":
					wire = compressGzip(wire)
				case "br, gzip":
					wire = compressGzip(compressBrotli(wire))
				}
				var resp fasthttp.Response
				resp.SetStatusCode(http.StatusTooManyRequests)
				resp.Header.Set("Retry-After", "7")
				resp.Header.Set("Content-Encoding", encoding)
				resp.SetBodyStream(bytes.NewReader(wire), len(wire))
				var parsed struct{ Message string }
				got := HandleProviderAPIError(&resp, &parsed)
				if got.EffectiveHTTPStatus() != http.StatusTooManyRequests || got.IsBifrostError || got.ExtraFields.RetryAfter != 7000 || resp.IsBodyStream() {
					t.Fatalf("status = %d, retry = %d, body attached = %t", got.EffectiveHTTPStatus(), got.ExtraFields.RetryAfter, resp.IsBodyStream())
				}
				if size <= limit && len(wire) <= limit && intermediateSize <= limit {
					if parsed.Message != message {
						t.Fatalf("parsed message length = %d, want %d", len(parsed.Message), len(message))
					}
				} else if got.Error == nil || !errors.Is(got.Error.Error, errStreamErrorBodyTooLarge) || got.Error.Message != errStreamErrorBodyTooLarge.Error() || parsed.Message != "" || len(resp.Body()) != 0 {
					t.Fatal("oversized rejection must return the body limit error without installing a partial body")
				}
			})
		}
	}
}

// A failed error-body read must remain an upstream rejection, including the
// retry hint; this affects authentication, rate-limit handling and fallbacks.
func TestMaterializeStreamErrorBody_PreservesRejection(t *testing.T) {
	var compressed bytes.Buffer
	gz := gzip.NewWriter(&compressed)
	_, _ = gz.Write([]byte(`{"error":{"message":"rejected"}}`))
	_ = gz.Close()
	truncatedGzip := append([]byte(nil), compressed.Bytes()[:compressed.Len()-4]...)
	for _, status := range []int{401, 403, 429, 503} {
		for _, path := range []string{"body_eof", "body_reset", "gzip_header_eof", "gzip_header_invalid", "gzip_body_eof"} {
			for _, hint := range []string{"none", "seconds", "milliseconds"} {
				t.Run(fmt.Sprintf("%d/%s/%s", status, path, hint), func(t *testing.T) {
					resp := fasthttp.AcquireResponse()
					defer fasthttp.ReleaseResponse(resp)
					resp.SetStatusCode(status)
					wantRetry := int64(0)
					switch hint {
					case "seconds":
						resp.Header.Set("Retry-After", "7")
						wantRetry = 7000
					case "milliseconds":
						resp.Header.Set("Retry-After", "7")
						resp.Header.Set("retry-after-ms", "2500")
						wantRetry = 2500
					}
					var reader io.Reader = &failedMaterializationReader{}
					wantCause := io.ErrUnexpectedEOF
					switch path {
					case "body_reset":
						wantCause = net.ErrClosed
						reader = &failedMaterializationReader{readErr: wantCause}
					case "gzip_header_invalid":
						wantCause = gzip.ErrHeader
						reader = bytes.NewReader([]byte("invalid gzip header"))
					case "gzip_body_eof":
						reader = bytes.NewReader(truncatedGzip)
					}
					if strings.HasPrefix(path, "gzip_") {
						resp.Header.Set("Content-Encoding", "gzip")
					}
					resp.SetBodyStream(reader, -1)
					got := MaterializeStreamErrorBody(nil, resp)
					if got == nil || got.Error == nil {
						t.Fatalf("missing read error: %+v", got)
					}
					if got.StatusCode == nil || *got.StatusCode != status || got.IsBifrostError {
						t.Errorf("lost upstream rejection %d: %+v", status, got)
					}
					if !errors.Is(got.Error.Error, wantCause) {
						t.Errorf("cause = %v, want %v", got.Error.Error, wantCause)
					}
					if got.ExtraFields.RetryAfter != wantRetry {
						t.Errorf("retry hint = %d, want %d", got.ExtraFields.RetryAfter, wantRetry)
					}
					if resp.BodyStream() != nil {
						t.Error("failed stream remains attached")
					}
				})
			}
		}
	}
}

// Cancellation and timeout causes must not inherit the rejected HTTP status
// or its retry hint, even when a reader wraps the original error.
func TestMaterializeStreamErrorBody_PreservesInterruption(t *testing.T) {
	for _, tc := range []struct {
		name      string
		cause     error
		status    int
		isBifrost bool
	}{
		{"cancel", context.Canceled, 499, false},
		{"deadline", context.DeadlineExceeded, 504, true},
		{"idle", ErrStreamIdleTimeout, 504, true},
		{"first_token", ErrStreamFirstTokenTimeout, 0, true},
	} {
		for _, encoding := range []string{"identity", "gzip"} {
			t.Run(tc.name+"/"+encoding, func(t *testing.T) {
				resp := fasthttp.AcquireResponse()
				defer fasthttp.ReleaseResponse(resp)
				resp.SetStatusCode(429)
				resp.Header.Set("Retry-After", "7")
				resp.Header.Set("Content-Encoding", encoding)
				resp.SetBodyStream(&failedMaterializationReader{readErr: fmt.Errorf("read: %w", tc.cause)}, -1)
				got := MaterializeStreamErrorBody(nil, resp)
				if got == nil || got.Error == nil || !errors.Is(got.Error.Error, tc.cause) {
					t.Fatalf("interruption cause lost: %+v", got)
				}
				if tc.status == 0 {
					if got.StatusCode != nil {
						t.Errorf("first-token interruption inherited an HTTP status: %+v", got)
					}
				} else if got.EffectiveHTTPStatus() != tc.status {
					t.Errorf("status = %d, want %d", got.EffectiveHTTPStatus(), tc.status)
				}
				if got.IsBifrostError != tc.isBifrost || got.ExtraFields.RetryAfter != 0 {
					t.Errorf("interruption reclassified as an upstream rejection: %+v", got)
				}
			})
		}
	}
}

// Measure the success paths separately from the HTTP rejection failure paths.
func BenchmarkMaterializeStreamErrorBody(b *testing.B) {
	for _, path := range []string{"buffered", "streamed", "body_error", "gzip_header_error"} {
		b.Run(path, func(b *testing.B) {
			resp := fasthttp.AcquireResponse()
			defer fasthttp.ReleaseResponse(resp)
			resp.SetStatusCode(429)
			resp.Header.Set("Retry-After", "7")
			payload := []byte(`{"error":{"message":"rejected"}}`)
			var reader bytes.Reader
			var failed failedMaterializationReader
			if path == "gzip_header_error" {
				resp.Header.Set("Content-Encoding", "gzip")
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				switch path {
				case "buffered":
					resp.SetBody(payload)
				case "streamed", "gzip_header_error":
					reader.Reset(payload)
					resp.SetBodyStream(&reader, -1)
				case "body_error":
					failed.reads = 0
					resp.SetBodyStream(&failed, -1)
				}
				got := MaterializeStreamErrorBody(nil, resp)
				wantError := path == "body_error" || path == "gzip_header_error"
				if (got != nil) != wantError {
					b.Fatalf("unexpected materialization result: %+v", got)
				}
			}
		})
	}
}

// Closing a fully consumed body must join its watcher before the connection is
// reused, so a late cancellation cannot close another request's active socket.
func TestContextTransport_StreamBodyLateCancelDoesNotPoisonPool(t *testing.T) {
	conn, peer := net.Pipe()
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	peerDone := make(chan struct{})
	go func() {
		defer close(peerDone)
		defer peer.Close()
		br := bufio.NewReader(peer)
		if !readRequest(br) {
			return
		}
		if _, err := io.WriteString(peer, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nok"); err != nil || !readRequest(br) {
			return
		}
		if _, err := io.WriteString(peer, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\n"); err != nil {
			return
		}
		<-release
		_, _ = io.WriteString(peer, "ok")
	}()
	defer func() {
		unblock()
		_ = conn.Close()
		select {
		case <-peerDone:
		case <-time.After(time.Second):
			t.Error("upstream peer did not exit after socket close")
		}
	}()
	var dialed atomic.Bool
	client := BuildStreamingClient(&fasthttp.Client{
		ReadTimeout:  time.Second,
		WriteTimeout: time.Second,
		Dial: func(string) (net.Conn, error) {
			if !dialed.CompareAndSwap(false, true) {
				return nil, errors.New("second request did not reuse the first socket")
			}
			return conn, nil
		},
	})
	defer client.CloseIdleConnections()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, resp := fasthttp.AcquireRequest(), fasthttp.AcquireResponse()
	defer fasthttp.ReleaseRequest(req)
	req.SetRequestURI("http://scripted/first")
	if err := DoStreamingRequest(ctx, client, req, resp); err != nil {
		t.Fatal(err)
	}
	firstBody := resp.BodyStream().(*streamBody)
	watcherDone := firstBody.watcher.done
	releaseConn := firstBody.release
	firstBody.release = func(discard bool) {
		select {
		case <-watcherDone:
		default:
			t.Error("first connection released before its watcher exited")
		}
		releaseConn(discard)
	}
	if string(resp.Body()) != "ok" {
		t.Fatalf("first body = %q", resp.Body())
	}
	fasthttp.ReleaseResponse(resp)
	if firstBody.conn != nil || firstBody.watcher != nil || firstBody.reader != nil || firstBody.release != nil || firstBody.readErr != nil {
		t.Fatal("closed body retains resources from the completed request")
	}
	req2, resp2 := fasthttp.AcquireRequest(), fasthttp.AcquireResponse()
	defer fasthttp.ReleaseRequest(req2)
	req2.SetRequestURI("http://scripted/second")
	if err := DoStreamingRequest(context.Background(), client, req2, resp2); err != nil {
		fasthttp.ReleaseResponse(resp2)
		t.Fatal(err)
	}
	secondBody := resp2.BodyStream().(*streamBody)
	done := make(chan struct{})
	defer releaseResponseAfterBodyWorker(t, resp2, done, func() { _ = conn.Close() })
	var readErr error
	go func() {
		defer close(done)
		b, err := io.ReadAll(secondBody)
		if err == nil && string(b) != "ok" {
			err = fmt.Errorf("second body = %q", b)
		}
		readErr = err
	}()
	cancel()
	unblock()
	select {
	case <-done:
		if readErr != nil {
			t.Fatal(readErr)
		}
	case <-time.After(time.Second):
		t.Fatal("second body did not finish")
	}
}

type recordingReadDeadlineConn struct {
	net.Conn
	setAt    time.Time
	deadline time.Time
	writes   int
}

func (c *recordingReadDeadlineConn) SetReadDeadline(d time.Time) error {
	c.writes++
	c.setAt = time.Now()
	c.deadline = d
	return c.Conn.SetReadDeadline(d)
}

func TestStreamBodyDrainKeepsFixedDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const budget = 100 * time.Millisecond
		client, peer := net.Pipe()
		defer client.Close()
		defer peer.Close()
		ctx := context.Background()
		socket := &streamConn{Conn: client, ctx: ctx, idleTimeout: time.Second, readingBody: true}
		body := &streamBody{reader: socket, conn: socket}
		go func() {
			time.Sleep(budget / 2)
			_, _ = peer.Write([]byte("x"))
		}()

		start := time.Now()
		if err := body.drainForReuse(ctx, budget, maxStreamDrainBytes); err == nil {
			t.Fatal("expected an incomplete drain")
		}
		if elapsed := time.Since(start); elapsed != budget {
			t.Fatalf("drain took %v after partial progress, want %v", elapsed, budget)
		}
	})
}

// Network progress renews the idle budget even before gzip initialization returns.
func TestContextTransport_GzipHeaderProgressRenewsIdleTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const idle = 100 * time.Millisecond
		wire := compressGzip([]byte("hello"))
		clientConn, upstream := net.Pipe()
		socket := &recordingReadDeadlineConn{Conn: clientConn}
		defer socket.Close()
		go func() {
			defer upstream.Close()
			if !readRequest(bufio.NewReader(upstream)) {
				return
			}
			if _, err := fmt.Fprintf(upstream, "HTTP/1.1 200 OK\r\nContent-Encoding: gzip\r\nContent-Length: %d\r\nConnection: close\r\n\r\n", len(wire)); err != nil {
				return
			}
			for i := range wire {
				time.Sleep(idle / 5)
				if _, err := upstream.Write(wire[i : i+1]); err != nil {
					return
				}
			}
		}()

		client := &fasthttp.HostClient{
			Addr:               "scripted:80",
			Dial:               func(string) (net.Conn, error) { return socket, nil },
			ReadTimeout:        idle,
			StreamResponseBody: true,
			Transport:          &contextTransport{idleTimeout: idle},
		}
		var req fasthttp.Request
		var resp fasthttp.Response
		req.SetRequestURI("http://scripted/progress")
		req.Header.SetConnectionClose()
		defer resp.CloseBodyStream()
		if err := client.Do(&req, &resp); err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		reader, cleanup := DecompressStreamBody(&resp)
		defer cleanup()
		if time.Since(start) <= idle || !socket.deadline.After(time.Now()) {
			t.Fatalf("gzip header took %v, remaining idle budget %v", time.Since(start), time.Until(socket.deadline))
		}
		body, err := io.ReadAll(reader)
		if err != nil || string(body) != "hello" {
			t.Fatalf("body = %q, error = %v", body, err)
		}
	})
}

func TestContextTransport_StreamBodyReadErrorIsTerminal(t *testing.T) {
	bodyReader := &failedMaterializationReader{}
	body := &streamBody{reader: bodyReader, conn: &streamConn{ctx: context.Background()}}
	var buf [10]byte
	_, firstErr := body.Read(buf[:])
	_, secondErr := body.Read(buf[:])
	if firstErr != secondErr || firstErr == nil {
		t.Fatalf("terminal error changed: first=%v second=%v", firstErr, secondErr)
	}
	if bodyReader.reads != 1 {
		t.Fatalf("failed body read %d times, want 1", bodyReader.reads)
	}
}

// Done == nil does not mean a context carries no stream protection: callers can
// supply idle settings and an attempt abort through values on Background.
func TestContextTransport_StreamContextWithoutDone(t *testing.T) {
	for _, trigger := range []string{"idle", "first_token"} {
		t.Run(trigger, func(t *testing.T) {
			release := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Length", "1024")
				w.WriteHeader(http.StatusOK)
				w.(http.Flusher).Flush()
				<-release
			}))
			t.Cleanup(func() { close(release); server.Close() })
			idle := 50 * time.Millisecond
			if trigger == "first_token" {
				idle = 5 * time.Second
			}
			ctx := context.WithValue(context.Background(), schemas.BifrostContextKeyStreamIdleTimeout, idle)
			var abort *AttemptAbort
			wantErr := ErrStreamIdleTimeout
			if trigger == "first_token" {
				abort = NewAttemptAbort(time.Hour)
				defer abort.Disarm()
				ctx = context.WithValue(ctx, schemas.BifrostContextKeyStreamAttemptAbort, abort)
				wantErr = ErrStreamFirstTokenTimeout
			}
			client := BuildStreamingClient(&fasthttp.Client{ReadTimeout: time.Second})
			defer client.CloseIdleConnections()
			req, resp := fasthttp.AcquireRequest(), fasthttp.AcquireResponse()
			defer fasthttp.ReleaseRequest(req)
			req.SetRequestURI(server.URL)
			if err := DoStreamingRequest(ctx, client, req, resp); err != nil {
				fasthttp.ReleaseResponse(resp)
				t.Fatal(err)
			}
			done := make(chan struct{})
			defer releaseResponseAfterBodyWorker(t, resp, done, server.CloseClientConnections)
			var readErr error
			body := resp.BodyStream().(*streamBody)
			started := make(chan struct{})
			body.conn.Conn = &readStartedConn{Conn: body.conn.Conn, started: started}
			go func() {
				defer close(done)
				var b [1]byte
				_, readErr = body.Read(b[:])
			}()
			if abort != nil {
				select {
				case <-started:
				case <-done:
					t.Fatal("body read returned before the first-token abort")
				case <-time.After(time.Second):
					t.Fatal("body read never started")
				}
				abort.Expire()
			}
			select {
			case <-done:
				if !errors.Is(readErr, wantErr) {
					t.Fatalf("error = %v, want %v", readErr, wantErr)
				}
			case <-time.After(500 * time.Millisecond):
				t.Fatal("context values did not reach the streaming transport")
			}
		})
	}
}

// euroBodyServer serves a body of repeated 3-byte "€" runes, with a
// Content-Length when withLength is set and chunked otherwise. Neither the
// prefetch size nor the large-response threshold used below is a multiple of
// 3, so a cut by byte count lands inside a rune.
func euroBodyServer(t *testing.T, size int, withLength bool) *httptest.Server {
	t.Helper()
	body := bytes.Repeat([]byte("€"), size/3)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if withLength {
			w.Header().Set("Content-Length", fmt.Sprint(len(body)))
		}
		w.WriteHeader(http.StatusOK)
		w.Write(body) //nolint:errcheck
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestFinalizeResponseWithLargeDetection_PreviewEndsOnRuneBoundary pins that
// the large-response preview stored for logging never ends inside a multi-byte
// UTF-8 sequence. A preview cut mid-rune is invalid UTF-8, which Postgres
// rejects with SQLSTATE 22021 and which fails the log writer's batch INSERT.
func TestFinalizeResponseWithLargeDetection_PreviewEndsOnRuneBoundary(t *testing.T) {
	for _, c := range []struct {
		name       string
		withLength bool
	}{
		{"known_length_prefetch", true}, // 64KB prefetch: 65536 % 3 == 1
		{"chunked_threshold", false},    // threshold+1 = 1025 bytes: 1025 % 3 == 2
	} {
		t.Run(c.name, func(t *testing.T) {
			srv := euroBodyServer(t, 256*1024, c.withLength)
			ctx, resp, release := largeResponseRequest(t, srv, 2*time.Second)
			defer release()

			_, isLarge, bifrostErr := FinalizeResponseWithLargeDetection(ctx, resp, nil)
			if bifrostErr != nil {
				t.Fatalf("FinalizeResponseWithLargeDetection: %s", bifrostErr.Error.Message)
			}
			if !isLarge {
				t.Fatal("expected the large-response path")
			}
			if reader, ok := ctx.Value(schemas.BifrostContextKeyLargeResponseReader).(io.Closer); ok {
				defer reader.Close()
			}
			preview, _ := ctx.Value(schemas.BifrostContextKeyLargePayloadResponsePreview).(string)
			if preview == "" {
				t.Fatal("expected a response preview")
			}
			if !utf8.ValidString(preview) {
				t.Fatalf("preview of %d bytes ends inside a rune: trailing bytes % x", len(preview), preview[max(0, len(preview)-3):])
			}
		})
	}
}

// TestTrimIncompleteRune pins the helper that backs the preview cut.
func TestTrimIncompleteRune(t *testing.T) {
	for _, c := range []struct {
		name string
		in   []byte
		want string
	}{
		{"empty", nil, ""},
		{"ascii", []byte("abc"), "abc"},
		{"complete_multibyte", []byte("a€"), "a€"},
		{"cut_after_1_of_3", []byte("a€")[:2], "a"},
		{"cut_after_2_of_3", []byte("a€")[:3], "a"},
		{"cut_after_3_of_4", []byte("a😀")[:4], "a"},
		{"binary_byte_kept", []byte("a\xff"), "a\xff"},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := string(trimIncompleteRune(c.in)); got != c.want {
				t.Fatalf("trimIncompleteRune(% x) = % x, want % x", c.in, got, c.want)
			}
		})
	}
}
