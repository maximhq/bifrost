package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	mcpgo "github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// =============================================================================
// Test doubles and helpers shared by the performAdminToolDiscovery tests
// below and the ClientToolSyncer.performSync tests in toolsync_test.go.
// =============================================================================

// fakeAdminCredStore is a schemas.MCPCredentialStore test double whose
// AdminConnectionHeaders return value (and call count) is fully
// configurable. The other methods are unused by performAdminToolDiscovery /
// performSync but must exist to satisfy the interface.
type fakeAdminCredStore struct {
	mu      sync.Mutex
	headers http.Header
	err     error
	calls   int
	sticky  bool // a long-lived connection instead of one per call
}

func (f *fakeAdminCredStore) ConnectionHeaders(_ *schemas.BifrostContext, _ *schemas.MCPClientConfig) (http.Header, error) {
	return http.Header{}, nil
}

func (f *fakeAdminCredStore) RequestHeaders(_ *schemas.BifrostContext, _ *schemas.MCPClientConfig) (http.Header, error) {
	return http.Header{}, nil
}

func (f *fakeAdminCredStore) RequiresPerCallConnection(_ *schemas.MCPClientConfig) bool {
	return !f.sticky
}

func (f *fakeAdminCredStore) ForceRefresh(_ *schemas.BifrostContext, _ *schemas.MCPClientConfig) error {
	return nil
}

func (f *fakeAdminCredStore) AdminConnectionHeaders(_ context.Context, _ *schemas.MCPClientConfig) (http.Header, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	return f.headers, nil
}

func (f *fakeAdminCredStore) TryAdminConnectionHeaders(ctx context.Context, config *schemas.MCPClientConfig, try func(http.Header) (bool, error)) error {
	return tryAdminOnce(ctx, config, f.AdminConnectionHeaders, try)
}

// tryAdminOnce is TryAdminConnectionHeaders for a test store with one admin credential to offer.
func tryAdminOnce(ctx context.Context, config *schemas.MCPClientConfig, resolve func(context.Context, *schemas.MCPClientConfig) (http.Header, error), try func(http.Header) (bool, error)) error {
	headers, err := resolve(ctx, config)
	if err != nil {
		return err
	}
	_, err = try(headers)
	return err
}

func (f *fakeAdminCredStore) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// adminDiscoveryRecorder captures the inbound headers of every HTTP request
// the fake upstream MCP server (below) receives, so tests can assert on
// exactly what performAdminToolDiscovery put on the wire.
type adminDiscoveryRecorder struct {
	mu      sync.Mutex
	headers []http.Header
	methods []string
}

func (r *adminDiscoveryRecorder) add(method string, h http.Header) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.headers = append(r.headers, h.Clone())
	r.methods = append(r.methods, method)
}

// headerValues returns every recorded value for name, one per POST (JSON-RPC)
// request received. An ephemeral admin-discovery connection issues at least
// an "initialize" and a "tools/list" call over the same transport, both
// carrying whatever headers transport.WithHTTPHeaders configured, so a
// non-empty caller-supplied header should show up on every entry. DELETE
// requests (session termination on client.Close(), issued by the underlying
// MCP client library without the custom headers) are excluded — they carry
// no application-level data and aren't part of what this test verifies.
func (r *adminDiscoveryRecorder) headerValues(name string) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for i, h := range r.headers {
		if r.methods[i] == http.MethodDelete {
			continue
		}
		out = append(out, h.Get(name))
	}
	return out
}

