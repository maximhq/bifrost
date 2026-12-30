// @vitest-environment jsdom
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import type { ModelProvider } from "@/lib/types/config";
import { SafeguardClassifierForm } from "./safeguardClassifierForm";

const controls = vi.hoisted(() => ({ loading: false, dispatch: vi.fn() }));
vi.mock("@/lib/store", () => ({ useAppDispatch: () => controls.dispatch, setProviderFormDirtyState: (dirty: boolean) => dirty }));
vi.mock("@/lib/store/apis/providersApi", () => ({ useUpdateProviderMutation: () => [vi.fn(), { isLoading: controls.loading }] }));
vi.mock("@enterprise/lib", () => ({
	useRbac: () => true,
	RbacResource: { ModelProvider: "provider" },
	RbacOperation: { Update: "update" },
}));
vi.mock("react-i18next", () => ({ useTranslation: () => ({ t: (key: string) => key }) }));
vi.mock("@/app/workspace/complexity-router/views/formPrimitives", () => ({
	FieldLabel: ({ htmlFor, children }: { htmlFor?: string; children: React.ReactNode }) => <label htmlFor={htmlFor}>{children}</label>,
}));
vi.mock("@/hooks/useCopyToClipboard", () => ({ useCopyToClipboard: () => ({ copy: vi.fn() }) }));
vi.mock("@/components/ui/modelSelector", () => ({
	ModelSelector: ({ value, onChange, disabled }: { value: string; onChange: (name: string) => void; disabled?: boolean }) => (
		<button disabled={disabled} onClick={() => onChange("edited")}>
			{value}
		</button>
	),
}));
vi.mock("@/components/ui/providerSelector", () => ({
	ProviderSelector: ({ value, onChange, disabled }: { value: string; onChange: (name: string) => void; disabled?: boolean }) => (
		<button disabled={disabled} onClick={() => onChange("openai")}>
			{value || "Select provider"}
		</button>
	),
}));

let root: Root;
let container: HTMLDivElement;
const provider = {
	name: "openai",
	safeguards_classifier: { classifier: { provider: "openai", model: "fast" }, reviewer: { provider: "openai", model: "review" } },
} as ModelProvider;
beforeEach(() => {
	vi.stubGlobal("IS_REACT_ACT_ENVIRONMENT", true);
	container = document.createElement("div");
	root = createRoot(container);
	controls.loading = false;
});
afterEach(() => {
	act(() => root.unmount());
	vi.unstubAllGlobals();
});
const render = (p: ModelProvider) => act(() => root.render(<SafeguardClassifierForm provider={p} />));
function click(label: string) {
	const button = Array.from(container.querySelectorAll("button")).find((el) => el.textContent === label);
	expect(button).toBeDefined();
	act(() => button!.click());
}
it("keeps a draft when an identical configuration is refetched", () => {
	render(provider);
	click("fast");
	render(structuredClone(provider));
	expect(container.textContent).toContain("edited");
});
it("shows loading feedback while the save is pending", () => {
	controls.loading = true;
	render(provider);
	expect(container.querySelector('[data-testid="provider-safeguards-save"] .animate-spin')).not.toBeNull();
});
it("explains an incomplete pair and can clear it", () => {
	render({ ...provider, safeguards_classifier: null });
	click("Select provider");
	expect(container.querySelector('[role="status"]')?.textContent).toContain("clientSettings.incompleteClassifier");
	act(() => container.querySelector<HTMLButtonElement>('[data-testid="provider-safeguards-clear"]')!.click());
	expect(container.querySelector('[role="status"]')).toBeNull();
});
it("locks the fields while a save is pending so the response cannot overwrite new edits", () => {
	controls.loading = true;
	render(provider);
	const fields = Array.from(container.querySelectorAll("button")).filter((el) =>
		["openai", "fast", "review"].includes(el.textContent ?? ""),
	);
	expect(fields).toHaveLength(4);
	for (const field of fields) expect(field.disabled).toBe(true);
});
it("sets only the models, since the thresholds are client-wide", () => {
	render(provider);
	expect(container.querySelector('[data-testid$="-threshold"]')).toBeNull();
});