//go:build !tinygo && !wasm

package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/maximhq/bifrost/core/mcp/credstore"
	"github.com/maximhq/bifrost/core/schemas"
)

// ClientManager interface for accessing MCP clients and tools.
// Client state snapshots carry connection state only; tools and instructions
// always come from the discovery store, which lookups consult with the
// caller's ctx (a ctx-aware store may serve different callers different
// discoveries).
type ClientManager interface {
	GetClientByName(clientName string) *schemas.MCPClientState
	// GetClientForTool resolves toolName for the caller on ctx and returns
	// the owning client's state together with the discovery the tool was
	// found in, as an atomic pair; (nil, nil) when no client serves it.
	GetClientForTool(ctx context.Context, toolName string) (*schemas.MCPClientState, *schemas.MCPDiscovery)
	// GetToolsForClient returns the tools the caller on ctx should see for
	// one client, or nil when it has none recorded.
	GetToolsForClient(ctx context.Context, clientID string) map[string]schemas.ChatTool
	// GetInstructionsForClient returns the upstream instructions the caller on
	// ctx should see for one client, from the same discovery its tools come
	// from; "" when it has none.
	GetInstructionsForClient(ctx context.Context, clientID string) string
	// GetToolPerClient returns the tools the caller on ctx may call, per client:
	// the tools part of GetCallerDiscovery, for a caller that wants nothing else.
	GetToolPerClient(ctx context.Context) map[string][]schemas.ChatTool
	// GetCallerDiscovery returns what the caller on ctx sees of the clients for a
	// request, from one read of each client's discovery: the tools per client,
	// the connect tools offered in place of the clients with per_user_discovery
	// on it has not connected to, and, when withInstructions is set, the
	// upstream `instructions` of the clients it can reach (see CallerDiscovery).
	GetCallerDiscovery(ctx context.Context, withInstructions bool) CallerDiscovery
	// ConnectToolClient returns the client whose connect tool toolName is for
	// the caller on ctx, or nil.
	ConnectToolClient(ctx context.Context, toolName string) *schemas.MCPClientState
	// InstructionCaps returns the configured instruction byte caps, zero meaning unset.
	InstructionCaps() InstructionCaps

	GetPluginPipeline() PluginPipeline
	ReleasePluginPipeline(pipeline PluginPipeline)
	// AcquireClientConn returns a live upstream MCP client connection for the
	// given client state along with a release function the caller must invoke
	// (typically via defer). For shared-connection auth types the connection is
	// the persistent state.Conn and the release is a no-op; for per-user auth
	// types a fresh ephemeral connection is opened (with the caller-resolved
	// credentials) and closed on release. The credential-resolution error path
	// (e.g. *MCPUserOAuthRequiredError) surfaces here.
	AcquireClientConn(ctx *schemas.BifrostContext, state *schemas.MCPClientState) (*client.Client, func(), error)
	// ReconnectClient tears down and re-establishes a shared-connection MCP
	// client's persistent upstream connection by ID. Used outside its usual
	// health-monitor/API callers to repair a shared connection in the
	// background after a live tool call hits a clean upstream auth
	// rejection — see attemptCallFailureRecovery. No-op-with-error for
	// per-call-connection (per-user) auth types, matching its existing
	// contract.
	ReconnectClient(id string) error
	// AwaitReconnect waits up to budget for an in-flight exclusive connection
	// operation on the given client (typically a reconnect) to finish. Returns
	// (true, finalErr) when one completed within the budget, and (false, nil)
	// when nothing is in flight or the wait timed out. A timed-out wait never
	// cancels the operation; it keeps running in the background. Lets a caller
	// that lost the ReconnectClient race join the winner's outcome instead of
	// failing outright.
	AwaitReconnect(clientID string, budget time.Duration) (joined bool, err error)
	// RunWithPluginPipeline wraps an MCP wire operation in the canonical plugin
	// gate (PreMCPHooks → op → PostMCPHooks). It owns the tracing span,
	// MCPRequestType/ClientName/ToolName stamping, plugin log draining, and
	// short-circuit semantics. Use this from any call site that needs to invoke
	// an MCP tool/list/ping outside the gateway path — e.g. nested tool calls
	// from the Starlark codemode sandbox — to stay in sync with the gateway.
	RunWithPluginPipeline(ctx *schemas.BifrostContext, req *schemas.BifrostMCPRequest, op MCPOpFunc) (*schemas.BifrostMCPResponse, *schemas.BifrostError)
}

// CallerDiscovery is the caller's discovery of every MCP client with the
// visibility rules applied, for a request on its context: the tools of each
// client it may call, the connect tools it is offered in place of clients with
// per_user_discovery on it has not connected to, and, when asked for, the
// instructions of the clients it can reach. Building it reads each client's
// discovery for the caller once.
type CallerDiscovery struct {
	ToolsPerClient  map[string][]schemas.ChatTool
	ConnectTools    []schemas.ChatTool
	Instructions    []schemas.MCPServerInstructions
	CodeModeClients []string // Sorted names of the code mode clients with a visible tool, collected with the instructions
}

// MCPToolExecutor is the per-call executor signature used by the agent loop.
// Callers (e.g. MCPManager.executeToolForAgent) handle client lifecycle
// internally — the agent itself is decoupled from connection management.
type MCPToolExecutor func(ctx *schemas.BifrostContext, request *schemas.BifrostMCPRequest) (*schemas.BifrostMCPResponse, error)

// PluginPipeline represents the plugin execution pipeline interface
// This allows ToolsManager to run plugin hooks without direct dependency on Bifrost.
// Two parallel pipelines exist: the envelope-based MCP pipeline for Ping/ListTools/
// ExecuteTool variants, and the typed Connect pipeline for MCPConnectionPlugin.
type PluginPipeline interface {
	// Envelope pipeline (Ping / ListTools / ExecuteTool variants)
	RunMCPPreHooks(ctx *schemas.BifrostContext, req *schemas.BifrostMCPRequest) (*schemas.BifrostMCPRequest, *schemas.MCPPluginShortCircuit, int)
	RunMCPPostHooks(ctx *schemas.BifrostContext, mcpResp *schemas.BifrostMCPResponse, bifrostErr *schemas.BifrostError, runFrom int) (*schemas.BifrostMCPResponse, *schemas.BifrostError)

	// Typed Connect pipeline (MCPConnectionPlugin)
	RunMCPPreConnectionHooks(ctx *schemas.BifrostContext, req *schemas.BifrostMCPConnectRequest) (*schemas.BifrostMCPConnectRequest, *schemas.MCPConnectionShortCircuit, int)
	RunMCPPostConnectionHooks(ctx *schemas.BifrostContext, resp *schemas.BifrostMCPConnectResponse, bifrostErr *schemas.BifrostError, runFrom int) (*schemas.BifrostMCPConnectResponse, *schemas.BifrostError)
}

// ToolsManager manages MCP tool execution and agent mode.
type ToolsManager struct {
	toolExecutionTimeout  atomic.Value
	maxAgentDepth         atomic.Int32
	disableAutoToolInject atomic.Bool
	// Byte bounds on forwarded instructions; 0 means the built-in default.
	maxInstructionsPerClient atomic.Int64
	maxInstructionsTotal     atomic.Int64
	clientManager            ClientManager
	logger                   schemas.Logger
	agentModeExecutor        *AgentModeExecutor

	// CredentialStore resolves per-call credentials (headers, Bearer tokens)
	// and signals whether a client needs an ephemeral upstream connection.
	credStore schemas.MCPCredentialStore

	// CodeMode implementation for code execution (Starlark by default)
	codeMode CodeMode

	// Function to fetch a new request ID for each tool call result message in agent mode,
	// this is used to ensure that the tool call result messages are unique and can be tracked in plugins or by the user.
	// This id is attached to ctx.Value(schemas.BifrostContextKeyRequestID) in the agent mode.
	// If not provided, same request ID is used for all tool call result messages without any overrides.
	fetchNewRequestIDFunc func(ctx *schemas.BifrostContext) string
}

// NewToolsManager creates and initializes a new tools manager instance.
// It validates the configuration, sets defaults if needed, and initializes atomic values
// for thread-safe configuration updates.
//
// Parameters:
//   - config: Tool manager configuration with execution timeout and max agent depth
//   - clientManager: Client manager interface for accessing MCP clients and tools
//   - fetchNewRequestIDFunc: Optional function to generate unique request IDs for agent mode
//
// Returns:
//   - *ToolsManager: Initialized tools manager instance
func NewToolsManager(
	config *schemas.MCPToolManagerConfig,
	clientManager ClientManager,
	fetchNewRequestIDFunc func(ctx *schemas.BifrostContext) string,
	credStore schemas.MCPCredentialStore,
	logger schemas.Logger,
) *ToolsManager {
	return NewToolsManagerWithCodeMode(
		config,
		clientManager,
		fetchNewRequestIDFunc,
		nil, // Use default code mode (will be set later via SetCodeMode)
		credStore,
		logger,
	)
}

