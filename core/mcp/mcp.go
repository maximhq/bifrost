package mcp

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/maximhq/bifrost/core/mcp/credstore"
	"github.com/maximhq/bifrost/core/schemas"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/server"
)

// ============================================================================
// CONSTANTS
// ============================================================================

const (
	// MCP defaults and identifiers
	BifrostMCPVersion                   = "1.0.0"           // Version identifier for Bifrost
	BifrostMCPClientName                = "BifrostClient"   // Name for internal Bifrost MCP client
	BifrostMCPClientKey                 = "bifrostInternal" // Key for internal Bifrost client in clientMap
	MCPLogPrefix                        = "[Bifrost MCP]"   // Consistent logging prefix
	MCPClientConnectionEstablishTimeout = 30 * time.Second  // Timeout for MCP client connection establishment
	// MCPSharedAuthRetryReconnectBudget is the longest a failing shared-connection
	// tool call waits for the reconnect it triggered before surfacing the original
	// auth failure. The reconnect itself keeps running in the background when the
	// budget elapses. Also capped by the calling request's own remaining deadline.
	MCPSharedAuthRetryReconnectBudget = 10 * time.Second
)

// ============================================================================
// TYPE DEFINITIONS
// ============================================================================

// MCPManager manages MCP integration for Bifrost core.
// It provides a bridge between Bifrost and various MCP servers, supporting
// both local tool hosting and external MCP server connections.
type MCPManager struct {
	ctx                    context.Context
	cancel                 context.CancelFunc             // Cancels manager-owned work without canceling its caller
	connectionCtx          context.Context                // Deadline-free SSE/STDIO lifetime, canceled by Cleanup
	logger                 schemas.Logger                 // Logger instance for this manager
	credStore              schemas.MCPCredentialStore     // Resolves credentials per-call for MCP tool execution
	toolsManager           *ToolsManager                  // Handler for MCP tools
	server                 *server.MCPServer              // Local MCP server instance for hosting tools (STDIO-based)
	account                schemas.Account                // Serves every client's configuration; nil serves none
	clientMap              map[string]*clientConn         // Each client's connection and connection state, by client ID
	discoveryStore         schemas.MCPDiscoveryStore      // Discoveries (tools, instructions, resources, prompts); the single owner of that data, which client state never carries
	mu                     sync.RWMutex                   // Read-write mutex for thread-safe operations
	serverRunning          bool                           // Track whether local MCP server is running
	checkerManager         *ConnectionCheckerManager      // Manager for per-client periodic connection checkers (liveness + discovery refresh, drives Healthy/Unstable/NeedsReauth)
	reconnectingClients    sync.Map                       // Tracks in-flight exclusive client operations per client ID (map[string]*inflightClientOp); waiters join via AwaitReconnect
	connectOnce            sync.Once                      // Ensures ConnectConfiguredClients dials the configured clients exactly once
	inProcessServerFactory schemas.InProcessServerFactory // Builds synthesized servers (openapi clients); nil = unsupported
	perCallConns           sync.Map                       // Client ID → *perCallConn, shared by that client's per-call connections
	perCallConnsMu         sync.Mutex                     // Serializes building a perCallConn on a miss
	maxProtocolVersion     atomic.Value                   // Global max protocol version (string); see ResolveMaxProtocolVersion
	pendingRenegotiation   sync.Map                       // client ID -> struct{}: a protocol version change not yet applied to its connection

	// Plugin pipeline access for connect/ping/list_tools hooks. nil-safe — gates short-circuit
	// to the underlying op when no pipeline is configured. Also used by ToolsManager for the
	// existing execute-tool hooks.
	pluginPipelineProvider func() PluginPipeline
	releasePluginPipeline  func(pipeline PluginPipeline)

	// stateChangeCallback, if set, is invoked whenever a client's live
	// connection state changes via a path with no admin-API call site of its
	// own for a caller to observe the change through: reactive connect-
	// failure classification (failConnectAttempt) and the periodic
	// connection checker's own transitions (ClientConnectionChecker.setState).
	// Deliberately NOT fired from admin-driven transitions
	// (CloseAndMarkNeedsReauth, DisableClient/EnableClient, UpdateClient) —
	// those already have their own return value/call site for a caller to
	// react to, so firing here too would just be a redundant second signal
	// for the same change. nil-safe: OSS behaves identically whether a
	// callback is registered or not.
	//
	// No cross-transition ordering guarantee: each call site commits its
	// state change under m.mu, then invokes cb after releasing it (a
	// registered callback may do arbitrary work, including I/O, which must
	// never run while holding m.mu — see the two call sites' own comments).
	// Two transitions committed in quick succession from different
	// goroutines can therefore have their callback invocations observed out
	// of commit order. A consumer that needs to track a client's presumed
	// current state across every event would need its own sequencing; one
	// that only reacts to a specific newState value in an idempotent way
	// (the only kind of consumer this exists for today) is unaffected.
	stateChangeCallback func(clientID, name string, oldState, newState schemas.MCPConnectionState)

	// discoveryChangeCallback, if set, runs when a fresh discovery of a client differs from the installed one:
	// connect/reconnect, SetClientDiscovery and the connection checker. Not when a client is added
	// with a discovery the store already holds (nothing changed). It lets the transport react (it
	// re-syncs its hosted /mcp); persisting the discovery is the discovery store's job. Fired
	// outside m.mu since it may do I/O.
	discoveryChangeCallback func(clientID, name string, discovery *schemas.MCPDiscovery)
}

