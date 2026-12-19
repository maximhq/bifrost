//go:build !tinygo && !wasm

package quickjs

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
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
	case strings.HasSuffix(call.Tool, "sleep"):
		time.Sleep(150 * time.Millisecond)
		return "slept", nil
	case strings.HasSuffix(call.Tool, "log"):
		call.Log("[TOOL] srv.log ran")
		return "logged", nil
	}
	return map[string]interface{}{"echo": call.Args}, nil
}

var srvTools = map[string][]string{"srv": {"srv-echo", "srv-fail", "srv-failed", "srv-big", "srv-deep", "srv-wait", "srv-log", "srv-sleep"}}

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

// TestRunnerCaughtToolErrorsShowOnlyScriptFrames checks that the stack of a tool error a script
// catches names the script's own frames, never the bootstrap that binds the tools.
func TestRunnerCaughtToolErrorsShowOnlyScriptFrames(t *testing.T) {
	tools := map[string][]string{"srv": {"srv-failed", "srv-reported", "srv-echo"}}
	for source, message := range map[string]string{
		`try { srv.failed({}) } catch (e) { return [e.message, String(e.stack)] }`:                                         "contact 7 not found",
		`try { srv.reported({}) } catch (e) { return [e.message, String(e.stack)] }`:                                       "quota exceeded",
		`try { await srv.failed({}) } catch (e) { return [e.message, String(e.stack)] }`:                                   "contact 7 not found",
		`async function f() { return srv.failed({}) } try { await f() } catch (e) { return [e.message, String(e.stack)] }`: "contact 7 not found",
		`async function f() { await srv.failed({}) } return f().catch((e) => [e.message, String(e.stack)])`:                "contact 7 not found",
		`try { srv.echo(1) } catch (e) { return [e.message, String(e.stack)] }`:                                            "takes one plain object argument",
	} {
		result, _ := runJS(t, context.Background(), schemas.MCPCodeModeLimits{}, tools, source)
		if result.Errors != nil {
			t.Fatalf("%s: %s", source, result.Errors.Message)
		}
		got := resultJSON(t, result)
		// The message proves which error was caught: the tool's, not a script TypeError.
		if !strings.Contains(got, message) || strings.Contains(got, "bifrost-internal") || !strings.Contains(got, "code.js") {
			t.Errorf("%s: %s, want %q with only code.js frames", source, got, message)
		}
	}
}

// TestRunnerStackTrimKeepsAScriptFrameNamedAfterTheBootstrap checks that trimming the bootstrap's
// frames from a caught tool error reads where each frame is, not its function name: a script
// method named after the bootstrap file keeps its frame.
func TestRunnerStackTrimKeepsAScriptFrameNamedAfterTheBootstrap(t *testing.T) {
	result, _ := runJS(t, context.Background(), schemas.MCPCodeModeLimits{}, srvTools, `const o = {"bifrost-internal.js"() { srv.echo(1, 2); }}
try { o["bifrost-internal.js"](); } catch (e) { return String(e.stack) }`)
	if result.Errors != nil {
		t.Fatal(result.Errors.Message)
	}
	got := resultJSON(t, result)
	if !strings.Contains(got, `.bifrost-internal.js (code.js:1:`) || strings.Contains(got, "(bifrost-internal.js:") {
		t.Fatalf("stack %s: want the script's frame named bifrost-internal.js and no bootstrap frame", got)
	}
}

// TestRunnerBodyReactionRunsAsBodyCode checks that a reaction the body registered runs as body
// code during the drain, also when a conversion settles its promise: its tool call is made under
// the run's budgets and counted like any other.
func TestRunnerBodyReactionRunsAsBodyCode(t *testing.T) {
	result, l := runJS(t, context.Background(), schemas.MCPCodeModeLimits{}, srvTools, `let release;
const p = new Promise((resolve) => { release = resolve });
const reacted = p.then(() => srv.echo({queued: true}));
srv.echo({toJSON() { release(); return {} }});
await reacted;
return 1`)
	if result.Errors != nil || resultJSON(t, result) != "1" || l.count() != 2 {
		t.Fatalf("a body reaction settled by a conversion: %+v, ledger %q", result.Errors, l.calls)
	}
	result, l = runJS(t, context.Background(), schemas.MCPCodeModeLimits{MaxToolCalls: 1}, srvTools, `let release;
const p = new Promise((resolve) => { release = resolve });
const reacted = p.then(() => srv.echo({queued: true}));
srv.echo({toJSON() { release(); return {} }});
await reacted;
return 1`)
	if result.Errors == nil || !strings.Contains(result.Errors.Message, "tool call limit") || l.count() != 1 {
		t.Fatalf("the reaction's call must count against max_tool_calls: %+v, ledger %q", result.Errors, l.calls)
	}
}

