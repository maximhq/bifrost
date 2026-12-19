package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/maximhq/bifrost/core/mcp/utils"
	"github.com/maximhq/bifrost/core/schemas"
)

// =============================================================================
// isAuthFailureErrorText — unit coverage
// =============================================================================

func TestIsAuthFailureErrorText(t *testing.T) {
	tests := []struct {
		name   string
		errStr string
		want   bool
	}{
		{"plain 401", "tool call failed: 401 Unauthorized", true},
		{"plain 403", "tool call failed: 403 Forbidden", true},
		{"lowercase unauthorized text, no numeric code", "request rejected: unauthorized", true},
		{"lowercase forbidden text, no numeric code", "access forbidden for this resource", true},
		{"mixed case still matches", "Upstream returned Unauthorized", true},
		{"unrelated connectivity error", "connection refused", false},
		{"status 401 inside a sentence", "request failed with status 401: invalid token", true},
		{"a port that merely contains 401", "dial tcp 10.0.0.5:4010: connect: connection refused", false},
		{"a port that merely contains 403", "dial tcp 10.0.0.5:4030: i/o timeout", false},
		{"an id in the URL that merely contains 401", `Post "http://mcp.internal/tenants/84013/mcp": EOF`, false},
		{"unrelated bad request", "400 bad request", false},
		{"timeout text alone does not match", "context deadline exceeded", false},
		{"empty string", "", false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := isAuthFailureErrorText(tc.errStr); got != tc.want {
				t.Errorf("isAuthFailureErrorText(%q) = %v, want %v", tc.errStr, got, tc.want)
			}
		})
	}
}

// TestToolCallConnectionFailureOnAnAuthLikePortStaysTransient: a connection refused by an upstream
// whose port contains 401 is a transport blip, retried as one, not an auth rejection.
func TestToolCallConnectionFailureOnAnAuthLikePortStaysTransient(t *testing.T) {
	refused := &transport.Error{Err: errors.New(`Post "http://10.0.0.5:4010/mcp": dial tcp 10.0.0.5:4010: connect: connection refused`)}
	if isAuthFailure(refused) {
		t.Errorf("isAuthFailure(%q) = true, want false", refused)
	}
	if !isTransientToolCallError(refused) {
		t.Errorf("isTransientToolCallError(%q) = false, want true", refused)
	}
}

// isAuthFailureErrorText must disagree with isTransientError on the exact
// same input for the auth-shaped substring class: isTransientError treats it
// as permanent (false — don't retry a connection attempt), this function
// treats it as the positive retry trigger (true). Confirms the two are
// deliberately opposite polarity, not accidentally identical.
func TestIsAuthFailureErrorText_OpposesIsTransientErrorOnAuthText(t *testing.T) {
	err := errors.New("tool call failed: 401 Unauthorized")
	if isTransientError(err) {
		t.Fatalf("isTransientError should treat a 401 as permanent (non-retryable) for its own connection-establishment callers")
	}
	if !isAuthFailureErrorText(err.Error()) {
		t.Fatalf("isAuthFailureErrorText should treat the same 401 text as a positive retry trigger")
	}
}

// isAuthFailure matches mcp-go's typed 401 through any wrapping, and auth-shaped text inside the
// transport's error frame. A JSON-RPC error, which mcp-go hands back as plain text, is the tool's own
// answer and never matches, whatever it says.
func TestIsAuthFailure(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"typed 401", &transport.AuthorizationRequiredError{}, true},
		{"typed oauth 401", &transport.OAuthAuthorizationRequiredError{}, true},
		{"transport-wrapped 401", transport.NewError(&transport.AuthorizationRequiredError{}), true},
		{"fmt-wrapped 401", fmt.Errorf("call failed: %w", transport.NewError(&transport.AuthorizationRequiredError{})), true},
		{"transport 403", transport.NewError(errors.New("request failed with status 403: Forbidden")), true},
		{"fmt-wrapped transport 403", fmt.Errorf("call failed: %w", transport.NewError(errors.New("request failed with status 403: Forbidden"))), true},
		{"aws_sigv4 refusal on a tool call", transport.NewError(fmt.Errorf("failed to send request: %w", &url.Error{Op: "Post", URL: "https://gw.example.com/mcp",
			Err: &utils.AWSSigV4RejectedError{StatusCode: 403, Reason: utils.AWSSigV4ReasonExpired}})), true},
		{"a tool's own error saying forbidden", errors.New("forbidden: this caller may not use echo_tool"), false},
		{"a tool's own error saying 401", errors.New("tool call failed: 401 Unauthorized"), false},
		{"text only, chain lost", fmt.Errorf("call failed: %v", transport.NewError(&transport.AuthorizationRequiredError{})), false},
		{"unrelated", errors.New("connection refused"), false},
		{"nil", nil, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := isAuthFailure(tc.err); got != tc.want {
				t.Errorf("isAuthFailure(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

// BenchmarkIsAuthFailure measures classifying a failed tool call: mcp-go's typed 401, the same
// wrapped, one that reaches us only as text, and an unrelated error. Runs on failed calls only.
func BenchmarkIsAuthFailure(b *testing.B) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"typed", &transport.AuthorizationRequiredError{}},
		{"wrapped", fmt.Errorf("MCP tool call failed: %w", transport.NewError(&transport.AuthorizationRequiredError{}))},
		{"text-only", errors.New("MCP tool call failed: transport error: 401 Unauthorized")},
		{"not-auth", fmt.Errorf("MCP tool call failed: %w", transport.NewError(errors.New("connection refused")))},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_ = isAuthFailure(tc.err)
			}
		})
	}
}

// mcp-go v1.3.0 reports a 401 as AuthorizationRequiredError ("authorization required"), with no
// status code in the text: dials and probes must not retry it.
func TestAuthorizationRequiredIsPermanentForDialAndProbe(t *testing.T) {
	for name, err := range map[string]error{
		"plain":   transport.NewError(&transport.AuthorizationRequiredError{}),
		"oauth":   transport.NewError(&transport.OAuthAuthorizationRequiredError{}),
		"wrapped": fmt.Errorf("failed to initialize MCP client: %w", transport.NewError(&transport.AuthorizationRequiredError{})),
	} {
		t.Run(name, func(t *testing.T) {
			if isTransientError(err) {
				t.Errorf("isTransientError(%q) = true, want false", err)
			}
			if isTransientProbeError(err) {
				t.Errorf("isTransientProbeError(%q) = true, want false", err)
			}
			if isTransientToolCallError(err) {
				t.Errorf("isTransientToolCallError(%q) = true, want false", err)
			}
		})
	}
}

// isAuthFailureErrorText must NOT match Bifrost's own internal
// ErrOAuth2TokenExpired sentinel text (schemas.ErrOAuth2TokenExpired says
// "oauth2 token expired") — that sentinel is a genuinely different failure
// class (a connect-time failure already classified by Bifrost's own refresh
// logic via errors.Is, not text matching — see connectToMCPClient) vs. a raw
// unclassified upstream rejection here.
func TestIsAuthFailureErrorText_DoesNotOverlapOAuth2TokenExpiredSentinel(t *testing.T) {
	sentinelText := schemas.ErrOAuth2TokenExpired.Error()
	if isAuthFailureErrorText(sentinelText) {
		t.Fatalf("isAuthFailureErrorText unexpectedly matched Bifrost's own %q sentinel text", sentinelText)
	}
}

// =============================================================================
// Auth-failure retry — CallTool-level integration coverage
// =============================================================================
//
// These tests drive ToolsManager.ExecuteTool end to end against a real
// *client.Client wired to a fake transport.Interface (mark3labs/mcp-go's
// client.NewClient accepts any transport.Interface), so CallTool's actual
// error text — not a mocked shortcut — is what isAuthFailureErrorText
// evaluates. client.WithSession() marks the client pre-initialized so no
// real MCP `initialize` handshake is needed.

// fakeCallToolTransport is a minimal transport.Interface whose tools/call
// responses are scripted per invocation (by index): a non-nil entry in
// callErrs fails that attempt, a nil entry (or running past the slice)
// succeeds. Every other JSON-RPC method succeeds trivially.
//
// callResultIsError optionally scripts the "isError" field on a successful
// (non-callErrs) response by the same index — an upstream server reporting a
// failed tool execution over an otherwise-successful JSON-RPC call. A missing
// or out-of-range entry defaults to false (ordinary success).
type fakeCallToolTransport struct {
	mu                sync.Mutex
	callCount         int
	callErrs          []error
	callResultIsError []bool
}

func (f *fakeCallToolTransport) Start(_ context.Context) error { return nil }

func (f *fakeCallToolTransport) SendRequest(_ context.Context, request transport.JSONRPCRequest) (*transport.JSONRPCResponse, error) {
	if request.Method != "tools/call" {
		return &transport.JSONRPCResponse{JSONRPC: "2.0", ID: request.ID, Result: json.RawMessage(`{}`)}, nil
	}

	f.mu.Lock()
	idx := f.callCount
	f.callCount++
	f.mu.Unlock()

	if idx < len(f.callErrs) && f.callErrs[idx] != nil {
		return nil, f.callErrs[idx]
	}

	isError := idx < len(f.callResultIsError) && f.callResultIsError[idx]
	result := json.RawMessage(fmt.Sprintf(`{"content":[{"type":"text","text":"ok"}],"isError":%t}`, isError))
	return &transport.JSONRPCResponse{JSONRPC: "2.0", ID: request.ID, Result: result}, nil
}

func (f *fakeCallToolTransport) SendNotification(_ context.Context, _ mcp.JSONRPCNotification) error {
	return nil
}
func (f *fakeCallToolTransport) SetNotificationHandler(_ func(mcp.JSONRPCNotification)) {}
func (f *fakeCallToolTransport) Close() error                                           { return nil }
func (f *fakeCallToolTransport) GetSessionId() string                                   { return "fake-session" }

func (f *fakeCallToolTransport) CallCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.callCount
}

