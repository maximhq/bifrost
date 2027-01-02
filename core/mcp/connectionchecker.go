package mcp

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/maximhq/bifrost/core/schemas"
)

const (
	// DefaultConnectionCheckInterval is the steady-state cadence once a
	// client is Healthy — a discovery-freshness concern (keep the tool list
	// current), not a failure-detection one.
	DefaultConnectionCheckInterval = 10 * time.Minute
	// UnstableConnectionCheckInterval is the tight cadence used while a
	// client is Unstable. Recovery detection depends entirely on this tick
	// now — there's no faster opportunistic path via real tool-call traffic
	// anymore (see prepareToolExecution / exec.go) — so it has to be fast.
	// Not load-bearing for correctness (nothing gates on Unstable), just for
	// how quickly the state reflects reality; the UI surfaces "next check in
	// Xs" so a stale-looking badge during this window reads as "nothing to
	// do, self-resolving" rather than confusing.
	UnstableConnectionCheckInterval = 10 * time.Second
	// ConnectionCheckTimeout bounds each individual ping/list_tools attempt.
	ConnectionCheckTimeout = 5 * time.Second
)

// ClientConnectionChecker is the single periodic mechanism behind a client's
// Healthy/Unstable/NeedsReauth state — it replaces the old separate
// ClientHealthMonitor (liveness ping, consecutive-failure counting) and
// ClientToolSyncer (discovery refresh) with one ticker doing both jobs.
//
// It is Bifrost's SOLE authority over these state transitions. Nothing else
// — a live tool call succeeding or failing — ever touches State; see
// exec.go's prepareToolExecution, which gates only on NeedsReauth and lets
// Unstable clients keep serving calls normally.
//
// Three check shapes depending on what the client currently looks like:
//   - Live connection (Conn != nil, sticky clients): ping (if supported) +
//     list_tools over it. One call now serves both liveness-check and
//     tool-discovery-refresh duty. A failure here also triggers a
//     background reconnect (ReconnectClient already dedupes concurrent
//     attempts per client via its own exclusive-op guard) — the reconnect's
//     own outcome, once it lands, supersedes whatever this tick marked.
//   - No connection, but a shared/sticky auth type (Conn == nil, not
//     per-call): attempt a reconnect directly. connectToMCPClient already
//     sets Healthy/Unstable/NeedsReauth itself on success/failure — this
//     branch doesn't need its own state-setting logic.
//   - Per-call auth types (RequiresPerCallConnection == true): no
//     persistent connection ever exists to ping or reconnect. list_tools
//     only, via an ephemeral connect-discover-close cycle
//     (performAdminToolDiscovery) — Bifrost's own check, not derived from
//     real caller traffic.
//
// Interval is adaptive (DefaultConnectionCheckInterval once Healthy,
// UnstableConnectionCheckInterval while Unstable), using a Timer rather
// than a Ticker so it can be reset to a different duration each cycle.
type ClientConnectionChecker struct {
	manager         *MCPManager
	clientID        string
	healthyInterval time.Duration
	timeout         time.Duration
	logger          schemas.Logger
	// isPingAvailable is read by every live check and replaced by an
	// is_ping_available edit, so it is atomic rather than guarded by mu.
	isPingAvailable atomic.Bool

	mu        sync.Mutex
	timer     *time.Timer
	ctx       context.Context
	cancel    context.CancelFunc
	isRunning bool
	// stopped is set by Stop and never cleared: a Stop that lands before Start
	// takes c.mu leaves the checker stopped rather than started behind the
	// registry's back.
	stopped bool
	// onSteadyCadence records whether the armed timer was set with the
	// steady-state cadence (healthyInterval) rather than the tight Unstable
	// one, so a runtime healthyInterval change knows whether to re-arm it.
	onSteadyCadence bool
	kick            chan struct{} // Kick's request for a check now; one slot, so a burst queues a single check
}

