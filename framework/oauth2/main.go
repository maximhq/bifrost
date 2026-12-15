package oauth2

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/providers/utils/tokencache"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/framework/temptoken"
	"golang.org/x/sync/singleflight"
	"gorm.io/gorm"
)

const (
	maxTokenRetries = 3
	networkTimeout  = 30 * time.Second
	// refreshAccessTokenTimeout bounds the detached work RefreshAccessToken
	// hands to refreshGroup: up to maxTokenRetries network attempts at
	// networkTimeout each, plus retry backoff, can approach 100s worst case —
	// rounded up with headroom so a stuck upstream can't wedge the
	// singleflight entry forever.
	refreshAccessTokenTimeout = 2 * time.Minute
	// refreshLockRetryInterval paces the wait for another replica's refresh of
	// the same token; the wait is capped at refreshAccessTokenTimeout, the
	// longest that refresh can hold the lock.
	refreshLockRetryInterval = 200 * time.Millisecond
	refreshLockKeyPrefix     = "oauth_token_refresh:"
	// terminalStatusUpdateTimeout bounds the detached needs_reauth status
	// write after a permanent OAuth rejection (see refreshAccessTokenLocked).
	terminalStatusUpdateTimeout = 10 * time.Second
	// unrenewableTokenReason is the needs_reauth reason for an expired access token the provider
	// issued no refresh token for.
	unrenewableTokenReason = "access token expired and the provider issued no refresh token"

	// maxTokenEndpointResponseBytes caps how much of an OAuth token endpoint
	// response callTokenEndpoint reads. A legitimate response is a small
	// JSON object; this only guards against an unbounded/misbehaving
	// endpoint, mirroring the cap core/providers/utils/largeresponse.go uses
	// for provider error bodies.
	maxTokenEndpointResponseBytes = 512 * 1024
)

// OAuth2Provider implements the schemas.OAuth2Provider interface
// It provides OAuth 2.0 authentication functionality with database persistence
type OAuth2Provider struct {
	configStore    configstore.ConfigStore
	mu             sync.RWMutex
	retryBaseDelay time.Duration // base delay for token endpoint retry backoff; doubles each attempt (1×, 2×, 4×)

	// refreshGroup collapses concurrent refreshes of the same token ID in this
	// process into one call; refreshLocks serializes them across replicas.
	// Neither is provider-wide, so one slow identity provider's refresh does
	// not stall every other token's refresh.
	refreshGroup singleflight.Group
	refreshLocks *configstore.DistributedLockManager
	bindGroup    singleflight.Group // one authorization server check per oauth config at a time

	// tempTokens, when non-nil and enabled by mcpTempTokenAuthEnabled, is used by
	// InitiateUserOAuthFlow to mint a short-lived mcp_auth temp token and
	// embed it in the returned auth-page URL as a fragment. Optional — when
	// nil or disabled, the URL is returned without a fragment and the page
	// works only for callers already authenticated to the dashboard.
	//
	// Held as an atomic.Pointer rather than under p.mu: it is written once at
	// startup and read on the request path, and p.mu is write-locked across
	// RevokeToken's database I/O. Sharing p.mu would stall flow init/cleanup
	// reads behind unrelated revoke traffic.
	tempTokens atomic.Pointer[temptoken.Service]

	clientSettings *livestore.Singleton[configstore.ClientConfig]

	clientMetadataPaths  atomic.Pointer[clientMetadataPaths]                           // set once at startup; see SetClientMetadataDocumentPaths
	hostedClientMetadata atomic.Pointer[func() string]                                 // see SetHostedClientMetadataDocumentURL
	clientIdentity       atomic.Pointer[func() ClientIdentity]                         // see SetClientIdentity
	credentialsRotated   atomic.Pointer[func(ctx context.Context, mcpClientID string)] // see SetCredentialsRotatedHook

	// userTokens caches per-user access-token lookups keyed by
	// (auth mode, identity, mcp client). It owns its own locking and must
	// never be guarded by p.mu, for the same reason tempTokens is not:
	// p.mu is write-locked across token-endpoint network I/O, and a cached
	// read that had to wait on it would lose the entire point of the cache.
	// Write paths in this file evict through tokenWritten; handler-level
	// database writes that bypass the provider evict through the exported
	// eviction methods.
	// Exchanged tokens (token_exchange auth) share this cache: same key
	// scheme, same expiry-as-miss validator, same lifecycle evictions —
	// they just carry no token row ID because nothing is persisted for them.
	userTokens *userTokenCache

	// exchangeIdP holds the identity-provider resolver backing delegated
	// token exchange. Same atomic-pointer rationale as tempTokens: written
	// once at startup, read on the request path, and never guarded by p.mu.
	exchangeIdP atomic.Pointer[schemas.TokenExchangeIdPResolver]

	// onTokenWritten, when set, runs after this provider writes a token row;
	// see SetOnTokenWritten. Same atomic-pointer rationale as tempTokens.
	onTokenWritten atomic.Pointer[func(ctx context.Context, tokenID string)]

	// resourceEndpoints and agentResourceEndpoints cache discovered upstream
	// token endpoints for id_jag token-exchange targets, keyed by MCP client ID
	// and by agent name (one entry each); see resourceEndpointsFor.
	resourceEndpoints      *livestore.Table[string, *resourceEndpoint]
	agentResourceEndpoints *livestore.Table[string, *resourceEndpoint]

	// idjagGrants holds the ID-JAG last issued per (user, target) for
	// re-presentation until it expires; bounded like userTokens. See idjagGrant.
	idjagGrants *idjagGrantCache

	// clientCredentialsCache holds the shared token of each client_credentials
	// MCP client; see clientCredentialsTokens.
	clientCredentialsCache *tokencache.Cache[string]
	clientCredentialsOnce  sync.Once
}

// NewOAuth2Provider creates an OAuth provider, with its token and ID-JAG caches in live, which is
// required.
func NewOAuth2Provider(configStore configstore.ConfigStore, live *livestore.Store, logger schemas.Logger) (*OAuth2Provider, error) {
	if live == nil {
		return nil, fmt.Errorf("oauth2: %w", livestore.ErrNoLiveStore)
	}
	if logger == nil {
		logger = bifrost.NewDefaultLogger(schemas.LogLevelInfo)
	}
	SetLogger(logger)
	tokens, err := newUserTokenCache(live)
	if err != nil {
		return nil, err
	}
	grants, err := newIDJAGGrantCache(live)
	if err != nil {
		return nil, err
	}
	endpoints, err := live.NewTable[string, *resourceEndpoint](context.Background(), resourceEndpointsTable, livestore.KeyedBy(livestore.KindMCPClient), livestore.WithTTL(resourceEndpointTTL))
	if err != nil {
		return nil, err
	}
	agentEndpoints, err := live.NewTable[string, *resourceEndpoint](context.Background(), agentResourceEndpointsTable, livestore.KeyedBy(livestore.KindAgent), livestore.WithTTL(resourceEndpointTTL))
	if err != nil {
		return nil, err
	}
	p := &OAuth2Provider{configStore: configStore, clientSettings: live.Singletons.ClientSettings, retryBaseDelay: time.Second, userTokens: tokens, idjagGrants: grants, resourceEndpoints: endpoints, agentResourceEndpoints: agentEndpoints}
	if configStore != nil {
		p.refreshLocks = configstore.NewDistributedLockManager(
			configStore,
			logger,
			configstore.WithDefaultTTL(30*time.Second),
			// Wait at most the full token-refresh budget so a replica that contends
			// on an in-flight refresh does not give up before the holder finishes.
			configstore.WithMaxRetries(int(refreshAccessTokenTimeout/configstore.DefaultRetryInterval)),
		)
	}
	return p, nil
}

// SetTempTokenService installs the temp-token service used by
// InitiateUserOAuthFlow to mint the mcp_auth token embedded in the
// auth-page URL fragment. Called by server startup once both services
// have been constructed (the provider is built first by lib/config.go,
// the service later by the HTTP transport).
func (p *OAuth2Provider) SetTempTokenService(svc *temptoken.Service) {
	p.tempTokens.Store(svc)
}

// tempTokenService returns the current temp-token service. Lock-free: the
// pointer is read atomically so request-path callers never contend with the
// p.mu write lock held across token-refresh network I/O.
func (p *OAuth2Provider) tempTokenService() *temptoken.Service {
	return p.tempTokens.Load()
}

// mcpTempTokenAuthEnabled reports whether MCP per-user OAuth links may include temp-token auth, read
// from the client settings on each call. The provider is built before they load, so it checks for them
// here; without any the links include none.
func (p *OAuth2Provider) mcpTempTokenAuthEnabled() bool {
	settings := p.clientSettings.Get()
	return settings != nil && settings.MCPEnableTempTokenAuth
}

// cleanupFlow deletes the flow row and any temp tokens minted for it. Called
// on every terminal transition (success or any failure) so the auth-page
// link stops working as soon as the work it authorized ends.
//
// Detached from the caller's context via WithoutCancel so a client cancellation
// (e.g. the browser closing the tab after the upstream OAuth bounce) can't
// short-circuit the deletes and leave the rows alive until the sweep. Mirrors
// the pattern used by RefreshAccessToken's terminal status flip in this file.
func (p *OAuth2Provider) cleanupFlow(ctx context.Context, sessionID string) {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := p.configStore.DeleteOauthUserSession(cleanupCtx, sessionID); err != nil {
		logger.Warn("per-user OAuth flow row cleanup failed: session_id=%s err=%v", sessionID, err)
	}
	if svc := p.tempTokenService(); svc != nil {
		if _, err := svc.DeleteByResourceID(cleanupCtx, temptoken.MCPAuthScopeName, sessionID); err != nil {
			logger.Warn("per-user OAuth temp-token cleanup failed: session_id=%s err=%v", sessionID, err)
		}
	}
}

// GetAccessToken retrieves the access token for a given oauth_config_id
func (p *OAuth2Provider) GetAccessToken(ctx context.Context, oauthConfigID string) (string, error) {
	// Load oauth_config by ID
	oauthConfig, err := p.configStore.GetOauthConfigByID(ctx, oauthConfigID)
	if err != nil {
		return "", fmt.Errorf("failed to load oauth config: %w", err)
	}
	if oauthConfig == nil {
		return "", schemas.ErrOAuth2ConfigNotFound
	}

	// Resolve the shared token row via (oauth_config_id, auth_mode='shared')
	// — the replacement for the retired TableOauthConfig.TokenID FK shortcut.
	token, err := p.configStore.GetSharedOauthTokenByConfigID(ctx, oauthConfigID)
	if err != nil {
		return "", fmt.Errorf("failed to load oauth token: %w", err)
	}
	if token == nil {
		return "", fmt.Errorf("no token linked to oauth config")
	}

	return p.resolveAccessToken(ctx, token)
}

// markUnrenewableNeedsReauth marks an expired credential the provider gave no refresh token for
// as needs_reauth, as a rejected refresh is, so the registry asks for re-authorization instead of
// reporting a transient failure. Returns the expired error either way.
func (p *OAuth2Provider) markUnrenewableNeedsReauth(token *tables.TableMCPOauthToken) error {
	statusCtx, cancel := context.WithTimeout(context.Background(), terminalStatusUpdateTimeout)
	defer cancel()
	marked, err := p.configStore.MarkOauthTokenNeedsReauthIfUnrenewable(statusCtx, token.ID, unrenewableTokenReason)
	if err != nil {
		logger.Warn("failed to mark an expired oauth token with no refresh token as needs_reauth: token_id=%s err=%v", token.ID, err)
	} else if marked {
		p.tokenWritten(statusCtx, token.ID)
	}
	return fmt.Errorf("token expired and no refresh token is available; re-authorization required: %w", schemas.ErrOAuth2TokenExpired)
}

// resolveAccessToken takes an already-loaded MCP OAuth token row, refreshes
// it if needed, and returns a usable access token. Factored out of
// GetAccessToken so GetAdminAccessToken (same status/refresh/expiry/sanitize
// logic, just resolving the row via a different lookup) doesn't duplicate it.
func (p *OAuth2Provider) resolveAccessToken(ctx context.Context, token *tables.TableMCPOauthToken) (string, error) {
	// The token's own Status ('active' | 'orphaned' | 'needs_reauth') is the
	// sole source of truth for whether this credential is usable.
	// oauthConfig.Status only tracks the one-time bootstrap lifecycle
	// (pending/authorized/failed) and is never consulted here — matching how
	// GetUserAccessTokenByMode has always worked.
	if token.Status != "active" {
		return "", inactiveTokenError(token)
	}

	// Refresh only when the token has known expiry and a renewal path: a
	// refresh token, or the identity-provider integration for
	// token-exchange admin rows (which can re-mint without one).
	if token.ExpiresAt != nil && time.Now().After(*token.ExpiresAt) &&
		(strings.TrimSpace(token.RefreshToken) != "" || isExchangeBackedTokenRow(token)) {
		// Attempt automatic refresh
		if err := p.RefreshAccessToken(ctx, token.ID); err != nil {
			return "", fmt.Errorf("token expired and refresh failed: %w", err)
		}
		// Reload token after refresh
		var err error
		token, err = p.configStore.GetOauthTokenByID(ctx, token.ID)
		if err != nil || token == nil {
			return "", fmt.Errorf("failed to reload token after refresh: %w", err)
		}
	}
	if token.ExpiresAt != nil && time.Now().After(*token.ExpiresAt) {
		if strings.TrimSpace(token.RefreshToken) == "" && !isExchangeBackedTokenRow(token) {
			return "", p.markUnrenewableNeedsReauth(token)
		}
		return "", fmt.Errorf("token expired and no refresh token is available; re-authorization required: %w", schemas.ErrOAuth2TokenExpired)
	}

	// Sanitize and return access token (trim whitespace/newlines that may cause header formatting issues)
	accessToken := strings.TrimSpace(token.AccessToken)
	if accessToken == "" {
		return "", fmt.Errorf("access token is empty after sanitization")
	}
	return accessToken, nil
}

// GetAdminAccessToken is GetAccessToken's admin-mode counterpart: resolves
// the retained bootstrap-verification credential for a per-user client's
// periodic tool-discovery refresh (ClientToolSyncer.performSync), rather
// than the shared-mode production credential. Keyed by the MCP client ID,
// which every admin row carries regardless of whether an oauth_configs
// template sits behind the credential.
func (p *OAuth2Provider) GetAdminAccessToken(ctx context.Context, mcpClientID string) (string, error) {
	token, err := p.configStore.GetAdminOauthTokenByMCPClientID(ctx, mcpClientID)
	if err != nil {
		return "", fmt.Errorf("failed to load admin oauth token: %w", err)
	}
	if token == nil {
		return "", fmt.Errorf("no admin token retained for this MCP client")
	}
	return p.resolveAccessToken(ctx, token)
}

