package handlers

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/golang-jwt/jwt/v5"
	"github.com/mark3labs/mcp-go/server"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configtables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/grant"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/framework/livestore/registry"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib/libtest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

// newTestMCPHandler builds an MCPServerHandler around the given config without going through
// NewMCPServerHandler (which needs a live tool manager). No admitter is wired, so admission
// resolves nothing; tests of the admission step install a fakeAdmitter.
func newTestMCPHandler(cfg *lib.Config) *MCPServerHandler {
	h := &MCPServerHandler{config: cfg}
	h.mcpServer = server.NewMCPServer("test", "v0", server.WithToolCapabilities(true))
	h.transport = newMCPTransport(h.mcpServer)
	return h
}

// liveKeys is a live store holding keys and the client settings record of cfg, as one loaded from
// the config store would hold them.
func liveKeys(t *testing.T, cfg *lib.Config, keys ...*configtables.TableVirtualKey) *livestore.Store {
	t.Helper()
	live, err := livestore.New()
	require.NoError(t, err)
	t.Cleanup(live.Close)
	records := []livestore.Record{livestore.Rec(live.Singletons.ClientSettings.Collection, cfg.ClientSettings())}
	for _, k := range keys {
		records = append(records, livestore.Rec(live.Collections.VirtualKeys, registry.VirtualKeyFromTable(k, nil, nil)))
	}
	require.NoError(t, live.LoadRecords(context.Background(), records))
	return live
}

// fakeAdmitter stands in for governance: it hands back a fixed access or a fixed refusal, and
// remembers the context it was asked about.
type fakeAdmitter struct {
	access  schemas.Access
	refusal *schemas.BifrostError
	seen    *schemas.BifrostContext
}

func (f *fakeAdmitter) AdmitMCPGatewayRequest(ctx *schemas.BifrostContext) (schemas.Access, *schemas.BifrostError) {
	f.seen = ctx
	return f.access, f.refusal
}

// fakeAdmitter resolves no slugs; these tests only exercise the plain /mcp route.
func (f *fakeAdmitter) VirtualMCPToolAccess(*schemas.BifrostContext, string, schemas.Access) ([]string, bool) {
	return nil, false
}

func (f *fakeAdmitter) MCPClientToolAccess(*schemas.BifrostContext, string, schemas.Access) ([]string, bool) {
	return nil, false
}

// newRequestCtx returns the pair a request is handled with: the fasthttp request, and a
// BifrostContext standing in for what ConvertToBifrostContext would have produced from it.
func newRequestCtx() (*fasthttp.RequestCtx, *schemas.BifrostContext) {
	return &fasthttp.RequestCtx{}, schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
}

func stringFromCtx(ctx *schemas.BifrostContext, key schemas.BifrostContextKey) string {
	value, _ := ctx.Value(key).(string)
	return value
}

// restrictedAccess is the access of a caller granted the listed tools of one client.
func restrictedAccess(client string, tools ...string) schemas.Access {
	permit := grant.NewPermit(grant.PermitVirtualKey, "vk-1", "Caller Key", true, false, nil,
		[]schemas.MCPPermit{{Client: client + "-id", ClientName: client, Tools: tools}})
	return grant.NewAccess([]schemas.Permit{permit}, "", nil, "", nil)
}

// TestGetVKFromRequest verifies the VK value is extracted from each supported
// header, in priority order, and that non-VK values are ignored. This mirrors
// the inference-path header set (x-bf-vk, Authorization Bearer, x-api-key,
// x-goog-api-key) so MCP and inference stay at parity.
func TestGetVKFromRequest(t *testing.T) {
	const vk = "sk-bf-test-virtual-key"

	cases := []struct {
		name   string
		setup  func(*fasthttp.RequestCtx)
		wantVK string
	}{
		{
			name:   "x-bf-vk header",
			setup:  func(ctx *fasthttp.RequestCtx) { ctx.Request.Header.Set("x-bf-vk", vk) },
			wantVK: vk,
		},
		{
			name:   "Authorization Bearer header",
			setup:  func(ctx *fasthttp.RequestCtx) { ctx.Request.Header.Set("Authorization", "Bearer "+vk) },
			wantVK: vk,
		},
		{
			name:   "x-api-key header",
			setup:  func(ctx *fasthttp.RequestCtx) { ctx.Request.Header.Set("x-api-key", vk) },
			wantVK: vk,
		},
		{
			name:   "x-goog-api-key header",
			setup:  func(ctx *fasthttp.RequestCtx) { ctx.Request.Header.Set("x-goog-api-key", vk) },
			wantVK: vk,
		},
		{
			name:   "xi-api-key header",
			setup:  func(ctx *fasthttp.RequestCtx) { ctx.Request.Header.Set("xi-api-key", vk) },
			wantVK: vk,
		},
		{
			name:   "no header returns empty string",
			setup:  func(*fasthttp.RequestCtx) {},
			wantVK: "",
		},
		{
			name:   "non-VK Bearer token returns empty string",
			setup:  func(ctx *fasthttp.RequestCtx) { ctx.Request.Header.Set("Authorization", "Bearer regular-api-key-123") },
			wantVK: "",
		},
		{
			name:   "non-VK x-goog-api-key returns empty string",
			setup:  func(ctx *fasthttp.RequestCtx) { ctx.Request.Header.Set("x-goog-api-key", "regular-google-key") },
			wantVK: "",
		},
		{
			name: "x-bf-vk takes priority over x-goog-api-key",
			setup: func(ctx *fasthttp.RequestCtx) {
				ctx.Request.Header.Set("x-bf-vk", vk)
				ctx.Request.Header.Set("x-goog-api-key", "sk-bf-other")
			},
			wantVK: vk,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := &fasthttp.RequestCtx{}
			tc.setup(ctx)
			assert.Equal(t, tc.wantVK, getVKFromRequest(ctx))
		})
	}
}