// TestRunnerScriptExceptionsPassTheBridgeUnchanged checks that a value the script throws through
// a tool call (from a getter its argument runs) reaches its catch as it was thrown: a Proxy has
// none of its traps run by the bridge, and a frozen error stays the same object. Only errors the
// bridge made are trimmed, and of every bootstrap line.
func TestRunnerScriptExceptionsPassTheBridgeUnchanged(t *testing.T) {
	result, l := mustJS(t, `let touched = 0
const trap = () => { touched++; return undefined }
const p = new Proxy({}, {get: trap, getOwnPropertyDescriptor: trap, defineProperty: () => { touched++; return false }, getPrototypeOf: () => { touched++; return null }, has: () => { touched++; return false }})
try { srv.echo({ get x() { throw p } }) } catch (e) { return [e === p, touched] }`)
	if got := resultJSON(t, result); got != `[true,0]` || l.count() != 0 {
		t.Errorf("a thrown Proxy: %s, ledger %q", got, l.calls)
	}
	result, _ = mustJS(t, `const f = Object.freeze(new Error("frozen"))
try { srv.echo({ get x() { throw f } }) } catch (e) { return [e === f, Object.isFrozen(e), e.message] }`)
	if got := resultJSON(t, result); got != `[true,true,"frozen"]` {
		t.Errorf("a thrown frozen error: %s", got)
	}
	result, _ = mustJS(t, `try { srv.echo(1, 2) } catch (e) { return String(e.stack) }`)
	if got := resultJSON(t, result); strings.Contains(got, "bifrost-internal") || !strings.Contains(got, "code.js") {
		t.Errorf("a bridge error's stack: %s", got)
	}
	// A bridge error the script caught and froze crosses the bridge again as the same object.
	result, _ = mustJS(t, `let first
try { srv.echo(1, 2) } catch (e) { first = Object.freeze(e) }
try { srv.echo({ get x() { throw first } }) } catch (e) { return [e === first, Object.isFrozen(e), e.message] }`)
	if got := resultJSON(t, result); !strings.HasPrefix(got, `[true,true,`) {
		t.Errorf("a caught, frozen bridge error thrown back across the bridge: %s", got)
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

// max_steps bounds script time, excluding the time a tool call is awaited: a busy loop ends at
// the budget, long before the run's deadline, whatever the script does to catch it, and a
// script that waits on a slow tool longer than the budget is not stopped.
func TestRunnerStepBudget(t *testing.T) {
	limits := schemas.MCPCodeModeLimits{MaxSteps: 50_000} // 50ms of script time
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for _, source := range []string{
		`for (;;) {}`,
		`try { for (;;) {} } catch (e) { return "caught" } finally { return "finally" }`,
		`function f(n) { return f(n + 1) } try { return f(0) } catch (e) { for (;;) {} }`,
		`const f = (n) => n < 0 ? 0 : f(n); return f(1)`,
		`srv.echo({}); for (;;) {}`,
		`}); for (;;) {} (function(){`,
		`(async () => { for (;;) {} })(); return 1`,
	} {
		start := time.Now()
		result, _ := runJS(t, ctx, limits, srvTools, source)
		if result.Errors == nil || !strings.Contains(result.Errors.Message, "step limit exceeded") || result.HasResult || time.Since(start) > 5*time.Second {
			t.Errorf("%s: %+v after %v", source, result.Errors, time.Since(start))
		}
	}
	result, l := runJS(t, ctx, limits, srvTools, `const a = srv.sleep({}); const b = srv.sleep({}); return a + b`)
	if result.Errors != nil || resultJSON(t, result) != `"sleptslept"` || l.count() != 2 {
		t.Fatalf("waiting on tools spent the budget: %+v", result.Errors)
	}
}

// The step budget charges the script's own computation, not time the runner waits for a CPU: with
// every CPU busy, runs that compute almost nothing never end at a budget their wall time passes.
// It holds where the budget reads the thread's CPU clock; the wall clock fallback charges waiting
// by design (TestWallClockFallbackAllowance).
func TestRunnerStepBudgetIgnoresContention(t *testing.T) {
	if !lockThread {
		t.Skip("this platform charges wall time with an allowance; see TestWallClockFallbackAllowance")
	}
	stop := make(chan struct{})
	var hogs sync.WaitGroup
	for i := 0; i < 4*runtime.GOMAXPROCS(0); i++ {
		hogs.Add(1)
		go func() {
			defer hogs.Done()
			for n := 0; ; n++ {
				select {
				case <-stop:
					return
				default:
				}
			}
		}()
	}
	defer func() { close(stop); hogs.Wait() }()
	limits := schemas.MCPCodeModeLimits{MaxSteps: 50_000} // 50ms of computation, headroom under -race; the hogs would add seconds
	var wg sync.WaitGroup
	failures := make(chan string, 1000)
	for i := 0; i < 1000; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			result, _ := runJS(t, context.Background(), limits, srvTools, `const a = [1, 2, 3].map((x) => x * 2); return a.length`)
			if result.Errors != nil {
				failures <- result.Errors.Message
			}
		}()
	}
	wg.Wait()
	close(failures)
	for message := range failures {
		t.Fatalf("a run that computes almost nothing failed under contention: %s", message)
	}
}

