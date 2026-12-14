package schemas

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
)

var (
	// ErrTokenExchangeUnavailable means delegated token exchange cannot run:
	// no identity-provider integration with an exchange client is configured
	// (nil TokenExchangeIdPResolver, or Available() == false).
	ErrTokenExchangeUnavailable = errors.New("delegated token exchange is not available: identity-provider integration with an exchange client is not configured")
	// ErrExchangeSubjectTokenMissing means the request carried no caller
	// identity-provider token to use as the exchange subject.
	ErrExchangeSubjectTokenMissing = errors.New("no caller identity-provider token available to exchange")
	// ErrStoredSignInExpired means a request that qualified for the
	// stored-session fallback found no usable stored sign-in: the user has
	// none left, or it can no longer be renewed. Only signing in to Bifrost
	// again produces a new one.
	ErrStoredSignInExpired = errors.New("stored identity-provider sign-in has expired")
	// ErrTokenExchangeRefused matches a token endpoint's refusal that no retry
	// of the same request can change (a non-retryable 4xx), when the refusal is
	// not reported as a TokenExchangeRejectedError.
	ErrTokenExchangeRefused = errors.New("token endpoint refused the request")
)

// ExchangeSubjectTokenOmittedReason says why a request that presented an identity-provider token reached
// token-exchange resolution without one to exchange. Only the auth layer that handled the inbound
// credential knows the difference between a token it rejected and no token at all, and it records
// the rejection under BifrostContextKeyExchangeSubjectTokenOmitted so the refusal a caller reads back
// names the actual cause. A request with no record simply carried no token.
type ExchangeSubjectTokenOmittedReason string

const (
	// ExchangeSubjectTokenInvalid: the identity-provider token failed validation, so nothing verified
	// could be exchanged on the caller's behalf.
	ExchangeSubjectTokenInvalid ExchangeSubjectTokenOmittedReason = "rejected"
)

