// @vitest-environment jsdom
import { act, lazy } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, describe, expect, it, vi } from "vitest";
import { readdirSync, readFileSync, statSync } from "node:fs";
import path from "node:path";
import { LazyMount, OptionalChunk, PREFETCH_WHEN_IDLE_DELAY_MS, usePrefetchWhenIdle } from "./lazyMount";

const reportSkew = vi.fn();
vi.mock("@/lib/utils/versionSkew", async (importOriginal) => ({
	...(await importOriginal<typeof import("@/lib/utils/versionSkew")>()),
	reportSkew: (...args: unknown[]) => reportSkew(...args),
}));

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

let container: HTMLDivElement | null = null;
let root: Root | null = null;

function mount(node: React.ReactNode) {
	if (!container) {
		container = document.createElement("div");
		document.body.appendChild(container);
		root = createRoot(container);
	}
	act(() => {
		root!.render(node);
	});
}

afterEach(() => {
	if (root) {
		act(() => {
			root!.unmount();
		});
		root = null;
	}
	if (container) {
		container.remove();
		container = null;
	}
});

describe("LazyMount", () => {
	it("does not invoke the lazy loader until open becomes true, then stays mounted on close", async () => {
		const loader = vi.fn(async () => ({
			default: function TestSheet({ open }: { open: boolean }) {
				return <div data-testid="sheet" data-open={String(open)} />;
			},
		}));
		const LazySheet = lazy(loader);

		mount(
			<LazyMount open={false}>
				<LazySheet open={false} />
			</LazyMount>,
		);
		expect(loader).not.toHaveBeenCalled();
		expect(container?.querySelector('[data-testid="sheet"]')).toBeNull();

		await act(async () => {
			root!.render(
				<LazyMount open={true}>
					<LazySheet open={true} />
				</LazyMount>,
			);
		});
		expect(loader).toHaveBeenCalledTimes(1);
		expect(container?.querySelector('[data-testid="sheet"]')?.getAttribute("data-open")).toBe("true");

		mount(
			<LazyMount open={false}>
				<LazySheet open={false} />
			</LazyMount>,
		);
		// Still mounted after closing so Radix close animations can finish.
		expect(container?.querySelector('[data-testid="sheet"]')?.getAttribute("data-open")).toBe("false");
	});

	it("mounts immediately when initially open", async () => {
		const loader = vi.fn(async () => ({
			default: function DeepLinkedSheet() {
				return <div data-testid="deep-linked" />;
			},
		}));
		const LazySheet = lazy(loader);

		await act(async () => {
			mount(
				<LazyMount open={true}>
					<LazySheet />
				</LazyMount>,
			);
		});
		expect(loader).toHaveBeenCalledTimes(1);
		expect(container?.querySelector('[data-testid="deep-linked"]')).not.toBeNull();
	});

	it("unmounts on close when keepMounted is false", async () => {
		const loader = vi.fn(async () => ({
			default: function EphemeralSheet() {
				return <div data-testid="ephemeral" />;
			},
		}));
		const LazySheet = lazy(loader);

		await act(async () => {
			mount(
				<LazyMount open={true} keepMounted={false}>
					<LazySheet />
				</LazyMount>,
			);
		});
		expect(container?.querySelector('[data-testid="ephemeral"]')).not.toBeNull();

		mount(
			<LazyMount open={false} keepMounted={false}>
				<LazySheet />
			</LazyMount>,
		);
		expect(container?.querySelector('[data-testid="ephemeral"]')).toBeNull();
	});
});
function PrefetchProbe({ loaders }: { loaders: Array<() => Promise<unknown>> }) {
	usePrefetchWhenIdle(...loaders);
	return null;
}

