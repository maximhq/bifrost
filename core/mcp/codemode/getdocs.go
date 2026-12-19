//go:build !tinygo && !wasm

package codemode

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	codemcp "github.com/maximhq/bifrost/core/mcp"
	"github.com/maximhq/bifrost/core/schemas"
)

// createGetToolDocsTool creates the getToolDocs tool definition for code mode.
// This tool provides detailed documentation for a specific tool when the compact
// signatures from readToolFile are not sufficient to understand how to use it.
func (s *Host) createGetToolDocsTool() schemas.ChatTool {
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
func (s *Host) handleGetToolDocs(ctx context.Context, toolCall schemas.ChatAssistantMessageToolCall) (*schemas.ChatMessage, error) {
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

	profile := s.engineFor(s.configFor(ctx)).Profile()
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
	// The names are tried as written first, so a tool whose raw name ends in another language's
	// stub extension still matches exactly; only when that finds no tool is a stub path of the
	// other language translated to this one's.
	if resp := match(servers); resp != nil {
		return resp, nil
	}
	writtenServer, writtenTool := requestedServer, toolName
	serverTranslated, toolTranslated := false, false
	if matchedTool == nil {
		translatedServer, serverOK := s.translateStubPath(requestedServer, profile, servers)
		translatedTool, toolOK := s.translateStubPath(toolName, profile, servers)
		if serverOK || toolOK {
			foundClient := matchedClientName
			requestedServer, toolName, matchedClientName = translatedServer, translatedTool, ""
			if resp := match(servers); resp != nil {
				return resp, nil
			}
			if matchedTool != nil {
				serverTranslated, toolTranslated = serverOK, toolOK
			} else {
				// Translating found nothing either: report the miss against the names as written.
				requestedServer, toolName, matchedClientName = writtenServer, writtenTool, foundClient
			}
		}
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

	reply := fencedText(strings.TrimRight(docContent, "\n"), profile.FenceLanguage)
	// Each note names the argument that was translated: the tool's, the server's, or both.
	if toolTranslated {
		reply = s.translationNote(writtenTool, toolName, profile) + reply
	}
	if serverTranslated {
		reply = s.translationNote(writtenServer, requestedServer, profile) + reply
	}
	return createToolResponseMessage(toolCall, reply, false), nil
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
func normalizeDocsArgs(server, tool string, servers []string, profile *Profile) (parsedServer string, toolCandidates []string) {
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
