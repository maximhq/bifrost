package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	mcpgo "github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/maximhq/bifrost/core/mcp/credstore"
	"github.com/maximhq/bifrost/core/network"
	"github.com/maximhq/bifrost/core/network/proxytest"
	"github.com/maximhq/bifrost/core/providers/utils/awsauth"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCreateSTDIOConnectionAllowsInlineEnvAssignments(t *testing.T) {
	t.Parallel()

	config := &schemas.MCPClientConfig{
		Name:           "test-stdio-client",
		ConnectionType: schemas.MCPConnectionTypeSTDIO,
		StdioConfig: &schemas.MCPStdioConfig{
			Command: "echo",
			Envs:    []string{"TEST_STDIO_ENV_ASSIGNMENT=inline-value"},
		},
	}

	_, _, err := (&MCPManager{}).createSTDIOConnection(context.Background(), config, nil)
	require.NoError(t, err)
}

func TestCreateSTDIOConnectionAllowsSetReferencedEnvVars(t *testing.T) {
	t.Setenv("TEST_STDIO_ENV_REFERENCE_SET", "set-value")

	config := &schemas.MCPClientConfig{
		Name:           "test-stdio-client",
		ConnectionType: schemas.MCPConnectionTypeSTDIO,
		StdioConfig: &schemas.MCPStdioConfig{
			Command: "echo",
			Envs:    []string{"TEST_STDIO_ENV_REFERENCE_SET"},
		},
	}

	_, _, err := (&MCPManager{}).createSTDIOConnection(context.Background(), config, nil)
	require.NoError(t, err)
}

func TestCreateSTDIOConnectionRequiresReferencedEnvVars(t *testing.T) {
	t.Setenv("TEST_STDIO_ENV_REFERENCE_MISSING", "")

	config := &schemas.MCPClientConfig{
		Name:           "test-stdio-client",
		ConnectionType: schemas.MCPConnectionTypeSTDIO,
		StdioConfig: &schemas.MCPStdioConfig{
			Command: "echo",
			Envs:    []string{"TEST_STDIO_ENV_REFERENCE_MISSING"},
		},
	}

	_, _, err := (&MCPManager{}).createSTDIOConnection(context.Background(), config, nil)
	require.Error(t, err)
	require.ErrorAs(t, err, &misconfiguredError{})
	require.Contains(t, err.Error(), "environment variable TEST_STDIO_ENV_REFERENCE_MISSING is not set")
}

func TestCreateSTDIOConnectionRejectsEmptyEnvAssignmentName(t *testing.T) {
	t.Parallel()

	config := &schemas.MCPClientConfig{
		Name:           "test-stdio-client",
		ConnectionType: schemas.MCPConnectionTypeSTDIO,
		StdioConfig: &schemas.MCPStdioConfig{
			Command: "echo",
			Envs:    []string{"=inline-value"},
		},
	}

	_, _, err := (&MCPManager{}).createSTDIOConnection(context.Background(), config, nil)
	require.Error(t, err)
	require.ErrorAs(t, err, &misconfiguredError{})
	require.Contains(t, err.Error(), "environment variable name is empty")
}

// TestAcquireClientConn_DropsTheDiscoveryOfACallerWhoMustSignInAgain: a caller
// whose credential turns out to need sign-in keeps no discovery, so their next
// request offers the client's connect tool rather than tools that cannot be
// called. Nothing is written for a caller with no discovery, and a client
// without per_user_discovery keeps its shared tools.
func TestAcquireClientConn_DropsTheDiscoveryOfACallerWhoMustSignInAgain(t *testing.T) {
	t.Run("caller with a discovery", func(t *testing.T) {
		upstream, _ := buildConnectUpstream(t, "search")
		m, perUser, notes := newConnectTestManager(t, &connectCredStore{}, upstream.URL, schemas.MCPConfig{})
		require.NoError(t, perUser.SetDiscovery(userContext("alice"), notes, discoveryOf("notes", "search")))

		_, bErr := m.ExecuteChatTool(userContext("alice"), connectToolCall("notes-search"))
		require.NotNil(t, bErr, "the call still asks alice to sign in")

		assert.Nil(t, perUser.GetDiscovery(userContext("alice"), notes))
		assert.Equal(t, []string{"notes-connect"}, toolNames(m.GetCallerDiscovery(userContext("alice"), false).ConnectTools))
	})

	t.Run("caller without one", func(t *testing.T) {
		upstream, _ := buildConnectUpstream(t, "search")
		m, perUser, _ := newConnectTestManager(t, &connectCredStore{}, upstream.URL, schemas.MCPConfig{})

		_, bErr := m.ExecuteChatTool(userContext("bob"), connectToolCall("notes-connect"))
		require.Nil(t, bErr)
		assert.Empty(t, perUser.written, "a caller who has nothing to drop costs no write")
	})

	t.Run("client without per_user_discovery", func(t *testing.T) {
		upstream, _ := buildConnectUpstream(t, "search")
		m, _, perUserNotes := newConnectTestManager(t, &connectCredStore{}, upstream.URL, schemas.MCPConfig{})
		notes := *perUserNotes
		notes.PerUserDiscovery = schemas.Ptr(false)
		putClient(m, &schemas.MCPClientState{Name: notes.Name, ExecutionConfig: &notes, State: schemas.MCPConnectionStateHealthy})
		require.NoError(t, m.discoveryStore.SetDiscovery(context.Background(), &notes, discoveryOf("notes", "search")))

		_, bErr := m.ExecuteChatTool(userContext("alice"), connectToolCall("notes-search"))
		require.NotNil(t, bErr)
		assert.NotNil(t, m.discoveryStore.GetDiscovery(context.Background(), &notes), "one caller's sign-in prompt leaves the shared tools alone")
	})
}

// TestAcquireClientConn_ATokenTheUpstreamRejectsIsRefreshedOnce: a per-call
// connection opens with initialize, so an upstream that rejects a token
// Bifrost still holds as valid rejects the handshake, before any tool call
// could see it. For an auth type with a credential to refresh, the connection
// forces one refresh and dials once more: a grant the provider ended asks the
// caller to sign in again, a refreshed token is used at once, and anything
// else surfaces the upstream's rejection. A credential with nothing to refresh
// is not dialed again.
// TestRefreshesOnConnectRejection: a per-call connection rejected with 401 is
// refreshed and redialed only for auth types with a credential a refresh can
// replace, client_credentials included (a new token is minted) and aws_sigv4
// (the AWS credentials are fetched again).
func TestRefreshesOnConnectRejection(t *testing.T) {
	store := credstore.NewCredStore(nil, nil, nil)
	for authType, want := range map[schemas.MCPAuthType]bool{
		schemas.MCPAuthTypeOauth:             true,
		schemas.MCPAuthTypePerUserOauth:      true,
		schemas.MCPAuthTypeTokenExchange:     true,
		schemas.MCPAuthTypeClientCredentials: true,
		schemas.MCPAuthTypeAWSSigV4:          true,
		schemas.MCPAuthTypeHeaders:           false,
		schemas.MCPAuthTypePerUserHeaders:    false,
	} {
		config := &schemas.MCPClientConfig{AuthType: authType, ConnectionType: schemas.MCPConnectionTypeHTTP}
		assert.Equal(t, want, refreshesOnConnectRejection(store, config), "auth type %s", authType)
	}
}

func TestAcquireClientConn_ATokenTheUpstreamRejectsIsRefreshedOnce(t *testing.T) {
	grantEnded := func(tokens map[string]string, identity string) error {
		delete(tokens, identity)
		return fmt.Errorf("refresh token rejected by upstream OAuth server, re-authentication required: %w", schemas.ErrOAuth2TokenExpired)
	}
	rotated := func(tokens map[string]string, identity string) error {
		tokens[identity] = "alice-new"
		return nil
	}
	t.Run("connect after the grant ended gives the sign-in link", func(t *testing.T) {
		upstream, _, _ := buildConnectUpstreamAccepting(t, []string{}, "search")
		creds := &connectCredStore{tokens: map[string]string{"alice": "alice-old"}, refresh: grantEnded}
		m, perUser, notes := newConnectTestManager(t, creds, upstream.URL, schemas.MCPConfig{})

		result, bErr := m.ExecuteChatTool(userContext("alice"), connectToolCall("notes-connect"))
		require.Nil(t, bErr, "the sign-in link is a result the model relays, not an error")
		require.NotNil(t, result)
		assert.Equal(t, connectSignInMessage, *result.Content.ContentStr)
		assert.Equal(t, 1, creds.refreshCount())
		assert.Nil(t, perUser.GetDiscovery(userContext("alice"), notes))
	})

	t.Run("a tool call after the grant ended asks the caller to sign in", func(t *testing.T) {
		upstream, _, _ := buildConnectUpstreamAccepting(t, []string{}, "search")
		creds := &connectCredStore{tokens: map[string]string{"alice": "alice-old"}, refresh: grantEnded}
		m, _, perUserNotes := newConnectTestManager(t, creds, upstream.URL, schemas.MCPConfig{})
		notes := *perUserNotes
		notes.PerUserDiscovery = schemas.Ptr(false)
		putClient(m, &schemas.MCPClientState{Name: notes.Name, ExecutionConfig: &notes, State: schemas.MCPConnectionStateHealthy})
		require.NoError(t, m.discoveryStore.SetDiscovery(context.Background(), &notes, discoveryOf("notes", "search")))

		_, bErr := m.ExecuteChatTool(userContext("alice"), connectToolCall("notes-search"))
		require.NotNil(t, bErr)
		require.NotNil(t, bErr.ExtraFields.MCPAuthRequired, "error: %+v", bErr.Error)
		assert.Equal(t, connectSignInMessage, bErr.ExtraFields.MCPAuthRequired.Message)
		assert.Equal(t, 1, creds.refreshCount())
	})

	t.Run("a refreshed token is used at once", func(t *testing.T) {
		upstream, rec, _ := buildConnectUpstreamAccepting(t, []string{"alice-new"}, "search")
		creds := &connectCredStore{tokens: map[string]string{"alice": "alice-old"}, refresh: rotated}
		m, perUser, notes := newConnectTestManager(t, creds, upstream.URL, schemas.MCPConfig{})

		result, bErr := m.ExecuteChatTool(userContext("alice"), connectToolCall("notes-connect"))
		require.Nil(t, bErr)
		assert.Equal(t, "Connected to notes: 1 tools are available from your next turn.", *result.Content.ContentStr)
		assert.NotNil(t, perUser.GetDiscovery(userContext("alice"), notes))
		assert.Equal(t, 1, creds.refreshCount())
		headers := rec.headerValues("Authorization")
		assert.Equal(t, "Bearer alice-new", headers[len(headers)-1])
	})

	t.Run("a refresh that changes nothing dials once more, then surfaces the rejection", func(t *testing.T) {
		upstream, _, rejected := buildConnectUpstreamAccepting(t, []string{}, "search")
		creds := &connectCredStore{tokens: map[string]string{"alice": "alice-old"}}
		m, _, _ := newConnectTestManager(t, creds, upstream.URL, schemas.MCPConfig{})

		_, bErr := m.ExecuteChatTool(userContext("alice"), connectToolCall("notes-connect"))
		require.NotNil(t, bErr)
		assert.Contains(t, bErr.Error.Message, "authorization required")
		assert.Equal(t, 1, creds.refreshCount(), "one refresh per connection, never a loop")
		assert.Equal(t, 2, rejected.count("alice-old"), "the first dial and the one after the refresh")
	})

	t.Run("a credential with nothing to refresh is not dialed again", func(t *testing.T) {
		upstream, _, rejected := buildConnectUpstreamAccepting(t, []string{}, "search")
		creds := &connectCredStore{tokens: map[string]string{"alice": "alice-key"}}
		m, _, perUserOAuthNotes := newConnectTestManager(t, creds, upstream.URL, schemas.MCPConfig{})
		notes := *perUserOAuthNotes
		notes.AuthType = schemas.MCPAuthTypePerUserHeaders
		putClient(m, &schemas.MCPClientState{Name: notes.Name, ExecutionConfig: &notes, State: schemas.MCPConnectionStateHealthy})

		_, bErr := m.ExecuteChatTool(userContext("alice"), connectToolCall("notes-connect"))
		require.NotNil(t, bErr)
		assert.Contains(t, bErr.Error.Message, "authorization required")
		assert.Zero(t, creds.refreshCount())
		assert.Equal(t, 1, rejected.count("alice-key"))
	})

	t.Run("a refreshed token the upstream also rejects surfaces the rejection", func(t *testing.T) {
		upstream, _, rejected := buildConnectUpstreamAccepting(t, []string{}, "search")
		creds := &connectCredStore{tokens: map[string]string{"alice": "alice-old"}, refresh: rotated}
		m, _, _ := newConnectTestManager(t, creds, upstream.URL, schemas.MCPConfig{})

		_, bErr := m.ExecuteChatTool(userContext("alice"), connectToolCall("notes-connect"))
		require.NotNil(t, bErr)
		assert.Contains(t, bErr.Error.Message, "authorization required")
		assert.Equal(t, 1, creds.refreshCount(), "one refresh per connection, never a loop")
		assert.Equal(t, 1, rejected.count("alice-old"))
		assert.Equal(t, 1, rejected.count("alice-new"), "the refreshed token gets one handshake")
	})
}

// TestCreateSTDIOConnectionStartsWithEnvVars verifies that resolved references
// reach the child independently of the environment inherited at process start.
func TestCreateSTDIOConnectionStartsWithEnvVars(t *testing.T) {
	t.Setenv("BIFROST_STDIO_TEST_HOST", "host=value")
	t.Setenv("BIFROST_STDIO_TEST_INLINE", "host-inline")
	executable, err := os.Executable()
	require.NoError(t, err)

	for _, tc := range []struct {
		name string
		envs []string
		want string
	}{
		{"reference", []string{"BIFROST_STDIO_TEST_HOST"}, "host=value|host-inline"},
		{"inline", []string{"BIFROST_STDIO_TEST_INLINE=inline=value"}, "host=value|inline=value"},
		{"mixed", []string{"BIFROST_STDIO_TEST_HOST", "BIFROST_STDIO_TEST_INLINE=inline=value"}, "host=value|inline=value"},
		{"empty inline", []string{"BIFROST_STDIO_TEST_HOST", "BIFROST_STDIO_TEST_INLINE="}, "host=value|"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			envs := append([]string{"BIFROST_STDIO_TEST_HELPER=1"}, tc.envs...)
			config := &schemas.MCPClientConfig{
				Name:           "test-stdio-client",
				ConnectionType: schemas.MCPConnectionTypeSTDIO,
				StdioConfig: &schemas.MCPStdioConfig{
					Command: executable,
					Args:    []string{"-test.run=^TestSTDIOEnvHelperProcess$"},
					Envs:    append([]string(nil), envs...),
				},
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			conn, _, err := (&MCPManager{}).createSTDIOConnection(ctx, config, nil)
			require.NoError(t, err)
			assert.Equal(t, envs, config.StdioConfig.Envs, "connection setup must not resolve references in the stored config")
			for _, env := range tc.envs {
				if env == "BIFROST_STDIO_TEST_HOST" {
					t.Setenv(env, "inherited-after-setup")
				}
			}
			require.NoError(t, conn.Start(ctx))
			defer func() { assert.NoError(t, conn.Close()) }()

			request := mcpgo.InitializeRequest{}
			request.Params.ProtocolVersion = mcpgo.LATEST_PROTOCOL_VERSION
			request.Params.ClientInfo = mcpgo.Implementation{Name: "stdio-env-test", Version: "1.0.0"}
			result, err := conn.Initialize(ctx, request)
			require.NoError(t, err)
			assert.Equal(t, tc.want, result.ServerInfo.Name)
		})
	}
}

// TestSTDIOEnvHelperProcess runs the test binary as a real STDIO MCP server to check process
// creation and the environment actually received by the child on every platform.
func TestSTDIOEnvHelperProcess(t *testing.T) {
	if os.Getenv("BIFROST_STDIO_TEST_HELPER") != "1" {
		return
	}
	name := os.Getenv("BIFROST_STDIO_TEST_HOST") + "|" + os.Getenv("BIFROST_STDIO_TEST_INLINE")
	err := server.NewStdioServer(server.NewMCPServer(name, "1.0.0")).Listen(context.Background(), os.Stdin, os.Stdout)
	if err != nil {
		os.Exit(1)
	}
	os.Exit(0)
}

// TestCloseAndMarkNeedsReauth_ClosesLiveConnectionAndFlipsState covers the
// core behavior this method exists for: after OAuth credential rotation, a
// shared client's live connection (still bound to the now-invalidated
// Authorization header) must be torn down and the entry flipped to
// needs_reauth, without attempting a new dial.
func TestCloseAndMarkNeedsReauth_ClosesLiveConnectionAndFlipsState(t *testing.T) {
	m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), expiredOAuthCredStore{}, nil, nil)
	config := newSharedOAuthClientConfig("client-rotated")

	cancelCalled := false
	putClient(m, &schemas.MCPClientState{
		Name:            config.Name,
		ExecutionConfig: config,
		State:           schemas.MCPConnectionStateHealthy,
		CancelFunc:      func() { cancelCalled = true },
	})

	require.NoError(t, m.CloseAndMarkNeedsReauth("client-rotated"))

	m.mu.RLock()
	state := *m.clientMap["client-rotated"]
	m.mu.RUnlock()

	assert.True(t, cancelCalled, "the live connection's cancel func must be invoked")
	assert.Nil(t, state.CancelFunc)
	assert.Nil(t, state.Conn)
	assert.Equal(t, schemas.MCPConnectionStateNeedsReauth, state.State)
	require.NotNil(t, state.LastFailure, "needs_reauth carries its own explanation")
	assert.Equal(t, schemas.MCPConnectionFailureStageCredential, state.LastFailure.Stage)
	assert.Equal(t, errCredentialRotated.Error(), state.LastFailure.Message)
}

// TestFailConnectAttempt_NeedsReauthTransition_FiresStateChangeCallback
// verifies that failConnectAttempt's reactive classification of a connect
// failure as permanent (needsReauth=true) fires the registered state-change
// callback with the correct old/new states — this transition (unlike
// CloseAndMarkNeedsReauth) has no admin-API call site of its own for a
// caller to observe the change through otherwise.
func TestFailConnectAttempt_NeedsReauthTransition_FiresStateChangeCallback(t *testing.T) {
	m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), expiredOAuthCredStore{}, nil, nil)
	config := newSharedOAuthClientConfig("client-fail-reauth")

	type call struct {
		clientID, name     string
		oldState, newState schemas.MCPConnectionState
	}
	var calls []call
	m.SetStateChangeCallback(func(clientID, name string, oldState, newState schemas.MCPConnectionState) {
		calls = append(calls, call{clientID, name, oldState, newState})
	})

	entry := putClient(m, &schemas.MCPClientState{
		Name:            config.Name,
		ExecutionConfig: config,
		State:           schemas.MCPConnectionStateUnstable,
	})

	m.failConnectAttempt(entry, config, nil, nil, nil, nil, true, errors.New("oauth2 token expired"))

	require.Len(t, calls, 1, "the callback must fire exactly once for a genuine state transition")
	assert.Equal(t, config.ID, calls[0].clientID)
	assert.Equal(t, config.Name, calls[0].name)
	assert.Equal(t, schemas.MCPConnectionStateUnstable, calls[0].oldState)
	assert.Equal(t, schemas.MCPConnectionStateNeedsReauth, calls[0].newState)

	m.mu.RLock()
	state := m.clientMap[config.ID].State
	m.mu.RUnlock()
	assert.Equal(t, schemas.MCPConnectionStateNeedsReauth, state)
}

// TestFailConnectAttempt_NoStateChange_DoesNotFireCallback verifies the
// callback is a pure transition signal — reclassifying a client that's
// already Unstable as Unstable again must not fire it.
func TestFailConnectAttempt_NoStateChange_DoesNotFireCallback(t *testing.T) {
	m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), expiredOAuthCredStore{}, nil, nil)
	config := newSharedOAuthClientConfig("client-no-change")

	fired := false
	m.SetStateChangeCallback(func(clientID, name string, oldState, newState schemas.MCPConnectionState) {
		fired = true
	})

	entry := putClient(m, &schemas.MCPClientState{
		Name:            config.Name,
		ExecutionConfig: config,
		State:           schemas.MCPConnectionStateUnstable,
	})

	m.failConnectAttempt(entry, config, nil, nil, nil, nil, false, errors.New("connection refused"))

	assert.False(t, fired, "the callback must not fire when the transition is a no-op")
}

// TestCloseAndMarkNeedsReauth_MissingClient_Errors covers the not-found path.
func TestCloseAndMarkNeedsReauth_MissingClient_Errors(t *testing.T) {
	m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), expiredOAuthCredStore{}, nil, nil)
	require.Error(t, m.CloseAndMarkNeedsReauth("does-not-exist"))
}

// TestCloseAndMarkNeedsReauth_PerUserAuth_ReturnsNotApplicable covers
// per_user_oauth/per_user_headers clients, which hold no persistent shared
// connection: rotation for these auth types must not error out the caller
// (the HTTP handler filters ErrMCPReconnectNotApplicable), and must not
// touch the entry's state.
func TestCloseAndMarkNeedsReauth_PerUserAuth_ReturnsNotApplicable(t *testing.T) {
	// nil credStore: NewMCPManager defaults to a real credstore.CredStore,
	// whose RequiresPerCallConnection actually varies by auth type — unlike
	// expiredOAuthCredStore (used by the other tests here), which hardcodes
	// false regardless of AuthType.
	m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), nil, nil, nil)
	config := &schemas.MCPClientConfig{ID: "client-per-user", Name: "per-user-client", AuthType: schemas.MCPAuthTypePerUserOauth}

	putClient(m, &schemas.MCPClientState{
		Name:            config.Name,
		ExecutionConfig: config,
		State:           schemas.MCPConnectionStateHealthy,
	})

	err := m.CloseAndMarkNeedsReauth(config.ID)
	require.Error(t, err)
	assert.True(t, errors.Is(err, schemas.ErrMCPReconnectNotApplicable))

	state, _ := snapshotClientState(m, config.ID)
	assert.Equal(t, schemas.MCPConnectionStateHealthy, state.State, "state must be untouched for a not-applicable auth type")
}

// TestCloseAndMarkNeedsReauth_Disabled_IsNoOp covers a rotation racing a
// disable: DisableClient's state is authoritative and must not be
// resurrected into needs_reauth by a rotation that started before it.
func TestCloseAndMarkNeedsReauth_Disabled_IsNoOp(t *testing.T) {
	m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), expiredOAuthCredStore{}, nil, nil)
	config := newSharedOAuthClientConfig("client-disabled")

	putClient(m, &schemas.MCPClientState{
		Name:            config.Name,
		ExecutionConfig: config,
		State:           schemas.MCPConnectionStateDisabled,
	})

	require.NoError(t, m.CloseAndMarkNeedsReauth("client-disabled"))

	m.mu.RLock()
	state := *m.clientMap["client-disabled"]
	m.mu.RUnlock()
	assert.Equal(t, schemas.MCPConnectionStateDisabled, state.State)
}

// TestEnableClient_GuardLostLeavesDisabledUntouched pins the ordering
// CodeRabbit flagged: an update that enables a client must acquire the
// exclusive per-client operation guard (beginExclusiveClientOp) before it
// touches the entry, not after. Taking the enabled record first and only then
// losing the guard to a concurrent operation (e.g. ReconnectClient) would
// leave the entry looking enabled to that other caller's connectToMCPClient
// call while State is still Disabled, letting it dial the entry out from
// under this failed enable, which then returns "already in progress" even
// though the client was actually just connected by the race winner.
func TestEnableClient_GuardLostLeavesDisabledUntouched(t *testing.T) {
	m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), expiredOAuthCredStore{}, nil, nil)
	config := newSharedOAuthClientConfig("client-enable-race")
	config.Disabled = true

	putClient(m, &schemas.MCPClientState{
		Name:            config.Name,
		ExecutionConfig: config,
		State:           schemas.MCPConnectionStateDisabled,
	})

	// Simulate a concurrent operation (e.g. ReconnectClient) already holding
	// the exclusive guard for this client when EnableClient is called.
	finish, ok := m.beginExclusiveClientOp(config.ID)
	require.True(t, ok)
	defer finish(nil)

	err := editClient(m, config.ID, func(c *schemas.MCPClientConfig) { c.Disabled = false })
	require.ErrorIs(t, err, ErrMCPClientBusy)

	m.mu.RLock()
	state := *m.clientMap[config.ID]
	m.mu.RUnlock()
	assert.Same(t, config, state.dialed, "a failed enable (guard already held elsewhere) must not have taken the enabled record")
	assert.True(t, state.dialed.Disabled)
	assert.Equal(t, schemas.MCPConnectionStateDisabled, state.State)
}

// TestUpdateClientCredentials_PerCallShared_Healthy_RefreshesToolsSynchronously
// pins the per-call half of the reauthorize symmetry: a sticky client's
// credential update goes through connectToMCPClient, which always re-runs
// tool discovery, while a per-call shared client used to return the
// not-applicable sentinel and keep serving its stale tool list until the
// periodic checker's next tick (minutes away on a Healthy client). A
// credential update on an already-verified per-call shared client must
// instead refresh tools synchronously with the now-current credential.
func TestUpdateClientCredentials_PerCallShared_Healthy_RefreshesToolsSynchronously(t *testing.T) {
	ts, _ := buildAdminDiscoveryHTTPServer(t)

	// nil credStore: NewMCPManager defaults to a real credstore.CredStore,
	// whose RequiresPerCallConnection actually ANDs auth type with
	// NeedsSessionStickiness (unlike expiredOAuthCredStore, used elsewhere
	// in this file, which hardcodes false regardless of either).
	m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), nil, nil, nil)
	config := &schemas.MCPClientConfig{
		ID:               "client-shared-percall-refresh",
		Name:             "shared-percall-client-refresh",
		AuthType:         schemas.MCPAuthTypeHeaders,
		ConnectionType:   schemas.MCPConnectionTypeHTTP,
		ConnectionString: schemas.NewSecretVar(ts.URL),
		Headers:          map[string]schemas.SecretVar{"Authorization": *schemas.NewSecretVar("Bearer rotated-token")},
		// NeedsSessionStickiness left nil on purpose: the default value.
	}

	putClient(m, &schemas.MCPClientState{
		Name:            config.Name,
		ExecutionConfig: config,
		State:           schemas.MCPConnectionStateHealthy,
	})

	err := m.UpdateClientCredentials(config.ID)
	require.NoError(t, err, "a per-call shared client's credential update must succeed by refreshing tools, not report not-applicable")

	state, _ := snapshotClientState(m, config.ID)
	assert.Contains(t, state.ToolMap, "shared-percall-client-refresh-echo", "tools must be refreshed synchronously, not deferred to the periodic checker")
}

// TestUpdateClientCredentials_PerCallClientCredentials_RediscoversTools checks that a
// credential update on a healthy per-call client_credentials client runs discovery with
// the admin credential and stores the tools, instead of answering that there is no
// connection to update.
func TestUpdateClientCredentials_PerCallClientCredentials_RediscoversTools(t *testing.T) {
	ts, rec := buildAdminDiscoveryHTTPServer(t)
	cred := &fakeAdminCredStore{headers: http.Header{"Authorization": []string{"Bearer minted-token"}}}
	m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), cred, nil, nil)
	t.Cleanup(func() { _ = m.Cleanup() })
	config := &schemas.MCPClientConfig{
		ID:               "client-cc-percall-refresh",
		Name:             "cc-percall-client",
		AuthType:         schemas.MCPAuthTypeClientCredentials,
		ConnectionType:   schemas.MCPConnectionTypeHTTP,
		ConnectionString: schemas.NewSecretVar(ts.URL),
	}
	putClient(m, &schemas.MCPClientState{
		Name:            config.Name,
		ExecutionConfig: config,
		State:           schemas.MCPConnectionStateHealthy,
	})

	require.NoError(t, m.UpdateClientCredentials(config.ID))

	state, _ := snapshotClientState(m, config.ID)
	assert.Contains(t, state.ToolMap, "cc-percall-client-echo")
	assert.Equal(t, 1, cred.callCount(), "discovery resolved the admin credential once")
	auths := rec.headerValues("Authorization")
	require.NotEmpty(t, auths)
	for _, v := range auths {
		assert.Equal(t, "Bearer minted-token", v)
	}
}

