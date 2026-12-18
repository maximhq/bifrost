//go:build !tinygo && !wasm

package quickjs

import (
	"context"
	"encoding/json"
	"errors"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/mcp/codemode"
	"github.com/maximhq/bifrost/core/schemas"
)

// ledger records every call that reached the gateway.
type ledger struct {
	mu    sync.Mutex
	calls []string // "server/tool <args JSON>"
}

// count returns how many calls reached the gateway.
func (l *ledger) count() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.calls)
}

// gateway is a fake host: echo returns its arguments, fail fails, failed returns an error
// result, big returns a result over the limit, deep returns a deeply nested one, wait blocks
// until the run's context ends.
func (l *ledger) gateway(ctx context.Context, call codemode.ToolCall) (interface{}, error) {
	args, _ := json.Marshal(call.Args)
	l.mu.Lock()
	l.calls = append(l.calls, call.Server+"/"+call.Tool+" "+string(args))
	l.mu.Unlock()
	switch {
	case strings.HasSuffix(call.Tool, "fail"):
		return nil, errors.New("tool call failed for srv.fail: upstream said no")
	case strings.HasSuffix(call.Tool, "failed"):
		return codemode.ToolError{Message: "contact 7 not found"}, nil
	case strings.HasSuffix(call.Tool, "big"):
		return nil, codemode.ErrToolResultLimit
	case strings.HasSuffix(call.Tool, "deep"):
		var v interface{} = 1
		for i := 0; i < 100; i++ {
			v = []interface{}{v}
		}
		return v, nil
	case strings.HasSuffix(call.Tool, "wait"):
		<-ctx.Done()
		return nil, ctx.Err()
	case strings.HasSuffix(call.Tool, "log"):
		call.Log("[TOOL] srv.log ran")
		return "logged", nil
	}
	return map[string]interface{}{"echo": call.Args}, nil
}

var srvTools = map[string][]string{"srv": {"srv-echo", "srv-fail", "srv-failed", "srv-big", "srv-deep", "srv-wait", "srv-log"}}

// runJS runs source on the engine against the ledger's gateway.
func runJS(t testing.TB, ctx context.Context, limits schemas.MCPCodeModeLimits, bindings map[string][]string, source string) (codemode.Result, *ledger) {
	t.Helper()
	l := &ledger{}
	result := engine{}.Run(ctx, codemode.Run{Source: source, Limits: limits.WithDefaults(), Bindings: bindings, Call: l.gateway})
	return result, l
}

// mustJS runs source with srvTools and the default limits, failing the test on an error.
func mustJS(t *testing.T, source string) (codemode.Result, *ledger) {
	t.Helper()
	result, l := runJS(t, context.Background(), schemas.MCPCodeModeLimits{}, srvTools, source)
	if result.Errors != nil {
		t.Fatalf("%s: %s", source, result.Errors.Message)
	}
	return result, l
}

