package schemas

import (
	"context"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"
)

// OauthProvider interface defines OAuth operations
type OAuth2Provider interface {
	// GetAccessToken retrieves the access token for a given oauth_config_id (server-level OAuth)
	GetAccessToken(ctx context.Context, oauthConfigID string) (string, error)

	// GetAdminAccessToken is GetAccessToken's admin-mode counterpart:
	// resolves the retained bootstrap-verification credential for a
	// per-user client's periodic tool-discovery refresh (see
	// ClientToolSyncer.performSync's per-user branch), rather than the
	// shared-mode production credential. Keyed by the MCP client ID, which
	// every retained admin credential carries.
	GetAdminAccessToken(ctx context.Context, mcpClientID string) (string, error)

	// ValidateToken checks if the token is still valid
	ValidateToken(ctx context.Context, oauthConfigID string) (bool, error)

	// RevokeToken revokes the OAuth token
	RevokeToken(ctx context.Context, oauthConfigID string) error

	// Per-user OAuth methods

	// GetUserAccessTokenByMode retrieves the upstream access token for a single
	// identity dimension determined by mode. No fallback chain — exactly one
	// identity column is queried. Filters status='active' so orphaned rows never
	// satisfy a lookup. identity is the user ID for MCPAuthModeUser, the VK row
	// ID for MCPAuthModeVK, and the raw session ID for MCPAuthModeSession.
	GetUserAccessTokenByMode(ctx context.Context, mode MCPAuthMode, identity, mcpClientID string) (string, error)

	// InitiateUserOAuthFlow creates or refreshes the per-user OAuth flow row
	// for a (mode, identity, mcp_client) binding and returns the auth landing
	// URL. flowMode tags the row's flow_mode and decides which identity column
	// gets populated from context (UserID for MCPAuthModeUser, the resolved VK
	// row ID for MCPAuthModeVK, the session ID for MCPAuthModeSession). For
	// MCPAuthModeUser flows where no UserID is available in context yet
	// (external MCP client OAuth init), the column is left NULL and stamped
	// at completion. origin names the dashboard page the sign-in starts from,
	// which the callback returns a signed-in caller to; "" for none. A reused
	// pending flow takes the origin of this initiation. Returns (flow
	// initiation details, flow row ID, error).
	InitiateUserOAuthFlow(ctx context.Context, oauthConfigID string, mcpClientID string, redirectURI string, flowMode MCPAuthMode, origin string) (*OAuth2FlowInitiation, string, error)

	// CompleteUserOAuthFlow handles the OAuth callback for a per-user flow.
	// Returns the caller and MCP client the new token was stored for, as the
	// flow row recorded them.
	CompleteUserOAuthFlow(ctx context.Context, state string, code string) (*UserOAuthCompletion, error)

	// RefreshAccessToken refreshes any MCP OAuth token — the single shared
	// client credential or a per-identity credential alike — looked up by the
	// token row's own primary-key ID. The one refresh path for every kind of
	// MCP OAuth credential; GetAccessToken and GetUserAccessTokenByMode both
	// funnel their lazy pre-flight refresh through this.
	RefreshAccessToken(ctx context.Context, tokenID string) error

	// ForceRefreshAccessToken unconditionally refreshes the MCP OAuth
	// credential backing config, bypassing whichever lazy ExpiresAt gate
	// GetAccessToken / GetUserAccessTokenByMode would otherwise apply. Used
	// when a live upstream call was rejected despite Bifrost's own expiry
	// bookkeeping still considering the credential valid: the local
	// bookkeeping is what's stale here, not necessarily the token, so the
	// gate that would normally skip a refresh has to be skipped too.
	//
	// Branches internally on config.AuthType:
	//   - MCPAuthTypeOauth resolves the shared token linked to
	//     config.OauthConfigID, the same lookup GetAccessToken performs.
	//   - MCPAuthTypePerUserOauth derives (mode, identity) from ctx via
	//     ctx.MCPAuthMode() / ctx.MCPIdentity(mode) and resolves the
	//     per-identity token, the same lookup GetUserAccessTokenByMode
	//     performs.
	//
	// Either branch ends by calling RefreshAccessToken once the underlying
	// token row is resolved — the one refresh path for every kind of MCP
	// OAuth credential.
	ForceRefreshAccessToken(ctx *BifrostContext, config *MCPClientConfig) error

	// Delegated token exchange methods (MCPAuthTypeTokenExchange)

	// TokenExchangeAvailable reports whether delegated token exchange can
	// run (a TokenExchangeIdPResolver is installed and Available). Consulted
	// by the create/update path to reject token_exchange clients that could
	// never resolve.
	TokenExchangeAvailable() bool

	// GetExchangedAccessToken returns an upstream access token for target,
	// exchanging the caller's identity-provider token
	// (BifrostContextKeyExchangeSubjectToken) for one scoped to
	// target.Config.Audience. Results are cached in memory per (auth mode,
	// identity, target kind, target ID) until shortly before expiry.
	// A request with no caller token that was authenticated through the
	// user's own sign-in exchanges the stored token instead (see
	// TokenExchangeIdPResolver.StoredSubjectToken).
	// Returns ErrExchangeSubjectTokenMissing when the request carried no
	// caller token and does not qualify for the stored one,
	// ErrStoredSignInExpired when it qualifies but the stored sign-in can no
	// longer produce one, ErrTokenExchangeUnavailable when no identity-provider
	// integration is configured, and *TokenExchangeRejectedError when the
	// provider refused the exchange.
	GetExchangedAccessToken(ctx *BifrostContext, target TokenExchangeTarget) (string, error)

	// GetClientCredentialsAccessToken returns the shared access token for config
	// (AuthType == client_credentials), minted with the client_credentials grant
	// and cached until shortly before it expires.
	GetClientCredentialsAccessToken(ctx context.Context, config *MCPClientConfig) (string, error)
}

