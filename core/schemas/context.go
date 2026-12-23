package schemas

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

var NoDeadline time.Time

// reservedKeys is a set (not a slice) so the per-write guard is O(1) instead of a
// linear interface-equality scan; the guard runs on every restricted write, per
// chunk on streams. Keyed by BifrostContextKey (not any) so isReservedKey can
// assert the type before indexing: SetValue/ClearValue/GetAndSetValue accept any,
// and indexing a map with a non-comparable key (slice, map, func) would panic.
var reservedKeys = map[BifrostContextKey]struct{}{
	BifrostContextKeyStreamUsageProvisional:  {},
	BifrostContextKeyProcessingRegion:        {},
	BifrostContextKeyVirtualKey:              {},
	BifrostContextKeyAPIKeyName:              {},
	BifrostContextKeyAPIKeyID:                {},
	BifrostContextKeyDirectKey:               {},
	BifrostContextKeyRequestID:               {},
	BifrostContextKeyFallbackRequestID:       {},
	BifrostContextKeyBillingNonce:            {},
	BifrostContextKeySelectedKeyID:           {},
	BifrostContextKeySelectedKeyName:         {},
	BifrostContextKeyNumberOfRetries:         {},
	BifrostContextKeyFallbackIndex:           {},
	BifrostContextKeySkipKeySelection:        {},
	BifrostContextKeyPassthroughHeaders:      {},
	BifrostContextKeySkipBudgetAndRateLimits: {},
	BifrostContextKeyUsageNotCharged:         {},
	BifrostContextKeySkipProviderCheck:       {},
	BifrostContextKeySkipModelCheck:          {},
	BifrostContextKeyAdmitUngrantedUser:      {},
	BifrostContextKeyURLPath:                 {},
	BifrostContextKeyDeferTraceCompletion:    {},
	BifrostContextKeyAttemptTrail:            {},
	BifrostContextKeyThinkingDropBlockRetry:  {},
	BifrostContextKeyThinkingDropBlockNoop:   {},
	BifrostContextKeySafeguardsSent:          {},
	BifrostContextKeyStreamGated:             {},
	BifrostContextKeyStreamAttemptAbort:      {},
	BifrostContextKeyStreamCommitWatch:       {},
	BifrostContextKeyMCPHealthCheckRequest:   {},
	BifrostContextKeyMCPCallerCapabilities:   {},
	BifrostContextKeyMCPInputResumption:      {},
	BifrostContextKeyMCPRoundTripID:          {},
	BifrostContextKeyMCPProgressReporter:     {},
	BifrostContextKeyMCPRequestedToolName:    {},
	BifrostContextKeyMCPToolUIResourceURI:    {},
	BifrostContextKeyMCPToolAppOnly:          {},
	BifrostContextKeyMCPGatewayClient:        {},
	BifrostContextKeyMCPToolListing:          {},
	BifrostContextKeyMCPUnattendedExecution:  {},
	BifrostContextKeyInjectedToolsExecuted:   {},
	BifrostContextKeyUpstreamLatency:         {},
	BifrostContextKeyStreamOverhead:          {},
	BifrostContextKeyRoutingInfo:             {},
	BifrostContextKeyRequestedProvider:       {},
	BifrostContextKeyRequestedModel:          {},
	BifrostContextKeyProviderProxyConfig:     {},
	BifrostContextKeyMCPInboundBearer:        {},
	BifrostContextKeyOpencodeSession:         {},
	BifrostContextKeyAuthCredential:          {},
	BifrostContextKeyMCPAgentServedRoute:     {},
	BifrostContextKeyMCPInstructionsText:     {},
	BifrostContextKeyClientIP:                {},

	BifrostContextKeyPassthroughModelListFilter: {},
}

// isReservedKey reports whether key is a reserved context key whose writes are
// blocked while blockRestrictedWrites is set. Non-BifrostContextKey keys (which
// may be non-comparable) are never reserved and must not reach the map index.
func isReservedKey(key any) bool {
	contextKey, ok := key.(BifrostContextKey)
	if !ok {
		return false
	}
	_, ok = reservedKeys[contextKey]
	return ok
}

// pluginLogStore holds plugin log entries accumulated during request processing.
// It is shared between the root BifrostContext and all scoped contexts derived from it.
// Uses a flat slice (not map) to minimize heap allocations.
//
// A store belongs to one request context for its whole life: it is made on that context's first
// plugin scope and dropped for the GC after the drain, never pooled. So no plugin scope, however
// late it logs, can write into a store another request reads, and no goroutine can touch a store
// after it was handed to someone else. Once drained, a store takes no more entries; a scope that
// still holds it moves to its request's current store (see Log).
type pluginLogStore struct {
	mu      sync.Mutex
	logs    []PluginLogEntry // made on the first entry
	drained bool             // taken off its request context by DrainPluginLogs
}

// BifrostContext is a custom context.Context implementation that tracks user-set values.
// It supports deadlines, can be derived from other contexts, and provides layered
// value inheritance when derived from another BifrostContext.
type BifrostContext struct {
	parent                context.Context
	deadline              time.Time
	done                  chan struct{}
	doneOnce              sync.Once
	hasDeadline           bool // after doneOnce: fills its 4-byte tail, keeping the struct in the 224-byte size class
	err                   error
	clientDisconnectProbe func() bool // HTTP transport only, guarded by errMu and released on cancellation
	errMu                 sync.RWMutex
	userValues            map[any]any
	realtimeTurnKeys      map[any]struct{} // opt-in keys copied from HTTP setup into a realtime or Live session
	trustedValues         map[any]any      // read only by a holder of the key; see SetTrustedValue
	valuesMu              sync.RWMutex
	blockRestrictedWrites atomic.Bool
	grant                 atomic.Pointer[Grant]        // what the request has been granted; installed by the transport, root contexts only
	forward               atomic.Pointer[forwardState] // provider-level header forwarding state; see forwardheaders.go

	// Plugin scoping fields
	pluginScope   *string                        // Non-nil when this is a scoped plugin context
	pluginLogs    atomic.Pointer[pluginLogStore] // Shared log store; lazily initialized on root, shared by scoped contexts
	valueDelegate *BifrostContext                // For scoped contexts: delegate Value/SetValue to this root context
	scopeSpanID   string                         // For scoped contexts: parent span for spans the plugin starts, read in place of the root's
}

