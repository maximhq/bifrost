// @vitest-environment jsdom
import { act } from "react";
import { createRoot, type Root } from "react-dom/client";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import type { PricingOverride } from "@/lib/types/governance";
import ScopedPricingOverridesView from "./scopedPricingOverridesView";

const state = vi.hoisted(() => ({
	rows: [] as unknown[],
	searchStr: "",
	denied: [] as string[],
	create: vi.fn(),
	update: vi.fn(),
}));

vi.mock("@tanstack/react-router", () => ({ useLocation: () => ({ searchStr: state.searchStr }) }));
vi.mock("@/lib/store", () => ({
	getErrorMessage: (error: unknown) => String(error),
	useGetPricingOverridesQuery: () => ({
		data: { pricing_overrides: state.rows, total_count: state.rows.length },
		isLoading: false,
		error: undefined,
	}),
	useGetProvidersQuery: () => ({ data: [{ name: "openai" }], isLoading: false, error: undefined }),
	useDeletePricingOverrideMutation: () => [vi.fn(), { isLoading: false }],
	useCreatePricingOverrideMutation: () => [state.create, { isLoading: false }],
	useUpdatePricingOverrideMutation: () => [state.update, { isLoading: false }],
}));
vi.mock("@/lib/store/apis/providersApi", () => ({
	useGetAllKeysQuery: () => ({ data: [{ key_id: "key-1", name: "Primary", provider: "openai" }] }),
}));
vi.mock("@enterprise/lib/contexts/rbacContext", () => ({
	useRbac: (_resource: string, operation: string) => !state.denied.includes(operation),
	RbacResource: { Settings: "settings" },
	RbacOperation: { Create: "create", Update: "update", Delete: "delete" },
}));
vi.mock("@/components/pageTitle", () => ({ default: () => null }));
vi.mock("@/components/entitySelectors/virtualKeySelector", () => ({ VirtualKeySelector: () => null }));
vi.mock("@/components/ui/providerSelector", () => ({
	ProviderSelector: ({ value }: { value: string }) => <span data-testid="provider-value">{value}</span>,
}));
vi.mock("@/components/ui/codeEditor", () => ({ CodeEditor: () => null }));

const peakHours = { timezone: "UTC", windows: [{ days: [1], start: "01:00", end: "04:00" }] };
const override: PricingOverride = {
	id: "po-1",
	name: "Negotiated",
	scope_kind: "provider_key",
	provider_key_id: "key-1",
	match_type: "exact",
	pattern: "gpt-6-luna",
	request_types: ["chat_completion"],
	pricing_patch: JSON.stringify({ input_cost_per_token: 0.000001, peak_hours: peakHours }),
} as PricingOverride;

let root: Root;
let container: HTMLDivElement;

const byTestId = <T extends HTMLElement>(id: string) => document.querySelector<T>(`[data-testid="${id}"]`);
const press = (element: HTMLElement | null, key: string) =>
	act(async () => {
		element!.dispatchEvent(new KeyboardEvent("keydown", { key, bubbles: true }));
	});
const click = (id: string) => act(async () => byTestId(id)!.click());

async function render() {
	await act(async () => root.render(<ScopedPricingOverridesView />));
}

async function openMenu() {
	await render();
	await press(byTestId("pricing-override-actions-btn-po-1"), "Enter");
}

beforeEach(() => {
	vi.stubGlobal("IS_REACT_ACT_ENVIRONMENT", true);
	vi.stubGlobal(
		"ResizeObserver",
		class {
			observe() {}
			unobserve() {}
			disconnect() {}
		},
	);
	state.rows = [override];
	state.searchStr = "";
	state.denied = [];
	state.create.mockReset().mockReturnValue({ unwrap: async () => ({}) });
	state.update.mockReset().mockReturnValue({ unwrap: async () => ({}) });
	container = document.createElement("div");
	document.body.appendChild(container);
	root = createRoot(container);
});

afterEach(() => {
	act(() => root.unmount());
	container.remove();
	vi.unstubAllGlobals();
});

