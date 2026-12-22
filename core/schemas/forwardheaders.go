package schemas

import (
	"context"
	"fmt"
	"strings"
)

// sigV4InputHeaders are the request headers a SigV4 signer computes itself.
var sigV4InputHeaders = map[string]struct{}{"x-amz-date": {}, "x-amz-security-token": {}, "x-amz-content-sha256": {}}

// forwardProtocolOwnedHeaders are headers a provider's own protocol computes, keyed by the base
// provider type. Every provider type whose requests a SigV4 signer touches is listed, so its
// signing inputs are never taken from a client; TestForwardProtocolOwnedCoversEverySigV4Signer
// fails when a provider package starts signing with SigV4 without an entry here.
var forwardProtocolOwnedHeaders = map[ModelProvider]map[string]struct{}{
	Bedrock:       sigV4InputHeaders,
	BedrockMantle: sigV4InputHeaders,
	SageMaker:     sigV4InputHeaders,
}

// ForwardHeaderMatcher is one provider config generation's compiled forward_headers list, plus the
// header names that provider's protocol owns. Immutable once built and safe for concurrent reads.
type ForwardHeaderMatcher struct {
	patterns      *HeaderPatternMatcher
	protocolOwned map[string]struct{}
}

// NewForwardHeaderMatcher validates patterns (ValidateForwardHeaderPatterns) and compiles them for
// a provider whose base type is baseProvider. Returns nil, nil for an empty list.
func NewForwardHeaderMatcher(patterns []string, baseProvider ModelProvider) (*ForwardHeaderMatcher, error) {
	normalized, err := ValidateForwardHeaderPatterns(patterns)
	if err != nil {
		return nil, err
	}
	compiled := NewHeaderPatternMatcher(normalized)
	if compiled == nil {
		return nil, nil
	}
	return &ForwardHeaderMatcher{patterns: compiled, protocolOwned: forwardProtocolOwnedHeaders[baseProvider]}, nil
}

// allows reports whether the matcher forwards a lowercased candidate name. A name the capture
// layer marked exact-only (an MCP client names it) needs an exact entry. O(P * L).
func (m *ForwardHeaderMatcher) allows(name string, exactOnly bool) bool {
	if IsForwardRefusedHeader(name) {
		return false
	}
	if _, owned := m.protocolOwned[name]; owned {
		return false
	}
	if exactOnly {
		return m.patterns.Names(name)
	}
	return m.patterns.Matches(name)
}

// ForwardCandidates are the client request headers the transport kept as candidates for
// provider-level forwarding: lowercased names in first-seen order, each with every value in wire
// order. Built once by the capture layer and read-only after it is stored on a context.
type ForwardCandidates struct {
	names     []string
	values    map[string][]string
	exactOnly map[string]struct{}
}

// NewForwardCandidates returns an empty candidate set sized for about n names.
func NewForwardCandidates(n int) *ForwardCandidates {
	return &ForwardCandidates{names: make([]string, 0, n), values: make(map[string][]string, n)}
}

// Add appends one value of a header name, stored lowercased so selection compares canonical
// names. Only the capture layer calls it, before the set is stored on a context. Amortized O(1),
// plus O(L) to lowercase a name that is not already lowercase.
func (c *ForwardCandidates) Add(name, value string) {
	name = canonicalForwardName(name)
	existing, ok := c.values[name]
	if !ok {
		c.names = append(c.names, name)
	}
	c.values[name] = append(existing, value)
}

// MarkExactOnly records that a provider list must name this header exactly for it to be
// forwarded, as the global allowlist requires for a header an MCP client names.
func (c *ForwardCandidates) MarkExactOnly(name string) {
	name = canonicalForwardName(name)
	if c.exactOnly == nil {
		c.exactOnly = make(map[string]struct{}, 1)
	}
	c.exactOnly[name] = struct{}{}
}

