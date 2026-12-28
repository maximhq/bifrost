import { createHash } from "node:crypto";
import http from "node:http";

const port = Number(process.env.PROVIDER_ERROR_FIXTURE_PORT || "8791");

// Per-model behaviour for POST /v1/chat/completions. The model name in the request
// body selects the response, so one fixture serves every case. A model may carry a
// "~tag" suffix ("upstream-500~ps02-a-run-1"): the part before "~" selects the
// behaviour and hits are counted under the full name, so a case that sends its own
// tag (through a key alias) counts its own attempts without resetting anyone else's.
const errorBody = (message, type, code) => JSON.stringify({ error: { message, type, code } });

// How long upstream-slow waits before it answers, long enough that a 500ms first-token
// deadline always fires first and short enough to stay inside any request timeout.
const SLOW_MS = 2000;

const completionResponse = (model, extraUsage = {}) => ({
	status: 200,
	headers: {},
	body: JSON.stringify({
		id: `chatcmpl-${model}`,
		object: "chat.completion",
		created: 1,
		model,
		choices: [{ index: 0, message: { role: "assistant", content: "hello" }, finish_reason: "stop" }],
		usage: { prompt_tokens: 10, completion_tokens: 1, total_tokens: 11, ...extraUsage },
	}),
});

const behaviours = {
	"upstream-400-detail": () => ({ status: 400, headers: {}, body: JSON.stringify({ detail: 'Error: 400 - Bad Request - {"object":"error","message":"The input exceeds context length.","type":"BadRequestError","code":400}' }) }),
	"upstream-500": () => ({ status: 500, headers: {}, body: errorBody("internal server error", "server_error", "internal_error") }),
	"upstream-503": () => ({ status: 503, headers: {}, body: errorBody("service unavailable", "server_error", "service_unavailable") }),
	"upstream-429": () => ({ status: 429, headers: { "Retry-After": "7" }, body: errorBody("rate limit exceeded", "rate_limit_error", "rate_limit_exceeded") }),
	"upstream-429-ms": () => ({ status: 429, headers: { "retry-after-ms": "2500" }, body: errorBody("rate limit exceeded", "rate_limit_error", "rate_limit_exceeded") }),
	"upstream-ok": () => completionResponse("upstream-ok"),
	"upstream-zero-cost": () => completionResponse("upstream-zero-cost", { cost: 0 }),
};
// Model routers classify through this fixture so their tiers are fixed by the request: a request whose text
// carries "TIER=SIMPLE", "TIER=MEDIUM" or "TIER=COMPLEX" (optionally "@<confidence>", as "TIER=COMPLEX@0.3") is
// that tier to every classifier. The llm classifier's model "classify" answers {"tier": ...}, the decision
// classifier's /v1/decisions answers its complexity_tier question, and /v1/embeddings embeds a text as a one-hot
// vector on its tier, so a phrase and a request that carry one marker are identical and any other pair is
// orthogonal. Text with no marker classifies as nothing: classify answers words no parser reads, a decision
// answers a tier that does not exist, and the embedding lies on a fourth axis no phrase shares.
const TIERS = ["SIMPLE", "MEDIUM", "COMPLEX"];
const tierMarker = (text) => {
	// Case-insensitive: the semantic classifier lowercases what it embeds.
	const m = /TIER=(SIMPLE|MEDIUM|COMPLEX)(?:@([0-9.]+))?/i.exec(text);
	return m ? { tier: m[1].toUpperCase(), confidence: m[2] !== undefined ? Number(m[2]) : 0.99 } : null;
};
const tierVector = (text) => {
	const marker = tierMarker(String(text));
	const vector = [0, 0, 0, 0];
	vector[marker ? TIERS.indexOf(marker.tier) : 3] = 1;
	return vector;
};

