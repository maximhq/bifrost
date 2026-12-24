package lib

import (
	"iter"
	"strings"

	"github.com/maximhq/bifrost/core/schemas"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
)

// HeaderMatchesPattern returns true if headerName matches the pattern.
// Patterns support trailing wildcard: "anthropic-*" matches "anthropic-beta".
// A bare "*" matches everything. All comparisons are case-insensitive.
func HeaderMatchesPattern(pattern, headerName string) bool {
	pattern = strings.ToLower(strings.TrimSpace(pattern))
	headerName = strings.ToLower(strings.TrimSpace(headerName))
	if pattern == "*" {
		return true
	}
	if strings.HasSuffix(pattern, "*") {
		return strings.HasPrefix(headerName, pattern[:len(pattern)-1])
	}
	return pattern == headerName
}

// HeaderMatcher holds the compiled global header filter: an allowlist and a denylist, each a
// schemas.HeaderPatternMatcher. Compiled once on config change, safe for concurrent reads.
type HeaderMatcher struct {
	allow       *schemas.HeaderPatternMatcher
	deny        *schemas.HeaderPatternMatcher
	hasDenylist bool
}

// NewHeaderMatcher compiles a GlobalHeaderFilterConfig into an optimized HeaderMatcher.
// Returns nil if config is nil (callers should treat nil as "allow all").
func NewHeaderMatcher(config *configstoreTables.GlobalHeaderFilterConfig) *HeaderMatcher {
	if config == nil {
		return nil
	}
	m := &HeaderMatcher{
		allow: schemas.NewHeaderPatternMatcher(config.Allowlist),
		deny:  schemas.NewHeaderPatternMatcher(config.Denylist),
	}
	m.hasDenylist = m.deny != nil
	return m
}

// HasAllowlist returns true if the matcher has a non-empty allowlist.
func (m *HeaderMatcher) HasAllowlist() bool {
	if m == nil {
		return false
	}
	return m.allow != nil
}

// MatchesAllow returns true if headerName matches any allowlist entry.
// headerName must be lowercased by the caller.
func (m *HeaderMatcher) MatchesAllow(headerName string) bool {
	return m.allow.Matches(headerName)
}

// NamesAllow returns true if the allowlist holds headerName itself, not only a "*" or
// prefix entry that covers it. headerName must be lowercased by the caller.
func (m *HeaderMatcher) NamesAllow(headerName string) bool {
	if m == nil {
		return false
	}
	return m.allow.Names(headerName)
}

// MatchesDeny returns true if headerName matches any denylist entry.
// headerName must be lowercased by the caller.
func (m *HeaderMatcher) MatchesDeny(headerName string) bool {
	return m.deny.Matches(headerName)
}

// ShouldAllow determines if a header should be forwarded based on the
// configurable header filter config (separate from the security denylist).
// Returns true if the header passes both allowlist and denylist checks.
// headerName is lowercased internally for case-insensitive matching.
func (m *HeaderMatcher) ShouldAllow(headerName string) bool {
	if m == nil {
		return true
	}
	headerName = strings.ToLower(headerName)
	if m.allow != nil && !m.allow.Matches(headerName) {
		return false
	}
	if m.deny != nil && m.deny.Matches(headerName) {
		return false
	}
	return true
}

// ProviderForwardMatcher is the capture-side union of every provider's forward_headers list. It
// only decides which client headers are kept as candidates; the list of the provider that serves
// a delivery decides what is forwarded, so a stale union can never forward more. Nil when no
// provider has a list, which is the feature-off case.
type ProviderForwardMatcher struct {
	union *schemas.HeaderPatternMatcher
}

// NewProviderForwardMatcher compiles the union of normalized forward_headers lists. Returns nil
// when no pattern remains.
func NewProviderForwardMatcher(patterns []string) *ProviderForwardMatcher {
	union := schemas.NewHeaderPatternMatcher(patterns)
	if union == nil {
		return nil
	}
	return &ProviderForwardMatcher{union: union}
}

// providerForwardMatcherFrom returns the store's capture matcher, or nil when no provider has a
// list.
func providerForwardMatcherFrom(store HandlerStore) *ProviderForwardMatcher {
	return store.GetProviderForwardMatcher()
}

// forwardCapture collects provider-level forwarding candidates while a caller walks the request
// headers once. See CaptureForwardCandidates for the rules.
type forwardCapture struct {
	matcher    *ProviderForwardMatcher
	global     *HeaderMatcher
	mcp        schemas.WhiteList
	candidates *schemas.ForwardCandidates
	nominated  []string
}

