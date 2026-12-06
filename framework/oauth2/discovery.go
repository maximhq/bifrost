package oauth2

import (
	"container/list"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/maximhq/bifrost/core/network"
	providerUtils "github.com/maximhq/bifrost/core/providers/utils"
	"github.com/maximhq/bifrost/core/schemas"
)

// testDialContextOverride, when non-nil, replaces the SSRF-safe dialer used by
// newOAuthDiscoveryHTTPClient. It exists solely so this package's own tests can
// reach loopback-bound httptest.Server instances; production code must never
// set it.
var testDialContextOverride func(ctx context.Context, network, addr string) (net.Conn, error)

// SetDiscoveryDialContextForTests overrides the dialer behind every OAuth
// discovery, registration and token-exchange client. Test-only: other packages
// whose tests stand up loopback-bound OAuth servers call it from their TestMain,
// the same way core/mcp exposes SetDialContextForTests. Pass nil to restore the
// guarded dialer.
func SetDiscoveryDialContextForTests(dial func(ctx context.Context, network, addr string) (net.Conn, error)) {
	testDialContextOverride = dial
}

// newOAuthDiscoveryHTTPClient builds an SSRF-hardened *http.Client for the OAuth
// discovery/registration/token-exchange chain. Only the first request in that
// chain targets an admin-supplied URL (an MCP client's connection_string) -
// every subsequent URL (resource_metadata, authorization_servers,
// token_endpoint, registration_endpoint) is taken from the PREVIOUS response,
// which is under the control of whatever server connection_string pointed at.
// The remote MCP server controls every hop of this chain and can point
// Bifrost's own outbound requests - including a real OAuth dynamic client
// registration POST - at internal infrastructure or cloud metadata.
// Mirrors core/providers/utils/fetch.go's FetchAndEncodeURL: dial-time IP
// validation (defeats DNS rebinding, unlike a save-time-only check) and
// redirect re-validation, so a 3xx mid-chain can't hop the guard.
// oauthDiscoveryTransport is the one guarded transport every OAuth discovery,
// registration and token-exchange client shares, so connections are reused
// across flows and idle sockets are bounded instead of accumulating per call.
//
// Two such transports exist, one per destination policy (see
// requirePublicTargetFrom), so a pooled connection dialed under the
// allowlisted policy is never reused by a request that must stay public-only.
// The allowlisted one is replaced whenever the allowlist changes; see
// SetPrivateTargetAllowlist.
var (
	oauthDiscoveryTransport            = newOAuthDiscoveryTransport(oauthDialContext(10*time.Second, network.SSRFSafeDialContext(10*time.Second), proxiesFromEnvironment()...))
	oauthAllowlistedDiscoveryTransport atomic.Pointer[http.Transport]
)

func init() {
	oauthAllowlistedDiscoveryTransport.Store(newAllowlistedTransport())
}

// newAllowlistedTransport builds a transport for the allowlisted destination
// policy, with an empty connection pool.
func newAllowlistedTransport() *http.Transport {
	return newOAuthAllowlistedDiscoveryTransport(oauthDialContext(10*time.Second, network.AllowlistedPrivateDialContext(10*time.Second, privateTargetAllowlist.Load), proxiesFromEnvironment()...))
}

// privateTargetAllowlist holds the operator-approved private hosts and ranges
// (tool_manager_config.oauth_private_allowlist) the OAuth chain may reach for
// an MCP client that was not registered with auth bypassed. Nil permits none.
// Read on every dial, so SetPrivateTargetAllowlist applies to the next
// connection without rebuilding a transport.
var privateTargetAllowlist atomic.Pointer[network.Allowlist]

// SetPrivateTargetAllowlist replaces the private-target allowlist for MCP
// OAuth discovery, registration and token requests. Pass nil to permit only
// public destinations. Build the allowlist with
// network.ValidatePrivateTargetAllowlist.
//
// The allowlist is checked only when a connection is dialed, so the
// allowlisted transport is replaced as well: a keep-alive connection approved
// under the previous list must not serve a later request. Requests already in
// flight finish on the old transport, whose pool no new request draws from.
func SetPrivateTargetAllowlist(allow *network.Allowlist) {
	privateTargetAllowlist.Store(allow)
	if old := oauthAllowlistedDiscoveryTransport.Swap(newAllowlistedTransport()); old != nil {
		old.CloseIdleConnections()
	}
	oauthTLSCache.Lock()
	var toClose []*http.Transport
	for _, entry := range oauthTLSCache.entries {
		if entry.transport != nil {
			toClose = append(toClose, entry.transport)
		}
	}
	oauthTLSCache.entries = nil
	oauthTLSCache.lru.Init()
	oauthTLSCache.Unlock()
	for _, tr := range toClose {
		tr.CloseIdleConnections()
	}
}

// requirePublicTargetKey carries an OAuth request's destination policy on its
// context; see withRequirePublicTarget.
type requirePublicTargetKey struct{}

// withRequirePublicTarget records the destination policy for the OAuth
// requests made under ctx. requirePublicTarget mirrors the owning MCP client's
// RequirePublicTarget: true (registered with auth bypassed) keeps every hop
// public-only; false additionally permits privateTargetAllowlist.
func withRequirePublicTarget(ctx context.Context, requirePublicTarget bool) context.Context {
	return context.WithValue(ctx, requirePublicTargetKey{}, requirePublicTarget)
}

// requirePublicTargetFrom reports the destination policy recorded on ctx. A
// context that records none gets the public-only policy: an OAuth request
// whose MCP client could not be identified must not reach a private address.
func requirePublicTargetFrom(ctx context.Context) bool {
	if ctx == nil {
		return true
	}
	requirePublic, ok := ctx.Value(requirePublicTargetKey{}).(bool)
	return !ok || requirePublic
}

// The context carries a small config handle and the MCP server host, never certificate pools or connections.
type oauthTLSConfigKey struct{}

type oauthTLSContext struct {
	config   *schemas.MCPTLSConfig
	mcpHost  string
	warnOnce *sync.Once
}

func normalizeOAuthHost(host string) string {
	return strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
}

func mcpHostFromURL(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u == nil {
		return ""
	}
	return normalizeOAuthHost(u.Hostname())
}

