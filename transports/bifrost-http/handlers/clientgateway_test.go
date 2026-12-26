package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/fasthttp/router"
	"github.com/golang-jwt/jwt/v5"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configtables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/grant"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib/libtest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

const testClaudeCodeResource = testIssuer + "/gateway/claude-code"

// newClaudeCodeGateway builds the gateway handler on a real sqlite store (full
// migrations, so the device-code columns exist) with the gateway enabled, plus a
// consent handler sharing the same config. /mcp is left on header auth: the
// gateway does not depend on the MCP auth mode.
func newClaudeCodeGateway(t testing.TB, enforceAuth bool) (*clientGatewayEndpoint, *OAuth2ConsentHandler, configstore.ConfigStore, *lib.Config) {
	t.Helper()
	SetLogger(&mockLogger{})
	store := newRealOAuth2Store(t)
	cfg := newTestOAuth2Config(t, store, configtables.MCPServerAuthModeHeaders, enforceAuth)
	libtest.SaveClientSettings(t, cfg, func(s *configstore.ClientConfig) {
		s.OAuth2ServerConfig.Gateways = &configtables.ClientGatewaysConfig{ClaudeCode: &configtables.ClaudeCodeGatewayConfig{Enabled: true}}
	})
	consent, err := NewOAuth2ConsentHandler(cfg, nil, nil)
	require.NoError(t, err)
	return newClientGatewaysForTest(t, cfg).endpoint("claude-code"), consent, store, cfg
}

// seedGatewayVK stores an active virtual key, brings it into cfg's live store as a key write does,
// and returns it.
func seedGatewayVK(t testing.TB, cfg *lib.Config, id, value string) *configtables.TableVirtualKey {
	t.Helper()
	vk := &configtables.TableVirtualKey{ID: id, Name: id, Value: *schemas.NewSecretVar(value), IsActive: new(true)}
	require.NoError(t, cfg.ConfigStore.CreateVirtualKey(context.Background(), vk))
	refreshGatewayVK(t, cfg, id)
	return vk
}

// refreshGatewayVK re-reads a virtual key into cfg's live store, as the server does after a key
// write; the gateway resolves the keys its tokens name from there.
func refreshGatewayVK(t testing.TB, cfg *lib.Config, id string) {
	t.Helper()
	require.NoError(t, cfg.LiveStore.Refresh(context.Background(), []livestore.Ref{{Kind: livestore.KindVirtualKey, ID: id}}))
}

func jsonBody(t *testing.T, ctx *fasthttp.RequestCtx) map[string]any {
	t.Helper()
	var out map[string]any
	require.NoError(t, json.Unmarshal(ctx.Response.Body(), &out), string(ctx.Response.Body()))
	return out
}

func oauthErrorCode(t *testing.T, ctx *fasthttp.RequestCtx) string {
	t.Helper()
	code, _ := jsonBody(t, ctx)["error"].(string)
	return code
}

// startDeviceSignIn runs device_authorization the way Claude Code does (only
// surface=claude_code, no client_id) and returns the device and user codes.
func startDeviceSignIn(t *testing.T, h *clientGatewayEndpoint) (deviceCode, userCode string) {
	t.Helper()
	return startDeviceSignInAt(t, h, testIssuer)
}

// startDeviceSignInAt is startDeviceSignIn with the verification page expected on browserBase.
func startDeviceSignInAt(t *testing.T, h *clientGatewayEndpoint, browserBase string) (deviceCode, userCode string) {
	t.Helper()
	ctx := formPostCtx("surface=claude_code")
	h.handleDeviceAuthorization(ctx)
	require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))
	body := jsonBody(t, ctx)
	deviceCode, _ = body["device_code"].(string)
	userCode, _ = body["user_code"].(string)
	require.NotEmpty(t, deviceCode)
	require.Regexp(t, `^[BCDFGHJKLMNPQRSTVWXZ]{4}-[BCDFGHJKLMNPQRSTVWXZ]{4}$`, userCode)
	assert.Equal(t, browserBase+"/oauth/device", body["verification_uri"])
	assert.Equal(t, browserBase+"/oauth/device?user_code="+url.QueryEscape(userCode), body["verification_uri_complete"])
	assert.EqualValues(t, 600, body["expires_in"])
	assert.EqualValues(t, 5, body["interval"])
	return deviceCode, userCode
}

func pollDeviceToken(h *clientGatewayEndpoint, deviceCode string) *fasthttp.RequestCtx {
	ctx := formPostCtx(url.Values{"grant_type": {deviceCodeGrantType}, "device_code": {deviceCode}}.Encode())
	h.handleToken(ctx)
	return ctx
}

// approveWithVK runs the verification page and consent page legs for userCode
// using a virtual key, and returns the consent redirect.
func approveWithVK(t *testing.T, h *clientGatewayEndpoint, consent *OAuth2ConsentHandler, userCode, vkValue string) string {
	t.Helper()
	return submitDeviceConsent(t, h, consent, testIssuer, userCode, `{"mode":"vk","value":"`+vkValue+`","user_code":"`+userCode+`"}`)
}

// submitDeviceConsent runs the verification page for userCode, expects the consent
// page on browserBase, submits body there and returns the consent redirect.
func submitDeviceConsent(t *testing.T, h *clientGatewayEndpoint, consent *OAuth2ConsentHandler, browserBase, userCode, body string) string {
	t.Helper()
	verify := jsonPostCtx(`{"user_code":"` + strings.ToLower(userCode) + `"}`)
	h.handleDeviceVerify(verify)
	require.Equal(t, fasthttp.StatusOK, verify.Response.StatusCode(), string(verify.Response.Body()))
	consentURL, _ := jsonBody(t, verify)["consent_url"].(string)
	require.True(t, strings.HasPrefix(consentURL, browserBase+"/oauth/consent?flow="), consentURL)
	parsed, err := url.Parse(consentURL)
	require.NoError(t, err)
	flowID := parsed.Query().Get("flow")

	submit := jsonPostCtx(body)
	submit.SetUserValue("id", flowID)
	consent.flowSubmit(submit)
	require.Equal(t, fasthttp.StatusOK, submit.Response.StatusCode(), string(submit.Response.Body()))
	var resp consentFlowSubmitResponse
	require.NoError(t, json.Unmarshal(submit.Response.Body(), &resp))
	return resp.RedirectURL
}

func jsonPostCtx(body string) *fasthttp.RequestCtx {
	var req fasthttp.Request
	req.Header.SetMethod("POST")
	req.Header.SetContentType("application/json")
	req.SetBodyString(body)
	return initCtx(&req)
}

// bearerCtx builds a request carrying a gateway bearer.
func bearerCtx(token string) *fasthttp.RequestCtx {
	var req fasthttp.Request
	req.Header.SetMethod("POST")
	req.Header.Set("Authorization", "Bearer "+token)
	return initCtx(&req)
}

// otherGatewayProfile is a second client gateway for tests: Claude Code's
// protocol under another prefix, built-in client and audience.
type otherGatewayProfile struct{ claudeCodeProfile }

func (otherGatewayProfile) Name() string                                  { return "other-client" }
func (otherGatewayProfile) PathPrefix() string                            { return "/other-client" }
func (otherGatewayProfile) ClientID() string                              { return "bifrost-other-client" }
func (otherGatewayProfile) DisplayName() string                           { return "Other Client" }
func (otherGatewayProfile) Enabled(*configtables.OAuth2ServerConfig) bool { return true }

// TestClientGateway_GrantsStayOnTheirGateway pins that with several client
// gateways mounted, every grant is redeemable only on the gateway whose built-in
// client it was issued to: a device code, a refresh token and an access token
// from one gateway are all refused by another, and revoking at the wrong gateway
// leaves the grant alone.
func TestClientGateway_GrantsStayOnTheirGateway(t *testing.T) {
	SetLogger(&mockLogger{})
	store := newRealOAuth2Store(t)
	cfg := newTestOAuth2Config(t, store, configtables.MCPServerAuthModeHeaders, false)
	libtest.SaveClientSettings(t, cfg, func(s *configstore.ClientConfig) {
		s.OAuth2ServerConfig.Gateways = &configtables.ClientGatewaysConfig{ClaudeCode: &configtables.ClaudeCodeGatewayConfig{Enabled: true}}
	})
	gateways := newClientGatewaysForTest(t, cfg, claudeCodeProfile{}, otherGatewayProfile{})
	claude, other := gateways.endpoint("claude-code"), gateways.endpoint("other-client")
	consent, err := NewOAuth2ConsentHandler(cfg, nil, nil)
	require.NoError(t, err)
	vk := seedGatewayVK(t, cfg, "vk-cross", "sk-bf-cross")

	deviceCode, userCode := startDeviceSignIn(t, claude)

	approveWithVK(t, claude, consent, userCode, vk.Value.GetValue())
	assert.Equal(t, "expired_token", oauthErrorCode(t, pollDeviceToken(other, deviceCode)), "device code redeemed at the wrong gateway")

	issued := pollDeviceToken(claude, deviceCode)
	require.Equal(t, fasthttp.StatusOK, issued.Response.StatusCode(), string(issued.Response.Body()))
	accessToken, _ := jsonBody(t, issued)["access_token"].(string)
	refreshToken, _ := jsonBody(t, issued)["refresh_token"].(string)

	refreshElsewhere := formPostCtx(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refreshToken}}.Encode())
	other.handleToken(refreshElsewhere)
	assert.Equal(t, "invalid_grant", oauthErrorCode(t, refreshElsewhere), "refresh token used at the wrong gateway")

	called := false
	elsewhere := bearerCtx(accessToken)
	other.BearerMiddleware(func(*fasthttp.RequestCtx) { called = true })(elsewhere)
	assert.False(t, called)
	assert.Equal(t, fasthttp.StatusUnauthorized, elsewhere.Response.StatusCode(), "access token accepted by the wrong gateway")

	revokeElsewhere := formPostCtx(url.Values{"token": {refreshToken}}.Encode())
	other.handleRevoke(revokeElsewhere)
	require.Equal(t, fasthttp.StatusOK, revokeElsewhere.Response.StatusCode())
	stillValid := formPostCtx(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refreshToken}}.Encode())
	claude.handleToken(stillValid)
	assert.Equal(t, fasthttp.StatusOK, stillValid.Response.StatusCode(), "revoking at the wrong gateway must not revoke the grant: %s", stillValid.Response.Body())
}

