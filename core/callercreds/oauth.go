package callercreds

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/maximhq/bifrost/core/schemas"
)

// OAuthResolver resolves the caller's own OAuth token for a per-user OAuth target. A caller with
// no usable token gets a *schemas.CallerAuthRequiredError naming a fresh sign-in flow.
type OAuthResolver struct {
	provider schemas.OAuth2Provider
}

// NewOAuthResolver returns a resolver over provider. A nil provider makes every call fail with a
// configuration error.
func NewOAuthResolver(provider schemas.OAuth2Provider) *OAuthResolver {
	return &OAuthResolver{provider: provider}
}

// ConnectionHeaders returns the Authorization header carrying the token the caller on ctx holds for
// target. When the caller has no token, or one that can no longer be used, it starts (or reuses)
// the caller's sign-in flow and returns a *schemas.CallerAuthRequiredError with its URL.
func (r *OAuthResolver) ConnectionHeaders(ctx *schemas.BifrostContext, target schemas.CredentialTarget) (http.Header, error) {
	if r == nil || r.provider == nil {
		return nil, fmt.Errorf("per-user OAuth requires an OAuth2Provider but none is configured")
	}
	mode, identity := target.CallerIdentity(ctx)
	if identity == "" {
		return nil, missingIdentityError("per-user OAuth", target)
	}

	accessToken, err := r.provider.GetUserAccessTokenByMode(ctx, mode, identity, target)
	// ErrOAuth2TokenNotFound (no row) and ErrOAuth2TokenExpired (a row with no usable token) both
	// mean the caller signs in again.
	if err != nil && !errors.Is(err, schemas.ErrOAuth2TokenNotFound) && !errors.Is(err, schemas.ErrOAuth2TokenExpired) {
		return nil, fmt.Errorf("failed to get user access token for %s: %w", subject(target), err)
	}
	if err != nil {
		return nil, r.authRequired(ctx, target, mode)
	}

	headers := http.Header{}
	headers.Set("Authorization", "Bearer "+accessToken)
	return headers, nil
}

// authRequired starts the caller's sign-in flow for target and returns the error that points them
// at it. Starting a flow grants nothing: the browser step checks the flow's recorded identity
// before the upstream authorize URL is revealed, and the callback binds the token to that identity.
func (r *OAuthResolver) authRequired(ctx *schemas.BifrostContext, target schemas.CredentialTarget, mode schemas.MCPAuthMode) error {
	if target.OauthConfigID == "" {
		return fmt.Errorf("per-user OAuth requires an OAuth config but %s has none", subject(target))
	}
	redirectURI := OAuthRedirectURI(ctx)
	if redirectURI == "" {
		return fmt.Errorf("per-user OAuth requires a redirect URI but none is available in context")
	}
	flowInitiation, sessionID, err := r.provider.InitiateUserOAuthFlow(ctx, target.OauthConfigID, target, redirectURI, mode, "", "")
	if err != nil {
		return fmt.Errorf("failed to initiate per-user OAuth flow for %s: %w", target.Name, err)
	}
	message := fmt.Sprintf("Authentication required for %s. Visit %s to connect your account.", target.Name, flowInitiation.AuthorizeURL)
	if schemas.MCPAuthURLHasTempTokenFragment(flowInitiation.AuthorizeURL) {
		message += schemas.MCPAuthTempTokenReminder
	}
	return &schemas.CallerAuthRequiredError{
		Target:       target,
		Kind:         schemas.MCPAuthRequiredKindOAuth,
		AuthorizeURL: flowInitiation.AuthorizeURL,
		SessionID:    sessionID,
		Message:      message,
	}
}

// StoredHeaders is ConnectionHeaders for background work with nobody waiting to sign in: it
// returns the identity's token when one is usable and ErrNotConnected otherwise, and
// never starts a flow.
func (r *OAuthResolver) StoredHeaders(ctx *schemas.BifrostContext, target schemas.CredentialTarget) (http.Header, error) {
	if r == nil || r.provider == nil {
		return nil, fmt.Errorf("per-user OAuth requires an OAuth2Provider but none is configured")
	}
	mode, identity := target.CallerIdentity(ctx)
	if identity == "" {
		return nil, missingIdentityError("per-user OAuth", target)
	}
	accessToken, err := r.provider.GetUserAccessTokenByMode(ctx, mode, identity, target)
	if errors.Is(err, schemas.ErrOAuth2TokenNotFound) || errors.Is(err, schemas.ErrOAuth2TokenExpired) {
		return nil, fmt.Errorf("%w for %s", ErrNotConnected, subject(target))
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get user access token for %s: %w", subject(target), err)
	}
	headers := http.Header{}
	headers.Set("Authorization", "Bearer "+accessToken)
	return headers, nil
}

// ForceRefresh refreshes the token the caller on ctx holds for target whatever its recorded
// expiry, for a call the upstream rejected with it.
func (r *OAuthResolver) ForceRefresh(ctx *schemas.BifrostContext, target schemas.CredentialTarget) error {
	if r == nil || r.provider == nil {
		return fmt.Errorf("per-user OAuth requires an OAuth2Provider but none is configured")
	}
	return r.provider.ForceRefreshUserAccessToken(ctx, target)
}
