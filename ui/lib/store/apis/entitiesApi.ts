import type {
	CreateEntityRequest,
	EntityLinkRequest,
	EntityLinksResponse,
	EntityRecord,
	EntityType,
	GetEntitiesParams,
	GetEntitiesResponse,
	UpdateEntityRequest,
} from "@/lib/types/entities";
import { baseApi } from "./baseApi";

const seg = encodeURIComponent;
const entityUrl = (entityType: string, entityId?: string) =>
	`/governance/entities/${seg(entityType)}${entityId !== undefined ? `/${seg(entityId)}` : ""}`;

// Records feed counts on the type list, owner names on virtual keys, parent badges on other records
// and the records a user belongs to, so a write refreshes all of them.
const RECORD_WRITE_TAGS = ["Entities", "EntityLinks", "EntityTypes", "VirtualKeys", "UserEntities"] as const;
// A link changes which records a user reaches through others.
const LINK_WRITE_TAGS = ["EntityLinks", "Entities", "UserEntities"] as const;

// The entity API: every organization type and its records through one route family.
export const entitiesApi = baseApi.injectEndpoints({
	endpoints: (builder) => ({
		getEntityTypes: builder.query<{ entity_types: EntityType[] }, void>({
			query: () => "/governance/entity-types",
			providesTags: ["EntityTypes"],
		}),

		getEntities: builder.query<GetEntitiesResponse, GetEntitiesParams>({
			query: ({ entityType, search, limit, offset, parentType, parentId, sortBy, order }) => ({
				url: entityUrl(entityType),
				params: {
					...(search && { search }),
					...(limit && { limit }),
					...(offset !== undefined && { offset }),
					...(parentType && { parent_type: parentType }),
					...(parentId && { parent_id: parentId }),
					...(sortBy && { sort_by: sortBy, order: order || "asc" }),
				},
			}),
			providesTags: (_r, _e, { entityType }) => ["Entities", { type: "Entities", id: entityType }],
		}),

		getEntity: builder.query<{ entity: EntityRecord }, { entityType: string; entityId: string }>({
			query: ({ entityType, entityId }) => entityUrl(entityType, entityId),
			providesTags: (_r, _e, { entityType, entityId }) => ["Entities", { type: "Entities", id: `${entityType}:${entityId}` }],
		}),

		createEntity: builder.mutation<{ message: string; entity: EntityRecord }, CreateEntityRequest>({
			query: ({ entityType, ...body }) => ({ url: entityUrl(entityType), method: "POST", body }),
			invalidatesTags: [...RECORD_WRITE_TAGS],
		}),

		updateEntity: builder.mutation<{ message: string; entity: EntityRecord }, UpdateEntityRequest>({
			query: ({ entityType, entityId, ...body }) => ({ url: entityUrl(entityType, entityId), method: "PUT", body }),
			invalidatesTags: [...RECORD_WRITE_TAGS],
		}),

		deleteEntity: builder.mutation<{ message: string }, { entityType: string; entityId: string }>({
			query: ({ entityType, entityId }) => ({ url: entityUrl(entityType, entityId), method: "DELETE" }),
			invalidatesTags: [...RECORD_WRITE_TAGS, "EntityMembers"],
		}),

		getEntityLinks: builder.query<EntityLinksResponse, { entityType: string; entityId: string }>({
			query: ({ entityType, entityId }) => `${entityUrl(entityType, entityId)}/links`,
			providesTags: (_r, _e, { entityType, entityId }) => [{ type: "EntityLinks", id: `${entityType}:${entityId}` }, "EntityLinks"],
		}),

		linkEntity: builder.mutation<{ message: string }, EntityLinkRequest>({
			query: ({ entityType, entityId, ...body }) => ({ url: `${entityUrl(entityType, entityId)}/links`, method: "PUT", body }),
			invalidatesTags: [...LINK_WRITE_TAGS],
		}),

		unlinkEntity: builder.mutation<{ message: string }, { entityType: string; entityId: string; parentType: string; parentId: string }>({
			query: ({ entityType, entityId, parentType, parentId }) => ({
				url: `${entityUrl(entityType, entityId)}/links/${seg(parentType)}/${seg(parentId)}`,
				method: "DELETE",
			}),
			invalidatesTags: [...LINK_WRITE_TAGS],
		}),
	}),
});

export const {
	useGetEntityTypesQuery,
	useGetEntitiesQuery,
	useLazyGetEntitiesQuery,
	useGetEntityQuery,
	useLazyGetEntityQuery,
	useCreateEntityMutation,
	useUpdateEntityMutation,
	useDeleteEntityMutation,
	useGetEntityLinksQuery,
	useLinkEntityMutation,
	useUnlinkEntityMutation,
} = entitiesApi;