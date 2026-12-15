package schemas

import (
	"errors"
	"slices"
	"time"
)

type AcceptedBifrostCredential struct {
	Header string
	Value  string
}

// AgentGatewayAuthPolicy lets the core Agent Gateway describe downstream
// authentication in generated gateway cards without importing transport or
// configuration packages. The transport layer supplies it at manager
// construction so card generation stays consistent with the live HTTP
// authentication behavior. The generated card always advertises the
// bifrostVirtualKey scheme because the gateway always accepts a Bifrost virtual
// key; the policy only controls whether that credential is required.
type AgentGatewayAuthPolicy struct {
	// EnforceAuthentication is read at card-generation time rather than
	// captured once, because enforce_auth_on_inference is reconfigurable at
	// runtime. A nil func means authentication is optional, so the virtual-key
	// scheme is advertised but not required.
	EnforceAuthentication func() bool
}

// UpstreamAuth configures authentication and TLS for one upstream endpoint.
// Agent Gateway supports only shared, noninteractive credentials.
type UpstreamAuth struct {
	Type            MCPAuthType          `json:"type"`
	Headers         map[string]SecretVar `json:"headers,omitempty"`
	OAuth           *UpstreamOAuthConfig `json:"oauth,omitempty"`
	TokenExchange   *TokenExchangeConfig `json:"token_exchange,omitempty"` // runtime auth only
	PerUserOAuth    *AgentPerUserOAuth   `json:"per_user_oauth,omitempty"` // runtime auth only
	SecuritySchemes []string             `json:"security_schemes,omitempty"`
	Advanced        bool                 `json:"advanced,omitempty"`
	TLS             *UpstreamTLSConfig   `json:"tls,omitempty"`
}

// UpstreamOAuthConfig configures a shared OAuth client-credentials grant.
type UpstreamOAuthConfig struct {
	ProviderURL  string     `json:"provider_url,omitempty"`
	DiscoveryURL string     `json:"discovery_url,omitempty"`
	TokenURL     string     `json:"token_url,omitempty"`
	ClientID     *SecretVar `json:"client_id"`
	ClientSecret *SecretVar `json:"client_secret"`
	Scopes       []string   `json:"scopes,omitempty"`
	Resource     string     `json:"resource,omitempty"`
}

// AgentPerUserOAuth configures per_user_oauth runtime auth: each caller signs
// in at the agent's authorization server and is forwarded with their own token.
// The field names are those of an MCP client's oauth_config. Endpoints left
// empty are read from AuthorizationServerMetadataURL or discovered from the
// agent; without a client ID the client is registered at the first sign-in.
type AgentPerUserOAuth struct {
	ClientID                       *SecretVar `json:"client_id,omitempty"`
	ClientSecret                   *SecretVar `json:"client_secret,omitempty"`
	AuthorizeURL                   string     `json:"authorize_url,omitempty"`
	TokenURL                       string     `json:"token_url,omitempty"`
	RegistrationURL                string     `json:"registration_url,omitempty"`
	Scopes                         []string   `json:"scopes,omitempty"`
	Resource                       string     `json:"resource,omitempty"`
	UseClientMetadataDocument      bool       `json:"use_client_metadata_document,omitempty"`
	AuthorizationServerMetadataURL string     `json:"authorization_server_metadata_url,omitempty"`
}

// Clone returns a deep copy of c.
func (c *AgentPerUserOAuth) Clone() *AgentPerUserOAuth {
	if c == nil {
		return nil
	}
	clone := *c
	clone.ClientID = c.ClientID.Clone()
	clone.ClientSecret = c.ClientSecret.Clone()
	clone.Scopes = slices.Clone(c.Scopes)
	return &clone
}

// DiffersFrom reports whether other changes any input of c, so the client
// prepared from c no longer applies. A nil block reads as an empty one, and
// scopes compare in any order, as the config hash sorts them.
func (c *AgentPerUserOAuth) DiffersFrom(other *AgentPerUserOAuth) bool {
	if c == nil {
		c = &AgentPerUserOAuth{}
	}
	if other == nil {
		other = &AgentPerUserOAuth{}
	}
	return !c.ClientID.Equals(other.ClientID) || !c.ClientSecret.Equals(other.ClientSecret) ||
		c.AuthorizeURL != other.AuthorizeURL || c.TokenURL != other.TokenURL || c.RegistrationURL != other.RegistrationURL ||
		!sameScopes(c.Scopes, other.Scopes) || c.Resource != other.Resource ||
		c.UseClientMetadataDocument != other.UseClientMetadataDocument ||
		c.AuthorizationServerMetadataURL != other.AuthorizationServerMetadataURL
}

