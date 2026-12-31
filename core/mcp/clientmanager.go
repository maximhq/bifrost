package mcp

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/maximhq/bifrost/core/mcp/utils"
	"github.com/maximhq/bifrost/core/network"
	"github.com/maximhq/bifrost/core/providers/utils/awsauth"
	"github.com/maximhq/bifrost/core/schemas"
)

// mcpDialTimeout bounds each dial attempted by the SSRF-safe HTTP client MCP
// client connections use, matching the timeout convention used by the other
// SSRF-guarded outbound clients in this codebase (image/document fetch, skill
// URL sources).
const mcpDialTimeout = 10 * time.Second

// AcquireClientConn returns a live upstream MCP client connection for the
// given client state, along with a release function the caller must invoke
// (typically via defer).
//
// For shared-connection auth types (none, headers, server_oauth) the
// connection is the persistent state.Conn and the release is a no-op — the
// caller MUST NOT close it.
//
// For per-user auth types (per_user_oauth, …) a fresh ephemeral connection
// is opened per call. The opening is wrapped in the connect-plugin gate
// (runConnectWithPluginPipeline) just like AddClient/Reconnect does for
// shared connections — PreConnectionHook plugins observe the admin-configured
// static headers and may mutate them; credstore-resolved auth headers are
// layered on top AFTER the plugin gate, so the bearer token is never
// observable by plugins. Credential-resolution errors (including
// *MCPUserOAuthRequiredError) surface from this method without opening any
// connection.
//
// A per-call connection dials with the stored credential, so an upstream that
// revoked or expired it early answers initialize with 401, before any tool has
// run. For an auth type with a credential to refresh, that refreshes it and
// dials once more: nothing was executed, so the retry is safe whatever the
// tool. A refresh that fails leaves the credential needing reauthorization,
// which the second resolution reports as such.
func (m *MCPManager) AcquireClientConn(ctx *schemas.BifrostContext, state *schemas.MCPClientState) (*client.Client, func(), error) {
	conn, release, _, err := m.acquireClientConn(ctx, state)
	return conn, release, err
}

// acquireClientConn is AcquireClientConn that also returns the instructions the
// upstream's initialize answered with on a per-call connection, which a caller's
// discovery keeps; "" on a shared connection. A caller's connect discovers
// through it too, so a credential its upstream rejects is refreshed there as well.
func (m *MCPManager) acquireClientConn(ctx *schemas.BifrostContext, state *schemas.MCPClientState) (*client.Client, func(), string, error) {
	conn, release, instructions, err := m.dialClientConn(ctx, state)
	if err == nil {
		return conn, release, instructions, nil
	}
	// An aws_sigv4 signer reports a 401/403 as its own error, which mcp-go never sees.
	_, sigv4Rejected := errors.AsType[*awsauth.AWSSigV4RejectedError](err)
	if !(isAuthRequiredError(err) || sigv4Rejected) || !refreshesOnConnectRejection(m.credStore, state.ExecutionConfig) {
		return conn, release, instructions, err
	}
	if refreshErr := m.credStore.ForceRefresh(ctx, state.ExecutionConfig); refreshErr != nil {
		m.logger.Debug("%s Refreshing the credential of MCP client %s after its connection was rejected failed: %v", MCPLogPrefix, state.ExecutionConfig.Name, refreshErr)
	}
	return m.dialClientConn(ctx, state)
}

// refreshesOnConnectRejection reports whether a per-call connection rejected with
// 401 is worth a credential refresh and a second dial: only the auth types whose
// credential a refresh can replace.
func refreshesOnConnectRejection(credStore schemas.MCPCredentialStore, config *schemas.MCPClientConfig) bool {
	if config == nil || !credStore.RequiresPerCallConnection(config) {
		return false
	}
	switch config.AuthType {
	case schemas.MCPAuthTypePerUserOauth, schemas.MCPAuthTypeTokenExchange, schemas.MCPAuthTypeOauth, schemas.MCPAuthTypeClientCredentials, schemas.MCPAuthTypeAWSSigV4:
		return true
	}
	return false
}

// dialClientConn is acquireClientConn without the refresh-and-redial on a
// rejected per-call connection.
func (m *MCPManager) dialClientConn(ctx *schemas.BifrostContext, state *schemas.MCPClientState) (*client.Client, func(), string, error) {
	if state == nil || state.ExecutionConfig == nil {
		return nil, nil, "", fmt.Errorf("client state is required")
	}
	config := state.ExecutionConfig

	if !m.credStore.RequiresPerCallConnection(config) {
		if state.Conn == nil {
			return nil, nil, "", fmt.Errorf("MCP client %s has no active connection", config.Name)
		}
		// An openapi client with per-user headers is sticky (its server is
		// in-process) but still needs the caller's credential on every call.
		// Resolving it here, before CallTool, keeps the typed
		// *MCPAuthRequiredError that drives the inline-401 submit-URL flow;
		// inside the synthesized handler it would be flattened into a
		// JSON-RPC error string. The handler resolves again at send time.
		if config.ConnectionType == schemas.MCPConnectionTypeOpenAPI && config.AuthType == schemas.MCPAuthTypePerUserHeaders {
			if _, credErr := m.credStore.ConnectionHeaders(ctx, config); credErr != nil {
				return nil, nil, "", credErr
			}
		}
		return state.Conn, func() {}, "", nil
	}

	// Per-user: open an ephemeral transport per call, wrapped in the
	// connect-plugin gate for parity with shared-connection setup.
	if config.ConnectionString == nil || config.ConnectionString.GetValue() == "" {
		return nil, nil, "", fmt.Errorf("connection URL is required for ephemeral MCP execution")
	}
	url := config.ConnectionString.GetValue()

	connectReq := &schemas.BifrostMCPConnectRequest{
		ClientName:       config.Name,
		ConnectionType:   config.ConnectionType,
		AuthType:         config.AuthType,
		ConnectionString: &url,
		Headers:          utils.FlattenHeaders(utils.StaticConfigHeaders(config)),
	}

	// Closure-captured outputs from the op so the caller can CallTool on the
	// live client after the gate returns.
	var tempClient *client.Client
	// MCPAuthRequiredError is wrapped into a generic BifrostError by the
	// pipeline before PostConnectionHook runs, so capture it out-of-band to
	// preserve the typed-error info for the envelope path. Same capture
	// covers both per-user-OAuth (Kind=oauth) and per-user-headers
	// (Kind=headers) surfaces.
	var authRequiredErr *schemas.MCPAuthRequiredError
	var instructions string
	start := time.Now()

	_, gateErr := m.runConnectWithPluginPipeline(ctx, connectReq, func(preReq *schemas.BifrostMCPConnectRequest) (*schemas.BifrostMCPConnectResponse, error) {
		// Resolve auth headers AFTER PreConnectionHook ran. Plugins never see
		// the Authorization header — it lives only on the wire transport.
		authHeaders, credErr := m.credStore.ConnectionHeaders(ctx, config)
		if credErr != nil {
			errors.As(credErr, &authRequiredErr)
			return nil, credErr
		}

		// Compose final transport headers: plugin-mutated static base + auth on top.
		finalHeaders := make(map[string]string, len(preReq.Headers)+len(authHeaders))
		maps.Copy(finalHeaders, preReq.Headers)
		for k, vals := range authHeaders {
			if len(vals) > 0 {
				finalHeaders[k] = vals[0]
			}
		}

		targetURL := url
		if preReq.ConnectionString != nil && *preReq.ConnectionString != "" {
			targetURL = *preReq.ConnectionString
		}

		// finalHeaders (statics + per-user auth) are baked on; allowlisted per-request
		// extras are injected via headerFunc so they reach tools/call now that the
		// CallToolRequest.Header path has been centralized onto the transport.
		perUserOpts := []transport.StreamableHTTPCOption{
			transport.WithHTTPHeaders(finalHeaders),
			transport.WithHTTPHeaderFunc(func(reqCtx context.Context) map[string]string {
				return utils.FlattenHeaders(utils.ExtractFilteredExtras(reqCtx, config))
			}),
		}
		shared, tlsErr := m.perCallConnFor(config)
		if tlsErr != nil {
			return nil, fmt.Errorf("failed to build TLS HTTP client: %w", tlsErr)
		}
		perUserOpts = append(perUserOpts, transport.WithHTTPBasicClient(shared.httpClient))
		initRequest := mcp.InitializeRequest{
			Params: mcp.InitializeParams{
				ProtocolVersion: mcp.LATEST_PROTOCOL_VERSION,
				Capabilities:    clientCapabilitiesFor(config),
				ClientInfo: mcp.Implementation{
					Name:    fmt.Sprintf("Bifrost-%s-user", config.Name),
					Version: "1.0.0",
				},
			},
		}
		// Build, start, and initialize with a single retry loop covering the
		// whole connect handshake — same recreate-fresh-per-attempt shape as
		// connectToMCPClient's shared-connect path (each attempt closes the
		// previous attempt's client and builds a new one) but with
		// PerCallConnectRetryConfig, not ConnectRetryConfig: unlike the shared
		// dial, this runs synchronously in front of a live tool call with no
		// separate budget wrapper around it, so it can't afford the shared
		// path's full backoff schedule. Previously Start ran once with no
		// retry at all — a transient blip failed the whole tool call outright.
		//
		// Start and Initialize share one retry budget (not two separate
		// ones) deliberately: a failed Initialize can leave the transport
		// broken — mcp-go marks initialization state before validating the
		// response — so a retry needs a fresh client from Start onward
		// regardless of which of the two failed, and one combined attempt
		// achieves that without extra bookkeeping to track which stage a
		// given retry is rebuilding for.
		var initResult *mcp.InitializeResult
		// connect dials and handshakes once, replacing any client a previous try left behind. A pinned
		// legacy revision skips the server/discover probe the upstream would refuse anyway.
		connect := func(pinned string) error {
			if tempClient != nil {
				if closeErr := tempClient.Close(); closeErr != nil {
					m.logger.Warn("%s Failed to close ephemeral client during retry: %v", MCPLogPrefix, closeErr)
				}
			}
			httpTransport, err := transport.NewStreamableHTTP(targetURL, append(perUserOpts, signerSafeHTTPLogger(config)...)...)
			if err != nil {
				return fmt.Errorf("failed to create HTTP transport: %w", network.WithoutURL(err))
			}
			request := initRequest
			perCallTransport := signerSafeTransport(config, httpTransport)
			if pinned != "" {
				request.Params.ProtocolVersion = pinned
				tempClient = client.NewClient(perCallTransport, manualInputRoundTrips, client.WithProtocolVersion(pinned))
			} else {
				tempClient = client.NewClient(perCallTransport, manualInputRoundTrips)
			}
			if err := network.WithoutURL(tempClient.Start(ctx)); err != nil {
				return err
			}

			// Bound the MCP `initialize` handshake — a stalled upstream (TCP
			// open succeeds but JSON-RPC initialize never returns) would
			// otherwise block the entire tool call until the parent request
			// ctx fires. Mirrors the bound used for shared-connection
			// Initialize in connectToMCPClient. Fresh per try.
			initCtx, initCancel := context.WithTimeout(ctx, MCPClientConnectionEstablishTimeout)
			defer initCancel()
			initResult, err = initializeClient(initCtx, tempClient, request, m.maxProtocolVersionFor(config))
			if err != nil {
				return err
			}
			shared.rememberVersion(targetURL, tempClient.ProtocolVersion())
			return nil
		}
		if err := ExecuteWithRetry(
			ctx,
			func() error {
				pinned := shared.knownVersion(targetURL)
				if mcp.IsModernProtocol(pinned) {
					pinned = "" // no way to resume a modern revision without server/discover
				}
				err := connect(pinned)
				if err == nil || pinned == "" {
					return err
				}
				// The upstream refused the revision it negotiated before. Forget it and negotiate now,
				// whatever the error, rather than leaving recovery to the retry classifier.
				shared.rememberVersion(targetURL, "")
				return connect("")
			},
			PerCallConnectRetryConfig,
			m.logger,
		); err != nil {
			if tempClient != nil {
				_ = tempClient.Close()
				tempClient = nil
			}
			return nil, fmt.Errorf("failed to establish ephemeral MCP connection: %w", err)
		}

		// Build the gate response from the captured initialize result so
		// PostConnectionHook plugins observe what the upstream advertised.
		resp := &schemas.BifrostMCPConnectResponse{
			ConnectionInfo: &schemas.MCPClientConnectionInfo{
				Type:          config.ConnectionType,
				ConnectionURL: &targetURL,
			},
			ExtraFields: schemas.BifrostMCPResponseExtraFields{
				Latency: time.Since(start).Milliseconds(),
			},
		}
		if initResult != nil {
			instructions = initResult.Instructions
			resp.ProtocolVersion = initResult.ProtocolVersion
			resp.Instructions = initResult.Instructions
			resp.ServerInfo = &schemas.MCPServerInfo{
				Name:    initResult.ServerInfo.Name,
				Version: initResult.ServerInfo.Version,
			}
			resp.ServerCapabilities = &schemas.MCPServerCapabilities{
				Tools:     initResult.Capabilities.Tools != nil,
				Resources: initResult.Capabilities.Resources != nil,
				Prompts:   initResult.Capabilities.Prompts != nil,
				Logging:   initResult.Capabilities.Logging != nil,
			}
		}
		return resp, nil
	})

	if gateErr != nil {
		if tempClient != nil {
			_ = tempClient.Close()
		}
		if authRequiredErr != nil {
			m.dropCallerDiscovery(ctx, config)
			return nil, nil, "", authRequiredErr
		}
		if gateErr.Error != nil {
			// The dial's own error when no plugin rewrote it, so its type survives: an
			// upstream 401 is what acquireClientConn refreshes the credential for.
			if gateErr.Error.Error != nil && gateErr.Error.Message == gateErr.Error.Error.Error() {
				return nil, nil, "", gateErr.Error.Error
			}
			return nil, nil, "", fmt.Errorf("%s", gateErr.Error.Message)
		}
		return nil, nil, "", fmt.Errorf("ephemeral connection setup failed for %s", config.Name)
	}

	if tempClient == nil {
		// Plugin short-circuited connect with a synthetic success response and
		// no live transport — we have nothing to execute against.
		return nil, nil, "", fmt.Errorf("ephemeral MCP connection was short-circuited by plugin for %s", config.Name)
	}
	if ctx.Value(schemas.BifrostContextKeyMCPProgressReporter) != nil {
		relayProgress(tempClient)
	}

	release := func() {
		if err := tempClient.Close(); err != nil {
			m.logger.Warn("%s Failed to close ephemeral client for %s: %v", MCPLogPrefix, config.Name, err)
		}
	}
	return tempClient, release, instructions, nil
}

// perCallConn is what one client's per-call connections share: an HTTP client, so calls reuse
// pooled upstream connections, and the protocol version the upstream last negotiated.
type perCallConn struct {
	// The settings httpClient was built from; a client whose config changes them gets a new one.
	insecureSkipVerify  bool
	caCertPEM           string
	requirePublicTarget bool
	awsSigV4            *schemas.AWSSigV4Config // the signer's settings; nil when requests are not signed
	awsSigV4Server      string                  // the server URL the signer is pinned to; "" when not signed

	httpClient *http.Client
	negotiated atomic.Pointer[negotiatedVersion]
}

// negotiatedVersion is the protocol version an upstream negotiated, and the URL it answered on.
type negotiatedVersion struct {
	url     string
	version string
}

func newPerCallConn(config *schemas.MCPClientConfig, httpClient *http.Client) *perCallConn {
	insecure, caPEM := perCallTLSSettings(config)
	conn := &perCallConn{insecureSkipVerify: insecure, caCertPEM: caPEM, requirePublicTarget: config.RequirePublicTarget, awsSigV4: perCallAWSSigV4(config), httpClient: httpClient}
	if conn.awsSigV4 != nil {
		conn.awsSigV4Server = config.ConnectionString.GetValue()
	}
	return conn
}

// perCallAWSSigV4 is a copy of the aws_sigv4 block config's requests are signed with, or nil.
func perCallAWSSigV4(config *schemas.MCPClientConfig) *schemas.AWSSigV4Config {
	block := signingBlock(config)
	if block == nil {
		return nil
	}
	cfg := *block
	return &cfg
}

// signingBlock returns the aws_sigv4 block config's requests are signed with, or nil
// for every other auth type. It returns the record's own block, so callers only read it.
func signingBlock(config *schemas.MCPClientConfig) *schemas.MCPAWSSigV4Config {
	if config.AuthType != schemas.MCPAuthTypeAWSSigV4 {
		return nil
	}
	return config.AWSSigV4
}

func perCallTLSSettings(config *schemas.MCPClientConfig) (insecure bool, caPEM string) {
	if config.TLSConfig == nil {
		return false, ""
	}
	return config.TLSConfig.InsecureSkipVerify, config.TLSConfig.CACertPEM.GetValue()
}

// builtFrom reports whether p's HTTP client matches the settings config asks for.
func (p *perCallConn) builtFrom(config *schemas.MCPClientConfig) bool {
	insecure, caPEM := perCallTLSSettings(config)
	// A client without signing on either side pays only the auth type check.
	return p.insecureSkipVerify == insecure && p.caCertPEM == caPEM && p.requirePublicTarget == config.RequirePublicTarget &&
		((p.awsSigV4 == nil && config.AuthType != schemas.MCPAuthTypeAWSSigV4) || p.signsWith(config))
}

// signsWith reports whether p's HTTP client signs with the aws_sigv4 block config asks for,
// for the server URL config names, both nil counting as equal. O(1) field compares plus
// O(len) string compares; it allocates nothing.
func (p *perCallConn) signsWith(config *schemas.MCPClientConfig) bool {
	block := signingBlock(config)
	if !p.awsSigV4.Equal(block) {
		return false
	}
	return block == nil || p.awsSigV4Server == config.ConnectionString.GetValue()
}

// knownVersion returns the version the upstream at url last negotiated, or "".
func (p *perCallConn) knownVersion(url string) string {
	if n := p.negotiated.Load(); n != nil && n.url == url {
		return n.version
	}
	return ""
}

func (p *perCallConn) rememberVersion(url, version string) {
	if version == "" {
		p.negotiated.Store(nil)
		return
	}
	if n := p.negotiated.Load(); n != nil && n.url == url && n.version == version {
		return
	}
	p.negotiated.Store(&negotiatedVersion{url: url, version: version})
}

// perCallConnFor returns the state config's per-call connections share, building it on first use
// or when the config's TLS settings changed. The previous HTTP client's idle connections are closed.
func (m *MCPManager) perCallConnFor(config *schemas.MCPClientConfig) (*perCallConn, error) {
	if v, ok := m.perCallConns.Load(config.ID); ok && v.(*perCallConn).builtFrom(config) {
		return v.(*perCallConn), nil
	}
	shared, err := m.buildPerCallConn(config)
	if err != nil {
		return nil, err
	}
	// A call holding a discovery of a client RemoveClient has since dropped must not cache it again.
	// Checked after the store, without perCallConnsMu: RemoveClient holds m.mu while it drops.
	m.mu.RLock()
	_, live := m.clientMap[config.ID]
	m.mu.RUnlock()
	if !live && m.perCallConns.CompareAndDelete(config.ID, shared) {
		shared.httpClient.CloseIdleConnections()
	}
	return shared, nil
}

// buildPerCallConn builds and caches config's per-call state, unless a concurrent call already did.
func (m *MCPManager) buildPerCallConn(config *schemas.MCPClientConfig) (*perCallConn, error) {
	m.perCallConnsMu.Lock()
	defer m.perCallConnsMu.Unlock()
	if v, ok := m.perCallConns.Load(config.ID); ok && v.(*perCallConn).builtFrom(config) {
		return v.(*perCallConn), nil
	}
	httpClient, err := m.buildTLSHTTPClient(config)
	if err != nil {
		return nil, err
	}
	shared := newPerCallConn(config, httpClient)
	if old, loaded := m.perCallConns.Swap(config.ID, shared); loaded {
		old.(*perCallConn).httpClient.CloseIdleConnections()
	}
	return shared, nil
}

// notePerCallVersion records a version negotiated outside a per-call connection, for a client that
// already has per-call state.
func (m *MCPManager) notePerCallVersion(clientID, url, version string) {
	if v, ok := m.perCallConns.Load(clientID); ok {
		v.(*perCallConn).rememberVersion(url, version)
	}
}

// dropPerCallConn forgets a removed client's per-call state and closes its idle connections.
func (m *MCPManager) dropPerCallConn(clientID string) {
	if old, loaded := m.perCallConns.LoadAndDelete(clientID); loaded {
		old.(*perCallConn).httpClient.CloseIdleConnections()
	}
}

// dropCallerDiscovery deletes the caller's discovery of config once their
// credential turns out to need sign-in, so their next request offers the
// client's connect tool rather than tools that cannot be called. A discovery is
// deleted with its credential wherever Bifrost changes the credential; this
// covers what no such write sees, such as a token read as expired before
// anything has marked it. It runs only on that error path, and writes only
// when the caller has a discovery.
func (m *MCPManager) dropCallerDiscovery(ctx *schemas.BifrostContext, config *schemas.MCPClientConfig) {
	if !perUserDiscoveryOn(config) || m.discoveryStore.GetDiscovery(ctx, config) == nil {
		return
	}
	if err := m.discoveryStore.DeleteDiscovery(ctx, config); err != nil {
		m.logger.Warn("%s Failed to delete the discovery of MCP client %s for a caller who must sign in again: %v", MCPLogPrefix, config.Name, err)
	}
}

// GetClients returns all MCP clients managed by the manager. A client the Account no longer serves
// is listed with the record it was built from until it is removed, so every listed client has a
// configuration and a caller can still find it by ID to remove it.
//
// Returns:
//   - []*schemas.MCPClientState: List of all MCP clients
func (m *MCPManager) GetClients() []schemas.MCPClientState {
	m.mu.RLock()
	defer m.mu.RUnlock()

	clients := make([]schemas.MCPClientState, 0, len(m.clientMap))
	for id, client := range m.clientMap {
		// A struct copy. LastFailure is shared as-is on purpose — the record
		// is only ever replaced, never mutated (see MCPConnectionFailure), so
		// the copied pointer keeps describing the failure this snapshot was
		// taken with. Snapshots carry connection state and the client's
		// configuration as the Account serves it; a caller that needs a
		// client's tools, instructions, resources or prompts reads them from
		// the discovery store.
		state := m.snapshot(id, client)
		if state.ExecutionConfig == nil {
			state.ExecutionConfig = client.dialed
		}
		clients = append(clients, *state)
	}

	return clients
}

// inflightClientOp tracks one in-flight exclusive operation on a client
// (reconnect, enable/disable, credential update). Waiters observe completion
// through the done channel; err carries the operation's final outcome and is
// only safe to read after done is closed. cancel is set only for a connection
// checker's reconnect, which gives way to any other operation (see
// beginClientOp).
type inflightClientOp struct {
	done   chan struct{}
	err    error
	cancel context.CancelFunc
}

// checkerReconnectYieldWait bounds how long an operation waits for a cancelled
// checker reconnect to stop before it gives up and reports the client busy. A
// cancelled dial returns at once, so the bound only matters if it is stuck.
const checkerReconnectYieldWait = 5 * time.Second

// beginExclusiveClientOp atomically registers an in-flight exclusive operation
// for the given client ID. ok is false when another operation already holds the
// slot, preserving the second-caller-errors contract every guarded entry point
// relies on. On success the caller must invoke finish exactly once with the
// operation's final error so waiters parked in AwaitReconnect get the outcome.
// A connection checker's reconnect is the exception: it is cancelled and this
// operation goes ahead, so the caller must not hold m.mu (see beginClientOp).
//
// A completed op is deliberately left in the map instead of being deleted on
// finish: deleting immediately would let a caller who was just rejected with
// "already in progress" lose the race a second time, observing no entry in
// AwaitReconnect and silently missing a reconnect that in fact just
// succeeded. The completed entry is instead lazily replaced the next time
// this function is called for the same ID, via CompareAndSwap so a fresh
// concurrent begin can't be shadowed by another late reader observing the
// old (already-done) op.
func (m *MCPManager) beginExclusiveClientOp(id string) (finish func(error), ok bool) {
	return m.beginClientOp(id, nil, true)
}

// beginClientOp is beginExclusiveClientOp with two choices made explicit.
// cancel registers the operation as a connection checker's reconnect, which
// never takes the slot from another operation but gives way to one: against an
// unreachable upstream the checker redials all the time, and an admin edit or
// disable must not be refused for it. preempt lets this operation cancel such a
// reconnect and wait for it to stop. The stopping dial takes m.mu, so a caller
// that holds m.mu passes preempt false.
func (m *MCPManager) beginClientOp(id string, cancel context.CancelFunc, preempt bool) (finish func(error), ok bool) {
	op := &inflightClientOp{done: make(chan struct{}), cancel: cancel}
	for {
		existing, loaded := m.reconnectingClients.LoadOrStore(id, op)
		if !loaded {
			return m.finishExclusiveClientOp(op), true
		}
		existingOp := existing.(*inflightClientOp)
		select {
		case <-existingOp.done:
			// Previous op already finished; replace it with ours so a fresh
			// operation can start. Any caller still holding a reference to
			// existingOp (from a Load that raced this one) keeps observing
			// its correct, already-final result.
			if m.reconnectingClients.CompareAndSwap(id, existing, op) {
				return m.finishExclusiveClientOp(op), true
			}
			// Lost the race to install ours; retry from the top.
		default:
			if !preempt || existingOp.cancel == nil {
				return nil, false
			}
			// A checker reconnect is in flight: stop it, then take its place
			// from the top once it has finished.
			existingOp.cancel()
			select {
			case <-existingOp.done:
			case <-time.After(checkerReconnectYieldWait):
				return nil, false
			}
		}
	}
}

func (m *MCPManager) finishExclusiveClientOp(op *inflightClientOp) func(error) {
	return func(err error) {
		op.err = err
		close(op.done)
	}
}

// AwaitReconnect waits up to budget for the in-flight exclusive operation on
// the given client (typically a reconnect) to complete. Returns (true, finalErr)
// when the operation finished within the budget (including one that had
// already finished the instant this was called), and (false, nil) when
// nothing has ever been registered for this client or the wait timed out. A
// timed-out wait never cancels the underlying operation; it keeps running to
// completion in the background.
func (m *MCPManager) AwaitReconnect(clientID string, budget time.Duration) (bool, error) {
	v, ok := m.reconnectingClients.Load(clientID)
	if !ok {
		return false, nil
	}
	op := v.(*inflightClientOp)
	timer := time.NewTimer(budget)
	defer timer.Stop()
	select {
	case <-op.done:
		return true, op.err
	case <-timer.C:
		return false, nil
	}
}

