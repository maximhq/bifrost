package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configtables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib/libtest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

// fakeResolver is a configurable OAuth2IdentityResolver for consent tests.
type fakeResolver struct {
	userModeAvailable bool
	userID            string
	name              string
	resolveErr        error
	vkBoundUserID     string
	vkBindErr         error
	userInactive      bool // when true, IsUserActive reports the user as gone
	userActiveErr     error
}

func (f *fakeResolver) IsUserModeAvailable() bool { return f.userModeAvailable }
func (f *fakeResolver) ResolveUserIdentity(_ *fasthttp.RequestCtx) (string, string, error) {
	return f.userID, f.name, f.resolveErr
}
func (f *fakeResolver) ResolveVKUserUpgrade(_ context.Context, _ string) (string, error) {
	return f.vkBoundUserID, f.vkBindErr
}
func (f *fakeResolver) IsUserActive(_ context.Context, _ string) (bool, error) {
	return !f.userInactive, f.userActiveErr
}

func newConsentStore() *mockOAuth2Store {
	return &mockOAuth2Store{
		vksByValue: map[string]*configtables.TableVirtualKey{},
		clients: map[string]*configtables.TableOAuth2Client{
			"client-1": {ClientID: "client-1", ClientName: "Test Client"},
		},
		authReqs: map[string]*configtables.TableOAuth2AuthorizeRequest{},
	}
}

func seedPendingFlow(store *mockOAuth2Store, id string, expires time.Time) {
	store.authReqs[id] = &configtables.TableOAuth2AuthorizeRequest{
		ID:          id,
		ClientID:    "client-1",
		RedirectURI: "http://127.0.0.1/cb",
		State:       "st",
		Status:      configtables.OAuth2AuthorizeRequestStatusPending,
		ExpiresAt:   expires,
	}
}

func newConsentHandler(t testing.TB, store *mockOAuth2Store, resolver OAuth2IdentityResolver, enforceAuth bool) *OAuth2ConsentHandler {
	t.Helper()
	SetLogger(&mockLogger{})
	cfg := newTestOAuth2Config(t, store, configtables.MCPServerAuthModeBoth, enforceAuth)
	h, err := NewOAuth2ConsentHandler(cfg, nil, resolver)
	require.NoError(t, err)
	return h
}

func consentCtx(flowID, body string) *fasthttp.RequestCtx {
	ctx := &fasthttp.RequestCtx{}
	ctx.SetUserValue("id", flowID)
	if body != "" {
		ctx.Request.SetBody([]byte(body))
	}
	return ctx
}