// IsExactOnly reports whether only an exact list entry may forward this name. Nil-safe.
func (c *ForwardCandidates) IsExactOnly(name string) bool {
	if c == nil {
		return false
	}
	_, ok := c.exactOnly[name]
	return ok
}

// Without returns the candidates minus the names in drop, or nil when none is left. When drop
// names no candidate it returns c itself; otherwise the new set shares c's value slices, which
// are read-only once stored. O(C) for C candidate names.
func (c *ForwardCandidates) Without(drop map[string]struct{}) *ForwardCandidates {
	if c == nil {
		return nil
	}
	kept := 0
	for _, name := range c.names {
		if _, ok := drop[name]; !ok {
			kept++
		}
	}
	if kept == len(c.names) {
		return c
	}
	if kept == 0 {
		return nil
	}
	out := &ForwardCandidates{names: make([]string, 0, kept), values: make(map[string][]string, kept)}
	for _, name := range c.names {
		if _, ok := drop[name]; ok {
			continue
		}
		out.names = append(out.names, name)
		out.values[name] = c.values[name]
		if _, exact := c.exactOnly[name]; exact {
			out.MarkExactOnly(name)
		}
	}
	return out
}

// Len returns the number of candidate names. Nil-safe.
func (c *ForwardCandidates) Len() int {
	if c == nil {
		return 0
	}
	return len(c.names)
}

// Names returns the candidate names in first-seen order. The slice is shared; do not modify it.
func (c *ForwardCandidates) Names() []string {
	if c == nil {
		return nil
	}
	return c.names
}

// Values returns every value of a candidate name in wire order. Shared; do not modify it.
func (c *ForwardCandidates) Values(name string) []string {
	if c == nil {
		return nil
	}
	return c.values[name]
}

// ForwardedHeaders is the set of client headers selected for the provider serving the current
// delivery: names in first-seen order, each with its values in wire order. It is a read-only view
// over slices the candidates own; callers must not modify what it returns.
type ForwardedHeaders struct {
	names  []string
	values map[string][]string
}

// Select returns the candidates this matcher forwards, or nil when none is. Time
// O(C * (1 + P) * L) for C candidate names; one map and one slice when something matches.
func (m *ForwardHeaderMatcher) Select(c *ForwardCandidates) *ForwardedHeaders {
	if m == nil || c == nil {
		return nil
	}
	var out *ForwardedHeaders
	for _, name := range c.names {
		_, exactOnly := c.exactOnly[name]
		if !m.allows(name, exactOnly) {
			continue
		}
		if out == nil {
			out = &ForwardedHeaders{names: make([]string, 0, len(c.names)), values: make(map[string][]string, len(c.names))}
		}
		out.names = append(out.names, name)
		out.values[name] = c.values[name]
	}
	return out
}

// Len returns the number of selected names. Nil-safe.
func (f *ForwardedHeaders) Len() int {
	if f == nil {
		return 0
	}
	return len(f.names)
}

// Names returns the selected names in first-seen order. Shared; do not modify it.
func (f *ForwardedHeaders) Names() []string {
	if f == nil {
		return nil
	}
	return f.names
}

// Values returns every value of a selected name in wire order. Shared; do not modify it.
func (f *ForwardedHeaders) Values(name string) []string {
	if f == nil {
		return nil
	}
	return f.values[name]
}

// Has reports whether a lowercased name is selected. Nil-safe; O(1).
func (f *ForwardedHeaders) Has(name string) bool {
	if f == nil {
		return false
	}
	_, ok := f.values[name]
	return ok
}

// forwardState is what one BifrostContext holds for provider-level forwarding: the captured
// candidates and, on a delivery scope (ForDelivery) or a context derived from one, the selection
// for the provider serving that delivery. A request context's own state never holds a selection.
// Immutable; a change stores a new state. A state with no candidates shadows every ancestor's.
type forwardState struct {
	candidates *ForwardCandidates
	selected   *ForwardedHeaders
}

// shadowForwardState is the explicit empty state an internal sub-request stores so it never sees
// the caller's headers.
var shadowForwardState = &forwardState{}

