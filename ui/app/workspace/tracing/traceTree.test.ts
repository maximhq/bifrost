import type { TraceSpan } from "@/lib/types/traces";
import { describe, expect, it } from "vitest";
import {
	attachmentTracks,
	audioTracks,
	buildThread,
	continuesConversation,
	buildTraceTree,
	experimentsQueryArgs,
	pageOffsets,
	clearIfUnchanged,
	deletableTrace,
	isCompleteMessageList,
	navigationIndex,
	paginationForSort,
	playerSource,
	projectTraffic,
	rowIndent,
	shouldPollTrace,
	spanAttachments,
	spanUsage,
	storedPageSize,
	tabSwitchParams,
	viewTracesParams,
	TIMELINE_MAX_INDENT_DEPTH,
	traceCostState,
	TREE_INDENT_PX,
	urlPageSize,
	type AudioTrack,
	type SpanAttachment,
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

	it("does not hang on a cycle in parent ids, and keeps every span of the cycle", () => {
		const tree = buildTraceTree([span("a", "b", 0, 10), span("b", "a", 5, 10)]);
		expect(tree.rows.map((row) => row.span.span_id).sort()).toEqual(["a", "b"]);
		expect(tree.roots.map((root) => root.span.span_id)).toEqual(["a"]);
		// The children graph the viewer walks on its own has no cycle left.
		const walk = (node: (typeof tree.roots)[number], seen: Set<string>): number =>
			seen.has(node.span.span_id)
				? Infinity
				: node.children.reduce((n, child) => n + walk(child, new Set([...seen, node.span.span_id])), 1);
		expect(walk(tree.roots[0], new Set())).toBe(2);
	});

	it("breaks a cycle at one of its own edges and keeps descendants that are not on it attached", () => {
		// a and b name each other as parent; c hangs under a and starts before both.
		const tree = buildTraceTree([
			span("a", "b", 5, 20, { kind: "llm", total_tokens: 1 }),
			span("b", "a", 6, 20),
			span("c", "a", 0, 4, { kind: "llm", total_tokens: 10 }),
		]);
		expect(tree.roots.map((root) => root.span.span_id)).toEqual(["a"]);
		expect(tree.rows.map((row) => `${row.depth}:${row.span.span_id}`)).toEqual(["0:a", "1:c", "1:b"]);
		expect(tree.roots[0].subtreeTokens).toBe(11);
	});

	it("orders a root recovered from a cycle with the ordinary roots by start time", () => {
		const tree = buildTraceTree([span("r", undefined, 100, 110), span("x", "y", 0, 10), span("y", "x", 1, 10)]);
		expect(tree.roots.map((root) => root.span.span_id)).toEqual(["x", "r"]);
		expect(tree.rows.map((row) => row.span.span_id)).toEqual(["x", "y", "r"]);
	});

	it("gives a span with no end a zero width instead of NaN", () => {
		const tree = buildTraceTree([span("root", undefined, 0, 1000), span("running", "root", 400, undefined)]);
		expect(tree.rows[1].width).toBe(0);
		expect(buildTraceTree([]).rows).toEqual([]);
	});
});

