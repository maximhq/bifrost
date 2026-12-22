package schemas

import (
	"fmt"
	"sort"
	"strings"
)

// MatchHeaderPattern reports whether a lowercased header name matches a pattern.
// Supports exact match, "*" (all), and a single trailing-wildcard prefix (e.g. "x-custom-*").
// The pattern is trimmed and lowercased before comparison; the header name is expected to
// already be lowercased by the caller.
func MatchHeaderPattern(headerName, pattern string) bool {
	pattern = strings.ToLower(strings.TrimSpace(pattern))
	if pattern == "" {
		return false
	}
	if pattern == "*" {
		return true
	}
	if prefix, ok := strings.CutSuffix(pattern, "*"); ok {
		return strings.HasPrefix(headerName, prefix)
	}
	return headerName == pattern
}

// HeaderPatternMatcher is an immutable compiled form of a header pattern list: exact names,
// trailing-wildcard prefixes ("x-team-*") and a bare "*". It is built once when a config
// changes and is safe for concurrent reads. A nil matcher matches nothing.
type HeaderPatternMatcher struct {
	exact    map[string]struct{}
	prefixes []string
	all      bool
}

// NewHeaderPatternMatcher compiles patterns into a HeaderPatternMatcher. Patterns are trimmed
// and lowercased; empty entries are skipped; duplicate prefixes and prefixes covered by a
// shorter one are dropped, so a match costs at most one map lookup and one HasPrefix per
// remaining prefix. Returns nil when no pattern remains.
// Time O(n log n * L) and space O(n) for n patterns of length at most L.
func NewHeaderPatternMatcher(patterns []string) *HeaderPatternMatcher {
	m := &HeaderPatternMatcher{}
	var prefixes []string
	for _, p := range patterns {
		lp := strings.ToLower(strings.TrimSpace(p))
		if lp == "" {
			continue
		}
		if lp == "*" {
			m.all = true
			continue
		}
		if prefix, ok := strings.CutSuffix(lp, "*"); ok {
			prefixes = append(prefixes, prefix)
			continue
		}
		if m.exact == nil {
			m.exact = make(map[string]struct{}, len(patterns))
		}
		m.exact[lp] = struct{}{}
	}
	if len(prefixes) > 0 {
		// In lexicographic order every prefix covered by a shorter one sorts directly after the
		// shortest prefix that covers it, so one comparison with the last kept entry drops
		// duplicates and covered prefixes.
		sort.Strings(prefixes)
		kept := prefixes[:0]
		for _, prefix := range prefixes {
			if len(kept) > 0 && strings.HasPrefix(prefix, kept[len(kept)-1]) {
				continue
			}
			kept = append(kept, prefix)
		}
		m.prefixes = kept
	}
	if !m.all && len(m.exact) == 0 && len(m.prefixes) == 0 {
		return nil
	}
	return m
}