// CloseAndMarkNeedsReauth tears down a shared client's live upstream
// connection and flips it to NeedsReauth, without attempting a new dial.
// Used after OAuth credential rotation: RotateMCPOAuthConfig has already
// cascaded every token bound to this client's oauth_config to
// needs_reauth in the DB, so the in-memory connection is still open on the
// now-invalidated Authorization header, and calling ReconnectClient instead
// would just fail immediately (GetAccessToken refuses to hand out a token
// for a needs_reauth row) while leaving the stale connection in place.
//
// Parameters:
//   - id: ID of the client to close and flip to needs_reauth
//
// Returns:
//   - error: if the client does not exist or has no persistent connection
func (m *MCPManager) CloseAndMarkNeedsReauth(id string) (retErr error) {
	finish, ok := m.beginExclusiveClientOp(id)
	if !ok {
		return fmt.Errorf("mcp client %s: %w", id, ErrMCPClientBusy)
	}
	defer func() { finish(retErr) }()

	m.mu.Lock()
	defer m.mu.Unlock()

	clientState, ok := m.clientMap[id]
	if !ok {
		return fmt.Errorf("client %s not found", id)
	}
	// Covers both genuine per-user auth types (always per-call) and a shared
	// HTTP client (oauth/headers) currently running in per-call mode via
	// needs_session_stickiness nil/false — either way there is no
	// persistent connection here to close.
	if config := m.config(id); config != nil && m.credStore.RequiresPerCallConnection(config) {
		return fmt.Errorf("client uses per-call connections; there is no persistent connection to close: %w", schemas.ErrMCPReconnectNotApplicable)
	}
	if clientState.State == schemas.MCPConnectionStateDisabled {
		// DisableClient is authoritative; a rotation racing a disable must
		// not resurrect the client into needs_reauth.
		return nil
	}

	if clientState.CancelFunc != nil {
		clientState.CancelFunc()
		clientState.CancelFunc = nil
	}
	if clientState.Conn != nil {
		if err := clientState.Conn.Close(); err != nil {
			m.logger.Error("%s Failed to close connection for MCP client '%s': %v", MCPLogPrefix, clientState.Name, err)
		}
		clientState.Conn = nil
	}
	clientState.State = schemas.MCPConnectionStateNeedsReauth
	recordClientFailure(clientState, schemas.MCPConnectionFailureStageCredential, errCredentialRotated)
	m.logger.Debug("%s MCP client '%s' closed and marked needs_reauth after credential rotation", MCPLogPrefix, clientState.Name)
	return nil
}

// ReconnectClient attempts to reconnect an MCP client if it is disconnected.
// It validates that the client exists and then establishes a new connection using
// the client's existing configuration. Retry logic is handled internally by
// connectToMCPClient (5 retries, 1-30 seconds per step).
//
// Parameters:
//   - id: ID of the client to reconnect
//
// Returns:
//   - error: Any error that occurred during reconnection
func (m *MCPManager) ReconnectClient(id string) (retErr error) {
	// Acquire per-client reconnect/update guard before reading config snapshot.
	finish, ok := m.beginExclusiveClientOp(id)
	if !ok {
		return ErrMCPClientBusy
	}
	defer func() { finish(retErr) }()
	return m.reconnect(id, m.ctx)
}

// reconnectFromChecker is ReconnectClient for the connection checker. Any other
// operation on the client cancels its dial instead of being refused while it
// runs, and the checker dials again on its next tick.
func (m *MCPManager) reconnectFromChecker(id string) (retErr error) {
	dialCtx, cancel := context.WithCancel(m.ctx)
	defer cancel()
	finish, ok := m.beginClientOp(id, cancel, false)
	if !ok {
		return ErrMCPClientBusy
	}
	defer func() { finish(retErr) }()
	return m.reconnect(id, dialCtx)
}

// reconnect dials a registered client again with its stored config, within
// dialCtx. The caller holds the client's exclusive operation.
func (m *MCPManager) reconnect(id string, dialCtx context.Context) error {
	m.mu.Lock()
	client, ok := m.clientMap[id]
	config := m.config(id)
	if !ok || config == nil {
		m.mu.Unlock()
		return fmt.Errorf("client %s not found", id)
	}
	// Per-call clients have no persistent upstream connection to reconnect —
	// this covers both genuine per-user auth types (always per-call, auth
	// resolved per request/user identity) and a shared HTTP client
	// (oauth/headers) currently running in per-call mode via
	// needs_session_stickiness nil/false.
	if m.credStore.RequiresPerCallConnection(config) {
		m.mu.Unlock()
		return fmt.Errorf("client uses per-call connections; there is no persistent connection to reconnect: %w", schemas.ErrMCPReconnectNotApplicable)
	}
	// Clients awaiting admin OAuth authorization have no token to connect
	// with; a reconnect attempt would only flip them out of
	// pending_verification into an error state and hide the authorization
	// prompt in the UI.
	if m.awaitingVerification(id, client) {
		m.mu.Unlock()
		return fmt.Errorf("client is awaiting admin OAuth authorization; complete authorization instead of reconnecting: %w", schemas.ErrMCPReconnectNotApplicable)
	}
	m.mu.Unlock()

	// Reconnect using the client's configuration
	// Retry logic is handled internally by connectToMCPClient
	// Returned as is: every caller says what failed and names the client. The
	// connect plugin hooks run within dialCtx too, so a cancel reaches them.
	return m.connectToMCPClientWithin(dialCtx, dialCtx, config)
}

// writeBackDiscovery installs a discovery found over an existing connection or a per-call dial
// (the checker, RefreshClientTools) and fires the change callback on a genuine change. A
// connGeneration mismatch means the connection or the client's credentials were replaced
// meanwhile, so the result is dropped. State is left to the connection checker. Instructions are
// only replaced when instructionsKnown (the discovery ran initialize). Returns whether the write
// landed.
func (m *MCPManager) writeBackDiscovery(clientID string, connGeneration uint64, discovery *schemas.MCPDiscovery, instructionsKnown bool) bool {
	// Precompute serialized JSON before the lock (see precomputeToolSerialization),
	// so per-request logging/marshal reuse the bytes and the manager mutex isn't
	// held across N marshals.
	precomputeToolSerialization(discovery.Tools)

	m.mu.Lock()
	clientState, exists := m.clientMap[clientID]
	config := m.config(clientID)
	if !exists || config == nil {
		m.mu.Unlock()
		return false
	}
	if clientState.ConnGeneration != connGeneration {
		m.mu.Unlock()
		m.logger.Debug("%s Skipping tool write-back for %s: the connection or the client's credentials were replaced during discovery", MCPLogPrefix, clientID)
		return false
	}
	installed := &schemas.MCPDiscovery{
		Tools:             discovery.Tools,
		Instructions:      m.discoveryStore.GetDiscovery(m.ctx, config).GetInstructions(),
		Resources:         discovery.Resources,
		ResourceTemplates: discovery.ResourceTemplates,
		Prompts:           discovery.Prompts,
		DiscoveredAt:      time.Now(),
	}
	if instructionsKnown {
		installed.Instructions = discovery.Instructions
	}
	m.discoveryStore.SetDiscovery(m.ctx, config, installed)
	fire := m.discoveryChanged(clientState, clientID)
	m.mu.Unlock()

	// Fired outside the lock — see discoveryChangeCallback's field doc. This is
	// what re-syncs the hosted /mcp surface (writing the new set to the DB is
	// the discovery store's job, above). Gated on genuine content change: the
	// periodic checker reaches here on every tick, and most ticks rediscover
	// identical tools.
	if fire != nil {
		fire()
	}
	return true
}

// refreshServerInstructions re-reads clientID's initialize `instructions` over a
// throwaway connection and installs them. Reports whether the read succeeded.
//
// Needs its own handshake because tools/list cannot carry the field. Not called on
// the periodic check: MCP has no instructions-changed notification and treats the
// field as fixed for a session, so a real change arrives as a restart (reconnect
// re-reads it) or an operator edit (which is what triggers this).
//
// Skipped for STDIO/in-process: a second subprocess would read the current on-disk
// config and report instructions the running one does not match.
//
// Best-effort. The caller already listed tools over the live connection, so a failed
// read here is not a connection failure.
func (m *MCPManager) refreshServerInstructions(ctx context.Context, config *schemas.MCPClientConfig, clientID string, connGeneration uint64) bool {
	if config == nil {
		return false
	}
	if config.ConnectionType != schemas.MCPConnectionTypeHTTP && config.ConnectionType != schemas.MCPConnectionTypeSSE {
		return false
	}

	attemptCtx, cancel := context.WithTimeout(ctx, MCPClientConnectionEstablishTimeout)
	defer cancel()

	// Only a client with a live connection gets here, so a sticky one, and its
	// credential is the one that connection dials with. The admin lookup the
	// per-call discovery uses refuses a sticky client, which made this re-read
	// fail for every client it is for.
	headers, err := m.credStore.ConnectionHeaders(schemas.NewBifrostContext(attemptCtx, schemas.NoDeadline), config)
	if err != nil {
		m.logger.Debug("%s Instructions refresh for %s could not resolve its credential: %v", MCPLogPrefix, config.Name, err)
		return false
	}
	// Discovery also lists tools; only the instructions are taken, since the caller's
	// own path is authoritative for tools and two writers could disagree.
	discovery, err := m.discoverWithHeaders(attemptCtx, config, headers, 0)
	if err != nil {
		m.logger.Debug("%s Instructions refresh failed for %s: %v — keeping the installed text", MCPLogPrefix, config.Name, err)
		return false
	}

	m.writeBackInstructions(clientID, connGeneration, discovery.Instructions)
	return true
}

// writeBackInstructions installs a re-read `instructions` string without re-listing
// tools — the two arrive on different paths for a sticky client — by swapping in a copy
// of the client's discovery with the new text. Same connGeneration staleness rule as
// writeBackDiscovery. Fires the change callback only on a genuine change.
func (m *MCPManager) writeBackInstructions(clientID string, connGeneration uint64, instructions string) {
	m.mu.Lock()
	clientState, exists := m.clientMap[clientID]
	config := m.config(clientID)
	if !exists || config == nil {
		m.mu.Unlock()
		return
	}
	if clientState.ConnGeneration != connGeneration {
		m.mu.Unlock()
		m.logger.Debug("%s Skipping instructions write-back for %s: connection was replaced during the read", MCPLogPrefix, clientID)
		return
	}
	// Read under the lock so the new text lands on the discovery it was compared
	// against, not one a concurrent write-back swaps in after.
	current := m.discoveryStore.GetDiscovery(m.ctx, config)
	if current.GetInstructions() == instructions {
		m.mu.Unlock()
		return
	}
	// Nothing else was re-listed, so the tools, resources, prompts and discovery time carry over.
	updated := &schemas.MCPDiscovery{}
	if current != nil {
		*updated = *current
	}
	updated.Instructions = instructions
	m.discoveryStore.SetDiscovery(m.ctx, config, updated)
	fire := m.discoveryChanged(clientState, clientID)
	m.mu.Unlock()

	// Fired outside the lock — see discoveryChangeCallback's field doc.
	if fire != nil {
		fire()
	}
}

// installedToolCount reports how many tools clientID is currently serving.
// Used when a discovery is dropped as stale: the caller's own result describes
// a tool set that was never installed, so the live map is the honest answer.
func (m *MCPManager) installedToolCount(clientID string) int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if _, ok := m.clientMap[clientID]; ok {
		// The store directly: m.mu is held, and GetToolsForClient takes it.
		return len(m.discoveryStore.GetDiscovery(m.ctx, m.config(clientID)).GetTools())
	}
	return 0
}

// RefreshClientTools re-discovers clientID's tools from its upstream server
// now, instead of waiting for the connection checker's next steady-state tick
// (ResolveToolSyncInterval — 10 minutes by default). It is the operator's
// answer to "I just changed this MCP server, pick it up", and the only such
// mechanism that applies to per-call clients: ReconnectClient rejects those
// outright, since they hold no persistent connection to re-establish.
//
// Three shapes, mirroring the connection checker's own branches:
//   - Live connection (sticky client): tools/list over it.
//   - Per-call client: an ephemeral connect-discover-close cycle via
//     performAdminToolDiscovery.
//   - Sticky client whose connection is currently down: a reconnect, which
//     discovers as part of the dial.
//
// Returns the number of tools the client is serving after the refresh.
//
// Does not change the client's State — that stays the connection checker's
// sole authority, so a failed refresh reports an error to the caller without
// marking the client Unstable behind their back. The reconnect branch is the
// exception, and only because connectToMCPClient owns that transition anyway.
func (m *MCPManager) RefreshClientTools(ctx context.Context, clientID string) (int, error) {
	if ctx == nil {
		ctx = m.ctx
	}

	m.mu.RLock()
	clientState, exists := m.clientMap[clientID]
	var (
		conn           *client.Client
		config         *schemas.MCPClientConfig
		connGeneration uint64
		state          schemas.MCPConnectionState
		awaiting       bool
	)
	if exists && clientState != nil {
		conn = clientState.Conn
		config = m.config(clientID)
		connGeneration = clientState.ConnGeneration
		state = clientState.State
		awaiting = m.awaitingVerification(clientID, clientState)
	}
	m.mu.RUnlock()

	if !exists {
		return 0, fmt.Errorf("mcp client %s: %w", clientID, schemas.ErrMCPClientNotFound)
	}
	if config == nil {
		return 0, fmt.Errorf("mcp client %s has no execution config to discover with", clientID)
	}
	switch state {
	case schemas.MCPConnectionStateDisabled:
		// A disabled client has no workers and no connection; discovering for
		// it would install tools nothing can execute.
		return 0, fmt.Errorf("cannot refresh tools for a disabled MCP client, enable the client first: %w", schemas.ErrMCPRefreshNotApplicable)
	case schemas.MCPConnectionStateNeedsReauth:
		// The credential is confirmed dead, so every discovery shape below
		// would fail on auth. Say so plainly instead of surfacing a raw 401.
		return 0, fmt.Errorf("mcp client %s needs reauthorization before its tools can be refreshed: %w", config.Name, schemas.ErrMCPRefreshNotApplicable)
	}
	// A client still awaiting its one-time admin flow must not be refreshed:
	// a refresh is not that flow, and must not stand in for it. Checked against
	// the record of the step rather than State alone for the same reason
	// EnableClient does: State is the thing automatic paths keep losing. The
	// record is read as awaitingVerification reads it, so a verification whose
	// discovery landed in this process counts before the Account serves the
	// cleared record.
	if awaiting || state == schemas.MCPConnectionStatePendingVerification {
		return 0, fmt.Errorf("mcp client %s is awaiting admin verification, complete that instead of refreshing its tools: %w", config.Name, schemas.ErrMCPRefreshNotApplicable)
	}
	// A client with per_user_discovery on has no tool list of its own to
	// refresh, and no admin credential to discover one with.
	if perUserDiscoveryOn(config) {
		return 0, fmt.Errorf("mcp client %s keeps a discovery per caller, so it has no shared tool list to refresh; refresh a caller's tools from their session instead: %w", config.Name, schemas.ErrMCPRefreshNotApplicable)
	}

	if config.ConnectionType == schemas.MCPConnectionTypeOpenAPI {
		return m.rebuildOpenAPIClient(ctx, clientID)
	}

	switch {
	case conn != nil:
		// Marked as a check for the same reason the periodic checker marks its
		// own list_tools (see ClientConnectionChecker.markAsCheck): this is
		// Bifrost's own maintenance traffic, not a caller's inference request,
		// and plugins gate on that distinction.
		attemptCtx, cancel := context.WithTimeout(ctx, ConnectionCheckTimeout)
		defer cancel()
		bfCtx := schemas.NewBifrostContext(attemptCtx, schemas.NoDeadline)
		bfCtx.SetValue(schemas.BifrostContextKeyMCPHealthCheckRequest, true)

		tools, err := m.runListToolsWithHooks(bfCtx, conn, config.Name)
		if err != nil {
			return 0, fmt.Errorf("failed to list tools for MCP client %s: %w", config.Name, err)
		}
		discovery := &schemas.MCPDiscovery{Tools: tools}
		m.listResourcesAndPrompts(bfCtx, ConnectionCheckTimeout, conn, config.Name, conn.GetServerCapabilities(), discovery, m.installedDiscovery(config))
		if !m.writeBackDiscovery(clientID, connGeneration, discovery, false) {
			// Dropped as stale: a reconnect swapped the connection while this
			// list was in flight, so these tools were never installed and the
			// client is still serving whatever that reconnect discovered.
			return m.installedToolCount(clientID), nil
		}
		// tools/list cannot see instructions, and an operator refreshing after editing
		// them upstream would otherwise get back only half of what they asked for.
		m.refreshServerInstructions(ctx, config, clientID, connGeneration)
		return len(tools), nil

	case m.credStore.RequiresPerCallConnection(config):
		// Same ephemeral cycle the checker's per-call branch runs; it dials,
		// lists, and closes, so there is no connection to keep or reuse.
		attemptCtx, cancel := context.WithTimeout(ctx, ConnectionCheckTimeout)
		defer cancel()

		discovery, err := m.performAdminToolDiscovery(attemptCtx, config, ConnectionCheckTimeout)
		if err != nil {
			return 0, fmt.Errorf("failed to discover tools for MCP client %s: %w", config.Name, err)
		}
		if !m.writeBackDiscovery(clientID, connGeneration, discovery, true) {
			// Same staleness guard as the live branch above.
			return m.installedToolCount(clientID), nil
		}
		return len(discovery.Tools), nil

	default:
		// Sticky client with no live connection (still Unstable from an
		// earlier failed connect, say). Discovery is part of the dial, so a
		// successful reconnect has already installed the fresh tools —
		// including firing the tools-change callback — by the time this
		// returns.
		if err := m.ReconnectClient(clientID); err != nil {
			return 0, fmt.Errorf("failed to refresh tools for MCP client %s: %w", config.Name, err)
		}
		return m.installedToolCount(clientID), nil
	}
}

// AddClient adds a new MCP client to the manager.
// It validates the client configuration and establishes a connection.
// If connection fails, the client entry is retained in Disconnected state and
// a health monitor is started to automatically reconnect with exponential backoff.
//
// Parameters:
//   - config: MCP client configuration
//
// Returns:
//   - error: Any error that occurred during client addition or connection
//
// AddClient connects the MCP client with this ID, whose configuration it reads from the Account,
// using the provided context for request-scoped connect hooks. Existing transport lifetimes still
// use the manager context so persistent MCP connections are not tied to the caller. A dial that
// fails keeps the client, unstable with the failure recorded, and a connection checker recovers it
// (see keepAfterFailedDial); the dial's error is returned.
func (m *MCPManager) AddClient(requestCtx context.Context, id string) error {
	config := m.config(id)
	if config == nil {
		return fmt.Errorf("mcp client %s is not configured in the account: %w", id, schemas.ErrMCPClientNotFound)
	}
	_, err := m.addClient(requestCtx, config)
	return err
}

// addClient is AddClient. dialed reports whether the dial was reached, so a caller can tell a
// failed dial, whose client is kept, from a client refused before it, which is not added.
func (m *MCPManager) addClient(requestCtx context.Context, config *schemas.MCPClientConfig) (dialed bool, retErr error) {
	if requestCtx == nil {
		requestCtx = m.ctx
	}
	if err := ValidateClientConfig(config); err != nil {
		return false, fmt.Errorf("invalid MCP client configuration: %w", err)
	}
	// Make a copy of the config to use after unlocking
	configCopy := config

	// The Account keeps names unique; core's own internal client is the one other name it holds.
	// That name is checked first: the new client's record is already in the Account, so looking the
	// name up there would find the new client itself and let it take the internal client's tools.
	if config.Name == internalClientConfig.Name && config.ID != internalClientConfig.ID {
		return false, fmt.Errorf("MCP client with name '%s' already exists", config.Name)
	}
	if existing := m.configByName(config.Name); existing != nil && existing.ID != config.ID {
		return false, fmt.Errorf("MCP client with name '%s' already exists", config.Name)
	}

	m.mu.Lock()
	if m.ctx.Err() != nil {
		m.mu.Unlock()
		return false, m.ctx.Err()
	}

	if _, ok := m.clientMap[config.ID]; ok {
		m.mu.Unlock()
		return false, fmt.Errorf("client %s already exists", config.Name)
	}

	// Disabled clients get a dormant placeholder — no connection, no workers.
	if config.Disabled {
		clientState := &clientConn{
			Name:                config.Name,
			State:               schemas.MCPConnectionStateDisabled,
			ConnectionInfo:      &schemas.MCPClientConnectionInfo{Type: config.ConnectionType},
			dialed:              config,
			pendingVerification: config.PendingVerification,
		}
		// A per-call client whose tools the discovery store holds shows its URL while disabled,
		// still with no connection and no workers.
		if m.credStore.RequiresPerCallConnection(config) && len(m.installedDiscovery(config).GetTools()) > 0 && config.ConnectionString != nil {
			url := config.ConnectionString.GetValue()
			clientState.ConnectionInfo.ConnectionURL = &url
		}
		m.clientMap[config.ID] = clientState
		m.mu.Unlock()
		m.logger.Debug("%s MCP client '%s' registered in disabled state", MCPLogPrefix, config.Name)
		return false, nil
	}

	// Create placeholder entry
	placeholder := &clientConn{
		Name: config.Name,
		ConnectionInfo: &schemas.MCPClientConnectionInfo{
			Type: config.ConnectionType,
		},
		dialed:              config,
		pendingVerification: config.PendingVerification,
	}
	m.clientMap[config.ID] = placeholder

	// Claim the per-client exclusive-op slot before the placeholder becomes
	// visible below (m.mu.Unlock): every other entry point that dials this
	// client (ReconnectClient, EnableClient, UpdateClient, ...) already
	// guards itself the same way, and without this guard here one of them
	// could start a concurrent dial for this ID the instant the placeholder
	// is published, racing this function's own connect below. config.ID was
	// just confirmed absent from clientMap under the same lock, so no
	// exclusive op can already be tracking it, so !ok is not expected. It is
	// taken without pre-empting a checker reconnect: m.mu is held here, and a
	// stopping dial needs it.
	finish, ok := m.beginClientOp(config.ID, nil, false)
	if !ok {
		delete(m.clientMap, config.ID)
		m.mu.Unlock()
		return false, fmt.Errorf("mcp client %s: %w", config.Name, ErrMCPClientBusy)
	}
	defer func() { finish(retErr) }()

	// Temporarily unlock for the connection attempt
	// This is to avoid deadlocks when the connection attempt is made
	m.mu.Unlock()

	// A client created before its one-time admin step (an OAuth sign-in, or
	// verification of per-user headers or a token exchange) has nothing the
	// normal connect or per-call paths could run with: they would fail, or land
	// the client in a state that hides the missing step. Park it in
	// pending_verification until an admin completes the step (initiate-
	// verification, verify-headers or verify-exchange); the client's record of
	// that step is cleared then, and the next load takes the normal path.
	if awaitsAdminVerification(config) {
		m.mu.Lock()
		if client, exists := m.clientMap[config.ID]; exists {
			if config.ConnectionString != nil {
				url := config.ConnectionString.GetValue()
				client.ConnectionInfo.ConnectionURL = &url
			}
			client.State = schemas.MCPConnectionStatePendingVerification
		}
		m.mu.Unlock()
		m.logger.Debug("%s MCP client '%s' (auth_type=%s) registered in pending_verification (awaiting its admin step)", MCPLogPrefix, config.Name, config.AuthType)
		return false, nil
	}

	// Per-user auth types: skip persistent connection. Auth is per-request at
	// runtime. The admin verifies the configuration via a sample login before
	// this is called, and tools are populated separately via SetClientDiscovery().
	if m.credStore.RequiresPerCallConnection(configCopy) {
		m.mu.Lock()
		if client, exists := m.clientMap[config.ID]; exists {
			if config.ConnectionString != nil {
				url := config.ConnectionString.GetValue()
				client.ConnectionInfo.ConnectionURL = &url
			}
			// No dedicated "pending tools" state: Healthy + an empty
			// discovery already says "no tools discovered yet" on its own;
			// nothing downstream (execution gating, GetToolPerClient)
			// ever treated the two differently. What a per-call client
			// discovered before a restart reaches it through the discovery
			// store, which is filled before the client is added.
			markClientHealthy(client)
			m.logger.Debug("%s Per-user (%s) MCP client '%s' registered (connection deferred to runtime)", MCPLogPrefix, config.AuthType, config.Name)
			// The change hash is seeded from what the store already holds (installing a saved
			// discovery is not a change), so an identical rediscovery no-ops; a store holding
			// nothing for the client leaves it empty, so the first discovery is stored.
			if installed := m.installedDiscovery(config); !installed.IsEmpty() {
				client.LastDiscoveryHash = computeDiscoveryHash(installed)
			}
		}
		m.mu.Unlock()
		// A client with per_user_discovery on keeps no admin credential to
		// discover or check with: each caller discovers with their own.
		if perUserDiscoveryOn(config) {
			return false, nil
		}
		// A client with nothing to restore gets its first discovery pass
		// synchronously here — mirrors per_user_headers/token_exchange's own
		// admin-verify-at-setup-time step (VerifyHeadersConnection /
		// VerifyPerUserOAuthConnection, run by the create/verify HTTP
		// handler before this ever runs). Shared oauth/headers/none have no
		// such separate step, so without this they'd sit at Healthy/0-tools
		// until the periodic checker's first tick — which, since Start()
		// uses the slow healthyInterval (not the fast Unstable one) for a
		// client that already starts Healthy, could be minutes away.
		// A failure does not fail the add: it is recorded as the client's
		// state, and the checker started below retries it. Tools the
		// discovery store already holds count as restored.
		if len(m.installedDiscovery(config).GetTools()) == 0 {
			if discovery, discErr := m.performAdminToolDiscovery(requestCtx, config, 0); discErr != nil {
				m.recordFailedFirstDiscovery(config.ID, config.Name, discErr)
			} else {
				m.SetClientDiscovery(config.ID, discovery)
			}
		}
		if m.ctx.Err() != nil {
			return false, m.ctx.Err()
		}
		// Start the connection checker so this client's tools stay current
		// going forward. Released BEFORE this, mirroring connectToMCPClient's
		// own success path (StartMonitoring -> Start() takes m.mu.RLock
		// internally, so calling it under the write lock above would deadlock).
		m.startPerCallChecker(config)
		return false, nil
	}

	// Connect using the copied config
	if err := m.connectToMCPClient(requestCtx, configCopy); err != nil {
		m.keepAfterFailedDial(configCopy, placeholder)
		// Returned as is: the caller says the connect failed, and repeating it
		// here is how create errors came to read "failed to connect" three times.
		return true, err
	}

	return true, nil
}

// keepAfterFailedDial keeps a client whose first dial failed, at boot as after a write: the entry
// the failed dial left unstable, with its failure recorded and no tools, gets a checker that
// recovers it, so a client saved while its upstream is down connects once the upstream is back.
// Nothing is kept once entry is no longer the client's: recovering a client removed meanwhile would
// bring it back.
func (m *MCPManager) keepAfterFailedDial(config *schemas.MCPClientConfig, entry *clientConn) {
	m.mu.RLock()
	current := m.clientMap[config.ID]
	m.mu.RUnlock()
	if current != entry {
		return
	}
	isPingAvailable := true
	if config.IsPingAvailable != nil {
		isPingAvailable = *config.IsPingAvailable
	}
	syncInterval := ResolveToolSyncInterval(config, m.checkerManager.GetGlobalInterval())
	m.checkerManager.StartChecking(NewClientConnectionChecker(m, config.ID, syncInterval, isPingAvailable, m.logger))
}

// verifyConnectionType is the transport a one-shot verification dials and
// reports to connect plugins: SSE for an SSE client, as its live connection
// is, and streamable HTTP for every other client.
func verifyConnectionType(config *schemas.MCPClientConfig) schemas.MCPConnectionType {
	if config.ConnectionType == schemas.MCPConnectionTypeSSE {
		return schemas.MCPConnectionTypeSSE
	}
	return schemas.MCPConnectionTypeHTTP
}

