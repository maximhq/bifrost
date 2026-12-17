import { ColumnConfigDropdown, type ColumnConfigEntry } from "@/components/table";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { DateTimePickerWithRange } from "@/components/ui/datePickerWithRange";
import {
	DropdownMenu,
	DropdownMenuContent,
	DropdownMenuItem,
	DropdownMenuRadioGroup,
	DropdownMenuRadioItem,
	DropdownMenuTrigger,
} from "@/components/ui/dropdownMenu";
import { Input } from "@/components/ui/input";
import { LazyMount, usePrefetchWhenIdle } from "@/components/ui/lazyMount";
import { Tooltip, TooltipContent, TooltipTrigger } from "@/components/ui/tooltip";
import { useTimezonePreference } from "@/lib/hooks/useTimezonePreference";
import { getErrorMessage } from "@/lib/store";
import { useCancelRecalculateCostJobMutation, useGetRecalculateCostStatusQuery } from "@/lib/store/apis/logsApi";
import { getActiveTempToken } from "@/lib/store/apis/tempToken";
import type { LogEntry, LogFilters as LogFiltersType, RecalcJobStatus } from "@/lib/types/logs";
import { formatLogSearchInput, isLogIdSearch, type LogSearchMode, parseLogSearchInput } from "@/lib/utils/logSearch";
import { getApiBaseUrl } from "@/lib/utils/port";
import { getRangeForPeriod, TIME_PERIODS, withPeriodTimezone } from "@/lib/utils/timeRange";
import { Calculator, ChevronDown, Download, ListTree, MoreVertical, Radio, RefreshCw, Search } from "lucide-react";
import { lazy, useCallback, useEffect, useRef, useState } from "react";
import { toast } from "sonner";
import type { RecalculateCostMode } from "./recalculateCostDialog";
import { useTranslation } from "react-i18next";
import { RbacOperation, RbacResource, useRbac } from "@enterprise/lib";
import { cn } from "@/lib/utils";
import i18n from "@/lib/i18n";
import { pollWhileVisible } from "@/lib/store/polling";

const loadLogsExportDialog = () => import("./logsExportDialog");
const loadRecalculateCostDialog = () => import("./recalculateCostDialog");
const LogsExportDialog = lazy(() => loadLogsExportDialog().then((mod) => ({ default: mod.LogsExportDialog })));
const RecalculateCostDialog = lazy(() => loadRecalculateCostDialog().then((mod) => ({ default: mod.RecalculateCostDialog })));

// One id for the whole recalculation lifecycle, so the start / progress / cancelling
// / result updates all land on the same toast instead of stacking.
const RECALC_TOAST_ID = "logs-recalculate-costs";

// Statuses a recalculation job never leaves. Polling stops at any of them.
function isTerminalRecalcStatus(status: RecalcJobStatus["status"]): boolean {
	return status === "completed" || status === "failed" || status === "cancelled";
}

interface LogsHeaderViewProps {
	filters: LogFiltersType;
	onFiltersChange: (filters: LogFiltersType) => void;
	fetchLogs: () => Promise<void>;
	fetchStats: () => Promise<void>;
	fetchHistogram: () => Promise<void>;
	loading?: boolean;
	polling: boolean;
	onPollToggle: (enabled: boolean) => void;
	/** Grouped view: collapse fallback chains into their root request */
	grouped: boolean;
	onGroupedToggle: (enabled: boolean) => void;
	period: string;
	onPeriodChange: (period?: string, from?: Date, to?: Date) => void;
	/** Total logs matching the current filters/time window (stats.total_requests) */
	totalLogs: number;
	/** Column config for the ColumnConfigDropdown */
	columnEntries: ColumnConfigEntry[];
	columnLabels: Record<string, string>;
	onToggleColumnVisibility: (id: string) => void;
	onResetColumns: () => void;
	currentPageLogs?: LogEntry[];
	sortBy?: string;
	order?: string;
}