func withMCPClient(ctx context.Context, client *schemas.MCPClientConfig) context.Context {
	var tlsConfig *schemas.MCPTLSConfig
	var mcpHost string
	if client != nil {
		tlsConfig = client.TLSConfig
		if client.ConnectionString != nil {
			mcpHost = mcpHostFromURL(client.ConnectionString.GetValue())
		}
	}
	ctx = withRequirePublicTarget(ctx, client == nil || client.RequirePublicTarget)
	if tlsConfig == nil {
		if ctx.Value(oauthTLSConfigKey{}) == nil {
			return ctx
		}
		return context.WithValue(ctx, oauthTLSConfigKey{}, (*oauthTLSContext)(nil))
	}
	return context.WithValue(ctx, oauthTLSConfigKey{}, &oauthTLSContext{
		config:   tlsConfig,
		mcpHost:  mcpHost,
		warnOnce: &sync.Once{},
	})
}

func withoutOAuthTLS(ctx context.Context) context.Context {
	if ctx == nil || ctx.Value(oauthTLSConfigKey{}) == nil {
		return ctx
	}
	return context.WithValue(ctx, oauthTLSConfigKey{}, (*oauthTLSContext)(nil))
}

// Keep at most 64 custom TLS policies in an LRU cache. Each transport inherits
// the shared 32-idle-connection limit and 90-second idle timeout. System pool
// copies and PEM parses happen outside the lock, and parse errors are cached too
// so an invalid env.* CA never re-parses on every request.
const maxOAuthTLSTransports = 64

type oauthTLSCacheKey struct {
	base     *http.Transport
	ca       string
	insecure bool
}

type oauthTLSCacheEntry struct {
	key       oauthTLSCacheKey
	rt        http.RoundTripper
	transport *http.Transport
	elem      *list.Element
}

var oauthTLSCache struct {
	sync.Mutex
	entries map[oauthTLSCacheKey]*oauthTLSCacheEntry
	lru     list.List
}

func oauthCachedTransport(base *http.Transport, ca string, insecure bool) http.RoundTripper {
	if !insecure && ca == "" {
		return base
	}
	key := oauthTLSCacheKey{base: base, ca: ca, insecure: insecure}
	oauthTLSCache.Lock()
	if entry := oauthTLSCache.entries[key]; entry != nil {
		oauthTLSCache.lru.MoveToFront(entry.elem)
		oauthTLSCache.Unlock()
		return entry.rt
	}
	oauthTLSCache.Unlock()

	tlsInput := &schemas.MCPTLSConfig{InsecureSkipVerify: insecure}
	if !insecure && ca != "" {
		tlsInput.CACertPEM = schemas.NewSecretVar(ca)
	}
	tlsCfg, err := network.BuildMCPTLSConfig(tlsInput)
	var builtRT http.RoundTripper
	var builtTransport *http.Transport
	if err != nil {
		builtRT = oauthTransportError{err}
	} else {
		builtTransport = base.Clone()
		builtTransport.TLSClientConfig = tlsCfg
		builtRT = builtTransport
	}

	var evictedTransport *http.Transport
	oauthTLSCache.Lock()
	if existing := oauthTLSCache.entries[key]; existing != nil {
		oauthTLSCache.lru.MoveToFront(existing.elem)
		oauthTLSCache.Unlock()
		return existing.rt
	}
	if oauthTLSCache.entries == nil {
		oauthTLSCache.entries = make(map[oauthTLSCacheKey]*oauthTLSCacheEntry)
	}
	if oauthTLSCache.lru.Len() >= maxOAuthTLSTransports {
		if oldestElem := oauthTLSCache.lru.Back(); oldestElem != nil {
			oldest := oldestElem.Value.(*oauthTLSCacheEntry)
			oauthTLSCache.lru.Remove(oldestElem)
			delete(oauthTLSCache.entries, oldest.key)
			evictedTransport = oldest.transport
		}
	}
	entry := &oauthTLSCacheEntry{key: key, rt: builtRT, transport: builtTransport}
	entry.elem = oauthTLSCache.lru.PushFront(entry)
	oauthTLSCache.entries[key] = entry
	oauthTLSCache.Unlock()
	if evictedTransport != nil {
		evictedTransport.CloseIdleConnections()
	}
	return builtRT
}

func oauthTransportWithTLS(base *http.Transport, config *schemas.MCPTLSConfig) http.RoundTripper {
	if config == nil {
		return base
	}
	ca := ""
	if !config.InsecureSkipVerify && config.CACertPEM != nil {
		ca = config.CACertPEM.GetValue()
	}
	return oauthCachedTransport(base, ca, config.InsecureSkipVerify)
}

func oauthTransportForContext(base *http.Transport, tlsCtx *oauthTLSContext) http.RoundTripper {
	if tlsCtx == nil || tlsCtx.config == nil {
		return base
	}
	ca := ""
	if tlsCtx.config.CACertPEM != nil {
		ca = tlsCtx.config.CACertPEM.GetValue()
	}
	if !tlsCtx.config.InsecureSkipVerify {
		return oauthCachedTransport(base, ca, false)
	}
	verified := oauthCachedTransport(base, ca, false)
	if tlsCtx.mcpHost == "" {
		return verified
	}
	return &oauthHostScopedTLS{
		mcpHost:  tlsCtx.mcpHost,
		insecure: oauthCachedTransport(base, "", true),
		verified: verified,
		warnOnce: tlsCtx.warnOnce,
	}
}

// oauthHostScopedTLS applies InsecureSkipVerify only to requests whose host
// matches the MCP client's connection_string host, keeping full certificate
// verification on external authorization servers (such as Okta or Entra).
type oauthHostScopedTLS struct {
	mcpHost  string
	insecure http.RoundTripper
	verified http.RoundTripper
	warnOnce *sync.Once
}

func (r *oauthHostScopedTLS) RoundTrip(req *http.Request) (*http.Response, error) {
	if req != nil && req.URL != nil && normalizeOAuthHost(req.URL.Hostname()) == r.mcpHost {
		warn := func() {
			if logger != nil {
				logger.Warn(fmt.Sprintf("MCP OAuth: skipping TLS verification for %s — do not use in production", r.mcpHost))
			}
		}
		if r.warnOnce != nil {
			r.warnOnce.Do(warn)
		} else {
			warn()
		}
		return r.insecure.RoundTrip(req)
	}
	return r.verified.RoundTrip(req)
}

