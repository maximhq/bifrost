// Unified async dataset selector, the single way to pick an evals dataset (test runs,
// log curation, evaluator tests).
//
// Lives in OSS because /evals/datasets is an OSS endpoint. Search and paging are
// server-side, so a workspace with more datasets than one page still reaches every one.

import {
	EntitySelector,
	ENTITY_SELECTOR_PAGE_SIZE,
	type EntitySelectorCommonProps,
	type EntityLabelResolverProps,
	type EntitySelectorModeProps,
	useEntitySelectorPages,
	useEntitySelectorSearch,
} from "@/components/entitySelectors/entitySelector";
import { useGetEvalDatasetQuery, useGetEvalDatasetsQuery } from "@/lib/store";
import { useEffect, useMemo } from "react";

function DatasetLabelResolver({ id, onResolved }: EntityLabelResolverProps) {
	const { data } = useGetEvalDatasetQuery(id);
	const dataset = data?.dataset;
	useEffect(() => {
		if (dataset) onResolved({ value: id, label: dataset.name || id });
	}, [dataset, id, onResolved]);
	return null;
}

interface DatasetSelectorOwnProps extends EntitySelectorCommonProps {
	/** Page size for each search request. */
	limit?: number;
}

export type DatasetSelectorProps = DatasetSelectorOwnProps & EntitySelectorModeProps;

export function DatasetSelector({ limit = ENTITY_SELECTOR_PAGE_SIZE, ...props }: DatasetSelectorProps) {
	const search = useEntitySelectorSearch();

	const { currentData, isFetching, isError, refetch } = useGetEvalDatasetsQuery(
		{ limit, offset: search.offset, search: search.debouncedSearch || undefined },
		{ skip: search.skip },
	);

	// Memoized so EntitySelector's effects don't re-run every render.
	const entries = useMemo(
		() =>
			currentData?.datasets?.map((dataset) => ({
				value: dataset.id,
				label: dataset.name || dataset.id,
			})),
		[currentData],
	);

	const listProps = useEntitySelectorPages(search, { entries, totalCount: currentData?.total, isFetching, isError, refetch });

	return (
		<EntitySelector {...props} LabelResolver={DatasetLabelResolver} entityLabel="dataset" entityLabelPlural="datasets" {...listProps} />
	);
}