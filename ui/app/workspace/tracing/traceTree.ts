import type { TraceBreakdownRow, TraceSpan } from "@/lib/types/traces";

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
	const parentOf = new Map<TraceTreeNode, TraceTreeNode>();
	for (const span of visible) {
		const node = nodes.get(span.span_id)!;
		const parent = shownParent(span);
		const parentNode = parent.id && parent.id !== span.span_id ? nodes.get(parent.id) : undefined;
		if (parentNode) {
			parentNode.children.push(node);
			parentOf.set(node, parentNode);
		} else {
			node.orphan = parent.missing;
			roots.push(node);
		}
	}

	const startMs = visible.length > 0 ? Math.min(...visible.map(startOf)) : 0;
	const endMs = visible.length > 0 ? Math.max(...visible.map(endOf)) : 0;
	const durationMs = Math.max(endMs - startMs, 0);
	const byStart = (a: TraceTreeNode, b: TraceTreeNode) => startOf(a.span) - startOf(b.span) || a.span.span_id.localeCompare(b.span.span_id);

	// Spans whose parent ids form a cycle are reached from no root. Following parent links finds each
	// cycle; the earliest span on it loses its parent edge and becomes a root, so the cycle is shown
	// and the tree has none. Spans that hang under a cycle stay under their parents.
	const settled = new Set<TraceTreeNode>();
	for (const start of nodes.values()) {
		const path: TraceTreeNode[] = [];
		const onPath = new Set<TraceTreeNode>();
		for (let node: TraceTreeNode | undefined = start; node && !settled.has(node); node = parentOf.get(node)) {
			if (onPath.has(node)) {
				const cycle = path.slice(path.indexOf(node)).sort(byStart);
				const head = cycle[0];
				const parent = parentOf.get(head)!;
				parent.children = parent.children.filter((child) => child !== head);
				parentOf.delete(head);
				roots.push(head);
				break;
			}
			onPath.add(node);
			path.push(node);
		}
		for (const node of path) settled.add(node);
	}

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

/**
 * The message list a payload holds: the list itself, the list under messages, input or choices, or
 * one message object sent alone, read as a list of one.
 */
function messageListOf(parsed: unknown): unknown {
	if (!parsed || Array.isArray(parsed) || typeof parsed !== "object") return parsed;
	const record = parsed as Record<string, unknown>;
	const list = record.messages ?? record.input ?? record.choices;
	if (list !== undefined) return list;
	const isMessage = typeof record.role === "string" || (!!record.message && typeof record.message === "object");
	return isMessage ? [record] : parsed;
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
	parsed = messageListOf(parsed);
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
		const base = record.content ?? record.contents ?? record.parts;
		// Sibling audio is kept beside whatever content the message has, empty or text.
		const content = audio ? (base === undefined || base === null ? { audio } : [base, { audio }]) : base;
		const text = contentText(base) || (typeof audio?.transcript === "string" ? audio.transcript : "");
		// String content can be a file too: a data URL or a Langfuse media token.
		const hasFile = content !== undefined && content !== null && collectAttachments("", (c) => c.walk(content, "input")).length > 0;
		if (role && (text || hasFile)) messages.push({ role, text, content });
	}
	return messages;
}

// Content parts the parsed view shows as text.
const TEXT_PART_TYPES = new Set(["text", "input_text", "output_text"]);

/** Whether the parsed view shows a content part: text, or a file it lists as an attachment. */
function isShownPart(part: unknown): boolean {
	if (typeof part === "string") return true;
	if (!part || typeof part !== "object") return false;
	const type = (part as Record<string, unknown>).type;
	if (typeof type !== "string") return "text" in part;
	return TEXT_PART_TYPES.has(type) || BINARY_PART_TYPES.has(type);
}

/** Whether the parsed view shows every field of one message: no tool calls and no part it cannot show. */
function isFullyShownMessage(item: unknown): boolean {
	if (!item || typeof item !== "object") return false;
	let record = item as Record<string, unknown>;
	if (record.message && typeof record.message === "object") record = record.message as Record<string, unknown>;
	if (Array.isArray(record.tool_calls) ? record.tool_calls.length > 0 : record.tool_calls) return false;
	if (record.function_call) return false;
	const content = record.content ?? record.contents ?? record.parts;
	return !Array.isArray(content) || content.every(isShownPart);
}

/**
 * Whether messagesOf reads every item of a message list in full. A turn it skips (an assistant turn
 * that only calls a tool), tool calls beside a turn's text, or a part it cannot show mean the parsed
 * view alone would hide part of the payload.
 */