// An invalid CA must fail the request, never fall back to unconfigured TLS.
type oauthTransportError struct{ err error }

func (t oauthTransportError) RoundTrip(*http.Request) (*http.Response, error) { return nil, t.err }

// oauthDialContext returns guarded with one distinction: a dial addressed to
// an operator-configured proxy (exact host:port, as http.Transport dials it)
// goes straight through. The proxy is trusted configuration, and the
// destination it forwards to has already been checked by oauthProxySelector.
// Every other dial keeps guarded's destination policy, so a destination can
// never be reached directly on an address that policy refuses.
func oauthDialContext(timeout time.Duration, guarded func(ctx context.Context, network, addr string) (net.Conn, error), proxies ...*url.URL) func(ctx context.Context, network, addr string) (net.Conn, error) {
	direct := (&net.Dialer{Timeout: timeout}).DialContext
	trusted := make(map[string]struct{}, len(proxies))
	for _, p := range proxies {
		if p == nil {
			continue
		}
		trusted[proxyDialAddr(p)] = struct{}{}
	}
	return func(ctx context.Context, netw, addr string) (net.Conn, error) {
		if _, ok := trusted[addr]; ok {
			return direct(ctx, netw, addr)
		}
		// The global proxy is configuration that can change at runtime, so it is
		// looked up per dial rather than captured like the environment proxies.
		if factory := network.DefaultHTTPClientFactory(); factory != nil {
			if p := factory.ProxyURLForPurpose(network.ClientPurposeAPI); p != nil && proxyDialAddr(p) == addr {
				return direct(ctx, netw, addr)
			}
		}
		return guarded(ctx, netw, addr)
	}
}

// proxyDialAddr is the host:port http.Transport dials for a proxy URL, with
// the scheme's default port filled in the way the transport does.
func proxyDialAddr(p *url.URL) string {
	if p.Port() != "" {
		return net.JoinHostPort(p.Hostname(), p.Port())
	}
	port := "80"
	if p.Scheme == "https" {
		port = "443"
	}
	return net.JoinHostPort(p.Hostname(), port)
}

// proxiesFromEnvironment parses the proxy URLs http.ProxyFromEnvironment will
// select from, so the dialer can recognise them. Unparseable entries are
// ignored; they would never be selected either.
func proxiesFromEnvironment() []*url.URL {
	var out []*url.URL
	for _, name := range []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy"} {
		raw := strings.TrimSpace(os.Getenv(name))
		if raw == "" {
			continue
		}
		if !strings.Contains(raw, "://") {
			raw = "http://" + raw
		}
		if p, err := url.Parse(raw); err == nil && p.Hostname() != "" {
			out = append(out, p)
		}
	}
	return out
}

// newOAuthDiscoveryTransport builds a transport around dial with bounded idle
// connection settings. Production uses the single shared instance above; a
// test dialer override gets its own transport so it never mutates the shared one.
func newOAuthDiscoveryTransport(dial func(ctx context.Context, network, addr string) (net.Conn, error)) *http.Transport {
	return newOAuthTransportWithProxy(dial, oauthProxySelector(network.DefaultProxyFunc(network.ClientPurposeAPI)))
}

// newOAuthAllowlistedDiscoveryTransport is newOAuthDiscoveryTransport for the
// allowlisted destination policy: its proxy selector also lets through an
// IP-literal destination privateTargetAllowlist permits.
func newOAuthAllowlistedDiscoveryTransport(dial func(ctx context.Context, network, addr string) (net.Conn, error)) *http.Transport {
	return newOAuthTransportWithProxy(dial, oauthAllowlistedProxySelector(network.DefaultProxyFunc(network.ClientPurposeAPI), privateTargetAllowlist.Load))
}

func newOAuthTransportWithProxy(dial func(ctx context.Context, network, addr string) (net.Conn, error), proxy func(*http.Request) (*url.URL, error)) *http.Transport {
	return &http.Transport{
		Proxy:               proxy,
		DialContext:         dial,
		MaxIdleConns:        32,
		MaxIdleConnsPerHost: 4,
		IdleConnTimeout:     90 * time.Second,
		TLSHandshakeTimeout: 10 * time.Second,
	}
}

// oauthProxySelector wraps a proxy chooser (network.DefaultProxyFunc in
// production: the global proxy when it is enabled for API traffic, else the
// environment) so proxy-only installations keep working without losing the
// destination guard. When a proxy is chosen, http.Transport hands DialContext
// the proxy's address rather than the OAuth endpoint's, so the dial-time check
// alone would validate the proxy and let it forward to a blocked target. What
// can be verified without DNS is verified here: an IP-literal destination must
// be public. A hostname is left to the proxy to resolve, which is operator
// configuration, exactly as core/mcp does for MCP connections.
func oauthProxySelector(next func(*http.Request) (*url.URL, error)) func(*http.Request) (*url.URL, error) {
	return func(req *http.Request) (*url.URL, error) {
		proxyURL, err := next(req)
		if err != nil || proxyURL == nil {
			return proxyURL, err
		}
		host := req.URL.Hostname()
		if ip := net.ParseIP(host); ip != nil && !network.IsPublicIP(ip) {
			return nil, fmt.Errorf("blocked proxied connection to non-public address %s", host)
		}
		return proxyURL, nil
	}
}

// oauthAllowlistedProxySelector is oauthProxySelector for the allowlisted
// destination policy: an IP-literal destination must be public, or permitted
// by allow and outside the link-local, metadata and unspecified ranges. A
// hostname is still left to the proxy to resolve.
func oauthAllowlistedProxySelector(next func(*http.Request) (*url.URL, error), allow func() *network.Allowlist) func(*http.Request) (*url.URL, error) {
	return func(req *http.Request) (*url.URL, error) {
		proxyURL, err := next(req)
		if err != nil || proxyURL == nil {
			return proxyURL, err
		}
		if err := network.CheckAllowlistedPrivateLiteral(req.URL.Hostname(), allow()); err != nil {
			return nil, fmt.Errorf("blocked proxied connection: %w", err)
		}
		return proxyURL, nil
	}
}

