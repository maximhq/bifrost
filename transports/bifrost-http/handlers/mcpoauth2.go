// Package handlers provides HTTP request handlers for the Bifrost HTTP transport.
// This file contains OAuth 2.0 authentication flow handlers.
package handlers

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/fasthttp/router"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configstoreTables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/oauth2"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/valyala/fasthttp"
)

// OAuth2Handler manages HTTP requests for OAuth2 operations
type OAuthHandler struct {
	store         *lib.Config
	oauthProvider *oauth2.OAuth2Provider
	manager       MCPManager // discovers with a caller's new token
}

// NewOAuthHandler creates a new OAuth handler instance. oauthProvider, store (with its per-user
// discovery store) and manager are required.
func NewOAuthHandler(oauthProvider *oauth2.OAuth2Provider, store *lib.Config, manager MCPManager) (*OAuthHandler, error) {
	if oauthProvider == nil {
		return nil, MissingDependency("oauth", "oauthProvider")
	}
	if store == nil {
		return nil, MissingDependency("oauth", "store")
	}
	if store.MCPPerUserDiscoveryStore == nil {
		return nil, MissingDependency("oauth", "store.MCPPerUserDiscoveryStore")
	}
	if manager == nil {
		return nil, MissingDependency("oauth", "manager")
	}
	// A metadata-document client_id follows the base these paths are served under.
	oauthProvider.SetClientMetadataDocumentPaths(oauthCallbackPath, oauthClientMetadataPath)
	oauthProvider.SetHostedClientMetadataDocumentURL(store.GetMCPClientMetadataURL)
	oauthProvider.SetClientIdentity(store.GetMCPOAuthClientIdentity)
	return &OAuthHandler{
		store:         store,
		oauthProvider: oauthProvider,
		manager:       manager,
	}, nil
}

// RegisterRoutes registers all OAuth-related routes
func (h *OAuthHandler) RegisterRoutes(r *router.Router, middlewares ...schemas.BifrostHTTPMiddleware) {
	r.GET(oauthCallbackPath, lib.ChainMiddlewares(h.handleOAuthCallback, middlewares...))
	r.GET(oauthClientMetadataPath, lib.ChainMiddlewares(h.handleClientMetadataDocument, middlewares...))
	r.GET("/api/oauth/config/{id}/status", lib.ChainMiddlewares(h.getOAuthConfigStatus, middlewares...))
	r.DELETE("/api/oauth/config/{id}", lib.ChainMiddlewares(h.revokeOAuthConfig, middlewares...))
}

// Bifrost's OAuth client paths for upstream MCP servers.
const (
	oauthCallbackPath       = "/api/oauth/callback"
	oauthClientMetadataPath = "/api/oauth/client-metadata.json"
)

// handleClientMetadataDocument serves Bifrost's Client ID Metadata Document (unauthenticated). With a
// hosted document configured, it is the content to publish there.
func (h *OAuthHandler) handleClientMetadataDocument(ctx *fasthttp.RequestCtx) {
	base := lib.BuildBaseURL(ctx, h.store.GetMCPExternalClientURL())
	redirectURI := base + oauthCallbackPath
	identity := h.oauthProvider.ClientIdentity()
	if identity.URI == "" {
		identity.URI = base
	}
	ctx.Response.Header.Set("Cache-Control", "public, max-age=3600")
	doc := map[string]any{
		"client_id":                  h.oauthProvider.ClientMetadataDocumentURL(redirectURI),
		"client_name":                identity.Name,
		"client_uri":                 identity.URI,
		"redirect_uris":              []string{redirectURI},
		"grant_types":                []string{"authorization_code", "refresh_token"},
		"response_types":             []string{"code"},
		"token_endpoint_auth_method": "none",
		"application_type":           oauth2.ApplicationTypeFor(redirectURI),
	}
	if identity.LogoURI != "" {
		doc["logo_uri"] = identity.LogoURI
	}
	SendJSON(ctx, doc)
}