// NewBifrostContext creates a new BifrostContext with the given parent context and deadline.
// If the deadline is zero, no deadline is set on this context (though the parent may have one).
// The context will be cancelled when the deadline expires or when the parent context is cancelled.
func NewBifrostContext(parent context.Context, deadline time.Time) *BifrostContext {
	if parent == nil {
		parent = context.Background()
	}
	// Unwrap pooled scoped BifrostContexts to their delegate root. A scoped
	// context (from WithPluginScope) is reset and returned to a sync.Pool when
	// ReleasePluginScope is called, which can happen before a derived context's
	// watchCancellation goroutine has finished observing parent.Deadline()/Done().
	// Pointing the derived parent at the long-lived root avoids that race.
	// A context derived from a delivery scope (ForDelivery) keeps that delivery's forward state, so
	// a request a provider derives for the same delivery (a poll, a voice listing) carries the same
	// selection. The state is immutable and shared, so this copies one pointer.
	var carried *forwardState
	for {
		bc, ok := parent.(*BifrostContext)
		if !ok || bc.valueDelegate == nil {
			break
		}
		if carried == nil && bc.isDeliveryScope() {
			carried = bc.forward.Load()
		}
		parent = bc.valueDelegate
	}
	ctx := &BifrostContext{
		parent:                parent,
		deadline:              deadline,
		hasDeadline:           !deadline.IsZero(),
		done:                  make(chan struct{}),
		blockRestrictedWrites: atomic.Bool{},
	}
	ctx.blockRestrictedWrites.Store(false)
	if carried != nil {
		ctx.forward.Store(carried)
	}
	// Only start goroutine if there's something to watch:
	// - If we have a deadline, we need the timer
	// - If parent can be cancelled (Done() != nil) AND is not a non-cancelling context
	// - If parent has a deadline, we need a timer (parent may not properly cancel via Done())
	_, parentHasDeadline := parent.Deadline()
	parentCanCancel := parent.Done() != nil && !isNonCancellingContext(parent)
	if ctx.hasDeadline || parentCanCancel || parentHasDeadline {
		go ctx.watchCancellation()
	}
	return ctx
}

// NewBifrostContextWithValue creates a new BifrostContext with the given value set.
func NewBifrostContextWithValue(parent context.Context, deadline time.Time, key any, value any) *BifrostContext {
	ctx := NewBifrostContext(parent, deadline)
	ctx.SetValue(key, value)
	return ctx
}

// NewBifrostContextWithTimeout creates a new BifrostContext with a timeout duration.
// This is a convenience wrapper around NewBifrostContext.
// Returns the context and a cancel function that should be called to release resources.
func NewBifrostContextWithTimeout(parent context.Context, timeout time.Duration) (*BifrostContext, context.CancelFunc) {
	ctx := NewBifrostContext(parent, time.Now().Add(timeout))
	return ctx, func() { ctx.Cancel() }
}

// NewBifrostContextWithCancel creates a new BifrostContext with a cancel function.
// This is a convenience wrapper around NewBifrostContext.
// Returns the context and a cancel function that should be called to release resources.
func NewBifrostContextWithCancel(parent context.Context) (*BifrostContext, context.CancelFunc) {
	ctx := NewBifrostContext(parent, NoDeadline)
	return ctx, func() { ctx.Cancel() }
}

// WithValue returns a new context with the given value set.
func (bc *BifrostContext) WithValue(key any, value any) *BifrostContext {
	bc.SetValue(key, value)
	return bc
}

// Root returns the underlying root BifrostContext. For root contexts this is
// the receiver itself; for plugin-scoped contexts it is the underlying root
// that scoped Value/SetValue calls delegate to.
//
// PLUGIN AUTHORS: capture Root() synchronously inside Pre/PostLLMHook (or
// any other hook) when you need to write to the context from a goroutine
// that outlives the hook. The plugin-scoped *BifrostContext passed into your
// hook is reclaimed by an internal sync.Pool the moment the hook returns —
// any later SetValue/Value call on it lands in detached storage that nobody
// downstream can read (and can leak into a future pool reuse). The root,
// in contrast, lives for the entire request, so a pointer captured here is
// safe to use for the lifetime of the request even after your hook returns.
//
// Example:
//
//	func (p *Plugin) PreLLMHook(ctx *schemas.BifrostContext, req ...) (...) {
//	    rootCtx := ctx.Root() // capture before the scope is released
//	    go func() {
//	        // ... long-running work that produces stream chunks ...
//	        rootCtx.SetValue(schemas.BifrostContextKeyStreamEndIndicator, true)
//	    }()
//	    return req, &schemas.LLMPluginShortCircuit{Stream: ch}, nil
//	}
func (bc *BifrostContext) Root() *BifrostContext {
	// Unwrap the full delegation chain. A scoped context can in principle be
	// derived from another scoped context (e.g. nested plugin scopes), and
	// stopping at the first valueDelegate would return an intermediate pooled
	// scope — which loses the async-safety guarantee as soon as that
	// intermediate scope is released.
	for bc != nil && bc.valueDelegate != nil {
		bc = bc.valueDelegate
	}
	return bc
}

// SetGrant installs what this request has been granted, so that Grant hands it out for the life of
// the request. Whoever builds the request context installs it, because core declares the shape of
// a Grant and never constructs one. Installing nothing is refused, and reported.
func (bc *BifrostContext) SetGrant(g Grant) bool {
	if bc == nil || g == nil {
		return false
	}
	bc.Root().grant.Store(&g)
	return true
}

// Grant returns what this request has been granted: who it is made by, what it may reach, and what
// pays for it. There is one per request, reached from every context of that request: a
// plugin-scoped context answers with its root's, and a context derived from another request's
// context shares that request's. Nil when nothing was installed on this request or any it derives
// from, which is what a request nothing governs sees.
//
// It is handed out as installed, with no guard on writes. A plugin that needs to change what a
// request is attributed to, may reach, or answers to does so through the same sections everything
// else reads, and a deployment that wants a section left alone says so in the plugin order it
// chooses.
func (bc *BifrostContext) Grant() Grant {
	if bc == nil {
		return nil
	}
	root := bc.Root()
	if g := root.grant.Load(); g != nil {
		return *g
	}
	ancestor := root.inheritedGrant()
	if ancestor == nil {
		return nil
	}
	// Remembered here so the next read does not walk the chain again. Shared, not copied: a
	// request and the contexts derived from it are one request, with one answer.
	root.grant.CompareAndSwap(nil, &ancestor)
	if g := root.grant.Load(); g != nil {
		return *g
	}
	return nil
}

// bifrostContextSelfKey is a private sentinel Value answers with the BifrostContext itself.
// inheritedGrant reads it to find the nearest BifrostContext ancestor through a foreign wrapper -
// a library between the transport and this code inserting its own context.WithValue, for
// instance, as mcp-go's HandleMessage does on every request it dispatches to a registered tool.
// Value delegates through any wrapper per the context.Context contract; a type assertion on the
// concrete parent does not, so the direct walk below falls back to this when the immediate parent
// is not itself a *BifrostContext.
type bifrostContextSelfKey struct{}

// BifrostContextFromContext returns the nearest *BifrostContext reachable from ctx: ctx itself,
// or the one a foreign wrapper (context.WithTimeout, mcp-go's per-request WithValue, ...) was
// derived from. ok is false when no BifrostContext is in the chain. Callers that only need to
// read request values (identity, extra headers) use this instead of wrapping ctx in a fresh
// BifrostContext, which would start a cancellation watcher per call.
func BifrostContextFromContext(ctx context.Context) (*BifrostContext, bool) {
	if ctx == nil {
		return nil, false
	}
	if bc, ok := ctx.(*BifrostContext); ok {
		return bc, true
	}
	bc, ok := ctx.Value(bifrostContextSelfKey{}).(*BifrostContext)
	return bc, ok && bc != nil
}

