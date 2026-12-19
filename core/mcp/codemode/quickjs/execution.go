//go:build !tinygo && !wasm

package quickjs

import (
	"context"
	"errors"
	"math"
	"regexp"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"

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
	limits      schemas.MCPCodeModeLimits
	source      string
	lines       int // the script's line count, for clamping positions
	logger      schemas.Logger
	ctx         context.Context // the run's context: cancelled by the first fatal cause
	cancel      context.CancelCauseFunc
	clock       *stepClock           // the step budget; nil when max_steps is unset
	clockRead   func() time.Duration // options.clock
	rt          *qjs.Runtime
	closed      bool
	intrinsics  intrinsics
	phase       phase
	bodyContext qjs.Value // the async context of the script body
	fatal       error     // the first fatal cause; it overrides anything the script produced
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

// errStepLimit ends a run whose script used its step budget (see startClock).
var errStepLimit = &scriptError{kind: codemode.ExecutionErrorTypeRuntime, message: "code mode step limit exceeded: the script ran longer than its computation budget (max_steps)"}

// errNeverSettles ends a run whose body awaited a promise nothing can settle.
var errNeverSettles = &scriptError{kind: codemode.ExecutionErrorTypeRuntime, message: "the script awaited something that never settles: there are no timers or outside events, only tool calls and promises the script settles itself. A promise left pending when an async function hit the memory limit ends the same way, so check for a loop that allocates without bound"}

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
	clock   func() time.Duration // reads the step budget's clock in place of the thread's; tests only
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
		limits:    opts.limits,
		source:    opts.source,
		lines:     strings.Count(opts.source, "\n") + 1,
		clockRead: opts.clock,
		logger:    opts.logger,
		phase:     phaseInit,
	}
	e.ctx, e.cancel = context.WithCancelCause(ctx)
	defer e.cancel(nil)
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

	// Until the body runs, everything is outside it: the wrapper program, and any job it queues.
	e.bodyContext = e.rt.AsyncContext()
	e.rt.SetAsyncContext(e.intrinsics.restricted)
	if e.ctx.Err() != nil {
		return contextError(endCause(e.ctx))
	}
	defer func() { e.clock.stop() }()
	if err := e.startClock(); err != nil {
		return contextError(err)
	}
	program, err := e.rt.Compile(sourceName, "(async function(){\n"+opts.source+"\n})", qjs.WithStrict(), qjs.WithOffset(-1, 0))
	if err != nil {
		return e.settled(err)
	}
	if e.ctx.Err() != nil {
		return contextError(endCause(e.ctx))
	}
	fn, err := e.rt.RunProgramContext(e.ctx, program)
	if err != nil {
		return e.settled(err)
	}
	if !fn.IsFunction() {
		return &scriptError{kind: codemode.ExecutionErrorTypeSyntax, message: "the code must be the body of a function"}
	}
	if opts.install != nil {
		if err := opts.install(e); err != nil {
			return e.settled(err)
		}
	}

	e.setPhase(phaseBody)
	value, err := fn.CallContext(e.ctx)
	if err == nil && e.fatal == nil {
		value, err = e.settle(value)
	}
	e.setPhase(phaseDone)
	if err != nil {
		return e.settled(err)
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
			return e.settled(err)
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
	// Charged up to now before the result is accepted: the value's conversion counts too.
	if e.clock.settle() {
		return e.describe(e.spent())
	}
	return nil
}

// settled describes err, unless the budget is spent now (a toString counts) or the timer spent it.
func (e *execution) settled(err error) error {
	described := e.describe(err)
	if (e.ctx.Err() == nil && e.clock.settle()) || errors.Is(context.Cause(e.ctx), errStepLimit) {
		return e.describe(e.spent())
	}
	return described
}

// spent is what ended a run with a spent budget: an earlier deadline or cancellation, else the budget.
func (e *execution) spent() error {
	if cause := endCause(e.ctx); cause != nil {
		return contextError(cause)
	}
	return errStepLimit
}

