import { describe, expect, it } from "vitest";
import {
	Message,
	MessageRole,
	MessageType,
	replaceVariablesInMessages,
	toResponsesInput,
	type SavedResponses,
	type ToolCall,
} from "./index";

const call: ToolCall = { type: "function", id: "call_1", function: { name: "lookup", arguments: "{}" } };
const functionItem = { type: "function_call", call_id: "call_1", name: "lookup", arguments: "{}" } as const;
const saved: SavedResponses = {
	provider: "openai",
	model: "model",
	items: [
		{ type: "reasoning", id: "rs_1", encrypted_content: "opaque", summary: [{ type: "summary_text", text: "summary" }] },
		{ type: "web_search_call", action: { type: "search", query: "q" } },
		{ type: "message", role: "assistant", content: [{ type: "output_text", text: "checking" }], phase: "commentary" },
		{ ...functionItem, id: "fc_1", status: "completed" },
	],
};

describe("Responses history", () => {
	it("resolves variables and converts legacy roles, tool-only calls, tool results and errors", () => {
		const messages = Message.fromLegacyAll([
			{ role: "system", content: "Hello {{name}}" },
			{ role: "developer", content: "Be brief" },
			{ role: "user", content: "Check" },
			{ role: "assistant", content: null, tool_calls: [call] },
			{ role: "tool", tool_call_id: "call_1", content: "42" },
			{ role: "assistant", content: "done" },
		]);
		messages.push(Message.error("old error"));
		expect(toResponsesInput(replaceVariablesInMessages(messages, { name: "Ada" }), "p", "m")).toEqual([
			{ type: "message", role: "system", content: [{ type: "input_text", text: "Hello Ada" }] },
			{ type: "message", role: "developer", content: [{ type: "input_text", text: "Be brief" }] },
			{ type: "message", role: "user", content: [{ type: "input_text", text: "Check" }] },
			functionItem,
			{ type: "function_call_output", call_id: "call_1", output: "42" },
			{ type: "message", role: "assistant", content: [{ type: "output_text", text: "done" }] },
		]);
		expect(messages[0].content).toBe("Hello {{name}}");
	});

	it("keeps the order and wire fields of mixed input parts", () => {
		const audio = { data: "abcd", format: "wav" };
		const message = Message.request("read", 0, [
			{ type: "image_url", image_url: { url: "https://example.org/image.png", detail: "high" } },
			{ type: "input_audio", input_audio: audio },
			{ type: "file", file: { file_data: "base64", filename: "a.pdf" } },
			{ type: "file", file: { file_id: "file_1" } },
			{ type: "text", text: "and explain" },
		]);
		expect(toResponsesInput([message], "p", "m")[0].content).toEqual([
			{ type: "input_text", text: "read" },
			{ type: "input_image", image_url: "https://example.org/image.png", detail: "high" },
			{ type: "input_audio", input_audio: audio },
			{ type: "input_file", file_data: "base64", filename: "a.pdf" },
			{ type: "input_file", file_id: "file_1" },
			{ type: "input_text", text: "and explain" },
		]);
	});

	it("round-trips old envelopes without adding a responses property", () => {
		const old = Message.toolCallResponse("checking", [call]).serialized;
		expect(old).not.toHaveProperty("responses");
		expect(Message.fromLegacy(old, 0).clone().serialized).toStrictEqual(old);
		expect(Message.fromLegacy({ role: "tool", tool_call_id: "call_1", content: "42" }, 1).serialized).toMatchObject({
			originalType: MessageType.ToolResult,
			payload: { role: "tool", tool_call_id: "call_1", content: "42" },
		});
	});

	it("deep copies raw items while preserving chat payloads, including across reindexing", () => {
		const original = Message.assistantResult({ content: "checking", toolCalls: [call], responses: saved });
		const serialized = original.serialized;
		expect(serialized.payload).toMatchObject({
			choices: [{ index: 0, message: { role: "assistant", content: "checking", tool_calls: [call] }, finish_reason: "tool_calls" }],
		});
		const restored = Message.deserialize(serialized).withIndex(3).clone();
		expect(restored.serialized).toEqual({ ...serialized, index: 3 });
		serialized.responses!.items[0].encrypted_content = "changed";
		expect(restored.responses).toEqual(saved);
		expect(original.responses!.items[0].encrypted_content).toBe("opaque");
		expect(toResponsesInput([restored], "openai", "model")).toEqual(saved.items);
	});

	it.each([
		["other", "model"],
		["openai", "other"],
	])("rebuilds portable history for %s/%s", (provider, model) => {
		const message = Message.assistantResult({ content: "checking", toolCalls: [call], responses: saved });
		expect(toResponsesInput([message], provider, model)).toEqual([
			{ type: "message", role: "assistant", content: [{ type: "output_text", text: "checking" }] },
			functionItem,
		]);
	});

	it("does not replay stale items after assistant, role or tool edits", () => {
		const message = Message.assistantResult({ content: "checking", toolCalls: [call], responses: saved });
		const edited = message.clone();
		edited.setToolArguments(call.id, '{"id":1}');
		expect(toResponsesInput([edited], "openai", "model").at(-1)?.arguments).toBe('{"id":1}');
		const text = message.clone();
		text.content = "changed";
		expect(text.responses).toBeUndefined();
		message.role = MessageRole.USER;
		expect(toResponsesInput([message], "openai", "model")).toEqual([
			{ type: "message", role: "user", content: [{ type: "input_text", text: "checking" }] },
		]);
	});
});