// RefreshAccessToken refreshes any MCP OAuth token row — the single shared
// client credential (AuthMode="shared") or a per-identity credential
// (AuthMode "user"/"vk"/"session") alike — looked up by the token row's own
// primary-key ID. This is the one refresh path for every kind of MCP OAuth
// credential: GetAccessToken and GetUserAccessTokenByMode both funnel their
// lazy pre-flight refresh through here, unifying what used to be two
// separate functions (one keyed by oauth_config_id and reachable only via
// TableOauthConfig.TokenID, one keyed by token ID directly).
//
// Never writes to TableOauthConfig: the template config row (client_id,
// token_url, etc.) is read-only input to the token exchange here. Credential
// health lives entirely on the token row's own Status field.
//
// The actual refresh runs on a context detached from any single caller —
// via DoChan rather than Do — because it is shared work: with Do, the first
// caller's ctx backs the whole call, so that caller disconnecting (client
// abort, gateway timeout) would cancel the in-flight upstream request and
// deliver that same cancellation error to every other concurrent caller
// waiting on the same token, even though their own requests are still live.
// Each caller here instead only ever stops waiting on its own ctx; the
// shared refresh keeps running to completion (bounded by
// refreshAccessTokenTimeout) for whoever else still needs its result.
func (p *OAuth2Provider) RefreshAccessToken(ctx context.Context, tokenID string) error {
	ch := p.refreshGroup.DoChan(tokenID, func() (any, error) {
		return nil, p.refreshAccessTokenAcrossReplicas(tokenID)
	})
	select {
	case res := <-ch:
		return res.Err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// refreshAccessTokenAcrossReplicas holds a per-token lock shared by every
// replica on the config store while it refreshes, so two replicas never
// redeem the same refresh token: an upstream that rotates refresh tokens
// (Notion) revokes the whole grant when a retired one is presented again.
// A replica that waited for the lock and finds the row moved on returns
// without calling the upstream.
func (p *OAuth2Provider) refreshAccessTokenAcrossReplicas(tokenID string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*refreshAccessTokenTimeout)
	defer cancel()
	seen, err := p.configStore.GetOauthTokenByID(ctx, tokenID)
	if err != nil {
		return fmt.Errorf("failed to load oauth token: %w", err)
	}
	if seen == nil {
		return fmt.Errorf("oauth token not found: %s", tokenID)
	}
	if p.refreshLocks == nil {
		// No config store: no distributed deployment, so the in-process singleflight group
		// is sufficient; skip the cross-replica lock.
		refreshCtx, cancelRefresh := context.WithTimeout(ctx, refreshAccessTokenTimeout)
		defer cancelRefresh()
		return p.refreshAccessTokenLocked(refreshCtx, tokenID, seen.RefreshToken)
	}
	held, release, err := p.refreshLocks.Acquire(ctx, refreshLockKeyPrefix+tokenID)
	if err != nil {
		return fmt.Errorf("failed to acquire oauth token refresh lock: %w", err)
	}
	defer release()
	refreshCtx, cancelRefresh := context.WithTimeout(held, refreshAccessTokenTimeout)
	defer cancelRefresh()
	return p.refreshAccessTokenLocked(refreshCtx, tokenID, seen.RefreshToken)
}

// refreshAccessTokenLocked is RefreshAccessToken's body, run under the
// token's refresh lock. seenRefreshToken is the row's refresh token before
// the lock was taken.
func (p *OAuth2Provider) refreshAccessTokenLocked(ctx context.Context, tokenID, seenRefreshToken string) error {
	token, err := p.configStore.GetOauthTokenByID(ctx, tokenID)
	if err != nil {
		return fmt.Errorf("failed to load oauth token: %w", err)
	}
	if token == nil {
		return fmt.Errorf("oauth token not found: %s", tokenID)
	}
	if token.RefreshToken != seenRefreshToken {
		// Refreshed or reauthorized elsewhere while this call waited for the lock.
		p.EvictUserTokenByID(token.ID)
		if token.Status != "active" {
			return inactiveTokenError(token)
		}
		logger.Debug("OAuth refresh skipped, already refreshed elsewhere: token_id=%s auth_mode=%s", token.ID, token.AuthMode)
		return nil
	}

	// Token-exchange admin rows have no oauth_configs template; renewal runs
	// through the identity-provider integration instead of the template's
	// token endpoint (and may not need a refresh token at all — the
	// client-credentials fallback re-mints).
	if isExchangeBackedTokenRow(token) {
		return p.refreshExchangeAdminToken(ctx, token)
	}

	if strings.TrimSpace(token.RefreshToken) == "" {
		if token.ExpiresAt != nil && time.Now().After(*token.ExpiresAt) {
			return p.markUnrenewableNeedsReauth(token)
		}
		return fmt.Errorf("no refresh token available")
	}

	// Load template OAuth config for token_url, client_id, etc. Split nil
	// from a real lookup failure so a missing config doesn't surface as a
	// useless "%!w(<nil>)" wrapped error.
	templateConfig, err := p.configStore.GetOauthConfigByID(ctx, token.OauthConfigID)
	if err != nil {
		return fmt.Errorf("failed to load template oauth config for refresh: %w", err)
	}
	if templateConfig == nil {
		return schemas.ErrOAuth2ConfigNotFound
	}
	ctx = withRequirePublicTarget(ctx, p.requirePublicTargetFor(ctx, token.Upstream(), templateConfig))

	// Call OAuth provider's token endpoint with refresh_token
	newTokenResponse, err := p.exchangeRefreshToken(
		ctx,
		templateConfig.TokenURL,
		templateConfig.GetResolvedClientID(),
		templateConfig.GetResolvedClientSecret(),
		token.RefreshToken,
		strings.TrimSpace(templateConfig.Resource),
	)
	if err != nil {
		// Permanent rejection (HTTP 401, or 400 with invalid_grant /
		// unauthorized_client per RFC 6749 §5.2) means the refresh token is
		// dead — revoked, expired, or bound to a grant the AS no longer
		// honors. Flip the row to 'needs_reauth' and signal
		// re-authentication via the ErrOAuth2TokenExpired sentinel,
		// regardless of which kind of holder (shared client or per-identity)
		// this row belongs to. Keeping the row (rather than deleting)
		// preserves binding identity + audit history; a fresh OAuth
		// completion (reauthorize for shared, re-auth flow for per-identity)
		// updates the same row back to 'active'.
		if permErr, ok := errors.AsType[*PermanentOAuthError](err); ok {
			// Detached, bounded context for the terminal status flip: ctx
			// here is already refreshAccessTokenTimeout-bounded and detached
			// from any single caller (see RefreshAccessToken), but it may be
			// close to its own deadline by the time we get the
			// 'invalid_grant' / 401 after retries. A fresh, short-timeout
			// context ensures this write isn't starved by that budget, and
			// isn't unbounded either — an unbounded write here could wedge
			// the singleflight entry indefinitely if the store hangs.
			statusCtx, cancel := context.WithTimeout(context.Background(), terminalStatusUpdateTimeout)
			defer cancel()
			// Gated on the redeemed refresh token: if the row moved on while this
			// request was in flight, the rejection says nothing about its credentials.
			marked, markErr := p.configStore.MarkOauthTokenNeedsReauthIfRefreshTokenUnchanged(statusCtx, token.ID, token.RefreshToken, "", refreshRejectionReason(permErr))
			if markErr != nil {
				return fmt.Errorf("oauth refresh permanently rejected but status update failed (mcp_client=%s auth_mode=%s upstream_status=%d): %w",
					token.MCPClientID, token.AuthMode, permErr.StatusCode, markErr)
			}
			if !marked {
				return p.afterRowMovedOn(statusCtx, token)
			}
			// The row is no longer 'active'; drop any cached copy so lookups
			// surface the re-auth requirement instead of a dead access token.
			p.tokenWritten(ctx, token.ID)
			logger.Warn("OAuth refresh permanently rejected; token marked needs_reauth: token_id=%s mcp_client=%s auth_mode=%s upstream_status=%d reason=%q",
				token.ID, token.MCPClientID, token.AuthMode, permErr.StatusCode, refreshRejectionReason(permErr))
			return fmt.Errorf("refresh token rejected by upstream OAuth server, re-authentication required: %w", schemas.ErrOAuth2TokenExpired)
		}
		// Transient failure (5xx, network blip, non-permanent 400) — keep the
		// row so the next call retries refresh.
		return fmt.Errorf("token refresh failed: %w", err)
	}
	// Persist the refreshed credentials (sanitize tokens to prevent header
	// formatting issues). Sent as a status-gated write, not a blind full-row
	// Save keyed on token — this call started before the network round-trip
	// above and can finish after a concurrent credential rotation
	// (RotateMCPOAuthConfig) has already flipped this same row to
	// 'needs_reauth'; a plain Save of the in-memory (pre-rotation) token
	// would silently overwrite that back to 'active'.
	now := time.Now()
	var newExpiresAt *time.Time
	if newTokenResponse.ExpiresIn > 0 {
		exp := now.Add(time.Duration(newTokenResponse.ExpiresIn) * time.Second)
		newExpiresAt = bifrost.Ptr(exp)
	}
	newAccessToken := strings.TrimSpace(newTokenResponse.AccessToken)
	newRefreshToken := token.RefreshToken
	if newTokenResponse.RefreshToken != "" {
		newRefreshToken = strings.TrimSpace(newTokenResponse.RefreshToken)
	}

	// expectedPriorRefreshToken is token.RefreshToken as read above, before
	// the upstream exchangeRefreshToken call — it's the value this refresh
	// actually redeemed. The store only commits if that's still the row's
	// live refresh_token, so a concurrent refresh of the same row (e.g. from
	// another cluster node) that already won the race is never overwritten.
	updated, err := p.configStore.RefreshOauthTokenFieldsIfActive(ctx, token.ID, token.RefreshToken, newAccessToken, newRefreshToken, newExpiresAt, now)
	if err != nil {
		return fmt.Errorf("failed to update token: %w", err)
	}
	if !updated {
		// The CAS was lost: someone else (an explicit reauthorize, a rotation,
		// or a replica whose lock lease lapsed) already moved refresh_token
		// past what this attempt read. Under the refresh lock only a lapsed
		// lease lets another refresh in, and the credentials this attempt
		// received are discarded, so it is logged at info.
		logger.Info("OAuth refresh CAS lost; discarding this refresh's credentials: token_id=%s mcp_client=%s auth_mode=%s", token.ID, token.MCPClientID, token.AuthMode)
		return p.afterRowMovedOn(ctx, token)
	}

	// Drop any cached copy of the old access token; the next lookup reads
	// the freshly written row.
	p.tokenWritten(ctx, token.ID)

	logger.Debug("OAuth token refreshed successfully: token_id=%s auth_mode=%s", token.ID, token.AuthMode)

	return nil
}

// afterRowMovedOn is the outcome of a refresh whose write lost to another
// writer: nil while the row is still active, since the winner supplied
// current credentials, and ErrOAuth2TokenExpired once it is gone or left
// 'active'.
func (p *OAuth2Provider) afterRowMovedOn(ctx context.Context, token *tables.TableMCPOauthToken) error {
	p.EvictUserTokenByID(token.ID)
	reloaded, reloadErr := p.configStore.GetOauthTokenByID(ctx, token.ID)
	if reloadErr == nil && reloaded != nil && reloaded.Status == "active" {
		return nil
	}
	return fmt.Errorf("token was reauthorized, rotated, or already refreshed elsewhere during this refresh, discarding this refresh: %w", schemas.ErrOAuth2TokenExpired)
}

// ForceRefreshAccessToken resolves the MCP OAuth token row backing config —
// the shared token linked to config.OauthConfigID for MCPAuthTypeOauth (same
// lookup GetAccessToken performs), or the caller's per-identity token for
// MCPAuthTypePerUserOauth (same lookup GetUserAccessTokenByMode performs,
// with (mode, identity) derived from ctx) — and refreshes it unconditionally
// via RefreshAccessToken, regardless of whether the token's own ExpiresAt
// says it's still good. RefreshAccessToken itself never consults ExpiresAt —
// only its callers (GetAccessToken, GetUserAccessTokenByMode) gate on it
// before deciding to call it — so resolving the right token row and going
// straight to RefreshAccessToken is the entire "force" behavior.
func (p *OAuth2Provider) ForceRefreshAccessToken(ctx *schemas.BifrostContext, config *schemas.MCPClientConfig) error {
	switch config.AuthType {
	case schemas.MCPAuthTypeOauth:
		if config.OauthConfigID == nil || *config.OauthConfigID == "" {
			return schemas.ErrOAuth2ConfigNotFound
		}
		token, err := p.configStore.GetSharedOauthTokenByConfigID(ctx, *config.OauthConfigID)
		if err != nil {
			return fmt.Errorf("failed to load oauth token: %w", err)
		}
		if token == nil {
			return fmt.Errorf("no token linked to oauth config")
		}
		// GetSharedOauthTokenByConfigID is not filtered by status (its doc
		// comment makes status-checking the caller's responsibility) — mirror
		// GetAccessToken's own check here so a token already marked
		// needs_reauth short-circuits locally instead of attempting a live
		// refresh call that's doomed to fail.
		if token.Status != "active" {
			return inactiveTokenError(token)
		}
		return p.RefreshAccessToken(ctx, token.ID)
	case schemas.MCPAuthTypePerUserOauth:
		mode := ctx.MCPAuthMode()
		identity := ctx.MCPIdentity(mode)
		if identity == "" {
			return fmt.Errorf("per-user OAuth for %s requires an identity to force-refresh its token", config.Name)
		}
		token, err := p.configStore.GetOauthUserTokenByMode(ctx, mode, identity, schemas.MCPClientRef(config.ID))
		if err != nil {
			return fmt.Errorf("failed to load per-user oauth token (mode=%s): %w", mode, err)
		}
		if token == nil {
			return schemas.ErrOAuth2TokenNotFound
		}
		// Force-refresh means the caller just saw the current access token
		// rejected upstream. Drop the cached copy for this binding up front,
		// in addition to RefreshAccessToken's own post-write eviction, so
		// the follow-up lookup re-reads the database even if the refresh
		// call itself fails.
		p.EvictUserToken(mode, identity, config.ID)
		return p.RefreshAccessToken(ctx, token.ID)
	case schemas.MCPAuthTypeTokenExchange:
		// Nothing is persisted for callers' exchanged tokens, so
		// force-refresh is evict + re-exchange: drop the cached copy for
		// this binding and perform a fresh exchange so the retry that
		// follows sends a token the identity provider just minted.
		if ctx.MCPIdentity(ctx.MCPAuthMode()) == "" {
			return schemas.ErrExchangeSubjectTokenMissing
		}
		target := config.TokenExchangeTarget()
		p.EvictExchangedToken(ctx, target)
		_, err := p.GetExchangedAccessToken(ctx, target)
		return err
	case schemas.MCPAuthTypeClientCredentials:
		return p.forceRefreshClientCredentials(ctx, config)
	default:
		return fmt.Errorf("force-refresh is not supported for MCP auth type %q", config.AuthType)
	}
}

// ValidateToken checks if the token is still valid
func (p *OAuth2Provider) ValidateToken(ctx context.Context, oauthConfigID string) (bool, error) {
	oauthConfig, err := p.configStore.GetOauthConfigByID(ctx, oauthConfigID)
	if err != nil || oauthConfig == nil {
		return false, nil
	}

	token, err := p.configStore.GetSharedOauthTokenByConfigID(ctx, oauthConfigID)
	if err != nil || token == nil {
		return false, nil
	}

	// Status is the sole source of truth for usability, same as GetAccessToken:
	// a needs_reauth/orphaned row must not report valid just because its
	// ExpiresAt happens to be nil or in the future.
	if token.Status != "active" {
		return false, nil
	}

	// Tokens with unknown/non-expiring semantics are considered valid until upstream rejection.
	if token.ExpiresAt == nil {
		return true, nil
	}
	return time.Now().Before(*token.ExpiresAt), nil
}

// RevokeToken revokes the OAuth token
func (p *OAuth2Provider) RevokeToken(ctx context.Context, oauthConfigID string) error {
	p.mu.Lock()
	defer p.mu.Unlock()

	oauthConfig, err := p.configStore.GetOauthConfigByID(ctx, oauthConfigID)
	if err != nil {
		return fmt.Errorf("failed to load oauth config: %w", err)
	}
	if oauthConfig == nil {
		return fmt.Errorf("oauth config not found")
	}

	token, err := p.configStore.GetSharedOauthTokenByConfigID(ctx, oauthConfigID)
	if err != nil {
		return fmt.Errorf("failed to load oauth token: %w", err)
	}
	if token == nil {
		return fmt.Errorf("no token linked to oauth config")
	}

	// Optionally call provider's revocation endpoint (if supported)
	// This is best-effort - we'll delete the token even if revocation fails

	// Delete every shared token row for this config, not just the one
	// GetSharedOauthTokenByConfigID picked above (used only to confirm a
	// token exists) — nothing guarantees at most one auth_mode='shared' row
	// per oauth_config_id (see GetSharedOauthTokenByConfigID's doc comment),
	// and deleting a single row would leave a stale duplicate usable.
	// oauth_configs itself is left untouched — it's a reusable credential
	// template (client_id/client_secret/endpoints) independent of any one
	// token's lifecycle, and no longer carries a token reference or a
	// revoked-ness of its own to clean up.
	if err := p.configStore.DeleteSharedOauthTokensByConfigID(ctx, oauthConfigID); err != nil {
		return fmt.Errorf("failed to delete token: %w", err)
	}
	p.tokenWritten(ctx, token.ID)

	logger.Debug("OAuth token revoked", "oauth_config_id", oauthConfigID)

	return nil
}

// StorePendingMCPClient stores an MCP client config that's waiting for OAuth completion
// The config is persisted in the database (oauth_configs.mcp_client_config_json) to support
// multi-instance deployments where OAuth callback may hit a different server instance.
func (p *OAuth2Provider) StorePendingMCPClient(oauthConfigID string, mcpClientConfig schemas.MCPClientConfig) error {
	ctx := context.Background()

	oauthConfig, err := p.configStore.GetOauthConfigByID(ctx, oauthConfigID)
	if err != nil {
		return fmt.Errorf("failed to get oauth config: %w", err)
	}
	if oauthConfig == nil {
		return fmt.Errorf("oauth config not found: %s", oauthConfigID)
	}

	configJSON, err := json.Marshal(mcpClientConfig)
	if err != nil {
		return fmt.Errorf("failed to marshal MCP client config: %w", err)
	}
	configStr := string(configJSON)
	oauthConfig.MCPClientConfigJSON = &configStr

	if err := p.configStore.UpdateOauthConfig(ctx, oauthConfig); err != nil {
		return fmt.Errorf("failed to update oauth config with MCP client config: %w", err)
	}

	logger.Debug("Stored pending MCP client config", "oauth_config_id", oauthConfigID)
	return nil
}

// GetPendingMCPClient retrieves an MCP client config by oauth_config_id.
// Returns nil if no pending config is found. Unlike before PKCE/expiry
// fields moved off TableOauthConfig, this no longer applies its own expiry
// gate: the only caller (completeMCPClientOAuth) already requires
// oauthConfig.Status=="authorized" before reaching this call, which is a
// stronger, more truthful signal than a raw timestamp comparison — a config
// row that reached "authorized" represents a real completed OAuth exchange
// regardless of how much wall-clock time has passed since the bootstrap
// stash was written.
func (p *OAuth2Provider) GetPendingMCPClient(oauthConfigID string) (*schemas.MCPClientConfig, error) {
	ctx := context.Background()

	oauthConfig, err := p.configStore.GetOauthConfigByID(ctx, oauthConfigID)
	if err != nil {
		return nil, fmt.Errorf("failed to get oauth config: %w", err)
	}
	if oauthConfig == nil {
		return nil, nil
	}

	if oauthConfig.MCPClientConfigJSON == nil || *oauthConfig.MCPClientConfigJSON == "" {
		return nil, nil
	}

	var config schemas.MCPClientConfig
	if err := json.Unmarshal([]byte(*oauthConfig.MCPClientConfigJSON), &config); err != nil {
		return nil, fmt.Errorf("failed to unmarshal MCP client config: %w", err)
	}

	return &config, nil
}

// RemovePendingMCPClient clears the pending MCP client config from the oauth config
// This is called after OAuth completion to clean up
func (p *OAuth2Provider) RemovePendingMCPClient(oauthConfigID string) error {
	ctx := context.Background()

	oauthConfig, err := p.configStore.GetOauthConfigByID(ctx, oauthConfigID)
	if err != nil {
		return fmt.Errorf("failed to get oauth config: %w", err)
	}
	if oauthConfig == nil {
		return nil // Already removed or doesn't exist
	}

	oauthConfig.MCPClientConfigJSON = nil

	if err := p.configStore.UpdateOauthConfig(ctx, oauthConfig); err != nil {
		return fmt.Errorf("failed to clear pending MCP client config: %w", err)
	}

	logger.Debug("Removed pending MCP client config", "oauth_config_id", oauthConfigID)
	return nil
}

// InitiateOAuthFlow creates an OAuth config and returns the authorization URL
// Supports OAuth discovery and PKCE
func (p *OAuth2Provider) InitiateOAuthFlow(ctx context.Context, config *schemas.OAuth2Config) (*schemas.OAuth2FlowInitiation, error) {
	// No MCP client row exists yet, so the caller states the policy.
	ctx = withRequirePublicTarget(ctx, config.RequirePublicTarget)

	// Generate state token for CSRF protection
	state, err := generateSecureRandomString(32)
	if err != nil {
		return nil, fmt.Errorf("failed to generate state token: %w", err)
	}

	// Create oauth config ID
	oauthConfigID := uuid.New().String()

	client, err := prepareOAuthClient(ctx, oauthClientSpec{
		ServerURL:                 config.ServerURL,
		AuthorizeURL:              config.AuthorizeURL,
		TokenURL:                  config.TokenURL,
		RegistrationURL:           config.RegistrationURL,
		Scopes:                    config.Scopes,
		Resource:                  config.Resource,
		ClientID:                  config.ClientID,
		ClientSecret:              config.ClientSecret,
		UseClientMetadataDocument: config.UseClientMetadataDocument,
		ClientMetadataURL:         config.ClientMetadataURL,
		ClientIdentity:            p.ClientIdentity,
		RedirectURI:               config.RedirectURI,
	})
	if err != nil {
		return nil, err
	}
	authorizeURL, tokenURL, registrationURL := client.AuthorizeURL, client.TokenURL, client.RegistrationURL
	scopes, resource, discovered := client.Scopes, client.Resource, client.Discovered
	clientID, clientSecret := client.ClientID, client.ClientSecret
	dynamicallyRegistered, clientMetadataDocument := client.DynamicallyRegistered, client.ClientMetadataDocument

	// Generate PKCE challenge
	codeVerifier, codeChallenge, err := GeneratePKCEChallenge()
	if err != nil {
		return nil, fmt.Errorf("failed to generate PKCE challenge: %w", err)
	}

	// Serialize scopes
	scopesJSON, err := json.Marshal(scopes)
	if err != nil {
		return nil, fmt.Errorf("failed to serialize scopes: %w", err)
	}

	// Create oauth_config record (using dynamically registered or user-provided client_id).
	// This row is a pure registration/credential template past this point —
	// State/CodeVerifier/RedirectURI/ExpiresAt live on the flow row created
	// below instead (FlowMode='admin'), not here. CodeChallenge is used only
	// to build the authorize URL below and is never persisted at all — the
	// per-user flow (InitiateUserOAuthFlow) has never stored it either, since
	// it's recomputed deterministically from CodeVerifier when needed again
	// (see BuildUpstreamAuthorizeURL).
	expiresAt := time.Now().Add(15 * time.Minute)
	oauthConfigRecord := &tables.TableOauthConfig{
		ID:              oauthConfigID,
		ClientID:        clientID, // May be from dynamic registration
		ClientSecret:    clientSecret,
		AuthorizeURL:    authorizeURL,
		TokenURL:        tokenURL,
		RegistrationURL: registrationURL,
		RedirectURI:     config.RedirectURI,
		Scopes:          string(scopesJSON),
		Resource:        resource,
		Status:          "pending",
		ServerURL:       config.ServerURL,
		UseDiscovery:    config.UseDiscovery,

		DynamicallyRegistered:  dynamicallyRegistered,
		ClientMetadataDocument: clientMetadataDocument,
	}
	if discovered != nil {
		oauthConfigRecord.Issuer, oauthConfigRecord.IssParameterSupported = discovered.Issuer, discovered.IssParameterSupported
	}

	// MCPClientID: best-effort, same lookup CompleteOAuthFlow uses at
	// callback time (see the comment there). Nothing has linked
	// config_mcp_clients.oauth_config_id to this row yet at this point in
	// either caller (the link is established after this function returns —
	// initiateMCPClientVerification for a re-authorizing client, or the
	// StorePendingMCPClient bootstrap path for one still being created), so
	// this is expected to resolve empty in the common case — same
	// tolerated-empty shape as TableMCPOauthToken's MCPClientID (see its
	// field comment).
	//
	// The config row and its flow row are created in one transaction: before
	// PKCE/state moved onto a separate flow row, this was a single INSERT and
	// therefore atomic by construction. A partial failure here (config
	// committed, flow row not) would otherwise leave a 'pending'
	// oauth_configs row that no flow can ever complete, lingering until
	// DeleteAbandonedOauthConfigs sweeps it.
	flowRow := &tables.TableMCPOauthFlow{
		ID:            uuid.New().String(),
		OauthConfigID: oauthConfigID,
		State:         state,
		RedirectURI:   config.RedirectURI,
		CodeVerifier:  codeVerifier,
		FlowMode:      "admin",
		Status:        "pending",
		ExpiresAt:     expiresAt,

		Issuer:                oauthConfigRecord.Issuer,
		IssParameterSupported: oauthConfigRecord.IssParameterSupported,
	}

	// Resolve env var reference to actual value for use in the authorize URL.
	resolvedClientID := clientID.GetValue()

	if err := p.configStore.ExecuteTransaction(ctx, func(tx *gorm.DB) error {
		if err := tx.Create(oauthConfigRecord).Error; err != nil {
			return fmt.Errorf("failed to create oauth config: %w", err)
		}
		var mcpClient tables.TableMCPClient
		if err := tx.Where("oauth_config_id = ?", oauthConfigID).First(&mcpClient).Error; err == nil {
			flowRow.MCPClientID = mcpClient.ClientID
		} else if !errors.Is(err, gorm.ErrRecordNotFound) {
			return fmt.Errorf("failed to look up mcp client for oauth config: %w", err)
		}
		if err := tx.Create(flowRow).Error; err != nil {
			return fmt.Errorf("failed to create oauth flow: %w", err)
		}
		return nil
	}); err != nil {
		return nil, err
	}

	// Build authorize URL with PKCE (using dynamically registered or user-provided client_id)
	authURL := p.buildAuthorizeURLWithPKCE(
		authorizeURL,
		resolvedClientID,
		config.RedirectURI,
		state,
		codeChallenge,
		scopes,
		resource,
	)

	logger.Debug("OAuth flow initiated successfully: oauth_config_id: %s, client_id: %s", oauthConfigID, resolvedClientID)

	return &schemas.OAuth2FlowInitiation{
		OauthConfigID: oauthConfigID,
		AuthorizeURL:  authURL,
		State:         state,
		ExpiresAt:     expiresAt,
	}, nil
}

// oauthClientSpec says how to reach an upstream's authorization server and
// which client to use there. Endpoints left empty are read from MetadataURL
// when set, else discovered from ServerURL (RFC 9728, then RFC 8414); a
// client left unset is Bifrost's Client ID Metadata Document at
// ClientMetadataURL when the server supports it (or UseClientMetadataDocument
// vouches for it), else one registered by Dynamic Client Registration with
// ClientIdentity. Unlike discovery from ServerURL, which is best-effort when every
// endpoint is entered, a MetadataURL that cannot be read fails preparation.
type oauthClientSpec struct {
	ServerURL                 string
	MetadataURL               string // read instead of discovery; an error reading it fails preparation
	AuthorizeURL              string
	TokenURL                  string
	RegistrationURL           *string
	Scopes                    []string
	Resource                  string
	ClientID                  *schemas.SecretVar
	ClientSecret              *schemas.SecretVar
	UseClientMetadataDocument bool
	ClientMetadataURL         string
	ClientIdentity            func() ClientIdentity // read only when registering dynamically: client_name, client_uri and logo_uri
	RedirectURI               string
}

// oauthClient is an upstream's resolved authorization server endpoints and the
// client Bifrost signs in with there. Discovered is the server's metadata when
// it was read and names the token endpoint in use, else nil.
type oauthClient struct {
	AuthorizeURL           string
	TokenURL               string
	RegistrationURL        *string
	Scopes                 []string
	Resource               string
	Discovered             *OAuthMetadata
	ClientID               *schemas.SecretVar
	ClientSecret           *schemas.SecretVar
	DynamicallyRegistered  bool
	ClientMetadataDocument bool
}

// prepareOAuthClient resolves spec into endpoints and a client: entered
// values first, discovery for missing endpoints, then a client in the order
// entered client_id, Client ID Metadata Document, Dynamic Client Registration.
// It writes nothing; a registration it performs is returned for the caller to
// store.
func prepareOAuthClient(ctx context.Context, spec oauthClientSpec) (*oauthClient, error) {
	// Determine OAuth endpoints (discovery or provided)
	authorizeURL := spec.AuthorizeURL
	tokenURL := spec.TokenURL
	registrationURL := spec.RegistrationURL // Accept user-provided registration URL
	scopes := spec.Scopes
	resource := strings.TrimSpace(spec.Resource)

	// Perform OAuth discovery ONLY if required URLs are missing
	// This allows users to:
	// 1. Provide all URLs manually (no discovery)
	// 2. Provide some URLs manually (partial discovery for missing ones)
	// 3. Provide no URLs (full discovery from server_url)
	needsDiscovery := (authorizeURL == "" || tokenURL == "")
	var discovered *OAuthMetadata

	// Opted in: the admin vouches for support, so the advertised flag is not needed.
	if spec.UseClientMetadataDocument {
		if spec.ClientID.IsSet() {
			return nil, ErrClientMetadataDocumentWithClientID
		}
		if clientMetadataDocumentID(spec.ClientMetadataURL, true) == "" {
			return nil, ErrClientMetadataDocumentUnavailable
		}
	}

	if needsDiscovery {
		if spec.ServerURL == "" && spec.MetadataURL == "" {
			return nil, fmt.Errorf("server_url is required for OAuth discovery when authorize_url or token_url is not provided")
		}

		var metadata *OAuthMetadata
		var err error
		if spec.MetadataURL != "" {
			logger.Debug("Reading authorization server metadata for missing endpoints", "metadata_url", spec.MetadataURL)
			metadata, err = fetchAuthorizationServerMetadataURL(ctx, spec.MetadataURL)
		} else {
			logger.Debug("Performing OAuth discovery for missing endpoints", "server_url", spec.ServerURL)
			// A supplied authorize URL overrides the discovered one, so only the token
			// endpoint has to be usable; the authorization endpoint is checked only when
			// discovery provides it.
			discover := DiscoverOAuthMetadata
			if authorizeURL != "" {
				discover = DiscoverTokenEndpointMetadata
			}
			metadata, err = discover(ctx, spec.ServerURL)
		}
		if errors.Is(err, ErrProxiedLookupUnavailable) { // a retry may succeed: no manual endpoints asked for
			return nil, fmt.Errorf("OAuth discovery did not start: %w", err)
		}
		if err != nil {
			return nil, fmt.Errorf("%w: %w. Please provide authorize_url, token_url, and registration_url manually", ErrOAuthDiscoveryFailed, err)
		}

		// Use discovered values only for missing fields (prefer user-provided values)
		if authorizeURL == "" {
			authorizeURL = metadata.AuthorizationURL
			if authorizeURL == "" {
				return nil, fmt.Errorf("%w: authorize_url could not be discovered. Please provide it manually", ErrOAuthDiscoveryFailed)
			}
			logger.Debug("Discovered authorize_url", "url", authorizeURL)
		}
		if tokenURL == "" {
			tokenURL = metadata.TokenURL
			if tokenURL == "" {
				return nil, fmt.Errorf("%w: token_url could not be discovered. Please provide it manually", ErrOAuthDiscoveryFailed)
			}
			logger.Debug("Discovered token_url", "url", tokenURL)
		}
		if registrationURL == nil && metadata.RegistrationURL != nil {
			registrationURL = metadata.RegistrationURL
			logger.Debug("Discovered registration_url", "url", *registrationURL)
		}
		if resource == "" && metadata.Resource != "" {
			resource = metadata.Resource
			logger.Debug("Discovered OAuth resource", "resource", resource)
		}
		// A hand-entered token endpoint may belong to another authorization server, whose metadata
		// (CIMD support, issuer) is not this one's.
		if sameTokenEndpoint(metadata.TokenURL, tokenURL) {
			discovered = metadata
		}
		// Merge scopes: use discovered scopes if user didn't provide any
		if len(scopes) == 0 && len(metadata.ScopesSupported) > 0 {
			scopes = metadata.ScopesSupported
			logger.Debug("Discovered scopes", "scopes", scopes)
		}

		logger.Debug("OAuth discovery completed successfully")
	}

	// Validate required fields after discovery
	if authorizeURL == "" {
		return nil, fmt.Errorf("authorize_url is required (provide manually or ensure server supports OAuth discovery)")
	}
	if err := ValidateAuthorizeURL(authorizeURL); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidAuthorizeURL, err)
	}
	if tokenURL == "" {
		return nil, fmt.Errorf("token_url is required (provide manually or ensure server supports OAuth discovery)")
	}

	// Dynamic Client Registration (RFC 7591)
	// If client_id is NOT provided, attempt dynamic registration
	clientID := spec.ClientID // carries env./vault. reference metadata; resolved at use time
	clientSecret := spec.ClientSecret

	// Hand-entered endpoints skip discovery; read the issuer and CIMD flag separately.
	switch {
	case needsDiscovery:
	case spec.MetadataURL != "":
		metadata, err := fetchAuthorizationServerMetadataURL(ctx, spec.MetadataURL)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrOAuthDiscoveryFailed, err)
		}
		if sameTokenEndpoint(metadata.TokenURL, tokenURL) {
			discovered = metadata
		}
	case spec.ServerURL != "":
		discovered = metadataForTokenURL(ctx, spec.ServerURL, tokenURL)
	}
	supportsClientMetadataDocument := spec.UseClientMetadataDocument || (discovered != nil && discovered.ClientIDMetadataDocumentSupported)

	// Prefer CIMD over DCR (deprecated in 2026-07-28).
	clientMetadataDocument := false
	if documentID := clientMetadataDocumentID(spec.ClientMetadataURL, supportsClientMetadataDocument); !clientID.IsSet() && documentID != "" {
		clientID = &schemas.SecretVar{Val: documentID, SecretType: schemas.SecretTypePlainText}
		clientSecret = nil // a public client: its document declares token_endpoint_auth_method none
		clientMetadataDocument = true
		logger.Debug("Using Bifrost's Client ID Metadata Document as client_id: %s", documentID)
	}

	dynamicallyRegistered := false
	if !clientID.IsSet() {
		dynamicallyRegistered = true
		// Entered endpoints skip discovery: an entered metadata document naming the
		// token endpoint in use lends its registration endpoint.
		if registrationURL == nil && spec.MetadataURL != "" && discovered != nil {
			registrationURL = discovered.RegistrationURL
		}
		// Check if registration URL is available
		if registrationURL == nil || *registrationURL == "" {
			return nil, fmt.Errorf("client_id is required when the OAuth provider does not support dynamic client registration (RFC 7591). Please provide client_id manually or use an OAuth provider that supports dynamic registration")
		}

		logger.Debug("client_id not provided, attempting dynamic client registration (RFC 7591)")

		var err error
		clientID, clientSecret, err = registerDynamicClient(ctx, *registrationURL, spec.RedirectURI, scopes, spec.ClientIdentity())
		if err != nil {
			return nil, fmt.Errorf("dynamic client registration failed: %w. Please provide client_id manually", err)
		}

		logger.Debug("Dynamic client registration successful: client_id: %s, has_secret: %t", clientID.GetValue(), clientSecret.IsSet())
	}

	return &oauthClient{
		AuthorizeURL:           authorizeURL,
		TokenURL:               tokenURL,
		RegistrationURL:        registrationURL,
		Scopes:                 scopes,
		Resource:               resource,
		Discovered:             discovered,
		ClientID:               clientID,
		ClientSecret:           clientSecret,
		DynamicallyRegistered:  dynamicallyRegistered,
		ClientMetadataDocument: clientMetadataDocument,
	}, nil
}