// CredentialResendError refuses an update to stored that changes where the
// client secret is sent (authorize_url, token_url, registration_url or
// authorization_server_metadata_url, compared as DiffersFrom compares them, or
// the agent's card URL, from which endpoints left empty are discovered, as
// agentCardMoved reports) while keeping the stored client_secret through a
// masked placeholder: the stored secret was never paired with the new
// destination. A masked client_id is not refused, since a client ID is not a
// secret. It returns nil for a nil c.
func (c *AgentPerUserOAuth) CredentialResendError(stored *AgentPerUserOAuth, agentCardMoved bool) error {
	if c == nil || !c.ClientSecret.IsMaskedPlaceholder() {
		return nil
	}
	if stored == nil {
		stored = &AgentPerUserOAuth{}
	}
	if agentCardMoved || c.AuthorizeURL != stored.AuthorizeURL || c.TokenURL != stored.TokenURL || c.RegistrationURL != stored.RegistrationURL ||
		c.AuthorizationServerMetadataURL != stored.AuthorizationServerMetadataURL {
		return errors.New("per_user_oauth.client_secret must be resent explicitly when agent_card_url, authorize_url, token_url, registration_url or authorization_server_metadata_url changes")
	}
	return nil
}

// sameScopes reports whether a and b request the same scopes in any order.
func sameScopes(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	a, b = slices.Clone(a), slices.Clone(b)
	slices.Sort(a)
	slices.Sort(b)
	return slices.Equal(a, b)
}

// UpstreamTLSConfig applies to HTTP and gRPC upstream connections.
type UpstreamTLSConfig struct {
	InsecureSkipVerify bool       `json:"insecure_skip_verify,omitempty"`
	CACertPEM          *SecretVar `json:"ca_cert_pem,omitempty"`
	ClientCertPEM      *SecretVar `json:"client_cert_pem,omitempty"`
	ClientKeyPEM       *SecretVar `json:"client_key_pem,omitempty"`
}

func (a *UpstreamAuth) Redacted() *UpstreamAuth {
	if a == nil {
		return nil
	}
	copy := *a
	copy.Headers = make(map[string]SecretVar, len(a.Headers))
	for name, value := range a.Headers {
		copy.Headers[name] = *value.FullyRedacted()
	}
	copy.SecuritySchemes = slices.Clone(a.SecuritySchemes)
	if a.OAuth != nil {
		oauth := *a.OAuth
		oauth.ClientID = a.OAuth.ClientID.FullyRedacted()
		oauth.ClientSecret = a.OAuth.ClientSecret.FullyRedacted()
		oauth.Scopes = slices.Clone(a.OAuth.Scopes)
		copy.OAuth = &oauth
	}
	if a.TokenExchange != nil {
		tokenExchange := a.TokenExchange.Clone()
		tokenExchange.ClientID = a.TokenExchange.ClientID.FullyRedacted()
		tokenExchange.ClientSecret = a.TokenExchange.ClientSecret.FullyRedacted()
		tokenExchange.ResourceClientID = a.TokenExchange.ResourceClientID.FullyRedacted()
		tokenExchange.ResourceClientSecret = a.TokenExchange.ResourceClientSecret.FullyRedacted()
		tokenExchange.ResourcePrivateKey = a.TokenExchange.ResourcePrivateKey.FullyRedacted()
		copy.TokenExchange = tokenExchange
	}
	if a.PerUserOAuth != nil {
		perUserOAuth := a.PerUserOAuth.Clone()
		perUserOAuth.ClientID = a.PerUserOAuth.ClientID.FullyRedacted()
		perUserOAuth.ClientSecret = a.PerUserOAuth.ClientSecret.FullyRedacted()
		copy.PerUserOAuth = perUserOAuth
	}
	if a.TLS != nil {
		tlsConfig := *a.TLS
		tlsConfig.CACertPEM = a.TLS.CACertPEM.FullyRedacted()
		tlsConfig.ClientCertPEM = a.TLS.ClientCertPEM.FullyRedacted()
		tlsConfig.ClientKeyPEM = a.TLS.ClientKeyPEM.FullyRedacted()
		copy.TLS = &tlsConfig
	}
	return &copy
}