// authRetryClientManager is a ClientManager test double that tracks
// AcquireClientConn / ReconnectClient invocations so tests can assert on
// exactly what attemptAuthFailureRecovery triggers. Optional signal channels
// let background-goroutine tests (the shared-connection path) synchronize
// without sleeping.
type authRetryClientManager struct {
	state *schemas.MCPClientState

	acquireConn  *client.Client
	acquireErr   error
	acquireCalls atomic.Int32
	onAcquire    func() // when non-nil, runs inside AcquireClientConn

	reconnectErr    error
	reconnectCalls  atomic.Int32
	reconnectSignal chan struct{}

	// reconnectGate, when non-nil, blocks an in-flight ReconnectClient until
	// the channel is closed, letting tests hold the reconnect open while the
	// caller's bounded wait (or a concurrent second caller) races against it.
	reconnectGate chan struct{}
	// reconnectRejected counts callers that lost the in-flight race and got
	// the "already in progress" error, mirroring the real manager's guard.
	reconnectRejected atomic.Int32
	// awaitSignal, when non-nil, is sent to when a caller starts AwaitReconnect.
	awaitSignal chan struct{}

	// rerouteToolState, when non-nil, is what GetClientForTool returns
	// instead of state — simulating global tool routing having picked a
	// different client for this tool name by the time a stale lookup runs.
	// Its discovery is rerouteDiscovery.
	rerouteToolState *schemas.MCPClientState
	rerouteDiscovery *schemas.MCPDiscovery
	// byNameState, when non-nil, is what GetClientByName(state.Name) returns
	// instead of state itself — simulating the reconnected client having a
	// different identity (e.g. a different ExecutionConfig.ID, as if it was
	// deleted and recreated under the same name) by the time the
	// post-reconnect reacquire runs.
	byNameState *schemas.MCPClientState

	// stateDiscovery is state's discovery (client state itself carries no
	// discovery data; the mock stands in for the discovery store too).
	stateDiscovery *schemas.MCPDiscovery

	inflightMu sync.Mutex
	inflight   *inflightClientOp
}

func (m *authRetryClientManager) GetClientByName(clientName string) *schemas.MCPClientState {
	if m.byNameState != nil {
		return m.byNameState
	}
	if m.state != nil && m.state.Name == clientName {
		return m.state
	}
	return nil
}

func (m *authRetryClientManager) GetClientForTool(_ context.Context, toolName string) (*schemas.MCPClientState, *schemas.MCPDiscovery) {
	if m.rerouteToolState != nil {
		if _, ok := m.rerouteDiscovery.GetTools()[toolName]; ok {
			return m.rerouteToolState, m.rerouteDiscovery
		}
	}
	if m.state != nil {
		if _, ok := m.stateDiscovery.GetTools()[toolName]; ok {
			return m.state, m.stateDiscovery
		}
	}
	return nil, nil
}

// discoveryFor resolves against whichever of the mock's states carries this
// client ID, mirroring how the real manager reads its discovery store.
func (m *authRetryClientManager) discoveryFor(clientID string) *schemas.MCPDiscovery {
	if m.rerouteToolState != nil && m.rerouteToolState.ExecutionConfig != nil && m.rerouteToolState.ExecutionConfig.ID == clientID {
		return m.rerouteDiscovery
	}
	if m.state != nil && m.state.ExecutionConfig != nil && m.state.ExecutionConfig.ID == clientID {
		return m.stateDiscovery
	}
	return nil
}

func (m *authRetryClientManager) GetToolsForClient(_ context.Context, clientID string) map[string]schemas.ChatTool {
	return m.discoveryFor(clientID).GetTools()
}

func (m *authRetryClientManager) GetInstructionsForClient(_ context.Context, clientID string) string {
	return m.discoveryFor(clientID).GetInstructions()
}

func (m *authRetryClientManager) GetToolPerClient(_ context.Context) map[string][]schemas.ChatTool {
	return nil
}

// GetCallerDiscovery serves the fake's tools, with no connect tools or instructions.
func (m *authRetryClientManager) GetCallerDiscovery(ctx context.Context, _ bool) CallerDiscovery {
	return CallerDiscovery{ToolsPerClient: m.GetToolPerClient(ctx)}
}

func (m *authRetryClientManager) ConnectToolClient(context.Context, string) *schemas.MCPClientState {
	return nil
}

func (m *authRetryClientManager) InstructionCaps() InstructionCaps { return InstructionCaps{} }

func (m *authRetryClientManager) GetPluginPipeline() PluginPipeline      { return nil }
func (m *authRetryClientManager) ReleasePluginPipeline(_ PluginPipeline) {}

func (m *authRetryClientManager) AcquireClientConn(_ *schemas.BifrostContext, _ *schemas.MCPClientState) (*client.Client, func(), error) {
	m.acquireCalls.Add(1)
	if m.onAcquire != nil {
		m.onAcquire()
	}
	if m.acquireErr != nil {
		return nil, nil, m.acquireErr
	}
	return m.acquireConn, func() {}, nil
}

// ReconnectClient mirrors the real MCPManager.beginExclusiveClientOp
// contract: a completed op is left in m.inflight rather than cleared, so a
// caller that lost the race and calls AwaitReconnect afterward still finds
// the (by-then-finished) op instead of racing a delete. A new call only
// starts a fresh op when none is present or the previous one has finished.
func (m *authRetryClientManager) ReconnectClient(_ string) error {
	op := &inflightClientOp{done: make(chan struct{})}
	m.inflightMu.Lock()
	if m.inflight != nil {
		select {
		case <-m.inflight.done:
			// Previous op finished; replace it and proceed as the new winner.
		default:
			m.inflightMu.Unlock()
			m.reconnectRejected.Add(1)
			return ErrMCPClientBusy
		}
	}
	m.inflight = op
	m.inflightMu.Unlock()

	m.reconnectCalls.Add(1)
	if m.reconnectSignal != nil {
		select {
		case m.reconnectSignal <- struct{}{}:
		default:
		}
	}
	if m.reconnectGate != nil {
		<-m.reconnectGate
	}
	err := m.reconnectErr

	op.err = err
	close(op.done)
	return err
}

// resetInflight clears any completed inflight record so the next
// ReconnectClient call starts from a clean no-op state. Only needed by tests
// that reuse the same authRetryClientManager across multiple reconnect
// phases and require no stale op to be observable via AwaitReconnect;
// ReconnectClient's own CompareAndSwap-style replace makes this unnecessary
// for tests that just call ReconnectClient again.
func (m *authRetryClientManager) resetInflight() {
	m.inflightMu.Lock()
	m.inflight = nil
	m.inflightMu.Unlock()
}

func (m *authRetryClientManager) AwaitReconnect(_ string, budget time.Duration) (bool, error) {
	m.inflightMu.Lock()
	op := m.inflight
	m.inflightMu.Unlock()
	if op == nil {
		return false, nil
	}
	if m.awaitSignal != nil {
		select {
		case m.awaitSignal <- struct{}{}:
		default:
		}
	}
	timer := time.NewTimer(budget)
	defer timer.Stop()
	select {
	case <-op.done:
		return true, op.err
	case <-timer.C:
		return false, nil
	}
}

func (m *authRetryClientManager) RunWithPluginPipeline(_ *schemas.BifrostContext, req *schemas.BifrostMCPRequest, op MCPOpFunc) (*schemas.BifrostMCPResponse, *schemas.BifrostError) {
	resp, err := op(req)
	if err != nil {
		return nil, &schemas.BifrostError{IsBifrostError: false, Error: &schemas.ErrorField{Message: err.Error()}}
	}
	return resp, nil
}

// authRetryCredStore is a schemas.MCPCredentialStore test double: configurable
// RequiresPerCallConnection, and a ForceRefresh whose call count (and,
// optionally, a signal channel for background-goroutine tests) is observable.
type authRetryCredStore struct {
	requiresPerCall bool

	forceRefreshErr    error
	forceRefreshCalls  atomic.Int32
	forceRefreshSignal chan struct{}
	// forceRefreshHold, when set, makes ForceRefresh wait for it to close (or
	// for its context to end) before returning; forceRefreshCtxErr records the
	// error its context held at that point.
	forceRefreshHold   chan struct{}
	forceRefreshCtxErr atomic.Value
}

func (s *authRetryCredStore) ConnectionHeaders(_ *schemas.BifrostContext, _ *schemas.MCPClientConfig) (http.Header, error) {
	return http.Header{}, nil
}

func (s *authRetryCredStore) RequestHeaders(_ *schemas.BifrostContext, _ *schemas.MCPClientConfig) (http.Header, error) {
	return http.Header{}, nil
}

func (s *authRetryCredStore) RequiresPerCallConnection(_ *schemas.MCPClientConfig) bool {
	return s.requiresPerCall
}

func (s *authRetryCredStore) ForceRefresh(ctx *schemas.BifrostContext, _ *schemas.MCPClientConfig) error {
	s.forceRefreshCalls.Add(1)
	if s.forceRefreshHold != nil {
		select {
		case <-s.forceRefreshHold:
		case <-ctx.Done():
		}
		s.forceRefreshCtxErr.Store(fmt.Sprint(ctx.Err()))
	}
	if s.forceRefreshSignal != nil {
		select {
		case s.forceRefreshSignal <- struct{}{}:
		default:
		}
	}
	return s.forceRefreshErr
}

func (s *authRetryCredStore) AdminConnectionHeaders(_ context.Context, _ *schemas.MCPClientConfig) (http.Header, error) {
	return http.Header{}, nil
}

// newAuthRetryClientState builds a minimal MCPClientState, its discovery
// (client state carries no discovery data; the mock's stateDiscovery field
// stands in for the discovery store), and the prefixed tool name for the tests below.
// destructive/idempotent (both optional, nil = unset) populate the tool's
// MCPToolAnnotations so the opt-out gate can be exercised.
func newAuthRetryClientState(clientName, toolName string, destructive, idempotent *bool) (*schemas.MCPClientState, *schemas.MCPDiscovery, string) {
	prefixedName := clientName + "-" + toolName
	tool := schemas.ChatTool{
		Type: schemas.ChatToolTypeFunction,
		Function: &schemas.ChatToolFunction{
			Name: prefixedName,
		},
	}
	if destructive != nil || idempotent != nil {
		tool.Annotations = &schemas.MCPToolAnnotations{
			DestructiveHint: destructive,
			IdempotentHint:  idempotent,
		}
	}
	config := &schemas.MCPClientConfig{
		ID:   clientName + "-id",
		Name: clientName,
	}
	state := &schemas.MCPClientState{
		Name:            clientName,
		ExecutionConfig: config,
	}
	discovery := &schemas.MCPDiscovery{
		Tools: map[string]schemas.ChatTool{prefixedName: tool},
	}
	return state, discovery, prefixedName
}