describe("buildThread", () => {
	it("reads a reply sent as one message object, not a list", () => {
		const call = span("c1", undefined, 0, 100, {
			kind: "llm",
			input: JSON.stringify({ role: "user", content: "hi" }),
			output: JSON.stringify({ role: "assistant", content: "hello" }),
		});
		expect(buildThread([call]).map((m) => [m.role, m.text])).toEqual([
			["user", "hi"],
			["assistant", "hello"],
		]);
		expect(isCompleteMessageList(call.output)).toBe(true);
	});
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

	it("keeps a turn repeated later in the conversation, with the call it belongs to", () => {
		const first = span("c1", undefined, 0, 100, {
			kind: "llm",
			input: JSON.stringify([{ role: "user", content: "hi" }]),
			output: JSON.stringify([{ role: "assistant", content: "hello" }]),
		});
		const second = span("c2", undefined, 200, 300, {
			kind: "llm",
			input: JSON.stringify([
				{ role: "user", content: "hi" },
				{ role: "assistant", content: "hello" },
				{ role: "user", content: "hi" },
			]),
			output: JSON.stringify([{ role: "assistant", content: "hello" }]),
		});
		expect(buildThread([first, second]).map((m) => `${m.spanId}:${m.role}:${m.text}`)).toEqual([
			"c1:user:hi",
			"c1:assistant:hello",
			"c2:user:hi",
			"c2:assistant:hello",
		]);
	});

	it("keeps a message whose only content is an image", () => {
		const call = span("c1", undefined, 0, 100, {
			kind: "llm",
			input: JSON.stringify([
				{ role: "user", content: "data:image/png;base64,aGVsbG8=" },
				{ role: "user", content: [{ type: "input_image", image_url: "https://example.test/a.png" }] },
				{ role: "user", content: "plain text" },
			]),
		});
		const thread = buildThread([call]);
		expect(thread.map((m) => m.attachments.length)).toEqual([1, 1, 0]);
		expect(thread[2].text).toBe("plain text");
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

describe("viewTracesParams", () => {
	it("selects the project and clears the session, trace and experiment scopes and the offset", () => {
		expect(viewTracesParams("p9")).toEqual({
			view: "traces",
			project_ids: ["p9"],
			session_id: null,
			trace_id: null,
			experiment: null,
			offset: 0,
		});
	});
});

describe("tabSwitchParams", () => {
	it("names the tab and clears the experiment drill-down, open trace and sort so the default applies", () => {
		expect(tabSwitchParams("sessions")).toEqual({
			view: "sessions",
			experiment: null,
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
		for (const kept of [
			"project_ids",
			"status",
			"models",
			"kinds",
			"environments",
			"session_id",
			"trace_id",
			"search",
			"range",
			"start_time",
			"end_time",
			"limit",
		]) {
			expect(keys).not.toContain(kept);
		}
	});
});

describe("spanAttachments", () => {
	const png = "iVBORw0KGgo=";
	it("gives Braintrust attachment keys that differ only in punctuation their own upload ids", () => {
		const idOf = (key: string) =>
			spanAttachments(span("a", undefined, 0, 1, { input: JSON.stringify({ file: { type: "braintrust_attachment", key } }) }))[0].uploadId;
		expect(idOf("a.b")).toBe("bt-p1.a_2eb");
		expect(idOf("a/b")).toBe("bt-p1.a_2fb");
		expect(idOf("é")).toBe("bt-p1._c3_a9");
	});
	it("finds every attachment form an SDK sends, once each", () => {
		const found = spanAttachments(
			span("a", undefined, 0, 1, {
				// Braintrust: an uploaded attachment and an external one.
				input: JSON.stringify({
					file: { type: "braintrust_attachment", key: "k1/report.pdf", filename: "report.pdf", content_type: "application/pdf" },
					link: { type: "external_attachment", url: "https://example.com/cat.png", filename: "cat.png", content_type: "image/png" },
					// OpenAI-style image part, Anthropic base64 image, OTel GenAI blob and uri parts.
					messages: [
						{ role: "user", content: [{ type: "image_url", image_url: { url: `data:image/png;base64,${png}` } }] },
						{ role: "user", content: [{ type: "image", source: { type: "base64", media_type: "image/jpeg", data: png } }] },
						{ role: "user", parts: [{ type: "blob", modality: "audio", mime_type: "audio/wav", content: png }] },
						{ role: "user", parts: [{ type: "uri", modality: "image", mime_type: "image/webp", uri: "https://example.com/dog.webp" }] },
					],
				}),
				// Langfuse: media tokens inside text, and the same token twice.
				output:
					"see @@@langfuseMedia:type=image/png|id=lfabc-123|source=bytes@@@ and @@@langfuseMedia:type=image/png|id=lfabc-123|source=bytes@@@",
				// An image object an SDK sends in metadata.
				metadata: { image: { url: "https://example.com/chart.jpg" } },
			}),
		);
		const summary = found.map((a) => [a.kind, a.field, a.contentType, a.uploadId ?? a.src?.slice(0, 22)]);
		expect(summary).toEqual([
			["upload", "input", "application/pdf", "bt-p1.k1_2freport_2epdf"],
			["url", "input", "image/png", "https://example.com/ca"],
			["inline", "input", "image/png", "data:image/png;base64,"],
			["inline", "input", "image/jpeg", "data:image/jpeg;base64"],
			["inline", "input", "audio/wav", "data:audio/wav;base64,"],
			["url", "input", "image/webp", "https://example.com/do"],
			["upload", "output", "image/png", "lf-p1-lfabc-123"],
			["url", "metadata", "image/jpeg", "https://example.com/ch"],
		]);
		expect(found[0].name).toBe("report.pdf");
	});

	it("reads an input_file part's file_url, and no other file_url", () => {
		const found = spanAttachments(
			span("f", undefined, 0, 1, {
				input: JSON.stringify([
					{
						role: "user",
						content: [
							{ type: "input_file", file_url: "https://example.com/report.pdf" },
							{ type: "text", file_url: "https://example.com/ignored.pdf" },
						],
					},
				]),
			}),
		);
		expect(found.map((a) => [a.kind, a.contentType, a.src])).toEqual([["url", "application/pdf", "https://example.com/report.pdf"]]);
		const local = spanAttachments(
			span("l", undefined, 0, 1, { input: JSON.stringify([{ type: "input_file", file_url: "file:///etc/passwd" }]) }),
		);
		expect(local).toEqual([]);
	});

	it("reads a data URL that carries media-type parameters before base64", () => {
		const dataUrl = "data:text/plain;charset=utf-8;base64,aGk=";
		const inText = spanAttachments(span("t", undefined, 0, 1, { input: JSON.stringify({ note: `see ${dataUrl} here` }) }));
		expect(inText.map((a) => [a.kind, a.contentType, a.src])).toEqual([["inline", "text/plain", dataUrl]]);
		const inFile = spanAttachments(
			span("f", undefined, 0, 1, { input: JSON.stringify([{ type: "input_file", file_data: dataUrl, filename: "a.txt" }]) }),
		);
		expect(inFile.map((a) => [a.kind, a.contentType, a.src, a.name])).toEqual([["inline", "text/plain", dataUrl, "a.txt"]]);
		const thread = buildThread([
			span("c", undefined, 0, 1, { kind: "llm", input: JSON.stringify([{ role: "user", content: `before ${dataUrl} after` }]) }),
		]);
		expect(thread[0].text).toBe("before after");
		expect(thread[0].attachments.map((a) => a.contentType)).toEqual(["text/plain"]);
		const plain = spanAttachments(span("p", undefined, 0, 1, { input: JSON.stringify({ note: "data:text/plain,hello" }) }));
		expect(plain).toEqual([]);
	});

	it("does not let a media-type parameter run across spaces into a later data URL", () => {
		const prose = "see data:text/plain;note=not a file. See";
		const image = "data:image/png;base64,aGk=";
		const found = spanAttachments(span("w", undefined, 0, 1, { input: JSON.stringify({ note: `${prose} ${image}` }) }));
		expect(found.map((a) => [a.kind, a.contentType, a.src])).toEqual([["inline", "image/png", image]]);
		const thread = buildThread([
			span("c", undefined, 0, 1, { kind: "llm", input: JSON.stringify([{ role: "user", content: `${prose} ${image}` }]) }),
		]);
		expect(thread[0].text).toBe(prose);
		expect(thread[0].attachments.map((a) => a.contentType)).toEqual(["image/png"]);
	});

	it("reads an Anthropic document block's URL even when the URL has no file extension", () => {
		const url = "https://example.com/download?id=42";
		const block = { type: "document", source: { type: "url", url }, title: "Report" };
		const found = spanAttachments(span("d", undefined, 0, 1, { input: JSON.stringify([{ role: "user", content: [block] }]) }));
		expect(found.map((a) => [a.kind, a.contentType, a.src, a.name])).toEqual([["url", "application/pdf", url, "Report"]]);
		const thread = buildThread([span("c", undefined, 0, 1, { kind: "llm", input: JSON.stringify([{ role: "user", content: [block] }]) })]);
		expect(thread).toHaveLength(1);
		expect(thread[0].attachments.map((a) => a.src)).toEqual([url]);
		const local = spanAttachments(
			span("l", undefined, 0, 1, { input: JSON.stringify([{ type: "document", source: { type: "url", url: "file:///etc/passwd" } }]) }),
		);
		expect(local).toEqual([]);
	});

	it("reads an image part's URL as an image when the URL has no file extension", () => {
		const found = spanAttachments(
			span("i", undefined, 0, 1, {
				input: JSON.stringify([{ role: "user", content: [{ type: "image_url", image_url: { url: "https://example.com/image?id=123" } }] }]),
			}),
		);
		expect(found.map((a) => [a.kind, a.contentType, a.src])).toEqual([["url", "image/*", "https://example.com/image?id=123"]]);
	});

	it("reads an Anthropic image block's URL as an image when the URL has no file extension", () => {
		const found = spanAttachments(
			span("a", undefined, 0, 1, {
				input: JSON.stringify([
					{ role: "user", content: [{ type: "image", source: { type: "url", url: "https://example.com/image?id=123" } }] },
				]),
			}),
		);
		expect(found.map((a) => [a.kind, a.contentType, a.src])).toEqual([["url", "image/*", "https://example.com/image?id=123"]]);
		const local = spanAttachments(
			span("b", undefined, 0, 1, {
				input: JSON.stringify([{ type: "image", source: { type: "url", url: "file:///etc/passwd" } }]),
			}),
		);
		expect(local).toEqual([]);
	});

	it("reads only an http(s) url from an external attachment", () => {
		for (const url of ["javascript:alert(1)", "file:///etc/passwd"]) {
			const found = spanAttachments(
				span("u", undefined, 0, 1, {
					input: JSON.stringify({ link: { type: "external_attachment", url, filename: "x.png", content_type: "image/png" } }),
				}),
			);
			expect(found, url).toEqual([]);
		}
	});

	it("keeps the filename of an input_file sent inline", () => {
		const found = spanAttachments(
			span("p", undefined, 0, 1, {
				input: JSON.stringify([
					{
						role: "user",
						content: [
							{ type: "input_file", file_data: "data:application/pdf;base64,JVBERi0=", filename: "report.pdf" },
							{ type: "input_file", file_data: "data:text/plain;base64,aGk=" },
						],
					},
				]),
			}),
		);
		expect(found.map((a) => [a.kind, a.contentType, a.name])).toEqual([
			["inline", "application/pdf", "report.pdf"],
			["inline", "text/plain", ""],
		]);
	});

	it("reads a Responses input_image URL given as a string", () => {
		const found = spanAttachments(
			span("s", undefined, 0, 1, {
				input: JSON.stringify([{ role: "user", content: [{ type: "input_image", image_url: "https://example.com/image?id=123" }] }]),
			}),
		);
		expect(found.map((a) => [a.src, a.contentType])).toEqual([["https://example.com/image?id=123", "image/*"]]);
		const text = spanAttachments(
			span("t", undefined, 0, 1, {
				input: JSON.stringify([{ role: "user", content: [{ type: "text", text: "https://example.com/x.png" }] }]),
			}),
		);
		expect(text).toEqual([]);
	});

	it("leaves generated names to the UI and keeps an SDK filename", () => {
		const found = spanAttachments(
			span("n", undefined, 0, 1, {
				input: JSON.stringify({
					file: { type: "braintrust_attachment", key: "k1", filename: "report.pdf", content_type: "application/pdf" },
					parts: [{ type: "blob", mime_type: "image/png", content: png }],
				}),
				output: `data:audio/wav;base64,${png} data:text/plain;base64,${png}`,
			}),
		);
		expect(found.map((a) => [a.name, a.media, a.position])).toEqual([
			["report.pdf", "file", 1],
			["", "image", 2],
			["", "audio", 3],
			["", "file", 4],
		]);
	});

	it("does not read an inherited object property as a file type", () => {
		const found = spanAttachments(
			span("x", undefined, 0, 1, {
				input: JSON.stringify({ link: { type: "external_attachment", url: "https://example.com/file.constructor" } }),
			}),
		);
		expect(found.map((a) => [a.kind, a.contentType, a.media])).toEqual([["url", "", "file"]]);
	});

	it("keeps OTel blob and uri parts that name only a modality", () => {
		const found = spanAttachments(
			span("x", undefined, 0, 1, {
				input: JSON.stringify([
					{
						role: "user",
						parts: [
							{ type: "blob", modality: "image", content: png },
							{ type: "uri", modality: "image", uri: "https://example.com/pic" },
						],
					},
				]),
			}),
		);
		expect(found.map((a) => [a.kind, a.contentType])).toEqual([
			["inline", "image/*"],
			["url", "image/*"],
		]);
	});

	it("finds nothing in a plain span", () => {
		expect(spanAttachments(span("b", undefined, 0, 1, { input: '{"q": "hi"}', output: "hello https://example.com" }))).toEqual([]);
	});
});
describe("buildThread attachments", () => {
	it("keeps two messages whose attachment lists differ only where a URL holds a comma", () => {
		const message = (...urls: string[]) => ({
			role: "user",
			content: [{ type: "text", text: "look" }, ...urls.map((url) => ({ type: "image_url", image_url: { url } }))],
		});
		const input = JSON.stringify([
			message("https://x.test/a.png", "https://x.test/b.png"),
			message("https://x.test/a.png,https://x.test/b.png"),
		]);
		const call = span("k", undefined, 0, 1, { kind: "llm", input });
		expect(buildThread([call]).filter((m) => m.role === "user")).toHaveLength(2);
		// The same messages replayed by a later call are still read once.
		const replay = span("l", undefined, 2, 3, { kind: "llm", input });
		expect(buildThread([call, replay]).filter((m) => m.role === "user")).toHaveLength(2);
	});

	it("keeps binary parts out of the text and attaches them to the message", () => {
		const call = span("c", undefined, 0, 1, {
			kind: "llm",
			input: JSON.stringify([
				{
					role: "user",
					parts: [
						{ type: "text", content: "Weather where this photo was taken?" },
						{ type: "blob", modality: "image", mime_type: "image/png", content: "iVBORw0KGgo=" },
						{ type: "uri", modality: "image", mime_type: "image/png", uri: "https://example.com/a.png" },
					],
				},
				{ role: "user", content: [{ type: "image_url", image_url: { url: "data:image/png;base64,iVBORw0KGgo=" } }] },
			]),
			output: "Oslo",
		});
		const thread = buildThread([call]);
		expect(thread.map((m) => [m.role, m.text, m.attachments.map((a) => a.kind)])).toEqual([
			["user", "Weather where this photo was taken?", ["inline", "url"]],
			["user", "", ["inline"]],
			["assistant", "Oslo", []],
		]);
	});

	it("attaches the file a plain-string reply carries", () => {
		const call = span("r", undefined, 0, 1, {
			kind: "llm",
			input: JSON.stringify([{ role: "user", content: "Draw a cat" }]),
			output: "@@@langfuseMedia:type=image/png|id=cat-1|source=bytes@@@",
		});
		const reply = buildThread([call]).find((m) => m.role === "assistant");
		expect(reply?.attachments.map((a) => [a.kind, a.uploadId])).toEqual([["upload", "lf-p1-cat-1"]]);
		expect(reply?.text).toBe("");
	});

	it("shows a reply's words without the encoded file it carries", () => {
		const png = "data:image/png;base64,iVBORw0KGgo=";
		const call = span("d", undefined, 0, 1, {
			kind: "llm",
			input: JSON.stringify([{ role: "user", content: `Describe ${png}` }]),
			output: `Here is the cat: ${png}`,
		});
		const thread = buildThread([call]);
		expect(thread.map((m) => [m.role, m.text, m.attachments.map((a) => a.src)])).toEqual([
			["user", "Describe", [png]],
			["assistant", "Here is the cat:", [png]],
		]);
	});

	it("keeps text that only starts with data: or contains it in a word", () => {
		const yaml = "metadata:\n  outer:\n    inner: value";
		const call = span("e", undefined, 0, 1, {
			kind: "llm",
			input: JSON.stringify([{ role: "user", content: "data: keep these values" }]),
			output: yaml,
		});
		const thread = buildThread([call]);
		expect(thread.map((m) => [m.role, m.text])).toEqual([
			["user", "data: keep these values"],
			["assistant", yaml],
		]);
	});

	it("drops a message that is only an encoded file to its attachment", () => {
		const png = "data:image/png;base64,iVBORw0KGgo=";
		const call = span("g", undefined, 0, 1, { kind: "llm", input: JSON.stringify([{ role: "user", content: png }]) });
		const [message] = buildThread([call]);
		expect([message.text, message.attachments.map((a) => a.src)]).toEqual(["", [png]]);
	});

	it("keeps the spacing of a message around the encoded file it removes", () => {
		const png = "data:image/png;base64,iVBORw0KGgo=";
		const call = span("f", undefined, 0, 1, {
			kind: "llm",
			output: `config:\n  a:  1\nfile ${png}  here\n\n${png}\nend`,
		});
		const [reply] = buildThread([call]);
		expect(reply.text).toBe("config:\n  a:  1\nfile here\n\nend");
	});
});
describe("buildThread text around embedded files", () => {
	const thread = (content: string) =>
		buildThread([span("c", undefined, 0, 1, { kind: "llm", input: JSON.stringify([{ role: "user", content }]) })]);

	it("keeps the words that follow a data URL in a string message", () => {
		const [message] = thread("data:image/png;base64,aGVsbG8= Please describe it.");
		expect(message.text).toBe("Please describe it.");
		expect(message.attachments).toHaveLength(1);
	});

	it("keeps a data URL the attachment reader cannot extract as the message text", () => {
		const [message] = thread("data:text/plain,hello");
		expect(message.text).toBe("data:text/plain,hello");
		expect(message.attachments).toHaveLength(0);
	});

	it("drops a message that is only a base64 data URL from the text, keeping its attachment", () => {
		const [message] = thread("data:image/png;base64,aGVsbG8=");
		expect(message.text).toBe("");
		expect(message.attachments).toHaveLength(1);
	});

	it("counts a line break between two embedded files once", () => {
		const [message] = thread("before data:image/png;base64,aGVsbG8=\ndata:image/png;base64,d29ybGQ= after");
		expect(message.text).toBe("before\nafter");
		expect(message.attachments).toHaveLength(2);
	});

	it("finds the end of a long whitespace run in linear time", () => {
		const text = "a" + " ".repeat(64 * 1024) + "x data:image/png;base64,aGVsbG8=";
		const started = performance.now();
		const [message] = thread(text);
		expect(performance.now() - started).toBeLessThan(1000);
		expect(message.attachments).toHaveLength(1);
	});
});
describe("spanAttachments type and scheme matching", () => {
	it("classifies a declared type by its top-level type whatever its case", () => {
		const found = spanAttachments(
			span("a", undefined, 0, 1, {
				input: JSON.stringify({ type: "external_attachment", url: "https://example.com/cat", content_type: "Image/PNG" }),
			}),
		);
		expect(found.map((a) => [a.contentType, a.media])).toEqual([["Image/PNG", "image"]]);
	});

	it("reads an http or https scheme in any case and keeps the URL as sent", () => {
		const input = JSON.stringify([
			{ type: "external_attachment", url: "HTTPS://example.com/a.pdf" },
			{ type: "input_file", file_url: "Http://example.com/b.pdf" },
			{ type: "input_image", image_url: "HTTPS://example.com/c.png" },
			{ type: "input_file", file_url: "ftp://example.com/d.pdf" },
		]);
		const found = spanAttachments(span("a", undefined, 0, 1, { input }));
		expect(found.map((a) => a.src)).toEqual(["HTTPS://example.com/a.pdf", "Http://example.com/b.pdf", "HTTPS://example.com/c.png"]);
	});
});

describe("shouldPollTrace", () => {
	const now = Date.UTC(2026, 10, 12, 10, 10, 0);
	const iso = (msAgo: number) => new Date(now - msAgo).toISOString();
	it("polls a trace that is loading, still arriving, or changed in the last two minutes", () => {
		expect(shouldPollTrace(undefined, now)).toBe(true);
		expect(shouldPollTrace({ in_progress: true, updated_at: iso(3_600_000) }, now)).toBe(true);
		expect(shouldPollTrace({ in_progress: false, updated_at: iso(30_000) }, now)).toBe(true);
	});
	it("stops polling a finished trace that has settled", () => {
		expect(shouldPollTrace({ in_progress: false, updated_at: iso(121_000) }, now)).toBe(false);
		expect(shouldPollTrace({ in_progress: false }, now)).toBe(false);
	});
	it("measures a trace's age on the gateway's clock, not the browser's", () => {
		// The browser runs three minutes ahead of the gateway, which changed the trace a second ago.
		const ahead = 180_000;
		const changed = { in_progress: false, updated_at: iso(1_000) };
		expect(shouldPollTrace(changed, now + ahead, -ahead)).toBe(true);
		expect(shouldPollTrace({ in_progress: false, updated_at: iso(121_000) }, now + ahead, -ahead)).toBe(false);
		// A browser behind the gateway still stops polling a settled trace.
		expect(shouldPollTrace({ in_progress: false, updated_at: iso(121_000) }, now - ahead, ahead)).toBe(false);
	});
});
describe("audio, realtime and image generation payloads", () => {
	const wav = "UklGRiQAAABXQVZF";
	it("finds OpenAI audio parts, generated images and OpenInference audio attributes", () => {
		const found = spanAttachments(
			span("m", undefined, 0, 1, {
				input: JSON.stringify([{ role: "user", content: [{ type: "input_audio", input_audio: { data: wav, format: "mp3" } }] }]),
				output: JSON.stringify({
					choices: [{ message: { role: "assistant", audio: { id: "audio_1", data: wav, transcript: "It is sunny." } } }],
					data: [{ b64_json: "iVBORw0KGgo=", revised_prompt: "a fox" }],
				}),
				attributes: { audio: { url: "https://example.com/call.wav", mime_type: "audio/wav", transcript: "hello" } },
			}),
		);
		expect(found.map((a) => [a.kind, a.field, a.contentType, a.src?.slice(0, 24)])).toEqual([
			["inline", "input", "audio/mpeg", "data:audio/mpeg;base64,U"],
			["inline", "output", "audio/wav", "data:audio/wav;base64,Uk"],
			["inline", "output", "image/png", "data:image/png;base64,iV"],
			["url", "attributes", "audio/wav", "https://example.com/call"],
		]);
	});

	it("shows an audio turn in the thread as its transcript with the audio attached", () => {
		const call = span("r", undefined, 0, 1, {
			kind: "llm",
			input: JSON.stringify([{ role: "user", content: [{ type: "input_audio", input_audio: { data: wav, format: "wav" } }] }]),
			output: JSON.stringify([{ message: { role: "assistant", audio: { data: wav, transcript: "It is sunny in Oslo." } } }]),
		});
		expect(buildThread([call]).map((m) => [m.role, m.text, m.attachments.length])).toEqual([
			["user", "", 1],
			["assistant", "It is sunny in Oslo.", 1],
		]);
	});
});
describe("audio formats and roles", () => {
	const b64 = (bytes: number[]) => btoa(String.fromCharCode(...bytes));
	const bytesOf = (src: string) => Array.from(atob(src.split(",")[1]), (c) => c.charCodeAt(0));

	it("wraps PCM16 audio in a WAV header, whether the format is named or missing", () => {
		const pcm = b64([1, 0, 2, 0, 3, 0, 4, 0]);
		const found = spanAttachments(
			span("s", undefined, 0, 1, {
				input: JSON.stringify([{ role: "user", content: [{ type: "input_audio", input_audio: { data: pcm, format: "pcm16" } }] }]),
				// A streamed reply requested as pcm16: the completed audio object carries no format.
				output: JSON.stringify([{ role: "assistant", audio: { id: "a1", data: b64([5, 0, 6, 0]), transcript: "hi" } }]),
			}),
		);
		expect(found.map((a) => a.contentType)).toEqual(["audio/wav", "audio/wav"]);
		for (const attachment of found) {
			const bytes = bytesOf(attachment.src!);
			expect(String.fromCharCode(...bytes.slice(0, 4))).toBe("RIFF");
			expect(String.fromCharCode(...bytes.slice(8, 12))).toBe("WAVE");
		}
		// The samples follow the 44-byte header unchanged.
		expect(bytesOf(found[0].src!).slice(44)).toEqual([1, 0, 2, 0, 3, 0, 4, 0]);
		// 24 kHz, 16-bit mono, as the realtime and chat audio APIs send.
		const header = bytesOf(found[0].src!);
		expect(header[24] | (header[25] << 8) | (header[26] << 16)).toBe(24000);
	});

	it("plays m4a as audio/mp4 and wraps G.711 samples in a WAV header", () => {
		const m4a = b64([0, 0, 0, 0x20, 0x66, 0x74, 0x79, 0x70]);
		const [mp4] = spanAttachments(
			span("m", undefined, 0, 1, {
				input: JSON.stringify([{ role: "user", content: [{ type: "input_audio", input_audio: { data: m4a, format: "m4a" } }] }]),
			}),
		);
		expect(mp4.contentType).toBe("audio/mp4");
		expect(mp4.src).toBe(`data:audio/mp4;base64,${m4a}`);
		const samples = [0xff, 0x7f, 0x00, 0x55, 0x80];
		for (const [format, tag] of [
			["g711_ulaw", 7],
			["g711_alaw", 6],
		] as const) {
			const [wav] = spanAttachments(
				span("g", undefined, 0, 1, {
					input: JSON.stringify([{ role: "user", content: [{ type: "input_audio", input_audio: { data: b64(samples), format } }] }]),
				}),
			);
			expect(wav.contentType, format).toBe("audio/wav");
			expect(wav.src!.startsWith("data:audio/wav;base64,"), format).toBe(true);
			const bytes = bytesOf(wav.src!);
			expect(String.fromCharCode(...bytes.slice(0, 4)), format).toBe("RIFF");
			expect(String.fromCharCode(...bytes.slice(8, 12)), format).toBe("WAVE");
			expect(bytes[20] | (bytes[21] << 8), format).toBe(tag);
			expect(bytes[22] | (bytes[23] << 8), format).toBe(1);
			expect(bytes[24] | (bytes[25] << 8) | (bytes[26] << 16), format).toBe(8000);
			expect(bytes[34] | (bytes[35] << 8), format).toBe(8);
			expect(bytes[40] | (bytes[41] << 8) | (bytes[42] << 16), format).toBe(samples.length);
			expect(bytes.slice(44), format).toEqual(samples);
		}
	});

	it("keeps an encoded reply without a format as the container its bytes name", () => {
		const wav = b64([0x52, 0x49, 0x46, 0x46, 0, 0, 0, 0, 0x57, 0x41, 0x56, 0x45]);
		const mp3 = b64([0x49, 0x44, 0x33, 4, 0, 0, 0, 0, 0, 0]);
		const found = spanAttachments(
			span("s", undefined, 0, 1, {
				output: JSON.stringify([
					{ role: "assistant", audio: { data: wav, transcript: "one" } },
					{ role: "assistant", audio: { data: mp3, transcript: "two" } },
				]),
			}),
		);
		expect(found.map((a) => [a.contentType, a.src?.split(",")[1]])).toEqual([
			["audio/wav", wav],
			["audio/mpeg", mp3],
		]);
	});

	it("keeps audio data that is already a data URL as it is", () => {
		const wav = `data:audio/wav;base64,${b64([0x52, 0x49, 0x46, 0x46, 0, 0, 0, 0, 0x57, 0x41, 0x56, 0x45])}`;
		const found = spanAttachments(
			span("s", undefined, 0, 1, {
				input: JSON.stringify([{ role: "user", content: [{ type: "input_audio", input_audio: { data: wav, format: "wav" } }] }]),
			}),
		);
		expect(found.map((a) => [a.contentType, a.src])).toEqual([["audio/wav", wav]]);
	});

	it("reads PCM samples that start like an MPEG sync word as PCM, not MP3", () => {
		// 0xFF 0xE0 has the sync bits, but its layer bits are the reserved value, so it is no MPEG frame.
		const pcm = b64([0xff, 0xe0, 0, 0, 1, 0, 2, 0]);
		// A real MPEG-1 Layer III frame header: 128 kbit/s, 44.1 kHz.
		const mp3 = b64([0xff, 0xfb, 0x90, 0x64, 0, 0, 0, 0]);
		const found = spanAttachments(
			span("s", undefined, 0, 1, {
				output: JSON.stringify([
					{ role: "assistant", audio: { data: pcm, transcript: "pcm" } },
					{ role: "assistant", audio: { data: mp3, transcript: "mp3" } },
				]),
			}),
		);
		expect(found.map((a) => a.contentType)).toEqual(["audio/wav", "audio/mpeg"]);
		expect(bytesOf(found[0].src!).slice(44)).toEqual([0xff, 0xe0, 0, 0, 1, 0, 2, 0]);
	});

	it("keeps an AAC reply without a format as AAC, not as PCM samples", () => {
		// An ADTS frame header: sync bits, layer 00, then profile and sampling rate.
		const aac = b64([0xff, 0xf1, 0x50, 0x80, 0x01, 0x7f, 0xfc, 0x00]);
		const found = spanAttachments(
			span("s", undefined, 0, 1, { output: JSON.stringify([{ role: "assistant", audio: { data: aac, transcript: "aac" } }]) }),
		);
		expect(found.map((a) => [a.contentType, a.src?.split(",")[1]])).toEqual([["audio/aac", aac]]);
	});

	it("types a generated image by its response's output_format or its bytes, not as PNG", () => {
		const jpeg = b64([0xff, 0xd8, 0xff, 0xe0, 0, 0x10]);
		const webp = b64([0x52, 0x49, 0x46, 0x46, 0, 0, 0, 0, 0x57, 0x45, 0x42, 0x50]);
		const found = spanAttachments(
			span("s", undefined, 0, 1, {
				output: JSON.stringify({ output_format: "jpeg", data: [{ b64_json: jpeg }] }),
				metadata: { data: [{ b64_json: webp }] },
			}),
		);
		expect(found.map((a) => [a.contentType, a.src?.slice(0, 16)])).toEqual([
			["image/jpeg", "data:image/jpeg;"],
			["image/webp", "data:image/webp;"],
		]);
	});

	it("labels audio by the role of the message that holds it", () => {
		const clip = (n: number) => b64([0x52, 0x49, 0x46, 0x46, n, 0, 0, 0, 0x57, 0x41, 0x56, 0x45]);
		const attachments = spanAttachments(
			span("s", undefined, 0, 1, {
				input: JSON.stringify([
					{ role: "user", content: [{ type: "input_audio", input_audio: { data: clip(1), format: "wav" } }] },
					{ role: "assistant", audio: { data: clip(2), transcript: "earlier reply" } },
					{ role: "user", content: [{ type: "input_audio", input_audio: { data: clip(3), format: "wav" } }] },
				]),
				output: JSON.stringify({ choices: [{ message: { role: "assistant", audio: { data: clip(4), transcript: "reply" } } }] }),
			}),
		);
		expect(attachmentTracks(attachments).map((t) => t.role)).toEqual(["user", "assistant", "user", "assistant"]);
		// Without a role in the payload the field decides.
		expect(
			attachmentTracks([
				{
					kind: "url",
					field: "input",
					name: "a",
					media: "audio",
					position: 1,
					contentType: "audio/wav",
					src: "https://example.test/a.wav",
				},
				{
					kind: "url",
					field: "output",
					name: "b",
					media: "audio",
					position: 2,
					contentType: "audio/wav",
					src: "https://example.test/b.wav",
				},
				{
					kind: "url",
					field: "output",
					name: "c",
					media: "image",
					position: 3,
					contentType: "image/png",
					src: "https://example.test/c.png",
				},
			]).map((t) => [t.role, t.messageIndex]),
		).toEqual([
			["user", 0],
			["assistant", 1],
		]);
	});
});

describe("playerSource", () => {
	const track = (kind: SpanAttachment["kind"]): AudioTrack => ({
		messageIndex: 0,
		role: "user",
		attachment: {
			kind,
			name: "",
			media: "audio",
			field: "input",
			contentType: "audio/wav",
			position: 1,
			src: "https://cdn.example.com/a.wav",
		},
	});

	it("loads an outside track only after the viewer pressed Play", () => {
		expect(playerSource(track("url"), "https://cdn.example.com/a.wav", false)).toBeUndefined();
		expect(playerSource(track("url"), "https://cdn.example.com/a.wav", true)).toBe("https://cdn.example.com/a.wav");
	});

	it("loads inline and uploaded tracks at once", () => {
		expect(playerSource(track("inline"), "data:audio/wav;base64,AA==", false)).toBe("data:audio/wav;base64,AA==");
		expect(playerSource(track("upload"), "blob:x", false)).toBe("blob:x");
	});
});

describe("audioTracks", () => {
	it("treats an audio part with a mixed-case type as a track", () => {
		const attributes = { "audio.url": "https://example.test/clip", "audio.mime_type": "Audio/WAV" };
		expect(attachmentTracks(spanAttachments(span("s", undefined, 0, 1, { attributes })))).toHaveLength(1);
		const thread = buildThread([
			span("u", undefined, 0, 1, {
				kind: "llm",
				input: JSON.stringify([{ role: "user", content: [{ type: "uri", mime_type: "Audio/WAV", uri: "https://example.test/clip" }] }]),
				output: "ok",
			}),
		]);
		expect(audioTracks(thread)).toHaveLength(1);
	});

	it("lists every audio part of a conversation in message order, with the message it belongs to", () => {
		const wav = "UklGRiQAAABXQVZF";
		const turn = (id: string, startMs: number, user: string, reply: string) =>
			span(id, undefined, startMs, startMs + 1, {
				kind: "llm",
				input: JSON.stringify([{ role: "user", content: [{ type: "input_audio", input_audio: { data: wav + user, format: "wav" } }] }]),
				output: JSON.stringify([{ message: { role: "assistant", audio: { data: wav + reply, transcript: reply } } }]),
			});
		const thread = buildThread([turn("b", 10, "B", "Tomorrow."), turn("a", 0, "A", "Let me check.")]);
		const tracks = audioTracks(thread);
		expect(tracks.map((t) => [t.messageIndex, t.role])).toEqual([
			[0, "user"],
			[1, "assistant"],
			[2, "user"],
			[3, "assistant"],
		]);
		// Images and text-only messages are not tracks.
		expect(
			audioTracks(buildThread([span("c", undefined, 0, 1, { kind: "llm", input: '[{"role":"user","content":"hi"}]', output: "hello" })])),
		).toEqual([]);
	});
});
describe("attachment shapes", () => {
	it("reads an image_url given as a string or as an object", () => {
		const found = spanAttachments(
			span("s", undefined, 0, 1, {
				input: JSON.stringify([
					{ type: "input_image", image_url: "https://example.test/a.png" },
					{ type: "image_url", image_url: { url: "https://example.test/b.png" } },
				]),
			}),
		);
		expect(found.map((a) => a.src)).toEqual(["https://example.test/a.png", "https://example.test/b.png"]);
	});

	it("keeps sibling audio when the message content is empty or text", () => {
		const audio = { data: "UklGRg==", format: "wav", transcript: "hi there" };
		for (const content of [[], "", "spoken reply"]) {
			const call = span("c", undefined, 0, 1, { kind: "llm", output: JSON.stringify([{ role: "assistant", content, audio }]) });
			const [message] = buildThread([call]);
			expect(
				message?.attachments.map((a) => a.contentType),
				JSON.stringify(content),
			).toEqual(["audio/wav"]);
		}
		const silent = span("c", undefined, 0, 1, {
			kind: "llm",
			output: JSON.stringify([{ role: "assistant", content: "", audio: { data: "UklGRg==", format: "wav" } }]),
		});
		expect(buildThread([silent])).toHaveLength(1);
	});

	it("reads OpenInference audio from the flat audio.url and audio.mime_type attributes", () => {
		const found = spanAttachments(
			span("s", undefined, 0, 1, {
				attributes: { "audio.url": "https://example.test/clip", "audio.mime_type": "audio/mpeg" },
			}),
		);
		expect(found.map((a) => [a.src, a.contentType])).toEqual([["https://example.test/clip", "audio/mpeg"]]);
	});

	it("keeps an audio-only WebM or MP4 URL in the audio player when no type is declared", () => {
		const flat = spanAttachments(span("s", undefined, 0, 1, { attributes: { "audio.url": "https://example.test/speech.webm" } }));
		expect(flat.map((a) => a.contentType)).toEqual(["audio/webm"]);
		expect(attachmentTracks(flat)).toHaveLength(1);
		const part = spanAttachments(
			span("p", undefined, 0, 1, { input: JSON.stringify([{ type: "uri", modality: "audio", uri: "https://example.test/speech.mp4" }]) }),
		);
		expect(part.map((a) => a.contentType)).toEqual(["audio/mp4"]);
		expect(attachmentTracks(part)).toHaveLength(1);
		const video = spanAttachments(
			span("v", undefined, 0, 1, { input: JSON.stringify([{ type: "uri", modality: "video", uri: "https://example.test/clip.webm" }]) }),
		);
		expect(video.map((a) => a.contentType)).toEqual(["video/webm"]);
		const declared = spanAttachments(
			span("d", undefined, 0, 1, { attributes: { "audio.url": "https://example.test/speech.webm", "audio.mime_type": "video/webm" } }),
		);
		expect(declared.map((a) => a.contentType)).toEqual(["video/webm"]);
	});

	it("does not read formatted data that is not audio as audio, and keeps looking inside it", () => {
		const found = spanAttachments(
			span("s", undefined, 0, 1, {
				metadata: { data: "YSxi", format: "csv", image: { url: "https://example.test/chart.png" } },
			}),
		);
		expect(found.map((a) => a.contentType)).toEqual(["image/png"]);
	});
});

describe("view helpers", () => {
	it("says whether a message list reads every item it holds", () => {
		expect(isCompleteMessageList(JSON.stringify([{ role: "user", content: "hi" }]))).toBe(true);
		// An assistant turn that only calls a tool has no text: shown as messages it would be lost.
		expect(
			isCompleteMessageList(
				JSON.stringify([
					{ role: "user", content: "hi" },
					{ role: "assistant", content: null, tool_calls: [{ id: "c1" }] },
				]),
			),
		).toBe(false);
		expect(isCompleteMessageList("plain text")).toBe(false);
	});

	it("treats a message whose tool calls or parts the parsed view cannot show as incomplete", () => {
		// Text beside tool calls: the text is shown, the calls would be hidden.
		expect(
			isCompleteMessageList(
				JSON.stringify([
					{ role: "user", content: "weather in Oslo?" },
					{ role: "assistant", content: "Checking.", tool_calls: [{ id: "c1", type: "function", function: { name: "weather" } }] },
				]),
			),
		).toBe(false);
		expect(
			isCompleteMessageList(
				JSON.stringify([{ role: "assistant", content: "Checking.", function_call: { name: "weather", arguments: "{}" } }]),
			),
		).toBe(false);
		// A content part that is neither text nor a file (an Anthropic tool_use block).
		expect(
			isCompleteMessageList(
				JSON.stringify([
					{
						role: "assistant",
						content: [
							{ type: "text", text: "Checking." },
							{ type: "tool_use", id: "t1", name: "weather", input: {} },
						],
					},
				]),
			),
		).toBe(false);
		// Text and file parts, an empty tool_calls list and chat completion choices stay complete.
		expect(
			isCompleteMessageList(
				JSON.stringify([
					{
						role: "user",
						content: [
							{ type: "text", text: "what is this?" },
							{ type: "image_url", image_url: { url: "https://example.test/a.png" } },
						],
					},
					{ role: "assistant", content: "A fox.", tool_calls: [] },
				]),
			),
		).toBe(true);
		expect(
			isCompleteMessageList(
				JSON.stringify({ choices: [{ index: 0, message: { role: "assistant", content: "hi" }, finish_reason: "stop" }] }),
			),
		).toBe(true);
	});

	it("keeps a conversation's place when tracks are appended and starts over for a different one", () => {
		expect(continuesConversation(["a", "b"], ["a", "b", "c"])).toBe(true);
		expect(continuesConversation(["a", "b"], ["a", "b"])).toBe(true);
		expect(continuesConversation([], ["a"])).toBe(false);
		expect(continuesConversation(["a", "b"], ["a", "c"])).toBe(false);
		expect(continuesConversation(["a", "b"], ["a"])).toBe(false);
	});

	it("tells a project's missing traffic apart from no traffic", () => {
		const row = (key: string, traces: number) => ({
			key,
			trace_count: traces,
			total_tokens: traces * 10,
			total_cost: traces / 100,
			error_trace_count: 0,
			llm_span_count: 0,
			linked_span_count: 0,
		});
		const stats = { by_project: [row("a", 3)] };
		expect(projectTraffic("a", undefined, { isLoading: true, isError: false })).toEqual({ state: "loading" });
		// A failed request is not zero traffic.
		expect(projectTraffic("a", undefined, { isLoading: false, isError: true })).toEqual({ state: "unavailable" });
		expect(projectTraffic("a", stats, { isLoading: false, isError: false })).toEqual({ state: "known", traces: 3, tokens: 30, cost: 0.03 });
		expect(projectTraffic("b", stats, { isLoading: false, isError: false })).toEqual({ state: "known", traces: 0, tokens: 0, cost: 0 });
		// A refetch that failed after an earlier answer is unavailable too, never the old numbers.
		expect(projectTraffic("a", stats, { isLoading: false, isError: true })).toEqual({ state: "unavailable" });
		expect(projectTraffic("b", stats, { isLoading: false, isError: true })).toEqual({ state: "unavailable" });
		// The breakdown lists the busiest 100 projects: one it leaves out has unknown traffic.
		const full = { by_project: Array.from({ length: 100 }, (_, i) => row(`p${i}`, 200 - i)) };
		expect(projectTraffic("p5", full, { isLoading: false, isError: false })).toMatchObject({ state: "known", traces: 195 });
		expect(projectTraffic("quiet", full, { isLoading: false, isError: false })).toEqual({ state: "unavailable" });
		expect(projectTraffic("b", { by_project: null }, { isLoading: false, isError: false })).toMatchObject({ state: "known", traces: 0 });
	});

	it("clears a draft only when it still holds what was submitted", () => {
		expect(clearIfUnchanged("great answer", "great answer")).toBe("");
		expect(clearIfUnchanged("next comment", "great answer")).toBe("next comment");
	});

	it("allows deleting only the trace that was asked for", () => {
		const loaded = { project_id: "p1", trace_id: "t-a" };
		expect(deletableTrace(loaded, "p1", "t-a")).toBe(true);
		expect(deletableTrace(loaded, "p1", "t-b")).toBe(false);
		expect(deletableTrace(loaded, "p2", "t-a")).toBe(false);
		expect(deletableTrace(undefined, "p1", "t-a")).toBe(false);
	});

	it("tells the same trace id in two projects apart when stepping through a list", () => {
		const rows = [
			{ project: "a", trace: "t", span: "" },
			{ project: "b", trace: "t", span: "" },
		];
		expect(navigationIndex(rows, { project: "b", trace: "t", span: "", bySpan: false })).toBe(1);
		expect(navigationIndex(rows, { project: "a", trace: "t", span: "", bySpan: false })).toBe(0);
		expect(navigationIndex(rows, { project: "", trace: "t", span: "", bySpan: false })).toBe(0);
	});
});