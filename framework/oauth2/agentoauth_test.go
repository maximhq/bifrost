package oauth2

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/encrypt"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const agentTestRedirect = "https://bifrost.example.com/api/oauth/callback"

// agentAuthServer is an authorization server publishing RFC 8414 metadata,
// registering clients (RFC 7591) and refreshing tokens, counting each.
type agentAuthServer struct {
	*httptest.Server
	registrations atomic.Int32
	refreshes     atomic.Int32
	issuer        string // the issuer the metadata names; the server URL when empty
	// registering, when set, is signalled as each registration starts, and the
	// response waits until registerGate is closed.
	registering  chan struct{}
	registerGate chan struct{}
}

func newAgentAuthServer(t *testing.T) *agentAuthServer {
	t.Helper()
	as := &agentAuthServer{}
	mux := http.NewServeMux()
	metadata := func(w http.ResponseWriter, _ *http.Request) {
		issuer := as.issuer
		if issuer == "" {
			issuer = as.URL
		}
		json.NewEncoder(w).Encode(map[string]any{
			"issuer":                 issuer,
			"authorization_endpoint": as.URL + "/authorize",
			"token_endpoint":         as.URL + "/token",
			"registration_endpoint":  as.URL + "/register",
			"scopes_supported":       []string{"repo"},
		})
	}
	mux.HandleFunc("/.well-known/oauth-authorization-server", metadata)
	mux.HandleFunc("/custom/metadata", metadata)
	mux.HandleFunc("/missing/metadata", http.NotFound)
	mux.HandleFunc("/register", func(w http.ResponseWriter, _ *http.Request) {
		n := as.registrations.Add(1)
		if as.registering != nil {
			as.registering <- struct{}{}
			<-as.registerGate
		}
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(map[string]any{"client_id": fmt.Sprintf("registered-%d", n)})
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, _ *http.Request) {
		n := as.refreshes.Add(1)
		json.NewEncoder(w).Encode(map[string]any{
			"access_token":  fmt.Sprintf("refreshed-%d", n),
			"refresh_token": fmt.Sprintf("refresh-%d", n),
			"token_type":    "bearer",
			"expires_in":    3600,
		})
	})
	as.Server = httptest.NewServer(mux)
	t.Cleanup(as.Close)
	return as
}

// unguardedAgentStore stores prepared agent clients without checking the
// registration, for tests of preparation itself; the check has its own test.
type unguardedAgentStore struct{ configstore.ConfigStore }

func (s unguardedAgentStore) CreateAgentOauthClient(ctx context.Context, _, _ string, _ *schemas.AgentPerUserOAuth, client *tables.TableOauthConfig) error {
	return s.CreateOauthConfig(ctx, client)
}

// newAgentOAuthStore opens a SQLite config store, the one every node of a
// test shares, that stores prepared agent clients without a registration.
func newAgentOAuthStore(t *testing.T) configstore.ConfigStore {
	return unguardedAgentStore{newSQLiteStore(t)}
}

// newSQLiteStore opens a SQLite config store.
func newSQLiteStore(t *testing.T) configstore.ConfigStore {
	t.Helper()
	ctx := context.Background()
	store, err := configstore.NewConfigStore(ctx, &configstore.Config{
		Enabled: true,
		Type:    configstore.ConfigStoreTypeSQLite,
		Config:  &configstore.SQLiteConfig{Path: t.TempDir() + "/config.db"},
	}, bifrost.NewDefaultLogger(schemas.LogLevelError))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close(ctx) })
	return store
}

// contendedLockStore reports, once, a refused attempt to take a lock whose
// key contains key, so a test knows a second caller is waiting on it.
type contendedLockStore struct {
	configstore.ConfigStore
	key       string
	contended chan struct{}
	once      sync.Once
}

func (s *contendedLockStore) TryAcquireLock(ctx context.Context, lock *tables.TableDistributedLock) (bool, error) {
	acquired, err := s.ConfigStore.TryAcquireLock(ctx, lock)
	if err == nil && !acquired && strings.Contains(lock.LockKey, s.key) {
		s.once.Do(func() { close(s.contended) })
	}
	return acquired, err
}