// newVerifyTransport builds the transport a one-shot verification dials at
// url, of verifyConnectionType's kind, sending headers on every request and
// honouring the client's TLS settings. An SSE-only server cannot be reached
// over streamable HTTP at all.
func (m *MCPManager) newVerifyTransport(config *schemas.MCPClientConfig, url string, headers map[string]string) (transport.Interface, error) {
	tlsClient, err := m.buildTLSHTTPClient(config)
	if err != nil {
		return nil, fmt.Errorf("failed to build TLS HTTP client for verification: %w", err)
	}
	if verifyConnectionType(config) == schemas.MCPConnectionTypeSSE {
		opts := []transport.ClientOption{transport.WithHeaders(headers)}
		if tlsClient != nil {
			opts = append(opts, transport.WithHTTPClient(tlsClient))
		}
		sseTransport, err := transport.NewSSE(url, append(opts, signerSafeSSELogger(config)...)...)
		if err != nil {
			return nil, fmt.Errorf("failed to create SSE transport for verification: %w", network.WithoutURL(err))
		}
		return signerSafeTransport(config, sseTransport), nil
	}
	opts := []transport.StreamableHTTPCOption{transport.WithHTTPHeaders(headers)}
	if tlsClient != nil {
		opts = append(opts, transport.WithHTTPBasicClient(tlsClient))
	}
	httpTransport, err := transport.NewStreamableHTTP(url, append(opts, signerSafeHTTPLogger(config)...)...)
	if err != nil {
		return nil, fmt.Errorf("failed to create HTTP transport for verification: %w", network.WithoutURL(err))
	}
	return signerSafeTransport(config, httpTransport), nil
}

// VerifyClient checks that the client config describes connects, as a build of it would, and keeps
// no connection: it dials the upstream with the credential the client would connect with, through
// the connect plugin gate, initializes, lists what the server offers, closes the connection and
// returns what it discovered. It checks a shared HTTP or SSE client, sticky or per call. A stdio
// client is neither started nor passed through the gate: only its configured command is looked up
// on PATH (see stdioCommandError), and nil discovery is returned for it. It answers nil, nil for a client it cannot check without building it or that a
// build would not dial: an in-process or OpenAPI client (nothing is dialed until a tool is called),
// a disabled client, a client waiting for its admin step, and a client whose callers bring their
// own credential (its admin step checks it). A client_credentials token it
// mints is cached under the credentials it was minted with, the token a build of the same record
// uses. An aws_sigv4 signer refusal (a message endpoint on another origin, a redirect) stays behind
// the error it returns, as a connect's does (connectGateFailure).
func (m *MCPManager) VerifyClient(ctx context.Context, config *schemas.MCPClientConfig) (*schemas.MCPDiscovery, error) {
	if err := ValidateClientConfig(config); err != nil {
		return nil, fmt.Errorf("invalid MCP client configuration: %w", err)
	}
	if config.Disabled || awaitsAdminVerification(config) || config.AuthType.IsPerUser() {
		return nil, nil
	}
	if config.ConnectionType == schemas.MCPConnectionTypeSTDIO {
		return nil, stdioCommandError(config)
	}
	if config.ConnectionType != schemas.MCPConnectionTypeHTTP && config.ConnectionType != schemas.MCPConnectionTypeSSE {
		return nil, nil
	}
	authHeaders, err := m.credStore.ConnectionHeaders(schemas.NewBifrostContext(ctx, schemas.NoDeadline), config)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve the client's credential: %w", err)
	}
	headers := make(map[string]string, len(authHeaders))
	for k := range authHeaders {
		headers[k] = authHeaders.Get(k)
	}
	return m.verifyHeadersConnection(ctx, config, headers, 0, true)
}

// stdioCommandError reports, without starting the process or running any hook, whether a stdio
// client's configured command resolves on this process's PATH, as starting it resolves it, and
// whether its arguments can be passed to that command safely (see resolveStdioExecCommand). A
// failure wraps schemas.ErrMCPStdioCommandUnavailable. The environment variables the client lists
// are checked when its process is started, not here.
func stdioCommandError(config *schemas.MCPClientConfig) error {
	if _, err := exec.LookPath(config.StdioConfig.Command); err != nil {
		return fmt.Errorf("%w: %w", schemas.ErrMCPStdioCommandUnavailable, err)
	}
	// The real LookPath, not the result above: an explicit cmd /c launch is
	// checked against the command it names, which resolves separately.
	if _, _, _, err := resolveStdioExecCommand(runtime.GOOS, config.StdioConfig.Command, config.StdioConfig.Args, exec.LookPath); err != nil {
		return fmt.Errorf("%w: %w", schemas.ErrMCPStdioCommandUnavailable, err)
	}
	return nil
}

// resolveStdioExecCommand returns the command and arguments to start a stdio
// client's process with, plus, when the process must be started with an
// explicit Windows command line, that command line. On Windows a command that
// resolves to a .cmd or .bat file (the shims package managers install for
// tools such as npx) cannot be started directly, so it is run through
// cmd.exe. An explicit cmd /c launch of one command (the form Windows MCP
// configurations are commonly written in, such as cmd /c npx or
// cmd /c node -e <script>) is resolved the same way, because handing its
// arguments to cmd.exe as argv lets cmd.exe read an argument holding a space,
// a quote or a metacharacter as shell syntax: a shim gets the explicit
// command line below, and an executable is started directly, so its arguments
// (a node -e script among them) reach it as written. Every other command is
// returned as configured, including a cmd.exe launch whose arguments are
// written for cmd.exe itself (a shell command string, a builtin, a %name%
// expansion, a standalone shell operator, or switches before /c) and a
// command that does not resolve, so starting it reports the same result as
// before. The returned arguments never share storage with args.
//
// The shim is not started by handing cmd.exe the resolved path and the
// arguments as separate argv entries: os/exec quotes argv for
// CommandLineToArgvW, which cmd.exe does not use, so an argument holding a
// cmd.exe metacharacter such as &, | or ^ would be read as shell syntax
// instead of argument text, on the first parse and again when the shim
// forwards its arguments with %*. Instead the caller starts cmd.exe with the
// returned command line (SysProcAttr.CmdLine), in which the resolved path and
// every argument are wrapped in double quotes, the form that survives both
// parses, with /d so no AutoRun command runs first and /v:off so !name! is
// not expanded. A double quote, a line break or a % cannot be quoted that
// way: cmd.exe expands %name% even inside quotes, and the other two end the
// quoted text or the command. An argument, or a resolved path, holding one
// is refused rather than passed on, and the refusal does not quote the
// argument, which may hold a credential. A shim found only in the current
// directory (exec.ErrDot) is refused too: starting it would run whatever
// .cmd or .bat file the working directory happens to hold.
func resolveStdioExecCommand(goos, command string, args []string, lookPath func(string) (string, error)) (string, []string, string, error) {
	if goos != "windows" {
		return command, slices.Clone(args), "", nil
	}
	if base := stdioCommandBase(command); strings.EqualFold(base, "cmd") || strings.EqualFold(base, "cmd.exe") {
		return resolveStdioCmdExeLaunch(command, args, lookPath)
	}
	resolved, lookErr := lookPath(command)
	if ext := stdioCommandExt(resolved); !strings.EqualFold(ext, ".cmd") && !strings.EqualFold(ext, ".bat") {
		return command, slices.Clone(args), "", nil
	}
	if errors.Is(lookErr, exec.ErrDot) {
		return "", nil, "", fmt.Errorf("the stdio command resolves to a .cmd or .bat file in the current directory, which is not started: %w", exec.ErrDot)
	}
	cmdLine, err := stdioCmdExeCommandLine(resolved, args)
	if err != nil {
		return "", nil, "", err
	}
	return "cmd.exe", slices.Clone(args), cmdLine, nil
}

// resolveStdioCmdExeLaunch resolves an explicit cmd /c launch of one command
// on Windows. Only the exact shape cmd /c <command> <args...> is rewritten,
// and only when <command> resolves to a .cmd/.bat shim or an executable and
// the arguments carry nothing written for cmd.exe to interpret (see
// stdioArgsWrittenForCmdExe): a shim is then run through the explicit command
// line a bare shim gets, and an executable is started directly with its
// arguments as configured. Anything else — switches before /c, /k, a shell
// command string or builtin in place of <command>, a command that does not
// resolve, arguments holding a %name% expansion or a standalone shell
// operator — is returned as configured, so a launch that worked through
// cmd.exe keeps working the same way. A shim found only in the current
// directory is refused, as a bare one is.
func resolveStdioCmdExeLaunch(command string, args []string, lookPath func(string) (string, error)) (string, []string, string, error) {
	asConfigured := func() (string, []string, string, error) {
		return command, slices.Clone(args), "", nil
	}
	if len(args) < 2 || !strings.EqualFold(args[0], "/c") {
		return asConfigured()
	}
	inner, innerArgs := args[1], args[2:]
	if base := stdioCommandBase(inner); strings.EqualFold(base, "cmd") || strings.EqualFold(base, "cmd.exe") {
		// cmd /c cmd /c <command>: resolve the launch the inner cmd.exe
		// would have run, unless its arguments are written for cmd.exe.
		if stdioArgsWrittenForCmdExe(innerArgs, false) {
			return asConfigured()
		}
		return resolveStdioCmdExeLaunch(inner, innerArgs, lookPath)
	}
	resolved, lookErr := lookPath(inner)
	switch ext := stdioCommandExt(resolved); {
	case strings.EqualFold(ext, ".cmd"), strings.EqualFold(ext, ".bat"):
		if errors.Is(lookErr, exec.ErrDot) {
			return "", nil, "", fmt.Errorf("the stdio command resolves to a .cmd or .bat file in the current directory, which is not started: %w", exec.ErrDot)
		}
		if lookErr != nil || stdioArgsWrittenForCmdExe(innerArgs, true) {
			return asConfigured()
		}
		cmdLine, err := stdioCmdExeCommandLine(resolved, innerArgs)
		if err != nil {
			return asConfigured()
		}
		return "cmd.exe", slices.Clone(innerArgs), cmdLine, nil
	case strings.EqualFold(ext, ".exe"), strings.EqualFold(ext, ".com"):
		if lookErr != nil || stdioArgsWrittenForCmdExe(innerArgs, false) {
			return asConfigured()
		}
		return inner, slices.Clone(innerArgs), "", nil
	default:
		return asConfigured()
	}
}

// stdioArgsWrittenForCmdExe reports whether args hold something a
// configuration writes for cmd.exe itself to interpret, which rewriting the
// launch would change: a % (a %name% expansion, which cmd.exe performs even
// inside quotes) or a standalone shell operator chaining or redirecting
// another command. When the launch still goes through cmd.exe, a double
// quote or a line break counts too, since neither can be quoted as literal
// argument text there; started directly, an executable receives both as
// written, so they do not.
func stdioArgsWrittenForCmdExe(args []string, throughCmdExe bool) bool {
	for _, arg := range args {
		switch arg {
		case "&", "&&", "|", "||", ">", ">>", "<", "<<":
			return true
		}
		if strings.Contains(arg, "%") {
			return true
		}
		if throughCmdExe && strings.ContainsAny(arg, "\"\r\n") {
			return true
		}
	}
	return false
}

// stdioCmdExeCommandLine builds the cmd.exe command line that runs the .cmd
// or .bat file at resolved with args. /s makes cmd.exe strip the outermost
// pair of quotes around the command, leaving the resolved path and each
// argument quoted as written.
func stdioCmdExeCommandLine(resolved string, args []string) (string, error) {
	var b strings.Builder
	b.WriteString(`cmd.exe /d /e:on /v:off /s /c "`)
	quoted, err := quoteStdioCmdExeArgument(resolved)
	if err != nil {
		return "", err
	}
	b.WriteString(quoted)
	for _, arg := range args {
		quoted, err := quoteStdioCmdExeArgument(arg)
		if err != nil {
			return "", err
		}
		b.WriteByte(' ')
		b.WriteString(quoted)
	}
	b.WriteByte('"')
	return b.String(), nil
}

