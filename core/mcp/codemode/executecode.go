//go:build !tinygo && !wasm

package codemode

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/bytedance/sonic"
	mcpclient "github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/mcp"

	codemcp "github.com/maximhq/bifrost/core/mcp"
	"github.com/maximhq/bifrost/core/schemas"
)

// Media stays out of script values; only a bounded set rides on the gateway reply.
const (
	maxForwardedMediaBlocks = 20
	maxForwardedMediaBytes  = 20 << 20
)

// A script's nested calls run serially, so the collector needs no lock.
type mediaCollector struct {
	blocks   []mcp.Content
	bytes    int
	dropped  int
	withheld int
	// pending is the media the current nested call's placeholders named before post-hooks,
	// and pendingWithheld the media its projection could not name. They live here rather
	// than in locals the pipeline closure assigns, so callMCPTool allocates nothing extra
	// outside the gateway.
	pending         []mcp.Content
	pendingWithheld int
}

// mediaKind returns an image/audio block's kind and encoded data without boxing the block.
func mediaKind(block mcp.Content) (kind, data string) {
	switch content := block.(type) {
	case mcp.ImageContent:
		return orKind(content.MIMEType, "image"), content.Data
	case *mcp.ImageContent:
		if content != nil {
			return orKind(content.MIMEType, "image"), content.Data
		}
	case mcp.AudioContent:
		return orKind(content.MIMEType, "audio"), content.Data
	case *mcp.AudioContent:
		if content != nil {
			return orKind(content.MIMEType, "audio"), content.Data
		}
	}
	return "", ""
}

// add retains image/audio blocks within this run's count and encoded-byte bounds.
func (c *mediaCollector) add(blocks []mcp.Content) {
	if c == nil {
		return
	}
	for _, block := range blocks {
		_, data := mediaKind(block)
		if len(c.blocks) >= maxForwardedMediaBlocks || len(data) > maxForwardedMediaBytes-c.bytes {
			c.dropped++
			continue
		}
		c.blocks = append(c.blocks, block)
		c.bytes += len(data)
	}
}

// namedMedia copies the image/audio blocks a result's placeholders name.
func namedMedia(result *mcp.CallToolResult) []mcp.Content {
	if result == nil {
		return nil
	}
	var named []mcp.Content
	for _, block := range result.Content {
		if _, data := mediaKind(block); data != "" {
			named = append(named, codemcp.ContentValue(block))
		}
	}
	return named
}

// stage records, before post-hooks run, the media the script's view of a nested result
// names. Eligibility is fixed here: a post-hook cannot make media from an upstream error,
// or media the projection could not name, eligible by clearing a flag or the structured value.
func (c *mediaCollector) stage(result *mcp.CallToolResult) {
	c.pending, c.pendingWithheld = nil, 0
	if result == nil || result.IsError {
		return
	}
	named := namedMedia(result)
	if result.StructuredContent != nil {
		if _, ok := structuredMediaObject(result); !ok {
			c.pendingWithheld = len(named)
			return
		}
	}
	c.pending = named
}

// collect adds the staged media of a successful nested result, read after post-hooks, while
// the post-hook content and native result still match it. Media the script's view could not
// name is counted as withheld, so the reply can say it existed.
func (c *mediaCollector) collect(msg *schemas.ChatMessage) {
	named, withheld := c.pending, c.pendingWithheld
	c.pending, c.pendingWithheld = nil, 0
	if msg == nil || msg.ChatToolMessage == nil {
		return
	}
	result := msg.MCPResult(msg.Content)
	if result == nil || result.IsError {
		return
	}
	if withheld > 0 {
		c.withheld += withheld
		return
	}
	if result.StructuredContent != nil {
		if _, ok := structuredMediaObject(result); !ok {
			c.withheld += len(named)
			return
		}
	}
	current := namedMedia(result)
	if len(current) != len(named) {
		return
	}
	for i, block := range current {
		kind, data := mediaKind(block)
		namedKind, namedData := mediaKind(named[i])
		if kind != namedKind || data != namedData {
			return
		}
	}
	c.add(named)
}

// attachMedia snapshots the reply text so an outer rewrite withholds its media.
func attachMedia(message *schemas.ChatMessage, media []mcp.Content) {
	content := make([]mcp.Content, 0, len(media)+1)
	content = append(content, mcp.NewTextContent(*message.Content.ContentStr))
	content = append(content, media...)
	result := &mcp.CallToolResult{Content: content}
	if message.IsError != nil {
		result.IsError = *message.IsError
	}
	message.SetMCPResult(result, message.Content)
}

