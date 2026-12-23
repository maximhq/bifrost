package utils

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/maximhq/bifrost/core/network"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/valyala/fasthttp"
	"golang.org/x/net/http/httpproxy"
)

// RedactURLForError reduces a resource URL to the part that is safe to echo back in an
// error: scheme, host, and path. Userinfo, query, and fragment are dropped.
//
// A pre-signed URL carries its credential in the query -- AWS SigV4 puts it in
// X-Amz-Signature, Azure in the SAS `sig` parameter -- and AWS documents pre-signed URLs
// as bearer tokens that "grant access to those who possess them", valid for up to 7 days
// (docs.aws.amazon.com/AmazonS3/latest/userguide/using-presigned-url.html). These errors
// reach the client as a BifrostError and land in logs, so echoing the query hands out
// working access to whoever reads either one.
//
// url.URL.Redacted() is deliberately not used: it masks the password and keeps the query,
// which is the half that actually carries the credential.
func RedactURLForError(resourceURL string) string {
	parsed, err := url.Parse(resourceURL)
	if err != nil || parsed.Host == "" {
		// Nothing safe is identifiable, so nothing is echoed. A useless-but-safe
		// placeholder beats guessing which half of an unparseable string was the secret.
		return "[redacted url]"
	}
	return (&url.URL{Scheme: parsed.Scheme, Host: parsed.Host, Path: parsed.Path}).String()
}

// sanitizeFetchError strips the URL out of the cause as well as the message. net/http
// wraps transport failures in *url.Error, whose Error() prints the request URL verbatim
// apart from the password (net/http's own stripPassword), so a pre-signed signature
// survives into the message even when the caller's format string is already clean.
//
// The Op and the underlying cause are kept: "dial tcp ...: i/o timeout" is where the
// diagnostic value lives, and it names a host at most.
func sanitizeFetchError(err error, redacted string) error {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		cause := urlErr.Err
		// net/http quotes a Location header it cannot parse, credentials included.
		if cause != nil && strings.HasPrefix(cause.Error(), "failed to parse Location header") {
			cause = errors.New("redirect to an invalid URL")
		}
		return &url.Error{Op: urlErr.Op, URL: redacted, Err: cause}
	}
	return err
}

// resourceFetchError marks a resource named by the request that could not be fetched.
// AsBifrostBadRequestError answers it with a 400, because sending the same request again
// cannot help. IsInvalidRequestError does not report it, so a converter that may leave an
// unreachable resource out (an image in a Bedrock tool result) still can.
type resourceFetchError struct{ err error }

func (e *resourceFetchError) Error() string { return e.err.Error() }
func (e *resourceFetchError) Unwrap() error { return e.err }

// errFetchProxyDial marks a tunnel the configured proxy did not open. The proxy is operator
// configuration, so this failure is not reported as the caller's.
var errFetchProxyDial = errors.New("proxy dial failed")