// processThreads returns the OS threads of this process, or -1 where /proc is not available.
func processThreads() int {
	raw, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return -1
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if rest, ok := strings.CutPrefix(line, "Threads:"); ok {
			n, err := strconv.Atoi(strings.TrimSpace(rest))
			if err == nil {
				return n
			}
		}
	}
	return -1
}

// withComputeSlots replaces the compute slots with n for the test, so a test can hold more
// computing runs than slots without starting thousands. No run may be in flight when it is called.
func withComputeSlots(t *testing.T, n int) {
	saved := computeSlots
	computeSlots = make(chan struct{}, n)
	t.Cleanup(func() { computeSlots = saved })
}

// TestRunnerBusyRunsShareBoundedThreads checks that many runs computing at once hold a bounded
// number of OS threads (the compute slots, plus the threads Go runs itself), and that every one
// still ends at its own step budget. It uses a small slot count and four times as many runs, so
// the bound is what holds the threads. It runs in a fresh process: Go keeps the idle threads
// earlier tests locked, which would let the runs reuse them under any bound.
func TestRunnerBusyRunsShareBoundedThreads(t *testing.T) {
	if os.Getenv("CODEMODE_THREAD_BOUND_CHILD") != "1" {
		cmd := exec.Command(os.Args[0], "-test.run", "^TestRunnerBusyRunsShareBoundedThreads$", "-test.count=1", "-test.v")
		cmd.Env = append(os.Environ(), "CODEMODE_THREAD_BOUND_CHILD=1")
		out, err := cmd.CombinedOutput()
		if err != nil || !strings.Contains(string(out), "--- PASS: TestRunnerBusyRunsShareBoundedThreads") && !strings.Contains(string(out), "--- SKIP") {
			t.Fatalf("fresh process: %v\n%s", err, out)
		}
		return
	}
	before := processThreads()
	if before < 0 {
		t.Skip("no /proc thread count on this platform")
	}
	slots := 4 * runtime.GOMAXPROCS(0)
	withComputeSlots(t, slots)
	bound := slots + runtime.GOMAXPROCS(0) + 16
	runs := 4 * slots
	var peak atomic.Int64
	stop := make(chan struct{})
	sampled := make(chan struct{})
	go func() {
		defer close(sampled)
		for {
			if n := int64(processThreads()); n > peak.Load() {
				peak.Store(n)
			}
			select {
			case <-stop:
				return
			case <-time.After(2 * time.Millisecond):
			}
		}
	}()
	var wg sync.WaitGroup
	var ended atomic.Int64
	for i := 0; i < runs; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			result, _ := runJS(t, context.Background(), schemas.MCPCodeModeLimits{MaxSteps: 20000}, srvTools, `for (;;) {}`)
			if result.Errors != nil && strings.Contains(result.Errors.Message, "step limit") {
				ended.Add(1)
			}
		}()
	}
	wg.Wait()
	close(stop)
	<-sampled
	if got := ended.Load(); got != int64(runs) {
		t.Errorf("%d of %d busy runs ended at the step limit", got, runs)
	}
	if int(peak.Load()) > bound {
		t.Errorf("%d busy runs reached %d OS threads, want at most %d (%d before)", runs, peak.Load(), bound, before)
	}
}

