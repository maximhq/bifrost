//go:build !tinygo && !wasm

package quickjs

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"

	qjs "github.com/go-quickjs/go-quickjs"
	codemcp "github.com/maximhq/bifrost/core/mcp"
	"github.com/maximhq/bifrost/core/mcp/codemode"
	"github.com/maximhq/bifrost/core/schemas"
)

// engine is the JavaScript codemode.Engine. It holds no state: every run builds its own runtime.
type engine struct{}

// Language reports JavaScript.
func (engine) Language() schemas.CodeModeLanguage { return schemas.CodeModeLanguageJavaScript }

// Run evaluates run.Source as a strict async function body on a fresh runtime (see execute), each server
// of run.Bindings bound as a frozen object of tool functions; an oversized source is refused unread.
func (engine) Run(ctx context.Context, run codemode.Run) codemode.Result {
	if len(run.Source) > run.Limits.MaxSourceBytes {
		return codemode.Result{Logs: []string{}, Errors: &codemode.ExecutionError{Kind: codemode.ExecutionErrorTypeRuntime, Message: "code exceeds source limit", Hints: hintsFor("code exceeds source limit", "", nil)}}
	}
	r := newRunner(run)
	err := execute(ctx, options{limits: run.Limits, source: run.Source, logger: run.Logger, install: r.install, finish: r.finish})
	result := codemode.Result{Logs: r.logs, Environment: codemode.ExecutionEnvironment{ServerKeys: r.servers}, FailedToolCalls: r.failed}
	if err != nil {
		var script *scriptError
		if !errors.As(err, &script) {
			script = errInternal
		}
		result.Errors = &codemode.ExecutionError{Kind: script.kind, Message: script.message, Hints: hintsFor(script.message, run.Source, r.servers)}
		return result
	}
	result.Result, result.HasResult = r.value, r.hasValue
	return result
}

// toolRef is one bound tool: what the gateway calls and how the script names it.
type toolRef struct {
	server   string // the server's name
	raw      string // the raw tool name the gateway runs
	callable string // the name the script calls, for messages
}

// runner is one Run: its bindings, budgets and result; its callbacks run on the runner goroutine.
type runner struct {
	run            codemode.Run
	e              *execution
	servers        []string  // sorted server names
	tools          []toolRef // indexed by the tool id the wrappers pass
	plan           string    // the install plan, JSON text
	calls          int       // tool calls made, against max_tool_calls
	failed         int       // calls this engine raised as failures
	logs           []string
	logBytes       int
	toolLogOmitted bool
	value          interface{}
	hasValue       bool
	entered        func(origin phase) (left func()) // observes each callTool entry; tests only, nil otherwise
}

// newRunner builds the bindings of run, none without a caller: each server's callable names from
// codemcp.CodeModeToolNames, the same names the listing, the stubs and the approval check use.
func newRunner(run codemode.Run) *runner {
	if run.Call == nil {
		run.Bindings = nil
	}
	r := &runner{run: run, logs: []string{}, servers: make([]string, 0, len(run.Bindings))}
	for server := range run.Bindings {
		r.servers = append(r.servers, server)
	}
	sort.Strings(r.servers)
	type planEntry struct {
		Name   string           `json:"n"`
		Global bool             `json:"g"`
		Tools  [][2]interface{} `json:"t"`
	}
	plan := make([]planEntry, 0, len(r.servers))
	for _, server := range r.servers {
		names, bindings := codemcp.CodeModeToolNames(server, run.Bindings[server])
		ids := make(map[string]int, len(names))
		identifiers := make([]string, 0, len(bindings))
		for identifier := range bindings {
			identifiers = append(identifiers, identifier)
		}
		sort.Strings(identifiers)
		entry := planEntry{Name: server, Global: canBeGlobal(server), Tools: make([][2]interface{}, 0, len(identifiers))}
		for _, identifier := range identifiers {
			raw := bindings[identifier]
			id, seen := ids[raw]
			if !seen {
				id = len(r.tools)
				ids[raw] = id
				r.tools = append(r.tools, toolRef{server: server, raw: raw, callable: names[raw]})
			}
			entry.Tools = append(entry.Tools, [2]interface{}{identifier, id})
		}
		plan = append(plan, entry)
	}
	text, _ := schemas.MarshalSorted(plan)
	r.plan = string(text)
	return r
}

// identifierPattern is an ASCII JavaScript identifier.
var identifierPattern = regexp.MustCompile(`^[A-Za-z_$][A-Za-z0-9_$]*$`)

