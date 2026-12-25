import http from "node:http";

const port = Number(process.env.AZURE_STREAM_FIXTURE_PORT || "8789");

const chatFailure = [
	'{"choices":[],"prompt_filter_results":[]}',
	'{"id":"azure-preamble-failed","choices":[{"index":0,"delta":{"role":"assistant"}}]}',
	'{"error":{"message":"rate limit exceeded","type":"rate_limit_error"}}',
];

const chatSuccess = [
	'{"id":"azure-preamble-success","object":"chat.completion.chunk","model":"preamble-success","choices":[{"index":0,"delta":{"role":"assistant","content":"hello"}}]}',
	'{"id":"azure-preamble-success","object":"chat.completion.chunk","model":"preamble-success","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":1,"total_tokens":11}}',
];

const responsesFailure = [
	'{"type":"response.created","sequence_number":0,"response":{"id":"azure-preamble-failed","status":"in_progress","output":[]}}',
	'{"type":"response.in_progress","sequence_number":1,"response":{"id":"azure-preamble-failed","status":"in_progress","output":[]}}',
	'{"type":"response.output_item.added","sequence_number":2,"output_index":0,"item":{"id":"failed-item","type":"message","role":"assistant","status":"in_progress","content":[]}}',
	'{"type":"response.content_part.added","sequence_number":3,"item_id":"failed-item","output_index":0,"content_index":0,"part":{"type":"output_text","text":"","annotations":[]}}',
	'{"type":"response.failed","sequence_number":4,"response":{"id":"azure-preamble-failed","error":{"code":"rate_limit_exceeded","message":"rate limit exceeded"}}}',
];

const responsesSuccess = [
	'{"type":"response.created","sequence_number":0,"response":{"id":"azure-preamble-success","object":"response","status":"in_progress","model":"preamble-success","output":[]}}',
	'{"type":"response.output_item.added","sequence_number":1,"output_index":0,"item":{"id":"success-item","type":"message","role":"assistant","status":"in_progress","content":[]}}',
	'{"type":"response.content_part.added","sequence_number":2,"item_id":"success-item","output_index":0,"content_index":0,"part":{"type":"output_text","text":"","annotations":[]}}',
	'{"type":"response.output_text.delta","sequence_number":3,"item_id":"success-item","output_index":0,"content_index":0,"delta":"hello"}',
	'{"type":"response.output_text.done","sequence_number":4,"item_id":"success-item","output_index":0,"content_index":0,"text":"hello"}',
	'{"type":"response.content_part.done","sequence_number":5,"item_id":"success-item","output_index":0,"content_index":0,"part":{"type":"output_text","text":"hello","annotations":[]}}',
	'{"type":"response.output_item.done","sequence_number":6,"output_index":0,"item":{"id":"success-item","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"hello","annotations":[]}]}}',
	'{"type":"response.completed","sequence_number":7,"response":{"id":"azure-preamble-success","object":"response","status":"completed","model":"preamble-success","output":[{"id":"success-item","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"hello","annotations":[]}]}],"usage":{"input_tokens":10,"output_tokens":1,"total_tokens":11}}}',
];

// Direct OpenAI (and every host serving OpenAI models) fails an overloaded
// stream after the same startup events, with server_is_overloaded and no HTTP
// status, so the failure is fallback-eligible but not retryable.
const openaiChatFailure = [
	chatFailure[1],
	'{"error":{"message":"The server is overloaded. Please try again later.","type":"server_error","code":"server_is_overloaded"}}',
];

const openaiResponsesFailure = [
	...responsesFailure.slice(0, 4),
	'{"type":"response.failed","sequence_number":4,"response":{"id":"azure-preamble-failed","status":"failed","error":{"code":"server_is_overloaded","message":"The server is overloaded. Please try again later."}}}',
];

// gpt-5.3-codex sometimes answers with a phase "commentary" message followed by
// a phase "final_answer" message carrying the same text; the chat conversion
// must send that text once. With fixture-scenario: tool-call the commentary
// precedes a function call instead, and its text must survive as reply content.
// With fixture-scenario: diverge the final_answer differs from the commentary,
// and the converted stream must emit the preamble first, then the final text.
// With fixture-scenario: empty-logprobs the commentary's only delta carries no
// text but one logprob, and that logprob must survive the conversion ahead of
// the function call. With fixture-scenario: empty-final-logprobs the commentary
// carries its normal text and the final_answer's only delta carries no text but
// one logprob, which must survive the conversion while the commentary text is
// sent once. With fixture-scenario: done-without-terminal the commentary is
// the last item and the body ends on [DONE] with no response.completed (sent
// 20 ms after the last event, so the closing chunk's latency is above 0), and
// the held commentary must still reach the client. Bifrost forwards
// x-bf-eh-fixture-scenario as fixture-scenario.
const codexText = "The capital of France is Paris.";
const codexDeltas = ["The capital ", "of France is Paris."];
const codexPreamble = "Let me check the weather.";
const codexDivergeText = "It is sunny in Paris.";
const codexDivergeDeltas = ["It is sunny ", "in Paris."];

