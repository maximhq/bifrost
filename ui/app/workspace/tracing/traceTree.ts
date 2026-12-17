import type { TraceSpan } from "@/lib/types/traces";

/** One row of the span tree: a span, its depth, and where it sits on the trace's timeline. */
export interface TraceTreeNode {
	span: TraceSpan;
	depth: number;
	children: TraceTreeNode[];
	/** Start offset and width as fractions of the trace's duration, both 0 to 1. */
	offset: number;
	width: number;
	/** True for a span whose parent has not arrived: it is shown at the top level until it does. */
	orphan: boolean;
	/** Tokens and cost of this span and every model call below it, as an agent row in Agent Logs adds them up. */
	subtreeTokens: number;
	subtreeCost: number;
}

export interface TraceTree {
	roots: TraceTreeNode[];
	/** Every node in display order: depth first, siblings by start time. */
	rows: TraceTreeNode[];
	startMs: number;
	durationMs: number;
}

function startOf(span: TraceSpan): number {
	return new Date(span.start_time).getTime();
}

function endOf(span: TraceSpan): number {
	if (span.end_time) return new Date(span.end_time).getTime();
	if (span.duration_ms !== undefined) return startOf(span) + span.duration_ms;
	return startOf(span);
}

/**
 * Builds the span tree of one trace. HTTP client spans are the SDK's transport plumbing under a
 * model call, so they are left out unless showHTTP is set; their children move up to their parent.
 * A span that names a parent the trace does not hold yet is kept, at the top level, so a trace that
 * is still arriving shows everything received so far.
 */
export function buildTraceTree(spans: TraceSpan[], showHTTP = false): TraceTree {
	const byId = new Map(spans.map((span) => [span.span_id, span]));
	// Where a hidden span's children re-attach: the nearest ancestor that is shown.
	const shownParent = (span: TraceSpan): { id: string | undefined; missing: boolean } => {
		let parentId = span.parent_span_id;
		for (let hops = 0; parentId && hops < 64; hops++) {
			const parent = byId.get(parentId);
			if (!parent) return { id: undefined, missing: true };
			if (showHTTP || parent.kind !== "http") return { id: parentId, missing: false };
			parentId = parent.parent_span_id;
		}
		return { id: undefined, missing: false };
	};

	const visible = spans.filter((span) => showHTTP || span.kind !== "http");
	const nodes = new Map<string, TraceTreeNode>();
	for (const span of visible)
		nodes.set(span.span_id, { span, depth: 0, children: [], offset: 0, width: 0, orphan: false, subtreeTokens: 0, subtreeCost: 0 });

	const roots: TraceTreeNode[] = [];
	for (const span of visible) {
		const node = nodes.get(span.span_id)!;
		const parent = shownParent(span);
		const parentNode = parent.id && parent.id !== span.span_id ? nodes.get(parent.id) : undefined;
		if (parentNode) {
			parentNode.children.push(node);
		} else {
			node.orphan = parent.missing;
			roots.push(node);
		}
	}

	const startMs = visible.length > 0 ? Math.min(...visible.map(startOf)) : 0;
	const endMs = visible.length > 0 ? Math.max(...visible.map(endOf)) : 0;
	const durationMs = Math.max(endMs - startMs, 0);
	const byStart = (a: TraceTreeNode, b: TraceTreeNode) => startOf(a.span) - startOf(b.span) || a.span.span_id.localeCompare(b.span.span_id);

	const countsOnce = callCounter(visible);
	const rows: TraceTreeNode[] = [];
	const visit = (node: TraceTreeNode, depth: number, seen: Set<string>) => {
		if (seen.has(node.span.span_id)) return; // a cycle in parent ids must not hang the viewer
		seen.add(node.span.span_id);
		node.depth = depth;
		node.offset = durationMs > 0 ? (startOf(node.span) - startMs) / durationMs : 0;
		node.width = durationMs > 0 ? Math.max(endOf(node.span) - startOf(node.span), 0) / durationMs : 1;
		rows.push(node);
		node.children.sort(byStart);
		// Only model calls carry usage of their own; a parent repeating its children's usage is not added again.
		const counted = countsOnce(node.span);
		node.subtreeTokens = counted?.tokens ?? 0;
		node.subtreeCost = counted?.cost ?? 0;
		for (const child of node.children) {
			visit(child, depth + 1, seen);
			node.subtreeTokens += child.subtreeTokens;
			node.subtreeCost += child.subtreeCost;
		}
	};
	roots.sort(byStart);
	const seen = new Set<string>();
	for (const root of roots) visit(root, 0, seen);
	return { roots, rows, startMs, durationMs };
}