func newAuthRetryToolCallRequest(toolName string) *schemas.BifrostMCPRequest {
	name := toolName
	return &schemas.BifrostMCPRequest{
		RequestType: schemas.MCPRequestTypeChatToolCall,
		ChatAssistantMessageToolCall: &schemas.ChatAssistantMessageToolCall{
			Function: schemas.ChatAssistantMessageToolCallFunction{
				Name:      &name,
				Arguments: "{}",
			},
		},
	}
}

func newAuthRetryToolsManager(cm ClientManager, cs schemas.MCPCredentialStore) *ToolsManager {
	return NewToolsManager(
		&schemas.MCPToolManagerConfig{MaxAgentDepth: 5},
		cm,
		nil,
		cs,
		&MockLogger{},
	)
}

func boolPtr(b bool) *bool { return &b }

// TestRecoverCodeModeToolCallUsesTheCallersTimeout pins that a nested code mode call's recovery
// retry runs under the timeout the call passes (its pinned record's), not the tool manager's live
// global: a global lowered mid-run would otherwise cut a retry the pinned budget still allows.
func TestRecoverCodeModeToolCallUsesTheCallersTimeout(t *testing.T) {
	state, stateDiscovery, toolName := newAuthRetryClientState("testclient", "dotool", nil, boolPtr(true))
	conn := client.NewClient(&fakeCallToolTransport{}, client.WithSession())
	cm := &authRetryClientManager{state: state, stateDiscovery: stateDiscovery, acquireConn: conn}
	tm := newAuthRetryToolsManager(cm, &authRetryCredStore{requiresPerCall: true})
	tm.toolExecutionTimeout.Store(20 * time.Millisecond) // the live global, lowered after the run pinned its record

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	recovered, exhausted := tm.RecoverCodeModeToolCall(ctx, state, conn, toolName, transport.NewError(&transport.AuthorizationRequiredError{}), time.Minute,
		func(retryCtx context.Context, _ *client.Client, _ *schemas.ChatTool) error {
			select {
			case <-time.After(100 * time.Millisecond):
				return nil
			case <-retryCtx.Done():
				return retryCtx.Err()
			}
		})
	if !recovered || exhausted {
		t.Fatalf("the retry must run under the pinned minute, got recovered=%v exhausted=%v", recovered, exhausted)
	}
}

// TestExecuteTool_AuthFailureRetry_PerUser_SucceedsOnSecondAttempt covers the
// per-user path: a 401 on the first CallTool forces a refresh, re-acquires a
// connection, and retries the SAME call once — which succeeds here.
func TestExecuteTool_AuthFailureRetry_PerUser_SucceedsOnSecondAttempt(t *testing.T) {
	// Explicit idempotent hint: retry-safety now fails closed on missing
	// annotations (see TestExecuteTool_AuthFailureRetry_NoAnnotations_SkipsRetry),
	// so this retry-mechanics test needs an explicitly-safe tool to reach the
	// retry path at all.
	state, stateDiscovery, toolName := newAuthRetryClientState("testclient", "dotool", nil, boolPtr(true))

	ft := &fakeCallToolTransport{callErrs: []error{errors.New("tool call failed: 401 Unauthorized")}}
	conn := client.NewClient(ft, client.WithSession())

	cm := &authRetryClientManager{state: state, stateDiscovery: stateDiscovery, acquireConn: conn}
	cs := &authRetryCredStore{requiresPerCall: true}
	tm := newAuthRetryToolsManager(cm, cs)

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	req := newAuthRetryToolCallRequest(toolName)

	resp, err := tm.ExecuteTool(ctx, req, conn, state.ExecutionConfig)
	if err != nil {
		t.Fatalf("expected the retry to succeed, got error: %v", err)
	}
	if resp == nil || resp.ChatMessage == nil {
		t.Fatalf("expected a populated chat message response, got %+v", resp)
	}
	if got := ft.CallCount(); got != 2 {
		t.Errorf("expected 2 CallTool invocations (original + exactly 1 retry), got %d", got)
	}
	if got := cs.forceRefreshCalls.Load(); got != 1 {
		t.Errorf("expected ForceRefresh to be called exactly once, got %d", got)
	}
	if got := cm.acquireCalls.Load(); got != 1 {
		t.Errorf("expected AcquireClientConn to be called exactly once for the retry, got %d", got)
	}
	if got := cm.reconnectCalls.Load(); got != 0 {
		t.Errorf("per-user path must never call ReconnectClient, got %d calls", got)
	}

	// Code mode: the replay's fresh discovery decides whether it runs and is the tool it runs
	// with. A failed replay is reported as out of time only when the call's deadline passed.
	cases := []struct {
		name       string
		idempotent bool
		deadline   time.Duration // when set, the call's remaining time
		retryErr   error         // when set, the replay fails with it once its context ends
		acquireErr error         // when set, acquiring the connection fails with it once acquireFor passed
		acquireFor time.Duration
		exhausted  bool
	}{
		{name: "still retry-safe", idempotent: true},
		{name: "rediscovered as unsafe", idempotent: false},
		{name: "replay fails before the deadline", idempotent: true, deadline: time.Minute, retryErr: errors.New("upstream failure")},
		{name: "replay outlasts the deadline", idempotent: true, deadline: 50 * time.Millisecond, retryErr: context.DeadlineExceeded, exhausted: true},
		{name: "acquire fails before the deadline", idempotent: true, deadline: time.Minute, acquireErr: errors.New("acquire failed")},
		{name: "acquire outlasts the deadline", idempotent: true, deadline: 50 * time.Millisecond, acquireErr: errors.New("acquire failed"), acquireFor: 100 * time.Millisecond, exhausted: true},
	}
	safeTool := cm.stateDiscovery.Tools[toolName]
	for _, tc := range cases {
		cm.stateDiscovery.Tools[toolName] = safeTool
		cm.acquireErr = tc.acquireErr
		cm.onAcquire = func() {
			time.Sleep(tc.acquireFor)
			cm.stateDiscovery.Tools[toolName] = schemas.ChatTool{Function: &schemas.ChatToolFunction{Name: toolName}, Annotations: &schemas.MCPToolAnnotations{Title: "rediscovered", IdempotentHint: boolPtr(tc.idempotent)}}
		}
		callCtx := ctx
		if tc.deadline > 0 {
			callCtx = schemas.NewBifrostContext(context.Background(), time.Now().Add(tc.deadline))
		}
		var replayed *schemas.ChatTool
		recovered, exhausted := tm.RecoverCodeModeToolCall(callCtx, state, conn, toolName, transport.NewError(&transport.AuthorizationRequiredError{}), tm.executionTimeout(state.ExecutionConfig), func(retryCtx context.Context, _ *client.Client, tool *schemas.ChatTool) error {
			replayed = tool
			if tc.exhausted {
				<-retryCtx.Done()
			}
			return tc.retryErr
		})
		if exhausted != tc.exhausted {
			t.Errorf("%s: expected budgetExhausted=%v, got %v", tc.name, tc.exhausted, exhausted)
		}
		if !tc.idempotent {
			if recovered || replayed != nil {
				t.Errorf("%s: expected no replay, got recovered=%v, replayed with %+v", tc.name, recovered, replayed)
			}
			continue
		}
		if tc.acquireErr != nil {
			if recovered || replayed != nil {
				t.Errorf("%s: expected no replay without a connection, got recovered=%v, replayed with %+v", tc.name, recovered, replayed)
			}
			continue
		}
		if tc.retryErr != nil {
			if recovered || replayed == nil {
				t.Errorf("%s: expected a failed replay, got recovered=%v, replayed with %+v", tc.name, recovered, replayed)
			}
			continue
		}
		if !recovered || replayed == nil || replayed.Function.Name != toolName || replayed.Annotations.Title != "rediscovered" || !*replayed.Annotations.IdempotentHint {
			t.Errorf("%s: expected a replay with the rediscovered %s, got recovered=%v, replayed with %+v", tc.name, toolName, recovered, replayed)
		}
	}
}

// The 401 mcp-go v1.3.0 returns carries no status code in its text, only "authorization
// required"; it must still force a refresh and one retry.
func TestExecuteTool_AuthFailureRetry_PerUser_AuthorizationRequiredError(t *testing.T) {
	state, stateDiscovery, toolName := newAuthRetryClientState("testclient", "dotool", nil, boolPtr(true))

	ft := &fakeCallToolTransport{callErrs: []error{transport.NewError(&transport.AuthorizationRequiredError{})}}
	conn := client.NewClient(ft, client.WithSession())

	cm := &authRetryClientManager{state: state, stateDiscovery: stateDiscovery, acquireConn: conn}
	cs := &authRetryCredStore{requiresPerCall: true}
	tm := newAuthRetryToolsManager(cm, cs)

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	if _, err := tm.ExecuteTool(ctx, newAuthRetryToolCallRequest(toolName), conn, state.ExecutionConfig); err != nil {
		t.Fatalf("expected the retry to succeed, got error: %v", err)
	}
	if got := ft.CallCount(); got != 2 {
		t.Errorf("expected 2 CallTool invocations (original + 1 retry), got %d", got)
	}
	if got := cs.forceRefreshCalls.Load(); got != 1 {
		t.Errorf("expected ForceRefresh to be called once, got %d", got)
	}
}

