import { webcrypto } from "node:crypto";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { LiveHTTPError } from "./protocol";
import { createVoice, deleteVoice, liveVoiceProvider, loadVoices, saveVoices, voiceScope } from "./voices";

describe("Custom voice directory and official API", () => {
	const http = vi.fn();
	beforeEach(() => {
		const data = new Map<string, string>();
		vi.stubGlobal("window", {
			__BIFROST_BASE_PATH__: "/gateway",
			localStorage: { getItem: (key: string) => data.get(key) ?? null, setItem: (key: string, value: string) => data.set(key, value) },
		});
		vi.stubGlobal("crypto", webcrypto);
		vi.stubGlobal("fetch", http);
		http.mockReset();
	});
	afterEach(() => vi.unstubAllGlobals());

	it("scopes saved entries without storing credentials or calling a listing API", async () => {
		const first = await voiceScope("openai", "secret-one");
		const second = await voiceScope("openai", "secret-two");
		const otherProvider = await voiceScope("openai-other", "secret-one");
		expect(first).not.toContain("secret-one");
		expect(first).not.toBe(second);
		expect(first).not.toBe(otherProvider);
		saveVoices(first, [{ id: "voice_test", name: "Tutor", prompt: "Warm" }]);
		expect(loadVoices(first)).toEqual([{ id: "voice_test", name: "Tutor", prompt: "Warm" }]);
		expect(loadVoices(second)).toEqual([]);
		expect(loadVoices(otherProvider)).toEqual([]);
		expect(http).not.toHaveBeenCalled();
		expect(liveVoiceProvider("openai-other/gpt-live-1.2")).toBe("openai-other");
	});

	it("creates with the official JSON shape and pins the returned routing key for deletion", async () => {
		http.mockResolvedValueOnce(
			new Response('{"id":"voice_test","name":"Tutor","future":1}', {
				headers: { "x-bifrost-routing-info-key": "project-key" },
			}),
		);
		const voice = await createVoice("vk-test", "openai-other", {
			name: "Tutor",
			prompt: "Warm",
			model: "2026-10-08",
			script_hint: "Hello",
		});
		expect(voice).toEqual({ id: "voice_test", name: "Tutor", prompt: "Warm", keyName: "project-key" });
		expect(http).toHaveBeenCalledWith(
			"/gateway/openai/v1/audio/voices",
			expect.objectContaining({
				method: "POST",
				headers: { "Content-Type": "application/json", "x-bf-vk": "vk-test", "x-model-provider": "openai-other" },
				body: JSON.stringify({ type: "prompt", name: "Tutor", prompt: "Warm", model: "2026-10-08", script_hint: "Hello" }),
				credentials: "omit",
			}),
		);
		http.mockResolvedValueOnce(new Response('{"id":"voice_test","object":"audio.voice.deleted","deleted":true}'));
		await deleteVoice("vk-test", "openai-other", voice);
		expect(http).toHaveBeenLastCalledWith(
			"/gateway/openai/v1/audio/voices/voice_test",
			expect.objectContaining({
				method: "DELETE",
				headers: {
					"Content-Type": "application/json",
					"x-bf-vk": "vk-test",
					"x-model-provider": "openai-other",
					"x-bf-api-key": "project-key",
				},
			}),
		);
	});

	it("preserves upstream and gateway error bodies", async () => {
		const raw = '{ "error": {"message":"Voice creation not enabled","future":123} }';
		http.mockResolvedValueOnce(new Response(raw, { status: 403 }));
		await expect(createVoice("", "openai", { name: "Tutor", prompt: "Warm" })).rejects.toEqual(new LiveHTTPError(403, raw));
		http.mockResolvedValueOnce(new Response("missing voice", { status: 404 }));
		await expect(deleteVoice("", "openai", { id: "voice_test", name: "Tutor" })).rejects.toEqual(new LiveHTTPError(404, "missing voice"));
	});
});