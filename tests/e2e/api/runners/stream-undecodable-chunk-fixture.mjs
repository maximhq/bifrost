import http from "node:http";

// Upstream for the #8418 regression cases: an OpenAI-compatible stream with one
// data line cut mid-JSON between two good chunks. Bifrost must end the stream
// with an error at that line instead of skipping it and forwarding the rest.
const port = Number(process.env.STREAM_UNDECODABLE_FIXTURE_PORT || "8796");
const model = "undecodable-chunk";

const chat = [
	`{"id":"undecodable-chunk","object":"chat.completion.chunk","model":"${model}","choices":[{"index":0,"delta":{"role":"assistant","content":"before-bad-chunk"}}]}`,
	`{"id":"undecodable-chunk","object":"chat.completion.chunk","model":"${model}","choices":[{"index":0,"delta":{"content":"cut mid-va`,
	`{"id":"undecodable-chunk","object":"chat.completion.chunk","model":"${model}","choices":[{"index":0,"delta":{"content":"after-bad-chunk"}}]}`,
	`{"id":"undecodable-chunk","object":"chat.completion.chunk","model":"${model}","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":2,"total_tokens":7}}`,
];

const responses = [
	`{"type":"response.created","sequence_number":0,"response":{"id":"undecodable-chunk","object":"response","status":"in_progress","model":"${model}","output":[]}}`,
	`{"type":"response.output_text.delta","sequence_number":1,"item_id":"item-1","output_index":0,"content_index":0,"delta":"before-bad-chunk"}`,
	`{"type":"response.output_text.delta","sequence_number":2,"item_id":"item-1","output_index":0,"content_index":0,"delta":"cut mid-va`,
	`{"type":"response.output_text.delta","sequence_number":3,"item_id":"item-1","output_index":0,"content_index":0,"delta":"after-bad-chunk"}`,
	`{"type":"response.completed","sequence_number":4,"response":{"id":"undecodable-chunk","object":"response","status":"completed","model":"${model}","output":[{"id":"item-1","type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":"before-bad-chunkafter-bad-chunk","annotations":[]}]}],"usage":{"input_tokens":5,"output_tokens":2,"total_tokens":7}}}`,
];

const routes = {
	"/v1/chat/completions": chat,
	"/v1/responses": responses,
};

const server = http.createServer(async (req, res) => {
	const path = new URL(req.url, "http://localhost").pathname;
	const events = routes[path];
	if (req.method !== "POST" || !events) {
		res.writeHead(404).end();
		return;
	}
	try {
		req.setEncoding("utf8");
		let body = "";
		for await (const chunk of req) body += chunk;
		if (JSON.parse(body).model !== model) {
			res.writeHead(400).end("unknown fixture model");
			return;
		}
		res.writeHead(200, { "Content-Type": "text/event-stream" });
		res.flushHeaders();
		for (const event of events) res.write(`data: ${event}\n\n`);
		res.end("data: [DONE]\n\n");
	} catch {
		res.writeHead(400).end("invalid fixture request");
	}
});

server.listen(port, "127.0.0.1", () => {
	console.log(`Undecodable stream chunk fixture: http://127.0.0.1:${port}`);
});
for (const signal of ["SIGINT", "SIGTERM"]) {
	process.on(signal, () => server.close(() => process.exit(0)));
}
