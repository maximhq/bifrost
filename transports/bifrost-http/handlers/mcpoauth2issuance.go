package handlers

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/bytedance/sonic"
	"github.com/fasthttp/router"
	"github.com/google/uuid"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configtables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/framework/temptoken"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/tidwall/gjson"
	"github.com/valyala/fasthttp"
)

// OAuth2IssuanceHandler implements the three downstream OAuth2 endpoints:
//
//   - POST /oauth2/register   — RFC 7591 Dynamic Client Registration
//   - GET  /oauth2/authorize  — Authorization endpoint (PKCE-S256, RFC 8707)
//   - POST /oauth2/token      — Token endpoint (auth-code + refresh grants, plus
//     any grant an OAuth2Extensions serves)
type OAuth2IssuanceHandler struct {
	store      *lib.Config
	tempTokens *temptoken.Service // optional; nil = no consent temp-token minted
	// identityResolver mirrors the consent handler's resolver. It is consulted
	// only to decide whether DisableVKIdentity is in effect (it is honored only
	// when user identity is available). May be nil — VK refresh is never blocked
	// then, matching availableModes which keeps offering vk without a resolver.
	identityResolver OAuth2IdentityResolver
	// extensions serves grant types the handler does not; nil when none.
	extensions     OAuth2Extensions
	clientMetadata *oauth2ClientMetadataResolver // resolves Client ID Metadata Document client_ids
	// registerLimiter bounds dynamic client registrations per remote address.
	registerLimiter *ipRateLimiter
}

// Dynamic client registration is anonymous and each accepted registration is a
// stored row that the orphan sweep keeps for a day. An MCP client registers once
// and caches its client_id, so a real deployment sees a handful of registrations
// per address. The limit sits far above that and bounds how fast one address can
// add rows. Like the other limiters here it is keyed by the remote address and
// keeps its windows in a live-store table.
const (
	oauth2RegisterLimit       = 60
	oauth2RegisterLimitWindow = time.Hour
	// oauth2RegisterWindowsTable is the live-store table the registration limit
	// keeps its per-address windows in.
	oauth2RegisterWindowsTable = "oauth2_register_windows"
)

// NewOAuth2IssuanceHandler creates a new issuance handler. store is required. tempTokens may be
// nil. identityResolver may be nil; the VK-refresh cutoff then degrades to a no-op, consistent
// with the consent handler offering vk when no resolver is present.
func NewOAuth2IssuanceHandler(store *lib.Config, tempTokens *temptoken.Service, identityResolver OAuth2IdentityResolver) (*OAuth2IssuanceHandler, error) {
	if store == nil {
		return nil, MissingDependency("oauth2 issuance", "store")
	}
	return &OAuth2IssuanceHandler{store: store, tempTokens: tempTokens, identityResolver: identityResolver, clientMetadata: defaultClientMetadataResolver}, nil
}

// LimitRegistrations bounds dynamic client registrations per remote address,
// keeping the windows in live. It is called once, on the handler whose routes
// are registered; a handler built only to issue tokens serves no registration
// and needs none. A live store holds one table of a name, so a second handler
// on the same store cannot take the limit as well.
func (h *OAuth2IssuanceHandler) LimitRegistrations(live *livestore.Store) error {
	if live == nil {
		return fmt.Errorf("oauth2 registration limit: %w", livestore.ErrNoLiveStore)
	}
	limiter, err := newIPRateLimiter(live, oauth2RegisterWindowsTable, oauth2RegisterLimit, oauth2RegisterLimitWindow)
	if err != nil {
		return err
	}
	h.registerLimiter = limiter
	return nil
}

// Bounds on the client-controlled free-text fields of the issuance endpoints.
// Registration and authorization are anonymous and the backing columns are
// unbounded text, so these caps are what keeps an unauthenticated caller from
// parking request-body-sized payloads in the config store. They are enforced
// before any row is written and sit well above what real clients send (the
// longest pinned by regression tests is a 4096-char state and a 1024-char
// client_name), so they bound abuse without constraining legitimate clients.
const (
	maxOAuth2ClientNameLen    = 2048
	maxOAuth2ScopeLen         = 4096
	maxOAuth2StateLen         = 8192
	maxOAuth2CodeChallengeLen = 128
	maxOAuth2RedirectURIs     = 32
	maxOAuth2RedirectURILen   = 2048
)

// The client authentication methods the token endpoint accepts (RFC 7591 §2).
// none is a public client; the two secret methods require the client to present
// the secret it was issued at registration.
const (
	oauth2AuthMethodNone        = configtables.OAuth2AuthMethodNone
	oauth2AuthMethodSecretBasic = configtables.OAuth2AuthMethodSecretBasic
	oauth2AuthMethodSecretPost  = configtables.OAuth2AuthMethodSecretPost
)

// RegisterRoutes wires the three OAuth2 issuance routes.
func (h *OAuth2IssuanceHandler) RegisterRoutes(r *router.Router, middlewares ...schemas.BifrostHTTPMiddleware) {
	// These routes are public — no auth middleware applied. Each handler 404s
	// when MCP OAuth is disabled (see issuanceEnabled).
	r.POST("/oauth2/register", h.handleRegister)
	r.GET("/oauth2/authorize", h.handleAuthorize)
	r.POST("/oauth2/token", h.handleToken)
}

// issuanceEnabled reports whether the authorization server is on, using the
// same predicate as the discovery handler so that disabling MCP OAuth
// (mcp_server_auth_mode=headers) disables the issuer and not just its metadata.
// Every issuance handler returns 404 when this is false, matching discovery.
func (h *OAuth2IssuanceHandler) issuanceEnabled() bool {
	return h.store.ClientSettings().IsMCPOAuthDiscoveryEnabled()
}

// --- POST /oauth2/register (RFC 7591 DCR) ---

type dcrRequest struct {
	ClientName              string   `json:"client_name"`
	RedirectURIs            []string `json:"redirect_uris"`
	GrantTypes              []string `json:"grant_types"`
	ResponseTypes           []string `json:"response_types"`
	TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
	Scope                   string   `json:"scope"`
	ApplicationType         string   `json:"application_type"` // accepted, not enforced
}

// oauth2ClientMetadataError is an OAuth error for invalid client metadata.
type oauth2ClientMetadataError struct{ code, description string }

func (e *oauth2ClientMetadataError) Error() string { return e.description }

// httpStatus is 503 for a resolver at its fetch limit, else 400.
func (e *oauth2ClientMetadataError) httpStatus() int {
	if e.code == "temporarily_unavailable" {
		return fasthttp.StatusServiceUnavailable
	}
	return fasthttp.StatusBadRequest
}

// oauth2ClientGrantTypes are the grants a registered or CIMD client can hold: the token endpoint
// only implements the authorization-code and refresh-token grants for them.
var oauth2ClientGrantTypes = []string{"authorization_code", "refresh_token"}