// inheritedGrant finds the grant of the nearest ancestor request context that has one. A
// BifrostContext parent is walked directly; a foreign parent is asked for one via Value before
// giving up, since a foreign context with nothing to offer still answers nil for that key the
// same as for any other.
func (bc *BifrostContext) inheritedGrant() Grant {
	parent := bc.parent
	for parent != nil {
		ancestor, ok := parent.(*BifrostContext)
		if !ok {
			ancestor, ok = parent.Value(bifrostContextSelfKey{}).(*BifrostContext)
			if !ok {
				return nil
			}
		}
		ancestor = ancestor.Root()
		if g := ancestor.grant.Load(); g != nil {
			return *g
		}
		parent = ancestor.parent
	}
	return nil
}

// BlockRestrictedWrites returns true if restricted writes are blocked.
// On a delivery scope it acts on the context the delivery was made from; a plugin scope sets
// only its own flag.
func (bc *BifrostContext) BlockRestrictedWrites() {
	bc.standIn().blockRestrictedWrites.Store(true)
}

// UnblockRestrictedWrites unblocks restricted writes, on the same context BlockRestrictedWrites
// acts on, so a plugin scope can never end its request context's block.
func (bc *BifrostContext) UnblockRestrictedWrites() {
	bc.standIn().blockRestrictedWrites.Store(false)
}

// standIn returns the context bc acts for: the context a delivery scope was made from, or bc
// itself for every other context, plugin scopes included. Every method a delivery scope delegates
// (other than its own forward state) goes through here, so a delivery behaves exactly as the
// context it was made from did before delivery scopes existed.
func (bc *BifrostContext) standIn() *BifrostContext {
	for bc.isDeliveryScope() {
		bc = bc.valueDelegate
	}
	return bc
}

// Cancel cancels the context, closing the Done channel and setting the error to context.Canceled.
func (bc *BifrostContext) Cancel() {
	bc.cancel(context.Canceled)
}

// watchCancellation monitors for deadline expiration and parent cancellation.
func (bc *BifrostContext) watchCancellation() {
	var timer <-chan time.Time

	// Use effective deadline (considers both own and parent deadlines)
	// This handles cases where parent has a deadline but doesn't properly
	// cancel via Done() (e.g., fasthttp.RequestCtx)
	if effectiveDeadline, hasDeadline := bc.Deadline(); hasDeadline {
		duration := time.Until(effectiveDeadline)
		if duration <= 0 {
			// Deadline already passed
			bc.cancel(context.DeadlineExceeded)
			return
		}
		t := time.NewTimer(duration)
		defer t.Stop()
		timer = t.C
	}

	// Don't watch parent.Done() for contexts known to never close it
	// (e.g., fasthttp.RequestCtx pools contexts and never cancels them)
	if isNonCancellingContext(bc.parent) {
		select {
		case <-timer:
			bc.cancel(context.DeadlineExceeded)
		case <-bc.done:
			// Already cancelled
		}
		return
	}

	select {
	case <-bc.parent.Done():
		bc.cancel(bc.parent.Err())
	case <-timer:
		bc.cancel(context.DeadlineExceeded)
	case <-bc.done:
		// Already cancelled
	}
}

// cancel closes the done channel and sets the error.
// A scoped context (plugin or delivery scope) shares its root's done channel, so it cancels the
// root: closing that channel under the scope's own once would leave Err nil and let the root
// close it a second time, a panic.
func (bc *BifrostContext) cancel(err error) {
	if bc.valueDelegate != nil {
		bc.Root().cancel(err)
		return
	}
	bc.doneOnce.Do(func() {
		bc.errMu.Lock()
		bc.err = err
		bc.clientDisconnectProbe = nil
		bc.errMu.Unlock()
		close(bc.done)
	})
}

// Deadline returns the deadline for this context.
// For scoped contexts, delegates to the root context.
// If both this context and the parent have deadlines, the earlier one is returned.
func (bc *BifrostContext) Deadline() (time.Time, bool) {
	if bc.valueDelegate != nil {
		return bc.valueDelegate.Deadline()
	}
	parentDeadline, parentHasDeadline := bc.parent.Deadline()

	if !bc.hasDeadline && !parentHasDeadline {
		return time.Time{}, false
	}

	if !bc.hasDeadline {
		return parentDeadline, true
	}

	if !parentHasDeadline {
		return bc.deadline, true
	}

	// Both have deadlines, return the earlier one
	if bc.deadline.Before(parentDeadline) {
		return bc.deadline, true
	}
	return parentDeadline, true
}

// Done returns a channel that is closed when the context is cancelled.
func (bc *BifrostContext) Done() <-chan struct{} {
	return bc.done
}

// Err returns the error explaining why the context was cancelled.
// For scoped contexts, delegates to the root context.
// Returns nil if the context has not been cancelled.
func (bc *BifrostContext) Err() error {
	if bc.valueDelegate != nil {
		return bc.valueDelegate.Err()
	}
	bc.errMu.RLock()
	err := bc.err
	bc.errMu.RUnlock()
	// The watcher goroutine records a parent cancel asynchronously; read the parent
	// directly so a cancel is visible on the next call, as with context.WithCancel.
	if err == nil && bc.parent != nil && !isNonCancellingContext(bc.parent) {
		if perr := bc.parent.Err(); perr != nil {
			bc.cancel(perr)
			return perr
		}
	}
	return err
}

// Value returns the value associated with the key.
// For scoped contexts, delegates to the root context via valueDelegate.
// Otherwise checks the internal userValues map, then delegates to the parent context.
func (bc *BifrostContext) Value(key any) any {
	if bc.valueDelegate != nil {
		// A delivery scope answers for itself, so a standard context wrapped around it still
		// reaches its forward selection; grant lookups go through Root and are unaffected.
		if _, ok := key.(bifrostContextSelfKey); ok && bc.isDeliveryScope() {
			return bc
		}
		if bc.scopeSpanID != "" && key == BifrostContextKeySpanID {
			return bc.scopeSpanID
		}
		return bc.valueDelegate.Value(key)
	}
	// A scoped context never reaches this line - it returned via its delegate above - so bc is
	// already the root here. See bifrostContextSelfKey and inheritedGrant.
	if _, ok := key.(bifrostContextSelfKey); ok {
		return bc
	}
	bc.valuesMu.RLock()
	if val, ok := bc.userValues[key]; ok {
		bc.valuesMu.RUnlock()
		return val
	}
	bc.valuesMu.RUnlock()

	if bc.parent == nil {
		return nil
	}

	// Never read through to a pooled *fasthttp.RequestCtx parent — it's recycled once the handler returns.
	if isNonCancellingContext(bc.parent) {
		return nil
	}

	return bc.parent.Value(key)
}