func TestConsentFlowDetail(t *testing.T) {
	t.Run("pending flow returns client and modes", func(t *testing.T) {
		store := newConsentStore()
		seedPendingFlow(store, "flow-1", time.Now().Add(time.Minute))
		h := newConsentHandler(t, store, nil, false)
		ctx := consentCtx("flow-1", "")
		h.flowDetail(ctx)
		require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode())
		var destination map[string]any
		require.NoError(t, json.Unmarshal(ctx.Response.Body(), &destination))
		require.Equal(t, "http://127.0.0.1/cb", destination["redirect_uri"])

		var resp consentFlowDetailResponse
		require.NoError(t, json.Unmarshal(ctx.Response.Body(), &resp))
		assert.Equal(t, "Test Client", resp.ClientName)
		// A bare context carries no authenticated identity, so session is not offered.
		assert.Equal(t, []consentFlowMode{consentFlowModeVK}, resp.AvailableModes)
	})

	// CIMD clients expose their document host; loopback-only redirects are flagged.
	t.Run("client metadata document client shows where it is published", func(t *testing.T) {
		store := newConsentStore()
		host := newMetadataHost(t)
		clientID := host.document("/client.json", map[string]any{"client_name": "Claude"}, nil)
		seedPendingFlow(store, "flow-cimd", time.Now().Add(time.Minute))
		store.authReqs["flow-cimd"].ClientID = clientID
		store.authReqs["flow-cimd"].RedirectURI = "http://127.0.0.1:3000/callback"
		h := newConsentHandler(t, store, nil, false)
		h.clientMetadata = newOAuth2ClientMetadataResolver(host.server.Client())

		// The document fetch uses ctx as its context.
		var req fasthttp.Request
		ctx := initCtx(&req)
		ctx.SetUserValue("id", "flow-cimd")
		h.flowDetail(ctx)
		require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))
		var resp consentFlowDetailResponse
		require.NoError(t, json.Unmarshal(ctx.Response.Body(), &resp))
		assert.Equal(t, "Claude", resp.ClientName)
		assert.Equal(t, "127.0.0.1", resp.ClientHost)
		assert.Equal(t, "127.0.0.1", resp.RedirectHost)
		assert.True(t, resp.LocalhostOnly)
	})

	// A flow started before /mcp was capped below 2025-11-25 cannot finish with a metadata document.
	t.Run("capped server refuses a metadata document flow started before the cap", func(t *testing.T) {
		store := newConsentStore()
		seedPendingFlow(store, "flow-cimd", time.Now().Add(time.Minute))
		store.authReqs["flow-cimd"].ClientID = "https://client.example.com/oauth/client.json"
		seedPendingFlow(store, "flow-dcr", time.Now().Add(time.Minute))
		h := newConsentHandler(t, store, nil, false)
		libtest.SaveClientSettings(t, h.store, func(s *configstore.ClientConfig) { s.MCPServerMaxProtocolVersion = schemas.MCPProtocolVersion20250618 })

		detail := consentCtx("flow-cimd", "")
		h.flowDetail(detail)
		assert.Equal(t, fasthttp.StatusBadRequest, detail.Response.StatusCode())
		assert.Contains(t, string(detail.Response.Body()), "no longer accepted")

		// A submission that would otherwise mint a code: an active virtual key in the field the handler reads.
		store.vksByValue["sk-bf-active"] = &configtables.TableVirtualKey{ID: "vk-row-1", Value: *schemas.NewSecretVar("sk-bf-active"), IsActive: new(true)}
		submit := consentCtx("flow-cimd", `{"mode":"vk","value":"sk-bf-active"}`)
		h.flowSubmit(submit)
		assert.Equal(t, fasthttp.StatusBadRequest, submit.Response.StatusCode())
		assert.Contains(t, string(submit.Response.Body()), "no longer accepted")
		assert.Equal(t, configtables.OAuth2AuthorizeRequestStatusPending, store.authReqs["flow-cimd"].Status, "no code is minted")

		// The same submission mints a code once the cap is lifted.
		libtest.SaveClientSettings(t, h.store, func(s *configstore.ClientConfig) { s.MCPServerMaxProtocolVersion = schemas.MCPMaxProtocolVersionAuto })
		submit = consentCtx("flow-cimd", `{"mode":"vk","value":"sk-bf-active"}`)
		h.flowSubmit(submit)
		require.Equal(t, fasthttp.StatusOK, submit.Response.StatusCode(), string(submit.Response.Body()))
		assert.Equal(t, configtables.OAuth2AuthorizeRequestStatusConsented, store.authReqs["flow-cimd"].Status)
		libtest.SaveClientSettings(t, h.store, func(s *configstore.ClientConfig) { s.MCPServerMaxProtocolVersion = schemas.MCPProtocolVersion20250618 })

		registered := consentCtx("flow-dcr", "")
		h.flowDetail(registered)
		assert.Equal(t, fasthttp.StatusOK, registered.Response.StatusCode(), "a registered client is unaffected: %s", registered.Response.Body())
	})

	t.Run("registered client has no published host", func(t *testing.T) {
		store := newConsentStore()
		seedPendingFlow(store, "flow-dcr", time.Now().Add(time.Minute))
		h := newConsentHandler(t, store, nil, false)
		ctx := consentCtx("flow-dcr", "")
		h.flowDetail(ctx)
		var resp consentFlowDetailResponse
		require.NoError(t, json.Unmarshal(ctx.Response.Body(), &resp))
		assert.Empty(t, resp.ClientHost)
		assert.Equal(t, "127.0.0.1", resp.RedirectHost)
	})

	t.Run("missing flow returns 404", func(t *testing.T) {
		h := newConsentHandler(t, newConsentStore(), nil, false)
		ctx := consentCtx("nope", "")
		h.flowDetail(ctx)
		assert.Equal(t, fasthttp.StatusNotFound, ctx.Response.StatusCode())
	})

	t.Run("empty flow id returns 400", func(t *testing.T) {
		h := newConsentHandler(t, newConsentStore(), nil, false)
		ctx := consentCtx("", "")
		h.flowDetail(ctx)
		assert.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode())
	})

	t.Run("expired flow returns 410", func(t *testing.T) {
		store := newConsentStore()
		seedPendingFlow(store, "flow-1", time.Now().Add(-time.Minute))
		h := newConsentHandler(t, store, nil, false)
		ctx := consentCtx("flow-1", "")
		h.flowDetail(ctx)
		assert.Equal(t, fasthttp.StatusGone, ctx.Response.StatusCode())
	})

	t.Run("already-consented flow returns 410", func(t *testing.T) {
		store := newConsentStore()
		seedPendingFlow(store, "flow-1", time.Now().Add(time.Minute))
		store.authReqs["flow-1"].Status = configtables.OAuth2AuthorizeRequestStatusConsented
		h := newConsentHandler(t, store, nil, false)
		ctx := consentCtx("flow-1", "")
		h.flowDetail(ctx)
		assert.Equal(t, fasthttp.StatusGone, ctx.Response.StatusCode())
	})
}

func TestConsentAvailableModes(t *testing.T) {
	cases := []struct {
		name        string
		resolver    OAuth2IdentityResolver
		enforceAuth bool
		disableVK   bool
		want        []consentFlowMode
	}{
		{"vk and session when auth not enforced", nil, false, false, []consentFlowMode{consentFlowModeVK, consentFlowModeSession}},
		{"vk only when auth enforced", nil, true, false, []consentFlowMode{consentFlowModeVK}},
		{"adds user when resolver offers it", &fakeResolver{userModeAvailable: true}, false, false, []consentFlowMode{consentFlowModeVK, consentFlowModeSession, consentFlowModeUser}},
		// DisableVKIdentity drops vk, but only when user mode is available so the
		// flow always keeps a usable identity path.
		{"disable vk drops vk when user mode available", &fakeResolver{userModeAvailable: true}, false, true, []consentFlowMode{consentFlowModeSession, consentFlowModeUser}},
		{"disable vk leaves user-only when auth enforced", &fakeResolver{userModeAvailable: true}, true, true, []consentFlowMode{consentFlowModeUser}},
		{"disable vk ignored without user mode", nil, false, true, []consentFlowMode{consentFlowModeVK, consentFlowModeSession}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newConsentHandler(t, newConsentStore(), tc.resolver, tc.enforceAuth)
			libtest.SaveClientSettings(t, h.store, func(s *configstore.ClientConfig) { s.OAuth2ServerConfig.DisableVKIdentity = tc.disableVK })
			// Session is only offered to an authenticated consenter, so the table
			// runs as a signed-in dashboard user; anonymous callers are covered by
			// TestConsentSessionModeRequiresIdentity.
			assert.Equal(t, tc.want, h.availableModes(signedInConsentCtx("flow-1", "")))
		})
	}
}

