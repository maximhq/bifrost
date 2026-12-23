// @vitest-environment jsdom
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { TruncatedLabel } from "./truncatedLabel";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

function setElementWidths(el: HTMLElement, scrollWidth: number, clientWidth: number) {
	Object.defineProperty(el, "scrollWidth", { configurable: true, value: scrollWidth });
	Object.defineProperty(el, "clientWidth", { configurable: true, value: clientWidth });
}

function dispatchPointerEnter(el: HTMLElement) {
	// React maps onPointerEnter to pointerover when PointerEvent exists and mouseover in jsdom when absent.
	el.dispatchEvent(new MouseEvent("mouseover", { bubbles: true }));
	el.dispatchEvent(new MouseEvent("pointerover", { bubbles: true }));
}

function dispatchPointerLeave(el: HTMLElement) {
	el.dispatchEvent(new MouseEvent("mouseout", { bubbles: true }));
	el.dispatchEvent(new MouseEvent("pointerout", { bubbles: true }));
	// What a browser sends on the element itself; Radix tracks hoverable content from it.
	el.dispatchEvent(new MouseEvent("pointerleave", { bubbles: false, clientX: 0, clientY: 0 }));
}

describe("TruncatedLabel", () => {
	let container: HTMLDivElement;
	let root: Root;
	const originalResizeObserver = globalThis.ResizeObserver;
	let resizeObserverCalls = 0;

	beforeEach(() => {
		resizeObserverCalls = 0;
		globalThis.ResizeObserver = class MockResizeObserver {
			constructor() {
				resizeObserverCalls += 1;
			}
			observe() {}
			unobserve() {}
			disconnect() {}
		} as unknown as typeof ResizeObserver;

		container = document.createElement("div");
		document.body.appendChild(container);
		root = createRoot(container);
	});

	afterEach(async () => {
		await act(async () => {
			root.unmount();
		});
		container.remove();
		globalThis.ResizeObserver = originalResizeObserver;
	});

	it("mounts 50 labels without creating any ResizeObserver instances", async () => {
		await act(async () => {
			root.render(
				<div>
					{Array.from({ length: 50 }, (_, i) => (
						<TruncatedLabel key={i} data-testid={`label-${i}`}>
							model-name-{i}
						</TruncatedLabel>
					))}
				</div>,
			);
		});

		expect(resizeObserverCalls).toBe(0);
		expect(document.querySelector('[data-slot="tooltip-content"]')).toBeNull();
	});

	it("does not show a tooltip when the label is not truncated", async () => {
		const onPointerEnter = vi.fn();
		await act(async () => {
			root.render(
				<TruncatedLabel data-testid="short-label" onPointerEnter={onPointerEnter}>
					short
				</TruncatedLabel>,
			);
		});

		const el = container.querySelector('[data-testid="short-label"]') as HTMLSpanElement;
		setElementWidths(el, 50, 100);

		await act(async () => {
			dispatchPointerEnter(el);
		});

		expect(onPointerEnter).toHaveBeenCalledTimes(1);
		expect(document.querySelector('[data-slot="tooltip-content"]')).toBeNull();
	});

	it("checks truncation lazily on pointerenter and shows the tooltip only while truncated", async () => {
		await act(async () => {
			root.render(<TruncatedLabel data-testid="long-label">very-long-model-identifier-that-overflows</TruncatedLabel>);
		});

		const el = container.querySelector('[data-testid="long-label"]') as HTMLSpanElement;
		setElementWidths(el, 240, 80);

		await act(async () => {
			dispatchPointerEnter(el);
		});

		const tooltip = document.querySelector('[data-slot="tooltip-content"]');
		expect(tooltip).not.toBeNull();
		expect(tooltip?.textContent).toContain("very-long-model-identifier-that-overflows");

		const currentEl = container.querySelector('[data-testid="long-label"]') as HTMLSpanElement;
		await act(async () => {
			dispatchPointerLeave(currentEl);
		});
		// Leaving the label alone keeps the tooltip: the pointer may be on its way into the content.
		expect(document.querySelector('[data-slot="tooltip-content"]')).not.toBeNull();
		// Moving away from both the label and the content closes it.
		await act(async () => {
			document.dispatchEvent(new MouseEvent("pointermove", { bubbles: true, clientX: 900, clientY: 900 }));
		});
		expect(document.querySelector('[data-slot="tooltip-content"]')).toBeNull();

		// If the container later widens so the text fits, hovering again must not open the tooltip.
		setElementWidths(currentEl, 80, 240);
		await act(async () => {
			dispatchPointerEnter(currentEl);
		});
		expect(document.querySelector('[data-slot="tooltip-content"]')).toBeNull();
	});

	it("shows the tooltip lazily on focus when truncated and closes on blur", async () => {
		await act(async () => {
			root.render(
				<TruncatedLabel tabIndex={0} data-testid="focus-label">
					focusable-truncated-text
				</TruncatedLabel>,
			);
		});

		const el = container.querySelector('[data-testid="focus-label"]') as HTMLSpanElement;
		setElementWidths(el, 200, 60);

		await act(async () => {
			el.focus();
		});

		expect(document.querySelector('[data-slot="tooltip-content"]')?.textContent).toContain("focusable-truncated-text");

		const currentEl = container.querySelector('[data-testid="focus-label"]') as HTMLSpanElement;
		await act(async () => {
			currentEl.blur();
		});
		expect(document.querySelector('[data-slot="tooltip-content"]')).toBeNull();
	});
});