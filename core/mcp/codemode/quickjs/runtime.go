//go:build !tinygo && !wasm

// Package quickjs is the JavaScript code mode engine. A script runs in a QuickJS runtime
// (github.com/go-quickjs/go-quickjs) inside the gateway process: one fresh runtime per
// execution, set up in a fixed order, with every global off a reviewed allowlist removed,
// no code generation, and every crossing between the script and the gateway made as JSON
// text through intrinsics captured before the script runs.
//
// The runtime is the only isolation: an engine bug that crashes the Go runtime or corrupts
// memory, or an engine operation that cannot be interrupted, reaches the whole gateway.
package quickjs

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"sync"
	"time"

	qjs "github.com/go-quickjs/go-quickjs"
	"github.com/maximhq/bifrost/core/schemas"
)

const (
	bootstrapName = "bifrost-internal.js" // what errors call the bootstrap; its frames are stripped
	stackSlots    = 1 << 16               // value slots shared by all call frames
	maxCallDepth  = 1000                  // frames, independent of the slots
	fixedLocale   = "en-US"               // Date and number formatting never follow the host
)

// pinnedAllowlist is the bootstrap's allowlist, in its order. The bootstrap reports the list it
// enforced, and a runtime whose list differs is refused, so the two cannot drift apart.
const pinnedAllowlist = "undefined,NaN,Infinity,globalThis,Object,Function,Array,String,Number,Boolean,Symbol,BigInt,Error,EvalError,RangeError,ReferenceError,SyntaxError,TypeError,URIError,AggregateError,Math,JSON,Date,RegExp,Map,Set,WeakMap,WeakSet,Proxy,Reflect,Promise,Iterator,parseInt,parseFloat,isNaN,isFinite,encodeURI,encodeURIComponent,decodeURI,decodeURIComponent,ArrayBuffer,DataView,Int8Array,Uint8Array,Uint8ClampedArray,Int16Array,Uint16Array,Int32Array,Uint32Array,Float16Array,Float32Array,Float64Array,BigInt64Array,BigUint64Array"

//go:embed bifrost-internal.js
var bootstrapSource string

// bootstrapProgram is the bootstrap compiled once and shared by every runtime.
var bootstrapProgram = sync.OnceValues(func() (*qjs.Program, error) {
	return qjs.Compile(bootstrapName, bootstrapSource, qjs.WithStrict())
})

// intrinsics are the bootstrap's captures, held by Go so a script cannot replace them.
type intrinsics struct {
	stringify  qjs.Value // JSON.stringify with the BigInt replacer
	bigLimit   qjs.Value // what stringify throws for a BigInt over 4096 bits
	logText    qjs.Value // stringify for a log line, which throws cycle for a value that holds itself
	cycle      qjs.Value // what logText throws for a cycle
	slice      qjs.Value // String.prototype.slice, as slice(text, from, to)
	unitAt     qjs.Value // String.prototype.charCodeAt, as unitAt(text, index)
	parse      qjs.Value // JSON.parse
	excerpt    qjs.Value // (value, limit) => a string conversion of value cut to limit code units
	protoOf    qjs.Value // Object.getPrototypeOf
	objProto   qjs.Value // Object.prototype
	install    qjs.Value // binds the servers (see bifrost-internal.js)
	installLog qjs.Value // binds console.log and print
	restricted qjs.Value // the async context of work outside the script body
	fail       qjs.Value // throws a branded Error, the one kind the tool bridge trims
	allowed    string    // the allowlist the bootstrap enforced, comma separated
}

// newRuntime builds the runtime one execution uses. It is the one place runtime options are
// set: memory, stack and call depth bounded, code generation off (eval and every Function
// constructor refuse), a fixed locale and UTC, and Atomics.wait unable to block. The runtime
// has no standard library, debugger, module loader, workers, Wasm or JIT: none is added here.
func newRuntime(limits schemas.MCPCodeModeLimits) *qjs.Runtime {
	rt := qjs.New(
		qjs.WithoutCodeGeneration(),
		qjs.WithMemoryLimit(int64(limits.MaxMemoryBytes)),
		qjs.WithStackSize(stackSlots),
		qjs.WithMaxCallDepth(maxCallDepth),
		qjs.WithLocale(fixedLocale),
	)
	rt.SetTimeZone(time.UTC)
	rt.SetCanBlock(false)
	return rt
}