// handleOAuthCallback handles the upstream OAuth provider callback. Performs
// the token exchange server-side (needs client_secret) and then redirects the
// browser into the dashboard, which shows the user-facing success/error UX.
//
// Two flow types share this redirect_uri, distinguished by which state table
// the state token belongs to:
//   - Per-user runtime flow (Bifrost-as-client to upstream for an MCP server's
//     per-user OAuth). On success → /workspace/mcp-sessions.
//   - Server-level admin-test flow (mcpClientSheet OAuth2Authorizer popup
//     validating an OAuth config template). On success → /workspace/mcp-registry/oauth-callback
//     which posts a message to the opener window and closes itself.
//
// Error details from internal completion failures are logged server-side and
// never piped into the redirect URL — the URL ends up in browser history,
// access logs, and the Referer header, so anything that ships there is
// effectively public.
//
// GET /api/oauth/callback?state=xxx&code=yyy&error=zzz
func (h *OAuthHandler) handleOAuthCallback(ctx *fasthttp.RequestCtx) {
	state := string(ctx.QueryArgs().Peek("state"))
	code := string(ctx.QueryArgs().Peek("code"))
	errorParam := string(ctx.QueryArgs().Peek("error"))
	errorDescription := string(ctx.QueryArgs().Peek("error_description"))

	// RFC 9207: an error response is checked too, and on a mismatch nothing it says is acted on.
	if err := h.oauthProvider.CheckAuthorizationResponseIssuer(ctx, state, string(ctx.QueryArgs().Peek("iss")), ctx.QueryArgs().Has("iss")); err != nil {
		logger.Warn("[oauth] refused an authorization response: %v", err)
		h.redirectCallbackFailure(ctx, state, "Authentication failed: the response did not come from this MCP server's authorization server.")
		return
	}

	if errorParam != "" {
		h.handleCallbackError(ctx, state, errorParam, errorDescription)
		return
	}

	if state == "" || code == "" {
		SendError(ctx, fasthttp.StatusBadRequest, "Missing required parameters: state and code")
		return
	}

	// A per-user flow is finished in the browser that started it; see bindOAuthFlowToBrowser.
	if h.refuseCallbackFromAnotherBrowser(ctx, state) {
		return
	}

	// Read where a per-user flow started before completing it: completion
	// deletes the flow row on every failure after it claims it.
	origin, mcpClientID, returnURL := h.flowOrigin(ctx, state)

	// Per-user runtime flow (state lives in oauth_user_sessions).
	completion, perUserErr := h.oauthProvider.CompleteUserOAuthFlow(ctx, state, code)
	if perUserErr != nil && !errors.Is(perUserErr, schemas.ErrOAuth2NotPerUserSession) {
		// The OAuth state is the CSRF token — never log it raw; it could
		// be replayed by anyone with log access while the flow is alive.
		logger.Error("[oauth] per-user callback completion failed: err=%v", perUserErr)
		const userMsg = "OAuth authentication failed. Please try again."
		if h.redirectToReturnURL(ctx, returnURL, false, userMsg, "") {
			return
		}
		ctx.Redirect(perUserCallbackRedirect(ctx, h.store.ConfigStore, userMsg, false, origin, mcpClientID), fasthttp.StatusFound)
		return
	}
	if perUserErr == nil {
		// One use: the flow is finished.
		expireOAuthFlowCookie(ctx, state)
		pendingClient := h.discoverAfterOAuthSignIn(ctx, completion)
		if h.redirectToReturnURL(ctx, returnURL, true, "", pendingClient) {
			return
		}
		redirect := perUserCallbackRedirect(ctx, h.store.ConfigStore, "", true, origin, mcpClientID)
		if pendingClient != "" {
			redirect = withToolsPending(redirect, pendingClient)
		}
		ctx.Redirect(redirect, fasthttp.StatusFound)
		return
	}

	// Fall through: server-level admin-test flow.
	if err := h.oauthProvider.CompleteOAuthFlow(ctx, state, code); err != nil {
		logger.Error("[oauth] admin-test callback completion failed: err=%v", err)
		if h.redirectToReturnURL(ctx, returnURL, false, "OAuth authentication failed.", "") {
			return
		}
		ctx.Redirect(lib.WithBasePath("/workspace/mcp-registry/oauth-callback?status=failed&error="+url.QueryEscape("OAuth authentication failed.")), fasthttp.StatusFound)
		return
	}
	if h.redirectToReturnURL(ctx, returnURL, true, "", "") {
		return
	}
	ctx.Redirect(lib.WithBasePath("/workspace/mcp-registry/oauth-callback?status=success"), fasthttp.StatusFound)
}

// oauthFlowCookiePrefix names the cookie that ties a per-user sign-in to the browser that
// started it. The rest of the name derives from the flow's state, so several sign-ins can be
// open in one browser at once.
const oauthFlowCookiePrefix = "bf_oauth_flow_"

// oauthFlowCookieName returns the cookie name for a flow state: the prefix and the first 12 hex
// characters of the state's SHA-256. The name only finds the cookie. It proves nothing, because
// the state is in the authorize URL and in the callback URL.
func oauthFlowCookieName(state string) string {
	sum := sha256.Sum256([]byte(state))
	return oauthFlowCookiePrefix + hex.EncodeToString(sum[:])[:12]
}

