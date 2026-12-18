package credstore

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/maximhq/bifrost/core/callercreds"
	"github.com/maximhq/bifrost/core/schemas"
)

// perUserOAuthResolver handles MCPAuthTypePerUserOauth: each caller's
// upstream token is keyed by (auth_mode, identity, target) and resolved by the
// shared callercreds.OAuthResolver, which starts a sign-in flow on a miss. Its
// *schemas.CallerAuthRequiredError reaches MCP callers as a
// *schemas.MCPAuthRequiredError.
//
// ConnectionHeaders returns only the Authorization header — static config
// headers are layered separately by AcquireClientConn / clientmanager via
// utils.StaticConfigHeaders so the connect-plugin gate never observes the
// bearer token.
//
// RequiresPerCallConnection is true: per-user OAuth clients never hold a
// persistent upstream connection; AcquireClientConn opens a fresh ephemeral
// HTTP transport per call using the resolved Bearer + plugin-mutated static
// headers.
//
// The admin bootstrap token and the last-user stand-in are MCP-only and stay
// here.
type perUserOAuthResolver struct {
	provider schemas.OAuth2Provider
}

// ConnectionHeaders resolves the caller's own token for config through the shared resolver.
func (r *perUserOAuthResolver) ConnectionHeaders(ctx *schemas.BifrostContext, config *schemas.MCPClientConfig) (http.Header, error) {
	headers, err := callercreds.NewOAuthResolver(r.provider).ConnectionHeaders(ctx, config.CredentialTarget())
	return headers, mcpAuthRequired(err, config)
}

func (r *perUserOAuthResolver) RequiresPerCallConnection() bool { return true }

// ForceRefresh unconditionally refreshes the caller's per-identity token,
// bypassing GetUserAccessTokenByMode's ExpiresAt gate. Resolution ((mode,
// identity) from ctx, the provider-availability check) now happens entirely
// inside the provider — see schemas.OAuth2Provider.ForceRefreshAccessToken.
func (r *perUserOAuthResolver) ForceRefresh(ctx *schemas.BifrostContext, config *schemas.MCPClientConfig) error {
	if r.provider == nil {
		return fmt.Errorf("per-user OAuth requires an OAuth2Provider but none is configured")
	}
	return r.provider.ForceRefreshAccessToken(ctx, config)
}

// AdminConnectionHeaders resolves the retained admin bootstrap token (see
// GetAdminAccessToken's doc comment) for periodic tool-discovery refresh.
func (r *perUserOAuthResolver) AdminConnectionHeaders(ctx context.Context, config *schemas.MCPClientConfig) (http.Header, error) {
	headers, _, err := r.adminHeaders(ctx, config, 0)
	return headers, err
}

// adminHeaders resolves the admin token's headers. last_user_credential: a dead or absent admin
// credential is stood in for by a recent caller's sign-in (standIn true), passing over the first
// skip usable ones. The provider applies the global setting.
func (r *perUserOAuthResolver) adminHeaders(ctx context.Context, config *schemas.MCPClientConfig, skip int) (headers http.Header, standIn bool, err error) {
	if r.provider == nil {
		return nil, false, fmt.Errorf("per-user OAuth requires an OAuth2Provider but none is configured")
	}
	if config.OauthConfigID == nil || *config.OauthConfigID == "" {
		return nil, false, fmt.Errorf("per-user OAuth client %q has no linked oauth config", config.Name)
	}
	accessToken, err := r.provider.GetAdminAccessToken(ctx, config.ID)
	if err != nil && config.LastUserCredential != schemas.MCPLastUserCredentialDisabled && (errors.Is(err, schemas.ErrOAuth2TokenExpired) || errors.Is(err, schemas.ErrOAuth2TokenNotFound)) {
		if userToken, userErr := r.provider.GetLastUserAccessToken(ctx, config.ID, config.LastUserCredential, skip); userErr == nil {
			accessToken, err, standIn = userToken, nil, true
		} else if ctxErr := ctx.Err(); ctxErr != nil {
			// The caller stopped waiting: that, not the dead admin credential, is why there is no token.
			return nil, false, ctxErr
		}
	}
	if err != nil {
		return nil, false, fmt.Errorf("failed to get admin access token for MCP server %s: %w", config.Name, err)
	}
	return bearerHeader(accessToken), standIn, nil
}

// TryAdminConnectionHeaders hands try the admin credential's headers. While try reports a stand-in
// sign-in rejected by the MCP server, it gets the sign-in before it, until the provider has none left.
func (r *perUserOAuthResolver) TryAdminConnectionHeaders(ctx context.Context, config *schemas.MCPClientConfig, try func(http.Header) (rejected bool, err error)) error {
	var rejection error
	for skip := 0; ; skip++ {
		headers, standIn, err := r.adminHeaders(ctx, config, skip)
		if err != nil {
			if rejection != nil && ctx.Err() == nil {
				return rejection
			}
			return err
		}
		rejected, tryErr := try(headers)
		if tryErr == nil || !rejected || !standIn || ctx.Err() != nil {
			return tryErr
		}
		rejection = tryErr
	}
}
