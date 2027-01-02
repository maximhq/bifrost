// @vitest-environment jsdom
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it } from "vitest";
import { DEFAULT_PAGE_SIZE, readTablePageSizePreference, useTablePageSizePreference } from "./useTablePageSizePreference";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

function createMemoryStorage(): Storage {
	const data = new Map<string, string>();
	return {
		get length() {
			return data.size;
		},
		clear: () => data.clear(),
		getItem: (key: string) => data.get(key) ?? null,
		key: (index: number) => Array.from(data.keys())[index] ?? null,
		removeItem: (key: string) => {
			data.delete(key);
		},
		setItem: (key: string, value: string) => {
			data.set(key, String(value));
		},
	};
}

describe("useTablePageSizePreference", () => {
	let container: HTMLDivElement;
	let root: Root;

	beforeEach(() => {
		const storage = createMemoryStorage();
		Object.defineProperty(globalThis, "localStorage", { configurable: true, value: storage });
		Object.defineProperty(window, "localStorage", { configurable: true, value: storage });
		container = document.createElement("div");
		document.body.appendChild(container);
		root = createRoot(container);
	});

	afterEach(async () => {
		await act(async () => {
			root.unmount();
		});
		container.remove();
	});

	it("reads a valid persisted page size synchronously on the first render without a default-then-refetch pass", async () => {
		localStorage.setItem("bifrost.logs.pageSize", "100");
		const observed: Array<{ size: number; hydrated: boolean }> = [];

		function Probe() {
			const [size, , hydrated] = useTablePageSizePreference("bifrost.logs.pageSize");
			observed.push({ size, hydrated });
			return <span>{size}</span>;
		}

		await act(async () => {
			root.render(<Probe />);
		});

		expect(observed).toEqual([{ size: 100, hydrated: true }]);
		expect(container.textContent).toBe("100");
	});

	it("rejects disallowed stored values and falls back to the default page size", () => {
		localStorage.setItem("bifrost.logs.pageSize", "999999");
		expect(readTablePageSizePreference("bifrost.logs.pageSize")).toBe(DEFAULT_PAGE_SIZE);

		localStorage.setItem("bifrost.logs.pageSize", "not-a-number");
		expect(readTablePageSizePreference("bifrost.logs.pageSize")).toBe(DEFAULT_PAGE_SIZE);
	});

	it("persists updated page sizes to localStorage", async () => {
		let updatePageSize: ((value: number) => void) | undefined;

		function Probe() {
			const [size, setSize] = useTablePageSizePreference("bifrost.logs.pageSize");
			updatePageSize = setSize;
			return <span>{size}</span>;
		}

		await act(async () => {
			root.render(<Probe />);
		});
		expect(container.textContent).toBe("25");

		await act(async () => {
			updatePageSize?.(50);
		});
		expect(container.textContent).toBe("50");
		expect(localStorage.getItem("bifrost.logs.pageSize")).toBe("50");
	});
});