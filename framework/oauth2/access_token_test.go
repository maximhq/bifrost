package oauth2

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sort"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/livestore/livestoretest"
)

// newAccessTokenTestStore seeds an authorized oauth_config row (no token yet)
// pointed at tokenURL for refresh calls. Mirrors seedFixtures' config shape.
func newAccessTokenTestStore(tokenURL string) (*testConfigStore, string) {
	store := newTestConfigStore()
	oauthConfigID := "cfg-access-token"
	store.oauthConfigs[oauthConfigID] = &tables.TableOauthConfig{
		ID:          oauthConfigID,
		ClientID:    schemas.NewSecretVar("test-client-id"),
		TokenURL:    tokenURL,
		RedirectURI: "http://localhost/callback",
		Scopes:      `["read"]`,
		Status:      "authorized",
	}
	return store, oauthConfigID
}

// seedAccessToken inserts a token row of the given authMode ("shared" or
// "admin") linked to oauthConfigID.
func seedAccessToken(store *testConfigStore, oauthConfigID, authMode, tokenID, accessToken, refreshToken string, expiresAt *time.Time) {
	store.oauthTokens[tokenID] = &tables.TableMCPOauthToken{
		ID:            tokenID,
		AuthMode:      authMode,
		OauthConfigID: oauthConfigID,
		// Admin rows are looked up by mcp_client_id (the key every admin row
		// carries); the tests reuse the same identifier for both lookups.
		MCPClientID:  oauthConfigID,
		Status:       "active",
		AccessToken:  accessToken,
		RefreshToken: refreshToken,
		TokenType:    "Bearer",
		ExpiresAt:    expiresAt,
		Scopes:       "[]",
	}
}

// accessTokenGetter abstracts over GetAccessToken and GetAdminAccessToken so
// the four resolution cases below (active / expired-with-refresh /
// expired-without-refresh / missing token) run once per caller and pin that
// both funnel through the same resolveAccessToken behavior.
type accessTokenGetter struct {
	name     string
	authMode string
	get      func(p *OAuth2Provider, ctx context.Context, oauthConfigID string) (string, error)
}

var accessTokenGetters = []accessTokenGetter{
	{
		name:     "GetAccessToken",
		authMode: "shared",
		get: func(p *OAuth2Provider, ctx context.Context, oauthConfigID string) (string, error) {
			return p.GetAccessToken(ctx, oauthConfigID)
		},
	},
	{
		name:     "GetAdminAccessToken",
		authMode: "admin",
		get: func(p *OAuth2Provider, ctx context.Context, oauthConfigID string) (string, error) {
			return p.GetAdminAccessToken(ctx, oauthConfigID)
		},
	},
}

// TestAccessToken_ActiveToken_ReturnsItDirectly verifies a live, non-expired
// token is returned as-is (sanitized), with no refresh call made — for both
// GetAccessToken (shared-mode) and GetAdminAccessToken (admin-mode), since
// both funnel through the same resolveAccessToken helper.
func TestAccessToken_ActiveToken_ReturnsItDirectly(t *testing.T) {
	for _, g := range accessTokenGetters {
		t.Run(g.name, func(t *testing.T) {
			refreshCalled := false
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				refreshCalled = true
				w.Header().Set("Content-Type", "application/json")
				json.NewEncoder(w).Encode(map[string]any{"access_token": "should-not-be-used", "token_type": "bearer"})
			}))
			defer server.Close()

			store, oauthConfigID := newAccessTokenTestStore(server.URL + "/token")
			seedAccessToken(store, oauthConfigID, g.authMode, "tok-1", " current-access-token \n", "refresh-token", bifrost.Ptr(time.Now().Add(time.Hour)))

			provider := newCachingProvider(t, store, bifrost.NewDefaultLogger(schemas.LogLevelError))
			token, err := g.get(provider, context.Background(), oauthConfigID)
			require.NoError(t, err)
			assert.Equal(t, "current-access-token", token, "must return the sanitized (trimmed) access token")
			assert.False(t, refreshCalled, "an unexpired token must not trigger a refresh call")
		})
	}
}