// buildAdminDiscoveryHTTPServer starts a real streamable-HTTP MCP server
// (one "echo" tool) behind an httptest server whose middleware records the
// inbound headers of every request. Used to drive
// VerifyPerUserOAuthConnection / VerifyHeadersConnection (and therefore
// performAdminToolDiscovery) through a real connect-discover-close cycle
// instead of mocking them out, so the header plumbing is verified at the
// wire rather than assumed.
func buildAdminDiscoveryHTTPServer(t *testing.T) (*httptest.Server, *adminDiscoveryRecorder) {
	t.Helper()

	s := server.NewMCPServer("test-admin-discovery", "1.0.0", server.WithToolCapabilities(true))
	echoTool := mcpgo.NewTool("echo",
		mcpgo.WithDescription("Echo tool"),
		mcpgo.WithString("message", mcpgo.Required(), mcpgo.Description("message")),
	)
	s.AddTool(echoTool, func(_ context.Context, req mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
		msg, _ := req.GetArguments()["message"].(string)
		return mcpgo.NewToolResultText(msg), nil
	})

	streamable := server.NewStreamableHTTPServer(s)
	rec := &adminDiscoveryRecorder{}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.add(r.Method, r.Header)
		streamable.ServeHTTP(w, r)
	})

	ts := httptest.NewServer(handler)
	t.Cleanup(ts.Close)
	return ts, rec
}

// =============================================================================
// MCPManager.performAdminToolDiscovery
// =============================================================================

// TestPerformAdminToolDiscovery_PerUserOAuth_ExtractsBearerTokenAndDispatches
// confirms the per_user_oauth branch trims the "Bearer " prefix off the
// resolved Authorization header and reaches VerifyPerUserOAuthConnection —
// verified at the wire (the fake upstream sees the exact same bearer token),
// not just by dispatch happening.
func TestPerformAdminToolDiscovery_PerUserOAuth_ExtractsBearerTokenAndDispatches(t *testing.T) {
	ts, rec := buildAdminDiscoveryHTTPServer(t)

	cred := &fakeAdminCredStore{headers: http.Header{"Authorization": []string{"Bearer admin-secret-token"}}}
	m := &MCPManager{ctx: context.Background(), credStore: cred, logger: &MockLogger{}, discoveryStore: NewDiscoveryStore(nil, nil)}

	config := &schemas.MCPClientConfig{
		ID:               "client-1",
		Name:             "oauth-client",
		AuthType:         schemas.MCPAuthTypePerUserOauth,
		ConnectionType:   schemas.MCPConnectionTypeHTTP,
		ConnectionString: schemas.NewSecretVar(ts.URL),
	}

	tools, _, err := discoveryParts(m.performAdminToolDiscovery(context.Background(), config, 0))
	require.NoError(t, err)
	require.Contains(t, tools, "oauth-client-echo", "discovered tool should be present, prefixed by client name")
	require.Equal(t, 1, cred.callCount())

	authVals := rec.headerValues("Authorization")
	require.NotEmpty(t, authVals, "upstream should have received at least one request carrying Authorization")
	for _, v := range authVals {
		require.Equal(t, "Bearer admin-secret-token", v, "the exact resolved bearer token must reach the upstream unmodified")
	}
}

// TestPerformAdminToolDiscovery_PerUserOAuth_EmptyBearerToken_ErrorsWithoutDialing
// pins the empty-token guard: if the resolved Authorization header trims
// down to an empty token, performAdminToolDiscovery must fail fast with its
// own error instead of ever attempting a connection.
func TestPerformAdminToolDiscovery_PerUserOAuth_EmptyBearerToken_ErrorsWithoutDialing(t *testing.T) {
	cred := &fakeAdminCredStore{headers: http.Header{}} // no Authorization header at all
	m := &MCPManager{ctx: context.Background(), credStore: cred, logger: &MockLogger{}, discoveryStore: NewDiscoveryStore(nil, nil)}

	config := &schemas.MCPClientConfig{
		ID:       "client-1b",
		Name:     "oauth-client",
		AuthType: schemas.MCPAuthTypePerUserOauth,
		// Deliberately no ConnectionString: if the code tried to dial, it
		// would fail on this instead, masking whether the empty-token guard
		// ran first. Its absence here proves the guard short-circuits.
	}

	tools, _, err := discoveryParts(m.performAdminToolDiscovery(context.Background(), config, 0))
	require.Error(t, err)
	require.Nil(t, tools)
	require.Contains(t, err.Error(), "admin credential resolved no access token")
}