// offeredOAuth2GrantTypes keeps the requested grant types this server offers, in their original order.
func offeredOAuth2GrantTypes(requested []string) []string {
	offered := make([]string, 0, len(requested))
	for _, gt := range requested {
		if slices.Contains(oauth2ClientGrantTypes, gt) && !slices.Contains(offered, gt) {
			offered = append(offered, gt)
		}
	}
	return offered
}

// validateOAuth2ClientMetadata validates DCR or CIMD client metadata and returns its grant types,
// response types and scope with defaults applied. Redirects must be https or loopback http
// (RFC 9700 §4.1.3), unless administrator-approved.
func validateOAuth2ClientMetadata(store *lib.Config, req dcrRequest) (grantTypes, responseTypes []string, scope string, err *oauth2ClientMetadataError) {
	reject := func(code, format string, args ...any) ([]string, []string, string, *oauth2ClientMetadataError) {
		return nil, nil, "", &oauth2ClientMetadataError{code: code, description: fmt.Sprintf(format, args...)}
	}
	if len(req.RedirectURIs) == 0 {
		return reject("invalid_redirect_uri", "redirect_uris is required")
	}
	if len(req.RedirectURIs) > maxOAuth2RedirectURIs {
		return reject("invalid_redirect_uri", "at most %d redirect_uris are allowed", maxOAuth2RedirectURIs)
	}
	if len(req.ClientName) > maxOAuth2ClientNameLen {
		return reject("invalid_client_metadata", "client_name exceeds %d bytes", maxOAuth2ClientNameLen)
	}
	if len(req.Scope) > maxOAuth2ScopeLen {
		return reject("invalid_client_metadata", "scope exceeds %d bytes", maxOAuth2ScopeLen)
	}
	for _, uri := range req.RedirectURIs {
		if len(uri) > maxOAuth2RedirectURILen {
			return reject("invalid_redirect_uri", "redirect_uri exceeds %d bytes", maxOAuth2RedirectURILen)
		}
		if !oauth2RedirectAllowed(store, uri) {
			return reject("invalid_redirect_uri", "redirect_uri %q must be a valid local callback or an administrator-approved remote callback", redirectURIForMessage(uri))
		}
	}
	// Only public clients supported.
	if req.TokenEndpointAuthMethod != "" && req.TokenEndpointAuthMethod != "none" {
		return reject("invalid_client_metadata", "only token_endpoint_auth_method=none is supported")
	}
	grantTypes = req.GrantTypes
	if len(grantTypes) == 0 {
		grantTypes = []string{"authorization_code"}
	}
	for _, gt := range grantTypes {
		if !slices.Contains(oauth2ClientGrantTypes, gt) {
			return reject("invalid_client_metadata", "unsupported grant_type")
		}
	}
	responseTypes = req.ResponseTypes
	if len(responseTypes) == 0 {
		responseTypes = []string{"code"}
	}
	// The authorize endpoint only implements response_type=code.
	for _, rt := range responseTypes {
		if rt != "code" {
			return reject("invalid_client_metadata", "unsupported response_type")
		}
	}
	scope = req.Scope
	if scope == "" {
		scope = "mcp"
	}
	return grantTypes, responseTypes, scope, nil
}

func (h *OAuth2IssuanceHandler) handleRegister(ctx *fasthttp.RequestCtx) {
	if !h.issuanceEnabled() {
		ctx.SetStatusCode(fasthttp.StatusNotFound)
		return
	}
	if h.store.ConfigStore == nil {
		sendOAuthError(ctx, fasthttp.StatusServiceUnavailable, "server_error", "config store unavailable")
		return
	}

	var req dcrRequest
	if err := sonic.Unmarshal(ctx.PostBody(), &req); err != nil {
		logRegisterFailure(ctx, "invalid_request", "malformed request body")
		sendOAuthError(ctx, fasthttp.StatusBadRequest, "invalid_request", "malformed request body")
		return
	}
	// A confidential client registers with the auth method it will use at the
	// token endpoint. The shared metadata validation only accepts public
	// clients — a CIMD client must stay public — so the method is checked here
	// and the request is presented to the validator as the public client it
	// resembles. An unknown method is left alone so the validator rejects it.
	authMethod := req.TokenEndpointAuthMethod
	if authMethod == "" {
		authMethod = oauth2AuthMethodNone
	}
	if authMethod == oauth2AuthMethodSecretBasic || authMethod == oauth2AuthMethodSecretPost {
		req.TokenEndpointAuthMethod = oauth2AuthMethodNone
	}
	grantTypes, responseTypes, scope, metadataErr := validateOAuth2ClientMetadata(h.store, req)
	if metadataErr != nil {
		logRegisterFailure(ctx, metadataErr.code, metadataErr.description)
		sendOAuthError(ctx, fasthttp.StatusBadRequest, metadataErr.code, metadataErr.description)
		return
	}

	// Counted once the request is a valid registration, so a client retrying a
	// malformed body does not spend its allowance. A valid attempt counts whether
	// or not the insert below succeeds: a store that is failing must not become a
	// way to retry without limit.
	if h.registerLimiter != nil && !h.registerLimiter.allow(ctx.RemoteIP().String(), time.Now()) {
		ctx.Response.Header.Set("Retry-After", strconv.Itoa(int(oauth2RegisterLimitWindow.Seconds())))
		sendOAuthError(ctx, fasthttp.StatusTooManyRequests, "temporarily_unavailable", "too many client registrations from this address; try again later")
		return
	}

	clientID := uuid.New().String()
	client := &configtables.TableOAuth2Client{
		ID:                      uuid.New().String(),
		ClientID:                clientID,
		ClientName:              req.ClientName,
		RedirectURIs:            req.RedirectURIs,
		GrantTypes:              grantTypes,
		Scope:                   scope,
		CreatedAt:               time.Now(),
		TokenEndpointAuthMethod: authMethod,
	}
	// A confidential client is issued its secret here and never again: only the
	// hash is stored.
	var clientSecret string
	if authMethod == oauth2AuthMethodSecretBasic || authMethod == oauth2AuthMethodSecretPost {
		secret, err := generateSecureToken(32)
		if err != nil {
			logRegisterFailure(ctx, "server_error", "failed to generate client secret")
			sendOAuthError(ctx, fasthttp.StatusInternalServerError, "server_error", "failed to register client")
			return
		}
		clientSecret = secret
		client.ClientSecretHash = hashSHA256Hex(secret)
	}
	if err := h.store.ConfigStore.CreateOAuth2Client(ctx, client); err != nil {
		logRegisterFailure(ctx, "server_error", "failed to store client")
		sendOAuthError(ctx, fasthttp.StatusInternalServerError, "server_error", "failed to register client")
		return
	}

	ctx.SetStatusCode(fasthttp.StatusCreated)
	ctx.SetContentType("application/json")
	// The body can carry a client_secret, so neither clients nor intermediaries
	// may store it (RFC 7591 §3.2.1, as for token responses).
	ctx.Response.Header.Set("Cache-Control", "no-store")
	ctx.Response.Header.Set("Pragma", "no-cache")
	body := map[string]any{
		"client_id":                  clientID,
		"client_id_issued_at":        client.CreatedAt.Unix(),
		"grant_types":                grantTypes,
		"response_types":             responseTypes,
		"redirect_uris":              req.RedirectURIs,
		"token_endpoint_auth_method": authMethod,
		"scope":                      scope,
	}
	if clientSecret != "" {
		body["client_secret"] = clientSecret
		// RFC 7591 §3.2: 0 means the secret does not expire.
		body["client_secret_expires_at"] = 0
	}
	data, err := sonic.Marshal(body)
	if err != nil {
		logRegisterFailure(ctx, "server_error", "failed to marshal response")
		sendOAuthError(ctx, fasthttp.StatusInternalServerError, "server_error", "failed to marshal response")
		return
	}
	ctx.SetBody(data)
}