// AuthMode derives the per-user OAuth lookup mode from current context state.
// Priority: UserID > VirtualKey > session. Call this at token-lookup time, not
// in middleware — the governance plugin can inject UserID (via VK→owner
// resolution) after middleware runs, and the mode must reflect that.
//
// Returns MCPAuthModeNone when no identity column is populated (no user, no
// VK, no session header), so callers that branch on the returned mode alone
// cannot mistake an unauthenticated request for a session-mode caller.
//
// VK check uses BifrostContextKeyGovernanceVirtualKeyID (the resolved VK row
// ID) rather than BifrostContextKeyVirtualKey (the raw header value) because
// vk-mode token rows are keyed by the resolved VK ID.
func (bc *BifrostContext) MCPAuthMode() MCPAuthMode {
	if userID, ok := bc.Value(BifrostContextKeyUserID).(string); ok && userID != "" {
		return MCPAuthModeUser
	}
	if vkID, ok := bc.Value(BifrostContextKeyGovernanceVirtualKeyID).(string); ok && vkID != "" {
		return MCPAuthModeVK
	}
	if sid, ok := bc.Value(BifrostContextKeyMCPSessionID).(string); ok && sid != "" {
		return MCPAuthModeSession
	}
	return MCPAuthModeNone
}

// MCPIdentity returns the identity string to key per-user MCP credential
// state by, for the given mode. Mirrors the exact priority MCPAuthMode()
// uses to derive mode in the first place — call MCPAuthMode() first, then
// pass its result here to read back the single context value that produced
// it (user ID for MCPAuthModeUser, the resolved VK row ID for MCPAuthModeVK,
// the raw session ID for MCPAuthModeSession).
//
// Used by every resolver that keys persisted state by (mode, identity,
// mcp_client) — currently per-user OAuth and per-user headers — and by the
// OAuth2Provider implementation for the same per-identity lookups. Returns
// "" when the value backing mode isn't populated (e.g. mode is
// MCPAuthModeNone, or context state changed between the two calls);
// callers that require an identity to proceed treat that as "no usable
// identity" and fall through to their own error path.
func (bc *BifrostContext) MCPIdentity(mode MCPAuthMode) string {
	switch mode {
	case MCPAuthModeUser:
		if v, _ := bc.Value(BifrostContextKeyUserID).(string); v != "" {
			return v
		}
	case MCPAuthModeVK:
		if v, _ := bc.Value(BifrostContextKeyGovernanceVirtualKeyID).(string); v != "" {
			return v
		}
	case MCPAuthModeSession:
		if v, _ := bc.Value(BifrostContextKeyMCPSessionID).(string); v != "" {
			return v
		}
	}
	return ""
}

// SetValue sets a value in the internal userValues map.
// For scoped contexts, delegates to the root context via valueDelegate.
// This is thread-safe and can be called concurrently.
func (bc *BifrostContext) SetValue(key, value any) {
	if bc.valueDelegate != nil {
		bc.valueDelegate.SetValue(key, value)
		return
	}
	// Check if the key is a reserved key
	if bc.blockRestrictedWrites.Load() && isReservedKey(key) {
		// we silently drop writes for these reserved keys
		return
	}
	bc.valuesMu.Lock()
	defer bc.valuesMu.Unlock()
	if bc.userValues == nil {
		bc.userValues = make(map[any]any, 16)
	}
	bc.userValues[key] = value
}

// SetValueForRealtimeTurns sets a value and opts its key into the HTTP-to-session
// snapshot for native realtime turns and Live billing units. Use small immutable
// metadata under a plugin-owned key. Values are shallow-copied and retained for
// the connection's lifetime; do not store credentials or request-owned resources.
// Like SetValue, this is thread-safe and respects restricted writes. Later writes
// or clears to the key are reflected in the snapshot taken at session setup.
func (bc *BifrostContext) SetValueForRealtimeTurns(key, value any) {
	if bc.valueDelegate != nil {
		bc.valueDelegate.SetValueForRealtimeTurns(key, value)
		return
	}
	if bc.blockRestrictedWrites.Load() && isReservedKey(key) {
		return
	}
	bc.valuesMu.Lock()
	defer bc.valuesMu.Unlock()
	if bc.userValues == nil {
		bc.userValues = make(map[any]any, 16)
	}
	bc.userValues[key] = value
	if bc.realtimeTurnKeys == nil {
		bc.realtimeTurnKeys = make(map[any]struct{})
	}
	bc.realtimeTurnKeys[key] = struct{}{}
}

// GetRealtimeTurnValues returns an independent, shallow snapshot of explicitly
// opted-in values, including BifrostContext ancestors. An empty snapshot is nil.
// Scoped plugin contexts delegate to their root. Mutating the returned map does
// not change the context, but referenced values remain the plugin's responsibility.
func (bc *BifrostContext) GetRealtimeTurnValues() map[any]any {
	if bc.valueDelegate != nil {
		return bc.valueDelegate.GetRealtimeTurnValues()
	}
	var result map[any]any
	if !isNonCancellingContext(bc.parent) {
		if parent, ok := BifrostContextFromContext(bc.parent); ok {
			result = parent.GetRealtimeTurnValues()
			// Wrappers can override opted-in values without exposing the parent type.
			for key := range result {
				result[key] = bc.parent.Value(key)
			}
		}
	}
	bc.valuesMu.RLock()
	defer bc.valuesMu.RUnlock()
	if result == nil && len(bc.realtimeTurnKeys) > 0 {
		result = make(map[any]any, len(bc.realtimeTurnKeys))
	}
	for key := range bc.realtimeTurnKeys {
		result[key] = bc.userValues[key]
	}
	// Child values, including explicit clears, override inherited opted-in keys.
	for key := range result {
		if value, ok := bc.userValues[key]; ok {
			result[key] = value
		}
	}
	return result
}

// setReservedValue writes a Bifrost-owned reserved key, bypassing the
// blockRestrictedWrites check that gates the public SetValue path. It mirrors
// SetValue's valueDelegate recursion so writes from scoped plugin contexts
// reach the root. Internal use only — exposing this would defeat reservedKeys.
func (bc *BifrostContext) setReservedValue(key, value any) {
	if bc.valueDelegate != nil {
		bc.valueDelegate.setReservedValue(key, value)
		return
	}
	bc.valuesMu.Lock()
	defer bc.valuesMu.Unlock()
	if bc.userValues == nil {
		bc.userValues = make(map[any]any, 16)
	}
	bc.userValues[key] = value
}

// getOrStoreReservedValue loads key if it is already set, otherwise calls
// supplier and stores its result. Like setReservedValue it bypasses
// blockRestrictedWrites, so it stays unexported and is reached only through
// narrowly named helpers such as GetOrStoreOpencodeSession.
//
// The supplier runs outside the lock, because suppliers read the context and
// valuesMu is not reentrant. Two first callers racing on an empty key may
// therefore both run it, but only the first result is stored and every caller
// returns that stored value.
func (bc *BifrostContext) getOrStoreReservedValue(key BifrostContextKey, supplier func() any) any {
	if bc.valueDelegate != nil {
		return bc.valueDelegate.getOrStoreReservedValue(key, supplier)
	}
	bc.valuesMu.RLock()
	if val, ok := bc.userValues[key]; ok {
		bc.valuesMu.RUnlock()
		return val
	}
	bc.valuesMu.RUnlock()

	val := supplier()

	bc.valuesMu.Lock()
	defer bc.valuesMu.Unlock()
	// Re-check: a concurrent caller may have stored a value while we computed.
	if stored, ok := bc.userValues[key]; ok {
		return stored
	}
	if bc.userValues == nil {
		bc.userValues = make(map[any]any, 16)
	}
	bc.userValues[key] = val
	return val
}

