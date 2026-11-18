// Picks organization records of any entity type, stored as "<entity_type>:<id>" refs: a type picker
// narrows the record picker, and in multi mode picks of other types stay as removable chips below it.
// Shared by the log filters, the dashboard, routing rule conditions and guardrail conditions.

import { useEntityRecordName } from "@/components/entities/entityRecordName";
import { EntityRecordSelector } from "@/components/entitySelectors/entityRecordSelector";
import { Badge } from "@/components/ui/badge";
import { ComboboxSelect } from "@/components/ui/combobox";
import { entityTypeName, useEntityTypes } from "@/hooks/useEntityTypes";
import { cn } from "@/lib/utils";
import { formatEntityRef, groupEntityRefs, parseEntityRef } from "@/lib/utils/entityRefs";
import { X } from "lucide-react";
import { useMemo, useState } from "react";
import { useTranslation } from "react-i18next";

const NO_IDS: string[] = [];

export interface EntityRefSelectorProps {
	/** Selected records as "<entity_type>:<id>". Single mode reads the first. */
	value: readonly string[];
	onChange: (refs: string[]) => void;
	/** Lets several records, of any types, be picked. */
	multiple?: boolean;
	className?: string;
	triggerClassName?: string;
	noPortal?: boolean;
	testIdPrefix?: string;
}

/** Type picker plus record picker over "<entity_type>:<id>" refs. */
export function EntityRefSelector({
	value,
	onChange,
	multiple = false,
	className,
	triggerClassName,
	noPortal,
	testIdPrefix = "entity-ref",
}: EntityRefSelectorProps) {
	const { t } = useTranslation("observability");
	const { types, typeOf } = useEntityTypes();
	const groups = useMemo(() => groupEntityRefs(value), [value]);
	const [pickedType, setPickedType] = useState("");
	// Opens on the type of an existing selection, so a saved value shows its record in the picker.
	const activeType = pickedType || groups.keys().next().value || types[0]?.slug || "";
	const typeOptions = useMemo(() => types.map((type) => ({ label: type.name, value: type.slug })), [types]);

	// Replaces the active type's records and keeps the rest, so switching types never drops a pick.
	const setTypeIds = (entityType: string, ids: string[]) => {
		// Pin the type, or clearing its last record would swap the picker to another type's records.
		setPickedType(entityType);
		const others = multiple ? value.filter((ref) => parseEntityRef(ref)?.entityType !== entityType) : [];
		onChange([...others, ...ids.map((id) => formatEntityRef(entityType, id))]);
	};
	const remove = (ref: string) => onChange(value.filter((v) => v !== ref));
	const otherRefs = multiple ? value.filter((ref) => parseEntityRef(ref)?.entityType !== activeType) : NO_IDS;
	const activeIds = groups.get(activeType) ?? NO_IDS;

	return (
		<div className={cn("flex flex-col gap-2", className)} data-testid={testIdPrefix}>
			<ComboboxSelect
				options={typeOptions}
				value={activeType || null}
				onValueChange={(next) => setPickedType(next ?? "")}
				placeholder={t("filters.entityType")}
				aria-label={t("filters.entityType")}
				disableSearch
				hideClear
				noPortal={noPortal}
				className={cn("h-8", triggerClassName)}
				data-testid={`${testIdPrefix}-type`}
				optionTestId={(next) => `${testIdPrefix}-type-${next}`}
			/>
			{activeType &&
				(multiple ? (
					<EntityRecordSelector
						key={activeType}
						entityType={activeType}
						multiple
						value={activeIds}
						onChange={(ids) => setTypeIds(activeType, ids)}
						triggerClassName="!min-h-8"
					/>
				) : (
					<EntityRecordSelector
						key={activeType}
						entityType={activeType}
						value={activeIds[0] ?? ""}
						onChange={(id) => setTypeIds(activeType, id ? [id] : [])}
						noPortal={noPortal}
						triggerClassName={cn("h-8", triggerClassName)}
					/>
				))}
			{otherRefs.length > 0 && (
				<div className="flex flex-wrap gap-1" data-testid={`${testIdPrefix}-chips`}>
					{otherRefs.map((ref) => (
						<EntityRefChip key={ref} value={ref} typeOf={typeOf} onRemove={() => remove(ref)} />
					))}
				</div>
			)}
		</div>
	);
}

/** A removable chip for a picked record of a type other than the one in the picker. */
export function EntityRefChip({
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