// reservedGlobals are names a server cannot take as a global: reserved words, the globals the
// bootstrap keeps, and the names the gateway installs; such a server is reached as servers["<name>"].
var reservedGlobals = func() map[string]bool {
	words := "break case catch class const continue debugger default delete do else enum export extends false finally for " +
		"function if import in instanceof new null return super switch this throw true try typeof var void while with yield " +
		"let static implements interface package private protected public await async arguments eval of get set " +
		"servers console print " + strings.ReplaceAll(pinnedAllowlist, ",", " ")
	set := map[string]bool{}
	for _, word := range strings.Fields(words) {
		set[word] = true
	}
	return set
}()

// canBeGlobal reports whether a server is bound as a global under its own name.
func canBeGlobal(name string) bool {
	return identifierPattern.MatchString(name) && !reservedGlobals[name]
}

// install binds the servers, and the servers object, with the bootstrap's install, which a
// script cannot have replaced, through a Go callback typed only with engine values.
func (r *runner) install(e *execution) error {
	r.e = e
	callTool, err := e.rt.Encode(func(id, argument, count qjs.Value) (qjs.Value, error) {
		return r.callTool(id, argument, count)
	})
	if err != nil {
		return err
	}
	if _, err := e.intrinsics.install.CallContext(e.ctx, callTool, r.plan); err != nil {
		return err
	}
	return r.installLogs(e)
}

// refuse answers a callback once the run has a fatal cause: the runtime is closed, nothing it returns is used.
func (r *runner) refuse() (qjs.Value, error) {
	return qjs.Value{}, qjs.ErrClosed
}

// fatal ends the run with message (see execution.fail).
func (r *runner) fatal(message string) (qjs.Value, error) {
	r.e.fail(&fatalError{message: message})
	return r.refuse()
}

// thrown is an error the script can catch, its message bounded as every model-facing error is.
func (r *runner) thrown(message string) error {
	message = r.e.cap(message)
	// The bootstrap makes the Error and throws it; returned as it is, the engine throws that same
	// value into the script, branded as the bridge's own (see trimStack).
	if _, err := r.e.intrinsics.fail.CallContext(r.e.ctx, message); err != nil {
		var made *qjs.Error
		if errors.As(err, &made) {
			return err
		}
	}
	return errors.New(message)
}

// callTool runs one tool call with one plain object argument (none sends an empty object), only in the
// body phase: a call from a gateway-triggered getter, toJSON or Proxy trap, or after the script returned,
// ends the run uncounted and unsent. A tool's error result throws a catchable Error; a call the host could not
// complete, a budget breach, the deadline or a cancellation ends the run.
func (r *runner) callTool(id, argument, count qjs.Value) (qjs.Value, error) {
	e := r.e
	if r.entered != nil {
		defer r.entered(e.phase)()
	}
	if e.fatal != nil || e.closed {
		return r.refuse()
	}
	if e.ctx.Err() != nil {
		// The run ended (its budget, deadline or a cancellation) while a queued job still ran.
		e.fail(contextError(endCause(e.ctx)))
		return r.refuse()
	}
	if e.phase != phaseBody {
		return r.fatal(fmt.Sprintf("code mode tool call outside the script body (during %s)", e.phase))
	}
	if e.restrictedJob() {
		return r.fatal("code mode tool call from a job queued outside the script body")
	}
	index := id.Int()
	if index < 0 || index >= len(r.tools) {
		return r.fatal("code mode internal error")
	}
	ref := r.tools[index]
	name := ref.server + "." + ref.callable
	argc := count.Int()
	if argc > 1 {
		return qjs.Value{}, r.thrown(fmt.Sprintf("%s takes one object argument, e.g. %s({...})", name, name))
	}
	r.calls++
	if r.calls > e.limits.MaxToolCalls {
		return r.fatal("code mode tool call limit exceeded")
	}

	// A call with no argument sends an empty object, as a Starlark call with no keywords does.
	args := map[string]interface{}{}
	if argc == 1 {
		e.setPhase(phaseEncodingArgs)
		plain, err := e.isPlainObject(argument)
		if e.fatal != nil {
			return r.refuse()
		}
		if err != nil {
			e.setPhase(phaseBody)
			return qjs.Value{}, err
		}
		if !plain {
			e.setPhase(phaseBody)
			return qjs.Value{}, r.thrown(fmt.Sprintf("%s takes one plain object argument, e.g. %s({...})", name, name))
		}
		value, _, err := e.valueToGo(argument)
		if e.fatal != nil {
			return r.refuse()
		}
		if isBound(err) {
			return r.fatal(err.Error())
		}
		if err != nil {
			e.setPhase(phaseBody)
			return qjs.Value{}, err
		}
		decoded, isObject := value.(map[string]interface{})
		if !isObject || decoded == nil {
			e.setPhase(phaseBody)
			return qjs.Value{}, r.thrown(fmt.Sprintf("%s takes one plain object argument, e.g. %s({...})", name, name))
		}
		args = decoded
	}

	e.setPhase(phaseAwaitingTool)
	if !e.pauseClock() {
		return r.refuse()
	}
	result, callErr := r.run.Call(e.ctx, codemode.ToolCall{Server: ref.server, Tool: ref.raw, Args: args, Log: r.toolLog})
	e.resumeClock()
	if e.fatal != nil {
		return r.refuse()
	}
	if e.ctx.Err() != nil {
		e.fail(contextError(endCause(e.ctx)))
		return r.refuse()
	}
	if codemode.IsToolResultLimit(callErr) {
		return r.fatal(callErr.Error())
	}
	if callErr != nil {
		r.failed++
		return r.callFailed(name, callErr)
	}
	if toolErr, ok := result.(codemode.ToolError); ok {
		// The host counted it when it handed the error result over.
		e.setPhase(phaseBody)
		return qjs.Value{}, r.thrown(toolErr.Message)
	}

	e.setPhase(phaseDecodingResult)
	decoded, err := e.goToValue(result)
	if e.fatal != nil {
		return r.refuse()
	}
	if err != nil {
		// A bound error keeps its text; any other (the memory limit while parsing) is
		// classified by describe.
		e.fail(err)
		return r.refuse()
	}
	e.setPhase(phaseBody)
	return decoded, nil
}

