package oauth2

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore/tables"
)

// agentOAuthConfigPrefix starts the ID of an agent's prepared OAuth client.
const agentOAuthConfigPrefix = "agent:"

// agentClientLockPrefix names the lock every node takes to prepare an agent's client.
const agentClientLockPrefix = "agent_oauth_client:"

// agentTokenRefreshAfterRejection is how long after its last write a rejected
// agent credential is refreshed rather than sent back to sign-in.
const agentTokenRefreshAfterRejection = 60 * time.Second

// ErrAgentOAuthRedirectChanged is returned when an agent's prepared client was
// registered with another redirect URI than the one Bifrost now uses: the
// authorization server would refuse the sign-in, so the client has to be
// registered again.
var ErrAgentOAuthRedirectChanged = errors.New("the agent's OAuth client was registered for another Bifrost URL; re-register its OAuth client")

// AgentOAuthConfigID is the ID of the oauth_configs row holding the OAuth
// client Bifrost signs callers in with at the named agent's authorization
// server. Agent names never change, so the ID does not either.
func AgentOAuthConfigID(name string) string {
	return agentOAuthConfigPrefix + name
}

// AgentOAuthClientSpec says where an agent's authorization server is and
// which client to sign callers in with there. It is the agent's per-user OAuth
// settings plus the values Bifrost serves for agents.
type AgentOAuthClientSpec struct {
	ResourceURL               string // the agent's URL, discovered from (RFC 9728) when no endpoint is given
	MetadataURL               string // authorization server metadata read instead of discovery
	AuthorizeURL              string
	TokenURL                  string
	RegistrationURL           *string
	Scopes                    []string
	Resource                  string
	ClientID                  *schemas.SecretVar
	ClientSecret              *schemas.SecretVar
	UseClientMetadataDocument bool
	ClientMetadataURL         string // Bifrost's agent Client ID Metadata Document
	ClientName                string
	RedirectURI               string
}

// PrepareAgentOAuthClient returns the named agent's prepared OAuth client,
// preparing it on first use: endpoints and client per prepareOAuthClient,
// under the network policy of the agent's registration, stored as an
// authorized oauth_configs row under AgentOAuthConfigID. Nodes preparing at
// once take a lock and read again under it, so one client is registered. The
// spec's secrets are copied, never modified. The stored client never follows a later change of spec, which
// only a registration write (deleting the row) applies; a client registered
// for another redirect URI is refused with ErrAgentOAuthRedirectChanged.
func (p *OAuth2Provider) PrepareAgentOAuthClient(ctx context.Context, name string, spec AgentOAuthClientSpec) (*tables.TableOauthConfig, error) {
	id := AgentOAuthConfigID(name)
	if existing, err := p.preparedAgentClient(ctx, id, spec.RedirectURI); existing != nil || err != nil {
		return existing, err
	}
	held, release, err := p.refreshLocks.Acquire(ctx, agentClientLockPrefix+name)
	if err != nil {
		return nil, fmt.Errorf("failed to acquire the OAuth client lock of agent %s: %w", name, err)
	}
	defer release()
	ctx = held
	if existing, err := p.preparedAgentClient(ctx, id, spec.RedirectURI); existing != nil || err != nil {
		return existing, err
	}

	upstream := schemas.AgentRef(name)
	client, err := prepareOAuthClient(withRequirePublicTarget(ctx, p.requirePublicTargetFor(ctx, upstream, nil)), oauthClientSpec{
		ServerURL:                 spec.ResourceURL,
		MetadataURL:               spec.MetadataURL,
		AuthorizeURL:              spec.AuthorizeURL,
		TokenURL:                  spec.TokenURL,
		RegistrationURL:           spec.RegistrationURL,
		Scopes:                    spec.Scopes,
		Resource:                  spec.Resource,
		ClientID:                  spec.ClientID,
		ClientSecret:              spec.ClientSecret,
		UseClientMetadataDocument: spec.UseClientMetadataDocument,
		ClientMetadataURL:         spec.ClientMetadataURL,
		ClientIdentity:            func() ClientIdentity { return ClientIdentity{Name: spec.ClientName} },
		RedirectURI:               spec.RedirectURI,
	})
	if err != nil {
		return nil, err
	}
	scopesJSON, err := json.Marshal(client.Scopes)
	if err != nil {
		return nil, fmt.Errorf("failed to serialize scopes: %w", err)
	}
	// ServerURL stays empty: an agent's client is never rebound to another
	// issuer or moved to another document URL outside a registration write.
	row := &tables.TableOauthConfig{
		ID:                     id,
		ClientID:               copySecret(client.ClientID),
		ClientSecret:           copySecret(client.ClientSecret),
		AuthorizeURL:           client.AuthorizeURL,
		TokenURL:               client.TokenURL,
		RegistrationURL:        client.RegistrationURL,
		RedirectURI:            spec.RedirectURI,
		Scopes:                 string(scopesJSON),
		Resource:               client.Resource,
		Status:                 "authorized",
		DynamicallyRegistered:  client.DynamicallyRegistered,
		ClientMetadataDocument: client.ClientMetadataDocument,
	}
	if client.Discovered != nil {
		row.Issuer, row.IssParameterSupported = client.Discovered.Issuer, client.Discovered.IssParameterSupported
	}
	if err := p.configStore.CreateOauthConfig(ctx, row); err != nil {
		return nil, fmt.Errorf("failed to store the OAuth client of agent %s: %w", name, err)
	}
	logger.Debug("Prepared the OAuth client of agent %s: client_metadata_document=%t dynamically_registered=%t", name, row.ClientMetadataDocument, row.DynamicallyRegistered)
	// Read back: saving encrypts the row's secrets in place.
	return p.preparedAgentClient(ctx, id, spec.RedirectURI)
}