/** How a span ranks to carry a call's usage: the gateway snapshot first, then the most usage. */
function callRank(span: TraceSpan): number {
	if (span.link_snapshot) return 3;
	return (span.total_tokens ? 1 : 0) + (span.cost !== undefined && span.cost !== null ? 1 : 0);
}

/**
 * Decides which spans carry usage, and how much, by the rules the trace rollup uses on the server so
 * a parent row adds up to the trace total. Model calls and linked spans carry usage. Spans that
 * report one provider response id are one call, counted on the best ranked of them (the first on a
 * tie). Without a snapshot, the counted span takes the tokens or cost it lacks from the first span of
 * the call that reports them. A span without a snapshot whose response id a gateway snapshot already
 * lists is part of that call. Returns null for a span that carries none of the trace's usage.
 */
function callCounter(spans: TraceSpan[]): (span: TraceSpan) => { tokens: number; cost?: number } | null {
	const carriesUsage = (span: TraceSpan) => Boolean(span.link_snapshot) || span.kind === "llm" || span.kind === "embedding";
	const countedBy = new Map<string, TraceSpan>();
	const tokensFrom = new Map<string, TraceSpan>();
	const costFrom = new Map<string, TraceSpan>();
	const covered = new Set<string>();
	for (const span of spans) {
		for (const id of span.link_snapshot?.response_ids ?? []) covered.add(id);
		const id = span.provider_response_id;
		if (!id || !carriesUsage(span)) continue;
		const current = countedBy.get(id);
		if (!current || callRank(span) > callRank(current)) countedBy.set(id, span);
		if (span.link_snapshot) continue;
		if (!tokensFrom.has(id) && span.total_tokens) tokensFrom.set(id, span);
		if (!costFrom.has(id) && span.cost !== undefined && span.cost !== null) costFrom.set(id, span);
	}
	return (span) => {
		if (!carriesUsage(span)) return null;
		const own = spanUsage(span);
		const id = span.provider_response_id;
		if (!id) return own;
		if (countedBy.get(id) !== span) return null;
		if (span.link_snapshot) return own;
		if (covered.has(id)) return null;
		return {
			tokens: own.tokens || (tokensFrom.get(id)?.total_tokens ?? 0),
			cost: own.cost ?? costFrom.get(id)?.cost ?? undefined,
		};
	};
}

/** One message of the Thread view. */
export interface ThreadMessage {
	role: string;
	text: string;
	spanId: string;
	/** The model call the message was first seen in: its model and start time. */
	model?: string;
	at: string;
	/** Images, audio and files in the message, shown under its text. */
	attachments: SpanAttachment[];
}

// Message parts that carry a file, not text: OpenAI, Anthropic, OTel GenAI, Vercel AI, OpenInference.
const BINARY_PART_TYPES = new Set([
	"blob",
	"uri",
	"image",
	"image_url",
	"input_image",
	"input_audio",
	"audio",
	"file",
	"input_file",
	"document",
]);

function contentText(content: unknown): string {
	if (typeof content === "string") return withoutEmbeddedFiles(content);
	if (Array.isArray(content)) return content.map(contentText).filter(Boolean).join("\n");
	if (content && typeof content === "object") {
		const record = content as Record<string, unknown>;
		if (typeof record.type === "string" && BINARY_PART_TYPES.has(record.type)) return "";
		for (const key of ["text", "content", "message_content"]) {
			if (key in record) return contentText(record[key]);
		}
	}
	return "";
}

