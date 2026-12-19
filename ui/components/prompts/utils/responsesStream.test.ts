import { describe, expect, it } from "vitest";
import { reduceResponsesOutput, responseError, toCompletionUsage, type ResponsesResult } from "./responsesOutput";
import { parseResponsesSSE, reduceResponsesEvent } from "./responsesStream";

function frame(type: string, fields: Record<string, unknown>) {
	return `event: ${type}\ndata: ${JSON.stringify({ type, ...fields })}\n\n`;
}

function read(stream: string) {
	return parseResponsesSSE(stream, true).events.reduce<ResponsesResult>(reduceResponsesEvent, {});
}

const message = { id: "msg_1", type: "message", role: "assistant", content: [{ type: "output_text", text: "Hello", annotations: [] }] };
const usage = { input_tokens: 5, output_tokens: 8, total_tokens: 13 };

describe("Responses SSE", () => {
	it("accepts split CRLF frames, comments, data-only frames and an unterminated final event", () => {
		const stream =
			': keep-alive\r\n\r\nevent: response.output_text.delta\r\ndata: {"delta":\r\ndata: "Hi"}\r\n\r\ndata: {"type":"response.completed"}';
		for (let i = 0; i < stream.length; i++) {
			const first = parseResponsesSSE(stream.slice(0, i));
			const last = parseResponsesSSE(first.rest + stream.slice(i), true);
			expect([...first.events, ...last.events]).toEqual([
				{ type: "response.output_text.delta", delta: "Hi" },
				{ type: "response.completed" },
			]);
			expect(last.rest).toBe("");
		}
		expect(parseResponsesSSE("data: [DONE]\n\n").events).toEqual([]);
	});

	it("uses the completed snapshot over deltas and item.done, preserving annotations", () => {
		const start =
			frame("response.created", { response: { status: "in_progress", output: [] } }) +
			frame("response.output_item.added", { output_index: 0, item: { ...message, content: [] } }) +
			frame("response.output_text.delta", { output_index: 0, content_index: 0, delta: "He" }) +
			frame("response.output_text.delta", { output_index: 0, content_index: 0, delta: "y" });
		expect(reduceResponsesOutput(read(start).output!).content).toBe("Hey");
		const done = start + frame("response.output_item.done", { output_index: 0, item: message });
		expect(read(done).output).toEqual([message]);
		const output = [
			{
				...message,
				content: [{ type: "output_text", text: "Hello!", annotations: [{ type: "url_citation", url: "https://example.org" }] }],
			},
		];
		const result = read(done + frame("response.completed", { response: { output, usage, status: "completed" } }));
		expect(reduceResponsesOutput(result.output!)).toEqual({ content: "Hello!", items: output, toolCalls: [] });
		expect(result.usage).toEqual(usage);
	});

	it("assembles interleaved function arguments and replaces deltas with done values, keyed by call_id", () => {
		const item = { type: "function_call", id: "fc_1", call_id: "call_1", name: "lookup", arguments: "" };
		const stream =
			frame("response.output_item.added", { output_index: 0, item }) +
			frame("response.function_call_arguments.delta", { output_index: 0, item_id: "fc_1", delta: '{"id":' }) +
			frame("response.output_item.added", { output_index: 1, item: { ...item, id: "fc_2", call_id: "call_2" } }) +
			frame("response.function_call_arguments.delta", { output_index: 1, item_id: "fc_2", delta: "{}" }) +
			frame("response.function_call_arguments.delta", { output_index: 0, item_id: "fc_1", delta: "1}" });
		expect(read(stream).output?.[0].arguments).toBe('{"id":1}');
		const result = read(
			stream +
				frame("response.function_call_arguments.done", { output_index: 0, arguments: '{"id":2}' }) +
				frame("response.completed", { response: { status: "completed", usage } }),
		);
		expect(reduceResponsesOutput(result.output!).toolCalls).toEqual([
			{ type: "function", id: "call_1", function: { name: "lookup", arguments: '{"id":2}' } },
			{ type: "function", id: "call_2", function: { name: "lookup", arguments: "{}" } },
		]);
	});

	it("keeps reasoning and server tools out of chat text and manual tool calls", () => {
		const stream =
			frame("response.output_item.added", { output_index: 0, item: { id: "rs_1", type: "reasoning", summary: [] } }) +
			frame("response.reasoning_summary_text.delta", { output_index: 0, summary_index: 0, delta: "summary" }) +
			frame("response.reasoning_text.delta", { output_index: 0, content_index: 0, delta: "private" }) +
			frame("response.output_text.delta", { output_index: 1, delta: "Hello" });
		const partial = read(stream).output!;
		expect(partial[0]).toMatchObject({
			summary: [{ type: "summary_text", text: "summary" }],
			content: [{ type: "reasoning_text", text: "private" }],
		});
		expect(reduceResponsesOutput(partial).content).toBe("Hello");
		const output = [{ ...partial[0], encrypted_content: "encrypted" }, { type: "web_search_call", id: "ws_1" }, message];
		const final = read(stream + frame("response.completed", { response: { output } }));
		expect(reduceResponsesOutput(final.output!)).toEqual({ items: output, content: "Hello", toolCalls: [] });
	});

	it("reads the refusal item produced by the gateway's chat converter", () => {
		const refusal = reduceResponsesOutput([
			{ type: "refusal", role: "assistant", content: [{ type: "refusal", refusal: "Cannot answer" }] },
		]);
		expect(refusal.content).toBe("Cannot answer");
	});

	it("keeps refusal text and the incomplete reason", () => {
		const result = read(
			frame("response.refusal.delta", { delta: "Cannot " }) +
				frame("response.refusal.delta", { delta: "answer" }) +
				frame("response.incomplete", { response: { incomplete_details: { reason: "content_filter" } } }),
		);
		expect(result).toMatchObject({ status: "incomplete", incomplete_details: { reason: "content_filter" } });
		expect(reduceResponsesOutput(result.output!).content).toBe("Cannot answer");
	});

	it.each([
		frame("response.failed", { response: { status: "failed", error: { message: "bad request" } } }),
		'event: error\ndata: {"error":{"error":"bad request"}}\n\n',
		'event: error\ndata: {"error":"bad request"}\n\n',
		frame("error", { message: "bad request" }),
	])("surfaces provider and transport failures", (stream) => {
		const result = read(stream);
		expect(result.status).toBe("failed");
		expect(responseError(result.error)).toBe("bad request");
	});
});

describe("toCompletionUsage", () => {
	it("maps gateway usage and preserves optional zeros", () => {
		const chat = { prompt_tokens: 5, completion_tokens: 8, total_tokens: 13 };
		expect(toCompletionUsage()).toBeUndefined();
		expect(toCompletionUsage(usage)).toStrictEqual(chat);
		expect(toCompletionUsage({ ...usage, output_tokens_details: { reasoning_tokens: 3 }, cost: { total_cost: 0.002 } })).toEqual({
			...chat,
			reasoning_tokens: 3,
			cost: 0.002,
		});
		expect(toCompletionUsage({ ...usage, output_tokens_details: { reasoning_tokens: 0 }, cost: 0 })).toEqual({
			...chat,
			reasoning_tokens: 0,
			cost: 0,
		});
	});
});