// NewClientConnectionChecker creates a new connection checker for a client.
// healthyInterval is the steady-state (post-recovery) cadence — typically
// ResolveToolSyncInterval's result; pass 0 to use
// DefaultConnectionCheckInterval.
func NewClientConnectionChecker(
	manager *MCPManager,
	clientID string,
	healthyInterval time.Duration,
	isPingAvailable bool,
	logger schemas.Logger,
) *ClientConnectionChecker {
	if healthyInterval <= 0 {
		healthyInterval = DefaultConnectionCheckInterval
	}
	if logger == nil {
		logger = defaultLogger
	}
	c := &ClientConnectionChecker{
		manager:         manager,
		clientID:        clientID,
		healthyInterval: healthyInterval,
		timeout:         ConnectionCheckTimeout,
		logger:          logger,
		kick:            make(chan struct{}, 1),
	}
	c.isPingAvailable.Store(isPingAvailable)
	return c
}

// SetPingAvailable replaces whether the live check pings before listing
// tools, for an is_ping_available edit. The next check uses it.
func (c *ClientConnectionChecker) SetPingAvailable(available bool) {
	c.isPingAvailable.Store(available)
}

// Start begins the periodic check in a background goroutine. First tick
// fires after healthyInterval if the client is currently Healthy (just
// connected, no reason to re-check immediately) — but after the tight
// UnstableConnectionCheckInterval if it's anything else (e.g. the boot-time
// and EnableClient failure-fallback paths both start a checker for a client
// they've just parked in Unstable specifically to recover it automatically;
// waiting a full healthyInterval — potentially 10 minutes — before the
// first recovery attempt would defeat that).
func (c *ClientConnectionChecker) Start() {
	// Read the client before taking c.mu: RemoveClient and DisableClient hold
	// MCPManager.mu while StopChecking waits for c.mu, so waiting for
	// MCPManager.mu while holding c.mu would deadlock against them.
	c.manager.mu.RLock()
	clientState, exists := c.manager.clientMap[c.clientID]
	var onSteady bool
	var name string
	if exists {
		onSteady = clientState.State == schemas.MCPConnectionStateHealthy
		name = clientState.Name
	}
	c.manager.mu.RUnlock()

	c.mu.Lock()
	defer c.mu.Unlock()

	if c.isRunning || c.stopped {
		return
	}
	if c.manager.ctx.Err() != nil {
		return
	}
	if !exists {
		c.logger.Error("%s Connection checker failed to start for client %s, client not found in manager", MCPLogPrefix, c.clientID)
		return
	}

	firstInterval := c.healthyInterval
	if !onSteady {
		firstInterval = UnstableConnectionCheckInterval
	}

	c.isRunning = true
	c.ctx, c.cancel = context.WithCancel(c.manager.ctx)
	c.timer = time.NewTimer(firstInterval)
	c.onSteadyCadence = onSteady

	go c.checkLoop()
	c.logger.Debug("%s Connection checker started for client %s", MCPLogPrefix, name)
}

// Stop stops the periodic check.
func (c *ClientConnectionChecker) Stop() {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.stopped = true
	if !c.isRunning {
		return
	}
	c.isRunning = false
	if c.timer != nil {
		c.timer.Stop()
	}
	if c.cancel != nil {
		c.cancel()
	}
	c.logger.Debug("%s Connection checker stopped for client %s", MCPLogPrefix, c.clientID)
}

// SetHealthyInterval replaces the steady-state cadence at runtime (a global or
// per-client tool sync interval edit). If the armed timer is currently on the
// healthy cadence it is re-armed with the new interval from now; a timer on
// the tight Unstable cadence is left alone so recovery detection is not
// delayed, and the next successful check picks the new value up by itself. A
// non-positive interval means "no override" and falls back to
// DefaultConnectionCheckInterval, mirroring NewClientConnectionChecker.
func (c *ClientConnectionChecker) SetHealthyInterval(interval time.Duration) {
	if interval <= 0 {
		interval = DefaultConnectionCheckInterval
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	previous := c.healthyInterval
	c.healthyInterval = interval
	if previous == interval || !c.isRunning || c.timer == nil {
		return
	}
	if c.onSteadyCadence {
		// Safe even if the timer already fired and a check is in flight: a
		// receive after Reset never observes a stale value, and checkLoop
		// re-arms from the updated healthyInterval once the check returns.
		c.timer.Reset(interval)
	}
	c.logger.Debug("%s Connection checker for client %s re-timed from %s to %s", MCPLogPrefix, c.clientID, previous, interval)
}

// steadyInterval returns healthyInterval under the checker's lock. The field
// is mutable at runtime via SetHealthyInterval, so the check path must not
// read it unlocked.
func (c *ClientConnectionChecker) steadyInterval() time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.healthyInterval
}

