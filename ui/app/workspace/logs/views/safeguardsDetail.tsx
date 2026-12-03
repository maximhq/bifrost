import { useTranslation } from "react-i18next";
import { Badge } from "@/components/ui/badge";
import { Tooltip, TooltipContent, TooltipTrigger } from "@/components/ui/tooltip";
import type { LogEntry, LogSafeguards, SafeguardVerdict } from "@/lib/types/logs";
import { cn } from "@/lib/utils";
import { safeguardStageLabel } from "./columns";
import LogEntryDetailsView from "./logEntryDetailsView";

const verdictKeys = {
	flagged: "logs.tree.flagged",
	not_flagged: "logs.tree.approved",
	unavailable: "logs.tree.verdictUnavailable",
} as const;

const verdictColors: Record<SafeguardVerdict, string> = {
	flagged: "bg-red-100 text-red-700 dark:bg-red-900 dark:text-red-300",
	not_flagged: "bg-green-100 text-green-700 dark:bg-green-900 dark:text-green-300",
	unavailable: "bg-amber-100 text-amber-700 dark:bg-amber-900 dark:text-amber-300",
};

// Flagged first, then unavailable, then approved.
const verdictOrder: Record<SafeguardVerdict, number> = { flagged: 0, unavailable: 1, not_flagged: 2 };

function knownVerdict(value: SafeguardVerdict): SafeguardVerdict {
	return value in verdictKeys ? value : "unavailable";
}

function Verdict({ value, testId }: { value: SafeguardVerdict; testId?: string }) {
	const { t } = useTranslation("observability");
	const verdict = knownVerdict(value);
	return (
		<Badge variant="secondary" className={cn(verdictColors[verdict])} data-testid={testId}>
			{t(verdictKeys[verdict])}
		</Badge>
	);
}

/** Maps each tool call ID in the response to its tool name, from Responses or Chat output. */
export function safeguardToolNames(log: LogEntry): Record<string, string> {
	const names: Record<string, string> = {};
	for (const item of log.responses_output ?? []) {
		if (item.type === "function_call" && item.call_id && item.name) names[item.call_id] = item.name;
	}
	for (const call of log.output_message?.tool_calls ?? []) {
		if (call.id && call.function?.name) names[call.id] = call.function.name;
	}
	return names;
}

function sortedTools(safeguards: LogSafeguards): [string, SafeguardVerdict][] {
	return Object.entries(safeguards.tool_uses ?? {}).sort(([, a], [, b]) => verdictOrder[knownVerdict(a)] - verdictOrder[knownVerdict(b)]);
}

function ToolLine({ id, name, verdict }: { id: string; name?: string; verdict: SafeguardVerdict }) {
	return (
		<li className="flex items-center gap-2">
			{name && <span className="font-medium">{name}</span>}
			<span className="text-muted-foreground font-mono text-xs break-all">{id}</span>
			<Verdict value={verdict} />
		</li>
	);
}

/** Header badge: Flagged when any tool call was flagged, with each call's result in the tooltip. */
export function SafeguardsBadge({ log }: { log: LogEntry }) {
	const { t } = useTranslation("observability");
	const safeguards = log.safeguards;
	if (!safeguards?.outcome) return null;
	const verdict = knownVerdict(safeguards.outcome);
	const tools = sortedTools(safeguards);
	const names = safeguardToolNames(log);
	const badge = (
		<Badge
			variant="outline"
			className={cn("rounded-sm px-2 py-0.5 font-medium", verdictColors[verdict])}
			data-testid="logdetails-header-safeguards"
		>
			{t("logs.detail.safeguardsBadge", { verdict: t(verdictKeys[verdict]) })}
		</Badge>
	);
	if (tools.length === 0) return badge;
	return (
		<Tooltip>
			<TooltipTrigger asChild>{badge}</TooltipTrigger>
			<TooltipContent sideOffset={6} className="max-w-md">
				<ul className="flex flex-col gap-1">
					{tools.map(([id, v]) => (
						<ToolLine key={id} id={id} name={names[id]} verdict={v} />
					))}
				</ul>
			</TooltipContent>
		</Tooltip>
	);
}

/** Body of the Safeguards section: the verdict and per-tool results, or a classifier row's stage. */
export function SafeguardsDetail({ safeguards, toolNames = {} }: { safeguards: LogSafeguards; toolNames?: Record<string, string> }) {
	const { t } = useTranslation("observability");
	if (!safeguards.outcome && !safeguards.stage) return null;
	const tools = sortedTools(safeguards);
	return (
		<div className="grid w-full grid-cols-1 items-start gap-4 md:grid-cols-3">
			{safeguards.stage ? (
				<LogEntryDetailsView
					className="w-full"
					label={t("logs.detail.safeguardStage")}
					tooltip={safeguards.stage === 1 ? t("logs.tree.classificationStageHelp") : t("logs.tree.toolsReviewStageHelp")}
					value={<span data-testid="logdetails-safeguards-stage">{safeguardStageLabel(safeguards, t)}</span>}
				/>
			) : null}
			{safeguards.outcome && (
				<LogEntryDetailsView
					className="w-full"
					label={t("logs.detail.safeguardVerdict")}
					value={<Verdict value={safeguards.outcome} testId="logdetails-safeguards-outcome" />}
				/>
			)}
			{tools.length > 0 && (
				<LogEntryDetailsView
					className="w-full md:col-span-3"
					label={t("logs.detail.safeguardToolCalls")}
					value={
						<ul className="flex flex-col gap-1" data-testid="logdetails-safeguards-tool-uses">
							{tools.map(([id, verdict]) => (
								<ToolLine key={id} id={id} name={toolNames[id]} verdict={verdict} />
							))}
						</ul>
					}
				/>
			)}
		</div>
	);
}