package mcp

import (
	"context"
	"strings"
	"testing"

	"github.com/maximhq/bifrost/core/schemas"
)

// newReachabilityTestManager builds a manager holding the given client configs with no
// discovered tools, the snapshot a discovery refresh leaves behind while it re-lists.
func newReachabilityTestManager(t *testing.T, clients ...*schemas.MCPClientConfig) *MCPManager {
	t.Helper()
	m := NewMCPManager(context.Background(), schemas.MCPConfig{}, nil, &MockLogger{}, nil)
	m.mu.Lock()
	for _, config := range clients {
		m.clientMap[config.ID] = &schemas.MCPClientState{
			Name:            config.Name,
			ExecutionConfig: config,
			State:           schemas.MCPConnectionStateHealthy,
		}
	}
	m.mu.Unlock()
	return m
}

func codeModeTestClient(id, name string) *schemas.MCPClientConfig {
	return &schemas.MCPClientConfig{
		ID:               id,
		Name:             name,
		ToolsToExecute:   []string{"*"},
		IsCodeModeClient: true,
	}
}

func narrowReachabilityContext(includeClients, includeTools any) *schemas.BifrostContext {
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	if includeClients != nil {
		ctx.SetValue(schemas.MCPContextKeyIncludeClients, includeClients)
	}
	if includeTools != nil {
		ctx.SetValue(schemas.MCPContextKeyIncludeTools, includeTools)
	}
	return ctx
}

func toolCallRequest(name string) *schemas.BifrostMCPRequest {
	n := name
	return &schemas.BifrostMCPRequest{
		RequestType:                  schemas.MCPRequestTypeChatToolCall,
		ChatAssistantMessageToolCall: &schemas.ChatAssistantMessageToolCall{Function: schemas.ChatAssistantMessageToolCallFunction{Name: &n}},
	}
}

