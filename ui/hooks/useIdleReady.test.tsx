// @vitest-environment jsdom
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { useIdleReady } from "./useIdleReady";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

let latest: boolean | undefined;

function Probe({ timeoutMs }: { timeoutMs?: number }) {
	latest = useIdleReady(timeoutMs);
	return null;
}

let root: Root;
const win = window as unknown as Record<string, unknown>;

function mount(timeoutMs?: number) {
	root = createRoot(document.createElement("div"));
	act(() => root.render(<Probe timeoutMs={timeoutMs} />));
}

describe("useIdleReady", () => {
	beforeEach(() => {
		vi.useFakeTimers();
		latest = undefined;
	});
	afterEach(() => {
		act(() => root.unmount());
		delete win.requestIdleCallback;
		delete win.cancelIdleCallback;
		vi.restoreAllMocks();
		vi.useRealTimers();
	});

	describe("with requestIdleCallback", () => {
		let callbacks: Map<number, () => void>;
		let request: ReturnType<typeof vi.fn>;
		let cancel: ReturnType<typeof vi.fn>;

		beforeEach(() => {
			callbacks = new Map();
			let nextId = 1;
			request = vi.fn((cb: () => void) => {
				const id = nextId++;
				callbacks.set(id, cb);
				return id;
			});
			cancel = vi.fn((id: number) => {
				callbacks.delete(id);
			});
			win.requestIdleCallback = request;
			win.cancelIdleCallback = cancel;
		});

		it("is false first and true once the idle callback runs, passing timeoutMs", () => {
			mount(900);
			expect(latest).toBe(false);
			expect(request).toHaveBeenCalledTimes(1);
			expect(request.mock.calls[0][1]).toEqual({ timeout: 900 });
			act(() => callbacks.get(1)!());
			expect(latest).toBe(true);
		});

		it("defaults the idle timeout to 1500ms", () => {
			mount();
			expect(request.mock.calls[0][1]).toEqual({ timeout: 1500 });
		});

		it("cancels the pending idle callback on unmount", () => {
			mount();
			act(() => root.unmount());
			expect(cancel).toHaveBeenCalledWith(1);
			root = createRoot(document.createElement("div"));
		});

		it("cancels the previous pending callback when timeoutMs changes", () => {
			mount(100);
			act(() => root.render(<Probe timeoutMs={200} />));
			expect(cancel).toHaveBeenCalledWith(1);
			expect(request).toHaveBeenCalledTimes(2);
			expect(request.mock.calls[1][1]).toEqual({ timeout: 200 });
			expect(callbacks.has(1)).toBe(false);
		});
	});

	describe("without requestIdleCallback", () => {
		it("becomes true after the timer fallback", () => {
			mount(5000);
			expect(latest).toBe(false);
			act(() => {
				vi.advanceTimersByTime(199);
			});
			expect(latest).toBe(false);
			act(() => {
				vi.advanceTimersByTime(1);
			});
			expect(latest).toBe(true);
		});

		it("clears the fallback timer on unmount", () => {
			const clearSpy = vi.spyOn(window, "clearTimeout");
			mount();
			act(() => root.unmount());
			expect(clearSpy).toHaveBeenCalled();
			expect(vi.getTimerCount()).toBe(0);
			root = createRoot(document.createElement("div"));
		});

		it("clears the pending timer when timeoutMs changes", () => {
			mount(100);
			act(() => root.render(<Probe timeoutMs={200} />));
			expect(vi.getTimerCount()).toBe(1);
		});
	});
});