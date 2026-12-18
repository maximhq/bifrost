//go:build !tinygo && !wasm

package starlark

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"runtime/debug"
	"sort"
	"strings"

	starlarkjson "github.com/canonical/starlark/lib/json"
	starlarkmath "github.com/canonical/starlark/lib/math"
	"github.com/canonical/starlark/starlark"
	"github.com/canonical/starlark/starlarkstruct"
	"github.com/canonical/starlark/syntax"
	codemcp "github.com/maximhq/bifrost/core/mcp"
	"github.com/maximhq/bifrost/core/mcp/codemode"
	"github.com/maximhq/bifrost/core/schemas"
)

// sandboxLimitsKey holds an execution's resolved limits as a thread local, so
// conversions and tool-result checks deep in a call use the same budget.
const sandboxLimitsKey = "bifrost.codemode.limits"

// sandboxModules are predeclared in every execution: json lets a script parse a result that
// arrives as a string, math covers arithmetic the builtins lack. Every function in both is
// declared CPU-, memory- and time-safe, so the thread's safety requirement admits them.
var sandboxModules = starlark.StringDict{
	"json": starlarkjson.Module,
	"math": starlarkmath.Module,
}

// sandboxLimits returns the limits of the execution running on thread, or the
// defaults for a thread that was not started by runStarlark.
func sandboxLimits(thread *starlark.Thread) schemas.MCPCodeModeLimits {
	if thread != nil {
		if limits, ok := thread.Local(sandboxLimitsKey).(schemas.MCPCodeModeLimits); ok {
			return limits
		}
	}
	return schemas.MCPCodeModeLimits{}.WithDefaults()
}

// engine is the Starlark codemode.Engine. It holds no state: every run builds its own thread.
type engine struct{}

// Engine returns the Starlark code mode engine.
func Engine() codemode.Engine { return engine{} }

// Language reports Starlark.
func (engine) Language() schemas.CodeModeLanguage { return schemas.CodeModeLanguageStarlark }

// Run evaluates run.Source on a fresh Starlark thread under run.Limits (see runStarlark). A panic
// inside the run, from the interpreter or a tool caller, ends the run as the internal error instead
// of reaching the caller; the panic and its stack go to run.Logger at warn, never to the script.
func (engine) Run(ctx context.Context, run codemode.Run) (result codemode.Result) {
	defer func() {
		if p := recover(); p != nil {
			if run.Logger != nil {
				run.Logger.Warn("code mode engine panic: %v\n%s", p, debug.Stack())
			}
			result = codemode.Failure("code mode internal error")
		}
	}()
	return runStarlark(ctx, run.Limits, run.Source, run.Bindings, run.Call)
}

// newSandboxThread builds the thread one execution runs on, with its limits as a thread local.
func newSandboxThread(ctx context.Context, limits schemas.MCPCodeModeLimits) *starlark.Thread {
	thread := &starlark.Thread{Name: "codemode"}
	thread.SetParentContext(ctx)
	thread.SetLocal(sandboxLimitsKey, limits)
	thread.SetMaxSteps(int64(limits.MaxSteps))
	thread.SetMaxAllocs(int64(limits.MaxMemoryBytes))
	thread.RequireSafety(starlark.CPUSafe | starlark.MemSafe | starlark.TimeSafe)
	return thread
}

// threadBudget is a run's thread as the budget its tool calls charge result bytes to: decoding a
// result builds generic JSON containers, so its size is charged to the thread's memory budget.
// Converting the thread pointer to it allocates nothing, so a tool call costs nothing for it.
type threadBudget starlark.Thread

// Charge charges size result bytes to the thread's memory budget, 32 bytes for each.
func (b *threadBudget) Charge(size int) error {
	return (*starlark.Thread)(b).AddAllocs(starlark.SafeInt(32 * size))
}

