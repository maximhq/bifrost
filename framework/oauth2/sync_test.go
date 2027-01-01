package oauth2

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"gorm.io/gorm"
)

// TestMain points the OAuth discovery/token-exchange HTTP client at an
// unguarded dialer for the whole package. Every test here talks to a
// loopback-bound httptest.Server standing in for a remote OAuth provider,
// which the production SSRF guard (newOAuthDiscoveryHTTPClient) correctly
// refuses to dial. TestNewOAuthDiscoveryHTTPClientBlocksLoopback clears this
// override for its own scope to exercise the guard directly; the dialer itself
// has its own unit coverage in core/network.
func TestMain(m *testing.M) {
	testDialContextOverride = (&net.Dialer{}).DialContext
	os.Exit(m.Run())
}

// testConfigStore is a minimal in-memory implementation of configstore.ConfigStore
// for use in oauth2 tests. Embeds the interface so unneeded methods panic if called.
type testConfigStore struct {
	configstore.ConfigStore

	mu           sync.Mutex
	oauthConfigs map[string]*tables.TableOauthConfig
	oauthTokens  map[string]*tables.TableMCPOauthToken
	oauthFlows   map[string]*tables.TableMCPOauthFlow
	clientConfig *configstore.ClientConfig
	mcpClients   map[string]*schemas.MCPClientConfig
	locks        map[string]tables.TableDistributedLock

	standInWrites   int    // SetOauthStandInToken calls
	afterFlowLookup func() // runs under mu after a flow lookup, standing in for a concurrent callback
}

// RelayUsesOauthConfig reports that no relay signs in with any oauth config: these tests hold no relays.
func (s *testConfigStore) RelayUsesOauthConfig(context.Context, string) (bool, error) {
	return false, nil
}

func newTestConfigStore() *testConfigStore {
	return &testConfigStore{
		oauthConfigs: make(map[string]*tables.TableOauthConfig),
		oauthTokens:  make(map[string]*tables.TableMCPOauthToken),
		oauthFlows:   make(map[string]*tables.TableMCPOauthFlow),
		locks:        make(map[string]tables.TableDistributedLock),
	}
}

// TryAcquireLock and the methods below are the in-memory equivalent of the
// real store's distributed_locks table, shared by every provider on the store.
func (s *testConfigStore) TryAcquireLock(_ context.Context, lock *tables.TableDistributedLock) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, held := s.locks[lock.LockKey]; held {
		return false, nil
	}
	s.locks[lock.LockKey] = *lock
	return true, nil
}

func (s *testConfigStore) GetLock(_ context.Context, lockKey string) (*tables.TableDistributedLock, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	lock, held := s.locks[lockKey]
	if !held {
		return nil, nil
	}
	return &lock, nil
}

func (s *testConfigStore) UpdateLockExpiry(_ context.Context, lockKey, holderID string, expiresAt time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	lock, held := s.locks[lockKey]
	if !held || lock.HolderID != holderID {
		return configstore.ErrLockNotHeld
	}
	lock.ExpiresAt = expiresAt
	s.locks[lockKey] = lock
	return nil
}

func (s *testConfigStore) ReleaseLock(_ context.Context, lockKey, holderID string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	lock, held := s.locks[lockKey]
	if !held || lock.HolderID != holderID {
		return false, nil
	}
	delete(s.locks, lockKey)
	return true, nil
}

func (s *testConfigStore) CleanupExpiredLocks(_ context.Context) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var removed int64
	for key, lock := range s.locks {
		if time.Now().After(lock.ExpiresAt) {
			delete(s.locks, key)
			removed++
		}
	}
	return removed, nil
}

func (s *testConfigStore) CleanupExpiredLockByKey(_ context.Context, lockKey string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	lock, held := s.locks[lockKey]
	if !held || !time.Now().After(lock.ExpiresAt) {
		return false, nil
	}
	delete(s.locks, lockKey)
	return true, nil
}

func (s *testConfigStore) GetOauthConfigByID(_ context.Context, id string) (*tables.TableOauthConfig, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cfg := s.oauthConfigs[id]
	if cfg == nil {
		return nil, nil
	}
	return bifrost.Ptr(*cfg), nil
}

func (s *testConfigStore) UpdateOauthConfig(_ context.Context, cfg *tables.TableOauthConfig, _ ...*gorm.DB) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.oauthConfigs[cfg.ID] = bifrost.Ptr(*cfg)
	return nil
}

func (s *testConfigStore) GetOauthTokenByID(_ context.Context, id string) (*tables.TableMCPOauthToken, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	token := s.oauthTokens[id]
	if token == nil {
		return nil, nil
	}
	return bifrost.Ptr(*token), nil
}

// GetSharedOauthTokenByConfigID resolves the shared-mode token row for a
// config — the test-double equivalent of the real store's
// (oauth_config_id, auth_mode='shared') lookup, the replacement for the
// retired TableOauthConfig.TokenID FK shortcut.
func (s *testConfigStore) GetSharedOauthTokenByConfigID(_ context.Context, oauthConfigID string) (*tables.TableMCPOauthToken, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, token := range s.oauthTokens {
		if token.OauthConfigID == oauthConfigID && token.AuthMode == "shared" {
			return bifrost.Ptr(*token), nil
		}
	}
	return nil, nil
}

// GetAdminOauthTokenByMCPClientID is GetSharedOauthTokenByConfigID's
// admin-mode counterpart — the test-double equivalent of the real store's
// (mcp_client_id, auth_mode='admin') lookup, used by GetAdminAccessToken.
func (s *testConfigStore) GetAdminOauthTokenByMCPClientID(_ context.Context, mcpClientID string) (*tables.TableMCPOauthToken, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, token := range s.oauthTokens {
		if token.TargetID == mcpClientID && token.AuthMode == "admin" {
			return bifrost.Ptr(*token), nil
		}
	}
	return nil, nil
}

func (s *testConfigStore) UpdateOauthToken(_ context.Context, token *tables.TableMCPOauthToken) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.oauthTokens[token.ID] = bifrost.Ptr(*token)
	return nil
}

// RefreshOauthTokenFieldsIfActive is the test-double equivalent of the real
// store's status- and refresh-token-gated compare-and-swap write (see its
// doc comment on the interface): applies the new credential fields only
// while the row is still 'active' AND its stored refresh_token still equals
// expectedPriorRefreshToken.
func (s *testConfigStore) RefreshOauthTokenFieldsIfActive(_ context.Context, id string, expectedPriorRefreshToken, accessToken, refreshToken string, expiresAt *time.Time, lastRefreshedAt time.Time) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	token, ok := s.oauthTokens[id]
	if !ok || token.Status != "active" || token.RefreshToken != expectedPriorRefreshToken {
		return false, nil
	}
	updated := *token
	updated.AccessToken = accessToken
	updated.RefreshToken = refreshToken
	updated.ExpiresAt = expiresAt
	updated.LastRefreshedAt = &lastRefreshedAt
	s.oauthTokens[id] = &updated
	return true, nil
}

// MarkOauthUserTokenNeedsReauthByID flips a token's status to 'needs_reauth',
// the test-double equivalent of the real store's method of the same name —
// which, despite the historical "UserToken" naming, is not scoped away from
// auth_mode='shared' (see its doc comment on the real ConfigStore interface).
func (s *testConfigStore) MarkOauthUserTokenNeedsReauthByID(_ context.Context, tokenID string, reason string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	token := s.oauthTokens[tokenID]
	if token == nil {
		return nil
	}
	token.Status = "needs_reauth"
	token.StatusReason = reason
	return nil
}

// MarkOauthTokenNeedsReauthIfRefreshTokenUnchanged is the test-double equivalent of the real
// store's conditional flip: only an active row still holding the redeemed refresh token.
func (s *testConfigStore) MarkOauthTokenNeedsReauthIfRefreshTokenUnchanged(_ context.Context, tokenID, redeemedRefreshToken, reason string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	token := s.oauthTokens[tokenID]
	if token == nil || token.Status != "active" || token.RefreshToken != redeemedRefreshToken {
		return false, nil
	}
	token.Status = "needs_reauth"
	token.StatusReason = reason
	return true, nil
}

// MarkOauthTokenNeedsReauthIfUnrenewable is the test-double equivalent of the real store's
// conditional flip: only an active row with no refresh token and an expired access token.
func (s *testConfigStore) MarkOauthTokenNeedsReauthIfUnrenewable(_ context.Context, tokenID string, reason string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	token := s.oauthTokens[tokenID]
	if token == nil || token.Status != "active" || token.RefreshToken != "" || token.ExpiresAt == nil || !time.Now().After(*token.ExpiresAt) {
		return false, nil
	}
	token.Status = "needs_reauth"
	token.StatusReason = reason
	return true, nil
}

// MarkTokensNeedsReauthByConfigID is the test-double equivalent of the real
// store's bulk, auth_mode-agnostic cascade used by OAuth credential rotation.
func (s *testConfigStore) MarkTokensNeedsReauthByConfigID(_ context.Context, oauthConfigID string, _ string, _ ...*gorm.DB) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, token := range s.oauthTokens {
		if token.OauthConfigID == oauthConfigID {
			token.Status = "needs_reauth"
		}
	}
	return nil
}