// TestAuthenticate_JWTPath covers the JWT branch of /mcp authentication across modes and identity
// kinds: what is verified, what is refused, and what identity is stamped for governance to resolve.
func TestAuthenticate_JWTPath(t *testing.T) {
	SetLogger(&mockLogger{})
	key, priv := newTestSigningKey(t)

	vkToken := func(sub string) string {
		return mintTestToken(t, priv, key.KID, func(c jwt.MapClaims) {
			c["bf_mode"] = string(schemas.MCPAuthModeVK)
			c["sub"] = sub
		})
	}
	userToken := func(sub string) string {
		return mintTestToken(t, priv, key.KID, func(c jwt.MapClaims) {
			c["bf_mode"] = string(schemas.MCPAuthModeUser)
			c["sub"] = sub
		})
	}
	sessionToken := func(sub string) string {
		return mintTestToken(t, priv, key.KID, func(c jwt.MapClaims) {
			c["bf_mode"] = string(schemas.MCPAuthModeSession)
			c["sub"] = sub
		})
	}

	t.Run("oauth mode: vk JWT stamps the key's value for governance to resolve", func(t *testing.T) {
		activeVK := &configtables.TableVirtualKey{ID: "vk-row-1", Value: *schemas.NewSecretVar("sk-bf-active"), IsActive: new(true)}
		cfg := newTestOAuth2Config(t, &mockOAuth2Store{signingKey: key}, configtables.MCPServerAuthModeOAuth, false)
		cfg.LiveStore = liveKeys(t, cfg, activeVK)
		h := newTestMCPHandler(cfg)

		ctx, bifrostCtx := newRequestCtx()
		ctx.Request.Header.Set("Authorization", "Bearer "+vkToken("vk-row-1"))

		require.NoError(t, h.authenticate(ctx, bifrostCtx))
		assert.Equal(t, "sk-bf-active", stringFromCtx(bifrostCtx, schemas.BifrostContextKeyVirtualKey))
		assert.Empty(t, stringFromCtx(bifrostCtx, schemas.BifrostContextKeyUserID))
	})

	// Whether a key may still be used is governance's answer, read off the grant it resolves, so the
	// same key is refused the same way on every path. Authentication only stamps it.
	t.Run("vk JWT with an inactive key is stamped rather than refused here", func(t *testing.T) {
		inactiveVK := &configtables.TableVirtualKey{ID: "vk-row-1", Value: *schemas.NewSecretVar("sk-bf-x"), IsActive: new(false)}
		cfg := newTestOAuth2Config(t, &mockOAuth2Store{signingKey: key}, configtables.MCPServerAuthModeBoth, false)
		cfg.LiveStore = liveKeys(t, cfg, inactiveVK)
		h := newTestMCPHandler(cfg)

		ctx, bifrostCtx := newRequestCtx()
		ctx.Request.Header.Set("Authorization", "Bearer "+vkToken("vk-row-1"))

		require.NoError(t, h.authenticate(ctx, bifrostCtx))
		assert.Equal(t, "sk-bf-x", stringFromCtx(bifrostCtx, schemas.BifrostContextKeyVirtualKey))
	})

	t.Run("vk JWT for an unknown key is rejected", func(t *testing.T) {
		cfg := newTestOAuth2Config(t, &mockOAuth2Store{signingKey: key}, configtables.MCPServerAuthModeBoth, false)
		cfg.LiveStore = liveKeys(t, cfg)
		h := newTestMCPHandler(cfg)

		ctx, bifrostCtx := newRequestCtx()
		ctx.Request.Header.Set("Authorization", "Bearer "+vkToken("missing-vk"))

		require.Error(t, h.authenticate(ctx, bifrostCtx))
		assert.Empty(t, stringFromCtx(bifrostCtx, schemas.BifrostContextKeyVirtualKey))
	})

	t.Run("vk JWT is rejected once virtual-key identity is disabled and user mode is offered", func(t *testing.T) {
		activeVK := &configtables.TableVirtualKey{ID: "vk-row-1", Value: *schemas.NewSecretVar("sk-bf-active"), IsActive: new(true)}
		store := &mockOAuth2Store{signingKey: key, vksByID: map[string]*configtables.TableVirtualKey{"vk-row-1": activeVK}}
		cfg := newTestOAuth2Config(t, store, configtables.MCPServerAuthModeBoth, false)
		libtest.SaveClientSettings(t, cfg, func(s *configstore.ClientConfig) { s.OAuth2ServerConfig.DisableVKIdentity = true })
		h := newTestMCPHandler(cfg)
		h.identityResolver = &fakeResolver{userModeAvailable: true}

		ctx, bifrostCtx := newRequestCtx()
		ctx.Request.Header.Set("Authorization", "Bearer "+vkToken("vk-row-1"))

		err := h.authenticate(ctx, bifrostCtx)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "no longer accepted")
		assert.NotEmpty(t, ctx.Response.Header.Peek("WWW-Authenticate"))
	})

	t.Run("user JWT without a session stamps the user", func(t *testing.T) {
		store := &mockOAuth2Store{signingKey: key}
		h := newTestMCPHandler(newTestOAuth2Config(t, store, configtables.MCPServerAuthModeBoth, false))

		ctx, bifrostCtx := newRequestCtx()
		ctx.Request.Header.Set("Authorization", "Bearer "+userToken("user-1"))

		require.NoError(t, h.authenticate(ctx, bifrostCtx))
		assert.Equal(t, "user-1", stringFromCtx(bifrostCtx, schemas.BifrostContextKeyUserID))
		assert.Empty(t, stringFromCtx(bifrostCtx, schemas.BifrostContextKeyVirtualKey), "user mode attributes no virtual key")
	})

	t.Run("user JWT is rejected when the user is no longer active", func(t *testing.T) {
		store := &mockOAuth2Store{signingKey: key}
		h := newTestMCPHandler(newTestOAuth2Config(t, store, configtables.MCPServerAuthModeBoth, false))
		h.identityResolver = &fakeResolver{userInactive: true}

		ctx, bifrostCtx := newRequestCtx()
		ctx.Request.Header.Set("Authorization", "Bearer "+userToken("user-1"))

		require.Error(t, h.authenticate(ctx, bifrostCtx))
		assert.Empty(t, stringFromCtx(bifrostCtx, schemas.BifrostContextKeyUserID))
	})

	t.Run("user JWT with a matching session is accepted", func(t *testing.T) {
		store := &mockOAuth2Store{signingKey: key}
		h := newTestMCPHandler(newTestOAuth2Config(t, store, configtables.MCPServerAuthModeBoth, false))

		ctx, bifrostCtx := newRequestCtx()
		ctx.Request.Header.Set("Authorization", "Bearer "+userToken("user-1"))
		ctx.SetUserValue(schemas.BifrostContextKeyUserID, "user-1")

		require.NoError(t, h.authenticate(ctx, bifrostCtx))
	})

	t.Run("user JWT with a mismatched session is rejected", func(t *testing.T) {
		store := &mockOAuth2Store{signingKey: key}
		h := newTestMCPHandler(newTestOAuth2Config(t, store, configtables.MCPServerAuthModeBoth, false))

		ctx, bifrostCtx := newRequestCtx()
		ctx.Request.Header.Set("Authorization", "Bearer "+userToken("user-1"))
		ctx.SetUserValue(schemas.BifrostContextKeyUserID, "someone-else")

		require.Error(t, h.authenticate(ctx, bifrostCtx))
	})

	// A bearer an upstream auth layer verified against its own identity provider is a JWT this
	// server never issued: its key id is not the signing key's. The user that layer stamped is the
	// settled identity, so the token is not verified again here.
	idpToken := mintTestToken(t, priv, "idp-key-id", func(c jwt.MapClaims) {
		c["sub"] = "idp-subject"
	})

	t.Run("both mode: a bearer an upstream auth layer authenticated is accepted as the stamped user", func(t *testing.T) {
		store := &mockOAuth2Store{signingKey: key}
		h := newTestMCPHandler(newTestOAuth2Config(t, store, configtables.MCPServerAuthModeBoth, true))

		ctx, bifrostCtx := newRequestCtx()
		ctx.Request.Header.Set("Authorization", "Bearer "+idpToken)
		bifrostCtx.SetValue(schemas.BifrostContextKeyUserID, "user-1")

		require.NoError(t, h.authenticate(ctx, bifrostCtx))
		assert.Equal(t, "user-1", stringFromCtx(bifrostCtx, schemas.BifrostContextKeyUserID))
		assert.Empty(t, ctx.Response.Header.Peek("WWW-Authenticate"))
	})

	t.Run("both mode: a bearer no upstream auth layer authenticated is refused on its key id", func(t *testing.T) {
		store := &mockOAuth2Store{signingKey: key}
		h := newTestMCPHandler(newTestOAuth2Config(t, store, configtables.MCPServerAuthModeBoth, true))

		ctx, bifrostCtx := newRequestCtx()
		ctx.Request.Header.Set("Authorization", "Bearer "+idpToken)

		err := h.authenticate(ctx, bifrostCtx)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unknown key id")
	})

	t.Run("oauth strict mode verifies the bearer even when an identity is stamped upstream", func(t *testing.T) {
		store := &mockOAuth2Store{signingKey: key}
		h := newTestMCPHandler(newTestOAuth2Config(t, store, configtables.MCPServerAuthModeOAuth, true))

		ctx, bifrostCtx := newRequestCtx()
		ctx.Request.Header.Set("Authorization", "Bearer "+idpToken)
		bifrostCtx.SetValue(schemas.BifrostContextKeyUserID, "user-1")

		err := h.authenticate(ctx, bifrostCtx)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unknown key id")
	})

	t.Run("session JWT is rejected when auth is enforced", func(t *testing.T) {
		store := &mockOAuth2Store{signingKey: key}
		h := newTestMCPHandler(newTestOAuth2Config(t, store, configtables.MCPServerAuthModeBoth, true))

		ctx, bifrostCtx := newRequestCtx()
		ctx.Request.Header.Set("Authorization", "Bearer "+sessionToken("session-abc"))

		require.Error(t, h.authenticate(ctx, bifrostCtx))
		assert.Empty(t, stringFromCtx(bifrostCtx, schemas.BifrostContextKeyMCPSessionID))
	})

	t.Run("session JWT stamps the session when auth is not enforced", func(t *testing.T) {
		store := &mockOAuth2Store{signingKey: key}
		h := newTestMCPHandler(newTestOAuth2Config(t, store, configtables.MCPServerAuthModeBoth, false))

		ctx, bifrostCtx := newRequestCtx()
		ctx.Request.Header.Set("Authorization", "Bearer "+sessionToken("session-abc"))

		require.NoError(t, h.authenticate(ctx, bifrostCtx))
		assert.Equal(t, "session-abc", stringFromCtx(bifrostCtx, schemas.BifrostContextKeyMCPSessionID))
	})

	t.Run("both mode: session token with a header VK is rejected", func(t *testing.T) {
		store := &mockOAuth2Store{signingKey: key}
		h := newTestMCPHandler(newTestOAuth2Config(t, store, configtables.MCPServerAuthModeBoth, false))

		ctx, bifrostCtx := newRequestCtx()
		ctx.Request.Header.Set("Authorization", "Bearer "+sessionToken("session-abc"))
		ctx.Request.Header.Set(string(schemas.BifrostContextKeyVirtualKey), "sk-bf-header")

		err := h.authenticate(ctx, bifrostCtx)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "conflicting credentials")
	})

	t.Run("both mode: vk token with a header VK is rejected", func(t *testing.T) {
		store := &mockOAuth2Store{signingKey: key}
		h := newTestMCPHandler(newTestOAuth2Config(t, store, configtables.MCPServerAuthModeBoth, false))

		ctx, bifrostCtx := newRequestCtx()
		ctx.Request.Header.Set("Authorization", "Bearer "+vkToken("vk-row-1"))
		ctx.Request.Header.Set(string(schemas.BifrostContextKeyVirtualKey), "sk-bf-header")

		err := h.authenticate(ctx, bifrostCtx)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "conflicting credentials")
	})
}