// SetStateChangeCallback registers cb to be invoked on every reactive
// (non-admin-driven) client state transition — see the stateChangeCallback
// field doc for exactly which transitions that covers. Pass nil to clear a
// previously registered callback. Safe to call at any time; takes effect on
// the next transition.
func (m *MCPManager) SetStateChangeCallback(cb func(clientID, name string, oldState, newState schemas.MCPConnectionState)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.stateChangeCallback = cb
}

// SetDiscoveryChangeCallback registers cb to run when a client's discovery changes (see
// discoveryChangeCallback for the paths). nil clears it.
func (m *MCPManager) SetDiscoveryChangeCallback(cb func(clientID, name string, discovery *schemas.MCPDiscovery)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.discoveryChangeCallback = cb
}

// discoveryChanged updates LastDiscoveryHash from clientID's installed discovery and, on a change,
// returns a closure that runs the callback with the discovery installed when it fires; nil when
// nothing changed or no callback is set. Call with m.mu held and run the closure after releasing it.
func (m *MCPManager) discoveryChanged(clientState *clientConn, clientID string) func() {
	hash := computeDiscoveryHash(m.installedDiscovery(m.config(clientID)))
	if clientState.LastDiscoveryHash == hash {
		return nil
	}
	clientState.LastDiscoveryHash = hash
	cb := m.discoveryChangeCallback
	if cb == nil {
		return nil
	}
	// Read again when it fires: callbacks run unlocked and can fire out of order, so a late one must
	// deliver the discovery installed now, not the one it was created with.
	return func() {
		m.mu.RLock()
		current, name := m.installedDiscovery(m.config(clientID)), clientState.Name
		m.mu.RUnlock()
		cb(clientID, name, current)
	}
}

// installedDiscovery is config's discovery in the store as the manager itself sees it (no caller,
// so a client with per_user_discovery on has none), or an empty one when it has none. Safe under
// m.mu: the store answers the manager's own ctx without I/O.
func (m *MCPManager) installedDiscovery(config *schemas.MCPClientConfig) *schemas.MCPDiscovery {
	if config == nil {
		return &schemas.MCPDiscovery{}
	}
	if discovery := m.discoveryStore.GetDiscovery(m.ctx, config); discovery != nil {
		return discovery
	}
	return &schemas.MCPDiscovery{}
}

