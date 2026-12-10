import type { TFunction } from "i18next";
import { describe, expect, it } from "vitest";
import {
	describeRelayRoute,
	isAllRoutes,
	nextRouteSelection,
	relayGrantRoutesLabel,
	relayGrantsFormValue,
	relayGrantsPayload,
} from "./relayGrants";

describe("relayGrants", () => {
	it("keeps All routes exclusive in the picker", () => {
		expect(nextRouteSelection(["a"], ["a", "*"])).toEqual(["*"]);
		expect(nextRouteSelection(["*"], ["*", "a"])).toEqual(["a"]);
		expect(nextRouteSelection(["a", "b"], ["b"])).toEqual(["b"]);
		expect(nextRouteSelection(["a"], [])).toEqual([]);
	});

	it("never widens an unset or empty selection to every route", () => {
		expect(relayGrantsPayload([{ relay_name: "r" }])).toEqual([{ relay_name: "r", routes: [] }]);
		expect(relayGrantsPayload([{ relay_name: "r", routes: [] }])).toEqual([{ relay_name: "r", routes: [] }]);
	});

	it("loads a grant read back with null routes as an empty list, so the edit form can still save", () => {
		expect(relayGrantsFormValue([{ relay_name: "search", routes: null }])).toEqual([{ relay_name: "search", routes: [] }]);
		expect(relayGrantsFormValue([{ relay_name: "crm", routes: ["*"] }])).toEqual([{ relay_name: "crm", routes: ["*"] }]);
		expect(relayGrantsFormValue(undefined)).toEqual([]);
	});

	it("reads only star routes as every route, and describes a route", () => {
		expect(isAllRoutes(undefined)).toBe(false);
		expect(isAllRoutes([])).toBe(false);
		expect(isAllRoutes(["*"])).toBe(true);
		expect(isAllRoutes(["x"])).toBe(false);
		expect(describeRelayRoute({ method: "post", path: "/v1/search", headers: { "X-Op": "List*" } })).toBe("POST /v1/search · X-Op: List*");
	});
	it("labels routes by method and path, counts them when the relay is unreadable, and never shows IDs", () => {
		const t = ((key: string, options?: { count?: number }) =>
			options ? `${key}:${options.count}` : key) as unknown as TFunction<"observability">;
		const routes = [{ id: "a", method: "get", path: "/items" }];
		expect(relayGrantRoutesLabel({ relay_name: "crm", routes: ["*"] }, undefined, t)).toBe("relayLogs.grants.allRoutes");
		expect(relayGrantRoutesLabel({ relay_name: "crm", routes: ["a", "b"] }, routes, t)).toBe("GET /items, relayLogs.grants.deletedRoute");
		expect(relayGrantRoutesLabel({ relay_name: "crm", routes: ["a", "b"] }, undefined, t)).toBe("relayLogs.grants.routeCount:2");
		expect(relayGrantRoutesLabel({ relay_name: "crm", routes: [] }, routes, t)).toBe("relayLogs.grants.noRoutesSelected");
	});
});