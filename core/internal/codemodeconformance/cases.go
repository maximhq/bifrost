package codemodeconformance

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/mcp/codemode"
	"github.com/maximhq/bifrost/core/schemas"
)

// src builds a per-language source map.
func src(starlark, javascript string) map[schemas.CodeModeLanguage]string {
	return map[schemas.CodeModeLanguage]string{Starlark: starlark, JavaScript: javascript}
}

// only builds a source map for one language.
func only(lang schemas.CodeModeLanguage, source string) map[schemas.CodeModeLanguage]string {
	return map[schemas.CodeModeLanguage]string{lang: source}
}

// absent says why a behavior cannot exist in lang and names the nearest case.
func absent(lang schemas.CodeModeLanguage, why, nearest string) map[schemas.CodeModeLanguage]string {
	return map[schemas.CodeModeLanguage]string{lang: why + "; nearest: " + nearest}
}

// errBy builds a per-language error substring map.
func errBy(starlark, javascript string) map[schemas.CodeModeLanguage]string {
	return map[schemas.CodeModeLanguage]string{Starlark: starlark, JavaScript: javascript}
}

// returning answers every call with value and err.
func returning(value interface{}, err error) func(codemode.ToolCall) (interface{}, error) {
	return func(codemode.ToolCall) (interface{}, error) { return value, err }
}

// starlarkNested is the Starlark loop that nests a list depth deep.
func starlarkNested(depth int) string {
	return "result = 1\nfor i in range(" + strconv.Itoa(depth) + "):\n    result = [result]"
}

// javaScriptNested is the JavaScript loop that nests a list depth deep.
func javaScriptNested(depth int) string {
	return "let result = 1\nfor (let i = 0; i < " + strconv.Itoa(depth) + "; i++) result = [result]\nreturn result"
}

// one is the server bound as "server" with a single echo tool, as the sandbox tests bind it.
var one = map[string][]string{"server": {"server-echo"}}

