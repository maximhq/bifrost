//go:build !tinygo && !wasm

package starlark

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	codemcp "github.com/maximhq/bifrost/core/mcp"
	"github.com/maximhq/bifrost/core/schemas"
)

// createReadToolFileTool creates the readToolFile tool definition for code mode.
// This tool allows reading virtual .pyi stub files for specific MCP servers/tools,
// generating Python type stubs from the server's tool schemas.
func (s *StarlarkCodeMode) createReadToolFileTool() schemas.ChatTool {
	bindingLevel := s.GetBindingLevel()

	var fileNameDescription, toolDescription string

	if bindingLevel == schemas.CodeModeBindingLevelServer {
		fileNameDescription = "The virtual filename from listToolFiles in format: servers/<serverName>.pyi (e.g., 'servers/calculator.pyi')"
		toolDescription = "Reads a virtual .pyi stub file for a specific MCP server, returning compact Python function signatures " +
			"for all tools available on that server. The fileName should be in format servers/<serverName>.pyi as listed by listToolFiles. " +
			"The function performs case-insensitive matching and removes the .pyi extension. " +
			"This is the authoritative source for the exact callable tool names and parameters to use in executeToolCode. " +
			"Each tool can be accessed in code via: serverName.tool_name(param=value). " +
			"If the compact signature is not enough to understand a tool, use getToolDocs for detailed documentation. " +
			"Workflow: listToolFiles -> readToolFile -> (optional) getToolDocs -> executeToolCode. " +
			"IMPORTANT: If the response header shows 'Total lines: X (this is the complete file)', " +
			"do NOT call this tool again with startLine/endLine - you already have the complete file."
	} else {
		fileNameDescription = "The virtual filename from listToolFiles in format: servers/<serverName>/<toolName>.pyi (e.g., 'servers/calculator/add.pyi')"
		toolDescription = "Reads a virtual .pyi stub file for a specific tool, returning its compact Python function signature. " +
			"The fileName should be in format servers/<serverName>/<toolName>.pyi as listed by listToolFiles. " +
			"The function performs case-insensitive matching and removes the .pyi extension. " +
			"This is the authoritative source for the exact callable tool name and arguments to use in executeToolCode. " +
			"The tool can be accessed in code via: serverName.tool_name(param=value) using the def name shown in the file. " +
			"If the compact signature is not enough to understand the tool, use getToolDocs for detailed documentation. " +
			"Workflow: listToolFiles -> readToolFile -> (optional) getToolDocs -> executeToolCode. " +
			"IMPORTANT: If the response header shows 'Total lines: X (this is the complete file)', " +
			"do NOT call this tool again with startLine/endLine - you already have the complete file."
	}

	readToolFileProps := schemas.NewOrderedMapFromPairs(
		schemas.KV("fileName", map[string]interface{}{
			"type":        "string",
			"description": fileNameDescription,
		}),
		schemas.KV("startLine", map[string]interface{}{
			"type":        "number",
			"description": "Optional 1-based starting line number for partial file read. Usually not needed - omit to read the entire file. Files are typically small (under 50 lines).",
		}),
		schemas.KV("endLine", map[string]interface{}{
			"type":        "number",
			"description": "Optional 1-based ending line number for partial file read. Usually not needed - omit to read the entire file. Will be clamped to actual file size if too large.",
		}),
	)
	return schemas.ChatTool{
		Type: schemas.ChatToolTypeFunction,
		Function: &schemas.ChatToolFunction{
			Name:        codemcp.ToolTypeReadToolFile,
			Description: schemas.Ptr(toolDescription),
			Parameters: &schemas.ToolFunctionParameters{
				Type:       "object",
				Properties: readToolFileProps,
				Required:   []string{"fileName"},
			},
		},
	}
}

