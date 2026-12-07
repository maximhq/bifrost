package agent

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/maximhq/bifrost/core/schemas"
	"golang.org/x/net/http/httpguts"
)

// callerHeaderPolicy is a registration's caller header allowlist and denylist.
// It applies only to headers the caller sent, never to the credentials and
// protocol headers the gateway sets itself. A nil policy forwards every caller
// header the global denylist allows, which is what the default lists do.
type callerHeaderPolicy struct {
	allowed schemas.WhiteList
	denied  schemas.BlackList
	// lifted holds the globally denied headers a plain allowlist entry names.
	lifted []string
}

// newCallerHeaderPolicy compiles a registration's lists, returning nil for the
// defaults (allow ["*"], deny nothing) so the default request path stays a nil
// check. A nil allowlist counts as the default.
func newCallerHeaderPolicy(allowed schemas.WhiteList, denied schemas.BlackList) *callerHeaderPolicy {
	if (allowed == nil || allowed.IsUnrestricted()) && len(denied) == 0 {
		return nil
	}
	if allowed == nil {
		allowed = schemas.WhiteList{"*"}
	}
	policy := &callerHeaderPolicy{allowed: slices.Clone(allowed), denied: slices.Clone(denied)}
	for _, entry := range allowed {
		canonical := http.CanonicalHeaderKey(entry)
		if isPlainHeaderEntry(entry) && globalDeniedCallerHeader(canonical) {
			policy.lifted = append(policy.lifted, canonical)
		}
	}
	return policy
}

// liftedOnly returns the policy the HTTP upstream transport applies to the
// request the SDK built: every header passes except the globally denied ones
// the allowlist did not lift. The lists themselves were already applied to the
// caller's headers, and the SDK's own headers are not the caller's to filter.
func (p *callerHeaderPolicy) liftedOnly() *callerHeaderPolicy {
	if p == nil || len(p.lifted) == 0 {
		return nil
	}
	return &callerHeaderPolicy{allowed: schemas.WhiteList{"*"}, lifted: p.lifted}
}

// forwards reports whether a caller header that is not hop-by-hop reaches the
// upstream agent. The denylist wins over the allowlist; the global denylist
// applies unless a plain allowlist entry lifted the header. A2A-Extensions is a
// protocol header, so neither list affects it.
func (p *callerHeaderPolicy) forwards(header string) bool {
	if p == nil {
		return !globalDeniedCallerHeader(header)
	}
	if strings.EqualFold(header, a2a.SvcParamExtensions) {
		return true
	}
	if p.denied.IsBlocked(header) || !p.allowed.IsAllowed(header) {
		return false
	}
	return !globalDeniedCallerHeader(header) || slices.Contains(p.lifted, header)
}

// ValidateCallerHeaderLists checks a registration's caller header lists. Both
// follow MCP's list rules ("*" alone, no duplicates, compiling regex: entries)
// and plain entries must be valid header names. The allowlist cannot name a
// header that is never forwarded: hop-by-hop headers and x-bf-vk.
func ValidateCallerHeaderLists(allowed schemas.WhiteList, denied schemas.BlackList) error {
	if err := allowed.Validate(); err != nil {
		return fmt.Errorf("allowed_caller_headers: %w", err)
	}
	if err := denied.Validate(); err != nil {
		return fmt.Errorf("denied_caller_headers: %w", err)
	}
	for _, entry := range allowed {
		if !isPlainHeaderEntry(entry) {
			continue
		}
		if !httpguts.ValidHeaderFieldName(entry) {
			return fmt.Errorf("allowed_caller_headers: %q is not a valid header name", entry)
		}
		if strings.EqualFold(entry, "x-bf-vk") {
			return errors.New("allowed_caller_headers cannot include x-bf-vk; use forward_accepted_credential to forward the caller's credential")
		}
		if hopByHopHeader(http.CanonicalHeaderKey(entry), nil) {
			return fmt.Errorf("allowed_caller_headers cannot include the hop-by-hop header %q", entry)
		}
	}
	for _, entry := range denied {
		if isPlainHeaderEntry(entry) && !httpguts.ValidHeaderFieldName(entry) {
			return fmt.Errorf("denied_caller_headers: %q is not a valid header name", entry)
		}
	}
	return nil
}

// isPlainHeaderEntry reports whether a list entry names one header exactly.
func isPlainHeaderEntry(entry string) bool {
	return entry != "*" && !schemas.IsRegexEntry(entry)
}

// hopByHopHeader reports headers that belong to the downstream connection
// rather than the upstream one, including those the request's Connection
// header names.
func hopByHopHeader(header string, connectionTokens map[string]bool) bool {
	if connectionTokens[header] {
		return true
	}
	switch header {
	case "Connection", "Keep-Alive", "Proxy-Authenticate", "Proxy-Connection", "Te", "Trailer", "Transfer-Encoding", "Upgrade":
		return true
	}
	return false
}

// globalDeniedCallerHeader reports the caller headers Bifrost withholds unless
// an agent's allowlist names them: cookies and proxy credentials.
func globalDeniedCallerHeader(header string) bool {
	return strings.EqualFold(header, "Cookie") || strings.EqualFold(header, "Proxy-Authorization")
}
