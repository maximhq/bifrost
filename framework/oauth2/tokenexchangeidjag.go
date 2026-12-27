package oauth2

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/maximhq/bifrost/core/providers/utils/tokencache"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/framework/livestore/registry"
)

// Wire values for the Cross App Access (ID-JAG) profile of token exchange.
const (
	requestedTokenTypeIDJAG = "urn:ietf:params:oauth:token-type:id-jag"
	// clientAssertionTypeJWTBearer marks a private_key_jwt client assertion (RFC 7523 §2.2).
	clientAssertionTypeJWTBearer = "urn:ietf:params:oauth:client-assertion-type:jwt-bearer"
	// resourceEndpointTTL bounds how long a discovered upstream token endpoint
	// is reused before discovery runs again.
	resourceEndpointTTL = time.Hour
	// resourceEndpointsTable names the state table of discovered endpoints.
	resourceEndpointsTable = "oauth2_resource_endpoints"
)

// resourceEndpoint is a cached leg-2 token endpoint for one MCP client URL.
type resourceEndpoint struct {
	issuer      string // the audience it was discovered from; empty when configured
	endpoint    string
	authMethods []string // token_endpoint_auth_methods_supported; nil when configured or unpublished
	fetchedAt   time.Time
}

// idjagGrantKey identifies the ID-JAG held for one user and MCP client.
type idjagGrantKey struct {
	userID   string
	clientID string
}

// idjagGrant is an ID-JAG kept for reuse. The grant replaces a refresh token:
// the client may re-present it for a new upstream token until it expires, and
// Okta counts every grant it issues against a per-user monthly limit, so a
// new one is requested only when the held grant has expired or was refused.
type idjagGrant struct {
	assertion string
	expiresAt time.Time
}

// errNoAdminRenewSubject means an admin credential has neither a live SSO
// session nor a retained refresh token to renew with.
var errNoAdminRenewSubject = errors.New("admin ID-JAG credential has no identity-provider session or refresh token to renew with")

// errAdminInactive means the admin who verified an id_jag credential is no
// longer an active Bifrost user, so it is not renewed in their name.
var errAdminInactive = errors.New("the admin who verified this ID-JAG credential is no longer an active Bifrost user")

// idjagGrantCache holds the ID-JAGs kept for reuse. A grant is dropped when it expires, so idle
// (user, MCP client) pairs cannot grow it without limit, and an expired grant read before then is a
// miss.
type idjagGrantCache struct {
	cache *livestore.Cache[idjagGrantRequest, *idjagGrant]
	// issueGrant asks the identity provider for a grant: the cache's loader, also called directly
	// for a key without a user, whose grant is never held.
	issueGrant func(ctx context.Context, req idjagGrantRequest) (*idjagGrant, error)
}

// idjagGrantRequest asks for the ID-JAG held for key, which on a miss the identity provider issues
// for config from subject.
type idjagGrantRequest struct {
	key     idjagGrantKey
	config  *schemas.MCPClientConfig
	subject *schemas.IDJAGSubjectToken
}

// newIDJAGGrantCache creates the grant cache in live, whose misses issue answers. A grant issued
// with no known expiry is used once but not held.
func newIDJAGGrantCache(live *livestore.Store, issue func(ctx context.Context, req idjagGrantRequest) (*idjagGrant, error)) (*idjagGrantCache, error) {
	// caller-keyed: Cross App Access grants
	cache, err := live.NewCache[idjagGrantRequest, *idjagGrant](context.Background(), idjagGrantsCache,
		func(req idjagGrantRequest) string { return req.key.encode() },
		func(ctx context.Context, req idjagGrantRequest) (*idjagGrant, string, error) {
			grant, err := issue(ctx, req)
			if err == nil && grant.expiresAt.IsZero() {
				return grant, "", errGrantNotHeld
			}
			return grant, "", err
		},
		// Concurrent requests for one grant share one exchange and its result or error.
		livestore.WithSharedFills[*idjagGrant](),
		livestore.WithValidator(func(g *idjagGrant) bool { return g != nil && time.Now().Before(g.expiresAt) }),
		livestore.WithCacheTTL(func(g *idjagGrant) time.Duration {
			if g == nil || g.expiresAt.IsZero() {
				return 0
			}
			if ttl := time.Until(g.expiresAt); ttl > 0 {
				return ttl
			}
			return -1
		}),
		livestore.WithCacheLabels(idjagGrantLabels))
	if err != nil {
		return nil, err
	}
	return &idjagGrantCache{cache: cache, issueGrant: issue}, nil
}