// logRegisterFailure warns about a registration that did not succeed. Only the
// error code and description are logged — never the request body or any header.
// A rejected redirect URI appears in the description only as scheme, host and
// path (see redirectURIForMessage).
func logRegisterFailure(ctx *fasthttp.RequestCtx, code, description string) {
	logger.Warn("[oauth2-register] rejected error=%q error_description=%q remote_ip=%s", code, description, ctx.RemoteIP().String())
}

// redirectURIForMessage reduces a rejected redirect URI to scheme://host/path for
// error messages and logs. Userinfo, query and fragment are dropped because they
// can carry credentials or other caller data; what is left is enough to see which
// callback the allowlist refused. A URI that does not parse is not echoed at all.
func redirectURIForMessage(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" {
		return "(unparseable)"
	}
	return (&url.URL{Scheme: u.Scheme, Host: u.Host, Path: u.Path}).String()
}

// --- GET /oauth2/authorize ---

func (h *OAuth2IssuanceHandler) handleAuthorize(ctx *fasthttp.RequestCtx) {
	if !h.issuanceEnabled() {
		ctx.SetStatusCode(fasthttp.StatusNotFound)
		return
	}
	if h.store.ConfigStore == nil {
		sendOAuthError(ctx, fasthttp.StatusServiceUnavailable, "server_error", "config store unavailable")
		return
	}

	q := ctx.QueryArgs()
	clientID := string(q.Peek("client_id"))
	redirectURIRaw := string(q.Peek("redirect_uri"))
	state := string(q.Peek("state"))
	codeChallenge := string(q.Peek("code_challenge"))
	codeChallengeMethod := string(q.Peek("code_challenge_method"))
	resource := string(q.Peek("resource"))
	scope := string(q.Peek("scope"))

	// Bound every parameter that ends up in the authorize-request row before
	// touching the store. Answered directly (not via redirect) so an oversize
	// value is neither persisted nor echoed back in a Location header.
	if len(state) > maxOAuth2StateLen || len(scope) > maxOAuth2ScopeLen || len(codeChallenge) > maxOAuth2CodeChallengeLen {
		sendOAuthError(ctx, fasthttp.StatusBadRequest, "invalid_request", "state, scope or code_challenge exceeds the maximum length")
		return
	}

	// Below 2025-11-25 metadata documents are not advertised, so a new sign-in with one is refused.
	// Grants already issued to one keep refreshing.
	if isClientMetadataDocumentID(clientID) && !clientMetadataDocumentsAllowed(h.store) {
		sendOAuthError(ctx, fasthttp.StatusBadRequest, "invalid_client", "client ID metadata documents are not accepted; register the client instead")
		return
	}

	// Validate client exists before using redirect_uri. No state is created until
	// both the client and its redirect_uri have been verified.
	client, metadataErr, err := lookupOAuth2Client(ctx, h.store, h.clientMetadata, clientID)
	if metadataErr != nil {
		sendOAuthError(ctx, metadataErr.httpStatus(), metadataErr.code, metadataErr.description)
		return
	}
	if err != nil || client == nil {
		if errors.Is(err, configstore.ErrNotFound) {
			sendOAuthError(ctx, fasthttp.StatusBadRequest, "invalid_client", "unknown client_id")
			return
		}
		sendOAuthError(ctx, fasthttp.StatusInternalServerError, "server_error", "failed to look up client")
		return
	}

	// Validate redirect_uri (loopback any-port per RFC 8252 §7.3).
	if !oauth2RedirectAllowed(h.store, redirectURIRaw) || !matchRedirectURI(redirectURIRaw, client.RedirectURIs) {
		sendOAuthError(ctx, fasthttp.StatusBadRequest, "invalid_redirect_uri", "redirect_uri not registered for this client")
		return
	}

	// From here errors redirect to the client.
	redirectError := func(errCode, description string) {
		redirectWithParams(ctx, redirectURIRaw, map[string]string{
			"error":             errCode,
			"error_description": description,
			"state":             state,
		})
	}

	// Constrain the requested scope to what the client registered for. scope is
	// later copied into the access-token and refresh-token state, so a client must
	// not be able to request a broader scope than it registered. An omitted scope
	// defaults to the client's registered scope.
	registeredScope := client.Scope
	if registeredScope == "" {
		registeredScope = "mcp"
	}
	if scope == "" {
		scope = registeredScope
	} else if !scopeWithinRegistered(scope, registeredScope) {
		redirectError("invalid_scope", "requested scope exceeds the scope registered for this client")
		return
	}

	if string(q.Peek("response_type")) != "code" {
		redirectError("unsupported_response_type", "only response_type=code is supported")
		return
	}
	if codeChallengeMethod != "S256" {
		redirectError("invalid_request", "code_challenge_method must be S256")
		return
	}
	if codeChallenge == "" {
		redirectError("invalid_request", "code_challenge is required")
		return
	}
	// RFC 8707: bind the grant to this server's single protected resource. /mcp
	// is the only resource we issue tokens for and token verification pins the
	// audience to it. A client that omits resource (e.g. one that doesn't fetch
	// the protected-resource metadata) defaults to the canonical /mcp resource
	// since there is exactly one; a client that does send it must match.
	// With several issuers the browser may reach this on another hostname than the
	// client discovered, so any configured issuer's /mcp is accepted; an omitted
	// resource binds the grant to the primary issuer.
	if resource == "" {
		resource = oauth2AcceptedIssuers(ctx, h.store)[0] + "/mcp"
	} else if !oauth2ResourceServed(ctx, h.store, resource, oauth2MCPResourceURL(ctx, h.store)) {
		redirectError("invalid_target", "resource does not identify this MCP server")
		return
	}

	cfg := oauth2ServerCfg(h.store)
	authCodeTTL := cfg.AuthCodeTTL
	if authCodeTTL <= 0 {
		authCodeTTL = configtables.DefaultAuthCodeTTL
	} else if authCodeTTL > configtables.MaxAuthCodeTTL {
		// Defense in depth: the API rejects an over-max value at save and config
		// load rejects it at startup, so this should be unreachable — but clamp
		// anyway so a code can never be minted with a lifetime above the cap.
		authCodeTTL = configtables.MaxAuthCodeTTL
	}

	req := &configtables.TableOAuth2AuthorizeRequest{
		ID:                  uuid.New().String(),
		ClientID:            client.ClientID,
		RedirectURI:         redirectURIRaw,
		State:               state,
		Scope:               scope,
		Resource:            resource,
		CodeChallenge:       codeChallenge,
		CodeChallengeMethod: codeChallengeMethod,
		Status:              configtables.OAuth2AuthorizeRequestStatusPending,
		ExpiresAt:           time.Now().Add(time.Duration(authCodeTTL) * time.Second),
		CreatedAt:           time.Now(),
		UpdatedAt:           time.Now(),
	}
	if err := h.store.ConfigStore.CreateOAuth2AuthorizeRequest(ctx, req); err != nil {
		// Keep the DB error server-side — it can carry table/constraint names that
		// must not leak to the (untrusted) redirect target.
		logger.Error("failed to create oauth2 authorize request: %v", err)
		redirectError("server_error", "failed to create authorization request")
		return
	}

	// Mint a temp token scoping the consent page to this request. Without it the
	// consent-page API calls (GET/PUT /api/oauth2/consent/flows/{id}) have no auth
	// credential and fail with 401, leaving the user on a dead-end page — so a mint
	// failure must abort with a well-formed error redirect rather than be swallowed.
	tempToken := ""
	if h.tempTokens != nil {
		tok, err := h.tempTokens.Mint(ctx, temptoken.OAuth2ConsentScopeName, req.ID, time.Duration(authCodeTTL)*time.Second)
		if err != nil {
			logger.Error("failed to mint oauth2 consent temp token: %v", err)
			redirectError("server_error", "failed to prepare consent flow")
			return
		}
		tempToken = tok
	}

	consentURL := fmt.Sprintf("%s/oauth/consent?flow=%s", oauth2BrowserBaseURL(ctx, h.store), url.QueryEscape(req.ID))
	if tempToken != "" {
		consentURL += "#t=" + url.QueryEscape(tempToken)
	}

	ctx.Response.Header.Set("Location", consentURL)
	ctx.SetStatusCode(fasthttp.StatusFound)
}

