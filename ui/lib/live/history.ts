import { getBasePath } from "@/lib/utils/basePath";
import { z } from "zod";
import { groupTranscript, SPEECH_EAGERNESS, type LiveConfig, type LiveHistoryMessage, type TranscriptFragment } from "./protocol";

// Explicit browser-local history: no virtual key, raw events, instructions or media.
// 仅在用户主动保存时保留本机历史，不保存虚拟密钥、原始事件、指令或媒体。
const STORAGE_KEY = "bifrost-live-history-v1";
const MAX_RECORDS = 20;
const MAX_MESSAGES = 128;
// A conservative UTF-8 budget leaves room for message framing. The provider still
// validates its actual token count; the browser does not need a model tokenizer.
// 使用保守的 UTF-8 字节预算为消息格式留出空间，实际 token 限制由上游校验。
const MAX_TEXT_BYTES = 7000;

const settingsSchema = z.object({
	model: z.string(),
	video: z.boolean(),
	voice: z.union([z.string(), z.object({ id: z.string() })]),
	speechEagerness: z.enum(SPEECH_EAGERNESS).optional(),
	gainDb: z.number().optional(),
	backendModel: z.string(),
	webSearch: z.boolean(),
	clientBackend: z.object({ provider: z.string(), model: z.string() }).optional(),
});
const messageSchema = z.discriminatedUnion("role", [
	z.object({
		type: z.literal("message"),
		role: z.literal("user"),
		content: z.tuple([z.object({ type: z.literal("input_text"), text: z.string() })]),
	}),
	z.object({
		type: z.literal("message"),
		role: z.literal("assistant"),
		content: z.tuple([z.object({ type: z.literal("output_text"), text: z.string() })]),
	}),
]);
const recordSchema = z.object({
	id: z.string(),
	savedAt: z.number(),
	settings: settingsSchema,
	forkable: z.boolean(),
	input: z.array(messageSchema).max(MAX_MESSAGES),
});
export type LiveHistoryRecord = z.infer<typeof recordSchema>;
export type HistorySettings = z.infer<typeof settingsSchema>;

export function historySettings(config: LiveConfig): HistorySettings {
	// Pick the public settings explicitly so a future credential field cannot leak.
	// 显式选取公开配置，避免以后新增的凭据字段意外落盘。
	return settingsSchema.parse(config);
}

export function historyInput(previous: LiveHistoryMessage[], fragments: TranscriptFragment[]): LiveHistoryMessage[] {
	const messages: LiveHistoryMessage[] = [...previous];
	for (const turn of groupTranscript(fragments)) {
		if (!turn.text.trim()) continue;
		messages.push(
			turn.role === "user"
				? { type: "message", role: "user", content: [{ type: "input_text", text: turn.text }] }
				: { type: "message", role: "assistant", content: [{ type: "output_text", text: turn.text }] },
		);
	}
	const encoder = new TextEncoder();
	const result: LiveHistoryMessage[] = [];
	let remaining = MAX_TEXT_BYTES;
	for (const message of messages.slice(-MAX_MESSAGES).reverse()) {
		const bytes = encoder.encode(message.content[0].text);
		if (!remaining) break;
		if (bytes.length <= remaining) {
			result.push(message);
			remaining -= bytes.length;
			continue;
		}
		// Keep a valid UTF-8 suffix of the most recent older message if it crosses the budget.
		// 超出预算时保留最接近当前的有效 UTF-8 文本，避免截断汉字或表情编码。
		let start = bytes.length - remaining;
		while (start < bytes.length && (bytes[start] & 0xc0) === 0x80) start++;
		const text = new TextDecoder().decode(bytes.subarray(start));
		if (text)
			result.push(
				message.role === "user"
					? { type: "message", role: "user", content: [{ type: "input_text", text }] }
					: { type: "message", role: "assistant", content: [{ type: "output_text", text }] },
			);
		break;
	}
	return result.reverse();
}

export function loadLiveHistory(): LiveHistoryRecord[] {
	try {
		const value = JSON.parse(window.localStorage.getItem(STORAGE_KEY + getBasePath()) ?? "[]");
		const result = z.array(recordSchema).safeParse(value);
		return result.success ? result.data.slice(0, MAX_RECORDS) : [];
	} catch {
		return [];
	}
}

// Keep edits in the same small local list; the caller reports a storage failure.
// 保持一份小型本地列表，存储失败交由页面提示，不假装保存成功。
export function saveLiveHistory(records: LiveHistoryRecord[]): LiveHistoryRecord[] {
	const next = records.slice(0, MAX_RECORDS);
	window.localStorage.setItem(STORAGE_KEY + getBasePath(), JSON.stringify(next));
	return next;
}