// TestPrepareAgentOAuthClient_RegistersOncePerAgent pins that the first
// sign-ins for an agent, racing on two nodes, register one client from the
// entered metadata document and store it under the agent's derived ID, and
// that later sign-ins reuse it. The first registration is held open until the
// other node has been refused the agent's client lock, so the two overlap.
func TestPrepareAgentOAuthClient_RegistersOncePerAgent(t *testing.T) {
	as := newAgentAuthServer(t)
	as.registering, as.registerGate = make(chan struct{}, 2), make(chan struct{})
	store := &contendedLockStore{ConfigStore: newAgentOAuthStore(t), key: agentClientLockPrefix + "github", contended: make(chan struct{})}
	logger := bifrost.NewDefaultLogger(schemas.LogLevelError)
	nodes := []*OAuth2Provider{newCachingProvider(t, store, logger), newCachingProvider(t, store, logger)}
	spec := schemas.AgentOAuthClientSpec{MetadataURL: as.URL + "/.well-known/oauth-authorization-server", ClientName: "Bifrost Agent Gateway", RedirectURI: agentTestRedirect}

	clientIDs := make([]string, len(nodes))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var wg sync.WaitGroup
	for i, node := range nodes {
		wg.Go(func() {
			client, err := node.PrepareAgentOAuthClient(ctx, "github", spec)
			if assert.NoError(t, err) {
				clientIDs[i] = client.GetResolvedClientID()
			}
		})
	}
	select {
	case <-as.registering:
	case <-time.After(10 * time.Second):
		// Stop the preparations before failing, so none outlives the store.
		cancel()
		close(as.registerGate)
		wg.Wait()
		t.Fatal("neither preparation reached client registration")
	}
	select {
	case <-store.contended:
	case <-time.After(10 * time.Second):
		t.Error("the second preparation never waited on the agent's client lock")
	}
	close(as.registerGate)
	wg.Wait()

	assert.Equal(t, int32(1), as.registrations.Load(), "one client per agent across nodes")
	assert.Equal(t, clientIDs[0], clientIDs[1])
	stored, err := store.GetOauthConfigByID(context.Background(), tables.AgentOAuthConfigID("github"))
	require.NoError(t, err)
	require.NotNil(t, stored)
	assert.Equal(t, "agent:github", stored.ID)
	assert.Equal(t, "authorized", stored.Status)
	assert.Empty(t, stored.ServerURL, "an agent's client is never rebound outside a registration write")
	assert.True(t, stored.DynamicallyRegistered)
	assert.Equal(t, as.URL, stored.Issuer)
	assert.Equal(t, as.URL+"/token", stored.TokenURL)
	assert.Equal(t, agentTestRedirect, stored.RedirectURI)

	_, err = nodes[0].PrepareAgentOAuthClient(context.Background(), "github", spec)
	require.NoError(t, err)
	assert.Equal(t, int32(1), as.registrations.Load(), "a prepared client is reused")
}

// TestPrepareAgentOAuthClient_UsesTheEnteredClient pins that an entered
// client and endpoints are stored as entered, without discovery or
// registration.
func TestPrepareAgentOAuthClient_UsesTheEnteredClient(t *testing.T) {
	as := newAgentAuthServer(t)
	p := newCachingProvider(t, newAgentOAuthStore(t), bifrost.NewDefaultLogger(schemas.LogLevelError))

	client, err := p.PrepareAgentOAuthClient(context.Background(), "github", schemas.AgentOAuthClientSpec{
		AuthorizeURL: as.URL + "/authorize",
		TokenURL:     as.URL + "/token",
		ClientID:     schemas.NewSecretVar("entered-client"),
		ClientSecret: schemas.NewSecretVar("entered-secret"),
		Scopes:       []string{"repo"},
		RedirectURI:  agentTestRedirect,
	})
	require.NoError(t, err)
	assert.Equal(t, "entered-client", client.GetResolvedClientID())
	assert.Equal(t, "entered-secret", client.GetResolvedClientSecret())
	assert.False(t, client.DynamicallyRegistered)
	assert.Zero(t, as.registrations.Load())
}

