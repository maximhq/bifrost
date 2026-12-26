package mcp

import (
	"fmt"
	"strings"
	"sync"

	"github.com/mark3labs/mcp-go/client"
	"github.com/maximhq/bifrost/core/internal/mcpvouch"
	"github.com/maximhq/bifrost/core/schemas"
)

// ============================================================================
// MCP REQUEST POOL
// ============================================================================
//
// Pool for BifrostMCPRequest objects. Owned by the mcp package because these
// requests are only used inside this package — the Bifrost public API just
// delegates to MCPManager's Execute* methods.

var mcpRequestPool = sync.Pool{
	New: func() any {
		return &schemas.BifrostMCPRequest{}
	},
}

// resetMCPRequest zeroes a BifrostMCPRequest for reuse. Must be kept in sync with
// the fields defined on the request struct.
func resetMCPRequest(req *schemas.BifrostMCPRequest) {
	req.RequestType = ""
	req.ClientName = ""
	req.BifrostMCPPingRequest = nil
	req.BifrostMCPListToolsRequest = nil
	req.BifrostMCPExecuteToolRequest = nil
	req.ChatAssistantMessageToolCall = nil
	req.ResponsesToolMessage = nil
}

func getMCPRequest() *schemas.BifrostMCPRequest {
	return mcpRequestPool.Get().(*schemas.BifrostMCPRequest)
}

func releaseMCPRequest(req *schemas.BifrostMCPRequest) {
	resetMCPRequest(req)
	mcpRequestPool.Put(req)
}

// ============================================================================
// EXECUTE-TOOL GATE (matches the pattern of connect/ping/list_tools gates)
// ============================================================================

// executeToolWithHooks runs an MCP tool call through the plugin gate. It is the
// execute-tool counterpart to the connect/ping/list_tools gates. Mirrors the
// short-circuit + PostHook semantics of all other gates by delegating to
// runWithPluginPipeline, then adds two execute-specific touches on the returned BifrostError:
//
//   - stamps ExtraFields.RequestType from the caller-provided RequestType
//   - preserves MCPUserOAuthRequiredError so agent-mode detection still works
//
// requestType is the bifrost-side RequestType (ChatCompletionRequest / ResponsesRequest)
// that error metadata should carry — it isn't the same as request.RequestType.
func (m *MCPManager) executeToolWithHooks(
	ctx *schemas.BifrostContext,
	request *schemas.BifrostMCPRequest,
	requestType schemas.RequestType,
) (*schemas.BifrostMCPResponse, *schemas.BifrostError) {
	if request == nil {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error:          &schemas.ErrorField{Message: "request cannot be nil"},
			ExtraFields:    schemas.BifrostErrorExtraFields{RequestType: requestType},
		}
	}

	// Populate top-level ClientName from the prefixed tool name so the gate can
	// attribute short-circuit responses without depending on prefix parsing.
	if request.ClientName == "" {
		request.ClientName = ToolClientName(request.GetToolName())
	}

	// A call named like a client's connect tool is marked on a context of its own
	// before the gate, so a policy plugin can authorize a connect by the caller's
	// access to the client (see mcpvouch) and the mark covers this call only.
	// Whether it is Bifrost's connect or an upstream tool of that name in the
	// caller's discovery is settled once the caller is known: a direct tool
	// execution names its caller only when a policy plugin resolves its
	// credential, after this point.
	// A call already vouched for as injected runs a tool from the caller's own
	// discovery, so it is never Bifrost's connect and keeps its mark.
	var connectState *schemas.MCPClientState
	if toolName := request.GetToolName(); strings.HasSuffix(toolName, connectToolSuffix) {
		if state := m.connectCandidate(toolName); state != nil && mcpvouch.Kind(ctx, state.ExecutionConfig.Name, toolName) != schemas.MCPToolCallKindInjected {
			connectState = state
			ctx = schemas.NewBifrostContext(ctx, schemas.NoDeadline)
			mcpvouch.SetConnect(ctx, connectState.ExecutionConfig.Name, toolName, func(callCtx *schemas.BifrostContext) (bool, bool) {
				return m.ConnectToolClient(callCtx, toolName) != nil, connectCaller(callCtx)
			})
		}
	}

	resp, bErr := m.RunWithPluginPipeline(ctx, request, func(preReq *schemas.BifrostMCPRequest) (*schemas.BifrostMCPResponse, error) {
		// A plugin may have retargeted the request; connect runs only for the
		// tool it was decided on, and only as the plugins were told it would.
		if connectState != nil && preReq.GetToolName() == ConnectToolName(connectState.ExecutionConfig.Name) &&
			mcpvouch.Kind(ctx, connectState.ExecutionConfig.Name, preReq.GetToolName()) == schemas.MCPToolCallKindConnect {
			return m.runConnect(ctx, preReq, connectState)
		}
		// Resolve and acquire after PreMCPHook so policy plugins can reject denied
		// MCP clients before any auth or transport work.
		state, conn, resolvedTool, release, prepErr := m.prepareToolExecution(ctx, preReq)
		if prepErr != nil {
			return nil, prepErr
		}
		defer release()

		// state == nil signals a code-mode tool: pass nil conn/config and
		// ToolsManager.ExecuteTool routes directly to CodeMode.
		var executionConfig *schemas.MCPClientConfig
		var resolvedToolPtr *schemas.ChatTool
		if state != nil {
			executionConfig = state.ExecutionConfig
			resolvedToolPtr = &resolvedTool
		}

		result, opErr := m.toolsManager.executeToolWithResolved(ctx, preReq, conn, executionConfig, resolvedToolPtr)
		if opErr != nil {
			return nil, opErr
		}
		if result == nil {
			return nil, fmt.Errorf("tool execution returned nil result")
		}
		return result, nil
	})

	if bErr != nil {
		bErr.ExtraFields.RequestType = requestType
		return nil, bErr
	}
	return resp, nil
}