// idjagGrantLabels files a held grant under its user and its MCP client, read from its key, so the
// user's removal (Store.DeleteByLabel with registry.CallerLabel) and a client-level change drop it
// without a sweep.
func idjagGrantLabels(key string, _ *idjagGrant) []string {
	parts, ok := livestore.DecodeKey(key, 2)
	if !ok {
		return nil
	}
	return []string{registry.CallerLabel(schemas.MCPAuthModeUser, parts[0]), mcpClientLabel(parts[1])}
}

// encode is the cache key for k; EncodeKey keeps a user ID from forging the
// boundary with the client ID.
func (k idjagGrantKey) encode() string {
	return livestore.EncodeKey(k.userID, k.clientID)
}

// held returns the grant held for key while it is still usable, without issuing one: a held grant
// is re-presented, and replaced once when the upstream refuses it, before the subject a new grant
// needs is loaded.
func (c *idjagGrantCache) held(key idjagGrantKey) (*idjagGrant, bool) {
	return c.cache.Peek(key.encode())
}

// errGrantNotHeld marks an issued grant with no known expiry, which is used
// once but not held.
var errGrantNotHeld = errors.New("id-jag grant not held")

// issue returns the grant held for req's key, or has the identity provider
// issue one for req and holds it. The load notes the eviction state before the
// identity provider is asked, so an eviction landing while it answers (client
// deleted, user removed, forced refresh) keeps that grant from being held. A
// key without a user is never held: its grant is issued outside the cache.
func (c *idjagGrantCache) issue(ctx context.Context, req idjagGrantRequest) (*idjagGrant, error) {
	if req.key.userID == "" {
		return c.issueGrant(ctx, req)
	}
	grant, err := c.cache.Get(ctx, req)
	if errors.Is(err, errGrantNotHeld) {
		return grant, nil
	}
	return grant, err
}

// delete drops the grant held for key.
func (c *idjagGrantCache) delete(key idjagGrantKey) {
	c.cache.Evict(key.encode())
}

// evictByMCPClient drops every grant held for the MCP client.
func (c *idjagGrantCache) evictByMCPClient(mcpClientID string) {
	c.cache.EvictByLabel(mcpClientLabel(mcpClientID))
}

// cachedIDJAG returns the held grant for key while it is still usable.
func (p *OAuth2Provider) cachedIDJAG(key idjagGrantKey) *idjagGrant {
	if key.userID == "" {
		return nil
	}
	grant, _ := p.idjagGrants.held(key)
	return grant
}

// idjagExpiry is when a grant stops being re-presented: the earlier of the
// identity provider's expires_in and the assertion's own exp, less the safety
// margin. Zero when neither is known, in which case the grant is not held.
func idjagExpiry(assertion string, expiresIn int, now time.Time) time.Time {
	var exp time.Time
	if expiresIn > 0 {
		exp = now.Add(time.Duration(expiresIn) * time.Second)
	}
	claims := jwt.MapClaims{}
	if _, _, err := jwt.NewParser().ParseUnverified(assertion, claims); err == nil {
		if t, err := claims.GetExpirationTime(); err == nil && t != nil && (exp.IsZero() || t.Time.Before(exp)) {
			exp = t.Time
		}
	}
	if exp.IsZero() {
		return exp
	}
	return exp.Add(-exchangeExpirySafetyMargin)
}