// installedDiscoveryByID is installedDiscovery for the client with this ID. Takes m.mu, so the
// caller must not hold it.
func (m *MCPManager) installedDiscoveryByID(clientID string) *schemas.MCPDiscovery {
	m.mu.RLock()
	var config *schemas.MCPClientConfig
	if _, ok := m.clientMap[clientID]; ok {
		config = m.config(clientID)
	}
	m.mu.RUnlock()
	return m.installedDiscovery(config)
}

// clientConn is the manager's entry for one MCP client: its connection and connection state. The
// client's configuration is not kept here; it is read from the Account (see config).
//
// dialed points at the Account's record the connection was built from, never a copy, and is read
// only to compare the old configuration with the new one on an update. pendingVerification is
// taken from the record when the client is added and cleared once a discovery lands.
type clientConn struct {
	Name              string                           // The client's name when the entry was last built or updated, for logs and callbacks
	Conn              *client.Client                   // Active MCP client connection
	ConnectionInfo    *schemas.MCPClientConnectionInfo // Connection metadata for management
	CancelFunc        context.CancelFunc               // Cancel function for SSE connections
	State             schemas.MCPConnectionState       // Connection state (healthy, unstable, needs_reauth, ...)
	LastFailure       *schemas.MCPConnectionFailure    // Why State is not Healthy; nil while Healthy
	ConnGeneration    uint64                           // Counts connection and per-call credential swaps; late writers compare against it
	LastDiscoveryHash string                           // Content hash of the last discovery the change callback fired for

	dialed              *schemas.MCPClientConfig // the Account's record the connection was built from; see clientConn
	pendingVerification bool                     // the client still awaits its one-time admin step in this process
}

// internalClientConfig is the configuration of core's own client, which hosts the tools registered
// with RegisterTool, while the Account serves none for it. To change it, an Account serves a record
// with the client's ID (BifrostMCPClientKey) and the caller applies it with UpdateClient, as for any
// other client. Read-only.
var internalClientConfig = &schemas.MCPClientConfig{
	ID:             BifrostMCPClientKey,
	Name:           BifrostMCPClientKey, // Use same value as ID for consistent prefixing
	ConnectionType: schemas.MCPConnectionTypeInProcess,
	ToolsToExecute: []string{"*"}, // Allow all tools for internal client
}

// config returns the configuration of the MCP client with this ID as the Account serves it now,
// or nil when it has none; core's own client falls back to internalClientConfig. The value is
// read-only.
func (m *MCPManager) config(id string) *schemas.MCPClientConfig {
	if m.account != nil {
		if config, err := m.account.GetConfigForMCPClient(id); err == nil && config != nil {
			return config
		}
	}
	if id == BifrostMCPClientKey {
		return internalClientConfig
	}
	return nil
}

// configByName returns the configuration of the MCP client with this name as the Account serves it
// now, or nil when it has none; core's own client falls back to internalClientConfig. The value is
// read-only.
func (m *MCPManager) configByName(name string) *schemas.MCPClientConfig {
	if m.account != nil {
		if config, err := m.account.GetConfigForMCPClientByName(name); err == nil && config != nil {
			return config
		}
	}
	if name == internalClientConfig.Name {
		return internalClientConfig
	}
	return nil
}

// snapshot is entry as callers see it: a copy of its connection state, with the client's
// configuration as the Account serves it now. The copy shares Conn and LastFailure, which are only
// ever replaced, never changed.
func (m *MCPManager) snapshot(id string, entry *clientConn) *schemas.MCPClientState {
	return &schemas.MCPClientState{
		Name:              entry.Name,
		Conn:              entry.Conn,
		ExecutionConfig:   m.config(id),
		ConnectionInfo:    entry.ConnectionInfo,
		CancelFunc:        entry.CancelFunc,
		State:             entry.State,
		LastFailure:       entry.LastFailure,
		ConnGeneration:    entry.ConnGeneration,
		LastDiscoveryHash: entry.LastDiscoveryHash,
	}
}