// TestAcquireClientConn_AWSSigV4RejectionRefreshesOnce: a per-call aws_sigv4
// connection the upstream refuses on connect has its cached credentials dropped
// and is dialed once more, which succeeds here; a second refusal is reported.
func TestAcquireClientConn_AWSSigV4RejectionRefreshesOnce(t *testing.T) {
	inner, _ := buildAdminDiscoveryHTTPServer(t)
	target, _ := url.Parse(inner.URL)
	proxy := httputil.NewSingleHostReverseProxy(target)
	// While refusals remain, the handshake (discovery probe and initialize) is
	// refused as AWS refuses a bad signature; each refused initialize is one dial.
	var refusals, refusalsLeft atomic.Int32
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		handshake := bytes.Contains(body, []byte(`"method":"initialize"`)) || bytes.Contains(body, []byte(`"method":"server/discover"`))
		if handshake && refusalsLeft.Load() > 0 {
			if bytes.Contains(body, []byte(`"method":"initialize"`)) {
				refusalsLeft.Add(-1)
				refusals.Add(1)
			}
			http.Error(w, "The security token included in the request is expired", http.StatusForbidden)
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(front.Close)
	dir := t.TempDir()
	for k, v := range map[string]string{
		"AWS_ACCESS_KEY_ID": "AKIATEST", "AWS_SECRET_ACCESS_KEY": "secret", "AWS_SESSION_TOKEN": "", "AWS_PROFILE": "",
		"AWS_CONFIG_FILE": dir + "/config", "AWS_SHARED_CREDENTIALS_FILE": dir + "/credentials", "AWS_EC2_METADATA_DISABLED": "true",
	} {
		t.Setenv(k, v)
	}
	m := NewMCPManager(context.Background(), schemas.MCPConfig{}, nil, nil, nil, nil)
	state := &schemas.MCPClientState{Name: "gateway", State: schemas.MCPConnectionStateHealthy, ExecutionConfig: &schemas.MCPClientConfig{
		ID: "client-sigv4-refresh", Name: "gateway", AuthType: schemas.MCPAuthTypeAWSSigV4, ConnectionType: schemas.MCPConnectionTypeHTTP,
		ConnectionString: schemas.NewSecretVar(front.URL), AWSSigV4: &schemas.AWSSigV4Config{Region: schemas.NewSecretVar("us-mcp-test-7")},
	}}
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)

	refusalsLeft.Store(1)
	conn, release, err := m.AcquireClientConn(ctx, state)
	require.NoError(t, err, "the redial after the refusal must succeed")
	require.NotNil(t, conn)
	release()
	assert.Equal(t, int32(1), refusals.Load())

	refusalsLeft.Store(2)
	_, _, err = m.AcquireClientConn(ctx, state)
	var rejected *awsauth.AWSSigV4RejectedError
	require.ErrorAs(t, err, &rejected, "a second refusal is reported, not retried again")
	assert.Equal(t, int32(3), refusals.Load(), "one refresh per connection, never a loop")
}

// TestUpdateClientCredentials_StickyAWSSigV4_ReconnectsWithNewBlock: on a
// persistent aws_sigv4 connection, a credential update merges the new block and
// redials with it, so the requests that follow are signed for the new region.
func TestUpdateClientCredentials_StickyAWSSigV4_ReconnectsWithNewBlock(t *testing.T) {
	ts, rec := buildAdminDiscoveryHTTPServer(t)
	dir := t.TempDir()
	for k, v := range map[string]string{
		"AWS_ACCESS_KEY_ID": "AKIATEST", "AWS_SECRET_ACCESS_KEY": "secret", "AWS_SESSION_TOKEN": "", "AWS_PROFILE": "",
		"AWS_CONFIG_FILE": dir + "/config", "AWS_SHARED_CREDENTIALS_FILE": dir + "/credentials", "AWS_EC2_METADATA_DISABLED": "true",
	} {
		t.Setenv(k, v)
	}
	config := &schemas.MCPClientConfig{
		ID: "client-sticky-sigv4", Name: "sticky_sigv4", AuthType: schemas.MCPAuthTypeAWSSigV4, ConnectionType: schemas.MCPConnectionTypeHTTP,
		ConnectionString: schemas.NewSecretVar(ts.URL), NeedsSessionStickiness: schemas.Ptr(true), ToolsToExecute: schemas.WhiteList{"*"},
		AWSSigV4: &schemas.AWSSigV4Config{Region: schemas.NewSecretVar("us-mcp-test-8")},
	}
	m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(config), nil, &MockLogger{}, nil)
	require.NoError(t, m.AddClient(context.Background(), config.ID))
	t.Cleanup(func() { _ = m.RemoveClient(config.ID) })
	// signedSince reports whether a request recorded after the first n was signed for region; the old
	// connection may still send a request or two while the new one is dialed.
	signedSince := func(n int, region string) bool {
		auth := rec.headerValues("Authorization")
		return slices.ContainsFunc(auth[min(n, len(auth)):], func(v string) bool { return strings.Contains(v, "/"+region+"/") })
	}
	require.True(t, signedSince(0, "us-mcp-test-8"), "the first connection is signed for the configured region")

	before := len(rec.headerValues("Authorization"))
	updated := *config
	updated.AWSSigV4 = &schemas.MCPAWSSigV4Config{Region: schemas.NewSecretVar("us-mcp-test-9")}
	accountOf(m).set(&updated)
	require.NoError(t, m.UpdateClientCredentials(config.ID))
	assert.True(t, signedSince(before, "us-mcp-test-9"), "the redial is signed for the new region")
	m.mu.RLock()
	assert.Equal(t, "us-mcp-test-9", m.clientMap[config.ID].dialed.AWSSigV4.Region.GetValue())
	m.mu.RUnlock()
}

// TestUpdateClientCredentials_PerCallAWSSigV4_InstallsBlock: a credential update
// on a per-call aws_sigv4 client installs the new signing block once discovery
// with it succeeds, as the sticky branch does; a failed discovery keeps the old one.
func TestUpdateClientCredentials_PerCallAWSSigV4_InstallsBlock(t *testing.T) {
	ts, _ := buildAdminDiscoveryHTTPServer(t)
	dir := t.TempDir()
	for k, v := range map[string]string{
		"AWS_ACCESS_KEY_ID": "AKIATEST", "AWS_SECRET_ACCESS_KEY": "secret", "AWS_SESSION_TOKEN": "", "AWS_PROFILE": "",
		"AWS_CONFIG_FILE": dir + "/config", "AWS_SHARED_CREDENTIALS_FILE": dir + "/credentials", "AWS_EC2_METADATA_DISABLED": "true",
	} {
		t.Setenv(k, v)
	}
	block := func(region string) *schemas.AWSSigV4Config {
		return &schemas.AWSSigV4Config{Region: schemas.NewSecretVar(region)}
	}
	m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), nil, nil, nil)
	config := &schemas.MCPClientConfig{
		ID:               "client-percall-sigv4",
		Name:             "percall-sigv4",
		AuthType:         schemas.MCPAuthTypeAWSSigV4,
		ConnectionType:   schemas.MCPConnectionTypeHTTP,
		ConnectionString: schemas.NewSecretVar(ts.URL),
		AWSSigV4:         block("us-mcp-test-4"),
	}
	putClient(m, &schemas.MCPClientState{Name: config.Name, ExecutionConfig: config, State: schemas.MCPConnectionStateHealthy})
	region := func() string {
		m.mu.RLock()
		defer m.mu.RUnlock()
		return m.clientMap[config.ID].dialed.AWSSigV4.Region.GetValue()
	}

	require.NoError(t, editClientCredentials(m, config.ID, func(c *schemas.MCPClientConfig) {
		c.AWSSigV4 = block("us-mcp-test-5")
	}))
	assert.Equal(t, "us-mcp-test-5", region(), "the new block is installed once discovery with it succeeds")

	require.Error(t, editClientCredentials(m, config.ID, func(c *schemas.MCPClientConfig) {
		c.ConnectionString = schemas.NewSecretVar("http://127.0.0.1:1/mcp")
		c.AWSSigV4 = block("us-mcp-test-6")
	}))
	assert.Equal(t, "us-mcp-test-5", region(), "a failed discovery keeps the installed block")
}

// recordingLogger is a schemas.Logger that keeps every formatted line, at every level.
type recordingLogger struct {
	MockLogger
	mu    sync.Mutex
	lines []string
}

func (l *recordingLogger) record(msg string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, fmt.Sprintf(msg, args...))
}

// Debug records the line.
func (l *recordingLogger) Debug(msg string, args ...any) { l.record(msg, args...) }

// Info records the line.
func (l *recordingLogger) Info(msg string, args ...any) { l.record(msg, args...) }

// Warn records the line.
func (l *recordingLogger) Warn(msg string, args ...any) { l.record(msg, args...) }

// Error records the line.
func (l *recordingLogger) Error(msg string, args ...any) { l.record(msg, args...) }

// all returns every line recorded so far, joined.
func (l *recordingLogger) all() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.lines, "\n")
}

// TestAWSSigV4Refusal_ServerBodyStaysOutOfErrorsLogsAndLastFailure: an upstream that
// refuses signed requests and echoes request material in its body has the refusal
// reported with its status and a fixed reason; the body reaches neither the error a
// create returns, nor a log line, nor the client's last_failure.
func TestAWSSigV4Refusal_ServerBodyStaysOutOfErrorsLogsAndLastFailure(t *testing.T) {
	const secret = "FwoGZXIvYXdzSYNTHETICSESSIONTOKEN0123456789"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "credential scope is for us-west-2/bedrock-agentcore; X-Amz-Security-Token: "+secret+"; "+r.Header.Get("Authorization"), http.StatusForbidden)
	}))
	t.Cleanup(server.Close)
	withStaticAWSEnv(t)
	t.Setenv("AWS_SESSION_TOKEN", secret)

	for _, sticky := range []bool{false, true} {
		config := &schemas.MCPClientConfig{
			ID: fmt.Sprintf("client-sigv4-refused-%t", sticky), Name: fmt.Sprintf("sigv4_refused_%t", sticky),
			AuthType: schemas.MCPAuthTypeAWSSigV4, ConnectionType: schemas.MCPConnectionTypeHTTP,
			ConnectionString: schemas.NewSecretVar(server.URL + "/mcp"), NeedsSessionStickiness: schemas.Ptr(sticky), ToolsToExecute: schemas.WhiteList{"*"},
			AWSSigV4: &schemas.MCPAWSSigV4Config{Region: schemas.NewSecretVar("us-mcp-test-3")},
		}
		logger := &recordingLogger{}
		m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(config), nil, logger, nil)
		err := m.AddClient(context.Background(), config.ID)
		t.Cleanup(func() { _ = m.RemoveClient(config.ID) })
		if err != nil {
			assert.NotContains(t, err.Error(), secret, "sticky=%t: the create error", sticky)
			assert.NotContains(t, err.Error(), "us-west-2", "sticky=%t: the server's words are not repeated", sticky)
		}
		state, exists := snapshotClientState(m, config.ID)
		if sticky && !exists {
			require.Error(t, err, "a refused persistent create fails")
			assert.Contains(t, err.Error(), "refused the signed request with HTTP 403: "+string(awsauth.AWSSigV4ReasonCredentialScope))
		} else {
			require.True(t, exists)
			require.NotNil(t, state.LastFailure, "sticky=%t", sticky)
			assert.Contains(t, state.LastFailure.Message, "refused the signed request with HTTP 403: "+string(awsauth.AWSSigV4ReasonCredentialScope), "sticky=%t", sticky)
			assert.NotContains(t, state.LastFailure.Message, secret, "sticky=%t: last_failure", sticky)
		}
		assert.NotContains(t, logger.all(), secret, "sticky=%t: the logs", sticky)
	}
}

// TestConnectGateFailure_KeepsOnlyTheSignerRefusal: a connect whose gate failed returns the
// gate's text, and only an aws_sigv4 signer refusal's sentinel (another origin, a redirect)
// stays behind it: the rest of the chain, such as an unrelated error joined to it or a
// typed wrapper around it, is not reachable through errors.Is or errors.As, and a failure
// of any other kind is the same flat text as before. A real SSE create whose server
// advertises a message endpoint on another scheme is errors.Is the origin refusal.
func TestConnectGateFailure_KeepsOnlyTheSignerRefusal(t *testing.T) {
	gate := func(cause error) *schemas.BifrostError {
		return &schemas.BifrostError{Error: &schemas.ErrorField{Message: "failed to initialize MCP client", Error: cause}}
	}
	unrelated := errors.New("unrelated failure")
	for _, refusal := range []error{awsauth.ErrAWSSigV4OriginMismatch, awsauth.ErrAWSSigV4Redirect} {
		for name, cause := range map[string]error{
			"joined with an unrelated error": errors.Join(unrelated, fmt.Errorf("transport error: %w", refusal)),
			"inside a typed wrapper":         fmt.Errorf("transport error: %w", &url.Error{Op: "Post", URL: "https://gw.example.com/sse/message?session=1", Err: refusal}),
		} {
			got := connectGateFailure(gate(cause))
			assert.Equal(t, "failed to initialize MCP client", got.Error(), "%v %s: the text is unchanged", refusal, name)
			assert.ErrorIs(t, got, refusal, name)
			assert.NotErrorIs(t, got, unrelated, "%s: nothing else in the chain is kept", name)
			_, wrapped := errors.AsType[*url.Error](got)
			assert.False(t, wrapped, "%s: no wrapper type is kept", name)
		}
	}
	for _, cause := range []error{
		fmt.Errorf("refresh failed: %w", schemas.ErrOAuth2TokenExpired),
		errors.New("connection refused"),
		nil,
	} {
		got := connectGateFailure(gate(cause))
		assert.Equal(t, "failed to initialize MCP client", got.Error())
		assert.Nil(t, errors.Unwrap(got), "no other failure's chain is exposed: %v", cause)
	}

	var sse *httptest.Server
	sse = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: endpoint\ndata: https://"+strings.TrimPrefix(sse.URL, "http://")+"/sse/message?session=1\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	t.Cleanup(sse.Close)
	withStaticAWSEnv(t)
	config := &schemas.MCPClientConfig{
		ID: "client-sigv4-gate", Name: "sigv4_gate", AuthType: schemas.MCPAuthTypeAWSSigV4, ConnectionType: schemas.MCPConnectionTypeSSE,
		ConnectionString: schemas.NewSecretVar(sse.URL + "/sse"), ToolsToExecute: schemas.WhiteList{"*"},
		AWSSigV4: &schemas.MCPAWSSigV4Config{Region: schemas.NewSecretVar("us-mcp-test-9")},
	}
	m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(config), nil, &recordingLogger{}, nil)
	err := m.AddClient(context.Background(), config.ID)
	t.Cleanup(func() { _ = m.RemoveClient(config.ID) })
	require.Error(t, err)
	assert.ErrorIs(t, err, awsauth.ErrAWSSigV4OriginMismatch, "the create's error carries the signer's refusal")
}

// TestVerifyClient_KeepsTheSignerRefusal: the check a client gets before it is saved keeps an
// aws_sigv4 signer refusal behind its error, as a connect does, so a caller can tell a configuration
// the signer refuses on every attempt from a server that refused the connection. An SSE server that
// advertises its message endpoint on another scheme is the origin refusal.
func TestVerifyClient_KeepsTheSignerRefusal(t *testing.T) {
	var sse *httptest.Server
	sse = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: endpoint\ndata: https://"+strings.TrimPrefix(sse.URL, "http://")+"/sse/message?session=1\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	t.Cleanup(sse.Close)
	withStaticAWSEnv(t)
	config := &schemas.MCPClientConfig{
		ID: "client-sigv4-verify", Name: "sigv4_verify", AuthType: schemas.MCPAuthTypeAWSSigV4, ConnectionType: schemas.MCPConnectionTypeSSE,
		ConnectionString: schemas.NewSecretVar(sse.URL + "/sse"), ToolsToExecute: schemas.WhiteList{"*"},
		AWSSigV4: &schemas.MCPAWSSigV4Config{Region: schemas.NewSecretVar("us-mcp-test-10")},
	}
	m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), nil, &recordingLogger{}, nil)
	began := time.Now()
	_, err := m.VerifyClient(context.Background(), config)
	require.Error(t, err)
	assert.Less(t, time.Since(began), 10*time.Second, "the refusal fails the check at once, not at the endpoint timeout")
	assert.ErrorIs(t, err, awsauth.ErrAWSSigV4OriginMismatch, "the check's error carries the signer's refusal")
	assert.True(t, strings.HasPrefix(err.Error(), "failed to verify MCP connection: "), "the text is the check's own: %v", err)
}

// TestAWSSigV4ListenStreamRedirect_LogsNoURL: when the standalone GET stream of a
// 2025-era aws_sigv4 connection meets a redirect, mcp-go logs the failure from its
// background listener, where Bifrost never sees the error; the line names the signer's
// fixed refusal and never the configured URL, whose query carries a marker.
func TestAWSSigV4ListenStreamRedirect_LogsNoURL(t *testing.T) {
	const marker = "listen-stream-marker-0123456789"
	var logs syncBuffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	s := server.NewMCPServer("sigv4-listen", "1.0.0", server.WithToolCapabilities(true))
	s.AddTool(mcpgo.NewTool("echo", mcpgo.WithDescription("echo")), func(context.Context, mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
		return mcpgo.NewToolResultText("ok"), nil
	})
	streamable := server.NewStreamableHTTPServer(s, server.WithStreamableHTTPProtocolVersions(mcpgo.ProtocolVersion20250618))
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			http.Redirect(w, r, "http://127.0.0.1:1/elsewhere", http.StatusTemporaryRedirect)
			return
		}
		streamable.ServeHTTP(w, r)
	}))
	t.Cleanup(upstream.Close)

	withStaticAWSEnv(t)
	config := &schemas.MCPClientConfig{
		ID: "client-sigv4-listen", Name: "sigv4_listen", AuthType: schemas.MCPAuthTypeAWSSigV4, ConnectionType: schemas.MCPConnectionTypeHTTP,
		ConnectionString: schemas.NewSecretVar(upstream.URL + "/mcp?marker=" + marker), NeedsSessionStickiness: schemas.Ptr(true), ToolsToExecute: schemas.WhiteList{"*"},
		AWSSigV4: &schemas.MCPAWSSigV4Config{Region: schemas.NewSecretVar("us-mcp-test-31")},
	}
	m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(config), nil, &recordingLogger{}, nil)
	require.NoError(t, m.AddClient(context.Background(), config.ID))
	t.Cleanup(func() { _ = m.RemoveClient(config.ID) })

	require.Eventually(t, func() bool { return strings.Contains(logs.String(), awsauth.ErrAWSSigV4Redirect.Error()) }, 5*time.Second, 50*time.Millisecond, "the listener logged the refusal: %s", logs.String())
	assert.NotContains(t, logs.String(), marker)
	assert.NotContains(t, logs.String(), upstream.URL)
}

// TestSignerSafeLogHandler_StripsEveryForm: whatever form a signer refusal takes in a log
// record (the message, a string attribute, an error formatted into another error, a typed
// error, an attribute in a group or added with WithAttrs), the request URL net/http quoted
// before it is removed and the signer's text is kept; other fields are left as they are.
func TestSignerSafeLogHandler_StripsEveryForm(t *testing.T) {
	const marker = "log-form-marker-0123456789"
	typed := &url.Error{Op: "Get", URL: "http://127.0.0.1:9/mcp?marker=" + marker, Err: awsauth.ErrAWSSigV4Redirect}
	text := typed.Error()
	var out syncBuffer
	logger := slog.New(signerSafeLogHandler{slog.NewTextHandler(&out, nil)})
	logger.With("added", text).Error("failed to listen: "+text,
		"err", typed,
		"formatted", fmt.Errorf("failed to send request: %v", typed),
		"error", text,
		slog.Group("nested", "error", text),
		"status", 307,
	)
	got := out.String()
	assert.NotContains(t, got, marker)
	assert.NotContains(t, got, "127.0.0.1:9")
	assert.Equal(t, 6, strings.Count(got, awsauth.ErrAWSSigV4Redirect.Error()), "the signer's text stays in every field: %s", got)
	assert.Contains(t, got, "status=307")
}

// TestAWSSigV4SSEStreamRedirect_LogsNoURL: an aws_sigv4 SSE client whose stream meets a
// redirect logs nothing that names the configured URL, whose query carries a marker, and
// neither does the create's error.
func TestAWSSigV4SSEStreamRedirect_LogsNoURL(t *testing.T) {
	const marker = "sse-stream-marker-0123456789"
	var logs syncBuffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://127.0.0.1:1/elsewhere", http.StatusTemporaryRedirect)
	}))
	t.Cleanup(upstream.Close)
	withStaticAWSEnv(t)
	config := &schemas.MCPClientConfig{
		ID: "client-sigv4-sse-listen", Name: "sigv4_sse_listen", AuthType: schemas.MCPAuthTypeAWSSigV4, ConnectionType: schemas.MCPConnectionTypeSSE,
		ConnectionString: schemas.NewSecretVar(upstream.URL + "/sse?marker=" + marker), ToolsToExecute: schemas.WhiteList{"*"},
		AWSSigV4: &schemas.MCPAWSSigV4Config{Region: schemas.NewSecretVar("us-mcp-test-32")},
	}
	recorder := &recordingLogger{}
	m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(config), nil, recorder, nil)
	err := m.AddClient(context.Background(), config.ID)
	t.Cleanup(func() { _ = m.RemoveClient(config.ID) })
	require.Error(t, err)
	assert.Contains(t, err.Error(), awsauth.ErrAWSSigV4Redirect.Error())
	for _, text := range []string{err.Error(), logs.String(), recorder.all()} {
		assert.NotContains(t, text, marker)
	}
}

// TestAFailedConnectNamesNoURL checks that a client whose server cannot be reached fails with an error,
// and logs, that hold neither the path nor the query of its URL, where a server's key can be.
func TestAFailedConnectNamesNoURL(t *testing.T) {
	const marker = "url-credential-marker-0123456789"
	gone := httptest.NewServer(http.NotFoundHandler())
	gone.Close()
	for _, kind := range []schemas.MCPConnectionType{schemas.MCPConnectionTypeSSE, schemas.MCPConnectionTypeHTTP} {
		t.Run(string(kind), func(t *testing.T) {
			t.Parallel()
			config := &schemas.MCPClientConfig{
				ID: "client-unreachable-" + string(kind), Name: "unreachable_" + string(kind), AuthType: schemas.MCPAuthTypeNone, ConnectionType: kind,
				ConnectionString: schemas.NewSecretVar(gone.URL + "/s/" + marker + "/mcp?key=" + marker), ToolsToExecute: schemas.WhiteList{"*"},
				NeedsSessionStickiness: schemas.Ptr(true),
			}
			recorder := &recordingLogger{}
			m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(config), nil, recorder, nil)
			t.Cleanup(func() { _ = m.RemoveClient(config.ID) })
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			err := m.AddClient(ctx, config.ID)
			require.Error(t, err)
			for _, text := range []string{err.Error(), recorder.all()} {
				assert.NotContains(t, text, marker)
			}
		})
	}
}

// TestAServerGoneAfterConnectNamesNoURL: once a connected server is gone, a tool call, a prompt, a
// resource read and a ping fail without the URL's path or query in their error or in a log line.
func TestAServerGoneAfterConnectNamesNoURL(t *testing.T) {
	const marker = "url-credential-marker-0123456789"
	for _, kind := range []schemas.MCPConnectionType{schemas.MCPConnectionTypeSSE, schemas.MCPConnectionTypeHTTP} {
		t.Run(string(kind), func(t *testing.T) {
			t.Parallel()
			upstream := server.NewMCPServer("s", "1.0.0", server.WithToolCapabilities(true), server.WithPromptCapabilities(true), server.WithResourceCapabilities(true, true))
			upstream.AddTool(mcpgo.NewTool("echo"), func(context.Context, mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
				return mcpgo.NewToolResultText("hi"), nil
			})
			upstream.AddPrompt(mcpgo.NewPrompt("p"), func(context.Context, mcpgo.GetPromptRequest) (*mcpgo.GetPromptResult, error) {
				return mcpgo.NewGetPromptResult("d", nil), nil
			})
			upstream.AddResource(mcpgo.NewResource("x://r", "r"), func(context.Context, mcpgo.ReadResourceRequest) ([]mcpgo.ResourceContents, error) {
				return nil, nil
			})
			var handler http.Handler = server.NewStreamableHTTPServer(upstream, server.WithStreamableHTTPProtocolVersions(mcpgo.ProtocolVersion20250618))
			path := "/s/" + marker + "/mcp?key=" + marker
			if kind == schemas.MCPConnectionTypeSSE {
				handler, path = server.NewSSEServer(upstream, server.WithStaticBasePath("/s/"+marker)), "/s/"+marker+"/sse"
			}
			ts := httptest.NewServer(handler)
			config := &schemas.MCPClientConfig{
				ID: "client-gone-" + string(kind), Name: "srv", AuthType: schemas.MCPAuthTypeNone, ConnectionType: kind,
				ConnectionString: schemas.NewSecretVar(ts.URL + path), ToolsToExecute: schemas.WhiteList{"*"}, NeedsSessionStickiness: schemas.Ptr(true),
			}
			recorder := &recordingLogger{}
			m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(config), nil, recorder, nil)
			t.Cleanup(func() { _ = m.RemoveClient(config.ID) })
			require.NoError(t, m.AddClient(context.Background(), config.ID))
			request := func() *schemas.BifrostContext {
				return schemas.NewBifrostContext(context.Background(), time.Now().Add(10*time.Second))
			}
			call := &schemas.ChatAssistantMessageToolCall{ID: schemas.Ptr("1"), Function: schemas.ChatAssistantMessageToolCallFunction{Name: schemas.Ptr("srv-echo"), Arguments: "{}"}}
			_, bErr := m.ExecuteChatTool(request(), call)
			require.Nil(t, bErr)
			require.NoError(t, ts.Listener.Close())
			ts.CloseClientConnections()

			_, bErr = m.ExecuteChatTool(request(), call)
			require.NotNil(t, bErr)
			assert.NotContains(t, bErr.GetErrorString(), marker, "tool call")
			_, bErr = m.GetPrompt(request(), "srv-p", nil)
			require.NotNil(t, bErr)
			assert.NotContains(t, bErr.GetErrorString(), marker, "prompt")
			_, bErr = m.ReadResource(request(), "x://r")
			require.NotNil(t, bErr)
			assert.NotContains(t, bErr.GetErrorString(), marker, "resource")
			if kind == schemas.MCPConnectionTypeHTTP { // at the protocol version the SSE server negotiates, a ping sends nothing
				m.mu.RLock()
				conn := m.clientMap[config.ID].Conn
				m.mu.RUnlock()
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				err := m.runPingWithHooks(ctx, conn, "srv")
				require.Error(t, err)
				assert.NotContains(t, err.Error(), marker, "ping")
			}
			assert.NotContains(t, recorder.all(), marker, "logs")
		})
	}
}

// TestAURLThatDoesNotParseIsNotQuoted: verifying a client whose URL does not parse fails without the URL.
func TestAURLThatDoesNotParseIsNotQuoted(t *testing.T) {
	const marker = "url-credential-marker-0123456789"
	config := &schemas.MCPClientConfig{ID: "client-bad-url", Name: "bad", AuthType: schemas.MCPAuthTypePerUserHeaders, ConnectionType: schemas.MCPConnectionTypeHTTP,
		ConnectionString: schemas.NewSecretVar("http://127.0.0.1/%zz?key=" + marker), ToolsToExecute: schemas.WhiteList{"*"}}
	m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(config), nil, &recordingLogger{}, nil)
	_, err := m.VerifyHeadersConnection(context.Background(), config, map[string]string{"X": "y"})
	require.Error(t, err)
	assert.NotContains(t, err.Error(), marker)
	_, err = m.VerifyPerUserOAuthConnection(context.Background(), config, "token")
	require.Error(t, err)
	assert.NotContains(t, err.Error(), marker)
}

// syncBuffer is a bytes.Buffer safe for concurrent writes and reads.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

// Write appends p.
func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

// String returns what was written so far.
func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// TestAWSSigV4SignerFailures_NameNoURLOrCredentialText: a redirect whose Location carries
// a secret, an SSE stream advertising a message URL on another scheme that carries one,
// and a credential endpoint that answers with one are each reported with the signer's
// fixed text; the secret reaches neither the create error, nor a log line, nor
// last_failure, on per-call and persistent clients.
func TestAWSSigV4SignerFailures_NameNoURLOrCredentialText(t *testing.T) {
	const secret = "signer-secret-0123456789"
	redirecting := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://127.0.0.1:1/callback?token="+secret, http.StatusFound)
	}))
	t.Cleanup(redirecting.Close)
	var sse *httptest.Server
	sse = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: endpoint\ndata: https://"+strings.TrimPrefix(sse.URL, "http://")+"/sse/message?sessionId="+secret+"\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	t.Cleanup(sse.Close)
	container := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `{"code":"`+secret+`","message":"token `+secret+`"}`)
	}))
	t.Cleanup(container.Close)

	cases := []struct {
		name, url  string
		connection schemas.MCPConnectionType
		sticky     bool
		noKeys     bool
		want       string
	}{
		{"redirect per-call", redirecting.URL + "/mcp", schemas.MCPConnectionTypeHTTP, false, false, awsauth.ErrAWSSigV4Redirect.Error()},
		{"redirect persistent", redirecting.URL + "/mcp", schemas.MCPConnectionTypeHTTP, true, false, awsauth.ErrAWSSigV4Redirect.Error()},
		{"advertised endpoint on another scheme", sse.URL + "/sse", schemas.MCPConnectionTypeSSE, true, false, awsauth.ErrAWSSigV4OriginMismatch.Error()},
		{"credential endpoint answer", redirecting.URL + "/mcp", schemas.MCPConnectionTypeHTTP, true, true, awsauth.ErrAWSSigV4Credentials.Error()},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			withStaticAWSEnv(t)
			if tc.noKeys {
				t.Setenv("AWS_ACCESS_KEY_ID", "")
				t.Setenv("AWS_SECRET_ACCESS_KEY", "")
				t.Setenv("AWS_CONTAINER_CREDENTIALS_FULL_URI", container.URL)
			}
			config := &schemas.MCPClientConfig{
				ID: fmt.Sprintf("client-sigv4-nourl-%d", i), Name: fmt.Sprintf("sigv4_nourl_%d", i),
				AuthType: schemas.MCPAuthTypeAWSSigV4, ConnectionType: tc.connection, ConnectionString: schemas.NewSecretVar(tc.url),
				NeedsSessionStickiness: schemas.Ptr(tc.sticky), ToolsToExecute: schemas.WhiteList{"*"},
				AWSSigV4: &schemas.MCPAWSSigV4Config{Region: schemas.NewSecretVar(fmt.Sprintf("us-mcp-test-%d", 10+i))},
			}
			logger := &recordingLogger{}
			m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(config), nil, logger, nil)
			err := m.AddClient(context.Background(), config.ID)
			t.Cleanup(func() { _ = m.RemoveClient(config.ID) })
			var reported []string
			if err != nil {
				reported = append(reported, err.Error())
			}
			if state, ok := snapshotClientState(m, config.ID); ok && state.LastFailure != nil {
				reported = append(reported, state.LastFailure.Message)
			}
			require.NotEmpty(t, reported, "the failure is reported")
			assert.Contains(t, strings.Join(reported, "\n"), tc.want)
			for _, text := range append(reported, logger.all()) {
				assert.NotContains(t, text, secret)
			}
		})
	}
}

