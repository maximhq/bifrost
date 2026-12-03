package utils

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"hash/fnv"
	"net"
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/valyala/fasthttp"
)

// A proxy pool (proxy_config type "pool") spreads a provider's requests over several
// exits. An exit is a complete proxy of its own, usually another machine's, and every
// exit is one egress address. A request, and each of its retries, leaves through the
// exit the pool's strategy picks.
//
// fasthttp pools connections per host, so a connection opened through one exit cannot
// carry a request meant for another. egressTransport keeps a separate HostClient, with
// its own connections, for each exit, and hands every request to the HostClient of its
// exit. The outer client never dials and never holds a connection of its own.

// poolRotations holds one round-robin counter per pool, so every client built from the
// same pool draws from one rotation. Pools are keyed by a hash of their persisted form,
// which carries the same secrets as the config, so no secret is kept in the key.
var poolRotations sync.Map // [32]byte -> *atomic.Uint64

func poolRotation(pool *schemas.ProxyConfig) *atomic.Uint64 {
	data, _ := pool.MarshalForStorage()
	key := sha256.Sum256(data)
	counter, _ := poolRotations.LoadOrStore(key, new(atomic.Uint64))
	return counter.(*atomic.Uint64)
}

// poolExitIndex returns the exit one request leaves through. Sticky pools hash the session
// id, so a session keeps its exit; requests without one, and round-robin pools, advance the
// rotation.
func poolExitIndex(strategy schemas.PoolStrategy, sessionID string, exits int, rotation *atomic.Uint64) int {
	if exits <= 1 {
		return 0
	}
	if strategy == schemas.PoolSessionSticky && sessionID != "" {
		h := fnv.New32a()
		_, _ = h.Write([]byte(sessionID))
		return int(h.Sum32() % uint32(exits))
	}
	return int((rotation.Add(1) - 1) % uint64(exits))
}

// sessionIDOf returns the session id a request carries on ctx, or "".
func sessionIDOf(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	sessionID, _ := ctx.Value(schemas.BifrostContextKeySessionID).(string)
	return sessionID
}

// resolvePoolExit returns the proxy configuration one request leaves through: the exit a
// pool picks for it, or proxyConfig itself when it is not a pool.
func resolvePoolExit(proxyConfig *schemas.ProxyConfig, sessionID string) *schemas.ProxyConfig {
	if proxyConfig == nil || proxyConfig.Type != schemas.PoolProxy || proxyConfig.ValidatePool() != nil {
		return proxyConfig
	}
	i := poolExitIndex(proxyConfig.Strategy, sessionID, len(proxyConfig.Exits), poolRotation(proxyConfig))
	return proxyConfig.Exits[i].Proxy()
}

// StickyPoolExit names the exit a session_sticky pool sends the session ctx carries through.
// generation names the pool itself (a hash of its stored form) and is "" when proxyConfig is
// not a valid session_sticky pool; exit is generation plus the exit's index, and "" as well when
// ctx has no session id. Callers that cache connections across requests (the WebSocket pool)
// file them under exit, so a session is never handed a connection another session opened
// through another exit, and drop connections whose generation is no longer the pool's.
func StickyPoolExit(ctx context.Context, proxyConfig *schemas.ProxyConfig) (generation, exit string) {
	if proxyConfig == nil || proxyConfig.Type != schemas.PoolProxy || proxyConfig.Strategy != schemas.PoolSessionSticky || proxyConfig.ValidatePool() != nil {
		return "", ""
	}
	data, _ := proxyConfig.MarshalForStorage()
	generation = fmt.Sprintf("%x", sha256.Sum256(data))
	sessionID := sessionIDOf(ctx)
	if sessionID == "" {
		return generation, ""
	}
	i := poolExitIndex(proxyConfig.Strategy, sessionID, len(proxyConfig.Exits), nil)
	return generation, fmt.Sprintf("%s/%d", generation, i)
}

