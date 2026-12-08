package agent

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/require"
)

// signInLink is the Bifrost page fakeUserOAuth hands out for a sign-in.
const signInLink = "http://gateway/workspace/mcp-sessions/auth?flow=flow-1#t=temp"

type agentSignIn struct {
	name     string
	spec     schemas.AgentOAuthClientSpec
	mode     schemas.MCPAuthMode
	identity string
}

type tokenRejection struct {
	mode     schemas.MCPAuthMode
	identity string
	name     string
	token    string
}

// fakeUserOAuth answers per-user token lookups from tokens, keyed by
// "<mode>/<identity>", and records sign-ins, rejections and evictions.
type fakeUserOAuth struct {
	mu          sync.Mutex
	tokens      map[string]string
	lookupErr   error
	initiateErr error
	lookups     int
	signIns     []agentSignIn
	rejections  []tokenRejection
	evicted     []string
}

func (f *fakeUserOAuth) GetAgentUserAccessToken(_ context.Context, mode schemas.MCPAuthMode, identity, _ string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lookups++
	if f.lookupErr != nil {
		return "", f.lookupErr
	}
	if token, ok := f.tokens[string(mode)+"/"+identity]; ok {
		return token, nil
	}
	return "", schemas.ErrOAuth2TokenNotFound
}

func (f *fakeUserOAuth) InitiateAgentUserOAuthFlow(ctx context.Context, name string, spec schemas.AgentOAuthClientSpec, mode schemas.MCPAuthMode, _ string) (*schemas.OAuth2FlowInitiation, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	identity := ""
	if bifrostCtx, ok := ctx.(*schemas.BifrostContext); ok {
		identity = bifrostCtx.MCPIdentity(mode)
	}
	f.signIns = append(f.signIns, agentSignIn{name: name, spec: spec, mode: mode, identity: identity})
	if f.initiateErr != nil {
		return nil, "", f.initiateErr
	}
	return &schemas.OAuth2FlowInitiation{AuthorizeURL: signInLink}, "flow-1", nil
}

func (f *fakeUserOAuth) ReportAgentTokenRejected(_ context.Context, mode schemas.MCPAuthMode, identity, name, rejectedToken string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rejections = append(f.rejections, tokenRejection{mode: mode, identity: identity, name: name, token: rejectedToken})
	return nil
}

func (f *fakeUserOAuth) EvictUserTokensByAgent(name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.evicted = append(f.evicted, name)
}

func (f *fakeUserOAuth) takeSignIns() []agentSignIn {
	f.mu.Lock()
	defer f.mu.Unlock()
	signIns := f.signIns
	f.signIns = nil
	return signIns
}

func (f *fakeUserOAuth) takeRejections() []tokenRejection {
	f.mu.Lock()
	defer f.mu.Unlock()
	rejections := f.rejections
	f.rejections = nil
	return rejections
}

// asVirtualKey stamps what governance leaves on a request made with virtual key vk.
func asVirtualKey(vk string) func(context.Context) context.Context {
	return func(ctx context.Context) context.Context {
		return context.WithValue(ctx, schemas.BifrostContextKeyGovernanceVirtualKeyID, vk)
	}
}

// asUser stamps a signed-in user who also sent virtual key vk.
func asUser(user, vk string) func(context.Context) context.Context {
	return func(ctx context.Context) context.Context {
		return context.WithValue(asVirtualKey(vk)(ctx), schemas.BifrostContextKeyUserID, user)
	}
}

func anonymous(ctx context.Context) context.Context { return ctx }

func perUserOAuthAuth() *schemas.UpstreamAuth {
	return &schemas.UpstreamAuth{Type: schemas.MCPAuthTypePerUserOauth, PerUserOAuth: &schemas.AgentPerUserOAuth{
		ClientID:                       schemas.NewSecretVar("agent-app"),
		ClientSecret:                   schemas.NewSecretVar("agent-secret"),
		RegistrationURL:                "https://as.example/register",
		Scopes:                         []string{"tasks.read", "tasks.write"},
		Resource:                       "https://agent.example",
		AuthorizationServerMetadataURL: "https://as.example/.well-known/oauth-authorization-server",
	}}
}

