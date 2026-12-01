package utils

import (
	"bufio"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/network/proxytest"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/valyala/fasthttp"
)

// The configured proxy serves a public target locally, preserving the production
// SSRF checks. Raw responses exercise length, chunked and close-delimited framing.
func fetchSizeTestProxy(t testing.TB) *schemas.ProxyConfig {
	t.Helper()
	chunk := strings.Repeat("x", 32<<10)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			http.Error(w, "expected CONNECT", 400)
			return
		}
		conn, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		if _, err := conn.Write([]byte("HTTP/1.1 200 Connection established\r\n\r\n")); err != nil {
			return
		}
		req, err := http.ReadRequest(bufio.NewReader(rw))
		if err != nil {
			return
		}
		parts := strings.Split(strings.Trim(req.URL.Path, "/"), "/")
		if len(parts) != 2 {
			return
		}
		size, err := strconv.Atoi(parts[1])
		if err != nil {
			return
		}
		if parts[0] == "redirect" {
			fmt.Fprintf(conn, "HTTP/1.1 307 Temporary Redirect\r\nLocation: /length/%d\r\nContent-Length: 0\r\nConnection: close\r\n\r\n", size)
			return
		}
		fmt.Fprint(conn, "HTTP/1.1 200 OK\r\nContent-Type: application/pdf\r\nConnection: close\r\n")
		switch parts[0] {
		case "length":
			fmt.Fprintf(conn, "Content-Length: %d\r\n\r\n", size)
		case "chunked":
			fmt.Fprintf(conn, "Transfer-Encoding: chunked\r\n\r\n%x\r\n", size)
		case "close":
			fmt.Fprint(conn, "\r\n")
		}
		for size > 0 {
			n, err := io.WriteString(conn, chunk[:min(size, len(chunk))])
			if err != nil {
				return
			}
			size -= n
		}
		if parts[0] == "chunked" {
			fmt.Fprint(conn, "\r\n0\r\n\r\n")
		}
	}))
	t.Cleanup(server.Close)
	return &schemas.ProxyConfig{Type: schemas.HTTPProxy, URL: schemas.NewSecretVar(server.URL)}
}