// quoteStdioCmdExeArgument wraps one argument in double quotes for cmd.exe.
// Backslashes at the end are doubled so the program the shim starts does not
// read the closing quote as escaped. An argument holding a double quote, a
// line break or a % is refused: none of them can be carried through cmd.exe
// as literal argument text.
func quoteStdioCmdExeArgument(arg string) (string, error) {
	if strings.ContainsAny(arg, "\"%\r\n") {
		return "", errors.New("a stdio argument contains a double quote, a line break or a %, which cannot be passed safely through cmd.exe on Windows; point the command at an executable instead of a .cmd or .bat shim")
	}
	trailing := len(arg) - len(strings.TrimRight(arg, `\`))
	return `"` + arg + strings.Repeat(`\`, trailing) + `"`, nil
}

// stdioCommandBase returns the final element of a command path, treating both
// / and \ as separators so a Windows path is read the same on every platform.
func stdioCommandBase(command string) string {
	if i := strings.LastIndexAny(command, `/\`); i >= 0 {
		return command[i+1:]
	}
	return command
}

// stdioCommandExt returns the extension of a command path's final element,
// including the dot, or "" when it has none.
func stdioCommandExt(command string) string {
	base := stdioCommandBase(command)
	if i := strings.LastIndex(base, "."); i > 0 {
		return base[i:]
	}
	return ""
}

// VerifyPerUserOAuthConnection creates a temporary MCP connection using the
// provided access token to verify the server is reachable and discover available
// tools. The connection is closed after verification. This is used during
// per-user OAuth client setup when the admin does a test login to validate the
// OAuth configuration before saving the MCP client.
//
// Parameters:
//   - config: MCP client configuration (connection URL, name, etc.)
//   - accessToken: temporary OAuth access token from the admin's test login
//
// Returns:
//   - map[string]schemas.ChatTool: discovered tools keyed by prefixed name
//   - error: any error during verification
func (m *MCPManager) VerifyPerUserOAuthConnection(ctx context.Context, config *schemas.MCPClientConfig, accessToken string) (*schemas.MCPDiscovery, error) {
	return m.verifyPerUserOAuthConnection(ctx, config, accessToken, 0)
}

// verifyPerUserOAuthConnection is VerifyPerUserOAuthConnection; eachList > 0 gives each resources and
// prompts list its own budget (see listResourcesAndPrompts).
func (m *MCPManager) verifyPerUserOAuthConnection(ctx context.Context, config *schemas.MCPClientConfig, accessToken string, eachList time.Duration) (*schemas.MCPDiscovery, error) {
	if config.ConnectionString == nil || config.ConnectionString.GetValue() == "" {
		return nil, fmt.Errorf("connection URL is required for per-user OAuth verification")
	}

	// Build prepared inputs for the typed connect plugin gate. PreHooks may mutate
	// Headers / ConnectionString — the mutated values are passed to the transport below.
	// Copy non-Authorization headers from config.Headers so verification sees the same
	// tenant/custom headers as the normal connect path. Authorization is re-injected
	// after PreHooks run (the OAuth bearer comes from the access token, not config).
	url := config.ConnectionString.GetValue()
	preparedHeaders := make(map[string]string, len(config.Headers))
	for k, v := range config.Headers {
		if strings.EqualFold(k, "Authorization") {
			continue
		}
		preparedHeaders[k] = v.GetValue()
	}
	connectReq := &schemas.BifrostMCPConnectRequest{
		ClientName:       config.Name,
		ConnectionType:   verifyConnectionType(config),
		AuthType:         config.AuthType,
		ConnectionString: &url,
		Headers:          preparedHeaders,
	}

	verifyCtx, cancel := context.WithTimeout(ctx, MCPClientConnectionEstablishTimeout)
	defer cancel()
	gateCtx := schemas.NewBifrostContext(verifyCtx, schemas.NoDeadline)
	// This probe never carries the caller's identity, whether it is the periodic connection
	// checker's per-call branch or an admin's interactive test login: gateCtx is always built fresh,
	// never derived from ctx's own grant. Marking it lets a governance-style hook tell that apart
	// from a real request that lost its grant, the way markAsCheck does for the live-connection
	// ping/list-tools path.
	gateCtx.SetValue(schemas.BifrostContextKeyMCPHealthCheckRequest, true)

	var tempClient *client.Client
	defer func() {
		if tempClient != nil {
			tempClient.Close()
		}
	}()
	start := time.Now()

	// Lifted out of the closure below, where initResult is scoped, so the discovered
	// instructions can be returned alongside the tools from the same handshake.
	var serverInstructions string
	_, gateErr := m.runConnectWithPluginPipeline(gateCtx, connectReq, func(preReq *schemas.BifrostMCPConnectRequest) (*schemas.BifrostMCPConnectResponse, error) {
		// Use mutated URL/headers
		finalURL := url
		if preReq.ConnectionString != nil {
			finalURL = *preReq.ConnectionString
		}

		// Copy mutated headers and add Authorization AFTER all PreHooks ran. Copying
		// (rather than mutating preReq.Headers in place) avoids leaking the bearer token
		// back into the request that PreHook plugins may still reference.
		finalHeaders := make(map[string]string, len(preReq.Headers)+1)
		maps.Copy(finalHeaders, preReq.Headers)
		finalHeaders["Authorization"] = fmt.Sprintf("Bearer %s", accessToken)

		verifyTransport, tErr := m.newVerifyTransport(config, finalURL, finalHeaders)
		if tErr != nil {
			return nil, tErr
		}
		tempClient = client.NewClient(verifyTransport)
		if startErr := network.WithoutURL(tempClient.Start(verifyCtx)); startErr != nil {
			return nil, fmt.Errorf("failed to start MCP connection for verification: %w", startErr)
		}

		initRequest := mcp.InitializeRequest{
			Params: mcp.InitializeParams{
				ProtocolVersion: mcp.LATEST_PROTOCOL_VERSION,
				Capabilities:    clientCapabilitiesFor(config),
				ClientInfo: mcp.Implementation{
					Name:    fmt.Sprintf("Bifrost-%s-verify", config.Name),
					Version: "1.0.0",
				},
			},
		}
		initResult, initErr := initializeClient(verifyCtx, tempClient, initRequest, m.maxProtocolVersionFor(config))
		if initErr != nil {
			return nil, fmt.Errorf("failed to initialize MCP connection for verification: %w", initErr)
		}
		// This handshake is unpinned, so it is where an upstream that moved to a newer revision is noticed.
		m.notePerCallVersion(config.ID, finalURL, tempClient.ProtocolVersion())

		resp := &schemas.BifrostMCPConnectResponse{
			ConnectionInfo: &schemas.MCPClientConnectionInfo{
				Type:          verifyConnectionType(config),
				ConnectionURL: &finalURL,
			},
			ExtraFields: schemas.BifrostMCPResponseExtraFields{
				Latency: time.Since(start).Milliseconds(),
			},
		}
		if initResult != nil {
			resp.ProtocolVersion = initResult.ProtocolVersion
			resp.Instructions = initResult.Instructions
			serverInstructions = initResult.Instructions
			resp.ServerInfo = &schemas.MCPServerInfo{
				Name:    initResult.ServerInfo.Name,
				Version: initResult.ServerInfo.Version,
			}
			resp.ServerCapabilities = &schemas.MCPServerCapabilities{
				Tools:     initResult.Capabilities.Tools != nil,
				Resources: initResult.Capabilities.Resources != nil,
				Prompts:   initResult.Capabilities.Prompts != nil,
				Logging:   initResult.Capabilities.Logging != nil,
			}
		}
		return resp, nil
	})

	if gateErr != nil {
		return nil, fmt.Errorf("failed to verify MCP connection: %s", gateErr.GetErrorString())
	}
	if tempClient == nil {
		// Plugin short-circuited connect with a synthetic success response. We have no live
		// socket to query for tools — surface this as an error since tool discovery is the
		// whole point of OAuth verification.
		return nil, fmt.Errorf("OAuth verification was short-circuited by plugin; cannot discover tools without a live connection")
	}

	// Discover tools through the list_tools plugin gate. PostHook may filter or augment
	// the discovered set.
	tools, err := m.runListToolsWithHooks(verifyCtx, tempClient, config.Name)
	if err != nil {
		return nil, fmt.Errorf("failed to discover tools during verification: %w", err)
	}

	discovery := &schemas.MCPDiscovery{Tools: tools, Instructions: serverInstructions}
	// Without tools, tools/list never reached the server; its resources and prompts lists did.
	caps := tempClient.GetServerCapabilities()
	if err := m.listResourcesAndPrompts(verifyCtx, eachList, tempClient, config.Name, caps, discovery, m.installedDiscovery(config)); err != nil && caps.Tools == nil {
		return nil, fmt.Errorf("failed to list the server's resources and prompts during verification: %w", err)
	}

	m.logger.Info("%s Per-user OAuth verification succeeded for '%s': discovered %d tools", MCPLogPrefix, config.Name, len(tools))
	return discovery, nil
}

// VerifyHeadersConnection creates a temporary MCP connection using the
// provided user-submitted header values to verify the server is reachable
// and discover available tools. The connection is closed after verification.
//
// Used in three paths:
//   - Admin test flow: admin enters sample values during MCP client creation,
//     this runs an Initialize handshake against the upstream to validate the
//     schema (PerUserHeaderKeys) + discover tools. The discovered tools then
//     persist on the MCPClient row; the sample values are discarded.
//   - User submission flow: an end user submits their own values via the
//     workspace submit URL surfaced inline by MCPAuthRequiredError. The
//     handler runs this before upserting the row so a bad submission returns
//     422 immediately instead of failing on the next tool call.
//   - Shared headers/none per-call discovery: performAdminToolDiscovery's
//     periodic refresh for a client running per-call (needs_session_stickiness
//     nil/false). userHeaders here is whatever AdminConnectionHeaders
//     resolved, which may legitimately be empty for these auth types.
//   - Edit pre-flight: a shared headers/none client's new headers or TLS
//     settings are tried before the edit is stored.
//
// An SSE client is dialled over SSE, as its live connection is; every other
// client over streamable HTTP.
//
// Parameters:
//   - config: MCP client configuration (connection URL, name, PerUserHeaderKeys, etc.)
//   - userHeaders: caller-supplied header_name → value map. Must cover every
//     PerUserHeaderKeys entry for auth_type=per_user_headers (the caller
//     validates that before invoking); may be empty for shared headers/none.
//
// Returns:
//   - map[string]schemas.ChatTool: discovered tools keyed by prefixed name
//   - error: any error during verification
func (m *MCPManager) VerifyHeadersConnection(ctx context.Context, config *schemas.MCPClientConfig, userHeaders map[string]string) (*schemas.MCPDiscovery, error) {
	return m.verifyHeadersConnection(ctx, config, userHeaders, 0, false)
}

// verifyHeadersConnection is VerifyHeadersConnection; eachList as in verifyPerUserOAuthConnection.
// keepSignerRefusal keeps an aws_sigv4 signer refusal behind a failed gate's error, as
// connectGateFailure does for a connect, for the check a client gets before it is saved; the
// per-user and discovery callers get the gate's text alone, which their retry classifiers read.
func (m *MCPManager) verifyHeadersConnection(ctx context.Context, config *schemas.MCPClientConfig, userHeaders map[string]string, eachList time.Duration, keepSignerRefusal bool) (*schemas.MCPDiscovery, error) {
	if config.ConnectionString == nil || config.ConnectionString.GetValue() == "" {
		return nil, fmt.Errorf("connection URL is required for per-user headers verification")
	}
	// Non-empty userHeaders is only required for genuinely per-user auth:
	// PerUserHeaderKeys declares a schema of headers every caller must
	// supply, so an empty map there is always a caller bug. A shared
	// headers/none client (performAdminToolDiscovery's per-call discovery
	// path, added for the needs_session_stickiness feature) has no such
	// schema — it may legitimately have no admin-configured Authorization
	// header at all, with auth carried entirely by other static config
	// headers (already layered in below) or none.
	if config.AuthType == schemas.MCPAuthTypePerUserHeaders && len(userHeaders) == 0 {
		return nil, fmt.Errorf("user headers are required for per-user headers verification")
	}

	// Build prepared inputs for the typed connect plugin gate. Static admin
	// headers (minus Authorization and minus any PerUserHeaderKeys) are
	// plugin-visible; user-supplied credentials are layered AFTER PreHooks
	// run so plugins cannot read or rewrite them. Mirrors
	// VerifyPerUserOAuthConnection's Authorization-injection pattern.
	url := config.ConnectionString.GetValue()
	preparedHeaders := utils.FlattenHeaders(utils.StaticConfigHeaders(config))
	connectReq := &schemas.BifrostMCPConnectRequest{
		ClientName:       config.Name,
		ConnectionType:   verifyConnectionType(config),
		AuthType:         config.AuthType,
		ConnectionString: &url,
		Headers:          preparedHeaders,
	}

	verifyCtx, cancel := context.WithTimeout(ctx, MCPClientConnectionEstablishTimeout)
	defer cancel()
	gateCtx := schemas.NewBifrostContext(verifyCtx, schemas.NoDeadline)
	// This probe never carries the caller's identity, whether it is the periodic connection
	// checker's per-call branch or an admin's interactive test login: gateCtx is always built fresh,
	// never derived from ctx's own grant. Marking it lets a governance-style hook tell that apart
	// from a real request that lost its grant, the way markAsCheck does for the live-connection
	// ping/list-tools path.
	gateCtx.SetValue(schemas.BifrostContextKeyMCPHealthCheckRequest, true)

	var tempClient *client.Client
	defer func() {
		if tempClient != nil {
			tempClient.Close()
		}
	}()
	start := time.Now()

	// Lifted out of the closure below, where initResult is scoped, so the discovered
	// instructions can be returned alongside the tools from the same handshake.
	var serverInstructions string
	_, gateErr := m.runConnectWithPluginPipeline(gateCtx, connectReq, func(preReq *schemas.BifrostMCPConnectRequest) (*schemas.BifrostMCPConnectResponse, error) {
		finalURL := url
		if preReq.ConnectionString != nil {
			finalURL = *preReq.ConnectionString
		}

		// Copy mutated headers, then layer the user's credential values on
		// top. Copying (rather than mutating preReq.Headers in place) avoids
		// leaking the values back into the request that PreHook plugins may
		// still reference.
		finalHeaders := make(map[string]string, len(preReq.Headers)+len(userHeaders))
		maps.Copy(finalHeaders, preReq.Headers)
		for k, v := range userHeaders {
			finalHeaders[k] = v
		}

		verifyTransport, tErr := m.newVerifyTransport(config, finalURL, finalHeaders)
		if tErr != nil {
			return nil, tErr
		}
		tempClient = client.NewClient(verifyTransport)
		if startErr := network.WithoutURL(tempClient.Start(verifyCtx)); startErr != nil {
			return nil, fmt.Errorf("failed to start MCP connection for verification: %w", startErr)
		}

		initRequest := mcp.InitializeRequest{
			Params: mcp.InitializeParams{
				ProtocolVersion: mcp.LATEST_PROTOCOL_VERSION,
				Capabilities:    clientCapabilitiesFor(config),
				ClientInfo: mcp.Implementation{
					Name:    fmt.Sprintf("Bifrost-%s-verify", config.Name),
					Version: "1.0.0",
				},
			},
		}
		initResult, initErr := initializeClient(verifyCtx, tempClient, initRequest, m.maxProtocolVersionFor(config))
		if initErr != nil {
			return nil, fmt.Errorf("failed to initialize MCP connection for verification: %w", initErr)
		}
		// This handshake is unpinned, so it is where an upstream that moved to a newer revision is noticed.
		m.notePerCallVersion(config.ID, finalURL, tempClient.ProtocolVersion())

		resp := &schemas.BifrostMCPConnectResponse{
			ConnectionInfo: &schemas.MCPClientConnectionInfo{
				Type:          verifyConnectionType(config),
				ConnectionURL: &finalURL,
			},
			ExtraFields: schemas.BifrostMCPResponseExtraFields{
				Latency: time.Since(start).Milliseconds(),
			},
		}
		if initResult != nil {
			resp.ProtocolVersion = initResult.ProtocolVersion
			resp.Instructions = initResult.Instructions
			serverInstructions = initResult.Instructions
			resp.ServerInfo = &schemas.MCPServerInfo{
				Name:    initResult.ServerInfo.Name,
				Version: initResult.ServerInfo.Version,
			}
			resp.ServerCapabilities = &schemas.MCPServerCapabilities{
				Tools:     initResult.Capabilities.Tools != nil,
				Resources: initResult.Capabilities.Resources != nil,
				Prompts:   initResult.Capabilities.Prompts != nil,
				Logging:   initResult.Capabilities.Logging != nil,
			}
		}
		return resp, nil
	})

	if gateErr != nil {
		if keepSignerRefusal {
			return nil, fmt.Errorf("failed to verify MCP connection: %w", connectGateFailure(gateErr))
		}
		return nil, fmt.Errorf("failed to verify MCP connection: %s", gateErr.GetErrorString())
	}
	if tempClient == nil {
		return nil, fmt.Errorf("headers verification was short-circuited by plugin; cannot discover tools without a live connection")
	}

	tools, err := m.runListToolsWithHooks(verifyCtx, tempClient, config.Name)
	if err != nil {
		return nil, fmt.Errorf("failed to discover tools during verification: %w", err)
	}

	discovery := &schemas.MCPDiscovery{Tools: tools, Instructions: serverInstructions}
	// Without tools, tools/list never reached the server; its resources and prompts lists did.
	caps := tempClient.GetServerCapabilities()
	if err := m.listResourcesAndPrompts(verifyCtx, eachList, tempClient, config.Name, caps, discovery, m.installedDiscovery(config)); err != nil && caps.Tools == nil {
		return nil, fmt.Errorf("failed to list the server's resources and prompts during verification: %w", err)
	}

	m.logger.Info("%s Per-user headers verification succeeded for '%s': discovered %d tools", MCPLogPrefix, config.Name, len(tools))
	return discovery, nil
}

// performAdminToolDiscovery resolves the credential for a per-call client
// (via credStore.AdminConnectionHeaders) and runs a one-shot ephemeral
// connect-discover-close cycle, reusing the exact same verification
// functions the one-time bootstrap flow itself uses
// (VerifyPerUserOAuthConnection / VerifyHeadersConnection) — this is the
// periodic connection checker's per-call counterpart to reusing a live Conn
// for sticky clients.
//
// Covers two families:
//   - Per-user (per_user_oauth, per_user_headers, token_exchange): always
//     per-call, resolves the retained admin bootstrap credential — a
//     separate credential from any individual end user's own session.
//   - Shared (oauth, headers, none) running per-call via
//     needs_session_stickiness nil/false: resolves the same credential a
//     real tool call would (see each resolver's AdminConnectionHeaders —
//     there is no separate "admin" concept for these types).
func (m *MCPManager) performAdminToolDiscovery(ctx context.Context, config *schemas.MCPClientConfig, eachList time.Duration) (*schemas.MCPDiscovery, error) {
	// Discovery also serves caller-owned requests; either owner must be able
	// to cancel the temporary connection without canceling the other context.
	if err := m.ctx.Err(); err != nil {
		return nil, err
	}
	discoveryCtx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(m.ctx, cancel)
	defer func() {
		stop()
		cancel()
	}()
	ctx = discoveryCtx
	// last_user_credential: a stand-in sign-in the MCP server rejects is followed by the one before it.
	var discovery *schemas.MCPDiscovery
	tried := false
	err := m.credStore.TryAdminConnectionHeaders(ctx, config, func(headers http.Header) (bool, error) {
		tried = true
		var discErr error
		discovery, discErr = m.discoverWithHeaders(ctx, config, headers, eachList)
		return discErr != nil && isAuthFailureErrorText(discErr.Error()), discErr
	})
	if err != nil && !tried {
		return nil, fmt.Errorf("failed to resolve admin credential: %w", err)
	}
	if err != nil {
		return nil, err
	}
	return discovery, nil
}

// discoverWithHeaders runs the one-shot connect-discover-close cycle with a
// credential already resolved by the caller: the bearer it carries for the
// OAuth-shaped auth types, the headers themselves for the rest.
func (m *MCPManager) discoverWithHeaders(ctx context.Context, config *schemas.MCPClientConfig, headers http.Header, eachList time.Duration) (*schemas.MCPDiscovery, error) {
	// Empty AuthType is "headers" everywhere else (see UpdateClient); without this it
	// fell to the default below and refused discovery for any client that never set one.
	authType := config.AuthType
	if authType == "" {
		authType = schemas.MCPAuthTypeHeaders
	}
	switch authType {
	case schemas.MCPAuthTypePerUserOauth, schemas.MCPAuthTypeTokenExchange, schemas.MCPAuthTypeOauth, schemas.MCPAuthTypeClientCredentials:
		// All resolve to a bearer credential (the retained bootstrap token,
		// a client-credentials token for token exchange, the shared oauth
		// token, or a client_credentials grant token), so they share the
		// bearer-based one-shot verification path.
		accessToken := strings.TrimPrefix(headers.Get("Authorization"), "Bearer ")
		if accessToken == "" {
			return nil, fmt.Errorf("admin credential resolved no access token")
		}
		return m.verifyPerUserOAuthConnection(ctx, config, accessToken, eachList)
	case schemas.MCPAuthTypePerUserHeaders, schemas.MCPAuthTypeHeaders, schemas.MCPAuthTypeNone, schemas.MCPAuthTypeAWSSigV4:
		// aws_sigv4 resolves no headers: the HTTP client signs each request.
		userHeaders := make(map[string]string, len(headers))
		for k := range headers {
			userHeaders[k] = headers.Get(k)
		}
		return m.verifyHeadersConnection(ctx, config, userHeaders, eachList, false)
	default:
		return nil, fmt.Errorf("admin tool discovery not supported for auth_type %q", authType)
	}
}

// SetClientDiscovery installs a discovery discovered outside client creation: per-user verification,
// per-call discovery, or a cluster peer's stored result. A client that was in pending_verification
// also gets its connection checker started here.
//
// On a per-call client the install also moves ConnGeneration, so a check or refresh that began
// before it drops its tools and state instead of writing them over this discovery.
func (m *MCPManager) SetClientDiscovery(clientID string, discovery *schemas.MCPDiscovery) {
	if discovery == nil {
		discovery = &schemas.MCPDiscovery{}
	}
	tools, instructions := discovery.Tools, discovery.Instructions
	m.mu.Lock()
	client, exists := m.clientMap[clientID]
	config := m.config(clientID)
	if !exists || config == nil {
		m.mu.Unlock()
		return
	}
	// Replace the tool set wholesale, mirroring connectToMCPClient's swap and
	// the checker's writeBackTools: every caller passes a complete discovery
	// result, and merging into the existing map would keep tools the upstream
	// has since removed alive in memory (and on the hosted /mcp surface) while
	// the DB, which the discovery store writes from the passed-in set, has
	// already dropped them.
	if tools == nil {
		tools = make(map[string]schemas.ChatTool)
	}
	precomputeToolSerialization(tools)
	m.discoveryStore.SetDiscovery(m.ctx, config, &schemas.MCPDiscovery{
		Tools:             tools,
		Instructions:      instructions,
		Resources:         discovery.Resources,
		ResourceTemplates: discovery.ResourceTemplates,
		Prompts:           discovery.Prompts,
		DiscoveredAt:      time.Now(),
	})
	// Only the admin's own verification moves a pending client here (the
	// checker stays quiet for one and a refresh refuses it), and a pending
	// client has no checker: AddClient and EnableClient start none until the
	// admin acts. Leaving pending is when it needs one, or its tools are never
	// synced again.
	leftPending := client.State == schemas.MCPConnectionStatePendingVerification
	// Record that the client is past its admin step: a verification ends here,
	// and the record of it in the client's row is cleared by the caller, so
	// this process must stop reading the client as unverified too, even before
	// the row is loaded again. The discovery itself is the discovery store's.
	client.pendingVerification = false
	// A per-call client is checked and refreshed with whatever credential was
	// current when that check began. This discovery supersedes any such check
	// still in flight, so the generation moves and the check's tools and state
	// are dropped when it finishes. A sticky client keeps its generation,
	// connected or not: it identifies the connection to the writers bound to
	// it, and only a dial or a teardown moves it.
	if client.Conn == nil && m.credStore.RequiresPerCallConnection(config) {
		client.ConnGeneration++
	}
	markClientHealthy(client)
	m.logger.Debug("%s Set %d tools on client '%s'", MCPLogPrefix, len(tools), client.Name)
	fire := m.discoveryChanged(client, clientID)
	m.mu.Unlock()

	// Fired outside the lock — see discoveryChangeCallback's field doc.
	if fire != nil {
		fire()
	}
	// Started after the lock is released: Start() takes m.mu.RLock itself. The
	// callback above can take a while (it persists), so the client is read again:
	// an edit made meanwhile applies, and a client removed, replaced or disabled
	// meanwhile is left to whatever checker it has now.
	if !leftPending {
		return
	}
	m.mu.RLock()
	var current *schemas.MCPClientConfig
	if entry, ok := m.clientMap[clientID]; ok && entry == client && entry.State != schemas.MCPConnectionStateDisabled {
		current = m.config(clientID)
	}
	m.mu.RUnlock()
	if current != nil {
		m.startPerCallChecker(current)
	}
}

// ReloadClient makes the client with this ID follow the record the Account serves for it, once the
// caller changed that record: a client the manager does not hold yet is added and connected
// (AddClient, which keeps it with a connection checker when its dial fails), a held one is edited (UpdateClient: its connection is kept when nothing it dials with
// changed and redialed when something did), and a held one the Account no longer serves is removed.
// The removal reads the Account again under the manager's lock, so a client that another reload
// added for a record created meanwhile is kept. Adding and editing both run ValidateClientConfig on
// the record first, so a record it refuses leaves a held client as it was and its error is
// returned. A client neither held nor served is left alone.
func (m *MCPManager) ReloadClient(ctx context.Context, id string) error {
	if m.config(id) == nil {
		m.mu.Lock()
		defer m.mu.Unlock()
		if _, held := m.clientMap[id]; !held || m.config(id) != nil {
			return nil
		}
		m.pendingRenegotiation.Delete(id)
		return m.removeClientUnsafe(id)
	}
	m.mu.RLock()
	_, held := m.clientMap[id]
	m.mu.RUnlock()
	if held {
		return m.UpdateClient(id)
	}
	return m.AddClient(ctx, id)
}

// RemoveClient removes an MCP client from the manager.
// It handles cleanup for all transport types (HTTP, STDIO, SSE).
//
// Parameters:
//   - id: ID of the client to remove
func (m *MCPManager) RemoveClient(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pendingRenegotiation.Delete(id)

	return m.removeClientUnsafe(id)
}

// removeClientUnsafe removes an MCP client from the manager without acquiring locks.
// This is an internal method that should only be called when the caller already holds
// the appropriate lock. It handles cleanup for all transport types including cancellation
// of SSE contexts and closing of transport connections.
//
// Parameters:
//   - id: ID of the client to remove
//
// Returns:
//   - error: Any error that occurred during client removal
func (m *MCPManager) removeClientUnsafe(id string) error {
	client, ok := m.clientMap[id]
	if !ok {
		return fmt.Errorf("client %s not found", id)
	}
	m.logger.Info("%s Disconnecting MCP server '%s'", MCPLogPrefix, client.Name)
	// Stop the connection checker for this client
	m.checkerManager.StopChecking(id)
	m.logger.Debug("%s Stopped connection checker for MCP server '%s'", MCPLogPrefix, client.Name)
	// Cancel SSE context if present (required for proper SSE cleanup)
	if client.CancelFunc != nil {
		client.CancelFunc()
		client.CancelFunc = nil
	}
	m.logger.Debug("%s Cancelled SSE context for MCP server '%s'", MCPLogPrefix, client.Name)
	// Close the client transport connection
	// This handles cleanup for all transport types (HTTP, STDIO, SSE)
	if client.Conn != nil {
		if err := client.Conn.Close(); err != nil {
			m.logger.Error("%s Failed to close MCP server '%s': %v", MCPLogPrefix, client.Name, err)
		}
		client.Conn = nil
	}
	m.logger.Debug("%s Closed client transport connection for MCP server '%s'", MCPLogPrefix, client.Name)
	// Drop the client's discovery from the store
	m.discoveryStore.DeleteDiscovery(m.ctx, m.configOrDialed(id, client))

	delete(m.clientMap, id)
	m.dropPerCallConn(id)
	return nil
}

// disableClient shuts down a client's connection, health monitor, and tool syncer
// without removing it from the manager: the entry stays, Disabled, so a later
// update that enables the client again can dial it. The caller holds the
// client's exclusive operation.
func (m *MCPManager) disableClient(id string) error {
	// The internal in-process client must never be disabled:
	if id == BifrostMCPClientKey {
		return fmt.Errorf("cannot disable internal bifrost client")
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	clientState, ok := m.clientMap[id]
	if !ok {
		return fmt.Errorf("client %s not found", id)
	}
	if clientState.State == schemas.MCPConnectionStateDisabled {
		return fmt.Errorf("client %s is already disabled", clientState.Name)
	}

	m.logger.Debug("%s Disabling MCP client '%s'", MCPLogPrefix, clientState.Name)

	m.checkerManager.StopChecking(id)

	if clientState.CancelFunc != nil {
		clientState.CancelFunc()
		clientState.CancelFunc = nil
	}
	if clientState.Conn != nil {
		if err := clientState.Conn.Close(); err != nil {
			m.logger.Error("%s Failed to close connection for MCP client '%s': %v", MCPLogPrefix, clientState.Name, err)
		}
		clientState.Conn = nil
	}

	// Per-user auth clients have no persistent connection — their discovery
	// holds tools and instructions found by the admin verification step that
	// can only be recovered by re-running it. Preserve it so re-enabling
	// restores them immediately.
	if config := m.configOrDialed(id, clientState); !m.credStore.RequiresPerCallConnection(config) {
		m.discoveryStore.DeleteDiscovery(m.ctx, config)
	}
	clientState.State = schemas.MCPConnectionStateDisabled
	m.logger.Debug("%s MCP client '%s' disabled successfully", MCPLogPrefix, clientState.Name)
	return nil
}

// isEnableable reports whether EnableClient has work to do for this entry: the
// entry is disabled. The entry's state is the only record of that in core; the
// client's record says whether it should be, and the caller writes and loads it
// before asking.
//
// A dial failure during enable leaves the entry Unstable. It is enabled and its
// checker redials it, so this guard does not match it: there is nothing left to
// enable.
func isEnableable(clientState *clientConn) bool {
	return clientState.State == schemas.MCPConnectionStateDisabled
}

// configOrDialed is the client's configuration as the Account serves it, or, when the Account no
// longer has it, the record its entry was built from. Cleanup that only needs the client's ID and
// settings uses it, so a client the Account dropped first is still cleaned up.
func (m *MCPManager) configOrDialed(id string, entry *clientConn) *schemas.MCPClientConfig {
	if config := m.config(id); config != nil {
		return config
	}
	return entry.dialed
}

// awaitsAdminVerification reports whether config still needs the one-time admin
// step AddClient parks clients in pending_verification for, as recorded on the
// client when it was created before the step and cleared once the step passed.
func awaitsAdminVerification(config *schemas.MCPClientConfig) bool {
	return config != nil && config.PendingVerification
}

// awaitingVerification reports whether the client still awaits its one-time admin step: its
// record says so, and no discovery has landed in this process since the record last required it.
// The record is cleared once the step passes and the row is written; a discovery landing here
// (see SetClientDiscovery) counts at once, before the row is written or loaded again. Call with
// m.mu held.
func (m *MCPManager) awaitingVerification(id string, entry *clientConn) bool {
	if !entry.pendingVerification {
		return false
	}
	config := m.config(id)
	return config == nil || config.PendingVerification
}

// withheldFromCallers reports whether no caller may see or call a client's
// tools or its connect tool: the client is disabled, or it keeps discoveries
// per caller and awaits its admin verification (awaiting, see
// awaitingVerification). A caller's own credential and discovery do not stand
// in for that verification, so they wait for it too.
func withheldFromCallers(state schemas.MCPConnectionState, awaiting bool, config *schemas.MCPClientConfig) bool {
	return state == schemas.MCPConnectionStateDisabled || (perUserDiscoveryOn(config) && awaiting)
}

// withheld is withheldFromCallers for the client with this ID, read under m.mu, so the caller must
// not hold it. A client the manager does not hold is withheld.
func (m *MCPManager) withheld(id string) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	entry, ok := m.clientMap[id]
	if !ok {
		return true
	}
	return withheldFromCallers(entry.State, m.awaitingVerification(id, entry), m.config(id))
}

// startPerCallChecker starts the periodic checker that keeps a per-call
// client's tools current by discovering with its admin credential. A client
// with per_user_discovery on keeps no admin credential and gets none: each
// caller discovers with their own. Must be called without m.mu held, since the
// checker's Start takes it.
func (m *MCPManager) startPerCallChecker(config *schemas.MCPClientConfig) {
	if config.ID == BifrostMCPClientKey || perUserDiscoveryOn(config) {
		return
	}
	isPingAvailable := true
	if config.IsPingAvailable != nil {
		isPingAvailable = *config.IsPingAvailable
	}
	syncInterval := ResolveToolSyncInterval(config, m.checkerManager.GetGlobalInterval())
	m.checkerManager.StartChecking(NewClientConnectionChecker(m, config.ID, syncInterval, isPingAvailable, m.logger))
}

// enableClient brings a disabled client back: it dials it from its record, or parks it in
// pending_verification when it still awaits its admin step, and restarts its health monitor and
// tool syncer. The caller holds the client's exclusive operation and has loaded a record that
// says enabled.
func (m *MCPManager) enableClient(id string) (retErr error) {
	m.mu.Lock()
	clientState, ok := m.clientMap[id]
	if !ok {
		m.mu.Unlock()
		return fmt.Errorf("client %s not found", id)
	}
	// The dial reads the record the caller loaded; a client whose record is
	// gone has nothing to dial.
	configCopy := m.config(id)
	if configCopy == nil {
		m.mu.Unlock()
		return fmt.Errorf("client %s has no configuration in the account", id)
	}
	if !isEnableable(clientState) {
		m.mu.Unlock()
		return fmt.Errorf("client %s is not disabled (current state: %s)", clientState.Name, clientState.State)
	}
	pendingVerification := m.awaitingVerification(id, clientState)
	m.mu.Unlock()

	m.logger.Debug("%s Enabling MCP client '%s'", MCPLogPrefix, configCopy.Name)

	// A client that was disabled before its one-time admin flow ever ran is
	// enabled but not yet usable. AddClient's disabled branch runs ahead of
	// its pending_verification branch, so such a client is registered as
	// Disabled with its PendingVerification intact,
	// and enabling it took the ordinary route from here: the per-call branch
	// below marked it Healthy outright, and the sticky one dialled with a
	// credential that does not exist yet and parked it back at Disabled.
	// Either way the "an admin must authorize this" state was lost, and with
	// it the Verify CTA that is the only way to resolve it. Park it where
	// AddClient would have, and start no checker: there is nothing to check
	// until the admin flow completes, exactly as on the AddClient path.
	if pendingVerification {
		m.mu.Lock()
		if cs, exists := m.clientMap[id]; exists {
			// Nil-checked for the same reason connectToMCPClient nil-checks it:
			// nothing guarantees an entry reaching here was built by AddClient.
			if cs.ConnectionInfo == nil {
				cs.ConnectionInfo = &schemas.MCPClientConnectionInfo{Type: configCopy.ConnectionType}
			}
			if configCopy.ConnectionString != nil {
				url := configCopy.ConnectionString.GetValue()
				cs.ConnectionInfo.ConnectionURL = &url
			}
			cs.State = schemas.MCPConnectionStatePendingVerification
		}
		m.mu.Unlock()
		m.logger.Debug("%s MCP client '%s' enabled into pending_verification (awaiting admin authorization)", MCPLogPrefix, configCopy.Name)
		return nil
	}

	// Per-call clients have no persistent connection to dial. Mirror
	// AddClient's per-call branch: restore the runtime state (tools, if any,
	// were preserved by DisableClient) and start the periodic checker that
	// DisableClient stopped, or the client would never refresh its tools
	// again until a restart.
	if m.credStore.RequiresPerCallConnection(configCopy) {
		m.mu.Lock()
		// Healthy either way — an empty ToolMap already says "no tools
		// discovered yet" on its own, no dedicated state needed.
		if cs, exists := m.clientMap[id]; exists {
			markClientHealthy(cs)
		}
		m.mu.Unlock()
		m.startPerCallChecker(configCopy)
		m.logger.Debug("%s Per-call MCP client '%s' enabled (no persistent connection)", MCPLogPrefix, configCopy.Name)
		return nil
	}

	// Moved off Disabled before the dial, as the dial's own first step would: the
	// dial refuses a Disabled entry (see connectToMCPClientWithin), which is what
	// keeps any other dial from enabling the client.
	m.mu.Lock()
	var failureBefore *schemas.MCPConnectionFailure
	if cs, exists := m.clientMap[id]; exists && cs.State == schemas.MCPConnectionStateDisabled {
		cs.State = schemas.MCPConnectionStateUnstable
		failureBefore = cs.LastFailure
	}
	m.mu.Unlock()
	if err := m.connectToMCPClient(m.ctx, configCopy); err != nil {
		// The connection failed, but the enable itself stands (see
		// errMCPEnableConnectFailed).
		//
		// The client stays Unstable, as the failed dial left it, and the
		// checker started below redials it on the unstable interval, so it
		// comes up on its own once the upstream does. It is not parked back
		// at Disabled: the HTTP API calls EnableClient only when the stored
		// disabled flag flips, and that has already happened, so nothing would
		// enable it again, its checker would stop instead of dialling, and a
		// later disable would be refused as already disabled.
		//
		// The dial records its failure on the entry once it has begun. One that
		// failed before it began recorded nothing, so the failure is recorded
		// here. This call holds the client's exclusive operation, so no disable
		// can run meanwhile.
		//
		// NeedsReauth is preserved: connectToMCPClient already classified
		// this failure as a dead OAuth2 credential, a more specific and more
		// actionable signal, and performCheck keeps that client's checker at
		// the relaxed interval until it is reauthorized.
		m.mu.Lock()
		cs, exists := m.clientMap[id]
		if exists && cs.State == schemas.MCPConnectionStateUnstable && cs.LastFailure == failureBefore {
			recordClientFailure(cs, schemas.MCPConnectionFailureStageConnect, err)
		}
		m.mu.Unlock()

		if exists {
			isPingAvailable := true
			if configCopy.IsPingAvailable != nil {
				isPingAvailable = *configCopy.IsPingAvailable
			}
			syncInterval := ResolveToolSyncInterval(configCopy, m.checkerManager.GetGlobalInterval())
			checker := NewClientConnectionChecker(m, id, syncInterval, isPingAvailable, m.logger)
			m.checkerManager.StartChecking(checker)
		}

		// %w twice: the enable is marked as one that stands, while the
		// underlying dial error stays readable so the admin sees why it
		// failed rather than a bare "enable failed".
		return fmt.Errorf("%w for '%s': %w", errMCPEnableConnectFailed, configCopy.Name, err)
	}

	m.logger.Debug("%s MCP client '%s' enabled successfully", MCPLogPrefix, configCopy.Name)
	return nil
}

// RequiresPerCallConnection reports whether config resolves to a per-call
// connection (true) or a persistent shared one (false), taking auth type,
// connection type, and needs_session_stickiness into account together — the
// same decision AcquireClientConn and UpdateClient act on. Read-only
// passthrough to the credential store's resolver dispatch, exposed so
// callers (e.g. the HTTP handler, to describe what an update just changed)
// don't have to duplicate that dispatch themselves.
func (m *MCPManager) RequiresPerCallConnection(config *schemas.MCPClientConfig) bool {
	return m.credStore.RequiresPerCallConnection(config)
}

// errMCPSharedConnectFailedAfterUpdate marks an UpdateClient whose field update
// already took effect (the client's entry holds the new record) before the
// connection the new record needs failed: the client is parked Unstable with a
// checker retrying it, so the update stands and only the connection is late.
// Wrapped via %w so errors.Is still finds it under the caller-facing message.
var errMCPSharedConnectFailedAfterUpdate = errors.New("mcp client fields updated, but establishing the shared connection failed")

// errMCPEnableConnectFailed marks an EnableClient that already un-disabled the
// client (its entry is no longer Disabled and a connection checker is retrying)
// before its first dial failed. The client is left Unstable, its checker
// redialling it, except for a dead OAuth2 credential, which keeps the more
// specific NeedsReauth: the enable stands and only the connection is late.
// Wrapped via %w so errors.Is finds it under the caller-facing message.
var errMCPEnableConnectFailed = errors.New("mcp client enabled, but establishing its connection failed")

// rebindToolsToClientName returns a copy of tools keyed, and named, under
// clientName: a tool is addressed as "<client>-<tool>" in both its map key and
// its Function.Name, so a client rename has to rewrite both. Tools are copied,
// never edited in place, because snapshots of the old map may still be read.
//
// Nil in, nil out: a client that never discovered stays without tools rather
// than gaining an empty set.
func rebindToolsToClientName(tools map[string]schemas.ChatTool, clientName string) map[string]schemas.ChatTool {
	if tools == nil {
		return nil
	}
	rebound := make(map[string]schemas.ChatTool, len(tools))
	for oldToolName, tool := range tools {
		newToolName := rebindName(oldToolName, clientName)
		if tool.Function != nil {
			fn := *tool.Function
			fn.Name = newToolName
			tool.Function = &fn
			// The copied cache still holds the old-name bytes; drop it so the
			// next serialization uses newToolName.
			tool.InvalidateSerialized()
		}
		rebound[newToolName] = tool
	}
	return rebound
}

// rebindName swaps the <client>- prefix of a tool or prompt name for clientName.
func rebindName(name, clientName string) string {
	if _, suffix, ok := strings.Cut(name, "-"); ok {
		return clientName + "-" + suffix
	}
	return name
}

// UpdateClient applies an edit to an existing MCP client. The edited configuration
// is the client's record as the Account serves it, which the caller writes and
// loads first; the manager compares it with the record the client's entry was
// built from. It disables or enables the client when the record's disabled flag
// changed, keeps the live connection when nothing it was dialed with changed, and
// redials when something did (an OpenAPI server's inputs, the max protocol
// version, or needs_session_stickiness). Credentials kept outside the record, such
// as an OAuth token, are applied with UpdateClientCredentials instead. This method
// does not refresh the client's tool list; to refresh it, use the ReconnectClient
// method.
//
// A client being enabled whose dial fails stays enabled, with a checker retrying,
// and an error saying so is returned.
//
// Parameters:
//   - id: ID of the client to edit
//
// Returns:
//   - error: Any error that occurred during client update or tool retrieval
func (m *MCPManager) UpdateClient(id string) (retErr error) {
	finish, ok := m.beginExclusiveClientOp(id)
	if !ok {
		return fmt.Errorf("mcp client %s: %w", id, ErrMCPClientBusy)
	}
	defer func() { finish(retErr) }()

	// The entry update runs under its own scoped lock so the two possible
	// stickiness-transition follow-ups below — closing a connection versus
	// dialing a new one via connectToMCPClient — can run after it's
	// released; connectToMCPClient acquires m.mu itself, so calling it while
	// still holding the lock here would deadlock.
	var newConfig *schemas.MCPClientConfig
	var becamePerCall, becameSticky, rebuildOpenAPI, wasDisabled, renegotiate, perUserDiscoveryChanged bool
	var fireDiscovery func()
	var clientName string
	startPerCallChecker := false

	err := func() error {
		m.mu.Lock()
		defer m.mu.Unlock()

		client, ok := m.clientMap[id]
		if !ok {
			return fmt.Errorf("client %s not found", id)
		}
		newConfig = m.config(id)
		if newConfig == nil {
			return fmt.Errorf("client %s has no configuration in the account", id)
		}
		oldConfig := client.dialed

		// The record is held to the check AddClient runs, before anything changes.
		if err := ValidateClientConfig(newConfig); err != nil {
			return fmt.Errorf("invalid MCP client configuration: %w", err)
		}
		// The signing block and headers are checked as at create, so an update cannot
		// sign for a service outside the allowlist.
		if err := validateAWSSigV4Update(newConfig); err != nil {
			return err
		}

		// A client is created with these and keeps them: a record that changed one is refused.
		if newConfig.ConnectionType != "" && newConfig.ConnectionType != oldConfig.ConnectionType {
			return fmt.Errorf("connection type cannot be updated for client %s", id)
		}
		if newConfig.ConnectionString != nil && !newConfig.ConnectionString.Equals(oldConfig.ConnectionString) {
			return fmt.Errorf("connection string cannot be updated for client %s", id)
		}
		if newConfig.StdioConfig != nil && !stdioConfigEqual(newConfig.StdioConfig, oldConfig.StdioConfig) {
			return fmt.Errorf("stdio config cannot be updated for client %s", id)
		}
		if newConfig.InProcessServer != nil && newConfig.InProcessServer != oldConfig.InProcessServer {
			return fmt.Errorf("in-process server cannot be updated for client %s", id)
		}
		// Normalize empty AuthType to "headers" — both are semantically identical
		oldAuthType := oldConfig.AuthType
		if oldAuthType == "" {
			oldAuthType = schemas.MCPAuthTypeHeaders
		}
		newAuthType := newConfig.AuthType
		if newAuthType == "" {
			newAuthType = schemas.MCPAuthTypeHeaders
		}
		if newAuthType != oldAuthType {
			return fmt.Errorf("auth_type cannot be updated for client %s", id)
		}

		// Snapshot the pre-update per-call-ness so it can be compared against
		// the post-update value below — this is what actually detects a
		// needs_session_stickiness flip (auth types that are always per-call
		// regardless of the field, e.g. per-user, never show a transition here).
		wasPerCall := m.credStore.RequiresPerCallConnection(oldConfig)

		// Turning per_user_discovery on or off clears the stored tools and resets the record of
		// the admin step along with it.
		wasPerUserDiscovery := perUserDiscoveryOn(oldConfig)
		perUserDiscoveryChanged = wasPerUserDiscovery != perUserDiscoveryOn(newConfig)

		// A changed spec, base URL or credential set means the synthesized server
		// is stale, so it is rebuilt by a redial after the lock is released (same
		// shape as the per-call -> sticky transition below). Synthesized tool
		// names are shortened to fit beside the client name, so a rename rebuilds
		// too. The resolver and guarded HTTP client handed to the factory are
		// built from the headers, extras allow-list, per-user keys, TLS settings
		// and aws_sigv4 block at connect time, so an edit to any of them is also a rebuild.
		if oldConfig.ConnectionType == schemas.MCPConnectionTypeOpenAPI {
			if openAPIConfigChanged(oldConfig.OpenAPIConfig, newConfig.OpenAPIConfig) || newConfig.Name != oldConfig.Name ||
				openAPIConnectionInputsChanged(oldConfig, newConfig) {
				rebuildOpenAPI = true
			}
		}
		wasDisabled = client.State == schemas.MCPConnectionStateDisabled

		// A changed protocol cap renegotiates: per-call clients forget their cached version, a
		// shared connection the change affects is redialed below.
		if oldMax, newMax := m.maxProtocolVersionFor(oldConfig), m.maxProtocolVersionFor(newConfig); oldMax != newMax {
			m.dropPerCallConn(id)
			renegotiate = client.Conn != nil && !wasDisabled && needsRenegotiation(client.Conn.ProtocolVersion(), oldMax, newMax)
		}

		// The entry now reflects the new record.
		client.dialed = newConfig
		clientName = newConfig.Name
		client.Name = newConfig.Name

		if perUserDiscoveryChanged {
			// The admin step's record is taken from the client's record only here and
			// by the admin step itself, never by an ordinary edit.
			client.pendingVerification = newConfig.PendingVerification
			// The shared tools were discovered with the admin credential, which a
			// client with the flag on does not keep, and a client turning it off
			// has none yet. A check already in flight belongs to the old setting:
			// bumping ConnGeneration drops its result.
			if !wasPerUserDiscovery {
				m.discoveryStore.DeleteDiscovery(m.ctx, oldConfig)
			}
			client.ConnGeneration++
			if client.State != schemas.MCPConnectionStateDisabled {
				if newConfig.PendingVerification {
					client.State = schemas.MCPConnectionStatePendingVerification
				} else {
					markClientHealthy(client)
				}
			}
			// Turning the flag on withdraws the shared tools the client had published.
			fireDiscovery = m.discoveryChanged(client, id)
			return nil
		}

		// Rebind ToolMap keys (and inner Function.Name) to the current client name.
		oldDiscovery := m.discoveryStore.GetDiscovery(m.ctx, newConfig)
		newToolMap := rebindToolsToClientName(oldDiscovery.GetTools(), newConfig.Name)
		if newToolMap == nil {
			newToolMap = make(map[string]schemas.ChatTool)
		}

		// Replace the old discovery with the rebound one (prompts are prefixed
		// like tools); the instructions, resources and discovery time carry over
		// unchanged.
		precomputeToolSerialization(newToolMap)
		newDiscovery := &schemas.MCPDiscovery{}
		if oldDiscovery != nil {
			*newDiscovery = *oldDiscovery
		}
		newDiscovery.Tools = newToolMap
		newDiscovery.Prompts = rebindPromptsToClientName(newDiscovery.Prompts, newConfig.Name)
		m.discoveryStore.SetDiscovery(m.ctx, newConfig, newDiscovery)

		// Re-sync only a discovery that exists: a per_user_headers or token_exchange client never
		// verified has none to publish.
		if client.LastDiscoveryHash != "" {
			fireDiscovery = m.discoveryChanged(client, id)
		}

		// needs_session_stickiness just flipped: apply it now instead of
		// leaving the live connection state stale until some unrelated event
		// (a restart, a manual reconnect) happens to re-evaluate it.
		isPerCall := m.credStore.RequiresPerCallConnection(newConfig)
		switch {
		case !wasPerCall && isPerCall:
			// Sticky -> per-call: release the persistent connection right
			// here, under the same lock CloseAndMarkNeedsReauth uses for the
			// equivalent close (cheap, no network I/O). The checker is
			// stopped just below, once the lock is released.
			//
			// Bump ConnGeneration before closing: StopChecking (below, after
			// the lock releases) does not cancel a check already in flight,
			// so one that started just before this transition can still
			// complete afterward. Its result — a tool-map write-back or a
			// state write (Unstable/Healthy) — must be recognized as stale
			// and dropped, the same guard writeBackTools already applies to
			// tool maps and setState now applies to state writes too.
			client.ConnGeneration++
			if client.CancelFunc != nil {
				client.CancelFunc()
				client.CancelFunc = nil
			}
			if client.Conn != nil {
				if closeErr := client.Conn.Close(); closeErr != nil {
					m.logger.Error("%s Failed to close connection for MCP client '%s': %v", MCPLogPrefix, clientName, closeErr)
				}
				client.Conn = nil
			}
			// Disabled/NeedsReauth are authoritative states set by other
			// flows (DisableClient, credential rotation) — this transition
			// never overrides them. Otherwise a per-call client with no
			// persistent connection to monitor is simply Healthy, the same
			// state per-user auth types are given at connect time.
			if client.State != schemas.MCPConnectionStateDisabled && client.State != schemas.MCPConnectionStateNeedsReauth {
				markClientHealthy(client)
			}
			// A disabled client keeps no checker (DisableClient stopped it,
			// EnableClient starts a fresh one), so only a live client gets
			// the per-call replacement started below.
			startPerCallChecker = client.State != schemas.MCPConnectionStateDisabled
			becamePerCall = true
		case wasPerCall && !isPerCall:
			// Per-call -> sticky: there is nothing to release, but a
			// persistent connection needs to be dialed for the first time —
			// handled after the lock is released, below.
			becameSticky = true
		}

		return nil
	}()
	if err != nil {
		return err
	}
	if fireDiscovery != nil {
		fireDiscovery()
	}

	// Disabled is part of the record: a record that turns it on or off disables or
	// enables the client here, once the entry has taken the rest of the edit. A
	// client being disabled is not redialed first, and one being enabled is dialed
	// from the new record by the enable itself.
	switch {
	case !wasDisabled && newConfig.Disabled:
		return m.disableClient(id)
	case wasDisabled && !newConfig.Disabled:
		return m.enableClient(id)
	}

	if perUserDiscoveryChanged {
		// A client with the flag on keeps no admin credential to check with, and
		// one parked for its admin step has nothing to check until it passes.
		m.checkerManager.StopChecking(id)
		if !wasDisabled && !newConfig.PendingVerification {
			m.startPerCallChecker(newConfig)
		}
	} else if becamePerCall {
		if startPerCallChecker {
			// The persistent connection is gone, but discovery must keep
			// running: a per-call client relies on the checker's ephemeral
			// discovery cycle (checkPerCall) for tool refresh, exactly as
			// AddClient's per-call branch sets it up. Replace the sticky
			// checker with a per-call one rather than just stopping it;
			// otherwise this client would never refresh its tools again
			// until a restart.
			isPingAvailable := true
			if newConfig.IsPingAvailable != nil {
				isPingAvailable = *newConfig.IsPingAvailable
			}
			syncInterval := ResolveToolSyncInterval(newConfig, m.checkerManager.GetGlobalInterval())
			m.checkerManager.StartChecking(NewClientConnectionChecker(m, id, syncInterval, isPingAvailable, m.logger))
		} else {
			m.checkerManager.StopChecking(id)
		}
		m.logger.Info("%s MCP client '%s' switched to per-call connections (needs_session_stickiness=false): released its persistent connection", MCPLogPrefix, clientName)
	} else if !becameSticky {
		// Re-apply the updated config to the running checker: its cadence,
		// against the current global, and is_ping_available. Both stickiness
		// transitions start a fresh checker with the new config themselves
		// (above, and via connectToMCPClient below).
		m.checkerManager.ApplyClientConfig(id, newConfig)
	}
	if rebuildOpenAPI && !becameSticky && !becamePerCall && !wasDisabled {
		// The spec, base URL, credentials or header inputs changed: dial again
		// so the synthesized server is rebuilt from the new config and its
		// tools are re-listed (connectToMCPClient closes the previous
		// in-process connection, re-discovers, and fires the tools-change
		// callback). A disabled client is not dialed (connectToMCPClient
		// refuses it); EnableClient builds from the stored config instead.
		if connErr := m.connectToMCPClient(m.ctx, newConfig); connErr != nil {
			m.markUnstableAfterFailedUpdateDial(id, newConfig, connErr)
			return fmt.Errorf("client updated, but rebuilding the OpenAPI server from the new configuration failed: %w: %w", errMCPSharedConnectFailedAfterUpdate, connErr)
		}
		m.logger.Info("%s MCP client '%s' rebuilt its OpenAPI-synthesized server after a configuration change", MCPLogPrefix, clientName)
		m.mu.RLock()
		var unmatched []string
		if _, ok := m.clientMap[id]; ok {
			// The store directly: m.mu is held, and GetToolsForClient takes it.
			unmatched = unmatchedToolSelections(newConfig.ToolsToExecute, m.discoveryStore.GetDiscovery(m.ctx, newConfig).GetTools(), clientName)
		}
		m.mu.RUnlock()
		if len(unmatched) > 0 {
			m.logger.Warn("%s MCP client '%s': tools_to_execute names tools the rebuilt OpenAPI server no longer exposes (%s); update the selection to the current tool names", MCPLogPrefix, clientName, strings.Join(unmatched, ", "))
		}
	}
	if renegotiate && !rebuildOpenAPI && !becameSticky && !becamePerCall {
		m.pendingRenegotiation.Store(id, struct{}{})
		if connErr := m.connectToMCPClient(m.ctx, newConfig); connErr != nil {
			m.markUnstableAfterFailedUpdateDial(id, newConfig, connErr)
			return fmt.Errorf("client updated, but reconnecting at the new max protocol version failed: %w: %w", errMCPSharedConnectFailedAfterUpdate, connErr)
		}
		m.logger.Info("%s MCP client '%s' reconnected after its max protocol version changed", MCPLogPrefix, clientName)
	}
	if becameSticky {
		// connectToMCPClient starts the connection checker itself on
		// success, mirroring every other successful-connect path. On
		// failure it does NOT start one (mirroring EnableClient's own
		// failure handling below): the per-call checker registered before
		// the flip would keep retrying through its no-connection branch,
		// but its cadence was resolved for the old config, so start a fresh
		// one explicitly, same as EnableClient does.
		if connErr := m.connectToMCPClient(m.ctx, newConfig); connErr != nil {
			m.markUnstableAfterFailedUpdateDial(id, newConfig, connErr)
			return fmt.Errorf("client updated, but establishing the shared connection for needs_session_stickiness=true failed: %w: %w", errMCPSharedConnectFailedAfterUpdate, connErr)
		}
		m.logger.Info("%s MCP client '%s' switched to a shared connection (needs_session_stickiness=true): established it now", MCPLogPrefix, clientName)
	}

	return nil
}

// rebuildOpenAPIClient is RefreshClientTools for an openapi client. Its tools
// come from a server synthesized at connect time, so listing them again only
// echoes the old document; instead the spec is re-resolved (a spec_url is
// fetched again), re-synthesized and re-discovered, and the discovery store
// persists the result. That is a reconnect, so it holds the same
// per-client guard as UpdateClient and ReconnectClient and reads the config
// only once the guard is held: a refresh racing an update can neither dial
// with the config the update replaces nor write it back over the saved one.
func (m *MCPManager) rebuildOpenAPIClient(ctx context.Context, clientID string) (n int, retErr error) {
	finish, ok := m.beginExclusiveClientOp(clientID)
	if !ok {
		return 0, fmt.Errorf("mcp client %s: %w", clientID, ErrMCPClientBusy)
	}
	defer func() { finish(retErr) }()
	m.mu.RLock()
	var config *schemas.MCPClientConfig
	if _, exists := m.clientMap[clientID]; exists {
		config = m.config(clientID)
	}
	m.mu.RUnlock()
	if config == nil {
		return 0, fmt.Errorf("mcp client %s: %w", clientID, schemas.ErrMCPClientNotFound)
	}
	if err := m.connectToMCPClient(ctx, config); err != nil {
		return 0, fmt.Errorf("failed to rebuild OpenAPI server for MCP client %s: %w", config.Name, err)
	}
	return m.installedToolCount(clientID), nil
}

// markUnstableAfterFailedUpdateDial is UpdateClient's shared failure exit for a
// dial it issued after the metadata swap (stickiness flip, OpenAPI rebuild):
// the client is marked Unstable with the failure recorded, unless it is
// already in a terminal state, and a checker is started so the periodic
// recovery path keeps retrying with the new config. connectToMCPClient's own
// failure exit already recorded this against the entry it dialed with;
// re-recording here keeps the record right if that entry was swapped out
// under the attempt (Since is preserved either way).
func (m *MCPManager) markUnstableAfterFailedUpdateDial(id string, newConfig *schemas.MCPClientConfig, connErr error) {
	m.mu.Lock()
	alreadyTerminal := false
	if cs, exists := m.clientMap[id]; exists {
		switch cs.State {
		case schemas.MCPConnectionStateDisabled, schemas.MCPConnectionStateNeedsReauth:
			alreadyTerminal = true
		default:
			cs.State = schemas.MCPConnectionStateUnstable
			recordClientFailure(cs, schemas.MCPConnectionFailureStageConnect, connErr)
		}
	}
	m.mu.Unlock()

	if alreadyTerminal {
		return
	}
	isPingAvailable := true
	if newConfig.IsPingAvailable != nil {
		isPingAvailable = *newConfig.IsPingAvailable
	}
	syncInterval := ResolveToolSyncInterval(newConfig, m.checkerManager.GetGlobalInterval())
	m.checkerManager.StartChecking(NewClientConnectionChecker(m, id, syncInterval, isPingAvailable, m.logger))
}

// recordFailedFirstDiscovery records a per-call client's failed first tool
// discovery the way its connection checker records a failed check: Unstable,
// with the failure at the tool_discovery stage. Left Healthy, the client listed
// no tools as if discovery had succeeded, and its checker started on the slow
// healthy interval instead of retrying soon. A state another flow owns
// (Disabled, NeedsReauth, PendingVerification) is kept.
func (m *MCPManager) recordFailedFirstDiscovery(id, name string, err error) {
	m.logger.Debug("%s Initial per-call tool discovery failed for MCP client '%s': %v", MCPLogPrefix, name, err)
	m.mu.Lock()
	defer m.mu.Unlock()
	cs, exists := m.clientMap[id]
	if !exists {
		return
	}
	switch cs.State {
	case schemas.MCPConnectionStateDisabled, schemas.MCPConnectionStateNeedsReauth, schemas.MCPConnectionStatePendingVerification:
		return
	}
	cs.State = schemas.MCPConnectionStateUnstable
	recordClientFailure(cs, schemas.MCPConnectionFailureStageToolDiscovery, err)
}

// openAPIConfigChanged reports whether two openapi_config values differ in any
// field the synthesized server is built from: spec source, base URL,
// credentials, deprecated inclusion or the response cap. Server-computed
// metadata (sizes, hashes, counts) is derived from those and ignored.
func openAPIConfigChanged(oldCfg, newCfg *schemas.MCPOpenAPIConfig) bool {
	if oldCfg == nil || newCfg == nil {
		return oldCfg != newCfg
	}
	if oldCfg.Spec != newCfg.Spec || oldCfg.IncludeDeprecated != newCfg.IncludeDeprecated || oldCfg.MaxResponseBytes != newCfg.MaxResponseBytes {
		return true
	}
	if derefString(oldCfg.SpecURL) != derefString(newCfg.SpecURL) || derefString(oldCfg.SpecFile) != derefString(newCfg.SpecFile) || derefString(oldCfg.BaseURL) != derefString(newCfg.BaseURL) {
		return true
	}
	if len(oldCfg.SecurityCredentials) != len(newCfg.SecurityCredentials) {
		return true
	}
	for name, oldCred := range oldCfg.SecurityCredentials {
		newCred, ok := newCfg.SecurityCredentials[name]
		if !ok {
			return true
		}
		if !oldCred.Value.Equals(newCred.Value) || !oldCred.Username.Equals(newCred.Username) || !oldCred.Password.Equals(newCred.Password) {
			return true
		}
	}
	return false
}

// openAPIConnectionInputsChanged reports whether an edit touched a client field
// that createOpenAPIConnection bakes into the synthesized server outside
// openapi_config: static headers, the extras allow-list, per-user header keys,
// TLS settings, the public-target restriction and the aws_sigv4 block on its HTTP client.
func openAPIConnectionInputsChanged(oldCfg, newCfg *schemas.MCPClientConfig) bool {
	if oldCfg.RequirePublicTarget != newCfg.RequirePublicTarget {
		return true
	}
	if len(oldCfg.Headers) != len(newCfg.Headers) {
		return true
	}
	for k, oldVal := range oldCfg.Headers {
		newVal, ok := newCfg.Headers[k]
		if !ok || !oldVal.Equals(&newVal) {
			return true
		}
	}
	if !slices.Equal(oldCfg.AllowedExtraHeaders, newCfg.AllowedExtraHeaders) || !slices.Equal(oldCfg.PerUserHeaderKeys, newCfg.PerUserHeaderKeys) {
		return true
	}
	if (oldCfg.TLSConfig == nil) != (newCfg.TLSConfig == nil) {
		return true
	}
	if oldCfg.TLSConfig != nil && (oldCfg.TLSConfig.InsecureSkipVerify != newCfg.TLSConfig.InsecureSkipVerify || !oldCfg.TLSConfig.CACertPEM.Equals(newCfg.TLSConfig.CACertPEM)) {
		return true
	}
	// The guarded HTTP client signs with the block it was built from.
	return !oldCfg.AWSSigV4.Equal(newCfg.AWSSigV4)
}

// validateAWSSigV4Update checks the signing block and headers of an aws_sigv4 client's
// updated record as AddClient does, so an update cannot drop the block, sign for a
// service outside the allowlist, or configure a header the signer sets. Other auth
// types pass.
func validateAWSSigV4Update(config *schemas.MCPClientConfig) error {
	if config.AuthType != schemas.MCPAuthTypeAWSSigV4 {
		return nil
	}
	if err := config.AWSSigV4.Validate(); err != nil {
		return fmt.Errorf("invalid MCP client configuration: %w", err)
	}
	if err := schemas.CheckAWSSigV4Headers(config.Headers, config.AllowedExtraHeaders); err != nil {
		return fmt.Errorf("invalid MCP client configuration: %w", err)
	}
	return nil
}

func derefString(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// UpdateClientCredentials reconnects an existing MCP client with the credentials in its record as
// the Account serves it, which the caller writes and loads first: it closes the current connection
// and establishes a new one, so the new credentials are verified as the connection is replaced.
//
// A shared-credential client running per-call (no session stickiness) has no connection to
// replace; instead its tool list is refreshed synchronously via a one-shot discovery with the
// now-current credential, so a credential update lands with fresh tools on both connection
// modes alike. Per-user auth type clients return ErrMCPReconnectNotApplicable: their shared
// tool list is driven by the retained admin credential, which is not what changes here.
//
// On failure the entry keeps the record its old connection was built from; the health monitor
// recovers the client from the record the Account serves, which holds the new credentials.
//
// Parameters:
//   - id: ID of the client whose credentials should be updated
//
// Returns:
//   - error: Any connection error; nil on success
func (m *MCPManager) UpdateClientCredentials(id string) (retErr error) {
	// Hold the per-client reconnect guard for the entire read + long reconnect so
	// UpdateClient/DisableClient cannot change the entry while a failed reconnect
	// restores the record it was built from.
	finish, ok := m.beginExclusiveClientOp(id)
	if !ok {
		return ErrMCPClientBusy
	}
	defer func() { finish(retErr) }()

	m.mu.RLock()
	client, ok := m.clientMap[id]
	if !ok {
		m.mu.RUnlock()
		return fmt.Errorf("client %s not found", id)
	}
	newConfig := m.config(id)
	if newConfig == nil {
		m.mu.RUnlock()
		return fmt.Errorf("client %s has no configuration in the account; cannot update connection", id)
	}
	if err := validateAWSSigV4Update(newConfig); err != nil {
		m.mu.RUnlock()
		return err
	}
	// Per-call clients have no persistent connection to update — this covers
	// both genuine per-user auth types (always per-call) and a shared HTTP
	// client (oauth/headers) currently running in per-call mode via
	// needs_session_stickiness nil/false. Either way connectToMCPClient below
	// (a real persistent dial) does not apply.
	if m.credStore.RequiresPerCallConnection(client.dialed) {
		// A client still in PendingVerification is completing its FIRST
		// connection here — e.g. a config.json-bootstrapped OAuth client
		// whose admin just finished the browser consent flow. AddClient's
		// own per-call branch (after its pending_verification early-return) is
		// what would normally perform this exact state transition, but it
		// never gets a second chance to run for an already-registered
		// client: the entry was created once, at boot, and parked here.
		// Mirror that same transition now, or this client is stuck showing
		// pending_verification — with no way to retry (the pending OAuth
		// stash this endpoint requires is already cleared) — until a
		// restart re-runs AddClient from scratch and does it correctly.
		if client.State == schemas.MCPConnectionStatePendingVerification {
			m.mu.RUnlock()
			m.mu.Lock()
			if cs, exists := m.clientMap[id]; exists && cs.State == schemas.MCPConnectionStatePendingVerification {
				cs.dialed = newConfig
				cs.pendingVerification = newConfig.PendingVerification
				markClientHealthy(cs)
			}
			m.mu.Unlock()
			// A client with nothing to restore gets its first discovery pass
			// synchronously here — see AddClient's per-call branch (mirrors
			// its own identical comment). Without this, a shared
			// oauth/headers/none client completing its first connection here
			// would sit at Healthy/0-tools until the periodic checker's
			// first tick, which could be minutes away (Start() uses the slow
			// healthyInterval, not the fast Unstable one, for an
			// already-Healthy client). A failure is recorded as the client's
			// state, and the checker started below retries it.
			if len(m.installedDiscovery(newConfig).GetTools()) == 0 && !perUserDiscoveryOn(newConfig) {
				if discovery, discErr := m.performAdminToolDiscovery(m.ctx, newConfig, 0); discErr != nil {
					m.recordFailedFirstDiscovery(id, newConfig.Name, discErr)
				} else {
					m.SetClientDiscovery(id, discovery)
				}
			}
			// Start the connection checker so this client's tools stay
			// current going forward — mirrors AddClient's per-call branch
			// (see its own comment): without this, nothing else ever
			// revisits this client.
			m.startPerCallChecker(newConfig)
			return nil
		}
		// A client disabled before its admin step ran is registered Disabled
		// with its record of that step intact (see EnableClient). The step
		// completing now only takes the record of it: the client
		// stays Disabled, and enabling it later connects it instead of parking
		// it in pending_verification again behind the step it already passed.
		if client.State == schemas.MCPConnectionStateDisabled && client.pendingVerification && !awaitsAdminVerification(newConfig) {
			m.mu.RUnlock()
			m.mu.Lock()
			if cs, exists := m.clientMap[id]; exists && cs.State == schemas.MCPConnectionStateDisabled {
				cs.dialed = newConfig
				cs.pendingVerification = false
			}
			m.mu.Unlock()
			return nil
		}
		// Already past that first connection (a plain reauthorize of an
		// already-verified client): a per-call client dials fresh on every
		// call and already picks up whatever credential is current in the
		// DB, so there is no persistent connection to swap. The tool list
		// still needs the treatment sticky clients get for free from their
		// reconnect (which always re-runs discovery): nothing else revisits
		// a per-call client until the periodic checker's next tick, minutes
		// away on a Healthy client, so refresh tools synchronously with the
		// now-current shared credential. A failed discovery fails the
		// update, mirroring the sticky path (a reconnect whose tools/list
		// fails is a failed reconnect); the periodic checker still retries
		// on its own cadence afterwards. Skipped for a Disabled client:
		// SetClientDiscovery would force it back to Healthy, and re-enabling
		// runs its own discovery anyway.
		//
		// Per-user auth types keep the "not applicable" sentinel: the
		// credentials updated through here are never the retained admin
		// discovery credential (the admin-verify paths own that flow and
		// re-discover themselves), so the shared tool list is unaffected
		// and there is genuinely nothing left to do.
		isDisabled := client.State == schemas.MCPConnectionStateDisabled
		m.mu.RUnlock()
		switch newConfig.AuthType {
		case schemas.MCPAuthTypeOauth, schemas.MCPAuthTypeHeaders, schemas.MCPAuthTypeNone, schemas.MCPAuthTypeClientCredentials, schemas.MCPAuthTypeAWSSigV4:
			if isDisabled {
				return fmt.Errorf("client uses per-call connections; there is no persistent connection to update: %w", schemas.ErrMCPReconnectNotApplicable)
			}
			// The credential swap counts as a connection swap: a check or refresh
			// that captured the generation from the previous record drops its
			// result instead of installing tools found with the old credentials.
			// It moves before the discovery, so a result from the old record is
			// dropped even when this discovery fails.
			m.mu.Lock()
			if cs, exists := m.clientMap[id]; exists {
				cs.ConnGeneration++
			}
			m.mu.Unlock()
			discovery, discErr := m.performAdminToolDiscovery(m.ctx, newConfig, 0)
			if discErr != nil {
				return fmt.Errorf("credentials updated but tool discovery with them failed for MCP client %s: %w", newConfig.Name, discErr)
			}
			// The signing block is part of the connection, as on the sticky branch: once
			// discovery with it succeeds the entry records it, and the per-call HTTP
			// client is rebuilt from it on the next call (perCallConn.builtFrom).
			if newConfig.AuthType == schemas.MCPAuthTypeAWSSigV4 {
				m.mu.Lock()
				if cs, exists := m.clientMap[id]; exists {
					cs.dialed = newConfig
				}
				m.mu.Unlock()
			}
			m.SetClientDiscovery(id, discovery)
			return nil
		default:
			return fmt.Errorf("client uses per-call connections; there is no persistent connection to update: %w", schemas.ErrMCPReconnectNotApplicable)
		}
	}
	oldConfig := client.dialed
	m.mu.RUnlock()

	// connectToMCPClient dials with the new credentials and swaps the new connection into the
	// existing clientMap entry, replacing the current connection on success.
	if err := m.connectToMCPClient(m.ctx, newConfig); err != nil {
		m.mu.Lock()
		if cs, exists := m.clientMap[id]; exists {
			cs.dialed = oldConfig
		}
		m.mu.Unlock()
		return fmt.Errorf("failed to reconnect with updated credentials: %w", err)
	}
	// The record's admin step is taken as it is: completing the step clears it, and
	// carrying the old value forward would keep the client reading as unverified.
	m.mu.Lock()
	if cs, exists := m.clientMap[id]; exists {
		cs.pendingVerification = newConfig.PendingVerification
	}
	m.mu.Unlock()
	return nil
}

func stdioConfigEqual(a, b *schemas.MCPStdioConfig) bool {
	if a == nil || b == nil {
		return a == b
	}
	if a.Command != b.Command {
		return false
	}
	if len(a.Args) != len(b.Args) || len(a.Envs) != len(b.Envs) {
		return false
	}
	for i, arg := range a.Args {
		if b.Args[i] != arg {
			return false
		}
	}
	for i, env := range a.Envs {
		if b.Envs[i] != env {
			return false
		}
	}
	return true
}

// RegisterTool registers a typed tool handler with the local MCP server.
// This is a convenience function that handles the conversion between typed Go
// handlers and the MCP protocol.
//
// Type Parameters:
//   - T: The expected argument type for the tool (must be JSON-deserializable)
//
// Parameters:
//   - name: Unique tool name
//   - description: Human-readable tool description
//   - handler: Typed function that handles tool execution
//   - toolSchema: Bifrost tool schema for function calling
//
// Returns:
//   - error: Any registration error
//
// Example:
//
//	type EchoArgs struct {
//	    Message string `json:"message"`
//	}
//
//	err := bifrost.RegisterMCPTool("echo", "Echo a message",
//	    func(args EchoArgs) (string, error) {
//	        return args.Message, nil
//	    }, toolSchema)
func (m *MCPManager) RegisterTool(name, description string, toolFunction MCPToolFunction[any], toolSchema schemas.ChatTool) error {
	// Ensure local server is set up
	if err := m.setupLocalHost(); err != nil {
		return fmt.Errorf("failed to setup local host: %w", err)
	}

	// Validate tool name
	if strings.TrimSpace(name) == "" {
		return fmt.Errorf("tool name is required")
	}
	if strings.Contains(name, "-") {
		return fmt.Errorf("tool name cannot contain hyphens")
	}
	if strings.Contains(name, " ") {
		return fmt.Errorf("tool name cannot contain spaces")
	}
	if len(name) > 0 && name[0] >= '0' && name[0] <= '9' {
		return fmt.Errorf("tool name cannot start with a number")
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	// Verify internal client exists
	if _, ok := m.clientMap[BifrostMCPClientKey]; !ok {
		return fmt.Errorf("bifrost client not found")
	}

	// Create prefixed tool name for consistency with external tools
	// Format: bifrostInternal-toolName
	prefixedToolName := fmt.Sprintf("%s-%s", BifrostMCPClientKey, name)

	// Check if tool name already exists to prevent silent overwrites
	internalDiscovery := m.discoveryStore.GetDiscovery(m.ctx, internalClientConfig)
	if _, exists := internalDiscovery.GetTools()[prefixedToolName]; exists {
		return fmt.Errorf("tool '%s' is already registered", name)
	}

	m.logger.Debug("%s Registering typed tool: %s -> prefixed as %s (client: %s)", MCPLogPrefix, name, prefixedToolName, BifrostMCPClientKey)
	m.logger.Info("%s Registering typed tool: %s", MCPLogPrefix, name)

	// Create MCP handler wrapper that converts between typed and MCP interfaces
	mcpHandler := func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		// Extract arguments from the request using the request's methods
		args := request.GetArguments()
		result, err := toolFunction(args)
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("Error: %s", err.Error())), nil
		}
		return mcp.NewToolResultText(result), nil
	}

	// Register the tool with the local MCP server using AddTool (unprefixed)
	if m.server != nil {
		tool := mcp.NewTool(name, mcp.WithDescription(description))
		m.server.AddTool(tool, mcpHandler)
	}

	// Store tool definition with prefixed name for consistency with external tools
	// Update the tool schema to use the prefixed name. Discoveries handed out by
	// the store are never mutated in place — build a replacement holding the
	// existing tools plus the new one and swap it in wholesale.
	toolSchema.Function.Name = prefixedToolName
	_ = toolSchema.EnsureSerialized() // cache serialized JSON after the final name is set
	newTools := make(map[string]schemas.ChatTool, len(internalDiscovery.GetTools())+1)
	maps.Copy(newTools, internalDiscovery.GetTools())
	newTools[prefixedToolName] = toolSchema
	newDiscovery := &schemas.MCPDiscovery{Tools: newTools, Instructions: internalDiscovery.GetInstructions()}
	if internalDiscovery != nil {
		newDiscovery.DiscoveredAt = internalDiscovery.DiscoveredAt
	}
	m.discoveryStore.SetDiscovery(m.ctx, internalClientConfig, newDiscovery)

	return nil
}

// ============================================================================
// CONNECTION HELPER METHODS
// ============================================================================

// startWithin runs start with a context that lives as long as parent, as the event stream or the
// subprocess it opens needs, and cancels that context when start has not returned within limit, so a
// server that takes the connection and never answers fails the dial rather than holding it open.
// A start that failed by itself after the limit keeps its error, which decides whether it is retried.
func startWithin(parent context.Context, limit time.Duration, start func(ctx context.Context) error) error {
	ctx, cancel := context.WithCancel(parent)
	timer := time.AfterFunc(limit, cancel)
	err := start(ctx)
	if !timer.Stop() {
		if err == nil || errors.Is(err, context.Canceled) {
			err = context.DeadlineExceeded
		}
		return fmt.Errorf("no answer within %s: %w", limit, err)
	}
	if err != nil {
		cancel()
	}
	return err
}

// connectToMCPClient establishes a connection to an external MCP server and
// registers its available tools with the manager. Uses exponential backoff
// retry logic (5 retries, 1-30 seconds) for connection establishment.
func (m *MCPManager) connectToMCPClient(requestCtx context.Context, config *schemas.MCPClientConfig) error {
	return m.connectToMCPClientWithin(m.ctx, requestCtx, config)
}

// connectToMCPClientWithin is connectToMCPClient with the dial bounded by
// dialCtx. Cancelling it stops every step: resolving the connection
// credentials, the retries and attempts of the transport start and the
// handshake, and the discovery that follows; the connect plugin hooks stop too
// when requestCtx derives from dialCtx. An SSE or STDIO connection is only
// stopped while it is still being dialled, since its own context then lives on
// as the connection's. A dial stopped that way is not recorded as the client's
// failure, which keeps the last real one.
func (m *MCPManager) connectToMCPClientWithin(dialCtx, requestCtx context.Context, config *schemas.MCPClientConfig) error {
	if requestCtx == nil {
		requestCtx = m.ctx
	}
	// recordable is the failure to record on the client: none when the dial was
	// stopped for another operation rather than failed, so the client keeps the
	// reason of its last real failure.
	recordable := func(failure error) error {
		if dialCtx.Err() != nil && m.ctx.Err() == nil {
			return nil
		}
		return failure
	}
	// First lock: initialize or validate the client entry.
	//
	// Two strategies, chosen by connection type and current liveness:
	//   - Make-before-break (HTTP/SSE with a live connection): the entry keeps
	//     serving tool calls on its current connection for the whole dial
	//     window. The old handles are captured here and torn down only after
	//     the new connection has been swapped in (or on a failed dial).
	//   - Close-first (STDIO, in-process, or no live connection): the old
	//     handles are captured here, the entry is reset in place, and the
	//     handles are closed right after unlocking, before the dial starts.
	//     Two subprocesses coexisting during the dial would double resource
	//     use and break servers holding exclusive resources (port binds,
	//     lockfiles), so STDIO stays close-first.
	//
	// In both cases the existing entry is mutated in place, never
	// replaced with a new pointer: concurrent readers holding the pointer must
	// keep observing the live entry rather than a detached copy.
	var oldConn *client.Client
	var oldCancel context.CancelFunc
	makeBeforeBreak := false
	// Captured below and compared by pointer identity at commit/failure time.
	// A RemoveClient + AddClient cycle for the same ID during this dial
	// deletes this entry and stores a fresh entry under the same key; without
	// this check a stale attempt would resolve the new pointer by ID alone and
	// clobber the freshly re-added client's connection and tools.
	var entry *clientConn

	m.mu.Lock()
	if m.ctx.Err() != nil {
		m.mu.Unlock()
		return m.ctx.Err()
	}
	if existingClient, exists := m.clientMap[config.ID]; exists {
		// A disabled client is dialed only by an enable, which moves the entry off
		// Disabled first while it holds the client's exclusive operation. Every
		// other dial (a reconnect, a rebuild, the health monitor) bails out here,
		// before touching the entry, so the Disabled state is preserved even when
		// the client's record already says enabled and the enable is yet to run.
		if existingClient.State == schemas.MCPConnectionStateDisabled {
			m.mu.Unlock()
			return fmt.Errorf("client %s is disabled", config.Name)
		}

		entry = existingClient

		oldConn = existingClient.Conn
		oldCancel = existingClient.CancelFunc
		existingClient.CancelFunc = nil
		existingClient.Name = config.Name
		existingClient.dialed = config

		makeBeforeBreak = oldConn != nil &&
			(config.ConnectionType == schemas.MCPConnectionTypeHTTP || config.ConnectionType == schemas.MCPConnectionTypeSSE)
		if makeBeforeBreak {
			// Leave State, Conn, and the tool maps untouched: the client keeps
			// serving on the old connection until the new one is swapped in.
			if existingClient.ConnectionInfo == nil {
				existingClient.ConnectionInfo = &schemas.MCPClientConnectionInfo{}
			}
			existingClient.ConnectionInfo.Type = config.ConnectionType
		} else {
			// Reset to Disconnected so the API never returns an empty state
			// during connection attempts; it transitions to Connected only on
			// success. The generation bump invalidates any late writer that
			// captured the detached connection (tool syncer, SSE loss callback).
			//
			// ToolMap is deliberately left as last-known-good,
			// not cleared here: the success path below replaces it wholesale
			// after discovery regardless, and failConnectAttempt relies on
			// finding the previous map still in place if this dial fails:
			// clearing it here would make a second consecutive failed
			// close-first reconnect (STDIO, in-process, or no live connection)
			// lose its last-known tools instead of just the first one.
			existingClient.State = schemas.MCPConnectionStateUnstable
			existingClient.Conn = nil
			existingClient.ConnectionInfo = &schemas.MCPClientConnectionInfo{
				Type: config.ConnectionType,
			}
			existingClient.ConnGeneration++
		}
	} else {
		// Create new client entry with configuration.
		// Initialize State to Disconnected so the API never returns an empty state
		// during connection attempts; it transitions to Connected only on success.
		entry = &clientConn{
			Name:  config.Name,
			State: schemas.MCPConnectionStateUnstable,
			ConnectionInfo: &schemas.MCPClientConnectionInfo{
				Type: config.ConnectionType,
			},
			dialed:              config,
			pendingVerification: config.PendingVerification,
		}
		m.clientMap[config.ID] = entry
	}
	m.mu.Unlock()

	// Close-first path: tear down the captured handles now, outside the manager
	// lock (a STDIO Close blocks on the subprocess exiting), before the new
	// dial begins.
	if !makeBeforeBreak {
		m.closeConnHandles(oldCancel, oldConn, config.Name)
		oldConn = nil
		oldCancel = nil
	}

	// Heavy operations performed outside lock
	var externalClient *client.Client
	var connectionInfo *schemas.MCPClientConnectionInfo

	// Initialize the external client with timeout
	// For SSE and STDIO connections, we need a long-lived context for the connection
	// but use a timeout context for the initialization phase to prevent indefinite hangs
	var ctx context.Context
	var cancel context.CancelFunc
	var longLivedCtx context.Context
	var longLivedCancel context.CancelFunc

	if config.ConnectionType == schemas.MCPConnectionTypeSSE || config.ConnectionType == schemas.MCPConnectionTypeSTDIO {
		// Preserve the deadline-free transport lifetime, but let Cleanup cancel
		// startup even before this candidate has a registered CancelFunc.
		longLivedCtx, longLivedCancel = context.WithCancel(m.connectionCtx)
		// dialCtx may stop the dial, never the connection it produced.
		stopDialCancel := context.AfterFunc(dialCtx, longLivedCancel)
		defer stopDialCancel()

		// Use long-lived context for starting the transport (spawns subprocess)
		// but create a timeout context for initialization to prevent hangs
		ctx = longLivedCtx
		cancel = longLivedCancel
	} else {
		// Other connection types (HTTP) can use timeout context
		ctx, cancel = context.WithTimeout(dialCtx, MCPClientConnectionEstablishTimeout)
		defer cancel()
	}

	// Build the plugin gate request with prepared inputs. PreHooks may mutate
	// ConnectionString, Headers, StdioCommand, StdioArgs — those mutations flow into
	// the create<X>Connection calls below via the `overrides` parameter.
	//
	// SECURITY: Authorization is stripped from the headers exposed to PreHooks and
	// re-injected after all PreHooks have run. Plugins never see the bearer token.
	connectReq := &schemas.BifrostMCPConnectRequest{
		ClientName:     config.Name,
		ConnectionType: config.ConnectionType,
		AuthType:       config.AuthType,
	}
	if config.ConnectionString != nil {
		u := config.ConnectionString.GetValue()
		connectReq.ConnectionString = &u
	}
	// Plugin-visible headers are ONLY the admin-configured static headers
	// (config.Headers). Credentials from the CredStore (Bearer tokens, signing
	// headers) are layered AFTER the connect-plugin gate runs, inside the op
	// closure — plugins can mutate static headers but never observe or
	// interfere with auth. This is the structural guarantee that replaces
	// the older strip-and-reinject Authorization dance.
	if config.ConnectionType == schemas.MCPConnectionTypeHTTP || config.ConnectionType == schemas.MCPConnectionTypeSSE || config.ConnectionType == schemas.MCPConnectionTypeOpenAPI {
		connectReq.Headers = utils.FlattenHeaders(utils.StaticConfigHeaders(config))
	}
	if config.StdioConfig != nil {
		cmd := config.StdioConfig.Command
		connectReq.StdioCommand = &cmd
		connectReq.StdioArgs = append([]string(nil), config.StdioConfig.Args...)
	}

	// Wrap the caller context so connection hooks can read request-scoped
	// values, such as headers extracted by the HTTP transport.
	gateCtx := schemas.NewBifrostContext(requestCtx, schemas.NoDeadline)

	// To capture InitializeResult for the response, the op closure populates these.
	var initResult *mcp.InitializeResult
	var offeredMax string // the cap initialize offered, to compare with the cap once installed
	start := time.Now()

	_, gateErr := m.runConnectWithPluginPipeline(gateCtx, connectReq, func(preReq *schemas.BifrostMCPConnectRequest) (*schemas.BifrostMCPConnectResponse, error) {
		// Layer credstore-resolved auth headers onto the plugin-mutated static
		// headers. Build a shallow clone so the merged result doesn't leak back
		// into the request object that plugins captured in PreHook (which they
		// may still reference in PostHook).
		mutForWire := preReq
		if config.ConnectionType == schemas.MCPConnectionTypeHTTP || config.ConnectionType == schemas.MCPConnectionTypeSSE {
			bfCtx := schemas.NewBifrostContext(dialCtx, schemas.NoDeadline)
			authHeaders, credErr := m.credStore.ConnectionHeaders(bfCtx, config)
			if credErr != nil {
				return nil, credErr
			}
			merged := make(map[string]string, len(preReq.Headers)+len(authHeaders))
			maps.Copy(merged, preReq.Headers)
			for k, vals := range authHeaders {
				if len(vals) > 0 {
					merged[k] = vals[0]
				}
			}
			clone := *preReq
			clone.Headers = merged
			mutForWire = &clone
		}

		// Start the transport (with internal retries). Each retry uses a fresh client.
		m.logger.Debug("%s [%s] Starting transport...", MCPLogPrefix, config.Name)
		transportRetryConfig := ConnectRetryConfig
		// A spec that does not parse will not parse on the next attempt either:
		// an openapi client's synthesis errors are permanent, so they skip the
		// transient-error schedule. A spec_url fetch failure is not wrapped by the
		// factory and keeps the ordinary retry behavior.
		transportRetryConfig.IsRetryable = func(err error) bool {
			if errors.Is(err, schemas.ErrMCPOpenAPIConfigInvalid) {
				return false
			}
			return isTransientError(err)
		}
		if startErr := ExecuteWithRetry(
			dialCtx,
			func() error {
				// Close previous client if this is a retry attempt
				if externalClient != nil {
					if closeErr := externalClient.Close(); closeErr != nil {
						m.logger.Warn("%s Failed to close external client during retry: %v", MCPLogPrefix, closeErr)
					}
				}
				// Create a fresh client for this attempt
				var createErr error
				switch config.ConnectionType {
				case schemas.MCPConnectionTypeHTTP:
					externalClient, connectionInfo, createErr = m.createHTTPConnection(m.ctx, config, mutForWire, "")
				case schemas.MCPConnectionTypeSTDIO:
					externalClient, connectionInfo, createErr = m.createSTDIOConnection(m.ctx, config, mutForWire)
				case schemas.MCPConnectionTypeSSE:
					externalClient, connectionInfo, createErr = m.createSSEConnection(m.ctx, config, mutForWire)
				case schemas.MCPConnectionTypeInProcess:
					externalClient, connectionInfo, createErr = m.createInProcessConnection(m.ctx, config)
				case schemas.MCPConnectionTypeOpenAPI:
					externalClient, connectionInfo, createErr = m.createOpenAPIConnection(ctx, config, preReq.Headers)
				default:
					return fmt.Errorf("unknown connection type: %s", config.ConnectionType)
				}
				if createErr != nil {
					return network.WithoutURL(createErr)
				}
				if config.ConnectionType == schemas.MCPConnectionTypeSSE || config.ConnectionType == schemas.MCPConnectionTypeSTDIO {
					// The event stream and the subprocess live on the context Start is given, so
					// only the start itself is bounded.
					return network.WithoutURL(startWithin(longLivedCtx, MCPClientConnectionEstablishTimeout, externalClient.Start))
				}
				// HTTP already has timeout
				return network.WithoutURL(externalClient.Start(ctx))
			},
			transportRetryConfig,
			m.logger,
		); startErr != nil {
			return nil, fmt.Errorf("failed to start MCP client transport: %w", startErr)
		}
		m.logger.Debug("%s [%s] Transport started successfully", MCPLogPrefix, config.Name)

		// Initialize with retry. Capture InitializeResult so the gate response can expose
		// ServerInfo / ProtocolVersion / Capabilities.
		extInitRequest := mcp.InitializeRequest{
			Params: mcp.InitializeParams{
				ProtocolVersion: mcp.LATEST_PROTOCOL_VERSION,
				Capabilities:    clientCapabilitiesFor(config),
				ClientInfo: mcp.Implementation{
					Name:    fmt.Sprintf("Bifrost-%s", config.Name),
					Version: "1.0.0",
				},
			},
		}
		initRetryConfig := ConnectRetryConfig
		if initErr := ExecuteWithRetry(
			dialCtx,
			func() error {
				var initCtx context.Context
				if config.ConnectionType == schemas.MCPConnectionTypeSSE || config.ConnectionType == schemas.MCPConnectionTypeSTDIO {
					var initCancel context.CancelFunc
					initCtx, initCancel = context.WithTimeout(longLivedCtx, MCPClientConnectionEstablishTimeout)
					defer initCancel()
					m.logger.Debug("%s [%s] Initializing client with %v timeout...", MCPLogPrefix, config.Name, MCPClientConnectionEstablishTimeout)
				} else {
					initCtx = ctx
				}
				var initErr error
				offeredMax = m.maxProtocolVersionFor(config)
				initResult, initErr = initializeClient(initCtx, externalClient, extInitRequest, offeredMax)
				return initErr
			},
			initRetryConfig,
			m.logger,
		); initErr != nil {
			return nil, fmt.Errorf("failed to initialize MCP client: %w", initErr)
		}
		m.logger.Debug("%s [%s] Client initialized successfully", MCPLogPrefix, config.Name)

		if config.ConnectionType == schemas.MCPConnectionTypeHTTP {
			externalClient, initResult = m.withLegacyListenStream(ctx, config, mutForWire, extInitRequest, externalClient, initResult)
		}

		// Build the gate response from captured initialize result.
		resp := &schemas.BifrostMCPConnectResponse{
			ConnectionInfo: connectionInfo,
			ExtraFields: schemas.BifrostMCPResponseExtraFields{
				Latency: time.Since(start).Milliseconds(),
			},
		}
		if initResult != nil {
			resp.ProtocolVersion = initResult.ProtocolVersion
			resp.Instructions = initResult.Instructions
			resp.ServerInfo = &schemas.MCPServerInfo{
				Name:    initResult.ServerInfo.Name,
				Version: initResult.ServerInfo.Version,
			}
			resp.ServerCapabilities = &schemas.MCPServerCapabilities{
				Tools:     initResult.Capabilities.Tools != nil,
				Resources: initResult.Capabilities.Resources != nil,
				Prompts:   initResult.Capabilities.Prompts != nil,
				Logging:   initResult.Capabilities.Logging != nil,
			}
		}
		return resp, nil
	})

	if gateErr != nil {
		// A dead OAuth2 credential (refresh permanently rejected/expired) is not a
		// transient connectivity problem: no amount of automatic reconnecting will
		// fix it, only a human reauthorizing the client will. Land the entry in
		// NeedsReauth instead of the generic Disconnected so the state itself
		// carries that signal. Never clobber Disabled (DisableClient is
		// authoritative, same invariant the health monitor's updateClientState
		// guard preserves).
		needsReauth := gateErr.Error != nil && errors.Is(gateErr.Error.Error, schemas.ErrOAuth2TokenExpired)
		m.failConnectAttempt(entry, config, cancel, externalClient, oldCancel, oldConn, needsReauth, recordable(errors.New(gateErr.GetErrorString())))
		// The reason alone: each caller says what failed and for which client.
		return connectGateFailure(gateErr)
	}

	tools := make(map[string]schemas.ChatTool)
	discovery := &schemas.MCPDiscovery{}
	var listToolsErr error
	var toolChanges *toolChangeListener // set when the upstream announces tool list changes
	if externalClient == nil {
		// Plugin short-circuited the connect with a success response; no live transport
		// to query. Register the client as "connected" with an empty tool set — this is
		// the documented Connect-success-shortcircuit gotcha. Subsequent tool calls will
		// fail until a real connect happens.
		m.logger.Warn("%s [%s] Connect plugin short-circuited with success; no live transport — registering with empty tool set", MCPLogPrefix, config.Name)
		if connectionInfo == nil {
			connectionInfo = &schemas.MCPClientConnectionInfo{Type: config.ConnectionType}
		}
	} else {
		// Before the first tools/list, so a change announced while it runs is not lost.
		if listChanges(initResult) {
			toolChanges = m.newToolChangeListener(config.ID, externalClient)
		}
		relayProgress(externalClient)
		// Retrieve tools from the external server through the list_tools plugin gate.
		// Use a bounded timeout context to prevent indefinite hangs during tool retrieval.
		// For STDIO/SSE, ctx is longLivedCtx (no timeout), so we create a separate one here.
		m.logger.Debug("%s [%s] Retrieving tools...", MCPLogPrefix, config.Name)
		toolRetrievalCtx, toolRetrievalCancel := context.WithTimeout(dialCtx, MCPClientConnectionEstablishTimeout)
		defer toolRetrievalCancel()
		t, err := m.runListToolsWithHooks(toolRetrievalCtx, externalClient, config.Name)
		if err != nil {
			listToolsErr = err
			// Debug, not Warn: every reconnect attempt during an outage lands
			// here (the checker retries on a 10s cadence while Unstable), and
			// failConnectAttempt logs the reason once at the state transition.
			m.logger.Debug("%s Failed to retrieve tools from %s: %v", MCPLogPrefix, config.Name, err)
		} else {
			tools = t
			m.mu.RLock()
			// A copy: the lists below must not land on the stored one. After a restart the store
			// holds what the client's row saved, so a failed list call keeps those lists.
			previous := *m.installedDiscovery(config)
			m.mu.RUnlock()
			// Without tools, tools/list never reached the server; its resources and prompts lists did.
			caps := externalClient.GetServerCapabilities()
			if err := m.listResourcesAndPrompts(toolRetrievalCtx, 0, externalClient, config.Name, caps, discovery, &previous); err != nil && caps.Tools == nil {
				listToolsErr = err
			}
		}
		m.logger.Debug("%s [%s] Retrieved %d tools", MCPLogPrefix, config.Name, len(tools))
	}

	// A live transport that cannot enumerate its tools is not healthy. Marking it
	// Connected with an empty ToolMap makes /api/mcp/clients disagree with tools/list
	// and is sticky — ping-based health keeps succeeding (transport is alive), so a
	// reconnect that would re-run discovery never fires. Treat a failed initial
	// list_tools as a connection failure: tear down the transport and return an error
	// so the standard Disconnected + health-monitor reconnect path retries a full
	// connect+list. A server that legitimately exposes zero tools returns success with
	// an empty list (listToolsErr == nil) and is still marked Connected.
	if listToolsErr != nil {
		m.failConnectAttempt(entry, config, cancel, externalClient, oldCancel, oldConn, false, recordable(listToolsErr))
		return fmt.Errorf("failed to retrieve tools from MCP client %s: %w", config.Name, listToolsErr)
	}

	// Second lock: atomically swap the new connection details and tools into
	// the client entry.
	m.mu.Lock()

	// Verify the entry is still the same one this attempt started with:
	// resolving by ID alone isn't enough, since a RemoveClient + AddClient
	// cycle for this ID during the dial deletes this entry and installs a
	// new pointer under the same key.
	client, exists := m.clientMap[config.ID]
	if !exists || client != entry {
		m.mu.Unlock()
		// Client was removed (or removed and re-added) during connection
		// setup: release both the new handles and any captured old ones to
		// prevent transport/goroutine leaks, without touching the
		// replacement entry.
		m.failConnectAttempt(entry, config, cancel, externalClient, oldCancel, oldConn, false, nil)
		return fmt.Errorf("client %s was removed during connection setup", config.Name)
	}

	// If the client was disabled while we were doing the whole connection process
	// roll back the newly established connection and abort, without overwriting
	// the Disabled state. This is a rare edge case.
	if client.State == schemas.MCPConnectionStateDisabled {
		m.mu.Unlock()
		m.failConnectAttempt(entry, config, cancel, externalClient, oldCancel, oldConn, false, nil)
		m.logger.Debug("%s [%s] Client was disabled during connection setup; rolling back", MCPLogPrefix, config.Name)
		return fmt.Errorf("client %s was disabled during connection setup", config.Name)
	}

	// Store the external client connection and details
	client.Conn = externalClient
	client.ConnectionInfo = connectionInfo
	// Overwritten, never merged: this handshake is the current truth about what the
	// upstream advertises, so a server that dropped its instructions drops them here.
	// nil initResult is the plugin short-circuit path, which brings no upstream truth
	// (and no tools either), so it clears them for the same reason.
	var instructions string
	if initResult != nil {
		instructions = initResult.Instructions
	}
	markClientHealthy(client)

	// Store cancel function for SSE and STDIO connections to enable proper cleanup
	if config.ConnectionType == schemas.MCPConnectionTypeSSE || config.ConnectionType == schemas.MCPConnectionTypeSTDIO {
		client.CancelFunc = cancel
	}

	// Replace the tool set wholesale (the store may still hold the previous
	// connection's tools on the make-before-break path).
	precomputeToolSerialization(tools)
	m.discoveryStore.SetDiscovery(m.ctx, config, &schemas.MCPDiscovery{
		Tools:             tools,
		Instructions:      instructions,
		Resources:         discovery.Resources,
		ResourceTemplates: discovery.ResourceTemplates,
		Prompts:           discovery.Prompts,
		DiscoveredAt:      time.Now(),
	})

	// Bump the connection generation: anything still bound to the previous
	// connection (a tool-sync tick that snapshotted it, the old SSE
	// OnConnectionLost callback) compares its recorded generation against the
	// entry's and becomes a no-op instead of clobbering the fresh connection.
	client.ConnGeneration++
	swapGeneration := client.ConnGeneration

	m.logger.Debug("%s [%s] Registering %d tools. Client config - ID: %s, Name: %s, IsCodeModeClient: %v", MCPLogPrefix, config.Name, len(tools), config.ID, config.Name, config.IsCodeModeClient)
	m.logger.Info("%s Connected to MCP server '%s'", MCPLogPrefix, config.Name)

	// A cap changed after initialize ran, lowered or raised (UpdateMaxProtocolVersion skips connections
	// not yet installed).
	capChanged := externalClient != nil &&
		needsRenegotiation(externalClient.ProtocolVersion(), offeredMax, m.maxProtocolVersionFor(m.configOrDialed(config.ID, client)))

	// Release lock BEFORE starting monitors to prevent deadlock
	// (StartMonitoring -> Start() tries to acquire RLock on the same mutex)
	fire := m.discoveryChanged(client, config.ID)
	m.mu.Unlock()

	m.pendingRenegotiation.Delete(config.ID) // the installed connection was negotiated under the current cap
	if capChanged {
		m.renegotiate(config.ID)
	}

	// Fired outside the lock — see discoveryChangeCallback's field doc. Covers
	// both the initial dial and every reconnect (make-before-break swap):
	// sticky clients have the same "freshly discovered tools never reach the
	// DB" gap per-call clients do. Gated on genuine content change — a
	// reconnect after a network blip almost always rediscovers the exact
	// same tools.
	if fire != nil {
		fire()
	}

	// Register OnConnectionLost hook for SSE connections to detect idle timeouts
	if config.ConnectionType == schemas.MCPConnectionTypeSSE && externalClient != nil {
		externalClient.OnConnectionLost(func(err error) {
			m.handleSSEConnectionLost(config.ID, config.Name, swapGeneration, err)
		})
	}

	// Start the connection checker for the client (skip for the internal
	// bifrost client, an in-process construct with nothing external to
	// check). One mechanism covers both liveness and discovery refresh, so
	// checking is never disabled per client; the tool sync interval only
	// sets its steady-state cadence (per-client override, else the global,
	// else DefaultConnectionCheckInterval).
	if config.ID != BifrostMCPClientKey {
		isPingAvailable := true
		if config.IsPingAvailable != nil {
			isPingAvailable = *config.IsPingAvailable
		}
		syncInterval := ResolveToolSyncInterval(config, m.checkerManager.GetGlobalInterval())
		checker := NewClientConnectionChecker(m, config.ID, syncInterval, isPingAvailable, m.logger)
		m.checkerManager.StartChecking(checker)
	}

	// After StartChecking: the first refresh (a held change or the 2026-07-28 listen ack) kicks this checker, not none.
	if toolChanges != nil {
		toolChanges.activate(config.Name, swapGeneration)
	}

	// Make-before-break: the swap is committed and the workers re-registered,
	// so the previous connection can now be torn down. In-flight calls that
	// snapshotted the old connection get close-time errors at this instant
	// only, instead of failing for the whole dial window.
	m.closeConnHandles(oldCancel, oldConn, config.Name)

	return nil
}

// handleSSEConnectionLost is the OnConnectionLost callback body for SSE
// clients, registered with the connection generation that was current when
// its connection was swapped in. A callback whose generation no longer
// matches the entry's belongs to an already-replaced connection (its close
// during a reconnect swap can fire the SSE library's loss handler) and must
// not flip the freshly connected client to Disconnected. The Disabled guard
// is unchanged: DisableClient calls Conn.Close() while holding m.mu, the SSE
// library fires OnConnectionLost after the lock is released, by which point
// State is already Disabled and must not be clobbered.
func (m *MCPManager) handleSSEConnectionLost(clientID, clientName string, generation uint64, err error) {
	m.mu.Lock()
	// Never overwrite Disabled (DisableClient is authoritative) or
	// NeedsReauth: the connection can still be the one this generation was
	// swapped in for (ConnGeneration unchanged) at the moment a separate
	// dead-credential detection (e.g. a failed refresh) flips it to
	// NeedsReauth — clobbering that back to the generic Disconnected would
	// hide the "a human needs to reauthorize this" signal.
	client, exists := m.clientMap[clientID]
	if !exists || client.ConnGeneration != generation ||
		client.State == schemas.MCPConnectionStateDisabled ||
		client.State == schemas.MCPConnectionStateNeedsReauth {
		m.mu.Unlock()
		m.logger.Debug("%s Ignoring stale SSE connection-lost callback for MCP server '%s': %v", MCPLogPrefix, clientName, err)
		return
	}
	client.State = schemas.MCPConnectionStateUnstable
	recordClientFailure(client, schemas.MCPConnectionFailureStageTransportLost, err)
	m.mu.Unlock()
	m.logger.Warn("%s SSE connection lost for MCP server '%s': %v", MCPLogPrefix, clientName, err)
	if m.checkerManager != nil {
		m.checkerManager.Hasten(clientID)
	}
}

// closeConnHandles cancels and closes one connection handle pair. Both may be
// nil. Close errors are logged and swallowed since every caller is on a
// teardown path.
func (m *MCPManager) closeConnHandles(cancel context.CancelFunc, conn *client.Client, clientName string) {
	if cancel != nil {
		cancel()
	}
	if conn != nil {
		if err := conn.Close(); err != nil {
			m.logger.Warn("%s Failed to close connection for MCP client '%s': %v", MCPLogPrefix, clientName, err)
		}
	}
}

// failConnectAttempt is the shared teardown for every failure exit of
// connectToMCPClient after the client entry has been prepared. It first
// writes the post-failure entry state under m.mu, then closes whichever
// connection handles this attempt is responsible for, outside the lock.
//
// Two shapes, decided by whether this attempt had a live connection to fall
// back on:
//
//   - Make-before-break, survivable failure (oldConn != nil and the failure
//     was not classified as a dead credential): the replacement never
//     arrived, so the entry keeps the connection it already had. Conn and
//     CancelFunc are put back (connectToMCPClient detaches CancelFunc at the
//     top of every attempt) and ConnGeneration is left alone, since nothing
//     was swapped: a late writer bound to this connection is still writing
//     about the connection the entry actually holds, so its generation guard
//     must keep matching rather than start dropping valid writes. Only the
//     half-built new handles are closed. State still moves to Unstable with
//     the failure recorded, because the attempt did fail, but Unstable is
//     informational (see prepareToolExecution), so tool calls keep flowing
//     over the surviving connection while the periodic checker re-probes it.
//     Tearing it down instead would turn every failed re-dial (a manual
//     reconnect during a blip, a credential update, the checker's own
//     recovery attempt) into a real outage on a connection that was working.
//   - Everything else: a close-first path, a first dial with nothing to fall
//     back on, or a credential the upstream confirmed dead, which makes the
//     still-open connection worthless. The entry is detached (no connection,
//     connection info reduced to the bare type, a generation bump) and both
//     the new and the captured old handles are closed. State becomes
//     Unstable, or NeedsReauth for the dead-credential classification.
//
// On the detaching shape the order is load-bearing: during a
// make-before-break dial the map entry still references the old connection,
// and other closers (RemoveClient) close whatever the entry references under
// m.mu. Detaching under the lock before closing gives any residual
// double-close a happens-before edge, so the transport's own idempotence
// check suffices; closing first would race it. The generation bump
// invalidates late writers that captured the now-detached connection: a
// checker tick whose list_tools succeeded on it mid-dial must not write its
// results over this entry (writeBackTools compares the generation it
// captured before running against the current one and drops the write on
// mismatch), and a late SSE loss callback from the torn-down connection must
// not overwrite the failure state.
//
// Disabled entries keep the state DisableClient wrote, and an entry removed
// mid-dial leaves the map untouched. entry is the client entry this
// attempt started with; a RemoveClient + AddClient cycle for the same ID
// during the dial installs a different pointer under the same key, and this
// attempt must not mutate that replacement.
//
// failure is the error the attempt failed with, recorded on the entry as its
// MCPConnectionFailure so the resulting state carries its own explanation;
// nil for the exits that are not failures of the connection itself (the
// entry was removed or disabled while the dial was in flight), which leave
// any existing record alone.
func (m *MCPManager) failConnectAttempt(entry *clientConn, config *schemas.MCPClientConfig, newCancel context.CancelFunc, newConn *client.Client, oldCancel context.CancelFunc, oldConn *client.Client, needsReauth bool, failure error) {
	m.mu.Lock()
	var oldState, newState schemas.MCPConnectionState
	var recorded *schemas.MCPConnectionFailure
	stateChanged := false
	// Decided under the same lock as the state write and consumed by the
	// teardown below, so the entry can never be left referencing a connection
	// this function goes on to close.
	keepOldConn := false
	if clientState, exists := m.clientMap[config.ID]; exists && clientState == entry && clientState.State != schemas.MCPConnectionStateDisabled {
		keepOldConn = oldConn != nil && !needsReauth
		if keepOldConn {
			clientState.Conn = oldConn
			clientState.CancelFunc = oldCancel
		} else {
			clientState.Conn = nil
			clientState.CancelFunc = nil
			clientState.ConnectionInfo = &schemas.MCPClientConnectionInfo{
				Type: config.ConnectionType,
			}
			clientState.ConnGeneration++
		}
		// ToolMap is deliberately left as last-known-good, not
		// cleared: GetClientForTool resolves by tool name against this map, and
		// wiping it here made a dead connection indistinguishable from a tool
		// that never existed ("not available or not permitted" instead of
		// "client needs re-authorization" — see prepareToolExecution's
		// State-specific checks, which now give the real reason). Callers that
		// build the advertised tool list (GetToolPerClient) filter on State
		// directly rather than relying on an empty map, so this doesn't cause
		// a disconnected client's tools to keep being offered.
		oldState = clientState.State
		if needsReauth {
			newState = schemas.MCPConnectionStateNeedsReauth
		} else {
			newState = schemas.MCPConnectionStateUnstable
		}
		stateChanged = oldState != newState
		clientState.State = newState
		if failure != nil {
			stage := schemas.MCPConnectionFailureStageConnect
			if needsReauth {
				stage = schemas.MCPConnectionFailureStageCredential
			}
			recordClientFailure(clientState, stage, failure)
			recorded = clientState.LastFailure
		}
	}
	cb := m.stateChangeCallback
	m.mu.Unlock()
	// A failed reconnect started outside the checker (an admin's, say) leaves
	// the checker on whatever cadence it had, so move it to the unstable one.
	if newState == schemas.MCPConnectionStateUnstable && m.checkerManager != nil {
		m.checkerManager.Hasten(config.ID)
	}

	// One line per transition, carrying the reason — the per-attempt detail
	// stays at Debug because a reconnect loop during an outage re-runs this
	// every 10s and would otherwise flood the log at Warn.
	if stateChanged {
		if recorded != nil {
			m.logger.Info("%s Client %s connection state changed to: %s (%s failed: %s)", MCPLogPrefix, config.Name, newState, recorded.Stage, recorded.Message)
		} else {
			m.logger.Info("%s Client %s connection state changed to: %s", MCPLogPrefix, config.Name, newState)
		}
	}

	m.closeConnHandles(newCancel, newConn, config.Name)
	if !keepOldConn {
		m.closeConnHandles(oldCancel, oldConn, config.Name)
	}

	// Fired outside the lock — same rationale as ClientConnectionChecker's
	// setState: a registered callback is caller-supplied and may do
	// arbitrary work (including I/O), which must never run while holding
	// m.mu. This is specifically the "reactive" NeedsReauth path (a connect
	// attempt — triggered by a live request, a manual reconnect, or the
	// periodic checker's own reconnect-on-nil-conn branch — classifying its
	// failure as permanent), which unlike CloseAndMarkNeedsReauth has no
	// admin-API call site of its own for a caller to observe the change
	// through.
	if stateChanged && cb != nil {
		cb(config.ID, config.Name, oldState, newState)
	}
}

// buildTLSHTTPClient constructs an *http.Client for MCP server connections. The
// transport is always routed through network.PrivateNetworkDialContext, which
// blocks link-local and unspecified destinations (including the
// 169.254.169.254 cloud metadata endpoint) but - unlike the stricter
// network.SSRFSafeDialContext used for image/document fetch, webhook
// delivery, and skill URL sources - permits loopback and private-network
// targets. Loopback/private MCP servers are the documented primary use case
// for this feature (docs/mcp/connecting-to-servers.mdx's own HTTP-client
// example is http://localhost:3001/mcp), so this is dial-time defense in
// depth against the categorically illegitimate ranges, not a substitute for
// the caller's own authorization check: an unauthenticated caller is refused
// outright before reaching this code (rejectPrivateMCPTargetIfAuthBypassed in
// transports/bifrost-http/handlers/mcp.go).
//
// Previously this returned nil when tlsCfg was nil, leaving callers to fall
// back to the mcp-go library's own default client, which carried no guard at
// all - not even the link-local/metadata block applied here.
//
// The proxy is network.DefaultProxyFunc's: the global proxy when it is enabled
// for API traffic, else the process's HTTP_PROXY / HTTPS_PROXY / NO_PROXY
// environment, matching every other outbound client in the process and the
// behavior before core v1.8.5. See mcpProxySelector for how the destination
// guard stays intact on the proxied path.
//
// TLS customization from MCPTLSConfig is layered on top when provided.
// InsecureSkipVerify takes priority over CACertPEM when both are set.
//
// A client with RequirePublicTarget set was registered over the management
// API by a caller that passed no credential check at all (dashboard auth
// unconfigured), so it gets network.SSRFSafeDialContext instead: every dial,
// including each reconnect and per-call connection for the rest of the
// client's life, must resolve to a public address. The registration-time
// check in the HTTP handler only sees one DNS answer; this is what holds when
// the name later resolves somewhere else.
//
// An aws_sigv4 client's requests are SigV4-signed on top of all of the above
// (awsauth.NewAWSSigV4MCPClient, which also refuses any request outside the
// connection string's scheme, host and port, a URL a connect hook rewrites
// included); buildUnsignedTLSHTTPClient is the same client without signing,
// for fetches that must not carry Bifrost's AWS identity.
func (m *MCPManager) buildTLSHTTPClient(config *schemas.MCPClientConfig) (*http.Client, error) {
	httpClient, err := m.buildUnsignedTLSHTTPClient(config)
	if err != nil || config.AuthType != schemas.MCPAuthTypeAWSSigV4 {
		return httpClient, err
	}
	if config.AWSSigV4 == nil {
		return nil, misconfiguredError{fmt.Errorf("aws_sigv4 is required for aws_sigv4 auth type in client '%s'", config.Name)}
	}
	if config.ConnectionType == schemas.MCPConnectionTypeOpenAPI {
		// An OpenAPI upstream's 401 or 403 is the API's own answer, and its calls go to
		// the operations' URLs rather than one MCP endpoint.
		return awsauth.NewAWSSigV4Client(httpClient, config.AWSSigV4, false), nil
	}
	// Every request is pinned to the configured server's origin, so an SSE server
	// cannot direct a signed message post to another scheme, host or port.
	signed, err := awsauth.NewAWSSigV4MCPClient(httpClient, config.AWSSigV4, config.ConnectionString.GetValue())
	if err != nil {
		return nil, misconfiguredError{fmt.Errorf("%w in client '%s'", err, config.Name)}
	}
	return signed, nil
}

// signerSafeHTTPLogger is the logger option of an aws_sigv4 client's streamable HTTP
// transport: mcp-go logs errors its background listener meets (a standalone GET that met a
// redirect) where Bifrost never sees them, so those logs go through signerSafeLogger.
// Other clients get no option and keep mcp-go's default logger.
func signerSafeHTTPLogger(config *schemas.MCPClientConfig) []transport.StreamableHTTPCOption {
	if config.AuthType != schemas.MCPAuthTypeAWSSigV4 {
		return nil
	}
	return []transport.StreamableHTTPCOption{transport.WithHTTPLogger(signerSafeLogger())}
}

// signerSafeSSELogger is signerSafeHTTPLogger for an SSE transport.
func signerSafeSSELogger(config *schemas.MCPClientConfig) []transport.ClientOption {
	if config.AuthType != schemas.MCPAuthTypeAWSSigV4 {
		return nil
	}
	return []transport.ClientOption{transport.WithSSELogger(signerSafeLogger())}
}

// signerSafeLogger logs through slog.Default's handler, with every error attribute passed
// through awsauth.StripSignerRequestURL, so a signer error mcp-go logs never names the URL
// net/http wrapped it with.
func signerSafeLogger() *slog.Logger {
	return slog.New(signerSafeLogHandler{slog.Default().Handler()})
}

// signerSafeLogHandler is a slog.Handler that strips the signer request URL from error
// attributes before the wrapped handler sees them.
type signerSafeLogHandler struct{ slog.Handler }

// Handle passes r on with its error attributes stripped.
func (h signerSafeLogHandler) Handle(ctx context.Context, r slog.Record) error {
	clean := slog.NewRecord(r.Time, r.Level, stripSignerURLText(r.Message), r.PC)
	r.Attrs(func(a slog.Attr) bool {
		clean.AddAttrs(stripSignerAttr(a))
		return true
	})
	return h.Handler.Handle(ctx, clean)
}

// WithAttrs returns the handler with attrs added, their errors stripped.
func (h signerSafeLogHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	clean := make([]slog.Attr, len(attrs))
	for i, a := range attrs {
		clean[i] = stripSignerAttr(a)
	}
	return signerSafeLogHandler{h.Handler.WithAttrs(clean)}
}

// WithGroup returns the handler with the group opened.
func (h signerSafeLogHandler) WithGroup(name string) slog.Handler {
	return signerSafeLogHandler{h.Handler.WithGroup(name)}
}

// stripSignerAttr returns a without a signer request URL: an error value is passed through
// awsauth.StripSignerRequestURL, and an error or string whose text still quotes one (an error
// already formatted, a string attribute) has it removed from the text
// (stripSignerURLText). A group's attributes are stripped the same way.
func stripSignerAttr(a slog.Attr) slog.Attr {
	switch v := a.Value.Resolve(); v.Kind() {
	case slog.KindString:
		if text := stripSignerURLText(v.String()); text != v.String() {
			a.Value = slog.StringValue(text)
		}
	case slog.KindGroup:
		group := v.Group()
		clean := make([]slog.Attr, len(group))
		for i, g := range group {
			clean[i] = stripSignerAttr(g)
		}
		a.Value = slog.GroupValue(clean...)
	case slog.KindAny:
		if err, ok := v.Any().(error); ok {
			err = awsauth.StripSignerRequestURL(err)
			if text := stripSignerURLText(err.Error()); text != err.Error() {
				a.Value = slog.StringValue(text)
			} else {
				a.Value = slog.AnyValue(err)
			}
		}
	}
	return a
}

// signerURLDecoration matches the text net/http puts before an error it wraps with the
// request URL (`Get "https://host/path?query": `) when the error is the aws_sigv4 signer's.
var signerURLDecoration = regexp.MustCompile(`[A-Z][a-z]+ "[^"]*": (aws_sigv4: )`)

// stripSignerURLText returns s without any request URL quoted before a signer error. It
// costs one substring search for text with no signer error, and runs only on the log
// records of aws_sigv4 transports.
func stripSignerURLText(s string) string {
	if !strings.Contains(s, "aws_sigv4: ") {
		return s
	}
	return signerURLDecoration.ReplaceAllString(s, "$1")
}

// connectGateFailure is the error a connect whose gate failed returns: the gate's text
// alone, except that an aws_sigv4 signer refusal (awsSigV4ConfigRefusal) is kept behind
// it, so a caller can tell a configuration the signer refuses on every attempt from any
// other failure. Only the refusal's sentinel is kept, never the rest of the chain, and the
// text is the same either way.
func connectGateFailure(gateErr *schemas.BifrostError) error {
	text := gateErr.GetErrorString()
	if gateErr.Error != nil {
		if refusal := awsSigV4ConfigRefusal(gateErr.Error.Error); refusal != nil {
			return &signerRefusalError{text: text, refusal: refusal}
		}
	}
	return errors.New(text)
}

// awsSigV4ConfigRefusal returns the sentinel of a request the aws_sigv4 signer refused
// because of where the configured server led it (a message endpoint on another origin, a
// redirect) when err carries one, and nil otherwise.
func awsSigV4ConfigRefusal(err error) error {
	if errors.Is(err, awsauth.ErrAWSSigV4OriginMismatch) {
		return awsauth.ErrAWSSigV4OriginMismatch
	}
	if errors.Is(err, awsauth.ErrAWSSigV4Redirect) {
		return awsauth.ErrAWSSigV4Redirect
	}
	return nil
}

// signerRefusalError is a connect gate's text with the aws_sigv4 refusal sentinel behind it.
type signerRefusalError struct {
	text    string
	refusal error
}

// Error returns the gate's text.
func (e *signerRefusalError) Error() string { return e.text }

// Unwrap returns the signer's refusal sentinel.
func (e *signerRefusalError) Unwrap() error { return e.refusal }

// signerSafeTransport returns t, wrapped for an aws_sigv4 client so that an error the
// signer raises reaches mcp-go without the URL net/http names it with
// (awsauth.StripSignerRequestURL): an SSE server chooses the URL its messages are posted
// to. Other clients get t as it is. The wrapper embeds the transport, so every
// optional interface mcp-go looks for is kept.
func signerSafeTransport(config *schemas.MCPClientConfig, t transport.Interface) transport.Interface {
	if config.AuthType != schemas.MCPAuthTypeAWSSigV4 {
		return t
	}
	switch v := t.(type) {
	case *transport.SSE:
		signed := &signedSSETransport{SSE: v}
		v.SetConnectionLostHandler(signed.connectionLost)
		return signed
	case *transport.StreamableHTTP:
		return &signedStreamableHTTPTransport{StreamableHTTP: v}
	}
	return t
}

// signedSSETransport is an aws_sigv4 client's SSE transport; see signerSafeTransport.
// The signer ends the stream with awsauth.ErrAWSSigV4OriginMismatch when the server
// advertises its message endpoint on another origin; a start waiting for that endpoint
// then fails at once with the refusal instead of waiting until mcp-go's endpoint timeout.
type signedSSETransport struct {
	*transport.SSE
	lost     atomic.Pointer[func(error)]             // the handler SetConnectionLostHandler set
	starting atomic.Pointer[context.CancelCauseFunc] // cancels the start in flight
}

// Start starts the stream, reporting a signer error without its URL, and the signer's
// refusal of the advertised endpoint as awsauth.ErrAWSSigV4OriginMismatch.
func (t *signedSSETransport) Start(ctx context.Context) error {
	// The stream runs under the start's context, so it is cancelled only by a refusal.
	startCtx, cancel := context.WithCancelCause(ctx)
	t.starting.Store(&cancel)
	err := t.SSE.Start(startCtx)
	t.starting.Store(nil)
	if err != nil {
		if cause := context.Cause(startCtx); errors.Is(cause, awsauth.ErrAWSSigV4OriginMismatch) {
			return awsauth.ErrAWSSigV4OriginMismatch
		}
	}
	return awsauth.StripSignerRequestURL(err)
}

// connectionLost passes the stream's error on without a signer URL, failing a start in
// flight when the signer refused the advertised endpoint.
func (t *signedSSETransport) connectionLost(err error) {
	err = awsauth.StripSignerRequestURL(err)
	if errors.Is(err, awsauth.ErrAWSSigV4OriginMismatch) {
		if cancel := t.starting.Load(); cancel != nil {
			(*cancel)(awsauth.ErrAWSSigV4OriginMismatch)
		}
	}
	if handler := t.lost.Load(); handler != nil {
		(*handler)(err)
	}
}

// SendRequest posts request, reporting a signer error without its URL.
func (t *signedSSETransport) SendRequest(ctx context.Context, request transport.JSONRPCRequest) (*transport.JSONRPCResponse, error) {
	resp, err := t.SSE.SendRequest(ctx, request)
	return resp, awsauth.StripSignerRequestURL(err)
}

// SendNotification posts notification, reporting a signer error without its URL.
func (t *signedSSETransport) SendNotification(ctx context.Context, notification mcp.JSONRPCNotification) error {
	return awsauth.StripSignerRequestURL(t.SSE.SendNotification(ctx, notification))
}

// SetConnectionLostHandler hands handler the stream's errors without a signer URL.
func (t *signedSSETransport) SetConnectionLostHandler(handler func(error)) {
	if handler == nil {
		t.lost.Store(nil)
		return
	}
	t.lost.Store(&handler)
}

// signedStreamableHTTPTransport is an aws_sigv4 client's streamable HTTP transport; see
// signerSafeTransport.
type signedStreamableHTTPTransport struct{ *transport.StreamableHTTP }

// Start starts the transport, reporting a signer error without its URL.
func (t *signedStreamableHTTPTransport) Start(ctx context.Context) error {
	return awsauth.StripSignerRequestURL(t.StreamableHTTP.Start(ctx))
}

// SendRequest posts request, reporting a signer error without its URL.
func (t *signedStreamableHTTPTransport) SendRequest(ctx context.Context, request transport.JSONRPCRequest) (*transport.JSONRPCResponse, error) {
	resp, err := t.StreamableHTTP.SendRequest(ctx, request)
	return resp, awsauth.StripSignerRequestURL(err)
}

// SendNotification posts notification, reporting a signer error without its URL.
func (t *signedStreamableHTTPTransport) SendNotification(ctx context.Context, notification mcp.JSONRPCNotification) error {
	return awsauth.StripSignerRequestURL(t.StreamableHTTP.SendNotification(ctx, notification))
}

// buildUnsignedTLSHTTPClient is buildTLSHTTPClient without SigV4 signing.
func (m *MCPManager) buildUnsignedTLSHTTPClient(config *schemas.MCPClientConfig) (*http.Client, error) {
	return m.buildTLSHTTPClientWithProxy(config, network.DefaultProxyFunc(network.ClientPurposeAPI))
}

// buildTLSHTTPClientWithProxy is the seam behind buildTLSHTTPClient with the
// proxy selector injectable, so tests can stand in for HTTP(S)_PROXY.
func (m *MCPManager) buildTLSHTTPClientWithProxy(config *schemas.MCPClientConfig, proxy func(*http.Request) (*url.URL, error)) (*http.Client, error) {
	return m.buildTLSHTTPClientWithProxyAndResolver(config, proxy, net.DefaultResolver)
}

// buildTLSHTTPClientWithProxyAndResolver additionally injects the resolver the
// proxied-path destination check uses, so tests can route a name without DNS.
func (m *MCPManager) buildTLSHTTPClientWithProxyAndResolver(config *schemas.MCPClientConfig, proxy func(*http.Request) (*url.URL, error), resolver network.IPLookuper) (*http.Client, error) {
	baseTransport, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		baseTransport = &http.Transport{}
	}
	// TLS customization from MCPTLSConfig, applied to every transport built below.
	var tlsConfig *tls.Config
	if tlsCfg := config.TLSConfig; tlsCfg != nil {
		tlsConfig = &tls.Config{MinVersion: tls.VersionTLS12}
		if tlsCfg.InsecureSkipVerify {
			m.logger.Warn("MCP client: skipping TLS verification — do not use in production")
			tlsConfig.InsecureSkipVerify = true
		} else if tlsCfg.CACertPEM != nil {
			caPEM := tlsCfg.CACertPEM.GetValue()
			if caPEM != "" {
				rootCAs, err := x509.SystemCertPool()
				if err != nil {
					rootCAs = x509.NewCertPool()
				}
				if !rootCAs.AppendCertsFromPEM([]byte(caPEM)) {
					return nil, misconfiguredError{errors.New("failed to parse MCP CA certificate PEM")}
				}
				tlsConfig.RootCAs = rootCAs
			}
		}
	}
	newTransport := func(proxySelector func(*http.Request) (*url.URL, error), dial func(ctx context.Context, netw, addr string) (net.Conn, error)) *http.Transport {
		tr := baseTransport.Clone()
		tr.Proxy = proxySelector
		tr.DialContext = dial
		if tlsConfig != nil {
			tr.TLSClientConfig = tlsConfig
		}
		return tr
	}

	// Clone() preserves DefaultTransport's http.ProxyFromEnvironment, and it
	// must stay: a deployment with no direct egress (a corporate VPC, or a
	// pod behind an explicit HTTP_PROXY/HTTPS_PROXY) can only reach a public
	// MCP server through that proxy. Proxying does change what the dial-time
	// guard sees, though: http.Transport hands DialContext the proxy's
	// address, not the MCP destination. The destination policy for a proxied
	// request therefore runs in the selector wrapper (see mcpProxySelector),
	// and on the direct path (no proxy configured, or a NO_PROXY match) the
	// dialer sees the real target.
	if !config.RequirePublicTarget {
		return &http.Client{
			Transport:     newTransport(mcpProxySelector(proxy, false, resolver), network.PrivateNetworkDialContext(mcpDialTimeout)),
			CheckRedirect: mcpCheckRedirect,
		}, nil
	}
	// A RequirePublicTarget client needs two dial policies: the strict one for
	// its destinations and the private-network one for the proxy itself, which
	// is operator configuration and routinely sits on a private or loopback
	// address. Which policy applies is decided per request by whether a proxy
	// is selected for it, on two separate transports, so a direct request can
	// never inherit the proxy policy because its destination happens to be an
	// address a proxied request used before.
	return &http.Client{
		Transport: &network.ProxyAwareTransport{
			Proxy:    proxy,
			Direct:   newTransport(nil, network.SSRFSafeDialContext(mcpDialTimeout)),
			ViaProxy: newTransport(mcpProxySelector(proxy, true, resolver), network.PrivateNetworkDialContext(mcpDialTimeout)),
		},
		CheckRedirect: mcpCheckRedirect,
	}, nil
}

// mcpMaxRedirects bounds how many redirects an MCP HTTP client follows.
const mcpMaxRedirects = 5

// mcpCheckRedirect is the redirect policy of every MCP HTTP client. An MCP
// client is registered for one server, and the headers configured for it
// (API keys, per-user headers, OAuth tokens) are meant for that server only.
// Go's default policy follows a redirect to any host and keeps every header
// except Authorization and Cookie, so a redirect answered by the server would
// carry those headers, and on a 307/308 the request body, to wherever it
// points. This policy keeps a client on the origin it was registered for:
//
//   - a redirect to the same scheme, host and port is followed;
//   - an http to https upgrade on the same host is followed when both URLs use
//     their scheme's default port;
//   - anything else is not followed. The 3xx response is returned as is, so
//     the caller sees a normal non-success response instead of a transport error.
//
// An omitted port is the scheme's default, so "https://host" and
// "https://host:443" are the same origin. Hostnames are compared in ASCII
// lower case: URLs carry internationalized names in their ASCII form, and
// Unicode case folding would treat distinct names as equal.
//
// At most mcpMaxRedirects redirects are followed. via holds one entry per
// request already made, so the Nth redirect arrives with N entries.
func mcpCheckRedirect(req *http.Request, via []*http.Request) error {
	if len(via) == 0 {
		return nil
	}
	if len(via) > mcpMaxRedirects {
		return http.ErrUseLastResponse
	}
	origin, next := via[0].URL, req.URL
	originScheme, nextScheme := asciiLower(origin.Scheme), asciiLower(next.Scheme)
	if asciiLower(origin.Hostname()) != asciiLower(next.Hostname()) {
		return http.ErrUseLastResponse
	}
	originPort, nextPort := mcpEffectivePort(originScheme, origin.Port()), mcpEffectivePort(nextScheme, next.Port())
	if originScheme == nextScheme && originPort == nextPort {
		return nil
	}
	if originScheme == "http" && nextScheme == "https" && originPort == "80" && nextPort == "443" {
		return nil
	}
	return http.ErrUseLastResponse
}

// mcpEffectivePort returns port, or the default port of scheme when port is empty.
func mcpEffectivePort(scheme, port string) string {
	if port != "" {
		return port
	}
	switch scheme {
	case "http":
		return "80"
	case "https":
		return "443"
	}
	return ""
}

// asciiLower lower-cases the ASCII letters of s and leaves every other byte as it is.
func asciiLower(s string) string {
	for i := 0; i < len(s); i++ {
		if c := s[i]; c >= 'A' && c <= 'Z' {
			b := []byte(s)
			for j := i; j < len(b); j++ {
				if b[j] >= 'A' && b[j] <= 'Z' {
					b[j] += 'a' - 'A'
				}
			}
			return string(b)
		}
	}
	return s
}

// mcpProxySelector wraps an http.Transport Proxy selector so the dial-time
// destination policy still applies to a request that is routed through a
// proxy. A direct request is validated by the dialer, which sees the real
// target. A proxied request is validated here, through
// network.CheckProxiedDestination: an IP-literal host is checked as is and a
// hostname against what the local resolver answers. A hostname the local
// resolver cannot answer is handed to the proxy only for an unflagged client
// (the proxy resolves it on its own side in a proxy-only deployment); with
// requirePublicTarget set it is refused, since that client's target was
// chosen by a caller who passed no credential check and a name that stops
// resolving locally must not become a way to route a private resolution
// through the proxy unvetted. The proxy is operator configuration (process
// environment), not request input; the dialer still refuses a proxy that
// itself sits on a link-local or metadata address. With requirePublicTarget
// set the destination must be public, matching the strict dialer the same
// client uses on the direct path; otherwise the private-network policy
// applies. A nil selector is returned as nil so a transport without one is
// unchanged.
func mcpProxySelector(next func(*http.Request) (*url.URL, error), requirePublicTarget bool, resolver network.IPLookuper) func(*http.Request) (*url.URL, error) {
	if next == nil {
		return nil
	}
	return func(req *http.Request) (*url.URL, error) {
		proxyURL, err := next(req)
		if err != nil || proxyURL == nil {
			return proxyURL, err
		}
		ctx, cancel := context.WithTimeout(req.Context(), mcpDialTimeout)
		defer cancel()
		if err := network.CheckProxiedDestination(ctx, req.URL.Hostname(), requirePublicTarget, resolver); err != nil {
			return nil, err
		}
		return proxyURL, nil
	}
}

// createHTTPConnection creates an HTTP-based MCP client connection without holding locks.
// If overrides is non-nil and carries a populated ConnectionString or Headers, those values
// are used instead of resolving them from config. This is how plugin PreHook mutations flow
// into the transport.
//
// listenOn, when set, pins the client to that legacy revision and opens the standalone GET stream,
// which is where those revisions deliver notifications such as tools/list_changed.
func (m *MCPManager) createHTTPConnection(ctx context.Context, config *schemas.MCPClientConfig, overrides *schemas.BifrostMCPConnectRequest, listenOn string) (*client.Client, *schemas.MCPClientConnectionInfo, error) {
	if config.ConnectionString == nil {
		return nil, nil, fmt.Errorf("HTTP connection string is required")
	}

	// Resolve URL (override wins)
	url := config.ConnectionString.GetValue()
	if overrides != nil && overrides.ConnectionString != nil {
		url = *overrides.ConnectionString
	}

	// Resolve headers (override wins). The override path is used when the
	// connect-plugin gate has already supplied final headers (static + plugin
	// mutations + auth). The fallback path is for direct callers that bypass
	// the gate; it composes static config headers with credstore auth here.
	var headers map[string]string
	if overrides != nil && overrides.Headers != nil {
		headers = overrides.Headers
	} else {
		bfCtx := schemas.NewBifrostContext(ctx, schemas.NoDeadline)
		authHeaders, err := m.credStore.ConnectionHeaders(bfCtx, config)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to get HTTP headers: %w", err)
		}
		headers = utils.FlattenHeaders(utils.StaticConfigHeaders(config))
		for k, vals := range authHeaders {
			if len(vals) > 0 {
				headers[k] = vals[0]
			}
		}
	}

	// Create StreamableHTTP transport. The static headers above are baked onto the
	// transport once; per-request "extra" headers (BifrostContextKeyMCPExtraHeaders,
	// allowlisted by AllowedExtraHeaders) are injected per outgoing request via the
	// headerFunc, which runs for every method — including ping/list_tools, whose
	// request.Header the mcp-go client otherwise drops.
	opts := []transport.StreamableHTTPCOption{
		transport.WithHTTPHeaders(headers),
		transport.WithHTTPHeaderFunc(func(reqCtx context.Context) map[string]string {
			return utils.FlattenHeaders(utils.ExtractFilteredExtras(reqCtx, config))
		}),
	}
	httpClient, err := m.buildTLSHTTPClient(config)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to build TLS HTTP client: %w", err)
	}
	if httpClient != nil {
		opts = append(opts, transport.WithHTTPBasicClient(httpClient))
	}
	if listenOn != "" {
		opts = append(opts, transport.WithContinuousListening())
	}
	httpTransport, err := transport.NewStreamableHTTP(url, append(opts, signerSafeHTTPLogger(config)...)...)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create HTTP transport: %w", err)
	}
	connectionInfo := &schemas.MCPClientConnectionInfo{
		Type:          config.ConnectionType,
		ConnectionURL: &url,
	}
	if listenOn != "" {
		return client.NewClient(signerSafeTransport(config, httpTransport), manualInputRoundTrips, client.WithProtocolVersion(listenOn)), connectionInfo, nil
	}
	return client.NewClient(signerSafeTransport(config, httpTransport), manualInputRoundTrips), connectionInfo, nil
}