// userOAuthGateway registers agent "tasks" with per_user_oauth runtime auth in
// front of upstream, served over transport, and returns the upstream origin.
func userOAuthGateway(t *testing.T, transport a2a.TransportProtocol, upstream *exchangeUpstream, provider UserOAuthProvider, externalURL string) (*Manager, string) {
	t.Helper()
	cardURL, origin := serveUpstreamAgent(t, transport, upstream, nil)
	m, err := NewManager(context.Background(), &memoryStore{regs: map[string]schemas.AgentRegistration{}}, nil, externalURL, nil, ManagerConfig{PrivateAllowlistProvider: func() []string { return []string{"127.0.0.1"} }, UserOAuth: provider})
	require.NoError(t, err)
	t.Cleanup(m.Close)
	_, err = m.Create(context.Background(), CreateRequest{Name: "tasks", AgentCardURL: cardURL, CredentialOrigins: []string{origin}, RuntimeAuth: perUserOAuthAuth()})
	require.NoError(t, err)
	return m, origin
}

func sendHi(client interface {
	SendMessage(context.Context, *a2a.SendMessageRequest) (a2a.SendMessageResult, error)
}) error {
	_, err := client.SendMessage(context.Background(), &a2a.SendMessageRequest{Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("hi"))})
	return err
}

// errorInfoMetadata returns the ErrorInfo metadata an A2A error carries.
func errorInfoMetadata(t *testing.T, err error) map[string]string {
	t.Helper()
	var a2aErr *a2a.Error
	require.ErrorAs(t, err, &a2aErr)
	metadata := map[string]string{}
	switch values := a2aErr.ErrorInfo().Value["metadata"].(type) {
	case map[string]string:
		metadata = values
	case map[string]any:
		for key, value := range values {
			metadata[key] = fmt.Sprint(value)
		}
	}
	return metadata
}

// Each caller is forwarded with their own token: a virtual key's, and a
// signed-in user's ahead of the virtual key they also sent, on every binding.
func TestUserOAuthForwardsTheOwnersToken(t *testing.T) {
	for _, transport := range []a2a.TransportProtocol{a2a.TransportProtocolJSONRPC, a2a.TransportProtocolHTTPJSON, a2a.TransportProtocolGRPC} {
		upstream := &exchangeUpstream{}
		provider := &fakeUserOAuth{tokens: map[string]string{"vk/vk-a": "token-vk-a", "vk/vk-b": "token-vk-b", "user/user-1": "token-user-1"}}
		m, _ := userOAuthGateway(t, transport, upstream, provider, "http://gateway")
		for _, test := range []struct {
			name   string
			caller func(context.Context) context.Context
			want   string
		}{
			{"virtual key a", asVirtualKey("vk-a"), "Bearer token-vk-a"},
			{"virtual key b", asVirtualKey("vk-b"), "Bearer token-vk-b"},
			{"user with a virtual key", asUser("user-1", "vk-a"), "Bearer token-user-1"},
		} {
			for binding, client := range gatewayBindingsAs(t, m, "tasks", test.caller) {
				t.Run(fmt.Sprintf("%s on %s to a %s upstream", test.name, binding, transport), func(t *testing.T) {
					require.NoError(t, sendHi(client))
					require.Equal(t, []upstreamCall{{method: "SendMessage", authorization: test.want}}, upstream.take())
				})
			}
		}
		require.Empty(t, provider.takeSignIns())
	}
}