// runStarlark evaluates in-process under limits, which must already have defaults applied. Interpreter operations and Go conversions at
// tool boundaries share a budget. This is cooperative accounting, not an
// OS-enforced process memory limit.
func runStarlark(ctx context.Context, limits schemas.MCPCodeModeLimits, code string, bindings map[string][]string, call codemode.ToolCaller) codemode.Result {
	if len(code) > limits.MaxSourceBytes {
		return codemode.Failure("code exceeds source limit")
	}
	if err := ctx.Err(); err != nil {
		return codemode.Failure("code mode execution cancelled: " + err.Error())
	}
	thread := newSandboxThread(ctx, limits)
	defer thread.Cancel("execution completed")
	logs := []string{}
	logBytes := 0
	appendLog := func(line string) {
		// Charge newlines too: empty print calls must consume the budget.
		if len(line) >= limits.MaxLogBytes-logBytes {
			thread.Cancel("code mode log limit exceeded")
			return
		}
		if err := thread.AddAllocs(starlark.SafeInt(len(line) + 32)); err != nil {
			return
		}
		logBytes += len(line) + 1
		logs = append(logs, line)
	}
	thread.Print = func(_ *starlark.Thread, line string) { appendLog(line) }
	// Tool diagnostics are best effort: a line that no longer fits is dropped,
	// once noted, instead of cancelling an execution whose tools already ran.
	toolLogOmitted := false
	appendToolLog := func(line string) {
		if len(line) < limits.MaxLogBytes-logBytes {
			appendLog(line)
			return
		}
		const marker = "[TOOL] further tool logs omitted"
		if !toolLogOmitted && len(marker) < limits.MaxLogBytes-logBytes {
			toolLogOmitted = true
			appendLog(marker)
		}
	}
	if call == nil {
		bindings = nil // a run without a caller binds no tool
	}
	predeclared := starlark.StringDict{}
	servers := make([]string, 0, len(bindings))
	calls := 0
	for client, tools := range bindings {
		members := starlark.StringDict{}
		// The same bindings the agent's auto-execute check reads: each tool's
		// callable name, plus compatibility aliases no callable name takes.
		names, toolBindings := codemcp.CodeModeToolNames(client, tools)
		builtins := make(map[string]*starlark.Builtin, len(tools))
		for _, tool := range tools {
			if _, done := builtins[tool]; done {
				continue
			}
			if err := thread.AddAllocs(starlark.SafeInt(512 + len(client) + 3*len(tool))); err != nil {
				return codemode.Failure(err.Error())
			}
			name := names[tool]
			fn := starlark.NewBuiltinWithSafety(name, starlark.CPUSafe|starlark.MemSafe|starlark.TimeSafe,
				func(thread *starlark.Thread, _ *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
					calls++
					if calls > limits.MaxToolCalls {
						return nil, fmt.Errorf("code mode tool call limit exceeded")
					}
					converter := newValueConversion(thread)
					values := map[string]interface{}{}
					for _, kw := range kwargs {
						key := string(kw[0].(starlark.String))
						if err := converter.stringSize(key); err != nil {
							return nil, err
						}
						value, err := converter.toGo(kw[1], 0)
						if err != nil {
							return nil, err
						}
						values[key] = value
					}
					if len(args) == 1 && len(kwargs) == 0 {
						if dict, ok := args[0].(*starlark.Dict); ok {
							value, err := converter.toGo(dict, 0)
							if err != nil {
								return nil, err
							}
							values = value.(map[string]interface{})
						}
					}
					if err := thread.AddSteps(starlark.SafeInt(1)); err != nil {
						return nil, err
					}
					result, err := call(thread.Context(), codemode.ToolCall{Server: client, Tool: tool, Args: values, Log: appendToolLog, Charge: (*threadBudget)(thread)})
					if err != nil {
						return nil, fmt.Errorf("tool call failed: %w", err)
					}
					return newValueConversion(thread).fromGo(result, 0)
				})
			builtins[tool] = fn
		}
		for identifier, tool := range toolBindings {
			members[identifier] = builtins[tool]
		}
		predeclared[client] = starlarkstruct.FromStringDict(starlark.String(client), members)
		servers = append(servers, client)
	}
	// A server bound under a module's name keeps it, so scripts already calling it still work.
	for name, module := range sandboxModules {
		if _, taken := predeclared[name]; !taken {
			predeclared[name] = module
		}
	}
	sort.Strings(servers)
	opts := &syntax.FileOptions{TopLevelControl: true, While: true, Set: true, GlobalReassign: true, Recursion: true}
	// Globals never leave this invocation. Avoid ExecFile's unconditional,
	// unmetered Freeze traversal of a potentially deeply nested object graph.
	_, program, err := starlark.SourceProgramOptions(opts, "code.star", code, predeclared.Has)
	var value interface{}
	hasResult := false
	if err == nil {
		var globals starlark.StringDict
		globals, err = program.Init(thread, predeclared)
		if err == nil {
			if result, ok := globals["result"]; ok && result != starlark.None {
				value, err = newValueConversion(thread).toGo(result, 0)
				hasResult = err == nil
			}
		}
	}
	if err == nil {
		err = ctx.Err()
	}
	if err == nil {
		err = thread.AddSteps(starlark.SafeInt(0))
	}
	result := codemode.Result{Result: value, HasResult: hasResult, Logs: logs, Environment: codemode.ExecutionEnvironment{ServerKeys: servers}}
	if err != nil {
		if errors.Is(err, starlark.ErrSafety) {
			err = fmt.Errorf("code mode resource limit: %w", err)
		}
		kind := codemode.ExecutionErrorTypeRuntime
		if strings.Contains(err.Error(), "syntax error") {
			kind = codemode.ExecutionErrorTypeSyntax
		}
		result.Result = nil
		result.HasResult = false
		var hints []string
		if unsupportedStatement(code, err) != "" {
			// The parse error only names an illegal token, so generic hints would bury this one.
			hints = exceptionHandlingHints()
		} else {
			hints = generatePythonErrorHints(err.Error(), servers)
		}
		if javaScriptPattern.MatchString(starlarkCodeOnly(code)) {
			// A conversation that started before the code mode language changed sends the other one.
			hints = append([]string{javaScriptHint}, hints...)
		}
		result.Errors = &codemode.ExecutionError{Kind: kind, Message: withTraceback(err), Hints: hints}
	}
	return result
}