// NewToolsManagerWithCodeMode creates a new tools manager with a custom CodeMode implementation.
// This allows using alternative code execution environments (e.g., Lua, JavaScript, WASM).
//
// Parameters:
//   - config: Tool manager configuration with execution timeout and max agent depth
//   - clientManager: Client manager interface for accessing MCP clients and tools
//   - fetchNewRequestIDFunc: Optional function to generate unique request IDs for agent mode
//   - codeMode: Optional CodeMode implementation (if nil, must be set later via SetCodeMode)
//
// Returns:
//   - *ToolsManager: Initialized tools manager instance
func NewToolsManagerWithCodeMode(
	config *schemas.MCPToolManagerConfig,
	clientManager ClientManager,
	fetchNewRequestIDFunc func(ctx *schemas.BifrostContext) string,
	codeMode CodeMode,
	credStore schemas.MCPCredentialStore,
	logger schemas.Logger,
) *ToolsManager {
	if config == nil {
		config = &schemas.MCPToolManagerConfig{
			ToolExecutionTimeout: schemas.Duration(schemas.DefaultToolExecutionTimeout),
			MaxAgentDepth:        schemas.DefaultMaxAgentDepth,
			CodeModeBindingLevel: schemas.CodeModeBindingLevelServer,
		}
	}
	if config.MaxAgentDepth <= 0 {
		config.MaxAgentDepth = schemas.DefaultMaxAgentDepth
	}
	if config.ToolExecutionTimeout <= 0 {
		config.ToolExecutionTimeout = schemas.Duration(schemas.DefaultToolExecutionTimeout)
	}
	// Default to server-level binding if not specified
	if config.CodeModeBindingLevel == "" {
		config.CodeModeBindingLevel = schemas.CodeModeBindingLevelServer
	}

	if logger == nil {
		logger = defaultLogger
	}

	// Default nil credStore to a fresh CredStore with no OAuth provider —
	// mirrors NewMCPManager's safety net (mcp.go:85-86) so direct callers
	// of NewToolsManager / NewToolsManagerWithCodeMode (Go SDK consumers
	// that bypass NewMCPManager) don't hit a panic on the first tool call
	// when executeToolInternal dereferences m.credStore. The default works
	// transparently for None / StaticHeaders auth and surfaces a clear
	// "OAuth2 provider not available" error for OAuth-flavored clients.
	if credStore == nil {
		credStore = credstore.NewCredStore(nil, nil, logger)
	}

	agentModeExecutor := &AgentModeExecutor{
		logger: logger,
	}

	manager := &ToolsManager{
		clientManager:         clientManager,
		fetchNewRequestIDFunc: fetchNewRequestIDFunc,
		codeMode:              codeMode,
		logger:                logger,
		agentModeExecutor:     agentModeExecutor,
		credStore:             credStore,
	}

	// Initialize atomic values
	manager.toolExecutionTimeout.Store(time.Duration(config.ToolExecutionTimeout))
	manager.maxAgentDepth.Store(int32(config.MaxAgentDepth))
	manager.disableAutoToolInject.Store(config.DisableAutoToolInject)
	manager.maxInstructionsPerClient.Store(int64(config.MaxInstructionsPerClient))
	manager.maxInstructionsTotal.Store(int64(config.MaxInstructionsTotal))

	manager.logger.Info("%s tool manager initialized with tool execution timeout: %v, max agent depth: %d, and code mode binding level: %s", MCPLogPrefix, config.ToolExecutionTimeout.D(), config.MaxAgentDepth, config.CodeModeBindingLevel)
	return manager
}

// SetCodeMode sets the CodeMode implementation for code execution.
// This should be called after construction if no CodeMode was provided to the constructor.
func (m *ToolsManager) SetCodeMode(codeMode CodeMode) {
	m.codeMode = codeMode
}

// GetCodeMode returns the current CodeMode implementation.
func (m *ToolsManager) GetCodeMode() CodeMode {
	return m.codeMode
}

// GetCodeModeDependencies returns the dependencies needed by CodeMode implementations.
// This is useful when constructing a CodeMode implementation externally.
func (m *ToolsManager) GetCodeModeDependencies() *CodeModeDependencies {
	return &CodeModeDependencies{
		ClientManager:         m.clientManager,
		FetchNewRequestIDFunc: m.fetchNewRequestIDFunc,
		CredentialStore:       m.credStore,
		RecoverToolCall:       m.RecoverCodeModeToolCall,
	}
}

// GetAvailableTools returns the available tools for the given context.
// precomputeToolSerialization eagerly caches each tool's serialized JSON so that
// per-request logging/marshal reuse the bytes instead of re-running the full tool
// marshal every request. Call it at every ToolMap-populate site; the stored tools
// are immutable, so the cache stays valid until the next refresh replaces them.
// Best-effort: a tool whose marshal fails is left uncached and marshals normally.
func precomputeToolSerialization(tools map[string]schemas.ChatTool) {
	for name, tool := range tools {
		if err := tool.EnsureSerialized(); err != nil {
			continue
		}
		tools[name] = tool
	}
}

func (m *ToolsManager) GetAvailableTools(ctx *schemas.BifrostContext) []schemas.ChatTool {
	tools, _ := m.availableTools(ctx, m.clientManager.GetCallerDiscovery(ctx, false))
	return tools
}

// availableTools is GetAvailableTools over the caller's discovery, also naming which
// of the tools are connect tools; nil when none is.
func (m *ToolsManager) availableTools(ctx *schemas.BifrostContext, callerDiscovery CallerDiscovery) ([]schemas.ChatTool, map[string]struct{}) {
	availableToolsPerClient := callerDiscovery.ToolsPerClient
	// Flatten tools from all clients into a single slice, avoiding duplicates
	var availableTools []schemas.ChatTool
	var includeCodeModeTools bool
	// The code mode clients this caller reaches, for the catalogue in the listToolFiles description
	var codeModeServers []codeModeServer
	// Track tool names to prevent duplicates
	seenToolNames := make(map[string]bool)

	// Sort client names for deterministic tool ordering
	sortedClients := make([]string, 0, len(availableToolsPerClient))
	for clientName := range availableToolsPerClient {
		sortedClients = append(sortedClients, clientName)
	}
	slices.Sort(sortedClients)

	for _, clientName := range sortedClients {
		clientTools := availableToolsPerClient[clientName]
		client := m.clientManager.GetClientByName(clientName)
		if client == nil {
			m.logger.Warn("%s Client %s not found, skipping", MCPLogPrefix, clientName)
			continue
		}
		direct, codeMode := codeModeListing(ctx, client.ExecutionConfig)
		if codeMode {
			includeCodeModeTools = true
			if modelVisibleTools(clientTools) > 0 {
				if codeModeServers == nil {
					codeModeServers = make([]codeModeServer, 0, len(sortedClients))
				}
				codeModeServers = append(codeModeServers, codeModeServer{name: clientName, description: client.ExecutionConfig.Description, tools: clientTools})
			}
		}
		// Add tools from this client, checking for duplicates
		for _, tool := range clientTools {
			if tool.Function != nil && tool.Function.Name != "" && !seenToolNames[tool.Function.Name] {
				seenToolNames[tool.Function.Name] = true
				schemas.AppendToContextList(ctx, schemas.BifrostContextKeyMCPAddedTools, tool.Function.Name)
				if direct {
					availableTools = append(availableTools, tool)
				}
			}
		}
	}

	// Connect tools are direct tools on every client, code mode included: they
	// are answered by Bifrost, and a code-mode binding would send them upstream.
	// They stay off BifrostContextKeyMCPAddedTools: that list is checked tool by
	// tool against the caller's grant, and connect is not one of the client's
	// tools. Its call is checked against the client when it runs.
	var connectNames map[string]struct{}
	for _, tool := range callerDiscovery.ConnectTools {
		name := tool.Function.Name
		if seenToolNames[name] {
			continue
		}
		seenToolNames[name] = true
		if connectNames == nil {
			connectNames = make(map[string]struct{})
		}
		connectNames[name] = struct{}{}
		availableTools = append(availableTools, tool)
	}

	// Add code mode tools if any client is configured for code mode and we have a CodeMode implementation
	if includeCodeModeTools && m.codeMode != nil {
		codeModeTools := m.codeMode.GetTools()
		var catalogue string
		if listsCodeModeCatalogue(ctx) {
			catalogue = codeModeCatalogue(codeModeServers)
		}
		// Add code mode tools, checking for duplicates
		for _, tool := range codeModeTools {
			if tool.Function != nil && tool.Function.Name != "" {
				if !seenToolNames[tool.Function.Name] {
					if catalogue != "" && tool.Function.Name == ToolTypeListToolFiles {
						tool = withCatalogue(tool, catalogue)
					}
					availableTools = append(availableTools, tool)
					seenToolNames[tool.Function.Name] = true
				}
			}
		}
	}

	return availableTools, connectNames
}