// AgentRegistration is the durable Agent Gateway registration model. It is the
// single source of truth an administrator controls: which upstream agent exists,
// how Bifrost discovers and authenticates to it, and which virtual keys may
// reach it. The runtime rebuilds its in-memory state from these rows, so a
// restart restores identical routing and authorization.
//
// Name is the stable identifier used in gateway URLs, grant rows, and logs.
// AgentCardURL is the upstream discovery URL, fetched on every card and message
// request rather than cached as truth. Enabled false keeps the durable row but
// removes the agent from the runtime, so protocol traffic no longer resolves it.
// DiscoveryAuth authenticates the card fetch and RuntimeAuth the proxied calls.
// AllowByDefault authorizes any valid virtual key without an explicit
// grant row; VirtualKeyIDs otherwise lists the exact permitted keys and is kept
// sorted so authorization can binary-search it on the hot path.
// AllowedCallerHeaders and DeniedCallerHeaders choose which caller-supplied
// headers are forwarded upstream; the allowlist defaults to ["*"] and the
// denylist, which wins over it, to empty.
type AgentRegistration struct {
	Name                                   string        `json:"name"`
	AgentCardURL                           string        `json:"agent_card_url"`
	Enabled                                bool          `json:"enabled"`
	AllowByDefault                         bool          `json:"allow_by_default"`
	ForwardAcceptedCredential              bool          `json:"forward_accepted_credential"`
	ForwardAcceptedCredentialOverridesAuth bool          `json:"forward_accepted_credential_overrides_auth"`
	DiscoveryAuth                          *UpstreamAuth `json:"discovery_auth,omitempty"`
	RuntimeAuth                            *UpstreamAuth `json:"runtime_auth,omitempty"`
	CredentialOrigins                      []string      `json:"credential_origins,omitempty"`
	AllowedCallerHeaders                   WhiteList     `json:"allowed_caller_headers"`
	DeniedCallerHeaders                    BlackList     `json:"denied_caller_headers,omitempty"`
	VirtualKeyIDs                          []string      `json:"virtual_key_ids,omitempty"`
	IdPClientID                            string        `json:"idp_client_id,omitempty"` // identity-provider client the agent calls Bifrost with; unique across agents
	// RequirePublicTarget is server-owned and keeps auth-bypassed registrations public-only.
	RequirePublicTarget bool `json:"require_public_target,omitempty"`
	// ConfigHash checkpoints the last config.json-driven write so startup
	// reconciliation can detect file edits. It is set only by the file sync,
	// never by API writes, and is excluded from all API responses.
	ConfigHash string    `json:"-"`
	CreatedAt  time.Time `json:"created_at"`
	UpdatedAt  time.Time `json:"updated_at"`
}

// AgentRegistrationView is safe for management API reads. Credential metadata
// is retained, but secret values are fully redacted.
type AgentRegistrationView struct {
	Name                                   string        `json:"name"`
	AgentCardURL                           string        `json:"agent_card_url"`
	Enabled                                bool          `json:"enabled"`
	AllowByDefault                         bool          `json:"allow_by_default"`
	ForwardAcceptedCredential              bool          `json:"forward_accepted_credential"`
	ForwardAcceptedCredentialOverridesAuth bool          `json:"forward_accepted_credential_overrides_auth"`
	DiscoveryAuth                          *UpstreamAuth `json:"discovery_auth,omitempty"`
	RuntimeAuth                            *UpstreamAuth `json:"runtime_auth,omitempty"`
	CredentialOrigins                      []string      `json:"credential_origins,omitempty"`
	AllowedCallerHeaders                   WhiteList     `json:"allowed_caller_headers"`
	DeniedCallerHeaders                    BlackList     `json:"denied_caller_headers,omitempty"`
	VirtualKeyIDs                          []string      `json:"virtual_key_ids,omitempty"`
	IdPClientID                            string        `json:"idp_client_id,omitempty"`
	CreatedAt                              time.Time     `json:"created_at"`
	UpdatedAt                              time.Time     `json:"updated_at"`
}

// Redacted projects a registration for management reads. Grant IDs are copied
// so a response can never alias runtime state, and both credentials are masked
// so no read path can leak an upstream secret.
func (r AgentRegistration) Redacted() AgentRegistrationView {
	return AgentRegistrationView{
		Name:                                   r.Name,
		AgentCardURL:                           r.AgentCardURL,
		Enabled:                                r.Enabled,
		AllowByDefault:                         r.AllowByDefault,
		ForwardAcceptedCredential:              r.ForwardAcceptedCredential,
		ForwardAcceptedCredentialOverridesAuth: r.ForwardAcceptedCredentialOverridesAuth,
		DiscoveryAuth:                          r.DiscoveryAuth.Redacted(),
		RuntimeAuth:                            r.RuntimeAuth.Redacted(),
		CredentialOrigins:                      slices.Clone(r.CredentialOrigins),
		AllowedCallerHeaders:                   slices.Clone(r.AllowedCallerHeaders),
		DeniedCallerHeaders:                    slices.Clone(r.DeniedCallerHeaders),
		VirtualKeyIDs:                          slices.Clone(r.VirtualKeyIDs),
		IdPClientID:                            r.IdPClientID,
		CreatedAt:                              r.CreatedAt,
		UpdatedAt:                              r.UpdatedAt,
	}
}

