import type { EntityRbacResource } from "@enterprise/lib";
import { formatEntityRef } from "@/lib/utils/entityRefs";

const ENTITY_RESOURCE_PREFIX = "Entities:";

/** The RBAC resource that gates records of an entity type; every type has its own. */
export function entityRbacResource(entityType: string): EntityRbacResource {
	return `${ENTITY_RESOURCE_PREFIX}${entityType}`;
}

/** The entity type slug a per-type resource gates, or undefined for any other resource. */
export function entityTypeFromRbacResource(resource: string): string | undefined {
	return resource.startsWith(ENTITY_RESOURCE_PREFIX) ? resource.slice(ENTITY_RESOURCE_PREFIX.length) : undefined;
}

// Built-in types keep the test id prefixes their screens always had.
const TEST_ID_PREFIXES: Record<string, string> = { team: "team", business_unit: "bu", customer: "customer" };

/** The data-testid prefix for an entity type's list, sheets and rows. */
export function entityTestIdPrefix(entityType: string): string {
	return TEST_ID_PREFIXES[entityType] ?? `entity-${entityType}`;
}

// Built-in types keep the logs params their links always used; other types filter through entity=.
const LOG_FILTER_PARAMS: Record<string, string> = { team: "team_ids", customer: "customer_ids", business_unit: "business_unit_ids" };

/** The logs page search that filters to one record. */
export function entityLogSearch(entityType: string, id: string): Record<string, string[]> {
	const param = LOG_FILTER_PARAMS[entityType];
	return param ? { [param]: [id] } : { entity: [formatEntityRef(entityType, id)] };
}

/** Teams and business units keep their read-only names; customers and custom types can be renamed. */
export function entityRenameable(entityType: string): boolean {
	return entityType !== "team" && entityType !== "business_unit";
}