// --- POST /oauth2/token ---

// handleToken serves POST /oauth2/token. Each grant is served only while its
// own feature is on: authorization_code and refresh_token with MCP OAuth, an
// extension grant with its extension. With neither on the endpoint is absent.
func (h *OAuth2IssuanceHandler) handleToken(ctx *fasthttp.RequestCtx) {
	mcpOAuth, extension := h.issuanceEnabled(), extensionServing(h.extensions, h.store)
	if !mcpOAuth && !extension {
		ctx.SetStatusCode(fasthttp.StatusNotFound)
		return
	}
	if h.store.ConfigStore == nil {
		sendOAuthError(ctx, fasthttp.StatusServiceUnavailable, "server_error", "config store unavailable")
		return
	}
	// The token route is not traced, so give it a request ID the access log and the debug lines share.
	if len(ctx.Request.Header.Peek("x-request-id")) == 0 {
		ctx.Request.Header.Set("x-request-id", uuid.New().String())
	}
	defer logTokenResponse(ctx)

	grantType := string(ctx.FormValue("grant_type"))
	switch {
	case grantType == "authorization_code" && mcpOAuth:
		h.handleTokenAuthCode(ctx)
	case grantType == "refresh_token" && mcpOAuth:
		h.handleTokenRefresh(ctx)
	default:
		if extension {
			if grant := h.extensions.GrantHandler(grantType); grant != nil {
				grant(ctx, h)
				return
			}
		}
		sendOAuthError(ctx, fasthttp.StatusBadRequest, "unsupported_grant_type", fmt.Sprintf("grant_type %q not supported", grantType))
	}
}

// handleTokenAuthCode exchanges a consented authorization code for a token pair.
// A code that was already exchanged is refused and the refresh tokens of its
// first exchange are revoked (RFC 6749 section 4.1.2).
func (h *OAuth2IssuanceHandler) handleTokenAuthCode(ctx *fasthttp.RequestCtx) {
	code := string(ctx.FormValue("code"))
	codeVerifier := string(ctx.FormValue("code_verifier"))
	redirectURI := string(ctx.FormValue("redirect_uri"))
	clientID, clientSecret, viaBasic := clientCredentialsFromRequest(ctx)
	resource := string(ctx.FormValue("resource"))

	if code == "" || codeVerifier == "" || clientID == "" {
		sendOAuthError(ctx, fasthttp.StatusBadRequest, "invalid_request", "code, code_verifier and client_id are required")
		return
	}
	// Authenticate the client before the code is looked at, so a wrong secret
	// does not consume a code the client still owns.
	if !h.authenticateTokenClient(ctx, clientID, clientSecret, viaBasic) {
		return
	}

	// Look up the authorize request by hashing the received code.
	codeHash := hashSHA256Hex(code)
	req, err := h.store.ConfigStore.GetOAuth2AuthorizeRequestByCodeHash(ctx, codeHash)
	if err != nil || req == nil {
		if errors.Is(err, configstore.ErrNotFound) {
			sendOAuthError(ctx, fasthttp.StatusBadRequest, "invalid_grant", "authorization code not found or already used")
			return
		}
		sendOAuthError(ctx, fasthttp.StatusInternalServerError, "server_error", "failed to look up authorization code")
		return
	}
	// A replayed code may have been stolen, so the grant its first exchange
	// started is no longer trusted: revoke its refresh tokens (the family id is
	// the authorize request id). Fail closed when the revocation errors.
	if req.Status == configtables.OAuth2AuthorizeRequestStatusCodeIssued {
		revokedRows, err := h.store.ConfigStore.RevokeOAuth2RefreshTokensByFamilyID(ctx, req.ID)
		if err != nil {
			sendOAuthError(ctx, fasthttp.StatusInternalServerError, "server_error", "failed to revoke tokens issued from the authorization code")
			return
		}
		logTokenEvent(ctx, "family.revoked", "reason=code_replay family_id=%s revoked_rows=%d", req.ID, revokedRows)
		sendOAuthError(ctx, fasthttp.StatusBadRequest, "invalid_grant", "authorization code not found or already used")
		return
	}
	if time.Now().After(req.ExpiresAt) {
		sendOAuthError(ctx, fasthttp.StatusBadRequest, "invalid_grant", "authorization code expired")
		return
	}
	if req.ClientID != clientID {
		sendOAuthError(ctx, fasthttp.StatusBadRequest, "invalid_grant", "client_id mismatch")
		return
	}
	// The authorization request always binds a redirect_uri (it is validated
	// against the client's registered URIs at /oauth2/authorize), so per RFC 6749
	// §4.1.3 the token request must present it and it must match exactly. Accepting
	// a missing redirect_uri would let a code be exchanged outside its bound redirect.
	if !oauth2RedirectAllowed(h.store, redirectURI) || req.RedirectURI != redirectURI {
		sendOAuthError(ctx, fasthttp.StatusBadRequest, "invalid_grant", "redirect_uri mismatch")
		return
	}
	if resource != "" && req.Resource != resource {
		sendOAuthError(ctx, fasthttp.StatusBadRequest, "invalid_grant", "resource mismatch")
		return
	}
	// As on refresh: a grant whose issuer was removed or changed since consent would mint a token its audience refuses.
	if !oauth2ResourceServed(ctx, h.store, req.Resource, oauth2MCPResourceURL(ctx, h.store)) {
		sendOAuthError(ctx, fasthttp.StatusBadRequest, "invalid_grant", "the grant was issued for a resource this server no longer serves; authorize again")
		return
	}

	// Verify PKCE: SHA256(verifier) must equal stored challenge.
	if !verifyPKCES256(codeVerifier, req.CodeChallenge) {
		sendOAuthError(ctx, fasthttp.StatusBadRequest, "invalid_grant", "PKCE verification failed")
		return
	}

	accessToken, refreshToken, refreshTokenObj, err := h.issueTokenPair(ctx, req.ID, req.ClientID, req.BfMode, req.BfSub, req.Scope, req.Resource, h.consentedClientName(ctx, req.ClientID))
	if err != nil {
		return
	}
	// Atomically mark the code as consumed and create the refresh token.
	// If this fails the authorize request stays "consented" and the client can retry.
	if err := h.store.ConfigStore.ConsumeOAuth2AuthorizeRequest(ctx, req.ID, refreshTokenObj); err != nil {
		if errors.Is(err, configstore.ErrNotFound) {
			// The code was concurrently consumed or expired between lookup and consume.
			logTokenEvent(ctx, "code.lost_race", "family_id=%s", req.ID)
			sendOAuthError(ctx, fasthttp.StatusBadRequest, "invalid_grant", "authorization code not found or already used")
			return
		}
		sendOAuthError(ctx, fasthttp.StatusInternalServerError, "server_error", "failed to issue token")
		return
	}
	logTokenEvent(ctx, "code.exchanged", "family_id=%s refresh_token_id=%s", req.ID, refreshTokenObj.ID)
	sendTokenResponse(ctx, accessToken, refreshToken, req.Scope, oauth2ServerCfg(h.store).AccessTokenTTL)
}

