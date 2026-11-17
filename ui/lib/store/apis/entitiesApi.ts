import type {
	EntityLinkRequest,
	EntityLinksResponse,
	EntityRecord,
	EntityType,
	GetEntitiesParams,
	GetEntitiesResponse,
} from "@/lib/types/entities";
import { baseApi } from "./baseApi";

// The entity API: every organization type and its records through one route family. Records of
// the built-in types are served by their per-kind handlers on the server, so their responses keep
// the per-kind shape; the generic list below is for types without one.
type RawRecord = { id?: string; name?: string; source_id?: string; calendar_aligned?: boolean; created_at?: string; updated_at?: string };

// The list keys the per-kind handlers answer with, for the types that have them.
const PER_KIND_LIST_KEYS = ["entities", "teams", "customers", "business_units"] as const;

// normalizeEntityList reads a list response in either the generic or a per-kind shape.
function normalizeEntityList(raw: Record<string, unknown>, _meta: unknown, { entityType }: GetEntitiesParams): GetEntitiesResponse {
	const key = PER_KIND_LIST_KEYS.find((k) => Array.isArray(raw?.[k]));
	const rows = (key ? (raw[key] as RawRecord[]) : []) ?? [];
	return {
		entities: rows.map((row) => toRecord(row, entityType)),
		total_count: Number(raw?.total_count ?? raw?.total ?? rows.length),
		limit: Number(raw?.limit ?? 0),
		offset: Number(raw?.offset ?? 0),
	};
}

// normalizeEntityRecord reads one record in the generic ({entity}), wrapped per-kind ({team}) or bare shape.
function normalizeEntityRecord(raw: unknown, entityType: string): EntityRecord {
	const obj = (raw ?? {}) as Record<string, unknown>;
	const inner = (obj.entity ?? obj[entityType] ?? obj) as RawRecord;
	return toRecord(inner, entityType);
}

// toRecord keeps the fields every type shares.
function toRecord(row: RawRecord, entityType: string): EntityRecord {
	return {
		entity_type: entityType,
		id: row.id ?? "",
		name: row.name ?? row.id ?? "",
		source_id: row.source_id,
		calendar_aligned: !!row.calendar_aligned,
		created_at: row.created_at ?? "",
		updated_at: row.updated_at ?? "",
	};
}

export const entitiesApi = baseApi.injectEndpoints({
	endpoints: (builder) => ({
		getEntityTypes: builder.query<{ entity_types: EntityType[] }, void>({
			query: () => "/governance/entity-types",
			providesTags: ["EntityTypes"],
		}),

		getEntities: builder.query<GetEntitiesResponse, GetEntitiesParams>({
			query: ({ entityType, search, limit, offset, parentType, parentId }) => ({
				url: `/governance/entities/${encodeURIComponent(entityType)}`,
				params: {
					...(search && { search }),
					...(limit && { limit }),
					...(offset !== undefined && { offset }),
					...(parentType && { parent_type: parentType }),
					...(parentId && { parent_id: parentId }),
				},
			}),
			transformResponse: normalizeEntityList,
			providesTags: (_r, _e, { entityType }) => [{ type: "Entities", id: entityType }],
		}),

		getEntity: builder.query<{ entity: EntityRecord }, { entityType: string; entityId: string }>({
			query: ({ entityType, entityId }) => `/governance/entities/${encodeURIComponent(entityType)}/${encodeURIComponent(entityId)}`,
			transformResponse: (raw: unknown, _meta, { entityType }) => ({ entity: normalizeEntityRecord(raw, entityType) }),
			providesTags: (_r, _e, { entityType, entityId }) => [{ type: "Entities", id: `${entityType}:${entityId}` }],
		}),

		createEntity: builder.mutation<{ entity: EntityRecord }, { entityType: string; name: string; id?: string }>({
			query: ({ entityType, ...body }) => ({ url: `/governance/entities/${encodeURIComponent(entityType)}`, method: "POST", body }),
			invalidatesTags: (_r, _e, { entityType }) => [{ type: "Entities", id: entityType }, "EntityTypes", "Teams", "Customers"],
		}),

		updateEntity: builder.mutation<
			{ entity: EntityRecord },
			{ entityType: string; entityId: string; name?: string; calendar_aligned?: boolean }
		>({
			query: ({ entityType, entityId, ...body }) => ({
				url: `/governance/entities/${encodeURIComponent(entityType)}/${encodeURIComponent(entityId)}`,
				method: "PUT",
				body,
			}),
			invalidatesTags: (_r, _e, { entityType, entityId }) => [
				{ type: "Entities", id: entityType },
				{ type: "Entities", id: `${entityType}:${entityId}` },
				"Teams",
				"Customers",
			],
		}),

		deleteEntity: builder.mutation<{ message: string }, { entityType: string; entityId: string }>({
			query: ({ entityType, entityId }) => ({
				url: `/governance/entities/${encodeURIComponent(entityType)}/${encodeURIComponent(entityId)}`,
				method: "DELETE",
			}),
			invalidatesTags: (_r, _e, { entityType }) => [
				{ type: "Entities", id: entityType },
				"EntityTypes",
				"EntityLinks",
				"Teams",
				"Customers",
				"VirtualKeys",
			],
		}),

		getEntityLinks: builder.query<EntityLinksResponse, { entityType: string; entityId: string }>({
			query: ({ entityType, entityId }) => `/governance/entities/${encodeURIComponent(entityType)}/${encodeURIComponent(entityId)}/links`,
			providesTags: (_r, _e, { entityType, entityId }) => [{ type: "EntityLinks", id: `${entityType}:${entityId}` }, "EntityLinks"],
		}),

		linkEntity: builder.mutation<{ message: string }, EntityLinkRequest>({
			query: ({ entityType, entityId, ...body }) => ({
				url: `/governance/entities/${encodeURIComponent(entityType)}/${encodeURIComponent(entityId)}/links`,
				method: "PUT",
				body,
			}),
			invalidatesTags: ["EntityLinks", "Entities", "Teams", "Customers"],
		}),

		unlinkEntity: builder.mutation<{ message: string }, { entityType: string; entityId: string; parentType: string; parentId: string }>({
			query: ({ entityType, entityId, parentType, parentId }) => ({
				url: `/governance/entities/${encodeURIComponent(entityType)}/${encodeURIComponent(entityId)}/links/${encodeURIComponent(parentType)}/${encodeURIComponent(parentId)}`,
				method: "DELETE",
			}),
			invalidatesTags: ["EntityLinks", "Entities", "Teams", "Customers"],
		}),
	}),
});

export const {
	useGetEntityTypesQuery,
	useGetEntitiesQuery,
	useLazyGetEntitiesQuery,
	useGetEntityQuery,
	useCreateEntityMutation,
	useUpdateEntityMutation,
	useDeleteEntityMutation,
	useGetEntityLinksQuery,
	useLinkEntityMutation,
	useUnlinkEntityMutation,
} = entitiesApi;