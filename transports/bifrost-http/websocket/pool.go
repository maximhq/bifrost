package websocket

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
)

const (
	idleHeartbeatTimeout = 1 * time.Second
	borrowProbeTimeout   = 250 * time.Millisecond
)

// PoolKey uniquely identifies a group of upstream connections.
type PoolKey struct {
	Provider schemas.ModelProvider
	KeyID    string
	Endpoint string
}

// Pool manages a pool of upstream WebSocket connections keyed by (provider, keyID, endpoint).
// Idle connections are cached for reuse. Connections exceeding max lifetime are discarded.
type Pool struct {
	mu            sync.Mutex
	idle          map[PoolKey][]*UpstreamConn
	inFlight      int
	probing       int             // connections temporarily removed from idle for heartbeat validation
	probingPerKey map[PoolKey]int // per-key probing count for MaxIdlePerKey enforcement

	config *schemas.WSPoolConfig

	closed bool
	done   chan struct{}
}

// NewPool creates a new upstream WebSocket connection pool.
func NewPool(config *schemas.WSPoolConfig) *Pool {
	if config == nil {
		config = &schemas.WSPoolConfig{}
	}
	config.CheckAndSetDefaults()
	p := &Pool{
		idle:          make(map[PoolKey][]*UpstreamConn),
		probingPerKey: make(map[PoolKey]int),
		config:        config,
		done:          make(chan struct{}),
	}
	go p.evictLoop()
	go p.heartbeatLoop()
	return p
}

// Get retrieves an idle connection for the given key, or dials a new one.
// The returned connection is removed from the idle pool and must be returned
// via Return or discarded via Discard. proxyConfig is only consulted when a
// new connection is dialed; idle connections were already dialed under
// whatever proxy configuration was in effect at the time.
func (p *Pool) Get(key PoolKey, headers http.Header, proxyConfig *schemas.ProxyConfig) (*UpstreamConn, error) {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil, fmt.Errorf("pool is closed")
	}

	conns := p.idle[key]
	for len(conns) > 0 {
		// Pop from the back (most recently returned)
		conn := conns[len(conns)-1]
		conns = conns[:len(conns)-1]
		p.idle[key] = conns

		p.mu.Unlock()

		if conn.IsClosed() || p.isExpired(conn) || !conn.ValidateIdleHeartbeat(borrowProbeTimeout) {
			conn.Close()
			p.mu.Lock()
			conns = p.idle[key]
			continue
		}

		p.mu.Lock()
		p.inFlight++
		p.mu.Unlock()
		return conn, nil
	}

	// Check total capacity (idle + in-flight) before dialing
	totalIdle := 0
	for _, c := range p.idle {
		totalIdle += len(c)
	}
	if totalIdle+p.inFlight+p.probing >= p.config.MaxTotalConnections {
		p.mu.Unlock()
		return nil, fmt.Errorf("pool capacity exhausted: %d idle + %d in-flight >= %d max", totalIdle, p.inFlight, p.config.MaxTotalConnections)
	}

	// Reserve a slot before unlocking to dial
	p.inFlight++
	p.mu.Unlock()

	conn, err := p.dial(key, headers, proxyConfig)
	if err != nil {
		p.mu.Lock()
		p.inFlight--
		p.mu.Unlock()
		return nil, err
	}
	return conn, nil
}

// Return puts a connection back into the idle pool for reuse.
// If the connection is expired or the pool is full, it is closed instead.
func (p *Pool) Return(conn *UpstreamConn) {
	if conn == nil || conn.IsClosed() {
		return
	}
	if p.isExpired(conn) {
		conn.Close()
		p.mu.Lock()
		p.inFlight--
		p.mu.Unlock()
		return
	}

	key := PoolKey{
		Provider: conn.provider,
		KeyID:    conn.keyID,
		Endpoint: conn.endpoint,
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	p.inFlight--

	if p.closed {
		conn.Close()
		return
	}

	conns := p.idle[key]
	if len(conns)+p.probingPerKey[key] >= p.config.MaxIdlePerKey {
		conn.Close()
		return
	}

	p.idle[key] = append(conns, conn)
}

// Discard closes a connection without returning it to the pool.
func (p *Pool) Discard(conn *UpstreamConn) {
	if conn != nil {
		conn.Close()
		p.mu.Lock()
		p.inFlight--
		p.mu.Unlock()
	}
}

// Close shuts down the pool and closes all idle connections.
func (p *Pool) Close() {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.closed {
		return
	}
	p.closed = true
	close(p.done)

	for key, conns := range p.idle {
		for _, conn := range conns {
			conn.Close()
		}
		delete(p.idle, key)
	}
}

// dial establishes a new WebSocket connection to the upstream endpoint
// identified by key, forwarding the supplied HTTP headers during the handshake.
func (p *Pool) dial(key PoolKey, headers http.Header, proxyConfig *schemas.ProxyConfig) (*UpstreamConn, error) {
	wsConn, resp, err := Dial(key.Endpoint, headers, proxyConfig)
	if err != nil {
		return nil, fmt.Errorf("failed to dial upstream websocket %s: %w", key.Endpoint, wrapHandshakeError(resp, err))
	}
	return newUpstreamConn(wsConn, key.Provider, key.KeyID, key.Endpoint), nil
}

// wrapHandshakeError retains the upstream HTTP response for Live's error relay. The WebSocket
// dependency only exposes up to 1024 bytes on failed upgrades; never claim a truncated body is
// complete. Other dial callers still get their bounded diagnostic snippet.
// 中文：保留握手状态、诊断头和可取得的原始字节；底层库只提供最多 1024 字节，
// 不完整的数据必须显式标记，不能作为完整 HTTP 响应返回。
func wrapHandshakeError(resp *http.Response, err error) error {
	if resp == nil {
		return err
	}
	defer resp.Body.Close()
	const handshakeBodyLimit = 1024
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, handshakeBodyLimit))
	truncated := readErr != nil || resp.ContentLength > int64(len(body)) ||
		(resp.ContentLength < 0 && len(body) == handshakeBodyLimit)
	status := strings.TrimSpace(resp.Status)
	if status == "" {
		status = fmt.Sprintf("status %d", resp.StatusCode)
	}
	diagnostic := body[:min(len(body), 512)]
	return &HandshakeError{
		StatusCode: resp.StatusCode,
		Headers:    resp.Header.Clone(),
		Body:       body,
		Truncated:  truncated,
		Err:        fmt.Errorf("upstream handshake failed with %s: %s: %w", status, strings.TrimSpace(string(diagnostic)), err),
	}
}