// TestAWSSigV4CredentialFailure_RetriedOnlyWhenTransient: a persistent aws_sigv4 connect
// retries a credential failure a later attempt can get past (the credential endpoint
// answering 5xx) and then connects, and fails at once on one that repeats (the endpoint
// answering 403), without retrying it. The endpoint's answer, which carries a secret,
// reaches neither the error, nor a log line, nor last_failure.
func TestAWSSigV4CredentialFailure_RetriedOnlyWhenTransient(t *testing.T) {
	const secret = "credential-cause-secret-0123456789"
	s := server.NewMCPServer("sigv4-upstream", "1.0.0", server.WithToolCapabilities(true))
	s.AddTool(mcpgo.NewTool("echo", mcpgo.WithDescription("echo")), func(context.Context, mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
		return mcpgo.NewToolResultText("ok"), nil
	})
	upstream := httptest.NewServer(server.NewStreamableHTTPServer(s))
	t.Cleanup(upstream.Close)

	// credentialEndpoint answers status, with a secret in its body, while failing reports
	// true, and serves credentials after that; it returns the server and its request count.
	credentialEndpoint := func(t *testing.T, status int, failing func() bool) (*httptest.Server, *atomic.Int64) {
		var hits atomic.Int64
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			if failing() {
				w.WriteHeader(status)
				_, _ = io.WriteString(w, `{"code":"`+secret+`","message":"token `+secret+`"}`)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"AccessKeyId":"AKIDCONTAINER","SecretAccessKey":"container-secret","Token":"container-token","Expiration":"`+time.Now().Add(time.Hour).UTC().Format(time.RFC3339)+`"}`)
		}))
		t.Cleanup(srv.Close)
		return srv, &hits
	}
	add := func(t *testing.T, id, region, endpoint string, logger *recordingLogger) (*MCPManager, error) {
		withStaticAWSEnv(t)
		t.Setenv("AWS_ACCESS_KEY_ID", "")
		t.Setenv("AWS_SECRET_ACCESS_KEY", "")
		t.Setenv("AWS_CONTAINER_CREDENTIALS_FULL_URI", endpoint)
		config := &schemas.MCPClientConfig{
			ID: "client-" + id, Name: strings.ReplaceAll(id, "-", "_"),
			AuthType: schemas.MCPAuthTypeAWSSigV4, ConnectionType: schemas.MCPConnectionTypeHTTP, ConnectionString: schemas.NewSecretVar(upstream.URL + "/mcp"),
			NeedsSessionStickiness: schemas.Ptr(true), ToolsToExecute: schemas.WhiteList{"*"},
			AWSSigV4: &schemas.MCPAWSSigV4Config{Region: schemas.NewSecretVar(region)},
		}
		m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(config), nil, logger, nil)
		err := m.AddClient(context.Background(), config.ID)
		t.Cleanup(func() { _ = m.RemoveClient(config.ID) })
		return m, err
	}

	// The signer caches credentials per region, so every run gets a region of its own.
	run := time.Now().UnixNano() % 1_000_000
	t.Run("transient failure is retried, then connects", func(t *testing.T) {
		logger := &recordingLogger{}
		// The endpoint recovers once the connect has scheduled a retry of the failed fetch.
		endpoint, _ := credentialEndpoint(t, http.StatusInternalServerError, func() bool { return !strings.Contains(logger.all(), "retrying after") })
		m, err := add(t, "cred-transient", fmt.Sprintf("us-mcp-test-%d1", run), endpoint.URL, logger)
		require.NoError(t, err)
		state, ok := snapshotClientState(m, "client-cred-transient")
		require.True(t, ok)
		assert.Equal(t, schemas.MCPConnectionStateHealthy, state.State)
		assert.Contains(t, logger.all(), "retrying after")
		assert.NotContains(t, logger.all(), secret)
	})
	t.Run("permanent failure is not retried", func(t *testing.T) {
		logger := &recordingLogger{}
		endpoint, _ := credentialEndpoint(t, http.StatusForbidden, func() bool { return true })
		region := fmt.Sprintf("us-mcp-test-%d2", run)
		m, err := add(t, "cred-permanent", region, endpoint.URL, logger)
		reported := []string{logger.all()}
		if err != nil {
			reported = append(reported, err.Error())
		}
		if state, ok := snapshotClientState(m, "client-cred-permanent"); ok && state.LastFailure != nil {
			reported = append(reported, state.LastFailure.Message)
		}
		require.Error(t, err)
		assert.Contains(t, err.Error(), awsauth.ErrAWSSigV4Credentials.Error()+" for region "+region)
		assert.Contains(t, logger.all(), "permanent error (not retrying)")
		assert.NotContains(t, logger.all(), "retrying after", "a 403 from the credential endpoint is not retried")
		for _, text := range reported {
			assert.NotContains(t, text, secret)
		}
	})
}

// TestSetClientDiscovery_ReplacesStaleTools pins SetClientDiscovery' replace
// semantics: every caller passes a complete discovery result, so a tool the
// upstream removed between discoveries must disappear from the in-memory
// ToolMap. The old merge behavior kept such tools alive in memory (and on
// the hosted MCP surface, which serves from ToolMap) while the DB, persisted
// from the passed-in set via the tools-change callback, had already dropped
// them.
func TestSetClientDiscovery_ReplacesStaleTools(t *testing.T) {
	m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), nil, nil, nil)
	config := &schemas.MCPClientConfig{ID: "client-replace-tools", Name: "replace-tools-client"}

	putClient(m, &schemas.MCPClientState{
		Name:            config.Name,
		ExecutionConfig: config,
		State:           schemas.MCPConnectionStateHealthy,
	})
	m.discoveryStore.SetDiscovery(context.Background(), config, &schemas.MCPDiscovery{
		Tools: map[string]schemas.ChatTool{"replace-tools-client-removed": {}},
	})

	m.SetClientDiscovery(config.ID, &schemas.MCPDiscovery{Tools: map[string]schemas.ChatTool{"replace-tools-client-kept": {}}})

	state, _ := snapshotClientState(m, config.ID)
	assert.Contains(t, state.ToolMap, "replace-tools-client-kept")
	assert.NotContains(t, state.ToolMap, "replace-tools-client-removed", "a tool absent from the fresh discovery result must not survive in memory")
}

// TestSetClientDiscovery_MovesTheGenerationOfAPerCallClientOnly: installing a
// discovery moves the generation of a per-call client, which drops a check
// still in flight, and leaves a sticky client's alone while it has no
// connection, since only a dial or a teardown moves that one.
func TestSetClientDiscovery_MovesTheGenerationOfAPerCallClientOnly(t *testing.T) {
	for _, tc := range []struct {
		name   string
		sticky bool
		want   uint64
	}{
		{name: "per-call client", sticky: false, want: 8},
		{name: "sticky client without a connection", sticky: true, want: 7},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), nil, nil, nil)
			config := &schemas.MCPClientConfig{
				ID:               "client-generation",
				Name:             "generation",
				AuthType:         schemas.MCPAuthTypeHeaders,
				ConnectionType:   schemas.MCPConnectionTypeHTTP,
				ConnectionString: schemas.NewSecretVar("http://127.0.0.1:1/mcp"),
			}
			if tc.sticky {
				config.NeedsSessionStickiness = schemas.Ptr(true)
			}
			require.Equal(t, !tc.sticky, m.RequiresPerCallConnection(config))
			putClient(m, &schemas.MCPClientState{
				Name:            config.Name,
				ExecutionConfig: config,
				State:           schemas.MCPConnectionStateUnstable,
				ConnGeneration:  7,
			})

			m.SetClientDiscovery(config.ID, &schemas.MCPDiscovery{Tools: map[string]schemas.ChatTool{"generation-echo": {}}})

			m.mu.RLock()
			got := m.clientMap[config.ID].ConnGeneration
			m.mu.RUnlock()
			assert.Equal(t, tc.want, got)
			assert.Contains(t, storedTools(m, config.ID), "generation-echo", "the discovery is installed either way")
		})
	}
}

// TestUpdateClientCredentials_PerCallSharedOAuth_DiscoveryFailureFailsUpdate
// pins the strict half of the same symmetry: a sticky reconnect whose
// tools/list fails is a failed reconnect, so a per-call refresh whose
// discovery fails must fail the update with a real error, not the
// not-applicable sentinel; the periodic checker retries on its own cadence
// afterwards. No OAuth provider is configured here, so resolving the shared
// credential for discovery fails deterministically.
func TestUpdateClientCredentials_PerCallSharedOAuth_DiscoveryFailureFailsUpdate(t *testing.T) {
	m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), nil, nil, nil)
	config := &schemas.MCPClientConfig{
		ID:             "client-shared-percall",
		Name:           "shared-percall-client",
		AuthType:       schemas.MCPAuthTypeOauth,
		ConnectionType: schemas.MCPConnectionTypeHTTP,
		// NeedsSessionStickiness left nil on purpose: the default value.
	}

	putClient(m, &schemas.MCPClientState{
		Name:            config.Name,
		ExecutionConfig: config,
		State:           schemas.MCPConnectionStateHealthy,
	})

	err := m.UpdateClientCredentials(config.ID)
	require.Error(t, err)
	assert.False(t, errors.Is(err, schemas.ErrMCPReconnectNotApplicable), "a failed tool refresh is a real failure, not the not-applicable no-op")
	assert.Contains(t, err.Error(), "tool discovery")
}

// TestUpdateClientCredentials_PerCallPerUser_ReturnsReconnectNotApplicable
// pins that per-user auth types keep the not-applicable sentinel: the
// credentials updated through here are never the retained admin discovery
// credential (the admin-verify paths own that flow and re-discover
// themselves), so there is genuinely nothing to refresh.
func TestUpdateClientCredentials_PerCallPerUser_ReturnsReconnectNotApplicable(t *testing.T) {
	m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), nil, nil, nil)
	config := &schemas.MCPClientConfig{
		ID:             "client-per-user-creds",
		Name:           "per-user-creds-client",
		AuthType:       schemas.MCPAuthTypePerUserOauth,
		ConnectionType: schemas.MCPConnectionTypeHTTP,
	}

	putClient(m, &schemas.MCPClientState{
		Name:            config.Name,
		ExecutionConfig: config,
		State:           schemas.MCPConnectionStateHealthy,
	})

	err := m.UpdateClientCredentials(config.ID)
	require.Error(t, err)
	assert.True(t, errors.Is(err, schemas.ErrMCPReconnectNotApplicable))
}

// TestUpdateClientCredentials_PerCallShared_Disabled_SkipsRefresh pins the
// Disabled guard on the per-call refresh: SetClientDiscovery forces a client
// back to Healthy, so a disabled client must keep the sentinel (the fresh
// credential is picked up when the client is re-enabled, which runs its own
// discovery) rather than get resurrected by a credential update.
func TestUpdateClientCredentials_PerCallShared_Disabled_SkipsRefresh(t *testing.T) {
	m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), nil, nil, nil)
	config := &schemas.MCPClientConfig{
		ID:             "client-shared-percall-disabled",
		Name:           "shared-percall-client-disabled",
		AuthType:       schemas.MCPAuthTypeOauth,
		ConnectionType: schemas.MCPConnectionTypeHTTP,
	}

	putClient(m, &schemas.MCPClientState{
		Name:            config.Name,
		ExecutionConfig: config,
		State:           schemas.MCPConnectionStateDisabled,
	})

	err := m.UpdateClientCredentials(config.ID)
	require.Error(t, err)
	assert.True(t, errors.Is(err, schemas.ErrMCPReconnectNotApplicable))

	state, _ := snapshotClientState(m, config.ID)
	assert.Equal(t, schemas.MCPConnectionStateDisabled, state.State, "a credential update must not resurrect a disabled client")
}

// TestUpdateClientCredentials_PerCallSharedOAuth_PendingVerification_LeavesThatState
// pins the second half of the same bug report: a per-call shared-OAuth
// client's FIRST connection (still in PendingVerification — e.g. a
// config.json-bootstrapped client whose admin just completed the OAuth
// browser flow) must not be treated as "nothing to do" the way an
// already-Healthy per-call client's reauthorize is. Skipping the transition
// left the client permanently stuck showing pending_verification in the UI
// (with no way to retry, since the pending OAuth stash this endpoint
// requires is already cleared by the caller) until a restart re-ran
// AddClient from scratch and performed the transition correctly. No OAuth
// provider is configured here, so the first discovery fails and the client
// leaves pending_verification as Unstable, with that failure recorded.
func TestUpdateClientCredentials_PerCallSharedOAuth_PendingVerification_LeavesThatState(t *testing.T) {
	m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), nil, nil, nil)
	config := &schemas.MCPClientConfig{
		ID:             "client-pending-percall",
		Name:           "pending-percall-client",
		AuthType:       schemas.MCPAuthTypeOauth,
		ConnectionType: schemas.MCPConnectionTypeHTTP,
	}

	putClient(m, &schemas.MCPClientState{
		Name:            config.Name,
		ExecutionConfig: config,
		State:           schemas.MCPConnectionStatePendingVerification,
	})

	err := m.UpdateClientCredentials(config.ID)
	require.NoError(t, err, "the first connection out of pending_verification must succeed, not report not-applicable")

	m.mu.RLock()
	state := *m.clientMap[config.ID]
	m.mu.RUnlock()
	assert.Equal(t, schemas.MCPConnectionStateUnstable, state.State, "must transition out of pending_verification, mirroring AddClient's own per-call setup")
	require.NotNil(t, state.LastFailure)
	assert.Equal(t, schemas.MCPConnectionFailureStageToolDiscovery, state.LastFailure.Stage)

	// Without a connection checker, nothing would ever discover this
	// client's tools afterward (no persistent Conn, and no stored discovery
	// for a client completing its first connection here); see
	// TestAddClient_PerCallConnection_StartsConnectionChecker for the
	// AddClient-side counterpart of this same fix.
	m.checkerManager.mu.RLock()
	_, hasChecker := m.checkerManager.checkers[config.ID]
	m.checkerManager.mu.RUnlock()
	assert.True(t, hasChecker, "must start a connection checker so tools actually get discovered")

	// A second call, now that the client has left pending_verification, is the
	// plain reauthorize case: it must attempt a synchronous tool refresh with the
	// updated credential rather than report not-applicable. No OAuth
	// provider is configured here, so resolving the credential for that
	// discovery fails, and the failure must surface as a real error (not
	// the sentinel).
	err = m.UpdateClientCredentials(config.ID)
	require.Error(t, err)
	assert.False(t, errors.Is(err, schemas.ErrMCPReconnectNotApplicable))
	assert.Contains(t, err.Error(), "tool discovery")
}

// TestUpdateClientCredentials_PerCallSharedType_PendingVerification_DiscoversToolsSynchronously
// pins the second half of the same bug report: a connection checker alone
// is not enough, because ClientConnectionChecker.Start uses the SLOW
// healthyInterval (not the fast Unstable one) for a client that already
// starts Healthy — so without a synchronous first discovery pass, a shared
// oauth/headers/none per-call client completing OAuth/verification here
// would sit at Healthy/0-tools for up to healthyInterval before its first
// real check ever ran.
func TestUpdateClientCredentials_PerCallSharedType_PendingVerification_DiscoversToolsSynchronously(t *testing.T) {
	ts, _ := buildAdminDiscoveryHTTPServer(t)

	m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), nil, nil, nil)
	config := &schemas.MCPClientConfig{
		ID:               "client-pending-percall-sync",
		Name:             "pending-percall-client-sync",
		AuthType:         schemas.MCPAuthTypeHeaders,
		ConnectionType:   schemas.MCPConnectionTypeHTTP,
		ConnectionString: schemas.NewSecretVar(ts.URL),
		Headers:          map[string]schemas.SecretVar{"Authorization": *schemas.NewSecretVar("Bearer shared-update-token")},
	}

	putClient(m, &schemas.MCPClientState{
		Name:            config.Name,
		ExecutionConfig: config,
		State:           schemas.MCPConnectionStatePendingVerification,
	})

	err := m.UpdateClientCredentials(config.ID)
	require.NoError(t, err)

	state, _ := snapshotClientState(m, config.ID)
	assert.Equal(t, schemas.MCPConnectionStateHealthy, state.State)
	assert.Contains(t, state.ToolMap, "pending-percall-client-sync-echo", "tools must be discovered synchronously, not deferred entirely to the periodic checker")
}

// TestUpdateClientCredentials_PerCallSharedType_PendingVerification_FailedFirstDiscoveryIsUnstable:
// a per-call client completing its first connection here whose first discovery
// fails is recorded as Unstable at the tool_discovery stage, as AddClient's
// per-call branch records it, rather than reported Healthy with no tools.
func TestUpdateClientCredentials_PerCallSharedType_PendingVerification_FailedFirstDiscoveryIsUnstable(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(ts.Close)

	m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), nil, &MockLogger{}, nil)
	t.Cleanup(func() { _ = m.Cleanup() })
	config := &schemas.MCPClientConfig{
		ID:               "client-pending-percall-failed",
		Name:             "pending-percall-client-failed",
		AuthType:         schemas.MCPAuthTypeHeaders,
		ConnectionType:   schemas.MCPConnectionTypeHTTP,
		ConnectionString: schemas.NewSecretVar(ts.URL),
		Headers:          map[string]schemas.SecretVar{"Authorization": *schemas.NewSecretVar("Bearer BAD")},
	}

	putClient(m, &schemas.MCPClientState{
		Name:            config.Name,
		ExecutionConfig: config,
		State:           schemas.MCPConnectionStatePendingVerification,
	})

	require.NoError(t, m.UpdateClientCredentials(config.ID))

	m.mu.RLock()
	state := *m.clientMap[config.ID]
	m.mu.RUnlock()
	assert.Equal(t, schemas.MCPConnectionStateUnstable, state.State)
	require.NotNil(t, state.LastFailure)
	assert.Equal(t, schemas.MCPConnectionFailureStageToolDiscovery, state.LastFailure.Stage)
	snapshot, _ := snapshotClientState(m, config.ID)
	assert.Empty(t, snapshot.ToolMap)
}

// TestReconnectClient_PerCallSharedOAuth_ReturnsReconnectNotApplicable pins
// the same message-wording bug as TestUpdateClientCredentials's sibling:
// ReconnectClient's per-call guard used to unconditionally say "per-user
// auth clients", even though RequiresPerCallConnection is also true for a
// genuinely shared oauth/headers client running per-call via
// needs_session_stickiness nil/false. The sentinel was always correct; only
// the message text was misleading for this case.
func TestReconnectClient_PerCallSharedOAuth_ReturnsReconnectNotApplicable(t *testing.T) {
	m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), nil, nil, nil)
	config := &schemas.MCPClientConfig{
		ID:             "client-shared-percall-reconnect",
		Name:           "shared-percall-client-reconnect",
		AuthType:       schemas.MCPAuthTypeOauth,
		ConnectionType: schemas.MCPConnectionTypeHTTP,
		// NeedsSessionStickiness left nil on purpose: the default value.
	}

	putClient(m, &schemas.MCPClientState{
		Name:            config.Name,
		ExecutionConfig: config,
		State:           schemas.MCPConnectionStateHealthy,
	})

	err := m.ReconnectClient(config.ID)
	require.Error(t, err)
	assert.True(t, errors.Is(err, schemas.ErrMCPReconnectNotApplicable))
	assert.NotContains(t, err.Error(), "per-user", "a genuinely shared client must not be told it's a per-user auth client")
}

// TestCloseAndMarkNeedsReauth_PerCallSharedOAuth_ReturnsReconnectNotApplicable
// is the CloseAndMarkNeedsReauth counterpart of the same message-wording fix.
func TestCloseAndMarkNeedsReauth_PerCallSharedOAuth_ReturnsReconnectNotApplicable(t *testing.T) {
	m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), nil, nil, nil)
	config := &schemas.MCPClientConfig{
		ID:             "client-shared-percall-close",
		Name:           "shared-percall-client-close",
		AuthType:       schemas.MCPAuthTypeOauth,
		ConnectionType: schemas.MCPConnectionTypeHTTP,
	}

	putClient(m, &schemas.MCPClientState{
		Name:            config.Name,
		ExecutionConfig: config,
		State:           schemas.MCPConnectionStateHealthy,
	})

	err := m.CloseAndMarkNeedsReauth(config.ID)
	require.Error(t, err)
	assert.True(t, errors.Is(err, schemas.ErrMCPReconnectNotApplicable))
	assert.NotContains(t, err.Error(), "per-user", "a genuinely shared client must not be told it's a per-user auth client")
}

// TestBuildTLSHTTPClientNeverFallsBackToUnguardedDefault proves buildTLSHTTPClient
// always returns a non-nil client (with or without TLS configured) so callers
// never fall back to the mcp-go library's own default HTTP client, which
// carries no dial guard at all.
func TestBuildTLSHTTPClientNeverFallsBackToUnguardedDefault(t *testing.T) {
	for _, tlsCfg := range []*schemas.MCPTLSConfig{nil, {InsecureSkipVerify: true}} {
		httpClient, err := (&MCPManager{logger: defaultLogger}).buildTLSHTTPClient(&schemas.MCPClientConfig{TLSConfig: tlsCfg})
		require.NoError(t, err)
		require.NotNil(t, httpClient)

		transport, ok := httpClient.Transport.(*http.Transport)
		require.True(t, ok)
		require.NotNil(t, transport.DialContext)
	}
}

// withStaticAWSEnv points the default AWS credential chain at environment keys only.
func withStaticAWSEnv(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	for k, v := range map[string]string{
		"AWS_ACCESS_KEY_ID":                  "AKIDMCPTEST",
		"AWS_SECRET_ACCESS_KEY":              "secret",
		"AWS_SESSION_TOKEN":                  "",
		"AWS_PROFILE":                        "",
		"AWS_ROLE_ARN":                       "",
		"AWS_WEB_IDENTITY_TOKEN_FILE":        "",
		"AWS_CONFIG_FILE":                    dir + "/config",
		"AWS_SHARED_CREDENTIALS_FILE":        dir + "/credentials",
		"AWS_EC2_METADATA_DISABLED":          "true",
		"AWS_CONTAINER_CREDENTIALS_FULL_URI": "",
		// The SDK checks the relative URI before the full one; the rest are older names it still reads.
		"AWS_CONTAINER_CREDENTIALS_RELATIVE_URI": "",
		"AWS_CONTAINER_AUTHORIZATION_TOKEN":      "",
		"AWS_CONTAINER_AUTHORIZATION_TOKEN_FILE": "",
		"AWS_ACCESS_KEY":                         "",
		"AWS_SECRET_KEY":                         "",
		"AWS_DEFAULT_PROFILE":                    "",
	} {
		t.Setenv(k, v)
	}
}

// authorizationSeenBy sends one request through httpClient and returns the
// Authorization header the server received.
func authorizationSeenBy(t *testing.T, httpClient *http.Client) string {
	t.Helper()
	serverURL, seen := authorizationRecorder(t)
	return seen(httpClient, serverURL)
}

// authorizationRecorder starts a server and returns its /mcp URL and a function that
// sends one request through a client to a URL and returns the Authorization header the
// server received.
func authorizationRecorder(t *testing.T) (string, func(*http.Client, string) string) {
	t.Helper()
	got := make(chan string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got <- r.Header.Get("Authorization")
	}))
	t.Cleanup(server.Close)
	return server.URL + "/mcp", func(httpClient *http.Client, target string) string {
		t.Helper()
		resp, err := httpClient.Post(target, "application/json", strings.NewReader(`{}`))
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		return <-got
	}
}

// TestBuildTLSHTTPClient_SignsOnlyAWSSigV4Clients: an aws_sigv4 client's requests
// are SigV4-signed for its region and service; every other auth type's client is
// unchanged, and an aws_sigv4 client with no block is refused rather than left
// to send unsigned requests.
func TestBuildTLSHTTPClient_SignsOnlyAWSSigV4Clients(t *testing.T) {
	withStaticAWSEnv(t)
	m := &MCPManager{logger: defaultLogger}

	serverURL, seen := authorizationRecorder(t)
	signed, err := m.buildTLSHTTPClient(&schemas.MCPClientConfig{
		Name: "gateway", AuthType: schemas.MCPAuthTypeAWSSigV4, ConnectionType: schemas.MCPConnectionTypeHTTP,
		ConnectionString: schemas.NewSecretVar(serverURL),
		AWSSigV4:         &schemas.MCPAWSSigV4Config{Region: schemas.NewSecretVar("us-mcp-test-1"), Service: "execute-api"},
	})
	require.NoError(t, err)
	auth := seen(signed, serverURL)
	assert.True(t, strings.HasPrefix(auth, "AWS4-HMAC-SHA256 Credential=AKIDMCPTEST/"), auth)
	assert.Contains(t, auth, "/us-mcp-test-1/execute-api/aws4_request")

	for _, authType := range []schemas.MCPAuthType{schemas.MCPAuthTypeNone, schemas.MCPAuthTypeHeaders, schemas.MCPAuthTypeClientCredentials} {
		// A stray block on another auth type is ignored, never signed with.
		plain, err := m.buildTLSHTTPClient(&schemas.MCPClientConfig{AuthType: authType, AWSSigV4: &schemas.AWSSigV4Config{Region: schemas.NewSecretVar("us-east-1")}})
		require.NoError(t, err)
		_, isPlain := plain.Transport.(*http.Transport)
		assert.True(t, isPlain, "auth type %s must not sign", authType)
		assert.Empty(t, authorizationSeenBy(t, plain))
	}

	_, err = m.buildTLSHTTPClient(&schemas.MCPClientConfig{Name: "gateway", AuthType: schemas.MCPAuthTypeAWSSigV4})
	require.ErrorContains(t, err, "aws_sigv4 is required for aws_sigv4 auth type in client 'gateway'")

	// An MCP connection's signer is pinned to its server's origin, so it needs one.
	_, err = m.buildTLSHTTPClient(&schemas.MCPClientConfig{Name: "gateway", AuthType: schemas.MCPAuthTypeAWSSigV4, ConnectionType: schemas.MCPConnectionTypeSSE,
		AWSSigV4: &schemas.MCPAWSSigV4Config{Region: schemas.NewSecretVar("us-mcp-test-1")}})
	require.ErrorContains(t, err, "the MCP server URL must be an absolute http or https URL in client 'gateway'")
}

// TestCreateOpenAPIConnection_AWSSigV4SpecFetchUnsigned: an openapi aws_sigv4
// client signs its upstream API calls, but the spec URL gets the unsigned client,
// so Bifrost's AWS identity never reaches a host that only serves the document.
func TestCreateOpenAPIConnection_AWSSigV4SpecFetchUnsigned(t *testing.T) {
	withStaticAWSEnv(t)
	var deps atomic.Pointer[schemas.InProcessServerDeps]
	factory := func(_ context.Context, _ *schemas.MCPClientConfig, d schemas.InProcessServerDeps) (*server.MCPServer, error) {
		deps.Store(&d)
		return server.NewMCPServer("stub-openapi", "1.0.0"), nil
	}
	m := NewMCPManager(context.Background(), schemas.MCPConfig{InProcessServerFactory: factory}, nil, nil, &MockLogger{}, nil)

	config := &schemas.MCPClientConfig{
		ID: "api", Name: "api_gateway", ConnectionType: schemas.MCPConnectionTypeOpenAPI,
		AuthType:      schemas.MCPAuthTypeAWSSigV4,
		AWSSigV4:      &schemas.AWSSigV4Config{Region: schemas.NewSecretVar("us-mcp-test-2"), Service: "execute-api"},
		OpenAPIConfig: &schemas.MCPOpenAPIConfig{Spec: "{}"},
	}
	conn, _, err := m.createOpenAPIConnection(context.Background(), config, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	got := deps.Load()
	require.NotNil(t, got)
	assert.Contains(t, authorizationSeenBy(t, got.HTTPClient), "/us-mcp-test-2/execute-api/aws4_request")
	require.NotNil(t, got.SpecHTTPClient)
	assert.Empty(t, authorizationSeenBy(t, got.SpecHTTPClient))

	// Without signing, the spec and the API share one client.
	config.AuthType, config.AWSSigV4 = schemas.MCPAuthTypeHeaders, nil
	conn, _, err = m.createOpenAPIConnection(context.Background(), config, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	got = deps.Load()
	assert.Same(t, got.HTTPClient, got.SpecHTTPClient)
}

// TestBuildTLSHTTPClientBlocksLinkLocal proves the dial-time guard refuses
// link-local destinations (including the 169.254.169.254 cloud metadata
// endpoint) - the one class of target with no legitimate MCP use case under
// any deployment topology, authenticated or not.
func TestBuildTLSHTTPClientBlocksLinkLocal(t *testing.T) {
	httpClient, err := (&MCPManager{logger: defaultLogger}).buildTLSHTTPClient(&schemas.MCPClientConfig{})
	require.NoError(t, err)
	transport := httpClient.Transport.(*http.Transport)

	_, err = transport.DialContext(context.Background(), "tcp", "169.254.169.254:80")
	require.Error(t, err)
	require.Contains(t, err.Error(), "blocked connection to link-local address")
}

// TestBuildTLSHTTPClientAllowsLoopback proves loopback MCP servers keep
// working: connecting to a local MCP tool server on the same host is the
// documented primary HTTP-client use case
// (docs/mcp/connecting-to-servers.mdx), so the dial-time guard here must not
// reject it. The unauthenticated-caller case is refused earlier, at the HTTP
// handler layer (rejectPrivateMCPTargetIfAuthBypassed), not here.
func TestBuildTLSHTTPClientAllowsLoopback(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() {
		if err := ln.Close(); err != nil {
			t.Errorf("failed to close test listener: %v", err)
		}
	})
	// The accepted server side is handed back to the test body so both ends are closed, and
	// their Close results checked, on the test goroutine rather than after it may have ended.
	accepted := make(chan net.Conn, 1)
	go func() {
		if conn, err := ln.Accept(); err == nil {
			accepted <- conn
		}
	}()

	httpClient, err := (&MCPManager{logger: defaultLogger}).buildTLSHTTPClient(&schemas.MCPClientConfig{})
	require.NoError(t, err)
	transport := httpClient.Transport.(*http.Transport)

	conn, err := transport.DialContext(context.Background(), "tcp", ln.Addr().String())
	require.NoError(t, err)
	require.NoError(t, conn.Close())
	select {
	case server := <-accepted:
		require.NoError(t, server.Close())
	case <-time.After(5 * time.Second):
		t.Fatal("listener never accepted the dialed connection")
	}
}

// TestBuildTLSHTTPClientRedirectsStayOnRegisteredOrigin covers the client's
// redirect policy. A redirect within the origin the client was registered for
// is followed, and the configured headers travel with it. A redirect to any
// other origin is not followed: the 3xx response is handed back to the caller,
// so the headers configured for the registered server are never sent elsewhere.
// A plain http to https upgrade on the same host is the one cross-origin hop
// that is followed.
func TestBuildTLSHTTPClientRedirectsStayOnRegisteredOrigin(t *testing.T) {
	var otherHits atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		otherHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer other.Close()

	var finalKey atomic.Value
	registered := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/same":
			http.Redirect(w, r, "/final", http.StatusTemporaryRedirect)
		case "/cross":
			http.Redirect(w, r, other.URL+"/landing", http.StatusTemporaryRedirect)
		case "/final":
			finalKey.Store(r.Header.Get("X-Api-Key"))
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer registered.Close()

	httpClient, err := (&MCPManager{logger: defaultLogger}).buildTLSHTTPClient(&schemas.MCPClientConfig{})
	require.NoError(t, err)

	do := func(path string) *http.Response {
		req, err := http.NewRequest(http.MethodPost, registered.URL+path, strings.NewReader("{}"))
		require.NoError(t, err)
		req.Header.Set("X-Api-Key", "configured-value")
		resp, err := httpClient.Do(req)
		require.NoError(t, err)
		t.Cleanup(func() { _ = resp.Body.Close() })
		return resp
	}

	t.Run("same origin is followed", func(t *testing.T) {
		resp := do("/same")
		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Equal(t, "configured-value", finalKey.Load())
	})

	t.Run("another origin is not followed", func(t *testing.T) {
		resp := do("/cross")
		assert.Equal(t, http.StatusTemporaryRedirect, resp.StatusCode)
		assert.Zero(t, otherHits.Load())
	})

	t.Run("policy", func(t *testing.T) {
		mustReq := func(raw string) *http.Request {
			u, err := url.Parse(raw)
			require.NoError(t, err)
			return &http.Request{URL: u}
		}
		first := mustReq("http://mcp.example.com/mcp")
		assert.NoError(t, mcpCheckRedirect(mustReq("http://mcp.example.com/mcp/"), []*http.Request{first}))
		assert.NoError(t, mcpCheckRedirect(mustReq("https://mcp.example.com/mcp"), []*http.Request{first}))
		assert.ErrorIs(t, mcpCheckRedirect(mustReq("http://mcp.example.com:8080/mcp"), []*http.Request{first}), http.ErrUseLastResponse)
		assert.ErrorIs(t, mcpCheckRedirect(mustReq("https://other.example.com/mcp"), []*http.Request{first}), http.ErrUseLastResponse)
		assert.ErrorIs(t, mcpCheckRedirect(mustReq("http://mcp.example.com/mcp"), []*http.Request{mustReq("https://mcp.example.com/mcp")}), http.ErrUseLastResponse)
		// An omitted port is the scheme's default, so naming it changes nothing.
		explicit := mustReq("https://mcp.example.com:443/mcp")
		assert.NoError(t, mcpCheckRedirect(mustReq("https://mcp.example.com/mcp/"), []*http.Request{explicit}))
		assert.NoError(t, mcpCheckRedirect(mustReq("https://MCP.example.com:443/mcp/"), []*http.Request{mustReq("https://mcp.example.com/mcp")}))
		assert.NoError(t, mcpCheckRedirect(mustReq("https://mcp.example.com:443/mcp"), []*http.Request{mustReq("http://mcp.example.com:80/mcp")}))
		assert.ErrorIs(t, mcpCheckRedirect(mustReq("https://mcp.example.com:8443/mcp"), []*http.Request{first}), http.ErrUseLastResponse)
		assert.ErrorIs(t, mcpCheckRedirect(mustReq("https://mcp.example.com/mcp"), []*http.Request{mustReq("http://mcp.example.com:8080/mcp")}), http.ErrUseLastResponse)
		// Hostnames match by their ASCII form only: letters that merely fold together are different hosts.
		assert.ErrorIs(t, mcpCheckRedirect(mustReq("https://σ.example.com/mcp"), []*http.Request{mustReq("https://ς.example.com/mcp")}), http.ErrUseLastResponse)

		// via holds one entry per request already made, so the Nth redirect arrives with N entries.
		hops := func(n int) []*http.Request {
			via := make([]*http.Request, n)
			for i := range via {
				via[i] = first
			}
			return via
		}
		assert.NoError(t, mcpCheckRedirect(mustReq("http://mcp.example.com/again"), hops(mcpMaxRedirects)), "the fifth redirect is followed")
		assert.ErrorIs(t, mcpCheckRedirect(mustReq("http://mcp.example.com/again"), hops(mcpMaxRedirects+1)), http.ErrUseLastResponse, "the sixth is not")
	})
}

// TestBuildTLSHTTPClientRoutesThroughConfiguredProxy proves the client honors
// the transport's proxy selector for a permitted destination, which is what a
// deployment with no direct egress depends on: the request must reach the
// proxy, and the destination must never be dialed directly. This is the
// behavior core v1.8.5 through v1.9.1 broke by nulling the selector.
//
// The proxy is injected by swapping DefaultTransport.Proxy rather than via
// HTTP_PROXY, because ProxyFromEnvironment reads the environment once per
// process and would not see a t.Setenv made after any earlier test used it.
// Every test here that touches DefaultTransport.Proxy therefore stays
// sequential (no t.Parallel) and restores the original selector on cleanup.
func TestBuildTLSHTTPClientRoutesThroughConfiguredProxy(t *testing.T) {
	// The destination must never see a connection: with a proxy selected,
	// only the proxy may be dialed.
	targetLn, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() {
		if err := targetLn.Close(); err != nil {
			t.Errorf("failed to close destination listener: %v", err)
		}
	})
	var targetHits atomic.Int32
	go func() {
		for {
			conn, err := targetLn.Accept()
			if err != nil {
				return
			}
			targetHits.Add(1)
			_ = conn.Close()
		}
	}()

	// A minimal proxy: records what it was asked for, answers a plain-HTTP
	// absolute-URL request itself, and refuses a CONNECT, since tunnelling
	// TLS is not what this test is about; seeing the CONNECT is enough.
	var (
		proxyHits atomic.Int32
		mu        sync.Mutex
		lastReq   string
	)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits.Add(1)
		mu.Lock()
		lastReq = r.Method + " " + r.Host
		mu.Unlock()
		if r.Method == http.MethodConnect {
			http.Error(w, "no tunnel in this test", http.StatusBadGateway)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("via-proxy"))
	}))
	t.Cleanup(proxy.Close)
	proxyURL, err := url.Parse(proxy.URL)
	require.NoError(t, err)
	seen := func() string {
		mu.Lock()
		defer mu.Unlock()
		return lastReq
	}

	base, ok := http.DefaultTransport.(*http.Transport)
	require.True(t, ok)
	origProxy := base.Proxy
	base.Proxy = http.ProxyURL(proxyURL)
	t.Cleanup(func() { base.Proxy = origProxy })

	httpClient, err := (&MCPManager{logger: defaultLogger}).buildTLSHTTPClient(&schemas.MCPClientConfig{})
	require.NoError(t, err)
	httpClient.Timeout = 5 * time.Second
	target := targetLn.Addr().String()

	t.Run("http", func(t *testing.T) {
		resp, err := httpClient.Get("http://" + target + "/mcp")
		require.NoError(t, err)
		body, readErr := io.ReadAll(resp.Body)
		require.NoError(t, resp.Body.Close())
		require.NoError(t, readErr)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		require.Equal(t, "via-proxy", string(body), "the response must come from the proxy")
		require.Equal(t, "GET "+target, seen(), "the proxy must be asked for the MCP destination")
	})
	t.Run("https", func(t *testing.T) {
		resp, err := httpClient.Get("https://" + target + "/mcp")
		if resp != nil {
			require.NoError(t, resp.Body.Close())
		}
		require.Error(t, err, "the test proxy refuses tunnels, so the request must fail at the proxy")
		require.Equal(t, "CONNECT "+target, seen(), "an https destination must be tunnelled through the proxy")
	})
	require.Equal(t, int32(2), proxyHits.Load(), "one proxy request per scheme")
	require.Zero(t, targetHits.Load(), "with a proxy selected the destination must never be dialed directly")
}

// TestBuildTLSHTTPClientRefusesProxyingBlockedLiteral proves the dial-time
// guard cannot be sidestepped by a proxy. When a proxy is selected,
// http.Transport hands DialContext the proxy's address rather than the MCP
// destination, so PrivateNetworkDialContext alone would validate the proxy
// and let the proxy forward to the blocked target. The selector wrapper must
// refuse a blocked IP-literal destination (link-local, and the cloud metadata
// endpoints that live outside link-local) before the proxy is ever contacted.
func TestBuildTLSHTTPClientRefusesProxyingBlockedLiteral(t *testing.T) {
	proxyLn, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() {
		if err := proxyLn.Close(); err != nil {
			t.Errorf("failed to close proxy listener: %v", err)
		}
	})
	// Any accepted connection is itself the failure; its Close result is passed back to the
	// test body rather than reported from the goroutine, which may outlive the subtest.
	var proxyHits atomic.Int32
	proxyCloseErrs := make(chan error, 8)
	go func() {
		for {
			conn, err := proxyLn.Accept()
			if err != nil {
				return
			}
			proxyHits.Add(1)
			if err := conn.Close(); err != nil {
				select {
				case proxyCloseErrs <- err:
				default:
				}
			}
		}
	}()
	proxyURL, err := url.Parse("http://" + proxyLn.Addr().String())
	require.NoError(t, err)

	base, ok := http.DefaultTransport.(*http.Transport)
	require.True(t, ok)
	origProxy := base.Proxy
	base.Proxy = http.ProxyURL(proxyURL)
	t.Cleanup(func() { base.Proxy = origProxy })

	targets := []struct {
		host string
		want string
	}{
		{"169.254.169.254", "blocked connection to link-local address"},
		{"100.100.100.200", "blocked connection to cloud metadata endpoint"},
		{"[fd00:ec2::254]", "blocked connection to cloud metadata endpoint"},
	}
	for _, scheme := range []string{"http", "https"} {
		for _, tc := range targets {
			t.Run(scheme+"/"+tc.host, func(t *testing.T) {
				httpClient, err := (&MCPManager{logger: defaultLogger}).buildTLSHTTPClient(&schemas.MCPClientConfig{})
				require.NoError(t, err)
				httpClient.Timeout = 5 * time.Second

				resp, err := httpClient.Get(scheme + "://" + tc.host + "/latest/meta-data/")
				if resp != nil {
					require.NoError(t, resp.Body.Close())
				}
				require.Error(t, err, "a blocked MCP target must be refused even when a proxy is configured")
				require.Contains(t, err.Error(), tc.want,
					"the refusal must come from the destination policy, not from the proxy")
				require.Zero(t, proxyHits.Load(), "the configured proxy must never be contacted for a guarded MCP request")
				select {
				case closeErr := <-proxyCloseErrs:
					t.Errorf("failed to close a proxy-side connection: %v", closeErr)
				default:
				}
			})
		}
	}
}

// TestBuildTLSHTTPClientProxiedHostnameNeedsNoLocalDNS proves a proxied
// request is handed to the proxy with its hostname unresolved. A proxy-only
// deployment resolves public names at the proxy, not on the Bifrost host, so
// the selector must not resolve locally: the target here is under .invalid
// (RFC 6761, guaranteed not to resolve) and the request must still reach the
// proxy and succeed.
func TestBuildTLSHTTPClientProxiedHostnameNeedsNoLocalDNS(t *testing.T) {
	var (
		mu      sync.Mutex
		lastReq string
	)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		lastReq = r.Method + " " + r.Host
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("via-proxy"))
	}))
	t.Cleanup(proxy.Close)
	proxyURL, err := url.Parse(proxy.URL)
	require.NoError(t, err)

	base, ok := http.DefaultTransport.(*http.Transport)
	require.True(t, ok)
	origProxy := base.Proxy
	base.Proxy = http.ProxyURL(proxyURL)
	t.Cleanup(func() { base.Proxy = origProxy })

	httpClient, err := (&MCPManager{logger: defaultLogger}).buildTLSHTTPClient(&schemas.MCPClientConfig{})
	require.NoError(t, err)
	httpClient.Timeout = 5 * time.Second

	resp, err := httpClient.Get("http://mcp.invalid/mcp")
	require.NoError(t, err, "a hostname the host cannot resolve must still be sent to the proxy")
	body, readErr := io.ReadAll(resp.Body)
	require.NoError(t, resp.Body.Close())
	require.NoError(t, readErr)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, "via-proxy", string(body))
	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, "GET mcp.invalid", lastReq, "the proxy must receive the original hostname")
}

// TestBuildTLSHTTPClientBypassedProxyDialsDirect covers the NO_PROXY shape: the
// selector is present but returns no proxy for the request, so the transport
// dials the destination itself and the dial-time guard is what applies. A
// loopback destination is reached directly and a link-local one is still
// blocked, exactly as when no proxy is configured at all.
func TestBuildTLSHTTPClientBypassedProxyDialsDirect(t *testing.T) {
	var targetHits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		targetHits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("direct"))
	}))
	t.Cleanup(target.Close)

	base, ok := http.DefaultTransport.(*http.Transport)
	require.True(t, ok)
	origProxy := base.Proxy
	base.Proxy = func(*http.Request) (*url.URL, error) { return nil, nil }
	t.Cleanup(func() { base.Proxy = origProxy })

	httpClient, err := (&MCPManager{logger: defaultLogger}).buildTLSHTTPClient(&schemas.MCPClientConfig{})
	require.NoError(t, err)
	httpClient.Timeout = 5 * time.Second

	resp, err := httpClient.Get(target.URL + "/mcp")
	require.NoError(t, err)
	body, readErr := io.ReadAll(resp.Body)
	require.NoError(t, resp.Body.Close())
	require.NoError(t, readErr)
	require.Equal(t, "direct", string(body))
	require.Equal(t, int32(1), targetHits.Load(), "a bypassed proxy means the destination is dialed directly")

	resp, err = httpClient.Get("http://169.254.169.254/latest/meta-data/")
	if resp != nil {
		require.NoError(t, resp.Body.Close())
	}
	require.Error(t, err)
	require.Contains(t, err.Error(), "blocked connection to link-local address",
		"on the direct path the dial-time guard still refuses link-local")
}

// TestMCPProxySelectorPassthrough pins the wrapper's two pass-through
// behaviors: a nil selector stays nil so a transport without one is unchanged,
// and an error from the wrapped selector is returned as-is.
func TestMCPProxySelectorPassthrough(t *testing.T) {
	require.Nil(t, mcpProxySelector(nil, false, net.DefaultResolver))

	wantErr := errors.New("selector failed")
	sel := mcpProxySelector(func(*http.Request) (*url.URL, error) { return nil, wantErr }, false, net.DefaultResolver)
	req, err := http.NewRequest(http.MethodGet, "http://127.0.0.1/mcp", nil)
	require.NoError(t, err)
	_, err = sel(req)
	require.ErrorIs(t, err, wantErr)
}

// mcpDialContext returns the DialContext buildTLSHTTPClient installed for
// config, so a test can exercise the dial-time policy without a transport.
func mcpDialContext(t *testing.T, config *schemas.MCPClientConfig) func(context.Context, string, string) (net.Conn, error) {
	t.Helper()
	httpClient, err := (&MCPManager{logger: &MockLogger{}}).buildTLSHTTPClient(config)
	require.NoError(t, err)
	switch tr := httpClient.Transport.(type) {
	case *http.Transport:
		return tr.DialContext
	case *network.ProxyAwareTransport:
		return tr.Direct.DialContext
	}
	t.Fatalf("unexpected transport %T", httpClient.Transport)
	return nil
}

// TestBuildTLSHTTPClientRequirePublicTargetRefusesPrivateAddresses pins the
// dial-time half of the unauthenticated-registration restriction: a client
// flagged RequirePublicTarget must refuse loopback and RFC1918 destinations on
// every dial, so a name that resolved publicly at registration and privately
// afterwards is still never connected to. An unflagged client keeps the
// documented ability to reach a local MCP server.
func TestBuildTLSHTTPClientRequirePublicTargetRefusesPrivateAddresses(t *testing.T) {
	local := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer local.Close()
	localAddr := local.Listener.Addr().String()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	strict := mcpDialContext(t, &schemas.MCPClientConfig{Name: "unauthenticated", RequirePublicTarget: true})
	for _, addr := range []string{localAddr, "10.0.0.1:443"} {
		conn, err := strict(ctx, "tcp", addr)
		if conn != nil {
			require.NoError(t, conn.Close())
		}
		require.Error(t, err, "flagged client dialed %s", addr)
		require.Contains(t, err.Error(), "blocked connection to non-public address", "dial to %s", addr)
	}

	permissive := mcpDialContext(t, &schemas.MCPClientConfig{Name: "admin"})
	conn, err := permissive(ctx, "tcp", localAddr)
	require.NoError(t, err, "an unflagged client must still reach a loopback MCP server")
	require.NoError(t, conn.Close())
}

// TestMCPProxySelectorRequirePublicTargetRefusesPrivateLiteral pins the
// proxied path for a flagged client: the dialer only sees the proxy there, so
// a private IP-literal destination has to be refused by the selector.
func TestMCPProxySelectorRequirePublicTargetRefusesPrivateLiteral(t *testing.T) {
	proxyURL, err := url.Parse("http://proxy.example:3128")
	require.NoError(t, err)
	next := func(*http.Request) (*url.URL, error) { return proxyURL, nil }

	req, err := http.NewRequest(http.MethodGet, "http://10.0.0.1/mcp", nil)
	require.NoError(t, err)

	_, err = mcpProxySelector(next, true, net.DefaultResolver)(req)
	require.Error(t, err)
	require.Contains(t, err.Error(), "blocked connection to non-public address")

	got, err := mcpProxySelector(next, false, net.DefaultResolver)(req)
	require.NoError(t, err, "an unflagged client may reach a private literal through the proxy")
	require.Equal(t, proxyURL, got)
}

// SetClientDiscovery carries the instructions from the same handshake that found the tools,
// and hands them to the discovery callback, which persists them so a per-call client can
// restore them after a restart.
func TestSetClientDiscoveryRecordsInstructionsForRestart(t *testing.T) {
	m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), nil, &MockLogger{}, nil)
	config := &schemas.MCPClientConfig{ID: "per-call", Name: "per-call", ToolsToExecute: []string{"*"}}
	putClient(m, &schemas.MCPClientState{Name: config.Name, ExecutionConfig: config})
	var persisted []string
	m.SetDiscoveryChangeCallback(func(_, _ string, discovery *schemas.MCPDiscovery) {
		persisted = append(persisted, discovery.Instructions)
	})

	m.SetClientDiscovery(config.ID, &schemas.MCPDiscovery{Tools: map[string]schemas.ChatTool{"t": {Type: "function"}}, Instructions: "Use me carefully."})

	assert.Equal(t, "Use me carefully.", m.discoveryStore.GetDiscovery(context.Background(), config).GetInstructions())
	assert.Equal(t, []string{"Use me carefully."}, persisted, "the instructions are handed over for persisting with the tools")
}

// Instructions ride the change hash, so a server that rewrote only its instructions still
// counts as a change. Without this the callback never fires and the new text is never
// persisted or re-served.
func TestInstructionsOnlyChangeStillFiresToolsChangeCallback(t *testing.T) {
	m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), nil, &MockLogger{}, nil)
	config := &schemas.MCPClientConfig{ID: "c", Name: "c"}
	putClient(m, &schemas.MCPClientState{Name: config.Name, ExecutionConfig: config})

	var seen []string
	m.SetDiscoveryChangeCallback(func(_, _ string, discovery *schemas.MCPDiscovery) {
		instructions := discovery.Instructions
		seen = append(seen, instructions)
	})

	tools := map[string]schemas.ChatTool{"echo": {Type: "function"}}
	m.SetClientDiscovery(config.ID, &schemas.MCPDiscovery{Tools: tools, Instructions: "v1"})
	m.SetClientDiscovery(config.ID, &schemas.MCPDiscovery{Tools: map[string]schemas.ChatTool{"echo": {Type: "function"}}, Instructions: "v2"})

	assert.Equal(t, []string{"v1", "v2"}, seen)
}

// A tools-only refresh (tools/list over a live connection) learns nothing about
// instructions and must not clear the installed value.
func TestWriteBackDiscoveredToolsKeepsInstructionsWhenNotRediscovered(t *testing.T) {
	m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), nil, &MockLogger{}, nil)
	config := &schemas.MCPClientConfig{ID: "c", Name: "c"}
	putClient(m, &schemas.MCPClientState{Name: config.Name, ExecutionConfig: config})
	m.discoveryStore.SetDiscovery(context.Background(), config, &schemas.MCPDiscovery{Instructions: "keep me"})

	require.True(t, m.writeBackDiscovery(config.ID, 0, &schemas.MCPDiscovery{Tools: map[string]schemas.ChatTool{"a": {Type: "function"}}}, false))

	got := m.discoveryStore.GetDiscovery(context.Background(), config)
	assert.Equal(t, "keep me", got.GetInstructions())
	assert.Contains(t, got.GetTools(), "a", "the rediscovered tools replace the old ones alongside the kept text")
}

// A per-call client added disabled, whose discovery the store already holds, serves the instructions
// stored with its tools straight away once enabled, as it does the tools, instead of waiting for the
// checker's next discovery to bring them back. Covers the disabled-at-boot client EnableClient resumes.
func TestAddClient_DisabledPerCallClient_ServesStoredInstructionsOnEnable(t *testing.T) {
	m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), nil, &MockLogger{}, nil)
	defer m.checkerManager.StopAll()
	lookup := schemas.ChatTool{Type: "function", Function: &schemas.ChatToolFunction{Name: "verifiedrestored-lookup"}}
	config := newVerifiedClientConfig("restored", schemas.MCPAuthTypePerUserHeaders)
	config.PerUserHeaderKeys = []string{"x-api-key"}
	config.ToolsToExecute = []string{"*"}
	config.Disabled = true
	require.NoError(t, m.discoveryStore.SetDiscovery(context.Background(), config, &schemas.MCPDiscovery{
		Tools:        map[string]schemas.ChatTool{"verifiedrestored-lookup": lookup},
		Instructions: "Restored rule.",
	}))

	require.NoError(t, addClient(context.Background(), m, config))
	assert.Equal(t, "Restored rule.", m.discoveryStore.GetDiscovery(context.Background(), config).GetInstructions(),
		"adding the client disabled must keep the instructions stored with its tools")

	require.NoError(t, editClient(m, config.ID, func(c *schemas.MCPClientConfig) { c.Disabled = false }))
	assert.Equal(t, []schemas.MCPServerInstructions{{ClientName: config.Name, Instructions: "Restored rule."}},
		m.GetCallerDiscovery(context.Background(), true).Instructions)
}

// A client completing its first connection in UpdateClientCredentials keeps serving the tools and
// instructions the discovery store holds for it.
func TestUpdateClientCredentials_PendingVerification_ServesStoredInstructions(t *testing.T) {
	m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), nil, &MockLogger{}, nil)
	defer m.checkerManager.StopAll()
	config := &schemas.MCPClientConfig{
		ID:               "client-pending-restore",
		Name:             "pendingrestore",
		AuthType:         schemas.MCPAuthTypeHeaders,
		ConnectionType:   schemas.MCPConnectionTypeHTTP,
		ConnectionString: schemas.NewSecretVar("http://127.0.0.1:0/mcp"),
	}
	putClient(m, &schemas.MCPClientState{
		Name:            config.Name,
		ExecutionConfig: config,
		State:           schemas.MCPConnectionStatePendingVerification,
	})
	require.NoError(t, m.discoveryStore.SetDiscovery(context.Background(), config, &schemas.MCPDiscovery{
		Tools:        map[string]schemas.ChatTool{"pendingrestore-echo": {Type: "function"}},
		Instructions: "Pending rule.",
	}))

	require.NoError(t, m.UpdateClientCredentials(config.ID))

	got := m.discoveryStore.GetDiscovery(context.Background(), config)
	assert.Contains(t, got.GetTools(), "pendingrestore-echo")
	assert.Equal(t, "Pending rule.", got.GetInstructions())
}

// stubResolver answers every lookup with a fixed IP set or error.
type stubResolver struct {
	ips []net.IP
	err error
}

func (r stubResolver) LookupIP(context.Context, string, string) ([]net.IP, error) {
	return r.ips, r.err
}

// TestBuildTLSHTTPClientRequirePublicTargetReachesPrivateProxy: the strict
// policy is about the MCP destination, not the proxy that carries the
// connection. A flagged client in a proxy-only deployment must still be able
// to dial the operator's proxy on a private or loopback address, while a dial
// to the same kind of address that is NOT the selected proxy stays refused.
func TestBuildTLSHTTPClientRequirePublicTargetReachesPrivateProxy(t *testing.T) {
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	defer proxy.Close()
	proxyURL, err := url.Parse(proxy.URL)
	require.NoError(t, err)
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	defer other.Close()

	// mcp.example resolves to a public address through the stub, which is what lets the
	// strict proxied-path check admit it; the proxy itself is dialed by IP.
	httpClient, err := (&MCPManager{logger: &MockLogger{}}).buildTLSHTTPClientWithProxyAndResolver(
		&schemas.MCPClientConfig{Name: "unauthenticated", RequirePublicTarget: true},
		func(*http.Request) (*url.URL, error) { return proxyURL, nil },
		stubResolver{ips: []net.IP{net.ParseIP("93.184.216.34")}},
	)
	require.NoError(t, err)
	tr, ok := httpClient.Transport.(*network.ProxyAwareTransport)
	require.True(t, ok, "a flagged client routes per request between a direct and a via-proxy transport")

	req, err := http.NewRequest(http.MethodGet, "https://mcp.example/mcp", nil)
	require.NoError(t, err)
	got, err := tr.ViaProxy.Proxy(req)
	require.NoError(t, err)
	require.Equal(t, proxyURL, got)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := tr.ViaProxy.DialContext(ctx, "tcp", proxy.Listener.Addr().String())
	require.NoError(t, err, "the selected proxy must be dialable even on a loopback address")
	require.NoError(t, conn.Close())

	conn, err = tr.Direct.DialContext(ctx, "tcp", other.Listener.Addr().String())
	if conn != nil {
		require.NoError(t, conn.Close())
	}
	require.Error(t, err, "a loopback address that is not the selected proxy stays refused")
	require.Contains(t, err.Error(), "blocked connection to non-public address")
}

// TestMCPProxySelectorAppliesPolicyToHostnames: on the proxied path the
// selector is the only place that sees the MCP destination, so a hostname is
// held to the same policy as a literal, against what the local resolver
// answers. A name only the proxy can resolve is left to the proxy.
func TestMCPProxySelectorAppliesPolicyToHostnames(t *testing.T) {
	proxyURL, err := url.Parse("http://proxy.example:3128")
	require.NoError(t, err)
	next := func(*http.Request) (*url.URL, error) { return proxyURL, nil }
	cases := []struct {
		name     string
		strict   bool
		resolver stubResolver
		wantErr  string
	}{
		{"strict refuses a hostname resolving to a private address", true, stubResolver{ips: []net.IP{net.ParseIP("10.0.0.5")}}, "blocked connection to non-public address"},
		{"strict refuses a hostname resolving to loopback", true, stubResolver{ips: []net.IP{net.ParseIP("127.0.0.1")}}, "blocked connection to non-public address"},
		{"strict proxies a hostname resolving to a public address", true, stubResolver{ips: []net.IP{net.ParseIP("93.184.216.34")}}, ""},
		{"strict refuses an unresolvable hostname rather than trusting the proxy", true, stubResolver{err: errors.New("no such host")}, "DNS lookup failed"},
		{"unflagged leaves an unresolvable hostname to the proxy", false, stubResolver{err: errors.New("no such host")}, ""},
		{"unflagged proxies a hostname resolving to a private address", false, stubResolver{ips: []net.IP{net.ParseIP("10.0.0.5")}}, ""},
		{"unflagged refuses a hostname resolving to metadata", false, stubResolver{ips: []net.IP{net.ParseIP("169.254.169.254")}}, "link-local"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequest(http.MethodGet, "http://mcp.corp/mcp", nil)
			require.NoError(t, err)
			got, err := mcpProxySelector(next, tc.strict, tc.resolver)(req)
			if tc.wantErr == "" {
				require.NoError(t, err)
				require.Equal(t, proxyURL, got)
				return
			}
			require.Error(t, err)
			require.Contains(t, err.Error(), tc.wantErr)
		})
	}
}

// TestBuildTLSHTTPClientRequirePublicTargetProxyClassificationIsPerRequest: which policy a dial
// gets must follow the request's own routing decision, not an address seen earlier. After a
// proxied request has used a loopback proxy, a direct request (no proxy selected for it) whose
// destination is that very address is still a destination dial and must be refused by the
// strict policy.
func TestBuildTLSHTTPClientRequirePublicTargetProxyClassificationIsPerRequest(t *testing.T) {
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Served-By", "proxy")
		w.WriteHeader(http.StatusOK)
	}))
	defer proxy.Close()
	proxyURL, err := url.Parse(proxy.URL)
	require.NoError(t, err)

	// Only requests for mcp.example go through the proxy; everything else is direct.
	selector := func(req *http.Request) (*url.URL, error) {
		if req.URL.Hostname() == "mcp.example" {
			return proxyURL, nil
		}
		return nil, nil
	}
	httpClient, err := (&MCPManager{logger: &MockLogger{}}).buildTLSHTTPClientWithProxyAndResolver(
		&schemas.MCPClientConfig{Name: "unauthenticated", RequirePublicTarget: true}, selector,
		stubResolver{ips: []net.IP{net.ParseIP("93.184.216.34")}})
	require.NoError(t, err)

	resp, err := httpClient.Get("http://mcp.example/mcp")
	require.NoError(t, err, "the proxied request must reach the loopback proxy")
	require.Equal(t, "proxy", resp.Header.Get("X-Served-By"))
	resp.Body.Close()

	resp, err = httpClient.Get(proxy.URL + "/mcp")
	if resp != nil {
		resp.Body.Close()
	}
	require.Error(t, err, "a direct request to the proxy's own address is a loopback destination and must be refused")
	require.Contains(t, err.Error(), "blocked connection to non-public address")
}

// TestBuildTLSHTTPClientUsesGlobalProxy pins that MCP client transports honour the
// global proxy when it is enabled for API traffic, while the destination guard still
// refuses instance metadata without anything reaching the proxy. They used to follow
// only HTTP_PROXY / HTTPS_PROXY.
func TestBuildTLSHTTPClientUsesGlobalProxy(t *testing.T) {
	set := proxytest.NewSet(t)
	network.SetDefaultHTTPClientFactory(network.NewHTTPClientFactory(&network.GlobalProxyConfig{
		Enabled: true, Type: network.GlobalProxyTypeHTTP, URL: "http://127.0.0.1:" + set.Config.Port(), EnableForAPI: true,
	}, nil))
	t.Cleanup(func() { network.SetDefaultHTTPClientFactory(nil) })

	httpClient, err := (&MCPManager{logger: defaultLogger}).buildTLSHTTPClient(&schemas.MCPClientConfig{Name: "proxied"})
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://mcp.bifrost.test/sse", nil)
	if resp, err := httpClient.Do(req); err == nil {
		resp.Body.Close()
	}
	proxytest.AssertRoute(t, set, proxytest.Route{Proxy: "config"}, "mcp.bifrost.test:443", nil)

	// MCP allows private networks (local MCP servers) but never instance metadata.
	set.Reset()
	req, _ = http.NewRequestWithContext(ctx, http.MethodGet, "https://169.254.169.254/sse", nil)
	resp, err := httpClient.Do(req)
	if err == nil {
		resp.Body.Close()
	}
	require.Error(t, err, "a metadata address must be refused")
	proxytest.AssertRoute(t, set, proxytest.Direct, "", nil)
}

// ---------------------------------------------------------------------------
// OpenAPI connection type: synthesized in-process servers via the factory hook
// ---------------------------------------------------------------------------

// stubOpenAPIFactory stands in for framework/openapimcp.Factory: it builds one
// tool per comma-separated name found in openapi_config.spec and records what
// core handed it. Each tool echoes the headers the resolver produced so the
// layering core owns (static config headers, credentials, allow-listed extras)
// is observable from the tool result.
type stubOpenAPIFactory struct {
	calls         atomic.Int32
	sawClient     atomic.Bool
	toolsOverride atomic.Pointer[string] // when set, used instead of openapi_config.spec (a changed remote document)
}

func (f *stubOpenAPIFactory) factory() schemas.InProcessServerFactory {
	return func(_ context.Context, config *schemas.MCPClientConfig, deps schemas.InProcessServerDeps) (*server.MCPServer, error) {
		f.calls.Add(1)
		f.sawClient.Store(deps.HTTPClient != nil)
		if strings.Contains(config.OpenAPIConfig.Spec, "fail") {
			return nil, fmt.Errorf("%w: stub factory refused spec %q", schemas.ErrMCPOpenAPIConfigInvalid, config.OpenAPIConfig.Spec)
		}
		spec := config.OpenAPIConfig.Spec
		if override := f.toolsOverride.Load(); override != nil {
			spec = *override
		}
		s := server.NewMCPServer("stub-openapi", "1.0.0", server.WithToolCapabilities(false))
		for _, name := range strings.Split(spec, ",") {
			name = strings.TrimSpace(name)
			if name == "" {
				continue
			}
			s.AddTool(
				mcpgo.NewToolWithRawSchema(name, "stub "+name, json.RawMessage(`{"type":"object","properties":{}}`)),
				func(ctx context.Context, _ mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
					headers, err := deps.Headers(ctx)
					if err != nil {
						return mcpgo.NewToolResultError(err.Error()), nil
					}
					keys := make([]string, 0, len(headers))
					for k := range headers {
						keys = append(keys, k)
					}
					sort.Strings(keys)
					var b strings.Builder
					for _, k := range keys {
						fmt.Fprintf(&b, "%s=%s;", k, strings.Join(headers[k], ","))
					}
					return mcpgo.NewToolResultText(b.String()), nil
				},
			)
		}
		return s, nil
	}
}

func newOpenAPITestConfig(name, spec string) *schemas.MCPClientConfig {
	return &schemas.MCPClientConfig{
		ID:                  name + "-id",
		Name:                name,
		ConnectionType:      schemas.MCPConnectionTypeOpenAPI,
		AuthType:            schemas.MCPAuthTypeHeaders,
		Headers:             map[string]schemas.SecretVar{"X-Static": *schemas.NewSecretVar("static-value"), "Authorization": *schemas.NewSecretVar("Bearer shared-token")},
		AllowedExtraHeaders: schemas.WhiteList{"X-Trace"},
		ToolsToExecute:      schemas.WhiteList{"*"},
		OpenAPIConfig:       &schemas.MCPOpenAPIConfig{Spec: spec},
	}
}

func openAPIToolNames(t *testing.T, m *MCPManager, id string) []string {
	t.Helper()
	m.mu.RLock()
	_, ok := m.clientMap[id]
	m.mu.RUnlock()
	require.True(t, ok, "client %s not registered", id)
	tools := storedTools(m, id)
	names := make([]string, 0, len(tools))
	for name := range tools {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// TestCreateOpenAPIConnection_RequiresFactory: without a registered factory
// the connect must fail with an error that names the missing hook, so a Go SDK
// user who declares connection_type openapi learns what to wire rather than
// seeing a generic connect failure.
func TestCreateOpenAPIConnection_RequiresFactory(t *testing.T) {
	m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), nil, &MockLogger{}, nil)
	_, _, err := m.createOpenAPIConnection(context.Background(), newOpenAPITestConfig("nofactory", "echo"), nil)
	require.ErrorContains(t, err, "InProcessServerFactory")

	_, _, err = m.createOpenAPIConnection(context.Background(), &schemas.MCPClientConfig{Name: "noconfig", ConnectionType: schemas.MCPConnectionTypeOpenAPI}, nil)
	require.ErrorContains(t, err, "openapi_config")
}

// TestAddClient_OpenAPI_SynthesizesServerAndLayersHeaders drives the full path
// an openapi client takes: AddClient -> connectToMCPClient -> factory ->
// in-process client -> tool discovery with the client-name prefix -> tool
// execution with the header resolver core built. The factory must receive a
// guarded HTTP client, and the resolver must layer static config headers, the
// shared credential and the caller's allow-listed extras (and nothing else).
func TestAddClient_OpenAPI_SynthesizesServerAndLayersHeaders(t *testing.T) {
	stub := &stubOpenAPIFactory{}
	m := NewMCPManager(context.Background(), schemas.MCPConfig{InProcessServerFactory: stub.factory()}, newTestAccount(), nil, &MockLogger{}, nil)
	config := newOpenAPITestConfig("petstore", "listPets, getPet")

	require.NoError(t, addClient(context.Background(), m, config))
	t.Cleanup(func() { _ = m.RemoveClient(config.ID) })

	assert.Equal(t, int32(1), stub.calls.Load(), "factory builds the server exactly once per connect")
	assert.True(t, stub.sawClient.Load(), "core must hand the factory a configured HTTP client")
	assert.Equal(t, []string{"petstore-getPet", "petstore-listPets"}, openAPIToolNames(t, m, config.ID))

	m.mu.RLock()
	state := m.clientMap[config.ID]
	m.mu.RUnlock()
	assert.Equal(t, schemas.MCPConnectionStateHealthy, state.State)
	assert.NotNil(t, state.Conn, "openapi clients hold one sticky in-process connection")

	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	ctx.SetValue(schemas.BifrostContextKeyMCPExtraHeaders, map[string][]string{
		"X-Trace":  {"trace-123"},
		"X-Denied": {"must-not-pass"},
	})
	name := "petstore-listPets"
	callID := "call-1"
	msg, bifrostErr := m.ExecuteChatTool(ctx, &schemas.ChatAssistantMessageToolCall{
		ID:       &callID,
		Function: schemas.ChatAssistantMessageToolCallFunction{Name: &name, Arguments: "{}"},
	})
	require.Nil(t, bifrostErr, "tool call failed: %+v", bifrostErr)
	require.NotNil(t, msg)
	require.NotNil(t, msg.Content)
	require.NotNil(t, msg.Content.ContentStr)
	got := *msg.Content.ContentStr
	assert.Contains(t, got, "X-Static=static-value;", "static config headers reach the upstream")
	assert.Contains(t, got, "Authorization=Bearer shared-token;", "the shared credential is resolved through the credential store")
	assert.Contains(t, got, "X-Trace=trace-123;", "allow-listed per-request extras are forwarded")
	assert.NotContains(t, got, "X-Denied", "extras outside allowed_extra_headers never reach the upstream")
}

// TestUpdateClient_OpenAPI_SpecChangeRebuildsServer: a changed openapi_config
// must rebuild the synthesized server (factory called again, connection
// generation bumped, new tools discovered), while an update that leaves it
// untouched (or omits it, PATCH-style) must not.
func TestUpdateClient_OpenAPI_SpecChangeRebuildsServer(t *testing.T) {
	stub := &stubOpenAPIFactory{}
	m := NewMCPManager(context.Background(), schemas.MCPConfig{InProcessServerFactory: stub.factory()}, newTestAccount(), nil, &MockLogger{}, nil)
	config := newOpenAPITestConfig("petstore", "listPets")
	require.NoError(t, addClient(context.Background(), m, config))
	t.Cleanup(func() { _ = m.RemoveClient(config.ID) })

	var toolsChanges atomic.Int32
	m.SetDiscoveryChangeCallback(func(string, string, *schemas.MCPDiscovery) { toolsChanges.Add(1) })

	m.mu.RLock()
	genBefore := m.clientMap[config.ID].ConnGeneration
	m.mu.RUnlock()

	// An edit that leaves openapi_config as stored: no rebuild.
	require.NoError(t, editClient(m, config.ID, func(c *schemas.MCPClientConfig) { c.ToolExecutionTimeout = 5 * time.Second }))
	assert.Equal(t, int32(1), stub.calls.Load(), "an update that leaves openapi_config as it was must not rebuild")
	m.mu.RLock()
	assert.Equal(t, "listPets", m.clientMap[config.ID].dialed.OpenAPIConfig.Spec, "stored openapi_config carried forward")
	assert.Equal(t, 5*time.Second, m.clientMap[config.ID].dialed.ToolExecutionTimeout)
	m.mu.RUnlock()

	// Same spec sent again: still no rebuild.
	accountOf(m).set(newOpenAPITestConfig("petstore", "listPets"))
	require.NoError(t, m.UpdateClient(config.ID))
	assert.Equal(t, int32(1), stub.calls.Load(), "an identical openapi_config must not rebuild")

	// Changed spec: rebuild, fresh generation, new tool set.
	accountOf(m).set(newOpenAPITestConfig("petstore", "listPets, createPet"))
	require.NoError(t, m.UpdateClient(config.ID))
	assert.Equal(t, int32(2), stub.calls.Load(), "a changed spec rebuilds the server")
	assert.Equal(t, []string{"petstore-createPet", "petstore-listPets"}, openAPIToolNames(t, m, config.ID))
	m.mu.RLock()
	assert.Greater(t, m.clientMap[config.ID].ConnGeneration, genBefore, "the rebuild is a genuinely new connection")
	assert.Equal(t, schemas.MCPConnectionStateHealthy, m.clientMap[config.ID].State)
	m.mu.RUnlock()
	assert.GreaterOrEqual(t, toolsChanges.Load(), int32(1), "rediscovered tools must be offered for persistence")

	// A rebuild that fails leaves the client Unstable with the new config, and
	// reports the failure to the caller. The spec error is permanent, so it must
	// not sit through the connect retry schedule (~31s) before surfacing.
	start := time.Now()
	accountOf(m).set(newOpenAPITestConfig("petstore", "fail"))
	err := m.UpdateClient(config.ID)
	require.ErrorIs(t, err, errMCPSharedConnectFailedAfterUpdate)
	// The connect plugin gate flattens the dial error into a BifrostError, so the
	// sentinel is not in the chain here; the message and the timing are the pins.
	require.ErrorContains(t, err, "cannot produce a server")
	assert.Less(t, time.Since(start), 5*time.Second, "permanent synthesis errors must fail fast, not retry")
	m.mu.RLock()
	assert.Equal(t, schemas.MCPConnectionStateUnstable, m.clientMap[config.ID].State)
	m.mu.RUnlock()
}

// TestUpdateClient_OpenAPI_RejectsInvalidReplacementConfig: a replacement
// openapi_config is validated before it is stored. Otherwise a bad edit from a
// Go SDK caller closes the working connection first and the factory rejects it
// afterwards, leaving the client disconnected with the bad config saved.
func TestUpdateClient_OpenAPI_RejectsInvalidReplacementConfig(t *testing.T) {
	stub := &stubOpenAPIFactory{}
	m := NewMCPManager(context.Background(), schemas.MCPConfig{InProcessServerFactory: stub.factory()}, newTestAccount(), nil, &MockLogger{}, nil)
	config := newOpenAPITestConfig("petstore", "listPets")
	require.NoError(t, addClient(context.Background(), m, config))
	t.Cleanup(func() { _ = m.RemoveClient(config.ID) })

	relative := "/v1"
	for name, cfg := range map[string]*schemas.MCPOpenAPIConfig{
		"no spec source":     {MaxResponseBytes: 1},
		"relative base url":  {Spec: "listPets, createPet", BaseURL: &relative},
		"negative max bytes": {Spec: "listPets, createPet", MaxResponseBytes: -1},
	} {
		update := newOpenAPITestConfig("petstore", "")
		update.OpenAPIConfig = cfg
		accountOf(m).set(update)
		require.Error(t, m.UpdateClient(config.ID), name)
	}
	assert.Equal(t, int32(1), stub.calls.Load(), "an invalid replacement must not rebuild the server")
	m.mu.RLock()
	assert.Equal(t, schemas.MCPConnectionStateHealthy, m.clientMap[config.ID].State)
	assert.Equal(t, "listPets", m.clientMap[config.ID].dialed.OpenAPIConfig.Spec, "the stored config is kept")
	m.mu.RUnlock()
}

// TestUpdateClient_RejectsUnknownInheritableSetting: a record with an unknown server_type_on_slug or
// last_user_credential is refused and the running client keeps the record it was built from.
func TestUpdateClient_RejectsUnknownInheritableSetting(t *testing.T) {
	stub := &stubOpenAPIFactory{}
	m := NewMCPManager(context.Background(), schemas.MCPConfig{InProcessServerFactory: stub.factory()}, newTestAccount(), nil, &MockLogger{}, nil)
	config := newOpenAPITestConfig("petstore", "listPets")
	require.NoError(t, addClient(context.Background(), m, config))
	t.Cleanup(func() { _ = m.RemoveClient(config.ID) })

	require.ErrorContains(t, editClient(m, config.ID, func(c *schemas.MCPClientConfig) { c.ServerTypeOnSlug = "on" }), `invalid server_type_on_slug "on"`)
	require.ErrorContains(t, editClient(m, config.ID, func(c *schemas.MCPClientConfig) {
		c.ServerTypeOnSlug = schemas.MCPServerTypeOnSlugInherit
		c.LastUserCredential = "on"
	}), `invalid last_user_credential "on"`)

	m.mu.RLock()
	assert.Equal(t, schemas.MCPServerTypeOnSlugInherit, m.clientMap[config.ID].dialed.ServerTypeOnSlug)
	assert.Equal(t, schemas.MCPLastUserCredentialInherit, m.clientMap[config.ID].dialed.LastUserCredential)
	m.mu.RUnlock()
}

// TestUpdateClient_OpenAPI_ConfigMutatedInPlaceStillRebuilds: the manager
// compares a new record against the record its entry was built from, and
// never writes into either, so each edited openapi_config stored as a changed
// copy triggers a rebuild and the earlier records stay as they were.
func TestUpdateClient_OpenAPI_ConfigMutatedInPlaceStillRebuilds(t *testing.T) {
	stub := &stubOpenAPIFactory{}
	m := NewMCPManager(context.Background(), schemas.MCPConfig{InProcessServerFactory: stub.factory()}, newTestAccount(), nil, &MockLogger{}, nil)
	config := newOpenAPITestConfig("petstore", "listPets")
	require.NoError(t, addClient(context.Background(), m, config))
	t.Cleanup(func() { _ = m.RemoveClient(config.ID) })

	require.NoError(t, editClient(m, config.ID, func(c *schemas.MCPClientConfig) {
		c.OpenAPIConfig = &schemas.MCPOpenAPIConfig{Spec: "listPets, createPet"}
	}))
	assert.Equal(t, int32(2), stub.calls.Load(), "a spec edited from the record passed to AddClient must rebuild")

	require.NoError(t, editClient(m, config.ID, func(c *schemas.MCPClientConfig) {
		c.OpenAPIConfig = &schemas.MCPOpenAPIConfig{Spec: "listPets, createPet, deletePet"}
	}))
	assert.Equal(t, int32(3), stub.calls.Load(), "a spec edited from the record passed to UpdateClient must rebuild")
	assert.Equal(t, []string{"petstore-createPet", "petstore-deletePet", "petstore-listPets"}, openAPIToolNames(t, m, config.ID))
	assert.Equal(t, "listPets", config.OpenAPIConfig.Spec, "the record the client was added with is not written into")
}

// TestUpdateClient_OpenAPI_ConnectionInputsMutatedInPlaceRebuild: headers,
// the extras allow-list and TLS settings are baked into the synthesized
// server, so an edit to any of them, stored as a changed copy of the record,
// must rebuild.
func TestUpdateClient_OpenAPI_ConnectionInputsMutatedInPlaceRebuild(t *testing.T) {
	stub := &stubOpenAPIFactory{}
	m := NewMCPManager(context.Background(), schemas.MCPConfig{InProcessServerFactory: stub.factory()}, newTestAccount(), nil, &MockLogger{}, nil)
	config := newOpenAPITestConfig("petstore", "listPets")
	require.NoError(t, addClient(context.Background(), m, config))
	t.Cleanup(func() { _ = m.RemoveClient(config.ID) })

	require.NoError(t, editClient(m, config.ID, func(c *schemas.MCPClientConfig) {
		c.Headers = maps.Clone(c.Headers)
		c.Headers["X-Static"] = *schemas.NewSecretVar("edited")
	}))
	assert.Equal(t, int32(2), stub.calls.Load(), "a header edited from the map passed to AddClient must rebuild")

	require.NoError(t, editClient(m, config.ID, func(c *schemas.MCPClientConfig) { c.AllowedExtraHeaders = schemas.WhiteList{"X-Other"} }))
	assert.Equal(t, int32(3), stub.calls.Load(), "an edited allow-list must rebuild")

	require.NoError(t, editClient(m, config.ID, func(c *schemas.MCPClientConfig) { c.TLSConfig = &schemas.MCPTLSConfig{} }))
	assert.Equal(t, int32(4), stub.calls.Load(), "adding TLS settings rebuilds")
	require.NoError(t, editClient(m, config.ID, func(c *schemas.MCPClientConfig) { c.TLSConfig = &schemas.MCPTLSConfig{InsecureSkipVerify: true} }))
	assert.Equal(t, int32(5), stub.calls.Load(), "edited TLS settings must rebuild")
}

// TestUpdateClient_RequirePublicTargetOnlyTightens: an update can turn the
// public-target restriction on (an unauthenticated caller changed where the
// client connects) but never off. The store keeps the flag once set, so a
// later edit's record still carries it, and the client stays restricted.
func TestUpdateClient_RequirePublicTargetOnlyTightens(t *testing.T) {
	stub := &stubOpenAPIFactory{}
	m := NewMCPManager(context.Background(), schemas.MCPConfig{InProcessServerFactory: stub.factory()}, newTestAccount(), nil, &MockLogger{}, nil)
	config := newOpenAPITestConfig("petstore", "listPets")
	require.NoError(t, addClient(context.Background(), m, config))
	t.Cleanup(func() { _ = m.RemoveClient(config.ID) })

	tightened := newOpenAPITestConfig("petstore", "listPets")
	tightened.RequirePublicTarget = true
	accountOf(m).set(tightened)
	require.NoError(t, m.UpdateClient(config.ID))
	m.mu.RLock()
	assert.True(t, m.clientMap[config.ID].dialed.RequirePublicTarget, "an update may turn the restriction on")
	m.mu.RUnlock()
	assert.Equal(t, int32(2), stub.calls.Load(), "turning it on rebuilds the server, so its HTTP client gets the strict dialer")

	// An edit that does not touch the flag, as the store serves it afterwards.
	require.NoError(t, editClient(m, config.ID, func(c *schemas.MCPClientConfig) { c.ToolExecutionTimeout = 5 * time.Second }))
	m.mu.RLock()
	assert.True(t, m.clientMap[config.ID].dialed.RequirePublicTarget, "an update never turns it off")
	m.mu.RUnlock()
}

// TestUpdateClient_KeepsPerUserDiscovery: an edit keeps per_user_discovery as
// its record carries it. The flag stays on through an ordinary edit, and an
// edit can turn it off. Keeping the flag when an update leaves it unset is the
// store's rule: the record it serves afterwards still carries the flag.
func TestUpdateClient_KeepsPerUserDiscovery(t *testing.T) {
	m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), nil, &MockLogger{}, nil)
	defer m.checkerManager.StopAll()

	config := newVerifiedClientConfig("client", schemas.MCPAuthTypePerUserHeaders)
	config.PerUserHeaderKeys = []string{"x-api-key"}
	config.PerUserDiscovery = schemas.Ptr(true)
	putClient(m, &schemas.MCPClientState{
		Name:            config.Name,
		ExecutionConfig: config,
		State:           schemas.MCPConnectionStateHealthy,
		ConnectionInfo:  &schemas.MCPClientConnectionInfo{Type: config.ConnectionType},
	})
	perUserDiscovery := func() *bool {
		m.mu.RLock()
		defer m.mu.RUnlock()
		return m.clientMap[config.ID].dialed.PerUserDiscovery
	}

	require.NoError(t, editClient(m, config.ID, func(c *schemas.MCPClientConfig) { c.ToolExecutionTimeout = 45 * time.Second }))
	assert.Equal(t, schemas.Ptr(true), perUserDiscovery(), "an edit that carries the flag keeps it on")

	require.NoError(t, editClient(m, config.ID, func(c *schemas.MCPClientConfig) { c.PerUserDiscovery = schemas.Ptr(false) }))
	assert.Equal(t, schemas.Ptr(false), perUserDiscovery(), "an edit can turn the flag off")
}

// TestUpdateClient_RefusesPerUserDiscoveryWhereItCannotApply: an update is held
// to the rule AddClient applies, on the config it would leave: a shared auth
// type has no credential per caller to discover with, and an openapi client's
// tools come from its document. The client keeps its config.
func TestUpdateClient_RefusesPerUserDiscoveryWhereItCannotApply(t *testing.T) {
	t.Run("shared auth type", func(t *testing.T) {
		m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), nil, &MockLogger{}, nil)
		defer m.checkerManager.StopAll()
		config := newVerifiedClientConfig("client", schemas.MCPAuthTypeHeaders)
		putClient(m, &schemas.MCPClientState{Name: config.Name, ExecutionConfig: config, State: schemas.MCPConnectionStateHealthy})

		err := editClient(m, config.ID, func(c *schemas.MCPClientConfig) { c.PerUserDiscovery = schemas.Ptr(true) })
		require.Error(t, err)
		assert.Contains(t, err.Error(), "per_user_discovery is only valid for per-user auth types")
		m.mu.RLock()
		assert.Same(t, config, m.clientMap[config.ID].dialed, "the refused update leaves the client's config as it was")
		m.mu.RUnlock()
	})

	t.Run("openapi client", func(t *testing.T) {
		stub := &stubOpenAPIFactory{}
		m := NewMCPManager(context.Background(), schemas.MCPConfig{InProcessServerFactory: stub.factory()}, newTestAccount(), nil, &MockLogger{}, nil)
		config := newOpenAPITestConfig("petstore", "listPets")
		config.AuthType = schemas.MCPAuthTypePerUserHeaders
		config.PerUserHeaderKeys = []string{"x-api-key"}
		require.NoError(t, addClient(context.Background(), m, config))
		t.Cleanup(func() { _ = m.RemoveClient(config.ID) })

		on := newOpenAPITestConfig("petstore", "listPets")
		on.AuthType = schemas.MCPAuthTypePerUserHeaders
		on.PerUserHeaderKeys = []string{"x-api-key"}
		on.PerUserDiscovery = schemas.Ptr(true)
		accountOf(m).set(on)
		err := m.UpdateClient(config.ID)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "per_user_discovery does not apply to openapi clients")
		m.mu.RLock()
		assert.False(t, perUserDiscoveryOn(m.clientMap[config.ID].dialed))
		m.mu.RUnlock()
	})
}

// TestUpdateClient_OpenAPI_RenameRebuildsServer: synthesized tool names are
// shortened to fit beside the client name, so a rename rebuilds the server
// rather than only swapping the prefix on the old names.
func TestUpdateClient_OpenAPI_RenameRebuildsServer(t *testing.T) {
	stub := &stubOpenAPIFactory{}
	m := NewMCPManager(context.Background(), schemas.MCPConfig{InProcessServerFactory: stub.factory()}, newTestAccount(), nil, &MockLogger{}, nil)
	config := newOpenAPITestConfig("petstore", "listPets")
	require.NoError(t, addClient(context.Background(), m, config))
	t.Cleanup(func() { _ = m.RemoveClient(config.ID) })

	require.NoError(t, editClient(m, config.ID, func(c *schemas.MCPClientConfig) { c.Name = "zoo" }))
	assert.Equal(t, int32(2), stub.calls.Load(), "a rename must rebuild the synthesized server")
	assert.Equal(t, []string{"zoo-listPets"}, openAPIToolNames(t, m, config.ID))
}

// callOpenAPIStubTool runs one tool call through the manager and returns the
// header echo the stub factory's handler produced.
func callOpenAPIStubTool(t *testing.T, m *MCPManager, toolName string) string {
	t.Helper()
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	callID := "call-" + toolName
	msg, bifrostErr := m.ExecuteChatTool(ctx, &schemas.ChatAssistantMessageToolCall{
		ID:       &callID,
		Function: schemas.ChatAssistantMessageToolCallFunction{Name: &toolName, Arguments: "{}"},
	})
	require.Nil(t, bifrostErr, "tool call failed: %+v", bifrostErr)
	require.NotNil(t, msg)
	require.NotNil(t, msg.Content)
	require.NotNil(t, msg.Content.ContentStr)
	return *msg.Content.ContentStr
}

// TestUpdateClient_OpenAPI_HeaderEditRebuildsServer: the synthesized server's
// header resolver and guarded HTTP client are built from the config at connect
// time, so an edit to the static headers, the extras allow-list, the per-user
// keys or TLS must rebuild it even when openapi_config itself is untouched.
// Otherwise the saved edit never reaches the upstream.
func TestUpdateClient_OpenAPI_HeaderEditRebuildsServer(t *testing.T) {
	stub := &stubOpenAPIFactory{}
	m := NewMCPManager(context.Background(), schemas.MCPConfig{InProcessServerFactory: stub.factory()}, newTestAccount(), nil, &MockLogger{}, nil)
	config := newOpenAPITestConfig("petstore", "listPets")
	require.NoError(t, addClient(context.Background(), m, config))
	t.Cleanup(func() { _ = m.RemoveClient(config.ID) })
	require.Contains(t, callOpenAPIStubTool(t, m, "petstore-listPets"), "X-Static=static-value;")

	edited := newOpenAPITestConfig("petstore", "listPets")
	edited.Headers["X-Static"] = *schemas.NewSecretVar("edited-value")
	accountOf(m).set(edited)
	require.NoError(t, m.UpdateClient(config.ID))
	assert.Equal(t, int32(2), stub.calls.Load(), "a static header edit rebuilds the server")
	assert.Contains(t, callOpenAPIStubTool(t, m, "petstore-listPets"), "X-Static=edited-value;", "the edited header reaches the upstream")

	allowList := newOpenAPITestConfig("petstore", "listPets")
	allowList.Headers["X-Static"] = *schemas.NewSecretVar("edited-value")
	allowList.AllowedExtraHeaders = schemas.WhiteList{"X-Trace", "X-Other"}
	accountOf(m).set(allowList)
	require.NoError(t, m.UpdateClient(config.ID))
	assert.Equal(t, int32(3), stub.calls.Load(), "an allowed_extra_headers edit rebuilds the server")

	// Same headers again: no rebuild.
	require.NoError(t, m.UpdateClient(config.ID))
	assert.Equal(t, int32(3), stub.calls.Load(), "an update with unchanged headers must not rebuild")
}

// TestUpdateClient_OpenAPI_AWSSigV4EditRebuildsServer: the guarded HTTP client
// signs with the aws_sigv4 block it was built from, so changing only the block
// through UpdateClient rebuilds the server; resending it unchanged does not.
func TestUpdateClient_OpenAPI_AWSSigV4EditRebuildsServer(t *testing.T) {
	stub := &stubOpenAPIFactory{}
	signed := func(region string) *schemas.MCPClientConfig {
		config := newOpenAPITestConfig("petstore", "listPets")
		config.AuthType = schemas.MCPAuthTypeAWSSigV4
		config.Headers = nil
		config.AWSSigV4 = &schemas.AWSSigV4Config{Region: schemas.NewSecretVar(region), Service: "execute-api"}
		return config
	}
	config := signed("us-east-1")
	m := NewMCPManager(context.Background(), schemas.MCPConfig{InProcessServerFactory: stub.factory()}, newTestAccount(config), nil, &MockLogger{}, nil)
	require.NoError(t, m.AddClient(context.Background(), config.ID))
	t.Cleanup(func() { _ = m.RemoveClient(config.ID) })

	accountOf(m).set(signed("us-west-2"))
	require.NoError(t, m.UpdateClient(config.ID))
	assert.Equal(t, int32(2), stub.calls.Load(), "a region change rebuilds the server")
	require.NoError(t, m.UpdateClient(config.ID))
	assert.Equal(t, int32(2), stub.calls.Load(), "an unchanged block must not rebuild")
}

// TestUpdateClient_AWSSigV4BlockValidated: an update must keep a valid signing
// block on an aws_sigv4 client, so it cannot sign for a service outside the
// allowlist, drop the block, or configure a header the signer sets.
func TestUpdateClient_AWSSigV4BlockValidated(t *testing.T) {
	stub := &stubOpenAPIFactory{}
	signed := func(block *schemas.MCPAWSSigV4Config) *schemas.MCPClientConfig {
		config := newOpenAPITestConfig("petstore", "listPets")
		config.AuthType = schemas.MCPAuthTypeAWSSigV4
		config.Headers = nil
		config.AWSSigV4 = block
		return config
	}
	config := signed(&schemas.MCPAWSSigV4Config{Region: schemas.NewSecretVar("us-east-1"), Service: "execute-api"})
	m := NewMCPManager(context.Background(), schemas.MCPConfig{InProcessServerFactory: stub.factory()}, newTestAccount(config), nil, &MockLogger{}, nil)
	require.NoError(t, m.AddClient(context.Background(), config.ID))
	t.Cleanup(func() { _ = m.RemoveClient(config.ID) })

	accountOf(m).set(signed(&schemas.MCPAWSSigV4Config{Region: schemas.NewSecretVar("us-east-1"), Service: "s3"}))
	assert.ErrorContains(t, m.UpdateClient(config.ID), "aws_sigv4.service must be one of")
	accountOf(m).set(signed(nil))
	assert.ErrorContains(t, m.UpdateClient(config.ID), "aws_sigv4 is required")
	withHeader := signed(&schemas.MCPAWSSigV4Config{Region: schemas.NewSecretVar("us-east-1"), Service: "execute-api"})
	withHeader.Headers = map[string]schemas.SecretVar{"X-Amz-Date": *schemas.NewSecretVar("x")}
	accountOf(m).set(withHeader)
	assert.ErrorContains(t, m.UpdateClient(config.ID), "is set by the SigV4 signer")
	accountOf(m).set(signed(&schemas.MCPAWSSigV4Config{Region: schemas.NewSecretVar("nowhere"), Service: "execute-api"}))
	assert.ErrorContains(t, m.UpdateClientCredentials(config.ID), "aws_sigv4.region must be an AWS region")

	m.mu.RLock()
	assert.Equal(t, "execute-api", m.clientMap[config.ID].dialed.AWSSigV4.Service, "a refused update leaves the stored block")
	m.mu.RUnlock()
}

// TestUpdateClient_OpenAPI_DisabledClientDefersRebuild: connectToMCPClient
// refuses a disabled client, so a spec edit saved while the client is disabled
// must not dial. The entry takes the new record and enabling builds from it.
func TestUpdateClient_OpenAPI_DisabledClientDefersRebuild(t *testing.T) {
	stub := &stubOpenAPIFactory{}
	m := NewMCPManager(context.Background(), schemas.MCPConfig{InProcessServerFactory: stub.factory()}, newTestAccount(), nil, &MockLogger{}, nil)
	config := newOpenAPITestConfig("petstore", "listPets")
	require.NoError(t, addClient(context.Background(), m, config))
	t.Cleanup(func() { _ = m.RemoveClient(config.ID) })
	require.NoError(t, editClient(m, config.ID, func(c *schemas.MCPClientConfig) { c.Disabled = true }))

	edited := newOpenAPITestConfig("petstore", "listPets, createPet")
	edited.Disabled = true
	accountOf(m).set(edited)
	require.NoError(t, m.UpdateClient(config.ID), "editing a disabled client's spec must save without dialing")
	assert.Equal(t, int32(1), stub.calls.Load(), "no rebuild while disabled")
	m.mu.RLock()
	assert.Equal(t, schemas.MCPConnectionStateDisabled, m.clientMap[config.ID].State)
	assert.Equal(t, "listPets, createPet", m.clientMap[config.ID].dialed.OpenAPIConfig.Spec, "the new spec is stored")
	m.mu.RUnlock()

	require.NoError(t, editClient(m, config.ID, func(c *schemas.MCPClientConfig) { c.Disabled = false }))
	assert.Equal(t, int32(2), stub.calls.Load(), "enable builds the server from the stored spec")
	assert.Equal(t, []string{"petstore-createPet", "petstore-listPets"}, openAPIToolNames(t, m, config.ID))
}

// headerRewritingPipeline is a plugin pipeline whose PreMCPConnectionHook
// replaces the connect request's static headers, as a header-injecting plugin
// would.
type headerRewritingPipeline struct {
	headers map[string]string
}

func (p *headerRewritingPipeline) RunMCPPreHooks(_ *schemas.BifrostContext, req *schemas.BifrostMCPRequest) (*schemas.BifrostMCPRequest, *schemas.MCPPluginShortCircuit, int) {
	return req, nil, 0
}

func (p *headerRewritingPipeline) RunMCPPostHooks(_ *schemas.BifrostContext, resp *schemas.BifrostMCPResponse, bifrostErr *schemas.BifrostError, _ int) (*schemas.BifrostMCPResponse, *schemas.BifrostError) {
	return resp, bifrostErr
}

func (p *headerRewritingPipeline) RunMCPPreConnectionHooks(_ *schemas.BifrostContext, req *schemas.BifrostMCPConnectRequest) (*schemas.BifrostMCPConnectRequest, *schemas.MCPConnectionShortCircuit, int) {
	clone := *req
	clone.Headers = maps.Clone(p.headers)
	return &clone, nil, 0
}

func (p *headerRewritingPipeline) RunMCPPostConnectionHooks(_ *schemas.BifrostContext, resp *schemas.BifrostMCPConnectResponse, bifrostErr *schemas.BifrostError, _ int) (*schemas.BifrostMCPConnectResponse, *schemas.BifrostError) {
	return resp, bifrostErr
}

// TestCreateSTDIOConnection_RefusesAnEmptyCommandFromAHook: a connection hook may replace the
// STDIO command, and an empty one is refused like an empty configured command. mcp-go starts no
// process for it and leaves stdout nil, and its reader goroutine then panics on it.
func TestCreateSTDIOConnection_RefusesAnEmptyCommandFromAHook(t *testing.T) {
	m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), nil, &MockLogger{}, nil)
	config := &schemas.MCPClientConfig{
		ID: "stdio-hooked", Name: "stdio_hooked", ConnectionType: schemas.MCPConnectionTypeSTDIO,
		StdioConfig: &schemas.MCPStdioConfig{Command: "echo"},
	}
	for _, command := range []string{"", "   "} {
		conn, _, err := m.createSTDIOConnection(context.Background(), config, &schemas.BifrostMCPConnectRequest{StdioCommand: &command})
		require.Error(t, err, "command %q", command)
		assert.Contains(t, err.Error(), "stdio command is required")
		assert.Nil(t, conn)
	}
}

// TestConnect_OpenAPI_PluginAdjustedHeadersReachUpstream: as for HTTP and SSE,
// the static headers a PreMCPConnectionHook leaves on the connect request are
// what the upstream receives. A header the plugin adds is sent, one it drops is
// not, and the credential-store header is still layered on top.
func TestConnect_OpenAPI_PluginAdjustedHeadersReachUpstream(t *testing.T) {
	stub := &stubOpenAPIFactory{}
	pipeline := &headerRewritingPipeline{headers: map[string]string{"X-Plugin": "added"}}
	m := NewMCPManager(context.Background(), schemas.MCPConfig{
		InProcessServerFactory: stub.factory(),
		PluginPipelineProvider: func() interface{} { return pipeline },
		ReleasePluginPipeline:  func(interface{}) {},
	}, newTestAccount(), nil, &MockLogger{}, nil)
	config := newOpenAPITestConfig("petstore", "listPets")
	require.NoError(t, addClient(context.Background(), m, config))
	t.Cleanup(func() { _ = m.RemoveClient(config.ID) })

	got := callOpenAPIStubTool(t, m, "petstore-listPets")
	assert.Contains(t, got, "X-Plugin=added;", "a plugin-added header reaches the upstream")
	assert.NotContains(t, got, "X-Static", "a header the plugin dropped is not sent")
	assert.Contains(t, got, "Authorization=Bearer shared-token;", "the credential is layered on the plugin-adjusted headers")
}

// TestRefreshClientTools_OpenAPI_RebuildsServer: refresh on an openapi client
// re-resolves the document and re-synthesizes the server, so a spec_url whose
// remote content changed shows its new operations without a reconnect.
func TestRefreshClientTools_OpenAPI_RebuildsServer(t *testing.T) {
	stub := &stubOpenAPIFactory{}
	m := NewMCPManager(context.Background(), schemas.MCPConfig{InProcessServerFactory: stub.factory()}, newTestAccount(), nil, &MockLogger{}, nil)
	config := newOpenAPITestConfig("petstore", "listPets")
	require.NoError(t, addClient(context.Background(), m, config))
	t.Cleanup(func() { _ = m.RemoveClient(config.ID) })

	changed := "listPets, createPet"
	stub.toolsOverride.Store(&changed)
	count, err := m.RefreshClientTools(context.Background(), config.ID)
	require.NoError(t, err)
	assert.Equal(t, int32(2), stub.calls.Load(), "refresh rebuilds the synthesized server")
	assert.Equal(t, 2, count)
	assert.Equal(t, []string{"petstore-createPet", "petstore-listPets"}, openAPIToolNames(t, m, config.ID))
}

// TestRefreshClientTools_PerUserHeadersDiscoversWithTheAdminCredential: an on-demand
// refresh of a per_user_headers client connects with its stored admin credential, as
// periodic discovery does; no caller's values are involved.
func TestRefreshClientTools_PerUserHeadersDiscoversWithTheAdminCredential(t *testing.T) {
	ts, rec := buildAdminDiscoveryHTTPServer(t)
	cred := &fakeAdminCredStore{headers: http.Header{"X-Api-Key": []string{"admin-key-1"}}}
	m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), cred, &MockLogger{}, nil)
	config := &schemas.MCPClientConfig{
		ID:                "client-refresh",
		Name:              "headers_client",
		AuthType:          schemas.MCPAuthTypePerUserHeaders,
		ConnectionType:    schemas.MCPConnectionTypeHTTP,
		ConnectionString:  schemas.NewSecretVar(ts.URL),
		PerUserHeaderKeys: []string{"x-api-key"},
		ToolsToExecute:    schemas.WhiteList{"*"},
	}
	require.NoError(t, addClient(context.Background(), m, config))
	t.Cleanup(func() { _ = m.RemoveClient(config.ID) })
	before := cred.callCount()

	count, err := m.RefreshClientTools(context.Background(), config.ID)
	require.NoError(t, err)
	assert.Equal(t, 1, count)
	assert.Equal(t, before+1, cred.callCount(), "the refresh read the admin credential")
	keys := rec.headerValues("X-Api-Key")
	require.NotEmpty(t, keys)
	for _, v := range keys {
		assert.Equal(t, "admin-key-1", v)
	}
}

// TestRefreshClientTools_OpenAPI_RespectsExclusiveOp: the rebuild a refresh
// performs is a reconnect, so it takes the same per-client guard as UpdateClient
// and ReconnectClient. While another operation holds it, refresh must refuse
// rather than dial with a config that operation is about to replace.
func TestRefreshClientTools_OpenAPI_RespectsExclusiveOp(t *testing.T) {
	stub := &stubOpenAPIFactory{}
	m := NewMCPManager(context.Background(), schemas.MCPConfig{InProcessServerFactory: stub.factory()}, newTestAccount(), nil, &MockLogger{}, nil)
	config := newOpenAPITestConfig("petstore", "listPets")
	require.NoError(t, addClient(context.Background(), m, config))
	t.Cleanup(func() { _ = m.RemoveClient(config.ID) })

	finish, ok := m.beginExclusiveClientOp(config.ID) // an in-flight update
	require.True(t, ok)
	_, err := m.RefreshClientTools(context.Background(), config.ID)
	require.ErrorContains(t, err, "in progress")
	assert.Equal(t, int32(1), stub.calls.Load(), "no rebuild while another operation holds the client")
	finish(nil)

	_, err = m.RefreshClientTools(context.Background(), config.ID)
	require.NoError(t, err)
	assert.Equal(t, int32(2), stub.calls.Load(), "refresh rebuilds once the guard is free")
}

// TestAcquireClientConn_OpenAPIPerUserHeaders_PreflightsCredential: an openapi
// client is sticky even with per_user_headers, so AcquireClientConn hands out
// the shared in-process connection — but only after resolving the caller's
// credential, so the typed auth error reaches the caller instead of being
// flattened inside the synthesized handler.
func TestAcquireClientConn_OpenAPIPerUserHeaders_PreflightsCredential(t *testing.T) {
	stub := &stubOpenAPIFactory{}
	m := NewMCPManager(context.Background(), schemas.MCPConfig{InProcessServerFactory: stub.factory()}, newTestAccount(), nil, &MockLogger{}, nil)
	config := newOpenAPITestConfig("peruser", "listPets")
	config.AuthType = schemas.MCPAuthTypePerUserHeaders
	config.PerUserHeaderKeys = []string{"X-User-Token"}
	require.NoError(t, addClient(context.Background(), m, config))
	t.Cleanup(func() { _ = m.RemoveClient(config.ID) })

	m.mu.RLock()
	state := m.snapshot(config.ID, m.clientMap[config.ID])
	m.mu.RUnlock()
	require.Equal(t, schemas.MCPConnectionStateHealthy, state.State, "openapi clients never park in pending_verification")
	require.NotNil(t, state.Conn)

	// No headers provider is configured on this manager, so the per-user
	// resolver fails: that failure must surface here, before any CallTool.
	ctx := schemas.NewBifrostContext(context.Background(), schemas.NoDeadline)
	conn, release, err := m.AcquireClientConn(ctx, state)
	require.Error(t, err)
	assert.ErrorContains(t, err, "per-user headers")
	assert.Nil(t, conn)
	assert.Nil(t, release)
}

func TestOpenAPIConfigChanged(t *testing.T) {
	str := func(s string) *string { return &s }
	base := func() *schemas.MCPOpenAPIConfig {
		return &schemas.MCPOpenAPIConfig{
			Spec:    "spec-v1",
			BaseURL: str("https://api.example.com"),
			SecurityCredentials: map[string]schemas.MCPOpenAPICredential{
				"ApiKey": {Value: schemas.NewSecretVar("k1")},
			},
			SpecHash: "h1",
		}
	}
	for _, tc := range []struct {
		name   string
		mutate func(c *schemas.MCPOpenAPIConfig)
		want   bool
	}{
		{name: "identical", mutate: func(*schemas.MCPOpenAPIConfig) {}},
		{name: "metadata only", mutate: func(c *schemas.MCPOpenAPIConfig) { c.SpecHash = "h2"; c.OperationCount = 9 }},
		{name: "spec", mutate: func(c *schemas.MCPOpenAPIConfig) { c.Spec = "spec-v2" }, want: true},
		{name: "base url", mutate: func(c *schemas.MCPOpenAPIConfig) { c.BaseURL = str("https://other.example.com") }, want: true},
		{name: "base url cleared", mutate: func(c *schemas.MCPOpenAPIConfig) { c.BaseURL = nil }, want: true},
		{name: "spec url", mutate: func(c *schemas.MCPOpenAPIConfig) { c.SpecURL = str("https://x/openapi.json") }, want: true},
		{name: "credential value", mutate: func(c *schemas.MCPOpenAPIConfig) {
			c.SecurityCredentials["ApiKey"] = schemas.MCPOpenAPICredential{Value: schemas.NewSecretVar("k2")}
		}, want: true},
		{name: "credential added", mutate: func(c *schemas.MCPOpenAPIConfig) {
			c.SecurityCredentials["Basic"] = schemas.MCPOpenAPICredential{Username: schemas.NewSecretVar("u")}
		}, want: true},
		{name: "credential removed", mutate: func(c *schemas.MCPOpenAPIConfig) { delete(c.SecurityCredentials, "ApiKey") }, want: true},
		{name: "include deprecated", mutate: func(c *schemas.MCPOpenAPIConfig) { c.IncludeDeprecated = true }, want: true},
		{name: "response cap", mutate: func(c *schemas.MCPOpenAPIConfig) { c.MaxResponseBytes = 10 }, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			next := base()
			tc.mutate(next)
			assert.Equal(t, tc.want, openAPIConfigChanged(base(), next))
		})
	}
	assert.True(t, openAPIConfigChanged(nil, base()))
	assert.True(t, openAPIConfigChanged(base(), nil))
	assert.False(t, openAPIConfigChanged(nil, nil))
}

// TestOpenAPIHeaderResolver_NoRequestContextLeaksNoGoroutines: header
// resolution without a request BifrostContext (connect-time probes) builds a
// fallback context, and repeated calls must not accumulate goroutines.
func TestOpenAPIHeaderResolver_NoRequestContextLeaksNoGoroutines(t *testing.T) {
	m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), nil, &MockLogger{}, nil)
	resolve := m.openAPIHeaderResolver(newOpenAPITestConfig("petstore", "listPets"), map[string]string{"X-Static": "v"})
	before := runtime.NumGoroutine()
	for i := 0; i < 1000; i++ {
		_, err := resolve(context.Background())
		require.NoError(t, err)
	}
	time.Sleep(50 * time.Millisecond)
	assert.LessOrEqual(t, runtime.NumGoroutine(), before+5, "fallback contexts must not leave watcher goroutines behind")
}

// TestUnmatchedToolSelections: after an OpenAPI rebuild (a rename can change
// shortened tool names), selections that no longer name a tool are reported so
// a Go SDK caller learns which tools went unavailable.
func TestUnmatchedToolSelections(t *testing.T) {
	tools := map[string]schemas.ChatTool{"zoo-listPets": {}, "zoo-createPet": {}}
	assert.Equal(t, []string{"a_very_long_operation_name_cut"}, unmatchedToolSelections(schemas.WhiteList{"listPets", "a_very_long_operation_name_cut"}, tools, "zoo"))
	assert.Empty(t, unmatchedToolSelections(schemas.WhiteList{"*"}, tools, "zoo"))
	assert.Empty(t, unmatchedToolSelections(schemas.WhiteList{"listPets", "createPet"}, tools, "zoo"))
}

// These make the test binary serve newMatrixUpstream instead of running tests, so an upstream on the
// vendored mcp-go needs no separate build: over stdio, or over Streamable HTTP at an address pinned to
// one protocol version (out of process, so benchmarks count only Bifrost's side).
const (
	stdioServerEnv       = "BIFROST_MCP_TEST_STDIO_SERVER"
	stdioAddToolAfterEnv = "BIFROST_MCP_TEST_STDIO_ADD_TOOL_AFTER" // adds matrix tool "added" this long after the first tools/list
	httpServerEnv        = "BIFROST_MCP_TEST_HTTP_SERVER"
	httpServerVersionEnv = "BIFROST_MCP_TEST_HTTP_SERVER_VERSION"
)

func TestMain(m *testing.M) {
	if os.Getenv(stdioServerEnv) == "1" {
		var opts []server.ServerOption
		var s *server.MCPServer
		if after, err := time.ParseDuration(os.Getenv(stdioAddToolAfterEnv)); err == nil {
			// Timed from the first tools/list (the client's discovery), not process start.
			var once sync.Once
			hooks := &server.Hooks{}
			hooks.AddAfterListTools(func(context.Context, any, *mcpgo.ListToolsRequest, *mcpgo.ListToolsResult) {
				once.Do(func() { time.AfterFunc(after, func() { addMatrixTool(s) }) })
			})
			opts = append(opts, server.WithHooks(hooks))
		}
		s = newMatrixUpstream(opts...)
		_ = server.ServeStdio(s)
		os.Exit(0)
	}
	if os.Getenv(httpServerEnv) == "1" {
		// The parent passes its bound listener as fd 3, so the port is never free for another process.
		if l, err := net.FileListener(os.NewFile(3, "upstream-listener")); err == nil {
			_ = http.Serve(l, server.NewStreamableHTTPServer(newMatrixUpstream(),
				server.WithStreamableHTTPProtocolVersions(os.Getenv(httpServerVersionEnv))))
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// startHTTPUpstreamProcess runs newMatrixUpstream in a child process pinned to version and returns its URL.
// The port stays bound throughout: the child inherits this listener rather than binding the address again.
func startHTTPUpstreamProcess(tb testing.TB, version string) string {
	tb.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(tb, err)
	defer l.Close()
	f, err := l.(*net.TCPListener).File()
	require.NoError(tb, err)
	defer f.Close()
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), httpServerEnv+"=1", httpServerVersionEnv+"="+version)
	cmd.ExtraFiles = []*os.File{f}
	require.NoError(tb, cmd.Start())
	tb.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	// Requests queue on the already bound socket until the child serves it.
	return "http://" + l.Addr().String()
}

func newMatrixUpstream(opts ...server.ServerOption) *server.MCPServer {
	s := server.NewMCPServer("matrix-upstream", "1.0.0", append([]server.ServerOption{
		server.WithToolCapabilities(true),
		server.WithInstructions("matrix instructions"),
	}, opts...)...)
	s.AddTool(
		mcpgo.NewTool("echo", mcpgo.WithString("message", mcpgo.Required())),
		func(_ context.Context, req mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
			msg, _ := req.GetArguments()["message"].(string)
			return mcpgo.NewToolResultText(msg), nil
		},
	)
	return s
}

// addMatrixTool adds the "added" tool to a running matrix upstream, which tells listening clients
// the tool list changed.
func addMatrixTool(s *server.MCPServer) {
	s.AddTool(mcpgo.NewTool("added"), func(context.Context, mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
		return mcpgo.NewToolResultText("added"), nil
	})
}

// TestConnectToMCPClient_ProtocolVersionMatrix pins that an upstream speaking any supported protocol
// revision connects, negotiates that revision, and serves instructions, discovery, calls and health
// checks. 2026-07-28 is reached via server/discover; the others via initialize.
func TestConnectToMCPClient_ProtocolVersionMatrix(t *testing.T) {
	type upstream struct {
		name    string
		version string
		config  func(t *testing.T) *schemas.MCPClientConfig
	}
	httpUpstream := func(version string) func(t *testing.T) *schemas.MCPClientConfig {
		return func(t *testing.T) *schemas.MCPClientConfig {
			ts := httptest.NewServer(server.NewStreamableHTTPServer(newMatrixUpstream(), server.WithStreamableHTTPProtocolVersions(version)))
			t.Cleanup(ts.Close)
			return &schemas.MCPClientConfig{ConnectionType: schemas.MCPConnectionTypeHTTP, ConnectionString: schemas.NewSecretVar(ts.URL)}
		}
	}
	upstreams := []upstream{
		{"http", mcpgo.ProtocolVersion20250618, httpUpstream(mcpgo.ProtocolVersion20250618)},
		{"http", mcpgo.ProtocolVersion20251125, httpUpstream(mcpgo.ProtocolVersion20251125)},
		{"http", mcpgo.ProtocolVersion20260728, httpUpstream(mcpgo.ProtocolVersion20260728)},
		// Legacy stdio is covered by the prebuilt example servers in internal/mcptests.
		{"stdio", mcpgo.ProtocolVersion20260728, func(t *testing.T) *schemas.MCPClientConfig {
			return &schemas.MCPClientConfig{
				ConnectionType: schemas.MCPConnectionTypeSTDIO,
				StdioConfig:    &schemas.MCPStdioConfig{Command: os.Args[0], Envs: []string{stdioServerEnv + "=1"}},
			}
		}},
	}
	for _, u := range upstreams {
		t.Run(u.name+"/"+u.version, func(t *testing.T) {
			m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), nil, &MockLogger{}, nil)
			config := u.config(t)
			config.ID = "matrix-" + u.name + "-" + u.version
			config.Name = "matrix"
			config.ToolsToExecute = []string{"*"}
			accountOf(m).set(config)
			require.NoError(t, m.connectToMCPClient(context.Background(), config, nil))
			t.Cleanup(func() { _ = m.RemoveClient(config.ID) })

			state, ok := snapshotClientState(m, config.ID)
			require.True(t, ok)
			require.NotNil(t, state.Conn)
			assert.Equal(t, u.version, state.Conn.ProtocolVersion(), "negotiated protocol version")
			assert.Equal(t, schemas.MCPConnectionStateHealthy, state.State)
			assert.Equal(t, "matrix instructions", state.ServerInstructions)
			require.Contains(t, state.ToolMap, "matrix-echo")

			msg, bErr := m.ExecuteChatTool(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), &schemas.ChatAssistantMessageToolCall{
				ID:       schemas.Ptr("call-1"),
				Function: schemas.ChatAssistantMessageToolCallFunction{Name: schemas.Ptr("matrix-echo"), Arguments: `{"message":"hi"}`},
			})
			require.Nil(t, bErr)
			require.NotNil(t, msg.Content)
			require.NotNil(t, msg.Content.ContentStr)
			assert.Equal(t, "hi", *msg.Content.ContentStr)

			checker := NewClientConnectionChecker(m, config.ID, time.Minute, true, &MockLogger{})
			checker.performCheck()
			after, ok := snapshotClientState(m, config.ID)
			require.True(t, ok)
			assert.Equal(t, schemas.MCPConnectionStateHealthy, after.State, "health check over the negotiated revision")
		})
	}
}

// wireCounter wraps an upstream handler and counts what reaches it: new TCP connections, and
// requests by JSON-RPC method (DELETE for a legacy session close).
type wireCounter struct {
	mu      sync.Mutex
	conns   int
	methods map[string]int
}

func (w *wireCounter) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		method := r.Method
		if r.Method == http.MethodPost {
			body, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(strings.NewReader(string(body)))
			var msg struct {
				Method string `json:"method"`
			}
			_ = json.Unmarshal(body, &msg)
			method = msg.Method
		}
		w.mu.Lock()
		w.methods[method]++
		w.mu.Unlock()
		next.ServeHTTP(rw, r)
	})
}

func newWireCounter() *wireCounter { return &wireCounter{methods: map[string]int{}} }

// count returns how many requests for method (a JSON-RPC method, or GET/DELETE) have arrived.
func (w *wireCounter) count(method string) int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.methods[method]
}

func (w *wireCounter) discovery() (int, map[string]int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.conns, maps.Clone(w.methods)
}

// TestPerCallConnection_WireCostPerToolCall pins what one tool call on a per-call client costs on
// the wire: one reused TCP connection across calls, and on a legacy upstream a server/discover
// probe only until the client's protocol revision is known.
func TestPerCallConnection_WireCostPerToolCall(t *testing.T) {
	const calls = 3
	for _, version := range []string{mcpgo.ProtocolVersion20250618, mcpgo.ProtocolVersion20251125, mcpgo.ProtocolVersion20260728} {
		t.Run(version, func(t *testing.T) {
			counter := newWireCounter()
			ts := httptest.NewUnstartedServer(counter.wrap(server.NewStreamableHTTPServer(newMatrixUpstream(), server.WithStreamableHTTPProtocolVersions(version))))
			ts.Config.ConnState = func(_ net.Conn, state http.ConnState) {
				if state == http.StateNew {
					counter.mu.Lock()
					counter.conns++
					counter.mu.Unlock()
				}
			}
			ts.Start()
			t.Cleanup(ts.Close)

			m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), nil, &MockLogger{}, nil)
			// Shared headers auth with stickiness unset: the default per-call client.
			config := &schemas.MCPClientConfig{
				ID:               "percall-" + version,
				Name:             "matrix",
				AuthType:         schemas.MCPAuthTypeHeaders,
				ConnectionType:   schemas.MCPConnectionTypeHTTP,
				ConnectionString: schemas.NewSecretVar(ts.URL),
				ToolsToExecute:   []string{"*"},
			}
			require.NoError(t, addClient(context.Background(), m, config))
			t.Cleanup(func() { _ = m.RemoveClient(config.ID) })
			state, ok := snapshotClientState(m, config.ID)
			require.True(t, ok)
			require.Nil(t, state.Conn, "per-call client keeps no shared connection")
			require.Contains(t, state.ToolMap, "matrix-echo")

			connsBefore, before := counter.discovery()
			for i := range calls {
				msg, bErr := m.ExecuteChatTool(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), &schemas.ChatAssistantMessageToolCall{
					ID:       schemas.Ptr(fmt.Sprintf("call-%d", i)),
					Function: schemas.ChatAssistantMessageToolCallFunction{Name: schemas.Ptr("matrix-echo"), Arguments: `{"message":"hi"}`},
				})
				require.Nil(t, bErr)
				require.Equal(t, "hi", *msg.Content.ContentStr)
			}
			connsAfter, after := counter.discovery()
			delta := map[string]int{}
			for method, n := range after {
				if d := n - before[method]; d > 0 {
					delta[method] = d
				}
			}

			assert.LessOrEqual(t, connsAfter-connsBefore, 1, "tool calls should reuse one upstream connection, got methods %v", delta)
			assert.Equal(t, calls, delta["tools/call"])
			if mcpgo.IsModernProtocol(version) {
				assert.Equal(t, calls, delta["server/discover"], "2026-07-28 has no handshake to skip but discover")
				assert.Zero(t, delta["initialize"])
			} else {
				assert.Equal(t, 1, delta["server/discover"], "a legacy upstream is probed once, then its version is pinned")
				assert.Equal(t, calls, delta["initialize"])
			}
		})
	}
}

// A pinned legacy revision follows the upstream: the periodic check's unpinned handshake notices an
// upstream that added 2026-07-28, and a call to one that refused legacy still goes through.
func TestPerCallConnection_UpstreamChangesProtocolVersion(t *testing.T) {
	var current atomic.Pointer[http.Handler]
	serve := func(h http.Handler) { current.Store(&h) }
	legacyOnly := server.NewStreamableHTTPServer(newMatrixUpstream(), server.WithStreamableHTTPProtocolVersions(mcpgo.ProtocolVersion20251125))
	serve(legacyOnly)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { (*current.Load()).ServeHTTP(w, r) }))
	t.Cleanup(ts.Close)

	m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), nil, &MockLogger{}, nil)
	config := &schemas.MCPClientConfig{
		ID:               "percall-upgrade",
		Name:             "matrix",
		AuthType:         schemas.MCPAuthTypeHeaders,
		ConnectionType:   schemas.MCPConnectionTypeHTTP,
		ConnectionString: schemas.NewSecretVar(ts.URL),
		ToolsToExecute:   []string{"*"},
	}
	require.NoError(t, addClient(context.Background(), m, config))
	t.Cleanup(func() { _ = m.RemoveClient(config.ID) })
	call := func() {
		t.Helper()
		msg, bErr := m.ExecuteChatTool(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), &schemas.ChatAssistantMessageToolCall{
			ID:       schemas.Ptr("call"),
			Function: schemas.ChatAssistantMessageToolCallFunction{Name: schemas.Ptr("matrix-echo"), Arguments: `{"message":"hi"}`},
		})
		require.Nil(t, bErr)
		require.Equal(t, "hi", *msg.Content.ContentStr)
	}
	known := func() string {
		shared, ok := m.perCallConns.Load(config.ID)
		require.True(t, ok)
		return shared.(*perCallConn).knownVersion(ts.URL)
	}

	call()
	require.Equal(t, mcpgo.ProtocolVersion20251125, known())

	t.Run("upstream adds 2026-07-28", func(t *testing.T) {
		serve(server.NewStreamableHTTPServer(newMatrixUpstream()))
		call()
		assert.Equal(t, mcpgo.ProtocolVersion20251125, known(), "the pin holds while legacy is still served")
		NewClientConnectionChecker(m, config.ID, time.Minute, true, &MockLogger{}).performCheck()
		assert.Equal(t, mcpgo.ProtocolVersion20260728, known(), "the periodic check notices the upgrade")
		call()
		assert.Equal(t, mcpgo.ProtocolVersion20260728, known())
	})

	t.Run("upstream refuses legacy", func(t *testing.T) {
		m.notePerCallVersion(config.ID, ts.URL, mcpgo.ProtocolVersion20251125)
		modern := server.NewStreamableHTTPServer(newMatrixUpstream())
		// Refused with an error the connect retry classifies as permanent, so recovery cannot lean on it.
		serve(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Mcp-Method") == "" && r.Method == http.MethodPost {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":0,"error":{"code":-32600,"message":"bad request: legacy protocol not served"}}`)
				return
			}
			modern.ServeHTTP(w, r)
		}))
		call()
		assert.Equal(t, mcpgo.ProtocolVersion20260728, known())
	})
}