// maxTracebackFrames bounds the traceback of a runtime error. Recursion is allowed, so the
// outermost frame (the script line that started the chain) and the innermost ones are kept.
const maxTracebackFrames = 6

// withTraceback renders a runtime error with the script lines that led to it, in the Python
// traceback layout models know. The last line is the error's own message, unchanged, so hints
// keyed on it still apply. Errors raised before the script runs (syntax errors, undefined
// names) already carry their position and come back as they are.
func withTraceback(err error) string {
	var evalErr *starlark.EvalError
	if !errors.As(err, &evalErr) {
		return err.Error()
	}
	frames := evalErr.CallStack
	// A builtin on top (fail, a tool call) has no script position, and the message names it.
	if n := len(frames); n > 0 && frames[n-1].Pos.Filename() == "<builtin>" {
		frames = frames[:n-1]
	}
	if len(frames) == 0 {
		return err.Error()
	}
	var sb strings.Builder
	sb.WriteString("Traceback (most recent call last):\n")
	writeFrame := func(frame starlark.CallFrame) {
		fmt.Fprintf(&sb, "  %s: in %s\n", frame.Pos, frame.Name)
	}
	if len(frames) > maxTracebackFrames {
		writeFrame(frames[0])
		fmt.Fprintf(&sb, "  ... %d more frames ...\n", len(frames)-maxTracebackFrames)
		frames = frames[len(frames)-(maxTracebackFrames-1):]
	}
	for _, frame := range frames {
		writeFrame(frame)
	}
	sb.WriteString("Error: ")
	sb.WriteString(err.Error())
	return sb.String()
}

// javaScriptHint answers a failed script that looks like JavaScript.
const javaScriptHint = "This code looks like JavaScript, but executeToolCode runs Starlark (a subset of Python) now: read the .pyi files again and write the code in Starlark."

// javaScriptPattern matches what only JavaScript would write: declarations, arrows, strict
// equality, braces after a condition, and statements ended by semicolons. It is matched against
// the code with its strings and comments blanked (starlarkCodeOnly).
var javaScriptPattern = regexp.MustCompile(`(?m)\b(const|let|var)\s+[A-Za-z_$][\w$]*\s*=|=>|===|!==|\bfunction\s*[\w$]*\s*\(|\)\s*\{\s*$|^\s*return\b[^\n]*;\s*$|console\.log\(`)

// starlarkCodeOnly returns code with the contents of its string literals (triple-quoted ones
// included) and comments blanked to spaces, line breaks kept, so a scan reads only code.
func starlarkCodeOnly(code string) string {
	out := []byte(code)
	blank := func(from, to int) {
		for j := from; j < to && j < len(out); j++ {
			if out[j] != '\n' {
				out[j] = ' '
			}
		}
	}
	for i := 0; i < len(code); i++ {
		switch c := code[i]; {
		case c == '#':
			end := strings.IndexByte(code[i:], '\n')
			if end < 0 {
				end = len(code) - i
			}
			blank(i, i+end)
			i += end - 1
		case c == '"' || c == '\'':
			quote := string(c)
			if strings.HasPrefix(code[i:], strings.Repeat(quote, 3)) {
				quote = strings.Repeat(quote, 3)
			}
			start := i + len(quote)
			end := start
			for end < len(code) && !strings.HasPrefix(code[end:], quote) {
				if code[end] == '\\' {
					end++
				}
				end++
			}
			blank(start, end)
			i = end + len(quote) - 1
		}
	}
	return string(out)
}