// FetchAndEncodeURL downloads a remote resource (image, document, etc.) and
// returns its base64 encoding plus the response Content-Type. Used by providers
// (Bedrock Converse, Anthropic-on-Vertex) whose upstream surface only accepts
// inline bytes, not remote URLs. Bounded by a 20s timeout and a 25 MiB body cap;
// non-2xx responses error. The provided ctx is honored for cancellation and
// deadlines; pass context.Background() if no request context is available.
//
// SSRF-hardened: only http/https schemes are accepted, and the dialer rejects
// connections to loopback, private, CGNAT, link-local, unique-local, site-local,
// and unspecified addresses (including IPv4 targets smuggled inside IPv6
// transition addresses). The IP check runs at dial time (not just lookup time)
// so DNS rebinding does not bypass it. Redirect targets are subject to the same
// scheme + dial-time IP validation.
//
// Proxy: when ctx carries the serving provider's proxy config
// (schemas.BifrostContextKeyProviderProxyConfig, set by bifrost on every attempt),
// the fetch leaves through that proxy, the same egress as the provider's inference
// traffic. The target host is still refused if it resolves to a non-public address,
// and the tunnel is opened to the checked address rather than the hostname; see
// newFetchClient. With no proxy configured the fetch connects directly, as before.
//
// Errors: a failed fetch is the caller's input, so inside a request converter it becomes a
// 400 (see resourceFetchError). A canceled or expired ctx, a proxy that could not be dialed
// and a timeout behind a proxy are not, and keep the default.
func FetchAndEncodeURL(ctx context.Context, resourceURL string) (mediaType string, encoded string, err error) {
	defer func() {
		if err == nil || ctx.Err() != nil || errors.Is(err, errFetchProxyDial) {
			return
		}
		// Behind a proxy, a timeout does not say whether the proxy or the resource stalled.
		var netErr net.Error
		proxyConfig, _ := ctx.Value(schemas.BifrostContextKeyProviderProxyConfig).(*schemas.ProxyConfig)
		if namesProxy(proxyConfig) && errors.As(err, &netErr) && netErr.Timeout() {
			return
		}
		err = &resourceFetchError{err: err}
	}()

	const maxBytes = maxFetchBytes

	// Every error below names the resource by its redacted form only; see
	// RedactURLForError for why the query and userinfo never make it into a message.
	redacted := RedactURLForError(resourceURL)

	parsed, err := url.Parse(resourceURL)
	if err != nil {
		return "", "", fmt.Errorf("invalid resource URL %q: %w", redacted, sanitizeFetchError(err, redacted))
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return "", "", fmt.Errorf("unsupported URL scheme %q (only http/https allowed)", parsed.Scheme)
	}

	client, err := fetchClientFor(ctx)
	if err != nil {
		return "", "", fmt.Errorf("failed to fetch from %q: %w", redacted, err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, resourceURL, nil)
	if err != nil {
		return "", "", fmt.Errorf("invalid resource URL %q: %w", redacted, sanitizeFetchError(err, redacted))
	}
	req.Header.Set("User-Agent", "bifrost-fetch/1")

	resp, err := DoHTTPRequest(client, req)
	if err != nil {
		if errors.Is(err, fasthttp.ErrBodyTooLarge) {
			return "", "", fmt.Errorf("resource at %q exceeds %d-byte limit", redacted, maxBytes)
		}
		return "", "", fmt.Errorf("failed to fetch from %q: %w", redacted, sanitizeFetchError(err, redacted))
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", "", fmt.Errorf("fetch %q returned non-2xx status %d", redacted, resp.StatusCode)
	}

	// A server may apply a content coding even though the request names none. The
	// caller wants the resource, so the coding is removed as the body is read, with the
	// same size limit on the encoded body and on the decoded resource.
	contentEncoding := resp.Header.Get("Content-Encoding")
	body, err := decodeFetchedReader(resp.Body, contentEncoding, maxBytes)
	if err != nil {
		if errors.Is(err, errFetchedBodyTooLarge) {
			return "", "", fmt.Errorf("resource at %q exceeds %d-byte limit", redacted, maxBytes)
		}
		enc := strings.ToLower(strings.TrimSpace(contentEncoding))
		if enc == "" || enc == "identity" {
			return "", "", fmt.Errorf("failed to read body from %q: %w", redacted, sanitizeFetchError(err, redacted))
		}
		return "", "", fmt.Errorf("failed to decode body from %q: %w", redacted, sanitizeFetchError(err, redacted))
	}

	mediaType = resp.Header.Get("Content-Type")
	if i := strings.Index(mediaType, ";"); i != -1 {
		mediaType = strings.TrimSpace(mediaType[:i])
	}

	return mediaType, base64.StdEncoding.EncodeToString(body), nil
}

// errFetchedBodyTooLarge reports a resource whose decoded form exceeds the fetch limit.
var errFetchedBodyTooLarge = errors.New("decoded resource exceeds the fetch limit")

// maxFetchedContentCodings is the most codings a fetched body may stack. Each layer may
// decode up to the fetch limit, so the work a body can cause grows with the number of layers.
const maxFetchedContentCodings = 4

// limitReader passes through at most limit bytes. The first byte past the limit fails the
// read with errFetchedBodyTooLarge. It holds the encoded body to the same limit as a plain one
// while decoders stream over it, and holds every decoding layer to that limit as well.
type limitReader struct {
	r         io.Reader
	remaining int64
	exceeded  bool
}

func (w *limitReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if w.remaining <= 0 {
		// The limit is reached: one more byte means the body is over it.
		var probe [1]byte
		n, err := w.r.Read(probe[:])
		if n > 0 {
			w.exceeded = true
			return 0, errFetchedBodyTooLarge
		}
		return 0, err
	}
	if int64(len(p)) > w.remaining {
		p = p[:w.remaining]
	}
	n, err := w.r.Read(p)
	w.remaining -= int64(n)
	return n, err
}

// decodeFetchedReader reads the body from r, removes the content codings named by
// contentEncoding (last applied first) and returns the resource itself. The decoders are
// stacked over r, so the body is decoded as it is read rather than buffered encoded first.
//
// The limit applies to every layer, as errFetchedBodyTooLarge: the encoded body read from r
// may not exceed maxBytes, and neither may the output of any decoder, so a layer that expands
// into another one cannot make the work exceed the limit. At most maxFetchedContentCodings
// codings may be stacked. It accepts the codings
// CheckAndDecodeBody does (gzip, deflate, br, zstd); an unsupported coding is an error
// rather than a body returned still encoded.
func decodeFetchedReader(r io.Reader, contentEncoding string, maxBytes int64) ([]byte, error) {
	wire := &limitReader{r: r, remaining: maxBytes}
	readBounded := func(src io.Reader) ([]byte, error) {
		decoded, err := io.ReadAll(io.LimitReader(src, maxBytes+1))
		if wire.exceeded {
			return nil, errFetchedBodyTooLarge
		}
		if err != nil {
			return nil, err
		}
		if int64(len(decoded)) > maxBytes {
			return nil, errFetchedBodyTooLarge
		}
		return decoded, nil
	}

	contentEncoding = strings.ToLower(strings.TrimSpace(contentEncoding))
	if contentEncoding == "" || contentEncoding == "identity" {
		return readBounded(wire)
	}

	// Every coding is checked before any byte is read: an unsupported coding is refused
	// whether or not the body is empty.
	encodings := strings.Split(contentEncoding, ",")
	if len(encodings) > maxFetchedContentCodings {
		return nil, fmt.Errorf("too many content codings: %d, at most %d", len(encodings), maxFetchedContentCodings)
	}
	for i := range encodings {
		encodings[i] = strings.TrimSpace(encodings[i])
		switch encodings[i] {
		case "", "identity", "gzip", "x-gzip", "deflate", "br", "zstd":
		default:
			return nil, fmt.Errorf("unsupported Content-Encoding %q", encodings[i])
		}
	}

	// An empty body under a known coding is the empty resource. The gzip and deflate
	// readers fail on zero bytes, so the first byte is peeked before any decoder is built.
	buffered := bufio.NewReader(wire)
	if _, err := buffered.Peek(1); err != nil {
		if wire.exceeded {
			return nil, errFetchedBodyTooLarge
		}
		if errors.Is(err, io.EOF) {
			return []byte{}, nil
		}
		return nil, err
	}

	var top io.Reader = buffered
	for i := len(encodings) - 1; i >= 0; i-- {
		encoding := encodings[i]
		switch encoding {
		case "", "identity":
			continue
		case "gzip", "x-gzip":
			gz, err := AcquireGzipReader(top)
			if err != nil {
				ReleaseGzipReader(gz)
				return nil, decodeError(wire, buffered, encoding, err)
			}
			defer ReleaseGzipReader(gz)
			top = &limitReader{r: gz, remaining: maxBytes}
		case "deflate":
			fr, err := AcquireFlateReader(top)
			if err != nil {
				ReleaseFlateReader(fr)
				return nil, decodeError(wire, buffered, encoding, err)
			}
			defer ReleaseFlateReader(fr)
			top = &limitReader{r: fr, remaining: maxBytes}
		case "br":
			br := AcquireBrotliReader(top)
			defer ReleaseBrotliReader(br)
			top = &limitReader{r: br, remaining: maxBytes}
		case "zstd":
			dec, err := AcquireZstdDecoder(top)
			if err != nil {
				ReleaseZstdDecoder(dec)
				return nil, decodeError(wire, buffered, encoding, err)
			}
			defer ReleaseZstdDecoder(dec)
			top = &limitReader{r: dec, remaining: maxBytes}
		}
	}

	body, err := readBounded(top)
	if err != nil {
		if errors.Is(err, errFetchedBodyTooLarge) {
			return nil, err
		}
		return nil, decodeError(wire, buffered, contentEncoding, err)
	}
	// A decoder may stop before the end of the body (deflate ends at its final block).
	// The rest is still read, so an encoded body over the limit is refused as before.
	if _, err := io.Copy(io.Discard, buffered); err != nil {
		if wire.exceeded {
			return nil, errFetchedBodyTooLarge
		}
		return nil, fmt.Errorf("decode %s: %w", contentEncoding, err)
	}
	return body, nil
}

// decodeError reports a decode failure, unless the encoded body is over the limit. The
// rest of the body is read first (at most the limit), so an oversized body is refused as
// too large whichever error the decoder hit first, as it was when the whole body was
// read before decoding.
func decodeError(wire *limitReader, rest io.Reader, encoding string, err error) error {
	if !wire.exceeded {
		_, _ = io.Copy(io.Discard, rest)
	}
	if wire.exceeded {
		return errFetchedBodyTooLarge
	}
	return fmt.Errorf("decode %s: %w", encoding, err)
}

// decodeFetchedBody removes the content codings named by contentEncoding from an
// already-read body; see decodeFetchedReader.
func decodeFetchedBody(body []byte, contentEncoding string, maxBytes int64) ([]byte, error) {
	return decodeFetchedReader(bytes.NewReader(body), contentEncoding, maxBytes)
}

// maxFetchBytes caps a fetched resource at 25 MiB.
const maxFetchBytes int64 = 25 * 1024 * 1024

// proxyEnvVars are the variables golang.org/x/net/http/httpproxy reads.
var proxyEnvVars = []string{"HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy", "NO_PROXY", "no_proxy", "REQUEST_METHOD"}

// fetchClients holds one http.Client per distinct proxy, so connections are pooled
// across fetches instead of a fresh transport being built per call. Keyed by
// fetchClientKeyFor; the set is bounded by the number of distinct proxy configs.
var fetchClients sync.Map // fetchClientKey -> *http.Client

// fetchClientFor returns the client for the proxy config carried on ctx, or the
// direct client when there is none.
func fetchClientFor(ctx context.Context) (*http.Client, error) {
	proxyConfig, _ := ctx.Value(schemas.BifrostContextKeyProviderProxyConfig).(*schemas.ProxyConfig)
	key := fetchClientKeyFor(proxyConfig)
	if cached, ok := fetchClients.Load(key); ok {
		return cached.(*http.Client), nil
	}
	actual, _ := fetchClients.LoadOrStore(key, newFetchClient(proxyConfig))
	return actual.(*http.Client), nil
}

// newFetchClient builds the SSRF-hardened fetch client on fasthttp, with the proxy
// from the same ConfigureProxy the provider's inference clients use.
//
// Direct connections, including targets the proxy is told to skip (errBypassProxy),
// go through network.SSRFSafeDialContext, which checks the resolved target on every
// dial. Once a request is proxied the dial goes to the proxy, which is operator
// configuration and may well be on a private address, so it is not checked. The
// target is resolved and checked first (fetchResolveTarget), and the proxy is asked
// for a tunnel to one of the checked addresses, never the hostname: the proxy cannot
// resolve the name to somewhere else after the check. Redirect hops dial again and
// are checked the same way. The bypass decision (no_proxy, NO_PROXY) is still made on
// the hostname, before the address is pinned.
// proxyBypassFunc reports whether a fetch to host:port skips proxyConfig's proxy, the
// way ConfigureProxy's dialer decides it: a no_proxy match, or for the environment
// proxy, NO_PROXY or no variable set for the port's scheme (443 is https, anything else
// http, as envProxyDialFunc chooses).
func proxyBypassFunc(proxyConfig *schemas.ProxyConfig) func(host, port string) bool {
	noProxy := proxyConfig.NoProxy
	var envProxy func(*url.URL) (*url.URL, error)
	if proxyConfig.Type == schemas.EnvProxy {
		envProxy = httpproxy.FromEnvironment().ProxyFunc()
	}
	return func(host, port string) bool {
		if noProxy != "" && network.MatchesNoProxy(host, noProxy) {
			return true
		}
		if envProxy == nil {
			return false
		}
		scheme := "http"
		if port == "443" {
			scheme = "https"
		}
		proxyURL, err := envProxy(&url.URL{Scheme: scheme, Host: net.JoinHostPort(host, port)})
		return err == nil && proxyURL == nil
	}
}

// fetchResolveTarget resolves and checks a proxied fetch target. A variable so tests
// can stand in for DNS.
var fetchResolveTarget = network.ResolvePublicTarget

func newFetchClient(proxyConfig *schemas.ProxyConfig) *http.Client {
	ssrfDial := network.SSRFSafeDialContext(10 * time.Second)
	direct := func(addr string) (net.Conn, error) {
		return ssrfDial(context.Background(), "tcp", addr)
	}
	client := &fasthttp.Client{
		ReadTimeout:              20 * time.Second,
		WriteTimeout:             20 * time.Second,
		MaxIdleConnDuration:      30 * time.Second,
		MaxResponseBodySize:      int(maxFetchBytes) + 1,
		NoDefaultUserAgentHeader: true,
	}
	proxied := false
	if namesProxy(proxyConfig) {
		client = ConfigureProxy(client, proxyConfig, getLogger())
		if proxyDial := client.Dial; proxyDial != nil {
			proxied = true
			bypass := proxyBypassFunc(proxyConfig)
			client.Dial = func(addr string) (net.Conn, error) {
				host, port, err := net.SplitHostPort(addr)
				if err != nil {
					return nil, err
				}
				if bypass(host, port) {
					return direct(addr)
				}
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				ips, err := fetchResolveTarget(ctx, host)
				if err != nil {
					return nil, err
				}
				var lastErr error
				for _, ip := range ips {
					pinned := net.JoinHostPort(ip.String(), port)
					conn, err := proxyDial(pinned)
					if errors.Is(err, errBypassProxy) {
						// no_proxy names the address (a CIDR entry): connect directly,
						// still through the SSRF dialer.
						conn, err = direct(pinned)
					} else if err != nil {
						err = fmt.Errorf("%w: %w", errFetchProxyDial, err)
					}
					if err == nil {
						return conn, nil
					}
					lastErr = err
				}
				return nil, lastErr
			}
		}
	}
	if !proxied {
		client.Dial = direct
	}
	client.Transport = NewContextTransport()

	return &http.Client{
		Timeout:   20 * time.Second,
		Transport: &fasthttpRoundTripper{client: client},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
				return fmt.Errorf("blocked redirect to unsupported scheme %q", req.URL.Scheme)
			}
			if len(via) >= 10 {
				return fmt.Errorf("stopped after 10 redirects")
			}
			return nil
		},
	}
}