func TestConsentFlowSubmit_VK(t *testing.T) {
	activeVK := &configtables.TableVirtualKey{ID: "vk-row-1", Value: *schemas.NewSecretVar("sk-bf-active"), IsActive: new(true)}
	inactiveVK := &configtables.TableVirtualKey{ID: "vk-row-2", Value: *schemas.NewSecretVar("sk-bf-inactive"), IsActive: new(false)}

	t.Run("active VK mints a code", func(t *testing.T) {
		store := newConsentStore()
		store.vksByValue["sk-bf-active"] = activeVK
		seedPendingFlow(store, "flow-1", time.Now().Add(time.Minute))
		h := newConsentHandler(t, store, nil, false)
		ctx := consentCtx("flow-1", `{"mode":"vk","value":"sk-bf-active"}`)
		h.flowSubmit(ctx)
		require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))

		var resp consentFlowSubmitResponse
		require.NoError(t, json.Unmarshal(ctx.Response.Body(), &resp))
		assert.Contains(t, resp.RedirectURL, "code=")
		assert.Contains(t, resp.RedirectURL, "state=st")
		// The flow is now consented and bound to the VK row id.
		assert.Equal(t, "vk", store.authReqs["flow-1"].BfMode)
		assert.Equal(t, "vk-row-1", store.authReqs["flow-1"].BfSub)
	})

	t.Run("iss stays the issuer when browser_base_url is set", func(t *testing.T) {
		store := newConsentStore()
		store.vksByValue["sk-bf-active"] = activeVK
		seedPendingFlow(store, "flow-1", time.Now().Add(time.Minute))
		h := newConsentHandler(t, store, nil, false)
		libtest.SaveClientSettings(t, h.store, func(s *configstore.ClientConfig) {
			s.OAuth2ServerConfig.BrowserBaseURL = schemas.NewSecretVar(testBrowserBase)
		})
		ctx := consentCtx("flow-1", `{"mode":"vk","value":"sk-bf-active"}`)
		h.flowSubmit(ctx)
		require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))

		var resp consentFlowSubmitResponse
		require.NoError(t, json.Unmarshal(ctx.Response.Body(), &resp))
		redirect, err := url.Parse(resp.RedirectURL)
		require.NoError(t, err)
		assert.Equal(t, testIssuer, redirect.Query().Get("iss"))
	})

	t.Run("iss is the grant's issuer, not the consent page's host", func(t *testing.T) {
		store := newConsentStore()
		store.vksByValue["sk-bf-active"] = activeVK
		seedPendingFlow(store, "flow-1", time.Now().Add(time.Minute))
		store.authReqs["flow-1"].Resource = testTunnelIssuer + "/mcp"
		h := newConsentHandler(t, store, nil, false)
		withTunnelIssuer(t, h.store)
		ctx := consentCtx("flow-1", `{"mode":"vk","value":"sk-bf-active"}`)
		ctx.Request.Header.SetHost("bifrost.test")
		h.flowSubmit(ctx)
		require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))

		var resp consentFlowSubmitResponse
		require.NoError(t, json.Unmarshal(ctx.Response.Body(), &resp))
		redirect, err := url.Parse(resp.RedirectURL)
		require.NoError(t, err)
		assert.Equal(t, testTunnelIssuer, redirect.Query().Get("iss"))
	})

	t.Run("inactive VK is rejected", func(t *testing.T) {
		store := newConsentStore()
		store.vksByValue[inactiveVK.Value.GetValue()] = inactiveVK
		seedPendingFlow(store, "flow-1", time.Now().Add(time.Minute))
		h := newConsentHandler(t, store, nil, false)
		ctx := consentCtx("flow-1", `{"mode":"vk","value":"sk-bf-inactive"}`)
		h.flowSubmit(ctx)
		assert.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode())
	})

	t.Run("an expired VK is rejected though still active", func(t *testing.T) {
		past := time.Now().UTC().Add(-time.Second)
		expiredVK := &configtables.TableVirtualKey{ID: "vk-row-4", Value: *schemas.NewSecretVar("sk-bf-expired"), IsActive: new(true), ExpiresAt: &past}
		store := newConsentStore()
		store.vksByValue["sk-bf-expired"] = expiredVK
		seedPendingFlow(store, "flow-1", time.Now().Add(time.Minute))
		h := newConsentHandler(t, store, nil, false)
		ctx := consentCtx("flow-1", `{"mode":"vk","value":"sk-bf-expired"}`)
		h.flowSubmit(ctx)
		assert.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode(), string(ctx.Response.Body()))
		assert.Contains(t, string(ctx.Response.Body()), "virtual key has expired")
		assert.NotEqual(t, configtables.OAuth2AuthorizeRequestStatusConsented, store.authReqs["flow-1"].Status, "no grant may be minted for an expired key")
	})

	t.Run("unknown VK is rejected", func(t *testing.T) {
		store := newConsentStore()
		seedPendingFlow(store, "flow-1", time.Now().Add(time.Minute))
		h := newConsentHandler(t, store, nil, false)
		ctx := consentCtx("flow-1", `{"mode":"vk","value":"sk-bf-missing"}`)
		h.flowSubmit(ctx)
		assert.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode())
	})

	t.Run("empty VK value is rejected", func(t *testing.T) {
		store := newConsentStore()
		seedPendingFlow(store, "flow-1", time.Now().Add(time.Minute))
		h := newConsentHandler(t, store, nil, false)
		ctx := consentCtx("flow-1", `{"mode":"vk","value":""}`)
		h.flowSubmit(ctx)
		assert.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode())
	})

	t.Run("a rotated key's previous value cannot consent during the cooldown", func(t *testing.T) {
		// During the rotation cooldown the store still resolves the retired value to the key, so
		// direct calls keep working. Consent mints a new long-lived grant, so it needs the
		// current value: the retired one is refused, the current one is accepted.
		rotatedVK := &configtables.TableVirtualKey{ID: "vk-row-3", Value: *schemas.NewSecretVar("sk-bf-current"), PreviousValue: *schemas.NewSecretVar("sk-bf-retired"), IsActive: new(true)}
		store := newConsentStore()
		store.vksByValue["sk-bf-current"] = rotatedVK
		store.vksByValue["sk-bf-retired"] = rotatedVK
		seedPendingFlow(store, "flow-1", time.Now().Add(time.Minute))
		seedPendingFlow(store, "flow-2", time.Now().Add(time.Minute))
		h := newConsentHandler(t, store, nil, false)

		retired := consentCtx("flow-1", `{"mode":"vk","value":"sk-bf-retired"}`)
		h.flowSubmit(retired)
		assert.Equal(t, fasthttp.StatusBadRequest, retired.Response.StatusCode(), string(retired.Response.Body()))
		assert.NotEqual(t, configtables.OAuth2AuthorizeRequestStatusConsented, store.authReqs["flow-1"].Status, "no grant may be minted from a retired value")

		current := consentCtx("flow-2", `{"mode":"vk","value":"sk-bf-current"}`)
		h.flowSubmit(current)
		require.Equal(t, fasthttp.StatusOK, current.Response.StatusCode(), string(current.Response.Body()))
		assert.Equal(t, "vk-row-3", store.authReqs["flow-2"].BfSub)
	})

	t.Run("double submit returns 410 on the second attempt", func(t *testing.T) {
		store := newConsentStore()
		store.vksByValue[activeVK.Value.GetValue()] = activeVK
		seedPendingFlow(store, "flow-1", time.Now().Add(time.Minute))
		h := newConsentHandler(t, store, nil, false)

		first := consentCtx("flow-1", `{"mode":"vk","value":"sk-bf-active"}`)
		h.flowSubmit(first)
		require.Equal(t, fasthttp.StatusOK, first.Response.StatusCode())

		second := consentCtx("flow-1", `{"mode":"vk","value":"sk-bf-active"}`)
		h.flowSubmit(second)
		assert.Equal(t, fasthttp.StatusGone, second.Response.StatusCode())
	})
}