func (s *testConfigStore) GetClientConfig(_ context.Context) (*configstore.ClientConfig, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.clientConfig == nil {
		return nil, nil
	}
	return bifrost.Ptr(*s.clientConfig), nil
}

func (s *testConfigStore) GetExpiringOauthTokens(_ context.Context, before time.Time, authModes []string) ([]*tables.TableMCPOauthToken, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var expiring []*tables.TableMCPOauthToken
	for _, token := range s.oauthTokens {
		if !slices.Contains(authModes, token.AuthMode) {
			continue
		}
		if token.ExpiresAt != nil && token.ExpiresAt.Before(before) {
			expiring = append(expiring, bifrost.Ptr(*token))
		}
	}
	return expiring, nil
}

// CreateOauthUserSession is the test-double equivalent of the real store's
// flow-row insert (any flow_mode, including 'admin').
func (s *testConfigStore) CreateOauthUserSession(_ context.Context, session *tables.TableMCPOauthFlow) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.oauthFlows[session.ID] = bifrost.Ptr(*session)
	return nil
}

// UpdateOauthUserSession is the test-double equivalent of the real store's
// in-place flow-row update, used by InitiateUserOAuthFlow's reauth path.
func (s *testConfigStore) UpdateOauthUserSession(_ context.Context, session *tables.TableMCPOauthFlow) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.oauthFlows[session.ID] = bifrost.Ptr(*session)
	return nil
}

// GetOauthUserSessionByModeIdentityAndTarget is the test-double
// equivalent of the real store's canonical flow-row lookup by binding. Mirrors
// the real implementation's admin carve-out: admin mode matches on
// (flow_mode='admin', mcp_client_id) alone, every other mode requires a
// non-empty identity and matches on its own identity column.
func (s *testConfigStore) GetOauthUserSessionByModeIdentityAndTarget(_ context.Context, mode schemas.MCPAuthMode, identity string, target schemas.CredentialTarget) (*tables.TableMCPOauthFlow, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if target.ID == "" {
		return nil, nil
	}
	if mode != schemas.MCPAuthModeAdmin && identity == "" {
		return nil, nil
	}
	var best *tables.TableMCPOauthFlow
	for _, flow := range s.oauthFlows {
		if flow.TargetKind != target.Kind || flow.TargetID != target.ID {
			continue
		}
		var match bool
		switch mode {
		case schemas.MCPAuthModeUser:
			match = flow.UserID != nil && *flow.UserID == identity
		case schemas.MCPAuthModeVK:
			match = flow.VirtualKeyID != nil && *flow.VirtualKeyID == identity
		case schemas.MCPAuthModeSession:
			match = flow.SessionID == identity
		case schemas.MCPAuthModeAdmin:
			match = flow.FlowMode == "admin"
		}
		if !match {
			continue
		}
		// Pending first, then the latest expiry, as the real store orders them.
		pending, bestPending := flow.Status == "pending", best != nil && best.Status == "pending"
		if best == nil || (pending && !bestPending) || (pending == bestPending && flow.ExpiresAt.After(best.ExpiresAt)) {
			best = flow
		}
	}
	if best == nil {
		return nil, nil
	}
	if s.afterFlowLookup != nil {
		defer s.afterFlowLookup()
	}
	return bifrost.Ptr(*best), nil
}

// RecordOAuthFlowDestination mirrors RDBConfigStore's: only the destination, only while the flow is pending with state.
func (s *testConfigStore) RecordOAuthFlowDestination(_ context.Context, id, state, origin, returnURL string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	flow := s.oauthFlows[id]
	if flow == nil || flow.State != state || flow.Status != "pending" {
		return false, nil
	}
	flow.Origin, flow.ReturnURL = origin, returnURL
	return true, nil
}

// GetOauthFlowByID is the test-double equivalent of the real store's
// admin-mode-only flow lookup by ID: only ever returns a flow_mode='admin'
// row, mirroring the security boundary the real implementation enforces.
func (s *testConfigStore) GetOauthFlowByID(_ context.Context, id string) (*tables.TableMCPOauthFlow, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	flow := s.oauthFlows[id]
	if flow == nil || flow.FlowMode != "admin" {
		return nil, nil
	}
	return bifrost.Ptr(*flow), nil
}

// seedFixtures inserts an authorized oauth_config + shared-mode token pair
// into the store, linked via the token's OauthConfigID (the replacement for
// the retired TableOauthConfig.TokenID FK shortcut). The token expires 1
// minute from now so GetExpiringOauthTokens will find it.
func seedFixtures(t *testing.T, store *testConfigStore, tokenURL string) (oauthConfigID, tokenID string) {
	t.Helper()

	oauthConfigID = "test-oauth-config-id"
	store.oauthConfigs[oauthConfigID] = &tables.TableOauthConfig{
		ID:          oauthConfigID,
		ClientID:    schemas.NewSecretVar("test-client-id"),
		TokenURL:    tokenURL,
		RedirectURI: "http://localhost/callback",
		Scopes:      `["read"]`,
		Status:      "authorized",
	}

	tokenID = "test-token-id"
	store.oauthTokens[tokenID] = &tables.TableMCPOauthToken{
		ID:            tokenID,
		AuthMode:      "shared",
		TargetKind:    schemas.CredentialTargetMCPClient,
		TargetID:      "test-mcp-client-id",
		OauthConfigID: oauthConfigID,
		Status:        "active",
		AccessToken:   "old-access-token",
		RefreshToken:  "refresh-token",
		TokenType:     "bearer",
		ExpiresAt:     new(time.Now().Add(1 * time.Minute)),
		Scopes:        "[]",
	}

	return oauthConfigID, tokenID
}

func newTestWorker(store *testConfigStore) *OAuthTokenRefreshWorker {
	noopLogger := bifrost.NewDefaultLogger(schemas.LogLevelError)
	provider := NewOAuth2Provider(store, noopLogger)
	provider.retryBaseDelay = 1 * time.Millisecond // speed up retry backoff in tests
	return NewOAuthTokenRefreshWorker(provider, noopLogger)
}

func newTestProvider(store *testConfigStore) *OAuth2Provider {
	noopLogger := bifrost.NewDefaultLogger(schemas.LogLevelError)
	provider := NewOAuth2Provider(store, noopLogger)
	provider.retryBaseDelay = 1 * time.Millisecond
	return provider
}

// TestRefreshAccessToken_CallerCancellationDoesNotAbortOtherWaiters exercises
// the race RefreshAccessToken's DoChan (rather than Do) shape exists to
// close: a caller's own context cancellation must only stop that caller from
// waiting, never abort the shared refresh work other concurrent callers for
// the same token are depending on.
func TestRefreshAccessToken_CallerCancellationDoesNotAbortOtherWaiters(t *testing.T) {
	started := make(chan struct{})
	unblock := make(chan struct{})
	var startedOnce sync.Once
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		startedOnce.Do(func() { close(started) })
		<-unblock
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "new-access-token",
			"refresh_token": "new-refresh-token",
			"token_type":    "bearer",
			"expires_in":    3600,
		})
	}))
	defer server.Close()

	store := newTestConfigStore()
	_, tokenID := seedFixtures(t, store, server.URL+"/token")
	provider := newTestProvider(store)

	leaderCtx, cancelLeader := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Add(1)
	var leaderErr error
	go func() {
		defer wg.Done()
		leaderErr = provider.RefreshAccessToken(leaderCtx, tokenID)
	}()

	<-started
	// The leader disconnects before the upstream call finishes. Its own
	// RefreshAccessToken call returns immediately on this (it only selects
	// on its own ctx vs the shared result), without waiting for or
	// affecting the shared work still blocked in the handler below.
	cancelLeader()
	wg.Wait()

	// Only now let the shared refresh's upstream call actually complete.
	close(unblock)

	// A second caller for the same token, with its own live context, must
	// get the refresh's real result — not the leader's cancellation.
	followerErr := provider.RefreshAccessToken(context.Background(), tokenID)

	assert.ErrorIs(t, leaderErr, context.Canceled, "the leader itself should observe its own cancellation")
	assert.NoError(t, followerErr, "a follower with its own live context must not inherit the leader's cancellation")

	token, err := store.GetOauthTokenByID(context.Background(), tokenID)
	require.NoError(t, err)
	assert.Equal(t, "new-access-token", token.AccessToken, "the shared refresh must have completed and persisted, unaffected by the leader's cancellation")
}

