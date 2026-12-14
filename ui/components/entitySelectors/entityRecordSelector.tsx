// Async selector for records of any entity type, read through the entity API. The type is a prop,
// so one wrapper serves teams, customers and every type a deployment defines; teamSelector and
// customerSelector stay as their own wrappers until their callers move.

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

interface EntityRecordSelectorOwnProps extends EntitySelectorCommonProps {
	/** Entity type slug whose records are listed. */
	entityType: string;
	/** Page size for each search request. Offset-paged. */
	limit?: number;
}

export type EntityRecordSelectorProps = EntityRecordSelectorOwnProps & EntitySelectorModeProps;

export function EntityRecordSelector({ entityType, limit = ENTITY_SELECTOR_PAGE_SIZE, ...props }: EntityRecordSelectorProps) {
	const search = useEntitySelectorSearch();
	const { data: typesData } = useGetEntityTypesQuery();
	const type = typesData?.entity_types.find((t) => t.slug === entityType);

	const { currentData, isFetching, isError, refetch } = useGetEntitiesQuery(
		{ entityType, limit, offset: search.offset, search: search.debouncedSearch || undefined },
		{ skip: search.skip },
	);

	const entries = useMemo(
		() => currentData?.entities.map((record) => ({ value: record.id, label: record.name || record.id })),
		[currentData],
	);
	const LabelResolver = useMemo(() => labelResolverFor(entityType), [entityType]);
	const listProps = useEntitySelectorPages(search, { entries, totalCount: currentData?.total_count, isFetching, isError, refetch });

	return (
		<EntitySelector
			{...props}
			LabelResolver={LabelResolver}
			entityLabel={(type?.name ?? entityType).toLowerCase()}
			entityLabelPlural={(type?.plural_name ?? entityType).toLowerCase()}
			{...listProps}
		/>
	);
}