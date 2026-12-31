import { withBasePath } from "@/lib/utils/basePath";
import {
	asObject,
	groupTranscript,
	LiveHTTPError,
	parseEvent,
	transcriptFragment,
	type ClientBackend,
	type LivePayload,
	type TranscriptFragment,
} from "./protocol";

const TRANSCRIPT_LIMIT = 1000;
// Live transcripts are deltas, not complete turns. Give in-flight fragments a short
// chance to arrive before taking a snapshot for an automatic delegation.
// 字幕是增量而非完整句子；自动委托前短暂等待可能仍在传输的片段。
const TRANSCRIPT_SETTLE_MS = 300;

// Keep this prompt local to the text backend, not GPT-Live's conversation instructions.
// 该提示词仅面向文字后端，与 GPT-Live 的语音会话指令分离。
const BACKEND_INSTRUCTIONS =
	"Help a live voice assistant answer the caller's latest request using the conversation transcript. " +
	"Transcripts may contain errors or unfinished phrases. You receive text only, not camera or microphone media. " +
	"Ask for clarification if details are missing. Return concise, speakable findings in the caller's language, not private reasoning.";

async function callBackend(
	backend: ClientBackend,
	virtualKey: string,
	sessionId: string,
	transcript: TranscriptFragment[],
	signal: AbortSignal,
) {
	// The ordinary Bifrost API already routes provider/model, enforces virtual-key
	// permissions, logs and bills the call. The session header correlates it with Live.
	// 复用网关原有模型路由、虚拟密钥权限和计费日志；会话头关联实时通话与后端请求。
	const response = await fetch(withBasePath("/v1/responses"), {
		method: "POST",
		headers: {
			"Content-Type": "application/json",
			"x-bf-session-id": sessionId,
			...(virtualKey ? { "x-bf-vk": virtualKey } : {}),
		},
		body: JSON.stringify({
			model: `${backend.provider}/${backend.model}`,
			instructions: BACKEND_INSTRUCTIONS,
			input: groupTranscript(transcript).map(({ role, text }) => ({ role, content: text })),
		}),
		credentials: "omit",
		redirect: "error",
		cache: "no-store",
		signal,
	});
	const raw = await response.text();
	if (!response.ok) throw new LiveHTTPError(response.status, raw);
	const result = parseEvent(raw);
	if (!Array.isArray(result?.output) || result.status === "failed" || result.status === "incomplete") {
		throw new Error(raw);
	}
	// Only return public message text. Reasoning and tool data stay in the backend.
	// 只将公开的回复文本交给语音模型；不转发内部推理或工具数据。
	const parts: string[] = [];
	for (const item of result.output) {
		const message = asObject(item);
		if (message?.type !== "message" || !Array.isArray(message.content)) continue;
		for (const value of message.content) {
			const part = asObject(value);
			if (part?.type === "output_text" && typeof part.text === "string") parts.push(part.text);
			if (part?.type === "refusal" && typeof part.refusal === "string") parts.push(part.refusal);
		}
	}
	const text = parts.join("\n");
	if (!text.trim()) throw new Error(raw);
	return text;
}

// The Live append API limits each update to 500 tokens. UTF-8 bytes provide a
// conservative bound without installing a tokenizer; keep all text and code points.
// Live 单次追加最多 500 token；用 UTF-8 字节数做保守分段，不引入分词依赖，也不丢字。
function commentaryChunks(text: string) {
	const encoder = new TextEncoder();
	const chunks: string[] = [];
	let chunk = "";
	let size = 0;
	for (const char of text) {
		const bytes = encoder.encode(char).length;
		if (size + bytes > 480) {
			chunks.push(chunk);
			chunk = "";
			size = 0;
		}
		chunk += char;
		size += bytes;
	}
	if (chunk) chunks.push(chunk);
	return chunks;
}

/**
 * One instance per Live session, only in client mode. The media controller owns
 * the channel; this module owns transcript context, backend requests and their
 * cancellation. No provider keys, independent sockets, or media processing.
 * 每个客户端委托会话持有一个实例；媒体控制器管理事件通道，本模块只负责
 * 字幕上下文、调用后端及取消请求，不接触上游密钥、连接或媒体数据。
 */
export class ClientDelegation {
	private readonly abort = new AbortController();
	private transcript: TranscriptFragment[] = [];
	private readonly seen = new Set<string>();
	private pending = 0;

	constructor(
		private backend: ClientBackend,
		private virtualKey: string,
		private send: (event: LivePayload) => void,
		private onBusy: (busy: boolean) => void,
		private onError: (error: unknown) => void,
	) {}

	receive(event: LivePayload, sessionId: string) {
		if (this.abort.signal.aborted) return;
		const fragment = transcriptFragment(event);
		if (fragment) {
			this.transcript = [...this.transcript.slice(-(TRANSCRIPT_LIMIT - 1)), fragment];
			return;
		}
		if (event.type !== "session.delegation.created") return;
		const delegation = asObject(event.delegation);
		if (delegation?.target !== "client" || typeof delegation.id !== "string" || !delegation.id || this.seen.has(delegation.id)) return;
		this.seen.add(delegation.id);
		void this.run(sessionId, delegation.id, typeof event.offset_ms === "number" ? event.offset_ms : undefined);
	}

	request(sessionId: string) {
		if (!this.pending && !this.abort.signal.aborted) void this.run(sessionId, null);
	}

	private commentary(delegationId: string | null, content: string) {
		for (const chunk of commentaryChunks(content)) {
			this.send({ type: "session.commentary.append", event_id: crypto.randomUUID(), delegation_id: delegationId, content: chunk });
		}
	}

	private async run(sessionId: string, delegationId: string | null, offsetMs?: number) {
		const signal = this.abort.signal;
		this.pending++;
		this.onBusy(true);
		try {
			// The delegation event contains an ID, not a question. Use relevant
			// transcript fragments up to its offset rather than subsequent speech.
			// 委托事件仅含 ID，不含问题正文；以时间戳截取当时的对话，而非后续发言。
			if (delegationId !== null) await new Promise((resolve) => setTimeout(resolve, TRANSCRIPT_SETTLE_MS));
			if (signal.aborted) return;
			const context = this.transcript.filter((fragment) => offsetMs === undefined || fragment.startMs <= offsetMs);
			if (!context.some((fragment) => fragment.role === "user" && fragment.text.trim())) {
				// A camera-only delegation may have no words to pass to the backend.
				// 仅由画面触发的委托可能无文字上下文，不能虚构任务或白白调用后端。
				this.commentary(delegationId, "No caller transcript is available for the text backend. Ask the caller to describe what they need.");
				return;
			}
			const answer = await callBackend(this.backend, this.virtualKey, sessionId, context, signal);
			if (!signal.aborted) this.commentary(delegationId, answer);
		} catch (error) {
			if (signal.aborted) return;
			this.onError(error);
			// Show the exact HTTP error in the playground, not in the model's prompt.
			// 页面展示原始 HTTP 错误；不要把原始报错或诊断细节注入语音模型。
			try {
				this.commentary(
					delegationId,
					"The text backend could not complete the request. Tell the caller it failed, without inventing a result.",
				);
			} catch {
				// The event channel may already be closed. The original error is displayed.
				// 事件通道可能已关闭，保留页面上原始报错。
			}
		} finally {
			this.pending--;
			if (!signal.aborted) this.onBusy(this.pending > 0);
		}
	}

	stop() {
		if (this.abort.signal.aborted) return;
		this.abort.abort();
		this.transcript = [];
		this.seen.clear();
		this.onBusy(false);
	}
}