export function LogsHeaderView({
	filters,
	onFiltersChange,
	fetchLogs,
	fetchStats,
	fetchHistogram,
	loading = false,
	polling,
	onPollToggle,
	grouped,
	onGroupedToggle,
	period,
	onPeriodChange,
	totalLogs,
	columnEntries,
	columnLabels,
	onToggleColumnVisibility,
	onResetColumns,
	currentPageLogs = [],
	sortBy = "timestamp",
	order = "desc",
}: LogsHeaderViewProps) {
	usePrefetchWhenIdle(loadLogsExportDialog, loadRecalculateCostDialog);
	const { t } = useTranslation("observability");
	const [recalcDialogOpen, setRecalcDialogOpen] = useState(false);
	const [exportDialogOpen, setExportDialogOpen] = useState(false);
	// Id of the recalculation job to track. Setting it starts polling via the query
	// hook below; clearing it (on a terminal status) stops the polling.
	const [activeRecalcJobId, setActiveRecalcJobId] = useState<string | null>(null);
	const activeRecalcJobIdRef = useRef<string | null>(null);
	useEffect(() => {
		activeRecalcJobIdRef.current = activeRecalcJobId;
	}, [activeRecalcJobId]);
	const { data: recalcJobStatus, isError: recalcJobStatusError } = useGetRecalculateCostStatusQuery(
		activeRecalcJobId ? { id: activeRecalcJobId } : undefined,
		{
			...pollWhileVisible(2000),
			skip: !activeRecalcJobId,
		},
	);
	const [cancelRecalcJob] = useCancelRecalculateCostJobMutation();
	// True from the moment Cancel is clicked until the job settles. It swaps the
	// progress toast for a "cancelling" one so the button can't be clicked twice while
	// the worker finishes the batch it is in the middle of.
	const [recalcCancelRequested, setRecalcCancelRequested] = useState(false);
	const isRecalcRunning = !!activeRecalcJobId;
	// Which search the box runs. "auto" keeps the sniffing behaviour (a pasted UUID
	// becomes an exact id lookup); the other two pin it, for ids that aren't
	// UUID-shaped and for content that happens to look like one.
	const [pickedSearchMode, setSearchMode] = useState<LogSearchMode>("auto");
	// Content search is refused for roles without Logs:ViewContent, so they only look up request IDs.
	const canSearchContent = useRbac(RbacResource.Logs, RbacOperation.ViewContent);
	const searchMode: LogSearchMode = canSearchContent ? pickedSearchMode : "request_id";
	const searchModeRef = useRef<LogSearchMode>(searchMode);
	useEffect(() => {
		searchModeRef.current = searchMode;
	}, [searchMode]);
	const [localSearch, setLocalSearch] = useState(() => formatLogSearchInput(filters));
	const searchTimeoutRef = useRef<NodeJS.Timeout | undefined>(undefined);
	const filtersRef = useRef<LogFiltersType>(filters);

	const [timezone, setTimezone] = useTimezonePreference();

	const [startTime, setStartTime] = useState<Date | undefined>(filters.start_time ? new Date(filters.start_time) : undefined);
	const [endTime, setEndTime] = useState<Date | undefined>(filters.end_time ? new Date(filters.end_time) : undefined);

	useEffect(() => {
		setStartTime(filters.start_time ? new Date(filters.start_time) : undefined);
		setEndTime(filters.end_time ? new Date(filters.end_time) : undefined);
	}, [filters.start_time, filters.end_time]);

	useEffect(() => {
		filtersRef.current = filters;
	}, [filters]);

	const { content_search: contentSearchFilter, request_id: requestIDFilter } = filters;
	useEffect(() => {
		// Deliberately not keyed on the mode: switching it re-runs the search with
		// what is already typed, and re-syncing here would blank the box against
		// the pre-switch filters before that round trip lands.
		setLocalSearch(formatLogSearchInput({ content_search: contentSearchFilter, request_id: requestIDFilter }, searchModeRef.current));
	}, [contentSearchFilter, requestIDFilter]);

	useEffect(() => {
		return () => {
			if (searchTimeoutRef.current) clearTimeout(searchTimeoutRef.current);
		};
	}, []);

	const handleRecalculateCosts = useCallback(
		async (mode: RecalculateCostMode) => {
			setRecalcDialogOpen(false);
			const missingCostOnly = mode === "missing";
			toast.loading(t("logs.recalc.toastStarting"), { id: RECALC_TOAST_ID });

			try {
				// Recalculation runs as a background job. Enqueue it (or attach to the one
				// already running); the status query below polls it to a terminal state.
				const { status, alreadyRunning } = await startRecalculateCostJob(filters, missingCostOnly);
				if (!status.id) {
					throw new Error(t("logs.recalc.toastDidNotStart"));
				}
				if (alreadyRunning) {
					toast.loading(t("logs.recalc.toastAlreadyRunning"), { id: RECALC_TOAST_ID });
				}
				setRecalcCancelRequested(false);
				setActiveRecalcJobId(status.id);
			} catch (err) {
				toast.error(t("logs.recalc.toastFailed"), { id: RECALC_TOAST_ID, description: getErrorMessage(err) });
			}
		},
		[filters, t],
	);

	// Stop the tracked job. The worker finishes the batch it is in the middle of and
	// then settles as "cancelled", which the status effect below reports — so this only
	// sends the request and switches the toast to its cancelling state; it never clears
	// the tracked job itself. If the request fails the job keeps running and the next
	// poll restores the progress toast.
	const handleCancelRecalculate = useCallback(async () => {
		const jobId = activeRecalcJobIdRef.current;
		if (!jobId) return;
		setRecalcCancelRequested(true);
		toast.loading(t("logs.recalc.toastCancelling"), {
			id: RECALC_TOAST_ID,
			description: t("logs.recalc.toastCancellingDesc"),
		});
		try {
			await cancelRecalcJob({ id: jobId }).unwrap();
		} catch (err) {
			setRecalcCancelRequested(false);
			// Same id as the rest of the lifecycle: this replaces the "Cancelling…"
			// toast rather than stacking a second one on top of it. The next poll
			// (2s) then restores the progress toast with its Cancel action, which
			// is the truthful end state — the job is still running.
			toast.error(t("logs.recalc.toastCancelFailed"), {
				id: RECALC_TOAST_ID,
				description: getErrorMessage(err),
			});
		}
	}, [cancelRecalcJob]);

	// If the status endpoint keeps failing, stop polling and surface the error so the
	// user isn't left with a loading toast that never resolves.
	useEffect(() => {
		if (!activeRecalcJobId || !recalcJobStatusError) return;
		toast.error(t("logs.recalc.toastFailed"), {
			id: RECALC_TOAST_ID,
			description: t("logs.recalc.toastLostTrack"),
		});
		setActiveRecalcJobId(null);
		setRecalcCancelRequested(false);
	}, [activeRecalcJobId, recalcJobStatusError]);

	// If we unmount while a job is still being tracked, polling stops but the global
	// loading toast would otherwise linger — dismiss it on the way out.
	useEffect(() => {
		return () => {
			if (activeRecalcJobIdRef.current) toast.dismiss(RECALC_TOAST_ID);
		};
	}, []);

	// React to each polled status snapshot: update the progress toast while running,
	// and on a terminal status show the result, refresh the view, and stop polling.
	useEffect(() => {
		if (!activeRecalcJobId || !recalcJobStatus) return;

		if (isTerminalRecalcStatus(recalcJobStatus.status)) {
			if (recalcJobStatus.status === "failed") {
				toast.error(t("logs.recalc.toastFailed"), {
					id: RECALC_TOAST_ID,
					description: recalcJobStatus.last_error || recalcJobStatus.message || t("logs.recalc.toastDidNotComplete"),
				});
			} else if (recalcJobStatus.status === "cancelled") {
				// Not an error: whatever the job committed before stopping is valid, so
				// report the partial result rather than framing it as a failure.
				toast.info(t("logs.recalc.toastCancelled"), {
					id: RECALC_TOAST_ID,
					description:
						recalcJobStatus.message ||
						t("logs.recalc.toastStopped", { updated: recalcJobStatus.updated, skipped: recalcJobStatus.skipped }),
					duration: 5000,
				});
			} else {
				toast.success(t("logs.recalc.toastComplete"), {
					id: RECALC_TOAST_ID,
					description:
						recalcJobStatus.message ||
						t("logs.recalc.toastUpdatedSkipped", { updated: recalcJobStatus.updated, skipped: recalcJobStatus.skipped }),
					duration: 5000,
				});
			}
			setActiveRecalcJobId(null);
			setRecalcCancelRequested(false);
			// A cancelled job still wrote costs for the rows it got through, so refresh
			// on every terminal status, not just completion.
			void fetchLogs();
			void fetchStats();
			return;
		}

		// A cancel is in flight: keep the "cancelling" toast (and its lack of a Cancel
		// button) in place rather than overwriting it with a progress update.
		if (recalcCancelRequested) return;

		const total = recalcJobStatus.total || 0;
		const processed = total > 0 ? Math.min(recalcJobStatus.processed, total) : recalcJobStatus.processed;
		toast.loading(t("logs.recalc.toastProgress"), {
			id: RECALC_TOAST_ID,
			description:
				total > 0
					? t("logs.recalc.toastCheckedOfTotal", {
							processed,
							total,
							updated: recalcJobStatus.updated,
							skipped: recalcJobStatus.skipped,
						})
					: t("logs.recalc.toastChecked", {
							processed: recalcJobStatus.processed,
							updated: recalcJobStatus.updated,
							skipped: recalcJobStatus.skipped,
						}),
			action: {
				label: t("labels.cancel"),
				// preventDefault keeps the toast mounted so it can report the cancellation;
				// sonner otherwise dismisses a toast as soon as its action fires.
				onClick: (event) => {
					event.preventDefault();
					void handleCancelRecalculate();
				},
			},
		});
	}, [activeRecalcJobId, recalcJobStatus, recalcCancelRequested, handleCancelRecalculate, fetchLogs, fetchStats]);

	const handleSearchChange = useCallback(
		(value: string, mode: LogSearchMode) => {
			setLocalSearch(value);
			if (searchTimeoutRef.current) clearTimeout(searchTimeoutRef.current);
			// A pasted request ID resolves to an exact primary-key lookup; there is
			// nothing to debounce for it, so only free text waits for the typist.
			const { request_id = "", content_search = "" } = parseLogSearchInput(value, mode);
			searchTimeoutRef.current = setTimeout(
				() => {
					onFiltersChange({ ...filtersRef.current, request_id, content_search });
				},
				request_id ? 0 : 500,
			);
		},
		[onFiltersChange],
	);

	// Switching the mode re-runs whatever is already typed, so the results follow
	// the new mode without the user having to retype or re-submit.
	const handleSearchModeChange = useCallback(
		(mode: LogSearchMode) => {
			setSearchMode(mode);
			handleSearchChange(localSearch, mode);
		},
		[handleSearchChange, localSearch],
	);

	// Derived from the live input rather than the filters, so the badge appears as
	// soon as an ID is pasted instead of after the round trip. Only "auto" needs it:
	// a pinned mode already says what it is on the dropdown trigger.
	const isIdSearch = searchMode === "auto" && isLogIdSearch(localSearch);

	return (
		// justify-between only once the row can hold everything: while the controls
		// wrap, spreading them pushes the last row's two icon buttons to opposite
		// edges of the card and burns a whole row on two buttons. While wrapped, the
		// text buttons and the date picker grow instead, so each row fills evenly.
		<div className="flex grow flex-wrap items-center justify-start gap-2 @4xl/logs-header:flex-nowrap @4xl/logs-header:justify-between">
			<Button
				data-testid="logs-refresh-btn"
				variant="outline"
				size="sm"
				className="h-7.5 flex-1 disabled:opacity-100 @4xl/logs-header:flex-none"
				onClick={() => {
					fetchLogs();
					fetchStats();
					fetchHistogram();
				}}
				disabled={loading}
			>
				<RefreshCw className={`h-4 w-4 ${loading ? "animate-spin" : ""}`} />
				{t("labels.refresh")}
			</Button>
			<Button
				data-testid="logs-live-btn"
				variant={polling ? "default" : "outline"}
				size="sm"
				className="h-7.5 flex-1 @4xl/logs-header:flex-none"
				onClick={() => onPollToggle(!polling)}
			>
				{polling ? <Radio className="h-4 w-4 animate-pulse" /> : <Radio className="h-4 w-4" />}
				{t("labels.live")}
			</Button>
			<Tooltip>
				<TooltipTrigger asChild>
					<Button
						data-testid="logs-group-chains-btn"
						variant={grouped ? "default" : "outline"}
						size="sm"
						className="h-7.5 flex-1 @4xl/logs-header:flex-none"
						onClick={() => onGroupedToggle(!grouped)}
					>
						<ListTree className="h-4 w-4" />
						{t("labels.group")}
					</Button>
				</TooltipTrigger>
				<TooltipContent sideOffset={6} className="max-w-64">
					{t("logs.groupTooltip")
						.split("\n\n")
						.map((part, i, arr) => (
							<span key={i}>
								{part}
								{i < arr.length - 1 ? (
									<>
										<br />
										<br />
									</>
								) : null}
							</span>
						))}
				</TooltipContent>
			</Tooltip>
			{/* Full width while the row wraps, so the search field owns its own line
			    instead of squeezing to its 12rem minimum beside the date picker. */}
			<div className="border-input flex h-7.5 min-w-[12rem] flex-1 basis-full items-center overflow-hidden rounded-sm border @4xl/logs-header:basis-auto">
				<Search className="mr-2 ml-2 size-4 shrink-0" />
				<Input
					type="text"
					data-testid="logs-search-input"
					className="!h-7 rounded-tl-none rounded-tr-sm rounded-br-sm rounded-bl-none border-none bg-slate-50 shadow-none outline-none focus-visible:ring-0"
					placeholder={t(`logs.searchPlaceholders.${searchMode}`)}
					value={localSearch}
					onChange={(e) => handleSearchChange(e.target.value, searchMode)}
				/>
				{isIdSearch && (
					<Tooltip>
						<TooltipTrigger asChild>
							<Badge variant="secondary" className="mr-2 shrink-0 px-1.5 py-0 text-[10px]" data-testid="logs-search-id-badge">
								ID
							</Badge>
						</TooltipTrigger>
						<TooltipContent sideOffset={6} className="max-w-64">
							{t("logs.exactIdSearchHint")}
						</TooltipContent>
					</Tooltip>
				)}
				<DropdownMenu>
					<DropdownMenuTrigger asChild>
						<Button
							variant="ghost"
							size="sm"
							className={cn("text-muted-foreground h-7 shrink-0 rounded-none text-xs", !canSearchContent && "hidden")}
							title={t("logs.searchModeHint")}
							data-testid="logs-search-mode-trigger"
						>
							{t(`logs.searchModes.${searchMode}`)}
							<ChevronDown className="size-3" />
						</Button>
					</DropdownMenuTrigger>
					<DropdownMenuContent align="end" className="w-44">
						<DropdownMenuRadioGroup value={searchMode} onValueChange={(value) => handleSearchModeChange(value as LogSearchMode)}>
							<DropdownMenuRadioItem value="auto" className="text-xs" data-testid="logs-search-mode-auto">
								{t("logs.searchModeOptions.auto")}
							</DropdownMenuRadioItem>
							<DropdownMenuRadioItem value="content" className="text-xs" data-testid="logs-search-mode-content">
								{t("logs.searchModeOptions.content")}
							</DropdownMenuRadioItem>
							<DropdownMenuRadioItem value="request_id" className="text-xs" data-testid="logs-search-mode-request-id">
								{t("logs.searchModeOptions.request_id")}
							</DropdownMenuRadioItem>
						</DropdownMenuRadioGroup>
					</DropdownMenuContent>
				</DropdownMenu>
			</div>

			<DateTimePickerWithRange
				className="flex-1 @4xl/logs-header:flex-none"
				buttonClassName="w-full @4xl/logs-header:w-auto"
				triggerTestId="filter-date-range"
				dateTime={{ from: startTime, to: endTime }}
				predefinedPeriod={period || undefined}
				showTimezone
				timezone={timezone}
				onTimezoneChange={setTimezone}
				onDateTimeUpdate={(p) => {
					setStartTime(p.from);
					setEndTime(p.to);
					onPeriodChange(undefined, p.from, p.to);
				}}
				preDefinedPeriods={TIME_PERIODS}
				onPredefinedPeriodChange={(periodValue) => {
					if (!periodValue) return;
					const { from, to } = getRangeForPeriod(periodValue);
					setStartTime(from);
					setEndTime(to);
					// Relative period: store it in URL and update timestamps via parent
					onPeriodChange(periodValue, from, to);
				}}
			/>
			<DropdownMenu>
				<DropdownMenuTrigger asChild>
					<Button
						variant="outline"
						size="sm"
						className="h-7.5 w-7.5"
						aria-label={t("logs.moreActions")}
						data-testid="logs-more-actions-btn"
					>
						<MoreVertical className="h-4 w-4" aria-hidden="true" />
					</Button>
				</DropdownMenuTrigger>
				<DropdownMenuContent align="end" className="w-64">
					<DropdownMenuItem
						className="cursor-pointer items-start"
						onMouseEnter={() => void loadLogsExportDialog()}
						onFocus={() => void loadLogsExportDialog()}
						onSelect={() => setExportDialogOpen(true)}
						data-testid="logs-export-btn"
					>
						<Download className="mt-0.5" />
						<div className="flex flex-col">
							<span>{t("logs.export.exportCsv")}</span>
							<span className="text-muted-foreground text-xs">{t("logs.export.menuDescription")}</span>
						</div>
					</DropdownMenuItem>
					{/* While a job runs this doubles as the cancel control, so the run can
					    still be stopped if the progress toast was dismissed. */}
					<DropdownMenuItem
						className="cursor-pointer items-start"
						disabled={recalcCancelRequested}
						onMouseEnter={() => {
							if (!isRecalcRunning) void loadRecalculateCostDialog();
						}}
						onFocus={() => {
							if (!isRecalcRunning) void loadRecalculateCostDialog();
						}}
						onSelect={() => {
							if (isRecalcRunning) {
								void handleCancelRecalculate();
								return;
							}
							setRecalcDialogOpen(true);
						}}
					>
						{isRecalcRunning ? <RefreshCw className="mt-0.5 animate-spin" /> : <Calculator className="mt-0.5" />}
						<div className="flex flex-col">
							<span>
								{recalcCancelRequested
									? t("logs.recalc.cancelling")
									: isRecalcRunning
										? t("logs.recalc.cancelRecalculation")
										: t("logs.recalc.recalculateCosts")}
							</span>
							<span className="text-muted-foreground text-xs">
								{recalcCancelRequested
									? t("logs.recalc.hintCancelling")
									: isRecalcRunning
										? t("logs.recalc.hintRunning")
										: t("logs.recalc.hintIdle")}
							</span>
						</div>
					</DropdownMenuItem>
				</DropdownMenuContent>
			</DropdownMenu>
			<ColumnConfigDropdown
				entries={columnEntries}
				labels={columnLabels}
				onToggleVisibility={onToggleColumnVisibility}
				onReset={onResetColumns}
			/>

			<LazyMount open={recalcDialogOpen}>
				<RecalculateCostDialog
					open={recalcDialogOpen}
					onOpenChange={setRecalcDialogOpen}
					filters={filters}
					totalLogs={totalLogs}
					onConfirm={handleRecalculateCosts}
				/>
			</LazyMount>

			<LazyMount open={exportDialogOpen}>
				<LogsExportDialog
					open={exportDialogOpen}
					onOpenChange={setExportDialogOpen}
					filters={filters}
					currentPageLogs={currentPageLogs}
					totalLogs={totalLogs}
					sortBy={sortBy}
					order={order}
					grouped={grouped}
				/>
			</LazyMount>
		</div>
	);
}

