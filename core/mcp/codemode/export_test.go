//go:build !tinygo && !wasm

package codemode

import (
	"context"
	"time"

	codemcp "github.com/maximhq/bifrost/core/mcp"
	"github.com/maximhq/bifrost/core/schemas"
)

// The host's internals, for the tests that run it with an engine from another package.
var (
	ExtractTextFromMCPResponse        = extractTextFromMCPResponse
	ExtractResultFromChatMessage      = extractResultFromChatMessage
	ExtractResultFromResponsesMessage = extractResultFromResponsesMessage
	DecodeToolResult                  = decodeToolResult
	CreateToolResponseMessage         = createToolResponseMessage
	FencedText                        = fencedText
	MatchesToolReference              = matchesToolReference
	GetCanonicalToolName              = getCanonicalToolName
	TruncateDiagnostic                = truncateDiagnostic
	ChargeToolResult                  = chargeToolResult
)

// PublicCallErrorForTest runs the host's rule for what an engine receives of a failed call.
func (s *Host) PublicCallErrorForTest(ctx context.Context, server, tool string, err error) error {
	return s.publicCallError(ctx, ToolCall{Server: server, Tool: tool}, err)
}

// ClientManagerForTest returns the client manager the host reads tools and clients from.
func (s *Host) ClientManagerForTest() codemcp.ClientManager { return s.clientManager }

// SetClientManagerForTest replaces the client manager and nothing else.
func (s *Host) SetClientManagerForTest(manager codemcp.ClientManager) { s.clientManager = manager }

// StoreToolExecutionTimeoutForTest sets the execution timeout on the current record.
func (s *Host) StoreToolExecutionTimeoutForTest(timeout time.Duration) {
	s.UpdateConfig(&codemcp.CodeModeConfig{ToolExecutionTimeout: timeout})
}

// HandleListToolFiles runs the listToolFiles handler.
func (s *Host) HandleListToolFiles(ctx context.Context, toolCall schemas.ChatAssistantMessageToolCall) (*schemas.ChatMessage, error) {
	return s.handleListToolFiles(ctx, toolCall)
}

// HandleReadToolFile runs the readToolFile handler.
func (s *Host) HandleReadToolFile(ctx context.Context, toolCall schemas.ChatAssistantMessageToolCall) (*schemas.ChatMessage, error) {
	return s.handleReadToolFile(ctx, toolCall)
}

// HandleGetToolDocs runs the getToolDocs handler.
func (s *Host) HandleGetToolDocs(ctx context.Context, toolCall schemas.ChatAssistantMessageToolCall) (*schemas.ChatMessage, error) {
	return s.handleGetToolDocs(ctx, toolCall)
}

// HandleExecuteToolCode runs the executeToolCode handler.
func (s *Host) HandleExecuteToolCode(ctx *schemas.BifrostContext, toolCall schemas.ChatAssistantMessageToolCall) (*schemas.ChatMessage, error) {
	return s.handleExecuteToolCode(ctx, toolCall)
}

// ExecuteCode runs code the way executeToolCode does, without formatting the reply.
func (s *Host) ExecuteCode(ctx *schemas.BifrostContext, code string) Result {
	return s.executeCode(ctx, code)
}
