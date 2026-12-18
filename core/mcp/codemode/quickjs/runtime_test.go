//go:build !tinygo && !wasm

package quickjs

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
)

// pinnedGlobals is the exact global object a script starts with. Changing it is a security
// review: every name added is something model-written code can reach.
const pinnedGlobals = "undefined,NaN,Infinity,globalThis,Object,Function,Array,String,Number,Boolean,Symbol,BigInt," +
	"Error,EvalError,RangeError,ReferenceError,SyntaxError,TypeError,URIError,AggregateError,Math,ArrayBuffer," +
	"Int8Array,Uint8Array,Uint8ClampedArray,Int16Array,Uint16Array,Int32Array,Uint32Array,Float16Array,Float32Array," +
	"Float64Array,BigInt64Array,BigUint64Array,DataView,Proxy,Reflect,Promise,RegExp,Date,Map,Set,WeakMap,WeakSet,JSON," +
	"parseInt,parseFloat,isNaN,isFinite,Iterator,encodeURI,encodeURIComponent,decodeURI,decodeURIComponent"

// removedGlobals are the globals the bootstrap must delete.
var removedGlobals = []string{"SharedArrayBuffer", "Atomics", "WeakRef", "FinalizationRegistry", "ShadowRealm", "queueMicrotask",
	"Intl", "Temporal", "DisposableStack", "AsyncDisposableStack", "SuppressedError", "escape", "unescape", "eval"}

// evalBody runs body as a strict function body on a bootstrapped runtime, with nothing of the
// gateway installed, and returns its value as a string. Jobs the body queued run after it.
func evalBody(t testing.TB, body string) (string, error) {
	t.Helper()
	rt := newRuntime(schemas.MCPCodeModeLimits{}.WithDefaults())
	defer rt.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := bootstrap(ctx, rt); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	v, err := rt.EvalFileContext(ctx, "code.js", "(function(){\n\"use strict\";\n"+body+"\n})()")
	if err != nil {
		return "", err
	}
	return v.String(), nil
}

// mustEval evaluates body on a bootstrapped runtime and returns the result as text.
func mustEval(t *testing.T, body string) string {
	t.Helper()
	out, err := evalBody(t, body)
	if err != nil {
		t.Fatalf("%q: %v", body, err)
	}
	return out
}

// The bootstrap leaves exactly the reviewed allowlist of globals.
func TestBootstrapLeavesExactlyTheAllowlist(t *testing.T) {
	if got := mustEval(t, `return Reflect.ownKeys(globalThis).map(String).join(",")`); got != pinnedGlobals {
		t.Fatalf("globals changed:\n got %s\nwant %s", got, pinnedGlobals)
	}
	for _, name := range removedGlobals {
		if got := mustEval(t, `return typeof globalThis[`+fmt.Sprintf("%q", name)+`] + "/" + typeof `+name); got != "undefined/undefined" {
			t.Errorf("%s is still reachable: %s", name, got)
		}
	}
}

// Code generation is unreachable by behavior: through every function prototype, not only the
// globals the bootstrap removed.
func TestCodeGenerationIsUnreachable(t *testing.T) {
	for _, source := range []string{
		`return Function("return 1")()`,
		`return (function(){}).constructor("return 1")()`,
		`return Object.getPrototypeOf(async function(){}).constructor("return 1")`,
		`return Object.getPrototypeOf(function*(){}).constructor("yield 1")`,
		`return Object.getPrototypeOf(async function*(){}).constructor("yield 1")`,
		`return new (Object.getPrototypeOf(() => 1).constructor)("return 1")()`,
		`return globalThis.eval("1")`,
		`return (0, Reflect.get(globalThis, "eval"))("1")`,
	} {
		out, err := evalBody(t, source)
		if err == nil {
			t.Errorf("%s ran: %q", source, out)
		}
	}
	// A module load never happens: there is no loader. The state is read after the jobs the script
	// queued have run, so a module that ran during that drain would be seen.
	got := evalThenRead(t, `globalThis.state = "pending";
const p = import("data:text/javascript,globalThis.x=1");
p.then(() => { globalThis.state = "fulfilled"; }, () => { globalThis.state = "rejected"; });
return typeof p;`, `globalThis.state + "/" + typeof globalThis.x`)
	if got != "rejected/undefined" {
		t.Fatalf("import(): %s", got)
	}
}

// evalThenRead runs body like evalBody, then evaluates expr on the same runtime once the jobs the
// body queued have run, and returns expr's value as a string.
func evalThenRead(t *testing.T, body, expr string) string {
	t.Helper()
	rt := newRuntime(schemas.MCPCodeModeLimits{}.WithDefaults())
	defer rt.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := bootstrap(ctx, rt); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	if _, err := rt.EvalFileContext(ctx, "code.js", "(function(){\n\"use strict\";\n"+body+"\n})()"); err != nil {
		t.Fatalf("%q: %v", body, err)
	}
	v, err := rt.EvalFileContext(ctx, "read.js", expr)
	if err != nil {
		t.Fatalf("%q: %v", expr, err)
	}
	return v.String()
}

// Date, number and string methods that read locale data work, in UTC and the fixed locale.
func TestDateAndLocale(t *testing.T) {
	got := mustEval(t, `return [new Date(0).toISOString(), new Date(0).toString(), new Date(0).toLocaleString(),
		(1234.5).toLocaleString(), "a".localeCompare("b"), "abc".normalize("NFD"), JSON.stringify({d: new Date(0)})].join("|")`)
	// The zone's display name is locale data: the full data names it, gointl_zstd_slim prints the offset.
	for _, zone := range []string{"Coordinated Universal Time", "GMT+00:00"} {
		want := `1970-01-01T00:00:00.000Z|Thu Jan 01 1970 00:00:00 GMT+0000 (` + zone + `)|1/1/1970, 12:00:00 AM|1,234.5|-1|abc|{"d":"1970-01-01T00:00:00.000Z"}`
		if got == want {
			return
		}
	}
	t.Fatalf("Date and locale methods changed: %s", got)
}
