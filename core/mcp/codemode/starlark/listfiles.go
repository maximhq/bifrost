//go:build !tinygo && !wasm

package starlark

import (
	"context"
	"slices"
	"strings"

	codemcp "github.com/maximhq/bifrost/core/mcp"
	"github.com/maximhq/bifrost/core/mcp/codemode"
	"github.com/maximhq/bifrost/core/schemas"
)

// createListToolFilesTool creates the listToolFiles tool definition for code mode.
// This tool lists the virtual stub files of the connected MCP servers in the profile's
// language; the description follows the configured CodeModeBindingLevel.
func (s *StarlarkCodeMode) createListToolFilesTool(texts codemode.ToolTexts) schemas.ChatTool {
	description := texts.ListToolFiles

	return schemas.ChatTool{
		Type: schemas.ChatToolTypeFunction,
		Function: &schemas.ChatToolFunction{
			Name:        codemcp.ToolTypeListToolFiles,
			Description: schemas.Ptr(description),
			Parameters: &schemas.ToolFunctionParameters{
				Type:       "object",
				Properties: schemas.NewOrderedMap(),
				Required:   []string{},
			},
		},
	}
}

// handleListToolFiles handles the listToolFiles tool call.
// It builds a tree structure listing all virtual stub files available for code mode clients.
func (s *StarlarkCodeMode) handleListToolFiles(ctx context.Context, toolCall schemas.ChatAssistantMessageToolCall) (*schemas.ChatMessage, error) {
	profile := s.engine.Profile()
	availableToolsPerClient := s.clientManager.GetToolPerClient(codemcp.WithModelToolsOnly(ctx))

	if len(availableToolsPerClient) == 0 {
		responseText := "No servers are currently connected. There are no virtual " + profile.StubExtension + " files available. " +
			"Please ensure servers are connected before using this tool."
		return createToolResponseMessage(toolCall, responseText, false), nil
	}

	// Get the code mode binding level
	bindingLevel := s.GetBindingLevel()

	// Build file list based on binding level
	var files []string
	var serversWithInstructions []string
	codeModeServerCount := 0

	for clientName, tools := range availableToolsPerClient {
		client := s.clientManager.GetClientByName(clientName)
		if client == nil {
			s.logger.Warn("%s Client %s not found, skipping", codemcp.CodeModeLogPrefix, clientName)
			continue
		}
		if !client.ExecutionConfig.CodeModeFor(ctx) {
			continue
		}
		codeModeServerCount++
		if s.clientManager.GetInstructionsForClient(ctx, client.ExecutionConfig.ID) != "" {
			serversWithInstructions = append(serversWithInstructions, clientName)
		}

		if bindingLevel == schemas.CodeModeBindingLevelServer {
			// Server-level: one file per server
			files = append(files, "servers/"+clientName+profile.StubExtension)
		} else {
			// Tool-level: one file per tool
			names := callableChatToolNames(clientName, tools)
			for _, tool := range tools {
				if tool.Function != nil && tool.Function.Name != "" {
					toolName := names[tool.Function.Name]
					if err := validateNormalizedToolName(toolName); err != nil {
						s.logger.Warn("%s Skipping tool '%s' from client '%s': %v", codemcp.CodeModeLogPrefix, tool.Function.Name, clientName, err)
						continue
					}
					toolFileName := "servers/" + clientName + "/" + toolName + profile.StubExtension
					files = append(files, toolFileName)
				}
			}
		}
	}

	if codeModeServerCount == 0 {
		responseText := "Servers are connected but none are configured for code mode. " +
			"There are no virtual " + profile.StubExtension + " files available."
		return createToolResponseMessage(toolCall, responseText, false), nil
	}

	// Build tree structure from file list
	slices.Sort(serversWithInstructions)
	responseText := buildListToolFilesResponse(profile, files, bindingLevel, serversWithInstructions)
	return createToolResponseMessage(toolCall, fencedText(strings.TrimRight(responseText, "\n"), "text"), false), nil
}

// The listing header's text after each line's comment prefix (and around the stub extension).
const (
	listWorkflowLine       = " Workflow: listToolFiles -> readToolFile -> (optional) getToolDocs -> executeToolCode\n"
	listReadServerHead     = " Read the server "
	listReadServerTail     = " file before executeToolCode to confirm exact tool names and parameters.\n"
	listToolNamesLine      = " Filenames below use the exact canonical tool identifiers available in executeToolCode.\n"
	listStillReadLine      = " Still call readToolFile before executeToolCode to confirm parameters and return shape.\n"
	listInstructionsHead   = " Servers with their own usage instructions: "
	listInstructionsMiddle = ". Read their "
	listInstructionsTail   = " before calling their tools.\n"
)