// appendLog adds a line under max_log_bytes, newline included; false when it does not fit.
func (r *runner) appendLog(line string) bool {
	if len(line) >= r.e.limits.MaxLogBytes-r.logBytes {
		return false
	}
	r.logBytes += len(line) + 1
	r.logs = append(r.logs, line)
	return true
}

// toolLog adds a best-effort gateway diagnostic about a tool call: a line that no longer fits is
// dropped, once noted, instead of ending a run whose tools already ran.
func (r *runner) toolLog(line string) {
	if r.appendLog(line) {
		return
	}
	const marker = "[TOOL] further tool logs omitted"
	if !r.toolLogOmitted {
		r.toolLogOmitted = true
		r.appendLog(marker)
	}
}

// finish reads the body's return value: undefined (no return) is no result; null, false and 0
// are results. It runs in the done phase, where a tool call from a toJSON or getter ends the run.
func (r *runner) finish(e *execution, value qjs.Value) error {
	if value.IsUndefined() {
		return nil
	}
	converted, ok, err := e.valueToGo(value)
	if e.fatal != nil {
		return e.fatal
	}
	if err != nil {
		return err
	}
	r.value, r.hasValue = converted, ok
	return nil
}

// callFailed answers a call to the tool name (server.tool) the host returned an error for. A
// tool that reported a failure in its text throws an Error the script can catch, as an error
// result does. Any other error is a call the host could not complete and ends the run, as it
// ends a Starlark run, with a message a model may see: an upstream failure's public reason,
// never the upstream's own text; a refusal the host marked public (PublicError) as it is; and
// for anything else only that the call failed. The diagnostics go to the debug log.
func (r *runner) callFailed(name string, callErr error) (qjs.Value, error) {
	var reported *codemode.ToolReportedError
	if errors.As(callErr, &reported) {
		r.e.setPhase(phaseBody)
		return qjs.Value{}, r.thrown(reported.Message)
	}
	// A public refusal or rewrite wins over the upstream failure it may keep as its cause.
	var public *codemode.PublicError
	if errors.As(callErr, &public) {
		return r.fatal(public.Message)
	}
	var upstream *codemode.UpstreamError
	if errors.As(callErr, &upstream) {
		r.e.debug("code mode tool call failed: %v", callErr)
		return r.fatal(upstream.PublicMessage())
	}
	var host *codemode.HostError
	if errors.As(callErr, &host) {
		r.e.debug("code mode tool call for %s failed: %v", name, callErr)
		return r.fatal(host.Message)
	}
	// Anything else may carry what only the operator should read: the model sees that the call
	// failed, and the debug log has why.
	r.e.debug("code mode tool call for %s failed: %v", name, callErr)
	return r.fatal("tool call failed for " + name)
}