// TestPerformAdminToolDiscovery_PerUserHeaders_ConvertsHeadersAndDispatches
// confirms the per_user_headers branch converts the resolved http.Header
// into a map[string]string correctly (every declared value present, none
// dropped or duplicated) and reaches VerifyHeadersConnection — verified at
// the wire.
func TestPerformAdminToolDiscovery_PerUserHeaders_ConvertsHeadersAndDispatches(t *testing.T) {
	ts, rec := buildAdminDiscoveryHTTPServer(t)

	cred := &fakeAdminCredStore{headers: http.Header{
		"X-Api-Key":   []string{"admin-key-1"},
		"X-Tenant-Id": []string{"tenant-42"},
	}}
	m := &MCPManager{ctx: context.Background(), credStore: cred, logger: &MockLogger{}, discoveryStore: NewDiscoveryStore(nil, nil)}

	config := &schemas.MCPClientConfig{
		ID:                "client-2",
		Name:              "headers-client",
		AuthType:          schemas.MCPAuthTypePerUserHeaders,
		ConnectionType:    schemas.MCPConnectionTypeHTTP,
		ConnectionString:  schemas.NewSecretVar(ts.URL),
		PerUserHeaderKeys: []string{"x-api-key", "x-tenant-id"},
	}

	tools, _, err := discoveryParts(m.performAdminToolDiscovery(context.Background(), config, 0))
	require.NoError(t, err)
	require.Contains(t, tools, "headers-client-echo")
	require.Equal(t, 1, cred.callCount())

	apiKeyVals := rec.headerValues("X-Api-Key")
	require.NotEmpty(t, apiKeyVals)
	for _, v := range apiKeyVals {
		require.Equal(t, "admin-key-1", v)
	}

	tenantVals := rec.headerValues("X-Tenant-Id")
	require.NotEmpty(t, tenantVals)
	for _, v := range tenantVals {
		require.Equal(t, "tenant-42", v)
	}
}

// TestPerformAdminToolDiscovery_UnsupportedAuthType_ReturnsError confirms a
// genuinely unknown auth type falls into the default branch and errors
// instead of attempting discovery.
func TestPerformAdminToolDiscovery_UnsupportedAuthType_ReturnsError(t *testing.T) {
	cred := &fakeAdminCredStore{headers: http.Header{"Authorization": []string{"Bearer x"}}}
	m := &MCPManager{ctx: context.Background(), credStore: cred, logger: &MockLogger{}, discoveryStore: NewDiscoveryStore(nil, nil)}

	config := &schemas.MCPClientConfig{
		ID:       "client-3",
		Name:     "shared-client",
		AuthType: schemas.MCPAuthType("something_unknown"),
	}

	tools, _, err := discoveryParts(m.performAdminToolDiscovery(context.Background(), config, 0))
	require.Error(t, err)
	require.Nil(t, tools)
	require.True(t, strings.Contains(err.Error(), "admin tool discovery not supported for auth_type"))
}

// TestPerformAdminToolDiscovery_SharedOAuth_PerCall_ExtractsBearerTokenAndDispatches
// pins the fix for the shared-OAuth-per-call tool-discovery bug: auth_type
// "oauth" now routes through the same bearer-based dispatch as
// per_user_oauth/token_exchange, since sharedOAuthResolver.AdminConnectionHeaders
// delegates to ConnectionHeaders for a per-call client (see credstore's
// shared_oauth.go) instead of erroring.
func TestPerformAdminToolDiscovery_SharedOAuth_PerCall_ExtractsBearerTokenAndDispatches(t *testing.T) {
	ts, rec := buildAdminDiscoveryHTTPServer(t)

	cred := &fakeAdminCredStore{headers: http.Header{"Authorization": []string{"Bearer shared-secret-token"}}}
	m := &MCPManager{ctx: context.Background(), credStore: cred, logger: &MockLogger{}, discoveryStore: NewDiscoveryStore(nil, nil)}

	config := &schemas.MCPClientConfig{
		ID:               "client-5",
		Name:             "shared-oauth-client",
		AuthType:         schemas.MCPAuthTypeOauth,
		ConnectionType:   schemas.MCPConnectionTypeHTTP,
		ConnectionString: schemas.NewSecretVar(ts.URL),
		// NeedsSessionStickiness left nil: the default per-call value.
	}

	tools, _, err := discoveryParts(m.performAdminToolDiscovery(context.Background(), config, 0))
	require.NoError(t, err)
	require.Contains(t, tools, "shared-oauth-client-echo")
	require.Equal(t, 1, cred.callCount())

	authVals := rec.headerValues("Authorization")
	require.NotEmpty(t, authVals)
	for _, v := range authVals {
		require.Equal(t, "Bearer shared-secret-token", v)
	}
}