// idjagCaller returns the user an id_jag exchange may act for: a user-mode
// request authenticated as that user, by their own identity-provider token or
// a credential minted through their own sign-in (storedSubjectAllowed). The
// subject is the user's stored SSO session, so the stored-subject rule applies;
// a virtual key never qualifies.
func idjagCaller(ctx *schemas.BifrostContext) (string, bool) {
	if ctx.MCPAuthMode() != schemas.MCPAuthModeUser {
		return "", false
	}
	userID := ctx.MCPIdentity(schemas.MCPAuthModeUser)
	if userID == "" {
		return "", false
	}
	bearer, _ := ctx.Value(schemas.BifrostContextKeyMCPInboundBearer).(string)
	return userID, strings.TrimSpace(bearer) != "" || storedSubjectAllowed(ctx, userID)
}

// getIDJAGAccessToken is GetExchangedAccessToken for the id_jag profile. The
// user's ID or refresh token (never the inbound access token) is exchanged for
// an ID-JAG, which the upstream authorization server redeems for its own token.
// The cache is keyed by user and client, so a hit skips loading the stored
// subject.
func (p *OAuth2Provider) getIDJAGAccessToken(ctx *schemas.BifrostContext, config *schemas.MCPClientConfig) (string, error) {
	identity, ok := idjagCaller(ctx)
	if !ok {
		return "", schemas.ErrExchangeSubjectTokenMissing
	}
	token, err := p.userTokens.Get(ctx, userTokenRequest{source: exchangedIDJAG, mode: schemas.MCPAuthModeUser, identity: identity, mcpClientID: config.ID, config: config})
	if err != nil {
		return "", err
	}
	return token.accessToken, nil
}

// idjagSubject loads the user's ID-JAG subject from their stored SSO session
// through the identity-provider resolver.
func (p *OAuth2Provider) idjagSubject(ctx context.Context, userID string) (*schemas.IDJAGSubjectToken, error) {
	if userID == "" {
		return nil, schemas.ErrExchangeSubjectTokenMissing
	}
	resolver, ok := p.tokenExchangeIdPResolver().(schemas.IDJAGSubjectResolver)
	if !ok {
		return nil, schemas.ErrExchangeSubjectTokenMissing
	}
	subject, err := resolver.IDJAGSubjectForUser(ctx, userID)
	if err != nil {
		return nil, err
	}
	if subject == nil || subject.Token == "" {
		return nil, schemas.ErrExchangeSubjectTokenMissing
	}
	return subject, nil
}

// exchangeIDJAG returns an upstream token for the user named by key. A held
// grant is re-presented first (leg 2 only); otherwise subjectFn supplies the
// SSO subject and both legs run. The subject used is returned, nil when the
// grant was reused, so the admin path can retain its refresh token.
func (p *OAuth2Provider) exchangeIDJAG(ctx context.Context, config *schemas.MCPClientConfig, key idjagGrantKey, subjectFn func() (*schemas.IDJAGSubjectToken, error)) (*schemas.OAuth2TokenExchangeResponse, *schemas.IDJAGSubjectToken, error) {
	ctx = withRequirePublicTarget(ctx, config.RequirePublicTarget)
	// Resolved before any grant is requested, so an unusable upstream does not
	// spend one of the identity provider's limited ID-JAGs. Cached per client.
	if _, err := p.resourceTokenEndpoint(ctx, config); err != nil {
		return nil, nil, err
	}
	// Likewise a key that cannot sign: leg 2 would fail after the ID-JAG was spent.
	if te := config.TokenExchange; te.UsesResourcePrivateKey() {
		if err := tokencache.ValidatePrivateKey(te.ResourcePrivateKey.GetValue(), te.ResourceSigningAlgorithm); err != nil {
			return nil, nil, fmt.Errorf("authenticate to the upstream authorization server for MCP client %s: client assertion key: %w", config.Name, err)
		}
	}
	if grant := p.cachedIDJAG(key); grant != nil {
		response, err := p.redeemIDJAG(ctx, config, grant.assertion)
		var rejected *schemas.TokenExchangeRejectedError
		// Only a refused grant is worth replacing: when the upstream refuses
		// Bifrost's client credentials, a new ID-JAG would only spend quota.
		if err == nil || !errors.As(err, &rejected) || !rejected.SubjectRejected {
			return response, nil, err
		}
		// The upstream refused the held grant; ask the identity provider again.
		p.idjagGrants.delete(key)
	}
	subject, err := subjectFn()
	if err != nil {
		return nil, nil, err
	}
	grant, err := p.idjagGrants.issue(ctx, idjagGrantRequest{key: key, config: config, subject: subject})
	if err != nil {
		return nil, nil, err
	}
	response, err := p.redeemIDJAG(ctx, config, grant.assertion)
	if err != nil {
		var rejected *schemas.TokenExchangeRejectedError
		if errors.As(err, &rejected) && rejected.SubjectRejected {
			p.idjagGrants.delete(key)
		}
		return nil, nil, err
	}
	return response, subject, nil
}