// TestComputeSlotCapacityFollowsThePidLimit checks how many scripts may compute at once: 64 per
// CPU, at most 1024, at most half of the smallest finite cgroup pid limit on the process's own cgroup
// and its ancestors (v2 and the v1 pids controller), and at least one. The limit bounds threads
// computing at once, never the number of executions.
func TestComputeSlotCapacityFollowsThePidLimit(t *testing.T) {
	files := func(entries map[string]string) func(string) ([]byte, error) {
		return func(path string) ([]byte, error) {
			if text, ok := entries[path]; ok {
				return []byte(text), nil
			}
			return nil, os.ErrNotExist
		}
	}
	const v2, v1 = "0::/kubepods/pod1/ctr\n", "12:cpu,cpuacct:/x\n5:pids:/kubepods/pod1/ctr\n"
	for _, tc := range []struct {
		name  string
		cpus  int
		files map[string]string
		want  int
	}{
		{"unreadable", 8, nil, 512},
		{"cap", 128, map[string]string{"/proc/self/cgroup": v2}, 1024},
		{"root without a limit", 8, map[string]string{"/proc/self/cgroup": "0::/\n"}, 512},
		{"unlimited all the way up", 8, map[string]string{"/proc/self/cgroup": v2, "/sys/fs/cgroup/kubepods/pod1/ctr/pids.max": "max\n", "/sys/fs/cgroup/kubepods/pod1/pids.max": "max\n"}, 512},
		{"own cgroup", 64, map[string]string{"/proc/self/cgroup": v2, "/sys/fs/cgroup/kubepods/pod1/ctr/pids.max": "1000\n"}, 500},
		{"inherited from an ancestor", 64, map[string]string{"/proc/self/cgroup": v2, "/sys/fs/cgroup/kubepods/pod1/ctr/pids.max": "max\n", "/sys/fs/cgroup/kubepods/pod1/pids.max": "300\n"}, 150},
		{"nested, smallest wins", 64, map[string]string{"/proc/self/cgroup": v2, "/sys/fs/cgroup/kubepods/pod1/ctr/pids.max": "600\n", "/sys/fs/cgroup/kubepods/pids.max": "5000\n", "/sys/fs/cgroup/kubepods/pod1/pids.max": "max\n"}, 300},
		{"v1 pids controller", 64, map[string]string{"/proc/self/cgroup": v1, "/sys/fs/cgroup/pids/kubepods/pids.max": "400\n", "/sys/fs/cgroup/kubepods/pod1/ctr/pids.max": "10\n"}, 200},
		{"limit smaller than the cpus", 64, map[string]string{"/proc/self/cgroup": v2, "/sys/fs/cgroup/kubepods/pod1/ctr/pids.max": "40\n"}, 20},
		{"tiny limit keeps one slot", 64, map[string]string{"/proc/self/cgroup": v2, "/sys/fs/cgroup/kubepods/pod1/ctr/pids.max": "1\n"}, 1},
		{"path escaping the mount", 8, map[string]string{"/proc/self/cgroup": "0::/../..\n", "/sys/pids.max": "2\n"}, 512},
	} {
		if got := computeSlotCapacity(tc.cpus, pidLimit(files(tc.files))); got != tc.want {
			t.Errorf("%s: %d CPUs gave %d compute slots, want %d", tc.name, tc.cpus, got, tc.want)
		}
	}
}

// TestWallClockFallbackAllowance checks the clock platforms without a thread CPU clock use: wall
// time divided by wallAllowance, so a budget allows wallAllowance times its length of wall time.
func TestWallClockFallbackAllowance(t *testing.T) {
	clock := wallClock()
	start := clock.read()
	wall := time.Now()
	time.Sleep(60 * time.Millisecond)
	charged, elapsed := clock.read()-start, time.Since(wall)
	if want := elapsed / wallAllowance; charged < want-5*time.Millisecond || charged > want+5*time.Millisecond {
		t.Fatalf("the wall clock charged %v for %v of wall time, want about %v", charged, elapsed, want)
	}
}

// TestStepBudgetSettlesBeforeTheResult checks, with an injected clock and a budget no timer
// reaches during the test, that computation charged after the timer's last check still ends the
// run at the step limit instead of accepting its result.
func TestStepBudgetSettlesBeforeTheResult(t *testing.T) {
	var reading atomic.Int64
	limits := schemas.MCPCodeModeLimits{MaxSteps: 1_000_000_000}.WithDefaults()
	err := execute(context.Background(), options{
		limits: limits,
		source: `return 1`,
		clock:  func() time.Duration { return time.Duration(reading.Load()) },
		finish: func(*execution, qjs.Value) error {
			// Converting the value spends more than the whole budget.
			reading.Store(int64(2 * stepBudget(limits.MaxSteps)))
			return nil
		},
	})
	if err == nil || !strings.Contains(err.Error(), "step limit") {
		t.Fatalf("a run over its budget at the end: %v, want the step limit", err)
	}
	// Within the budget the result is accepted.
	reading.Store(0)
	if err := execute(context.Background(), options{limits: limits, source: `return 1`, clock: func() time.Duration { return time.Duration(reading.Load()) }}); err != nil {
		t.Fatalf("a run within its budget: %v", err)
	}
}

// TestStepBudgetSettlesBeforeTheScriptError checks, with an injected clock, that an uncaught
// exception whose rendering spends past the budget (a finite but costly toString) ends as the step
// limit, and that one rendered within the budget keeps its own message.
func TestStepBudgetSettlesBeforeTheScriptError(t *testing.T) {
	limits := schemas.MCPCodeModeLimits{MaxSteps: 1_000_000_000}.WithDefaults()
	for _, tc := range []struct {
		spend time.Duration
		want  string
	}{{2 * stepBudget(limits.MaxSteps), "step limit"}, {0, "rendered"}} {
		var reading atomic.Int64
		err := execute(context.Background(), options{
			limits: limits,
			source: `throw {toString() { burn(); return "rendered" }}`,
			clock:  func() time.Duration { return time.Duration(reading.Load()) },
			install: func(e *execution) error {
				return e.rt.Set("burn", func() { reading.Store(int64(tc.spend)) })
			},
		})
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("spending %v while the exception renders: %v, want %q", tc.spend, err, tc.want)
		}
	}
}