func TestTestConfigStore_GetExpiringOauthTokens(t *testing.T) {
	t.Run("ignores nil expiry tokens", func(t *testing.T) {
		store := newTestConfigStore()
		now := time.Now()
		before := now.Add(5 * time.Minute)

		store.oauthTokens["nil-expiry"] = &tables.TableMCPOauthToken{
			TargetKind:   schemas.CredentialTargetMCPClient,
			ID:           "nil-expiry",
			AuthMode:     "shared",
			AccessToken:  "access-token",
			RefreshToken: "refresh-token",
			TokenType:    "bearer",
			ExpiresAt:    nil,
			Scopes:       "[]",
		}
		store.oauthTokens["expiring"] = &tables.TableMCPOauthToken{
			TargetKind:   schemas.CredentialTargetMCPClient,
			ID:           "expiring",
			AuthMode:     "shared",
			AccessToken:  "access-token-2",
			RefreshToken: "refresh-token-2",
			TokenType:    "bearer",
			ExpiresAt:    bifrost.Ptr(now.Add(1 * time.Minute)),
			Scopes:       "[]",
		}

		tokens, err := store.GetExpiringOauthTokens(context.Background(), before, []string{"shared"})
		require.NoError(t, err)
		require.Len(t, tokens, 1)
		assert.Equal(t, "expiring", tokens[0].ID)
	})

	t.Run("filters by the given auth modes", func(t *testing.T) {
		store := newTestConfigStore()
		now := time.Now()
		before := now.Add(5 * time.Minute)

		store.oauthTokens["shared-tok"] = &tables.TableMCPOauthToken{
			TargetKind:   schemas.CredentialTargetMCPClient,
			ID:           "shared-tok",
			AuthMode:     "shared",
			AccessToken:  "access-token",
			RefreshToken: "refresh-token",
			TokenType:    "bearer",
			ExpiresAt:    bifrost.Ptr(now.Add(1 * time.Minute)),
			Scopes:       "[]",
		}
		store.oauthTokens["user-tok"] = &tables.TableMCPOauthToken{
			TargetKind:   schemas.CredentialTargetMCPClient,
			ID:           "user-tok",
			AuthMode:     "user",
			AccessToken:  "access-token-2",
			RefreshToken: "refresh-token-2",
			TokenType:    "bearer",
			ExpiresAt:    bifrost.Ptr(now.Add(1 * time.Minute)),
			Scopes:       "[]",
		}

		tokens, err := store.GetExpiringOauthTokens(context.Background(), before, []string{"shared"})
		require.NoError(t, err)
		require.Len(t, tokens, 1)
		assert.Equal(t, "shared-tok", tokens[0].ID)

		tokens, err = store.GetExpiringOauthTokens(context.Background(), before, []string{"shared", "user"})
		require.NoError(t, err)
		assert.Len(t, tokens, 2)
	})
}

// TestTokenRefreshWorker_DefaultAuthModes_ExcludesUserModeTokens confirms the
// worker's default AuthModes ({"shared"}) leaves a per-user (auth_mode=
// "user") token that's expiring untouched — the same coverage the previous
// hardcoded `auth_mode = 'shared'` SQL filter gave for free, now that the
// scoping lives in the worker's configurable field instead.
func TestTokenRefreshWorker_DefaultAuthModes_ExcludesUserModeTokens(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"access_token": "new-access-token",
			"token_type":   "bearer",
			"expires_in":   3600,
		})
	}))
	defer server.Close()

	store := newTestConfigStore()
	oauthConfigID, sharedTokenID := seedFixtures(t, store, server.URL+"/token")

	userTokenID := "test-user-token-id"
	store.oauthTokens[userTokenID] = &tables.TableMCPOauthToken{
		TargetKind:    schemas.CredentialTargetMCPClient,
		ID:            userTokenID,
		AuthMode:      "user",
		OauthConfigID: oauthConfigID,
		Status:        "active",
		AccessToken:   "old-user-access-token",
		RefreshToken:  "user-refresh-token",
		TokenType:     "bearer",
		ExpiresAt:     bifrost.Ptr(time.Now().Add(1 * time.Minute)),
		Scopes:        "[]",
	}

	worker := newTestWorker(store)
	assert.Equal(t, []string{"shared", "admin"}, worker.AuthModes, "constructor must default AuthModes to shared + admin")
	worker.refreshExpiredTokens(context.Background())

	sharedToken, err := store.GetOauthTokenByID(context.Background(), sharedTokenID)
	require.NoError(t, err)
	assert.Equal(t, "new-access-token", sharedToken.AccessToken, "shared token must be refreshed under the default auth modes")

	userToken, err := store.GetOauthTokenByID(context.Background(), userTokenID)
	require.NoError(t, err)
	assert.Equal(t, "old-user-access-token", userToken.AccessToken, "user-mode token must not be picked up under the default auth modes")
}

func TestMCPTempTokenAuthEnabled(t *testing.T) {
	store := newTestConfigStore()
	provider := NewOAuth2Provider(store, bifrost.NewDefaultLogger(schemas.LogLevelError))

	assert.False(t, provider.mcpTempTokenAuthEnabled(context.Background()))

	store.clientConfig = &configstore.ClientConfig{}
	assert.False(t, provider.mcpTempTokenAuthEnabled(context.Background()))

	store.clientConfig.MCPEnableTempTokenAuth = true
	assert.True(t, provider.mcpTempTokenAuthEnabled(context.Background()))
}

func TestBuildAuthorizeURLWithPKCE_IncludesResource(t *testing.T) {
	provider := NewOAuth2Provider(newTestConfigStore(), bifrost.NewDefaultLogger(schemas.LogLevelError))

	authURL := provider.buildAuthorizeURLWithPKCE(
		"https://auth.example.com/oauth/authorize?existing=1",
		"client-id",
		"https://bifrost.example.com/api/oauth/callback",
		"state-token",
		"challenge",
		[]string{"mcp:read", "mcp:write"},
		"https://mcp.cloudflare.com/mcp",
	)

	parsed, err := url.Parse(authURL)
	require.NoError(t, err)
	q := parsed.Query()
	assert.Equal(t, "1", q.Get("existing"))
	assert.Equal(t, "code", q.Get("response_type"))
	assert.Equal(t, "client-id", q.Get("client_id"))
	assert.Equal(t, "https://mcp.cloudflare.com/mcp", q.Get("resource"))
	assert.Equal(t, "mcp:read mcp:write", q.Get("scope"))
}

func TestBuildAuthorizeURLWithPKCE_OmitsEmptyResource(t *testing.T) {
	provider := NewOAuth2Provider(newTestConfigStore(), bifrost.NewDefaultLogger(schemas.LogLevelError))

	authURL := provider.buildAuthorizeURLWithPKCE(
		"https://auth.example.com/oauth/authorize",
		"client-id",
		"https://bifrost.example.com/api/oauth/callback",
		"state-token",
		"challenge",
		nil,
		"",
	)

	parsed, err := url.Parse(authURL)
	require.NoError(t, err)
	_, exists := parsed.Query()["resource"]
	assert.False(t, exists)
}

func TestExchangeCodeForTokensWithPKCE_IncludesResource(t *testing.T) {
	var got url.Values
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, r.ParseForm())
		got = r.PostForm
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"access_token": "access-token",
			"token_type":   "bearer",
		})
	}))
	defer server.Close()

	provider := NewOAuth2Provider(newTestConfigStore(), bifrost.NewDefaultLogger(schemas.LogLevelError))
	_, err := provider.exchangeCodeForTokensWithPKCE(
		context.Background(),
		server.URL,
		"auth-code",
		"client-id",
		"",
		"https://bifrost.example.com/api/oauth/callback",
		"verifier",
		"https://mcp.cloudflare.com/mcp",
	)

	require.NoError(t, err)
	assert.Equal(t, "authorization_code", got.Get("grant_type"))
	assert.Equal(t, "https://mcp.cloudflare.com/mcp", got.Get("resource"))
}

func TestExchangeCodeForTokensWithPKCE_OmitsEmptyResource(t *testing.T) {
	var got url.Values
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, r.ParseForm())
		got = r.PostForm
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"access_token": "access-token",
			"token_type":   "bearer",
		})
	}))
	defer server.Close()

	provider := NewOAuth2Provider(newTestConfigStore(), bifrost.NewDefaultLogger(schemas.LogLevelError))
	_, err := provider.exchangeCodeForTokensWithPKCE(
		context.Background(),
		server.URL,
		"auth-code",
		"client-id",
		"",
		"https://bifrost.example.com/api/oauth/callback",
		"verifier",
		"",
	)

	require.NoError(t, err)
	_, exists := got["resource"]
	assert.False(t, exists)
}

func TestExchangeRefreshToken_IncludesResource(t *testing.T) {
	var got url.Values
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, r.ParseForm())
		got = r.PostForm
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"access_token": "new-access-token",
			"token_type":   "bearer",
		})
	}))
	defer server.Close()

	provider := NewOAuth2Provider(newTestConfigStore(), bifrost.NewDefaultLogger(schemas.LogLevelError))
	_, err := provider.exchangeRefreshToken(
		context.Background(),
		server.URL,
		"client-id",
		"",
		"refresh-token",
		"https://mcp.cloudflare.com/mcp",
	)

	require.NoError(t, err)
	assert.Equal(t, "refresh_token", got.Get("grant_type"))
	assert.Equal(t, "https://mcp.cloudflare.com/mcp", got.Get("resource"))
}

func TestExchangeRefreshToken_OmitsEmptyResource(t *testing.T) {
	var got url.Values
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, r.ParseForm())
		got = r.PostForm
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"access_token": "new-access-token",
			"token_type":   "bearer",
		})
	}))
	defer server.Close()

	provider := NewOAuth2Provider(newTestConfigStore(), bifrost.NewDefaultLogger(schemas.LogLevelError))
	_, err := provider.exchangeRefreshToken(
		context.Background(),
		server.URL,
		"client-id",
		"",
		"refresh-token",
		"",
	)

	require.NoError(t, err)
	_, exists := got["resource"]
	assert.False(t, exists)
}