// TestAccessToken_ExpiredTokenWithRefresh_RefreshesAndReturnsNewToken
// verifies an expired token with a refresh token available is refreshed via
// the upstream token endpoint and the new access token is returned.
func TestAccessToken_ExpiredTokenWithRefresh_RefreshesAndReturnsNewToken(t *testing.T) {
	for _, g := range accessTokenGetters {
		t.Run(g.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				json.NewEncoder(w).Encode(map[string]any{
					"access_token": "refreshed-access-token",
					"token_type":   "bearer",
					"expires_in":   3600,
				})
			}))
			defer server.Close()

			store, oauthConfigID := newAccessTokenTestStore(server.URL + "/token")
			seedAccessToken(store, oauthConfigID, g.authMode, "tok-1", "old-access-token", "refresh-token", bifrost.Ptr(time.Now().Add(-time.Minute)))

			provider := newCachingProvider(t, store, bifrost.NewDefaultLogger(schemas.LogLevelError))
			token, err := g.get(provider, context.Background(), oauthConfigID)
			require.NoError(t, err)
			assert.Equal(t, "refreshed-access-token", token)

			stored, err := store.GetOauthTokenByID(context.Background(), "tok-1")
			require.NoError(t, err)
			assert.Equal(t, "refreshed-access-token", stored.AccessToken, "the reload-after-refresh path must persist the new token")
		})
	}
}

// TestAccessToken_ExpiredTokenNoRefresh_ReturnsExpiredError verifies an
// expired token with no refresh token available returns ErrOAuth2TokenExpired
// instead of attempting a refresh call.
func TestAccessToken_ExpiredTokenNoRefresh_ReturnsExpiredError(t *testing.T) {
	for _, g := range accessTokenGetters {
		t.Run(g.name, func(t *testing.T) {
			refreshCalled := false
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				refreshCalled = true
				w.WriteHeader(http.StatusOK)
			}))
			defer server.Close()

			store, oauthConfigID := newAccessTokenTestStore(server.URL + "/token")
			seedAccessToken(store, oauthConfigID, g.authMode, "tok-1", "old-access-token", "", bifrost.Ptr(time.Now().Add(-time.Minute)))

			provider := newCachingProvider(t, store, bifrost.NewDefaultLogger(schemas.LogLevelError))
			token, err := g.get(provider, context.Background(), oauthConfigID)
			require.Error(t, err)
			assert.ErrorIs(t, err, schemas.ErrOAuth2TokenExpired)
			assert.Empty(t, token)
			assert.False(t, refreshCalled, "no refresh token available must short-circuit locally, never reach the token endpoint")
			// Nothing can renew it, so the credential is marked for re-authorization like a rejected refresh.
			assert.Equal(t, "needs_reauth", store.oauthTokens["tok-1"].Status)
			assert.Equal(t, unrenewableTokenReason, store.oauthTokens["tok-1"].StatusReason)
		})
	}
}

// TestAccessToken_MissingToken_ReturnsError verifies that when the oauth
// config exists but has no token row of the caller's auth mode, a plain
// (non-sentinel) "no token linked" error is returned — even when an active
// token exists under the *other* auth mode, which pins the shared/admin
// credential boundary: a resolver bug that ignored auth_mode entirely would
// otherwise still pass this test with no token row seeded at all.
func TestAccessToken_MissingToken_ReturnsError(t *testing.T) {
	for _, g := range accessTokenGetters {
		t.Run(g.name, func(t *testing.T) {
			store, oauthConfigID := newAccessTokenTestStore("http://unused/token")
			// No token row seeded for this case's own auth mode, but one is
			// seeded under the opposite mode so the resolver can't accidentally
			// "succeed" by ignoring auth_mode.
			otherMode := "shared"
			if g.authMode == "shared" {
				otherMode = "admin"
			}
			seedAccessToken(store, oauthConfigID, otherMode, "tok-other-mode", "other-mode-token", "refresh-token", bifrost.Ptr(time.Now().Add(time.Hour)))

			provider := newCachingProvider(t, store, bifrost.NewDefaultLogger(schemas.LogLevelError))
			token, err := g.get(provider, context.Background(), oauthConfigID)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "no")
			assert.Contains(t, err.Error(), "token", "a missing row must surface as a plain no-token error")
			assert.Empty(t, token)
		})
	}
}