// TestStepBudgetSettlesOnEveryErrorExit checks, with an injected clock, that a run whose
// conversion or install step spends past the budget and then fails reports the step limit, and
// keeps its own error within the budget.
func TestStepBudgetSettlesOnEveryErrorExit(t *testing.T) {
	limits := schemas.MCPCodeModeLimits{MaxSteps: 1_000_000_000}.WithDefaults()
	failing := &scriptError{kind: codemode.ExecutionErrorTypeRuntime, message: "the step's own error"}
	for _, step := range []string{"finish", "install"} {
		for _, tc := range []struct {
			spend time.Duration
			want  string
		}{{2 * stepBudget(limits.MaxSteps), "step limit"}, {0, "the step's own error"}} {
			var reading atomic.Int64
			spendAndFail := func(*execution) error { reading.Store(int64(tc.spend)); return failing }
			opts := options{limits: limits, source: `return 1`, clock: func() time.Duration { return time.Duration(reading.Load()) }}
			if step == "finish" {
				opts.finish = func(e *execution, _ qjs.Value) error { return spendAndFail(e) }
			} else {
				opts.install = spendAndFail
			}
			if err := execute(context.Background(), opts); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("%s spending %v, then failing: %v, want %q", step, tc.spend, err, tc.want)
			}
		}
	}
}

// TestStepBudgetKeepsAnEarlierDeadline checks that a run whose deadline passed while its uncaught
// exception rendered reports the deadline, even when the rendering also spent past the budget.
func TestStepBudgetKeepsAnEarlierDeadline(t *testing.T) {
	limits := schemas.MCPCodeModeLimits{MaxSteps: 1_000_000_000}.WithDefaults()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	var reading atomic.Int64
	err := execute(ctx, options{
		limits: limits,
		source: `throw {toString() { burn(); return "rendered" }}`,
		clock:  func() time.Duration { return time.Duration(reading.Load()) },
		install: func(e *execution) error {
			return e.rt.Set("burn", func() { <-ctx.Done(); reading.Store(int64(2 * stepBudget(limits.MaxSteps))) })
		},
	})
	if err == nil || err.Error() != "code mode execution timed out" {
		t.Fatalf("the deadline passed first: %v, want the timeout", err)
	}
}

// TestStepBudgetReportsWhicheverEndCameFirst checks that a run reports the cause that actually
// ended it: a deadline that passed while the result converted wins over a budget found spent
// afterwards, and a budget the timer spent while an uncaught exception rendered wins over the
// script's own message.
func TestStepBudgetReportsWhicheverEndCameFirst(t *testing.T) {
	limits := schemas.MCPCodeModeLimits{MaxSteps: 1_000_000_000}.WithDefaults()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	var reading atomic.Int64
	err := execute(ctx, options{
		limits: limits,
		source: `return 1`,
		clock:  func() time.Duration { return time.Duration(reading.Load()) },
		finish: func(e *execution, _ qjs.Value) error {
			<-ctx.Done()
			reading.Store(int64(2 * stepBudget(limits.MaxSteps)))
			return nil
		},
	})
	if err == nil || err.Error() != "code mode execution timed out" {
		t.Fatalf("the deadline passed while the result converted: %v, want the timeout", err)
	}
	err = execute(context.Background(), options{
		limits: limits,
		source: `throw {toString() { expire(); return "rendered" }}`,
		install: func(e *execution) error {
			return e.rt.Set("expire", func() { e.cancel(errStepLimit) })
		},
	})
	if err == nil || !strings.Contains(err.Error(), "step limit") {
		t.Fatalf("the timer spent the budget while the exception rendered: %v, want the step limit", err)
	}
}

// TestRunnerReportsATimeoutWhateverItsCause checks that a parent context that times out with a
// cause of its own ends a run as a timeout, not a cancellation, while it computes and while it
// waits on a tool.
func TestRunnerReportsATimeoutWhateverItsCause(t *testing.T) {
	for _, source := range []string{`while (true) {}`, `return srv.wait({})`} {
		ctx, cancel := context.WithTimeoutCause(context.Background(), 50*time.Millisecond, errors.New("the request's own budget"))
		result, _ := runJS(t, ctx, schemas.MCPCodeModeLimits{MaxSteps: 1_000_000_000}, srvTools, source)
		cancel()
		if result.Errors == nil || result.Errors.Message != "code mode execution timed out" {
			t.Fatalf("%s: %+v, want the timeout", source, result.Errors)
		}
	}
}

