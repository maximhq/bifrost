// Package callercreds resolves a caller's own credential (an OAuth token or a set of header
// values) for a schemas.CredentialTarget, and starts the flow that connects one when the caller
// has none. Any consumer that sends a request on a caller's behalf uses it: MCP clients wrap it
// with what only MCP needs, and other targets call it directly.
package callercreds

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/maximhq/bifrost/core/schemas"
)

// ErrNotConnected says the identity on the context holds no usable credential for a target. Only
// lookups that never start a flow return it; the others return the auth-required error instead.
var ErrNotConnected = errors.New("no usable credential is connected")

// ErrNoIdentity says the context carries no identity the target holds credentials under.
var ErrNoIdentity = errors.New("requires an identity")

// CallbackBaseURL returns Bifrost's own base URL for the request on ctx, from which flow pages
// and the OAuth callback are built, or "" when the request carries none.
//
// Trailing slashes are stripped: OAuth providers match redirect URIs exactly, so a doubled slash
// would break every per-user sign-in.
func CallbackBaseURL(ctx *schemas.BifrostContext) string {
	if base, ok := ctx.Value(schemas.BifrostContextKeyMCPCallbackBaseURL).(string); ok && base != "" {
		return strings.TrimRight(base, "/")
	}
	return ""
}

// OAuthRedirectURI returns the OAuth callback URL ("<base>/api/oauth/callback") for the request
// on ctx, or "" when the base URL is unavailable.
func OAuthRedirectURI(ctx *schemas.BifrostContext) string {
	base := CallbackBaseURL(ctx)
	if base == "" {
		return ""
	}
	return base + "/api/oauth/callback"
}

// subject names target in error messages.
func subject(target schemas.CredentialTarget) string {
	switch target.Kind {
	case schemas.CredentialTargetMCPClient:
		return "MCP server " + target.Name
	case schemas.CredentialTargetRelay:
		return "relay " + target.Name
	default:
		return target.Name
	}
}

// missingIdentityError is the refusal for a caller with no identity target accepts. It names the
// session header only when target accepts session-bound callers.
func missingIdentityError(authKind string, target schemas.CredentialTarget) error {
	if target.AllowsMode(schemas.MCPAuthModeSession) {
		return fmt.Errorf(
			"%s for %s %w: send a Virtual Key (x-bf-vk), authenticate as a user, or set x-bf-mcp-session-id to any opaque string you'll re-send on subsequent calls",
			authKind, target.Name, ErrNoIdentity,
		)
	}
	return fmt.Errorf("%s for %s %w: sign in, or send a Virtual Key (x-bf-vk)", authKind, target.Name, ErrNoIdentity)
}

// MissingHeaderKeys returns the names of any required header key that's absent or whose stored
// value is empty in storedHeaders.
//
// Both inputs are canonical (lowercase and trimmed): every write boundary canonicalizes header
// keys, so exact map lookup is correct here. Case-folding here would hide a missed write-side
// canonicalization rather than catch it.
func MissingHeaderKeys(required []string, storedHeaders map[string]string) []string {
	if len(storedHeaders) == 0 {
		return append([]string(nil), required...)
	}
	var missing []string
	for _, key := range required {
		if v, ok := storedHeaders[key]; !ok || v == "" {
			missing = append(missing, key)
		}
	}
	return missing
}

// HeaderValues builds the http.Header carrying the stored values of the required keys only, so a
// stored key the target no longer declares never reaches the wire. http.Header.Set restores the
// MIME-canonical spelling upstream servers expect.
func HeaderValues(required []string, storedHeaders map[string]string) http.Header {
	out := http.Header{}
	for _, key := range required {
		if v, ok := storedHeaders[key]; ok && v != "" {
			out.Set(key, v)
		}
	}
	return out
}