const codexMessageEvents = (seq, outputIndex, id, phase, deltas) => {
	const text = deltas.join("");
	const events = [
		{ type: "response.output_item.added", output_index: outputIndex, item: { id, type: "message", role: "assistant", status: "in_progress", phase, content: [] } },
		{ type: "response.content_part.added", item_id: id, output_index: outputIndex, content_index: 0, part: { type: "output_text", text: "", annotations: [] } },
		...deltas.map((delta) => ({ type: "response.output_text.delta", item_id: id, output_index: outputIndex, content_index: 0, delta })),
		{ type: "response.output_text.done", item_id: id, output_index: outputIndex, content_index: 0, text },
		{ type: "response.content_part.done", item_id: id, output_index: outputIndex, content_index: 0, part: { type: "output_text", text, annotations: [] } },
		{ type: "response.output_item.done", output_index: outputIndex, item: { id, type: "message", role: "assistant", status: "completed", phase, content: [{ type: "output_text", text, annotations: [] }] } },
	];
	return events.map((event) => JSON.stringify({ ...event, sequence_number: seq++ }));
};

const codexEmptyLogprobMessageEvents = (seq, outputIndex, id, phase, token, logprob) => {
	const events = [
		{ type: "response.output_item.added", output_index: outputIndex, item: { id, type: "message", role: "assistant", status: "in_progress", phase, content: [] } },
		{ type: "response.content_part.added", item_id: id, output_index: outputIndex, content_index: 0, part: { type: "output_text", text: "", annotations: [] } },
		{ type: "response.output_text.delta", item_id: id, output_index: outputIndex, content_index: 0, delta: "", logprobs: [{ token, logprob, bytes: [101], top_logprobs: [] }] },
		{ type: "response.output_text.done", item_id: id, output_index: outputIndex, content_index: 0, text: "" },
		{ type: "response.content_part.done", item_id: id, output_index: outputIndex, content_index: 0, part: { type: "output_text", text: "", annotations: [] } },
		{ type: "response.output_item.done", output_index: outputIndex, item: { id, type: "message", role: "assistant", status: "completed", phase, content: [{ type: "output_text", text: "", annotations: [] }] } },
	];
	return events.map((event) => JSON.stringify({ ...event, sequence_number: seq++ }));
};

const codexStream = (scenario) => {
	const events = [
		'{"type":"response.created","sequence_number":0,"response":{"id":"resp-codex-phase","object":"response","status":"in_progress","model":"gpt-5.3-codex","output":[]}}',
		'{"type":"response.in_progress","sequence_number":1,"response":{"id":"resp-codex-phase","object":"response","status":"in_progress","model":"gpt-5.3-codex","output":[]}}',
	];
	let seq = 2;
	const emptyLogprobs = scenario === "empty-logprobs";
	const preambleOnly = scenario === "tool-call" || scenario === "diverge" || scenario === "done-without-terminal";
	const commentary = emptyLogprobs ? codexEmptyLogprobMessageEvents(seq, 0, "msg_commentary", "commentary", "empty-c", -0.1) : codexMessageEvents(seq, 0, "msg_commentary", "commentary", preambleOnly ? [codexPreamble] : codexDeltas);
	seq += commentary.length;
	events.push(...commentary);
	if (scenario === "done-without-terminal") return events;
	const output = [
		{ id: "msg_commentary", type: "message", role: "assistant", status: "completed", phase: "commentary", content: [{ type: "output_text", text: emptyLogprobs ? "" : preambleOnly ? codexPreamble : codexText, annotations: [] }] },
	];
	if (scenario === "tool-call" || emptyLogprobs) {
		const callEvents = [
			{ type: "response.output_item.added", output_index: 1, item: { id: "fc_1", type: "function_call", status: "in_progress", call_id: "call_weather", name: "get_weather", arguments: "" } },
			{ type: "response.function_call_arguments.delta", item_id: "fc_1", output_index: 1, delta: '{"city":"Paris"}' },
			{ type: "response.function_call_arguments.done", item_id: "fc_1", output_index: 1, arguments: '{"city":"Paris"}' },
			{ type: "response.output_item.done", output_index: 1, item: { id: "fc_1", type: "function_call", status: "completed", call_id: "call_weather", name: "get_weather", arguments: '{"city":"Paris"}' } },
		];
		events.push(...callEvents.map((event) => JSON.stringify({ ...event, sequence_number: seq++ })));
		output.push({ id: "fc_1", type: "function_call", status: "completed", call_id: "call_weather", name: "get_weather", arguments: '{"city":"Paris"}' });
	} else if (scenario === "empty-final-logprobs") {
		const finalAnswer = codexEmptyLogprobMessageEvents(seq, 1, "msg_final", "final_answer", "empty-f", -0.3);
		seq += finalAnswer.length;
		events.push(...finalAnswer);
		output.push({ id: "msg_final", type: "message", role: "assistant", status: "completed", phase: "final_answer", content: [{ type: "output_text", text: "", annotations: [] }] });
	} else {
		const diverge = scenario === "diverge";
		const finalAnswer = codexMessageEvents(seq, 1, "msg_final", "final_answer", diverge ? codexDivergeDeltas : codexDeltas);
		seq += finalAnswer.length;
		events.push(...finalAnswer);
		output.push({ id: "msg_final", type: "message", role: "assistant", status: "completed", phase: "final_answer", content: [{ type: "output_text", text: diverge ? codexDivergeText : codexText, annotations: [] }] });
	}
	events.push(JSON.stringify({
		type: "response.completed",
		sequence_number: seq,
		response: { id: "resp-codex-phase", object: "response", status: "completed", model: "gpt-5.3-codex", output, usage: { input_tokens: 10, output_tokens: 20, total_tokens: 30 } },
	}));
	return events;
};