it("duplicates an override into the create form and saves it as a new one", async () => {
	await openMenu();
	await click("pricing-override-duplicate-btn-po-1");

	expect(document.body.textContent).toContain("Create Pricing Override");
	expect(byTestId<HTMLInputElement>("pricing-override-name-input")!.value).toBe("Negotiated (copy)");
	expect(byTestId<HTMLInputElement>("pricing-override-pattern-input")!.value).toBe("gpt-6-luna");
	expect(byTestId("provider-value")!.textContent).toBe("openai");
	expect(state.create).not.toHaveBeenCalled();

	await click("pricing-override-save-btn");

	expect(state.update).not.toHaveBeenCalled();
	expect(state.create).toHaveBeenCalledTimes(1);
	expect(state.create).toHaveBeenCalledWith({
		name: "Negotiated (copy)",
		scope_kind: "provider_key",
		user_id: undefined,
		virtual_key_id: undefined,
		provider_id: undefined,
		provider_key_id: "key-1",
		match_type: "exact",
		pattern: "gpt-6-luna",
		request_types: ["chat_completion"],
		patch: { input_cost_per_token: 0.000001, peak_hours: peakHours },
	});
});

it.each([
	["keeps a 248-character name whole", "a".repeat(248), "a".repeat(248)],
	["shortens a 249-character name", "a".repeat(249), "a".repeat(248)],
	["counts an emoji as one character and never splits it", "🙂".repeat(255), "🙂".repeat(248)],
])("%s so that the duplicate fits the 255-character column", async (_case, name, kept) => {
	state.rows = [{ ...override, name }];
	await openMenu();
	await click("pricing-override-duplicate-btn-po-1");
	await click("pricing-override-save-btn");

	expect(state.create.mock.calls[0][0].name).toBe(`${kept} (copy)`);
	expect(Array.from(state.create.mock.calls[0][0].name)).toHaveLength(255);
});

it("keeps the scope of the duplicated override when the table is filtered to another scope", async () => {
	state.searchStr = "?scope_kind=global";
	await openMenu();
	await click("pricing-override-duplicate-btn-po-1");

	expect(byTestId("pricing-override-scope-lock-input")).toBeNull();
	await click("pricing-override-save-btn");
	expect(state.create.mock.calls[0][0]).toMatchObject({ scope_kind: "provider_key", provider_key_id: "key-1" });
});

it("starts empty when an override is added after duplicating one", async () => {
	await openMenu();
	await click("pricing-override-duplicate-btn-po-1");
	await click("pricing-override-cancel-btn");
	await click("pricing-override-create-btn");

	expect(byTestId<HTMLInputElement>("pricing-override-name-input")!.value).toBe("");
	expect(byTestId<HTMLInputElement>("pricing-override-pattern-input")!.value).toBe("");
});

it("still updates the original when it is edited", async () => {
	await openMenu();
	await click("pricing-override-edit-btn-po-1");

	expect(byTestId<HTMLInputElement>("pricing-override-name-input")!.value).toBe("Negotiated");
	await click("pricing-override-save-btn");
	expect(state.create).not.toHaveBeenCalled();
	expect(state.update).toHaveBeenCalledTimes(1);
	expect(state.update.mock.calls[0][0]).toMatchObject({ id: "po-1", data: { name: "Negotiated" } });
});

it("offers Duplicate only to a viewer who may create overrides", async () => {
	state.denied = ["create"];
	await openMenu();
	expect(byTestId("pricing-override-edit-btn-po-1")).not.toBeNull();
	expect(byTestId("pricing-override-duplicate-btn-po-1")).toBeNull();
});

it("shows the menu to a viewer who may only create overrides", async () => {
	state.denied = ["update", "delete"];
	await openMenu();
	expect(byTestId("pricing-override-duplicate-btn-po-1")).not.toBeNull();
	expect(byTestId("pricing-override-edit-btn-po-1")).toBeNull();
	expect(byTestId("pricing-override-delete-btn-po-1")).toBeNull();
});