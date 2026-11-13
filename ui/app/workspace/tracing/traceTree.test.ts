import type { TraceSpan } from "@/lib/types/traces";
import { describe, expect, it } from "vitest";
import {
	buildThread,
	buildTraceTree,
	experimentsQueryArgs,
	pageOffsets,
	paginationForSort,
	rowIndent,
	spanUsage,
	storedPageSize,
	tabSwitchParams,
	TIMELINE_MAX_INDENT_DEPTH,
	traceCostState,
	TREE_INDENT_PX,
	urlPageSize,
} from "./traceTree";

function span(
	id: string,
	parent: string | undefined,
	startMs: number,
	endMs: number | undefined,
	extra: Partial<TraceSpan> = {},
): TraceSpan {
	const base = Date.UTC(2026, 10, 12, 10, 0, 0);
	return {
		project_id: "p1",
		trace_id: "t1",
		span_id: id,
		parent_span_id: parent,
		source: "otel",
		name: id,
		kind: "task",
		partial: false,
		start_time: new Date(base + startMs).toISOString(),
		end_time: endMs === undefined ? undefined : new Date(base + endMs).toISOString(),
		...extra,
	};
}

describe("buildTraceTree", () => {
	it("nests spans under their parents, siblings by start time", () => {
		const tree = buildTraceTree([
			span("b", "root", 500, 900),
			span("root", undefined, 0, 1000),
			span("a", "root", 100, 400),
			span("a1", "a", 150, 200),
		]);
		expect(tree.rows.map((node) => `${node.depth}:${node.span.span_id}`)).toEqual(["0:root", "1:a", "2:a1", "1:b"]);
		expect(tree.durationMs).toBe(1000);
		const a = tree.rows[1];
		expect(a.offset).toBeCloseTo(0.1);
		expect(a.width).toBeCloseTo(0.3);
	});

	it("hides HTTP client spans and lifts their children to the model call", () => {
		const spans = [
			span("llm", undefined, 0, 1000, { kind: "llm" }),
			span("http", "llm", 10, 990, { kind: "http" }),
			span("inner", "http", 20, 30),
		];
		expect(buildTraceTree(spans).rows.map((node) => `${node.depth}:${node.span.span_id}`)).toEqual(["0:llm", "1:inner"]);
		expect(buildTraceTree(spans, true).rows.map((node) => node.span.span_id)).toEqual(["llm", "http", "inner"]);
	});

	it("keeps a span whose parent has not arrived, at the top level", () => {
		const tree = buildTraceTree([span("child", "not-here-yet", 0, 100)]);
		expect(tree.rows).toHaveLength(1);
		expect(tree.rows[0].orphan).toBe(true);
	});

	it("does not hang on a cycle in parent ids", () => {
		const tree = buildTraceTree([span("a", "b", 0, 10), span("b", "a", 0, 10)]);
		expect(tree.rows.length).toBeLessThanOrEqual(2);
	});

	it("gives a span with no end a zero width instead of NaN", () => {
		const tree = buildTraceTree([span("root", undefined, 0, 1000), span("running", "root", 400, undefined)]);
		expect(tree.rows[1].width).toBe(0);
		expect(buildTraceTree([]).rows).toEqual([]);
	});
});

describe("buildThread", () => {
	it("reads the conversation once, though each call repeats the history", () => {
		const first = span("c1", undefined, 0, 100, {
			kind: "llm",
			input: JSON.stringify([
				{ role: "system", content: "be brief" },
				{ role: "user", content: "hi" },
			]),
			output: JSON.stringify([{ message: { role: "assistant", content: "hello" } }]),
		});
		const second = span("c2", undefined, 200, 300, {
			kind: "llm",
			input: JSON.stringify({
				messages: [
					{ role: "system", content: "be brief" },
					{ role: "user", content: "hi" },
					{ role: "assistant", content: "hello" },
					{ role: "user", content: [{ type: "text", text: "bye" }] },
				],
			}),
			output: "see you",
		});
		expect(buildThread([second, first]).map((m) => `${m.role}:${m.text}`)).toEqual([
			"system:be brief",
			"user:hi",
			"assistant:hello",
			"user:bye",
			"assistant:see you",
		]);
	});

	it("ignores spans that are not model calls and input that is not a message list", () => {
		expect(
			buildThread([span("task", undefined, 0, 10, { input: "plain" }), span("llm", undefined, 0, 10, { kind: "llm", input: "{broken" })]),
		).toEqual([]);
	});
});

