//go:build !tinygo && !wasm

package starlark

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	codemcp "github.com/maximhq/bifrost/core/mcp"
	"github.com/maximhq/bifrost/core/mcp/codemode"
	"github.com/maximhq/bifrost/core/schemas"
)

// createGetToolDocsTool creates the getToolDocs tool definition for code mode.
// This tool provides detailed documentation for a specific tool when the compact
// signatures from readToolFile are not sufficient to understand how to use it.
func (s *StarlarkCodeMode) createGetToolDocsTool() schemas.ChatTool {
	getToolDocsProps := schemas.NewOrderedMapFromPairs(
		schemas.KV("server", map[string]interface{}{
			"type":        "string",
			"description": "Server name as listToolFiles lists it, e.g. github.",
		}),
		schemas.KV("tool", map[string]interface{}{
			"type":        "string",
			"description": "Tool name as readToolFile shows it, e.g. create_issue.",
		}),
	)
	return schemas.ChatTool{
		Type: schemas.ChatToolTypeFunction,
		Function: &schemas.ChatToolFunction{
			Name: codemcp.ToolTypeGetToolDocs,
			Description: schemas.Ptr(
				"Code mode, optional step 3 of 4. Returns the full documentation of one tool: its whole description, " +
					"every parameter with its type, whether it is required and what it means, and how to read its result. " +
					"Use it only when the readToolFile signature is not enough to call the tool correctly. Next: executeToolCode.",
			),
			Parameters: &schemas.ToolFunctionParameters{
				Type:       "object",
				Properties: getToolDocsProps,
				Required:   []string{"server", "tool"},
			},
		},
	}
}

// handleGetToolDocs handles the getToolDocs tool call.
func (s *StarlarkCodeMode) handleGetToolDocs(ctx context.Context, toolCall schemas.ChatAssistantMessageToolCall) (*schemas.ChatMessage, error) {
	// Parse tool arguments
	var arguments map[string]interface{}
	if err := json.Unmarshal([]byte(toolCall.Function.Arguments), &arguments); err != nil {
		return nil, fmt.Errorf("failed to parse tool arguments: %v", err)
	}

	serverName, ok := arguments["server"].(string)
	if !ok || serverName == "" {
		return nil, fmt.Errorf("server parameter is required and must be a string")
	}

	toolName, ok := arguments["tool"].(string)
	if !ok || toolName == "" {
		return nil, fmt.Errorf("tool parameter is required and must be a string")
	}

	profile := s.engine.Profile()
	// Get available tools per client
	availableToolsPerClient := s.clientManager.GetToolPerClient(codemcp.WithModelToolsOnly(ctx))

	// Find matching client. A discovered tool may itself be named like a path ("report.py")
	// or carry its server's name ("codey.add"), so the supplied name is tried before the
	// server prefix and the ".py" suffix are stripped from it. The names are parsed against
	// every server the caller sees, and code mode is checked only for the server they name.
	var matchedClientName string
	var matchedTool *schemas.ChatTool
	var matchedTools []schemas.ChatTool // the matched tool alone, sharing the client's slice
	toolNames := toolNameCache{}
	requestedServer := serverName
	match := func(servers []string) *schemas.ChatMessage {
		var toolCandidates []string
		serverName, toolCandidates = normalizeDocsArgs(requestedServer, toolName, servers, profile)
		clientName, candidates := s.matchCodeModeServer(ctx, availableToolsPerClient, serverName)
		if len(candidates) > 1 {
			errorMsg := fmt.Sprintf("Multiple servers match '%s':\n", serverName)
			for _, name := range candidates {
				errorMsg += fmt.Sprintf("  - %s\n", name)
			}
			errorMsg += "\nUse the exact server name from listToolFiles."
			return createToolResponseMessage(toolCall, errorMsg, true)
		}
		if clientName == "" {
			return nil
		}
		matchedClientName = clientName
		tools := availableToolsPerClient[clientName]
		server := toolNames.of(clientName, tools)
		for _, candidate := range toolCandidates {
			if i := findToolReference(tools, server, candidate, clientName); i >= 0 {
				matchedTool = &tools[i]
				matchedTools = tools[i : i+1 : i+1]
				break
			}
		}
		return nil
	}
	servers := serverNames(availableToolsPerClient)
	if resp := match(servers); resp != nil {
		return resp, nil
	}

	// Handle server not found
	if matchedClientName == "" {
		// A server outside code mode may have claimed part of a dotted name, so parse the
		// names again against the code mode servers alone before reporting the miss.
		codeModeServers := s.codeModeServers(ctx, availableToolsPerClient)
		if len(codeModeServers) < len(servers) {
			if resp := match(codeModeServers); resp != nil {
				return resp, nil
			}
		}
		if matchedClientName == "" {
			errorMsg := fmt.Sprintf("Server '%s' not found. Available servers are:\n", serverName)
			for _, sn := range codeModeServers {
				errorMsg += fmt.Sprintf("  - %s\n", sn)
			}
			return createToolResponseMessage(toolCall, errorMsg, true), nil
		}
	}

	// Handle tool not found
	if matchedTool == nil {
		tools := availableToolsPerClient[matchedClientName]
		names := toolNames.of(matchedClientName, tools).names
		var availableTools []string
		for _, tool := range tools {
			if tool.Function != nil {
				availableTools = append(availableTools, names[tool.Function.Name])
			}
		}
		errorMsg := fmt.Sprintf("Tool '%s' not found in server '%s'. Available tools are:\n", toolName, matchedClientName)
		for _, t := range availableTools {
			errorMsg += fmt.Sprintf("  - %s\n", t)
		}
		return createToolResponseMessage(toolCall, errorMsg, true), nil
	}

	// Generate detailed documentation in the profile's language
	docContent := profile.Docs(s.stub(ctx, profile, availableToolsPerClient, matchedClientName, matchedTools, toolNames, true))

	return createToolResponseMessage(toolCall, fencedText(strings.TrimRight(docContent, "\n"), profile.FenceLanguage), false), nil
}

