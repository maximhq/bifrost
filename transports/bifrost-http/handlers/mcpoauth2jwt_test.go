package handlers

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configtables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/grant"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib/libtest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

// testIssuer is a stable issuer URL so token verification does not depend on the
// request Host header. Configuring it on OAuth2ServerConfig makes oauth2IssuerURL
// deterministic across mint and verify.
const testIssuer = "https://bifrost.test"

// testBrowserBase is a browser_base_url on a different host from testIssuer.
const testBrowserBase = "https://bifrost.corp.test"

// testTunnelIssuer is an additional issuer on its own hostname, as for a private tunnel.
const testTunnelIssuer = "https://bifrost-tunnel.test"

// withTunnelIssuer adds testTunnelIssuer to cfg's additional issuers.
func withTunnelIssuer(t testing.TB, cfg *lib.Config) *lib.Config {
	libtest.SaveClientSettings(t, cfg, func(s *configstore.ClientConfig) {
		s.OAuth2ServerConfig.AdditionalIssuerURLs = []*schemas.SecretVar{schemas.NewSecretVar(testTunnelIssuer)}
	})
	return cfg
}

// hostCtx is a request that arrived with the given Host header.
func hostCtx(host string) *fasthttp.RequestCtx {
	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetHost(host)
	return ctx
}

// testMCPResource is the canonical /mcp resource audience derived from the issuer.
const testMCPResource = testIssuer + "/mcp"

// mockOAuth2Store is an embedded-interface ConfigStore stub for the /mcp auth
// tests. It serves a fixed signing key and a small set of virtual keys; every
// other ConfigStore method panics if a test reaches it unexpectedly.
type mockOAuth2Store struct {
	configstore.ConfigStore
	signingKey *configtables.OAuth2SigningKey
	signingErr error
	vksByID    map[string]*configtables.TableVirtualKey
	vksByValue map[string]*configtables.TableVirtualKey
	authReqs   map[string]*configtables.TableOAuth2AuthorizeRequest
	clients    map[string]*configtables.TableOAuth2Client

	sessionRows []configstore.OAuth2SessionRow
	sessionByID map[string]*configtables.TableOAuth2RefreshToken
	listErr     error
	revokeErr   error
	revokedIDs  []string
}

func (m *mockOAuth2Store) GetOAuth2AuthorizeRequestByID(_ context.Context, id string) (*configtables.TableOAuth2AuthorizeRequest, error) {
	if r, ok := m.authReqs[id]; ok {
		// Return a copy so a handler mutating the loaded struct does not mutate the
		// stored row in place — the real store loads a fresh copy from the DB.
		cp := *r
		return &cp, nil
	}
	return nil, configstore.ErrNotFound
}

func (m *mockOAuth2Store) GetOAuth2ClientByClientID(_ context.Context, clientID string) (*configtables.TableOAuth2Client, error) {
	if c, ok := m.clients[clientID]; ok {
		return c, nil
	}
	return nil, configstore.ErrNotFound
}

func (m *mockOAuth2Store) ListOAuth2Sessions(_ context.Context, _ configstore.OAuth2SessionsQueryParams) ([]configstore.OAuth2SessionRow, int64, error) {
	if m.listErr != nil {
		return nil, 0, m.listErr
	}
	return m.sessionRows, int64(len(m.sessionRows)), nil
}

func (m *mockOAuth2Store) GetOAuth2SessionByID(_ context.Context, id string) (*configtables.TableOAuth2RefreshToken, error) {
	if r, ok := m.sessionByID[id]; ok {
		return r, nil
	}
	return nil, configstore.ErrNotFound
}

func (m *mockOAuth2Store) RevokeOAuth2Session(_ context.Context, id string) error {
	if m.revokeErr != nil {
		return m.revokeErr
	}
	if _, ok := m.sessionByID[id]; !ok {
		return configstore.ErrNotFound
	}
	m.revokedIDs = append(m.revokedIDs, id)
	return nil
}

func (m *mockOAuth2Store) ConsentOAuth2AuthorizeRequest(_ context.Context, req *configtables.TableOAuth2AuthorizeRequest) error {
	existing, ok := m.authReqs[req.ID]
	if !ok || existing.Status != configtables.OAuth2AuthorizeRequestStatusPending {
		return configstore.ErrNotFound
	}
	existing.Status = configtables.OAuth2AuthorizeRequestStatusConsented
	existing.CodeHash = req.CodeHash
	existing.BfMode = req.BfMode
	existing.BfSub = req.BfSub
	return nil
}

