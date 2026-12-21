// @vitest-environment jsdom
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { RELATIVE_TIME_TICK_MS, useRelativeTimeTick } from "./useRelativeTimeTick";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const seen: Record<string, number> = {};

function Probe({ name }: { name: string }) {
	seen[name] = useRelativeTimeTick();
	return null;
}

let roots: Root[] = [];

function mount(name: string): Root {
	const root = createRoot(document.createElement("div"));
	act(() => root.render(<Probe name={name} />));
	roots.push(root);
	return root;
}

describe("useRelativeTimeTick", () => {
	beforeEach(() => {
		vi.useFakeTimers();
		roots = [];
	});
	afterEach(() => {
		for (const r of roots) act(() => r.unmount());
		vi.restoreAllMocks();
		vi.useRealTimers();
	});

	it("advances every interval for every subscriber from one timer", () => {
		const setIntervalSpy = vi.spyOn(globalThis, "setInterval");
		mount("a");
		mount("b");
		const start = seen.a;
		expect(setIntervalSpy).toHaveBeenCalledTimes(1);

		act(() => vi.advanceTimersByTime(RELATIVE_TIME_TICK_MS));
		expect(seen.a).toBe(start + 1);
		expect(seen.b).toBe(start + 1);
	});

	it("does not advance while the tab is hidden", () => {
		vi.spyOn(document, "hidden", "get").mockReturnValue(true);
		mount("a");
		const start = seen.a;
		act(() => vi.advanceTimersByTime(RELATIVE_TIME_TICK_MS * 3));
		expect(seen.a).toBe(start);
	});

	it("stops its timer when the last subscriber leaves", () => {
		const clearSpy = vi.spyOn(globalThis, "clearInterval");
		const root = mount("a");
		act(() => root.unmount());
		roots = [];
		expect(clearSpy).toHaveBeenCalledTimes(1);
	});
});