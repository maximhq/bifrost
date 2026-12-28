import { formatCost, formatLatency } from "@/app/workspace/dashboard/utils/chartUtils";
import { Accordion, AccordionContent, AccordionItem, AccordionTrigger } from "@/components/ui/accordion";
import {
	AlertDialog,
	AlertDialogAction,
	AlertDialogCancel,
	AlertDialogContent,
	AlertDialogDescription,
	AlertDialogFooter,
	AlertDialogHeader,
	AlertDialogTitle,
	AlertDialogTrigger,
} from "@/components/ui/alertDialog";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { CodeEditor } from "@/components/ui/codeEditor";
import {
	DropdownMenu,
	DropdownMenuCheckboxItem,
	DropdownMenuContent,
	DropdownMenuItem,
	DropdownMenuSeparator,
	DropdownMenuTrigger,
} from "@/components/ui/dropdownMenu";
import { DottedSeparator } from "@/components/ui/separator";
import { Skeleton } from "@/components/ui/skeleton";
import { Switch } from "@/components/ui/switch";
import { Tabs, TabsContent, TabsList, TabsTrigger } from "@/components/ui/tabs";
import { Tooltip, TooltipContent, TooltipTrigger } from "@/components/ui/tooltip";
import { OverheadBreakdown } from "@/components/logs/overheadBreakdown";
import { TruncatedLabel } from "@/components/ui/truncatedLabel";
import { useCopyToClipboard } from "@/hooks/useCopyToClipboard";
import { useCustomAppIcons } from "@/hooks/useCustomAppIcons";
import { MESSAGE_ROLES, useMessageRoleFilterPreference } from "@/lib/hooks/useMessageRoleFilterPreference";
import type { ParseKeys } from "i18next";
import { useTranslation } from "react-i18next";
import i18n, { getLocale } from "@/lib/i18n";
import { ProviderIconType, RenderProviderIcon, RoutingEngineUsedIcons } from "@/lib/constants/icons";
import {
	ComplexityTierColors,
	getProviderLabel,
	logAppDisplayName,
	mapAppToClientApp,
	mapUserAgentToApp,
	RequestTypeColors,
	getRequestTypeLabel,
	RoutingEngineUsedColors,
	getRoutingEngineLabel,
	Status,
} from "@/lib/constants/logs";
import { getLogRoutingPanel } from "@/lib/registries/logs";
import { useGetLogsQuery, useGetProvidersQuery } from "@/lib/store";
import { COMPLEXITY_MECHANISM_LABELS } from "@/lib/types/complexityRouter";
import {
	BatchRequestCounts,
	ContentBlock,
	InputCostDetails,
	LLMUsage,
	LogEntry,
	OutputCostDetails,
	ResponsesMessage,
} from "@/lib/types/logs";
import { cn } from "@/lib/utils";
import { LOG_LEVEL_BADGE_CLASSES, meetsMinLogLevel, type LogLevel } from "@/lib/utils/logLevel";
import { downloadAsJson } from "@/lib/utils/browser-download";
import {
	GUARDRAIL_MATCH_ACTION_BADGE,
	GUARDRAIL_MATCH_ACTION_LABEL,
	guardrailMatchAction,
	guardrailMatchActionHint,
} from "@/lib/utils/guardrailMatchAction";
import { formatCompactNumber } from "@/lib/utils/numbers";
import { applyRedactionMapping, applyRedactionMappingToValue, hasRedactionMappingEntries } from "@/lib/utils/redaction";
import { isJson } from "@/lib/utils/validation";
import { RbacOperation, RbacResource, useRbac } from "@enterprise/lib";
import "@enterprise/lib/registrations/logs";
import { Link } from "@tanstack/react-router";
import { addMilliseconds, format } from "date-fns";
import { AlertCircle, ChevronDown, Clipboard, Copy, Download, Loader2, MoreVertical, Trash2, Wrench, X } from "lucide-react";
import { useEffect, useMemo, useState, type ReactNode } from "react";
import { parseAsBoolean, parseAsString, useQueryState } from "nuqs";
import { toast } from "sonner";
import BlockHeader from "../views/blockHeader";
import { LogErrorCard } from "../views/logErrorCard";
import { CopyInlineButton, HeroStat, StatusPill, statusCodeBadgeClass } from "../views/logHeroStat";
import { FallbackChainBanner, FallbackChainTimeline, useFallbackChain } from "../views/fallbackChain";
import CollapsibleBox from "../views/collapsibleBox";
import ImageView from "../views/imageView";
import LogChatMessageView, { LogChatFileBlockView } from "../views/logChatMessageView";
import LogEntryDetailsView from "../views/logEntryDetailsView";
import { hasSafeguardsDetail, SafeguardsBadge, SafeguardsDetail, safeguardToolNames } from "../views/safeguardsDetail";
import LogLevelTabs from "../views/logLevelTabs";
import OCRView from "../views/ocrView";
import PassthroughBodyBox from "../views/passthroughBodyBox";
import PassthroughTag from "../views/passthroughTag";
import PluginLogsView from "../views/pluginLogsView";
import SpeechView from "../views/speechView";
import TranscriptionView from "../views/transcriptionView";
import VideoView from "../views/videoView";
import {
	decisionQuestions,
	extractProviderErrorMessage,
	findLastPendingClientCallIndex,
	formatGuardrailUsageUnits,
	getExternalGuardrailCost,
	isExternalGuardrailCall,
	nextSessionLookupStart,
	isShownMetadataKey,
	parseRoutingDecisionLine,
	pickNextSessionLog,
	resolveRawJsonNoticeState,
	isParsedPassthroughLog,
	isPassthroughLog,
	passthroughLogParams,
	showsPassthroughTag,
} from "./logDetailView.utils";
import LiveSessionView from "../views/liveSessionView";
import {
	CollapsibleCode,
	EncryptedReveal,
	MessageRow,
	ResponsesItemRow,
	ToolNameLabel,
	extractReasoningParts,
	extractResponsesText,
	flattenDeclaredTools,
	getResponsesRole,
	messageDotClass,
	messageRoleLabel,
	messageToneClass,
	type MessageRole,
} from "../views/responsesItemRow";
import { dateFnsLocale } from "@/lib/i18n/dateLocale";

// Full-precision cost for the detail view; per-request costs are often < $0.01,
// where formatCost's 2-4 dp rounding would hide the value.
const formatCostPrecise = (value?: number): string => `$${parseFloat((value ?? 0).toFixed(6))}`;

const formatRealtimeTransport = (value: unknown): string => {
	const transport = String(value ?? "").trim();
	switch (transport.toLowerCase()) {
		case "websocket":
			return "WebSocket";
		case "webrtc":
			return "WebRTC";
		default:
			return transport || i18n.t("logs.detail.unknown", { ns: "observability" });
	}
};

const getRealtimeTransportBadgeClass = (value: unknown): string => {
	switch (String(value ?? "").toLowerCase()) {
		case "websocket":
			return "border-indigo-300 bg-indigo-50 text-indigo-700 dark:border-indigo-600 dark:bg-indigo-950 dark:text-indigo-300";
		case "webrtc":
			return "border-purple-300 bg-purple-50 text-purple-700 dark:border-purple-600 dark:bg-purple-950 dark:text-purple-300";
		default:
			return "border-slate-300 bg-slate-50 text-slate-700 dark:border-slate-600 dark:bg-slate-950 dark:text-slate-300";
	}
};

const formatRealtimeSource = (value: unknown): string => {
	const source = String(value ?? "").trim();
	switch (source.toLowerCase()) {
		case "ei":
			return i18n.t("logs.detail.sourceEventInitiated", { ns: "observability" });
		case "lm":
			return i18n.t("logs.detail.sourceLanguageModel", { ns: "observability" });
		default:
			return source || i18n.t("logs.detail.unknown", { ns: "observability" });
	}
};

const extractChatReasoning = (message: any, mapping?: Record<string, string>): string => {
	if (!message) return "";
	let text = "";
	if (typeof message.reasoning === "string" && message.reasoning.trim()) {
		text = message.reasoning;
	} else if (Array.isArray(message.reasoning_details)) {
		const parts = (message.reasoning_details as any[])
			.map((d) => (typeof d?.text === "string" ? d.text : (d?.summary ?? "")))
			.map((t: string) => (typeof t === "string" ? t.trim() : ""))
			.filter(Boolean);
		if (parts.length > 0) text = parts.join("\n");
	}
	if (mapping && text) {
		for (const [key, value] of Object.entries(mapping)) {
			text = text.replaceAll(`[${key}]`, value);
		}
	}
	return text;
};

const isPlainAssistantResponsesMessage = (m: ResponsesMessage): boolean => {
	if (m.type && m.type !== "message") return false;
	return getResponsesRole(m) === "assistant";
};

const isReasoningResponsesMessage = (m: ResponsesMessage): boolean => m.type === "reasoning";

// Streaming providers can emit a single logical assistant turn (or reasoning
// item) as many small messages. Collapse adjacent ones so the UI shows one
// bubble per turn instead of N "1 line" bubbles.
// Later declarations of the same tool replace earlier ones — a conversation
// history can carry multiple `additional_tools` items, each a point-in-time
// update, so the effective tool set is last-write-wins by name. Unnamed
// declarations are kept as-is.
const dedupeDeclaredTools = (tools: any[]): any[] => {
	const byName = new Map<string, number>();
	const out: any[] = [];
	for (const tool of tools) {
		const name = tool?.name ?? tool?.function?.name;
		if (typeof name === "string" && name) {
			const idx = byName.get(name);
			if (idx !== undefined) {
				out[idx] = tool;
				continue;
			}
			byName.set(name, out.length);
		}
		out.push(tool);
	}
	return out;
};

const coalesceResponsesMessages = (msgs: ResponsesMessage[]): ResponsesMessage[] => {
	const out: ResponsesMessage[] = [];
	for (const m of msgs) {
		const last = out[out.length - 1];
		if (last && isPlainAssistantResponsesMessage(last) && isPlainAssistantResponsesMessage(m)) {
			const merged = extractResponsesText(last) + extractResponsesText(m);
			out[out.length - 1] = {
				...last,
				content: [{ type: "output_text", text: merged } as any],
			};
			continue;
		}
		if (last && isReasoningResponsesMessage(last) && isReasoningResponsesMessage(m)) {
			const aSum = last.summary ?? [];
			const bSum = m.summary ?? [];
			const aEnc = (last as any).encrypted_content ?? "";
			const bEnc = (m as any).encrypted_content ?? "";
			const joinedEnc = `${aEnc}${bEnc}`;
			out[out.length - 1] = {
				...last,
				summary: [...aSum, ...bSum],
				encrypted_content: joinedEnc ? joinedEnc : undefined,
			} as ResponsesMessage;
			continue;
		}
		out.push(m);
	}
	return out.filter((m) => {
		if (!isPlainAssistantResponsesMessage(m)) return true;
		return extractResponsesText(m).length > 0;
	});
};

const extractMessageText = (message: any, mapping?: Record<string, string>): string => {
	if (!message || message.content == null) return "";
	let text: string;
	if (typeof message.content === "string") {
		text = message.content;
	} else if (Array.isArray(message.content)) {
		text = message.content
			.filter((block: any) => block && (block.type === "text" || block.type === "input_text" || block.type === "output_text") && block.text)
			.map((block: any) => block.text)
			.join("\n");
	} else {
		text = "";
	}
	if (mapping && text) {
		for (const [key, value] of Object.entries(mapping)) {
			text = text.replaceAll(`[${key}]`, value);
		}
	}
	return text;
};

const formatJsonSafe = (str: string | undefined): string => {
	try {
		return JSON.stringify(JSON.parse(str || ""), null, 2);
	} catch {
		return str || "";
	}
};

const formatToolChoice = (value: unknown): string => {
	if (typeof value === "string") return value;
	try {
		return JSON.stringify(value);
	} catch {
		return String(value);
	}
};

// batchRequestStates lists the provider's per-state request tallies as discrete
// label/count pairs. Total, Completed, and Failed are universal (every provider
// sets them, and a 0 is a real, useful count — e.g. "no failures yet"), so they
// always render. The remaining states are Anthropic-specific and simply absent
// for other providers, so those are dropped when not reported.
const batchRequestStates = (counts: BatchRequestCounts): [ParseKeys<"observability">, number][] => {
	const optional: [ParseKeys<"observability">, number | undefined][] = [
		["logs.detail.batchStates.succeeded", counts.succeeded],
		["logs.detail.batchStates.expired", counts.expired],
		["logs.detail.batchStates.canceled", counts.canceled],
		["logs.detail.batchStates.pending", counts.pending],
	];
	return [
		["logs.detail.batchStates.completed", counts.completed],
		["logs.detail.batchStates.failed", counts.failed],
		...optional.filter((entry): entry is [ParseKeys<"observability">, number] => Boolean(entry[1])),
	];
};

const formatExactNumber = (value: number) => value.toLocaleString(getLocale());

// Input tokens are normalized to include cache read/write tokens, so break the total down.
const getInputTokensTooltip = (usage?: LLMUsage): string | undefined => {
	const total = usage?.prompt_tokens ?? 0;
	if (!total || !usage?.prompt_tokens_details) return undefined;
	const cachedRead = usage?.prompt_tokens_details.cached_read_tokens ?? 0;
	const cachedWrite = usage?.prompt_tokens_details.cached_write_tokens ?? 0;
	const lines = [i18n.t("logs.detail.inputTokensIncludeCached", { ns: "observability" })];
	if (cachedRead >= 0 || cachedWrite >= 0) {
		lines.push(i18n.t("logs.detail.uncachedInput", { ns: "observability", value: formatExactNumber(total - cachedRead - cachedWrite) }));
	}
	if (cachedRead >= 0) {
		lines.push(i18n.t("logs.detail.cacheRead", { ns: "observability", value: formatExactNumber(cachedRead) }));
	}
	if (cachedWrite >= 0) {
		lines.push(i18n.t("logs.detail.cacheWrite", { ns: "observability", value: formatExactNumber(cachedWrite) }));
	}
	lines.push(i18n.t("logs.detail.inputTokensTotal", { ns: "observability", value: formatExactNumber(total) }));
	return lines.join("\n");
};

const INPUT_COST_LABELS: [keyof InputCostDetails, ParseKeys<"observability">][] = [
	["text_cost", "logs.detail.costDetails.text"],
	["audio_cost", "logs.detail.costDetails.audio"],
	["image_cost", "logs.detail.costDetails.image"],
	["cached_read_cost", "logs.detail.costDetails.cacheRead"],
	["cached_write_cost", "logs.detail.costDetails.cacheWrite"],
	["request_cost", "logs.detail.costDetails.perRequestFee"],
];

const OUTPUT_COST_LABELS: [keyof OutputCostDetails, ParseKeys<"observability">][] = [
	["text_cost", "logs.detail.costDetails.text"],
	["audio_cost", "logs.detail.costDetails.audio"],
	["image_cost", "logs.detail.costDetails.image"],
	["reasoning_cost", "logs.detail.costDetails.reasoning"],
	["citation_cost", "logs.detail.costDetails.citations"],
	["search_queries_cost", "logs.detail.costDetails.webSearch"],
	["avatar_cost", "logs.detail.costDetails.avatar"],
];

// Lists the non-zero cost categories; undefined when there are none or text is the only one.
const getCostDetailsTooltip = <T extends InputCostDetails | OutputCostDetails>(
	details: T | undefined,
	labels: [keyof T, ParseKeys<"observability">][],
): string | undefined => {
	if (!details) return undefined;
	const set = labels.filter(([key]) => ((details[key] as number | undefined) ?? 0) > 0);
	if (set.length === 0 || (set.length === 1 && set[0][0] === "text_cost")) return undefined;
	return set.map(([key, label]) => `${i18n.t(label, { ns: "observability" })}: ${formatCostPrecise(details[key] as number)}`).join("\n");
};

// Helper to detect passthrough operations

// Helper to detect batch operations (they carry no messages or tool declarations)
const isBatchOperation = (object: string) => object.startsWith("batch_");

// Helper to detect container operations (for hiding irrelevant fields like Model/Tokens)
const isContainerOperation = (object: string) => {
	const containerTypes = [
		"container_create",
		"container_list",
		"container_retrieve",
		"container_delete",
		"container_file_create",
		"container_file_list",
		"container_file_retrieve",
		"container_file_content",
		"container_file_delete",
	];
	return containerTypes.includes(object?.toLowerCase());
};

const batchStatusBadgeStyles: Record<string, string> = {
	completed: "bg-chart-success/15 text-chart-success-ink",
	ended: "bg-chart-success/15 text-chart-success-ink",
	failed: "bg-chart-error/15 text-chart-error-ink",
	expired: "bg-gray-100 text-gray-800 dark:bg-gray-800 dark:text-gray-300",
	cancelled: "bg-gray-100 text-gray-800 dark:bg-gray-800 dark:text-gray-300",
	deleted: "bg-gray-100 text-gray-800 dark:bg-gray-800 dark:text-gray-300",
};
const batchStatusBadgeDefault = "bg-blue-100 text-blue-800 dark:bg-blue-900 dark:text-blue-200";

// Decision logs store the state as the user message and the answers as the
// assistant message; label them by what they actually are.
const decisionRoleLabel = (requestType: string | undefined, role: MessageRole): string | undefined => {
	if (requestType !== "decisions") return undefined;
	if (role === "user") return i18n.t("logs.detail.roles.state", { ns: "observability" });
	if (role === "assistant") return i18n.t("logs.detail.roles.decision", { ns: "observability" });
	return undefined;
};

// deriveComplexityRouting returns the complexity tier / classification mechanism /
// raw score behind a routing decision. Rows written since the structured columns
// exist carry them directly; older rows fall back to parsing the prose routing
// log lines ("Complexity: tier=X score=Y words=Z" / "Complexity analysis skipped").
// REASONING only exists in that historical prose: the tier was merged into
// COMPLEX, but old rows keep recording what the router actually decided.
function deriveComplexityRouting(log: LogEntry): {
	tier?: string;
	mechanism?: string;
	score?: number;
} {
	if (log.complexity_tier || log.complexity_mechanism || log.complexity_score !== undefined) {
		return {
			tier: log.complexity_tier,
			mechanism: log.complexity_mechanism,
			score: log.complexity_score,
		};
	}
	const m = log.routing_engine_logs?.match(/Complexity: tier=(SIMPLE|MEDIUM|COMPLEX|REASONING) score=([0-9.]+)/);
	if (m) {
		return { tier: m[1], mechanism: "lexical", score: Number(m[2]) };
	}
	if (log.routing_engine_logs?.includes("Complexity analysis skipped")) {
		return { mechanism: "skipped" };
	}
	return {};
}