// TestPrepareAgentOAuthClient_RegistersAtTheEnteredDocumentsEndpoint pins
// that entered endpoints without a client register at the registration
// endpoint the entered metadata document advertises when the document names
// the entered token endpoint, and that a document for another token endpoint
// lends none.
func TestPrepareAgentOAuthClient_RegistersAtTheEnteredDocumentsEndpoint(t *testing.T) {
	as := newAgentAuthServer(t)
	p := newCachingProvider(t, newAgentOAuthStore(t), bifrost.NewDefaultLogger(schemas.LogLevelError))

	client, err := p.PrepareAgentOAuthClient(context.Background(), "github", schemas.AgentOAuthClientSpec{
		MetadataURL:  as.URL + "/custom/metadata",
		AuthorizeURL: as.URL + "/authorize",
		TokenURL:     as.URL + "/token",
		RedirectURI:  agentTestRedirect,
	})
	require.NoError(t, err)
	assert.Equal(t, int32(1), as.registrations.Load())
	assert.True(t, client.DynamicallyRegistered)
	assert.Equal(t, "registered-1", client.GetResolvedClientID())
	require.NotNil(t, client.RegistrationURL)
	assert.Equal(t, as.URL+"/register", *client.RegistrationURL)

	_, err = p.PrepareAgentOAuthClient(context.Background(), "gitlab", schemas.AgentOAuthClientSpec{
		MetadataURL:  as.URL + "/custom/metadata",
		AuthorizeURL: as.URL + "/authorize",
		TokenURL:     as.URL + "/other-token",
		RedirectURI:  agentTestRedirect,
	})
	assert.ErrorContains(t, err, "client_id is required")
	assert.Equal(t, int32(1), as.registrations.Load(), "no registration at a document naming another token endpoint")
}

// TestPrepareAgentOAuthClient_RefusesAnotherRedirect pins that a client
// registered while Bifrost was reached at one URL is not used to sign in at
// another, which its authorization server would refuse.
func TestPrepareAgentOAuthClient_RefusesAnotherRedirect(t *testing.T) {
	as := newAgentAuthServer(t)
	p := newCachingProvider(t, newAgentOAuthStore(t), bifrost.NewDefaultLogger(schemas.LogLevelError))
	spec := schemas.AgentOAuthClientSpec{MetadataURL: as.URL + "/custom/metadata", RedirectURI: agentTestRedirect}
	_, err := p.PrepareAgentOAuthClient(context.Background(), "github", spec)
	require.NoError(t, err)

	spec.RedirectURI = "https://moved.example.com/api/oauth/callback"
	_, err = p.PrepareAgentOAuthClient(context.Background(), "github", spec)
	assert.ErrorIs(t, err, schemas.ErrAgentOAuthRedirectChanged)
	assert.Equal(t, int32(1), as.registrations.Load())
}

// TestFetchAuthorizationServerMetadataURL_ChecksWellKnownIssuers pins that a
// metadata URL in a well-known form must name its own issuer, and that any
// other URL is trusted as entered.
func TestFetchAuthorizationServerMetadataURL_ChecksWellKnownIssuers(t *testing.T) {
	as := newAgentAuthServer(t)
	as.issuer = "https://elsewhere.example.com"

	_, err := fetchAuthorizationServerMetadataURL(context.Background(), as.URL+"/.well-known/oauth-authorization-server")
	assert.ErrorIs(t, err, ErrIssuerMismatch)

	metadata, err := fetchAuthorizationServerMetadataURL(context.Background(), as.URL+"/custom/metadata")
	require.NoError(t, err)
	assert.Equal(t, as.URL+"/token", metadata.TokenURL)
}

// TestWellKnownMetadataIssuer pins the issuer each metadata URL form names.
func TestWellKnownMetadataIssuer(t *testing.T) {
	cases := []struct {
		url, issuer string
		ok          bool
	}{
		{"https://as.example.com/.well-known/oauth-authorization-server", "https://as.example.com", true},
		{"https://as.example.com/.well-known/oauth-authorization-server/tenant", "https://as.example.com/tenant", true},
		{"https://as.example.com/.well-known/openid-configuration", "https://as.example.com", true},
		{"https://as.example.com/realms/x/.well-known/openid-configuration", "https://as.example.com/realms/x", true},
		{"https://idp.example/.well-known/oauth-authorization-server/tenant%20one", "https://idp.example/tenant%20one", true},
		{"https://idp.example/realms/tenant%20one/.well-known/openid-configuration", "https://idp.example/realms/tenant%20one", true},
		{"https://as.example.com/.well-known/oauth-authorization-serverx", "", false},
		{"https://as.example.com/metadata.json", "", false},
		{"https://as.example.com/.well-known/openid-configuration?x=1", "", false},
	}
	for _, tc := range cases {
		issuer, ok := wellKnownMetadataIssuer(tc.url)
		assert.Equal(t, tc.ok, ok, tc.url)
		assert.Equal(t, tc.issuer, issuer, tc.url)
	}
}

