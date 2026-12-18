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

	qjs "github.com/go-quickjs/go-quickjs"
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
	case strings.HasSuffix(call.Tool, "secret"):
		return nil, &codemode.UpstreamError{Server: call.Server, Tool: "secret", Public: "the upstream call failed",
			Cause: errors.New("dial unix /home/ops/private/mcp.sock: connect: no such file\ngoroutine 7 [running]:\nmain.dial(/home/ops/src/main.go:12)")}
	case strings.HasSuffix(call.Tool, "public"):
		return nil, &codemode.PublicError{Message: `tool "srv-public" is not in tools_to_execute for this client`}
	case strings.HasSuffix(call.Tool, "rewritten"):
		// A post-hook rewrote the failure's message and kept the upstream error as its cause.
		return nil, &codemode.PublicError{Message: "the plugin's own reason", Cause: &codemode.UpstreamError{Server: call.Server, Tool: "rewritten",
			Public: "the upstream call failed", Cause: errors.New("dial unix /home/ops/private/mcp.sock")}}
	case strings.HasSuffix(call.Tool, "multiline"):
		return nil, errors.New("plugin refused the call\n/home/ops/private/plugin.go:40")
	case strings.HasSuffix(call.Tool, "reported"):
		return nil, &codemode.ToolReportedError{Message: "quota exceeded"}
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
		if result.Errors == nil || result.Errors.Message != "tool call failed for srv.fail" || result.HasResult || result.FailedToolCalls != 1 || l.count() != 1 {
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
	// An argument whose JSON form is not an object is refused before dispatch, never sent as {}.
	for _, arg := range []string{`{toJSON() { return [1, 2] }}`, `{toJSON() { return "s" }}`, `{toJSON() { return undefined }}`, `{toJSON() { return null }}`} {
		result, l := mustJS(t, `try { srv.echo(`+arg+`); return "sent" } catch (e) { return e.message }`)
		if got := resultJSON(t, result); !strings.Contains(got, "plain object argument") || l.count() != 0 {
			t.Errorf("%s: %s, ledger %q", arg, got, l.calls)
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
		"log":          `console.log({ toJSON() { srv.echo({}); return 1 } })`,
		"proto toJSON": `Object.prototype.toJSON = function () { srv.echo({}); return {} }; srv.echo({})`,
	} {
		result, l := runJS(t, context.Background(), schemas.MCPCodeModeLimits{}, srvTools,
			`try { `+source+` } catch (e) { print("caught") } finally { print("finally") } return "survived"`)
		// A return runs its finally before the value is serialized, so only that case logs it.
		wantLogs := 0
		if name == "return" {
			wantLogs = 1
		}
		if result.Errors == nil || !strings.Contains(result.Errors.Message, "outside the script body") || l.count() != 0 || len(result.Logs) != wantLogs || result.HasResult {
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

// A call the host could not complete ends the run with what a model may see: an upstream
// failure's public reason, never its own text (paths, stacks), and the first line of any other
// error. A tool that reported a failure in its text throws an Error the script can catch.
func TestRunnerHostErrorsArePublic(t *testing.T) {
	tools := map[string][]string{"srv": {"srv-secret", "srv-multiline", "srv-public", "srv-rewritten", "srv-reported", "srv-echo"}}
	for tool, want := range map[string]string{
		"rewritten": "the plugin's own reason",
		"secret":    "tool call failed for srv.secret: the upstream call failed",
		"multiline": "tool call failed for srv.multiline",
		"public":    "tool \"srv-public\" is not in tools_to_execute for this client",
	} {
		result, l := runJS(t, context.Background(), schemas.MCPCodeModeLimits{}, tools, `try { srv.`+tool+`({}) } catch (e) { srv.echo({}) } return 1`)
		if result.Errors == nil || result.Errors.Message != want || strings.Contains(result.Errors.Message, "/home") || result.FailedToolCalls != 1 || l.count() != 1 {
			t.Errorf("%s: %+v, ledger %q", tool, result.Errors, l.calls)
		}
	}
	result, _ := runJS(t, context.Background(), schemas.MCPCodeModeLimits{}, tools, `try { srv.reported({}) } catch (e) { return [e instanceof Error, e.message] }`)
	if result.Errors != nil || resultJSON(t, result) != `[true,"quota exceeded"]` || result.FailedToolCalls != 1 {
		t.Fatalf("a reported failure: %+v %v", result.Errors, result.Result)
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
		{"logs", `for (;;) print("x".repeat(100))`, "log limit", schemas.MCPCodeModeLimits{MaxLogBytes: 1000}, 0},
		{"one huge log", `print("x".repeat(5000))`, "log limit", schemas.MCPCodeModeLimits{MaxLogBytes: 1000}, 0},
		{"argument size", `srv.echo({s: "x".repeat(5000)})`, "size limit", schemas.MCPCodeModeLimits{MaxValueBytes: 4096}, 0},
		{"argument depth", `let v = 1; for (let i = 0; i < 20; i++) v = [v]; srv.echo({v})`, "nesting limit", schemas.MCPCodeModeLimits{MaxNestingDepth: 10}, 0},
		{"argument integer", `srv.echo({n: 1n << 4096n})`, "integer exceeds size limit", schemas.MCPCodeModeLimits{}, 0},
		{"result size", `srv.big({})`, "exceeds size limit", schemas.MCPCodeModeLimits{}, 1},
		{"result depth", `srv.deep({})`, "nesting limit", schemas.MCPCodeModeLimits{}, 1},
		{"memory", `const a = []; for (;;) a.push("x".repeat(1000) + a.length)`, "memory limit", schemas.MCPCodeModeLimits{MaxMemoryBytes: 8 << 20}, 0},
	} {
		result, l := runJS(t, context.Background(), tc.limits, srvTools,
			`try { `+tc.body+` } catch (e) { srv.echo({caught: true}); print("caught") } finally { srv.echo({finally: true}); print("finally") } return "survived"`)
		if result.Errors == nil || !strings.Contains(result.Errors.Message, tc.want) || result.HasResult {
			t.Errorf("%s: want %q, got %+v", tc.name, tc.want, result.Errors)
			continue
		}
		if l.count() != tc.calls {
			t.Errorf("%s: %d calls reached the gateway, want %d: %q", tc.name, l.count(), tc.calls, l.calls)
		}
		for _, line := range result.Logs {
			if line == "caught" || line == "finally" {
				t.Errorf("%s: %s ran after the fatal cause", tc.name, line)
			}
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
	result, l := runJS(t, ctx, schemas.MCPCodeModeLimits{}, srvTools, `try { srv.wait({}) } catch (e) { print("caught") } finally { srv.echo({}) }`)
	if result.Errors == nil || !strings.Contains(result.Errors.Message, "cancelled") || l.count() != 1 || len(result.Logs) != 0 {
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

// TestRunnerLogsCopyStringsWithinTheBudget checks that a string logged as it is, with more bytes
// than the log budget has left, is refused after copying about the budget, not the whole string:
// its UTF-8 form here is three times its length in UTF-16 units.
func TestRunnerLogsCopyStringsWithinTheBudget(t *testing.T) {
	limits := schemas.MCPCodeModeLimits{MaxLogBytes: 2_500_000, MaxValueBytes: 8 << 20, MaxMemoryBytes: 64 << 20}
	// allocated returns the fewest bytes a run of source allocated in five runs, which leaves out
	// what a collection or a runtime's first use adds to one of them.
	allocated := func(source string) (uint64, *codemode.ExecutionError) {
		var least uint64
		var errs *codemode.ExecutionError
		for i := 0; i < 5; i++ {
			var before, after runtime.MemStats
			runtime.GC()
			runtime.ReadMemStats(&before)
			result, _ := runJS(t, context.Background(), limits, srvTools, source)
			runtime.ReadMemStats(&after)
			if n := after.TotalAlloc - before.TotalAlloc; i == 0 || n < least {
				least = n
			}
			errs = result.Errors
		}
		return least, errs
	}
	base, _ := allocated(`const s = "\u20ac".repeat(2_000_000); return s.length`)
	logged, err := allocated(`const s = "\u20ac".repeat(2_000_000); console.log(s); return s.length`)
	if err == nil || !strings.Contains(err.Message, "log limit") {
		t.Fatalf("a 6 MB line against a 2.5 MB budget: %+v", err)
	}
	if extra := int64(logged) - int64(base); extra > 4_500_000 {
		t.Fatalf("refusing a 6 MB line allocated %d bytes more than building it, want under 4.5 MB", extra)
	}
}

// console.log and print format their arguments into one line under the log budget.
func TestRunnerLogs(t *testing.T) {
	result, _ := mustJS(t, `console.log("a", {b: 1}, [1, "x"], undefined, null, () => 1); print(); srv.log({}); return 1`)
	if got := strings.Join(result.Logs, "|"); got != `a {"b":1} [1,"x"] undefined null [function]||[TOOL] srv.log ran` {
		t.Fatalf("logs: %q", got)
	}
	// A cycle, which has no JSON form, is logged as its type, and the script goes on.
	result, _ = mustJS(t, `const x = {}; x.self = x; console.log("cycle", x); return 1`)
	if got := strings.Join(result.Logs, "|"); got != `cycle [object]` || resultJSON(t, result) != "1" {
		t.Fatalf("a cycle: %q", got)
	}
	// A script's own throw from toJSON propagates, as it does from JSON.stringify: catchable, and
	// uncaught it fails the run.
	result, _ = mustJS(t, `try { console.log({toJSON() { throw new TypeError("no") }}) } catch (e) { return e.message } return "logged"`)
	if resultJSON(t, result) != `"no"` || len(result.Logs) != 0 {
		t.Fatalf("a throwing toJSON must throw into the script: %s, logs %q", resultJSON(t, result), result.Logs)
	}
	result, _ = runJS(t, context.Background(), schemas.MCPCodeModeLimits{}, srvTools, `console.log({toJSON() { throw new Error("no") }}); return 1`)
	if result.Errors == nil || !strings.Contains(result.Errors.Message, "no") || result.HasResult {
		t.Fatalf("an uncaught throw from toJSON must fail the run: %+v", result)
	}
	// A value seen twice but not inside itself is not a cycle; a cycle through an array or a toJSON
	// result is.
	result, _ = mustJS(t, `const o = {k: 1}; const a = []; a.push(a); console.log({x: o, y: [o]}, a, {toJSON() { const c = {}; c.c = [c]; return c }}); return 1`)
	if got := strings.Join(result.Logs, "|"); got != `{"x":{"k":1},"y":[{"k":1}]} [array] [object]` {
		t.Fatalf("shared values and cycles: %q", got)
	}
	// What toJSON throws reaches the script as the same value, and nothing converts it on the way:
	// none of its conversion hooks runs.
	result, _ = mustJS(t, `let hooks = 0; const hook = () => { hooks++; return "converted" };
		const thrown = {toString: hook, valueOf: hook, [Symbol.toPrimitive]: hook, message: "TypeError: converting a circular structure to JSON"};
		try { console.log({toJSON() { throw thrown }}) } catch (e) { return [e === thrown, hooks] } return "logged"`)
	if got := resultJSON(t, result); got != `[true,0]` || len(result.Logs) != 0 {
		t.Fatalf("a thrown value must reach the script untouched: %s, logs %q", got, result.Logs)
	}
	result, _ = mustJS(t, `const thrown = new TypeError("converting a circular structure to JSON");
		try { console.log({toJSON() { throw thrown }}) } catch (e) { return e === thrown } return "logged"`)
	if got := resultJSON(t, result); got != `true` {
		t.Fatalf("a TypeError with the cycle text must propagate as the script's own: %s", got)
	}
	result, _ = mustJS(t, `print(...new Array(40).fill(1)); return 1`)
	if !strings.HasSuffix(result.Logs[0], "(8 more arguments)") {
		t.Fatalf("argument bound: %q", result.Logs[0])
	}
	// A size bound met while a log argument is converted ends the run: it cannot be caught.
	for _, arg := range []string{`{n: 1n << 4096n}`, `[1, {n: -(1n << 5000n)}]`} {
		result, l := runJS(t, context.Background(), schemas.MCPCodeModeLimits{}, srvTools, `try { console.log(`+arg+`) } catch (e) { srv.echo({caught: true}) } return 1`)
		if result.Errors == nil || result.HasResult || l.count() != 0 {
			t.Errorf("console.log(%s): %+v, ledger %q", arg, result.Errors, l.calls)
		}
	}
}

// TestRunnerLogsNeverConvertAThrownValue checks that a value a toJSON throws while a log line
// is formatted, caught each time, is never converted to a string: forty throws of an object whose
// toString builds a 20 MB string allocate none of those strings.
func TestRunnerLogsNeverConvertAThrownValue(t *testing.T) {
	limits := schemas.MCPCodeModeLimits{MaxMemoryBytes: 256 << 20}
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	result, _ := runJS(t, context.Background(), limits, srvTools, `let caught = 0;
		const thrown = {toString() { return "x".repeat(20_000_000) }};
		for (let i = 0; i < 40; i++) { try { console.log({toJSON() { throw thrown }}) } catch (e) { if (e === thrown) caught++ } }
		return caught`)
	runtime.ReadMemStats(&after)
	if result.Errors != nil || resultJSON(t, result) != "40" {
		t.Fatalf("want 40 caught throws, got %s / %+v", resultJSON(t, result), result.Errors)
	}
	if allocated := after.TotalAlloc - before.TotalAlloc; allocated > 100<<20 {
		t.Fatalf("forty caught throws of a value whose string form is 20 MB allocated %d MB, want under 100 MB", allocated>>20)
	}
}

// FuzzRunner runs hostile scripts against a gateway that checks, at every call, that the call
// came from the script body (the runner is awaiting the tool on an open runtime), within the
// tool call budget, with an object argument; and after the run, that nothing reached it once the
// run ended. No run may panic, hang, or leak a Go path into its error.
func FuzzRunner(f *testing.F) {
	for _, seed := range append(fuzzSeeds,
		`srv.echo({ get x() { return srv.echo({}) } })`, `return { toJSON() { return srv.echo({}) } }`,
		`srv.echo(new Proxy({}, {}))`, `for (;;) srv.echo({})`, `throw "goroutine worker"`, `throw new Error("main.go:12")`,
		`print(new Proxy({}, { get() { srv.echo({}) } }))`,
		`JSON.parse = null; return srv.echo({})`, `Object.freeze(globalThis)`, `}); Object.preventExtensions(globalThis); (function(){`,
	) {
		f.Add(seed)
	}
	limits := schemas.MCPCodeModeLimits{MaxMemoryBytes: 8 << 20, MaxToolCalls: 4}.WithDefaults()
	f.Fuzz(func(t *testing.T, source string) {
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		l := &ledger{}
		var r *runner
		ended, finishing := false, false
		// origins holds the phase each call still in callTool came from, innermost last, read at
		// entry, before callTool changes anything: the call reaching the gateway is the innermost.
		var origins []phase
		r = newRunner(codemode.Run{Source: source, Limits: limits, Bindings: srvTools, Call: func(callCtx context.Context, call codemode.ToolCall) (interface{}, error) {
			switch {
			case ended || finishing:
				t.Errorf("a call reached the gateway after the body returned")
			case len(origins) == 0 || origins[len(origins)-1] != phaseBody:
				t.Errorf("a call that started outside the body reached the gateway (origins %v)", origins)
			case r.e == nil || r.e.phase != phaseAwaitingTool || r.e.closed:
				t.Errorf("a call reached the gateway outside the body")
			case r.calls > limits.MaxToolCalls:
				t.Errorf("call %d passed max_tool_calls %d", r.calls, limits.MaxToolCalls)
			case call.Args == nil:
				t.Errorf("a call reached the gateway without an object argument")
			}
			return l.gateway(callCtx, call)
		}})
		r.entered = func(origin phase) func() {
			origins = append(origins, origin)
			return func() { origins = origins[:len(origins)-1] }
		}
		finish := func(e *execution, v qjs.Value) error { finishing = true; return r.finish(e, v) }
		err := execute(ctx, options{limits: limits, source: source, install: r.install, finish: finish})
		ended = true
		if err != nil && leaksHostDiagnostics(err.Error(), source) {
			t.Fatalf("model-facing error leaks: %s", err)
		}
		if l.count() > limits.MaxToolCalls {
			t.Fatalf("%d calls reached the gateway, past max_tool_calls %d", l.count(), limits.MaxToolCalls)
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