// initializeRecorder holds what a recording upstream saw: the Authorization value of
// every POST and the capability extensions each initialize request declared.
type initializeRecorder struct {
	mu         sync.Mutex
	auths      []string
	extensions []map[string]any
}

// declaredGrant reports, for each initialize the upstream received, whether it declared
// the OAuth Client Credentials extension.
func (r *initializeRecorder) declaredGrant() []bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	declared := make([]bool, 0, len(r.extensions))
	for _, extensions := range r.extensions {
		_, ok := extensions[schemas.MCPOAuthClientCredentialsExtension]
		declared = append(declared, ok)
	}
	return declared
}

// authorizations returns the Authorization value of every POST the upstream received.
func (r *initializeRecorder) authorizations() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.auths...)
}

// buildInitializeRecordingServer starts a streamable HTTP upstream serving one echo tool
// that records every POST into the returned recorder. It speaks 2025-11-25 only, so a
// client negotiates through initialize, where capabilities are declared.
func buildInitializeRecordingServer(t *testing.T) (*httptest.Server, *initializeRecorder) {
	t.Helper()
	s := server.NewMCPServer("initialize-recorder", "1.0.0", server.WithToolCapabilities(true))
	s.AddTool(mcpgo.NewTool("echo", mcpgo.WithDescription("Echo tool")), func(_ context.Context, _ mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
		return mcpgo.NewToolResultText("ok"), nil
	})
	streamable := server.NewStreamableHTTPServer(s, server.WithStreamableHTTPProtocolVersions(mcpgo.ProtocolVersion20251125))
	rec := &initializeRecorder{}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			body, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(body))
			var msg struct {
				Method string `json:"method"`
				Params struct {
					Capabilities struct {
						Extensions map[string]any `json:"extensions"`
					} `json:"capabilities"`
				} `json:"params"`
			}
			_ = json.Unmarshal(body, &msg)
			rec.mu.Lock()
			rec.auths = append(rec.auths, r.Header.Get("Authorization"))
			if msg.Method == "initialize" {
				rec.extensions = append(rec.extensions, msg.Params.Capabilities.Extensions)
			}
			rec.mu.Unlock()
		}
		streamable.ServeHTTP(w, r)
	}))
	t.Cleanup(ts.Close)
	return ts, rec
}

// TestPerformAdminToolDiscovery_BearerAuthTypes_DeclareTheirCapabilities checks that a
// shared oauth and a client_credentials client both discover tools through the bearer
// path, with the resolved token on every request, and that only the client_credentials
// client declares the OAuth Client Credentials extension on initialize.
func TestPerformAdminToolDiscovery_BearerAuthTypes_DeclareTheirCapabilities(t *testing.T) {
	for _, tc := range []struct {
		authType      schemas.MCPAuthType
		declaresGrant bool
	}{
		{schemas.MCPAuthTypeOauth, false},
		{schemas.MCPAuthTypeClientCredentials, true},
	} {
		t.Run(string(tc.authType), func(t *testing.T) {
			ts, rec := buildInitializeRecordingServer(t)
			cred := &fakeAdminCredStore{headers: http.Header{"Authorization": []string{"Bearer bearer-token-1"}}}
			m := &MCPManager{ctx: context.Background(), credStore: cred, logger: &MockLogger{}, discoveryStore: NewDiscoveryStore(nil, nil)}
			config := &schemas.MCPClientConfig{
				ID:               "client-bearer",
				Name:             "bearer-client",
				AuthType:         tc.authType,
				ConnectionType:   schemas.MCPConnectionTypeHTTP,
				ConnectionString: schemas.NewSecretVar(ts.URL),
			}

			tools, _, err := discoveryParts(m.performAdminToolDiscovery(context.Background(), config, 0))
			require.NoError(t, err)
			require.Contains(t, tools, "bearer-client-echo")

			auths := rec.authorizations()
			require.NotEmpty(t, auths)
			for _, v := range auths {
				require.Equal(t, "Bearer bearer-token-1", v)
			}
			require.Equal(t, []bool{tc.declaresGrant}, rec.declaredGrant(), "one initialize per discovery, declaring the extension only for client_credentials")
		})
	}
}

