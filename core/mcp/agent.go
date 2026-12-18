package mcp

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"

	"github.com/bytedance/sonic"
	"github.com/google/uuid"
	"github.com/maximhq/bifrost/core/schemas"
)

type AgentModeExecutor struct {
	logger   schemas.Logger
	codeMode func() CodeMode // the tool manager's code mode, nil when none is set
}

// codeModeLanguage returns the language of the record the request on ctx pinned, pinning the current one first,
// so a turn's extraction, binding decision and unattended runs read one record (Starlark for a CodeMode with none).
func (a *AgentModeExecutor) codeModeLanguage(ctx *schemas.BifrostContext) schemas.CodeModeLanguage {
	if a.codeMode != nil {
		if holder, ok := a.codeMode().(CodeModeConfigHolder); ok {
			if record := pinCodeModeConfig(ctx, holder.CodeModeConfig); record != nil {
				return record.Language
			}
		}
	}
	if pinned := PinnedCodeModeConfig(ctx); pinned != nil {
		return pinned.Language
	}
	return schemas.CodeModeLanguageStarlark
}

// CodeModeBindings returns the code mode bindings of toolsPerClient: server name -> raw tool names of
// every code mode server the caller on ctx sees, nil when it sees none. An unattended JavaScript run
// binds the snapshot its approval read, and each call is still held to tools_to_auto_execute and the
// request's tool filter when it is made; any other run binds the caller's tools at its start.
func CodeModeBindings(ctx *schemas.BifrostContext, clientManager ClientManager, toolsPerClient map[string][]schemas.ChatTool) map[string][]string {
	var bindings map[string][]string // made on the first bound server, so a caller with none costs nothing
	for clientName, tools := range toolsPerClient {
		client := clientManager.GetClientByName(clientName)
		if client == nil || client.ExecutionConfig == nil || !client.ExecutionConfig.CodeModeFor(ctx) {
			continue
		}
		names := make([]string, 0, len(tools))
		for _, tool := range tools {
			if tool.Function != nil && tool.Function.Name != "" {
				names = append(names, tool.Function.Name)
			}
		}
		if len(names) > 0 {
			if bindings == nil {
				bindings = make(map[string][]string, len(toolsPerClient))
			}
			bindings[clientName] = names
		}
	}
	return bindings
}

// codeModeCallExample returns how the code mode on ctx writes a call to a server's tool, nil
// for the Starlark default (see codeModeCallHint).
func (a *AgentModeExecutor) codeModeCallExample(ctx context.Context) func(server, tool string) string {
	if a.codeMode == nil {
		return nil
	}
	exampler, ok := a.codeMode().(CodeModeCallExampler)
	if !ok {
		return nil
	}
	return func(server, tool string) string { return exampler.CallExample(ctx, server, tool) }
}

// ExecuteAgentForChatRequest handles the agent mode execution loop for Chat API.
// It orchestrates iterative tool execution up to the maximum depth, handling
// auto-executable and non-auto-executable tools appropriately.
//
// Parameters:
//   - ctx: Context for agent execution
//   - maxAgentDepth: Maximum number of agent iterations allowed
//   - originalReq: The original chat request
//   - initialResponse: The initial chat response containing tool calls
//   - makeReq: Function to make subsequent chat requests during agent execution
//   - fetchNewRequestIDFunc: Optional function to generate unique request IDs for each iteration
//   - executeToolFunc: Function to execute individual tool calls using unified MCP request/response
//   - clientManager: Client manager for accessing MCP clients and tools
//
// Returns:
//   - *schemas.BifrostChatResponse: The final response after agent execution
//   - *schemas.BifrostError: Any error that occurred during agent execution
func (a *AgentModeExecutor) ExecuteAgentForChatRequest(
	ctx *schemas.BifrostContext,
	maxAgentDepth int,
	originalReq *schemas.BifrostChatRequest,
	initialResponse *schemas.BifrostChatResponse,
	makeReq func(ctx *schemas.BifrostContext, req *schemas.BifrostChatRequest) (*schemas.BifrostChatResponse, *schemas.BifrostError),
	fetchNewRequestIDFunc func(ctx *schemas.BifrostContext) string,
	executeToolFunc MCPToolExecutor,
	clientManager ClientManager,
) (*schemas.BifrostChatResponse, *schemas.BifrostError) {
	// Create adapter for Chat API
	adapter := &chatAPIAdapter{
		originalReq:     originalReq,
		initialResponse: initialResponse,
		makeReq:         makeReq,
	}

	result, err := a.executeAgent(ctx, maxAgentDepth, adapter, fetchNewRequestIDFunc, executeToolFunc, clientManager)
	if err != nil {
		return nil, err
	}

	chatResponse, ok := result.(*schemas.BifrostChatResponse)
	// Should never happen, but just in case
	if !ok {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "Failed to convert result to schemas.BifrostChatResponse",
			},
		}
	}

	return chatResponse, nil
}