// TestClientGateway_SharedDeviceVerify pins the one /oauth2/device/verify every
// gateway shares: it hands out the consent page for a sign-in from any enabled
// gateway, and refuses a code whose own gateway was switched off after the
// sign-in started, even while another gateway stays on.
func TestClientGateway_SharedDeviceVerify(t *testing.T) {
	SetLogger(&mockLogger{})
	store := newRealOAuth2Store(t)
	cfg := newTestOAuth2Config(t, store, configtables.MCPServerAuthModeHeaders, false)
	libtest.SaveClientSettings(t, cfg, func(s *configstore.ClientConfig) {
		s.OAuth2ServerConfig.Gateways = &configtables.ClientGatewaysConfig{ClaudeCode: &configtables.ClaudeCodeGatewayConfig{Enabled: true}}
	})
	gateways := newClientGatewaysForTest(t, cfg, claudeCodeProfile{}, otherGatewayProfile{})
	verify := func(userCode string) *fasthttp.RequestCtx {
		ctx := jsonPostCtx(`{"user_code":"` + userCode + `"}`)
		gateways.handleDeviceVerify(ctx)
		return ctx
	}

	_, claudeCode := startDeviceSignIn(t, gateways.endpoint("claude-code"))
	_, otherCode := startDeviceSignIn(t, gateways.endpoint("other-client"))
	for name, code := range map[string]string{"claude-code": claudeCode, "other-client": otherCode} {
		ctx := verify(code)
		require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), "%s: %s", name, ctx.Response.Body())
		assert.True(t, strings.HasPrefix(jsonBody(t, ctx)["consent_url"].(string), testIssuer+"/oauth/consent?flow="), name)
	}

	libtest.SaveClientSettings(t, cfg, func(s *configstore.ClientConfig) { s.OAuth2ServerConfig.Gateways.ClaudeCode.Enabled = false })
	assert.Equal(t, fasthttp.StatusNotFound, verify(claudeCode).Response.StatusCode(), "code of a switched-off gateway")
	assert.Equal(t, fasthttp.StatusOK, verify(otherCode).Response.StatusCode(), "the other gateway is unaffected")
}

func TestClaudeCodeGateway_DisabledAnswers404(t *testing.T) {
	for name, mutate := range map[string]func(*lib.Config){
		"toggle off": func(cfg *lib.Config) {
			libtest.SaveClientSettings(t, cfg, func(s *configstore.ClientConfig) { s.OAuth2ServerConfig.Gateways.ClaudeCode.Enabled = false })
		},
		"toggle unset": func(cfg *lib.Config) {
			libtest.SaveClientSettings(t, cfg, func(s *configstore.ClientConfig) { s.OAuth2ServerConfig.Gateways.ClaudeCode = nil })
		},
		"issuer url unset": func(cfg *lib.Config) {
			libtest.SaveClientSettings(t, cfg, func(s *configstore.ClientConfig) { s.OAuth2ServerConfig.IssuerURL = nil })
		},
	} {
		t.Run(name, func(t *testing.T) {
			h, _, _, cfg := newClaudeCodeGateway(t, false)
			mutate(cfg)

			for route, ctx := range map[string]*fasthttp.RequestCtx{
				"metadata":             getCtx("/gateway/claude-code/.well-known/oauth-authorization-server"),
				"device_authorization": formPostCtx("surface=claude_code"),
				"token":                formPostCtx("grant_type=refresh_token&refresh_token=x"),
				"revoke":               formPostCtx("token=x"),
				"verify":               jsonPostCtx(`{"user_code":"BCDF-GHJK"}`),
			} {
				switch route {
				case "metadata":
					h.handleMetadata(ctx)
				case "device_authorization":
					h.handleDeviceAuthorization(ctx)
				case "token":
					h.handleToken(ctx)
				case "revoke":
					h.handleRevoke(ctx)
				case "verify":
					h.handleDeviceVerify(ctx)
				}
				assert.Equal(t, fasthttp.StatusNotFound, ctx.Response.StatusCode(), route)
			}

			called := false
			ctx := bearerCtx("eyJx")
			h.BearerMiddleware(func(*fasthttp.RequestCtx) { called = true })(ctx)
			assert.False(t, called)
			assert.Equal(t, fasthttp.StatusNotFound, ctx.Response.StatusCode())
		})
	}
}

func TestClaudeCodeGateway_Metadata(t *testing.T) {
	h, _, _, _ := newClaudeCodeGateway(t, false)
	ctx := getCtx("/gateway/claude-code/.well-known/oauth-authorization-server")
	h.handleMetadata(ctx)
	require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode())
	body := jsonBody(t, ctx)
	// Claude Code only uses endpoints on the same origin as the base URL it was given.
	assert.Equal(t, testClaudeCodeResource, body["issuer"])
	assert.Equal(t, testClaudeCodeResource+"/oauth/device_authorization", body["device_authorization_endpoint"])
	assert.Equal(t, testClaudeCodeResource+"/oauth/token", body["token_endpoint"])
	assert.Equal(t, testClaudeCodeResource+"/oauth/revoke", body["revocation_endpoint"])
	assert.ElementsMatch(t, []any{deviceCodeGrantType, "refresh_token"}, body["grant_types_supported"])
	assert.NotContains(t, body, "authorization_endpoint")
}

func TestClaudeCodeGateway_DeviceSignInWithVirtualKey(t *testing.T) {
	h, consent, store, cfg := newClaudeCodeGateway(t, true)
	vk := seedGatewayVK(t, cfg, "vk-cc-1", "sk-bf-claude-code")

	deviceCode, userCode := startDeviceSignIn(t, h)

	// Before approval the device keeps polling; polling inside the interval is slowed.
	first := pollDeviceToken(h, deviceCode)
	assert.Equal(t, fasthttp.StatusBadRequest, first.Response.StatusCode())
	assert.Equal(t, "authorization_pending", oauthErrorCode(t, first))
	tooFast := pollDeviceToken(h, deviceCode)
	assert.Equal(t, "slow_down", oauthErrorCode(t, tooFast))

	redirect := approveWithVK(t, h, consent, userCode, vk.Value.GetValue())
	assert.Equal(t, testIssuer+"/oauth/device?approved=1", redirect)

	// The built-in client was registered so the consent page can name it.
	client, err := store.GetOAuth2ClientByClientID(context.Background(), claudeCodeClientID)
	require.NoError(t, err)
	assert.Equal(t, "Claude Code", client.ClientName)

	h.polls.forget(hashSHA256Hex(deviceCode)) // skip the poll interval
	tokenCtx := pollDeviceToken(h, deviceCode)
	require.Equal(t, fasthttp.StatusOK, tokenCtx.Response.StatusCode(), string(tokenCtx.Response.Body()))
	tokens := jsonBody(t, tokenCtx)
	accessToken, _ := tokens["access_token"].(string)
	refreshToken, _ := tokens["refresh_token"].(string)
	require.NotEmpty(t, accessToken)
	require.NotEmpty(t, refreshToken)
	assert.Equal(t, "Bearer", tokens["token_type"])
	assert.EqualValues(t, configtables.DefaultAccessTokenTTL, tokens["expires_in"])

	// The token is bound to the /gateway/claude-code audience: valid here, refused on /mcp.
	signingKey, err := store.GetOAuth2SigningKey(bgCtx())
	require.NoError(t, err)
	claims, err := verifyBifrostJWT(bgCtx(), accessToken, cfg, signingKey, testClaudeCodeResource)
	require.NoError(t, err)
	assert.Equal(t, string(schemas.MCPAuthModeVK), claims.BfMode)
	assert.Equal(t, vk.ID, claims.Subject)
	_, err = verifyMCPJWT(bgCtx(), accessToken, cfg, signingKey)
	assert.Error(t, err)

	// The device code is single-use.
	again := pollDeviceToken(h, deviceCode)
	assert.Equal(t, "expired_token", oauthErrorCode(t, again))

	// The bearer middleware turns the token into the virtual key it stands for
	// and strips the bearer before the request goes on.
	inference := bearerCtx(accessToken)
	inference.Request.Header.Set("x-api-key", "sk-bf-someone-else")
	var seenVK, seenAuth, seenAPIKey string
	var seenGatewayUser bool
	h.BearerMiddleware(func(ctx *fasthttp.RequestCtx) {
		seenVK = string(ctx.Request.Header.Peek("x-bf-vk"))
		seenAuth = string(ctx.Request.Header.Peek("Authorization"))
		seenAPIKey = string(ctx.Request.Header.Peek("x-api-key"))
		_, seenGatewayUser = lib.PreAuthenticated(ctx)
	})(inference)
	assert.Equal(t, vk.Value.GetValue(), seenVK)
	assert.Empty(t, seenAuth)
	assert.Empty(t, seenAPIKey)
	assert.False(t, seenGatewayUser, "a vk-mode request is authenticated by its x-bf-vk downstream, not by the user marker")

	// Claude Code refreshes with only grant_type and refresh_token.
	refresh := formPostCtx(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refreshToken}}.Encode())
	h.handleToken(refresh)
	require.Equal(t, fasthttp.StatusOK, refresh.Response.StatusCode(), string(refresh.Response.Body()))
	rotated, _ := jsonBody(t, refresh)["refresh_token"].(string)
	require.NotEmpty(t, rotated)
	refreshedClaims, err := verifyBifrostJWT(bgCtx(), jsonBody(t, refresh)["access_token"].(string), cfg, signingKey, testClaudeCodeResource)
	require.NoError(t, err)
	assert.Equal(t, vk.ID, refreshedClaims.Subject)

	// The grant is bound to /gateway/claude-code, so the /oauth2/token refresh path (the
	// handler it dispatches to when MCP OAuth is on) refuses it, even when the
	// caller names the built-in client.
	viaMCP := formPostCtx(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {rotated}, "client_id": {claudeCodeClientID}}.Encode())
	h.issuance.handleTokenRefresh(viaMCP)
	assert.Equal(t, "invalid_grant", oauthErrorCode(t, viaMCP))

	// Sign-out revokes the grant, so the rotated refresh token stops working.
	revoke := formPostCtx(url.Values{"token": {rotated}, "token_type_hint": {"refresh_token"}}.Encode())
	h.handleRevoke(revoke)
	require.Equal(t, fasthttp.StatusOK, revoke.Response.StatusCode())
	afterRevoke := formPostCtx(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {rotated}}.Encode())
	h.handleToken(afterRevoke)
	assert.Equal(t, "invalid_grant", oauthErrorCode(t, afterRevoke))
}