// CompleteOAuthFlow handles the OAuth callback and exchanges code for tokens
// Supports PKCE verification. Handles the admin-mode flow — the shared
// client's production authorize and a per-user client's bootstrap-test
// authorize alike (see the FlowMode field comment on TableMCPOauthFlow).
func (p *OAuth2Provider) CompleteOAuthFlow(ctx context.Context, state, code string) error {
	// Atomically claim the admin-mode flow row by state. Scoped to
	// FlowMode='admin' so this can never claim a per-identity flow row out
	// from under CompleteUserOAuthFlow's own claim on the same table (see
	// ClaimOauthFlowByState).
	flow, err := p.configStore.ClaimOauthFlowByState(ctx, state)
	if err != nil {
		return fmt.Errorf("failed to claim oauth flow: %w", err)
	}
	if flow == nil {
		return fmt.Errorf("invalid state token")
	}

	oauthConfig, err := p.configStore.GetOauthConfigByID(ctx, flow.OauthConfigID)
	if err != nil {
		p.cleanupFlow(ctx, flow.ID)
		return fmt.Errorf("failed to lookup oauth config: %w", err)
	}
	if oauthConfig == nil {
		p.cleanupFlow(ctx, flow.ID)
		return fmt.Errorf("oauth config not found for flow %s", flow.ID)
	}
	if err := checkFlowAuthorizationServer(flow, oauthConfig); err != nil {
		p.cleanupFlow(ctx, flow.ID)
		return err
	}

	// Check expiry. "failed" (not a since-retired "expired") is the terminal
	// bootstrap status here — the same value the token-exchange failure branch
	// below uses for a different kind of bootstrap-attempt failure.
	if time.Now().After(flow.ExpiresAt) {
		oauthConfig.Status = "failed"
		p.configStore.UpdateOauthConfig(ctx, oauthConfig)
		p.cleanupFlow(ctx, flow.ID)
		return fmt.Errorf("oauth flow expired")
	}

	redirectURI := flow.RedirectURI
	if redirectURI == "" {
		redirectURI = oauthConfig.RedirectURI
	}
	ctx = withRequirePublicTarget(ctx, p.requirePublicTargetFor(ctx, flow.Upstream(), oauthConfig))

	// Log token exchange attempt for debugging
	logger.Debug("Attempting token exchange",
		"token_url", oauthConfig.TokenURL,
		"client_id", oauthConfig.GetResolvedClientID(),
		"has_client_secret", oauthConfig.GetResolvedClientSecret() != "",
		"has_pkce_verifier", flow.CodeVerifier != "")

	// Exchange code for tokens with PKCE verifier
	tokenResponse, err := p.exchangeCodeForTokensWithPKCE(
		ctx,
		oauthConfig.TokenURL,
		code,
		oauthConfig.GetResolvedClientID(),
		oauthConfig.GetResolvedClientSecret(),
		redirectURI,
		flow.CodeVerifier, // PKCE verifier
		strings.TrimSpace(oauthConfig.Resource),
	)
	if err != nil {
		oauthConfig.Status = "failed"
		p.configStore.UpdateOauthConfig(ctx, oauthConfig)
		logger.Error("Token exchange failed",
			"error", err.Error(),
			"client_id", oauthConfig.GetResolvedClientID(),
			"token_url", oauthConfig.TokenURL)
		p.cleanupFlow(ctx, flow.ID)
		return fmt.Errorf("token exchange failed: %w", err)
	}

	// Parse scopes
	var scopes []string
	if tokenResponse.Scope != "" {
		scopes = strings.Split(tokenResponse.Scope, " ")
	}
	scopesJSON, _ := json.Marshal(scopes)

	// Create oauth_token record (sanitize tokens to prevent header formatting
	// issues). AuthMode is always 'shared' here, even when the flow belongs to
	// a per_user_oauth client: this callback cannot classify the token (it is
	// still unverified, and during initial creation the MCP client row does
	// not exist yet), so 'shared' doubles as a staging label. For shared
	// clients the row is the production credential and stays as-is; for
	// per-user clients the complete-oauth step verifies it and then either
	// promotes it to auth_mode='admin' (PromoteSharedOauthTokenToAdmin) or
	// revokes it.
	tokenID := uuid.New().String()
	var expiresAt *time.Time
	if tokenResponse.ExpiresIn > 0 {
		exp := time.Now().Add(time.Duration(tokenResponse.ExpiresIn) * time.Second)
		expiresAt = bifrost.Ptr(exp)
	}
	tokenRecord := &tables.TableMCPOauthToken{
		ID:            tokenID,
		AuthMode:      "shared",
		OauthConfigID: oauthConfig.ID,
		Status:        "active",
		AccessToken:   strings.TrimSpace(tokenResponse.AccessToken),
		RefreshToken:  strings.TrimSpace(tokenResponse.RefreshToken),
		TokenType:     tokenResponse.TokenType,
		ExpiresAt:     expiresAt,
		Scopes:        string(scopesJSON),
	}

	// MCPClientID: seeded from the flow row (populated best-effort at
	// InitiateOAuthFlow time), then re-resolved here — for a client
	// re-authorizing an existing credential, initiateMCPClientVerification
	// links config_mcp_clients.oauth_config_id to this row's ID before the
	// browser ever leaves for the upstream provider, which happens AFTER
	// InitiateOAuthFlow returns, so the flow row's own MCPClientID is stale
	// (empty) for that case even though the link exists by the time we get
	// here. For a client still being created (the StorePendingMCPClient
	// bootstrap path, where the config_mcp_clients row isn't inserted until
	// after this callback completes), no such row exists yet either way —
	// GetMCPClientByOauthConfigID returns ErrNotFound and MCPClientID stays
	// "", the same tolerated-empty shape the migration backfill uses for the
	// equivalent case (see the MCPClientID field comment on
	// TableMCPOauthToken).
	tokenRecord.MCPClientID = flow.MCPClientID
	if mcpClient, err := p.configStore.GetMCPClientByOauthConfigID(ctx, oauthConfig.ID); err == nil {
		tokenRecord.MCPClientID = mcpClient.ClientID
	} else if !errors.Is(err, configstore.ErrNotFound) {
		p.cleanupFlow(ctx, flow.ID)
		return fmt.Errorf("failed to look up mcp client for oauth config: %w", err)
	}

	// A shared config can be re-authorized (e.g. via the reauthorize
	// endpoint) after already having a live token row. Clear any existing
	// shared rows for this config, create the replacement, and link the
	// config, all in one transaction: a failure partway through must not be
	// able to leave the client with zero working shared credentials (delete
	// succeeded, create/update didn't) any more than it should leave a live
	// credential unlinked and untracked as "authorized" (CWE-459).
	oauthConfig.Status = "authorized"
	if err := p.configStore.ExecuteTransaction(ctx, func(tx *gorm.DB) error {
		if err := p.configStore.DeleteSharedOauthTokensByConfigID(ctx, oauthConfig.ID, tx); err != nil {
			return fmt.Errorf("failed to clear existing shared oauth tokens before re-completion: %w", err)
		}
		if err := p.configStore.CreateOauthToken(ctx, tokenRecord, tx); err != nil {
			return fmt.Errorf("failed to create oauth token: %w", err)
		}
		if err := p.configStore.UpdateOauthConfig(ctx, oauthConfig, tx); err != nil {
			return fmt.Errorf("failed to update oauth config: %w", err)
		}
		return nil
	}); err != nil {
		p.cleanupFlow(ctx, flow.ID)
		return err
	}
	// CreateOauthToken upserts by binding and rewrites tokenRecord.ID to the
	// reused row's ID when one existed, so this evicts exactly the row that
	// was written. A fresh row has nothing cached and the evict is a no-op.
	p.tokenWritten(ctx, tokenRecord.ID)

	// Flow row's purpose ends here — same reasoning as CompleteUserOAuthFlow
	// (see cleanupFlow): the token row is the durable record now. Harmless
	// no-op for the temp-token half of cleanupFlow, since admin flows never
	// mint one (only InitiateUserOAuthFlow does).
	p.cleanupFlow(ctx, flow.ID)

	logger.Debug("OAuth flow completed successfully", "oauth_config_id", oauthConfig.ID)

	return nil
}