// OauthConfig represents OAuth client configuration
type OAuth2Config struct {
	ID              string     `json:"id"`
	ClientID        *SecretVar `json:"client_id,omitempty"`        // Optional: Will be obtained via dynamic registration (RFC 7591) if not provided. Supports env./vault. references.
	ClientSecret    *SecretVar `json:"client_secret,omitempty"`    // Optional: For public clients using PKCE, or obtained via dynamic registration. Supports env./vault. references.
	AuthorizeURL    string     `json:"authorize_url,omitempty"`    // Optional: Will be discovered from ServerURL if not provided
	TokenURL        string     `json:"token_url,omitempty"`        // Optional: Will be discovered from ServerURL if not provided
	RegistrationURL *string    `json:"registration_url,omitempty"` // Optional: For dynamic client registration (RFC 7591), can be discovered
	RedirectURI     string     `json:"redirect_uri"`               // Required
	Scopes          []string   `json:"scopes,omitempty"`           // Optional: Can be discovered
	ServerURL       string     `json:"server_url"`                 // MCP server URL for OAuth discovery (required if URLs not provided)
	Resource        string     `json:"resource,omitempty"`         // Optional OAuth resource indicator (RFC 8707); omitted when empty
	UseDiscovery    bool       `json:"use_discovery,omitempty"`    // Deprecated: Discovery now happens automatically when URLs are missing

	UseClientMetadataDocument bool `json:"use_client_metadata_document,omitempty"` // Register with Bifrost's Client ID Metadata Document even if the server does not advertise support

	RequirePublicTarget bool   `json:"-"` // Server-set from the owning MCP client: OAuth requests may reach only public addresses
	ClientMetadataURL   string `json:"-"` // Server-set: Bifrost's Client ID Metadata Document URL
}

// AgentOAuthClientSpec says where an agent's authorization server is and
// which client to sign callers in with there. It is the agent's per-user OAuth
// settings plus the values Bifrost serves for agents.
type AgentOAuthClientSpec struct {
	AgentCardURL              string // the registration's card URL; the client is stored only while it and the settings below are current
	ResourceURL               string // the agent's URL, discovered from (RFC 9728) when no endpoint is given
	MetadataURL               string // authorization server metadata read instead of discovery
	AuthorizeURL              string
	TokenURL                  string
	RegistrationURL           *string
	Scopes                    []string
	Resource                  string
	ClientID                  *SecretVar
	ClientSecret              *SecretVar
	UseClientMetadataDocument bool
	ClientMetadataURL         string // Bifrost's agent Client ID Metadata Document
	ClientName                string
	RedirectURI               string
}

// OauthToken represents OAuth access and refresh tokens
type OAuth2Token struct {
	ID              string     `json:"id"`
	AccessToken     string     `json:"access_token"`
	RefreshToken    string     `json:"refresh_token"`
	TokenType       string     `json:"token_type"`
	ExpiresAt       time.Time  `json:"expires_at"`
	Scopes          []string   `json:"scopes"`
	LastRefreshedAt *time.Time `json:"last_refreshed_at,omitempty"`
}

// UserOAuthCompletion is what completing a per-user OAuth flow established: the
// caller the new token belongs to and the upstream it is for. MCPClientID is
// Upstream.ID for an MCP client and empty for an agent.
type UserOAuthCompletion struct {
	AuthMode    MCPAuthMode // the flow's mode, naming which identity keys the token
	Identity    string      // the user ID, the virtual key ID or the session ID, per AuthMode
	Upstream    UpstreamRef
	MCPClientID string
}

// OauthFlowInitiation represents the response when initiating an OAuth flow
type OAuth2FlowInitiation struct {
	OauthConfigID string    `json:"oauth_config_id"`
	AuthorizeURL  string    `json:"authorize_url"`
	State         string    `json:"state"`
	ExpiresAt     time.Time `json:"expires_at"`
}

// OAuth2TokenExchangeRequest represents the OAuth token exchange request
type OAuth2TokenExchangeRequest struct {
	GrantType    string `json:"grant_type"`
	Code         string `json:"code,omitempty"`
	RedirectURI  string `json:"redirect_uri,omitempty"`
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret,omitempty"`
	RefreshToken string `json:"refresh_token,omitempty"`
	CodeVerifier string `json:"code_verifier,omitempty"` // PKCE verifier for authorization_code grant
	Resource     string `json:"resource,omitempty"`      // OAuth resource indicator (RFC 8707)
}