func (c *ClientConnectionChecker) checkLoop() {
	for {
		select {
		case <-c.ctx.Done():
			return
		case <-c.kick:
			// The scheduled check is replaced, not added to; re-armed below as after a tick.
			c.mu.Lock()
			c.timer.Stop()
			c.mu.Unlock()
			c.runCheck()
		case <-c.timer.C:
			c.runCheck()
		}
	}
}

// Hasten moves a timer armed on the steady cadence onto the unstable one, for a
// client something other than this checker just marked unstable: a failed
// reconnect, or a dropped SSE stream. The next check otherwise waited out the
// full steady interval, the tool sync interval, with the client showing a
// failure nothing was checking. A timer already on the unstable cadence is
// left alone.
func (c *ClientConnectionChecker) Hasten() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.isRunning || c.timer == nil || !c.onSteadyCadence {
		return
	}
	c.timer.Reset(UnstableConnectionCheckInterval)
	c.onSteadyCadence = false
}

// Kick asks for a check now, ahead of the timer. Kicks that arrive while one is pending collapse
// into it, and a kick during a running check queues exactly one more.
func (c *ClientConnectionChecker) Kick() {
	select {
	case c.kick <- struct{}{}:
	default:
	}
}

// runCheck performs one check and re-arms the timer from its result.
func (c *ClientConnectionChecker) runCheck() {
	next, onSteady := c.performCheck()
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.isRunning {
		return
	}
	if onSteady {
		// Re-read rather than trusting the value the check started with: a
		// SetHealthyInterval that landed while the check was in flight must win.
		next = c.healthyInterval
	}
	c.timer.Reset(next)
	c.onSteadyCadence = onSteady
}

