import { LogsVolumeChart } from "@/app/workspace/logs/views/logsVolumeChart";
import { useTimezonePreference } from "@/lib/hooks/useTimezonePreference";
import { MCPFilterSidebar } from "@/components/filters/mcpFilterSidebar";
import FullPageLoader from "@/components/fullPageLoader";
import { useColumnConfig } from "@/components/table";
import { Alert, AlertDescription } from "@/components/ui/alert";
import { LazyMount, usePrefetchWhenIdle } from "@/components/ui/lazyMount";
import { useCustomAppIcons } from "@/hooks/useCustomAppIcons";
import {
	getErrorMessage,
	useDeleteMCPLogsMutation,
	useGetMCPCostHistogramQuery,
	useGetMCPHistogramQuery,
	useGetMCPLatencyHistogramQuery,
	useGetMCPLogsQuery,
	useGetMCPLogsStatsQuery,
} from "@/lib/store";
import { useTranslation } from "react-i18next";
import { useLazyGetMCPLogByIdQuery, useLazyGetMCPLogsQuery } from "@/lib/store/apis/mcpLogsApi";
import type { MCPToolLogEntry, MCPToolLogFilters, Pagination } from "@/lib/types/logs";
import { dateUtils } from "@/lib/types/logs";
import { getLiveToggleState } from "@/lib/utils/timeRange";
import { RbacOperation, RbacResource, useRbac } from "@enterprise/lib";
import { permittedContentSearch } from "@/lib/utils/logContentSearch";
import { useLocation } from "@tanstack/react-router";
import { AlertCircle } from "lucide-react";
import { parseAsSafeArrayOf, parseAsSafeString } from "@/lib/queryParamsParser";
import { parseAsArrayOf, parseAsBoolean, parseAsInteger, parseAsString, useQueryStates } from "nuqs";
import { lazy, useCallback, useEffect, useMemo, useRef, useState } from "react";
import { createMCPColumns } from "./views/columns";
import { MCPEmptyState } from "./views/emptyState";
import { McpHeaderView } from "./views/mcpHeaderView";
import { MCPMetricStrip } from "./views/mcpMetricStrip";
import { MCPLogsDataTable } from "./views/mcpLogsTable";
import { pollWhileVisible } from "@/lib/store/polling";

const loadMCPLogDetailSheet = () => import("./views/mcpLogDetailsSheet");
const MCPLogDetailSheet = lazy(() => loadMCPLogDetailSheet().then((mod) => ({ default: mod.MCPLogDetailSheet })));