// MCPToolFunction is a generic function type for handling tool calls with typed arguments.
// T represents the expected argument structure for the tool.
type MCPToolFunction[T any] func(args T) (string, error)

// ============================================================================
// CONSTRUCTOR AND INITIALIZATION
// ============================================================================

// NewMCPManager creates and initializes a new MCP manager instance.
//
// Parameters:
//   - ctx: Context for the MCP manager
//   - config: MCP configuration (tool manager settings, sync interval, stores, hooks)
//   - account: Serves every MCP client's configuration, which the manager reads and never keeps
//     a copy of. nil serves none.
//   - credStore: CredentialStore that resolves per-call credentials (Bearer
//     tokens, static headers, user-submitted headers) and signals whether
//     each client requires an ephemeral upstream connection. Pass nil only
//     in tests where credential resolution is irrelevant.
//   - logger: Logger instance for structured logging (uses default if nil)
//   - codeMode: Optional CodeMode implementation for code execution (e.g., Starlark).
//     Pass nil if code mode is not needed. The CodeMode's dependencies will be
//     injected automatically via SetDependencies after the manager is created.
//
// Returns:
//   - *MCPManager: Initialized manager instance
func NewMCPManager(ctx context.Context, config schemas.MCPConfig, account schemas.Account, credStore schemas.MCPCredentialStore, logger schemas.Logger, codeMode CodeMode) *MCPManager {
	if logger == nil {
		logger = defaultLogger
	}
	// Default to a provider-less CredentialStore so tests (and callers that
	// don't wire OAuth / per-user-headers) get a working store: static /
	// headers / none resolvers stay functional, per-user resolvers cleanly
	// error on use.
	if credStore == nil {
		credStore = credstore.NewCredStore(nil, nil, logger)
	}
	// Set default values
	if config.ToolManagerConfig == nil {
		config.ToolManagerConfig = &schemas.MCPToolManagerConfig{
			ToolExecutionTimeout: schemas.Duration(schemas.DefaultToolExecutionTimeout),
			MaxAgentDepth:        schemas.DefaultMaxAgentDepth,
		}
	}
	// Creating new instance
	discoveryStore := NewDiscoveryStore(config.SharedDiscoveryStore, config.PerUserDiscoveryStore)
	// Every manager-owned context derives from ctx, so a nil parent is defaulted
	// once here instead of being checked at each use.
	if ctx == nil {
		ctx = context.Background()
	}
	managerCtx, cancelManager := context.WithCancel(ctx)
	connectionCtx, cancelConnections := context.WithCancel(context.WithoutCancel(ctx))
	manager := &MCPManager{
		ctx:                    managerCtx,
		cancel:                 func() { cancelManager(); cancelConnections() },
		connectionCtx:          connectionCtx,
		logger:                 logger,
		account:                account,
		clientMap:              make(map[string]*clientConn),
		discoveryStore:         discoveryStore,
		checkerManager:         NewConnectionCheckerManager(config.ToolSyncInterval),
		credStore:              credStore,
		inProcessServerFactory: config.InProcessServerFactory,
	}
	manager.maxProtocolVersion.Store(config.MaxProtocolVersion)
	// Convert plugin pipeline provider functions to the interface expected by ToolsManager
	var pluginPipelineProvider func() PluginPipeline
	var releasePluginPipeline func(pipeline PluginPipeline)

	if config.PluginPipelineProvider != nil && config.ReleasePluginPipeline != nil {
		pluginPipelineProvider = func() PluginPipeline {
			if pipeline := config.PluginPipelineProvider(); pipeline != nil {
				if pp, ok := pipeline.(PluginPipeline); ok {
					return pp
				}
			}
			return nil
		}
		releasePluginPipeline = func(pipeline PluginPipeline) {
			config.ReleasePluginPipeline(pipeline)
		}
	}

	manager.pluginPipelineProvider = pluginPipelineProvider
	manager.releasePluginPipeline = releasePluginPipeline
	manager.toolsManager = NewToolsManager(config.ToolManagerConfig, manager, config.FetchNewRequestIDFunc, credStore, logger)

	// Set up CodeMode if provided - inject dependencies after manager is created
	if codeMode != nil {
		deps := manager.toolsManager.GetCodeModeDependencies()
		codeMode.SetDependencies(deps)
		manager.toolsManager.SetCodeMode(codeMode)
	}

	// Construction never connects: callers dial with ConnectConfiguredClients after
	// every plugin is registered so PreMCPConnectionHook sees the full plugin set
	// (otherwise a connect issued during Init would run against the point-in-time
	// plugin snapshot and silently skip plugins registered afterwards).
	manager.logger.Info(MCPLogPrefix + " MCP Manager initialized")
	return manager
}