func TestClaudeCodeGateway_DeviceCodeErrors(t *testing.T) {
	h, _, store, _ := newClaudeCodeGateway(t, false)

	t.Run("unknown device code", func(t *testing.T) {
		ctx := pollDeviceToken(h, "not-a-device-code")
		assert.Equal(t, "expired_token", oauthErrorCode(t, ctx))
	})

	t.Run("missing device code", func(t *testing.T) {
		ctx := pollDeviceToken(h, "")
		assert.Equal(t, "invalid_request", oauthErrorCode(t, ctx))
	})

	t.Run("expired device code", func(t *testing.T) {
		hash := hashSHA256Hex("expired-device-code")
		require.NoError(t, store.CreateOAuth2AuthorizeRequest(context.Background(), &configtables.TableOAuth2AuthorizeRequest{
			ID: "expired-device", ClientID: claudeCodeClientID, Resource: testClaudeCodeResource,
			Status: configtables.OAuth2AuthorizeRequestStatusPending, DeviceCodeHash: &hash,
			ExpiresAt: time.Now().Add(-time.Minute), CreatedAt: time.Now(), UpdatedAt: time.Now(),
		}))
		ctx := pollDeviceToken(h, "expired-device-code")
		assert.Equal(t, "expired_token", oauthErrorCode(t, ctx))
	})

	t.Run("denied sign-in", func(t *testing.T) {
		hash := hashSHA256Hex("denied-device-code")
		require.NoError(t, store.CreateOAuth2AuthorizeRequest(context.Background(), &configtables.TableOAuth2AuthorizeRequest{
			ID: "denied-device", ClientID: claudeCodeClientID, Resource: testClaudeCodeResource,
			Status: configtables.OAuth2AuthorizeRequestStatusRevoked, DeviceCodeHash: &hash,
			ExpiresAt: time.Now().Add(time.Minute), CreatedAt: time.Now(), UpdatedAt: time.Now(),
		}))
		ctx := pollDeviceToken(h, "denied-device-code")
		assert.Equal(t, "access_denied", oauthErrorCode(t, ctx))
	})

	t.Run("unsupported grant", func(t *testing.T) {
		ctx := formPostCtx("grant_type=authorization_code&code=x")
		h.handleToken(ctx)
		assert.Equal(t, "unsupported_grant_type", oauthErrorCode(t, ctx))
	})

	t.Run("unknown user code", func(t *testing.T) {
		ctx := jsonPostCtx(`{"user_code":"BCDF-GHJK"}`)
		h.handleDeviceVerify(ctx)
		assert.Equal(t, fasthttp.StatusNotFound, ctx.Response.StatusCode())
	})

	t.Run("malformed user code", func(t *testing.T) {
		ctx := jsonPostCtx(`{"user_code":"BCD"}`)
		h.handleDeviceVerify(ctx)
		assert.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode())
	})
}

// TestClaudeCodeGateway_RefreshRejectsOtherClients pins that the gateway token
// endpoint only refreshes grants bound to the built-in Claude Code client: an
// MCP client's refresh token cannot be turned into a gateway token.
func TestClaudeCodeGateway_RefreshRejectsOtherClients(t *testing.T) {
	h, _, store, _ := newClaudeCodeGateway(t, false)
	cid := seedClient(t, store, []string{"http://127.0.0.1/cb"})
	seedConsentedRequest(t, store, "mcp-req", cid, "mcp-code", "challenge", "session", "sess-1", time.Now().Add(time.Minute))
	require.NoError(t, store.ConsumeOAuth2AuthorizeRequest(context.Background(), "mcp-req", &configtables.TableOAuth2RefreshToken{
		ID: "mcp-rt", TokenHash: hashSHA256Hex("mcp-refresh-token"), FamilyID: "mcp-req", ClientID: cid,
		BfMode: "session", BfSub: "sess-1", Resource: testMCPResource, CreatedAt: time.Now(),
	}))

	ctx := formPostCtx(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {"mcp-refresh-token"}}.Encode())
	h.handleToken(ctx)
	assert.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode())
	assert.Equal(t, "invalid_grant", oauthErrorCode(t, ctx))

	// Revoking it through the gateway is a no-op: only gateway grants are revocable there.
	revoke := formPostCtx("token=mcp-refresh-token")
	h.handleRevoke(revoke)
	assert.Equal(t, fasthttp.StatusOK, revoke.Response.StatusCode())
	rt, err := store.GetOAuth2RefreshTokenByHash(context.Background(), hashSHA256Hex("mcp-refresh-token"))
	require.NoError(t, err)
	assert.Nil(t, rt.RevokedAt)
}

// TestClaudeCodeGateway_BearerRejections checks that the gateway answers 401 to a missing, misused or
// expired bearer, and to a session whose virtual key is inactive, expired or deleted. The inactive and
// expired keys are held, so they are refused for their state rather than as missing.
func TestClaudeCodeGateway_BearerRejections(t *testing.T) {
	h, _, store, cfg := newClaudeCodeGateway(t, true)
	signingKey, err := store.GetOAuth2SigningKey(bgCtx())
	require.NoError(t, err)
	gatewayPriv, err := parseRSAPrivateKeyPEM(signingKey.PrivateKeyPEM)
	require.NoError(t, err)

	inactive := &configtables.TableVirtualKey{ID: "vk-off", Name: "vk-off", Value: *schemas.NewSecretVar("sk-bf-off"), IsActive: new(false)}
	require.NoError(t, store.CreateVirtualKey(context.Background(), inactive))
	refreshGatewayVK(t, cfg, "vk-off")
	past := time.Now().Add(-time.Hour)
	expired := &configtables.TableVirtualKey{ID: "vk-expired", Name: "vk-expired", Value: *schemas.NewSecretVar("sk-bf-expired"), IsActive: new(true), ExpiresAt: &past}
	require.NoError(t, store.CreateVirtualKey(context.Background(), expired))
	refreshGatewayVK(t, cfg, "vk-expired")

	mint := func(mutate func(jwt.MapClaims)) string {
		return mintTestToken(t, gatewayPriv, signingKey.KID, func(c jwt.MapClaims) {
			c["aud"] = jwt.ClaimStrings{testClaudeCodeResource}
			if mutate != nil {
				mutate(c)
			}
		})
	}

	cases := map[string]string{
		"no bearer":               "",
		"virtual key as bearer":   "sk-bf-claude-code",
		"mcp audience":            mint(func(c jwt.MapClaims) { c["aud"] = jwt.ClaimStrings{testMCPResource} }),
		"expired":                 mint(func(c jwt.MapClaims) { c["exp"] = time.Now().Add(-time.Minute).Unix() }),
		"inactive virtual key":    mint(func(c jwt.MapClaims) { c["sub"] = "vk-off" }),
		"expired virtual key":     mint(func(c jwt.MapClaims) { c["sub"] = "vk-expired" }),
		"deleted virtual key":     mint(func(c jwt.MapClaims) { c["sub"] = "vk-gone" }),
		"session while enforcing": mint(func(c jwt.MapClaims) { c["bf_mode"] = string(schemas.MCPAuthModeSession); c["sub"] = "sess-1" }),
	}
	for name, token := range cases {
		t.Run(name, func(t *testing.T) {
			var req fasthttp.Request
			req.Header.SetMethod("POST")
			if token != "" {
				req.Header.Set("Authorization", "Bearer "+token)
			}
			ctx := initCtx(&req)
			called := false
			h.BearerMiddleware(func(*fasthttp.RequestCtx) { called = true })(ctx)
			assert.False(t, called)
			assert.Equal(t, fasthttp.StatusUnauthorized, ctx.Response.StatusCode(), string(ctx.Response.Body()))
			assert.Equal(t, "false", string(ctx.Response.Header.Peek("x-should-retry")))
			body := jsonBody(t, ctx)
			assert.Equal(t, "error", body["type"])
			assert.Equal(t, "authentication_error", body["error"].(map[string]any)["type"])
			if name == "expired virtual key" {
				assert.Contains(t, string(ctx.Response.Body()), "has expired", "an expired key is refused as expired, not as missing")
			}
		})
	}

	t.Run("session token allowed when auth is not enforced", func(t *testing.T) {
		cfg := h.store
		libtest.SaveClientSettings(t, cfg, func(s *configstore.ClientConfig) { s.EnforceAuthOnInference = false })
		defer func() {
			libtest.SaveClientSettings(t, cfg, func(s *configstore.ClientConfig) { s.EnforceAuthOnInference = true })
		}()
		ctx := bearerCtx(mint(func(c jwt.MapClaims) { c["bf_mode"] = string(schemas.MCPAuthModeSession); c["sub"] = "sess-1" }))
		called := false
		h.BearerMiddleware(func(c *fasthttp.RequestCtx) {
			called = true
			assert.Empty(t, string(c.Request.Header.Peek("Authorization")))
			assert.Empty(t, string(c.Request.Header.Peek("x-bf-vk")))
			_, ok := lib.PreAuthenticated(c)
			assert.False(t, ok, "an anonymous session must not be marked as an authenticated user")
		})(ctx)
		assert.True(t, called)
	})
}