// fetchClientKey is the set of resolved values that change which client a fetch needs.
// It is a comparable struct used directly as the cache key: the values already live in
// memory on the provider's ProxyConfig, so keying by them exposes nothing new, and no
// hashing is needed. Everything that NetHTTPProxy treats as "no proxy" maps to the
// zero key.
type fetchClientKey struct {
	proxyType schemas.ProxyType
	url       string
	username  string
	password  string
	caCertPEM string
	noProxy   string
	// skipTLSVerify is an inherited global skip_tls_verify; it changes the client's TLS.
	skipTLSVerify bool
	// env holds the proxy variables for type "environment": EnvProxyFunc reads them
	// when the client is built, so the values it read are part of which client this is.
	env string
}

func fetchClientKeyFor(proxyConfig *schemas.ProxyConfig) fetchClientKey {
	if proxyConfig == nil || proxyConfig.Type == "" || proxyConfig.Type == schemas.NoProxy {
		return fetchClientKey{}
	}
	key := fetchClientKey{
		proxyType:     proxyConfig.Type,
		url:           proxyConfig.URL.GetValue(),
		username:      proxyConfig.Username.GetValue(),
		password:      proxyConfig.Password.GetValue(),
		caCertPEM:     proxyConfig.CACertPEM.GetValue(),
		noProxy:       proxyConfig.NoProxy,
		skipTLSVerify: proxyConfig.SkipTLSVerify,
	}
	if proxyConfig.Type == schemas.EnvProxy {
		var env strings.Builder
		for _, name := range proxyEnvVars {
			env.WriteString(os.Getenv(name))
			env.WriteByte(0)
		}
		key.env = env.String()
	}
	return key
}