// HandshakeError is an upstream WebSocket handshake the provider answered with an HTTP status.
type HandshakeError struct {
	StatusCode int
	Headers    http.Header
	Body       []byte
	Truncated  bool
	Err        error
}

func (e *HandshakeError) Error() string { return e.Err.Error() }
func (e *HandshakeError) Unwrap() error { return e.Err }

// isExpired reports whether conn has exceeded the pool's maximum connection
// lifetime or has been idle longer than the configured idle timeout.
func (p *Pool) isExpired(conn *UpstreamConn) bool {
	maxLifetime := time.Duration(p.config.MaxConnectionLifetimeSeconds) * time.Second
	if conn.Age() >= maxLifetime {
		return true
	}
	idleTimeout := time.Duration(p.config.IdleTimeoutSeconds) * time.Second
	return time.Since(conn.LastUsed()) >= idleTimeout
}

// evictLoop periodically removes expired idle connections.
func (p *Pool) evictLoop() {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-p.done:
			return
		case <-ticker.C:
			p.evictExpired()
		}
	}
}

// heartbeatLoop periodically probes all idle connections with ping/pong
// round trips, removing any that fail to respond.
func (p *Pool) heartbeatLoop() {
	ticker := time.NewTicker(p.heartbeatInterval())
	defer ticker.Stop()

	for {
		select {
		case <-p.done:
			return
		case <-ticker.C:
			p.refreshIdleConnections()
		}
	}
}

// heartbeatInterval returns the delay between heartbeat sweeps, derived as
// one-third of the idle timeout and clamped to [5s, 30s].
func (p *Pool) heartbeatInterval() time.Duration {
	idleTimeout := time.Duration(p.config.IdleTimeoutSeconds) * time.Second
	if idleTimeout <= 0 {
		idleTimeout = time.Duration(schemas.DefaultWSIdleTimeoutSeconds) * time.Second
	}
	interval := idleTimeout / 3
	if interval > 30*time.Second {
		interval = 30 * time.Second
	}
	if interval < 5*time.Second {
		interval = 5 * time.Second
	}
	return interval
}

// refreshIdleConnections atomically removes all idle connections from the pool,
// probes each one outside the lock via ValidateIdleHeartbeat, and re-inserts
// survivors. Connections are tracked via the probing counter while removed so
// that capacity checks in Get and Return remain accurate.
func (p *Pool) refreshIdleConnections() {
	type idleConn struct {
		key  PoolKey
		conn *UpstreamConn
	}

	// Remove all idle connections from the pool under the lock so that a
	// concurrent Get() cannot check out a connection that the sweeper is
	// about to probe. This avoids probing in-flight sockets.
	// Track them via the probing counter so capacity checks remain accurate.
	p.mu.Lock()
	var candidates []idleConn
	for key, conns := range p.idle {
		count := len(conns)
		for _, conn := range conns {
			candidates = append(candidates, idleConn{key: key, conn: conn})
		}
		p.probing += count
		p.probingPerKey[key] += count
		delete(p.idle, key)
	}
	p.mu.Unlock()

	if len(candidates) == 0 {
		return
	}

	// Probe each candidate outside the lock. Collect survivors vs dead.
	var alive []idleConn
	for _, candidate := range candidates {
		conn := candidate.conn
		if conn == nil || conn.IsClosed() || p.isExpired(conn) || !conn.ValidateIdleHeartbeat(idleHeartbeatTimeout) {
			if conn != nil {
				conn.Close()
			}
			continue
		}
		alive = append(alive, candidate)
	}

	// Clear the probing counters and re-insert survivors under the lock.
	// This block must always run — even when len(alive) == 0 — otherwise
	// the probing counters leak and permanently inflate the capacity check
	// in Get(), eventually causing spurious "capacity exhausted" errors.
	p.mu.Lock()
	defer p.mu.Unlock()
	p.probing -= len(candidates)
	for _, candidate := range candidates {
		p.probingPerKey[candidate.key]--
		if p.probingPerKey[candidate.key] <= 0 {
			delete(p.probingPerKey, candidate.key)
		}
	}
	if p.closed || len(alive) == 0 {
		for _, candidate := range alive {
			candidate.conn.Close()
		}
		return
	}
	for _, candidate := range alive {
		conns := p.idle[candidate.key]
		p.idle[candidate.key] = append(conns, candidate.conn)
	}
}

// evictExpired removes and closes all idle connections that have exceeded the
// maximum lifetime or idle timeout.
func (p *Pool) evictExpired() {
	p.mu.Lock()
	defer p.mu.Unlock()

	for key, conns := range p.idle {
		alive := conns[:0]
		for _, conn := range conns {
			if conn.IsClosed() || p.isExpired(conn) {
				conn.Close()
			} else {
				alive = append(alive, conn)
			}
		}
		if len(alive) == 0 {
			delete(p.idle, key)
		} else {
			p.idle[key] = alive
		}
	}
}
