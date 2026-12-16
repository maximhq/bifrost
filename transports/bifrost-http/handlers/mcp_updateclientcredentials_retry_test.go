package handlers

import (
	"context"
	"fmt"
	"testing"

	"github.com/maximhq/bifrost/core/mcp"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/transports/v2/bifrost-http/lib"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

// fakeUpdateCredsMCPManager is a minimal MCPManager test double: ReloadMCPClient
// counts its calls and both it and UpdateMCPClientCredentials return err; every
// other method is a no-op. The cache evictions come from the embedded nil
// MCPManager and panic if called.
type fakeUpdateCredsMCPManager struct {
	MCPManager
	err         error // returned on every call
	reloadCalls int
}

// UpdateMCPClientCredentials returns err.
func (m *fakeUpdateCredsMCPManager) UpdateMCPClientCredentials(_ context.Context, _ string, _ ...livestore.RefreshOption) error {
	return m.err
}

func (m *fakeUpdateCredsMCPManager) RemoveMCPClient(_ context.Context, _ string) error { return nil }
func (m *fakeUpdateCredsMCPManager) ReconnectMCPClient(_ context.Context, _ string) error {
	return nil
}
func (m *fakeUpdateCredsMCPManager) RefreshMCPClientTools(_ context.Context, _ string) (int, error) {
	return 0, nil
}
func (m *fakeUpdateCredsMCPManager) CloseAndMarkNeedsReauth(_ context.Context, _ string) error {
	return nil
}

// ReloadMCPClient counts the call and returns err.
func (m *fakeUpdateCredsMCPManager) ReloadMCPClient(_ context.Context, _ string, _ ...livestore.RefreshOption) error {
	m.reloadCalls++
	return m.err
}

// VerifyMCPClient accepts every client.
func (m *fakeUpdateCredsMCPManager) VerifyMCPClient(_ context.Context, _ *schemas.MCPClientConfig) (*schemas.MCPDiscovery, error) {
	return nil, nil
}
func (m *fakeUpdateCredsMCPManager) VerifyPerUserOAuthConnection(_ context.Context, _ *schemas.MCPClientConfig, _ string) (*schemas.MCPDiscovery, error) {
	return &schemas.MCPDiscovery{}, nil
}
func (m *fakeUpdateCredsMCPManager) VerifyHeadersConnection(_ context.Context, _ *schemas.MCPClientConfig, _ map[string]string) (*schemas.MCPDiscovery, error) {
	return &schemas.MCPDiscovery{}, nil
}
func (m *fakeUpdateCredsMCPManager) SetClientDiscovery(_ string, _ *schemas.MCPDiscovery) {
}
func (m *fakeUpdateCredsMCPManager) RequiresPerCallConnection(_ *schemas.MCPClientConfig) bool {
	return false
}

func (*fakeUpdateCredsMCPManager) IsMCPAllowedForUser(context.Context, string, string) bool {
	return false
}

func (*fakeUpdateCredsMCPManager) IsMCPCredentialActionAllowedOnOthers(*fasthttp.RequestCtx, MCPCredentialAction) bool {
	return false
}

// TestAWriteAsksTheManagerOnceWhenTheClientIsBusy checks that a handler hands a write to its
// manager once, even when another operation holds the client: the manager waits that operation out
// itself, so the row is re-read once and the peers hear of the write once.
func TestAWriteAsksTheManagerOnceWhenTheClientIsBusy(t *testing.T) {
	SetLogger(&mockLogger{})
	h, mgr := newOpenAPITestHandler(t)
	storeMCPClient(t, h, &schemas.MCPClientConfig{
		ID: "client-notes", Name: "notes", ConnectionType: schemas.MCPConnectionTypeHTTP, AuthType: schemas.MCPAuthTypeNone,
		ConnectionString: schemas.NewSecretVar("https://mcp.example.com/mcp"),
	})
	busy := &fakeUpdateCredsMCPManager{err: lib.NotApplied(livestore.KindMCPClient, "client-notes", fmt.Errorf("mcp client client-notes: %w", mcp.ErrMCPClientBusy))}
	h.manager = withEvictions(&busyReloadManager{openAPIRecordingManager: mgr, busy: busy}, &evictionLog{})

	status, respBody := doMCPRequest(t, h.updateMCPClient, fasthttp.MethodPut, `{"description":"notes and more"}`, "client-notes", false)
	require.Equal(t, fasthttp.StatusInternalServerError, status, respBody)
	assert.Equal(t, 1, busy.reloadCalls, "the manager is asked once")
}

// busyReloadManager answers every reload with the busy manager's error, counting the calls there.
type busyReloadManager struct {
	*openAPIRecordingManager
	busy *fakeUpdateCredsMCPManager
}

// ReloadMCPClient forwards to the busy manager.
func (m *busyReloadManager) ReloadMCPClient(ctx context.Context, id string, opts ...livestore.RefreshOption) error {
	return m.busy.ReloadMCPClient(ctx, id, opts...)
}