export default function MCPLogsPage() {
	usePrefetchWhenIdle(loadMCPLogDetailSheet);
	const { t } = useTranslation("observability");
	const [error, setError] = useState<string | null>(null);
	const [showEmptyState, setShowEmptyState] = useState(false);
	const hasCheckedEmptyState = useRef(false);
	const hasDeleteAccess = useRbac(RbacResource.MCPLogs, RbacOperation.Delete);
	const hasRevealAccess = useRbac(RbacResource.Logs, RbacOperation.Reveal);
	// The search box only searches tool arguments and results, which the server refuses without MCPLogs ViewContent.
	const canSearchContent = useRbac(RbacResource.MCPLogs, RbacOperation.ViewContent);

	const [deleteLogs] = useDeleteMCPLogsMutation();
	// Lazy query kept only for handleLogNavigate (fetches adjacent pages on demand)
	const [triggerGetLogs] = useLazyGetMCPLogsQuery();
	const [triggerGetLogById] = useLazyGetMCPLogByIdQuery();
	const [fetchedLog, setFetchedLog] = useState<MCPToolLogEntry | null>(null);
	const activeLogFetchId = useRef<string | null>(null);

	// Track if user has manually modified the time range
	const userModifiedTimeRange = useRef<boolean>(false);

	const defaultTimeRange = useMemo(() => dateUtils.getDefaultTimeRange(), []);

	const { search } = useLocation();
	const hasExplicitTimeRange = (search as Record<string, unknown>)?.start_time && (search as Record<string, unknown>)?.end_time;

	// URL state management
	const [urlState, setUrlState] = useQueryStates(
		{
			tool_names: parseAsArrayOf(parseAsString).withDefault([]),
			user_ids: parseAsArrayOf(parseAsString).withDefault([]),
			team_ids: parseAsArrayOf(parseAsString).withDefault([]),
			customer_ids: parseAsArrayOf(parseAsString).withDefault([]),
			business_unit_ids: parseAsArrayOf(parseAsString).withDefault([]),
			entity: parseAsSafeArrayOf.withDefault([]),
			project_ids: parseAsArrayOf(parseAsString).withDefault([]),
			device_ids: parseAsArrayOf(parseAsString).withDefault([]),
			apps: parseAsArrayOf(parseAsString).withDefault([]),

			server_labels: parseAsArrayOf(parseAsString).withDefault([]),
			status: parseAsArrayOf(parseAsString).withDefault([]),
			virtual_key_ids: parseAsArrayOf(parseAsString).withDefault([]),
			agent_names: parseAsArrayOf(parseAsString).withDefault([]),
			session_id: parseAsSafeString.withDefault(""),
			agent_correlation_id: parseAsSafeString.withDefault(""),
			round_trip_id: parseAsSafeString.withDefault(""),
			content_search: parseAsSafeString.withDefault(""),
			start_time: parseAsInteger.withDefault(defaultTimeRange.startTime),
			end_time: parseAsInteger.withDefault(defaultTimeRange.endTime),
			limit: parseAsInteger.withDefault(50),
			offset: parseAsInteger.withDefault(0),
			sort_by: parseAsString.withDefault("timestamp"),
			order: parseAsString.withDefault("desc"),
			polling: parseAsBoolean.withDefault(true).withOptions({ clearOnDefault: false }),
			period: parseAsString.withDefault(hasExplicitTimeRange ? "" : "1h").withOptions({ clearOnDefault: false }),
			selected_log: parseAsString.withDefault(""),
		},
		{
			history: "push",
			shallow: false,
		},
	);

	const selectedLogId = urlState.selected_log || null;
	const polling = urlState.polling;
	const [isChartOpen, setIsChartOpen] = useState(true);

	const [timezone] = useTimezonePreference();
	// Convert URL state to filters and pagination for API calls.
	// When period is set, send it to the backend so the server computes the time window fresh
	// on every request. For custom absolute ranges (period === "") use the stored timestamps.
	const filters: MCPToolLogFilters = useMemo(
		() => ({
			timezone,
			tool_names: urlState.tool_names,
			user_ids: urlState.user_ids,
			team_ids: urlState.team_ids,
			customer_ids: urlState.customer_ids,
			business_unit_ids: urlState.business_unit_ids,
			entity: urlState.entity,
			project_ids: urlState.project_ids,
			device_ids: urlState.device_ids,
			apps: urlState.apps,

			server_labels: urlState.server_labels,
			status: urlState.status,
			virtual_key_ids: urlState.virtual_key_ids,
			agent_names: urlState.agent_names,
			session_id: urlState.session_id,
			agent_correlation_id: urlState.agent_correlation_id,
			round_trip_id: urlState.round_trip_id,
			content_search: permittedContentSearch(urlState.content_search, canSearchContent),
			...(urlState.period
				? { period: urlState.period }
				: {
						start_time: dateUtils.toISOString(urlState.start_time),
						end_time: dateUtils.toISOString(urlState.end_time),
					}),
		}),
		[
			timezone,
			urlState.tool_names,
			urlState.user_ids,
			urlState.team_ids,
			urlState.customer_ids,
			urlState.business_unit_ids,
			urlState.entity,
			urlState.project_ids,
			urlState.device_ids,
			urlState.apps,
			urlState.server_labels,
			urlState.status,
			urlState.virtual_key_ids,
			urlState.agent_names,
			urlState.session_id,
			urlState.agent_correlation_id,
			urlState.round_trip_id,
			urlState.content_search,
			canSearchContent,
			urlState.period,
			urlState.start_time,
			urlState.end_time,
		],
	);

	const pagination: Pagination = useMemo(
		() => ({
			limit: urlState.limit,
			offset: urlState.offset,
			sort_by: urlState.sort_by as "timestamp" | "latency",
			order: urlState.order as "asc" | "desc",
		}),
		[urlState.limit, urlState.offset, urlState.sort_by, urlState.order],
	);

	const {
		data: logsData,
		isLoading: logsIsLoading,
		isFetching: logsIsFetching,
		error: logsError,
		refetch: refetchLogs,
	} = useGetMCPLogsQuery(
		{ filters, pagination },
		{
			...pollWhileVisible(showEmptyState || polling ? 10000 : 0),
		},
	);

	const {
		data: statsData,
		isFetching: statsIsFetching,
		error: statsError,
		refetch: refetchStats,
	} = useGetMCPLogsStatsQuery(
		{ filters, comparePrevious: true },
		{
			...pollWhileVisible(polling ? 10000 : 0),
		},
	);

	// The volume histogram feeds the volume chart and the executions sparkline; the cost and latency
	// histograms feed the strip's cost and latency tiles, as on the LLM logs page.
	const {
		data: histogram,
		isLoading: histogramIsLoading,
		isFetching: histogramIsFetching,
		refetch: refetchHistogram,
	} = useGetMCPHistogramQuery(
		{ filters },
		{
			...pollWhileVisible(polling ? 10000 : 0),
		},
	);
	const {
		data: costHistogram,
		isFetching: costHistogramIsFetching,
		refetch: refetchCostHistogram,
	} = useGetMCPCostHistogramQuery(
		{ filters },
		{
			...pollWhileVisible(polling ? 10000 : 0),
		},
	);
	const {
		data: latencyHistogram,
		isFetching: latencyHistogramIsFetching,
		refetch: refetchLatencyHistogram,
	} = useGetMCPLatencyHistogramQuery(
		{ filters },
		{
			...pollWhileVisible(polling ? 10000 : 0),
		},
	);

	const refreshAllData = useCallback(() => {
		refetchLogs();
		refetchStats();
		refetchHistogram();
		refetchCostHistogram();
		refetchLatencyHistogram();
	}, [refetchLogs, refetchStats, refetchHistogram, refetchCostHistogram, refetchLatencyHistogram]);

	const handleTimeRangeChange = useCallback(
		(startTime: number, endTime: number) => {
			userModifiedTimeRange.current = true;
			setUrlState({
				period: "",
				start_time: startTime,
				end_time: endTime,
				offset: 0,
				polling: false,
			});
		},
		[setUrlState],
	);

	const handleResetZoom = useCallback(() => {
		const now = Math.floor(Date.now() / 1000);
		const oneHour = now - 1 * 60 * 60;
		setUrlState({
			period: "1h",
			start_time: oneHour,
			end_time: now,
			offset: 0,
			polling: true,
		});
	}, [setUrlState]);

	const isZoomed = useMemo(() => {
		if (urlState.period) return false;
		const currentRange = urlState.end_time - urlState.start_time;
		const defaultRange = 1 * 60 * 60;
		return currentRange < defaultRange * 0.9;
	}, [urlState.start_time, urlState.end_time, urlState.period]);

	// Derive data directly from RTK
	const logs = logsData?.logs ?? [];
	const totalItems = logsData?.pagination?.total_count ?? 0;

	const selectedLogFromPage = useMemo(
		() => (selectedLogId ? (logs.find((l) => l.id === selectedLogId) ?? null) : null),
		[selectedLogId, logs],
	);

	// A shared link can name a log outside the current page (older than the
	// default 1h window, or pushed off the page by newer logs). Fetch it by id
	// so the sheet still opens.
	useEffect(() => {
		if (!selectedLogId || selectedLogFromPage) {
			setFetchedLog(null);
			activeLogFetchId.current = null;
			return;
		}
		const fetchId = selectedLogId;
		activeLogFetchId.current = fetchId;
		triggerGetLogById(selectedLogId).then((result) => {
			if (activeLogFetchId.current === fetchId) {
				if (result.data) {
					setFetchedLog(result.data);
				} else if (result.error) {
					setError(getErrorMessage(result.error));
				}
			}
		});
	}, [selectedLogId, selectedLogFromPage, triggerGetLogById]);

	const selectedLog = selectedLogFromPage ?? fetchedLog;

	// Set showEmptyState on first response; clear it as soon as logs appear.
	useEffect(() => {
		if (!logsData) return;
		if (!hasCheckedEmptyState.current) {
			setShowEmptyState(!logsData.has_logs);
			hasCheckedEmptyState.current = true;
		} else if (showEmptyState && logsData.has_logs) {
			setShowEmptyState(false);
		}
	}, [logsData, showEmptyState]);

	// Helper to update filters in URL
	const setFilters = useCallback(
		(newFilters: MCPToolLogFilters) => {
			const timeChanged = newFilters.start_time !== undefined || newFilters.end_time !== undefined;
			if (timeChanged) userModifiedTimeRange.current = true;

			setUrlState({
				...(timeChanged && { period: "" }),
				tool_names: newFilters.tool_names || [],
				user_ids: newFilters.user_ids || [],
				team_ids: newFilters.team_ids || [],
				customer_ids: newFilters.customer_ids || [],
				business_unit_ids: newFilters.business_unit_ids || [],
				entity: newFilters.entity || [],
				project_ids: newFilters.project_ids || [],
				device_ids: newFilters.device_ids || [],
				apps: newFilters.apps || [],

				server_labels: newFilters.server_labels || [],
				status: newFilters.status || [],
				virtual_key_ids: newFilters.virtual_key_ids || [],
				agent_names: newFilters.agent_names || [],
				session_id: newFilters.session_id || "",
				agent_correlation_id: newFilters.agent_correlation_id || "",
				round_trip_id: newFilters.round_trip_id || "",
				content_search: newFilters.content_search || "",
				start_time: newFilters.start_time ? dateUtils.toUnixTimestamp(new Date(newFilters.start_time)) : undefined,
				end_time: newFilters.end_time ? dateUtils.toUnixTimestamp(new Date(newFilters.end_time)) : undefined,
				offset: 0,
			});
		},
		[setUrlState],
	);

	// Helper to update pagination in URL
	const setPagination = useCallback(
		(newPagination: Pagination) => {
			setUrlState({
				limit: newPagination.limit,
				offset: newPagination.offset,
				sort_by: newPagination.sort_by,
				order: newPagination.order,
			});
		},
		[setUrlState],
	);

	const handleDelete = useCallback(
		async (log: MCPToolLogEntry) => {
			if (!hasDeleteAccess) throw new Error("No delete access");
			try {
				await deleteLogs({ ids: [log.id] }).unwrap();
				if (urlState.selected_log === log.id) {
					setUrlState({ selected_log: "" });
				}
				refreshAllData();
			} catch (err) {
				const errorMessage = getErrorMessage(err);
				setError(errorMessage);
				throw new Error(errorMessage);
			}
		},
		[deleteLogs, hasDeleteAccess, urlState.selected_log, setUrlState, refreshAllData],
	);

	const handlePeriodChange = useCallback(
		(p?: string, from?: Date, to?: Date) => {
			if (p) {
				setUrlState({
					period: p,
					offset: 0,
					polling: true,
				});
			} else if (from && to) {
				setUrlState({
					start_time: Math.floor(from.getTime() / 1000),
					end_time: Math.floor(to.getTime() / 1000),
					offset: 0,
					polling: false,
					period: "",
				});
			}
		},
		[setUrlState],
	);

	const handlePollToggle = useCallback(
		(enabled: boolean) => {
			const next = getLiveToggleState(enabled, urlState.period);
			setUrlState(next);
			// A period change alters the query args, which fetches on its own.
			if (enabled && !next.period) refreshAllData();
		},
		[setUrlState, refreshAllData, urlState.period],
	);

	const customAppIcons = useCustomAppIcons();

	const columns = useMemo(
		() => createMCPColumns(handleDelete, hasDeleteAccess, customAppIcons, t),
		[customAppIcons, handleDelete, hasDeleteAccess, t],
	);

	const columnIds = useMemo(
		() => columns.map((col) => ("id" in col && col.id ? col.id : "accessorKey" in col ? String(col.accessorKey) : "")).filter(Boolean),
		[columns],
	);

	const {
		entries: columnEntries,
		columnOrder,
		columnVisibility,
		columnPinning,
		toggleVisibility: toggleColumnVisibility,
		togglePin: toggleColumnPin,
		reorder: reorderColumns,
		reset: resetColumns,
	} = useColumnConfig({
		columnIds,
		paramName: "mcp_cols",
		storageKey: "bifrost.mcp_logs.cols",
		defaultHidden: ["virtual_key", "customer", "business_unit", "project", "device"],
		fixedColumns: hasDeleteAccess ? { right: ["actions"] } : undefined,
	});

	const MCP_COLUMN_LABELS: Record<string, string> = useMemo(
		() => ({
			timestamp: t("labels.time"),
			tool_name: t("labels.toolName"),
			server_label: t("labels.server"),
			source: t("labels.source"),
			user: t("labels.user"),
			team: t("labels.team"),
			customer: t("labels.customer"),
			business_unit: t("labels.businessUnit"),
			project: t("labels.project"),
			device: t("labels.device"),
			latency: t("labels.latency"),
			cost: t("labels.cost"),
			virtual_key: t("labels.virtualKey"),
		}),
		[t],
	);

	const selectedLogIndex = useMemo(() => (selectedLogId ? logs.findIndex((l) => l.id === selectedLogId) : -1), [selectedLogId, logs]);

	const handleLogNavigate = useCallback(
		(direction: "prev" | "next") => {
			const replaceHistory = { history: "replace" as const };
			const currentLogId = selectedLogId || "";
			if (direction === "prev") {
				if (selectedLogIndex > 0) {
					setUrlState({ selected_log: logs[selectedLogIndex - 1].id }, replaceHistory);
				} else if (pagination.offset > 0) {
					const newOffset = Math.max(0, pagination.offset - pagination.limit);
					setUrlState({ offset: newOffset, selected_log: "" }, replaceHistory);
					triggerGetLogs({
						filters,
						pagination: { ...pagination, offset: newOffset },
					}).then((result) => {
						const pageLogs = result.data?.logs;
						if (pageLogs?.length) {
							setUrlState({ selected_log: pageLogs[pageLogs.length - 1].id }, replaceHistory);
						} else if (result.error) {
							setUrlState({ offset: pagination.offset, selected_log: currentLogId }, replaceHistory);
							setError(getErrorMessage(result.error));
						}
					});
				}
			} else {
				if (selectedLogIndex >= 0 && selectedLogIndex < logs.length - 1) {
					setUrlState({ selected_log: logs[selectedLogIndex + 1].id }, replaceHistory);
				} else if (pagination.offset + pagination.limit < totalItems) {
					const newOffset = pagination.offset + pagination.limit;
					setUrlState({ offset: newOffset, selected_log: "" }, replaceHistory);
					triggerGetLogs({
						filters,
						pagination: { ...pagination, offset: newOffset },
					}).then((result) => {
						const pageLogs = result.data?.logs;
						if (pageLogs?.length) {
							setUrlState({ selected_log: pageLogs[0].id }, replaceHistory);
						} else if (result.error) {
							setUrlState({ offset: pagination.offset, selected_log: currentLogId }, replaceHistory);
							setError(getErrorMessage(result.error));
						}
					});
				}
			}
		},
		[selectedLogId, selectedLogIndex, logs, pagination, totalItems, filters, setUrlState, triggerGetLogs],
	);

	const displayError = error ?? (logsError ? getErrorMessage(logsError as Parameters<typeof getErrorMessage>[0]) : null);

	return (
		<div className="dark:bg-card bg-white">
			{logsIsLoading ? (
				<FullPageLoader />
			) : showEmptyState ? (
				<MCPEmptyState error={displayError} />
			) : (
				// Below lg the page scrolls and each section keeps its natural height, as on the LLM
				// logs page; from lg up the fixed-height, inner-scrolling layout is unchanged.
				<div className="no-padding-parent no-border-parent h-[calc(var(--app-content-viewport)_-_var(--app-bottom-padding))] overflow-y-auto lg:overflow-y-visible">
					<div className="bg-background flex min-h-full w-full gap-3 lg:h-full">
						{/* Sidebar Filters */}
						<MCPFilterSidebar filters={filters} onFiltersChange={setFilters} />

						{/* Main Content */}
						<div className="bg-card flex min-w-0 flex-1 flex-col gap-2 rounded-md border lg:overflow-hidden">
							<div className="@container/mcp-logs-header p-4 pb-0">
								<McpHeaderView
									canSearchContent={canSearchContent}
									filters={filters}
									onFiltersChange={setFilters}
									period={urlState.period}
									onPeriodChange={handlePeriodChange}
									polling={polling}
									onPollToggle={handlePollToggle}
									onRefresh={refreshAllData}
									loading={logsIsFetching}
									columnEntries={columnEntries}
									columnLabels={MCP_COLUMN_LABELS}
									onToggleColumnVisibility={toggleColumnVisibility}
									onResetColumns={resetColumns}
								/>
							</div>
							<div className="px-4">
								{/* The stats and histograms resolve independently, so the strip is dimmed until they all agree
							    on the current filters, as on the LLM and Relay pages. */}
								<MCPMetricStrip
									stats={statsData}
									histogram={histogram}
									costHistogram={costHistogram}
									latencyHistogram={latencyHistogram}
									loading={statsIsFetching || histogramIsFetching || costHistogramIsFetching || latencyHistogramIsFetching}
									error={statsError}
								/>

								<div className="mt-2">
									<LogsVolumeChart
										data={histogram ?? null}
										loading={histogramIsLoading}
										onTimeRangeChange={handleTimeRangeChange}
										onResetZoom={handleResetZoom}
										isZoomed={isZoomed}
										startTime={urlState.start_time}
										endTime={urlState.end_time}
										period={urlState.period}
										isOpen={isChartOpen}
										onOpenChange={setIsChartOpen}
									/>
								</div>

								{displayError && (
									<Alert variant="destructive" className="shrink-0">
										<AlertCircle className="h-4 w-4" />
										<AlertDescription>{displayError}</AlertDescription>
									</Alert>
								)}
							</div>

							{/* Keeps the table usable on a scrolling page instead of a few rows tall. */}
							<div className="flex min-h-[28rem] flex-1 flex-col lg:min-h-0">
								<MCPLogsDataTable
									columns={columns}
									data={logs}
									totalItems={totalItems}
									loading={logsIsFetching}
									pagination={pagination}
									onPaginationChange={setPagination}
									onRowClick={(row, columnId) => {
										if (columnId === "actions") return;
										setUrlState({ selected_log: row.id }, { history: "replace" });
									}}
									onRefresh={refreshAllData}
									polling={polling}
									columnEntries={columnEntries}
									columnOrder={columnOrder}
									columnVisibility={columnVisibility}
									columnPinning={columnPinning}
									onToggleColumnVisibility={toggleColumnVisibility}
									onTogglePin={toggleColumnPin}
									onReorderColumns={reorderColumns}
								/>
							</div>
						</div>

						{/* Log Detail Sheet */}
						<LazyMount open={selectedLogId !== null}>
							<MCPLogDetailSheet
								log={selectedLog}
								open={selectedLogId !== null}
								onOpenChange={(open) => !open && setUrlState({ selected_log: "" }, { history: "replace" })}
								handleDelete={hasDeleteAccess ? handleDelete : undefined}
								canReveal={hasRevealAccess}
								onNavigate={handleLogNavigate}
								hasPrev={selectedLogIndex > 0 || (selectedLogIndex !== -1 && pagination.offset > 0)}
								hasNext={
									selectedLogIndex !== -1 && (selectedLogIndex < logs.length - 1 || pagination.offset + pagination.limit < totalItems)
								}
							/>
						</LazyMount>
					</div>
				</div>
			)}
		</div>
	);
}