// TestEveryHandshakeDeclaresTheCapabilitiesOfTheClientsAuthType checks the initialize of
// a per-call dial, of a headers verification and of a long-lived connect: each declares
// the OAuth Client Credentials extension for a client_credentials client and leaves it
// out for a headers client.
func TestEveryHandshakeDeclaresTheCapabilitiesOfTheClientsAuthType(t *testing.T) {
	handshakes := []struct {
		name string
		// run performs the handshake against config's upstream on a manager whose
		// credential store is cred.
		run func(t *testing.T, cred *fakeAdminCredStore, config *schemas.MCPClientConfig)
	}{
		{"per-call dial", func(t *testing.T, cred *fakeAdminCredStore, config *schemas.MCPClientConfig) {
			m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(config), cred, &MockLogger{}, nil)
			t.Cleanup(func() { _ = m.Cleanup() })
			require.True(t, m.RequiresPerCallConnection(config))
			conn, release, _, err := m.dialClientConn(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), &schemas.MCPClientState{Name: config.Name, ExecutionConfig: config})
			require.NoError(t, err)
			require.NotNil(t, conn)
			release()
		}},
		{"headers verification", func(t *testing.T, cred *fakeAdminCredStore, config *schemas.MCPClientConfig) {
			m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(config), cred, &MockLogger{}, nil)
			t.Cleanup(func() { _ = m.Cleanup() })
			tools, _, err := discoveryParts(m.VerifyHeadersConnection(context.Background(), config, map[string]string{"X-Team": "a"}))
			require.NoError(t, err)
			require.Contains(t, tools, config.Name+"-echo")
		}},
		{"long-lived connect", func(t *testing.T, cred *fakeAdminCredStore, config *schemas.MCPClientConfig) {
			cred.sticky = true
			m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), cred, &MockLogger{}, nil)
			t.Cleanup(func() { _ = m.Cleanup() })
			require.False(t, m.RequiresPerCallConnection(config))
			require.NoError(t, addClient(context.Background(), m, config))
		}},
	}
	for _, handshake := range handshakes {
		for _, tc := range []struct {
			authType      schemas.MCPAuthType
			declaresGrant bool
		}{
			{schemas.MCPAuthTypeClientCredentials, true},
			{schemas.MCPAuthTypeHeaders, false},
		} {
			t.Run(handshake.name+"/"+string(tc.authType), func(t *testing.T) {
				ts, rec := buildInitializeRecordingServer(t)
				config := &schemas.MCPClientConfig{
					ID:               "client-handshake",
					Name:             "handshake",
					AuthType:         tc.authType,
					ConnectionType:   schemas.MCPConnectionTypeHTTP,
					ConnectionString: schemas.NewSecretVar(ts.URL),
					ToolsToExecute:   []string{"*"},
				}
				if tc.authType == schemas.MCPAuthTypeClientCredentials {
					config.ClientCredentials = &schemas.MCPClientCredentialsConfig{
						TokenURL: "https://as.example.com/token", ClientID: schemas.NewSecretVar("C1"), ClientSecret: schemas.NewSecretVar("S1"),
					}
				}
				handshake.run(t, &fakeAdminCredStore{headers: http.Header{"Authorization": []string{"Bearer bearer-token-1"}}}, config)

				declared := rec.declaredGrant()
				require.NotEmpty(t, declared, "the handshake sent an initialize")
				for i, got := range declared {
					require.Equal(t, tc.declaresGrant, got, "initialize %d of %d", i+1, len(declared))
				}
			})
		}
	}
}

