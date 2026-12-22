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
		expect(relayGrantsPayload([{ relay_id: "r1" }])).toEqual([{ relay_id: "r1", routes: [] }]);
		expect(relayGrantsPayload([{ relay_id: "r1", routes: [] }])).toEqual([{ relay_id: "r1", routes: [] }]);
	});

	it("loads a grant read back with null routes as an empty list, so the edit form can still save", () => {
		expect(relayGrantsFormValue([{ relay_id: "search-id", routes: null }])).toEqual([{ relay_id: "search-id", routes: [] }]);
		expect(relayGrantsFormValue([{ relay_id: "crm-id", routes: ["*"] }])).toEqual([{ relay_id: "crm-id", routes: ["*"] }]);
		expect(relayGrantsFormValue(undefined)).toEqual([]);
	});

	it("keeps only the relay ID and routes of a grant read back, so the payload names each relay by ID", () => {
		const read = [{ virtual_key_id: "vk-1", relay_id: "crm-id", routes: ["a"], created_at: "2026-01-01T00:00:00Z" }];
		expect(relayGrantsFormValue(read)).toEqual([{ relay_id: "crm-id", routes: ["a"] }]);
		expect(relayGrantsPayload(relayGrantsFormValue(read))).toEqual([{ relay_id: "crm-id", routes: ["a"] }]);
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
		expect(relayGrantRoutesLabel({ routes: ["*"] }, undefined, t)).toBe("relayLogs.grants.allRoutes");
		expect(relayGrantRoutesLabel({ routes: ["a", "b"] }, routes, t)).toBe("GET /items, relayLogs.grants.deletedRoute");
		expect(relayGrantRoutesLabel({ routes: ["a", "b"] }, undefined, t)).toBe("relayLogs.grants.routeCount:2");
		expect(relayGrantRoutesLabel({ routes: [] }, routes, t)).toBe("relayLogs.grants.noRoutesSelected");
	});
});