// TokenExchangeConfig configures delegated token exchange for one target,
// such as an MCP client with AuthType token_exchange: which resource the
// exchanged token must be scoped to, and the identity-provider application authorized to
// perform the exchange for that resource. The grant shape and the default
// token endpoint come from the deployment's identity-provider integration at
// exchange time; AuthorizationServerURL overrides the endpoint where that
// integration supports it.
type TokenExchangeConfig struct {
	// Audience is the resource identifier the identity provider scopes the
	// exchanged token to (e.g. "api://jira-mcp"). Required.
	Audience string `json:"audience"`
	// ClientID identifies the identity-provider application authorized to
	// perform exchanges for this audience — typically a dedicated
	// registration carrying the token-exchange (or on-behalf-of) grant,
	// separate from the SSO login application. Required unless
	// UseIdPCredentials is true, in which case this is ignored and the
	// SSO login application's own client ID is used instead. Supports
	// env./vault. references.
	ClientID *SecretVar `json:"client_id,omitempty"`
	// ClientSecret authenticates the exchange application. Omit for public
	// clients. Ignored when UseIdPCredentials is true. Supports env./vault.
	// references.
	ClientSecret *SecretVar `json:"client_secret,omitempty"`
	// UseIdPCredentials, when true (implied by the id_jag profile), performs
	// the exchange using the SSO login application's own client ID/secret
	// (from the deployment's configured identity-provider integration)
	// instead of ClientID / ClientSecret above, which are then ignored. Some providers require
	// this: Microsoft Entra ID's on-behalf-of grant only accepts an
	// assertion whose audience matches the exchanging application, and
	// Bifrost's own SSO login flow always requests a token self-audienced
	// to the SSO application — so for Entra, a dedicated exchange
	// application distinct from the SSO login app can never receive a
	// usable assertion, and this must be true. Providers with a
	// standalone RFC 8693 token-exchange grant (Okta, Auth0, Keycloak)
	// aren't bound by that constraint; a dedicated exchange application is
	// recommended for those, so this defaults to false.
	UseIdPCredentials bool `json:"use_idp_credentials,omitempty"`
	// Scopes optionally narrows the exchanged token; joined into the OAuth
	// scope parameter. Include "offline_access" (where the identity provider
	// supports it) to have exchanges issue refresh tokens, so a retained
	// exchanged credential can renew itself instead of expiring.
	Scopes []string `json:"scopes,omitempty"`
	// AuthorizationServerURL optionally overrides where the exchange request
	// is sent, for identity providers that bind an audience to a specific
	// authorization server distinct from the one used for SSO login (e.g.
	// Okta's per-resource Custom Authorization Servers). When empty, the
	// exchange is sent to the deployment's SSO login issuer, which is
	// correct for providers with a single tenant-wide token endpoint (Entra,
	// Auth0).
	AuthorizationServerURL *string `json:"authorization_server_url,omitempty"`

	// Profile selects how the upstream token is obtained: "" (direct) has the
	// identity provider issue it, and "id_jag" obtains an identity assertion
	// grant and redeems it at the resource's authorization server. No other
	// value is accepted. See IsIDJAG.
	Profile string `json:"profile,omitempty"`
	// The fields below configure the id_jag profile.
	Resource              string     `json:"resource,omitempty"`                // resource indicator sent to the IdP; omitted when empty
	ResourceTokenEndpoint *string    `json:"resource_token_endpoint,omitempty"` // upstream AS token endpoint; default discovered
	ResourceClientID      *SecretVar `json:"resource_client_id,omitempty"`      // Bifrost's client at the upstream AS
	ResourceClientSecret  *SecretVar `json:"resource_client_secret,omitempty"`  // omit for a public client
	// private_key_jwt at the upstream AS instead of a secret
	ResourcePrivateKey       *SecretVar `json:"resource_private_key,omitempty"`       // PEM RSA or EC key signing the client assertion
	ResourceKeyID            string     `json:"resource_key_id,omitempty"`            // kid header of the client assertion
	ResourceSigningAlgorithm string     `json:"resource_signing_algorithm,omitempty"` // default RS256; see OAuthSigningAlgorithms
	// Assertion aud; default the upstream token endpoint (Okta, Entra). Set the issuer for servers that require it.
	ResourceAssertionAudience string `json:"resource_assertion_audience,omitempty"`
	// How resource_client_secret is sent: client_secret_basic or client_secret_post; empty follows discovery, else Basic.
	ResourceClientAuthMethod string `json:"resource_client_auth_method,omitempty"`
}

// Token-exchange profiles (TokenExchangeConfig.Profile).
const (
	TokenExchangeProfileDirect = ""
	TokenExchangeProfileIDJAG  = "id_jag"
)

// IsIDJAG reports whether the config uses the Cross App Access (ID-JAG)
// profile: the identity provider issues an identity assertion for Audience,
// which the upstream's own authorization server exchanges for its token with
// the jwt-bearer grant.
func (c *TokenExchangeConfig) IsIDJAG() bool {
	return c != nil && c.Profile == TokenExchangeProfileIDJAG
}

// ExchangesAsSSOApplication reports whether leg one authenticates as the SSO
// login application. Always true for id_jag: the identity provider accepts the
// user's sign-in token only from the app it was issued to, so a dedicated
// exchange application cannot work there.
func (c *TokenExchangeConfig) ExchangesAsSSOApplication() bool {
	return c != nil && (c.UseIdPCredentials || c.IsIDJAG())
}

// ResourceTokenEndpointURL returns the trimmed resource_token_endpoint, or ""
// when unset.
func (c *TokenExchangeConfig) ResourceTokenEndpointURL() string {
	if c == nil || c.ResourceTokenEndpoint == nil {
		return ""
	}
	return strings.TrimSpace(*c.ResourceTokenEndpoint)
}