// NewAdminConfiguredHTTPClient returns a client for an endpoint an authenticated
// administrator configured (such as a trusted identity provider's JWKS): the MCP
// OAuth chain's proxy handling and SSRF guard, honoring the private-target
// allowlist. Build one per request so allowlist changes apply immediately.
func NewAdminConfiguredHTTPClient(timeout time.Duration) *http.Client {
	return newOAuthDiscoveryHTTPClient(withRequirePublicTarget(context.Background(), false), timeout)
}

// requestContext is the context an outbound OAuth request runs under: ctx's
// cancellation and deadline, none of its values. net/http dials on a goroutine
// that can outlive the request and reads values from its context while it
// dials. Handlers pass a *fasthttp.RequestCtx, whose user values are not safe
// for concurrent use, and keep writing them once the call returns. Every value
// this chain needs is read from ctx before the request is built (the
// destination policy, by newOAuthDiscoveryHTTPClient), so dropping them here
// loses nothing.
func requestContext(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return valuelessContext{ctx}
}

// valuelessContext forwards Deadline, Done and Err and answers every Value with nil.
type valuelessContext struct{ context.Context }

func (valuelessContext) Value(any) any { return nil }

// newOAuthDiscoveryHTTPClient returns a client for the OAuth chain whose
// transport applies the destination policy recorded on ctx (see
// requirePublicTargetFrom).
func newOAuthDiscoveryHTTPClient(ctx context.Context, timeout time.Duration) *http.Client {
	transport := oauthDiscoveryTransport
	if !requirePublicTargetFrom(ctx) {
		transport = oauthAllowlistedDiscoveryTransport.Load()
	}
	if testDialContextOverride != nil {
		transport = newOAuthDiscoveryTransport(testDialContextOverride)
	}
	var tlsCtx *oauthTLSContext
	if ctx != nil {
		tlsCtx, _ = ctx.Value(oauthTLSConfigKey{}).(*oauthTLSContext)
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: oauthTransportForContext(transport, tlsCtx),
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			// A 307/308 on the token or registration POST would make Go replay
			// the credential-bearing body at the new location; only discovery
			// GETs may follow a redirect.
			if len(via) > 0 && via[0].Method != http.MethodGet {
				return fmt.Errorf("refusing to follow a redirect for a %s request", via[0].Method)
			}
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

// OAuthMetadata contains discovered OAuth configuration from authorization server
type OAuthMetadata struct {
	AuthorizationURL string   `json:"authorization_endpoint"`
	TokenURL         string   `json:"token_endpoint"`
	RegistrationURL  *string  `json:"registration_endpoint,omitempty"`
	ScopesSupported  []string `json:"scopes_supported,omitempty"`
	Resource         string   `json:"resource,omitempty"`
	Issuer           string   `json:"issuer,omitempty"`
	ResponseTypes    []string `json:"response_types_supported,omitempty"`
	GrantTypes       []string `json:"grant_types_supported,omitempty"`
	TokenAuthMethods []string `json:"token_endpoint_auth_methods_supported,omitempty"`
	SigningAlgs      []string `json:"token_endpoint_auth_signing_alg_values_supported,omitempty"`
	PKCEMethods      []string `json:"code_challenge_methods_supported,omitempty"`
	// Accepts an HTTPS URL to a Client ID Metadata Document as client_id (MCP 2025-11-25+).
	ClientIDMetadataDocumentSupported bool `json:"client_id_metadata_document_supported,omitempty"`
	// Sends iss in authorization responses (RFC 9207).
	IssParameterSupported bool `json:"authorization_response_iss_parameter_supported,omitempty"`

	AuthorizationServers []string `json:"-"` // every authorization server the MCP server advertises; this metadata is the first that answered
}

// ResourceMetadata contains metadata from protected resource
type ResourceMetadata struct {
	Resource             string   `json:"resource,omitempty"`
	AuthorizationServers []string `json:"authorization_servers"`
	ScopesSupported      []string `json:"scopes_supported,omitempty"`
	Scopes               []string `json:"scopes,omitempty"` // Alternative field name
}

// DiscoverOAuthMetadata performs OAuth 2.0 discovery for the given MCP server URL
// Following RFC 8414 (Authorization Server Discovery) and RFC 9728 (Protected Resource Metadata)
//
// Parameters:
//   - ctx: Context for the discovery requests
//   - serverURL: The MCP server URL to discover OAuth configuration from
//   - logger: Logger for discovery progress (can be nil for silent operation)
//
// The discovery process:
// 1. Attempt to connect to MCP server, expect 401 with WWW-Authenticate header
// 2. Parse WWW-Authenticate header for resource_metadata URL and scopes
// 3. Fetch resource metadata to get authorization server URLs
// 4. Try .well-known discovery if resource metadata is not available
// 5. Fetch authorization server metadata from discovered URLs
// 6. Return complete OAuth configuration
func DiscoverOAuthMetadata(ctx context.Context, serverURL string) (*OAuthMetadata, error) {
	return discoverOAuthMetadata(ctx, serverURL, hasAuthorizationEndpoint)
}

// DiscoverTokenEndpointMetadata is DiscoverOAuthMetadata for a token-endpoint-only
// grant such as client_credentials: the authorization server need not publish an
// authorization endpoint.
func DiscoverTokenEndpointMetadata(ctx context.Context, serverURL string) (*OAuthMetadata, error) {
	return discoverOAuthMetadata(ctx, serverURL, hasTokenEndpoint)
}

// discoverOAuthMetadata runs discovery, accepting the first authorization server
// metadata usable accepts.
func discoverOAuthMetadata(ctx context.Context, serverURL string, usable func(*OAuthMetadata) bool) (*OAuthMetadata, error) {
	if logger != nil {
		logger.Debug(fmt.Sprintf("[OAuth Discovery] Starting discovery for server: %s", serverURL))
	}

	// Step 1: Attempt to connect to MCP server, expect 401 with WWW-Authenticate header
	client := newOAuthDiscoveryHTTPClient(ctx, 10*time.Second)

	req, err := http.NewRequestWithContext(requestContext(ctx), "GET", serverURL, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to connect to server: %w", err)
	}
	defer resp.Body.Close()

	logger.Debug(fmt.Sprintf("[OAuth Discovery] Server responded with status: %d", resp.StatusCode))

	// Step 2: Parse WWW-Authenticate header
	wwwAuth := resp.Header.Get("WWW-Authenticate")
	if wwwAuth == "" {
		wwwAuth = resp.Header.Get("www-authenticate")
	}

	resourceMetadataURL, scopesFromHeader := parseWWWAuthenticateHeader(wwwAuth)
	if resourceMetadataURL != "" {
		logger.Debug(fmt.Sprintf("[OAuth Discovery] Found resource_metadata URL: %s", resourceMetadataURL))
	}
	if len(scopesFromHeader) > 0 {
		logger.Debug(fmt.Sprintf("[OAuth Discovery] Found scopes in header: %v", scopesFromHeader))
	}

	// Step 3: Fetch resource metadata if available
	var authServers []string
	var resourceScopes []string
	var resource string

	if resourceMetadataURL != "" {
		authServers, resourceScopes, resource, err = fetchResourceMetadata(ctx, resourceMetadataURL, serverURL)
		if err != nil {
			// Log but continue to well-known discovery
			logger.Warn(fmt.Sprintf("[OAuth Discovery] Failed to fetch resource metadata: %v", err))
		} else {
			logger.Debug(fmt.Sprintf("[OAuth Discovery] Found %d authorization servers from resource metadata", len(authServers)))
		}
	}

	// Step 4: Try well-known discovery if no resource metadata
	if len(authServers) == 0 {
		logger.Debug("[OAuth Discovery] Attempting .well-known discovery")
		authServers, resourceScopes, resource, err = attemptWellKnownDiscovery(ctx, serverURL)
		if err != nil {
			return nil, fmt.Errorf("OAuth discovery failed: %w", err)
		}
		logger.Debug(fmt.Sprintf("[OAuth Discovery] Found %d authorization servers from .well-known", len(authServers)))
	}

	// Step 5: Fetch authorization server metadata
	metadata, err := fetchAuthorizationServerMetadata(ctx, authServers, usable)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch authorization server metadata: %w", err)
	}
	metadata.AuthorizationServers = authServers

	// Step 6: Merge scopes (priority: header > resource metadata > discovered)
	if len(scopesFromHeader) > 0 {
		metadata.ScopesSupported = scopesFromHeader
	} else if len(resourceScopes) > 0 {
		metadata.ScopesSupported = resourceScopes
	}
	// The resource indicator comes only from protected resource metadata that
	// matched serverURL; a resource field in the authorization server's own
	// metadata is not part of RFC 8414 and is ignored.
	metadata.Resource = resource

	logger.Debug(fmt.Sprintf("[OAuth Discovery] Successfully discovered OAuth metadata for %s", serverURL))
	logger.Debug(fmt.Sprintf("[OAuth Discovery] Authorization URL: %s", metadata.AuthorizationURL))
	logger.Debug(fmt.Sprintf("[OAuth Discovery] Token URL: %s", metadata.TokenURL))
	if metadata.RegistrationURL != nil {
		logger.Debug(fmt.Sprintf("[OAuth Discovery] Registration URL: %s", *metadata.RegistrationURL))
	}
	logger.Debug(fmt.Sprintf("[OAuth Discovery] Scopes: %v", metadata.ScopesSupported))

	return metadata, nil
}

// parseWWWAuthenticateHeader extracts resource_metadata URL and scopes from WWW-Authenticate header
// Example header: Bearer resource_metadata="https://example.com/.well-known/oauth-protected-resource", scope="read write"
func parseWWWAuthenticateHeader(header string) (resourceMetadataURL string, scopes []string) {
	if header == "" {
		return "", nil
	}

	// Extract parameters from header
	// Pattern matches: param_name="value" or param_name=value
	paramPattern := regexp.MustCompile(`([a-zA-Z0-9_]+)\s*=\s*"?([^",]+)"?`)
	matches := paramPattern.FindAllStringSubmatch(header, -1)

	params := make(map[string]string)
	for _, match := range matches {
		if len(match) == 3 {
			params[strings.ToLower(match[1])] = strings.TrimSpace(match[2])
		}
	}

	resourceMetadataURL = params["resource_metadata"]

	if scopeValue := params["scope"]; scopeValue != "" {
		scopes = strings.Fields(scopeValue)
	}

	return resourceMetadataURL, scopes
}

// fetchResourceMetadata fetches OAuth metadata from resource metadata endpoint (RFC 9728).
// Per RFC 9728 section 3.3 the document is used only when its resource identifies
// serverURL (see resourceMatchesServerURL); a document with no resource identifies
// nothing. Otherwise an error is returned and the caller falls back to the next
// discovery source.
func fetchResourceMetadata(ctx context.Context, metadataURL, serverURL string) ([]string, []string, string, error) {
	client := newOAuthDiscoveryHTTPClient(ctx, 10*time.Second)

	req, err := http.NewRequestWithContext(requestContext(ctx), "GET", metadataURL, nil)
	if err != nil {
		return nil, nil, "", err
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, nil, "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, nil, "", fmt.Errorf("unexpected status %d from resource metadata endpoint", resp.StatusCode)
	}

	var data ResourceMetadata
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		return nil, nil, "", fmt.Errorf("failed to decode resource metadata: %w", err)
	}
	if !resourceMatchesServerURL(data.Resource, serverURL) {
		// DiscoverOAuthMetadata logs this at Warn: keep only scheme, host and path, since
		// an MCP URL can carry an API key in its query.
		return nil, nil, "", fmt.Errorf("resource metadata resource %q does not match server URL %q",
			providerUtils.RedactURLForError(data.Resource), providerUtils.RedactURLForError(serverURL))
	}

	// Use scopes_supported first, fall back to scopes
	scopes := data.ScopesSupported
	if len(scopes) == 0 {
		scopes = data.Scopes
	}

	return data.AuthorizationServers, scopes, data.Resource, nil
}

