// Organization entity types, records and links, as the entity API returns them.

import type { Budget, CreateBudgetRequest, RateLimit } from "./governance";

export type EntityAttachment = "users" | "entities";

export interface EntityType {
	slug: string;
	name: string;
	icon?: string;
	attachment: EntityAttachment;
	member_types: string[] | null;
	built_in: boolean;
	display_order: number;
	record_count: number;
	created_at?: string;
	updated_at?: string;
}

/** A parent record a record is linked into, as the list and detail responses carry it. */
export interface EntityParent {
	entity_type: string;
	id: string;
	name: string;
	is_primary: boolean;
}

export interface EntityRecord {
	entity_type: string;
	id: string;
	name: string;
	source_id?: string;
	calendar_aligned: boolean;
	/** The record's own content-logging decision: absent or null inherits, true off, false on. */
	disable_content_logging?: boolean | null;
	created_by_user_id?: string;
	created_at: string;
	updated_at: string;
	budgets?: Budget[];
	rate_limit?: RateLimit;
	virtual_key_count: number;
	/** People in the record; for a type attached to other entities, the people reached through them. */
	member_count: number;
	parents: EntityParent[];
}

export interface EntityLink {
	child_type: string;
	child_id: string;
	parent_type: string;
	parent_id: string;
	is_primary: boolean;
	source: string;
	created_at: string;
}

export interface GetEntitiesParams {
	entityType: string;
	search?: string;
	limit?: number;
	offset?: number;
	parentType?: string;
	parentId?: string;
	sortBy?: string;
	order?: string;
}

export interface GetEntitiesResponse {
	entities: EntityRecord[];
	total_count: number;
	limit: number;
	offset: number;
}

export interface EntityLinksResponse {
	parents: EntityLink[];
	children: EntityLink[];
}

export interface EntityLinkRequest {
	entityType: string;
	entityId: string;
	parent_type: string;
	parent_id: string;
	is_primary?: boolean;
}

export interface EntityRateLimitRequest {
	token_max_limit?: number | null;
	token_reset_duration?: string | null;
	request_max_limit?: number | null;
	request_reset_duration?: string | null;
}

export interface CreateEntityRequest {
	entityType: string;
	name: string;
	id?: string;
	calendar_aligned?: boolean;
	budgets?: CreateBudgetRequest[];
	rate_limit?: EntityRateLimitRequest;
	/** The record's own content-logging decision; only types that hold people take one. */
	disable_content_logging?: boolean;
}

/** Omitted fields stay as they are; an empty budgets array removes every budget and a rate limit
 * naming neither maximum removes the rate limit. */
export interface UpdateEntityRequest {
	entityType: string;
	entityId: string;
	name?: string;
	calendar_aligned?: boolean;
	budgets?: CreateBudgetRequest[];
	rate_limit?: EntityRateLimitRequest;
	reset_budget_usage?: boolean;
	/** Tri-state: omit to leave it, null to inherit, true or false to set it. */
	disable_content_logging?: boolean | null;
}

/** A virtual key's owner: an entity record, or (enterprise) a user under type "user". */
export interface OwnerRef {
	type: string;
	id: string;
}

export interface OwnerView extends OwnerRef {
	name: string;
}

// Slugs of the built-in types; names and icons still come from the type list.
export const ENTITY_TYPE_TEAM = "team";
export const ENTITY_TYPE_CUSTOMER = "customer";
export const ENTITY_TYPE_BUSINESS_UNIT = "business_unit";
/** The owner type a virtual key names when a user owns it. Users are not entity records. */
export const OWNER_TYPE_USER = "user";