// prepareToolExecution resolves the tool to its owning MCP client and
// acquires a connection. Returns (state, conn, resolvedTool, release, err):
//   - For regular MCP tools: state non-nil, conn is the live transport, resolvedTool
//     is the resolved schema/metadata copy from discovery, release must be called by
//     the caller (defer).
//   - For code-mode tools: state nil, conn nil, zero ChatTool value, release is a no-op.
//     The caller forwards nil conn/config to ToolsManager.ExecuteTool which
//     dispatches via the CodeMode implementation.
//
// Errors here mean the call should NOT run — neither the envelope plugin
// gate nor the wire op. Typed errors (e.g. *MCPUserOAuthRequiredError)
// propagate so the caller can stamp BifrostError.ExtraFields.
func (m *MCPManager) prepareToolExecution(ctx *schemas.BifrostContext, request *schemas.BifrostMCPRequest) (*schemas.MCPClientState, *client.Client, schemas.ChatTool, func(), error) {
	toolName := request.GetToolName()
	if toolName == "" {
		return nil, nil, schemas.ChatTool{}, nil, fmt.Errorf("tool call missing function name")
	}

	// Code-mode tools have no upstream client — skip client lookup. A narrowed request is refused
	// them unless it can reach a code-mode client, the rule that lists them.
	codeMode := m.toolsManager.GetCodeMode()
	if codeMode != nil && codeMode.IsCodeModeTool(toolName) {
		if requestNarrowed(ctx) && !m.codeModeClientReachable(ctx) {
			return nil, nil, schemas.ChatTool{}, nil, fmt.Errorf("tool '%s' is not permitted (no code mode client available to this request)", toolName)
		}
		return nil, nil, schemas.ChatTool{}, func() {}, nil
	}

	state, discovery := m.GetClientForTool(ctx, toolName)
	if state == nil {
		return nil, nil, schemas.ChatTool{}, nil, fmt.Errorf("tool '%s' is not available or not permitted", toolName)
	}
	clientName := state.ExecutionConfig.Name
	if err := checkToolExecutionPermitted(ctx, state, m.withheld(state.ExecutionConfig.ID), toolName, m.logger); err != nil {
		return nil, nil, schemas.ChatTool{}, nil, err
	}
	resolvedTool := discovery.GetTools()[toolName]
	toolMeta := resolvedTool.MCP
	// Marked before the app-only refusal, so a refused call's log says why.
	if toolMeta != nil {
		if toolMeta.UIResourceURI != "" {
			ctx.SetValue(schemas.BifrostContextKeyMCPToolUIResourceURI, toolMeta.UIResourceURI)
		}
		if !toolMeta.ModelVisible() {
			ctx.SetValue(schemas.BifrostContextKeyMCPToolAppOnly, true)
		}
	}
	if !AppToolsAllowed(ctx) && !toolMeta.ModelVisible() {
		return nil, nil, schemas.ChatTool{}, nil, fmt.Errorf("tool '%s' is not permitted (it is only callable from an MCP App)", toolName)
	}
	// NeedsReauth is the one hard gate left besides Disabled: the credential
	// is confirmed permanently dead (see connectToMCPClient's typed
	// ErrOAuth2TokenExpired classification), so there's no point attempting
	// a call that's guaranteed to fail — only an explicit reauthorize clears
	// this, never a later successful call. Say so explicitly rather than
	// falling through to AcquireClientConn's generic "no active connection",
	// which wouldn't tell the caller this needs an admin to act. Checked
	// only after the authorization filters above: a caller not permitted to
	// see this client/tool in the first place must get the same generic
	// "not permitted" error regardless of NeedsReauth — surfacing client
	// name and reauth state to an unauthorized caller would leak
	// existence/state information the filters exist to hide.
	//
	// Unstable is deliberately NOT gated here. It's Bifrost's own periodic
	// connection-check state (see the connection checker), purely
	// informational — reflects only Bifrost's own heartbeat/list_tools
	// checks to the server, never the outcome of a real tool call, in either
	// direction. A client marked Unstable still keeps its last-known ToolMap
	// (see failConnectAttempt) and still gets tool calls attempted normally;
	// it self-heals to Healthy on the checker's next successful pass.
	if state.State == schemas.MCPConnectionStateNeedsReauth {
		return nil, nil, schemas.ChatTool{}, nil, fmt.Errorf("tool '%s' is unavailable: client %s needs re-authorization (its admin credential expired or was revoked)", toolName, clientName)
	}
	conn, release, err := m.AcquireClientConn(ctx, state)
	if err != nil {
		return nil, nil, schemas.ChatTool{}, nil, err
	}
	return state, conn, resolvedTool, release, nil
}