// oauthFlowBindingHash is what the flow row stores for a browser secret.
func oauthFlowBindingHash(secret []byte) string {
	sum := sha256.Sum256(secret)
	return hex.EncodeToString(sum[:])
}

// bindOAuthFlowToBrowser ties the sign-in that upstreamURL starts to the browser receiving this
// response. The authentication page asks for the upstream authorize URL and then sends the
// browser there; the identity provider sends that browser back to the callback. A random value
// is set as a cookie here and its hash is stored on the flow; the callback asks for the value
// back, so the sign-in can only be finished where it was started. Without it, the upstream URL
// alone is enough: whoever opens it signs in, and the resulting credential is stored for the
// flow's virtual key, user or session, not for them. The value is random rather than worked out
// from the state because the state is in both URLs.
//
// The cookie is HttpOnly and SameSite=Lax (the callback is a top-level navigation back from the
// identity provider, which Lax allows) and expires with the flow. Starting the flow again
// replaces the stored hash, so the browser that started it last is the one that finishes it.
// An error means nothing was bound and the authorize URL must not be handed out.
func bindOAuthFlowToBrowser(ctx *fasthttp.RequestCtx, store configstore.ConfigStore, flowID, upstreamURL string) error {
	parsed, err := url.Parse(upstreamURL)
	if err != nil {
		return fmt.Errorf("upstream authorize URL does not parse: %w", err)
	}
	state := parsed.Query().Get("state")
	if state == "" {
		return errors.New("upstream authorize URL carries no state")
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return fmt.Errorf("failed to generate the browser value: %w", err)
	}
	secret := hex.EncodeToString(raw)
	recorded, err := store.RecordOAuthFlowBrowserBinding(ctx, flowID, state, oauthFlowBindingHash([]byte(secret)))
	if err != nil {
		return err
	}
	if !recorded {
		return schemas.ErrOAuth2FlowNotPending
	}
	// The cookie lives as long as the row it was bound to. An earlier read of the flow may predate
	// a renewal that gave the row this state and a later expiry.
	bound, err := store.GetOauthUserSessionByState(ctx, state)
	if err != nil {
		return err
	}
	if bound == nil {
		return schemas.ErrOAuth2FlowNotPending
	}
	cookie := fasthttp.AcquireCookie()
	defer fasthttp.ReleaseCookie(cookie)
	cookie.SetKey(oauthFlowCookieName(state))
	cookie.SetValue(secret)
	cookie.SetExpire(bound.ExpiresAt)
	cookie.SetPath("/")
	cookie.SetHTTPOnly(true)
	cookie.SetSameSite(fasthttp.CookieSameSiteLaxMode)
	if lib.RequestIsHTTPS(ctx) {
		cookie.SetSecure(true)
	}
	ctx.Response.Header.SetCookie(cookie)
	return nil
}

// expireOAuthFlowCookie deletes the browser's cookie for the flow with state.
func expireOAuthFlowCookie(ctx *fasthttp.RequestCtx, state string) {
	expired := fasthttp.AcquireCookie()
	defer fasthttp.ReleaseCookie(expired)
	expired.SetKey(oauthFlowCookieName(state))
	expired.SetPath("/")
	expired.SetExpire(fasthttp.CookieExpireDelete)
	ctx.Response.Header.SetCookie(expired)
}

// oauthFlowOtherBrowserMessage is shown when a per-user callback arrives without the flow's cookie.
const oauthFlowOtherBrowserMessage = "This sign-in was started in a different browser. Open the authentication link again and finish in the same browser."