export function messagesOf(value: unknown): { role: string; text: string; content?: unknown }[] {
	let parsed = value;
	if (typeof value === "string") {
		try {
			parsed = JSON.parse(value);
		} catch {
			return [];
		}
	}
	if (parsed && !Array.isArray(parsed) && typeof parsed === "object") {
		const record = parsed as Record<string, unknown>;
		parsed = record.messages ?? record.input ?? record.choices ?? parsed;
	}
	if (!Array.isArray(parsed)) return [];
	const messages: { role: string; text: string; content?: unknown }[] = [];
	for (const item of parsed) {
		if (!item || typeof item !== "object") continue;
		let record = item as Record<string, unknown>;
		if (record.message && typeof record.message === "object") record = record.message as Record<string, unknown>;
		const role = typeof record.role === "string" ? record.role : "";
		// A spoken reply (OpenAI audio output, realtime turns) has no content: its text is the
		// transcript and its file is the audio object.
		const audio = record.audio && typeof record.audio === "object" ? (record.audio as Record<string, unknown>) : undefined;
		const content = record.content ?? record.contents ?? record.parts ?? (audio ? { audio } : undefined);
		const text =
			contentText(record.content ?? record.contents ?? record.parts) || (typeof audio?.transcript === "string" ? audio.transcript : "");
		const hasFile = content !== undefined && content !== null && collectAttachments("", (c) => c.walk(content, "input")).length > 0;
		if (role && (text || hasFile)) messages.push({ role, text, content });
	}
	return messages;
}

/**
 * The conversation a trace holds, read from its model calls in start order. Each call's input
 * repeats the history before it, so only messages not seen yet are added, then the call's reply.
 */
export function buildThread(spans: TraceSpan[]): ThreadMessage[] {
	const calls = spans.filter((span) => span.kind === "llm").sort((a, b) => startOf(a) - startOf(b));
	const thread: ThreadMessage[] = [];
	const seen = new Set<string>();
	const add = (role: string, rawText: string, call: TraceSpan, content?: unknown) => {
		const attachments = content === undefined ? [] : collectAttachments(call.project_id, (c) => c.walk(content, "input"));
		const text = withoutEmbeddedFiles(rawText);
		// JSON keeps each attachment id whole, so a URL holding a comma cannot read as two attachments.
		const key = JSON.stringify([role, text, attachments.map((a) => a.uploadId ?? a.src)]);
		if (seen.has(key)) return;
		seen.add(key);
		thread.push({ role, text, spanId: call.span_id, model: call.link_snapshot?.model || call.model, at: call.start_time, attachments });
	};
	for (const call of calls) {
		for (const message of messagesOf(call.input)) add(message.role, message.text, call, message.content);
		const replies = messagesOf(call.output);
		if (replies.length > 0) {
			for (const reply of replies) add(reply.role || "assistant", reply.text, call, reply.content);
		} else if (call.output && !call.output.trim().startsWith("[") && !call.output.trim().startsWith("{")) {
			add("assistant", call.output, call, call.output);
		}
	}
	return thread;
}

/** What a span counts for: the gateway's figures when it is linked, else the SDK's own. */
export function spanUsage(span: TraceSpan): { tokens: number; cost?: number; estimated: boolean; cachedShare: number; linked: boolean } {
	const linked = span.link_snapshot;
	const prompt = (linked ? linked.prompt_tokens : span.prompt_tokens) ?? 0;
	const cached = (linked ? linked.cached_read_tokens : span.cached_read_tokens) ?? 0;
	return {
		tokens: (linked ? linked.total_tokens : span.total_tokens) ?? 0,
		cost: linked ? linked.cost : span.cost,
		estimated: !linked && Boolean(span.cost_estimated),
		cachedShare: prompt > 0 ? Math.min(cached / prompt, 1) : 0,
		linked: Boolean(linked),
	};
}
/**
 * The experiments list the tracing page reads. The Experiments tab shows the selected projects' page.
 * Any other tab reads it only to tell a gateway with registered experiments from one with nothing, so
 * it asks across every project: a project filter must not hide the navigation of a gateway that has
 * experiments elsewhere.
 */
export function experimentsQueryArgs(view: string, projectIds: string[], offset: number): { projectIds?: string[]; offset?: number } {
	return view === "experiments" ? { projectIds, offset } : {};
}