func (m *mockOAuth2Store) DenyOAuth2AuthorizeRequest(_ context.Context, id string) error {
	existing, ok := m.authReqs[id]
	if !ok || existing.Status != configtables.OAuth2AuthorizeRequestStatusPending {
		return configstore.ErrNotFound
	}
	existing.Status = configtables.OAuth2AuthorizeRequestStatusRevoked
	return nil
}

func (m *mockOAuth2Store) GetOAuth2SigningKey(_ context.Context) (*configtables.OAuth2SigningKey, error) {
	if m.signingErr != nil {
		return nil, m.signingErr
	}
	return m.signingKey, nil
}

func (m *mockOAuth2Store) GetVirtualKey(_ context.Context, id string) (*configtables.TableVirtualKey, error) {
	if vk, ok := m.vksByID[id]; ok {
		return vk, nil
	}
	return nil, configstore.ErrNotFound
}

func (m *mockOAuth2Store) GetVirtualKeyByValue(_ context.Context, value string) (*configtables.TableVirtualKey, error) {
	if vk, ok := m.vksByValue[value]; ok {
		return vk, nil
	}
	return nil, configstore.ErrNotFound
}

// newTestSigningKey generates an RS2048 keypair and returns it both as the stored
// OAuth2SigningKey (PKCS8 PEM) and the raw private key for signing test tokens.
func newTestSigningKey(t *testing.T) (*configtables.OAuth2SigningKey, *rsa.PrivateKey) {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	require.NoError(t, err)
	privPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
	pubDER, err := x509.MarshalPKIXPublicKey(&priv.PublicKey)
	require.NoError(t, err)
	pubPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubDER}))
	return &configtables.OAuth2SigningKey{KID: "test-kid", PrivateKeyPEM: privPEM, PublicKeyPEM: pubPEM}, priv
}

// newTestOAuth2Config builds a lib.Config wired to the given store with a stable
// issuer, for the requested /mcp auth mode and auth-enforcement setting. A real
// store gets the client settings as its client config row, and the config's live
// store is loaded from it, so a save through the handler reaches the record once
// the config manager reloads it; a mock store, or none, gets a live store holding
// the settings alone.
func newTestOAuth2Config(t testing.TB, store configstore.ConfigStore, authMode configtables.MCPServerAuthMode, enforceAuth bool) *lib.Config {
	t.Helper()
	settings := libtest.Settings{Client: &configstore.ClientConfig{
		MCPServerAuthMode:      authMode,
		EnforceAuthOnInference: enforceAuth,
		OAuth2ServerConfig: &configtables.OAuth2ServerConfig{
			IssuerURL:      schemas.NewSecretVar(testIssuer),
			AuthCodeTTL:    configtables.DefaultAuthCodeTTL,
			AccessTokenTTL: configtables.DefaultAccessTokenTTL,
		},
	}}
	return configWithClientSettings(t, store, settings.Client)
}

// configWithClientSettings builds a lib.Config over store whose live store holds cc as the client
// settings. A real store gets cc as its client config row and the live store is loaded from it; a
// mock store, or none, gets a live store holding cc alone.
func configWithClientSettings(t testing.TB, store configstore.ConfigStore, cc *configstore.ClientConfig) *lib.Config {
	t.Helper()
	settings := libtest.Settings{Client: cc}
	if _, mock := store.(*mockOAuth2Store); mock || store == nil {
		config := libtest.WithSettings(t, &lib.Config{}, settings)
		config.ConfigStore = store
		return config
	}
	return libtest.WithSettings(t, &lib.Config{ConfigStore: store}, settings)
}

