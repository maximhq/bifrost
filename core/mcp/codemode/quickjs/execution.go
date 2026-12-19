//go:build !tinygo && !wasm

package quickjs

import (
	"context"
	"errors"
	"regexp"
	"runtime/debug"
	"strconv"
	"strings"

	qjs "github.com/go-quickjs/go-quickjs"
	"github.com/maximhq/bifrost/core/mcp/codemode"
	"github.com/maximhq/bifrost/core/schemas"
)

const (
	sourceName    = "code.js"         // what errors call the script
	maxErrorBytes = 2048              // model-facing error text
	maxErrorLines = 8                 // stack frames kept in a model-facing error
	maxScanBytes  = 8 * maxErrorBytes // prefix of an exception's stack the host reads
)

// phase is where an execution is. Tool callbacks are honored only in phaseBody; a call in any
// other phase is fatal.
type phase int

const (
	phaseInit           phase = iota // compiling and running the wrapper program
	phaseBody                        // running the script's function
	phaseEncodingArgs                // turning a tool call's argument into JSON text
	phaseAwaitingTool                // the gateway is running the tool
	phaseDecodingResult              // turning a tool result's JSON text into a value
	phaseLogging                     // formatting a log line
	phaseDone                        // the function returned; reading its value
)

// String names the phase for errors.
func (p phase) String() string {
	switch p {
	case phaseInit:
		return "init"
	case phaseBody:
		return "body"
	case phaseEncodingArgs:
		return "encoding arguments"
	case phaseAwaitingTool:
		return "awaiting tool"
	case phaseDecodingResult:
		return "decoding result"
	case phaseLogging:
		return "logging"
	default:
		return "done"
	}
}

// execution is one script run. Every field but cancel is used only on the runner goroutine.
type execution struct {
	limits     schemas.MCPCodeModeLimits
	source     string
	lines      int // the script's line count, for clamping positions
	logger     schemas.Logger
	ctx        context.Context // the run's context: cancelled by the first fatal cause
	cancel     context.CancelFunc
	rt         *qjs.Runtime
	closed     bool
	intrinsics intrinsics
	phase      phase
	fatal      error // the first fatal cause; it overrides anything the script produced
}

// fatalError is a cause that ends the run: no script code runs after it.
type fatalError struct {
	message string
}

// Error returns the model-facing message.
func (e *fatalError) Error() string { return e.message }

// scriptError is a run's model-facing failure.
type scriptError struct {
	kind    codemode.ExecutionErrorType
	message string
}

// Error returns the model-facing message.
func (e *scriptError) Error() string { return e.message }

// errInternal is what the model sees of an engine failure; the details go to the debug log.
var errInternal = &scriptError{kind: codemode.ExecutionErrorTypeRuntime, message: "code mode internal error"}

// options is one execution's input. install and finish run on the runner goroutine: install
// after the wrapper program returned the script's function and before the body runs, finish
// with the body's return value. Either may be nil.
type options struct {
	limits  schemas.MCPCodeModeLimits
	source  string
	logger  schemas.Logger
	install func(e *execution) error
	finish  func(e *execution, value qjs.Value) error
}

// execute runs one script. It checks the source size and the context first, then runs the
// script on a goroutine of its own and always waits for it: the runtime is never abandoned
// while it runs, and is closed on that goroutine on every path. The error is model-facing.
func execute(ctx context.Context, opts options) error {
	if len(opts.source) > opts.limits.MaxSourceBytes {
		return &scriptError{kind: codemode.ExecutionErrorTypeRuntime, message: "code exceeds source limit"}
	}
	if err := ctx.Err(); err != nil {
		return contextError(err)
	}
	done := make(chan error, 1)
	go func() { done <- run(ctx, opts) }()
	return <-done
}