// upstream-slow answers as upstream-ok does, after SLOW_MS.
behaviours["upstream-slow"] = () => ({ ...behaviours["upstream-ok"](), delayMs: SLOW_MS });
// upstream-marked is scripted by the request's text, so requests of one session on one model can end
// differently: "FAIL" answers as upstream-503 does, anything else as upstream-ok. "HOLD=<name>" first
// keeps the request waiting until the client <name> below is finished.
behaviours["upstream-marked"] = (text) => ({
	...behaviours[/\bFAIL\b/.test(text) ? "upstream-503" : "upstream-ok"](),
	hold: /\bHOLD=([\w-]+)/.exec(text)?.[1],
});
// upstream-usage-truncated answers a non-streamed request as upstream-ok does. A streamed one gets the role,
// the content and a usage frame, then the body ends with no finish_reason and no [DONE]: a provider that
// reported usage and then failed the turn. The datasheet below prices this model, so the cost the gateway
// records (or does not record) for it is visible.
behaviours["upstream-usage-truncated"] = () => ({ ...behaviours["upstream-ok"](), truncateAfterUsage: true });
// upstream-cut starts answering as upstream-ok does and drops the connection partway: a stream gets its first
// content chunk and then a closed socket, a non-streamed request a closed socket.
behaviours["upstream-cut"] = () => ({ ...behaviours["upstream-ok"](), cut: true });

// A streamed chat request (stream: true) that a behaviour answers with a completion gets the same
// answer as server-sent chunks: the role, the content, the finish reason, the usage when
// stream_options.include_usage asks for it, then [DONE].
const streamChunks = (completion, includeUsage) => {
	const base = { id: completion.id, object: "chat.completion.chunk", created: completion.created, model: completion.model };
	const choice = completion.choices[0];
	const chunks = [
		{ ...base, choices: [{ index: 0, delta: { role: "assistant", content: "" }, finish_reason: null }] },
		{ ...base, choices: [{ index: 0, delta: { content: choice.message.content }, finish_reason: null }] },
		{ ...base, choices: [{ index: 0, delta: {}, finish_reason: choice.finish_reason }] },
	];
	if (includeUsage) chunks.push({ ...base, choices: [], usage: completion.usage });
	return chunks.map((c) => `data: ${JSON.stringify(c)}\n\n`).join("") + "data: [DONE]\n\n";
};

// Hit counts per model let a case prove a failover really tried the primary once and the
// fallback once. The count endpoints answer with {data: [...]} so the harness's generic
// response-shape check accepts them.
// Azure serves chat under /openai/v1 and decorates the response with content-filter
// annotations: a prompt_filter_results array and a per-choice content_filter_results object.
const filterOk = { hate: { filtered: false, severity: "safe" }, violence: { filtered: false, severity: "safe" } };
const azureFiltered = () => ({
	status: 200,
	headers: {},
	body: JSON.stringify({
		id: "chatcmpl-azure-filtered",
		object: "chat.completion",
		created: 1,
		model: "azure-filtered",
		prompt_filter_results: [{ prompt_index: 0, content_filter_results: filterOk }],
		choices: [{ index: 0, finish_reason: "stop", message: { role: "assistant", content: "hello" }, content_filter_results: filterOk }],
		usage: { prompt_tokens: 10, completion_tokens: 1, total_tokens: 11 },
	}),
});

// OpenAI pairs a reasoning item's id with its encrypted_content and rejects a replay whose id does not
// match the token. The fixture issues one reasoning item and enforces that pairing on replay, which is
// how a gateway that mints a fresh id on replay shows up as a 400.
const REASONING_ID = "rs_fixture_original";
const REASONING_TOKEN = "enc-token-fixture";
const responsesFor = (body, count) => {
	const input = Array.isArray(body.input) ? body.input : [];
	for (const item of input) {
		if (item && item.type === "reasoning" && item.encrypted_content === REASONING_TOKEN) {
			if (item.id !== REASONING_ID) {
				count("replay-id-mismatch");
				return { status: 400, headers: {}, body: errorBody(`Item '${item.id}' of type 'reasoning' was provided without its required encrypted_content pairing`, "invalid_request_error", "invalid_encrypted_content") };
			}
			count("replay-id-ok");
		}
	}
	return {
		status: 200,
		headers: {},
		body: JSON.stringify({
			id: "resp_fixture_1",
			object: "response",
			created_at: 1,
			status: "completed",
			model: "gpt-5-pro",
			output: [
				{ id: REASONING_ID, type: "reasoning", summary: [{ type: "summary_text", text: "thought it through" }], encrypted_content: REASONING_TOKEN },
				{ id: "msg_fixture_1", type: "message", role: "assistant", status: "completed", content: [{ type: "output_text", text: "hello", annotations: [] }] },
			],
			usage: { input_tokens: 10, output_tokens: 5, total_tokens: 15 },
		}),
	};
};

