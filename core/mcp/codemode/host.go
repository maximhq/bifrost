//go:build !tinygo && !wasm

package codemode

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mark3labs/mcp-go/client"
	"github.com/maximhq/bifrost/core/mcp"
	"github.com/maximhq/bifrost/core/mcp/internal/codemodepin"
	"github.com/maximhq/bifrost/core/schemas"
)

// Host implements the CodeMode interface for the built-in languages. It owns everything that is
// not language-specific (the four code mode tools, the virtual stub files, the bindings and the
// nested tool calls) and runs scripts through an Engine.
type Host struct {
	config   atomic.Pointer[mcp.CodeModeConfig] // one immutable record, every field set, replaced whole under configMu
	configMu sync.Mutex

	// Dependencies
	clientManager         mcp.ClientManager
	fetchNewRequestIDFunc func(ctx *schemas.BifrostContext) string
	credStore             schemas.MCPCredentialStore
	recoverToolCall       func(ctx *schemas.BifrostContext, state *schemas.MCPClientState, conn *client.Client, toolName string, callErr error, timeout time.Duration, retry func(context.Context, *client.Client, *schemas.ChatTool) error) (bool, bool)

	engines  map[schemas.CodeModeLanguage]Engine // run the scripts, one per language
	fallback Engine                              // the first engine registered

	// Logger for this instance
	logger schemas.Logger

	// Mutex for protecting logs during concurrent execution
	logMu sync.Mutex
}

// New creates a code mode that runs scripts with the engine of the configured language.
//
// Parameters:
//   - config: Configuration for the code mode (binding level, timeouts, limits, language). Can be nil for defaults.
//   - logger: Logger instance for this code mode. Can be nil.
//   - engines: The engines the code mode may use, one per language; at least one. A configured
//     language with no engine falls back to the first engine, with a warning.
//
// Returns:
//   - *Host: A new code mode instance
//
// Note: Dependencies must be set via SetDependencies before the CodeMode can execute tools.
// This allows the CodeMode to be created before the MCPManager, avoiding circular dependencies.
func New(config *mcp.CodeModeConfig, logger schemas.Logger, engines ...Engine) *Host {
	if logger == nil {
		logger = defaultLogger
	}

	s := &Host{
		engines: make(map[schemas.CodeModeLanguage]Engine, len(engines)),
		logger:  logger,
	}
	for _, engine := range engines {
		if engine == nil {
			continue
		}
		if s.fallback == nil {
			s.fallback = engine
		}
		s.engines[engine.Language()] = engine
	}

	record := mcp.MergeCodeModeConfig(mcp.DefaultCodeModeConfig(), config)
	if config != nil && config.Limits != nil {
		if err := config.Limits.Validate(); err != nil {
			s.logger.Warn("%s ignoring invalid code mode limits: %v", mcp.CodeModeLogPrefix, err)
			record.Limits = mcp.DefaultCodeModeConfig().Limits
			record = mcp.MergeCodeModeConfig(record, nil)
		}
	}
	if _, ok := s.engines[record.Language]; !ok && s.fallback != nil {
		s.logger.Warn("%s %s code mode is not available in this build, using %s", mcp.CodeModeLogPrefix, record.Language, s.fallback.Language())
		record.Language = s.fallback.Language()
	}
	s.config.Store(record)

	s.logger.Info("%s %s code mode initialized with binding level: %s, timeout: %v",
		mcp.CodeModeLogPrefix, record.Language, record.BindingLevel, record.ToolExecutionTimeout)

	return s
}

// SetDependencies sets the dependencies required for code execution.
// This must be called after the MCPManager is created, as the dependencies
// include the ClientManager (which is the MCPManager itself).
func (s *Host) SetDependencies(deps *mcp.CodeModeDependencies) {
	if deps != nil {
		s.clientManager = deps.ClientManager
		s.fetchNewRequestIDFunc = deps.FetchNewRequestIDFunc
		s.credStore = deps.CredentialStore
		s.recoverToolCall = deps.RecoverToolCall
	}
}

// GetTools returns the code mode meta-tools as the current record describes them.
// These tools allow LLMs to discover, read, and execute code against MCP servers.
func (s *Host) GetTools() []schemas.ChatTool {
	return s.GetToolsFor(s.current())
}

// GetToolsFor returns the code mode meta-tools in config's language and at its binding level.
func (s *Host) GetToolsFor(config *mcp.CodeModeConfig) []schemas.ChatTool {
	if config == nil {
		config = s.current()
	}
	texts := s.engineFor(config).Profile().Texts(config.BindingLevel)
	return []schemas.ChatTool{
		s.createListToolFilesTool(texts),
		s.createReadToolFileTool(texts),
		s.createGetToolDocsTool(),
		s.createExecuteToolCodeTool(texts),
	}
}

