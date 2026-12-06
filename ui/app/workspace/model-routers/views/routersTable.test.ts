import type { ModelRouter } from "@/lib/types/complexityRouter";
import { createElement } from "react";
import { renderToStaticMarkup } from "react-dom/server";
import { beforeEach, describe, expect, test, vi } from "vitest";
import { RouterEnabledSwitch } from "./routersTable";

const mocks = vi.hoisted(() => ({
	setRouting: vi.fn(),
	// The props the switch control was last rendered with.
	switchProps: undefined as Record<string, unknown> | undefined,
	toastSuccess: vi.fn(),
	toastError: vi.fn(),
}));

vi.mock("@/lib/store/apis/governanceApi", async (importOriginal) => ({
	...(await importOriginal<typeof import("@/lib/store/apis/governanceApi")>()),
	useSetModelRouterRoutingMutation: () => [mocks.setRouting, { isLoading: false }],
}));
// The control itself is not under test: what the routers list hands it is.
vi.mock("@/components/ui/switch", () => ({
	Switch: (props: Record<string, unknown>) => {
		mocks.switchProps = props;
		return null;
	},
}));
vi.mock("sonner", async (importOriginal) => ({
	...(await importOriginal<typeof import("sonner")>()),
	toast: { success: mocks.toastSuccess, error: mocks.toastError },
}));

describe("RouterEnabledSwitch", () => {
	// A router narrowed to a team, with a condition and a priority of its own.
	const teamRouter = (enabled: boolean) =>
		({
			id: "support-desk",
			name: "Support",
			routing: {
				enabled,
				scope: "team",
				scope_id: "team-1",
				cel_expression: "model == 'gpt-4o'",
				query: { combinator: "and", rules: [{ field: "model", operator: "=", value: "gpt-4o" }] },
				priority: 3,
			},
		}) as unknown as ModelRouter;

	const render = (props: { router: ModelRouter; disabled?: boolean }) => {
		renderToStaticMarkup(createElement(RouterEnabledSwitch, props));
		const rendered = mocks.switchProps;
		if (!rendered) throw new Error("the switch was not rendered");
		return rendered as { checked: boolean; disabled?: boolean; onAsyncCheckedChange: (checked: boolean) => Promise<void> };
	};
	const saves = (result: Promise<unknown>) => mocks.setRouting.mockReturnValue({ unwrap: () => result });

	beforeEach(() => {
		mocks.switchProps = undefined;
		mocks.setRouting.mockReset();
		mocks.toastSuccess.mockReset();
		mocks.toastError.mockReset();
	});

	test("shows whether the router is on, and can be locked for a reader", () => {
		expect(render({ router: teamRouter(true) }).checked).toBe(true);
		expect(render({ router: teamRouter(false) }).checked).toBe(false);
		expect(render({ router: teamRouter(true), disabled: true }).disabled).toBe(true);
	});

	test("turning a router off sends only enabled, never the scope, condition or priority it was read with", async () => {
		saves(Promise.resolve({}));
		await render({ router: teamRouter(true) }).onAsyncCheckedChange(false);
		expect(mocks.setRouting).toHaveBeenCalledTimes(1);
		expect(mocks.setRouting.mock.calls[0]).toStrictEqual([{ id: "support-desk", routing: { enabled: false } }]);
	});

	test("turning a router on sends only enabled", async () => {
		saves(Promise.resolve({}));
		await render({ router: teamRouter(false) }).onAsyncCheckedChange(true);
		expect(mocks.setRouting.mock.calls[0]).toStrictEqual([{ id: "support-desk", routing: { enabled: true } }]);
	});

	test("says the router is on or off once the gateway has saved it", async () => {
		saves(Promise.resolve({}));
		await render({ router: teamRouter(false) }).onAsyncCheckedChange(true);
		expect(mocks.toastSuccess).toHaveBeenCalledTimes(1);
		expect(mocks.toastSuccess.mock.calls[0][0]).toContain("Support");
		expect(mocks.toastError).not.toHaveBeenCalled();
	});

	test("shows the gateway's reason when the change is refused, and lets the switch settle", async () => {
		saves(Promise.reject({ status: 409, data: { error: { message: "priority 3 is taken in this scope" } } }));
		// Resolving, not rejecting, is what ends the switch's pending state.
		await expect(render({ router: teamRouter(false) }).onAsyncCheckedChange(true)).resolves.toBeUndefined();
		expect(mocks.toastSuccess).not.toHaveBeenCalled();
		expect(mocks.toastError).toHaveBeenCalledTimes(1);
		expect(mocks.toastError.mock.calls[0][0]).toMatch(/Support.*priority 3 is taken in this scope/i);
	});
});