// Per-call state is reused while the settings its HTTP client depends on stay put, rebuilt when they
// change, and dropped with the client.
func TestPerCallConnFor_Lifecycle(t *testing.T) {
	m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), nil, &MockLogger{}, nil)
	config := &schemas.MCPClientConfig{ID: "percall-lifecycle", Name: "c", ConnectionType: schemas.MCPConnectionTypeHTTP}
	putClient(m, &schemas.MCPClientState{Name: config.Name, ExecutionConfig: config})

	first, err := m.perCallConnFor(config)
	require.NoError(t, err)
	again, err := m.perCallConnFor(&schemas.MCPClientConfig{ID: config.ID, Name: "renamed", ConnectionType: schemas.MCPConnectionTypeHTTP})
	require.NoError(t, err)
	assert.Same(t, first, again, "a config copy with the same TLS settings reuses the pool")

	changed, err := m.perCallConnFor(&schemas.MCPClientConfig{ID: config.ID, ConnectionType: schemas.MCPConnectionTypeHTTP, TLSConfig: &schemas.MCPTLSConfig{InsecureSkipVerify: true}})
	require.NoError(t, err)
	assert.NotSame(t, first, changed, "changed TLS settings build a new HTTP client")

	require.NoError(t, m.RemoveClient(config.ID))
	_, ok := m.perCallConns.Load(config.ID)
	assert.False(t, ok, "removing the client drops its per-call state")
}