// seedAgentCredential stores alice's active credential for agent github,
// last written at lastWritten, against a prepared client whose token
// endpoint is as.
func seedAgentCredential(t *testing.T, store configstore.ConfigStore, as *agentAuthServer, lastWritten time.Time) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, store.CreateOauthConfig(ctx, &tables.TableOauthConfig{
		ID:          tables.AgentOAuthConfigID("github"),
		ClientID:    schemas.NewSecretVar("client"),
		TokenURL:    as.URL + "/token",
		RedirectURI: agentTestRedirect,
		Scopes:      "[]",
		Status:      "authorized",
	}))
	alice := "alice"
	tok := &tables.TableMCPOauthToken{
		ID:              "agent-tok",
		UserID:          &alice,
		OauthConfigID:   tables.AgentOAuthConfigID("github"),
		AccessToken:     "rejected",
		RefreshToken:    "refresh-0",
		TokenType:       "bearer",
		AuthMode:        string(schemas.MCPAuthModeUser),
		Status:          "active",
		LastRefreshedAt: &lastWritten,
	}
	tok.SetUpstream(schemas.AgentRef("github"))
	require.NoError(t, store.CreateOauthToken(ctx, tok))
}

// TestReportAgentTokenRejected_RefreshesOnceThenAsksToSignIn pins the
// upstream 401 rule: a credential last written over a minute ago is refreshed,
// and one rejected again right after is marked needs_reauth instead of being
// refreshed in a loop.
func TestReportAgentTokenRejected_RefreshesOnceThenAsksToSignIn(t *testing.T) {
	as := newAgentAuthServer(t)
	store := newAgentOAuthStore(t)
	p := newCachingProvider(t, store, bifrost.NewDefaultLogger(schemas.LogLevelError))
	seedAgentCredential(t, store, as, time.Now().Add(-2*time.Minute))
	ctx := context.Background()

	require.NoError(t, p.ReportAgentTokenRejected(ctx, schemas.MCPAuthModeUser, "alice", "github", "rejected"))
	assert.Equal(t, int32(1), as.refreshes.Load())
	access, err := p.GetAgentUserAccessToken(ctx, schemas.MCPAuthModeUser, "alice", "github")
	require.NoError(t, err)
	assert.Equal(t, "refreshed-1", access)

	// A 401 for a request sent with the old token, answered after the refresh.
	require.NoError(t, p.ReportAgentTokenRejected(ctx, schemas.MCPAuthModeUser, "alice", "github", "rejected"))
	access, err = p.GetAgentUserAccessToken(ctx, schemas.MCPAuthModeUser, "alice", "github")
	require.NoError(t, err, "a rejection of a token the credential no longer holds leaves it signed in")
	assert.Equal(t, "refreshed-1", access)
	assert.Equal(t, int32(1), as.refreshes.Load())

	require.NoError(t, p.ReportAgentTokenRejected(ctx, schemas.MCPAuthModeUser, "alice", "github", "refreshed-1"))
	assert.Equal(t, int32(1), as.refreshes.Load(), "a credential refreshed a moment ago is not refreshed again")
	_, err = p.GetAgentUserAccessToken(ctx, schemas.MCPAuthModeUser, "alice", "github")
	assert.ErrorIs(t, err, schemas.ErrOAuth2TokenNotFound)
	row, err := store.GetOauthTokenByID(ctx, "agent-tok")
	require.NoError(t, err)
	assert.Equal(t, "needs_reauth", row.Status)
}

// TestReportAgentTokenRejected_WithoutARefreshTokenAsksToSignIn pins that a
// rejected credential with nothing to refresh it with goes back to sign-in,
// however old it is.
func TestReportAgentTokenRejected_WithoutARefreshTokenAsksToSignIn(t *testing.T) {
	as := newAgentAuthServer(t)
	store := newAgentOAuthStore(t)
	p := newCachingProvider(t, store, bifrost.NewDefaultLogger(schemas.LogLevelError))
	seedAgentCredential(t, store, as, time.Now().Add(-time.Hour))
	ctx := context.Background()
	require.NoError(t, store.DB().Model(&tables.TableMCPOauthToken{}).Where("id = ?", "agent-tok").Update("refresh_token", "").Error)

	require.NoError(t, p.ReportAgentTokenRejected(ctx, schemas.MCPAuthModeUser, "alice", "github", "rejected"))
	assert.Zero(t, as.refreshes.Load())
	row, err := store.GetOauthTokenByID(ctx, "agent-tok")
	require.NoError(t, err)
	assert.Equal(t, "needs_reauth", row.Status)
}