// GetOrStoreOpencodeSession returns the request's resolved x-opencode-session
// value, calling supplier and caching its result under the reserved
// BifrostContextKeyOpencodeSession on the first call. The write bypasses
// blockRestrictedWrites so a value resolved during a streaming post-hook still
// lands and retries see the same session. Bifrost-internal (called by the
// OpenCode provider - DO NOT CALL THIS MANUALLY).
func (bc *BifrostContext) GetOrStoreOpencodeSession(supplier func() string) string {
	value, _ := bc.getOrStoreReservedValue(BifrostContextKeyOpencodeSession, func() any {
		return supplier()
	}).(string)
	return value
}

// ReadyStreamCommitWatch records that a held stream attempt produced the chunk its first-chunk
// check would commit on, so the pause/resume gate holding that chunk signals the check with
// StreamCommitMarker instead. Startup events the check withholds must not call it: a commit
// signal sent for them would end the check, and any first-token deadline, before output exists.
// Bifrost-internal (set by core - DO NOT CALL THIS MANUALLY).
func (bc *BifrostContext) ReadyStreamCommitWatch() {
	bc.setReservedValue(BifrostContextKeyStreamCommitWatch, true)
}

// ConsumeStreamCommitWatch reports whether the watch is ready and clears it in the same step, so
// at most one commit signal is sent per attempt. The gate calls it for every chunk it sees, which
// also keeps a signal from outliving the chunk it was set for. Like setReservedValue it bypasses
// blockRestrictedWrites: the gate runs right after post-hooks, which hold that guard.
func (bc *BifrostContext) ConsumeStreamCommitWatch() bool {
	if bc.valueDelegate != nil {
		return bc.valueDelegate.ConsumeStreamCommitWatch()
	}
	bc.valuesMu.RLock()
	ready, _ := bc.userValues[BifrostContextKeyStreamCommitWatch].(bool)
	bc.valuesMu.RUnlock()
	if !ready {
		return false
	}
	bc.valuesMu.Lock()
	defer bc.valuesMu.Unlock()
	ready, _ = bc.userValues[BifrostContextKeyStreamCommitWatch].(bool)
	bc.userValues[BifrostContextKeyStreamCommitWatch] = nil
	return ready
}

// SetRoutingInfoSnapshot writes the routed-identity RoutingInfo snapshot,
// bypassing the restricted-writes guard. The orchestrator needs this because a
// streaming response's async per-chunk post-hooks hold blockRestrictedWrites
// while they run, and BifrostContextKeyRoutingInfo is reserved — a plain
// SetValue from the orchestrator would be silently dropped whenever it races a
// post-hook. Bifrost-internal (set by core - DO NOT SET THIS MANUALLY).
func (bc *BifrostContext) SetRoutingInfoSnapshot(ri RoutingInfo) {
	bc.setReservedValue(BifrostContextKeyRoutingInfo, ri)
}

// SetFallbackPinnedAPIKeyID pins a fallback's provider key, bypassing the restricted-writes guard (set by core - DO NOT SET THIS MANUALLY).
func (bc *BifrostContext) SetFallbackPinnedAPIKeyID(keyID string) {
	bc.setReservedValue(BifrostContextKeyAPIKeyID, keyID)
}

// ClearValue clears a value from the internal userValues map.
// For scoped contexts, delegates to the root context via valueDelegate.
func (bc *BifrostContext) ClearValue(key any) {
	if bc.valueDelegate != nil {
		bc.valueDelegate.ClearValue(key)
		return
	}
	// Check if the key is a reserved key
	if bc.blockRestrictedWrites.Load() && isReservedKey(key) {
		// we silently drop writes for these reserved keys
		return
	}
	bc.valuesMu.Lock()
	defer bc.valuesMu.Unlock()
	if bc.userValues == nil {
		// Clearing an empty context previously ignored keys that cannot be stored.
		if key != nil && !reflect.ValueOf(key).Comparable() {
			return
		}
		bc.userValues = make(map[any]any, 16)
	}
	// Preserve an explicit clear even when this context has not written values yet.
	bc.userValues[key] = nil
}

// GetAndSetValue gets a value from the internal userValues map and sets it.
// For scoped contexts, delegates to the root context via valueDelegate.
func (bc *BifrostContext) GetAndSetValue(key any, value any) any {
	if bc.valueDelegate != nil {
		return bc.valueDelegate.GetAndSetValue(key, value)
	}
	bc.valuesMu.Lock()
	defer bc.valuesMu.Unlock()
	// Check if the key is a reserved key
	if bc.blockRestrictedWrites.Load() && isReservedKey(key) {
		// we silently drop writes for these reserved keys
		return bc.userValues[key]
	}
	if bc.userValues == nil {
		bc.userValues = make(map[any]any, 16)
	}
	oldValue := bc.userValues[key]
	bc.userValues[key] = value
	return oldValue
}

// updateValue replaces key's value with update(current) under the root's values lock, so
// concurrent read-modify-write callers cannot overwrite each other. current falls back to the
// parent's value like Value does. Writes to reserved keys are dropped like SetValue.
func (bc *BifrostContext) updateValue(key any, update func(current any) any) {
	if bc.valueDelegate != nil {
		bc.valueDelegate.updateValue(key, update)
		return
	}
	if bc.blockRestrictedWrites.Load() && isReservedKey(key) {
		return
	}
	bc.valuesMu.Lock()
	defer bc.valuesMu.Unlock()
	current, ok := bc.userValues[key]
	if !ok && bc.parent != nil && !isNonCancellingContext(bc.parent) {
		current = bc.parent.Value(key)
	}
	if bc.userValues == nil {
		bc.userValues = make(map[any]any, 16)
	}
	bc.userValues[key] = update(current)
}

// GetUserValues returns a copy of all user-set values in this context.
// If the parent is also a PluginContext, the values are merged with parent values
// (this context's values take precedence over parent values).
func (bc *BifrostContext) GetUserValues() map[any]any {
	if bc.isDeliveryScope() {
		return bc.valueDelegate.GetUserValues()
	}
	result := make(map[any]any)

	// First, get parent's user values if parent is a PluginContext
	if parentCtx, ok := bc.parent.(*BifrostContext); ok {
		for k, v := range parentCtx.GetUserValues() {
			result[k] = v
		}
	}

	// Then overlay with our own values (our values take precedence)
	bc.valuesMu.RLock()
	for k, v := range bc.userValues {
		result[k] = v
	}
	bc.valuesMu.RUnlock()

	return result
}

// SetTrustedValue stores value under key in a store that Value, GetUserValues and
// GetParentCtxWithUserValues never expose. Only a caller that already holds key can
// read it back with TrustedValue, so a key of an unexported type is a capability: code
// that cannot name the type can neither read nor write that slot, nor copy it out.
// Scoped contexts write through to their root, as SetValue does.
func (bc *BifrostContext) SetTrustedValue(key, value any) {
	if bc.valueDelegate != nil {
		bc.valueDelegate.SetTrustedValue(key, value)
		return
	}
	bc.valuesMu.Lock()
	defer bc.valuesMu.Unlock()
	if bc.trustedValues == nil {
		bc.trustedValues = make(map[any]any)
	}
	bc.trustedValues[key] = value
}

