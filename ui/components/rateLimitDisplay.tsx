import BudgetScopeBadge from "@/components/ui/budgetScopeBadge";
import { Progress } from "@/components/ui/progress";
import { Tooltip, TooltipContent, TooltipTrigger } from "@/components/ui/tooltip";
import { resetDurationLabels, supportsCalendarAlignment } from "@/lib/constants/governance";
import type { LimitScope } from "@/lib/types/governance";
import { cn } from "@/lib/utils";
import { formatCompactNumber } from "@/lib/utils/numbers";
import type { TFunction } from "i18next";
import { useTranslation } from "react-i18next";
import { getLocale } from "@/lib/i18n";

interface RateLimitShape {
	token_max_limit?: number | null;
	token_reset_duration?: string | null;
	token_current_usage?: number | null;
	request_max_limit?: number | null;
	request_reset_duration?: string | null;
	request_current_usage?: number | null;
}

interface RequestLimitShape {
	id?: string;
	request_max_limit?: number | null;
	request_reset_duration?: string | null;
	request_current_usage?: number | null;
	scope?: LimitScope;
}

interface RateLimitDisplayProps {
	rateLimits: RateLimitShape | null | undefined;
	/** The holder's request limits, listed after any request limit rateLimits still carries. */
	requestLimits?: RequestLimitShape[] | null;
	/** Mark each request limit with the traffic it counts; only for holders whose rules carry a scope. */
	showScope?: boolean;
	/** Compact mode for narrow cells — still renders bars, just tighter */
	compact?: boolean;
	/** Render limit + reset period only (no usage bar). Use for template entities like access profiles. */
	limitOnly?: boolean;
	/** When true, alignable durations (day/week/month/year) get a "(calendar)" suffix to
	 * mirror the budget cell. Sourced from the owning VK's calendar_aligned flag. */
	calendarAligned?: boolean;
	/** Names what the limit is on, drawn inline after the cap the way BudgetDisplay draws a line's label. */
	scopeLabel?: string;
}

const formatResetDuration = (t: TFunction<"common">, duration?: string | null, calendarAligned?: boolean) => {
	if (!duration) return "";
	const label = resetDurationLabels[duration] || duration;
	return calendarAligned && supportsCalendarAlignment(duration) ? t("calendarAlignedLabel", { label }) : label;
};

function LimitText({
	kind,
	max,
	resetDuration,
	calendarAligned,
	scopeLabel,
	scope,
}: {
	kind: "tokens" | "requests";
	max: number;
	resetDuration?: string | null;
	calendarAligned?: boolean;
	scopeLabel?: string;
	scope?: LimitScope;
}) {
	const { t } = useTranslation("common");
	return (
		<div className="flex items-center justify-between gap-4 text-xs">
			<span className="font-mono">
				{formatCompactNumber(max)} {kind === "requests" ? t("rateLimit.req") : t("rateLimit.tokens")}
				{scopeLabel ? <span className="text-muted-foreground ml-1 font-sans">{scopeLabel}</span> : null}
				{scope ? <BudgetScopeBadge scope={scope} className="ml-1.5" /> : null}
			</span>
			<span className="text-muted-foreground">{formatResetDuration(t, resetDuration, calendarAligned)}</span>
		</div>
	);
}

