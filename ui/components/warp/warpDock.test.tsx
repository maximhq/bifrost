// @vitest-environment jsdom
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

vi.mock("@/lib/contexts/warpContext", () => ({ useWarp: () => ({ isOpen: true, close: () => {} }) }));
const viewport = vi.hoisted(() => ({ narrow: false }));
vi.mock("@/hooks/use-mobile", () => ({ useIsNarrowerThan: () => viewport.narrow }));
vi.mock("@/components/ui/sheet", () => ({
	Sheet: ({ children }: { children: React.ReactNode }) => <div>{children}</div>,
	SheetContent: ({ children }: { children: React.ReactNode }) => <div>{children}</div>,
	SheetTitle: () => null,
	SheetDescription: () => null,
}));
vi.mock("@/components/warp/warpPanel", () => ({ default: () => <div data-testid="warp-panel" /> }));

const { default: WarpDock } = await import("./warpDock");

// Panel bounds from warpDock.tsx: min 320, default 400, max = min(half the container, container - 360).
let containerWidth = 1600;
let resize: (() => void) | null = null;

class FakeResizeObserver {
	constructor(cb: () => void) {
		resize = cb;
	}
	observe() {}
	unobserve() {}
	disconnect() {}
}

let container: HTMLDivElement | null = null;
let root: Root | null = null;

function handle() {
	return container!.querySelector<HTMLDivElement>('[data-testid="warp-dock-resize-handle"]')!;
}
const valueNow = () => Number(handle().getAttribute("aria-valuenow"));

function fire(target: Element, type: string, { pointerId = 1, ...init }: Record<string, unknown> = {}) {
	const event = new MouseEvent(type, { bubbles: true, cancelable: true, ...init });
	Object.defineProperty(event, "pointerId", { value: pointerId });
	act(() => {
		target.dispatchEvent(event);
	});
}

function key(k: string) {
	act(() => {
		handle().dispatchEvent(new KeyboardEvent("keydown", { key: k, bubbles: true, cancelable: true }));
	});
}

function setContainerWidth(width: number) {
	containerWidth = width;
	act(() => resize?.());
}

function rerender() {
	act(() => {
		root!.render(
			<WarpDock>
				<p>page</p>
			</WarpDock>,
		);
	});
}

beforeEach(async () => {
	containerWidth = 1600;
	viewport.narrow = false;
	vi.stubGlobal("ResizeObserver", FakeResizeObserver);
	vi.spyOn(HTMLElement.prototype, "getBoundingClientRect").mockImplementation(
		() => ({ left: 0, right: containerWidth, width: containerWidth, top: 0, bottom: 800, height: 800, x: 0, y: 0, toJSON() {} }) as DOMRect,
	);
	const captured = new Set<number>();
	HTMLElement.prototype.setPointerCapture = (id: number) => void captured.add(id);
	HTMLElement.prototype.releasePointerCapture = (id: number) => void captured.delete(id);
	HTMLElement.prototype.hasPointerCapture = (id: number) => captured.has(id);
	container = document.createElement("div");
	document.body.appendChild(container);
	root = createRoot(container);
	await act(async () => {
		root!.render(
			<WarpDock>
				<p>page</p>
			</WarpDock>,
		);
	});
});

afterEach(() => {
	act(() => root?.unmount());
	container?.remove();
	vi.restoreAllMocks();
	vi.unstubAllGlobals();
});

describe("WarpDock resize handle", () => {
	it("keeps a dragged width between the minimum and the container-based maximum", () => {
		fire(handle(), "pointerdown", { button: 0, clientX: 1200 });
		fire(handle(), "pointermove", { clientX: 0 });
		expect(valueNow()).toBe(800);
		fire(handle(), "pointermove", { clientX: 1590 });
		expect(valueNow()).toBe(320);
		fire(handle(), "pointerup", {});
	});

	it("releases pointer capture and leaves the dragging state on pointer cancel", () => {
		fire(handle(), "pointerdown", { button: 0, clientX: 1200 });
		expect(handle().hasPointerCapture(1)).toBe(true);
		expect(handle().getAttribute("data-dragging")).toBe("true");
		fire(handle(), "pointercancel", {});
		expect(handle().hasPointerCapture(1)).toBe(false);
		expect(handle().hasAttribute("data-dragging")).toBe(false);
		fire(handle(), "pointermove", { clientX: 0 });
		expect(valueNow()).toBe(400);
	});

	it("reports and resizes from the rendered width after the container shrinks", () => {
		fire(handle(), "pointerdown", { button: 0, clientX: 1200 });
		fire(handle(), "pointermove", { clientX: 800 });
		fire(handle(), "pointerup", {});
		expect(valueNow()).toBe(800);

		setContainerWidth(1000);
		expect(valueNow()).toBe(500);
		expect(Number(handle().getAttribute("aria-valuemax"))).toBe(500);

		key("ArrowRight");
		expect(valueNow()).toBe(476);
	});

	it("resets inside the bounds with Home and a double click", () => {
		setContainerWidth(700);
		// max = max(320, min(350, 700 - 360)) = 340, below the 400 default.
		key("Home");
		expect(valueNow()).toBe(340);
		setContainerWidth(1600);
		fire(handle(), "pointerdown", { button: 0, clientX: 1200 });
		fire(handle(), "pointermove", { clientX: 900 });
		fire(handle(), "pointerup", {});
		expect(valueNow()).toBe(700);
		fire(handle(), "dblclick", {});
		expect(valueNow()).toBe(400);
	});

	it("ends a drag when the handle goes away mid-drag, so hovering the new handle does not resize", () => {
		fire(handle(), "pointerdown", { button: 0, clientX: 1200 });
		viewport.narrow = true;
		rerender();
		expect(container!.querySelector('[data-testid="warp-dock-resize-handle"]')).toBeNull();
		viewport.narrow = false;
		rerender();
		fire(handle(), "pointermove", { clientX: 900 });
		expect(valueNow()).toBe(400);
		expect(handle().hasAttribute("data-dragging")).toBe(false);
	});

	it("ends a drag when the handle loses pointer capture", () => {
		fire(handle(), "pointerdown", { button: 0, clientX: 1200 });
		fire(handle(), "lostpointercapture", {});
		expect(handle().hasAttribute("data-dragging")).toBe(false);
		fire(handle(), "pointermove", { clientX: 900 });
		expect(valueNow()).toBe(400);
	});

	it("lets only the pointer that started the drag resize or end it", () => {
		fire(handle(), "pointerdown", { button: 0, clientX: 1200, pointerId: 1 });
		fire(handle(), "pointerdown", { button: 0, clientX: 1300, pointerId: 2 });
		expect(handle().hasPointerCapture(2)).toBe(false);
		fire(handle(), "pointermove", { clientX: 1000, pointerId: 2 });
		expect(valueNow()).toBe(400);
		fire(handle(), "pointerup", { pointerId: 2 });
		expect(handle().getAttribute("data-dragging")).toBe("true");
		fire(handle(), "pointermove", { clientX: 900, pointerId: 1 });
		expect(valueNow()).toBe(700);
		fire(handle(), "pointerup", { pointerId: 1 });
		expect(handle().hasAttribute("data-dragging")).toBe(false);
	});
});