// buildIntegrationDuplicateCheckMap builds a map of tool names to check for duplicates
// based on the integration user agent. This includes both direct tool names and
// integration-specific naming patterns from existing tools in the request.
//
// Parameters:
//   - existingTools: List of existing tools in the request
//   - integrationUserAgent: Integration user agent string (e.g., "claude-cli")
//
// Returns:
//   - map[string]bool: Map of tool names/patterns to check against
func buildIntegrationDuplicateCheckMap(existingTools []schemas.ChatTool, integrationUserAgent string, _ schemas.Logger) map[string]bool {
	duplicateCheckMap := make(map[string]bool)

	// Add direct tool names
	for _, tool := range existingTools {
		if tool.Function != nil && tool.Function.Name != "" {
			duplicateCheckMap[tool.Function.Name] = true
		}
	}

	// Add integration-specific patterns from existing tools
	switch {
	case schemas.ClaudeCLI.Matches(integrationUserAgent):
		// Claude CLI uses pattern: mcp__{foreign_name}__{tool_name}
		// The middle part is a foreign name we cannot check for, so we extract the last part
		// Examples:
		//   mcp__bifrost__executeToolCode -> executeToolCode
		//   mcp__bifrost__listToolFiles -> listToolFiles
		//   mcp__bifrost__readToolFile -> readToolFile
		//   mcp__calculator__calculator_add -> calculator_add
		for _, tool := range existingTools {
			if tool.Function != nil && tool.Function.Name != "" {
				existingToolName := tool.Function.Name
				// Check if existing tool matches Claude CLI pattern: mcp__*__{tool_name}
				if strings.HasPrefix(existingToolName, "mcp__") {
					// Split on __ and take the last entry (the tool_name)
					parts := strings.Split(existingToolName, "__")
					if len(parts) >= 3 {
						toolName := parts[len(parts)-1] // Last part is the tool name
						// Map Claude CLI pattern back to our tool name format
						// This handles both regular MCP tools and code mode tools
						if toolName != "" {
							duplicateCheckMap[toolName] = true
							// Also keep the original pattern for direct matching
							duplicateCheckMap[existingToolName] = true
						}
					}
				}
			}
		}
	case schemas.GeminiCLI.Matches(integrationUserAgent):
		// Gemini CLI uses pattern: mcp_{server_name}_{tool_name}
		// where {server_name} is the user-configured MCP server name (no underscores)
		// and {tool_name} is Bifrost's full tool name (may contain hyphens and underscores).
		// Extract by stripping "mcp_" then skipping to the first "_" (server name boundary).
		// mcp_bifrost_testing_exa-web_fetch_exa -> testing_exa-web_fetch_exa
		// mcp_bifrost_ctx7-resolve-library-id   -> ctx7-resolve-library-id
		// mcp_bifrost_testing_websets-cancel_enrichment -> testing_websets-cancel_enrichment
		for _, tool := range existingTools {
			if tool.Function != nil && tool.Function.Name != "" {
				existingToolName := tool.Function.Name
				if strings.HasPrefix(existingToolName, "mcp_") {
					// Strip "mcp_" then find the first "_" which ends the server name
					withoutPrefix := existingToolName[len("mcp_"):]
					underscoreIdx := strings.Index(withoutPrefix, "_")
					if underscoreIdx != -1 && underscoreIdx < len(withoutPrefix)-1 {
						toolName := withoutPrefix[underscoreIdx+1:]
						if toolName != "" {
							duplicateCheckMap[toolName] = true
							duplicateCheckMap[existingToolName] = true
						}
					}
				}
			}
		}
	case schemas.QwenCodeCLI.Matches(integrationUserAgent):
		// Qwen CLI uses pattern: mcp__{server_name}__{tool_name}  (double underscores)
		// Strip "mcp__" then skip past the first "__" (server name boundary) to get tool_name.
		// Hyphens in the original Bifrost tool name are preserved.
		// mcp__bifrost__testing_exa-web_search_exa -> testing_exa-web_search_exa
		// mcp__bifrost__ctx7-resolve-library-id    -> ctx7-resolve-library-id
		for _, tool := range existingTools {
			if tool.Function != nil && tool.Function.Name != "" {
				existingToolName := tool.Function.Name
				if strings.HasPrefix(existingToolName, "mcp__") {
					withoutPrefix := existingToolName[len("mcp__"):]
					separatorIdx := strings.Index(withoutPrefix, "__")
					if separatorIdx != -1 && separatorIdx < len(withoutPrefix)-2 {
						toolName := withoutPrefix[separatorIdx+2:]
						if toolName != "" {
							duplicateCheckMap[toolName] = true
							duplicateCheckMap[existingToolName] = true
						}
					}
				}
			}
		}
	case schemas.CodexCLI.Matches(integrationUserAgent):
		// Codex CLI uses pattern: mcp__{server_name}__{tool_name} (double underscores)
		// but ALL hyphens in the original Bifrost tool name are converted to underscores.
		// Strip "mcp__" then skip past the first "__" to get the all-underscore tool name.
		// mcp__bifrost__testing_exa_web_fetch_exa -> testing_exa_web_fetch_exa
		// mcp__bifrost__ctx7_query_docs           -> ctx7_query_docs
		// Callers must also normalize Bifrost tool names (replace "-" with "_") before lookup.
		for _, tool := range existingTools {
			if tool.Function != nil && tool.Function.Name != "" {
				existingToolName := tool.Function.Name
				if strings.HasPrefix(existingToolName, "mcp__") {
					withoutPrefix := existingToolName[len("mcp__"):]
					separatorIdx := strings.Index(withoutPrefix, "__")
					if separatorIdx != -1 && separatorIdx < len(withoutPrefix)-2 {
						toolName := withoutPrefix[separatorIdx+2:]
						if toolName != "" {
							duplicateCheckMap[toolName] = true
							duplicateCheckMap[existingToolName] = true
						}
					}
				}
			}
		}
	case schemas.OpenCode.Matches(integrationUserAgent):
		// OpenCode uses pattern: {server_name}_{tool_name} (no mcp_ prefix, single underscore, hyphens preserved)
		// Strip up to and including the first "_" to extract the Bifrost tool name.
		// bifrost_testing_exa-web_fetch_exa    -> testing_exa-web_fetch_exa
		// bifrost_ctx7-query-docs              -> ctx7-query-docs
		// bifrost_filesystem-create_directory  -> filesystem-create_directory
		for _, tool := range existingTools {
			if tool.Function != nil && tool.Function.Name != "" {
				existingToolName := tool.Function.Name
				underscoreIdx := strings.Index(existingToolName, "_")
				if underscoreIdx != -1 && underscoreIdx < len(existingToolName)-1 {
					toolName := existingToolName[underscoreIdx+1:]
					if toolName != "" {
						duplicateCheckMap[toolName] = true
						duplicateCheckMap[existingToolName] = true
					}
				}
			}
		}
	}

	return duplicateCheckMap
}

// integrationDuplicateCheck reports whether toolName is already represented in duplicateCheckMap,
// including Codex CLI's hyphen-to-underscore normalization when matching existing tools.
func integrationDuplicateCheck(duplicateCheckMap map[string]bool, toolName string, integrationUserAgent string) bool {
	if duplicateCheckMap[toolName] {
		return true
	}
	if schemas.CodexCLI.Matches(integrationUserAgent) && duplicateCheckMap[strings.ReplaceAll(toolName, "-", "_")] {
		return true
	}
	return false
}

// markToolSeenInDuplicateCheckMap records toolName in duplicateCheckMap for subsequent
// integrationDuplicateCheck calls. For Codex CLI it also marks the hyphen-to-underscore
// form so MCP-only batches cannot inject both "foo-bar" and "foo_bar".
func markToolSeenInDuplicateCheckMap(duplicateCheckMap map[string]bool, toolName string, integrationUserAgent string) {
	duplicateCheckMap[toolName] = true
	if schemas.CodexCLI.Matches(integrationUserAgent) {
		duplicateCheckMap[strings.ReplaceAll(toolName, "-", "_")] = true
	}
}

