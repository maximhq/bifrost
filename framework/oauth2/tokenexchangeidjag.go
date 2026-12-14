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
	// resourceEndpointsTable and agentResourceEndpointsTable name the state
	// tables of endpoints discovered for MCP clients and for agents.
	resourceEndpointsTable      = "oauth2_resource_endpoints"
	agentResourceEndpointsTable = "oauth2_agent_resource_endpoints"
)

// resourceEndpoint is a cached leg-2 token endpoint for one target.
type resourceEndpoint struct {
	issuer      string // the audience it was discovered from; empty when configured
	endpoint    string
	authMethods []string // token_endpoint_auth_methods_supported; nil when configured or unpublished
	fetchedAt   time.Time
}

// idjagGrantKey identifies the ID-JAG held for one user and target.
type idjagGrantKey struct {
	kind   schemas.TokenExchangeTargetKind
	userID string
	id     string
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
// (user, target) pairs cannot grow it without limit, and an expired grant read before then is a
// miss.
type idjagGrantCache struct {
	cache *livestore.Cache[*idjagGrant]
}

// newIDJAGGrantCache creates the grant cache in live.
func newIDJAGGrantCache(live *livestore.Store) (*idjagGrantCache, error) {
	// Concurrent requests for one grant share one exchange and its result or error, as the cache
	// this replaced did.
	// caller-keyed: Cross App Access grants
	cache, err := live.NewCache[*idjagGrant](context.Background(), idjagGrantsCache,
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
	return &idjagGrantCache{cache: cache}, nil
}

// idjagGrantLabels files a held grant under its user and its target, read from its key, so the
// user's removal (Store.DeleteByLabel with registry.CallerLabel) and a change to the target drop it
// without a sweep.
func idjagGrantLabels(key string, _ *idjagGrant) []string {
	parts, ok := livestore.DecodeKey(key, 3)
	if !ok {
		return nil
	}
	return []string{registry.CallerLabel(schemas.MCPAuthModeUser, parts[1]), exchangeTargetLabel(schemas.TokenExchangeTargetKind(parts[0]), parts[2])}
}

// encode is the cache key for k; EncodeKey keeps a user ID from forging the
// boundary with the target ID.
func (k idjagGrantKey) encode() string {
	return livestore.EncodeKey(string(k.kind), k.userID, k.id)
}

// load returns the held grant for key while it is still usable.
func (c *idjagGrantCache) load(key idjagGrantKey) (*idjagGrant, bool) {
	return c.cache.Get(key.encode())
}

// errGrantNotHeld marks an issued grant with no known expiry, which is used
// once but not held.
var errGrantNotHeld = errors.New("id-jag grant not held")

// issue runs issueFn inside the cache's guarded fill and holds the grant it
// returns. The fill notes the eviction state before issueFn starts, so an
// eviction landing while the identity provider answers (client deleted, user
// removed, forced refresh) keeps that grant from being held.
func (c *idjagGrantCache) issue(ctx context.Context, key idjagGrantKey, issueFn func() (*idjagGrant, error)) (*idjagGrant, error) {
	if key.userID == "" {
		return issueFn()
	}
	grant, err := c.cache.Fill(ctx, key.encode(), func() (*idjagGrant, string, error) {
		grant, err := issueFn()
		if err == nil && grant.expiresAt.IsZero() {
			return grant, "", errGrantNotHeld
		}
		return grant, "", err
	})
	if errors.Is(err, errGrantNotHeld) {
		return grant, nil
	}
	return grant, err
}

// delete drops the grant held for key.
func (c *idjagGrantCache) delete(key idjagGrantKey) {
	c.cache.Evict(key.encode())
}

// evictByTarget drops every grant held for the target.
func (c *idjagGrantCache) evictByTarget(kind schemas.TokenExchangeTargetKind, id string) {
	c.cache.EvictByLabel(exchangeTargetLabel(kind, id))
}

// cachedIDJAG returns the held grant for key while it is still usable.
func (p *OAuth2Provider) cachedIDJAG(key idjagGrantKey) *idjagGrant {
	if key.userID == "" {
		return nil
	}
	grant, _ := p.idjagGrants.load(key)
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
	bearer, _ := ctx.Value(schemas.BifrostContextKeyExchangeSubjectToken).(string)
	return userID, strings.TrimSpace(bearer) != "" || storedSubjectAllowed(ctx, userID)
}

// getIDJAGAccessToken is GetExchangedAccessToken for the id_jag profile. The
// user's ID or refresh token (never the inbound access token) is exchanged for
// an ID-JAG, which the upstream authorization server redeems for its own token.
// The cache is keyed by user and target, so a hit skips loading the stored
// subject.
func (p *OAuth2Provider) getIDJAGAccessToken(ctx *schemas.BifrostContext, target schemas.TokenExchangeTarget) (string, error) {
	identity, ok := idjagCaller(ctx)
	if !ok {
		return "", schemas.ErrExchangeSubjectTokenMissing
	}
	key := userTokenCacheKey(schemas.MCPAuthModeUser, identity, target.Kind, target.ID, schemas.TokenExchangeProfileIDJAG)
	if cached, ok := p.userTokens.Get(key); ok {
		return cached.accessToken, nil
	}
	filled, err := p.userTokens.Fill(ctx, key, func() (cachedUserToken, error) {
		response, _, err := p.exchangeIDJAG(ctx, target, idjagGrantKey{kind: target.Kind, userID: identity, id: target.ID}, func() (*schemas.IDJAGSubjectToken, error) {
			return p.idjagSubject(ctx, identity)
		})
		if err != nil {
			return cachedUserToken{}, err
		}
		return cachedExchangedToken(response), nil
	})
	if err != nil {
		return "", err
	}
	return filled.accessToken, nil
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
func (p *OAuth2Provider) exchangeIDJAG(ctx context.Context, target schemas.TokenExchangeTarget, key idjagGrantKey, subjectFn func() (*schemas.IDJAGSubjectToken, error)) (*schemas.OAuth2TokenExchangeResponse, *schemas.IDJAGSubjectToken, error) {
	ctx = withRequirePublicTarget(ctx, target.RequirePublicTarget)
	// Resolved before any grant is requested, so an unusable upstream does not
	// spend one of the identity provider's limited ID-JAGs. Cached per target.
	if _, err := p.resourceTokenEndpoint(ctx, target); err != nil {
		return nil, nil, err
	}
	// Likewise a key that cannot sign: leg 2 would fail after the ID-JAG was spent.
	if te := target.Config; te.UsesResourcePrivateKey() {
		if err := tokencache.ValidatePrivateKey(te.ResourcePrivateKey.GetValue(), te.ResourceSigningAlgorithm); err != nil {
			return nil, nil, fmt.Errorf("authenticate to the upstream authorization server for %s: client assertion key: %w", target.Kind.Label(target.Name), err)
		}
	}
	if grant := p.cachedIDJAG(key); grant != nil {
		response, err := p.redeemIDJAG(ctx, target, grant.assertion)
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
	grant, err := p.idjagGrants.issue(ctx, key, func() (*idjagGrant, error) { return p.issueIDJAG(ctx, target, subject) })
	if err != nil {
		return nil, nil, err
	}
	response, err := p.redeemIDJAG(ctx, target, grant.assertion)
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
func (p *OAuth2Provider) issueIDJAG(ctx context.Context, target schemas.TokenExchangeTarget, subject *schemas.IDJAGSubjectToken) (*idjagGrant, error) {
	assertion, err := p.rawExchange(ctx, target, func(idp *schemas.TokenExchangeIdP) (url.Values, error) {
		return buildIDJAGRequestForm(idp, target.Config, subject)
	})
	if err != nil {
		return nil, err
	}
	if assertion.IssuedTokenType != "" && assertion.IssuedTokenType != requestedTokenTypeIDJAG {
		return nil, fmt.Errorf("identity provider issued %q instead of an ID-JAG for %s", assertion.IssuedTokenType, target.Kind.Label(target.Name))
	}
	if strings.TrimSpace(assertion.AccessToken) == "" {
		return nil, fmt.Errorf("identity provider returned an empty ID-JAG for %s", target.Kind.Label(target.Name))
	}
	return &idjagGrant{assertion: assertion.AccessToken, expiresAt: idjagExpiry(assertion.AccessToken, assertion.ExpiresIn, time.Now())}, nil
}

// redeemIDJAG is leg 2: the upstream authorization server exchanges the
// ID-JAG with the jwt-bearer grant for its own token.
func (p *OAuth2Provider) redeemIDJAG(ctx context.Context, target schemas.TokenExchangeTarget, assertion string) (*schemas.OAuth2TokenExchangeResponse, error) {
	cfg := target.Config
	upstream, err := p.resourceTokenEndpoint(ctx, target)
	if err != nil {
		return nil, err
	}
	clientID := strings.TrimSpace(cfg.ResourceClientID.GetValue())
	form := url.Values{}
	form.Set("grant_type", grantTypeJWTBearer)
	form.Set("assertion", assertion)
	opts, err := upstreamClientAuthForm(form, cfg.ResourceClientAuth(), clientID, upstream.endpoint, upstream.authMethods)
	if err != nil {
		return nil, fmt.Errorf("authenticate to the upstream authorization server for %s: %w", target.Kind.Label(target.Name), err)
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
		return nil, fmt.Errorf("ID-JAG redemption for %s failed: %w", target.Kind.Label(target.Name), err)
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
func buildIDJAGRequestForm(idp *schemas.TokenExchangeIdP, cfg *schemas.TokenExchangeConfig, subject *schemas.IDJAGSubjectToken) (url.Values, error) {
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
func (p *OAuth2Provider) resourceTokenEndpoint(ctx context.Context, target schemas.TokenExchangeTarget) (resourceEndpoint, error) {
	if override := target.Config.ResourceTokenEndpointURL(); override != "" {
		return resourceEndpoint{endpoint: override}, nil
	}
	// The ID-JAG is addressed to the audience, so the token endpoint comes from
	// the audience's own metadata. Whatever the MCP server advertises is never
	// trusted: it could name another server and collect the ID-JAG and
	// Bifrost's client credentials.
	label := target.Kind.Label(target.Name)
	issuer := strings.TrimSpace(target.Config.Audience)
	if !schemas.IsHTTPSOrLoopbackURL(issuer) {
		return resourceEndpoint{}, fmt.Errorf("%s: token_exchange.audience %q is not an https URL to discover its authorization server from; set token_exchange.resource_token_endpoint", label, issuer)
	}
	endpoints := p.resourceEndpointsFor(target.Kind)
	if cached, ok := endpoints.Get(target.ID); ok {
		if cached.issuer == issuer && time.Since(cached.fetchedAt) < resourceEndpointTTL {
			return *cached, nil
		}
	}
	metadata, err := fetchSingleAuthServerMetadata(ctx, issuer, hasTokenEndpoint, false)
	if err != nil {
		return resourceEndpoint{}, fmt.Errorf("discover authorization server %s for %s: %w", issuer, label, err)
	}
	// RFC 8414 §3.3: the metadata must name the issuer it was fetched for.
	if !sameIssuer(metadata.Issuer, issuer) {
		return resourceEndpoint{}, fmt.Errorf("authorization server metadata for %s names issuer %q, not the audience %q; set token_exchange.resource_token_endpoint if that server redeems ID-JAGs addressed to the audience", label, metadata.Issuer, issuer)
	}
	if metadata.TokenURL == "" {
		return resourceEndpoint{}, fmt.Errorf("authorization server for %s publishes no token endpoint", label)
	}
	// The ID-JAG and Bifrost's client secret are posted here, so a discovered
	// endpoint must meet the same rule as a configured one.
	if !schemas.IsHTTPSOrLoopbackURL(metadata.TokenURL) {
		return resourceEndpoint{}, fmt.Errorf("authorization server for %s publishes a token endpoint that is not https", label)
	}
	// RFC 8414: an omitted grant_types_supported means authorization_code and
	// implicit only, so the grant must be listed explicitly.
	if !slices.Contains(metadata.GrantTypes, grantTypeJWTBearer) {
		return resourceEndpoint{}, fmt.Errorf("authorization server for %s does not support the jwt-bearer grant needed to redeem an ID-JAG", label)
	}
	discovered := resourceEndpoint{issuer: issuer, endpoint: metadata.TokenURL, authMethods: metadata.TokenAuthMethods, fetchedAt: time.Now()}
	endpoints.Put(target.ID, &discovered)
	return discovered, nil
}

// resourceEndpointsFor returns the table of endpoints discovered for targets
// of kind. Each kind has its own table, keyed by its own collection, so an
// endpoint goes with the target it was discovered for.
func (p *OAuth2Provider) resourceEndpointsFor(kind schemas.TokenExchangeTargetKind) *livestore.Table[string, *resourceEndpoint] {
	if kind == schemas.TokenExchangeTargetAgent {
		return p.agentResourceEndpoints
	}
	return p.resourceEndpoints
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
func (p *OAuth2Provider) exchangeIDJAGAdminCredential(ctx *schemas.BifrostContext, target schemas.TokenExchangeTarget, userID string) (*schemas.OAuth2TokenExchangeResponse, error) {
	if caller, ok := idjagCaller(ctx); !ok || caller != userID {
		return nil, schemas.ErrExchangeSubjectTokenMissing
	}
	subject, err := p.idjagSubject(ctx, userID)
	if err != nil {
		return nil, err
	}
	p.idjagGrants.delete(idjagGrantKey{kind: target.Kind, userID: userID, id: target.ID})
	// A key without a user bypasses the grant cache.
	response, _, err := p.exchangeIDJAG(ctx, target, idjagGrantKey{kind: target.Kind, id: target.ID}, func() (*schemas.IDJAGSubjectToken, error) {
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
func (p *OAuth2Provider) refreshIDJAGAdminToken(ctx context.Context, token *tables.TableMCPOauthToken, target schemas.TokenExchangeTarget) error {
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
	response, subject, err := p.exchangeIDJAG(ctx, target, idjagGrantKey{kind: target.Kind, userID: userID, id: target.ID}, subjectFn)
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