function RoutingDecisionLogs({ logs }: { logs: string }) {
	const { t } = useTranslation("observability");
	const { copy } = useCopyToClipboard({ successMessage: t("labels.copied") });
	const [minLevel, setMinLevel] = useState<LogLevel>("debug");
	const lines = useMemo(
		() =>
			logs
				.split("\n")
				.filter((line) => line.trim())
				.map(parseRoutingDecisionLine),
		[logs],
	);
	// Rows written before the level was recorded carry none, so there is nothing to filter on.
	const hasLevels = lines.some((line) => line.level !== null);
	const visible = hasLevels ? lines.filter((line) => meetsMinLogLevel(line.level, minLevel)) : lines;

	return (
		<div className="w-full rounded-sm border">
			<div className="flex items-center justify-between gap-3 border-b py-2 pl-6">
				<div className="text-sm font-medium">{t("logs.routingDecisionLogs")}</div>
				<div className="flex items-center gap-1">
					{hasLevels && <LogLevelTabs value={minLevel} onChange={setMinLevel} testId="routing-logs-level-filter" />}
					<button
						type="button"
						onClick={() => copy(logs)}
						className="text-muted-foreground mx-2 flex h-6 items-center rounded px-1 py-1 hover:text-black dark:hover:text-white"
					>
						<Copy className="h-3 w-3" />
					</button>
				</div>
			</div>
			<div>
				{visible.length === 0 ? (
					<div className="text-muted-foreground px-4 py-3 text-center text-xs">
						{t("logs.detail.noRoutingAtLevel", { level: minLevel })}
					</div>
				) : (
					visible.map((line, i) => (
						<div key={i} className="flex items-start gap-3 border-b px-4 py-1.5 font-mono text-xs last:border-b-0">
							{line.timestamp != null ? (
								<span className="text-muted-foreground shrink-0">{format(new Date(line.timestamp), "HH:mm:ss.SSS")}</span>
							) : null}
							{line.engine ? (
								<span
									className={cn(
										"inline-block w-24 shrink-0 rounded px-1.5 py-0.5 text-center text-[10px] font-semibold uppercase",
										RoutingEngineUsedColors[line.engine as keyof typeof RoutingEngineUsedColors] ??
											"bg-blue-100 text-blue-700 dark:bg-blue-900 dark:text-blue-300",
									)}
								>
									{getRoutingEngineLabel(line.engine, t)}
								</span>
							) : null}
							{line.level ? (
								<span
									className={cn("shrink-0 rounded px-1.5 py-0.5 text-[10px] font-semibold uppercase", LOG_LEVEL_BADGE_CLASSES[line.level])}
								>
									{line.level}
								</span>
							) : null}
							<span className="break-words whitespace-pre-wrap">{line.message}</span>
						</div>
					))
				)}
			</div>
		</div>
	);
}

// A response that ends on a tool call the caller runs itself (Warp's agent loop, any
// Responses client) has no result in this row: the caller executes the tool and, if
// it carries on, sends the output with a later request. Point at the next row in the
// same session, without claiming it is the one that carries the result.
function NextSessionRequestLink({ log, onOpenLog }: { log: LogEntry; onOpenLog: (logId: string) => void }) {
	const { t } = useTranslation("observability");
	// currentData, not data: data keeps the previous log's page while this one's
	// lookup runs, which would briefly link to the wrong request.
	const { currentData, isError, refetch } = useGetLogsQuery(
		{
			filters: { session_id: log.session_id, start_time: nextSessionLookupStart(log.timestamp) },
			pagination: { limit: 2, offset: 0, sort_by: "timestamp", order: "asc" },
			rootsOnly: true,
		},
		// The caller may send its follow-up after this opens, so look again while
		// the page is in view.
		{ skip: !log.session_id, pollingInterval: 10_000, skipPollingIfUnfocused: true },
	);
	const next = currentData ? pickNextSessionLog(currentData.logs, log) : undefined;
	// A failed lookup is not "there is no next request": say so, and offer a retry.
	if (isError && !currentData) {
		return (
			<div className="text-muted-foreground mt-2 text-[12px]" data-testid="log-tool-call-next-request-error">
				{t("logs.detail.nextRequest.lookupFailed")}{" "}
				<button
					type="button"
					className="text-blue-600 underline-offset-2 hover:underline dark:text-blue-400"
					onClick={() => void refetch()}
					data-testid="log-tool-call-next-request-retry"
				>
					{t("logs.detail.nextRequest.retry")}
				</button>
			</div>
		);
	}
	return (
		<div className="text-muted-foreground mt-2 text-[12px]" data-testid="log-tool-call-next-request">
			{t("logs.detail.nextRequest.resultNotHere")}{" "}
			{next ? (
				<button
					type="button"
					className="text-blue-600 underline-offset-2 hover:underline dark:text-blue-400"
					onClick={() => onOpenLog(next.id)}
					data-testid="log-tool-call-next-request-link"
				>
					{t("logs.detail.nextRequest.open")}
				</button>
			) : !log.session_id ? null : currentData ? (
				// The lookup finished and found nothing: the caller has not sent a
				// follow-up in this session, or has not yet.
				<span data-testid="log-tool-call-next-request-none">{t("logs.detail.nextRequest.none")}</span>
			) : (
				<span data-testid="log-tool-call-next-request-loading">{t("logs.detail.nextRequest.loading")}</span>
			)}
		</div>
	);
}

// Collapses all but the last two messages of a long input history. The earlier
// turns stay in the DOM order they occurred in; expanding reveals them in place.
function MessageHistoryCollapse({ count, children }: { count: number; children: ReactNode }) {
	const { t } = useTranslation("observability");
	const [open, setOpen] = useState(false);
	return (
		<>
			<button
				type="button"
				data-testid="log-messages-history-toggle"
				onClick={() => setOpen((v) => !v)}
				className="text-muted-foreground hover:text-foreground mb-3 flex w-full items-center gap-2 text-[11.5px] font-medium"
			>
				<ChevronDown className={cn("h-3.5 w-3.5 transition-transform", open && "rotate-180")} />
				{open ? t("logs.detail.hideEarlierHistory") : t("logs.detail.showEarlierMessages", { count })}
				<span className="bg-border h-px flex-1" />
			</button>
			{open ? children : null}
		</>
	);
}

// DecisionQuestionsBox shows the questions a decision request asked, with their
// instructions and criteria, choices or levels. The state and answers sit in the
// message timeline; without the questions they cannot be read.
function DecisionQuestionsBox({ value, count }: { value: unknown; count: number }) {
	const { t } = useTranslation("observability");
	const json = JSON.stringify(value, null, 2);
	return (
		<div data-testid="log-decision-questions">
			<CollapsibleBox title={t("logs.detail.questionsCount", { count })} onCopy={() => json} collapsedHeight={150}>
				<CodeEditor
					className="z-0 w-full"
					shouldAdjustInitialHeight
					maxHeight={450}
					wrap
					code={json}
					lang="json"
					readonly
					options={{
						collapsibleBlocks: true,
						scrollBeyondLastLine: false,
						lineNumbers: "off",
						alwaysConsumeMouseWheel: false,
					}}
				/>
			</CollapsibleBox>
		</div>
	);
}

function EmbeddingJsonBox({ title, value }: { title: string; value: unknown }) {
	const json = JSON.stringify(value, null, 2);
	return (
		<CollapsibleBox title={title} onCopy={() => json} collapsedHeight={150}>
			<CodeEditor
				className="z-0 w-full"
				shouldAdjustInitialHeight
				maxHeight={450}
				wrap
				code={json}
				lang="json"
				readonly
				options={{
					scrollBeyondLastLine: false,
					lineNumbers: "off",
					alwaysConsumeMouseWheel: false,
				}}
			/>
		</CollapsibleBox>
	);
}

interface LogDetailViewProps {
	log: LogEntry | null;
	resolvedSelectedPromptName?: string; // Current prompt name from prompt-repo when `selected_prompt_id` is set; falls back to stored log name
	loading?: boolean;
	handleDelete?: (log: LogEntry) => void;
	canReveal?: boolean;
	onClose?: () => void;
	headerAction?: ReactNode;
	onFilterByParentRequestId?: (parentRequestId: string) => void;
	onFilterBySessionId?: (sessionId: string) => void;
	onOpenLog?: (logId: string) => void;
	/**
	 * "embedded" renders inside another surface (the agent trace tree): no sticky sheet header or sheet padding,
	 * and the active tab and "More details" state stay local so several embedded views never share URL keys.
	 */
	variant?: "sheet" | "embedded";
}

// Explains an empty Raw JSON tab. Raw payloads are only persisted when the
// provider's `store_raw_request_response` is on, and teams that turn it off for
// storage reasons otherwise just see an unexplained blank tab. This reads the
// provider's *current* setting, so it is phrased in the present tense — it says
// why raw JSON is missing for this provider today, not what was configured when
// the request ran. When the setting is on (or unreadable, e.g. the viewer has no
// provider access) we fall back to the neutral copy, since the row may simply
// have failed before reaching the provider. While the setting is still being
// fetched we show neither message - see `resolveRawJsonNoticeState`.
function RawJsonUnavailableNotice({ provider }: { provider: string }) {
	const { t } = useTranslation("observability");
	const hasProvidersAccess = useRbac(RbacResource.ModelProvider, RbacOperation.View);
	const {
		data: providers,
		isLoading: isProvidersLoading,
		isError: isProvidersError,
	} = useGetProvidersQuery(undefined, { skip: !hasProvidersAccess });

	const noticeState = useMemo(
		() => resolveRawJsonNoticeState({ hasProvidersAccess, isProvidersLoading, isProvidersError, providers, provider }),
		[hasProvidersAccess, isProvidersLoading, isProvidersError, providers, provider],
	);

	if (noticeState === "loading") {
		return (
			<div className="rounded-sm border border-dashed p-5">
				<Skeleton className="mx-auto h-4 w-48" />
			</div>
		);
	}

	if (noticeState === "unknown") {
		return <div className="text-muted-foreground rounded-sm border border-dashed p-5 text-center text-sm">{t("logs.noRawJson")}</div>;
	}

	return (
		<div className="text-muted-foreground space-y-3 rounded-sm border border-dashed p-5 text-sm">
			<div className="text-foreground font-medium">{t("logs.rawJsonDisabled")}</div>
			<p>{t("logs.detail.rawDisabledHelp", { provider: getProviderLabel(provider) })}</p>
			<ol className="ml-4 list-decimal space-y-1">
				<li>
					<Link to="/workspace/providers" search={{ provider }} className="text-foreground font-medium underline underline-offset-2">
						{t("logs.detail.openProvider", { provider: getProviderLabel(provider) })}
					</Link>
				</li>
				<li>{t("logs.detail.openSettings")}</li>
				<li>{t("logs.detail.debuggingTab")}</li>
				<li>{t("logs.detail.enableRawStorage")}</li>
			</ol>
			<p className="text-xs">{t("logs.detail.rawStorageNote")}</p>
		</div>
	);
}

