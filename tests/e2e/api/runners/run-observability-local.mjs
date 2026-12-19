#!/usr/bin/env node

import http from "node:http";
import zlib from "node:zlib";

const baseURL = (process.env.BIFROST_E2E_BASE_URL || process.env.BIFROST_BASE_URL || "http://localhost:8080").replace(/\/+$/, "");
const adminAuthHeader = process.env.BIFROST_E2E_AUTH_HEADER || "";
// OSS setup lock: while dashboard auth is not active, /api needs the setup token.
const setupToken = (process.env.BIFROST_E2E_SETUP_TOKEN || process.env.BIFROST_SETUP_TOKEN || "bifrost-e2e-setup-token").trim();
const providerName = `otel-e2e-${process.pid}-${Date.now()}`;
const modelName = "hello-world";
const requestedModel = `${providerName}/${modelName}`;
const requestID = `otel-e2e-request-${process.pid}-${Date.now()}`;
const requestIDValue = Buffer.concat([Buffer.from([0x0a, Buffer.byteLength(requestID)]), Buffer.from(requestID)]);
const errorRequestID = `otel-e2e-error-${process.pid}-${Date.now()}`;
const streamErrorRequestID = `otel-e2e-stream-error-${process.pid}-${Date.now()}`;
const responsesRefusalRequestID = `otel-e2e-responses-refusal-${process.pid}-${Date.now()}`;
const unparseableRequestID = `otel-e2e-unparseable-${process.pid}-${Date.now()}`;
const sseErrorRequestID = `otel-e2e-sse-error-${process.pid}-${Date.now()}`;

// Responses API stop_reason returned by the mock. Refusals are the case the
// OTEL check pins: before the fix the Responses path never copied stop_reason
// onto the span, so gen_ai.response.finish_reason(s) stayed null for every
// /v1/responses call and a refusal was invisible to OTEL consumers.
const RESPONSES_STOP_REASON = "refusal";

// Message marker that makes the mock provider return a 404 error body.
const ERROR_TRIGGER = "trigger-error";

// Marker that makes the mock answer 200 with a body that is not JSON at all. Bifrost
// raises that failure itself, so the error carries no upstream status: it used to be
// counted as status_code="unknown" while the caller received a 500.
const UNPARSEABLE_TRIGGER = "trigger-unparseable";

// Marker that makes the mock open a stream, send a startup chunk, and only then fail.
// The transport status is already 200 and committed, so the error can only ride an SSE
// event — the shape that carried no status at all and so was never retried.
const SSE_ERROR_TRIGGER = "trigger-sse-error";

// Makes the mock upstream stall so the client can disconnect mid-flight. A caller that
// leaves hands the request to its worker, which still writes cost and model onto the
// span; the trace must not be exported until that finishes.
const SLOW_TRIGGER = "trigger-slow-upstream";

const state = {
	otelTraceRequests: [],
	otelMetricRequests: [],
	mockRequests: [],
};

function listen(server, host = "127.0.0.1") {
	return new Promise((resolve, reject) => {
		server.once("error", reject);
		server.listen(0, host, () => {
			server.off("error", reject);
			resolve(server.address().port);
		});
	});
}

function close(server) {
	return new Promise((resolve) => server.close(() => resolve()));
}

function readBody(req) {
	return new Promise((resolve, reject) => {
		const chunks = [];
		req.on("data", (chunk) => chunks.push(chunk));
		req.on("end", () => resolve(Buffer.concat(chunks)));
		req.on("error", reject);
	});
}

function createOtelReceiver() {
	return http.createServer(async (req, res) => {
		const body = await readBody(req);
		if (req.method === "POST" && req.url === "/v1/traces") {
			state.otelTraceRequests.push({
				headers: req.headers,
				bytes: body.length,
				body,
			});
			res.writeHead(200, { "content-type": "application/x-protobuf" });
			if (body.includes(requestIDValue)) {
				// ExportTraceServiceResponse.partial_success.rejected_spans = 1.
				res.end(Buffer.from([0x0a, 0x02, 0x08, 0x01]));
			} else {
				res.end("");
			}
			return;
		}
		if (req.method === "POST" && req.url === "/v1/metrics") {
			state.otelMetricRequests.push({
				headers: req.headers,
				bytes: body.length,
				body,
			});
			res.writeHead(200, { "content-type": "application/x-protobuf" });
			res.end("");
			return;
		}
		res.writeHead(404);
		res.end("not found");
	});
}

