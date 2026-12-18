//go:build !tinygo && !wasm

package codemode

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"

	codemcp "github.com/maximhq/bifrost/core/mcp"
	"github.com/maximhq/bifrost/core/schemas"
)

// createReadToolFileTool creates the readToolFile tool definition for code mode.
// This tool reads the virtual stub file of an MCP server or tool, generated in the profile's
// language from the server's tool schemas.
func (s *Host) createReadToolFileTool(texts ToolTexts) schemas.ChatTool {
	fileNameDescription, toolDescription := texts.ReadToolFileFileName, texts.ReadToolFile

	readToolFileProps := schemas.NewOrderedMapFromPairs(
		schemas.KV("fileName", map[string]interface{}{
			"type":        "string",
			"description": fileNameDescription,
		}),
		schemas.KV("startLine", map[string]interface{}{
			"type":        "number",
			"description": "Optional 1-based first line to read. Omit to read the whole file.",
		}),
		schemas.KV("endLine", map[string]interface{}{
			"type":        "number",
			"description": "Optional 1-based last line to read. Omit to read the whole file.",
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
func (s *Host) handleReadToolFile(ctx context.Context, toolCall schemas.ChatAssistantMessageToolCall) (*schemas.ChatMessage, error) {
	// Parse tool arguments
	var arguments map[string]interface{}
	if err := json.Unmarshal([]byte(toolCall.Function.Arguments), &arguments); err != nil {
		return nil, fmt.Errorf("failed to parse tool arguments: %v", err)
	}

	fileName, ok := arguments["fileName"].(string)
	if !ok || fileName == "" {
		return nil, fmt.Errorf("fileName parameter is required and must be a string")
	}

	config := s.configFor(ctx)
	profile := s.engineFor(config).Profile()
	// Get available tools per client
	availableToolsPerClient := s.clientManager.GetToolPerClient(codemcp.WithModelToolsOnly(ctx))

	// Find matching client. The path is parsed against the names of every server the caller
	// sees, and code mode is checked only for a server the path names, so a hit looks up
	// one client instead of all of them.
	var matchedClientName string
	var matchedTools []schemas.ChatTool
	var serverName string
	var isToolLevel bool
	toolNames := toolNameCache{}
	match := func(servers []string) *schemas.ChatMessage {
		var toolName string
		serverName, toolName, isToolLevel = resolveVFSFilePath(fileName, servers, availableToolsPerClient, toolNames, profile)
		clientName, candidates := s.matchCodeModeServer(ctx, availableToolsPerClient, serverName)
		if len(candidates) > 1 {
			errorMsg := fmt.Sprintf("Multiple servers match filename '%s':\n", fileName)
			for _, name := range candidates {
				errorMsg += fmt.Sprintf("  - %s\n", name)
			}
			errorMsg += "\nPlease use a more specific filename. Use the exact display name from listToolFiles to avoid ambiguity."
			return createToolResponseMessage(toolCall, errorMsg, true)
		}
		if clientName == "" {
			return nil
		}
		matchedClientName = clientName
		tools := availableToolsPerClient[clientName]

		if isToolLevel {
			// Tool-level: filter to specific tool
			server := toolNames.of(clientName, tools)
			i := findToolReference(tools, server, toolName, clientName)
			if i < 0 {
				names := server.names
				errorMsg := fmt.Sprintf("Tool '%s' not found in server '%s'. Available tools in this server are:\n", toolName, clientName)
				for _, tool := range tools {
					if tool.Function != nil {
						errorMsg += fmt.Sprintf("  - servers/%s/%s%s\n", clientName, names[tool.Function.Name], profile.StubExtension)
					}
				}
				return createToolResponseMessage(toolCall, errorMsg, true)
			}
			matchedTools = []schemas.ChatTool{tools[i]}
		} else {
			// Server-level: use all tools
			matchedTools = tools
		}
		return nil
	}

	servers := serverNames(availableToolsPerClient)
	// A stub path in another language, from before the code mode language changed, reads the
	// same server or tool in this one, and the reply says so.
	requested := fileName
	fileName, translated := s.translateStubPath(fileName, profile, servers)
	if resp := match(servers); resp != nil {
		return resp, nil
	}
	if matchedClientName == "" {
		// A server outside code mode may have claimed part of a dotted path, so parse it
		// again against the code mode servers alone before reporting the miss.
		codeModeServers := s.codeModeServers(ctx, availableToolsPerClient)
		if len(codeModeServers) < len(servers) {
			if resp := match(codeModeServers); resp != nil {
				return resp, nil
			}
		}
		if matchedClientName == "" {
			// List server names only: listing every tool file of every server on a
			// mistyped path floods the caller's context.
			errorMsg := fmt.Sprintf("No server found matching '%s'. Available servers: %s\n", serverName, strings.Join(codeModeServers, ", "))
			if config.BindingLevel == schemas.CodeModeBindingLevelServer {
				errorMsg += "Use servers/<server>" + profile.StubExtension + " as listed by listToolFiles.\n"
			} else {
				errorMsg += "Use servers/<server>/<tool>" + profile.StubExtension + " as listed by listToolFiles.\n"
			}
			return createToolResponseMessage(toolCall, errorMsg, true), nil
		}
	}

	// Generate the compact signatures in the profile's language
	fileContent := profile.Signatures(s.stub(ctx, profile, availableToolsPerClient, matchedClientName, matchedTools, toolNames, isToolLevel))
	// Drop trailing newlines so the counted lines are exactly the lines returned:
	// count the visible lines, then add one for the header itself.
	fileContent = strings.TrimRight(fileContent, "\n")
	totalLines := strings.Count(fileContent, "\n") + 2

	// Prepend total lines info so LLM knows the file size upfront
	fileContent = profile.CommentPrefix + " Total lines: " + strconv.Itoa(totalLines) + " (complete)\n" + fileContent
	lines := strings.Split(fileContent, "\n")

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
		if start == 1 {
			// The "(complete)" header would tell the caller to stop paginating
			// although only part of the file was returned, so a slice that
			// includes line 1 names its range instead.
			selectedLines = append([]string{profile.CommentPrefix + " Lines " + strconv.Itoa(start) + "-" + strconv.Itoa(end) + " of " + strconv.Itoa(totalLines)}, selectedLines[1:]...)
		}
		fileContent = strings.Join(selectedLines, "\n")
	}

	reply := fencedText(fileContent, profile.FenceLanguage)
	if translated {
		reply = s.translationNote(requested, fileName, profile) + reply
	}
	return createToolResponseMessage(toolCall, reply, false), nil
}

// translateStubPath rewrites a path that ends in another language's stub extension (.pyi under JavaScript,
// .d.ts under Starlark) to profile's, unless the path names a server as it is; translated reports a rewrite.
func (s *Host) translateStubPath(path string, profile *Profile, servers []string) (rewritten string, translated bool) {
	trimmed := strings.TrimSpace(path)
	bare := strings.TrimPrefix(strings.TrimLeft(strings.TrimPrefix(trimmed, "./"), "/"), "servers/")
	if isKnownServer(bare, servers) {
		return path, false
	}
	for _, engine := range s.engines {
		other := engine.Profile()
		if other.StubExtension == profile.StubExtension {
			continue
		}
		if base, ok := strings.CutSuffix(trimmed, other.StubExtension); ok {
			return base + profile.StubExtension, true
		}
	}
	return path, false
}

// translationNote opens a reply whose path was translated from another language's stub name.
func (s *Host) translationNote(requested, rewritten string, profile *Profile) string {
	return fmt.Sprintf("%s is a stub path of another code mode language; code mode runs %s now, so this is %s.\n",
		requested, s.engineLanguage(profile), rewritten)
}

// engineLanguage names the language of the engine that has profile.
func (s *Host) engineLanguage(profile *Profile) string {
	for language, engine := range s.engines {
		if engine.Profile() == profile {
			return string(language)
		}
	}
	return "another language"
}

// matchCodeModeServer finds the code mode server a file path or getToolDocs
// call names. Client names may differ only by case (crm and CRM), so a name
// that matches one exactly wins, as it does in listToolFiles(query=...).
// Otherwise it matches case-insensitively, and candidates lists every match
// when that is ambiguous, in which case match is empty. Code mode is checked
// only for the servers the name matches.
func (s *Host) matchCodeModeServer(ctx context.Context, toolsPerClient map[string][]schemas.ChatTool, serverName string) (match string, candidates []string) {
	for clientName, tools := range toolsPerClient {
		if len(tools) == 0 || !strings.EqualFold(clientName, serverName) || !s.isCodeModeServer(ctx, clientName) {
			continue
		}
		if clientName == serverName {
			return clientName, nil
		}
		candidates = append(candidates, clientName)
	}
	if len(candidates) == 1 {
		return candidates[0], nil
	}
	slices.Sort(candidates)
	return "", candidates
}

// serverNames returns the names of the servers in toolsPerClient that expose tools, in no
// particular order: the names a VFS path is parsed against.
func serverNames(toolsPerClient map[string][]schemas.ChatTool) []string {
	servers := make([]string, 0, len(toolsPerClient))
	for name, tools := range toolsPerClient {
		if len(tools) > 0 {
			servers = append(servers, name)
		}
	}
	return servers
}

// isCodeModeServer reports whether the named client runs in code mode for the caller on ctx.
func (s *Host) isCodeModeServer(ctx context.Context, clientName string) bool {
	client := s.clientManager.GetClientByName(clientName)
	if client == nil {
		s.logger.Warn("%s Client %s not found, skipping", codemcp.CodeModeLogPrefix, clientName)
		return false
	}
	return client.ExecutionConfig != nil && client.ExecutionConfig.CodeModeFor(ctx)
}

// codeModeServers returns the sorted names of the connected code mode servers that expose tools,
// i.e. the names readToolFile and getToolDocs can resolve. It looks up every client, so callers
// use it on a miss only.
func (s *Host) codeModeServers(ctx context.Context, availableToolsPerClient map[string][]schemas.ChatTool) []string {
	servers := make([]string, 0, len(availableToolsPerClient))
	for name, tools := range availableToolsPerClient {
		client := s.clientManager.GetClientByName(name)
		if client == nil || client.ExecutionConfig == nil || !client.ExecutionConfig.CodeModeFor(ctx) || len(tools) == 0 {
			continue
		}
		servers = append(servers, name)
	}
	slices.Sort(servers)
	return servers
}

// isKnownServer reports whether name case-insensitively equals one of servers.
func isKnownServer(name string, servers []string) bool {
	for _, server := range servers {
		if strings.EqualFold(name, server) {
			return true
		}
	}
	return false
}

// normalizeVFSPath strips the decorations callers commonly add to a VFS path:
// surrounding whitespace, a trailing "()", a leading "./" or "/", a "servers/"
// prefix in any case, a trailing "/" and the profile's stub or source extension
// (".pyi" or ".py" for Starlark). "<name><stub extension>" is the canonical stub
// filename, so it resolves to server <name> whenever that server is connected.
// Otherwise a path that exactly names one of servers keeps its extension-like
// suffix, so a server named "acme.py" is not read as "acme".
func normalizeVFSPath(p string, servers []string, profile *Profile) string {
	p, hadStubExtension := trimVFSPath(p, servers, profile)
	if hadStubExtension || isKnownServer(p, servers) {
		return p
	}
	return strings.TrimSuffix(p, profile.SourceExtension)
}

// trimVFSPath strips what normalizeVFSPath does except the source extension, so a tool
// named like a path ("report.py") keeps its name. hadStubExtension reports whether
// the stub extension was stripped.
func trimVFSPath(p string, servers []string, profile *Profile) (trimmed string, hadStubExtension bool) {
	p = strings.TrimSpace(p)
	p = strings.TrimSuffix(p, "()")
	p = strings.TrimPrefix(p, "./")
	p = strings.TrimLeft(p, "/")
	if len(p) >= len("servers/") && strings.EqualFold(p[:len("servers/")], "servers/") {
		p = p[len("servers/"):]
	}
	p = strings.TrimRight(p, "/")
	if trimmed, ok := strings.CutSuffix(p, profile.StubExtension); ok && (isKnownServer(trimmed, servers) || !isKnownServer(p, servers)) {
		return trimmed, true
	}
	return p, false
}

// resolveVFSFilePath parses fileName like parseVFSFilePath, but first tries it with the
// profile's source extension kept, so "codey.report.py()" reads tool "report.py" when codey
// has one and falls back to tool "report" otherwise. toolsPerClient holds the connected
// servers' tools, and toolNames the call's names of their tools. Only a path that still ends
// in the source extension needs that tool scan; any other path parses directly.
func resolveVFSFilePath(fileName string, servers []string, toolsPerClient map[string][]schemas.ChatTool, toolNames toolNameCache, profile *Profile) (serverName, toolName string, isToolLevel bool) {
	trimmed, hadStubExtension := trimVFSPath(fileName, servers, profile)
	if !strings.HasSuffix(trimmed, profile.SourceExtension) {
		return parseVFSBasePath(trimmed, servers)
	}
	if server, tool, toolLevel := parseVFSBasePath(trimmed, servers); toolLevel {
		for clientName, tools := range toolsPerClient {
			if strings.EqualFold(clientName, server) && isKnownServer(clientName, servers) && findToolReference(tools, toolNames.of(clientName, tools), tool, clientName) >= 0 {
				return server, tool, true
			}
		}
	}
	if hadStubExtension || isKnownServer(trimmed, servers) {
		return parseVFSBasePath(trimmed, servers)
	}
	return parseVFSBasePath(strings.TrimSuffix(trimmed, profile.SourceExtension), servers)
}

// splitDottedToolReference splits the callable form "server.tool" used in executeToolCode.
// Client names may contain dots, so a path that names a connected server is never split, and
// the split point is the longest dotted prefix that names a connected server. Without such a
// prefix it splits at the first dot, so the miss reports the server part. ok is false when
// path has no dot to split at.
func splitDottedToolReference(path string, servers []string) (serverName, toolName string, ok bool) {
	if isKnownServer(path, servers) {
		return "", "", false
	}
	for i := len(path) - 1; i > 0; i-- {
		if path[i] == '.' && i < len(path)-1 && isKnownServer(path[:i], servers) {
			return path[:i], path[i+1:], true
		}
	}
	if i := strings.IndexByte(path, '.'); i > 0 && i < len(path)-1 {
		return path[:i], path[i+1:], true
	}
	return "", "", false
}

// parseVFSFilePath parses a VFS file path and extracts the server name and optional tool name.
// Besides servers/<server>.pyi and servers/<server>/<tool>.pyi it accepts the callable form
// <server>.<tool> and the spellings normalizeVFSPath strips. servers lists the connected server
// names, used to keep dotted server names whole.
func parseVFSFilePath(fileName string, servers []string, profile *Profile) (serverName, toolName string, isToolLevel bool) {
	return parseVFSBasePath(normalizeVFSPath(fileName, servers, profile), servers)
}

// parseVFSBasePath parses a path already stripped of its decorations, see parseVFSFilePath.
func parseVFSBasePath(basePath string, servers []string) (serverName, toolName string, isToolLevel bool) {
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
	if server, tool, ok := splitDottedToolReference(basePath, servers); ok {
		return server, tool, true
	}
	return basePath, "", false
}