// TrustedValue returns the value SetTrustedValue stored under key on this context or a
// BifrostContext ancestor, or nil. Plain context.Context parents cannot hold one.
func (bc *BifrostContext) TrustedValue(key any) any {
	if bc.valueDelegate != nil {
		return bc.valueDelegate.TrustedValue(key)
	}
	bc.valuesMu.RLock()
	val, ok := bc.trustedValues[key]
	bc.valuesMu.RUnlock()
	if ok {
		return val
	}
	if parent, isBifrost := bc.parent.(*BifrostContext); isBifrost {
		return parent.TrustedValue(key)
	}
	return nil
}

// GetParentCtxWithUserValues returns a copy of the parent context with all user-set values merged in.
func (bc *BifrostContext) GetParentCtxWithUserValues() context.Context {
	if bc.isDeliveryScope() {
		return bc.valueDelegate.GetParentCtxWithUserValues()
	}
	parentCtx := bc.parent
	bc.valuesMu.RLock()
	for k, v := range bc.userValues {
		parentCtx = context.WithValue(parentCtx, k, v)
	}
	bc.valuesMu.RUnlock()
	return parentCtx
}

// PauseStream marks the active streaming response associated with this context
// as paused. While paused, chunks continue to flow through PostLLMHook (so
// plugins can still inspect them), but they are buffered instead of delivered
// to the client. Buffered chunks are flushed in order when ResumeStream is
// called. Idempotent. No-op if no Tracer or trace ID is present in ctx.
//
// Calling this method engages the pause/resume gate for the stream: provider
// send sites switch from a direct channel send to Tracer.GateSend. Streams that
// never call Pause/Resume/End pay no extra cost.
//
// Requires a real Tracer to be wired via the Bifrost config (e.g.
// `framework/streaming/Accumulator`). Under `DefaultTracer()` (the
// `*NoOpTracer` fall-back used when `config.Tracer` is nil), this call is
// silently inert — chunks continue to flow direct to the client. See
// `DefaultTracer()` for the architectural reason core cannot ship a built-in
// gate impl.
func (bc *BifrostContext) PauseStream() {
	tr, _ := bc.Value(BifrostContextKeyTracer).(Tracer)
	tid, _ := bc.Value(BifrostContextKeyTraceID).(string)
	if tr == nil || tid == "" {
		return
	}
	bc.setReservedValue(BifrostContextKeyStreamGated, true)
	tr.PauseStream(tid)
}

// ResumeStream resumes a previously paused stream. Buffered chunks are flushed
// to the client in order, then live streaming continues. Idempotent. No-op if
// no Tracer or trace ID is present in ctx.
//
// Engages the pause/resume gate (see PauseStream). Requires a real Tracer
// (e.g. `framework/streaming/Accumulator`); inert under `DefaultTracer()`.
func (bc *BifrostContext) ResumeStream() {
	tr, _ := bc.Value(BifrostContextKeyTracer).(Tracer)
	tid, _ := bc.Value(BifrostContextKeyTraceID).(string)
	if tr == nil || tid == "" {
		return
	}
	bc.setReservedValue(BifrostContextKeyStreamGated, true)
	tr.ResumeStream(tid)
}

// streamBufferClearer is an optional tracer capability for dropping paused replay chunks.
type streamBufferClearer interface {
	ClearPausedStreamBuffer(traceID string) error
}

// PausedStreamBufferTransformResult contains rewritten chunks and the leading count safe to replay.
type PausedStreamBufferTransformResult struct {
	Chunks       []*BifrostStreamChunk
	ReleaseCount int
}

// PausedStreamBufferTransform rewrites a shallow snapshot of chunks captured by one pause epoch.
// Implementations must use copy-on-write and return the same number of chunks in the same order.
// ReleaseCount lets the gate replay an approved prefix while keeping an unevaluated suffix paused.
type PausedStreamBufferTransform func(chunks []*BifrostStreamChunk) (PausedStreamBufferTransformResult, error)

// streamBufferTransformer is an optional tracer capability for atomically rewriting paused client chunks.
type streamBufferTransformer interface {
	TransformPausedStreamBuffer(traceID string, transform PausedStreamBufferTransform) error
}

// ClearPausedStreamBuffer drops chunks buffered while the active stream is paused.
func (bc *BifrostContext) ClearPausedStreamBuffer() error {
	tr, _ := bc.Value(BifrostContextKeyTracer).(Tracer)
	tid, _ := bc.Value(BifrostContextKeyTraceID).(string)
	if tr == nil || tid == "" {
		return fmt.Errorf("stream tracer or trace ID is missing")
	}
	clearer, ok := any(tr).(streamBufferClearer)
	if !ok {
		return fmt.Errorf("stream tracer does not support buffer clearing")
	}
	return clearer.ClearPausedStreamBuffer(tid)
}

// TransformPausedStreamBuffer atomically rewrites chunks captured since the latest pause.
// The current PostLLMHook chunk has not reached the gate yet and is therefore not included.
func (bc *BifrostContext) TransformPausedStreamBuffer(transform PausedStreamBufferTransform) error {
	if transform == nil {
		return fmt.Errorf("paused stream buffer transform is nil")
	}
	tr, _ := bc.Value(BifrostContextKeyTracer).(Tracer)
	tid, _ := bc.Value(BifrostContextKeyTraceID).(string)
	if tr == nil || tid == "" {
		return fmt.Errorf("stream tracer or trace ID is missing")
	}
	transformer, ok := any(tr).(streamBufferTransformer)
	if !ok {
		return fmt.Errorf("stream tracer does not support buffer transformation")
	}
	return transformer.TransformPausedStreamBuffer(tid, transform)
}

// EndStream terminates the active streaming response. Any buffered chunks are
// flushed first; if err is non-nil it is then delivered as a final error chunk.
// After EndStream returns, all further provider chunks for this stream are
// dropped (PostLLMHook still fires, but no client delivery happens). Idempotent.
// No-op if no Tracer or trace ID is present in ctx.
//
// Engages the pause/resume gate (see PauseStream). Requires a real Tracer
// (e.g. `framework/streaming/Accumulator`); inert under `DefaultTracer()`.
func (bc *BifrostContext) EndStream(err *BifrostError) {
	tr, _ := bc.Value(BifrostContextKeyTracer).(Tracer)
	tid, _ := bc.Value(BifrostContextKeyTraceID).(string)
	if tr == nil || tid == "" {
		return
	}
	bc.setReservedValue(BifrostContextKeyStreamGated, true)
	tr.EndStream(tid, err)
}

// IsStreamEnded reports whether the streaming response associated with this
// context has been ended via EndStream (or via a final/hard-error chunk
// flowing through the gate while Active). Read-only: does not engage the
// gate or create any tracer state. Returns false when no Tracer or trace ID
// is present in ctx, or when no accumulator exists for this stream.
func (bc *BifrostContext) IsStreamEnded() bool {
	tr, _ := bc.Value(BifrostContextKeyTracer).(Tracer)
	tid, _ := bc.Value(BifrostContextKeyTraceID).(string)
	if tr == nil || tid == "" {
		return false
	}
	return tr.IsStreamEnded(tid)
}