function Bar({
	kind,
	current,
	max,
	resetDuration,
	compact,
	calendarAligned,
	scopeLabel,
	scope,
}: {
	kind: "tokens" | "requests";
	current: number;
	max: number;
	resetDuration?: string | null;
	compact?: boolean;
	calendarAligned?: boolean;
	scopeLabel?: string;
	scope?: LimitScope;
}) {
	const { t } = useTranslation("common");
	const pct = max > 0 ? Math.min((current / max) * 100, 100) : 0;
	const isExhausted = max > 0 && current >= max;
	const barClass = isExhausted ? "[&>div]:bg-red-500/70" : pct > 80 ? "[&>div]:bg-amber-500/70" : "[&>div]:bg-emerald-500/70";

	return (
		<Tooltip>
			<TooltipTrigger asChild>
				<div className={cn("space-y-1.5", compact && "space-y-1")}>
					<div className="flex items-center justify-between gap-4 text-xs">
						<span className="font-medium">
							{formatCompactNumber(max)} {kind === "requests" ? t("rateLimit.req") : t("rateLimit.tokens")}
							{scopeLabel ? <span className="text-muted-foreground ml-1 font-normal">{scopeLabel}</span> : null}
							{scope ? <BudgetScopeBadge scope={scope} className="ml-1.5" /> : null}
						</span>
						<span className="text-muted-foreground">{formatResetDuration(t, resetDuration, calendarAligned)}</span>
					</div>
					<Progress
						aria-label={kind === "requests" ? t("rateLimit.requestUsageAria") : t("rateLimit.tokensUsageAria")}
						value={pct}
						className={cn("bg-muted/70 dark:bg-muted/30 h-1.5", barClass)}
					/>
				</div>
			</TooltipTrigger>
			<TooltipContent className="pointer-events-none">
				<p className="font-medium">
					{current.toLocaleString(getLocale())} / {max.toLocaleString(getLocale())}{" "}
					{kind === "requests" ? t("rateLimit.req") : t("rateLimit.tokens")}
				</p>
				{resetDuration ? (
					<p className="text-muted-foreground text-xs">
						{t("resetsWhen", { when: formatResetDuration(t, resetDuration, calendarAligned) })}
					</p>
				) : null}
			</TooltipContent>
		</Tooltip>
	);
}

export function RateLimitDisplay({
	rateLimits,
	requestLimits,
	showScope = false,
	compact,
	limitOnly,
	calendarAligned,
	scopeLabel,
}: RateLimitDisplayProps) {
	const hasTokens = rateLimits?.token_max_limit != null && rateLimits.token_max_limit > 0;
	const listed: RequestLimitShape[] = [...(rateLimits?.request_max_limit != null ? [rateLimits] : []), ...(requestLimits ?? [])].filter(
		(rule) => rule.request_max_limit != null && rule.request_max_limit > 0,
	);

	if (!hasTokens && listed.length === 0) {
		return <span className="text-muted-foreground text-sm">-</span>;
	}

	return (
		<div className={cn("space-y-2.5 min-w-[160px]", compact && "space-y-2", limitOnly && "space-y-1")}>
			{hasTokens ? (
				limitOnly ? (
					<LimitText
						kind="tokens"
						max={rateLimits!.token_max_limit!}
						resetDuration={rateLimits!.token_reset_duration}
						calendarAligned={calendarAligned}
						scopeLabel={scopeLabel}
					/>
				) : (
					<Bar
						kind="tokens"
						current={rateLimits!.token_current_usage ?? 0}
						max={rateLimits!.token_max_limit!}
						resetDuration={rateLimits!.token_reset_duration}
						compact={compact}
						calendarAligned={calendarAligned}
						scopeLabel={scopeLabel}
					/>
				)
			) : null}
			{listed.map((rule, index) =>
				limitOnly ? (
					<LimitText
						key={rule.id ?? index}
						kind="requests"
						max={rule.request_max_limit!}
						resetDuration={rule.request_reset_duration}
						calendarAligned={calendarAligned}
						scopeLabel={scopeLabel}
						scope={showScope ? (rule.scope ?? "shared") : undefined}
					/>
				) : (
					<Bar
						key={rule.id ?? index}
						kind="requests"
						current={rule.request_current_usage ?? 0}
						max={rule.request_max_limit!}
						resetDuration={rule.request_reset_duration}
						compact={compact}
						calendarAligned={calendarAligned}
						scopeLabel={scopeLabel}
						scope={showScope ? (rule.scope ?? "shared") : undefined}
					/>
				),
			)}
		</div>
	);
}