// refuseCallbackFromAnotherBrowser turns away a per-user callback that did not come back to the
// browser that started the flow, leaving the flow pending so the user can start again. Admin
// flows are exempt: they are driven through the API as well as the dashboard, so their authorize
// URL is legitimately opened in a browser that never called Bifrost. A state that names no
// per-user flow is left to the rest of the callback. Returns true if the request was answered.
// A flow that cannot be read is answered too: the check fails closed.
func (h *OAuthHandler) refuseCallbackFromAnotherBrowser(ctx *fasthttp.RequestCtx, state string) bool {
	if h.store == nil || h.store.ConfigStore == nil {
		return false
	}
	flow, err := h.store.ConfigStore.GetOauthUserSessionByState(ctx, state)
	if err != nil {
		// Whose browser this is cannot be told, so the code is not redeemed. The flow is left
		// pending: the same browser can come back once the store answers again.
		logger.Error("[oauth] per-user callback stopped, the flow could not be read: err=%v", err)
		ctx.Redirect(perUserCallbackRedirect(ctx, h.store.ConfigStore, "Authentication could not be completed. Please try again.", false, "", ""), fasthttp.StatusFound)
		return true
	}
	if flow == nil || flow.FlowMode == string(schemas.MCPAuthModeAdmin) {
		return false
	}
	name := oauthFlowCookieName(state)
	got := ctx.Request.Header.Cookie(name)
	// A flow no browser started has no hash, and no value matches it.
	if flow.BrowserBindingHash != "" && len(got) > 0 &&
		subtle.ConstantTimeCompare([]byte(oauthFlowBindingHash(got)), []byte(flow.BrowserBindingHash)) == 1 {
		// The cookie is kept until the sign-in succeeds: a completion that fails before it claims
		// the flow leaves it pending, and this browser must still be accepted when it comes back.
		// The claim holds the hash this cookie matched, so a start from another browser since
		// this check, which rewrites the hash and keeps the state, leaves the flow pending.
		ctx.SetUserValue(schemas.BifrostContextKeyMCPOAuthFlowBrowserBinding, flow.BrowserBindingHash)
		return false
	}
	logger.Warn("[oauth] per-user callback arrived without its flow cookie: flow=%s", flow.ID)
	ctx.Redirect(perUserCallbackRedirect(ctx, h.store.ConfigStore, oauthFlowOtherBrowserMessage, false, flow.Origin, flow.MCPClientID), fasthttp.StatusFound)
	return true
}

// redirectToReturnURL sends the browser to the page the flow's caller named at initiation, with
// status (success or failed) and, on failure, error appended, and reports whether it did. The URL is
// checked against mcp_oauth_return_url_allowlist again, since the list may have changed since the
// flow started; one no longer allowed keeps the Bifrost page. A root-relative one is a dashboard
// page and gets server.base_path. pendingClient marks a sign-in whose tools are not loaded yet, as
// withToolsPending does.
func (h *OAuthHandler) redirectToReturnURL(ctx *fasthttp.RequestCtx, returnURL string, success bool, userMsg, pendingClient string) bool {
	if returnURL == "" {
		return false
	}
	resolved, err := lib.ResolveMCPOAuthReturnURL(returnURL, h.store.GetMCPOAuthReturnURLAllowlist())
	if err != nil {
		logger.Warn("[oauth] ignoring the flow's return_url: %v", err)
		return false
	}
	target, err := url.Parse(resolved)
	if err != nil {
		return false
	}
	query := target.Query()
	if success {
		query.Set("status", "success")
		query.Del("error")
	} else {
		query.Set("status", "failed")
		query.Set("error", userMsg)
	}
	if pendingClient != "" {
		query.Set("tools", "pending")
		query.Set("client", pendingClient)
	}
	target.RawQuery = query.Encode()
	if lib.IsMCPOAuthReturnPath(resolved) {
		ctx.Redirect(lib.WithBasePath(target.String()), fasthttp.StatusFound)
		return true
	}
	markLocationExternal(ctx)
	ctx.Redirect(target.String(), fasthttp.StatusFound)
	return true
}

// discoverAfterOAuthSignIn stores the discovery a caller's new OAuth token makes,
// for a client that keeps one per caller, before the callback redirects: the
// caller's next request then has the client's tools. Discovery dials the
// upstream, so it is bounded by signInDiscoveryTimeout. The token is read again
// for discovery and once more before storing, so a token revoked meanwhile leaves
// nothing behind. Sign-in succeeds even when discovery fails, since the token is
// stored: it drops the discovery an earlier sign-in left then, which the new
// token replaced, and returns the client's name, for the redirect to tell the
// caller its tools are not loaded yet and that connecting again retries. It
// returns "" when discovery succeeded or was not attempted, and for a token
// revoked meanwhile, which connecting again would not help. A client awaiting
// its admin verification serves no caller, so nothing is dialed for it: the
// earlier discovery is dropped, and connecting once the client is verified
// discovers with the new token.
func (h *OAuthHandler) discoverAfterOAuthSignIn(parent context.Context, completion *schemas.UserOAuthCompletion) string {
	store := h.store.MCPPerUserDiscoveryStore
	if completion == nil || h.store.ConfigStore == nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(parent, signInDiscoveryTimeout)
	defer cancel()
	row, err := h.store.ConfigStore.GetMCPClientByID(ctx, completion.MCPClientID)
	if err != nil || row == nil {
		if err != nil {
			logger.Warn("[oauth] failed to load MCP client %s to discover after a per-user sign-in: %v", completion.MCPClientID, err)
		}
		return ""
	}
	stored := configstore.MCPClientConfigFromTable(row)
	config := &stored
	mode, identity := completion.AuthMode, completion.Identity
	if !keepsSignInDiscovery(config, mode, identity) {
		return ""
	}
	if config.PendingVerification {
		dropSignInDiscovery(parent, store, config, mode, identity)
		return ""
	}
	token := func(ctx context.Context) (string, error) {
		return h.oauthProvider.GetUserAccessTokenByMode(ctx, mode, identity, config.ID)
	}
	accessToken, err := token(ctx)
	if err != nil {
		logger.Warn("[oauth] failed to read the new token of MCP client %s to discover after a per-user sign-in: %v", config.Name, err)
		dropSignInDiscovery(parent, store, config, mode, identity)
		return config.Name
	}
	discovery, err := h.manager.VerifyPerUserOAuthConnection(ctx, config, accessToken)
	if err != nil {
		logger.Warn("[oauth] failed to discover the tools of MCP client %s after a per-user sign-in: %v", config.Name, err)
		dropSignInDiscovery(parent, store, config, mode, identity)
		return config.Name
	}
	// Revoked while discovery ran: a discovery stored now would outlive it.
	if _, err := token(ctx); err != nil {
		dropSignInDiscovery(parent, store, config, mode, identity)
		return ""
	}
	discovery.DiscoveredAt = time.Now()
	if err := storeSignInDiscovery(ctx, store, config, mode, identity, discovery); err != nil {
		logger.Warn("[oauth] failed to store the discovery of MCP client %s after a per-user sign-in: %v", config.Name, err)
		dropSignInDiscovery(parent, store, config, mode, identity)
		return config.Name
	}
	return ""
}

