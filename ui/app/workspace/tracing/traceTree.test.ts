import type { TraceSpan } from "@/lib/types/traces";
import { describe, expect, it } from "vitest";
import {
	buildThread,
	buildTraceTree,
	pageOffsets,
	paginationForSort,
	rowIndent,
	shouldPollTrace,
	spanAttachments,
	spanUsage,
	storedPageSize,
	TIMELINE_MAX_INDENT_DEPTH,
	traceCostState,
	TREE_INDENT_PX,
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
describe("pageOffsets", () => {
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
				// OpenInference flattened image message, rebuilt into an object by the ingest mapper.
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

	it("reads an image part's URL as an image when the URL has no file extension", () => {
		const found = spanAttachments(
			span("i", undefined, 0, 1, {
				input: JSON.stringify([{ role: "user", content: [{ type: "image_url", image_url: { url: "https://example.com/image?id=123" } }] }]),
			}),
		);
		expect(found.map((a) => [a.kind, a.contentType, a.src])).toEqual([["url", "image/*", "https://example.com/image?id=123"]]);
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

	it("finds nothing in a plain span", () => {
		expect(spanAttachments(span("b", undefined, 0, 1, { input: '{"q": "hi"}', output: "hello https://example.com" }))).toEqual([]);
	});
});
describe("buildThread attachments", () => {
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

	it("finds the end of a long whitespace run in linear time", () => {
		const text = "a" + " ".repeat(64 * 1024) + "x data:image/png;base64,aGVsbG8=";
		const started = performance.now();
		const [message] = thread(text);
		expect(performance.now() - started).toBeLessThan(1000);
		expect(message.attachments).toHaveLength(1);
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