// A caller without a token gets the native Unauthenticated error on every
// binding, with the sign-in link in its ErrorInfo metadata and never in its
// message; the upstream is not called. The sign-in is started for the caller
// with the agent's settings and the gateway's own URLs.
func TestUserOAuthWithoutATokenAsksTheCallerToSignIn(t *testing.T) {
	owners := []struct {
		name     string
		caller   func(context.Context) context.Context
		mode     schemas.MCPAuthMode
		identity string
	}{
		{"virtual key", asVirtualKey("vk-a"), schemas.MCPAuthModeVK, "vk-a"},
		{"user", asUser("user-1", "vk-a"), schemas.MCPAuthModeUser, "user-1"},
	}
	for _, lookupErr := range []error{nil, fmt.Errorf("refresh rejected: %w", schemas.ErrOAuth2TokenExpired)} {
		upstream := &exchangeUpstream{}
		provider := &fakeUserOAuth{lookupErr: lookupErr}
		m, origin := userOAuthGateway(t, a2a.TransportProtocolJSONRPC, upstream, provider, "http://gateway")
		view, err := m.Get(context.Background(), "tasks")
		require.NoError(t, err)
		for _, owner := range owners {
			for binding, client := range gatewayBindingsAs(t, m, "tasks", owner.caller) {
				t.Run(fmt.Sprintf("%s, %v, on %s", owner.name, lookupErr, binding), func(t *testing.T) {
					err := sendHi(client)
					require.ErrorIs(t, err, a2a.ErrUnauthenticated)
					require.ErrorContains(t, err, "sign in to agent tasks to continue: open the sign-in link in this error's details")
					require.NotContains(t, err.Error(), signInLink)
					metadata := errorInfoMetadata(t, err)
					require.Equal(t, "tasks", metadata["agent"])
					require.Equal(t, signInLink, metadata["authorizationUrl"])
					require.Empty(t, upstream.take())

					config := perUserOAuthAuth().PerUserOAuth
					require.Equal(t, []agentSignIn{{name: "tasks", mode: owner.mode, identity: owner.identity, spec: schemas.AgentOAuthClientSpec{
						AgentCardURL:      view.AgentCardURL,
						ResourceURL:       origin + "/rpc",
						MetadataURL:       config.AuthorizationServerMetadataURL,
						RegistrationURL:   &config.RegistrationURL,
						Scopes:            config.Scopes,
						Resource:          config.Resource,
						ClientID:          config.ClientID,
						ClientSecret:      config.ClientSecret,
						ClientMetadataURL: "http://gateway/api/oauth/agent-client-metadata.json",
						ClientName:        "Bifrost Agent Gateway",
						RedirectURI:       "http://gateway/api/oauth/callback",
					}}}, provider.takeSignIns())
				})
			}
		}
	}
}

// What stops a sign-in from starting is reported without starting one where
// nothing could, and without the link or the provider's reason otherwise.
func TestUserOAuthSignInRefusals(t *testing.T) {
	for _, test := range []struct {
		name        string
		caller      func(context.Context) context.Context
		externalURL string
		lookupErr   error
		initiateErr error
		want        error
		message     string
		signIns     int
	}{
		{"no caller identity", anonymous, "http://gateway", nil, nil, a2a.ErrUnauthenticated, "agent tasks needs each caller to sign in: send a virtual key or sign in to Bifrost, then retry", 0},
		{"no external URL", asVirtualKey("vk-a"), "", nil, nil, a2a.ErrInternalError, "agent tasks needs callers to sign in, but this gateway has no external URL to receive the sign-in", 0},
		{"token lookup failed", asVirtualKey("vk-a"), "http://gateway", errors.New("database is down"), nil, a2a.ErrInternalError, "per-user OAuth for agent tasks failed", 0},
		{"client registered for another URL", asVirtualKey("vk-a"), "http://gateway", nil, schemas.ErrAgentOAuthRedirectChanged, a2a.ErrInternalError, "the OAuth client for agent tasks was registered for a different Bifrost URL: an admin must re-register it", 1},
		{"settings changed while the client was prepared", asVirtualKey("vk-a"), "http://gateway", nil, schemas.ErrAgentOAuthSettingsChanged, a2a.ErrUnauthenticated, "the settings of agent tasks changed while its sign-in was prepared: retry the request", 1},
		{"client preparation failed", asVirtualKey("vk-a"), "http://gateway", nil, errors.New("registration refused by https://as.example/register"), a2a.ErrInternalError, "the sign-in to agent tasks could not be started: the gateway logs say why", 1},
	} {
		t.Run(test.name, func(t *testing.T) {
			upstream := &exchangeUpstream{}
			provider := &fakeUserOAuth{lookupErr: test.lookupErr, initiateErr: test.initiateErr}
			m, _ := userOAuthGateway(t, a2a.TransportProtocolJSONRPC, upstream, provider, test.externalURL)
			err := sendHi(gatewayBindingsAs(t, m, "tasks", test.caller)["JSON-RPC"])
			require.ErrorIs(t, err, test.want)
			require.ErrorContains(t, err, test.message)
			require.NotContains(t, err.Error(), "as.example")
			require.Len(t, provider.takeSignIns(), test.signIns)
			require.Empty(t, upstream.take())
		})
	}
}