// attemptWellKnownDiscovery tries standard .well-known endpoints for protected resource discovery
func attemptWellKnownDiscovery(ctx context.Context, serverURL string) ([]string, []string, string, error) {
	// Parse server URL to get base and path
	base, path := splitURL(serverURL)
	if base == "" {
		return nil, nil, "", fmt.Errorf("invalid server URL: %s", serverURL)
	}

	// Try different well-known locations
	var candidateURLs []string
	if path != "" {
		candidateURLs = append(candidateURLs, fmt.Sprintf("%s/.well-known/oauth-protected-resource/%s", base, path))
	}
	candidateURLs = append(candidateURLs, fmt.Sprintf("%s/.well-known/oauth-protected-resource", base))

	logger.Debug(fmt.Sprintf("[OAuth Discovery] Trying %d .well-known URLs", len(candidateURLs)))

	for _, candidateURL := range candidateURLs {
		logger.Debug(fmt.Sprintf("[OAuth Discovery] Trying: %s", candidateURL))
		authServers, scopes, resource, err := fetchResourceMetadata(ctx, candidateURL, serverURL)
		if err == nil && len(authServers) > 0 {
			logger.Debug(fmt.Sprintf("[OAuth Discovery] Found metadata at: %s", candidateURL))
			return authServers, scopes, resource, nil
		}
	}

	// Fallback: assume server base is the authorization server
	logger.Debug(fmt.Sprintf("[OAuth Discovery] No .well-known found, assuming server base is auth server: %s", base))
	return []string{base}, nil, "", nil
}

