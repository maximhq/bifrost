import {
	SortableHeader,
	type SortChange,
	UsageSortHeader,
	useBudgetSortModes,
	useRateLimitSortModes,
} from "@/components/table/sortHeaders";
import { useTranslation } from "react-i18next";

/** Columns that sort by one value: the API's sort_by name and the test id suffix. */
const PLAIN_COLUMNS = {
	name: { sortBy: "name", testId: "name" },
	members: { sortBy: "member_count", testId: "members" },
	virtualKeys: { sortBy: "virtual_key_count", testId: "virtual-keys" },
	created: { sortBy: "created_at", testId: "created" },
} as const;

export type EntitySortColumn = keyof typeof PLAIN_COLUMNS | "budget" | "rateLimits";

/** One sort header of a record list, the same in the full table and in the list beside the org chart. */
export function EntitySortHeader({
	column,
	prefix,
	sortBy,
	order,
	onSortChange,
	className,
}: {
	column: EntitySortColumn;
	/** The entity type's test id prefix. */
	prefix: string;
	sortBy?: string;
	order?: string;
	onSortChange: SortChange;
	className?: string;
}) {
	const { t } = useTranslation("governance");
	const budgetModes = useBudgetSortModes();
	const rateLimitModes = useRateLimitSortModes();
	const shared = { label: t(`entities.columns.${column}`), sortBy, order, onSortChange, className };
	if (column === "budget") return <UsageSortHeader testId={`${prefix}-sort-budget`} modes={budgetModes} {...shared} />;
	if (column === "rateLimits") return <UsageSortHeader testId={`${prefix}-sort-rate-limit`} modes={rateLimitModes} {...shared} />;
	const plain = PLAIN_COLUMNS[column];
	return <SortableHeader column={plain.sortBy} testId={`${prefix}-sort-${plain.testId}`} {...shared} />;
}