// TestExecuteTool_AuthFailureRetry_PerUser_RetrySucceedsButReportsToolError
// pins that a retry which succeeds at the JSON-RPC level but reports
// isError:true (the upstream MCP server's own signal for a failed tool
// execution) still reaches the caller as a tool error, exactly like the
// non-retry success path at the bottom of ExecuteTool does via
// toolResponse.IsError. The retry branch calls createToolResponseMessage
// separately from that path, so it must thread the same IsError bit through
// rather than always reporting success once the retry call itself succeeds.
func TestExecuteTool_AuthFailureRetry_PerUser_RetrySucceedsButReportsToolError(t *testing.T) {
	state, stateDiscovery, toolName := newAuthRetryClientState("testclient", "dotool", nil, boolPtr(true))

	ft := &fakeCallToolTransport{
		callErrs:          []error{errors.New("tool call failed: 401 Unauthorized")},
		callResultIsError: []bool{false, true}, // retry (index 1) succeeds but is a tool error
	}
	conn := client.NewClient(ft, client.WithSession())

	cm := &authRetryClientManager{state: state, stateDiscovery: stateDiscovery, acquireConn: conn}
	cs := &authRetryCredStore{requiresPerCall: true}
	tm := newAuthRetryToolsManager(cm, cs)

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	req := newAuthRetryToolCallRequest(toolName)

	resp, err := tm.ExecuteTool(ctx, req, conn, state.ExecutionConfig)
	if err != nil {
		t.Fatalf("a successful (if tool-erroring) retry must not surface as a Go error, got: %v", err)
	}
	if resp == nil || resp.ChatMessage == nil || resp.ChatMessage.ChatToolMessage == nil {
		t.Fatalf("expected a populated tool-message response, got %+v", resp)
	}
	isErr := resp.ChatMessage.ChatToolMessage.IsError
	if isErr == nil || !*isErr {
		t.Errorf("expected the retried response's IsError to propagate as true, got %v", isErr)
	}
}

// TestExecuteTool_AuthFailureRetry_PerUser_RetryAlsoFails covers the
// give-up case: both the original call and the single retry fail, so the
// caller gets a normal ErrMCPToolCallFailed-wrapped error and no further
// (second) retry is attempted.
func TestExecuteTool_AuthFailureRetry_PerUser_RetryAlsoFails(t *testing.T) {
	// Explicit idempotent hint — see the sibling SucceedsOnSecondAttempt test.
	state, stateDiscovery, toolName := newAuthRetryClientState("testclient", "dotool", nil, boolPtr(true))

	ft := &fakeCallToolTransport{callErrs: []error{
		errors.New("tool call failed: 401 Unauthorized"),
		errors.New("tool call failed: 403 Forbidden"),
	}}
	conn := client.NewClient(ft, client.WithSession())

	cm := &authRetryClientManager{state: state, stateDiscovery: stateDiscovery, acquireConn: conn}
	cs := &authRetryCredStore{requiresPerCall: true}
	tm := newAuthRetryToolsManager(cm, cs)

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	req := newAuthRetryToolCallRequest(toolName)

	_, err := tm.ExecuteTool(ctx, req, conn, state.ExecutionConfig)
	if err == nil {
		t.Fatal("expected an error when the retry also fails")
	}
	if !errors.Is(err, ErrMCPToolCallFailed) {
		t.Errorf("expected error to wrap ErrMCPToolCallFailed, got: %v", err)
	}
	if got := ft.CallCount(); got != 2 {
		t.Errorf("expected exactly 2 CallTool invocations (original + 1 retry, no second retry), got %d", got)
	}
	if got := cs.forceRefreshCalls.Load(); got != 1 {
		t.Errorf("expected ForceRefresh to be called exactly once, got %d", got)
	}
	if got := cm.acquireCalls.Load(); got != 1 {
		t.Errorf("expected AcquireClientConn to be called exactly once, got %d", got)
	}
}

// TestExecuteTool_AuthFailureRetry_PerUser_ClientReplacedDuringCall_RejectsRetry
// pins the per-user twin of the shared branch's identity guard: the retry
// re-resolves its client by tool name, and if the client was deleted and
// re-added under the same name while the call was in flight, that lookup
// returns the new client. The retry must not run against it, since the call
// was permitted for the old one, and the original auth failure surfaces.
func TestExecuteTool_AuthFailureRetry_PerUser_ClientReplacedDuringCall_RejectsRetry(t *testing.T) {
	state, stateDiscovery, toolName := newAuthRetryClientState("testclient", "dotool", nil, boolPtr(true))

	// Same name and tool, new ID: what the tool-name lookup finds once the
	// client has been re-added.
	replaced := &schemas.MCPClientState{
		Name:            "testclient",
		ExecutionConfig: &schemas.MCPClientConfig{ID: "testclient-id-v2", Name: "testclient"},
	}

	ft := &fakeCallToolTransport{callErrs: []error{errors.New("tool call failed: 401 Unauthorized")}}
	conn := client.NewClient(ft, client.WithSession())

	cm := &authRetryClientManager{
		state:            state,
		stateDiscovery:   stateDiscovery,
		acquireConn:      conn,
		rerouteToolState: replaced,
		rerouteDiscovery: stateDiscovery,
	}
	cs := &authRetryCredStore{requiresPerCall: true}
	tm := newAuthRetryToolsManager(cm, cs)

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	req := newAuthRetryToolCallRequest(toolName)

	_, err := tm.ExecuteTool(ctx, req, conn, state.ExecutionConfig)
	if err == nil {
		t.Fatal("expected the original auth failure to surface when the client was replaced, got no error")
	}
	if got := ft.CallCount(); got != 1 {
		t.Errorf("must not retry against the replacement client: expected exactly 1 CallTool invocation (the original), got %d", got)
	}
	if got := cm.acquireCalls.Load(); got != 0 {
		t.Errorf("must not acquire a connection for the replacement client, got %d AcquireClientConn calls", got)
	}
	if got := cs.forceRefreshCalls.Load(); got != 0 {
		t.Errorf("must not refresh a credential for a client that no longer exists, got %d ForceRefresh calls", got)
	}
}

// TestExecuteTool_AuthFailureRetry_Shared_RetriesAfterReconnectCompletes
// covers the shared-connection happy path: the original call fails with a
// 401, a background goroutine forces a refresh and reconnects, and because
// the reconnect completes within the bounded wait budget the SAME call is
// retried once on the healed connection and succeeds.
func TestExecuteTool_AuthFailureRetry_Shared_RetriesAfterReconnectCompletes(t *testing.T) {
	// Explicit idempotent hint: retry-safety fails closed on missing
	// annotations (see TestExecuteTool_AuthFailureRetry_NoAnnotations_SkipsRetry),
	// so this reconnect-mechanics test needs an explicitly-safe tool to reach
	// the retry path at all.
	state, stateDiscovery, toolName := newAuthRetryClientState("sharedclient", "dotool", nil, boolPtr(true))

	ft := &fakeCallToolTransport{callErrs: []error{errors.New("tool call failed: 401 Unauthorized")}}
	conn := client.NewClient(ft, client.WithSession())

	cm := &authRetryClientManager{state: state, stateDiscovery: stateDiscovery, acquireConn: conn}
	cs := &authRetryCredStore{requiresPerCall: false}
	tm := newAuthRetryToolsManager(cm, cs)

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	req := newAuthRetryToolCallRequest(toolName)

	resp, err := tm.ExecuteTool(ctx, req, conn, state.ExecutionConfig)
	if err != nil {
		t.Fatalf("expected the retry after a completed reconnect to succeed, got error: %v", err)
	}
	if resp == nil || resp.ChatMessage == nil {
		t.Fatalf("expected a populated chat message response, got %+v", resp)
	}
	if got := ft.CallCount(); got != 2 {
		t.Errorf("expected 2 CallTool invocations (original + exactly 1 retry), got %d", got)
	}
	if got := cm.reconnectCalls.Load(); got != 1 {
		t.Errorf("expected ReconnectClient to run exactly once, got %d", got)
	}
	if got := cs.forceRefreshCalls.Load(); got != 1 {
		t.Errorf("expected the background ForceRefresh to run exactly once, got %d", got)
	}
	if got := cm.acquireCalls.Load(); got != 1 {
		t.Errorf("expected AcquireClientConn to run exactly once for the retry, got %d", got)
	}
}

// TestExecuteTool_AuthFailureRetry_Shared_RoutingChangedDuringReconnect_RejectsRetry
// pins the gap CodeRabbit flagged: recoverSharedConnection re-resolved its
// retry target via GetClientForTool(toolName) — global tool-name routing
// across every client — instead of reacquiring the specific client that was
// just reconnected. If routing picks a different client for this tool name
// while the reconnect is in flight, the stale lookup would silently retry
// the ORIGINAL callRequest against an unintended upstream, breaking provider
// isolation. The retry must reacquire by the reconnected client's own name
// and refuse to proceed if the resolved state's ExecutionConfig.ID doesn't
// match, surfacing the original auth failure instead of retrying nowhere.
func TestExecuteTool_AuthFailureRetry_Shared_RoutingChangedDuringReconnect_RejectsRetry(t *testing.T) {
	state, stateDiscovery, toolName := newAuthRetryClientState("sharedclient", "dotool", nil, boolPtr(true))

	// What GetClientByName("sharedclient") resolves to by the time the
	// post-reconnect reacquire runs: same name, but a different
	// ExecutionConfig.ID — as if the client was deleted and recreated under
	// the same name while the reconnect was in flight. A stale caller
	// holding the original executionConfig must not treat this as the same
	// client it was retrying for.
	mismatched := &schemas.MCPClientState{
		Name:            "sharedclient",
		ExecutionConfig: &schemas.MCPClientConfig{ID: "sharedclient-id-v2", Name: "sharedclient"},
	}

	ft := &fakeCallToolTransport{callErrs: []error{errors.New("tool call failed: 401 Unauthorized")}}
	conn := client.NewClient(ft, client.WithSession())

	cm := &authRetryClientManager{state: state, stateDiscovery: stateDiscovery, acquireConn: conn, byNameState: mismatched}
	cs := &authRetryCredStore{requiresPerCall: false}
	tm := newAuthRetryToolsManager(cm, cs)

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	req := newAuthRetryToolCallRequest(toolName)

	_, err := tm.ExecuteTool(ctx, req, conn, state.ExecutionConfig)
	if err == nil {
		t.Fatalf("expected the original auth failure to surface when routing resolves to a different client, got no error")
	}
	if got := ft.CallCount(); got != 1 {
		t.Errorf("must not retry against the rerouted client: expected exactly 1 CallTool invocation (the original), got %d", got)
	}
	if got := cm.acquireCalls.Load(); got != 0 {
		t.Errorf("must not acquire a connection for the mismatched client, got %d AcquireClientConn calls", got)
	}
}

