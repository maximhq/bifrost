// One "Entity" filter section shared by the LLM, MCP, agent and relay log sidebars and the dashboard:
// pick a type, then records of it. Selections are stored as "<entity_type>:<id>" in the filters' `entity` list.

import { EntityRefSelector } from "@/components/entitySelectors/entityRefSelector";
import { FilterSection } from "@/components/filters/primitives";
import { useEntityTypes } from "@/hooks/useEntityTypes";
import { useTranslation } from "react-i18next";

const NO_REFS: string[] = [];

interface EntityRecordsFilterProps<F extends { entity?: string[] }> {
	filters: F;
	onFiltersChange: (filters: F) => void;
	testIdPrefix?: string;
}

/** The sidebar section; hidden when the deployment exposes no entity types to the caller. */
export function EntityRecordsFilter<F extends { entity?: string[] }>({
	filters,
	onFiltersChange,
	testIdPrefix = "entity-filter",
}: EntityRecordsFilterProps<F>) {
	const { t } = useTranslation("observability");
	const { types, isLoading, isError } = useEntityTypes();
	const selected = filters.entity ?? NO_REFS;

	if ((isError || (!isLoading && types.length === 0)) && selected.length === 0) return null;

	return (
		<FilterSection title={t("filters.entity")} defaultOpen={selected.length > 0} loading={isLoading} testId={`${testIdPrefix}-toggle`}>
			<EntityRefSelector
				multiple
				value={selected}
				onChange={(entity) => onFiltersChange({ ...filters, entity })}
				className="p-2"
				testIdPrefix={testIdPrefix}
			/>
		</FilterSection>
	);
}