// Hit counters are keyed by the request body's model, so they must not inherit Object.prototype names.
const hits = Object.create(null);

// Clients the fixture runs for a collection, by name. Newman sends one request at a time and speaks no
// WebSocket, so a case that needs a second request in flight, or a WebSocket to the gateway, has the
// fixture send it:
//   POST /__clients/<name>/start  {url, headers, body}: sends a request whose text carries "HOLD=<name>"
//                                 and answers once it has reached upstream-marked, which holds it.
//   POST /__clients/<name>/finish lets it go and answers with the response it got.
//   POST /__clients/<name>/turn   {url, headers, event}: sends a Responses event on the client's WebSocket,
//                                 opened by its first turn, and answers with the event that ended the turn.
//   DELETE /__clients/<name>      lets the request go, or closes the WebSocket.
// A name is one client's until it is finished or deleted: a start or turn that would replace it gets a 409.
const clients = new Map();

const clientConflict = (name, problem) => ({ status: 409, body: errorBody(`client ${name} ${problem}`, "fixture_error", "client_conflict") });

const startClient = async (name, { url, headers, body }) => {
	if (clients.has(name)) return clientConflict(name, "already exists");
	const arrived = Promise.withResolvers();
	const released = Promise.withResolvers();
	const response = fetch(url, { method: "POST", headers, body }).then(
		async (res) => ({ status: res.status, headers: Object.fromEntries([...res.headers].filter(([name]) => name.startsWith("x-"))), body: await res.text() }),
		(err) => ({ status: 502, body: errorBody(`the request failed: ${err.cause?.message || err.message}`, "fixture_error", "request_failed") }),
	);
	clients.set(name, { arrived: arrived.resolve, released: released.promise, close: released.resolve, response });
	const early = await Promise.race([arrived.promise, response]);
	if (early) return { status: 409, body: errorBody(`the request ended before it was held: ${early.status} ${early.body}`, "fixture_error", "not_held") };
	return { status: 200, body: JSON.stringify({ data: [{ held: true }] }) };
};

const finishClient = (name) => {
	const client = clients.get(name);
	if (client.ws) return clientConflict(name, "is a WebSocket, which has no request to finish");
	client.close();
	clients.delete(name);
	return client.response;
};

// exchange sends one message and resolves with the first event isEnd takes.
const exchange = (ws, message, isEnd) =>
	new Promise((resolve, reject) => {
		const done = (settle, value) => {
			clearTimeout(timer);
			ws.removeEventListener("message", onMessage);
			ws.removeEventListener("close", onClose);
			settle(value);
		};
		const onMessage = ({ data }) => {
			const event = JSON.parse(data);
			if (isEnd(event)) done(resolve, event);
		};
		const onClose = () => done(reject, new Error("the WebSocket closed"));
		const timer = setTimeout(() => done(reject, new Error("no answer within 15s")), 15000);
		ws.addEventListener("message", onMessage);
		ws.addEventListener("close", onClose);
		ws.send(JSON.stringify(message));
	});

const clientTurn = async (name, { url, headers, event }) => {
	const client = clients.get(name);
	if (client && !client.ws) return clientConflict(name, "is a held request, not a WebSocket");
	try {
		let ws = client?.ws;
		if (!ws) {
			ws = new WebSocket(url.replace(/^http/, "ws"), { headers });
			await new Promise((resolve, reject) => {
				ws.addEventListener("open", resolve, { once: true });
				ws.addEventListener("error", (e) => reject(new Error(`the WebSocket did not open: ${e.message}`)), { once: true });
			});
			clients.set(name, { ws, close: () => ws.close() });
		}
		const end = await exchange(ws, event, (e) => e.type === "error" || /^response\.(completed|failed|incomplete)$/.test(e.type));
		// The gateway relays a turn's last event before it records the turn, and reads the next message only
		// after that. Its refusal of an unknown event is therefore the sign that the turn is recorded.
		await exchange(ws, { type: "fixture.sync" }, (e) => e.type === "error" && JSON.stringify(e).includes("fixture.sync"));
		return { status: 200, body: JSON.stringify(end) };
	} catch (err) {
		return { status: 502, body: errorBody(err.message, "fixture_error", "turn_failed") };
	}
};

