// Package network provides centralized HTTP client management with proxy support.
// It allows runtime proxy configuration updates that propagate to all HTTP clients.
package network

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/valyala/fasthttp"
	"golang.org/x/net/idna"
	xproxy "golang.org/x/net/proxy"
)

// ClientPurpose defines the intended use of an HTTP client for proxy filtering
type ClientPurpose string

const (
	// ClientPurposeSCIM is used for SCIM/OAuth provider requests
	ClientPurposeSCIM ClientPurpose = "scim"
	// ClientPurposeInference is used for LLM inference requests
	ClientPurposeInference ClientPurpose = "inference"
	// ClientPurposeAPI is used for general API requests (guardrails, etc.)
	ClientPurposeAPI ClientPurpose = "api"
)

// DefaultClientConfig holds default timeout values for HTTP clients
var DefaultClientConfig = struct {
	ReadTimeout         time.Duration
	WriteTimeout        time.Duration
	MaxIdleConnDuration time.Duration
	MaxConnDuration     time.Duration
	MaxConnsPerHost     int
}{
	ReadTimeout:         60 * time.Second,
	WriteTimeout:        60 * time.Second,
	MaxIdleConnDuration: 30 * time.Second,
	MaxConnDuration:     300 * time.Second,
	MaxConnsPerHost:     200,
}

// GlobalProxyType represents the type of global proxy
type GlobalProxyType string

const (
	GlobalProxyTypeHTTP   GlobalProxyType = "http"
	GlobalProxyTypeSOCKS5 GlobalProxyType = "socks5"
	GlobalProxyTypeTCP    GlobalProxyType = "tcp"
)

// GlobalProxyConfig represents the global proxy configuration
type GlobalProxyConfig struct {
	Enabled       bool            `json:"enabled"`
	Type          GlobalProxyType `json:"type"`                      // "http", "socks5", "tcp"
	URL           string          `json:"url"`                       // Proxy URL (e.g., http://proxy.example.com:8080)
	Username      string          `json:"username,omitempty"`        // Optional authentication username
	Password      string          `json:"password,omitempty"`        // Optional authentication password
	NoProxy       string          `json:"no_proxy,omitempty"`        // Comma-separated list of hosts to bypass proxy
	Timeout       int             `json:"timeout,omitempty"`         // Connection timeout in seconds
	SkipTLSVerify bool            `json:"skip_tls_verify,omitempty"` // Skip verifying the certificate of an https:// proxy itself (never the targets)
	// CACertPEM is the proxy's CA: trusted for the TLS hop to an https:// proxy and for
	// TLS through a TLS-inspecting proxy, on top of the system roots.
	CACertPEM string `json:"ca_cert_pem,omitempty"`
	// Entity enablement flags
	EnableForSCIM      bool   `json:"enable_for_scim"`      // Enable proxy for SCIM requests (enterprise only)
	EnableForInference bool   `json:"enable_for_inference"` // Enable proxy for inference requests
	EnableForAPI       bool   `json:"enable_for_api"`       // Enable proxy for API requests
	noProxyNormalized  string // NoProxy as normalizeNoProxyList gives it, set by installedProxyConfig
	noProxyReady       bool   // noProxyNormalized is set
}

// HTTPClientFactory manages HTTP clients with centralized proxy configuration.
// It supports both fasthttp and standard net/http clients with purpose-based
// proxy enablement (SCIM, Inference, API).
//
// Clients handed out are live: GetFasthttpClient, GetHTTPClient, HTTPClientWithTLS
// and PolicyTransport return the same object for the life of the factory, and every
// request made through it runs on an inner client built for the proxy config current
// at that moment. UpdateProxyConfig therefore reaches every caller, including ones
// that stored the client when they were created, without anyone rebuilding anything.
type HTTPClientFactory struct {
	mu          sync.RWMutex
	proxyConfig *GlobalProxyConfig
	// proxyRoots is the system pool plus proxyConfig.CACertPEM, nil when there is no CA
	// (the system roots). Built once per proxy config, not per dial.
	proxyRoots *x509.CertPool

	// Live clients returned to callers, one per key. Never replaced.
	liveFasthttp map[ClientPurpose]*fasthttp.Client
	liveHTTP     map[httpClientKey]*http.Client

	// Inner clients built for the current proxy config, lazily. UpdateProxyConfig
	// drops them so the next request builds new ones.
	fasthttpClients map[fasthttpClientKey]*fasthttp.Client
	httpClients     map[httpClientKey]*http.Client

	// Fasthttp read/write buffer sizes. Zero unless a caller opts in via
	// WithFasthttpBufferSizes; when set, applied to the SCIM client only
	// (see createFasthttpClient).
	readBufferSize  int
	writeBufferSize int

	logger schemas.Logger
}

// FactoryOption customizes an HTTPClientFactory at construction time.
type FactoryOption func(*HTTPClientFactory)

// WithFasthttpBufferSizes overrides the fasthttp read/write buffer sizes used for
// created clients. Non-positive values leave the corresponding field at zero, which
// selects fasthttp's default buffer size.
func WithFasthttpBufferSizes(read, write int) FactoryOption {
	return func(f *HTTPClientFactory) {
		if read > 0 {
			f.readBufferSize = read
		}
		if write > 0 {
			f.writeBufferSize = write
		}
	}
}

// NewHTTPClientFactory creates a new HTTP client factory with the given proxy configuration.
// Pass nil for proxyConfig if proxy is not yet configured.
func NewHTTPClientFactory(proxyConfig *GlobalProxyConfig, logger schemas.Logger, opts ...FactoryOption) *HTTPClientFactory {
	f := &HTTPClientFactory{
		proxyConfig:     installedProxyConfig(proxyConfig),
		proxyRoots:      proxyRootPool(proxyConfig, logger),
		liveFasthttp:    make(map[ClientPurpose]*fasthttp.Client, 3),
		liveHTTP:        make(map[httpClientKey]*http.Client, 3),
		fasthttpClients: make(map[fasthttpClientKey]*fasthttp.Client, 3),
		httpClients:     make(map[httpClientKey]*http.Client, 3),
		logger:          logger,
	}
	for _, opt := range opts {
		opt(f)
	}
	return f
}

// UpdateProxyConfig updates the proxy configuration. The next request through any
// client this factory handed out runs on a new inner client built for it; idle
// connections of the old inner clients are closed. This is thread-safe and can be
// called at runtime.
func (f *HTTPClientFactory) UpdateProxyConfig(config *GlobalProxyConfig) {
	f.mu.Lock()
	oldFasthttp := f.fasthttpClients
	oldHTTP := f.httpClients
	f.proxyConfig = installedProxyConfig(config)
	f.proxyRoots = proxyRootPool(config, f.logger)
	f.fasthttpClients = make(map[fasthttpClientKey]*fasthttp.Client, 3)
	f.httpClients = make(map[httpClientKey]*http.Client, 3)
	f.mu.Unlock()

	// In-flight requests keep their connections; only idle ones go, so a request
	// that starts after the update can never reuse a connection to the old proxy.
	for _, client := range oldFasthttp {
		client.CloseIdleConnections()
	}
	for _, client := range oldHTTP {
		client.CloseIdleConnections()
	}
}

// ApplyOptions applies opts to a factory that already exists, for a caller that shares a
// factory it did not build (enterprise adds its SCIM buffer sizes to the one the config
// loader built). Inner clients are rebuilt with the new settings on their next request;
// live clients handed out earlier pick them up.
func (f *HTTPClientFactory) ApplyOptions(opts ...FactoryOption) {
	f.mu.Lock()
	for _, opt := range opts {
		opt(f)
	}
	oldFasthttp := f.fasthttpClients
	oldHTTP := f.httpClients
	f.fasthttpClients = make(map[fasthttpClientKey]*fasthttp.Client, 3)
	f.httpClients = make(map[httpClientKey]*http.Client, 3)
	f.mu.Unlock()
	for _, client := range oldFasthttp {
		client.CloseIdleConnections()
	}
	for _, client := range oldHTTP {
		client.CloseIdleConnections()
	}
}

// GetProxyConfig returns the current proxy configuration (thread-safe read): the
// factory's installed copy of the config it was given (see installedProxyConfig).
func (f *HTTPClientFactory) GetProxyConfig() *GlobalProxyConfig {
	f.mu.RLock()
	defer f.mu.RUnlock()
	return f.proxyConfig
}

// isProxyEnabledForPurpose checks if proxy should be used for the given purpose
func (f *HTTPClientFactory) isProxyEnabledForPurpose(purpose ClientPurpose) bool {
	if f.proxyConfig == nil || !f.proxyConfig.Enabled {
		return false
	}

	switch purpose {
	case ClientPurposeSCIM:
		return f.proxyConfig.EnableForSCIM
	case ClientPurposeInference:
		return f.proxyConfig.EnableForInference
	case ClientPurposeAPI:
		return f.proxyConfig.EnableForAPI
	default:
		return false
	}
}

// shouldBypassProxy checks if a host matches a noProxy pattern
// Supported patterns:
//   - "*" matches all hosts
//   - ".example.com" matches example.com and all subdomains
//   - "*.example.com" matches subdomains of example.com only
//   - exact host match
func shouldBypassProxy(host, pattern string) bool {
	return bypassNormalized(normalizeRouteHost(strings.TrimSpace(host)), normalizeNoProxyPattern(strings.TrimSpace(pattern)))
}