// ExecuteAgentForResponsesRequest handles the agent mode execution loop for Responses API.
// It orchestrates iterative tool execution up to the maximum depth, handling
// auto-executable and non-auto-executable tools appropriately.
//
// Parameters:
//   - ctx: Context for agent execution
//   - maxAgentDepth: Maximum number of agent iterations allowed
//   - originalReq: The original responses request
//   - initialResponse: The initial responses response containing tool calls
//   - makeReq: Function to make subsequent responses requests during agent execution
//   - fetchNewRequestIDFunc: Optional function to generate unique request IDs for each iteration
//   - executeToolFunc: Function to execute individual tool calls using unified MCP request/response
//   - clientManager: Client manager for accessing MCP clients and tools
//
// Returns:
//   - *schemas.BifrostResponsesResponse: The final response after agent execution
//   - *schemas.BifrostError: Any error that occurred during agent execution
func (a *AgentModeExecutor) ExecuteAgentForResponsesRequest(
	ctx *schemas.BifrostContext,
	maxAgentDepth int,
	originalReq *schemas.BifrostResponsesRequest,
	initialResponse *schemas.BifrostResponsesResponse,
	makeReq func(ctx *schemas.BifrostContext, req *schemas.BifrostResponsesRequest) (*schemas.BifrostResponsesResponse, *schemas.BifrostError),
	fetchNewRequestIDFunc func(ctx *schemas.BifrostContext) string,
	executeToolFunc MCPToolExecutor,
	clientManager ClientManager,
) (*schemas.BifrostResponsesResponse, *schemas.BifrostError) {
	// Create adapter for Responses API
	adapter := &responsesAPIAdapter{
		originalReq:     originalReq,
		initialResponse: initialResponse,
		makeReq:         makeReq,
	}

	result, err := a.executeAgent(ctx, maxAgentDepth, adapter, fetchNewRequestIDFunc, executeToolFunc, clientManager)
	if err != nil {
		return nil, err
	}

	responsesResponse, ok := result.(*schemas.BifrostResponsesResponse)
	// Should never happen, but just in case
	if !ok {
		return nil, &schemas.BifrostError{
			IsBifrostError: false,
			Error: &schemas.ErrorField{
				Message: "Failed to convert result to schemas.BifrostResponsesResponse",
			},
		}
	}

	return responsesResponse, nil
}