// TestAuthenticate_HeaderAndAnonPath covers header credentials, identities an upstream auth layer
// stamped, anonymous access, and oauth-strict rejection.
func TestAuthenticate_HeaderAndAnonPath(t *testing.T) {
	SetLogger(&mockLogger{})
	key, _ := newTestSigningKey(t)

	// The key is not looked up here: governance resolves it from the value the request converter
	// stamped, and refuses one that does not exist, is inactive or has expired.
	t.Run("headers mode: a header VK is accepted without being looked up", func(t *testing.T) {
		store := &mockOAuth2Store{signingKey: key}
		h := newTestMCPHandler(newTestOAuth2Config(t, store, configtables.MCPServerAuthModeHeaders, true))

		ctx, bifrostCtx := newRequestCtx()
		ctx.Request.Header.Set(string(schemas.BifrostContextKeyVirtualKey), "sk-bf-anything")

		require.NoError(t, h.authenticate(ctx, bifrostCtx))
	})

	t.Run("anonymous access is accepted when auth is not enforced", func(t *testing.T) {
		store := &mockOAuth2Store{signingKey: key}
		h := newTestMCPHandler(newTestOAuth2Config(t, store, configtables.MCPServerAuthModeHeaders, false))

		ctx, bifrostCtx := newRequestCtx()
		require.NoError(t, h.authenticate(ctx, bifrostCtx))
	})

	t.Run("no credentials rejected when auth is enforced", func(t *testing.T) {
		store := &mockOAuth2Store{signingKey: key}
		h := newTestMCPHandler(newTestOAuth2Config(t, store, configtables.MCPServerAuthModeHeaders, true))

		ctx, bifrostCtx := newRequestCtx()
		require.Error(t, h.authenticate(ctx, bifrostCtx))
	})

	for _, mode := range []configtables.MCPServerAuthMode{configtables.MCPServerAuthModeHeaders, configtables.MCPServerAuthModeBoth} {
		t.Run(string(mode)+" mode: an identity stamped upstream satisfies enforced auth", func(t *testing.T) {
			store := &mockOAuth2Store{signingKey: key}
			h := newTestMCPHandler(newTestOAuth2Config(t, store, mode, true))

			ctx, bifrostCtx := newRequestCtx()
			bifrostCtx.SetValue(schemas.BifrostContextKeyUserID, "user-1")

			require.NoError(t, h.authenticate(ctx, bifrostCtx))
			assert.Equal(t, "user-1", stringFromCtx(bifrostCtx, schemas.BifrostContextKeyUserID))
		})
	}

	t.Run("oauth strict mode ignores an identity stamped upstream", func(t *testing.T) {
		store := &mockOAuth2Store{signingKey: key}
		h := newTestMCPHandler(newTestOAuth2Config(t, store, configtables.MCPServerAuthModeOAuth, true))

		ctx, bifrostCtx := newRequestCtx()
		bifrostCtx.SetValue(schemas.BifrostContextKeyUserID, "user-1")

		err := h.authenticate(ctx, bifrostCtx)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "OAuth JWT")
	})

	t.Run("oauth strict mode rejects a header VK with WWW-Authenticate", func(t *testing.T) {
		store := &mockOAuth2Store{signingKey: key}
		h := newTestMCPHandler(newTestOAuth2Config(t, store, configtables.MCPServerAuthModeOAuth, false))

		ctx, bifrostCtx := newRequestCtx()
		ctx.Request.Header.Set(string(schemas.BifrostContextKeyVirtualKey), "sk-bf-active")

		require.Error(t, h.authenticate(ctx, bifrostCtx))
		assert.NotEmpty(t, ctx.Response.Header.Peek("WWW-Authenticate"))
	})

	t.Run("oauth strict mode with no credentials sets WWW-Authenticate", func(t *testing.T) {
		store := &mockOAuth2Store{signingKey: key}
		h := newTestMCPHandler(newTestOAuth2Config(t, store, configtables.MCPServerAuthModeOAuth, false))

		ctx, bifrostCtx := newRequestCtx()
		require.Error(t, h.authenticate(ctx, bifrostCtx))
		assert.NotEmpty(t, ctx.Response.Header.Peek("WWW-Authenticate"))
	})

	t.Run("headers mode: a JWT bearer is not treated as a credential", func(t *testing.T) {
		store := &mockOAuth2Store{signingKey: key}
		h := newTestMCPHandler(newTestOAuth2Config(t, store, configtables.MCPServerAuthModeHeaders, true))

		// A JWT-looking bearer in headers mode: discovery is off, so the JWT path
		// is skipped and the token is not a VK; with auth enforced this rejects.
		ctx, bifrostCtx := newRequestCtx()
		ctx.Request.Header.Set("Authorization", "Bearer eyJhbGciOiJSUzI1NiJ9.payload.sig")

		require.Error(t, h.authenticate(ctx, bifrostCtx))
	})
}

