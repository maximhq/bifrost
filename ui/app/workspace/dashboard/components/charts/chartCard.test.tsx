// @vitest-environment jsdom
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { ChartCard, DrawAllChartsContext } from "./chartCard";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

let notify: ((entries: { isIntersecting: boolean }[]) => void) | undefined;
const observed = vi.fn();
const disconnected = vi.fn();

class FakeIntersectionObserver {
	constructor(callback: typeof notify, options: { root: Element | null }) {
		notify = callback;
		observed(options.root);
	}
	observe() {}
	disconnect() {
		disconnected();
	}
}

let host: HTMLDivElement;
let root: Root;

const chart = () => host.querySelector("[data-chart]");
const skeleton = () => host.querySelector('[data-testid="card-chart-skeleton"]');
const render = async ({ loading = false, drawAll = false } = {}) =>
	act(async () =>
		root.render(
			<div data-radix-scroll-area-viewport="">
				<DrawAllChartsContext value={drawAll}>
					<ChartCard title="Volume" testId="card" loading={loading}>
						<svg data-chart="" />
					</ChartCard>
				</DrawAllChartsContext>
			</div>,
		),
	);

describe("ChartCard", () => {
	beforeEach(() => {
		vi.stubGlobal("IntersectionObserver", FakeIntersectionObserver);
		observed.mockClear();
		disconnected.mockClear();
		host = document.createElement("div");
		root = createRoot(host);
	});
	afterEach(() => {
		act(() => root.unmount());
		vi.unstubAllGlobals();
	});

	it("draws the chart when the card nears the visible part of its scroll area, and keeps it", async () => {
		await render();
		expect(observed).toHaveBeenCalledWith(host.firstElementChild);
		expect(chart()).toBeNull();
		expect(host.textContent).toContain("Volume");

		await act(async () => notify?.([{ isIntersecting: false }]));
		expect(chart()).toBeNull();
		await act(async () => notify?.([{ isIntersecting: true }]));
		expect(chart()).not.toBeNull();
		expect(disconnected).toHaveBeenCalled();
	});

	it("draws at once after a refetch when the card was already seen", async () => {
		await render({ loading: true });
		expect(skeleton()).not.toBeNull();
		await act(async () => notify?.([{ isIntersecting: true }]));
		expect(chart()).toBeNull();
		await render();
		expect(chart()).not.toBeNull();
		await render({ loading: true });
		await render();
		expect(chart()).not.toBeNull();
	});

	it("marks only a card that is waiting for data as loading", async () => {
		await render();
		expect(chart()).toBeNull();
		expect(skeleton()).toBeNull();
	});

	it("draws an unseen chart during an export", async () => {
		await render({ drawAll: true });
		expect(chart()).not.toBeNull();
	});

	it("draws every chart where IntersectionObserver is missing", async () => {
		vi.stubGlobal("IntersectionObserver", undefined);
		await render();
		expect(chart()).not.toBeNull();
	});
});