const server = http.createServer((req, res) => {
	const path = new URL(req.url, "http://localhost").pathname;
	const send = (status, headers, body) => {
		res.writeHead(status, { "Content-Type": "application/json", ...headers });
		res.end(body);
	};
	// A fresh gateway downloads a pricing datasheet and a model-parameters datasheet on first start, and the model
	// catalog decides which request types a model supports (gpt-5-pro is Responses-only, so a chat request to it is
	// converted). Serving both from here keeps the run offline and the result independent of a remote file.
	if (req.method === "GET" && path === "/pricing.json") {
		return send(200, {}, JSON.stringify({
			"upstream-usage-truncated": { provider: "openai", mode: "chat", input_cost_per_token: 0.001, output_cost_per_token: 0.002 },
		}));
	}
	if (req.method === "GET" && path === "/model-parameters.json") {
		// supported_endpoints/mode feed the catalog's per-model request types: gpt-5-pro answers on /v1/responses only.
		return send(200, {}, JSON.stringify({ "gpt-5-pro": { provider: "openai", mode: "responses", supported_endpoints: ["/v1/responses"] } }));
	}
	if (req.method === "POST" && path === "/__reset") {
		for (const k of Object.keys(hits)) delete hits[k];
		return send(200, {}, JSON.stringify({ data: [{ reset: true }] }));
	}
	if (req.method === "GET" && path === "/__hits") {
		return send(200, {}, JSON.stringify({ data: [{ hits: { ...hits } }] }));
	}
	const [, clientName, action] = /^\/__clients\/([\w-]+)(?:\/(start|finish|turn))?$/.exec(path) || [];
	if (clientName) {
		if (req.method === "DELETE" && !action) {
			clients.get(clientName)?.close();
			return send(clients.delete(clientName) ? 200 : 404, {}, "{}");
		}
		if (req.method !== "POST" || !action || (action === "finish" && !clients.has(clientName))) {
			return send(404, {}, errorBody(`no client ${clientName} to ${action}`, "fixture_error", "not_found"));
		}
		const chunks = [];
		req.on("data", (c) => chunks.push(c));
		req.on("end", async () => {
			let answer;
			try {
				const spec = action === "finish" ? null : JSON.parse(Buffer.concat(chunks).toString("utf8"));
				answer = await { start: startClient, finish: finishClient, turn: clientTurn }[action](clientName, spec);
			} catch (err) {
				answer = { status: 400, body: errorBody(`client ${clientName} could not ${action}: ${err.message}`, "fixture_error", "bad_client_request") };
			}
			send(answer.status, answer.headers, answer.body);
		});
		return;
	}
	// Audio with no speech makes OpenAI answer a text, srt or vtt transcription with 200 and an empty or
	// newline-only body. upstream-transcribe-empty answers "" and upstream-transcribe-newline answers "\n"; a
	// JSON format gets the same empty body, which the gateway must still reject as there is nothing to decode.
	if (req.method === "POST" && path === "/v1/audio/transcriptions") {
		const chunks = [];
		req.on("data", (c) => chunks.push(c));
		req.on("end", () => {
			const form = Buffer.concat(chunks).toString("latin1");
			const field = (name) => {
				const m = form.match(new RegExp(`name="${name}"\\r\\n\\r\\n([^\\r]*)\\r\\n`));
				return m ? m[1] : "";
			};
			const model = field("model");
			hits[model] = (hits[model] || 0) + 1;
			if (req.headers.authorization !== "Bearer test-key") {
				return send(401, {}, errorBody("Incorrect API key provided", "invalid_request_error", "invalid_api_key"));
			}
			const transcripts = { "upstream-transcribe-empty": "", "upstream-transcribe-newline": "\n" };
			if (!Object.hasOwn(transcripts, model)) {
				return send(404, {}, errorBody(`unknown fixture model ${model}`, "invalid_request_error", "model_not_found"));
			}
			const plain = ["text", "srt", "vtt"].includes(field("response_format"));
			res.writeHead(200, { "Content-Type": plain ? "text/plain; charset=utf-8" : "application/json" });
			res.end(transcripts[model]);
		});
		return;
	}
	// Voyage's rerank API returns the ranked list under "data" instead of "results". upstream-rerank-voyage
	// ranks the request's documents in reverse order, scored 0.9 down, in that shape.
	if (req.method === "POST" && path === "/v1/rerank") {
		const chunks = [];
		req.on("data", (c) => chunks.push(c));
		req.on("end", () => {
			let body;
			try {
				body = JSON.parse(Buffer.concat(chunks).toString("utf8"));
			} catch {
				return send(400, {}, errorBody("invalid JSON body", "invalid_request_error", "invalid_json"));
			}
			if (body === null || typeof body !== "object" || Array.isArray(body)) {
				return send(400, {}, errorBody("request body must be a JSON object", "invalid_request_error", "invalid_body"));
			}
			// A model that is not a string names no behaviour: it is answered as an unknown model instead of
			// being used as a key or in a message, which could throw and stop the shared fixture.
			const model = typeof body.model === "string" ? body.model : "";
			hits[model] = (hits[model] || 0) + 1;
			if (req.headers.authorization !== "Bearer test-key") {
				return send(401, {}, errorBody("Incorrect API key provided", "invalid_request_error", "invalid_api_key"));
			}
			if (model !== "upstream-rerank-voyage") {
				return send(404, {}, errorBody(`unknown fixture model ${model}`, "invalid_request_error", "model_not_found"));
			}
			const docs = Array.isArray(body.documents) ? body.documents : [];
			const data = docs.map((_, i) => docs.length - 1 - i).map((index, rank) => ({ index, relevance_score: 0.9 - rank * 0.1 }));
			return send(200, {}, JSON.stringify({ object: "list", data, model, usage: { total_tokens: 26 } }));
		});
		return;
	}
	// Minting a realtime client secret, so a case can open a session with one. There is no /v1/realtime/calls:
	// a create that gets past the gateway is answered 404.
	if (req.method === "POST" && path === "/v1/realtime/client_secrets") {
		return send(200, {}, JSON.stringify({ value: "ek_fixture", expires_at: Math.floor(Date.now() / 1000) + 600 }));
	}
	if (req.method !== "POST" || (path !== "/v1/chat/completions" && path !== "/openai/v1/chat/completions" && path !== "/v1/responses" && path !== "/v1/live/sessions" && path !== "/v1/messages" && path !== "/v1/embeddings" && path !== "/v1/decisions")) {
		return send(404, {}, errorBody("not found", "invalid_request_error", "not_found"));
	}
	const chunks = [];
	req.on("data", (c) => chunks.push(c));
	req.on("end", () => {
		// Creating a session incurs the WebRTC minimum before the relay validates this answer.
		if (path === "/v1/live/sessions") {
			let body;
			try { body = JSON.parse(Buffer.concat(chunks).toString("utf8")); }
			catch { return send(400, {}, errorBody("invalid JSON", "invalid_request_error", "invalid_json")); }
			if (!body?.session?.model || typeof body.session.instructions !== "string" || body.transport?.type !== "webrtc") {
				return send(400, {}, errorBody("session and WebRTC transport are required", "invalid_request_error", "invalid_session"));
			}
			if (body.session.instructions.startsWith("filtered-live-create-")) {
				const permissions = body.session.client?.data_channel;
				const selectors = permissions?.allowed_server_events;
				const topLevel = ["session.started", "session.updated", "session.closed", "session.usage.updated", "session.delegation.created", "session.input_transcript.delta", "session.output_transcript.delta", "error"];
				const responses = ["response.output_item.done", "response.completed", "response.incomplete", "response.failed"];
				const has = (type, nested) => Array.isArray(selectors) && selectors.some((event) => event?.type === type && event.response_event === nested);
				if (!topLevel.every((type) => has(type, undefined)) || !responses.every((type) => has("response.event", type))) {
					return send(400, {}, errorBody("gateway accounting events missing from upstream permissions", "invalid_request_error", "missing_gateway_events"));
				}
				if (JSON.stringify(permissions.allowed_client_events) !== '["session.close"]') {
					return send(400, {}, errorBody("frontend command permissions changed", "invalid_request_error", "changed_client_permissions"));
				}
			}
			if (body.session?.instructions === "refuse-live-create") {
				return send(403, {}, errorBody("fixture refused live session creation", "permission_error", "session_refused"));
			}
			// A created session without an answer has still incurred the minimum.
			if (body.session?.instructions === "answerless-live-create") {
				return send(201, {}, JSON.stringify({ session: { id: "live_" + body.session.instructions, model: body.session.model } }));
			}
			return send(201, {}, JSON.stringify({
				session: { id: "live_" + body.session.instructions, model: body.session.model },
				transport: { type: "webrtc", sdp: "invalid SDP answer" },
			}));
		}
		let parsed = {};
		try {
			parsed = JSON.parse(Buffer.concat(chunks).toString("utf8")) || {};
		} catch {}
		// A model that is not a string names no behaviour, so it is answered as an unknown model rather
		// than reaching the string handling below, which would throw and stop the fixture.
		const model = typeof parsed.model === "string" ? parsed.model : "";
		hits[model] = (hits[model] || 0) + 1;
		if (path === "/v1/messages") {
			if (req.headers["x-api-key"] !== "test-key") {
				return send(401, {}, errorBody("Incorrect API key provided", "authentication_error", "invalid_api_key"));
			}
			if (model !== "upstream-anthropic-error-code") {
				return send(404, {}, errorBody(`unknown fixture model ${model}`, "invalid_request_error", "model_not_found"));
			}
			return send(429, {}, JSON.stringify({
				type: "error",
				error: { type: "rate_limit_error", message: "slow down", code: "quota_exceeded" },
			}));
		}
		// test-key is the only credential the fixture accepts, with an optional "~<name>" that tells keys
		// of one provider apart. A request bearing any other key is refused
		// with 401 before its model is looked at, which is how a provider refuses a caller's direct key.
		const auth = req.headers.authorization;
		if (auth !== undefined && auth.split("~")[0] !== "Bearer test-key") {
			return send(401, {}, errorBody("Incorrect API key provided", "invalid_request_error", "invalid_api_key"));
		}
		if (path === "/v1/embeddings") {
			// A string or a non-empty list of strings, as the gateway forwards them: anything else is
			// refused, so a request that lost its input fails instead of getting a neutral vector.
			const input = parsed.input;
			const valid = typeof input === "string" || (Array.isArray(input) && input.length > 0 && input.every((item) => typeof item === "string"));
			if (!valid) {
				return send(400, {}, errorBody("input must be a string or a non-empty array of strings", "invalid_request_error", "invalid_input"));
			}
			const inputs = Array.isArray(input) ? input : [input];
			return send(200, {}, JSON.stringify({
				object: "list",
				model,
				data: inputs.map((input, index) => ({ object: "embedding", index, embedding: tierVector(input) })),
				usage: { prompt_tokens: inputs.length, total_tokens: inputs.length },
			}));
		}
		if (path === "/v1/decisions") {
			// The gateway sends the conversation as input messages and its criteria as the questions,
			// so only the latest user message can carry the tier marker.
			const turns = Array.isArray(parsed.input) ? parsed.input : [];
			const latest = [...turns].reverse().find((message) => message && message.role === "user");
			const marker = tierMarker(typeof latest?.content === "string" ? latest.content : JSON.stringify(latest?.content ?? ""));
			const questions = Array.isArray(parsed.questions) ? parsed.questions : [];
			return send(200, {}, JSON.stringify({
				model,
				answers: questions.map((q) => ({ type: q.type || "choice", name: q.name, choice: marker ? marker.tier : "UNKNOWN", confidence: marker ? marker.confidence : 0 })),
				usage: { input_tokens: 10, output_tokens: 1, total_tokens: 11 },
			}));
		}
		if (model === "classify") {
			// The gateway sends its instructions as the system message and the request to classify as
			// the user message, so only the user message can carry the tier marker.
			const messages = Array.isArray(parsed.messages) ? parsed.messages : [];
			const user = [...messages].reverse().find((message) => message && message.role === "user");
			const marker = tierMarker(typeof user?.content === "string" ? user.content : JSON.stringify(user?.content ?? ""));
			const completion = JSON.parse(completionResponse(model).body);
			completion.choices[0].message.content = marker ? JSON.stringify({ tier: marker.tier }) : "no idea";
			return send(200, {}, JSON.stringify(completion));
		}
		if (model === "upstream-fixed-length-short" || model === "upstream-fixed-length-ok") {
			// finish_reason makes this semantically complete even without [DONE].
			// Only the transport's Content-Length check can reject the short body.
			const payload = [
				{ id: "chatcmpl-fixed-length", object: "chat.completion.chunk", model, choices: [{ index: 0, delta: { role: "assistant", content: "hello" } }] },
				{ id: "chatcmpl-fixed-length", object: "chat.completion.chunk", model, choices: [{ index: 0, delta: {}, finish_reason: "stop" }], usage: { prompt_tokens: 1, completion_tokens: 1, total_tokens: 2 } },
			].map((chunk) => `data: ${JSON.stringify(chunk)}\n\n`).join("");
			const truncated = model === "upstream-fixed-length-short";
			const socket = res.socket;
			res.writeHead(200, {
				"Content-Type": "text/event-stream",
				"Content-Length": Buffer.byteLength(payload) + (truncated ? 100 : 0),
			});
			return res.end(payload, () => {
				if (truncated) socket.end(); // Graceful EOF without a Connection: close header.
			});
		}
		if (model === "upstream-extra-content") {
			const chunk = (choice) => ({ id: "chatcmpl-extra-content", object: "chat.completion.chunk", created: 1, model, choices: [{ index: 0, ...choice }] });
			const payload = [
				chunk({ delta: { role: "assistant", content: "hello" } }),
				chunk({ delta: { extra_content: { spans: [[0, 5, [1, 2, 3, 4]]] } } }),
				chunk({ delta: {}, finish_reason: "stop" }),
				chunk({ delta: { extra_content: { spans: [[0, 5]] } } }),
			].map((c) => `data: ${JSON.stringify(c)}\n\n`).join("") + "data: [DONE]\n\n";
			res.writeHead(200, { "Content-Type": "text/event-stream", "Cache-Control": "no-cache" });
			return res.end(payload);
		}
		// The model's behaviour picks the response, so only an own entry may be looked up: "constructor" or
		// "toString" must be an unknown model, not an inherited function.
		const name = model.split("~")[0];
		if (path === "/v1/responses") {
			// A Responses request whose model names an error behaviour gets that error; any other model gets the
			// fixed reasoning response below.
			const failing = Object.hasOwn(behaviours, name) ? behaviours[name]() : undefined;
			if (failing && failing.status !== 200) {
				return send(failing.status, failing.headers, failing.body);
			}
			let body = {};
			try {
				body = JSON.parse(Buffer.concat(chunks).toString("utf8"));
			} catch {}
			const r = responsesFor(body, (k) => { hits[k] = (hits[k] || 0) + 1; });
			return send(r.status, r.headers, r.body);
		}
		const behaviour = name === "azure-filtered" ? azureFiltered : Object.hasOwn(behaviours, name) ? behaviours[name] : undefined;
		if (!behaviour) {
			return send(404, {}, errorBody(`unknown fixture model ${model}`, "invalid_request_error", "model_not_found"));
		}
		const r = behaviour(JSON.stringify(parsed.messages ?? ""));
		const answer = () => {
			if (r.cut) {
				if (parsed.stream !== true) {
					return req.socket.destroy();
				}
				const first = streamChunks(JSON.parse(r.body), false).split("\n\n").slice(0, 2).join("\n\n") + "\n\n";
				res.writeHead(200, { "Content-Type": "text/event-stream", "Cache-Control": "no-cache" });
				res.write(first);
				return setTimeout(() => req.socket.destroy(), 100);
			}
			if (r.truncateAfterUsage && parsed.stream === true) {
				const completion = JSON.parse(r.body);
				const base = { id: completion.id, object: "chat.completion.chunk", created: completion.created, model: completion.model };
				const frames = [
					{ ...base, choices: [{ index: 0, delta: { role: "assistant", content: "" }, finish_reason: null }] },
					{ ...base, choices: [{ index: 0, delta: { content: completion.choices[0].message.content }, finish_reason: null }] },
					{ ...base, choices: [], usage: completion.usage },
				];
				res.writeHead(200, { "Content-Type": "text/event-stream", "Cache-Control": "no-cache" });
				return res.end(frames.map((c) => `data: ${JSON.stringify(c)}\n\n`).join(""));
			}
			if (parsed.stream === true && r.status === 200 && path !== "/v1/responses") {
				const completion = JSON.parse(r.body);
				res.writeHead(200, { "Content-Type": "text/event-stream", "Cache-Control": "no-cache", ...r.headers });
				return res.end(streamChunks(completion, !!(parsed.stream_options && parsed.stream_options.include_usage)));
			}
			send(r.status, r.headers, r.body);
		};
		if (r.delayMs) {
			return setTimeout(answer, r.delayMs);
		}
		const holder = r.hold && clients.get(r.hold);
		if (holder?.ws) {
			const conflict = clientConflict(r.hold, "is a WebSocket, which holds no request");
			return send(conflict.status, {}, conflict.body);
		}
		if (holder) {
			holder.arrived();
			return holder.released.then(answer);
		}
		answer();
	});
});

