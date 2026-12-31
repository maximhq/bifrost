import { useTranslation } from "react-i18next";
import { Badge } from "@/components/ui/badge";
import { Tooltip, TooltipContent, TooltipTrigger } from "@/components/ui/tooltip";
import type { LogEntry, LogSafeguards, SafeguardScores, SafeguardVerdict } from "@/lib/types/logs";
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

function ToolLine({ id, name, verdict, scores }: { id: string; name?: string; verdict: SafeguardVerdict; scores?: SafeguardScores }) {
	const { t } = useTranslation("observability");
	return (
		<li className="flex flex-wrap items-center gap-2">
			{name && <span className="font-medium">{name}</span>}
			<span className="text-muted-foreground font-mono text-xs break-all">{id}</span>
			<Verdict value={verdict} />
			{scores?.classifier !== undefined && (
				<span className="text-muted-foreground text-xs" data-testid={`logdetails-safeguards-classifier-score-${id}`}>
					{t("logs.detail.safeguardClassifierScore", { score: scores.classifier })}
				</span>
			)}
			{scores?.reviewer !== undefined && (
				<span className="text-muted-foreground text-xs" data-testid={`logdetails-safeguards-reviewer-score-${id}`}>
					{t("logs.detail.safeguardReviewerScore", { score: scores.reviewer })}
				</span>
			)}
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
						<ToolLine key={id} id={id} name={names[id]} verdict={v} scores={log.safeguards?.scores?.[id]} />
					))}
				</ul>
			</TooltipContent>
		</Tooltip>
	);
}

/** Whether a row has anything for the Safeguards section to show. */
export function hasSafeguardsDetail(safeguards: LogSafeguards): boolean {
	return Boolean(safeguards.outcome || safeguards.stage || safeguards.safeguards_sent || safeguards.safeguard_results_received);
}

/**
 * Body of the Safeguards section: whether safeguards reached the provider and results came back,
 * the verdict and per-tool results, or a classifier row's stage.
 */
export function SafeguardsDetail({ safeguards, toolNames = {} }: { safeguards: LogSafeguards; toolNames?: Record<string, string> }) {
	const { t } = useTranslation("observability");
	if (!hasSafeguardsDetail(safeguards)) return null;
	// Rows logged before these flags existed carry neither, so neither row is shown rather than a wrong "No".
	const presence = safeguards.safeguards_sent || safeguards.safeguard_results_received;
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
			{presence && (
				<>
					<LogEntryDetailsView
						className="w-full"
						label={t("logs.detail.safeguardsSent")}
						tooltip={t("logs.detail.safeguardsSentHelp")}
						value={
							<span data-testid="logdetails-safeguards-sent">
								{safeguards.safeguards_sent ? t("yes", { ns: "common" }) : t("no", { ns: "common" })}
							</span>
						}
					/>
					<LogEntryDetailsView
						className="w-full"
						label={t("logs.detail.safeguardResultsReceived")}
						tooltip={t("logs.detail.safeguardResultsReceivedHelp")}
						value={
							<span data-testid="logdetails-safeguards-results-received">
								{safeguards.safeguard_results_received ? t("yes", { ns: "common" }) : t("no", { ns: "common" })}
							</span>
						}
					/>
				</>
			)}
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
								<ToolLine key={id} id={id} name={toolNames[id]} verdict={verdict} scores={safeguards.scores?.[id]} />
							))}
						</ul>
					}
				/>
			)}
		</div>
	);
}