// attachedMediaLine keeps the attached blocks visible to text-only hooks and logs.
func attachedMediaLine(media []mcp.Content) string {
	names := make([]string, 0, len(media))
	for _, block := range media {
		kind, data := mediaKind(block)
		names = append(names, schemas.MediaPlaceholder(kind, len(data)))
	}
	return "\nAttached media: " + strings.Join(names, " ")
}

// createExecuteToolCodeTool creates the executeToolCode tool definition for code mode.
// This tool runs code in the profile's language in a sandbox with access to MCP server tools.
func (s *Host) createExecuteToolCodeTool(texts ToolTexts) schemas.ChatTool {
	executeToolCodeProps := schemas.NewOrderedMapFromPairs(
		schemas.KV("code", map[string]interface{}{
			"type":        "string",
			"description": texts.ExecuteToolCodeCode,
		}),
	)
	return schemas.ChatTool{
		Type: schemas.ChatToolTypeFunction,
		Function: &schemas.ChatToolFunction{
			Name:        codemcp.ToolTypeExecuteToolCode,
			Description: schemas.Ptr(texts.ExecuteToolCode),

			Parameters: &schemas.ToolFunctionParameters{
				Type:       "object",
				Properties: executeToolCodeProps,
				Required:   []string{"code"},
			},
		},
	}
}

// handleExecuteToolCode handles the executeToolCode tool call.
func (s *Host) handleExecuteToolCode(ctx *schemas.BifrostContext, toolCall schemas.ChatAssistantMessageToolCall) (*schemas.ChatMessage, error) {
	toolName := "unknown"
	if toolCall.Function.Name != nil {
		toolName = *toolCall.Function.Name
	}
	s.logger.Debug("%s Handling executeToolCode tool call: %s", codemcp.CodeModeLogPrefix, toolName)

	// Parse tool arguments
	var arguments map[string]interface{}
	if err := sonic.Unmarshal([]byte(toolCall.Function.Arguments), &arguments); err != nil {
		s.logger.Debug("%s Failed to parse tool arguments: %v", codemcp.CodeModeLogPrefix, err)
		return nil, fmt.Errorf("failed to parse tool arguments: %v", err)
	}

	code, ok := arguments["code"].(string)
	if !ok || code == "" {
		s.logger.Debug("%s Code parameter missing or empty", codemcp.CodeModeLogPrefix)
		return nil, fmt.Errorf("code parameter is required and must be a non-empty string")
	}

	s.logger.Debug("%s Starting code execution", codemcp.CodeModeLogPrefix)
	result := s.executeCode(ctx, code)
	s.logger.Debug("%s Code execution completed. Success: %v, Has errors: %v, Log count: %d", codemcp.CodeModeLogPrefix, result.Errors == nil, result.Errors != nil, len(result.Logs))

	// Format response text
	var responseText string
	var executionSuccess bool = true
	if result.Errors != nil {
		// A sandbox run that raised is a tool failure, not a result. Without the
		// marker the traceback below reaches the provider as an ordinary tool
		// result and the model reads it as a genuine answer.
		executionSuccess = false
		s.logger.Debug("%s Formatting error response. Error kind: %s, Message length: %d, Hints count: %d", codemcp.CodeModeLogPrefix, result.Errors.Kind, len(result.Errors.Message), len(result.Errors.Hints))
		logsText := ""
		if len(result.Logs) > 0 {
			logsText = fmt.Sprintf("\n\nPrint output:\n%s\n", strings.Join(result.Logs, "\n"))
		}

		responseText = fmt.Sprintf(
			"Execution %s error:\n\n%s\n\nHints:\n%s%s",
			result.Errors.Kind,
			result.Errors.Message,
			strings.Join(result.Errors.Hints, "\n"),
			logsText,
		)
		responseText += availableServersLine(result.Environment.ServerKeys)
		s.logger.Debug("%s Error response formatted. Response length: %d chars", codemcp.CodeModeLogPrefix, len(responseText))
	} else {
		hasLogs := len(result.Logs) > 0
		hasResult := result.HasResult
		// Collected media is output: a script that only captures still produced something.
		hasMedia := len(result.Media) > 0 || result.DroppedMedia > 0 || result.WithheldMedia > 0
		s.logger.Debug("%s Formatting success response. Has logs: %v, Has result: %v, Has media: %v", codemcp.CodeModeLogPrefix, hasLogs, hasResult, hasMedia)

		if !hasLogs && !hasResult && !hasMedia {
			executionSuccess = false
			s.logger.Debug("%s Execution completed with no data (no logs, no result), marking as failure", codemcp.CodeModeLogPrefix)
			profile := s.engineFor(s.configFor(ctx)).Profile()
			responseText = fmt.Sprintf(
				"Execution completed but produced no data:\n\n"+
					"The code executed without errors but returned no output (%s).\n\n"+
					"Hints:\n%s",
				profile.NoDataDetail,
				strings.Join(profile.NoDataHints, "\n"),
			)
			responseText += availableServersLine(result.Environment.ServerKeys)
			s.logger.Debug("%s No-data failure response formatted. Response length: %d chars", codemcp.CodeModeLogPrefix, len(responseText))
		} else {
			if hasLogs {
				responseText = fmt.Sprintf("Print output:\n%s\n\n%s",
					strings.Join(result.Logs, "\n"), completionLine(result.FailedToolCalls))
			} else {
				responseText = completionLine(result.FailedToolCalls)
			}
			if hasResult {
				resultJSON, err := schemas.MarshalSorted(result.Result)
				if err == nil {
					responseText += fmt.Sprintf("\nReturn value: %s", string(resultJSON))
					s.logger.Debug("%s Added return value to response (JSON length: %d chars)", codemcp.CodeModeLogPrefix, len(resultJSON))
				} else {
					s.logger.Debug("%s Failed to marshal result to JSON: %v", codemcp.CodeModeLogPrefix, err)
				}
			}
			if len(result.Media) > 0 {
				responseText += attachedMediaLine(result.Media)
			}
			if result.DroppedMedia > 0 {
				responseText += fmt.Sprintf("\nNote: %d media block(s) from nested tool results exceeded the forwarding limit and were not attached.", result.DroppedMedia)
			}
			if result.WithheldMedia > 0 {
				responseText += fmt.Sprintf("\nNote: %d media block(s) from nested tool results were not attached because the result's structuredContent could not name them under _media.", result.WithheldMedia)
			}
			// No environment footer here: the server keys help a failed run recover, while
			// a successful one would only carry them into every reply.
			s.logger.Debug("%s Success response formatted. Response length: %d chars", codemcp.CodeModeLogPrefix, len(responseText))
		}
	}

	s.logger.Debug("%s Returning tool response message. Execution success: %v", codemcp.CodeModeLogPrefix, executionSuccess)
	// A failed sandbox run already reports the failure in responseText, but without
	// the marker the model reads that text as an ordinary result.
	message := createToolResponseMessage(toolCall, responseText, !executionSuccess)
	if executionSuccess && len(result.Media) > 0 {
		attachMedia(message, result.Media)
	}
	return message, nil
}