// TestFetchAndEncodeURL_ConfigurableLimit checks size boundaries across HTTP framing modes and downloads above the default cap.
func TestFetchAndEncodeURL_ConfigurableLimit(t *testing.T) {
	proxy := fetchSizeTestProxy(t)
	for _, mode := range []string{"length", "chunked", "close"} {
		for _, size := range []int{15, 16, 17, 18} {
			t.Run(fmt.Sprintf("%s/%d", mode, size), func(t *testing.T) {
				ctx := context.WithValue(t.Context(), schemas.BifrostContextKeyProviderProxyConfig, proxy)
				ctx = context.WithValue(ctx, schemas.BifrostContextKeyMaxRemoteFileSizeBytes, int64(16))
				mediaType, encoded, err := FetchAndEncodeURL(ctx, fmt.Sprintf("http://203.0.113.10/%s/%d?sig=secret", mode, size))
				if size > 16 {
					if err == nil || !strings.Contains(err.Error(), "exceeds 16-byte limit") {
						t.Fatalf("expected size rejection, got %v", err)
					}
					if strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "sig=") {
						t.Fatal("error leaked the signed URL")
					}
					if encoded != "" {
						t.Fatal("oversized resource returned data")
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				if mediaType != "application/pdf" || encoded != base64.StdEncoding.EncodeToString([]byte(strings.Repeat("x", size))) {
					t.Fatal("download content changed")
				}
			})
		}
	}

	// A real body above the historical cap verifies both the HTTP client's bound
	// and the final reader check, not just which limit appears in an error.
	for _, limit := range []int64{0, 64 << 20} {
		ctx := context.WithValue(t.Context(), schemas.BifrostContextKeyProviderProxyConfig, proxy)
		ctx = context.WithValue(ctx, schemas.BifrostContextKeyMaxRemoteFileSizeBytes, limit)
		size := int(schemas.DefaultMaxRemoteFileSizeBytes + 1)
		_, encoded, err := FetchAndEncodeURL(ctx, fmt.Sprintf("http://203.0.113.10/length/%d", size))
		if limit == 0 {
			if err == nil || !strings.Contains(err.Error(), "exceeds 26214400-byte limit") {
				t.Fatalf("default cap: %v", err)
			}
		} else {
			if err != nil {
				t.Fatal(err)
			}
			n, err := io.Copy(io.Discard, base64.NewDecoder(base64.StdEncoding, strings.NewReader(encoded)))
			if err != nil || n != int64(size) {
				t.Fatalf("decoded %d of %d bytes: %v", n, size, err)
			}
		}
	}
}

// TestFetchAndEncodeURL_FinalResponseLimit charges the attachment size only on
// successful responses. Larger redirect and error pages must preserve their HTTP meaning.
func TestFetchAndEncodeURL_FinalResponseLimit(t *testing.T) {
	const limit = 1024
	const target = "http://203.0.113.10"
	small := strings.Repeat("x", limit/2)
	large := strings.Repeat("x", limit+1)
	var largeHits atomic.Int32
	proxy := proxytest.ForwardProxy(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/redirect/small", "/redirect/large":
			w.Header().Set("Location", strings.TrimPrefix(r.URL.Path, "/redirect"))
			w.WriteHeader(http.StatusTemporaryRedirect)
			_, _ = io.WriteString(w, strings.Repeat("r", 2*limit))
		case "/small":
			w.Header().Set("Content-Type", "application/pdf")
			_, _ = io.WriteString(w, small)
		case "/large":
			largeHits.Add(1)
			_, _ = io.WriteString(w, large)
		default:
			http.Error(w, strings.Repeat("e", 2*limit), http.StatusNotFound)
		}
	})
	ctx := context.WithValue(t.Context(), schemas.BifrostContextKeyProviderProxyConfig, &schemas.ProxyConfig{Type: schemas.HTTPProxy, URL: schemas.NewSecretVar(proxy.URL)})
	ctx = context.WithValue(ctx, schemas.BifrostContextKeyMaxRemoteFileSizeBytes, int64(limit))
	t.Run("redirect to a small file", func(t *testing.T) {
		media, data, err := FetchAndEncodeURL(ctx, target+"/redirect/small")
		if err != nil || media != "application/pdf" || data != base64.StdEncoding.EncodeToString([]byte(small)) {
			t.Fatalf("redirected attachment: media %q, %d encoded bytes, err %v", media, len(data), err)
		}
	})
	t.Run("redirect to a large file", func(t *testing.T) {
		_, _, err := FetchAndEncodeURL(ctx, target+"/redirect/large")
		var tooLarge *remoteFileSizeLimitError
		if !errors.As(err, &tooLarge) || largeHits.Load() != 1 {
			t.Fatalf("expected the final attachment to exceed the limit: %d final requests, err %v", largeHits.Load(), err)
		}
	})
	t.Run("large error page", func(t *testing.T) {
		_, _, err := FetchAndEncodeURL(ctx, target+"/missing")
		if err == nil || !strings.Contains(err.Error(), "non-2xx status 404") {
			t.Fatalf("expected the attachment server's 404, got %v", err)
		}
	})
}

// TestFetchAndEncodeURL_SharedDownloadBudget holds response bodies open across
// two provider proxies, as they would be while their callers encode the data.
func TestFetchAndEncodeURL_SharedDownloadBudget(t *testing.T) {
	const half = schemas.MaxRemoteFileSizeBytesUpperBound / 2
	const resource = "http://203.0.113.10/length/1"
	first := context.WithValue(t.Context(), schemas.BifrostContextKeyProviderProxyConfig, fetchSizeTestProxy(t))
	second := context.WithValue(t.Context(), schemas.BifrostContextKeyProviderProxyConfig, fetchSizeTestProxy(t))
	open := func(ctx context.Context) io.ReadCloser {
		t.Helper()
		client, _, err := fetchClientFor(context.WithValue(ctx, schemas.BifrostContextKeyMaxRemoteFileSizeBytes, half))
		if err != nil {
			t.Fatal(err)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, resource, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { resp.Body.Close() })
		return resp.Body
	}
	expectWait := func(limit int64) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.WithValue(second, schemas.BifrostContextKeyMaxRemoteFileSizeBytes, limit), 150*time.Millisecond)
		defer cancel()
		if _, _, err := FetchAndEncodeURL(ctx, resource); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected download to wait for the shared budget, got %v", err)
		}
	}
	a, b := open(first), open(second)
	for _, size := range []int{17, 32} {
		ctx, cancel := context.WithTimeout(context.WithValue(second, schemas.BifrostContextKeyMaxRemoteFileSizeBytes, int64(16)), time.Second)
		_, _, err := FetchAndEncodeURL(ctx, fmt.Sprintf("http://203.0.113.10/length/%d", size))
		cancel()
		var tooLarge *remoteFileSizeLimitError
		if !errors.As(err, &tooLarge) || tooLarge.maxBytes != 16 {
			t.Errorf("declared %d bytes with no capacity: expected the 16-byte size error, got %v", size, err)
		}
	}
	ctx, cancel := context.WithTimeout(second, time.Second)
	_, empty, err := FetchAndEncodeURL(ctx, "http://203.0.113.10/length/0")
	cancel()
	if err != nil || empty != "" {
		t.Errorf("empty attachment with no capacity: %q, %v", empty, err)
	}
	expectWait(1)
	a.Close()
	a.Close() // A net/http body may be closed more than once.
	expectWait(2 * half)
	b.Close()
	full, cancel := context.WithTimeout(context.WithValue(first, schemas.BifrostContextKeyMaxRemoteFileSizeBytes, 2*half), 3*time.Second)
	defer cancel()
	oversized := fmt.Sprintf("http://203.0.113.10/length/%d", 2*half+2)
	var tooLarge *remoteFileSizeLimitError
	if _, _, err := FetchAndEncodeURL(full, oversized); !errors.As(err, &tooLarge) {
		t.Fatalf("expected the oversized body to be rejected, got %v", err)
	}
	if _, got, err := FetchAndEncodeURL(full, "http://203.0.113.10/redirect/1"); err != nil || got != "eA==" {
		t.Fatalf("download after an oversized body and redirect: %q, %v", got, err)
	}
}