// bootstrap runs the trusted bootstrap on rt, which removes every global off the allowlist and
// fails closed, and returns the intrinsics it captured after checking they behave as the
// built-ins do. It runs before any script code, on the goroutine that owns rt.
func bootstrap(ctx context.Context, rt *qjs.Runtime) (captures intrinsics, err error) {
	program, err := bootstrapProgram()
	if err != nil {
		return captures, err
	}
	factory, err := rt.RunProgramContext(ctx, program)
	if err != nil {
		return captures, err
	}
	if !factory.IsFunction() {
		return captures, errors.New("bootstrap did not return a function")
	}
	captured, err := factory.CallContext(ctx)
	if err != nil {
		return captures, err
	}
	if captures.stringify, err = captured.Get("stringify"); err != nil {
		return captures, err
	}
	if captures.bigLimit, err = captured.Get("bigLimit"); err != nil {
		return captures, err
	}
	if captures.logText, err = captured.Get("logStringify"); err != nil {
		return captures, err
	}
	if captures.cycle, err = captured.Get("cycle"); err != nil {
		return captures, err
	}
	if captures.slice, err = captured.Get("slice"); err != nil {
		return captures, err
	}
	if captures.unitAt, err = captured.Get("unitAt"); err != nil {
		return captures, err
	}
	if captures.fail, err = captured.Get("fail"); err != nil {
		return captures, err
	}
	if captures.restricted, err = captured.Get("restricted"); err != nil {
		return captures, err
	}
	if captures.parse, err = captured.Get("parse"); err != nil {
		return captures, err
	}
	if captures.excerpt, err = captured.Get("excerpt"); err != nil {
		return captures, err
	}
	if !captures.excerpt.IsFunction() {
		return captures, errors.New("bootstrap captured no excerpt function")
	}
	if captures.protoOf, err = captured.Get("getPrototypeOf"); err != nil {
		return captures, err
	}
	if captures.objProto, err = captured.Get("objectPrototype"); err != nil {
		return captures, err
	}
	if captures.install, err = captured.Get("install"); err != nil {
		return captures, err
	}
	if captures.installLog, err = captured.Get("installLog"); err != nil {
		return captures, err
	}
	allowed, err := captured.Get("allowed")
	if err != nil {
		return captures, err
	}
	captures.allowed = allowed.String()
	if captures.allowed != pinnedAllowlist {
		return captures, fmt.Errorf("bootstrap enforced another allowlist: %q", captures.allowed)
	}
	// The captures must be the real JSON functions: a round trip proves both work.
	if !captures.stringify.IsFunction() || !captures.parse.IsFunction() || !captures.protoOf.IsFunction() || !captures.objProto.IsObject() ||
		!captures.bigLimit.IsObject() || !captures.logText.IsFunction() || !captures.cycle.IsObject() || !captures.slice.IsFunction() || !captures.unitAt.IsFunction() || !captures.install.IsFunction() || !captures.installLog.IsFunction() || !captures.restricted.IsObject() || !captures.fail.IsFunction() {
		return captures, errors.New("bootstrap captured no JSON functions")
	}
	parsed, err := captures.parse.CallContext(ctx, `{"a":[1,"x",null]}`)
	if err != nil {
		return captures, err
	}
	text, err := captures.stringify.CallContext(ctx, parsed)
	if err != nil {
		return captures, err
	}
	if !text.IsString() || text.String() != `{"a":[1,"x",null]}` {
		return captures, fmt.Errorf("captured JSON functions do not round trip: %q", text.String())
	}
	return captures, nil
}
