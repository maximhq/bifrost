// Unit tests for runners/anthropic-auth-scheme-fixture.mjs: the verdict on how
// the fixture key arrived, and the handler's status codes.
//
// Run directly: `node anthropic-auth-scheme-fixture.test.mjs`. No network, no
// port bound, no Bifrost.

import assert from "node:assert/strict";
import { test } from "node:test";

import { FIXTURE_KEY, handleFixtureRequest, keyArrival } from "../anthropic-auth-scheme-fixture.mjs";

test("the key is recognised only when it arrives in exactly one of the two headers", () => {
	assert.equal(keyArrival({ authorization: `Bearer ${FIXTURE_KEY}` }), "authorization-bearer");
	assert.equal(keyArrival({ "x-api-key": FIXTURE_KEY }), "x-api-key");
	assert.equal(keyArrival({ authorization: `Bearer ${FIXTURE_KEY}`, "x-api-key": FIXTURE_KEY }), null);
	assert.equal(keyArrival({}), null);
	assert.equal(keyArrival({ authorization: FIXTURE_KEY }), null);
	assert.equal(keyArrival({ authorization: "Bearer another-key" }), null);
	assert.equal(keyArrival({ "x-api-key": "another-key" }), null);
});

function stubRequest(method, url, body, headers = {}) {
	return {
		method,
		url,
		headers,
		setEncoding() {},
		async *[Symbol.asyncIterator]() {
			if (body !== undefined) yield JSON.stringify(body);
		},
	};
}

function stubResponse() {
	return {
		status: null,
		body: "",
		writeHead(status) {
			this.status = status;
			return this;
		},
		end(body = "") {
			this.body = body;
		},
	};
}

test("the handler answers with the header the key arrived in", async () => {
	const message = { model: "claude-auth-scheme-fixture", messages: [] };
	for (const [headers, want] of [
		[{ authorization: `Bearer ${FIXTURE_KEY}` }, "key arrived as: authorization-bearer"],
		[{ "x-api-key": FIXTURE_KEY }, "key arrived as: x-api-key"],
	]) {
		const res = stubResponse();
		await handleFixtureRequest(stubRequest("POST", "/v1/messages", message, headers), res);
		assert.equal(res.status, 200, res.body);
		assert.equal(JSON.parse(res.body).content[0].text, want);
	}
});

test("the handler refuses a request without the key and never echoes a header value", async () => {
	const res = stubResponse();
	const headers = { authorization: "Bearer another-key", "x-api-key": "another-key" };
	await handleFixtureRequest(stubRequest("POST", "/v1/messages", { model: "m" }, headers), res);
	assert.equal(res.status, 401);
	assert.match(res.body, /authorization, x-api-key/);
	assert.doesNotMatch(res.body, /another-key/);
});

test("the handler answers other targets and methods 404, a malformed target included", async () => {
	for (const [method, target] of [["GET", "/v1/messages"], ["POST", "/v1/models"], ["POST", "//%"]]) {
		const res = stubResponse();
		await handleFixtureRequest(stubRequest(method, target), res);
		assert.equal(res.status, 404, `${method} ${target}`);
	}
});