// egressExit is one exit of a pool as the fasthttp stack sees it.
type egressExit struct {
	// dial reaches a target through the exit. nil dials directly until ConfigureDialer
	// (or directForLocalTargets) wraps it.
	dial fasthttp.DialFunc
	// caPEM is the exit's CA, trusted for targets reached through it.
	caPEM string
}

// egressTransport is the fasthttp RoundTripper of a pool client. It is installed in place
// of contextTransport, which it uses for every exit.
type egressTransport struct {
	strategy schemas.PoolStrategy
	rotation *atomic.Uint64
	exits    []egressExit
	direct   fasthttp.RoundTripper
	// clients maps the settings an outer HostClient carries to the per-exit HostClients
	// built from them (*egressClients).
	clients sync.Map // exitSettings -> *egressClients
}

type egressClients struct {
	once  sync.Once
	hosts []*fasthttp.HostClient
}

// exitSettings are the HostClient settings an exit's connections depend on. Exit clients
// are keyed by them, not by the outer HostClient that sent the request: fasthttp deletes an
// outer HostClient that holds no connection, which an egress outer never does, so a key on
// the outer would rebuild every exit's connection pool on each cleanup pass and leak the old
// ones. Clients with the same settings (a pooled client and its streaming or large-response
// clones, where they differ) share the exits.
type exitSettings struct {
	addr                          string
	isTLS                         bool
	tlsConfig                     *tls.Config
	maxConns                      int
	maxConnDuration               time.Duration
	maxIdleConnDuration           time.Duration
	maxConnWaitTimeout            time.Duration
	connPoolStrategy              fasthttp.ConnPoolStrategyType
	readBufferSize                int
	writeBufferSize               int
	readTimeout                   time.Duration
	writeTimeout                  time.Duration
	maxResponseBodySize           int
	disableHeaderNamesNormalizing bool
}

func settingsOf(hc *fasthttp.HostClient) exitSettings {
	return exitSettings{
		addr:                          hc.Addr,
		isTLS:                         hc.IsTLS,
		tlsConfig:                     hc.TLSConfig,
		maxConns:                      hc.MaxConns,
		maxConnDuration:               hc.MaxConnDuration,
		maxIdleConnDuration:           hc.MaxIdleConnDuration,
		maxConnWaitTimeout:            hc.MaxConnWaitTimeout,
		connPoolStrategy:              hc.ConnPoolStrategy,
		readBufferSize:                hc.ReadBufferSize,
		writeBufferSize:               hc.WriteBufferSize,
		readTimeout:                   hc.ReadTimeout,
		writeTimeout:                  hc.WriteTimeout,
		maxResponseBodySize:           hc.MaxResponseBodySize,
		disableHeaderNamesNormalizing: hc.DisableHeaderNamesNormalizing,
	}
}

// RoundTrip sends the request through the HostClient of the exit it picks. The outer
// HostClient has already prepared the request and response, so the exit's own transport
// only needs its connection. A stale pooled connection is retried by the outer client,
// which picks the next exit for the retry.
func (t *egressTransport) RoundTrip(outer *fasthttp.HostClient, req *fasthttp.Request, resp *fasthttp.Response) (bool, error) {
	hosts := t.hostClientsFor(settingsOf(outer))
	i := poolExitIndex(t.strategy, sessionIDOf(lookupRequestContext(req)), len(hosts), t.rotation)
	return t.direct.RoundTrip(hosts[i], req, resp)
}

// hostClientsFor returns the per-exit HostClients for settings, building them on first use.
func (t *egressTransport) hostClientsFor(settings exitSettings) []*fasthttp.HostClient {
	v, ok := t.clients.Load(settings)
	if !ok {
		v, _ = t.clients.LoadOrStore(settings, &egressClients{})
	}
	clients := v.(*egressClients)
	clients.once.Do(func() {
		clients.hosts = make([]*fasthttp.HostClient, len(t.exits))
		for i := range t.exits {
			clients.hosts[i] = t.newExitHostClient(settings, i)
		}
	})
	return clients.hosts
}