// ValidateProfile checks the profile name and the fields the id_jag profile
// needs. The direct profile's own requirements are validated by callers.
func (c *TokenExchangeConfig) ValidateProfile() error {
	if c == nil {
		return nil
	}
	switch c.Profile {
	case TokenExchangeProfileDirect:
		return nil
	case TokenExchangeProfileIDJAG:
		if strings.TrimSpace(c.ResourceClientID.GetValue()) == "" && !c.ResourceClientID.IsFromSecret() {
			return fmt.Errorf("token_exchange.resource_client_id is required for the id_jag profile")
		}
		if endpoint := c.ResourceTokenEndpointURL(); endpoint != "" && !IsHTTPSOrLoopbackURL(endpoint) {
			return fmt.Errorf("token_exchange.resource_token_endpoint must be an https URL")
		}
		return c.validateResourceClientAuth()
	}
	return fmt.Errorf("token_exchange.profile must be empty or %q", TokenExchangeProfileIDJAG)
}

// UsesResourcePrivateKey reports whether Bifrost authenticates to the upstream
// authorization server with private_key_jwt rather than a client secret.
func (c *TokenExchangeConfig) UsesResourcePrivateKey() bool {
	return c != nil && c.ResourceClientAuth().UsesPrivateKey()
}

// ResourceClientAuth returns how Bifrost authenticates at the upstream
// authorization server for the id_jag profile.
func (c *TokenExchangeConfig) ResourceClientAuth() UpstreamClientAuth {
	return UpstreamClientAuth{
		ClientID:          c.ResourceClientID,
		ClientSecret:      c.ResourceClientSecret,
		Method:            c.ResourceClientAuthMethod,
		PrivateKey:        c.ResourcePrivateKey,
		KeyID:             c.ResourceKeyID,
		SigningAlgorithm:  c.ResourceSigningAlgorithm,
		AssertionAudience: c.ResourceAssertionAudience,
	}
}

// validateResourceClientAuth checks the upstream client authentication: a
// secret or a private key, never both, and key settings only with a key.
func (c *TokenExchangeConfig) validateResourceClientAuth() error {
	return c.ResourceClientAuth().validate(upstreamClientAuthFields{
		block: "token_exchange", secret: "resource_client_secret", key: "resource_private_key", method: "resource_client_auth_method",
		keyID: "resource_key_id", alg: "resource_signing_algorithm", audience: "resource_assertion_audience",
	})
}

// DiffersFrom reports whether resolved's fields differ from c's, comparing
// audience, client_id, client_secret, authorization_server_url, and scopes
// (order-insensitive). Callers pass a fully-resolved value for resolved —
// e.g. an update API's redacted-value-preserve merge, or a
// config.json sync's "file value if declared, else keep stored" merge —
// not a raw partial declaration. A nil receiver always differs from a
// non-nil resolved value (first token_exchange config ever set on this
// target); resolved == nil never differs (nothing to compare against).
func (c *TokenExchangeConfig) DiffersFrom(resolved *TokenExchangeConfig) bool {
	if resolved == nil {
		return false
	}
	if c == nil {
		return true
	}
	if c.Audience != resolved.Audience {
		return true
	}
	if c.UseIdPCredentials != resolved.UseIdPCredentials {
		return true
	}
	if !c.ClientID.Equals(resolved.ClientID) {
		return true
	}
	if !c.ClientSecret.Equals(resolved.ClientSecret) {
		return true
	}
	existingURL, resolvedURL := "", ""
	if c.AuthorizationServerURL != nil {
		existingURL = *c.AuthorizationServerURL
	}
	if resolved.AuthorizationServerURL != nil {
		resolvedURL = *resolved.AuthorizationServerURL
	}
	if existingURL != resolvedURL {
		return true
	}
	if c.Profile != resolved.Profile || c.Resource != resolved.Resource ||
		!c.ResourceClientID.Equals(resolved.ResourceClientID) || !c.ResourceClientSecret.Equals(resolved.ResourceClientSecret) ||
		!c.ResourcePrivateKey.Equals(resolved.ResourcePrivateKey) || c.ResourceKeyID != resolved.ResourceKeyID ||
		c.ResourceSigningAlgorithm != resolved.ResourceSigningAlgorithm ||
		c.ResourceAssertionAudience != resolved.ResourceAssertionAudience || c.ResourceClientAuthMethod != resolved.ResourceClientAuthMethod ||
		c.ResourceTokenEndpointURL() != resolved.ResourceTokenEndpointURL() {
		return true
	}
	existingScopes := slices.Clone(c.Scopes)
	resolvedScopes := slices.Clone(resolved.Scopes)
	slices.Sort(existingScopes)
	slices.Sort(resolvedScopes)
	return !slices.Equal(existingScopes, resolvedScopes)
}

