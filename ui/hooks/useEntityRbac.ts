import { useEntityTypes } from "@/hooks/useEntityTypes";
import { entityRbacResource, entityTypeFromRbacResource } from "@/lib/utils/entityRbac";
import { RbacOperation, useRbacContext } from "@enterprise/lib";
import { useCallback, useMemo } from "react";

/**
 * Per-type entity permissions for one operation: `allows(slug)` checks a single type, and `allowsAny`
 * is true when the user holds the operation on at least one type.
 */
export function useEntityRbac(operation: RbacOperation = RbacOperation.View) {
	const { isAllowed, permissions } = useRbacContext();
	const { types } = useEntityTypes();
	const allows = useCallback((slug: string) => isAllowed(entityRbacResource(slug), operation), [isAllowed, operation]);
	// Grants are scanned too, so access is known before the type list loads.
	const allowsAny = useMemo(
		() =>
			types.some((type) => allows(type.slug)) ||
			Object.entries(permissions).some(
				([resource, ops]) => entityTypeFromRbacResource(resource) !== undefined && ops?.[operation] === true,
			),
		[types, allows, permissions, operation],
	);
	return { allows, allowsAny };
}