// createSTDIOConnection creates a STDIO-based MCP client connection without holding locks.
// If overrides is non-nil with a populated StdioCommand/StdioArgs, those replace the config values.
func (m *MCPManager) createSTDIOConnection(_ context.Context, config *schemas.MCPClientConfig, overrides *schemas.BifrostMCPConnectRequest) (*client.Client, *schemas.MCPClientConnectionInfo, error) {
	if config.StdioConfig == nil {
		return nil, nil, fmt.Errorf("stdio config is required")
	}

	// Resolve command and args (override wins)
	cmd := config.StdioConfig.Command
	args := config.StdioConfig.Args
	if overrides != nil {
		if overrides.StdioCommand != nil {
			cmd = *overrides.StdioCommand
		}
		if overrides.StdioArgs != nil {
			args = overrides.StdioArgs
		}
	}
	// Checked after the overrides, which a connection hook can set: mcp-go starts no process for an
	// empty command and leaves its stdout nil, which its reader goroutine then dereferences.
	if strings.TrimSpace(cmd) == "" {
		return nil, nil, fmt.Errorf("a stdio command is required for MCP client %s", config.Name)
	}

	cmdString := fmt.Sprintf("%s %s", cmd, strings.Join(args, " "))

	// Resolve references without changing the stored config. Bare names are
	// invalid in a Windows subprocess environment.
	envs := make([]string, 0, len(config.StdioConfig.Envs))
	for _, env := range config.StdioConfig.Envs {
		envName, _, hasInlineValue := strings.Cut(env, "=")
		if envName == "" {
			return nil, nil, misconfiguredError{fmt.Errorf("environment variable name is empty for MCP client %s", config.Name)}
		}
		if hasInlineValue {
			envs = append(envs, env)
			continue
		}
		value := os.Getenv(envName)
		if value == "" {
			return nil, nil, misconfiguredError{fmt.Errorf("environment variable %s is not set for MCP client %s", envName, config.Name)}
		}
		envs = append(envs, envName+"="+value)
	}

	// Create STDIO transport. On Windows a command resolving to a .cmd/.bat
	// shim is started through cmd.exe with an explicit command line, so its
	// arguments reach it as argument text and not as cmd.exe syntax;
	// cmdString keeps the configured form.
	execCmd, execArgs, cmdLine, err := resolveStdioExecCommand(runtime.GOOS, cmd, args, exec.LookPath)
	if err != nil {
		return nil, nil, misconfiguredError{fmt.Errorf("%w for MCP client %s", err, config.Name)}
	}
	var stdioTransport *transport.Stdio
	if cmdLine == "" {
		stdioTransport = transport.NewStdio(execCmd, envs, execArgs...)
	} else {
		stdioTransport = transport.NewStdioWithOptions(execCmd, envs, execArgs, transport.WithCommandFunc(
			func(ctx context.Context, command string, env []string, _ []string) (*exec.Cmd, error) {
				process := exec.CommandContext(ctx, command)
				process.Env = append(os.Environ(), env...)
				applyStdioCmdLine(process, cmdLine)
				return process, nil
			}))
	}

	// Prepare connection info
	connectionInfo := &schemas.MCPClientConnectionInfo{
		Type:               config.ConnectionType,
		StdioCommandString: &cmdString,
	}

	// Return nil for cmd since mark3labs/mcp-go manages the process internally
	return client.NewClient(stdioTransport, manualInputRoundTrips), connectionInfo, nil
}

