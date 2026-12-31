// @vitest-environment jsdom
import { act, Children, isValidElement, type ReactNode } from "react";
import { createRoot } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { LiveConfig, TranscriptFragment } from "@/lib/live/protocol";
import type { LiveState } from "@/lib/live/session";
import LivePlayground from "./page";

// Exercise the playground's selection state through the existing selector contracts.
// 测试页面怎样使用原有选择器及其值变化，不重复测试共享组件自身的搜索和分页。
vi.mock("@/components/ui/select", () => ({
	Select: ({
		value,
		onValueChange,
		disabled,
		children,
	}: {
		value: string;
		onValueChange: (value: string) => void;
		disabled?: boolean;
		children: ReactNode;
	}) => {
		const trigger = Children.toArray(children).find((child) => isValidElement<{ id?: string }>(child) && child.props.id);
		const id = isValidElement<{ id?: string }>(trigger) ? trigger.props.id : undefined;
		return (
			<select id={id} data-testid={id} value={value} disabled={disabled} onChange={(event) => onValueChange(event.target.value)}>
				{children}
			</select>
		);
	},
	SelectTrigger: () => null,
	SelectValue: () => null,
	SelectContent: ({ children }: { children: ReactNode }) => children,
	SelectItem: ({ value }: { value: string }) => <option value={value}>{value}</option>,
}));

interface SelectorProps {
	value: string;
	onChange: (value: string) => void;
	disabled?: boolean;
	"data-testid"?: string;
}

vi.mock("@/components/ui/providerSelector", () => ({
	ProviderSelector: ({ value, onChange, disabled, source, "data-testid": testId }: SelectorProps & { source?: string }) => (
		<select data-testid={testId} data-source={source} value={value} disabled={disabled} onChange={(event) => onChange(event.target.value)}>
			<option value="" />
			<option value="gemini">Gemini</option>
			<option value="anthropic">Anthropic</option>
		</select>
	),
}));

vi.mock("@/components/ui/modelSelector", () => ({
	ModelSelector: ({
		value,
		onChange,
		disabled,
		provider,
		allowCustomModel,
		"data-testid": testId,
	}: SelectorProps & { provider?: string; allowCustomModel?: boolean }) => (
		<select
			data-testid={testId}
			data-provider={provider}
			data-allow-custom={String(Boolean(allowCustomModel))}
			value={value}
			disabled={disabled}
			onChange={(event) => onChange(event.target.value)}
		>
			<option value="" />
			{provider && <option value={`${provider}-model`}>{provider}-model</option>}
			{provider === "openai" && <option value="gpt-live-1.2">gpt-live-1.2</option>}
		</select>
	),
}));

const keys = vi.hoisted(() => ({ access: true }));
vi.mock("@enterprise/lib", () => ({
	RbacOperation: { View: "view" },
	RbacResource: { VirtualKeys: "virtual_keys" },
	useRbac: () => keys.access,
}));
vi.mock("@/lib/store", () => ({
	useGetVirtualKeyQuery: (id: string, { skip }: { skip: boolean }) => ({
		currentData: skip ? undefined : { virtual_key: { id, is_active: id === "vk-active", value: "sk-bf-secret" } },
		isFetching: false,
	}),
}));
vi.mock("@/components/entitySelectors/virtualKeySelector", () => ({
	VirtualKeySelector: ({ id, value, onChange, disabled, "data-testid": testId }: SelectorProps & { id: string }) => (
		<select id={id} data-testid={testId} value={value} disabled={disabled} onChange={(event) => onChange(event.target.value)}>
			<option value="" />
			<option value="vk-active">My virtual key</option>
			<option value="vk-inactive">Inactive virtual key</option>
		</select>
	),
}));