// handleCallbackError handles ?error= responses. The upstream error is only logged, so provider text
// never reaches browser history or Referer.
func (h *OAuthHandler) handleCallbackError(ctx *fasthttp.RequestCtx, state, errorParam, errorDescription string) {
	// Don't log state (CSRF token, replayable while flow is alive).
	logger.Warn("[oauth] upstream callback error: error=%s description=%s", errorParam, errorDescription)
	h.redirectCallbackFailure(ctx, state, "Authentication was denied or failed. Please try again.")
}

// redirectCallbackFailure redirects to the failure page of the flow's origin, the admin popup or the
// per-user sessions page. An admin flow is marked failed; a per-user one stays pending for a retry.
func (h *OAuthHandler) redirectCallbackFailure(ctx *fasthttp.RequestCtx, state, userMsg string) {
	isAdminTestFlow := false
	var origin, mcpClientID, returnURL string
	if state != "" {
		flow, err := h.store.ConfigStore.GetOauthUserSessionByState(ctx, state)
		switch {
		case err != nil:
			// Lookup failed — we can't reliably classify the flow. Default
			// to the per-user (full-page) route since that's the common
			// case; the popup-callback page expects window.opener and would
			// strand a per-user caller on a "you can close this tab" view.
			// Log the underlying cause for diagnostics.
			logger.Error("[oauth] failed to look up oauth flow by state for callback error: err=%v", err)
		case flow != nil:
			isAdminTestFlow = flow.FlowMode == "admin"
			origin, mcpClientID, returnURL = flow.Origin, flow.MCPClientID, flow.ReturnURL
			if isAdminTestFlow {
				flow.Status = "failed"
				if updateErr := h.store.ConfigStore.UpdateOauthUserSession(ctx, flow); updateErr != nil {
					logger.Warn("[oauth] failed to mark oauth flow as failed: id=%s err=%v", flow.ID, updateErr)
				}
			}
		}
	}
	if h.redirectToReturnURL(ctx, returnURL, false, userMsg, "") {
		return
	}
	if isAdminTestFlow {
		ctx.Redirect(lib.WithBasePath("/workspace/mcp-registry/oauth-callback?status=failed&error="+url.QueryEscape(userMsg)), fasthttp.StatusFound)
		return
	}
	ctx.Redirect(perUserCallbackRedirect(ctx, h.store.ConfigStore, userMsg, false, origin, mcpClientID), fasthttp.StatusFound)
}

// flowOrigin returns the dashboard page the flow under state started from, its
// MCP client and the return URL its caller named. A failed lookup is logged and
// returns none of them, which keeps the default page.
func (h *OAuthHandler) flowOrigin(ctx context.Context, state string) (origin, mcpClientID, returnURL string) {
	if state == "" || h.store.ConfigStore == nil {
		return "", "", ""
	}
	flow, err := h.store.ConfigStore.GetOauthUserSessionByState(ctx, state)
	if err != nil {
		logger.Warn("[oauth] failed to look up where the oauth flow started: err=%v", err)
		return "", "", ""
	}
	if flow == nil {
		return "", "", ""
	}
	return flow.Origin, flow.MCPClientID, flow.ReturnURL
}

