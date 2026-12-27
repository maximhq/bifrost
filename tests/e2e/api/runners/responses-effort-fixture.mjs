import http from "node:http";

const port = Number(process.env.RESPONSES_EFFORT_FIXTURE_PORT || "8795");

// A local upstream for the reasoning.effort pass-through cases (#11590 / PR #11698).
// The fix is a rewrite of reasoning.effort on the way out, so the reply only has to
// report what the upstream received: every request is answered with "effort=<value>"
// as assistant text, and the cases assert on that text. An omitted field answers
// "effort=omitted", which is the shape a client that sends no reasoning object gets.
//
// The fixture serves /v1/responses only. A chat-route hit means the case is not
// exercising the Responses converter at all, so it fails loudly instead of answering.
const effortSeen = (body) => {
	const reasoning = body && body.reasoning;
	if (!reasoning || typeof reasoning !== "object") return "omitted";
	if (typeof reasoning.effort !== "string" || reasoning.effort.length === 0) return "omitted";
	return reasoning.effort;
};

const usage = { input_tokens: 10, output_tokens: 4, total_tokens: 14, input_tokens_details: { cached_tokens: 0 }, output_tokens_details: { reasoning_tokens: 0 } };

const completion = (model, text) => ({
	id: "resp-effort-fixture",
	object: "response",
	created_at: 1,
	status: "completed",
	model,
	output: [
		{
			id: "msg-effort-fixture",
			type: "message",
			role: "assistant",
			status: "completed",
			content: [{ type: "output_text", text, annotations: [] }],
		},
	],
	usage,
});

const streamEvents = (model, text) => {
	const events = [
		{ type: "response.created", response: { id: "resp-effort-fixture", object: "response", status: "in_progress", model, output: [] } },
		{ type: "response.in_progress", response: { id: "resp-effort-fixture", object: "response", status: "in_progress", model, output: [] } },
		{ type: "response.output_item.added", output_index: 0, item: { id: "msg-effort-fixture", type: "message", role: "assistant", status: "in_progress", content: [] } },
		{ type: "response.content_part.added", item_id: "msg-effort-fixture", output_index: 0, content_index: 0, part: { type: "output_text", text: "", annotations: [] } },
		{ type: "response.output_text.delta", item_id: "msg-effort-fixture", output_index: 0, content_index: 0, delta: text },
		{ type: "response.output_text.done", item_id: "msg-effort-fixture", output_index: 0, content_index: 0, text },
		{ type: "response.content_part.done", item_id: "msg-effort-fixture", output_index: 0, content_index: 0, part: { type: "output_text", text, annotations: [] } },
		{ type: "response.output_item.done", output_index: 0, item: { id: "msg-effort-fixture", type: "message", role: "assistant", status: "completed", content: [{ type: "output_text", text, annotations: [] }] } },
		{ type: "response.completed", response: { id: "resp-effort-fixture", object: "response", status: "completed", model, output: [{ id: "msg-effort-fixture", type: "message", role: "assistant", status: "completed", content: [{ type: "output_text", text, annotations: [] }] }], usage } },
	];
	return events.map((event, sequence_number) => JSON.stringify({ ...event, sequence_number }));
};

const server = http.createServer(async (req, res) => {
	const path = new URL(req.url, "http://localhost").pathname;
	if (req.method !== "POST" || path !== "/v1/responses") {
		res.writeHead(path === "/v1/chat/completions" ? 400 : 404).end(path === "/v1/chat/completions" ? "effort fixture model served only on the responses route" : "");
		return;
	}
	try {
		req.setEncoding("utf8");
		let raw = "";
		for await (const chunk of req) raw += chunk;
		const body = JSON.parse(raw);
		const model = body.model;
		const text = `effort=${effortSeen(body)}`;
		if (body.stream) {
			res.writeHead(200, { "Content-Type": "text/event-stream" });
			res.flushHeaders();
			for (const event of streamEvents(model, text)) res.write(`data: ${event}\n\n`);
			res.end("data: [DONE]\n\n");
			return;
		}
		res.writeHead(200, { "Content-Type": "application/json" }).end(JSON.stringify(completion(model, text)));
	} catch {
		res.writeHead(400).end("invalid fixture request");
	}
});

server.listen(port, "127.0.0.1", () => {
	console.log(`Responses reasoning.effort fixture: http://127.0.0.1:${port}`);
});
for (const signal of ["SIGINT", "SIGTERM"]) {
	process.on(signal, () => server.close(() => process.exit(0)));
}