// ParseAndAddToolsToRequest parses the available tools per client and adds them to the Bifrost request.
//
// Parameters:
//   - ctx: Execution context
//   - req: Bifrost request
//   - availableToolsPerClient: Map of client name to its available tools
//
// Returns:
//   - *schemas.BifrostRequest: Bifrost request with MCP tools added
func (m *ToolsManager) ParseAndAddToolsToRequest(ctx *schemas.BifrostContext, req *schemas.BifrostRequest) *schemas.BifrostRequest {
	// MCP is only supported for chat and responses requests
	if req.ChatRequest == nil && req.ResponsesRequest == nil {
		return req
	}

	// When auto tool injection is disabled, only inject tools if the request
	// has explicit context filters set (e.g. via x-bf-mcp-include-tools header).
	if m.disableAutoToolInject.Load() {
		includeTools := ctx.Value(schemas.MCPContextKeyIncludeTools)
		includeClients := ctx.Value(schemas.MCPContextKeyIncludeClients)
		if includeTools == nil && includeClients == nil {
			return req
		}
	}

	// One CallerDiscovery gives the request its tools, its connect tools and, on the turn
	// that has not added them yet, its server instructions.
	callerDiscovery := m.clientManager.GetCallerDiscovery(ctx, !serverInstructionsInjected(ctx))
	availableTools, connectNames := m.availableTools(ctx, callerDiscovery)
	dropStaleConnectTools(ctx, req, connectNames)
	// A connect tool counts as added only once it is in the request, so a
	// caller's own tool of the same name is never taken back.
	//
	// A code-mode meta-tool is recorded on BifrostContextKeyMCPAddedTools on the same
	// terms. When the caller declared a tool of the same name, the merge loops below
	// skip Bifrost's copy and keep the caller's, so recording the name anyway would
	// let that caller-declared tool pass the check that agent-mode auto-execution
	// makes against this list. Every other tool Bifrost adds carries its client's
	// prefix, so a bare code-mode name here is Bifrost's own. The names are collected
	// and written to ctx once, after the merge: a write per name copies the list and
	// boxes it again each time.
	var insertedCodeModeBuf [4]string // the four meta-tools; stays on the stack
	insertedCodeModeTools := insertedCodeModeBuf[:0]
	recordAdded := func(toolName string) {
		if _, ok := connectNames[toolName]; ok {
			schemas.AppendToContextList(ctx, addedConnectToolsKey, toolName)
		}
		if toolName == ToolTypeListToolFiles {
			ctx.SetValue(addedCatalogueToolKey, true)
		}
		if IsCodeModeTool(toolName) {
			insertedCodeModeTools = append(insertedCodeModeTools, toolName)
		}
	}

	if len(availableTools) == 0 {
		return req
	}

	// Get integration user agent for duplicate checking
	var integrationUserAgentStr string
	integrationUserAgent := ctx.Value(schemas.BifrostContextKeyUserAgent)
	if integrationUserAgent != nil {
		if str, ok := integrationUserAgent.(string); ok {
			integrationUserAgentStr = str
		}
	}

	if len(availableTools) > 0 {
		switch req.RequestType {
		case schemas.ChatCompletionRequest, schemas.ChatCompletionStreamRequest:
			// Only allocate new Params if it's nil to preserve caller-supplied settings
			if req.ChatRequest.Params == nil {
				req.ChatRequest.Params = &schemas.ChatParameters{}
			}

			tools := req.ChatRequest.Params.Tools

			// Build integration-aware duplicate check map
			duplicateCheckMap := buildIntegrationDuplicateCheckMap(tools, integrationUserAgentStr, m.logger)

			// Add MCP tools that are not already present
			for _, mcpTool := range availableTools {
				// Skip tools with nil Function or empty Name
				if mcpTool.Function == nil || mcpTool.Function.Name == "" {
					continue
				}

				toolName := mcpTool.Function.Name

				isDuplicate := integrationDuplicateCheck(duplicateCheckMap, toolName, integrationUserAgentStr)
				if !isDuplicate {
					tools = append(tools, mcpTool)
					recordAdded(toolName)
					// Update the duplicate check map to prevent duplicates within MCP tools as well
					markToolSeenInDuplicateCheckMap(duplicateCheckMap, toolName, integrationUserAgentStr)
				} else if refreshesCatalogueTool(ctx, toolName) {
					if i := slices.IndexFunc(tools, func(tool schemas.ChatTool) bool {
						return tool.Function != nil && tool.Function.Name == toolName
					}); i >= 0 {
						tools = slices.Clone(tools)
						tools[i] = mcpTool
					}
				}
			}
			req.ChatRequest.Params.Tools = tools
		case schemas.ResponsesRequest, schemas.ResponsesStreamRequest:
			// Only allocate new Params if it's nil to preserve caller-supplied settings
			if req.ResponsesRequest.Params == nil {
				req.ResponsesRequest.Params = &schemas.ResponsesParameters{}
			}

			tools := req.ResponsesRequest.Params.Tools

			// Convert Responses tools to ChatTool format for duplicate checking
			existingChatTools := make([]schemas.ChatTool, 0, len(tools))
			for _, tool := range tools {
				if tool.Name != nil {
					existingChatTools = append(existingChatTools, schemas.ChatTool{
						Type: schemas.ChatToolTypeFunction,
						Function: &schemas.ChatToolFunction{
							Name: *tool.Name,
						},
					})
				}
			}

			// Build integration-aware duplicate check map
			duplicateCheckMap := buildIntegrationDuplicateCheckMap(existingChatTools, integrationUserAgentStr, m.logger)

			// Add MCP tools that are not already present
			for _, mcpTool := range availableTools {
				// Skip tools with nil Function or empty Name
				if mcpTool.Function == nil || mcpTool.Function.Name == "" {
					continue
				}

				toolName := mcpTool.Function.Name

				isDuplicate := integrationDuplicateCheck(duplicateCheckMap, toolName, integrationUserAgentStr)
				if !isDuplicate {
					responsesTool := mcpTool.ToResponsesTool()
					if responsesTool.Name == nil {
						continue
					}
					tools = append(tools, *responsesTool)
					recordAdded(toolName)
					markToolSeenInDuplicateCheckMap(duplicateCheckMap, toolName, integrationUserAgentStr)
				} else if refreshesCatalogueTool(ctx, toolName) {
					if i := slices.IndexFunc(tools, func(tool schemas.ResponsesTool) bool {
						return tool.Name != nil && *tool.Name == toolName
					}); i >= 0 {
						tools = slices.Clone(tools)
						tools[i] = *mcpTool.ToResponsesTool()
					}
				}
			}
			req.ResponsesRequest.Params.Tools = tools
		}
	}

	appendAddedMCPTools(ctx, insertedCodeModeTools)
	m.addServerInstructionsToRequest(ctx, req, callerDiscovery)
	return req
}

// appendAddedMCPTools records names on BifrostContextKeyMCPAddedTools with one copy of
// the list and one write to ctx, where schemas.AppendToContextList does both per name.
// A name already on the list is not added again.
func appendAddedMCPTools(ctx *schemas.BifrostContext, names []string) {
	if len(names) == 0 {
		return
	}
	existing, _ := ctx.Value(schemas.BifrostContextKeyMCPAddedTools).([]string)
	merged := make([]string, len(existing), len(existing)+len(names))
	copy(merged, existing)
	for _, name := range names {
		if !slices.Contains(merged, name) {
			merged = append(merged, name)
		}
	}
	if len(merged) > len(existing) {
		ctx.SetValue(schemas.BifrostContextKeyMCPAddedTools, merged)
	}
}

// dropStaleConnectTools takes out of req the connect tools Bifrost added on an
// earlier agent turn that it no longer offers as connect tools (offered names the
// ones it does): their caller has connected, and the client's own tools take their
// place, including an upstream tool of the same name, whose definition then goes
// in where Bifrost's was. The agent loop reuses the first turn's tools and
// injection only adds, so without this a connect tool would stay for the rest of
// the loop. Only tools Bifrost itself added are taken out, and a name taken out
// stops counting as one, so a same-named upstream tool is left alone afterwards.
func dropStaleConnectTools(ctx *schemas.BifrostContext, req *schemas.BifrostRequest, offered map[string]struct{}) {
	added, _ := ctx.Value(addedConnectToolsKey).([]string)
	if len(added) == 0 {
		return
	}
	var kept []string
	for _, name := range added {
		if _, ok := offered[name]; ok {
			kept = append(kept, name)
		}
	}
	if len(kept) == len(added) {
		return
	}
	ctx.SetValue(addedConnectToolsKey, kept)
	stale := func(name string) bool {
		if _, ok := offered[name]; ok {
			return false
		}
		return slices.Contains(added, name)
	}
	switch {
	case req.ChatRequest != nil && req.ChatRequest.Params != nil:
		req.ChatRequest.Params.Tools = slices.DeleteFunc(req.ChatRequest.Params.Tools, func(tool schemas.ChatTool) bool {
			return tool.Function != nil && stale(tool.Function.Name)
		})
	case req.ResponsesRequest != nil && req.ResponsesRequest.Params != nil:
		req.ResponsesRequest.Params.Tools = slices.DeleteFunc(req.ResponsesRequest.Params.Tools, func(tool schemas.ResponsesTool) bool {
			return tool.Name != nil && stale(*tool.Name)
		})
	}
}

// addedCatalogueToolKey marks, on a request's context, that Bifrost added listToolFiles to the
// request. Its description carries the catalogue of the code mode servers the caller reaches, so a
// later turn of the agent loop replaces it with that turn's listing: a server connected during the
// request is then named. A listToolFiles the caller defined is never marked, and stays the caller's.
const addedCatalogueToolKey schemas.BifrostContextKey = "bifrost-mcp-added-catalogue-tool"

// refreshesCatalogueTool reports whether toolName is the listToolFiles an earlier turn of this
// request added, which this turn's listing replaces.
func refreshesCatalogueTool(ctx *schemas.BifrostContext, toolName string) bool {
	if toolName != ToolTypeListToolFiles {
		return false
	}
	added, _ := ctx.Value(addedCatalogueToolKey).(bool)
	return added
}

// serverInstructionsInjected reports whether an earlier turn of this request already
// added the server instructions to its prompt.
func serverInstructionsInjected(ctx *schemas.BifrostContext) bool {
	injected, ok := ctx.Value(schemas.BifrostContextKeyMCPInstructionsInjected).(bool)
	return ok && injected
}

// addServerInstructionsToRequest carries the upstream servers' own usage guidance into the
// prompt, so a policy set on the MCP server ("always update the doc on a relevant change")
// reaches the model instead of having to be duplicated into every client's system prompt.
//
// Unconditional, and it costs tokens plus a changed prompt prefix on every MCP-bearing request.
// Only mcp_disable_auto_tool_inject suppresses it, and that drops the tools too; the caps are not
// an off switch, since InstructionCaps clamps a non-positive value back to the default.
//
// The code mode clients are named on a line after the blocks (see codeModePointer): their own
// instructions ride in their stubs, but the model has to know they exist to open one.
//
// callerDiscovery is the request's, read with its tools.
func (m *ToolsManager) addServerInstructionsToRequest(ctx *schemas.BifrostContext, req *schemas.BifrostRequest, callerDiscovery CallerDiscovery) {
	// The agent loop re-enters this path once per turn against the same context. Without
	// this guard the block would be prepended again on every turn, growing the prompt
	// without bound over a long tool-calling conversation.
	if serverInstructionsInjected(ctx) {
		return
	}

	var codeModeClients []string
	if m.codeMode != nil {
		codeModeClients = callerDiscovery.CodeModeClients
	}
	instructions := aggregateWithCodeModePointer(callerDiscovery.Instructions, m.instructionCaps(), codeModeClients)
	if instructions == "" {
		return
	}

	switch req.RequestType {
	case schemas.ChatCompletionRequest, schemas.ChatCompletionStreamRequest:
		// Prepended as its own message rather than merged into the caller's system
		// message: theirs is left byte-identical, and staying ahead of it leaves the
		// caller's own instructions last, where a conflict resolves in their favour.
		req.ChatRequest.Input = append([]schemas.ChatMessage{{
			Role:    schemas.ChatMessageRoleSystem,
			Content: &schemas.ChatMessageContent{ContentStr: &instructions},
		}}, req.ChatRequest.Input...)
		// Recorded so prompt-cache placement can tell this message from the caller's and
		// resolve its points against the caller's transcript (see promptCacheChatRequest).
		ctx.SetValue(schemas.BifrostContextKeyMCPInstructionsText, &instructions)
	case schemas.ResponsesRequest, schemas.ResponsesStreamRequest:
		if req.ResponsesRequest.Params == nil {
			req.ResponsesRequest.Params = &schemas.ResponsesParameters{}
		}
		if existing := req.ResponsesRequest.Params.Instructions; existing != nil && *existing != "" {
			combined := *existing + "\n\n" + instructions
			req.ResponsesRequest.Params.Instructions = &combined
		} else {
			req.ResponsesRequest.Params.Instructions = &instructions
		}
	default:
		return
	}
	ctx.SetValue(schemas.BifrostContextKeyMCPInstructionsInjected, true)
}