// SetInProcessServerFactory replaces the factory used to synthesize in-process
// servers for openapi clients. Takes effect on the next connect (reconnect,
// refresh or a newly added client); live connections are untouched.
func (m *MCPManager) SetInProcessServerFactory(factory schemas.InProcessServerFactory) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.inProcessServerFactory = factory
}

// getInProcessServerFactory returns the current factory under the read lock.
func (m *MCPManager) getInProcessServerFactory() schemas.InProcessServerFactory {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.inProcessServerFactory
}

// ConnectConfiguredClients dials the MCP clients the Account lists. It is separated
// from NewMCPManager so the caller can run it only after all plugins are registered,
// ensuring every PreMCPConnectionHook participates in the connection. Only the first
// call dials; clients are dialed in parallel and a failed client is retained in the
// Unstable state with a connection checker that recovers it automatically. It returns
// once every client has been attempted; onClientDone, when not nil, is called as each
// attempt finishes, never two calls at once.
func (m *MCPManager) ConnectConfiguredClients(ctx context.Context, onClientDone func(clientID string)) {
	m.connectOnce.Do(func() {
		m.connectConfiguredClients(ctx, m.configuredClients(), onClientDone)
	})
}

// configuredClients returns the configuration of every MCP client the Account lists. A client
// whose configuration cannot be read is logged and left out.
func (m *MCPManager) configuredClients() []*schemas.MCPClientConfig {
	if m.account == nil {
		return nil
	}
	ids, err := m.account.GetConfiguredMCPClients()
	if err != nil {
		m.logger.Warn("%s Failed to list the configured MCP clients: %v", MCPLogPrefix, err)
		return nil
	}
	configs := make([]*schemas.MCPClientConfig, 0, len(ids))
	for _, id := range ids {
		// Core creates its own client; a record the Account serves for it only configures it.
		if id == BifrostMCPClientKey {
			continue
		}
		config := m.config(id)
		if config == nil {
			m.logger.Warn("%s Skipping MCP client %s: the account has no configuration for it", MCPLogPrefix, id)
			continue
		}
		configs = append(configs, config)
	}
	return configs
}