// performCheck runs one check cycle and returns the interval the next one
// should fire after, plus whether that interval is the steady-state cadence
// (as opposed to the tight Unstable one).
func (c *ClientConnectionChecker) performCheck() (time.Duration, bool) {
	steady := c.steadyInterval()
	c.manager.mu.RLock()
	clientState, exists := c.manager.clientMap[c.clientID]
	var isDisabled, needsReauth, pendingVerification bool
	var conn *client.Client
	var config *schemas.MCPClientConfig
	var connGeneration uint64
	if exists && clientState != nil {
		conn = clientState.Conn
		isDisabled = clientState.State == schemas.MCPConnectionStateDisabled
		needsReauth = clientState.State == schemas.MCPConnectionStateNeedsReauth
		pendingVerification = clientState.State == schemas.MCPConnectionStatePendingVerification
		config = c.manager.config(c.clientID)
		connGeneration = clientState.ConnGeneration
	}
	c.manager.mu.RUnlock()

	if !exists {
		c.Stop()
		return steady, true
	}
	if isDisabled {
		// Health monitoring is already stopped for disabled clients
		// elsewhere (DisableClient) — this is just a sanity check.
		c.Stop()
		return steady, true
	}
	if needsReauth || pendingVerification {
		// Stay quiet: the credential is confirmed permanently dead (typed
		// classification, see connectToMCPClient), so a check here would
		// just rediscover what's already known and burn a reconnect
		// attempt for nothing. Keep the timer alive at the relaxed
		// interval so a stalled reauthorize eventually gets picked up by
		// something, but do no work — only an explicit reauthorize (or a
		// direct UpdateClientCredentials success) moves this out.
		//
		// pending_verification is the same shape for the opposite reason:
		// the one-time admin flow has not run yet, so there is no credential
		// to check with at all. A check could only fail, and replace an
		// actionable "an admin must authorize this" (which the UI surfaces
		// as a Verify CTA) with a generic Unstable.
		return steady, true
	}
	if config == nil {
		return steady, true
	}

	clientName := config.Name

	switch {
	case conn != nil:
		// A connection above the cap (its renegotiation failed) keeps serving but is not healthy, and is
		// retried until a connection within the cap replaces it.
		if maxVersion := c.manager.maxProtocolVersionFor(config); maxVersion != "" && conn.ProtocolVersion() > maxVersion {
			c.recordFailure(clientName, schemas.MCPConnectionFailureStageConnect,
				fmt.Errorf("negotiated protocol version %s, newer than this client's max protocol version %s", conn.ProtocolVersion(), maxVersion), connGeneration)
			c.reconnectAfterFailedCheck(clientName, connGeneration)
			return UnstableConnectionCheckInterval, false
		}
		// A protocol version change whose reconnect failed: the old connection serves meanwhile.
		if _, pending := c.manager.pendingRenegotiation.Load(c.clientID); pending {
			c.recordFailure(clientName, schemas.MCPConnectionFailureStageConnect,
				fmt.Errorf("negotiated protocol version %s; reconnecting for the changed max protocol version", conn.ProtocolVersion()), connGeneration)
			c.reconnectAfterFailedCheck(clientName, connGeneration)
			return UnstableConnectionCheckInterval, false
		}
		if c.checkLiveConnection(conn, clientName, connGeneration) {
			return steady, true
		}
		// The connection that just failed is still installed on the entry, so
		// this is the only place that can repair it: every later tick would
		// otherwise re-probe the same dead session, and the Conn == nil
		// branch below is unreachable while a connection is installed.
		c.reconnectAfterFailedCheck(clientName, connGeneration)
		return UnstableConnectionCheckInterval, false
	case c.manager.credStore.RequiresPerCallConnection(config):
		if c.checkPerCall(config, connGeneration) {
			return steady, true
		}
		return UnstableConnectionCheckInterval, false
	default:
		// Sticky client with no live connection (e.g. still Unstable from a
		// prior failed connect). connectToMCPClient sets Healthy/Unstable/
		// NeedsReauth itself on this attempt's outcome — nothing further to
		// do here. "Already in progress" (another trigger, e.g. the
		// reactive per-request path, beat this tick to it) is expected and
		// fine to ignore; whichever attempt finishes is authoritative.
		go func() {
			if err := c.manager.reconnectFromChecker(c.clientID); err != nil {
				c.logger.Debug("%s Connection checker's reconnect attempt for %s did not complete: %v", MCPLogPrefix, clientName, err)
			}
		}()
		return UnstableConnectionCheckInterval, false
	}
}

// reconnectAfterFailedCheck starts the background reconnect a failed live
// check owes, under the same staleness guard setState and writeBackTools
// apply: a check that began before a reconnect swapped in a fresh connection
// can only have proved the replaced one dead, and must not tear down its
// successor. Disabled and NeedsReauth are authoritative here for the same
// reason setState refuses to overwrite them, and are checked separately from
// the generation because neither DisableClient nor CloseAndMarkNeedsReauth
// bumps ConnGeneration when it clears the connection.
//
// "Already in progress" (another trigger, e.g. the reactive per-request path,
// beat this tick to it) is expected and fine to ignore: ReconnectClient
// dedupes concurrent attempts per client through its own exclusive-op guard,
// and whichever attempt finishes is authoritative.
func (c *ClientConnectionChecker) reconnectAfterFailedCheck(clientName string, connGeneration uint64) {
	c.manager.mu.RLock()
	clientState, exists := c.manager.clientMap[c.clientID]
	stale := !exists ||
		clientState.ConnGeneration != connGeneration ||
		clientState.State == schemas.MCPConnectionStateDisabled ||
		clientState.State == schemas.MCPConnectionStateNeedsReauth
	c.manager.mu.RUnlock()
	if stale {
		c.logger.Debug("%s Skipping reconnect for %s: the connection was replaced during the check, or the client is no longer reconnectable", MCPLogPrefix, clientName)
		return
	}
	go func() {
		if err := c.manager.reconnectFromChecker(c.clientID); err != nil {
			c.logger.Debug("%s Connection checker's reconnect attempt for %s did not complete: %v", MCPLogPrefix, clientName, err)
		}
	}()
}