// createOpenAIMock serves an OpenAI-compatible upstream on a local port. It
// answers /v1/chat/completions with a fixed "hello world" completion (or a
// provider-style 404 when the ERROR_TRIGGER marker is present) and
// /v1/responses with a completed response whose stop_reason is a refusal.
function createOpenAIMock() {
	return http.createServer(async (req, res) => {
		const body = await readBody(req);
		if (req.method === "POST" && req.url === "/v1/chat/completions") {
			state.mockRequests.push({
				headers: req.headers,
				body: body.toString("utf8"),
			});
			// Stall, then answer normally: the client aborts during the stall.
			if (body.toString("utf8").includes(SLOW_TRIGGER)) {
				await new Promise((resolve) => setTimeout(resolve, 1500));
			}
			// A 200 whose body is not JSON: Bifrost raises the parse failure itself, so
			// the error has no upstream status to carry.
			if (body.toString("utf8").includes(UNPARSEABLE_TRIGGER)) {
				res.writeHead(200, { "content-type": "application/json" });
				res.end("this is not json");
				return;
			}
			// A committed 200 stream that sends a startup chunk and only then fails. The
			// error must ride an SSE event, so it arrives with no status of its own.
			if (body.toString("utf8").includes(SSE_ERROR_TRIGGER)) {
				res.writeHead(200, {
					"content-type": "text/event-stream",
					"cache-control": "no-cache",
					connection: "keep-alive",
				});
				const now = Math.floor(Date.now() / 1000);
				res.write(
					`data: ${JSON.stringify({
						id: `chatcmpl-${now}`,
						object: "chat.completion.chunk",
						created: now,
						model: modelName,
						choices: [{ index: 0, delta: { role: "assistant", content: "Hel" }, finish_reason: null }],
					})}\n\n`,
				);
				res.write(
					`data: ${JSON.stringify({
						error: {
							message: "Our servers are currently overloaded. Please try again later.",
							type: "server_error",
						},
					})}\n\n`,
				);
				res.end();
				return;
			}
			// Error scenarios: the trigger marker gets a provider-style 404, streaming
			// or not — this is the pre-first-chunk failure path.
			if (body.toString("utf8").includes(ERROR_TRIGGER)) {
				res.writeHead(404, { "content-type": "application/json" });
				res.end(
					JSON.stringify({
						error: {
							message: "The model does not exist",
							type: "invalid_request_error",
							code: "model_not_found",
						},
					}),
				);
				return;
			}
			const now = Math.floor(Date.now() / 1000);
			res.writeHead(200, { "content-type": "application/json" });
			res.end(
				JSON.stringify({
					id: `chatcmpl-${now}`,
					object: "chat.completion",
					created: now,
					model: modelName,
					choices: [
						{
							index: 0,
							message: {
								role: "assistant",
								content: "hello world",
							},
							finish_reason: "stop",
						},
					],
					usage: {
						// Base counts sit above the cache detail below so no normalization
						// treats a detail as an overflow. The cache detail is the point: it
						// drives the OTEL exporter's read of the span cache attributes end to
						// end, so a dead read (the exporter reading a key the framework no
						// longer emits) shows up as a missing metric instead of passing
						// silently. cached_tokens maps to cache_read and OpenAI's
						// cache_write_tokens alias maps to cache_creation (see
						// ChatPromptTokensDetails.UnmarshalJSON). Distinct values so a mis-wired
						// read surfaces as the wrong number, not just a zero.
						prompt_tokens: 30,
						completion_tokens: 10,
						total_tokens: 40,
						prompt_tokens_details: { cached_tokens: 5, cache_write_tokens: 7 },
					},
				}),
			);
			return;
		}
		if (req.method === "POST" && req.url === "/v1/responses") {
			state.mockRequests.push({
				headers: req.headers,
				body: body.toString("utf8"),
			});
			const now = Math.floor(Date.now() / 1000);
			res.writeHead(200, { "content-type": "application/json" });
			// The literal stop reason must appear nowhere else in this body: with
			// disable_content_logging on, the only way it can reach the OTEL export
			// is through the span's finish_reason attribute, so the assertion below
			// cannot pass on echoed message content.
			res.end(
				JSON.stringify({
					id: `resp_${now}`,
					object: "response",
					created_at: now,
					status: "completed",
					model: modelName,
					stop_reason: RESPONSES_STOP_REASON,
					output: [
						{
							type: "message",
							id: `msg_${now}`,
							status: "completed",
							role: "assistant",
							content: [{ type: "output_text", text: "I can't help with that.", annotations: [] }],
						},
					],
					usage: {
						input_tokens: 12,
						output_tokens: 6,
						total_tokens: 18,
					},
				}),
			);
			return;
		}
		res.writeHead(404);
		res.end("not found");
	});
}

async function request(method, path, body, headers = {}) {
	const requestHeaders = adminAuthHeader ? { Authorization: adminAuthHeader, ...headers } : { ...headers };
	if (setupToken) {
		requestHeaders["X-Bifrost-Setup-Token"] = setupToken;
	}
	if (body !== undefined && requestHeaders["content-type"] === undefined && requestHeaders["Content-Type"] === undefined) {
		requestHeaders["content-type"] = "application/json";
	}
	const res = await fetch(`${baseURL}${path}`, {
		method,
		headers: Object.keys(requestHeaders).length === 0 ? undefined : requestHeaders,
		body: body === undefined ? undefined : JSON.stringify(body),
	});
	const text = await res.text();
	let json = null;
	if (text) {
		try {
			json = JSON.parse(text);
		} catch {
			json = null;
		}
	}
	return { ok: res.ok, status: res.status, text, json };
}

async function mustRequest(method, path, body, headers = {}) {
	const res = await request(method, path, body, headers);
	if (!res.ok) {
		throw new Error(`${method} ${path} failed with ${res.status}: ${res.text}`);
	}
	return res;
}

async function getPlugin(name) {
	const res = await request("GET", `/api/plugins/${encodeURIComponent(name)}`);
	if (res.status === 404) {
		return null;
	}
	if (!res.ok) {
		throw new Error(`GET /api/plugins/${name} failed with ${res.status}: ${res.text}`);
	}
	return res.json?.plugin ?? res.json ?? null;
}

