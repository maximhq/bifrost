// One "Entity" filter section shared by the LLM, MCP, agent and relay log sidebars: pick a type,
// then records of it. Selections are stored as "<entity_type>:<id>" in the filters' `entity` list.

import { useEntityRecordName } from "@/components/entities/entityRecordName";
import { EntityRecordSelector } from "@/components/entitySelectors/entityRecordSelector";
import { FilterSection } from "@/components/filters/primitives";
import { Badge } from "@/components/ui/badge";
import { ComboboxSelect } from "@/components/ui/combobox";
import { entityTypeName, useEntityTypes } from "@/hooks/useEntityTypes";
import { formatEntityRef, groupEntityRefs, parseEntityRef } from "@/lib/utils/entityRefs";
import { X } from "lucide-react";
import { useMemo, useState } from "react";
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
	const { types, typeOf, isLoading, isError } = useEntityTypes();
	const selected = filters.entity ?? NO_REFS;
	const groups = useMemo(() => groupEntityRefs(selected), [selected]);
	const [pickedType, setPickedType] = useState("");
	// Opens on the type of an existing selection, so a shared link shows its records in the picker.
	const activeType = pickedType || groups.keys().next().value || types[0]?.slug || "";
	const typeOptions = useMemo(() => types.map((type) => ({ label: type.name, value: type.slug })), [types]);

	if ((isError || (!isLoading && types.length === 0)) && selected.length === 0) return null;

	// Replaces the active type's records and keeps the rest, so switching types never drops a pick.
	const setTypeIds = (entityType: string, ids: string[]) => {
		// Pin the type, or clearing its last record would swap the picker to another type's records.
		setPickedType(entityType);
		const others = selected.filter((value) => parseEntityRef(value)?.entityType !== entityType);
		onFiltersChange({ ...filters, entity: [...others, ...ids.map((id) => formatEntityRef(entityType, id))] });
	};
	const remove = (value: string) => onFiltersChange({ ...filters, entity: selected.filter((v) => v !== value) });

	// The active type's records are chips inside the picker; other types' picks are listed below it.
	const otherRefs = selected.filter((value) => parseEntityRef(value)?.entityType !== activeType);

	return (
		<FilterSection title={t("filters.entity")} defaultOpen={selected.length > 0} loading={isLoading} testId={`${testIdPrefix}-toggle`}>
			<div className="flex flex-col gap-2 p-2" data-testid={testIdPrefix}>
				<ComboboxSelect
					options={typeOptions}
					value={activeType || null}
					onValueChange={(value) => setPickedType(value ?? "")}
					placeholder={t("filters.entityType")}
					aria-label={t("filters.entityType")}
					disableSearch
					hideClear
					className="h-8"
					data-testid={`${testIdPrefix}-type`}
					optionTestId={(value) => `${testIdPrefix}-type-${value}`}
				/>
				{activeType && (
					<EntityRecordSelector
						key={activeType}
						entityType={activeType}
						multiple
						value={groups.get(activeType) ?? NO_REFS}
						onChange={(ids) => setTypeIds(activeType, ids)}
						triggerClassName="!min-h-8"
					/>
				)}
				{otherRefs.length > 0 && (
					<div className="flex flex-wrap gap-1" data-testid={`${testIdPrefix}-chips`}>
						{otherRefs.map((value) => (
							<EntityRefChip key={value} value={value} typeOf={typeOf} onRemove={() => remove(value)} />
						))}
					</div>
				)}
			</div>
		</FilterSection>
	);
}

/** A removable chip for a picked record of a type other than the one in the picker. */
function EntityRefChip({
	value,
	typeOf,
	onRemove,
}: {
	value: string;
	typeOf: ReturnType<typeof useEntityTypes>["typeOf"];
	onRemove: () => void;
}) {
	const { t } = useTranslation("observability");
	const ref = parseEntityRef(value);
	const name = useEntityRecordName(ref?.entityType ?? "", ref?.id ?? "");
	const label = ref ? t("filters.entityChip", { type: entityTypeName(typeOf(ref.entityType), ref.entityType), name }) : value;
	return (
		<Badge variant="secondary" className="max-w-full gap-1 pr-1" title={value}>
			<span className="truncate">{label}</span>
			<button
				type="button"
				className="hover:bg-muted-foreground/20 rounded-sm p-0.5"
				onClick={onRemove}
				aria-label={t("filters.removeEntityFilter", { name: label })}
				data-testid={`entity-filter-remove-${value}`}
			>
				<X className="size-3" />
			</button>
		</Badge>
	);
}