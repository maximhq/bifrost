package codemodeconformance

import "testing"

// The JavaScript body is an async function; Starlark has no await, so each of these names the
// nearest case Starlark runs.
func init() {
	noAwait := absent(Starlark, "Starlark has no await: a call returns its result", "a call with no arguments sends an empty object")
	Cases = append(Cases,
		Case{Name: "await on a tool call", Source: only(JavaScript, "const r = await srv.echo({a: 1})\nreturn r"), Absent: noAwait, Want: Want{Result: `{"a":1}`, Calls: 1}},
		Case{Name: "async helper function", Source: only(JavaScript, "const get = async (n) => (await srv.echo({n})).n\nreturn [await get(1), await get(2)]"), Absent: noAwait, Want: Want{Result: "[1,2]", Calls: 2}},
		Case{Name: "Promise.all over two tool calls keeps order", Source: only(JavaScript, "const [a, b] = await Promise.all([srv.echo({n: 1}), srv.echo({n: 2})])\nreturn [a.n, b.n]"), Absent: noAwait,
			Want: Want{Result: "[1,2]", Calls: 2}, Check: func(t testing.TB, ran Ran) {
				if calls := ran.Gateway.Calls(); len(calls) != 2 || calls[0] != `srv/srv-echo {"n":1}` || calls[1] != `srv/srv-echo {"n":2}` {
					t.Fatalf("the calls ran out of order: %q", calls)
				}
			}},
		Case{Name: "a rejected promise is the script's error", Source: only(JavaScript, "await Promise.reject(new Error(\"no luck\"))"),
			Absent: absent(Starlark, "Starlark has no promises", "an uncaught tool failure fails the run"), Want: Want{Err: "no luck", NoResult: true}},
		Case{Name: "awaiting a promise that never settles", Source: only(JavaScript, "await new Promise(() => {})\nreturn 1"),
			Absent: absent(Starlark, "Starlark has no promises", "steps at default"), Want: Want{Err: "never settles", NoResult: true}},
	)
}