func TestConsentFlowSubmit_Session(t *testing.T) {
	t.Run("session mode mints a server-side token when auth not enforced", func(t *testing.T) {
		store := newConsentStore()
		seedPendingFlow(store, "flow-1", time.Now().Add(time.Minute))
		h := newConsentHandler(t, store, nil, false)
		ctx := signedInConsentCtx("flow-1", `{"mode":"session"}`)
		h.flowSubmit(ctx)
		require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))
		assert.Equal(t, "session", store.authReqs["flow-1"].BfMode)
		assert.NotEmpty(t, store.authReqs["flow-1"].BfSub) // server-minted, not client-asserted
	})

	t.Run("session mode is unavailable when auth is enforced", func(t *testing.T) {
		store := newConsentStore()
		seedPendingFlow(store, "flow-1", time.Now().Add(time.Minute))
		h := newConsentHandler(t, store, nil, true)
		ctx := signedInConsentCtx("flow-1", `{"mode":"session"}`)
		h.flowSubmit(ctx)
		assert.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode())
		assert.Contains(t, string(ctx.Response.Body()), "not available")
	})
}

// testDeviceUserCode is the code a test device sign-in was started with.
const testDeviceUserCode = "ABCD-EFGH"

func testDeviceUserCodeHash() string {
	return hashSHA256Hex(normalizeGatewayUserCode(testDeviceUserCode))
}