/**
 * The page size to write once the stored rows-per-page preference loads, or null to leave the URL
 * as it is. A page size the URL names wins over storage, so a shared or reloaded link keeps its page.
 */
export function storedPageSize(state: { hydrated: boolean; limitInUrl: boolean; preference: number; limit: number }): number | null {
	if (!state.hydrated || state.limitInUrl || state.preference === state.limit) return null;
	return state.preference;
}

/** The most rows one page of the trace, span and session lists may ask for; the API answers 400 above it. */
export const MAX_PAGE_SIZE = 500;

/** The page size a URL names, or null when it is not a whole number from 1 to MAX_PAGE_SIZE. */
export function urlPageSize(limit: number | null): number | null {
	return limit !== null && Number.isInteger(limit) && limit > 0 && limit <= MAX_PAGE_SIZE ? limit : null;
}

/**
 * The offsets Previous and Next go to, null where there is no such page. They step from the current
 * offset, which a shared link can set to anything: a rounded page number would repeat or skip rows.
 */
export function pageOffsets(page: { offset: number; limit: number; total: number }): { previous: number | null; next: number | null } {
	// A page size that is not positive has no later page: stepping by it would stay or move backwards.
	const steps = page.limit > 0;
	return {
		previous: page.offset > 0 ? Math.max(0, page.offset - Math.max(page.limit, 1)) : null,
		next: steps && page.offset + page.limit < page.total ? page.offset + page.limit : null,
	};
}

/** The paging after a sort change: a new order starts from its first row. */
export function paginationForSort<T extends { offset: number; sort_by: string; order: "asc" | "desc" }>(
	pagination: T,
	id: string,
	desc: boolean,
): T {
	return { ...pagination, offset: 0, sort_by: id, order: desc ? "desc" : "asc" };
}

/** Pixels a tree row is indented per level. */
export const TREE_INDENT_PX = 16;

/** Levels a timeline row is indented at most, so the bar track and its chevron stay inside the 380px pane. */
export const TIMELINE_MAX_INDENT_DEPTH = 6;

/** Left indentation of a row at this depth. The timeline caps it, since every row also carries the fixed-width bar track. */
export function rowIndent(depth: number, timeline: boolean): number {
	return (timeline ? Math.min(depth, TIMELINE_MAX_INDENT_DEPTH) : depth) * TREE_INDENT_PX;
}

/** How a trace's cost reads: every call priced, some priced (the amount covers only those), or none priced. */
export type TraceCostState = "priced" | "partial" | "unpriced";

export function traceCostState(trace: { cost?: number; unpriced_span_count: number }): TraceCostState {
	if (trace.unpriced_span_count === 0) return "priced";
	// The server sets a cost once any call is priced, also when the amount is zero.
	return trace.cost !== undefined && trace.cost !== null ? "partial" : "unpriced";
}

/**
 * The URL change for switching tabs. It starts the view clean: it drops what a session or experiment
 * drill-down set and any open trace, and resets paging and sort to their defaults (null). Sidebar
 * filters and the time window are not named, so they stay, since they are visible and shared.
 */
export function tabSwitchParams(view: string) {
	return {
		view,
		session_id: null,
		experiment: null,
		trace_id: null,
		project: null,
		trace: null,
		span: null,
		offset: 0,
		sort_by: null,
		order: null,
	};
}

/** What a file can be shown as. Any type other than image, audio and video is a file. */
export type AttachmentMedia = "image" | "audio" | "video" | "file";

/** A file a span refers to: uploaded to Bifrost, inline as base64, or at an outside URL. */
export interface SpanAttachment {
	kind: "upload" | "inline" | "url";
	field: "input" | "output" | "expected" | "metadata" | "attributes";
	/** The filename the SDK sent, empty when it sent none: the UI then names the file by media and position. */
	name: string;
	media: AttachmentMedia;
	/** 1-based place of the file among the attachments found together. */
	position: number;
	contentType: string;
	/** The id under /api/traces/uploads, for kind "upload". */
	uploadId?: string;
	/** A data: URL for kind "inline", the outside URL for kind "url". */
	src?: string;
}