// ============================================================================
// TOOL REGISTRATION AND DISCOVERY
// ============================================================================

// ExecuteTool executes a tool call and returns the result.
// This is the primary tool executor that works with both Chat Completions and Responses APIs.
//
// Parameters:
//   - ctx: Execution context
//   - request: The MCP request containing the tool call (Chat or Responses format)
//   - clientConn: The client connection for executing the tool
//   - executionConfig: The MCP client configuration for execution context
//
// Returns:
//   - *schemas.BifrostMCPResponse: Tool execution result (Chat or Responses format)
//   - error: Any execution error
func (m *ToolsManager) ExecuteTool(
	ctx *schemas.BifrostContext,
	request *schemas.BifrostMCPRequest,
	clientConn *client.Client,
	executionConfig *schemas.MCPClientConfig,
) (*schemas.BifrostMCPResponse, error) {
	return m.executeToolWithResolved(ctx, request, clientConn, executionConfig, nil)
}

func (m *ToolsManager) executeToolWithResolved(
	ctx *schemas.BifrostContext,
	request *schemas.BifrostMCPRequest,
	clientConn *client.Client,
	executionConfig *schemas.MCPClientConfig,
	resolvedTool *schemas.ChatTool,
) (*schemas.BifrostMCPResponse, error) {
	// Validate request is not nil
	if request == nil {
		return nil, fmt.Errorf("request cannot be nil")
	}

	// Extract tool call based on request type
	var toolCall *schemas.ChatAssistantMessageToolCall
	switch request.RequestType {
	case schemas.MCPRequestTypeChatToolCall:
		toolCall = request.ChatAssistantMessageToolCall
	case schemas.MCPRequestTypeResponsesToolCall:
		// Validate ResponsesToolMessage is not nil before conversion
		if request.ResponsesToolMessage == nil {
			return nil, fmt.Errorf("ResponsesToolMessage cannot be nil for ResponsesToolCall request type")
		}
		// Convert Responses format to Chat format for internal execution
		toolCall = request.ResponsesToolMessage.ToChatAssistantMessageToolCall()
		if toolCall == nil {
			return nil, fmt.Errorf("failed to convert Responses tool message to Chat format")
		}
	default:
		return nil, fmt.Errorf("invalid request type: %s", request.RequestType)
	}

	// Validate toolCall and nested fields
	if toolCall == nil {
		return nil, fmt.Errorf("tool call cannot be nil")
	}
	// Function is a struct value (not a pointer), so it always exists, but Name can be nil
	if toolCall.Function.Name == nil {
		return nil, fmt.Errorf("tool call missing function name")
	}

	now := time.Now()

	// Execute the tool in Chat format (internal execution format)
	chatResult, clientName, originalToolName, err := m.executeToolInternal(ctx, toolCall, clientConn, executionConfig, resolvedTool)
	if err != nil {
		return nil, err
	}

	latency := time.Since(now).Milliseconds()

	extraFields := schemas.BifrostMCPResponseExtraFields{
		ClientName: clientName,
		ToolName:   originalToolName,
		Latency:    latency,
	}

	// Return result in the appropriate format
	switch request.RequestType {
	case schemas.MCPRequestTypeChatToolCall:
		return &schemas.BifrostMCPResponse{
			ChatMessage: chatResult,
			ExtraFields: extraFields,
		}, nil
	case schemas.MCPRequestTypeResponsesToolCall:
		// Validate chatResult is not nil before conversion
		if chatResult == nil {
			return nil, fmt.Errorf("chat result cannot be nil for ResponsesToolCall request type")
		}
		responsesMessage := schemas.ToolResultForResponses(chatResult).ToResponsesToolMessage()
		if responsesMessage == nil {
			return nil, fmt.Errorf("failed to convert tool result to Responses format")
		}
		return &schemas.BifrostMCPResponse{
			ResponsesMessage: responsesMessage,
			ExtraFields:      extraFields,
		}, nil
	default:
		return nil, fmt.Errorf("invalid request type: %s", request.RequestType)
	}
}

// executeToolInternal is the internal tool executor that works with Chat format.
// This is used internally by ExecuteTool after format conversion.
// Returns: (message, clientName, originalToolName, error)
func (m *ToolsManager) executeToolInternal(
	ctx *schemas.BifrostContext,
	toolCall *schemas.ChatAssistantMessageToolCall,
	clientConn *client.Client,
	executionConfig *schemas.MCPClientConfig,
	cachedTool *schemas.ChatTool,
) (*schemas.ChatMessage, string, string, error) {
	toolName := *toolCall.Function.Name

	// Check if this is a code mode tool and delegate to CodeMode implementation
	if m.codeMode != nil && m.codeMode.IsCodeModeTool(toolName) {
		msg, err := m.codeMode.ExecuteTool(ctx, *toolCall)
		return msg, "", toolName, err
	}

	// The caller (MCPManager.prepareToolExecution → executeToolWithHooks /
	// ExecuteChatTool) is responsible for resolving the tool to a client and
	// supplying the corresponding connection + execution config. Tool
	// availability and permission checks are enforced at that layer, so no
	// redundant lookup is needed here.

	// Parse tool arguments
	var arguments map[string]interface{}
	if strings.TrimSpace(toolCall.Function.Arguments) == "" {
		arguments = map[string]interface{}{}
	} else {
		if err := json.Unmarshal([]byte(toolCall.Function.Arguments), &arguments); err != nil {
			return nil, "", "", fmt.Errorf("failed to parse tool arguments for '%s': %v", toolName, err)
		}
	}

	// Strip the client name prefix from tool name before calling MCP server. Tools are listed and
	// resolved by their exact upstream names, so what remains is the name the server expects.
	originalMCPToolName := StripClientPrefix(toolName, executionConfig.Name)

	// Create timeout context for tool execution.
	// Per-server timeout (executionConfig.ToolExecutionTimeout) takes precedence over the global.
	toolExecutionTimeout := m.executionTimeout(executionConfig)
	toolCtx, cancel := context.WithTimeout(ctx, toolExecutionTimeout)
	defer cancel()
	// What a timeout reports: the client's timeout, or less when the caller's own deadline comes
	// first, so the message never names a limit that did not stop the call. A deadline that has
	// already passed leaves a budget of zero, not a negative one.
	callBudget := toolExecutionTimeout
	if deadline, ok := ctx.Deadline(); ok {
		if remaining := time.Until(deadline); remaining < callBudget {
			callBudget = max(remaining, 0).Round(time.Millisecond)
		}
	}

	// The connection (shared persistent OR ephemeral per-call) is supplied by
	// the caller via AcquireClientConn. Admin-level credentials live on the
	// transport; per-request filtered context-extras are injected uniformly by the
	// transport headerFunc (see createHTTPConnection/createSSEConnection), so no
	// per-call Header is set here — that keeps ping/list_tools and tools/call on a
	// single header path.
	callRequest := mcp.CallToolRequest{
		Request: mcp.Request{
			Method: string(mcp.MethodToolsCall),
		},
		Params: mcp.CallToolParams{
			Name:      originalMCPToolName,
			Arguments: arguments,
		},
	}
	if cachedTool == nil && m.clientManager != nil && executionConfig != nil {
		if t, ok := m.clientManager.GetToolsForClient(ctx, executionConfig.ID)[toolName]; ok {
			cachedTool = &t
		}
	}
	ApplyParamHeaders(clientConn, &callRequest, cachedTool)

	// ToolCallRetryConfig, not ConnectRetryConfig/PerCallConnectRetryConfig:
	// unlike a bare connect, this call may not be idempotent, so it only gets
	// a couple of quick, latency-conscious attempts. isTransientToolCallError
	// (ToolCallRetryConfig's configured classifier) already treats
	// auth-shaped failures as non-retryable. Those fail immediately here
	// with zero retries and reach the isAuthFailure check below unchanged.
	toolWait := schemas.BeginUpstreamWait(ctx)
	var toolResponse *mcp.CallToolResult
	callErr := ExecuteWithRetry(
		toolCtx,
		func() error {
			var err error
			toolResponse, err = CallUpstreamTool(toolCtx, clientConn, callRequest, true)
			return err
		},
		ToolCallRetryConfig,
		m.logger,
	)
	toolWait.End()
	if callErr != nil {
		// Set by the recovery below when it gave up because the tool budget ran
		// out, as opposed to because the reconnect or the retry failed on its
		// own. Only the recovery can tell those apart, so it reports it rather
		// than leaving this to infer it from a deadline that expires at the
		// same instant the wait ends.
		recoveryExhaustedBudget := false

		// Sentinel-wrapped so the gate can classify error.type (timeout vs tool_error).
		if toolCtx.Err() == context.DeadlineExceeded {
			return nil, "", "", fmt.Errorf("MCP tool call timed out after %v: %s: %w", callBudget, toolName, ErrMCPToolTimeout)
		}

		// Two failures are worth reacting to instead of surfacing an opaque
		// error, because the same reconnect fixes both and the caller's own
		// request can usually be salvaged behind it:
		//
		//   - A clean upstream auth rejection on an otherwise-healthy
		//     connection (AcquireClientConn already succeeded once to get this
		//     far) means Bifrost's own credential bookkeeping and the upstream
		//     server disagree about whether it's still valid.
		//   - A session the upstream has abandoned. This one had no recovery
		//     at all: it is not auth-shaped, and it matches no transient
		//     substring, so ToolCallRetryConfig does not even retry it. Every
		//     later call failed the same way until the periodic connection
		//     checker reconnected, up to a full check interval away. Only on
		//     revisions that have sessions: mcp-go reports any 404 as a
		//     terminated session, which on 2026-07-28 it cannot be.
		//
		// See attemptCallFailureRecovery for the per-auth-type mechanics.
		if isAuthFailure(callErr) || (isDeadSessionError(callErr) && hasProtocolSession(clientConn)) {
			// Recovery runs inside this call's own budget, not the caller's.
			// The attempt above already spent part of toolCtx, and handing the
			// parent ctx down instead would let the reconnect wait its full
			// budget and then grant the retry a second, complete
			// tool_execution_timeout - so a recovered call could take twice the
			// configured bound plus the wait, once per step in agent mode.
			// Deriving from toolCtx caps the wait and the retry together
			// against what is left of the one budget (BifrostContext.Deadline
			// falls through to the parent when it carries none of its own).
			// The background reconnect stays independent of it either way:
			// triggerBackgroundReconnect runs on context.Background().
			recoveryCtx := schemas.NewBifrostContext(toolCtx, schemas.NoDeadline)
			retryResponse, recovered, budgetExhausted := m.attemptCallFailureRecovery(recoveryCtx, toolName, callRequest, executionConfig, cachedTool, toolExecutionTimeout)
			recoveryExhaustedBudget = budgetExhausted
			if recovered {
				// Mirrors the non-retry success path below, IsError included.
				return createToolResponseMessage(*toolCall, retryResponse, toolName), executionConfig.Name, originalMCPToolName, nil
			}
		}

		m.logger.Error("%s Tool execution failed for %s via client %s: %v", MCPLogPrefix, toolName, executionConfig.Name, callErr)
		// Reported by the recovery itself rather than inferred from toolCtx:
		// recovery runs inside that budget, so consuming what was left of it is
		// an ordinary outcome of the bounded wait, but the wait ends AT the
		// binding deadline, so re-reading toolCtx.Err() here is a coin flip
		// against a clock mid-flip. The call did run out of time, and callers
		// classify on these sentinels (see mcpErrorType), so it has to read as
		// a timeout. No duration is quoted because the binding deadline may
		// have been the caller's own rather than toolExecutionTimeout; the
		// original cause is kept instead.
		if recoveryExhaustedBudget {
			return nil, "", "", fmt.Errorf("MCP tool call for %s ran out of time during recovery: %v: %w", toolName, callErr, ErrMCPToolTimeout)
		}
		if explained, ok := DescribeUnservableInput(callErr, executionConfig.Name); ok {
			return nil, "", "", fmt.Errorf("MCP tool call failed for %s: %s: %w", toolName, explained, ErrMCPToolCallFailed)
		}
		return nil, "", "", fmt.Errorf("MCP tool call failed for %s: %v: %w", toolName, callErr, ErrMCPToolCallFailed)
	}

	return createToolResponseMessage(*toolCall, toolResponse, toolName), executionConfig.Name, originalMCPToolName, nil
}