// TestPrepareAgentOAuthClient_LeavesTheSpecsSecretsAlone pins that, with
// encryption on, storing the prepared client neither encrypts the caller's
// secret nor returns an encrypted one.
func TestPrepareAgentOAuthClient_LeavesTheSpecsSecretsAlone(t *testing.T) {
	encrypt.Init("agent-oauth-test-key", bifrost.NewDefaultLogger(schemas.LogLevelError))
	t.Cleanup(func() { encrypt.Init("", bifrost.NewDefaultLogger(schemas.LogLevelError)) })
	as := newAgentAuthServer(t)
	p := newCachingProvider(t, newAgentOAuthStore(t), bifrost.NewDefaultLogger(schemas.LogLevelError))
	spec := schemas.AgentOAuthClientSpec{
		AuthorizeURL: as.URL + "/authorize",
		TokenURL:     as.URL + "/token",
		ClientID:     schemas.NewSecretVar("entered-client"),
		ClientSecret: schemas.NewSecretVar("entered-secret"),
		RedirectURI:  agentTestRedirect,
	}

	client, err := p.PrepareAgentOAuthClient(context.Background(), "github", spec)
	require.NoError(t, err)
	assert.Equal(t, "entered-secret", client.GetResolvedClientSecret())
	assert.Equal(t, "entered-secret", spec.ClientSecret.GetValue())
	assert.Equal(t, "entered-client", spec.ClientID.GetValue())
}

// TestPrepareAgentOAuthClient_EnteredEndpointsStillReadTheMetadataURL pins
// that entered endpoints win over the metadata document field by field, that
// the document still gives the issuer, and that a document that cannot be
// read fails preparation.
func TestPrepareAgentOAuthClient_EnteredEndpointsStillReadTheMetadataURL(t *testing.T) {
	as := newAgentAuthServer(t)
	p := newCachingProvider(t, newAgentOAuthStore(t), bifrost.NewDefaultLogger(schemas.LogLevelError))
	spec := schemas.AgentOAuthClientSpec{
		MetadataURL:  as.URL + "/custom/metadata",
		AuthorizeURL: as.URL + "/entered-authorize",
		TokenURL:     as.URL + "/token",
		ClientID:     schemas.NewSecretVar("entered-client"),
		RedirectURI:  agentTestRedirect,
	}
	client, err := p.PrepareAgentOAuthClient(context.Background(), "github", spec)
	require.NoError(t, err)
	assert.Equal(t, as.URL+"/entered-authorize", client.AuthorizeURL)
	assert.Equal(t, as.URL, client.Issuer)

	spec.MetadataURL = as.URL + "/missing/metadata"
	_, err = p.PrepareAgentOAuthClient(context.Background(), "gitlab", spec)
	assert.ErrorIs(t, err, ErrOAuthDiscoveryFailed)
}

// TestAgentSignIn_KeepsTheAgentsClient pins an agent sign-in end to end up to
// the authorize URL: the flow is the caller's, for the agent, and building
// the authorize URL signs in with the agent's prepared metadata-document
// client without moving it to MCP's document.
func TestAgentSignIn_KeepsTheAgentsClient(t *testing.T) {
	as := newAgentAuthServer(t)
	store := newAgentOAuthStore(t)
	p := newCachingProvider(t, store, bifrost.NewDefaultLogger(schemas.LogLevelError))
	p.SetClientMetadataDocumentPaths("/api/oauth/callback", "/api/oauth/client-metadata.json")
	const agentDocument = "https://bifrost.example.com/api/oauth/agent-client-metadata.json"
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyUserID, "alice")

	_, flowID, err := p.InitiateAgentUserOAuthFlow(ctx, "github", schemas.AgentOAuthClientSpec{
		MetadataURL:               as.URL + "/custom/metadata",
		UseClientMetadataDocument: true,
		ClientMetadataURL:         agentDocument,
		RedirectURI:               agentTestRedirect,
	}, schemas.MCPAuthModeUser, "")
	require.NoError(t, err)
	flow, err := store.GetOauthUserSessionByID(ctx, flowID)
	require.NoError(t, err)
	require.NotNil(t, flow)
	assert.Equal(t, schemas.AgentRef("github"), flow.Upstream())
	assert.Equal(t, tables.AgentOAuthConfigID("github"), flow.OauthConfigID)

	authorizeURL, err := p.BuildUpstreamAuthorizeURL(ctx, flowID)
	require.NoError(t, err)
	assert.Contains(t, authorizeURL, "client_id="+url.QueryEscape(agentDocument))
	stored, err := store.GetOauthConfigByID(ctx, tables.AgentOAuthConfigID("github"))
	require.NoError(t, err)
	assert.Equal(t, agentDocument, stored.GetResolvedClientID(), "the agent's client stays on the agent document")

	_, _, err = p.InitiateAgentUserOAuthFlow(ctx, "github", schemas.AgentOAuthClientSpec{RedirectURI: agentTestRedirect}, schemas.MCPAuthModeAdmin, "")
	assert.Error(t, err, "an agent connection belongs to a user or a virtual key")
}