function pluginUpdatePayload(plugin) {
	return {
		enabled: Boolean(plugin.enabled),
		path: plugin.path ?? null,
		config: plugin.config ?? {},
		placement: plugin.placement ?? undefined,
		order: plugin.order ?? undefined,
	};
}

async function enableBuiltinPlugin(name, config) {
	await mustRequest("PUT", `/api/plugins/${encodeURIComponent(name)}`, {
		enabled: true,
		path: null,
		config,
	});
}

// addLocalProvider registers an ephemeral keyless custom provider (OpenAI base
// type) that points at the mock upstream, allowing chat, chat streaming and
// Responses API requests.
async function addLocalProvider(mockPort) {
	await mustRequest("POST", "/api/providers", {
		provider: providerName,
		custom_provider_config: {
			base_provider_type: "openai",
			is_key_less: true,
			allowed_requests: {
				chat_completion: true,
				chat_completion_stream: true,
				responses: true,
			},
		},
		network_config: {
			base_url: `http://127.0.0.1:${mockPort}`,
			allow_private_network: true,
			default_request_timeout_in_seconds: 10,
			max_retries: 0,
			retry_backoff_initial: 500,
			retry_backoff_max: 5000,
		},
		concurrency_and_buffer_size: {
			concurrency: 10,
			buffer_size: 100,
		},
		keys: [],
	});
}

// chatHelloWorld fires the happy-path chat completion whose span, metrics and
// log entry the rest of the check reconciles against each other.
async function chatHelloWorld() {
	const res = await mustRequest(
		"POST",
		"/v1/chat/completions",
		{
			model: requestedModel,
			messages: [{ role: "user", content: "hello world" }],
		},
		{
			"x-request-id": requestID,
		},
	);
	const content = res.json?.choices?.[0]?.message?.content;
	if (content !== "hello world") {
		throw new Error(`unexpected chat response content: ${JSON.stringify(content)}`);
	}
}

// responsesRefusal fires a /v1/responses call the mock answers with
// stop_reason: "refusal" so the OTEL export can be checked for the finish
// reason attributes on the Responses path.
async function responsesRefusal() {
	const res = await mustRequest(
		"POST",
		"/v1/responses",
		{
			model: requestedModel,
			input: "hello world",
		},
		{
			"x-request-id": responsesRefusalRequestID,
		},
	);
	const text = res.json?.output?.[0]?.content?.[0]?.text;
	if (text !== "I can't help with that.") {
		throw new Error(`unexpected responses output text: ${JSON.stringify(text)}`);
	}
	if (res.json?.stop_reason !== RESPONSES_STOP_REASON) {
		throw new Error(`responses stop_reason = ${JSON.stringify(res.json?.stop_reason)}, want ${JSON.stringify(RESPONSES_STOP_REASON)}`);
	}
}

// chatError fires a request the mock fails with a 404 error body; stream: true
// exercises the pre-first-chunk stream failure path.
async function chatError(id, stream) {
	const res = await request(
		"POST",
		"/v1/chat/completions",
		{
			model: requestedModel,
			messages: [{ role: "user", content: ERROR_TRIGGER }],
			...(stream ? { stream: true } : {}),
		},
		{
			"x-request-id": id,
		},
	);
	if (res.ok) {
		throw new Error(`error request (stream=${stream}) unexpectedly succeeded: ${res.text}`);
	}
	if (res.status !== 404) {
		throw new Error(`error request (stream=${stream}) status=${res.status}, want 404: ${res.text}`);
	}
}

// chatUnparseable drives the failure Bifrost raises itself. The caller gets a 500, so
// the error metric must say 500 — it used to say "unknown", which is what hid these
// failures from every 5xx dashboard.
async function chatUnparseable(id) {
	const res = await request(
		"POST",
		"/v1/chat/completions",
		{ model: requestedModel, messages: [{ role: "user", content: UNPARSEABLE_TRIGGER }] },
		{ "x-request-id": id },
	);
	if (res.ok) {
		throw new Error(`unparseable-body request unexpectedly succeeded: ${res.text}`);
	}
	if (res.status !== 500) {
		throw new Error(`unparseable-body request status=${res.status}, want 500: ${res.text}`);
	}
}

// chatSSEError drives a stream that fails after its first chunk. The HTTP status is
// already 200 and committed, so the failure is only visible in the SSE body and in
// telemetry.
async function chatSSEError(id) {
	const res = await request(
		"POST",
		"/v1/chat/completions",
		{ model: requestedModel, messages: [{ role: "user", content: SSE_ERROR_TRIGGER }], stream: true },
		{ "x-request-id": id },
	);
	if (res.status !== 200) {
		throw new Error(`sse-error request status=${res.status}, want 200 (stream was committed): ${res.text}`);
	}
	if (!res.text.includes("overloaded")) {
		throw new Error(`sse-error request did not surface the provider error: ${res.text}`);
	}
}

async function poll(name, timeoutMs, fn) {
	const started = Date.now();
	let lastError;
	while (Date.now() - started < timeoutMs) {
		try {
			const result = await fn();
			if (result) {
				return result;
			}
		} catch (err) {
			lastError = err;
		}
		await new Promise((resolve) => setTimeout(resolve, 500));
	}
	if (lastError) {
		throw new Error(`${name} timed out: ${lastError.message}`);
	}
	throw new Error(`${name} timed out`);
}

