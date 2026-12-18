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
	// Captured now, before any script code runs: install is called after the script's wrapper
	// program ran, when Object, JSON and every prototype may have been replaced. It calls only
	// these bindings, and builds descriptors and objects with no prototype, so nothing a script
	// put on a prototype is read.
	const defineProperty = Object.defineProperty;
	const freeze = Object.freeze;
	const create = Object.create;
	const parse = JSON.parse;
	const constant = function (value) {
		const descriptor = create(null);
		descriptor.value = value;
		descriptor.writable = false;
		descriptor.enumerable = true;
		descriptor.configurable = false;
		return descriptor;
	};
	const apply = Reflect.apply;
	const indexOf = String.prototype.indexOf;
	const cut = String.prototype.slice;
	const lastIndexOf = String.prototype.lastIndexOf;
	const errorStack = Reflect.getOwnPropertyDescriptor(Error.prototype, "stack");
	const readStack = errorStack === undefined ? undefined : errorStack.get;
	const Failure = Error;
	const bridged = new WeakSet();
	const brand = WeakSet.prototype.add;
	const unbrand = WeakSet.prototype.delete;
	// fail throws an Error the bridge made, with message: the gateway throws through it the errors
	// a script may catch (a tool's error, a call it refused), and only these are branded.
	const fail = function (message) {
		const err = new Failure(message);
		apply(brand, bridged, [err]);
		throw err;
	};
	// trimStack drops every line naming the bootstrap from the stack of an error the bridge made,
	// so a script that catches it sees its own frames only. Anything else a call throws, a value
	// the script threw from a getter its argument ran included, is left as it was thrown: it is
	// looked up by identity in a WeakSet, which runs none of its code, and is trimmed only the
	// first time it crosses. The bridge's own error is
	// an ordinary Error, read through the engine's stack getter captured here.
	// A bootstrap frame is one located in this file: the location is the text in a frame's last
	// parentheses, or after "at " when it has none. A function's name is never read, so a script
	// method named after this file keeps its frame.
	const internalFrame = function (line) {
		const open = apply(lastIndexOf, line, ["("]);
		const at = apply(indexOf, line, ["at "]);
		const location = open >= 0 ? apply(cut, line, [open + 1]) : at >= 0 ? apply(cut, line, [at + 3]) : line;
		return apply(indexOf, location, ["bifrost-internal.js"]) === 0;
	};
	const trimStack = function (err) {
		// The brand is consumed here: the error is trimmed once, before the script ever sees it, so
		// one the script caught (and perhaps froze) and threw back across the bridge passes as is.
		if (!apply(unbrand, bridged, [err]) || readStack === undefined) {
			return;
		}
		const text = apply(readStack, err, []);
		if (typeof text !== "string") {
			return;
		}
		let kept = "";
		for (let from = 0; from < text.length; ) {
			let end = apply(indexOf, text, ["\n", from]);
			if (end < 0) {
				end = text.length;
			}
			const line = apply(cut, text, [from, end]);
			if (!internalFrame(line)) {
				kept = kept === "" ? line : kept + "\n" + line;
			}
			from = end + 1;
		}
		const descriptor = create(null);
		descriptor.value = kept;
		descriptor.writable = true;
		descriptor.enumerable = false;
		descriptor.configurable = true;
		defineProperty(err, "stack", descriptor);
	};
	const tool = function (callTool, id) {
		return freeze(function (argument) {
			try {
				return callTool(id, argument, arguments.length);
			} catch (err) {
				trimStack(err);
				throw err;
			}
		});
	};
	// install binds the servers. plan is JSON text: a list of
	// {n: server name, g: whether it is also a global, t: [[callable name, tool id], ...]}.
	const install = function (callTool, planText) {
		const plan = parse(planText);
		const servers = create(null);
		for (let i = 0; i < plan.length; i++) {
			const entry = plan[i];
			const server = create(null);
			const tools = entry.t;
			for (let j = 0; j < tools.length; j++) {
				defineProperty(server, tools[j][0], constant(tool(callTool, tools[j][1])));
			}
			freeze(server);
			defineProperty(servers, entry.n, constant(server));
			if (entry.g) {
				defineProperty(g, entry.n, constant(server));
			}
		}
		defineProperty(g, "servers", constant(freeze(servers)));
	};
	// installLog binds console.log and print to logLine.
	const installLog = function (logLine) {
		const log = freeze(function () {
			logLine(arguments);
		});
		const console = create(null);
		defineProperty(console, "log", constant(log));
		defineProperty(g, "console", constant(freeze(console)));
		defineProperty(g, "print", constant(log));
	};

	// toJSONText is JSON.stringify in one pass with a replacer that writes a BigInt as its decimal
	// string, as a Starlark integer beyond int64 is. A BigInt over 4096 bits is refused, as
	// Starlark refuses it, by throwing bigLimit, which the gateway recognizes by identity and
	// treats as a size limit the script cannot catch.
	const bigLimit = Object.freeze(new TypeError("a BigInt over 4096 bits exceeds the code mode integer size limit"));
	// logJSONText is toJSONText for a log line, which also throws cycle, recognized by identity, for
	// a value that holds itself. It tracks the ancestors from each call's holder by identity, in an
	// object with no prototype, so telling a cycle from a script's own throw runs no script code.
	const cycle = Object.freeze(create(null));
	let logJSONText;
	const toJSONText = (function () {
		const plain = JSON.stringify;
		const bigToString = BigInt.prototype.toString;
		const call = Reflect.apply;
		const bound = 1n << 4096n;
		const replacer = function (key, value) {
			if (typeof value !== "bigint") {
				return value;
			}
			if (value >= bound || value <= -bound) {
				throw bigLimit;
			}
			return call(bigToString, value, []);
		};
		logJSONText = function (value) {
			const line = create(null);
			let depth = 0;
			return plain(value, function (key, value) {
				while (depth > 0 && line[depth - 1] !== this) {
					depth--;
				}
				if (typeof value === "object" && value !== null) {
					for (let i = 0; i < depth; i++) {
						if (line[i] === value) {
							throw cycle;
						}
					}
					line[depth++] = value;
				}
				return replacer(key, value);
			});
		};
		return function (value) {
			return plain(value, replacer);
		};
	})();
	// slice and unitAt let the gateway copy a long string in bounded pieces.
	const slice = (function () {
		const sliceOf = String.prototype.slice;
		const call = Reflect.apply;
		return function (text, from, to) {
			return call(sliceOf, text, [from, to]);
		};
	})();
	const unitAt = (function () {
		const charCodeAt = String.prototype.charCodeAt;
		const call = Reflect.apply;
		return function (text, index) {
			return call(charCodeAt, text, [index]);
		};
	})();
	const intrinsics = Object.create(null);
	intrinsics.install = install;
	intrinsics.installLog = installLog;
	intrinsics.stringify = toJSONText;
	intrinsics.logStringify = logJSONText;
	intrinsics.cycle = cycle;
	intrinsics.bigLimit = bigLimit;
	intrinsics.slice = slice;
	intrinsics.unitAt = unitAt;
	intrinsics.parse = JSON.parse;
	intrinsics.getPrototypeOf = Object.getPrototypeOf;
	intrinsics.objectPrototype = Object.prototype;
	// restricted marks, as the async context, work done outside the script body; the engine
	// carries it into every job queued meanwhile.
	intrinsics.restricted = Object.freeze(Object.create(null));
	intrinsics.fail = fail;
	intrinsics.allowed = allowed.join(",");
	{
		// excerpt converts a value to a string as the language does (a Symbol throws) and keeps at most
		// its first limit code units, so the gateway copies only that prefix out of the runtime. An
		// object that converts through the built-in Error.prototype.toString has its name and message
		// cut before they are joined, as that method joins them, so a huge message is never copied whole.
		// It cuts with the methods captured here, which a script cannot replace.
		const errorToString = Error.prototype.toString;
		const toPrimitive = Symbol.toPrimitive;
		const apply = Reflect.apply;
		const stringSlice = String.prototype.slice;
		const clip = (text, limit) => (text.length > limit ? apply(stringSlice, text, [0, limit]) : text);
		const isPrimitive = (value) => value === null || (typeof value !== "object" && typeof value !== "function");
		// text converts value to a string as the language's ToString does, reading each conversion
		// hook (Symbol.toPrimitive, toString, valueOf) once and calling the hook it read.
		const text = (value, limit) => {
			if (isPrimitive(value)) {
				return clip(`${value}`, limit);
			}
			const exotic = value[toPrimitive];
			if (exotic !== undefined && exotic !== null) {
				const primitive = apply(exotic, value, ["string"]);
				if (!isPrimitive(primitive)) {
					throw new TypeError("Cannot convert object to primitive value");
				}
				return clip(`${primitive}`, limit);
			}
			const toString = value.toString;
			if (toString === errorToString) {
				// Error.prototype.toString converts name before it reads message.
				const name = value.name;
				const head = name === undefined ? "Error" : clip(`${name}`, limit);
				const message = value.message;
				const body = message === undefined ? "" : clip(`${message}`, limit);
				return clip(head === "" ? body : body === "" ? head : head + ": " + body, limit);
			}
			if (typeof toString === "function") {
				const primitive = apply(toString, value, []);
				if (isPrimitive(primitive)) {
					return clip(`${primitive}`, limit);
				}
			}
			const valueOf = value.valueOf;
			if (typeof valueOf === "function") {
				const primitive = apply(valueOf, value, []);
				if (isPrimitive(primitive)) {
					return clip(`${primitive}`, limit);
				}
			}
			throw new TypeError("Cannot convert object to primitive value");
		};
		intrinsics.excerpt = function (value, limit) {
			return text(value, limit);
		};
	}
	return Object.freeze(intrinsics);
})
