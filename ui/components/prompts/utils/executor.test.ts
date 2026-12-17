import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { Message, type ToolCall } from "@/lib/message";
import { buildRequestHeaders, buildResponsesBody, executePrompt, executeToolCall, MCPAuthRequiredError } from "./executor";
import { droppedWebSearch } from "./webSearch";
import type { ExecutionCallbacks } from "./executor";

vi.mock("@/lib/utils/basePath", () => ({ getBasePath: () => "/base" }));
vi.mock("@/lib/store", () => ({ getErrorMessage: (error: Error) => error.message }));
vi.mock("@/lib/i18n", () => ({ default: { t: (key: string) => key } }));

const config = {
	provider: "provider",
	model: "model",
	apiKeyId: "key",
	modelParams: { max_tokens: 7, api_key_id: "key" },
	variables: { name: "Ada" },
	customHeaders: { "X-Test": " test " },
};
const call: ToolCall = { type: "function", id: "call_1", function: { name: "lookup", arguments: "{}" } };
const functionItem = { type: "function_call", call_id: "call_1", name: "lookup", arguments: "{}" };

// The page the dashboard is served from; playground requests go to its origin.
beforeEach(() => vi.stubGlobal("window", { location: { origin: "https://gateway" } }));
afterEach(() => vi.unstubAllGlobals());

async function run(response: Response) {
	const fetch = vi.fn().mockResolvedValue(response);
	vi.stubGlobal("fetch", fetch);
	const callbacks = {
		onStreamingStart: vi.fn(),
		onStreamChunk: vi.fn(),
		onComplete: vi.fn<ExecutionCallbacks["onComplete"]>(),
		onEmptyResponse: vi.fn(),
		onError: vi.fn<ExecutionCallbacks["onError"]>(),
		onFinally: vi.fn(),
	};
	const signal = new AbortController().signal;
	await executePrompt([Message.system("Hi {{name}}")], Message.request("check"), config, callbacks, signal);
	expect(callbacks.onFinally).toHaveBeenCalledOnce();
	return { fetch, callbacks, signal, message: callbacks.onComplete.mock.calls[0]?.[0] };
}

describe("request extras", () => {
	it("keeps an empty MCP tool allowlist while dropping blank custom headers", () => {
		const headers = buildRequestHeaders({
			...config,
			customHeaders: { "X-Blank": "" },
			requestExtras: { mcpTools: { headers: { "x-bf-mcp-include-tools": "" } } },
		});
		expect(headers["x-bf-mcp-include-tools"]).toBe("");
		expect(headers).not.toHaveProperty("X-Blank");
	});

	const extras = {
		cache: { headers: { "x-bf-cache-key": " k1 ", Authorization: "Bearer nope" }, body: { fallbacks: ["a/b"] } },
		tools: { headers: { "x-bf-mcp-include-clients": "fs" }, body: { max_output_tokens: 99 } },
	};

	it("adds every feature's headers after custom headers and keeps reserved headers", () => {
		expect(buildRequestHeaders({ ...config, requestExtras: extras })).toEqual({
			"Content-Type": "application/json",
			"x-bf-api-key-id": "key",
			"X-Test": "test",
			"x-bf-cache-key": "k1",
			"x-bf-mcp-include-clients": "fs",
		});
	});

	it("adds every feature's body fields over mapped params, but never over model or input", () => {
		const body = buildResponsesBody([Message.request("hi")], { ...config, requestExtras: { ...extras, bad: { body: { model: "x/y" } } } });
		expect(body).toMatchObject({ model: "provider/model", fallbacks: ["a/b"], max_output_tokens: 99, store: false });
		expect(body.input).toHaveLength(1);
	});
});