// handleTokenRefresh rotates a refresh token for the client it was issued to,
// after checking that the grant's identity and resource are still valid. The
// client's registered grant_types are not consulted: RFC 7591 records
// authorization_code alone for a registration that omits them, and the code
// exchange issues a refresh token either way.
func (h *OAuth2IssuanceHandler) handleTokenRefresh(ctx *fasthttp.RequestCtx) {
	refreshToken := string(ctx.FormValue("refresh_token"))
	clientID, clientSecret, viaBasic := clientCredentialsFromRequest(ctx)
	resource := string(ctx.FormValue("resource"))

	if refreshToken == "" || clientID == "" {
		sendOAuthError(ctx, fasthttp.StatusBadRequest, "invalid_request", "refresh_token and client_id are required")
		return
	}
	// Authenticate the client before the refresh token is looked at, so a wrong
	// secret does not rotate a token the client still owns.
	if !h.authenticateTokenClient(ctx, clientID, clientSecret, viaBasic) {
		return
	}
	h.refreshGrant(ctx, refreshToken, clientID, resource, oauth2MCPResourceURL(ctx, h.store))
}

// refreshGrant runs the refresh-token grant for a token bound to clientID:
// replay detection, identity liveness checks, the resource binding, and an
// atomic rotation. It writes the token response or OAuth error to ctx. Shared by
// /oauth2/token and the client gateway token endpoints, which pass their
// built-in client ID because clients such as Claude Code send none.
// servedResource is the resource the calling endpoint issues tokens for (/mcp or
// a client gateway's base URL): a grant bound to any other resource cannot
// refresh there.
func (h *OAuth2IssuanceHandler) refreshGrant(ctx *fasthttp.RequestCtx, refreshToken, clientID, resource, servedResource string) {
	tokenHash := hashSHA256Hex(refreshToken)
	rt, err := h.store.ConfigStore.GetOAuth2RefreshTokenByHash(ctx, tokenHash)
	if errors.Is(err, configstore.ErrNotFound) {
		// Token not found in the active set — check if it was previously issued
		// and revoked. A revoked token being re-presented indicates the token
		// family may be compromised (stolen token used before rotation). Revoke
		// all active tokens in the family to limit the damage (RFC 9700 §2.2.2).
		// Fail closed: if the lookup or the family revocation errors, surface
		// server_error rather than reporting invalid_grant while leaving a
		// potentially compromised family usable.
		revoked, lookupErr := h.store.ConfigStore.GetOAuth2RefreshTokenByHashAny(ctx, tokenHash)
		switch {
		case lookupErr != nil && !errors.Is(lookupErr, configstore.ErrNotFound):
			sendOAuthError(ctx, fasthttp.StatusInternalServerError, "server_error", "failed to verify refresh token revocation state")
			return
		case revoked != nil:
			logTokenEvent(ctx, "refresh.lookup", "outcome=previously_revoked refresh_token_id=%s family_id=%s stored_client_id=%q revoked_at=%s last_used_at=%s",
				revoked.ID, revoked.FamilyID, revoked.ClientID, formatLogTime(revoked.RevokedAt), formatLogTime(revoked.LastUsedAt))
			revokedRows, revokeErr := h.store.ConfigStore.RevokeOAuth2RefreshTokensByFamilyID(ctx, revoked.FamilyID)
			if revokeErr != nil {
				sendOAuthError(ctx, fasthttp.StatusInternalServerError, "server_error", "failed to revoke refresh token family")
				return
			}
			logTokenEvent(ctx, "family.revoked", "reason=refresh_replay family_id=%s refresh_token_id=%s revoked_rows=%d", revoked.FamilyID, revoked.ID, revokedRows)
		default:
			logTokenEvent(ctx, "refresh.lookup", "outcome=unknown")
		}
		// Unknown token or a revoked one we just contained — either way the grant
		// is not usable.
		sendOAuthError(ctx, fasthttp.StatusBadRequest, "invalid_grant", "refresh token not found or revoked")
		return
	}
	if err != nil {
		sendOAuthError(ctx, fasthttp.StatusInternalServerError, "server_error", "failed to look up refresh token")
		return
	}
	logTokenEvent(ctx, "refresh.lookup", "outcome=active refresh_token_id=%s family_id=%s stored_client_id=%q last_used_at=%s",
		rt.ID, rt.FamilyID, rt.ClientID, formatLogTime(rt.LastUsedAt))
	if rt.ClientID != clientID {
		sendOAuthError(ctx, fasthttp.StatusBadRequest, "invalid_grant", "client_id mismatch")
		return
	}

	// VK identity cutoff (refresh side): when virtual-key identity has been
	// disabled, vk-mode grants must not refresh. Live /mcp requests are already
	// rejected at request time (see MCPServerHandler.authenticate); denying refresh here
	// closes the second path so a disabled grant can neither be used nor renewed.
	// Gated on user identity being available, identical to the consent flow's
	// availableModes — so this can never fire where vk is still the offered path.
	if schemas.MCPAuthMode(rt.BfMode) == schemas.MCPAuthModeVK {
		userModeAvailable := h.identityResolver != nil && h.identityResolver.IsUserModeAvailable()
		if userModeAvailable && oauth2ServerCfg(h.store).DisableVKIdentity {
			sendOAuthError(ctx, fasthttp.StatusBadRequest, "invalid_grant", "virtual-key identity is no longer accepted; re-authenticate")
			return
		}
	}

	// bf_sub liveness check: for VK-mode tokens, verify the VK still exists,
	// is active and has not expired. A deleted, disabled or expired VK should not
	// be able to silently obtain new access tokens via refresh. A transient lookup failure must stay
	// retriable (server_error) — only a missing/inactive VK invalidates the grant.
	if schemas.MCPAuthMode(rt.BfMode) == schemas.MCPAuthModeVK && h.store.ConfigStore != nil {
		vk, vkErr := h.store.ConfigStore.GetVirtualKey(ctx, rt.BfSub)
		if vkErr != nil && !errors.Is(vkErr, configstore.ErrNotFound) {
			sendOAuthError(ctx, fasthttp.StatusInternalServerError, "server_error", "failed to verify virtual key")
			return
		}
		if errors.Is(vkErr, configstore.ErrNotFound) || vk == nil || !vk.IsActiveValue() {
			sendOAuthError(ctx, fasthttp.StatusBadRequest, "invalid_grant", "virtual key is no longer active")
			return
		}
		if vk.IsExpiredAt(time.Now()) {
			sendOAuthError(ctx, fasthttp.StatusBadRequest, "invalid_grant", "virtual key has expired")
			return
		}
	}

	// bf_sub liveness check: for user-mode tokens, verify the user still exists
	// and is active, mirroring the VK-mode check above. A deleted or deactivated
	// user should not be able to silently obtain new access tokens via refresh.
	// The user is verified against the same in-memory source used on the /mcp
	// request path. A transient lookup failure stays retriable (server_error) —
	// only a gone/deactivated user invalidates the grant.
	if schemas.MCPAuthMode(rt.BfMode) == schemas.MCPAuthModeUser && h.identityResolver != nil {
		active, err := h.identityResolver.IsUserActive(ctx, rt.BfSub)
		if err != nil {
			sendOAuthError(ctx, fasthttp.StatusInternalServerError, "server_error", "failed to verify user")
			return
		}
		if !active {
			sendOAuthError(ctx, fasthttp.StatusBadRequest, "invalid_grant", "user is no longer active")
			return
		}
	}

	// RFC 8707: resource (audience URI) is distinct from scope. When the client
	// omits it on refresh, carry forward the original resource captured at
	// authorization — never substitute the scope string. When the client does
	// provide it, it must match the resource bound at authorization: issuing a
	// token for a different resource than originally authorized would let a
	// refresh-token holder escape the original audience binding. Mirrors the
	// auth-code handler's check.
	if resource == "" {
		resource = rt.Resource
	} else if resource != rt.Resource {
		sendOAuthError(ctx, fasthttp.StatusBadRequest, "invalid_grant", "resource mismatch")
		return
	}
	// The grant is bound to the served resource as it was when it was authorized. A changed issuer_url
	// moves that resource, and a token minted for the old one is refused by the resource for its
	// audience, so the grant cannot refresh; the client authorizes again against the server's current
	// address. A grant for a different resource (a /gateway/claude-code grant at /oauth2/token) is refused too.
	if !oauth2ResourceServed(ctx, h.store, resource, servedResource) {
		sendOAuthError(ctx, fasthttp.StatusBadRequest, "invalid_grant", "the grant was issued for a resource this server no longer serves; authorize again")
		return
	}

	accessToken, newRefreshToken, newRefreshTokenObj, err := h.issueTokenPair(ctx, rt.FamilyID, rt.ClientID, rt.BfMode, rt.BfSub, rt.Scope, resource, rt.ClientDisplayName)
	if err != nil {
		return
	}
	// Carry the original grant's creation time forward across rotations so the
	// grant's "Created" timestamp stays anchored to when it was first authorized,
	// and stamp last_used_at to mark this refresh as the grant's latest activity.
	usedAt := time.Now()
	newRefreshTokenObj.CreatedAt = rt.CreatedAt
	newRefreshTokenObj.LastUsedAt = &usedAt
	// Atomically revoke the old token and create the new one.
	// If this fails the old token stays active and the client can retry the refresh.
	if err := h.store.ConfigStore.RotateOAuth2RefreshToken(ctx, rt.ID, newRefreshTokenObj); err != nil {
		if errors.Is(err, configstore.ErrNotFound) {
			// The token was concurrently rotated/revoked between lookup and rotate.
			logTokenEvent(ctx, "refresh.lost_race", "refresh_token_id=%s family_id=%s", rt.ID, rt.FamilyID)
			sendOAuthError(ctx, fasthttp.StatusBadRequest, "invalid_grant", "refresh token not found or revoked")
			return
		}
		sendOAuthError(ctx, fasthttp.StatusInternalServerError, "server_error", "failed to rotate token")
		return
	}
	logTokenEvent(ctx, "refresh.rotated", "family_id=%s old_refresh_token_id=%s new_refresh_token_id=%s", rt.FamilyID, rt.ID, newRefreshTokenObj.ID)
	sendTokenResponse(ctx, accessToken, newRefreshToken, rt.Scope, oauth2ServerCfg(h.store).AccessTokenTTL)
}