// BuildUpstreamAuthorizeURL reconstructs the upstream provider authorization
// URL for a pending per-user OAuth flow. Called by the frontend sessions tab
// when the user clicks "Authenticate" — at which point the flow row already
// exists (from a prior InitiateUserOAuthFlow), the CSRF state + PKCE verifier
// are stored on it, and we just need to hand the user the upstream redirect.
//
// The code_challenge is recomputed deterministically from the stored verifier
// so we don't have to persist it separately.
func (p *OAuth2Provider) BuildUpstreamAuthorizeURL(ctx context.Context, flowID string) (string, error) {
	flow, err := p.configStore.GetOauthUserSessionByID(ctx, flowID)
	if err != nil {
		return "", fmt.Errorf("failed to load pending oauth flow: %w", err)
	}
	if flow == nil {
		return "", schemas.ErrOAuth2NotPerUserSession
	}
	return p.buildUpstreamAuthorizeURLForFlow(ctx, flow)
}

// BuildAdminUpstreamAuthorizeURL is BuildUpstreamAuthorizeURL's admin-mode
// counterpart: reconstructs the upstream provider authorization URL for a
// pending flow_mode='admin' row, used by the MCP client reauthorize endpoint
// to hand OAuth2Authorizer's popup a real provider URL to open directly
// (unlike the per-user page-based flow, which navigates to a Bifrost page
// that itself resolves the upstream URL later). Reads through GetOauthFlowByID
// rather than widening BuildUpstreamAuthorizeURL's own GetOauthUserSessionByID
// call: that lookup is deliberately scoped away from admin-mode rows (see its
// doc comment) so a caller-supplied flow ID from a per-user-facing endpoint
// can never reach an admin flow's PKCE state.
func (p *OAuth2Provider) BuildAdminUpstreamAuthorizeURL(ctx context.Context, flowID string) (string, error) {
	flow, err := p.configStore.GetOauthFlowByID(ctx, flowID)
	if err != nil {
		return "", fmt.Errorf("failed to load pending oauth flow: %w", err)
	}
	if flow == nil {
		return "", fmt.Errorf("oauth flow not found")
	}
	return p.buildUpstreamAuthorizeURLForFlow(ctx, flow)
}

