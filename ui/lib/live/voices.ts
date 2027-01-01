import { withBasePath } from "@/lib/utils/basePath";
import { z } from "zod";
import { LiveHTTPError } from "./protocol";

const voiceSchema = z.object({
	id: z.string().min(1).max(128),
	name: z.string().min(1),
	prompt: z.string().optional(),
	type: z.enum(["prompt", "audio_sample"]).optional(),
	created_at: z.number().optional(),
	key_id: z.string().optional(),
});
const directorySchema = z.object({
	built_in: z.array(z.string()),
	custom: z.array(voiceSchema),
	writable: z.boolean(),
});

export type SavedVoice = z.infer<typeof voiceSchema>;
export type VoiceDirectory = z.infer<typeof directorySchema>;
export type VoicePrompt = { name: string; prompt: string; model?: string; script_hint?: string };
export const VOICE_CREATION_MODELS = ["auto", "2026-10-08"] as const;

export function liveVoiceProvider(model: string): string {
	const slash = model.indexOf("/");
	return slash > 0 ? model.slice(0, slash) : "openai";
}

function headers(virtualKey: string, provider: string, keyID?: string): Record<string, string> {
	return {
		"Content-Type": "application/json",
		...(virtualKey ? { "x-bf-vk": virtualKey } : {}),
		...(provider !== "openai" ? { "x-model-provider": provider } : {}),
		...(keyID ? { "x-bf-api-key-id": keyID } : {}),
	};
}

async function voiceRequest(path: string, init: RequestInit, onWarning?: (warning: string) => void): Promise<string> {
	const response = await fetch(withBasePath(path), {
		...init,
		credentials: "omit",
		redirect: "error",
		cache: "no-store",
	});
	const raw = await response.text();
	if (!response.ok) throw new LiveHTTPError(response.status, raw);
	// An upstream operation may succeed while writing to the gateway database fails.
	// Show the success body (including the returned ID) with the gateway warning.
	// 中文：上游成功但目录保存失败时，同时显示网关错误和原始响应中的音色 ID。
	const warning = response.headers.get("x-bifrost-voice-directory-warning");
	if (warning) {
		if (onWarning) onWarning(warning + "\n" + raw);
		else throw new Error(warning + "\n" + raw);
	}
	return raw;
}

// The directory is a Bifrost endpoint, not an invented OpenAI listing API.
// Both the client and the Playground use the same server catalog.
// 中文：这是 Bifrost 的数据库目录，客户端和界面共用，不伪造 OpenAI 查询接口。
export async function listVoices(virtualKey: string, provider: string, signal?: AbortSignal): Promise<VoiceDirectory> {
	return directorySchema.parse(
		JSON.parse(
			await voiceRequest("/bifrost/live/voices", {
				method: "GET",
				headers: headers(virtualKey, provider),
				signal,
			}),
		),
	);
}

export async function importVoice(
	virtualKey: string,
	provider: string,
	voice: Pick<SavedVoice, "id" | "name" | "prompt">,
): Promise<VoiceDirectory> {
	return directorySchema.parse(
		JSON.parse(
			await voiceRequest("/bifrost/live/voices", {
				method: "POST",
				headers: headers(virtualKey, provider),
				body: JSON.stringify(voice),
			}),
		),
	);
}

export async function createVoice(
	virtualKey: string,
	provider: string,
	input: VoicePrompt,
): Promise<SavedVoice & { directoryWarning?: string }> {
	let directoryWarning: string | undefined;
	const raw = await voiceRequest(
		"/openai/v1/audio/voices",
		{
			method: "POST",
			headers: headers(virtualKey, provider),
			body: JSON.stringify({ type: "prompt", ...input }),
		},
		(warning) => {
			directoryWarning = warning;
		},
	);
	const voice = voiceSchema.parse(JSON.parse(raw));
	return directoryWarning ? { ...voice, directoryWarning } : voice;
}

export async function deleteVoice(virtualKey: string, provider: string, voice: SavedVoice): Promise<string | undefined> {
	let directoryWarning: string | undefined;
	const raw = await voiceRequest(
		`/openai/v1/audio/voices/${encodeURIComponent(voice.id)}`,
		{ method: "DELETE", headers: headers(virtualKey, provider, voice.key_id) },
		(warning) => {
			directoryWarning = warning;
		},
	);
	const result = z.object({ id: z.string(), deleted: z.boolean() }).parse(JSON.parse(raw));
	if (result.id !== voice.id || !result.deleted) throw new Error(raw);
	return directoryWarning;
}