// TestFetchAndEncodeURL_BudgetBeforeBodyRead uses an unbuffered pipe so the
// server can tell whether the downloader has started accepting attachment bytes.
func TestFetchAndEncodeURL_BudgetBeforeBodyRead(t *testing.T) {
	const full = schemas.MaxRemoteFileSizeBytesUpperBound
	setup, stopSetup := context.WithTimeout(t.Context(), 2*time.Second)
	defer stopSetup()
	if err := remoteFileDownloads.Acquire(setup, full); err != nil {
		t.Fatalf("could not reserve the full download budget for test setup: %v", err)
	}
	defer remoteFileDownloads.Release(full)
	client := newFetchClient(nil, 1)
	local, peer := net.Pipe()
	defer peer.Close()
	client.Transport.(*fasthttpRoundTripper).client.Dial = func(string) (net.Conn, error) { return local, nil }
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://203.0.113.10/document", nil)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		resp, err := client.Do(req)
		if resp != nil {
			resp.Body.Close()
		}
		done <- err
	}()
	peer.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := http.ReadRequest(bufio.NewReader(peer)); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(peer, "HTTP/1.1 200 OK\r\nContent-Length: 1\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	peer.SetWriteDeadline(time.Now().Add(100 * time.Millisecond))
	if n, err := io.WriteString(peer, "x"); n != 0 || !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("download read body bytes with no budget: %d, %v", n, err)
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("waiting fetch returned %v", err)
	}
}

// pausedFetchTransport keeps the worker alive after it has buffered a response.
type pausedFetchTransport struct {
	fasthttp.RoundTripper
	pause func()
}

// RoundTrip pauses between the body read and the worker handing its response back.
func (p pausedFetchTransport) RoundTrip(hc *fasthttp.HostClient, req *fasthttp.Request, resp *fasthttp.Response) (bool, error) {
	retry, err := p.RoundTripper.RoundTrip(hc, req, resp)
	p.pause()
	return retry, err
}

