// Synthetic upstreams for the "Rate limits that leave cached read tokens out" folder.
// They stand in for the providers on loopback and answer every request with usage that
// is mostly cache reads, plus a few cache writes, so the cases can read how each rate
// limit charged one request without a paid call, a real key, or a warm prompt cache.
//
//   Anthropic Messages  plain HTTP on <port>: POST /v1/messages, unary or streamed.
//   Bedrock runtime     TLS on <port>+3: Converse, ConverseStream (binary AWS event
//                       stream frames), InvokeModel and InvokeModelWithResponseStream
//                       (Anthropic events in base64 "chunk" frames), with a throwaway CA the
//                       gateway is told to trust. <port>+4 is its plain-HTTP control
//                       port: GET /__connects lists the requests it answered.
//
// The Bedrock provider takes endpoint overrides and a trusted CA but not a plain-HTTP
// base URL, which is why its side is TLS and why the gateway config has to carry a CA
// minted at start. Run with --config-in and --config-out to start both upstreams and
// write the gateway config with the ports and that CA filled in:
//   node tests/e2e/api/runners/cached-read-rate-limit-fixture.mjs \
//     --config-in tests/e2e/api/provider_config/cached-read-rate-limit.config.json \
//     --config-out <app-dir>/config.json
// Without them only the Anthropic side starts. See tests/e2e/api/README.md, "Rate
// limits that leave cached read tokens out".

import fs from "node:fs";
import http from "node:http";
import { pathToFileURL } from "node:url";
import { crc32 } from "node:zlib";

import { argValue, createTlsEndpoints } from "./lib/tls-intercept-proxy.mjs";

const port = Number(process.env.CACHED_READ_RATE_LIMIT_FIXTURE_PORT || "8801");
const bedrockPort = Number(process.env.CACHED_READ_RATE_LIMIT_BEDROCK_PORT || String(port + 3));
const bedrockControlPort = Number(process.env.CACHED_READ_RATE_LIMIT_BEDROCK_CONTROL_PORT || String(port + 4));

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