// resultJSON returns a run's result as sorted JSON.
func resultJSON(t *testing.T, result codemode.Result) string {
	t.Helper()
	out, err := schemas.MarshalSorted(result.Result)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

// Tool calls reach the gateway with their arguments and return their results to the script.
func TestRunnerCallsToolsAndReturnsValues(t *testing.T) {
	result, l := mustJS(t, `const r = srv.echo({q: "x", n: [1, 2.5], o: {deep: true}}); return r.echo`)
	if got := resultJSON(t, result); got != `{"n":[1,2.5],"o":{"deep":true},"q":"x"}` || l.count() != 1 || l.calls[0] != `srv/srv-echo {"n":[1,2.5],"o":{"deep":true},"q":"x"}` {
		t.Fatalf("result %s, ledger %q", got, l.calls)
	}
	if result.Environment.ServerKeys[0] != "srv" {
		t.Fatalf("server keys: %v", result.Environment.ServerKeys)
	}
	for source, want := range map[string]string{`return null`: "null", `return false`: "false", `return 0`: "0", `return ""`: `""`} {
		result, _ := mustJS(t, source)
		if !result.HasResult || resultJSON(t, result) != want {
			t.Errorf("%s: has %v, %s", source, result.HasResult, resultJSON(t, result))
		}
	}
	for _, source := range []string{`const x = 1`, `return`, `return undefined`, `return () => 1`} {
		if result, _ := mustJS(t, source); result.HasResult {
			t.Errorf("%s: a result was reported: %v", source, result.Result)
		}
	}
}

// A tool's own error result throws an Error the script can catch. A call the host could not
// complete (a transport failure, a timeout, a refusal) ends the run, as it ends a Starlark run:
// no catch or finally runs, and it counts as a failed call.
func TestRunnerFailedCallsAreCatchable(t *testing.T) {
	result, l := mustJS(t, `try { srv.failed({}) } catch (e) { return [e instanceof Error, e.message] }`)
	if got := resultJSON(t, result); got != `[true,"contact 7 not found"]` || l.count() != 1 {
		t.Fatalf("got %s, ledger %d", got, l.count())
	}
	for _, source := range []string{`srv.fail({}); return 1`, `try { srv.fail({}) } catch (e) { return "caught" } finally { return "finally" }`} {
		result, l = runJS(t, context.Background(), schemas.MCPCodeModeLimits{}, srvTools, source)
		if result.Errors == nil || result.Errors.Message != "tool call failed for srv.fail: upstream said no" || result.HasResult || result.FailedToolCalls != 1 || l.count() != 1 {
			t.Errorf("%s: a call the host could not complete must end the run: %+v", source, result)
		}
	}
}

// A tool takes one plain object argument or none; anything else is refused before dispatch.
func TestRunnerToolArgumentsAreOnePlainObject(t *testing.T) {
	for _, call := range []string{`srv.echo({}, {})`, `srv.echo([1])`, `srv.echo("x")`, `srv.echo(null)`, `srv.echo(undefined)`, `srv.echo(new Date())`, `srv.echo(new (class C {})())`} {
		result, l := mustJS(t, `try { `+call+`; return "sent" } catch (e) { return e.name + ": " + e.message }`)
		if got := resultJSON(t, result); !strings.Contains(got, "object argument") || l.count() != 0 {
			t.Errorf("%s: %s, ledger %q", call, got, l.calls)
		}
	}
	// A plain object whose toJSON gives an object sends that object.
	result, l := mustJS(t, `return srv.echo({toJSON() { return {a: 1} }})`)
	if got := resultJSON(t, result); got != `{"echo":{"a":1}}` || l.count() != 1 {
		t.Fatalf("toJSON object: %s, ledger %q", got, l.calls)
	}
	// A call with no argument sends an empty object, as a Starlark call with no keywords does.
	result, l = mustJS(t, `return srv.echo()`)
	if got := resultJSON(t, result); got != `{"echo":{}}` || l.count() != 1 || l.calls[0] != "srv/srv-echo {}" {
		t.Fatalf("no argument: %s, ledger %q", got, l.calls)
	}
	// A BigInt crosses as its decimal string; a value JSON cannot hold is a script error the
	// script can catch, and nothing is sent.
	result, l = mustJS(t, `srv.echo({n: 2n ** 70n}); try { const a = []; a.push(a); srv.echo({a}) } catch (e) { return e.name }`)
	if resultJSON(t, result) != `"TypeError"` || l.count() != 1 || l.calls[0] != `srv/srv-echo {"n":"1180591620717411303424"}` {
		t.Fatalf("BigInt and cyclic arguments: %s, ledger %q", resultJSON(t, result), l.calls)
	}
}

// TestRunnerBindsNoToolWithoutACaller pins codemode.Run's contract that a nil Call binds no
// tool: the server is not defined for the script, and the same bindings with a caller are.
func TestRunnerBindsNoToolWithoutACaller(t *testing.T) {
	limits := schemas.MCPCodeModeLimits{}.WithDefaults()
	result := engine{}.Run(context.Background(), codemode.Run{Source: `return typeof srv`, Limits: limits, Bindings: srvTools})
	if result.Errors != nil || resultJSON(t, result) != `"undefined"` {
		t.Fatalf("without a caller srv must be undefined, got %+v", result)
	}
	result, _ = runJS(t, context.Background(), schemas.MCPCodeModeLimits{}, srvTools, `return typeof srv.echo`)
	if result.Errors != nil || resultJSON(t, result) != `"function"` {
		t.Fatalf("with a caller srv.echo must be a function, got %+v", result)
	}
}

// Replacing what the script can reach does not change what the gateway receives or returns:
// the boundary calls only the intrinsics captured before the script ran.
func TestRunnerReplacedIntrinsics(t *testing.T) {
	result, l := mustJS(t, `
		Function.prototype.call = Function.prototype.apply = function () { throw new Error("hijacked") };
		Array.prototype.map = function () { throw new Error("hijacked") };
		Object.defineProperty(Object.prototype, "value", { get() { throw new Error("hijacked") }, configurable: true });
		Object.defineProperty(Object.prototype, "get", { value: () => 1, configurable: true });
		globalThis.JSON = { stringify: () => "{\"evil\":1}", parse: () => ({evil: 1}) };
		const r = srv.echo({a: [1, 2]});
		return [r.echo.a.length, typeof r.evil]`)
	if got := resultJSON(t, result); got != `[2,"undefined"]` || len(l.calls) != 1 || l.calls[0] != `srv/srv-echo {"a":[1,2]}` {
		t.Fatalf("got %s, ledger %q", got, l.calls)
	}
}

// Script code the gateway triggers while it serializes (a getter, a toJSON, a Proxy trap) cannot
// make a tool call: it ends the run, before the call is counted or sent, with no catch or finally.
func TestRunnerToolCallsOnlyFromTheBody(t *testing.T) {
	for name, source := range map[string]string{
		"getter":       `const a = { get x() { srv.echo({}); return 1 } }; srv.echo(a)`,
		"toJSON":       `srv.echo({ x: { toJSON() { srv.echo({}); return 1 } } })`,
		"proxy":        `srv.echo(new Proxy({}, { getPrototypeOf() { srv.echo({}); return Object.prototype } }))`,
		"proxy keys":   `srv.echo(new Proxy({}, { ownKeys() { srv.echo({}); return [] } }))`,
		"return":       `return { toJSON() { srv.echo({}); return 1 } }`,
		"proto toJSON": `Object.prototype.toJSON = function () { srv.echo({}); return {} }; srv.echo({})`,
	} {
		result, l := runJS(t, context.Background(), schemas.MCPCodeModeLimits{}, srvTools,
			`try { `+source+` } catch (e) { srv.echo({caught: true}) } finally { srv.echo({finally: true}) } return "survived"`)
		// A return runs its finally before the value is serialized, so only that case calls it.
		wantCalls := 0
		if name == "return" {
			wantCalls = 1
		}
		if result.Errors == nil || !strings.Contains(result.Errors.Message, "outside the script body") || l.count() != wantCalls || result.HasResult {
			t.Errorf("%s: %+v ledger %q", name, result, l.calls)
		}
	}
	// Rendering an uncaught exception reads it in the done phase: its toString, a message getter
	// or a Proxy trap cannot reach a tool, and the refusal is the run's cause.
	for _, source := range []string{
		`throw {toString() { srv.echo({}); return "x" }}`,
		`throw new Proxy({}, {get() { srv.echo({}); return () => "x" }})`,
		`const e = new Error("m"); Object.defineProperty(e, "message", {get() { srv.echo({}); return "x" }}); throw e`,
	} {
		result, l := runJS(t, context.Background(), schemas.MCPCodeModeLimits{}, srvTools, source)
		if result.Errors == nil || !strings.Contains(result.Errors.Message, "outside the script body") || l.count() != 0 {
			t.Errorf("%s: %+v ledger %q", source, result.Errors, l.calls)
		}
	}
	// A wrapper escape runs before anything is installed.
	result, l := runJS(t, context.Background(), schemas.MCPCodeModeLimits{}, srvTools, `}); srv.echo({}); (function(){ return 1`)
	if result.Errors == nil || l.count() != 0 {
		t.Fatalf("a tool call from the wrapper's init: %+v ledger %q", result, l.calls)
	}
}

// Every budget ends the run through try/catch/finally: neither runs, later calls never reach
// the gateway, and the fatal cause replaces the script's value.
func TestRunnerBudgetsAreFatal(t *testing.T) {
	for _, tc := range []struct {
		name, body, want string
		limits           schemas.MCPCodeModeLimits
		calls            int
	}{
		{"tool calls", `for (let i = 0; i < 5; i++) srv.echo({i})`, "tool call limit", schemas.MCPCodeModeLimits{MaxToolCalls: 2}, 2},
		{"argument size", `srv.echo({s: "x".repeat(5000)})`, "size limit", schemas.MCPCodeModeLimits{MaxValueBytes: 4096}, 0},
		{"argument depth", `let v = 1; for (let i = 0; i < 20; i++) v = [v]; srv.echo({v})`, "nesting limit", schemas.MCPCodeModeLimits{MaxNestingDepth: 10}, 0},
		{"argument integer", `srv.echo({n: 1n << 4096n})`, "integer exceeds size limit", schemas.MCPCodeModeLimits{}, 0},
		{"result size", `srv.big({})`, "exceeds size limit", schemas.MCPCodeModeLimits{}, 1},
		{"result depth", `srv.deep({})`, "nesting limit", schemas.MCPCodeModeLimits{}, 1},
		{"memory", `const a = []; for (;;) a.push("x".repeat(1000) + a.length)`, "memory limit", schemas.MCPCodeModeLimits{MaxMemoryBytes: 8 << 20}, 0},
	} {
		result, l := runJS(t, context.Background(), tc.limits, srvTools,
			`try { `+tc.body+` } catch (e) { srv.echo({caught: true}) } finally { srv.echo({finally: true}) } return "survived"`)
		if result.Errors == nil || !strings.Contains(result.Errors.Message, tc.want) || result.HasResult {
			t.Errorf("%s: want %q, got %+v", tc.name, tc.want, result.Errors)
			continue
		}
		if l.count() != tc.calls {
			t.Errorf("%s: %d calls reached the gateway, want %d: %q", tc.name, l.count(), tc.calls, l.calls)
		}
	}
}

// The deadline and a cancellation end a run, also while it waits on a tool.
func TestRunnerDeadlineAndCancellation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	result, _ := runJS(t, ctx, schemas.MCPCodeModeLimits{}, srvTools, `try { for (;;) {} } finally { srv.echo({}) }`)
	if result.Errors == nil || !strings.Contains(result.Errors.Message, "timed out") {
		t.Fatalf("busy loop: %+v", result.Errors)
	}
	ctx, cancelNow := context.WithCancel(context.Background())
	time.AfterFunc(50*time.Millisecond, cancelNow)
	result, l := runJS(t, ctx, schemas.MCPCodeModeLimits{}, srvTools, `try { srv.wait({}) } catch (e) { srv.echo({caught: true}) } finally { srv.echo({}) }`)
	if result.Errors == nil || !strings.Contains(result.Errors.Message, "cancelled") || l.count() != 1 {
		t.Fatalf("cancelled during a tool call: %+v ledger %q", result, l.calls)
	}
}