// run is execute's runner goroutine, in the setup order the engine depends on: runtime,
// bootstrap, captured intrinsics, the wrapper program compiled and run with nothing installed,
// a function required, then install, then the body. An engine panic is recovered here; the
// runtime is closed inside its own recover, and only the debug log sees the stack.
func run(ctx context.Context, opts options) (err error) {
	e := &execution{
		limits: opts.limits,
		source: opts.source,
		lines:  strings.Count(opts.source, "\n") + 1,
		logger: opts.logger,
		phase:  phaseInit,
	}
	e.ctx, e.cancel = context.WithCancel(ctx)
	defer e.cancel()
	defer func() {
		if p := recover(); p != nil {
			e.debug("code mode engine panic: %v\n%s", p, debug.Stack())
			err = errInternal
		}
		e.close()
	}()

	e.rt = newRuntime(opts.limits)
	if e.intrinsics, err = bootstrap(e.ctx, e.rt); err != nil {
		if ctxErr := e.ctx.Err(); ctxErr != nil {
			// The deadline or a cancellation ended the run while the bootstrap ran.
			return contextError(ctxErr)
		}
		e.debug("code mode bootstrap failed: %v", err)
		return errInternal
	}

	if err := e.ctx.Err(); err != nil {
		return contextError(err)
	}
	program, err := e.rt.Compile(sourceName, "(function(){\n"+opts.source+"\n})", qjs.WithStrict(), qjs.WithOffset(-1, 0))
	if err != nil {
		return e.describe(err)
	}
	if err := e.ctx.Err(); err != nil {
		return contextError(err)
	}
	fn, err := e.rt.RunProgramContext(e.ctx, program)
	if err != nil {
		return e.describe(err)
	}
	if !fn.IsFunction() {
		return &scriptError{kind: codemode.ExecutionErrorTypeSyntax, message: "the code must be the body of a function"}
	}
	if opts.install != nil {
		if err := opts.install(e); err != nil {
			return e.describe(err)
		}
	}

	e.phase = phaseBody
	value, err := fn.CallContext(e.ctx)
	e.phase = phaseDone
	if err != nil {
		return e.describe(err)
	}
	if e.ctx.Err() != nil {
		// The deadline or a cancellation stopped part of the script (an async function it did
		// not await swallows the stop as a rejection): the run still ends there.
		return e.describe(e.ctx.Err())
	}
	if e.fatal != nil {
		return e.describe(e.fatal)
	}
	if opts.finish != nil {
		if err := opts.finish(e, value); err != nil {
			return e.describe(err)
		}
	}
	// A fatal cause, the deadline or a cancellation that arrived while the value was read
	// still ends the run: the result is accepted only when none did.
	if e.fatal != nil {
		return e.describe(e.fatal)
	}
	if e.ctx.Err() != nil {
		return e.describe(e.ctx.Err())
	}
	return nil
}

// fail records cause as the run's fatal cause unless one is recorded already, cancels the run
// and closes the runtime, so nothing of the script runs after it: no catch, no finally. It is
// called on the runner goroutine, from a callback the script made.
func (e *execution) fail(cause error) {
	if e.fatal == nil {
		e.fatal = cause
	}
	e.cancel()
	e.close()
}

// close closes the runtime once, inside its own recover.
func (e *execution) close() {
	if e.closed || e.rt == nil {
		return
	}
	e.closed = true
	defer func() {
		if p := recover(); p != nil {
			e.debug("code mode engine panic while closing: %v\n%s", p, debug.Stack())
		}
	}()
	_ = e.rt.Close()
}

// debug writes a diagnostic the model never sees.
func (e *execution) debug(format string, args ...interface{}) {
	if e.logger != nil {
		e.logger.Debug(format, args...)
	}
}

// contextError is the model-facing error of a run whose context ended.
func contextError(err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return &scriptError{kind: codemode.ExecutionErrorTypeRuntime, message: "code mode execution timed out"}
	}
	return &scriptError{kind: codemode.ExecutionErrorTypeRuntime, message: "code mode execution cancelled"}
}

// positionPattern matches a position in the script, "code.js:<line>:<column>".
var positionPattern = regexp.MustCompile(`code\.js:(\d+):(\d+)`)

// describe turns what ended a run into its model-facing error: a public category, positions in
// the script's own lines (a position past the last line is clamped to it), no bootstrap frames,
// no Go paths or stacks, and a bounded length. A fatal cause recorded on the run wins.
func (e *execution) describe(err error) error {
	if e.fatal != nil {
		err = e.fatal
	}
	var script *scriptError
	if errors.As(err, &script) {
		return script
	}
	var fatal *fatalError
	if errors.As(err, &fatal) {
		return &scriptError{kind: codemode.ExecutionErrorTypeRuntime, message: e.cap(fatal.message)}
	}
	if ctxErr := e.ctx.Err(); ctxErr != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, qjs.ErrClosed)) {
		return contextError(context.Cause(e.ctx))
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return contextError(err)
	}
	if errors.Is(err, qjs.ErrMemoryLimit) {
		return &scriptError{kind: codemode.ExecutionErrorTypeRuntime, message: "code mode resource limit: memory limit exceeded"}
	}
	var syntax *qjs.SyntaxError
	if errors.As(err, &syntax) {
		message := strings.TrimPrefix(prefix(syntax.Error(), maxErrorBytes), "quickjs: ")
		return &scriptError{kind: codemode.ExecutionErrorTypeSyntax, message: e.cap(e.clamp(message))}
	}
	var thrown *qjs.Error
	if errors.As(err, &thrown) {
		message, stack, ok := e.render(thrown)
		if !ok {
			return e.stopped()
		}
		return &scriptError{kind: codemode.ExecutionErrorTypeRuntime, message: e.cap(e.trace(message, stack))}
	}
	e.debug("code mode engine error: %v", err)
	return errInternal
}