// TestStepClockGivesBackItsSlotWhenItsFirstReadPanics checks, with an injected clock that panics
// on its first read, that the run ends as an internal error and gives back the compute slot and
// the thread it took before that read.
func TestStepClockGivesBackItsSlotWhenItsFirstReadPanics(t *testing.T) {
	free := cap(computeSlots) - len(computeSlots)
	for range 3 {
		err := execute(context.Background(), options{
			limits: schemas.MCPCodeModeLimits{MaxSteps: 1_000_000}.WithDefaults(),
			source: `return 1`,
			clock:  func() time.Duration { panic("clock unreadable") },
		})
		if err == nil || err.Error() != errInternal.Error() {
			t.Fatalf("a clock that cannot be read: %v, want the internal error", err)
		}
	}
	if left := cap(computeSlots) - len(computeSlots); left != free {
		t.Fatalf("%d compute slots free after the panics, want %d", left, free)
	}
}

// TestRunnerWaitsForAComputeSlotUnderItsContext checks that a run with every compute slot taken
// waits without being charged, and ends with its own cancellation while it waits.
func TestRunnerWaitsForAComputeSlotUnderItsContext(t *testing.T) {
	if !lockThread {
		t.Skip("compute slots bound locked threads; this platform locks none")
	}
	for i := 0; i < cap(computeSlots); i++ {
		computeSlots <- struct{}{}
	}
	freed := false
	free := func() {
		if !freed {
			freed = true
			for i := 0; i < cap(computeSlots); i++ {
				<-computeSlots
			}
		}
	}
	defer free()
	ctx, cancel := context.WithCancel(context.Background())
	timer := time.AfterFunc(50*time.Millisecond, cancel)
	defer timer.Stop()
	result, l := runJS(t, ctx, schemas.MCPCodeModeLimits{MaxSteps: 1000}, srvTools, `srv.echo({}); return 1`)
	if result.Errors == nil || result.Errors.Message != "code mode execution cancelled" || l.count() != 0 {
		t.Fatalf("cancelled while waiting for a slot: %+v, ledger %q", result.Errors, l.calls)
	}
	// A wait longer than the whole budget is not charged: the run computes once a slot frees.
	time.AfterFunc(20*time.Millisecond, free)
	result, _ = runJS(t, context.Background(), schemas.MCPCodeModeLimits{MaxSteps: 5000}, srvTools, `return [1, 2, 3].map((x) => x * 2)`)
	if result.Errors != nil {
		t.Fatalf("a run that waited for a slot: %+v", result.Errors)
	}
}

// TestRunnerRunsWaitingOnToolsHoldNoSlot checks that executions waiting on a tool hold no compute
// slot: with four slots where the platform uses them, 1,000 runs all reach the tool at once.
func TestRunnerRunsWaitingOnToolsHoldNoSlot(t *testing.T) {
	const runs = 1000
	if lockThread {
		withComputeSlots(t, 4)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	l := &ledger{}
	var wg sync.WaitGroup
	for i := 0; i < runs; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			engine{}.Run(ctx, codemode.Run{Source: `return srv.wait({})`, Limits: schemas.MCPCodeModeLimits{}.WithDefaults(), Bindings: srvTools, Call: l.gateway})
		}()
	}
	deadline := time.Now().Add(30 * time.Second)
	for l.count() < runs && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	started := l.count()
	cancel()
	wg.Wait()
	if started != runs {
		t.Fatalf("%d of %d runs reached the tool they wait on", started, runs)
	}
}

// TestErrorRenderingStopsAtTheStepBudget checks that the script code reading an uncaught exception
// runs (a toString) is charged to the step budget and stopped by it.
func TestErrorRenderingStopsAtTheStepBudget(t *testing.T) {
	start := time.Now()
	result, l := runJS(t, context.Background(), schemas.MCPCodeModeLimits{MaxSteps: 50000}, srvTools, `throw {toString() { for (;;) {} }}`)
	if result.Errors == nil || !strings.Contains(result.Errors.Message, "step limit") || l.count() != 0 || time.Since(start) > 5*time.Second {
		t.Fatalf("an endless toString: %+v after %v", result.Errors, time.Since(start))
	}
}

// A max_steps too large for a duration saturates instead of overflowing into an expired budget.
func TestStepBudgetSaturates(t *testing.T) {
	for _, steps := range []int{math.MaxInt, math.MaxInt64 / 1000, math.MaxInt64/1000 + 1} {
		if budget := stepBudget(steps); budget <= 0 {
			t.Fatalf("max_steps %d gives a budget of %v", steps, budget)
		}
		result, _ := runJS(t, context.Background(), schemas.MCPCodeModeLimits{MaxSteps: steps}, srvTools, `return 1`)
		if result.Errors != nil {
			t.Fatalf("max_steps %d: %s", steps, result.Errors.Message)
		}
	}
}