// reachableForwardState returns the nearest forward state: this context's own, else the first a
// scope's delegate holds (a plugin scope holds none, a delivery scope holds its delivery's), else
// the first an ancestor holds. BifrostContext parents are walked directly; a foreign parent is
// asked for the BifrostContext it wraps. Nothing found is cached. Cost with no state anywhere: one
// pointer load per BifrostContext level, no lock and no allocation.
func (bc *BifrostContext) reachableForwardState() *forwardState {
	cur := bc
	for cur != nil {
		if st := cur.forward.Load(); st != nil {
			return st
		}
		if cur.valueDelegate != nil {
			cur = cur.valueDelegate
			continue
		}
		parent := cur.parent
		if parent == nil || isNonCancellingContext(parent) {
			return nil
		}
		next, ok := parent.(*BifrostContext)
		if !ok {
			next, ok = parent.Value(bifrostContextSelfKey{}).(*BifrostContext)
			if !ok {
				return nil
			}
		}
		cur = next
	}
	return nil
}

// SetForwardCandidates stores the client headers captured for provider-level forwarding on the
// state this context reads first (forwardOwner: the request or delivery context, never a plugin
// scope), clearing any selection. Nil removes that state.
//
// Writing candidates adds no authority: only the list of the provider that serves a delivery
// selects from them, and selection drops every refused name and the provider's protocol-owned
// headers again, so a plugin or SDK caller writing this cannot reach a header the provider config
// does not name.
func (bc *BifrostContext) SetForwardCandidates(c *ForwardCandidates) {
	if bc == nil {
		return
	}
	if c == nil {
		bc.forwardOwner().forward.Store(nil)
		return
	}
	bc.forwardOwner().forward.Store(&forwardState{candidates: c})
}

// forwardOwner returns the context whose forward state bc reads first, which is the one a write
// through bc must change: bc itself, unless bc is a plugin scope, whose state is the nearest
// delivery scope's or request context's.
func (bc *BifrostContext) forwardOwner() *BifrostContext {
	for bc.valueDelegate != nil && !bc.isDeliveryScope() {
		bc = bc.valueDelegate
	}
	return bc
}

// ForwardCandidates returns the nearest captured candidates, or nil. Read-only.
func (bc *BifrostContext) ForwardCandidates() *ForwardCandidates {
	if bc == nil {
		return nil
	}
	if st := bc.reachableForwardState(); st != nil {
		return st.candidates
	}
	return nil
}

// ShadowForwardState stores an explicit empty state on the state this context reads first
// (forwardOwner), so that it and every context derived from it see no candidates and no
// selection from any ancestor. Used for internal sub-requests.
func (bc *BifrostContext) ShadowForwardState() {
	if bc == nil {
		return
	}
	bc.forwardOwner().forward.Store(shadowForwardState)
}

// isDeliveryScope reports whether bc is a delivery scope made by ForDelivery: a scoped context
// that is not a plugin scope.
func (bc *BifrostContext) isDeliveryScope() bool {
	return bc != nil && bc.valueDelegate != nil && bc.pluginScope == nil
}

// ForDelivery returns the context one delivery's egress uses. With captured candidates reachable
// it returns a new delivery scope: values, cancellation and deadline are its request context's,
// and it alone holds the selection SelectForwardedHeaders makes for that delivery, so deliveries
// that share one request context (concurrent SDK calls, parallel tool turns) never read each
// other's. With no candidates it returns bc itself, after the pointer loads of the state walk
// and with no allocation. Call it once per delivery, before the delivery is handed to anything
// that runs concurrently with the caller.
func (bc *BifrostContext) ForDelivery() *BifrostContext {
	if bc == nil {
		return nil
	}
	st := bc.reachableForwardState()
	if st == nil || st.candidates == nil {
		return bc
	}
	// The scope stands in for the receiver, so a delivery made from a plugin scope keeps that
	// scope's span override and plugin name. A delivery made from a delivery replaces it rather
	// than nesting, so a long session that takes one per turn never builds a chain.
	base := bc
	if base.isDeliveryScope() {
		base = base.valueDelegate
	}
	scope := &BifrostContext{parent: base.parent, done: base.done, valueDelegate: base}
	scope.forward.Store(&forwardState{candidates: st.candidates})
	return scope
}