async function assertOtelReceived() {
	const entry = await poll("OTEL trace receiver", 20000, () => state.otelTraceRequests.find((item) => item.bytes > 0));
	assertBufferContainsAll("OTEL trace export", entry.body, [
		"bifrost-e2e",
		providerName,
		modelName,
		requestID,
		"gen_ai.provider.name",
		"gen_ai.request.model",
		"bifrost.request.id",
		"gen_ai.usage.input_tokens",
		"gen_ai.usage.output_tokens",
		"gen_ai.usage.total_tokens",
		"gen_ai.usage.cache_read.input_tokens",
		"gen_ai.usage.cache_creation.input_tokens",
		"gen_ai.response.model",
		"gen_ai.response.finish_reasons",
		"stop",
		// Stable OTel HTTP semconv on the root span (#7438). http.route is the matched
		// route template, not the raw path.
		"http.request.method",
		"http.route",
		"http.response.status_code",
		"url.path",
		"url.scheme",
		"user_agent.original",
	]);
	// The plugin runs with disable_content_logging: true, so the input/output message content
	// ("hello world") must NOT reach the collector. This asserts the privacy guarantee holds
	// end-to-end (the mock upstream's chat text is "hello world" with a space; the model name
	// "hello-world" is hyphenated, so this cannot false-negative on the model bytes).
	assertBufferContainsNone("OTEL trace export", entry.body, ["hello world"]);
}

function readProtoVarint(buf, offset) {
	let result = 0n;
	let shift = 0n;
	let pos = offset;
	while (pos < buf.length) {
		const byte = buf[pos++];
		result |= BigInt(byte & 0x7f) << shift;
		if ((byte & 0x80) === 0) {
			return { value: result, next: pos };
		}
		shift += 7n;
		if (shift > 70n) {
			throw new Error("protobuf varint overflow");
		}
	}
	throw new Error("truncated protobuf varint");
}

function forEachProtoField(buf, fn) {
	let pos = 0;
	while (pos < buf.length) {
		const { value: tag, next } = readProtoVarint(buf, pos);
		pos = next;
		const fieldNumber = Number(tag >> 3n);
		const wireType = Number(tag & 7n);
		if (wireType === 0) {
			const { value, next: after } = readProtoVarint(buf, pos);
			pos = after;
			fn(fieldNumber, wireType, value);
		} else if (wireType === 1) {
			if (pos + 8 > buf.length) throw new Error("truncated fixed64");
			fn(fieldNumber, wireType, buf.subarray(pos, pos + 8));
			pos += 8;
		} else if (wireType === 2) {
			const { value: lenBig, next: afterLen } = readProtoVarint(buf, pos);
			const len = Number(lenBig);
			if (afterLen + len > buf.length) throw new Error("truncated bytes field");
			fn(fieldNumber, wireType, buf.subarray(afterLen, afterLen + len));
			pos = afterLen + len;
		} else if (wireType === 5) {
			if (pos + 4 > buf.length) throw new Error("truncated fixed32");
			fn(fieldNumber, wireType, buf.subarray(pos, pos + 4));
			pos += 4;
		} else {
			throw new Error(`unsupported protobuf wire type ${wireType}`);
		}
	}
}

function decodeOtelKeyValue(buf) {
	let key = "";
	let value;
	forEachProtoField(buf, (field, wireType, data) => {
		if (field === 1 && wireType === 2) {
			key = data.toString("utf8");
		} else if (field === 2 && wireType === 2) {
			forEachProtoField(data, (vField, vWire, vData) => {
				if (vField === 1 && vWire === 2) value = vData.toString("utf8");
				else if (vField === 2 && vWire === 0) value = vData !== 0n;
				else if (vField === 3 && vWire === 0) value = BigInt.asIntN(64, vData);
			});
		}
	});
	return { key, value };
}

function decodeOtelNumberDataPoint(buf) {
	let asInt = null;
	const attributes = new Map();
	forEachProtoField(buf, (field, wireType, data) => {
		if (field === 6 && wireType === 1) {
			asInt = data.readBigInt64LE(0);
		} else if (field === 7 && wireType === 2) {
			const kv = decodeOtelKeyValue(data);
			attributes.set(kv.key, kv.value);
		}
	});
	return { asInt, attributes };
}

function decodeOtelSumMetrics(body) {
	const metrics = new Map();
	forEachProtoField(body, (rmField, rmWire, rmBuf) => {
		if (rmField !== 1 || rmWire !== 2) return;
		forEachProtoField(rmBuf, (smField, smWire, smBuf) => {
			if (smField !== 2 || smWire !== 2) return;
			forEachProtoField(smBuf, (mField, mWire, mBuf) => {
				if (mField !== 2 || mWire !== 2) return;
				let name = "";
				const points = [];
				forEachProtoField(mBuf, (field, wireType, data) => {
					if (field === 1 && wireType === 2) {
						name = data.toString("utf8");
					} else if (field === 7 && wireType === 2) {
						forEachProtoField(data, (sField, sWire, sData) => {
							if (sField === 1 && sWire === 2) {
								points.push(decodeOtelNumberDataPoint(sData));
							}
						});
					}
				});
				if (name && points.length > 0) {
					const existing = metrics.get(name) || [];
					existing.push(...points);
					metrics.set(name, existing);
				}
			});
		});
	});
	return metrics;
}