// ExecuteTool handles a code mode tool call.
// It dispatches to the appropriate handler based on the tool name.
//
// Parameters:
//   - ctx: Context for tool execution
//   - toolCall: The tool call to execute
//
// Returns:
//   - *schemas.ChatMessage: The tool response message
//   - error: Any error that occurred during execution
func (s *Host) ExecuteTool(ctx *schemas.BifrostContext, toolCall schemas.ChatAssistantMessageToolCall) (*schemas.ChatMessage, error) {
	if toolCall.Function.Name == nil {
		return nil, fmt.Errorf("tool call missing function name")
	}

	toolName := *toolCall.Function.Name

	switch toolName {
	case mcp.ToolTypeListToolFiles:
		return s.handleListToolFiles(ctx, toolCall)
	case mcp.ToolTypeReadToolFile:
		return s.handleReadToolFile(ctx, toolCall)
	case mcp.ToolTypeGetToolDocs:
		return s.handleGetToolDocs(ctx, toolCall)
	case mcp.ToolTypeExecuteToolCode:
		return s.handleExecuteToolCode(ctx, toolCall)
	default:
		return nil, fmt.Errorf("unknown code mode tool: %s", toolName)
	}
}

// CallExample writes a call to a server's tool in the language of the record ctx pinned (see
// mcp.CodeModeCallExampler).
func (s *Host) CallExample(ctx context.Context, server, tool string) string {
	return s.engineFor(s.configFor(ctx)).Profile().CallExample(server, tool)
}

// IsCodeModeTool returns true if the given tool name is a code mode tool.
func (s *Host) IsCodeModeTool(toolName string) bool {
	return mcp.IsCodeModeTool(toolName)
}

// GetBindingLevel returns the current code mode binding level.
func (s *Host) GetBindingLevel() schemas.CodeModeBindingLevel {
	return s.current().BindingLevel
}

// CodeModeConfig returns a copy of the current record, which shares nothing with the record the
// host runs: changing it changes no request.
func (s *Host) CodeModeConfig() *mcp.CodeModeConfig {
	return mcp.MergeCodeModeConfig(s.current(), nil)
}

// current returns the current record itself. It is never modified, a change publishing a new
// one, and is shared by every request that reads it: only this package reads it, and never
// changes it.
func (s *Host) current() *mcp.CodeModeConfig {
	return s.config.Load()
}

// configFor returns the record the request on ctx pinned, or the current record when it pinned
// none: either is shared and read only.
func (s *Host) configFor(ctx context.Context) *mcp.CodeModeConfig {
	if pinned, _ := codemodepin.Pinned(ctx).(*mcp.CodeModeConfig); pinned != nil {
		return pinned
	}
	return s.current()
}

// engineFor returns the engine of config's language. A record only names a language with an
// engine (see SetCodeModeConfig and New), so the fallback serves only a hand-built record.
func (s *Host) engineFor(config *mcp.CodeModeConfig) Engine {
	if engine, ok := s.engines[config.Language]; ok {
		return engine
	}
	return s.fallback
}

// SetCodeModeConfig replaces the whole record: a zero field takes its default. It refuses a
// language with no engine and invalid limits, and keeps the current record.
func (s *Host) SetCodeModeConfig(config *mcp.CodeModeConfig) error {
	if config == nil {
		return nil
	}
	if config.Limits != nil {
		if err := config.Limits.Validate(); err != nil {
			return err
		}
	}
	record := mcp.MergeCodeModeConfig(nil, config)
	if _, ok := s.engines[record.Language]; !ok {
		return fmt.Errorf("%s code mode is not available in this build", record.Language)
	}
	s.configMu.Lock()
	s.config.Store(record)
	s.configMu.Unlock()
	s.logger.Info("%s code mode configuration replaced: language=%s, binding level=%s, timeout=%v",
		mcp.CodeModeLogPrefix, record.Language, record.BindingLevel, record.ToolExecutionTimeout)
	return nil
}

// UpdateConfig merges the fields config sets onto the current record and publishes the result
// as one new record. Invalid limits and a language with no engine are ignored, with a warning,
// and the rest of config still applies.
func (s *Host) UpdateConfig(config *mcp.CodeModeConfig) {
	if config == nil {
		return
	}

	update := *config
	if update.Limits != nil {
		if err := update.Limits.Validate(); err != nil {
			s.logger.Warn("%s ignoring invalid code mode limits: %v", mcp.CodeModeLogPrefix, err)
			update.Limits = nil
		}
	}
	if update.Language != "" {
		if _, ok := s.engines[update.Language]; !ok {
			s.logger.Warn("%s ignoring code mode language %s: it is not available in this build", mcp.CodeModeLogPrefix, update.Language)
			update.Language = ""
		}
	}

	s.configMu.Lock()
	record := mcp.MergeCodeModeConfig(s.config.Load(), &update)
	s.config.Store(record)
	s.configMu.Unlock()

	s.logger.Info("%s code mode configuration updated: binding level=%s, timeout=%v",
		mcp.CodeModeLogPrefix, config.BindingLevel, config.ToolExecutionTimeout)
}
