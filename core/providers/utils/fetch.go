package utils

import (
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
	"golang.org/x/sync/semaphore"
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
		return &url.Error{Op: urlErr.Op, URL: redacted, Err: urlErr.Err}
	}
	return err
}

// remoteFileSizeLimitError identifies a download rejected by the serving provider's cap.
type remoteFileSizeLimitError struct {
	redactedURL string
	maxBytes    int64
}

func (e *remoteFileSizeLimitError) Error() string {
	return fmt.Sprintf("resource at %q exceeds %d-byte limit", e.redactedURL, e.maxBytes)
}

// All providers in the process share one budget for downloads being buffered
// and encoded. Each reserves its configured maximum before reading the body.
// A 1 MiB minimum also bounds the number of active encoders for tiny limits.
var remoteFileDownloads = semaphore.NewWeighted(schemas.MaxRemoteFileSizeBytesUpperBound)

// remoteFileReservationKey records the acquired byte count on the fasthttp
// request so its worker can transfer or release it once the body read finishes.
type remoteFileReservationKey struct{}

// remoteFileDownloadBody owns the successful response's bytes and reservation
// until the caller closes the body after encoding.
type remoteFileDownloadBody struct {
	mu     sync.Mutex
	reader bytes.Reader
	weight int64
}

// Read keeps the raw buffer reserved until the copy finishes.
func (b *remoteFileDownloadBody) Read(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.reader.Read(p)
}

// Close drops the buffered bytes and returns their reservation once.
func (b *remoteFileDownloadBody) Close() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.weight != 0 {
		b.reader.Reset(nil)
		remoteFileDownloads.Release(b.weight)
		b.weight = 0
	}
	return nil
}

// FetchAndEncodeURL downloads a remote resource (image, document, etc.) and
// returns its base64 encoding plus the response Content-Type. Used by providers
// (Bedrock Converse, Anthropic-on-Vertex) whose upstream surface only accepts
// inline bytes, not remote URLs. Bounded by a 20s timeout and a per-provider body
// cap (25 MiB by default, network_config.max_remote_file_size_bytes to override).
// The cap applies to the final successful response. The client follows redirects
// and reports other non-2xx statuses. The provided ctx is honored for cancellation and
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
func FetchAndEncodeURL(ctx context.Context, resourceURL string) (mediaType string, encoded string, err error) {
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

	client, maxBytes, err := fetchClientFor(ctx)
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
			return "", "", &remoteFileSizeLimitError{redactedURL: redacted, maxBytes: maxBytes}
		}
		return "", "", fmt.Errorf("failed to fetch from %q: %w", redacted, sanitizeFetchError(err, redacted))
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", "", fmt.Errorf("fetch %q returned non-2xx status %d", redacted, resp.StatusCode)
	}

	if resp.ContentLength > maxBytes {
		return "", "", &remoteFileSizeLimitError{redactedURL: redacted, maxBytes: maxBytes}
	}
	// The buffered transport supplies the actual length even for chunked bodies.
	// Encode straight into the returned string's backing storage.
	var output strings.Builder
	if resp.ContentLength > 0 {
		output.Grow(base64.StdEncoding.EncodedLen(int(resp.ContentLength)))
	}
	encoder := base64.NewEncoder(base64.StdEncoding, &output)
	n, err := io.Copy(encoder, io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return "", "", fmt.Errorf("failed to read body from %q: %w", redacted, sanitizeFetchError(err, redacted))
	}
	if n > maxBytes {
		return "", "", &remoteFileSizeLimitError{redactedURL: redacted, maxBytes: maxBytes}
	}
	if err := encoder.Close(); err != nil {
		return "", "", fmt.Errorf("failed to encode body from %q: %w", redacted, err)
	}

	mediaType = resp.Header.Get("Content-Type")
	if i := strings.Index(mediaType, ";"); i != -1 {
		mediaType = strings.TrimSpace(mediaType[:i])
	}

	return mediaType, output.String(), nil
}

// proxyEnvVars are the variables golang.org/x/net/http/httpproxy reads.
var proxyEnvVars = []string{"HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy", "NO_PROXY", "no_proxy", "REQUEST_METHOD"}

const maxCachedFetchClients = 128

// fetchClientCache keeps the clients and their FIFO index together. Standalone
// core cannot import framework/livestore. Each slot holds one live cache key.
type fetchClientCache struct {
	byKey sync.Map // fetchClientKey -> *http.Client
	mu    sync.Mutex
	keys  [maxCachedFetchClients]fetchClientKey
	next  int
}

var fetchClients fetchClientCache

// fetchClientFor returns the client for the proxy config carried on ctx, or the
// direct client when there is none, together with the same resolved limit used
// to build it. A caller never resolves the client and reader bounds separately.
func fetchClientFor(ctx context.Context) (*http.Client, int64, error) {
	limit, _ := ctx.Value(schemas.BifrostContextKeyMaxRemoteFileSizeBytes).(int64)
	config := schemas.NetworkConfig{MaxRemoteFileSizeBytes: limit}
	if err := config.ValidateRemoteFileSizeLimit(); err != nil {
		return nil, 0, err
	}
	maxBytes := config.RemoteFileSizeLimit()
	proxyConfig, _ := ctx.Value(schemas.BifrostContextKeyProviderProxyConfig).(*schemas.ProxyConfig)
	key := fetchClientKeyFor(proxyConfig)
	key.maxBytes = maxBytes
	if cached, ok := fetchClients.byKey.Load(key); ok {
		return cached.(*http.Client), maxBytes, nil
	}
	fetchClients.mu.Lock()
	defer fetchClients.mu.Unlock()
	if cached, ok := fetchClients.byKey.Load(key); ok {
		return cached.(*http.Client), maxBytes, nil
	}

	client := newFetchClient(proxyConfig, maxBytes)
	index := fetchClients.next
	if oldest := fetchClients.keys[index]; oldest.maxBytes != 0 {
		// Requests already holding this client can finish with its original limit.
		fetchClients.byKey.Delete(oldest)
	}
	fetchClients.keys[index] = key
	fetchClients.next = (index + 1) % maxCachedFetchClients
	fetchClients.byKey.Store(key, client)
	return client, maxBytes, nil
}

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
func newFetchClient(proxyConfig *schemas.ProxyConfig, maxBytes int64) *http.Client {
	ssrfDial := network.SSRFSafeDialContext(10 * time.Second)
	direct := func(addr string) (net.Conn, error) {
		return ssrfDial(context.Background(), "tcp", addr)
	}
	client := &fasthttp.Client{
		ReadTimeout:              20 * time.Second,
		WriteTimeout:             20 * time.Second,
		MaxIdleConnDuration:      30 * time.Second,
		MaxResponseBodySize:      int(maxBytes) + 1,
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
	client.Transport = &contextTransport{remoteFileLimit: maxBytes}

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
// serialization is needed. Direct fetches have a zero proxy portion; maxBytes is
// always populated with the effective limit before cache lookup.
type fetchClientKey struct {
	maxBytes  int64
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
