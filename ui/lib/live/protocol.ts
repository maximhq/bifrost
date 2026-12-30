import { withBasePath } from "@/lib/utils/basePath";

// Keep model capabilities in one place so a newly supported Live model only needs one entry.
// 将模型能力集中定义；未来新增 Live 版本时，不必修改会话或 UI 的连接逻辑。
export const LIVE_MODELS = [
	{ id: "gpt-live-1.2", video: true },
	{ id: "gpt-live-1.1", video: false },
	{ id: "gpt-live-1", video: false },
] as const;

export function supportsVideo(model: string): boolean {
	return LIVE_MODELS.some((entry) => entry.id === model && entry.video);
}

export interface LiveConfig {
	virtualKey: string;
	model: string;
	voice: string;
	instructions: string;
	backendModel: string;
	webSearch: boolean;
}

export type LivePayload = Record<string, unknown>;

export function asObject(value: unknown): LivePayload | undefined {
	return value !== null && typeof value === "object" && !Array.isArray(value) ? (value as LivePayload) : undefined;
}

export function parseEvent(raw: string): LivePayload | undefined {
	try {
		return asObject(JSON.parse(raw));
	} catch {
		return undefined;
	}
}

export class LiveHTTPError extends Error {
	constructor(
		public status: number,
		public body: string,
	) {
		super("HTTP " + status);
	}
}

// The browser uses only Bifrost's own endpoint and virtual key. The provider key and
// upstream connection stay on the gateway. Do not send SDP or credentials to a logger.
// 浏览器只访问 Bifrost 同源接口；上游密钥由网关管理，不记录 SDP 或任何密钥。
export async function createLiveSession(config: LiveConfig, sdp: string, signal: AbortSignal) {
	if (!config.virtualKey.startsWith("sk-bf-")) throw new Error("Invalid Bifrost virtual key");
	const session: LivePayload = { model: config.model, audio: { output: { voice: config.voice } } };
	if (config.instructions.trim()) session.instructions = config.instructions.trim();
	if (config.backendModel.trim()) {
		session.delegation = {
			type: "responses",
			responses: {
				model: config.backendModel.trim(),
				...(config.webSearch ? { tools: [{ type: "web_search" }], tool_choice: "auto" } : {}),
			},
		};
	}
	const response = await fetch(withBasePath("/openai/v1/live/sessions"), {
		method: "POST",
		headers: { "Content-Type": "application/json", "x-bf-vk": config.virtualKey },
		body: JSON.stringify({ session, transport: { type: "webrtc", sdp } }),
		credentials: "omit",
		redirect: "error",
		cache: "no-store",
		signal,
	});
	const raw = await response.text();
	// Preserve upstream HTTP status and body, including non-JSON gateway errors.
	// 保留上游 HTTP 状态和原始正文，不假设错误一定是 JSON。
	if (!response.ok) throw new LiveHTTPError(response.status, raw);
	const result = parseEvent(raw);
	const id = asObject(result?.session)?.id;
	const answer = asObject(result?.transport)?.sdp;
	if (typeof id !== "string" || typeof answer !== "string" || !answer) throw new Error("Invalid Live session response");
	return { id, sdp: answer };
}

export interface TranscriptFragment {
	role: "user" | "assistant";
	text: string;
	startMs: number;
	endMs: number;
}

export function transcriptFragment(event: LivePayload): TranscriptFragment | undefined {
	const role =
		event.type === "session.input_transcript.delta" ? "user" : event.type === "session.output_transcript.delta" ? "assistant" : undefined;
	if (!role || typeof event.delta !== "string" || typeof event.start_ms !== "number" || typeof event.end_ms !== "number") return;
	// Keep spaces, repetitions and session timestamps exactly as received.
	// 保留原始空格、重复词及会话时间戳，而非按网络抵达时间猜测句子。
	return { role, text: event.delta, startMs: event.start_ms, endMs: event.end_ms };
}