func TestTokenRefreshWorker_TransientError_DoesNotMarkNeedsReauth(t *testing.T) {
	// A 503 response from the token server is a transient failure.
	// The token must stay "active" so the connection can heal
	// automatically when the server recovers.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()

	store := newTestConfigStore()
	_, tokenID := seedFixtures(t, store, server.URL+"/token")

	worker := newTestWorker(store)
	worker.refreshExpiredTokens(context.Background())

	token, err := store.GetOauthTokenByID(context.Background(), tokenID)
	require.NoError(t, err)
	assert.Equal(t, "active", token.Status, "transient server error must not mark token needs_reauth")
}

func TestTokenRefreshWorker_PermanentError_MarksNeedsReauth(t *testing.T) {
	// A 401 invalid_grant response is a permanent rejection from the auth server.
	// The token must be marked "needs_reauth" to prompt the user to re-authorize.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		json.NewEncoder(w).Encode(map[string]string{
			"error":             "invalid_grant",
			"error_description": "Refresh token expired or revoked",
		})
	}))
	defer server.Close()

	store := newTestConfigStore()
	_, tokenID := seedFixtures(t, store, server.URL+"/token")

	worker := newTestWorker(store)
	worker.refreshExpiredTokens(context.Background())

	token, err := store.GetOauthTokenByID(context.Background(), tokenID)
	require.NoError(t, err)
	assert.Equal(t, "needs_reauth", token.Status, "permanent auth rejection must mark token needs_reauth")
	assert.Equal(t, "provider rejected the refresh (HTTP 401, invalid_grant: Refresh token expired or revoked)", token.StatusReason,
		"the provider's rejection must be recorded on the row so the UI can say what failed")
}

func TestTokenRefreshWorker_SuccessfulRefresh_UpdatesToken(t *testing.T) {
	// A successful refresh must update the stored access token and
	// leave the token status as "active".
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "new-access-token",
			"refresh_token": "new-refresh-token",
			"token_type":    "bearer",
			"expires_in":    3600,
		})
	}))
	defer server.Close()

	store := newTestConfigStore()
	_, tokenID := seedFixtures(t, store, server.URL+"/token")

	worker := newTestWorker(store)
	worker.refreshExpiredTokens(context.Background())

	token, err := store.GetOauthTokenByID(context.Background(), tokenID)
	require.NoError(t, err)
	assert.Equal(t, "active", token.Status)
	assert.Equal(t, "new-access-token", token.AccessToken)
}

func TestTokenRefreshWorker_ConcurrentReauth_DoesNotOverwriteStaleRefresh(t *testing.T) {
	// If the token flips to needs_reauth (e.g. a user-initiated reauth, or a
	// credential-rotation cascade) while a refresh request is already in
	// flight, the in-flight refresh's stale success response must not
	// resurrect the old credentials as "active" — this exercises the
	// store's RefreshOauthTokenFieldsIfActive status gate under an actual race,
	// not just the update path in isolation.
	started := make(chan struct{})
	unblock := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-unblock
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "stale-refreshed-access-token",
			"refresh_token": "stale-refreshed-refresh-token",
			"token_type":    "bearer",
			"expires_in":    3600,
		})
	}))
	defer server.Close()

	store := newTestConfigStore()
	_, tokenID := seedFixtures(t, store, server.URL+"/token")

	worker := newTestWorker(store)

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		worker.refreshExpiredTokens(context.Background())
	}()

	<-started
	require.NoError(t, store.MarkOauthUserTokenNeedsReauthByID(context.Background(), tokenID, "test"))
	close(unblock)
	wg.Wait()

	token, err := store.GetOauthTokenByID(context.Background(), tokenID)
	require.NoError(t, err)
	assert.Equal(t, "needs_reauth", token.Status, "status flip during an in-flight refresh must not be overwritten by the stale response")
	assert.Equal(t, "old-access-token", token.AccessToken, "stale refresh response must not overwrite credentials once needs_reauth has been set")
	assert.Equal(t, "refresh-token", token.RefreshToken)
}

func TestRefreshAccessToken_CASLostToConcurrentActiveRefresh_ReturnsNilNotExpired(t *testing.T) {
	// The CAS lost not because the credential died, but because a concurrent
	// refresh of the same row (e.g. from another cluster node) already won
	// the race and left the row active with fresh credentials. This attempt's
	// own (now-discarded) result must not be treated as a dead credential —
	// no ErrOAuth2TokenExpired, no NeedsReauth. Mirrors
	// TestTokenRefreshWorker_ConcurrentReauth_DoesNotOverwriteStaleRefresh's
	// blocking-server shape, but the concurrent write here keeps status
	// "active" instead of flipping to needs_reauth.
	started := make(chan struct{})
	unblock := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-unblock
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "stale-refreshed-access-token",
			"refresh_token": "stale-refreshed-refresh-token",
			"token_type":    "bearer",
			"expires_in":    3600,
		})
	}))
	defer server.Close()

	store := newTestConfigStore()
	_, tokenID := seedFixtures(t, store, server.URL+"/token")
	provider := newTestProvider(store)

	var wg sync.WaitGroup
	wg.Add(1)
	var refreshErr error
	go func() {
		defer wg.Done()
		refreshErr = provider.RefreshAccessToken(context.Background(), tokenID)
	}()

	<-started
	// Simulate a concurrent refresh elsewhere winning the race: the row's
	// refresh_token moves past what this in-flight attempt read, but status
	// stays active — the credential is fine, just refreshed by someone else.
	store.mu.Lock()
	winner := *store.oauthTokens[tokenID]
	winner.AccessToken = "winner-access-token"
	winner.RefreshToken = "winner-refresh-token"
	store.oauthTokens[tokenID] = &winner
	store.mu.Unlock()
	close(unblock)
	wg.Wait()

	assert.NoError(t, refreshErr, "a CAS loss to a still-active concurrent refresh must not surface as an error")
	assert.NotErrorIs(t, refreshErr, schemas.ErrOAuth2TokenExpired)

	token, err := store.GetOauthTokenByID(context.Background(), tokenID)
	require.NoError(t, err)
	assert.Equal(t, "active", token.Status)
	assert.Equal(t, "winner-access-token", token.AccessToken, "the winning concurrent refresh's credentials must survive, not this attempt's discarded result")
	assert.Equal(t, "winner-refresh-token", token.RefreshToken)
}

// rotatingGrant stands in for an authorization server that rotates the refresh
// token on every use and revokes the whole grant when a retired one comes back,
// as Notion's MCP server does. The first redemption waits until every ready
// channel is closed, then until a second request arrives or hold elapses, so
// two unserialized refreshes overlap.
type rotatingGrant struct {
	mu       sync.Mutex
	current  string
	issued   int
	revoked  bool
	requests atomic.Int32
	second   chan struct{}
}

func newRotatingGrantServer(t *testing.T, initialRefreshToken string, hold time.Duration, ready ...<-chan struct{}) (*httptest.Server, *rotatingGrant) {
	t.Helper()
	grant := &rotatingGrant{current: initialRefreshToken, second: make(chan struct{})}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch grant.requests.Add(1) {
		case 1:
			for _, read := range ready {
				select {
				case <-read:
				case <-time.After(5 * time.Second):
				}
			}
			select {
			case <-grant.second:
			case <-time.After(hold):
			}
		case 2:
			close(grant.second)
		}
		require.NoError(t, r.ParseForm())
		presented := r.PostForm.Get("refresh_token")
		grant.mu.Lock()
		defer grant.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if grant.revoked || presented != grant.current {
			grant.revoked = true
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]string{"error": "invalid_grant", "error_description": "refresh token reused; grant revoked"})
			return
		}
		grant.issued++
		grant.current = fmt.Sprintf("rotated-refresh-%d", grant.issued)
		json.NewEncoder(w).Encode(map[string]any{
			"access_token":  fmt.Sprintf("rotated-access-%d", grant.issued),
			"refresh_token": grant.current,
			"token_type":    "bearer",
			"expires_in":    3600,
		})
	}))
	t.Cleanup(server.Close)
	return server, grant
}

// readSignalStore signals once when its replica first reads a token row.
type readSignalStore struct {
	*testConfigStore
	once sync.Once
	read chan struct{}
}

func (s *readSignalStore) GetOauthTokenByID(ctx context.Context, id string) (*tables.TableMCPOauthToken, error) {
	s.once.Do(func() { close(s.read) })
	return s.testConfigStore.GetOauthTokenByID(ctx, id)
}