// checkLiveConnection runs ping (if supported) + list_tools over an
// existing shared connection — one call now serving both liveness-check and
// tool-discovery-refresh duty. Reports whether the check succeeded; the
// caller maps that onto the next cadence.
//
// ExecuteWithRetry is given context.Background() as its outer ctx, not a
// short-lived one — mirrors connectToMCPClient's own retry usage (its outer
// ctx is the long-lived m.ctx; the short per-attempt deadline is built fresh
// inside the retry closure for each individual attempt). A single shared
// c.timeout-bounded ctx wrapping the whole retry sequence would cut
// ProbeRetryConfig's own backoff (up to ~3.5s already, before any attempt's
// own wall-clock time) off before it ever got to retry — defeating the
// entire point of adding retry coverage here.
func (c *ClientConnectionChecker) checkLiveConnection(conn *client.Client, clientName string, connGeneration uint64) bool {
	// 2026-07-28 removed ping; list_tools below is the liveness check there.
	if c.isPingAvailable.Load() && !mcp.IsModernProtocol(conn.ProtocolVersion()) {
		pingErr := ExecuteWithRetry(context.Background(), func() error {
			attemptCtx, cancel := context.WithTimeout(context.Background(), c.timeout)
			defer cancel()
			return c.manager.runPingWithHooks(c.markAsCheck(attemptCtx), conn, clientName)
		}, ProbeRetryConfig, c.logger)
		if pingErr != nil {
			c.recordFailure(clientName, schemas.MCPConnectionFailureStagePing, pingErr, connGeneration)
			return false
		}
	}

	var newTools map[string]schemas.ChatTool
	listErr := ExecuteWithRetry(context.Background(), func() error {
		attemptCtx, cancel := context.WithTimeout(context.Background(), c.timeout)
		defer cancel()
		var err error
		// One tools/list per probe attempt: ProbeRetryConfig owns the retries
		// here. Without this, the list's own connect-grade retry schedule ran
		// inside every probe attempt, each bounded only by c.timeout.
		newTools, err = c.manager.runListToolsWithHooks(c.markAsCheck(withSingleListAttempt(attemptCtx)), conn, clientName)
		return err
	}, ProbeRetryConfig, c.logger)
	if listErr != nil {
		c.recordFailure(clientName, schemas.MCPConnectionFailureStageListTools, listErr, connGeneration)
		return false
	}

	discovery := &schemas.MCPDiscovery{Tools: newTools}
	caps := conn.GetServerCapabilities()
	listErr = c.manager.listResourcesAndPrompts(c.markAsCheck(context.Background()), c.timeout, conn, clientName, caps, discovery, c.manager.installedDiscoveryByID(c.clientID))
	// Without tools, list_tools above never reached the server; its resources and prompts lists did.
	if listErr != nil && caps.Tools == nil {
		c.recordFailure(clientName, schemas.MCPConnectionFailureStageListTools, listErr, connGeneration)
		return false
	}
	c.manager.writeBackDiscovery(c.clientID, connGeneration, discovery, false)
	c.recordSuccess(clientName, connGeneration)
	return true
}

// checkPerCall runs the per-call/ephemeral discovery cycle for auth types
// with no persistent connection to ping or reconnect. Same
// per-attempt-timeout reasoning as checkLiveConnection above.
func (c *ClientConnectionChecker) checkPerCall(config *schemas.MCPClientConfig, connGeneration uint64) bool {
	var discovery *schemas.MCPDiscovery
	err := ExecuteWithRetry(context.Background(), func() error {
		attemptCtx, cancel := context.WithTimeout(context.Background(), c.timeout)
		defer cancel()
		var innerErr error
		discovery, innerErr = c.manager.performAdminToolDiscovery(withSingleListAttempt(attemptCtx), config, c.timeout)
		return innerErr
	}, ProbeRetryConfig, c.logger)
	if err != nil {
		c.recordFailure(config.Name, schemas.MCPConnectionFailureStageToolDiscovery, err, connGeneration)
		return false
	}

	c.manager.writeBackDiscovery(c.clientID, connGeneration, discovery, true)
	c.recordSuccess(config.Name, connGeneration)
	return true
}

