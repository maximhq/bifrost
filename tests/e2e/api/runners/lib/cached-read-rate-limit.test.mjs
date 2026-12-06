// Unit tests for runners/cached-read-rate-limit-fixture.mjs, the upstream behind
// the "Rate limits that leave cached read tokens out" folder. The folder's cases
// compare what each rate limit charged against the usage this fixture reports,
// so the fixture must report the same cache-bearing usage on both shapes.
//
// Run directly: `node cached-read-rate-limit.test.mjs`. No network, no Bifrost,
// no credentials.
import assert from "node:assert";
import { PassThrough, Writable } from "node:stream";
import test from "node:test";

import { CACHED_READ_USAGE, handleFixtureRequest } from "../cached-read-rate-limit-fixture.mjs";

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