// newForwardCapture returns a capture for one request, or nil when m is nil (feature off).
func newForwardCapture(m *ProviderForwardMatcher, global *HeaderMatcher, mcp schemas.WhiteList) *forwardCapture {
	if m == nil {
		return nil
	}
	return &forwardCapture{matcher: m, global: global, mcp: mcp}
}

// observe looks at one header occurrence; name must be lowercased and owned by the caller (it is
// stored as is). A name that matches no list costs no allocation. Time O((1 + U + D) * L) for U
// union prefixes, D global denylist prefixes and name length L, plus O(M * L) for a name a list
// matches, which is checked against the M MCP allowlist entries. A Connection header costs
// O(len(value)) and allocates a copy of the value plus the slice of nominated names.
func (fc *forwardCapture) observe(name string, value []byte) {
	if name == "connection" {
		for token := range strings.SplitSeq(string(value), ",") {
			if token = strings.ToLower(strings.TrimSpace(token)); token != "" {
				fc.nominated = append(fc.nominated, token)
			}
		}
		return
	}
	if !fc.matcher.union.Matches(name) || schemas.IsForwardRefusedHeader(name) || fc.global.MatchesDenyNil(name) {
		return
	}
	mcpNamed, _ := matchMCPHeaderAllowlist(fc.mcp, name)
	if mcpNamed && !fc.matcher.union.Names(name) {
		return
	}
	if fc.candidates == nil {
		fc.candidates = schemas.NewForwardCandidates(4)
	}
	fc.candidates.Add(name, string(value))
	if mcpNamed {
		fc.candidates.MarkExactOnly(name)
	}
}

// finish returns the candidates, without any name the Connection header nominated, or nil. The
// nominations are indexed once; when none names a candidate the set is returned as is, and
// otherwise the surviving entries keep their value slices. O(N + C) for N nominations and C
// candidate names.
func (fc *forwardCapture) finish() *schemas.ForwardCandidates {
	if fc == nil {
		return nil
	}
	if fc.candidates == nil || len(fc.nominated) == 0 {
		return fc.candidates
	}
	nominated := make(map[string]struct{}, len(fc.nominated))
	for _, name := range fc.nominated {
		nominated[name] = struct{}{}
	}
	return fc.candidates.Without(nominated)
}

// CaptureForwardCandidates returns the client headers that some provider's forward_headers list
// may forward, or nil when there are none or m is nil. It drops names provider-level forwarding
// refuses (schemas.IsForwardRefusedHeader), names the global denylist matches, and names the
// request's Connection header nominates. A header an MCP client names is kept only when a list
// names it exactly, and is marked so that only an exact entry forwards it. Used by session
// ingresses (realtime, WebSocket); the HTTP request path captures inside its own header walk.
//
// Time O(H * (1 + U + D) * L) for H header occurrences, U union prefixes, D global denylist
// prefixes and name length L, plus O(M * L) per name a list matches for the M MCP allowlist
// entries. Every name is lowercased into a new string before matching, so each header occurrence
// allocates once even when it matches no list.
func CaptureForwardCandidates(m *ProviderForwardMatcher, global *HeaderMatcher, mcpAllowlist schemas.WhiteList, headers iter.Seq2[[]byte, []byte]) *schemas.ForwardCandidates {
	fc := newForwardCapture(m, global, mcpAllowlist)
	if fc == nil {
		return nil
	}
	for key, value := range headers {
		fc.observe(strings.ToLower(string(key)), value)
	}
	return fc.finish()
}

// CaptureSessionForwardCandidates captures provider-level forwarding candidates from the headers a
// realtime or WebSocket session presented at setup, keyed by lowercased name with each name's
// values in wire order, using the store's capture matcher and global filter. Nil when no provider
// has a list or nothing matches. The capture matcher is checked first, an atomic load, so with no
// list anywhere it takes no lock and allocates nothing. Names are visited in map order: the order
// of distinct names carries no meaning on the wire, and Connection nominations are applied after
// the walk. O(H * (1 + U) * L) for H header values.
func CaptureSessionForwardCandidates(store HandlerStore, headers map[string][]string) *schemas.ForwardCandidates {
	if store == nil || len(headers) == 0 {
		return nil
	}
	matcher := store.GetProviderForwardMatcher()
	if matcher == nil {
		return nil
	}
	fc := newForwardCapture(matcher, store.GetHeaderMatcher(), store.GetMCPHeaderCombinedAllowlist())
	for name, values := range headers {
		lower := strings.ToLower(name)
		for _, v := range values {
			fc.observe(lower, []byte(v))
		}
	}
	return fc.finish()
}

// MatchesDenyNil reports whether a lowercased name matches the global denylist; false for a nil
// matcher.
func (m *HeaderMatcher) MatchesDenyNil(headerName string) bool {
	if m == nil {
		return false
	}
	return m.deny.Matches(headerName)
}