// executeAgent handles the generic agent mode execution loop using an API adapter pattern.
// It iteratively executes tools, separates auto-executable from non-auto-executable tools,
// executes auto-executable tools in parallel, and continues the loop until no more tool
// calls are present or the maximum depth is reached.
//
// Parameters:
//   - ctx: Context for agent execution (may be modified to add request IDs)
//   - maxAgentDepth: Maximum number of agent iterations allowed
//   - adapter: API adapter that abstracts differences between Chat and Responses APIs
//   - fetchNewRequestIDFunc: Optional function to generate unique request IDs for each iteration
//   - executeToolFunc: Function to execute individual tool calls using unified MCP request/response
//   - clientManager: Client manager for accessing MCP clients and tools
//
// Returns:
//   - interface{}: The final response after agent execution (type depends on adapter)
//   - *schemas.BifrostError: Any error that occurred during agent execution
func (a *AgentModeExecutor) executeAgent(
	ctx *schemas.BifrostContext,
	maxAgentDepth int,
	adapter agentAPIAdapter,
	fetchNewRequestIDFunc func(ctx *schemas.BifrostContext) string,
	executeToolFunc MCPToolExecutor,
	clientManager ClientManager,
) (interface{}, *schemas.BifrostError) {
	// Get initial response from adapter
	currentResponse := adapter.getInitialResponse()

	// Create conversation history starting with original messages
	conversationHistory := adapter.getConversationHistory()

	depth := 0

	// Track all executed tool results and tool calls across all iterations
	allExecutedToolResults := make([]*schemas.ChatMessage, 0)
	allExecutedToolCalls := make([]schemas.ChatAssistantMessageToolCall, 0)

	// Accumulate token usage across all LLM calls in the agent loop
	accumulatedUsage := adapter.extractUsage(currentResponse)

	originalRequestID, ok := ctx.Value(schemas.BifrostContextKeyRequestID).(string)
	if ok {
		ctx.SetValue(schemas.BifrostMCPAgentOriginalRequestID, originalRequestID)
	}

	// Every later turn continues the conversation turn 1 started, on the route that served
	// it: the caller's request was routed once, and re-running routing per turn would
	// re-stamp the requested route with the already-rewritten model and send turn 2 back to
	// a primary that turn 1 fell back from. Core reads this to pin continuation turns.
	servedRoute := adapter.routingInfo(currentResponse)
	ctx.SetValue(schemas.BifrostContextKeyMCPAgentServedRoute, &servedRoute)
	defer ctx.ClearValue(schemas.BifrostContextKeyMCPAgentServedRoute)

	for depth < maxAgentDepth {
		depth++
		toolCalls := adapter.extractToolCalls(currentResponse)
		if len(toolCalls) == 0 {
			break
		}

		// Separate tools into auto-executable and non-auto-executable groups
		var autoExecutableTools []schemas.ChatAssistantMessageToolCall
		var nonAutoExecutableTools []schemas.ChatAssistantMessageToolCall
		// Calls that point at code mode under a name the request never offered (a server called as a
		// tool, ListToolFiles for listToolFiles): answered with how to reach it, so the loop goes on.
		var guidedTools []schemas.ChatAssistantMessageToolCall
		var guidedResults []*schemas.ChatMessage
		var codeModeServers []codeModeServer
		codeModeServersRead := false
		// One snapshot of the caller's tools per iteration, read before the first approval, which every approved JavaScript run binds.
		var toolsSnapshot map[string][]schemas.ChatTool
		var jsBindings map[string][]string
		var pinned map[int]bool // positions in autoExecutableTools that run with jsBindings; made on first use

		for _, toolCall := range toolCalls {
			if toolCall.Function.Name == nil {
				// Skip tools without names
				nonAutoExecutableTools = append(nonAutoExecutableTools, toolCall)
				continue
			}

			toolName := *toolCall.Function.Name
			client, _ := clientManager.GetClientForTool(ctx, toolName)
			if client == nil {
				// A connect call reaches no upstream tool: it hands back a
				// sign-in link or connects, so the model gets either inline.
				if clientManager.ConnectToolClient(ctx, toolName) != nil {
					autoExecutableTools = append(autoExecutableTools, toolCall)
					continue
				}
				// Allow code mode list, read, and docs tools (all read-only operations)
				if toolName == ToolTypeListToolFiles || toolName == ToolTypeReadToolFile || toolName == ToolTypeGetToolDocs {
					autoExecutableTools = append(autoExecutableTools, toolCall)
					a.logger.Debug("Tool %s can be auto-executed", toolName)
					continue
				} else if toolName == ToolTypeExecuteToolCode {
					// Parse tool arguments
					var arguments map[string]interface{}
					if err := sonic.Unmarshal([]byte(toolCall.Function.Arguments), &arguments); err != nil {
						a.logger.Debug("%s Failed to parse tool arguments: %v", CodeModeLogPrefix, err)
						nonAutoExecutableTools = append(nonAutoExecutableTools, toolCall)
						continue
					}

					code, ok := arguments["code"].(string)
					if !ok || code == "" {
						a.logger.Debug("%s Code parameter missing or empty", CodeModeLogPrefix)
						nonAutoExecutableTools = append(nonAutoExecutableTools, toolCall)
						continue
					}

					if toolsSnapshot == nil {
						toolsSnapshot = clientManager.GetToolPerClient(WithModelToolsOnly(ctx))
					}
					// Step 1: Extract tool calls from the original source code during validation
					extractedToolCalls, err := extractToolCallsFromCode(code, a.codeModeLanguage(ctx))
					if err != nil {
						a.logger.Debug("%s Failed to parse code for tool calls: %v", CodeModeLogPrefix, err)
						nonAutoExecutableTools = append(nonAutoExecutableTools, toolCall)
						continue
					}

					a.logger.Debug("%s Extracted %d tool call(s) from code", CodeModeLogPrefix, len(extractedToolCalls))

					// Step 3: Validate all tool calls against allowedAutoExecutionTools
					canAutoExecute := true
					if len(extractedToolCalls) > 0 {
						// Bindings are built only for the servers the script calls.
						scriptServers := make(map[string]bool, len(extractedToolCalls))
						for _, extractedToolCall := range extractedToolCalls {
							scriptServers[extractedToolCall.serverName] = true
						}
						allClientNames, allowedAutoExecutionTools := buildAllowedAutoExecutionTools(ctx, clientManager, toolsSnapshot, scriptServers)
						// No empty-map short-circuit: a script whose only dotted calls are on built-ins
						// (x.append) builds no bindings, and isToolCallAllowedForCodeMode already rejects
						// a known server missing from the map.
						a.logger.Debug("%s Validating %d tool call(s) against %d allowed server(s)", CodeModeLogPrefix, len(extractedToolCalls), len(allowedAutoExecutionTools))
						for _, extractedToolCall := range extractedToolCalls {
							if !isToolCallAllowedForCodeMode(extractedToolCall.serverName, extractedToolCall.toolName, allClientNames, allowedAutoExecutionTools) {
								a.logger.Debug("%s Validation failed: tool call %s.%s not in auto-execute list", CodeModeLogPrefix, extractedToolCall.serverName, extractedToolCall.toolName)
								canAutoExecute = false
								break
							}
						}
						if canAutoExecute {
							a.logger.Debug("%s All tool calls validated successfully", CodeModeLogPrefix)
						}
					} else {
						a.logger.Debug("%s No tool calls found in code, skipping validation", CodeModeLogPrefix)
					}

					// Add to appropriate list based on validation result
					if canAutoExecute {
						if a.codeModeLanguage(ctx) == schemas.CodeModeLanguageJavaScript {
							if jsBindings == nil {
								jsBindings = CodeModeBindings(ctx, clientManager, toolsSnapshot)
							}
							if pinned == nil {
								pinned = make(map[int]bool, 1)
							}
							pinned[len(autoExecutableTools)] = true
						}
						autoExecutableTools = append(autoExecutableTools, toolCall)
						a.logger.Debug("Tool %s can be auto-executed (validation passed)", toolName)
					} else {
						nonAutoExecutableTools = append(nonAutoExecutableTools, toolCall)
						a.logger.Debug("Tool %s cannot be auto-executed (validation failed)", toolName)
					}
					continue
				}
				// A name the request never offered that points at code mode: the model misread a server
				// or a code mode tool. Tell it how to reach it rather than ending the turn on a call
				// nothing can run. A tool the caller offered under that name is still the caller's, and
				// is handed back without reading which code mode servers the caller reaches.
				if !requestOffersTool(adapter.getOriginalRequest(), toolName) {
					if !codeModeServersRead {
						codeModeServers = codeModeServersFor(ctx, clientManager)
						codeModeServersRead = true
					}
					if hint := codeModeCallHint(toolName, codeModeServers, a.codeModeCallExample(ctx)); hint != "" {
						a.logger.Debug("%s Tool %s points at code mode, answering with how to reach it", CodeModeLogPrefix, toolName)
						guidedTools = append(guidedTools, toolCall)
						guidedResults = append(guidedResults, createToolResultMessage(toolCall, "", errors.New(hint)))
						continue
					}
				}
				// Else, if client not found, treat as non-auto-executable (can be a manually passed tool)
				a.logger.Debug("Client not found for tool %s, treating as non-auto-executable", toolName)
				nonAutoExecutableTools = append(nonAutoExecutableTools, toolCall)
				continue
			}

			// Check if tool can be auto-executed
			if CanAutoExecuteTool(toolName, client.ExecutionConfig) {
				autoExecutableTools = append(autoExecutableTools, toolCall)
				a.logger.Debug("Tool %s can be auto-executed", toolName)
			} else {
				nonAutoExecutableTools = append(nonAutoExecutableTools, toolCall)
				a.logger.Debug("Tool %s cannot be auto-executed", toolName)
			}
		}

		a.logger.Debug("Auto-executable tools: %d", len(autoExecutableTools))
		a.logger.Debug("Non-auto-executable tools: %d", len(nonAutoExecutableTools))

		// Execute auto-executable tools first
		var executedToolResults []*schemas.ChatMessage
		if len(autoExecutableTools) > 0 || len(guidedTools) > 0 {
			// Add assistant message with auto-executable tool calls to conversation
			conversationHistory = adapter.addAssistantMessage(conversationHistory, currentResponse)

			// Execute all auto-executable tool calls parallelly
			wg := sync.WaitGroup{}
			wg.Add(len(autoExecutableTools))
			channelToolResults := make(chan *schemas.ChatMessage, len(autoExecutableTools))
			var authRequiredErr *schemas.MCPAuthRequiredError
			var authRequiredOnce sync.Once
			for position, toolCall := range autoExecutableTools {
				// The bindings go in as an argument, so the goroutine captures nothing that outlives the iteration.
				go func(position int, toolCall schemas.ChatAssistantMessageToolCall, pin bool, bindings map[string][]string) {
					defer wg.Done()
					// Create a derived context with a unique MCP log ID so that the logging
					// plugin can create separate log entries for each parallel tool call.
					toolCtx := schemas.NewBifrostContext(ctx, schemas.NoDeadline)
					toolCtx.SetValue(schemas.BifrostContextKeyMCPLogID, uuid.New().String())
					// No human approved this call, so Code Mode must hold every nested
					// tool invocation to tools_to_auto_execute (see AuthorizeCodeModeToolCall).
					toolCtx.SetValue(schemas.BifrostContextKeyMCPUnattendedExecution, true)
					if pin {
						// The run binds the snapshot the approval read, frozen where no plugin reaches it.
						pinCodeModeBindings(toolCtx, bindings)
					}

					// Create MCP request for this tool call
					mcpRequest := &schemas.BifrostMCPRequest{
						RequestType:                  schemas.MCPRequestTypeChatToolCall,
						ChatAssistantMessageToolCall: &toolCall,
					}

					mcpResponse, toolErr := executeToolFunc(toolCtx, mcpRequest)
					if toolErr != nil {
						// Check if this is a per-user auth-required error
						var authErr *schemas.MCPAuthRequiredError
						if errors.As(toolErr, &authErr) {
							authRequiredOnce.Do(func() {
								authRequiredErr = authErr
							})
							channelToolResults <- createToolResultMessage(toolCall, "", toolErr)
							return
						}
						a.logger.Warn("Tool execution failed: %v", toolErr)
						channelToolResults <- createToolResultMessage(toolCall, "", toolErr)
					} else if mcpResponse != nil && mcpResponse.ChatMessage != nil {
						channelToolResults <- mcpResponse.ChatMessage
					} else {
						// Fallback: empty result when mcpResponse is missing the chat message
						// (either nil mcpResponse, missing execute-tool payload, or nil ChatMessage).
						channelToolResults <- createToolResultMessage(toolCall, "", nil)
					}
				}(position, toolCall, pinned[position], jsBindings)
			}
			wg.Wait()
			close(channelToolResults)

			// If any tool required per-user OAuth, stop the agent loop and return the error
			if authRequiredErr != nil {
				statusCode := 401
				errType := "mcp_auth_required"
				return nil, &schemas.BifrostError{
					IsBifrostError: true,
					StatusCode:     &statusCode,
					Error: &schemas.ErrorField{
						Message: authRequiredErr.Message,
						Type:    &errType,
					},
					ExtraFields: schemas.BifrostErrorExtraFields{
						MCPAuthRequired: authRequiredErr,
					},
				}
			}

			// Collect tool results
			executedToolResults = make([]*schemas.ChatMessage, 0, len(autoExecutableTools)+len(guidedResults))
			for toolResult := range channelToolResults {
				executedToolResults = append(executedToolResults, toolResult)
			}
			executedToolResults = append(executedToolResults, guidedResults...)

			// Track executed tool results and calls across all iterations
			allExecutedToolResults = append(allExecutedToolResults, executedToolResults...)
			allExecutedToolCalls = append(allExecutedToolCalls, autoExecutableTools...)
			allExecutedToolCalls = append(allExecutedToolCalls, guidedTools...)

			// Add tool results to conversation history
			conversationHistory = adapter.addToolResults(conversationHistory, executedToolResults)
		}

		// If there are non-auto-executable tools, return them immediately without continuing the loop
		if len(nonAutoExecutableTools) > 0 {
			a.logger.Debug("Found %d non-auto-executable tools, returning them immediately without continuing the loop", len(nonAutoExecutableTools))
			// Return as is if its the first iteration
			if depth == 1 && len(allExecutedToolResults) == 0 {
				return currentResponse, nil
			}
			// Apply accumulated usage before building the final response
			adapter.applyUsage(currentResponse, accumulatedUsage)
			// The synthesized response replaces this turn too, so its text and reasoning are carried.
			adapter.carryForward(currentResponse, answeredToolCalls(autoExecutableTools, guidedTools))
			// Create response with all executed tool results from all iterations, and non-auto-executable tool calls
			finalResponse := adapter.createResponseWithExecutedTools(currentResponse, allExecutedToolResults, allExecutedToolCalls, nonAutoExecutableTools)
			adapter.applyCarriedContent(finalResponse)
			return finalResponse, nil
		}

		// This turn is about to be superseded by the next one; keep what it said and thought.
		adapter.carryForward(currentResponse, answeredToolCalls(autoExecutableTools, guidedTools))

		// Create new request with updated conversation history
		newReq := adapter.createNewRequest(conversationHistory)

		if fetchNewRequestIDFunc != nil {
			newID := fetchNewRequestIDFunc(ctx)
			if newID != "" {
				ctx.SetValue(schemas.BifrostContextKeyRequestID, newID)
			}
		}

		// Make new LLM request
		response, err := adapter.makeLLMCall(ctx, newReq)
		if err != nil {
			a.logger.Error("Agent mode: LLM request failed: %v", err)
			return nil, err
		}

		currentResponse = response
		accumulatedUsage = schemas.MergeBifrostLLMUsage(accumulatedUsage, adapter.extractUsage(currentResponse))
	}

	adapter.applyUsage(currentResponse, accumulatedUsage)
	// Usage covers every turn, so the content must too: earlier turns' text and reasoning
	// come first, ahead of the last turn's own.
	adapter.applyCarriedContent(currentResponse)
	return currentResponse, nil
}