// TestClaudeCodeGateway_BearerUserMode pins the user-mode bearer path: an
// active user reaches the inference handlers attributed to that user, with the
// gateway token recorded as the credential (as /mcp does) and every other
// credential header stripped; a deactivated user is told to sign in again, and a
// failed liveness lookup is retriable rather than a sign-out.
func TestClaudeCodeGateway_BearerUserMode(t *testing.T) {
	h, _, store, _ := newClaudeCodeGateway(t, true)
	signingKey, err := store.GetOAuth2SigningKey(bgCtx())
	require.NoError(t, err)
	gatewayPriv, err := parseRSAPrivateKeyPEM(signingKey.PrivateKeyPEM)
	require.NoError(t, err)
	userToken := mintTestToken(t, gatewayPriv, signingKey.KID, func(c jwt.MapClaims) {
		c["aud"] = jwt.ClaimStrings{testClaudeCodeResource}
		c["bf_mode"] = string(schemas.MCPAuthModeUser)
		c["sub"] = "user-42"
	})

	t.Run("active user is attributed and credentials are stripped", func(t *testing.T) {
		h.identityResolver = &fakeResolver{userModeAvailable: true}
		ctx := bearerCtx(userToken)
		ctx.Request.Header.Set("x-api-key", "sk-ant-someone-else")
		ctx.Request.Header.Set("x-bf-vk", "sk-bf-someone-else")
		called := false
		h.BearerMiddleware(func(c *fasthttp.RequestCtx) {
			called = true
			assert.Equal(t, "user-42", c.UserValue(schemas.BifrostContextKeyUserID))
			assert.Equal(t, grant.NewCredential(grant.CredentialMCPToken, "user-42"), c.UserValue(schemas.BifrostContextKeyAuthCredential))
			assert.Empty(t, string(c.Request.Header.Peek("Authorization")))
			assert.Empty(t, string(c.Request.Header.Peek("x-api-key")))
			assert.Empty(t, string(c.Request.Header.Peek("x-bf-vk")))
			// The enterprise identity middleware runs next and finds no bearer
			// left; this marker is what tells it the user is already authenticated.
			method, ok := lib.PreAuthenticated(c)
			assert.True(t, ok, "user-mode request must be marked pre-authenticated")
			assert.Equal(t, lib.PreAuthClientGateway, method)
		})(ctx)
		assert.True(t, called, string(ctx.Response.Body()))
	})

	t.Run("deactivated user must sign in again", func(t *testing.T) {
		h.identityResolver = &fakeResolver{userModeAvailable: true, userInactive: true}
		ctx := bearerCtx(userToken)
		called := false
		h.BearerMiddleware(func(*fasthttp.RequestCtx) { called = true })(ctx)
		assert.False(t, called)
		assert.Equal(t, fasthttp.StatusUnauthorized, ctx.Response.StatusCode(), string(ctx.Response.Body()))
		assert.Equal(t, "false", string(ctx.Response.Header.Peek("x-should-retry")))
		assert.Equal(t, "authentication_error", jsonBody(t, ctx)["error"].(map[string]any)["type"])
	})

	t.Run("liveness lookup failure is retriable", func(t *testing.T) {
		h.identityResolver = &fakeResolver{userModeAvailable: true, userActiveErr: errors.New("idp unreachable")}
		ctx := bearerCtx(userToken)
		called := false
		h.BearerMiddleware(func(*fasthttp.RequestCtx) { called = true })(ctx)
		assert.False(t, called)
		assert.Equal(t, fasthttp.StatusServiceUnavailable, ctx.Response.StatusCode(), string(ctx.Response.Body()))
		assert.Empty(t, string(ctx.Response.Header.Peek("x-should-retry")))
	})
}

// TestClientGateway_DeviceVerifyNeedsNoCredentials pins that /oauth2/device/verify stays public:
// a developer with no dashboard account calls it. Registering the routes with the OSS /api auth
// chain (setup lock, dashboard auth) must not put it behind either, in both auth states.
func TestClientGateway_DeviceVerifyNeedsNoCredentials(t *testing.T) {
	for name, authConfig := range map[string]*configstore.AuthConfig{
		"dashboard auth enabled": {AdminUserName: schemas.NewSecretVar("admin"), AdminPassword: schemas.NewSecretVar("hashed"), IsEnabled: true},
		"setup lock active":      nil,
	} {
		t.Run(name, func(t *testing.T) {
			h, _, _, _ := newClaudeCodeGateway(t, false)
			_, userCode := startDeviceSignIn(t, h)
			am := newSetupLockedAuthMiddleware("setup-secret", authConfig)
			r := router.New()
			h.ClientGatewayHandler.RegisterRoutes(r, am.SetupLockMiddleware(), am.APIMiddleware())

			ctx := jsonPostCtx(`{"user_code":"` + userCode + `"}`)
			ctx.Request.SetRequestURI("/oauth2/device/verify")
			r.Handler(ctx)
			require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))
			assert.Contains(t, jsonBody(t, ctx)["consent_url"], "/oauth/consent?flow=")
		})
	}
}

// TestClaudeCodeGateway_BrowserBaseURL pins that browser_base_url moves every
// page of a device sign-in the user opens (verification, consent, approved and
// denied), while the gateway's own metadata stays on the issuer.
func TestClaudeCodeGateway_BrowserBaseURL(t *testing.T) {
	h, consent, _, cfg := newClaudeCodeGateway(t, false)
	libtest.SaveClientSettings(t, cfg, func(s *configstore.ClientConfig) {
		s.OAuth2ServerConfig.BrowserBaseURL = schemas.NewSecretVar(testBrowserBase)
	})
	vk := seedGatewayVK(t, cfg, "vk-browser", "sk-bf-browser")

	_, approveCode := startDeviceSignInAt(t, h, testBrowserBase)
	assert.Equal(t, testBrowserBase+"/oauth/device?approved=1", submitDeviceConsent(t, h, consent, testBrowserBase, approveCode,
		`{"mode":"vk","value":"`+vk.Value.GetValue()+`","user_code":"`+approveCode+`"}`))
	_, denyCode := startDeviceSignInAt(t, h, testBrowserBase)
	assert.Equal(t, testBrowserBase+"/oauth/device?denied=1", submitDeviceConsent(t, h, consent, testBrowserBase, denyCode, `{"deny":true}`))

	meta := &fasthttp.RequestCtx{}
	h.handleMetadata(meta)
	require.Equal(t, fasthttp.StatusOK, meta.Response.StatusCode())
	assert.Equal(t, testClaudeCodeResource, jsonBody(t, meta)["issuer"])
}

// TestClaudeCodeGateway_AdditionalIssuer pins the gateway on an additional
// issuer's hostname: its metadata names that issuer, a sign-in started there gets
// tokens naming it, and those tokens are honoured on the primary's hostname.
func TestClaudeCodeGateway_AdditionalIssuer(t *testing.T) {
	h, consent, _, cfg := newClaudeCodeGateway(t, false)
	withTunnelIssuer(t, cfg)
	vk := seedGatewayVK(t, cfg, "vk-tunnel", "sk-bf-tunnel")
	onTunnel := func(ctx *fasthttp.RequestCtx) *fasthttp.RequestCtx {
		ctx.Request.Header.SetHost("bifrost-tunnel.test")
		return ctx
	}
	gatewayResource := testTunnelIssuer + "/gateway/claude-code"

	meta := onTunnel(&fasthttp.RequestCtx{})
	h.handleMetadata(meta)
	assert.Equal(t, gatewayResource, jsonBody(t, meta)["issuer"])

	start := onTunnel(formPostCtx("surface=claude_code"))
	h.handleDeviceAuthorization(start)
	require.Equal(t, fasthttp.StatusOK, start.Response.StatusCode(), string(start.Response.Body()))
	deviceCode, _ := jsonBody(t, start)["device_code"].(string)
	userCode, _ := jsonBody(t, start)["user_code"].(string)
	submitDeviceConsent(t, h, consent, testIssuer, userCode, `{"mode":"vk","value":"`+vk.Value.GetValue()+`","user_code":"`+userCode+`"}`)

	poll := onTunnel(formPostCtx(url.Values{"grant_type": {deviceCodeGrantType}, "device_code": {deviceCode}}.Encode()))
	h.handleToken(poll)
	require.Equal(t, fasthttp.StatusOK, poll.Response.StatusCode(), string(poll.Response.Body()))
	access, _ := jsonBody(t, poll)["access_token"].(string)
	claims := jwt.MapClaims{}
	_, _, err := jwt.NewParser().ParseUnverified(access, claims)
	require.NoError(t, err)
	assert.Equal(t, testTunnelIssuer, claims["iss"])
	assert.Equal(t, []any{gatewayResource}, claims["aud"])

	called := false
	onPrimary := bearerCtx(access)
	h.BearerMiddleware(func(*fasthttp.RequestCtx) { called = true })(onPrimary)
	assert.True(t, called, "a tunnel-issued gateway token on the primary's hostname: %s", onPrimary.Response.Body())

	// The token is now cached against the primary's resource, which removing the tunnel issuer does not move.
	libtest.SaveClientSettings(t, cfg, func(s *configstore.ClientConfig) { s.OAuth2ServerConfig.AdditionalIssuerURLs = nil })
	called = false
	afterRemoval := bearerCtx(access)
	h.BearerMiddleware(func(*fasthttp.RequestCtx) { called = true })(afterRemoval)
	assert.False(t, called, "a removed issuer's cached token must not pass")
	assert.Equal(t, fasthttp.StatusUnauthorized, afterRemoval.Response.StatusCode(), string(afterRemoval.Response.Body()))
}

