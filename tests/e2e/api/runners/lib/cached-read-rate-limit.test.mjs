// Unit tests for runners/cached-read-rate-limit-fixture.mjs, the upstream behind
// the "Rate limits that leave cached read tokens out" folder. The folder's cases
// compare what each rate limit charged against the usage this fixture reports,
// so the fixture must report the same cache-bearing usage on every shape:
// Anthropic unary and streamed, and Bedrock Converse, ConverseStream, InvokeModel and
// InvokeModelWithResponseStream.
//
// Run directly: `node cached-read-rate-limit.test.mjs`. No network, no Bifrost,
// no credentials.
import assert from "node:assert";
import fs from "node:fs";
import { PassThrough, Writable } from "node:stream";
import test from "node:test";
import { crc32 } from "node:zlib";

import {
	BEDROCK_CACHED_READ_USAGE,
	CACHED_READ_USAGE,
	bedrockResponse,
	gatewayConfig,
	handleFixtureRequest,
} from "../cached-read-rate-limit-fixture.mjs";

// drive sends one request through the fixture handler and returns the status and body it wrote.
async function drive(method, url, body) {
	const req = new PassThrough();
	req.method = method;
	req.url = url;
	req.end(body === undefined ? "" : JSON.stringify(body));
	let status = 0;
	let out = "";
	const res = new Writable({
		write(chunk, _enc, done) {
			out += chunk;
			done();
		},
	});
	res.writeHead = (code) => {
		status = code;
		return res;
	};
	res.flushHeaders = () => {};
	const finished = new Promise((resolve) => res.on("finish", resolve));
	await handleFixtureRequest(req, res);
	await finished;
	return { status, out };
}

test("a unary message reports reads, writes, input and output tokens", async () => {
	const { status, out } = await drive("POST", "/v1/messages", { model: "claude-sonnet-5", max_tokens: 16, messages: [] });
	assert.equal(status, 200);
	assert.deepEqual(JSON.parse(out).usage, { ...CACHED_READ_USAGE });
});

test("a streamed message reports the same usage across message_start and message_delta", async () => {
	const { status, out } = await drive("POST", "/v1/messages", { model: "claude-sonnet-5", max_tokens: 16, stream: true, messages: [] });
	assert.equal(status, 200);
	const events = out
		.split("\n")
		.filter((line) => line.startsWith("data: "))
		.map((line) => JSON.parse(line.slice(6)));
	const start = events.find((e) => e.type === "message_start").message.usage;
	const delta = events.find((e) => e.type === "message_delta").usage;
	assert.equal(start.cache_read_input_tokens, CACHED_READ_USAGE.cache_read_input_tokens);
	assert.equal(start.cache_creation_input_tokens, CACHED_READ_USAGE.cache_creation_input_tokens);
	assert.equal(start.input_tokens, CACHED_READ_USAGE.input_tokens);
	assert.equal(delta.output_tokens, CACHED_READ_USAGE.output_tokens);
});

test("other paths and malformed targets are answered 404", async () => {
	for (const url of ["/v1/complete", "//%", "/v1/messages/count_tokens"]) {
		const { status } = await drive("POST", url, {});
		assert.equal(status, 404, url);
	}
	assert.equal((await drive("GET", "/v1/messages")).status, 404);
});

test("the pricing and model-parameters datasheets a fresh gateway downloads at boot are served empty", async () => {
	for (const url of ["/pricing.json", "/model-parameters.json"]) {
		const { status, out } = await drive("GET", url);
		assert.equal(status, 200, url);
		assert.deepEqual(JSON.parse(out), {}, url);
	}
});

// eventPayloads splits a ConverseStream body into its frames, checks each frame's total length
// and both CRC32s, and returns every event's type with its JSON payload.
function eventPayloads(body) {
	const events = [];
	let offset = 0;
	while (offset < body.length) {
		const total = body.readUInt32BE(offset);
		const headersLength = body.readUInt32BE(offset + 4);
		assert.equal(body.readUInt32BE(offset + 8), crc32(body.subarray(offset, offset + 8)), "prelude CRC");
		assert.equal(body.readUInt32BE(offset + total - 4), crc32(body.subarray(offset, offset + total - 4)), "message CRC");
		const headers = body.subarray(offset + 12, offset + 12 + headersLength).toString("latin1");
		const type = /:event-type\x07\x00.(\w+)/s.exec(headers)?.[1];
		const payload = JSON.parse(body.subarray(offset + 12 + headersLength, offset + total - 4).toString("utf8"));
		events.push({ type, payload });
		offset += total;
	}
	return events;
}

