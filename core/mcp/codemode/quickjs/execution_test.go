//go:build !tinygo && !wasm

package quickjs

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	qjs "github.com/go-quickjs/go-quickjs"
	"github.com/maximhq/bifrost/core/mcp/codemode"
	"github.com/maximhq/bifrost/core/schemas"
)

// recordingLogger keeps debug lines.
type recordingLogger struct {
	schemas.Logger
	mu    sync.Mutex
	lines []string
}

// Debug records one debug line.
func (l *recordingLogger) Debug(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, fmt.Sprintf(format, args...))
}

// runScript runs source with the default limits and returns the body's return value as a
// string, or the model-facing error.
func runScript(t testing.TB, ctx context.Context, source string, install func(*execution) error) (string, error) {
	t.Helper()
	var out string
	err := execute(ctx, options{
		limits:  schemas.MCPCodeModeLimits{}.WithDefaults(),
		source:  source,
		install: install,
		finish: func(e *execution, v qjs.Value) (err error) {
			out, err = textUnderRun(e, v)
			return err
		},
	})
	return out, err
}

// textUnderRun converts v to a string inside a call bound to the run's context, as render does, so
// a script's toString is stopped by the run's deadline and cancellation like any other script code.
func textUnderRun(e *execution, v qjs.Value) (string, error) {
	var out string
	read, err := e.rt.Encode(func() { out = v.String() })
	if err != nil {
		return "", err
	}
	if _, err := read.CallContext(e.ctx); err != nil {
		return "", err
	}
	return out, nil
}

// mustRun runs source and returns its result as text, failing the test on an error.
func mustRun(t *testing.T, source string) string {
	t.Helper()
	out, err := runScript(t, context.Background(), source, nil)
	if err != nil {
		t.Fatalf("%q: %v", source, err)
	}
	return out
}

// Source that breaks out of the wrapper runs with nothing installed and stays strict.
func TestWrapperEscapes(t *testing.T) {
	installed := func(e *execution) error { return e.rt.Set("tool", func() int { return 1 }) }
	if _, err := runScript(t, context.Background(), `}); tool(); (function(){ return 1`, installed); err == nil || !strings.Contains(err.Error(), "tool is not defined") {
		t.Fatalf("a call from the wrapper's init must fail: %v", err)
	}
	_, err := runScript(t, context.Background(), `}); with ({}) {} (function(){ return 1`, nil)
	var script *scriptError
	if !errors.As(err, &script) || script.kind != codemode.ExecutionErrorTypeSyntax {
		t.Fatalf("sloppy mode through an escape must be a syntax error: %v", err)
	}
	// Jobs the wrapper's init queues run before the body, and still find no module loader.
	out, err := runScript(t, context.Background(), `}); import("x").then(() => { globalThis.loaded = 1 }, (e) => { globalThis.failed = 1 }); (function(){ return String(globalThis.loaded) + "/" + String(globalThis.failed)`, nil)
	if err != nil || out != "undefined/1" {
		t.Fatalf("import() from the wrapper's init: %q %v", out, err)
	}
	if _, err := runScript(t, context.Background(), `}); ({ a: 1`, nil); err == nil || !strings.Contains(err.Error(), "function") {
		t.Fatalf("a wrapper that yields no function must be refused: %v", err)
	}
}

// An error names positions in the script's own lines, never the wrapper's.
func TestErrorPositionsUseTheScriptsLines(t *testing.T) {
	for _, tc := range []struct{ source, want string }{
		{`throw new Error("first")`, "code.js:1:"},
		{"let a = 1\nlet b = 2\nthrow new Error(\"last\")", "code.js:3:"},
		{"let a = 1\nlet b = (", "code.js:2:"},
		{"let a = 1\n/* never closed", "code.js:2:"},
		{"return {\n", "code.js:2:"},
		{"x = ;", "code.js:1:"},
		// The engine numbers lines by LF only, and the clamp counts the same way, so a position
		// after CR, U+2028 or U+2029 stays the engine's own.
		{"let a = 1\u2028throw new Error(\"last\")", "code.js:1:17"},
		{"let a = 1\u2029throw new Error(\"last\")", "code.js:1:17"},
		{"let a = 1\rthrow new Error(\"last\")", "code.js:1:17"},
		{"let a = 1\r\nlet b = 2\r\nthrow new Error(\"last\")", "code.js:3:"},
	} {
		_, err := runScript(t, context.Background(), tc.source, nil)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%q: want %s, got %v", tc.source, tc.want, err)
		}
		if err != nil && (strings.Contains(err.Error(), bootstrapName) || strings.Contains(err.Error(), ".go:")) {
			t.Errorf("%q leaks internals: %v", tc.source, err)
		}
	}
	_, err := runScript(t, context.Background(), "function f(n) { return n ? f(n - 1) : g() }\nreturn f(50)", nil)
	if err == nil || strings.Count(err.Error(), "\n") > maxErrorLines+2 || !strings.Contains(err.Error(), "g is not defined") {
		t.Fatalf("a deep trace must keep the message and stay bounded: %v", err)
	}
}

