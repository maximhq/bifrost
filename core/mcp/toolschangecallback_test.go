package mcp

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// toolsChangeCall records one invocation of a registered SetDiscoveryChangeCallback.
type toolsChangeCall struct {
	clientID, name string
	tools          map[string]schemas.ChatTool
}

// TestSetClientDiscovery_FiresToolsChangeCallback pins the funnel's simplest
// entry point: SetClientDiscovery (used by per-call clients' own AddClient/
// UpdateClientCredentials discovery, and directly by admin-verify HTTP
// handlers) must notify a registered callback with the fresh result so the
// transport layer can persist it — core/mcp has no DB access of its own.
func TestSetClientDiscovery_FiresToolsChangeCallback(t *testing.T) {
	m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), nil, &MockLogger{}, nil)
	config := &schemas.MCPClientConfig{ID: "client-1", Name: "client-one"}
	putClient(m, &schemas.MCPClientState{Name: config.Name, ExecutionConfig: config})

	var calls []toolsChangeCall
	m.SetDiscoveryChangeCallback(func(clientID, name string, discovery *schemas.MCPDiscovery) {
		calls = append(calls, toolsChangeCall{clientID, name, discovery.Tools})
	})

	tools := map[string]schemas.ChatTool{"echo": {Type: "function"}}
	m.SetClientDiscovery(config.ID, &schemas.MCPDiscovery{Tools: tools})

	require.Len(t, calls, 1)
	assert.Equal(t, config.ID, calls[0].clientID)
	assert.Equal(t, config.Name, calls[0].name)
	assert.Equal(t, tools, calls[0].tools)
}

// TestSetClientDiscovery_UnknownClient_DoesNotFireCallback confirms the callback
// only fires for a real mutation — calling SetClientDiscovery for a client that
// isn't (or is no longer) registered must not notify a stale/nonexistent
// entry.
// Callbacks fire after the manager's lock is released, so two changes can fire out of order. Each
// delivers the client's discovery as installed when it fires, so the last one delivered is current.
func TestDiscoveryChanged_LateCallbackDeliversTheCurrentDiscovery(t *testing.T) {
	m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), nil, &MockLogger{}, nil)
	var delivered []string
	m.SetDiscoveryChangeCallback(func(_, _ string, discovery *schemas.MCPDiscovery) {
		delivered = append(delivered, discovery.Instructions)
	})
	config := &schemas.MCPClientConfig{ID: "docs-id", Name: "docs"}
	state := putClient(m, &schemas.MCPClientState{Name: "docs", ExecutionConfig: config})

	m.mu.Lock()
	m.discoveryStore.SetDiscovery(m.ctx, config, &schemas.MCPDiscovery{Tools: map[string]schemas.ChatTool{}, Instructions: "first"})
	older := m.discoveryChanged(state, "docs-id")
	m.discoveryStore.SetDiscovery(m.ctx, config, &schemas.MCPDiscovery{Tools: map[string]schemas.ChatTool{}, Instructions: "second"})
	newer := m.discoveryChanged(state, "docs-id")
	m.mu.Unlock()
	require.NotNil(t, older)
	require.NotNil(t, newer)

	newer()
	older() // fires last
	assert.Equal(t, []string{"second", "second"}, delivered, "a late callback must not deliver a superseded discovery")
}

func TestSetClientDiscovery_UnknownClient_DoesNotFireCallback(t *testing.T) {
	m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), nil, &MockLogger{}, nil)

	fired := false
	m.SetDiscoveryChangeCallback(func(clientID, name string, discovery *schemas.MCPDiscovery) {
		fired = true
	})

	m.SetClientDiscovery("does-not-exist", &schemas.MCPDiscovery{Tools: map[string]schemas.ChatTool{}})

	assert.False(t, fired)
}