// bypassNormalized is shouldBypassProxy for a host and a pattern that are already
// normalized (normalizeRouteHost, normalizeNoProxyPattern). O(len(host)), no allocation.
func bypassNormalized(host, pattern string) bool {

	if pattern == "*" {
		return true
	}
	if pattern == host {
		return true
	}
	// .example.com matches example.com and *.example.com
	if strings.HasPrefix(pattern, ".") {
		suffix := pattern[1:] // remove leading dot
		return host == suffix || strings.HasSuffix(host, pattern)
	}
	// *.example.com matches subdomains only
	if strings.HasPrefix(pattern, "*.") {
		suffix := pattern[1:] // keep the dot, e.g., ".example.com"
		return strings.HasSuffix(host, suffix)
	}
	return false
}

// httpClientKey identifies one kind of net/http client the factory builds.
type httpClientKey struct {
	purpose ClientPurpose
	tls     *tls.Config // HTTPClientWithTLS: the caller's TLS settings
	policy  *DialPolicy // PolicyTransport: which targets may be reached
	compat  bool        // CompatTransport: environment proxy when the global one is off
}

// GetFasthttpClient returns the live fasthttp client for purpose. The same client is
// returned on every call; each request runs on an inner client configured with the
// current proxy settings for purpose (see HTTPClientFactory).
func (f *HTTPClientFactory) GetFasthttpClient(purpose ClientPurpose) *fasthttp.Client {
	f.mu.RLock()
	client, ok := f.liveFasthttp[purpose]
	f.mu.RUnlock()
	if ok {
		return client
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	if client, ok := f.liveFasthttp[purpose]; ok {
		return client
	}
	// The outer client carries the pool settings callers may inspect, but every
	// request is handed to the inner client by liveFasthttpTransport.
	client = f.newFasthttpBaseClient(purpose)
	client.Transport = &liveFasthttpTransport{factory: f, purpose: purpose}
	f.liveFasthttp[purpose] = client
	return client
}

// IsLiveFasthttpClient reports whether client was handed out by GetFasthttpClient. Its
// Transport forwards every request to the factory's inner client, so replacing the
// transport or the dialer would take the request (for every holder of the shared
// client) off the factory's proxy.
func IsLiveFasthttpClient(client *fasthttp.Client) bool {
	if client == nil {
		return false
	}
	_, ok := client.Transport.(*liveFasthttpTransport)
	return ok
}

// fasthttpClientKey identifies an inner fasthttp client. rawPath selects the variant
// that sends the request path exactly as written; fasthttp applies that setting from
// the client that sends the request, so it cannot be a per-request choice.
type fasthttpClientKey struct {
	purpose ClientPurpose
	rawPath bool
}

// currentFasthttpClient returns the inner fasthttp client for the current proxy config.
func (f *HTTPClientFactory) currentFasthttpClient(purpose ClientPurpose) *fasthttp.Client {
	return f.currentFasthttpClientFor(fasthttpClientKey{purpose: purpose})
}

// currentFasthttpClientFor returns the inner fasthttp client for key, building it on first use.
func (f *HTTPClientFactory) currentFasthttpClientFor(key fasthttpClientKey) *fasthttp.Client {
	f.mu.RLock()
	client, ok := f.fasthttpClients[key]
	f.mu.RUnlock()
	if ok {
		return client
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	if client, ok := f.fasthttpClients[key]; ok {
		return client
	}
	client = f.createFasthttpClient(key.purpose)
	client.DisablePathNormalizing = key.rawPath
	f.fasthttpClients[key] = client
	return client
}

// liveFasthttpTransport hands each request to the factory's current inner client.
// fasthttp keeps DoTimeout/DoDeadline deadlines on the request itself, so they reach
// the inner client unchanged. It never asks the outer client to retry: the inner
// client already applies its own retry policy.
type liveFasthttpTransport struct {
	factory *HTTPClientFactory
	purpose ClientPurpose
}

// RoundTrip sends req on the factory's current inner client. An internationalized host
// in req's URI is first written in its ASCII form (asciiDialAddr), as net/http sends it:
// fasthttp sends the host as written, in the Host header, the dial address and the TLS
// server name, and none of them can carry a non-ASCII name. An ASCII host is left as is.
func (t *liveFasthttpTransport) RoundTrip(outer *fasthttp.HostClient, req *fasthttp.Request, resp *fasthttp.Response) (bool, error) {
	if host := req.URI().Host(); !isASCII(host) {
		req.URI().SetHost(asciiDialAddr(string(host)))
	}
	// A caller that set DisablePathNormalizing on a copy of the live client wants
	// escaped path segments such as %2F kept; the inner client sending the request
	// must carry the same setting or fasthttp resets it to the inner client's value.
	key := fasthttpClientKey{purpose: t.purpose, rawPath: outer != nil && outer.DisablePathNormalizing}
	return false, t.factory.currentFasthttpClientFor(key).Do(req, resp)
}

// GetHTTPClient returns the live net/http client for purpose. The same client is
// returned on every call; each request runs on an inner client configured with the
// current proxy settings for purpose (see HTTPClientFactory).
//
// The client is shared by every caller for purpose: set per-request limits through
// the request context, never by changing the client's fields.
func (f *HTTPClientFactory) GetHTTPClient(purpose ClientPurpose) *http.Client {
	return f.liveHTTPClient(httpClientKey{purpose: purpose})
}

// HTTPClientWithTLS returns a live net/http client for purpose that uses tlsConfig
// for TLS to the target, for callers that bring their own CA or client certificate.
// Proxy settings follow purpose like GetHTTPClient. The global proxy CA is added to
// tlsConfig's roots; the global skip_tls_verify covers only the hop to an https://
// proxy, never the target. The factory keeps one client per tlsConfig pointer, so pass
// the same *tls.Config for the life of the caller rather than a new one per request.
func (f *HTTPClientFactory) HTTPClientWithTLS(purpose ClientPurpose, tlsConfig *tls.Config) *http.Client {
	return f.liveHTTPClient(httpClientKey{purpose: purpose, tls: tlsConfig})
}

// DialPolicy decides which targets a client may reach, for callers that fetch
// user-controlled URLs (webhooks, skills, plugin downloads). Build one with SSRFPolicy
// or NewDialPolicy, once per caller: the factory keeps one transport per policy pointer.
type DialPolicy struct {
	dial          func(ctx context.Context, netw, addr string) (net.Conn, error)
	resolveTarget func(ctx context.Context, host string) ([]net.IP, error)
}

// NewDialPolicy returns a policy that connects directly with dial, and judges the
// target host of every proxied hop with resolveTarget, which returns the addresses
// it checked or an error to refuse the target.
func NewDialPolicy(dial func(ctx context.Context, netw, addr string) (net.Conn, error), resolveTarget func(ctx context.Context, host string) ([]net.IP, error)) *DialPolicy {
	return &DialPolicy{dial: dial, resolveTarget: resolveTarget}
}

// DialContext connects under the policy, tunneling to a validated IP when a
// proxy is configured. The proxy never resolves the destination itself.
func (p *DialPolicy) DialContext(ctx context.Context, netw, addr string, proxyURL *url.URL) (net.Conn, error) {
	if proxyURL == nil {
		return p.dial(ctx, netw, addr)
	}
	if factory := defaultFactory.Load(); factory != nil {
		factory.mu.RLock()
		configuredURL := factory.proxyURLForPurpose(ClientPurposeAPI)
		if configuredURL != nil && configuredURL.String() == proxyURL.String() {
			config := *factory.proxyConfig
			roots := factory.proxyRoots
			factory.mu.RUnlock()
			return policyProxyDial(p, proxyURL, &config, config.proxyTLS(roots))(ctx, netw, addr)
		}
		factory.mu.RUnlock()
	}
	return policyProxyDial(p, proxyURL, &GlobalProxyConfig{}, nil)(ctx, netw, addr)
}

// SSRFPolicy is the standard policy for user-controlled URLs: public targets only,
// plus the hosts in allow (nil permits none). Direct connections go through
// SSRFSafeDialContextWithAllowlist, which checks every resolved address at dial time;
// dial time is bounded by the request context.
func SSRFPolicy(allow *Allowlist) *DialPolicy {
	return SSRFPolicyWithDialTimeout(0, allow)
}

// SSRFPolicyWithDialTimeout is SSRFPolicy with each direct dial also bounded by
// dialTimeout (0 leaves it to the request context).
func SSRFPolicyWithDialTimeout(dialTimeout time.Duration, allow *Allowlist) *DialPolicy {
	return NewDialPolicy(SSRFSafeDialContextWithAllowlist(dialTimeout, allow), publicTargetCheck(net.DefaultResolver, allow))
}

// PolicyTransport returns a live RoundTripper that honours the global proxy for purpose
// while enforcing policy. Direct connections, including no_proxy matches, use the
// policy's dialer. A proxied connection is a tunnel opened to an address the policy
// checked (see policyProxyDial), so the proxy never resolves the target itself. Each
// redirect hop dials again and is judged the same way. The caller keeps its own
// http.Client for timeouts and redirect rules: the transport adds no timeout of its
// own and requires TLS 1.2 or later.
func (f *HTTPClientFactory) PolicyTransport(purpose ClientPurpose, policy *DialPolicy) http.RoundTripper {
	return f.liveHTTPClient(httpClientKey{purpose: purpose, policy: policy}).Transport
}

// CompatTransport returns a live RoundTripper for purpose that uses the global proxy
// when it is enabled for purpose and otherwise behaves like http.DefaultTransport,
// proxying from HTTP_PROXY / HTTPS_PROXY / NO_PROXY. It is for call sites that used
// http.DefaultTransport, so turning the global proxy on reaches them without taking
// away the environment proxy they relied on. It adds no timeout of its own.
func (f *HTTPClientFactory) CompatTransport(purpose ClientPurpose) http.RoundTripper {
	return f.liveHTTPClient(httpClientKey{purpose: purpose, compat: true}).Transport
}

// compatProxy is the proxy decision of CompatTransport for one request: the global
// proxy for purpose (except no_proxy, local and metadata targets), else the
// environment.
func (f *HTTPClientFactory) compatProxy(purpose ClientPurpose, req *http.Request) (*url.URL, error) {
	f.mu.RLock()
	proxyURL := f.proxyURLForPurpose(purpose)
	proxyCfg := f.proxyConfig
	f.mu.RUnlock()
	if proxyURL == nil {
		return defaultTransportProxy(req)
	}
	if connectDirect(req.URL.Hostname(), proxyCfg) {
		return nil, nil
	}
	return proxyURL, nil
}

// compatGRPCDial is the dial decision of DefaultGRPCDialer: the global proxy for
// purpose, else the environment the way gRPC itself reads it (HTTPS_PROXY for every
// target, honouring NO_PROXY).
func (f *HTTPClientFactory) compatGRPCDial(ctx context.Context, purpose ClientPurpose, addr string) (net.Conn, error) {
	f.mu.RLock()
	enabled := f.proxyURLForPurpose(purpose) != nil
	f.mu.RUnlock()
	if enabled {
		return f.GRPCDialer(purpose)(ctx, addr)
	}
	return envGRPCDial(ctx, addr)
}

// envGRPCDial dials addr through the environment's HTTPS proxy, or directly.
func envGRPCDial(ctx context.Context, addr string) (net.Conn, error) {
	proxyURL, err := http.ProxyFromEnvironment(&http.Request{URL: &url.URL{Scheme: "https", Host: addr}})
	if err != nil {
		return nil, err
	}
	if proxyURL == nil {
		return (&net.Dialer{KeepAlive: 30 * time.Second}).DialContext(ctx, "tcp", addr)
	}
	return DialViaProxy(ctx, proxyURL, addr)
}

// defaultTransportProxy asks http.DefaultTransport's proxy selector, which is
// http.ProxyFromEnvironment unless the process replaced it, so compat clients keep
// behaving exactly like http.DefaultTransport when the global proxy is off.
func defaultTransportProxy(req *http.Request) (*url.URL, error) {
	if transport, ok := http.DefaultTransport.(*http.Transport); ok && transport.Proxy != nil {
		return transport.Proxy(req)
	}
	return nil, nil
}

// defaultFactory is the process's HTTP client factory, registered by the server.
var defaultFactory atomic.Pointer[HTTPClientFactory]

// SetDefaultHTTPClientFactory registers the process's HTTP client factory for
// DefaultTransport, DefaultProxyFunc and DefaultGRPCDialer. The server calls it once
// it has built the factory; nil unregisters.
func SetDefaultHTTPClientFactory(factory *HTTPClientFactory) {
	defaultFactory.Store(factory)
}

// DefaultHTTPClientFactory returns the process's registered HTTP client factory, or nil
// when none is registered, for code that needs one of its clients but was handed no
// factory (e.g. identity providers constructed with only an *http.Client).
func DefaultHTTPClientFactory() *HTTPClientFactory {
	return defaultFactory.Load()
}

// DefaultTransport is the RoundTripper for outbound calls that have no factory of their
// own to hand (OAuth discovery, catalog sync): the registered factory's transport while
// the global proxy is on for purpose, and http.DefaultTransport itself otherwise (no
// factory registered, or the global proxy off), so the environment proxy and anything
// else installed there keep working.
func DefaultTransport(purpose ClientPurpose) http.RoundTripper {
	return defaultTransport{purpose: purpose}
}

// defaultTransport resolves the registered factory per request, so a client built
// before the server registers its factory still follows the global proxy.
type defaultTransport struct {
	purpose ClientPurpose
}

func (t defaultTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if factory := defaultFactory.Load(); factory != nil && factory.proxyEnabledFor(t.purpose) {
		return factory.CompatTransport(t.purpose).RoundTrip(req)
	}
	// With the global proxy off, this is http.DefaultTransport itself, not an
	// imitation: whatever the process installed there keeps applying.
	return http.DefaultTransport.RoundTrip(req)
}

// proxyEnabledFor reports whether the global proxy is on and configured for purpose.
func (f *HTTPClientFactory) proxyEnabledFor(purpose ClientPurpose) bool {
	f.mu.RLock()
	defer f.mu.RUnlock()
	return f.proxyURLForPurpose(purpose) != nil
}

// DefaultProxyFunc is a net/http Proxy func for transports built elsewhere (MCP clients,
// OpenTelemetry exporters): the registered factory's global proxy for purpose, else
// http.DefaultTransport's selector (the environment). It resolves the factory on every
// request, except an API request a ProxyAwareTransport is routing: that one carries
// the settings snapshot the transport read once, and is answered from it, so the route,
// its origin, the roots and the hop TLS all come from the same read.
func DefaultProxyFunc(purpose ClientPurpose) func(*http.Request) (*url.URL, error) {
	return func(req *http.Request) (*url.URL, error) {
		if purpose == ClientPurposeAPI {
			if snapshot, ok := req.Context().Value(proxySnapshotKey{}).(globalProxySnapshot); ok {
				return routeFromSnapshot(snapshot, req)
			}
		}
		if factory := defaultFactory.Load(); factory != nil {
			return factory.compatProxy(purpose, req)
		}
		return defaultTransportProxy(req)
	}
}

// ProxyRoute is one request's proxy decision together with the settings it was made
// under, read in one step so a concurrent UpdateProxyConfig cannot pair one config's
// proxy with another config's TLS settings.
type ProxyRoute struct {
	URL    *url.URL           // the proxy to use; nil connects directly
	Global *GlobalProxyConfig // the global proxy config URL comes from, read-only; nil for an environment proxy or a direct route
	Roots  *x509.CertPool     // the system pool plus Global's CA; nil means the system roots
}

// HopTLS is the TLS config for the hop to an https:// global proxy: Roots, and
// skip_tls_verify, which covers only that hop. It is nil for a route that is not an
// https:// proxy (http, socks5, direct) and for an environment proxy, which is verified
// against the system roots.
func (r ProxyRoute) HopTLS() *tls.Config {
	if r.Global == nil || r.URL == nil || r.URL.Scheme != "https" {
		return nil
	}
	return r.Global.proxyTLS(r.Roots)
}

// DefaultProxyRoute is DefaultProxyFunc returning the whole decision: the registered
// factory's global proxy for purpose (except no_proxy, local and metadata targets, which
// connect directly), else the environment proxy. The global proxy's URL, config and CA
// roots come from one read of the factory.
func DefaultProxyRoute(purpose ClientPurpose, req *http.Request) (ProxyRoute, error) {
	if factory := defaultFactory.Load(); factory != nil {
		factory.mu.RLock()
		route := ProxyRoute{URL: factory.proxyURLForPurpose(purpose), Global: factory.proxyConfig, Roots: factory.proxyRoots}
		factory.mu.RUnlock()
		if route.URL != nil {
			if connectDirect(req.URL.Hostname(), route.Global) {
				return ProxyRoute{}, nil
			}
			return route, nil
		}
	}
	proxyURL, err := defaultTransportProxy(req)
	if err != nil || proxyURL == nil {
		return ProxyRoute{}, err
	}
	return ProxyRoute{URL: proxyURL}, nil
}

// DefaultGRPCDialer is a context dialer for gRPC clients built elsewhere
// (grpc.WithContextDialer): the registered factory's global proxy for purpose, else the
// environment's HTTPS proxy the way gRPC reads it, else a direct connection.
func DefaultGRPCDialer(purpose ClientPurpose) func(ctx context.Context, addr string) (net.Conn, error) {
	return func(ctx context.Context, addr string) (net.Conn, error) {
		if socket, ok := unixSocketAddr(addr); ok {
			return (&net.Dialer{}).DialContext(ctx, "unix", socket)
		}
		if factory := defaultFactory.Load(); factory != nil {
			return factory.compatGRPCDial(ctx, purpose, addr)
		}
		return envGRPCDial(ctx, addr)
	}
}

// unixSocketAddr reports whether addr, as gRPC hands it to a custom dialer, names a unix
// socket, and returns the socket to dial. gRPC passes "unix:///abs/path" or
// "unix:relative-path" for a unix: target, and an abstract socket as "\x00name". A unix
// socket is local by definition, so it is never proxied.
func unixSocketAddr(addr string) (string, bool) {
	switch {
	case strings.HasPrefix(addr, "unix://"):
		return strings.TrimPrefix(addr, "unix://"), true
	case strings.HasPrefix(addr, "unix:"):
		return strings.TrimPrefix(addr, "unix:"), true
	case strings.HasPrefix(addr, "\x00"):
		// Go spells an abstract socket with a leading "@".
		return "@" + addr[1:], true
	}
	return "", false
}

// GRPCPassthroughTarget prefixes a host:port gRPC endpoint with passthrough:///, for
// clients that use a proxy dialer (GRPCDialer, DefaultGRPCDialer). gRPC otherwise
// resolves the target with its DNS resolver before calling the dialer, so on a host
// that can only reach the internet through the proxy, and cannot resolve public names
// itself, the dialer would never be called. With passthrough the host name reaches the
// dialer as is: the proxy resolves it, or the dialer does for a direct connection. An
// endpoint that already names a resolver scheme is returned unchanged.
func GRPCPassthroughTarget(endpoint string) string {
	if strings.Contains(endpoint, "://") || strings.HasPrefix(endpoint, "unix:") {
		return endpoint
	}
	return "passthrough:///" + endpoint
}

// liveHTTPClient returns the live client for key, creating it on first use.
func (f *HTTPClientFactory) liveHTTPClient(key httpClientKey) *http.Client {
	f.mu.RLock()
	client, ok := f.liveHTTP[key]
	f.mu.RUnlock()
	if ok {
		return client
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	if client, ok := f.liveHTTP[key]; ok {
		return client
	}
	client = &http.Client{Transport: &liveHTTPTransport{factory: f, key: key}}
	f.liveHTTP[key] = client
	return client
}

// currentHTTPClient returns the inner net/http client for key and the current proxy config.
func (f *HTTPClientFactory) currentHTTPClient(key httpClientKey) *http.Client {
	f.mu.RLock()
	client, ok := f.httpClients[key]
	f.mu.RUnlock()
	if ok {
		return client
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	if client, ok := f.httpClients[key]; ok {
		return client
	}
	client = f.createHTTPClient(key)
	f.httpClients[key] = client
	return client
}

// liveHTTPTransport hands each request to the factory's current inner client, and
// applies that client's timeout (the global proxy timeout) through the request
// context, released when the response body is closed.
type liveHTTPTransport struct {
	factory *HTTPClientFactory
	key     httpClientKey
}

func (t *liveHTTPTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	inner := t.factory.currentHTTPClient(t.key)
	if inner.Timeout <= 0 {
		return inner.Transport.RoundTrip(req)
	}
	ctx, cancel := context.WithTimeout(req.Context(), inner.Timeout)
	resp, err := inner.Transport.RoundTrip(req.WithContext(ctx))
	if err != nil {
		cancel()
		return nil, err
	}
	resp.Body = &cancelOnClose{ReadCloser: resp.Body, cancel: cancel}
	return resp, nil
}

// CloseIdleConnections lets http.Client.CloseIdleConnections reach the inner client.
func (t *liveHTTPTransport) CloseIdleConnections() {
	t.factory.currentHTTPClient(t.key).CloseIdleConnections()
}

// cancelOnClose releases a request context once the caller is done with the body.
type cancelOnClose struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (c *cancelOnClose) Close() error {
	err := c.ReadCloser.Close()
	c.cancel()
	return err
}

// createFasthttpClient creates an inner fasthttp client with the current proxy settings.
// The caller holds f.mu.
func (f *HTTPClientFactory) createFasthttpClient(purpose ClientPurpose) *fasthttp.Client {
	client := f.newFasthttpBaseClient(purpose)

	f.configureFasthttpProxy(client, purpose)

	// TLS to targets: always verified. A target reached through the proxy is verified
	// against the system roots plus the proxy's CA (a TLS-inspecting proxy re-signs
	// targets with it); a target connected directly (the proxy off for purpose, or a
	// no_proxy, local or metadata host) against the system roots only, so a certificate
	// signed by the proxy CA alone is never accepted off the proxy. skip_tls_verify
	// covers only the https:// proxy's own certificate (see configureFasthttpProxy).
	if f.proxyConfig != nil {
		client.TLSConfig = &tls.Config{MinVersion: tls.VersionTLS12}
		if f.proxyURLForPurpose(purpose) != nil {
			var proxiedTLS *tls.Config // nil: no proxy CA, so a proxied host keeps the default config
			if f.proxyRoots != nil {
				proxiedTLS = &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: f.proxyRoots}
			}
			client.ConfigureClient = proxiedHostTLS(f.proxyConfig, proxiedTLS)
		}
	}

	return client
}

// proxiedHostTLS returns a fasthttp ConfigureClient hook that gives each per-host
// client the TLS config of its route, decided once per host by the same rule the
// proxy dialer applies (connectDirect): a host reached through the proxy gets
// proxiedTLS, which trusts the proxy's CA; a host connected directly keeps the
// client's default config, which does not. proxyCfg and proxiedTLS come from the
// same factory generation, so the route and the roots always agree. O(len(no_proxy))
// once per host, nothing per request.
//
// fasthttp names the TLS server after the host as written, while the connection is
// dialed by the host's ASCII form (asciiDialAddr), so an internationalized host's
// config names the server by that ASCII form; an ASCII host keeps its config as given.
func proxiedHostTLS(proxyCfg *GlobalProxyConfig, proxiedTLS *tls.Config) func(hc *fasthttp.HostClient) error {
	return func(hc *fasthttp.HostClient) error {
		host := DialAddrHost(hc.Addr)
		if !connectDirect(host, proxyCfg) && proxiedTLS != nil {
			hc.TLSConfig = proxiedTLS
		}
		if ascii := asciiHost(host); ascii != host {
			cfg := &tls.Config{MinVersion: tls.VersionTLS12}
			if hc.TLSConfig != nil {
				cfg = hc.TLSConfig.Clone()
			}
			cfg.ServerName = ascii
			hc.TLSConfig = cfg
		}
		return nil
	}
}

// newFasthttpBaseClient returns a fasthttp client with the factory's pool, timeout and
// buffer settings for purpose, and no proxy.
func (f *HTTPClientFactory) newFasthttpBaseClient(purpose ClientPurpose) *fasthttp.Client {
	client := &fasthttp.Client{
		ReadTimeout:         DefaultClientConfig.ReadTimeout,
		WriteTimeout:        DefaultClientConfig.WriteTimeout,
		MaxIdleConnDuration: DefaultClientConfig.MaxIdleConnDuration,
		MaxConnDuration:     DefaultClientConfig.MaxConnDuration,
		MaxConnsPerHost:     DefaultClientConfig.MaxConnsPerHost,
		MaxConnWaitTimeout:  DefaultClientConfig.ReadTimeout,
		ConnPoolStrategy:    fasthttp.FIFO,
		RetryIfErr:          StaleConnectionRetryIfErr,
	}
	// Provider clients from the factory skip ConfigureDialer, so they get the provider
	// User-Agent here. Other purposes (SCIM, API) are not provider calls and keep the
	// library default.
	if purpose == ClientPurposeInference {
		ApplyBifrostUserAgent(client)
	}

	// Larger header buffers only for SCIM/OAuth, and only when a caller opted in via
	// WithFasthttpBufferSizes: IdP token endpoints can return response headers
	// exceeding fasthttp's 4KB default ("small read buffer"). Every other purpose,
	// and any factory whose caller didn't set a size, keeps fasthttp's default.
	if purpose == ClientPurposeSCIM {
		if f.readBufferSize > 0 {
			client.ReadBufferSize = f.readBufferSize
		}
		if f.writeBufferSize > 0 {
			client.WriteBufferSize = f.writeBufferSize
		}
	}
	return client
}

// StaleConnectionRetryIfErr is a RetryIfErr callback that retries requests when the failure
// is due to a stale/dead connection being reused from the pool. This addresses intermittent
// "cannot find whitespace in the first line of response" errors caused by connection reuse
// with leftover chunked transfer encoding data (see: https://github.com/valyala/fasthttp/issues/1743).
//
// By default fasthttp only retries idempotent requests (GET/HEAD/PUT). LLM inference requests
// use POST, so without this they fail immediately on stale connections. Retrying is safe here
// because the error occurs during response header parsing — before the server processes the
// new request, or on a connection the server has already closed.
// maxStaleConnRetries bounds how many times a single request will redial on a stale
// pooled connection. With FIFO pooling, the oldest connection is tried first, and when
// the upstream has a short keep-alive (e.g. vLLM's default 5s) several pooled connections
// can be dead at once - so a single retry can hit a second stale connection and still fail
// (see https://github.com/maximhq/bifrost/issues/4496). A small bound lets the request walk
// past a few dead connections to a live one while staying well under fasthttp's internal
// attempt cap. Retrying is safe here because the failure occurs before the server processes
// the request (during dial / response-header parsing).
//
// Since maximhq/bifrost#7035 this callback is only reached for failures on a
// connection reused from the pool: contextTransport.RoundTrip reports failures
// on a freshly dialed socket with retry=false, so a real upstream failure is
// counted against Bifrost's own max_retries instead of being retried here.
const maxStaleConnRetries = 3

func StaleConnectionRetryIfErr(_ *fasthttp.Request, attempts int, err error) (resetTimeout bool, retry bool) {
	if attempts > maxStaleConnRetries {
		return false, false
	}
	if err == nil {
		return false, false
	}
	errStr := strings.ToLower(err.Error())
	// ErrConnectionClosed — server closed the connection before returning the first
	//   response byte. fasthttp converts raw io.EOF to this AFTER the retry loop, so
	//   RetryIfErr normally sees raw io.EOF; we match both to stay robust across versions.
	// io.EOF / io.ErrUnexpectedEOF — server closed the connection.
	// "cannot find whitespace in the first line of response" — stale chunked data in buffer.
	// reset / broken pipe / closed connection variants — server or intermediary closed idle conn.
	if errors.Is(err, fasthttp.ErrConnectionClosed) ||
		errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		strings.Contains(errStr, "cannot find whitespace") ||
		strings.Contains(errStr, "connection reset by peer") ||
		strings.Contains(errStr, "broken pipe") ||
		strings.Contains(errStr, "use of closed network connection") ||
		strings.Contains(errStr, "server closed connection") {
		return true, true
	}
	return false, false
}

// configureFasthttpProxy points a fasthttp client at the proxy for purpose. It sets
// DialTimeout rather than Dial: fasthttp calls a plain Dial without any deadline, so a
// proxy that accepts the connection and never answers CONNECT would hang the request
// past DoTimeout. DialTimeout receives the request's remaining time, which bounds the
// dial and the proxy handshake. The caller holds f.mu.
func (f *HTTPClientFactory) configureFasthttpProxy(client *fasthttp.Client, purpose ClientPurpose) {
	proxyURL := f.proxyURLForPurpose(purpose)
	if proxyURL == nil {
		return
	}
	proxyCfg := f.proxyConfig
	hopTLS := proxyCfg.proxyTLS(f.proxyRoots)
	client.DialTimeout = func(addr string, timeout time.Duration) (net.Conn, error) {
		if timeout <= 0 || timeout > ProxyHandshakeTimeout {
			timeout = ProxyHandshakeTimeout
		}
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		// fasthttp dials the request's host as written; net/http dials its ASCII form.
		addr = asciiDialAddr(addr)
		if connectDirect(DialAddrHost(addr), proxyCfg) {
			return (&net.Dialer{}).DialContext(ctx, "tcp", addr)
		}
		return DialViaProxyTLS(ctx, proxyURL, addr, hopTLS)
	}
}

// MatchesNoProxy reports whether host matches any entry of a comma-separated
// no_proxy list, using shouldBypassProxy's pattern rules per entry. An empty list
// matches nothing.
//
// It walks the list in place, without splitting it, so the per-request route pick
// allocates nothing for lowercase entries. O(len(noProxy)).
func MatchesNoProxy(host, noProxy string) bool {
	if noProxy == "" {
		return false
	}
	return matchesNormalizedNoProxy(normalizeRouteHost(host), normalizeNoProxyList(noProxy))
}

// matchesNormalizedNoProxy is MatchesNoProxy for a normalized host and a list whose
// entries are normalized (normalizeNoProxyList). It walks the list in place and
// allocates nothing. O(len(noProxy)).
func matchesNormalizedNoProxy(host, noProxy string) bool {
	for rest := noProxy; rest != ""; {
		var pattern string
		pattern, rest, _ = strings.Cut(rest, ",")
		if pattern = strings.TrimSpace(pattern); pattern != "" && bypassNormalized(host, pattern) {
			return true
		}
	}
	return false
}

// normalizeNoProxyList is a comma-separated no_proxy list with every entry normalized
// (normalizeNoProxyPattern). A list whose entries are all in that form already is
// returned as is, without allocating. O(len(noProxy)).
func normalizeNoProxyList(noProxy string) string {
	changed := false
	for rest := noProxy; rest != "" && !changed; {
		var pattern string
		pattern, rest, _ = strings.Cut(rest, ",")
		pattern = strings.TrimSpace(pattern)
		changed = normalizeNoProxyPattern(pattern) != pattern
	}
	if !changed {
		return noProxy
	}
	var b strings.Builder
	for rest := noProxy; rest != ""; {
		var pattern string
		pattern, rest, _ = strings.Cut(rest, ",")
		if pattern = strings.TrimSpace(pattern); pattern == "" {
			continue
		}
		if b.Len() > 0 {
			b.WriteByte(',')
		}
		b.WriteString(normalizeNoProxyPattern(pattern))
	}
	return b.String()
}

// installedProxyConfig is the copy of config a factory keeps: config with its no_proxy
// list normalized once, so a request's route pick never normalizes the entries. nil
// stays nil; config is not modified.
func installedProxyConfig(config *GlobalProxyConfig) *GlobalProxyConfig {
	if config == nil {
		return nil
	}
	installed := *config
	installed.noProxyNormalized = normalizeNoProxyList(config.NoProxy)
	installed.noProxyReady = true
	return &installed
}

// normalizedNoProxy is c's no_proxy list with every entry normalized: the one computed
// when the factory installed c, or computed now for a config that did not come from a
// factory.
func (c *GlobalProxyConfig) normalizedNoProxy() string {
	if c.noProxyReady {
		return c.noProxyNormalized
	}
	return normalizeNoProxyList(c.NoProxy)
}

// normalizeRouteHost is host in the one form every route decision compares: the ASCII
// form of an internationalized name (IDNA lookup, as net/http converts a host before it
// dials), lower case, without a trailing root dot (removed after the conversion). So the route picked from a request URL and
// the route a dialer picks from the address net/http dials agree, whichever spelling the
// URL or a no_proxy entry uses. A host already in that form is returned as is, without
// allocating. O(len(host)).
func normalizeRouteHost(host string) string {
	canonical := true
	for i := 0; i < len(host); i++ {
		if c := host[i]; c >= utf8.RuneSelf || ('A' <= c && c <= 'Z') {
			canonical = false
			break
		}
	}
	if canonical && !strings.HasSuffix(host, ".") {
		return host
	}
	for i := 0; i < len(host); i++ {
		if host[i] >= utf8.RuneSelf {
			if ascii, err := idna.Lookup.ToASCII(host); err == nil {
				host = ascii
			}
			break
		}
	}
	// The root dot is removed after the conversion, which maps a Unicode full stop
	// ("localhost。") to ".".
	return strings.TrimSuffix(strings.ToLower(host), ".")
}

// normalizeNoProxyPattern is a no_proxy entry in the form normalizeRouteHost gives a
// host: its name part normalized the same way, its "*." or "." prefix kept. An entry
// already in that form is returned as is, without allocating.
func normalizeNoProxyPattern(pattern string) string {
	prefix := 0
	switch {
	case pattern == "*":
		return pattern
	case strings.HasPrefix(pattern, "*."):
		prefix = 2
	case strings.HasPrefix(pattern, "."):
		prefix = 1
	}
	name := normalizeRouteHost(pattern[prefix:])
	if name == pattern[prefix:] {
		return pattern
	}
	return pattern[:prefix] + name
}

// DialAddrHost extracts the host from a dial target for no_proxy matching.
// SplitHostPort unwraps IPv6 brackets ("[::1]:8080" -> "::1"); naive splitting
// on ":" would mangle IPv6 literals.
func DialAddrHost(addr string) string {
	host, _, err := net.SplitHostPort(addr)
	if err != nil || host == "" {
		host = strings.Trim(addr, "[]")
	}
	return host
}

// createHTTPClient creates an inner net/http client for key with the current proxy
// settings. The caller holds f.mu.
func (f *HTTPClientFactory) createHTTPClient(key httpClientKey) *http.Client {
	dialer := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
	transport := &http.Transport{
		DialContext:           dialer.DialContext,
		MaxIdleConns:          DefaultClientConfig.MaxConnsPerHost,
		MaxIdleConnsPerHost:   DefaultClientConfig.MaxConnsPerHost,
		IdleConnTimeout:       DefaultClientConfig.MaxIdleConnDuration,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: DefaultClientConfig.ReadTimeout,
		ExpectContinueTimeout: 1 * time.Second,
		DisableCompression:    false,
		DisableKeepAlives:     false,
		// Disable HTTP/2 — these clients are used for auxiliary purposes (proxy/SCIM/API)
		// where HTTP/1.1 is sufficient. Without this, Go's http2 package auto-registers
		// h2 via TLSNextProto in init(), causing unintended HTTP/2 connections.
		TLSNextProto: make(map[string]func(authority string, c *tls.Conn) http.RoundTripper),
	}

	// TLS to targets: the caller's settings (HTTPClientWithTLS), always verified.
	// skip_tls_verify covers only the https:// proxy's own certificate. The proxy's CA
	// is added to the roots only on the side of the client that reaches targets through
	// the proxy (a TLS-inspecting proxy re-signs targets with it); see splitByRoute.
	if key.tls != nil {
		transport.TLSClientConfig = key.tls.Clone()
	}
	if f.proxyConfig != nil && transport.TLSClientConfig == nil {
		transport.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	}
	var directTLS *tls.Config // the target TLS without the proxy CA, for the direct side

	proxyURL := f.proxyURLForPurpose(key.purpose)
	if proxyURL != nil && f.proxyRoots != nil {
		directTLS = transport.TLSClientConfig.Clone()
		transport.TLSClientConfig.RootCAs = f.proxyRootsWith(transport.TLSClientConfig.RootCAs)
	}
	// net/http uses TLSClientConfig for the hop to an https:// proxy as well as for the
	// target, so an https:// proxy is dialed here instead (DialViaProxyTLS with the hop's
	// own TLS config) and the transport sees a ready tunnel.
	tunnelHTTPS := proxyURL != nil && proxyURL.Scheme == "https"
	if proxyURL != nil && !tunnelHTTPS {
		f.configureHTTPProxy(transport, proxyURL)
	} else if proxyURL == nil && key.compat {
		transport.Proxy = defaultTransportProxy
	}
	directDial := transport.DialContext
	if policy := key.policy; policy != nil {
		directDial = policy.dial
	}
	plainDial := directDial
	if tunnelHTTPS {
		transport.DialContext = f.httpsProxyDial(proxyURL, directDial)
	}

	var roundTripper http.RoundTripper = transport
	timeout := DefaultClientConfig.ReadTimeout
	if f.proxyConfig != nil && f.proxyConfig.Timeout > 0 {
		timeout = time.Duration(f.proxyConfig.Timeout) * time.Second
	}
	if key.compat {
		// Compat transports stand in for http.DefaultTransport: the caller's client
		// and request context bound the request.
		timeout = 0
		transport.ResponseHeaderTimeout = 0
	}
	if policy := key.policy; policy != nil {
		// Policy transports are bounded by the caller's client and request context.
		timeout = 0
		transport.ResponseHeaderTimeout = 0
		if transport.TLSClientConfig == nil {
			transport.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
		}
		transport.DialContext = policy.dial
		if proxyURL != nil {
			// The transport never forwards a request to the proxy itself: every proxied
			// connection is a tunnel the dialer opens to an address the policy checked.
			transport.Proxy = nil
			transport.ProxyConnectHeader = nil
			transport.DialContext = policyProxyDial(policy, proxyURL, f.proxyConfig, f.proxyConfig.proxyTLS(f.proxyRoots))
		}
	}
	if directTLS != nil {
		roundTripper = splitByRoute(transport, directTLS, plainDial, f.proxyConfig)
	}

	return &http.Client{
		Transport: roundTripper,
		Timeout:   timeout,
	}
}

// routeSplitTransport sends each request on the transport of its route: proxied, whose
// target roots include the proxy's CA, or direct, whose do not. The route is the one the
// proxied transport's own Proxy func and dialer take (connectDirect), so a request that
// connects directly is never verified against the proxy CA, redirects included, since
// each hop is its own RoundTrip.
type routeSplitTransport struct {
	proxied  *http.Transport
	direct   *http.Transport
	proxyCfg *GlobalProxyConfig
}

// splitByRoute returns a transport that sends direct targets on a copy of proxied that
// never uses the proxy, dials with dial and verifies with directTLS, and every other
// target on proxied.
func splitByRoute(proxied *http.Transport, directTLS *tls.Config, dial func(ctx context.Context, netw, addr string) (net.Conn, error), proxyCfg *GlobalProxyConfig) *routeSplitTransport {
	direct := proxied.Clone()
	direct.Proxy = nil
	direct.ProxyConnectHeader = nil
	direct.DialContext = dial
	direct.TLSClientConfig = directTLS
	return &routeSplitTransport{proxied: proxied, direct: direct, proxyCfg: proxyCfg}
}

// RoundTrip implements http.RoundTripper on the transport of the request's route.
func (t *routeSplitTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return t.transportFor(req).RoundTrip(req)
}

// transportFor picks the request's route: direct for a no_proxy, local or metadata
// host, proxied otherwise. O(len(no_proxy)) per request, no allocation.
func (t *routeSplitTransport) transportFor(req *http.Request) *http.Transport {
	host := req.URL.Hostname()
	if host == "" {
		host = req.URL.Host
	}
	if connectDirect(host, t.proxyCfg) {
		return t.direct
	}
	return t.proxied
}

// CloseIdleConnections closes the idle connections of both sides.
func (t *routeSplitTransport) CloseIdleConnections() {
	t.proxied.CloseIdleConnections()
	t.direct.CloseIdleConnections()
}

// policyProxyDial is the dialer for a policy transport behind a proxy. no_proxy, local
// and metadata targets are dialed directly with the policy's own dialer. Every other
// target is resolved once and checked by the policy, and the tunnel is opened to one of
// the checked addresses (CONNECT ip:port, or a SOCKS5 dial to the IP), plain http://
// targets included. The hostname still reaches the target in TLS SNI and the Host
// header, but the proxy never resolves it, so a DNS answer that changes after the check
// cannot redirect the connection. A proxy that refuses CONNECT to a port (squid allows
// only 443 by default) fails the request rather than letting it through unbound.
// hopTLS is the TLS config for the hop to an https:// proxy (its CA, skip_tls_verify).
func policyProxyDial(policy *DialPolicy, proxyURL *url.URL, proxyCfg *GlobalProxyConfig, hopTLS *tls.Config) func(ctx context.Context, netw, addr string) (net.Conn, error) {
	return func(ctx context.Context, netw, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		if connectDirect(host, proxyCfg) {
			return policy.dial(ctx, netw, addr)
		}
		ips, err := policy.resolveTarget(ctx, host)
		if err != nil {
			return nil, err
		}
		var lastErr error
		for _, ip := range ips {
			conn, err := DialViaProxyTLS(ctx, proxyURL, net.JoinHostPort(ip.String(), port), hopTLS)
			if err == nil {
				return conn, nil
			}
			lastErr = err
		}
		return nil, lastErr
	}
}

// proxyRootsWith returns base plus the proxy's CA, or the proxy roots (system pool plus
// CA) when base is nil. The caller holds f.mu.
func (f *HTTPClientFactory) proxyRootsWith(base *x509.CertPool) *x509.CertPool {
	if base == nil {
		return f.proxyRoots
	}
	merged := base.Clone()
	merged.AppendCertsFromPEM([]byte(f.proxyConfig.CACertPEM))
	return merged
}

// httpsProxyDial is the DialContext of a net/http transport behind an https:// proxy:
// no_proxy, local and metadata targets through direct, every other target through a
// tunnel opened by DialViaProxyTLS, whose TLS to the proxy honours skip_tls_verify and
// the proxy CA. The caller holds f.mu.
func (f *HTTPClientFactory) httpsProxyDial(proxyURL *url.URL, direct func(ctx context.Context, netw, addr string) (net.Conn, error)) func(ctx context.Context, netw, addr string) (net.Conn, error) {
	proxyCfg := f.proxyConfig
	hopTLS := proxyCfg.proxyTLS(f.proxyRoots)
	return func(ctx context.Context, netw, addr string) (net.Conn, error) {
		if connectDirect(DialAddrHost(addr), proxyCfg) {
			return direct(ctx, netw, addr)
		}
		return DialViaProxyTLS(ctx, proxyURL, addr, hopTLS)
	}
}

// ProxyURLForPurpose returns the global proxy URL that applies to purpose, or nil when
// the global proxy is off or not enabled for it.
func (f *HTTPClientFactory) ProxyURLForPurpose(purpose ClientPurpose) *url.URL {
	f.mu.RLock()
	defer f.mu.RUnlock()
	return f.proxyURLForPurpose(purpose)
}

// proxyURLForPurpose returns the proxy URL (with credentials) for purpose, or nil when
// the proxy is off for purpose or not configured. The caller holds f.mu.
func (f *HTTPClientFactory) proxyURLForPurpose(purpose ClientPurpose) *url.URL {
	if !f.isProxyEnabledForPurpose(purpose) || f.proxyConfig.URL == "" {
		return nil
	}
	raw := f.proxyConfig.URL
	if !strings.Contains(raw, "://") {
		// A bare host:port takes its scheme from the proxy type.
		scheme := "http"
		if f.proxyConfig.Type == GlobalProxyTypeSOCKS5 {
			scheme = "socks5"
		}
		raw = scheme + "://" + raw
	}
	proxyURL, err := url.Parse(raw)
	if err != nil {
		return nil
	}
	if f.proxyConfig.Username != "" && f.proxyConfig.Password != "" {
		proxyURL.User = url.UserPassword(f.proxyConfig.Username, f.proxyConfig.Password)
	}
	return proxyURL
}

// configureHTTPProxy points transport at proxyURL, honouring no_proxy and never
// proxying local or instance-metadata targets. The caller holds f.mu.
func (f *HTTPClientFactory) configureHTTPProxy(transport *http.Transport, proxyURL *url.URL) {
	// For HTTPS requests through an HTTP proxy, CONNECT establishes the tunnel and
	// proxy authentication must ride on it, or the proxy resets the connection before
	// the TLS handshake.
	if user := proxyURL.User; user != nil && (proxyURL.Scheme == "http" || proxyURL.Scheme == "https") {
		password, _ := user.Password()
		transport.ProxyConnectHeader = http.Header{
			"Proxy-Authorization": {"Basic " + base64.StdEncoding.EncodeToString([]byte(user.Username()+":"+password))},
		}
	}

	// Capture the config now: the closure runs per request and must not race with
	// UpdateProxyConfig.
	proxyCfg := f.proxyConfig
	transport.Proxy = func(req *http.Request) (*url.URL, error) {
		host := req.URL.Hostname()
		if host == "" {
			host = req.URL.Host
		}
		if connectDirect(host, proxyCfg) {
			return nil, nil
		}
		return proxyURL, nil
	}
}

// proxyTLS is the TLS config for the hop to an https:// global proxy: verified against
// roots (the system pool plus the proxy CA, or nil for the system roots), or not at all
// when skip_tls_verify is set. skip_tls_verify covers only this hop; targets reached
// through the proxy are always verified.
func (c *GlobalProxyConfig) proxyTLS(roots *x509.CertPool) *tls.Config {
	return &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots, InsecureSkipVerify: c != nil && c.SkipTLSVerify}
}

// proxyRootPool is the system pool plus the proxy's CA, or nil when the config has no
// CA. A CA that does not parse is logged and ignored (the API refuses one on save).
func proxyRootPool(cfg *GlobalProxyConfig, logger schemas.Logger) *x509.CertPool {
	if cfg == nil || strings.TrimSpace(cfg.CACertPEM) == "" {
		return nil
	}
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	if !pool.AppendCertsFromPEM([]byte(cfg.CACertPEM)) {
		if logger != nil {
			logger.Warn("global proxy ca_cert_pem holds no valid PEM certificate; using the system roots")
		}
		return nil
	}
	return pool
}

// connectDirect reports whether a request for host skips the proxy: a no_proxy match,
// or a local or instance-metadata target. host is normalized once (normalizeRouteHost)
// and that one value is checked against both, so the route picked from a request URL
// and the one a dialer picks from the address net/http dials agree. No allocation for
// a host already in that form and a config installed by a factory.
func connectDirect(host string, proxyCfg *GlobalProxyConfig) bool {
	host = normalizeRouteHost(host)
	if noProxy := proxyCfg.normalizedNoProxy(); noProxy != "" && matchesNormalizedNoProxy(host, noProxy) {
		return true
	}
	return IsLocalOrMetadataHost(host)
}

// IsLocalOrMetadataHost reports whether host is loopback, link-local, or a named
// cloud instance-metadata endpoint. Credential chains reach those on purpose (Azure
// managed identity calls IMDS at 169.254.169.254, Azure Arc's agent listens on
// localhost, Google's metadata server answers at metadata.google.internal), and a
// corporate proxy cannot reach any of them, so they always connect directly.
func IsLocalOrMetadataHost(host string) bool {
	switch strings.ToLower(strings.TrimSuffix(host, ".")) {
	case "localhost", "metadata.google.internal", "metadata":
		return true
	}
	// A hostname is not parsed as an IP: a failed parse allocates its error, and
	// this runs on every request's route pick.
	if !mayBeIPLiteral(host) {
		return false
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	return ip.IsLoopback() || ip.IsLinkLocalUnicast() || IsMetadataEndpoint(ip)
}

// mayBeIPLiteral reports whether host could be an IP address literal: an IPv6
// form (it holds a colon) or only digits and dots. Any other host is a name.
// O(len(host)), no allocation.
func mayBeIPLiteral(host string) bool {
	if strings.IndexByte(host, ':') >= 0 {
		return true
	}
	for i := 0; i < len(host); i++ {
		if c := host[i]; c != '.' && (c < '0' || c > '9') {
			return false
		}
	}
	return host != ""
}

// proxyDialAddr mirrors the host:port net/http dials for a proxy URL: the host in its
// ASCII form (asciiHost), and the port by scheme when the URL leaves it out.
func proxyDialAddr(proxyURL *url.URL) string {
	port := proxyURL.Port()
	if port == "" {
		switch proxyURL.Scheme {
		case "https":
			port = "443"
		case "socks5", "socks5h":
			port = "1080"
		default:
			port = "80"
		}
	}
	return net.JoinHostPort(asciiHost(proxyURL.Hostname()), port)
}

// isASCII reports whether b holds only ASCII bytes. O(len(b)), no allocation.
func isASCII(b []byte) bool {
	for _, c := range b {
		if c >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

// asciiDialAddr is a dial address host:port, or a bare host, with its host in the form
// net/http dials it (asciiHost). An address whose host is already ASCII is returned as
// is, without allocating.
func asciiDialAddr(addr string) string {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return asciiHost(addr)
	}
	ascii := asciiHost(host)
	if ascii == host {
		return addr
	}
	return net.JoinHostPort(ascii, port)
}

// asciiHost is host in the form net/http dials it: an internationalized name converted
// with the IDNA lookup profile, any other host as is (and as is when the conversion
// fails). No allocation for an ASCII host.
func asciiHost(host string) string {
	for i := 0; i < len(host); i++ {
		if host[i] >= utf8.RuneSelf {
			if ascii, err := idna.Lookup.ToASCII(host); err == nil {
				return ascii
			}
			return host
		}
	}
	return host
}

// GRPCDialer returns a context dialer for gRPC clients (grpc.WithContextDialer) that
// honours the global proxy for purpose (see DialViaProxy); no_proxy, local and
// metadata targets connect directly. The proxy config is read on every dial, so a
// proxy change applies to the next connection. Setting a custom dialer turns off
// gRPC's own HTTPS_PROXY handling, which is intended: the global proxy is the one
// source.
func (f *HTTPClientFactory) GRPCDialer(purpose ClientPurpose) func(ctx context.Context, addr string) (net.Conn, error) {
	return func(ctx context.Context, addr string) (net.Conn, error) {
		if socket, ok := unixSocketAddr(addr); ok {
			return (&net.Dialer{}).DialContext(ctx, "unix", socket)
		}
		f.mu.RLock()
		proxyURL := f.proxyURLForPurpose(purpose)
		proxyCfg := f.proxyConfig
		roots := f.proxyRoots
		f.mu.RUnlock()

		addr = asciiDialAddr(addr)
		if proxyURL == nil || connectDirect(DialAddrHost(addr), proxyCfg) {
			return (&net.Dialer{KeepAlive: 30 * time.Second}).DialContext(ctx, "tcp", addr)
		}
		return DialViaProxyTLS(ctx, proxyURL, addr, proxyCfg.proxyTLS(roots))
	}
}

// ProxyHandshakeTimeout bounds connecting to a proxy and completing its handshake when
// the caller's context sets no earlier deadline. A proxy that accepts connections but
// never answers would otherwise hang every request routed through it.
const ProxyHandshakeTimeout = 30 * time.Second

// DialViaProxy opens a connection to addr through proxyURL: CONNECT for an http proxy,
// CONNECT inside TLS for an https proxy, the SOCKS5 handshake (with the URL's
// credentials, RFC 1929) for socks5 and socks5h. The proxy is dialed dual-stack, so IPv6
// proxies work. ctx bounds the dial and the handshake, or ProxyHandshakeTimeout when ctx
// has no deadline; it does not govern the returned connection. An https proxy's
// certificate is checked against the system roots; DialViaProxyTLS takes a TLS config.
func DialViaProxy(ctx context.Context, proxyURL *url.URL, addr string) (net.Conn, error) {
	return DialViaProxyTLS(ctx, proxyURL, addr, nil)
}

// DialViaProxyTLS is DialViaProxy with the TLS config for an https proxy: its RootCAs
// verify the proxy's certificate, and InsecureSkipVerify skips that check. ServerName
// defaults to the proxy's host. nil means the system roots. It is ignored for http and
// socks5 proxies.
func DialViaProxyTLS(ctx context.Context, proxyURL *url.URL, addr string, proxyTLS *tls.Config) (net.Conn, error) {
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, ProxyHandshakeTimeout)
		defer cancel()
	}
	dialer := &net.Dialer{KeepAlive: 30 * time.Second}
	switch proxyURL.Scheme {
	case "socks5", "socks5h":
		var auth *xproxy.Auth
		if user := proxyURL.User; user != nil {
			password, _ := user.Password()
			auth = &xproxy.Auth{User: user.Username(), Password: password}
		}
		socks, err := xproxy.SOCKS5("tcp", proxyDialAddr(proxyURL), auth, dialer)
		if err != nil {
			return nil, fmt.Errorf("socks5 proxy: %w", err)
		}
		return socks.(xproxy.ContextDialer).DialContext(ctx, "tcp", addr)
	case "http", "":
		return dialHTTPConnect(ctx, dialer.DialContext, proxyURL, addr, nil)
	case "https":
		return DialHTTPSProxy(ctx, dialer.DialContext, proxyURL, addr, proxyTLS)
	default:
		return nil, fmt.Errorf("unsupported proxy scheme %q", proxyURL.Scheme)
	}
}

// DialHTTPSProxy opens a CONNECT tunnel to addr through the https:// proxy proxyURL,
// reaching the proxy with dial, so the caller's dial policy applies to the proxy
// address, then speaking TLS to it with proxyTLS (nil means the system roots; see
// DialViaProxyTLS). The handshake is bounded by ctx, or by ProxyHandshakeTimeout when
// ctx has no deadline; the returned connection is not.
func DialHTTPSProxy(ctx context.Context, dial func(ctx context.Context, netw, addr string) (net.Conn, error), proxyURL *url.URL, addr string, proxyTLS *tls.Config) (net.Conn, error) {
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, ProxyHandshakeTimeout)
		defer cancel()
	}
	return dialHTTPConnect(ctx, dial, proxyURL, addr, httpsProxyHopConfig(proxyURL, proxyTLS))
}