// TestConsentFlowSubmit_DeviceFlowNeedsUserCode pins that the consent link alone cannot approve
// a device sign-in: the code from the terminal must come with it, so a link sent on to someone
// else is useless. Denying needs no code.
func TestConsentFlowSubmit_DeviceFlowNeedsUserCode(t *testing.T) {
	seed := func() (*mockOAuth2Store, *OAuth2ConsentHandler) {
		store := newConsentStore()
		store.vksByValue["sk-bf-active"] = &configtables.TableVirtualKey{ID: "vk-row-1", Value: *schemas.NewSecretVar("sk-bf-active"), IsActive: new(true)}
		deviceHash := "device-hash"
		store.authReqs["flow-device"] = &configtables.TableOAuth2AuthorizeRequest{
			ID: "flow-device", ClientID: claudeCodeClientID, Status: configtables.OAuth2AuthorizeRequestStatusPending,
			DeviceCodeHash: &deviceHash, UserCodeHash: new(testDeviceUserCodeHash()), ExpiresAt: time.Now().Add(time.Minute),
		}
		return store, newConsentHandler(t, store, nil, false)
	}
	for name, body := range map[string]string{
		"no code":    `{"mode":"vk","value":"sk-bf-active"}`,
		"wrong code": `{"mode":"vk","value":"sk-bf-active","user_code":"WXYZ-WXYZ"}`,
	} {
		store, h := seed()
		ctx := consentCtx("flow-device", body)
		h.flowSubmit(ctx)
		assert.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode(), name)
		assert.Contains(t, string(ctx.Response.Body()), "enter the code shown in your terminal", name)
		assert.Equal(t, configtables.OAuth2AuthorizeRequestStatusPending, store.authReqs["flow-device"].Status, name)
	}

	store, h := seed()
	ctx := consentCtx("flow-device", `{"mode":"vk","value":"sk-bf-active","user_code":"abcdefgh"}`)
	h.flowSubmit(ctx)
	require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), "the code is matched however it is typed: "+string(ctx.Response.Body()))
	assert.Equal(t, configtables.OAuth2AuthorizeRequestStatusConsented, store.authReqs["flow-device"].Status)

	store, h = seed()
	deny := consentCtx("flow-device", `{"deny":true}`)
	h.flowSubmit(deny)
	require.Equal(t, fasthttp.StatusOK, deny.Response.StatusCode(), string(deny.Response.Body()))
	assert.Equal(t, configtables.OAuth2AuthorizeRequestStatusRevoked, store.authReqs["flow-device"].Status)
}

// TestConsentFlowSubmit_DeviceFlow pins the device-grant branch used by the
// Claude Code gateway: consent completes the row without minting an
// authorization code, and sends the browser to the device-approved page.
func TestConsentFlowSubmit_DeviceFlow(t *testing.T) {
	store := newConsentStore()
	store.vksByValue["sk-bf-active"] = &configtables.TableVirtualKey{ID: "vk-row-1", Value: *schemas.NewSecretVar("sk-bf-active"), IsActive: new(true)}
	deviceHash := "device-hash"
	store.authReqs["flow-device"] = &configtables.TableOAuth2AuthorizeRequest{
		ID:             "flow-device",
		ClientID:       claudeCodeClientID,
		Status:         configtables.OAuth2AuthorizeRequestStatusPending,
		DeviceCodeHash: &deviceHash, UserCodeHash: new(testDeviceUserCodeHash()),
		ExpiresAt: time.Now().Add(time.Minute),
	}
	h := newConsentHandler(t, store, nil, false)

	// The consent page names the built-in client even if its registration was swept.
	detail := consentCtx("flow-device", "")
	h.flowDetail(detail)
	require.Equal(t, fasthttp.StatusOK, detail.Response.StatusCode(), string(detail.Response.Body()))
	var flow consentFlowDetailResponse
	require.NoError(t, json.Unmarshal(detail.Response.Body(), &flow))
	assert.Equal(t, "Claude Code", flow.ClientName)

	ctx := consentCtx("flow-device", `{"mode":"vk","value":"sk-bf-active","user_code":"`+testDeviceUserCode+`"}`)
	h.flowSubmit(ctx)
	require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))
	var resp consentFlowSubmitResponse
	require.NoError(t, json.Unmarshal(ctx.Response.Body(), &resp))
	assert.Equal(t, testIssuer+"/oauth/device?approved=1", resp.RedirectURL)
	assert.NotContains(t, resp.RedirectURL, "code=")

	got := store.authReqs["flow-device"]
	assert.Equal(t, configtables.OAuth2AuthorizeRequestStatusConsented, got.Status)
	assert.Nil(t, got.CodeHash, "a device grant carries no authorization code")
	assert.Equal(t, "vk", got.BfMode)
	assert.Equal(t, "vk-row-1", got.BfSub)
}

// accessCheckingResolver is a fakeResolver that also answers whether a user holds any access,
// as the enterprise resolver does.
type accessCheckingResolver struct {
	fakeResolver
	hasAccess bool
	accessErr error
}

func (r *accessCheckingResolver) UserHasAccess(context.Context, string) (bool, error) {
	return r.hasAccess, r.accessErr
}