// Two replicas sharing one store refresh the same token at once against an
// upstream that revokes the grant on refresh-token reuse: only one may redeem it.
// The upstream answers only after both replicas have read the row, so each saw
// the refresh token before either could rotate it.
func TestRefreshAccessToken_ReplicasSerializeRotatingRefresh(t *testing.T) {
	store := newTestConfigStore()
	views := []*readSignalStore{{testConfigStore: store, read: make(chan struct{})}, {testConfigStore: store, read: make(chan struct{})}}
	server, grant := newRotatingGrantServer(t, "refresh-token", 300*time.Millisecond, views[0].read, views[1].read)
	_, tokenID := seedFixtures(t, store, server.URL+"/token")
	logger := bifrost.NewDefaultLogger(schemas.LogLevelError)
	replicaA, replicaB := NewOAuth2Provider(views[0], logger), NewOAuth2Provider(views[1], logger)
	replicaA.retryBaseDelay, replicaB.retryBaseDelay = time.Millisecond, time.Millisecond

	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i, replica := range []*OAuth2Provider{replicaA, replicaB} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = replica.RefreshAccessToken(context.Background(), tokenID)
		}()
	}
	wg.Wait()

	assert.NoError(t, errs[0])
	assert.NoError(t, errs[1])
	assert.Equal(t, int32(1), grant.requests.Load(), "only one replica may redeem the refresh token")
	token, err := store.GetOauthTokenByID(context.Background(), tokenID)
	require.NoError(t, err)
	assert.Equal(t, "active", token.Status, "status_reason=%q", token.StatusReason)
	assert.Equal(t, "rotated-refresh-1", token.RefreshToken)
	assert.Equal(t, "rotated-access-1", token.AccessToken)
	grant.mu.Lock()
	defer grant.mu.Unlock()
	assert.False(t, grant.revoked, "the upstream grant must not be revoked")
}

// A refresh rejected for a refresh token the row no longer holds must not mark
// the row needs_reauth: whoever moved it on left it with working credentials.
func TestRefreshAccessToken_RejectedAfterRowMovedOn_KeepsRowActive(t *testing.T) {
	started := make(chan struct{})
	unblock := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-unblock
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "invalid_grant"})
	}))
	defer server.Close()

	store := newTestConfigStore()
	_, tokenID := seedFixtures(t, store, server.URL+"/token")
	provider := newTestProvider(store)

	var refreshErr error
	done := make(chan struct{})
	go func() {
		defer close(done)
		refreshErr = provider.RefreshAccessToken(context.Background(), tokenID)
	}()
	<-started
	store.mu.Lock()
	winner := *store.oauthTokens[tokenID]
	winner.AccessToken = "winner-access-token"
	winner.RefreshToken = "winner-refresh-token"
	store.oauthTokens[tokenID] = &winner
	store.mu.Unlock()
	close(unblock)
	<-done

	assert.NoError(t, refreshErr)
	token, err := store.GetOauthTokenByID(context.Background(), tokenID)
	require.NoError(t, err)
	assert.Equal(t, "active", token.Status)
	assert.Empty(t, token.StatusReason)
	assert.Equal(t, "winner-refresh-token", token.RefreshToken)
}

func TestTokenRefreshWorker_ConnectionRefused_DoesNotMarkNeedsReauth(t *testing.T) {
	// This is the exact failure mode that triggered this fix: the machine goes
	// offline, DNS fails, and the token endpoint is unreachable. The transport
	// error (client.Do fails) must not mark the token needs_reauth.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	tokenURL := server.URL + "/token"
	server.Close() // close immediately so all connection attempts are refused

	store := newTestConfigStore()
	_, tokenID := seedFixtures(t, store, tokenURL)

	worker := newTestWorker(store)
	worker.refreshExpiredTokens(context.Background())

	token, err := store.GetOauthTokenByID(context.Background(), tokenID)
	require.NoError(t, err)
	assert.Equal(t, "active", token.Status, "connection refused must not mark token needs_reauth")
}

func TestTokenRefreshWorker_400InvalidGrant_MarksNeedsReauth(t *testing.T) {
	// 400 invalid_grant is the canonical RFC 6749 signal that a refresh token
	// has been revoked. Must mark the token needs_reauth.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{
			"error":             "invalid_grant",
			"error_description": "The refresh token has been revoked",
		})
	}))
	defer server.Close()

	store := newTestConfigStore()
	_, tokenID := seedFixtures(t, store, server.URL+"/token")

	worker := newTestWorker(store)
	worker.refreshExpiredTokens(context.Background())

	token, err := store.GetOauthTokenByID(context.Background(), tokenID)
	require.NoError(t, err)
	assert.Equal(t, "needs_reauth", token.Status, "400 invalid_grant must mark token needs_reauth")
}

func TestTokenRefreshWorker_429RateLimit_DoesNotMarkNeedsReauth(t *testing.T) {
	// 429 Too Many Requests is a transient rate limit — not a permanent auth
	// rejection. Must not mark the token needs_reauth.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "1")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer server.Close()

	store := newTestConfigStore()
	_, tokenID := seedFixtures(t, store, server.URL+"/token")

	worker := newTestWorker(store)
	worker.refreshExpiredTokens(context.Background())

	token, err := store.GetOauthTokenByID(context.Background(), tokenID)
	require.NoError(t, err)
	assert.Equal(t, "active", token.Status, "429 rate limit must not mark token needs_reauth")
}

func TestTokenRefreshWorker_400InvalidRequest_DoesNotMarkNeedsReauth(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{
			"error":             "invalid_request",
			"error_description": "Missing required parameter",
		})
	}))
	defer server.Close()

	store := newTestConfigStore()
	_, tokenID := seedFixtures(t, store, server.URL+"/token")

	worker := newTestWorker(store)
	worker.refreshExpiredTokens(context.Background())

	token, err := store.GetOauthTokenByID(context.Background(), tokenID)
	require.NoError(t, err)
	assert.Equal(t, "active", token.Status, "400 invalid_request must not mark token needs_reauth")
}

func TestTokenRefreshWorker_400UnauthorizedClient_MarksNeedsReauth(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{
			"error":             "unauthorized_client",
			"error_description": "Client is not authorized for this grant type",
		})
	}))
	defer server.Close()

	store := newTestConfigStore()
	_, tokenID := seedFixtures(t, store, server.URL+"/token")

	worker := newTestWorker(store)
	worker.refreshExpiredTokens(context.Background())

	token, err := store.GetOauthTokenByID(context.Background(), tokenID)
	require.NoError(t, err)
	assert.Equal(t, "needs_reauth", token.Status, "400 unauthorized_client must mark token needs_reauth")
}

// newRecordingRefreshHook returns a hook callback plus an accessor for the
// (mcpClientID, authMode) pairs it has recorded, safe for concurrent use.
func newRecordingRefreshHook() (func(schemas.CredentialTarget, string), func() [][2]string) {
	var mu sync.Mutex
	var calls [][2]string
	hook := func(target schemas.CredentialTarget, authMode string) {
		mu.Lock()
		defer mu.Unlock()
		label := target.ID
		if target.Kind != schemas.CredentialTargetMCPClient {
			label = string(target.Kind) + "/" + target.ID
		}
		calls = append(calls, [2]string{label, authMode})
	}
	get := func() [][2]string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(calls)
	}
	return hook, get
}

func TestTokenRefreshWorker_OnTokenRefreshed_FiresOnceOnSuccess(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"access_token": "new-access-token",
			"token_type":   "bearer",
			"expires_in":   3600,
		})
	}))
	defer server.Close()

	store := newTestConfigStore()
	seedFixtures(t, store, server.URL+"/token")

	worker := newTestWorker(store)
	hook, calls := newRecordingRefreshHook()
	worker.SetOnTokenRefreshed(hook)
	worker.refreshExpiredTokens(context.Background())

	got := calls()
	require.Len(t, got, 1, "hook must fire exactly once per successful refresh")
	assert.Equal(t, "test-mcp-client-id", got[0][0])
	assert.Equal(t, "shared", got[0][1])
}

func TestTokenRefreshWorker_OnTokenRefreshed_NoFireOnRefreshFailure(t *testing.T) {
	failures := map[string]http.HandlerFunc{
		"permanent 401": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			json.NewEncoder(w).Encode(map[string]string{
				"error": "invalid_grant",
			})
		},
		"transient 503": func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
		},
	}

	for name, handler := range failures {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(handler)
			defer server.Close()

			store := newTestConfigStore()
			seedFixtures(t, store, server.URL+"/token")

			worker := newTestWorker(store)
			hook, calls := newRecordingRefreshHook()
			worker.SetOnTokenRefreshed(hook)
			worker.refreshExpiredTokens(context.Background())

			assert.Empty(t, calls(), "hook must not fire when the refresh fails")
		})
	}
}

func TestTokenRefreshWorker_OnTokenRefreshed_NoFireWhenMCPClientIDEmpty(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"access_token": "new-access-token",
			"token_type":   "bearer",
			"expires_in":   3600,
		})
	}))
	defer server.Close()

	store := newTestConfigStore()
	_, tokenID := seedFixtures(t, store, server.URL+"/token")
	store.oauthTokens[tokenID].TargetID = "" // legacy row with no owning client

	worker := newTestWorker(store)
	hook, calls := newRecordingRefreshHook()
	worker.SetOnTokenRefreshed(hook)
	worker.refreshExpiredTokens(context.Background())

	assert.Empty(t, calls(), "hook must not fire for a token with no MCP client ID")

	token, err := store.GetOauthTokenByID(context.Background(), tokenID)
	require.NoError(t, err)
	assert.Equal(t, "new-access-token", token.AccessToken, "the refresh itself must still run")
}