// fetchAuthorizationServerMetadata fetches OAuth endpoints from authorization server(s)
// Tries multiple authorization servers until one succeeds
func fetchAuthorizationServerMetadata(ctx context.Context, authServers []string, usable func(*OAuthMetadata) bool) (*OAuthMetadata, error) {
	var lastErr error
	for _, issuer := range authServers {
		logger.Debug(fmt.Sprintf("[OAuth Discovery] Fetching metadata from authorization server: %s", issuer))
		metadata, err := fetchSingleAuthServerMetadata(ctx, issuer, usable, true)
		if err == nil && metadata != nil {
			logger.Debug(fmt.Sprintf("[OAuth Discovery] Successfully fetched metadata from: %s", issuer))
			return metadata, nil
		}
		logger.Debug(fmt.Sprintf("[OAuth Discovery] Failed to fetch from %s: %v", issuer, err))
		lastErr = err
	}
	if lastErr != nil {
		return nil, fmt.Errorf("failed to fetch metadata from any authorization server: %w", lastErr)
	}
	return nil, fmt.Errorf("failed to fetch metadata from any authorization server")
}

// hasAuthorizationEndpoint accepts metadata an interactive sign-in can use.
func hasAuthorizationEndpoint(m *OAuthMetadata) bool { return m.AuthorizationURL != "" }

// hasTokenEndpoint accepts metadata a token-endpoint-only grant, such as
// redeeming an ID-JAG, can use: a server that only does that may publish no
// authorization endpoint.
func hasTokenEndpoint(m *OAuthMetadata) bool { return m.TokenURL != "" }

// fetchSingleAuthServerMetadata tries multiple well-known endpoints for a single authorization server
// and returns the first document usable accepts. Implements RFC 8414 discovery; strictIssuer skips a
// document naming another issuer (callers that check the issuer themselves pass false).
func fetchSingleAuthServerMetadata(ctx context.Context, issuer string, usable func(*OAuthMetadata) bool, strictIssuer bool) (*OAuthMetadata, error) {
	base, path := splitURL(issuer)
	if base == "" {
		return nil, fmt.Errorf("invalid issuer URL: %s", issuer)
	}

	// Try different well-known endpoint patterns
	var candidateURLs []string
	if path != "" {
		candidateURLs = append(candidateURLs,
			fmt.Sprintf("%s/.well-known/oauth-authorization-server/%s", base, path),
			fmt.Sprintf("%s/.well-known/openid-configuration/%s", base, path),
			// OpenID Connect Discovery appends to the issuer's path (Keycloak realms, Entra tenants).
			strings.TrimSuffix(issuer, "/")+"/.well-known/openid-configuration",
		)
	}
	candidateURLs = append(candidateURLs,
		fmt.Sprintf("%s/.well-known/oauth-authorization-server", base),
		fmt.Sprintf("%s/.well-known/openid-configuration", base),
		strings.TrimSuffix(issuer, "/"), // Try the issuer URL itself
	)

	client := newOAuthDiscoveryHTTPClient(ctx, 10*time.Second)

	var mismatch error
	for _, candidateURL := range candidateURLs {
		logger.Debug(fmt.Sprintf("[OAuth Discovery] Trying metadata endpoint: %s", candidateURL))
		req, err := http.NewRequestWithContext(requestContext(ctx), "GET", candidateURL, nil)
		if err != nil {
			continue
		}

		resp, err := client.Do(req)
		if err != nil {
			continue
		}

		if resp.StatusCode == http.StatusOK {
			var metadata OAuthMetadata
			bodyBytes, err := io.ReadAll(resp.Body)
			resp.Body.Close()

			if err != nil {
				continue
			}

			if err := json.Unmarshal(bodyBytes, &metadata); err == nil && usable(&metadata) {
				// RFC 8414 3.3: metadata naming another issuer must not be used.
				if strictIssuer && metadata.Issuer != issuer {
					mismatch = fmt.Errorf("%w: metadata at %s names issuer %q, expected %q", ErrIssuerMismatch, candidateURL, metadata.Issuer, issuer)
					continue
				}
				logger.Debug(fmt.Sprintf("[OAuth Discovery] Valid metadata found at: %s", candidateURL))
				return &metadata, nil
			}
		} else {
			resp.Body.Close()
		}
	}

	if mismatch != nil {
		return nil, mismatch
	}
	return nil, fmt.Errorf("no valid metadata found for issuer: %s", issuer)
}