function hasOtelCounterPoint(metrics, metricName, expectedValue, expectedProfileIndex) {
	const points = metrics.get(metricName);
	if (!points || points.length === 0) return false;
	return points.some(
		(point) =>
			point.asInt === expectedValue &&
			point.attributes.get("otel_profile_index") === expectedProfileIndex &&
			typeof point.attributes.get("bifrost_instance_id") === "string" &&
			point.attributes.get("bifrost_instance_id").length > 0,
	);
}

async function assertOtelMetricsReceived() {
	const entry = await poll("OTEL metrics receiver", 30000, () => state.otelMetricRequests.find((item) => item.bytes > 0));
	assertBufferContainsAll("OTEL metrics export", entry.body, [
		"bifrost-e2e",
		"bifrost_upstream_requests_total",
		"bifrost_success_requests_total",
		"bifrost_input_tokens_total",
		"bifrost_output_tokens_total",
		"bifrost_cache_read_input_tokens_total",
		"bifrost_cache_write_input_tokens_total",
		"bifrost_upstream_latency_seconds",
		"bifrost_request_retries",
		"provider",
		providerName,
		"model",
		"method",
		"chat_completion",
	]);
	// AnyValue.string_value is field 1 (tag 0x0A): match the length-prefixed value so
	// "hello-world" cannot pass as a suffix of "<provider>/hello-world".
	const exactModel = Buffer.concat([Buffer.from([0x0a, Buffer.byteLength(modelName)]), Buffer.from(modelName)]);
	if (!entry.body.includes(exactModel)) {
		throw new Error(`OTEL metrics export has no model attribute equal to ${JSON.stringify(modelName)}`);
	}
	if (entry.body.includes(Buffer.from(requestedModel))) {
		throw new Error(`OTEL metrics export carries the provider-prefixed model ${JSON.stringify(requestedModel)}`);
	}
}

// abortMidFlight sends a request against the stalling upstream and drops the client
// connection while it is still in flight, reproducing a 499.
async function abortMidFlight(id) {
	const controller = new AbortController();
	const pending = fetch(`${baseURL}/v1/chat/completions`, {
		method: "POST",
		headers: {
			...(adminAuthHeader ? { Authorization: adminAuthHeader } : {}),
			"content-type": "application/json",
			"x-request-id": id,
		},
		body: JSON.stringify({
			model: `${providerName}/${modelName}`,
			messages: [{ role: "user", content: SLOW_TRIGGER }],
		}),
		signal: controller.signal,
	});
	await new Promise((resolve) => setTimeout(resolve, 300));
	controller.abort();
	await pending.catch(() => {});
}

// assertOtelAbandonedTrace is the end-to-end guard for the abandoned-request path: a
// request whose client left mid-flight must still export its trace, with the
// cancellation recorded, rather than being dropped or flushed half-written.
async function assertOtelAbandonedTrace(id) {
	const entry = await poll("OTEL abandoned trace receiver", 20000, () =>
		state.otelTraceRequests.find((item) => item.body.includes(Buffer.from(id))),
	);
	// The client disconnect watcher (#7106) cancels the request context once it sees
	// the close, which aborts the upstream call: the attempt ends as a 499 with no
	// usage. What must survive is the export itself, carrying the request id, the
	// model and the cancellation. The late-writer path, where the provider answers
	// after the caller left, is pinned in Go by TestRequestWorkerCompletesEveryAbandonedTrace.
	assertBufferContainsAll("OTEL abandoned trace export", entry.body, [
		id,
		"gen_ai.request.model",
		"error.type",
		"request_cancelled",
		"http.response.status_code",
	]);
}

// assertOtelErrorTrace checks the error span export carries the provider error
// attributes. The stream case pins core's deferred-span error stamping, which
// regressed silently before (spans exported with no gen_ai.error.* when a
// stream failed before its first chunk).
async function assertOtelErrorTrace(id, label) {
	const entry = await poll(`OTEL ${label} trace receiver`, 20000, () =>
		state.otelTraceRequests.find((item) => item.body.includes(Buffer.from(id))),
	);
	assertBufferContainsAll(`OTEL ${label} trace export`, entry.body, [
		id,
		"error.type",
		"invalid_request_error",
		"gen_ai.error.code",
		"model_not_found",
		"http.response.status_code",
	]);
}

// assertOtelResponsesFinishReason checks the Responses API span exports the
// finish reason. The chat path already emits gen_ai.response.finish_reasons;
// the Responses path reads the top-level stop_reason instead of per-choice
// finish reasons and used to drop it, leaving refusals invisible in OTEL.
async function assertOtelResponsesFinishReason() {
	const entry = await poll("OTEL responses trace receiver", 20000, () =>
		state.otelTraceRequests.find((item) => item.body.includes(Buffer.from(responsesRefusalRequestID))),
	);
	assertBufferContainsAll("OTEL responses trace export", entry.body, [
		responsesRefusalRequestID,
		"gen_ai.response.finish_reason",
		"gen_ai.response.finish_reasons",
		RESPONSES_STOP_REASON,
	]);
	assertBufferContainsNone("OTEL responses trace export", entry.body, ["I can't help with that."]);
}