// issueTokenPair mints a signed JWT access token and builds a refresh token row.
// It is a pure function — no DB writes. The caller is responsible for atomically
// persisting the refresh token row alongside any grant-specific side-effects
// (e.g. marking the auth code consumed, or revoking the previous refresh token).
//
// familyID traces the token back to its original authorization grant; all
// rotated descendants share the same ID for stolen-token detection (RFC 9700 §2.2.2).
//
// On error, issueTokenPair writes an OAuth error response to ctx and returns a
// non-nil error so the caller can return immediately without writing again.
func (h *OAuth2IssuanceHandler) issueTokenPair(
	ctx *fasthttp.RequestCtx,
	familyID, clientID, bfMode, bfSub, scope, resource, clientDisplayName string,
) (accessToken, refreshTokenPlain string, rt *configtables.TableOAuth2RefreshToken, err error) {
	cfg := oauth2ServerCfg(h.store)
	accessToken, err = h.signAccessToken(ctx, AccessTokenSpec{
		Mode: bfMode, Subject: bfSub, Scope: scope, Audience: []string{resource}, TTL: cfg.AccessTokenTTL,
		issuer: oauth2IssuerForResource(ctx, h.store, resource),
	})
	if err != nil {
		sendOAuthError(ctx, fasthttp.StatusInternalServerError, "server_error", err.Error())
		return
	}
	now := time.Now()

	refreshTokenPlain, err = generateSecureToken(32)
	if err != nil {
		sendOAuthError(ctx, fasthttp.StatusInternalServerError, "server_error", "failed to generate refresh token")
		return
	}
	rt = &configtables.TableOAuth2RefreshToken{
		ID:        uuid.New().String(),
		TokenHash: hashSHA256Hex(refreshTokenPlain),
		FamilyID:  familyID,
		ClientID:  clientID,
		BfMode:    bfMode,
		BfSub:     bfSub,
		Scope:     scope,
		Resource:  resource,
		CreatedAt: now,

		ClientDisplayName: clientDisplayName,
	}
	return
}