// settle reads the body's promise. The body is an async function: its promise settles as the
// jobs the script queued run, under the run's context and step budget and still in the body
// phase, so a tool call from a then callback or an async helper is honored like one from the
// body. The promise is read first without running any job (nothing is ever busy, so Await only
// reads it): a rejection, the memory limit included, ends the run with no further job. Only a
// fulfilled or pending promise has the queue drained, and is read again. Nothing runs after
// this: the engine has no timers or outside events.
func (e *execution) settle(promise qjs.Value) (qjs.Value, error) {
	value, err := promise.Await(e.ctx)
	if err != nil && !errors.Is(err, qjs.ErrNeverSettles) {
		return value, err
	}
	if err := e.rt.RunJobsContext(e.ctx); err != nil {
		return qjs.Value{}, err
	}
	if e.fatal != nil {
		return qjs.Value{}, e.fatal
	}
	value, err = promise.Await(e.ctx)
	if errors.Is(err, qjs.ErrNeverSettles) && e.ctx.Err() == nil {
		return value, errNeverSettles
	}
	return value, err
}

// isMemoryLimit reports whether err is the engine's memory limit, also when it reached the host
// as the rejection of the body's promise, which carries only its text. It converts no value the
// script made: only a thrown string, whose text reading runs no script code, is compared. A script
// that throws that text itself is reported as having hit the memory limit; this only mislabels
// the script's own failure, which ends the run either way.
func isMemoryLimit(err error) bool {
	if errors.Is(err, qjs.ErrMemoryLimit) {
		return true
	}
	var thrown *qjs.Error
	return errors.As(err, &thrown) && thrown.Value().IsString() && thrown.Value().String() == qjs.ErrMemoryLimit.Error()
}

// setPhase moves the run to p. Every phase but the body sets the runtime's async context to the
// restricted marker, which a job keeps from where it was made: a reaction registered while a value
// was converted, a line formatted or the wrapper program ran keeps that mark when it runs later,
// during the drain, and restrictedJob refuses its tool and log calls. A reaction the body
// registered keeps the body's context wherever its promise is settled, and runs as body code.
func (e *execution) setPhase(p phase) {
	e.phase = p
	if e.rt == nil || e.closed {
		return
	}
	if p == phaseBody {
		e.rt.SetAsyncContext(e.bodyContext)
		return
	}
	e.rt.SetAsyncContext(e.intrinsics.restricted)
}

// restrictedJob reports whether the code running now was queued outside the script body.
func (e *execution) restrictedJob() bool {
	return e.rt.AsyncContext().StrictEqual(e.intrinsics.restricted)
}

// fail records cause as the run's fatal cause unless one is recorded already, cancels the run
// and closes the runtime, so nothing of the script runs after it: no catch, no finally. It is
// called on the runner goroutine, from a callback the script made.
func (e *execution) fail(cause error) {
	if e.fatal == nil {
		e.fatal = cause
	}
	e.cancel(cause)
	e.close()
}

// startClock starts the step budget: max_steps microseconds of computation (stepClock) from the compile on, tool
// calls not counted, ending the run with a sticky errStepLimit; it fails when the run ended waiting for a slot.
func (e *execution) startClock() error {
	if e.limits.MaxSteps <= 0 {
		return nil
	}
	// Held before start takes a slot, so the deferred stop frees it even if start panics.
	e.clock = &stepClock{ctx: e.ctx, budget: stepBudget(e.limits.MaxSteps), onSpent: func() { e.cancel(errStepLimit) }, read: e.clockRead}
	return e.clock.start()
}

// stepBudget is max_steps as computation time, a microsecond a step, saturated against overflow.
func stepBudget(steps int) time.Duration {
	return time.Duration(min(int64(steps), math.MaxInt64/int64(time.Microsecond))) * time.Microsecond
}

// pauseClock stops the budget for a tool call, giving back the slot; false, the run failed, if spent.
func (e *execution) pauseClock() bool {
	if e.clock != nil && !e.clock.pause() {
		e.fail(e.spent())
		return false
	}
	return true
}

// resumeClock restarts the budget after a tool call, retaking a slot; a run that ended meanwhile fails.
func (e *execution) resumeClock() {
	if e.clock == nil || e.fatal != nil {
		return
	}
	if err := e.clock.start(); err != nil {
		e.fail(contextError(err))
	}
}

