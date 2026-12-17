// Unified async evaluator selector, the single way to pick saved evaluators (test runs,
// adding evaluators to a finished run).
//
// Lives in OSS because /evals/evaluators is an OSS endpoint. Search and paging are
// server-side, so a workspace with more evaluators than one page still reaches every one.

import {
	EntitySelector,
	ENTITY_SELECTOR_PAGE_SIZE,
	type EntitySelectorCommonProps,
	type EntityLabelResolverProps,
	type EntitySelectorModeProps,
	useEntitySelectorPages,
	useEntitySelectorSearch,
} from "@/components/entitySelectors/entitySelector";
import { useGetEvaluatorQuery, useGetEvaluatorsQuery } from "@/lib/store";
import { useEffect, useMemo } from "react";

function EvaluatorLabelResolver({ id, onResolved }: EntityLabelResolverProps) {
	const { data } = useGetEvaluatorQuery(id);
	const evaluator = data?.evaluator;
	useEffect(() => {
		if (evaluator) onResolved({ value: id, label: evaluator.name || id });
	}, [evaluator, id, onResolved]);
	return null;
}

interface EvaluatorSelectorOwnProps extends EntitySelectorCommonProps {
	/** Page size for each search request. */
	limit?: number;
}

export type EvaluatorSelectorProps = EvaluatorSelectorOwnProps & EntitySelectorModeProps;

export function EvaluatorSelector({ limit = ENTITY_SELECTOR_PAGE_SIZE, ...props }: EvaluatorSelectorProps) {
	const search = useEntitySelectorSearch();

	const { currentData, isFetching, isError, refetch } = useGetEvaluatorsQuery(
		{ limit, offset: search.offset, search: search.debouncedSearch || undefined },
		{ skip: search.skip },
	);

	// Memoized so EntitySelector's effects don't re-run every render.
	const entries = useMemo(
		() =>
			currentData?.evaluators?.map((evaluator) => ({
				value: evaluator.id,
				label: evaluator.name || evaluator.id,
				description: evaluator.variables.join(", ") || undefined,
			})),
		[currentData],
	);

	const listProps = useEntitySelectorPages(search, { entries, totalCount: currentData?.total, isFetching, isError, refetch });

	return (
		<EntitySelector
			{...props}
			LabelResolver={EvaluatorLabelResolver}
			entityLabel="evaluator"
			entityLabelPlural="evaluators"
			{...listProps}
		/>
	);
}