// The Responses API's WebSocket mode, for upstream-marked's text: "FAIL" ends a turn in an error and
// anything else completes it. Both answers name the key of the connection, which no HTTP answer
// does, so a case can tell the key and that the gateway did not bridge the turn to HTTP. The gateway
// splits a turn over its write buffer into several frames, so a message is read up to its last one.
const responsesSocketAnswer = (text, key) => {
	let event;
	try {
		event = JSON.parse(text);
	} catch {}
	if (event?.type !== "response.create" || typeof event.model !== "string") {
		return { type: "error", status: 400, error: { type: "invalid_request_error", code: "invalid_event", message: `unsupported event type or model: ${JSON.stringify([event?.type, event?.model])}` } };
	}
	hits[event.model] = (hits[event.model] || 0) + 1;
	if (/\bFAIL\b/.test(JSON.stringify(event.input))) {
		return { type: "error", status: 500, error: { type: "server_error", code: "server_error", message: `WebSocket turn failed on ${key}` } };
	}
	return {
		type: "response.completed",
		sequence_number: 1,
		response: { id: `resp_ws_${key}_${hits[event.model]}`, object: "response", created_at: 1, model: event.model, status: "completed", output: [], usage: { input_tokens: 3, output_tokens: 2, total_tokens: 5 } },
	};
};

