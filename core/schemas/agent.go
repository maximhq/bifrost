package schemas

import (
	"context"
	"errors"
	"fmt"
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

// AgentsConfig has Init build the agent runtime over the agent registrations the account serves
// (GetConfiguredAgents, GetConfigForAgent), reached through the Bifrost agent methods
// (ReloadAgentRegistration, RemoveAgentRegistration, AgentProtocolHandler, ...). The runtime traces
// with the client's tracer (BifrostConfig.Tracer) and runs the A2A hooks of the client's plugin
// pipeline.
//
// Push notifications need both PushStore and ExternalURL: without either they are neither
// supported nor advertised. ExternalURL, RawCapture and PrivateAllowlist are read on every use, so a
// change applies without a restart. GRPCBaseDomain and GRPCPort advertise a per-agent gRPC interface
// on served cards (<agent-name>.<GRPCBaseDomain>:<GRPCPort>); the caller owns the gRPC listener.
// Every runtime method names an agent by its ID; the caller resolves the name a gateway URL carries.
type AgentsConfig struct {
	PushStore                 AgentPushStore         // push configurations and their deliveries; nil leaves push unsupported
	AuthPolicy                AgentGatewayAuthPolicy // whether served cards require the virtual-key scheme
	ExternalURL               func() string          // public base URL for served cards and push callbacks; nil or "" disables push
	RawCapture                func() bool            // whether raw request and response bodies are kept
	PrivateAllowlist          func() []string        // operator-approved private destinations
	GRPCBaseDomain            string                 // domain of the advertised gRPC interface; "" advertises none
	GRPCPort                  int                    // port of the advertised gRPC interface
	AllowPrivatePushCallbacks bool                   // lets push deliveries reach private addresses; test environments only
}

// AgentPushStore is the durable persistence contract for the agent push relay: push
// configurations and their deliveries are state the agent runtime owns, not configuration, so they
// are read and written here rather than served by the account. Every row names its agent by the
// agent's ID, so a rename moves nothing. The getters report a missing row as (nil, nil), so
// implementations need no shared error sentinel.
type AgentPushStore interface {
	// PrepareAgentPushConfig seals a registration's callback secrets and returns the
	// save to run later; an error means they cannot be stored here. Explicit
	// registration calls it before any upstream change.
	PrepareAgentPushConfig(config *AgentPushConfig) (func(ctx context.Context) error, error)
	SaveAgentPushConfig(ctx context.Context, config *AgentPushConfig) error
	// BindAgentPushConfigTask attaches a task id to a pending embedded push
	// config identified by its ingress token hash and exact internal pending
	// task id. It must not touch rows that have already been bound.
	BindAgentPushConfigTask(ctx context.Context, agentID, ingressTokenHash, pendingTaskID, taskID string) error
	// GetAgentPushConfig is the delivery read: it returns the callback secrets.
	GetAgentPushConfig(ctx context.Context, agentID, taskID, configID string) (*AgentPushConfig, error)
	// GetAgentPushConfigMetadata is the protocol read: the same row without
	// its callback secrets, which protocol responses never return.
	GetAgentPushConfigMetadata(ctx context.Context, agentID, taskID, configID string) (*AgentPushConfig, error)
	// The ingress lookup and both lists need only metadata; a store may leave
	// the callback secrets out of their results.
	GetAgentPushConfigByIngressTokenHash(ctx context.Context, agentID, hash string) (*AgentPushConfig, error)
	ListAgentPushConfigs(ctx context.Context, agentID, taskID string) ([]AgentPushConfig, error)
	ListAgentPushConfigsPaginated(ctx context.Context, query AgentPushConfigQuery) ([]AgentPushConfig, int64, error)
	// ListAgentPushConfigAgentIDs returns the IDs of the agents holding a stored push configuration.
	ListAgentPushConfigAgentIDs(ctx context.Context) ([]string, error)
	DeleteAgentPushConfig(ctx context.Context, agentID, taskID, configID string) (bool, error)
	DeletePendingAgentPushConfig(ctx context.Context, agentID, ingressTokenHash, pendingTaskID string) (bool, error)
	CreateAgentPushDeliveryIfNotExists(ctx context.Context, delivery *AgentPushDelivery) (bool, error)
	ListDueAgentPushDeliveries(ctx context.Context, now time.Time, limit int) ([]AgentPushDelivery, error)
	ClaimAgentPushDelivery(ctx context.Context, id, runnerID string, leaseUntil time.Time) (*AgentPushDelivery, error)
	UpdateAgentPushDeliveryOutcome(ctx context.Context, delivery *AgentPushDelivery, runnerID string, leaseUntil time.Time) error
	PruneAgentPushDeliveries(ctx context.Context, before time.Time) error
}

// UpstreamAuth configures authentication and TLS for one upstream endpoint.
// Agent Gateway supports only shared, noninteractive credentials.
type UpstreamAuth struct {
	Type            MCPAuthType          `json:"type"`
	Headers         map[string]SecretVar `json:"headers,omitempty"`
	OAuth           *UpstreamOAuthConfig `json:"oauth,omitempty"`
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

// UpstreamTLSConfig applies to HTTP and gRPC upstream connections.
type UpstreamTLSConfig struct {
	InsecureSkipVerify bool       `json:"insecure_skip_verify,omitempty"`
	CACertPEM          *SecretVar `json:"ca_cert_pem,omitempty"`
	ClientCertPEM      *SecretVar `json:"client_cert_pem,omitempty"`
	ClientKeyPEM       *SecretVar `json:"client_key_pem,omitempty"`
}

// Redacted returns a copy of a with every credential masked, for management reads.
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
	if a.TLS != nil {
		tlsConfig := *a.TLS
		tlsConfig.CACertPEM = a.TLS.CACertPEM.FullyRedacted()
		tlsConfig.ClientCertPEM = a.TLS.ClientCertPEM.FullyRedacted()
		tlsConfig.ClientKeyPEM = a.TLS.ClientKeyPEM.FullyRedacted()
		copy.TLS = &tlsConfig
	}
	return &copy
}

// MergeRedacted puts stored's credentials back, in place, wherever a carries their masked
// placeholders: the management API returns credentials masked, so a form that sends a saved
// upstream auth back carries placeholders. Only a masked placeholder keeps the stored value; an
// env. or vault reference is a new value and stays as sent. A placeholder with no stored value to
// stand for is an error. A nil a has nothing to merge.
func (a *UpstreamAuth) MergeRedacted(stored *UpstreamAuth) error {
	if a == nil {
		return nil
	}
	for name, value := range a.Headers {
		if !value.IsMaskedPlaceholder() {
			continue
		}
		if stored == nil {
			return fmt.Errorf("cannot preserve missing upstream auth header %q", name)
		}
		storedValue, ok := stored.Headers[name]
		if !ok {
			return fmt.Errorf("cannot preserve missing upstream auth header %q", name)
		}
		a.Headers[name] = storedValue
	}
	if a.OAuth != nil {
		if stored == nil || stored.OAuth == nil {
			if a.OAuth.ClientID.IsMaskedPlaceholder() || a.OAuth.ClientSecret.IsMaskedPlaceholder() {
				return errors.New("cannot preserve missing upstream OAuth credentials")
			}
		} else {
			if a.OAuth.ClientID.IsMaskedPlaceholder() {
				a.OAuth.ClientID = stored.OAuth.ClientID
			}
			if a.OAuth.ClientSecret.IsMaskedPlaceholder() {
				a.OAuth.ClientSecret = stored.OAuth.ClientSecret
			}
		}
	}
	if a.TLS != nil {
		var storedTLS UpstreamTLSConfig
		if stored != nil && stored.TLS != nil {
			storedTLS = *stored.TLS
		}
		if a.TLS.CACertPEM.IsMaskedPlaceholder() {
			if storedTLS.CACertPEM == nil {
				return errors.New("cannot preserve missing upstream TLS CA certificate")
			}
			a.TLS.CACertPEM = storedTLS.CACertPEM
		}
		if a.TLS.ClientCertPEM.IsMaskedPlaceholder() {
			if storedTLS.ClientCertPEM == nil {
				return errors.New("cannot preserve missing upstream TLS client certificate")
			}
			a.TLS.ClientCertPEM = storedTLS.ClientCertPEM
		}
		if a.TLS.ClientKeyPEM.IsMaskedPlaceholder() {
			if storedTLS.ClientKeyPEM == nil {
				return errors.New("cannot preserve missing upstream TLS client key")
			}
			a.TLS.ClientKeyPEM = storedTLS.ClientKeyPEM
		}
	}
	return nil
}

// AgentRegistration is the durable Agent Gateway registration model. It is the
// single source of truth an administrator controls: which upstream agent exists,
// how Bifrost discovers and authenticates to it, and which virtual keys may
// reach it. The runtime rebuilds its in-memory state from these rows, so a
// restart restores identical routing and authorization.
//
// ID is the registration's identity, assigned by the config store when it is
// created: grants and push configurations name the agent by it, so a rename
// moves nothing and an agent registered again under a deleted one's name reaches
// none of the old one's grants. Name is unique and can be renamed; it is the
// segment gateway URLs serve the agent under, and logs record it.
// AgentCardURL is the upstream discovery URL, fetched on every card and message
// request rather than cached as truth. Enabled false keeps the durable row but
// removes the agent from the runtime, so protocol traffic no longer resolves it.
// DiscoveryAuth authenticates the card fetch and RuntimeAuth the proxied calls.
// AllowByDefault authorizes any valid virtual key without an explicit
// grant row; VirtualKeyIDs otherwise lists the exact permitted keys and is kept
// sorted so authorization can binary-search it on the hot path.
type AgentRegistration struct {
	ID                                     string        `json:"id,omitempty"`
	Name                                   string        `json:"name"`
	AgentCardURL                           string        `json:"agent_card_url"`
	Enabled                                bool          `json:"enabled"`
	AllowByDefault                         bool          `json:"allow_by_default"`
	ForwardAcceptedCredential              bool          `json:"forward_accepted_credential"`
	ForwardAcceptedCredentialOverridesAuth bool          `json:"forward_accepted_credential_overrides_auth"`
	DiscoveryAuth                          *UpstreamAuth `json:"discovery_auth,omitempty"`
	RuntimeAuth                            *UpstreamAuth `json:"runtime_auth,omitempty"`
	CredentialOrigins                      []string      `json:"credential_origins,omitempty"`
	VirtualKeyIDs                          []string      `json:"virtual_key_ids,omitempty"`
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
	ID                                     string        `json:"id"`
	Name                                   string        `json:"name"`
	AgentCardURL                           string        `json:"agent_card_url"`
	Enabled                                bool          `json:"enabled"`
	AllowByDefault                         bool          `json:"allow_by_default"`
	ForwardAcceptedCredential              bool          `json:"forward_accepted_credential"`
	ForwardAcceptedCredentialOverridesAuth bool          `json:"forward_accepted_credential_overrides_auth"`
	DiscoveryAuth                          *UpstreamAuth `json:"discovery_auth,omitempty"`
	RuntimeAuth                            *UpstreamAuth `json:"runtime_auth,omitempty"`
	CredentialOrigins                      []string      `json:"credential_origins,omitempty"`
	VirtualKeyIDs                          []string      `json:"virtual_key_ids,omitempty"`
	CreatedAt                              time.Time     `json:"created_at"`
	UpdatedAt                              time.Time     `json:"updated_at"`
}

// Redacted projects a registration for management reads. Grant IDs are copied
// so a response can never alias runtime state, and both credentials are masked
// so no read path can leak an upstream secret.
func (r AgentRegistration) Redacted() AgentRegistrationView {
	return AgentRegistrationView{
		ID:                                     r.ID,
		Name:                                   r.Name,
		AgentCardURL:                           r.AgentCardURL,
		Enabled:                                r.Enabled,
		AllowByDefault:                         r.AllowByDefault,
		ForwardAcceptedCredential:              r.ForwardAcceptedCredential,
		ForwardAcceptedCredentialOverridesAuth: r.ForwardAcceptedCredentialOverridesAuth,
		DiscoveryAuth:                          r.DiscoveryAuth.Redacted(),
		RuntimeAuth:                            r.RuntimeAuth.Redacted(),
		CredentialOrigins:                      slices.Clone(r.CredentialOrigins),
		VirtualKeyIDs:                          slices.Clone(r.VirtualKeyIDs),
		CreatedAt:                              r.CreatedAt,
		UpdatedAt:                              r.UpdatedAt,
	}
}

// MergeRedacted puts stored's credentials back, in place, wherever r's discovery or runtime auth
// carries their masked placeholders (UpstreamAuth.MergeRedacted), so an update that sends a saved
// registration back keeps its secrets. stored is the registration as the database holds it; with
// none, a masked placeholder is an error.
func (r *AgentRegistration) MergeRedacted(stored *AgentRegistration) error {
	var discovery, runtime *UpstreamAuth
	if stored != nil {
		discovery, runtime = stored.DiscoveryAuth, stored.RuntimeAuth
	}
	if err := r.DiscoveryAuth.MergeRedacted(discovery); err != nil {
		return err
	}
	return r.RuntimeAuth.MergeRedacted(runtime)
}

// AgentPushConfig is the durable record of one downstream push callback
// registration and the independent credential the upstream agent must present
// on Bifrost's push ingress. Downstream secrets are write-only: they are used
// only when Bifrost re-originates delivery and are never returned by any read.
// The ingress credential is stored as a hash only, so no read path can recover it.
// AgentID names the agent and keys the row with TaskID and ConfigID.
type AgentPushConfig struct {
	AgentID  string `json:"agent_id"`
	TaskID   string `json:"task_id"`
	ConfigID string `json:"config_id"`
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

// AgentPushConfigView is a push configuration as the management API lists it:
// the agent's ID and current name, never the callback secrets.
type AgentPushConfigView struct {
	AgentID   string    `json:"agent_id"`
	AgentName string    `json:"agent_name"`
	TaskID    string    `json:"task_id"`
	ConfigID  string    `json:"config_id"`
	Tenant    string    `json:"tenant,omitempty"`
	URL       string    `json:"url"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// AgentPushConfigQuery filters a management page of push configurations:
// AgentIDs keeps the rows of those agents, and the text fields match by
// substring.
type AgentPushConfigQuery struct {
	AgentIDs []string
	TaskID   string
	ConfigID string
	URL      string
	Limit    int
	Offset   int
}

// AgentPushConfigAgent is an agent holding a stored push configuration, by ID
// with its current name, as the management API offers it for filtering.
type AgentPushConfigAgent struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// Redacted projects a push configuration for management reads, without its
// callback secrets. agentName is the agent's current name.
func (c AgentPushConfig) Redacted(agentName string) AgentPushConfigView {
	return AgentPushConfigView{
		AgentID:   c.AgentID,
		AgentName: agentName,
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
// producing a second delivery. AgentID names the agent. Rows carry no secrets.
type AgentPushDelivery struct {
	ID            string    `json:"id"`
	AgentID       string    `json:"agent_id"`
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