// Cases is every behavior both engines must have.
var Cases = func() []Case {
	cases := []Case{
		{
			Name:     "tool round trip",
			Source:   src("result = server.echo(value=7)", "return server.echo({value: 7})"),
			Bindings: one,
			Reply: func(call codemode.ToolCall) (interface{}, error) {
				call.Log("tool completed")
				return map[string]interface{}{"value": int64(7)}, nil
			},
			Want: Want{Result: `{"value":7}`, Calls: 1, Logs: []string{"tool completed"}},
			Check: func(t testing.TB, ran Ran) {
				if calls := ran.Gateway.Calls(); calls[0] != `server/server-echo {"value":7}` {
					t.Fatalf("wrong call: %q", calls)
				}
			},
		},
		// What counts as a result: any value but the language's "nothing".
		{Name: "result zero is a result", Source: src("result = 0", "return 0"), Want: Want{Result: "0"}},
		{Name: "result false is a result", Source: src("result = False", "return false"), Want: Want{Result: "false"}},
		{Name: "result empty string is a result", Source: src(`result = ""`, `return ""`), Want: Want{Result: `""`}},
		{Name: "result empty list is a result", Source: src("result = []", "return []"), Want: Want{Result: "[]"}},
		{Name: "result nothing is no result", Source: src("result = None", "return undefined"), Want: Want{NoResult: true}},
		{Name: "no assignment is no result", Source: src("x = 1", "const x = 1"), Want: Want{NoResult: true}},
		{Name: "a value then a failure is no result", Source: src("result = 1\nfail(\"boom\")", "let result = 1\nthrow new Error(\"boom\")"), Want: Want{Err: "boom"}},

		// The constructs scripts use.
		{Name: "top-level for loop", Source: src("items = []\nfor x in [1, 2, 3]:\n    items.append(x)\nresult = items", "const items = []\nfor (const x of [1, 2, 3]) items.push(x)\nreturn items"), Want: Want{Result: "[1,2,3]"}},
		{Name: "top-level if", Source: src("r = 0\nif True:\n    r = 1\nresult = r", "let r = 0\nif (true) r = 1\nreturn r"), Want: Want{Result: "1"}},
		{Name: "top-level while", Source: src("n = 0\nwhile n < 3:\n    n += 1\nresult = n", "let n = 0\nwhile (n < 3) n++\nreturn n"), Want: Want{Result: "3"}},
		{Name: "while inside a function", Source: src("def f():\n    n = 0\n    while n < 3:\n        n += 1\n    return n\nresult = f()", "function f() {\n  let n = 0\n  while (n < 3) n++\n  return n\n}\nreturn f()"), Want: Want{Result: "3"}},
		{Name: "set", Source: src("result = sorted(list(set([1, 1, 2])))", "return [...new Set([1, 1, 2])]"), Want: Want{Result: "[1,2]"}},
		{Name: "global reassignment", Source: src("g = 1\ng = 2\nresult = g", "let g = 1\ng = 2\nreturn g"), Want: Want{Result: "2"}},
		{Name: "recursion", Source: src("def fib(n):\n    return n if n < 2 else fib(n - 1) + fib(n - 2)\nresult = fib(10)", "function fib(n) { return n < 2 ? n : fib(n - 1) + fib(n - 2) }\nreturn fib(10)"), Want: Want{Result: "55"}},

		// String escapes survive the source and the result.
		{Name: "escaped newline in a literal", Source: src(`result = "a\nb"`, `return "a\nb"`), Want: Want{Result: `"a\nb"`}},
		{Name: "several escapes in a literal", Source: src(`result = "t\tq\"b\\"`, `return "t\tq\"b\\"`), Want: Want{Result: `"t\tq\"b\\"`}},
		{Name: "newline join", Source: src(`result = "\n".join(["a", "b"])`, `return ["a", "b"].join("\n")`), Want: Want{Result: `"a\nb"`}},
		{Name: "newline from its code", Source: src("result = chr(10)", "return String.fromCharCode(10)"), Want: Want{Result: `"\n"`}},
		{Name: "multi-line literal", Source: src("result = \"\"\"a\nb\"\"\"", "return `a\nb`"), Want: Want{Result: `"a\nb"`}},
		{Name: "raw literal keeps the backslash", Source: src(`result = r"a\nb"`, "return String.raw`a\\nb`"), Want: Want{Result: `"a\\nb"`}},

		// Built-ins for parsing a string result and for arithmetic.
		{
			Name:   "json and math are available",
			Source: src("parsed = json.decode(srv.text())\nresult = [len(parsed[\"items\"]), json.encode({\"a\": 1}), math.floor(2.7)]", "const parsed = JSON.parse(srv.text({}))\nreturn [parsed.items.length, JSON.stringify({a: 1}), Math.floor(2.7)]"),
			Text:   `{"items":[1,2,3]}`,
			Want:   Want{Result: `[3,"{\"a\":1}",2]`},
		},
		{
			Name:     "a server named json keeps its binding",
			Source:   src("result = [json.echo(), math.floor(1.5)]", "return [json.echo({}), Math.floor(1.5)]"),
			Bindings: map[string][]string{"json": {"json-echo"}},
			Reply:    returning("from the server", nil),
			Want:     Want{Result: `["from the server",1]`},
		},
		{
			Name:   "a large string result fits the memory budget",
			Source: src("result = len(srv.text())", "return srv.text({}).length"),
			Limits: schemas.MCPCodeModeLimits{MaxMemoryBytes: 1 << 20},
			Text:   largeArrayText,
			Want:   Want{Result: strconv.Itoa(len(largeArrayText))},
		},
		{
			Name:   "decoding a string result is charged to the memory budget",
			Source: src("result = len(json.decode(srv.text()))", "return JSON.parse(srv.text({})).length"),
			Limits: schemas.MCPCodeModeLimits{MaxMemoryBytes: 1 << 20},
			Text:   largeArrayText,
			Want:   Want{ErrBy: errBy("exceeded memory allocation limits", "memory limit")},
		},

		// Memory: allocations past the budget end the run. Steps are unbounded so memory is what stops it.
		{Name: "a huge list is refused", Source: src("result = [0] * 6000000", "return new Array(6000000).fill(0)"), Limits: schemas.MCPCodeModeLimits{MaxSteps: 1 << 40}, Want: Want{ErrBy: errBy("exceeded memory allocation limits", "memory limit")}},
		{Name: "a huge string is refused", Source: src("result = 'x' * 100000000", `return "x".repeat(100000000)`), Limits: schemas.MCPCodeModeLimits{MaxSteps: 1 << 40}, Want: Want{ErrBy: errBy("exceeded memory allocation limits", "memory limit")}},

		// Every unbounded value ends the run with an error.
		{Name: "a squared big integer", Source: src("result = 1 << 128\nfor i in range(6):\n    result *= result", "let result = 1n << 128n\nfor (let i = 0; i < 6; i++) result *= result\nreturn result"), Want: Want{Failed: true}},
		{Name: "a giant shift", Source: src("result = 1 << 1000000000", "return 1n << 1000000000n"), Want: Want{Failed: true}},
		{Name: "a list holding itself", Source: src("result = []\nresult.append(result)", "const result = []\nresult.push(result)\nreturn result"), Want: Want{Failed: true}},
		{Name: "a dict holding itself", Source: src("result = {}\nresult['self'] = result", "const result = {}\nresult.self = result\nreturn result"), Want: Want{Failed: true}},
		{Name: "thirty doublings", Source: src("result = [0]\nfor i in range(30):\n    result = [result, result]", "let result = [0]\nfor (let i = 0; i < 30; i++) result = [result, result]\nreturn result"), Want: Want{Failed: true}},
		{Name: "a hundred nestings", Source: src("result = []\nfor i in range(100):\n    result = [result]", "let result = []\nfor (let i = 0; i < 100; i++) result = [result]\nreturn result"), Want: Want{Failed: true}},
		{Name: "a giant padded string", Source: src("result = '%1000000000s' % 'x'", `return "x".padStart(1000000000)`), Want: Want{Failed: true}},
		{Name: "a giant formatted string", Source: src("result = '{}'.format('x' * 1000000000)", "return `${\"x\".repeat(1000000000)}`"), Want: Want{Failed: true}},
		{Name: "a giant join", Source: src("result = ''.join(['abc'] * 100000000)", `return new Array(100000000).fill("abc").join("")`), Want: Want{Failed: true}},

		// The tool boundary bounds both directions.
		{
			Name:     "cyclic arguments never reach the tool",
			Source:   src("a = []\na.append(a)\nresult = server.echo(value=a)", "const a = []\na.push(a)\nreturn server.echo({value: a})"),
			Bindings: one,
			Want:     Want{Failed: true, Calls: -1},
		},
		{Name: "a cyclic tool result is refused", Source: src("result = server.echo()", "return server.echo({})"), Bindings: one, Reply: func(codemode.ToolCall) (interface{}, error) {
			cycle := map[string]interface{}{}
			cycle["self"] = cycle
			return cycle, nil
		}, Want: Want{Failed: true}},
		{Name: "an oversized tool result is refused", Source: src("result = server.echo()", "return server.echo({})"), Bindings: one, Reply: returning(strings.Repeat("x", schemas.DefaultCodeModeMaxValueBytes+1), nil), Want: Want{Failed: true}},
		{Name: "a tool result with too many values is refused", Source: src("result = server.echo()", "return server.echo({})"), Bindings: one, Reply: returning(make([]interface{}, schemas.DefaultCodeModeMaxValueBytes), nil), Want: Want{Failed: true}},
		{Name: "the default tool call count", Source: src("for i in range(65):\n    server.echo()", "for (let i = 0; i < 65; i++) server.echo({})"), Bindings: one, Reply: returning(nil, nil), Want: Want{Err: "tool call limit", Calls: 64}},

		// Configurable limits apply when lowered and stop applying when raised.
		{Name: "source lowered", Source: src("result = 1 + 2 + 3 + 4", "return 1 + 2 + 3 + 4"), Limits: schemas.MCPCodeModeLimits{MaxSourceBytes: 16}, Want: Want{Err: "source limit"}},
		{Name: "steps lowered", Source: src("for i in range(100000):\n    pass", "for (;;) {}"), Limits: schemas.MCPCodeModeLimits{MaxSteps: 1000}, Want: Want{Err: "steps"}},
		{Name: "memory lowered", Source: src("result = len([0] * 100000)", "return new Array(100000).fill(0).length"), Limits: schemas.MCPCodeModeLimits{MaxMemoryBytes: 64 << 10}, Want: Want{ErrBy: errBy("allocation", "memory limit")}},
		{Name: "logs lowered", Source: src("print('x' * 100)", `print("x".repeat(100))`), Limits: schemas.MCPCodeModeLimits{MaxLogBytes: 64}, Want: Want{Err: "log limit"}},
		{Name: "tool calls lowered", Source: src("for i in range(3):\n    server.echo()", "for (let i = 0; i < 3; i++) server.echo({})"), Bindings: one, Reply: returning(int64(1), nil), Limits: schemas.MCPCodeModeLimits{MaxToolCalls: 2}, Want: Want{Err: "tool call limit"}},
		{Name: "value lowered", Source: src("result = 'x' * 4096", `return "x".repeat(4096)`), Limits: schemas.MCPCodeModeLimits{MaxValueBytes: 2048}, Want: Want{Err: "size limit"}},
		{Name: "depth lowered", Source: src(starlarkNested(5), javaScriptNested(5)), Limits: schemas.MCPCodeModeLimits{MaxNestingDepth: 3}, Want: Want{Err: "nesting limit"}},
		{Name: "steps at default", Source: src("for i in range(2000000):\n    pass", "for (;;) {}"), Want: Want{Err: "steps"}},
		{Name: "steps are not spent waiting on a tool", Source: src("result = srv.wait()", "return srv.wait({})"), Limits: schemas.MCPCodeModeLimits{MaxSteps: 20000}, Custom: waitOutlastsTheStepBudget},
		{Name: "steps raised", Source: src("for i in range(2000000):\n    pass\nresult = 1", "for (let i = 0; i < 2000000; i++) {}\nreturn 1"), Limits: schemas.MCPCodeModeLimits{MaxSteps: 50_000_000}, Want: Want{Result: "1"}},
		{Name: "tool calls raised", Source: src("for i in range(65):\n    server.echo()\nresult = 1", "for (let i = 0; i < 65; i++) server.echo({})\nreturn 1"), Bindings: one, Reply: returning(int64(1), nil), Limits: schemas.MCPCodeModeLimits{MaxToolCalls: 100}, Want: Want{Result: "1", Calls: 65}},
		// An argument over the default value limit and under the raised one (Starlark charges six bytes a character).
		{Name: "value raised", Source: src("server.echo(t='x' * 400000)\nresult = 1", "server.echo({t: \"x\".repeat(1500000)})\nreturn 1"), Bindings: one, Reply: returning(int64(1), nil), Limits: schemas.MCPCodeModeLimits{MaxValueBytes: 4 << 20, MaxMemoryBytes: 256 << 20, MaxSteps: 50_000_000}, Want: Want{Result: "1", Calls: 1}},
		{Name: "depth raised", Source: src(starlarkNested(80), javaScriptNested(80)), Limits: schemas.MCPCodeModeLimits{MaxNestingDepth: 100}, Check: func(t testing.TB, ran Ran) {
			if ran.Result.Errors != nil {
				t.Fatalf("80 nestings under a depth of 100: %s", ran.Result.Errors.Message)
			}
		}},

		// Tool diagnostics never exhaust the print budget.
		{
			Name:     "tool logs do not exhaust the print budget",
			Source:   src("for i in range(30):\n    server.echo()\nresult = 1", "for (let i = 0; i < 30; i++) server.echo({})\nreturn 1"),
			Bindings: one,
			Reply: func(call codemode.ToolCall) (interface{}, error) {
				call.Log("[TOOL] server.echo raw response: " + strings.Repeat("x", 4000))
				return int64(1), nil
			},
			Want: Want{Result: "1", Calls: 30},
			Check: func(t testing.TB, ran Ran) {
				markers := 0
				for _, line := range ran.Result.Logs {
					if strings.Contains(line, "further tool logs omitted") {
						markers++
					}
				}
				if markers != 1 {
					t.Fatalf("want one omission marker, got %d in %d lines", markers, len(ran.Result.Logs))
				}
			},
		},

		// A tool string is readable at its raw size; returning it is charged as JSON.
		{Name: "a large tool string is readable", Source: src("result = len(server.big()['body'])", "return server.big({}).body.length"), Bindings: map[string][]string{"server": {"server-big"}}, Reply: returning(map[string]interface{}{"body": strings.Repeat("x", 300_000)}, nil), Want: Want{Result: "300000"}},
		{Name: "returning a large tool string is charged", Source: only(Starlark, "result = server.big()['body']"), Absent: absent(JavaScript, "JavaScript charges a returned string at its exact JSON size, not a worst-case escape of it", "returning a string whose JSON is over the limit is charged"), Bindings: map[string][]string{"server": {"server-big"}}, Reply: returning(map[string]interface{}{"body": strings.Repeat("x", 300_000)}, nil), Want: Want{Err: "size limit"}},
		{Name: "returning a string whose JSON is over the limit is charged", Source: src("result = server.big()['body']", "return server.big({}).body"), Bindings: map[string][]string{"server": {"server-big"}}, Reply: returning(map[string]interface{}{"body": strings.Repeat("\x01", 200_000)}, nil), Want: Want{Err: "size limit"}},

		// The deadline ends a busy loop.
		{Name: "a busy loop ends at the deadline", Source: src("while True:\n    pass", "for (;;) {}"), Timeout: time.Millisecond, Want: Want{ErrBy: errBy("deadline", "timed out")}},

		// Failed nested calls: one the host could not complete ends the run; an error result is a value or a catchable Error.
		{Name: "an uncaught tool failure fails the run", Source: src("srv.fail()\nresult = 1", "srv.fail({})\nreturn 1"), Want: Want{Err: "upstream said no"}},
		{Name: "a call the host could not complete ends the run", Source: src("r = srv.fail()\nresult = 1", "try { srv.fail({}) } catch (e) { return \"caught\" } finally { return \"finally\" }"), Want: Want{Err: "upstream said no", NoResult: true, Calls: 1}},
		{
			Name:   "a failed call is caught",
			Source: only(JavaScript, "try { srv.failed({}) } catch (e) { return [e instanceof Error, e.message] }"),
			Absent: absent(Starlark, "Starlark has no try: a failed call is a value", "a failed call is detected and read"),
			Want:   Want{Result: `[true,"contact 7 not found"]`, Calls: 1},
		},
		{Name: "a call with no arguments sends an empty object", Source: src("result = srv.echo()", "return srv.echo()"), Want: Want{Result: "{}", Calls: 1}, Check: func(t testing.TB, ran Ran) {
			if calls := ran.Gateway.Calls(); len(calls) != 1 || calls[0] != "srv/srv-echo {}" {
				t.Fatalf("the gateway received %q", calls)
			}
		}},
		{Name: "a big integer result", Source: src("result = 1 << 70", "return 1n << 70n"), Want: Want{Result: `"1180591620717411303424"`}},
		{
			Name:   "a failed call is detected and read",
			Source: only(Starlark, "r = srv.failed()\nresult = [hasattr(r, \"error\"), r.error, type(r)]"),
			Absent: absent(JavaScript, "a failed call throws, so there is no error value to inspect", "a failed call is caught"),
			Want:   Want{Result: `[true,"contact 7 not found","struct"]`},
		},
		{
			Name:   "a failed call returned as-is",
			Source: only(Starlark, "result = srv.failed()"),
			Absent: absent(JavaScript, "a failed call throws, so it cannot be returned", "an uncaught tool failure fails the run"),
			Want:   Want{Result: `{"error":"contact 7 not found"}`},
		},
		{
			Name:   "a dict result has no error attribute",
			Source: only(Starlark, "result = hasattr({\"error\": \"x\"}, \"error\")"),
			Absent: absent(JavaScript, "an object's error key is plain data; failures throw", "a failed call is caught"),
			Want:   Want{Result: "false"},
		},
		{
			Name:   "indexing a failed call raises with a hint",
			Source: only(Starlark, "r = srv.failed()\nresult = r[\"email\"]"),
			Absent: absent(JavaScript, "a failed call throws before it can be indexed", "an uncaught tool failure fails the run"),
			Want:   Want{Failed: true, HintsHave: map[schemas.CodeModeLanguage][]string{Starlark: {`hasattr(r, "error")`}}},
		},

		// Constructs one language refuses.
		{Name: "a module import is refused", Source: src("load(\"json.star\", \"x\")\nresult = 1", "import x from \"y\"\nreturn 1"), Want: Want{Failed: true, Calls: -1}},
		{Name: "try statement is refused with its hint", Source: only(Starlark, "try:\n    x = 1\nexcept:\n    pass"), Absent: absent(JavaScript, "try/catch is part of JavaScript", "a failed call is caught"), Want: Want{Failed: true, HintsHave: map[schemas.CodeModeLanguage][]string{Starlark: {"does NOT support try/except"}}, HintsLack: map[schemas.CodeModeLanguage][]string{Starlark: {"Access dict values with brackets"}}}},
		{Name: "raise statement is refused with its hint", Source: only(Starlark, "raise ValueError('x')"), Absent: absent(JavaScript, "throw is part of JavaScript", "a value then a failure is no result"), Want: Want{Failed: true, HintsHave: map[schemas.CodeModeLanguage][]string{Starlark: {"does NOT support try/except"}}, HintsLack: map[schemas.CodeModeLanguage][]string{Starlark: {"Access dict values with brackets"}}}},
		{Name: "try finally is refused with its hint", Source: only(Starlark, "x = 1\ntry:\n    x = 2\nfinally:\n    pass"), Absent: absent(JavaScript, "try/finally is part of JavaScript", "a failed call is caught"), Want: Want{Failed: true, HintsHave: map[schemas.CodeModeLanguage][]string{Starlark: {"does NOT support try/except"}}, HintsLack: map[schemas.CodeModeLanguage][]string{Starlark: {"Access dict values with brackets"}}}},
	}
	cases = append(cases, hintCases()...)
	cases = append(cases,
		Case{Name: "no global concurrency cap", Custom: noConcurrencyCap},
		Case{Name: "runs are isolated", Custom: runsAreIsolated},
		Case{Name: "the engine names its language", Custom: func(t *testing.T, engine codemode.Engine) {
			if l := engine.Language(); l != Starlark && l != JavaScript {
				t.Fatalf("language %q", l)
			}
		}},
	)
	return cases
}()