// connectConfiguredClients performs the actual dial. It is invoked exactly once via
// m.connectOnce, guarding against accidental repeat invocations (e.g. a double-Bootstrap
// or a future code path) that would otherwise re-dial every configured client.
func (m *MCPManager) connectConfiguredClients(ctx context.Context, configs []*schemas.MCPClientConfig, onClientDone func(clientID string)) {
	if len(configs) == 0 {
		return
	}
	if ctx == nil {
		ctx = m.ctx
	}
	// Serializes onClientDone, so a caller resyncing on each call never has an
	// older snapshot land after a newer one.
	var doneMu sync.Mutex
	// Add clients in parallel
	wg := sync.WaitGroup{}
	wg.Add(len(configs))
	for _, clientConfig := range configs {
		go func(clientConfig *schemas.MCPClientConfig) {
			defer wg.Done()
			if onClientDone != nil {
				defer func() {
					doneMu.Lock()
					defer doneMu.Unlock()
					onClientDone(clientConfig.ID)
				}()
			}
			// A failed dial is kept unstable and recovered by addClient itself, which
			// checks the client was not removed meanwhile: the caller may serve the
			// API while this runs.
			dialed, err := m.addClient(ctx, clientConfig)
			if err != nil {
				m.logger.Warn("%s Failed to register MCP client %s: %v", MCPLogPrefix, clientConfig.Name, err)
			}
			if err != nil && !dialed {
				// Refused before any dial, so nothing was kept. Retain the entry in
				// Unstable state and start a connection checker to recover it
				// automatically. On startup, a connection failure is likely transient
				// (e.g. autoscaling cold start); the client was previously configured
				// and should be recovered without user intervention.
				m.mu.Lock()
				if m.ctx.Err() != nil {
					m.mu.Unlock()
					return
				}
				if _, exists := m.clientMap[clientConfig.ID]; !exists {
					m.clientMap[clientConfig.ID] = &clientConn{
						Name:  clientConfig.Name,
						State: schemas.MCPConnectionStateUnstable,
						ConnectionInfo: &schemas.MCPClientConnectionInfo{
							Type: clientConfig.ConnectionType,
						},
						dialed:              clientConfig,
						pendingVerification: clientConfig.PendingVerification,
					}
				} else {
					m.clientMap[clientConfig.ID].State = schemas.MCPConnectionStateUnstable
				}
				m.mu.Unlock()
				isPingAvailable := true
				if clientConfig.IsPingAvailable != nil {
					isPingAvailable = *clientConfig.IsPingAvailable
				}
				syncInterval := ResolveToolSyncInterval(clientConfig, m.checkerManager.GetGlobalInterval())
				checker := NewClientConnectionChecker(m, clientConfig.ID, syncInterval, isPingAvailable, m.logger)
				m.checkerManager.StartChecking(checker)
			}
		}(clientConfig)
	}
	wg.Wait()
}

// SetPluginPipeline updates the plugin pipeline provider and release function on the manager's
// ToolsManager and CodeMode. Call this after attaching an externally-created MCPManager to a Bifrost
// instance so that nested tool calls in code mode can run through Bifrost's plugin hooks.
func (manager *MCPManager) SetPluginPipeline(provider func() PluginPipeline, release func(PluginPipeline)) {
	manager.pluginPipelineProvider = provider
	manager.releasePluginPipeline = release
}

// GetPluginPipeline returns a plugin pipeline from the provider, or nil if no provider is configured.
func (manager *MCPManager) GetPluginPipeline() PluginPipeline {
	if manager.pluginPipelineProvider != nil {
		return manager.pluginPipelineProvider()
	}
	return nil
}

// ReleasePluginPipeline releases a plugin pipeline back to the pool via the configured release function.
func (manager *MCPManager) ReleasePluginPipeline(pipeline PluginPipeline) {
	if manager.releasePluginPipeline != nil {
		manager.releasePluginPipeline(pipeline)
	}
}

// AddToolsToRequest parses available MCP tools from the context and adds them to the request.
// It respects context-based filtering for clients and tools, and returns the modified request
// with tools attached.
//
// Parameters:
//   - ctx: Context containing optional client/tool filtering keys
//   - req: The Bifrost request to add tools to
//
// Returns:
//   - *schemas.BifrostRequest: The request with tools added
func (m *MCPManager) AddToolsToRequest(ctx *schemas.BifrostContext, req *schemas.BifrostRequest) *schemas.BifrostRequest {
	return m.toolsManager.ParseAndAddToolsToRequest(ctx, req)
}

func (m *MCPManager) GetAvailableTools(ctx *schemas.BifrostContext) []schemas.ChatTool {
	return m.toolsManager.GetAvailableTools(ctx)
}

// UpdateCodeModeConfig replaces the whole code mode record at runtime: language, limits,
// timeout and binding level in one atomic publish. Requests already running keep the record
// they pinned.
func (m *MCPManager) UpdateCodeModeConfig(config *CodeModeConfig) error {
	return m.toolsManager.UpdateCodeModeConfig(config)
}

