// Preload for bin.test.js (node --require): replaces fetch so bin.js talks to an in-memory
// download server and never reaches the network.
// BIFROST_CLI_TEST_SCENARIO is JSON: { checksum: "match" | "match-upper" | "mismatch" | "missing" |
// "empty" | "malformed" | "unavailable" | "trailing-record" | "two-digests" | "star-name" }.
// { binary: "unavailable" } makes the binary GET answer 503 while its HEAD check succeeds.
const { createHash } = require("crypto");

// With { inspect: "<path>" }, the checksum request (made after the download and
// before the binary is moved into place) records, as JSON in <path>, what the
// install directory holds at that moment (entries: each entry's name, type and
// mode, with the entries below a directory) and the modes of ~/.bifrost and
// ~/.bifrost/bin (modes).
const fs = require("fs");
const path = require("path");

const scenario = JSON.parse(process.env.BIFROST_CLI_TEST_SCENARIO || "{}");

function describe(dir) {
	return fs.readdirSync(dir).map((name) => {
		const st = fs.lstatSync(path.join(dir, name));
		const entry = { name, dir: st.isDirectory(), file: st.isFile(), mode: st.mode & 0o7777 };
		if (st.isDirectory()) {
			entry.children = describe(path.join(dir, name));
		}
		return entry;
	});
}
const binary = "#!/bin/sh\necho BIFROST_CLI_TEST_BINARY\n";
const binaryHash = createHash("sha256").update(binary).digest("hex");

globalThis.fetch = async (url, init = {}) => {
	const target = String(url);
	if (target.endsWith(".sha256")) {
		if (scenario.inspect) {
			const top = path.join(process.env.HOME, ".bifrost");
			fs.writeFileSync(
				scenario.inspect,
				JSON.stringify({
					entries: describe(path.join(top, "bin")),
					modes: { bifrost: fs.lstatSync(top).mode & 0o7777, bin: fs.lstatSync(path.join(top, "bin")).mode & 0o7777 },
				}),
			);
		}
		switch (scenario.checksum) {
			case "match":
				return new Response(`${binaryHash}  bifrost\n`);
			case "match-upper":
				return new Response(`${binaryHash.toUpperCase()}  bifrost\n`);
			case "mismatch":
				return new Response(`${"0".repeat(64)}  bifrost\n`);
			case "empty":
				return new Response("");
			case "trailing-record":
				return new Response(`${binaryHash}  bifrost\n${"1".repeat(64)}  other\n`);
			case "two-digests":
				return new Response(`${binaryHash} ${"1".repeat(64)}\n`);
			case "star-name":
				return new Response(`${binaryHash} *bifrost\n\n`);
			case "malformed":
				return new Response("<html>not a checksum</html>");
			case "unavailable":
				return new Response("unavailable", { status: 503 });
			default:
				return new Response("not found", { status: 404 });
		}
	}
	if (/\/bifrost-cli\/[^/]+\/[^/]+\/[^/]+\/bifrost(\.exe)?$/.test(target)) {
		if (init.method === "HEAD") return new Response(null);
		return scenario.binary === "unavailable" ? new Response("unavailable", { status: 503, statusText: "Service Unavailable" }) : new Response(binary);
	}
	return new Response("not found", { status: 404 });
};
