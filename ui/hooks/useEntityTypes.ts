import { useGetEntityTypesQuery } from "@/lib/store/apis/entitiesApi";
import type { EntityType } from "@/lib/types/entities";
import { typePlural } from "@/lib/utils/entityTypeName";
import { useCallback, useMemo } from "react";

const NO_TYPES: EntityType[] = [];

/** The deployment's entity types in display order, with a lookup by slug. */
export function useEntityTypes(options?: { skip?: boolean }) {
	const { data, isLoading, isError, refetch } = useGetEntityTypesQuery(undefined, { skip: options?.skip });
	const types = useMemo(
		() => (data?.entity_types ? [...data.entity_types].sort((a, b) => a.display_order - b.display_order) : NO_TYPES),
		[data],
	);
	const typeOf = useCallback((slug: string | undefined) => (slug ? types.find((t) => t.slug === slug) : undefined), [types]);
	const userTypes = useMemo(() => types.filter((t) => t.attachment === "users"), [types]);
	return { types, userTypes, typeOf, isLoading, isError, refetch };
}

/** The display name of a type, falling back to its slug while the list loads. */
export function entityTypeName(type: EntityType | undefined, slug: string, plural = false): string {
	if (!type) return slug;
	return plural ? typePlural(type) : type.name;
}