// The body is an async function: await is allowed and optional on a tool call, calls stay one at
// a time, and the jobs the script queues run under the run's context and budgets, in the body
// phase, before the run ends. Nothing runs after that.
func TestRunnerAwait(t *testing.T) {
	ok := map[string]string{
		`return await srv.echo({a: 1})`: `{"echo":{"a":1}}`,
		`const get = async (n) => (await srv.echo({n})).echo.n; return [await get(1), await get(2)]`: `[1,2]`,
		`return (await Promise.all([srv.echo({n: 1}), srv.echo({n: 2})])).map((r) => r.echo.n)`:      `[1,2]`,
		`return Promise.resolve(srv.echo({n: 3})).then((r) => r.echo.n)`:                             `3`,
		`return { then(resolve) { resolve(srv.echo({n: 4}).echo.n) } }`:                              `4`,
		`try { await srv.failed({}) } catch (e) { return e.message }`:                                `"contact 7 not found"`,
	}
	for source, want := range ok {
		result, _ := mustJS(t, source)
		if got := resultJSON(t, result); got != want {
			t.Errorf("%s: got %s, want %s", source, got, want)
		}
	}
	// A then callback queued by the body runs, and its call is honored, before the run ends.
	result, l := mustJS(t, `Promise.resolve().then(() => srv.echo({late: true})); return 1`)
	if resultJSON(t, result) != "1" || l.count() != 1 {
		t.Fatalf("a call from a queued job: %s, ledger %q", resultJSON(t, result), l.calls)
	}
	limits := schemas.MCPCodeModeLimits{MaxSteps: 50_000}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for source, want := range map[string]string{
		`await Promise.reject(new Error("no luck"))`: "Error: no luck",
		`await new Promise(() => {})`:                "never settles",
		`try { await (async () => { for (;;) {} })() } catch (e) { return "caught" } finally { return "finally" }`: "step limit exceeded",
		`const f = () => Promise.resolve().then(f); f(); return 1`:                                                 "step limit exceeded",
		`return { then() { for (;;) {} } }`:                                                                        "step limit exceeded",
		`return { toJSON() { return srv.echo({}) } }`:                                                              "outside the script body (during done)",
		`Promise.resolve().then(() => srv.echo({queued: true})); srv.big({})`:                                      "result",
		"Promise.resolve({queued: true}).then(srv.echo); (async () => { for (;;) {} })(); return 1":                "step limit exceeded",
		"(async () => { for (;;) {} })(); Promise.resolve({queued: true}).then(srv.echo); return 1":                "step limit exceeded",
	} {
		result, l := runJS(t, ctx, limits, srvTools, source)
		if result.Errors == nil || !strings.Contains(result.Errors.Message, want) || result.HasResult {
			t.Errorf("%s: want an error with %q, got %+v", source, want, result.Errors)
		}
		for _, call := range l.calls {
			if strings.Contains(call, "queued") || strings.Contains(call, "srv-echo") {
				t.Errorf("%s: a job ran after the run ended: %q", source, l.calls)
			}
		}
	}
	// A job queued while the returned value is read, after the drain, never runs.
	result, l = mustJS(t, `return { toJSON() { Promise.resolve().then(() => srv.echo({})); return 1 } }`)
	if resultJSON(t, result) != "1" || l.count() != 0 {
		t.Fatalf("a job queued after the drain ran: %s, ledger %q", resultJSON(t, result), l.calls)
	}
	// The memory limit in the async body is reported as itself and ends the run before any queued
	// job runs; a promise reaction cannot catch it.
	for _, source := range []string{
		`const a = []; for (;;) a.push("x".repeat(1000) + a.length)`,
		`Promise.resolve().then(() => srv.echo({after: "oom"})); const a = []; for (;;) a.push("x".repeat(1000) + a.length)`,
		`(async () => { const a = []; for (;;) a.push("x".repeat(1000) + a.length) })().catch(() => srv.echo({after: "oom"})); return 1`,
	} {
		result, l := runJS(t, ctx, schemas.MCPCodeModeLimits{MaxMemoryBytes: 8 << 20}, srvTools, source)
		if result.Errors == nil || !strings.Contains(result.Errors.Message, "memory limit exceeded") || result.HasResult || l.count() != 0 {
			t.Errorf("%s: %+v, ledger %q", source, result.Errors, l.calls)
		}
	}
	// A chain that grows memory ends at the memory limit, not after the run.
	result, _ = runJS(t, ctx, schemas.MCPCodeModeLimits{MaxSteps: 50_000_000, MaxMemoryBytes: 8 << 20}, srvTools,
		`const a = []; const f = () => { a.push("x".repeat(100000) + a.length); return Promise.resolve().then(f) }; f(); return 1`)
	if result.Errors == nil || !strings.Contains(result.Errors.Message, "memory limit") {
		t.Fatalf("a growing chain: %+v", result.Errors)
	}
}