// DialTLSProxy opens a TLS connection to the https:// proxy proxyURL, reaching it with
// dial and verifying it with proxyTLS (nil means the system roots; see DialViaProxyTLS),
// for a client that then speaks to the proxy itself, such as an absolute-form request for
// a plain http target. The handshake is bounded by ctx, or by ProxyHandshakeTimeout when
// ctx has no deadline; the returned connection is not.
func DialTLSProxy(ctx context.Context, dial func(ctx context.Context, netw, addr string) (net.Conn, error), proxyURL *url.URL, proxyTLS *tls.Config) (net.Conn, error) {
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, ProxyHandshakeTimeout)
		defer cancel()
	}
	conn, err := dial(ctx, "tcp", proxyDialAddr(proxyURL))
	if err != nil {
		return nil, fmt.Errorf("dial proxy: %w", err)
	}
	tlsConn := tls.Client(conn, httpsProxyHopConfig(proxyURL, proxyTLS))
	if err := tlsConn.HandshakeContext(ctx); err != nil {
		conn.Close()
		return nil, fmt.Errorf("proxy TLS handshake with %s: %w", proxyDialAddr(proxyURL), err)
	}
	return tlsConn, nil
}

// httpsProxyHopConfig is the TLS config for the hop to an https proxy: a copy of
// proxyTLS (nil means the system roots), named for the proxy's host and limited to
// HTTP/1.1, since the tunnel speaks CONNECT and ALPN must never pick h2 for it.
func httpsProxyHopConfig(proxyURL *url.URL, proxyTLS *tls.Config) *tls.Config {
	cfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if proxyTLS != nil {
		cfg = proxyTLS.Clone()
	}
	if cfg.ServerName == "" {
		cfg.ServerName = proxyURL.Hostname()
	}
	cfg.NextProtos = []string{"http/1.1"}
	return cfg
}