// TestAccessToken_InactiveTokenStatus_ReturnsExpiredErrorWithoutNetworkCall
// verifies that a token whose own Status is not "active" (e.g. needs_reauth)
// is rejected locally, regardless of ExpiresAt — resolveAccessToken's Status
// check runs before the expiry/refresh check.
func TestAccessToken_InactiveTokenStatus_ReturnsExpiredErrorWithoutNetworkCall(t *testing.T) {
	for _, g := range accessTokenGetters {
		t.Run(g.name, func(t *testing.T) {
			refreshCalled := false
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				refreshCalled = true
				w.WriteHeader(http.StatusOK)
			}))
			defer server.Close()

			store, oauthConfigID := newAccessTokenTestStore(server.URL + "/token")
			seedAccessToken(store, oauthConfigID, g.authMode, "tok-1", "old-access-token", "refresh-token", bifrost.Ptr(time.Now().Add(time.Hour)))
			store.oauthTokens["tok-1"].Status = "needs_reauth"

			provider := newCachingProvider(t, store, bifrost.NewDefaultLogger(schemas.LogLevelError))
			token, err := g.get(provider, context.Background(), oauthConfigID)
			require.Error(t, err)
			assert.ErrorIs(t, err, schemas.ErrOAuth2TokenExpired)
			assert.Empty(t, token)
			assert.False(t, refreshCalled)
		})
	}
}

// TestGetAccessToken_MissingConfig_ReturnsConfigNotFoundError pins
// GetAccessToken's own pre-check (not shared with GetAdminAccessToken, which
// has no equivalent oauth_config lookup): a nonexistent oauth_config_id
// returns the ErrOAuth2ConfigNotFound sentinel.
func TestGetAccessToken_MissingConfig_ReturnsConfigNotFoundError(t *testing.T) {
	store := newTestConfigStore()
	provider := newCachingProvider(t, store, bifrost.NewDefaultLogger(schemas.LogLevelError))

	token, err := provider.GetAccessToken(context.Background(), "does-not-exist")
	require.Error(t, err)
	assert.ErrorIs(t, err, schemas.ErrOAuth2ConfigNotFound)
	assert.Empty(t, token)
}

// SetOauthStandInToken is the test-double equivalent of the real store's mark:
// one stand-in row per client, none for an empty tokenID.
func (s *testConfigStore) SetOauthStandInToken(_ context.Context, mcpClientID, tokenID string, at time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.standInWrites++
	for id, token := range s.oauthTokens {
		if token.MCPClientID != mcpClientID {
			continue
		}
		if id == tokenID {
			token.StoodInAt = &at
		} else {
			token.StoodInAt = nil
		}
	}
	return nil
}

// standIn returns the ID of the row marked as the client's stand-in, "" for none.
func (s *testConfigStore) standIn(mcpClientID string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, token := range s.oauthTokens {
		if token.MCPClientID == mcpClientID && token.StoodInAt != nil {
			return id
		}
	}
	return ""
}

// GetLastSignedInOauthUserTokens is the test-double equivalent of the real
// store's lookup: active per-identity rows of a client, latest sign-in first.
func (s *testConfigStore) GetLastSignedInOauthUserTokens(_ context.Context, mcpClientID string, limit int) ([]tables.TableMCPOauthToken, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var rows []tables.TableMCPOauthToken
	for _, token := range s.oauthTokens {
		if token.MCPClientID != mcpClientID || token.Status != "active" {
			continue
		}
		switch token.AuthMode {
		case "user", "vk", "session":
			rows = append(rows, *token)
		}
	}
	signedIn := func(t tables.TableMCPOauthToken) time.Time {
		if t.SignedInAt != nil {
			return *t.SignedInAt
		}
		return t.CreatedAt
	}
	sort.Slice(rows, func(i, j int) bool { return signedIn(rows[i]).After(signedIn(rows[j])) })
	if len(rows) > limit {
		rows = rows[:limit]
	}
	return rows, nil
}