// extractToolCalls extracts all tool calls from a chat response.
// It iterates through all choices in the response and collects tool calls
// from assistant messages.
//
// Parameters:
//   - response: The chat response to extract tool calls from
//
// Returns:
//   - []schemas.ChatAssistantMessageToolCall: List of extracted tool calls, or nil if none found
func extractToolCalls(response *schemas.BifrostChatResponse) []schemas.ChatAssistantMessageToolCall {
	if !hasToolCallsForChatResponse(response) {
		return nil
	}

	var toolCalls []schemas.ChatAssistantMessageToolCall
	for _, choice := range response.Choices {
		if choice.ChatNonStreamResponseChoice != nil &&
			choice.ChatNonStreamResponseChoice.Message != nil &&
			choice.ChatNonStreamResponseChoice.Message.ChatAssistantMessage != nil {
			toolCalls = append(toolCalls, choice.ChatNonStreamResponseChoice.Message.ChatAssistantMessage.ToolCalls...)
		}
	}

	return toolCalls
}

// answeredToolCalls is every call this turn has a result for: the ones executed and the ones
// answered with how to reach code mode.
func answeredToolCalls(executed, guided []schemas.ChatAssistantMessageToolCall) []schemas.ChatAssistantMessageToolCall {
	if len(guided) == 0 {
		return executed
	}
	return append(slices.Clone(executed), guided...)
}