describe("buildTraceTree subtree usage", () => {
	it("counts a call once when a wrapper and its child report the same response id", () => {
		const tree = buildTraceTree([
			span("root", undefined, 0, 100),
			span("wrapper", "root", 10, 90, {
				provider_response_id: "r1",
				link_snapshot: { total_tokens: 100, cost: 0.01, response_ids: ["r1", "r2"] },
			}),
			span("child", "wrapper", 20, 80, { kind: "llm", provider_response_id: "r1", total_tokens: 100, cost: 0.02 }),
			span("fallback", "wrapper", 20, 40, { kind: "llm", provider_response_id: "r2", total_tokens: 30, cost: 0.003 }),
			span("other", "root", 50, 60, { kind: "llm", provider_response_id: "r3", total_tokens: 7, cost: 0.001 }),
		]);
		const root = tree.rows[0];
		expect(root.subtreeTokens).toBe(107);
		expect(root.subtreeCost).toBeCloseTo(0.011);
		const child = tree.rows.find((node) => node.span.span_id === "child")!;
		expect(child.subtreeTokens).toBe(0);
		const fallback = tree.rows.find((node) => node.span.span_id === "fallback")!;
		expect(fallback.subtreeTokens).toBe(0);
	});

	it("takes a call's tokens and cost from the spans that report them, in either order", () => {
		const tokensOnly = { kind: "llm", provider_response_id: "r1", total_tokens: 40 } as const;
		const costOnly = { kind: "llm", provider_response_id: "r1", cost: 0.02 } as const;
		for (const [first, second] of [
			[tokensOnly, costOnly],
			[costOnly, tokensOnly],
		]) {
			const tree = buildTraceTree([span("root", undefined, 0, 100), span("a", "root", 10, 90, first), span("b", "root", 20, 80, second)]);
			const root = tree.rows[0];
			expect(root.subtreeTokens).toBe(40);
			expect(root.subtreeCost).toBeCloseTo(0.02);
		}
	});
});

describe("spanUsage", () => {
	it("counts a linked span with the gateway's figures, not the SDK's", () => {
		const usage = spanUsage(
			span("llm", undefined, 0, 10, {
				total_tokens: 100,
				cost: 9,
				link_snapshot: { total_tokens: 120, prompt_tokens: 100, cached_read_tokens: 25, cost: 0.004 },
			}),
		);
		expect(usage).toEqual({ tokens: 120, cost: 0.004, estimated: false, cachedShare: 0.25, linked: true });
	});

	it("marks a catalog-priced cost as estimated", () => {
		const usage = spanUsage(span("llm", undefined, 0, 10, { total_tokens: 50, cost: 0.01, cost_estimated: true }));
		expect(usage.estimated).toBe(true);
		expect(usage.linked).toBe(false);
	});
});
describe("experimentsQueryArgs", () => {
	it("scopes the Experiments tab to the selected projects and page", () => {
		expect(experimentsQueryArgs("experiments", ["p1"], 50)).toEqual({ projectIds: ["p1"], offset: 50 });
	});

	it("asks across every project on other tabs, so a project filter cannot hide experiments elsewhere", () => {
		expect(experimentsQueryArgs("traces", ["p2"], 50)).toEqual({});
	});
});

describe("list paging", () => {
	const page = { limit: 100, offset: 200, sort_by: "timestamp", order: "desc" as const };

	it("keeps a page size the URL names over the stored preference", () => {
		expect(storedPageSize({ hydrated: true, limitInUrl: true, preference: 25, limit: 100 })).toBeNull();
	});

	it("applies the stored preference once storage loads, when the URL names no page size", () => {
		expect(storedPageSize({ hydrated: false, limitInUrl: false, preference: 25, limit: 50 })).toBeNull();
		expect(storedPageSize({ hydrated: true, limitInUrl: false, preference: 25, limit: 50 })).toBe(25);
		expect(storedPageSize({ hydrated: true, limitInUrl: false, preference: 50, limit: 50 })).toBeNull();
	});

	it("starts a new sort from the first row", () => {
		expect(paginationForSort(page, "cost", false)).toEqual({ limit: 100, offset: 0, sort_by: "cost", order: "asc" });
	});
});
describe("urlPageSize", () => {
	it("keeps a positive whole page size", () => {
		expect(urlPageSize(100)).toBe(100);
	});

	it("ignores a missing, zero, negative or fractional page size", () => {
		for (const limit of [null, 0, -50, 2.5]) expect(urlPageSize(limit)).toBeNull();
	});

	it("keeps the server maximum and ignores anything above it", () => {
		expect(urlPageSize(500)).toBe(500);
		for (const limit of [501, 10000]) expect(urlPageSize(limit)).toBeNull();
	});
});