// Azure deployments are served under /openai/v1, direct OpenAI under /v1.
const routes = {
	"/openai/v1/chat/completions": { responses: false, openai: false },
	"/openai/v1/responses": { responses: true, openai: false },
	"/v1/chat/completions": { responses: false, openai: true },
	"/v1/responses": { responses: true, openai: true },
};

// preamble-retry fails the first call of each run (route + fixture-run header)
// with a retryable in-stream rate limit after its startup events, and serves the
// retry that follows. Bifrost forwards x-bf-eh-fixture-run as fixture-run.
const retryCalls = new Map();

const server = http.createServer(async (req, res) => {
	const path = new URL(req.url, "http://localhost").pathname;
	if (req.method === "POST" && (path === "/anthropic/v1/messages/count_tokens" || path === "/base/anthropic/v1/messages/count_tokens")) {
		let model;
		try {
			req.setEncoding("utf8");
			let body = "";
			for await (const chunk of req) body += chunk;
			model = JSON.parse(body).model;
		} catch {
			res.writeHead(400).end("invalid fixture request");
			return;
		}
		if (model !== "claude-sonnet-4-5") {
			res.writeHead(400).end("unknown fixture model");
			return;
		}
		// The /base path is reached through NetworkConfig.BaseURL; the root path is
		// reached through an explicit Azure key endpoint. Different counts prove which
		// endpoint the resolver chose.
		res.writeHead(200, { "Content-Type": "application/json" });
		res.end(JSON.stringify({ input_tokens: path.startsWith("/base/") ? 13 : 29 }));
		return;
	}
	const route = routes[path];
	if (req.method !== "POST" || !route) {
		res.writeHead(404).end();
		return;
	}
	const { responses, openai } = route;
	try {
		req.setEncoding("utf8");
		let body = "";
		for await (const chunk of req) body += chunk;
		const { model } = JSON.parse(body);
		if (model === "gpt-5.3-codex") {
			// The chat->responses conversion must route this model to /v1/responses;
			// a chat-route hit means the conversion never fired.
			if (!responses) {
				res.writeHead(400).end("codex fixture model served only on the responses route");
				return;
			}
			res.writeHead(200, { "Content-Type": "text/event-stream" });
			res.flushHeaders();
			const scenario = req.headers["fixture-scenario"];
			for (const event of codexStream(scenario)) res.write(`data: ${event}\n\n`);
			// The [DONE] close stamps the held commentary with the whole attempt's
			// latency in milliseconds; without a pause this local round trip can
			// finish in under 1 ms and report 0.
			if (scenario === "done-without-terminal") await new Promise((resolve) => setTimeout(resolve, 20));
			res.end("data: [DONE]\n\n");
			return;
		}
		if (model !== "preamble-error" && model !== "preamble-success" && model !== "preamble-retry") {
			res.writeHead(400).end("unknown fixture model");
			return;
		}
		let failed = model === "preamble-error";
		let failure = responses
			? (openai ? openaiResponsesFailure : responsesFailure)
			: (openai ? openaiChatFailure : chatFailure);
		if (model === "preamble-retry") {
			const run = `${path}|${req.headers["fixture-run"] || ""}`;
			const calls = (retryCalls.get(run) || 0) + 1;
			failed = calls % 2 === 1;
			if (failed) retryCalls.set(run, calls);
			else retryCalls.delete(run);
			failure = responses ? responsesFailure : chatFailure;
		}
		const events = failed ? failure : (responses ? responsesSuccess : chatSuccess);
		res.writeHead(200, { "Content-Type": "text/event-stream" });
		res.flushHeaders();
		for (const event of events) res.write(`data: ${event}\n\n`);
		res.end("data: [DONE]\n\n");
	} catch {
		res.writeHead(400).end("invalid fixture request");
	}
});

server.listen(port, "127.0.0.1", () => {
	console.log(`Azure/OpenAI streaming fixture: http://127.0.0.1:${port}`);
});
for (const signal of ["SIGINT", "SIGTERM"]) {
	process.on(signal, () => server.close(() => process.exit(0)));
}