// TestAgentSignIn_LaterCallsKeepThePendingAttempt pins that a call made while
// the caller is signing in to an agent hands back the same attempt, state and
// PKCE verifier included, so the callback of the sign-in in progress still
// completes; an attempt that has expired is replaced.
func TestAgentSignIn_LaterCallsKeepThePendingAttempt(t *testing.T) {
	as := newAgentAuthServer(t)
	store := newAgentOAuthStore(t)
	p := newCachingProvider(t, store, bifrost.NewDefaultLogger(schemas.LogLevelError))
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyUserID, "alice")
	spec := schemas.AgentOAuthClientSpec{MetadataURL: as.URL + "/custom/metadata", RedirectURI: agentTestRedirect}

	first, flowID, err := p.InitiateAgentUserOAuthFlow(ctx, "github", spec, schemas.MCPAuthModeUser, "")
	require.NoError(t, err)
	started, err := store.GetOauthUserSessionByID(ctx, flowID)
	require.NoError(t, err)
	bound, err := store.RecordOAuthFlowBrowserBinding(ctx, flowID, started.State, "browser-1")
	require.NoError(t, err)
	require.True(t, bound)

	again, againID, err := p.InitiateAgentUserOAuthFlow(ctx, "github", spec, schemas.MCPAuthModeUser, "home")
	require.NoError(t, err)
	assert.Equal(t, flowID, againID)
	assert.Equal(t, first.State, again.State)
	kept, err := store.GetOauthUserSessionByID(ctx, flowID)
	require.NoError(t, err)
	assert.Equal(t, started.State, kept.State, "the attempt in progress keeps its state")
	assert.Equal(t, started.CodeVerifier, kept.CodeVerifier, "the attempt in progress keeps its verifier")
	assert.Equal(t, "browser-1", kept.BrowserBindingHash, "the browser that started the attempt still finishes it")
	assert.Equal(t, "home", kept.Origin, "the attempt returns to where the latest caller is")

	// A call that names no page, such as an agent call answered with the sign-in link, keeps the page.
	_, sameID, err := p.InitiateAgentUserOAuthFlow(ctx, "github", spec, schemas.MCPAuthModeUser, "")
	require.NoError(t, err)
	assert.Equal(t, flowID, sameID)
	kept, err = store.GetOauthUserSessionByID(ctx, flowID)
	require.NoError(t, err)
	assert.Equal(t, started.State, kept.State)
	assert.Equal(t, "home", kept.Origin, "a caller naming no page keeps the page the attempt returns to")

	kept.ExpiresAt = time.Now().Add(-time.Minute)
	require.NoError(t, store.UpdateOauthUserSession(ctx, kept))
	renewed, renewedID, err := p.InitiateAgentUserOAuthFlow(ctx, "github", spec, schemas.MCPAuthModeUser, "")
	require.NoError(t, err)
	assert.Equal(t, flowID, renewedID)
	assert.NotEqual(t, first.State, renewed.State, "an expired attempt is replaced")
	assert.True(t, renewed.ExpiresAt.After(time.Now()))

	// A callback that claimed the attempt keeps it: renewing it no longer applies.
	claimed, err := store.ClaimOauthUserSessionByState(ctx, renewed.State)
	require.NoError(t, err)
	require.NotNil(t, claimed)
	applied, err := store.RenewOAuthFlowAttempt(ctx, flowID, renewed.State, &tables.TableMCPOauthFlow{State: "other-state", ExpiresAt: time.Now().Add(time.Minute)})
	require.NoError(t, err)
	assert.False(t, applied)
	unchanged, err := store.GetOauthUserSessionByID(ctx, flowID)
	require.NoError(t, err)
	assert.Equal(t, renewed.State, unchanged.State, "the claimed attempt keeps its state")
	assert.Equal(t, claimed.CodeVerifier, unchanged.CodeVerifier, "the claimed attempt keeps its verifier")
}

