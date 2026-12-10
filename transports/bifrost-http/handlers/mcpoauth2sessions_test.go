package handlers

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configtables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib/libtest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

func newSessionsHandler(t testing.TB, store *mockOAuth2Store) *OAuth2SessionsHandler {
	t.Helper()
	SetLogger(&mockLogger{})
	h, err := NewOAuth2SessionsHandler(newTestOAuth2Config(t, store, configtables.MCPServerAuthModeBoth, false))
	require.NoError(t, err)
	return h
}

func TestListSessions(t *testing.T) {
	t.Run("returns the grant rows", func(t *testing.T) {
		store := &mockOAuth2Store{sessionRows: []configstore.OAuth2SessionRow{
			{ID: "s1", ClientID: "c1", BfMode: "vk", BfSub: "vk-1", BfSubDisplay: "Alpha VK"},
		}}
		h := newSessionsHandler(t, store)
		ctx := &fasthttp.RequestCtx{}
		h.listSessions(ctx)
		require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode())

		var resp struct {
			Sessions []configstore.OAuth2SessionRow `json:"sessions"`
		}
		require.NoError(t, json.Unmarshal(ctx.Response.Body(), &resp))
		require.Len(t, resp.Sessions, 1)
		assert.Equal(t, "Alpha VK", resp.Sessions[0].BfSubDisplay)
	})

	t.Run("reports the configured access token TTL", func(t *testing.T) {
		h := newSessionsHandler(t, &mockOAuth2Store{})
		libtest.SaveClientSettings(t, h.store, func(s *configstore.ClientConfig) { s.OAuth2ServerConfig.AccessTokenTTL = 1800 })
		ctx := &fasthttp.RequestCtx{}
		h.listSessions(ctx)
		require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode())

		var resp struct {
			AccessTokenTTL int `json:"access_token_ttl"`
		}
		require.NoError(t, json.Unmarshal(ctx.Response.Body(), &resp))
		assert.Equal(t, 1800, resp.AccessTokenTTL)
	})

	t.Run("unset access token TTL reports the default", func(t *testing.T) {
		h := newSessionsHandler(t, &mockOAuth2Store{})
		libtest.SaveClientSettings(t, h.store, func(s *configstore.ClientConfig) { s.OAuth2ServerConfig.AccessTokenTTL = 0 })
		ctx := &fasthttp.RequestCtx{}
		h.listSessions(ctx)

		var resp struct {
			AccessTokenTTL int `json:"access_token_ttl"`
		}
		require.NoError(t, json.Unmarshal(ctx.Response.Body(), &resp))
		assert.Equal(t, configtables.DefaultAccessTokenTTL, resp.AccessTokenTTL)
	})

	t.Run("store error surfaces 500", func(t *testing.T) {
		h := newSessionsHandler(t, &mockOAuth2Store{listErr: errors.New("boom")})
		ctx := &fasthttp.RequestCtx{}
		h.listSessions(ctx)
		assert.Equal(t, fasthttp.StatusInternalServerError, ctx.Response.StatusCode())
	})
}

func TestRevokeSession(t *testing.T) {
	newStore := func(row *configtables.TableOAuth2RefreshToken) *mockOAuth2Store {
		return &mockOAuth2Store{sessionByID: map[string]*configtables.TableOAuth2RefreshToken{row.ID: row}}
	}
	revokeCtx := func(id, callerUserID string) *fasthttp.RequestCtx {
		ctx := &fasthttp.RequestCtx{}
		ctx.SetUserValue("id", id)
		if callerUserID != "" {
			ctx.SetUserValue(schemas.BifrostContextKeyUserID, callerUserID)
		}
		return ctx
	}

	t.Run("vk-mode grant revokes without an identity gate", func(t *testing.T) {
		store := newStore(&configtables.TableOAuth2RefreshToken{ID: "s1", BfMode: "vk", BfSub: "vk-1"})
		h := newSessionsHandler(t, store)
		ctx := revokeCtx("s1", "")
		h.revokeSession(ctx)
		assert.Equal(t, fasthttp.StatusNoContent, ctx.Response.StatusCode())
		assert.Contains(t, store.revokedIDs, "s1")
	})

	t.Run("user-mode grant revokes when the caller matches bf_sub", func(t *testing.T) {
		store := newStore(&configtables.TableOAuth2RefreshToken{ID: "s1", BfMode: "user", BfSub: "user-1"})
		h := newSessionsHandler(t, store)
		ctx := revokeCtx("s1", "user-1")
		h.revokeSession(ctx)
		assert.Equal(t, fasthttp.StatusNoContent, ctx.Response.StatusCode())
	})

	t.Run("revokes a visible grant regardless of caller identity", func(t *testing.T) {
		// The handler applies no local identity gate — caller identity is irrelevant
		// to revoke, which is destructive cleanup, not an action under the grant's
		// identity. Authorization is the scoped store read: a row the caller cannot
		// see comes back not-found (covered by the case below), so any caller who can
		// load the row may revoke it, across all modes. Here a non-owner succeeds.
		store := newStore(&configtables.TableOAuth2RefreshToken{ID: "s1", BfMode: "user", BfSub: "user-1"})
		h := newSessionsHandler(t, store)
		ctx := revokeCtx("s1", "intruder")
		h.revokeSession(ctx)
		assert.Equal(t, fasthttp.StatusNoContent, ctx.Response.StatusCode())
		assert.Contains(t, store.revokedIDs, "s1")
	})

	t.Run("not-visible grant returns 404 without attempting revoke", func(t *testing.T) {
		// A row outside the caller's scope comes back not-found from the scoped read.
		// The handler must 404 and must not fall through to revoke — this is where
		// visibility is actually enforced.
		store := &mockOAuth2Store{sessionByID: map[string]*configtables.TableOAuth2RefreshToken{}}
		h := newSessionsHandler(t, store)
		ctx := revokeCtx("missing", "")
		h.revokeSession(ctx)
		assert.Equal(t, fasthttp.StatusNotFound, ctx.Response.StatusCode())
		assert.Empty(t, store.revokedIDs)
	})

	t.Run("empty id returns 400", func(t *testing.T) {
		h := newSessionsHandler(t, &mockOAuth2Store{})
		ctx := revokeCtx("", "")
		h.revokeSession(ctx)
		assert.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode())
	})
}