// assertPrometheusErrorScrape checks bifrost_error_requests_total carries the
// status_code label for both the non-stream and stream error calls.
async function assertPrometheusErrorScrape() {
	await poll("Prometheus error scrape", 20000, async () => {
		const res = await request("GET", "/metrics");
		if (!res.ok) {
			throw new Error(`GET /metrics failed with ${res.status}: ${res.text}`);
		}
		const failures = [];
		for (const method of ["chat_completion", "chat_completion_stream"]) {
			const line = findPrometheusSample(res.text, "bifrost_error_requests_total", { provider: providerName, method, status_code: "404" });
			if (!line || parsePrometheusValue(line) < 1) {
				failures.push(method);
			}
		}
		if (failures.length > 0) {
			throw new Error(`bifrost_error_requests_total{status_code="404"} missing for: ${failures.join(", ")}`);
		}
		return true;
	});
}

// assertPrometheusStatusLabel checks a single error counter series exists with the
// status and fault attribution the failure actually had. Both of these used to be
// reported as status_code="unknown", so a 5xx alert never fired for them.
async function assertPrometheusStatusLabel(label, method, statusCode, errorType) {
	await poll(`Prometheus ${label} scrape`, 20000, async () => {
		const res = await request("GET", "/metrics");
		if (!res.ok) {
			throw new Error(`GET /metrics failed with ${res.status}: ${res.text}`);
		}
		const line = findPrometheusSample(res.text, "bifrost_error_requests_total", {
			provider: providerName,
			method,
			status_code: statusCode,
			error_type: errorType,
		});
		if (!line || parsePrometheusValue(line) < 1) {
			throw new Error(
				`bifrost_error_requests_total{method="${method}",status_code="${statusCode}",error_type="${errorType}"} missing`,
			);
		}
		return true;
	});
}

function assertBufferContainsAll(name, body, values) {
	for (const value of values) {
		if (!body.includes(Buffer.from(value))) {
			throw new Error(`${name} is missing ${JSON.stringify(value)}`);
		}
	}
}

function assertBufferContainsNone(name, body, values) {
	for (const value of values) {
		if (body.includes(Buffer.from(value))) {
			throw new Error(`${name} unexpectedly contains ${JSON.stringify(value)} (content logging should be disabled)`);
		}
	}
}

function findPrometheusSample(metrics, metricName, labels) {
	const prefix = `${metricName}{`;
	return metrics
		.split("\n")
		.find((line) => line.startsWith(prefix) && Object.entries(labels).every(([key, value]) => line.includes(`${key}="${value}"`)));
}

function parsePrometheusValue(line) {
	const raw = line?.trim().split(/\s+/).at(-1);
	const value = Number(raw);
	if (!Number.isFinite(value)) {
		throw new Error(`invalid Prometheus sample value in line: ${line}`);
	}
	return value;
}

async function assertPrometheusScrape() {
	const metrics = await poll("Prometheus scrape", 20000, async () => {
		const res = await request("GET", "/metrics");
		if (!res.ok) {
			throw new Error(`GET /metrics failed with ${res.status}: ${res.text}`);
		}
		const hasLLMSuccessMetric = res.text
			.split("\n")
			.some(
				(line) =>
					line.startsWith("bifrost_success_requests_total{") &&
					line.includes(`provider="${providerName}"`) &&
					(line.includes(`model="${modelName}"`) || line.includes(`model="${requestedModel}"`)),
			);
		if (hasLLMSuccessMetric) {
			return res.text;
		}
		return null;
	});

	const labels = { provider: providerName, model: modelName, method: "chat_completion" };
	const successLine = findPrometheusSample(metrics, "bifrost_success_requests_total", labels);
	const upstreamLine = findPrometheusSample(metrics, "bifrost_upstream_requests_total", labels);
	const inputLine = findPrometheusSample(metrics, "bifrost_input_tokens_total", labels);
	const outputLine = findPrometheusSample(metrics, "bifrost_output_tokens_total", labels);
	const cacheReadLine = findPrometheusSample(metrics, "bifrost_cache_read_input_tokens_total", labels);
	const cacheWriteLine = findPrometheusSample(metrics, "bifrost_cache_write_input_tokens_total", labels);

	if (!successLine || parsePrometheusValue(successLine) < 1) {
		throw new Error("Prometheus scrape is missing bifrost_success_requests_total for the LLM call");
	}
	if (!upstreamLine || parsePrometheusValue(upstreamLine) < 1) {
		throw new Error("Prometheus scrape is missing bifrost_upstream_requests_total for the LLM call");
	}
	if (!inputLine || parsePrometheusValue(inputLine) < 2) {
		throw new Error("Prometheus scrape is missing input token count for the LLM call");
	}
	if (!outputLine || parsePrometheusValue(outputLine) < 2) {
		throw new Error("Prometheus scrape is missing output token count for the LLM call");
	}
	if (!cacheReadLine || parsePrometheusValue(cacheReadLine) !== 5) {
		throw new Error(`Prometheus cache_read_input_tokens = ${cacheReadLine ? parsePrometheusValue(cacheReadLine) : "missing"}, want 5`);
	}
	if (!cacheWriteLine || parsePrometheusValue(cacheWriteLine) !== 7) {
		throw new Error(`Prometheus cache_write_input_tokens = ${cacheWriteLine ? parsePrometheusValue(cacheWriteLine) : "missing"}, want 7`);
	}

	return metrics;
}