export function LogDetailView({
	log,
	resolvedSelectedPromptName,
	loading = false,
	handleDelete,
	canReveal = false,
	onClose,
	headerAction,
	onFilterByParentRequestId,
	onFilterBySessionId,
	onOpenLog,
	variant = "sheet",
}: LogDetailViewProps) {
	const embedded = variant === "embedded";
	const { t } = useTranslation("observability");
	const { copy: copyBody } = useCopyToClipboard({
		successMessage: t("logs.detail.copyRequestBodySuccess"),
		errorMessage: t("logs.detail.copyRequestBodyFailed"),
	});
	const [showRevealedValues, setShowRevealedValues] = useState(false);
	const revealMapping = log?.redaction_mapping;
	const revealAvailable = canReveal && hasRedactionMappingEntries(revealMapping);
	const revealEnabled = revealAvailable && showRevealedValues;
	const activeInputRevealMapping = revealEnabled ? revealMapping?.input : undefined;
	const activeOutputRevealMapping = revealEnabled ? revealMapping?.output : undefined;

	useEffect(() => {
		setShowRevealedValues(false);
	}, [log?.id, revealAvailable]);

	const allRoles = MESSAGE_ROLES;
	// Kept in localStorage so a filter such as "reasoning only" survives reloads and new sessions.
	const [visibleRoles, setVisibleRoles] = useMessageRoleFilterPreference();
	// Kept in the URL so the open section and active tab survive switching logs, which remounts this view.
	const [urlMoreDetailsOpen, setUrlMoreDetailsOpen] = useQueryState(
		"log_more",
		parseAsBoolean.withDefault(false).withOptions({ history: "replace" }),
	);
	const [urlTabParam, setUrlTabParam] = useQueryState("log_tab", parseAsString.withOptions({ history: "replace" }));
	const [localMoreDetailsOpen, setLocalMoreDetailsOpen] = useState(false);
	const [localTabParam, setLocalTabParam] = useState<string | null>(null);
	const moreDetailsOpen = embedded ? localMoreDetailsOpen : urlMoreDetailsOpen;
	const setMoreDetailsOpen = embedded ? setLocalMoreDetailsOpen : setUrlMoreDetailsOpen;
	const tabParam = embedded ? localTabParam : urlTabParam;
	const setTabParam = embedded ? setLocalTabParam : setUrlTabParam;

	const handleToggleReveal = (checked: boolean) => {
		setShowRevealedValues(checked && revealAvailable);
	};

	if (!log) return null;

	const selectedPromptDisplayName = resolvedSelectedPromptName ?? log.selected_prompt_name ?? "";

	const customAppIcons = useCustomAppIcons();

	const isContainer = isContainerOperation(log.object);
	const detectedApp = log.app ? mapAppToClientApp(log.app) : log.user_agent ? mapUserAgentToApp(log.user_agent) : null;
	const detectedAppIcon = log.app && detectedApp ? customAppIcons[log.app] || detectedApp.icon : detectedApp?.icon;
	const detectedAppLabel = detectedApp ? logAppDisplayName(detectedApp, log.user_agent) : "";
	const showTabs = !isContainer;
	const complexityRouting = deriveComplexityRouting(log);
	const fallbackChain = useFallbackChain(log);
	// A downstream build can draw its own routing record at the top of the Routing tab.
	const RoutingPanel = getLogRoutingPanel();
	const isPassthrough = isPassthroughLog(log);
	const judgeGuardrailCost = log.cost_breakdown?.additional_cost_details?.guardrail_cost ?? 0;
	const externalGuardrailCost = getExternalGuardrailCost(log.guardrail_debug?.judge_calls);
	const isRealtimeTurn = log.object === "realtime.turn";
	const isRealtimeTranscription =
		isRealtimeTurn && log.metadata?.realtime_event_type === "conversation.item.input_audio_transcription.completed";
	const audioSeconds = log.token_usage?.audio_seconds;
	const isBatch = isBatchOperation(log.object);
	const isEmbedding = log.object === "embedding";
	const batchDebug = log.batch_debug;
	// Set on both the submission row and the aggregate cost row a settlement writes;
	// only the latter carries accounting, which is what tells the two apart.
	const videoDebug = log.video_debug;
	const videoAccounting = videoDebug?.accounting;
	const batchRawRequest = useMemo(() => {
		if (!isBatch || !log.raw_request) return null;
		try {
			const parsed = JSON.parse(log.raw_request);
			return parsed && typeof parsed === "object" ? (parsed as Record<string, unknown>) : null;
		} catch {
			return null;
		}
	}, [isBatch, log.raw_request]);
	const batchInlineRequests = useMemo(() => {
		const requests = batchRawRequest?.requests;
		if (Array.isArray(requests)) {
			return requests
				.map((r: any, index: number) => ({
					customId: typeof r?.custom_id === "string" && r.custom_id ? r.custom_id : `request-${index + 1}`,
					model: typeof r?.params?.model === "string" ? r.params.model : typeof r?.body?.model === "string" ? r.body.model : null,
					messages: Array.isArray(r?.params?.messages) ? r.params.messages : Array.isArray(r?.body?.messages) ? r.body.messages : [],
				}))
				.filter((r) => r.messages.length > 0);
		}
		const geminiRequests = batchRawRequest?.batch as any;
		const geminiItems = geminiRequests?.inputConfig?.requests?.requests;
		if (Array.isArray(geminiItems)) {
			return geminiItems
				.map((item: any, index: number) => {
					const contents = item?.request?.contents;
					const messages = Array.isArray(contents)
						? contents.map((c: any) => ({
								role: c?.role === "model" ? "assistant" : c?.role || "user",
								content: Array.isArray(c?.parts)
									? c.parts
											.filter((p: any) => p && typeof p.text === "string")
											.map((p: any) => p.text)
											.join("")
									: "",
							}))
						: [];
					return {
						customId: typeof item?.metadata?.key === "string" && item.metadata.key ? item.metadata.key : `request-${index + 1}`,
						model: null as string | null,
						messages,
					};
				})
				.filter((r) => r.messages.length > 0);
		}
		return [];
	}, [batchRawRequest]);
	const batchInputFileId =
		typeof batchRawRequest?.input_file_id === "string"
			? (batchRawRequest.input_file_id as string)
			: typeof (batchRawRequest?.batch as any)?.inputConfig?.fileName === "string"
				? ((batchRawRequest?.batch as any).inputConfig.fileName as string)
				: null;
	const batchRawResponse = useMemo(() => {
		if (!isBatch || !log.raw_response) return null;
		try {
			const parsed = JSON.parse(log.raw_response);
			return parsed && typeof parsed === "object" ? (parsed as Record<string, unknown>) : null;
		} catch {
			return null;
		}
	}, [isBatch, log.raw_response]);
	// batch_debug is only recorded for create/retrieve, so fall back to the raw
	// provider payload to describe the batch a cancel addressed.
	const batchId = batchDebug?.batch_id ?? (typeof batchRawResponse?.id === "string" ? (batchRawResponse.id as string) : null);
	const batchStatus = batchDebug?.status ?? (typeof batchRawResponse?.status === "string" ? (batchRawResponse.status as string) : null);
	const showBatchDetailsTab = showTabs && isBatch && log.object !== "batch_list";

	const batchResultItems = useMemo(() => {
		const raw = batchRawResponse;
		const results: any[] = Array.isArray(raw) ? raw : Array.isArray(raw?.results) ? (raw!.results as any[]) : [];
		return results
			.map((item: any, index: number) => {
				const customId = typeof item?.custom_id === "string" && item.custom_id ? item.custom_id : `result-${index + 1}`;
				const body = item?.response?.body;
				const model =
					typeof item?.result?.message?.model === "string"
						? item.result.message.model
						: typeof body?.model === "string"
							? body.model
							: null;
				let message: any = null;
				let rawFallback: string | null = null;
				const candidate = Array.isArray(body?.candidates) ? body.candidates[0] : null;
				if (item?.result?.message) {
					message = item.result.message;
				} else if (body?.choices?.[0]?.message) {
					message = body.choices[0].message;
				} else if (body?.content !== undefined) {
					message = body;
				} else if (candidate) {
					const parts = candidate?.content?.parts;
					const text = Array.isArray(parts)
						? parts
								.filter((p: any) => p && typeof p.text === "string")
								.map((p: any) => p.text)
								.join("")
						: "";
					const role = candidate?.content?.role === "model" ? "assistant" : candidate?.content?.role || "assistant";
					message = { role, content: text };
				} else if (typeof body?.text === "string") {
					message = { role: "assistant", content: body.text };
				} else if (body && Object.keys(body).length > 0) {
					rawFallback = JSON.stringify(body, null, 2);
				} else if (item?.result && Object.keys(item.result).length > 0) {
					rawFallback = JSON.stringify(item.result, null, 2);
				}
				const errorMessage: string | null =
					item?.error?.message ||
					(item?.result?.type && item.result.type !== "succeeded"
						? i18n.t("logs.detail.batchItemResult", { ns: "observability", type: item.result.type })
						: null) ||
					(typeof item?.response?.status_code === "number" && item.response.status_code >= 400
						? i18n.t("logs.detail.providerReturnedHttp", { ns: "observability", status: item.response.status_code })
						: null);
				return { customId, model, message, rawFallback, errorMessage };
			})
			.filter((r) => r.message || r.rawFallback || r.errorMessage);
	}, [batchRawResponse]);
	const passthroughParams = passthroughLogParams(log);
	// A passthrough row whose raw bodies the gateway parsed renders like a typed request; the raw
	// bodies move to the Original Payload tab. Rows that did not parse keep the raw-body view.
	const isParsedPassthrough = isParsedPassthroughLog(log);
	// Model parameters: a passthrough row keeps its own method/path/status params and carries the
	// parsed model parameters under model_params.
	const modelParams = isPassthrough ? passthroughParams?.model_params : log.params;
	// Only errors and passthrough requests carry a real HTTP status code; others have none.
	// Non-HTTP errors (timeouts, network, marshal) default to 0; treat that as no status
	// so the header doesn't render a misleading red "0" badge.
	const rawStatusCode = log.error_details?.status_code ?? passthroughParams?.status_code ?? null;
	const statusCode = rawStatusCode === 0 ? null : rawStatusCode;

	// Tools can also be declared inside Responses input items instead of the
	// top-level tools param (codex code-mode models send an `additional_tools`
	// input item with the tool definitions, including namespace groupings).
	const inputDeclaredToolEntries = (log.responses_input_history ?? [])
		.filter((m) => m.type === "additional_tools" && Array.isArray(m.tools))
		.flatMap((m) => m.tools as any[]);
	const inputDeclaredTools = flattenDeclaredTools(inputDeclaredToolEntries);
	const declaredTools = dedupeDeclaredTools([...flattenDeclaredTools((modelParams?.tools as any[]) ?? []), ...inputDeclaredTools]);
	let toolsParameter = null;
	if (declaredTools.length) {
		try {
			toolsParameter = JSON.stringify(declaredTools, null, 2);
		} catch {}
	}

	const audioFormat = (log.params as any)?.audio?.format || (log.params as any)?.extra_params?.audio?.format || undefined;
	const rawRequest = applyRedactionMapping(log.raw_request, activeInputRevealMapping);
	const rawResponse = applyRedactionMapping(log.raw_response, activeOutputRevealMapping);
	// An error whose message the provider parser could not extract still carries the provider's
	// body on the error's raw response (and on the raw_response column when raw-response
	// persistence is on), so fall back to that instead of showing nothing.
	const errorMessageFallback = (() => {
		if (log.error_details?.error.message) return null;
		const fromErrorDetails = extractProviderErrorMessage(log.error_details?.extra_fields?.raw_response);
		const text = fromErrorDetails ?? (log.status === "error" ? extractProviderErrorMessage(log.raw_response) : null);
		return text ? applyRedactionMapping(text, activeOutputRevealMapping) : null;
	})();
	const displayErrorMessage = log.error_details?.error.message || errorMessageFallback;
	const passthroughRequestBody = applyRedactionMapping(log.passthrough_request_body, activeInputRevealMapping);
	const passthroughResponseBody = applyRedactionMapping(log.passthrough_response_body, activeOutputRevealMapping);
	// Multipart uploads are logged as their form fields and file sizes; the file bytes are not stored.
	const passthroughRequestTitle = passthroughParams?.multipart_summary
		? t("logs.detail.requestBodyFormFields")
		: t("logs.detail.requestBody");
	const videoOutput = log.video_generation_output || log.video_retrieve_output || log.video_download_output || log.video_delete_output;
	const videoListOutput = log.video_list_output;
	const pluginLogCount = (() => {
		if (!log.plugin_logs) return 0;
		try {
			const parsed = JSON.parse(log.plugin_logs);
			if (parsed && typeof parsed === "object" && !Array.isArray(parsed)) {
				return Object.values(parsed).reduce<number>((sum, v) => sum + (Array.isArray(v) ? v.length : 0), 0);
			}
		} catch {}
		return 0;
	})();

	// The server strips content for roles without Logs:ViewContent, so the tabs that only hold content go.
	const contentWithheld = Boolean(log.content_withheld);
	const showToolsTab =
		!contentWithheld &&
		(isPassthrough ? isParsedPassthrough && declaredTools.length > 0 : !log.list_models_output && !isBatch && !isEmbedding);
	const showRawTab = !contentWithheld && (!isPassthrough || isParsedPassthrough);
	const availableTabs = [
		showBatchDetailsTab && "details",
		showTabs && !isBatch && "messages",
		showTabs && showToolsTab && "tools",
		showTabs && "routing",
		"plugins",
		showRawTab && "raw",
	].filter((t): t is string => Boolean(t));
	const defaultTab = showBatchDetailsTab ? "details" : showTabs && !isBatch ? "messages" : showTabs ? "routing" : "plugins";
	const activeTab = tabParam && availableTabs.includes(tabParam) ? tabParam : defaultTab;

	return loading ? (
		<div className="flex h-full items-center justify-center">
			<Loader2 className="text-muted-foreground h-6 w-6 animate-spin" />
		</div>
	) : (
		<>
			{/* Breadcrumb header with actions */}
			<div
				className={cn(
					"bg-card flex items-center justify-between gap-3",
					embedded ? "pb-2" : "sticky -top-5 z-20 mx-4 pt-4 pb-2 md:mx-8 md:pt-8",
				)}
			>
				<div className="text-muted-foreground flex items-center gap-2 text-sm">
					{!embedded && headerAction}
					<span className="text-foreground font-medium">{t("logs.detail.requestDetails")}</span>
				</div>
				<div className="flex items-center gap-3">
					{revealAvailable && (
						<div className="flex items-center gap-2">
							<label htmlFor="logdetails-reveal-toggle" className="text-muted-foreground text-[11px] font-medium">
								{t("mcpLogs.showOriginal")}
							</label>
							<Switch
								id="logdetails-reveal-toggle"
								checked={revealEnabled}
								onCheckedChange={handleToggleReveal}
								data-testid="logdetails-reveal-toggle"
							/>
						</div>
					)}
					{onClose ? (
						<AlertDialog>
							<DropdownMenu>
								<DropdownMenuTrigger asChild>
									<Button variant="ghost" className="size-7" type="button" data-testid="logdetails-actions-button">
										<MoreVertical className="h-3 w-3" />
									</Button>
								</DropdownMenuTrigger>
								<DropdownMenuContent align="end">
									{!isPassthrough && (
										<DropdownMenuItem onClick={() => copyRequestBody(log, copyBody)} data-testid="logdetails-copy-request-body-button">
											<Clipboard className="h-4 w-4" />
											{t("logs.detail.copyRequestBody")}
										</DropdownMenuItem>
									)}
									<DropdownMenuItem
										onClick={() => downloadAsJson(log, `log-${log.id ?? "export"}.json`)}
										data-testid="logdetails-export-log-button"
									>
										<Download className="h-4 w-4" />
										{t("mcpLogs.exportJson")}
									</DropdownMenuItem>
									{handleDelete ? (
										<>
											<DropdownMenuSeparator />
											<AlertDialogTrigger asChild>
												<DropdownMenuItem variant="destructive" data-testid="logdetails-delete-item">
													<Trash2 className="h-4 w-4" />
													{t("logs.detail.deleteLog")}
												</DropdownMenuItem>
											</AlertDialogTrigger>{" "}
										</>
									) : null}
								</DropdownMenuContent>
							</DropdownMenu>
							<AlertDialogContent>
								<AlertDialogHeader>
									<AlertDialogTitle>{t("mcpLogs.deleteConfirmTitle")}</AlertDialogTitle>
									<AlertDialogDescription>{t("mcpLogs.deleteConfirmDesc")}</AlertDialogDescription>
								</AlertDialogHeader>
								<AlertDialogFooter>
									<AlertDialogCancel data-testid="logdetails-delete-cancel-button">{t("labels.cancel")}</AlertDialogCancel>
									<AlertDialogAction
										data-testid="logdetails-delete-confirm-button"
										onClick={() => {
											if (handleDelete) handleDelete(log);
											onClose();
										}}
									>
										{t("logs.delete")}
									</AlertDialogAction>
								</AlertDialogFooter>
							</AlertDialogContent>
						</AlertDialog>
					) : null}
					{onClose ? (
						<Button
							variant="ghost"
							className="size-7"
							type="button"
							onClick={onClose}
							data-testid="logdetails-close-button"
							aria-label={t("labels.close")}
						>
							<X className="h-3 w-3" />
						</Button>
					) : null}
					{/* Embedded, the header action (e.g. "Open in LLM logs") sits at the right end. */}
					{embedded && headerAction}
				</div>
			</div>
			<div className={cn("flex flex-col gap-4", !embedded && "px-4 pb-4 md:px-8 md:pb-8")}>
				{fallbackChain && <FallbackChainBanner chain={fallbackChain} currentId={log.id} onOpenLog={onOpenLog} />}
				<div className="border-border rounded-sm border">
					<div className="flex items-start justify-between gap-6 px-5 pt-5 pb-4">
						<div className="min-w-0 flex-1">
							<div className="flex flex-wrap items-center gap-2">
								{" "}
								<Badge
									variant="outline"
									className={cn(
										"rounded-sm px-2 py-0.5 font-medium",
										RequestTypeColors[log.object as keyof typeof RequestTypeColors] ?? "bg-gray-100 text-gray-800",
									)}
								>
									{getRequestTypeLabel(log.object, t)}
								</Badge>
								{showsPassthroughTag(log) && <PassthroughTag testId="logdetails-passthrough-tag" />}
								<StatusPill status={log.status as Status} />
								<SafeguardsBadge log={log} />
								{statusCode != null && (
									<Badge
										variant="outline"
										className={cn("rounded-sm px-2 py-0.5 font-medium tabular-nums", statusCodeBadgeClass(statusCode))}
									>
										{statusCode}
									</Badge>
								)}
								{log.routing_rule && (
									<Link
										to="/workspace/logs"
										search={(prev) => ({ ...prev, offset: 0, selected_log: "", routing_rule_ids: [log.routing_rule!.id] })}
										data-testid="logdetails-header-routing-rule-link"
									>
										<Badge variant="outline" className="bg-card text-muted-foreground rounded-sm px-2 py-0.5 font-normal hover:underline">
											{t("logs.detail.rule")}: {log.routing_rule.name}
										</Badge>
									</Link>
								)}
								{log.metadata?.client_disconnected ? (
									<Badge variant="outline" className="rounded-sm px-2 py-0.5">
										{t("logs.detail.clientDisconnect")}
									</Badge>
								) : null}
								{log.metadata?.usage_not_charged ? (
									<Tooltip>
										<TooltipTrigger asChild>
											<Badge variant="outline" className="rounded-sm px-2 py-0.5" tabIndex={0} data-testid="logdetails-usage-not-charged-badge">
												{t("logs.detail.notChargedToLimits")}
											</Badge>
										</TooltipTrigger>
										<TooltipContent sideOffset={6}>{t("logs.detail.notChargedToLimitsTooltip")}</TooltipContent>
									</Tooltip>
								) : null}
								{log.metadata?.isAsyncRequest ? (
									<Badge variant="outline" className="rounded-sm bg-teal-100 px-2 py-0.5 text-teal-800 dark:bg-teal-900 dark:text-teal-200">
										{t("logs.detail.async")}
									</Badge>
								) : null}
								{log.cache_debug?.hit_type === "direct" ? (
									<Badge
										variant="outline"
										className="rounded-sm bg-indigo-100 px-2 py-0.5 text-indigo-800 dark:bg-indigo-900 dark:text-indigo-200"
									>
										{t("logs.detail.directCache")}
									</Badge>
								) : null}
								{log.cache_debug?.hit_type === "semantic" ? (
									<Badge variant="outline" className="rounded-sm bg-rose-100 px-2 py-0.5 text-rose-800 dark:bg-rose-900 dark:text-rose-200">
										{t("logs.detail.semanticCache")}
									</Badge>
								) : null}
								{(log.is_large_payload_request || log.is_large_payload_response) && (
									<Badge
										variant="outline"
										className="rounded-sm border-amber-300 bg-amber-50 px-2 py-0.5 text-amber-700 dark:border-amber-600 dark:bg-amber-950 dark:text-amber-400"
									>
										{t("logs.detail.largePayload")}
									</Badge>
								)}
								{isRealtimeTurn && log.metadata?.realtime_transport && (
									<Badge
										variant="outline"
										className={cn("rounded-sm px-2 py-0.5 font-medium", getRealtimeTransportBadgeClass(log.metadata.realtime_transport))}
									>
										{formatRealtimeTransport(log.metadata.realtime_transport)}
									</Badge>
								)}
								{isRealtimeTurn && log.metadata?.realtime_voice && (
									<Badge
										variant="outline"
										className="rounded-sm border-amber-300 bg-amber-50 px-2 py-0.5 font-medium text-amber-700 dark:border-amber-600 dark:bg-amber-950 dark:text-amber-300"
									>
										{log.metadata.realtime_voice}
									</Badge>
								)}
								{batchDebug?.status && (
									<Badge
										variant="outline"
										className={cn(
											"rounded-sm px-2 py-0.5 font-medium uppercase",
											batchStatusBadgeStyles[batchDebug.status] ?? batchStatusBadgeDefault,
										)}
									>
										{batchDebug.status.replace(/_/g, " ")}
									</Badge>
								)}
								{videoDebug?.status && (
									<Badge
										variant="outline"
										className={cn(
											"rounded-sm px-2 py-0.5 font-medium uppercase",
											batchStatusBadgeStyles[videoDebug.status] ?? batchStatusBadgeDefault,
										)}
									>
										{videoDebug.status.replace(/_/g, " ")}
									</Badge>
								)}
							</div>
							<div className="mt-3 flex items-center gap-2">
								<div className="text-muted-foreground w-24 shrink-0 text-[10.5px] font-semibold tracking-wider uppercase">
									{t("mcpLogs.detail.request")}
								</div>
								<code className="text-foreground truncate font-mono text-[13px]">{log.id || "—"}</code>
								{log.id ? <CopyInlineButton text={log.id} testId="logdetails-copy-request-id-button" /> : null}
							</div>
							{log.cache_debug?.cache_id && (
								<div className="mt-1 flex items-center gap-2">
									<div className="text-muted-foreground w-24 shrink-0 text-[10.5px] font-semibold tracking-wider uppercase">
										{log.cache_debug.cache_hit ? t("logs.detail.cacheHit") : t("logs.detail.cacheMiss")}
									</div>
									<code className="text-foreground truncate font-mono text-[13px]">{log.cache_debug.cache_id}</code>
									<CopyInlineButton text={log.cache_debug.cache_id} testId="logdetails-copy-cache-id-button" />
								</div>
							)}
							{log.routing_rule && (
								<div className="mt-1 flex items-center gap-2">
									<div className="text-muted-foreground w-24 shrink-0 text-[10.5px] font-semibold tracking-wider uppercase">
										{t("logs.detail.rule")}
									</div>
									<Link
										to="/workspace/logs"
										search={(prev) => ({ ...prev, offset: 0, selected_log: "", routing_rule_ids: [log.routing_rule!.id] })}
										className="truncate text-[13px] font-medium text-blue-600 hover:underline dark:text-blue-400"
										data-testid="logdetails-header-rule-link"
									>
										&ldquo;{log.routing_rule.name}&rdquo;
									</Link>
								</div>
							)}
							{log.selected_key && (
								<div className="mt-1 flex items-center gap-2">
									<div className="text-muted-foreground w-24 shrink-0 text-[10.5px] font-semibold tracking-wider uppercase">
										{t("mcpLogs.detail.key")}
									</div>
									<Link
										to="/workspace/logs"
										search={(prev) => ({ ...prev, offset: 0, selected_log: "", selected_key_ids: [log.selected_key_id] })}
										className="truncate font-mono text-[13px] text-blue-600 hover:underline dark:text-blue-400"
										data-testid="logdetails-header-selected-key-link"
									>
										{log.selected_key.name}
									</Link>
								</div>
							)}
						</div>
						<div className="flex shrink-0 items-center gap-1.5 rounded-sm border bg-white px-2 py-1 text-[12px] font-medium dark:bg-zinc-900">
							<RenderProviderIcon provider={log.provider as ProviderIconType} size="xs" />
							<span className="uppercase">{log.provider}</span>
						</div>
					</div>
					<div className="border-border grid grid-cols-1 border-t sm:grid-cols-2 md:grid-cols-5">
						<HeroStat
							label={t("labels.latency")}
							valueClass="text-primary"
							value={log.latency == null || isNaN(log.latency) ? "—" : formatLatency(log.latency)}
							sub={(() => {
								if (!log.timestamp) return "";
								const start = new Date(log.timestamp);
								if (isNaN(start.getTime())) return "";
								const startStr = format(start, "HH:mm:ss");
								if (log.latency == null || isNaN(log.latency)) return startStr;
								return `${startStr} → ${format(addMilliseconds(start, log.latency), "HH:mm:ss")}`;
							})()}
							hasRightBorder
						/>
						<HeroStat
							label={t("labels.model")}
							mono
							value={log.model || "—"}
							sub={log.provider?.toLowerCase() || ""}
							valueClass="whitespace-normal overflow-visible break-all"
							hasRightBorder
						/>
						<HeroStat
							label={audioSeconds != null ? t("logs.detail.audioDuration") : t("logs.detail.tokensInOut")}
							mono
							value={
								audioSeconds != null
									? `${audioSeconds}s`
									: log.token_usage
										? `${formatCompactNumber(log.token_usage.prompt_tokens ?? 0)} / ${formatCompactNumber(log.token_usage.completion_tokens ?? 0)}`
										: "—"
							}
							sub={
								audioSeconds != null
									? t("logs.detail.durationBilled")
									: log.token_usage
										? `${t("logs.detail.totalTokenCount", { value: formatCompactNumber(log.token_usage.total_tokens ?? 0) })}${
												log.token_usage.completion_tokens_details?.reasoning_tokens
													? ` · ${t("logs.detail.reasoningCount", { value: formatCompactNumber(log.token_usage.completion_tokens_details.reasoning_tokens) })}`
													: ""
											}`
										: "—"
							}
							hasRightBorder
						/>
						<HeroStat
							label={t("logs.stats.tooltipCost")}
							// Routing classifiers add sidecar cost to normal inference
							// requests, so keep those totals visible at useful precision.
							value={
								log.cost != null
									? log.object === "decisions" ||
										(log.cost_breakdown?.additional_cost_details?.routing_cost ?? 0) > 0 ||
										(log.status === "cancelled" && log.stream && log.provider === "anthropic")
										? formatCostPrecise(log.cost)
										: formatCost(log.cost)
									: "—"
							}
							sub={
								log.cost != null && audioSeconds
									? t("logs.detail.costPerSecond", { value: (log.cost / audioSeconds).toFixed(6) })
									: log.cost != null && log.token_usage?.total_tokens
										? t("logs.detail.costPer1k", { value: ((log.cost / log.token_usage.total_tokens) * 1000).toFixed(6) })
										: ""
							}
							hasRightBorder
						/>
						{log.live_session ? (
							<HeroStat
								label={t("logs.detail.voice")}
								value={log.live_session.transport ? formatRealtimeTransport(log.live_session.transport) : "\u2014"}
								valueClass="text-[15px]"
							/>
						) : isRealtimeTurn ? (
							<HeroStat
								label={isRealtimeTranscription ? t("labels.type") : t("logs.detail.voice")}
								value={
									isRealtimeTranscription
										? t("requestTypes.transcription")
										: log.metadata?.realtime_voice
											? String(log.metadata.realtime_voice)
											: "\u2014"
								}
								sub={log.metadata?.realtime_transport ? formatRealtimeTransport(log.metadata.realtime_transport) : ""}
							/>
						) : (
							<HeroStat
								label={t("logs.detail.toolsAvailable")}
								value={declaredTools.length.toString()}
								sub={
									(log.params as any)?.tool_choice != null
										? t("logs.detail.toolChoice", { value: formatToolChoice((log.params as any).tool_choice) })
										: ""
								}
							/>
						)}
					</div>
				</div>
				<details
					className="group bg-card rounded-sm border"
					open={moreDetailsOpen}
					onToggle={(e) => setMoreDetailsOpen(e.currentTarget.open)}
				>
					<summary className="hover:bg-muted/30 flex cursor-pointer items-center justify-between px-4 py-2.5 text-sm transition">
						<span className="text-foreground font-medium">{t("mcpLogs.detail.moreDetails")}</span>
						<span className="text-muted-foreground flex items-center gap-2 text-xs">
							<span className="hidden md:inline">{t("logs.detail.timingsRequestMetaTokensCachingMetadata")}</span>
							<ChevronDown className="h-3.5 w-3.5 transition-transform group-open:rotate-180" />
						</span>
					</summary>
					<div className="space-y-4 border-t px-4 py-4 md:px-6">
						<div className="space-y-4">
							<BlockHeader title={t("logs.detail.timings")} />
							<div className="grid w-full grid-cols-1 items-center justify-between gap-4 md:grid-cols-3">
								<LogEntryDetailsView
									className="w-full"
									label={t("logs.detail.startTimestamp")}
									value={(() => {
										const d = log.timestamp ? new Date(log.timestamp) : null;
										return d && !isNaN(d.getTime())
											? format(d, "yyyy-MM-dd hh:mm:ss aa", { locale: dateFnsLocale(getLocale()) })
											: t("labels.nA");
									})()}
								/>
								<LogEntryDetailsView
									className="w-full"
									label={t("logs.detail.endTimestamp")}
									value={(() => {
										const d = log.timestamp ? new Date(log.timestamp) : null;
										return d && !isNaN(d.getTime())
											? format(addMilliseconds(d, log.latency || 0), "yyyy-MM-dd hh:mm:ss aa", { locale: dateFnsLocale(getLocale()) })
											: t("labels.nA");
									})()}
								/>
								<LogEntryDetailsView
									className="w-full"
									label={t("labels.latency")}
									tooltip={t("logs.detail.totalLatencyTooltip")}
									value={log.latency == null || isNaN(log.latency) ? t("labels.nA") : <div>{log.latency.toFixed(2)}ms</div>}
								/>
								<LogEntryDetailsView
									className="w-full"
									label={t("logs.detail.upstreamLatency")}
									tooltip={t("logs.detail.upstreamLatencyTooltip")}
									value={
										log.upstream_latency == null || isNaN(log.upstream_latency) ? (
											t("labels.nA")
										) : (
											<div>{log.upstream_latency.toFixed(2)}ms</div>
										)
									}
								/>
								<LogEntryDetailsView
									className="w-full"
									label={t("logs.detail.bifrostOverhead")}
									tooltip={t("logs.detail.bifrostOverheadTooltip")}
									value={
										log.overhead_latency == null || isNaN(log.overhead_latency) ? (
											t("labels.nA")
										) : (
											<div>{log.overhead_latency.toFixed(2)}ms</div>
										)
									}
								/>
							</div>
							{log.overhead_breakdown && log.overhead_breakdown.length > 0 ? (
								<OverheadBreakdown buckets={log.overhead_breakdown} overheadMs={log.overhead_latency} />
							) : null}
						</div>
						<DottedSeparator />
						<div className="space-y-4">
							<BlockHeader title={t("logs.detail.requestDetails")} />
							<div className="grid w-full grid-cols-1 items-start justify-between gap-4 md:grid-cols-3">
								{" "}
								<LogEntryDetailsView
									className="w-full"
									label={t("labels.provider")}
									value={
										<Badge variant="secondary" className="uppercase">
											<RenderProviderIcon provider={log.provider as ProviderIconType} size="sm" />
											{log.provider}
										</Badge>
									}
								/>
								{!isContainer && <LogEntryDetailsView className="w-full" label={t("labels.model")} value={log.model} />}
								{!isContainer && log.alias && <LogEntryDetailsView className="w-full" label={t("logs.detail.alias")} value={log.alias} />}
								{!isContainer && log.canonical_model_name && (
									<LogEntryDetailsView className="w-full" label={t("logs.detail.canonicalModel")} value={log.canonical_model_name} />
								)}
								{!isContainer && log.alias_model_family && (
									<LogEntryDetailsView className="w-full" label={t("logs.detail.modelFamily")} value={log.alias_model_family} />
								)}
								{!isContainer && log.server_side_fallback_model && (
									<LogEntryDetailsView
										className="w-full"
										label={t("logs.detail.servedByFallback")}
										value={log.server_side_fallback_model}
									/>
								)}
								{!isContainer && log.served_model && (
									<LogEntryDetailsView className="w-full" label={t("logs.detail.servedModel")} value={log.served_model} />
								)}
								{detectedApp && (
									<LogEntryDetailsView
										className="w-full"
										label={t("labels.app")}
										value={
											<div className="flex min-w-0 items-center gap-2" title={log.user_agent || undefined}>
												{detectedAppIcon ? (
													<img
														className="rounded-sm"
														src={detectedAppIcon}
														alt={detectedAppLabel}
														width={20}
														height={20}
														loading="lazy"
														decoding="async"
													/>
												) : null}
												<span className="truncate">{detectedAppLabel}</span>
											</div>
										}
									/>
								)}
								{log.client_ip && (
									<LogEntryDetailsView
										className="w-full"
										label={t("labels.clientIp")}
										valueTooltip={log.client_ip}
										value={
											<span className="font-mono" data-testid="logdetails-client-ip">
												{log.client_ip}
											</span>
										}
									/>
								)}
								<LogEntryDetailsView
									className="w-full"
									label={t("labels.type")}
									value={
										<div className="flex flex-wrap items-center gap-2">
											<div
												className={`${RequestTypeColors[log.object as keyof typeof RequestTypeColors] ?? "bg-gray-100 text-gray-800"} rounded-sm px-3 py-1`}
											>
												{getRequestTypeLabel(log.object ?? "unknown", t)}
											</div>
											{showsPassthroughTag(log) && <PassthroughTag />}
										</div>
									}
								/>
								{log.service_tier && (
									<LogEntryDetailsView
										className="w-full"
										label={t("labels.serviceTier")}
										value={
											<Badge variant="secondary" className="uppercase" data-testid="logdetails-service-tier">
												{log.service_tier}
											</Badge>
										}
									/>
								)}
								{log.stop_reason && (
									<LogEntryDetailsView
										className="w-full"
										label={t("logs.detail.stopReason")}
										value={
											<Badge
												variant="secondary"
												className={cn(
													"uppercase",
													log.stop_reason === "content_filter" || log.stop_reason === "safety" || log.stop_reason === "refusal"
														? "bg-red-100 text-red-700 dark:bg-red-900 dark:text-red-300"
														: log.stop_reason === "length" || log.stop_reason === "max_tokens"
															? "bg-amber-100 text-amber-700 dark:bg-amber-900 dark:text-amber-300"
															: "",
												)}
											>
												{log.stop_reason}
											</Badge>
										}
									/>
								)}
								{log.parent_request_id && (
									<LogEntryDetailsView
										className="w-full"
										label={t("logs.detail.parentRequestID")}
										value={
											onFilterByParentRequestId ? (
												<Tooltip>
													<TooltipTrigger asChild>
														<button
															type="button"
															className="block max-w-full min-w-0 cursor-pointer truncate text-left font-mono font-normal text-blue-600 underline-offset-2 hover:underline dark:text-blue-400"
															onClick={() => onFilterByParentRequestId(log.parent_request_id as string)}
														>
															{log.parent_request_id}
														</button>
													</TooltipTrigger>
													<TooltipContent sideOffset={6} className="max-w-md break-all">
														{log.parent_request_id} {t("logs.detail.filterThisSession")}
													</TooltipContent>
												</Tooltip>
											) : (
												<TruncatedLabel className="block max-w-full min-w-0 font-normal" tooltipSide="top">
													{log.parent_request_id}
												</TruncatedLabel>
											)
										}
									/>
								)}
								{log.session_id && (
									<LogEntryDetailsView
										className="w-full"
										label={t("filters.sessionID")}
										value={
											onFilterBySessionId ? (
												<Tooltip>
													<TooltipTrigger asChild>
														<button
															type="button"
															className="focus-visible:ring-ring block max-w-full min-w-0 cursor-pointer truncate bg-transparent p-0 text-left font-mono font-normal text-blue-600 underline-offset-2 hover:underline focus-visible:ring-2 focus-visible:ring-offset-2 focus-visible:outline-none dark:text-blue-400"
															onClick={() => onFilterBySessionId(log.session_id as string)}
														>
															{log.session_id}
														</button>
													</TooltipTrigger>
													<TooltipContent sideOffset={6} className="max-w-md break-all">
														{log.session_id} {t("logs.detail.filterThisSession")}
													</TooltipContent>
												</Tooltip>
											) : (
												<TruncatedLabel className="block max-w-full min-w-0 font-normal" tooltipSide="top">
													{log.session_id}
												</TruncatedLabel>
											)
										}
									/>
								)}
								{log.selected_key && (
									<LogEntryDetailsView
										className="w-full"
										label={t("logs.detail.selectedKey")}
										value={
											<Link
												to="/workspace/logs"
												search={(prev) => ({ ...prev, offset: 0, selected_log: "", selected_key_ids: [log.selected_key_id] })}
												className="text-blue-600 hover:underline dark:text-blue-400"
												data-testid="logdetails-selected-key-link"
											>
												{log.selected_key.name}
											</Link>
										}
									/>
								)}
								{(log.selected_prompt_id || log.selected_prompt_name || log.selected_prompt_version) && (
									<LogEntryDetailsView
										className="w-full"
										label={t("logs.detail.selectedPrompt")}
										value={
											<Link
												to="/workspace/prompt-repo"
												className="text-blue-600 hover:underline dark:text-blue-400"
												data-testid="logdetails-selected-prompt-link"
											>
												<span className="break-words">
													{selectedPromptDisplayName}
													{selectedPromptDisplayName && log.selected_prompt_version ? " · " : ""}
													{log.selected_prompt_version ? <>v{log.selected_prompt_version}</> : null}
												</span>
											</Link>
										}
									/>
								)}
								{log.number_of_retries > 0 && (
									<LogEntryDetailsView className="w-full" label={t("logs.detail.numberOfRetries")} value={log.number_of_retries} />
								)}
								{(log.team_ids?.length || log.team_id) && (
									<LogEntryDetailsView
										className="w-full"
										label={(log.team_ids?.length ?? 0) > 1 ? t("mcpLogs.detail.teams") : t("labels.team")}
										value={
											<span className="inline-flex flex-wrap gap-x-1">
												{(log.team_ids?.length
													? log.team_ids.map((id, i) => ({ id, name: log.team_names?.[i] || id }))
													: [{ id: log.team_id!, name: log.team_name || log.team_id! }]
												).map((t, i, arr) => (
													<Link
														key={t.id}
														to="/workspace/logs"
														search={(prev) => ({ ...prev, offset: 0, selected_log: "", team_ids: [t.id] })}
														className="text-blue-600 hover:underline dark:text-blue-400"
														data-testid={`logdetails-team-link-${t.id}`}
													>
														{t.name}
														{i < arr.length - 1 ? "," : ""}
													</Link>
												))}
											</span>
										}
									/>
								)}
								{(log.customer_ids?.length || log.customer_id) && (
									<LogEntryDetailsView
										className="w-full"
										label={(log.customer_ids?.length ?? 0) > 1 ? t("mcpLogs.detail.customers") : t("labels.customer")}
										value={
											<span className="inline-flex flex-wrap gap-x-1">
												{(log.customer_ids?.length
													? log.customer_ids.map((id, i) => ({ id, name: log.customer_names?.[i] || id }))
													: [{ id: log.customer_id!, name: log.customer_name || log.customer_id! }]
												).map((c, i, arr) => (
													<Link
														key={c.id}
														to="/workspace/logs"
														search={(prev) => ({ ...prev, offset: 0, selected_log: "", customer_ids: [c.id] })}
														className="text-blue-600 hover:underline dark:text-blue-400"
														data-testid={`logdetails-customer-link-${c.id}`}
													>
														{c.name}
														{i < arr.length - 1 ? "," : ""}
													</Link>
												))}
											</span>
										}
									/>
								)}
								{(log.business_unit_ids?.length || log.business_unit_id) && (
									<LogEntryDetailsView
										className="w-full"
										label={(log.business_unit_ids?.length ?? 0) > 1 ? t("mcpLogs.detail.businessUnits") : t("labels.businessUnit")}
										value={
											<span className="inline-flex flex-wrap gap-x-1">
												{(log.business_unit_ids?.length
													? log.business_unit_ids.map((id, i) => ({ id, name: log.business_unit_names?.[i] || id }))
													: [{ id: log.business_unit_id!, name: log.business_unit_name || log.business_unit_id! }]
												).map((b, i, arr) => (
													<Link
														key={b.id}
														to="/workspace/logs"
														search={(prev) => ({ ...prev, offset: 0, selected_log: "", business_unit_ids: [b.id] })}
														className="text-blue-600 hover:underline dark:text-blue-400"
														data-testid={`logdetails-business-unit-link-${b.id}`}
													>
														{b.name}
														{i < arr.length - 1 ? "," : ""}
													</Link>
												))}
											</span>
										}
									/>
								)}
								{log.project_id && (
									<LogEntryDetailsView
										className="w-full"
										label={t("labels.project")}
										value={
											<Link
												to="/workspace/logs"
												search={(prev) => ({ ...prev, offset: 0, selected_log: "", project_ids: [log.project_id!] })}
												className="text-blue-600 hover:underline dark:text-blue-400"
												data-testid={`logdetails-project-link-${log.project_id}`}
											>
												{log.project_name || log.project_id}
											</Link>
										}
									/>
								)}
								{log.user_id && (
									<LogEntryDetailsView
										className="w-full"
										label={t("labels.user")}
										value={
											<Tooltip>
												<TooltipTrigger asChild>
													<Link
														to="/workspace/logs"
														search={(prev) => ({ ...prev, offset: 0, selected_log: "", user_ids: [log.user_id] })}
														className={`block max-w-full min-w-0 cursor-pointer truncate text-sm font-normal text-blue-600 underline-offset-2 hover:underline dark:text-blue-400${log.user_name ? "" : " font-mono"}`}
														data-testid="logdetails-user-link"
													>
														{log.user_name || log.user_id}
													</Link>
												</TooltipTrigger>
												<TooltipContent sideOffset={6}>{log.user_name ? log.user_id : t("logs.detail.filterByUser")}</TooltipContent>
											</Tooltip>
										}
									/>
								)}
								{log.user_email && (
									<LogEntryDetailsView
										className="w-full"
										label={t("labels.userEmail")}
										valueTooltip={log.user_email}
										value={<span data-testid="logdetails-user-email">{log.user_email}</span>}
									/>
								)}
								{log.fallback_index > 0 && (
									<LogEntryDetailsView className="w-full" label={t("logs.detail.fallbackIndex")} value={log.fallback_index} />
								)}
								{log.virtual_key && (
									<LogEntryDetailsView
										className="w-full"
										label={t("labels.virtualKey")}
										value={
											<Link
												to="/workspace/governance/virtual-keys"
												search={{ selected_vk: log.virtual_key.id }}
												className="text-blue-600 hover:underline dark:text-blue-400"
												data-testid="logdetails-virtual-key-link"
											>
												{log.virtual_key.name}
											</Link>
										}
									/>
								)}
								{log.routing_engines_used && log.routing_engines_used.length > 0 && (
									<LogEntryDetailsView
										className="w-full"
										label={t("logs.detail.routingEnginesUsed")}
										value={
											<div className="flex flex-wrap gap-2">
												{log.routing_engines_used.map((engine) => (
													<Badge
														key={engine}
														className={cn(
															"border-0 py-1 uppercase",
															RoutingEngineUsedColors[engine as keyof typeof RoutingEngineUsedColors] ?? "bg-gray-100 text-gray-800",
														)}
													>
														<div className="flex items-center gap-2">
															{RoutingEngineUsedIcons[engine as keyof typeof RoutingEngineUsedIcons]?.({ className: "h-3.5 w-3.5" })}
															<span>{getRoutingEngineLabel(engine, t)}</span>{" "}
														</div>
													</Badge>
												))}
											</div>
										}
									/>
								)}
								{log.routing_rule && (
									<LogEntryDetailsView
										className="w-full"
										label={t("labels.routingRule")}
										value={
											<Link
												to="/workspace/logs"
												search={(prev) => ({ ...prev, offset: 0, selected_log: "", routing_rule_ids: [log.routing_rule!.id] })}
												className="text-blue-600 hover:underline dark:text-blue-400"
												data-testid="logdetails-routing-rule-link"
											>
												{log.routing_rule.name}
											</Link>
										}
									/>
								)}
								{log.model_router_id && (
									<LogEntryDetailsView
										className="w-full"
										label={t("labels.modelRouter")}
										value={
											<Link
												to="/workspace/logs"
												search={(prev) => ({ ...prev, offset: 0, selected_log: "", model_router_ids: [log.model_router_id!] })}
												className="text-blue-600 hover:underline dark:text-blue-400"
												data-testid="logdetails-model-router-link"
											>
												{log.model_router_name || log.model_router_id}
											</Link>
										}
									/>
								)}
								{complexityRouting.tier && (
									<LogEntryDetailsView
										className="w-full"
										label={t("logs.detail.complexityTier")}
										value={
											<Badge
												className={cn(
													"border-0 py-1 uppercase",
													ComplexityTierColors[complexityRouting.tier as keyof typeof ComplexityTierColors] ?? "bg-gray-100 text-gray-800",
												)}
												data-testid="logdetails-complexity-tier-badge"
											>
												{complexityRouting.tier}
											</Badge>
										}
									/>
								)}
								{complexityRouting.mechanism && (
									<LogEntryDetailsView
										className="w-full"
										label={t("logs.detail.complexityMechanism")}
										value={COMPLEXITY_MECHANISM_LABELS[complexityRouting.mechanism] ?? complexityRouting.mechanism}
									/>
								)}
								{complexityRouting.score !== undefined && (
									<LogEntryDetailsView
										className="w-full"
										label={t("logs.detail.complexityScore")}
										value={complexityRouting.score.toFixed(2)}
									/>
								)}
								{(log.params as any)?.audio && (
									<>
										{(log.params as any).audio.format && (
											<LogEntryDetailsView
												className="w-full"
												label={t("logs.detail.audioFormat")}
												value={(log.params as any).audio.format}
											/>
										)}
										{(log.params as any).audio.voice && (
											<LogEntryDetailsView className="w-full" label={t("logs.detail.audioVoice")} value={(log.params as any).audio.voice} />
										)}
									</>
								)}
								{isRealtimeTurn && (
									<>
										{log.metadata?.realtime_session_id && (
											<LogEntryDetailsView
												className="w-full"
												label={t("logs.detail.realtimeSession")}
												value={
													<span className="flex items-center gap-1">
														<code className="font-mono text-xs">{log.metadata.realtime_session_id}</code>
														<CopyInlineButton
															text={String(log.metadata.realtime_session_id)}
															testId="logdetails-copy-realtime-session-id-button"
														/>
													</span>
												}
											/>
										)}
										{log.metadata?.provider_session_id && (
											<LogEntryDetailsView
												className="w-full"
												label={t("logs.detail.providerSession")}
												value={
													<span className="flex items-center gap-1">
														<code className="font-mono text-xs">{log.metadata.provider_session_id}</code>
														<CopyInlineButton
															text={String(log.metadata.provider_session_id)}
															testId="logdetails-copy-provider-session-id-button"
														/>
													</span>
												}
											/>
										)}
										{log.metadata?.realtime_transport && (
											<LogEntryDetailsView
												className="w-full"
												label={t("logs.detail.transport")}
												value={formatRealtimeTransport(log.metadata.realtime_transport)}
											/>
										)}
										{log.metadata?.realtime_voice && (
											<LogEntryDetailsView className="w-full" label={t("logs.detail.voice")} value={String(log.metadata.realtime_voice)} />
										)}
										{log.metadata?.realtime_source && (
											<LogEntryDetailsView
												className="w-full"
												label={t("logs.detail.turnSource")}
												value={formatRealtimeSource(log.metadata.realtime_source)}
											/>
										)}
										{log.metadata?.realtime_event_type && (
											<LogEntryDetailsView
												className="w-full"
												label={t("logs.detail.triggerEvent")}
												value={<code className="font-mono text-xs">{log.metadata.realtime_event_type}</code>}
											/>
										)}
									</>
								)}
								{passthroughParams && (
									<>
										{passthroughParams.method && (
											<LogEntryDetailsView className="w-full" label={t("logs.detail.method")} value={passthroughParams.method} />
										)}
										{passthroughParams.path && (
											<LogEntryDetailsView className="w-full" label={t("logs.detail.path")} value={passthroughParams.path} />
										)}
										{passthroughParams.raw_query && (
											<LogEntryDetailsView className="w-full" label={t("logs.detail.query")} value={passthroughParams.raw_query} />
										)}
										{(passthroughParams.status_code ?? 0) !== 0 && (
											<LogEntryDetailsView className="w-full" label={t("logs.detail.statusCode")} value={passthroughParams.status_code} />
										)}
										{passthroughParams.parsed_type && (
											<LogEntryDetailsView
												className="w-full"
												label={t("logs.detail.parsedAs")}
												value={getRequestTypeLabel(passthroughParams.parsed_type, t)}
											/>
										)}
										{passthroughParams.base_provider && (
											<LogEntryDetailsView className="w-full" label={t("logs.detail.wireFormat")} value={passthroughParams.base_provider} />
										)}
									</>
								)}
								{modelParams &&
									Object.keys(modelParams).length > 0 &&
									Object.entries(modelParams)
										.filter(([key]) => key !== "tools" && key !== "instructions" && key !== "audio")
										.filter(([_, value]) => typeof value === "boolean" || typeof value === "number" || typeof value === "string")
										.map(([key, value]) => <LogEntryDetailsView key={key} className="w-full" label={key} value={value} />)}
							</div>
						</div>
						{log.status === "success" && !isContainer && !isPassthrough && (
							<>
								<DottedSeparator />
								<div className="space-y-4">
									<BlockHeader title={t("labels.tokens")} />
									<div className="grid w-full grid-cols-1 items-center justify-between gap-4 md:grid-cols-3">
										<LogEntryDetailsView
											className="w-full"
											label={t("logs.detail.inputTokens")}
											value={log.token_usage?.prompt_tokens || "-"}
											tooltip={getInputTokensTooltip(log.token_usage)}
										/>
										<LogEntryDetailsView
											className="w-full"
											label={t("logs.detail.outputTokens")}
											value={log.token_usage?.completion_tokens || "-"}
										/>
										<LogEntryDetailsView
											className="w-full"
											label={t("logs.stats.totalTokens")}
											value={log.token_usage?.total_tokens || "-"}
										/>
										{(log.cost_breakdown?.input_cost ?? 0) > 0 && (
											<LogEntryDetailsView
												className="w-full"
												label={t("logs.detail.inputCost")}
												value={formatCostPrecise(log.cost_breakdown?.input_cost)}
												tooltip={getCostDetailsTooltip(log.cost_breakdown?.input_cost_details, INPUT_COST_LABELS)}
											/>
										)}
										{(log.cost_breakdown?.output_cost ?? 0) > 0 && (
											<LogEntryDetailsView
												className="w-full"
												label={t("logs.detail.outputCost")}
												value={formatCostPrecise(log.cost_breakdown?.output_cost)}
												tooltip={getCostDetailsTooltip(log.cost_breakdown?.output_cost_details, OUTPUT_COST_LABELS)}
											/>
										)}
										{(log.cost_breakdown?.total_cost ?? log.cost ?? 0) > 0 && (
											<LogEntryDetailsView
												className="w-full"
												label={t("logs.stats.totalCost")}
												value={formatCostPrecise(log.cost_breakdown?.total_cost ?? log.cost)}
											/>
										)}
										{/* An async job settles onto a child row, so the request that started it
									    has no cost of its own. Without this the detail view of a video
									    generation reads as free while the list beside it shows the spend. */}
										{log.cost == null && (log.children_cost ?? 0) > 0 && (
											<LogEntryDetailsView className="w-full" label={t("logs.settledCost")} value={formatCostPrecise(log.children_cost)} />
										)}
										{/* Additional cost (guardrail / semantic cache / routing / MCP) on its own row below. */}
										{(log.cost_breakdown?.additional_cost ?? 0) > 0 && (
											<LogEntryDetailsView
												className="w-full md:col-start-1"
												label={t("logs.detail.additionalCost")}
												value={formatCostPrecise(log.cost_breakdown?.additional_cost)}
											/>
										)}
										{judgeGuardrailCost + externalGuardrailCost > 0 && (
											<LogEntryDetailsView
												className="w-full"
												label={t("logs.detail.guardrailCost")}
												value={formatCostPrecise(judgeGuardrailCost + externalGuardrailCost)}
												tooltip={
													externalGuardrailCost > 0
														? t("logs.detail.externalGuardrailCostNote", { cost: formatCostPrecise(externalGuardrailCost) })
														: undefined
												}
											/>
										)}
										{(log.cost_breakdown?.additional_cost_details?.semantic_cache_cost ?? 0) > 0 && (
											<LogEntryDetailsView
												className="w-full"
												label={t("logs.detail.semanticCacheCost")}
												value={formatCostPrecise(log.cost_breakdown?.additional_cost_details?.semantic_cache_cost)}
											/>
										)}
										{(log.cost_breakdown?.additional_cost_details?.mcp_cost ?? 0) > 0 && (
											<LogEntryDetailsView
												className="w-full"
												label={t("dashboard.charts.mcpCost")}
												value={formatCostPrecise(log.cost_breakdown?.additional_cost_details?.mcp_cost)}
											/>
										)}
										{(log.cost_breakdown?.additional_cost_details?.routing_cost ?? 0) > 0 && (
											<LogEntryDetailsView
												className="w-full"
												label={t("logs.detail.routingCost")}
												value={formatCostPrecise(log.cost_breakdown?.additional_cost_details?.routing_cost)}
											/>
										)}
										{isRealtimeTurn && (
											<>
												<LogEntryDetailsView
													className="w-full"
													label={t("logs.detail.inputTextTokens")}
													value={(log.token_usage?.prompt_tokens ?? 0) - (log.token_usage?.prompt_tokens_details?.audio_tokens ?? 0)}
												/>
												<LogEntryDetailsView
													className="w-full"
													label={t("logs.detail.inputAudioTokens")}
													value={log.token_usage?.prompt_tokens_details?.audio_tokens ?? 0}
												/>
												<LogEntryDetailsView
													className="w-full"
													label={t("logs.detail.outputTextTokens")}
													value={
														(log.token_usage?.completion_tokens ?? 0) -
														(log.token_usage?.completion_tokens_details?.audio_tokens ?? 0) -
														(log.token_usage?.completion_tokens_details?.reasoning_tokens ?? 0)
													}
												/>
												<LogEntryDetailsView
													className="w-full"
													label={t("logs.detail.outputAudioTokens")}
													value={log.token_usage?.completion_tokens_details?.audio_tokens ?? 0}
												/>
												{(log.token_usage?.completion_tokens_details?.reasoning_tokens ?? 0) > 0 && (
													<LogEntryDetailsView
														className="w-full"
														label={t("logs.detail.reasoningTokens")}
														value={log.token_usage?.completion_tokens_details?.reasoning_tokens ?? 0}
													/>
												)}
											</>
										)}
										{!isRealtimeTurn && log.token_usage?.prompt_tokens_details && (
											<>
												{log.token_usage.prompt_tokens_details.cached_read_tokens && (
													<LogEntryDetailsView
														className="w-full"
														label={t("logs.detail.cacheReadTokens")}
														value={log.token_usage.prompt_tokens_details.cached_read_tokens ?? 0}
													/>
												)}
												{log.token_usage.prompt_tokens_details.cached_write_tokens && (
													<LogEntryDetailsView
														className="w-full"
														label={t("logs.detail.cacheWriteTokens")}
														value={log.token_usage.prompt_tokens_details.cached_write_tokens ?? 0}
													/>
												)}
												{log.token_usage.prompt_tokens_details.audio_tokens && (
													<LogEntryDetailsView
														className="w-full"
														label={t("logs.detail.inputAudioTokens")}
														value={log.token_usage.prompt_tokens_details.audio_tokens || "-"}
													/>
												)}
											</>
										)}
										{!isRealtimeTurn && log.token_usage?.completion_tokens_details && (
											<>
												{log.token_usage.completion_tokens_details.reasoning_tokens && (
													<LogEntryDetailsView
														className="w-full"
														label={t("logs.detail.reasoningTokens")}
														value={log.token_usage.completion_tokens_details.reasoning_tokens || "-"}
													/>
												)}
												{log.token_usage.completion_tokens_details.audio_tokens && (
													<LogEntryDetailsView
														className="w-full"
														label={t("logs.detail.outputAudioTokens")}
														value={log.token_usage.completion_tokens_details.audio_tokens || "-"}
													/>
												)}
												{log.token_usage.completion_tokens_details.accepted_prediction_tokens && (
													<LogEntryDetailsView
														className="w-full"
														label={t("logs.detail.acceptedPredictionTokens")}
														value={log.token_usage.completion_tokens_details.accepted_prediction_tokens || "-"}
													/>
												)}
												{log.token_usage.completion_tokens_details.rejected_prediction_tokens && (
													<LogEntryDetailsView
														className="w-full"
														label={t("logs.detail.rejectedPredictionTokens")}
														value={log.token_usage.completion_tokens_details.rejected_prediction_tokens || "-"}
													/>
												)}
											</>
										)}
									</div>
								</div>
								{(() => {
									const params = log.params as any;
									const reasoning = params?.reasoning;
									if (!reasoning || typeof reasoning !== "object" || Object.keys(reasoning).length === 0) {
										return null;
									}
									return (
										<>
											<DottedSeparator />
											<div className="space-y-4">
												<BlockHeader title={t("logs.detail.reasoningParameters")} />
												<div className="grid w-full grid-cols-1 items-center justify-between gap-4 md:grid-cols-3">
													{reasoning.effort && (
														<LogEntryDetailsView
															className="w-full"
															label={t("logs.detail.effort")}
															value={
																<Badge variant="secondary" className="uppercase">
																	{reasoning.effort}
																</Badge>
															}
														/>
													)}
													{reasoning.summary && (
														<LogEntryDetailsView
															className="w-full"
															label={t("logs.detail.summary")}
															value={
																<Badge variant="secondary" className="uppercase">
																	{reasoning.summary}
																</Badge>
															}
														/>
													)}
													{reasoning.generate_summary && (
														<LogEntryDetailsView
															className="w-full"
															label={t("logs.detail.generateSummary")}
															value={
																<Badge variant="secondary" className="uppercase">
																	{reasoning.generate_summary}
																</Badge>
															}
														/>
													)}
													{reasoning.max_tokens != null && (
														<LogEntryDetailsView className="w-full" label={t("logs.detail.maxTokens")} value={reasoning.max_tokens} />
													)}
												</div>
											</div>
										</>
									);
								})()}
								{batchDebug && (
									<>
										<DottedSeparator />
										<div className="space-y-4">
											<BlockHeader title={t("logs.detail.batchDetails")} />
											{batchDebug.batch_id && (
												<LogEntryDetailsView
													className="w-full"
													label={t("logs.detail.batchID")}
													value={
														<span className="flex items-center gap-1">
															<code className="font-mono text-xs">{batchDebug.batch_id}</code>
															<CopyInlineButton text={batchDebug.batch_id} testId="logdetails-copy-batch-id-button" />
														</span>
													}
												/>
											)}
											{(batchDebug.request_counts || batchDebug.accounting?.cost != null) && (
												<div className="grid w-full grid-cols-1 items-start justify-between gap-4 md:grid-cols-3">
													{batchDebug.request_counts && (
														<>
															<LogEntryDetailsView
																className="w-full"
																label={t("logs.stats.totalRequests")}
																value={String(batchDebug.request_counts.total)}
															/>
															{batchRequestStates(batchDebug.request_counts).map(([label, count]) => (
																<LogEntryDetailsView key={label} className="w-full" label={t(label)} value={String(count)} />
															))}
														</>
													)}
													{batchDebug.accounting?.cost != null && (
														<LogEntryDetailsView
															className="w-full"
															label={t("logs.detail.batchCost")}
															value={formatCost(batchDebug.accounting.cost)}
														/>
													)}
												</div>
											)}
										</div>
									</>
								)}

								{videoDebug && (
									<>
										<DottedSeparator />
										<div className="space-y-4">
											<BlockHeader title={t("logs.detail.videoDetails")} />
											{videoDebug.video_id && (
												<LogEntryDetailsView
													className="w-full"
													label={t("logs.detail.videoId")}
													value={
														<span className="flex items-center gap-1">
															<code className="font-mono text-xs">{videoDebug.video_id}</code>
															<CopyInlineButton text={videoDebug.video_id} testId="logdetails-copy-video-id-button" />
														</span>
													}
												/>
											)}
											{videoAccounting && (
												<div className="grid w-full grid-cols-1 items-start justify-between gap-4 md:grid-cols-3">
													{videoAccounting.seconds != null && (
														<LogEntryDetailsView
															className="w-full"
															label={t("logs.detail.billedSeconds")}
															value={String(videoAccounting.seconds)}
														/>
													)}
													{videoAccounting.size && (
														<LogEntryDetailsView className="w-full" label={t("logs.detail.resolution")} value={videoAccounting.size} />
													)}
													{videoAccounting.output_count != null && (
														<LogEntryDetailsView
															className="w-full"
															label={t("logs.detail.clipsBilled")}
															value={String(videoAccounting.output_count)}
														/>
													)}
												</div>
											)}
											{videoAccounting?.incomplete && <p className="text-muted-foreground text-xs">{t("logs.detail.incompletePricing")}</p>}
										</div>
									</>
								)}

								{log.cache_debug && (
									<>
										<DottedSeparator />
										<div className="space-y-4">
											<BlockHeader
												title={log.cache_debug.cache_hit ? t("logs.detail.cachingDetailsHit") : t("logs.detail.cachingDetailsMiss")}
											/>
											<div className="grid w-full grid-cols-1 items-center justify-between gap-4 md:grid-cols-3">
												{log.cache_debug.cache_hit ? (
													<>
														<LogEntryDetailsView
															className="w-full"
															label={t("logs.detail.cacheType")}
															value={
																<Badge variant="secondary" className="uppercase">
																	{log.cache_debug.hit_type}
																</Badge>
															}
														/>
														{log.cache_debug.hit_type === "semantic" && (
															<>
																{log.cache_debug.provider_used && (
																	<LogEntryDetailsView
																		className="w-full"
																		label={t("logs.detail.embeddingProvider")}
																		value={
																			<Badge variant="secondary" className="uppercase">
																				{log.cache_debug.provider_used}
																			</Badge>
																		}
																	/>
																)}
																{log.cache_debug.model_used && (
																	<LogEntryDetailsView
																		className="w-full"
																		label={t("logs.detail.embeddingModel")}
																		value={log.cache_debug.model_used}
																	/>
																)}
																{log.cache_debug.threshold && (
																	<LogEntryDetailsView
																		className="w-full"
																		label={t("logs.detail.threshold")}
																		value={log.cache_debug.threshold || "-"}
																	/>
																)}
																{log.cache_debug.similarity && (
																	<LogEntryDetailsView
																		className="w-full"
																		label={t("logs.detail.similarityScore")}
																		value={log.cache_debug.similarity?.toFixed(2) || "-"}
																	/>
																)}
																{log.cache_debug.input_tokens && (
																	<LogEntryDetailsView
																		className="w-full"
																		label={t("logs.detail.embeddingInputTokens")}
																		value={log.cache_debug.input_tokens}
																	/>
																)}
															</>
														)}
													</>
												) : (
													<>
														{log.cache_debug.provider_used && (
															<LogEntryDetailsView
																className="w-full"
																label={t("logs.detail.embeddingProvider")}
																value={
																	<Badge variant="secondary" className="uppercase">
																		{log.cache_debug.provider_used}
																	</Badge>
																}
															/>
														)}
														{log.cache_debug.model_used && (
															<LogEntryDetailsView
																className="w-full"
																label={t("logs.detail.embeddingModel")}
																value={log.cache_debug.model_used}
															/>
														)}
														{log.cache_debug.input_tokens && (
															<LogEntryDetailsView
																className="w-full"
																label={t("logs.detail.embeddingInputTokens")}
																value={log.cache_debug.input_tokens}
															/>
														)}
													</>
												)}
											</div>
										</div>
									</>
								)}
							</>
						)}
						{!isContainer &&
							!isPassthrough &&
							((log.guardrail_debug?.interventions?.length ?? 0) > 0 || (log.guardrail_debug?.detections?.length ?? 0) > 0) && (
								<>
									<DottedSeparator />
									<div className="space-y-4">
										<BlockHeader title={t("logs.detail.guardrailMatches")} />
										<div className="space-y-4">
											{[
												...(log.guardrail_debug?.interventions ?? []).map((match) => ({
													match,
													action: guardrailMatchAction(match, true),
												})),
												...(log.guardrail_debug?.detections ?? []).map((match) => ({ match, action: guardrailMatchAction(match, false) })),
											].map(({ match, action }, index) => (
												<div
													key={`${action}-${match.rule_id ?? match.rule_name ?? "guardrail"}-${index}`}
													className={cn("grid w-full grid-cols-1 gap-4 md:grid-cols-3", index > 0 && "border-border border-t pt-4")}
												>
													<LogEntryDetailsView
														className="w-full"
														label={t("logs.detail.action")}
														value={
															<Badge variant={GUARDRAIL_MATCH_ACTION_BADGE[action]} title={guardrailMatchActionHint(match, action)}>
																{t(`logs.detail.guardrailActions.${action}`, { defaultValue: GUARDRAIL_MATCH_ACTION_LABEL[action] })}
															</Badge>
														}
													/>
													{match.rule_name && (
														<LogEntryDetailsView className="w-full" label={t("logs.detail.rule")} value={match.rule_name} />
													)}
													{match.phase && (
														<LogEntryDetailsView
															className="w-full"
															label={t("logs.detail.phase")}
															value={
																<Badge variant="secondary" className="uppercase">
																	{match.phase}
																</Badge>
															}
														/>
													)}
													{match.guardrail_name && (
														<LogEntryDetailsView className="w-full" label={t("logs.detail.guardrail")} value={match.guardrail_name} />
													)}
													{match.guardrail_provider && (
														<LogEntryDetailsView
															className="w-full"
															label={t("logs.detail.guardrailProvider")}
															value={match.guardrail_provider}
														/>
													)}
													{match.assessments && match.assessments.length > 0 && (
														<LogEntryDetailsView
															className="w-full md:col-span-3"
															label={t("logs.detail.assessments")}
															value={match.assessments.join("; ")}
														/>
													)}
													{match.reason && (
														<LogEntryDetailsView className="w-full md:col-span-3" label={t("logs.detail.reason")} value={match.reason} />
													)}
												</div>
											))}
										</div>
									</div>
								</>
							)}
						{!isContainer && !isPassthrough && log.guardrail_debug?.judge_calls && log.guardrail_debug.judge_calls.length > 0 && (
							<>
								<DottedSeparator />
								<div className="space-y-4">
									<BlockHeader title={t("logs.detail.guardrailDetails")} />
									<div className="space-y-4">
										{log.guardrail_debug.judge_calls.map((call, index) => (
											<div
												key={`${call.rule_id ?? call.rule_name ?? "guardrail"}-${call.guardrail_name ?? "judge"}-${index}`}
												className={cn("grid w-full grid-cols-1 gap-4 md:grid-cols-3", index > 0 && "border-border border-t pt-4")}
											>
												{call.rule_name && <LogEntryDetailsView className="w-full" label={t("logs.detail.rule")} value={call.rule_name} />}
												{call.phase && (
													<LogEntryDetailsView
														className="w-full"
														label={t("logs.detail.phase")}
														value={
															<Badge variant="secondary" className="uppercase">
																{call.phase}
															</Badge>
														}
													/>
												)}
												{call.action && (
													<LogEntryDetailsView
														className="w-full"
														label={t("logs.detail.action")}
														value={
															<Badge variant={call.action === "GUARDRAIL_INTERVENED" ? "destructive" : "success"}>
																{call.action === "GUARDRAIL_INTERVENED"
																	? t("logs.detail.guardrailActions.blocked")
																	: t("logs.detail.guardrailActions.allowed")}
															</Badge>
														}
													/>
												)}
												{call.guardrail_name && (
													<LogEntryDetailsView className="w-full" label={t("logs.detail.guardrail")} value={call.guardrail_name} />
												)}
												{call.guardrail_provider && (
													<LogEntryDetailsView
														className="w-full"
														label={t("logs.detail.guardrailProvider")}
														value={call.guardrail_provider}
													/>
												)}
												{call.judge_provider && (
													<LogEntryDetailsView
														className="w-full"
														label={t("logs.detail.judgeProvider")}
														value={
															<Badge variant="secondary" className="uppercase">
																{call.judge_provider}
															</Badge>
														}
													/>
												)}
												{call.judge_model && (
													<LogEntryDetailsView className="w-full" label={t("logs.detail.judgeModel")} value={call.judge_model} />
												)}
												{/* External guardrail services bill in usage units, not tokens. */}
												{(!isExternalGuardrailCall(call) || (call.total_tokens ?? 0) > 0) && (
													<>
														<LogEntryDetailsView className="w-full" label={t("logs.detail.promptTokens")} value={call.prompt_tokens ?? 0} />
														<LogEntryDetailsView
															className="w-full"
															label={t("labels.completionTokens")}
															value={call.completion_tokens ?? 0}
														/>
														<LogEntryDetailsView className="w-full" label={t("logs.stats.totalTokens")} value={call.total_tokens ?? 0} />
													</>
												)}
												{isExternalGuardrailCall(call) && (
													<>
														<LogEntryDetailsView
															className="w-full"
															label={t("logs.detail.estimatedCost")}
															value={formatCostPrecise(call.estimated_cost)}
															tooltip={t("logs.detail.estimatedCostTooltip")}
														/>
														<LogEntryDetailsView
															className="w-full md:col-span-3"
															label={t("logs.detail.usageUnits")}
															value={formatGuardrailUsageUnits(call.usage_units)}
														/>
													</>
												)}
												{call.reason && (
													<LogEntryDetailsView className="w-full md:col-span-3" label={t("logs.detail.reason")} value={call.reason} />
												)}
											</div>
										))}
									</div>
								</div>
							</>
						)}
						{!isContainer && !isPassthrough && log.routing_metadata?.calls && log.routing_metadata.calls.length > 0 && (
							<>
								<DottedSeparator />
								<div className="space-y-4">
									<BlockHeader title={t("logs.detail.routingClassificationDetails")} />
									<div className="space-y-4">
										{log.routing_metadata.calls.map((call, index) => (
											<div
												key={`${call.provider_used ?? "routing"}-${call.model_used ?? "call"}-${index}`}
												className={cn("grid w-full grid-cols-1 gap-4 md:grid-cols-3", index > 0 && "border-border border-t pt-4")}
											>
												<LogEntryDetailsView
													className="w-full"
													label={t("logs.detail.mechanism")}
													value={
														<Badge variant="secondary" className="uppercase">
															{call.request_type === "decisions"
																? t("logs.detail.decisionModelClassification")
																: call.output_tokens != null
																	? t("logs.detail.llmClassification")
																	: t("logs.detail.embedding")}
														</Badge>
													}
												/>
												{call.provider_used && (
													<LogEntryDetailsView
														className="w-full"
														label={t("labels.provider")}
														value={
															<Badge variant="secondary" className="uppercase">
																{call.provider_used}
															</Badge>
														}
													/>
												)}
												{call.model_used && <LogEntryDetailsView className="w-full" label={t("labels.model")} value={call.model_used} />}
												<LogEntryDetailsView className="w-full" label={t("logs.detail.inputTokens")} value={call.input_tokens ?? 0} />
												{call.output_tokens != null && (
													<LogEntryDetailsView className="w-full" label={t("logs.detail.outputTokens")} value={call.output_tokens} />
												)}
											</div>
										))}
									</div>
								</div>
							</>
						)}
						{!isContainer && log.safeguards && hasSafeguardsDetail(log.safeguards) && (
							<>
								<DottedSeparator />
								<div className="space-y-4" data-testid="logdetails-safeguards">
									<BlockHeader title={t("logs.detail.safeguards")} />
									<SafeguardsDetail safeguards={log.safeguards} toolNames={safeguardToolNames(log)} />
								</div>
							</>
						)}
						{!isContainer &&
							!isPassthrough &&
							log.metadata &&
							Object.keys(log.metadata).some((k) => isShownMetadataKey(k, isRealtimeTurn)) && (
								<>
									<DottedSeparator />
									<div className="space-y-4">
										<BlockHeader title={t("mcpLogs.detail.metadata")} />
										<div className="grid w-full grid-cols-1 items-start justify-between gap-4 md:grid-cols-3">
											{Object.entries(log.metadata)
												.filter(([key]) => isShownMetadataKey(key, isRealtimeTurn))
												.map(([key, value]) => (
													<LogEntryDetailsView
														key={key}
														className="w-full"
														label={key}
														value={value == null ? "-" : typeof value === "object" ? JSON.stringify(value) : String(value)}
													/>
												))}
										</div>
									</div>
								</>
							)}
					</div>
				</details>
				<Tabs key={log.id} value={activeTab} onValueChange={setTabParam} className="gap-2">
					<TabsList className="bg-muted/60 h-10 w-fit">
						{showBatchDetailsTab && (
							<TabsTrigger value="details" className="px-3">
								{t("logs.detail.details")}
								{batchInlineRequests.length + batchResultItems.length ? (
									<span className="bg-background text-muted-foreground ml-1.5 rounded-sm border px-2 py-0.5 text-[10px] tabular-nums">
										{batchInlineRequests.length + batchResultItems.length}
									</span>
								) : null}
							</TabsTrigger>
						)}
						{showTabs && !isBatch && (
							<TabsTrigger value="messages" className="px-3">
								{t("logs.detail.messages")}
								{log.input_history?.length ? (
									<span className="bg-background text-muted-foreground ml-1.5 rounded-sm border px-2 py-0.5 text-[10px] tabular-nums">
										{log.input_history.length + (log.output_message ? 1 : 0)}
									</span>
								) : null}
							</TabsTrigger>
						)}

						{showTabs && showToolsTab && (
							<TabsTrigger value="tools" className="px-3">
								{t("logs.detail.tools")}
								{declaredTools.length ? (
									<span className="bg-background text-muted-foreground ml-1.5 rounded-sm border px-2 py-0.5 text-[10px] tabular-nums">
										{declaredTools.length}
									</span>
								) : null}
							</TabsTrigger>
						)}
						{showTabs && (
							<TabsTrigger value="routing" className="px-3">
								{t("logs.detail.routing")}
								{log.routing_engine_logs ? (
									<span className="bg-background text-muted-foreground ml-1.5 rounded-sm border px-2 py-0.5 text-[10px] tabular-nums">
										{log.routing_engine_logs.split("\n").filter(Boolean).length}
									</span>
								) : null}
							</TabsTrigger>
						)}
						<TabsTrigger value="plugins" className="px-3">
							{t("mcpLogs.pluginLogs")}
							{pluginLogCount > 0 ? (
								<span className="bg-background text-muted-foreground ml-1.5 rounded-sm border px-2 py-0.5 text-[10px] tabular-nums">
									{pluginLogCount}
								</span>
							) : null}
						</TabsTrigger>
						{showRawTab && (
							<TabsTrigger value="raw" className="px-3">
								{/* A passthrough row's tab holds the bodies exactly as they crossed the wire, not Bifrost's JSON. */}
								{isPassthrough ? t("logs.detail.originalPayload") : t("logs.detail.rawJSON")}
							</TabsTrigger>
						)}
					</TabsList>

					{showBatchDetailsTab && (
						<TabsContent value="details" className="space-y-4">
							{(batchId || batchStatus || (batchInlineRequests.length === 0 && batchInputFileId)) && (
								<div className="bg-card space-y-4 rounded-sm border p-5">
									{batchId && (
										<LogEntryDetailsView
											label={t("logs.detail.batchID")}
											value={
												<span className="flex items-center gap-1">
													<code className="font-mono text-xs">{batchId}</code>
													<CopyInlineButton text={batchId} testId="logdetails-details-copy-batch-id-button" />
												</span>
											}
										/>
									)}
									{batchInlineRequests.length === 0 && batchInputFileId && (
										<LogEntryDetailsView
											label={t("logs.detail.inputFileID")}
											value={
												<span className="flex items-center gap-1">
													<code className="font-mono text-xs">{batchInputFileId}</code>
													<CopyInlineButton text={batchInputFileId} testId="logdetails-copy-input-file-id-button" />
												</span>
											}
										/>
									)}
									{batchStatus && (
										<LogEntryDetailsView
											label={t("filters.status")}
											value={
												<Badge
													variant="outline"
													className={cn(
														"rounded-sm px-2 py-0.5 font-medium uppercase",
														batchStatusBadgeStyles[batchStatus] ?? batchStatusBadgeDefault,
													)}
												>
													{batchStatus.replace(/_/g, " ")}
												</Badge>
											}
										/>
									)}
								</div>
							)}
							<div className="bg-card rounded-sm border">
								{batchInlineRequests.length > 0 ? (
									<div className="px-5 pt-5 pb-2">
										<div className="text-muted-foreground mb-1 text-[10.5px] font-semibold tracking-wider uppercase">
											{t("logs.detail.batchRequestsCount", { count: batchInlineRequests.length })}
										</div>
										<Accordion type="multiple" className="w-full">
											{batchInlineRequests.map((request, index) => (
												<AccordionItem key={`${request.customId}-${index}`} value={`${request.customId}-${index}`}>
													<AccordionTrigger className="text-[13px]">
														<span className="flex items-center gap-2">
															<code className="font-mono text-xs">{request.customId}</code>
															{request.model && (
																<Badge variant="secondary" className="rounded-sm px-1.5 py-0 text-[10.5px] font-normal">
																	{request.model}
																</Badge>
															)}
															<span className="text-muted-foreground text-[11px]">
																{t("logs.detail.messageCount", { count: request.messages.length })}
															</span>
														</span>
													</AccordionTrigger>
													<AccordionContent className="space-y-3 pb-2">
														{request.messages.map((message: any, msgIndex: number) => {
															const role = ((message?.role as string) || "user") as MessageRole;
															const text = extractMessageText(message);
															return (
																<MessageRow key={msgIndex} role={role} last={msgIndex === request.messages.length - 1}>
																	{text ? (
																		<CollapsibleCode text={text} preview={3} mono={false} />
																	) : (
																		<span className="text-muted-foreground text-xs">{t("logs.detail.emptyMessage")}</span>
																	)}
																</MessageRow>
															);
														})}
													</AccordionContent>
												</AccordionItem>
											))}
										</Accordion>
									</div>
								) : batchResultItems.length > 0 ? (
									<div className="px-5 pt-5 pb-2">
										<div className="text-muted-foreground mb-1 text-[10.5px] font-semibold tracking-wider uppercase">
											{t("logs.detail.batchResultsCount", { count: batchResultItems.length })}
										</div>
										<Accordion type="multiple" className="w-full">
											{batchResultItems.map((result, index) => (
												<AccordionItem key={`${result.customId}-${index}`} value={`${result.customId}-${index}`}>
													<AccordionTrigger className="text-[13px]">
														<span className="flex items-center gap-2">
															<code className="font-mono text-xs">{result.customId}</code>
															{result.model && (
																<Badge variant="secondary" className="rounded-sm px-1.5 py-0 text-[10.5px] font-normal">
																	{result.model}
																</Badge>
															)}
															{result.errorMessage && (
																<span className="text-[11px] text-red-600 dark:text-red-400">{t("logs.stats.failed")}</span>
															)}
														</span>
													</AccordionTrigger>
													<AccordionContent className="space-y-3 pb-2">
														{result.errorMessage ? (
															<div className="rounded-sm border border-red-200 bg-red-50/70 p-3 text-[12.5px] text-red-700 dark:border-red-900 dark:bg-red-950/30 dark:text-red-400">
																{result.errorMessage}
															</div>
														) : result.message ? (
															(() => {
																const role = ((result.message?.role as string) || "assistant") as MessageRole;
																const text = extractMessageText(result.message);
																return (
																	<MessageRow role={role} last>
																		{text ? (
																			<CollapsibleCode text={text} preview={3} mono={false} />
																		) : (
																			<span className="text-muted-foreground text-xs">{t("logs.detail.emptyMessage")}</span>
																		)}
																	</MessageRow>
																);
															})()
														) : result.rawFallback ? (
															<div>
																<div className="text-muted-foreground mb-1 text-[10.5px]">
																	{t("logs.detail.unrecognizedResultShapeShowingTheRawResponseBody")}{" "}
																</div>
																<CollapsibleCode text={result.rawFallback} preview={5} lang="json" />
															</div>
														) : (
															<span className="text-muted-foreground text-xs">{t("logs.detail.emptyResult")}</span>
														)}
													</AccordionContent>
												</AccordionItem>
											))}
										</Accordion>
									</div>
								) : contentWithheld ? (
									<div data-testid="log-batch-content-withheld" className="text-muted-foreground p-5 text-center text-sm">
										{t("logs.detail.contentWithheldForYourRole")}
									</div>
								) : (
									<div className="text-muted-foreground p-5 text-center text-sm">
										{t("logs.detail.noBatchRequestOrResultDetailsWereCapturedFor")}
									</div>
								)}
							</div>
						</TabsContent>
					)}

					<TabsContent value="messages" className="space-y-4">
						{contentWithheld ? (
							<div
								data-testid="log-content-withheld"
								className="text-muted-foreground rounded-sm border border-dashed p-5 text-center text-sm"
							>
								{t("logs.detail.contentWithheldForYourRole")}
							</div>
						) : (
							log.content_hidden && (
								<div className="text-muted-foreground rounded-sm border border-dashed p-5 text-center text-sm">
									{t("logs.detail.contentLoggingHasBeenDisabledForThisRequest")}
								</div>
							)
						)}
						{/* An unparsed passthrough row just renders the raw json, so there's nothing to filter */}
						<div
							className={cn(
								"flex justify-end",
								(log.content_hidden || contentWithheld || (isPassthrough && !isParsedPassthrough) || isEmbedding) && "hidden",
							)}
						>
							<DropdownMenu>
								<DropdownMenuTrigger asChild>
									<button
										type="button"
										data-testid="log-messages-filter-trigger"
										className={cn(
											"inline-flex items-center gap-1.5 rounded-sm border px-2.5 py-1 text-[11.5px] font-medium transition",
											visibleRoles.size < allRoles.length
												? "bg-muted text-foreground border-border"
												: "text-muted-foreground hover:text-foreground border-transparent hover:border-border",
										)}
									>
										{t("logs.detail.messages")}
										{visibleRoles.size < allRoles.length && (
											<span
												data-testid="log-messages-filter-count"
												className="bg-primary text-primary-foreground rounded-sm px-1 py-0.5 text-[10px] tabular-nums"
											>
												{visibleRoles.size}/{allRoles.length}
											</span>
										)}
										<ChevronDown className="h-3 w-3" />
									</button>
								</DropdownMenuTrigger>
								<DropdownMenuContent align="end" className="w-48">
									<DropdownMenuCheckboxItem
										data-testid="log-messages-filter-all"
										checked={visibleRoles.size === allRoles.length}
										onCheckedChange={(checked) => setVisibleRoles(checked ? new Set(allRoles) : new Set())}
									>
										{t("logs.detail.showAllMessages")}
									</DropdownMenuCheckboxItem>
									<DropdownMenuSeparator />
									{(
										[
											["system", "logs.detail.roles.system"],
											["user", "logs.detail.roles.user"],
											["assistant", "logs.detail.roles.assistant"],
											["tool", "mcpLogs.detail.tool"],
											["reasoning", "logs.detail.roles.reasoning"],
										] as [MessageRole, ParseKeys<"observability">][]
									).map(([role, label]) => (
										<DropdownMenuCheckboxItem
											key={role}
											data-testid={`log-messages-filter-role-${role}`}
											checked={visibleRoles.has(role)}
											onCheckedChange={(checked) =>
												setVisibleRoles((prev) => {
													const next = new Set(prev);
													checked ? next.add(role) : next.delete(role);
													return next;
												})
											}
										>
											<span className={cn("mr-1.5 inline-block h-2 w-2 rounded-sm", messageDotClass[role])} />
											{t(label)}
										</DropdownMenuCheckboxItem>
									))}
									<DropdownMenuSeparator />
									<DropdownMenuItem
										data-testid="log-messages-filter-clear"
										onClick={() => setVisibleRoles(new Set())}
										className="text-muted-foreground justify-center text-[12px]"
									>
										{t("logs.detail.clearAll")}
									</DropdownMenuItem>
								</DropdownMenuContent>
							</DropdownMenu>
						</div>
						{(log.ocr_input || log.ocr_output) && <OCRView ocrInput={log.ocr_input} ocrOutput={log.ocr_output} />}
						{(log.speech_input || log.speech_output) && (
							<SpeechView
								speechInput={applyRedactionMappingToValue(log.speech_input, activeInputRevealMapping)}
								speechOutput={log.speech_output}
								isStreaming={log.stream && log.status === "processing"}
							/>
						)}
						{(log.transcription_input || log.transcription_output) && (
							<TranscriptionView
								transcriptionInput={applyRedactionMappingToValue(log.transcription_input, activeInputRevealMapping)}
								transcriptionOutput={applyRedactionMappingToValue(log.transcription_output, activeOutputRevealMapping)}
								isStreaming={log.stream}
							/>
						)}
						{(log.image_generation_input || log.image_edit_input || log.image_variation_input || log.image_generation_output) && (
							<ImageView
								imageInput={applyRedactionMappingToValue(log.image_generation_input, activeInputRevealMapping)}
								imageEditInput={applyRedactionMappingToValue(log.image_edit_input, activeInputRevealMapping)}
								imageVariationInput={log.image_variation_input}
								imageOutput={log.image_generation_output}
								requestType={log.object}
							/>
						)}
						{(log.video_generation_input || videoOutput || videoListOutput) && (
							<VideoView
								videoInput={applyRedactionMappingToValue(log.video_generation_input, activeInputRevealMapping)}
								videoOutput={videoOutput}
								videoListOutput={videoListOutput}
								requestType={log.object}
							/>
						)}
						{log.live_session && (
							<LiveSessionView
								session={log.live_session}
								mapping={activeOutputRevealMapping}
								visibleRoles={visibleRoles.size < allRoles.length ? visibleRoles : undefined}
							/>
						)}

						{isPassthrough && !isParsedPassthrough && passthroughRequestBody && (
							<PassthroughBodyBox
								title={passthroughRequestTitle}
								body={passthroughRequestBody}
								testId="logdetails-passthrough-request-body"
							/>
						)}
						{isPassthrough && !isParsedPassthrough && passthroughResponseBody && log.status !== "processing" && (
							<PassthroughBodyBox
								title={t("logs.detail.responseBody")}
								body={passthroughResponseBody}
								testId="logdetails-passthrough-response-body"
							/>
						)}

						{(() => {
							const questions = decisionQuestions(log.object, log.params);
							return questions ? (
								<DecisionQuestionsBox
									value={applyRedactionMappingToValue(questions.value, activeInputRevealMapping)}
									count={questions.count}
								/>
							) : null;
						})()}

						{(!isPassthrough || isParsedPassthrough) &&
							!log.live_session &&
							((log.input_history && log.input_history.length > 0) ||
								(log.output_message && !log.error_details?.error.message) ||
								log.stop_reason === "refusal" ||
								log.stop_reason === "content_filter" ||
								log.stop_reason === "safety") && (
								<div className="bg-card rounded-sm border p-5">
									{(() => {
										const historyMessages =
											(visibleRoles.size < allRoles.length
												? log.input_history?.filter((m) => {
														if (!m) return false;
														const mainRole = ((m.role as string) || "user") as MessageRole;
														const hasReasoning = !!extractChatReasoning(m);
														return visibleRoles.has(mainRole) || (hasReasoning && visibleRoles.has("reasoning"));
													})
												: log.input_history?.filter(Boolean)) ?? [];
										const messageRows = historyMessages.map((message, index) => {
											const role = ((message.role as string) || "user") as MessageRole;
											const text = extractMessageText(message, activeInputRevealMapping);
											const reasoningText = extractChatReasoning(message, activeInputRevealMapping);
											const showAll = visibleRoles.size === allRoles.length;
											const showMain = showAll || visibleRoles.has(role);
											const showReasoning = !!reasoningText && (showAll || visibleRoles.has("reasoning"));
											const hasToolCalls = Array.isArray(message.tool_calls) && message.tool_calls.length > 0;
											const isOverallLast =
												index === (log.input_history?.length ?? 0) - 1 && !log.output_message && !log.error_details?.error.message;
											const lineCount = text ? text.split("\n").length : 0;
											const approxTokens = text ? Math.max(1, Math.round(text.length / 4)) : 0;
											const reasoningTokens = reasoningText ? Math.max(1, Math.round(reasoningText.length / 4)) : 0;
											const meta = text
												? role === "system" || role === "tool"
													? `${t("logs.detail.lines", { count: lineCount })} · ~${t("logs.detail.tokens", { count: approxTokens })}`
													: t("logs.detail.lines", { count: lineCount })
												: hasToolCalls
													? t("logs.detail.toolCallCount", { count: message.tool_calls!.length })
													: undefined;
											const usePlainText = role === "user" || role === "assistant";
											const rows: ReactNode[] = [];
											if (showReasoning) {
												rows.push(
													<MessageRow
														key={`${index}-reasoning`}
														role="reasoning"
														meta={`~${t("logs.detail.tokens", { count: reasoningTokens })}`}
														last={isOverallLast && !showMain}
													>
														<CollapsibleCode text={reasoningText} preview={3} mono={false} />
													</MessageRow>,
												);
											}
											if (showMain) {
												rows.push(
													<MessageRow key={index} role={role} meta={meta} last={isOverallLast} label={decisionRoleLabel(log.object, role)}>
														{text ? (
															usePlainText && isJson(text) ? (
																<CodeEditor
																	wrap
																	code={(() => {
																		try {
																			return JSON.stringify(JSON.parse(text), null, 2);
																		} catch {
																			return text;
																		}
																	})()}
																	lang="json"
																	readonly
																	autoResize
																	options={{
																		collapsibleBlocks: true,
																		showIndentLines: false,
																		disableHover: true,
																	}}
																/>
															) : usePlainText ? (
																<CollapsibleCode text={text} preview={3} mono={false} />
															) : (
																<CollapsibleCode text={text} preview={3} lang={role === "system" ? "xml" : undefined} />
															)
														) : (
															<LogChatMessageView message={message} audioFormat={audioFormat} />
														)}
														{text &&
															Array.isArray(message.content) &&
															(message.content as ContentBlock[])
																.filter((b) => b.type === "image_url")
																.map((b, i) => {
																	const src = b.image_url?.url;
																	if (!src) return null;
																	return (
																		<img
																			key={`${i}-${src}`}
																			src={src}
																			alt={t("logs.detail.attachedImage")}
																			className="mt-2 max-w-full rounded border"
																		/>
																	);
																})}
														{text &&
															Array.isArray(message.content) &&
															(message.content as ContentBlock[])
																.filter((b) => b.type === "file" && b.file)
																.map((b, i) => (
																	<LogChatFileBlockView
																		key={`${i}-${b.file?.filename || b.file?.file_id || "file"}`}
																		block={b}
																		className="mt-2"
																	/>
																))}
														{hasToolCalls && text ? (
															<div className="text-muted-foreground mt-2 text-[11px]">
																{message
																	.tool_calls!.map((tc) => tc.function?.name)
																	.filter(Boolean)
																	.join(", ") || t("logs.detail.toolCallCount", { count: message.tool_calls!.length })}
															</div>
														) : null}
													</MessageRow>,
												);
											}
											return rows;
										});
										// Show only the last two turns; everything earlier collapses
										// behind an expandable history toggle.
										const visibleTail = 2;
										const splitAt = Math.max(0, messageRows.length - visibleTail);
										const earlier = messageRows.slice(0, splitAt);
										const tail = messageRows.slice(splitAt);
										const earlierCount = earlier.filter((r) => r.length > 0).length;
										return (
											<>
												{earlierCount > 0 && <MessageHistoryCollapse count={earlierCount}>{earlier}</MessageHistoryCollapse>}
												{tail}
											</>
										);
									})()}
									{log.output_message &&
										!log.error_details?.error.message &&
										(() => {
											const reasoningText = extractChatReasoning(log.output_message, activeOutputRevealMapping);
											const showReasoning = !!reasoningText && (visibleRoles.size === allRoles.length || visibleRoles.has("reasoning"));
											const showAssistant = visibleRoles.has("assistant");
											if (!showReasoning && !showAssistant) return null;
											const text = extractMessageText(log.output_message, activeOutputRevealMapping);
											const refusalText = applyRedactionMapping(log.output_message.refusal, activeOutputRevealMapping);
											const isStopReasonRefusal =
												log.stop_reason === "refusal" || log.stop_reason === "content_filter" || log.stop_reason === "safety";
											const showRefusal = refusalText || (!text && isStopReasonRefusal);
											const lineCount = text ? text.split("\n").length : 0;
											const tokenMeta = log.token_usage?.completion_tokens
												? t("logs.detail.tokens", { count: log.token_usage.completion_tokens })
												: undefined;
											const meta = text
												? tokenMeta
													? `${t("logs.detail.lines", { count: lineCount })} · ${tokenMeta}`
													: t("logs.detail.lines", { count: lineCount })
												: showRefusal
													? t("logs.detail.refusalMeta")
													: tokenMeta;
											const reasoningTokens = reasoningText
												? log.token_usage?.completion_tokens_details?.reasoning_tokens || Math.max(1, Math.round(reasoningText.length / 4))
												: 0;
											return (
												<>
													{showReasoning ? (
														<MessageRow
															role="reasoning"
															meta={`~${t("logs.detail.tokens", { count: reasoningTokens })}`}
															last={!showAssistant}
														>
															<CollapsibleCode text={reasoningText} preview={3} mono={false} />
														</MessageRow>
													) : null}
													{showAssistant ? (
														<MessageRow role="assistant" meta={meta} last label={decisionRoleLabel(log.object, "assistant")}>
															{showRefusal ? (
																<div className="rounded-sm border border-red-200 bg-red-50/70 p-3 dark:border-red-900 dark:bg-red-950/30">
																	<div className="flex items-center gap-2 text-red-700 dark:text-red-400">
																		<AlertCircle className="h-4 w-4 shrink-0" />
																		<span className="text-[12.5px] font-semibold">{t("logs.detail.refusal")}</span>
																	</div>
																	{refusalText && (
																		<div className="mt-2 text-[13px] leading-relaxed break-words whitespace-pre-wrap text-red-700 dark:text-red-400">
																			{refusalText}
																		</div>
																	)}
																</div>
															) : text ? (
																isJson(text) ? (
																	<CodeEditor
																		wrap
																		code={(() => {
																			try {
																				return JSON.stringify(JSON.parse(text), null, 2);
																			} catch {
																				return text;
																			}
																		})()}
																		lang="json"
																		readonly
																		autoResize
																		options={{
																			collapsibleBlocks: true,
																			showIndentLines: false,
																			disableHover: true,
																		}}
																	/>
																) : (
																	<CollapsibleCode text={text} preview={3} mono={false} />
																)
															) : (
																<LogChatMessageView message={log.output_message} audioFormat={audioFormat} />
															)}
														</MessageRow>
													) : null}
												</>
											);
										})()}
									{!log.output_message &&
										!log.error_details?.error.message &&
										(log.stop_reason === "refusal" || log.stop_reason === "content_filter" || log.stop_reason === "safety") && (
											<MessageRow role="assistant" meta={t("logs.detail.refusalMeta")} last>
												<div className="rounded-sm border border-red-200 bg-red-50/70 p-3 dark:border-red-900 dark:bg-red-950/30">
													<div className="flex items-center gap-2 text-red-700 dark:text-red-400">
														<AlertCircle className="h-4 w-4 shrink-0" />
														<span className="text-[12.5px] font-semibold">{t("logs.detail.refusal")}</span>
													</div>{" "}
												</div>
											</MessageRow>
										)}
								</div>
							)}

						{(() => {
							const rawInput = log.responses_input_history ?? [];
							const inputMsgs =
								visibleRoles.size < allRoles.length ? rawInput.filter((m) => visibleRoles.has(getResponsesRole(m))) : rawInput;
							const rawOutput = log.status !== "processing" && !log.error_details?.error.message ? (log.responses_output ?? []) : [];
							const outputMsgs =
								visibleRoles.size < allRoles.length ? rawOutput.filter((m) => visibleRoles.has(getResponsesRole(m))) : rawOutput;
							const all: Array<{ msg: ResponsesMessage; mapping?: Record<string, string>; fromOutput: boolean }> = [
								...coalesceResponsesMessages(inputMsgs).map((msg) => ({ msg, mapping: activeInputRevealMapping, fromOutput: false })),
								...coalesceResponsesMessages(outputMsgs).map((msg) => ({ msg, mapping: activeOutputRevealMapping, fromOutput: true })),
							];
							if (all.length === 0) return null;
							// The link to the request carrying the results goes under the last call
							// the caller has to run, once, however many calls the response made.
							const lastClientCallIndex = onOpenLog && log.session_id ? findLastPendingClientCallIndex(all) : -1;
							return (
								<div className="bg-card rounded-sm border p-5">
									{all.map(({ msg, mapping }, index) => (
										<ResponsesItemRow key={index} msg={msg} mapping={mapping} last={index === all.length - 1}>
											{index === lastClientCallIndex && onOpenLog ? <NextSessionRequestLink log={log} onOpenLog={onOpenLog} /> : null}
										</ResponsesItemRow>
									))}
								</div>
							);
						})()}

						{log.is_large_payload_request &&
							!log.input_history?.length &&
							!log.responses_input_history?.length &&
							!log.embedding_input?.length && (
								<div className="rounded-sm border border-amber-200 bg-amber-50 px-4 py-3 text-sm text-amber-800 dark:border-amber-800 dark:bg-amber-950/50 dark:text-amber-300">
									{t("logs.detail.largePayloadRequestInputContentWasStreamedDirectlyTo")}
									{log.raw_request && ` ${t("logs.detail.truncatedPreviewInRawTab")}`}
								</div>
							)}
						{log.is_large_payload_response && !log.output_message && !log.responses_output?.length && log.status !== "processing" && (
							<div className="rounded-sm border border-amber-200 bg-amber-50 px-4 py-3 text-sm text-amber-800 dark:border-amber-800 dark:bg-amber-950/50 dark:text-amber-300">
								{t("logs.detail.largePayloadResponseResponseContentWasStreamedDirectlyTo")}
								{log.raw_response && ` ${t("logs.detail.truncatedPreviewInRawTab")}`}
							</div>
						)}

						{log.embedding_input && log.embedding_input.length > 0 && (
							<EmbeddingJsonBox
								title={t("labels.input")}
								value={applyRedactionMappingToValue(log.embedding_input, activeInputRevealMapping)}
							/>
						)}
						{log.status !== "processing" &&
							log.embedding_output &&
							log.embedding_output.length > 0 &&
							!log.error_details?.error.message && (
								<EmbeddingJsonBox title={t("logs.detail.embedding")} value={log.embedding_output.map((embedding) => embedding.embedding)} />
							)}
						{log.status !== "processing" && log.rerank_output && !log.error_details?.error.message && (
							<CollapsibleBox
								title={t("logs.detail.rerankOutputCount", { count: log.rerank_output.length })}
								onCopy={() => JSON.stringify(log.rerank_output, null, 2)}
							>
								<CodeEditor
									className="z-0 w-full"
									shouldAdjustInitialHeight={true}
									maxHeight={450}
									wrap={true}
									code={JSON.stringify(log.rerank_output, null, 2)}
									lang="json"
									readonly={true}
									options={{
										collapsibleBlocks: true,
										showVerticalScrollbar: true,
										scrollBeyondLastLine: false,
										lineNumbers: "off",
										alwaysConsumeMouseWheel: false,
									}}
								/>
							</CollapsibleBox>
						)}

						{log.list_models_output && (
							<CollapsibleBox
								title={t("logs.detail.listModelsOutputCount", { count: log.list_models_output.length })}
								onCopy={() => JSON.stringify(log.list_models_output, null, 2)}
							>
								<CodeEditor
									className="z-0 w-full"
									shouldAdjustInitialHeight={true}
									maxHeight={450}
									wrap={true}
									code={JSON.stringify(log.list_models_output, null, 2)}
									lang="json"
									readonly={true}
									options={{
										collapsibleBlocks: true,
										showVerticalScrollbar: true,
										scrollBeyondLastLine: false,
										lineNumbers: "off",
										alwaysConsumeMouseWheel: false,
									}}
								/>
							</CollapsibleBox>
						)}

						{(displayErrorMessage || log.error_details?.error.error != null || log.status === "error") && (
							<LogErrorCard
								message={
									displayErrorMessage ??
									(log.content_hidden
										? statusCode
											? t("logs.detail.errorNotStoredWithStatus", { statusCode })
											: t("logs.detail.errorNotStored")
										: statusCode
											? t("logs.detail.providerErrorNoMessageWithStatus", { statusCode })
											: t("logs.detail.providerErrorNoMessage"))
								}
								copyText={displayErrorMessage}
								details={
									log.error_details?.error.error != null
										? typeof log.error_details.error.error === "string"
											? log.error_details.error.error
											: JSON.stringify(log.error_details.error.error, null, 2)
										: null
								}
							/>
						)}
					</TabsContent>

					<TabsContent value="tools" className="space-y-3">
						{toolsParameter ? (
							<div className="bg-card rounded-sm border p-5">
								<div className="text-muted-foreground mb-3 text-[12px]">
									{t("logs.detail.toolCount", { count: declaredTools.length })}
									{inputDeclaredTools.length ? (
										<>
											{" "}
											· {t("logs.detail.viaInputItems", { count: inputDeclaredTools.length })}
											{inputDeclaredTools.length !== inputDeclaredToolEntries.length ? ` ${t("logs.detail.namespacesExpanded")}` : ""}
										</>
									) : null}
									{(log.params as any)?.tool_choice != null ? (
										<>
											{" "}
											· tool_choice ={" "}
											<span className="text-foreground font-mono break-all">{formatToolChoice((log.params as any).tool_choice)}</span>
										</>
									) : null}
								</div>
								<div className="grid grid-cols-1 gap-2 md:grid-cols-2">
									{declaredTools.map((tool, i) => {
										const name = tool?.name ?? tool?.function?.name ?? `tool_${i}`;
										const description = tool?.function?.description ?? tool?.description ?? "";
										const schema = tool?.function?.parameters ?? tool?.input_schema ?? tool?.parameters ?? null;
										const schemaJson = schema != null ? JSON.stringify(schema, null, 2) : "";
										return (
											<details key={i} className="group bg-card rounded-sm border">
												<summary className="hover:bg-muted/30 flex cursor-pointer list-none items-start gap-2 p-3 transition">
													<div className="grid h-7 w-7 shrink-0 place-items-center rounded-sm border border-amber-300 bg-amber-50 text-amber-700 dark:border-amber-900 dark:bg-amber-950/50 dark:text-amber-400">
														<Wrench className="h-3 w-3" strokeWidth={1.5} />
													</div>
													<div className="min-w-0 flex-1">
														<div className="text-foreground truncate font-mono text-[12.5px] font-medium">{name}</div>
														{description ? (
															<div className="text-muted-foreground mt-0.5 line-clamp-2 text-[12px]">{description}</div>
														) : null}
													</div>
													<ChevronDown
														className={cn(
															"text-muted-foreground mt-1 h-3.5 w-3.5 shrink-0 transition-transform",
															"group-open:rotate-180",
															!schemaJson && "opacity-30",
														)}
													/>
												</summary>
												{schemaJson ? (
													<div className="border-t">
														<div className="text-muted-foreground flex items-center justify-between px-3 py-1.5 text-[10.5px] tracking-wider uppercase">
															<span className="font-semibold">{t("logs.detail.parameters")}</span>
															<CopyInlineButton text={schemaJson} />
														</div>
														<pre className="custom-scrollbar max-h-[300px] overflow-auto border-t px-3 py-2 font-mono text-[11.5px] leading-[1.6] whitespace-pre">
															{schemaJson}
														</pre>
													</div>
												) : (
													<div className="text-muted-foreground border-t px-3 py-2 text-[11.5px]">{t("logs.detail.noParameterSchema")}</div>
												)}
											</details>
										);
									})}
								</div>
							</div>
						) : null}
						{log.params?.instructions && (
							<CollapsibleBox title={t("logs.detail.instructions")} onCopy={() => log.params?.instructions || ""}>
								<div className="custom-scrollbar max-h-[400px] overflow-y-auto px-4 py-2 font-mono text-xs break-words whitespace-pre-wrap md:px-6">
									{log.params.instructions}
								</div>
							</CollapsibleBox>
						)}
						{!toolsParameter && !log.params?.instructions && (
							<div className="text-muted-foreground rounded-sm border border-dashed p-5 text-center text-sm">
								{t("logs.detail.noToolsOrInstructionsOnThisRequest")}
							</div>
						)}
					</TabsContent>

					<TabsContent value="routing" className="space-y-3">
						{fallbackChain && <FallbackChainTimeline chain={fallbackChain} currentId={log.id} onOpenLog={onOpenLog} />}
						{RoutingPanel && <RoutingPanel log={log} />}
						{log.attempt_trail && log.attempt_trail.length > 1 && (
							<CollapsibleBox
								title={t("logs.detail.attemptTrail", { count: log.attempt_trail.length })}
								onCopy={() => JSON.stringify(log.attempt_trail, null, 2)}
							>
								<div className="overflow-x-auto px-4 py-3 md:px-6">
									<table className="w-full border-collapse text-xs">
										<thead>
											<tr className="border-border text-muted-foreground border-b">
												<th className="py-1 pr-6 text-left font-medium">#</th>
												<th className="py-1 pr-6 text-left font-medium">{t("mcpLogs.detail.key")}</th>
												<th className="py-1 text-left font-medium">{t("mcpLogs.result")}</th>
											</tr>
										</thead>
										<tbody>
											{log.attempt_trail.map((record) => (
												<tr key={record.attempt} className="border-border/50 border-b last:border-0">
													<td className="text-muted-foreground py-1.5 pr-6 tabular-nums">{record.attempt + 1}</td>
													<td className="py-1.5 pr-6 font-mono">{record.key_name || record.key_id}</td>
													<td className="py-1.5">
														{record.fail_reason ? (
															<span className="text-destructive">{record.fail_reason}</span>
														) : record.failure_class ? (
															// An attempt that ended without failing the key, such as a caller's cancellation.
															<span className="text-muted-foreground">{record.failure_class}</span>
														) : (
															<span className="text-chart-success-ink">{t("labels.success")}</span>
														)}
														{record.status_code ? (
															<span className="text-muted-foreground tabular-nums"> · {record.status_code}</span>
														) : null}
													</td>
												</tr>
											))}
										</tbody>
									</table>
								</div>
							</CollapsibleBox>
						)}
						{log.routing_engine_logs ? (
							<RoutingDecisionLogs logs={log.routing_engine_logs} />
						) : (
							<div className="text-muted-foreground rounded-sm border border-dashed p-5 text-center text-sm">
								{t("logs.detail.noRoutingLogsForThisRequest")}{" "}
							</div>
						)}
					</TabsContent>

					<TabsContent value="plugins" className="space-y-3">
						{log.plugin_logs ? (
							<PluginLogsView pluginLogs={log.plugin_logs} />
						) : (
							<div className="text-muted-foreground rounded-sm border border-dashed p-5 text-center text-sm">
								{t("mcpLogs.noPluginLogs")}
							</div>
						)}
					</TabsContent>

					<TabsContent value="raw" className="space-y-3">
						{isParsedPassthrough && passthroughRequestBody && (
							<PassthroughBodyBox
								title={passthroughRequestTitle}
								body={passthroughRequestBody}
								testId="logdetails-passthrough-request-body"
							/>
						)}
						{isParsedPassthrough && passthroughResponseBody && log.status !== "processing" && (
							<PassthroughBodyBox
								title={t("logs.detail.responseBody")}
								body={passthroughResponseBody}
								testId="logdetails-passthrough-response-body"
							/>
						)}
						{rawRequest && (
							<>
								<div className="text-muted-foreground text-[12px]">
									{t("logs.detail.rawRequestProvider", { provider: getProviderLabel(log.provider) })}
									{log.is_large_payload_request && (
										<span className="ml-2 text-xs font-normal text-amber-600 dark:text-amber-400">{t("logs.detail.truncatedPreview")}</span>
									)}
								</div>
								<CollapsibleBox
									title={log.is_large_payload_request ? t("logs.detail.rawRequestTruncated") : t("logs.detail.rawRequest")}
									onCopy={() => formatJsonSafe(rawRequest)}
								>
									<CodeEditor
										className="z-0 w-full"
										shouldAdjustInitialHeight={true}
										maxHeight={450}
										wrap={true}
										code={formatJsonSafe(rawRequest)}
										lang="json"
										readonly={true}
										options={{
											collapsibleBlocks: true,
											showVerticalScrollbar: true,
											scrollBeyondLastLine: false,
											lineNumbers: "off",
											alwaysConsumeMouseWheel: false,
										}}
									/>
								</CollapsibleBox>
							</>
						)}
						{rawResponse && log.status !== "processing" && (
							<>
								<div className="text-muted-foreground pt-4 text-[12px]">
									{t("logs.detail.rawResponseProvider", { provider: getProviderLabel(log.provider) })}
									{log.is_large_payload_response && (
										<span className="ml-2 text-xs font-normal text-amber-600 dark:text-amber-400">{t("logs.detail.truncatedPreview")}</span>
									)}
								</div>
								<CollapsibleBox
									title={log.is_large_payload_response ? t("logs.detail.rawResponseTruncated") : t("logs.detail.rawResponse")}
									onCopy={() => formatJsonSafe(rawResponse)}
								>
									<CodeEditor
										className="z-0 w-full"
										shouldAdjustInitialHeight={true}
										maxHeight={450}
										wrap={true}
										code={formatJsonSafe(rawResponse)}
										lang="json"
										readonly={true}
										options={{
											collapsibleBlocks: true,
											showVerticalScrollbar: true,
											scrollBeyondLastLine: false,
											lineNumbers: "off",
											alwaysConsumeMouseWheel: false,
										}}
									/>
								</CollapsibleBox>
							</>
						)}
						{!rawRequest && !rawResponse && !passthroughRequestBody && !passthroughResponseBody && (
							<RawJsonUnavailableNotice provider={log.provider} />
						)}
					</TabsContent>
				</Tabs>
			</div>
		</>
	);
}