// oauthReturnURLRequest is the optional body of a route that starts an OAuth sign-in.
type oauthReturnURLRequest struct {
	ReturnURL string `json:"return_url"`
}

// bodyOAuthReturnURL reads return_url from an optional JSON body and checks it with
// checkOAuthReturnURL. It writes the 400 and returns false when the body or the URL is refused.
func bodyOAuthReturnURL(ctx *fasthttp.RequestCtx, store *lib.Config) (string, bool) {
	body := bytes.TrimSpace(ctx.PostBody())
	if len(body) == 0 {
		return "", true
	}
	var req oauthReturnURLRequest
	if err := json.Unmarshal(body, &req); err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, fmt.Sprintf("Invalid request body: %v", err))
		return "", false
	}
	return checkOAuthReturnURL(ctx, store, req.ReturnURL)
}

// checkOAuthReturnURL checks a caller's return_url against mcp_oauth_return_url_allowlist and returns
// the form stored on the flow. It writes the 400 and returns false when the URL is refused.
func checkOAuthReturnURL(ctx *fasthttp.RequestCtx, store *lib.Config, returnURL string) (string, bool) {
	resolved, err := lib.ResolveMCPOAuthReturnURL(returnURL, store.GetMCPOAuthReturnURLAllowlist())
	if err != nil {
		SendError(ctx, fasthttp.StatusBadRequest, err.Error())
		return "", false
	}
	return resolved, true
}

// perUserCallbackRedirect picks the post-callback destination for a per-user
// flow. A sign-in started from a known dashboard page (origin) returns there,
// naming the MCP client and whether it succeeded; only the pages listed here
// are ever redirected to. The origin alone decides it, whatever session cookie
// the callback carries: only connect records an origin, and connect needs a
// signed-in user, so the flow was started from that page; the page asks for a
// sign-in again if the session has ended meanwhile. Otherwise the visitor's
// dashboard session decides: admins land back on the sessions list (full
// chrome) with either ?completed=1 (success) or ?error=... (failure), and
// anonymous temp-token visitors land on the public MinimalShell pages
// (/auth-success or /auth-failed) which don't require a cookie. This mirrors
// the model used by the temp-token-aware UI: keep admins in the dashboard,
// route end users to chrome-less landings. Paths carry server.base_path so the
// browser lands back under the proxy prefix.
func perUserCallbackRedirect(ctx *fasthttp.RequestCtx, store configstore.ConfigStore, userMsg string, success bool, origin, mcpClientID string) string {
	switch origin {
	case configstoreTables.MCPOauthFlowOriginHome:
		if success {
			return lib.WithBasePath("/workspace/home?tab=access&sign_in=connected&mcp_client_id=" + url.QueryEscape(mcpClientID))
		}
		return lib.WithBasePath("/workspace/home?tab=access&sign_in=failed&mcp_client_id=" + url.QueryEscape(mcpClientID) + "&error=" + url.QueryEscape(userMsg))
	}
	cookieToken := string(ctx.Request.Header.Cookie("token"))
	authenticated := cookieToken != "" && validateSession(ctx, store, cookieToken)
	if success {
		if authenticated {
			return lib.WithBasePath("/workspace/mcp-sessions?completed=1")
		}
		return lib.WithBasePath("/workspace/mcp-sessions/auth-success")
	}
	if authenticated {
		return lib.WithBasePath("/workspace/mcp-sessions?error=" + url.QueryEscape(userMsg))
	}
	return lib.WithBasePath("/workspace/mcp-sessions/auth-failed?error=" + url.QueryEscape(userMsg))
}

// withToolsPending marks a per-user sign-in success redirect to say clientName's
// tools could not be loaded yet, for the page to tell the caller to connect again.
// Only the name travels in the URL, never the error, which can carry upstream
// details: a URL is kept in browser history and proxy logs.
func withToolsPending(redirect, clientName string) string {
	sep := "?"
	if strings.Contains(redirect, "?") {
		sep = "&"
	}
	return redirect + sep + "tools=pending&client=" + url.QueryEscape(clientName)
}