// startRecalculateCostJob enqueues a background recalculation (or attaches to the
// one already running) and returns its status. A 202 means a new job started; a
// 409 means one was already in flight and its status is returned instead.
async function startRecalculateCostJob(
	filters: LogFiltersType,
	missingCostOnly: boolean,
): Promise<{ status: RecalcJobStatus; alreadyRunning: boolean }> {
	const headers: Record<string, string> = {
		"Content-Type": "application/json",
	};
	const tempToken = getActiveTempToken();
	if (tempToken) {
		headers["X-Bifrost-Temp-Token"] = tempToken;
	}

	const response = await fetch(`${getApiBaseUrl()}/logs/recalculate-cost`, {
		method: "POST",
		credentials: "include",
		headers,
		// Override the page's own missing_cost_only filter with the mode chosen in the dialog.
		body: JSON.stringify({ filters: { ...withPeriodTimezone(filters), missing_cost_only: missingCostOnly } }),
	});

	// 202 Accepted (new job) and 409 Conflict (already running) both carry a status.
	if (response.status === 202 || response.status === 409) {
		const status = (await response.json()) as RecalcJobStatus;
		return { status, alreadyRunning: response.status === 409 };
	}
	throw await readRecalculateCostError(response);
}

async function readRecalculateCostError(response: Response): Promise<Error> {
	try {
		return parseRecalculateCostStreamError(await response.text());
	} catch {
		return new Error(i18n.t("logs.recalc.errorGenericStatus", { ns: "observability", status: response.status }));
	}
}

function parseRecalculateCostStreamError(data: string): Error {
	try {
		const parsed = JSON.parse(data) as { error?: { message?: string }; message?: string };
		return new Error(parsed.error?.message || parsed.message || i18n.t("logs.recalc.errorGeneric", { ns: "observability" }));
	} catch {
		return new Error(data || i18n.t("logs.recalc.errorGeneric", { ns: "observability" }));
	}
}