// IsStreamPaused reports whether the streaming response associated with this
// context is currently paused. Read-only: does not engage the gate or create
// any tracer state. Returns false when no Tracer or trace ID is present in
// ctx, or when no accumulator exists for this stream.
func (bc *BifrostContext) IsStreamPaused() bool {
	tr, _ := bc.Value(BifrostContextKeyTracer).(Tracer)
	tid, _ := bc.Value(BifrostContextKeyTraceID).(string)
	if tr == nil || tid == "" {
		return false
	}
	return tr.IsStreamPaused(tid)
}

// GetAccumulatedResponse returns a snapshot of the BifrostResponse assembled
// from chunks received so far on the streaming response associated with this
// context. Built on demand — useful from PostLLMHook (including while paused)
// to inspect the assembled output before deciding next steps. Read-only: does
// not engage the gate or mutate accumulator state. Returns nil if no Tracer
// or trace ID is present, no accumulator exists, no chunks have been
// accumulated yet, or the stream type is indeterminable.
func (bc *BifrostContext) GetAccumulatedResponse() *BifrostResponse {
	tr, _ := bc.Value(BifrostContextKeyTracer).(Tracer)
	tid, _ := bc.Value(BifrostContextKeyTraceID).(string)
	if tr == nil || tid == "" {
		return nil
	}
	return tr.GetAccumulatedResponse(tid)
}

// GetModelInfo returns pricing and capability metadata for a (provider, model)
// pair: the same information the /v1/models endpoint reports, including
// per-token pricing, context length, max input/output tokens, architecture and
// deprecation status.
//
// Returns nil when the model is unknown to the catalog, and also when no
// catalog is wired into this Bifrost instance (e.g. core used directly as a Go
// SDK without the framework). Callers must nil-check.
//
// The returned *Model is freshly built and owned by the caller. Mutating it
// does not affect the catalog or any other caller.
//
// PLUGIN AUTHORS: provider must be the concrete provider that serves the model
// (e.g. schemas.Anthropic), not an empty string. Inside a hook, read it from
// req.GetRequestFields() or the response's RoutingInfo rather than guessing
// from the model string.
func (bc *BifrostContext) GetModelInfo(provider ModelProvider, model string) *Model {
	catalog, _ := bc.Value(BifrostContextKeyModelCatalog).(ModelInfoProvider)
	if catalog == nil || model == "" {
		return nil
	}
	return catalog.GetModelInfo(provider, model)
}

// CalculateCost returns the dollar cost of a completed response.
//
// Prefer this over doing arithmetic on GetModelInfo(...).Pricing: that field
// carries only flat prompt/completion rates, whereas this path applies the full
// pricing resolution: long-context tiers (128k/200k/272k), batch/priority/flex
// /fast rates, cache read/write costs, the provider and request-mode fallback
// chain, and any virtual-key / user / provider-key pricing overrides in effect
// for this request.
//
// Returns 0 when no catalog is wired or the response has no billable usage.
//
// PLUGIN AUTHORS: call this synchronously inside your hook. It reads the
// governance scopes (user ID, virtual key ID, selected key ID) off the context,
// and that read is not safe once the request context has been cancelled. If you
// need the cost in a background goroutine, compute it in the hook and close over
// the float64:
//
//	func (p *Plugin) PostLLMHook(ctx *schemas.BifrostContext, resp ...) (...) {
//	    cost := ctx.CalculateCost(resp) // synchronous
//	    go func() { p.report(cost) }()
//	    return resp, nil, nil
//	}
func (bc *BifrostContext) CalculateCost(resp *BifrostResponse) float64 {
	catalog, _ := bc.Value(BifrostContextKeyModelCatalog).(ModelInfoProvider)
	if catalog == nil || resp == nil {
		return 0
	}
	return catalog.CalculateRequestCost(bc, resp)
}

// CalculateCostBreakdown returns the per-category cost breakdown of a
// completed response. It is the same computation as CalculateCost, so
// TotalCost always equals what CalculateCost returns for the same response;
// the difference is that the input, output and additional sides come back
// split by category instead of collapsed into one number:
//
//   - InputCostDetails: TextCost, AudioCost, ImageCost, CachedReadCost,
//     CachedWriteCost, RequestCost (flat per-request surcharge)
//   - OutputCostDetails: TextCost, AudioCost, ImageCost, ReasoningCost,
//     CitationCost, SearchQueriesCost
//   - AdditionalCostDetails: GuardrailCost, MCPCost, SemanticCacheCost,
//     RoutingCost (internal sidecar calls with no token category)
//
// The full pricing resolution applies exactly as in CalculateCost: long-context
// tiers, batch/priority/flex/fast rates, cache read/write rates, the provider
// and request-mode fallback chain, and any pricing overrides in effect.
//
// Returns nil when no catalog is wired or the response has no billable usage.
// The returned value is a fresh copy owned by the caller; mutating it never
// touches the response.
//
// PLUGIN AUTHORS: call this synchronously inside your hook, for the same reason
// as CalculateCost. If you need the breakdown in a background goroutine, compute
// it in the hook and close over the pointer.
func (bc *BifrostContext) CalculateCostBreakdown(resp *BifrostResponse) *BifrostCost {
	catalog, _ := bc.Value(BifrostContextKeyModelCatalog).(ModelInfoProvider)
	if catalog == nil || resp == nil {
		return nil
	}
	return catalog.CalculateRequestCostBreakdown(bc, resp)
}

// AppendRoutingEngineLog appends a routing engine log entry to the context.
// Parameters:
//   - ctx: The Bifrost context
//   - engineName: Name of the routing engine (e.g., "governance", "routing-rule")
//   - message: Human-readable log message describing the decision/action
func (bc *BifrostContext) AppendRoutingEngineLog(engineName string, level LogLevel, message string) {
	entry := RoutingEngineLogEntry{
		Engine:    engineName,
		Level:     level,
		Message:   message,
		Timestamp: time.Now().UnixMilli(),
	}
	AppendToContextList(bc, BifrostContextKeyRoutingEngineLogs, entry)
}

// GetRoutingEngineLogs retrieves all routing engine logs from the context.
// Parameters:
//   - ctx: The Bifrost context
//
// Returns:
//   - []RoutingEngineLogEntry: Slice of routing engine log entries (nil if none)
func (bc *BifrostContext) GetRoutingEngineLogs() []RoutingEngineLogEntry {
	if val := bc.Value(BifrostContextKeyRoutingEngineLogs); val != nil {
		if logs, ok := val.([]RoutingEngineLogEntry); ok {
			return logs
		}
	}
	return nil
}

// AppendToContextList appends value to the context list at key, skipping the
// append when value already exists in the list. Downstream consumers of these
// lists (notably `routing_engines_used` → Prometheus labels) treat duplicate
// entries as bugs, so set semantics are enforced at the write site.
func AppendToContextList[T comparable](ctx *BifrostContext, key BifrostContextKey, value T) {
	if ctx == nil {
		return
	}
	existingValues, ok := ctx.Value(key).([]T)
	if !ok {
		existingValues = []T{}
	}
	if slices.Contains(existingValues, value) {
		return
	}
	ctx.SetValue(key, append(existingValues, value))
}