// CallToolWithin calls the tool and answers no later than ctx's deadline. A
// remote transport stops at the deadline itself, but an in-process server runs
// the handler on the calling goroutine and returns only when the handler does,
// so the call runs on its own goroutine and a late result is dropped. A result
// that arrives once the deadline has passed is dropped too: a handler that
// returns when its context ends has not finished the work in time.
func CallToolWithin(ctx context.Context, conn *client.Client, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	type outcome struct {
		result *mcp.CallToolResult
		err    error
	}
	done := make(chan outcome, 1)
	go func() {
		result, err := conn.CallTool(ctx, req)
		done <- outcome{result, err}
	}()
	select {
	case o := <-done:
		if o.err == nil && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return o.result, o.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// attemptCallFailureRecovery reacts to a live tool call that failed for a
// reason a fresh connection repairs: a clean upstream auth rejection (a 401
// or 403 from the upstream's transport), or a session the upstream has
// abandoned (isDeadSessionError). Both land here because the remedy is identical;
// the credential force-refresh below is simply redundant, not harmful, for the
// session case, and a dead session and a rotated credential often arrive
// together anyway. The mechanics differ by auth type:
//
//   - Per-user (RequiresPerCallConnection==true): cheap and ephemeral, no
//     rate limiter guards it — force a credential refresh, re-acquire a
//     fresh connection, and retry the SAME call synchronously, exactly once.
//     The refresh runs even when the safety opt-out suppresses the retry,
//     detached so the caller's error is not held up for it: otherwise the
//     credential just rejected stays cached, and every later call from this
//     caller to this server, for any tool, reuses it and fails until it
//     expires. A dead session cannot persist here (every call dials fresh),
//     so in practice only the auth reason reaches this branch.
//   - Shared (RequiresPerCallConnection==false): the bearer is baked into the
//     persistent transport at connect time, and so is the session, so healing
//     either requires a full ReconnectClient, which chains multiple retried
//     connection steps and can take minutes worst-case. Trigger it in the background unconditionally
//     (the connection must heal even when the retry below is suppressed),
//     then wait a bounded budget for it to finish; if it completes in time,
//     retry the SAME call once on the healed connection. If it does not,
//     surface the original error while the reconnect keeps running so the
//     NEXT call succeeds.
//
// Returns (response, true, _) only when a synchronous retry ran and actually
// succeeded — the only case where the caller should treat this as a success
// instead of the original failure. Every other outcome (opt-out gate,
// reconnect timeout or failure, retry-also-failed) is (nil, false, _).
//
// The third result reports whether the attempt gave up because the tool's
// remaining budget ran out, as opposed to because the reconnect or the retry
// failed on its own. Only this function can tell those apart, and the caller
// needs the distinction to classify the failure as a timeout rather than a
// tool error: see executeToolInternal. On the per-user branch, which has no
// reconnect budget of its own, it is true only when re-acquiring the
// connection or the retry failed after the call's deadline had passed.
func (m *ToolsManager) attemptCallFailureRecovery(
	ctx *schemas.BifrostContext,
	toolName string,
	callRequest mcp.CallToolRequest,
	executionConfig *schemas.MCPClientConfig,
	cachedTool *schemas.ChatTool,
	toolExecutionTimeout time.Duration,
) (*mcp.CallToolResult, bool, bool) {
	state, stateDiscovery := m.clientManager.GetClientForTool(ctx, toolName)

	// Safety opt-out: a spurious retry against a destructive, non-idempotent
	// tool could cause a real-world side effect twice. This gates only the
	// retry; on either path the credential or connection is still healed first.
	//
	// Fail closed on missing hints, matching the MCP spec's own defaults
	// (destructiveHint defaults to true, idempotentHint to false, each only
	// meaningful when readOnlyHint is false) rather than this package's
	// unrelated Go zero-value default of false for both: an unannotated tool
	// is common (both hints are optional per spec) and treating it as safe
	// to retry would auto-retry an actually-destructive tool whose server
	// simply never set the hint.
	retryOptedOut := false
	retryTool := cachedTool
	if state != nil {
		if tool, ok := stateDiscovery.GetTools()[toolName]; ok {
			retryTool = &tool
			if !isRetrySafe(tool) {
				m.logger.Debug("%s Skipping auth-failure auto-retry for destructive, non-idempotent tool %s", MCPLogPrefix, toolName)
				retryOptedOut = true
			}
		}
	}

	var retryResponse *mcp.CallToolResult
	recovered, budgetExhausted := m.recoverCall(ctx, toolName, state, executionConfig, toolExecutionTimeout, retryOptedOut,
		func(state *schemas.MCPClientState) bool {
			reconnectedTools := m.clientManager.GetToolsForClient(ctx, state.ExecutionConfig.ID)
			if updated, ok := reconnectedTools[toolName]; ok {
				retryTool = &updated
				return true
			}
			return false
		},
		func(ctx context.Context, conn *client.Client) error {
			ApplyParamHeaders(conn, &callRequest, retryTool)
			var err error
			retryResponse, err = CallUpstreamTool(ctx, conn, callRequest, true)
			return err
		})
	if !recovered {
		return nil, false, budgetExhausted
	}
	return retryResponse, true, false
}

// isRetrySafe reports whether a failed call to tool may be replayed automatically: a read-only,
// non-destructive or idempotent tool. Missing hints take the MCP spec's own defaults
// (destructiveHint true, idempotentHint false), so an unannotated tool is not retried.
func isRetrySafe(tool schemas.ChatTool) bool {
	readOnly := false
	destructive := true
	idempotent := false
	if tool.Annotations != nil {
		if tool.Annotations.ReadOnlyHint != nil {
			readOnly = *tool.Annotations.ReadOnlyHint
		}
		if tool.Annotations.DestructiveHint != nil {
			destructive = *tool.Annotations.DestructiveHint
		}
		if tool.Annotations.IdempotentHint != nil {
			idempotent = *tool.Annotations.IdempotentHint
		}
	}
	return readOnly || !destructive || idempotent
}

// RecoverCodeModeToolCall is attemptCallFailureRecovery for a tool call made from code mode,
// which already holds the client it called (state) and the connection the call failed on
// (conn). When callErr is a clean upstream auth rejection, or a dead session on a revision
// with sessions, it heals the client's connection and, when the tool is safe to retry, runs
// retry once on the fresh connection, handing it the tool as discovery now describes it. ctx
// bounds the wait and the retry. It returns (recovered, budgetExhausted): whether the retry ran
// and succeeded, and whether ctx's deadline ran out during recovery. When not recovered the
// caller surfaces callErr, or a timeout when the budget ran out.
func (m *ToolsManager) RecoverCodeModeToolCall(
	ctx *schemas.BifrostContext,
	state *schemas.MCPClientState,
	conn *client.Client,
	toolName string,
	callErr error,
	retry func(context.Context, *client.Client, *schemas.ChatTool) error,
) (bool, bool) {
	if state == nil || state.ExecutionConfig == nil {
		return false, false
	}
	if !isAuthFailure(callErr) && !(isDeadSessionError(callErr) && hasProtocolSession(conn)) {
		return false, false
	}
	executionConfig := state.ExecutionConfig
	// A tool discovery does not list (a pre-hook may rename the call) has no
	// annotations to vouch for a replay, so it is not retried.
	tool, found := m.clientManager.GetToolsForClient(ctx, executionConfig.ID)[toolName]
	retryOptedOut := !found
	if found && !isRetrySafe(tool) {
		m.logger.Debug("%s Skipping auto-retry for destructive, non-idempotent tool %s", MCPLogPrefix, toolName)
		retryOptedOut = true
	}
	// A tool discovery does not list is never replayed (retryOptedOut); when a replay
	// runs, serves below has already set this to the rediscovered tool.
	var retryTool *schemas.ChatTool
	if found {
		retryTool = &tool
	}
	return m.recoverCall(ctx, toolName, state, executionConfig, m.executionTimeout(executionConfig), retryOptedOut,
		func(state *schemas.MCPClientState) bool {
			// The reconnect replaced discovery: the replay is judged and bound by the
			// tool as the reconnected client now describes it. The connection is healed
			// by the time this runs, so refusing the replay here leaves it healed.
			updated, ok := m.clientManager.GetToolsForClient(ctx, state.ExecutionConfig.ID)[toolName]
			if !ok {
				return false
			}
			if !isRetrySafe(updated) {
				m.logger.Debug("%s Skipping auto-retry for %s: rediscovered as destructive, non-idempotent", MCPLogPrefix, toolName)
				return false
			}
			retryTool = &updated
			return true
		},
		func(ctx context.Context, conn *client.Client) error {
			return retry(ctx, conn, retryTool)
		})
}

// recoverCall heals the connection a call failed on and, unless retryOptedOut, runs retry once on a
// fresh one (attemptCallFailureRecovery has the mechanics). serves, when set, reports whether the
// reconnected client still offers what failed. Returns (recovered, budgetExhausted).
func (m *ToolsManager) recoverCall(
	ctx *schemas.BifrostContext,
	label string,
	state *schemas.MCPClientState,
	executionConfig *schemas.MCPClientConfig,
	toolExecutionTimeout time.Duration,
	retryOptedOut bool,
	serves func(*schemas.MCPClientState) bool,
	retry func(context.Context, *client.Client) error,
) (bool, bool) {
	if !m.credStore.RequiresPerCallConnection(executionConfig) {
		return m.recoverSharedConnection(ctx, label, executionConfig, toolExecutionTimeout, retryOptedOut, serves, retry)
	}

	if state == nil {
		// No client state means no connection to re-acquire: nothing to retry.
		return false, false
	}
	if state.ExecutionConfig == nil || state.ExecutionConfig.ID != executionConfig.ID {
		// The tool name now resolves to another client: this one was deleted
		// and re-added under the same name while the call was in flight. The
		// call was permitted for the old client, so it is not retried against
		// the new one (the shared branch guards the same way).
		return false, false
	}

	if retryOptedOut {
		// No retry will use the refreshed credential, so the caller's error is
		// not held up for it; the next call picks it up.
		go m.forceRefreshDetached(ctx, executionConfig, toolExecutionTimeout)
		return false, false
	}

	if err := m.credStore.ForceRefresh(ctx, executionConfig); err != nil {
		// Not fatal to the retry attempt itself: the forced refresh may fail
		// because there's nothing to refresh yet, or because the token is
		// permanently dead — in the latter case the refresh path has already
		// flipped the token row to needs_reauth, and the AcquireClientConn
		// call below will surface that through the existing per-user
		// re-auth error path on its own. Either way, still attempt the
		// retry with whatever credential resolves.
		m.logger.Debug("%s Forced credential refresh before retry failed for %s (retrying anyway): %v", MCPLogPrefix, executionConfig.Name, err)
	}

	conn, release, err := m.clientManager.AcquireClientConn(ctx, state)
	if err != nil {
		m.logger.Debug("%s Auth-failure retry could not re-acquire a connection for %s: %v", MCPLogPrefix, label, err)
		return false, deadlinePassed(ctx)
	}
	defer release()

	// Discovery may have changed while the connection was acquired: as on the
	// shared branch, serves judges the replay by the tool as discovery
	// describes it now, and binds the retry to it.
	if serves != nil && !serves(state) {
		m.logger.Debug("%s Skipping retry for %s: the client no longer offers it as it did", MCPLogPrefix, label)
		return false, false
	}

	retryCtx, cancel := context.WithTimeout(ctx, toolExecutionTimeout)
	defer cancel()

	retryWait := schemas.BeginUpstreamWait(ctx)
	retryErr := retry(retryCtx, conn)
	retryWait.End()
	if retryErr != nil {
		m.logger.Debug("%s Auth-failure retry also failed for %s: %v", MCPLogPrefix, label, retryErr)
		return false, deadlinePassed(ctx)
	}

	m.logger.Debug("%s Auth-failure retry succeeded for %s", MCPLogPrefix, label)
	return true, false
}

// deadlinePassed reports whether ctx's deadline has passed: a replay that failed by then ran
// out of the call's remaining time rather than failing on its own.
func deadlinePassed(ctx context.Context) bool {
	deadline, ok := ctx.Deadline()
	return ok && !time.Now().Before(deadline)
}

// executionTimeout is config's own tool execution timeout, else the global one.
func (m *ToolsManager) executionTimeout(config *schemas.MCPClientConfig) time.Duration {
	if config != nil && config.ToolExecutionTimeout > 0 {
		return config.ToolExecutionTimeout
	}
	return m.toolExecutionTimeout.Load().(time.Duration)
}

// forceRefreshDetached refreshes config's credential for the caller on ctx
// without holding the caller up, for a failed call whose retry was skipped.
// The refresh keeps ctx's values, which say whose credential it is, but not
// its cancellation, since the request ends as soon as its error is returned;
// timeout bounds it instead. A failure is only logged: the next call resolves
// the credential again either way.
func (m *ToolsManager) forceRefreshDetached(ctx *schemas.BifrostContext, config *schemas.MCPClientConfig, timeout time.Duration) {
	refreshCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	defer cancel()
	if err := m.credStore.ForceRefresh(schemas.NewBifrostContext(refreshCtx, schemas.NoDeadline), config); err != nil {
		m.logger.Debug("%s Forced credential refresh after a skipped retry failed for %s: %v", MCPLogPrefix, config.Name, err)
	}
}

// recoverSharedConnection handles the shared-connection half of
// attemptCallFailureRecovery. It always triggers the background force-refresh
// + reconnect first, so the connection heals even when retryOptedOut
// suppresses the retry. It then waits up to MCPSharedAuthRetryReconnectBudget
// (further capped by the caller's remaining deadline) for the reconnect to
// finish; a caller that lost the reconnect race to a concurrent 401 joins the
// winner's in-flight attempt via AwaitReconnect. On an in-budget successful
// reconnect it re-acquires the healed connection and retries the SAME call
// exactly once. Any other outcome returns (nil, false) so the original error
// surfaces, with the reconnect still running in the background on a timeout.
func (m *ToolsManager) recoverSharedConnection(
	ctx *schemas.BifrostContext,
	label string,
	executionConfig *schemas.MCPClientConfig,
	toolExecutionTimeout time.Duration,
	retryOptedOut bool,
	serves func(*schemas.MCPClientState) bool,
	retry func(context.Context, *client.Client) error,
) (bool, bool) {
	reconnectResult := m.triggerBackgroundReconnect(executionConfig)
	if retryOptedOut || reconnectResult == nil || executionConfig == nil {
		return false, false
	}

	budget := MCPSharedAuthRetryReconnectBudget
	// Whether the caller's remaining time, rather than the reconnect budget, is
	// what bounds this wait. Only then does the wait expiring mean the tool call
	// itself ran out of time: the reconnect budget lapsing on its own leaves the
	// tool's budget untouched, and with a 30s default tool timeout against a 10s
	// reconnect budget that is the ordinary case rather than a corner.
	deadlineBound := false
	if callerDeadline, hasDeadline := ctx.Deadline(); hasDeadline {
		if remaining := time.Until(callerDeadline); remaining < budget {
			budget = remaining
			deadlineBound = true
		}
	}
	if budget <= 0 {
		// Only reachable through the branch above, with the deadline already
		// passed, so deadlineBound is necessarily true here.
		return false, deadlineBound
	}
	waitDeadline := time.Now().Add(budget)

	timer := time.NewTimer(budget)
	defer timer.Stop()
	select {
	case reconnectErr := <-reconnectResult:
		if reconnectErr != nil {
			// The trigger may have lost the race to a concurrent reconnect of
			// the same client (e.g. another 401 or the health monitor); join
			// that in-flight attempt for the remaining budget instead of
			// giving up. When the error was a real reconnect failure there is
			// no in-flight operation left and this returns immediately.
			// The join runs aside so that a canceled caller is not held for
			// the rest of the budget; it ends on its own when the budget does.
			joinResult := make(chan bool, 1)
			go func() {
				joined, joinErr := m.clientManager.AwaitReconnect(executionConfig.ID, time.Until(waitDeadline))
				joinResult <- joined && joinErr == nil
			}()
			select {
			case ok := <-joinResult:
				if !ok {
					return false, deadlinePassed(ctx)
				}
			case <-ctx.Done():
				return false, errors.Is(ctx.Err(), context.DeadlineExceeded)
			}
		}
	case <-ctx.Done():
		// Caller cancellation, not just deadline: a canceled request must not
		// park here for the remaining budget. The reconnect keeps running in
		// the background either way.
		// Deadline and cancellation both land here and only the former is a
		// timeout. Reading ctx.Err() inside this branch is well defined: Done
		// is already closed, so there is no clock mid-flip to lose a race to.
		return false, errors.Is(ctx.Err(), context.DeadlineExceeded)
	case <-timer.C:
		m.logger.Debug("%s Reconnect for %s did not finish within the retry budget; surfacing the original auth failure", MCPLogPrefix, executionConfig.Name)
		return false, deadlineBound
	}

	// The reconnect replaces the client state entry, so re-resolve it to pick
	// up the fresh connection. Reacquire by the reconnected client's own
	// name, not GetClientForTool(toolName): that resolves through global
	// tool-name routing across every client, so if routing changed while the
	// reconnect was in flight (e.g. another client now also serves this tool
	// name) it could silently retry the original callRequest against an
	// unintended upstream. Reject the retry outright if the resolved state's
	// ExecutionConfig.ID doesn't match the client this recovery is actually
	// for, or if the tool it was reconnected for is no longer on it —
	// letting the original auth failure surface is strictly safer than
	// guessing. GetClientByName returns a snapshot copy of the client state,
	// so it must be re-resolved after the reconnect to pick up the fresh
	// connection; the tool's continued presence is checked against the
	// discovery store's current discovery for this client.
	state := m.clientManager.GetClientByName(executionConfig.Name)
	if state == nil || state.ExecutionConfig == nil || state.ExecutionConfig.ID != executionConfig.ID {
		return false, false
	}
	if serves != nil && !serves(state) {
		return false, false
	}
	conn, release, err := m.clientManager.AcquireClientConn(ctx, state)
	if err != nil {
		m.logger.Debug("%s Auth-failure retry could not acquire the reconnected client for %s: %v", MCPLogPrefix, label, err)
		return false, false
	}
	defer release()

	retryCtx, cancel := context.WithTimeout(ctx, toolExecutionTimeout)
	defer cancel()

	retryWait := schemas.BeginUpstreamWait(ctx)
	retryErr := retry(retryCtx, conn)
	retryWait.End()
	if retryErr != nil {
		m.logger.Debug("%s Auth-failure retry after reconnect also failed for %s: %v", MCPLogPrefix, label, retryErr)
		return false, deadlinePassed(ctx)
	}

	m.logger.Debug("%s Auth-failure retry after reconnect succeeded for %s", MCPLogPrefix, label)
	return true, false
}

// triggerBackgroundReconnect forces a credential refresh and reconnects a
// shared-connection MCP client in the background, mirroring the health
// monitor's own background-reconnect pattern (ClientHealthMonitor.
// attemptReconnect). Used when a live tool call hits a clean upstream auth
// rejection: this repairs the connection immediately instead of waiting on
// the health monitor's independent ping-failure cycle to eventually notice.
//
// Runs on a fresh background context — the caller's request context ends as
// soon as attemptCallFailureRecovery returns the original failure to the
// tool call's caller.
//
// The returned channel (buffered, never blocks the goroutine) receives the
// ReconnectClient outcome exactly once, letting the caller wait a bounded
// budget for the connection to heal. nil is returned only for a nil config.
func (m *ToolsManager) triggerBackgroundReconnect(config *schemas.MCPClientConfig) <-chan error {
	if config == nil {
		return nil
	}
	clientID := config.ID
	clientName := config.Name

	result := make(chan error, 1)
	go func() {
		refreshCtx, cancel := context.WithTimeout(context.Background(), MCPClientConnectionEstablishTimeout)
		bgCtx := schemas.NewBifrostContext(refreshCtx, schemas.NoDeadline)
		if err := m.credStore.ForceRefresh(bgCtx, config); err != nil {
			// Not fatal — connectToMCPClient's own credential resolution
			// (invoked by ReconnectClient below) applies the same
			// needs_reauth classification on a permanent failure regardless
			// of whether this forced refresh ran first.
			m.logger.Debug("%s Background forced refresh ahead of reconnect failed for %s (reconnect will still run): %v", MCPLogPrefix, clientName, err)
		}
		cancel()

		reconnectErr := m.clientManager.ReconnectClient(clientID)
		if reconnectErr != nil {
			m.logger.Debug("%s Background reconnect triggered by an upstream auth rejection did not complete for %s: %v", MCPLogPrefix, clientName, reconnectErr)
		} else {
			m.logger.Info("%s Background reconnect triggered by an upstream auth rejection succeeded for %s", MCPLogPrefix, clientName)
		}
		result <- reconnectErr
	}()
	return result
}

// ExecuteAgentForChatRequest executes agent mode for a chat request, handling
// iterative tool calls up to the configured maximum depth. Tool executions inside
// the agent loop are dispatched through the executeTool callback the caller provides
// (typically MCPManager.executeToolForAgent, which routes through the plugin gate).
func (m *ToolsManager) ExecuteAgentForChatRequest(
	ctx *schemas.BifrostContext,
	req *schemas.BifrostChatRequest,
	resp *schemas.BifrostChatResponse,
	makeReq func(ctx *schemas.BifrostContext, req *schemas.BifrostChatRequest) (*schemas.BifrostChatResponse, *schemas.BifrostError),
	executeTool MCPToolExecutor,
) (*schemas.BifrostChatResponse, *schemas.BifrostError) {
	if executeTool == nil {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error:          &schemas.ErrorField{Message: "executeTool is required for agent mode"},
		}
	}
	return m.agentModeExecutor.ExecuteAgentForChatRequest(
		ctx,
		int(m.maxAgentDepth.Load()),
		req,
		resp,
		makeReq,
		m.fetchNewRequestIDFunc,
		executeTool,
		m.clientManager,
	)
}

// ExecuteAgentForResponsesRequest mirrors ExecuteAgentForChatRequest for the Responses API.
func (m *ToolsManager) ExecuteAgentForResponsesRequest(
	ctx *schemas.BifrostContext,
	req *schemas.BifrostResponsesRequest,
	resp *schemas.BifrostResponsesResponse,
	makeReq func(ctx *schemas.BifrostContext, req *schemas.BifrostResponsesRequest) (*schemas.BifrostResponsesResponse, *schemas.BifrostError),
	executeTool MCPToolExecutor,
) (*schemas.BifrostResponsesResponse, *schemas.BifrostError) {
	if executeTool == nil {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error:          &schemas.ErrorField{Message: "executeTool is required for agent mode"},
		}
	}
	return m.agentModeExecutor.ExecuteAgentForResponsesRequest(
		ctx,
		int(m.maxAgentDepth.Load()),
		req,
		resp,
		makeReq,
		m.fetchNewRequestIDFunc,
		executeTool,
		m.clientManager,
	)
}