// CodeModeConfig returns the code mode's current record, nil when its CodeMode does not keep
// one (see CodeModeConfigHolder).
func (m *MCPManager) CodeModeConfig() *CodeModeConfig {
	if holder, ok := m.toolsManager.GetCodeMode().(CodeModeConfigHolder); ok {
		return holder.CodeModeConfig()
	}
	return nil
}

// UpdateCodeModeLimits replaces the per-execution code mode limits at runtime.
func (m *MCPManager) UpdateCodeModeLimits(limits *schemas.MCPCodeModeLimits) {
	m.toolsManager.UpdateCodeModeLimits(limits)
}

// UpdateToolManagerConfig updates the configuration for the tool manager.
// This allows runtime updates to settings like execution timeout and max agent depth.
//
// Parameters:
//   - config: The new tool manager configuration to apply
func (m *MCPManager) UpdateToolManagerConfig(config *schemas.MCPToolManagerConfig) {
	m.toolsManager.UpdateConfig(config)
}

// UpdateToolManagerSettings updates the tool manager's own settings and leaves the code mode
// record as it is (see ToolsManager.UpdateSettings).
func (m *MCPManager) UpdateToolManagerSettings(config *schemas.MCPToolManagerConfig) {
	m.toolsManager.UpdateSettings(config)
}

// UpdateToolSyncInterval replaces the global tool sync interval at runtime and
// re-times every running connection checker against it. Clients with an
// explicit per-client interval resolve to the same cadence as before, so the
// re-timing is a no-op for them; only clients following the global setting
// actually change. The internal Bifrost client has no checker and is skipped.
// A non-positive interval means "no global override": the built-in default
// applies, exactly as at construction.
func (m *MCPManager) UpdateToolSyncInterval(interval time.Duration) {
	// Snapshot under the manager lock and apply after releasing it: re-timing
	// takes the checker's own mutex, which Start() holds while acquiring m.mu,
	// so nesting the two here would invert that lock order.
	var clients []ClientIntervalSource
	m.mu.RLock()
	for id := range m.clientMap {
		config := m.config(id)
		if id == BifrostMCPClientKey || config == nil {
			continue
		}
		clients = append(clients, ClientIntervalSource{ID: id, Config: config})
	}
	m.mu.RUnlock()
	m.checkerManager.ApplyGlobalInterval(interval, clients)
}

// CheckAndExecuteAgentForChatRequest checks if the chat response contains tool calls,
// and if so, executes agent mode to handle the tool calls iteratively. If no tool calls
// are present, it returns the original response unchanged.
//
// Agent mode enables autonomous tool execution where:
//  1. Tool calls are automatically executed
//  2. Results are fed back to the LLM
//  3. The loop continues until no more tool calls are made or max depth is reached
//  4. Non-auto-executable tools are returned to the caller
//
// This method is available for both Chat Completions and Responses APIs.
// For Responses API, use CheckAndExecuteAgentForResponsesRequest().
//
// Parameters:
//   - ctx: Context for the agent execution
//   - req: The original chat request
//   - response: The initial chat response that may contain tool calls
//   - makeReq: Function to make subsequent chat requests during agent execution
//
// Returns:
//   - *schemas.BifrostChatResponse: The final response after agent execution (or original if no tool calls)
//   - *schemas.BifrostError: Any error that occurred during agent execution
func (m *MCPManager) CheckAndExecuteAgentForChatRequest(
	ctx *schemas.BifrostContext,
	req *schemas.BifrostChatRequest,
	response *schemas.BifrostChatResponse,
	makeReq func(ctx *schemas.BifrostContext, req *schemas.BifrostChatRequest) (*schemas.BifrostChatResponse, *schemas.BifrostError),
) (*schemas.BifrostChatResponse, *schemas.BifrostError) {
	if makeReq == nil {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "makeReq is required to execute agent mode",
			},
		}
	}
	// Check if initial response has tool calls
	if !hasToolCallsForChatResponse(response) {
		m.logger.Debug("No tool calls detected, returning response")
		return response, nil
	}
	// Execute agent mode. The agent's tool executions go through the plugin gate
	// internally via m.executeToolForAgent — no external callback injection needed.
	return m.toolsManager.ExecuteAgentForChatRequest(ctx, req, response, makeReq, m.executeToolForAgent)
}