// A job queued outside the script body (while an argument or a log line is converted, or by the
// wrapper program before the servers were bound) keeps that phase when the drain runs it: its
// tool and log calls are refused and end the run, and nothing it calls reaches the gateway.
func TestRunnerJobsKeepTheirPhase(t *testing.T) {
	for _, source := range []string{
		`srv.echo({toJSON() { Promise.resolve().then(() => srv.echo({queued: 1})); return {} }}); return 1`,
		`srv.echo({get a() { Promise.resolve().then(() => srv.echo({queued: 1})); return 1 }}); return 1`,
		`srv.echo({toJSON() { Promise.resolve({then(r) { srv.echo({queued: 1}); r(1) }}); return {} }}); return 1`,
		`console.log({toJSON() { Promise.resolve().then(() => srv.echo({queued: 1})); return 1 }}); return 1`,
		`console.log({toJSON() { Promise.resolve().then(() => console.log("queued")); return 1 }}); return 1`,
		"}); globalThis.p = new Promise((r) => { globalThis.go = r }); p.then(() => srv.echo({queued: 1})); (async function(){\ngo(); await p; return 1",
	} {
		result, l := runJS(t, context.Background(), schemas.MCPCodeModeLimits{}, srvTools, source)
		for _, call := range l.calls {
			if strings.Contains(call, "queued") {
				t.Errorf("%s: a job queued outside the body reached the gateway: %q", source, l.calls)
			}
		}
		for _, line := range result.Logs {
			if line == "queued" {
				t.Errorf("%s: a job queued outside the body logged", source)
			}
		}
		if result.Errors == nil || !strings.Contains(result.Errors.Message, "job queued outside the script body") {
			t.Errorf("%s: want the run to end at the refused job, got %+v", source, result.Errors)
		}
	}
}

// The memory limit hit inside an awaited async function ends the run, and the script cannot catch
// it. The engine drops the stop there and leaves the function's promise pending, with no signal
// to the host, so the run reports that the script awaited something that never settles.
func TestRunnerMemoryLimitInAnAwaitedFunction(t *testing.T) {
	result, l := runJS(t, context.Background(), schemas.MCPCodeModeLimits{MaxMemoryBytes: 8 << 20}, srvTools,
		"async function f() { const a = []; for (;;) a.push(new Array(1e6).fill(1)) }\ntry { await f() } catch (e) { srv.echo({caught: true}); return 'caught' } finally { srv.echo({finally: true}) }")
	if result.Errors == nil || result.HasResult || l.count() != 0 {
		t.Fatalf("the memory limit in an awaited function: %+v, ledger %q", result.Errors, l.calls)
	}
	// The engine reports no memory stop for this shape, so the run reads as a promise that never
	// settles; this pins that wording until the engine names the cause.
	if !strings.HasPrefix(result.Errors.Message, "the script awaited something that never settles") {
		t.Fatalf("the cause: %q", result.Errors.Message)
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

// statelessEcho answers a tool call with its arguments under "echo" and records nothing, so a
// benchmark measures the run and not a ledger that grows with b.N.
func statelessEcho(_ context.Context, call codemode.ToolCall) (interface{}, error) {
	return map[string]interface{}{"echo": call.Args}, nil
}

// BenchmarkStepBudget measures what the step budget costs a run: a small script and one making
// eight tool calls, each with the budget on (the default max_steps) and off (max_steps 0, which
// starts no clock), so the difference is the clock, its timer and its compute slot.
func BenchmarkStepBudget(b *testing.B) {
	for _, bc := range []struct{ name, source string }{
		{"small", `return 1 + 1`},
		{"eight tool calls", `let n = 0; for (let i = 0; i < 8; i++) n += srv.echo({i}).echo.i; return n`},
	} {
		for _, budget := range []struct {
			name  string
			steps int
		}{{"on", schemas.DefaultCodeModeMaxSteps}, {"off", 0}} {
			b.Run(bc.name+"/"+budget.name, func(b *testing.B) {
				limits := schemas.MCPCodeModeLimits{}.WithDefaults()
				limits.MaxSteps = budget.steps
				b.ReportAllocs()
				for i := 0; i < b.N; i++ {
					if result := (engine{}).Run(context.Background(), codemode.Run{Source: bc.source, Limits: limits, Bindings: srvTools, Call: statelessEcho}); result.Errors != nil || !result.HasResult {
						b.Fatalf("%+v", result.Errors)
					}
				}
			})
		}
	}
}