// largeArrayText is a 200,000-element JSON array: small as text, large once decoded.
var largeArrayText = "[" + strings.TrimSuffix(strings.Repeat("1,", 200_000), ",") + "]"

// hintCases are the hints a failed run carries, each from a real run of the engine.
func hintCases() []Case {
	get := map[string][]string{"srv": {"srv-get"}}
	have := func(starlark, javascript []string) map[schemas.CodeModeLanguage][]string {
		return map[schemas.CodeModeLanguage][]string{Starlark: starlark, JavaScript: javascript}
	}
	long := returning(strings.Repeat("b", 100_000), nil)
	bounded := func(t testing.TB, ran Ran) {
		if ran.Result.Errors == nil {
			t.Fatalf("want an error, got %v", ran.Result.Result)
		}
		if hints := strings.Join(ran.Result.Errors.Hints, "\n"); len(hints) > 1024 {
			t.Fatalf("hints repeat the long name: %d bytes", len(hints))
		}
	}
	return []Case{
		{Name: "hint for an undefined variable", Source: src("result = foo", "return foo"), Bindings: map[string][]string{"calculator": {"calculator-add"}, "weather": {"weather-get"}},
			Want: Want{Failed: true, HintsHave: have([]string{"Variable 'foo' is not defined."}, []string{"foo is not defined."})}},
		{Name: "hint for an undefined variable names the fresh scope", Source: src("result = commits_n8n", "return commits_n8n"), Bindings: map[string][]string{"Github": {"Github-list"}, "SqLite": {"SqLite-query"}},
			Want: Want{Failed: true, HintsHave: have([]string{"Variable 'commits_n8n' is not defined.", "fresh scope"}, []string{"commits_n8n is not defined.", "fresh scope"})}},
		{Name: "hint for a syntax error", Source: src("result = (", "const x = ("), Want: Want{Failed: true, HintsHave: have(nil, []string{"brackets"})}},
		{Name: "hint for a missing dict key", Source: only(Starlark, "d = {\"a\": 1}\nx = d[\"x\"]"), Absent: absent(JavaScript, "a missing key reads as undefined", "hint for reading past an undefined value"),
			Want: Want{Failed: true, HintsHave: have([]string{`The dict has no key "x"`, `r.get("x", default)`}, nil), HintsLack: have([]string{"Check the error message above"}, nil)}},
		{Name: "hint for reading past an undefined value", Source: only(JavaScript, "const d = {a: 1}\nreturn d.x.y"), Absent: absent(Starlark, "a missing key raises at the read", "hint for a missing dict key"),
			Want: Want{Failed: true, HintsHave: have(nil, []string{"undefined or null", "d.x is undefined"}), HintsLack: have(nil, []string{"Check the error message above"})}},
		{Name: "hint for a tool error that mentions a key", Source: src("r = srv.get()", "const r = srv.get({})"), Bindings: get, Reply: returning(nil, errors.New("API key not found")),
			Want: Want{Failed: true, HintsLack: have([]string{"Dictionary key", "dict has no key"}, []string{"undefined or null", "has no key"})}},
		{Name: "hint for an unknown tool", Source: src("r = srv.gett()", "const r = srv.gett({})"), Bindings: get,
			Want: Want{Failed: true, HintsHave: have([]string{"srv has no tool gett", "readToolFile"}, []string{"gett", "readToolFile"}), HintsLack: have([]string{"Use dict access syntax"}, []string{"undefined or null"})}},
		{Name: "hint for an attribute read on a dict", Source: only(Starlark, "d = {\"a\": 1}\nx = d.a"), Absent: absent(JavaScript, "a property read is how JavaScript reads an object", "hint for reading past an undefined value"),
			Want: Want{Failed: true, HintsHave: have([]string{`r["a"] or r.get("a", default)`}, nil)}},
		{Name: "hint for a function a built-in lacks", Source: src("x = json.parse(\"{}\")", "const x = JSON.decode(\"{}\")"),
			Want: Want{Failed: true, HintsHave: have([]string{"The json module has decode, encode, indent", "floor"}, []string{"JSON.parse", "JSON.stringify"}), HintsLack: have(nil, []string{"readToolFile"})}},
		{Name: "hint for a server bound under a built-in's name", Source: src("x = json.parse()", "const x = json.parse({})"), Bindings: map[string][]string{"json": {"json-get"}},
			Want: Want{Failed: true, HintsHave: have([]string{"json has no tool parse"}, []string{"parse", "readToolFile"}), HintsLack: have([]string{"json module"}, []string{"JSON.parse"})}},
		{Name: "hint for a string method the language lacks", Source: src("x = \"name\".ljust(10)", "const x = \"name\".ljust(10)"),
			Want: Want{Failed: true, HintsHave: have([]string{"str has no .ljust method"}, []string{"ljust"}), HintsLack: have([]string{"json.decode", "server's text"}, []string{"JSON.parse", "readToolFile"})}},
		{Name: "hint for an object method called on a string result", Source: src("r = srv.get()\nx = r.get(\"a\")", "const r = srv.get({})\nconst x = r.get(\"a\")"), Bindings: get, Reply: returning(`{"a": 1}`, nil),
			Want: Want{Failed: true, HintsHave: have([]string{"json.decode("}, []string{"JSON.parse("})}},
		{Name: "hint for indexing a string result", Source: only(Starlark, "r = srv.get()\nx = r[\"a\"]"), Bindings: get, Reply: returning(`{"a": 1}`, nil), Absent: absent(JavaScript, "indexing a string by a key reads undefined", "hint for an object method called on a string result"),
			Want: Want{Failed: true, HintsHave: have([]string{"json.decode("}, nil)}},
		{Name: "hint for an attribute read on a failed call", Source: only(Starlark, "r = srv.get()\nx = r.email"), Bindings: get, Reply: returning(codemode.ToolError{Message: "not found"}, nil), Absent: absent(JavaScript, "a failed call throws before its result is read", "an uncaught tool failure fails the run"),
			Want: Want{Failed: true, HintsHave: have([]string{`hasattr(r, "error")`}, nil), HintsLack: have([]string{"has no tool"}, nil)}},
		{Name: "hint for an undefined server", Source: src("x = youtube.search()", "const x = youtube.search({})"), Bindings: get,
			Want: Want{Failed: true, HintsHave: have([]string{"Variable 'youtube' is not defined."}, []string{"youtube is not defined.", "srv"})}},
		{Name: "a long attribute name on a dict keeps hints short", Source: src("n = srv.get()\nx = getattr({\"a\": 1}, n)", "const n = srv.get({})\nreturn ({a: 1})[n].x"), Bindings: get, Reply: long, Want: Want{Failed: true}, Check: bounded},
		{Name: "a long attribute name on a server keeps hints short", Source: src("n = srv.get()\nx = getattr(srv, n)", "const n = srv.get({})\nreturn srv[n]({})"), Bindings: get, Reply: long, Want: Want{Failed: true}, Check: bounded},
		{Name: "a long method name on a string keeps hints short", Source: src("n = srv.get()\nx = getattr(\"s\", n)", "const n = srv.get({})\nreturn \"s\"[n]()"), Bindings: get, Reply: long, Want: Want{Failed: true}, Check: bounded},
		{Name: "a long missing key keeps hints short", Source: src("n = srv.get()\nx = {\"a\": 1}[n]", "const n = srv.get({})\nreturn ({a: 1})[n][n]"), Bindings: get, Reply: long, Want: Want{Failed: true}, Check: bounded},
		{Name: "a script that stops itself gets one hint", Source: src("fail(\"update failed: permission denied\")", "throw new Error(\"update failed: permission denied\")"),
			Want: Want{Failed: true}, Check: func(t testing.TB, ran Ran) {
				if len(ran.Result.Errors.Hints) > 1 {
					t.Fatalf("a script that stopped itself gets generic advice: %q", ran.Result.Errors.Hints)
				}
			}},
	}
}