// CheckAndExecuteAgentForResponsesRequest checks if the responses response contains tool calls,
// and if so, executes agent mode to handle the tool calls iteratively. If no tool calls
// are present, it returns the original response unchanged.
//
// Agent mode for Responses API works identically to Chat API:
//  1. Detects tool calls in the response (function_call messages)
//  2. Automatically executes tools in parallel when possible
//  3. Feeds results back to the LLM in Responses API format
//  4. Continues the loop until no more tool calls or max depth reached
//  5. Returns non-auto-executable tools to the caller
//
// Format Handling:
// This method automatically handles format conversions:
//   - Responses tool calls (ResponsesToolMessage) are converted to Chat format for execution
//   - Tool execution results are converted back to Responses format (ResponsesMessage)
//   - All conversions use the adapters in agent_adaptors.go and converters in schemas/mux.go
//
// This provides full feature parity between Chat Completions and Responses APIs for tool execution.
//
// Parameters:
//   - ctx: Context for the agent execution
//   - req: The original responses request
//   - response: The initial responses response that may contain tool calls
//   - makeReq: Function to make subsequent responses requests during agent execution
//
// Returns:
//   - *schemas.BifrostResponsesResponse: The final response after agent execution (or original if no tool calls)
//   - *schemas.BifrostError: Any error that occurred during agent execution
func (m *MCPManager) CheckAndExecuteAgentForResponsesRequest(
	ctx *schemas.BifrostContext,
	req *schemas.BifrostResponsesRequest,
	response *schemas.BifrostResponsesResponse,
	makeReq func(ctx *schemas.BifrostContext, req *schemas.BifrostResponsesRequest) (*schemas.BifrostResponsesResponse, *schemas.BifrostError),
) (*schemas.BifrostResponsesResponse, *schemas.BifrostError) {
	if makeReq == nil {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "makeReq is required to execute agent mode",
			},
		}
	}
	// Check if initial response has tool calls
	if !hasToolCallsForResponsesResponse(response) {
		m.logger.Debug("No tool calls detected, returning response")
		return response, nil
	}
	// Execute agent mode. Tool executions go through the plugin gate internally.
	return m.toolsManager.ExecuteAgentForResponsesRequest(ctx, req, response, makeReq, m.executeToolForAgent)
}

// Cleanup performs cleanup of all MCP resources including clients and local server.
// This function safely disconnects all MCP clients (HTTP, STDIO, and SSE) and
// cleans up the local MCP server. It handles proper cancellation of SSE contexts
// and closes all transport connections.
//
// Returns:
//   - error: Always returns nil, but maintains error interface for consistency
func (m *MCPManager) Cleanup() error {
	// Candidates are not installed in clientMap yet, so closing registered clients
	// alone cannot stop an in-flight transport startup or discovery request.
	if m.cancel != nil {
		m.cancel()
	}

	// Stop all connection checkers first
	m.checkerManager.StopAll()

	m.mu.Lock()
	defer m.mu.Unlock()

	// Disconnect all external MCP clients
	for id := range m.clientMap {
		if err := m.removeClientUnsafe(id); err != nil {
			m.logger.Error("%s Failed to remove MCP client %s: %v", MCPLogPrefix, id, err)
		}
	}

	// Clear the client map
	m.clientMap = make(map[string]*clientConn)

	// Clear local server reference
	// Note: mark3labs/mcp-go STDIO server cleanup is handled automatically
	if m.server != nil {
		m.logger.Info(MCPLogPrefix + " Clearing local MCP server reference")
		m.server = nil
		m.serverRunning = false
	}

	m.logger.Info(MCPLogPrefix + " MCP cleanup completed")
	return nil
}