// AgentPushConfig is the durable record of one downstream push callback
// registration and the independent credential the upstream agent must present
// on Bifrost's push ingress. Downstream secrets are write-only: they are used
// only when Bifrost re-originates delivery and are never returned by any read.
// The ingress credential is stored as a hash only, so no read path can recover it.
type AgentPushConfig struct {
	AgentName string `json:"agent_name"`
	TaskID    string `json:"task_id"`
	ConfigID  string `json:"config_id"`
	// Tenant is the downstream client's logical Agent-interface tenant. It is
	// preserved for local reads; the selected upstream SDK transport supplies its
	// own interface tenant independently.
	Tenant string `json:"tenant,omitempty"`
	// URL is the downstream client's callback endpoint.
	URL string `json:"url"`
	// Token is the downstream client's own notification token, replayed verbatim
	// on re-originated deliveries.
	Token *SecretVar `json:"token,omitempty"`
	// AuthScheme and AuthCredentials mirror the A2A PushAuthInfo the downstream
	// client registered for its callback endpoint.
	AuthScheme      string     `json:"auth_scheme,omitempty"`
	AuthCredentials *SecretVar `json:"auth_credentials,omitempty"`
	// IngressTokenHash is the SHA-256 hex digest of the gateway-minted token the
	// upstream agent presents when pushing to Bifrost.
	IngressTokenHash string `json:"-"`
	// SecretsSuspended, when set, says why this registration's stored callback
	// secrets cannot be delivered (a gateway reference an earlier release
	// stored, or ciphertext the current key cannot open). Token and
	// AuthCredentials are then nil and the push relay dead-letters instead of
	// sending. It never carries a secret.
	SecretsSuspended string    `json:"-"`
	CreatedAt        time.Time `json:"created_at"`
	UpdatedAt        time.Time `json:"updated_at"`
}

// ErrAgentPushSecretsNeedEncryptionKey is returned when a push registration
// carries a callback token or credentials that this deployment stores only
// encrypted (vault writes are configured) and no encryption key is set. A
// registration without callback secrets is still accepted.
var ErrAgentPushSecretsNeedEncryptionKey = errors.New("push callback token and credentials must be stored encrypted on this deployment, but no encryption key is configured: configure the encryption key, or register the push callback without a token and credentials")

type AgentPushConfigView struct {
	AgentName string    `json:"agent_name"`
	TaskID    string    `json:"task_id"`
	ConfigID  string    `json:"config_id"`
	Tenant    string    `json:"tenant,omitempty"`
	URL       string    `json:"url"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

type AgentPushConfigQuery struct {
	AgentNames []string
	TaskID     string
	ConfigID   string
	URL        string
	Limit      int
	Offset     int
}

func (c AgentPushConfig) Redacted() AgentPushConfigView {
	return AgentPushConfigView{
		AgentName: c.AgentName,
		TaskID:    c.TaskID,
		ConfigID:  c.ConfigID,
		Tenant:    c.Tenant,
		URL:       c.URL,
		CreatedAt: c.CreatedAt,
		UpdatedAt: c.UpdatedAt,
	}
}

// Push delivery lifecycle states for AgentPushDelivery.Status.
const (
	AgentPushDeliveryStatusPending   = "pending"
	AgentPushDeliveryStatusDelivered = "delivered"
	AgentPushDeliveryStatusDead      = "dead"
)

// AgentPushDelivery is one durable outbox row: a verified upstream push queued
// for re-originated delivery to the downstream callback. ID is a content digest
// so an upstream retransmission of the same event deduplicates instead of
// producing a second delivery. Rows carry no secrets.
type AgentPushDelivery struct {
	ID            string    `json:"id"`
	AgentName     string    `json:"agent_name"`
	TaskID        string    `json:"task_id"`
	ConfigID      string    `json:"config_id"`
	Payload       string    `json:"payload,omitempty"`
	Status        string    `json:"status"`
	Attempts      int       `json:"attempts"`
	NextAttemptAt time.Time `json:"next_attempt_at"`
	LastError     string    `json:"last_error,omitempty"`
	CreatedAt     time.Time `json:"created_at"`
	UpdatedAt     time.Time `json:"updated_at"`
}
