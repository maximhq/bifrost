import { ComboboxSelect } from "@/components/ui/combobox";
import { entityTypeName, useEntityTypes } from "@/hooks/useEntityTypes";
import type { LogFilters } from "@/lib/types/logs";
import { forwardRef, useMemo } from "react";
import { useTranslation } from "react-i18next";
import { DimensionRankingsTabView, type DimensionRankingsTabViewHandle } from "./dimensionRankingsTabView";

interface EntityRankingsTabViewProps {
	filters: LogFilters;
	active: boolean;
	/** The picked type slug; empty picks the first type. */
	entityType: string;
	onEntityTypeChange: (entityType: string) => void;
	pdfMode?: boolean;
}

/** Ranks the records of any entity type, custom ones included, from each request's entity_ids. */
export const EntityRankingsTabView = forwardRef<DimensionRankingsTabViewHandle, EntityRankingsTabViewProps>(function EntityRankingsTabView(
	{ filters, active, entityType, onEntityTypeChange, pdfMode },
	ref,
) {
	const { t } = useTranslation("observability");
	const { types, typeOf } = useEntityTypes({ skip: !active });
	const activeType = typeOf(entityType)?.slug ?? types[0]?.slug ?? "";
	const typeOptions = useMemo(() => types.map((type) => ({ label: type.name, value: type.slug })), [types]);

	return (
		<div className="flex flex-col gap-3">
			<ComboboxSelect
				options={typeOptions}
				value={activeType || null}
				onValueChange={(next) => onEntityTypeChange(next ?? "")}
				placeholder={t("dashboard.rankings.entityType")}
				aria-label={t("dashboard.rankings.entityType")}
				disableSearch
				hideClear
				className="h-8 w-[220px]"
				data-testid="dashboard-entity-rankings-type"
				optionTestId={(next) => `dashboard-entity-rankings-type-${next}`}
			/>
			{activeType && (
				<DimensionRankingsTabView
					key={activeType}
					ref={ref}
					filters={filters}
					active={active}
					dimension={`entity:${activeType}`}
					dimensionLabel={entityTypeName(typeOf(activeType), activeType)}
					testIdPrefix="dashboard-entity-rankings"
					dataKey="entityRankingsData"
					pdfMode={pdfMode}
				/>
			)}
		</div>
	);
});