// copySecret returns a copy of secret, so storing it cannot change the original.
func copySecret(secret *schemas.SecretVar) *schemas.SecretVar {
	if secret == nil {
		return nil
	}
	copied := *secret
	return &copied
}

// preparedAgentClient reads the prepared client stored under id, nil when
// there is none, refusing one registered for another redirect URI.
func (p *OAuth2Provider) preparedAgentClient(ctx context.Context, id, redirectURI string) (*tables.TableOauthConfig, error) {
	existing, err := p.configStore.GetOauthConfigByID(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("failed to load the prepared OAuth client: %w", err)
	}
	if existing == nil {
		return nil, nil
	}
	if strings.TrimSuffix(existing.RedirectURI, "/") != strings.TrimSuffix(redirectURI, "/") {
		return nil, ErrAgentOAuthRedirectChanged
	}
	return existing, nil
}

// InitiateAgentUserOAuthFlow starts, or restarts in place, the sign-in of the
// caller on ctx at the named agent's authorization server, preparing the
// agent's client first when needed. The caller is a user or a virtual key, by
// mode. A sign-in already under way that has not expired is handed back as it
// is, so a call the caller retries or polls while signing in does not undo it.
// It returns the Bifrost page the caller opens to sign in, and the flow's ID.
func (p *OAuth2Provider) InitiateAgentUserOAuthFlow(ctx context.Context, name string, spec AgentOAuthClientSpec, mode schemas.MCPAuthMode, origin string) (*schemas.OAuth2FlowInitiation, string, error) {
	if mode != schemas.MCPAuthModeUser && mode != schemas.MCPAuthModeVK {
		return nil, "", fmt.Errorf("an agent connection belongs to a user or a virtual key, not to auth mode %q", mode)
	}
	client, err := p.PrepareAgentOAuthClient(ctx, name, spec)
	if err != nil {
		return nil, "", err
	}
	return p.initiateUserOAuthFlow(ctx, client.ID, schemas.AgentRef(name), spec.RedirectURI, mode, origin, true)
}

// GetAgentUserAccessToken returns the access token the identity signed in
// with at the named agent, refreshing an expired one. It returns
// ErrOAuth2TokenNotFound when the identity has no usable credential.
func (p *OAuth2Provider) GetAgentUserAccessToken(ctx context.Context, mode schemas.MCPAuthMode, identity, name string) (string, error) {
	return p.userAccessToken(ctx, mode, identity, schemas.AgentRef(name))
}

// ReportAgentTokenRejected handles the named agent rejecting rejectedToken,
// the identity's access token it was sent. When the stored credential holds
// another token it has moved on since that request (refreshed, or signed in
// again), so only the cache is evicted. Otherwise a credential last written
// more than agentTokenRefreshAfterRejection ago is refreshed once; one written
// since, or one without a refresh token, is marked needs_reauth, so the
// caller's next request asks them to sign in again rather than retrying a
// refresh the agent keeps refusing.
func (p *OAuth2Provider) ReportAgentTokenRejected(ctx context.Context, mode schemas.MCPAuthMode, identity, name, rejectedToken string) error {
	upstream := schemas.AgentRef(name)
	p.userTokens.EvictByBinding(mode, identity, upstream.Kind, upstream.ID)
	token, err := p.configStore.GetOauthUserTokenByMode(ctx, mode, identity, upstream)
	if err != nil {
		return fmt.Errorf("failed to load the rejected agent credential: %w", err)
	}
	if token == nil || strings.TrimSpace(token.AccessToken) != strings.TrimSpace(rejectedToken) {
		return nil
	}
	lastWritten := token.UpdatedAt
	if token.LastRefreshedAt != nil {
		lastWritten = *token.LastRefreshedAt
	}
	if strings.TrimSpace(token.RefreshToken) != "" && time.Since(lastWritten) > agentTokenRefreshAfterRejection {
		return p.RefreshAccessToken(ctx, token.ID)
	}
	marked, err := p.configStore.MarkOauthTokenNeedsReauthIfRefreshTokenUnchanged(ctx, token.ID, token.RefreshToken, "the agent rejected the access token")
	if err != nil {
		return fmt.Errorf("failed to mark the rejected agent credential for sign-in: %w", err)
	}
	if marked {
		p.tokenWritten(ctx, token.ID)
	}
	return nil
}