// mintTestToken signs a token with valid defaults (vk mode), applying mutate to
// override claims/header for negative cases. signMethod and signKey let callers
// force a non-RS256 algorithm or a wrong signing key.
func mintTestToken(t testing.TB, priv *rsa.PrivateKey, kid string, mutate func(jwt.MapClaims)) string {
	t.Helper()
	now := time.Now()
	claims := jwt.MapClaims{
		"iss":     testIssuer,
		"aud":     jwt.ClaimStrings{testMCPResource},
		"sub":     "vk-123",
		"bf_mode": string(schemas.MCPAuthModeVK),
		"scope":   "mcp",
		"iat":     now.Unix(),
		"nbf":     now.Unix(),
		"exp":     now.Add(10 * time.Minute).Unix(),
	}
	if mutate != nil {
		mutate(claims)
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	tok.Header["kid"] = kid
	signed, err := tok.SignedString(priv)
	require.NoError(t, err)
	return signed
}

func TestExtractBearerJWT(t *testing.T) {
	cases := []struct {
		name   string
		header string
		want   string
	}{
		{name: "jwt bearer", header: "Bearer eyJhbGciOiJSUzI1NiJ9.x.y", want: "eyJhbGciOiJSUzI1NiJ9.x.y"},
		{name: "case-insensitive scheme", header: "bearer eyJabc", want: "eyJabc"},
		{name: "virtual key is not a jwt", header: "Bearer sk-bf-abc123", want: ""},
		{name: "non-bearer scheme", header: "Basic eyJabc", want: ""},
		{name: "empty header", header: "", want: ""},
		{name: "bearer without token", header: "Bearer ", want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := &fasthttp.RequestCtx{}
			if tc.header != "" {
				ctx.Request.Header.Set("Authorization", tc.header)
			}
			assert.Equal(t, tc.want, extractBearerJWT(ctx))
		})
	}
}

func TestVerifyMCPJWT_ValidEachMode(t *testing.T) {
	key, priv := newTestSigningKey(t)
	store := &mockOAuth2Store{signingKey: key}
	cfg := newTestOAuth2Config(t, store, configtables.MCPServerAuthModeBoth, false)

	modes := []struct {
		mode schemas.MCPAuthMode
		sub  string
	}{
		{schemas.MCPAuthModeUser, "user-1"},
		{schemas.MCPAuthModeVK, "vk-123"},
		{schemas.MCPAuthModeSession, "session-abc"},
	}
	for _, m := range modes {
		t.Run(string(m.mode), func(t *testing.T) {
			raw := mintTestToken(t, priv, key.KID, func(c jwt.MapClaims) {
				c["bf_mode"] = string(m.mode)
				c["sub"] = m.sub
			})
			ctx := &fasthttp.RequestCtx{}
			claims, err := verifyMCPJWT(ctx, raw, cfg, key)
			require.NoError(t, err)
			require.NotNil(t, claims)
			assert.Equal(t, string(m.mode), claims.BfMode)
			assert.Equal(t, m.sub, claims.Subject)
		})
	}
}

// TestVerifyMCPJWT_AdditionalIssuers pins that a token from any configured issuer
// is honoured on every hostname, that its aud must sit under its own iss, and that
// an issuer outside the list is refused.
func TestVerifyMCPJWT_AdditionalIssuers(t *testing.T) {
	key, priv := newTestSigningKey(t)
	cfg := withTunnelIssuer(t, newTestOAuth2Config(t, &mockOAuth2Store{signingKey: key}, configtables.MCPServerAuthModeOAuth, false))
	token := func(iss, aud string) string {
		return mintTestToken(t, priv, key.KID, func(c jwt.MapClaims) {
			c["iss"] = iss
			c["aud"] = jwt.ClaimStrings{aud}
		})
	}
	tunnelToken := token(testTunnelIssuer, testTunnelIssuer+"/mcp")
	primaryToken := token(testIssuer, testMCPResource)

	for _, host := range []string{"bifrost.test", "bifrost-tunnel.test", "unknown.test"} {
		for name, raw := range map[string]string{"tunnel": tunnelToken, "primary": primaryToken} {
			_, err := verifyMCPJWT(hostCtx(host), raw, cfg, key)
			assert.NoError(t, err, "%s token on %s", name, host)
		}
	}

	_, err := verifyMCPJWT(hostCtx("bifrost.test"), token(testTunnelIssuer, testMCPResource), cfg, key)
	assert.ErrorIs(t, err, errOAuth2TokenRejected, "one hostname's iss with another's aud")
	_, err = verifyMCPJWT(hostCtx("evil.test"), token("https://evil.test", "https://evil.test/mcp"), cfg, key)
	assert.ErrorIs(t, err, errOAuth2TokenRejected, "an issuer outside the list")

	libtest.SaveClientSettings(t, cfg, func(s *configstore.ClientConfig) { s.OAuth2ServerConfig.AdditionalIssuerURLs = nil })
	_, err = verifyMCPJWT(hostCtx("bifrost-tunnel.test"), tunnelToken, cfg, key)
	assert.ErrorIs(t, err, errOAuth2TokenRejected, "control: without the additional issuer its tokens are refused")
}