// buildUpstreamAuthorizeURLForFlow is the shared core of
// BuildUpstreamAuthorizeURL and BuildAdminUpstreamAuthorizeURL: given an
// already-loaded, already-mode-scoped flow row, validate it's still usable
// and reconstruct the upstream authorize URL. The code_challenge is
// recomputed deterministically from the stored verifier so we don't have to
// persist it separately.
func (p *OAuth2Provider) buildUpstreamAuthorizeURLForFlow(ctx context.Context, flow *tables.TableMCPOauthFlow) (string, error) {
	if flow.Status != "pending" {
		return "", fmt.Errorf("oauth flow %s is %s: %w", flow.ID, flow.Status, schemas.ErrOAuth2FlowNotPending)
	}
	if time.Now().After(flow.ExpiresAt) {
		return "", fmt.Errorf("oauth flow %s: %w", flow.ID, schemas.ErrOAuth2FlowExpired)
	}
	templateConfig, err := p.configStore.GetOauthConfigByID(ctx, flow.OauthConfigID)
	if err != nil {
		return "", fmt.Errorf("failed to load template oauth config: %w", err)
	}
	if templateConfig == nil {
		return "", schemas.ErrOAuth2ConfigNotFound
	}
	redirectURI := flow.RedirectURI
	if redirectURI == "" {
		redirectURI = templateConfig.RedirectURI
	}
	// An agent's client only changes through its registration writes, so it
	// neither follows MCP's client metadata document nor rebinds its issuer.
	if flow.Upstream().Kind == schemas.UpstreamKindMCPClient {
		if templateConfig, err = p.followClientMetadataDocument(ctx, templateConfig, flow.MCPClientID, redirectURI); err != nil {
			return "", err
		}
		// Checked here, as the sign-in starts, not when the flow is created during a tool call.
		if templateConfig, err = p.bindAuthorizationServer(ctx, templateConfig, flow.MCPClientID, redirectURI); err != nil {
			return "", err
		}
	}
	if flow.Issuer != templateConfig.Issuer || flow.IssParameterSupported != templateConfig.IssParameterSupported {
		// Only the issuer is written: a renewal during discovery gave the row a new state and verifier.
		recorded, err := p.configStore.RecordOAuthFlowIssuer(ctx, flow.ID, flow.State, templateConfig.Issuer, templateConfig.IssParameterSupported)
		if err != nil {
			return "", err
		}
		if !recorded {
			return "", fmt.Errorf("oauth flow %s was renewed or completed during sign-in: %w", flow.ID, schemas.ErrOAuth2FlowNotPending)
		}
	}
	// Recompute the PKCE challenge from the stored verifier (deterministic).
	hash := sha256.Sum256([]byte(flow.CodeVerifier))
	codeChallenge := base64.RawURLEncoding.EncodeToString(hash[:])

	scopes, err := templateConfig.ScopeList()
	if err != nil {
		return "", fmt.Errorf("failed to parse oauth scopes for flow %s: %w", flow.ID, err)
	}
	if err := ValidateAuthorizeURL(templateConfig.AuthorizeURL); err != nil {
		return "", fmt.Errorf("oauth flow %s: %w: %w", flow.ID, ErrInvalidAuthorizeURL, err)
	}
	return p.buildAuthorizeURLWithPKCE(
		templateConfig.AuthorizeURL,
		templateConfig.GetResolvedClientID(),
		redirectURI,
		flow.State,
		codeChallenge,
		scopes,
		strings.TrimSpace(templateConfig.Resource),
	), nil
}

// buildAuthorizeURLWithPKCE constructs the OAuth authorization URL with PKCE
// parameters, preserving any query params already present on the stored
// authorizeURL. Naive "authorizeURL + ?" + params.Encode() concatenation
// would produce malformed URLs like "...?existing=1?response_type=code" when
// the provider's stored URL is already parameterized.
func (p *OAuth2Provider) buildAuthorizeURLWithPKCE(authorizeURL, clientID, redirectURI, state, codeChallenge string, scopes []string, resource string) string {
	parsed, err := url.Parse(authorizeURL)
	if err != nil {
		// Fall back to the naive form rather than dropping the auth URL —
		// callers expect a non-empty return. The OAuth provider will reject
		// a malformed URL, which is the same end state as not redirecting.
		params := url.Values{}
		params.Set("response_type", "code")
		params.Set("client_id", clientID)
		params.Set("redirect_uri", redirectURI)
		params.Set("state", state)
		params.Set("code_challenge", codeChallenge)
		params.Set("code_challenge_method", "S256")
		if len(scopes) > 0 {
			params.Set("scope", strings.Join(scopes, " "))
		}
		if resource != "" {
			params.Set("resource", resource)
		}
		return authorizeURL + "?" + params.Encode()
	}
	q := parsed.Query()
	q.Set("response_type", "code")
	q.Set("client_id", clientID)
	q.Set("redirect_uri", redirectURI)
	q.Set("state", state)
	q.Set("code_challenge", codeChallenge)
	q.Set("code_challenge_method", "S256") // SHA-256 hashing
	if len(scopes) > 0 {
		q.Set("scope", strings.Join(scopes, " "))
	}
	if resource != "" {
		q.Set("resource", resource)
	}
	parsed.RawQuery = q.Encode()
	return parsed.String()
}

// exchangeCodeForTokensWithPKCE exchanges authorization code for access/refresh tokens with PKCE verifier
func (p *OAuth2Provider) exchangeCodeForTokensWithPKCE(ctx context.Context, tokenURL, code, clientID, clientSecret, redirectURI, codeVerifier, resource string) (*schemas.OAuth2TokenExchangeResponse, error) {
	data := url.Values{}
	data.Set("grant_type", "authorization_code")
	data.Set("code", code)
	data.Set("redirect_uri", redirectURI)
	data.Set("client_id", clientID)
	data.Set("code_verifier", codeVerifier) // PKCE verifier
	if resource != "" {
		data.Set("resource", resource)
	}

	// Only include client_secret if provided (optional for public clients with PKCE)
	if clientSecret != "" {
		data.Set("client_secret", clientSecret)
	}

	return p.callTokenEndpoint(ctx, tokenURL, data)
}

// exchangeRefreshToken exchanges refresh token for new access token
func (p *OAuth2Provider) exchangeRefreshToken(ctx context.Context, tokenURL, clientID, clientSecret, refreshToken, resource string) (*schemas.OAuth2TokenExchangeResponse, error) {
	data := url.Values{}
	data.Set("grant_type", "refresh_token")
	data.Set("refresh_token", refreshToken)
	data.Set("client_id", clientID)
	if resource != "" {
		data.Set("resource", resource)
	}
	// Only include client_secret when there is one, matching
	// exchangeCodeForTokensWithPKCE. A dynamically registered public client
	// (token_endpoint_auth_method "none", the only method some MCP
	// authorization servers offer) has no secret; sending an empty
	// client_secret= would present a client_secret_post authentication
	// attempt with a wrong secret, which a strict server answers with
	// invalid_client, and a 401 there flips the token row to needs_reauth
	// even though the refresh token itself is perfectly good.
	if clientSecret != "" {
		data.Set("client_secret", clientSecret)
	}

	return p.callTokenEndpoint(ctx, tokenURL, data)
}

// PermanentOAuthError indicates the OAuth provider rejected the request in a way
// that requires user re-authorization (e.g. revoked refresh token, invalid_grant).
// Distinct from transient network failures which should be retried.
type PermanentOAuthError struct {
	StatusCode int
	Body       string
}

func (e *PermanentOAuthError) Error() string {
	return fmt.Sprintf("permanent oauth error (status %d): %s", e.StatusCode, e.Body)
}

// TokenEndpointError is a token response that was neither a token nor a refusal
// classified as permanent. Body is the raw response, up to the read cap.
type TokenEndpointError struct {
	StatusCode int
	Body       string
}

func (e *TokenEndpointError) Error() string {
	if e.StatusCode == http.StatusOK {
		return "token response missing access_token, body: " + e.Body
	}
	return fmt.Sprintf("token request failed with status %d: %s", e.StatusCode, e.Body)
}

// Is matches schemas.ErrTokenExchangeRefused when the endpoint refused the
// request with a 4xx that no retry of the same request can change.
func (e *TokenEndpointError) Is(target error) bool {
	return target == schemas.ErrTokenExchangeRefused &&
		e.StatusCode >= 400 && e.StatusCode < 500 &&
		classifyTokenRejection(e.StatusCode, []byte(e.Body)) == rejectionRequest
}

// tokenRejection is how callTokenEndpoint treats a response that carried no
// access token.
type tokenRejection int

const (
	rejectionRequest   tokenRejection = iota // request or config bug: fail fast, mark nothing
	rejectionTransient                       // retry with backoff
	rejectionGrant                           // the grant is dead: the holder must re-authorize
	rejectionClient                          // the client's credentials were refused
)

// oauthErrorAliases maps non-standard token endpoint error codes onto their
// RFC 6749 §5.2 equivalents (plus the RFC's temporarily_unavailable and
// server_error), so classification only ever reasons about RFC codes.
var oauthErrorAliases = map[string]string{
	// Slack, which answers HTTP 200 with {"ok":false,"error":...}:
	// https://docs.slack.dev/reference/methods/oauth.v2.user.access
	"invalid_refresh_token":   "invalid_grant",
	"token_revoked":           "invalid_grant",
	"token_expired":           "invalid_grant",
	"invalid_auth":            "invalid_grant",
	"account_inactive":        "invalid_grant",
	"access_denied":           "invalid_grant",
	"team_access_not_granted": "invalid_grant",
	"bad_client_secret":       "invalid_client",
	"invalid_client_id":       "invalid_client",
	"app_not_admin_approved":  "unauthorized_client",
	"ratelimited":             "temporarily_unavailable",
	"service_unavailable":     "temporarily_unavailable",
	"request_timeout":         "temporarily_unavailable",
	"internal_error":          "server_error",
	"fatal_error":             "server_error",

	// GitHub: https://docs.github.com/en/apps/oauth-apps/building-oauth-apps/refreshing-user-access-tokens
	"bad_refresh_token": "invalid_grant",
}

// parseOAuthErrorBody returns the error and error_description of a token
// endpoint response body, JSON or form-encoded, or "" for each when absent.
func parseOAuthErrorBody(body []byte) (code, description string) {
	var oauthErr struct {
		Error            string `json:"error"`
		ErrorDescription string `json:"error_description"`
	}
	if json.Unmarshal(body, &oauthErr) == nil {
		return oauthErr.Error, oauthErr.ErrorDescription
	}
	if form, err := url.ParseQuery(string(body)); err == nil {
		return form.Get("error"), form.Get("error_description")
	}
	return "", ""
}

// classifyTokenRejection decides how to treat a token endpoint response that
// carried no access token. The error code decides when there is a recognised
// one, whatever HTTP status carries it (Slack sends 200, Atlassian's v2
// server 403); the status decides otherwise.
func classifyTokenRejection(status int, body []byte) tokenRejection {
	code, _ := parseOAuthErrorBody(body)
	if alias, ok := oauthErrorAliases[code]; ok {
		code = alias
	}
	switch code {
	case "invalid_grant":
		return rejectionGrant
	case "invalid_client", "unauthorized_client":
		return rejectionClient
	case "temporarily_unavailable", "server_error":
		return rejectionTransient
	}
	switch {
	case status == http.StatusUnauthorized:
		return rejectionClient
	case status >= 500, status == http.StatusTooManyRequests, status == http.StatusRequestTimeout:
		return rejectionTransient
	case status == http.StatusOK, status == http.StatusBadRequest, code != "":
		return rejectionRequest
	default:
		// An unexplained 4xx such as a proxy's 403 page: retry, as before.
		return rejectionTransient
	}
}

// refreshRejectionReason is what gets recorded on the token row when a
// refresh is permanently rejected: the HTTP status the provider answered
// with plus the standard OAuth error and error_description from its body
// (RFC 6749 §5.2), and nothing else from the body, which may be an error
// page. It is what lets an admin tell "the grant was revoked" from "the
// client is no longer authorized" without reading the provider's logs.
func refreshRejectionReason(permErr *PermanentOAuthError) string {
	code, description := parseOAuthErrorBody([]byte(permErr.Body))
	if code == "" {
		return fmt.Sprintf("provider rejected the refresh (HTTP %d)", permErr.StatusCode)
	}
	if description == "" {
		return fmt.Sprintf("provider rejected the refresh (HTTP %d, %s)", permErr.StatusCode, code)
	}
	return fmt.Sprintf("provider rejected the refresh (HTTP %d, %s: %s)", permErr.StatusCode, code, description)
}

// inactiveTokenError is the error every access-token lookup returns for a
// row whose Status is not 'active'. It carries the row's StatusReason when
// one was recorded, so the message a failed connect or check ends up
// storing on the client says what the provider actually said.
func inactiveTokenError(token *tables.TableMCPOauthToken) error {
	if token.StatusReason != "" {
		return fmt.Errorf("oauth token is not active, status: %s (%s): %w", token.Status, token.StatusReason, schemas.ErrOAuth2TokenExpired)
	}
	return fmt.Errorf("oauth token is not active, status: %s: %w", token.Status, schemas.ErrOAuth2TokenExpired)
}