const LANGFUSE_MEDIA = /@@@langfuseMedia:type=([^|@]+)\|id=([^|@]+)\|source=[^@]+@@@/g;
// A base64 data URL; media-type parameters such as charset may sit between the type and ";base64".
const DATA_URL_PATTERN = String.raw`data:([\w.+-]+\/[\w.+-]+)(?:;[\w.+-]+=[^;,\s]+)*;base64,[A-Za-z0-9+/=]+`;
const DATA_URL = new RegExp(DATA_URL_PATTERN, "g");
// An http or https URL. URI schemes are case-insensitive.
const HTTP_URL = /^https?:\/\//i;
const EMBEDDED_FILE = new RegExp(`${DATA_URL.source}|${LANGFUSE_MEDIA.source}`, "g");
const EXTENSION_TYPES: Record<string, string> = {
	png: "image/png",
	jpg: "image/jpeg",
	jpeg: "image/jpeg",
	gif: "image/gif",
	webp: "image/webp",
	mp3: "audio/mpeg",
	wav: "audio/wav",
	ogg: "audio/ogg",
	mp4: "video/mp4",
	webm: "video/webm",
	pdf: "application/pdf",
};

function typeFromURL(url: string): string {
	const extension = url.split(/[?#]/)[0].split(".").pop()?.toLowerCase() ?? "";
	return Object.hasOwn(EXTENSION_TYPES, extension) ? EXTENSION_TYPES[extension] : "";
}

// trailingSpaceStart is where the whitespace that ends text begins. It scans back from the end: a
// trailing-whitespace regex retries from every start inside a long run and takes quadratic time.
function trailingSpaceStart(text: string): number {
	let end = text.length;
	while (end > 0 && /\s/.test(text[end - 1])) end--;
	return end;
}

/**
 * Message text without the base64 data URLs and Langfuse media tokens in it: the thread shows
 * those as the message's attachments, so the text keeps only the words around them. Text with
 * neither is returned as written. Where a file is removed, the spaces around it close up to one
 * space, or to the line breaks they held (at most one blank line); the rest keeps its spacing.
 */
function withoutEmbeddedFiles(text: string): string {
	const pieces: string[] = [];
	let last = 0;
	for (const match of text.matchAll(EMBEDDED_FILE)) {
		pieces.push(text.slice(last, match.index));
		last = match.index + match[0].length;
	}
	if (pieces.length === 0) return text;
	pieces.push(text.slice(last));
	let out = "";
	let gap = "";
	pieces.forEach((piece, i) => {
		const lead = i > 0 ? /^\s*/.exec(piece)![0] : "";
		// The trailing space is read after the leading one, so a piece of only space counts once.
		const rest = piece.slice(lead.length);
		const trail = i < pieces.length - 1 ? rest.slice(trailingSpaceStart(rest)) : "";
		const words = rest.slice(0, rest.length - trail.length);
		gap += lead;
		if (words) {
			const breaks = gap.split("\n").length - 1;
			if (out) out += breaks > 0 ? "\n".repeat(Math.min(breaks, 2)) : " ";
			out += words;
			gap = "";
		}
		gap += trail;
	});
	return out;
}

// The upload id Bifrost gives a Braintrust attachment key in a project: see braintrustAttachmentID
// on the server. Letters, digits and "-" stay; every other UTF-8 byte becomes "_" and two hex digits.
function braintrustUploadId(projectId: string, key: string): string {
	const part = (value: string) =>
		Array.from(new TextEncoder().encode(value), (byte) => {
			const char = String.fromCharCode(byte);
			return /[a-zA-Z0-9-]/.test(char) ? char : "_" + byte.toString(16).padStart(2, "0");
		}).join("");
	return "bt-" + part(projectId) + "." + part(key);
}

function decode(value: string): unknown {
	const trimmed = value.trim();
	if (!trimmed.startsWith("{") && !trimmed.startsWith("[")) return value;
	try {
		return JSON.parse(trimmed);
	} catch {
		return value;
	}
}

/**
 * Every attachment in a span's input, output, expected value and metadata, in the forms the SDKs send:
 * Braintrust attachment and external-attachment references, Langfuse media tokens, base64 data URLs
 * (OpenAI and OpenInference images), Anthropic base64 sources, and OTel GenAI blob and uri parts.
 */
export function spanAttachments(span: TraceSpan): SpanAttachment[] {
	return collectAttachments(span.project_id, (c) => {
		c.walk(span.input, "input");
		c.walk(span.output, "output");
		c.walk(span.expected, "expected");
		c.walk(span.metadata, "metadata");
		// OpenInference puts a call's audio in the audio.url and audio.mime_type attributes.
		c.walk(span.attributes, "attributes");
	});
}

interface AttachmentCollector {
	walk: (value: unknown, field: SpanAttachment["field"]) => void;
}

/** Runs fill over a fresh collector and returns what it found, each attachment once. */
function collectAttachments(projectId: string, fill: (collector: AttachmentCollector) => void): SpanAttachment[] {
	const found: SpanAttachment[] = [];
	const seen = new Set<string>();
	const add = (attachment: Omit<SpanAttachment, "media" | "position" | "name"> & { name?: string }) => {
		const id = attachment.uploadId ?? attachment.src ?? "";
		if (!id || seen.has(id)) return;
		seen.add(id);
		const media = attachment.contentType.split("/")[0].toLowerCase();
		found.push({
			...attachment,
			name: attachment.name ?? "",
			media: media === "image" || media === "audio" || media === "video" ? media : "file",
			position: found.length + 1,
		});
	};

	const scanText = (text: string, field: SpanAttachment["field"]) => {
		for (const match of text.matchAll(LANGFUSE_MEDIA)) {
			// Stored per project: see langfuseUploadID on the server.
			add({ kind: "upload", field, contentType: match[1], uploadId: `lf-${projectId}-${match[2]}` });
		}
		for (const match of text.matchAll(DATA_URL)) {
			add({ kind: "inline", field, contentType: match[1], src: match[0] });
		}
	};

	const walk = (value: unknown, field: SpanAttachment["field"], depth: number): void => {
		if (depth > 12 || value === null || value === undefined) return;
		if (typeof value === "string") {
			const decoded = decode(value);
			if (decoded !== value) walk(decoded, field, depth + 1);
			else scanText(value, field);
			return;
		}
		if (Array.isArray(value)) {
			value.forEach((item) => walk(item, field, depth + 1));
			return;
		}
		if (typeof value !== "object") return;
		const node = value as Record<string, unknown>;
		const str = (key: string) => (typeof node[key] === "string" ? (node[key] as string) : "");
		const declaredType = str("content_type") || str("mime_type") || str("media_type") || str("contentType");
		if (node.type === "braintrust_attachment" && str("key")) {
			const contentType = declaredType || "application/octet-stream";
			add({
				kind: "upload",
				field,
				contentType,
				uploadId: braintrustUploadId(projectId, str("key")),
				name: str("filename"),
			});
			return;
		}
		// Only an http(s) URL is shown as a link; any other scheme falls through and is dropped.
		if (node.type === "external_attachment" && HTTP_URL.test(str("url"))) {
			const contentType = declaredType || typeFromURL(str("url"));
			add({ kind: "url", field, contentType, src: str("url"), name: str("filename") });
			return;
		}
		// A Responses input_file part can point at a file by URL.
		const fileURL = node.type === "input_file" ? str("file_url") : "";
		if (HTTP_URL.test(fileURL)) {
			add({
				kind: "url",
				field,
				contentType: declaredType || typeFromURL(fileURL) || "application/octet-stream",
				src: fileURL,
				name: str("filename"),
			});
			return;
		}
		// A Responses input_file part can carry the file inline as a data URL, with its name beside it.
		const fileData = node.type === "input_file" ? str("file_data") : "";
		const inlineFile = new RegExp(`^${DATA_URL_PATTERN}$`).exec(fileData);
		if (inlineFile) {
			add({ kind: "inline", field, contentType: declaredType || inlineFile[1], src: fileData, name: str("filename") });
			return;
		}
		// OTel GenAI blob part and Anthropic base64 source: bytes inline with their type.
		const base64 = node.type === "blob" ? str("content") : node.type === "base64" ? str("data") : "";
		// An OTel part may name only its modality, so fall back to it rather than dropping the bytes.
		const modality = str("modality");
		const partType = declaredType || (modality ? `${modality}/*` : "");
		if (base64 && (declaredType || node.type === "blob")) {
			const contentType = partType || "application/octet-stream";
			add({
				kind: "inline",
				field,
				contentType,
				src: `data:${contentType};base64,${base64}`,
			});
			return;
		}
		// OpenAI audio: an input_audio part {data, format} and a spoken reply {data, transcript}.
		if (str("data") && (str("format") || "transcript" in node)) {
			const format = str("format") || "wav";
			const contentType = format === "mp3" ? "audio/mpeg" : `audio/${format}`;
			add({ kind: "inline", field, contentType, src: `data:${contentType};base64,${str("data")}` });
			return;
		}
		// A generated image returned as base64 (image generation and edits).
		if (str("b64_json")) {
			const contentType = `image/${str("output_format") || "png"}`;
			add({ kind: "inline", field, contentType, src: `data:${contentType};base64,${str("b64_json")}` });
			return;
		}
		// A Chat Completions image part names its type on the part, so its URL needs no file extension.
		const imagePart = node.image_url;
		// A Responses input_image part holds its URL as a string.
		if (node.type === "input_image" && typeof imagePart === "string" && HTTP_URL.test(imagePart)) {
			add({ kind: "url", field, contentType: typeFromURL(imagePart) || "image/*", src: imagePart });
		}
		if (imagePart && typeof imagePart === "object" && !Array.isArray(imagePart)) {
			const url = (imagePart as Record<string, unknown>).url;
			if (typeof url === "string" && HTTP_URL.test(url)) {
				add({ kind: "url", field, contentType: typeFromURL(url) || "image/*", src: url });
			}
		}
		// An Anthropic image block names its type on the block, with the URL in its source, so the URL
		// needs no file extension either.
		const source = node.source;
		if (node.type === "image" && source && typeof source === "object" && !Array.isArray(source)) {
			const record = source as Record<string, unknown>;
			const url = record.type === "url" ? record.url : undefined;
			if (typeof url === "string" && HTTP_URL.test(url)) {
				add({ kind: "url", field, contentType: typeFromURL(url) || "image/*", src: url });
			}
		}
		// An Anthropic document block holds its URL in its source, which needs no file extension.
		if (node.type === "document" && source && typeof source === "object" && !Array.isArray(source)) {
			const record = source as Record<string, unknown>;
			const url = record.type === "url" ? record.url : undefined;
			if (typeof url === "string" && HTTP_URL.test(url)) {
				add({ kind: "url", field, contentType: declaredType || typeFromURL(url) || "application/pdf", src: url, name: str("title") });
			}
		}
		// A URL in a field that names a file: OTel uri parts, image_url, OpenInference image.url.
		for (const key of ["uri", "url"]) {
			const url = str(key);
			if (HTTP_URL.test(url)) {
				const contentType = declaredType || typeFromURL(url) || (node.type === "uri" ? partType : "");
				if (contentType) add({ kind: "url", field, contentType, src: url, name: str("filename") });
			}
		}
		for (const child of Object.values(node)) walk(child, field, depth + 1);
	};

	fill({ walk: (value, field) => walk(value, field, 0) });
	return found;
}
/** How long after its last change a finished trace is still polled: gateway links and prices land late. */
const TRACE_SETTLE_MS = 120_000;

/**
 * Whether an open trace sheet should keep refetching. A trace is polled while it loads, while it is
 * still arriving, and for two minutes after its last change. After that it has settled, and
 * refetching it (every span, images included) on a timer only costs the server and the browser.
 * The gateway stamps updated_at with its own clock, so the age is taken on that clock: offsetMs is
 * how far the gateway's clock is ahead of the browser's (serverClockOffset in lib/utils/date).
 */
export function shouldPollTrace(trace: { in_progress: boolean; updated_at?: string } | undefined, nowMs: number, offsetMs = 0): boolean {
	if (!trace || trace.in_progress) return true;
	if (!trace.updated_at) return false;
	return nowMs + offsetMs - new Date(trace.updated_at).getTime() < TRACE_SETTLE_MS;
}