// requestOffersTool reports whether the request declared a tool named name (the caller's own tools
// and the ones Bifrost added), for the chat and Responses requests the agent loop runs.
func requestOffersTool(request interface{}, name string) bool {
	switch req := request.(type) {
	case *schemas.BifrostChatRequest:
		if req != nil && req.Params != nil {
			for _, tool := range req.Params.Tools {
				if tool.Function != nil && tool.Function.Name == name {
					return true
				}
			}
		}
	case *schemas.BifrostResponsesRequest:
		if req != nil && req.Params != nil {
			for _, tool := range req.Params.Tools {
				if tool.Name != nil && *tool.Name == name {
					return true
				}
				// A namespace tool's functions are called by their own names.
				if tool.ResponsesToolNamespace != nil {
					for _, member := range tool.ResponsesToolNamespace.Tools {
						if member.Name != nil && *member.Name == name {
							return true
						}
					}
				}
			}
		}
	}
	return false
}

// createToolResultMessage creates a tool result message from tool execution.
// It formats the result or error into a chat message with the appropriate tool call ID.
//
// Parameters:
//   - toolCall: The original tool call that was executed
//   - result: The successful execution result (ignored if err is not nil)
//   - err: Any error that occurred during tool execution
//
// Returns:
//   - *schemas.ChatMessage: A tool message containing the execution result or error
func createToolResultMessage(toolCall schemas.ChatAssistantMessageToolCall, result string, err error) *schemas.ChatMessage {
	var content string
	if err != nil {
		content = fmt.Sprintf("Error executing tool %s: %s",
			func() string {
				if toolCall.Function.Name != nil {
					return *toolCall.Function.Name
				}
				return "unknown"
			}(), err.Error())
	} else {
		content = result
	}

	toolMsg := &schemas.ChatToolMessage{
		ToolCallID: toolCall.ID,
	}
	// The error text alone reads as an ordinary result to the model. Mark the
	// result failed so providers whose wire carries the marker (Anthropic
	// tool_result.is_error, Bedrock toolResult.status) can trigger the repair
	// behaviour they document for it.
	if err != nil {
		toolMsg.IsError = schemas.Ptr(true)
	}

	return &schemas.ChatMessage{
		Role: schemas.ChatMessageRoleTool,
		Content: &schemas.ChatMessageContent{
			ContentStr: &content,
		},
		ChatToolMessage: toolMsg,
	}
}