// createSSEConnection creates a SSE-based MCP client connection without holding locks.
// Same override semantics as createHTTPConnection.
func (m *MCPManager) createSSEConnection(ctx context.Context, config *schemas.MCPClientConfig, overrides *schemas.BifrostMCPConnectRequest) (*client.Client, *schemas.MCPClientConnectionInfo, error) {
	if config.ConnectionString == nil {
		return nil, nil, fmt.Errorf("SSE connection string is required")
	}

	url := config.ConnectionString.GetValue()
	if overrides != nil && overrides.ConnectionString != nil {
		url = *overrides.ConnectionString
	}

	// Same composition rule as createHTTPConnection: override wins (gate-supplied
	// final headers); otherwise compose static + credstore auth.
	var headers map[string]string
	if overrides != nil && overrides.Headers != nil {
		headers = overrides.Headers
	} else {
		bfCtx := schemas.NewBifrostContext(ctx, schemas.NoDeadline)
		authHeaders, err := m.credStore.ConnectionHeaders(bfCtx, config)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to get HTTP headers: %w", err)
		}
		headers = utils.FlattenHeaders(utils.StaticConfigHeaders(config))
		for k, vals := range authHeaders {
			if len(vals) > 0 {
				headers[k] = vals[0]
			}
		}
	}

	// Per-request extra headers are injected via headerFunc; see createHTTPConnection.
	sseOpts := []transport.ClientOption{
		transport.WithHeaders(headers),
		transport.WithHeaderFunc(func(reqCtx context.Context) map[string]string {
			return utils.FlattenHeaders(utils.ExtractFilteredExtras(reqCtx, config))
		}),
	}
	sseHTTPClient, err := m.buildTLSHTTPClient(config)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to build TLS HTTP client: %w", err)
	}
	if sseHTTPClient != nil {
		sseOpts = append(sseOpts, transport.WithHTTPClient(sseHTTPClient))
	}
	sseTransport, err := transport.NewSSE(url, append(sseOpts, signerSafeSSELogger(config)...)...)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create SSE transport: %w", err)
	}

	connectionInfo := &schemas.MCPClientConnectionInfo{
		Type:          config.ConnectionType,
		ConnectionURL: &url,
	}
	return client.NewClient(signerSafeTransport(config, sseTransport)), connectionInfo, nil
}