// resourceMatchesServerURL reports whether a protected resource metadata resource
// identifies serverURL: same scheme, host and port (case and default ports
// normalized), and a path equal to serverURL's path or a path-segment prefix of it.
// A resource carrying a query must carry serverURL's exact query; one without a
// query matches regardless of serverURL's. An empty resource, or one carrying a
// fragment or userinfo, never matches.
func resourceMatchesServerURL(resource, serverURL string) bool {
	res, err := url.Parse(strings.TrimSpace(resource))
	if err != nil || res.Fragment != "" || res.User != nil {
		return false
	}
	srv, err := url.Parse(strings.TrimSpace(serverURL))
	if err != nil {
		return false
	}
	scheme := strings.ToLower(res.Scheme)
	if scheme == "" || scheme != strings.ToLower(srv.Scheme) {
		return false
	}
	if !strings.EqualFold(res.Hostname(), srv.Hostname()) || res.Hostname() == "" {
		return false
	}
	if normalizedPort(res, scheme) != normalizedPort(srv, scheme) {
		return false
	}
	if res.RawQuery != "" && res.RawQuery != srv.RawQuery {
		return false
	}
	resPath := strings.TrimSuffix(res.EscapedPath(), "/")
	srvPath := strings.TrimSuffix(srv.EscapedPath(), "/")
	return resPath == "" || resPath == srvPath || strings.HasPrefix(srvPath, resPath+"/")
}

// normalizedPort returns u's port, or the default port for scheme when u has none.
func normalizedPort(u *url.URL, scheme string) string {
	if port := u.Port(); port != "" {
		return port
	}
	switch scheme {
	case "https":
		return "443"
	case "http":
		return "80"
	}
	return ""
}

// splitURL splits a URL into base (scheme://host) and path
func splitURL(urlStr string) (base, path string) {
	// Parse URL
	parsedURL, err := url.Parse(urlStr)
	if err != nil {
		return "", ""
	}

	// Build base URL (scheme + host)
	base = fmt.Sprintf("%s://%s", parsedURL.Scheme, parsedURL.Host)

	// Get path without leading slash
	path = strings.TrimPrefix(parsedURL.Path, "/")

	return base, path
}

// GeneratePKCEChallenge generates code_verifier and code_challenge for PKCE (RFC 7636)
// Returns:
//   - verifier: Random 128-character string (stored securely, never sent to server)
//   - challenge: SHA256 hash of verifier, base64url encoded (sent in authorization request)
func GeneratePKCEChallenge() (verifier, challenge string, err error) {
	// Generate random 43-128 character string (we use 128 for maximum entropy)
	const charset = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-._~"
	const length = 128

	// Use crypto/rand for secure random generation
	randomBytes := make([]byte, length)
	if _, err := rand.Read(randomBytes); err != nil {
		return "", "", fmt.Errorf("failed to generate random bytes: %w", err)
	}

	// Convert to allowed charset
	b := make([]byte, length)
	for i := range b {
		b[i] = charset[int(randomBytes[i])%len(charset)]
	}
	verifier = string(b)

	// Generate SHA256 hash and base64url encode
	hash := sha256.Sum256([]byte(verifier))
	challenge = base64.RawURLEncoding.EncodeToString(hash[:])

	logger.Debug("[OAuth PKCE] Generated code_verifier and code_challenge")

	return verifier, challenge, nil
}

// ValidatePKCEChallenge validates that a code_verifier matches the expected code_challenge
// Used during testing or debugging
func ValidatePKCEChallenge(verifier, challenge string) bool {
	hash := sha256.Sum256([]byte(verifier))
	expectedChallenge := base64.RawURLEncoding.EncodeToString(hash[:])
	return expectedChallenge == challenge
}

// DynamicClientRegistrationRequest represents the client registration request (RFC 7591)
type DynamicClientRegistrationRequest struct {
	ClientName              string   `json:"client_name"`
	RedirectURIs            []string `json:"redirect_uris"`
	GrantTypes              []string `json:"grant_types"`
	ResponseTypes           []string `json:"response_types"`
	TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
	ApplicationType         string   `json:"application_type,omitempty"` // OIDC: "web" or "native"; MCP requires it (SEP-837)
	Scope                   string   `json:"scope,omitempty"`
	LogoURI                 string   `json:"logo_uri,omitempty"`
	ClientURI               string   `json:"client_uri,omitempty"`
	Contacts                []string `json:"contacts,omitempty"`
}

// DynamicClientRegistrationResponse represents the server's response (RFC 7591)
type DynamicClientRegistrationResponse struct {
	ClientID                string `json:"client_id"`
	ClientSecret            string `json:"client_secret,omitempty"`
	ClientIDIssuedAt        int64  `json:"client_id_issued_at,omitempty"`
	ClientSecretExpiresAt   int64  `json:"client_secret_expires_at,omitempty"`
	RegistrationAccessToken string `json:"registration_access_token,omitempty"`
	RegistrationClientURI   string `json:"registration_client_uri,omitempty"`
}

// registerDynamicClient registers Bifrost as an OAuth client at
// registrationURL and returns the issued credentials.
//
// Shared by the two places a registration is obtained: the one-time bootstrap
// in InitiateOAuthFlow (no client_id was supplied), and ReregisterDynamicClient
// replacing a registration the provider no longer honors. Sharing it is what
// keeps grant_types, response_types and the auth method identical between the
// two, so a replacement is never rejected at the token step for metadata that
// has nothing to do with why it was re-issued.
//
// redirectURI is the exception, and is the caller's to choose: it has to be the
// one the consent FOLLOWING this registration presents, because that is what
// the provider checks the authorize request against. Matching an earlier
// registration's URI is only correct while the external URL has not changed
// since; see ReregisterDynamicClient.
func registerDynamicClient(ctx context.Context, registrationURL, redirectURI string, scopes []string, identity ClientIdentity) (clientID, clientSecret *schemas.SecretVar, err error) {
	if identity.Name == "" {
		identity.Name = ClientName
	}
	regReq := &DynamicClientRegistrationRequest{
		ClientName:              identity.Name,
		ClientURI:               identity.URI,
		LogoURI:                 identity.LogoURI,
		RedirectURIs:            []string{redirectURI},
		GrantTypes:              []string{"authorization_code", "refresh_token"},
		ResponseTypes:           []string{"code"},
		TokenEndpointAuthMethod: "none", // Public client with PKCE (no client secret needed)
		ApplicationType:         ApplicationTypeFor(redirectURI),
	}
	if len(scopes) > 0 {
		regReq.Scope = strings.Join(scopes, " ")
	}

	regResp, err := RegisterDynamicClient(ctx, registrationURL, regReq)
	if err != nil {
		return nil, nil, err
	}

	// Literal values, not NewSecretVar: these are opaque strings from an
	// external authorization server's registration response, and NewSecretVar
	// would parse an "env."/"vault." prefix as a reference — a registered
	// client_id/client_secret happening to start with one of those prefixes
	// would then resolve a local deployment secret instead of being stored
	// as-is.
	//
	// SecretType is set rather than left zero because SecretVar.Equals compares
	// it, and a row read back from the store always carries plain_text. Left
	// zero, a client_id identical to the stored one compares unequal, so
	// RotateMCPOAuthConfig sees a rotation where there is none and cascades
	// every bound token to needs_reauth over a provider that simply handed back
	// the registration it already held.
	return &schemas.SecretVar{Val: regResp.ClientID, SecretType: schemas.SecretTypePlainText},
		&schemas.SecretVar{Val: regResp.ClientSecret, SecretType: schemas.SecretTypePlainText}, // May be empty for public clients
		nil
}

