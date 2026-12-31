import { withBasePath } from "@/lib/utils/basePath";

// Defaults for known models, not an allowlist. Custom model names can opt in to video.
// 集中维护已知模型的默认能力，而非准入白名单；自定义模型可手动开启视频协商。
export const LIVE_MODELS = [
	{ id: "gpt-live-1.2", video: true },
	{ id: "gpt-live-1.1", video: false },
	{ id: "gpt-live-1", video: false },
] as const;

export function modelVideoCapability(model: string): boolean | undefined {
	return LIVE_MODELS.find((entry) => entry.id === model)?.video;
}

// OpenAI's documented built-in voices and eagerness levels. The voice list is
// a UI convenience, not a gateway allowlist: new names may be entered directly.
// 官方内置音色及回应积极程度。音色列表只供界面选择，并非网关白名单。
export const LIVE_VOICES = [
	"aabha",
	"alloy",
	"ash",
	"bailin",
	"ballad",
	"beacon",
	"bossa",
	"brise",
	"calandria",
	"cedar",
	"cinder",
	"compas",
	"coral",
	"delta",
	"destello",
	"echo",
	"flitz",
	"gleam",
	"halo",
	"harema",
	"hornero",
	"juni",
	"lino",
	"luciernaga",
	"marin",
	"meridian",
	"nader",
	"nira",
	"noeul",
	"nuri",
	"orkun",
	"pearl",
	"quartz",
	"ripple",
	"sage",
	"sandeul",
	"senda",
	"shida",
	"shimmer",
	"sillage",
	"stone",
	"tanyang",
	"tempo",
	"verse",
	"vesper",
	"willow",
	"yaz",
	"yomna",
] as const;
export const SPEECH_EAGERNESS = ["low", "medium", "high"] as const;
export type SpeechEagerness = (typeof SPEECH_EAGERNESS)[number];
export type LiveVoice = string | { id: string };

export interface ClientBackend {
	provider: string;
	model: string;
}

// Startup history uses OpenAI's text-message schema, not the Responses input format.
// 历史消息使用 Live 官方启动格式，不使用 Responses 请求格式。
export type LiveHistoryMessage =
	| { type: "message"; role: "user"; content: [{ type: "input_text"; text: string }] }
	| { type: "message"; role: "assistant"; content: [{ type: "output_text"; text: string }] };

export interface LiveConfig {
	virtualKey: string;
	apiKeyName?: string;
	model: string;
	video: boolean;
	voice: LiveVoice;
	speechEagerness?: SpeechEagerness;
	gainDb?: number;
	pace?: string;
	voiceDescription?: string;
	instructions: string;
	backendModel: string;
	webSearch: boolean;
	store?: boolean;
	input?: LiveHistoryMessage[];
	forkSessionId?: string;
	// Present only for Client Delegation; the selected model never goes to OpenAI Live.
	// 仅客户端委托使用，所选后端模型不传给 OpenAI Live。
	clientBackend?: ClientBackend;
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
	const session: LivePayload = config.forkSessionId ? { store: config.store ?? false } : { model: config.model };
	// A fork inherits startup settings. Only the explicit storage override is sent.
	// Fork 继承源会话的启动配置，只发送本次是否存储的覆盖项。
	if (!config.forkSessionId) {
		if (config.store !== undefined) session.store = config.store;
		if (config.input?.length) session.input = config.input;
		// Omit blank optional settings so OpenAI applies its own defaults.
		// 留空的可选项不发送，让 OpenAI 使用自身默认值。
		const output: LivePayload = {};
		if (config.voice) output.voice = config.voice;
		if (config.gainDb !== undefined) output.gain_db = config.gainDb;
		if (Object.keys(output).length) session.audio = { output };
		if (config.speechEagerness !== undefined) session.speech_eagerness = config.speechEagerness;
		// Speaking pace and the original custom voice description are prompts,
		// not invented API fields or local audio processing parameters.
		// 语速与原始自定义音色描述是自然语言指令，不是额外的 API 字段或本地音频处理参数。
		const instructions = [
			typeof config.voice === "object" ? config.voiceDescription?.trim() : undefined,
			config.pace?.trim() ? `Speaking pace: ${config.pace.trim()}` : undefined,
			config.instructions.trim(),
		]
			.filter(Boolean)
			.join("\n\n");
		if (instructions) session.instructions = instructions;
		if (config.clientBackend) {
			session.delegation = { type: "client" };
			// Let Live know what the client backend can do, while keeping user instructions.
			// 告知语音模型后端能力，保留用户自定义指令。
			session.instructions = [
				"A text backend can help with requests that need careful reasoning. Delegate when helpful and wait for its findings before claiming results.",
				instructions,
			]
				.filter(Boolean)
				.join("\n\n");
		} else if (config.backendModel.trim()) {
			session.delegation = {
				type: "responses",
				responses: {
					model: config.backendModel.trim(),
					...(config.webSearch ? { tools: [{ type: "web_search" }], tool_choice: "auto" } : {}),
				},
			};
		}
	}
	const path = config.forkSessionId
		? `/openai/v1/live/sessions/${encodeURIComponent(config.forkSessionId)}/fork`
		: "/openai/v1/live/sessions";
	const response = await fetch(withBasePath(path), {
		method: "POST",
		// Let the gateway enforce its configured authentication policy.
		// 是否需要虚拟密钥及其有效性，交由网关按自身配置判断。
		headers: {
			"Content-Type": "application/json",
			...(config.virtualKey ? { "x-bf-vk": config.virtualKey } : {}),
			...(config.apiKeyName && !config.forkSessionId ? { "x-bf-api-key": config.apiKeyName } : {}),
		},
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

// Order by the conversation timeline, not network arrival. Consecutive fragments
// from the same speaker belong together; preserve the provider's exact whitespace.
// 按会话时间轴合并同一说话者的相邻字幕，保留原始空格，不按网络到达顺序猜测。
export function groupTranscript(fragments: TranscriptFragment[]): TranscriptFragment[] {
	const groups: TranscriptFragment[] = [];
	for (const fragment of [...fragments].sort((a, b) => a.startMs - b.startMs)) {
		const last = groups.at(-1);
		if (last?.role === fragment.role && fragment.startMs <= last.endMs + 1500) {
			last.text += fragment.text;
			last.endMs = Math.max(last.endMs, fragment.endMs);
		} else groups.push({ ...fragment });
	}
	return groups;
}