const live = vi.hoisted(() => ({
	start: vi.fn<(config: LiveConfig) => void>(),
	appendInstructions: vi.fn(() => true),
	state: { status: "idle", id: "", finalized: false, stored: false } as LiveState,
	transcript: [] as TranscriptFragment[],
}));
vi.mock("@/hooks/useLiveSession", () => ({
	useLiveSession: () => ({
		state: live.state,
		transcript: live.transcript,
		events: [],
		historyLimited: false,
		start: live.start,
		end: vi.fn(),
		requestBackend: vi.fn(),
		appendInstructions: live.appendInstructions,
		setMuted: vi.fn(),
		setCamera: vi.fn(),
	}),
}));

vi.mock("./views/liveMedia", () => ({ default: () => null }));

describe("Live playground client backend selection", () => {
	let container: HTMLDivElement;
	let root: ReturnType<typeof createRoot>;

	beforeEach(async () => {
		vi.stubGlobal("IS_REACT_ACT_ENVIRONMENT", true);
		vi.stubGlobal(
			"fetch",
			vi.fn(async (_url: string, request: RequestInit) => {
				const key = (request.headers as Record<string, string>)["x-bf-vk"];
				return new Response(
					JSON.stringify({
						built_in: ["marin", "alloy", "future_catalog_voice"],
						custom: key ? [] : [{ id: "voice_tutor", name: "Tutor", prompt: "Warm", key_id: "project-key" }],
						writable: true,
					}),
				);
			}),
		);
		// Use the same explicit storage fixture as other workspace page tests;
		// Node 26's jsdom environment does not expose localStorage by default.
		// 与仓库现有页面测试一致，显式模拟浏览器存储，避免 Node 版本差异。
		const data = new Map<string, string>();
		const storage: Storage = {
			get length() {
				return data.size;
			},
			clear: () => data.clear(),
			getItem: (key) => data.get(key) ?? null,
			key: (index) => Array.from(data.keys())[index] ?? null,
			removeItem: (key) => {
				data.delete(key);
			},
			setItem: (key, value) => {
				data.set(key, String(value));
			},
		};
		Object.defineProperty(globalThis, "localStorage", { configurable: true, value: storage });
		Object.defineProperty(window, "localStorage", { configurable: true, value: storage });
		keys.access = true;
		live.start.mockClear();
		live.appendInstructions.mockClear();
		live.state = { status: "idle", id: "", finalized: false, stored: false } as LiveState;
		live.transcript = [];
		container = document.createElement("div");
		document.body.appendChild(container);
		root = createRoot(container);
		await act(async () => root.render(<LivePlayground />));
	});

	afterEach(() => {
		act(() => root.unmount());
		container.remove();
		vi.unstubAllGlobals();
	});

	function select(testId: string) {
		return container.querySelector<HTMLSelectElement>(`[data-testid="${testId}"]`)!;
	}

	function change(testId: string, value: string) {
		act(() => {
			const input = select(testId);
			input.value = value;
			input.dispatchEvent(new Event("change", { bubbles: true }));
		});
	}

	function input(id: string, value: string) {
		act(() => {
			const field = container.querySelector<HTMLInputElement | HTMLTextAreaElement>(`#${id}`)!;
			Object.getOwnPropertyDescriptor(Object.getPrototypeOf(field), "value")!.set!.call(field, value);
			field.dispatchEvent(new Event("input", { bubbles: true }));
		});
	}

	it("selects saved voices by ID and clears the selection when the credential changes", async () => {
		change("live-voice", "__custom__");
		change("live-saved-voice", "voice_tutor");
		expect((container.querySelector("#live-voice-input") as HTMLInputElement).value).toBe("voice_tutor");
		act(() => container.querySelector("form")!.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true })));
		expect(live.start).toHaveBeenLastCalledWith(
			expect.objectContaining({ voice: { id: "voice_tutor" }, voiceDescription: "Warm", apiKeyID: "project-key" }),
		);
		await act(async () => change("live-key-selector", "vk-active"));
		expect(fetch).toHaveBeenLastCalledWith(
			"/bifrost/live/voices",
			expect.objectContaining({ headers: expect.objectContaining({ "x-bf-vk": "sk-bf-secret" }) }),
		);
		expect((container.querySelector("#live-voice-input") as HTMLInputElement).value).toBe("");
		expect(select("live-saved-voice").value).toBe("__manual__");
	});
	it("retains a created voice when directory refresh fails and retries only the list request", async () => {
		change("live-voice", "__custom__");
		await act(async () => container.querySelector<HTMLButtonElement>('[data-testid="live-voice-library"]')!.click());
		const formInput = (id: string, value: string) => {
			act(() => {
				const field = document.querySelector<HTMLInputElement | HTMLTextAreaElement>(`#${id}`)!;
				Object.getOwnPropertyDescriptor(Object.getPrototypeOf(field), "value")!.set!.call(field, value);
				field.dispatchEvent(new Event("input", { bubbles: true }));
			});
		};
		formInput("voice-create-name", "New tutor");
		formInput("voice-create-prompt", "Warm");
		const voice = { id: "voice_paid", name: "New tutor", prompt: "Warm" };
		vi.mocked(fetch)
			.mockResolvedValueOnce(new Response(JSON.stringify(voice), { status: 201 }))
			.mockRejectedValueOnce(new Error("directory offline"));
		const create = document.querySelector<HTMLButtonElement>('[data-testid="live-voice-create"]')!;
		await act(async () => create.click());
		expect(create.disabled).toBe(true);
		expect(document.querySelector('[role="dialog"]')?.textContent).toContain("voice_paid");
		expect(document.querySelector('[role="dialog"] [role="alert"]')?.textContent).toContain("directory offline");
		vi.mocked(fetch).mockResolvedValueOnce(new Response(JSON.stringify({ built_in: ["marin"], custom: [voice], writable: true })));
		const retry = Array.from(document.querySelectorAll<HTMLButtonElement>('[role="dialog"] button')).find((button) =>
			/try again|retry/i.test(button.textContent ?? ""),
		)!;
		await act(async () => retry.click());
		expect((container.querySelector("#live-voice-input") as HTMLInputElement).value).toBe("voice_paid");
		expect(
			vi.mocked(fetch).mock.calls.filter(([url, options]) => url === "/openai/v1/audio/voices" && options?.method === "POST"),
		).toHaveLength(1);
	});

	it("clears the selected voice immediately after deletion even when refreshing fails", async () => {
		change("live-voice", "__custom__");
		change("live-saved-voice", "voice_tutor");
		await act(async () => container.querySelector<HTMLButtonElement>('[data-testid="live-voice-library"]')!.click());
		const remove = Array.from(document.querySelectorAll<HTMLButtonElement>('[role="dialog"] button')).find((button) =>
			/delete upstream voice|deleteVoice/i.test(button.textContent ?? ""),
		)!;
		act(() => remove.click());
		vi.mocked(fetch)
			.mockResolvedValueOnce(new Response(JSON.stringify({ id: "voice_tutor", deleted: true })))
			.mockRejectedValueOnce(new Error("directory offline"));
		await act(async () => document.querySelector<HTMLButtonElement>('[data-testid="live-voice-delete-confirm"]')!.click());
		expect((container.querySelector("#live-voice-input") as HTMLInputElement).value).toBe("");
		expect(document.querySelector('[data-testid="live-voice-delete-confirm"]')).toBeNull();
		expect(document.querySelector('[role="dialog"] [role="alert"]')?.textContent).toContain("directory offline");
	});

	it("imports a voice through the directory and selects it without creating an upstream voice", async () => {
		change("live-voice", "__custom__");
		await act(async () => container.querySelector<HTMLButtonElement>('[data-testid="live-voice-library"]')!.click());
		for (const [id, value] of [
			["voice-import-id", "voice_imported"],
			["voice-import-name", "Imported tutor"],
		]) {
			act(() => {
				const field = document.querySelector<HTMLInputElement>(`#${id}`)!;
				Object.getOwnPropertyDescriptor(Object.getPrototypeOf(field), "value")!.set!.call(field, value);
				field.dispatchEvent(new Event("input", { bubbles: true }));
			});
		}
		vi.mocked(fetch).mockResolvedValueOnce(
			new Response(JSON.stringify({ built_in: ["marin"], custom: [{ id: "voice_imported", name: "Imported tutor" }], writable: true })),
		);
		await act(async () => document.querySelector<HTMLButtonElement>('[data-testid="live-voice-import"]')!.click());
		expect((container.querySelector("#live-voice-input") as HTMLInputElement).value).toBe("voice_imported");
		expect(fetch).toHaveBeenLastCalledWith("/bifrost/live/voices", expect.objectContaining({ method: "POST" }));
		expect(vi.mocked(fetch).mock.calls.some(([url]) => url === "/openai/v1/audio/voices")).toBe(false);
	});

	it("uses official dropdown values and leaves optional input fields empty", () => {
		expect(select("live-voice").value).toBe("marin");
		expect(Array.from(select("live-voice").options, (option) => option.value)).toEqual([
			"marin",
			"alloy",
			"future_catalog_voice",
			"__custom__",
			"__other__",
		]);
		expect(select("live-eagerness").value).toBe("medium");
		expect(Array.from(select("live-eagerness").options, (option) => option.value)).toEqual(["low", "medium", "high"]);
		act(() => container.querySelector("form")!.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true })));
		expect(live.start).toHaveBeenLastCalledWith(
			expect.objectContaining({ voice: "marin", speechEagerness: "medium", pace: "", gainDb: undefined }),
		);
		change("live-voice", "__custom__");
		act(() => container.querySelector("form")!.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true })));
		expect(live.start).toHaveBeenLastCalledWith(expect.objectContaining({ voice: "", gainDb: undefined }));
		input("live-voice-input", "voice_test");
		input("live-voice-description", "Warm, quiet.");
		input("live-pace", "Slightly slower");
		input("live-gain", "-2.5");
		change("live-eagerness", "low");
		act(() => container.querySelector("form")!.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true })));
		expect(live.start).toHaveBeenLastCalledWith(
			expect.objectContaining({
				voice: { id: "voice_test" },
				voiceDescription: "Warm, quiet.",
				pace: "Slightly slower",
				gainDb: -2.5,
				speechEagerness: "low",
			}),
		);
		change("live-voice", "__other__");
		input("live-voice-input", "future-voice");
		act(() => container.querySelector("form")!.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true })));
		expect(live.start).toHaveBeenLastCalledWith(expect.objectContaining({ voice: "future-voice", voiceDescription: undefined }));
		input("live-gain", "13");
		expect(container.querySelector<HTMLButtonElement>('button[type="submit"]')!.disabled).toBe(true);
	});

	it("only offers runtime instructions on a connected call and sends nonempty text", () => {
		expect(container.querySelector("#live-runtime-instruction")).toBeNull();
		live.state = { ...live.state, status: "connected" };
		act(() => root.render(<LivePlayground />));
		const button = container.querySelector<HTMLButtonElement>('[data-testid="live-append-instructions"]')!;
		expect(button.disabled).toBe(true);
		input("live-runtime-instruction", "Speak more slowly.");
		act(() => button.click());
		expect(live.appendInstructions).toHaveBeenCalledWith("Speak more slowly.");
		expect(button.disabled).toBe(true);
		expect(select("live-eagerness").disabled).toBe(true);
	});

	it("requires a configured provider and one of its listed models, resetting the model when switching providers", () => {
		change("live-delegation-mode", "client");
		expect(select("live-client-provider").dataset.source).toBe("configured");
		expect(select("live-client-model").disabled).toBe(true);
		expect(select("live-client-model").dataset.allowCustom).toBe("false");
		change("live-client-provider", "gemini");
		expect(select("live-client-model").disabled).toBe(false);
		expect(select("live-client-model").dataset.provider).toBe("gemini");
		change("live-client-model", "gemini-model");
		expect(select("live-client-model").value).toBe("gemini-model");
		change("live-client-provider", "anthropic");
		expect(select("live-client-model").dataset.provider).toBe("anthropic");
		expect(select("live-client-model").value).toBe("");
		expect(container.querySelector<HTMLButtonElement>('button[type="submit"]')?.disabled).toBe(true);
		change("live-client-model", "anthropic-model");
		expect(container.querySelector<HTMLButtonElement>('button[type="submit"]')?.disabled).toBe(false);
	});
	it("saves only explicit local history and resumes through either native or text mode", () => {
		const submit = () =>
			act(() => container.querySelector("form")!.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true })));
		const click = (testId: string) => act(() => container.querySelector<HTMLButtonElement>(`[data-testid="${testId}"]`)!.click());
		const model = () =>
			container.querySelector<HTMLSelectElement>("#live-model") ?? container.querySelector<HTMLSelectElement>('[data-provider="openai"]')!;
		// A new call has no local history until the user commands a save.
		const checkbox = container.querySelector<HTMLInputElement>("#live-store")!;
		act(() => checkbox.click());
		submit();
		expect(live.start).toHaveBeenCalledWith(expect.objectContaining({ store: true }));
		live.state = { status: "closed", id: "live_source", finalized: true, stored: true } as LiveState;
		live.transcript = [{ role: "user", text: "My name is Alex.", startMs: 0, endMs: 100 }];
		act(() => root.render(<LivePlayground />));
		expect(window.localStorage.length).toBe(0);
		click("live-save-history");
		const saved = window.localStorage.getItem("bifrost-live-history-v1")!;
		expect(saved).toContain("My name is Alex.");
		expect(saved).not.toContain("virtualKey");
		click("live-history-text");
		expect(model().disabled).toBe(false);
		submit();
		expect(live.start).toHaveBeenLastCalledWith(
			expect.objectContaining({
				input: [{ type: "message", role: "user", content: [{ type: "input_text", text: "My name is Alex." }] }],
				forkSessionId: undefined,
			}),
		);
		click("live-history-fork");
		expect(model().disabled).toBe(true);
		expect(container.querySelector<HTMLSelectElement>("#live-voice")!.disabled).toBe(true);
		submit();
		expect(live.start).toHaveBeenLastCalledWith(expect.objectContaining({ forkSessionId: "live_source", model: "gpt-live-1.2" }));
		// A fresh page can load the saved record without retaining the virtual key.
		act(() => root.unmount());
		root = createRoot(container);
		act(() => root.render(<LivePlayground />));
		expect(container.querySelector('[data-testid="live-history-fork"]')).not.toBeNull();
		expect(container.querySelector<HTMLInputElement>("#live-key")!.value).toBe("");
	});

	it("does not offer native forking when OpenAI did not confirm storage", () => {
		act(() => container.querySelector("form")!.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true })));
		live.state = { status: "closed", id: "live_unstored", finalized: true, stored: false } as LiveState;
		live.transcript = [{ role: "user", text: "hello", startMs: 0, endMs: 100 }];
		act(() => root.render(<LivePlayground />));
		act(() => container.querySelector<HTMLButtonElement>('[data-testid="live-save-history"]')!.click());
		expect(container.querySelector<HTMLButtonElement>('[data-testid="live-history-fork"]')!.disabled).toBe(true);
		expect(container.querySelector<HTMLButtonElement>('[data-testid="live-history-text"]')!.disabled).toBe(false);
	});
	it("selects a virtual key by name, resolves its credential, and does not render its value", () => {
		change("live-key-selector", "vk-active");
		expect(container.textContent).not.toContain("sk-bf-secret");
		act(() => container.querySelector("form")!.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true })));
		expect(live.start).toHaveBeenLastCalledWith(expect.objectContaining({ virtualKey: "sk-bf-secret" }));
		change("live-key-selector", "vk-inactive");
		expect(container.querySelector<HTMLButtonElement>('button[type="submit"]')!.disabled).toBe(true);
	});

	it("keeps manual key entry for users without governance list permission", () => {
		keys.access = false;
		act(() => root.render(<LivePlayground />));
		expect(container.querySelector('[data-testid="live-key-selector"]')).toBeNull();
		expect(container.querySelector<HTMLInputElement>("#live-key")?.type).toBe("password");
	});
});