// newExitHostClient builds the HostClient that dials through exit i with settings.
func (t *egressTransport) newExitHostClient(s exitSettings, i int) *fasthttp.HostClient {
	exit := t.exits[i]
	dial := exit.dial
	if dial == nil {
		dial = directDial(s.readTimeout)
	}
	tlsConfig := s.tlsConfig
	if exit.caPEM != "" {
		tlsConfig = tlsWithExtraRoots(tlsConfig, exit.caPEM)
	}
	return &fasthttp.HostClient{
		Addr:                          s.addr,
		IsTLS:                         s.isTLS,
		TLSConfig:                     tlsConfig,
		Dial:                          dial,
		MaxConns:                      s.maxConns,
		MaxConnDuration:               s.maxConnDuration,
		MaxIdleConnDuration:           s.maxIdleConnDuration,
		MaxConnWaitTimeout:            s.maxConnWaitTimeout,
		ConnPoolStrategy:              s.connPoolStrategy,
		ReadBufferSize:                s.readBufferSize,
		WriteBufferSize:               s.writeBufferSize,
		ReadTimeout:                   s.readTimeout,
		WriteTimeout:                  s.writeTimeout,
		MaxResponseBodySize:           s.maxResponseBodySize,
		DisableHeaderNamesNormalizing: s.disableHeaderNamesNormalizing,
	}
}

// wrapDials replaces every exit's dial with wrap(dial), which is how ConfigureDialer and
// the auth client's direct-for-local rule reach the exits.
func (t *egressTransport) wrapDials(wrap func(fasthttp.DialFunc) fasthttp.DialFunc) {
	for i := range t.exits {
		t.exits[i].dial = wrap(t.exits[i].dial)
	}
}

// configurePool gives client a proxy pool: each exit is configured as the proxy it names,
// and client sends each request through the exit the pool picks. An exit that cannot be
// set up fails its requests. It never quietly leaves through another address.
func configurePool(client *fasthttp.Client, pool *schemas.ProxyConfig, logger schemas.Logger, schemeFor func(addr string) string) *fasthttp.Client {
	if err := pool.ValidatePool(); err != nil {
		getLogger().Error(err.Error())
		client.Dial = dialErrorFunc(err.Error())
		return client
	}
	t := &egressTransport{
		strategy: pool.Strategy,
		rotation: poolRotation(pool),
		exits:    make([]egressExit, len(pool.Exits)),
		direct:   NewContextTransport(),
	}
	for i := range pool.Exits {
		exit := pool.Exits[i].Proxy()
		probe := configureProxy(&fasthttp.Client{}, exit, logger, schemeFor)
		dial := probe.Dial
		if dial == nil && exit.Type != schemas.NoProxy {
			dial = dialErrorFunc(fmt.Sprintf("invalid proxy configuration: pool exit %d (%s) did not set up its proxy", i, exit.Type))
		}
		caPEM := exit.CACertPEM.GetValue()
		if caPEM != "" {
			if _, err := createTLSConfigWithCA(caPEM); err != nil {
				dial = dialErrorFunc(fmt.Sprintf("invalid proxy configuration: pool exit %d has an invalid CA certificate: %v", i, err))
				caPEM = ""
			}
		}
		t.exits[i] = egressExit{dial: dial, caPEM: caPEM}
	}
	client.Transport = t
	return client
}

// directDial dials without any proxy. It serves exits that ConfigureDialer never wrapped.
func directDial(timeout time.Duration) fasthttp.DialFunc {
	dialer := &net.Dialer{Timeout: timeout}
	return func(addr string) (net.Conn, error) {
		return dialer.Dial("tcp", addr)
	}
}

// tlsWithExtraRoots returns base's TLS settings, trusting caPEM as well. base is not modified.
func tlsWithExtraRoots(base *tls.Config, caPEM string) *tls.Config {
	cfg := &tls.Config{MinVersion: tls.VersionTLS12}
	var roots *x509.CertPool
	if base != nil {
		cfg = base.Clone()
		roots = base.RootCAs
	}
	if roots == nil {
		if system, err := x509.SystemCertPool(); err == nil {
			roots = system
		} else {
			roots = x509.NewCertPool()
		}
	} else {
		roots = roots.Clone()
	}
	roots.AppendCertsFromPEM([]byte(caPEM))
	cfg.RootCAs = roots
	return cfg
}