// markAsCheck wraps ctx as a BifrostContext with the health-check marker set,
// so plugins/hooks can distinguish these internal checks from
// caller-initiated requests (runListToolsWithHooks/runPingWithHooks wrap
// this further into their own gate context internally).
func (c *ClientConnectionChecker) markAsCheck(ctx context.Context) *schemas.BifrostContext {
	bfCtx := schemas.NewBifrostContext(ctx, schemas.NoDeadline)
	bfCtx.SetValue(schemas.BifrostContextKeyMCPHealthCheckRequest, true)
	return bfCtx
}

// recordFailure marks the client Unstable — a single transient-classified
// failure is enough, no consecutive-failure counter: the retry-with-backoff
// each check already went through (ProbeRetryConfig) is what absorbs an
// ordinary blip before it ever reaches here. The stage and error are kept on
// the client as its MCPConnectionFailure, refreshed on every failed tick so
// the record always describes the most recent attempt. connGeneration is the
// value captured at the start of this check (see performCheck) — see
// setState for why it must be threaded through even though this write,
// unlike writeBackTools, isn't about the connection itself.
//
// Logged at Debug, not Warn: while a client is Unstable this runs every
// UnstableConnectionCheckInterval for the whole outage, and the reason is
// already surfaced once, at the transition, by setState's Info line and
// durably by the record itself.
func (c *ClientConnectionChecker) recordFailure(clientName string, stage schemas.MCPConnectionFailureStage, err error, connGeneration uint64) {
	c.logger.Debug("%s Connection check (%s) failed for %s: %v", MCPLogPrefix, stage, clientName, err)
	c.setState(schemas.MCPConnectionStateUnstable, connGeneration, stage, err)
}

// recordSuccess marks the client Healthy and clears its failure record. A
// single success is enough to recover — asymmetric on purpose: slow and
// deliberate into Unstable (respecting the retry budget), instant back out
// of it once a check actually proves the connection is fine again.
func (c *ClientConnectionChecker) recordSuccess(clientName string, connGeneration uint64) {
	c.setState(schemas.MCPConnectionStateHealthy, connGeneration, "", nil)
}

// setState is the guarded writer every transition in this file funnels
// through — Disabled, NeedsReauth and PendingVerification are authoritative
// and never silently overwritten by a check result racing against a
// DisableClient call, a credential already confirmed dead, or a client parked
// awaiting its one-time admin verification.
//
// connGeneration is dropped if it no longer matches the client's current
// ConnGeneration, mirroring writeBackTools' own guard: StopChecking does not
// cancel an in-flight check, so a check started just before a
// stickiness-transition (which bumps ConnGeneration when it closes the
// persistent connection) can still complete afterward. Without this guard
// its state write would land on an entry that has since moved on — e.g.
// marking Unstable a client that just became per-call and has no connection
// left to be unstable about. The same holds for a client without a
// connection whose credentials or discovery were replaced during the check:
// the check describes the credentials it started with.
//
// stage and err describe the failure behind a non-Healthy state and are
// recorded on the client under the same guards as the state itself, on every
// accepted write rather than only on a transition, so a long outage keeps a
// current "last attempt" timestamp. A Healthy write clears the record. Both
// are ignored for a Healthy state.
func (c *ClientConnectionChecker) setState(state schemas.MCPConnectionState, connGeneration uint64, stage schemas.MCPConnectionFailureStage, err error) {
	c.manager.mu.Lock()
	clientState, exists := c.manager.clientMap[c.clientID]
	if !exists {
		c.manager.mu.Unlock()
		return
	}
	if clientState.ConnGeneration != connGeneration {
		c.manager.mu.Unlock()
		c.logger.Debug("%s Skipping state write for %s: the connection or the client's credentials were replaced during the check", MCPLogPrefix, c.clientID)
		return
	}
	if clientState.State == schemas.MCPConnectionStateDisabled ||
		clientState.State == schemas.MCPConnectionStateNeedsReauth ||
		clientState.State == schemas.MCPConnectionStatePendingVerification {
		c.manager.mu.Unlock()
		return
	}
	oldState := clientState.State
	stateChanged := oldState != state
	name := clientState.Name
	var recorded *schemas.MCPConnectionFailure
	if state == schemas.MCPConnectionStateHealthy {
		markClientHealthy(clientState)
	} else {
		clientState.State = state
		if err != nil {
			recordClientFailure(clientState, stage, err)
			recorded = clientState.LastFailure
		}
	}
	cb := c.manager.stateChangeCallback
	c.manager.mu.Unlock()

	if stateChanged {
		if recorded != nil {
			c.logger.Info("%s Client %s connection state changed to: %s (%s failed: %s)", MCPLogPrefix, name, state, recorded.Stage, recorded.Message)
		} else {
			c.logger.Info("%s Client %s connection state changed to: %s", MCPLogPrefix, name, state)
		}
		// Fired outside the lock — a registered callback is caller-supplied
		// and may do arbitrary work (including I/O), which must never run
		// while holding m.mu.
		if cb != nil {
			cb(c.clientID, name, oldState, state)
		}
	}
}

