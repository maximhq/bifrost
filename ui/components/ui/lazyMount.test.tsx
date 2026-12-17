// @vitest-environment jsdom
import { act, lazy } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, describe, expect, it, vi } from "vitest";
import { LazyMount } from "./lazyMount";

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

	it("mounts immediately when initially open (deep-link URL param)", async () => {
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