func TestTokenRefreshWorker_SetOnTokenRefreshed_NilSafe(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"access_token": "new-access-token",
			"token_type":   "bearer",
			"expires_in":   3600,
		})
	}))
	defer server.Close()

	store := newTestConfigStore()
	_, tokenID := seedFixtures(t, store, server.URL+"/token")

	worker := newTestWorker(store)
	hook, calls := newRecordingRefreshHook()
	worker.SetOnTokenRefreshed(hook)
	worker.SetOnTokenRefreshed(nil) // clearing must be safe and must silence the hook

	var nilWorker *OAuthTokenRefreshWorker
	nilWorker.SetOnTokenRefreshed(hook) // nil receiver must not panic (constructor can return nil)

	worker.refreshExpiredTokens(context.Background())

	assert.Empty(t, calls(), "a cleared hook must not fire")

	token, err := store.GetOauthTokenByID(context.Background(), tokenID)
	require.NoError(t, err)
	assert.Equal(t, "new-access-token", token.AccessToken)
}

// seedAdminOauthConfig inserts a minimal authorized oauth_config row —
// enough for InitiateUserOAuthFlow's admin-mode path, which never reaches
// the fields (token URL, scopes) only needed once a flow reaches token
// exchange or upstream-URL construction.
func seedAdminOauthConfig(store *testConfigStore, oauthConfigID string) {
	store.oauthConfigs[oauthConfigID] = &tables.TableOauthConfig{
		ID:          oauthConfigID,
		ClientID:    schemas.NewSecretVar("test-client-id"),
		RedirectURI: "http://localhost/callback",
		Status:      "authorized",
	}
}

// TestInitiateUserOAuthFlow_AdminMode_CreatesFlowWithNoIdentity covers the
// MCPAuthModeAdmin branch: unlike user/vk/session mode, the created row must
// carry no identity at all — no user_id, virtual_key_id, or session_id — since
// an admin-mode flow belongs to the MCP client's shared credential itself,
// not any caller.
func TestInitiateUserOAuthFlow_AdminMode_CreatesFlowWithNoIdentity(t *testing.T) {
	store := newTestConfigStore()
	oauthConfigID := "admin-oauth-config"
	seedAdminOauthConfig(store, oauthConfigID)

	provider := NewOAuth2Provider(store, bifrost.NewDefaultLogger(schemas.LogLevelError))
	ctx := context.Background()

	initiation, flowID, err := provider.InitiateUserOAuthFlow(ctx, oauthConfigID, schemas.MCPClientCredentialTarget("mcp-client-1"), "http://localhost/api/oauth/callback", schemas.MCPAuthModeAdmin, "", "")
	require.NoError(t, err)
	require.NotEmpty(t, flowID)
	require.NotNil(t, initiation)

	flow := store.oauthFlows[flowID]
	require.NotNil(t, flow, "flow row must be created")
	assert.Equal(t, "admin", flow.FlowMode)
	assert.Equal(t, "mcp-client-1", flow.TargetID)
	assert.Equal(t, oauthConfigID, flow.OauthConfigID)
	assert.Empty(t, flow.SessionID, "admin-mode flow must have no session identity")
	assert.Nil(t, flow.UserID, "admin-mode flow must have no user identity")
	assert.Nil(t, flow.VirtualKeyID, "admin-mode flow must have no vk identity")
	assert.Equal(t, "pending", flow.Status)
}

// TestInitiateUserOAuthFlow_AdminMode_ReusesPendingRow mirrors the per-user
// modes' reuse-in-place behavior (InitiateUserOAuthFlow's doc comment: "there
// is exactly one flow row per binding... Reauth never duplicates rows"):
// calling InitiateUserOAuthFlow again for the same (oauthConfigID,
// mcpClientID) while the first admin flow is still 'pending' must update the
// existing row rather than insert a second one.
func TestInitiateUserOAuthFlow_AdminMode_ReusesPendingRow(t *testing.T) {
	store := newTestConfigStore()
	oauthConfigID := "admin-oauth-config"
	seedAdminOauthConfig(store, oauthConfigID)

	provider := NewOAuth2Provider(store, bifrost.NewDefaultLogger(schemas.LogLevelError))
	ctx := context.Background()

	_, flowID1, err := provider.InitiateUserOAuthFlow(ctx, oauthConfigID, schemas.MCPClientCredentialTarget("mcp-client-1"), "http://localhost/api/oauth/callback", schemas.MCPAuthModeAdmin, "", "")
	require.NoError(t, err)
	require.Len(t, store.oauthFlows, 1, "exactly one flow row after first initiation")
	firstState := store.oauthFlows[flowID1].State

	_, flowID2, err := provider.InitiateUserOAuthFlow(ctx, oauthConfigID, schemas.MCPClientCredentialTarget("mcp-client-1"), "http://localhost/api/oauth/callback", schemas.MCPAuthModeAdmin, "", "")
	require.NoError(t, err)

	assert.Equal(t, flowID1, flowID2, "second initiation for the same binding while pending must reuse the same row")
	assert.Len(t, store.oauthFlows, 1, "must not insert a duplicate row")
	assert.NotEqual(t, firstState, store.oauthFlows[flowID2].State, "reused row's CSRF state must still rotate on each initiation")

	// A different mcp_client_id is a different binding — it must get its own
	// row, not reuse mcp-client-1's.
	_, flowID3, err := provider.InitiateUserOAuthFlow(ctx, oauthConfigID, schemas.MCPClientCredentialTarget("mcp-client-2"), "http://localhost/api/oauth/callback", schemas.MCPAuthModeAdmin, "", "")
	require.NoError(t, err)
	assert.NotEqual(t, flowID1, flowID3, "a different mcp_client_id must not reuse another client's admin flow row")
	assert.Len(t, store.oauthFlows, 2)
}

// TestInitiateUserOAuthFlow_KeepsTheTargetsKind pins that a sign-in for a relay records the relay
// on its flow row and never reuses the pending flow of an MCP client with the same ID, and that an
// admin-mode flow exists for MCP clients only. Each sign-in link opens its own kind's page.
func TestInitiateUserOAuthFlow_KeepsTheTargetsKind(t *testing.T) {
	store := newTestConfigStore()
	oauthConfigID := "user-oauth-config"
	seedAdminOauthConfig(store, oauthConfigID)
	provider := NewOAuth2Provider(store, bifrost.NewDefaultLogger(schemas.LogLevelError))
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyGovernanceVirtualKeyID, "vk-1")
	relay := schemas.CredentialTarget{Kind: schemas.CredentialTargetRelay, ID: "shared-id"}

	mcpFlow, mcpFlowID, err := provider.InitiateUserOAuthFlow(ctx, oauthConfigID, schemas.MCPClientCredentialTarget("shared-id"), "http://localhost/api/oauth/callback", schemas.MCPAuthModeVK, "", "")
	require.NoError(t, err)
	relayFlow, relayFlowID, err := provider.InitiateUserOAuthFlow(ctx, oauthConfigID, relay, "http://localhost/api/oauth/callback", schemas.MCPAuthModeVK, "", "")
	require.NoError(t, err)
	assert.Equal(t, "http://localhost/workspace/mcp-sessions/auth?flow="+mcpFlowID, mcpFlow.AuthorizeURL, "an MCP client's sign-in opens the MCP sign-in page")
	assert.Equal(t, "http://localhost/workspace/relay-sessions/auth?flow="+relayFlowID, relayFlow.AuthorizeURL, "a relay's sign-in opens the relay sign-in page")

	assert.NotEqual(t, mcpFlowID, relayFlowID, "a relay sign-in must not reuse an MCP client's pending flow")
	assert.Equal(t, schemas.CredentialTargetRelay, store.oauthFlows[relayFlowID].TargetKind)
	assert.Equal(t, "shared-id", store.oauthFlows[relayFlowID].TargetID)
	assert.Equal(t, schemas.CredentialTargetMCPClient, store.oauthFlows[mcpFlowID].TargetKind)

	_, _, err = provider.InitiateUserOAuthFlow(ctx, oauthConfigID, relay, "http://localhost/api/oauth/callback", schemas.MCPAuthModeAdmin, "", "")
	require.Error(t, err, "an admin-mode flow for a relay must be refused")
}