// seedSignedInToken inserts a caller's token row on the access-token test client.
func seedSignedInToken(store *testConfigStore, oauthConfigID, tokenID, accessToken, refreshToken string, signedInAt time.Time, expiresAt *time.Time) {
	seedAccessToken(store, oauthConfigID, "vk", tokenID, accessToken, refreshToken, expiresAt)
	store.oauthTokens[tokenID].VirtualKeyID = bifrost.Ptr("vk-" + tokenID)
	store.oauthTokens[tokenID].SignedInAt = &signedInAt
}

// TestGetLastUserAccessToken pins which caller's token stands in for a dead
// admin credential: the latest sign-in, not the latest refresh, and the one
// before it when that sign-in can no longer be used.
func TestGetLastUserAccessToken(t *testing.T) {
	now := time.Now()
	valid := bifrost.Ptr(now.Add(time.Hour))
	expired := bifrost.Ptr(now.Add(-time.Hour))

	t.Run("returns the most recent sign-in", func(t *testing.T) {
		store, oauthConfigID := newAccessTokenTestStore("http://unused.invalid/token")
		seedSignedInToken(store, oauthConfigID, "older", "older-token", "", now.Add(-2*time.Hour), valid)
		seedSignedInToken(store, oauthConfigID, "newer", " newer-token\n", "", now.Add(-time.Hour), valid)
		// Refreshed later than either sign-in, which must not make it the last one.
		store.oauthTokens["older"].UpdatedAt = now
		// Admin and shared rows are not callers' sign-ins.
		seedAccessToken(store, oauthConfigID, "admin", "admin-row", "admin-token", "", valid)
		store.oauthTokens["admin-row"].SignedInAt = &now

		provider := newCachingProvider(t, store, bifrost.NewDefaultLogger(schemas.LogLevelError))
		token, err := provider.GetLastUserAccessToken(context.Background(), oauthConfigID, schemas.MCPLastUserCredentialEnabled, 0)
		require.NoError(t, err)
		assert.Equal(t, "newer-token", token)
	})

	t.Run("skips a sign-in that can no longer be used", func(t *testing.T) {
		store, oauthConfigID := newAccessTokenTestStore("http://unused.invalid/token")
		seedSignedInToken(store, oauthConfigID, "older", "older-token", "", now.Add(-2*time.Hour), valid)
		seedSignedInToken(store, oauthConfigID, "newer", "newer-token", "", now.Add(-time.Hour), expired)
		seedSignedInToken(store, oauthConfigID, "revoked", "revoked-token", "", now, valid)
		store.oauthTokens["revoked"].Status = "needs_reauth"

		provider := newCachingProvider(t, store, bifrost.NewDefaultLogger(schemas.LogLevelError))
		token, err := provider.GetLastUserAccessToken(context.Background(), oauthConfigID, schemas.MCPLastUserCredentialEnabled, 0)
		require.NoError(t, err)
		assert.Equal(t, "older-token", token)
	})

	t.Run("refreshes an expired sign-in", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"access_token": "refreshed-token", "token_type": "bearer", "expires_in": 3600})
		}))
		defer server.Close()
		store, oauthConfigID := newAccessTokenTestStore(server.URL + "/token")
		seedSignedInToken(store, oauthConfigID, "newer", "stale-token", "refresh-token", now, expired)

		provider := newCachingProvider(t, store, bifrost.NewDefaultLogger(schemas.LogLevelError))
		token, err := provider.GetLastUserAccessToken(context.Background(), oauthConfigID, schemas.MCPLastUserCredentialEnabled, 0)
		require.NoError(t, err)
		assert.Equal(t, "refreshed-token", token)
	})

	t.Run("stops at a cancelled context instead of refreshing the next sign-in", func(t *testing.T) {
		var refreshes atomic.Int32
		arrived := make(chan struct{}, 2)
		release := make(chan struct{})
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			refreshes.Add(1)
			arrived <- struct{}{}
			<-release
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"access_token": "refreshed-token", "token_type": "bearer", "expires_in": 3600})
		}))
		defer server.Close()
		store, oauthConfigID := newAccessTokenTestStore(server.URL + "/token")
		seedSignedInToken(store, oauthConfigID, "older", "older-stale", "older-refresh", now.Add(-time.Hour), expired)
		seedSignedInToken(store, oauthConfigID, "newer", "newer-stale", "newer-refresh", now, expired)

		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			<-arrived
			cancel()
		}()
		provider := newCachingProvider(t, store, bifrost.NewDefaultLogger(schemas.LogLevelError))
		_, err := provider.GetLastUserAccessToken(ctx, oauthConfigID, schemas.MCPLastUserCredentialEnabled, 0)
		assert.ErrorIs(t, err, context.Canceled)
		time.Sleep(100 * time.Millisecond)
		assert.EqualValues(t, 1, refreshes.Load(), "the next sign-in must not be refreshed for a caller that stopped waiting")
		assert.Zero(t, store.standInWrites, "a cancelled lookup leaves the stand-in record alone")
		close(release)
		_ = provider.RefreshAccessToken(context.Background(), "newer")
	})

	t.Run("no caller signed in", func(t *testing.T) {
		store, oauthConfigID := newAccessTokenTestStore("http://unused.invalid/token")
		provider := newCachingProvider(t, store, bifrost.NewDefaultLogger(schemas.LogLevelError))
		_, err := provider.GetLastUserAccessToken(context.Background(), oauthConfigID, schemas.MCPLastUserCredentialEnabled, 0)
		assert.ErrorIs(t, err, schemas.ErrOAuth2TokenNotFound)
	})

	t.Run("follows the global setting when the client inherits it", func(t *testing.T) {
		store, oauthConfigID := newAccessTokenTestStore("http://unused.invalid/token")
		seedSignedInToken(store, oauthConfigID, "newer", "newer-token", "", now, valid)
		withSetting := func(on bool) *OAuth2Provider {
			p, err := NewOAuth2Provider(store, livestoretest.WithClientSettings(t, configstore.ClientConfig{MCPLastUserCredential: on}), bifrost.NewDefaultLogger(schemas.LogLevelError))
			require.NoError(t, err)
			return p
		}

		provider := withSetting(false)
		_, err := provider.GetLastUserAccessToken(context.Background(), oauthConfigID, schemas.MCPLastUserCredentialInherit, 0)
		assert.ErrorIs(t, err, schemas.ErrOAuth2TokenNotFound, "inherit with the global setting off")
		token, err := provider.GetLastUserAccessToken(context.Background(), oauthConfigID, schemas.MCPLastUserCredentialEnabled, 0)
		require.NoError(t, err, "enabled overrides the global setting")
		assert.Equal(t, "newer-token", token)

		provider = withSetting(true)
		token, err = provider.GetLastUserAccessToken(context.Background(), oauthConfigID, schemas.MCPLastUserCredentialInherit, 0)
		require.NoError(t, err, "inherit with the global setting on")
		assert.Equal(t, "newer-token", token)
		_, err = provider.GetLastUserAccessToken(context.Background(), oauthConfigID, schemas.MCPLastUserCredentialDisabled, 0)
		assert.ErrorIs(t, err, schemas.ErrOAuth2TokenNotFound, "disabled overrides the global setting")
	})

	t.Run("records the sign-in it settles on as the stand-in", func(t *testing.T) {
		store, oauthConfigID := newAccessTokenTestStore("http://unused.invalid/token")
		seedSignedInToken(store, oauthConfigID, "older", "older-token", "", now.Add(-2*time.Hour), valid)
		seedSignedInToken(store, oauthConfigID, "newer", "newer-token", "", now.Add(-time.Hour), valid)
		provider := newCachingProvider(t, store, bifrost.NewDefaultLogger(schemas.LogLevelError))
		enabled := schemas.MCPLastUserCredentialEnabled

		_, err := provider.GetLastUserAccessToken(context.Background(), oauthConfigID, enabled, 0)
		require.NoError(t, err)
		assert.Equal(t, "newer", store.standIn(oauthConfigID))
		_, err = provider.GetLastUserAccessToken(context.Background(), oauthConfigID, enabled, 0)
		require.NoError(t, err)
		assert.Equal(t, 1, store.standInWrites, "a fresh mark is not rewritten on every refresh")

		// The newest sign-in stops being usable: the one before it takes over, and the record follows.
		store.mu.Lock()
		store.oauthTokens["newer"].Status = "needs_reauth"
		store.mu.Unlock()
		token, err := provider.GetLastUserAccessToken(context.Background(), oauthConfigID, enabled, 0)
		require.NoError(t, err)
		assert.Equal(t, "older-token", token)
		assert.Equal(t, "older", store.standIn(oauthConfigID))

		// No usable sign-in is left: nobody is recorded.
		store.mu.Lock()
		store.oauthTokens["older"].Status = "needs_reauth"
		store.mu.Unlock()
		_, err = provider.GetLastUserAccessToken(context.Background(), oauthConfigID, enabled, 0)
		assert.ErrorIs(t, err, schemas.ErrOAuth2TokenNotFound)
		assert.Empty(t, store.standIn(oauthConfigID))

		// A disabled client reads and records nothing.
		writes := store.standInWrites
		_, err = provider.GetLastUserAccessToken(context.Background(), oauthConfigID, schemas.MCPLastUserCredentialDisabled, 0)
		assert.ErrorIs(t, err, schemas.ErrOAuth2TokenNotFound)
		assert.Equal(t, writes, store.standInWrites)
	})

	t.Run("skip passes over sign-ins the MCP server rejected", func(t *testing.T) {
		store, oauthConfigID := newAccessTokenTestStore("http://unused.invalid/token")
		seedSignedInToken(store, oauthConfigID, "older", "older-token", "", now.Add(-2*time.Hour), valid)
		seedSignedInToken(store, oauthConfigID, "newer", "newer-token", "", now.Add(-time.Hour), valid)
		seedSignedInToken(store, oauthConfigID, "dead", "dead-token", "", now.Add(-time.Minute), bifrost.Ptr(now.Add(-time.Second)))
		provider := newCachingProvider(t, store, bifrost.NewDefaultLogger(schemas.LogLevelError))
		enabled := schemas.MCPLastUserCredentialEnabled

		// A sign-in that is unusable locally does not count towards skip.
		token, err := provider.GetLastUserAccessToken(context.Background(), oauthConfigID, enabled, 1)
		require.NoError(t, err)
		assert.Equal(t, "older-token", token)
		assert.Equal(t, "older", store.standIn(oauthConfigID))

		// Past the last usable sign-in there is none, and nobody stays recorded.
		_, err = provider.GetLastUserAccessToken(context.Background(), oauthConfigID, enabled, 2)
		assert.ErrorIs(t, err, schemas.ErrOAuth2TokenNotFound)
		assert.Empty(t, store.standIn(oauthConfigID))
	})
}

// TestGetAdminAccessToken_NoRow_IsTokenNotFound pins the sentinel the
// last_user_credential fallback keys on for a client that kept no admin row.
func TestGetAdminAccessToken_NoRow_IsTokenNotFound(t *testing.T) {
	store, oauthConfigID := newAccessTokenTestStore("http://unused.invalid/token")
	provider := newCachingProvider(t, store, bifrost.NewDefaultLogger(schemas.LogLevelError))
	_, err := provider.GetAdminAccessToken(context.Background(), oauthConfigID)
	assert.ErrorIs(t, err, schemas.ErrOAuth2TokenNotFound)
}
