// Bifrost code mode bootstrap. Trusted: it runs on a fresh runtime before any model-written
// code. It removes every global that is not on the reviewed allowlist, and hands the gateway
// the intrinsics it needs, captured before a script can replace them. It fails closed: a
// global it cannot remove ends the run before the script is compiled.
(function () {
	"use strict";
	const g = globalThis;
	const ownKeys = Reflect.ownKeys;
	const deleteProperty = Reflect.deleteProperty;
	const allowed = [
		// Values and the global object itself.
		"undefined", "NaN", "Infinity", "globalThis",
		// Fundamental objects and errors.
		"Object", "Function", "Array", "String", "Number", "Boolean", "Symbol", "BigInt",
		"Error", "EvalError", "RangeError", "ReferenceError", "SyntaxError", "TypeError", "URIError", "AggregateError",
		// Computation with no reach outside the runtime.
		"Math", "JSON", "Date", "RegExp", "Map", "Set", "WeakMap", "WeakSet", "Proxy", "Reflect", "Promise", "Iterator",
		"parseInt", "parseFloat", "isNaN", "isFinite", "encodeURI", "encodeURIComponent", "decodeURI", "decodeURIComponent",
		// Binary data, bounded by the runtime's memory limit.
		"ArrayBuffer", "DataView", "Int8Array", "Uint8Array", "Uint8ClampedArray", "Int16Array", "Uint16Array",
		"Int32Array", "Uint32Array", "Float16Array", "Float32Array", "Float64Array", "BigInt64Array", "BigUint64Array",
	];
	const keep = new Set(allowed);
	const keys = ownKeys(g);
	for (let i = 0; i < keys.length; i++) {
		const key = keys[i];
		if (!keep.has(key) && !deleteProperty(g, key)) {
			throw new Error("bootstrap: cannot remove global " + String(key));
		}
	}
	const left = ownKeys(g);
	for (let i = 0; i < left.length; i++) {
		if (!keep.has(left[i])) {
			throw new Error("bootstrap: global " + String(left[i]) + " survived");
		}
	}
	const intrinsics = Object.create(null);
	intrinsics.stringify = JSON.stringify;
	intrinsics.parse = JSON.parse;
	intrinsics.allowed = allowed.join(",");
	return Object.freeze(intrinsics);
})