// requestNarrowed reports whether the request carries an include list (virtual key, slug or
// include headers). An unnarrowed request may use every tool, code mode included.
func requestNarrowed(ctx *schemas.BifrostContext) bool {
	return ctx.Value(schemas.MCPContextKeyIncludeClients) != nil || ctx.Value(schemas.MCPContextKeyIncludeTools) != nil
}

// codeModeClientReachable reports whether the request can see a code-mode client, the rule
// GetAvailableTools uses to list the code-mode tools.
//
// The live tool snapshot is authoritative while it names any client: a request whose filters
// hide every tool is refused even though a code-mode client is configured. Discovery is
// replaced as a whole on a refresh (see writeBackDiscovery), so a re-list whose result is
// momentarily empty drops every client from the snapshot and would close the code-mode
// meta-tools for a request whose client, grant and filters did not change. Only in that
// empty-snapshot window fall back to the client configuration and the request filters.
func (m *MCPManager) codeModeClientReachable(ctx *schemas.BifrostContext) bool {
	perClient := m.GetToolPerClient(ctx)
	for clientName := range perClient {
		if client := m.GetClientByName(clientName); client != nil && client.ExecutionConfig.CodeModeFor(ctx) {
			return true
		}
	}
	if len(perClient) > 0 {
		return false
	}
	return m.configuredCodeModeClientReachable(ctx)
}