// normalizeDocsArgs lets getToolDocs accept the spellings readToolFile does: server as
// "servers/<server>", "<server>.pyi" or a full tool path, and tool as "<tool>.pyi",
// "servers/<server>/<tool>.pyi" or "<server>.<tool>" (with the profile's extensions; ".pyi"
// and ".py" for Starlark). servers lists the connected server names. toolCandidates lists
// the tool names to try in order: a bare name as supplied, with only "()" dropped, so a tool
// named "report.pyi" keeps its suffix, then the name with its directory and stub extension
// dropped, then without a "<server>." prefix, then without the source extension too. A name
// with a directory is a stub path, so its stub extension is an extension, and its directory
// must name parsedServer: a path into another server yields no candidates.
func normalizeDocsArgs(server, tool string, servers []string, profile *codemode.Profile) (parsedServer string, toolCandidates []string) {
	parsedServer, _, _ = parseVFSFilePath(server, servers, profile)
	if parsedServer == "" {
		parsedServer = strings.TrimSpace(server)
	}
	exactTool, _ := trimVFSPath(tool, nil, profile)
	if i := strings.LastIndexByte(exactTool, '/'); i >= 0 && !strings.EqualFold(exactTool[:i], parsedServer) {
		return parsedServer, nil
	}
	exactTool = dropVFSDir(exactTool)
	toolCandidates = []string{
		exactTool,
		stripServerPrefix(exactTool, parsedServer),
		stripServerPrefix(dropVFSDir(normalizeVFSPath(tool, nil, profile)), parsedServer),
	}
	if literal := strings.TrimSuffix(strings.TrimSpace(tool), "()"); !strings.Contains(literal, "/") {
		toolCandidates = append([]string{literal, stripServerPrefix(literal, parsedServer)}, toolCandidates...)
	}
	return parsedServer, toolCandidates
}

// dropVFSDir drops a directory from a normalized tool path.
func dropVFSDir(tool string) string {
	if i := strings.LastIndexByte(tool, '/'); i >= 0 {
		return tool[i+1:]
	}
	return tool
}

// stripServerPrefix drops a "<server>." prefix from a tool name.
func stripServerPrefix(tool, server string) string {
	if len(tool) > len(server)+1 && tool[len(server)] == '.' && strings.EqualFold(tool[:len(server)], server) {
		return tool[len(server)+1:]
	}
	return tool
}