// ClientName is Bifrost's default client_name in DCR and its Client ID Metadata Document.
const ClientName = "Bifrost MCP Gateway"

// ClientIdentity is how Bifrost presents itself to upstream authorization servers, in DCR and its
// Client ID Metadata Document. Empty fields use the defaults.
type ClientIdentity struct {
	Name    string // client_name
	URI     string // client_uri
	LogoURI string // logo_uri
}

// IsClientMetadataURL reports whether clientID is a Client ID Metadata Document URL.
func IsClientMetadataURL(clientID string) bool {
	u, err := url.Parse(clientID)
	// url.Parse lowercases the scheme, which is case-insensitive (RFC 3986 §3.1).
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Fragment != "" || strings.Contains(clientID, "#") {
		return false
	}
	if u.Path == "" || u.Path == "/" {
		return false
	}
	// Only dot segments are refused; trailing and doubled slashes are valid (u.Path is decoded).
	for _, segment := range strings.Split(u.Path, "/") {
		if segment == "." || segment == ".." {
			return false
		}
	}
	return true
}

// clientMetadataDocumentID returns documentURL if it can be used as the client_id, else "".
func clientMetadataDocumentID(documentURL string, supported bool) string {
	if !supported || !IsClientMetadataURL(documentURL) || ApplicationTypeFor(documentURL) == "native" {
		return ""
	}
	return documentURL
}

// metadataForTokenURL discovers serverURL's authorization server metadata for hand-entered
// endpoints, or nil when it fails or names another token endpoint than tokenURL.
func metadataForTokenURL(ctx context.Context, serverURL, tokenURL string) *OAuthMetadata {
	metadata, err := DiscoverOAuthMetadata(ctx, serverURL)
	if err != nil {
		logger.Debug(fmt.Sprintf("[OAuth Discovery] Could not read the authorization server metadata for hand-entered endpoints: %v", err))
		return nil
	}
	if !sameTokenEndpoint(metadata.TokenURL, tokenURL) {
		return nil
	}
	return metadata
}

func sameTokenEndpoint(a, b string) bool {
	return strings.TrimSuffix(a, "/") == strings.TrimSuffix(b, "/")
}

// ApplicationTypeFor returns "native" for a loopback redirectURI, else "web" (SEP-837).
func ApplicationTypeFor(redirectURI string) string {
	if u, err := url.Parse(redirectURI); err == nil {
		host := u.Hostname()
		if strings.EqualFold(host, "localhost") {
			return "native"
		}
		if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
			return "native"
		}
	}
	return "web"
}

// RegisterDynamicClient performs dynamic client registration with the OAuth provider (RFC 7591)
// This allows Bifrost to automatically register as an OAuth client without manual setup.
//
// Parameters:
//   - ctx: Context for the registration request
//   - registrationURL: The registration endpoint (discovered or user-provided)
//   - req: Client registration details
//
// Returns client_id and optional client_secret that can be used for OAuth flows.
func RegisterDynamicClient(ctx context.Context, registrationURL string, req *DynamicClientRegistrationRequest) (*DynamicClientRegistrationResponse, error) {
	logger.Debug(fmt.Sprintf("[Dynamic Registration] Registering client at: %s", registrationURL))
	logger.Debug(fmt.Sprintf("[Dynamic Registration] Client name: %s, Redirect URIs: %v", req.ClientName, req.RedirectURIs))

	// Serialize request
	reqBody, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal registration request: %w", err)
	}

	// Create HTTP request
	httpReq, err := http.NewRequestWithContext(requestContext(ctx), "POST", registrationURL, strings.NewReader(string(reqBody)))
	if err != nil {
		return nil, fmt.Errorf("failed to create registration request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json")

	// Send request
	client := newOAuthDiscoveryHTTPClient(ctx, 15*time.Second)
	resp, err := client.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("registration request failed: %w", err)
	}
	defer resp.Body.Close()

	// Read response
	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read registration response: %w", err)
	}

	// Check status code (201 Created or 200 OK are both valid per RFC 7591)
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		logger.Error(fmt.Sprintf("[Dynamic Registration] Failed with status %d: %s", resp.StatusCode, string(respBody)))
		// A 4xx is the provider understanding the request and refusing it,
		// which the caller may be able to act on; anything else is the
		// provider failing. See ErrDynamicRegistrationRejected.
		if resp.StatusCode >= 400 && resp.StatusCode < 500 {
			return nil, fmt.Errorf("registration failed with status %d: %s: %w", resp.StatusCode, string(respBody), ErrDynamicRegistrationRejected)
		}
		return nil, fmt.Errorf("registration failed with status %d: %s", resp.StatusCode, string(respBody))
	}

	// Parse response
	var regResp DynamicClientRegistrationResponse
	if err := json.Unmarshal(respBody, &regResp); err != nil {
		return nil, fmt.Errorf("failed to parse registration response: %w", err)
	}

	// Validate response
	if regResp.ClientID == "" {
		return nil, fmt.Errorf("registration response missing client_id")
	}

	logger.Debug(fmt.Sprintf("[Dynamic Registration] Successfully registered client_id: %s", regResp.ClientID))
	if regResp.ClientSecret != "" {
		logger.Debug("[Dynamic Registration] Client secret provided by server")
	} else {
		logger.Debug("[Dynamic Registration] No client secret provided (public client)")
	}

	return &regResp, nil
}