describe("playground execution", () => {
	it("retains dropped search only for the live response across message reindexing", async () => {
		const { message } = await run(
			Response.json({ output: [{ type: "message", content: "answer" }], extra_fields: { dropped_unsupported_tools: ["web_search"] } }),
		);
		expect(droppedWebSearch.has(message.withIndex(2).responses!.items)).toBe(true);
		expect(droppedWebSearch.has(Message.deserialize(message.serialized).responses!.items)).toBe(false);
		expect(message.serialized.responses).toEqual({
			provider: config.provider,
			model: config.model,
			items: [{ type: "message", content: "answer" }],
		});
	});
	it("posts resolved input, preserves headers and signal, and saves chat and raw output together", async () => {
		const output = [
			{ type: "reasoning", encrypted_content: "encrypted" },
			{ ...functionItem, id: "fc_1" },
		];
		const { fetch, signal, message } = await run(
			Response.json({ output, status: "completed", usage: { input_tokens: 3, output_tokens: 7, total_tokens: 10 } }),
		);
		expect(fetch).toHaveBeenCalledWith(
			"https://gateway/base/v1/responses",
			expect.objectContaining({
				method: "POST",
				signal,
				headers: { "Content-Type": "application/json", "x-bf-api-key-id": "key", "X-Test": "test" },
			}),
		);
		expect(JSON.parse(fetch.mock.calls[0][1].body)).toEqual({
			model: "provider/model",
			max_output_tokens: 7,
			store: false,
			input: [
				{ type: "message", role: "system", content: [{ type: "input_text", text: "Hi Ada" }] },
				{ type: "message", role: "user", content: [{ type: "input_text", text: "check" }] },
			],
		});
		expect(message.serialized).toMatchObject({
			originalType: "completion_result",
			currentType: "completion_result",
			responses: { provider: "provider", model: "model", items: output },
			payload: {
				choices: [{ message: { role: "assistant", content: "", tool_calls: [call] } }],
				usage: { prompt_tokens: 3, completion_tokens: 7, total_tokens: 10 },
			},
		});
	});

	it("streams only visible text across split UTF-8 and keeps the terminal partial response", async () => {
		const output = [{ type: "message", role: "assistant", content: [{ type: "output_text", text: "Hi 🌍!" }] }];
		const stream = [
			{ type: "response.reasoning_text.delta", output_index: 0, delta: "hidden" },
			{ type: "response.output_text.delta", output_index: 1, delta: "Hi " },
			{ type: "response.output_text.delta", output_index: 1, delta: "🌍" },
			{
				type: "response.incomplete",
				response: { status: "incomplete", output, incomplete_details: { reason: "max_output_tokens" } },
				extra_fields: { routing_info: { provider: "fallback", model: "other" } },
			},
		]
			.map((e) => `event: ${e.type}\ndata: ${JSON.stringify(e)}\n\n`)
			.join("");
		const body = new ReadableStream({
			start(controller) {
				for (const byte of new TextEncoder().encode(stream)) controller.enqueue(Uint8Array.of(byte));
				controller.close();
			},
		});
		const { message, callbacks } = await run(new Response(body, { headers: { "content-type": "text/event-stream; charset=utf-8" } }));
		expect(callbacks.onStreamChunk.mock.calls).toEqual([["Hi "], ["Hi 🌍"]]);
		expect(message.content).toBe("Hi 🌍!");
		expect(message.clone().incompleteReason).toBe("max_output_tokens");
		expect(message.responses).toEqual({ provider: "fallback", model: "other", items: output });
	});

	it("keeps an incomplete notice even with no output items", async () => {
		const { message } = await run(Response.json({ status: "incomplete", incomplete_details: { reason: "content_filter" }, output: [] }));
		expect(message.incompleteReason).toBe("content_filter");
	});

	it("routes failed responses to the error callback", async () => {
		const { callbacks } = await run(Response.json({ status: "failed", error: { message: "rejected" } }));
		expect(callbacks.onError).toHaveBeenCalledWith(
			"rejected",
			expect.objectContaining({
				httpStatus: 200,
				status: "failed",
				errorResponse: { status: "failed", error: { message: "rejected" } },
			}),
		);
		expect(callbacks.onComplete).not.toHaveBeenCalled();
	});

	it("inspects the resolved request and gateway metadata without saving them with the message", async () => {
		const extra_fields = { latency: 7, raw_request: { private: "provider request" }, raw_response: "provider response" };
		const { callbacks, fetch, message } = await run(
			Response.json({ status: "completed", output: [functionItem], extra_fields }, { headers: { "x-bifrost-request-id": "log-1" } }),
		);
		const details = callbacks.onComplete.mock.calls[0][2];
		expect(details).toMatchObject({
			httpStatus: 200,
			logId: "log-1",
			extra_fields,
			status: "completed",
			request: {
				url: fetch.mock.calls[0][0],
				body: fetch.mock.calls[0][1].body,
				headers: { "x-bf-api-key-id": "********", "X-Test": "test" },
			},
		});
		expect(fetch.mock.calls[0][1].headers["x-bf-api-key-id"]).toBe("key");
		expect(details.browserMs).toBeGreaterThanOrEqual(0);
		expect(JSON.stringify(message.serialized)).not.toMatch(
			/provider request|provider response|log-1|extra_fields|x-bf-api-key-id|browserMs/,
		);
	});

	it("keeps the provider frames and terminal timing on a stream", async () => {
		const events = [
			{ type: "response.output_text.delta", delta: "ok", extra_fields: { latency: 1, raw_response: "first" } },
			{ type: "response.completed", response: { usage: { total_tokens: 8 } }, extra_fields: { latency: 12, raw_response: "last" } },
		];
		const { callbacks } = await run(
			new Response(events.map((e) => `data: ${JSON.stringify(e)}\n\n`).join(""), {
				headers: { "content-type": "text/event-stream" },
			}),
		);
		expect(callbacks.onComplete.mock.calls[0][2]).toMatchObject({
			status: "completed",
			usage: { total_tokens: 8 },
			extra_fields: { latency: 12, raw_response: ["first", "last"] },
		});
	});

	it("records a gateway error frame even when the HTTP request succeeded", async () => {
		const { callbacks } = await run(
			new Response('event: error\ndata: {"error":{"message":"quota"},"extra_fields":{"latency":4}}\n\n', {
				headers: { "content-type": "text/event-stream" },
			}),
		);
		expect(callbacks.onError.mock.calls[0][1]).toMatchObject({
			httpStatus: 200,
			status: "failed",
			extra_fields: { latency: 4 },
			errorResponse: { error: { message: "quota" } },
		});
	});

	it.each([
		[
			Response.json({ error: { message: "slow down" }, extra_fields: { latency: 0 } }, { status: 429 }),
			{ error: { message: "slow down" } },
		],
		[new Response("try later", { status: 429 }), "try later"],
	] as const)("keeps HTTP error bodies for inspection", async (response, errorResponse) => {
		const { callbacks } = await run(response);
		expect(callbacks.onError.mock.calls[0][1]).toMatchObject({ httpStatus: 429, status: "failed", errorResponse });
	});

	it("executes Responses MCP calls and preserves auth challenges", async () => {
		const fetch = vi
			.fn()
			.mockResolvedValueOnce(Response.json({ type: "function_call_output", call_id: "call_1", output: "42" }))
			.mockResolvedValueOnce(
				Response.json(
					{ error: { message: "authenticate" }, extra_fields: { mcp_auth_required: { kind: "oauth", authorize_url: "https://auth" } } },
					{ status: 401 },
				),
			);
		vi.stubGlobal("fetch", fetch);
		const key = { apiKeyId: "sk-bf-key" };
		expect(await executeToolCall(call, key)).toBe("42");
		expect(fetch).toHaveBeenCalledWith(
			"https://gateway/base/v1/mcp/tool/execute?format=responses",
			expect.objectContaining({
				headers: expect.objectContaining({ Authorization: "Bearer sk-bf-key" }),
				body: JSON.stringify(functionItem),
			}),
		);
		await expect(executeToolCall(call, key)).rejects.toBeInstanceOf(MCPAuthRequiredError);
	});
});