// buildListToolFilesResponse renders the listing: a commented header in profile's language, then
// the file tree.
func buildListToolFilesResponse(profile *codemode.Profile, files []string, bindingLevel schemas.CodeModeBindingLevel, serversWithInstructions []string) string {
	tree := buildVFSTree(files)
	if tree == "" {
		return ""
	}

	// The header is written straight into one buffer sized for it: its lines are constant text
	// after the profile's comment prefix, so nothing is built per line.
	prefix, ext := profile.CommentPrefix, profile.StubExtension
	size := len(prefix) + len(listWorkflowLine) + 1 + len(tree)
	if bindingLevel == schemas.CodeModeBindingLevelServer {
		size += len(prefix) + len(listReadServerHead) + len(ext) + len(listReadServerTail)
	} else {
		size += 2*len(prefix) + len(listToolNamesLine) + len(listStillReadLine)
	}
	if len(serversWithInstructions) > 0 {
		size += len(prefix) + len(listInstructionsHead) + len(listInstructionsMiddle) + len(ext) + len(listInstructionsTail)
		for i, name := range serversWithInstructions {
			size += len(name) + min(i, 1)*2
		}
	}
	var sb strings.Builder
	sb.Grow(size)
	sb.WriteString(prefix)
	sb.WriteString(listWorkflowLine)
	if bindingLevel == schemas.CodeModeBindingLevelServer {
		sb.WriteString(prefix)
		sb.WriteString(listReadServerHead)
		sb.WriteString(ext)
		sb.WriteString(listReadServerTail)
	} else {
		sb.WriteString(prefix)
		sb.WriteString(listToolNamesLine)
		sb.WriteString(prefix)
		sb.WriteString(listStillReadLine)
	}
	// A pointer, not the prose: this listing is an index, so the text stays in the stub.
	if len(serversWithInstructions) > 0 {
		sb.WriteString(prefix)
		sb.WriteString(listInstructionsHead)
		for i, name := range serversWithInstructions {
			if i > 0 {
				sb.WriteString(", ")
			}
			sb.WriteString(name)
		}
		sb.WriteString(listInstructionsMiddle)
		sb.WriteString(ext)
		sb.WriteString(listInstructionsTail)
	}
	sb.WriteByte('\n')
	sb.WriteString(tree)
	return sb.String()
}

// VFS tree node structure for building hierarchical file structure
type treeNode struct {
	isDirectory bool
	children    map[string]*treeNode
}

// buildVFSTree creates a hierarchical tree structure from a flat list of file paths.
func buildVFSTree(files []string) string {
	if len(files) == 0 {
		return ""
	}

	root := &treeNode{
		isDirectory: true,
		children:    make(map[string]*treeNode),
	}

	// Parse all files and build tree structure
	for _, file := range files {
		parts := strings.Split(file, "/")
		current := root

		// Create all intermediate directories and final file
		for i, part := range parts {
			if _, exists := current.children[part]; !exists {
				current.children[part] = &treeNode{
					isDirectory: i < len(parts)-1, // Last part is file, not directory
					children:    make(map[string]*treeNode),
				}
			}
			current = current.children[part]
		}
	}

	// Render tree structure with proper indentation
	var lines []string
	renderTreeNode(root, "", &lines, true)

	return strings.Join(lines, "\n")
}

// renderTreeNode recursively renders a tree node and its children with proper indentation.
func renderTreeNode(node *treeNode, indent string, lines *[]string, isRoot bool) {
	// Get sorted keys for consistent output
	var keys []string
	for key := range node.children {
		keys = append(keys, key)
	}

	// Simple bubble sort for small lists (good enough for this use case)
	for i := 0; i < len(keys); i++ {
		for j := i + 1; j < len(keys); j++ {
			if keys[j] < keys[i] {
				keys[i], keys[j] = keys[j], keys[i]
			}
		}
	}

	for _, key := range keys {
		child := node.children[key]

		// Format the line
		var line string
		if isRoot {
			// Root level - no indentation
			if child.isDirectory {
				line = key + "/"
			} else {
				line = key
			}
		} else {
			// Non-root levels - add indentation
			if child.isDirectory {
				line = indent + key + "/"
			} else {
				line = indent + key
			}
		}

		*lines = append(*lines, line)

		// Recurse into children
		if child.isDirectory && len(child.children) > 0 {
			var nextIndent string
			if isRoot {
				nextIndent = "  "
			} else {
				nextIndent = indent + "  "
			}
			renderTreeNode(child, nextIndent, lines, false)
		}
	}
}