// handleFixtureRequest answers POST /v1/messages, unary or streamed, serves empty
// pricing and model-parameters datasheets on GET /pricing.json and
// /model-parameters.json, and 404s anything else. A fresh gateway downloads both
// datasheets at boot; serving them here keeps the run offline. Exported so the
// offline tests drive it without binding a port.
export async function handleFixtureRequest(req, res) {
	const path = requestPath(req.url);
	if (req.method === "GET" && (path === "/pricing.json" || path === "/model-parameters.json")) {
		res.writeHead(200, { "Content-Type": "application/json" }).end("{}");
		return;
	}
	if (req.method !== "POST" || path !== "/v1/messages") {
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

// BEDROCK_CACHED_READ_USAGE is the same usage in Bedrock's Converse shape: inputTokens
// leaves the cache out, and totalTokens counts input, reads, writes and output (9420).
export const BEDROCK_CACHED_READ_USAGE = Object.freeze({
	inputTokens: CACHED_READ_USAGE.input_tokens,
	cacheReadInputTokens: CACHED_READ_USAGE.cache_read_input_tokens,
	cacheWriteInputTokens: CACHED_READ_USAGE.cache_creation_input_tokens,
	outputTokens: CACHED_READ_USAGE.output_tokens,
	totalTokens:
		CACHED_READ_USAGE.input_tokens +
		CACHED_READ_USAGE.cache_read_input_tokens +
		CACHED_READ_USAGE.cache_creation_input_tokens +
		CACHED_READ_USAGE.output_tokens,
});

// converseEvent frames one ConverseStream event as AWS sends it: a prelude with the
// total and header lengths and its CRC32, string headers naming the event, the JSON
// payload, and a CRC32 of the whole message.
export function converseEvent(type, payload) {
	const headers = Buffer.concat(
		[
			[":message-type", "event"],
			[":event-type", type],
			[":content-type", "application/json"],
		].map(([name, value]) => {
			const length = Buffer.alloc(2);
			length.writeUInt16BE(Buffer.byteLength(value));
			return Buffer.concat([Buffer.from([name.length]), Buffer.from(name), Buffer.from([7]), length, Buffer.from(value)]);
		}),
	);
	const data = Buffer.from(JSON.stringify(payload));
	const prelude = Buffer.alloc(12);
	prelude.writeUInt32BE(16 + headers.length + data.length, 0);
	prelude.writeUInt32BE(headers.length, 4);
	prelude.writeUInt32BE(crc32(prelude.subarray(0, 8)), 8);
	const message = Buffer.concat([prelude, headers, data]);
	const checksum = Buffer.alloc(4);
	checksum.writeUInt32BE(crc32(message));
	return Buffer.concat([message, checksum]);
}

// invokeStreamChunks frames an InvokeModelWithResponseStream answer for Claude as AWS
// sends it: one "chunk" event per Anthropic stream event, each carrying
// {"bytes": <base64 of the event's JSON>}. The usage arrives as Anthropic sends it, the
// input side on message_start and the output tokens on message_delta, and AWS's
// amazon-bedrock-invocationMetrics rides on message_stop repeating the same counts.
export function invokeStreamChunks(model) {
	return Buffer.concat(
		streamEvents(model).map(([, data]) => {
			const event =
				data.type === "message_stop"
					? {
							...data,
							"amazon-bedrock-invocationMetrics": {
								inputTokenCount: CACHED_READ_USAGE.input_tokens,
								outputTokenCount: CACHED_READ_USAGE.output_tokens,
								invocationLatency: 1,
								firstByteLatency: 1,
								cacheReadInputTokenCount: CACHED_READ_USAGE.cache_read_input_tokens,
								cacheWriteInputTokenCount: CACHED_READ_USAGE.cache_creation_input_tokens,
							},
						}
					: data;
			return converseEvent("chunk", { bytes: Buffer.from(JSON.stringify(event)).toString("base64") });
		}),
	);
}

// bedrockResponse answers one Bedrock runtime request by its path: Converse and
// ConverseStream with BEDROCK_CACHED_READ_USAGE, InvokeModel with an Anthropic Messages
// body carrying CACHED_READ_USAGE (the shape InvokeModel returns for Claude),
// InvokeModelWithResponseStream with that answer's stream events as chunk frames, and
// 404 for anything else. The Converse stream sends the usage once, on its closing
// metadata event.
export function bedrockResponse(url) {
	const path = requestPath(url);
	const model = /^\/model\/([^/]+)\//.exec(path ?? "")?.[1];
	if (!model) {
		return { status: 404, body: JSON.stringify({ message: "fixture does not serve " + url }) };
	}
	if (path.endsWith("/converse")) {
		return {
			status: 200,
			headers: { "Content-Type": "application/json" },
			body: JSON.stringify({
				output: { message: { role: "assistant", content: [{ text: "cached ok" }] } },
				stopReason: "end_turn",
				usage: { ...BEDROCK_CACHED_READ_USAGE },
				metrics: { latencyMs: 1 },
			}),
		};
	}
	if (path.endsWith("/converse-stream")) {
		return {
			status: 200,
			headers: { "Content-Type": "application/vnd.amazon.eventstream" },
			body: Buffer.concat([
				converseEvent("messageStart", { role: "assistant" }),
				converseEvent("contentBlockDelta", { delta: { text: "cached ok" }, contentBlockIndex: 0 }),
				converseEvent("contentBlockStop", { contentBlockIndex: 0 }),
				converseEvent("messageStop", { stopReason: "end_turn" }),
				converseEvent("metadata", { usage: { ...BEDROCK_CACHED_READ_USAGE }, metrics: { latencyMs: 1 } }),
			]),
		};
	}
	if (path.endsWith("/invoke-with-response-stream")) {
		return { status: 200, headers: { "Content-Type": "application/vnd.amazon.eventstream" }, body: invokeStreamChunks(decodeURIComponent(model)) };
	}
	if (path.endsWith("/invoke")) {
		return { status: 200, headers: { "Content-Type": "application/json" }, body: JSON.stringify(messageResponse(decodeURIComponent(model))) };
	}
	return { status: 404, body: JSON.stringify({ message: "fixture does not serve " + url }) };
}

// gatewayConfig fills the gateway config template for this run: the Anthropic base URL
// and the pricing and model-parameters datasheets on the fixture's port, and every
// Bedrock service endpoint on the fixture's TLS port with the CA that signed it, so
// neither boot nor any request leaves the machine.
export function gatewayConfig(template, { anthropicPort, bedrockTlsPort, caPem }) {
	const config = JSON.parse(JSON.stringify(template));
	config.providers.anthropic.network_config.base_url = `http://127.0.0.1:${anthropicPort}`;
	config.framework = {
		...config.framework,
		pricing: {
			...config.framework?.pricing,
			pricing_url: `http://127.0.0.1:${anthropicPort}/pricing.json`,
			model_parameters_url: `http://127.0.0.1:${anthropicPort}/model-parameters.json`,
		},
	};
	const bedrock = config.providers.bedrock;
	const host = `localhost:${bedrockTlsPort}`;
	for (const key of bedrock.keys) {
		key.bedrock_key_config.endpoints = { runtime: host, control_plane: host, mantle: host, agent_runtime: host, s3: `bucket.${host}` };
	}
	bedrock.network_config.ca_cert_pem = caPem;
	return config;
}

// Listen only when run as the fixture; importing it (the offline tests do) must
// not bind a port or mint a CA.
if (process.argv[1] && pathToFileURL(process.argv[1]).href === import.meta.url) {
	const args = process.argv.slice(2);
	const configIn = argValue(args, "--config-in", "");
	const configOut = argValue(args, "--config-out", "");
	if (Boolean(configIn) !== Boolean(configOut)) {
		console.error("usage: node cached-read-rate-limit-fixture.mjs [--config-in <template> --config-out <path>]");
		process.exit(2);
	}
	const servers = [];
	const server = http.createServer(handleFixtureRequest);
	servers.push(server);
	server.listen(port, "127.0.0.1", () => {
		console.log(`Cached read rate limit fixture (Anthropic): http://127.0.0.1:${port}`);
	});
	if (configOut) {
		const endpoints = createTlsEndpoints({ respond: (req) => bedrockResponse(req.url) });
		let ready = 0;
		const up = () => {
			if (++ready < 2) return;
			const template = JSON.parse(fs.readFileSync(configIn, "utf8"));
			const config = gatewayConfig(template, { anthropicPort: port, bedrockTlsPort: bedrockPort, caPem: endpoints.caPem });
			// Written last and renamed into place, so a caller that waits for the file finds it complete.
			fs.writeFileSync(configOut + ".tmp", JSON.stringify(config, null, 2));
			fs.renameSync(configOut + ".tmp", configOut);
			console.log(`Cached read rate limit fixture (Bedrock): https://localhost:${bedrockPort}, control http://127.0.0.1:${bedrockControlPort}; config written to ${configOut}`);
		};
		endpoints.listenEndpoint(bedrockPort, up);
		endpoints.listenControl(bedrockControlPort, up);
	}
	for (const signal of ["SIGINT", "SIGTERM"]) {
		process.on(signal, () => process.exit(0));
	}
}