// DialHTTPSProxyWithHopTLS makes transport reach an https:// proxy with hopTLS instead
// of TLSClientConfig, which net/http otherwise uses for the TLS session to the proxy as
// well as to the target. A request whose Proxy func picks an https:// proxy is handed to
// DialContext as a direct one, and DialContext opens a CONNECT tunnel to the target over
// TLS to the proxy, reaching the proxy with the transport's own DialContext so its dial
// policy still applies to the proxy address. net/http then speaks TLS to the target over
// that tunnel with TLSClientConfig, as it would after its own CONNECT. The proxy picked
// for each target host:port is kept until a later request picks another. A dial for an
// address no request routed through an https:// proxy is a direct one.
func DialHTTPSProxyWithHopTLS(transport *http.Transport, hopTLS *tls.Config) {
	dialHTTPSProxyWithHopTLS(transport, hopTLS, false)
}

// dialHTTPSProxyWithHopTLS is DialHTTPSProxyWithHopTLS. With proxiedOnly, for a
// transport that must never reach a destination directly (the proxied side of a
// ProxyAwareTransport), DialContext dials only a tunnel it recorded or the address of
// a proxy a request was routed to (an http:// or socks5 proxy, which net/http dials
// itself), and refuses anything else instead of dialing it directly. Tunnels are
// recorded under the host:port net/http dials (canonicalTargetAddr, the ASCII form of
// an internationalized host), so the lookup finds them.
func dialHTTPSProxyWithHopTLS(transport *http.Transport, hopTLS *tls.Config, proxiedOnly bool) {
	proxy := transport.Proxy
	if proxy == nil {
		return
	}
	routes := &httpsProxyRoutes{}
	viaHTTPSProxy, proxyAddrs := &routes.tunnels, &routes.proxies
	transport.Proxy = func(req *http.Request) (*url.URL, error) {
		proxyURL, err := proxy(req)
		addr := canonicalTargetAddr(req.URL)
		if err != nil || proxyURL == nil || proxyURL.Scheme != "https" {
			viaHTTPSProxy.Delete(addr)
			if proxiedOnly && err == nil && proxyURL != nil {
				proxyAddrs.Store(proxyDialAddr(proxyURL), struct{}{})
			}
			return proxyURL, err
		}
		viaHTTPSProxy.Store(addr, proxyURL)
		return nil, nil
	}
	direct := transport.DialContext
	if direct == nil {
		direct = (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext
	}
	transport.DialContext = func(ctx context.Context, netw, addr string) (net.Conn, error) {
		value, ok := viaHTTPSProxy.Load(addr)
		if !ok {
			if proxiedOnly {
				if _, isProxy := proxyAddrs.Load(addr); !isProxy {
					return nil, errProxiedDialUnidentified
				}
			}
			return direct(ctx, netw, addr)
		}
		proxyURL := value.(*url.URL)
		if _, ok := ctx.Deadline(); !ok {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, ProxyHandshakeTimeout)
			defer cancel()
		}
		return dialHTTPConnect(ctx, direct, proxyURL, addr, httpsProxyHopConfig(proxyURL, hopTLS))
	}
}

