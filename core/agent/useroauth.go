package agent

import (
	"context"
	"errors"
	"fmt"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/maximhq/bifrost/core/schemas"
)

// Bifrost's OAuth client for agents: where its authorization servers send
// callers back, where its Client ID Metadata Document is served, and the name
// it registers under.
const (
	OAuthCallbackPath       = "/api/oauth/callback"
	OAuthClientMetadataPath = "/api/oauth/agent-client-metadata.json"
	OAuthClientName         = "Bifrost Agent Gateway"
)

// UserOAuthProvider signs callers in at an agent's authorization server and
// keeps the token each one signed in with. *oauth2.OAuth2Provider implements
// it; core declares only the methods the gateway uses.
type UserOAuthProvider interface {
	// GetAgentUserAccessToken returns the identity's token for the agent, or
	// an error wrapping schemas.ErrOAuth2TokenNotFound or
	// schemas.ErrOAuth2TokenExpired when it has to sign in.
	GetAgentUserAccessToken(ctx context.Context, mode schemas.MCPAuthMode, identity, name string) (string, error)
	// InitiateAgentUserOAuthFlow starts the sign-in of the caller on ctx and
	// returns the Bifrost page that continues it.
	InitiateAgentUserOAuthFlow(ctx context.Context, name string, spec schemas.AgentOAuthClientSpec, mode schemas.MCPAuthMode, origin string) (*schemas.OAuth2FlowInitiation, string, error)
	// ReportAgentTokenRejected handles the agent answering 401 to rejectedToken.
	ReportAgentTokenRejected(ctx context.Context, mode schemas.MCPAuthMode, identity, name, rejectedToken string) error
	// EvictUserTokensByAgent drops every caller's cached token for the named agent.
	EvictUserTokensByAgent(name string)
}

// userOAuthOwner returns the mode and identity the caller's agent connection
// belongs to: the user when there is one, else the virtual key.
func userOAuthOwner(ctx *schemas.BifrostContext) (schemas.MCPAuthMode, string, bool) {
	mode := ctx.MCPAuthMode()
	if mode != schemas.MCPAuthModeUser && mode != schemas.MCPAuthModeVK {
		return mode, "", false
	}
	identity := ctx.MCPIdentity(mode)
	return mode, identity, identity != ""
}

// userAccessToken returns the token the caller signed in to the agent with.
// Without a usable one it starts the caller's sign-in and answers with the
// native A2A Unauthenticated error carrying its link.
func (m *Manager) userAccessToken(call runtimeCall) (string, error) {
	if call.caller == nil || call.agent == nil {
		return "", errors.New("per_user_oauth upstream auth applies only to runtime auth")
	}
	name := call.agent.name
	if m.userOAuth == nil {
		return "", a2a.NewError(a2a.ErrInternalError, "per-user OAuth is not available on this gateway")
	}
	mode, identity, ok := userOAuthOwner(call.caller)
	if !ok {
		return "", a2a.NewError(a2a.ErrUnauthenticated, fmt.Sprintf("agent %s needs each caller to sign in: send a virtual key or sign in to Bifrost, then retry", name))
	}
	token, err := m.userOAuth.GetAgentUserAccessToken(call.caller, mode, identity, name)
	if err == nil {
		return token, nil
	}
	if !errors.Is(err, schemas.ErrOAuth2TokenNotFound) && !errors.Is(err, schemas.ErrOAuth2TokenExpired) {
		if m.logger != nil {
			m.logger.Warn("per-user OAuth for agent %s failed: %v", name, err)
		}
		return "", a2a.NewError(a2a.ErrInternalError, fmt.Sprintf("per-user OAuth for agent %s failed", name))
	}
	return "", m.signInRequired(call, mode)
}

// signInRequired starts the caller's sign-in at the agent and returns the
// error that sends them to it. The link is in the error's ErrorInfo metadata
// only, never in its message, so logs that record messages never hold it.
func (m *Manager) signInRequired(call runtimeCall, mode schemas.MCPAuthMode) error {
	name := call.agent.name
	base := m.externalBaseURL()
	if base == "" {
		if m.logger != nil {
			m.logger.Warn("agent %s uses per_user_oauth but a2a_external_client_url is not set, so callers cannot sign in", name)
		}
		return a2a.NewError(a2a.ErrInternalError, fmt.Sprintf("agent %s needs callers to sign in, but this gateway has no external URL to receive the sign-in", name))
	}
	config := call.agent.runtimeAuth.PerUserOAuth
	if config == nil {
		config = &schemas.AgentPerUserOAuth{}
	}
	spec := schemas.AgentOAuthClientSpec{
		AgentCardURL:              call.agent.agentCardURL,
		ResourceURL:               call.resourceURL,
		MetadataURL:               config.AuthorizationServerMetadataURL,
		AuthorizeURL:              config.AuthorizeURL,
		TokenURL:                  config.TokenURL,
		Scopes:                    config.Scopes,
		Resource:                  config.Resource,
		ClientID:                  config.ClientID,
		ClientSecret:              config.ClientSecret,
		UseClientMetadataDocument: config.UseClientMetadataDocument,
		ClientMetadataURL:         base + OAuthClientMetadataPath,
		ClientName:                OAuthClientName,
		RedirectURI:               base + OAuthCallbackPath,
	}
	if config.RegistrationURL != "" {
		spec.RegistrationURL = &config.RegistrationURL
	}
	initiation, _, err := m.userOAuth.InitiateAgentUserOAuthFlow(call.caller, name, spec, mode, "")
	if errors.Is(err, schemas.ErrAgentOAuthRedirectChanged) {
		return a2a.NewError(a2a.ErrInternalError, fmt.Sprintf("the OAuth client for agent %s was registered for a different Bifrost URL: an admin must re-register it", name))
	}
	if errors.Is(err, schemas.ErrAgentOAuthSettingsChanged) {
		return a2a.NewError(a2a.ErrUnauthenticated, fmt.Sprintf("the settings of agent %s changed while its sign-in was prepared: retry the request", name))
	}
	if err != nil {
		if m.logger != nil {
			m.logger.Warn("failed to start a sign-in at agent %s: %v", name, err)
		}
		return a2a.NewError(a2a.ErrInternalError, fmt.Sprintf("the sign-in to agent %s could not be started: the gateway logs say why", name))
	}
	return a2a.NewError(a2a.ErrUnauthenticated, fmt.Sprintf("sign in to agent %s to continue: open the sign-in link in this error's details", name)).
		WithErrorInfoMeta(map[string]string{"agent": name, "authorizationUrl": initiation.AuthorizeURL})
}

// reportRejectedUserToken tells the provider the agent answered 401 to the
// caller's token, so it is refreshed once or the caller asked to sign in again.
// The request itself is not retried.
func (h *proxyRequestHandler) reportRejectedUserToken(ctx *schemas.BifrostContext, sentToken string) {
	mode, identity, ok := userOAuthOwner(ctx)
	if !ok || sentToken == "" {
		return
	}
	if err := h.manager.userOAuth.ReportAgentTokenRejected(ctx, mode, identity, h.config.name, sentToken); err != nil && h.logger != nil {
		h.logger.Warn("failed to handle agent %s rejecting a caller's token: %v", h.config.name, err)
	}
}