test("Bedrock usage is the same request in Converse's shape, with the reads inside the total", () => {
	assert.equal(BEDROCK_CACHED_READ_USAGE.cacheReadInputTokens, CACHED_READ_USAGE.cache_read_input_tokens);
	assert.equal(BEDROCK_CACHED_READ_USAGE.totalTokens, 9420);
});

test("Converse answers with the Bedrock usage", () => {
	const r = bedrockResponse("/model/anthropic.claude-sonnet-4-5/converse");
	assert.equal(r.status, 200);
	assert.deepEqual(JSON.parse(r.body).usage, { ...BEDROCK_CACHED_READ_USAGE });
});

test("ConverseStream sends valid frames and the usage once, on the closing metadata event", () => {
	const r = bedrockResponse("/model/anthropic.claude-sonnet-4-5/converse-stream");
	assert.equal(r.status, 200);
	assert.equal(r.headers["Content-Type"], "application/vnd.amazon.eventstream");
	const events = eventPayloads(r.body);
	assert.deepEqual(events.map((e) => e.type), ["messageStart", "contentBlockDelta", "contentBlockStop", "messageStop", "metadata"]);
	const withUsage = events.filter((e) => e.payload.usage);
	assert.equal(withUsage.length, 1);
	assert.deepEqual(withUsage[0].payload.usage, { ...BEDROCK_CACHED_READ_USAGE });
});

test("InvokeModel answers with an Anthropic Messages body carrying the Anthropic usage", () => {
	const r = bedrockResponse("/model/anthropic.claude-sonnet-4-5/invoke");
	assert.equal(r.status, 200);
	const body = JSON.parse(r.body);
	assert.equal(body.type, "message");
	assert.equal(body.model, "anthropic.claude-sonnet-4-5");
	assert.deepEqual(body.usage, { ...CACHED_READ_USAGE });
});

test("InvokeModelWithResponseStream sends the Anthropic events as base64 chunk frames, with the usage once", () => {
	const r = bedrockResponse("/model/anthropic.claude-sonnet-4-5/invoke-with-response-stream");
	assert.equal(r.status, 200);
	assert.equal(r.headers["Content-Type"], "application/vnd.amazon.eventstream");
	const frames = eventPayloads(r.body);
	assert.ok(frames.every((f) => f.type === "chunk"), JSON.stringify(frames.map((f) => f.type)));
	const events = frames.map((f) => JSON.parse(Buffer.from(f.payload.bytes, "base64").toString("utf8")));
	assert.deepEqual(events.map((e) => e.type), ["message_start", "content_block_start", "content_block_delta", "content_block_stop", "message_delta", "message_stop"]);
	const start = events[0].message.usage;
	assert.equal(start.input_tokens, CACHED_READ_USAGE.input_tokens);
	assert.equal(start.cache_read_input_tokens, CACHED_READ_USAGE.cache_read_input_tokens);
	assert.equal(start.cache_creation_input_tokens, CACHED_READ_USAGE.cache_creation_input_tokens);
	assert.equal(events[4].usage.output_tokens, CACHED_READ_USAGE.output_tokens);
	assert.equal(events.filter((e) => e.message?.usage).length, 1, "input usage on message_start only");
	assert.equal(events[5]["amazon-bedrock-invocationMetrics"].cacheReadInputTokenCount, CACHED_READ_USAGE.cache_read_input_tokens);
});

test("other Bedrock paths are answered 404", () => {
	for (const url of ["/model/x/invoke-async", "/foundation-models", "/model//converse", "//%"]) {
		assert.equal(bedrockResponse(url).status, 404, url);
	}
});

test("the gateway config points every Bedrock service at the fixture and trusts its CA", () => {
	const template = JSON.parse(fs.readFileSync(new URL("../../provider_config/cached-read-rate-limit.config.json", import.meta.url), "utf8"));
	const config = gatewayConfig(template, { anthropicPort: 9901, bedrockTlsPort: 9904, caPem: "PEM" });
	assert.equal(config.providers.anthropic.network_config.base_url, "http://127.0.0.1:9901");
	assert.equal(config.providers.bedrock.network_config.ca_cert_pem, "PEM");
	assert.equal(config.framework.pricing.pricing_url, "http://127.0.0.1:9901/pricing.json");
	assert.equal(config.framework.pricing.model_parameters_url, "http://127.0.0.1:9901/model-parameters.json");
	assert.equal(config.framework.pricing.mcp_library_sync_interval, 0);
	for (const key of config.providers.bedrock.keys) {
		assert.deepEqual(key.bedrock_key_config.endpoints, {
			runtime: "localhost:9904", control_plane: "localhost:9904", mantle: "localhost:9904", agent_runtime: "localhost:9904", s3: "bucket.localhost:9904",
		});
	}
	assert.equal(template.providers.bedrock.network_config.ca_cert_pem, "", "the template is left as it was");
});