// Without a provider, per_user_oauth agents fail closed.
func TestUserOAuthWithoutProviderFailsClosed(t *testing.T) {
	upstream := &exchangeUpstream{}
	m, _ := userOAuthGateway(t, a2a.TransportProtocolJSONRPC, upstream, nil, "http://gateway")
	err := sendHi(gatewayBindingsAs(t, m, "tasks", asVirtualKey("vk-a"))["JSON-RPC"])
	require.ErrorIs(t, err, a2a.ErrInternalError)
	require.ErrorContains(t, err, "per-user OAuth is not available on this gateway")
	require.Empty(t, upstream.take())
}

// An upstream 401 reports the token the call was sent with, for the caller who
// owns it, once and without retrying the request, on every upstream transport
// and for streams.
func TestUpstreamUnauthorizedReportsTheCallersToken(t *testing.T) {
	unauthorized := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusUnauthorized) })
	}
	for _, test := range []struct {
		name      string
		transport a2a.TransportProtocol
		wrap      func(http.Handler) http.Handler
	}{
		{"JSON-RPC error", a2a.TransportProtocolJSONRPC, nil},
		{"JSON-RPC HTTP 401", a2a.TransportProtocolJSONRPC, unauthorized},
		{"HTTP+JSON error", a2a.TransportProtocolHTTPJSON, nil},
		{"gRPC", a2a.TransportProtocolGRPC, nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			upstream := &exchangeUpstream{fail: a2a.ErrUnauthenticated}
			provider := &fakeUserOAuth{tokens: map[string]string{"user/user-1": "token-user-1"}}
			cardURL, origin := serveUpstreamAgent(t, test.transport, upstream, test.wrap)
			m, err := NewManager(context.Background(), &memoryStore{regs: map[string]schemas.AgentRegistration{}}, nil, "http://gateway", nil, ManagerConfig{PrivateAllowlistProvider: func() []string { return []string{"127.0.0.1"} }, UserOAuth: provider})
			require.NoError(t, err)
			t.Cleanup(m.Close)
			_, err = m.Create(context.Background(), CreateRequest{Name: "tasks", AgentCardURL: cardURL, CredentialOrigins: []string{origin}, RuntimeAuth: perUserOAuthAuth()})
			require.NoError(t, err)
			client := gatewayBindingsAs(t, m, "tasks", asUser("user-1", "vk-a"))["JSON-RPC"]
			want := []tokenRejection{{mode: schemas.MCPAuthModeUser, identity: "user-1", name: "tasks", token: "token-user-1"}}

			require.Error(t, sendHi(client))
			require.Equal(t, want, provider.takeRejections())
			if test.wrap == nil {
				require.Len(t, upstream.take(), 1, "the request is not retried")
			}

			var streamErr error
			for _, err := range client.SendStreamingMessage(context.Background(), &a2a.SendMessageRequest{Message: a2a.NewMessage(a2a.MessageRoleUser, a2a.NewTextPart("hi"))}) {
				streamErr = err
			}
			require.Error(t, streamErr)
			require.Equal(t, want, provider.takeRejections(), "a stream ending in 401 reports once")
		})
	}
}

// Other upstream failures report nothing.
func TestUpstreamFailureOtherThanUnauthorizedReportsNothing(t *testing.T) {
	upstream := &exchangeUpstream{fail: a2a.ErrTaskNotFound}
	provider := &fakeUserOAuth{tokens: map[string]string{"vk/vk-a": "token-vk-a"}}
	m, _ := userOAuthGateway(t, a2a.TransportProtocolJSONRPC, upstream, provider, "http://gateway")
	require.ErrorIs(t, sendHi(gatewayBindingsAs(t, m, "tasks", asVirtualKey("vk-a"))["JSON-RPC"]), a2a.ErrTaskNotFound)
	require.Empty(t, provider.takeRejections())
}