// Matches reports whether a lowercased header name matches any pattern. Nil-safe.
// Time O(P * L) for P prefixes and name length L; no allocation.
func (m *HeaderPatternMatcher) Matches(name string) bool {
	if m == nil {
		return false
	}
	if m.all {
		return true
	}
	if _, ok := m.exact[name]; ok {
		return true
	}
	for _, prefix := range m.prefixes {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}

// Names reports whether the patterns list the lowercased name itself, not only a "*" or a
// prefix that covers it. Nil-safe; O(1).
func (m *HeaderPatternMatcher) Names(name string) bool {
	if m == nil {
		return false
	}
	_, ok := m.exact[name]
	return ok
}

// MatchesAll reports whether the patterns hold a bare "*". Nil-safe.
func (m *HeaderPatternMatcher) MatchesAll() bool {
	return m != nil && m.all
}

// NormalizeHeaderPatterns returns a new slice holding each pattern trimmed and lowercased,
// with empty entries dropped and the input left untouched. A "*" anywhere but the last
// character is an error. A nil input returns nil; any other input returns a non-nil slice.
func NormalizeHeaderPatterns(patterns []string) ([]string, error) {
	if patterns == nil {
		return nil, nil
	}
	out := make([]string, 0, len(patterns))
	for _, p := range patterns {
		lp := strings.ToLower(strings.TrimSpace(p))
		if lp == "" {
			continue
		}
		if idx := strings.Index(lp, "*"); idx != -1 && idx != len(lp)-1 {
			return nil, fmt.Errorf("invalid pattern %q: wildcard (*) is only supported at the end of a pattern", lp)
		}
		out = append(out, lp)
	}
	return out, nil
}

// forwardRefusedHeaders are header names provider-level forwarding never sends, whatever a
// provider's list says: credentials, gateway control, transport framing, content negotiation,
// hop-by-hop headers and the browser's Origin. It is the one set every forwarding layer reads:
// validation at write, capture and selection. Names starting with a forwardRefusedPrefixes entry
// are refused as well (see IsForwardRefusedHeader).
var forwardRefusedHeaders = map[string]struct{}{
	"authorization":             {},
	"api-key":                   {},
	"ocp-apim-subscription-key": {},
	"x-api-key":                 {},
	"x-goog-api-key":            {},
	"xi-api-key":                {},
	"cookie":                    {},
	"host":                      {},
	"content-length":            {},
	"content-type":              {}, // protocol-owned: the provider sets the body encoding and negotiation
	"content-encoding":          {},
	"accept-encoding":           {},
	"accept":                    {},
	"expect":                    {},
	"range":                     {},
	"proxy-authorization":       {},
	"proxy-authenticate":        {},
	"proxy-connection":          {},
	"connection":                {},
	"keep-alive":                {},
	"te":                        {},
	"trailer":                   {},
	"transfer-encoding":         {},
	"upgrade":                   {},
	"origin":                    {}, // the client's page origin; an upstream WebSocket dialer sets its own
	"a2a-notification-token":    {}, // the token an agent push callback authenticates to the gateway with
	"x-amz-security-token":      {}, // a client's AWS session credential; the gateway's SigV4 signer sets its own
}

// forwardRefusedPrefixes are name prefixes provider-level forwarding refuses whole: the gateway's
// own headers (x-bf-*, x-bifrost-*, which carry virtual keys, direct keys and temp and setup tokens)
// and the WebSocket handshake headers (sec-websocket-*), whose subprotocol can carry the client's
// gateway key.
var forwardRefusedPrefixes = []string{"x-bf-", "x-bifrost-", "sec-websocket-"}

// hasForwardRefusedPrefix reports whether a lowercased name, or a pattern prefix, starts with a
// refused prefix. O(R * L) for R refused prefixes; no allocation.
func hasForwardRefusedPrefix(name string) bool {
	for _, prefix := range forwardRefusedPrefixes {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}

// IsForwardRefusedHeader reports whether provider-level forwarding refuses a lowercased header
// name: a credential, a gateway (x-bf-*, x-bifrost-*) header, a WebSocket handshake
// (sec-websocket-*) header, Origin, a transport framing header or a hop-by-hop header. O(1) map
// lookup plus O(R * L) prefix checks; no allocation.
func IsForwardRefusedHeader(name string) bool {
	if _, ok := forwardRefusedHeaders[name]; ok {
		return true
	}
	return hasForwardRefusedPrefix(name)
}

// isHeaderTokenChar reports whether c may appear in an HTTP field name (RFC 9110 tchar).
func isHeaderTokenChar(c byte) bool {
	switch {
	case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		return true
	}
	return strings.IndexByte("!#$%&'*+-.^_`|~", c) >= 0
}

// ValidateForwardHeaderPatterns normalizes a provider's forward_headers list and returns a new,
// de-duplicated slice. It refuses a bare "*", a "*" that is not last, an entry that is not an HTTP
// field-name token, and any name provider-level forwarding refuses (IsForwardRefusedHeader),
// including a prefix entry that can only match refused names (one inside x-bf-*, x-bifrost-* or
// sec-websocket-*). A wildcard that merely covers a refused name, such as "auth*" or "sec-*", is
// accepted: refused names are dropped again on the real header name at capture and selection.
// An empty entry or one with surrounding whitespace is refused rather than trimmed or dropped,
// the same rule the config, Helm and OpenAPI schemas state for each item; names still fold to
// lowercase.
func ValidateForwardHeaderPatterns(patterns []string) ([]string, error) {
	for _, p := range patterns {
		if p == "" || strings.TrimSpace(p) != p {
			return nil, fmt.Errorf("invalid pattern %q: an entry must be a header name or prefix without surrounding whitespace", p)
		}
		// Raw bytes first: lowercasing maps some non-ASCII runes onto ASCII letters (the Kelvin
		// sign becomes "k"), which would let a name the schemas refuse pass the token check below.
		for i := 0; i < len(p); i++ {
			if !isHeaderTokenChar(p[i]) { // the token set includes '*'
				return nil, fmt.Errorf("invalid pattern %q: not an HTTP header name", p)
			}
		}
	}
	normalized, err := NormalizeHeaderPatterns(patterns)
	if err != nil {
		return nil, err
	}
	if normalized == nil {
		return nil, nil
	}
	out := make([]string, 0, len(normalized))
	seen := make(map[string]struct{}, len(normalized))
	for _, p := range normalized {
		if p == "*" {
			return nil, fmt.Errorf("invalid pattern %q: a bare wildcard would forward every client header", p)
		}
		name, isPrefix := strings.CutSuffix(p, "*")
		for i := 0; i < len(name); i++ {
			if !isHeaderTokenChar(name[i]) || name[i] == '*' {
				return nil, fmt.Errorf("invalid pattern %q: not an HTTP header name", p)
			}
		}
		if (!isPrefix && IsForwardRefusedHeader(name)) || hasForwardRefusedPrefix(name) {
			return nil, fmt.Errorf("invalid pattern %q: this header is never forwarded to providers", p)
		}
		if _, dup := seen[p]; dup {
			continue
		}
		seen[p] = struct{}{}
		out = append(out, p)
	}
	return out, nil
}

// RedactSensitiveHeaders replaces the value of every credential-bearing header
// (per IsSensitiveHeader) with RedactedAttrValue, keeping the key so header
// presence is still visible in telemetry. Mutates and returns the given map;
// safe on nil. Call this before exporting captured request headers to any
// observability backend, since FilterHeaders itself does no redaction.
func RedactSensitiveHeaders(headers map[string]string) map[string]string {
	for name := range headers {
		if IsSensitiveHeader(name) {
			headers[name] = RedactedAttrValue
		}
	}
	return headers
}

// FilterHeaders returns the subset of headers whose (lowercased) keys match any of the
// given patterns (exact name or wildcard like "x-custom-*" or "*"). Header keys are
// expected to already be lowercased by the capture layer. Returns nil when nothing matches.
func FilterHeaders(headers map[string]string, patterns []string) map[string]string {
	if len(headers) == 0 || len(patterns) == 0 {
		return nil
	}
	out := make(map[string]string)
	for name, value := range headers {
		for _, pattern := range patterns {
			if MatchHeaderPattern(name, pattern) {
				out[name] = value
				break
			}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// credentialQueryParams are credential query parameter names that IsSensitiveHeader does not name.
var credentialQueryParams = map[string]struct{}{
	"key": {}, "apikey": {}, "token": {}, "password": {}, "pwd": {}, "sig": {}, "signature": {},
	"x-amz-signature": {}, "x-amz-credential": {},
	// Azure Functions and API Management accept these keys in the URL as well as in a header.
	"x-functions-key": {}, "subscription-key": {},
}

// IsCredentialQueryParam reports whether a query parameter carries a credential: a name the header
// rules flag once "_" is read as "-", or a well-known credential parameter. Relay job validation and
// Relay Logs redaction share it, so a name refused on save is also masked in logs.
func IsCredentialQueryParam(name string) bool {
	normalized := strings.ReplaceAll(strings.ToLower(strings.TrimSpace(name)), "_", "-")
	if _, ok := credentialQueryParams[normalized]; ok {
		return true
	}
	if _, ok := credentialQueryParams[strings.ReplaceAll(normalized, "-", "")]; ok {
		return true
	}
	return IsSensitiveHeader(normalized)
}