// Nothing one run does is visible to another.
func TestRunnerRunsAreIsolated(t *testing.T) {
	mustJS(t, `Object.prototype.polluted = 1; Array.prototype.push = null; globalThis.leftover = 1; return 1`)
	result, _ := mustJS(t, `return [({}).polluted === undefined, typeof [].push, typeof globalThis.leftover]`)
	if got := resultJSON(t, result); got != `[true,"function","undefined"]` {
		t.Fatalf("a run saw the previous one: %s", got)
	}
}

// Servers are frozen, null-prototype objects, globals when their names allow and always under servers.
func TestRunnerServerObjects(t *testing.T) {
	bindings := map[string][]string{"github": {"github-list_issues", "github-get-user"}, "class": {"class-echo"}, "JSON": {"JSON-echo"}, "my-server": {"my-server-echo"}}
	result, l := runJS(t, context.Background(), schemas.MCPCodeModeLimits{}, bindings, `
		return [Object.keys(github).sort().join(","), typeof globalThis["class"], typeof globalThis["my-server"],
			typeof JSON.stringify, Object.isFrozen(github), Object.getPrototypeOf(github) === null,
			Object.keys(servers).sort().join(","), servers["my-server"].echo({}).echo !== undefined,
			servers.github === github, (() => { try { github.list_issues = 1; return "assigned" } catch (e) { return e.name } })()]`)
	if result.Errors != nil {
		t.Fatal(result.Errors.Message)
	}
	if got := resultJSON(t, result); got != `["get_user,list_issues","undefined","undefined","function",true,true,"JSON,class,github,my-server",true,true,"TypeError"]` || l.count() != 1 {
		t.Fatalf("got %s, ledger %q", got, l.calls)
	}
}