// TestConsentFlowSubmit_DeviceFlowUserWithoutAccess pins the client gateway sign-in check:
// a user with no access is refused at consent, with a message saying what to do, instead of
// being issued a session whose every request governance would refuse. Authorization-code
// flows (/mcp) and resolvers that cannot answer keep today's behaviour.
func TestConsentFlowSubmit_DeviceFlowUserWithoutAccess(t *testing.T) {
	seedDevice := func(store *mockOAuth2Store) {
		deviceHash := "device-hash"
		store.authReqs["flow-device"] = &configtables.TableOAuth2AuthorizeRequest{
			ID:             "flow-device",
			ClientID:       claudeCodeClientID,
			Status:         configtables.OAuth2AuthorizeRequestStatusPending,
			DeviceCodeHash: &deviceHash, UserCodeHash: new(testDeviceUserCodeHash()),
			ExpiresAt: time.Now().Add(time.Minute),
		}
	}
	signedIn := fakeResolver{userModeAvailable: true, userID: "user-1", name: "Alice"}

	t.Run("no access is refused with guidance and the sign-in stays pending", func(t *testing.T) {
		store := newConsentStore()
		seedDevice(store)
		h := newConsentHandler(t, store, &accessCheckingResolver{fakeResolver: signedIn, hasAccess: false}, false)
		ctx := consentCtx("flow-device", `{"mode":"user","user_code":"`+testDeviceUserCode+`"}`)
		h.flowSubmit(ctx)
		assert.Equal(t, fasthttp.StatusForbidden, ctx.Response.StatusCode(), string(ctx.Response.Body()))
		assert.Contains(t, string(ctx.Response.Body()), "access profile")
		assert.Equal(t, configtables.OAuth2AuthorizeRequestStatusPending, store.authReqs["flow-device"].Status)
	})

	t.Run("access lookup failure is retriable", func(t *testing.T) {
		store := newConsentStore()
		seedDevice(store)
		h := newConsentHandler(t, store, &accessCheckingResolver{fakeResolver: signedIn, accessErr: errors.New("store unavailable")}, false)
		ctx := consentCtx("flow-device", `{"mode":"user","user_code":"`+testDeviceUserCode+`"}`)
		h.flowSubmit(ctx)
		assert.Equal(t, fasthttp.StatusServiceUnavailable, ctx.Response.StatusCode(), string(ctx.Response.Body()))
		assert.Equal(t, configtables.OAuth2AuthorizeRequestStatusPending, store.authReqs["flow-device"].Status)
	})

	t.Run("a user with access signs in", func(t *testing.T) {
		store := newConsentStore()
		seedDevice(store)
		h := newConsentHandler(t, store, &accessCheckingResolver{fakeResolver: signedIn, hasAccess: true}, false)
		ctx := consentCtx("flow-device", `{"mode":"user","user_code":"`+testDeviceUserCode+`"}`)
		h.flowSubmit(ctx)
		require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))
		assert.Equal(t, "user", store.authReqs["flow-device"].BfMode)
	})

	t.Run("a resolver that cannot check access keeps today's behaviour", func(t *testing.T) {
		store := newConsentStore()
		seedDevice(store)
		resolver := signedIn
		h := newConsentHandler(t, store, &resolver, false)
		ctx := consentCtx("flow-device", `{"mode":"user","user_code":"`+testDeviceUserCode+`"}`)
		h.flowSubmit(ctx)
		require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))
	})

	t.Run("an /mcp authorization-code flow is not checked", func(t *testing.T) {
		store := newConsentStore()
		seedPendingFlow(store, "flow-1", time.Now().Add(time.Minute))
		h := newConsentHandler(t, store, &accessCheckingResolver{fakeResolver: signedIn, hasAccess: false}, false)
		ctx := consentCtx("flow-1", `{"mode":"user"}`)
		h.flowSubmit(ctx)
		require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))
	})
}

// TestConsentFlowSubmit_DeviceFlowAudit pins the audit events of a client gateway sign-in:
// approving records oauth2_consent.granted like an /mcp consent, denying records
// oauth2_consent.denied.
func TestConsentFlowSubmit_DeviceFlowAudit(t *testing.T) {
	seed := func(store *mockOAuth2Store) {
		deviceHash := "device-hash"
		store.authReqs["flow-device"] = &configtables.TableOAuth2AuthorizeRequest{
			ID: "flow-device", ClientID: claudeCodeClientID, Status: configtables.OAuth2AuthorizeRequestStatusPending,
			DeviceCodeHash: &deviceHash, UserCodeHash: new(testDeviceUserCodeHash()), ExpiresAt: time.Now().Add(time.Minute),
		}
	}
	events := func(ctx *fasthttp.RequestCtx) []string {
		changes, _ := ctx.UserValue(configstore.AuditChangesUserValueKey).([]configstore.AuditChange)
		names := make([]string, 0, len(changes))
		for _, c := range changes {
			names = append(names, c.EventName)
		}
		return names
	}

	store := newConsentStore()
	store.vksByValue["sk-bf-active"] = &configtables.TableVirtualKey{ID: "vk-row-1", Value: *schemas.NewSecretVar("sk-bf-active"), IsActive: new(true)}
	seed(store)
	approve := consentCtx("flow-device", `{"mode":"vk","value":"sk-bf-active","user_code":"`+testDeviceUserCode+`"}`)
	newConsentHandler(t, store, nil, false).flowSubmit(approve)
	require.Equal(t, fasthttp.StatusOK, approve.Response.StatusCode(), string(approve.Response.Body()))
	assert.Equal(t, []string{"oauth2_consent.granted"}, events(approve))

	store = newConsentStore()
	seed(store)
	deny := consentCtx("flow-device", `{"deny":true}`)
	newConsentHandler(t, store, nil, false).flowSubmit(deny)
	require.Equal(t, fasthttp.StatusOK, deny.Response.StatusCode(), string(deny.Response.Body()))
	assert.Equal(t, []string{"oauth2_consent.denied"}, events(deny))
}