// issueIDJAG is leg 1: the identity provider issues an ID-JAG for the
// configured audience. The assertion is never logged.
func (p *OAuth2Provider) issueIDJAG(ctx context.Context, config *schemas.MCPClientConfig, subject *schemas.IDJAGSubjectToken) (*idjagGrant, error) {
	assertion, err := p.rawExchange(ctx, config, func(idp *schemas.TokenExchangeIdP) (url.Values, error) {
		return buildIDJAGRequestForm(idp, config, subject)
	})
	if err != nil {
		return nil, err
	}
	if assertion.IssuedTokenType != "" && assertion.IssuedTokenType != requestedTokenTypeIDJAG {
		return nil, fmt.Errorf("identity provider issued %q instead of an ID-JAG for MCP client %s", assertion.IssuedTokenType, config.Name)
	}
	if strings.TrimSpace(assertion.AccessToken) == "" {
		return nil, fmt.Errorf("identity provider returned an empty ID-JAG for MCP client %s", config.Name)
	}
	return &idjagGrant{assertion: assertion.AccessToken, expiresAt: idjagExpiry(assertion.AccessToken, assertion.ExpiresIn, time.Now())}, nil
}

// redeemIDJAG is leg 2: the upstream authorization server exchanges the
// ID-JAG with the jwt-bearer grant for its own token.
func (p *OAuth2Provider) redeemIDJAG(ctx context.Context, config *schemas.MCPClientConfig, assertion string) (*schemas.OAuth2TokenExchangeResponse, error) {
	cfg := config.TokenExchange
	upstream, err := p.resourceTokenEndpoint(ctx, config)
	if err != nil {
		return nil, err
	}
	clientID := strings.TrimSpace(cfg.ResourceClientID.GetValue())
	form := url.Values{}
	form.Set("grant_type", grantTypeJWTBearer)
	form.Set("assertion", assertion)
	opts, err := upstreamClientAuthForm(form, cfg.ResourceClientAuth(), clientID, upstream.endpoint, upstream.authMethods)
	if err != nil {
		return nil, fmt.Errorf("authenticate to the upstream authorization server for MCP client %s: %w", config.Name, err)
	}
	response, err := p.callTokenEndpoint(ctx, upstream.endpoint, form, opts...)
	if err != nil {
		var permanent *PermanentOAuthError
		if errors.As(err, &permanent) {
			// SubjectRejected marks a refused ID-JAG; a refusal of Bifrost's own
			// client credentials leaves it false, since a new ID-JAG cannot fix it.
			return nil, &schemas.TokenExchangeRejectedError{
				Detail:          "upstream authorization server: " + sanitizeTokenExchangeRejection(permanent.Body),
				SubjectRejected: classifyTokenRejection(permanent.StatusCode, []byte(permanent.Body)) == rejectionGrant,
			}
		}
		return nil, fmt.Errorf("ID-JAG redemption for MCP client %s failed: %w", config.Name, err)
	}
	return response, nil
}

