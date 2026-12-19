import { describe, expect, it } from "vitest";
import { toResponsesParams } from "./responsesParams";

describe("toResponsesParams", () => {
	it("leaves provider extras and compatible parameters at the top level", () => {
		const fields = {
			temperature: 0,
			top_p: 0.9,
			parallel_tool_calls: false,
			tool_choice: "auto",
			metadata: { id: "a" },
			service_tier: "default",
			stream: true,
			top_logprobs: 4,
			stop: ["END"],
			seed: 1,
			top_k: 3,
			frequency_penalty: 0.1,
			presence_penalty: -1,
			logit_bias: { "1": 3 },
			future_field: { value: 1 },
		};
		expect(toResponsesParams({ ...fields, store: true, n: 3, api_key_id: "secret", logprobs: false })).toEqual({ ...fields, store: false });
		expect(toResponsesParams({})).toEqual({ store: false });
	});

	it("prefers the newer chat token limit", () => {
		expect(toResponsesParams({ max_tokens: 42 })).toEqual({ store: false, max_output_tokens: 42 });
		expect(toResponsesParams({ max_tokens: 42, max_completion_tokens: 9 })).toEqual({ store: false, max_output_tokens: 9 });
	});

	it("flattens structured output without modifying saved params", () => {
		const schema = { name: "answer", schema: { type: "object" }, strict: false };
		const params = { response_format: { type: "json_schema", json_schema: schema }, verbosity: "high", text: { other: 1 } };
		const before = structuredClone(params);
		expect(toResponsesParams(params)).toEqual({
			store: false,
			text: { format: { type: "json_schema", ...schema }, verbosity: "high", other: 1 },
		});
		expect(params).toEqual(before);
	});

	it.each(["text", "json_object"])("maps %s", (type) => {
		expect(toResponsesParams({ response_format: { type } })).toEqual({ store: false, text: { format: { type } } });
	});

	it("combines reasoning and effort without losing summary or budget", () => {
		const reasoning = { effort: "low", summary: "auto", max_tokens: 1024 };
		expect(toResponsesParams({ reasoning })).toEqual({ store: false, reasoning });
		expect(toResponsesParams({ reasoning, reasoning_effort: "high" })).toEqual({
			store: false,
			reasoning: { ...reasoning, effort: "high" },
		});
		expect(toResponsesParams({ reasoning_effort: "medium" })).toEqual({ store: false, reasoning: { effort: "medium" } });
	});

	it.each(["low", "medium", "high"])("maps %s web search context without changing saved options", (size) => {
		const tool = { type: "web_search", filters: { allowed_domains: ["example.com"] } };
		const params = { web_search: true, web_search_options: { search_context_size: size }, tools: [tool] };
		const before = structuredClone(params);
		expect(toResponsesParams(params)).toEqual({
			store: false,
			tools: [{ ...tool, search_context_size: size }],
			include: ["web_search_call.action.sources"],
		});
		expect(params).toEqual(before);
	});
	it("merges requested logprobs and web search without duplicating tools or includes", () => {
		const params = { tools: [{ type: "function", name: "lookup" }], include: ["reasoning.encrypted_content"] };
		const expected = {
			store: false,
			tools: [...params.tools, { type: "web_search" }],
			include: [...params.include, "message.output_text.logprobs", "web_search_call.action.sources"],
		};
		expect(toResponsesParams({ ...params, web_search: true, logprobs: true })).toEqual(expected);
		expect(toResponsesParams({ ...expected, web_search: true, logprobs: true })).toEqual(expected);
		expect(toResponsesParams({ web_search: false, stream: false })).toEqual({ store: false, stream: false });
	});
});