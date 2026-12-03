package agent

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/maximhq/bifrost/core/schemas"
)

// TokenExchanger exchanges a caller's identity for a token scoped to one
// upstream agent and drops the tokens it cached. *oauth2.OAuth2Provider
// implements it; core declares only the methods the gateway uses.
type TokenExchanger interface {
	GetExchangedAccessToken(ctx *schemas.BifrostContext, target schemas.TokenExchangeTarget) (string, error)
	// EvictExchangedToken drops the token cached for the caller ctx identifies.
	EvictExchangedToken(ctx *schemas.BifrostContext, target schemas.TokenExchangeTarget)
	// EvictUserTokensByAgent drops every caller's token for the named agent.
	EvictUserTokensByAgent(name string)
}

// runtimeCall is the caller and agent a caller-bound runtime auth
// (token_exchange, per_user_oauth) is resolved for, and the agent URL a
// sign-in discovers its authorization server from. Discovery passes the zero
// value, so it never uses a caller's credential.
type runtimeCall struct {
	caller      *schemas.BifrostContext
	agent       *runtimeConfig
	resourceURL string
}

// tokenExchangeTarget names the agent an exchanged token is scoped to. Agents
// have no ID apart from their name, so the name is both.
func (c *runtimeConfig) tokenExchangeTarget() schemas.TokenExchangeTarget {
	target := schemas.TokenExchangeTarget{
		Kind:                schemas.UpstreamKindAgent,
		ID:                  c.name,
		Name:                c.name,
		RequirePublicTarget: c.requirePublicTarget,
	}
	if c.runtimeAuth != nil {
		target.Config = c.runtimeAuth.TokenExchange
	}
	return target
}

// exchangedAccessToken exchanges the caller's identity for a token for the
// agent, reporting a failure as the native A2A error the caller can act on.
func (m *Manager) exchangedAccessToken(call runtimeCall) (string, error) {
	if call.caller == nil || call.agent == nil {
		return "", errors.New("token_exchange upstream auth applies only to runtime auth")
	}
	if m.tokenExchanger == nil {
		return "", a2a.NewError(a2a.ErrInternalError, "token exchange is not available on this gateway")
	}
	token, err := m.tokenExchanger.GetExchangedAccessToken(call.caller, call.agent.tokenExchangeTarget())
	if err != nil {
		return "", m.tokenExchangeError(call.agent, err)
	}
	return token, nil
}

// tokenExchangeError maps an exchange failure to a native A2A error: a missing,
// expired or rejected caller identity is Unauthenticated, any other refusal by
// the identity provider is Unauthorized, and everything else is Internal.
func (m *Manager) tokenExchangeError(agent *runtimeConfig, err error) error {
	var rejected *schemas.TokenExchangeRejectedError
	switch {
	case errors.Is(err, schemas.ErrExchangeSubjectTokenMissing):
		if agent.runtimeAuth.TokenExchange.IsIDJAG() {
			return a2a.NewError(a2a.ErrUnauthenticated, fmt.Sprintf("agent %s is reached through your identity provider, which needs an active Bifrost sign-in for you: sign in to Bifrost with your identity provider and retry", agent.name))
		}
		return a2a.NewError(a2a.ErrUnauthenticated, fmt.Sprintf("agent %s uses your identity token: send your identity-provider access token as the Authorization bearer and retry", agent.name))
	case errors.Is(err, schemas.ErrStoredSignInExpired):
		return a2a.NewError(a2a.ErrUnauthenticated, fmt.Sprintf("agent %s uses your identity token and your Bifrost sign-in has expired: sign in to Bifrost again and retry", agent.name))
	case errors.As(err, &rejected) && rejected.SubjectRejected:
		return a2a.NewError(a2a.ErrUnauthenticated, fmt.Sprintf("the identity provider rejected your identity token for agent %s: sign in to your identity provider again and retry", agent.name))
	case rejected != nil || errors.Is(err, schemas.ErrTokenExchangeRefused):
		return a2a.NewError(a2a.ErrUnauthorized, fmt.Sprintf("the identity provider declined to issue a token for agent %s on your behalf", agent.name))
	}
	if m.logger != nil {
		m.logger.Warn("token exchange for agent %s failed: %v", agent.name, err)
	}
	return a2a.NewError(a2a.ErrInternalError, fmt.Sprintf("token exchange for agent %s failed", agent.name))
}

// onUpstreamUnauthorized handles the upstream answering 401 to a call sent
// with sentToken, the caller-bound bearer the gateway applied: an exchanged
// token is dropped so the next request exchanges again, and a per-user token
// is reported to the provider. The request itself is not retried.
func (h *proxyRequestHandler) onUpstreamUnauthorized(ctx *schemas.BifrostContext, err error, sentToken string) {
	auth := h.config.runtimeAuth
	if err == nil || auth == nil {
		return
	}
	var statusErr *upstreamHTTPStatusError
	if !errors.Is(err, a2a.ErrUnauthenticated) && !(errors.As(err, &statusErr) && statusErr.StatusCode == http.StatusUnauthorized) {
		return
	}
	switch {
	case auth.Type == schemas.MCPAuthTypeTokenExchange && h.manager.tokenExchanger != nil:
		h.manager.tokenExchanger.EvictExchangedToken(ctx, h.config.tokenExchangeTarget())
	case auth.Type == schemas.MCPAuthTypePerUserOauth && h.manager.userOAuth != nil:
		h.reportRejectedUserToken(ctx, sentToken)
	}
}

// evictCallerTokens drops every caller's token for the named agent, exchanged
// or signed in with, after its configuration changed or it was removed.
func (m *Manager) evictCallerTokens(name string) {
	if m.tokenExchanger != nil {
		m.tokenExchanger.EvictUserTokensByAgent(name)
	}
	if m.userOAuth != nil {
		m.userOAuth.EvictUserTokensByAgent(name)
	}
}
