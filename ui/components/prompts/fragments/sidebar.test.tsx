// @vitest-environment jsdom
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { I18nextProvider } from "react-i18next";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import i18n from "@/lib/i18n";
import { PromptSidebar } from "./sidebar";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const { prefetchPromptSheet, prefetchFolderSheet, setPromptSheet, setFolderSheet } = vi.hoisted(() => ({
	prefetchPromptSheet: vi.fn(),
	prefetchFolderSheet: vi.fn(),
	setPromptSheet: vi.fn(),
	setFolderSheet: vi.fn(),
}));

vi.mock("@dnd-kit/react", () => ({
	DragDropProvider: ({ children }: { children: React.ReactNode }) => <>{children}</>,
	useDraggable: () => ({ ref: () => {}, isDragging: false }),
	useDroppable: () => ({ ref: () => {}, isDropTarget: false }),
}));
vi.mock("../components/sheets", () => ({ prefetchPromptSheet, prefetchFolderSheet }));
vi.mock("../context", () => ({
	usePromptContext: () => ({
		folders: [],
		prompts: [],
		selectedPromptId: null,
		handleSelectPrompt: vi.fn(),
		setFolderSheet,
		setDeleteFolderDialog: vi.fn(),
		setPromptSheet,
		setDeletePromptDialog: vi.fn(),
		handleMovePrompt: vi.fn(),
		canCreate: true,
		canUpdate: true,
		canDelete: true,
	}),
}));

describe("PromptSidebar create menu", () => {
	let container: HTMLDivElement;
	let root: Root;

	beforeEach(() => {
		vi.clearAllMocks();
		container = document.createElement("div");
		document.body.appendChild(container);
		root = createRoot(container);
	});

	afterEach(() => {
		act(() => root.unmount());
		container.remove();
	});

	const byId = (id: string) => document.body.querySelector<HTMLElement>(`[data-testid="${id}"]`);

	function openMenu() {
		act(() => root.render(<I18nextProvider i18n={i18n}>{<PromptSidebar />}</I18nextProvider>));
		const trigger = byId("sidebar-create-menu")!;
		act(() => {
			trigger.dispatchEvent(new MouseEvent("pointerdown", { bubbles: true, button: 0 }));
		});
		expect(byId("sidebar-create-prompt")).not.toBeNull();
	}

	const hover = (el: HTMLElement) => act(() => void el.dispatchEvent(new MouseEvent("mouseover", { bubbles: true })));
	const focus = (el: HTMLElement) => act(() => el.focus());

	it("prefetches the prompt sheet on hover and focus and opens it on click", () => {
		openMenu();
		const item = byId("sidebar-create-prompt")!;
		hover(item);
		expect(prefetchPromptSheet).toHaveBeenCalledTimes(1);
		focus(item);
		expect(prefetchPromptSheet.mock.calls.length).toBeGreaterThanOrEqual(2);
		expect(prefetchFolderSheet).not.toHaveBeenCalled();
		act(() => item.click());
		expect(setPromptSheet).toHaveBeenCalledWith({ open: true, folderId: undefined });
	});

	it("prefetches the folder sheet on hover and focus and opens it on click", () => {
		openMenu();
		const item = byId("sidebar-create-folder")!;
		hover(item);
		expect(prefetchFolderSheet).toHaveBeenCalledTimes(1);
		focus(item);
		expect(prefetchFolderSheet.mock.calls.length).toBeGreaterThanOrEqual(2);
		expect(prefetchPromptSheet).not.toHaveBeenCalled();
		act(() => item.click());
		expect(setFolderSheet).toHaveBeenCalledWith({ open: true });
	});
});