// Updating or deleting a per_user_oauth agent drops every caller's cached token for it.
func TestUserOAuthTokensAreEvictedWithTheRegistration(t *testing.T) {
	upstream := &exchangeUpstream{}
	provider := &fakeUserOAuth{}
	m, _ := userOAuthGateway(t, a2a.TransportProtocolJSONRPC, upstream, provider, "http://gateway")
	view, err := m.Get(context.Background(), "tasks")
	require.NoError(t, err)
	evicted := func() []string {
		provider.mu.Lock()
		defer provider.mu.Unlock()
		names := provider.evicted
		provider.evicted = nil
		return names
	}
	evicted()
	_, err = m.Update(context.Background(), "tasks", UpdateRequest{AgentCardURL: &view.AgentCardURL, Enabled: boolPtr(true), CredentialOrigins: view.CredentialOrigins, RuntimeAuth: view.RuntimeAuth.Redacted()})
	require.NoError(t, err)
	require.Contains(t, evicted(), "tasks", "update")
	require.NoError(t, m.Delete(context.Background(), "tasks"))
	require.Contains(t, evicted(), "tasks", "delete")
}

// An update that echoes masked per_user_oauth secrets keeps the stored ones,
// and a masked secret with nothing stored is refused.
func TestUpdatePreservesMaskedPerUserOAuthSecrets(t *testing.T) {
	upstream, _, _ := fixture(t, nil, nil)
	t.Cleanup(upstream.Close)
	store := &memoryStore{regs: map[string]schemas.AgentRegistration{}}
	m, err := NewManager(context.Background(), store, nil, "http://gateway", nil, ManagerConfig{PrivateAllowlistProvider: func() []string { return []string{"127.0.0.1"} }})
	require.NoError(t, err)
	t.Cleanup(m.Close)
	cardURL := upstream.URL + agentCardPath
	_, err = m.Create(context.Background(), CreateRequest{Name: "tasks", AgentCardURL: cardURL, RuntimeAuth: perUserOAuthAuth()})
	require.NoError(t, err)
	view, err := m.Get(context.Background(), "tasks")
	require.NoError(t, err)
	require.True(t, view.RuntimeAuth.PerUserOAuth.ClientSecret.IsMaskedPlaceholder())

	update := func(name string, auth *schemas.UpstreamAuth) error {
		_, err := m.Update(context.Background(), name, UpdateRequest{AgentCardURL: &cardURL, Enabled: boolPtr(true), RuntimeAuth: auth})
		return err
	}
	require.NoError(t, update("tasks", view.RuntimeAuth.Redacted()))
	stored := store.regs["tasks"].RuntimeAuth.PerUserOAuth
	require.Equal(t, "agent-app", stored.ClientID.GetValue())
	require.Equal(t, "agent-secret", stored.ClientSecret.GetValue())

	_, err = m.Create(context.Background(), CreateRequest{Name: "plain", AgentCardURL: cardURL})
	require.NoError(t, err)
	require.ErrorContains(t, update("plain", perUserOAuthAuth().Redacted()), "cannot preserve missing upstream per_user_oauth credentials")
}

