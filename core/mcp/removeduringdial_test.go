package mcp

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	mcpgo "github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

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
				require.EqualValues(t, 2, activeStreams.Load(), "the serving and the candidate connection both listen")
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
	select {
	case <-(<-pipeline.entered).Done():
	case <-time.After(2 * time.Second):
		t.Fatal("the hooks' context outlived the dial")
	}
	require.NoError(t, caller.Err())
	require.NoError(t, callEchoTool(m, config.Name+"-echo"))
}