async function assertLoggingTrace() {
	const log = await poll("logging trace API", 30000, async () => {
		const res = await request("GET", `/api/logs/${encodeURIComponent(requestID)}`);
		if (res.status === 404) {
			return null;
		}
		if (!res.ok) {
			throw new Error(`GET /api/logs/${requestID} failed with ${res.status}: ${res.text}`);
		}
		return res.json;
	});

	if (log.id !== requestID) {
		throw new Error(`logging trace API returned unexpected id: ${JSON.stringify(log.id)}`);
	}
	if (log.status !== "success") {
		throw new Error(`logging trace API returned unexpected status: ${JSON.stringify(log.status)}`);
	}
	if (log.provider !== providerName) {
		throw new Error(`logging trace API returned unexpected provider: ${JSON.stringify(log.provider)}`);
	}
	if (log.model !== modelName && log.model !== requestedModel) {
		throw new Error(`logging trace API returned unexpected model: ${JSON.stringify(log.model)}`);
	}
	if (log.object !== "chat_completion" && log.object !== "chat.completion") {
		throw new Error(`logging trace API returned unexpected object: ${JSON.stringify(log.object)}`);
	}
	if (
		!log.token_usage ||
		log.token_usage.prompt_tokens !== 30 ||
		log.token_usage.completion_tokens !== 10 ||
		log.token_usage.total_tokens !== 40
	) {
		throw new Error(`logging trace API returned incomplete token usage: ${JSON.stringify(log.token_usage)}`);
	}
	if (
		!Array.isArray(log.input_history) ||
		log.input_history.length !== 1 ||
		log.input_history[0]?.role !== "user" ||
		log.input_history[0]?.content !== "hello world"
	) {
		throw new Error(`logging trace API returned incomplete input history: ${JSON.stringify(log.input_history)}`);
	}
	if (!log.output_message || log.output_message.role !== "assistant" || log.output_message.content !== "hello world") {
		throw new Error(`logging trace API returned incomplete output message: ${JSON.stringify(log.output_message)}`);
	}
	if (typeof log.latency !== "number" || log.latency < 0) {
		throw new Error(`logging trace API returned invalid latency: ${JSON.stringify(log.latency)}`);
	}

	return log;
}

// assertMetricsMatchLogs reconciles the telemetry pull-scrape counters against the
// logged usage for the SAME call. This is the exact invariant the customer reported
// violated ("Grafana dashboard != Bifrost logs usage"): the Prometheus /metrics
// counters and the logging store must agree on token counts. Because each run uses a
// unique provider+model, the counter series is scoped to this single chat call, so the
// cumulative counter equals precisely this call's usage — hence exact equality, not a
// threshold. assertPrometheusScrape and assertLoggingTrace check each side in isolation;
// only this cross-check catches a drift where both sides individually look "present".
function assertMetricsMatchLogs(metrics, log) {
	const labels = { provider: providerName, model: modelName, method: "chat_completion" };
	const inputLine = findPrometheusSample(metrics, "bifrost_input_tokens_total", labels);
	const outputLine = findPrometheusSample(metrics, "bifrost_output_tokens_total", labels);
	if (!inputLine || !outputLine) {
		throw new Error("metrics/logs reconciliation: /metrics is missing token counters for the LLM call");
	}
	const metricInput = parsePrometheusValue(inputLine);
	const metricOutput = parsePrometheusValue(outputLine);

	const logInput = log?.token_usage?.prompt_tokens;
	const logOutput = log?.token_usage?.completion_tokens;

	if (metricInput !== logInput) {
		throw new Error(
			`metrics/logs input-token mismatch: /metrics bifrost_input_tokens_total=${metricInput} but logs prompt_tokens=${logInput}`,
		);
	}
	if (metricOutput !== logOutput) {
		throw new Error(
			`metrics/logs output-token mismatch: /metrics bifrost_output_tokens_total=${metricOutput} but logs completion_tokens=${logOutput}`,
		);
	}
}

function assertMockProviderRequest(wantCount = 1) {
	if (state.mockRequests.length !== wantCount) {
		throw new Error(`expected ${wantCount} mock provider request(s), got ${state.mockRequests.length}`);
	}
	let body;
	try {
		body = JSON.parse(state.mockRequests[0].body);
	} catch (err) {
		throw new Error(`mock provider request body is not JSON: ${err.message}`);
	}
	if (body.model !== requestedModel && body.model !== modelName) {
		throw new Error(`mock provider received unexpected model: ${JSON.stringify(body.model)}`);
	}
	if (
		!Array.isArray(body.messages) ||
		body.messages.length !== 1 ||
		body.messages[0]?.role !== "user" ||
		body.messages[0]?.content !== "hello world"
	) {
		throw new Error(`mock provider received incomplete messages: ${JSON.stringify(body.messages)}`);
	}
}

