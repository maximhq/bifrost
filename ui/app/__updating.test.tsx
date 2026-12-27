// @vitest-environment jsdom
import { __resetSkewForTests, reportSkew } from "@/lib/utils/versionSkew";
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { SkewBanner, SkewScreen } from "./__updating";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

/** Settles the skew probe: a missing-asset 404 from Bifrost is "upgrade", anything else is "blocked". */
async function settleSkew(cause: "upgrade" | "blocked") {
	vi.stubGlobal(
		"fetch",
		vi.fn(async (url: string) => {
			if (String(url).includes("/assets/")) {
				return cause === "upgrade"
					? new Response("404 - Static asset not found", { status: 404 })
					: new Response("<html></html>", { status: 200 });
			}
			throw new Error("offline");
		}),
	);
	await act(async () => {
		reportSkew("hard", `${window.location.origin}/assets/chunk-abc.js`);
		await new Promise((resolve) => setTimeout(resolve, 0));
	});
}

describe("skew screens and banners reload controls", () => {
	let container: HTMLDivElement;
	let root: Root;
	const reload = vi.fn();
	const originalLocation = window.location;

	beforeEach(() => {
		__resetSkewForTests();
		reload.mockReset();
		Object.defineProperty(window, "location", { configurable: true, value: { ...originalLocation, reload } });
		container = document.createElement("div");
		document.body.appendChild(container);
		root = createRoot(container);
	});

	afterEach(() => {
		act(() => root.unmount());
		container.remove();
		vi.unstubAllGlobals();
		__resetSkewForTests();
		Object.defineProperty(window, "location", { configurable: true, value: originalLocation });
	});

	function clickReload(testId: string) {
		const button = container.querySelector<HTMLButtonElement>(`[data-testid="${testId}"]`);
		expect(button).not.toBeNull();
		expect(reload).not.toHaveBeenCalled();
		act(() => button!.click());
		expect(reload).toHaveBeenCalledTimes(1);
	}

	it("updating screen reload button reloads", async () => {
		await settleSkew("upgrade");
		act(() => root.render(<SkewScreen />));
		clickReload("updating-reload-btn");
	});

	it("load-failed screen reload button reloads", async () => {
		await settleSkew("blocked");
		act(() => root.render(<SkewScreen />));
		clickReload("load-failed-reload-btn");
	});

	it("updating banner reload button reloads", async () => {
		await settleSkew("upgrade");
		act(() => root.render(<SkewBanner />));
		clickReload("updating-banner-reload-btn");
	});

	it("load-failed banner reload button reloads", async () => {
		await settleSkew("blocked");
		act(() => root.render(<SkewBanner />));
		clickReload("load-failed-banner-reload-btn");
	});
});