// createInProcessConnection creates an in-process MCP client connection without holding locks.
// This allows direct connection to an MCP server running in the same process, providing
// the lowest latency and highest performance for tool execution.
func (m *MCPManager) createInProcessConnection(_ context.Context, config *schemas.MCPClientConfig) (*client.Client, *schemas.MCPClientConnectionInfo, error) {
	if config.InProcessServer == nil {
		return nil, nil, misconfiguredError{errors.New("InProcess connection requires a server instance")}
	}

	// Create in-process client directly connected to the provided server
	inProcessClient, err := client.NewInProcessClientWithOptions(config.InProcessServer, manualInputRoundTrips)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create in-process client: %w", err)
	}

	// Prepare connection info
	connectionInfo := &schemas.MCPClientConnectionInfo{
		Type: config.ConnectionType,
	}

	return inProcessClient, connectionInfo, nil
}

// createOpenAPIConnection synthesizes the in-process MCP server for an openapi
// client and wraps it in an in-process mcp-go client, exactly as
// createInProcessConnection does for a caller-supplied server.
//
// The server is rebuilt from config on every connect and never stored on the
// config: that keeps boot (config.json or DB), reconnect, refresh-tools and a
// spec replacement on one code path, and means nothing non-serializable has to
// survive a restart. Core owns what reaches the upstream — the TLS/proxy/
// public-target-guarded HTTP client and the header resolver — and hands both
// to the factory, so the parser package never learns about credentials or
// SSRF policy.
//
// staticHeaders are the config's static headers as PreMCPConnectionHook left
// them on the connect request, the same base HTTP and SSE dial with.
func (m *MCPManager) createOpenAPIConnection(ctx context.Context, config *schemas.MCPClientConfig, staticHeaders map[string]string) (*client.Client, *schemas.MCPClientConnectionInfo, error) {
	if config.OpenAPIConfig == nil {
		return nil, nil, fmt.Errorf("%w: openapi connection requires openapi_config", schemas.ErrMCPOpenAPIConfigInvalid)
	}
	factory := m.getInProcessServerFactory()
	if factory == nil {
		return nil, nil, fmt.Errorf("%w: openapi connection type requires MCPConfig.InProcessServerFactory (the HTTP transport registers framework/openapimcp.Factory; Go SDK callers set it on MCPConfig)", schemas.ErrMCPOpenAPIConfigInvalid)
	}
	httpClient, err := m.buildTLSHTTPClient(config)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to build HTTP client for OpenAPI upstream: %w", err)
	}
	// The spec URL is not the upstream API, so a signing client fetches it unsigned.
	specClient := httpClient
	if config.AuthType == schemas.MCPAuthTypeAWSSigV4 {
		if specClient, err = m.buildUnsignedTLSHTTPClient(config); err != nil {
			return nil, nil, fmt.Errorf("failed to build HTTP client for the OpenAPI spec: %w", err)
		}
	}
	srv, err := factory(ctx, config, schemas.InProcessServerDeps{
		HTTPClient:     httpClient,
		SpecHTTPClient: specClient,
		Headers:        m.openAPIHeaderResolver(config, staticHeaders),
		Logger:         m.logger,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("failed to synthesize MCP server from OpenAPI spec: %w", err)
	}
	if srv == nil {
		return nil, nil, fmt.Errorf("%w: in-process server factory returned no server", schemas.ErrMCPOpenAPIConfigInvalid)
	}
	inProcessClient, err := client.NewInProcessClientWithOptions(srv, manualInputRoundTrips)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to create in-process client: %w", err)
	}
	connectionInfo := &schemas.MCPClientConnectionInfo{Type: config.ConnectionType}
	if base := config.OpenAPIConfig.BaseURL; base != nil && strings.TrimSpace(*base) != "" {
		u := strings.TrimSpace(*base)
		connectionInfo.ConnectionURL = &u
	}
	return inProcessClient, connectionInfo, nil
}