// OAuth2TokenExchangeResponse represents the OAuth token exchange response
type OAuth2TokenExchangeResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token,omitempty"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int    `json:"expires_in"`
	Scope        string `json:"scope,omitempty"`
	// IssuedTokenType is set by RFC 8693 responses (e.g. the ID-JAG token type).
	IssuedTokenType string `json:"issued_token_type,omitempty"`
}

// How a client secret is sent to a token endpoint (UpstreamClientAuth.Method).
const (
	ClientSecretBasic = "client_secret_basic"
	ClientSecretPost  = "client_secret_post"
)

// UpstreamClientAuth is how Bifrost authenticates as an OAuth client at an
// upstream token endpoint: a client secret, or a private key signing an RFC 7523
// §2.2 client assertion (private_key_jwt).
type UpstreamClientAuth struct {
	ClientID          *SecretVar
	ClientSecret      *SecretVar
	Method            string // ClientSecretBasic or ClientSecretPost; empty follows the server's metadata, else Basic
	PrivateKey        *SecretVar
	KeyID             string
	SigningAlgorithm  string
	AssertionAudience string // empty: the token endpoint
}

// UsesPrivateKey reports whether a private key, not a secret, authenticates the client.
func (a UpstreamClientAuth) UsesPrivateKey() bool {
	return strings.TrimSpace(a.PrivateKey.GetValue()) != "" || a.PrivateKey.IsFromSecret()
}

// HasSecret reports whether a client secret is set. A whitespace-only value is not.
func (a UpstreamClientAuth) HasSecret() bool {
	return strings.TrimSpace(a.ClientSecret.GetValue()) != "" || a.ClientSecret.IsFromSecret()
}

// upstreamClientAuthFields names a config block's client authentication fields for error messages.
type upstreamClientAuthFields struct {
	block, secret, key, method, keyID, alg, audience string
}

// validate checks a secret or a private key, never both, and key settings only with a key.
func (a UpstreamClientAuth) validate(f upstreamClientAuthFields) error {
	hasSecret := a.HasSecret()
	if a.UsesPrivateKey() {
		if hasSecret {
			return fmt.Errorf("%s: set either %s or %s, not both", f.block, f.secret, f.key)
		}
		if a.Method != "" {
			return fmt.Errorf("%s.%s applies to %s, not %s", f.block, f.method, f.secret, f.key)
		}
	} else if a.KeyID != "" || a.SigningAlgorithm != "" || a.AssertionAudience != "" {
		return fmt.Errorf("%s.%s, %s and %s require %s", f.block, f.keyID, f.alg, f.audience, f.key)
	}
	switch a.Method {
	case "", ClientSecretBasic, ClientSecretPost:
	default:
		return fmt.Errorf("%s.%s must be empty, %q or %q", f.block, f.method, ClientSecretBasic, ClientSecretPost)
	}
	if a.Method != "" && !hasSecret {
		return fmt.Errorf("%s.%s requires %s", f.block, f.method, f.secret)
	}
	if aud := strings.TrimSpace(a.AssertionAudience); aud != "" && !IsHTTPSOrLoopbackURL(aud) {
		return fmt.Errorf("%s.%s must be an https URL", f.block, f.audience)
	}
	if alg := a.SigningAlgorithm; alg != "" && !slices.Contains(OAuthSigningAlgorithms, alg) {
		return fmt.Errorf("%s.%s must be one of %s", f.block, f.alg, strings.Join(OAuthSigningAlgorithms, ", "))
	}
	return nil
}

// IsHTTPSOrLoopbackURL reports whether raw is an https URL, or plain http on a
// loopback host for local testing. It checks only the URL: whether the host may
// be dialed is decided by the OAuth client's private-target guard.
func IsHTTPSOrLoopbackURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil {
		return false
	}
	switch u.Scheme {
	case "https":
		return true
	case "http":
		return isLoopbackHost(u.Hostname())
	}
	return false
}

// UpstreamKind names the kind of upstream a Bifrost-held OAuth credential is
// for. It scopes stored and cached credentials, so an MCP client and an agent
// that share an ID never share a token.
type UpstreamKind string

const (
	UpstreamKindMCPClient UpstreamKind = "mcp_client"
	UpstreamKindAgent     UpstreamKind = "agent"
)

// Label names an upstream of this kind in error messages, as
// "MCP client <name>" or "agent <name>".
func (k UpstreamKind) Label(name string) string {
	if k == UpstreamKindAgent {
		return "agent " + name
	}
	return "MCP client " + name
}

// UpstreamRef identifies one upstream: an MCP client by its client ID, or an
// agent by its name.
type UpstreamRef struct {
	Kind UpstreamKind
	ID   string
}

// MCPClientRef returns the reference to the MCP client with this client ID.
func MCPClientRef(clientID string) UpstreamRef {
	return UpstreamRef{Kind: UpstreamKindMCPClient, ID: clientID}
}

// AgentRef returns the reference to the agent with this name.
func AgentRef(name string) UpstreamRef {
	return UpstreamRef{Kind: UpstreamKindAgent, ID: name}
}