describe("usePrefetchWhenIdle", () => {
	afterEach(() => {
		vi.useRealTimers();
		vi.unstubAllGlobals();
	});

	it("loads every chunk once the delay passes and the browser is idle, and only once", () => {
		vi.useFakeTimers();
		const idle = vi.fn((cb: () => void) => setTimeout(cb, 50) as unknown as number);
		vi.stubGlobal("requestIdleCallback", idle);
		vi.stubGlobal("cancelIdleCallback", (id: number) => clearTimeout(id));
		const a = vi.fn(() => Promise.resolve());
		const b = vi.fn(() => Promise.resolve());
		mount(<PrefetchProbe loaders={[a, b]} />);
		act(() => {
			vi.advanceTimersByTime(PREFETCH_WHEN_IDLE_DELAY_MS - 1);
		});
		expect(a).not.toHaveBeenCalled();
		act(() => {
			vi.advanceTimersByTime(1 + 50);
		});
		expect(a).toHaveBeenCalledTimes(1);
		expect(b).toHaveBeenCalledTimes(1);
		mount(<PrefetchProbe loaders={[a, b]} />);
		act(() => {
			vi.advanceTimersByTime(PREFETCH_WHEN_IDLE_DELAY_MS * 3);
		});
		expect(a).toHaveBeenCalledTimes(1);
	});

	it("loads nothing when the page unmounts before the delay passes", () => {
		vi.useFakeTimers();
		const a = vi.fn(() => Promise.resolve());
		mount(<PrefetchProbe loaders={[a]} />);
		act(() => {
			root!.unmount();
		});
		root = null;
		act(() => {
			vi.advanceTimersByTime(PREFETCH_WHEN_IDLE_DELAY_MS * 3);
		});
		expect(a).not.toHaveBeenCalled();
	});

	it("swallows a failed prefetch so it never surfaces as an unhandled rejection", async () => {
		vi.useFakeTimers();
		const failing = vi.fn(() => Promise.reject(new Error("offline")));
		mount(<PrefetchProbe loaders={[failing]} />);
		act(() => {
			vi.advanceTimersByTime(PREFETCH_WHEN_IDLE_DELAY_MS * 3);
		});
		expect(failing).toHaveBeenCalledTimes(1);
		await expect(failing.mock.results[0].value).rejects.toThrow("offline");
	});
});

// Every lazily loaded sheet, dialog or tab follows one convention: a module-level
// `const loadX = () => import(...)`. A tap opens the overlay without the hover or focus that
// prefetches it, so each such loader is also prefetched once the page is idle.
describe("lazy overlay loaders", () => {
	const UI_ROOT = path.resolve(__dirname, "../..");
	const SKIP = new Set(["node_modules", "out", "dist", ".git", "enterprise"]);
	// Loaders that warm themselves another way, with the reason.
	const EXEMPT = new Map([
		["components/commandPalette/commandPaletteProvider.tsx: loadCommandPalette", "warms itself once the page is idle"],
	]);

	function sourceFiles(dir: string): string[] {
		return readdirSync(dir).flatMap((name) => {
			if (SKIP.has(name)) return [];
			const full = path.join(dir, name);
			if (statSync(full).isDirectory()) return sourceFiles(full);
			return /\.tsx?$/.test(name) && !/\.test\.tsx?$/.test(name) ? [full] : [];
		});
	}

	it("are all prefetched when the page is idle", () => {
		const unprefetched: string[] = [];
		let loaders = 0;
		for (const file of [...sourceFiles(path.join(UI_ROOT, "app")), ...sourceFiles(path.join(UI_ROOT, "components"))]) {
			const src = readFileSync(file, "utf8");
			const prefetchCalls = [...src.matchAll(/usePrefetchWhenIdle\(([^)]*)\)/g)].map((m) => m[1]);
			for (const m of src.matchAll(/^const (load\w+) = \(\) => import\(/gm)) {
				loaders++;
				const used = prefetchCalls.some((args) =>
					args
						.split(",")
						.map((a) => a.trim())
						.includes(m[1]),
				);
				const id = `${path.relative(UI_ROOT, file)}: ${m[1]}`;
				if (!used && !EXEMPT.has(id)) unprefetched.push(id);
			}
		}
		expect(loaders).toBeGreaterThan(0);
		expect(unprefetched).toEqual([]);
	});
});
describe("OptionalChunk", () => {
	it("renders nothing, keeps the rest of the page and reports the skew when the widget's code fails to load", async () => {
		const Widget = lazy(() => Promise.reject(new TypeError("Failed to fetch dynamically imported module: http://h/assets/widget-1.js")));
		const consoleError = vi.spyOn(console, "error").mockImplementation(() => {});
		let caught: unknown = null;
		const onUncaughtError = (error: unknown) => {
			caught = error;
		};
		container = document.createElement("div");
		document.body.appendChild(container);
		root = createRoot(container, { onUncaughtError });
		await act(async () => {
			root!.render(
				<div>
					<p data-testid="page">page</p>
					<OptionalChunk>
						<Widget />
					</OptionalChunk>
				</div>,
			);
		});
		await act(async () => {
			await new Promise((r) => setTimeout(r, 0));
		});
		consoleError.mockRestore();
		expect(caught).toBeNull();
		expect(container.querySelector('[data-testid="page"]')).not.toBeNull();
		expect(reportSkew).toHaveBeenCalledWith("soft", "http://h/assets/widget-1.js");
	});
});