// TestInitiateUserOAuthFlow_RecordsTheOriginOfTheLatestSignIn pins that a sign-in records the
// dashboard page it starts from, and that a pending flow reused by a later sign-in (a tool
// call's sign-in link, say) takes that sign-in's origin, so its callback does not send the
// caller to a page they never left. Moving the destination does not rotate the attempt.
func TestInitiateUserOAuthFlow_RecordsTheOriginOfTheLatestSignIn(t *testing.T) {
	store := newTestConfigStore()
	oauthConfigID := "user-oauth-config"
	seedAdminOauthConfig(store, oauthConfigID)
	provider := NewOAuth2Provider(store, bifrost.NewDefaultLogger(schemas.LogLevelError))
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyUserID, "alice")

	_, flowID, err := provider.InitiateUserOAuthFlow(ctx, oauthConfigID, schemas.MCPClientCredentialTarget("mcp-client-1"), "http://localhost/api/oauth/callback", schemas.MCPAuthModeUser, tables.MCPOauthFlowOriginHome, "https://app.example.com/mcp/done")
	require.NoError(t, err)
	assert.Equal(t, tables.MCPOauthFlowOriginHome, store.oauthFlows[flowID].Origin)
	assert.Equal(t, "https://app.example.com/mcp/done", store.oauthFlows[flowID].ReturnURL)
	state, verifier, expiresAt := store.oauthFlows[flowID].State, store.oauthFlows[flowID].CodeVerifier, store.oauthFlows[flowID].ExpiresAt

	_, reusedID, err := provider.InitiateUserOAuthFlow(ctx, oauthConfigID, schemas.MCPClientCredentialTarget("mcp-client-1"), "http://localhost/api/oauth/callback", schemas.MCPAuthModeUser, "", "")
	require.NoError(t, err)

	require.Equal(t, flowID, reusedID, "the pending row is reused")
	assert.Empty(t, store.oauthFlows[reusedID].Origin)
	assert.Empty(t, store.oauthFlows[reusedID].ReturnURL, "a reused flow forgets the return URL of an earlier sign-in")
	assert.Equal(t, state, store.oauthFlows[reusedID].State, "a tool call during a Home-started sign-in must not rotate its state")
	assert.Equal(t, verifier, store.oauthFlows[reusedID].CodeVerifier, "nor its PKCE verifier")
	assert.True(t, expiresAt.Equal(store.oauthFlows[reusedID].ExpiresAt), "nor move its expiry")

	_, movedID, err := provider.InitiateUserOAuthFlow(ctx, oauthConfigID, schemas.MCPClientCredentialTarget("mcp-client-1"), "http://localhost/api/oauth/callback", schemas.MCPAuthModeUser, "", "https://other.example.com/back")
	require.NoError(t, err)
	require.Equal(t, flowID, movedID)
	assert.Equal(t, "https://other.example.com/back", store.oauthFlows[flowID].ReturnURL)
	assert.Equal(t, state, store.oauthFlows[flowID].State, "naming another return URL must not rotate the state")
}

// TestInitiateUserOAuthFlow_DestinationWriteLeavesAClaimedFlowAlone: a callback that claims the
// flow between a start's lookup and its destination write keeps the claim, so the same state
// cannot be claimed a second time.
func TestInitiateUserOAuthFlow_DestinationWriteLeavesAClaimedFlowAlone(t *testing.T) {
	store := newTestConfigStore()
	seedAdminOauthConfig(store, "cfg-1")
	provider := NewOAuth2Provider(store, bifrost.NewDefaultLogger(schemas.LogLevelError))
	ctx := perUserFlowCtx(schemas.MCPAuthModeUser, "alice")
	const redirectURI = "http://localhost/api/oauth/callback"

	first, flowID, err := provider.InitiateUserOAuthFlow(ctx, "cfg-1", schemas.MCPClientCredentialTarget("mcp-client-1"), redirectURI, schemas.MCPAuthModeUser, "", "https://app.example.com/a")
	require.NoError(t, err)

	// The callback claims the row right after the next start has read it as pending.
	store.afterFlowLookup = func() {
		store.afterFlowLookup = nil
		store.oauthFlows[flowID].Status = "claiming"
	}
	again, againID, err := provider.InitiateUserOAuthFlow(ctx, "cfg-1", schemas.MCPClientCredentialTarget("mcp-client-1"), redirectURI, schemas.MCPAuthModeUser, "", "https://app.example.com/b")
	require.NoError(t, err)

	assert.Equal(t, flowID, againID)
	assert.Equal(t, first.State, again.State)
	row := store.oauthFlows[flowID]
	assert.Equal(t, "claiming", row.Status, "the claim must survive the start's write")
	assert.Equal(t, "https://app.example.com/a", row.ReturnURL, "a claimed flow keeps the destination it was claimed with")
	assert.Equal(t, first.State, row.State)
}

// perUserFlowCtx returns a context carrying the identity mode needs.
func perUserFlowCtx(mode schemas.MCPAuthMode, identity string) *schemas.BifrostContext {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	switch mode {
	case schemas.MCPAuthModeUser:
		ctx.SetValue(schemas.BifrostContextKeyUserID, identity)
	case schemas.MCPAuthModeVK:
		ctx.SetValue(schemas.BifrostContextKeyGovernanceVirtualKeyID, identity)
	case schemas.MCPAuthModeSession:
		ctx.SetValue(schemas.BifrostContextKeyMCPSessionID, identity)
	}
	return ctx
}

// TestInitiateUserOAuthFlow_KeepsPendingPerUserAttempt: starting a per-user flow again while it
// is pending hands back the same attempt, so a sign-in already at the consent page still
// completes. A changed config or redirect URI, an expired row, and a claiming row do not.
func TestInitiateUserOAuthFlow_KeepsPendingPerUserAttempt(t *testing.T) {
	const redirectURI = "http://localhost/api/oauth/callback"
	newProvider := func() (*testConfigStore, *OAuth2Provider) {
		store := newTestConfigStore()
		seedAdminOauthConfig(store, "cfg-1")
		seedAdminOauthConfig(store, "cfg-2")
		return store, NewOAuth2Provider(store, bifrost.NewDefaultLogger(schemas.LogLevelError))
	}

	for _, mode := range []schemas.MCPAuthMode{schemas.MCPAuthModeUser, schemas.MCPAuthModeVK, schemas.MCPAuthModeSession} {
		t.Run("repeated start keeps the attempt, "+string(mode), func(t *testing.T) {
			store, provider := newProvider()
			ctx := perUserFlowCtx(mode, "id-1")
			first, flowID, err := provider.InitiateUserOAuthFlow(ctx, "cfg-1", schemas.MCPClientCredentialTarget("mcp-client-1"), redirectURI, mode, "", "")
			require.NoError(t, err)
			row := *store.oauthFlows[flowID]

			for range 3 {
				again, againID, err := provider.InitiateUserOAuthFlow(ctx, "cfg-1", schemas.MCPClientCredentialTarget("mcp-client-1"), redirectURI, mode, "", "")
				require.NoError(t, err)
				assert.Equal(t, flowID, againID)
				assert.Equal(t, first.State, again.State)
				assert.True(t, first.ExpiresAt.Equal(again.ExpiresAt), "the expiry does not slide")
			}
			require.Len(t, store.oauthFlows, 1)
			assert.Equal(t, row.State, store.oauthFlows[flowID].State)
			assert.Equal(t, row.CodeVerifier, store.oauthFlows[flowID].CodeVerifier)
			assert.True(t, row.ExpiresAt.Equal(store.oauthFlows[flowID].ExpiresAt))

			// Another identity never gets this attempt.
			_, otherID, err := provider.InitiateUserOAuthFlow(perUserFlowCtx(mode, "id-2"), "cfg-1", schemas.MCPClientCredentialTarget("mcp-client-1"), redirectURI, mode, "", "")
			require.NoError(t, err)
			assert.NotEqual(t, flowID, otherID)
			assert.NotEqual(t, row.State, store.oauthFlows[otherID].State)
		})
	}

	rotates := func(t *testing.T, change func(store *testConfigStore, flowID string) (configID, redirect string)) {
		store, provider := newProvider()
		ctx := perUserFlowCtx(schemas.MCPAuthModeUser, "alice")
		_, flowID, err := provider.InitiateUserOAuthFlow(ctx, "cfg-1", schemas.MCPClientCredentialTarget("mcp-client-1"), redirectURI, schemas.MCPAuthModeUser, "", "")
		require.NoError(t, err)
		state := store.oauthFlows[flowID].State
		configID, redirect := change(store, flowID)
		_, againID, err := provider.InitiateUserOAuthFlow(ctx, configID, schemas.MCPClientCredentialTarget("mcp-client-1"), redirect, schemas.MCPAuthModeUser, "", "")
		require.NoError(t, err)
		assert.Equal(t, flowID, againID, "the pending row is still updated in place")
		assert.NotEqual(t, state, store.oauthFlows[flowID].State)
		assert.True(t, store.oauthFlows[flowID].ExpiresAt.After(time.Now().Add(14*time.Minute)), "a fresh attempt gets a fresh window")
	}
	t.Run("another OAuth config rotates", func(t *testing.T) {
		rotates(t, func(*testConfigStore, string) (string, string) { return "cfg-2", redirectURI })
	})
	t.Run("another redirect URI rotates", func(t *testing.T) {
		rotates(t, func(*testConfigStore, string) (string, string) { return "cfg-1", "http://other/api/oauth/callback" })
	})
	t.Run("an expired attempt rotates", func(t *testing.T) {
		rotates(t, func(store *testConfigStore, flowID string) (string, string) {
			store.oauthFlows[flowID].ExpiresAt = time.Now().Add(-time.Second)
			return "cfg-1", redirectURI
		})
	})

	t.Run("a claiming row is left alone and the pending one beside it is kept", func(t *testing.T) {
		store, provider := newProvider()
		ctx := perUserFlowCtx(schemas.MCPAuthModeUser, "alice")
		_, claimingID, err := provider.InitiateUserOAuthFlow(ctx, "cfg-1", schemas.MCPClientCredentialTarget("mcp-client-1"), redirectURI, schemas.MCPAuthModeUser, "", "")
		require.NoError(t, err)
		store.oauthFlows[claimingID].Status = "claiming"
		claimingState := store.oauthFlows[claimingID].State

		_, pendingID, err := provider.InitiateUserOAuthFlow(ctx, "cfg-1", schemas.MCPClientCredentialTarget("mcp-client-1"), redirectURI, schemas.MCPAuthModeUser, "", "")
		require.NoError(t, err)
		require.NotEqual(t, claimingID, pendingID, "a claiming row is never reused")
		pendingState := store.oauthFlows[pendingID].State

		for range 5 {
			_, againID, err := provider.InitiateUserOAuthFlow(ctx, "cfg-1", schemas.MCPClientCredentialTarget("mcp-client-1"), redirectURI, schemas.MCPAuthModeUser, "", "")
			require.NoError(t, err)
			require.Equal(t, pendingID, againID, "the pending row wins over the claiming one")
		}
		require.Len(t, store.oauthFlows, 2)
		assert.Equal(t, pendingState, store.oauthFlows[pendingID].State)
		assert.Equal(t, claimingState, store.oauthFlows[claimingID].State)
	})
}