// BenchmarkVerifyMCPJWT measures the token check every authenticated /mcp request
// runs: with one issuer, and with an additional issuer for each kind of token.
func BenchmarkVerifyMCPJWT(b *testing.B) {
	key, priv := newTestSigningKey(&testing.T{})
	tunnelToken := mintTestToken(b, priv, key.KID, func(c jwt.MapClaims) {
		c["iss"] = testTunnelIssuer
		c["aud"] = jwt.ClaimStrings{testTunnelIssuer + "/mcp"}
	})
	primaryToken := mintTestToken(b, priv, key.KID, nil)
	single := newTestOAuth2Config(b, &mockOAuth2Store{signingKey: key}, configtables.MCPServerAuthModeOAuth, false)
	split := withTunnelIssuer(b, newTestOAuth2Config(b, &mockOAuth2Store{signingKey: key}, configtables.MCPServerAuthModeOAuth, false))
	for _, bc := range []struct {
		name  string
		cfg   *lib.Config
		token string
	}{
		{"single issuer", single, primaryToken},
		{"additional issuer, primary token", split, primaryToken},
		{"additional issuer, tunnel token on the primary host", split, tunnelToken},
	} {
		b.Run(bc.name, func(b *testing.B) {
			ctx := hostCtx("bifrost.test")
			b.ReportAllocs()
			for b.Loop() {
				if _, err := verifyMCPJWT(ctx, bc.token, bc.cfg, key); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func TestVerifyMCPJWT_Rejections(t *testing.T) {
	key, priv := newTestSigningKey(t)
	_, otherPriv := newTestSigningKey(t)
	store := &mockOAuth2Store{signingKey: key}
	cfg := newTestOAuth2Config(t, store, configtables.MCPServerAuthModeBoth, false)

	cases := []struct {
		name string
		// raw builds the token string under test.
		raw func() string
	}{
		{
			name: "expired token",
			raw: func() string {
				return mintTestToken(t, priv, key.KID, func(c jwt.MapClaims) {
					c["exp"] = time.Now().Add(-time.Minute).Unix()
				})
			},
		},
		{
			name: "nbf in the future",
			raw: func() string {
				return mintTestToken(t, priv, key.KID, func(c jwt.MapClaims) {
					c["nbf"] = time.Now().Add(time.Hour).Unix()
				})
			},
		},
		{
			name: "missing exp",
			raw: func() string {
				return mintTestToken(t, priv, key.KID, func(c jwt.MapClaims) {
					delete(c, "exp")
				})
			},
		},
		{
			name: "missing iat",
			raw: func() string {
				return mintTestToken(t, priv, key.KID, func(c jwt.MapClaims) {
					delete(c, "iat")
				})
			},
		},
		{
			name: "issuer mismatch",
			raw: func() string {
				return mintTestToken(t, priv, key.KID, func(c jwt.MapClaims) {
					c["iss"] = "https://evil.example"
				})
			},
		},
		{
			name: "audience mismatch",
			raw: func() string {
				return mintTestToken(t, priv, key.KID, func(c jwt.MapClaims) {
					c["aud"] = jwt.ClaimStrings{"https://bifrost.test/other"}
				})
			},
		},
		{
			name: "unknown kid",
			raw: func() string {
				return mintTestToken(t, priv, "wrong-kid", nil)
			},
		},
		{
			name: "wrong signing key",
			raw: func() string {
				return mintTestToken(t, otherPriv, key.KID, nil)
			},
		},
		{
			name: "non-RS256 algorithm (HS256)",
			raw: func() string {
				tok := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
					"iss": testIssuer, "aud": jwt.ClaimStrings{testMCPResource},
					"sub": "vk-123", "bf_mode": "vk", "iat": time.Now().Unix(),
					"nbf": time.Now().Unix(), "exp": time.Now().Add(time.Hour).Unix(),
				})
				tok.Header["kid"] = key.KID
				signed, err := tok.SignedString([]byte("hs-secret"))
				require.NoError(t, err)
				return signed
			},
		},
		{
			name: "RS-family but not RS256 (RS384)",
			raw: func() string {
				tok := jwt.NewWithClaims(jwt.SigningMethodRS384, jwt.MapClaims{
					"iss": testIssuer, "aud": jwt.ClaimStrings{testMCPResource},
					"sub": "vk-123", "bf_mode": "vk", "iat": time.Now().Unix(),
					"nbf": time.Now().Unix(), "exp": time.Now().Add(time.Hour).Unix(),
				})
				tok.Header["kid"] = key.KID
				signed, err := tok.SignedString(priv)
				require.NoError(t, err)
				return signed
			},
		},
		{
			name: "alg none",
			raw: func() string {
				header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none","typ":"JWT","kid":"test-kid"}`))
				payload := base64.RawURLEncoding.EncodeToString([]byte(`{"iss":"https://bifrost.test","aud":["https://bifrost.test/mcp"],"sub":"vk-123","bf_mode":"vk","iat":1700000000,"nbf":1700000000,"exp":9999999999}`))
				return header + "." + payload + "."
			},
		},
		{
			name: "malformed garbage",
			raw: func() string {
				return "eyJ.not-a-valid.token"
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := &fasthttp.RequestCtx{}
			claims, err := verifyMCPJWT(ctx, tc.raw(), cfg, key)
			require.Error(t, err)
			assert.Nil(t, claims)
			assert.ErrorIs(t, err, errOAuth2TokenRejected, "a bad token must be reported as a rejected token")
		})
	}
}

// TestVerifyBifrostJWTIgnoringExpiry_ChecksTheOtherTimeClaims pins the sign-out verifier: it
// accepts a token whose exp has passed, and only that. exp and iat are still required, and a
// token not yet valid (nbf ahead) or issued in the future (iat ahead) is refused.
func TestVerifyBifrostJWTIgnoringExpiry_ChecksTheOtherTimeClaims(t *testing.T) {
	key, priv := newTestSigningKey(t)
	cfg := newTestOAuth2Config(t, &mockOAuth2Store{signingKey: key}, configtables.MCPServerAuthModeBoth, false)
	verify := func(raw string) (*jwtMCPClaims, error) {
		return verifyBifrostJWTIgnoringExpiry(&fasthttp.RequestCtx{}, raw, cfg, key, testMCPResource)
	}

	expired := mintTestToken(t, priv, key.KID, func(c jwt.MapClaims) {
		c["iat"] = time.Now().Add(-time.Hour).Unix()
		c["nbf"] = time.Now().Add(-time.Hour).Unix()
		c["exp"] = time.Now().Add(-time.Minute).Unix()
	})
	claims, err := verify(expired)
	require.NoError(t, err, "an expired token is accepted on this path")
	assert.Equal(t, "vk-123", claims.Subject)

	refused := map[string]func(jwt.MapClaims){
		"nbf in the future": func(c jwt.MapClaims) { c["nbf"] = time.Now().Add(time.Hour).Unix() },
		"iat in the future": func(c jwt.MapClaims) { c["iat"] = time.Now().Add(time.Hour).Unix() },
		"missing exp":       func(c jwt.MapClaims) { delete(c, "exp") },
		"missing iat":       func(c jwt.MapClaims) { delete(c, "iat") },
	}
	for name, mutate := range refused {
		t.Run(name, func(t *testing.T) {
			claims, err := verify(mintTestToken(t, priv, key.KID, mutate))
			require.Error(t, err)
			assert.Nil(t, claims)
			assert.ErrorIs(t, err, errOAuth2TokenRejected)
		})
	}
}

// TestVerifyMCPJWT_NilSigningKeyNotLabeledInvalidToken pins that a nil signing
// key — the caller's signal that loading the key failed (no config store,
// missing key) — surfaces as a config fault, never as the caller's token being
// invalid.
func TestVerifyMCPJWT_NilSigningKeyNotLabeledInvalidToken(t *testing.T) {
	key, priv := newTestSigningKey(t)
	raw := mintTestToken(t, priv, key.KID, nil)
	cfg := newTestOAuth2Config(t, &mockOAuth2Store{signingKey: key}, configtables.MCPServerAuthModeBoth, false)

	ctx := &fasthttp.RequestCtx{}
	_, err := verifyMCPJWT(ctx, raw, cfg, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "signing key unavailable")
	assert.NotContains(t, err.Error(), "invalid token")
	assert.NotErrorIs(t, err, errOAuth2TokenRejected)
}

// TestCachedSigningKey_ConfigFaults pins that the handler's key loader — which
// now owns reading the signing key for the JWT verify path — surfaces
// infrastructure faults distinctly, never as the caller's token being invalid.
func TestCachedSigningKey_ConfigFaults(t *testing.T) {
	t.Run("nil config store", func(t *testing.T) {
		cfg := newTestOAuth2Config(t, nil, configtables.MCPServerAuthModeBoth, false)
		cfg.ConfigStore = nil
		h := &MCPServerHandler{config: cfg}
		_, err := h.config.GetOAuth2SigningKey(bgCtx())
		require.Error(t, err)
		assert.Equal(t, "config store unavailable", err.Error())
		assert.NotContains(t, err.Error(), "invalid token")
	})

	t.Run("signing key load error", func(t *testing.T) {
		store := &mockOAuth2Store{signingErr: configstore.ErrNotFound}
		cfg := newTestOAuth2Config(t, store, configtables.MCPServerAuthModeBoth, false)
		h := &MCPServerHandler{config: cfg}
		_, err := h.config.GetOAuth2SigningKey(bgCtx())
		require.Error(t, err)
		assert.NotContains(t, err.Error(), "invalid token")
	})
}

// TestInjectJWTContext checks what each bf_mode of a verified token puts on the request: the user,
// the value of the key a vk-mode token names, or the session, and the errors for a vk-mode token
// without a key, a token without a subject and an unknown mode.
func TestInjectJWTContext(t *testing.T) {

	t.Run("user mode sets user id", func(t *testing.T) {
		bc := schemas.NewBifrostContext(context.Background(), time.Time{})
		err := injectJWTContext(bc, &jwtMCPClaims{
			RegisteredClaims: jwt.RegisteredClaims{Subject: "user-1"}, BfMode: "user",
		}, "")
		require.NoError(t, err)
		assert.Equal(t, "user-1", bc.Value(schemas.BifrostContextKeyUserID))
		identity := bc.Grant().Identity()
		require.NotNil(t, identity)
		assert.Equal(t, grant.NewCredential(grant.CredentialMCPToken, "user-1"), identity.Credential())
		require.NotNil(t, identity.User())
		assert.Equal(t, "user-1", identity.User().ID)
	})

	t.Run("vk mode sets the raw vk value and lets governance derive the id", func(t *testing.T) {
		bc := schemas.NewBifrostContext(context.Background(), time.Time{})
		err := injectJWTContext(bc, &jwtMCPClaims{
			RegisteredClaims: jwt.RegisteredClaims{Subject: "vk-row-1"}, BfMode: "vk",
		}, "sk-bf-active")
		require.NoError(t, err)
		assert.Equal(t, "sk-bf-active", bc.Value(schemas.BifrostContextKeyVirtualKey))
		// The VK row ID is resolved later by governance's PreMCPConnectionHook from
		// the value, not stamped here — mirrors the x-bf-vk header path.
		assert.Nil(t, bc.Value(schemas.BifrostContextKeyGovernanceVirtualKeyID))
		// Settled as the key, the way a header key is, so governance resolves the key's permit.
		identity := bc.Grant().Identity()
		require.NotNil(t, identity)
		assert.Equal(t, grant.NewCredential(grant.CredentialVirtualKey, "sk-bf-active"), identity.Credential())
		assert.Nil(t, identity.User())
	})

	t.Run("vk mode without vk errors", func(t *testing.T) {
		bc := schemas.NewBifrostContext(context.Background(), time.Time{})
		err := injectJWTContext(bc, &jwtMCPClaims{
			RegisteredClaims: jwt.RegisteredClaims{Subject: "vk-row-1"}, BfMode: "vk",
		}, "")
		require.Error(t, err)
	})

	t.Run("session mode sets session id", func(t *testing.T) {
		bc := schemas.NewBifrostContext(context.Background(), time.Time{})
		err := injectJWTContext(bc, &jwtMCPClaims{
			RegisteredClaims: jwt.RegisteredClaims{Subject: "session-abc"}, BfMode: "session",
		}, "")
		require.NoError(t, err)
		assert.Equal(t, "session-abc", bc.Value(schemas.BifrostContextKeyMCPSessionID))
		// Nothing verified, nothing recorded: the request is admitted as anonymous.
		assert.Nil(t, bc.Grant())
	})

	t.Run("missing sub errors", func(t *testing.T) {
		bc := schemas.NewBifrostContext(context.Background(), time.Time{})
		err := injectJWTContext(bc, &jwtMCPClaims{BfMode: "user"}, "")
		require.Error(t, err)
	})

	t.Run("unknown bf_mode errors", func(t *testing.T) {
		bc := schemas.NewBifrostContext(context.Background(), time.Time{})
		err := injectJWTContext(bc, &jwtMCPClaims{
			RegisteredClaims: jwt.RegisteredClaims{Subject: "x"}, BfMode: "bogus",
		}, "")
		require.Error(t, err)
		assert.True(t, strings.Contains(err.Error(), "bf_mode"))
	})
}