// stepClock measures a run's computation against its budget. On Linux (lockThread) it charges the CPU time of
// the script's OS thread, held locked with a compute slot while it computes, so waiting for a CPU, a slot or a
// tool is never charged; elsewhere wall time with an allowance. Its timer ends the run once the budget is spent.
type stepClock struct {
	mu        sync.Mutex
	ctx       context.Context // the run's: a wait for a compute slot ends with it
	budget    time.Duration
	spent     time.Duration // charged before the current slice
	running   bool          // a slice is open
	clock     threadClock   // the slice's clock
	read      func() time.Duration
	started   time.Duration // the clock's reading when the slice started
	locked    bool          // the runner goroutine holds a compute slot and its thread
	timer     *time.Timer
	onSpent   func()
	cancelled bool // the budget was found spent, or the clock stopped
}

// start opens a slice once the script's goroutine holds a compute slot and arms the timer for what is left of
// the budget (made on the first start, read set by tests is its clock); it fails when the run ended during that wait.
func (c *stepClock) start() error {
	if err := c.startSlice(); err != nil {
		return err
	}
	c.mu.Lock()
	if left := max(c.budget-c.spent, 0); c.timer == nil {
		c.timer = time.AfterFunc(left, c.check)
	} else {
		c.timer.Reset(left)
	}
	c.mu.Unlock()
	return nil
}

// startSlice takes a compute slot where threads are locked (an uncharged wait), locks the thread and reads its clock, without c.mu.
func (c *stepClock) startSlice() error {
	if lockThread {
		select {
		case computeSlots <- struct{}{}:
		case <-c.ctx.Done():
			return endCause(c.ctx)
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if lockThread {
		runtime.LockOSThread()
		c.locked = true
	}
	c.clock = currentThreadClock()
	c.started = c.now()
	c.running = true
	return nil
}

// now reads the slice's clock. c.mu is held.
func (c *stepClock) now() time.Duration {
	if c.read != nil {
		return c.read()
	}
	return c.clock.read()
}

// charged returns the computation charged so far. c.mu is held.
func (c *stepClock) charged() time.Duration {
	if !c.running {
		return c.spent
	}
	return c.spent + c.now() - c.started
}

// check, on the timer's goroutine, ends a run whose budget is spent and rearms the timer otherwise.
func (c *stepClock) check() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cancelled || !c.running {
		return
	}
	if left := c.budget - c.charged(); left > 0 {
		c.timer.Reset(left)
		return
	}
	c.cancelled = true
	c.onSpent()
}

// settle charges the open slice and reports whether the budget is spent, calling onSpent if needed;
// a nil clock, no budget, is never spent.
func (c *stepClock) settle() bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.cancelled && c.charged() >= c.budget {
		c.cancelled = true
		c.onSpent()
	}
	return c.cancelled
}

// pause ends the slice and gives back the slot and the thread; false when the budget is spent.
func (c *stepClock) pause() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.timer.Stop()
	c.spent = c.charged()
	c.running = false
	c.release()
	return !c.cancelled && c.spent < c.budget
}

// stop ends the clock and gives back the slot and thread on every exit, also after an unfinished start; a second stop, or a nil clock, finds nothing.
func (c *stepClock) stop() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.timer != nil { // nil when start did not finish
		c.timer.Stop()
	}
	c.cancelled = true
	c.running = false
	c.release()
}

// release unlocks the runner from its thread and gives back its slot; c.mu is held.
func (c *stepClock) release() {
	if c.locked {
		c.locked = false
		runtime.UnlockOSThread()
		<-computeSlots
	}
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

// endCause is what ended ctx: the step budget, else ctx.Err(), so a parent's cause never hides a deadline.
func endCause(ctx context.Context) error {
	if cause := context.Cause(ctx); errors.Is(cause, errStepLimit) {
		return cause
	}
	return ctx.Err()
}

// contextError is the model-facing error of an ended run: step budget, deadline or cancellation.
func contextError(err error) error {
	if errors.Is(err, errStepLimit) {
		return errStepLimit
	}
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
	if e.ctx.Err() != nil {
		// The deadline, the step budget or a cancellation ended the run; inside an async body
		// the interrupt arrives as the promise's rejection, so its cause is read from the run.
		return contextError(endCause(e.ctx))
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return contextError(err)
	}
	if isMemoryLimit(err) {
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
	e.setPhase(phaseDone)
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
		return contextError(endCause(e.ctx))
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
