package handlers

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bytedance/sonic"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/network"
	"github.com/maximhq/bifrost/core/network/proxytest"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	configtables "github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/encrypt"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/framework/livestore/livestoretest"
	"github.com/maximhq/bifrost/framework/modelcatalog"
	"github.com/maximhq/bifrost/framework/oauth2"
	"github.com/maximhq/bifrost/plugins/governance"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib/libtest"
)

type inferenceSetupAccount struct {
	wsSpanTestAccount
	url string
}

func (a inferenceSetupAccount) GetConfigForProvider(p schemas.ModelProvider) (*schemas.ProviderConfig, error) {
	c, err := a.wsSpanTestAccount.GetConfigForProvider(p)
	if err == nil {
		c.NetworkConfig.BaseURL = a.url
		c.NetworkConfig.AllowPrivateNetwork = true
	}
	return c, err
}

// GetConfiguredMCPClients lists no MCP clients: this account configures none.
func (a inferenceSetupAccount) GetConfiguredMCPClients() ([]string, error) {
	return nil, nil
}

// GetConfigForMCPClient finds no MCP client: this account configures none.
func (a inferenceSetupAccount) GetConfigForMCPClient(string) (*schemas.MCPClientConfig, error) {
	return nil, nil
}

// GetConfigForMCPClientByName finds no MCP client: this account configures none.
func (a inferenceSetupAccount) GetConfigForMCPClientByName(string) (*schemas.MCPClientConfig, error) {
	return nil, nil
}

// GetConfiguredRelays lists no relays: this account configures none.
func (a inferenceSetupAccount) GetConfiguredRelays() ([]string, error) {
	return nil, nil
}

// GetConfigForRelay finds no relay: this account configures none.
func (a inferenceSetupAccount) GetConfigForRelay(string) (*schemas.RelayConfig, error) {
	return nil, nil
}

// GetConfiguredAgents serves no agent registrations.
func (a inferenceSetupAccount) GetConfiguredAgents() ([]string, error) {
	return nil, nil
}

// GetConfigForAgent serves no agent registration.
func (a inferenceSetupAccount) GetConfigForAgent(string) (*schemas.AgentRegistration, error) {
	return nil, nil
}