// upstreamClientAuthForm adds Bifrost's client authentication at an upstream
// token endpoint to form, returning any request options it needs: a client
// assertion signed with the configured key (RFC 7523 §2.2; audience the
// configured one, else the token endpoint); else the client secret, sent as
// auth.Method says or, when unset, with HTTP Basic unless authMethods (the
// server's token_endpoint_auth_methods_supported) admits only the body; else
// client_id alone for a public client.
func upstreamClientAuthForm(form url.Values, auth schemas.UpstreamClientAuth, clientID, tokenEndpoint string, authMethods []string) ([]tokenRequestOption, error) {
	if auth.UsesPrivateKey() {
		clientAssertion, err := tokencache.SignAssertion(tokencache.JWTBearerConfig{
			PrivateKeyPEM: auth.PrivateKey.GetValue(),
			Issuer:        clientID,
			Subject:       clientID,
			Audience:      cmp.Or(strings.TrimSpace(auth.AssertionAudience), tokenEndpoint),
			KeyID:         auth.KeyID,
			Algorithm:     auth.SigningAlgorithm,
		})
		if err != nil {
			return nil, fmt.Errorf("sign the client assertion: %w", err)
		}
		form.Set("client_id", clientID)
		form.Set("client_assertion_type", clientAssertionTypeJWTBearer)
		form.Set("client_assertion", clientAssertion)
		return nil, nil
	}
	switch secret := strings.TrimSpace(auth.ClientSecret.GetValue()); {
	case secret == "":
		form.Set("client_id", clientID)
	case auth.Method == schemas.ClientSecretPost,
		auth.Method == "" && onlyClientSecretPost(authMethods):
		form.Set("client_id", clientID)
		form.Set("client_secret", secret)
	default:
		return []tokenRequestOption{withBasicClientAuth(clientID, secret)}, nil
	}
	return nil, nil
}

// onlyClientSecretPost reports whether the upstream's metadata admits the
// client secret in the request body but not in HTTP Basic. Basic is the
// default otherwise: RFC 6749 §2.3.1 requires servers to support it and does
// not recommend the body.
func onlyClientSecretPost(methods []string) bool {
	return slices.Contains(methods, "client_secret_post") && !slices.Contains(methods, "client_secret_basic")
}

// buildIDJAGRequestForm builds the leg-1 RFC 8693 request asking the identity
// provider for an ID-JAG, always as the SSO login application (see
// ExchangesAsSSOApplication).
func buildIDJAGRequestForm(idp *schemas.TokenExchangeIdP, config *schemas.MCPClientConfig, subject *schemas.IDJAGSubjectToken) (url.Values, error) {
	cfg := config.TokenExchange
	clientID, clientSecret, err := exchangeClientCredentials(idp, cfg)
	if err != nil {
		return nil, err
	}
	data := url.Values{}
	data.Set("grant_type", grantTypeTokenExchange)
	data.Set("requested_token_type", requestedTokenTypeIDJAG)
	data.Set("subject_token", subject.Token)
	data.Set("subject_token_type", subject.TokenType)
	data.Set("audience", cfg.Audience)
	// resource is sent only when configured: Okta answers invalid_target when
	// the agent's connection defines no resource indicator, which is the default.
	if resource := strings.TrimSpace(cfg.Resource); resource != "" {
		data.Set("resource", resource)
	}
	if scope := scopeParam(cfg, false); scope != "" {
		data.Set("scope", scope)
	}
	data.Set("client_id", clientID)
	if clientSecret != "" {
		data.Set("client_secret", clientSecret)
	}
	return data, nil
}

