import { Button } from "@/components/ui/button";
import {
	DropdownMenu,
	DropdownMenuContent,
	DropdownMenuItem,
	DropdownMenuLabel,
	DropdownMenuRadioGroup,
	DropdownMenuRadioItem,
	DropdownMenuSeparator,
	DropdownMenuTrigger,
} from "@/components/ui/dropdownMenu";
import { cn } from "@/lib/utils";
import { ArrowDown, ArrowUp, ArrowUpDown } from "lucide-react";
import { useRef } from "react";
import { useTranslation } from "react-i18next";

/** Changes a list's sort; an empty column clears it. */
export type SortChange = (sortBy: string, order: string) => void;

/** One way a column sorts: its sort_by value, the tag shown on the header and the two menu labels. */
export interface UsageSortMode {
	column: string;
	tag: string;
	desc: string;
	asc: string;
}

/** The Budget column's modes: share of budget used, amount spent, and the budget limit. */
export function useBudgetSortModes(): UsageSortMode[] {
	const { t } = useTranslation("common");
	return [
		{ column: "budget_used", tag: t("listSort.usedTag"), desc: t("listSort.usedDesc"), asc: t("listSort.usedAsc") },
		{ column: "budget_spent", tag: t("listSort.spentTag"), desc: t("listSort.spentDesc"), asc: t("listSort.spentAsc") },
		{ column: "budget_limit", tag: t("listSort.limitTag"), desc: t("listSort.limitDesc"), asc: t("listSort.limitAsc") },
	];
}

/** The Rate Limits column's modes: share of the fuller window, tokens and requests used, and the token and request limits. */
export function useRateLimitSortModes(): UsageSortMode[] {
	const { t } = useTranslation("common");
	return [
		{ column: "rate_limit_used", tag: t("listSort.usedTag"), desc: t("listSort.usedDesc"), asc: t("listSort.usedAsc") },
		{ column: "rate_limit_tokens", tag: t("listSort.tokensTag"), desc: t("listSort.tokensDesc"), asc: t("listSort.tokensAsc") },
		{ column: "rate_limit_requests", tag: t("listSort.requestsTag"), desc: t("listSort.requestsDesc"), asc: t("listSort.requestsAsc") },
		{
			column: "rate_limit_token_limit",
			tag: t("listSort.tokenLimitTag"),
			desc: t("listSort.tokenLimitDesc"),
			asc: t("listSort.tokenLimitAsc"),
		},
		{
			column: "rate_limit_request_limit",
			tag: t("listSort.requestLimitTag"),
			desc: t("listSort.requestLimitDesc"),
			asc: t("listSort.requestLimitAsc"),
		},
	];
}

/** Header that sorts by one column: ascending, then descending, then off. */
export function SortableHeader({
	label,
	column,
	sortBy,
	order,
	onSortChange,
	testId,
	className,
}: {
	label: string;
	column: string;
	sortBy?: string;
	order?: string;
	onSortChange: SortChange;
	testId?: string;
	className?: string;
}) {
	const active = sortBy === column;
	const Icon = active ? (order === "desc" ? ArrowDown : ArrowUp) : ArrowUpDown;
	const toggle = () => {
		if (!active) onSortChange(column, "asc");
		else if (order !== "desc") onSortChange(column, "desc");
		else onSortChange("", "");
	};
	return (
		<Button variant="ghost" onClick={toggle} data-testid={testId} className={cn("!px-0", className)}>
			{label}
			<Icon className={cn("h-4 w-4", active && "text-foreground")} />
		</Button>
	);
}

/** Header for a column that sorts several ways: opens a menu of modes and directions. */
export function UsageSortHeader({
	label,
	testId,
	modes,
	sortBy,
	order,
	onSortChange,
	className,
}: {
	label: string;
	testId: string;
	modes: UsageSortMode[];
	sortBy?: string;
	order?: string;
	onSortChange: SortChange;
	className?: string;
}) {
	const { t } = useTranslation("common");
	const active = modes.find((mode) => mode.column === sortBy);
	const Icon = active ? (order === "desc" ? ArrowDown : ArrowUp) : ArrowUpDown;
	// A menu opened and closed by mouse hands focus back to the header without a focus ring; once a key is
	// pressed, on the header or inside the menu, the ring stays so keyboard users can see where they are.
	const openedByPointer = useRef(false);
	const triggerRef = useRef<HTMLButtonElement>(null);
	return (
		<DropdownMenu>
			<DropdownMenuTrigger asChild>
				<Button
					ref={triggerRef}
					variant="ghost"
					data-testid={testId}
					className={cn("!px-0", className)}
					onPointerDown={() => (openedByPointer.current = true)}
					onKeyDown={() => (openedByPointer.current = false)}
				>
					{label}
					{active && <span className="text-muted-foreground text-xs font-normal">{active.tag}</span>}
					<Icon className={cn("h-4 w-4", active && "text-foreground")} />
				</Button>
			</DropdownMenuTrigger>
			<DropdownMenuContent
				align="start"
				onKeyDown={() => (openedByPointer.current = false)}
				onCloseAutoFocus={(e) => {
					if (!openedByPointer.current) return;
					e.preventDefault();
					triggerRef.current?.focus({ focusVisible: false } as FocusOptions);
				}}
			>
				<DropdownMenuLabel className="text-muted-foreground text-xs font-normal">{t("listSort.sortBy")}</DropdownMenuLabel>
				<DropdownMenuRadioGroup
					value={active ? `${active.column}:${order || "asc"}` : ""}
					onValueChange={(value) => {
						const [column, direction] = value.split(":");
						onSortChange(column, direction);
					}}
				>
					{modes.flatMap((mode) =>
						(["desc", "asc"] as const).map((direction) => (
							<DropdownMenuRadioItem
								key={`${mode.column}:${direction}`}
								value={`${mode.column}:${direction}`}
								data-testid={`${testId}-${mode.column}-${direction}`}
							>
								{mode[direction]}
							</DropdownMenuRadioItem>
						)),
					)}
				</DropdownMenuRadioGroup>
				{active && (
					<>
						<DropdownMenuSeparator />
						<DropdownMenuItem onSelect={() => onSortChange("", "")} data-testid={`${testId}-clear`}>
							{t("listSort.clear")}
						</DropdownMenuItem>
					</>
				)}
			</DropdownMenuContent>
		</DropdownMenu>
	);
}

const USAGE_SORTS = new Set([
	"budget_used",
	"budget_spent",
	"budget_limit",
	"rate_limit_used",
	"rate_limit_tokens",
	"rate_limit_requests",
	"rate_limit_token_limit",
	"rate_limit_request_limit",
]);

/** Whether sortBy is one of the usage sorts the Budget and Rate Limits menus set. */
export function isUsageSort(sortBy: string | undefined): boolean {
	return !!sortBy && USAGE_SORTS.has(sortBy);
}