// TestClaudeCodeGateway_DeniedSignIn pins the consent page's Deny on a device sign-in: the
// browser is sent to the denied page, the device's next poll is answered access_denied (RFC
// 8628 §3.5) instead of polling until the code expires, and the refused sign-in cannot then be
// approved.
func TestClaudeCodeGateway_DeniedSignIn(t *testing.T) {
	h, consent, _, cfg := newClaudeCodeGateway(t, false)
	vk := seedGatewayVK(t, cfg, "vk-deny", "sk-bf-deny")
	deviceCode, userCode := startDeviceSignIn(t, h)

	verify := jsonPostCtx(`{"user_code":"` + userCode + `"}`)
	h.handleDeviceVerify(verify)
	require.Equal(t, fasthttp.StatusOK, verify.Response.StatusCode(), string(verify.Response.Body()))
	consentURL, _ := jsonBody(t, verify)["consent_url"].(string)
	parsed, err := url.Parse(consentURL)
	require.NoError(t, err)
	flowID := parsed.Query().Get("flow")

	deny := jsonPostCtx(`{"deny":true}`)
	deny.SetUserValue("id", flowID)
	consent.flowSubmit(deny)
	require.Equal(t, fasthttp.StatusOK, deny.Response.StatusCode(), string(deny.Response.Body()))
	var resp consentFlowSubmitResponse
	require.NoError(t, json.Unmarshal(deny.Response.Body(), &resp))
	assert.Equal(t, testIssuer+"/oauth/device?denied=1", resp.RedirectURL)

	assert.Equal(t, "access_denied", oauthErrorCode(t, pollDeviceToken(h, deviceCode)))

	approve := jsonPostCtx(`{"mode":"vk","value":"` + vk.Value.GetValue() + `","user_code":"` + userCode + `"}`)
	approve.SetUserValue("id", flowID)
	consent.flowSubmit(approve)
	assert.NotEqual(t, fasthttp.StatusOK, approve.Response.StatusCode(), "a refused sign-in must not be approvable afterwards")
}

// TestClientGateway_BearerRunsInsideOuterMiddlewares pins where the bearer check sits
// in the inference chain: after the outer middlewares (tracing, recovery), so its own
// rejections are traced and a panic in it is recovered, and before the auth
// middlewares, which must see the identity it resolved rather than the raw token.
func TestClientGateway_BearerRunsInsideOuterMiddlewares(t *testing.T) {
	h, _, _, _ := newClaudeCodeGateway(t, true)
	var outerSaw, authSaw bool
	outer := func(next fasthttp.RequestHandler) fasthttp.RequestHandler {
		return func(ctx *fasthttp.RequestCtx) { outerSaw = true; next(ctx) }
	}
	auth := func(next fasthttp.RequestHandler) fasthttp.RequestHandler {
		return func(ctx *fasthttp.RequestCtx) { authSaw = true; next(ctx) }
	}
	r := router.New()
	h.ClientGatewayHandler.RegisterInferenceRoutes(r, nil, nil, 1, outer, auth)

	ctx := &fasthttp.RequestCtx{}
	ctx.Request.Header.SetMethod(fasthttp.MethodPost)
	ctx.Request.SetRequestURI(claudeCodeGatewayPathPrefix + "/v1/messages")
	r.Handler(ctx)

	assert.Equal(t, fasthttp.StatusUnauthorized, ctx.Response.StatusCode(), string(ctx.Response.Body()))
	assert.True(t, outerSaw, "the outer middlewares must see a request the gateway rejects, or its 401s go untraced")
	assert.False(t, authSaw, "the auth middlewares run after the bearer check, so a rejected request never reaches them")
}

func TestClaudeCodeGateway_DeviceAuthorizationRateLimit(t *testing.T) {
	h, _, _, _ := newClaudeCodeGateway(t, false)
	for i := 0; i < clientGatewayDeviceAuthorizationLimit; i++ {
		ctx := formPostCtx("surface=claude_code")
		h.handleDeviceAuthorization(ctx)
		require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))
	}
	ctx := formPostCtx("surface=claude_code")
	h.handleDeviceAuthorization(ctx)
	assert.Equal(t, fasthttp.StatusTooManyRequests, ctx.Response.StatusCode())
	assert.Equal(t, "slow_down", oauthErrorCode(t, ctx))
}

// TestClaudeCodeGateway_RevokeRateLimit pins that sign-out answers a limited number of requests
// per address, like the device endpoints: an unknown token is looked up and, when it reads as an
// access token, verified, so past the limit the endpoint answers 429 slow_down before any of that
// work.
func TestClaudeCodeGateway_RevokeRateLimit(t *testing.T) {
	h, _, _, _ := newClaudeCodeGateway(t, false)
	for i := 0; i < clientGatewayRevokeLimit; i++ {
		ctx := formPostCtx("token=not-a-known-token")
		h.handleRevoke(ctx)
		require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))
	}
	ctx := formPostCtx("token=not-a-known-token")
	h.handleRevoke(ctx)
	assert.Equal(t, fasthttp.StatusTooManyRequests, ctx.Response.StatusCode())
	assert.Equal(t, "slow_down", oauthErrorCode(t, ctx))
	assert.Equal(t, "60", string(ctx.Response.Header.Peek("Retry-After")))
}

// TestClaudeCodeGatewayTokenCache pins the verified-token cache: an entry only
// answers for the resource it was verified against and only until the token
// expires, tokens without an expiry are not kept, and the cache never grows past
// its cap.
func TestClaudeCodeGatewayTokenCache(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	claims := func(exp time.Time) *jwtMCPClaims {
		return &jwtMCPClaims{RegisteredClaims: jwt.RegisteredClaims{Subject: "vk-1", ExpiresAt: jwt.NewNumericDate(exp)}}
	}
	c, err := newGatewayTokenCache(liveStoreForTest(t), 2)
	require.NoError(t, err)
	c.put("tok-a", testClaudeCodeResource, claims(now.Add(time.Minute)), now)

	assert.NotNil(t, c.get("tok-a", testClaudeCodeResource, now.Add(30*time.Second)))
	assert.Nil(t, c.get("tok-a", "https://moved.example.com/gateway/claude-code", now), "another resource is a miss")
	assert.Nil(t, c.get("tok-a", testClaudeCodeResource, now.Add(time.Minute)), "an expired token is a miss")
	assert.Nil(t, c.get("tok-b", testClaudeCodeResource, now))

	c.put("tok-noexp", testClaudeCodeResource, &jwtMCPClaims{}, now)
	assert.Nil(t, c.get("tok-noexp", testClaudeCodeResource, now), "a token without exp is not cached")

	c.put("tok-b", testClaudeCodeResource, claims(now.Add(time.Minute)), now)
	c.put("tok-c", testClaudeCodeResource, claims(now.Add(time.Minute)), now)
	assert.Equal(t, 2, tableLen(c.entries), "a full cache does not grow")
	assert.Nil(t, c.get("tok-c", testClaudeCodeResource, now))

	later := now.Add(2 * time.Minute)
	c.put("tok-c", testClaudeCodeResource, claims(later.Add(time.Minute)), later)
	assert.NotNil(t, c.get("tok-c", testClaudeCodeResource, later), "expired entries are swept to make room")
	assert.LessOrEqual(t, tableLen(c.entries), 2)
	assert.Equal(t, tableLen(c.entries), c.size, "the size count follows the table")
}

// TestClaudeCodeGateway_CachedTokenStillChecked pins that a token served from
// the verified-token cache is still refused once the issuer moves (its audience
// no longer matches) and once the virtual key behind it is deactivated.
func TestClaudeCodeGateway_CachedTokenStillChecked(t *testing.T) {
	h, _, store, cfg := newClaudeCodeGateway(t, true)
	vk := seedGatewayVK(t, cfg, "vk-cached", "sk-bf-cached")
	signingKey, err := store.GetOAuth2SigningKey(bgCtx())
	require.NoError(t, err)
	priv, err := parseRSAPrivateKeyPEM(signingKey.PrivateKeyPEM)
	require.NoError(t, err)
	token := mintTestToken(t, priv, signingKey.KID, func(c jwt.MapClaims) {
		c["aud"] = jwt.ClaimStrings{testClaudeCodeResource}
		c["sub"] = vk.ID
	})
	run := func() int {
		ctx := bearerCtx(token)
		h.BearerMiddleware(func(c *fasthttp.RequestCtx) { c.SetStatusCode(fasthttp.StatusOK) })(ctx)
		return ctx.Response.StatusCode()
	}

	require.Equal(t, fasthttp.StatusOK, run())
	require.NotNil(t, h.tokens.get(token, testClaudeCodeResource, time.Now()), "the verified token is cached")
	require.Equal(t, fasthttp.StatusOK, run(), "served from the cache")

	t.Run("issuer change", func(t *testing.T) {
		original := cfg.ClientSettings().OAuth2ServerConfig.IssuerURL
		libtest.SaveClientSettings(t, cfg, func(s *configstore.ClientConfig) {
			s.OAuth2ServerConfig.IssuerURL = schemas.NewSecretVar("https://moved.example.com")
		})
		defer func() {
			libtest.SaveClientSettings(t, cfg, func(s *configstore.ClientConfig) { s.OAuth2ServerConfig.IssuerURL = original })
		}()
		assert.Equal(t, fasthttp.StatusUnauthorized, run())
	})

	t.Run("deactivated virtual key", func(t *testing.T) {
		require.Equal(t, fasthttp.StatusOK, run())
		vk.IsActive = new(false)
		require.NoError(t, store.UpdateVirtualKey(context.Background(), vk))
		refreshGatewayVK(t, cfg, vk.ID)
		assert.Equal(t, fasthttp.StatusUnauthorized, run())
	})
}

