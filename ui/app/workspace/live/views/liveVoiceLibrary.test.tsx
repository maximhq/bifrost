// @vitest-environment jsdom
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { LiveHTTPError } from "@/lib/live/protocol";
import type { SavedVoice, VoiceDirectory } from "@/lib/live/voices";
import LiveVoiceLibrary from "./liveVoiceLibrary";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const voice: SavedVoice = { id: "voice_created", name: "Tutor", prompt: "Warm" };
const directory: VoiceDirectory = { built_in: ["marin"], custom: [], writable: true };

describe("Live voice library", () => {
	let container: HTMLDivElement;
	let root: Root;
	const http = vi.fn();
	const refresh = vi.fn<() => Promise<VoiceDirectory>>();
	const onUpdate = vi.fn();
	const onRemove = vi.fn();
	const onSelect = vi.fn();

	beforeEach(() => {
		container = document.createElement("div");
		document.body.append(container);
		root = createRoot(container);
		vi.clearAllMocks();
		http.mockReset();
		refresh.mockReset().mockResolvedValue(directory);
		vi.stubGlobal("fetch", http);
	});
	afterEach(async () => {
		await act(async () => root.unmount());
		container.remove();
		vi.unstubAllGlobals();
	});

	const show = async (voices: SavedVoice[] = []) => {
		await act(async () =>
			root.render(
				<LiveVoiceLibrary
					virtualKey="vk-test"
					provider="openai"
					voices={voices}
					disabled={false}
					onRefresh={refresh}
					onUpdate={onUpdate}
					onRemove={onRemove}
					onSelect={onSelect}
				/>,
			),
		);
		await click("live-voice-library");
	};
	const click = async (testId: string) => {
		const button = document.querySelector<HTMLButtonElement>(`[data-testid="${testId}"]`);
		expect(button).not.toBeNull();
		await act(async () => button!.click());
	};
	const fill = async (id: string, value: string) => {
		const input = document.getElementById(id) as HTMLInputElement | HTMLTextAreaElement;
		const prototype = input instanceof HTMLTextAreaElement ? HTMLTextAreaElement.prototype : HTMLInputElement.prototype;
		await act(async () => {
			Object.getOwnPropertyDescriptor(prototype, "value")!.set!.call(input, value);
			input.dispatchEvent(new Event("input", { bubbles: true }));
		});
	};

	it("recovers a paid creation by importing its existing ID, not creating again", async () => {
		await show();
		await fill("voice-create-name", voice.name);
		await fill("voice-create-prompt", voice.prompt!);
		http.mockResolvedValueOnce(
			new Response(JSON.stringify(voice), { status: 201, headers: { "x-bifrost-voice-directory-warning": "directory unavailable" } }),
		);
		await click("live-voice-create");
		expect(document.body.textContent).toContain("directory unavailable");
		expect(onSelect).not.toHaveBeenCalled();
		expect(http).toHaveBeenCalledTimes(1);
		http.mockResolvedValueOnce(new Response(JSON.stringify({ ...directory, custom: [voice] })));
		await click("live-voice-recover");
		expect(onSelect).toHaveBeenCalledWith(voice);
		expect(http).toHaveBeenCalledTimes(2);
		expect(http.mock.calls[1][0]).toBe("/bifrost/live/voices");
		expect(JSON.parse(http.mock.calls[1][1].body)).toEqual(voice);
	});

	it("clears the selected voice after confirmed upstream deletion even with a directory warning", async () => {
		await show([voice]);
		await click("live-voice-delete");
		http.mockResolvedValueOnce(
			new Response(JSON.stringify({ id: voice.id, deleted: true }), {
				headers: { "x-bifrost-voice-directory-warning": "directory unavailable" },
			}),
		);
		await click("live-voice-delete-confirm");
		expect(onRemove).toHaveBeenCalledWith(voice.id);
		expect(onUpdate).toHaveBeenLastCalledWith(directory);
		expect(document.body.textContent).toContain("directory unavailable");
	});

	it("preserves the raw directory error after a confirmed creation", async () => {
		await show();
		await fill("voice-create-name", voice.name);
		await fill("voice-create-prompt", voice.prompt!);
		http.mockResolvedValueOnce(new Response(JSON.stringify(voice), { status: 201 }));
		const raw = '{"error":{"message":"database offline","future":123}}';
		refresh.mockRejectedValueOnce(new LiveHTTPError(500, raw));
		await click("live-voice-create");
		expect(document.body.textContent).toContain(voice.id);
		expect(document.body.textContent).toContain("HTTP 500");
		expect(document.body.textContent).toContain(raw);
		expect(http).toHaveBeenCalledTimes(1);
	});

	it("preserves the deletion warning and raw directory refresh error", async () => {
		await show([voice]);
		await click("live-voice-delete");
		http.mockResolvedValueOnce(
			new Response(JSON.stringify({ id: voice.id, deleted: true }), {
				headers: { "x-bifrost-voice-directory-warning": "directory unavailable" },
			}),
		);
		const raw = '{"error":{"message":"database offline","future":123}}';
		refresh.mockRejectedValueOnce(new LiveHTTPError(500, raw));
		await click("live-voice-delete-confirm");
		expect(onRemove).toHaveBeenCalledWith(voice.id);
		expect(document.body.textContent).toContain("directory unavailable");
		expect(document.body.textContent).toContain("HTTP 500");
		expect(document.body.textContent).toContain(raw);
	});
});