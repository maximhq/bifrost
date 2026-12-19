//go:build !tinygo && !wasm

package mcp

import (
	"context"
	"sync"
	"time"

	"github.com/mark3labs/mcp-go/client"
	"github.com/maximhq/bifrost/core/mcp/internal/codemodepin"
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

	Language schemas.CodeModeLanguage // the language scripts are written in; empty keeps the current language
}

// CodeModeConfigHolder is implemented by a CodeMode that keeps its configuration as one
// immutable record, published atomically. A request pins the record it was first offered the
// code mode tools under (see PinnedCodeModeConfig), and every later step of that request (the
// tool texts, the hints and the nested tool calls) reads the pinned record, so a configuration
// change mid-request is seen by the next request, never half-way through this one. The pin lives
// as long as the request's BifrostContext, so a Go SDK caller that reuses one context keeps the
// first record it pinned.
type CodeModeConfigHolder interface {
	// CodeModeConfig returns a copy of the current record, every field set, which shares
	// nothing with the record the CodeMode runs.
	CodeModeConfig() *CodeModeConfig

	// SetCodeModeConfig replaces the whole record. It refuses a record whose language has no
	// engine, or whose limits are invalid, and keeps the current one.
	SetCodeModeConfig(config *CodeModeConfig) error

	// GetToolsFor returns the code mode tools as config describes them.
	GetToolsFor(config *CodeModeConfig) []schemas.ChatTool
}

// MergeCodeModeConfig returns a new record holding base with every field update sets: a zero
// field in update keeps base's value, and a field neither sets takes its default. Neither
// argument is modified, and limits are copied, so the result shares nothing with them. Limits
// are taken as given; the caller validates them.
func MergeCodeModeConfig(base, update *CodeModeConfig) *CodeModeConfig {
	merged := CodeModeConfig{}
	if base != nil {
		merged = *base
	}
	if update != nil {
		if update.BindingLevel != "" {
			merged.BindingLevel = update.BindingLevel
		}
		if update.ToolExecutionTimeout > 0 {
			merged.ToolExecutionTimeout = update.ToolExecutionTimeout
		}
		if update.Limits != nil {
			merged.Limits = update.Limits
		}
		if update.Language != "" {
			merged.Language = update.Language
		}
	}
	if merged.BindingLevel == "" {
		merged.BindingLevel = schemas.CodeModeBindingLevelServer
	}
	if merged.ToolExecutionTimeout <= 0 {
		merged.ToolExecutionTimeout = schemas.DefaultToolExecutionTimeout
	}
	limits := schemas.MCPCodeModeLimits{}
	if merged.Limits != nil {
		limits = *merged.Limits
	}
	limits = limits.WithDefaults()
	merged.Limits = &limits
	if merged.Language == "" {
		merged.Language = schemas.CodeModeLanguageStarlark
	}
	return &merged
}

// clone returns a copy of c that shares nothing with it, Limits included.
func (c *CodeModeConfig) clone() *CodeModeConfig {
	if c == nil {
		return nil
	}
	copied := *c
	if c.Limits != nil {
		limits := *c.Limits
		copied.Limits = &limits
	}
	return &copied
}

// codeModeBindingsKey keys an unattended executeToolCode call's approved bindings in the context's trusted store,
// which Value, GetUserValues and parent-context copies never expose; the unexported type keeps plugins out.
type codeModeBindingsKey struct{}

// pinCodeModeBindings stores a copy of bindings on ctx for the run the agent loop approved.
func pinCodeModeBindings(ctx *schemas.BifrostContext, bindings map[string][]string) {
	ctx.SetTrustedValue(codeModeBindingsKey{}, copyBindings(bindings))
}

// PinnedCodeModeBindings returns a copy of the bindings (server name -> raw tool names) the agent loop approved
// the unattended JavaScript executeToolCode call on ctx with; a run binds exactly these.
func PinnedCodeModeBindings(ctx context.Context) (map[string][]string, bool) {
	bc, ok := ctx.(*schemas.BifrostContext)
	if !ok || bc == nil {
		return nil, false
	}
	bindings, ok := bc.TrustedValue(codeModeBindingsKey{}).(map[string][]string)
	if !ok {
		return nil, false
	}
	return copyBindings(bindings), true
}

// copyBindings returns a copy of bindings that shares nothing with it.
func copyBindings(bindings map[string][]string) map[string][]string {
	copied := make(map[string][]string, len(bindings))
	for server, tools := range bindings {
		copied[server] = append([]string(nil), tools...)
	}
	return copied
}

// PinnedCodeModeConfig returns a copy of the code mode record the request on ctx pinned, nil
// when it has not pinned one yet. Changing the copy changes neither the pin nor any record.
// The pin is kept in the context's trusted store (codemodepin), which Value, GetUserValues and
// the parent-context copies never expose.
//
// The pin lives as long as ctx: a Go SDK caller that reuses one BifrostContext for several
// requests keeps its first record, and a configuration change reaches it only through a new
// context.
func PinnedCodeModeConfig(ctx context.Context) *CodeModeConfig {
	pinned, _ := codemodepin.Pinned(ctx).(*CodeModeConfig)
	return pinned.clone()
}

// pinCodeModeConfig returns the record the request on ctx pinned, pinning current()'s record
// first when it pinned none; current is called only then. The first pin wins for the rest of
// the request. The record returned is the pin itself, shared by every reader of the request:
// the caller must not modify it.
func pinCodeModeConfig(ctx *schemas.BifrostContext, current func() *CodeModeConfig) *CodeModeConfig {
	if ctx == nil {
		return current()
	}
	if pinned, _ := codemodepin.Pinned(ctx).(*CodeModeConfig); pinned != nil {
		return pinned
	}
	record := current()
	if record == nil {
		return nil
	}
	pinned, _ := codemodepin.Pin(ctx, record).(*CodeModeConfig)
	return pinned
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
	// succeeded, and whether ctx's deadline ran out during recovery. timeout is the call's own
	// tool execution timeout, from the record the request pinned. Optional.
	RecoverToolCall func(ctx *schemas.BifrostContext, state *schemas.MCPClientState, conn *client.Client, toolName string, callErr error, timeout time.Duration, retry func(context.Context, *client.Client, *schemas.ChatTool) error) (bool, bool)
}

// DefaultCodeModeConfig returns the default configuration for CodeMode.
func DefaultCodeModeConfig() *CodeModeConfig {
	return &CodeModeConfig{
		BindingLevel:         schemas.CodeModeBindingLevelServer,
		ToolExecutionTimeout: schemas.DefaultToolExecutionTimeout,
		Language:             schemas.CodeModeLanguageStarlark,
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
