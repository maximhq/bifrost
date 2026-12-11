// Routing rules and model routers can be scoped to a record of any entity type. Team and customer have
// their own translated options; these hooks cover the types a deployment adds.

import { useGetEntityTypesQuery } from "@/lib/store/apis/entitiesApi";
import type { EntityType } from "@/lib/types/entities";
import { getScopeLabel } from "@/lib/utils/labels";
import { useCallback, useMemo } from "react";

// Scopes with their own translated label and selector.
const FIXED_SCOPES = new Set(["global", "team", "customer", "virtual_key", "user"]);

/** Entity types a rule can be scoped to beyond team and customer, in display order. */
export function useEntityTypeScopes(): EntityType[] {
	const { data } = useGetEntityTypesQuery();
	return useMemo(
		() => (data?.entity_types ?? []).filter((type) => !FIXED_SCOPES.has(type.slug)).sort((a, b) => a.display_order - b.display_order),
		[data],
	);
}

/** Whether a scope is a record of an entity type other than team and customer. */
export function isEntityTypeScope(scope: string): boolean {
	return !!scope && !FIXED_SCOPES.has(scope);
}

/** Returns a labeler for any scope, using the type's name for entity type scopes. */
export function useScopeLabel(): (scope: string) => string {
	const types = useEntityTypeScopes();
	return useCallback((scope: string) => types.find((type) => type.slug === scope)?.name ?? getScopeLabel(scope), [types]);
}