// TestAdmit covers the step after authentication: governance's answer is either a refusal, mapped to
// the status it carries, or an access whose tool list is stamped for the tool filter and the executor.
func TestAdmit(t *testing.T) {
	SetLogger(&mockLogger{})
	key, _ := newTestSigningKey(t)
	newHandler := func(mode configtables.MCPServerAuthMode, admitter MCPGatewayAdmitter) *MCPServerHandler {
		h := newTestMCPHandler(newTestOAuth2Config(t, &mockOAuth2Store{signingKey: key}, mode, false))
		h.admitter = admitter
		return h
	}
	includeTools := func(ctx *schemas.BifrostContext) any { return ctx.Value(schemas.MCPContextKeyIncludeTools) }

	t.Run("a refusal is answered with the status it carries", func(t *testing.T) {
		for _, tc := range []struct {
			status  int
			message string
		}{
			{fasthttp.StatusForbidden, "virtual key is inactive"},
			{fasthttp.StatusPaymentRequired, "Budget exceeded"},
			{fasthttp.StatusTooManyRequests, "Rate limit exceeded"},
		} {
			h := newHandler(configtables.MCPServerAuthModeHeaders, &fakeAdmitter{refusal: &schemas.BifrostError{
				StatusCode: new(tc.status), Error: &schemas.ErrorField{Message: tc.message},
			}})
			ctx, bifrostCtx := newRequestCtx()
			refusal := h.admit(ctx, bifrostCtx)
			require.NotNil(t, refusal)
			assert.Equal(t, tc.status, refusal.status)
			assert.Contains(t, refusal.message, tc.message)
			assert.Nil(t, includeTools(bifrostCtx), "a refused request has no tool list")
		}
	})

	t.Run("a 401 refusal points at the authorization server when discovery is enabled", func(t *testing.T) {
		refusal := &schemas.BifrostError{StatusCode: new(fasthttp.StatusUnauthorized), Error: &schemas.ErrorField{Message: "access not found"}}

		h := newHandler(configtables.MCPServerAuthModeBoth, &fakeAdmitter{refusal: refusal})
		ctx, bifrostCtx := newRequestCtx()
		require.Equal(t, fasthttp.StatusUnauthorized, h.admit(ctx, bifrostCtx).status)
		assert.NotEmpty(t, ctx.Response.Header.Peek("WWW-Authenticate"))

		h = newHandler(configtables.MCPServerAuthModeHeaders, &fakeAdmitter{refusal: refusal})
		ctx, bifrostCtx = newRequestCtx()
		require.Equal(t, fasthttp.StatusUnauthorized, h.admit(ctx, bifrostCtx).status)
		assert.Empty(t, ctx.Response.Header.Peek("WWW-Authenticate"))
	})

	t.Run("a refusal without a status is forbidden", func(t *testing.T) {
		h := newHandler(configtables.MCPServerAuthModeHeaders, &fakeAdmitter{refusal: &schemas.BifrostError{Error: &schemas.ErrorField{Message: "no"}}})
		ctx, bifrostCtx := newRequestCtx()
		assert.Equal(t, fasthttp.StatusForbidden, h.admit(ctx, bifrostCtx).status)
	})

	t.Run("restricted access stamps the tools it grants", func(t *testing.T) {
		h := newHandler(configtables.MCPServerAuthModeHeaders, &fakeAdmitter{access: restrictedAccess("sentry", "find_projects", "search_issues")})
		ctx, bifrostCtx := newRequestCtx()
		require.Nil(t, h.admit(ctx, bifrostCtx))
		assert.Equal(t, []string{"sentry-find_projects", "sentry-search_issues"}, includeTools(bifrostCtx))
	})

	t.Run("access granting no tool stamps an empty list, which permits none", func(t *testing.T) {
		h := newHandler(configtables.MCPServerAuthModeHeaders, &fakeAdmitter{access: restrictedAccess("sentry")})
		ctx, bifrostCtx := newRequestCtx()
		require.Nil(t, h.admit(ctx, bifrostCtx))
		assert.Equal(t, []string{}, includeTools(bifrostCtx))
	})

	t.Run("a caller's list narrows within the access and cannot widen it", func(t *testing.T) {
		h := newHandler(configtables.MCPServerAuthModeHeaders, &fakeAdmitter{access: restrictedAccess("sentry", "find_projects", "search_issues")})
		ctx, bifrostCtx := newRequestCtx()
		bifrostCtx.SetValue(schemas.MCPContextKeyIncludeTools, []string{"sentry-find_projects", "sentry-delete_project", "github-*"})
		require.Nil(t, h.admit(ctx, bifrostCtx))
		assert.Equal(t, []string{"sentry-find_projects"}, includeTools(bifrostCtx))
	})

	t.Run("no access leaves the caller's list alone and stamps nothing of its own", func(t *testing.T) {
		// Nothing restricts a request that carries no access: it presented nothing, or the deployment
		// has nothing to resolve access with.
		h := newHandler(configtables.MCPServerAuthModeHeaders, &fakeAdmitter{})
		ctx, bifrostCtx := newRequestCtx()
		bifrostCtx.SetValue(schemas.MCPContextKeyIncludeTools, []string{"sentry-*"})
		require.Nil(t, h.admit(ctx, bifrostCtx))
		assert.Equal(t, []string{"sentry-*"}, includeTools(bifrostCtx))

		ctx, bifrostCtx = newRequestCtx()
		require.Nil(t, h.admit(ctx, bifrostCtx))
		assert.Nil(t, includeTools(bifrostCtx), "an empty list would read as no tool at all")
	})

	t.Run("nothing resolved stamps nothing", func(t *testing.T) {
		h := newHandler(configtables.MCPServerAuthModeHeaders, &fakeAdmitter{})
		ctx, bifrostCtx := newRequestCtx()
		require.Nil(t, h.admit(ctx, bifrostCtx))
		assert.Nil(t, includeTools(bifrostCtx))

		h = newHandler(configtables.MCPServerAuthModeHeaders, nil)
		ctx, bifrostCtx = newRequestCtx()
		require.Nil(t, h.admit(ctx, bifrostCtx))
		assert.Nil(t, includeTools(bifrostCtx))
	})

	t.Run("governance is asked about the request's own context, after authentication", func(t *testing.T) {
		admitter := &fakeAdmitter{access: restrictedAccess("sentry", "find_projects")}
		h := newHandler(configtables.MCPServerAuthModeHeaders, admitter)
		ctx, bifrostCtx := newRequestCtx()
		ctx.Request.Header.Set(string(schemas.BifrostContextKeyVirtualKey), "sk-bf-active")
		require.Nil(t, h.admit(ctx, bifrostCtx))
		assert.Same(t, bifrostCtx, admitter.seen)
	})

	t.Run("a request that fails authentication is refused before governance is asked", func(t *testing.T) {
		admitter := &fakeAdmitter{access: restrictedAccess("sentry", "find_projects")}
		h := newTestMCPHandler(newTestOAuth2Config(t, &mockOAuth2Store{signingKey: key}, configtables.MCPServerAuthModeHeaders, true))
		h.admitter = admitter
		ctx, bifrostCtx := newRequestCtx()
		refusal := h.admit(ctx, bifrostCtx)
		require.NotNil(t, refusal)
		assert.Equal(t, fasthttp.StatusUnauthorized, refusal.status)
		assert.Nil(t, admitter.seen)
	})
}