// buildAllowedAutoExecutionTools builds a map of client names to their auto-executable tools.
// It processes the code mode clients in servers (the servers a script calls) and lists, for
// each tool ToolsToAutoExecute allows, every identifier executeToolCode binds it under (see
// CodeModeToolNames), computed from the same model-visible tools the sandbox binds, so a
// suffixed callable name such as get_user_2 is recognized and a name bound to a tool that is
// not allowed is not. Every client's name is still listed, so a call to a server outside
// servers is never mistaken for a built-in.
//
// Parameters:
//   - ctx: Context for accessing client tools
//   - clientManager: Client manager for accessing MCP clients
//   - servers: The servers the script calls; only their bindings are built
//
// Returns:
//   - []string: List of all client names
//   - map[string][]string: Map of client names to their auto-executable tool names (as they appear in code)
func buildAllowedAutoExecutionTools(ctx *schemas.BifrostContext, clientManager ClientManager, availableToolsPerClient map[string][]schemas.ChatTool, servers map[string]bool) ([]string, map[string][]string) {
	allowedTools := make(map[string][]string)
	allClientNames := []string{}

	for clientName := range availableToolsPerClient {
		client := clientManager.GetClientByName(clientName)
		if client == nil {
			continue
		}
		allClientNames = append(allClientNames, clientName)

		// Only include code mode clients the script calls
		if !servers[clientName] || !client.ExecutionConfig.CodeModeFor(ctx) {
			continue
		}

		// Get auto-executable tools from config
		toolsToAutoExecute := client.ExecutionConfig.ToolsToAutoExecute
		if toolsToAutoExecute.IsEmpty() {
			// No auto-executable tools configured for this client
			continue
		}

		// Tool names as they appear in code
		autoExecutableTools := []string{}
		if toolsToAutoExecute.IsUnrestricted() {
			autoExecutableTools = append(autoExecutableTools, "*")
		} else {
			rawNames := make([]string, 0, len(availableToolsPerClient[clientName]))
			for _, tool := range availableToolsPerClient[clientName] {
				if tool.Function != nil && tool.Function.Name != "" {
					rawNames = append(rawNames, tool.Function.Name)
				}
			}
			_, bindings := CodeModeToolNames(clientName, rawNames)
			for identifier, rawName := range bindings {
				if toolsToAutoExecute.Contains(StripClientPrefix(rawName, clientName)) {
					autoExecutableTools = append(autoExecutableTools, identifier)
				}
			}
		}
		// Add to map if there are auto-executable tools
		if len(autoExecutableTools) > 0 {
			allowedTools[clientName] = autoExecutableTools
		}
	}

	return allClientNames, allowedTools
}
