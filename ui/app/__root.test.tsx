// @vitest-environment jsdom
import { createMemoryHistory, createRoute, createRouter } from "@tanstack/react-router";
import { afterEach, describe, expect, it, vi } from "vitest";

const ensureNamespaces = vi.fn<(ns: readonly string[]) => Promise<void> | void>();
vi.mock("@/lib/i18n", () => ({ ensureNamespaces: (ns: readonly string[]) => ensureNamespaces(ns) }));

const { Route: rootRoute } = await import("./__root");
const { routeNamespaces } = await import("@/lib/i18n/routeNamespaces");

function deferred() {
	let resolve!: () => void;
	const promise = new Promise<void>((r) => {
		resolve = r;
	});
	return { promise, resolve };
}

function makeRouter(initial: string) {
	const page = (path: string) => createRoute({ getParentRoute: () => rootRoute, path, component: () => null });
	const routeTree = rootRoute.addChildren([page("/workspace/logs"), page("/workspace/providers")]);
	return createRouter({ routeTree, history: createMemoryHistory({ initialEntries: [initial] }) });
}

afterEach(() => {
	ensureNamespaces.mockReset();
});

describe("root route translation catalogs", () => {
	it("loads the destination's catalogs before an in-app navigation finishes", async () => {
		const router = makeRouter("/workspace/logs");
		ensureNamespaces.mockReturnValue(undefined);
		await router.load();
		expect(ensureNamespaces).toHaveBeenLastCalledWith(routeNamespaces("/workspace/logs"));

		const catalogs = deferred();
		ensureNamespaces.mockReturnValue(catalogs.promise);
		let finished = false;
		const navigation = router.navigate({ to: "/workspace/providers" }).then(() => {
			finished = true;
		});
		await vi.waitFor(() => expect(ensureNamespaces).toHaveBeenLastCalledWith(routeNamespaces("/workspace/providers")));
		await new Promise((r) => setTimeout(r, 20));
		expect(finished).toBe(false);

		catalogs.resolve();
		await navigation;
		expect(router.state.location.pathname).toBe("/workspace/providers");
	});
});