const copyRequestBody = async (log: LogEntry, copy: (text: string) => Promise<void>) => {
	try {
		const isChat = log.object === "chat.completion" || log.object === "chat_completion" || log.object === "chat.completion.chunk";
		const isResponses = log.object === "response" || log.object === "response.completion.chunk" || log.object === "compaction";
		const isRealtimeTurn = log.object === "realtime.turn";
		const isSpeech = log.object === "audio.speech" || log.object === "audio.speech.chunk";
		const isTextCompletion = log.object === "text.completion" || log.object === "text.completion.chunk";
		const isEmbedding = log.object === "embedding";

		const extractTextFromMessage = (message: any): string => {
			if (!message || !message.content) {
				return "";
			}
			if (typeof message.content === "string") {
				return message.content;
			}
			if (Array.isArray(message.content)) {
				return message.content
					.filter((block: any) => block && block.type === "text" && block.text)
					.map((block: any) => block.text)
					.join("\n");
			}
			return "";
		};

		const extractTextsFromMessage = (message: any): string[] => {
			if (!message || !message.content) {
				return [];
			}
			if (typeof message.content === "string") {
				return message.content ? [message.content] : [];
			}
			if (Array.isArray(message.content)) {
				return message.content.filter((block: any) => block && block.type === "text" && block.text).map((block: any) => block.text);
			}
			return [];
		};

		const isSupportedType = isChat || isResponses || isRealtimeTurn || isSpeech || isTextCompletion || isEmbedding;
		if (!isSupportedType) {
			if (log.object === "audio.transcription" || log.object === "audio.transcription.chunk") {
				toast.error(i18n.t("logs.detail.copyNotForTranscription", { ns: "observability" }));
			} else {
				toast.error(i18n.t("logs.detail.copyOnlyForSupported", { ns: "observability" }));
			}
			return;
		}

		const requestBody: any = {
			model: log.provider && log.model ? `${log.provider}/${log.model}` : log.model || "",
		};

		if (isRealtimeTurn) {
			if (log.input_history && log.input_history.length > 0) {
				requestBody.messages = log.input_history;
			}
			if (log.output_message) {
				requestBody.output = log.output_message;
			}
		} else if (isChat && log.input_history && log.input_history.length > 0) {
			requestBody.messages = log.input_history;
		} else if (isResponses && log.responses_input_history && log.responses_input_history.length > 0) {
			requestBody.input = log.responses_input_history;
		} else if (isSpeech && log.speech_input) {
			requestBody.input = log.speech_input.input;
		} else if (isTextCompletion && log.input_history && log.input_history.length > 0) {
			const firstMessage = log.input_history[0];
			const prompt = extractTextFromMessage(firstMessage);
			if (prompt) {
				requestBody.prompt = prompt;
			}
		} else if (log.object === "embedding" && log.embedding_input && log.embedding_input.length > 0) {
			requestBody.input = log.embedding_input;
		} else if (isEmbedding && log.input_history && log.input_history.length > 0) {
			// Fallback for logs written before embedding_input existed.
			const texts: string[] = [];
			for (const message of log.input_history) {
				const messageTexts = extractTextsFromMessage(message);
				texts.push(...messageTexts);
			}
			if (texts.length > 0) {
				requestBody.input = texts.length === 1 ? texts[0] : texts;
			}
		}

		if (log.params) {
			const paramsCopy = { ...log.params };
			delete paramsCopy.tools;
			delete paramsCopy.instructions;
			Object.assign(requestBody, paramsCopy);
		}

		if ((isChat || isResponses || isRealtimeTurn) && log.params?.tools && Array.isArray(log.params.tools) && log.params.tools.length > 0) {
			requestBody.tools = log.params.tools;
		}
		if ((isResponses || isRealtimeTurn) && log.params?.instructions) {
			requestBody.instructions = log.params.instructions;
		}

		const requestBodyJson = JSON.stringify(requestBody, null, 2);
		await copy(requestBodyJson);
	} catch {
		toast.error(i18n.t("logs.detail.copyRequestBodyFailed", { ns: "observability" }));
	}
};