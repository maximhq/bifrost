// @vitest-environment jsdom
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { ClassifierFields, type SafeguardThresholds, validThresholds } from "./classifierFields";

vi.mock("react-i18next", () => ({ useTranslation: () => ({ t: (key: string) => key }) }));
vi.mock("@/app/workspace/complexity-router/views/formPrimitives", () => ({
	FieldLabel: ({ htmlFor, children }: { htmlFor?: string; children: React.ReactNode }) => <label htmlFor={htmlFor}>{children}</label>,
}));
vi.mock("@/hooks/useCopyToClipboard", () => ({ useCopyToClipboard: () => ({ copy: vi.fn() }) }));
vi.mock("@/components/ui/modelSelector", () => ({ ModelSelector: () => null }));
vi.mock("@/components/ui/providerSelector", () => ({ ProviderSelector: () => null }));

let root: Root;
let container: HTMLDivElement;
beforeEach(() => {
	vi.stubGlobal("IS_REACT_ACT_ENVIRONMENT", true);
	container = document.createElement("div");
	root = createRoot(container);
});
afterEach(() => {
	act(() => root.unmount());
	vi.unstubAllGlobals();
});

function renderFields(thresholds: SafeguardThresholds, onThresholdsChange = vi.fn()) {
	act(() =>
		root.render(
			<ClassifierFields
				id="client-settings"
				value={null}
				disabled={false}
				onChange={vi.fn()}
				thresholds={thresholds}
				onThresholdsChange={onThresholdsChange}
			/>,
		),
	);
	return onThresholdsChange;
}
function type(testId: string, text: string) {
	const input = container.querySelector<HTMLInputElement>(`[data-testid="${testId}"]`)!;
	expect(input).not.toBeNull();
	act(() => {
		Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value")!.set!.call(input, text);
		input.dispatchEvent(new Event("input", { bubbles: true }));
	});
}

it("edits the thresholds without a classifier pair, since they apply to every pair", () => {
	const onChange = renderFields({});
	expect(container.querySelector<HTMLInputElement>('[data-testid="client-settings-classifier-threshold"]')!.disabled).toBe(false);
	type("client-settings-classifier-threshold", "20");
	expect(onChange).toHaveBeenLastCalledWith({ classifier: 20 });
});

it("sends an emptied threshold as null, so the save clears it back to 50", () => {
	const onChange = renderFields({ classifier: 20, reviewer: 70 });
	type("client-settings-reviewer-threshold", "");
	expect(onChange).toHaveBeenLastCalledWith({ classifier: 20, reviewer: null });
});

it("says when a threshold is outside 1 to 100", () => {
	for (const classifier of [0, 101, 2.5]) {
		renderFields({ classifier });
		expect(validThresholds({ classifier })).toBe(false);
		expect(container.querySelector('[role="status"]')?.textContent).toContain("clientSettings.invalidThreshold");
	}
	renderFields({ classifier: 1, reviewer: 100 });
	expect(validThresholds({ classifier: 1, reviewer: 100 })).toBe(true);
	expect(container.querySelector('[role="status"]')).toBeNull();
});

it("shows no threshold fields where only the models are set", () => {
	act(() => root.render(<ClassifierFields id="provider-safeguards" value={null} disabled={false} onChange={vi.fn()} />));
	expect(container.querySelector('[data-testid$="-threshold"]')).toBeNull();
});