// configuredCodeModeClientReachable is the empty-discovery fallback of
// codeModeClientReachable. It applies the lifecycle, client allow-list, client tool
// allow-list and request tool narrowing rules resolveCallerDiscovery applies, reading the
// client's configured allow-list in place of discovered tool names. An empty include list
// and a list naming only other clients still refuse the request.
func (m *MCPManager) configuredCodeModeClientReachable(ctx *schemas.BifrostContext) bool {
	var includeClients []string
	if existing, ok := ctx.Value(schemas.MCPContextKeyIncludeClients).([]string); ok && existing != nil {
		includeClients = existing
	}
	includeTools := ctx.Value(schemas.MCPContextKeyIncludeTools)

	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, client := range m.clientMap {
		config := client.ExecutionConfig
		if config == nil || !config.CodeModeFor(ctx) {
			continue
		}
		if withheldFromCallers(client.State, config) {
			continue
		}
		if !shouldIncludeClient(config.Name, includeClients, m.logger) {
			continue
		}
		// nil or empty ToolsToExecute lets the client serve no tool, so no tool of it
		// can be called through code mode.
		if config.ToolsToExecute == nil || config.ToolsToExecute.IsEmpty() {
			continue
		}
		if !requestAdmitsClientTools(includeTools, config.Name) {
			continue
		}
		return true
	}
	return false
}

// requestAdmitsClientTools mirrors shouldSkipToolForRequest without a discovered tool name.
// A missing include list admits every client, an empty one refuses every client, and a
// list admits a client when it holds the "<client>-*" wildcard or any tool prefixed with
// "<client>-". A value of another type is ignored, as it is in shouldSkipToolForRequest.
func requestAdmitsClientTools(includeTools any, clientName string) bool {
	list, ok := includeTools.([]string)
	if !ok {
		return true
	}
	if len(list) == 0 {
		return false
	}
	prefix := clientName + "-"
	for _, toolName := range list {
		if strings.HasPrefix(toolName, prefix) {
			return true
		}
	}
	return false
}

// checkToolExecutionPermitted enforces the same filters that GetToolPerClient applies
// for tool discovery, in the same order. Without these a caller could invoke a tool by
// name that was deliberately hidden from the tool list.
//
//  1. Client lifecycle: a disabled client is not usable, and neither is one
//     withheld from callers while it awaits its admin verification (withheld,
//     see withheldFromCallers).
//  2. Client allow-list — request-context MCPContextKeyIncludeClients.
//  3. Tool allow-list   — client-level ToolsToExecute (most restrictive).
//  4. Tool narrowing    — request-context MCPContextKeyIncludeTools.
//
// The app-only rule is enforced in prepareToolExecution.
//
// A provider-injected tool (core's mcpvouch mark names it) skips 2-4.
// The operator chose it in the provider config, and the caller never saw it in the
// request, so neither the client's allow-list nor the caller's include lists apply.
// The marker names one client and one exact prefixed tool, and both must match, so it
// never authorizes a sibling or another client's tool.
func checkToolExecutionPermitted(ctx *schemas.BifrostContext, state *schemas.MCPClientState, withheld bool, toolName string, logger schemas.Logger) error {
	clientName := state.ExecutionConfig.Name
	if state.State == schemas.MCPConnectionStateDisabled {
		return fmt.Errorf("tool '%s' is not permitted (client %s is disabled)", toolName, clientName)
	}
	if withheld {
		return fmt.Errorf("tool '%s' is not permitted (client %s awaits admin verification)", toolName, clientName)
	}
	if mcpvouch.Kind(ctx, clientName, toolName) == schemas.MCPToolCallKindInjected {
		return nil
	}
	var includeClients []string
	if v, ok := ctx.Value(schemas.MCPContextKeyIncludeClients).([]string); ok {
		includeClients = v
	}
	if !shouldIncludeClient(clientName, includeClients, logger) {
		return fmt.Errorf("tool '%s' is not permitted (client %s is not in request-context include list)", toolName, clientName)
	}
	if shouldSkipToolForConfig(toolName, state.ExecutionConfig) {
		return fmt.Errorf("tool '%s' is not permitted (not in client's ToolsToExecute allow-list)", toolName)
	}
	if shouldSkipToolForRequest(ctx, clientName, toolName) {
		return fmt.Errorf("tool '%s' is not permitted (filtered by request context)", toolName)
	}
	return nil
}