// TestPerformAdminToolDiscovery_SharedHeadersAndNone_PerCall_ConvertsHeadersAndDispatches
// is the shared headers/none counterpart, table-driven since both route
// through the same headers-map dispatch branch as per_user_headers.
func TestPerformAdminToolDiscovery_SharedHeadersAndNone_PerCall_ConvertsHeadersAndDispatches(t *testing.T) {
	for _, authType := range []schemas.MCPAuthType{schemas.MCPAuthTypeHeaders, schemas.MCPAuthTypeNone} {
		t.Run(string(authType), func(t *testing.T) {
			ts, rec := buildAdminDiscoveryHTTPServer(t)

			cred := &fakeAdminCredStore{headers: http.Header{"X-Api-Key": []string{"shared-key-1"}}}
			m := &MCPManager{ctx: context.Background(), credStore: cred, logger: &MockLogger{}, discoveryStore: NewDiscoveryStore(nil, nil)}

			config := &schemas.MCPClientConfig{
				ID:               "client-6",
				Name:             "shared-headers-client",
				AuthType:         authType,
				ConnectionType:   schemas.MCPConnectionTypeHTTP,
				ConnectionString: schemas.NewSecretVar(ts.URL),
			}

			tools, _, err := discoveryParts(m.performAdminToolDiscovery(context.Background(), config, 0))
			require.NoError(t, err)
			require.Contains(t, tools, "shared-headers-client-echo")
			require.Equal(t, 1, cred.callCount())

			apiKeyVals := rec.headerValues("X-Api-Key")
			require.NotEmpty(t, apiKeyVals)
			for _, v := range apiKeyVals {
				require.Equal(t, "shared-key-1", v)
			}
		})
	}
}

// TestPerformAdminToolDiscovery_SharedHeaders_PerCall_EmptyHeadersStillDispatches
// pins the VerifyHeadersConnection guard relaxation: a shared headers/none
// client with NO resolved headers at all (auth carried entirely by other
// static config headers, or none) must still attempt discovery rather than
// erroring on "user headers are required" — that guard is per_user_headers
// specific.
func TestPerformAdminToolDiscovery_SharedHeaders_PerCall_EmptyHeadersStillDispatches(t *testing.T) {
	ts, _ := buildAdminDiscoveryHTTPServer(t)

	cred := &fakeAdminCredStore{headers: http.Header{}} // resolves to nothing
	m := &MCPManager{ctx: context.Background(), credStore: cred, logger: &MockLogger{}, discoveryStore: NewDiscoveryStore(nil, nil)}

	config := &schemas.MCPClientConfig{
		ID:               "client-7",
		Name:             "shared-none-client",
		AuthType:         schemas.MCPAuthTypeNone,
		ConnectionType:   schemas.MCPConnectionTypeHTTP,
		ConnectionString: schemas.NewSecretVar(ts.URL),
	}

	tools, _, err := discoveryParts(m.performAdminToolDiscovery(context.Background(), config, 0))
	require.NoError(t, err)
	require.Contains(t, tools, "shared-none-client-echo")
}

// TestPerformAdminToolDiscovery_CredStoreError_Propagates confirms a
// credStore.AdminConnectionHeaders failure is wrapped and returned as-is,
// without attempting any connection.
func TestPerformAdminToolDiscovery_CredStoreError_Propagates(t *testing.T) {
	credErr := errors.New("admin credential store unavailable")
	cred := &fakeAdminCredStore{err: credErr}
	m := &MCPManager{ctx: context.Background(), credStore: cred, logger: &MockLogger{}, discoveryStore: NewDiscoveryStore(nil, nil)}

	config := &schemas.MCPClientConfig{
		ID:       "client-4",
		Name:     "oauth-client",
		AuthType: schemas.MCPAuthTypePerUserOauth,
	}

	tools, _, err := discoveryParts(m.performAdminToolDiscovery(context.Background(), config, 0))
	require.Error(t, err)
	require.Nil(t, tools)
	require.True(t, errors.Is(err, credErr), "expected the credStore error to be wrapped (%%w), got: %v", err)
	require.Contains(t, err.Error(), "failed to resolve admin credential")
}

// standInCredStore offers its bearers in turn while the one before was rejected, as the real store
// does for a per_user_oauth client whose admin credential is dead.
type standInCredStore struct {
	fakeAdminCredStore
	bearers []string
}

