package credstore

import (
	"context"
	"fmt"
	"net/http"

	"github.com/maximhq/bifrost/core/callercreds"
	"github.com/maximhq/bifrost/core/schemas"
)

// perUserHeadersResolver handles MCPAuthTypePerUserHeaders: each caller's
// upstream API-key / signed-token headers are keyed by (auth_mode, identity,
// target) and resolved by the shared callercreds.HeadersResolver, which starts
// a submission flow on a miss or a stale schema. Its
// *schemas.CallerAuthRequiredError reaches MCP callers as a
// *schemas.MCPAuthRequiredError (Kind "headers") with the client's static
// header names added.
//
// ConnectionHeaders returns the user-submitted header values. Static admin
// headers are layered separately by AcquireClientConn via
// utils.StaticConfigHeaders (which excludes anything in
// config.PerUserHeaderKeys) so the connect-plugin gate never observes the
// caller's secret values.
//
// RequiresPerCallConnection is true: per-user-headers clients never hold a
// persistent upstream connection; AcquireClientConn opens a fresh ephemeral
// HTTP transport per call using the resolved user headers + plugin-mutated
// static headers.
type perUserHeadersResolver struct {
	provider schemas.MCPHeadersProvider
}

// ConnectionHeaders resolves the caller's own header values for config through the shared resolver.
func (r *perUserHeadersResolver) ConnectionHeaders(ctx *schemas.BifrostContext, config *schemas.MCPClientConfig) (http.Header, error) {
	headers, err := callercreds.NewHeadersResolver(r.provider).ConnectionHeaders(ctx, config.CredentialTarget())
	return headers, mcpAuthRequired(err, config)
}

func (r *perUserHeadersResolver) RequiresPerCallConnection() bool { return true }

// ForceRefresh is a no-op — user-submitted header credentials have nothing
// to refresh; a rejected header value requires a fresh submission, not a
// refresh.
func (r *perUserHeadersResolver) ForceRefresh(_ *schemas.BifrostContext, _ *schemas.MCPClientConfig) error {
	return nil
}

// AdminConnectionHeaders resolves the retained admin header credential (kept by
// addMCPClient and verifyMCPClientHeaders in transports/bifrost-http/handlers/mcp.go)
// for periodic tool-discovery refresh, with the same schema-drift and
// value-filtering checks the shared resolver applies to a caller's credential.
func (r *perUserHeadersResolver) AdminConnectionHeaders(ctx context.Context, config *schemas.MCPClientConfig) (http.Header, error) {
	if r.provider == nil {
		return nil, fmt.Errorf("per-user headers requires an MCPHeadersProvider but none is configured")
	}
	cred, err := r.provider.GetCredentialByMode(ctx, schemas.MCPAuthModeAdmin, "", config.CredentialTarget())
	if err != nil {
		return nil, fmt.Errorf("failed to load admin header credential for %s: %w", config.Name, err)
	}
	if missing := callercreds.MissingHeaderKeys(config.PerUserHeaderKeys, cred.Headers); len(missing) > 0 {
		return nil, fmt.Errorf("admin header credential for %s is missing required keys: %v", config.Name, missing)
	}
	return callercreds.HeaderValues(config.PerUserHeaderKeys, cred.Headers), nil
}

// TryAdminConnectionHeaders: see tryAdminHeadersOnce.
func (r *perUserHeadersResolver) TryAdminConnectionHeaders(ctx context.Context, config *schemas.MCPClientConfig, try func(http.Header) (rejected bool, err error)) error {
	return tryAdminHeadersOnce(ctx, config, r.AdminConnectionHeaders, try)
}

// adminHeaderKeyNames returns the names (no values) of static admin headers
// declared on the MCP client. Surfaced to the submission UI so the user can
// see what context will accompany their request without exposing the values.
func adminHeaderKeyNames(config *schemas.MCPClientConfig) []string {
	if config == nil || len(config.Headers) == 0 {
		return nil
	}
	names := make([]string, 0, len(config.Headers))
	for name := range config.Headers {
		names = append(names, name)
	}
	return names
}
