import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { LiveHTTPError } from "./protocol";
import { createVoice, deleteVoice, liveVoiceProvider, importVoice, listVoices } from "./voices";

describe("Custom voice directory and official API", () => {
	const http = vi.fn();
	beforeEach(() => {
		vi.stubGlobal("window", {
			__BIFROST_BASE_PATH__: "/gateway",
		});

		vi.stubGlobal("fetch", http);
		http.mockReset();
	});
	afterEach(() => vi.unstubAllGlobals());

	it("loads documented built-ins and saved custom voices from the same server directory", async () => {
		const record = { id: "voice_test", name: "Tutor", prompt: "Warm", key_id: "project-key" };
		const directory = { built_in: ["marin", "alloy"], custom: [record], writable: true };
		http.mockResolvedValueOnce(new Response(JSON.stringify(directory)));
		expect(await listVoices("vk-test", "openai-other")).toEqual(directory);
		expect(http).toHaveBeenCalledWith(
			"/gateway/bifrost/live/voices",
			expect.objectContaining({
				method: "GET",
				headers: { "Content-Type": "application/json", "x-bf-vk": "vk-test", "x-model-provider": "openai-other" },
				cache: "no-store",
			}),
		);
		http.mockResolvedValueOnce(new Response(JSON.stringify(directory)));
		expect(await importVoice("vk-test", "openai", { id: record.id, name: record.name, prompt: record.prompt })).toEqual(directory);
		expect(http).toHaveBeenLastCalledWith(
			"/gateway/bifrost/live/voices",
			expect.objectContaining({
				method: "POST",
				body: JSON.stringify({ id: record.id, name: record.name, prompt: record.prompt }),
			}),
		);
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
		expect(voice).toEqual({ id: "voice_test", name: "Tutor" });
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
		await deleteVoice("vk-test", "openai-other", { ...voice, key_id: "project-key" });
		expect(http).toHaveBeenLastCalledWith(
			"/gateway/openai/v1/audio/voices/voice_test",
			expect.objectContaining({
				method: "DELETE",
				headers: {
					"Content-Type": "application/json",
					"x-bf-vk": "vk-test",
					"x-model-provider": "openai-other",
					"x-bf-api-key-id": "project-key",
				},
			}),
		);
	});

	it("preserves the returned voice ID when successful creation has a gateway directory warning", async () => {
		const voice = { id: "voice_paid", name: "Tutor", prompt: "Warm" };
		const raw = JSON.stringify(voice);
		http.mockResolvedValueOnce(
			new Response(raw, { status: 201, headers: { "x-bifrost-voice-directory-warning": "directory unavailable" } }),
		);
		expect(await createVoice("", "openai", { name: "Tutor", prompt: "Warm" })).toEqual({
			...voice,
			directoryWarning: "directory unavailable\n" + raw,
		});
	});

	it("reports a confirmed deletion separately from its directory warning", async () => {
		const raw = '{"id":"voice_test","deleted":true}';
		http.mockResolvedValueOnce(new Response(raw, { headers: { "x-bifrost-voice-directory-warning": "directory unavailable" } }));
		await expect(deleteVoice("", "openai", { id: "voice_test", name: "Tutor" })).resolves.toBe("directory unavailable\n" + raw);
	});

	it("preserves upstream and gateway error bodies", async () => {
		const raw = '{ "error": {"message":"Voice creation not enabled","future":123} }';
		http.mockResolvedValueOnce(new Response(raw, { status: 403 }));
		await expect(createVoice("", "openai", { name: "Tutor", prompt: "Warm" })).rejects.toEqual(new LiveHTTPError(403, raw));
		http.mockResolvedValueOnce(new Response("missing voice", { status: 404 }));
		await expect(deleteVoice("", "openai", { id: "voice_test", name: "Tutor" })).rejects.toEqual(new LiveHTTPError(404, "missing voice"));
	});
});