// WithPluginScope returns a scoped BifrostContext that shares the root's
// pluginLogs store and delegates Value/SetValue/Deadline/Err/Done operations
// to the root.
//
// Scoped contexts are NOT pool-reused. Plugins routinely pass the scoped ctx
// to stdlib helpers (context.WithDeadline, HTTP clients, vector store SDKs)
// which spawn watcher goroutines via context.propagateCancel — those watchers
// can read the scoped struct's fields long after the plugin returns. Reusing
// the struct across requests would race those reads. Allocating fresh is
// idiomatic Go context handling (the stdlib context types are not pooled
// either) and keeps the lifecycle race-free without atomics.
func (bc *BifrostContext) WithPluginScope(name *string) *BifrostContext {
	// A request context owns the plugin log store and makes it on first use; a plugin scope
	// shares the store it holds; a delivery scope acts for the context it was made from.
	owner := bc.standIn()
	var store *pluginLogStore
	if owner.valueDelegate == nil {
		store = owner.requestPluginLogStore()
	} else {
		store = owner.pluginLogs.Load() // nil once that scope was released
	}

	scoped := &BifrostContext{
		parent:        bc.parent,
		done:          bc.done,
		pluginScope:   name,
		valueDelegate: bc,
	}
	scoped.pluginLogs.Store(store)
	return scoped
}

// requestPluginLogStore returns the request context's current plugin log store, making it on
// first use (CAS, so concurrent scopes share one). Called only on a request context. One
// allocation per request that runs a plugin; none after.
func (bc *BifrostContext) requestPluginLogStore() *pluginLogStore {
	for {
		if store := bc.pluginLogs.Load(); store != nil {
			return store
		}
		if fresh := new(pluginLogStore); bc.pluginLogs.CompareAndSwap(nil, fresh) {
			return fresh
		}
	}
}

// WithPluginScopeSpan is WithPluginScope with spanID as the parent of spans the plugin
// starts. Only this scoped context sees it, so the root's active span is untouched for
// other goroutines sharing the request context.
func (bc *BifrostContext) WithPluginScopeSpan(name *string, spanID string) *BifrostContext {
	scoped := bc.WithPluginScope(name)
	scoped.scopeSpanID = spanID
	return scoped
}

// ReleasePluginScope marks a scoped context as released. Safe no-op if called
// on a non-scoped context.
//
// We deliberately do NOT mutate the scoped struct's fields here. External
// watcher goroutines spawned via stdlib context helpers (e.g. propagateCancel
// from context.WithDeadline) may still hold references and read parent/done
// asynchronously. Mutating those fields would race the watchers. The struct
// becomes garbage and is reclaimed by the GC once all watchers have exited.
//
// We still release the plugin log store reference so it can be drained or
// reclaimed independently of the scope's lifetime.
func (bc *BifrostContext) ReleasePluginScope() {
	if bc.valueDelegate == nil {
		return // not a scoped context
	}
	bc.pluginLogs.Store(nil)
}

// SetTraceAttribute adds an attribute to the root span for the current trace.
// This is thread-safe and can be called concurrently.
func (bc *BifrostContext) SetTraceAttribute(key string, value any) {
	tr, _ := bc.Value(BifrostContextKeyTracer).(Tracer)
	tid, _ := bc.Value(BifrostContextKeyTraceID).(string)
	if tr == nil || tid == "" {
		return
	}
	handle := tr.GetSpanHandleByID(tid, nil)
	if handle == nil {
		return
	}
	tr.SetAttribute(handle, key, value)
}

// Log appends a structured log entry for the current plugin scope.
// No-op if the context is not scoped to a plugin or has no log store.
func (bc *BifrostContext) Log(level LogLevel, msg string) {
	if bc.isDeliveryScope() {
		bc.valueDelegate.Log(level, msg) // logs under the identity of the context it was made from
		return
	}
	if bc.pluginScope == nil {
		return
	}
	entry := PluginLogEntry{PluginName: *bc.pluginScope, Level: level, Message: msg, Timestamp: time.Now().UnixMilli()}
	for {
		store := bc.pluginLogs.Load()
		if store == nil {
			return // released, or made from a released scope
		}
		store.mu.Lock()
		if !store.drained {
			if store.logs == nil {
				store.logs = make([]PluginLogEntry, 0, 8)
			}
			store.logs = append(store.logs, entry)
			store.mu.Unlock()
			return
		}
		store.mu.Unlock()
		// The request context drained this store while the scope still held it (a stream's
		// scopes outlive the drain after the pre-hooks): move to the request's current store, so
		// the entry reaches its next drain. Both stores belong to this request only.
		bc.pluginLogs.CompareAndSwap(store, bc.Root().requestPluginLogStore()) // fails only if released meanwhile
	}
}

// GetPluginLogs returns a deep copy of all accumulated plugin log entries.
// Thread-safe. Returns nil if no logs have been recorded.
func (bc *BifrostContext) GetPluginLogs() []PluginLogEntry {
	owner := bc.standIn()
	store := owner.pluginLogs.Load()
	if store == nil {
		return nil
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if store.drained || len(store.logs) == 0 { // a drained store's entries went to the drain
		return nil
	}
	copied := make([]PluginLogEntry, len(store.logs))
	copy(copied, store.logs)
	return copied
}

// HasPluginLogs reports whether DrainPluginLogs would return any entries,
// without draining or copying. Lets hot callers skip a tracer lookup when
// there is nothing to attach, while still leaving the buffer intact.
func (bc *BifrostContext) HasPluginLogs() bool {
	if bc.isDeliveryScope() {
		return bc.valueDelegate.HasPluginLogs() // a delivery scope stands in for its source context
	}
	if bc.valueDelegate != nil {
		return false // plugin scopes share the store but must not drain it
	}
	store := bc.pluginLogs.Load()
	if store == nil {
		return false
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	return !store.drained && bc.pluginLogs.Load() == store && len(store.logs) > 0
}

// DrainPluginLogs transfers ownership of the plugin log slice to the caller.
// The drained store takes no more entries and is left to the GC.
// Returns nil if no logs have been recorded.
// This should be called once on the root context after all plugin hooks have completed.
func (bc *BifrostContext) DrainPluginLogs() []PluginLogEntry {
	if bc.isDeliveryScope() {
		return bc.valueDelegate.DrainPluginLogs() // a delivery scope stands in for its source context
	}
	if bc.valueDelegate != nil {
		return nil // plugin scopes must not drain the shared log store
	}
	// Swap, not load then store: of two concurrent drains (deliveries sharing one request
	// context) only one takes the store and its entries.
	store := bc.pluginLogs.Swap(nil)
	if store == nil {
		return nil
	}

	store.mu.Lock()
	logs := store.logs
	store.logs = nil
	store.drained = true // a scope that still holds it moves to the request's next store
	store.mu.Unlock()

	if len(logs) == 0 {
		return nil
	}
	return logs
}