// UpdateCodeModeLimits replaces the per-execution code mode limits; nil keeps them.
func (m *ToolsManager) UpdateCodeModeLimits(limits *schemas.MCPCodeModeLimits) {
	if m.codeMode != nil && limits != nil {
		m.codeMode.UpdateConfig(&CodeModeConfig{Limits: limits})
	}
}

// UpdateConfig updates tool manager configuration atomically.
// This method is safe to call concurrently from multiple goroutines.
func (m *ToolsManager) UpdateConfig(config *schemas.MCPToolManagerConfig) {
	if config == nil {
		return
	}
	if config.ToolExecutionTimeout > 0 {
		m.toolExecutionTimeout.Store(time.Duration(config.ToolExecutionTimeout))
	}
	if config.MaxAgentDepth > 0 {
		m.maxAgentDepth.Store(int32(config.MaxAgentDepth))
	}

	// Update CodeMode configuration — propagate whenever any field is set
	if m.codeMode != nil && (config.CodeModeBindingLevel != "" || config.ToolExecutionTimeout > 0 || config.CodeModeLimits != nil) {
		m.codeMode.UpdateConfig(&CodeModeConfig{
			BindingLevel:         config.CodeModeBindingLevel,
			ToolExecutionTimeout: time.Duration(config.ToolExecutionTimeout),
			Limits:               config.CodeModeLimits,
		})
	}

	m.disableAutoToolInject.Store(config.DisableAutoToolInject)
	m.maxInstructionsPerClient.Store(int64(config.MaxInstructionsPerClient))
	m.maxInstructionsTotal.Store(int64(config.MaxInstructionsTotal))

	m.logger.Info("%s tool manager configuration updated with tool execution timeout: %v, max agent depth: %d, and code mode binding level: %s", MCPLogPrefix, config.ToolExecutionTimeout.D(), config.MaxAgentDepth, config.CodeModeBindingLevel)
}

// instructionCaps reports the configured byte bounds; zero fields fall back to the defaults.
func (m *ToolsManager) instructionCaps() InstructionCaps {
	return InstructionCaps{
		PerClient: int(m.maxInstructionsPerClient.Load()),
		Total:     int(m.maxInstructionsTotal.Load()),
	}
}

// GetCodeModeBindingLevel returns the current code mode binding level.
// This method is safe to call concurrently from multiple goroutines.
func (m *ToolsManager) GetCodeModeBindingLevel() schemas.CodeModeBindingLevel {
	if m.codeMode != nil {
		return m.codeMode.GetBindingLevel()
	}
	return schemas.CodeModeBindingLevelServer
}