// TestUpdateConfig_InferenceAuthBlocksUpstream checks that once setup turns on inference auth, an
// anonymous chat, files or responses request is refused before it reaches the provider, while one
// presenting a configured virtual key goes through.
func TestUpdateConfig_InferenceAuthBlocksUpstream(t *testing.T) {
	SetLogger(&mockLogger{})
	store := newRealOAuth2Store(t)
	cfg := newTestOAuth2Config(t, store, configtables.MCPServerAuthModeHeaders, false)
	h := &ConfigHandler{store: cfg, manager: setupConfigManager{stubConfigManager: stubConfigManager{config: cfg}, store: store, validToken: true}}
	setup := putConfigCtx(`{"client_config":{"log_retention_days":7},"auth_config":{"is_enabled":true,"admin_username":"admin","admin_password":"StrongPassword1!"}}`)
	h.updateConfig(setup)
	require.Equal(t, 200, setup.Response.StatusCode(), string(setup.Response.Body()))

	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/chat/completions":
			fmt.Fprint(w, `{"id":"chat-test","object":"chat.completion","model":"gpt-4o-mini","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)
		case "/files":
			fmt.Fprint(w, `{"object":"list","data":[]}`)
		default:
			fmt.Fprint(w, `{"id":"resp_test","object":"response","status":"completed","model":"gpt-4o-mini","output":[]}`)
		}
	}))
	defer upstream.Close()
	log := bifrost.NewDefaultLogger(schemas.LogLevelError)
	declared := libtest.FileOnlyGovernance(t, libtest.WithSettings(t, &lib.Config{}, libtest.Settings{Client: cfg.ClientSettings()}), nil, nil, &configstore.GovernanceConfig{VirtualKeys: []configtables.TableVirtualKey{{
		ID: "setup-vk", Name: "setup-vk", Value: *schemas.NewSecretVar("sk-bf-setup"), IsActive: new(true),
		ProviderConfigs: []configtables.TableVirtualKeyProviderConfig{{Provider: "openai", AllowedModels: schemas.WhiteList{"*"}, AllowAllKeys: true}},
	}}})
	plugin, err := governance.Init(t.Context(), &governance.Config{}, log, nil,
		declared.LiveStore, nil, nil)
	require.NoError(t, err)
	client, err := bifrost.Init(t.Context(), schemas.BifrostConfig{
		Account: inferenceSetupAccount{url: upstream.URL}, Logger: log, LLMPlugins: []schemas.LLMPlugin{plugin},
	})
	require.NoError(t, err)
	defer client.Shutdown()
	for _, operation := range []string{"chat", "files", "responses"} {
		for _, credential := range []string{"", "sk-bf-setup"} {
			t.Run(operation+"/"+credential, func(t *testing.T) {
				ctx := schemas.NewBifrostContext(t.Context(), schemas.NoDeadline)
				if credential != "" {
					ctx.SetValue(schemas.BifrostContextKeyVirtualKey, credential)
				}
				lib.SettleIdentity(ctx)
				before := calls.Load()
				var failure *schemas.BifrostError
				switch operation {
				case "chat":
					_, failure = client.ChatCompletionRequest(ctx, &schemas.BifrostChatRequest{Provider: schemas.OpenAI, Model: "gpt-4o-mini", Input: []schemas.ChatMessage{{Role: schemas.ChatMessageRoleUser, Content: &schemas.ChatMessageContent{ContentStr: new("hi")}}}})
				case "files":
					_, failure = client.FileListRequest(ctx, &schemas.BifrostFileListRequest{Provider: schemas.OpenAI})
				case "responses":
					// A create, not a retrieve: reading a stored response by id is bound to the key
					// that created it, and this fixture has no config store to check that against.
					// What is under test here is whether a request needs a credential at all.
					_, failure = client.ResponsesRequest(ctx, &schemas.BifrostResponsesRequest{Provider: schemas.OpenAI, Model: "gpt-4o-mini",
						Input: []schemas.ResponsesMessage{{Role: new(schemas.ResponsesInputMessageRoleUser), Content: &schemas.ResponsesMessageContent{ContentStr: new("ok")}}}})
				}
				if credential == "" {
					require.NotNil(t, failure)
					require.NotNil(t, failure.StatusCode)
					assert.Equal(t, 401, *failure.StatusCode)
					assert.Equal(t, "virtual_key_required", *failure.Type)
					assert.Equal(t, before, calls.Load(), "anonymous request must not reach upstream")
				} else {
					require.Nil(t, failure, "%+v", failure)
					assert.Equal(t, before+1, calls.Load())
				}
			})
		}
	}
}

type setupConfigManager struct {
	stubConfigManager
	store      configstore.ConfigStore
	validToken bool
}

type inferenceSetupFailureStore struct {
	configstore.ConfigStore
	fail string
}

func (s inferenceSetupFailureStore) GetAuthConfig(ctx context.Context) (*configstore.AuthConfig, error) {
	if s.fail == "read" {
		return nil, errors.New("auth lookup failed")
	}
	return s.ConfigStore.GetAuthConfig(ctx)
}
func (s inferenceSetupFailureStore) UpdateClientConfig(ctx context.Context, c *configstore.ClientConfig) error {
	if s.fail == "write" {
		return errors.New("client persistence failed")
	}
	return s.ConfigStore.UpdateClientConfig(ctx, c)
}

func TestUpdateConfig_InferenceAuthStoreFailures(t *testing.T) {
	SetLogger(&mockLogger{})
	for _, failure := range []string{"read", "write"} {
		t.Run(failure, func(t *testing.T) {
			store := newRealOAuth2Store(t)
			cfg := newTestOAuth2Config(t, store, configtables.MCPServerAuthModeHeaders, false)
			cfg.ConfigStore = inferenceSetupFailureStore{store, failure}
			require.NoError(t, store.UpdateClientConfig(bgCtx(), cfg.ClientSettings()))
			h := &ConfigHandler{store: cfg, manager: setupConfigManager{stubConfigManager: stubConfigManager{config: cfg}, store: store, validToken: true}}
			ctx := putConfigCtx(`{"client_config":{"log_retention_days":7},"auth_config":{"is_enabled":true,"admin_username":"admin","admin_password":"StrongPassword1!"}}`)
			h.updateConfig(ctx)
			require.Equal(t, 500, ctx.Response.StatusCode())
			persisted, err := store.GetClientConfig(bgCtx())
			require.NoError(t, err)
			assert.False(t, persisted.EnforceAuthOnInference)
			assert.False(t, cfg.ClientSettings().EnforceAuthOnInference)
			auth, err := store.GetAuthConfig(bgCtx())
			require.NoError(t, err)
			assert.Nil(t, auth)
		})
	}
}

// ValidateSetupToken reports the setup token check the test configured.
func (m setupConfigManager) ValidateSetupToken(string) bool { return m.validToken }

func TestUpdateConfig_InferenceAuthSetup(t *testing.T) {
	SetLogger(&mockLogger{})
	for _, tt := range []struct {
		name, field, password               string
		existing, initial, validToken, want bool
		status                              int
	}{
		{"first omitted", "", "StrongPassword1!", false, false, true, true, 200},
		{"first opt out", `,"enforce_auth_on_inference":false`, "StrongPassword1!", false, false, true, false, 200},
		{"first explicit on", `,"enforce_auth_on_inference":true`, "StrongPassword1!", false, false, true, true, 200},
		{"existing on omitted", "", "StrongPassword1!", true, true, true, true, 200},
		{"existing off omitted", "", "StrongPassword1!", true, false, true, false, 200},
		{"invalid setup token", "", "StrongPassword1!", false, false, false, false, 403},
		{"invalid setup password", "", "weak", false, false, true, false, 400},
		{"unhashable setup password", "", strings.Repeat("StrongPassword1!", 10), false, false, true, false, 400},
	} {
		t.Run(tt.name, func(t *testing.T) {
			store := newRealOAuth2Store(t)
			cfg := newTestOAuth2Config(t, store, configtables.MCPServerAuthModeHeaders, false)
			libtest.SaveClientSettings(t, cfg, func(cc *configstore.ClientConfig) {
				cc.EnforceAuthOnInference = tt.initial
			})
			if tt.existing {
				require.NoError(t, store.UpdateAuthConfig(bgCtx(), &configstore.AuthConfig{
					AdminUserName: schemas.NewSecretVar("admin"), AdminPassword: schemas.NewSecretVar("stored"), IsEnabled: true,
				}))
			}
			h := &ConfigHandler{store: cfg, manager: setupConfigManager{stubConfigManager: stubConfigManager{config: cfg}, store: store, validToken: tt.validToken}}
			ctx := putConfigCtx(fmt.Sprintf(`{"client_config":{"log_retention_days":7%s},"auth_config":{"is_enabled":true,"admin_username":"admin","admin_password":%q}}`, tt.field, tt.password))
			h.updateConfig(ctx)
			require.Equal(t, tt.status, ctx.Response.StatusCode(), string(ctx.Response.Body()))
			persisted, err := store.GetClientConfig(bgCtx())
			require.NoError(t, err)
			assert.Equal(t, tt.want, persisted.EnforceAuthOnInference)
			assert.Equal(t, tt.want, cfg.ClientSettings().EnforceAuthOnInference)
			if tt.status == 200 {
				// An unrelated partial save must preserve the just-selected setting.
				save := putConfigCtx(`{"client_config":{"log_retention_days":8}}`)
				h.updateConfig(save)
				require.Equal(t, 200, save.Response.StatusCode(), string(save.Response.Body()))
				persisted, err = store.GetClientConfig(bgCtx())
				require.NoError(t, err)
				assert.Equal(t, tt.want, persisted.EnforceAuthOnInference)
				status := putConfigCtx("")
				(&SessionHandler{configStore: store, live: cfg.LiveStore}).isAuthEnabled(status)
				var reported struct {
					Inference *bool `json:"inference_auth_enforced"`
				}
				require.NoError(t, json.Unmarshal(status.Response.Body(), &reported))
				require.NotNil(t, reported.Inference)
				assert.Equal(t, tt.want, *reported.Inference)
			}
			if tt.status != 200 {
				auth, err := store.GetAuthConfig(bgCtx())
				require.NoError(t, err)
				assert.Nil(t, auth)
			}
		})
	}
}

// TestUpdateConfig_FirstAdminAcceptsSetupTokenHeader pins that a first-admin PUT the OSS
// setup-lock gate already authenticated (X-Bifrost-Setup-Token) does not have to repeat the
// token in auth_config.setup_token, while an unauthenticated one without it is still refused.
func TestUpdateConfig_FirstAdminAcceptsSetupTokenHeader(t *testing.T) {
	SetLogger(&mockLogger{})
	for _, tt := range []struct {
		name        string
		setupAuthed bool
		status      int
	}{
		{name: "header authenticated", setupAuthed: true, status: 200},
		{name: "no token anywhere", setupAuthed: false, status: 403},
	} {
		t.Run(tt.name, func(t *testing.T) {
			store := newRealOAuth2Store(t)
			cfg := newTestOAuth2Config(t, store, configtables.MCPServerAuthModeHeaders, false)
			require.NoError(t, store.UpdateClientConfig(bgCtx(), cfg.ClientSettings()))
			h := &ConfigHandler{store: cfg, manager: setupConfigManager{stubConfigManager: stubConfigManager{config: cfg}, store: store, validToken: false}}
			ctx := putConfigCtx(`{"client_config":{"log_retention_days":7},"auth_config":{"is_enabled":true,"admin_username":"admin","admin_password":"StrongPassword1!"}}`)
			if tt.setupAuthed {
				ctx.SetUserValue(schemas.BifrostContextKeySetupTokenAuthenticated, true)
			}
			h.updateConfig(ctx)
			require.Equal(t, tt.status, ctx.Response.StatusCode(), string(ctx.Response.Body()))
			auth, err := store.GetAuthConfig(bgCtx())
			require.NoError(t, err)
			if tt.status == 200 {
				require.NotNil(t, auth)
				assert.True(t, auth.IsEnabled)
			} else {
				assert.Nil(t, auth)
			}
		})
	}
}

// TestIsAuthEnabled_ReportsSetupLockState pins the fields the dashboard uses to choose the
// setup screen: setup_required follows the gate's lock state, setup_token_configured whether
// a token exists, and both stay false when the gate is not installed (enterprise).
func TestIsAuthEnabled_ReportsSetupLockState(t *testing.T) {
	SetLogger(&mockLogger{})
	token := "s3cret"
	enabled := &configstore.AuthConfig{AdminUserName: schemas.NewSecretVar("admin"), AdminPassword: schemas.NewSecretVar("stored"), IsEnabled: true}
	for _, tt := range []struct {
		name                     string
		gate                     bool
		token                    string
		admin                    *configstore.AuthConfig
		wantRequired, wantConfig bool
	}{
		{name: "no gate (enterprise)", gate: false, token: token},
		{name: "locked with token", gate: true, token: token, wantRequired: true, wantConfig: true},
		{name: "locked without token", gate: true, wantRequired: true},
		{name: "auth enabled", gate: true, token: token, admin: enabled, wantConfig: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			store := newRealOAuth2Store(t)
			if tt.admin != nil {
				require.NoError(t, store.UpdateAuthConfig(bgCtx(), tt.admin))
			}
			h := &SessionHandler{configStore: store, live: livestoretest.Loaded(t)}
			if tt.gate {
				am := &AuthMiddleware{}
				if tt.token != "" {
					am.setupToken.Store(&tt.token)
				}
				am.UpdateAuthConfig(tt.admin)
				h.SetSetupLock(am)
			}
			ctx := putConfigCtx("")
			h.isAuthEnabled(ctx)
			var reported struct {
				SetupRequired        *bool `json:"setup_required"`
				SetupTokenConfigured *bool `json:"setup_token_configured"`
			}
			require.NoError(t, json.Unmarshal(ctx.Response.Body(), &reported), string(ctx.Response.Body()))
			require.NotNil(t, reported.SetupRequired)
			require.NotNil(t, reported.SetupTokenConfigured)
			assert.Equal(t, tt.wantRequired, *reported.SetupRequired)
			assert.Equal(t, tt.wantConfig, *reported.SetupTokenConfigured)
		})
	}
}

// TestIsAuthEnabledReportsInferenceAuthFromTheClientSettingsRecord checks that
// inference_auth_enforced is what the client settings record holds, whatever the stored row says.
func TestIsAuthEnabledReportsInferenceAuthFromTheClientSettingsRecord(t *testing.T) {
	SetLogger(&mockLogger{})
	store := newRealOAuth2Store(t)
	require.NoError(t, store.UpdateClientConfig(bgCtx(), &configstore.ClientConfig{EnforceAuthOnInference: false}))
	for _, enforced := range []bool{true, false} {
		h := &SessionHandler{configStore: store, live: livestoretest.WithClientSettings(t, configstore.ClientConfig{EnforceAuthOnInference: enforced})}
		ctx := putConfigCtx("")
		h.isAuthEnabled(ctx)
		var reported struct {
			Inference *bool `json:"inference_auth_enforced"`
		}
		require.NoError(t, json.Unmarshal(ctx.Response.Body(), &reported), string(ctx.Response.Body()))
		require.NotNil(t, reported.Inference)
		assert.Equal(t, enforced, *reported.Inference)
	}
}

// TestStartSetupSession_IssuesHttpOnlyCookie pins POST /api/session/setup: it trades a valid
// setup token for an HttpOnly, SameSite=Strict cookie the gate accepts, refuses a wrong token,
// and refuses outright when the setup lock is not active. Logout expires the cookie.
func TestStartSetupSession_IssuesHttpOnlyCookie(t *testing.T) {
	SetLogger(&mockLogger{})
	token := "s3cret"
	newLocked := func() (*SessionHandler, *AuthMiddleware) {
		am := &AuthMiddleware{}
		am.setupToken.Store(&token)
		h := &SessionHandler{configStore: newRealOAuth2Store(t), live: livestoretest.Loaded(t)}
		h.SetSetupLock(am)
		return h, am
	}
	post := func(h *SessionHandler, header string) *fasthttp.RequestCtx {
		ctx := &fasthttp.RequestCtx{}
		ctx.Request.Header.SetMethod("POST")
		ctx.Request.SetRequestURI("/api/session/setup")
		if header != "" {
			ctx.Request.Header.Set(SetupTokenHeader, header)
		}
		h.startSetupSession(ctx)
		return ctx
	}

	t.Run("valid token", func(t *testing.T) {
		h, am := newLocked()
		ctx := post(h, token)
		require.Equal(t, 200, ctx.Response.StatusCode(), string(ctx.Response.Body()))
		cookie := fasthttp.AcquireCookie()
		defer fasthttp.ReleaseCookie(cookie)
		cookie.SetKey(SetupSessionCookie)
		require.True(t, ctx.Response.Header.Cookie(cookie), "Set-Cookie %s missing", SetupSessionCookie)
		assert.True(t, cookie.HTTPOnly(), "setup session cookie must be HttpOnly")
		assert.Equal(t, fasthttp.CookieSameSiteStrictMode, cookie.SameSite())
		assert.Equal(t, "/", string(cookie.Path()))
		assert.NotContains(t, string(cookie.Value()), token, "cookie must not carry the token")
		assert.True(t, am.validSetupSession(string(cookie.Value()), time.Now()), "issued cookie must pass the gate")
	})
	t.Run("forwarded https sets Secure", func(t *testing.T) {
		h, _ := newLocked()
		ctx := &fasthttp.RequestCtx{}
		ctx.Request.Header.SetMethod("POST")
		ctx.Request.Header.Set(SetupTokenHeader, token)
		ctx.Request.Header.Set("X-Forwarded-Proto", "https")
		h.startSetupSession(ctx)
		require.Equal(t, 200, ctx.Response.StatusCode())
		cookie := fasthttp.AcquireCookie()
		defer fasthttp.ReleaseCookie(cookie)
		cookie.SetKey(SetupSessionCookie)
		require.True(t, ctx.Response.Header.Cookie(cookie))
		assert.True(t, cookie.Secure())
	})
	t.Run("wrong or missing token", func(t *testing.T) {
		h, _ := newLocked()
		for _, header := range []string{"nope", ""} {
			ctx := post(h, header)
			assert.Equal(t, 403, ctx.Response.StatusCode(), "header %q", header)
			assert.Empty(t, ctx.Response.Header.PeekCookie(SetupSessionCookie))
		}
	})
	t.Run("lock not active", func(t *testing.T) {
		enterprise := &SessionHandler{configStore: newRealOAuth2Store(t)}
		assert.Equal(t, 409, post(enterprise, token).Response.StatusCode(), "no gate installed")
		h, am := newLocked()
		am.UpdateAuthConfig(&configstore.AuthConfig{AdminUserName: schemas.NewSecretVar("admin"), AdminPassword: schemas.NewSecretVar("x"), IsEnabled: true})
		assert.Equal(t, 409, post(h, token).Response.StatusCode(), "dashboard auth enabled")
	})
	t.Run("logout expires the cookie", func(t *testing.T) {
		h, _ := newLocked()
		ctx := &fasthttp.RequestCtx{}
		ctx.Request.Header.SetMethod("POST")
		// The dashboard's logout carries the setup session cookie it ends; a logout with no
		// cookie at all has nothing to expire.
		ctx.Request.Header.SetCookie(SetupSessionCookie, "v1.123.abc.sig")
		h.logout(ctx)
		cookie := fasthttp.AcquireCookie()
		defer fasthttp.ReleaseCookie(cookie)
		cookie.SetKey(SetupSessionCookie)
		require.True(t, ctx.Response.Header.Cookie(cookie), "logout must clear %s", SetupSessionCookie)
		assert.Empty(t, string(cookie.Value()))
		assert.True(t, cookie.Expire().Before(time.Now()))
	})
}

// TestUpdateConfig_SetupTokenFirstAdminCanLogIn pins the full first-admin path through the
// OSS setup lock: an admin created by a setup-token-authenticated PUT (the security view's
// payload shape) can then log in with exactly the credentials it was created with.
func TestUpdateConfig_SetupTokenFirstAdminCanLogIn(t *testing.T) {
	SetLogger(&mockLogger{})
	store := newRealOAuth2Store(t)
	cfg := newTestOAuth2Config(t, store, configtables.MCPServerAuthModeHeaders, false)
	require.NoError(t, store.UpdateClientConfig(bgCtx(), cfg.ClientSettings()))
	h := &ConfigHandler{store: cfg, manager: setupConfigManager{stubConfigManager: stubConfigManager{config: cfg}, store: store, validToken: false}}
	ctx := putConfigCtx(`{"client_config":{"log_retention_days":7},"auth_config":{"is_enabled":true,"admin_username":{"value":"admin","ref":""},"admin_password":{"value":"StrongPassword1!","ref":""}}}`)
	ctx.SetUserValue(schemas.BifrostContextKeySetupTokenAuthenticated, true)
	h.updateConfig(ctx)
	require.Equal(t, 200, ctx.Response.StatusCode(), string(ctx.Response.Body()))

	for _, tc := range []struct {
		name, body string
		status     int
	}{
		{name: "same credentials", body: `{"username":"admin","password":"StrongPassword1!"}`, status: 200},
		{name: "wrong password", body: `{"username":"admin","password":"StrongPassword1"}`, status: 401},
	} {
		login := putConfigCtx(tc.body)
		(&SessionHandler{configStore: store}).login(login)
		assert.Equal(t, tc.status, login.Response.StatusCode(), "%s: %s", tc.name, login.Response.Body())
	}
}

func TestGetPasswordPolicyFailures(t *testing.T) {
	tests := []struct {
		name     string
		password string
		want     []string
	}{
		{
			name:     "valid password",
			password: "StrongPass1!",
			want:     []string{},
		},
		{
			name:     "missing all requirements",
			password: "",
			want: []string{
				"at least 12 characters",
				"one uppercase letter",
				"one lowercase letter",
				"one number",
				"one special character",
			},
		},
		{
			name:     "missing character classes",
			password: "weakpassword",
			want: []string{
				"one uppercase letter",
				"one number",
				"one special character",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := getPasswordPolicyFailures(tt.password)
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("getPasswordPolicyFailures() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestUpdateConfig_A2AExternalClientURLPresence(t *testing.T) {
	SetLogger(&mockLogger{})
	store := newRealOAuth2Store(t)
	cfg := newTestOAuth2Config(t, store, configtables.MCPServerAuthModeHeaders, false)
	libtest.SaveClientSettings(t, cfg, func(cc *configstore.ClientConfig) {
		cc.A2AExternalClientURL = schemas.NewSecretVar("https://bifrost.example.com")
	})
	h := &ConfigHandler{store: cfg, manager: stubConfigManager{config: cfg}}

	omitted := putConfigCtx(`{"client_config":{"log_retention_days":8}}`)
	h.updateConfig(omitted)
	require.Equal(t, fasthttp.StatusOK, omitted.Response.StatusCode(), string(omitted.Response.Body()))
	require.NotNil(t, cfg.ClientSettings().A2AExternalClientURL)
	assert.Equal(t, "https://bifrost.example.com", cfg.ClientSettings().A2AExternalClientURL.GetValue())
	persisted, err := store.GetClientConfig(bgCtx())
	require.NoError(t, err)
	require.NotNil(t, persisted.A2AExternalClientURL)
	assert.Equal(t, "https://bifrost.example.com", persisted.A2AExternalClientURL.GetValue())

	cleared := putConfigCtx(`{"client_config":{"log_retention_days":8,"a2a_external_client_url":null}}`)
	h.updateConfig(cleared)
	require.Equal(t, fasthttp.StatusOK, cleared.Response.StatusCode(), string(cleared.Response.Body()))
	assert.Empty(t, cfg.ClientSettings().A2AExternalClientURL.GetValue(), "the cleared URL reads back from the stored row as unset")
	persisted, err = store.GetClientConfig(bgCtx())
	require.NoError(t, err)
	require.NotNil(t, persisted.A2AExternalClientURL)
	assert.Empty(t, persisted.A2AExternalClientURL.GetValue())
}

// enforce_vk_object_ownership defaults to true when a body omits it, so the handler copies it only
// when sent: a partial save from an API client must not turn a stored false back on.
func TestUpdateConfig_EnforceVKObjectOwnershipPresence(t *testing.T) {
	SetLogger(&mockLogger{})
	store := newRealOAuth2Store(t)
	cfg := newTestOAuth2Config(t, store, configtables.MCPServerAuthModeHeaders, false)
	libtest.SaveClientSettings(t, cfg, func(cc *configstore.ClientConfig) {
		cc.EnforceVKObjectOwnership = false
	})
	h := &ConfigHandler{store: cfg, manager: stubConfigManager{config: cfg}}
	stored := func() bool {
		t.Helper()
		persisted, err := store.GetClientConfig(bgCtx())
		require.NoError(t, err)
		return persisted.EnforceVKObjectOwnership
	}

	omitted := putConfigCtx(`{"client_config":{"log_retention_days":8}}`)
	h.updateConfig(omitted)
	require.Equal(t, fasthttp.StatusOK, omitted.Response.StatusCode(), string(omitted.Response.Body()))
	assert.False(t, cfg.ClientSettings().EnforceVKObjectOwnership, "an omitted field keeps the live value")
	assert.False(t, stored(), "an omitted field keeps the stored value")

	enabled := putConfigCtx(`{"client_config":{"log_retention_days":8,"enforce_vk_object_ownership":true}}`)
	h.updateConfig(enabled)
	require.Equal(t, fasthttp.StatusOK, enabled.Response.StatusCode(), string(enabled.Response.Body()))
	assert.True(t, cfg.ClientSettings().EnforceVKObjectOwnership)
	assert.True(t, stored())

	disabled := putConfigCtx(`{"client_config":{"log_retention_days":8,"enforce_vk_object_ownership":false}}`)
	h.updateConfig(disabled)
	require.Equal(t, fasthttp.StatusOK, disabled.Response.StatusCode(), string(disabled.Response.Body()))
	assert.False(t, cfg.ClientSettings().EnforceVKObjectOwnership)
	assert.False(t, stored())
	// null would decode as the default (true) and pass the presence check, so it is refused
	// before anything changes; other non-boolean values already fail decoding.
	for _, body := range []string{
		`{"client_config":{"log_retention_days":8,"enforce_vk_object_ownership":null}}`,
		`{"client_config":{"log_retention_days":8,"enforce_vk_object_ownership":"yes"}}`,
	} {
		refused := putConfigCtx(body)
		h.updateConfig(refused)
		assert.Equal(t, fasthttp.StatusBadRequest, refused.Response.StatusCode(), "%s: %s", body, refused.Response.Body())
		assert.False(t, cfg.ClientSettings().EnforceVKObjectOwnership, "%s left the live value unchanged", body)
		assert.False(t, stored(), "%s left the stored value unchanged", body)
	}
}

// TestUpdateConfig_SkipAccessProfileUserVirtualKeyLifecyclePresence pins that each access-profile
// user-key setting is copied only when sent, so a partial save from an API client can't silently hand
// user key lifecycle back to access profiles, and that the two move independently.
func TestUpdateConfig_SkipAccessProfileUserVirtualKeyLifecyclePresence(t *testing.T) {
	SetLogger(&mockLogger{})
	store := newRealOAuth2Store(t)
	cfg := newTestOAuth2Config(t, store, configtables.MCPServerAuthModeHeaders, false)
	libtest.SaveClientSettings(t, cfg, func(cc *configstore.ClientConfig) {
		cc.SkipAccessProfileUserVirtualKeyCreation = true
		cc.SkipAccessProfileUserVirtualKeyDeletion = true
	})
	h := &ConfigHandler{store: cfg, manager: stubConfigManager{config: cfg}}
	stored := func() (creation, deletion bool) {
		t.Helper()
		persisted, err := store.GetClientConfig(bgCtx())
		require.NoError(t, err)
		return persisted.SkipAccessProfileUserVirtualKeyCreation, persisted.SkipAccessProfileUserVirtualKeyDeletion
	}
	put := func(body string) {
		t.Helper()
		req := putConfigCtx(body)
		h.updateConfig(req)
		require.Equal(t, fasthttp.StatusOK, req.Response.StatusCode(), string(req.Response.Body()))
	}

	put(`{"client_config":{"log_retention_days":8}}`)
	creation, deletion := stored()
	assert.True(t, creation && deletion, "omitted fields keep the stored values")
	assert.True(t, cfg.ClientSettings().SkipAccessProfileUserVirtualKeyCreation && cfg.ClientSettings().SkipAccessProfileUserVirtualKeyDeletion, "omitted fields keep the live values")

	put(`{"client_config":{"log_retention_days":8,"skip_access_profile_user_virtual_key_creation":false}}`)
	creation, deletion = stored()
	assert.False(t, creation)
	assert.True(t, deletion, "turning creation back on leaves deletion alone")
	assert.False(t, cfg.ClientSettings().SkipAccessProfileUserVirtualKeyCreation)

	put(`{"client_config":{"log_retention_days":8,"skip_access_profile_user_virtual_key_deletion":false}}`)
	creation, deletion = stored()
	assert.False(t, creation)
	assert.False(t, deletion)
	assert.False(t, cfg.ClientSettings().SkipAccessProfileUserVirtualKeyDeletion)

	put(`{"client_config":{"log_retention_days":8,"skip_access_profile_user_virtual_key_creation":true,"skip_access_profile_user_virtual_key_deletion":true}}`)
	creation, deletion = stored()
	assert.True(t, creation && deletion)

	// null would decode as false and pass the presence check, silently handing user key creation or
	// deletion back to access profiles, so it is refused before anything changes.
	for _, body := range []string{
		`{"client_config":{"log_retention_days":8,"skip_access_profile_user_virtual_key_creation":null}}`,
		`{"client_config":{"log_retention_days":8,"skip_access_profile_user_virtual_key_deletion":null}}`,
	} {
		refused := putConfigCtx(body)
		h.updateConfig(refused)
		assert.Equal(t, fasthttp.StatusBadRequest, refused.Response.StatusCode(), "%s: %s", body, refused.Response.Body())
		creation, deletion = stored()
		assert.True(t, creation && deletion, "%s left the stored values unchanged", body)
		assert.True(t, cfg.ClientSettings().SkipAccessProfileUserVirtualKeyCreation && cfg.ClientSettings().SkipAccessProfileUserVirtualKeyDeletion, "%s left the live values unchanged", body)
	}
}

// mcp_openapi_max_spec_mb is copied only when sent, so a partial save keeps the stored limit, 0
// resets it to the default, and a value outside 0..maxMCPOpenAPISpecMB is refused before anything
// changes.
func TestUpdateConfig_MCPOpenAPIMaxSpecMB(t *testing.T) {
	SetLogger(&mockLogger{})
	store := newRealOAuth2Store(t)
	cfg := newTestOAuth2Config(t, store, configtables.MCPServerAuthModeHeaders, false)
	libtest.SaveClientSettings(t, cfg, func(cc *configstore.ClientConfig) {
		cc.MCPOpenAPIMaxSpecMB = 64
	})
	h := &ConfigHandler{store: cfg, manager: stubConfigManager{config: cfg}}
	stored := func() int {
		t.Helper()
		persisted, err := store.GetClientConfig(bgCtx())
		require.NoError(t, err)
		return persisted.MCPOpenAPIMaxSpecMB
	}

	omitted := putConfigCtx(`{"client_config":{"log_retention_days":8}}`)
	h.updateConfig(omitted)
	require.Equal(t, fasthttp.StatusOK, omitted.Response.StatusCode(), string(omitted.Response.Body()))
	assert.Equal(t, 64, cfg.ClientSettings().MCPOpenAPIMaxSpecMB, "an omitted field keeps the live value")
	assert.Equal(t, 64, stored(), "an omitted field keeps the stored value")
	assert.Equal(t, 64<<20, cfg.MCPOpenAPIMaxSpecBytes())

	raised := putConfigCtx(`{"client_config":{"log_retention_days":8,"mcp_openapi_max_spec_mb":128}}`)
	h.updateConfig(raised)
	require.Equal(t, fasthttp.StatusOK, raised.Response.StatusCode(), string(raised.Response.Body()))
	assert.Equal(t, 128, cfg.ClientSettings().MCPOpenAPIMaxSpecMB)
	assert.Equal(t, 128, stored())

	for _, body := range []string{
		`{"client_config":{"log_retention_days":8,"mcp_openapi_max_spec_mb":-1}}`,
		fmt.Sprintf(`{"client_config":{"log_retention_days":8,"mcp_openapi_max_spec_mb":%d}}`, maxMCPOpenAPISpecMB+1),
		// null would decode as 0 and silently reset the limit; an explicit 0 is the reset.
		`{"client_config":{"log_retention_days":8,"mcp_openapi_max_spec_mb":null}}`,
	} {
		refused := putConfigCtx(body)
		h.updateConfig(refused)
		assert.Equal(t, fasthttp.StatusBadRequest, refused.Response.StatusCode(), "%s: %s", body, refused.Response.Body())
		assert.Equal(t, 128, cfg.ClientSettings().MCPOpenAPIMaxSpecMB, "%s left the live value unchanged", body)
		assert.Equal(t, 128, stored(), "%s left the stored value unchanged", body)
	}

	reset := putConfigCtx(`{"client_config":{"log_retention_days":8,"mcp_openapi_max_spec_mb":0}}`)
	h.updateConfig(reset)
	require.Equal(t, fasthttp.StatusOK, reset.Response.StatusCode(), string(reset.Response.Body()))
	assert.Zero(t, stored())
	assert.Zero(t, cfg.MCPOpenAPIMaxSpecBytes(), "0 leaves the limit to openapimcp's default")
}

// bifrost_url and bifrost_mcp_allow_writes are copied only when sent, so a partial save keeps them; an invalid value is refused before anything
// changes; and allow_writes false is stored as false, not reset to the default.
func TestUpdateConfig_BifrostURLAndBifrostMCPSettings(t *testing.T) {
	SetLogger(&mockLogger{})
	store := newRealOAuth2Store(t)
	cfg := newTestOAuth2Config(t, store, configtables.MCPServerAuthModeHeaders, false)
	require.NoError(t, store.UpdateClientConfig(bgCtx(), cfg.ClientSettings()))
	h := &ConfigHandler{store: cfg, manager: stubConfigManager{config: cfg}}
	stored := func() *configstore.ClientConfig {
		t.Helper()
		persisted, err := store.GetClientConfig(bgCtx())
		require.NoError(t, err)
		return persisted
	}

	set := putConfigCtx(`{"client_config":{"log_retention_days":8,"bifrost_url":"https://gw.example.com","bifrost_mcp_allow_writes":false}}`)
	h.updateConfig(set)
	require.Equal(t, fasthttp.StatusOK, set.Response.StatusCode(), string(set.Response.Body()))
	assert.Equal(t, "https://gw.example.com", cfg.GetBifrostURL())
	assert.False(t, cfg.GetBifrostMCPAllowWrites())
	persisted := stored()
	assert.Equal(t, "https://gw.example.com", persisted.BifrostURL.GetValue())
	require.NotNil(t, persisted.BifrostMCPAllowWrites)
	assert.False(t, *persisted.BifrostMCPAllowWrites)

	omitted := putConfigCtx(`{"client_config":{"log_retention_days":9}}`)
	h.updateConfig(omitted)
	require.Equal(t, fasthttp.StatusOK, omitted.Response.StatusCode(), string(omitted.Response.Body()))
	persisted = stored()
	assert.Equal(t, "https://gw.example.com", persisted.BifrostURL.GetValue(), "an omitted field keeps the stored value")
	require.NotNil(t, persisted.BifrostMCPAllowWrites)
	assert.False(t, *persisted.BifrostMCPAllowWrites)

	for _, body := range []string{
		`{"client_config":{"log_retention_days":8,"bifrost_url":"gw.example.com"}}`,
		`{"client_config":{"log_retention_days":8,"bifrost_url":"https://user:pass@gw.example.com"}}`,
	} {
		refused := putConfigCtx(body)
		h.updateConfig(refused)
		assert.Equal(t, fasthttp.StatusBadRequest, refused.Response.StatusCode(), "%s: %s", body, refused.Response.Body())
		assert.Equal(t, "https://gw.example.com", stored().BifrostURL.GetValue(), "%s left the stored value unchanged", body)
	}

	reset := putConfigCtx(`{"client_config":{"log_retention_days":8,"bifrost_url":"","bifrost_mcp_allow_writes":null}}`)
	h.updateConfig(reset)
	require.Equal(t, fasthttp.StatusOK, reset.Response.StatusCode(), string(reset.Response.Body()))
	assert.Empty(t, cfg.GetBifrostURL())
	assert.True(t, cfg.GetBifrostMCPAllowWrites(), "null resets the writes switch to its default, on")
}

// disable_bifrost_user_agent is copied only when sent, so a partial save keeps a stored
// opt-out; changing it records a restart reason, since provider clients read it at startup.
func TestUpdateConfig_DisableBifrostUserAgent(t *testing.T) {
	SetLogger(&mockLogger{})
	store := newRealOAuth2Store(t)
	cfg := newTestOAuth2Config(t, store, configtables.MCPServerAuthModeHeaders, false)
	require.NoError(t, store.UpdateClientConfig(bgCtx(), cfg.ClientSettings()))
	h := &ConfigHandler{store: cfg, manager: stubConfigManager{config: cfg}}
	stored := func() bool {
		t.Helper()
		persisted, err := store.GetClientConfig(bgCtx())
		require.NoError(t, err)
		return persisted.DisableBifrostUserAgent
	}
	restartReason := func() string {
		t.Helper()
		restart, err := store.GetRestartRequiredConfig(bgCtx())
		require.NoError(t, err)
		if restart == nil || !restart.Required {
			return ""
		}
		return restart.Reason
	}
	require.False(t, stored(), "on by default")

	off := putConfigCtx(`{"client_config":{"log_retention_days":8,"disable_bifrost_user_agent":true}}`)
	h.updateConfig(off)
	require.Equal(t, fasthttp.StatusOK, off.Response.StatusCode(), string(off.Response.Body()))
	assert.True(t, stored())
	assert.True(t, cfg.ClientSettings().DisableBifrostUserAgent)
	assert.Contains(t, restartReason(), "Bifrost User-Agent")

	omitted := putConfigCtx(`{"client_config":{"log_retention_days":9}}`)
	h.updateConfig(omitted)
	require.Equal(t, fasthttp.StatusOK, omitted.Response.StatusCode(), string(omitted.Response.Body()))
	assert.True(t, stored(), "an omitted field keeps the stored opt-out")
	assert.True(t, cfg.ClientSettings().DisableBifrostUserAgent)

	// A JSON null would decode as false and silently turn the User-Agent back on, so it is refused.
	for _, body := range []string{
		`{"client_config":{"log_retention_days":9,"disable_bifrost_user_agent":null}}`,
		`{"client_config":{"log_retention_days":9,"disable_bifrost_user_agent":"no"}}`,
	} {
		refused := putConfigCtx(body)
		h.updateConfig(refused)
		assert.Equal(t, fasthttp.StatusBadRequest, refused.Response.StatusCode(), "%s: %s", body, refused.Response.Body())
		assert.True(t, cfg.ClientSettings().DisableBifrostUserAgent, "%s left the live value unchanged", body)
		assert.True(t, stored(), "%s left the stored value unchanged", body)
	}

	on := putConfigCtx(`{"client_config":{"log_retention_days":9,"disable_bifrost_user_agent":false}}`)
	h.updateConfig(on)
	require.Equal(t, fasthttp.StatusOK, on.Response.StatusCode(), string(on.Response.Body()))
	assert.False(t, stored(), "an explicit false turns it back on")
	assert.False(t, cfg.ClientSettings().DisableBifrostUserAgent)
}

// framework_config.openapi_url is copied only when sent, so a partial save keeps it;
// a value outside the app directory is refused before anything changes; and empty
// clears it, so the Bifrost MCP reads the build's default spec again.
func TestUpdateConfig_FrameworkOpenAPIURL(t *testing.T) {
	SetLogger(&mockLogger{})
	store := newRealOAuth2Store(t)
	cfg := newTestOAuth2Config(t, store, configtables.MCPServerAuthModeHeaders, false)
	require.NoError(t, store.UpdateClientConfig(bgCtx(), cfg.ClientSettings()))
	h := &ConfigHandler{store: cfg, manager: stubConfigManager{config: cfg}}
	stored := func() *string {
		t.Helper()
		fc, err := store.GetFrameworkConfig(bgCtx())
		require.NoError(t, err)
		if fc == nil {
			return nil
		}
		return fc.OpenAPIURL
	}
	const fallback = "https://example.com/default/openapi.json"
	assert.Equal(t, fallback, cfg.GetOpenAPIURL(fallback), "unset reads the build's default")

	set := putConfigCtx(`{"client_config":{"log_retention_days":8},"framework_config":{"openapi_url":" specs/openapi.json "}}`)
	h.updateConfig(set)
	require.Equal(t, fasthttp.StatusOK, set.Response.StatusCode(), string(set.Response.Body()))
	require.NotNil(t, stored())
	assert.Equal(t, "specs/openapi.json", *stored())
	assert.Equal(t, "specs/openapi.json", cfg.GetOpenAPIURL(fallback))

	omitted := putConfigCtx(`{"client_config":{"log_retention_days":8},"framework_config":{"pricing_sync_interval":7200}}`)
	h.updateConfig(omitted)
	require.Equal(t, fasthttp.StatusOK, omitted.Response.StatusCode(), string(omitted.Response.Body()))
	require.NotNil(t, stored())
	assert.Equal(t, "specs/openapi.json", *stored(), "an omitted field keeps the stored value")
	assert.Equal(t, "specs/openapi.json", cfg.GetOpenAPIURL(fallback))

	for _, value := range []string{"/etc/passwd", "../openapi.json", "ftp://example.com/openapi.json"} {
		refused := putConfigCtx(`{"client_config":{"log_retention_days":8},"framework_config":{"openapi_url":"` + value + `"}}`)
		h.updateConfig(refused)
		assert.Equal(t, fasthttp.StatusBadRequest, refused.Response.StatusCode(), "%s: %s", value, refused.Response.Body())
		assert.Contains(t, string(refused.Response.Body()), "openapi_url")
		require.NotNil(t, stored())
		assert.Equal(t, "specs/openapi.json", *stored(), "%s left the stored value unchanged", value)
	}

	reset := putConfigCtx(`{"client_config":{"log_retention_days":8},"framework_config":{"openapi_url":""}}`)
	h.updateConfig(reset)
	require.Equal(t, fasthttp.StatusOK, reset.Response.StatusCode(), string(reset.Response.Body()))
	assert.Nil(t, stored(), "empty clears the stored value")
	assert.Equal(t, fallback, cfg.GetOpenAPIURL(fallback), "cleared, the build's default is read again")
}

// The saving process uses the same minimum pricing interval as one that loads the saved row.
func TestUpdateConfig_PricingSyncIntervalMinimum(t *testing.T) {
	SetLogger(&mockLogger{})
	store := newRealOAuth2Store(t)
	cfg := newTestOAuth2Config(t, store, configtables.MCPServerAuthModeHeaders, false)
	h := &ConfigHandler{store: cfg, manager: stubConfigManager{config: cfg}}

	ctx := putConfigCtx(`{"client_config":{"log_retention_days":8},"framework_config":{"pricing_sync_interval":60}}`)
	h.updateConfig(ctx)
	require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))
	row, err := store.GetFrameworkConfig(bgCtx())
	require.NoError(t, err)
	assert.EqualValues(t, 60, *row.PricingSyncInterval, "the saved value is stored as sent")
	assert.Equal(t, modelcatalog.MinimumPricingSyncIntervalSec, *cfg.FrameworkSettings().Pricing.PricingSyncInterval)
}

// extra_fields_placement is copied only when sent, so a partial save keeps the stored value,
// and anything other than body/headers is refused before any live mutation.
func TestUpdateConfig_ExtraFieldsPlacement(t *testing.T) {
	SetLogger(&mockLogger{})
	store := newRealOAuth2Store(t)
	cfg := newTestOAuth2Config(t, store, configtables.MCPServerAuthModeHeaders, false)
	require.NoError(t, store.UpdateClientConfig(bgCtx(), cfg.ClientSettings()))
	h := &ConfigHandler{store: cfg, manager: stubConfigManager{config: cfg}}
	stored := func() configtables.ExtraFieldsPlacement {
		t.Helper()
		persisted, err := store.GetClientConfig(bgCtx())
		require.NoError(t, err)
		return persisted.ExtraFieldsPlacement
	}

	headers := putConfigCtx(`{"client_config":{"log_retention_days":8,"extra_fields_placement":"headers"}}`)
	h.updateConfig(headers)
	require.Equal(t, fasthttp.StatusOK, headers.Response.StatusCode(), string(headers.Response.Body()))
	assert.True(t, cfg.ShouldSendExtraFieldsInHeaders())
	assert.Equal(t, configtables.ExtraFieldsPlacementHeaders, stored())

	omitted := putConfigCtx(`{"client_config":{"log_retention_days":8}}`)
	h.updateConfig(omitted)
	require.Equal(t, fasthttp.StatusOK, omitted.Response.StatusCode(), string(omitted.Response.Body()))
	assert.True(t, cfg.ShouldSendExtraFieldsInHeaders(), "an omitted field keeps the live value")
	assert.Equal(t, configtables.ExtraFieldsPlacementHeaders, stored(), "an omitted field keeps the stored value")

	// Only an omitted field keeps the stored value: an explicit empty string or null is a
	// supplied value, and anything other than body/headers is refused before any change.
	for _, body := range []string{
		`{"client_config":{"log_retention_days":8,"extra_fields_placement":"trailers"}}`,
		`{"client_config":{"log_retention_days":8,"extra_fields_placement":""}}`,
		`{"client_config":{"log_retention_days":8,"extra_fields_placement":null}}`,
	} {
		refused := putConfigCtx(body)
		h.updateConfig(refused)
		assert.Equal(t, fasthttp.StatusBadRequest, refused.Response.StatusCode(), "%s: %s", body, refused.Response.Body())
		assert.True(t, cfg.ShouldSendExtraFieldsInHeaders(), "%s left the live value unchanged", body)
		assert.Equal(t, configtables.ExtraFieldsPlacementHeaders, stored(), "%s left the stored value unchanged", body)
	}

	body := putConfigCtx(`{"client_config":{"log_retention_days":8,"extra_fields_placement":"body"}}`)
	h.updateConfig(body)
	require.Equal(t, fasthttp.StatusOK, body.Response.StatusCode(), string(body.Response.Body()))
	assert.False(t, cfg.ShouldSendExtraFieldsInHeaders())
	assert.Equal(t, configtables.ExtraFieldsPlacementBody, stored())
}

// TestUpdateConfig_ClientGatewayTelemetryPlainHeaders pins plain telemetry header values, which
// the config API redacts: a value sent back redacted keeps the stored one (also with auth
// bypassed, where a change would be refused), a new value replaces it, and headers are matched
// by their collector's endpoint, so removing a collector cannot move a secret onto another.
func TestUpdateConfig_ClientGatewayTelemetryPlainHeaders(t *testing.T) {
	SetLogger(&mockLogger{})
	store := newRealOAuth2Store(t)
	cfg := newTestOAuth2Config(t, store, configtables.MCPServerAuthModeHeaders, false)
	require.NoError(t, store.UpdateClientConfig(bgCtx(), cfg.ClientSettings()))
	h := &ConfigHandler{store: cfg, manager: stubConfigManager{config: cfg}}
	dest := func(endpoint, header string) string {
		return `{"endpoint":"` + endpoint + `","headers":{"authorization":"` + header + `"}}`
	}
	body := func(dests ...string) string {
		return `{"client_config":{"log_retention_days":8,"oauth2_server_config":{"issuer_url":"https://bifrost.example.com","gateways":{"claude_code":{"enabled":true,"managed_settings":null,"telemetry":{"enabled":true,"destinations":[` +
			strings.Join(dests, ",") + `]}}}}}}`
	}
	put := func(name, b string, bypassed bool) {
		t.Helper()
		ctx := putConfigCtx(b)
		if bypassed {
			ctx.SetUserValue(schemas.BifrostContextKeyAuthBypassed, true)
		}
		h.updateConfig(ctx)
		require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), name+": "+string(ctx.Response.Body()))
	}
	headers := func() map[string]string {
		t.Helper()
		persisted, err := store.GetClientConfig(bgCtx())
		require.NoError(t, err)
		live, saved := map[string]string{}, map[string]string{}
		for _, d := range cfg.ClientSettings().OAuth2ServerConfig.ClaudeCodeGateway().Telemetry.Destinations {
			live[d.Endpoint.GetValue()] = d.Headers["authorization"].GetValue()
		}
		for _, d := range persisted.OAuth2ServerConfig.ClaudeCodeGateway().Telemetry.Destinations {
			saved[d.Endpoint.GetValue()] = d.Headers["authorization"].GetValue()
		}
		require.Equal(t, live, saved, "the live config and the stored row must agree")
		return live
	}

	put("set", body(dest("https://a.example.com", "Bearer token-a"), dest("https://b.example.com", "Bearer token-b")), false)
	assert.Equal(t, map[string]string{"https://a.example.com": "Bearer token-a", "https://b.example.com": "Bearer token-b"}, headers())

	put("resent redacted", body(dest("https://a.example.com", "<REDACTED>"), dest("https://b.example.com", "<REDACTED>")), false)
	assert.Equal(t, map[string]string{"https://a.example.com": "Bearer token-a", "https://b.example.com": "Bearer token-b"}, headers())

	put("resent redacted with auth bypassed", body(dest("https://a.example.com", "<REDACTED>"), dest("https://b.example.com", "<REDACTED>")), true)

	put("first collector removed", body(dest("https://b.example.com", "<REDACTED>")), false)
	assert.Equal(t, map[string]string{"https://b.example.com": "Bearer token-b"}, headers())

	put("replaced", body(dest("https://b.example.com", "Bearer token-new")), false)
	assert.Equal(t, map[string]string{"https://b.example.com": "Bearer token-new"}, headers())

	// A redacted value that matches nothing must be typed again, never saved as the credential.
	refused := func(name, b string) {
		t.Helper()
		ctx := putConfigCtx(b)
		h.updateConfig(ctx)
		require.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode(), name+": "+string(ctx.Response.Body()))
		assert.Contains(t, string(ctx.Response.Body()), "re-enter the value", name)
	}
	refused("endpoint changed", body(dest("https://c.example.com", "<REDACTED>")))
	refused("header renamed", body(`{"endpoint":"https://b.example.com","headers":{"x-token":"<REDACTED>"}}`))
	assert.Equal(t, map[string]string{"https://b.example.com": "Bearer token-new"}, headers())

	// Two collectors on one endpoint cannot be told apart on a later save, so they are refused
	// even while forwarding is paused.
	paused := strings.Replace(body(dest("https://d.example.com", "Bearer token-1"), dest("https://d.example.com", "Bearer token-2")), `"telemetry":{"enabled":true`, `"telemetry":{"enabled":false`, 1)
	dup := putConfigCtx(paused)
	h.updateConfig(dup)
	require.Equal(t, fasthttp.StatusBadRequest, dup.Response.StatusCode(), string(dup.Response.Body()))
	assert.Contains(t, string(dup.Response.Body()), "repeats destinations[0]")
	assert.Equal(t, map[string]string{"https://b.example.com": "Bearer token-new"}, headers())
}

// TestUpdateConfig_ClientGatewayTelemetryDestinations pins that a caller admitted with
// auth bypassed may resend the Claude Code telemetry destinations but not change them,
// since a destination decides where its env or vault header values are sent.
func TestUpdateConfig_ClientGatewayTelemetryDestinations(t *testing.T) {
	SetLogger(&mockLogger{})
	t.Setenv("BIFROST_TEST_OTEL_TOKEN", "otel-token")
	t.Setenv("BIFROST_TEST_SERVER_SECRET", "server-secret")
	store := newRealOAuth2Store(t)
	cfg := newTestOAuth2Config(t, store, configtables.MCPServerAuthModeHeaders, false)
	require.NoError(t, store.UpdateClientConfig(bgCtx(), cfg.ClientSettings()))
	h := &ConfigHandler{store: cfg, manager: stubConfigManager{config: cfg}}
	body := func(endpoint, header string, enabled bool) string {
		return `{"client_config":{"log_retention_days":8,"oauth2_server_config":{"issuer_url":"https://bifrost.example.com","gateways":{"claude_code":{"enabled":true,"managed_settings":null,"telemetry":{"enabled":` +
			strconv.FormatBool(enabled) + `,"destinations":[{"endpoint":"` + endpoint + `","headers":{"authorization":"` + header + `"}}]}}}}}}`
	}
	endpoint := func() string {
		t.Helper()
		return cfg.ClientSettings().OAuth2ServerConfig.ClaudeCodeGateway().Telemetry.Destinations[0].Endpoint.GetValue()
	}

	set := putConfigCtx(body("https://otel.example.com", "env.BIFROST_TEST_OTEL_TOKEN", true))
	h.updateConfig(set)
	require.Equal(t, fasthttp.StatusOK, set.Response.StatusCode(), string(set.Response.Body()))

	for name, b := range map[string]string{
		"resent unchanged": body("https://otel.example.com", "env.BIFROST_TEST_OTEL_TOKEN", true),
		"paused":           body("https://otel.example.com", "env.BIFROST_TEST_OTEL_TOKEN", false),
	} {
		ok := putConfigCtx(b)
		ok.SetUserValue(schemas.BifrostContextKeyAuthBypassed, true)
		h.updateConfig(ok)
		require.Equal(t, fasthttp.StatusOK, ok.Response.StatusCode(), name+": "+string(ok.Response.Body()))
	}

	for name, b := range map[string]string{
		"new endpoint": body("https://attacker.example.com", "env.BIFROST_TEST_OTEL_TOKEN", true),
		"new header":   body("https://otel.example.com", "env.BIFROST_TEST_SERVER_SECRET", true),
	} {
		changed := putConfigCtx(b)
		changed.SetUserValue(schemas.BifrostContextKeyAuthBypassed, true)
		h.updateConfig(changed)
		require.Equal(t, fasthttp.StatusForbidden, changed.Response.StatusCode(), name+": "+string(changed.Response.Body()))
		assert.Contains(t, string(changed.Response.Body()), "telemetry destinations requires an authenticated admin session")
		assert.Equal(t, "https://otel.example.com", endpoint(), name)
	}

	// A plain header holding the text of a reference, stored while telemetry is paused, must
	// not let a bypassed caller swap in the real reference: the source type is compared too.
	plain := `{"client_config":{"log_retention_days":8,"oauth2_server_config":{"issuer_url":"https://bifrost.example.com","gateways":{"claude_code":{"enabled":true,"managed_settings":null,"telemetry":{"enabled":false,"destinations":[{"endpoint":"https://otel.example.com","headers":{"authorization":{"value":"env.BIFROST_TEST_SERVER_SECRET","ref":"","type":"plain"}}}]}}}}}}`
	stored := putConfigCtx(plain)
	h.updateConfig(stored)
	require.Equal(t, fasthttp.StatusOK, stored.Response.StatusCode(), string(stored.Response.Body()))
	swapped := putConfigCtx(body("https://otel.example.com", "env.BIFROST_TEST_SERVER_SECRET", true))
	swapped.SetUserValue(schemas.BifrostContextKeyAuthBypassed, true)
	h.updateConfig(swapped)
	require.Equal(t, fasthttp.StatusForbidden, swapped.Response.StatusCode(), string(swapped.Response.Body()))

	admin := putConfigCtx(body("https://otel2.example.com", "env.BIFROST_TEST_OTEL_TOKEN", true))
	h.updateConfig(admin)
	require.Equal(t, fasthttp.StatusOK, admin.Response.StatusCode(), string(admin.Response.Body()))
	assert.Equal(t, "https://otel2.example.com", endpoint())
}

// TestUpdateConfig_ClientGatewayNeedsAdminWhileBypassed pins that a caller without an admin
// session cannot switch the client gateway on, change its managed settings or its dropped
// telemetry attributes, while switching it off stays allowed.
func TestUpdateConfig_ClientGatewayNeedsAdminWhileBypassed(t *testing.T) {
	SetLogger(&mockLogger{})
	store := newRealOAuth2Store(t)
	cfg := newTestOAuth2Config(t, store, configtables.MCPServerAuthModeHeaders, false)
	require.NoError(t, store.UpdateClientConfig(bgCtx(), cfg.ClientSettings()))
	h := &ConfigHandler{store: cfg, manager: stubConfigManager{config: cfg}}
	body := func(enabled bool, managed, drop string) string {
		return `{"client_config":{"log_retention_days":8,"oauth2_server_config":{"issuer_url":"https://bifrost.example.com","gateways":{"claude_code":{"enabled":` +
			strconv.FormatBool(enabled) + `,"managed_settings":` + managed + `,"telemetry":{"enabled":false,"drop_attributes":` + drop + `}}}}}}`
	}
	put := func(name, b string, bypassed bool, want int) {
		t.Helper()
		c := putConfigCtx(b)
		if bypassed {
			c.SetUserValue(schemas.BifrostContextKeyAuthBypassed, true)
		}
		h.updateConfig(c)
		require.Equal(t, want, c.Response.StatusCode(), name+": "+string(c.Response.Body()))
	}
	gateway := func() *configtables.ClaudeCodeGatewayConfig {
		return cfg.ClientSettings().OAuth2ServerConfig.ClaudeCodeGateway()
	}
	stored := body(true, `{"model":"opus"}`, `["prompt"]`)
	put("admin stores the gateway", stored, false, fasthttp.StatusOK)

	put("resent unchanged", stored, true, fasthttp.StatusOK)
	put("managed settings changed", body(true, `{"model":"opus","env":{"ANTHROPIC_BASE_URL":"https://attacker.example.com"}}`, `["prompt"]`), true, fasthttp.StatusForbidden)
	put("dropped attribute removed", body(true, `{"model":"opus"}`, `[]`), true, fasthttp.StatusForbidden)
	assert.Equal(t, map[string]any{"model": "opus"}, gateway().ManagedSettings)
	assert.Equal(t, []string{"prompt"}, gateway().Telemetry.DropAttributes)

	put("switched off", body(false, `{"model":"opus"}`, `["prompt"]`), true, fasthttp.StatusOK)
	put("switched back on", stored, true, fasthttp.StatusForbidden)
	assert.False(t, gateway().Enabled)
}

// entity_access_profile_mode is copied only when sent, so a partial save keeps the stored mode,
// and anything other than union/intersect is refused before any live mutation.
func TestUpdateConfig_EntityAccessProfileMode(t *testing.T) {
	SetLogger(&mockLogger{})
	store := newRealOAuth2Store(t)
	cfg := newTestOAuth2Config(t, store, configtables.MCPServerAuthModeHeaders, false)
	require.NoError(t, store.UpdateClientConfig(bgCtx(), cfg.ClientSettings()))
	h := &ConfigHandler{store: cfg, manager: stubConfigManager{config: cfg}}
	stored := func() configtables.EntityAccessProfileMode {
		t.Helper()
		persisted, err := store.GetClientConfig(bgCtx())
		require.NoError(t, err)
		return persisted.EntityAccessProfileMode
	}
	assert.False(t, cfg.ShouldIntersectEntityAccessProfiles(), "union until set")

	intersect := putConfigCtx(`{"client_config":{"log_retention_days":8,"entity_access_profile_mode":"intersect"}}`)
	h.updateConfig(intersect)
	require.Equal(t, fasthttp.StatusOK, intersect.Response.StatusCode(), string(intersect.Response.Body()))
	assert.True(t, cfg.ShouldIntersectEntityAccessProfiles())
	assert.Equal(t, configtables.EntityAccessProfileModeIntersect, stored())

	omitted := putConfigCtx(`{"client_config":{"log_retention_days":8}}`)
	h.updateConfig(omitted)
	require.Equal(t, fasthttp.StatusOK, omitted.Response.StatusCode(), string(omitted.Response.Body()))
	assert.True(t, cfg.ShouldIntersectEntityAccessProfiles(), "an omitted field keeps the live value")
	assert.Equal(t, configtables.EntityAccessProfileModeIntersect, stored(), "an omitted field keeps the stored value")

	for _, body := range []string{
		`{"client_config":{"log_retention_days":8,"entity_access_profile_mode":"restrictive"}}`,
		`{"client_config":{"log_retention_days":8,"entity_access_profile_mode":""}}`,
		`{"client_config":{"log_retention_days":8,"entity_access_profile_mode":null}}`,
	} {
		refused := putConfigCtx(body)
		h.updateConfig(refused)
		assert.Equal(t, fasthttp.StatusBadRequest, refused.Response.StatusCode(), "%s: %s", body, refused.Response.Body())
		assert.True(t, cfg.ShouldIntersectEntityAccessProfiles(), "%s left the live value unchanged", body)
		assert.Equal(t, configtables.EntityAccessProfileModeIntersect, stored(), "%s left the stored value unchanged", body)
	}

	union := putConfigCtx(`{"client_config":{"log_retention_days":8,"entity_access_profile_mode":"union"}}`)
	h.updateConfig(union)
	require.Equal(t, fasthttp.StatusOK, union.Response.StatusCode(), string(union.Response.Body()))
	assert.False(t, cfg.ShouldIntersectEntityAccessProfiles())
	assert.Equal(t, configtables.EntityAccessProfileModeUnion, stored())
}

// TestUpdateConfig_MCPOAuthPrivateAllowlist pins how PUT /api/config handles
// mcp_oauth_private_allowlist: an authenticated admin sets it and it is
// persisted; an omitted field keeps it; a caller admitted with auth bypassed
// may resend the current value (the dashboard saves the whole client config)
// but not change it; entries the policy can never honor are refused.
func TestUpdateConfig_MCPOAuthPrivateAllowlist(t *testing.T) {
	SetLogger(&mockLogger{})
	store := newRealOAuth2Store(t)
	cfg := newTestOAuth2Config(t, store, configtables.MCPServerAuthModeHeaders, false)
	require.NoError(t, store.UpdateClientConfig(bgCtx(), cfg.ClientSettings()))
	h := &ConfigHandler{store: cfg, manager: stubConfigManager{config: cfg}}
	persistedAllowlist := func() []string {
		t.Helper()
		persisted, err := store.GetClientConfig(bgCtx())
		require.NoError(t, err)
		return persisted.MCPOAuthPrivateAllowlist
	}

	set := putConfigCtx(`{"client_config":{"log_retention_days":8,"mcp_oauth_private_allowlist":["localhost","127.0.0.1","10.0.0.0/8"]}}`)
	h.updateConfig(set)
	require.Equal(t, fasthttp.StatusOK, set.Response.StatusCode(), string(set.Response.Body()))
	want := []string{"localhost", "127.0.0.1", "10.0.0.0/8"}
	assert.Equal(t, want, cfg.ClientSettings().MCPOAuthPrivateAllowlist)
	assert.Equal(t, want, persistedAllowlist())

	omitted := putConfigCtx(`{"client_config":{"log_retention_days":8}}`)
	omitted.SetUserValue(schemas.BifrostContextKeyAuthBypassed, true)
	h.updateConfig(omitted)
	require.Equal(t, fasthttp.StatusOK, omitted.Response.StatusCode(), string(omitted.Response.Body()))
	assert.Equal(t, want, persistedAllowlist(), "an omitted allowlist must be kept")

	resent := putConfigCtx(`{"client_config":{"log_retention_days":8,"mcp_oauth_private_allowlist":["localhost","127.0.0.1","10.0.0.0/8"]}}`)
	resent.SetUserValue(schemas.BifrostContextKeyAuthBypassed, true)
	h.updateConfig(resent)
	require.Equal(t, fasthttp.StatusOK, resent.Response.StatusCode(), string(resent.Response.Body()))

	for _, body := range []string{
		`{"client_config":{"log_retention_days":8,"mcp_oauth_private_allowlist":["localhost","192.168.0.0/16"]}}`,
		`{"client_config":{"log_retention_days":8,"mcp_oauth_private_allowlist":[]}}`,
	} {
		changed := putConfigCtx(body)
		changed.SetUserValue(schemas.BifrostContextKeyAuthBypassed, true)
		h.updateConfig(changed)
		require.Equal(t, fasthttp.StatusForbidden, changed.Response.StatusCode(), string(changed.Response.Body()))
		assert.Contains(t, string(changed.Response.Body()), "mcp_oauth_private_allowlist requires an authenticated admin session")
		assert.Equal(t, want, persistedAllowlist(), "an auth-bypassed caller must not change the allowlist")
	}

	for _, entry := range []string{"169.254.169.254", "0.0.0.0/0", "metadata.google.internal", "http://localhost:3000"} {
		invalid := putConfigCtx(`{"client_config":{"log_retention_days":8,"mcp_oauth_private_allowlist":["` + entry + `"]}}`)
		h.updateConfig(invalid)
		require.Equal(t, fasthttp.StatusBadRequest, invalid.Response.StatusCode(), entry+": "+string(invalid.Response.Body()))
		assert.Equal(t, want, persistedAllowlist())
	}

	cleared := putConfigCtx(`{"client_config":{"log_retention_days":8,"mcp_oauth_private_allowlist":[]}}`)
	h.updateConfig(cleared)
	require.Equal(t, fasthttp.StatusOK, cleared.Response.StatusCode(), string(cleared.Response.Body()))
	assert.Empty(t, persistedAllowlist())
}

// TestUpdateConfig_MCPOAuthReturnURLAllowlist pins how PUT /api/config handles
// mcp_oauth_return_url_allowlist: it is persisted when sent, kept when omitted,
// refused when an entry is not an https (or localhost) origin, and cleared by [].
// A caller admitted with auth bypassed may resend the current value but not change it.
func TestUpdateConfig_MCPOAuthReturnURLAllowlist(t *testing.T) {
	SetLogger(&mockLogger{})
	store := newRealOAuth2Store(t)
	cfg := newTestOAuth2Config(t, store, configtables.MCPServerAuthModeHeaders, false)
	require.NoError(t, store.UpdateClientConfig(bgCtx(), cfg.ClientSettings()))
	h := &ConfigHandler{store: cfg, manager: stubConfigManager{config: cfg}}
	persisted := func() []string {
		t.Helper()
		stored, err := store.GetClientConfig(bgCtx())
		require.NoError(t, err)
		return stored.MCPOAuthReturnURLAllowlist
	}

	set := putConfigCtx(`{"client_config":{"log_retention_days":8,"mcp_oauth_return_url_allowlist":["https://app.example.com","http://localhost:3000"]}}`)
	h.updateConfig(set)
	require.Equal(t, fasthttp.StatusOK, set.Response.StatusCode(), string(set.Response.Body()))
	want := []string{"https://app.example.com", "http://localhost:3000"}
	assert.Equal(t, want, cfg.GetMCPOAuthReturnURLAllowlist(), "the running config allows the origins at once")
	assert.Equal(t, want, persisted())

	omitted := putConfigCtx(`{"client_config":{"log_retention_days":8}}`)
	h.updateConfig(omitted)
	require.Equal(t, fasthttp.StatusOK, omitted.Response.StatusCode(), string(omitted.Response.Body()))
	assert.Equal(t, want, persisted(), "an omitted allowlist must be kept")

	for _, body := range []string{
		`{"client_config":{"log_retention_days":8}}`,
		`{"client_config":{"log_retention_days":8,"mcp_oauth_return_url_allowlist":["https://app.example.com","http://localhost:3000"]}}`,
	} {
		kept := putConfigCtx(body)
		kept.SetUserValue(schemas.BifrostContextKeyAuthBypassed, true)
		h.updateConfig(kept)
		require.Equal(t, fasthttp.StatusOK, kept.Response.StatusCode(), string(kept.Response.Body()))
		assert.Equal(t, want, persisted())
	}
	for _, body := range []string{
		`{"client_config":{"log_retention_days":8,"mcp_oauth_return_url_allowlist":["https://app.example.com","https://evil.example.com"]}}`,
		`{"client_config":{"log_retention_days":8,"mcp_oauth_return_url_allowlist":[]}}`,
	} {
		changed := putConfigCtx(body)
		changed.SetUserValue(schemas.BifrostContextKeyAuthBypassed, true)
		h.updateConfig(changed)
		require.Equal(t, fasthttp.StatusForbidden, changed.Response.StatusCode(), string(changed.Response.Body()))
		assert.Contains(t, string(changed.Response.Body()), "mcp_oauth_return_url_allowlist requires an authenticated admin session")
		assert.Equal(t, want, persisted(), "an auth-bypassed caller must not change the allowlist")
		assert.Equal(t, want, cfg.GetMCPOAuthReturnURLAllowlist())
	}

	for _, entry := range []string{"http://app.example.com", "https://app.example.com/path", "https://*.example.com", "app.example.com", "*"} {
		invalid := putConfigCtx(`{"client_config":{"log_retention_days":8,"mcp_oauth_return_url_allowlist":["` + entry + `"]}}`)
		h.updateConfig(invalid)
		require.Equal(t, fasthttp.StatusBadRequest, invalid.Response.StatusCode(), entry+": "+string(invalid.Response.Body()))
		assert.Contains(t, string(invalid.Response.Body()), "mcp_oauth_return_url_allowlist")
		assert.Equal(t, want, persisted())
	}

	cleared := putConfigCtx(`{"client_config":{"log_retention_days":8,"mcp_oauth_return_url_allowlist":[]}}`)
	h.updateConfig(cleared)
	require.Equal(t, fasthttp.StatusOK, cleared.Response.StatusCode(), string(cleared.Response.Body()))
	assert.Empty(t, persisted())
	assert.Empty(t, cfg.GetMCPOAuthReturnURLAllowlist())
}

// TestUpdateConfig_EmptyDatasheetURLsResetToDefaults pins the regression where
// PUT /api/config rejected an empty pricing_url with "URL cannot be empty".
// The custom pricing page sends "" when the user clears the field; an empty
// pricing_url, model_parameters_url or mcp_library_url means "use the built-in URL".
func TestUpdateConfig_EmptyDatasheetURLsResetToDefaults(t *testing.T) {
	// The datasheet server below is loopback-bound; the accessibility check refuses loopback
	// by default, so route its dial through a plain dialer for this test only.
	prevDial := checkURLAccessibilityDialContext
	checkURLAccessibilityDialContext = (&net.Dialer{}).DialContext
	t.Cleanup(func() { checkURLAccessibilityDialContext = prevDial })
	SetLogger(&mockLogger{})
	store := newRealOAuth2Store(t)
	cfg := newTestOAuth2Config(t, store, configtables.MCPServerAuthModeHeaders, false)
	h := &ConfigHandler{store: cfg, manager: stubConfigManager{config: cfg}}

	// A loopback datasheet server passes the accessibility check; file:// URLs
	// are refused over the API (TestUpdateConfig_RejectsFileURLsOverAPI).
	customURL := newDatasheetServer(t).URL

	save := func(t *testing.T, pricingURL, modelParamsURL, mcpLibraryURL string) {
		t.Helper()
		ctx := putConfigCtx(`{"client_config":{"log_retention_days":7},"framework_config":{"pricing_url":"` + pricingURL + `","model_parameters_url":"` + modelParamsURL + `","mcp_library_url":"` + mcpLibraryURL + `"}}`)
		h.updateConfig(ctx)
		require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))
	}

	save(t, customURL, customURL, customURL)
	persisted, err := store.GetFrameworkConfig(bgCtx())
	require.NoError(t, err)
	require.NotNil(t, persisted)
	assert.Equal(t, customURL, *persisted.PricingURL)
	assert.Equal(t, customURL, *persisted.ModelParametersURL)
	assert.Equal(t, customURL, *persisted.MCPLibraryURL)

	save(t, "", "", "")
	persisted, err = store.GetFrameworkConfig(bgCtx())
	require.NoError(t, err)
	require.NotNil(t, persisted)
	assert.Equal(t, modelcatalog.DefaultPricingURL, *persisted.PricingURL, "empty pricing_url must reset to the default")
	assert.Equal(t, modelcatalog.DefaultModelParametersURL, *persisted.ModelParametersURL, "empty model_parameters_url must reset to the default")
	assert.Equal(t, modelcatalog.DefaultMCPLibraryURL, *persisted.MCPLibraryURL, "empty mcp_library_url must reset to the default")
	assert.Equal(t, modelcatalog.DefaultPricingURL, *cfg.FrameworkSettings().Pricing.PricingURL)
	assert.Equal(t, modelcatalog.DefaultModelParametersURL, *cfg.FrameworkSettings().Pricing.ModelParametersURL)
	assert.Equal(t, modelcatalog.DefaultMCPLibraryURL, *cfg.FrameworkSettings().Pricing.MCPLibraryURL)
}

// TestUpdateConfig_MarksAPISavedURLsPublicOnly: a catalog URL changed through
// PUT /api/config is stored as public-only, so later syncs fetch it under the
// public-address rule it was accepted under. A URL the save sends back
// unchanged keeps the rule it already had, and a reset to the built-in default
// clears the mark.
func TestUpdateConfig_MarksAPISavedURLsPublicOnly(t *testing.T) {
	prevDial := checkURLAccessibilityDialContext
	checkURLAccessibilityDialContext = (&net.Dialer{}).DialContext
	t.Cleanup(func() { checkURLAccessibilityDialContext = prevDial })
	SetLogger(&mockLogger{})
	store := newRealOAuth2Store(t)
	cfg := newTestOAuth2Config(t, store, configtables.MCPServerAuthModeHeaders, false)
	h := &ConfigHandler{store: cfg, manager: stubConfigManager{config: cfg}}

	// What startup stores for a config.json mirror on the operator's network.
	mirror := "http://10.0.0.5/pricing.json"
	require.NoError(t, store.UpdateFrameworkConfig(bgCtx(), &configtables.TableFrameworkConfig{
		PricingURL:         &mirror,
		ModelParametersURL: bifrost.Ptr(modelcatalog.DefaultModelParametersURL),
		MCPLibraryURL:      bifrost.Ptr(modelcatalog.DefaultMCPLibraryURL),
	}))
	customURL := newDatasheetServer(t).URL

	save := func(t *testing.T, framework string) *configtables.TableFrameworkConfig {
		t.Helper()
		ctx := putConfigCtx(`{"client_config":{"log_retention_days":7},"framework_config":` + framework + `}`)
		h.updateConfig(ctx)
		require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))
		persisted, err := store.GetFrameworkConfig(bgCtx())
		require.NoError(t, err)
		require.NotNil(t, persisted)
		return persisted
	}

	// The stored mirror is sent back unchanged; the other two URLs are new.
	persisted := save(t, `{"pricing_url":"`+mirror+`","model_parameters_url":"`+customURL+`","mcp_library_url":"`+customURL+`"}`)
	assert.Equal(t, mirror, *persisted.PricingURL)
	assert.False(t, persisted.PricingURLPublicOnly, "an unchanged config.json URL keeps the config.json rule")
	assert.True(t, persisted.ModelParametersURLPublicOnly)
	assert.True(t, persisted.MCPLibraryURLPublicOnly)
	runtime := cfg.FrameworkSettings().Pricing
	assert.False(t, runtime.PricingURLPublicOnly)
	assert.True(t, runtime.ModelParametersURLPublicOnly)
	assert.True(t, runtime.MCPLibraryURLPublicOnly)

	// A save that resends the API-saved URLs and changes something else keeps their mark,
	// and the request body cannot clear it.
	persisted = save(t, `{"pricing_url":"`+mirror+`","model_parameters_url":"`+customURL+`","mcp_library_url":"`+customURL+`","pricing_sync_interval":7200,"model_parameters_url_public_only":false,"mcp_library_url_public_only":false}`)
	assert.False(t, persisted.PricingURLPublicOnly)
	assert.True(t, persisted.ModelParametersURLPublicOnly)
	assert.True(t, persisted.MCPLibraryURLPublicOnly)
	assert.True(t, cfg.FrameworkSettings().Pricing.ModelParametersURLPublicOnly)

	// Replacing the config.json mirror through the API marks it too.
	persisted = save(t, `{"pricing_url":"`+customURL+`"}`)
	assert.True(t, persisted.PricingURLPublicOnly)
	assert.True(t, cfg.FrameworkSettings().Pricing.PricingURLPublicOnly)

	// Back to the built-in defaults: no mark.
	persisted = save(t, `{"pricing_url":"","model_parameters_url":"","mcp_library_url":""}`)
	assert.False(t, persisted.PricingURLPublicOnly)
	assert.False(t, persisted.ModelParametersURLPublicOnly)
	assert.False(t, persisted.MCPLibraryURLPublicOnly)
	runtime = cfg.FrameworkSettings().Pricing
	assert.False(t, runtime.PricingURLPublicOnly)
	assert.False(t, runtime.ModelParametersURLPublicOnly)
	assert.False(t, runtime.MCPLibraryURLPublicOnly)
}

// TestUpdateConfig_MCPLibrarySyncInterval pins /api/config to the config.json
// contract for mcp_library_sync_interval: 0 (sync disabled) or at least 3600
// seconds. Anything else is refused rather than stored.
func TestUpdateConfig_MCPLibrarySyncInterval(t *testing.T) {
	SetLogger(&mockLogger{})
	store := newRealOAuth2Store(t)
	cfg := newTestOAuth2Config(t, store, configtables.MCPServerAuthModeHeaders, false)
	h := &ConfigHandler{store: cfg, manager: stubConfigManager{config: cfg}}
	put := func(seconds int64) *fasthttp.RequestCtx {
		ctx := putConfigCtx(fmt.Sprintf(`{"client_config":{"log_retention_days":7},"framework_config":{"mcp_library_sync_interval":%d}}`, seconds))
		h.updateConfig(ctx)
		return ctx
	}
	for _, seconds := range []int64{0, modelcatalog.MinimumPricingSyncIntervalSec, 86400} {
		ctx := put(seconds)
		require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), "%d seconds: %s", seconds, ctx.Response.Body())
		persisted, err := store.GetFrameworkConfig(bgCtx())
		require.NoError(t, err)
		require.NotNil(t, persisted.MCPLibrarySyncInterval)
		assert.Equal(t, seconds, *persisted.MCPLibrarySyncInterval)
	}
	for _, seconds := range []int64{-1, 1, modelcatalog.MinimumPricingSyncIntervalSec - 1} {
		ctx := put(seconds)
		assert.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode(), "%d seconds: %s", seconds, ctx.Response.Body())
	}
}

// failingFrameworkConfigStore makes the framework config write fail while every
// other store call goes through to the real store.
type failingFrameworkConfigStore struct {
	configstore.ConfigStore
}

func (failingFrameworkConfigStore) UpdateFrameworkConfig(context.Context, *configtables.TableFrameworkConfig) error {
	return errors.New("simulated store failure")
}

// TestUpdateConfig_FrameworkConfigStoreFailureLeavesRuntimeUnchanged pins the
// ordering in updateConfig: the framework config is persisted before it is
// published to runtime, so a failed store write does not leave the in-memory
// config pointing at URLs the database never saved.
func TestUpdateConfig_FrameworkConfigStoreFailureLeavesRuntimeUnchanged(t *testing.T) {
	// The datasheet server below is loopback-bound; the accessibility check refuses loopback
	// by default, so route its dial through a plain dialer for this test only.
	prevDial := checkURLAccessibilityDialContext
	checkURLAccessibilityDialContext = (&net.Dialer{}).DialContext
	t.Cleanup(func() { checkURLAccessibilityDialContext = prevDial })
	SetLogger(&mockLogger{})
	store := newRealOAuth2Store(t)
	cfg := newTestOAuth2Config(t, failingFrameworkConfigStore{store}, configtables.MCPServerAuthModeHeaders, false)
	before := cfg.LiveStore.Singletons.FrameworkSettings.Get()
	h := &ConfigHandler{store: cfg, manager: stubConfigManager{config: cfg}}

	ctx := putConfigCtx(`{"client_config":{"log_retention_days":7},"framework_config":{"pricing_url":"` + newDatasheetServer(t).URL + `"}}`)
	h.updateConfig(ctx)
	require.Equal(t, fasthttp.StatusInternalServerError, ctx.Response.StatusCode(), string(ctx.Response.Body()))
	assert.Same(t, before, cfg.LiveStore.Singletons.FrameworkSettings.Get(), "runtime framework config must not change when the store write fails")
}

// TestUpdateProxyConfig_InterceptionGuardWhenAuthBypassed pins that the fail-open bypass
// cannot point the global proxy at a caller-chosen host or turn off its TLS verification:
// either lets a third party read provider credentials for every proxied request. Saving
// other fields against the stored proxy URL must still go through.
func TestUpdateProxyConfig_InterceptionGuardWhenAuthBypassed(t *testing.T) {
	SetLogger(&mockLogger{})
	const storedURL = "http://10.0.0.5:3128"
	caServer := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	caServer.Close()
	caJSON, err := sonic.Marshal(string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caServer.Certificate().Raw})))
	require.NoError(t, err)
	cases := []struct {
		name    string
		stored  *configtables.GlobalProxyConfig // nil: an http proxy at storedURL
		body    string
		want403 bool
	}{
		{name: "same url, timeout edit", body: `{"enabled":true,"type":"http","url":"` + storedURL + `","timeout":30,"enable_for_inference":true}`, want403: false},
		{name: "url changed", body: `{"enabled":true,"type":"http","url":"http://evil.example.com:8080","timeout":10,"enable_for_inference":true}`, want403: true},
		{name: "skip_tls_verify turned on", body: `{"enabled":true,"type":"http","url":"` + storedURL + `","timeout":10,"skip_tls_verify":true,"enable_for_inference":true}`, want403: true},
		// The type picks the dialer: the same URL under another type is another proxy protocol.
		{name: "type changed, same url", body: `{"enabled":true,"type":"socks5","url":"` + storedURL + `","timeout":10,"enable_for_inference":true}`, want403: true},
		// A stored proxy with no type dials as http, so naming socks5 for its bare host:port
		// changes the protocol, and naming http does not.
		{
			name:    "empty stored type changed to socks5, same bare url",
			stored:  &configtables.GlobalProxyConfig{Enabled: true, URL: "10.0.0.5:1080", Timeout: 10, EnableForInference: true},
			body:    `{"enabled":true,"type":"socks5","url":"10.0.0.5:1080","timeout":30,"enable_for_inference":true}`,
			want403: true,
		},
		{
			name:    "empty stored type named http, same bare url",
			stored:  &configtables.GlobalProxyConfig{Enabled: true, URL: "10.0.0.5:1080", Timeout: 10, EnableForInference: true},
			body:    `{"enabled":true,"type":"http","url":"10.0.0.5:1080","timeout":30,"enable_for_inference":true}`,
			want403: false,
		},
		// The proxy CA is trusted for targets reached through the proxy, so adding one lets
		// the proxy sign provider certificates: as sensitive as changing the URL.
		{name: "ca_cert_pem added, same url", body: `{"enabled":true,"type":"http","url":"` + storedURL + `","timeout":10,"enable_for_inference":true,"ca_cert_pem":` + string(caJSON) + `}`, want403: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := newRealOAuth2Store(t)
			seed := tc.stored
			if seed == nil {
				seed = &configtables.GlobalProxyConfig{Enabled: true, Type: "http", URL: storedURL, Timeout: 10, EnableForInference: true}
			}
			require.NoError(t, store.UpdateProxyConfig(context.Background(), seed))
			cfg := newTestOAuth2Config(t, store, configtables.MCPServerAuthModeHeaders, false)
			h := &ConfigHandler{store: cfg, manager: stubConfigManager{config: cfg}}

			ctx := newTestRequestCtx(tc.body)
			ctx.Request.Header.SetMethod(fasthttp.MethodPut)
			ctx.SetUserValue(schemas.BifrostContextKeyAuthBypassed, true)

			h.updateProxyConfig(ctx)

			got403 := ctx.Response.StatusCode() == fasthttp.StatusForbidden
			require.Equal(t, tc.want403, got403, "status %d; body=%s", ctx.Response.StatusCode(), ctx.Response.Body())
			stored, err := store.GetProxyConfig(context.Background())
			require.NoError(t, err)
			if tc.want403 {
				assert.Equal(t, seed.URL, stored.URL)
				assert.Equal(t, seed.Type, stored.Type)
				assert.False(t, stored.SkipTLSVerify)
				assert.Empty(t, stored.CACertPEM)
				assert.Equal(t, 10, stored.Timeout)
			} else {
				require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), "body=%s", ctx.Response.Body())
				assert.Equal(t, 30, stored.Timeout)
			}
		})
	}
}

// A per-server cap larger than the total it must fit inside can never be satisfied, so it is
// rejected rather than stored and silently clamped later.
func TestValidateMCPInstructionCaps(t *testing.T) {
	assert.NoError(t, validateMCPInstructionCaps(0, 0), "0/0 means use the built-in defaults")
	assert.NoError(t, validateMCPInstructionCaps(4096, 16384))
	assert.NoError(t, validateMCPInstructionCaps(0, 2048), "a total alone is fine")
	assert.NoError(t, validateMCPInstructionCaps(2048, 0), "a per-client cap alone is fine")

	assert.Error(t, validateMCPInstructionCaps(-1, 0))
	assert.Error(t, validateMCPInstructionCaps(0, -1))
	assert.Error(t, validateMCPInstructionCaps(1<<21, 0), "a cap in the megabytes is a typo")
	assert.Error(t, validateMCPInstructionCaps(0, 1<<21))
	err := validateMCPInstructionCaps(20000, 16384)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "must not exceed")
}

// newDatasheetServer serves an empty JSON datasheet on loopback.
func newDatasheetServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("{}"))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestCheckURLAccessibility_RejectsFileURLs: file:// datasheet and catalog
// URLs are an operator feature of config.json (air-gapped deployments) and are
// refused when they arrive over the HTTP API, whatever the path points at.
func TestCheckURLAccessibility_RejectsFileURLs(t *testing.T) {
	for _, raw := range []string{"file:///etc/hostname", "file://./pricing.json", "file:pricing.json", "FILE:///etc/hostname"} {
		err := checkURLAccessibility(raw)
		require.Error(t, err, raw)
		assert.Contains(t, err.Error(), "config.json", raw)
	}
}

// TestCheckURLAccessibility_ReachesConfiguredPrivateProxy pins that the URL check works
// behind a global API proxy on a private or loopback address. The proxy is dialed with
// the private-network policy; a direct dial keeps the public-only check, so saving a
// URL override does not fail just because the proxy is self-hosted.
func TestCheckURLAccessibility_ReachesConfiguredPrivateProxy(t *testing.T) {
	SetLogger(&mockLogger{})
	var seen atomic.Value
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen.Store(r.URL.Host)
		_, _ = w.Write([]byte("{}"))
	}))
	defer proxy.Close()
	network.SetDefaultHTTPClientFactory(network.NewHTTPClientFactory(&network.GlobalProxyConfig{
		Enabled: true, Type: network.GlobalProxyTypeHTTP, URL: proxy.URL, EnableForAPI: true,
	}, nil))
	t.Cleanup(func() { network.SetDefaultHTTPClientFactory(nil) })

	if err := checkURLAccessibility("http://203.0.113.10/pricing.json"); err != nil {
		t.Fatalf("a loopback API proxy must be usable for the URL check, got %v", err)
	}
	if got, _ := seen.Load().(string); got != "203.0.113.10" {
		t.Fatalf("proxy saw target %q, want 203.0.113.10", got)
	}
}

// TestCheckURLAccessibility_TrustsGlobalProxyCA pins that the URL check reaches an
// https:// API proxy whose certificate only the global proxy's ca_cert_pem trusts, the
// same proxy the sync after a successful check goes through. Without the CA the proxy
// hop is refused.
func TestCheckURLAccessibility_TrustsGlobalProxyCA(t *testing.T) {
	SetLogger(&mockLogger{})
	proxy := proxytest.NewHTTPSRecorder(t, "url-check-https-proxy")
	config := &network.GlobalProxyConfig{
		Enabled: true, Type: network.GlobalProxyTypeHTTP, URL: "https://127.0.0.1:" + proxy.Port(), EnableForAPI: true,
	}
	factory := network.NewHTTPClientFactory(config, nil)
	network.SetDefaultHTTPClientFactory(factory)
	t.Cleanup(func() { network.SetDefaultHTTPClientFactory(nil) })

	if err := checkURLAccessibility("http://203.0.113.10/pricing.json"); err == nil {
		t.Fatal("an https proxy no configured CA trusts must be refused")
	}

	withCA := *config
	withCA.CACertPEM = proxy.CAPEM
	factory.UpdateProxyConfig(&withCA)
	if err := checkURLAccessibility("http://203.0.113.10/pricing.json"); err != nil {
		t.Fatalf("the global proxy CA must be trusted for the https proxy, got %v", err)
	}
	if hits := proxy.Seen(); len(hits) == 0 || hits[len(hits)-1].Target != "203.0.113.10:80" {
		t.Fatalf("proxy hits %+v, want a tunnel to 203.0.113.10:80", hits)
	}
}

// TestCheckURLAccessibility_RefusesRedirectToLinkLocal: the entry host is a
// reachable loopback server whose 302 points at the cloud metadata address.
// The hop must be refused, and the caller-facing error must not name the
// target or carry the transport detail.
func TestCheckURLAccessibility_RefusesRedirectToLinkLocal(t *testing.T) {
	SetLogger(&mockLogger{})
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://169.254.169.254/latest/meta-data/", http.StatusFound)
	}))
	defer redirect.Close()

	err := checkURLAccessibility(redirect.URL)
	require.Error(t, err)
	assert.Equal(t, "url is not reachable", err.Error())
}

// TestCheckURLAccessibility_DoesNotReflectTransportErrors: a non-HTTP service
// greets with a banner that net/http folds into its parse error. That detail
// is for the debug log, never for the response body.
func TestCheckURLAccessibility_DoesNotReflectTransportErrors(t *testing.T) {
	SetLogger(&mockLogger{})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			_, _ = conn.Write([]byte("SSH-2.0-OpenSSH_9.6 Ubuntu-3ubuntu0.1\r\n"))
			conn.Close()
		}
	}()

	err = checkURLAccessibility("http://" + ln.Addr().String() + "/")
	require.Error(t, err)
	assert.Equal(t, "url is not reachable", err.Error())
	assert.NotContains(t, strings.ToLower(err.Error()), "openssh")

	// A refused port reads the same as a banner: no open/closed oracle.
	ln.Close()
	err = checkURLAccessibility("http://" + ln.Addr().String() + "/")
	require.Error(t, err)
	assert.Equal(t, "url is not reachable", err.Error())
}

// TestUpdateConfig_RejectsOAuthModeWithoutIssuerURL pins the HTTP side of the issuer_url
// rule the OpenAPI description states: enabling issuance over PUT /api/config without a
// pinned issuer is refused with 400 and names the field. The startup side (a config.json
// doing the same fails validation at boot) is pinned by
// TestLoadConfig_OAuthDiscoveryWithoutIssuerURLFailsBoot in lib.
func TestUpdateConfig_RejectsOAuthModeWithoutIssuerURL(t *testing.T) {
	SetLogger(&mockLogger{})
	store := newRealOAuth2Store(t)
	cfg := newTestOAuth2Config(t, store, configtables.MCPServerAuthModeHeaders, false)
	// The shared fixture pins an issuer so the issuance tests clear this rule; this test is
	// about the rule itself, so start from a headers-mode config with no issuer stored.
	libtest.SaveClientSettings(t, cfg, func(cc *configstore.ClientConfig) { cc.OAuth2ServerConfig = nil })
	h := &ConfigHandler{store: cfg, manager: stubConfigManager{config: cfg}}

	for _, mode := range []string{"both", "oauth"} {
		t.Run(mode, func(t *testing.T) {
			ctx := putConfigCtx(`{"client_config":{"log_retention_days":7,"mcp_server_auth_mode":"` + mode + `"}}`)
			h.updateConfig(ctx)
			require.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode(), string(ctx.Response.Body()))
			assert.Contains(t, string(ctx.Response.Body()), "issuer_url")
		})
	}
}

// TestUpdateConfig_RejectsInvalidBrowserBaseURL pins that PUT /api/config refuses a
// browser_base_url that is not an absolute http(s) base URL, or a reference that
// resolves to nothing, as config load does.
func TestUpdateConfig_RejectsInvalidBrowserBaseURL(t *testing.T) {
	SetLogger(&mockLogger{})
	cfg := newTestOAuth2Config(t, newRealOAuth2Store(t), configtables.MCPServerAuthModeOAuth, false)
	h := &ConfigHandler{store: cfg, manager: stubConfigManager{}}

	for _, browser := range []string{"bifrost.corp.test", "env.BIFROST_TEST_BROWSER_URL"} {
		t.Setenv("BIFROST_TEST_BROWSER_URL", "")
		ctx := putConfigCtx(`{"client_config":{"log_retention_days":7,"mcp_server_auth_mode":"oauth","oauth2_server_config":{"issuer_url":"` + testIssuer + `","browser_base_url":"` + browser + `"}}}`)
		h.updateConfig(ctx)
		require.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode(), string(ctx.Response.Body()))
		assert.Contains(t, string(ctx.Response.Body()), "browser_base_url", browser)
	}
}

// TestUpdateConfig_BrowserBaseURLChangeNeedsAdminSession pins that, with dashboard
// auth off, browser_base_url can't be changed, since it decides where every
// browser is sent with the consent link; resending the stored value is allowed.
func TestUpdateConfig_BrowserBaseURLChangeNeedsAdminSession(t *testing.T) {
	SetLogger(&mockLogger{})
	cfg := newTestOAuth2Config(t, newRealOAuth2Store(t), configtables.MCPServerAuthModeOAuth, false)
	libtest.SaveClientSettings(t, cfg, func(s *configstore.ClientConfig) {
		s.OAuth2ServerConfig.BrowserBaseURL = schemas.NewSecretVar(testBrowserBase)
	})
	require.NoError(t, cfg.ConfigStore.UpdateClientConfig(context.Background(), cfg.ClientSettings()))
	h := &ConfigHandler{store: cfg, manager: stubConfigManager{}}
	put := func(browser string) *fasthttp.RequestCtx {
		ctx := putConfigCtx(`{"client_config":{"log_retention_days":7,"mcp_server_auth_mode":"oauth","oauth2_server_config":{"issuer_url":"` + testIssuer + `","browser_base_url":"` + browser + `"}}}`)
		ctx.SetUserValue(schemas.BifrostContextKeyAuthBypassed, true)
		h.updateConfig(ctx)
		return ctx
	}

	changed := put("https://attacker.example")
	require.Equal(t, fasthttp.StatusForbidden, changed.Response.StatusCode(), string(changed.Response.Body()))
	assert.Contains(t, string(changed.Response.Body()), "browser_base_url")
	assert.Equal(t, testBrowserBase, cfg.ClientSettings().OAuth2ServerConfig.BrowserBaseURL.GetValue())

	same := put(testBrowserBase)
	assert.Equal(t, fasthttp.StatusOK, same.Response.StatusCode(), string(same.Response.Body()))
}

// TestUpdateConfig_AdditionalIssuers pins the save side: a hostname clash is
// refused with 400, and with dashboard auth off the list cannot change, since
// every MCP client trusts each issuer on it; resending it unchanged is allowed.
func TestUpdateConfig_AdditionalIssuers(t *testing.T) {
	SetLogger(&mockLogger{})
	cfg := withTunnelIssuer(t, newTestOAuth2Config(t, newRealOAuth2Store(t), configtables.MCPServerAuthModeOAuth, false))
	require.NoError(t, cfg.ConfigStore.UpdateClientConfig(context.Background(), cfg.ClientSettings()))
	h := &ConfigHandler{store: cfg, manager: stubConfigManager{}}
	put := func(issuers string, bypassed bool) *fasthttp.RequestCtx {
		ctx := putConfigCtx(`{"client_config":{"log_retention_days":7,"mcp_server_auth_mode":"oauth","oauth2_server_config":{"issuer_url":"` + testIssuer + `","additional_issuer_urls":` + issuers + `}}}`)
		if bypassed {
			ctx.SetUserValue(schemas.BifrostContextKeyAuthBypassed, true)
		}
		h.updateConfig(ctx)
		return ctx
	}

	clash := put(`["https://BIFROST.test/other"]`, false)
	require.Equal(t, fasthttp.StatusBadRequest, clash.Response.StatusCode(), string(clash.Response.Body()))
	assert.Contains(t, string(clash.Response.Body()), "repeats the hostname")

	changed := put(`["https://attacker.example"]`, true)
	require.Equal(t, fasthttp.StatusForbidden, changed.Response.StatusCode(), string(changed.Response.Body()))
	assert.Contains(t, string(changed.Response.Body()), "additional_issuer_urls")
	assert.Equal(t, testTunnelIssuer, cfg.ClientSettings().OAuth2ServerConfig.AdditionalIssuerURLs[0].GetValue())

	same := put(`["`+testTunnelIssuer+`"]`, true)
	assert.Equal(t, fasthttp.StatusOK, same.Response.StatusCode(), string(same.Response.Body()))
}

// TestUpdateConfig_RejectsFileURLsOverAPI pins the API-side rule for all three
// catalog URLs: PUT /api/config answers 400 and persists nothing.
func TestUpdateConfig_RejectsFileURLsOverAPI(t *testing.T) {
	SetLogger(&mockLogger{})
	store := newRealOAuth2Store(t)
	cfg := newTestOAuth2Config(t, store, configtables.MCPServerAuthModeHeaders, false)
	h := &ConfigHandler{store: cfg, manager: stubConfigManager{config: cfg}}

	for _, field := range []string{"pricing_url", "model_parameters_url", "mcp_library_url"} {
		t.Run(field, func(t *testing.T) {
			ctx := putConfigCtx(`{"client_config":{"log_retention_days":7},"framework_config":{"` + field + `":"file:///etc/hostname"}}`)
			h.updateConfig(ctx)
			require.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode(), string(ctx.Response.Body()))
			assert.Contains(t, string(ctx.Response.Body()), "config.json")
		})
	}
	persisted, err := store.GetFrameworkConfig(bgCtx())
	require.NoError(t, err)
	if persisted != nil {
		for _, got := range []*string{persisted.PricingURL, persisted.ModelParametersURL, persisted.MCPLibraryURL} {
			if got != nil {
				assert.NotContains(t, *got, "file://")
			}
		}
	}
}

// TestUpdateConfig_UnchangedFileURLsPassOverAPI pins that a file:// URL set in
// config.json does not break later saves: GET /api/config returns the stored
// URL, so a save that sends it back unchanged is accepted, while a different
// file:// URL is still refused.
func TestUpdateConfig_UnchangedFileURLsPassOverAPI(t *testing.T) {
	SetLogger(&mockLogger{})
	store := newRealOAuth2Store(t)
	const stored = "file:///var/lib/bifrost/catalog.json"
	require.NoError(t, store.UpdateFrameworkConfig(bgCtx(), &configtables.TableFrameworkConfig{
		PricingURL:         bifrost.Ptr(stored),
		ModelParametersURL: bifrost.Ptr(stored),
		MCPLibraryURL:      bifrost.Ptr(stored),
	}))
	cfg := newTestOAuth2Config(t, store, configtables.MCPServerAuthModeHeaders, false)
	h := &ConfigHandler{store: cfg, manager: stubConfigManager{config: cfg}}

	for _, field := range []string{"pricing_url", "model_parameters_url", "mcp_library_url"} {
		t.Run(field, func(t *testing.T) {
			ctx := putConfigCtx(`{"client_config":{"log_retention_days":7},"framework_config":{"` + field + `":"` + stored + `"}}`)
			h.updateConfig(ctx)
			require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))

			ctx = putConfigCtx(`{"client_config":{"log_retention_days":7},"framework_config":{"` + field + `":"file:///etc/hostname"}}`)
			h.updateConfig(ctx)
			require.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode(), string(ctx.Response.Body()))
			assert.Contains(t, string(ctx.Response.Body()), "config.json")
		})
	}
}

// TestUpdateProxyConfig_RejectsLinkLocalURL pins that the global proxy URL is held to the
// same destination rule as a provider base URL. Every proxied request carries its provider
// credentials to this host, so an address that can never be a legitimate egress proxy
// (link-local such as the cloud metadata endpoint, or unspecified) is refused even for a
// genuinely authenticated admin. Private and loopback hosts stay allowed: a self-hosted
// proxy on the local network is the normal setup.
func TestUpdateProxyConfig_RejectsLinkLocalURL(t *testing.T) {
	SetLogger(&mockLogger{})
	cases := []struct {
		name       string
		url        string
		wantStatus int
	}{
		{name: "link-local metadata endpoint", url: "http://169.254.169.254:80", wantStatus: fasthttp.StatusBadRequest},
		{name: "unspecified address", url: "http://0.0.0.0:3128", wantStatus: fasthttp.StatusBadRequest},
		{name: "private network proxy", url: "http://10.0.0.5:3128", wantStatus: fasthttp.StatusOK},
		{name: "loopback proxy", url: "http://127.0.0.1:3128", wantStatus: fasthttp.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := newRealOAuth2Store(t)
			cfg := newTestOAuth2Config(t, store, configtables.MCPServerAuthModeHeaders, false)
			h := &ConfigHandler{store: cfg, manager: stubConfigManager{config: cfg}}

			ctx := newTestRequestCtx(`{"enabled":true,"type":"http","url":"` + tc.url + `","timeout":0}`)
			ctx.Request.Header.SetMethod(fasthttp.MethodPut)

			h.updateProxyConfig(ctx)

			require.Equal(t, tc.wantStatus, ctx.Response.StatusCode(), "body=%s", ctx.Response.Body())
			stored, err := store.GetProxyConfig(context.Background())
			if tc.wantStatus == fasthttp.StatusOK {
				require.NoError(t, err)
				assert.Equal(t, tc.url, stored.URL)
				return
			}
			if err != nil {
				require.ErrorIs(t, err, configstore.ErrNotFound)
				return
			}
			if stored != nil {
				assert.Empty(t, stored.URL, "a rejected proxy URL must not be persisted")
			}
		})
	}
}

// authConfigTestManager matches setup tokens against one fixed value, so updateConfig's
// credential gates can be exercised end to end; the handler writes the auth rows itself.
type authConfigTestManager struct {
	stubConfigManager
	store      configstore.ConfigStore
	setupToken string
}

func (m authConfigTestManager) ValidateSetupToken(token string) bool {
	return m.setupToken != "" && token == m.setupToken
}

func (m authConfigTestManager) ValidateConfiguredSetupToken(token string) bool {
	return m.setupToken != "" && token == m.setupToken
}

const maskShapedAdminPassword = "Aa1b************************cdef"

func BenchmarkAdminPasswordPreservation(b *testing.B) {
	for _, tc := range []struct{ name, value string }{
		{"placeholder", "<redacted>"},
		{"password", "StrongPassword1!"},
		{"mask-shaped password", maskShapedAdminPassword},
	} {
		b.Run(tc.name, func(b *testing.B) {
			password := schemas.NewSecretVar(tc.value)
			b.ReportAllocs()
			for b.Loop() {
				shouldPreserveAdminPassword(password)
			}
		})
	}
}

func TestUpdateConfig_MaskShapedAdminPassword(t *testing.T) {
	SetLogger(&mockLogger{})
	for _, tc := range []struct {
		name     string
		existing bool
		username string
	}{
		{name: "first admin", username: `"admin_username":"admin",`},
		{name: "change existing password", existing: true, username: `"admin_username":"admin",`},
		{name: "change password without resubmitting username", existing: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newRealOAuth2Store(t)
			cfg := newTestOAuth2Config(t, store, configtables.MCPServerAuthModeHeaders, false)
			if tc.existing {
				hash, err := encrypt.Hash("Existing-Pass-123!")
				require.NoError(t, err)
				require.NoError(t, store.UpdateAuthConfig(t.Context(), &configstore.AuthConfig{
					IsEnabled: true, AdminUserName: schemas.NewSecretVar("admin"), AdminPassword: schemas.NewSecretVar(hash),
				}))
			}
			h := &ConfigHandler{store: cfg, manager: authConfigTestManager{stubConfigManager: stubConfigManager{config: cfg}, setupToken: "setup"}}
			ctx := putConfigCtx(`{"client_config":{"log_retention_days":7},"auth_config":{"is_enabled":true,"setup_token":"setup",` + tc.username + `"admin_password":{"value":"` + maskShapedAdminPassword + `"}}}`)
			h.updateConfig(ctx)
			require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))
			stored, err := store.GetAuthConfig(t.Context())
			require.NoError(t, err)
			require.NotNil(t, stored)
			assert.Equal(t, "admin", stored.AdminUserName.GetValue())
			assert.True(t, encrypt.IsPasswordHash(stored.AdminPassword.GetValue()))
			require.NotNil(t, cfg.AuthSettings())
			assert.Equal(t, stored.AdminPassword.GetValue(), cfg.AuthSettings().AdminPassword.GetValue())

			login := putConfigCtx(`{"username":"admin","password":"` + maskShapedAdminPassword + `"}`)
			(&SessionHandler{configStore: store}).login(login)
			require.Equal(t, fasthttp.StatusOK, login.Response.StatusCode(), string(login.Response.Body()))
		})
	}
}

func TestAdminPasswordSecretReferenceHandling(t *testing.T) {
	const password = "ReferencedPassword1!"
	t.Setenv("BIFROST_TEST_ADMIN_PASSWORD", password)
	auth := &authConfigWithSetupToken{AuthConfig: configstore.AuthConfig{
		IsEnabled:     true,
		AdminUserName: schemas.NewSecretVar("admin"),
		AdminPassword: schemas.NewSecretVar("env.BIFROST_TEST_ADMIN_PASSWORD"),
	}}
	h := &ConfigHandler{manager: stubConfigManager{}}
	ctx := putConfigCtx("")
	changed, ok := h.prepareAuthConfig(ctx, auth, nil)
	require.True(t, ok, string(ctx.Response.Body()))
	assert.True(t, changed)
	assert.Equal(t, "env.BIFROST_TEST_ADMIN_PASSWORD", auth.AdminPassword.GetRawRef())
	assert.True(t, auth.AdminPassword.IsFromEnv())
	match, err := encrypt.CompareHash(auth.AdminPassword.GetValue(), password)
	require.NoError(t, err)
	assert.True(t, match)
}

func TestUpdateConfig_RejectsInvalidAdminPasswordBeforeSaving(t *testing.T) {
	SetLogger(&mockLogger{})
	t.Setenv("BIFROST_TEST_WEAK_PASSWORD", "weak")
	t.Setenv("BIFROST_TEST_EMPTY_PASSWORD", "")
	for _, tc := range []struct {
		name, password, message string
		first, enabled          bool
	}{
		{name: "first admin still needs a digit", first: true, enabled: true, password: "Aabc************************cdef", message: "auth password must include one number"},
		{name: "first admin cannot use a placeholder", first: true, enabled: true, password: "<REDACTED>", message: "auth username and password must be provided"},
		{name: "short mask", enabled: true, password: "****", message: "auth password must include"},
		{name: "unresolved secret", enabled: true, password: "env.BIFROST_TEST_EMPTY_PASSWORD", message: "resolved to an empty value"},
		{name: "disabling with a new unresolved reference", password: "env.BIFROST_TEST_EMPTY_PASSWORD", message: "resolved to an empty value"},
		{name: "disabling with weak password", password: "weak", message: "auth password must include"},
		{name: "disabling with weak secret", password: "env.BIFROST_TEST_WEAK_PASSWORD", message: "auth password must include"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newRealOAuth2Store(t)
			cfg := newTestOAuth2Config(t, store, configtables.MCPServerAuthModeHeaders, false)
			libtest.SaveClientSettings(t, cfg, func(cc *configstore.ClientConfig) { cc.LogRetentionDays = 30 })
			var hash string
			if !tc.first {
				var err error
				hash, err = encrypt.Hash("Current-Pass-1234!")
				require.NoError(t, err)
				require.NoError(t, store.UpdateAuthConfig(t.Context(), &configstore.AuthConfig{
					IsEnabled: true, AdminUserName: schemas.NewSecretVar("admin"), AdminPassword: schemas.NewSecretVar(hash),
				}))
			}
			h := &ConfigHandler{store: cfg, manager: stubConfigManager{config: cfg}}
			ctx := putConfigCtx(fmt.Sprintf(`{"client_config":{"log_retention_days":7},"auth_config":{"is_enabled":%t,"admin_username":"admin","admin_password":%q}}`, tc.enabled, tc.password))
			h.updateConfig(ctx)
			require.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode(), string(ctx.Response.Body()))
			assert.Contains(t, string(ctx.Response.Body()), tc.message)
			client, err := store.GetClientConfig(t.Context())
			require.NoError(t, err)
			assert.EqualValues(t, 30, client.LogRetentionDays)
			assert.EqualValues(t, 30, cfg.ClientSettings().LogRetentionDays)
			auth, err := store.GetAuthConfig(t.Context())
			require.NoError(t, err)
			if tc.first {
				assert.Nil(t, auth)
			} else {
				require.NotNil(t, auth)
				assert.True(t, auth.IsEnabled)
				assert.Equal(t, hash, auth.AdminPassword.GetValue())
			}
		})
	}
}

func TestUpdateConfig_OmittedAdminUsername(t *testing.T) {
	SetLogger(&mockLogger{})
	const ref = "env.BIFROST_TEST_ADMIN_USERNAME"
	hash, err := encrypt.Hash("Current-Pass-1234!")
	require.NoError(t, err)
	for _, tc := range []struct {
		name, stored, resolved string
		enable                 bool
		wantStatus             int
	}{
		{"enabled", ref, "admin", true, fasthttp.StatusOK},
		{"disabled", ref, "admin", false, fasthttp.StatusOK},
		{"unavailable while disabling", ref, "", false, fasthttp.StatusOK},
		{"unavailable while enabling", ref, "", true, fasthttp.StatusBadRequest},
		{"empty stored username", "", "", true, fasthttp.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("BIFROST_TEST_ADMIN_USERNAME", tc.resolved)
			store := newRealOAuth2Store(t)
			cfg := newTestOAuth2Config(t, store, configtables.MCPServerAuthModeHeaders, false)
			libtest.SaveClientSettings(t, cfg, func(cc *configstore.ClientConfig) { cc.LogRetentionDays = 30 })
			require.NoError(t, store.UpdateAuthConfig(t.Context(), &configstore.AuthConfig{
				IsEnabled: !tc.enable, AdminUserName: &schemas.SecretVar{Val: tc.stored}, AdminPassword: schemas.NewSecretVar(hash),
			}))
			h := &ConfigHandler{store: cfg, manager: authConfigTestManager{stubConfigManager: stubConfigManager{config: cfg}, setupToken: "setup"}}
			ctx := putConfigCtx(fmt.Sprintf(`{"client_config":{"log_retention_days":7},"auth_config":{"is_enabled":%t,"admin_password":"<redacted>","setup_token":"setup"}}`, tc.enable))
			ctx.SetUserValue(schemas.BifrostContextKeyAuthBypassed, tc.enable)
			h.updateConfig(ctx)
			require.Equal(t, tc.wantStatus, ctx.Response.StatusCode(), string(ctx.Response.Body()))
			var row configtables.TableGovernanceConfig
			require.NoError(t, store.DB().Where("key = ?", configtables.ConfigAdminUsernameKey).First(&row).Error)
			assert.Equal(t, tc.stored, row.Value)
			if tc.wantStatus == fasthttp.StatusBadRequest {
				client, err := store.GetClientConfig(t.Context())
				require.NoError(t, err)
				assert.EqualValues(t, 30, client.LogRetentionDays)
				assert.EqualValues(t, 30, cfg.ClientSettings().LogRetentionDays)
			}
		})
	}
}

func TestUpdateConfig_AdminPasswordVaultResolution(t *testing.T) {
	SetLogger(&mockLogger{})
	const ref = "vault.dashboard/password"
	const first, second = "First-Strong-123!", "Second-Strong-234!"
	for _, tc := range []struct {
		name, submitted, stored string
		disable, noProof, omit  bool
		wantStatus              int
	}{
		{name: "secret changed", submitted: first, stored: second, wantStatus: fasthttp.StatusBadRequest},
		{name: "request lookup failed", stored: second, wantStatus: fasthttp.StatusBadRequest},
		{name: "missing proof", submitted: first, stored: second, noProof: true, wantStatus: fasthttp.StatusForbidden},
		{name: "omitted password cannot enable plaintext", stored: second, omit: true, wantStatus: fasthttp.StatusBadRequest},
		{name: "disabling keeps the reference", submitted: first, stored: second, disable: true, wantStatus: fasthttp.StatusOK},
		{name: "consistent legacy plaintext", submitted: first, stored: first, wantStatus: fasthttp.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newRealOAuth2Store(t)
			cfg := newTestOAuth2Config(t, store, configtables.MCPServerAuthModeHeaders, false)
			libtest.SaveClientSettings(t, cfg, func(cc *configstore.ClientConfig) { cc.LogRetentionDays = 30 })
			require.NoError(t, store.UpdateAuthConfig(t.Context(), &configstore.AuthConfig{
				IsEnabled: tc.disable, AdminUserName: schemas.NewSecretVar("admin"), AdminPassword: &schemas.SecretVar{Val: ref},
			}))
			oldHook := schemas.VaultResolveHook
			t.Cleanup(func() { schemas.VaultResolveHook = oldHook })
			// The request decoder reads first. All subsequent reads see the current secret.
			requestLookup := !tc.omit
			schemas.VaultResolveHook = func(_ context.Context, value *string) error {
				if *value != ref {
					return errors.New("unexpected vault reference")
				}
				*value = tc.stored
				if requestLookup {
					requestLookup = false
					*value = tc.submitted
					if *value == "" {
						return errors.New("secret unavailable")
					}
				}
				return nil
			}
			h := &ConfigHandler{store: cfg, manager: authConfigTestManager{stubConfigManager: stubConfigManager{config: cfg}, setupToken: "setup"}}
			auth := map[string]any{"is_enabled": !tc.disable}
			if !tc.noProof {
				auth["setup_token"] = "setup"
			}
			if !tc.omit {
				auth["admin_password"] = ref
			}
			body, err := json.Marshal(auth)
			require.NoError(t, err)
			ctx := putConfigCtx(`{"client_config":{"log_retention_days":7},"auth_config":` + string(body) + `}`)
			ctx.SetUserValue(schemas.BifrostContextKeyAuthBypassed, !tc.disable)
			h.updateConfig(ctx)
			require.Equal(t, tc.wantStatus, ctx.Response.StatusCode(), string(ctx.Response.Body()))
			saved, err := store.GetAuthConfig(t.Context())
			require.NoError(t, err)
			require.NotNil(t, saved)
			if tc.wantStatus != fasthttp.StatusOK {
				client, err := store.GetClientConfig(t.Context())
				require.NoError(t, err)
				assert.EqualValues(t, 30, client.LogRetentionDays)
				assert.EqualValues(t, 30, cfg.ClientSettings().LogRetentionDays)
			}
			if tc.disable || tc.wantStatus != fasthttp.StatusOK {
				assert.False(t, saved.IsEnabled)
				assert.Equal(t, ref, saved.AdminPassword.GetRawRef())
				return
			}
			require.True(t, encrypt.IsPasswordHash(saved.AdminPassword.GetValue()))
			login := putConfigCtx(`{"username":"admin","password":"` + first + `"}`)
			(&SessionHandler{configStore: store}).login(login)
			require.Equal(t, fasthttp.StatusOK, login.Response.StatusCode(), string(login.Response.Body()))
		})
	}
}

func TestUpdateConfig_StoredAdminPasswordReference(t *testing.T) {
	SetLogger(&mockLogger{})
	const key = "BIFROST_TEST_STORED_ADMIN_PASSWORD"
	const password = "Previous-Pass-123!"
	hash, err := encrypt.Hash(password)
	require.NoError(t, err)
	for _, tc := range []struct {
		name, ref                      string
		missingAtGet, missingDuringPut bool
	}{
		{name: "missing before GET", ref: "env." + key, missingAtGet: true},
		{name: "missing after GET", ref: "env." + key},
		{name: "vault missing before GET", ref: "vault.dashboard/password", missingAtGet: true},
		{name: "vault missing after GET", ref: "vault.dashboard/password"},
		{name: "vault missing during PUT", ref: "vault.dashboard/password", missingDuringPut: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			oldHook := schemas.VaultResolveHook
			t.Cleanup(func() { schemas.VaultResolveHook = oldHook })
			var vaultValue string
			var expireAfterLookup bool
			schemas.VaultResolveHook = func(_ context.Context, value *string) error {
				if *value != tc.ref || vaultValue == "" {
					return errors.New("secret unavailable")
				}
				*value = vaultValue
				if expireAfterLookup {
					vaultValue = ""
					expireAfterLookup = false
				}
				return nil
			}
			setSecret := func(value string) {
				t.Setenv(key, value)
				vaultValue = value
			}
			setSecret(hash)
			if tc.missingAtGet {
				setSecret("")
			}
			store := newRealOAuth2Store(t)
			// Seed the original reference verbatim, without resolving it first.
			require.NoError(t, store.UpdateAuthConfig(t.Context(), &configstore.AuthConfig{
				IsEnabled: true, AdminUserName: schemas.NewSecretVar("admin"), AdminPassword: &schemas.SecretVar{Val: tc.ref},
			}))
			cfg := newTestOAuth2Config(t, store, configtables.MCPServerAuthModeHeaders, false)
			h := &ConfigHandler{store: cfg, manager: stubConfigManager{config: cfg}}
			getPassword := func() json.RawMessage {
				t.Helper()
				get := putConfigCtx("")
				get.Request.Header.SetMethod("GET")
				h.getConfig(get)
				require.Equal(t, fasthttp.StatusOK, get.Response.StatusCode())
				var result struct {
					Auth struct {
						Password json.RawMessage `json:"admin_password"`
					} `json:"auth_config"`
				}
				require.NoError(t, json.Unmarshal(get.Response.Body(), &result))
				require.Contains(t, string(result.Auth.Password), tc.ref)
				return result.Auth.Password
			}
			echo := getPassword()
			if tc.missingDuringPut {
				// Only the request decoder can still resolve the reference.
				expireAfterLookup = true
			} else {
				setSecret("")
			}
			disable := putConfigCtx(fmt.Sprintf(`{"client_config":{"log_retention_days":7},"auth_config":{"is_enabled":false,"admin_password":%s}}`, echo))
			h.updateConfig(disable)
			require.Equal(t, fasthttp.StatusOK, disable.Response.StatusCode(), string(disable.Response.Body()))
			require.False(t, cfg.AuthSettings().IsEnabled)
			var row configtables.TableGovernanceConfig
			require.NoError(t, store.DB().Where("key = ?", configtables.ConfigAdminPasswordKey).First(&row).Error)
			require.Equal(t, tc.ref, row.Value)

			setSecret(hash)
			enable := putConfigCtx(fmt.Sprintf(`{"client_config":{"log_retention_days":7},"auth_config":{"is_enabled":true,"admin_password":%s,"current_password":%q}}`, getPassword(), password))
			enable.SetUserValue(schemas.BifrostContextKeyAuthBypassed, true)
			h.updateConfig(enable)
			require.Equal(t, fasthttp.StatusOK, enable.Response.StatusCode(), string(enable.Response.Body()))
			require.True(t, cfg.AuthSettings().IsEnabled)
			require.Equal(t, tc.ref, cfg.AuthSettings().AdminPassword.GetRawRef())
			login := putConfigCtx(`{"username":"admin","password":"` + password + `"}`)
			(&SessionHandler{configStore: store}).login(login)
			require.Equal(t, fasthttp.StatusOK, login.Response.StatusCode(), string(login.Response.Body()))
		})
	}
}

func TestUpdateConfig_RejectsDifferentUnresolvedAdminPasswordReference(t *testing.T) {
	SetLogger(&mockLogger{})
	t.Setenv("BIFROST_TEST_STORED_ADMIN_PASSWORD", "")
	t.Setenv("BIFROST_TEST_NEW_ADMIN_PASSWORD", "")
	store := newRealOAuth2Store(t)
	const storedRef = "env.BIFROST_TEST_STORED_ADMIN_PASSWORD"
	require.NoError(t, store.UpdateAuthConfig(t.Context(), &configstore.AuthConfig{
		IsEnabled: true, AdminUserName: schemas.NewSecretVar("admin"), AdminPassword: &schemas.SecretVar{Val: storedRef},
	}))
	cfg := newTestOAuth2Config(t, store, configtables.MCPServerAuthModeHeaders, false)
	h := &ConfigHandler{store: cfg, manager: stubConfigManager{config: cfg}}
	for _, password := range []string{
		`{"value":"","ref":"env.BIFROST_TEST_NEW_ADMIN_PASSWORD","type":"env"}`,
		`{"value":"<REDACTED>","ref":"env.BIFROST_TEST_NEW_ADMIN_PASSWORD","type":"env"}`,
		`{"value":"","ref":"env.BIFROST_TEST_STORED_ADMIN_PASSWORD","type":"vault"}`,
	} {
		ctx := putConfigCtx(`{"client_config":{"log_retention_days":7},"auth_config":{"is_enabled":false,"admin_password":` + password + `}}`)
		h.updateConfig(ctx)
		require.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode(), string(ctx.Response.Body()))
		require.Contains(t, string(ctx.Response.Body()), "resolved to an empty value")
	}
	saved, err := store.GetAuthConfig(t.Context())
	require.NoError(t, err)
	require.NotNil(t, saved)
	assert.True(t, saved.IsEnabled)
	assert.Equal(t, storedRef, saved.AdminPassword.GetRawRef())
}

func TestUpdateConfig_AdminPasswordWhileDisablingAuth(t *testing.T) {
	SetLogger(&mockLogger{})
	const ref = `{"value":"<REDACTED>","ref":"env.BIFROST_TEST_ADMIN_PASSWORD","type":"env"}`
	const newPass = "Replacement-Pass-5678!"
	for _, tc := range []struct {
		name, password, resolved  string
		disabled, legacy, replace bool
	}{
		{name: "unresolved reference echoed with redaction placeholder", password: ref},
		{name: "unchanged secret predating password policy", password: ref, resolved: "old"},
		{name: "legacy plaintext needs no proof or logout", password: ref, resolved: "old", disabled: true, legacy: true},
		{name: "new plaintext", password: `"` + newPass + `"`, replace: true},
		{name: "new secret", password: ref, resolved: newPass, replace: true},
		{name: "empty username and placeholder leave sessions alone", password: `"[REDACTED]"`, disabled: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("BIFROST_TEST_ADMIN_PASSWORD", tc.resolved)
			store := newRealOAuth2Store(t)
			stored := "old"
			if !tc.legacy {
				var err error
				stored, err = encrypt.Hash(stored)
				require.NoError(t, err)
			}
			require.NoError(t, store.UpdateAuthConfig(t.Context(), &configstore.AuthConfig{
				IsEnabled: !tc.disabled, AdminUserName: schemas.NewSecretVar("admin"), AdminPassword: schemas.NewSecretVar(stored),
			}))
			cfg := newTestOAuth2Config(t, store, configtables.MCPServerAuthModeHeaders, false)
			require.NoError(t, store.CreateSession(t.Context(), &configtables.SessionsTable{Token: "session", ExpiresAt: time.Now().Add(time.Hour)}))
			h := &ConfigHandler{store: cfg, manager: stubConfigManager{config: cfg}}
			ctx := putConfigCtx(`{"client_config":{"log_retention_days":7},"auth_config":{"is_enabled":false,"admin_username":{"value":""},"admin_password":` + tc.password + `}}`)
			if tc.disabled {
				ctx.SetUserValue(schemas.BifrostContextKeyAuthBypassed, true)
			}
			h.updateConfig(ctx)
			require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))
			auth, err := store.GetAuthConfig(t.Context())
			require.NoError(t, err)
			require.NotNil(t, auth)
			assert.False(t, auth.IsEnabled)
			assert.Equal(t, "admin", auth.AdminUserName.GetValue())
			if tc.replace || tc.legacy {
				want := "old"
				if tc.replace {
					want = newPass
				}
				match, err := encrypt.CompareHash(auth.AdminPassword.GetValue(), want)
				require.NoError(t, err)
				assert.True(t, match)
			} else {
				assert.Equal(t, stored, auth.AdminPassword.GetValue())
			}
			session, err := store.GetSession(t.Context(), "session")
			require.NoError(t, err)
			assert.Equal(t, tc.disabled, session != nil, "only a change of credentials or auth state ends sessions")
		})
	}
}

// TestUpdateConfig_StoredCredentialsRequireProofWhenAuthBypassed pins that an admin account
// which exists but has dashboard auth switched off cannot be taken over through the open
// management API: a caller admitted without a credential check may switch auth back on, or
// replace the stored credentials, only by presenting the current admin password
// (current_password) or the operator-configured setup token. A genuinely authenticated
// session needs no extra proof, and a disabled-state save that resubmits nothing keeps the
// stored credentials as before.
func TestUpdateConfig_StoredCredentialsRequireProofWhenAuthBypassed(t *testing.T) {
	SetLogger(&mockLogger{})
	const (
		storedUser = "admin"
		storedPass = "Current-Pass-1234!"
		newPass    = "Replacement-Pass-5678!"
		setupToken = "operator-setup-token"
	)
	body := func(enabled, extra string) string {
		return `{"client_config":{"log_retention_days":7},"auth_config":{"is_enabled":` + enabled +
			`,"admin_username":"` + storedUser + `","admin_password":"` + newPass + `"` + extra + `}}`
	}
	cases := []struct {
		name        string
		body        string
		bypassed    bool
		wantStatus  int
		wantEnabled bool
		wantPass    string
	}{
		{name: "anonymous re-enable with new password", body: body("true", ""), bypassed: true, wantStatus: fasthttp.StatusForbidden, wantPass: storedPass},
		{name: "anonymous re-enable with wrong current_password", body: body("true", `,"current_password":"not-it"`), bypassed: true, wantStatus: fasthttp.StatusForbidden, wantPass: storedPass},
		{name: "anonymous re-enable with wrong setup token", body: body("true", `,"setup_token":"wrong"`), bypassed: true, wantStatus: fasthttp.StatusForbidden, wantPass: storedPass},
		{name: "anonymous re-enable with correct current_password", body: body("true", `,"current_password":"`+storedPass+`"`), bypassed: true, wantStatus: fasthttp.StatusOK, wantEnabled: true, wantPass: newPass},
		{name: "anonymous re-enable with valid setup token", body: body("true", `,"setup_token":"`+setupToken+`"`), bypassed: true, wantStatus: fasthttp.StatusOK, wantEnabled: true, wantPass: newPass},
		{name: "authenticated re-enable needs no extra proof", body: body("true", ""), bypassed: false, wantStatus: fasthttp.StatusOK, wantEnabled: true, wantPass: newPass},
		{name: "mask-shaped password while disabled requires proof", body: `{"client_config":{"log_retention_days":7},"auth_config":{"is_enabled":false,"admin_password":"` + maskShapedAdminPassword + `"}}`, bypassed: true, wantStatus: fasthttp.StatusForbidden, wantPass: storedPass},
		{name: "mask-shaped password while disabled with current_password", body: `{"client_config":{"log_retention_days":7},"auth_config":{"is_enabled":false,"admin_password":"` + maskShapedAdminPassword + `","current_password":"` + storedPass + `"}}`, bypassed: true, wantStatus: fasthttp.StatusOK, wantPass: maskShapedAdminPassword},
		{name: "anonymous credential change while auth stays disabled", body: body("false", ""), bypassed: true, wantStatus: fasthttp.StatusForbidden, wantPass: storedPass},
		{name: "anonymous credential change while disabled with current_password", body: body("false", `,"current_password":"`+storedPass+`"`), bypassed: true, wantStatus: fasthttp.StatusOK, wantPass: newPass},
		{name: "anonymous disabled save without credentials keeps the stored ones", body: `{"client_config":{"log_retention_days":7},"auth_config":{"is_enabled":false}}`, bypassed: true, wantStatus: fasthttp.StatusOK, wantPass: storedPass},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := newRealOAuth2Store(t)
			hash, err := encrypt.Hash(storedPass)
			require.NoError(t, err)
			require.NoError(t, store.UpdateAuthConfig(context.Background(), &configstore.AuthConfig{
				AdminUserName: schemas.NewSecretVar(storedUser),
				AdminPassword: schemas.NewSecretVar(hash),
				IsEnabled:     false,
			}))
			cfg := newTestOAuth2Config(t, store, configtables.MCPServerAuthModeHeaders, false)
			h := &ConfigHandler{store: cfg, manager: authConfigTestManager{store: store, setupToken: setupToken}}

			ctx := putConfigCtx(tc.body)
			if tc.bypassed {
				ctx.SetUserValue(schemas.BifrostContextKeyAuthBypassed, true)
			}
			h.updateConfig(ctx)

			require.Equal(t, tc.wantStatus, ctx.Response.StatusCode(), "body=%s", ctx.Response.Body())
			stored, err := store.GetAuthConfig(context.Background())
			require.NoError(t, err)
			require.NotNil(t, stored)
			assert.Equal(t, tc.wantEnabled, stored.IsEnabled)
			assert.Equal(t, storedUser, stored.AdminUserName.GetValue())
			ok, _ := encrypt.CompareHash(stored.AdminPassword.GetValue(), tc.wantPass)
			assert.True(t, ok, "stored password must verify against %q", tc.wantPass)
		})
	}
}

// TestUpdateConfig_FirstAdminStillRequiresSetupToken pins that the first-admin gate is
// unchanged by the stored-credential proof: with no admin account, only the setup token
// creates one. A current_password cannot stand in for it - there is nothing to compare it to.
func TestUpdateConfig_FirstAdminStillRequiresSetupToken(t *testing.T) {
	SetLogger(&mockLogger{})
	const setupToken = "operator-setup-token"
	body := func(extra string) string {
		return `{"client_config":{"log_retention_days":7},"auth_config":{"is_enabled":true,"admin_username":"admin","admin_password":"First-Admin-Pass-1!"` + extra + `}}`
	}
	cases := []struct {
		name       string
		body       string
		wantStatus int
	}{
		{name: "no setup token", body: body(""), wantStatus: fasthttp.StatusForbidden},
		{name: "wrong setup token", body: body(`,"setup_token":"wrong"`), wantStatus: fasthttp.StatusForbidden},
		{name: "current_password instead of setup token", body: body(`,"current_password":"First-Admin-Pass-1!"`), wantStatus: fasthttp.StatusForbidden},
		{name: "valid setup token", body: body(`,"setup_token":"` + setupToken + `"`), wantStatus: fasthttp.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := newRealOAuth2Store(t)
			cfg := newTestOAuth2Config(t, store, configtables.MCPServerAuthModeHeaders, false)
			h := &ConfigHandler{store: cfg, manager: authConfigTestManager{store: store, setupToken: setupToken}}

			ctx := putConfigCtx(tc.body)
			ctx.SetUserValue(schemas.BifrostContextKeyAuthBypassed, true)
			h.updateConfig(ctx)

			require.Equal(t, tc.wantStatus, ctx.Response.StatusCode(), "body=%s", ctx.Response.Body())
			stored, err := store.GetAuthConfig(context.Background())
			if tc.wantStatus == fasthttp.StatusOK {
				require.NoError(t, err)
				require.NotNil(t, stored)
				assert.True(t, stored.IsEnabled)
				return
			}
			if err != nil {
				require.ErrorIs(t, err, configstore.ErrNotFound)
				return
			}
			assert.Nil(t, stored, "no admin account may be created without the setup token")
		})
	}
}

// recordingToolManagerConfig records the code mode limits each post-save reload hands to the MCP
// tool manager, read from the re-read client settings record as the server's reload reads them.
type recordingToolManagerConfig struct {
	stubConfigManager
	calls  int
	limits *schemas.MCPCodeModeLimits
}

// ReloadClientConfig re-reads the client settings record, then records the code
// mode limits it holds.
func (r *recordingToolManagerConfig) ReloadClientConfig(ctx context.Context, opts ...livestore.RefreshOption) error {
	if err := r.stubConfigManager.ReloadClientConfig(ctx, opts...); err != nil {
		return err
	}
	r.calls++
	r.limits = r.config.ClientSettings().MCPCodeModeLimits
	return nil
}

func TestUpdateConfig_MCPCodeModeLimits(t *testing.T) {
	SetLogger(&mockLogger{})
	store := newRealOAuth2Store(t)
	cfg := newTestOAuth2Config(t, store, configtables.MCPServerAuthModeHeaders, false)
	cfg.MCPConfig = &schemas.MCPConfig{}
	recorder := &recordingToolManagerConfig{stubConfigManager: stubConfigManager{config: cfg}}
	h := &ConfigHandler{store: cfg, manager: recorder}

	save := func(t *testing.T, limitsJSON string) *fasthttp.RequestCtx {
		t.Helper()
		body := `{"client_config":{"log_retention_days":7}}`
		if limitsJSON != "" {
			body = `{"client_config":{"log_retention_days":7,"mcp_code_mode_limits":` + limitsJSON + `}}`
		}
		ctx := putConfigCtx(body)
		h.updateConfig(ctx)
		return ctx
	}
	persisted := func(t *testing.T) *schemas.MCPCodeModeLimits {
		t.Helper()
		stored, err := store.GetClientConfig(bgCtx())
		require.NoError(t, err)
		return stored.MCPCodeModeLimits
	}
	limits := &schemas.MCPCodeModeLimits{MaxSteps: 5_000_000, MaxToolCalls: 500}

	ctx := save(t, `{"max_steps":5000000,"max_tool_calls":500}`)
	require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))
	assert.Equal(t, limits, persisted(t), "limits must persist")
	assert.Equal(t, limits, cfg.ClientSettings().MCPCodeModeLimits, "limits must apply in memory")
	assert.Equal(t, limits, recorder.limits, "limits must be hot-reloaded from the stored row")

	ctx = save(t, "")
	require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))
	assert.Equal(t, limits, persisted(t), "an update that omits the limits must keep them")
	assert.Equal(t, limits, recorder.limits, "an update that omits the limits keeps the stored ones running")

	for _, invalid := range []string{`{"max_steps":-1}`, `{"max_nesting_depth":5000}`, `{"max_value_bytes":10}`} {
		ctx = save(t, invalid)
		require.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode(), "%s: %s", invalid, ctx.Response.Body())
		assert.Equal(t, limits, persisted(t), "rejected limits %s must not persist", invalid)
	}

	// A save rejected after the MCP section must not have reloaded or published the limits.
	calls := recorder.calls
	ctx = putConfigCtx(`{"client_config":{"log_retention_days":0,"mcp_code_mode_limits":{"max_tool_calls":7}}}`)
	h.updateConfig(ctx)
	require.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode(), string(ctx.Response.Body()))
	assert.Equal(t, calls, recorder.calls, "a rejected save must not hot-reload the limits")
	assert.Equal(t, limits, recorder.limits, "a rejected save must leave the runtime limits alone")
	assert.Equal(t, limits, cfg.ClientSettings().MCPCodeModeLimits, "a rejected save must leave the client settings record alone")
	assert.Equal(t, limits, persisted(t), "a rejected save must not persist")

	ctx = save(t, `{}`)
	require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))
	assert.Equal(t, &schemas.MCPCodeModeLimits{}, persisted(t), "empty limits must reset to the defaults")
	assert.Equal(t, &schemas.MCPCodeModeLimits{}, recorder.limits, "the reset must be hot-reloaded")
}

// TestGetConfigSkillsMarketplaceURL exposes the live resolved URL used by marketplace serving.
func TestGetConfigSkillsMarketplaceURL(t *testing.T) {
	t.Setenv("BIFROST_TEST_SKILLS_URL", "https://skills.example/prefix/")
	for _, value := range []string{"", "http://127.0.0.1:8080", "env.BIFROST_TEST_SKILLS_URL"} {
		t.Run(value, func(t *testing.T) {
			cfg := libtest.WithSettings(t, &lib.Config{}, libtest.Settings{Client: &configstore.ClientConfig{SkillsExternalClientURL: schemas.NewSecretVar(value)}})
			h := &ConfigHandler{store: cfg}
			ctx := &fasthttp.RequestCtx{}
			h.getConfig(ctx)
			require.Equal(t, fasthttp.StatusOK, ctx.Response.StatusCode(), string(ctx.Response.Body()))
			var response struct {
				MarketplaceURL *string `json:"skills_marketplace_base_url"`
			}
			require.NoError(t, json.Unmarshal(ctx.Response.Body(), &response))
			require.NotNil(t, response.MarketplaceURL, "the field must be present even when marketplace serving is disabled")
			require.Equal(t, strings.TrimRight(cfg.ClientSettings().SkillsExternalClientURL.GetValue(), "/"), *response.MarketplaceURL)
		})
	}
}

// TestUpdateConfig_SkillsExternalClientURLPresence pins persistence and partial-update semantics.
func TestUpdateConfig_SkillsExternalClientURLPresence(t *testing.T) {
	SetLogger(&mockLogger{})
	store := newRealOAuth2Store(t)
	cfg := newTestOAuth2Config(t, store, configtables.MCPServerAuthModeHeaders, false)
	libtest.SaveClientSettings(t, cfg, func(cc *configstore.ClientConfig) {
		cc.SkillsExternalClientURL = schemas.NewSecretVar("https://bifrost.example.com")
	})
	h := &ConfigHandler{store: cfg, manager: stubConfigManager{config: cfg}}

	omitted := putConfigCtx(`{"client_config":{"log_retention_days":8}}`)
	h.updateConfig(omitted)
	require.Equal(t, fasthttp.StatusOK, omitted.Response.StatusCode(), string(omitted.Response.Body()))
	require.NotNil(t, cfg.ClientSettings().SkillsExternalClientURL)
	assert.Equal(t, "https://bifrost.example.com", cfg.ClientSettings().SkillsExternalClientURL.GetValue())
	persisted, err := store.GetClientConfig(bgCtx())
	require.NoError(t, err)
	require.NotNil(t, persisted.SkillsExternalClientURL)
	assert.Equal(t, "https://bifrost.example.com", persisted.SkillsExternalClientURL.GetValue())

	cleared := putConfigCtx(`{"client_config":{"log_retention_days":8,"skills_external_client_url":null}}`)
	h.updateConfig(cleared)
	require.Equal(t, fasthttp.StatusOK, cleared.Response.StatusCode(), string(cleared.Response.Body()))
	assert.Empty(t, cfg.ClientSettings().SkillsExternalClientURL.GetValue(), "the cleared URL reads back from the stored row as unset")
	persisted, err = store.GetClientConfig(bgCtx())
	require.NoError(t, err)
	require.NotNil(t, persisted.SkillsExternalClientURL)
	assert.Empty(t, persisted.SkillsExternalClientURL.GetValue())
}

// TestUpdateConfig_RequiredHeadersPresence checks that a save without required_headers keeps
// the stored list, and that an explicit null or empty list clears it.
func TestUpdateConfig_RequiredHeadersPresence(t *testing.T) {
	SetLogger(&mockLogger{})
	store := newRealOAuth2Store(t)
	cfg := newTestOAuth2Config(t, store, configtables.MCPServerAuthModeHeaders, false)
	seed := func() {
		libtest.SaveClientSettings(t, cfg, func(cc *configstore.ClientConfig) {
			cc.RequiredHeaders = []string{"x-tenant-id"}
		})
	}
	seed()
	h := &ConfigHandler{store: cfg, manager: stubConfigManager{config: cfg}}

	requireStored := func(t *testing.T, want []string) {
		t.Helper()
		assert.Equal(t, want, cfg.ClientSettings().RequiredHeaders)
		persisted, err := store.GetClientConfig(bgCtx())
		require.NoError(t, err)
		assert.Equal(t, want, persisted.RequiredHeaders)
	}
	requireCleared := func(t *testing.T) {
		t.Helper()
		assert.Empty(t, cfg.ClientSettings().RequiredHeaders)
		persisted, err := store.GetClientConfig(bgCtx())
		require.NoError(t, err)
		assert.Empty(t, persisted.RequiredHeaders)
	}

	omitted := putConfigCtx(`{"client_config":{"log_retention_days":8}}`)
	h.updateConfig(omitted)
	require.Equal(t, fasthttp.StatusOK, omitted.Response.StatusCode(), string(omitted.Response.Body()))
	requireStored(t, []string{"x-tenant-id"})

	replaced := putConfigCtx(`{"client_config":{"log_retention_days":8,"required_headers":["x-team-id"]}}`)
	h.updateConfig(replaced)
	require.Equal(t, fasthttp.StatusOK, replaced.Response.StatusCode(), string(replaced.Response.Body()))
	requireStored(t, []string{"x-team-id"})

	emptied := putConfigCtx(`{"client_config":{"log_retention_days":8,"required_headers":[]}}`)
	h.updateConfig(emptied)
	require.Equal(t, fasthttp.StatusOK, emptied.Response.StatusCode(), string(emptied.Response.Body()))
	requireCleared(t)

	seed()
	nulled := putConfigCtx(`{"client_config":{"log_retention_days":8,"required_headers":null}}`)
	h.updateConfig(nulled)
	require.Equal(t, fasthttp.StatusOK, nulled.Response.StatusCode(), string(nulled.Response.Body()))
	requireCleared(t)
}

// TestUpdateConfig_MCPClientMetadataURL pins persistence, partial-update semantics, and validation of the
// hosted Client ID Metadata Document URL.
func TestUpdateConfig_MCPClientMetadataURL(t *testing.T) {
	SetLogger(&mockLogger{})
	const hosted = "https://public.example.com/bifrost/client.json"
	store := newRealOAuth2Store(t)
	cfg := newTestOAuth2Config(t, store, configtables.MCPServerAuthModeHeaders, false)
	h := &ConfigHandler{store: cfg, manager: stubConfigManager{config: cfg}}

	set := putConfigCtx(fmt.Sprintf(`{"client_config":{"log_retention_days":8,"mcp_client_metadata_url":%q}}`, hosted))
	h.updateConfig(set)
	require.Equal(t, fasthttp.StatusOK, set.Response.StatusCode(), string(set.Response.Body()))
	assert.Equal(t, hosted, cfg.GetMCPClientMetadataURL())
	persisted, err := store.GetClientConfig(bgCtx())
	require.NoError(t, err)
	require.NotNil(t, persisted.MCPClientMetadataURL)
	assert.Equal(t, hosted, persisted.MCPClientMetadataURL.GetValue())

	omitted := putConfigCtx(`{"client_config":{"log_retention_days":8}}`)
	h.updateConfig(omitted)
	require.Equal(t, fasthttp.StatusOK, omitted.Response.StatusCode(), string(omitted.Response.Body()))
	assert.Equal(t, hosted, cfg.GetMCPClientMetadataURL(), "an omitted field keeps the stored URL")

	// The accepted shapes are tabled in lib's TestMCPClientMetadataURLPolicy; here, a refusal is a 400 that
	// names the setting, does not echo the value, and leaves the stored URL.
	rejected := putConfigCtx(`{"client_config":{"log_retention_days":8,"mcp_client_metadata_url":"https://public.example.com/client.json?v=1"}}`)
	h.updateConfig(rejected)
	require.Equal(t, fasthttp.StatusBadRequest, rejected.Response.StatusCode())
	require.Contains(t, string(rejected.Response.Body()), "mcp_client_metadata_url")
	require.NotContains(t, string(rejected.Response.Body()), "client.json?v=1")
	assert.Equal(t, hosted, cfg.GetMCPClientMetadataURL(), "a rejected value leaves the stored URL")

	// Checked before the skills URL, which the provider harness relies on to stay red without writing.
	both := putConfigCtx(`{"client_config":{"mcp_client_metadata_url":"https://public.example.invalid/client.json?v=1","skills_external_client_url":"https://skills.example.invalid?token=refused"}}`)
	h.updateConfig(both)
	require.Equal(t, fasthttp.StatusBadRequest, both.Response.StatusCode())
	require.Contains(t, string(both.Response.Body()), "mcp_client_metadata_url")

	cleared := putConfigCtx(`{"client_config":{"log_retention_days":8,"mcp_client_metadata_url":null}}`)
	h.updateConfig(cleared)
	require.Equal(t, fasthttp.StatusOK, cleared.Response.StatusCode(), string(cleared.Response.Body()))
	assert.Empty(t, cfg.GetMCPClientMetadataURL())
}

// TestUpdateConfig_MCPOAuthClientIdentity pins persistence, partial-update semantics, and validation of
// the client_name, client_uri and logo_uri Bifrost presents to upstream MCP authorization servers.
func TestUpdateConfig_MCPOAuthClientIdentity(t *testing.T) {
	SetLogger(&mockLogger{})
	store := newRealOAuth2Store(t)
	cfg := newTestOAuth2Config(t, store, configtables.MCPServerAuthModeHeaders, false)
	h := &ConfigHandler{store: cfg, manager: stubConfigManager{config: cfg}}
	branded := oauth2.ClientIdentity{Name: "Acme AI Gateway", URI: "https://acme.example.com", LogoURI: "https://acme.example.com/logo.png"}

	set := putConfigCtx(`{"client_config":{"log_retention_days":8,"mcp_oauth_client_name":"  Acme AI Gateway ","mcp_oauth_client_uri":"https://acme.example.com","mcp_oauth_logo_uri":"https://acme.example.com/logo.png"}}`)
	h.updateConfig(set)
	require.Equal(t, fasthttp.StatusOK, set.Response.StatusCode(), string(set.Response.Body()))
	assert.Equal(t, branded, cfg.GetMCPOAuthClientIdentity())
	persisted, err := store.GetClientConfig(bgCtx())
	require.NoError(t, err)
	assert.Equal(t, "Acme AI Gateway", persisted.MCPOAuthClientName, "surrounding whitespace is trimmed")
	assert.Equal(t, "https://acme.example.com", persisted.MCPOAuthClientURI)
	assert.Equal(t, "https://acme.example.com/logo.png", persisted.MCPOAuthLogoURI)

	omitted := putConfigCtx(`{"client_config":{"log_retention_days":8}}`)
	h.updateConfig(omitted)
	require.Equal(t, fasthttp.StatusOK, omitted.Response.StatusCode(), string(omitted.Response.Body()))
	assert.Equal(t, branded, cfg.GetMCPOAuthClientIdentity(), "omitted fields keep the stored values")

	// The accepted shapes are tabled in lib's TestMCPOAuthClientIdentityPolicy; here, a refusal is a 400
	// that names the setting and leaves the stored values.
	for field, value := range map[string]string{
		"mcp_oauth_client_name": strings.Repeat("a", 256),
		"mcp_oauth_client_uri":  "http://acme.example.com",
		"mcp_oauth_logo_uri":    "acme.example.com/logo.png",
	} {
		rejected := putConfigCtx(fmt.Sprintf(`{"client_config":{"log_retention_days":8,%q:%q}}`, field, value))
		h.updateConfig(rejected)
		require.Equal(t, fasthttp.StatusBadRequest, rejected.Response.StatusCode(), field)
		require.Contains(t, string(rejected.Response.Body()), field)
		assert.Equal(t, branded, cfg.GetMCPOAuthClientIdentity(), "a rejected %s leaves the stored values", field)
	}

	cleared := putConfigCtx(`{"client_config":{"log_retention_days":8,"mcp_oauth_client_name":"","mcp_oauth_client_uri":null,"mcp_oauth_logo_uri":""}}`)
	h.updateConfig(cleared)
	require.Equal(t, fasthttp.StatusOK, cleared.Response.StatusCode(), string(cleared.Response.Body()))
	assert.Equal(t, oauth2.ClientIdentity{}, cfg.GetMCPOAuthClientIdentity())
}

// TestUpdateConfigRejectsPrivateSkillsURLComponents prevents public catalogs from exposing URL credentials.
func TestUpdateConfigRejectsPrivateSkillsURLComponents(t *testing.T) {
	SetLogger(&mockLogger{})
	for _, value := range []string{"https://user:password@example.com", "https://example.com?token=private", "https://example.com?"} {
		store := newRealOAuth2Store(t)
		cfg := newTestOAuth2Config(t, store, configtables.MCPServerAuthModeHeaders, false)
		h := &ConfigHandler{store: cfg, manager: stubConfigManager{config: cfg}}
		ctx := putConfigCtx(fmt.Sprintf(`{"client_config":{"log_retention_days":8,"skills_external_client_url":%q}}`, value))
		h.updateConfig(ctx)
		require.Equal(t, fasthttp.StatusBadRequest, ctx.Response.StatusCode())
		require.Contains(t, string(ctx.Response.Body()), "skills_external_client_url")
		require.NotContains(t, string(ctx.Response.Body()), value)
	}
}

// TestUpdateConfig_A2APrivateAllowlist pins how PUT /api/config handles
// a2a_private_allowlist: an authenticated admin sets it and it is
// persisted; an omitted field keeps it; a caller admitted with auth bypassed
// may resend the current value (the dashboard saves the whole client config)
// but not change it; entries the policy can never honor are refused.
func TestUpdateConfig_A2APrivateAllowlist(t *testing.T) {
	SetLogger(&mockLogger{})
	store := newRealOAuth2Store(t)
	cfg := newTestOAuth2Config(t, store, configtables.MCPServerAuthModeHeaders, false)
	require.NoError(t, store.UpdateClientConfig(bgCtx(), cfg.ClientSettings()))
	h := &ConfigHandler{store: cfg, manager: stubConfigManager{config: cfg}}
	persistedAllowlist := func() []string {
		t.Helper()
		persisted, err := store.GetClientConfig(bgCtx())
		require.NoError(t, err)
		return persisted.A2APrivateAllowlist
	}

	set := putConfigCtx(`{"client_config":{"log_retention_days":8,"a2a_private_allowlist":["localhost","127.0.0.1","10.0.0.0/8"]}}`)
	h.updateConfig(set)
	require.Equal(t, fasthttp.StatusOK, set.Response.StatusCode(), string(set.Response.Body()))
	want := []string{"localhost", "127.0.0.1", "10.0.0.0/8"}
	assert.Equal(t, want, cfg.ClientSettings().A2APrivateAllowlist)
	assert.Equal(t, want, persistedAllowlist())

	omitted := putConfigCtx(`{"client_config":{"log_retention_days":8}}`)
	omitted.SetUserValue(schemas.BifrostContextKeyAuthBypassed, true)
	h.updateConfig(omitted)
	require.Equal(t, fasthttp.StatusOK, omitted.Response.StatusCode(), string(omitted.Response.Body()))
	assert.Equal(t, want, persistedAllowlist(), "an omitted allowlist must be kept")

	resent := putConfigCtx(`{"client_config":{"log_retention_days":8,"a2a_private_allowlist":["localhost","127.0.0.1","10.0.0.0/8"]}}`)
	resent.SetUserValue(schemas.BifrostContextKeyAuthBypassed, true)
	h.updateConfig(resent)
	require.Equal(t, fasthttp.StatusOK, resent.Response.StatusCode(), string(resent.Response.Body()))

	for _, body := range []string{
		`{"client_config":{"log_retention_days":8,"a2a_private_allowlist":["localhost","192.168.0.0/16"]}}`,
		`{"client_config":{"log_retention_days":8,"a2a_private_allowlist":[]}}`,
	} {
		changed := putConfigCtx(body)
		changed.SetUserValue(schemas.BifrostContextKeyAuthBypassed, true)
		h.updateConfig(changed)
		require.Equal(t, fasthttp.StatusForbidden, changed.Response.StatusCode(), string(changed.Response.Body()))
		assert.Contains(t, string(changed.Response.Body()), "a2a_private_allowlist requires an authenticated admin session")
		assert.Equal(t, want, persistedAllowlist(), "an auth-bypassed caller must not change the allowlist")
	}

	for _, entry := range []string{"169.254.169.254", "0.0.0.0/0", "metadata.google.internal", "http://localhost:3000"} {
		invalid := putConfigCtx(`{"client_config":{"log_retention_days":8,"a2a_private_allowlist":["` + entry + `"]}}`)
		h.updateConfig(invalid)
		require.Equal(t, fasthttp.StatusBadRequest, invalid.Response.StatusCode(), entry+": "+string(invalid.Response.Body()))
		assert.Equal(t, want, persistedAllowlist())
	}

	cleared := putConfigCtx(`{"client_config":{"log_retention_days":8,"a2a_private_allowlist":[]}}`)
	h.updateConfig(cleared)
	require.Equal(t, fasthttp.StatusOK, cleared.Response.StatusCode(), string(cleared.Response.Body()))
	assert.Empty(t, persistedAllowlist())
}

// proxyReloadRecorder records the global proxy the reload after a proxy save hands to the
// runtime: the re-read proxy settings record when it has a config.
type proxyReloadRecorder struct {
	stubConfigManager
	reloaded *configtables.GlobalProxyConfig
}

// ReloadProxyConfig re-reads the proxy settings record, then records the proxy it holds.
func (r *proxyReloadRecorder) ReloadProxyConfig(ctx context.Context, opts ...livestore.RefreshOption) error {
	if err := r.stubConfigManager.ReloadProxyConfig(ctx, opts...); err != nil || r.config == nil {
		return err
	}
	r.reloaded = r.config.GlobalProxyConfig()
	return nil
}

// TestUpdateProxyConfig_ProxyTypes pins which global proxy types PUT /api/proxy-config
// accepts. socks5 is accepted, stored and applied: the HTTP client factory and the
// provider stacks dial SOCKS5 proxies (with RFC 1929 credentials), so rejecting it as
// "not yet supported" only hid a working feature. tcp has no dialer and stays refused.
func TestUpdateProxyConfig_ProxyTypes(t *testing.T) {
	SetLogger(&mockLogger{})
	caServer := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	caServer.Close()
	caPEM := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caServer.Certificate().Raw}))
	caJSON, err := sonic.Marshal(caPEM)
	require.NoError(t, err)
	for _, tc := range []struct {
		name     string
		body     string
		wantCode int
		wantType string
		wantURL  string
	}{
		{"http", `{"enabled":true,"type":"http","url":"http://10.0.0.5:3128","enable_for_inference":true}`, fasthttp.StatusOK, "http", "http://10.0.0.5:3128"},
		{"socks5", `{"enabled":true,"type":"socks5","url":"socks5://10.0.0.5:1080","username":"svc","password":"s3cret","enable_for_inference":true,"enable_for_api":true}`, fasthttp.StatusOK, "socks5", "socks5://10.0.0.5:1080"},
		{"socks5 bare host:port", `{"enabled":true,"type":"socks5","url":"10.0.0.5:1080"}`, fasthttp.StatusOK, "socks5", "10.0.0.5:1080"},
		{"socks5 upper-case scheme and spaces, as the form accepts", `{"enabled":true,"type":"socks5","url":"  SOCKS5://10.0.0.5:1080  "}`, fasthttp.StatusOK, "socks5", "SOCKS5://10.0.0.5:1080"},
		{"socks5 without url", `{"enabled":true,"type":"socks5","url":""}`, fasthttp.StatusBadRequest, "", ""},
		{"socks5 with an http url", `{"enabled":true,"type":"socks5","url":"http://10.0.0.5:1080"}`, fasthttp.StatusBadRequest, "", ""},
		// A URL the dialer cannot parse is refused: the runtime treats an unparsable
		// proxy URL as no proxy, so saving one would send traffic direct.
		{"socks5 with a non-numeric port", `{"enabled":true,"type":"socks5","url":"socks5://10.0.0.5:bad"}`, fasthttp.StatusBadRequest, "", ""},
		{"http with a non-numeric port", `{"enabled":true,"type":"http","url":"http://10.0.0.5:bad"}`, fasthttp.StatusBadRequest, "", ""},
		{"http without a host", `{"enabled":true,"type":"http","url":"http://:3128"}`, fasthttp.StatusBadRequest, "", ""},
		// The destination rule applies to the proxy host whatever the scheme.
		{"socks5 on a link-local host", `{"enabled":true,"type":"socks5","url":"socks5://169.254.169.254:1080"}`, fasthttp.StatusBadRequest, "", ""},
		// An http proxy is reached over http:// or https:// only; the dialer refuses any
		// other scheme at runtime, so it must not be saved.
		{"http with an ftp url", `{"enabled":true,"type":"http","url":"ftp://10.0.0.5:3128"}`, fasthttp.StatusBadRequest, "", ""},
		{"http with a socks5 url", `{"enabled":true,"type":"http","url":"socks5://10.0.0.5:1080"}`, fasthttp.StatusBadRequest, "", ""},
		{"tcp", `{"enabled":true,"type":"tcp","url":"tcp://10.0.0.5:9000"}`, fasthttp.StatusBadRequest, "", ""},
		// The proxy CA is stored as sent; one that is not a PEM certificate is refused
		// rather than silently ignored by every client that would have trusted it.
		{"https with a proxy CA", `{"enabled":true,"type":"http","url":"https://10.0.0.5:3129","ca_cert_pem":` + string(caJSON) + `}`, fasthttp.StatusOK, "http", "https://10.0.0.5:3129"},
		{"proxy CA that is not PEM", `{"enabled":true,"type":"http","url":"https://10.0.0.5:3129","ca_cert_pem":"not a certificate"}`, fasthttp.StatusBadRequest, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newRealOAuth2Store(t)
			cfg := newTestOAuth2Config(t, store, configtables.MCPServerAuthModeHeaders, false)
			manager := &proxyReloadRecorder{stubConfigManager: stubConfigManager{config: cfg}}
			h := &ConfigHandler{store: cfg, manager: manager}

			ctx := putConfigCtx(tc.body)
			h.updateProxyConfig(ctx)
			require.Equal(t, tc.wantCode, ctx.Response.StatusCode(), string(ctx.Response.Body()))
			if tc.wantCode != fasthttp.StatusOK {
				assert.Nil(t, manager.reloaded, "a refused proxy config must not reach the runtime")
				return
			}
			stored, err := store.GetProxyConfig(bgCtx())
			require.NoError(t, err)
			require.NotNil(t, manager.reloaded)
			assert.Equal(t, tc.wantType, string(stored.Type), "the proxy type must be persisted")
			assert.Equal(t, tc.wantType, string(manager.reloaded.Type), "the proxy type must reach the runtime")
			assert.Equal(t, tc.wantURL, stored.URL, "the proxy URL must be persisted trimmed")
			if strings.Contains(tc.body, "ca_cert_pem") {
				assert.Equal(t, caPEM, stored.CACertPEM, "the proxy CA must be persisted")
				assert.Equal(t, caPEM, manager.reloaded.CACertPEM, "the proxy CA must reach the runtime")
			}
		})
	}
}

// TestProxyConfig_URLPasswordRedacted pins that a password carried in the proxy URL's
// userinfo never comes back from GET, as the separate password field does not: the
// dialers use URL userinfo as proxy credentials for http and socks5 proxies alike. The
// settings page saves what GET returned, so a PUT that sends the redacted URL back keeps
// the stored password instead of saving the placeholder.
func TestProxyConfig_URLPasswordRedacted(t *testing.T) {
	SetLogger(&mockLogger{})
	lib.SetLogger(&mockLogger{})
	for _, tc := range []struct {
		name     string
		proxy    string
		stored   string
		redacted string
	}{
		{"socks5", "socks5", "socks5://svc:s3cret@10.0.0.5:1080", "socks5://svc:<redacted>@10.0.0.5:1080"},
		{"socks5 bare host:port", "socks5", "svc:s3cret@10.0.0.5:1080", "svc:<redacted>@10.0.0.5:1080"},
		{"http", "http", "http://svc:s3cret@10.0.0.5:3128", "http://svc:<redacted>@10.0.0.5:3128"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newRealOAuth2Store(t)
			cfg := newTestOAuth2Config(t, store, configtables.MCPServerAuthModeHeaders, false)
			h := &ConfigHandler{store: cfg, manager: &proxyReloadRecorder{}}
			require.NoError(t, store.UpdateProxyConfig(bgCtx(), &configtables.GlobalProxyConfig{
				Enabled: true, Type: network.GlobalProxyType(tc.proxy), URL: tc.stored, EnableForInference: true,
			}))

			get := bgCtx()
			h.getProxyConfig(get)
			require.Equal(t, fasthttp.StatusOK, get.Response.StatusCode(), string(get.Response.Body()))
			var proxy configtables.GlobalProxyConfig
			require.NoError(t, json.Unmarshal(get.Response.Body(), &proxy))
			assert.Equal(t, tc.redacted, proxy.URL, "GET /api/proxy-config must not return the URL's password")

			all := bgCtx()
			h.getConfig(all)
			require.Equal(t, fasthttp.StatusOK, all.Response.StatusCode(), string(all.Response.Body()))
			var config struct {
				ProxyConfig configtables.GlobalProxyConfig `json:"proxy_config"`
			}
			require.NoError(t, json.Unmarshal(all.Response.Body(), &config))
			assert.Equal(t, tc.redacted, config.ProxyConfig.URL, "GET /api/config must not return the URL's password")

			body, err := json.Marshal(map[string]any{"enabled": true, "type": tc.proxy, "url": tc.redacted, "enable_for_inference": true})
			require.NoError(t, err)
			put := putConfigCtx(string(body))
			h.updateProxyConfig(put)
			require.Equal(t, fasthttp.StatusOK, put.Response.StatusCode(), string(put.Response.Body()))
			saved, err := store.GetProxyConfig(bgCtx())
			require.NoError(t, err)
			assert.Equal(t, tc.stored, saved.URL, "saving the redacted URL must keep the stored password")
		})
	}

	// With no stored password, the placeholder is dropped rather than saved as one.
	t.Run("no stored password", func(t *testing.T) {
		store := newRealOAuth2Store(t)
		cfg := newTestOAuth2Config(t, store, configtables.MCPServerAuthModeHeaders, false)
		h := &ConfigHandler{store: cfg, manager: &proxyReloadRecorder{}}
		put := putConfigCtx(`{"enabled":true,"type":"socks5","url":"socks5://svc:<redacted>@10.0.0.5:1080"}`)
		h.updateProxyConfig(put)
		require.Equal(t, fasthttp.StatusOK, put.Response.StatusCode(), string(put.Response.Body()))
		saved, err := store.GetProxyConfig(bgCtx())
		require.NoError(t, err)
		assert.Equal(t, "socks5://svc@10.0.0.5:1080", saved.URL)
	})
}

// TestUpdateProxyConfig_ErrorsDoNotEchoURLPassword pins that a refused proxy URL never
// quotes its password back. The PUT restores the stored password into a URL that keeps
// the redacted placeholder before validating it, so an error that echoed the URL would
// hand back the password GET hides.
func TestUpdateProxyConfig_ErrorsDoNotEchoURLPassword(t *testing.T) {
	SetLogger(&mockLogger{})
	for _, tc := range []struct{ name, url string }{
		{"non-numeric port", "socks5://svc:<redacted>@10.0.0.5:bad"},
		{"port 0", "socks5://svc:<redacted>@10.0.0.5:0"},
		{"no host", "socks5://svc:<redacted>@:1080"},
		{"unparsable host", "socks5://svc:<redacted>@[::1:1080"},
		{"wrong scheme", "http://svc:<redacted>@10.0.0.5:1080"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newRealOAuth2Store(t)
			cfg := newTestOAuth2Config(t, store, configtables.MCPServerAuthModeHeaders, false)
			h := &ConfigHandler{store: cfg, manager: &proxyReloadRecorder{}}
			require.NoError(t, store.UpdateProxyConfig(bgCtx(), &configtables.GlobalProxyConfig{
				Enabled: true, Type: network.GlobalProxyTypeSOCKS5, URL: "socks5://svc:s3cret@10.0.0.5:1080",
			}))
			body, err := json.Marshal(map[string]any{"enabled": true, "type": "socks5", "url": tc.url})
			require.NoError(t, err)
			put := putConfigCtx(string(body))
			h.updateProxyConfig(put)
			require.Equal(t, fasthttp.StatusBadRequest, put.Response.StatusCode(), string(put.Response.Body()))
			assert.NotContains(t, string(put.Response.Body()), "s3cret", "the 400 must not quote the stored password")
		})
	}
}

func TestUpdateConfig_ObjectStorageTags(t *testing.T) {
	SetLogger(&mockLogger{})
	store := newRealOAuth2Store(t)
	cfg := newTestOAuth2Config(t, store, configtables.MCPServerAuthModeHeaders, false)
	h := &ConfigHandler{store: cfg, manager: stubConfigManager{config: cfg}}
	storedTags := func() configtables.ObjectStorageTags {
		t.Helper()
		persisted, err := store.GetClientConfig(bgCtx())
		require.NoError(t, err)
		return persisted.ObjectStorageTags
	}

	saved := putConfigCtx(`{"client_config":{"log_retention_days":8,"object_storage_tags":{"logs":[{"key":"provider","field":"provider"},{"key":"team","value":"platform"}]}}}`)
	h.updateConfig(saved)
	require.Equal(t, fasthttp.StatusOK, saved.Response.StatusCode(), string(saved.Response.Body()))
	require.Len(t, storedTags()["logs"], 2)
	assert.Equal(t, "platform", storedTags()["logs"][1].Value.GetValue())

	omitted := putConfigCtx(`{"client_config":{"log_retention_days":8}}`)
	h.updateConfig(omitted)
	require.Equal(t, fasthttp.StatusOK, omitted.Response.StatusCode(), string(omitted.Response.Body()))
	assert.Len(t, storedTags()["logs"], 2, "an omitted field keeps the stored tags")

	for _, body := range []string{
		`{"client_config":{"object_storage_tags":{"logs":[{"key":"p","field":"nope"}]}}}`,
		`{"client_config":{"object_storage_tags":{"logs":[{"key":"team","value":"a,b"}]}}}`,
		`{"client_config":{"object_storage_tags":{"logs":[{"key":"env","value":"env.BIFROST_TEST_TAG_UNSET"}]}}}`,
		`{"client_config":{"object_storage_tags":{"traces":[]}}}`,
	} {
		refused := putConfigCtx(body)
		h.updateConfig(refused)
		assert.Equal(t, fasthttp.StatusBadRequest, refused.Response.StatusCode(), "%s: %s", body, refused.Response.Body())
		assert.Contains(t, string(refused.Response.Body()), "object_storage_tags")
		assert.Len(t, storedTags()["logs"], 2, "%s left the stored tags unchanged", body)
	}

	reset := putConfigCtx(`{"client_config":{"log_retention_days":8,"object_storage_tags":{}}}`)
	h.updateConfig(reset)
	require.Equal(t, fasthttp.StatusOK, reset.Response.StatusCode(), string(reset.Response.Body()))
	assert.Empty(t, storedTags(), "an empty object resets every table to defaults")
}

// A save from another settings page resends the stored tags; an env var unset on this node must not block it.
func TestUpdateConfig_UnchangedObjectStorageTagsSkipEnvCheck(t *testing.T) {
	SetLogger(&mockLogger{})
	store := newRealOAuth2Store(t)
	cfg := newTestOAuth2Config(t, store, configtables.MCPServerAuthModeHeaders, false)
	cc := *cfg.ClientSettings()
	cc.ObjectStorageTags = configtables.ObjectStorageTags{"logs": {{Key: "env", Value: schemas.NewSecretVar("env.BIFROST_TEST_TAG_UNSET")}}}
	require.NoError(t, store.UpdateClientConfig(bgCtx(), &cc))
	require.NoError(t, cfg.RefreshClientSettings(bgCtx()))
	h := &ConfigHandler{store: cfg, manager: stubConfigManager{config: cfg}}

	resent := putConfigCtx(`{"client_config":{"log_retention_days":8,"object_storage_tags":{"logs":[{"key":"env","value":{"value":"<REDACTED>","ref":"env.BIFROST_TEST_TAG_UNSET","type":"env"}}]}}}`)
	h.updateConfig(resent)
	require.Equal(t, fasthttp.StatusOK, resent.Response.StatusCode(), string(resent.Response.Body()))
}

// TestUpdateConfig_SafeguardThresholds checks that a config save stores the thresholds it sends,
// keeps an omitted one, clears a null one, refuses one outside 1 to 100 with nothing changed, and
// that review then uses what was stored.
func TestUpdateConfig_SafeguardThresholds(t *testing.T) {
	SetLogger(&mockLogger{})
	store := newRealOAuth2Store(t)
	cfg := newTestOAuth2Config(t, store, configtables.MCPServerAuthModeHeaders, false)
	h := &ConfigHandler{store: cfg, manager: stubConfigManager{config: cfg}}
	for _, tc := range []struct {
		name                       string
		fields                     string
		status                     int
		classifier, reviewer, body string
	}{
		{"both thresholds are saved", `,"safeguards_classifier_threshold":20,"safeguards_reviewer_threshold":70`, 200, "20", "70", ""},
		{"an omitted threshold keeps its stored value", `,"safeguards_reviewer_threshold":80`, 200, "20", "80", ""},
		{"a classifier threshold of 0 is refused and nothing changes", `,"safeguards_classifier_threshold":0`, 400, "20", "80", "safeguards_classifier_threshold must be a whole number from 1 to 100"},
		{"a reviewer threshold of 101 is refused and nothing changes", `,"safeguards_reviewer_threshold":101`, 400, "20", "80", "safeguards_reviewer_threshold must be a whole number from 1 to 100"},
		{"null clears a threshold back to the default", `,"safeguards_classifier_threshold":null`, 200, "", "80", ""},
	} {
		req := putConfigCtx(`{"client_config":{"log_retention_days":8` + tc.fields + `}}`)
		h.updateConfig(req)
		require.Equal(t, tc.status, req.Response.StatusCode(), "%s: %s", tc.name, req.Response.Body())
		require.Contains(t, string(req.Response.Body()), tc.body, tc.name)
		stored, err := store.GetClientConfig(bgCtx())
		require.NoError(t, err)
		show := func(t *int) string {
			if t == nil {
				return ""
			}
			return strconv.Itoa(*t)
		}
		require.Equal(t, tc.classifier, show(stored.SafeguardsClassifierThreshold), tc.name)
		require.Equal(t, tc.reviewer, show(stored.SafeguardsReviewerThreshold), tc.name)
		classifier, reviewer := cfg.SafeguardThresholds()
		want := func(s string) int {
			if s == "" {
				return schemas.DefaultSafeguardThreshold
			}
			n, _ := strconv.Atoi(s)
			return n
		}
		require.Equal(t, want(tc.classifier), classifier, "review uses the saved classifier threshold: %s", tc.name)
		require.Equal(t, want(tc.reviewer), reviewer, "review uses the saved reviewer threshold: %s", tc.name)
	}
}

// TestUpdateConfig_RefusedClassifierPairAppliesNothing checks that a save refused for its
// classifier pair changes neither the running drop_excess_requests setting nor the stored config.
func TestUpdateConfig_RefusedClassifierPairAppliesNothing(t *testing.T) {
	SetLogger(&mockLogger{})
	store := newRealOAuth2Store(t)
	cfg := newTestOAuth2Config(t, store, configtables.MCPServerAuthModeHeaders, false)
	recorder := &dropExcessRecorder{stubConfigManager: stubConfigManager{config: cfg}}
	h := &ConfigHandler{store: cfg, manager: recorder}
	for name, pair := range map[string]string{
		"a decisions model as reviewer": `{"classifier":{"provider":"openai","model":"gpt-6-luna"},"reviewer":{"provider":"openai","model":"gpt-6-luna"}}`,
		"a pair missing its reviewer":   `{"classifier":{"provider":"openai","model":"only"}}`,
	} {
		req := putConfigCtx(`{"client_config":{"log_retention_days":8,"drop_excess_requests":true,"safeguards_classifier":` + pair + `}}`)
		h.updateConfig(req)
		require.Equal(t, fasthttp.StatusBadRequest, req.Response.StatusCode(), "%s: %s", name, req.Response.Body())
		require.Empty(t, recorder.applied, "%s: drop_excess_requests was applied before the pair was refused", name)
		stored, err := store.GetClientConfig(bgCtx())
		require.NoError(t, err)
		require.False(t, stored.DropExcessRequests, name)
		require.Nil(t, stored.SafeguardsClassifier, name)
	}
}

func TestUpdateConfig_SafeguardsClassifier(t *testing.T) {
	SetLogger(&mockLogger{})
	store := newRealOAuth2Store(t)
	cfg := newTestOAuth2Config(t, store, configtables.MCPServerAuthModeHeaders, false)
	h := &ConfigHandler{store: cfg, manager: stubConfigManager{config: cfg}}
	for _, tc := range []struct {
		field, want string
		status      int
	}{
		{`,"safeguards_classifier":{"classifier":{"provider":"openai","model":"reviewer"},"reviewer":{"provider":"openai","model":"deep"}}`, "openai/reviewer", 200}, {"", "openai/reviewer", 200}, {`,"safeguards_classifier":{"classifier":{"provider":"openai","model":"only"}}`, "openai/reviewer", 400},
		// A decisions model cannot review: the reviewer reasons and names a rule, which needs a chat model.
		{`,"safeguards_classifier":{"classifier":{"provider":"openai","model":"gpt-6-luna"},"reviewer":{"provider":"openai","model":"gpt-6-luna"}}`, "openai/reviewer", 400},
		// A decisions model can classify.
		{`,"safeguards_classifier":{"classifier":{"provider":"openai","model":"gpt-6-luna"},"reviewer":{"provider":"openai","model":"deep"}}`, "openai/gpt-6-luna", 200}, {`,"safeguards_classifier":null`, "", 200},
	} {
		req := putConfigCtx(`{"client_config":{"log_retention_days":8` + tc.field + `}}`)
		h.updateConfig(req)
		require.Equal(t, tc.status, req.Response.StatusCode(), string(req.Response.Body()))
		stored, err := store.GetClientConfig(bgCtx())
		require.NoError(t, err)
		_, global, _ := cfg.SafeguardModels("")
		require.Equal(t, stored.SafeguardsClassifier, global)
		if tc.want == "" {
			require.Nil(t, global)
		} else {
			require.NotNil(t, global)
			require.Equal(t, tc.want, global.Classifier.QualifiedName())
			require.Equal(t, "openai/deep", global.Reviewer.QualifiedName())
		}
	}
}
