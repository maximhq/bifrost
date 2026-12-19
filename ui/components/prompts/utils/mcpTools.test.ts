import type { ResponsesOutputItem } from "@/lib/message";
import { describe, expect, it } from "vitest";
import { automaticCalls, mcpHeaders } from "./mcpTools";
import { reduceResponsesOutput } from "./responsesOutput";

describe("MCP allowlists", () => {
	const groups = [
		{ name: "docs", tools: ["docs-find", "docs-read"] },
		{ name: "my-db", tools: ["my-db-find", "my-db-add"] },
	];
	it("omits headers by default and explicitly sends an empty list for none", () => {
		expect(mcpHeaders(groups, null)).toBeUndefined();
		expect(mcpHeaders(groups, new Set())).toEqual({ "x-bf-mcp-include-tools": "" });
	});
	it("sends whole clients by name", () => {
		expect(mcpHeaders(groups, new Set(groups[1].tools))).toEqual({ "x-bf-mcp-include-clients": "my-db" });
	});
	it("scopes identical tool names to their clients and supports mixed selections", () => {
		expect(mcpHeaders(groups, new Set(["docs-find", "my-db-find"]))).toEqual({ "x-bf-mcp-include-tools": "docs-find,my-db-find" });
		expect(mcpHeaders(groups, new Set([...groups[0].tools, "my-db-find"]))).toEqual({ "x-bf-mcp-include-tools": "docs-*,my-db-find" });
	});
});

describe("automatic tool calls", () => {
	it("matches outputs by call ID while leaving unanswered calls actionable even with completed status", () => {
		const items: ResponsesOutputItem[] = [
			{ type: "function_call_output", call_id: "a", output: "" },
			{ type: "function_call", call_id: "b", name: "find", status: "completed" },
			{ type: "function_call", call_id: "a", name: "find", arguments: "{}" },
		];
		expect(automaticCalls(items)).toEqual([{ id: "a", name: "find", args: "{}", output: "" }]);
		expect(reduceResponsesOutput(items).toolCalls.map((call) => call.id)).toEqual(["b"]);
	});
	it("preserves structured results and only displays finished MCP calls", () => {
		const output = [{ type: "output_text" as const, text: "done" }];
		const items: ResponsesOutputItem[] = [
			{ type: "function_call", name: "read", call_id: "a" },
			{ type: "function_call_output", call_id: "a", output },
			{ type: "mcp_call", id: "b", name: "find", status: "completed", output: "ok" },
			{ type: "mcp_call", id: "c", name: "pending", status: "in_progress" },
		];
		expect(automaticCalls(items)).toMatchObject([
			{ name: "read", output },
			{ name: "find", output: "ok" },
		]);
		expect(reduceResponsesOutput(items).toolCalls).toEqual([]);
	});
});