const frame = (opcode, payload) => {
	const header = payload.length < 126 ? Buffer.from([0x80 | opcode, payload.length]) : Buffer.from([0x80 | opcode, 126, payload.length >> 8, payload.length & 255]);
	return Buffer.concat([header, payload]);
};

server.on("upgrade", (req, socket, head) => {
	socket.on("error", () => {});
	const [credential, key = "test-key"] = (req.headers.authorization || "").split("~");
	if (new URL(req.url, "http://localhost").pathname !== "/v1/responses" || credential !== "Bearer test-key") {
		return socket.end("HTTP/1.1 404 Not Found\r\nContent-Length: 0\r\nConnection: close\r\n\r\n");
	}
	const accept = createHash("sha1").update(`${req.headers["sec-websocket-key"]}258EAFA5-E914-47DA-95CA-C5AB0DC85B11`).digest("base64");
	socket.write(`HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: ${accept}\r\n\r\n`);
	let buffered = Buffer.alloc(0);
	let fragments = [];
	const read = (chunk) => {
		buffered = Buffer.concat([buffered, chunk]);
		while (buffered.length >= 2) {
			const short = buffered[1] & 127;
			const maskAt = short < 126 ? 2 : short === 126 ? 4 : 10;
			if (buffered.length < maskAt + 4) return;
			const length = short < 126 ? short : short === 126 ? buffered.readUInt16BE(2) : Number(buffered.readBigUInt64BE(2));
			const end = maskAt + 4 + length;
			if (buffered.length < end) return;
			const last = (buffered[0] & 128) !== 0;
			const opcode = buffered[0] & 15;
			const payload = buffered.subarray(maskAt + 4, end).map((byte, i) => byte ^ buffered[maskAt + (i % 4)]);
			buffered = buffered.subarray(end);
			if (opcode === 0 || opcode === 1) {
				fragments.push(payload);
				if (!last) continue;
				const text = Buffer.concat(fragments).toString("utf8");
				fragments = [];
				socket.write(frame(1, Buffer.from(JSON.stringify(responsesSocketAnswer(text, key)))));
			}
			else if (opcode === 9) socket.write(frame(10, payload));
			else if (opcode === 8) return socket.end(frame(8, payload));
		}
	};
	socket.on("data", read);
	read(head);
});

server.listen(port, "127.0.0.1", () => {
	console.log(`provider-error-fixture listening on http://127.0.0.1:${port}`);
});