// sleepIfNotLastAttempt waits with exponential backoff between retry attempts.
// No-ops on the final attempt to avoid sleeping before returning an error.
// Respects context cancellation so worker shutdown is not delayed.
func sleepIfNotLastAttempt(ctx context.Context, attempt int, baseDelay time.Duration) {
	if attempt < maxTokenRetries-1 {
		select {
		case <-time.After(time.Duration(1<<attempt) * baseDelay):
		case <-ctx.Done():
		}
	}
}

// requirePublicTargetFor resolves the destination policy for an OAuth request
// made on behalf of upstream. An agent uses its registration's
// RequirePublicTarget. An MCP client uses its own, found by its ID, else by the
// oauth config it links to, else from the pending client a UI-created config
// carries until its first authorization completes. Anything unresolvable is
// public-only.
func (p *OAuth2Provider) requirePublicTargetFor(ctx context.Context, upstream schemas.UpstreamRef, oauthConfig *tables.TableOauthConfig) bool {
	if upstream.Kind == schemas.UpstreamKindAgent {
		registration, err := p.configStore.GetAgentRegistration(ctx, upstream.ID)
		if err != nil || registration == nil {
			return true
		}
		return registration.RequirePublicTarget
	}
	if mcpClientID := upstream.ID; mcpClientID != "" {
		client, err := p.configStore.GetMCPClientByID(ctx, mcpClientID)
		if client != nil && err == nil {
			return client.RequirePublicTarget
		}
		if err != nil && !errors.Is(err, configstore.ErrNotFound) {
			return true
		}
	}
	if oauthConfig == nil {
		return true
	}
	client, err := p.configStore.GetMCPClientByOauthConfigID(ctx, oauthConfig.ID)
	if client != nil && err == nil {
		return client.RequirePublicTarget
	}
	if err != nil && !errors.Is(err, configstore.ErrNotFound) {
		return true
	}
	if oauthConfig.MCPClientConfigJSON != nil && *oauthConfig.MCPClientConfigJSON != "" {
		var pending schemas.MCPClientConfig
		if err := json.Unmarshal([]byte(*oauthConfig.MCPClientConfigJSON), &pending); err == nil {
			return pending.RequirePublicTarget
		}
	}
	return true
}

// tokenRequestOption adjusts a token endpoint request before it is sent.
type tokenRequestOption func(*http.Request)

// withBasicClientAuth sends client credentials with HTTP Basic, each half
// form-encoded first as RFC 6749 §2.3.1 requires.
func withBasicClientAuth(clientID, secret string) tokenRequestOption {
	return func(req *http.Request) {
		req.SetBasicAuth(url.QueryEscape(clientID), url.QueryEscape(secret))
	}
}