// Clone returns a deep copy of c, so a caller can change the copy's secrets
// and scopes without touching c. A nil c returns nil.
func (c *TokenExchangeConfig) Clone() *TokenExchangeConfig {
	if c == nil {
		return nil
	}
	clone := *c
	clone.ClientID = c.ClientID.Clone()
	clone.ClientSecret = c.ClientSecret.Clone()
	clone.Scopes = slices.Clone(c.Scopes)
	if c.AuthorizationServerURL != nil {
		url := *c.AuthorizationServerURL
		clone.AuthorizationServerURL = &url
	}
	if c.ResourceTokenEndpoint != nil {
		endpoint := *c.ResourceTokenEndpoint
		clone.ResourceTokenEndpoint = &endpoint
	}
	clone.ResourceClientID = c.ResourceClientID.Clone()
	clone.ResourceClientSecret = c.ResourceClientSecret.Clone()
	clone.ResourcePrivateKey = c.ResourcePrivateKey.Clone()
	return &clone
}

// HasMaskedSecrets reports whether any credential in c is a masked placeholder
// read back from an API response, which stands for a stored value rather than
// carrying one.
func (c *TokenExchangeConfig) HasMaskedSecrets() bool {
	if c == nil {
		return false
	}
	for _, secret := range []*SecretVar{c.ClientID, c.ClientSecret, c.ResourceClientID, c.ResourceClientSecret, c.ResourcePrivateKey} {
		if secret.IsMaskedPlaceholder() {
			return true
		}
	}
	return false
}

// RestoreMaskedSecretsFrom replaces each secret c carries as the masked
// placeholder a management read returns with stored's value, so an edit that
// sends a read back keeps the stored credentials.
func (c *TokenExchangeConfig) RestoreMaskedSecretsFrom(stored *TokenExchangeConfig) {
	if c == nil || stored == nil {
		return
	}
	restore := func(submitted **SecretVar, stored *SecretVar) {
		if (*submitted).IsMaskedPlaceholder() {
			*submitted = stored
		}
	}
	restore(&c.ClientID, stored.ClientID)
	restore(&c.ClientSecret, stored.ClientSecret)
	restore(&c.ResourceClientID, stored.ResourceClientID)
	restore(&c.ResourceClientSecret, stored.ResourceClientSecret)
	restore(&c.ResourcePrivateKey, stored.ResourcePrivateKey)
}

// ResourceTargetChangedFrom reports whether c sends the id_jag resource
// credential somewhere existing did not: a different audience (the token
// endpoint is discovered from it when resource_token_endpoint is unset),
// resource_token_endpoint or resource_assertion_audience. A stored resource
// secret or key was never paired with the new target, so an update that
// changes it must resend them.
func (c *TokenExchangeConfig) ResourceTargetChangedFrom(existing *TokenExchangeConfig) bool {
	if c == nil || existing == nil {
		return false
	}
	return c.ResourceTokenEndpointURL() != existing.ResourceTokenEndpointURL() ||
		strings.TrimSpace(c.ResourceAssertionAudience) != strings.TrimSpace(existing.ResourceAssertionAudience) ||
		strings.TrimSpace(c.Audience) != strings.TrimSpace(existing.Audience)
}

