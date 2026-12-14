package mcp_headers

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/livestore/livestoretest"
	"github.com/maximhq/bifrost/framework/temptoken"
)

// testConfigStore is a minimal in-memory implementation of configstore.ConfigStore
// for use in mcp_headers tests. Embeds the interface so unneeded methods panic if
// called. Mirrors framework/oauth2/sync_test.go's testConfigStore.
type testConfigStore struct {
	configstore.ConfigStore

	mu          sync.Mutex
	headerFlows map[string]*tables.TableMCPPerUserHeaderFlow
	tempTokens  map[string]*tables.TempToken

	// credentials backs GetMCPPerUserHeaderCredentialByMode, keyed by
	// mcp_client_id alone (deliberately ignoring mode/identity matching) so
	// GetCredentialByMode's own guard — not incidental store-side filtering —
	// is what's under test. credentialLookupCalls counts invocations so a
	// test can assert the guard short-circuited before ever reaching the
	// store.
	credentials           map[string]*tables.TableMCPPerUserHeaderCredential
	credentialLookupCalls int
}

func newTestConfigStore() *testConfigStore {
	return &testConfigStore{
		headerFlows: make(map[string]*tables.TableMCPPerUserHeaderFlow),
		tempTokens:  make(map[string]*tables.TempToken),
		credentials: make(map[string]*tables.TableMCPPerUserHeaderCredential),
	}
}

// GetMCPPerUserHeaderCredentialByMode is the test-double equivalent of the
// real store's method of the same name. Unlike the real implementation, it
// matches on mcp_client_id alone regardless of mode/identity — the point of
// this double is to prove GetCredentialByMode's own identity guard (not
// store-side row absence) decides whether a lookup is attempted at all.
func (s *testConfigStore) GetMCPPerUserHeaderCredentialByMode(_ context.Context, _ schemas.MCPAuthMode, _, mcpClientID string) (*tables.TableMCPPerUserHeaderCredential, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.credentialLookupCalls++
	row, ok := s.credentials[mcpClientID]
	if !ok {
		return nil, nil
	}
	return bifrost.Ptr(*row), nil
}

func (s *testConfigStore) GetMCPPerUserHeaderFlowByModeIdentityAndMCPClient(_ context.Context, mode schemas.MCPAuthMode, identity, mcpClientID string) (*tables.TableMCPPerUserHeaderFlow, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, flow := range s.headerFlows {
		if flow.FlowMode != string(mode) || flow.MCPClientID != mcpClientID {
			continue
		}
		switch mode {
		case schemas.MCPAuthModeUser:
			if flow.UserID != nil && *flow.UserID == identity {
				return bifrost.Ptr(*flow), nil
			}
		case schemas.MCPAuthModeVK:
			if flow.VirtualKeyID != nil && *flow.VirtualKeyID == identity {
				return bifrost.Ptr(*flow), nil
			}
		case schemas.MCPAuthModeSession:
			if flow.SessionID == identity {
				return bifrost.Ptr(*flow), nil
			}
		}
	}
	return nil, nil
}

func (s *testConfigStore) CreateMCPPerUserHeaderFlow(_ context.Context, flow *tables.TableMCPPerUserHeaderFlow) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.headerFlows[flow.ID] = bifrost.Ptr(*flow)
	return nil
}

func (s *testConfigStore) UpdateMCPPerUserHeaderFlow(_ context.Context, flow *tables.TableMCPPerUserHeaderFlow) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.headerFlows[flow.ID] = bifrost.Ptr(*flow)
	return nil
}

func (s *testConfigStore) CreateTempToken(_ context.Context, token *tables.TempToken, _ ...*gorm.DB) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tempTokens[token.ID] = bifrost.Ptr(*token)
	return nil
}

// newTestProvider returns a provider over store with its credential cache in a live store of its own
// and the temp-token setting off.
func newTestProvider(t *testing.T, store *testConfigStore) *Provider {
	t.Helper()
	return newTestProviderWith(t, store, configstore.ClientConfig{})
}

// newTestProviderWith is newTestProvider with settings as its client settings.
func newTestProviderWith(t *testing.T, store *testConfigStore, settings configstore.ClientConfig) *Provider {
	t.Helper()
	p, err := NewProvider(store, livestoretest.WithClientSettings(t, settings), bifrost.NewDefaultLogger(schemas.LogLevelError))
	require.NoError(t, err)
	return p
}

// newTempTokenProvider is newTestProvider with the temp-token setting on.
func newTempTokenProvider(t *testing.T, store *testConfigStore) *Provider {
	t.Helper()
	return newTestProviderWith(t, store, configstore.ClientConfig{MCPEnableTempTokenAuth: true})
}

// newTempTokenService wires a temptoken.Service with the mcp_headers_auth scope
// registered. Mirrors what handlers.RegisterTempTokenScopes does at server
// startup, but kept local so this package has no dependency on the handlers
// layer.
func newTempTokenService(t *testing.T, store *testConfigStore) *temptoken.Service {
	t.Helper()
	svc := temptoken.NewService(store, temptoken.NewRegistry())
	require.NoError(t, svc.Registry().Register(temptoken.Scope{
		Name: temptoken.MCPHeadersAuthScopeName,
		AllowedRoutes: []temptoken.RoutePattern{
			{Method: "GET", Path: "/api/mcp/per-user-headers/flows/{id}"},
			{Method: "PUT", Path: "/api/mcp/per-user-headers/flows/{id}"},
		},
		ResourceIDInPath: "{id}",
		MaxTTL:           SubmissionFlowTTL,
	}))
	return svc
}