// resolveOAuthFlowPollStatus folds an admin-mode flow row into the status a
// poller should act on. TableOauthConfig.Status alone cannot drive a
// reauthorize poll: it is write-once and never regresses from "authorized"
// (see isPrematureOAuthCompletion), so a client redoing consent after an
// earlier successful auth reads "authorized" from the very first poll, long
// before the admin has signed in upstream. The flow row is the live signal:
//   - pending (or claiming, the transient state while a callback is being
//     processed) and not yet past its deadline: still waiting on the callback
//   - pending but past its deadline: the callback never came
//   - failed: the upstream provider denied or errored before redirecting back
//   - gone: CompleteOAuthFlow ran and cleaned the row up, success or failure
//     alike; the config status then says which (it is written in the same
//     completion, before the row is removed)
//
// A gone row with the config still "pending" can only mean the bootstrap
// flow expired and was swept without ever completing, so that reads as
// expired rather than as a pending flow a poller would wait on forever.
func resolveOAuthFlowPollStatus(flow *configstoreTables.TableMCPOauthFlow, configStatus string, now time.Time) string {
	if flow != nil {
		switch flow.Status {
		case "failed":
			return "failed"
		case "claiming":
			return "pending"
		case "pending":
			if now.After(flow.ExpiresAt) {
				return "expired"
			}
			return "pending"
		}
	}
	switch configStatus {
	case "authorized", "failed":
		return configStatus
	default:
		return "expired"
	}
}

// getOAuthConfigStatus returns the current status of an OAuth config
// GET /api/oauth/config/{id}/status[?flow_id=...]
//
// Without flow_id the status is the config row's own bootstrap status, which
// is what create-time flows poll (their config starts "pending"). With
// flow_id (returned by POST /api/mcp/client/{id}/reauthorize) the status is
// resolved from that flow row instead, see resolveOAuthFlowPollStatus.
func (h *OAuthHandler) getOAuthConfigStatus(ctx *fasthttp.RequestCtx) {
	configID := ctx.UserValue("id").(string)

	oauthConfig, err := h.store.ConfigStore.GetOauthConfigByID(ctx, configID)
	if err != nil {
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("Failed to get OAuth config: %v", err))
		return
	}

	if oauthConfig == nil {
		SendError(ctx, fasthttp.StatusNotFound, "OAuth config not found")
		return
	}

	// expires_at (the flow's own PKCE-attempt deadline) lived on this row
	// before the flow table split it out onto TableMCPOauthFlow — dropped
	// from this response rather than joined in: the popup UI that polls this
	// endpoint (oauth2Authorizer.tsx) only ever branches on status, never
	// reads a deadline for a live countdown.
	response := map[string]interface{}{
		"id":         oauthConfig.ID,
		"status":     oauthConfig.Status,
		"created_at": oauthConfig.CreatedAt,
	}

	if flowID := string(ctx.QueryArgs().Peek("flow_id")); flowID != "" {
		flow, flowErr := h.store.ConfigStore.GetOauthFlowByID(ctx, flowID)
		if flowErr != nil {
			SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("Failed to get OAuth flow: %v", flowErr))
			return
		}
		// A flow that exists but belongs to another config is answered as
		// not found rather than folded in: the caller-supplied id must not
		// let a poll on config A read the state of config B's flow.
		if flow != nil && flow.OauthConfigID != configID {
			SendError(ctx, fasthttp.StatusNotFound, "OAuth flow not found for this OAuth config")
			return
		}
		response["flow_id"] = flowID
		if flow != nil {
			response["flow_status"] = flow.Status
		}
		response["status"] = resolveOAuthFlowPollStatus(flow, oauthConfig.Status, time.Now())
	}

	if response["status"] == "authorized" {
		// Resolve the shared token row via (oauth_config_id, auth_mode='shared')
		// — the replacement for the retired TableOauthConfig.TokenID FK shortcut.
		token, err := h.store.ConfigStore.GetSharedOauthTokenByConfigID(ctx, configID)
		if err == nil && token != nil {
			response["token_id"] = token.ID
			if token.ExpiresAt != nil {
				response["token_expires_at"] = token.ExpiresAt
			}
			response["token_scopes"] = token.Scopes
		}
	}

	SendJSON(ctx, response)
}

// auditOAuthConfigBefore snapshots an OAuth config for the audit log with URL credentials stripped.
func auditOAuthConfigBefore(cfg *configstoreTables.TableOauthConfig) map[string]any {
	return map[string]any{
		"status":        cfg.Status,
		"authorize_url": lib.RedactURLCredentials(cfg.AuthorizeURL),
		"token_url":     lib.RedactURLCredentials(cfg.TokenURL),
		"server_url":    lib.RedactURLCredentials(cfg.ServerURL),
	}
}