// executeToolForAgent is the agent-mode-facing helper. The agent loop expects a
// plain (response, error) signature and doesn't need rich BifrostError fields,
// so we collapse them. MCPUserOAuthRequiredError is returned directly when present
// so agent mode can detect it via errors.As.
func (m *MCPManager) executeToolForAgent(ctx *schemas.BifrostContext, request *schemas.BifrostMCPRequest) (*schemas.BifrostMCPResponse, error) {
	if ctx == nil {
		return nil, fmt.Errorf("context cannot be nil")
	}
	if request == nil {
		return nil, fmt.Errorf("request cannot be nil")
	}

	// Derive bifrost RequestType from the MCP request type (only execute-tool variants
	// are valid in the agent loop).
	var requestType schemas.RequestType
	switch request.RequestType {
	case schemas.MCPRequestTypeChatToolCall:
		requestType = schemas.ChatCompletionRequest
	case schemas.MCPRequestTypeResponsesToolCall:
		requestType = schemas.ResponsesRequest
	default:
		return nil, fmt.Errorf("unsupported MCP request type for agent: %s", request.RequestType)
	}

	resp, bErr := m.executeToolWithHooks(ctx, request, requestType)
	if bErr != nil {
		// Surface the typed OAuth error so agent mode can react to it.
		if bErr.ExtraFields.MCPAuthRequired != nil {
			return nil, bErr.ExtraFields.MCPAuthRequired
		}
		return nil, fmt.Errorf("tool execution failed: %s", bErr.GetErrorString())
	}
	return resp, nil
}

// ============================================================================
// PUBLIC EXECUTE-TOOL ENTRY POINTS
// ============================================================================

// ExecuteChatTool executes an MCP tool call and returns the result as a chat message.
// This is the canonical entry point for manual MCP tool execution in Chat format.
// Bifrost.ExecuteChatMCPTool delegates here.
func (m *MCPManager) ExecuteChatTool(ctx *schemas.BifrostContext, toolCall *schemas.ChatAssistantMessageToolCall) (*schemas.ChatMessage, *schemas.BifrostError) {
	if toolCall == nil {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error:          &schemas.ErrorField{Message: "toolCall cannot be nil"},
			ExtraFields:    schemas.BifrostErrorExtraFields{RequestType: schemas.ChatCompletionRequest},
		}
	}

	mcpRequest := getMCPRequest()
	mcpRequest.RequestType = schemas.MCPRequestTypeChatToolCall
	mcpRequest.ChatAssistantMessageToolCall = toolCall
	defer releaseMCPRequest(mcpRequest)

	result, bErr := m.executeToolWithHooks(ctx, mcpRequest, schemas.ChatCompletionRequest)
	if bErr != nil {
		return nil, bErr
	}
	if result == nil || result.ChatMessage == nil {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error:          &schemas.ErrorField{Message: "MCP tool execution returned nil chat message"},
			ExtraFields:    schemas.BifrostErrorExtraFields{RequestType: schemas.ChatCompletionRequest},
		}
	}
	return result.ChatMessage, nil
}

// ExecuteResponsesTool executes an MCP tool call and returns the result as a responses
// message. Bifrost.ExecuteResponsesMCPTool delegates here.
func (m *MCPManager) ExecuteResponsesTool(ctx *schemas.BifrostContext, toolCall *schemas.ResponsesToolMessage) (*schemas.ResponsesMessage, *schemas.BifrostError) {
	if toolCall == nil {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error:          &schemas.ErrorField{Message: "toolCall cannot be nil"},
			ExtraFields:    schemas.BifrostErrorExtraFields{RequestType: schemas.ResponsesRequest},
		}
	}

	mcpRequest := getMCPRequest()
	mcpRequest.RequestType = schemas.MCPRequestTypeResponsesToolCall
	mcpRequest.ResponsesToolMessage = toolCall
	defer releaseMCPRequest(mcpRequest)

	result, bErr := m.executeToolWithHooks(ctx, mcpRequest, schemas.ResponsesRequest)
	if bErr != nil {
		return nil, bErr
	}
	if result == nil || result.ResponsesMessage == nil {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error:          &schemas.ErrorField{Message: "MCP tool execution returned nil responses message"},
			ExtraFields:    schemas.BifrostErrorExtraFields{RequestType: schemas.ResponsesRequest},
		}
	}
	return result.ResponsesMessage, nil
}
