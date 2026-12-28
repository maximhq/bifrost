import { Tooltip, TooltipContent, TooltipProvider, TooltipTrigger } from "@/components/ui/tooltip";
import { NEAR_LIMIT_PERCENT } from "@/lib/constants/governance";
import type { LimitHolderCounts, LimitHolders } from "@/lib/types/governance";
import { useTranslation } from "react-i18next";

/** Splits the holders of a limit into people and everybody else (teams, business units, customers), added up. */
export function splitHolders(holders: LimitHolders): { people: LimitHolderCounts; groups: LimitHolderCounts } {
	const none = (): LimitHolderCounts => ({ total: 0, near_limit: 0, used_up: 0 });
	const out = { people: none(), groups: none() };
	for (const [kind, counts] of Object.entries(holders.counts)) {
		const sum = kind === "user" ? out.people : out.groups;
		sum.total += counts.total;
		sum.near_limit += counts.near_limit;
		sum.used_up += counts.used_up;
	}
	return out;
}

/** How many people, and how many teams, units and customers, hold a limit, are near it and have used it up. */
export function LimitHoldersSummary({ holders, testId }: { holders: LimitHolders; testId: string }) {
	const { t } = useTranslation("models");
	const { people, groups } = splitHolders(holders);

	const line = (key: "holderPeople" | "holderGroups", counts: LimitHolderCounts) => (
		<div className="flex flex-wrap items-center gap-x-2 text-xs">
			<span className="text-muted-foreground">{t(`modelLimits.${key}`, { count: counts.total })}</span>
			{counts.near_limit > 0 && (
				<span className="text-amber-600 dark:text-amber-400">{t("modelLimits.holdersNear", { count: counts.near_limit })}</span>
			)}
			{counts.used_up > 0 && (
				<span className="text-red-600 dark:text-red-400">{t("modelLimits.holdersUsedUp", { count: counts.used_up })}</span>
			)}
		</div>
	);

	return (
		<TooltipProvider>
			<Tooltip>
				<TooltipTrigger asChild>
					<div
						tabIndex={0}
						className="focus-visible:ring-ring/50 space-y-0.5 rounded-sm outline-none focus-visible:ring-1"
						data-testid={testId}
					>
						{line("holderPeople", people)}
						{groups.total > 0 && line("holderGroups", groups)}
					</div>
				</TooltipTrigger>
				<TooltipContent className="max-w-[320px]">
					<p>{t("modelLimits.holdersHint", { percent: NEAR_LIMIT_PERCENT })}</p>
					{holders.partial && <p className="mt-1">{t("modelLimits.holdersPartial")}</p>}
				</TooltipContent>
			</Tooltip>
		</TooltipProvider>
	);
}