// TestMCPRefusals checks what a refused /mcp request is answered with: every 401 in a mode that
// accepts Bifrost-issued tokens points at the authorization server, and a governance refusal keeps
// the error type that execute and chat return for it.
func TestMCPRefusals(t *testing.T) {
	SetLogger(&mockLogger{})
	key, priv := newTestSigningKey(t)
	goneVKToken := mintTestToken(t, priv, key.KID, func(c jwt.MapClaims) {
		c["bf_mode"] = string(schemas.MCPAuthModeVK)
		c["sub"] = "deleted-vk"
	})

	t.Run("a token whose virtual key is gone gets a 401 with WWW-Authenticate", func(t *testing.T) {
		for _, mode := range []configtables.MCPServerAuthMode{configtables.MCPServerAuthModeBoth, configtables.MCPServerAuthModeOAuth} {
			store := &mockOAuth2Store{signingKey: key, vksByID: map[string]*configtables.TableVirtualKey{}}
			cfg := newTestOAuth2Config(t, store, mode, false)
			cfg.LiveStore = liveKeys(t, cfg)
			h := newTestMCPHandler(cfg)
			ctx, bifrostCtx := newRequestCtx()
			ctx.Request.Header.Set("Authorization", "Bearer "+goneVKToken)

			refusal := h.admit(ctx, bifrostCtx)
			require.NotNil(t, refusal, mode)
			assert.Equal(t, fasthttp.StatusUnauthorized, refusal.status, mode)
			assert.NotEmpty(t, ctx.Response.Header.Peek("WWW-Authenticate"), mode)
		}
	})

	t.Run("a governance refusal keeps its error type on the wire", func(t *testing.T) {
		h := newTestMCPHandler(newTestOAuth2Config(t, &mockOAuth2Store{signingKey: key}, configtables.MCPServerAuthModeHeaders, false))
		h.admitter = &fakeAdmitter{refusal: &schemas.BifrostError{
			Type:       new("access_blocked"),
			StatusCode: new(fasthttp.StatusForbidden),
			Error:      &schemas.ErrorField{Message: "virtual key is inactive"},
		}}
		ctx, _ := newRequestCtx()
		ctx.Request.Header.SetMethod(fasthttp.MethodPost)
		ctx.Request.SetBodyString(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`)

		h.handleMCPServer(ctx)
		require.Equal(t, fasthttp.StatusForbidden, ctx.Response.StatusCode())
		var body struct {
			Type  *string `json:"type"`
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		require.NoError(t, json.Unmarshal(ctx.Response.Body(), &body), string(ctx.Response.Body()))
		require.NotNil(t, body.Type, string(ctx.Response.Body()))
		assert.Equal(t, "access_blocked", *body.Type)
		assert.Equal(t, "virtual key is inactive", body.Error.Message)
	})
}

// TestAuthenticate_TokenValidator checks a token validator sees a verified
// token's claims, extras included, and can refuse it; tokens it accepts are
// admitted as before.
func TestAuthenticate_TokenValidator(t *testing.T) {
	SetLogger(&mockLogger{})
	key, priv := newTestSigningKey(t)
	token := mintTestToken(t, priv, key.KID, func(c jwt.MapClaims) {
		c["bf_mode"] = string(schemas.MCPAuthModeUser)
		c["sub"] = "user-1"
		c["bf_test"] = "client-1"
	})
	store := &mockOAuth2Store{signingKey: key}
	h := newTestMCPHandler(newTestOAuth2Config(t, store, configtables.MCPServerAuthModeOAuth, false))
	var seen MCPTokenClaims
	refuse := false
	h.SetTokenValidator(func(_ context.Context, claims MCPTokenClaims) error {
		seen = claims
		if refuse {
			return assert.AnError
		}
		return nil
	})

	ctx, bifrostCtx := newRequestCtx()
	ctx.Request.Header.Set("Authorization", "Bearer "+token)
	require.NoError(t, h.authenticate(ctx, bifrostCtx))
	assert.Equal(t, MCPTokenClaims{Mode: "user", Subject: "user-1", Scope: "mcp", Extra: map[string]any{"bf_test": "client-1"}}, seen)
	assert.Equal(t, "user-1", stringFromCtx(bifrostCtx, schemas.BifrostContextKeyUserID))

	refuse = true
	ctx, bifrostCtx = newRequestCtx()
	ctx.Request.Header.Set("Authorization", "Bearer "+token)
	require.ErrorIs(t, h.authenticate(ctx, bifrostCtx), assert.AnError)
	assert.Empty(t, stringFromCtx(bifrostCtx, schemas.BifrostContextKeyUserID))
}

// TestVerifyBifrostToken checks the exported verifier enforces the audience it
// is given: a /mcp-only token does not verify for the gateway audience.
func TestVerifyBifrostToken(t *testing.T) {
	SetLogger(&mockLogger{})
	key, priv := newTestSigningKey(t)
	store := &mockOAuth2Store{signingKey: key}
	h := newTestMCPHandler(newTestOAuth2Config(t, store, configtables.MCPServerAuthModeOAuth, false))
	gateway := h.GatewayAudience(bgCtx())
	both := mintTestToken(t, priv, key.KID, func(c jwt.MapClaims) { c["aud"] = jwt.ClaimStrings{testMCPResource, gateway} })
	mcpOnly := mintTestToken(t, priv, key.KID, nil)

	claims, err := h.VerifyBifrostToken(bgCtx(), both, gateway)
	require.NoError(t, err)
	assert.Equal(t, "vk-123", claims.Subject)
	// An extension's numeric claim keeps its exact value, even past 2^53.
	big := mintTestToken(t, priv, key.KID, func(c jwt.MapClaims) {
		c["aud"] = jwt.ClaimStrings{gateway}
		c["bf_test_id"] = int64(9007199254740993)
	})
	bigClaims, err := h.VerifyBifrostToken(bgCtx(), big, gateway)
	require.NoError(t, err)
	assert.Equal(t, json.Number("9007199254740993"), bigClaims.Extra["bf_test_id"])
	_, err = h.VerifyBifrostToken(bgCtx(), mcpOnly, gateway)
	require.Error(t, err)
	_, err = h.VerifyBifrostToken(bgCtx(), "not-a-jwt", gateway)
	require.Error(t, err)

	// With MCP OAuth off and the issuer cleared, a request whose Host rebuilds
	// the old issuer must not make an already-issued token verify again.
	cfg := h.config
	libtest.SaveClientSettings(t, cfg, func(s *configstore.ClientConfig) { s.MCPServerAuthMode = configtables.MCPServerAuthModeHeaders })
	libtest.SaveClientSettings(t, cfg, func(s *configstore.ClientConfig) { s.OAuth2ServerConfig.IssuerURL = nil })
	spoofed := &fasthttp.RequestCtx{}
	spoofed.Request.Header.SetHost("bifrost.test")
	spoofed.Request.Header.Set("X-Forwarded-Proto", "https")
	_, err = h.VerifyBifrostToken(spoofed, both, gateway)
	require.Error(t, err, "no token verifies without a pinned issuer")
}

// refusalReason is the reason authenticate or admit left for the refusal observer, "" for none.
func refusalReason(ctx *fasthttp.RequestCtx) schemas.AuthenticationRefusalReason {
	reason, _ := ctx.UserValue(authenticationRefusalReasonKey).(schemas.AuthenticationRefusalReason)
	return reason
}

// TestAuthenticate_TagsEachRefusalWithItsReason checks every way authenticate refuses a request
// leaves the reason the refusal observer records, with the message the caller receives unchanged.
func TestAuthenticate_TagsEachRefusalWithItsReason(t *testing.T) {
	SetLogger(&mockLogger{})
	key, priv := newTestSigningKey(t)
	token := func(mutate func(jwt.MapClaims)) string { return mintTestToken(t, priv, key.KID, mutate) }
	withMode := func(mode schemas.MCPAuthMode, sub string) func(jwt.MapClaims) {
		return func(c jwt.MapClaims) {
			c["bf_mode"] = string(mode)
			c["sub"] = sub
		}
	}
	activeVK := &configtables.TableVirtualKey{ID: "vk-row-1", Value: *schemas.NewSecretVar("sk-bf-active"), IsActive: new(true)}

	for _, tc := range []struct {
		name        string
		mode        configtables.MCPServerAuthMode
		enforce     bool
		store       *mockOAuth2Store
		settings    func(*configstore.ClientConfig) // applied to the client settings before the handler is built
		setup       func(h *MCPServerHandler, ctx *fasthttp.RequestCtx)
		wantReason  schemas.AuthenticationRefusalReason
		wantMessage string // exact message; "" when only wantContains is checked
		wantContain string
		wantErrorIs error
	}{
		{
			name: "an OAuth token with a header virtual key conflicts",
			mode: configtables.MCPServerAuthModeBoth,
			setup: func(_ *MCPServerHandler, ctx *fasthttp.RequestCtx) {
				ctx.Request.Header.Set("Authorization", "Bearer "+token(withMode(schemas.MCPAuthModeUser, "user-1")))
				ctx.Request.Header.Set("x-bf-vk", "sk-bf-header")
			},
			wantReason:  schemas.AuthenticationRefusalConflictingCredentials,
			wantMessage: "conflicting credentials: an OAuth token and a virtual key header were both provided; send only the OAuth token",
		},
		{
			name:  "a signing key that cannot be loaded makes authentication unavailable",
			mode:  configtables.MCPServerAuthModeBoth,
			store: &mockOAuth2Store{signingErr: assert.AnError},
			setup: func(_ *MCPServerHandler, ctx *fasthttp.RequestCtx) {
				ctx.Request.Header.Set("Authorization", "Bearer "+token(withMode(schemas.MCPAuthModeUser, "user-1")))
			},
			wantReason:  schemas.AuthenticationRefusalAuthenticationUnavailable,
			wantMessage: "signing key unavailable",
		},
		{
			name:  "a signing key that cannot verify makes authentication unavailable",
			mode:  configtables.MCPServerAuthModeBoth,
			store: &mockOAuth2Store{signingKey: &configtables.OAuth2SigningKey{KID: key.KID, PublicKeyPEM: "not a pem: authentication refusal test"}},
			setup: func(_ *MCPServerHandler, ctx *fasthttp.RequestCtx) {
				ctx.Request.Header.Set("Authorization", "Bearer "+token(withMode(schemas.MCPAuthModeUser, "user-1")))
			},
			wantReason:  schemas.AuthenticationRefusalAuthenticationUnavailable,
			wantContain: "invalid signing key",
		},
		{
			name: "a token that fails verification is invalid",
			mode: configtables.MCPServerAuthModeBoth,
			setup: func(_ *MCPServerHandler, ctx *fasthttp.RequestCtx) {
				ctx.Request.Header.Set("Authorization", "Bearer "+mintTestToken(t, priv, "other-kid", withMode(schemas.MCPAuthModeUser, "user-1")))
			},
			wantReason:  schemas.AuthenticationRefusalTokenInvalid,
			wantContain: "unknown key id",
			wantErrorIs: errOAuth2TokenRejected,
		},
		{
			name: "a token the validator refuses is invalid",
			mode: configtables.MCPServerAuthModeOAuth,
			setup: func(h *MCPServerHandler, ctx *fasthttp.RequestCtx) {
				h.SetTokenValidator(func(context.Context, MCPTokenClaims) error { return assert.AnError })
				ctx.Request.Header.Set("Authorization", "Bearer "+token(withMode(schemas.MCPAuthModeUser, "user-1")))
			},
			wantReason:  schemas.AuthenticationRefusalTokenInvalid,
			wantErrorIs: assert.AnError,
		},
		{
			name: "a session user other than the token's user conflicts",
			mode: configtables.MCPServerAuthModeBoth,
			setup: func(_ *MCPServerHandler, ctx *fasthttp.RequestCtx) {
				ctx.Request.Header.Set("Authorization", "Bearer "+token(withMode(schemas.MCPAuthModeUser, "user-1")))
				ctx.SetUserValue(schemas.BifrostContextKeyUserID, "someone-else")
			},
			wantReason:  schemas.AuthenticationRefusalConflictingCredentials,
			wantMessage: "session user does not match the authenticated token",
		},
		{
			name: "a user that cannot be checked makes authentication unavailable",
			mode: configtables.MCPServerAuthModeBoth,
			setup: func(h *MCPServerHandler, ctx *fasthttp.RequestCtx) {
				h.identityResolver = &fakeResolver{userActiveErr: assert.AnError}
				ctx.Request.Header.Set("Authorization", "Bearer "+token(withMode(schemas.MCPAuthModeUser, "user-1")))
			},
			wantReason:  schemas.AuthenticationRefusalAuthenticationUnavailable,
			wantMessage: "failed to verify user: " + assert.AnError.Error(),
			wantErrorIs: assert.AnError,
		},
		{
			name: "a deactivated user is inactive",
			mode: configtables.MCPServerAuthModeBoth,
			setup: func(h *MCPServerHandler, ctx *fasthttp.RequestCtx) {
				h.identityResolver = &fakeResolver{userInactive: true}
				ctx.Request.Header.Set("Authorization", "Bearer "+token(withMode(schemas.MCPAuthModeUser, "user-1")))
			},
			wantReason:  schemas.AuthenticationRefusalUserInactive,
			wantMessage: "user is no longer active",
		},
		{
			name:    "a session token under enforcement is not accepted",
			mode:    configtables.MCPServerAuthModeBoth,
			enforce: true,
			setup: func(_ *MCPServerHandler, ctx *fasthttp.RequestCtx) {
				ctx.Request.Header.Set("Authorization", "Bearer "+token(withMode(schemas.MCPAuthModeSession, "session-1")))
			},
			wantReason:  schemas.AuthenticationRefusalCredentialNotAccepted,
			wantMessage: "authentication required; session-mode tokens are not accepted when authentication is enforced - re-authenticate with a virtual key or user identity",
		},
		{
			name:     "a virtual-key token once virtual-key identity is disabled is not accepted",
			mode:     configtables.MCPServerAuthModeBoth,
			settings: func(s *configstore.ClientConfig) { s.OAuth2ServerConfig.DisableVKIdentity = true },
			setup: func(h *MCPServerHandler, ctx *fasthttp.RequestCtx) {
				h.identityResolver = &fakeResolver{userModeAvailable: true}
				ctx.Request.Header.Set("Authorization", "Bearer "+token(withMode(schemas.MCPAuthModeVK, "vk-row-1")))
			},
			wantReason:  schemas.AuthenticationRefusalCredentialNotAccepted,
			wantMessage: "virtual-key identity is no longer accepted; re-authenticate",
		},
		{
			name: "a virtual-key token whose key is gone is invalid",
			mode: configtables.MCPServerAuthModeBoth,
			setup: func(_ *MCPServerHandler, ctx *fasthttp.RequestCtx) {
				ctx.Request.Header.Set("Authorization", "Bearer "+token(withMode(schemas.MCPAuthModeVK, "missing-vk")))
			},
			wantReason: schemas.AuthenticationRefusalCredentialInvalid,
		},
		{
			name: "a token naming an unknown mode is invalid",
			mode: configtables.MCPServerAuthModeBoth,
			setup: func(_ *MCPServerHandler, ctx *fasthttp.RequestCtx) {
				ctx.Request.Header.Set("Authorization", "Bearer "+token(withMode("unknown-mode", "user-1")))
			},
			wantReason:  schemas.AuthenticationRefusalTokenInvalid,
			wantMessage: `unknown bf_mode "unknown-mode" in JWT`,
		},
		{
			name: "a user token without a subject is invalid",
			mode: configtables.MCPServerAuthModeBoth,
			setup: func(_ *MCPServerHandler, ctx *fasthttp.RequestCtx) {
				ctx.Request.Header.Set("Authorization", "Bearer "+token(withMode(schemas.MCPAuthModeUser, "")))
			},
			wantReason:  schemas.AuthenticationRefusalTokenInvalid,
			wantMessage: "JWT missing sub claim",
		},
		{
			name: "header credentials in oauth mode are not accepted",
			mode: configtables.MCPServerAuthModeOAuth,
			setup: func(_ *MCPServerHandler, ctx *fasthttp.RequestCtx) {
				ctx.Request.Header.Set("x-bf-vk", "sk-bf-active")
			},
			wantReason:  schemas.AuthenticationRefusalCredentialNotAccepted,
			wantMessage: "this server requires OAuth JWT authentication; header credentials are not accepted in oauth mode",
		},
		{
			name:        "nothing presented in oauth mode requires a credential",
			mode:        configtables.MCPServerAuthModeOAuth,
			enforce:     true,
			wantReason:  schemas.AuthenticationRefusalCredentialRequired,
			wantMessage: "this server requires OAuth JWT authentication; header credentials are not accepted in oauth mode",
		},
		{
			name:        "nothing presented under enforcement requires a credential",
			mode:        configtables.MCPServerAuthModeHeaders,
			enforce:     true,
			wantReason:  schemas.AuthenticationRefusalCredentialRequired,
			wantMessage: "virtual key required to access mcp server; set one of x-bf-vk, Authorization: Bearer <vk>, x-api-key, or x-goog-api-key in your MCP client config",
		},
		{
			name:        "nothing presented under enforcement in both mode requires a credential",
			mode:        configtables.MCPServerAuthModeBoth,
			enforce:     true,
			wantReason:  schemas.AuthenticationRefusalCredentialRequired,
			wantMessage: "virtual key required to access mcp server; set one of x-bf-vk, Authorization: Bearer <vk>, x-api-key, or x-goog-api-key in your MCP client config",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := tc.store
			if store == nil {
				store = &mockOAuth2Store{signingKey: key}
			}
			cfg := newTestOAuth2Config(t, store, tc.mode, tc.enforce)
			if tc.settings != nil {
				libtest.SaveClientSettings(t, cfg, tc.settings)
			}
			cfg.LiveStore = liveKeys(t, cfg, activeVK)
			h := newTestMCPHandler(cfg)
			ctx, bifrostCtx := newRequestCtx()
			if tc.setup != nil {
				tc.setup(h, ctx)
			}

			err := h.authenticate(ctx, bifrostCtx)
			require.Error(t, err)
			assert.Equal(t, tc.wantReason, refusalReason(ctx))
			if tc.wantMessage != "" {
				assert.Equal(t, tc.wantMessage, err.Error())
			}
			if tc.wantContain != "" {
				assert.Contains(t, err.Error(), tc.wantContain)
			}
			if tc.wantErrorIs != nil {
				assert.ErrorIs(t, err, tc.wantErrorIs)
			}
		})
	}

	t.Run("accepted credentials leave no reason", func(t *testing.T) {
		for name, setup := range map[string]func(ctx *fasthttp.RequestCtx, bifrostCtx *schemas.BifrostContext){
			"user token": func(ctx *fasthttp.RequestCtx, _ *schemas.BifrostContext) {
				ctx.Request.Header.Set("Authorization", "Bearer "+token(withMode(schemas.MCPAuthModeUser, "user-1")))
			},
			"virtual-key token": func(ctx *fasthttp.RequestCtx, _ *schemas.BifrostContext) {
				ctx.Request.Header.Set("Authorization", "Bearer "+token(withMode(schemas.MCPAuthModeVK, "vk-row-1")))
			},
			"header virtual key": func(ctx *fasthttp.RequestCtx, _ *schemas.BifrostContext) {
				ctx.Request.Header.Set("x-bf-vk", "sk-bf-anything")
			},
			"upstream-stamped user": func(_ *fasthttp.RequestCtx, bifrostCtx *schemas.BifrostContext) {
				bifrostCtx.SetValue(schemas.BifrostContextKeyUserID, "user-1")
			},
		} {
			cfg := newTestOAuth2Config(t, &mockOAuth2Store{signingKey: key}, configtables.MCPServerAuthModeBoth, true)
			cfg.LiveStore = liveKeys(t, cfg, activeVK)
			h := newTestMCPHandler(cfg)
			ctx, bifrostCtx := newRequestCtx()
			setup(ctx, bifrostCtx)
			require.NoError(t, h.authenticate(ctx, bifrostCtx), name)
			assert.Empty(t, refusalReason(ctx), name)
		}
	})
}

// TestAdmit_TagsGovernanceCredentialRefusals checks the governance refusals that are about the
// request's credential are tagged for the refusal observer, and every other refusal is not.
func TestAdmit_TagsGovernanceCredentialRefusals(t *testing.T) {
	SetLogger(&mockLogger{})
	key, _ := newTestSigningKey(t)
	for _, tc := range []struct {
		name       string
		status     int
		errorType  *string
		wantReason schemas.AuthenticationRefusalReason
	}{
		{"401 virtual_key_required requires a credential", fasthttp.StatusUnauthorized, new("virtual_key_required"), schemas.AuthenticationRefusalCredentialRequired},
		{"401 access_not_found is an invalid credential", fasthttp.StatusUnauthorized, new("access_not_found"), schemas.AuthenticationRefusalCredentialInvalid},
		{"401 of another type is not tagged", fasthttp.StatusUnauthorized, new("access_blocked"), ""},
		{"401 without a type is not tagged", fasthttp.StatusUnauthorized, nil, ""},
		{"403 access_not_found is not tagged", fasthttp.StatusForbidden, new("access_not_found"), ""},
		{"403 virtual_key_required is not tagged", fasthttp.StatusForbidden, new("virtual_key_required"), ""},
		{"429 is not tagged", fasthttp.StatusTooManyRequests, new("rate_limited"), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newTestMCPHandler(newTestOAuth2Config(t, &mockOAuth2Store{signingKey: key}, configtables.MCPServerAuthModeHeaders, false))
			h.admitter = &fakeAdmitter{refusal: &schemas.BifrostError{
				Type:       tc.errorType,
				StatusCode: new(tc.status),
				Error:      &schemas.ErrorField{Message: "refused by governance"},
			}}
			ctx, bifrostCtx := newRequestCtx()
			refusal := h.admit(ctx, bifrostCtx)
			require.NotNil(t, refusal)
			assert.Equal(t, tc.status, refusal.status)
			assert.Equal(t, "refused by governance", refusal.message)
			assert.Equal(t, tc.wantReason, refusalReason(ctx))
		})
	}

	t.Run("a slug the caller is not granted is not tagged", func(t *testing.T) {
		h := newTestMCPHandler(newTestOAuth2Config(t, &mockOAuth2Store{signingKey: key}, configtables.MCPServerAuthModeHeaders, false))
		h.admitter = &fakeAdmitter{}
		ctx, bifrostCtx := newRequestCtx()
		ctx.SetUserValue("slug", "not-granted")
		refusal := h.admit(ctx, bifrostCtx)
		require.NotNil(t, refusal)
		assert.Equal(t, fasthttp.StatusForbidden, refusal.status)
		assert.Empty(t, refusalReason(ctx))
	})
}
