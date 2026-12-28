// @vitest-environment jsdom
import { act, useEffect, useState } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, describe, expect, it, vi } from "vitest";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const lifecycle = { mounts: 0, unmounts: 0 };

vi.mock("@/components/rssSourcesSheet", () => ({
	default: function StubSheet({ open }: { open: boolean }) {
		// Stands in for state the real sheet keeps while a delete is in flight.
		const [pending] = useState(() => `pending-${++lifecycle.mounts}`);
		useEffect(
			() => () => {
				lifecycle.unmounts++;
			},
			[],
		);
		return <div data-testid="rss-sheet" data-open={String(open)} data-pending={pending} />;
	},
}));

const { RSSSourcesSheetHost } = await import("./notificationCenter");

let container: HTMLDivElement | null = null;
let root: Root | null = null;

async function render(open: boolean) {
	if (!container) {
		container = document.createElement("div");
		document.body.appendChild(container);
		root = createRoot(container);
	}
	await act(async () => {
		root!.render(<RSSSourcesSheetHost open={open} onClose={() => {}} />);
	});
}

afterEach(() => {
	act(() => root?.unmount());
	container?.remove();
	container = null;
	root = null;
});

describe("RSSSourcesSheetHost", () => {
	it("loads nothing until first opened, then keeps the sheet and its pending state across close and reopen", async () => {
		await render(false);
		expect(container!.querySelector('[data-testid="rss-sheet"]')).toBeNull();

		await render(true);
		await vi.waitFor(() => expect(container!.querySelector('[data-testid="rss-sheet"]')).not.toBeNull());
		const pending = container!.querySelector('[data-testid="rss-sheet"]')!.getAttribute("data-pending");

		await render(false);
		expect(lifecycle.unmounts).toBe(0);
		expect(container!.querySelector('[data-testid="rss-sheet"]')!.getAttribute("data-open")).toBe("false");

		await render(true);
		expect(container!.querySelector('[data-testid="rss-sheet"]')!.getAttribute("data-pending")).toBe(pending);
		expect(lifecycle.mounts).toBe(1);
	});
});
describe("RSSSourcesSheetHost when the sheet's code fails to load", () => {
	it("renders nothing in place of the sheet and leaves the rest of the page up", async () => {
		vi.resetModules();
		vi.doMock("@/components/rssSourcesSheet", () =>
			Promise.reject(new TypeError("Failed to fetch dynamically imported module: http://h/assets/rssSourcesSheet-1.js")),
		);
		const { RSSSourcesSheetHost: Host } = await import("./notificationCenter");
		const consoleError = vi.spyOn(console, "error").mockImplementation(() => {});
		let uncaught: unknown = null;
		container = document.createElement("div");
		document.body.appendChild(container);
		root = createRoot(container, {
			onUncaughtError: (error) => {
				uncaught = error;
			},
		});
		await act(async () => {
			root!.render(
				<div>
					<p data-testid="page">page</p>
					<Host open onClose={() => {}} />
				</div>,
			);
		});
		await act(async () => {
			await new Promise((r) => setTimeout(r, 0));
		});
		consoleError.mockRestore();
		vi.doUnmock("@/components/rssSourcesSheet");
		expect(uncaught).toBeNull();
		expect(container.querySelector('[data-testid="page"]')).not.toBeNull();
	});
});