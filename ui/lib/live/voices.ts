import { getBasePath, withBasePath } from "@/lib/utils/basePath";
import { z } from "zod";
import { LiveHTTPError } from "./protocol";

// OpenAI publishes create/delete only. Save returned metadata in the browser's
// directory, not a simulated upstream list/retrieve endpoint.
// 中文：官方只公开创建/删除；本地目录保存返回的元数据，不伪造上游查询接口。
const voiceSchema = z.object({
	id: z.string().min(1).max(128),
	name: z.string().min(1),
	prompt: z.string().optional(),
	type: z.enum(["prompt", "audio_sample"]).optional(),
	created_at: z.number().optional(),
	keyName: z.string().optional(),
});
export type SavedVoice = z.infer<typeof voiceSchema>;
export type VoicePrompt = { name: string; prompt: string; model?: string; script_hint?: string };

export const VOICE_CREATION_MODELS = ["auto", "2026-10-08"] as const;

export function liveVoiceProvider(model: string): string {
	const slash = model.indexOf("/");
	return slash > 0 ? model.slice(0, slash) : "openai";
}

// A saved directory is scoped to the gateway, provider and credential. Store only
// a one-way fingerprint of a manually entered virtual key, never the credential.
// 中文：按网关路径、供应商及凭据区分目录；手输密钥仅用于生成单向指纹，不保存密钥正文。
export async function voiceScope(provider: string, virtualKey: string): Promise<string> {
	const hash = virtualKey
		? Array.from(new Uint8Array(await crypto.subtle.digest("SHA-256", new TextEncoder().encode(virtualKey))), (byte) =>
				byte.toString(16).padStart(2, "0"),
			).join("")
		: "anonymous";
	return `bifrost-live-voices-v1:${getBasePath()}:${provider}:${hash}`;
}

export function loadVoices(scope: string): SavedVoice[] {
	try {
		const stored = z.array(voiceSchema).safeParse(JSON.parse(window.localStorage.getItem(scope) ?? "[]"));
		return stored.success ? stored.data : [];
	} catch {
		return [];
	}
}

export function saveVoices(scope: string, records: SavedVoice[]): void {
	window.localStorage.setItem(scope, JSON.stringify(records));
}

function headers(virtualKey: string, provider: string, keyName?: string): Record<string, string> {
	return {
		"Content-Type": "application/json",
		...(virtualKey ? { "x-bf-vk": virtualKey } : {}),
		...(provider !== "openai" ? { "x-model-provider": provider } : {}),
		...(keyName ? { "x-bf-api-key": keyName } : {}),
	};
}

async function voiceRequest(path: string, init: RequestInit): Promise<{ raw: string; response: Response }> {
	const response = await fetch(withBasePath(path), {
		...init,
		credentials: "omit",
		redirect: "error",
		cache: "no-store",
	});
	const raw = await response.text();
	if (!response.ok) throw new LiveHTTPError(response.status, raw);
	return { raw, response };
}

export async function createVoice(virtualKey: string, provider: string, input: VoicePrompt): Promise<SavedVoice> {
	const { raw, response } = await voiceRequest("/openai/v1/audio/voices", {
		method: "POST",
		headers: headers(virtualKey, provider),
		body: JSON.stringify({ type: "prompt", ...input }),
	});
	const voice = voiceSchema.parse(JSON.parse(raw));
	// Custom voices belong to the upstream project. Use the existing key-name pin
	// on later deletion/Live startup if the gateway reported the actual routed key.
	// 中文：音色属于上游项目；复用网关返回的路由 key 名称，后续指定同一 key。
	return {
		...voice,
		prompt: voice.prompt ?? input.prompt,
		keyName: response.headers.get("x-bifrost-routing-info-key") || undefined,
	};
}

export async function deleteVoice(virtualKey: string, provider: string, voice: SavedVoice): Promise<void> {
	const { raw } = await voiceRequest(`/openai/v1/audio/voices/${encodeURIComponent(voice.id)}`, {
		method: "DELETE",
		headers: headers(virtualKey, provider, voice.keyName),
	});
	const result = z.object({ id: z.string(), deleted: z.boolean() }).parse(JSON.parse(raw));
	if (result.id !== voice.id || !result.deleted) throw new Error(raw);
}