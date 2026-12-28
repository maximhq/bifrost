// @vitest-environment jsdom
import { act, type ComponentType } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const canvasState = vi.hoisted(() => ({
	importCount: 0,
	renderedProps: [] as Record<string, unknown>[],
	release: (() => {}) as () => void,
	gate: Promise.resolve(),
}));

function mockCanvas() {
	vi.doMock("./logsVolumeChartCanvas", async () => {
		canvasState.importCount += 1;
		await canvasState.gate;
		return {
			default: (props: Record<string, unknown>) => {
				canvasState.renderedProps.push(props);
				return <div data-testid="stub-canvas" />;
			},
		};
	});
}

type ChartProps = Parameters<typeof import("./logsVolumeChart").LogsVolumeChart>[0];

let LogsVolumeChart: ComponentType<ChartProps>;
let container: HTMLDivElement;
let root: Root;

const baseProps: ChartProps = {
	data: { buckets: [], bucket_size_seconds: 60 } as unknown as ChartProps["data"],
	loading: false,
	onTimeRangeChange: () => {},
	startTime: 100,
	endTime: 200,
	period: "1h",
	isOpen: false,
	onOpenChange: () => {},
};

const render = (props: Partial<ChartProps>) => act(async () => root.render(<LogsVolumeChart {...baseProps} {...props} />));
const hasSkeleton = () => container.querySelector('[data-slot="skeleton"]') !== null;
const hasCanvas = () => container.querySelector('[data-testid="stub-canvas"]') !== null;

// Each test gets a fresh module (and so a fresh React.lazy) and its own import gate, so any test
// runs on its own: a test that needs the canvas releases the gate itself.
beforeEach(async () => {
	vi.resetModules();
	canvasState.importCount = 0;
	canvasState.renderedProps = [];
	canvasState.gate = new Promise<void>((resolve) => {
		canvasState.release = resolve;
	});
	mockCanvas();
	({ LogsVolumeChart } = await import("./logsVolumeChart"));
	container = document.createElement("div");
	document.body.appendChild(container);
	root = createRoot(container);
});

afterEach(() => {
	act(() => root.unmount());
	container.remove();
});

describe("LogsVolumeChart lazy canvas", () => {
	it("neither mounts nor imports the canvas while closed", async () => {
		await render({ isOpen: false });
		expect(canvasState.importCount).toBe(0);
		expect(hasCanvas()).toBe(false);
		expect(hasSkeleton()).toBe(false);
	});

	it("shows the skeleton while the import is pending, then the canvas", async () => {
		await render({ isOpen: true });
		expect(canvasState.importCount).toBe(1);
		expect(hasSkeleton()).toBe(true);
		expect(hasCanvas()).toBe(false);

		await act(async () => {
			canvasState.release();
		});
		expect(hasCanvas()).toBe(true);
		expect(hasSkeleton()).toBe(false);
	});

	it("passes the current props to the canvas after a delayed import", async () => {
		const onTimeRangeChange = vi.fn();
		await render({ isOpen: true, loading: true, startTime: 111, endTime: 222, period: "24h", onTimeRangeChange });
		await act(async () => {
			canvasState.release();
		});
		const props = canvasState.renderedProps.at(-1);
		expect(props).toMatchObject({ data: baseProps.data, loading: true, startTime: 111, endTime: 222, period: "24h", onTimeRangeChange });

		await render({ isOpen: true, loading: false, startTime: 333, endTime: 444, period: "7d", onTimeRangeChange });
		expect(canvasState.renderedProps.at(-1)).toMatchObject({ loading: false, startTime: 333, endTime: 444, period: "7d" });
	});

	it("unmounts the canvas on close and mounts it again on reopen", async () => {
		await render({ isOpen: true });
		await act(async () => {
			canvasState.release();
		});
		expect(hasCanvas()).toBe(true);

		await render({ isOpen: false });
		expect(hasCanvas()).toBe(false);

		canvasState.renderedProps = [];
		await render({ isOpen: true });
		expect(hasCanvas()).toBe(true);
		expect(canvasState.renderedProps.length).toBeGreaterThan(0);
	});
});