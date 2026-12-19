// @vitest-environment jsdom
import { act } from "react";
import { createRoot } from "react-dom/client";
import { expect, it, vi } from "vitest";
import { ReasoningView } from "./reasoningView";

vi.mock("react-i18next", () => ({ useTranslation: () => ({ t: (key: string) => key }) }));

it("shows live reasoning, collapses on completion and lets the reader reopen it", () => {
	vi.stubGlobal("IS_REACT_ACT_ENVIRONMENT", true);
	const container = document.createElement("div");
	const root = createRoot(container);
	const render = (text: string, isStreaming: boolean) =>
		act(() => root.render(<ReasoningView text={text} encryptedOnly={false} isStreaming={isStreaming} />));

	try {
		render("", true);
		expect(container.childElementCount).toBe(0);
		render("First", true);
		expect(container.textContent).toContain("First");
		render("First and second", true);
		expect(container.textContent).toContain("First and second");

		render("Final", false);
		const toggle = container.querySelector("button")!;
		expect(toggle.getAttribute("aria-expanded")).toBe("false");
		expect(container.textContent).not.toContain("Final");
		act(() => toggle.click());
		expect(container.textContent).toContain("Final");
	} finally {
		act(() => root.unmount());
		vi.unstubAllGlobals();
	}
});