// consentedClientName is the name a metadata-document client was consented under, kept on its grant
// because it has no client row to be listed by. Best effort: consent just resolved it, so this is cached.
func (h *OAuth2IssuanceHandler) consentedClientName(ctx context.Context, clientID string) string {
	if !isClientMetadataDocumentID(clientID) {
		return ""
	}
	client, metadataErr, err := lookupOAuth2Client(ctx, h.store, h.clientMetadata, clientID)
	if err != nil || metadataErr != nil || client == nil {
		return ""
	}
	return client.ClientName
}

// sendTokenResponse writes the RFC 6749 token response to ctx. refresh_token is
// omitted when empty, for grants that issue none.
func sendTokenResponse(ctx *fasthttp.RequestCtx, accessToken, refreshToken, scope string, accessTokenTTL int) {
	if accessTokenTTL <= 0 {
		accessTokenTTL = configtables.DefaultAccessTokenTTL
	}
	ctx.SetStatusCode(fasthttp.StatusOK)
	ctx.SetContentType("application/json")
	ctx.Response.Header.Set("Cache-Control", "no-store")
	ctx.Response.Header.Set("Pragma", "no-cache")
	body := map[string]any{
		"access_token": accessToken,
		"token_type":   "Bearer",
		"expires_in":   accessTokenTTL,
		"scope":        scope,
	}
	if refreshToken != "" {
		body["refresh_token"] = refreshToken
	}
	data, err := sonic.Marshal(body)
	if err != nil {
		sendOAuthError(ctx, fasthttp.StatusInternalServerError, "server_error", "failed to marshal token response")
		return
	}
	ctx.SetBody(data)
}

// clientIDFromRequest resolves the OAuth client_id for a token request.
func clientIDFromRequest(ctx *fasthttp.RequestCtx) string {
	clientID, _, _ := clientCredentialsFromRequest(ctx)
	return clientID
}

// clientCredentialsFromRequest resolves the client_id and client_secret of a
// token request. A confidential client presents them either as form-encoded
// body parameters or as an HTTP Basic Authorization header (RFC 6749 §2.3.1); some
// clients default to the header form. Both are accepted.
//
// A request that names two different clients — one in the form, one in the
// header — is refused rather than resolved in favour of one of them, so the
// returned client_id is empty and the caller reports invalid_request.
func clientCredentialsFromRequest(ctx *fasthttp.RequestCtx) (clientID, secret string, viaBasic bool) {
	formID := string(ctx.FormValue("client_id"))
	// The secret is read from the request body only. FormValue would also take
	// it from the query string, and RFC 6749 §2.3.1 forbids sending client
	// credentials in the request URI.
	formSecret := string(ctx.PostArgs().Peek("client_secret"))
	basicID, basicSecret, hasBasic := basicCredentials(ctx)
	if !hasBasic {
		return formID, formSecret, false
	}
	if formID != "" && formID != basicID {
		return "", "", false
	}
	return basicID, basicSecret, true
}

// basicCredentials decodes an HTTP Basic Authorization header into its
// client_id and client_secret. RFC 6749 §2.3.1 requires both to be
// form-encoded before base64, so each is URL-decoded.
func basicCredentials(ctx *fasthttp.RequestCtx) (clientID, secret string, ok bool) {
	auth := string(ctx.Request.Header.Peek("Authorization"))
	const prefix = "Basic "
	if len(auth) <= len(prefix) || !strings.EqualFold(auth[:len(prefix)], prefix) {
		return "", "", false
	}
	decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(auth[len(prefix):]))
	if err != nil {
		return "", "", false
	}
	username, password, _ := strings.Cut(string(decoded), ":")
	if id, uerr := url.QueryUnescape(username); uerr == nil {
		username = id
	}
	if sec, serr := url.QueryUnescape(password); serr == nil {
		password = sec
	}
	return username, password, true
}

// authenticateTokenClient checks the credentials of a token request against the
// registered client. A public client is admitted without a secret, and so is a
// client_id that is not registered here (a Client ID Metadata Document URL, for
// instance). A confidential client must present the secret it was issued.
//
// It writes the OAuth error to ctx when it refuses the request.
func (h *OAuth2IssuanceHandler) authenticateTokenClient(ctx *fasthttp.RequestCtx, clientID, secret string, viaBasic bool) bool {
	client, err := h.store.ConfigStore.GetOAuth2ClientByClientID(ctx, clientID)
	if err != nil {
		if errors.Is(err, configstore.ErrNotFound) {
			return true
		}
		sendOAuthError(ctx, fasthttp.StatusServiceUnavailable, "server_error", "failed to look up client")
		return false
	}
	if client == nil || !client.IsConfidential() {
		return true
	}
	if secret == "" || subtle.ConstantTimeCompare([]byte(hashSHA256Hex(secret)), []byte(client.ClientSecretHash)) != 1 {
		if viaBasic {
			ctx.Response.Header.Set("WWW-Authenticate", `Basic realm="oauth2"`)
		}
		sendOAuthError(ctx, fasthttp.StatusUnauthorized, "invalid_client", "client authentication failed")
		return false
	}
	return true
}

// --- Helpers ---