// per_user_oauth is runtime-only, keeps the caller's credential from replacing
// the signed-in token, and has its block checked.
func TestValidateCallerBoundAuthPerUserOAuth(t *testing.T) {
	require.NoError(t, ValidateCallerBoundAuth(nil, perUserOAuthAuth(), false))
	require.NoError(t, ValidateCallerBoundAuth(nil, &schemas.UpstreamAuth{Type: schemas.MCPAuthTypePerUserOauth}, false), "every field is optional")
	require.EqualError(t, ValidateCallerBoundAuth(&schemas.UpstreamAuth{Type: schemas.MCPAuthTypePerUserOauth}, nil, false), "discovery_auth cannot use per_user_oauth: agent card discovery has no caller to sign in")
	require.EqualError(t, ValidateCallerBoundAuth(nil, perUserOAuthAuth(), true), "forward_accepted_credential_overrides_auth cannot be used with per_user_oauth runtime auth: the caller's credential would replace their signed-in token")

	for _, test := range []struct {
		name   string
		mutate func(*schemas.AgentPerUserOAuth)
		want   string
	}{
		{"relative token URL", func(c *schemas.AgentPerUserOAuth) { c.TokenURL = "/token" }, "per_user_oauth.token_url must be an absolute HTTP(S) URL without user info or fragment"},
		{"authorize URL with user info", func(c *schemas.AgentPerUserOAuth) { c.AuthorizeURL = "https://user:pass@as.example/authorize" }, "per_user_oauth.authorize_url must be an absolute HTTP(S) URL without user info or fragment"},
		{"metadata URL with a fragment", func(c *schemas.AgentPerUserOAuth) {
			c.AuthorizationServerMetadataURL = "https://as.example/metadata#x"
		}, "per_user_oauth.authorization_server_metadata_url must be an absolute HTTP(S) URL without user info or fragment"},
		{"non-HTTP resource", func(c *schemas.AgentPerUserOAuth) { c.Resource = "urn:agent" }, "per_user_oauth.resource must be an absolute HTTP(S) URL without user info or fragment"},
		{"scope with a space", func(c *schemas.AgentPerUserOAuth) { c.Scopes = []string{"a b"} }, "per_user_oauth.scopes cannot contain an empty scope or whitespace"},
		{"scope with a carriage return", func(c *schemas.AgentPerUserOAuth) { c.Scopes = []string{"tasks.read\rtasks.write"} }, "per_user_oauth.scopes cannot contain an empty scope or whitespace"},
		{"secret without a client", func(c *schemas.AgentPerUserOAuth) { c.ClientID = nil }, "per_user_oauth.client_secret needs per_user_oauth.client_id"},
		{"client document with a client", func(c *schemas.AgentPerUserOAuth) { c.UseClientMetadataDocument = true }, "per_user_oauth.use_client_metadata_document cannot be combined with per_user_oauth.client_id: the document's URL is the client ID"},
	} {
		t.Run(test.name, func(t *testing.T) {
			auth := perUserOAuthAuth()
			test.mutate(auth.PerUserOAuth)
			require.EqualError(t, ValidateCallerBoundAuth(nil, auth, false), test.want)
		})
	}

	require.EqualError(t, validateUpstreamAuth(&schemas.UpstreamAuth{Type: schemas.MCPAuthTypeHeaders, Headers: map[string]schemas.SecretVar{"X-Key": *schemas.NewSecretVar("v")}, PerUserOAuth: &schemas.AgentPerUserOAuth{}}), "per_user_oauth can only be set when the auth type is per_user_oauth")
}

// resettingStore is a memoryStore that keeps per_user_oauth clients and
// records which agents had theirs reset; like the config store, it answers
// ErrNotFound for an agent that is missing or does not use per_user_oauth.
type resettingStore struct {
	*memoryStore
	resets []string
}

func (s *resettingStore) ResetAgentOauthClient(_ context.Context, name string) error {
	s.mu.Lock()
	reg, ok := s.regs[name]
	s.mu.Unlock()
	if !ok || reg.RuntimeAuth == nil || reg.RuntimeAuth.Type != schemas.MCPAuthTypePerUserOauth {
		return ErrNotFound
	}
	s.resets = append(s.resets, name)
	return nil
}