// revokeOAuthConfig revokes an OAuth configuration and its associated token
// DELETE /api/oauth/config/{id}
func (h *OAuthHandler) revokeOAuthConfig(ctx *fasthttp.RequestCtx) {
	configID := ctx.UserValue("id").(string)

	var before map[string]any
	if h.store.ConfigStore != nil {
		cfg, err := h.store.ConfigStore.GetOauthConfigByID(ctx, configID)
		if err != nil {
			SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("Failed to load OAuth config: %v", err))
			return
		}
		if cfg == nil {
			SendError(ctx, fasthttp.StatusNotFound, "oauth config not found")
			return
		}
		before = auditOAuthConfigBefore(cfg)
	}

	if err := h.oauthProvider.RevokeToken(ctx, configID); err != nil {
		SendError(ctx, fasthttp.StatusInternalServerError, fmt.Sprintf("Failed to revoke OAuth token: %v", err))
		return
	}

	lib.RecordAuditChange(ctx, "oauth_config.token_revoked", "oauth_config", configID, configID, before, nil)
	SendJSON(ctx, map[string]interface{}{
		"message": "OAuth token revoked successfully",
	})
}

// OAuthInitiationRequest represents the request to initiate an OAuth flow
type OAuthInitiationRequest struct {
	ClientID        *schemas.SecretVar `json:"client_id"`
	ClientSecret    *schemas.SecretVar `json:"client_secret"`
	AuthorizeURL    string             `json:"authorize_url"`
	TokenURL        string             `json:"token_url"`
	RegistrationURL string             `json:"registration_url"`
	RedirectURI     string             `json:"redirect_uri"`
	Scopes          []string           `json:"scopes"`
	ServerURL       string             `json:"server_url"` // For OAuth discovery
	Resource        string             `json:"resource"`   // OAuth resource indicator (RFC 8707)

	RequirePublicTarget       bool   `json:"-"` // Server-set from the MCP client: OAuth requests may reach only public addresses
	ClientMetadataURL         string `json:"-"` // Server-set: Bifrost's Client ID Metadata Document URL
	ReturnURL                 string `json:"-"` // Server-set: the caller's checked return_url
	UseClientMetadataDocument bool   `json:"-"` // From the request's oauth_config: register with that document
}

// InitiateOAuthFlow initiates an OAuth flow and returns the authorization URL
// This is called internally by the MCP client creation endpoint
func (h *OAuthHandler) InitiateOAuthFlow(ctx context.Context, req OAuthInitiationRequest) (*schemas.OAuth2FlowInitiation, error) {
	var registrationURL *string
	if req.RegistrationURL != "" {
		registrationURL = &req.RegistrationURL
	}

	config := &schemas.OAuth2Config{
		ClientID:        req.ClientID,
		ClientSecret:    req.ClientSecret,
		AuthorizeURL:    req.AuthorizeURL,
		TokenURL:        req.TokenURL,
		RegistrationURL: registrationURL,
		RedirectURI:     req.RedirectURI,
		Scopes:          req.Scopes,
		ServerURL:       req.ServerURL,
		Resource:        req.Resource,

		RequirePublicTarget:       req.RequirePublicTarget,
		ClientMetadataURL:         req.ClientMetadataURL,
		UseClientMetadataDocument: req.UseClientMetadataDocument,
		ReturnURL:                 req.ReturnURL,
	}

	return h.oauthProvider.InitiateOAuthFlow(ctx, config)
}

// StorePendingMCPClient stores an MCP client config in the database while waiting for OAuth completion
// This supports multi-instance deployments where OAuth callback may hit a different server instance
func (h *OAuthHandler) StorePendingMCPClient(oauthConfigID string, mcpClientConfig schemas.MCPClientConfig) error {
	return h.oauthProvider.StorePendingMCPClient(oauthConfigID, mcpClientConfig)
}

// GetPendingMCPClient retrieves a pending MCP client config by oauth_config_id
func (h *OAuthHandler) GetPendingMCPClient(oauthConfigID string) (*schemas.MCPClientConfig, error) {
	return h.oauthProvider.GetPendingMCPClient(oauthConfigID)
}

// RemovePendingMCPClient removes a pending MCP client after OAuth completion.
func (h *OAuthHandler) RemovePendingMCPClient(oauthConfigID string) error {
	return h.oauthProvider.RemovePendingMCPClient(oauthConfigID)
}

// GetAccessToken retrieves the access token for a given oauth_config_id.
// Used during per-user OAuth setup to get the admin's temporary token for verification.
func (h *OAuthHandler) GetAccessToken(ctx context.Context, oauthConfigID string) (string, error) {
	return h.oauthProvider.GetAccessToken(ctx, oauthConfigID)
}

// RevokeToken revokes the OAuth token for a given oauth_config_id.
// Used during per-user OAuth setup to discard the admin's temporary token after verification.
func (h *OAuthHandler) RevokeToken(ctx context.Context, oauthConfigID string) error {
	return h.oauthProvider.RevokeToken(ctx, oauthConfigID)
}
