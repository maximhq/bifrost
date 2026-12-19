//go:build !tinygo && !wasm

package mcp

import (
	"context"
	"sync"
	"time"

	"github.com/mark3labs/mcp-go/client"
	"github.com/maximhq/bifrost/core/schemas"
)

// CodeMode tool type constants
const (
	ToolTypeListToolFiles   string = "listToolFiles"
	ToolTypeReadToolFile    string = "readToolFile"
	ToolTypeGetToolDocs     string = "getToolDocs"
	ToolTypeExecuteToolCode string = "executeToolCode"
)

// CodeModeLogPrefix is the log prefix for code mode operations
const CodeModeLogPrefix = "[CODE MODE]"

// CodeMode defines the interface for code execution environments.
// Implementations can provide different interpreters (Starlark, Lua, JavaScript, etc.)
// while maintaining the same tool interface for the ToolsManager.
type CodeMode interface {
	// GetTools returns the code mode meta-tools (listToolFiles, readToolFile, getToolDocs, executeToolCode)
	// These tools are added to the available tools when a code mode client is connected.
	GetTools() []schemas.ChatTool

	// ExecuteTool handles a code mode tool call by name.
	// Returns the response message and any error that occurred.
	ExecuteTool(ctx *schemas.BifrostContext, toolCall schemas.ChatAssistantMessageToolCall) (*schemas.ChatMessage, error)

	// IsCodeModeTool returns true if the given tool name is a code mode tool.
	IsCodeModeTool(toolName string) bool

	// GetBindingLevel returns the current code mode binding level (server or tool).
	GetBindingLevel() schemas.CodeModeBindingLevel

	// UpdateConfig updates the code mode configuration atomically.
	UpdateConfig(config *CodeModeConfig)

	// SetDependencies sets the dependencies required for code execution.
	// This is called by MCPManager after construction to inject the dependencies
	// (ClientManager, plugin pipeline, etc.) that weren't available at CodeMode creation time.
	SetDependencies(deps *CodeModeDependencies)
}

// CodeModeCallExampler is implemented by a CodeMode that writes a call to a server's tool in its
// own language, e.g. "result = github.create_issue(...)". The agent loop uses it in the hint that
// answers a code mode server called as a tool; a CodeMode without it gets the Starlark form.
type CodeModeCallExampler interface {
	CallExample(ctx context.Context, server, tool string) string
}

// CodeModeConfig holds the configuration for a CodeMode implementation.
type CodeModeConfig struct {
	// BindingLevel controls how tools are exposed in the VFS: "server" or "tool"
	BindingLevel schemas.CodeModeBindingLevel

	// ToolExecutionTimeout is the maximum time allowed for tool execution
	ToolExecutionTimeout time.Duration

	// Limits bounds each execution; nil keeps the current limits
	Limits *schemas.MCPCodeModeLimits
}

// CodeModeDependencies holds the dependencies required by CodeMode implementations.
type CodeModeDependencies struct {
	// ClientManager provides access to MCP clients and their tools
	ClientManager ClientManager

	// FetchNewRequestIDFunc generates unique request IDs for nested tool calls
	FetchNewRequestIDFunc func(ctx *schemas.BifrostContext) string

	// LogMutex protects concurrent access to logs during code execution
	LogMutex *sync.Mutex

	// CredentialStore resolves per-call credentials (Bearer tokens, headers)
	// and signals whether a client requires an ephemeral upstream connection.
	CredentialStore schemas.MCPCredentialStore

	// RecoverToolCall reacts to a failed upstream tool call the way a direct
	// tool call does: on a clean auth rejection or a dead session it reconnects
	// the client and, when the tool is safe to retry, runs retry once on the
	// fresh connection, with the tool as the reconnected client's discovery
	// describes it. It returns (recovered, budgetExhausted): whether the retry
	// succeeded, and whether ctx's deadline ran out during recovery. Optional.
	RecoverToolCall func(ctx *schemas.BifrostContext, state *schemas.MCPClientState, conn *client.Client, toolName string, callErr error, retry func(context.Context, *client.Client, *schemas.ChatTool) error) (bool, bool)
}

// DefaultCodeModeConfig returns the default configuration for CodeMode.
func DefaultCodeModeConfig() *CodeModeConfig {
	return &CodeModeConfig{
		BindingLevel:         schemas.CodeModeBindingLevelServer,
		ToolExecutionTimeout: schemas.DefaultToolExecutionTimeout,
	}
}

// codeModeToolNames is a set of all code mode tool names for fast lookup
var codeModeToolNames = map[string]bool{
	ToolTypeListToolFiles:   true,
	ToolTypeReadToolFile:    true,
	ToolTypeGetToolDocs:     true,
	ToolTypeExecuteToolCode: true,
}

// IsCodeModeTool returns true if the given tool name is a code mode tool.
// This is a package-level helper function.
func IsCodeModeTool(toolName string) bool {
	return codeModeToolNames[toolName]
}

// toolCallInfo represents a tool call extracted from code.
// Used for validating tool calls before auto-execution in agent mode.
type toolCallInfo struct {
	serverName string
	toolName   string
}
