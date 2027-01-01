package utils

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/network"
	"github.com/maximhq/bifrost/core/network/proxytest"
	"github.com/maximhq/bifrost/core/schemas"
)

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

// TestFetchAndEncodeURL_KeepsFetchUserAgent pins that a remote file fetch sends its own
// bifrost-fetch/1 User-Agent whether the Bifrost User-Agent is on or off: the fetch sets
// it before DoHTTPRequest, which keeps any User-Agent other than the library default. The
// docs for client.disable_bifrost_user_agent state this exception.
func TestFetchAndEncodeURL_KeepsFetchUserAgent(t *testing.T) {
	var got atomic.Value
	proxy := proxytest.ForwardProxy(t, func(w http.ResponseWriter, r *http.Request) {
		got.Store(r.Header.Get("User-Agent"))
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write([]byte("PNGDATA"))
	})
	t.Cleanup(func() { network.SetBifrostUserAgent("dev", true) })

	for _, enabled := range []bool{true, false} {
		t.Run(fmt.Sprintf("Bifrost User-Agent enabled=%v", enabled), func(t *testing.T) {
			network.SetBifrostUserAgent("v9.9.9", enabled)
			got.Store("")
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			ctx = context.WithValue(ctx, schemas.BifrostContextKeyProviderProxyConfig, &schemas.ProxyConfig{
				Type: schemas.HTTPProxy,
				URL:  schemas.NewSecretVar(proxy.URL),
			})
			if _, _, err := FetchAndEncodeURL(ctx, "http://203.0.113.10/img.png"); err != nil {
				t.Fatalf("fetch through proxy failed: %v", err)
			}
			if ua := got.Load(); ua != "bifrost-fetch/1" {
				t.Fatalf("User-Agent = %q, want bifrost-fetch/1", ua)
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
		case "/img-gzip.png":
			var compressed bytes.Buffer
			gz := gzip.NewWriter(&compressed)
			_, _ = gz.Write([]byte("PNGDATA"))
			_ = gz.Close()
			w.Header().Set("Content-Type", "image/png")
			w.Header().Set("Content-Encoding", "gzip")
			_, _ = w.Write(compressed.Bytes())
		case "/huge-gzip.png":
			// Small on the wire, larger than the fetch limit once decoded.
			var compressed bytes.Buffer
			gz := gzip.NewWriter(&compressed)
			_, _ = gz.Write(make([]byte, maxFetchBytes+1))
			_ = gz.Close()
			w.Header().Set("Content-Encoding", "gzip")
			_, _ = w.Write(compressed.Bytes())
		case "/unknown-coding.png":
			w.Header().Set("Content-Encoding", "compress")
			_, _ = w.Write([]byte("PNGDATA"))
		case "/unknown-coding-empty.png":
			w.Header().Set("Content-Encoding", "compress")
		case "/gzip-empty.png":
			w.Header().Set("Content-Encoding", "gzip")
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

	// A server may apply a content coding even when the request names none. The
	// encoded result is the resource itself, so the coding is removed first.
	t.Run("a gzip-coded resource is decoded before encoding", func(t *testing.T) {
		_, encoded, err := FetchAndEncodeURL(proxyCtx(t), "http://203.0.113.10/img-gzip.png")
		if err != nil {
			t.Fatalf("fetch of a gzip-coded resource failed: %v", err)
		}
		if want := base64.StdEncoding.EncodeToString([]byte("PNGDATA")); encoded != want {
			t.Errorf("encoded = %q, want the decoded bytes %q", encoded, want)
		}
	})

	t.Run("the size limit applies to the decoded resource", func(t *testing.T) {
		_, _, err := FetchAndEncodeURL(proxyCtx(t), "http://203.0.113.10/huge-gzip.png")
		if err == nil || !errors.Is(err, ErrFetchedBodyTooLarge) {
			t.Fatalf("expected ErrFetchedBodyTooLarge, got %v", err)
		}
		want := fmt.Sprintf("resource at %q exceeds %d-byte limit", "http://203.0.113.10/huge-gzip.png", maxFetchBytes)
		if err.Error() != want {
			t.Fatalf("err.Error() = %q, want %q", err.Error(), want)
		}
	})

	t.Run("an unsupported content coding is an error, not raw bytes", func(t *testing.T) {
		_, _, err := FetchAndEncodeURL(proxyCtx(t), "http://203.0.113.10/unknown-coding.png")
		if err == nil || !strings.Contains(err.Error(), "Content-Encoding") {
			t.Fatalf("expected an unsupported Content-Encoding error, got %v", err)
		}
	})

	// The coding is checked whether or not there are bytes to decode: an empty body under a
	// coding that cannot be removed is still not the resource.
	t.Run("an unsupported content coding on an empty body is an error", func(t *testing.T) {
		_, _, err := FetchAndEncodeURL(proxyCtx(t), "http://203.0.113.10/unknown-coding-empty.png")
		if err == nil || !strings.Contains(err.Error(), "Content-Encoding") {
			t.Fatalf("expected an unsupported Content-Encoding error, got %v", err)
		}
	})

	t.Run("an empty body under a supported coding stays empty", func(t *testing.T) {
		_, encoded, err := FetchAndEncodeURL(proxyCtx(t), "http://203.0.113.10/gzip-empty.png")
		if err != nil || encoded != "" {
			t.Fatalf("encoded = %q, err = %v; want an empty resource and no error", encoded, err)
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

// TestFetchAndEncodeURLWithLimit pins that a caller-supplied byte limit applies to both
// plain and gzip-encoded bodies, stops reading on the wire once exceeded, caps limits
// above maxFetchBytes at maxFetchBytes, refuses non-positive limits before dialing, and
// returns an error matching ErrFetchedBodyTooLarge without disturbing non-2xx or redirects.
func TestFetchAndEncodeURLWithLimit(t *testing.T) {
	const smallLimit = 1024
	var hits atomic.Int32

	gzipOf := func(payload []byte) []byte {
		var b bytes.Buffer
		gz := gzip.NewWriter(&b)
		_, _ = gz.Write(payload)
		_ = gz.Close()
		return b.Bytes()
	}
	incompressible := func(n int) []byte {
		b := make([]byte, n)
		rng := rand.New(rand.NewPCG(7, 11))
		for i := range b {
			b[i] = byte(rng.Uint32())
		}
		return b
	}

	proxy := proxytest.ForwardProxy(t, func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		switch r.URL.Path {
		case "/exact-plain":
			w.Header().Set("Content-Type", "audio/wav")
			_, _ = w.Write(bytes.Repeat([]byte("a"), smallLimit))
		case "/over-plain":
			w.Header().Set("Content-Type", "audio/wav")
			_, _ = w.Write(bytes.Repeat([]byte("a"), smallLimit+1))
		case "/exact-gzip":
			w.Header().Set("Content-Type", "audio/wav")
			w.Header().Set("Content-Encoding", "gzip")
			_, _ = w.Write(gzipOf(bytes.Repeat([]byte("b"), smallLimit)))
		case "/over-decoded-gzip":
			// Small on the wire, larger than smallLimit once decoded.
			w.Header().Set("Content-Type", "audio/wav")
			w.Header().Set("Content-Encoding", "gzip")
			_, _ = w.Write(gzipOf(bytes.Repeat([]byte("b"), smallLimit+1)))
		case "/over-wire-gzip":
			// Incompressible payload so the wire form itself exceeds smallLimit.
			w.Header().Set("Content-Type", "audio/wav")
			w.Header().Set("Content-Encoding", "gzip")
			_, _ = w.Write(gzipOf(incompressible(smallLimit + 512)))
		case "/over-max-gzip":
			w.Header().Set("Content-Type", "audio/wav")
			w.Header().Set("Content-Encoding", "gzip")
			_, _ = w.Write(gzipOf(make([]byte, maxFetchBytes+1)))
		case "/not-found":
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write(bytes.Repeat([]byte("not found\n"), 200))
		case "/redirect-large-body":
			w.Header().Set("Location", "http://203.0.113.10/exact-plain")
			w.WriteHeader(http.StatusFound)
			_, _ = w.Write(bytes.Repeat([]byte("redirecting...\n"), 200))
		default:
			http.NotFound(w, r)
		}
	})

	proxyCtx := func(t *testing.T) context.Context {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		t.Cleanup(cancel)
		return context.WithValue(ctx, schemas.BifrostContextKeyProviderProxyConfig, &schemas.ProxyConfig{
			Type: schemas.HTTPProxy,
			URL:  schemas.NewSecretVar(proxy.URL),
		})
	}

	t.Run("plain body at limit succeeds", func(t *testing.T) {
		mediaType, encoded, err := FetchAndEncodeURLWithLimit(proxyCtx(t), "http://203.0.113.10/exact-plain", smallLimit)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if mediaType != "audio/wav" {
			t.Fatalf("mediaType = %q, want audio/wav", mediaType)
		}
		if want := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte("a"), smallLimit)); encoded != want {
			t.Fatalf("encoded body mismatch")
		}
	})

	t.Run("plain body one byte over limit fails with ErrFetchedBodyTooLarge", func(t *testing.T) {
		_, _, err := FetchAndEncodeURLWithLimit(proxyCtx(t), "http://203.0.113.10/over-plain", smallLimit)
		if !errors.Is(err, ErrFetchedBodyTooLarge) {
			t.Fatalf("err = %v, want ErrFetchedBodyTooLarge", err)
		}
		if want := fmt.Sprintf("resource at %q exceeds %d-byte limit", "http://203.0.113.10/over-plain", smallLimit); err.Error() != want {
			t.Fatalf("err.Error() = %q, want %q", err.Error(), want)
		}
	})

	t.Run("chunked plain body over limit stops reading on the wire", func(t *testing.T) {
		var wireWritten atomic.Int64
		// proxytest.ForwardProxy buffers handler output in httptest.ResponseRecorder,
		// so drive the CONNECT tunnel directly to measure real wire bytes sent before
		// the client closes the socket.
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodConnect {
				http.Error(w, "expected CONNECT", http.StatusMethodNotAllowed)
				return
			}
			conn, buffered, err := w.(http.Hijacker).Hijack()
			if err != nil {
				return
			}
			defer conn.Close()
			_, _ = conn.Write([]byte("HTTP/1.1 200 Connection established\r\n\r\n"))
			if _, err := http.ReadRequest(bufio.NewReader(io.MultiReader(buffered.Reader, conn))); err != nil {
				return
			}
			_, _ = conn.Write([]byte("HTTP/1.1 200 OK\r\nContent-Type: audio/wav\r\nTransfer-Encoding: chunked\r\n\r\n"))
			chunk := "400\r\n" + strings.Repeat("x", 1024) + "\r\n"
			for range 8192 { // 8 MiB total if never closed
				n, err := io.WriteString(conn, chunk)
				wireWritten.Add(int64(n))
				if err != nil {
					return
				}
			}
			_, _ = io.WriteString(conn, "0\r\n\r\n")
		}))
		defer srv.Close()

		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		ctx = context.WithValue(ctx, schemas.BifrostContextKeyProviderProxyConfig, &schemas.ProxyConfig{
			Type: schemas.HTTPProxy,
			URL:  schemas.NewSecretVar(srv.URL),
		})
		_, _, err := FetchAndEncodeURLWithLimit(ctx, "http://203.0.113.10/streamed-plain", smallLimit)
		if !errors.Is(err, ErrFetchedBodyTooLarge) {
			t.Fatalf("err = %v, want ErrFetchedBodyTooLarge", err)
		}
		if written := wireWritten.Load(); written >= 2<<20 {
			t.Fatalf("server wrote %d bytes of 8 MiB stream; expected client to stop reading near %d-byte limit", written, smallLimit)
		}
	})

	t.Run("gzip body at decoded limit succeeds", func(t *testing.T) {
		_, encoded, err := FetchAndEncodeURLWithLimit(proxyCtx(t), "http://203.0.113.10/exact-gzip", smallLimit)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if want := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte("b"), smallLimit)); encoded != want {
			t.Fatalf("encoded body mismatch")
		}
	})

	t.Run("gzip body over decoded limit fails with ErrFetchedBodyTooLarge", func(t *testing.T) {
		_, _, err := FetchAndEncodeURLWithLimit(proxyCtx(t), "http://203.0.113.10/over-decoded-gzip", smallLimit)
		if !errors.Is(err, ErrFetchedBodyTooLarge) {
			t.Fatalf("err = %v, want ErrFetchedBodyTooLarge", err)
		}
		if want := fmt.Sprintf("resource at %q exceeds %d-byte limit", "http://203.0.113.10/over-decoded-gzip", smallLimit); err.Error() != want {
			t.Fatalf("err.Error() = %q, want %q", err.Error(), want)
		}
	})

	t.Run("gzip body over wire limit fails with ErrFetchedBodyTooLarge", func(t *testing.T) {
		_, _, err := FetchAndEncodeURLWithLimit(proxyCtx(t), "http://203.0.113.10/over-wire-gzip", smallLimit)
		if !errors.Is(err, ErrFetchedBodyTooLarge) {
			t.Fatalf("err = %v, want ErrFetchedBodyTooLarge", err)
		}
	})

	t.Run("limit above maxFetchBytes is capped at maxFetchBytes", func(t *testing.T) {
		_, _, err := FetchAndEncodeURLWithLimit(proxyCtx(t), "http://203.0.113.10/over-max-gzip", int(maxFetchBytes)*2)
		if !errors.Is(err, ErrFetchedBodyTooLarge) {
			t.Fatalf("err = %v, want ErrFetchedBodyTooLarge", err)
		}
		if want := fmt.Sprintf("resource at %q exceeds %d-byte limit", "http://203.0.113.10/over-max-gzip", maxFetchBytes); err.Error() != want {
			t.Fatalf("err.Error() = %q, want %q", err.Error(), want)
		}
	})

	t.Run("non-positive limit refuses before dialing", func(t *testing.T) {
		hits.Store(0)
		for _, limit := range []int{0, -10} {
			_, _, err := FetchAndEncodeURLWithLimit(proxyCtx(t), "http://203.0.113.10/exact-plain", limit)
			if !errors.Is(err, ErrFetchedBodyTooLarge) {
				t.Fatalf("limit=%d: err = %v, want ErrFetchedBodyTooLarge", limit, err)
			}
		}
		if hits.Load() != 0 {
			t.Fatalf("proxy saw %d hits for non-positive limit, want 0", hits.Load())
		}
	})

	t.Run("non-2xx response with body larger than small limit keeps non-2xx error", func(t *testing.T) {
		_, _, err := FetchAndEncodeURLWithLimit(proxyCtx(t), "http://203.0.113.10/not-found", 16)
		if err == nil || !strings.Contains(err.Error(), "non-2xx status 404") {
			t.Fatalf("err = %v, want non-2xx status 404", err)
		}
	})

	t.Run("redirect with body larger than small limit still follows redirect", func(t *testing.T) {
		_, encoded, err := FetchAndEncodeURLWithLimit(proxyCtx(t), "http://203.0.113.10/redirect-large-body", smallLimit)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if want := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte("a"), smallLimit)); encoded != want {
			t.Fatalf("encoded body mismatch after redirect")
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
		client, err := fetchClientFor(ctx)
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

// countingReader counts the bytes read from the wire.
type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

// TestDecodeFetchedReader_StreamsTheWireBody pins that the content coding is removed as the
// body arrives. A resource that is small on the wire but large once decoded is refused as
// soon as the decoded output passes the limit, after reading only the wire bytes that
// produced it, not after buffering the whole encoded body first.
func TestDecodeFetchedReader_StreamsTheWireBody(t *testing.T) {
	const maxBytes = 1 << 20
	var compressed bytes.Buffer
	gz := gzip.NewWriter(&compressed)
	_, _ = gz.Write(make([]byte, 64<<20))
	_ = gz.Close()
	if int64(compressed.Len()) > maxBytes {
		t.Fatalf("fixture is %d bytes on the wire, want it under the %d-byte limit", compressed.Len(), maxBytes)
	}
	wire := &countingReader{r: bytes.NewReader(compressed.Bytes())}

	_, err := decodeFetchedReader(wire, "gzip", maxBytes)
	if !errors.Is(err, errFetchedBodyTooLarge) {
		t.Fatalf("expected errFetchedBodyTooLarge, got %v", err)
	}
	if limit := int64(compressed.Len()) / 2; wire.n > limit {
		t.Fatalf("read %d of %d wire bytes before refusing; want at most %d (streamed decode)", wire.n, compressed.Len(), limit)
	}
}

// TestDecodeFetchedReader_WireLimit pins that the limit on the encoded body still holds
// exactly: a wire body of maxBytes is read, one byte more is refused, coded or not, and
// whether or not the decoder needs the extra bytes.
func TestDecodeFetchedReader_WireLimit(t *testing.T) {
	const maxBytes = 64
	gzipped := func(payload []byte) []byte {
		var b bytes.Buffer
		gz := gzip.NewWriter(&b)
		_, _ = gz.Write(payload)
		_ = gz.Close()
		return b.Bytes()
	}
	small := gzipped([]byte("PNGDATA"))
	// Seeded pseudo-random bytes: gzip cannot shrink them, so the coded form stays over the limit.
	incompressible := func(n int) []byte {
		b := make([]byte, n)
		rng := rand.New(rand.NewPCG(1, 2))
		for i := range b {
			b[i] = byte(rng.Uint32())
		}
		return b
	}

	tests := []struct {
		name     string
		body     []byte
		encoding string
		wantErr  bool
	}{
		{name: "identity at the limit", body: bytes.Repeat([]byte("a"), maxBytes), encoding: ""},
		{name: "identity over the limit", body: bytes.Repeat([]byte("a"), maxBytes+1), encoding: "", wantErr: true},
		{name: "gzip under the limit", body: small, encoding: "gzip"},
		{name: "gzip over the limit on the wire", body: gzipped(incompressible(maxBytes)), encoding: "gzip", wantErr: true},
		{name: "trailing bytes past the limit are still counted", body: append(append([]byte{}, small...), make([]byte, maxBytes)...), encoding: "gzip", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.wantErr && len(tt.body) <= maxBytes {
				t.Fatalf("fixture is %d bytes, want it over %d", len(tt.body), maxBytes)
			}
			_, err := decodeFetchedReader(bytes.NewReader(tt.body), tt.encoding, maxBytes)
			if tt.wantErr != errors.Is(err, errFetchedBodyTooLarge) {
				t.Fatalf("err = %v, wantErr = %v", err, tt.wantErr)
			}
			if !tt.wantErr && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

// TestDecodeFetchedReader_IntermediateLayerIsLimited pins that every decoding layer is held to
// the limit, not only the wire and the final output. An inner gzip stream made of empty
// flush blocks decodes to nothing, so the final output stays empty while the outer layer
// hands the inner one far more than maxBytes to chew through.
func TestDecodeFetchedReader_IntermediateLayerIsLimited(t *testing.T) {
	const maxBytes = 64 << 10
	gzipOf := func(payload []byte) []byte {
		var b bytes.Buffer
		gz := gzip.NewWriter(&b)
		_, _ = gz.Write(payload)
		_ = gz.Close()
		return b.Bytes()
	}
	// An empty gzip stream padded with 100k empty stored blocks: about 500 KB that decodes to
	// zero bytes.
	var inner bytes.Buffer
	gz := gzip.NewWriter(&inner)
	for range 100_000 {
		_ = gz.Flush()
	}
	_ = gz.Close()
	if inner.Len() <= maxBytes {
		t.Fatalf("inner layer is %d bytes, want it over %d", inner.Len(), maxBytes)
	}
	outer := gzipOf(inner.Bytes())
	if len(outer) > maxBytes {
		t.Fatalf("wire body is %d bytes, want it under %d so only the inner layer is over", len(outer), maxBytes)
	}

	t.Run("an inner layer over the limit is refused", func(t *testing.T) {
		_, err := decodeFetchedReader(bytes.NewReader(outer), "gzip, gzip", maxBytes)
		if !errors.Is(err, errFetchedBodyTooLarge) {
			t.Fatalf("err = %v, want errFetchedBodyTooLarge", err)
		}
	})
	// Every decoder must pass the layer limit through, not only gzip.
	for _, outerCoding := range []struct {
		name   string
		encode func([]byte) []byte
	}{
		{"deflate", compressFlate},
		{"br", compressBrotli},
		{"zstd", compressZstd},
	} {
		t.Run("an inner layer under "+outerCoding.name+" over the limit is refused", func(t *testing.T) {
			_, err := decodeFetchedReader(bytes.NewReader(outerCoding.encode(inner.Bytes())), "gzip, "+outerCoding.name, maxBytes)
			if !errors.Is(err, errFetchedBodyTooLarge) {
				t.Fatalf("err = %v, want errFetchedBodyTooLarge", err)
			}
		})
	}
	t.Run("a small nested body still decodes", func(t *testing.T) {
		got, err := decodeFetchedReader(bytes.NewReader(gzipOf(gzipOf([]byte("PNGDATA")))), "gzip, gzip", maxBytes)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if string(got) != "PNGDATA" {
			t.Fatalf("got %q, want PNGDATA", got)
		}
	})
	t.Run("more than four codings are refused before any byte is read", func(t *testing.T) {
		_, err := decodeFetchedReader(bytes.NewReader(nil), "gzip, gzip, gzip, gzip, gzip", maxBytes)
		if err == nil || !strings.Contains(err.Error(), "too many content codings") {
			t.Fatalf("err = %v, want a too many content codings refusal", err)
		}
	})
}

// BenchmarkDecodeFetchedReader measures decoding a fetched 1 MiB body on the request path.
// identity is the plain bounded read every fetch did before decoding was added.
func BenchmarkDecodeFetchedReader(b *testing.B) {
	const size = 1 << 20
	payload := make([]byte, size)
	rng := rand.New(rand.NewPCG(3, 4))
	for i := range payload {
		// Half-random bytes: compressible, but not trivially.
		payload[i] = byte(rng.Uint32() & 0x0f)
	}
	for _, tc := range []struct {
		name     string
		encoding string
		body     []byte
	}{
		{"identity", "", payload},
		{"gzip", "gzip", compressGzip(payload)},
		{"zstd", "zstd", compressZstd(payload)},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(size)
			for b.Loop() {
				if _, err := decodeFetchedReader(bytes.NewReader(tc.body), tc.encoding, 25<<20); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