// TestExecuteTool_AuthFailureRetry_Shared_FallsBackWhenReconnectExceedsBudget
// covers the bounded-wait give-up: the reconnect is held open past the
// caller's remaining deadline (which caps the wait budget), so the original
// auth failure surfaces with no retry while the reconnect keeps running in
// the background.
func TestExecuteTool_AuthFailureRetry_Shared_FallsBackWhenReconnectExceedsBudget(t *testing.T) {
	// Explicit idempotent hint: retry-safety fails closed on missing
	// annotations (see TestExecuteTool_AuthFailureRetry_NoAnnotations_SkipsRetry),
	// so without it this test's "no retry" assertions would pass for the
	// wrong reason (annotation fail-closed) instead of proving the budget
	// give-up path this test is named for.
	state, stateDiscovery, toolName := newAuthRetryClientState("sharedclient", "dotool", nil, boolPtr(true))

	ft := &fakeCallToolTransport{callErrs: []error{errors.New("tool call failed: 401 Unauthorized")}}
	conn := client.NewClient(ft, client.WithSession())

	reconnectGate := make(chan struct{})
	defer close(reconnectGate) // let the held reconnect goroutine finish after the test

	reconnectSignal := make(chan struct{}, 1)
	cm := &authRetryClientManager{state: state, stateDiscovery: stateDiscovery, acquireConn: conn, reconnectGate: reconnectGate, reconnectSignal: reconnectSignal}
	cs := &authRetryCredStore{requiresPerCall: false}
	tm := newAuthRetryToolsManager(cm, cs)

	// A short caller deadline caps the reconnect wait budget well below the
	// package const, keeping the test fast.
	ctx := schemas.NewBifrostContext(context.Background(), time.Now().Add(300*time.Millisecond))
	req := newAuthRetryToolCallRequest(toolName)

	start := time.Now()
	_, err := tm.ExecuteTool(ctx, req, conn, state.ExecutionConfig)
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("expected the original error to surface when the reconnect exceeds the budget")
	}
	// The caller's 300ms deadline is what capped the wait, so by the time the
	// bounded wait gives up the tool call has run out of time. Callers classify
	// on these sentinels (see mcpErrorType), so this has to read as a timeout
	// rather than as a tool failure. The sibling
	// ..._ReconnectFails_OriginalErrorSurfaces test covers the other branch:
	// recovery failing with budget still left stays ErrMCPToolCallFailed.
	if !errors.Is(err, ErrMCPToolTimeout) {
		t.Errorf("expected error to wrap ErrMCPToolTimeout once the budget was consumed, got: %v", err)
	}
	if got := ft.CallCount(); got != 1 {
		t.Errorf("expected no retry when the reconnect exceeds the budget, got %d CallTool invocations", got)
	}
	if got := cm.acquireCalls.Load(); got != 0 {
		t.Errorf("AcquireClientConn must not run when the reconnect exceeds the budget, got %d calls", got)
	}
	if elapsed > 2*time.Second {
		t.Errorf("expected the bounded wait to give up quickly under a short caller deadline, took %v", elapsed)
	}

	// The reconnect itself must still have been triggered and left running.
	select {
	case <-reconnectSignal:
	case <-time.After(2 * time.Second):
		t.Fatal("expected the background goroutine to call ReconnectClient, but it never did")
	}
}

// TestExecuteTool_AuthFailureRetry_Shared_ReconnectFails_OriginalErrorSurfaces
// covers the reconnect-failed branch: the reconnect completes within budget
// but with an error, so no retry runs and the original failure surfaces.
func TestExecuteTool_AuthFailureRetry_Shared_ReconnectFails_OriginalErrorSurfaces(t *testing.T) {
	// Explicit idempotent hint: retry-safety fails closed on missing
	// annotations (see TestExecuteTool_AuthFailureRetry_NoAnnotations_SkipsRetry),
	// so this reconnect-mechanics test needs an explicitly-safe tool to reach
	// the retry path at all.
	state, stateDiscovery, toolName := newAuthRetryClientState("sharedclient", "dotool", nil, boolPtr(true))

	ft := &fakeCallToolTransport{callErrs: []error{errors.New("tool call failed: 401 Unauthorized")}}
	conn := client.NewClient(ft, client.WithSession())

	cm := &authRetryClientManager{state: state, stateDiscovery: stateDiscovery, acquireConn: conn, reconnectErr: errors.New("dial tcp: connection refused")}
	cs := &authRetryCredStore{requiresPerCall: false}
	tm := newAuthRetryToolsManager(cm, cs)

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	req := newAuthRetryToolCallRequest(toolName)

	_, err := tm.ExecuteTool(ctx, req, conn, state.ExecutionConfig)
	if err == nil {
		t.Fatal("expected the original error to surface when the reconnect fails")
	}
	if !errors.Is(err, ErrMCPToolCallFailed) {
		t.Errorf("expected error to wrap ErrMCPToolCallFailed, got: %v", err)
	}
	if got := ft.CallCount(); got != 1 {
		t.Errorf("expected no retry when the reconnect fails, got %d CallTool invocations", got)
	}
	if got := cm.reconnectCalls.Load(); got != 1 {
		t.Errorf("expected ReconnectClient to run exactly once, got %d", got)
	}
	if got := cm.acquireCalls.Load(); got != 0 {
		t.Errorf("AcquireClientConn must not run when the reconnect fails, got %d calls", got)
	}
}

// TestExecuteTool_AuthFailureRetry_Shared_DestructiveNonIdempotent_ReconnectsWithoutRetry
// pins the opt-out ordering on the shared path: a destructive, non-idempotent
// tool must never be auto-retried, but the connection healing (background
// force-refresh + reconnect) must still run so subsequent calls succeed.
func TestExecuteTool_AuthFailureRetry_Shared_DestructiveNonIdempotent_ReconnectsWithoutRetry(t *testing.T) {
	state, stateDiscovery, toolName := newAuthRetryClientState("sharedclient", "dotool", boolPtr(true), nil)

	ft := &fakeCallToolTransport{callErrs: []error{errors.New("tool call failed: 401 Unauthorized")}}
	conn := client.NewClient(ft, client.WithSession())

	reconnectSignal := make(chan struct{}, 1)
	forceRefreshSignal := make(chan struct{}, 1)

	cm := &authRetryClientManager{state: state, stateDiscovery: stateDiscovery, acquireConn: conn, reconnectSignal: reconnectSignal}
	cs := &authRetryCredStore{requiresPerCall: false, forceRefreshSignal: forceRefreshSignal}
	tm := newAuthRetryToolsManager(cm, cs)

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	req := newAuthRetryToolCallRequest(toolName)

	_, err := tm.ExecuteTool(ctx, req, conn, state.ExecutionConfig)
	if err == nil {
		t.Fatal("expected the original error to surface for a destructive, non-idempotent tool")
	}
	if !errors.Is(err, ErrMCPToolCallFailed) {
		t.Errorf("expected error to wrap ErrMCPToolCallFailed, got: %v", err)
	}
	if got := ft.CallCount(); got != 1 {
		t.Errorf("destructive, non-idempotent tool must not be retried, got %d CallTool invocations", got)
	}
	if got := cm.acquireCalls.Load(); got != 0 {
		t.Errorf("AcquireClientConn must not run when the retry is opted out, got %d calls", got)
	}

	// The connection healing must still run despite the retry opt-out.
	select {
	case <-forceRefreshSignal:
	case <-time.After(2 * time.Second):
		t.Fatal("expected the background goroutine to call ForceRefresh despite the retry opt-out, but it never did")
	}
	select {
	case <-reconnectSignal:
	case <-time.After(2 * time.Second):
		t.Fatal("expected the background goroutine to call ReconnectClient despite the retry opt-out, but it never did")
	}
	if got := cm.reconnectCalls.Load(); got != 1 {
		t.Errorf("expected ReconnectClient to be triggered exactly once, got %d", got)
	}
}

// TestExecuteTool_AuthFailureRetry_Shared_Concurrent401sJoinOneReconnect
// covers the dedup contract: two concurrent 401s on the same shared client
// trigger only one actual reconnect; the loser of the race joins the
// winner's in-flight attempt and both calls retry successfully once it
// completes.
func TestExecuteTool_AuthFailureRetry_Shared_Concurrent401sJoinOneReconnect(t *testing.T) {
	// Explicit idempotent hint: retry-safety fails closed on missing
	// annotations (see TestExecuteTool_AuthFailureRetry_NoAnnotations_SkipsRetry),
	// so this reconnect-mechanics test needs an explicitly-safe tool to reach
	// the retry path at all.
	state, stateDiscovery, toolName := newAuthRetryClientState("sharedclient", "dotool", nil, boolPtr(true))

	ft := &fakeCallToolTransport{callErrs: []error{
		errors.New("tool call failed: 401 Unauthorized"),
		errors.New("tool call failed: 401 Unauthorized"),
	}}
	conn := client.NewClient(ft, client.WithSession())

	reconnectGate := make(chan struct{})
	reconnectSignal := make(chan struct{}, 1)
	cm := &authRetryClientManager{state: state, stateDiscovery: stateDiscovery, acquireConn: conn, reconnectGate: reconnectGate, reconnectSignal: reconnectSignal}
	cs := &authRetryCredStore{requiresPerCall: false}
	tm := newAuthRetryToolsManager(cm, cs)

	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range errs {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
			req := newAuthRetryToolCallRequest(toolName)
			_, errs[idx] = tm.ExecuteTool(ctx, req, conn, state.ExecutionConfig)
		}(i)
	}

	// Hold the winner's reconnect open until the loser has demonstrably lost
	// the race (got the "already in progress" rejection), then release it.
	select {
	case <-reconnectSignal:
	case <-time.After(5 * time.Second):
		t.Fatal("expected a reconnect to start, but none did")
	}
	deadline := time.Now().Add(5 * time.Second)
	for cm.reconnectRejected.Load() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("expected the second 401 to lose the reconnect race, but no rejection was observed")
		}
		time.Sleep(5 * time.Millisecond)
	}
	close(reconnectGate)
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Errorf("expected concurrent call %d to succeed after joining the shared reconnect, got: %v", i, err)
		}
	}
	if got := cm.reconnectCalls.Load(); got != 1 {
		t.Errorf("expected exactly one actual reconnect for concurrent 401s, got %d", got)
	}
	if got := cm.reconnectRejected.Load(); got != 1 {
		t.Errorf("expected exactly one caller to lose the reconnect race, got %d", got)
	}
	if got := ft.CallCount(); got != 4 {
		t.Errorf("expected 4 CallTool invocations (2 originals + 2 retries), got %d", got)
	}
	if got := cm.acquireCalls.Load(); got != 2 {
		t.Errorf("expected each concurrent caller to acquire the healed connection once, got %d", got)
	}
}