// expireBeforeRenewStore waits, before writing a renewal that keeps an
// attempt, until that attempt has expired, as a renewal landing after the
// expiry its caller checked does.
type expireBeforeRenewStore struct{ configstore.ConfigStore }

func (s expireBeforeRenewStore) RenewOAuthFlowAttempt(ctx context.Context, id, state string, attempt *tables.TableMCPOauthFlow) (bool, error) {
	if attempt.State == state {
		time.Sleep(time.Until(attempt.ExpiresAt) + 10*time.Millisecond)
	}
	return s.ConfigStore.RenewOAuthFlowAttempt(ctx, id, state, attempt)
}

// TestAgentSignIn_AttemptExpiringBeforeRenewalIsReplaced pins that a pending
// attempt kept for a later call but expired by the time the renewal is
// written is replaced by a fresh attempt on the same row, never handed back
// already expired.
func TestAgentSignIn_AttemptExpiringBeforeRenewalIsReplaced(t *testing.T) {
	as := newAgentAuthServer(t)
	store := newAgentOAuthStore(t)
	p := newCachingProvider(t, expireBeforeRenewStore{store}, bifrost.NewDefaultLogger(schemas.LogLevelError))
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyUserID, "alice")
	spec := schemas.AgentOAuthClientSpec{MetadataURL: as.URL + "/custom/metadata", RedirectURI: agentTestRedirect}

	first, flowID, err := p.InitiateAgentUserOAuthFlow(ctx, "github", spec, schemas.MCPAuthModeUser, "")
	require.NoError(t, err)
	started, err := store.GetOauthUserSessionByID(ctx, flowID)
	require.NoError(t, err)
	started.ExpiresAt = time.Now().Add(200 * time.Millisecond)
	require.NoError(t, store.UpdateOauthUserSession(ctx, started))

	again, againID, err := p.InitiateAgentUserOAuthFlow(ctx, "github", spec, schemas.MCPAuthModeUser, "")
	require.NoError(t, err)
	assert.Equal(t, flowID, againID, "the row is renewed in place")
	assert.NotEqual(t, first.State, again.State, "the expired attempt is replaced")
	assert.True(t, again.ExpiresAt.After(time.Now()), "the attempt handed back has not expired")
	renewed, err := store.GetOauthUserSessionByID(ctx, flowID)
	require.NoError(t, err)
	assert.Equal(t, again.State, renewed.State)
	assert.NotEqual(t, started.CodeVerifier, renewed.CodeVerifier, "the fresh attempt has its own verifier")
	assert.True(t, renewed.ExpiresAt.After(time.Now()))
}

// claimBeforeRenewStore claims a pending attempt just before renewing it, as a
// callback arriving between the lookup and the renewal does.
type claimBeforeRenewStore struct{ configstore.ConfigStore }

func (s claimBeforeRenewStore) RenewOAuthFlowAttempt(ctx context.Context, id, state string, attempt *tables.TableMCPOauthFlow) (bool, error) {
	if _, err := s.ClaimOauthUserSessionByState(ctx, state); err != nil {
		return false, err
	}
	return s.ConfigStore.RenewOAuthFlowAttempt(ctx, id, state, attempt)
}

