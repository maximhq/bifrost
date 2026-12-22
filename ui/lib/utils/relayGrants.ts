import type { RelayGrant } from "@/lib/types/relays";
import type { TFunction } from "i18next";

/** Whether a grant's routes mean every route: ["*"]. An unset or empty list allows none, as allowed_models does. */
export function isAllRoutes(routes: string[] | null | undefined): boolean {
	return routes?.length === 1 && routes[0] === "*";
}

/**
 * The selection after a multi-select change, keeping "*" exclusive: picking "All routes" replaces
 * the chosen routes, and picking a route while "All routes" is on drops it.
 */
export function nextRouteSelection(previous: string[], next: string[]): string[] {
	const hadStar = previous.includes("*");
	const hasStar = next.includes("*");
	if (!hadStar && hasStar) return ["*"];
	if (hadStar && hasStar && next.length > 1) return next.filter((id) => id !== "*");
	return next;
}

/** The parts of a route a label shows. */
export interface RelayRouteLabel {
	id?: string;
	method: string;
	path: string;
	headers?: Record<string, string>;
}

/** A route as people read it: method, path and any header matchers. */
export function describeRelayRoute(route: RelayRouteLabel): string {
	const headers = Object.entries(route.headers ?? {}).map(([name, value]) => `${name}: ${value}`);
	return [`${route.method.toUpperCase()} ${route.path}`, ...headers].join(" · ");
}

/**
 * A grant's routes as text: "All routes", or each route's method and path. routes is the relay's
 * route list, undefined when it cannot be read; the routes are then counted, never shown as raw IDs.
 */
export function relayGrantRoutesLabel(
	grant: Pick<RelayGrant, "routes">,
	routes: RelayRouteLabel[] | undefined,
	t: TFunction<"observability">,
): string {
	if (isAllRoutes(grant.routes)) return t("relayLogs.grants.allRoutes");
	const ids = grant.routes ?? [];
	if (ids.length === 0) return t("relayLogs.grants.noRoutesSelected");
	if (!routes) return t("relayLogs.grants.routeCount", { count: ids.length });
	return ids
		.map((id) => {
			const route = routes.find((r) => r.id === id);
			return route ? describeRelayRoute(route) : t("relayLogs.grants.deletedRoute");
		})
		.join(", ");
}

/** Grants for a request body: each relay by ID with its routes. An empty selection allows no route, as an empty allowed_models allows no model. */
export function relayGrantsPayload(grants: RelayGrant[] | undefined): RelayGrant[] {
	return (grants ?? []).map((g) => ({ relay_id: g.relay_id, routes: g.routes ?? [] }));
}

/**
 * Grants as the edit form holds them: the relay's ID and its routes, without the other fields a read
 * carries. The API sends null for a grant with no routes, which the form's schema refuses.
 */
export function relayGrantsFormValue(grants: { relay_id: string; routes?: string[] | null }[] | undefined): RelayGrant[] {
	return (grants ?? []).map((g) => ({ relay_id: g.relay_id, routes: g.routes ?? [] }));
}