// A dashboard sign-in starts the caller's own flow (the user's, else the
// virtual key's) with the same client spec a call would, and only for an
// agent that uses per_user_oauth.
func TestStartUserSignIn(t *testing.T) {
	upstream := &exchangeUpstream{}
	provider := &fakeUserOAuth{}
	m, origin := userOAuthGateway(t, a2a.TransportProtocolJSONRPC, upstream, provider, "http://gateway")
	cardURL, plainOrigin := serveUpstreamAgent(t, a2a.TransportProtocolJSONRPC, upstream, nil)
	_, err := m.Create(context.Background(), CreateRequest{Name: "plain", AgentCardURL: cardURL, CredentialOrigins: []string{plainOrigin}})
	require.NoError(t, err)
	callerCtx := func(caller func(context.Context) context.Context) *schemas.BifrostContext {
		ctx := schemas.NewBifrostContext(caller(context.Background()), time.Now().Add(time.Minute))
		t.Cleanup(ctx.Cancel)
		return ctx
	}

	flowID, err := m.StartUserSignIn(callerCtx(asUser("user-1", "vk-a")), "tasks", "home")
	require.NoError(t, err)
	require.Equal(t, "flow-1", flowID)
	signIns := provider.takeSignIns()
	require.Len(t, signIns, 1)
	require.Equal(t, schemas.MCPAuthModeUser, signIns[0].mode)
	require.Equal(t, "user-1", signIns[0].identity)
	require.Equal(t, origin+"/rpc", signIns[0].spec.ResourceURL)
	require.Equal(t, "http://gateway/api/oauth/callback", signIns[0].spec.RedirectURI)

	_, err = m.StartUserSignIn(callerCtx(asVirtualKey("vk-a")), "tasks", "")
	require.NoError(t, err)
	require.Equal(t, schemas.MCPAuthModeVK, provider.takeSignIns()[0].mode)

	for _, name := range []string{"plain", "missing"} {
		_, err = m.StartUserSignIn(callerCtx(asUser("user-1", "")), name, "")
		require.ErrorIs(t, err, ErrNotFound, name)
	}
	_, err = m.StartUserSignIn(callerCtx(anonymous), "tasks", "")
	require.ErrorIs(t, err, a2a.ErrUnauthenticated)
	require.Empty(t, provider.takeSignIns())
}

// Re-registering resets a per_user_oauth agent's client in the store and drops
// its callers' cached tokens; other agents and stores without OAuth clients
// are refused.
func TestResetUserOAuthClient(t *testing.T) {
	upstream := &exchangeUpstream{}
	cardURL, origin := serveUpstreamAgent(t, a2a.TransportProtocolJSONRPC, upstream, nil)
	store := &resettingStore{memoryStore: &memoryStore{regs: map[string]schemas.AgentRegistration{}}}
	provider := &fakeUserOAuth{}
	m, err := NewManager(context.Background(), store, nil, "http://gateway", nil, ManagerConfig{PrivateAllowlistProvider: func() []string { return []string{"127.0.0.1"} }, UserOAuth: provider})
	require.NoError(t, err)
	t.Cleanup(m.Close)
	_, err = m.Create(context.Background(), CreateRequest{Name: "tasks", AgentCardURL: cardURL, CredentialOrigins: []string{origin}, RuntimeAuth: perUserOAuthAuth()})
	require.NoError(t, err)
	_, err = m.Create(context.Background(), CreateRequest{Name: "plain", AgentCardURL: cardURL, CredentialOrigins: []string{origin}})
	require.NoError(t, err)
	disabled := false
	_, err = m.Create(context.Background(), CreateRequest{Name: "paused", AgentCardURL: cardURL, CredentialOrigins: []string{origin}, RuntimeAuth: perUserOAuthAuth(), Enabled: &disabled})
	require.NoError(t, err)
	provider.evicted = nil

	require.NoError(t, m.ResetUserOAuthClient(context.Background(), "tasks"))
	require.Equal(t, []string{"tasks"}, store.resets)
	require.Equal(t, []string{"tasks"}, provider.evicted)
	require.NoError(t, m.ResetUserOAuthClient(context.Background(), "paused"), "a disabled agent's client is reset too")
	require.Equal(t, []string{"tasks", "paused"}, store.resets)
	require.Equal(t, []string{"tasks", "paused"}, provider.evicted)
	require.ErrorIs(t, m.ResetUserOAuthClient(context.Background(), "plain"), ErrNotFound)
	require.Equal(t, []string{"tasks", "paused"}, store.resets)

	plain, _ := userOAuthGateway(t, a2a.TransportProtocolJSONRPC, upstream, provider, "http://gateway")
	require.ErrorContains(t, plain.ResetUserOAuthClient(context.Background(), "tasks"), "does not keep per-user OAuth clients")
}