// TestAgentSignIn_AttemptClaimedBeforeRenewalGetsAFreshRow pins that a sign-in
// whose pending attempt a callback claims before it is renewed starts a row of
// its own, with its own state and verifier, and leaves the claimed row as it was.
func TestAgentSignIn_AttemptClaimedBeforeRenewalGetsAFreshRow(t *testing.T) {
	as := newAgentAuthServer(t)
	store := newAgentOAuthStore(t)
	p := newCachingProvider(t, claimBeforeRenewStore{store}, bifrost.NewDefaultLogger(schemas.LogLevelError))
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyUserID, "alice")
	spec := schemas.AgentOAuthClientSpec{MetadataURL: as.URL + "/custom/metadata", RedirectURI: agentTestRedirect}

	_, flowID, err := p.InitiateAgentUserOAuthFlow(ctx, "github", spec, schemas.MCPAuthModeUser, "")
	require.NoError(t, err)
	claimedBefore, err := store.GetOauthUserSessionByID(ctx, flowID)
	require.NoError(t, err)

	again, againID, err := p.InitiateAgentUserOAuthFlow(ctx, "github", spec, schemas.MCPAuthModeUser, "")
	require.NoError(t, err)
	require.NotEqual(t, flowID, againID, "the claimed attempt is not reused")
	assert.NotEqual(t, claimedBefore.State, again.State)
	fresh, err := store.GetOauthUserSessionByID(ctx, againID)
	require.NoError(t, err)
	assert.Equal(t, "pending", fresh.Status)
	assert.Equal(t, again.State, fresh.State)
	assert.NotEqual(t, claimedBefore.CodeVerifier, fresh.CodeVerifier, "the new attempt has its own verifier")
	assert.True(t, fresh.ExpiresAt.After(claimedBefore.ExpiresAt), "the new attempt has its own expiry")
	claimed, err := store.GetOauthUserSessionByID(ctx, flowID)
	require.NoError(t, err)
	assert.Equal(t, claimedBefore.State, claimed.State, "the claimed attempt keeps its state")
	assert.Equal(t, claimedBefore.CodeVerifier, claimed.CodeVerifier, "the claimed attempt keeps its verifier")
}

// A prepared client is stored only while the agent still has the card URL
// and settings it was prepared from: preparing for settings a registration
// write has replaced, or for an agent that is gone, stores nothing.
func TestPrepareAgentOAuthClient_StoresOnlyForTheCurrentSettings(t *testing.T) {
	as := newAgentAuthServer(t)
	store := newSQLiteStore(t)
	p := newCachingProvider(t, store, bifrost.NewDefaultLogger(schemas.LogLevelError))
	ctx := context.Background()
	const cardURL = "https://agent.example/card"
	spec := schemas.AgentOAuthClientSpec{AgentCardURL: cardURL, MetadataURL: as.URL + "/.well-known/oauth-authorization-server", Scopes: []string{"read"}, RedirectURI: agentTestRedirect}
	now := time.Now().UTC()
	register := func(name, url string, settings *schemas.AgentPerUserOAuth) {
		require.NoError(t, store.CreateAgentRegistration(ctx, &schemas.AgentRegistration{Name: name, AgentCardURL: url, Enabled: true, CreatedAt: now, UpdatedAt: now,
			RuntimeAuth: &schemas.UpstreamAuth{Type: schemas.MCPAuthTypePerUserOauth, PerUserOAuth: settings}}))
	}
	register("current", cardURL, agentSettings(spec))
	register("rescoped", cardURL, &schemas.AgentPerUserOAuth{AuthorizationServerMetadataURL: spec.MetadataURL, Scopes: []string{"read", "write"}})
	register("moved", "https://other.example/card", agentSettings(spec))

	client, err := p.PrepareAgentOAuthClient(ctx, "current", spec)
	require.NoError(t, err)
	require.Equal(t, tables.AgentOAuthConfigID("current"), client.ID)
	for _, name := range []string{"rescoped", "moved", "deleted"} {
		_, err := p.PrepareAgentOAuthClient(ctx, name, spec)
		require.ErrorIs(t, err, configstore.ErrAgentSettingsChanged, name)
		stored, err := store.GetOauthConfigByID(ctx, tables.AgentOAuthConfigID(name))
		require.NoError(t, err)
		require.Nil(t, stored, name)
	}
}

// TestRequirePublicTargetFor_Agent pins that an agent's OAuth requests follow
// its registration's network policy, and that an unknown agent's stay public.
func TestRequirePublicTargetFor_Agent(t *testing.T) {
	store := newTestConfigStore()
	store.agents = map[string]*schemas.AgentRegistration{
		"internal":    {Name: "internal"},
		"public-only": {Name: "public-only", RequirePublicTarget: true},
	}
	p := newTestProvider(t, store)
	ctx := context.Background()
	assert.False(t, p.requirePublicTargetFor(ctx, schemas.AgentRef("internal"), nil))
	assert.True(t, p.requirePublicTargetFor(ctx, schemas.AgentRef("public-only"), nil))
	assert.True(t, p.requirePublicTargetFor(ctx, schemas.AgentRef("unknown"), nil))
}