// ConnectionCheckerManager manages one ClientConnectionChecker per client —
// replaces the old separate HealthMonitorManager + ToolSyncManager.
type ConnectionCheckerManager struct {
	checkers       map[string]*ClientConnectionChecker
	globalInterval time.Duration
	mu             sync.RWMutex
	// retimeMu serializes a global interval change (the store plus the
	// re-timing sweep that follows it) against per-client re-timing, so a
	// per-client edit racing a global edit can never apply a stale global.
	retimeMu sync.Mutex
}

// NewConnectionCheckerManager creates a new connection checker manager.
// globalInterval is the fallback steady-state interval when a client has no
// per-client override — see ResolveToolSyncInterval.
func NewConnectionCheckerManager(globalInterval time.Duration) *ConnectionCheckerManager {
	if globalInterval <= 0 {
		globalInterval = DefaultConnectionCheckInterval
	}
	return &ConnectionCheckerManager{
		checkers:       make(map[string]*ClientConnectionChecker),
		globalInterval: globalInterval,
	}
}

// GetGlobalInterval returns the global steady-state check interval.
func (m *ConnectionCheckerManager) GetGlobalInterval() time.Duration {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.globalInterval
}

// SetGlobalInterval replaces the stored global steady-state interval. It
// does not re-time anything; use ApplyGlobalInterval for a runtime change so
// the checkers that follow the global move with it. A non-positive interval
// restores the built-in default, as at construction.
func (m *ConnectionCheckerManager) SetGlobalInterval(interval time.Duration) {
	if interval <= 0 {
		interval = DefaultConnectionCheckInterval
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.globalInterval = interval
}

// ClientIntervalSource pairs a client ID with the config its steady-state
// cadence resolves from: ApplyGlobalInterval's input.
type ClientIntervalSource struct {
	ID     string
	Config *schemas.MCPClientConfig
}

// ApplyGlobalInterval replaces the global steady-state interval and re-times
// every listed client against it, atomically with respect to ApplyClientConfig.
// Clients with an explicit per-client override resolve to the same cadence
// as before, so their checker's no-op check leaves them untouched.
func (m *ConnectionCheckerManager) ApplyGlobalInterval(interval time.Duration, clients []ClientIntervalSource) {
	m.retimeMu.Lock()
	defer m.retimeMu.Unlock()
	m.SetGlobalInterval(interval)
	global := m.GetGlobalInterval()
	for _, c := range clients {
		m.updateInterval(c.ID, ResolveToolSyncInterval(c.Config, global))
	}
}

// ApplyClientConfig re-applies the settings a running checker took from the
// client's config when it was built: its steady-state cadence, resolved
// against the current global and serialized against ApplyGlobalInterval, and
// whether its live check pings first. A no-op for a client with no checker
// registered (disabled, or never started).
func (m *ConnectionCheckerManager) ApplyClientConfig(clientID string, config *schemas.MCPClientConfig) {
	m.retimeMu.Lock()
	defer m.retimeMu.Unlock()
	m.updateInterval(clientID, ResolveToolSyncInterval(config, m.GetGlobalInterval()))
	m.mu.RLock()
	checker, ok := m.checkers[clientID]
	m.mu.RUnlock()
	if ok {
		checker.SetPingAvailable(config.IsPingAvailable == nil || *config.IsPingAvailable)
	}
}

func (m *ConnectionCheckerManager) updateInterval(clientID string, interval time.Duration) {
	m.mu.RLock()
	checker, ok := m.checkers[clientID]
	m.mu.RUnlock()
	if ok {
		checker.SetHealthyInterval(interval)
	}
}

// StartChecking starts checking a specific client, stopping any pre-existing
// checker for the same client first — no leaked duplicate timers.
//
// checker.Start() runs after m.mu is released, not under it: Start acquires
// MCPManager.mu.RLock internally, and DisableClient/removeClientUnsafe hold
// MCPManager.mu while calling StopChecking (which needs m.mu here) — nesting
// m.mu -> MCPManager.mu on this path while those hold the opposite order is a
// lock-order inversion that can deadlock the two goroutines against each
// other. Registering the checker before releasing the lock still prevents a
// concurrent StartChecking/StopChecking for the same client from racing the
// registry itself; only the (already lock-free) Start() call moves outside.
func (m *ConnectionCheckerManager) StartChecking(checker *ClientConnectionChecker) {
	m.mu.Lock()
	if checker.manager.ctx.Err() != nil {
		m.mu.Unlock()
		return
	}
	if existing, ok := m.checkers[checker.clientID]; ok {
		existing.Stop()
	}
	m.checkers[checker.clientID] = checker
	m.mu.Unlock()

	checker.Start()
}

// Hasten moves clientID's running checker onto the unstable cadence (see
// ClientConnectionChecker.Hasten). A client without a running checker is left alone.
func (m *ConnectionCheckerManager) Hasten(clientID string) {
	m.mu.RLock()
	checker, ok := m.checkers[clientID]
	m.mu.RUnlock()
	if ok {
		checker.Hasten()
	}
}

// Kick asks clientID's checker for a check now. A client without a running checker is left alone.
func (m *ConnectionCheckerManager) Kick(clientID string) {
	m.mu.RLock()
	checker, ok := m.checkers[clientID]
	m.mu.RUnlock()
	if ok {
		checker.Kick()
	}
}

// StopChecking stops checking a specific client.
func (m *ConnectionCheckerManager) StopChecking(clientID string) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if checker, ok := m.checkers[clientID]; ok {
		checker.Stop()
		delete(m.checkers, clientID)
	}
}