// resourceTokenEndpoint returns the upstream authorization server's token
// endpoint: the configured override, or one discovered from the audience's own
// RFC 8414 metadata, whose issuer must be the audience. Discovery must show the
// server accepts the jwt-bearer grant, otherwise it cannot redeem an ID-JAG.
func (p *OAuth2Provider) resourceTokenEndpoint(ctx context.Context, config *schemas.MCPClientConfig) (resourceEndpoint, error) {
	if override := config.TokenExchange.ResourceTokenEndpointURL(); override != "" {
		return resourceEndpoint{endpoint: override}, nil
	}
	// The ID-JAG is addressed to the audience, so the token endpoint comes from
	// the audience's own metadata. Whatever the MCP server advertises is never
	// trusted: it could name another server and collect the ID-JAG and
	// Bifrost's client credentials.
	issuer := strings.TrimSpace(config.TokenExchange.Audience)
	if !schemas.IsHTTPSOrLoopbackURL(issuer) {
		return resourceEndpoint{}, fmt.Errorf("MCP client %s: token_exchange.audience %q is not an https URL to discover its authorization server from; set token_exchange.resource_token_endpoint", config.Name, issuer)
	}
	if cached, ok := p.resourceEndpoints.Get(config.ID); ok {
		if cached.issuer == issuer && time.Since(cached.fetchedAt) < resourceEndpointTTL {
			return *cached, nil
		}
	}
	metadata, err := fetchSingleAuthServerMetadata(ctx, issuer, hasTokenEndpoint, false)
	if err != nil {
		return resourceEndpoint{}, fmt.Errorf("discover authorization server %s for MCP client %s: %w", issuer, config.Name, err)
	}
	// RFC 8414 §3.3: the metadata must name the issuer it was fetched for.
	if !sameIssuer(metadata.Issuer, issuer) {
		return resourceEndpoint{}, fmt.Errorf("authorization server metadata for MCP client %s names issuer %q, not the audience %q; set token_exchange.resource_token_endpoint if that server redeems ID-JAGs addressed to the audience", config.Name, metadata.Issuer, issuer)
	}
	if metadata.TokenURL == "" {
		return resourceEndpoint{}, fmt.Errorf("authorization server for MCP client %s publishes no token endpoint", config.Name)
	}
	// The ID-JAG and Bifrost's client secret are posted here, so a discovered
	// endpoint must meet the same rule as a configured one.
	if !schemas.IsHTTPSOrLoopbackURL(metadata.TokenURL) {
		return resourceEndpoint{}, fmt.Errorf("authorization server for MCP client %s publishes a token endpoint that is not https", config.Name)
	}
	// RFC 8414: an omitted grant_types_supported means authorization_code and
	// implicit only, so the grant must be listed explicitly.
	if !slices.Contains(metadata.GrantTypes, grantTypeJWTBearer) {
		return resourceEndpoint{}, fmt.Errorf("authorization server for MCP client %s does not support the jwt-bearer grant needed to redeem an ID-JAG", config.Name)
	}
	discovered := resourceEndpoint{issuer: issuer, endpoint: metadata.TokenURL, authMethods: metadata.TokenAuthMethods, fetchedAt: time.Now()}
	p.resourceEndpoints.Put(config.ID, &discovered)
	return discovered, nil
}

// sameIssuer reports whether two issuer identifiers name the same server:
// scheme and host compared without case, the path exactly, a trailing slash
// ignored.
func sameIssuer(a, b string) bool {
	ua, errA := url.Parse(strings.TrimRight(strings.TrimSpace(a), "/"))
	ub, errB := url.Parse(strings.TrimRight(strings.TrimSpace(b), "/"))
	if errA != nil || errB != nil || ua.Host == "" {
		return false
	}
	return strings.EqualFold(ua.Scheme, ub.Scheme) && strings.EqualFold(ua.Host, ub.Host) && ua.Path == ub.Path
}