// TestMCPTempTokenAuthEnabledReadsTheClientSettings checks that the temp-token setting is the live
// store's client setting, never read from the config store, whose test double has none to read.
func TestMCPTempTokenAuthEnabledReadsTheClientSettings(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		live := livestoretest.WithClientSettings(t, configstore.ClientConfig{MCPEnableTempTokenAuth: enabled})
		provider, err := NewProvider(newTestConfigStore(), live, bifrost.NewDefaultLogger(schemas.LogLevelError))
		require.NoError(t, err)
		assert.Equal(t, enabled, provider.mcpTempTokenAuthEnabled())
	}
	notLoaded, err := NewProvider(newTestConfigStore(), livestoretest.New(t), bifrost.NewDefaultLogger(schemas.LogLevelError))
	require.NoError(t, err)
	assert.False(t, notLoaded.mcpTempTokenAuthEnabled(), "off until the client settings load")
}

func TestInitiateUserSubmissionFlow_TempTokenGatedByClientConfig(t *testing.T) {
	// Verifies that the MCPEnableTempTokenAuth client-config toggle gates the
	// URL fragment on the submit URL — the same behavior the OAuth surface
	// already had and that headers must mirror for the UI switch to control
	// both kinds uniformly.
	const (
		mcpClientID = "test-mcp-client"
		identity    = "test-user"
		baseURL     = "http://localhost:8080"
	)

	t.Run("toggle disabled: URL has no fragment", func(t *testing.T) {
		store := newTestConfigStore()
		provider := newTestProvider(t, store)
		provider.SetTempTokenService(newTempTokenService(t, store))

		initiation, err := provider.InitiateUserSubmissionFlow(context.Background(), schemas.MCPAuthModeUser, identity, mcpClientID, baseURL)
		require.NoError(t, err)
		assert.NotContains(t, initiation.FrontendURL, "#t=", "temp-token fragment must not be appended when toggle is off")
		assert.Empty(t, store.tempTokens, "Mint must not be called when toggle is off")
	})

	t.Run("toggle enabled (VK mode): URL carries fragment", func(t *testing.T) {
		// VK/session-mode flows are intentionally shareable and continue to mint
		// when the toggle is on; user-mode is gated separately (see subtest below).
		store := newTestConfigStore()
		provider := newTempTokenProvider(t, store)
		provider.SetTempTokenService(newTempTokenService(t, store))

		initiation, err := provider.InitiateUserSubmissionFlow(context.Background(), schemas.MCPAuthModeVK, identity, mcpClientID, baseURL)
		require.NoError(t, err)
		assert.Contains(t, initiation.FrontendURL, "#t=", "temp-token fragment must be appended when toggle is on")
		require.Len(t, store.tempTokens, 1, "Mint must be called exactly once when toggle is on")
		for _, tok := range store.tempTokens {
			assert.Equal(t, temptoken.MCPHeadersAuthScopeName, tok.Scope)
			assert.Equal(t, initiation.FlowID, tok.ResourceID, "minted token must be bound to the flow row's ID")
		}
	})

	t.Run("toggle enabled (user mode): mint is skipped", func(t *testing.T) {
		// User-mode flows must never mint a temp token even when the toggle is on:
		// the handler-side identity gate requires caller user_id to match
		// flow.UserID, and the temp-token middleware bypasses cookie resolution,
		// which would 403 even legitimate users.
		store := newTestConfigStore()
		provider := newTempTokenProvider(t, store)
		provider.SetTempTokenService(newTempTokenService(t, store))

		initiation, err := provider.InitiateUserSubmissionFlow(context.Background(), schemas.MCPAuthModeUser, identity, mcpClientID, baseURL)
		require.NoError(t, err)
		assert.NotContains(t, initiation.FrontendURL, "#t=", "user-mode flows must not carry a temp-token fragment")
		assert.Empty(t, store.tempTokens, "Mint must not be called for user-mode flows")
	})

	t.Run("no temp-token service installed: URL has no fragment", func(t *testing.T) {
		store := newTestConfigStore()
		provider := newTempTokenProvider(t, store) // SetTempTokenService not called

		initiation, err := provider.InitiateUserSubmissionFlow(context.Background(), schemas.MCPAuthModeUser, identity, mcpClientID, baseURL)
		require.NoError(t, err)
		assert.NotContains(t, initiation.FrontendURL, "#t=", "no fragment when temp-token service is unavailable")
	})
}

// sanity: the auth-page URL always carries the flow ID + kind=headers query
// param, regardless of the temp-token toggle. Guards against URL-shape
// regressions that would break the dashboard auth landing page.
func TestInitiateUserSubmissionFlow_URLShape(t *testing.T) {
	store := newTestConfigStore()
	provider := newTestProvider(t, store)

	initiation, err := provider.InitiateUserSubmissionFlow(context.Background(), schemas.MCPAuthModeUser, "u", "client", "http://localhost:8080/")
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(initiation.FrontendURL, "http://localhost:8080/workspace/mcp-sessions/auth?flow="))
	assert.Contains(t, initiation.FrontendURL, "&kind=headers")
	assert.WithinDuration(t, time.Now().Add(SubmissionFlowTTL), initiation.ExpiresAt, time.Second)
}