// StopAll stops every checker.
func (m *ConnectionCheckerManager) StopAll() {
	m.mu.Lock()
	defer m.mu.Unlock()

	for _, checker := range m.checkers {
		checker.Stop()
	}
	m.checkers = make(map[string]*ClientConnectionChecker)
}

// ResolveToolSyncInterval determines the effective steady-state check
// interval for a client (the discovery-freshness cadence used once
// Healthy — UnstableConnectionCheckInterval always applies while Unstable
// regardless of this).
// Priority: per-client override > global setting > default.
//
// Per-client semantics:
//   - Positive value (at least one second): use this interval
//   - Zero: use the global setting
//
// Negative values are rejected at every HTTP, store, and config-file write
// path; core's own AddClient/UpdateClient (embedded callers) and any legacy
// stored value treat a negative like zero, since periodic checking cannot be
// disabled: the same ticker also drives liveness.
func ResolveToolSyncInterval(clientConfig *schemas.MCPClientConfig, globalInterval time.Duration) time.Duration {
	// Sub-second overrides cannot exist through any write path (the store
	// keeps whole seconds); a stray one, such as a bare integer from a config
	// file (nanoseconds) reaching an embedded caller, follows the global
	// rather than spinning the checker.
	if clientConfig.ToolSyncInterval >= time.Second {
		return clientConfig.ToolSyncInterval
	}
	if globalInterval > 0 {
		return globalInterval
	}
	return DefaultConnectionCheckInterval
}