// TestFetchAndEncodeURL_CanceledWorkerBudget checks that cancellation during
// dialing leaves capacity for other providers, while buffered bytes stay charged.
func TestFetchAndEncodeURL_CanceledWorkerBudget(t *testing.T) {
	const limit = schemas.MaxRemoteFileSizeBytesUpperBound
	const resource = "http://203.0.113.10/length/1"
	for _, phase := range []string{"dial", "buffered"} {
		t.Run(phase, func(t *testing.T) {
			client := newFetchClient(fetchSizeTestProxy(t), limit)
			fast := client.Transport.(*fasthttpRoundTripper).client
			started, finish := make(chan struct{}), make(chan struct{})
			release := sync.OnceFunc(func() { close(finish) })
			defer release()
			pause := func() {
				close(started)
				<-finish
			}
			if phase == "dial" {
				fast.Dial = func(string) (net.Conn, error) {
					pause()
					return nil, errors.New("dial stopped")
				}
			} else {
				fast.Transport = pausedFetchTransport{fast.Transport, pause}
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, resource, nil)
			if err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() {
				resp, err := client.Do(req)
				if resp != nil {
					resp.Body.Close()
				}
				done <- err
			}()
			<-started
			cancel()
			if err := <-done; !errors.Is(err, context.Canceled) {
				t.Fatalf("canceled fetch: %v", err)
			}
			other := context.WithValue(t.Context(), schemas.BifrostContextKeyProviderProxyConfig, fetchSizeTestProxy(t))
			other = context.WithValue(other, schemas.BifrostContextKeyMaxRemoteFileSizeBytes, limit)
			queued, stop := context.WithTimeout(other, 300*time.Millisecond)
			defer stop()
			_, _, err = FetchAndEncodeURL(queued, resource)
			if phase == "dial" && err != nil {
				t.Fatalf("a canceled dial held the download budget: %v", err)
			}
			if phase == "buffered" && !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("buffered bytes lost their reservation: %v", err)
			}
			release()
			if _, _, err := FetchAndEncodeURL(other, resource); err != nil {
				t.Fatalf("download after worker exit: %v", err)
			}
		})
	}
}

// TestFetchClientFor_LimitIsolation checks client caching isolates effective limits and rejects invalid overrides.
func TestFetchClientFor_LimitIsolation(t *testing.T) {
	proxy := &schemas.ProxyConfig{Type: schemas.HTTPProxy, URL: schemas.NewSecretVar("http://127.0.0.1:3128")}
	for _, pc := range []*schemas.ProxyConfig{nil, proxy} {
		ctx := context.WithValue(t.Context(), schemas.BifrostContextKeyProviderProxyConfig, pc)
		var previous *http.Client
		for _, limit := range []int64{0, 64 << 20, 8} {
			ctx := context.WithValue(ctx, schemas.BifrostContextKeyMaxRemoteFileSizeBytes, limit)
			client, effective, err := fetchClientFor(ctx)
			if err != nil {
				t.Fatal(err)
			}
			want := limit
			if want == 0 {
				want = schemas.DefaultMaxRemoteFileSizeBytes
			}
			if effective != want || client.Transport.(*fasthttpRoundTripper).client.MaxResponseBodySize != int(want)+1 {
				t.Fatal("client and reader limits disagree")
			}
			if previous == client {
				t.Fatal("different limits shared a client")
			}
			previous = client
			var wg sync.WaitGroup
			for range 16 {
				wg.Go(func() {
					got, n, err := fetchClientFor(ctx)
					if err != nil || got != client || n != want {
						t.Error("concurrent fetch used another limit")
					}
				})
			}
			wg.Wait()
		}
	}
	for _, limit := range []int64{-1, schemas.MaxRemoteFileSizeBytesUpperBound + 1} {
		ctx := context.WithValue(t.Context(), schemas.BifrostContextKeyMaxRemoteFileSizeBytes, limit)
		if client, _, err := fetchClientFor(ctx); err == nil || client != nil {
			t.Fatal("invalid limit must not create a client")
		}
	}
}

// TestFetchClientFor_BoundsCacheAcrossLimitUpdates checks repeated provider updates
// evict old clients without changing a client already borrowed for a request.
func TestFetchClientFor_BoundsCacheAcrossLimitUpdates(t *testing.T) {
	proxy := &schemas.ProxyConfig{Type: schemas.HTTPProxy, URL: schemas.NewSecretVar("http://fetch-limit-cache.example:3128")}
	ctx := context.WithValue(t.Context(), schemas.BifrostContextKeyProviderProxyConfig, proxy)
	clientFor := func(limit int64) *http.Client {
		t.Helper()
		attempt := context.WithValue(ctx, schemas.BifrostContextKeyMaxRemoteFileSizeBytes, limit)
		client, resolved, err := fetchClientFor(attempt)
		if err != nil || client == nil || resolved != limit {
			t.Fatalf("fetch client for %d bytes: got limit %d, err %v", limit, resolved, err)
		}
		return client
	}
	first := clientFor(1)
	for limit := int64(2); limit <= 128; limit++ {
		clientFor(limit)
	}
	latest := clientFor(129)
	if clientFor(129) != latest {
		t.Fatal("a recently cached limit did not reuse its client")
	}
	if clientFor(1) == first {
		t.Fatal("obsolete client remained cached after 128 newer limits")
	}
	if first.Transport.(*fasthttpRoundTripper).client.MaxResponseBodySize != 2 {
		t.Fatal("eviction changed the borrowed client's transport bound")
	}
}

