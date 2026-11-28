import type { ModelRouter } from "@/lib/types/complexityRouter";
import type { ParseKeys } from "i18next";

// ─── Scope config ──────────────────────────────────────────────────────────

// labelKey is a "models" catalog key; callers translate it at render time.

export const SCOPE_CONFIG = {
	virtual_key: { labelKey: "routing.scopeVirtualKey", color: "#7c3aed", headerClass: "bg-purple-100 dark:bg-purple-900/30" },
	team: { labelKey: "routing.scopeTeam", color: "#2563eb", headerClass: "bg-blue-100 dark:bg-blue-900/30" },
	customer: { labelKey: "routing.scopeCustomer", color: "#16a34a", headerClass: "bg-green-100 dark:bg-green-900/30" },
	global: { labelKey: "routing.scopeGlobal", color: "#6b7280", headerClass: "bg-gray-100 dark:bg-gray-800/30" },
} as const satisfies Record<string, { labelKey: ParseKeys<"models">; color: string; headerClass: string }>;

export type ScopeKey = keyof typeof SCOPE_CONFIG;

export const SCOPE_ORDER = ["virtual_key", "team", "customer", "global"] as const;

// ─── Layout constants (LR: W = horizontal, H = vertical) ──────────────────

export const SRC_W = 260;
export const SRC_H = 80;
export const COND_W = 310;
export const COND_H = 76;
export const RULE_W = 220;
export const RULE_H = 106;
/** Baseline horizontal spacing intent (Dagre uses ranksep for rank-to-rank gaps). */
export const H_GAP = 280;
/** Baseline vertical spacing intent (Dagre uses nodesep within a rank). */
export const V_GAP = 36;

/** Dagre: minimum horizontal gap between layers (LR ranks / columns). Higher = calmer graph. */
export const DAGRE_RANKSEP = 300;
/** Dagre: minimum vertical gap between nodes sharing a rank. */
export const DAGRE_NODESEP = 52;
/** Dagre: margin around the laid-out bounding box. */
export const DAGRE_MARGIN = 48;

/** Default padding when fitting the graph to the viewport (fraction of viewport). */
export const FIT_VIEW_PADDING = 0.14;
// TreeRoute is what the tree draws for one model router: its condition, where
// it sits (scope and priority), whether it is on and chained, and its targets.
// A classifier router's targets each carry the tier they serve.
export interface TreeRoute {
	id: string;
	name: string;
	cel_expression: string;
	targets: { provider?: string; model?: string; weight: number; tier?: string }[];
	scope: string;
	scope_id?: string;
	priority: number;
	enabled: boolean;
	chain: boolean;
}

// treeRoutes turns the saved routers into what the tree draws, in the order
// they are tried within a scope: lowest priority first.
export function treeRoutes(routers: ModelRouter[]): TreeRoute[] {
	return routers
		.map((router) => ({
			id: router.id,
			name: router.name,
			cel_expression: router.routing.cel_expression ?? "",
			targets: (router.targets ?? []).map(({ provider, model, weight, tier }) => ({ provider, model, weight, tier })),
			scope: router.routing.scope,
			scope_id: router.routing.scope_id ?? undefined,
			priority: router.routing.priority,
			enabled: router.routing.enabled,
			chain: router.routing.chain ?? false,
		}))
		.sort((a, b) => a.priority - b.priority);
}