// waitOutlastsTheStepBudget parks a run in a tool call for 50 times its step budget: waiting is not script time.
func waitOutlastsTheStepBudget(t *testing.T, engine codemode.Engine) {
	g := &Gateway{Release: make(chan struct{})}
	go func() {
		time.Sleep(time.Second)
		close(g.Release)
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	result := engine.Run(ctx, codemode.Run{Source: waitSource[engine.Language()], Limits: schemas.MCPCodeModeLimits{MaxSteps: 20000}.WithDefaults(), Bindings: Srv, Call: g.Call})
	if result.Errors != nil || !result.HasResult {
		t.Fatalf("a run waiting on a tool spent its step budget: %+v", result.Errors)
	}
}

// waitSource is the script that parks in one slow tool call, per language.
var waitSource = src("result = srv.wait()", "return srv.wait({})")

// noConcurrencyCap runs 1000 executions parked in slow tool calls: none may block or refuse
// another, and every one returns once released.
func noConcurrencyCap(t *testing.T, engine codemode.Engine) {
	const executions = 1000
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	g := &Gateway{Entered: make(chan struct{}, executions), Release: make(chan struct{})}
	results := make(chan codemode.Result, executions)
	limits := schemas.MCPCodeModeLimits{}.WithDefaults()
	for i := 0; i < executions; i++ {
		go func() {
			results <- engine.Run(ctx, codemode.Run{Source: waitSource[engine.Language()], Limits: limits, Bindings: Srv, Call: g.Call})
		}()
	}
	for i := 0; i < executions; i++ {
		select {
		case <-g.Entered:
		case result := <-results:
			close(g.Release)
			t.Fatalf("an execution finished before every one reached its tool call: %+v", result.Errors)
		case <-ctx.Done():
			t.Fatal("executions did not run concurrently")
		}
	}
	close(g.Release)
	for i := 0; i < executions; i++ {
		if result := <-results; result.Errors != nil || !result.HasResult {
			t.Fatalf("a concurrent execution failed: %+v", result.Errors)
		}
	}
}

// runsAreIsolated checks that nothing one run defines or changes reaches the next.
func runsAreIsolated(t *testing.T, engine codemode.Engine) {
	run := func(source string) codemode.Result {
		return engine.Run(context.Background(), codemode.Run{Source: source, Limits: schemas.MCPCodeModeLimits{}.WithDefaults(), Bindings: Srv, Call: (&Gateway{}).Call})
	}
	switch engine.Language() {
	case Starlark:
		if r := run("leftover = 1\nresult = 1"); r.Errors != nil {
			t.Fatal(r.Errors.Message)
		}
		if r := run("result = leftover"); r.Errors == nil {
			t.Fatalf("a run saw the previous run's global: %v", r.Result)
		}
	default:
		if r := run("Object.prototype.polluted = 1\nArray.prototype.push = null\nglobalThis.leftover = 1\nreturn 1"); r.Errors != nil {
			t.Fatal(r.Errors.Message)
		}
		r := run("return [({}).polluted === undefined, typeof [].push, typeof globalThis.leftover]")
		if got, _ := schemas.MarshalSorted(r.Result); string(got) != `[true,"function","undefined"]` {
			t.Fatalf("a run saw the previous one: %s", got)
		}
	}
}