// BenchmarkClaudeCodeGatewayBearerMiddleware measures what the bearer
// middleware adds to every gateway request in steady state: the enabled check,
// RS256 verification against the cached signing key, the identity re-check
// (a live-store virtual-key lookup, or the user resolver), and the header rewrite.
func BenchmarkClaudeCodeGatewayBearerMiddleware(b *testing.B) {
	h, _, store, cfg := newClaudeCodeGateway(b, true)
	vk := seedGatewayVK(b, cfg, "vk-bench", "sk-bf-bench")
	h.identityResolver = &fakeResolver{userModeAvailable: true}
	signingKey, err := store.GetOAuth2SigningKey(bgCtx())
	require.NoError(b, err)
	priv, err := parseRSAPrivateKeyPEM(signingKey.PrivateKeyPEM)
	require.NoError(b, err)
	// Warm the process-lifetime signing-key cache, as any running server has.
	_, err = h.store.GetOAuth2SigningKey(bgCtx())
	require.NoError(b, err)

	withTunnelIssuer(b, cfg)
	for _, mode := range []struct {
		name string
		sub  string
		bf   schemas.MCPAuthMode
		iss  string // empty: the primary issuer
		fid  string // non-empty: the token names this sign-in, confirmed live
	}{
		{"vk", vk.ID, schemas.MCPAuthModeVK, "", ""},
		{"user", "user-bench", schemas.MCPAuthModeUser, "", ""},
		{"vk, tunnel token on the primary host", vk.ID, schemas.MCPAuthModeVK, testTunnelIssuer, ""},
		{"vk, signed-in grant (live sign-in cached)", vk.ID, schemas.MCPAuthModeVK, "", "fam-bench"},
	} {
		token := "Bearer " + mintTestToken(b, priv, signingKey.KID, func(c jwt.MapClaims) {
			c["aud"] = jwt.ClaimStrings{testClaudeCodeResource}
			if mode.iss != "" {
				c["iss"] = mode.iss
				c["aud"] = jwt.ClaimStrings{mode.iss + "/gateway/claude-code"}
			}
			c["bf_mode"] = string(mode.bf)
			c["sub"] = mode.sub
			if mode.fid != "" {
				c["bf_fid"] = mode.fid
			}
		})
		b.Run(mode.name, func(b *testing.B) {
			if mode.fid != "" {
				cfg.ConfigStore = familyReadStore{ConfigStore: store, active: func(context.Context, string) (bool, error) { return true, nil }}
				b.Cleanup(func() { cfg.ConfigStore = store })
			}
			var req fasthttp.Request
			req.Header.SetMethod("POST")
			ctx := initCtx(&req)
			passed := 0
			next := h.BearerMiddleware(func(*fasthttp.RequestCtx) { passed++ })
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				ctx.Request.Header.Set("Authorization", token)
				next(ctx)
			}
			b.StopTimer()
			require.Equal(b, b.N, passed, string(ctx.Response.Body()))
		})
	}
}

// TestClaudeCodeIPRateLimiter pins the sign-in limiter's per-key window and its
// memory bound: past maxKeys live windows a new address is refused rather than
// tracked, existing addresses keep their own counts, and once their windows
// expire a sweep frees room again.
func TestClaudeCodeIPRateLimiter(t *testing.T) {
	start := time.Unix(1_700_000_000, 0)

	t.Run("per-key fixed window", func(t *testing.T) {
		l, err := newIPRateLimiter(liveStoreForTest(t), "windows", 2, time.Minute)
		require.NoError(t, err)
		assert.True(t, l.allow("a", start))
		assert.True(t, l.allow("a", start.Add(time.Second)))
		assert.False(t, l.allow("a", start.Add(2*time.Second)), "third hit inside the window")
		assert.True(t, l.allow("b", start.Add(2*time.Second)), "another address has its own window")
		assert.True(t, l.allow("a", start.Add(time.Minute)), "a new window starts once the old one ends")
	})

	t.Run("bounded number of tracked addresses", func(t *testing.T) {
		l, err := newIPRateLimiter(liveStoreForTest(t), "windows", 5, time.Minute)
		require.NoError(t, err)
		l.maxKeys = 3
		for _, key := range []string{"a", "b", "c"} {
			require.True(t, l.allow(key, start))
		}
		assert.False(t, l.allow("d", start.Add(time.Second)), "a new address past the cap is refused")
		assert.True(t, l.allow("a", start.Add(time.Second)), "a tracked address keeps its budget")
		assert.Equal(t, 3, tableLen(l.windows))

		later := start.Add(time.Minute + time.Second)
		assert.True(t, l.allow("d", later), "expired windows are swept to make room")
		assert.LessOrEqual(t, tableLen(l.windows), 3)
		assert.Equal(t, tableLen(l.windows), l.size, "the size count follows the table")
	})
}

// BenchmarkClaudeCodeIPRateLimiter measures one sign-in hit against the device-authorization
// limiter while it tracks 300 addresses: a hit inside the address's current window, which counts
// it, and a hit after the address's window ended, which starts a new one.
func BenchmarkClaudeCodeIPRateLimiter(b *testing.B) {
	const addresses = 300
	start := time.Unix(1_700_000_000, 0)
	ips := make([]string, addresses)
	for i := range ips {
		ips[i] = fmt.Sprintf("10.0.%d.%d", i/256, i%256)
	}
	l, err := newIPRateLimiter(liveStoreForTest(b), clientGatewayDeviceAuthWindowsTable, clientGatewayDeviceAuthorizationLimit, clientGatewayRateLimitWindow)
	require.NoError(b, err)
	for _, ip := range ips {
		require.True(b, l.allow(ip, start))
	}

	b.Run("inside-window", func(b *testing.B) {
		b.ReportAllocs()
		i := 0
		for b.Loop() {
			l.allow(ips[i%addresses], start.Add(time.Second))
			i++
		}
	})
	// rolled counts the rollover hits across every run of the case (-count runs it again over the
	// same limiter), so each pass over the addresses is one window later than the last.
	rolled := 0
	b.Run("window-rollover", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			// Each pass over the addresses is one window later, so every hit finds its window ended.
			if !l.allow(ips[rolled%addresses], start.Add(time.Duration(rolled/addresses+1)*clientGatewayRateLimitWindow)) {
				b.Fatal("a hit that starts a new window is allowed")
			}
			rolled++
		}
	})
}

func TestClaudeCodeUserCode(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 50; i++ {
		code, err := generateGatewayUserCode()
		require.NoError(t, err)
		require.Regexp(t, `^[BCDFGHJKLMNPQRSTVWXZ]{4}-[BCDFGHJKLMNPQRSTVWXZ]{4}$`, code)
		seen[code] = true
	}
	assert.Greater(t, len(seen), 45)
	assert.Equal(t, "WDJBMJHT", normalizeGatewayUserCode(" wdjb-mjht "))
	assert.Equal(t, "WDJBMJHT", normalizeGatewayUserCode("WDJB MJHT"))
}

// gatewayManager stands for the server behind a client gateway handler in tests: a sign-out's
// eviction is recorded and applied to cfg, as the server applies it to its own config.
type gatewayManager struct {
	cfg     *lib.Config
	mu      sync.Mutex
	evicted []string
}

// gatewayManagerFor returns a gatewayManager applying evictions to cfg; nil cfg only records them.
func gatewayManagerFor(cfg *lib.Config) *gatewayManager {
	return &gatewayManager{cfg: cfg}
}

// EvictGatewaySignIn records familyID and drops it from m's config.
func (m *gatewayManager) EvictGatewaySignIn(_ context.Context, familyID string) {
	m.mu.Lock()
	m.evicted = append(m.evicted, familyID)
	m.mu.Unlock()
	if m.cfg != nil {
		m.cfg.EvictGatewaySignIn(familyID)
	}
}

// evictions returns the grant families m was asked to drop, in order.
func (m *gatewayManager) evictions() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.evicted...)
}

// newClientGatewaysForTest builds the client gateway handler over cfg's live store for profiles,
// failing the test on an error and closing the handler when the test ends.
func newClientGatewaysForTest(t testing.TB, cfg *lib.Config, profiles ...ClientGatewayProfile) *ClientGatewayHandler {
	t.Helper()
	h, err := NewClientGatewayHandler(gatewayManagerFor(cfg), cfg, nil, nil, profiles...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { h.Close(context.Background()) })
	return h
}

// TestClientGatewayKeepsItsPacingInTheLiveStore pins that the handler's sign-in windows, poll
// times and verified tokens are live-store tables, that a second handler on the same store is
// refused until the first is closed and leaves the first handler's tables and entries alone, that
// closing a retired handler again leaves its replacement's tables alone, and that a store-less
// config is refused.
func TestClientGatewayKeepsItsPacingInTheLiveStore(t *testing.T) {
	cfg := libtest.WithSettings(t, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{}})
	live := cfg.LiveStore
	h, err := NewClientGatewayHandler(gatewayManagerFor(cfg), cfg, nil, nil)
	require.NoError(t, err)
	names := []string{clientGatewayDeviceAuthWindowsTable, clientGatewayDeviceVerifyWindowsTable, clientGatewayTelemetryWindowsTable, clientGatewayDevicePollsTable, clientGatewayVerifiedTokensTable}
	requireHeld := func(why string) {
		t.Helper()
		for _, name := range names {
			_, err := live.NewTable[string, int](context.Background(), name)
			require.Error(t, err, "%s: %s", name, why)
		}
	}
	requireHeld("held by the handler")
	const ip = "203.0.113.7"
	now := time.Now()
	require.True(t, h.deviceAuthLimiter.allow(ip, now))

	_, err = NewClientGatewayHandler(gatewayManagerFor(cfg), cfg, nil, nil)
	require.Error(t, err, "a second handler on the same store is refused")
	requireHeld("a refused handler leaves the first handler's tables in place")
	_, ok := h.deviceAuthLimiter.windows.Get(ip)
	require.True(t, ok, "a refused handler leaves the first handler's entries in place")

	h.Close(context.Background())
	again, err := NewClientGatewayHandler(gatewayManagerFor(cfg), cfg, nil, nil)
	require.NoError(t, err, "closing drops the tables, so a new handler can create them")
	require.True(t, again.deviceAuthLimiter.allow(ip, now))
	h.Close(context.Background())
	requireHeld("closing the retired handler again leaves its replacement's tables in place")
	_, ok = again.deviceAuthLimiter.windows.Get(ip)
	require.True(t, ok, "closing the retired handler again leaves its replacement's entries in place")
	again.Close(context.Background())
	_, err = NewClientGatewayHandler(gatewayManagerFor(nil), &lib.Config{}, nil, nil)
	require.ErrorIs(t, err, ErrMissingDependency)
}

// tableLen counts the entries t holds.
func tableLen[K comparable, V any](t *livestore.Table[K, V]) int {
	n := 0
	t.Range(func(K, V) bool { n++; return true })
	return n
}