// executeCode runs code with the engine, with the caller's MCP tools bound.
func (s *Host) executeCode(ctx *schemas.BifrostContext, code string) Result {
	// One record for the whole run: its limits, its timeout and its engine.
	config := s.configFor(ctx)
	limits := *config.Limits
	if len(code) > limits.MaxSourceBytes {
		return Failure("code exceeds source limit")
	}
	code = strings.TrimSpace(code)
	if code == "" {
		return Result{Logs: []string{}, Environment: ExecutionEnvironment{ServerKeys: []string{}}}
	}
	// An unattended run approved from its bindings runs with exactly those; any other binds the caller's tools now.
	bindings, pinned := codemcp.PinnedCodeModeBindings(ctx)
	if !pinned {
		bindings = codemcp.CodeModeBindings(ctx, s.clientManager, s.clientManager.GetToolPerClient(codemcp.WithModelToolsOnly(ctx)))
	}
	timeoutCtx, cancel := context.WithTimeout(ctx, config.ToolExecutionTimeout)
	defer cancel()
	// A script's tool calls run one at a time on its thread, so a plain counter is safe.
	failedCalls := 0
	// Gateway media lives exactly as long as this run, so the collector is a local the
	// tool-call closure captures; nothing about it goes on the context.
	var media *mediaCollector
	if gateway, _ := ctx.Value(schemas.BifrostContextKeyIsMCPGateway).(bool); gateway {
		media = &mediaCollector{}
	}
	engine := s.engineFor(config)
	// An engine that decodes JSON itself gets a result as bounded text, so no Go value graph is
	// built for it here.
	textEngine, asText := engine.(JSONTextEngine)
	asText = asText && textEngine.TakesJSONText()
	result := engine.Run(timeoutCtx, Run{Source: code, Limits: limits, Bindings: bindings, Logger: s.logger, Call: func(callCtx context.Context, call ToolCall) (interface{}, error) {
		value, err := s.callMCPTool(schemas.NewBifrostContext(callCtx, schemas.NoDeadline), call, config, media, func() { failedCalls++ }, asText)
		return value, s.publicCallError(callCtx, call, err)
	}})
	// An engine whose script can catch a failed call counts the failures it raised; the
	// host counts the error results it handed over.
	result.FailedToolCalls += failedCalls
	if media != nil {
		result.Media = media.blocks
		result.DroppedMedia = media.dropped
		result.WithheldMedia = media.withheld
	}
	return result
}

