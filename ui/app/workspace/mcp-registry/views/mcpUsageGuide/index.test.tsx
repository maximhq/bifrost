// @vitest-environment jsdom
import { NuqsTestingAdapter } from "nuqs/adapters/testing";
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, describe, expect, it, vi } from "vitest";

(globalThis as { IS_REACT_ACT_ENVIRONMENT?: boolean }).IS_REACT_ACT_ENVIRONMENT = true;

type ContentProps = { open: boolean; onOpenChange: (open: boolean) => void; onCloseAutoFocus?: (event: Event) => void };
let contentProps: ContentProps | null = null;

vi.mock("./mcpUsageGuideSheet", () => ({
	MCPUsageGuideSheetContent: (props: ContentProps) => {
		contentProps = props;
		return null;
	},
}));

const { MCPUsageGuideSheet } = await import("./index");

let container: HTMLDivElement | null = null;
let root: Root | null = null;

afterEach(() => {
	act(() => root?.unmount());
	container?.remove();
	container = null;
	root = null;
	contentProps = null;
});

describe("MCPUsageGuideSheet", () => {
	it("returns focus to the Connect agent button when the sheet closes", async () => {
		container = document.createElement("div");
		document.body.appendChild(container);
		root = createRoot(container);
		await act(async () => {
			root!.render(
				<NuqsTestingAdapter>
					<MCPUsageGuideSheet />
				</NuqsTestingAdapter>,
			);
		});
		const trigger = container.querySelector<HTMLButtonElement>('[data-testid="mcp-usage-guide-trigger"]')!;
		await act(async () => {
			trigger.click();
		});
		await vi.waitFor(() => expect(contentProps?.open).toBe(true));

		trigger.blur();
		await act(async () => {
			contentProps!.onOpenChange(false);
		});
		const event = new Event("focusOutside", { cancelable: true });
		act(() => {
			contentProps!.onCloseAutoFocus?.(event);
		});
		expect(event.defaultPrevented).toBe(true);
		expect(document.activeElement).toBe(trigger);
	});
});