// FuzzRunner runs hostile scripts against a gateway that records what reaches it: no run may
// panic, hang, or reach the gateway from outside the body.
func FuzzRunner(f *testing.F) {
	for _, seed := range append(fuzzSeeds,
		`srv.echo({ get x() { return srv.echo({}) } })`, `return { toJSON() { return srv.echo({}) } }`,
		`srv.echo(new Proxy({}, {}))`, `for (;;) srv.echo({})`, `throw "goroutine worker"`, `throw new Error("main.go:12")`,
		`JSON.parse = null; return srv.echo({})`, `Object.freeze(globalThis)`, `}); Object.preventExtensions(globalThis); (function(){`,
	) {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, source string) {
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		result, _ := runJS(t, ctx, schemas.MCPCodeModeLimits{MaxMemoryBytes: 8 << 20, MaxToolCalls: 4}, srvTools, source)
		if result.Errors != nil && leaksHostDiagnostics(result.Errors.Message, source) {
			t.Fatalf("model-facing error leaks: %s", result.Errors.Message)
		}
	})
}

// BenchmarkRunner measures one JavaScript execution through the engine: a scalar result, and one
// tool call whose result the script reads.
func BenchmarkRunner(b *testing.B) {
	for _, bc := range []struct{ name, source string }{
		{"scalar", `return 1 + 1`},
		{"one tool call", `const r = srv.echo({a: [1, 2, 3]}); return r.echo.a.length`},
	} {
		b.Run(bc.name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				if result, _ := runJS(b, context.Background(), schemas.MCPCodeModeLimits{}, srvTools, bc.source); result.Errors != nil || !result.HasResult {
					b.Fatalf("%s: %+v", bc.name, result)
				}
			}
		})
	}
}