// isLoopbackRedirectHost reports whether a redirect URI host is a loopback
// address per RFC 8252 §7.3: localhost, 127.0.0.1, or the IPv6 loopback [::1]
// (url.Hostname() already strips the brackets).
func isLoopbackRedirectHost(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// allowedPrivateUseRedirectSchemes is the default-deny allowlist of private-use
// ("custom") URI schemes accepted as redirect targets, in addition to https and
// http-loopback. Native apps register such schemes per RFC 8252 §7.1 (e.g.
// Cursor uses cursor://anysphere.cursor-mcp/oauth/callback). Everything not on
// this list is rejected so a dangerous scheme (javascript:, data:, file:, …) can
// never be written into the Location header built from a redirect URI. url.Parse
// lowercases the scheme, so keys here must be lowercase.
var allowedPrivateUseRedirectSchemes = map[string]struct{}{
	"cursor": {},
}

// isAllowedRedirectScheme reports whether a redirect URI uses a safe scheme:
//   - https for any host,
//   - http only for loopback addresses (localhost/127.0.0.1/[::1]), and
//   - a private-use ("custom") URI scheme on the allowedPrivateUseRedirectSchemes
//     allowlist that also carries an authority component (scheme://host/...).
//
// It is default-deny: any scheme not matching one of the above is rejected.
func isAllowedRedirectScheme(candidate string) bool {
	parsed, err := url.Parse(candidate)
	if err != nil || parsed.Hostname() == "" || parsed.Opaque != "" || parsed.User != nil || strings.ContainsAny(candidate, "#\\") {
		return false
	}
	switch parsed.Scheme {
	case "https":
		return true
	case "http":
		return isLoopbackRedirectHost(parsed.Hostname())
	default:
		if _, ok := allowedPrivateUseRedirectSchemes[parsed.Scheme]; !ok {
			return false
		}
		// Require an authority (scheme://host/...) so an opaque form of an
		// allowlisted scheme (e.g. "cursor:whatever") is still rejected.
		return parsed.Host != ""
	}
}

// matchRedirectURI validates redirect_uri against registered URIs.
// For loopback addresses (localhost / 127.0.0.1 / [::1]), port is ignored per RFC 8252 §7.3.
func matchRedirectURI(candidate string, registered []string) bool {
	if !isAllowedRedirectScheme(candidate) {
		return false
	}
	parsed, err := url.Parse(candidate)
	if err != nil {
		return false
	}
	isLoopback := isLoopbackRedirectHost(parsed.Hostname())

	for _, r := range registered {
		rParsed, err := url.Parse(r)
		if err != nil {
			continue
		}
		if isLoopback && isLoopbackRedirectHost(rParsed.Hostname()) {
			// Loopback: match scheme + host (without port) + path.
			if parsed.Scheme == rParsed.Scheme && parsed.EscapedPath() == rParsed.EscapedPath() && parsed.RawQuery == rParsed.RawQuery && parsed.ForceQuery == rParsed.ForceQuery {
				return true
			}
		} else {
			// Non-loopback: exact match.
			if candidate == r {
				return true
			}
		}
	}
	return false
}

// redirectWithParams builds a redirect URL with the given query params and redirects.
func redirectWithParams(ctx *fasthttp.RequestCtx, base string, params map[string]string) {
	u, err := url.Parse(base)
	if err != nil {
		ctx.SetStatusCode(fasthttp.StatusInternalServerError)
		return
	}
	q := u.Query()
	for k, v := range params {
		if v != "" {
			q.Set(k, v)
		}
	}
	u.RawQuery = q.Encode()
	ctx.Response.Header.Set("Location", u.String())
	// The client's redirect_uri may share this host; it must not be pulled under server.base_path.
	markLocationExternal(ctx)
	ctx.SetStatusCode(fasthttp.StatusFound)
}

// scopeWithinRegistered reports whether every space-delimited token in requested
// is present in the registered scope set. Callers default an empty requested scope
// to the registered scope before calling, so an empty requested scope is vacuously
// within bounds.
func scopeWithinRegistered(requested, registered string) bool {
	allowed := make(map[string]struct{})
	for s := range strings.FieldsSeq(registered) {
		allowed[s] = struct{}{}
	}
	for s := range strings.FieldsSeq(requested) {
		if _, ok := allowed[s]; !ok {
			return false
		}
	}
	return true
}

// verifyPKCES256 verifies a PKCE S256 code_verifier against a stored challenge.
func verifyPKCES256(verifier, challenge string) bool {
	h := sha256.Sum256([]byte(verifier))
	computed := base64.RawURLEncoding.EncodeToString(h[:])
	return subtle.ConstantTimeCompare([]byte(computed), []byte(challenge)) == 1
}

// hashSHA256Hex returns the hex-encoded SHA-256 hash of the input.
func hashSHA256Hex(input string) string {
	h := sha256.Sum256([]byte(input))
	return hex.EncodeToString(h[:])
}

// generateSecureToken returns a cryptographically secure URL-safe random token.
func generateSecureToken(length int) (string, error) {
	b := make([]byte, length)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// parseRSAPrivateKeyPEM decodes and parses a PKCS8 RSA private key PEM.
func parseRSAPrivateKeyPEM(pemStr string) (*rsa.PrivateKey, error) {
	block, rest := pem.Decode([]byte(pemStr))
	if block == nil || len(rest) > 0 {
		return nil, fmt.Errorf("malformed private key PEM")
	}
	key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("parse private key: %w", err)
	}
	rsaKey, ok := key.(*rsa.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("expected RSA private key, got %T", key)
	}
	return rsaKey, nil
}

// sendOAuthError writes an RFC 6749 §5.2 error response.
// oauth2TokenLogPrefix tags the token endpoint's debug lines so operators can filter on them.
const oauth2TokenLogPrefix = "[oauth2-token]"

// logTokenEvent writes a token-endpoint debug line. Never pass a token, code or verifier.
func logTokenEvent(ctx *fasthttp.RequestCtx, event, format string, args ...any) {
	common := []any{event, time.Now().UTC().Format(time.RFC3339Nano), ctx.FormValue("grant_type"), clientIDFromRequest(ctx),
		ctx.Request.Header.Peek("x-request-id"), ctx.UserAgent(), ctx.RemoteIP().String(), lib.ClientForwardedIP(ctx)}
	logger.Debug(oauth2TokenLogPrefix+" event=%s at=%s grant_type=%q client_id=%q request_id=%q user_agent=%q remote_ip=%s forwarded_for=%q "+format,
		append(common, args...)...)
}

// logTokenResponse logs the token endpoint's status, and the error fields for a failure.
// A success body carries tokens, so only expires_in is read from it.
func logTokenResponse(ctx *fasthttp.RequestCtx) {
	status := ctx.Response.StatusCode()
	body := ctx.Response.Body()
	if status == fasthttp.StatusOK {
		logTokenEvent(ctx, "token.response", "status=%d expires_in=%d", status, gjson.GetBytes(body, "expires_in").Int())
		return
	}
	logTokenEvent(ctx, "token.response", "status=%d error=%s error_description=%q",
		status, gjson.GetBytes(body, "error").String(), gjson.GetBytes(body, "error_description").String())
}

// formatLogTime renders an optional timestamp for a debug line.
func formatLogTime(t *time.Time) string {
	if t == nil {
		return "-"
	}
	return t.UTC().Format(time.RFC3339Nano)
}

func sendOAuthError(ctx *fasthttp.RequestCtx, statusCode int, errCode, description string) {
	ctx.SetStatusCode(statusCode)
	ctx.SetContentType("application/json")
	data, err := sonic.Marshal(map[string]string{
		"error":             errCode,
		"error_description": description,
	})
	if err != nil {
		ctx.Error("failed to marshal error response", fasthttp.StatusInternalServerError)
		return
	}
	ctx.SetBody(data)
}