// handleReadToolFile handles the readToolFile tool call.
func (s *StarlarkCodeMode) handleReadToolFile(ctx context.Context, toolCall schemas.ChatAssistantMessageToolCall) (*schemas.ChatMessage, error) {
	// Parse tool arguments
	var arguments map[string]interface{}
	if err := json.Unmarshal([]byte(toolCall.Function.Arguments), &arguments); err != nil {
		return nil, fmt.Errorf("failed to parse tool arguments: %v", err)
	}

	fileName, ok := arguments["fileName"].(string)
	if !ok || fileName == "" {
		return nil, fmt.Errorf("fileName parameter is required and must be a string")
	}

	// Parse the file path to extract server name and optional tool name
	serverName, toolName, isToolLevel := parseVFSFilePath(fileName)

	// Get available tools per client
	availableToolsPerClient := s.clientManager.GetToolPerClient(codemcp.WithModelToolsOnly(ctx))

	// Find matching client
	var matchedTools []schemas.ChatTool
	matchedClientName, candidates := s.matchCodeModeServer(ctx, availableToolsPerClient, serverName)
	if len(candidates) > 1 {
		errorMsg := fmt.Sprintf("Multiple servers match filename '%s':\n", fileName)
		for _, name := range candidates {
			errorMsg += fmt.Sprintf("  - %s\n", name)
		}
		errorMsg += "\nPlease use a more specific filename. Use the exact display name from listToolFiles to avoid ambiguity."
		return createToolResponseMessage(toolCall, errorMsg, true), nil
	}
	if matchedClientName != "" {
		clientName, tools := matchedClientName, availableToolsPerClient[matchedClientName]
		if isToolLevel {
			// Tool-level: filter to specific tool
			var foundTool *schemas.ChatTool
			if i := findToolReference(tools, toolName, clientName); i >= 0 {
				foundTool = &tools[i]
			}

			if foundTool == nil {
				names := callableChatToolNames(clientName, tools)
				availableTools := make([]string, 0)
				for _, tool := range tools {
					if tool.Function != nil {
						availableTools = append(availableTools, names[tool.Function.Name])
					}
				}
				errorMsg := fmt.Sprintf("Tool '%s' not found in server '%s'. Available tools in this server are:\n", toolName, clientName)
				for _, t := range availableTools {
					errorMsg += fmt.Sprintf("  - servers/%s/%s.pyi\n", clientName, t)
				}
				return createToolResponseMessage(toolCall, errorMsg, true), nil
			}

			matchedTools = []schemas.ChatTool{*foundTool}
		} else {
			// Server-level: use all tools
			matchedTools = tools
		}
	}

	if matchedClientName == "" {
		// Build helpful error message with available files
		bindingLevel := s.GetBindingLevel()
		var availableFiles []string

		for name := range availableToolsPerClient {
			if bindingLevel == schemas.CodeModeBindingLevelServer {
				availableFiles = append(availableFiles, fmt.Sprintf("servers/%s.pyi", name))
			} else {
				client := s.clientManager.GetClientByName(name)
				if client != nil && client.ExecutionConfig.CodeModeFor(ctx) {
					if tools, ok := availableToolsPerClient[name]; ok {
						names := callableChatToolNames(name, tools)
						for _, tool := range tools {
							if tool.Function != nil {
								availableFiles = append(availableFiles, fmt.Sprintf("servers/%s/%s.pyi", name, names[tool.Function.Name]))
							}
						}
					}
				}
			}
		}

		errorMsg := fmt.Sprintf("No server found matching '%s'. Available virtual files are:\n", serverName)
		for _, f := range availableFiles {
			errorMsg += fmt.Sprintf("  - %s\n", f)
		}
		return createToolResponseMessage(toolCall, errorMsg, true), nil
	}

	// Generate compact Python signatures
	fileContent := generateCompactSignatures(matchedClientName, matchedTools, callableChatToolNames(matchedClientName, availableToolsPerClient[matchedClientName]), isToolLevel, s.serverInstructionsComment(ctx, matchedClientName), !s.jsonModuleShadowed(ctx, availableToolsPerClient))
	lines := strings.Split(fileContent, "\n")
	totalLines := len(lines)

	// Prepend total lines info so LLM knows the file size upfront
	fileContent = fmt.Sprintf("# Total lines: %d (this is the complete file, no need to paginate)\n%s", totalLines+1, fileContent)
	// Recalculate lines after prepending
	lines = strings.Split(fileContent, "\n")
	totalLines = len(lines)

	// Handle line slicing if provided
	var startLine, endLine *int
	if sl, ok := arguments["startLine"].(float64); ok {
		slInt := int(sl)
		startLine = &slInt
	}
	if el, ok := arguments["endLine"].(float64); ok {
		elInt := int(el)
		endLine = &elInt
	}

	if startLine != nil || endLine != nil {
		start := 1
		if startLine != nil {
			start = *startLine
		}
		end := totalLines
		if endLine != nil {
			end = *endLine
		}

		// Clamp values to valid range instead of erroring
		// This handles cases where LLM requests more lines than exist
		if start < 1 {
			start = 1
		}
		if start > totalLines {
			start = totalLines
		}
		if end < 1 {
			end = 1
		}
		if end > totalLines {
			end = totalLines
		}
		if start > end {
			// If start > end after clamping, just return the start line
			end = start
		}

		// Slice lines (convert to 0-based indexing)
		selectedLines := lines[start-1 : end]
		fileContent = strings.Join(selectedLines, "\n")
	}

	return createToolResponseMessage(toolCall, fileContent, false), nil
}