func (s *standInCredStore) TryAdminConnectionHeaders(_ context.Context, _ *schemas.MCPClientConfig, try func(http.Header) (bool, error)) error {
	var err error
	for _, bearer := range s.bearers {
		var rejected bool
		if rejected, err = try(http.Header{"Authorization": []string{"Bearer " + bearer}}); err == nil || !rejected {
			return err
		}
	}
	return err
}

// TestPerformAdminToolDiscovery_RejectedStandInIsFollowedByTheNext: a 401 from the MCP server counts
// as a rejection, so discovery moves on to the next sign-in and succeeds with it.
func TestPerformAdminToolDiscovery_RejectedStandInIsFollowedByTheNext(t *testing.T) {
	upstream, rec := buildAdminDiscoveryHTTPServer(t)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer revoked-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		upstream.Config.Handler.ServeHTTP(w, r)
	}))
	t.Cleanup(ts.Close)

	config := &schemas.MCPClientConfig{
		ID:               "client-standin",
		Name:             "oauth-client",
		AuthType:         schemas.MCPAuthTypePerUserOauth,
		ConnectionType:   schemas.MCPConnectionTypeHTTP,
		ConnectionString: schemas.NewSecretVar(ts.URL),
	}
	m := &MCPManager{ctx: context.Background(), credStore: &standInCredStore{bearers: []string{"revoked-token", "good-token"}}, logger: &MockLogger{}, discoveryStore: NewDiscoveryStore(nil, nil)}
	tools, _, err := discoveryParts(m.performAdminToolDiscovery(context.Background(), config, 0))
	require.NoError(t, err)
	require.Contains(t, tools, "oauth-client-echo")
	for _, v := range rec.headerValues("Authorization") {
		require.Equal(t, "Bearer good-token", v)
	}

	// With every sign-in rejected, the rejection is what discovery reports.
	m.credStore = &standInCredStore{bearers: []string{"revoked-token", "revoked-token"}}
	_, _, err = discoveryParts(m.performAdminToolDiscovery(context.Background(), config, 0))
	require.Error(t, err)
	require.True(t, isAuthFailureErrorText(err.Error()), "got: %v", err)
}

// discoveryParts unpacks a discovery result for assertions, nil-safe on error.
func discoveryParts(discovery *schemas.MCPDiscovery, err error) (map[string]schemas.ChatTool, string, error) {
	if discovery == nil {
		return nil, "", err
	}
	return discovery.Tools, discovery.Instructions, err
}

// TestVerifyHeadersConnection_DialsAnSSEClientOverSSE: verifying an SSE
// client's headers dials it over SSE with the headers attached, as its live
// connection does. A streamable-HTTP dial cannot reach an SSE-only server, so
// an edit to an SSE client could not be tried before it was stored.
func TestVerifyHeadersConnection_DialsAnSSEClientOverSSE(t *testing.T) {
	s := server.NewMCPServer("sse-verify", "1.0.0", server.WithToolCapabilities(true))
	s.AddTool(mcpgo.NewTool("echo"), func(_ context.Context, _ mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
		return mcpgo.NewToolResultText("ok"), nil
	})
	sse := server.NewSSEServer(s)
	var sawHeader atomic.Bool
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Key") == "v2" {
			sawHeader.Store(true)
		}
		sse.ServeHTTP(w, r)
	}))
	t.Cleanup(ts.Close)
	m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), nil, &MockLogger{}, nil)
	t.Cleanup(func() { _ = m.Cleanup() })

	discovery, err := m.VerifyHeadersConnection(context.Background(), &schemas.MCPClientConfig{
		ID:               "sse-verify",
		Name:             "sse_verify",
		ConnectionType:   schemas.MCPConnectionTypeSSE,
		ConnectionString: schemas.NewSecretVar(ts.URL + "/sse"),
		AuthType:         schemas.MCPAuthTypeHeaders,
		Headers:          map[string]schemas.SecretVar{"X-Key": *schemas.NewSecretVar("v2")},
	}, nil)
	require.NoError(t, err)
	assert.Contains(t, discovery.Tools, "sse_verify-echo")
	assert.True(t, sawHeader.Load(), "the headers reach the SSE server")
}