// TestConsentFlowSubmit_DenyIsDeviceOnly pins that Deny is offered for device sign-ins only:
// an /mcp authorization-code flow answers a refusal by redirecting to its client, which this
// endpoint does not do, so a deny there is rejected and the flow stays pending.
func TestConsentFlowSubmit_DenyIsDeviceOnly(t *testing.T) {
	store := newConsentStore()
	seedPendingFlow(store, "flow-1", time.Now().Add(time.Minute))
	h := newConsentHandler(t, store, nil, false)
	ctx := consentCtx("flow-1", `{"deny":true}`)
	h.flowSubmit(ctx)
	assert.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode(), string(ctx.Response.Body()))
	assert.Equal(t, configtables.OAuth2AuthorizeRequestStatusPending, store.authReqs["flow-1"].Status)
}

func TestConsentFlowSubmit_User(t *testing.T) {
	t.Run("user mode rejected when no resolver (mode not offered)", func(t *testing.T) {
		store := newConsentStore()
		seedPendingFlow(store, "flow-1", time.Now().Add(time.Minute))
		h := newConsentHandler(t, store, nil, false)
		ctx := consentCtx("flow-1", `{"mode":"user"}`)
		h.flowSubmit(ctx)
		assert.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode())
	})

	t.Run("resolved session yields user mode", func(t *testing.T) {
		store := newConsentStore()
		seedPendingFlow(store, "flow-1", time.Now().Add(time.Minute))
		h := newConsentHandler(t, store, &fakeResolver{userModeAvailable: true, userID: "user-1", name: "Alice"}, false)
		ctx := consentCtx("flow-1", `{"mode":"user"}`)
		h.flowSubmit(ctx)
		require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))
		assert.Equal(t, "user", store.authReqs["flow-1"].BfMode)
		assert.Equal(t, "user-1", store.authReqs["flow-1"].BfSub)
	})

	t.Run("user mode without a session is rejected", func(t *testing.T) {
		store := newConsentStore()
		seedPendingFlow(store, "flow-1", time.Now().Add(time.Minute))
		h := newConsentHandler(t, store, &fakeResolver{userModeAvailable: true, userID: ""}, false)
		ctx := consentCtx("flow-1", `{"mode":"user"}`)
		h.flowSubmit(ctx)
		assert.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode())
	})
}

func TestConsentFlowSubmit_VKUserBinding(t *testing.T) {
	boundVK := &configtables.TableVirtualKey{ID: "vk-row-1", Value: *schemas.NewSecretVar("sk-bf-bound"), IsActive: new(true)}

	t.Run("bound VK upgrades to user when logged-in user matches", func(t *testing.T) {
		store := newConsentStore()
		store.vksByValue[boundVK.Value.GetValue()] = boundVK
		seedPendingFlow(store, "flow-1", time.Now().Add(time.Minute))
		h := newConsentHandler(t, store, &fakeResolver{userModeAvailable: true, userID: "owner-1", vkBoundUserID: "owner-1"}, false)
		ctx := consentCtx("flow-1", `{"mode":"vk","value":"sk-bf-bound"}`)
		h.flowSubmit(ctx)
		require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))
		assert.Equal(t, "user", store.authReqs["flow-1"].BfMode)
		assert.Equal(t, "owner-1", store.authReqs["flow-1"].BfSub)
	})

	t.Run("bound VK rejected when logged-in user differs", func(t *testing.T) {
		store := newConsentStore()
		store.vksByValue[boundVK.Value.GetValue()] = boundVK
		seedPendingFlow(store, "flow-1", time.Now().Add(time.Minute))
		h := newConsentHandler(t, store, &fakeResolver{userModeAvailable: true, userID: "intruder", vkBoundUserID: "owner-1"}, false)
		ctx := consentCtx("flow-1", `{"mode":"vk","value":"sk-bf-bound"}`)
		h.flowSubmit(ctx)
		assert.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode())
	})

	t.Run("bound VK rejected when not signed in", func(t *testing.T) {
		store := newConsentStore()
		store.vksByValue[boundVK.Value.GetValue()] = boundVK
		seedPendingFlow(store, "flow-1", time.Now().Add(time.Minute))
		h := newConsentHandler(t, store, &fakeResolver{userModeAvailable: true, userID: "", vkBoundUserID: "owner-1"}, false)
		ctx := consentCtx("flow-1", `{"mode":"vk","value":"sk-bf-bound"}`)
		h.flowSubmit(ctx)
		assert.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode())
	})
}

// signedInConsentCtx builds a consent request carrying what the auth middleware
// stamps after a verified dashboard session: a non-empty session token and the
// local-admin marker, with no auth-bypass flag.
func signedInConsentCtx(flowID, body string) *fasthttp.RequestCtx {
	ctx := consentCtx(flowID, body)
	ctx.SetUserValue(schemas.BifrostContextKeySessionToken, "sess-1")
	ctx.SetUserValue(schemas.IsLocalAdminContextKey, true)
	return ctx
}

