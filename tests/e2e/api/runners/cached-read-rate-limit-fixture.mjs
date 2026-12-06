// Synthetic Anthropic Messages endpoint for the "Rate limits that leave cached read
// tokens out" folder. It stands in for the provider on loopback and answers every
// message with usage that is mostly cache reads, plus a few cache writes, so the
// cases can read how each rate limit charged one request without a paid call, a
// real key, or a warm prompt cache.
//
// Run it, then point an isolated gateway at it:
//   node tests/e2e/api/runners/cached-read-rate-limit-fixture.mjs
// See tests/e2e/api/README.md, "Rate limits that leave cached read tokens out".

import http from "node:http";
import { pathToFileURL } from "node:url";

const port = Number(process.env.CACHED_READ_RATE_LIMIT_FIXTURE_PORT || "8801");

// CACHED_READ_USAGE is the usage every answer reports: 100 uncached input tokens,
// 9000 read from the cache, 300 written to it and 20 output tokens.
export const CACHED_READ_USAGE = Object.freeze({
	input_tokens: 100,
	cache_read_input_tokens: 9000,
	cache_creation_input_tokens: 300,
	output_tokens: 20,
});

// messageResponse is a complete unary answer carrying CACHED_READ_USAGE.
function messageResponse(model) {
	return {
		id: "msg_cached_read_ok",
		type: "message",
		role: "assistant",
		model,
		content: [{ type: "text", text: "cached ok" }],
		stop_reason: "end_turn",
		stop_sequence: null,
		usage: { ...CACHED_READ_USAGE },
	};
}

// streamEvents is the same answer as a stream: the input side of the usage on
// message_start and the output tokens on the closing message_delta, as Anthropic
// sends them.
function streamEvents(model) {
	const { output_tokens: outputTokens, ...input } = CACHED_READ_USAGE;
	return [
		["message_start", {
			type: "message_start",
			message: {
				id: "msg_cached_read_ok",
				type: "message",
				role: "assistant",
				model,
				content: [],
				stop_reason: null,
				stop_sequence: null,
				usage: { ...input, output_tokens: 0 },
			},
		}],
		["content_block_start", { type: "content_block_start", index: 0, content_block: { type: "text", text: "" } }],
		["content_block_delta", { type: "content_block_delta", index: 0, delta: { type: "text_delta", text: "cached ok" } }],
		["content_block_stop", { type: "content_block_stop", index: 0 }],
		["message_delta", {
			type: "message_delta",
			delta: { stop_reason: "end_turn", stop_sequence: null },
			usage: { output_tokens: outputTokens },
		}],
		["message_stop", { type: "message_stop" }],
	];
}

// requestPath returns the target's path, or null when it does not parse, so a
// malformed target is answered 404 rather than thrown on.
function requestPath(target) {
	try {
		return new URL(target ?? "", "http://localhost").pathname;
	} catch {
		return null;
	}
}

// handleFixtureRequest answers POST /v1/messages, unary or streamed, and 404s
// anything else. Exported so the offline tests drive it without binding a port.
export async function handleFixtureRequest(req, res) {
	if (req.method !== "POST" || requestPath(req.url) !== "/v1/messages") {
		res.writeHead(404).end();
		return;
	}
	let body;
	try {
		req.setEncoding("utf8");
		let raw = "";
		for await (const chunk of req) raw += chunk;
		body = JSON.parse(raw);
	} catch {
		res.writeHead(400).end("invalid fixture request");
		return;
	}
	if (body.stream === true) {
		res.writeHead(200, { "Content-Type": "text/event-stream", "Cache-Control": "no-cache" });
		res.flushHeaders();
		for (const [event, data] of streamEvents(body.model)) {
			res.write(`event: ${event}\ndata: ${JSON.stringify(data)}\n\n`);
		}
		res.end();
		return;
	}
	res.writeHead(200, { "Content-Type": "application/json" }).end(JSON.stringify(messageResponse(body.model)));
}

// Listen only when run as the fixture; importing it (the offline tests do) must
// not bind a port.
if (process.argv[1] && pathToFileURL(process.argv[1]).href === import.meta.url) {
	const server = http.createServer(handleFixtureRequest);
	server.listen(port, "127.0.0.1", () => {
		console.log(`Cached read rate limit fixture: http://127.0.0.1:${port}`);
	});
	for (const signal of ["SIGINT", "SIGTERM"]) {
		process.on(signal, () => server.close(() => process.exit(0)));
	}
}