// ResourceCredentialResendError refuses an update to existing that changes where
// the id_jag resource credential is sent (see ResourceTargetChangedFrom) while
// keeping the stored secret or key through a masked placeholder: the stored
// credential was never paired with the new target. It returns nil for a nil c.
func (c *TokenExchangeConfig) ResourceCredentialResendError(existing *TokenExchangeConfig) error {
	if c == nil || !c.ResourceTargetChangedFrom(existing) {
		return nil
	}
	if c.ResourceClientSecret.IsMaskedPlaceholder() || c.ResourcePrivateKey.IsMaskedPlaceholder() {
		return errors.New("token_exchange.resource_client_secret and resource_private_key must be resent explicitly when audience, resource_token_endpoint or resource_assertion_audience changes")
	}
	return nil
}

// Validate checks c without network access: an audience, an exchange client ID
// unless the exchange runs as the SSO application, and the profile's own fields.
func (c *TokenExchangeConfig) Validate() error {
	if c == nil || strings.TrimSpace(c.Audience) == "" {
		return fmt.Errorf("token_exchange.audience is required")
	}
	if !c.ExchangesAsSSOApplication() && strings.TrimSpace(c.ClientID.GetValue()) == "" && !c.ClientID.IsFromSecret() {
		return fmt.Errorf("token_exchange.client_id is required unless use_idp_credentials is set")
	}
	return c.ValidateProfile()
}

// TokenExchangeTargetKind names what a delegated token exchange is made for.
// It scopes every cached exchange result, so an MCP client and an agent that
// share an ID never share a token.
type TokenExchangeTargetKind string

const (
	TokenExchangeTargetMCPClient TokenExchangeTargetKind = "mcp_client"
	TokenExchangeTargetAgent     TokenExchangeTargetKind = "agent"
)

// Label names a target of this kind in error messages, as "MCP client <name>"
// or "agent <name>".
func (k TokenExchangeTargetKind) Label(name string) string {
	if k == TokenExchangeTargetAgent {
		return "agent " + name
	}
	return "MCP client " + name
}

// TokenExchangeTarget is one upstream a delegated token exchange is made for:
// its kind and ID scope the cached results, Name labels errors, and Config says
// what to exchange for. RequirePublicTarget restricts the exchange's outbound
// calls to public addresses.
type TokenExchangeTarget struct {
	Kind                TokenExchangeTargetKind
	ID                  string
	Name                string
	Config              *TokenExchangeConfig
	RequirePublicTarget bool
}

// TokenExchangeRejectedError reports that the identity provider refused a
// delegated token exchange: the subject token was invalid or revoked, the
// exchange client lacks permission for the audience, or the grant is
// disabled. Detail carries the provider's error/error_description body for
// display; it never contains tokens.
type TokenExchangeRejectedError struct {
	Detail string
	// SubjectRejected reports that the provider answered invalid_grant, which
	// for an exchange names the subject token: invalid, expired or revoked.
	// False means it refused the exchange client instead (invalid_client,
	// unauthorized_client, or a bare 401), which no new subject token fixes.
	SubjectRejected bool
}

func (e *TokenExchangeRejectedError) Error() string {
	return "identity provider rejected the token exchange: " + e.Detail
}

// TokenExchangeGrantShape selects the wire form of a delegated token
// exchange request; identity providers differ on the grant they expose.
type TokenExchangeGrantShape string

const (
	// TokenExchangeGrantRFC8693 is the standard token-exchange grant
	// (grant_type=urn:ietf:params:oauth:grant-type:token-exchange, RFC 8693).
	TokenExchangeGrantRFC8693 TokenExchangeGrantShape = "rfc8693"
	// TokenExchangeGrantJWTBearerOBO is the jwt-bearer on-behalf-of variant
	// (grant_type=urn:ietf:params:oauth:grant-type:jwt-bearer with
	// requested_token_use=on_behalf_of) used by identity providers that do
	// not expose the RFC 8693 grant.
	TokenExchangeGrantJWTBearerOBO TokenExchangeGrantShape = "jwt_bearer_obo"
)

