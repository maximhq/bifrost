//go:build !tinygo && !wasm

// Package codemode holds what every code mode language shares: the Engine interface a
// language implements to run model-written scripts, and the types a run reports.
package codemode

import (
	"context"
	"errors"
	"fmt"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/maximhq/bifrost/core/schemas"
)

// Engine runs code mode scripts written in one language. An engine holds no state between
// runs: everything a run needs arrives in Run, and nothing it builds outlives the call.
type Engine interface {
	// Language names the language the engine runs.
	Language() schemas.CodeModeLanguage

	// Profile returns how the language presents itself to the model. It is the same, and
	// unmodified, for the engine's whole life.
	Profile() *Profile

	// Run evaluates one script and reports what it produced. It returns when the script
	// ends, fails, exceeds a limit or ctx is done, and never panics into the caller.
	Run(ctx context.Context, run Run) Result
}

// Run is one script execution handed to an Engine.
type Run struct {
	Source   string                    // the script, already trimmed and checked against MaxSourceBytes
	Limits   schemas.MCPCodeModeLimits // per-execution limits, defaults applied
	Bindings map[string][]string       // server name -> raw tool names the script may call
	Call     ToolCaller                // runs a nested tool call; nil binds no tool
	Logger   schemas.Logger            // receives diagnostics never shown to the model; nil discards them
}

// ToolCall is one nested tool call a script makes.
type ToolCall struct {
	Server string                 // the server the script called
	Tool   string                 // the raw tool name the callable name stands for
	Args   map[string]interface{} // the arguments, converted to Go values
	Log    func(string)           // appends a best-effort tool diagnostic to the run's logs
	Charge Budget                 // charges a tool result's bytes to the run's memory budget; nil charges nothing
}

// Budget is what a run charges the bytes of its tool results to. It is an interface rather than
// a function so an engine can hand over a pointer it already holds, at no cost per call.
type Budget interface {
	// Charge charges size bytes, failing when the run's budget is spent.
	Charge(size int) error
}

// JSONText is a tool result the host hands over as JSON text, already bounded by
// max_value_bytes, to an engine that decodes it itself (see JSONTextEngine), so the host builds
// no Go value graph for it.
type JSONText string

// JSONTextEngine is an Engine that takes a JSON tool result as JSONText rather than as decoded
// Go values. The host checks for it once per run.
type JSONTextEngine interface {
	TakesJSONText() bool
}

// UpstreamError is a nested call the host could not complete (upstream failure, timeout, lost session).
// Error is the full diagnostic; Public is what a model may be shown, with no server-supplied text.
type UpstreamError struct {
	Server, Tool string
	Public       string // the public reason: Bifrost's own words, never the upstream's
	Cause        error
	connect      bool // the connection could not be set up: Error is the cause's own text
}

// Error returns the full diagnostic, the upstream's own text included.
func (e *UpstreamError) Error() string {
	if e.connect {
		return e.Cause.Error()
	}
	return fmt.Sprintf("tool call failed for %s.%s: %v", e.Server, e.Tool, e.Cause)
}

// PublicMessage returns the message a model may see.
func (e *UpstreamError) PublicMessage() string {
	return fmt.Sprintf("tool call failed for %s.%s: %s", e.Server, e.Tool, e.Public)
}

// Unwrap returns the cause.
func (e *UpstreamError) Unwrap() error { return e.Cause }

// PublicError is a nested call refused for a reason the model may see as it is: an authorization or
// unattended-run refusal, an unbound server, or a plugin's own words for a call its hook refused, or whose
// successful result it turned into an error.
type PublicError struct {
	Message string
	Cause   error
}

// Error returns the public reason.
func (e *PublicError) Error() string { return e.Message }

// Unwrap returns the cause.
func (e *PublicError) Unwrap() error { return e.Cause }

// HostError is a nested call the host could not complete, as every engine receives it: Error is
// the public reason a model may see, the same in every language (an upstream failure's public
// reason, or only that the call failed), and Unwrap gives the cause, whose own text goes to the
// debug log only.
type HostError struct {
	Message string
	Cause   error
}

// Error returns the public reason.
func (e *HostError) Error() string { return e.Message }

// Unwrap returns the cause.
func (e *HostError) Unwrap() error { return e.Cause }

// ToolReportedError is a result whose text reports a failure ("Error: ...") without the protocol's
// error flag: the tool ran and said it failed, in the words its message holds.
type ToolReportedError struct {
	Message string
}

// Error returns the tool's message.
func (e *ToolReportedError) Error() string { return e.Message }

// ToolCaller runs one nested tool call for a script. It returns the value the script
// receives: a JSON-compatible Go value or a ToolError, or an error that the engine raises
// into the script.
type ToolCaller func(ctx context.Context, call ToolCall) (interface{}, error)

// ErrToolResultLimit is a nested call's result over max_value_bytes: a budget breach, not a failed call.
var ErrToolResultLimit = errors.New("code mode tool result exceeds size limit")

// IsToolResultLimit reports whether err is ErrToolResultLimit, also after a plugin pipeline carried it as text.
func IsToolResultLimit(err error) bool {
	return err != nil && (errors.Is(err, ErrToolResultLimit) || err.Error() == ErrToolResultLimit.Error())
}

// ToolError is a nested call that answered with an error result. Engines hand it to the
// script as a value it can inspect rather than raising it.
type ToolError struct {
	Message string
}

// Result is what a run reports.
type Result struct {
	Result          interface{}          `json:"result"`
	HasResult       bool                 `json:"-"` // whether the script produced a result value
	Logs            []string             `json:"logs"`
	Errors          *ExecutionError      `json:"errors,omitempty"`
	Environment     ExecutionEnvironment `json:"environment"`
	FailedToolCalls int                  `json:"failed_tool_calls,omitempty"` // nested calls that failed: the engine's count of the ones it raised plus the host's of error results
	Media           []mcp.Content        `json:"-"`                           // image/audio blocks from nested results
	DroppedMedia    int                  `json:"-"`                           // media blocks over the forwarding bounds
	WithheldMedia   int                  `json:"-"`                           // media blocks the script's view of a result could not name
}

// ExecutionErrorType represents the type of execution error.
type ExecutionErrorType string

const (
	ExecutionErrorTypeCompile ExecutionErrorType = "compile"
	ExecutionErrorTypeSyntax  ExecutionErrorType = "syntax"
	ExecutionErrorTypeRuntime ExecutionErrorType = "runtime"
)

// ExecutionError represents an error during code execution.
type ExecutionError struct {
	Kind    ExecutionErrorType `json:"kind"` // "compile", "syntax", or "runtime"
	Message string             `json:"message"`
	Hints   []string           `json:"hints"`
}

// ExecutionEnvironment contains information about the execution environment.
type ExecutionEnvironment struct {
	ServerKeys []string `json:"serverKeys"`
}

// Failure returns the result of a run that failed before the script ran.
func Failure(message string) Result {
	return Result{Logs: []string{}, Errors: &ExecutionError{Kind: ExecutionErrorTypeRuntime, Message: message}}
}