// openAPIHeaderResolver returns the per-call header function handed to an
// openapi client's synthesized server. It layers, in order: the static headers
// (the config's, minus Authorization and per-user keys as every transport does,
// after any PreMCPConnectionHook adjustment), the credential-store headers for the client's auth type (bearer for
// headers auth, the caller's values for per_user_headers), and the caller's
// allow-listed per-request extras. The call context arrives through mcp-go's
// in-process transport wrapped in a timeout and a per-request WithValue, so
// the originating BifrostContext is recovered through it rather than by
// wrapping a new one per call.
func (m *MCPManager) openAPIHeaderResolver(config *schemas.MCPClientConfig, staticHeaders map[string]string) func(ctx context.Context) (http.Header, error) {
	return func(ctx context.Context) (http.Header, error) {
		headers := make(http.Header, len(staticHeaders))
		for k, v := range staticHeaders {
			headers[http.CanonicalHeaderKey(k)] = []string{v}
		}
		bfCtx, ok := schemas.BifrostContextFromContext(ctx)
		if !ok {
			// No request context (connect-time probes, tests): static headers
			// plus whatever a shared credential resolves to without a caller.
			bfCtx = schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
		}
		authHeaders, err := m.credStore.ConnectionHeaders(bfCtx, config)
		if err != nil {
			return nil, err
		}
		for k, vals := range authHeaders {
			if len(vals) > 0 {
				headers[http.CanonicalHeaderKey(k)] = append([]string(nil), vals...)
			}
		}
		if ctx != nil {
			for k, vals := range utils.ExtractFilteredExtras(ctx, config) {
				headers[http.CanonicalHeaderKey(k)] = append([]string(nil), vals...)
			}
		}
		return headers, nil
	}
}

// ============================================================================
// LOCAL MCP SERVER AND CLIENT MANAGEMENT
// ============================================================================

// setupLocalHost initializes the local MCP server and client if not already running.
// This creates a STDIO-based server for local tool hosting and a corresponding client.
// This is called automatically when tools are registered or when the server is needed.
//
// Returns:
//   - error: Any setup error
func (m *MCPManager) setupLocalHost() error {
	// First check: fast path if already initialized
	m.mu.Lock()
	if m.server != nil && m.serverRunning {
		m.mu.Unlock()
		return nil
	}
	m.mu.Unlock()

	// Create server and client into local variables (outside lock to avoid
	// holding lock during object creation, even though it's lightweight)
	server, err := m.createLocalMCPServer()
	if err != nil {
		return fmt.Errorf("failed to create local MCP server: %w", err)
	}

	client, err := m.createLocalMCPClient()
	if err != nil {
		return fmt.Errorf("failed to create local MCP client: %w", err)
	}

	// Second check and assignment: hold lock for atomic check-and-set
	m.mu.Lock()
	// Double-check: another goroutine might have initialized while we were creating
	if m.server != nil && m.serverRunning {
		m.mu.Unlock()
		return nil
	}

	// Assign server and client atomically while holding the lock
	m.server = server
	m.clientMap[BifrostMCPClientKey] = client
	m.mu.Unlock()

	// Start the server and initialize client connection
	// (startLocalMCPServer already locks internally)
	return m.startLocalMCPServer()
}

// createLocalMCPServer creates a new local MCP server instance with STDIO transport.
// This server will host tools registered via RegisterTool function.
//
// Returns:
//   - *server.MCPServer: Configured MCP server instance
//   - error: Any creation error
func (m *MCPManager) createLocalMCPServer() (*server.MCPServer, error) {
	// Create MCP server
	mcpServer := server.NewMCPServer(
		"Bifrost-MCP-Server",
		"1.0.0",
		server.WithToolCapabilities(true),
	)

	return mcpServer, nil
}

// createLocalMCPClient creates a placeholder client entry for the local MCP server.
// The actual in-process client connection will be established in startLocalMCPServer.
//
// Returns:
//   - *schemas.MCPClientState: Placeholder client for local server
//   - error: Any creation error
func (m *MCPManager) createLocalMCPClient() (*clientConn, error) {
	// Don't create the actual client connection here - it will be created
	// after the server is ready using NewInProcessClient
	return &clientConn{
		Name:   internalClientConfig.Name,
		dialed: internalClientConfig,
		ConnectionInfo: &schemas.MCPClientConnectionInfo{
			Type: schemas.MCPConnectionTypeInProcess, // Accurate: in-process (in-memory) transport
		},
	}, nil
}

// startLocalMCPServer creates an in-process connection between the local server and client.
//
// Returns:
//   - error: Any startup error
func (m *MCPManager) startLocalMCPServer() error {
	m.mu.Lock()
	defer m.mu.Unlock()

	// Check if server is already running
	if m.server != nil && m.serverRunning {
		return nil
	}

	if m.server == nil {
		return fmt.Errorf("server not initialized")
	}

	// Create in-process client directly connected to the server
	inProcessClient, err := client.NewInProcessClient(m.server)
	if err != nil {
		return fmt.Errorf("failed to create in-process MCP client: %w", err)
	}

	// Update the client connection
	clientEntry, ok := m.clientMap[BifrostMCPClientKey]
	if !ok {
		return fmt.Errorf("bifrost client not found")
	}
	clientEntry.Conn = inProcessClient

	// Initialize the in-process client
	ctx, cancel := context.WithTimeout(m.ctx, MCPClientConnectionEstablishTimeout)
	defer cancel()

	// Create proper initialize request with correct structure
	initRequest := mcp.InitializeRequest{
		Params: mcp.InitializeParams{
			ProtocolVersion: mcp.LATEST_PROTOCOL_VERSION,
			Capabilities:    bifrostClientCapabilities,
			ClientInfo: mcp.Implementation{
				Name:    BifrostMCPClientName,
				Version: BifrostMCPVersion,
			},
		},
	}

	_, err = initializeClient(ctx, inProcessClient, initRequest, "")
	if err != nil {
		return fmt.Errorf("failed to initialize MCP client: %w", err)
	}

	// Mark server as running
	m.serverRunning = true

	return nil
}

// unmatchedToolSelections lists the entries of an explicit tool selection
// that name no tool the client now exposes. An OpenAPI rebuild can change
// tool names (they are shortened to fit beside the client name), and the
// selection is not rewritten for a Go SDK caller.
func unmatchedToolSelections(selected schemas.WhiteList, toolMap map[string]schemas.ChatTool, clientName string) []string {
	var unmatched []string
	for _, name := range selected {
		if name == "*" {
			return nil
		}
		if _, ok := toolMap[clientName+"-"+name]; !ok {
			unmatched = append(unmatched, name)
		}
	}
	return unmatched
}