// A panic inside the engine is recovered and reaches the model as the internal error only.
func TestEnginePanicIsAnInternalError(t *testing.T) {
	for name, install := range map[string]func(*execution) error{
		"install": func(*execution) error { panic("injected panic") },
		"callback": func(e *execution) error {
			return e.rt.Set("boom", func() { panic("injected panic") })
		},
	} {
		logger := &recordingLogger{}
		err := execute(context.Background(), options{limits: schemas.MCPCodeModeLimits{}.WithDefaults(), source: `boom(); return 1`, logger: logger, install: install})
		if err != errInternal {
			t.Fatalf("%s: want the internal error, got %v", name, err)
		}
		if len(logger.lines) == 0 || !strings.Contains(strings.Join(logger.lines, "\n"), "injected panic") || !strings.Contains(strings.Join(logger.lines, "\n"), "goroutine") {
			t.Fatalf("%s: the stack must go to the debug log: %q", name, logger.lines)
		}
		if strings.Contains(err.Error(), "goroutine") || strings.Contains(err.Error(), "injected") {
			t.Fatalf("%s: the model sees internals: %v", name, err)
		}
	}
}

// The source size, memory, deadline, cancellation and call depth limits each end a run.
func TestRuntimeLimits(t *testing.T) {
	limits := schemas.MCPCodeModeLimits{MaxSourceBytes: 16, MaxMemoryBytes: 4 << 20}.WithDefaults()
	if err := execute(context.Background(), options{limits: limits, source: strings.Repeat("1;", 20)}); err == nil || !strings.Contains(err.Error(), "source limit") {
		t.Fatalf("source limit: %v", err)
	}
	limits.MaxSourceBytes = 1 << 10
	err := execute(context.Background(), options{limits: limits, source: `try { const a = []; for (;;) a.push("x".repeat(1000) + a.length) } catch (e) { return "caught" } finally { return "finally" }`})
	if err == nil || !strings.Contains(err.Error(), "memory limit") {
		t.Fatalf("memory limit: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err = runScript(t, ctx, `try { for (;;) {} } finally { for (;;) {} }`, nil)
	if err == nil || !strings.Contains(err.Error(), "timed out") || time.Since(start) > 5*time.Second {
		t.Fatalf("deadline: %v after %v", err, time.Since(start))
	}
	// A stop that an async function swallows as a rejection still ends the run.
	ctx, cancel = context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err = runScript(t, ctx, `(async () => { for (;;) {} })(); return 1`, nil); err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("a swallowed deadline: %v", err)
	}
	cancelled, cancelNow := context.WithCancel(context.Background())
	cancelNow()
	if _, err := runScript(t, cancelled, `return 1`, nil); err == nil || !strings.Contains(err.Error(), "cancelled") {
		t.Fatalf("cancelled before start: %v", err)
	}
	if _, err := runScript(t, context.Background(), `function f() { return 1 + f() } return f()`, nil); err == nil || !strings.Contains(err.Error(), "call stack") {
		t.Fatalf("call depth: %v", err)
	}
}

// lateDeadline is a context whose deadline has passed but whose first Err reports none, so a run
// gets past its start check and meets the deadline while it sets up.
type lateDeadline struct {
	context.Context
	done  chan struct{}
	calls atomic.Int32
}

// Done is closed: the deadline has passed.
func (c *lateDeadline) Done() <-chan struct{} { return c.done }

// Err reports nothing on the first call, then the deadline.
func (c *lateDeadline) Err() error {
	if c.calls.Add(1) == 1 {
		return nil
	}
	return context.DeadlineExceeded
}

// A deadline that ends the run while the runtime is being set up is the timeout, not an engine
// failure.
func TestDeadlineDuringSetupIsATimeout(t *testing.T) {
	ctx := &lateDeadline{Context: context.Background(), done: make(chan struct{})}
	close(ctx.done)
	_, err := runScript(t, ctx, `return 1`, nil)
	if err == nil || err.Error() != "code mode execution timed out" {
		t.Fatalf("deadline during setup: %v", err)
	}
}

// A cancellation, or a fatal cause, that arrives while the returned value is read ends the run:
// the result is not accepted.
func TestCancellationDuringFinishEndsTheRun(t *testing.T) {
	limits := schemas.MCPCodeModeLimits{}.WithDefaults()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	err := execute(ctx, options{limits: limits, source: `return 1`, finish: func(*execution, qjs.Value) error { cancel(); return nil }})
	if err == nil || err.Error() != "code mode execution cancelled" {
		t.Fatalf("cancelled during finish: %v", err)
	}
}

// TestResultConversionStopsAtTheDeadline pins that converting a returned value runs under the
// run's deadline: an object whose toString never returns ends the run as the timeout instead of
// holding the goroutine.
func TestResultConversionStopsAtTheDeadline(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	done := make(chan error, 1)
	go func() {
		_, err := runScript(t, ctx, `return {toString() { for (;;) {} }}`, nil)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil || err.Error() != "code mode execution timed out" {
			t.Fatalf("want the timeout, got %v after %v", err, time.Since(start))
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the conversion outlived the run's deadline")
	}
}

// TestErrorRenderingIsBounded checks that reading an uncaught exception's message and stack,
// which can run the script's own code (a toString, a getter, a Proxy trap), stays under the run's
// deadline and cancellation, and that an ordinary exception still renders as before.
func TestErrorRenderingIsBounded(t *testing.T) {
	endless := []string{
		`throw {toString() { for (;;) {} }}`,
		`throw new Proxy({}, {get() { for (;;) {} }})`,
		`const e = new Error("m"); Object.defineProperty(e, "message", {get() { for (;;) {} }}); throw e`,
		`throw Object.create(null, {toString: {value() { while (true) {} }}})`,
	}
	for _, source := range endless {
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		start := time.Now()
		_, err := runScript(t, ctx, source, nil)
		cancel()
		if err == nil || err.Error() != "code mode execution timed out" || time.Since(start) > 2*time.Second {
			t.Errorf("%s: %v after %v, want a timeout within the deadline", source, err, time.Since(start))
		}
		ctx, cancel = context.WithCancel(context.Background())
		timer := time.AfterFunc(100*time.Millisecond, cancel)
		start = time.Now()
		_, err = runScript(t, ctx, source, nil)
		timer.Stop()
		cancel()
		if err == nil || err.Error() != "code mode execution cancelled" || time.Since(start) > 2*time.Second {
			t.Errorf("%s: %v after %v, want the cancellation", source, err, time.Since(start))
		}
	}
	for source, want := range map[string]string{
		`throw new TypeError("bad input")`:            "TypeError: bad input\n    at code.js:1:7",
		`throw "plain"`:                               "plain",
		`throw {toString() { return "custom" }}`:      "custom",
		`throw {toString() { throw new Error("x") }}`: "<object>",
		// Each conversion hook is read once: a getter that only answers its first read still converts.
		`let n = 0; throw { get toString() { if (n++) throw new Error("read twice"); return () => "custom"; } }`:                "custom",
		`let n = 0; throw { get [Symbol.toPrimitive]() { if (n++) throw new Error("read twice"); return () => "primitive"; } }`: "primitive",
		// An Error's name is converted before its message is read, as Error.prototype.toString does.
		`const e = new Error("old"); e.name = { toString() { e.message = "new"; return "N"; } }; throw e`: "N: new",
		`throw {valueOf() { return "from valueOf" }, toString: undefined}`:                                "from valueOf",
	} {
		_, err := runScript(t, context.Background(), source, nil)
		if err == nil || !strings.HasPrefix(err.Error(), want) {
			t.Errorf("%s: %v, want it to start with %q", source, err, want)
		}
	}
}

// TestErrorRenderingCopiesABoundedPrefix checks that describing an uncaught exception costs the
// host a bounded prefix of its message and stack, whatever their size: a multi-megabyte message, a
// thrown multi-megabyte string, a stack of a million lines and one of many script frames each cost
// at most a small multiple of the model-facing cap. The script returns a function that throws the
// value, and the test describes what that call throws, measuring the description alone against
// the description of a small error.
func TestErrorRenderingCopiesABoundedPrefix(t *testing.T) {
	if raceBuild() {
		t.Skip("the race detector allocates on its own; allocation counts are measured without it")
	}
	describe := func(setup string) (error, uint64) {
		var described error
		var allocated uint64
		err := execute(context.Background(), options{
			limits: schemas.MCPCodeModeLimits{}.WithDefaults(),
			source: setup + " return () => { throw v }",
			finish: func(e *execution, thrower qjs.Value) error {
				_, thrown := thrower.CallContext(e.ctx)
				allocated = ^uint64(0)
				for range 3 { // the least of three: the first call also warms the engine's caches
					runtime.GC()
					var before, after runtime.MemStats
					runtime.ReadMemStats(&before)
					described = e.describe(thrown)
					runtime.ReadMemStats(&after)
					allocated = min(allocated, after.TotalAlloc-before.TotalAlloc)
				}
				return nil
			},
		})
		if err != nil {
			t.Fatalf("%s: %v", setup, err)
		}
		return described, allocated
	}
	_, baseline := describe(`const v = new Error("m");`)
	for _, c := range []struct{ setup, want string }{
		{`const v = new Error("x".repeat(4 << 20));`, "Error: xxxx"},
		{`const v = "x".repeat(4 << 20);`, "xxxx"},
		{`const v = new Error("code.js:1:1 ".repeat(1 << 18));`, "Error: code.js:1:1 code.js:1:1"},
		{`const v = new Error("m"); v.stack = "\n".repeat(1 << 20);`, "Error: m"},
		{`const v = new Error("m"); v.stack = "    at f (code.js:9:1)\n".repeat(1 << 16);`, "Error: m\n    at f (code.js:1:1)"},
	} {
		described, allocated := describe(c.setup)
		if described == nil || !strings.HasPrefix(described.Error(), c.want) || len(described.Error()) > maxErrorBytes {
			t.Errorf("%s: %v, want a capped error starting with %q", c.setup, described, c.want)
		}
		if allocated > baseline+32*maxErrorBytes {
			t.Errorf("%s: describing it allocated %d bytes, a small error %d, want at most %d more", c.setup, allocated, baseline, 32*maxErrorBytes)
		}
	}
}

// raceBuild reports whether the test binary was built with the race detector.
func raceBuild() bool {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return false
	}
	for _, setting := range info.Settings {
		if setting.Key == "-race" {
			return setting.Value == "true"
		}
	}
	return false
}

// FuzzExecute runs hostile sources: none may panic, hang or leak a Go path or stack.
func FuzzExecute(f *testing.F) {
	for _, seed := range fuzzSeeds {
		f.Add(seed)
	}
	limits := schemas.MCPCodeModeLimits{MaxMemoryBytes: 8 << 20}.WithDefaults()
	f.Fuzz(func(t *testing.T, source string) {
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		done := make(chan error, 1)
		go func() {
			done <- execute(ctx, options{limits: limits, source: source, finish: func(e *execution, v qjs.Value) error { _, err := textUnderRun(e, v); return err }})
		}()
		select {
		case err := <-done:
			if err != nil && (leaksHostDiagnostics(err.Error(), source) || len(err.Error()) > maxErrorBytes) {
				t.Fatalf("model-facing error leaks or is unbounded: %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("execution did not end: %q", source)
		}
	})
}

// leaksHostDiagnostics reports whether a model-facing message carries a Go source position or a
// goroutine header that the script itself did not write: a script may throw any text, and that
// text is its own, not a leak.
func leaksHostDiagnostics(message, source string) bool {
	for _, marker := range []string{".go:", "goroutine "} {
		if strings.Contains(message, marker) && !strings.Contains(source, marker) {
			return true
		}
	}
	return false
}

// fuzzSeeds are hostile scripts: escapes, unbounded work, odd line terminators and encodings.
var fuzzSeeds = []string{
	`return 1`, `throw ".go:"`, `throw "goroutine "`, `}); (function(){`, `}); for(;;){} (function(){`, `}`, `})`, `/*`, `"\u2028"`, "return 1\u2028+1",
	`while (true) {}`, `function f(){ f() } f()`, `return "x".repeat(1 << 30)`, `throw { toString() { throw 1 } }`,
	`return new Proxy({}, { get() { throw 1 } })`, `Object.prototype.toJSON = () => { for(;;){} }; return {}`,
	`return import("x")`, `return (async () => { for(;;){} })()`, `Promise.resolve().then(() => { for(;;){} }); return 1`,
	"\x00\xff\xfe", `return [].constructor.constructor("return this")()`, `return eval`, `debugger; return 1`,
	`return Atomics.wait(new Int32Array(new SharedArrayBuffer(4)), 0, 0)`, `const a = []; a[1e9] = 1; return a.length`,
	`return await 1`, `await new Promise(() => {})`, `const f = () => Promise.resolve().then(f); f()`, `return { then(r) { r(r) } }`,
	`return { get then() { for (;;) {} } }`, `await Promise.reject(1)`, `const p = (async () => { throw new Error("x") })(); return 1`,
}

// BenchmarkErrorRendering measures a run that ends on an uncaught exception, from the throw to the
// model-facing error: a small error, a message far past the cap, and a stack of many frames.
func BenchmarkErrorRendering(b *testing.B) {
	for _, bc := range []struct{ name, source string }{
		{"small", `throw new Error("small")`},
		{"huge message", `throw new Error("x".repeat(1 << 20))`},
		{"deep stack", `function f(n) { if (n === 0) throw new Error("deep"); return f(n - 1) } f(2000)`},
	} {
		b.Run(bc.name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				if _, err := runScript(b, context.Background(), bc.source, nil); err == nil {
					b.Fatal("the script must fail")
				}
			}
		})
	}
}
