// Organization entity types, records and links, as the entity API returns them.

export type EntityAttachment = "users" | "entities";

export interface EntityType {
	slug: string;
	name: string;
	plural_name: string;
	icon?: string;
	attachment: EntityAttachment;
	member_types: string[] | null;
	built_in: boolean;
	display_order: number;
	record_count: number;
	created_at?: string;
	updated_at?: string;
}

export interface EntityRecord {
	entity_type: string;
	id: string;
	name: string;
	source_id?: string;
	calendar_aligned: boolean;
	created_at: string;
	updated_at: string;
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

// Display fallbacks for the built-in types when the type list has not loaded.
export const ENTITY_TYPE_TEAM = "team";
export const ENTITY_TYPE_CUSTOMER = "customer";
export const ENTITY_TYPE_BUSINESS_UNIT = "business_unit";