// signInClaudeCodeWithVK runs a full device sign-in for the virtual key value and returns the
// access and refresh tokens it issues.
func signInClaudeCodeWithVK(t *testing.T, h *clientGatewayEndpoint, consent *OAuth2ConsentHandler, vkValue string) (accessToken, refreshToken string) {
	t.Helper()
	deviceCode, userCode := startDeviceSignIn(t, h)
	approveWithVK(t, h, consent, userCode, vkValue)
	h.polls.forget(hashSHA256Hex(deviceCode))
	issued := pollDeviceToken(h, deviceCode)
	require.Equal(t, fasthttp.StatusOK, issued.Response.StatusCode(), string(issued.Response.Body()))
	accessToken, _ = jsonBody(t, issued)["access_token"].(string)
	refreshToken, _ = jsonBody(t, issued)["refresh_token"].(string)
	require.NotEmpty(t, accessToken)
	require.NotEmpty(t, refreshToken)
	return accessToken, refreshToken
}

// newSecondGatewayNode builds a second gateway process over the same config store: its own config
// and live store, holding the virtual keys vkIDs as the server would after loading them.
func newSecondGatewayNode(t *testing.T, store configstore.ConfigStore, vkIDs ...string) *clientGatewayEndpoint {
	t.Helper()
	cfg := newTestOAuth2Config(t, store, configtables.MCPServerAuthModeHeaders, true)
	libtest.SaveClientSettings(t, cfg, func(s *configstore.ClientConfig) {
		s.OAuth2ServerConfig.Gateways = &configtables.ClientGatewaysConfig{ClaudeCode: &configtables.ClaudeCodeGatewayConfig{Enabled: true}}
	})
	for _, id := range vkIDs {
		refreshGatewayVK(t, cfg, id)
	}
	return newClientGatewaysForTest(t, cfg).endpoint("claude-code")
}

// gatewayBearerStatus sends token through h's bearer middleware and returns the status: 200 when
// the request reached the next handler.
func gatewayBearerStatus(h *clientGatewayEndpoint, token string) int {
	ctx := bearerCtx(token)
	h.BearerMiddleware(func(c *fasthttp.RequestCtx) { c.SetStatusCode(fasthttp.StatusOK) })(ctx)
	return ctx.Response.StatusCode()
}

// revokeAtGateway posts token to h's sign-out endpoint and requires the RFC 7009 200.
func revokeAtGateway(t *testing.T, h *clientGatewayEndpoint, token string) {
	t.Helper()
	revoke := formPostCtx(url.Values{"token": {token}}.Encode())
	h.handleRevoke(revoke)
	require.Equal(t, fasthttp.StatusOK, revoke.Response.StatusCode(), string(revoke.Response.Body()))
}

// decodeJWTPayload returns the unverified claims of token.
func decodeJWTPayload(t *testing.T, token string) map[string]any {
	t.Helper()
	claims := jwt.MapClaims{}
	_, _, err := jwt.NewParser().ParseUnverified(token, claims)
	require.NoError(t, err)
	return claims
}

// signInFamily returns the grant family of the sign-in a refresh token belongs to.
func signInFamily(t *testing.T, store configstore.ConfigStore, refreshToken string) string {
	t.Helper()
	rt, err := store.GetOAuth2RefreshTokenByHash(bgCtx(), hashSHA256Hex(refreshToken))
	require.NoError(t, err)
	return rt.FamilyID
}

// activeFamilyRows counts the refresh tokens of familyID that are not revoked.
func activeFamilyRows(t *testing.T, store configstore.ConfigStore, familyID string) int64 {
	t.Helper()
	var n int64
	require.NoError(t, store.DB().Model(&configtables.TableOAuth2RefreshToken{}).Where("family_id = ? AND revoked_at IS NULL", familyID).Count(&n).Error)
	return n
}

// TestClaudeCodeGateway_SignOutEndsTheAccessToken: signing out ends the sign-in, not only its
// refresh. After a sign-out with either token of the sign-in, the access token it issued is
// refused with 401 by every gateway process sharing the store, including one that never saw the
// sign-out, and the refresh token stops working.
func TestClaudeCodeGateway_SignOutEndsTheAccessToken(t *testing.T) {
	for _, signOutWith := range []string{"refresh token", "access token"} {
		t.Run("sign-out with the "+signOutWith, func(t *testing.T) {
			h, consent, store, cfg := newClaudeCodeGateway(t, true)
			vk := seedGatewayVK(t, cfg, "vk-signout", "sk-bf-signout")
			otherNode := newSecondGatewayNode(t, store, vk.ID)
			accessToken, refreshToken := signInClaudeCodeWithVK(t, h, consent, vk.Value.GetValue())
			require.Equal(t, fasthttp.StatusOK, gatewayBearerStatus(h, accessToken), "control: the access token works before sign-out")

			token := refreshToken
			if signOutWith == "access token" {
				token = accessToken
			}
			revokeAtGateway(t, h, token)

			assert.Equal(t, fasthttp.StatusUnauthorized, gatewayBearerStatus(otherNode, accessToken), "another gateway process must refuse the access token of a signed-out sign-in")
			afterRevoke := formPostCtx(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refreshToken}}.Encode())
			h.handleToken(afterRevoke)
			assert.Equal(t, "invalid_grant", oauthErrorCode(t, afterRevoke), "the refresh token of a signed-out sign-in must stop working")
		})
	}
}

// TestClaudeCodeGateway_SignOutEndsTheAccessTokenOnTheSameNode: the process that takes the sign-out
// drops the sign-in at once, so an access token it confirmed a moment earlier is refused on the
// next request.
func TestClaudeCodeGateway_SignOutEndsTheAccessTokenOnTheSameNode(t *testing.T) {
	h, consent, _, cfg := newClaudeCodeGateway(t, true)
	vk := seedGatewayVK(t, cfg, "vk-same-node", "sk-bf-same-node")
	accessToken, refreshToken := signInClaudeCodeWithVK(t, h, consent, vk.Value.GetValue())
	require.Equal(t, fasthttp.StatusOK, gatewayBearerStatus(h, accessToken), "control: confirmed live on this node")

	revokeAtGateway(t, h, refreshToken)
	assert.Equal(t, fasthttp.StatusUnauthorized, gatewayBearerStatus(h, accessToken))
}

// TestClaudeCodeGateway_SignOutLeavesOtherSignInsAlone pins what sign-out must not touch: another
// sign-in of the same virtual key, a token the gateway does not know, and an access token minted
// without a sign-in record behind it (as tokens issued before an upgrade are) all keep working.
func TestClaudeCodeGateway_SignOutLeavesOtherSignInsAlone(t *testing.T) {
	h, consent, store, cfg := newClaudeCodeGateway(t, true)
	vk := seedGatewayVK(t, cfg, "vk-two-signins", "sk-bf-two-signins")
	otherNode := newSecondGatewayNode(t, store, vk.ID)
	firstAccess, firstRefresh := signInClaudeCodeWithVK(t, h, consent, vk.Value.GetValue())
	secondAccess, secondRefresh := signInClaudeCodeWithVK(t, h, consent, vk.Value.GetValue())

	signingKey, err := store.GetOAuth2SigningKey(bgCtx())
	require.NoError(t, err)
	priv, err := parseRSAPrivateKeyPEM(signingKey.PrivateKeyPEM)
	require.NoError(t, err)
	standalone := mintTestToken(t, priv, signingKey.KID, func(c jwt.MapClaims) {
		c["aud"] = jwt.ClaimStrings{testClaudeCodeResource}
		c["sub"] = vk.ID
	})

	revokeAtGateway(t, h, "not-a-token-this-gateway-issued")
	assert.Equal(t, fasthttp.StatusOK, gatewayBearerStatus(otherNode, firstAccess), "an unknown token's sign-out changes nothing")

	revokeAtGateway(t, h, firstRefresh)
	assert.Equal(t, fasthttp.StatusOK, gatewayBearerStatus(otherNode, secondAccess), "another sign-in of the same key keeps working")
	assert.Equal(t, fasthttp.StatusOK, gatewayBearerStatus(otherNode, standalone), "a token with no sign-in record keeps working until it expires")
	refresh := formPostCtx(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {secondRefresh}}.Encode())
	h.handleToken(refresh)
	assert.Equal(t, fasthttp.StatusOK, refresh.Response.StatusCode(), "the other sign-in still refreshes: %s", refresh.Response.Body())
}

// TestClaudeCodeGateway_SignOutWithAnExpiredAccessToken: a client signs out with the access token
// it last held, which may have expired. The token still names its sign-in, so the sign-out ends the
// grant and its refresh token is refused afterwards. An expired token issued for another client's
// resource is left alone, and so is that client's sign-in.
func TestClaudeCodeGateway_SignOutWithAnExpiredAccessToken(t *testing.T) {
	h, consent, store, cfg := newClaudeCodeGateway(t, true)
	vk := seedGatewayVK(t, cfg, "vk-expired", "sk-bf-expired")
	_, refreshToken := signInClaudeCodeWithVK(t, h, consent, vk.Value.GetValue())
	_, otherRefresh := signInClaudeCodeWithVK(t, h, consent, vk.Value.GetValue())
	signingKey, err := store.GetOAuth2SigningKey(bgCtx())
	require.NoError(t, err)
	priv, err := parseRSAPrivateKeyPEM(signingKey.PrivateKeyPEM)
	require.NoError(t, err)
	expired := func(audience, familyID string) string {
		return mintTestToken(t, priv, signingKey.KID, func(c jwt.MapClaims) {
			c["aud"] = jwt.ClaimStrings{audience}
			c["sub"] = vk.ID
			c["bf_fid"] = familyID
			c["iat"] = time.Now().Add(-2 * time.Hour).Unix()
			c["nbf"] = time.Now().Add(-2 * time.Hour).Unix()
			c["exp"] = time.Now().Add(-time.Hour).Unix()
		})
	}
	ownExpired := expired(testClaudeCodeResource, signInFamily(t, store, refreshToken))
	require.Equal(t, fasthttp.StatusUnauthorized, gatewayBearerStatus(h, ownExpired), "control: the expired token authorizes nothing")

	revokeAtGateway(t, h, expired("https://other.example.com/mcp", signInFamily(t, store, otherRefresh)))
	refresh := formPostCtx(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {otherRefresh}}.Encode())
	h.handleToken(refresh)
	assert.Equal(t, fasthttp.StatusOK, refresh.Response.StatusCode(), "another client's token signs nothing out: %s", refresh.Response.Body())

	revokeAtGateway(t, h, ownExpired)
	afterRevoke := formPostCtx(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refreshToken}}.Encode())
	h.handleToken(afterRevoke)
	assert.Equal(t, "invalid_grant", oauthErrorCode(t, afterRevoke), "the expired access token ended its sign-in")
}