// render reads an uncaught exception's message and stack. Reading them can run the script's own
// code (a toString, a message or stack getter, a Proxy trap), so they are read inside an engine
// call bound to the run's context, in the done phase: the deadline, the step budget and a
// cancellation stop that code there, and it can neither call a tool nor log. Each is converted and
// cut inside the runtime (the bootstrap's excerpt), so the host copies at most a bounded prefix
// whatever the script threw. It reports false when the run was stopped or failed during the read,
// or had ended before it.
func (e *execution) render(thrown *qjs.Error) (message, stack string, ok bool) {
	if e.closed || e.fatal != nil || e.ctx.Err() != nil {
		return "", "", false
	}
	e.phase = phaseDone
	read, err := e.rt.Encode(func() {
		message, stack = e.excerptThrown(thrown)
	})
	if err != nil {
		e.debug("code mode error rendering failed: %v", err)
		return "", "", false
	}
	if _, err := read.CallContext(e.ctx); err != nil {
		e.debug("code mode error rendering stopped: %v", err)
		return "", "", false
	}
	if e.fatal != nil || e.ctx.Err() != nil {
		return "", "", false
	}
	return message, stack, true
}

// excerptThrown returns bounded prefixes of a thrown value's message and stack. The message is
// the value's string conversion, or "<kind>" when the conversion throws. The stack is an object's
// stack property, or for a thrown primitive the frames the engine recorded at the throw. A message
// that had to be cut gets no stack: the engine writes an error's stack from its message, so
// reading it would copy the message whole. It runs inside render's engine call.
func (e *execution) excerptThrown(thrown *qjs.Error) (message, stack string) {
	value := thrown.Value()
	message, whole := e.excerpt(value, maxErrorBytes)
	if !whole {
		return message, ""
	}
	if !value.IsObject() {
		return message, prefix(strings.TrimPrefix(thrown.Stack(), message), maxScanBytes)
	}
	if own, err := value.Get("stack"); err == nil && !own.IsNullish() {
		stack, _ = e.excerpt(own, maxScanBytes)
	}
	return message, stack
}

// excerpt converts value to a string inside the runtime and returns at most its first limit code
// units, cut again to limit bytes. whole reports that the string is shorter than limit bytes, so
// nothing was cut. A conversion that throws gives "<kind>".
func (e *execution) excerpt(value qjs.Value, limit int) (text string, whole bool) {
	cut, err := e.intrinsics.excerpt.Call(value, limit)
	if err != nil || !cut.IsString() {
		return "<" + value.Kind().String() + ">", true
	}
	text = cut.String()
	return prefix(text, limit), len(text) < limit
}

// stopped is the model-facing error of a run that could not be described: its fatal cause, the
// end of its context, or an internal error.
func (e *execution) stopped() error {
	if e.fatal != nil {
		return e.describe(e.fatal)
	}
	if e.ctx.Err() != nil {
		return contextError(context.Cause(e.ctx))
	}
	return errInternal
}

// trace renders an uncaught exception: the first line of its message, then the script's own
// frames. It reads only a bounded prefix of the message and the stack, walking the stack line by
// line without splitting it, so a huge message or a stack of many lines costs the host no more than
// that prefix.
func (e *execution) trace(message, stack string) string {
	message = strings.TrimPrefix(prefix(message, maxErrorBytes+len("quickjs: ")), "quickjs: ")
	var sb strings.Builder
	head, _, _ := strings.Cut(message, "\n")
	sb.WriteString(e.clamp(head))
	frames := 0
	for rest := prefix(stack, maxScanBytes); rest != ""; {
		var line string
		line, rest, _ = strings.Cut(rest, "\n")
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "at ") || !strings.Contains(line, sourceName+":") || strings.Contains(line, bootstrapName) {
			continue
		}
		if frames == maxErrorLines || sb.Len() >= maxErrorBytes {
			sb.WriteString("\n    ...")
			break
		}
		sb.WriteString("\n    ")
		sb.WriteString(e.clamp(prefix(line, maxErrorBytes)))
		frames++
	}
	return sb.String()
}

// prefix returns at most the first limit bytes of text, cut on a rune boundary. It does not copy.
func prefix(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	for limit > 0 && (text[limit]&0xC0) == 0x80 {
		limit--
	}
	return text[:limit]
}

// clamp rewrites every script position in text so its line is within the script. It scans the
// text once and builds the result in one buffer.
func (e *execution) clamp(text string) string {
	matches := positionPattern.FindAllStringSubmatchIndex(text, -1)
	if len(matches) == 0 {
		return text
	}
	var sb strings.Builder
	sb.Grow(len(text))
	var digits [20]byte
	last := 0
	for _, m := range matches {
		line, err := strconv.Atoi(text[m[2]:m[3]])
		if err != nil || line > e.lines {
			line = e.lines
		}
		line = max(line, 1)
		sb.WriteString(text[last:m[0]])
		sb.WriteString(sourceName)
		sb.WriteByte(':')
		sb.Write(strconv.AppendInt(digits[:0], int64(line), 10))
		sb.WriteByte(':')
		sb.WriteString(text[m[4]:m[5]])
		last = m[1]
	}
	sb.WriteString(text[last:])
	return sb.String()
}

// cap bounds model-facing text, cutting on a rune boundary.
func (e *execution) cap(text string) string {
	if len(text) <= maxErrorBytes {
		return text
	}
	cut := maxErrorBytes - len(" [truncated]")
	for cut > 0 && (text[cut]&0xC0) == 0x80 {
		cut--
	}
	return text[:cut] + " [truncated]"
}