// netHTTPPool builds the net/http proxy of a pool: each request is sent through the proxy of
// the exit the pool picks for it. A direct exit yields no proxy. net/http keeps connections
// per proxy URL, so requests of different exits never share a connection. Every exit must
// share its proxy TLS settings, because one transport serves all of them.
//
// https:// proxies are refused: DialHTTPSProxyWithHopTLS hides them from net/http (the
// selector answers "no proxy" and the tunnel is opened in DialContext), so their
// connections would be pooled by target and shared with other exits and with direct ones.
// An exit that cannot be set up (an invalid proxy, or an http or socks5 exit without a URL)
// fails the requests routed to it, as on the fasthttp stack: net/http aborts a request
// before dialing when the selector returns an error, so other exits keep working.
func netHTTPPool(pool *schemas.ProxyConfig) (func(*http.Request) (*url.URL, error), *tls.Config, *tls.Config, error) {
	if err := pool.ValidatePool(); err != nil {
		return nil, nil, nil, err
	}
	exits := make([]func(*http.Request) (*url.URL, error), len(pool.Exits))
	var targetTLS, hopTLS *tls.Config
	var tlsKey string
	tlsSet := false
	for i := range pool.Exits {
		exit := pool.Exits[i].Proxy()
		key := exit.CACertPEM.GetValue() + "\x00" + fmt.Sprint(exit.SkipTLSVerify)
		if i == 0 {
			tlsKey = key
		} else if key != tlsKey {
			return nil, nil, nil, fmt.Errorf("invalid proxy configuration: pool exits must share ca_cert_pem and skip_tls_verify on net/http transports (exit %d differs)", i)
		}
		proxy, exitTargetTLS, exitHopTLS, err := NetHTTPProxyWithHopTLS(exit)
		switch {
		case err != nil:
			exits[i] = failingProxy(fmt.Errorf("pool exit %d: %w", i, err))
			continue
		case proxy == nil && exit.Type != schemas.NoProxy:
			exits[i] = failingProxy(fmt.Errorf("invalid proxy configuration: pool exit %d (%s) did not set up its proxy", i, exit.Type))
			continue
		case proxy == nil:
			// A direct exit sets up no proxy TLS, so it never supplies the pool's shared settings.
			exits[i] = func(*http.Request) (*url.URL, error) { return nil, nil }
			continue
		default:
			exits[i] = refuseHTTPSProxy(i, proxy)
		}
		if !tlsSet {
			targetTLS, hopTLS, tlsSet = exitTargetTLS, exitHopTLS, true
		}
	}
	rotation := poolRotation(pool)
	strategy := pool.Strategy
	proxy := func(req *http.Request) (*url.URL, error) {
		i := poolExitIndex(strategy, sessionIDOf(req.Context()), len(exits), rotation)
		return exits[i](req)
	}
	return proxy, targetTLS, hopTLS, nil
}

// failingProxy is the selector of a pool exit that could not be set up: every request routed
// to it fails with err.
func failingProxy(err error) func(*http.Request) (*url.URL, error) {
	return func(*http.Request) (*url.URL, error) { return nil, err }
}

// refuseHTTPSProxy wraps the proxy selector of pool exit i so that an https:// proxy it
// picks (an http exit's URL, or HTTPS_PROXY for an environment exit) fails the request.
func refuseHTTPSProxy(i int, proxy func(*http.Request) (*url.URL, error)) func(*http.Request) (*url.URL, error) {
	return func(req *http.Request) (*url.URL, error) {
		proxyURL, err := proxy(req)
		if err == nil && proxyURL != nil && proxyURL.Scheme == "https" {
			return nil, fmt.Errorf("invalid proxy configuration: pool exit %d uses an https:// proxy, which pools do not support on net/http transports (Bedrock, relays, websockets)", i)
		}
		return proxyURL, err
	}
}