// dispatchable checks a nested call's tool against its client's policy and the request's filters as ctx holds
// them now, whatever a hook changed: tools, the server's tools at the call's start, must list it too.
func (s *Host) dispatchable(ctx *schemas.BifrostContext, server, tool string, tools []schemas.ChatTool) error {
	client, _ := s.clientManager.GetClientForTool(ctx, tool)
	if client == nil {
		return unavailableTool(tool)
	}
	if err := codemcp.AuthorizeCodeModeToolCall(ctx, tool, client.ExecutionConfig); err != nil {
		return &PublicError{Message: err.Error(), Cause: err}
	}
	if !listsTool(tools, tool) || !codemcp.RequestAllowsTool(ctx, server, tool, s.logger) {
		return unavailableTool(tool)
	}
	return nil
}

// listsTool reports whether tools has one named name.
func listsTool(tools []schemas.ChatTool, name string) bool {
	return slices.ContainsFunc(tools, func(tool schemas.ChatTool) bool { return tool.Function != nil && tool.Function.Name == name })
}

// unavailableTool refuses a call to a tool the request's filter does not list.
func unavailableTool(name string) error {
	return &PublicError{Message: fmt.Sprintf("tool %q is not available to this request", name)}
}

// completionLine closes the reply of a run that finished. A nested call that returned an
// error does not stop the script, so the line says so rather than claiming a clean run.
func completionLine(failedCalls int) string {
	switch failedCalls {
	case 0:
		return "Execution completed successfully."
	case 1:
		return "Execution completed, but 1 nested tool call failed."
	default:
		return fmt.Sprintf("Execution completed, but %d nested tool calls failed.", failedCalls)
	}
}