// matchCodeModeServer finds the code mode server a file path or getToolDocs
// call names. Client names may differ only by case (crm and CRM), so a name
// that matches one exactly wins, as it does in listToolFiles(query=...).
// Otherwise it matches case-insensitively, and candidates lists every match
// when that is ambiguous, in which case match is empty.
func (s *StarlarkCodeMode) matchCodeModeServer(ctx context.Context, toolsPerClient map[string][]schemas.ChatTool, serverName string) (match string, candidates []string) {
	for clientName, tools := range toolsPerClient {
		client := s.clientManager.GetClientByName(clientName)
		if client == nil {
			s.logger.Warn("%s Client %s not found, skipping", codemcp.CodeModeLogPrefix, clientName)
			continue
		}
		if !client.ExecutionConfig.CodeModeFor(ctx) || len(tools) == 0 {
			continue
		}
		if clientName == serverName {
			return clientName, nil
		}
		if strings.EqualFold(clientName, serverName) {
			candidates = append(candidates, clientName)
		}
	}
	if len(candidates) == 1 {
		return candidates[0], nil
	}
	sort.Strings(candidates)
	return "", candidates
}

// parseVFSFilePath parses a VFS file path and extracts the server name and optional tool name.
func parseVFSFilePath(fileName string) (serverName, toolName string, isToolLevel bool) {
	// Remove .pyi extension
	basePath := strings.TrimSuffix(fileName, ".pyi")

	// Remove "servers/" prefix if present
	basePath = strings.TrimPrefix(basePath, "servers/")

	// Defensive validation: reject paths with path traversal attempts
	if strings.Contains(basePath, "..") {
		// Return empty to indicate invalid path
		return "", "", false
	}

	// Check for path separator
	parts := strings.Split(basePath, "/")
	if len(parts) == 2 {
		// Tool-level: "serverName/toolName"
		// Validate that tool name doesn't contain additional path separators or traversal
		if parts[1] == "" || strings.Contains(parts[1], "/") || strings.Contains(parts[1], "..") {
			// Invalid tool name, treat as server-level
			return parts[0], "", false
		}
		return parts[0], parts[1], true
	}
	// Server-level: "serverName"
	// Validate server name doesn't contain path separators or traversal
	if strings.Contains(basePath, "/") || strings.Contains(basePath, "..") {
		// Invalid path
		return "", "", false
	}
	return basePath, "", false
}

// generateCompactSignatures generates compact Python function signatures for tools.
// names maps each raw tool name to its callable name (see callableToolNames).
// jsonModuleAvailable says whether the sandbox's json module is reachable (see generateTypeDefinitions).
func generateCompactSignatures(clientName string, tools []schemas.ChatTool, names map[string]string, isToolLevel bool, instructions string, jsonModuleAvailable bool) string {
	var sb strings.Builder

	// Minimal header
	docsToolName := "tool_name"
	if isToolLevel && len(tools) == 1 && tools[0].Function != nil {
		docsToolName = names[tools[0].Function.Name]
		sb.WriteString(fmt.Sprintf("# %s.%s tool\n", clientName, docsToolName))
	} else {
		sb.WriteString(fmt.Sprintf("# %s server tools\n", clientName))
	}
	sb.WriteString(fmt.Sprintf("# Usage: %s.tool_name(param=value)\n", clientName))
	sb.WriteString("# The def names below are the exact callable names to use in executeToolCode.\n")
	sb.WriteString("# Read this file before executeToolCode to confirm parameters and return shape.\n")
	sb.WriteString("# Results: the decoded JSON when the server sends JSON (a dict or list, or a number, bool or None), otherwise a str.\n")
	if jsonModuleAvailable {
		sb.WriteString("# json.decode(s) parses a str that holds JSON; plain text raises.\n")
	}
	sb.WriteString("# A call that fails returns an error value: check hasattr(r, \"error\"); r.error holds the message, and fail(r.error) stops the run.\n")
	sb.WriteString(fmt.Sprintf("# For detailed docs: use getToolDocs(server=\"%s\", tool=\"%s\")\n", clientName, docsToolName))
	sb.WriteString("# Note: Descriptions may be truncated. Use getToolDocs for full details.\n")
	if instructions != "" {
		sb.WriteString("#\n")
		sb.WriteString(instructions)
	}
	sb.WriteString("\n")

	for _, tool := range tools {
		if tool.Function == nil || tool.Function.Name == "" {
			continue
		}

		toolName := names[tool.Function.Name]

		// Format inline parameters in Python style
		params := formatPythonParams(stubParameters(tool.Function.Parameters))

		// Get description (truncate if too long)
		desc := ""
		if tool.Function.Description != nil && *tool.Function.Description != "" {
			desc = *tool.Function.Description
			// Truncate long descriptions to first sentence or 80 chars
			if idx := strings.Index(desc, ". "); idx > 0 && idx < 80 {
				desc = desc[:idx+1]
			} else if len(desc) > 80 {
				desc = desc[:77] + "..."
			}
		}

		// Write Python signature: def tool_name(param: type, param: type = None) -> dict:  # description
		if desc != "" {
			sb.WriteString(fmt.Sprintf("def %s(%s) -> dict:  # %s\n", toolName, params, desc))
		} else {
			sb.WriteString(fmt.Sprintf("def %s(%s) -> dict\n", toolName, params))
		}
	}

	return sb.String()
}