// callTokenEndpoint makes a POST request to the OAuth token endpoint with retry logic.
// A response without an access token is classified by classifyTokenRejection:
// transient ones are retried up to maxTokenRetries times with exponential
// backoff, and dead grants or refused clients are returned as PermanentOAuthError.
func (p *OAuth2Provider) callTokenEndpoint(ctx context.Context, tokenURL string, data url.Values, opts ...tokenRequestOption) (*schemas.OAuth2TokenExchangeResponse, error) {
	client := newOAuthDiscoveryHTTPClient(ctx, networkTimeout)
	var lastErr error

	for attempt := range maxTokenRetries {
		req, err := http.NewRequestWithContext(requestContext(ctx), "POST", tokenURL, strings.NewReader(data.Encode()))
		if err != nil {
			return nil, fmt.Errorf("failed to create request: %w", err)
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Accept", "application/json")
		for _, opt := range opts {
			opt(req)
		}

		resp, err := client.Do(req)
		if err != nil {
			// Propagate context cancellation immediately — no point retrying.
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			// Transport error (DNS failure, timeout, connection refused) — retry
			lastErr = fmt.Errorf("token request failed: %w", err)
			sleepIfNotLastAttempt(ctx, attempt, p.retryBaseDelay)
			continue
		}

		// Capped read: an OAuth token endpoint response is normally a small
		// JSON object, but nothing stops a misconfigured or malicious
		// endpoint from streaming an unbounded body — matching the 512KB cap
		// core/providers/utils/largeresponse.go uses for error bodies.
		body, err := io.ReadAll(io.LimitReader(resp.Body, maxTokenEndpointResponseBytes))
		resp.Body.Close()
		if err != nil {
			lastErr = fmt.Errorf("failed to read response: %w", err)
			sleepIfNotLastAttempt(ctx, attempt, p.retryBaseDelay)
			continue
		}

		if resp.StatusCode == http.StatusOK {
			// Try to parse as JSON first
			var tokenResponse schemas.OAuth2TokenExchangeResponse
			if err := json.Unmarshal(body, &tokenResponse); err != nil {
				// Fall back to URL-encoded form data (GitHub's OAuth endpoint returns this format)
				formValues, parseErr := url.ParseQuery(string(body))
				if parseErr != nil {
					return nil, fmt.Errorf("failed to parse token response as JSON or form data: JSON error: %w, form error: %v", err, parseErr)
				}
				tokenResponse.AccessToken = formValues.Get("access_token")
				tokenResponse.RefreshToken = formValues.Get("refresh_token")
				tokenResponse.TokenType = formValues.Get("token_type")
				tokenResponse.Scope = formValues.Get("scope")
				if expiresIn := formValues.Get("expires_in"); expiresIn != "" {
					fmt.Sscanf(expiresIn, "%d", &tokenResponse.ExpiresIn)
				}
			}
			if tokenResponse.AccessToken != "" {
				return &tokenResponse, nil
			}
		}

		// No access token: a rejection, whatever the status.
		switch classifyTokenRejection(resp.StatusCode, body) {
		case rejectionGrant, rejectionClient:
			// Client rejections are treated as re-authorization for now;
			// re-auth is the only recovery the token row offers.
			return nil, &PermanentOAuthError{StatusCode: resp.StatusCode, Body: string(body)}
		case rejectionTransient:
			lastErr = &TokenEndpointError{StatusCode: resp.StatusCode, Body: string(body)}
			sleepIfNotLastAttempt(ctx, attempt, p.retryBaseDelay)
			continue
		default:
			return nil, &TokenEndpointError{StatusCode: resp.StatusCode, Body: string(body)}
		}
	}

	return nil, fmt.Errorf("token request failed after %d attempts: %w", maxTokenRetries, lastErr)
}

// generateSecureRandomString generates a cryptographically secure random string
func generateSecureRandomString(length int) (string, error) {
	bytes := make([]byte, length)
	if _, err := rand.Read(bytes); err != nil {
		return "", err
	}
	return base64.URLEncoding.EncodeToString(bytes)[:length], nil
}

// ---------- Per-User OAuth Methods ----------

// InitiateUserOAuthFlow creates or refreshes the per-user OAuth flow row for a
// given (mode, identity, mcp_client) binding and returns the auth landing URL.
//
// Determinism: there is exactly one flow row per binding. If one already exists
// (from a prior auth attempt), it's updated in place — fresh CSRF state, fresh
// PKCE verifier, status reset to 'pending'. Otherwise a new row is inserted.
// Reauth never duplicates rows; revoke deletes them.
//
// The function errors out cleanly on any misconfig (missing identity, unknown
// mode, missing template config) — no fallbacks, no generated identities.
func (p *OAuth2Provider) InitiateUserOAuthFlow(ctx context.Context, oauthConfigID string, mcpClientID string, redirectURI string, flowMode schemas.MCPAuthMode, origin string) (*schemas.OAuth2FlowInitiation, string, error) {
	return p.initiateUserOAuthFlow(ctx, oauthConfigID, schemas.MCPClientRef(mcpClientID), redirectURI, flowMode, origin, false)
}

// initiateUserOAuthFlow is InitiateUserOAuthFlow for any upstream: it starts,
// or restarts in place, the caller's pending sign-in for upstream. With
// keepPendingAttempt, a pending attempt that has not expired, for the same
// client and redirect, keeps its state, PKCE verifier and expiry, so a
// callback for the sign-in already under way still completes.
func (p *OAuth2Provider) initiateUserOAuthFlow(ctx context.Context, oauthConfigID string, upstream schemas.UpstreamRef, redirectURI string, flowMode schemas.MCPAuthMode, origin string, keepPendingAttempt bool) (*schemas.OAuth2FlowInitiation, string, error) {
	// 1. Load template OAuth config.
	templateConfig, err := p.configStore.GetOauthConfigByID(ctx, oauthConfigID)
	if err != nil {
		return nil, "", fmt.Errorf("failed to load template oauth config: %w", err)
	}
	if templateConfig == nil {
		return nil, "", schemas.ErrOAuth2ConfigNotFound
	}

	// 2. Resolve identity from context for the given mode. Required (no
	//    fallbacks). Each mode populates exactly one of (vkId, uid, sessionID).
	var (
		vkId, uid           *string
		sessionID, lookupID string
	)
	switch flowMode {
	case schemas.MCPAuthModeUser:
		v, _ := ctx.Value(schemas.BifrostContextKeyUserID).(string)
		if v == "" {
			return nil, "", fmt.Errorf("user-mode flow requires a user identity in context")
		}
		uid = &v
		lookupID = v
	case schemas.MCPAuthModeVK:
		v, _ := ctx.Value(schemas.BifrostContextKeyGovernanceVirtualKeyID).(string)
		if v == "" {
			return nil, "", fmt.Errorf("vk-mode flow requires a resolved virtual key in context")
		}
		vkId = &v
		lookupID = v
	case schemas.MCPAuthModeSession:
		v, _ := ctx.Value(schemas.BifrostContextKeyMCPSessionID).(string)
		if v == "" {
			return nil, "", fmt.Errorf("session-mode flow requires x-bf-mcp-session-id in context")
		}
		sessionID = v
		lookupID = v
	case schemas.MCPAuthModeAdmin:
		// No identity dimension, a shared credential's reauth is scoped to
		// the MCP client alone (see GetOauthUserSessionByModeIdentityAndUpstream's
		// admin branch). lookupID stays "" and vkId/uid/sessionID all stay
		// nil/empty; the row this creates/reuses is found again purely by
		// (flow_mode='admin', mcp_client_id).
	default:
		return nil, "", fmt.Errorf("unknown auth mode for flow: %s", flowMode)
	}

	// 3. Generate fresh CSRF state + PKCE verifier for this attempt.
	state, err := generateSecureRandomString(32)
	if err != nil {
		return nil, "", fmt.Errorf("failed to generate state token: %w", err)
	}
	codeVerifier, _, err := GeneratePKCEChallenge()
	if err != nil {
		return nil, "", fmt.Errorf("failed to generate PKCE challenge: %w", err)
	}
	expiresAt := time.Now().Add(15 * time.Minute)

	// 4. Single canonical lookup: one flow row per (mode, identity, mcp_client).
	//
	//    Only treat a 'pending' hit as reusable. A 'claiming' row means an
	//    upstream callback is mid-flight for this binding — rotating its
	//    state/PKCE here would invalidate that callback's state token and
	//    leave the user with an "OAuth flow not found" error. Falling through
	//    to insert a fresh row lets both flows complete independently.
	var existing *tables.TableMCPOauthFlow
	found, lookupErr := p.configStore.GetOauthUserSessionByModeIdentityAndUpstream(ctx, flowMode, lookupID, upstream)
	if lookupErr != nil {
		return nil, "", fmt.Errorf("failed to look up existing flow row: %w", lookupErr)
	}
	if found != nil && found.Status == "pending" {
		existing = found
	}

	var rowID string
	if existing != nil {
		// Reauth path: update the same row in place. Identity columns already
		// match (we looked them up); only rotate the OAuth-dance fields, and
		// only while the row is still pending with the state read above. A
		// callback that claimed it meanwhile keeps it, and this attempt gets a
		// row of its own below.
		// The new row below takes the fresh values: the pending ones stay with the claimed row.
		renew := func(attemptState, attemptVerifier string, attemptExpiresAt time.Time) (bool, error) {
			return p.configStore.RenewOAuthFlowAttempt(ctx, existing.ID, existing.State, &tables.TableMCPOauthFlow{
				OauthConfigID:         oauthConfigID,
				State:                 attemptState,
				RedirectURI:           redirectURI,
				CodeVerifier:          attemptVerifier,
				ExpiresAt:             attemptExpiresAt,
				Issuer:                templateConfig.Issuer,
				IssParameterSupported: templateConfig.IssParameterSupported,
				// This attempt starts where its caller is, not where an earlier one did.
				Origin: origin,
			})
		}
		attemptState, attemptVerifier, attemptExpiresAt := state, codeVerifier, expiresAt
		keep := keepPendingAttempt && existing.OauthConfigID == oauthConfigID && existing.RedirectURI == redirectURI && existing.ExpiresAt.After(time.Now())
		if keep {
			// A kept attempt that names no origin leaves the stored one: the renewal keeps its state.
			attemptState, attemptVerifier, attemptExpiresAt = existing.State, existing.CodeVerifier, existing.ExpiresAt
		}
		renewed, err := renew(attemptState, attemptVerifier, attemptExpiresAt)
		if err == nil && !renewed && keep {
			// The kept attempt expired before the write, or a callback claimed it: renew with a
			// fresh attempt, which a claimed row refuses as well.
			attemptState, attemptVerifier, attemptExpiresAt = state, codeVerifier, expiresAt
			renewed, err = renew(attemptState, attemptVerifier, attemptExpiresAt)
		}
		if err != nil {
			return nil, "", fmt.Errorf("failed to update flow row for reauth: %w", err)
		}
		if renewed {
			rowID = existing.ID
			state, codeVerifier, expiresAt = attemptState, attemptVerifier, attemptExpiresAt
		}
	}
	if rowID == "" {
		// First-time auth: insert a new row. SessionID is populated only for
		// session-mode (the caller's x-bf-mcp-session-id); vk/user-mode rows
		// have an empty SessionID — their identity lives in virtual_key_id /
		// user_id.
		row := &tables.TableMCPOauthFlow{
			ID:            uuid.New().String(),
			OauthConfigID: oauthConfigID,
			State:         state,
			RedirectURI:   redirectURI,
			CodeVerifier:  codeVerifier,
			SessionID:     sessionID,
			VirtualKeyID:  vkId,
			UserID:        uid,
			FlowMode:      string(flowMode),
			Status:        "pending",
			ExpiresAt:     expiresAt,
			Origin:        origin,

			Issuer:                templateConfig.Issuer,
			IssParameterSupported: templateConfig.IssParameterSupported,
		}
		row.SetUpstream(upstream)
		if err := p.configStore.CreateOauthUserSession(ctx, row); err != nil {
			return nil, "", fmt.Errorf("failed to create flow row: %w", err)
		}
		rowID = row.ID
	}
	sessionID = rowID

	// Frontend URL the user (or their teammate) opens in a browser. The
	// upstream provider URL is reconstructed on demand by the /flows/:id/start
	// endpoint using the stored CSRF state + PKCE verifier — we don't pin it
	// here so the row stays the single source of truth for those fields.
	//
	// Derive the Bifrost base URL from the OAuth callback redirect URI passed
	// in by the caller — it always has the shape "{base}/api/oauth/callback".
	// Flow ID rides as a query param to match the flat-route convention used
	// elsewhere in the dashboard UI.
	frontendURL := strings.TrimSuffix(redirectURI, "/api/oauth/callback") + "/workspace/mcp-sessions/auth?flow=" + sessionID

	// Mint a mcp_auth temp token bound to this flow's row ID and embed it in
	// the URL as a fragment so a browser hitting the auth page without a
	// dashboard session can still call the per-user flow endpoints. The
	// fragment never leaves the browser (not in server logs, not in the
	// upstream-OAuth Referer), unlike a query param.
	//
	// User-mode flows skip the mint: the handler-side identity gate requires
	// caller's user_id to match flow.UserID, which is only populated by normal
	// SCIM enforcement on the auth-page route. Minting a temp token would
	// route the request through the temp-token middleware branch that
	// bypasses cookie resolution, leaving caller user_id empty and the gate
	// would 403 even legitimate users. VK and session-mode flows are
	// intentionally shareable and continue to mint.
	//
	// Admin-mode flows skip the mint too: this flow is always admin-initiated
	// from an authenticated dashboard session (the MCP client reauthorize
	// endpoint), never a shareable magic link, there is no
	// caller-without-a-session case to support here, unlike vk/session-mode.
	if svc := p.tempTokenService(); svc != nil && p.mcpTempTokenAuthEnabled() && flowMode != schemas.MCPAuthModeUser && flowMode != schemas.MCPAuthModeAdmin {
		ttl := time.Until(expiresAt)
		if ttl > 0 {
			plaintext, mintErr := svc.Mint(ctx, temptoken.MCPAuthScopeName, sessionID, ttl)
			if mintErr != nil {
				logger.Warn("Failed to mint mcp_auth temp token for flow %s: %v (link still usable for dashboard-authenticated callers)", sessionID, mintErr)
			} else {
				frontendURL = frontendURL + "#t=" + plaintext
			}
		}
	}

	logger.Debug("Per-user OAuth flow initiated: session_id=%s, %s=%s", sessionID, upstream.Kind, upstream.ID)

	return &schemas.OAuth2FlowInitiation{
		OauthConfigID: oauthConfigID,
		AuthorizeURL:  frontendURL,
		State:         state,
		ExpiresAt:     expiresAt,
	}, sessionID, nil
}

// The two ReregisterDynamicClient failures a caller can do something about.
// Everything else it returns (a config that would not load, stored scopes that
// would not parse, a registration endpoint that could not be reached or fell
// over, a replacement that could not be persisted) is Bifrost's or the
// network's problem, and an HTTP caller should hear about it as a 5xx rather
// than be told its own request was wrong.
//
// Declared here rather than beside the OAuth2 sentinels in core/schemas because
// nothing outside the registration path produces or consumes them.
var (
	// ErrDynamicRegistrationUnavailable means the config has no registration
	// endpoint to ask. Fixable by setting a registration_url, or by
	// reauthorizing with the stored client instead. Worded as the first clause
	// of the message it has always produced, so wrapping it leaves that
	// message byte-for-byte what it was.
	ErrDynamicRegistrationUnavailable = errors.New("this MCP server's OAuth provider has no registration endpoint, so a new client cannot be registered")

	// ErrDynamicRegistrationRejected means the provider answered the
	// registration request with a 4xx: it understood the request and refused
	// it (registration closed to anonymous clients, metadata it will not
	// accept). A 5xx is deliberately not this: the provider failing is not the
	// provider saying no.
	ErrDynamicRegistrationRejected = errors.New("the oauth provider rejected the registration request")

	// ErrClientMetadataDocumentWithClientID means use_client_metadata_document was set with a client_id:
	// the document's URL is the client_id, so the two cannot both apply.
	ErrClientMetadataDocumentWithClientID = errors.New("use_client_metadata_document cannot be combined with a client_id")

	// ErrClientMetadataDocumentUnavailable means use_client_metadata_document was set but Bifrost's
	// document is not at an address an authorization server can fetch (public HTTPS, not loopback).
	ErrClientMetadataDocumentUnavailable = errors.New("the client metadata document needs Bifrost on a public HTTPS address: set the MCP external URL, or host the document yourself with the client metadata document URL")

	// ErrOAuthDiscoveryFailed means the authorization endpoints could not be discovered from the MCP
	// server, so the caller has to provide them in the OAuth config.
	ErrOAuthDiscoveryFailed = errors.New("OAuth discovery failed")

	// ErrInvalidAuthorizeURL means the OAuth config's authorize URL is not an absolute http(s) URL
	// with a host, so a browser cannot be sent to it.
	ErrInvalidAuthorizeURL = errors.New("invalid authorize_url")
)

// ReregisterDynamicClient obtains a fresh client_id (and secret, if the
// provider issues one) from the config's RFC 7591 registration endpoint and
// writes it over the stored credentials in place. Returns the client_id it
// replaced and the one it installed, so the caller can report the swap, and
// whether anything was actually rotated, so the caller can invalidate what it
// holds in memory exactly when the stored tokens were invalidated (see below).
//
// redirectURI is the one the consent following this call will present. Pass
// the same value that goes to InitiateUserOAuthFlow; "" falls back to the URI
// stored at bootstrap.
//
// This is the recovery path for an authorization server that no longer
// recognises the client_id it issued through dynamic registration — a
// registry that did not survive a restart, or a client an admin revoked
// upstream. Once that happens the stored client_id is rejected at the token
// endpoint on every refresh AND at the authorize endpoint on every
// reauthorization, so redoing consent with it cannot recover the connection;
// only a new registration can. Deliberately operator-invoked rather than
// triggered off the provider's error response: authorization servers do not
// report the RFC 6749 error codes consistently enough to decide credential
// replacement on, and silently discarding a client_id an admin set by hand
// would be worse than leaving it in place.
//
// Persisted through RotateMCPOAuthConfig, which cascades every token bound to
// this config to needs_reauth in the same transaction. That cascade is the
// point, not a side effect: tokens issued to the previous client_id cannot be
// refreshed once it is replaced, and on a per_user_oauth server that means
// every end user's credential, not just the admin's. A provider that answers
// with the client_id it already issued rotates nothing and cascades nothing.
func (p *OAuth2Provider) ReregisterDynamicClient(ctx context.Context, oauthConfigID, redirectURI string) (previousClientID, newClientID string, rotated bool, err error) {
	templateConfig, err := p.configStore.GetOauthConfigByID(ctx, oauthConfigID)
	if err != nil {
		return "", "", false, fmt.Errorf("failed to load template oauth config: %w", err)
	}
	if templateConfig == nil {
		return "", "", false, schemas.ErrOAuth2ConfigNotFound
	}

	registrationURL := ""
	if templateConfig.RegistrationURL != nil {
		registrationURL = strings.TrimSpace(*templateConfig.RegistrationURL)
	}
	if registrationURL == "" {
		return "", "", false, fmt.Errorf("%w: reauthorize with the stored client_id instead, or set a registration_url", ErrDynamicRegistrationUnavailable)
	}

	scopes, err := templateConfig.ScopeList()
	if err != nil {
		return "", "", false, fmt.Errorf("failed to parse stored oauth scopes for config %s: %w", oauthConfigID, err)
	}

	// The URI the consent behind this registration will present, not the one
	// stored at bootstrap: the provider checks an authorize request against
	// what THIS client was registered with, and the two only agree while the
	// external URL is what it was back then. A caller with no request to
	// derive one from passes "" and gets the stored URI.
	if strings.TrimSpace(redirectURI) == "" {
		redirectURI = templateConfig.RedirectURI
	}

	ctx = withRequirePublicTarget(ctx, p.requirePublicTargetFor(ctx, schemas.MCPClientRef(""), templateConfig))
	clientID, clientSecret, err := registerDynamicClient(ctx, registrationURL, redirectURI, scopes, p.ClientIdentity())
	if err != nil {
		return "", "", false, fmt.Errorf("dynamic client registration failed: %w", err)
	}

	previousClientID = templateConfig.GetResolvedClientID()
	fields := configstore.MCPOAuthConfigFields{
		ClientID:        clientID,
		ClientSecret:    clientSecret,
		AuthorizeURL:    templateConfig.AuthorizeURL,
		TokenURL:        templateConfig.TokenURL,
		RegistrationURL: registrationURL,
		Resource:        templateConfig.Resource,
		Scopes:          scopes,

		Issuer:                templateConfig.Issuer,
		IssParameterSupported: templateConfig.IssParameterSupported,
		DynamicallyRegistered: true,
	}
	rotated, err = p.configStore.RotateMCPOAuthConfig(ctx, templateConfig, fields)
	if err != nil {
		return "", "", false, fmt.Errorf("failed to persist the newly registered oauth client: %w", err)
	}

	newClientID = clientID.GetValue()
	logger.Warn("registered a new OAuth client for config %s: client_id %s replaces %s; tokens issued under the previous client must re-authenticate",
		oauthConfigID, newClientID, previousClientID)
	return previousClientID, newClientID, rotated, nil
}

// CompleteUserOAuthFlow handles the OAuth callback for a per-user flow.
// It looks up the session by state, exchanges code for tokens, stores them, and
// returns the caller and MCP client the token was stored for, as the flow row
// recorded them.
func (p *OAuth2Provider) CompleteUserOAuthFlow(ctx context.Context, state string, code string) (*schemas.UserOAuthCompletion, error) {
	// Atomically claim session by state to prevent concurrent callback races
	session, err := p.configStore.ClaimOauthUserSessionByState(ctx, state)
	if err != nil {
		return nil, fmt.Errorf("failed to claim per-user oauth session: %w", err)
	}
	if session == nil {
		// State not found or already claimed — not a per-user session
		return nil, schemas.ErrOAuth2NotPerUserSession
	}

	// Check expiry. Flow rows are deleted on every terminal transition
	// (authorized / failed / expired) so the table doesn't accumulate
	// dead rows. The UI sees 404 on flow-detail and renders "expired
	// or already completed" — no audit trail to preserve here.
	if time.Now().After(session.ExpiresAt) {
		p.cleanupFlow(ctx, session.ID)
		return nil, fmt.Errorf("per-user oauth flow expired")
	}

	// Load template OAuth config for token_url, client_id, etc. Split the
	// nil-config case from a real lookup failure — otherwise wrapping a nil
	// error with %w produces a useless "%!w(<nil>)" string and the real cause
	// (config row missing) is hidden.
	templateConfig, err := p.configStore.GetOauthConfigByID(ctx, session.OauthConfigID)
	if err != nil {
		p.cleanupFlow(ctx, session.ID)
		return nil, fmt.Errorf("failed to load template oauth config: %w", err)
	}
	if templateConfig == nil {
		_ = p.configStore.DeleteOauthUserSession(ctx, session.ID)
		return nil, schemas.ErrOAuth2ConfigNotFound
	}
	if err := checkFlowAuthorizationServer(session, templateConfig); err != nil {
		p.cleanupFlow(ctx, session.ID)
		return nil, err
	}
	// Exchange code for tokens with PKCE verifier
	// Use the redirect URI stored in the session (same one used in authorize step)
	// to satisfy OAuth spec requirement that redirect_uri must match
	redirectURI := session.RedirectURI
	if redirectURI == "" {
		redirectURI = templateConfig.RedirectURI
	}
	ctx = withRequirePublicTarget(ctx, p.requirePublicTargetFor(ctx, session.Upstream(), templateConfig))
	tokenResponse, err := p.exchangeCodeForTokensWithPKCE(
		ctx,
		templateConfig.TokenURL,
		code,
		templateConfig.GetResolvedClientID(),
		templateConfig.GetResolvedClientSecret(),
		redirectURI,
		session.CodeVerifier,
		strings.TrimSpace(templateConfig.Resource),
	)
	if err != nil {
		p.cleanupFlow(ctx, session.ID)
		return nil, fmt.Errorf("per-user token exchange failed: %w", err)
	}

	// SessionID is carried from the flow row as-is: populated for session-mode
	// flows (the caller's x-bf-mcp-session-id) and empty for vk/user-mode.
	// No fallback generation — identity for vk/user lives in their own columns.
	sessionID := session.SessionID

	// Parse scopes
	var scopes []string
	if tokenResponse.Scope != "" {
		scopes = strings.Split(tokenResponse.Scope, " ")
	}
	scopesJSON, _ := json.Marshal(scopes)

	// Resolve identity columns from the flow row, honoring its flow_mode. Only
	// the column that matches the mode is populated on the token row; the others
	// stay nil to maintain the single-identity invariant.
	flowMode := schemas.MCPAuthMode(session.FlowMode)
	var (
		tokenVKID   *string
		tokenUserID *string
	)
	switch flowMode {
	case schemas.MCPAuthModeUser:
		tokenUserID = session.UserID
		if tokenUserID == nil || *tokenUserID == "" {
			p.cleanupFlow(ctx, session.ID)
			return nil, fmt.Errorf("user-mode oauth flow has no user_id at completion")
		}
	case schemas.MCPAuthModeVK:
		tokenVKID = session.VirtualKeyID
		if tokenVKID == nil || *tokenVKID == "" {
			p.cleanupFlow(ctx, session.ID)
			return nil, fmt.Errorf("vk-mode oauth flow has no virtual_key_id at completion")
		}
	case schemas.MCPAuthModeSession:
		// Both identity columns left nil; row is keyed by session_id.
	default:
		// Bogus flow_mode on the row — drop it so a fresh flow can start
		// instead of leaving the row stuck in 'claiming' forever.
		_ = p.configStore.DeleteOauthUserSession(ctx, session.ID)
		return nil, fmt.Errorf("invalid flow mode on session: %s", session.ID)
	}

	// Create per-user OAuth token record
	var expiresAt *time.Time
	if tokenResponse.ExpiresIn > 0 {
		exp := time.Now().Add(time.Duration(tokenResponse.ExpiresIn) * time.Second)
		expiresAt = bifrost.Ptr(exp)
	}
	tokenRecord := &tables.TableMCPOauthToken{
		ID:            uuid.New().String(),
		SessionID:     sessionID,
		VirtualKeyID:  tokenVKID,
		UserID:        tokenUserID,
		OauthConfigID: session.OauthConfigID,
		AccessToken:   strings.TrimSpace(tokenResponse.AccessToken),
		RefreshToken:  strings.TrimSpace(tokenResponse.RefreshToken),
		TokenType:     tokenResponse.TokenType,
		ExpiresAt:     expiresAt,
		Scopes:        string(scopesJSON),
		AuthMode:      string(flowMode),
		Status:        "active",
	}
	tokenRecord.SetUpstream(session.Upstream())
	// The token is stored only while the flow row still exists, in the same
	// write that consumes it: a revoke that ran during the code exchange has
	// deleted the row, and must not be undone by this completion.
	if err := p.configStore.CompleteOauthUserSession(ctx, session.ID, tokenRecord); err != nil {
		if errors.Is(err, configstore.ErrNotFound) {
			p.cleanupFlow(ctx, session.ID)
			return nil, fmt.Errorf("per-user oauth flow was revoked or expired before it completed")
		}
		// The flow row has already been claimed and the auth code has been
		// exchanged; leaving the row in 'claiming' state would block the
		// next initiation for this binding indefinitely. Drop it so the
		// caller can restart cleanly.
		_ = p.configStore.DeleteOauthUserSession(ctx, session.ID)
		return nil, fmt.Errorf("failed to create per-user oauth token: %w", err)
	}
	// CreateOauthToken upserts by binding and rewrites tokenRecord.ID to the
	// reused row's ID when one existed, so this evicts exactly the row that
	// was written; the next lookup for this binding reads the new credential.
	p.tokenWritten(ctx, tokenRecord.ID)

	// Token row is written; the flow row's purpose ends here. cleanupFlow
	// deletes both the flow row (transient PKCE/state carrier — the token
	// row is the durable record now) and the mcp_auth temp token bound to
	// it, so the auth-page link stops working immediately. The UI shows
	// "expired or already completed" on the resulting 404, which is the
	// truthful read.
	p.cleanupFlow(ctx, session.ID)

	upstream := session.Upstream()
	logger.Debug("Per-user OAuth flow completed: session_id=%s, %s=%s", session.ID, upstream.Kind, upstream.ID)

	identity := sessionID
	switch flowMode {
	case schemas.MCPAuthModeUser:
		identity = *tokenUserID
	case schemas.MCPAuthModeVK:
		identity = *tokenVKID
	}
	return &schemas.UserOAuthCompletion{AuthMode: flowMode, Identity: identity, Upstream: upstream, MCPClientID: session.MCPClientID}, nil
}

// GetUserAccessTokenByMode retrieves the upstream access token using exactly
// one identity column determined by mode. No fallback chain. Filters
// status='active' so orphaned rows never satisfy a lookup.
//
// Reads are served from an in-memory cache when possible: a cached entry
// whose expiry has passed is dropped and the lookup falls through to the
// database path, which owns every expiry and refresh decision. Failed
// lookups are never cached, so a caller completing OAuth (or a token being
// reactivated) becomes visible on the very next call.
func (p *OAuth2Provider) GetUserAccessTokenByMode(ctx context.Context, mode schemas.MCPAuthMode, identity, mcpClientID string) (string, error) {
	return p.userAccessToken(ctx, mode, identity, schemas.MCPClientRef(mcpClientID))
}

// userAccessToken is GetUserAccessTokenByMode for any upstream.
func (p *OAuth2Provider) userAccessToken(ctx context.Context, mode schemas.MCPAuthMode, identity string, upstream schemas.UpstreamRef) (string, error) {
	key := userTokenCacheKey(mode, identity, upstream.Kind, upstream.ID, "")
	if cached, ok := p.userTokens.Get(key); ok {
		return cached.accessToken, nil
	}
	cached, err := p.userTokens.Fill(ctx, key, func() (cachedUserToken, error) {
		return p.loadUserAccessTokenByMode(ctx, mode, identity, upstream)
	})
	if err != nil {
		return "", err
	}
	return cached.accessToken, nil
}

// loadUserAccessTokenByMode is GetUserAccessTokenByMode's cache-miss path:
// the full database lookup, including the lazy pre-flight refresh for a
// known-expired row with a refresh token available.
func (p *OAuth2Provider) loadUserAccessTokenByMode(ctx context.Context, mode schemas.MCPAuthMode, identity string, upstream schemas.UpstreamRef) (cachedUserToken, error) {
	token, err := p.configStore.GetOauthUserTokenByMode(ctx, mode, identity, upstream)
	if err != nil {
		return cachedUserToken{}, fmt.Errorf("failed to load per-user oauth token (mode=%s): %w", mode, err)
	}
	if token == nil {
		return cachedUserToken{}, schemas.ErrOAuth2TokenNotFound
	}

	// Refresh only when known-expired and refresh token exists.
	if token.ExpiresAt != nil && time.Now().After(*token.ExpiresAt) && strings.TrimSpace(token.RefreshToken) != "" {
		if err := p.RefreshAccessToken(ctx, token.ID); err != nil {
			return cachedUserToken{}, fmt.Errorf("per-user token expired and refresh failed: %w", err)
		}
		token, err = p.configStore.GetOauthUserTokenByMode(ctx, mode, identity, upstream)
		if err != nil || token == nil {
			return cachedUserToken{}, fmt.Errorf("failed to reload per-user token after refresh")
		}
	}
	if token.ExpiresAt != nil && time.Now().After(*token.ExpiresAt) {
		return cachedUserToken{}, fmt.Errorf("per-user token expired and no refresh token is available; re-authorization required: %w", schemas.ErrOAuth2TokenExpired)
	}

	accessToken := strings.TrimSpace(token.AccessToken)
	if accessToken == "" {
		return cachedUserToken{}, fmt.Errorf("per-user access token is empty after sanitization")
	}
	return cachedUserToken{tokenID: token.ID, accessToken: accessToken, expiresAt: token.ExpiresAt}, nil
}

// EvictUserToken drops the cached access token for one (mode, identity,
// mcp client) binding. Side-effect only and safe to call when the cache is
// absent; the next lookup for the binding reads the database.
func (p *OAuth2Provider) EvictUserToken(mode schemas.MCPAuthMode, identity, mcpClientID string) {
	if p == nil {
		return
	}
	p.userTokens.Evict(userTokenCacheKey(mode, identity, schemas.UpstreamKindMCPClient, mcpClientID, ""))
}

// EvictUserTokenByID drops the cached access token backed by the given token
// row ID, if any binding currently holds it. Side-effect only and safe to
// call when the cache is absent or the ID is not cached.
func (p *OAuth2Provider) EvictUserTokenByID(tokenID string) {
	if p == nil {
		return
	}
	p.userTokens.EvictByTokenID(tokenID)
}

// SetClientMetadataDocumentPaths tells the provider where, under Bifrost's base URL, the OAuth
// callback and its Client ID Metadata Document are served, so a metadata-document client_id can follow
// the base a sign-in uses (followClientMetadataDocument).
func (p *OAuth2Provider) SetClientMetadataDocumentPaths(callbackPath, documentPath string) {
	if p == nil {
		return
	}
	p.clientMetadataPaths.Store(&clientMetadataPaths{callback: callbackPath, document: documentPath})
}

type clientMetadataPaths struct{ callback, document string }

// SetHostedClientMetadataDocumentURL installs hostedURL, which returns where the admin hosts Bifrost's Client
// ID Metadata Document, or "" when it is served under Bifrost's base URL. nil removes it.
func (p *OAuth2Provider) SetHostedClientMetadataDocumentURL(hostedURL func() string) {
	if p == nil {
		return
	}
	if hostedURL == nil {
		p.hostedClientMetadata.Store(nil)
		return
	}
	p.hostedClientMetadata.Store(&hostedURL)
}

// SetClientIdentity installs identity, which returns the admin's client_name, client_uri and logo_uri
// overrides. nil removes it.
func (p *OAuth2Provider) SetClientIdentity(identity func() ClientIdentity) {
	if p == nil {
		return
	}
	if identity == nil {
		p.clientIdentity.Store(nil)
		return
	}
	p.clientIdentity.Store(&identity)
}

// ClientIdentity returns how Bifrost presents itself to upstream authorization servers. Name is never
// empty; URI and LogoURI are empty unless configured.
func (p *OAuth2Provider) ClientIdentity() ClientIdentity {
	var identity ClientIdentity
	if p != nil {
		if configured := p.clientIdentity.Load(); configured != nil {
			identity = (*configured)()
		}
	}
	if identity.Name == "" {
		identity.Name = ClientName
	}
	return identity
}

// ClientMetadataDocumentURL returns Bifrost's Client ID Metadata Document URL for a sign-in presenting
// redirectURI: the hosted one when configured, else the one served under the callback's base.
func (p *OAuth2Provider) ClientMetadataDocumentURL(redirectURI string) string {
	if p == nil {
		return ""
	}
	return p.currentClientMetadataDocument(p.clientMetadataPaths.Load(), redirectURI)
}

// currentClientMetadataDocument returns the document a sign-in presenting redirectURI should use: the hosted
// one when configured, else the one served under the callback's base, or "" when neither applies.
func (p *OAuth2Provider) currentClientMetadataDocument(paths *clientMetadataPaths, redirectURI string) string {
	if hosted := p.hostedClientMetadata.Load(); hosted != nil {
		if url := (*hosted)(); url != "" {
			return url
		}
	}
	if paths == nil || !strings.HasSuffix(redirectURI, paths.callback) {
		return ""
	}
	return strings.TrimSuffix(redirectURI, paths.callback) + paths.document
}

// SetCredentialsRotatedHook installs hook, run after the provider itself rotates an MCP client's OAuth
// credentials (a metadata-document client_id following Bifrost's address, or a sign-in moving the
// config to a new authorization server), so the caller can drop that client's cached tokens and
// connection as it does for its own rotations. nil removes it.
func (p *OAuth2Provider) SetCredentialsRotatedHook(hook func(ctx context.Context, mcpClientID string)) {
	if p == nil {
		return
	}
	if hook == nil {
		p.credentialsRotated.Store(nil)
		return
	}
	p.credentialsRotated.Store(&hook)
}

// followClientMetadataDocument moves a metadata-document client_id to Bifrost's current document: the hosted
// one when configured, else the one served under the base the sign-in presents its callback on, so the
// authorization server fetches a document that lists that callback. Tokens issued to the old client_id are
// marked to sign in again: they cannot be refreshed under the new one.
func (p *OAuth2Provider) followClientMetadataDocument(ctx context.Context, config *tables.TableOauthConfig, mcpClientID, redirectURI string) (*tables.TableOauthConfig, error) {
	paths := p.clientMetadataPaths.Load()
	clientID := config.GetResolvedClientID()
	// Only Bifrost's own document moves, so a document configured by hand is left alone. Configs stored
	// before the marker are recognised by the document sitting under the base of their stored callback.
	ours := config.ClientMetadataDocument || (paths != nil && strings.HasSuffix(clientID, paths.document) &&
		strings.HasSuffix(config.RedirectURI, paths.callback) &&
		strings.TrimSuffix(clientID, paths.document) == strings.TrimSuffix(config.RedirectURI, paths.callback))
	if !ours {
		return config, nil
	}
	current := p.currentClientMetadataDocument(paths, redirectURI)
	// A base the authorization server cannot fetch (http, loopback) keeps the stored document. An unmoved
	// hosted document keeps its stored callback too: rewriting it would sign out tokens the client_id still
	// owns, and sign-ins use the callback on their flow.
	if current == clientID || clientMetadataDocumentID(current, true) == "" {
		return config, nil
	}
	var scopes []string
	if config.Scopes != "" {
		if err := json.Unmarshal([]byte(config.Scopes), &scopes); err != nil {
			return nil, fmt.Errorf("failed to parse oauth scopes for config %s: %w", config.ID, err)
		}
	}
	fields := configstore.MCPOAuthConfigFields{
		ClientID:     &schemas.SecretVar{Val: current, SecretType: schemas.SecretTypePlainText},
		AuthorizeURL: config.AuthorizeURL,
		TokenURL:     config.TokenURL,
		Resource:     config.Resource,
		Scopes:       scopes,
		RedirectURI:  redirectURI, // the stored callback moves with the document

		ClientMetadataDocument: true,
		ExpectedClientID:       &clientID, // a sign-in that loaded the config before another moved it must not move it again
	}
	if config.RegistrationURL != nil {
		fields.RegistrationURL = *config.RegistrationURL
	}
	// Only the document moved: the authorization server, and so the binding, is unchanged.
	fields.Issuer, fields.IssParameterSupported = config.Issuer, config.IssParameterSupported
	if _, err := p.configStore.RotateMCPOAuthConfig(ctx, config, fields); err != nil {
		// Another sign-in moved it first and already dropped the old client's tokens and connection.
		if errors.Is(err, configstore.ErrOAuthConfigChanged) {
			return p.configStore.GetOauthConfigByID(ctx, config.ID)
		}
		return nil, fmt.Errorf("failed to move oauth config %s to the current Client ID Metadata Document: %w", config.ID, err)
	}
	logger.Info("[OAuth] oauth config %s now uses Client ID Metadata Document %s (was %s); tokens issued to the old client_id must sign in again", config.ID, current, clientID)
	// Cached tokens and a shared connection still carry the old client's credentials.
	if hook := p.credentialsRotated.Load(); hook != nil && mcpClientID != "" {
		(*hook)(ctx, mcpClientID)
	}
	// Reloaded: saving leaves the struct's secret encrypted.
	return p.configStore.GetOauthConfigByID(ctx, config.ID)
}

// SetOnTokenWritten registers a callback invoked after this provider writes a
// token row (a refresh, a re-authorization, a status change or a deletion),
// with the row's ID, once the row is written and dropped from this process's
// cache. That eviction reaches only this process; a deployment running
// several processes over one token store uses the callback to have the others
// drop the row too. The callback runs inline on the write path, including
// inside refreshes other callers are waiting on, so it must return promptly.
// Safe to call at any time; nil clears it.
func (p *OAuth2Provider) SetOnTokenWritten(cb func(ctx context.Context, tokenID string)) {
	if p == nil {
		return
	}
	if cb == nil {
		p.onTokenWritten.Store(nil)
		return
	}
	p.onTokenWritten.Store(&cb)
}

// tokenWritten drops tokenID from this process's cache after this provider
// wrote its row, then runs the SetOnTokenWritten callback. EvictUserTokenByID
// stays local-only, so a process applying another process's eviction never
// announces it again.
func (p *OAuth2Provider) tokenWritten(ctx context.Context, tokenID string) {
	p.userTokens.EvictByTokenID(tokenID)
	if cb := p.onTokenWritten.Load(); cb != nil {
		(*cb)(ctx, tokenID)
	}
}

// EvictUserTokensByMCPClient drops every cached access token bound to the
// given MCP client, across all auth modes and identities, with its held
// ID-JAG grants and discovered upstream token endpoint. Used after
// client-level mutations that invalidate its token rows as a set, such as
// credential rotation, access reconciliation, or client deletion.
// Side-effect only and safe to call when the cache is absent.
func (p *OAuth2Provider) EvictUserTokensByMCPClient(mcpClientID string) {
	if p == nil {
		return
	}
	p.evictTarget(schemas.UpstreamKindMCPClient, mcpClientID)
}

// EvictUserTokensByAgent drops every cached token for the named agent,
// exchanged or signed in per user, across all auth modes and identities,
// with its held ID-JAG grants and discovered upstream token endpoint. Used
// after the agent is updated, reloaded or removed. Side-effect only and safe
// to call when the cache is absent.
func (p *OAuth2Provider) EvictUserTokensByAgent(name string) {
	if p == nil {
		return
	}
	p.evictTarget(schemas.UpstreamKindAgent, name)
}

// evictTarget drops everything cached for one target.
func (p *OAuth2Provider) evictTarget(kind schemas.UpstreamKind, id string) {
	p.userTokens.EvictByTarget(kind, id)
	p.idjagGrants.evictByTarget(kind, id)
	p.resourceEndpointsFor(kind).Delete(id)
}