// callMCPTool runs the nested tool call a script made and returns the value the script
// receives. config is the run's record (its limits and its timeout), and call.Charge charges
// result bytes to the run's budget. media, when set, collects the result's image/audio blocks for the gateway reply.
// onToolError is called when the tool answers with an error result that is handed to the
// script rather than raised.
func (s *Host) callMCPTool(ctx *schemas.BifrostContext, call ToolCall, config *codemcp.CodeModeConfig, media *mediaCollector, onToolError func(), asText bool) (interface{}, error) {
	limits := *config.Limits
	clientName, toolName, args, appendLog := call.Server, call.Tool, call.Args, call.Log
	// An engine that takes JSON text gets it checked no deeper than its nesting limit.
	textDepth := 0
	if asText {
		textDepth = max(limits.MaxNestingDepth, 1)
	}
	// Get available tools per client
	availableToolsPerClient := s.clientManager.GetToolPerClient(codemcp.WithModelToolsOnly(ctx))

	// Find the client by name
	tools, exists := availableToolsPerClient[clientName]
	if !exists || len(tools) == 0 {
		return nil, &PublicError{Message: fmt.Sprintf("client not found for server name: %s", clientName)}
	}

	// Get client and discovery using a tool from this client
	var client *schemas.MCPClientState
	var discovery *schemas.MCPDiscovery
	for _, tool := range tools {
		if tool.Function != nil && tool.Function.Name != "" {
			client, discovery = s.clientManager.GetClientForTool(ctx, tool.Function.Name)
			if client != nil {
				break
			}
		}
	}

	if client == nil {
		return nil, &PublicError{Message: fmt.Sprintf("client not found for server name: %s", clientName)}
	}

	// Enforce the allow-lists at the actual invocation chokepoint, not just via the
	// pre-flight source-text scan in agent.go: generated code can reach any bound tool
	// through indirection (getattr, a dispatch table, etc.) that scan doesn't recognize,
	// so this is the only point that sees the real tool being called regardless of how
	// the Starlark code referenced it. Every Starlark tool invocation passes through this
	// function (it's the sole callee of the builtin closures the sandbox is populated
	// with), so this one check covers every syntax shape at once. ToolsToAutoExecute
	// applies only to unattended (agent loop) runs; approved runs are bound by
	// ToolsToExecute. A pre-hook rename is re-checked inside the op closure below.
	if err := codemcp.AuthorizeCodeModeToolCall(ctx, toolName, client.ExecutionConfig); err != nil {
		return nil, &PublicError{Message: err.Error(), Cause: err}
	}
	// The request's tool filter now, whatever the run bound at its start (a pinned run's approval).
	if !listsTool(tools, toolName) {
		return nil, unavailableTool(toolName)
	}

	// Strip the client name prefix from tool name before calling MCP server
	originalToolName := stripClientPrefix(toolName, clientName)

	originalRequestID, ok := ctx.Value(schemas.BifrostContextKeyRequestID).(string)
	if !ok {
		originalRequestID = ""
	}

	// Generate new request ID for this nested tool call
	var newRequestID string
	if s.fetchNewRequestIDFunc != nil {
		newRequestID = s.fetchNewRequestIDFunc(ctx)
	} else {
		newRequestID = fmt.Sprintf("exec_%d_%s", time.Now().UnixNano(), toolName)
	}

	// Create new child context
	deadline, hasDeadline := ctx.Deadline()
	if !hasDeadline {
		deadline = schemas.NoDeadline
	}
	nestedCtx := schemas.NewBifrostContext(ctx, deadline)
	nestedCtx.SetValue(schemas.BifrostContextKeyRequestID, newRequestID)
	// Each nested call is its own log entry. Agent mode puts a log id on the context of the
	// executeToolCode call it runs; inherited here, every nested call would be logged under that
	// one id and all but the first entry dropped as duplicates.
	nestedCtx.SetValue(schemas.BifrostContextKeyMCPLogID, newRequestID)
	if originalRequestID != "" {
		nestedCtx.SetValue(schemas.BifrostContextKeyParentMCPRequestID, originalRequestID)
	}

	// Marshal arguments to JSON for the tool call
	argsJSON, err := schemas.MarshalSorted(args)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal tool arguments: %v", err)
	}

	// Build tool call for MCP request
	toolCallReq := schemas.ChatAssistantMessageToolCall{
		ID: schemas.Ptr(newRequestID),
		Function: schemas.ChatAssistantMessageToolCallFunction{
			Name:      schemas.Ptr(toolName),
			Arguments: string(argsJSON),
		},
	}

	// Create BifrostMCPRequest. ClientName is set explicitly so the plugin gate
	// can attribute short-circuit responses without re-parsing the prefixed name.
	mcpRequest := &schemas.BifrostMCPRequest{
		RequestType:                  schemas.MCPRequestTypeChatToolCall,
		ClientName:                   clientName,
		ChatAssistantMessageToolCall: &toolCallReq,
	}

	// Acquire a connection through the shared ClientManager abstraction outside
	// the gate, mirroring the gateway's exec.go:prepareToolExecution → gate
	// ordering. Connection lifecycle is the caller's concern; the gate's op
	// closure only performs the wire CallTool.
	conn, release, err := s.clientManager.AcquireClientConn(nestedCtx, client)
	if err != nil {
		s.logger.Debug("%s Connection for %s.%s failed: %v", codemcp.CodeModeLogPrefix, clientName, originalToolName, err)
		return nil, connectError(clientName, originalToolName, err)
	}
	defer release()

	// The client's own tool_execution_timeout bounds the call, as it does a direct call, and the
	// code mode global is only the fallback.
	toolExecutionTimeout := config.ToolExecutionTimeout
	if client.ExecutionConfig != nil && client.ExecutionConfig.ToolExecutionTimeout > 0 {
		toolExecutionTimeout = client.ExecutionConfig.ToolExecutionTimeout
	}

	// Delegate to the canonical plugin gate. RunWithPluginPipeline owns the
	// tracing span, MCPRequestType/ClientName/ToolName stamping (via
	// PopulateExtraFields), plugin log draining, and short-circuit semantics —
	// the op closure below only handles the wire CallTool. Keeps Starlark
	// nested calls observationally identical to gateway-routed calls.
	//
	// Declared out here so the post-pipeline diagnostics can name the tool.
	// What the op leaves for after the pipeline, in one value so the op closure captures one
	// variable: the tool name for log lines; whether the server flagged the result with isError
	// (the message's own flag also covers text that only opens with "Error: ", so it cannot tell
	// the two apart after the pipeline); and the op's own failure, kept as well as in the
	// pipeline's error because a post-hook may hand back a copy of that error, which loses its type.
	var op struct {
		logToolName string
		wireIsError bool
		err         error
	}
	op.logToolName = strings.ReplaceAll(originalToolName, "-", "_")
	if media != nil {
		// A pre-hook short circuit skips the op below; it must not inherit an earlier call's names.
		media.stage(nil)
	}
	finalResp, finalErr := s.clientManager.RunWithPluginPipeline(nestedCtx, mcpRequest, func(preReq *schemas.BifrostMCPRequest) (resp *schemas.BifrostMCPResponse, err error) {
		defer func() { op.err = err }()
		// Honor any pre-hook mutation of tool name + arguments before the wire
		// call. Mirrors ToolsManager.executeToolInternal (toolmanager.go:648–670):
		// mutated name has its client prefix stripped using the ORIGINAL client
		// (we already hold a connection to it; redirecting is out of scope),
		// empty mutated args become an empty map, and a parse failure is a hard
		// error rather than a silent fallback.
		effectiveToolName := originalToolName
		effectivePrefixedName := toolName
		effectiveArgs := args
		if preReq != nil && preReq.ChatAssistantMessageToolCall != nil {
			toolCallReq = *preReq.ChatAssistantMessageToolCall
			if toolCallReq.Function.Name != nil && *toolCallReq.Function.Name != "" {
				effectivePrefixedName = *toolCallReq.Function.Name
				effectiveToolName = stripClientPrefix(effectivePrefixedName, clientName)
			}
			if strings.TrimSpace(toolCallReq.Function.Arguments) == "" {
				effectiveArgs = map[string]interface{}{}
			} else {
				var mutatedArgs map[string]interface{}
				if err := sonic.Unmarshal([]byte(toolCallReq.Function.Arguments), &mutatedArgs); err != nil {
					return nil, fmt.Errorf("failed to parse modified tool arguments for '%s': %v", effectiveToolName, err)
				}
				effectiveArgs = mutatedArgs
			}
		}

		// The tool CallTool will run, checked as the pre-hooks left the request (a rename, a narrowed filter).
		if err := s.dispatchable(nestedCtx, clientName, effectivePrefixedName, tools); err != nil {
			return nil, err
		}
		startTime := time.Now()
		toolCtx, cancel := context.WithTimeout(nestedCtx, toolExecutionTimeout)
		defer cancel()

		// Per-request extra headers (BifrostContextKeyMCPExtraHeaders) are injected
		// uniformly by the transport headerFunc (see createHTTPConnection /
		// createSSEConnection / AcquireClientConn), so no per-call Header is set here.
		// Keeps nested codemode calls on the same single header path as the gateway.
		callRequest := mcp.CallToolRequest{
			Request: mcp.Request{
				Method: string(mcp.MethodToolsCall),
			},
			Params: mcp.CallToolParams{
				Name:      effectiveToolName,
				Arguments: effectiveArgs,
			},
		}
		var resolvedTool *schemas.ChatTool
		if discovery != nil {
			if t, ok := discovery.GetTools()[effectivePrefixedName]; ok {
				resolvedTool = &t
			}
		}
		if resolvedTool == nil && s.clientManager != nil && client.ExecutionConfig != nil {
			if t, ok := s.clientManager.GetToolsForClient(nestedCtx, client.ExecutionConfig.ID)[effectivePrefixedName]; ok {
				resolvedTool = &t
			}
		}
		codemcp.ApplyParamHeaders(conn, &callRequest, resolvedTool)

		// The socket wait is upstream time, as for a direct tool call; overlapping calls count once.
		toolWait := schemas.BeginUpstreamWait(nestedCtx)
		toolResponse, callErr := codemcp.CallUpstreamTool(toolCtx, conn, callRequest, false)
		toolWait.End()
		public := "the upstream call failed"
		if callErr != nil && toolCtx.Err() == context.DeadlineExceeded {
			callErr = fmt.Errorf("MCP tool call timed out after %v: %s", toolExecutionTimeout, effectiveToolName)
			public = callErr.Error()
		} else if callErr != nil && s.recoverToolCall != nil {
			// A dead session or an auth rejection: reconnect and retry once, as a direct
			// tool call does, inside what is left of this call's budget.
			retryResponse, budgetExhausted := s.recoverFailedToolCall(toolCtx, client, conn, effectivePrefixedName, callErr, toolExecutionTimeout, callRequest)
			if retryResponse != nil {
				toolResponse, callErr = retryResponse, nil
			} else if budgetExhausted {
				callErr = fmt.Errorf("MCP tool call for %s ran out of time during recovery: %v", effectiveToolName, callErr)
				public = fmt.Sprintf("MCP tool call for %s ran out of time during recovery", effectiveToolName)
			}
		}
		latency := time.Since(startTime).Milliseconds()

		if callErr != nil {
			// Server-supplied text no post-hook will see: keep it out of the execution
			// log, which is rendered into the tool message the model receives.
			s.logger.Debug("%s Tool call failed: %s.%s - %v", codemcp.CodeModeLogPrefix, clientName, effectiveToolName, callErr)
			appendLog(fmt.Sprintf("[TOOL] %s.%s call failed", clientName, effectiveToolName))
			if explained, ok := codemcp.DescribeUnservableInput(callErr, clientName); ok {
				return nil, &UpstreamError{Server: clientName, Tool: effectiveToolName, Public: explained, Cause: errors.New(explained)}
			}
			return nil, &UpstreamError{Server: clientName, Tool: effectiveToolName, Public: public, Cause: callErr}
		}

		rawResult, err := extractTextFromMCPResponse(toolResponse, effectiveToolName, limits.MaxValueBytes)
		if err != nil {
			return nil, err
		}
		// An "Error: ..." text result is still a result, so it has to reach the output
		// guardrails: mark it here and raise after the pipeline, not before it.
		op.wireIsError = toolResponse != nil && toolResponse.IsError
		isErrorResult := op.wireIsError || strings.HasPrefix(rawResult, "Error: ")
		if isErrorResult {
			s.logger.Debug("%s Tool returned error result: %s.%s", codemcp.CodeModeLogPrefix, clientName, effectiveToolName)
		}
		op.logToolName = strings.ReplaceAll(effectiveToolName, "-", "_")

		message := createToolResponseMessage(toolCallReq, rawResult, isErrorResult)
		if media != nil {
			media.stage(toolResponse)
			message.SetMCPResult(toolResponse, message.Content)
		}
		return &schemas.BifrostMCPResponse{
			ChatMessage: message,
			ExtraFields: schemas.BifrostMCPResponseExtraFields{
				ClientName: clientName,
				ToolName:   effectiveToolName,
				Latency:    latency,
			},
		}, nil
	})

	if finalErr != nil {
		// Rejected by the pipeline: its content must not reach the caller via the log.
		if finalErr.Error != nil {
			// An upstream or connection failure stays private whatever error a hook returns over it.
			if op.err != nil && keepsOpError(finalErr.Error, op.err) {
				return nil, op.err
			}
			return nil, &PublicError{Message: finalErr.Error.Message, Cause: finalErr.Error.Error}
		}
		return nil, fmt.Errorf("tool execution failed")
	}

	if finalResp == nil {
		return nil, fmt.Errorf("plugin post-hooks returned invalid response")
	}

	if msg := finalResp.ChatMessage; msg != nil {
		text := ""
		if msg.Content != nil && msg.Content.ContentStr != nil {
			text = *msg.Content.ContentStr
			if err := chargeToolResult(limits, call.Charge, len(text)); err != nil {
				return nil, err
			}
		}
		flagged := msg.ChatToolMessage != nil && msg.ChatToolMessage.IsError != nil && *msg.ChatToolMessage.IsError
		// Legacy "Error: " text the server did not flag with isError is raised into the
		// script, as it always has been.
		if after, ok := strings.CutPrefix(text, "Error: "); ok && !(flagged && op.wireIsError) {
			return nil, &ToolReportedError{Message: truncateDiagnostic(after)}
		}
		// An isError result (set above from CallToolResult.IsError, and left to post-hooks
		// to clear) reaches the script as an error value rather than raising, so the script
		// decides what the failure means: fail() to stop the run, or carry on. The model no
		// longer sees nested responses, so the reply notes the failure either way, from the
		// post-pipeline text only. A leading "Error: ", as Bifrost's in-process tools write,
		// is dropped from the message.
		if flagged {
			message := strings.TrimPrefix(text, "Error: ")
			if message == "" {
				message = "tool call returned an error"
			}
			appendLog(fmt.Sprintf("[TOOL] %s.%s returned an error: %s", clientName, op.logToolName, truncateDiagnostic(message)))
			onToolError()
			return ToolError{Message: message}, nil
		}
		// A successful result goes to the script, not the model: the model sees only what
		// the script prints or returns. The payload itself is in the MCP tool log.
		s.logger.Debug("%s Tool returned %d bytes: %s.%s", codemcp.CodeModeLogPrefix, len(text), clientName, op.logToolName)
		if media != nil {
			media.collect(msg)
		}
		return extractResultFromChatMessage(msg, textDepth), nil
	}

	if finalResp.ResponsesMessage != nil {
		if message := finalResp.ResponsesMessage.ResponsesToolMessage; message != nil && message.Output != nil {
			size := 0
			if text := message.Output.ResponsesToolCallOutputStr; text != nil {
				size = len(*text)
			}
			for _, block := range message.Output.ResponsesFunctionToolCallOutputBlocks {
				if block.Text != nil {
					if len(*block.Text) >= limits.MaxValueBytes-size {
						return nil, ErrToolResultLimit
					}
					size += len(*block.Text) + 1
				}
			}
			if err := chargeToolResult(limits, call.Charge, size); err != nil {
				return nil, err
			}
		}
		result, err := extractResultFromResponsesMessage(finalResp.ResponsesMessage, textDepth)
		if err != nil {
			return nil, err
		}
		if result != nil {
			return result, nil
		}
	}

	return nil, fmt.Errorf("plugin post-hooks returned invalid response")
}

