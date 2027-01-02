// Table cells the entity list and the entity type sheet share, so a record reads the same in both.

import { formatResetDuration } from "@/components/budgetDisplay";
import { EntityTypeIcon } from "@/components/entities/entityTypeIcon";
import { Badge } from "@/components/ui/badge";
import { Progress } from "@/components/ui/progress";
import { useEntityTypes } from "@/hooks/useEntityTypes";
import type { EntityRecord } from "@/lib/types/entities";
import type { Budget } from "@/lib/types/governance";
import { formatCurrency } from "@/lib/utils/governance";
import { useTranslation } from "react-i18next";

const MAX_PARENT_BADGES = 2;

/** The records this one sits under as badges, primary first, with "+N" after two. Pass `parentType` for one type's column. */
export function ParentBadges({ record, parentType }: { record: EntityRecord; parentType?: string }) {
	const { typeOf } = useEntityTypes();
	const parents = (record.parents ?? []).filter((p) => !parentType || p.entity_type === parentType);
	const label = (p: (typeof parents)[number]) => `${typeOf(p.entity_type)?.name ?? p.entity_type}: ${p.name}`;
	parents.sort((a, b) => Number(b.is_primary) - Number(a.is_primary));
	if (parents.length === 0) return <span className="text-muted-foreground text-sm">—</span>;
	const shown = parents.slice(0, MAX_PARENT_BADGES);
	return (
		<div className="flex flex-wrap items-center gap-1">
			{shown.map((p) => (
				<Badge key={`${p.entity_type}:${p.id}`} variant="secondary" className="max-w-40 gap-1 truncate font-normal" title={label(p)}>
					<EntityTypeIcon icon={typeOf(p.entity_type)?.icon} slug={p.entity_type} className="h-3 w-3 shrink-0" />
					<span className="truncate">{p.name}</span>
				</Badge>
			))}
			{parents.length > shown.length && (
				<Badge variant="outline" title={parents.slice(MAX_PARENT_BADGES).map(label).join(", ")}>
					+{parents.length - shown.length}
				</Badge>
			)}
		</div>
	);
}

/** The budget closest to its limit, with how many others the record holds. Pass the calendar flag of whatever owns the budgets. */
export function BudgetSummary({ budgets, calendarAligned }: { budgets: Budget[]; calendarAligned?: boolean }) {
	const { t } = useTranslation("governance");
	const { t: tCommon } = useTranslation("common");
	if (budgets.length === 0) return <span className="text-muted-foreground text-sm">—</span>;
	const pct = (b: Budget) => (b.max_limit > 0 ? (b.current_usage / b.max_limit) * 100 : 0);
	const tightest = [...budgets].sort((a, b) => pct(b) - pct(a))[0];
	const used = Math.min(pct(tightest), 100);
	return (
		<div className="space-y-1">
			<div className="flex items-center justify-between gap-2 text-xs">
				<span>
					{formatCurrency(tightest.current_usage)} / {formatCurrency(tightest.max_limit)}
				</span>
				<span className="text-muted-foreground">{formatResetDuration(tCommon, tightest.reset_duration, calendarAligned)}</span>
			</div>
			<Progress value={used} className="h-1.5" />
			{budgets.length > 1 && <p className="text-muted-foreground text-xs">{t("entities.moreBudgets", { count: budgets.length - 1 })}</p>}
		</div>
	);
}