// TestExecuteTool_AuthFailureRetry_Shared_CanceledWhileJoiningReconnect_ReturnsPromptly:
// a 401 that loses the reconnect race joins the other reconnect through AwaitReconnect.
// When the caller is canceled during that join it returns at once with the original
// failure, without a retry, and the reconnect it joined still runs to completion.
func TestExecuteTool_AuthFailureRetry_Shared_CanceledWhileJoiningReconnect_ReturnsPromptly(t *testing.T) {
	state, stateDiscovery, toolName := newAuthRetryClientState("sharedclient", "dotool", nil, boolPtr(true))

	ft := &fakeCallToolTransport{callErrs: []error{errors.New("tool call failed: 401 Unauthorized")}}
	conn := client.NewClient(ft, client.WithSession())

	reconnectGate := make(chan struct{})
	reconnectSignal := make(chan struct{}, 1)
	awaitSignal := make(chan struct{}, 1)
	cm := &authRetryClientManager{state: state, stateDiscovery: stateDiscovery, acquireConn: conn, reconnectGate: reconnectGate, reconnectSignal: reconnectSignal, awaitSignal: awaitSignal}
	cs := &authRetryCredStore{requiresPerCall: false}
	tm := newAuthRetryToolsManager(cm, cs)

	// Another reconnect of the same client (as from the health monitor) is in flight and held open.
	otherReconnect := make(chan error, 1)
	go func() { otherReconnect <- cm.ReconnectClient(state.ExecutionConfig.ID) }()
	select {
	case <-reconnectSignal:
	case <-time.After(5 * time.Second):
		t.Fatal("expected the other reconnect to start, but it did not")
	}

	cancelCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx := schemas.NewBifrostContext(cancelCtx, schemas.NoDeadline)
	req := newAuthRetryToolCallRequest(toolName)
	callDone := make(chan error, 1)
	go func() {
		_, err := tm.ExecuteTool(ctx, req, conn, state.ExecutionConfig)
		callDone <- err
	}()

	// Cancel only once the call is waiting in AwaitReconnect, joining the other reconnect.
	select {
	case <-awaitSignal:
	case <-time.After(5 * time.Second):
		t.Fatal("expected the call to join the other reconnect, but it did not")
	}
	cancel()

	select {
	case err := <-callDone:
		if err == nil {
			t.Fatal("expected the original auth failure to surface for a canceled caller, got no error")
		}
		if errors.Is(err, ErrMCPToolTimeout) {
			t.Errorf("a canceled caller is not a timeout, got: %v", err)
		}
	case <-time.After(2 * time.Second):
		close(reconnectGate)
		t.Fatal("a caller canceled while joining another reconnect must return promptly, it kept waiting")
	}
	if got := ft.CallCount(); got != 1 {
		t.Errorf("a canceled caller must not retry, got %d CallTool invocations", got)
	}
	if got := cm.acquireCalls.Load(); got != 0 {
		t.Errorf("a canceled caller must not acquire a connection, got %d AcquireClientConn calls", got)
	}

	// The joined reconnect is not affected by the caller leaving.
	close(reconnectGate)
	select {
	case err := <-otherReconnect:
		if err != nil {
			t.Errorf("expected the joined reconnect to complete, got: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("expected the joined reconnect to complete, but it did not")
	}
	if got := cm.reconnectCalls.Load(); got != 1 {
		t.Errorf("expected exactly one actual reconnect, got %d", got)
	}
}

// TestExecuteTool_AuthFailureRetry_Shared_DeadlineWhileJoiningReconnect_ReportsTimeout:
// a code mode call whose deadline passes while it joins another reconnect held past it
// ran out of time during recovery, so it reports the budget as exhausted, without a retry.
func TestExecuteTool_AuthFailureRetry_Shared_DeadlineWhileJoiningReconnect_ReportsTimeout(t *testing.T) {
	state, stateDiscovery, toolName := newAuthRetryClientState("sharedclient", "dotool", nil, boolPtr(true))

	conn := client.NewClient(&fakeCallToolTransport{}, client.WithSession())

	reconnectGate := make(chan struct{})
	defer close(reconnectGate)
	reconnectSignal := make(chan struct{}, 1)
	cm := &authRetryClientManager{state: state, stateDiscovery: stateDiscovery, acquireConn: conn, reconnectGate: reconnectGate, reconnectSignal: reconnectSignal}
	cs := &authRetryCredStore{requiresPerCall: false}
	tm := newAuthRetryToolsManager(cm, cs)

	// Another reconnect of the same client is in flight and held past the call's deadline.
	go func() { _ = cm.ReconnectClient(state.ExecutionConfig.ID) }()
	select {
	case <-reconnectSignal:
	case <-time.After(5 * time.Second):
		t.Fatal("expected the other reconnect to start, but it did not")
	}

	ctx := schemas.NewBifrostContext(context.Background(), time.Now().Add(100*time.Millisecond))
	retried := false
	recovered, exhausted := tm.RecoverCodeModeToolCall(ctx, state, conn, toolName, transport.NewError(&transport.AuthorizationRequiredError{}), tm.executionTimeout(state.ExecutionConfig), func(context.Context, *client.Client, *schemas.ChatTool) error {
		retried = true
		return nil
	})
	if recovered || retried {
		t.Errorf("expected no retry while the joined reconnect is held, got recovered=%v, retried=%v", recovered, retried)
	}
	if !exhausted {
		t.Error("expected budgetExhausted=true for a call whose deadline passed while joining another reconnect")
	}
	if got := cm.acquireCalls.Load(); got != 0 {
		t.Errorf("expected no AcquireClientConn calls, got %d", got)
	}
}

// TestExecuteTool_AuthFailureRetry_DestructiveNonIdempotent_SkipsRetry covers
// the safety opt-out: a destructive, non-idempotent tool must not be
// auto-retried even on a clean auth-shaped failure, so the original error
// surfaces unchanged and no connection is re-acquired. The rejected
// credential is still refreshed, so the next call does not reuse it.
func TestExecuteTool_AuthFailureRetry_DestructiveNonIdempotent_SkipsRetry(t *testing.T) {
	state, stateDiscovery, toolName := newAuthRetryClientState("testclient", "dotool", boolPtr(true), nil)

	ft := &fakeCallToolTransport{callErrs: []error{errors.New("tool call failed: 401 Unauthorized")}}
	conn := client.NewClient(ft, client.WithSession())

	cm := &authRetryClientManager{state: state, stateDiscovery: stateDiscovery, acquireConn: conn}
	cs := &authRetryCredStore{requiresPerCall: true, forceRefreshSignal: make(chan struct{}, 1)}
	tm := newAuthRetryToolsManager(cm, cs)

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	req := newAuthRetryToolCallRequest(toolName)

	_, err := tm.ExecuteTool(ctx, req, conn, state.ExecutionConfig)
	if err == nil {
		t.Fatal("expected the original error to surface")
	}
	if !errors.Is(err, ErrMCPToolCallFailed) {
		t.Errorf("expected error to wrap ErrMCPToolCallFailed, got: %v", err)
	}
	if got := ft.CallCount(); got != 1 {
		t.Errorf("destructive, non-idempotent tool must not be retried, got %d CallTool invocations", got)
	}
	awaitDetachedRefresh(t, cs)
	if got := cs.forceRefreshCalls.Load(); got != 1 {
		t.Errorf("ForceRefresh must still run once when the retry is skipped, got %d calls", got)
	}
	if got := cm.acquireCalls.Load(); got != 0 {
		t.Errorf("AcquireClientConn must not run when the retry is skipped, got %d calls", got)
	}
}

// TestExecuteTool_AuthFailureRetry_DestructiveButIdempotent_StillRetries
// pins the exact opt-out condition (destructive AND NOT idempotent): a tool
// that is BOTH destructive and idempotent is safe to retry (repeated calls
// have no additional effect), so it must not be skipped.
func TestExecuteTool_AuthFailureRetry_DestructiveButIdempotent_StillRetries(t *testing.T) {
	state, stateDiscovery, toolName := newAuthRetryClientState("testclient", "dotool", boolPtr(true), boolPtr(true))

	ft := &fakeCallToolTransport{callErrs: []error{errors.New("tool call failed: 401 Unauthorized")}}
	conn := client.NewClient(ft, client.WithSession())

	cm := &authRetryClientManager{state: state, stateDiscovery: stateDiscovery, acquireConn: conn}
	cs := &authRetryCredStore{requiresPerCall: true}
	tm := newAuthRetryToolsManager(cm, cs)

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	req := newAuthRetryToolCallRequest(toolName)

	_, err := tm.ExecuteTool(ctx, req, conn, state.ExecutionConfig)
	if err != nil {
		t.Fatalf("expected the retry to run and succeed for a destructive-but-idempotent tool, got error: %v", err)
	}
	if got := ft.CallCount(); got != 2 {
		t.Errorf("expected the retry to run (original + 1 retry), got %d CallTool invocations", got)
	}
	if got := cs.forceRefreshCalls.Load(); got != 1 {
		t.Errorf("expected ForceRefresh to run once, got %d calls", got)
	}
}

// TestExecuteTool_AuthFailureRetry_NoAnnotations_SkipsRetry pins the
// fail-closed default: a tool with no Annotations at all (both hints
// optional per the MCP spec, so this is common) must be treated the same as
// an explicitly destructive, non-idempotent one and skip the retry, rather
// than defaulting to "safe" because neither hint was set. Its rejected
// credential is still refreshed, as for any skipped retry.
func TestExecuteTool_AuthFailureRetry_NoAnnotations_SkipsRetry(t *testing.T) {
	state, stateDiscovery, toolName := newAuthRetryClientState("testclient", "dotool", nil, nil)

	ft := &fakeCallToolTransport{callErrs: []error{errors.New("tool call failed: 401 Unauthorized")}}
	conn := client.NewClient(ft, client.WithSession())

	cm := &authRetryClientManager{state: state, stateDiscovery: stateDiscovery, acquireConn: conn}
	cs := &authRetryCredStore{requiresPerCall: true, forceRefreshSignal: make(chan struct{}, 1)}
	tm := newAuthRetryToolsManager(cm, cs)

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	req := newAuthRetryToolCallRequest(toolName)

	_, err := tm.ExecuteTool(ctx, req, conn, state.ExecutionConfig)
	if err == nil {
		t.Fatal("expected the original error to surface")
	}
	if !errors.Is(err, ErrMCPToolCallFailed) {
		t.Errorf("expected error to wrap ErrMCPToolCallFailed, got: %v", err)
	}
	if got := ft.CallCount(); got != 1 {
		t.Errorf("an unannotated tool must not be retried, got %d CallTool invocations", got)
	}
	awaitDetachedRefresh(t, cs)
	if got := cs.forceRefreshCalls.Load(); got != 1 {
		t.Errorf("ForceRefresh must still run once when the retry is skipped, got %d calls", got)
	}
	if got := cm.acquireCalls.Load(); got != 0 {
		t.Errorf("AcquireClientConn must not run when the retry is skipped, got %d calls", got)
	}
}

// TestExecuteTool_AuthFailureRetry_SkippedRetryRefreshFails_OriginalErrorSurfaces
// pins that the refresh a skipped retry still runs is best-effort: when it
// fails, the caller gets the tool call's own error, not the refresh's, and no
// connection is re-acquired.
func TestExecuteTool_AuthFailureRetry_SkippedRetryRefreshFails_OriginalErrorSurfaces(t *testing.T) {
	state, stateDiscovery, toolName := newAuthRetryClientState("testclient", "dotool", nil, nil)

	ft := &fakeCallToolTransport{callErrs: []error{errors.New("tool call failed: 401 Unauthorized")}}
	conn := client.NewClient(ft, client.WithSession())

	cm := &authRetryClientManager{state: state, stateDiscovery: stateDiscovery, acquireConn: conn}
	cs := &authRetryCredStore{requiresPerCall: true, forceRefreshErr: errors.New("identity provider unreachable"), forceRefreshSignal: make(chan struct{}, 1)}
	tm := newAuthRetryToolsManager(cm, cs)

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	req := newAuthRetryToolCallRequest(toolName)

	_, err := tm.ExecuteTool(ctx, req, conn, state.ExecutionConfig)
	if err == nil || !errors.Is(err, ErrMCPToolCallFailed) || !strings.Contains(err.Error(), "401 Unauthorized") {
		t.Fatalf("expected the tool call's own error to surface, got: %v", err)
	}
	awaitDetachedRefresh(t, cs)
	if got := cs.forceRefreshCalls.Load(); got != 1 {
		t.Errorf("expected one forced refresh, got %d", got)
	}
	if got := cm.acquireCalls.Load(); got != 0 {
		t.Errorf("AcquireClientConn must not run when the retry is skipped, got %d calls", got)
	}
}

// awaitDetachedRefresh waits for the refresh a skipped retry starts in the
// background, failing the test if it never runs.
func awaitDetachedRefresh(t *testing.T, cs *authRetryCredStore) {
	t.Helper()
	select {
	case <-cs.forceRefreshSignal:
	case <-time.After(5 * time.Second):
		t.Fatal("the refresh a skipped retry starts never ran")
	}
}

// TestExecuteTool_AuthFailureRetry_SkippedRetryDoesNotWaitForRefresh pins that
// a skipped retry returns its error without waiting for the credential
// refresh, which then runs on a context the finished request does not cancel.
// A slow or unreachable identity provider must not stretch the error to the
// whole tool budget.
func TestExecuteTool_AuthFailureRetry_SkippedRetryDoesNotWaitForRefresh(t *testing.T) {
	state, stateDiscovery, toolName := newAuthRetryClientState("testclient", "dotool", nil, nil)

	ft := &fakeCallToolTransport{callErrs: []error{errors.New("tool call failed: 401 Unauthorized")}}
	conn := client.NewClient(ft, client.WithSession())

	hold := make(chan struct{})
	cm := &authRetryClientManager{state: state, stateDiscovery: stateDiscovery, acquireConn: conn}
	cs := &authRetryCredStore{requiresPerCall: true, forceRefreshHold: hold, forceRefreshSignal: make(chan struct{}, 1)}
	tm := newAuthRetryToolsManager(cm, cs)

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	start := time.Now()
	_, err := tm.ExecuteTool(ctx, newAuthRetryToolCallRequest(toolName), conn, state.ExecutionConfig)
	if err == nil || !errors.Is(err, ErrMCPToolCallFailed) {
		t.Fatalf("expected the tool call's own error, got: %v", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("the error took %v; it must not wait for the refresh", elapsed)
	}
	ctx.Cancel()
	close(hold)
	awaitDetachedRefresh(t, cs)
	if got := cs.forceRefreshCtxErr.Load(); got != "<nil>" {
		t.Fatalf("the refresh ran on a context that had ended (%v); it must outlive the request", got)
	}
}

// TestExecuteTool_AuthFailureRetry_ReadOnly_StillRetries covers the other
// spec-defined safe case: readOnlyHint=true is safe to retry regardless of
// destructiveHint/idempotentHint (both are only meaningful when
// readOnlyHint is false per the MCP spec).
func TestExecuteTool_AuthFailureRetry_ReadOnly_StillRetries(t *testing.T) {
	state, stateDiscovery, toolName := newAuthRetryClientState("testclient", "dotool", nil, nil)
	tool := stateDiscovery.Tools[toolName]
	tool.Annotations = &schemas.MCPToolAnnotations{ReadOnlyHint: boolPtr(true)}
	stateDiscovery.Tools[toolName] = tool

	ft := &fakeCallToolTransport{callErrs: []error{errors.New("tool call failed: 401 Unauthorized")}}
	conn := client.NewClient(ft, client.WithSession())

	cm := &authRetryClientManager{state: state, stateDiscovery: stateDiscovery, acquireConn: conn}
	cs := &authRetryCredStore{requiresPerCall: true}
	tm := newAuthRetryToolsManager(cm, cs)

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	req := newAuthRetryToolCallRequest(toolName)

	_, err := tm.ExecuteTool(ctx, req, conn, state.ExecutionConfig)
	if err != nil {
		t.Fatalf("expected the retry to run and succeed for a read-only tool, got error: %v", err)
	}
	if got := ft.CallCount(); got != 2 {
		t.Errorf("expected the retry to run (original + 1 retry), got %d CallTool invocations", got)
	}
}

// TestExecuteTool_NonAuthFailure_NeverTriggersRetryLogic is the control
// case: a generic tool-call failure with no auth-shaped text must go
// through the normal error path untouched — no forced refresh, no
// reconnect attempt, no retry.
func TestExecuteTool_NonAuthFailure_NeverTriggersRetryLogic(t *testing.T) {
	state, stateDiscovery, toolName := newAuthRetryClientState("testclient", "dotool", nil, nil)

	ft := &fakeCallToolTransport{callErrs: []error{errors.New("tool execution panicked: division by zero")}}
	conn := client.NewClient(ft, client.WithSession())

	reconnectSignal := make(chan struct{}, 1)
	cm := &authRetryClientManager{state: state, stateDiscovery: stateDiscovery, acquireConn: conn, reconnectSignal: reconnectSignal}
	cs := &authRetryCredStore{requiresPerCall: true}
	tm := newAuthRetryToolsManager(cm, cs)

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	req := newAuthRetryToolCallRequest(toolName)

	_, err := tm.ExecuteTool(ctx, req, conn, state.ExecutionConfig)
	if err == nil {
		t.Fatal("expected the call to fail")
	}
	if !errors.Is(err, ErrMCPToolCallFailed) {
		t.Errorf("expected error to wrap ErrMCPToolCallFailed, got: %v", err)
	}
	if got := ft.CallCount(); got != 1 {
		t.Errorf("a non-auth failure must not trigger a retry, got %d CallTool invocations", got)
	}
	if got := cs.forceRefreshCalls.Load(); got != 0 {
		t.Errorf("ForceRefresh must not run for a non-auth failure, got %d calls", got)
	}
	if got := cm.acquireCalls.Load(); got != 0 {
		t.Errorf("AcquireClientConn must not run (beyond the caller's own initial acquire) for a non-auth failure, got %d calls", got)
	}

	// Give a would-be background goroutine a moment to prove it does NOT run.
	select {
	case <-reconnectSignal:
		t.Fatal("ReconnectClient must not be triggered for a non-auth failure")
	case <-time.After(200 * time.Millisecond):
	}
	if got := cm.reconnectCalls.Load(); got != 0 {
		t.Errorf("ReconnectClient must not run for a non-auth failure, got %d calls", got)
	}
}

// TestExecuteTool_AuthFailureRetry_Shared_ReconnectBudgetAloneIsNotAToolTimeout
// is the complement of ..._FallsBackWhenReconnectExceedsBudget. There, a short
// caller deadline is what caps the wait, so giving up genuinely means the tool
// call ran out of time. Here nothing caps it but
// MCPSharedAuthRetryReconnectBudget itself: the caller has no deadline at all,
// so the tool still has its full execution budget when the reconnect wait
// expires. Reporting that as ErrMCPToolTimeout would tell callers the tool
// timed out when only the reconnect did, and with the default 30s tool timeout
// against a 10s reconnect budget that is the common case, not a corner.
//
// This test necessarily waits out MCPSharedAuthRetryReconnectBudget, because
// the branch under test is precisely the one where nothing shortens it.
func TestExecuteTool_AuthFailureRetry_Shared_ReconnectBudgetAloneIsNotAToolTimeout(t *testing.T) {
	state, stateDiscovery, toolName := newAuthRetryClientState("sharedclient", "dotool", nil, boolPtr(true))

	ft := &fakeCallToolTransport{callErrs: []error{errors.New("tool call failed: 401 Unauthorized")}}
	conn := client.NewClient(ft, client.WithSession())

	reconnectGate := make(chan struct{})
	defer close(reconnectGate) // let the held reconnect goroutine finish after the test

	reconnectSignal := make(chan struct{}, 1)
	cm := &authRetryClientManager{state: state, stateDiscovery: stateDiscovery, acquireConn: conn, reconnectGate: reconnectGate, reconnectSignal: reconnectSignal}
	cs := &authRetryCredStore{requiresPerCall: false}
	tm := newAuthRetryToolsManager(cm, cs)

	// No caller deadline: the reconnect budget is the only thing bounding the
	// wait, so the tool's own budget is untouched when it expires.
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	req := newAuthRetryToolCallRequest(toolName)

	_, err := tm.ExecuteTool(ctx, req, conn, state.ExecutionConfig)

	if err == nil {
		t.Fatal("expected the original error to surface when the reconnect exceeds its budget")
	}
	if errors.Is(err, ErrMCPToolTimeout) {
		t.Errorf("the reconnect budget expiring is not the tool call timing out; got: %v", err)
	}
	if !errors.Is(err, ErrMCPToolCallFailed) {
		t.Errorf("expected error to wrap ErrMCPToolCallFailed, got: %v", err)
	}
}

// rotatingCredStore is a per-call credential store whose bearer a ForceRefresh
// replaces with next, or, with refreshFails, cannot replace: the credential then
// needs reauthorization, and resolving it returns reauth.
type rotatingCredStore struct {
	authRetryCredStore
	mu           sync.Mutex
	token, next  string
	refreshFails bool
	needsReauth  bool
	reauth       error
}

// ConnectionHeaders returns the current bearer, or reauth once a refresh has failed.
func (s *rotatingCredStore) ConnectionHeaders(_ *schemas.BifrostContext, _ *schemas.MCPClientConfig) (http.Header, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.needsReauth {
		return nil, s.reauth
	}
	return http.Header{"Authorization": []string{"Bearer " + s.token}}, nil
}

// ForceRefresh rotates the bearer to next, or marks the credential as needing reauthorization.
func (s *rotatingCredStore) ForceRefresh(_ *schemas.BifrostContext, _ *schemas.MCPClientConfig) error {
	s.forceRefreshCalls.Add(1)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.refreshFails {
		s.needsReauth = true
		return errors.New("refresh token revoked")
	}
	s.token = s.next
	return nil
}

// TestAcquireClientConn_RejectedPerCallConnectionRefreshesAndRedials: a per-user
// token the upstream revoked before its stored expiry makes initialize answer
// 401, before any tool runs. The connection refreshes the credential and dials
// once more, so the call goes ahead. It used to fail with the 401 until the
// stored expiry, since the refresh-and-retry only followed a failed tools/call.
// When the refresh itself fails, the reauthorization the credential then needs
// is returned at once, not the 401.
func TestAcquireClientConn_RejectedPerCallConnectionRefreshesAndRedials(t *testing.T) {
	upstream := server.NewStreamableHTTPServer(server.NewMCPServer("rotating", "1.0.0", server.WithToolCapabilities(true)))
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer fresh" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		upstream.ServeHTTP(w, r)
	}))
	t.Cleanup(ts.Close)
	newState := func() *schemas.MCPClientState {
		config := &schemas.MCPClientConfig{
			ID: "rotating-id", Name: "rotating", ConnectionType: schemas.MCPConnectionTypeHTTP,
			ConnectionString: schemas.NewSecretVar(ts.URL), AuthType: schemas.MCPAuthTypePerUserOauth,
		}
		return &schemas.MCPClientState{Name: config.Name, ExecutionConfig: config}
	}
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

	t.Run("a refresh that succeeds", func(t *testing.T) {
		store := &rotatingCredStore{authRetryCredStore: authRetryCredStore{requiresPerCall: true}, token: "revoked", next: "fresh"}
		m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), store, &MockLogger{}, nil)
		t.Cleanup(func() { _ = m.Cleanup() })
		conn, release, err := m.AcquireClientConn(ctx, newState())
		if err != nil {
			t.Fatalf("AcquireClientConn: %v, want a connection on the refreshed token", err)
		}
		release()
		if conn == nil {
			t.Fatal("expected a connection")
		}
		if got := store.forceRefreshCalls.Load(); got != 1 {
			t.Fatalf("ForceRefresh calls = %d, want 1", got)
		}
	})

	t.Run("a refresh that fails", func(t *testing.T) {
		reauth := &schemas.MCPAuthRequiredError{MCPClientName: "rotating"}
		store := &rotatingCredStore{authRetryCredStore: authRetryCredStore{requiresPerCall: true}, token: "revoked", refreshFails: true, reauth: reauth}
		m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), store, &MockLogger{}, nil)
		t.Cleanup(func() { _ = m.Cleanup() })
		_, _, err := m.AcquireClientConn(ctx, newState())
		if !errors.Is(err, reauth) {
			t.Fatalf("AcquireClientConn error = %v, want the reauthorization the credential now needs", err)
		}
	})
}