// keepsOpError reports whether a failed call's pipeline error stands for the op's own failure: always
// when the op failed upstream or could not connect, since no text a hook writes over that failure can
// be shown to be free of it; otherwise only when the pipeline passed the op's error on.
func keepsOpError(field *schemas.ErrorField, opErr error) bool {
	var upstream *UpstreamError
	return errors.As(opErr, &upstream) || field.Message == opErr.Error() || (field.Error != nil && errors.Is(field.Error, opErr))
}

// engineError carries an error the engine's own Charge returned through the host unchanged.
type engineError struct{ err error }

// Error returns the engine's error text.
func (e *engineError) Error() string { return e.err.Error() }

// publicCallError is the one rule for what an engine, and so the model, receives of a failed call,
// whatever the engine's language. A tool's own error, a refusal the host made public and a budget
// pass as they are, and so does the engine's own error from Charge. A call the upstream or the
// connection could not complete becomes its public reason, also when its cause wraps a context's
// end, as a timeout of its own does. Only when ctx, the run's context for the call, has ended does
// an error that is that end pass, and then as the context's own error with no other text. Anything
// else becomes only that the call failed. The cause stays reachable through Unwrap and goes to the
// debug log.
func (s *Host) publicCallError(ctx context.Context, call ToolCall, err error) error {
	if err == nil {
		return nil
	}
	var fromEngine *engineError
	if errors.As(err, &fromEngine) {
		return fromEngine.err
	}
	var reported *ToolReportedError
	var public *PublicError
	if errors.As(err, &reported) || errors.As(err, &public) || IsToolResultLimit(err) {
		return err
	}
	var upstream *UpstreamError
	if errors.As(err, &upstream) {
		return &HostError{Message: upstream.PublicMessage(), Cause: err}
	}
	if ended := ctx.Err(); ended != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
		return ended
	}
	tool := stripClientPrefix(call.Tool, call.Server)
	s.logger.Debug("%s Tool call failed: %s.%s - %v", codemcp.CodeModeLogPrefix, call.Server, tool, err)
	return &HostError{Message: fmt.Sprintf("tool call failed for %s.%s", call.Server, tool), Cause: err}
}

