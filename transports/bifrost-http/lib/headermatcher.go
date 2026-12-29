package lib

import (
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