// bypassedConsentCtx mirrors the middleware's posture when no dashboard auth is
// configured: the request is let through with the local-admin marker but an
// empty session token and the auth-bypassed flag, so no credential was checked.
func bypassedConsentCtx(flowID, body string) *fasthttp.RequestCtx {
	ctx := consentCtx(flowID, body)
	ctx.SetUserValue(schemas.BifrostContextKeySessionToken, "")
	ctx.SetUserValue(schemas.IsLocalAdminContextKey, true)
	ctx.SetUserValue(schemas.BifrostContextKeyAuthBypassed, true)
	return ctx
}

// TestConsentSessionModeRequiresIdentity pins that the anonymous "session"
// identity can only be granted by a consenting principal Bifrost has actually
// authenticated. The consent temp token alone (which the authorize redirect hands
// to whoever started the flow) is not an identity, and neither is the
// auth-disabled bypass; a verified dashboard session or an identity-provider user
// is. Virtual-key consent is untouched: TestConsentFlowSubmit_VK runs it with a
// bare (temp-token-only) context.
func TestConsentSessionModeRequiresIdentity(t *testing.T) {
	t.Run("flow detail offers session only to an authenticated consenter", func(t *testing.T) {
		store := newConsentStore()
		seedPendingFlow(store, "flow-1", time.Now().Add(time.Minute))
		h := newConsentHandler(t, store, nil, false)

		anon := consentCtx("flow-1", "")
		h.flowDetail(anon)
		require.Equal(t, fasthttp.StatusOK, anon.Response.StatusCode())
		var anonResp consentFlowDetailResponse
		require.NoError(t, json.Unmarshal(anon.Response.Body(), &anonResp))
		assert.Equal(t, []consentFlowMode{consentFlowModeVK}, anonResp.AvailableModes)

		signedIn := signedInConsentCtx("flow-1", "")
		h.flowDetail(signedIn)
		require.Equal(t, fasthttp.StatusOK, signedIn.Response.StatusCode())
		var signedInResp consentFlowDetailResponse
		require.NoError(t, json.Unmarshal(signedIn.Response.Body(), &signedInResp))
		assert.Equal(t, []consentFlowMode{consentFlowModeVK, consentFlowModeSession}, signedInResp.AvailableModes)
	})

	t.Run("anonymous session-mode submit is refused with 401", func(t *testing.T) {
		store := newConsentStore()
		seedPendingFlow(store, "flow-1", time.Now().Add(time.Minute))
		h := newConsentHandler(t, store, nil, false)
		ctx := consentCtx("flow-1", `{"mode":"session"}`)
		h.flowSubmit(ctx)
		assert.Equal(t, fasthttp.StatusUnauthorized, ctx.Response.StatusCode(), string(ctx.Response.Body()))
		assert.Contains(t, string(ctx.Response.Body()), "authenticated consenting user")
		assert.Equal(t, configtables.OAuth2AuthorizeRequestStatusPending, store.authReqs["flow-1"].Status, "flow must stay pending")
	})

	t.Run("auth-disabled bypass is not an identity", func(t *testing.T) {
		store := newConsentStore()
		seedPendingFlow(store, "flow-1", time.Now().Add(time.Minute))
		h := newConsentHandler(t, store, nil, false)
		ctx := bypassedConsentCtx("flow-1", `{"mode":"session"}`)
		h.flowSubmit(ctx)
		assert.Equal(t, fasthttp.StatusUnauthorized, ctx.Response.StatusCode(), string(ctx.Response.Body()))
		assert.Equal(t, configtables.OAuth2AuthorizeRequestStatusPending, store.authReqs["flow-1"].Status, "flow must stay pending")
	})

	t.Run("verified dashboard session may grant session mode", func(t *testing.T) {
		store := newConsentStore()
		seedPendingFlow(store, "flow-1", time.Now().Add(time.Minute))
		h := newConsentHandler(t, store, nil, false)
		ctx := signedInConsentCtx("flow-1", `{"mode":"session"}`)
		h.flowSubmit(ctx)
		require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))
		assert.Equal(t, "session", store.authReqs["flow-1"].BfMode)
	})

	t.Run("identity-provider user may grant session mode", func(t *testing.T) {
		store := newConsentStore()
		seedPendingFlow(store, "flow-1", time.Now().Add(time.Minute))
		h := newConsentHandler(t, store, &fakeResolver{userModeAvailable: true, userID: "user-1"}, false)
		ctx := consentCtx("flow-1", `{"mode":"session"}`)
		h.flowSubmit(ctx)
		require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))
		assert.Equal(t, "session", store.authReqs["flow-1"].BfMode)
	})
}

func TestConsentRechecksCallbackPolicy(t *testing.T) {
	store := newConsentStore()
	seedPendingFlow(store, "flow-1", time.Now().Add(time.Minute))
	store.authReqs["flow-1"].RedirectURI = "https://removed.example/cb"
	h := newConsentHandler(t, store, nil, false)
	for _, submit := range []bool{false, true} {
		ctx := consentCtx("flow-1", `{"mode":"vk","value":"sk-bf-unused"}`)
		if submit {
			h.flowSubmit(ctx)
		} else {
			h.flowDetail(ctx)
		}
		require.Equal(t, 400, ctx.Response.StatusCode(), string(ctx.Response.Body()))
		require.Contains(t, string(ctx.Response.Body()), "no longer approved")
	}
	require.Equal(t, configtables.OAuth2AuthorizeRequestStatusPending, store.authReqs["flow-1"].Status)
}