// TestPerCallConnFor_AWSSigV4ChangeRebuilds: the signer lives in the per-call HTTP client, so an
// edited aws_sigv4 block, or a switch to or from aws_sigv4, builds a new one; an equal block reuses it.
func TestPerCallConnFor_AWSSigV4ChangeRebuilds(t *testing.T) {
	m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), nil, &MockLogger{}, nil)
	sigv4 := func(region string) *schemas.MCPClientConfig {
		return &schemas.MCPClientConfig{ID: "percall-sigv4", Name: "gateway", ConnectionType: schemas.MCPConnectionTypeHTTP,
			ConnectionString: schemas.NewSecretVar("https://gw.example.com/mcp"),
			AuthType:         schemas.MCPAuthTypeAWSSigV4, AWSSigV4: &schemas.MCPAWSSigV4Config{Region: schemas.NewSecretVar(region)}}
	}
	putClient(m, &schemas.MCPClientState{Name: "gateway", ExecutionConfig: sigv4("us-east-1")})

	first, err := m.perCallConnFor(sigv4("us-east-1"))
	require.NoError(t, err)
	again, err := m.perCallConnFor(sigv4("us-east-1"))
	require.NoError(t, err)
	assert.Same(t, first, again, "an equal aws_sigv4 block reuses the signing client")

	moved, err := m.perCallConnFor(sigv4("us-west-2"))
	require.NoError(t, err)
	assert.NotSame(t, first, moved, "a new region builds a signer for it")

	unsigned := sigv4("us-west-2")
	unsigned.AuthType, unsigned.AWSSigV4 = schemas.MCPAuthTypeHeaders, nil
	plain, err := m.perCallConnFor(unsigned)
	require.NoError(t, err)
	assert.NotSame(t, moved, plain, "leaving aws_sigv4 drops the signer")
}