// httpsProxyRoutes is what one transport's Proxy func records for its DialContext
// (dialHTTPSProxyWithHopTLS), kept for the transport's life: a handle of that transport,
// not data. Its keys are host:port values the proxy selector chose (targets routed
// through an https:// proxy, and the other proxies requests were routed to), so it holds
// at most one entry per target and per configured proxy.
type httpsProxyRoutes struct {
	tunnels sync.Map // target host:port -> *url.URL of the https:// proxy it tunnels through
	proxies sync.Map // proxied only: host:port of the other proxies requests were routed to
}

// errProxiedDialUnidentified refuses a dial on a proxied-only transport for an address
// that is neither a recorded tunnel nor a proxy: dialing it would reach a destination
// directly.
var errProxiedDialUnidentified = errors.New("refusing a direct dial on a proxied-only transport: no proxy route recorded for this address")

// canonicalTargetAddr is the host:port net/http dials for a direct request to u: the
// host in its ASCII form (net/http converts an internationalized host with IDNA before
// dialing), and the scheme's default port when u names none.
func canonicalTargetAddr(u *url.URL) string {
	port := u.Port()
	if port == "" {
		port = "80"
		if u.Scheme == "https" || u.Scheme == "wss" {
			port = "443"
		}
	}
	return net.JoinHostPort(asciiHost(u.Hostname()), port)
}