// main enables the telemetry and otel plugins against local receivers, runs
// the chat, error and Responses refusal scenarios, asserts every export, then
// restores the original plugin config and removes the ephemeral provider.
async function main() {
	console.log("Running local observability API check...");
	console.log(`  Bifrost: ${baseURL}`);
	if (adminAuthHeader) {
		console.log("  Auth:    Bearer admin credentials");
	}

	const originalOtel = await getPlugin("otel");
	const originalTelemetry = await getPlugin("telemetry");

	const otelReceiver = createOtelReceiver();
	const openaiMock = createOpenAIMock();
	const otelPort = await listen(otelReceiver);
	const mockPort = await listen(openaiMock);

	let cleanupError = null;
	try {
		console.log(`  OTEL trace receiver:   http://127.0.0.1:${otelPort}/v1/traces`);
		console.log(`  OTEL metrics receiver: http://127.0.0.1:${otelPort}/v1/metrics`);
		console.log(`  Mock provider:  http://127.0.0.1:${mockPort}`);

		await enableBuiltinPlugin("telemetry", { metrics_enabled: true });
		await enableBuiltinPlugin("otel", {
			profiles: [
				{
					enabled: true,
					service_name: "bifrost-e2e",
					collector_url: `http://127.0.0.1:${otelPort}/v1/traces`,
					trace_type: "genai_extension",
					protocol: "http",
					insecure: true,
					metrics_enabled: true,
					metrics_endpoint: `http://127.0.0.1:${otelPort}/v1/metrics`,
					metrics_push_interval: 1,
					disable_content_logging: true,
				},
			],
		});

		await addLocalProvider(mockPort);
		await chatHelloWorld();

		assertMockProviderRequest();

		await assertOtelReceived();
		await assertOtelMetricsReceived();
		await poll("OTEL trace rejection metrics", 12000, () =>
			state.otelMetricRequests.some(({ body, headers }) => {
				const payload = headers["content-encoding"] === "gzip" ? zlib.gunzipSync(body) : body;
				const decoded = decodeOtelSumMetrics(payload);
				return (
					hasOtelCounterPoint(decoded, "bifrost_otel_trace_rejected_spans_total", 1n, 0n) &&
					hasOtelCounterPoint(decoded, "bifrost_otel_trace_partial_exports_total", 1n, 0n)
				);
			}),
		);
		const metrics = await assertPrometheusScrape();
		const log = await assertLoggingTrace();
		assertMetricsMatchLogs(metrics, log);

		// Error scenarios: non-stream provider 404, then a stream failing before
		// its first chunk. Both must export gen_ai.error.* span attributes and a
		// status_code-labeled error counter.
		await chatError(errorRequestID, false);
		await assertOtelErrorTrace(errorRequestID, "error");
		await chatError(streamErrorRequestID, true);
		await assertOtelErrorTrace(streamErrorRequestID, "stream-error");

		const abandonedRequestID = `${requestID}-abandoned`;
		await abortMidFlight(abandonedRequestID);
		await assertOtelAbandonedTrace(abandonedRequestID);
		await assertPrometheusErrorScrape();

		// Failures that carry no upstream status. Both used to be labelled
		// status_code="unknown" while the caller saw a 500, hiding them from 5xx alerts.
		await chatUnparseable(unparseableRequestID);
		await assertPrometheusStatusLabel("unparseable-body", "chat_completion", "500", "bifrost_internal");
		await chatSSEError(sseErrorRequestID);
		await assertPrometheusStatusLabel("sse-error", "chat_completion_stream", "502", "provider_server_error");

		// Responses API refusal: the span must carry finish_reason(s) just like a
		// chat completion does.
		await responsesRefusal();
		await assertOtelResponsesFinishReason();
		// 7, not 6: the abandoned request reaches the upstream before the client aborts.
		assertMockProviderRequest(7);
		const acknowledged = state.otelTraceRequests.filter(({ body }) => body.includes(requestIDValue));
		if (acknowledged.length !== 1) {
			throw new Error(`expected one partially acknowledged trace export, got ${acknowledged.length}`);
		}
		console.log("  Partial trace acknowledgement emitted both OTel rejection counters without a retry.");

		console.log(`  OTEL trace exports received: ${state.otelTraceRequests.length}`);
		console.log(`  OTEL metric exports received: ${state.otelMetricRequests.length}`);
		console.log(`  Prometheus scrape includes provider="${providerName}" model="${modelName}"`);
		console.log(`  Metrics/logs token usage reconciled (scrape == logs)`);
		console.log(`  Logging trace API returned id="${requestID}"`);
		console.log(`  Error spans carry gen_ai.error.* and error counter has status_code (non-stream and stream).`);
		console.log(`  Status-less failures are labelled: internal=500/bifrost_internal, SSE=502/provider_server_error.`);
		console.log(`  Responses API span carries gen_ai.response.finish_reason="${RESPONSES_STOP_REASON}".`);
		console.log("Local observability API check passed.");
	} finally {
		try {
			await request("DELETE", `/api/providers/${encodeURIComponent(providerName)}`);
			if (originalOtel) {
				await request("PUT", "/api/plugins/otel", pluginUpdatePayload(originalOtel));
			} else {
				await request("DELETE", "/api/plugins/otel");
			}
			if (originalTelemetry) {
				await request("PUT", "/api/plugins/telemetry", pluginUpdatePayload(originalTelemetry));
			} else {
				await request("DELETE", "/api/plugins/telemetry");
			}
		} catch (err) {
			cleanupError = err;
		}
		await Promise.all([close(otelReceiver), close(openaiMock)]);
		if (cleanupError) {
			console.warn(`WARNING: observability cleanup failed: ${cleanupError.message}`);
		}
	}
}

main().catch((err) => {
	console.error(`Local observability API check failed: ${err.message}`);
	process.exit(1);
});