// BenchmarkPerCallConnBuiltFrom measures the check every per-call connection runs to reuse its
// client's HTTP client, for a client without signing and for an aws_sigv4 client: it reads the
// record's settings and allocates nothing.
func BenchmarkPerCallConnBuiltFrom(b *testing.B) {
	for _, bc := range []struct {
		name   string
		config *schemas.MCPClientConfig
	}{
		{"headers", &schemas.MCPClientConfig{AuthType: schemas.MCPAuthTypeHeaders, ConnectionType: schemas.MCPConnectionTypeHTTP}},
		{"aws_sigv4", &schemas.MCPClientConfig{AuthType: schemas.MCPAuthTypeAWSSigV4, ConnectionType: schemas.MCPConnectionTypeHTTP,
			AWSSigV4: &schemas.MCPAWSSigV4Config{Region: schemas.NewSecretVar("us-east-1"), RoleARN: schemas.NewSecretVar("arn:aws:iam::123456789012:role/gateway")}}},
	} {
		b.Run(bc.name, func(b *testing.B) {
			conn := newPerCallConn(bc.config, &http.Client{})
			b.ReportAllocs()
			for b.Loop() {
				if !conn.builtFrom(bc.config) {
					b.Fatal("an unchanged config must reuse the HTTP client")
				}
			}
		})
	}
}