// generateTypeDefinitions generates Python documentation with docstrings from ChatTool schemas.
// jsonModuleAvailable says whether the sandbox's json module is reachable, so the docs only point at
// json.decode when a script can call it.
// names maps each raw tool name to its callable name (see callableChatToolNames).
func generateTypeDefinitions(clientName string, tools []schemas.ChatTool, names map[string]string, isToolLevel bool, instructions string, jsonModuleAvailable bool) string {
	var sb strings.Builder

	// Write comprehensive header
	sb.WriteString("# ============================================================================\n")
	if isToolLevel && len(tools) == 1 && tools[0].Function != nil {
		sb.WriteString(fmt.Sprintf("# Documentation for %s.%s tool\n", clientName, names[tools[0].Function.Name]))
	} else {
		sb.WriteString(fmt.Sprintf("# Documentation for %s MCP server\n", clientName))
	}
	sb.WriteString("# ============================================================================\n")
	sb.WriteString("#\n")
	if isToolLevel && len(tools) == 1 {
		sb.WriteString("# This file contains Python documentation for a specific tool on this MCP server.\n")
	} else {
		sb.WriteString("# This file contains Python documentation for all tools available on this MCP server.\n")
	}
	sb.WriteString("#\n")
	sb.WriteString("# USAGE INSTRUCTIONS:\n")
	sb.WriteString(fmt.Sprintf("# Call tools using: result = %s.tool_name(param=value)\n", clientName))
	sb.WriteString("# No async/await needed - calls are synchronous.\n")
	sb.WriteString("#\n")
	sb.WriteString("# CRITICAL - HANDLING RESPONSES:\n")
	sb.WriteString("# A tool returns the decoded JSON when the server sends JSON: a dict or list,\n")
	sb.WriteString("# or a number, bool or None. Any other text arrives as a str.\n")
	sb.WriteString("# 1. Check the shape, not the whole value: print(type(r)), and print(sorted(r.keys())) for a dict.\n")
	sb.WriteString("#    Printing a whole response puts all of it into your context.\n")
	sb.WriteString("# 2. dict: r[\"key\"] or r.get(\"key\", default), never r.key. list: r[0].\n")
	if jsonModuleAvailable {
		sb.WriteString("# 3. str holding JSON, often a field: data = json.decode(r[\"body\"]); plain text raises.\n")
	}
	sb.WriteString("#\n")
	sb.WriteString("# FAILED CALLS:\n")
	sb.WriteString("# A call that fails returns an error value, not a result: hasattr(r, \"error\") is True and\n")
	sb.WriteString("# r.error holds the message. Call fail(r.error) to stop the run, or skip it and carry on.\n")
	sb.WriteString("#\n")
	sb.WriteString("# Common errors: key \"x\" not in dict, dict has no .x field or method, string index\n")
	sb.WriteString("# Fix: check type(r) first, then index the shape you actually got\n")
	if instructions != "" {
		sb.WriteString("#\n")
		sb.WriteString(instructions)
	}
	sb.WriteString("# ============================================================================\n\n")

	// Generate function definitions for each tool
	for _, tool := range tools {
		if tool.Function == nil || tool.Function.Name == "" {
			continue
		}

		originalToolName := tool.Function.Name
		toolName := names[originalToolName]
		description := ""
		if tool.Function.Description != nil {
			description = *tool.Function.Description
		}

		// Generate function signature
		parameters := stubParameters(tool.Function.Parameters)
		params := formatPythonParams(parameters)
		sb.WriteString(fmt.Sprintf("def %s(%s) -> dict:\n", toolName, params))

		// Generate docstring
		sb.WriteString("    \"\"\"\n")
		if description != "" {
			sb.WriteString(fmt.Sprintf("    %s\n", description))
			sb.WriteString("\n")
		}

		// Args section
		if parameters != nil && parameters.Properties != nil {
			props := parameters.Properties
			required := make(map[string]bool)
			if parameters.Required != nil {
				for _, req := range parameters.Required {
					required[req] = true
				}
			}

			if props.Len() > 0 {
				sb.WriteString("    Args:\n")

				// Sort properties for consistent output
				propNames := make([]string, 0, props.Len())
				props.Range(func(name string, _ interface{}) bool {
					propNames = append(propNames, name)
					return true
				})
				for i := 0; i < len(propNames)-1; i++ {
					for j := i + 1; j < len(propNames); j++ {
						if propNames[i] > propNames[j] {
							propNames[i], propNames[j] = propNames[j], propNames[i]
						}
					}
				}

				for _, propName := range propNames {
					prop, _ := props.Get(propName)
					pyType, ok := propertyType(prop)
					if !ok {
						continue
					}
					propDesc := fmt.Sprintf("%s parameter", propName)
					if propSchema, ok := asJSONSchema(prop); ok {
						descVal, _ := propSchema.Get("description")
						if desc, ok := descVal.(string); ok && desc != "" {
							propDesc = desc
						}
					}

					requiredNote := ""
					if required[propName] {
						requiredNote = " (required)"
					} else {
						requiredNote = " (optional)"
					}

					sb.WriteString(fmt.Sprintf("        %s (%s): %s%s\n", propName, pyType, propDesc, requiredNote))
				}
				sb.WriteString("\n")
			}
		}

		// Returns section
		sb.WriteString("    Returns:\n")
		sb.WriteString("        The decoded JSON (usually a dict or list; a number, bool or None for a\n")
		sb.WriteString("        bare value), or a str when the server's text is not JSON.\n")
		sb.WriteString("        Check type(result) before indexing it.\n")
		sb.WriteString("\n")

		// Example section
		sb.WriteString("    Example:\n")
		sb.WriteString(fmt.Sprintf("        result = %s.%s(%s)\n", clientName, toolName, getExampleParams(parameters)))
		sb.WriteString("        print(type(result))  # check the shape before indexing it\n")
		sb.WriteString("        value = result.get(\"key\") if type(result) == \"dict\" else result\n")
		sb.WriteString("    \"\"\"\n")
		sb.WriteString("    ...\n\n")
	}

	return sb.String()
}

// getExampleParams generates example parameter usage for a function.
func getExampleParams(params *schemas.ToolFunctionParameters) string {
	if params == nil || params.Properties == nil || params.Properties.Len() == 0 {
		return ""
	}

	required := make(map[string]bool)
	if params.Required != nil {
		for _, req := range params.Required {
			required[req] = true
		}
	}

	keys := params.Properties.Keys()

	// Get first required param as example
	for _, name := range keys {
		if required[name] {
			return fmt.Sprintf("%s=\"...\"", name)
		}
	}

	// If no required, get first param
	if len(keys) > 0 {
		return fmt.Sprintf("%s=\"...\"", keys[0])
	}

	return ""
}