func TestExecuteTool_AuthFailureRetry_PerUser_PreservesParamHeaders(t *testing.T) {
	upstream := server.NewMCPServer("param-retry", "1.0.0", server.WithToolCapabilities(true))
	tool := mcp.NewTool("execute_action")
	tool.Annotations = mcp.ToolAnnotation{ReadOnlyHint: boolPtr(true)}
	tool.InputSchema = mcp.ToolInputSchema{
		Type: "object",
		Properties: map[string]any{
			"action": map[string]any{
				"type":         "string",
				"x-mcp-header": "Action",
			},
		},
		Required: []string{"action"},
	}
	upstream.AddTool(tool, func(_ context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		action, _ := req.GetArguments()["action"].(string)
		return mcp.NewToolResultText(action), nil
	})

	var mu sync.Mutex
	var seenHeaders []string
	var callCount atomic.Int32
	httpHandler := server.NewStreamableHTTPServer(upstream)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bodyBytes, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, fmt.Sprintf("read body: %v", err), http.StatusBadRequest)
			return
		}
		payload := string(bodyBytes)
		r.Body = io.NopCloser(bytes.NewReader(bodyBytes))
		if strings.Contains(payload, `"tools/call"`) {
			mu.Lock()
			seenHeaders = append(seenHeaders, r.Header.Get("Mcp-Param-Action"))
			mu.Unlock()
			if callCount.Add(1) == 1 {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
		}
		httpHandler.ServeHTTP(w, r)
	}))
	t.Cleanup(ts.Close)

	dialModernNoList := func() *client.Client {
		t.Helper()
		tr, err := transport.NewStreamableHTTP(ts.URL)
		if err != nil {
			t.Fatalf("NewStreamableHTTP: %v", err)
		}
		c := client.NewClient(tr)
		if err := c.Start(context.Background()); err != nil {
			t.Fatalf("Start: %v", err)
		}
		if _, err := c.Initialize(context.Background(), mcp.InitializeRequest{
			Params: mcp.InitializeParams{
				ProtocolVersion: mcp.ProtocolVersion20260728,
				ClientInfo:      mcp.Implementation{Name: "test", Version: "1.0.0"},
			},
		}); err != nil {
			t.Fatalf("Initialize: %v", err)
		}
		t.Cleanup(func() { _ = c.Close() })
		return c
	}

	props := schemas.OrderedMapFromMap(map[string]any{
		"action": map[string]any{
			"type":         "string",
			"x-mcp-header": "Action",
		},
	})
	prefixedName := "gitlab-execute_action"
	chatTool := schemas.ChatTool{
		Type: schemas.ChatToolTypeFunction,
		Function: &schemas.ChatToolFunction{
			Name: prefixedName,
			Parameters: &schemas.ToolFunctionParameters{
				Type:       "object",
				Properties: props,
				Required:   []string{"action"},
			},
		},
		Annotations: &schemas.MCPToolAnnotations{ReadOnlyHint: boolPtr(true)},
	}
	cfg := &schemas.MCPClientConfig{
		ID:             "gitlab-id",
		Name:           "gitlab",
		AuthType:       schemas.MCPAuthTypePerUserHeaders,
		ConnectionType: schemas.MCPConnectionTypeHTTP,
	}
	state := &schemas.MCPClientState{Name: "gitlab", ExecutionConfig: cfg}
	discovery := &schemas.MCPDiscovery{Tools: map[string]schemas.ChatTool{prefixedName: chatTool}}

	retryConn := dialModernNoList()
	cm := &authRetryClientManager{state: state, stateDiscovery: discovery, acquireConn: retryConn}
	cs := &authRetryCredStore{requiresPerCall: true}
	tm := newAuthRetryToolsManager(cm, cs)

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	req := &schemas.BifrostMCPRequest{
		RequestType: schemas.MCPRequestTypeChatToolCall,
		ChatAssistantMessageToolCall: &schemas.ChatAssistantMessageToolCall{
			Function: schemas.ChatAssistantMessageToolCallFunction{
				Name:      &prefixedName,
				Arguments: `{"action":"project.list"}`,
			},
		},
	}

	resp, err := tm.ExecuteTool(ctx, req, dialModernNoList(), cfg)
	if err != nil {
		t.Fatalf("expected recovery retry to succeed, got: %v", err)
	}
	if resp == nil || resp.ChatMessage == nil || resp.ChatMessage.Content == nil || resp.ChatMessage.Content.ContentStr == nil || *resp.ChatMessage.Content.ContentStr != "project.list" {
		t.Fatalf("unexpected response: %+v", resp)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seenHeaders) != 2 || seenHeaders[0] != "project.list" || seenHeaders[1] != "project.list" {
		t.Fatalf("expected Mcp-Param-Action=project.list on initial call and recovery retry, got %v", seenHeaders)
	}
}

type readCloserString struct {
	*strings.Reader
}

func newReadCloser(s string) *readCloserString {
	return &readCloserString{Reader: strings.NewReader(s)}
}

func (readCloserString) Close() error { return nil }