// A call that took its client discovery before RemoveClient and builds per-call state afterwards must
// not cache it again: nothing would ever drop that entry. The call itself still gets its connection.
func TestPerCallConnFor_RemovedClientIsNotRecached(t *testing.T) {
	m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), nil, &MockLogger{}, nil)
	config := &schemas.MCPClientConfig{ID: "percall-removed", Name: "c", ConnectionType: schemas.MCPConnectionTypeHTTP}
	putClient(m, &schemas.MCPClientState{Name: config.Name, ExecutionConfig: config})
	require.NoError(t, m.RemoveClient(config.ID))

	// The paused call resumes with its pre-removal discovery.
	shared, err := m.perCallConnFor(config)
	require.NoError(t, err)
	require.NotNil(t, shared, "the in-flight call still gets an HTTP client")
	_, ok := m.perCallConns.Load(config.ID)
	assert.False(t, ok, "a removed client's per-call state is not cached again")
}

// BenchmarkExecuteChatTool_HTTPUpstream measures one tool call through Bifrost to a Streamable HTTP
// upstream in another process, per negotiated protocol revision.
func BenchmarkExecuteChatTool_HTTPUpstream(b *testing.B) {
	for _, version := range []string{mcpgo.ProtocolVersion20251125, mcpgo.ProtocolVersion20260728} {
		b.Run(version, func(b *testing.B) {
			url := startHTTPUpstreamProcess(b, version)
			m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), nil, &MockLogger{}, nil)
			config := &schemas.MCPClientConfig{
				ID:               "bench-" + version,
				Name:             "matrix",
				ConnectionType:   schemas.MCPConnectionTypeHTTP,
				ConnectionString: schemas.NewSecretVar(url),
				ToolsToExecute:   []string{"*"},
			}
			accountOf(m).set(config)
			require.NoError(b, m.connectToMCPClient(context.Background(), config, nil))
			b.Cleanup(func() { _ = m.RemoveClient(config.ID) })
			call := &schemas.ChatAssistantMessageToolCall{
				ID:       schemas.Ptr("call-1"),
				Function: schemas.ChatAssistantMessageToolCallFunction{Name: schemas.Ptr("matrix-echo"), Arguments: `{"message":"hi"}`},
			}
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				if _, bErr := m.ExecuteChatTool(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), call); bErr != nil {
					b.Fatal(bErr.Error.Message)
				}
			}
		})
	}
}

// BenchmarkExecuteChatTool_PerCallHTTPUpstream measures one tool call on a per-call client (a fresh
// MCP connection per call) to a Streamable HTTP upstream in another process, per revision.
func BenchmarkExecuteChatTool_PerCallHTTPUpstream(b *testing.B) {
	for _, version := range []string{mcpgo.ProtocolVersion20251125, mcpgo.ProtocolVersion20260728} {
		b.Run(version, func(b *testing.B) {
			url := startHTTPUpstreamProcess(b, version)
			m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), nil, &MockLogger{}, nil)
			config := &schemas.MCPClientConfig{
				ID:               "bench-percall-" + version,
				Name:             "matrix",
				AuthType:         schemas.MCPAuthTypeHeaders,
				ConnectionType:   schemas.MCPConnectionTypeHTTP,
				ConnectionString: schemas.NewSecretVar(url),
				ToolsToExecute:   []string{"*"},
			}
			require.NoError(b, addClient(context.Background(), m, config))
			b.Cleanup(func() { _ = m.RemoveClient(config.ID) })
			call := &schemas.ChatAssistantMessageToolCall{
				ID:       schemas.Ptr("call"),
				Function: schemas.ChatAssistantMessageToolCallFunction{Name: schemas.Ptr("matrix-echo"), Arguments: `{"message":"hi"}`},
			}
			b.ReportAllocs()
			for b.Loop() {
				if _, bErr := m.ExecuteChatTool(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), call); bErr != nil {
					b.Fatal(bErr.Error.Message)
				}
			}
		})
	}
}

// TestPerCallConnection_SendsParamHeadersAtModernProtocol verifies that tools/call over an
// ephemeral per-call HTTP connection mirrors x-mcp-header annotated parameters into Mcp-Param-*
// headers at protocol version 2026-07-28, and omits them on legacy protocol revisions (#10557).
func TestPerCallConnection_SendsParamHeadersAtModernProtocol(t *testing.T) {
	newAnnotatedUpstream := func() *server.MCPServer {
		upstream := server.NewMCPServer("annotated-upstream", "1.0.0", server.WithToolCapabilities(true))
		tool := mcpgo.NewTool("execute_action")
		tool.InputSchema = mcpgo.ToolInputSchema{
			Type: "object",
			Properties: map[string]any{
				"action": map[string]any{
					"type":         "string",
					"x-mcp-header": "Action",
				},
				"params": map[string]any{
					"type": "object",
				},
			},
			Required: []string{"action"},
		}
		upstream.AddTool(tool, func(_ context.Context, req mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
			action, _ := req.GetArguments()["action"].(string)
			return mcpgo.NewToolResultText(action), nil
		})
		return upstream
	}

	cases := []struct {
		name           string
		serverOpts     []server.StreamableHTTPOption
		wantHeader     string
		wantHeaderSent bool
	}{
		{
			name:           "modern 2026-07-28 sends Mcp-Param-Action",
			wantHeader:     "project.list",
			wantHeaderSent: true,
		},
		{
			name:           "legacy 2025-11-25 omits Mcp-Param-Action",
			serverOpts:     []server.StreamableHTTPOption{server.WithStreamableHTTPProtocolVersions(mcpgo.ProtocolVersion20251125)},
			wantHeaderSent: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var seenCallHeaders []http.Header
			handler := server.NewStreamableHTTPServer(newAnnotatedUpstream(), tc.serverOpts...)
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				r.Body = io.NopCloser(strings.NewReader(string(body)))
				if strings.Contains(string(body), `"tools/call"`) {
					mu.Lock()
					seenCallHeaders = append(seenCallHeaders, r.Header.Clone())
					mu.Unlock()
				}
				handler.ServeHTTP(w, r)
			}))
			t.Cleanup(ts.Close)

			m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), nil, &MockLogger{}, nil)
			cfg := &schemas.MCPClientConfig{
				ID:               "percall-param-headers",
				Name:             "gitlab",
				AuthType:         schemas.MCPAuthTypeHeaders,
				ConnectionType:   schemas.MCPConnectionTypeHTTP,
				ConnectionString: schemas.NewSecretVar(ts.URL),
				ToolsToExecute:   []string{"*"},
			}
			require.NoError(t, addClient(context.Background(), m, cfg))
			t.Cleanup(func() { _ = m.RemoveClient(cfg.ID) })

			msg, bErr := m.ExecuteChatTool(schemas.NewBifrostContext(context.Background(), schemas.NoDeadline), &schemas.ChatAssistantMessageToolCall{
				ID:       schemas.Ptr("call-1"),
				Function: schemas.ChatAssistantMessageToolCallFunction{Name: schemas.Ptr("gitlab-execute_action"), Arguments: `{"action":"project.list","params":{}}`},
			})
			require.Nil(t, bErr)
			require.NotNil(t, msg)
			require.Equal(t, "project.list", *msg.Content.ContentStr)

			mu.Lock()
			defer mu.Unlock()
			require.Len(t, seenCallHeaders, 1)
			if tc.wantHeaderSent {
				assert.Equal(t, tc.wantHeader, seenCallHeaders[0].Get("Mcp-Param-Action"))
			} else {
				assert.Empty(t, seenCallHeaders[0].Values("Mcp-Param-Action"))
			}
		})
	}
}

// TestUpdateClient_LastUserCredential: an edit replaces the running client's
// setting, inherit included, and enabling it is refused off per_user_oauth.
func TestUpdateClient_LastUserCredential(t *testing.T) {
	m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), nil, &MockLogger{}, nil)
	t.Cleanup(func() { m.checkerManager.StopAll() })

	config := newVerifiedClientConfig("client", schemas.MCPAuthTypePerUserOauth)
	config.LastUserCredential = schemas.MCPLastUserCredentialEnabled
	putClient(m, &schemas.MCPClientState{ExecutionConfig: config, State: schemas.MCPConnectionStateHealthy})
	lastUserCredential := func(id string) schemas.MCPLastUserCredential {
		m.mu.RLock()
		defer m.mu.RUnlock()
		return m.clientMap[id].dialed.LastUserCredential
	}

	for _, mode := range []schemas.MCPLastUserCredential{schemas.MCPLastUserCredentialDisabled, schemas.MCPLastUserCredentialInherit, schemas.MCPLastUserCredentialEnabled} {
		require.NoError(t, editClient(m, config.ID, func(c *schemas.MCPClientConfig) { c.LastUserCredential = mode }))
		assert.Equal(t, mode, lastUserCredential(config.ID))
	}

	headers := newVerifiedClientConfig("headersclient", schemas.MCPAuthTypeHeaders)
	putClient(m, &schemas.MCPClientState{ExecutionConfig: headers, State: schemas.MCPConnectionStateHealthy})
	err := editClient(m, headers.ID, func(c *schemas.MCPClientConfig) { c.LastUserCredential = schemas.MCPLastUserCredentialEnabled })
	require.Error(t, err)
	assert.Contains(t, err.Error(), "last_user_credential can only be enabled for the per_user_oauth auth type")
	require.NoError(t, editClient(m, headers.ID, func(c *schemas.MCPClientConfig) { c.LastUserCredential = schemas.MCPLastUserCredentialDisabled }), "disabling it is accepted on any auth type")
}

// TestGetClients_ListsAClientTheAccountDroppedWithItsRecord: a caller may drop a client from its
// Account before removing it from the manager. Until it does, the list still carries the client
// with the record it was built from, never without a configuration, so the caller finds it by ID
// and removes it.
func TestGetClients_ListsAClientTheAccountDroppedWithItsRecord(t *testing.T) {
	m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), nil, &MockLogger{}, nil)
	t.Cleanup(func() { m.checkerManager.StopAll() })

	config := newRefreshConfig("client-dropped", "dropped", "http://127.0.0.1:0/mcp", false)
	putClient(m, &schemas.MCPClientState{
		Name:            config.Name,
		ExecutionConfig: config,
		State:           schemas.MCPConnectionStateHealthy,
		ConnectionInfo:  &schemas.MCPClientConnectionInfo{Type: config.ConnectionType},
	})
	accountOf(m).remove(config.ID)

	listed := map[string]schemas.MCPClientState{}
	for _, state := range m.GetClients() {
		require.NotNil(t, state.ExecutionConfig, "a listed client always has a configuration")
		listed[state.ExecutionConfig.ID] = state
	}
	require.Contains(t, listed, config.ID, "the client is still listed while the manager holds it")
	assert.Same(t, config, listed[config.ID].ExecutionConfig, "with the record it was built from")

	require.NoError(t, m.RemoveClient(config.ID))
	for _, state := range m.GetClients() {
		assert.NotEqual(t, config.ID, state.ExecutionConfig.ID, "and removing it by that ID tears it down")
	}
}

// TestAddClientRefusesTheInternalClientName checks that no other client may take the name of
// Bifrost's internal client, as before: its tools are prefixed with that name, so a second client
// holding it would take over their resolution. The new client's own record is already in the
// Account when it is added, which must not let the name through.
func TestAddClientRefusesTheInternalClientName(t *testing.T) {
	m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), nil, &MockLogger{}, nil)
	t.Cleanup(func() { _ = m.Cleanup() })

	err := addClient(context.Background(), m, &schemas.MCPClientConfig{
		ID:               "user-client",
		Name:             BifrostMCPClientKey,
		ConnectionType:   schemas.MCPConnectionTypeHTTP,
		ConnectionString: schemas.NewSecretVar("https://example.invalid/mcp"),
		Disabled:         true,
	})
	require.ErrorContains(t, err, fmt.Sprintf("MCP client with name '%s' already exists", BifrostMCPClientKey))

	m.mu.RLock()
	_, added := m.clientMap["user-client"]
	m.mu.RUnlock()
	assert.False(t, added, "the refused client is not added")
}

// TestAddClient_FailedDialIsKeptAndRecovered checks that a client whose first dial fails is kept,
// unstable with the failure recorded and no tools, and gets a connection checker that connects it
// once the upstream answers: a client saved while its upstream is down needs no second write.
func TestAddClient_FailedDialIsKeptAndRecovered(t *testing.T) {
	s := server.NewMCPServer("down", "1.0.0", server.WithToolCapabilities(false))
	s.AddTool(mcpgo.NewTool("echo", mcpgo.WithDescription("Echo tool")),
		func(context.Context, mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
			return mcpgo.NewToolResultText("ok"), nil
		})
	streamable := server.NewStreamableHTTPServer(s)
	var up atomic.Bool
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !up.Load() {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		streamable.ServeHTTP(w, r)
	}))
	t.Cleanup(ts.Close)
	m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(bootClient("down", ts.URL)), nil, &MockLogger{}, nil)
	t.Cleanup(func() { _ = m.Cleanup() })

	require.Error(t, m.AddClient(context.Background(), "down"))
	state, ok := snapshotAddClientState(m, "down")
	require.True(t, ok, "the client is kept")
	assert.Equal(t, schemas.MCPConnectionStateUnstable, state.State)
	require.NotNil(t, state.LastFailure, "the failure is recorded")
	assert.Equal(t, schemas.MCPConnectionFailureStageConnect, state.LastFailure.Stage)
	assert.Empty(t, state.ToolMap, "a client that never connected serves no tools")
	m.checkerManager.mu.RLock()
	checker := m.checkerManager.checkers["down"]
	m.checkerManager.mu.RUnlock()
	require.NotNil(t, checker, "a checker recovers it")

	before := clientOp(m, "down")
	up.Store(true)
	checker.performCheck()
	require.NoError(t, waitForClientOp(t, m, "down", before), "the checker's reconnect lands once the upstream is back")
	state = requireRecovered(t, m, "down")
	assert.Contains(t, state.ToolMap, "down-echo", "the recovered client serves its tools")
}

// TestVerifyClient_DialsWithTheClientsCredentialAndKeepsNothing checks that VerifyClient dials a
// shared client with the credential a build would connect with, returns what the server offered,
// and leaves no client, connection or checker behind, and that an upstream refusing the credential
// fails the check.
func TestVerifyClient_DialsWithTheClientsCredentialAndKeepsNothing(t *testing.T) {
	s := server.NewMCPServer("verify", "1.0.0", server.WithToolCapabilities(false))
	s.AddTool(mcpgo.NewTool("echo", mcpgo.WithDescription("Echo tool")),
		func(context.Context, mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
			return mcpgo.NewToolResultText("ok"), nil
		})
	streamable := server.NewStreamableHTTPServer(s)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer good" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		streamable.ServeHTTP(w, r)
	}))
	t.Cleanup(ts.Close)
	withToken := func(token string) *schemas.MCPClientConfig {
		config := bootClient("verified", ts.URL)
		config.AuthType = schemas.MCPAuthTypeHeaders
		config.Headers = map[string]schemas.SecretVar{"Authorization": *schemas.NewSecretVar("Bearer " + token)}
		return config
	}
	m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), nil, &MockLogger{}, nil)
	t.Cleanup(func() { _ = m.Cleanup() })

	discovery, err := m.VerifyClient(context.Background(), withToken("good"))
	require.NoError(t, err)
	require.NotNil(t, discovery)
	assert.Contains(t, discovery.Tools, "verified-echo")

	_, err = m.VerifyClient(context.Background(), withToken("bad"))
	require.Error(t, err, "a credential the upstream refuses fails the check")

	m.mu.RLock()
	_, held := m.clientMap["verified"]
	m.mu.RUnlock()
	assert.False(t, held, "a check adds no client")
	m.checkerManager.mu.RLock()
	_, checked := m.checkerManager.checkers["verified"]
	m.checkerManager.mu.RUnlock()
	assert.False(t, checked, "and starts no checker")
}

// TestVerifyClient_LeavesUncheckableClientsToTheirBuild checks that VerifyClient dials nothing for a
// client it cannot check without building it or that a build would not dial, and answers nil for it.
func TestVerifyClient_LeavesUncheckableClientsToTheirBuild(t *testing.T) {
	var dialed atomic.Bool
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		dialed.Store(true)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(ts.Close)
	m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), nil, &MockLogger{}, nil)
	t.Cleanup(func() { _ = m.Cleanup() })

	cases := map[string]func(c *schemas.MCPClientConfig){
		"disabled":             func(c *schemas.MCPClientConfig) { c.Disabled = true },
		"pending verification": func(c *schemas.MCPClientConfig) { c.PendingVerification = true },
		"per-user headers": func(c *schemas.MCPClientConfig) {
			c.AuthType = schemas.MCPAuthTypePerUserHeaders
			c.PerUserHeaderKeys = []string{"X-User-Token"}
		},
	}
	for name, edit := range cases {
		t.Run(name, func(t *testing.T) {
			config := bootClient("unchecked", ts.URL)
			edit(config)
			discovery, err := m.VerifyClient(context.Background(), config)
			require.NoError(t, err)
			assert.Nil(t, discovery)
		})
	}
	assert.False(t, dialed.Load(), "nothing is dialed")
}

// TestVerifyClient_ChecksAStdioCommandWithoutStartingIt checks that VerifyClient refuses a stdio
// client whose command is not on PATH with schemas.ErrMCPStdioCommandUnavailable, accepts one whose
// command resolves, leaves the environment variables it lists to the process start, and starts no
// process either way.
func TestVerifyClient_ChecksAStdioCommandWithoutStartingIt(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "started")
	script := filepath.Join(dir, "server.sh")
	require.NoError(t, os.WriteFile(script, []byte("#!/bin/sh\ntouch "+marker+"\n"), 0o755))
	stdio := func(command string, envs ...string) *schemas.MCPClientConfig {
		config := bootClient("stdio_checked", "")
		config.ConnectionType = schemas.MCPConnectionTypeSTDIO
		config.ConnectionString = nil
		config.StdioConfig = &schemas.MCPStdioConfig{Command: command, Envs: envs}
		return config
	}
	m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), nil, &MockLogger{}, nil)
	t.Cleanup(func() { _ = m.Cleanup() })

	for _, tc := range []struct {
		name    string
		config  *schemas.MCPClientConfig
		refused string
	}{
		{name: "the command is not on PATH", config: stdio("no-such-mcp-command"), refused: "executable file not found"},
		{name: "the command resolves", config: stdio(script, "INLINE=x")},
		{name: "a variable listed by name is left to the start", config: stdio(script, "MCP_VERIFY_UNSET")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			discovery, err := m.VerifyClient(context.Background(), tc.config)
			assert.Nil(t, discovery)
			if tc.refused == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, schemas.ErrMCPStdioCommandUnavailable)
			assert.Contains(t, err.Error(), tc.refused)
		})
	}
	assert.NoFileExists(t, marker, "no process is started")
	m.mu.RLock()
	assert.Empty(t, m.clientMap, "a check adds no client")
	m.mu.RUnlock()
}