// connectError is a nested call whose connection could not be set up. Its Error is the cause's own
// text; the model is shown that the server could not be reached, or a sign-in request's own message.
func connectError(server, tool string, err error) *UpstreamError {
	public := "could not connect to the server"
	var authRequired *schemas.MCPAuthRequiredError
	if errors.As(err, &authRequired) && authRequired.Message != "" {
		public = authRequired.Message
	}
	return &UpstreamError{Server: server, Tool: tool, Public: public, Cause: err, connect: true}
}

// recoverFailedToolCall runs the dead-session and auth recovery for a nested tool call that
// failed with callErr, within what is left of toolCtx and with timeout, the call's own tool
// execution timeout, for the retry. It returns the retried call's response,
// nil when nothing was recovered, and whether recovery ran out of the call's budget. Kept out
// of callMCPTool so the retry closure, and what it captures, is only built after a failure.
func (s *Host) recoverFailedToolCall(toolCtx context.Context, client *schemas.MCPClientState, conn *mcpclient.Client, toolName string, callErr error, timeout time.Duration, callRequest mcp.CallToolRequest) (*mcp.CallToolResult, bool) {
	var retryResponse *mcp.CallToolResult
	recoveryCtx := schemas.NewBifrostContext(toolCtx, schemas.NoDeadline)
	recovered, budgetExhausted := s.recoverToolCall(recoveryCtx, client, conn, toolName, callErr, timeout, func(retryCtx context.Context, retryConn *mcpclient.Client, retryTool *schemas.ChatTool) error {
		// Use the bindings published by the reconnect, as the direct recovery path does.
		codemcp.ApplyParamHeaders(retryConn, &callRequest, retryTool)
		response, err := codemcp.CallUpstreamTool(retryCtx, retryConn, callRequest, false)
		if err == nil {
			retryResponse = response
		}
		return err
	})
	if !recovered {
		return nil, budgetExhausted
	}
	return retryResponse, false
}

// chargeToolResult bounds response decoding before generic JSON containers are built: a result
// over the run's value limit is refused, and the rest is charged to the run through charge, which
// the engine supplies (nil charges nothing); the engine's refusal comes back marked as its own
// (engineError). The subsequent conversion accounts for the script's values. MCP transports
// retain their own wire limits.
func chargeToolResult(limits schemas.MCPCodeModeLimits, charge Budget, size int) error {
	if size < 0 || size > limits.MaxValueBytes {
		return ErrToolResultLimit
	}
	if charge != nil {
		if err := charge.Charge(size); err != nil {
			// The engine's own error, marked so publicCallError hands it back unchanged.
			return &engineError{err: err}
		}
	}
	return nil
}