export function isCompleteMessageList(value: unknown): boolean {
	let parsed = value;
	if (typeof value === "string") {
		try {
			parsed = JSON.parse(value);
		} catch {
			return false;
		}
	}
	parsed = messageListOf(parsed);
	return Array.isArray(parsed) && parsed.length > 0 && messagesOf(value).length === parsed.length && parsed.every(isFullyShownMessage);
}

/**
 * The conversation a trace holds, read from its model calls in start order. Each call's input
 * repeats the history before it, so only messages not seen yet are added, then the call's reply.
 */
export function buildThread(spans: TraceSpan[]): ThreadMessage[] {
	const calls = spans.filter((span) => span.kind === "llm").sort((a, b) => startOf(a) - startOf(b));
	const thread: ThreadMessage[] = [];
	// A message is history when this call has repeated it no more times than the thread already
	// holds it. Counting occurrences, not unique texts, keeps a turn sent again later ("hi" twice).
	const inThread = new Map<string, number>();
	let inCall = new Map<string, number>();
	const add = (role: string, rawText: string, call: TraceSpan, content?: unknown) => {
		const attachments = content === undefined ? [] : collectAttachments(call.project_id, (c) => c.walk(content, "input"));
		const text = withoutEmbeddedFiles(rawText);
		// JSON keeps each attachment id whole, so a URL holding a comma cannot read as two attachments.
		const key = JSON.stringify([role, text, attachments.map((a) => a.uploadId ?? a.src)]);
		const occurrence = (inCall.get(key) ?? 0) + 1;
		inCall.set(key, occurrence);
		if (occurrence <= (inThread.get(key) ?? 0)) return;
		inThread.set(key, occurrence);
		thread.push({ role, text, spanId: call.span_id, model: call.link_snapshot?.model || call.model, at: call.start_time, attachments });
	};
	for (const call of calls) {
		inCall = new Map();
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
 * The URL change for switching tabs. It starts the view clean: it drops the experiment drill-down and
 * any open trace, and resets paging and sort to their defaults (null). Sidebar filters (the session
 * id and trace id among them) and the time window are not named, so they stay, since they are
 * visible and shared.
 */
export function tabSwitchParams(view: string) {
	return {
		view,
		experiment: null,
		project: null,
		trace: null,
		span: null,
		offset: 0,
		sort_by: null,
		order: null,
	};
}

/**
 * The URL change for opening a project's traces from the sidebar. Another project's traces drop
 * the session, trace and experiment the list was scoped to, and paging starts over.
 */
export function viewTracesParams(projectId: string) {
	return { view: "traces", project_ids: [projectId], session_id: null, trace_id: null, experiment: null, offset: 0 };
}

/** What a file can be shown as. Any type other than image, audio and video is a file. */
export type AttachmentMedia = "image" | "audio" | "video" | "file";

/** A file a span refers to: uploaded to Bifrost, inline as base64, or at an outside URL. */
export interface SpanAttachment {
	kind: "upload" | "inline" | "url";
	field: "input" | "output" | "expected" | "metadata" | "attributes";
	/** The role of the message the file was found in, when the payload names one. */
	role?: string;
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

// The formats OpenAI audio parts carry. An object with data and some other format is not audio.
const AUDIO_FORMATS = new Set(["wav", "mp3", "flac", "opus", "aac", "ogg", "webm", "m4a", "pcm16", "pcm", "g711_ulaw", "g711_alaw"]);

// The sample format OpenAI sends PCM audio in: 16-bit little-endian mono at 24 kHz.
const PCM_SAMPLE_RATE = 24000;

/** The first bytes of base64 data, enough to read a file signature. */
function leadingBytes(base64: string): number[] {
	try {
		return Array.from(atob(base64.slice(0, 24)), (c) => c.charCodeAt(0));
	} catch {
		return [];
	}
}

function startsWith(bytes: number[], signature: number[], at = 0): boolean {
	return signature.every((byte, i) => bytes[at + i] === byte);
}

const ascii = (text: string) => Array.from(text, (c) => c.charCodeAt(0));

/**
 * Whether bytes open with an MPEG audio frame header: the 11 sync bits, then a version, layer,
 * bitrate and sample rate that are not reserved. The sync bits alone also open raw PCM samples.
 */
function isMpegFrameHeader(bytes: number[]): boolean {
	if (bytes.length < 4 || bytes[0] !== 0xff || (bytes[1] & 0xe0) !== 0xe0) return false;
	const version = (bytes[1] >> 3) & 3;
	const layer = (bytes[1] >> 1) & 3;
	const bitrate = bytes[2] >> 4;
	const sampleRate = (bytes[2] >> 2) & 3;
	return version !== 1 && layer !== 0 && bitrate !== 0 && bitrate !== 15 && sampleRate !== 3;
}

/** Whether bytes open with an ADTS header, the framing of AAC audio: the 12 sync bits, layer 00 and a defined sampling rate. */
function isAdtsFrameHeader(bytes: number[]): boolean {
	return bytes.length >= 3 && bytes[0] === 0xff && (bytes[1] & 0xf6) === 0xf0 && ((bytes[2] >> 2) & 0xf) <= 12;
}

/** The media type base64 data's own signature names, or "" when it has none this reads. */
function sniffType(base64: string): string {
	const bytes = leadingBytes(base64);
	if (startsWith(bytes, ascii("RIFF"))) {
		if (startsWith(bytes, ascii("WAVE"), 8)) return "audio/wav";
		if (startsWith(bytes, ascii("WEBP"), 8)) return "image/webp";
		return "";
	}
	if (startsWith(bytes, [0xff, 0xd8, 0xff])) return "image/jpeg";
	if (startsWith(bytes, [0x89, 0x50, 0x4e, 0x47])) return "image/png";
	if (startsWith(bytes, ascii("GIF8"))) return "image/gif";
	if (isAdtsFrameHeader(bytes)) return "audio/aac";
	if (startsWith(bytes, ascii("ID3")) || isMpegFrameHeader(bytes)) return "audio/mpeg";
	if (startsWith(bytes, ascii("OggS"))) return "audio/ogg";
	if (startsWith(bytes, ascii("fLaC"))) return "audio/flac";
	return "";
}

/**
 * Base64 samples wrapped in a 44-byte WAV header so a browser audio element can play them. The
 * format tag is 1 for linear PCM, 6 for A-law and 7 for mu-law; the samples are kept unchanged.
 */
function samplesToWav(base64: string, formatTag: number, sampleRate: number, bytesPerSample: number): string {
	let samples: string;
	try {
		samples = atob(base64);
	} catch {
		return base64;
	}
	const header = new DataView(new ArrayBuffer(44));
	const text = (at: number, value: string) => ascii(value).forEach((byte, i) => header.setUint8(at + i, byte));
	text(0, "RIFF");
	header.setUint32(4, 36 + samples.length, true);
	text(8, "WAVE");
	text(12, "fmt ");
	header.setUint32(16, 16, true);
	header.setUint16(20, formatTag, true);
	header.setUint16(22, 1, true); // mono
	header.setUint32(24, sampleRate, true);
	header.setUint32(28, sampleRate * bytesPerSample, true);
	header.setUint16(32, bytesPerSample, true);
	header.setUint16(34, bytesPerSample * 8, true);
	text(36, "data");
	header.setUint32(40, samples.length, true);
	let headerText = "";
	for (let i = 0; i < 44; i++) headerText += String.fromCharCode(header.getUint8(i));
	return btoa(headerText + samples);
}

/** Raw 16-bit PCM samples, as base64, wrapped in a WAV header so a browser audio element can play them. */
function pcm16ToWav(base64: string): string {
	return samplesToWav(base64, 1, PCM_SAMPLE_RATE, 2);
}

/** G.711 telephony samples (8 kHz, 8-bit mu-law or A-law), as base64, wrapped in a WAV header. */
function g711ToWav(base64: string, format: "g711_ulaw" | "g711_alaw"): string {
	return samplesToWav(base64, format === "g711_ulaw" ? 7 : 6, 8000, 1);
}

/**
 * The type and base64 bytes an OpenAI audio part plays as. PCM, named or (in a streamed reply, which
 * drops the requested format) recognised by carrying no container signature, gets a WAV header.
 */
function playableAudio(data: string, format: string): { contentType: string; data: string } {
	if (format === "pcm16" || format === "pcm") return { contentType: "audio/wav", data: pcm16ToWav(data) };
	if (format === "g711_ulaw" || format === "g711_alaw") return { contentType: "audio/wav", data: g711ToWav(data, format) };
	if (format) return { contentType: format === "mp3" ? "audio/mpeg" : format === "m4a" ? "audio/mp4" : `audio/${format}`, data };
	const sniffed = sniffType(data);
	if (sniffed.startsWith("audio/")) return { contentType: sniffed, data };
	return { contentType: "audio/wav", data: pcm16ToWav(data) };
}

/** A container extension that holds video or audio, read as audio where the part says it is audio. */
function audioTypeFromURL(url: string): string {
	const type = typeFromURL(url);
	return type === "video/webm" || type === "video/mp4" ? type.replace("video/", "audio/") : type;
}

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

/** An attachment as a walk finds it: the collector numbers it, names it and reads its media. */
type FoundAttachment = Omit<SpanAttachment, "media" | "position" | "name"> & { name?: string };

interface AttachmentCollector {
	walk: (value: unknown, field: SpanAttachment["field"]) => void;
}

/** Runs fill over a fresh collector and returns what it found, each attachment once. */
function collectAttachments(projectId: string, fill: (collector: AttachmentCollector) => void): SpanAttachment[] {
	const found: SpanAttachment[] = [];
	const seen = new Set<string>();
	const addFound = (attachment: FoundAttachment) => {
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

	const scanText = (text: string, field: SpanAttachment["field"], role: string | undefined) => {
		const add = (attachment: FoundAttachment) => addFound(role ? { ...attachment, role } : attachment);
		for (const match of text.matchAll(LANGFUSE_MEDIA)) {
			// Stored per project: see langfuseUploadID on the server.
			add({ kind: "upload", field, contentType: match[1], uploadId: `lf-${projectId}-${match[2]}` });
		}
		for (const match of text.matchAll(DATA_URL)) {
			add({ kind: "inline", field, contentType: match[1], src: match[0] });
		}
	};

	// What a node inherits from the objects above it: the role of its message, and the output_format an
	// image response gives beside its data list rather than in each item.
	interface Context {
		role?: string;
		imageFormat?: string;
	}
	const walk = (value: unknown, field: SpanAttachment["field"], depth: number, context: Context): void => {
		if (depth > 12 || value === null || value === undefined) return;
		if (typeof value === "string") {
			const decoded = decode(value);
			if (decoded !== value) walk(decoded, field, depth + 1, context);
			else scanText(value, field, context.role);
			return;
		}
		if (Array.isArray(value)) {
			value.forEach((item) => walk(item, field, depth + 1, context));
			return;
		}
		if (typeof value !== "object") return;
		const node = value as Record<string, unknown>;
		const str = (key: string) => (typeof node[key] === "string" ? (node[key] as string) : "");
		if (str("role")) context = { ...context, role: str("role") };
		if (str("output_format")) context = { ...context, imageFormat: str("output_format") };
		const role = context.role;
		const add = (attachment: FoundAttachment) => addFound(role ? { ...attachment, role } : attachment);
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
		// OpenAI audio: an input_audio part {data, format} and a spoken reply {data, transcript}. Other
		// objects with data and format (a CSV export, say) are not audio and are walked on.
		if (str("data") && ("transcript" in node || AUDIO_FORMATS.has(str("format")))) {
			// Some SDKs log the audio as a data URL already: it plays as it is.
			if (str("data").startsWith("data:")) {
				const dataURL = str("data");
				const declared = dataURL.slice(5).split(/[;,]/)[0];
				add({ kind: "inline", field, contentType: declared || "audio/*", src: dataURL });
				return;
			}
			const audio = playableAudio(str("data"), str("format"));
			add({ kind: "inline", field, contentType: audio.contentType, src: `data:${audio.contentType};base64,${audio.data}` });
			return;
		}
		// OpenInference keeps a call's audio in flat attributes: audio.url and audio.mime_type.
		const flatAudio = str("audio.url");
		if (flatAudio) {
			const contentType = str("audio.mime_type") || audioTypeFromURL(flatAudio) || "audio/*";
			if (flatAudio.startsWith("data:")) add({ kind: "inline", field, contentType, src: flatAudio });
			else if (HTTP_URL.test(flatAudio)) add({ kind: "url", field, contentType, src: flatAudio });
		}
		// A generated image returned as base64 (image generation and edits).
		if (str("b64_json")) {
			const sniffed = sniffType(str("b64_json"));
			const contentType = sniffed.startsWith("image/") ? sniffed : `image/${context.imageFormat || "png"}`;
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
		// A URL in a field that names a file: OTel uri parts, image_url (a string in the Responses API),
		// OpenInference image.url.
		for (const key of ["uri", "url", "image_url"]) {
			const url = str(key);
			if (HTTP_URL.test(url)) {
				const contentType =
					declaredType ||
					(modality === "audio" ? audioTypeFromURL(url) : typeFromURL(url)) ||
					(node.type === "uri" ? partType : key === "image_url" ? "image/*" : "");
				if (contentType) add({ kind: "url", field, contentType, src: url, name: str("filename") });
			}
		}
		for (const child of Object.values(node)) walk(child, field, depth + 1, context);
	};

	fill({ walk: (value, field) => walk(value, field, 0, {}) });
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
/** One audio part of a conversation, in the order the conversation plays. */
export interface AudioTrack {
	attachment: SpanAttachment;
	messageIndex: number;
	role: string;
}

/**
 * The audio parts of one span's attachments as player tracks, in the order found. Each keeps the role
 * of the message it came from; one found outside a message counts as the user's in the input and the
 * assistant's in the output.
 */
export function attachmentTracks(attachments: SpanAttachment[]): AudioTrack[] {
	return attachments
		.filter((attachment) => attachment.media === "audio")
		.map((attachment, i) => ({
			attachment,
			messageIndex: i,
			role: attachment.role ?? (attachment.field === "output" ? "assistant" : "user"),
		}));
}

/**
 * Whether a player's tracks are the same conversation as before with tracks appended, as when a
 * trace still arriving gains turns. Such a change keeps the player's place; any other starts over.
 */
export function continuesConversation(previous: string[], next: string[]): boolean {
	return previous.length > 0 && previous.length <= next.length && previous.every((key, i) => key === next[i]);
}

/**
 * The source the conversation player gives its audio element for a track. A track at an outside URL
 * gets none until the viewer pressed Play: loading it on open would tell its host who viewed the
 * trace and when, which the attachment card's "load" click also guards.
 */
export function playerSource(track: AudioTrack | undefined, src: string | undefined, consented: boolean): string | undefined {
	if (track?.attachment.kind === "url" && !consented) return undefined;
	return src;
}

/** Every audio part of a thread in message order: what "play conversation" plays, one after another. */
export function audioTracks(messages: ThreadMessage[]): AudioTrack[] {
	const tracks: AudioTrack[] = [];
	messages.forEach((message, messageIndex) => {
		for (const attachment of message.attachments) {
			if (attachment.media === "audio") tracks.push({ attachment, messageIndex, role: message.role });
		}
	});
	return tracks;
}
/** What a form field holds after its save returns: cleared when it still holds what was sent, kept when the user typed on. */
export function clearIfUnchanged(current: string, submitted: string): string {
	return current === submitted ? "" : current;
}

/** Whether the loaded trace is the one the sheet asks for, so a delete cannot hit the trace shown before it. */
export function deletableTrace(trace: { project_id: string; trace_id: string } | undefined, projectId: string, traceId: string): boolean {
	return !!trace && trace.project_id === projectId && trace.trace_id === traceId;
}

/** One row a trace sheet steps through. */
export interface NavigationRow {
	project: string;
	trace: string;
	span: string;
}

/**
 * The position of the open trace (or span) in the list behind the sheet. The project is part of the
 * identity, as in the list's row ids: two projects can hold the same trace id. An unknown project
 * (a link without one) matches the first row with the trace.
 */
export function navigationIndex(rows: NavigationRow[], current: NavigationRow & { bySpan: boolean }): number {
	return rows.findIndex(
		(row) =>
			row.trace === current.trace &&
			(!current.project || row.project === current.project) &&
			(!current.bySpan || row.span === current.span),
	);
}

/** How many projects the trace breakdown lists at most, the busiest first: see GetTraceBreakdown. */
export const TRACE_BREAKDOWN_LIMIT = 100;

/** A project's traffic as the projects list shows it. */
export type ProjectTraffic =
	| { state: "loading" }
	| { state: "unavailable" }
	| { state: "known"; traces: number; tokens: number; cost: number };

/**
 * A project's traffic from the stats breakdown. A project missing from a successful breakdown has no
 * traffic, unless the breakdown is full: it lists only the busiest projects, so the project's totals
 * are unknown. A failed request is unavailable, never zero.
 */
export function projectTraffic(
	projectId: string,
	stats: { by_project: TraceBreakdownRow[] | null } | undefined,
	status: { isLoading: boolean; isError: boolean },
): ProjectTraffic {
	if (status.isError && !status.isLoading) return { state: "unavailable" };
	if (!stats) return { state: "loading" };
	const rows = stats.by_project ?? [];
	const row = rows.find((candidate) => candidate.key === projectId);
	if (row) return { state: "known", traces: row.trace_count, tokens: row.total_tokens, cost: row.total_cost };
	if (rows.length >= TRACE_BREAKDOWN_LIMIT) return { state: "unavailable" };
	return { state: "known", traces: 0, tokens: 0, cost: 0 };
}