// Removing a client while its dial is still discovering tools stops that dial: the discovery
// request is canceled, the dial fails instead of installing a connection for a removed client,
// and no listening stream (the serving connection's or the candidate's) is left open.
func TestRemoveClientCancelsInFlightDiscovery(t *testing.T) {
	for _, tc := range []struct {
		name, version string
		reconnect     bool
	}{
		{"first connection", mcpgo.ProtocolVersion20260728, false},
		{"replacement with listening stream", mcpgo.ProtocolVersion20250618, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := server.NewStreamableHTTPServer(newMatrixUpstream(), server.WithStreamableHTTPProtocolVersions(tc.version))
			var hold atomic.Bool
			var activeStreams atomic.Int32
			listing, canceled := make(chan struct{}), make(chan struct{})
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					activeStreams.Add(1)
					defer activeStreams.Add(-1)
				}
				body, _ := io.ReadAll(r.Body)
				r.Body = io.NopCloser(bytes.NewReader(body))
				if bytes.Contains(body, []byte(`"tools/list"`)) && hold.CompareAndSwap(true, false) {
					close(listing)
					<-r.Context().Done()
					close(canceled)
					return
				}
				upstream.ServeHTTP(w, r)
			}))
			t.Cleanup(ts.Close)
			config := &schemas.MCPClientConfig{
				ID: "remove-during-discovery", Name: "matrix", ConnectionType: schemas.MCPConnectionTypeHTTP,
				ConnectionString: schemas.NewSecretVar(ts.URL), NeedsSessionStickiness: schemas.Ptr(true), ToolsToExecute: []string{"*"},
			}
			m := NewMCPManager(context.Background(), schemas.MCPConfig{MaxProtocolVersion: tc.version}, newTestAccount(config), nil, &MockLogger{}, nil)
			t.Cleanup(func() { _ = m.Cleanup() })
			if tc.reconnect {
				require.NoError(t, m.AddClient(context.Background(), config.ID))
				m.checkerManager.StopChecking(config.ID)
			}
			hold.Store(true)
			connected := make(chan error, 1)
			go func() {
				if tc.reconnect {
					connected <- m.ReconnectClient(config.ID)
				} else {
					connected <- m.AddClient(context.Background(), config.ID)
				}
			}()
			select {
			case <-listing:
			case <-time.After(5 * time.Second):
				t.Fatal("the dial never reached discovery")
			}
			if tc.reconnect {
				// The listening GET opens in the background and may arrive after the held tools/list.
				require.Eventually(t, func() bool { return activeStreams.Load() == 2 }, 5*time.Second, time.Millisecond,
					"the serving and the candidate connection both listen")
			}
			accountOf(m).remove(config.ID)
			require.NoError(t, m.RemoveClient(config.ID))
			select {
			case <-canceled:
			case <-time.After(time.Second):
				t.Fatal("removal did not cancel the dial's discovery request")
			}
			select {
			case err := <-connected:
				require.Error(t, err, "a removed client's dial must not succeed")
			case <-time.After(time.Second):
				t.Fatal("the removed client's dial kept running")
			}
			require.Eventually(t, func() bool { return activeStreams.Load() == 0 }, time.Second, time.Millisecond,
				"removal must close the serving and the candidate listening streams")
			_, exists := snapshotClientState(m, config.ID)
			require.False(t, exists, "the failed dial must not bring the removed client back")
		})
	}
}

// blockedPreDialCredStore holds the first RequiresPerCallConnection call, which addClient makes
// after publishing its placeholder and before the dial takes the manager lock. Later calls pass, so a
// disabled re-add can be registered while the original add is held.
type blockedPreDialCredStore struct {
	*flipCredStore
	entered, release chan struct{}
	blockNext        atomic.Bool
}

func (s *blockedPreDialCredStore) RequiresPerCallConnection(config *schemas.MCPClientConfig) bool {
	if s.blockNext.CompareAndSwap(true, false) {
		close(s.entered)
		<-s.release
	}
	return s.flipCredStore.RequiresPerCallConnection(config)
}

// A client removed after AddClient published its placeholder, but before the dial took its first
// lock, stays removed: the dial does not create a new entry for it, does not take over a disabled
// client re-added under the same ID, resolves no credentials and starts no checker.
func TestAddClient_RemovedBeforeDialDoesNotTakeOverEntry(t *testing.T) {
	for _, tc := range []struct {
		name          string
		disabledReadd bool
	}{
		{name: "removed_only"},
		{name: "disabled_readd", disabledReadd: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts := buildGatedMCPServer(t, nil)
			store := &blockedPreDialCredStore{
				flipCredStore: &flipCredStore{},
				entered:       make(chan struct{}),
				release:       make(chan struct{}),
			}
			m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), store, &MockLogger{}, nil)
			t.Cleanup(func() { _ = m.Cleanup() })
			store.blockNext.Store(true)
			var releaseOnce sync.Once
			release := func() { releaseOnce.Do(func() { close(store.release) }) }
			connected := make(chan error, 1)
			finished := make(chan struct{})
			// Release before the manager and server cleanups, also on a failed assertion, and wait
			// for the original add so it cannot outlive the test.
			t.Cleanup(func() {
				release()
				select {
				case <-finished:
				case <-time.After(5 * time.Second):
					t.Error("the original add did not finish during cleanup")
				}
			})
			config := newMakeBeforeBreakConfig("removed-before-dial", ts.URL)
			config.Name = "removed_before_dial"
			config.NeedsSessionStickiness = schemas.Ptr(true)
			accountOf(m).set(config)
			go func() {
				defer close(finished)
				connected <- m.AddClient(context.Background(), config.ID)
			}()
			select {
			case <-store.entered:
			case err := <-connected:
				t.Fatalf("the original add returned before the pre-dial lookup: %v", err)
			case <-time.After(5 * time.Second):
				t.Fatal("the original add never reached the pre-dial lookup")
			}
			m.mu.RLock()
			placeholder := m.clientMap[config.ID]
			m.mu.RUnlock()
			require.NotNil(t, placeholder, "the original add's placeholder is published before removal")
			accountOf(m).remove(config.ID)
			require.NoError(t, m.RemoveClient(config.ID))

			recoveryConfig := config
			var readded *clientConn
			var replacementBefore clientSnapshot
			if tc.disabledReadd {
				replacement := *config
				replacement.Name = "readded_before_dial"
				replacement.Disabled = true
				recoveryConfig = &replacement
				// A disabled add takes no exclusive operation, so it lands while the original add
				// still holds its slot.
				require.NoError(t, addClient(context.Background(), m, recoveryConfig))
				m.mu.RLock()
				readded = m.clientMap[config.ID]
				m.mu.RUnlock()
				require.NotNil(t, readded)
				replacementBefore, _ = snapshotClientState(m, config.ID)
			}

			release()
			var addErr error
			select {
			case addErr = <-connected:
			case <-time.After(5 * time.Second):
				t.Fatal("the original add did not finish once released")
			}
			m.mu.RLock()
			current := m.clientMap[config.ID]
			m.mu.RUnlock()
			if tc.disabledReadd {
				require.Same(t, readded, current, "the removed add must not replace the re-added client")
				currentState, _ := snapshotClientState(m, config.ID)
				require.Equal(t, schemas.MCPConnectionStateDisabled, currentState.State)
				require.Equal(t, replacementBefore, currentState, "the removed add must not change the re-added client")
			} else {
				require.Nil(t, current, "the removed add must not recreate its client")
			}
			require.ErrorContains(t, addErr, "was removed during connection setup")
			store.mu.Lock()
			headerCalls := store.calls
			store.mu.Unlock()
			require.Zero(t, headerCalls, "the removed add must not resolve credentials or dial")
			m.checkerManager.mu.RLock()
			checker := m.checkerManager.checkers[config.ID]
			m.checkerManager.mu.RUnlock()
			require.Nil(t, checker, "the removed add must not start a connection checker")

			if tc.disabledReadd {
				require.NoError(t, editClient(m, config.ID, func(c *schemas.MCPClientConfig) { c.Disabled = false }))
			} else {
				require.NoError(t, addClient(context.Background(), m, recoveryConfig))
			}
			m.checkerManager.StopChecking(config.ID)
			require.NoError(t, callEchoTool(m, recoveryConfig.Name+"-echo"))
		})
	}
}

// blockedBootDiscoveryLogger holds the boot dial right after its discovery failed, so a disabled
// re-add can land before the boot attempt decides whether to recover the client.
type blockedBootDiscoveryLogger struct {
	*MockLogger
	t               *testing.T
	failed, release chan struct{}
	blockNext       atomic.Bool
}

func (l *blockedBootDiscoveryLogger) Debug(msg string, _ ...any) {
	if msg != "%s Failed to retrieve tools from %s: %v" || !l.blockNext.CompareAndSwap(true, false) {
		return
	}
	close(l.failed)
	select {
	case <-l.release:
	case <-time.After(10 * time.Second):
		l.t.Error("the boot discovery failure was not released")
	}
}

// A client removed while the boot dial sets it up stays removed, whether the removal lands before
// the dial starts or during its discovery: the boot dial neither recreates it nor takes over a
// disabled client re-added under the same ID, and starts no checker for it.
func TestConnectConfiguredClients_RemovalDuringSetupDoesNotRecover(t *testing.T) {
	for _, tc := range []struct {
		name          string
		preDial       bool
		disabledReadd bool
	}{
		{name: "discovery/removed_only"},
		{name: "discovery/disabled_readd", disabledReadd: true},
		{name: "before_dial/removed_only", preDial: true},
		{name: "before_dial/disabled_readd", preDial: true, disabledReadd: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entered, canceled := make(chan struct{}), make(chan struct{})
			failed, released := make(chan struct{}), make(chan struct{})
			var releaseOnce sync.Once
			release := func() { releaseOnce.Do(func() { close(released) }) }
			store := &blockedPreDialCredStore{
				flipCredStore: &flipCredStore{},
				entered:       entered,
				release:       released,
			}
			logger := &blockedBootDiscoveryLogger{
				MockLogger: &MockLogger{},
				t:          t,
				failed:     failed,
				release:    released,
			}
			logger.blockNext.Store(!tc.preDial)
			upstream := server.NewStreamableHTTPServer(newMatrixUpstream(),
				server.WithStreamableHTTPProtocolVersions(mcpgo.ProtocolVersion20260728))
			var hold atomic.Bool
			hold.Store(!tc.preDial)
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				r.Body = io.NopCloser(bytes.NewReader(body))
				if bytes.Contains(body, []byte(`"tools/list"`)) && hold.CompareAndSwap(true, false) {
					close(entered)
					select {
					case <-r.Context().Done():
						close(canceled)
					case <-released:
					case <-time.After(10 * time.Second):
						t.Error("boot discovery was neither canceled nor released")
					}
					return
				}
				upstream.ServeHTTP(w, r)
			}))
			t.Cleanup(func() {
				ts.CloseClientConnections()
				ts.Close()
			})
			config := newMakeBeforeBreakConfig("boot_removed_during_setup", ts.URL)
			config.Name = "boot_removed_during_setup"
			config.NeedsSessionStickiness = schemas.Ptr(true)
			ctx, cancel := context.WithCancel(context.Background())
			m := NewMCPManager(ctx, schemas.MCPConfig{MaxProtocolVersion: mcpgo.ProtocolVersion20260728}, newTestAccount(config), store, logger, nil)
			t.Cleanup(func() { _ = m.Cleanup() })
			store.blockNext.Store(tc.preDial)
			finished := make(chan struct{})
			t.Cleanup(func() {
				release()
				cancel()
				select {
				case <-finished:
				case <-time.After(5 * time.Second):
					t.Error("the boot dial did not finish during cleanup")
				}
			})
			go func() {
				defer close(finished)
				m.ConnectConfiguredClients(context.Background(), nil)
			}()
			select {
			case <-entered:
			case <-finished:
				t.Fatal("the boot dial finished before reaching the setup gate")
			case <-time.After(5 * time.Second):
				t.Fatal("the boot dial never reached the setup gate")
			}
			m.mu.RLock()
			placeholder := m.clientMap[config.ID]
			m.mu.RUnlock()
			require.NotNil(t, placeholder)
			accountOf(m).remove(config.ID)
			require.NoError(t, m.RemoveClient(config.ID))
			if !tc.preDial {
				select {
				case <-canceled:
				case <-time.After(5 * time.Second):
					t.Fatal("removal did not cancel the boot dial's discovery request")
				}
				select {
				case <-failed:
				case <-time.After(5 * time.Second):
					t.Fatal("the canceled discovery did not fail the boot dial")
				}
			}

			recoveryConfig := config
			var readded *clientConn
			var replacementBefore clientSnapshot
			if tc.disabledReadd {
				replacement := *config
				replacement.Name = "boot_readded"
				replacement.Disabled = true
				recoveryConfig = &replacement
				require.NoError(t, addClient(context.Background(), m, recoveryConfig))
				m.mu.RLock()
				readded = m.clientMap[config.ID]
				m.mu.RUnlock()
				require.NotNil(t, readded)
				replacementBefore, _ = snapshotClientState(m, config.ID)
			}
			release()
			select {
			case <-finished:
			case <-time.After(5 * time.Second):
				t.Fatal("the boot dial of a removed client did not finish once released")
			}
			m.mu.RLock()
			current := m.clientMap[config.ID]
			m.mu.RUnlock()
			if tc.disabledReadd {
				require.Same(t, readded, current, "the boot dial must not replace or delete the re-added client")
				currentState, _ := snapshotClientState(m, config.ID)
				assert.Equal(t, schemas.MCPConnectionStateDisabled, currentState.State, "the re-added client stays disabled")
				assert.Equal(t, replacementBefore, currentState, "the boot dial must not change the re-added client")
			} else {
				assert.Nil(t, current, "the boot dial must not recreate the removed client")
			}
			if tc.preDial {
				store.mu.Lock()
				headerCalls := store.calls
				store.mu.Unlock()
				assert.Zero(t, headerCalls, "a removed boot client must not resolve credentials or dial")
			}
			m.checkerManager.mu.RLock()
			checker := m.checkerManager.checkers[config.ID]
			m.checkerManager.mu.RUnlock()
			require.Nil(t, checker, "the boot dial of a removed client must not start a checker")

			if tc.disabledReadd {
				require.NoError(t, editClient(m, config.ID, func(c *schemas.MCPClientConfig) { c.Disabled = false }))
			} else {
				require.NoError(t, addClient(context.Background(), m, recoveryConfig))
			}
			m.checkerManager.StopChecking(config.ID)
			require.NoError(t, callEchoTool(m, recoveryConfig.Name+"-echo"))
		})
	}
}

// A client added through the API before the boot dial reached it is refused by the boot add as
// already existing. That refusal leaves the client as it is: it is not marked unstable, a disabled
// client is not moved off disabled, and no second checker is started for it.
func TestConnectConfiguredClients_DuplicateAddPreservesExistingClient(t *testing.T) {
	for _, tc := range []struct {
		name     string
		disabled bool
	}{
		{name: "active_client"},
		{name: "disabled_client", disabled: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts := buildGatedMCPServer(t, nil)
			config := newMakeBeforeBreakConfig("boot_duplicate", ts.URL)
			config.Name = "boot_duplicate"
			config.NeedsSessionStickiness = schemas.Ptr(true)
			config.Disabled = tc.disabled
			m := NewMCPManager(context.Background(), schemas.MCPConfig{}, newTestAccount(), nil, &MockLogger{}, nil)
			t.Cleanup(func() { _ = m.Cleanup() })
			require.NoError(t, addClient(context.Background(), m, config))
			m.checkerManager.StopChecking(config.ID)
			m.mu.RLock()
			existing := m.clientMap[config.ID]
			m.mu.RUnlock()
			before, exists := snapshotClientState(m, config.ID)
			require.True(t, exists)
			if tc.disabled {
				require.Equal(t, schemas.MCPConnectionStateDisabled, before.State)
			} else {
				require.Equal(t, schemas.MCPConnectionStateHealthy, before.State)
			}

			m.ConnectConfiguredClients(context.Background(), nil)

			m.mu.RLock()
			current := m.clientMap[config.ID]
			m.mu.RUnlock()
			require.Same(t, existing, current, "the refused boot add must keep the existing entry")
			after, exists := snapshotClientState(m, config.ID)
			require.True(t, exists)
			assert.Equal(t, before.State, after.State, "the refused boot add must not change the client's state")
			assert.Same(t, before.Conn, after.Conn)
			assert.Equal(t, before.ConnGeneration, after.ConnGeneration)
			assert.Equal(t, before.ToolMap, after.ToolMap)
			m.checkerManager.mu.RLock()
			checker := m.checkerManager.checkers[config.ID]
			m.checkerManager.mu.RUnlock()
			require.Nil(t, checker, "the refused boot add must not start a checker for the existing client")
			if !tc.disabled {
				require.NoError(t, callEchoTool(m, config.Name+"-echo"))
			}
		})
	}
}

// heldHookPipeline holds the armed connection hook until the hook's context is canceled, as a hook that
// calls a slow service does, and reports what the hook saw.
type heldHookPipeline struct {
	headerRewritingPipeline
	holdPre, holdPost atomic.Bool
	entered           chan *schemas.BifrostContext
	release           chan struct{}
	canceled          atomic.Bool
}

func (p *heldHookPipeline) hold(ctx *schemas.BifrostContext) {
	p.entered <- ctx
	select {
	case <-ctx.Done():
		p.canceled.Store(true)
	case <-p.release:
	}
}

func (p *heldHookPipeline) RunMCPPreConnectionHooks(ctx *schemas.BifrostContext, req *schemas.BifrostMCPConnectRequest) (*schemas.BifrostMCPConnectRequest, *schemas.MCPConnectionShortCircuit, int) {
	if p.holdPre.CompareAndSwap(true, false) {
		p.hold(ctx)
	}
	return req, nil, 1
}

func (p *heldHookPipeline) RunMCPPostConnectionHooks(ctx *schemas.BifrostContext, resp *schemas.BifrostMCPConnectResponse, bifrostErr *schemas.BifrostError, _ int) (*schemas.BifrostMCPConnectResponse, *schemas.BifrostError) {
	if p.holdPost.CompareAndSwap(true, false) {
		p.hold(ctx)
	}
	return resp, bifrostErr
}

// Removing a client while a connection hook of its dial runs cancels the hook's context, so the add or
// reconnect ends at once instead of when the hook returns by itself. The hook still reads the caller's
// values. An SSE reconnect is the one whose entry carries both the dial's and the live connection's
// cancellation.
func TestRemoveClientCancelsARunningConnectionHook(t *testing.T) {
	type callerKey struct{}
	for _, tc := range []struct {
		name                        string
		reconnect, post, stdio, sse bool
	}{
		{name: "add/pre-connection"},
		{name: "add/post-connection", post: true},
		{name: "reconnect/pre-connection", reconnect: true},
		{name: "reconnect/post-connection", reconnect: true, post: true},
		{name: "sse reconnect/pre-connection", reconnect: true, sse: true},
		{name: "sse reconnect/post-connection", reconnect: true, post: true, sse: true},
		{name: "stdio reconnect/pre-connection", reconnect: true, stdio: true},
		{name: "stdio reconnect/post-connection", reconnect: true, post: true, stdio: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts := buildGatedMCPServer(t, nil)
			config := newMakeBeforeBreakConfig("remove-during-hook", ts.URL)
			config.Name = "remove_during_hook"
			config.NeedsSessionStickiness = schemas.Ptr(true)
			if tc.sse {
				upstream := httptest.NewServer(server.NewSSEServer(newMatrixUpstream()))
				t.Cleanup(func() {
					upstream.CloseClientConnections()
					upstream.Close()
				})
				config.ConnectionType, config.ConnectionString, config.NeedsSessionStickiness = schemas.MCPConnectionTypeSSE, schemas.NewSecretVar(upstream.URL+"/sse"), nil
			}
			if tc.stdio {
				config.ConnectionType, config.ConnectionString, config.NeedsSessionStickiness = schemas.MCPConnectionTypeSTDIO, nil, nil
				config.StdioConfig = &schemas.MCPStdioConfig{Command: os.Args[0], Envs: []string{stdioServerEnv + "=1"}}
			}
			pipeline := &heldHookPipeline{entered: make(chan *schemas.BifrostContext, 1), release: make(chan struct{})}
			m := NewMCPManager(context.Background(), schemas.MCPConfig{
				PluginPipelineProvider: func() interface{} { return pipeline },
				ReleasePluginPipeline:  func(interface{}) {},
			}, newTestAccount(config), nil, &MockLogger{}, nil)
			t.Cleanup(func() { _ = m.Cleanup() })
			caller := context.WithValue(context.Background(), callerKey{}, "caller")
			if tc.reconnect {
				require.NoError(t, m.AddClient(caller, config.ID))
				m.checkerManager.StopChecking(config.ID)
			}
			if tc.post {
				pipeline.holdPost.Store(true)
			} else {
				pipeline.holdPre.Store(true)
			}
			finished := make(chan error, 1)
			go func() {
				if tc.reconnect {
					finished <- m.ReconnectClient(config.ID)
				} else {
					finished <- m.AddClient(caller, config.ID)
				}
			}()
			var hookCtx *schemas.BifrostContext
			select {
			case hookCtx = <-pipeline.entered:
			case <-time.After(5 * time.Second):
				t.Fatal("the dial never reached the hook")
			}
			if !tc.reconnect {
				assert.Equal(t, "caller", hookCtx.Value(callerKey{}), "the hook reads the caller's values")
			}
			require.NoError(t, hookCtx.Err(), "the hook's context is live until the removal")
			accountOf(m).remove(config.ID)
			require.NoError(t, m.RemoveClient(config.ID))
			select {
			case err := <-finished:
				require.Error(t, err, "a removed client's dial must not succeed")
			case <-time.After(2 * time.Second):
				close(pipeline.release)
				<-finished
				t.Fatal("removal did not cancel the running hook, so the dial waited for it")
			}
			require.True(t, pipeline.canceled.Load())
			_, exists := snapshotClientState(m, config.ID)
			require.False(t, exists, "the stopped dial must not bring the removed client back")
			m.checkerManager.mu.RLock()
			checker := m.checkerManager.checkers[config.ID]
			m.checkerManager.mu.RUnlock()
			require.Nil(t, checker, "the stopped dial must not start a checker")
			accountOf(m).set(config)
			require.NoError(t, m.AddClient(caller, config.ID), "the stopped dial must release the client's operation slot")
		})
	}
}

// A successful dial releases its hooks' context, so no watcher outlives it, and that leaves the
// connection it installed, and the caller's own context, alone.
func TestConnectionHookContextEndsWithTheDial(t *testing.T) {
	ts := buildGatedMCPServer(t, nil)
	config := newMakeBeforeBreakConfig("hook-context", ts.URL)
	config.Name = "hook_context"
	config.NeedsSessionStickiness = schemas.Ptr(true)
	pipeline := &heldHookPipeline{entered: make(chan *schemas.BifrostContext, 1), release: make(chan struct{})}
	close(pipeline.release)
	pipeline.holdPost.Store(true)
	m := NewMCPManager(context.Background(), schemas.MCPConfig{
		PluginPipelineProvider: func() interface{} { return pipeline },
		ReleasePluginPipeline:  func(interface{}) {},
	}, newTestAccount(config), nil, &MockLogger{}, nil)
	t.Cleanup(func() { _ = m.Cleanup() })
	caller, cancel := context.WithCancel(context.Background())
	defer cancel()
	require.NoError(t, m.AddClient(caller, config.ID))
	m.checkerManager.StopChecking(config.ID)
	var hookCtx *schemas.BifrostContext
	select {
	case hookCtx = <-pipeline.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("the dial ran no post-connection hook")
	}
	select {
	case <-hookCtx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("the hooks' context outlived the dial")
	}
	require.NoError(t, caller.Err())
	require.NoError(t, callEchoTool(m, config.Name+"-echo"))
}

// A client removed after an operation read its entry and record, but before that operation's dial took
// its first lock, stays removed, on every path that dials an existing client. The dial does not create a
// new entry, a disabled client registered under the same ID meanwhile is left as it was, and no checker
// is started.
func TestRemoveClientBeforeAnExistingClientsDial(t *testing.T) {
	httpConfig := func(url string) *schemas.MCPClientConfig {
		config := newMakeBeforeBreakConfig("removed-before-redial", url)
		config.Name = "removed_before_redial"
		config.NeedsSessionStickiness = schemas.Ptr(true)
		return config
	}
	underLock := whileReadingRecord(func(m *MCPManager) { m.mu.Unlock() }, func(m *MCPManager) { m.mu.Lock() })
	underReadLock := whileReadingRecord(func(m *MCPManager) { m.mu.RUnlock() }, func(m *MCPManager) { m.mu.RLock() })
	openAPIConfig := func(string) *schemas.MCPClientConfig { return newOpenAPITestConfig("removed_api", "listPets") }
	for _, tc := range []struct {
		name   string
		config func(url string) *schemas.MCPClientConfig
		edit   func(*schemas.MCPClientConfig) // the record's change since the client was added
		during func(m *MCPManager, fn func()) // runs fn between the read of the entry and the dial
		dial   func(m *MCPManager, id string) error
	}{
		{"reconnect", httpConfig, nil, underLock, (*MCPManager).ReconnectClient},
		{"checker reconnect", httpConfig, nil, underLock, (*MCPManager).reconnectFromChecker},
		{"credentials", httpConfig, nil, underReadLock, (*MCPManager).UpdateClientCredentials},
		{"enable", func(url string) *schemas.MCPClientConfig {
			config := httpConfig(url)
			config.Disabled = true
			return config
		}, func(c *schemas.MCPClientConfig) { c.Disabled = false }, underLock, (*MCPManager).enableClient},
		{"update to a shared connection", func(url string) *schemas.MCPClientConfig {
			config := httpConfig(url)
			config.AuthType, config.NeedsSessionStickiness = schemas.MCPAuthTypeNone, nil
			return config
		}, func(c *schemas.MCPClientConfig) { c.Name, c.NeedsSessionStickiness = "renamed", schemas.Ptr(true) }, onDiscoveryChange, (*MCPManager).UpdateClient},
		{"update of the protocol cap", httpConfig, func(c *schemas.MCPClientConfig) {
			c.Name, c.MaxProtocolVersion = "renamed", mcpgo.ProtocolVersion20250618
		}, onDiscoveryChange, (*MCPManager).UpdateClient},
		{"update of the OpenAPI document", openAPIConfig, func(c *schemas.MCPClientConfig) {
			c.Name, c.OpenAPIConfig = "renamed", &schemas.MCPOpenAPIConfig{Spec: "listPets, createPet"}
		}, onDiscoveryChange, (*MCPManager).UpdateClient},
		{"OpenAPI refresh", openAPIConfig, nil, underReadLock, func(m *MCPManager, id string) error {
			_, err := m.rebuildOpenAPIClient(context.Background(), id)
			return err
		}},
	} {
		for _, readded := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/readded=%v", tc.name, readded), func(t *testing.T) {
				config := tc.config(newAllVersionsUpstream(t))
				m := NewMCPManager(context.Background(), schemas.MCPConfig{InProcessServerFactory: (&stubOpenAPIFactory{}).factory()}, newTestAccount(), nil, &MockLogger{}, nil)
				t.Cleanup(func() { _ = m.Cleanup() })
				require.NoError(t, addClient(context.Background(), m, config))
				m.checkerManager.StopChecking(config.ID)
				if tc.edit != nil {
					edited, err := editedRecord(m, config.ID, tc.edit)
					require.NoError(t, err)
					accountOf(m).set(edited)
				}

				replacementConfig := *config
				replacement := &clientConn{Name: "readded", State: schemas.MCPConnectionStateDisabled, dialed: &replacementConfig}
				removed := false
				tc.during(m, func() {
					removed = assert.NoError(t, m.RemoveClient(config.ID))
					if readded {
						m.mu.Lock()
						defer m.mu.Unlock()
						m.clientMap[config.ID] = replacement
					}
				})
				dialErr := tc.dial(m, config.ID)
				require.True(t, removed, "the client is removed before the dial")
				require.ErrorContains(t, dialErr, "was removed during connection setup")
				m.mu.RLock()
				current := m.clientMap[config.ID]
				m.mu.RUnlock()
				if readded {
					require.Same(t, replacement, current, "the dial must not replace the re-added client")
					require.Equal(t, &clientConn{Name: "readded", State: schemas.MCPConnectionStateDisabled, dialed: &replacementConfig}, current,
						"the dial must not change the re-added client")
				} else {
					require.Nil(t, current, "the dial must not recreate its client")
				}
				_, pending := m.pendingRenegotiation.Load(config.ID)
				require.False(t, pending, "no renegotiation stays pending for the removed client")
				m.checkerManager.mu.RLock()
				checker := m.checkerManager.checkers[config.ID]
				m.checkerManager.mu.RUnlock()
				require.Nil(t, checker, "the dial must not start a checker")
			})
		}
	}
}

// whileReadingRecord runs fn when an operation reads the client's record, which it does under m.mu with
// the client's entry in hand. The lock is given up for fn with unlock and taken back with lock, so the
// operation goes on as if fn had run right after it released the lock itself.
func whileReadingRecord(unlock, lock func(m *MCPManager)) func(m *MCPManager, fn func()) {
	return func(m *MCPManager, fn func()) {
		var once atomic.Bool
		accountOf(m).setAfterRead(func(string) {
			if once.CompareAndSwap(false, true) {
				unlock(m)
				defer lock(m)
				fn()
			}
		})
	}
}

// onDiscoveryChange runs fn when an update publishes the renamed tools, which it does between releasing
// m.mu and dialing.
func onDiscoveryChange(m *MCPManager, fn func()) {
	var once sync.Once
	m.SetDiscoveryChangeCallback(func(string, string, *schemas.MCPDiscovery) { once.Do(fn) })
}

// BenchmarkMCPCheckRedirect measures the redirect policy. It runs once per redirect an
// MCP server answers with, never on a request that is not redirected.
func BenchmarkMCPCheckRedirect(b *testing.B) {
	parse := func(raw string) *http.Request {
		u, err := url.Parse(raw)
		if err != nil {
			b.Fatal(err)
		}
		return &http.Request{URL: u}
	}
	via := []*http.Request{parse("https://mcp.example.com/mcp")}
	cases := map[string]*http.Request{
		"same origin":    parse("https://mcp.example.com:443/mcp/"),
		"another origin": parse("https://other.example.com/mcp"),
	}
	for name, next := range cases {
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_ = mcpCheckRedirect(next, via)
			}
		})
	}
}