// exchangeIDJAGAdminCredential runs the id_jag exchange for the signed-in admin.
// A verification is a check of the identity provider's policy, so any held
// grant is dropped and both legs always run, outside the grant cache: it never
// joins a user request's ID-JAG already in flight, and its own is not held. When the subject is a refresh
// token it is returned as the response's refresh token, so the retained
// admin credential can be renewed (see refreshIDJAGAdminToken).
func (p *OAuth2Provider) exchangeIDJAGAdminCredential(ctx *schemas.BifrostContext, config *schemas.MCPClientConfig, userID string) (*schemas.OAuth2TokenExchangeResponse, error) {
	if caller, ok := idjagCaller(ctx); !ok || caller != userID {
		return nil, schemas.ErrExchangeSubjectTokenMissing
	}
	subject, err := p.idjagSubject(ctx, userID)
	if err != nil {
		return nil, err
	}
	p.idjagGrants.delete(idjagGrantKey{userID: userID, clientID: config.ID})
	// A key without a user bypasses the grant cache.
	response, _, err := p.exchangeIDJAG(ctx, config, idjagGrantKey{clientID: config.ID}, func() (*schemas.IDJAGSubjectToken, error) {
		return subject, nil
	})
	if err != nil {
		return nil, err
	}
	response.RefreshToken = ""
	if subject.TokenType == schemas.TokenTypeRefreshToken {
		response.RefreshToken = subject.Token
	}
	return response, nil
}

// refreshIDJAGAdminToken renews an id_jag admin credential. The admin must
// still be an active Bifrost user: a deactivated or deleted admin's credential
// needs re-verification by someone else, even if the identity provider would
// still honour their refresh token. The admin's live SSO session is the first
// choice of subject: identity providers that rotate refresh tokens invalidate
// the copy retained at verification as soon as that session next refreshes.
// The retained copy is the fallback when the admin has no session. Without
// either, or when a side refuses, the row needs re-verification.
func (p *OAuth2Provider) refreshIDJAGAdminToken(ctx context.Context, token *tables.TableMCPOauthToken, clientConfig *schemas.MCPClientConfig) error {
	userID := ""
	if token.UserID != nil {
		userID = *token.UserID
	}
	resolver, ok := p.tokenExchangeIdPResolver().(schemas.IDJAGSubjectResolver)
	if !ok || userID == "" {
		return p.markExchangeAdminNeedsReauth(token, errNoAdminRenewSubject)
	}
	// A failed liveness lookup is retried later, like a failed session lookup.
	active, err := resolver.IsIDJAGUserActive(ctx, userID)
	if err != nil {
		return fmt.Errorf("admin ID-JAG credential renewal: check the admin is active: %w", err)
	}
	if !active {
		return p.markExchangeAdminNeedsReauth(token, errAdminInactive)
	}
	subjectFn := func() (*schemas.IDJAGSubjectToken, error) {
		live, err := p.idjagSubject(ctx, userID)
		if err == nil {
			return live, nil
		}
		// Only a missing session falls back. A failed lookup is returned as is, so
		// a stale retained token is not sent and the renewal is retried later.
		if !errors.Is(err, schemas.ErrExchangeSubjectTokenMissing) {
			return nil, err
		}
		if strings.TrimSpace(token.RefreshToken) == "" {
			return nil, errNoAdminRenewSubject
		}
		return &schemas.IDJAGSubjectToken{Token: token.RefreshToken, TokenType: schemas.TokenTypeRefreshToken}, nil
	}
	response, subject, err := p.exchangeIDJAG(ctx, clientConfig, idjagGrantKey{userID: userID, clientID: clientConfig.ID}, subjectFn)
	if err != nil {
		var rejected *schemas.TokenExchangeRejectedError
		if errors.Is(err, errNoAdminRenewSubject) || errors.As(err, &rejected) {
			return p.markExchangeAdminNeedsReauth(token, err)
		}
		return fmt.Errorf("admin ID-JAG credential renewal failed: %w", err)
	}
	if subject != nil && subject.TokenType == schemas.TokenTypeRefreshToken {
		token.RefreshToken = subject.Token
	}
	now := time.Now()
	token.AccessToken = strings.TrimSpace(response.AccessToken)
	token.ExpiresAt = nil
	if response.ExpiresIn > 0 {
		exp := now.Add(time.Duration(response.ExpiresIn) * time.Second)
		token.ExpiresAt = &exp
	}
	token.LastRefreshedAt = &now
	token.StatusReason = ""
	if err := p.configStore.UpdateOauthToken(ctx, token); err != nil {
		return fmt.Errorf("failed to update admin ID-JAG credential: %w", err)
	}
	p.EvictUserTokenByID(token.ID)
	return nil
}