func TestCodeModeClientReachable_EmptyDiscoveryFallsBackToConfig(t *testing.T) {
	m := newReachabilityTestManager(t, codeModeTestClient("cm-id", "mslearncm"))

	tests := []struct {
		name           string
		includeClients any
		includeTools   any
		want           bool
	}{
		{name: "wildcard tool filter admits configured client", includeTools: []string{"mslearncm-*"}, want: true},
		{name: "specific tool filter admits configured client", includeTools: []string{"mslearncm-fetch"}, want: true},
		{name: "wildcard clients filter admits configured client", includeClients: []string{"*"}, want: true},
		{name: "named client filter admits configured client", includeClients: []string{"mslearncm"}, want: true},
		{name: "empty include tools still refuses", includeTools: []string{}, want: false},
		{name: "other client tools refuse", includeTools: []string{"other-*"}, want: false},
		{name: "other client allow list refuses", includeClients: []string{"other"}, want: false},
		{name: "empty client allow list refuses", includeClients: []string{}, want: false},
		{name: "near prefix tool name refuses", includeTools: []string{"mslearncmx-*"}, want: false},
		{name: "other client allow list beats matching tools", includeClients: []string{"other"}, includeTools: []string{"mslearncm-*"}, want: false},
		{name: "matching client allow list still needs matching tools", includeClients: []string{"mslearncm"}, includeTools: []string{"other-*"}, want: false},
		{name: "wildcard client with empty tools refuses", includeClients: []string{"*"}, includeTools: []string{}, want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := narrowReachabilityContext(tt.includeClients, tt.includeTools)
			if got := m.codeModeClientReachable(ctx); got != tt.want {
				t.Fatalf("codeModeClientReachable() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestCodeModeClientReachable_LiveSnapshotStaysAuthoritative(t *testing.T) {
	other := &schemas.MCPClientConfig{ID: "other-id", Name: "other", ToolsToExecute: []string{"*"}}
	m := newReachabilityTestManager(t, codeModeTestClient("cm-id", "mslearncm"), other)
	if err := m.discoveryStore.SetDiscovery(context.Background(), other, discoveryOf("other", "echo")); err != nil {
		t.Fatalf("SetDiscovery() error = %v", err)
	}

	// The live snapshot names another client, so the configured fallback must not run even
	// though the code-mode client's config and filters would admit it.
	ctx := narrowReachabilityContext(nil, []string{"other-echo", "mslearncm-*"})
	if m.codeModeClientReachable(ctx) {
		t.Fatal("codeModeClientReachable() = true while the live snapshot lists another client")
	}
}

func TestCodeModeClientReachable_EmptyDiscoveryFallbackHonorsClientLifecycle(t *testing.T) {
	disabled := codeModeTestClient("disabled-id", "disabledcm")
	noTools := &schemas.MCPClientConfig{ID: "notools-id", Name: "notoolscm", IsCodeModeClient: true}
	emptyTools := &schemas.MCPClientConfig{ID: "emptytools-id", Name: "emptytoolscm", IsCodeModeClient: true, ToolsToExecute: []string{}}
	plain := &schemas.MCPClientConfig{ID: "plain-id", Name: "plaincm", ToolsToExecute: []string{"*"}}
	m := newReachabilityTestManager(t, disabled, noTools, emptyTools, plain)
	m.mu.Lock()
	m.clientMap["disabled-id"].State = schemas.MCPConnectionStateDisabled
	m.mu.Unlock()

	for _, includeTools := range [][]string{{"disabledcm-*"}, {"notoolscm-*"}, {"emptytoolscm-*"}, {"plaincm-*"}} {
		ctx := narrowReachabilityContext(nil, includeTools)
		if m.codeModeClientReachable(ctx) {
			t.Fatalf("codeModeClientReachable(%v) = true, want false", includeTools)
		}
	}
}

func TestPrepareToolExecution_EmptyDiscoveryFallbackKeepsToolPermissions(t *testing.T) {
	m := newReachabilityTestManager(t, codeModeTestClient("cm-id", "mslearncm"))
	m.toolsManager.SetCodeMode(fakeCodeMode{})
	metaRequest := toolCallRequest("executeToolCode")

	ctx := narrowReachabilityContext(nil, []string{"mslearncm-*"})
	_, _, _, release, err := m.prepareToolExecution(ctx, metaRequest)
	if err != nil {
		t.Fatalf("prepareToolExecution(executeToolCode) error = %v, want fallback admission", err)
	}
	release()

	// The same empty-snapshot fallback must not admit a meta-tool call narrowed away from the
	// code-mode client.
	for _, tc := range []struct {
		name string
		ctx  *schemas.BifrostContext
	}{
		{name: "empty include tools", ctx: narrowReachabilityContext(nil, []string{})},
		{name: "other client tools", ctx: narrowReachabilityContext(nil, []string{"other-*"})},
		{name: "other client allow list", ctx: narrowReachabilityContext([]string{"other"}, nil)},
	} {
		if _, _, _, _, err := m.prepareToolExecution(tc.ctx, metaRequest); err == nil || !strings.Contains(err.Error(), "no code mode client available") {
			t.Fatalf("%s: error = %v, want no code mode client refusal", tc.name, err)
		}
	}

	// A configured client's undiscovered tool is still not callable through the regular tool
	// path while discovery is empty.
	_, _, _, _, err = m.prepareToolExecution(ctx, toolCallRequest("mslearncm-fetch"))
	if err == nil || !strings.Contains(err.Error(), "is not available or not permitted") {
		t.Fatalf("undiscovered tool call error = %v, want not available or not permitted", err)
	}

	// With discovery present, the client-level allow-list still refuses a tool it does not
	// allow, and the fallback does not change that decision.
	restricted := &schemas.MCPClientConfig{
		ID:               "restricted-id",
		Name:             "restrictedcm",
		ToolsToExecute:   []string{"fetch"},
		IsCodeModeClient: true,
	}
	rm := newReachabilityTestManager(t, restricted)
	rm.toolsManager.SetCodeMode(fakeCodeMode{})
	if err := rm.discoveryStore.SetDiscovery(context.Background(), restricted, discoveryOf("restrictedcm", "fetch", "secret")); err != nil {
		t.Fatalf("SetDiscovery() error = %v", err)
	}
	rctx := narrowReachabilityContext(nil, []string{"restrictedcm-*"})
	_, _, _, _, err = rm.prepareToolExecution(rctx, toolCallRequest("restrictedcm-secret"))
	if err == nil || !strings.Contains(err.Error(), "ToolsToExecute") {
		t.Fatalf("disallowed tool call error = %v, want ToolsToExecute refusal", err)
	}
}

func TestCodeModeClientReachable_EmptyDiscoveryFallbackExposesNoTools(t *testing.T) {
	cm := codeModeTestClient("cm-id", "mslearncm")
	m := newReachabilityTestManager(t, cm)
	ctx := narrowReachabilityContext(nil, []string{"mslearncm-*"})
	if !m.codeModeClientReachable(ctx) {
		t.Fatal("configured code-mode client should be reachable while discovery is empty")
	}
	if got := m.GetToolPerClient(ctx); len(got) != 0 {
		t.Fatalf("GetToolPerClient() = %v, want no tools while discovery is empty", got)
	}
	if state, discovery := m.GetClientForTool(ctx, "mslearncm-fetch"); state != nil || discovery != nil {
		t.Fatalf("GetClientForTool() = (%v, %v), want nil while discovery is empty", state, discovery)
	}
}
