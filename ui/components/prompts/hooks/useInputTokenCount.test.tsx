// @vitest-environment jsdom
import { Message } from "@/lib/message";
import { act } from "react";
import { createRoot } from "react-dom/client";
import { afterEach, describe, expect, it, vi } from "vitest";
import { buildTokenCountBody, parseTokenCount, tokenCountKey, useInputTokenCount } from "./useInputTokenCount";

vi.mock("@/lib/utils/basePath", () => ({ getBasePath: () => "/base" }));
vi.mock("@/lib/store", () => ({}));
vi.mock("@/lib/i18n", () => ({ default: { t: (key: string) => key } }));

const config = {
	provider: "provider",
	model: "model",
	apiKeyId: "sk-bf-test",
	modelParams: { stream: true, max_tokens: 50, temperature: 0.2, reasoning: { effort: "low" } },
	variables: { name: "Ada" },
	customHeaders: { "X-Test": "ok" },
};

it("resolves history and draft and removes streaming", () => {
	const body = buildTokenCountBody([Message.system("Hi {{name}}")], Message.request("{{name}}"), config);
	expect(Object.keys(body).sort()).toEqual(["input", "model", "reasoning"]);
	expect(body.model).toBe("provider/model");
	expect(JSON.stringify(body.input)).toContain("Hi Ada");
	expect(JSON.stringify(body.input)).not.toContain("{{name}}");
});

it("hashes equivalent objects together and separates headers and input order", () => {
	const body = { input: [1, 2], extra: { a: 1, b: 2 } };
	const key = tokenCountKey(body, {});
	expect(tokenCountKey({ extra: { b: 2, a: 1 }, input: [1, 2] }, {})).toBe(key);
	expect(tokenCountKey({ ...body, input: [2, 1] }, {})).not.toBe(key);
	expect(tokenCountKey(body, { Authorization: "different" })).not.toBe(key);
});

it("accepts nonnegative integer counts and ignores unsupported or malformed responses", () => {
	expect(parseTokenCount({ input_tokens: 0 })).toBe(0);
	expect(parseTokenCount({ input_tokens: 123 })).toBe(123);
	for (const data of [
		null,
		{},
		{ error: { code: "unsupported_operation" }, input_tokens: 0 },
		{ input_tokens: -1 },
		{ input_tokens: 1.5 },
		{ input_tokens: "42" },
	])
		expect(parseTokenCount(data)).toBeNull();
});

describe("useInputTokenCount", () => {
	afterEach(() => {
		vi.useRealTimers();
		vi.unstubAllGlobals();
	});
	function setup() {
		vi.useFakeTimers();
		vi.stubGlobal("IS_REACT_ACT_ENVIRONMENT", true);
		const fetch = vi.fn().mockResolvedValue({ ok: true, json: async () => ({ input_tokens: 42 }) });
		vi.stubGlobal("fetch", fetch);
		const container = document.createElement("div");
		const root = createRoot(container);
		function Probe({ pending, streaming, model }: { pending?: Message; streaming: boolean; model: string }) {
			return useInputTokenCount(history, pending, model === config.model ? config : { ...config, model }, streaming);
		}
		const history: Message[] = [];
		const render = (draft: string, streaming = false, model = config.model) => {
			const pending = draft ? Message.request(draft) : undefined;
			return act(() => root.render(<Probe {...{ pending, streaming, model }} />));
		};
		const advance = (ms = 600) =>
			act(async () => {
				await vi.advanceTimersByTimeAsync(ms);
			});
		return { render, advance, fetch, container, unmount: () => act(() => root.unmount()) };
	}
	it("debounces, reuses counts, and sends run headers", async () => {
		const { render, advance, fetch, container, unmount } = setup();
		render("");
		await advance();
		render("hi", true);
		await advance();
		render("hi", false, "");
		await advance();
		render("hi");
		await advance(599);
		render("hello");
		await advance(599);
		expect(fetch).not.toHaveBeenCalled();
		await advance(1);
		expect(fetch).toHaveBeenCalledWith(
			`${window.location.origin}/base/v1/responses/input_tokens`,
			expect.objectContaining({ method: "POST", headers: expect.objectContaining({ Authorization: "Bearer sk-bf-test", "X-Test": "ok" }) }),
		);
		expect(container.textContent).toBe("42");
		render("hello ");
		await advance();
		render("hello");
		await advance();
		expect(fetch).toHaveBeenCalledTimes(2);
		unmount();
	});
	it("aborts obsolete and unmounted requests and hides errors", async () => {
		const { render, advance, fetch, container, unmount } = setup();
		fetch.mockImplementation(() => new Promise(() => {}));
		render("one");
		await advance();
		expect(container.textContent).toBe("loading");
		fetch.mockResolvedValueOnce({ ok: false });
		render("two");
		await advance();
		expect(fetch.mock.calls[0][1].signal.aborted).toBe(true);
		expect(container.textContent).toBe("");
		render("three");
		await advance();
		unmount();
		expect(fetch.mock.calls[2][1].signal.aborted).toBe(true);
	});
});