// BenchmarkInitiateUserOAuthFlowRepeatedStart measures a start that finds a pending attempt:
// kept for the per-user modes, rotated for admin.
func BenchmarkInitiateUserOAuthFlowRepeatedStart(b *testing.B) {
	for _, mode := range []schemas.MCPAuthMode{schemas.MCPAuthModeUser, schemas.MCPAuthModeVK, schemas.MCPAuthModeSession, schemas.MCPAuthModeAdmin} {
		b.Run(string(mode), func(b *testing.B) {
			store := newTestConfigStore()
			seedAdminOauthConfig(store, "cfg-1")
			provider := NewOAuth2Provider(store, bifrost.NewDefaultLogger(schemas.LogLevelError))
			ctx := perUserFlowCtx(mode, "id-1")
			if _, _, err := provider.InitiateUserOAuthFlow(ctx, "cfg-1", schemas.MCPClientCredentialTarget("mcp-client-1"), "http://localhost/api/oauth/callback", mode, "", ""); err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				if _, _, err := provider.InitiateUserOAuthFlow(ctx, "cfg-1", schemas.MCPClientCredentialTarget("mcp-client-1"), "http://localhost/api/oauth/callback", mode, "", ""); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// TestPerUserOAuthSweepWorker_SweepsAbandonedSharedInstall reproduces an
// abandoned shared-OAuth install against a real SQLite config store: the UI
// Create flow runs InitiateOAuthFlow, which writes a pending oauth_configs row
// plus its admin flow row, and the user closes the authorize popup. Once the
// flow has expired and the grace period has passed, the sweep must remove the
// config row, not just the flow. A pending config still linked to an MCP
// client (the config.json bootstrap shape) must survive, and so must that
// client: config_mcp_clients.oauth_config_id cascades on delete.
func TestPerUserOAuthSweepWorker_SweepsAbandonedSharedInstall(t *testing.T) {
	ctx := context.Background()
	logger := bifrost.NewDefaultLogger(schemas.LogLevelError)
	store, err := configstore.NewConfigStore(ctx, &configstore.Config{
		Enabled: true,
		Type:    configstore.ConfigStoreTypeSQLite,
		Config:  &configstore.SQLiteConfig{Path: t.TempDir() + "/config.db"},
	}, logger)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close(ctx) })

	provider := NewOAuth2Provider(store, logger)
	initiate := func() string {
		initiation, err := provider.InitiateOAuthFlow(ctx, &schemas.OAuth2Config{
			ClientID:     schemas.NewSecretVar("client-id"),
			AuthorizeURL: "https://auth.example.com/authorize",
			TokenURL:     "https://auth.example.com/token",
			RedirectURI:  "http://localhost/api/oauth/callback",
			ServerURL:    "https://mcp.example.com",
		})
		require.NoError(t, err)
		return initiation.OauthConfigID
	}
	abandonedID := initiate()
	linkedID := initiate()
	require.NoError(t, store.DB().WithContext(ctx).Create(&tables.TableMCPClient{
		ClientID:       "linked-client",
		Name:           "linked",
		ConnectionType: "http",
		AuthType:       "oauth",
		OauthConfigID:  &linkedID,
	}).Error)

	// Age both installs past the flow expiry and the sweep's grace period.
	past := time.Now().Add(-2 * time.Hour)
	require.NoError(t, store.DB().WithContext(ctx).Model(&tables.TableOauthConfig{}).
		Where("id IN ?", []string{abandonedID, linkedID}).Update("created_at", past).Error)
	require.NoError(t, store.DB().WithContext(ctx).Model(&tables.TableMCPOauthFlow{}).
		Where("oauth_config_id IN ?", []string{abandonedID, linkedID}).Update("expires_at", past).Error)

	worker := NewPerUserOAuthSweepWorker(provider, 0, logger)
	require.NotNil(t, worker)
	worker.Start(ctx)
	t.Cleanup(worker.Stop)

	configExists := func(id string) bool {
		var n int64
		require.NoError(t, store.DB().WithContext(ctx).Model(&tables.TableOauthConfig{}).Where("id = ?", id).Count(&n).Error)
		return n > 0
	}
	require.Eventually(t, func() bool { return !configExists(abandonedID) }, 3*time.Second, 50*time.Millisecond,
		"abandoned pending oauth_configs row must be swept once its flow has expired")
	assert.True(t, configExists(linkedID), "a pending oauth_configs row linked to an MCP client must not be swept")
	var clients int64
	require.NoError(t, store.DB().WithContext(ctx).Model(&tables.TableMCPClient{}).Where("client_id = ?", "linked-client").Count(&clients).Error)
	assert.Equal(t, int64(1), clients, "sweeping must never cascade-delete an MCP client")
}

// sweepCountingStore counts the per-user OAuth sweep's deletes.
type sweepCountingStore struct {
	*testConfigStore
	flowSweeps   atomic.Int32
	configSweeps atomic.Int32
	orphanSweeps atomic.Int32
}

func (s *sweepCountingStore) DeleteExpiredOauthUserSessions(context.Context) (int64, error) {
	s.flowSweeps.Add(1)
	return 0, nil
}

func (s *sweepCountingStore) DeleteAbandonedOauthConfigs(context.Context, time.Duration) (int64, error) {
	s.configSweeps.Add(1)
	return 0, nil
}

func (s *sweepCountingStore) DeleteOrphanedOauthUserTokens(context.Context, time.Duration) (int64, error) {
	s.orphanSweeps.Add(1)
	return 0, nil
}

// TestPerUserOAuthSweepWorker_GateDecidesEverySweep pins that the sweep gate is
// consulted before every sweep (expired flows, abandoned OAuth configs and
// orphaned tokens), the one run on start included: a closed gate deletes
// nothing, an open one deletes, and clearing it sweeps unconditionally.
func TestPerUserOAuthSweepWorker_GateDecidesEverySweep(t *testing.T) {
	newWorker := func(t *testing.T) (*PerUserOAuthSweepWorker, *sweepCountingStore) {
		t.Helper()
		store := &sweepCountingStore{testConfigStore: newTestConfigStore()}
		w := NewPerUserOAuthSweepWorker(NewOAuth2Provider(store, bifrost.NewDefaultLogger(schemas.LogLevelError)), time.Hour, nil)
		require.NotNil(t, w)
		return w, store
	}

	t.Run("run on start", func(t *testing.T) {
		w, store := newWorker(t)
		consulted := make(chan struct{}, 2)
		w.SetShouldSweepGate(func(context.Context) bool {
			consulted <- struct{}{}
			return false
		})
		w.Start(context.Background())
		defer w.Stop()

		<-consulted
		<-consulted
		assert.Zero(t, store.flowSweeps.Load())
		assert.Zero(t, store.configSweeps.Load())
		assert.Zero(t, store.orphanSweeps.Load())
	})

	t.Run("each sweep", func(t *testing.T) {
		w, store := newWorker(t)
		ctx := context.Background()
		sweep := func() {
			w.sweepExpiredFlows(ctx)
			w.sweepOrphanedTokens(ctx)
		}
		var open atomic.Bool
		w.SetShouldSweepGate(func(context.Context) bool { return open.Load() })

		sweep()
		assert.Zero(t, store.flowSweeps.Load(), "closed gate")
		assert.Zero(t, store.configSweeps.Load(), "closed gate")
		assert.Zero(t, store.orphanSweeps.Load(), "closed gate")

		open.Store(true)
		sweep()
		assert.EqualValues(t, 1, store.flowSweeps.Load(), "open gate")
		assert.EqualValues(t, 1, store.configSweeps.Load(), "open gate")
		assert.EqualValues(t, 1, store.orphanSweeps.Load(), "open gate")

		w.SetShouldSweepGate(nil)
		sweep()
		assert.EqualValues(t, 2, store.flowSweeps.Load(), "no gate")
		assert.EqualValues(t, 2, store.configSweeps.Load(), "no gate")
		assert.EqualValues(t, 2, store.orphanSweeps.Load(), "no gate")
	})
}