describe("pageOffsets", () => {
	it("has no Next for a page size that is not positive", () => {
		expect(pageOffsets({ offset: 0, limit: 0, total: 10 })).toEqual({ previous: null, next: null });
		expect(pageOffsets({ offset: 0, limit: -50, total: 10 })).toEqual({ previous: null, next: null });
	});

	it("steps by a page from an aligned offset", () => {
		expect(pageOffsets({ offset: 0, limit: 50, total: 120 })).toEqual({ previous: null, next: 50 });
		expect(pageOffsets({ offset: 50, limit: 50, total: 120 })).toEqual({ previous: 0, next: 100 });
		expect(pageOffsets({ offset: 100, limit: 50, total: 120 })).toEqual({ previous: 50, next: null });
	});

	it("steps from the offset a link names, not from a rounded page number", () => {
		// offset 50 with a page size of 100 shows rows 51-150: Next starts at 150, Previous at 0.
		expect(pageOffsets({ offset: 50, limit: 100, total: 300 })).toEqual({ previous: 0, next: 150 });
		// With 120 rows nothing follows row 150, so there is no Next.
		expect(pageOffsets({ offset: 50, limit: 100, total: 120 })).toEqual({ previous: 0, next: null });
	});

	it("has neither direction for an empty list", () => {
		expect(pageOffsets({ offset: 0, limit: 50, total: 0 })).toEqual({ previous: null, next: null });
	});
});

describe("rowIndent", () => {
	it("indents every level in the span list", () => {
		expect(rowIndent(0, false)).toBe(0);
		expect(rowIndent(10, false)).toBe(10 * TREE_INDENT_PX);
	});

	it("caps the timeline indent so deep rows keep the bar track inside the pane", () => {
		expect(rowIndent(3, true)).toBe(3 * TREE_INDENT_PX);
		expect(rowIndent(TIMELINE_MAX_INDENT_DEPTH, true)).toBe(TIMELINE_MAX_INDENT_DEPTH * TREE_INDENT_PX);
		expect(rowIndent(10, true)).toBe(TIMELINE_MAX_INDENT_DEPTH * TREE_INDENT_PX);
	});
});

describe("traceCostState", () => {
	it("reads a trace with every call priced as priced", () => {
		expect(traceCostState({ cost: 0.02, unpriced_span_count: 0 })).toBe("priced");
		expect(traceCostState({ cost: 0, unpriced_span_count: 0 })).toBe("priced");
	});

	it("reads a trace with no priced call as unpriced", () => {
		expect(traceCostState({ unpriced_span_count: 2 })).toBe("unpriced");
	});

	it("reads a priced amount next to unpriced calls as partial", () => {
		expect(traceCostState({ cost: 0.02, unpriced_span_count: 1 })).toBe("partial");
	});

	it("reads a zero amount next to unpriced calls as partial: a call priced at zero is priced", () => {
		expect(traceCostState({ cost: 0, unpriced_span_count: 2 })).toBe("partial");
	});
});

describe("tabSwitchParams", () => {
	it("names the tab and clears every drill-down, open trace and sort so the default applies", () => {
		expect(tabSwitchParams("sessions")).toEqual({
			view: "sessions",
			session_id: null,
			experiment: null,
			trace_id: null,
			project: null,
			trace: null,
			span: null,
			offset: 0,
			sort_by: null,
			order: null,
		});
	});

	it("leaves the sidebar filters and the time window out, so they carry over", () => {
		const keys = Object.keys(tabSwitchParams("spans"));
		for (const kept of ["project_ids", "status", "models", "kinds", "environments", "search", "range", "start_time", "end_time", "limit"]) {
			expect(keys).not.toContain(kept);
		}
	});
});