// dialHTTPConnect opens a tunnel to addr through an HTTP proxy with CONNECT, reaching the
// proxy with dial. A non-nil proxyTLS wraps the proxy connection in TLS first (an https
// proxy).
func dialHTTPConnect(ctx context.Context, dial func(ctx context.Context, netw, addr string) (net.Conn, error), proxyURL *url.URL, addr string, proxyTLS *tls.Config) (net.Conn, error) {
	conn, err := dial(ctx, "tcp", proxyDialAddr(proxyURL))
	if err != nil {
		return nil, fmt.Errorf("dial proxy: %w", err)
	}
	if proxyTLS != nil {
		tlsConn := tls.Client(conn, proxyTLS)
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			conn.Close()
			return nil, fmt.Errorf("proxy TLS handshake with %s: %w", proxyDialAddr(proxyURL), err)
		}
		conn = tlsConn
	}
	// Bound the handshake by the context (DialViaProxy always gives it a deadline),
	// and close the socket if the context ends mid-handshake.
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()

	var request strings.Builder
	request.WriteString("CONNECT " + addr + " HTTP/1.1\r\nHost: " + addr + "\r\n")
	if user := proxyURL.User; user != nil {
		password, _ := user.Password()
		request.WriteString("Proxy-Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte(user.Username()+":"+password)) + "\r\n")
	}
	request.WriteString("\r\n")
	if _, err := io.WriteString(conn, request.String()); err != nil {
		conn.Close()
		return nil, fmt.Errorf("proxy CONNECT to %s: %w", addr, err)
	}
	reader := bufio.NewReader(conn)
	resp, err := http.ReadResponse(reader, &http.Request{Method: http.MethodConnect})
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("proxy CONNECT to %s: %w", addr, err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		conn.Close()
		return nil, fmt.Errorf("proxy refused CONNECT to %s: %s", addr, resp.Status)
	}
	if !stop() {
		// The context ended as the handshake finished; the socket is closed.
		return nil, ctx.Err()
	}
	_ = conn.SetDeadline(time.Time{})
	if reader.Buffered() > 0 {
		return &bufferedConn{Conn: conn, reader: reader}, nil
	}
	if proxyTLS != nil {
		// Hide the proxy's *tls.Conn behind net.Conn: fasthttp (and any client that
		// checks for a Handshake method) would otherwise take the tunnel for a finished
		// TLS session with the target and send the request in plaintext, readable by
		// the proxy. The client's own TLS to the target runs inside this tunnel.
		return proxyTunnelConn{Conn: conn}, nil
	}
	return conn, nil
}

// proxyTunnelConn is a tunnel through an https:// proxy, exposing only net.Conn.
type proxyTunnelConn struct{ net.Conn }

// bufferedConn serves bytes the CONNECT response reader already buffered before
// reading from the socket.
type bufferedConn struct {
	net.Conn
	reader *bufio.Reader
}

func (c *bufferedConn) Read(p []byte) (int, error) { return c.reader.Read(p) }