// TestConnectToMCPClient_SuccessfulDial_FiresToolsChangeCallback covers the
// sticky-client funnel entry point: a live connect/reconnect that discovers
// tools via list_tools must also notify, exactly like the per-call path —
// sticky clients have the identical "freshly discovered tools never reach
// the DB" gap per-call ones do, so both must go through the same seam.
func TestConnectToMCPClient_SuccessfulDial_FiresToolsChangeCallback(t *testing.T) {
	ts := buildGatedMCPServer(t, nil)

	m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), nil, &MockLogger{}, nil)
	t.Cleanup(func() { _ = m.Cleanup() })
	config := newMakeBeforeBreakConfig("sticky-dial-client", ts.URL)
	toolName := config.Name + "-echo"

	var calls []toolsChangeCall
	m.SetDiscoveryChangeCallback(func(clientID, name string, discovery *schemas.MCPDiscovery) {
		calls = append(calls, toolsChangeCall{clientID, name, discovery.Tools})
	})

	accountOf(m).set(config)
	require.NoError(t, m.connectToMCPClient(context.Background(), config, nil))

	require.Len(t, calls, 1)
	assert.Equal(t, config.ID, calls[0].clientID)
	assert.Contains(t, calls[0].tools, toolName)
}

// TestPerformCheck_PerCall_SuccessfulDiscovery_FiresToolsChangeCallback
// covers the periodic checker's own refresh (checkPerCall -> writeBackTools)
// — the path that, before this funnel existed, was the one place a client's
// tools could silently drift out of sync with the DB indefinitely, since
// nothing else revisits a per-call client after its first discovery.
func TestPerformCheck_PerCall_SuccessfulDiscovery_FiresToolsChangeCallback(t *testing.T) {
	ts, _ := buildAdminDiscoveryHTTPServer(t)

	cred := &fakeAdminCredStore{headers: http.Header{"Authorization": []string{"Bearer shared-token"}}}
	manager := &MCPManager{
		ctx:            context.Background(),
		discoveryStore: NewDiscoveryStore(nil, nil),
		credStore:      cred,
		logger:         &MockLogger{},
		account:        newTestAccount(),
		clientMap:      map[string]*clientConn{},
	}

	state, config := newSyncTestClientState("client-checker-percall", "checker-client", schemas.MCPAuthTypeHeaders)
	config.ConnectionType = schemas.MCPConnectionTypeHTTP
	config.ConnectionString = schemas.NewSecretVar(ts.URL)
	putClient(manager, state)

	var calls []toolsChangeCall
	manager.SetDiscoveryChangeCallback(func(clientID, name string, discovery *schemas.MCPDiscovery) {
		calls = append(calls, toolsChangeCall{clientID, name, discovery.Tools})
	})

	checker := NewClientConnectionChecker(manager, config.ID, time.Minute, false, &MockLogger{})
	checker.performCheck()

	require.Len(t, calls, 1)
	assert.Equal(t, config.ID, calls[0].clientID)
	assert.Contains(t, calls[0].tools, "checker-client-echo")
}

// TestAddClient_RestoreFromStore_DoesNotFireToolsChangeCallback pins the
// deliberate exception: AddClient for a client whose tool set the discovery
// store already holds (the normal boot path for a per-call client whose tools
// are already in the DB, which the store is filled from first) must NOT
// notify: nothing changed, so there is nothing new to persist. Only a
// genuine fresh discovery result should reach the callback.
func TestAddClient_RestoreFromStore_DoesNotFireToolsChangeCallback(t *testing.T) {
	m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), nil, &MockLogger{}, nil)
	t.Cleanup(func() { _ = m.Cleanup() })

	fired := false
	m.SetDiscoveryChangeCallback(func(clientID, name string, discovery *schemas.MCPDiscovery) {
		fired = true
	})

	config := &schemas.MCPClientConfig{
		ID:                "restore-client",
		Name:              "restore_client",
		ConnectionType:    schemas.MCPConnectionTypeHTTP,
		ConnectionString:  schemas.NewSecretVar("https://example.invalid/mcp"),
		AuthType:          schemas.MCPAuthTypePerUserHeaders,
		PerUserHeaderKeys: []string{"X-User-Token"},
	}
	require.NoError(t, m.discoveryStore.SetDiscovery(context.Background(), config, &schemas.MCPDiscovery{Tools: map[string]schemas.ChatTool{"tool-a": {}}}))

	require.NoError(t, addClient(context.Background(), m, config))

	assert.False(t, fired, "adding a client whose tools the store already holds must not re-trigger persistence")
}