// TokenExchangeIdP is the identity-provider side of one delegated token
// exchange call: where to send it and which grant shape to use. The client
// credentials authorized to perform the exchange normally live on each
// target's own token_exchange block, not here — IdPClientID/IdPClientSecret
// below are the one exception.
type TokenExchangeIdP struct {
	TokenEndpoint string
	GrantShape    TokenExchangeGrantShape
	// IdPClientID and IdPClientSecret are the SSO login application's own
	// credentials, from the deployment's identity-provider integration.
	// Populated only to satisfy TokenExchangeConfig.UseIdPCredentials —
	// see that field's doc comment for why some providers (Microsoft Entra
	// ID) require reusing the SSO application itself rather than a
	// dedicated exchange application. Resolver implementations may leave
	// these empty if UseIdPCredentials is never set to true for any client
	// they serve.
	IdPClientID     string
	IdPClientSecret string
}

// TokenExchangeIdPResolver supplies the identity-provider details for
// delegated token exchange. Implementations
// derive the token endpoint and grant shape from the deployment's
// identity-provider integration. A nil resolver, or Available() == false,
// means delegated token exchange is unavailable: saving a token_exchange
// config is refused and existing ones fail resolution.
type TokenExchangeIdPResolver interface {
	// Available reports whether delegated token exchange can run: an
	// identity-provider integration is configured.
	Available() bool

	// Resolve returns the endpoint and grant shape for exchanges made with
	// config — implementations should honor its authorization-server
	// override (config.AuthorizationServerURL) where the provider supports one, falling back to the deployment's
	// default identity-provider integration otherwise. Called per exchange
	// (implementations should cache discovery internally) so provider
	// reconfiguration takes effect without restarts.
	Resolve(ctx context.Context, config *TokenExchangeConfig) (*TokenExchangeIdP, error)

	// StoredSubjectToken returns the identity-provider access token stored
	// from userID's own sign-in, the subject for a request that carried no
	// token of its own (the stored-session fallback). Implementations refresh
	// it first when it has expired or is about to. rejected reports that the
	// identity provider just declined the token this method returned as a
	// subject (TokenExchangeRejectedError.SubjectRejected): the implementation
	// refreshes it when a refresh could help, and returns the current token
	// unchanged when it cannot. Returns ErrStoredSignInExpired when only a new
	// sign-in can produce a token.
	StoredSubjectToken(ctx context.Context, userID string, rejected bool) (string, error)
}

// Subject token types for the id_jag profile's identity-provider exchange.
const (
	TokenTypeIDToken      = "urn:ietf:params:oauth:token-type:id_token"
	TokenTypeRefreshToken = "urn:ietf:params:oauth:token-type:refresh_token"
)

// IDJAGSubjectToken is the user's identity-provider credential an ID-JAG is
// requested with. Identity providers accept only an ID token or a refresh
// token issued to the requesting (SSO) application, never an access token.
// SECURITY: live credential - never log Token.
type IDJAGSubjectToken struct {
	Token     string
	TokenType string // TokenTypeIDToken or TokenTypeRefreshToken
}

// IDJAGSubjectResolver is optionally implemented by a TokenExchangeIdPResolver
// to supply a user's ID-JAG subject for the id_jag profile from their stored
// SSO session. IDJAGSubjectForUser returns ErrExchangeSubjectTokenMissing when
// the user has no usable session; IsIDJAGUserActive reports whether the user
// is still an active Bifrost user, checked before a retained admin credential
// is renewed in their name.
type IDJAGSubjectResolver interface {
	IDJAGSubjectForUser(ctx context.Context, userID string) (*IDJAGSubjectToken, error)
	IsIDJAGUserActive(ctx context.Context, userID string) (bool, error)
}
