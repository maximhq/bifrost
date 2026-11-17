// Async selector for records of any entity type, read through the entity API. The type is a prop,
// so one wrapper serves teams, customers and every type a deployment defines; teamSelector,
// customerSelector and businessUnitSelector are thin aliases over it.

import {
	EntitySelector,
	ENTITY_SELECTOR_PAGE_SIZE,
	type EntitySelectorCommonProps,
	type EntityLabelResolverProps,
	type EntitySelectorModeProps,
	useEntitySelectorPages,
	useEntitySelectorSearch,
} from "@/components/entitySelectors/entitySelector";
import { useGetEntitiesQuery, useGetEntityQuery, useGetEntityTypesQuery } from "@/lib/store/apis/entitiesApi";
import { type ComponentType, useEffect, useMemo } from "react";
import { typePlural } from "@/lib/utils/entityTypeName";

// labelResolverFor binds a label resolver to one type, since the resolver contract carries only an id.
function labelResolverFor(entityType: string): ComponentType<EntityLabelResolverProps> {
	return function EntityRecordLabelResolver({ id, onResolved }: EntityLabelResolverProps) {
		const { data } = useGetEntityQuery({ entityType, entityId: id });
		const record = data?.entity;
		useEffect(() => {
			if (record?.id) onResolved({ value: id, label: record.name || id });
		}, [record, id, onResolved]);
		return null;
	};
}

export interface EntityRecordSelectorOwnProps extends EntitySelectorCommonProps {
	/** Entity type slug whose records are listed. */
	entityType: string;
	/** Page size for each search request. Offset-paged. */
	limit?: number;
	/** Lists only records linked into this parent record. */
	parentType?: string;
	parentId?: string;
}

export type EntityRecordSelectorProps = EntityRecordSelectorOwnProps & EntitySelectorModeProps;

/** Props for a selector bound to one type; the mode union stays intact so onChange keeps its type. */
export type BoundEntityRecordSelectorProps = Omit<EntityRecordSelectorOwnProps, "entityType"> & EntitySelectorModeProps;

export function EntityRecordSelector({
	entityType,
	limit = ENTITY_SELECTOR_PAGE_SIZE,
	parentType,
	parentId,
	...props
}: EntityRecordSelectorProps) {
	const search = useEntitySelectorSearch();
	const { data: typesData } = useGetEntityTypesQuery();
	const type = typesData?.entity_types.find((t) => t.slug === entityType);

	const { currentData, isFetching, isError, refetch } = useGetEntitiesQuery(
		{ entityType, limit, offset: search.offset, search: search.debouncedSearch || undefined, parentType, parentId },
		{ skip: search.skip },
	);

	// The primary parent is what tells two records with the same name apart.
	const entries = useMemo(
		() =>
			currentData?.entities.map((record) => ({
				value: record.id,
				label: record.name || record.id,
				description: (record.parents?.find((p) => p.is_primary) ?? record.parents?.[0])?.name,
			})),
		[currentData],
	);
	const LabelResolver = useMemo(() => labelResolverFor(entityType), [entityType]);
	const listProps = useEntitySelectorPages(search, { entries, totalCount: currentData?.total_count, isFetching, isError, refetch });

	return (
		<EntitySelector
			{...props}
			LabelResolver={LabelResolver}
			entityLabel={(type?.name ?? entityType).toLowerCase()}
			entityLabelPlural={typePlural(type, entityType).toLowerCase()}
			{...listProps}
		/>
	);
}