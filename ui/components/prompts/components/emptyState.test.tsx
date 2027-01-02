// @vitest-environment jsdom
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { I18nextProvider } from "react-i18next";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import i18n from "@/lib/i18n";
import { EmptyState, PromptsEmptyState } from "./emptyState";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

const { prefetchPromptSheet, setPromptSheet } = vi.hoisted(() => ({ prefetchPromptSheet: vi.fn(), setPromptSheet: vi.fn() }));

vi.mock("./sheets", () => ({ prefetchPromptSheet }));
vi.mock("../context", () => ({ usePromptContext: () => ({ setPromptSheet, canCreate: true }) }));

describe("prompt empty state create controls", () => {
	let container: HTMLDivElement;
	let root: Root;

	beforeEach(() => {
		prefetchPromptSheet.mockClear();
		setPromptSheet.mockClear();
		container = document.createElement("div");
		document.body.appendChild(container);
		root = createRoot(container);
	});

	afterEach(() => {
		act(() => root.unmount());
		container.remove();
	});

	const find = (id: string) => container.querySelector<HTMLElement>(`[data-testid="${id}"]`)!;
	const hover = (el: HTMLElement) => act(() => void el.dispatchEvent(new MouseEvent("mouseover", { bubbles: true })));
	const focus = (el: HTMLElement) => act(() => el.focus());

	it.each([
		["EmptyState", "empty-state-create-prompt-link", <EmptyState key="a" />],
		["PromptsEmptyState", "empty-state-create-prompt", <PromptsEmptyState key="b" />],
	])("%s prefetches the prompt sheet on hover and focus and opens it on click", (_name, testId, element) => {
		act(() => root.render(<I18nextProvider i18n={i18n}>{element}</I18nextProvider>));
		const control = find(testId);
		expect(control).not.toBeNull();

		hover(control);
		expect(prefetchPromptSheet).toHaveBeenCalledTimes(1);
		focus(control);
		expect(prefetchPromptSheet).toHaveBeenCalledTimes(2);

		act(() => control.click());
		expect(setPromptSheet).toHaveBeenCalledWith({ open: true });
	});
});