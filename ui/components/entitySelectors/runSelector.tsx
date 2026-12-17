// Unified async test run selector, the single way to pick an existing run (the baseline a run
// report is read against).
//
// Lives in OSS because /evals/runs is an OSS endpoint. Search and paging are server-side, so a
// workspace with more runs than one page still reaches every one.

import {
	EntitySelector,
	ENTITY_SELECTOR_PAGE_SIZE,
	type EntitySelectorCommonProps,
	type EntityLabelResolverProps,
	type EntitySelectorModeProps,
	useEntitySelectorPages,
	useEntitySelectorSearch,
} from "@/components/entitySelectors/entitySelector";
import { useGetEvalRunQuery, useGetEvalRunsQuery } from "@/lib/store";
import { useEffect, useMemo } from "react";

function RunLabelResolver({ id, onResolved }: EntityLabelResolverProps) {
	const { data } = useGetEvalRunQuery(id);
	const run = data?.run;
	useEffect(() => {
		if (run) onResolved({ value: id, label: run.name || id });
	}, [run, id, onResolved]);
	return null;
}

interface RunSelectorOwnProps extends EntitySelectorCommonProps {
	/** Page size for each search request. */
	limit?: number;
	/** Lists only the runs on this dataset. */
	datasetId?: string;
}

export type RunSelectorProps = RunSelectorOwnProps & EntitySelectorModeProps;

export function RunSelector({ limit = ENTITY_SELECTOR_PAGE_SIZE, datasetId, ...props }: RunSelectorProps) {
	const search = useEntitySelectorSearch();

	const { currentData, isFetching, isError, refetch } = useGetEvalRunsQuery(
		{
			limit,
			offset: search.offset,
			search: search.debouncedSearch || undefined,
			dataset_id: datasetId,
		},
		{ skip: search.skip },
	);

	// Memoized so EntitySelector's effects don't re-run every render.
	const entries = useMemo(
		() =>
			currentData?.runs?.map((run) => ({
				value: run.id,
				label: run.name || run.id,
			})),
		[currentData],
	);

	const listProps = useEntitySelectorPages(search, {
		entries,
		totalCount: currentData?.total,
		isFetching,
		isError,
		refetch,
	});

	return <EntitySelector {...props} LabelResolver={RunLabelResolver} entityLabel="run" entityLabelPlural="runs" {...listProps} />;
}