// SelectForwardedHeaders selects, from the delivery scope's candidates, the headers matcher
// forwards and stores that selection on the scope (nil matcher clears it). On any context that is
// not a delivery scope it does nothing: the request context (ForDelivery returned it because
// nothing was captured), and a plugin scope made from a delivery, so a plugin can never change the
// selection the provider call reads.
// Invariant: every egress selects for the provider it is about to call before it builds the
// request. Core's requestWorker does it once per delivery on the scope the caller made at enqueue;
// any egress outside requestWorker (realtime, Live and WebSocket sessions, setup requests) takes
// its own scope with ForDelivery and selects on it, so a selection made for one provider is never
// read by a request to another.
func (bc *BifrostContext) SelectForwardedHeaders(matcher *ForwardHeaderMatcher) {
	if !bc.isDeliveryScope() {
		return
	}
	st := bc.forward.Load()
	if st == nil {
		return
	}
	selected := matcher.Select(st.candidates)
	if selected == nil && st.selected == nil {
		return
	}
	bc.forward.Store(&forwardState{candidates: st.candidates, selected: selected})
}

// ForwardedHeaders returns the selection for the provider serving the current delivery, from the
// nearest delivery scope or context derived from one. Nil when nothing is selected. Read-only.
// It is valid only after the egress selected for its provider; see the invariant on
// SelectForwardedHeaders.
func (bc *BifrostContext) ForwardedHeaders() *ForwardedHeaders {
	if bc == nil {
		return nil
	}
	if st := bc.reachableForwardState(); st != nil {
		return st.selected
	}
	return nil
}

// ForwardedHeadersFromContext returns the forward selection reachable from ctx, or nil when ctx
// carries no BifrostContext or nothing is selected.
func ForwardedHeadersFromContext(ctx context.Context) *ForwardedHeaders {
	bc, ok := BifrostContextFromContext(ctx)
	if !ok {
		return nil
	}
	return bc.ForwardedHeaders()
}

// ForwardHeaderMatcher returns the compiled forward_headers matcher of this provider config
// generation, or nil when the provider has no list or it was not compiled.
func (c *ProviderConfig) ForwardHeaderMatcher() *ForwardHeaderMatcher {
	if c == nil {
		return nil
	}
	return c.forwardHeaderMatcher
}

// WithCompiledForwardHeaders returns a config whose forward_headers list is compiled for a provider
// of base type baseProvider. With no list and nothing compiled it returns the receiver unchanged;
// otherwise it returns a shallow copy, so a config other goroutines already read is never written.
// An invalid list is an error.
func (c *ProviderConfig) WithCompiledForwardHeaders(baseProvider ModelProvider) (*ProviderConfig, error) {
	if c == nil || (len(c.NetworkConfig.ForwardHeaders) == 0 && c.forwardHeaderMatcher == nil) {
		return c, nil
	}
	matcher, err := NewForwardHeaderMatcher(c.NetworkConfig.ForwardHeaders, baseProvider)
	if err != nil {
		return nil, fmt.Errorf("network_config.forward_headers: %w", err)
	}
	compiled := *c
	compiled.forwardHeaderMatcher = matcher
	return &compiled, nil
}

// canonicalForwardName returns the header name lowercased, the form every forwarding check
// compares. An already lowercase name is returned as is, with no allocation. O(L).
func canonicalForwardName(name string) string {
	for i := 0; i < len(name); i++ {
		if c := name[i]; 'A' <= c && c <= 'Z' {
			return strings.ToLower(name)
		}
	}
	return name
}