// TestFetchAndEncodeURL_ConfiguredLimitKeepsProtections checks custom limits preserve private-address rejection and cancellation.
func TestFetchAndEncodeURL_ConfiguredLimitKeepsProtections(t *testing.T) {
	ctx := context.WithValue(t.Context(), schemas.BifrostContextKeyMaxRemoteFileSizeBytes, int64(64<<20))
	for _, resource := range []string{"http://127.0.0.1/private", "http://169.254.169.254/latest/meta-data/"} {
		if _, _, err := FetchAndEncodeURL(ctx, resource); err == nil || !strings.Contains(err.Error(), "non-public address") {
			t.Fatalf("configured cap bypassed SSRF protection for %s: %v", resource, err)
		}
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, _, err := FetchAndEncodeURL(canceled, "http://203.0.113.10/document.pdf"); !errors.Is(err, context.Canceled) {
		t.Fatalf("configured cap ignored cancellation: %v", err)
	}
}

// BenchmarkFetchAndEncodeURL exercises real downloads. The large cases keep all
// four encoded results alive until both provider proxies have finished.
func BenchmarkFetchAndEncodeURL(b *testing.B) {
	for _, tc := range []struct {
		name     string
		size     int64
		requests int
	}{
		{"64KiB", 64 << 10, 1},
		{"two-providers-64MiB", 64 << 20, 4},
		{"two-providers-128MiB", 128 << 20, 4},
	} {
		b.Run(tc.name, func(b *testing.B) {
			var ctxs [2]context.Context
			for i := range ctxs {
				ctx := context.WithValue(b.Context(), schemas.BifrostContextKeyProviderProxyConfig, fetchSizeTestProxy(b))
				ctxs[i] = context.WithValue(ctx, schemas.BifrostContextKeyMaxRemoteFileSizeBytes, tc.size)
			}
			var resources []string
			for _, framing := range []string{"length", "chunked", "close", "length"}[:tc.requests] {
				resources = append(resources, fmt.Sprintf("http://203.0.113.10/%s/%d", framing, tc.size))
			}
			b.SetBytes(tc.size * int64(tc.requests))
			b.ReportAllocs()
			for b.Loop() {
				results := make([]string, tc.requests)
				var wg sync.WaitGroup
				for i := range results {
					wg.Go(func() {
						var err error
						_, results[i], err = FetchAndEncodeURL(ctxs[i%len(ctxs)], resources[i])
						if err != nil {
							b.Error(err)
						}
					})
				}
				wg.Wait()
				for _, result := range results {
					if len(result) != base64.StdEncoding.EncodedLen(int(tc.size)) {
						b.Fatal("incomplete download")
					}
				}
			}
		})
	}
}

// BenchmarkFetchClientFor measures cached client lookup for direct and proxied downloads.
func BenchmarkFetchClientFor(b *testing.B) {
	for _, name := range []string{"direct", "proxy"} {
		b.Run(name, func(b *testing.B) {
			var ctx context.Context = context.Background()
			if name == "proxy" {
				ctx = context.WithValue(ctx, schemas.BifrostContextKeyProviderProxyConfig, &schemas.ProxyConfig{
					Type: schemas.HTTPProxy, URL: schemas.NewSecretVar("http://127.0.0.1:3128"),
				})
			}
			if _, _, err := fetchClientFor(ctx); err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				if _, _, err := fetchClientFor(ctx); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// TestRedactURLForError pins that nothing a caller could authenticate with survives into
// an error string. AWS documents pre-signed URLs as bearer tokens valid for up to 7 days
// (docs.aws.amazon.com/AmazonS3/latest/userguide/using-presigned-url.html), so the query
// half is the credential, not a detail.
func TestRedactURLForError(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		want    string
		secrets []string
	}{
		{
			name:    "s3 sigv4 pre-signed url",
			input:   "https://amzn-s3-demo-bucket.s3.us-east-1.amazonaws.com/reports/q3.pdf?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Credential=AKIAIOSFODNN7EXAMPLE%2F20260812%2Fus-east-1%2Fs3%2Faws4_request&X-Amz-Signature=deadbeefcafe",
			want:    "https://amzn-s3-demo-bucket.s3.us-east-1.amazonaws.com/reports/q3.pdf",
			secrets: []string{"X-Amz-Signature", "deadbeefcafe", "AKIAIOSFODNN7EXAMPLE"},
		},
		{
			name:    "azure sas token",
			input:   "https://acct.blob.core.windows.net/c/doc.pdf?sv=2022-11-02&sig=Zm9vYmFyc2ln&se=2026-08-13T00%3A00%3A00Z",
			want:    "https://acct.blob.core.windows.net/c/doc.pdf",
			secrets: []string{"sig=", "Zm9vYmFyc2ln"},
		},
		{
			name:    "userinfo credentials",
			input:   "https://alice:hunter2@files.example.com/private/doc.pdf",
			want:    "https://files.example.com/private/doc.pdf",
			secrets: []string{"hunter2", "alice"},
		},
		{
			name:    "fragment is dropped",
			input:   "https://files.example.com/doc.pdf#token=abc123",
			want:    "https://files.example.com/doc.pdf",
			secrets: []string{"abc123"},
		},
		{
			name:    "plain url is unchanged",
			input:   "https://files.example.com/doc.pdf",
			want:    "https://files.example.com/doc.pdf",
			secrets: nil,
		},
		{
			// No host means nothing safe is identifiable, so nothing is echoed. Better a
			// useless-but-safe placeholder than a guess at which half was the secret.
			name:    "unparseable input yields a placeholder",
			input:   "://not a url?sig=leaked",
			want:    "[redacted url]",
			secrets: []string{"leaked"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := RedactURLForError(tt.input)
			if got != tt.want {
				t.Errorf("RedactURLForError(%q) = %q, want %q", tt.input, got, tt.want)
			}
			for _, secret := range tt.secrets {
				if strings.Contains(got, secret) {
					t.Errorf("redacted URL still contains %q: %s", secret, got)
				}
			}
		})
	}
}

// TestSanitizeFetchError covers the half a clean format string cannot reach. net/http
// wraps transport failures in *url.Error, whose Error() prints the request URL verbatim
// apart from the password, so wrapping the cause with %w re-leaks the signed query even
// when the caller redacted its own copy of the URL.
func TestSanitizeFetchError(t *testing.T) {
	signed := "https://amzn-s3-demo-bucket.s3.amazonaws.com/q3.pdf?X-Amz-Signature=deadbeefcafe"
	redacted := RedactURLForError(signed)

	t.Run("rewrites the URL inside a *url.Error", func(t *testing.T) {
		cause := errors.New("dial tcp 203.0.113.10:443: i/o timeout")
		sanitized := sanitizeFetchError(&url.Error{Op: "Get", URL: signed, Err: cause}, redacted)

		msg := sanitized.Error()
		if strings.Contains(msg, "deadbeefcafe") || strings.Contains(msg, "X-Amz-Signature") {
			t.Errorf("sanitized error still leaks the signature: %s", msg)
		}
		if !strings.Contains(msg, "i/o timeout") {
			t.Errorf("expected the underlying cause to survive for diagnostics, got %s", msg)
		}
		if !errors.Is(sanitized, cause) {
			t.Error("expected errors.Is to still reach the original cause")
		}
	})

	t.Run("passes through a non-url error unchanged", func(t *testing.T) {
		cause := errors.New("unexpected EOF")
		if got := sanitizeFetchError(cause, redacted); got != cause {
			t.Errorf("expected the original error to be returned, got %v", got)
		}
	})
}

// TestFetchAndEncodeURL_ErrorsAreRedacted covers the paths reachable without a dial.
// FetchAndEncodeURL routes through network.SSRFSafeDialContext, which rejects loopback
// unconditionally and has no test seam, so an httptest server is unreachable by design
// (same constraint documented in core/providers/openai/chatfileurl_test.go). The scheme
// and parse guards run before any dial, and the dial rejection itself is reachable.
func TestFetchAndEncodeURL_ErrorsAreRedacted(t *testing.T) {
	secrets := []string{"X-Amz-Signature", "deadbeefcafe", "hunter2"}

	tests := []struct {
		name string
		url  string
	}{
		{
			name: "unsupported scheme",
			url:  "ftp://alice:hunter2@files.example.com/doc.pdf?X-Amz-Signature=deadbeefcafe",
		},
		{
			name: "blocked by the SSRF dialer",
			url:  "https://alice:hunter2@127.0.0.1/doc.pdf?X-Amz-Signature=deadbeefcafe",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, _, err := FetchAndEncodeURL(t.Context(), tt.url)
			if err == nil {
				t.Fatal("expected an error")
			}
			for _, secret := range secrets {
				if strings.Contains(err.Error(), secret) {
					t.Errorf("error leaks %q: %s", secret, err.Error())
				}
			}
		})
	}
}

// TestFetchAndEncodeURL_UsesProviderProxy pins that a URL fetch made on a provider's behalf
// leaves through that provider's proxy_config, the same way its inference traffic does. A
// deployment whose only egress is a proxy otherwise times out on every image or document
// URL. The proxy here is a plain-HTTP forward proxy on loopback: an operator-configured
// proxy may sit on a private or loopback address, so the SSRF gate must let Bifrost dial it
// while still judging the target host.
func TestFetchAndEncodeURL_UsesProviderProxy(t *testing.T) {
	var hits atomic.Int32
	var secretHits atomic.Int32
	proxy := proxytest.ForwardProxy(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Host == "10.0.0.5" {
			secretHits.Add(1)
			w.WriteHeader(http.StatusOK)
			return
		}
		if r.URL.Host != "203.0.113.10" {
			http.Error(w, "unexpected target "+r.URL.Host, http.StatusBadGateway)
			return
		}
		hits.Add(1)
		switch r.URL.Path {
		case "/img.png":
			w.Header().Set("Content-Type", "image/png; charset=binary")
			_, _ = w.Write([]byte("PNGDATA"))
		case "/redirect":
			http.Redirect(w, r, "http://10.0.0.5/secret", http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	})

	proxyCtx := func(t *testing.T) context.Context {
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		t.Cleanup(cancel)
		return context.WithValue(ctx, schemas.BifrostContextKeyProviderProxyConfig, &schemas.ProxyConfig{
			Type: schemas.HTTPProxy,
			URL:  schemas.NewSecretVar(proxy.URL),
		})
	}

	t.Run("public target goes through the proxy", func(t *testing.T) {
		hits.Store(0)
		mediaType, encoded, err := FetchAndEncodeURL(proxyCtx(t), "http://203.0.113.10/img.png")
		if err != nil {
			t.Fatalf("fetch through proxy failed: %v", err)
		}
		if hits.Load() != 1 {
			t.Fatalf("proxy saw %d requests, want 1", hits.Load())
		}
		if mediaType != "image/png" {
			t.Errorf("mediaType = %q, want image/png", mediaType)
		}
		if want := base64.StdEncoding.EncodeToString([]byte("PNGDATA")); encoded != want {
			t.Errorf("encoded = %q, want %q", encoded, want)
		}
	})

	t.Run("private target is refused before reaching the proxy", func(t *testing.T) {
		secretHits.Store(0)
		_, _, err := FetchAndEncodeURL(proxyCtx(t), "http://10.0.0.5/secret")
		if err == nil || !strings.Contains(err.Error(), "non-public address") {
			t.Fatalf("expected a non-public address error, got %v", err)
		}
		if secretHits.Load() != 0 {
			t.Fatalf("private target reached the proxy %d times", secretHits.Load())
		}
	})

	t.Run("redirect to a private target is refused", func(t *testing.T) {
		secretHits.Store(0)
		_, _, err := FetchAndEncodeURL(proxyCtx(t), "http://203.0.113.10/redirect")
		if err == nil || !strings.Contains(err.Error(), "non-public address") {
			t.Fatalf("expected a non-public address error, got %v", err)
		}
		if secretHits.Load() != 0 {
			t.Fatalf("redirected private target reached the proxy %d times", secretHits.Load())
		}
	})

	t.Run("no proxy in context keeps the direct SSRF dialer", func(t *testing.T) {
		_, _, err := FetchAndEncodeURL(t.Context(), proxy.URL+"/img.png")
		if err == nil || !strings.Contains(err.Error(), "non-public address") {
			t.Fatalf("expected the loopback proxy address itself to be refused as a direct target, got %v", err)
		}
	})
}

// TestFetchClientFor_OneClientPerResolvedProxy pins how fetch clients are cached: one
// client per distinct resolved proxy (so connections pool across fetches), a different
// client whenever any value that changes the route differs, the password included, and
// one shared direct client for every config that means "no proxy".
func TestFetchClientFor_OneClientPerResolvedProxy(t *testing.T) {
	clientFor := func(pc *schemas.ProxyConfig) *http.Client {
		t.Helper()
		ctx := context.WithValue(context.Background(), schemas.BifrostContextKeyProviderProxyConfig, pc)
		client, _, err := fetchClientFor(ctx)
		if err != nil {
			t.Fatalf("fetchClientFor: %v", err)
		}
		return client
	}
	proxy := func(password string) *schemas.ProxyConfig {
		return &schemas.ProxyConfig{
			Type:     schemas.HTTPProxy,
			URL:      schemas.NewSecretVar("http://127.0.0.1:3128"),
			Username: schemas.NewSecretVar("svc"),
			Password: schemas.NewSecretVar(password),
		}
	}

	reused := clientFor(proxy("one"))
	if clientFor(proxy("one")) != reused {
		t.Error("the same resolved proxy must reuse one client")
	}
	if clientFor(proxy("one")) == clientFor(proxy("two")) {
		t.Error("a different proxy password must get its own client")
	}
	direct := clientFor(nil)
	for name, pc := range map[string]*schemas.ProxyConfig{
		"none":       {Type: schemas.NoProxy},
		"empty type": {},
	} {
		if clientFor(pc) != direct {
			t.Errorf("%s must share the direct client", name)
		}
	}
	if clientFor(proxy("one")) == direct {
		t.Error("a proxied config must not get the direct client")
	}
	// An inherited global skip_tls_verify changes the client's TLS, so toggling it
	// must not keep serving the client built with the old setting.
	skipping := proxy("one")
	skipping.SkipTLSVerify = true
	if clientFor(skipping) == clientFor(proxy("one")) {
		t.Error("a proxy config that skips TLS verification must get its own client")
	}

	env := &schemas.ProxyConfig{Type: schemas.EnvProxy}
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:3128")
	first := clientFor(env)
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:3129")
	if clientFor(env) == first {
		t.Error("type environment must get a new client when the proxy variables change")
	}
}

// TestFetchAndEncodeURL_ProxiedHostnameTargetNeedsLocalDNS pins a deliberate limit: the
// SSRF check resolves the target on the Bifrost host even when the fetch is proxied. A
// hostname only the proxy can resolve is refused, never sent unchecked, because a name
// that resolves only at a corporate proxy can just as well name an intranet host. The
// target is under .invalid, which RFC 6761 guarantees never resolves, so the local lookup
// fails on every resolver (unlike .test, which some local resolvers answer).
func TestFetchAndEncodeURL_ProxiedHostnameTargetNeedsLocalDNS(t *testing.T) {
	var hits atomic.Int32
	proxy := proxytest.ForwardProxy(t, func(w http.ResponseWriter, r *http.Request) { hits.Add(1) })
	ctx := context.WithValue(t.Context(), schemas.BifrostContextKeyProviderProxyConfig, &schemas.ProxyConfig{
		Type: schemas.HTTPProxy,
		URL:  schemas.NewSecretVar(proxy.URL),
	})

	_, _, err := FetchAndEncodeURL(ctx, "http://only-the-proxy-resolves.invalid/img.png")
	if err == nil || !strings.Contains(err.Error(), "DNS lookup failed") {
		t.Fatalf("expected a local DNS failure, got %v", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("an unchecked target reached the proxy %d times", hits.Load())
	}
}

// TestFetchAndEncodeURL_ProxiedTunnelIsBoundToTheCheckedAddress pins that a proxied
// fetch opens its tunnel to the address the SSRF check approved, not to the hostname.
// The proxy would otherwise resolve the name itself, so a DNS answer that changed after
// the check could send the fetch to an internal address.
func TestFetchAndEncodeURL_ProxiedTunnelIsBoundToTheCheckedAddress(t *testing.T) {
	prev := fetchResolveTarget
	fetchResolveTarget = func(_ context.Context, host string) ([]net.IP, error) {
		if host == "pinned.example" {
			return []net.IP{net.ParseIP("203.0.113.10")}, nil
		}
		return nil, fmt.Errorf("DNS lookup failed for %s", host)
	}
	t.Cleanup(func() { fetchResolveTarget = prev })

	var targets []string
	var mu sync.Mutex
	proxy := proxytest.ForwardProxy(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		targets = append(targets, r.URL.Host)
		mu.Unlock()
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write([]byte("PNGDATA"))
	})
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	ctx = context.WithValue(ctx, schemas.BifrostContextKeyProviderProxyConfig, &schemas.ProxyConfig{
		Type: schemas.HTTPProxy,
		URL:  schemas.NewSecretVar(proxy.URL),
	})

	if _, _, err := FetchAndEncodeURL(ctx, "http://pinned.example/img.png"); err != nil {
		t.Fatalf("fetch through proxy failed: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(targets) != 1 || targets[0] != "203.0.113.10" {
		t.Fatalf("proxy was asked for %v, want exactly the checked address [203.0.113.10]", targets)
	}
}
