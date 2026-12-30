// @vitest-environment jsdom
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { ErrorComponent } from "./__error";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

describe("ErrorComponent reload control", () => {
	let container: HTMLDivElement;
	let root: Root;
	const reload = vi.fn();
	const originalLocation = window.location;

	beforeEach(() => {
		reload.mockReset();
		Object.defineProperty(window, "location", { configurable: true, value: { ...originalLocation, reload } });
		container = document.createElement("div");
		document.body.appendChild(container);
		root = createRoot(container);
	});

	afterEach(() => {
		act(() => root.unmount());
		container.remove();
		Object.defineProperty(window, "location", { configurable: true, value: originalLocation });
	});

	it("reloads the page when the reload button is clicked", () => {
		act(() => root.render(<ErrorComponent error={new Error("boom")} />));
		const button = container.querySelector<HTMLButtonElement>('[data-testid="error-reload-btn"]');
		expect(button).not.toBeNull();
		expect(reload).not.toHaveBeenCalled();
		act(() => button!.click());
		expect(reload).toHaveBeenCalledTimes(1);
	});
});