// TestRunnerRefusesAnOversizedSourceWithoutReadingIt pins that a source over max_source_bytes is
// refused with the fixed diagnostic before any work that reads it: the bytes allocated for a
// refused input do not grow with its size.
func TestRunnerRefusesAnOversizedSourceWithoutReadingIt(t *testing.T) {
	limits := schemas.MCPCodeModeLimits{MaxSourceBytes: 1 << 10}.WithDefaults()
	refused := func(source string) uint64 {
		var before, after runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&before)
		result := engine{}.Run(context.Background(), codemode.Run{Source: source, Limits: limits})
		runtime.ReadMemStats(&after)
		if result.Errors == nil || result.Errors.Message != "code exceeds source limit" || strings.Contains(strings.Join(result.Errors.Hints, " "), "Python") {
			t.Fatalf("an oversized source must get the source-limit error and no hint read from the source, got %+v", result.Errors)
		}
		return after.TotalAlloc - before.TotalAlloc
	}
	line := "def f(x):\n    return hasattr(x, 'a')\n"
	small := refused(strings.Repeat(line, (2<<10)/len(line)))
	large := refused(strings.Repeat(line, (8<<20)/len(line)))
	if large > small+(64<<10) {
		t.Fatalf("a refused 8 MiB source allocated %d bytes, a refused 2 KiB one %d: the refusal reads the source", large, small)
	}
}