// TestSignAccessTokenRefusesTheFamilyClaim: bf_fid names the sign-in a token belongs to and only the
// server sets it, so an extension grant cannot pass it as an extra claim.
func TestSignAccessTokenRefusesTheFamilyClaim(t *testing.T) {
	h, _, _, cfg := newClaudeCodeGateway(t, true)
	vk := seedGatewayVK(t, cfg, "vk-reserved", "sk-bf-reserved")
	_, err := h.issuance.SignAccessToken(initCtx(&fasthttp.Request{}), AccessTokenSpec{
		Mode: string(schemas.MCPAuthModeVK), Subject: vk.ID, Scope: "mcp", Audience: []string{testClaudeCodeResource},
		ExtraClaims: map[string]any{"bf_fid": "family-of-another-sign-in"},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "bf_fid is reserved")
}

// TestClaudeCodeGateway_AccessTokenNamesItsSignIn pins the grant family claim: an access token from
// a sign-in carries bf_fid equal to its refresh token's family.
func TestClaudeCodeGateway_AccessTokenNamesItsSignIn(t *testing.T) {
	h, consent, store, cfg := newClaudeCodeGateway(t, true)
	vk := seedGatewayVK(t, cfg, "vk-claim", "sk-bf-claim")
	accessToken, refreshToken := signInClaudeCodeWithVK(t, h, consent, vk.Value.GetValue())
	assert.Equal(t, signInFamily(t, store, refreshToken), decodeJWTPayload(t, accessToken)["bf_fid"])
}

// TestClaudeCodeGateway_ExtensionGrantTokenHasNoSignIn pins that a token signed outside a sign-in
// (an extension grant's) carries no family, so it keeps working until it expires, whatever sign-in
// ends meanwhile.
func TestClaudeCodeGateway_ExtensionGrantTokenHasNoSignIn(t *testing.T) {
	h, consent, _, cfg := newClaudeCodeGateway(t, true)
	vk := seedGatewayVK(t, cfg, "vk-extension", "sk-bf-extension")
	_, refreshToken := signInClaudeCodeWithVK(t, h, consent, vk.Value.GetValue())
	extensionToken, err := h.issuance.signAccessToken(initCtx(&fasthttp.Request{}), AccessTokenSpec{
		Mode: string(schemas.MCPAuthModeVK), Subject: vk.ID, Scope: "mcp", Audience: []string{testClaudeCodeResource},
		ExtraClaims: map[string]any{"ext": "value"},
	})
	require.NoError(t, err)
	assert.NotContains(t, decodeJWTPayload(t, extensionToken), "bf_fid")

	revokeAtGateway(t, h, refreshToken)
	assert.Equal(t, fasthttp.StatusOK, gatewayBearerStatus(h, extensionToken))
}

// TestClaudeCodeGateway_StoreWithoutTheFamilyCheck pins that a store which cannot say whether a
// sign-in is live keeps the access tokens of a signed-out sign-in working until they expire.
func TestClaudeCodeGateway_StoreWithoutTheFamilyCheck(t *testing.T) {
	h, consent, store, cfg := newClaudeCodeGateway(t, true)
	vk := seedGatewayVK(t, cfg, "vk-no-check", "sk-bf-no-check")
	accessToken, refreshToken := signInClaudeCodeWithVK(t, h, consent, vk.Value.GetValue())
	revokeAtGateway(t, h, refreshToken)

	otherNode := newSecondGatewayNode(t, plainConsentStore{ConfigStore: store}, vk.ID)
	assert.Equal(t, fasthttp.StatusOK, gatewayBearerStatus(otherNode, accessToken))
}

// TestClaudeCodeGateway_SignOutRacingKeyRotationAndReplay runs a key rotation, a sign-out and a
// refresh-token replay of the same sign-in at once. Each finishes without error or deadlock, and
// the sign-in ends: every refresh token of its family is revoked and the access token is refused
// by another gateway process.
func TestClaudeCodeGateway_SignOutRacingKeyRotationAndReplay(t *testing.T) {
	h, consent, store, cfg := newClaudeCodeGateway(t, true)
	vk := seedGatewayVK(t, cfg, "vk-race", "sk-bf-race")
	_, firstRefresh := signInClaudeCodeWithVK(t, h, consent, vk.Value.GetValue())
	refresh := formPostCtx(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {firstRefresh}}.Encode())
	h.handleToken(refresh)
	require.Equal(t, fasthttp.StatusOK, refresh.Response.StatusCode(), string(refresh.Response.Body()))
	accessToken := jsonBody(t, refresh)["access_token"].(string)
	family := signInFamily(t, store, jsonBody(t, refresh)["refresh_token"].(string))
	rotator, err := NewVirtualKeyRotator(store, pricingOverrideTestGovernanceManager{}, cfg.LiveStore)
	require.NoError(t, err)
	otherNode := newSecondGatewayNode(t, store, vk.ID)

	var wg sync.WaitGroup
	var rotateErr error
	signOut := formPostCtx(url.Values{"token": {accessToken}}.Encode())
	replay := formPostCtx(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {firstRefresh}}.Encode())
	wg.Add(3)
	go func() { defer wg.Done(); _, rotateErr = rotator.RotateVirtualKey(bgCtx(), vk.ID) }()
	go func() { defer wg.Done(); h.handleRevoke(signOut) }()
	go func() { defer wg.Done(); h.handleToken(replay) }()
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("rotation, sign-out and replay did not all finish")
	}

	require.NoError(t, rotateErr)
	assert.Equal(t, fasthttp.StatusOK, signOut.Response.StatusCode(), string(signOut.Response.Body()))
	assert.Equal(t, "invalid_grant", oauthErrorCode(t, replay))
	assert.Zero(t, activeFamilyRows(t, store, family), "every refresh token of the sign-in is revoked")
	refreshGatewayVK(t, otherNode.store, vk.ID)
	assert.Equal(t, fasthttp.StatusUnauthorized, gatewayBearerStatus(otherNode, accessToken))
}

// familyRevokeFailingStore fails the family revocation of a sign-out, over a real store.
type familyRevokeFailingStore struct {
	configstore.ConfigStore
}

// RevokeOAuth2RefreshTokensByFamilyID always fails.
func (familyRevokeFailingStore) RevokeOAuth2RefreshTokensByFamilyID(context.Context, string) (int64, error) {
	return 0, errors.New("store unavailable")
}

// familyReadStore answers the grant family read with active, over a real store.
type familyReadStore struct {
	configstore.ConfigStore
	active func(ctx context.Context, familyID string) (bool, error)
}

// OAuth2RefreshTokenFamilyActive answers with s.active.
func (s familyReadStore) OAuth2RefreshTokenFamilyActive(ctx context.Context, familyID string) (bool, error) {
	return s.active(ctx, familyID)
}

// TestClaudeCodeGateway_SignOutAsksTheManagerToDropTheSignIn pins the handler and manager split: a
// sign-out with either token asks the manager to drop the sign-in's grant family once, also when the
// revocation fails (503), and a token that names no sign-in asks nothing.
func TestClaudeCodeGateway_SignOutAsksTheManagerToDropTheSignIn(t *testing.T) {
	h, consent, store, cfg := newClaudeCodeGateway(t, true)
	manager := h.manager.(*gatewayManager)
	vk := seedGatewayVK(t, cfg, "vk-manager", "sk-bf-manager")
	firstAccess, firstRefresh := signInClaudeCodeWithVK(t, h, consent, vk.Value.GetValue())
	_, secondRefresh := signInClaudeCodeWithVK(t, h, consent, vk.Value.GetValue())
	_, thirdRefresh := signInClaudeCodeWithVK(t, h, consent, vk.Value.GetValue())
	first, second, third := signInFamily(t, store, firstRefresh), signInFamily(t, store, secondRefresh), signInFamily(t, store, thirdRefresh)

	revokeAtGateway(t, h, "not-a-token-this-gateway-issued")
	assert.Empty(t, manager.evictions())
	revokeAtGateway(t, h, firstAccess)
	revokeAtGateway(t, h, secondRefresh)
	assert.Equal(t, []string{first, second}, manager.evictions())

	cfg.ConfigStore = familyRevokeFailingStore{ConfigStore: store}
	failed := formPostCtx(url.Values{"token": {thirdRefresh}}.Encode())
	h.handleRevoke(failed)
	assert.Equal(t, fasthttp.StatusServiceUnavailable, failed.Response.StatusCode())
	assert.Equal(t, []string{first, second, third}, manager.evictions(), "the eviction runs when the revocation fails")
}

// TestClaudeCodeGateway_StoreDownForASignInCheck: a sign-in confirmed a moment ago is answered from
// memory without the store; once its confirmation is gone (expired, or dropped) and the store cannot
// answer, the gateway answers 503, never 200 or 401.
func TestClaudeCodeGateway_StoreDownForASignInCheck(t *testing.T) {
	h, consent, store, cfg := newClaudeCodeGateway(t, true)
	vk := seedGatewayVK(t, cfg, "vk-store-down", "sk-bf-store-down")
	accessToken, refreshToken := signInClaudeCodeWithVK(t, h, consent, vk.Value.GetValue())
	require.Equal(t, fasthttp.StatusOK, gatewayBearerStatus(h, accessToken))

	var reads atomic.Int32
	cfg.ConfigStore = familyReadStore{ConfigStore: store, active: func(context.Context, string) (bool, error) {
		reads.Add(1)
		return false, errors.New("store unavailable")
	}}
	assert.Equal(t, fasthttp.StatusOK, gatewayBearerStatus(h, accessToken), "a fresh confirmation needs no store read")
	assert.Zero(t, reads.Load())

	cfg.EvictGatewaySignIn(signInFamily(t, store, refreshToken))
	assert.Equal(t, fasthttp.StatusServiceUnavailable, gatewayBearerStatus(h, accessToken))
	assert.Equal(t, int32(1), reads.Load())
}
