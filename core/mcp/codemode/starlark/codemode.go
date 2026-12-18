//go:build !tinygo && !wasm

// Package starlark provides the Starlark code mode engine: model-written scripts run in a
// Starlark sandbox and tools are documented as Python stubs. Starlark is a Python-like
// language designed for configuration and embedded scripting.
// See https://github.com/google/starlark-go for more information.
package starlark

import (
	"github.com/maximhq/bifrost/core/mcp"
	"github.com/maximhq/bifrost/core/mcp/codemode"
	"github.com/maximhq/bifrost/core/schemas"
)

// StarlarkCodeMode is the code mode host running the Starlark engine.
type StarlarkCodeMode = codemode.Host

// The execution types are shared by every code mode language; these names keep the ones this
// package has always exported.
type (
	ExecutionResult      = codemode.Result
	ExecutionError       = codemode.ExecutionError
	ExecutionErrorType   = codemode.ExecutionErrorType
	ExecutionEnvironment = codemode.ExecutionEnvironment
)

const (
	ExecutionErrorTypeCompile = codemode.ExecutionErrorTypeCompile
	ExecutionErrorTypeSyntax  = codemode.ExecutionErrorTypeSyntax
	ExecutionErrorTypeRuntime = codemode.ExecutionErrorTypeRuntime
)

// NewStarlarkCodeMode creates a Starlark-based CodeMode implementation.
//
// Parameters:
//   - config: Configuration for the code mode (binding level, timeouts). Can be nil for defaults.
//   - logger: Logger instance for this code mode. Can be nil.
//
// Returns:
//   - *StarlarkCodeMode: A new Starlark code mode instance
//
// Note: Dependencies must be set via SetDependencies before the CodeMode can execute tools.
// This allows the CodeMode to be created before the MCPManager, avoiding circular dependencies.
func NewStarlarkCodeMode(config *mcp.CodeModeConfig, logger schemas.Logger) *StarlarkCodeMode {
	return codemode.New(config, logger, Engine())
}
