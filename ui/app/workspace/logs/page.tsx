import { useTimezonePreference } from "@/lib/hooks/useTimezonePreference";
import { createColumns } from "@/app/workspace/logs/views/columns";
import { EmptyState } from "@/app/workspace/logs/views/emptyState";
import { LogsHeaderView } from "@/app/workspace/logs/views/logsHeaderView";
import { LogsDataTable } from "@/app/workspace/logs/views/logsTable";
import { LogsVolumeChart } from "@/app/workspace/logs/views/logsVolumeChart";
import { MetricStrip } from "@/app/workspace/logs/views/metricStrip";
import { LogsFilterSidebar } from "@/components/filters/logsFilterSidebar";
import { useColumnConfig } from "@/components/table";
import { Alert, AlertDescription } from "@/components/ui/alert";
import { LazyMount, usePrefetchWhenIdle } from "@/components/ui/lazyMount";
import { useCustomAppIcons } from "@/hooks/useCustomAppIcons";
import {
	getErrorMessage,
	useDeleteLogsMutation,
	useGetAvailableFilterDataQuery,
	useGetLogsCostHistogramQuery,
	useGetLogsHistogramQuery,
	useGetLogsLatencyHistogramQuery,
	useGetLogsQuery,
	useGetLogsStatsQuery,
} from "@/lib/store";
import { useLazyGetLogByIdQuery, useLazyGetLogsQuery } from "@/lib/store/apis/logsApi";
import type { DisplayLogEntry, LogEntry, LogFilters, Pagination } from "@/lib/types/logs";
import { dateUtils } from "@/lib/types/logs";
import { RbacOperation, RbacResource, useRbac } from "@enterprise/lib";
import { permittedContentSearch } from "@/lib/utils/logContentSearch";
import { useLocation } from "@tanstack/react-router";
import { AlertCircle } from "lucide-react";
import { readTablePageSizePreference } from "@/lib/hooks/useTablePageSizePreference";
import { parseAsSafeArrayOf, parseAsSafeString } from "@/lib/queryParamsParser";
import { parseMetadataFiltersParam } from "@/lib/utils/metadataFilters";
import { getLiveToggleState } from "@/lib/utils/timeRange";
import { parseAsBoolean, parseAsFloat, parseAsInteger, parseAsString, useQueryStates } from "nuqs";
import { lazy, useCallback, useEffect, useMemo, useRef, useState } from "react";
import { useTranslation } from "react-i18next";
import { pollWhileVisible } from "@/lib/store/polling";

const loadLogDetailSheet = () => import("@/app/workspace/logs/sheets/logDetailsSheet");
const loadSessionDetailsSheet = () => import("@/app/workspace/logs/sheets/sessionDetailsSheet");
const LogDetailSheet = lazy(() => loadLogDetailSheet().then((mod) => ({ default: mod.LogDetailSheet })));
const SessionDetailsSheet = lazy(() => loadSessionDetailsSheet().then((mod) => ({ default: mod.SessionDetailsSheet })));

// A fallback chain is a handful of attempts, so one page covers every realistic
// chain. Capped at the list endpoint's own maximum.
const chainChildrenPageLimit = 1000;

export default function LogsPage() {
	usePrefetchWhenIdle(loadLogDetailSheet, loadSessionDetailsSheet);
	const { t } = useTranslation("observability");
	const [error, setError] = useState<string | null>(null);
	const [showEmptyState, setShowEmptyState] = useState(false);
	const hasCheckedEmptyState = useRef(false);

	const hasDeleteAccess = useRbac(RbacResource.Logs, RbacOperation.Delete);
	const hasRevealAccess = useRbac(RbacResource.Logs, RbacOperation.Reveal);
	const canSearchContent = useRbac(RbacResource.Logs, RbacOperation.ViewContent);

	const [deleteLogs] = useDeleteLogsMutation();
	// Lazy query kept only for handleLogNavigate (fetches adjacent pages on demand)
	const [triggerGetLogs] = useLazyGetLogsQuery();

	const [selectedSessionId, setSelectedSessionId] = useState<string | null>(null);
	const [sessionHighlightedLogId, setSessionHighlightedLogId] = useState<string | null>(null);
	// Stable handler so SessionDetailsSheet's loadSessionPage useCallback doesn't
	// recreate on every parent re-render. Without this, every live WebSocket log
	// tick would re-render LogsPage, hand the sheet a fresh inline arrow, recreate
	// loadSessionPage, and trip the reset effect — wiping sessionLogs and
	// refetching from offset 0 while the sheet is open.
	const handleSessionSheetOpenChange = useCallback((open: boolean) => {
		if (!open) {
			setSelectedSessionId(null);
			setSessionHighlightedLogId(null);
		}
	}, []);
	const [isChartOpen, setIsChartOpen] = useState(true);
	const [triggerGetLogById] = useLazyGetLogByIdQuery();
	const [fetchedLog, setFetchedLog] = useState<LogEntry | null>(null);

	// Track if user has manually modified the time range
	const userModifiedTimeRange = useRef<boolean>(false);

	// Memoize default time range to prevent recalculation on every render
	// This is crucial to avoid triggering refetches when the sheet opens/closes
	const defaultTimeRange = useMemo(() => dateUtils.getDefaultTimeRange(), []);

	const { search } = useLocation();
	const hasExplicitTimeRange = (search as Record<string, unknown>)?.start_time && (search as Record<string, unknown>)?.end_time;

	const initialPageSize = useMemo(() => readTablePageSizePreference("bifrost.logs.pageSize"), []);

	// URL state management with nuqs - all filters and pagination in URL
	const [urlState, setUrlState] = useQueryStates(
		{
			parent_request_id: parseAsString.withDefault(""),
			providers: parseAsSafeArrayOf.withDefault([]),
			models: parseAsSafeArrayOf.withDefault([]),
			aliases: parseAsSafeArrayOf.withDefault([]),
			status: parseAsSafeArrayOf.withDefault([]),
			stop_reasons: parseAsSafeArrayOf.withDefault([]),
			tool_call_names: parseAsSafeArrayOf.withDefault([]),
			objects: parseAsSafeArrayOf.withDefault([]),
			selected_key_ids: parseAsSafeArrayOf.withDefault([]),
			virtual_key_ids: parseAsSafeArrayOf.withDefault([]),
			// Older links filter by routing rule ID. The API reads a rule's ID as its router's, so the
			// filters carry them as router IDs, and the next filter change drops this parameter.
			routing_rule_ids: parseAsSafeArrayOf.withDefault([]),
			model_router_ids: parseAsSafeArrayOf.withDefault([]),
			routing_engine_used: parseAsSafeArrayOf.withDefault([]),
			apps: parseAsSafeArrayOf.withDefault([]),
			user_agents: parseAsSafeArrayOf.withDefault([]),
			complexity_tiers: parseAsSafeArrayOf.withDefault([]),
			complexity_mechanisms: parseAsSafeArrayOf.withDefault([]),
			agent_names: parseAsSafeArrayOf.withDefault([]),
			session_id: parseAsSafeString.withDefault(""),
			agent_correlation_id: parseAsSafeString.withDefault(""),
			user_ids: parseAsSafeArrayOf.withDefault([]),
			team_ids: parseAsSafeArrayOf.withDefault([]),
			customer_ids: parseAsSafeArrayOf.withDefault([]),
			business_unit_ids: parseAsSafeArrayOf.withDefault([]),
			project_ids: parseAsSafeArrayOf.withDefault([]),
			topic_ids: parseAsSafeArrayOf.withDefault([]),
			content_search: parseAsSafeString.withDefault(""),
			request_id: parseAsSafeString.withDefault(""),
			// No default: these are genuinely unset most of the time, and 0 is a
			// legitimate bound - "max_cost=0" means free requests only, which a
			// zero default would make indistinguishable from no filter at all.
			min_latency: parseAsFloat,
			max_latency: parseAsFloat,
			min_cost: parseAsFloat,
			max_cost: parseAsFloat,
			min_tokens: parseAsInteger,
			max_tokens: parseAsInteger,
			start_time: parseAsInteger.withDefault(defaultTimeRange.startTime),
			end_time: parseAsInteger.withDefault(defaultTimeRange.endTime),
			limit: parseAsInteger.withDefault(initialPageSize),
			offset: parseAsInteger.withDefault(0),
			sort_by: parseAsString.withDefault("timestamp"),
			order: parseAsString.withDefault("desc"),
			polling: parseAsBoolean.withDefault(true).withOptions({ clearOnDefault: false }),
			period: parseAsString.withDefault(hasExplicitTimeRange ? "" : "1h").withOptions({ clearOnDefault: false }),
			missing_cost_only: parseAsBoolean.withDefault(false),
			safeguard_classifier_only: parseAsBoolean.withDefault(false),
			cache_hit_types: parseAsSafeArrayOf.withDefault([]),
			metadata_filters: parseAsString.withDefault(""),
			selected_log: parseAsString.withDefault(""),
			grouped: parseAsBoolean.withDefault(false),
		},
		{
			history: "push",
			shallow: false,
		},
	);

	// Derive selectedLog: find in current logs array, or fetch by ID from API
	const selectedLogId = urlState.selected_log || null;
	const activeLogFetchId = useRef<string | null>(null);
	const polling = urlState.polling;
	// Grouped view collapses fallback chains under their root. Disabled while a
	// session filter is active — that view is already scoped to one chain/session.
	const grouped = urlState.grouped && !urlState.parent_request_id && !urlState.session_id;

	const [timezone] = useTimezonePreference();
	// Convert URL state to filters and pagination for API calls
	const filters: LogFilters = useMemo(
		() => ({
			timezone,
			parent_request_id: urlState.parent_request_id,
			providers: urlState.providers,
			models: urlState.models,
			aliases: urlState.aliases,
			status: urlState.status,
			stop_reasons: urlState.stop_reasons,
			tool_call_names: urlState.tool_call_names,
			objects: urlState.objects,
			selected_key_ids: urlState.selected_key_ids,
			virtual_key_ids: urlState.virtual_key_ids,
			model_router_ids: [...new Set([...urlState.model_router_ids, ...urlState.routing_rule_ids])],
			routing_engine_used: urlState.routing_engine_used,
			apps: urlState.apps,
			user_agents: urlState.user_agents,
			complexity_tiers: urlState.complexity_tiers,
			complexity_mechanisms: urlState.complexity_mechanisms,
			agent_names: urlState.agent_names,
			session_id: urlState.session_id,
			agent_correlation_id: urlState.agent_correlation_id,
			user_ids: urlState.user_ids,
			team_ids: urlState.team_ids,
			customer_ids: urlState.customer_ids,
			business_unit_ids: urlState.business_unit_ids,
			project_ids: urlState.project_ids,
			topic_ids: urlState.topic_ids,
			content_search: permittedContentSearch(urlState.content_search, canSearchContent),
			request_id: urlState.request_id,
			min_latency: urlState.min_latency ?? undefined,
			max_latency: urlState.max_latency ?? undefined,
			min_cost: urlState.min_cost ?? undefined,
			max_cost: urlState.max_cost ?? undefined,
			min_tokens: urlState.min_tokens ?? undefined,
			max_tokens: urlState.max_tokens ?? undefined,
			missing_cost_only: urlState.missing_cost_only,
			safeguard_classifier_only: urlState.safeguard_classifier_only,
			cache_hit_types: urlState.cache_hit_types,
			metadata_filters: parseMetadataFiltersParam(urlState.metadata_filters),
			// Use a period if present
			...(urlState.period
				? { period: urlState.period }
				: {
						start_time: dateUtils.toISOString(urlState.start_time),
						end_time: dateUtils.toISOString(urlState.end_time),
					}),
		}),
		// Only re-derive filters when filter-related URL params change (not pagination)
		[
			timezone,
			urlState.providers,
			urlState.models,
			urlState.aliases,
			urlState.status,
			urlState.stop_reasons,
			urlState.tool_call_names,
			urlState.objects,
			urlState.selected_key_ids,
			urlState.virtual_key_ids,
			urlState.routing_rule_ids,
			urlState.model_router_ids,
			urlState.routing_engine_used,
			urlState.apps,
			urlState.user_agents,
			urlState.complexity_tiers,
			urlState.complexity_mechanisms,
			urlState.agent_names,
			urlState.session_id,
			urlState.agent_correlation_id,
			urlState.user_ids,
			urlState.team_ids,
			urlState.customer_ids,
			urlState.business_unit_ids,
			urlState.project_ids,
			urlState.topic_ids,
			urlState.content_search,
			canSearchContent,
			urlState.request_id,
			urlState.parent_request_id,
			urlState.min_latency,
			urlState.max_latency,
			urlState.min_cost,
			urlState.max_cost,
			urlState.min_tokens,
			urlState.max_tokens,
			urlState.missing_cost_only,
			urlState.safeguard_classifier_only,
			urlState.cache_hit_types,
			urlState.metadata_filters,
			urlState.start_time,
			urlState.end_time,
			urlState.period,
		],
	);

	const pagination: Pagination = useMemo(
		() => ({
			limit: urlState.limit,
			offset: urlState.offset,
			sort_by: urlState.sort_by as "timestamp" | "latency" | "tokens" | "cost",
			order: urlState.order as "asc" | "desc",
		}),
		[urlState.limit, urlState.offset, urlState.sort_by, urlState.order],
	);

	const period = urlState.period;

	// Helper to update filters in URL
	const setFilters = useCallback(
		(newFilters: LogFilters) => {
			// The sidebar/header only manage dimension filters, never the time range: in
			// period mode `newFilters` carries no start/end, so only touch time when an
			// explicit range is actually provided — otherwise we'd wipe the active period/range.
			const hasExplicitTime = !!newFilters.start_time && !!newFilters.end_time;
			const timeChanged = hasExplicitTime && (newFilters.start_time !== filters.start_time || newFilters.end_time !== filters.end_time);
			if (timeChanged) {
				userModifiedTimeRange.current = true;
			}

			setUrlState({
				// Clear the period and apply the absolute range only when an explicit one is provided
				...(timeChanged && {
					period: "",
					start_time: dateUtils.toUnixTimestamp(new Date(newFilters.start_time!)),
					end_time: dateUtils.toUnixTimestamp(new Date(newFilters.end_time!)),
				}),
				parent_request_id: newFilters.parent_request_id || "",
				providers: newFilters.providers || [],
				models: newFilters.models || [],
				aliases: newFilters.aliases || [],
				status: newFilters.status || [],
				stop_reasons: newFilters.stop_reasons || [],
				tool_call_names: newFilters.tool_call_names || [],
				objects: newFilters.objects || [],
				selected_key_ids: newFilters.selected_key_ids || [],
				virtual_key_ids: newFilters.virtual_key_ids || [],
				routing_rule_ids: [],
				model_router_ids: newFilters.model_router_ids || [],
				routing_engine_used: newFilters.routing_engine_used || [],
				apps: newFilters.apps || [],
				user_agents: newFilters.user_agents || [],
				complexity_tiers: newFilters.complexity_tiers || [],
				complexity_mechanisms: newFilters.complexity_mechanisms || [],
				agent_names: newFilters.agent_names || [],
				session_id: newFilters.session_id || "",
				agent_correlation_id: newFilters.agent_correlation_id || "",
				user_ids: newFilters.user_ids || [],
				team_ids: newFilters.team_ids || [],
				customer_ids: newFilters.customer_ids || [],
				business_unit_ids: newFilters.business_unit_ids || [],
				project_ids: newFilters.project_ids || [],
				topic_ids: newFilters.topic_ids || [],
				content_search: newFilters.content_search || "",
				request_id: newFilters.request_id || "",
				min_latency: newFilters.min_latency ?? null,
				max_latency: newFilters.max_latency ?? null,
				min_cost: newFilters.min_cost ?? null,
				max_cost: newFilters.max_cost ?? null,
				min_tokens: newFilters.min_tokens ?? null,
				max_tokens: newFilters.max_tokens ?? null,
				missing_cost_only: newFilters.missing_cost_only ?? false,
				safeguard_classifier_only: newFilters.safeguard_classifier_only ?? false,
				cache_hit_types: newFilters.cache_hit_types || [],
				metadata_filters: newFilters.metadata_filters ? JSON.stringify(newFilters.metadata_filters) : "",
				offset: 0,
			});
		},
		[setUrlState, filters],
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

	// Handler for time range changes from the volume chart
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

	// Handler for resetting zoom to default 1h view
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

	// Zoomed only when a custom absolute range is active (period cleared) and
	// the range is meaningfully narrower than 1h.
	const isZoomed = useMemo(() => {
		if (urlState.period) return false;
		const currentRange = urlState.end_time - urlState.start_time;
		const defaultRange = 1 * 60 * 60;
		return currentRange < defaultRange * 0.9;
	}, [urlState.start_time, urlState.end_time, urlState.period]);

	const {
		data: logsData,
		isFetching: logsIsFetching,
		error: logsError,
		refetch: refetchLogs,
	} = useGetLogsQuery(
		{
			filters,
			pagination,
			rootsOnly: grouped,
			groupSessions: grouped,
		},
		{
			...pollWhileVisible(showEmptyState || polling ? 10000 : 0),
		},
	);

	const {
		data: stats,
		isFetching: statsIsFetching,
		error: statsError,
		refetch: refetchStats,
	} = useGetLogsStatsQuery(
		{
			filters,
			comparePrevious: true,
		},
		{
			...pollWhileVisible(polling ? 10000 : 0),
		},
	);

	// Sparkline sources for the metric strip. The request series reuses the
	// histogram already fetched below for the volume chart, so only latency and
	// cost add a request.
	const {
		data: latencyHistogram,
		isFetching: latencyIsFetching,
		refetch: refetchLatencyHistogram,
	} = useGetLogsLatencyHistogramQuery(
		{ filters },
		{
			...pollWhileVisible(polling ? 10000 : 0),
		},
	);

	const {
		data: costHistogram,
		isFetching: costIsFetching,
		refetch: refetchCostHistogram,
	} = useGetLogsCostHistogramQuery(
		{ filters },
		{
			...pollWhileVisible(polling ? 10000 : 0),
		},
	);

	const {
		data: histogram,
		isLoading: histogramIsLoading,
		isFetching: histogramIsFetching,
		refetch: refetchHistogram,
	} = useGetLogsHistogramQuery(
		{
			filters,
		},
		{
			...pollWhileVisible(polling ? 10000 : 0),
		},
	);

	// The metric strip reads three separate queries, so refreshing only the stats
	// would leave its latency and cost sparklines showing an older window beside
	// freshly updated numbers. Listing them in one place is what keeps that from
	// drifting again: the fan-out used to be spelled out at each call site, and a
	// query added later was missed at every one of them.
	const refreshStrip = useCallback(() => {
		refetchStats();
		refetchLatencyHistogram();
		refetchCostHistogram();
	}, [refetchStats, refetchLatencyHistogram, refetchCostHistogram]);

	/** Everything the page displays, for the actions that invalidate all of it. */
	const refreshAll = useCallback(() => {
		refetchLogs();
		refreshStrip();
		refetchHistogram();
	}, [refetchLogs, refreshStrip, refetchHistogram]);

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

	const handleFilterByParentRequestId = useCallback(
		(parentRequestId: string) => {
			setSelectedSessionId(null);
			setSessionHighlightedLogId(null);
			setUrlState({ selected_log: "" }, { history: "replace" });
			setFilters({
				...filters,
				parent_request_id: parentRequestId,
			});
		},
		[filters, setFilters, setUrlState],
	);

	const handleFilterBySessionId = useCallback(
		(sessionId: string) => {
			setSelectedSessionId(null);
			setSessionHighlightedLogId(null);
			setUrlState({ selected_log: "" }, { history: "replace" });
			setFilters({
				...filters,
				session_id: sessionId,
			});
		},
		[filters, setFilters, setUrlState],
	);

	// --- Grouped view: chain expansion state -------------------------------
	// Children of an expanded root, keyed by root log id. Loaded lazily through
	// the list endpoint with the active filters plus parent_request_id, not the
	// sessions endpoint — the sessions endpoint ignores filters, which would show
	// rows the filter bar says are excluded. Filtering here keeps the expansion
	// consistent with child_count, which the server computes under the same
	// filters: every row is either a root or a child, and always matches.
	const [expandedChainIds, setExpandedChainIds] = useState<Set<string>>(new Set());
	const [chainChildren, setChainChildren] = useState<Record<string, LogEntry[]>>({});
	const [loadingChainIds, setLoadingChainIds] = useState<Set<string>>(new Set());
	const [triggerGetChainChildren] = useLazyGetLogsQuery();

	// Grouped view also collapses sessions: the earliest request in a session
	// stands for it, and expanding lists the session's other requests. Kept
	// separate from the chain state because a session member can expand its own
	// fallback chain a level deeper, so the two nest rather than replace.
	const [expandedSessionIds, setExpandedSessionIds] = useState<Set<string>>(new Set());
	const [sessionMembers, setSessionMembers] = useState<Record<string, LogEntry[]>>({});
	const [loadingSessionIds, setLoadingSessionIds] = useState<Set<string>>(new Set());
	const [triggerGetSessionMembers] = useLazyGetLogsQuery();

	// Bumped by the reset below, and captured by every expansion request. A request
	// in flight when the filters change resolves against the cleared caches, so
	// without this its old-filter rows would land in the new page's cache — and the
	// "already cached" guard would then serve them for as long as the row stays put.
	const expansionGeneration = useRef(0);

	// Collapse everything when the page of roots changes — expanded ids from the
	// previous page are meaningless and cached children may be stale.
	useEffect(() => {
		expansionGeneration.current++;
		setExpandedChainIds(new Set());
		setChainChildren({});
		setLoadingChainIds(new Set());
		setExpandedSessionIds(new Set());
		setSessionMembers({});
		setLoadingSessionIds(new Set());
	}, [filters, pagination, grouped]);

	// Shared by both expanders: a session root loads its own attempts alongside
	// its session peers, and a peer loads its attempts when expanded in place.
	const loadChainChildren = useCallback(
		(log: LogEntry) => {
			if (chainChildren[log.id] || loadingChainIds.has(log.id)) return;
			const generation = expansionGeneration.current;
			setLoadingChainIds((prev) => new Set(prev).add(log.id));
			triggerGetChainChildren({
				filters: { ...filters, parent_request_id: log.id },
				pagination: { ...pagination, limit: chainChildrenPageLimit, offset: 0, sort_by: "timestamp", order: "asc" },
			}).then((result) => {
				if (generation !== expansionGeneration.current) return;
				setLoadingChainIds((prev) => {
					const next = new Set(prev);
					next.delete(log.id);
					return next;
				});
				if (result.data) {
					setChainChildren((prevCache) => ({ ...prevCache, [log.id]: result.data!.logs }));
				} else if (result.error) {
					setExpandedChainIds((prev) => {
						const next = new Set(prev);
						next.delete(log.id);
						return next;
					});
					setError(getErrorMessage(result.error));
				}
			});
		},
		[chainChildren, loadingChainIds, triggerGetChainChildren, filters, pagination],
	);

	const handleToggleChain = useCallback(
		(log: LogEntry) => {
			const isExpanded = expandedChainIds.has(log.id);
			setExpandedChainIds((prev) => {
				const next = new Set(prev);
				if (next.has(log.id)) {
					next.delete(log.id);
				} else {
					next.add(log.id);
				}
				return next;
			});
			if (isExpanded) return;
			loadChainChildren(log);
		},
		[expandedChainIds, loadChainChildren],
	);

	// Expanding a session lists the session's other root requests, and the
	// session root's own fallback attempts alongside them — the session chevron
	// replaces the chain chevron on that row, so this is the only way to reach
	// them. Members come from the list endpoint under the active filters, with
	// session collapsing off so every request in the session is listed, and with
	// chain collapsing still on so each member keeps its own expandable chain.
	const handleToggleSession = useCallback(
		(log: LogEntry) => {
			const isExpanded = expandedSessionIds.has(log.id);
			setExpandedSessionIds((prev) => {
				const next = new Set(prev);
				if (next.has(log.id)) {
					next.delete(log.id);
				} else {
					next.add(log.id);
				}
				return next;
			});
			if (isExpanded || !log.session_id) return;

			if ((log.child_count ?? 0) > 0) loadChainChildren(log);

			if (sessionMembers[log.id] || loadingSessionIds.has(log.id)) return;
			const generation = expansionGeneration.current;
			setLoadingSessionIds((prev) => new Set(prev).add(log.id));
			triggerGetSessionMembers({
				filters: { ...filters, session_id: log.session_id },
				pagination: { ...pagination, limit: chainChildrenPageLimit, offset: 0, sort_by: "timestamp", order: "asc" },
				rootsOnly: true,
				groupSessions: false,
			}).then((result) => {
				if (generation !== expansionGeneration.current) return;
				setLoadingSessionIds((prev) => {
					const next = new Set(prev);
					next.delete(log.id);
					return next;
				});
				if (result.data) {
					// The root is one of the session's roots, and it is already on
					// screen as the row being expanded.
					const members = result.data.logs.filter((member) => member.id !== log.id);
					setSessionMembers((prevCache) => ({ ...prevCache, [log.id]: members }));
				} else if (result.error) {
					setExpandedSessionIds((prev) => {
						const next = new Set(prev);
						next.delete(log.id);
						return next;
					});
					setError(getErrorMessage(result.error));
				}
			});
		},
		[expandedSessionIds, sessionMembers, loadingSessionIds, triggerGetSessionMembers, loadChainChildren, filters, pagination],
	);

	const handleDelete = useCallback(
		async (log: LogEntry) => {
			try {
				await deleteLogs({ ids: [log.id] }).unwrap();
				if (urlState.selected_log === log.id) {
					setUrlState({ selected_log: "" });
				}
				refreshAll();
			} catch (err) {
				setError(getErrorMessage(err));
			}
		},
		[deleteLogs, urlState.selected_log, setUrlState, refreshAll],
	);

	const handlePollToggle = useCallback(
		(enabled: boolean) => {
			const next = getLiveToggleState(enabled, urlState.period);
			setUrlState(next);
			// A period change alters the query args, which fetches on its own.
			if (enabled && !next.period) {
				refreshAll();
			}
		},
		[setUrlState, refreshAll, urlState.period],
	);

	// Period selection: store relative period + fresh timestamps in URL (bypasses setFilters
	// so userModifiedTimeRange stays false and tab-focus refresh keeps working)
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

	// Only need metadata_keys here (used to render dynamic columns even when the
	// current page has no rows). Scope the request to that one dimension.
	const { data: filterData } = useGetAvailableFilterDataQuery({ dimensions: ["metadata_keys"] });

	// Get metadata keys from filterdata API so columns always show even with no data on current page
	const metadataKeys = useMemo(() => {
		if (!filterData?.metadata_keys) return [];
		return Object.keys(filterData.metadata_keys).sort();
	}, [filterData?.metadata_keys]);

	const customAppIcons = useCustomAppIcons();

	const columns = useMemo(
		() => createColumns(handleDelete, hasDeleteAccess, metadataKeys, customAppIcons, grouped, handleFilterBySessionId, t),
		[customAppIcons, handleDelete, hasDeleteAccess, metadataKeys, grouped, handleFilterBySessionId, t],
	);

	const columnIds = useMemo(
		() => columns.map((col) => ("id" in col && col.id ? col.id : "accessorKey" in col ? String(col.accessorKey) : "")).filter(Boolean),
		[columns],
	);

	const COLUMN_LABELS: Record<string, string> = useMemo(
		() => ({
			timestamp: t("labels.time"),
			request_type: t("labels.type"),
			stop_reason: t("logs.detail.stopReason"),
			input: t("labels.message"),
			provider: t("labels.provider"),
			model: t("labels.model"),
			app: t("labels.app"),
			client_ip: t("labels.clientIp"),
			latency: t("labels.latency"),
			tokens: t("labels.tokens"),
			cost: t("labels.cost"),
			session: t("labels.session"),
			service_tier: t("labels.serviceTier"),
			virtual_key: t("labels.virtualKey"),
			model_router: t("labels.modelRouter"),
			team: t("labels.team"),
			customer: t("labels.customer"),
			user: t("labels.user"),
			business_unit: t("labels.businessUnit"),
		}),
		[t],
	);

	const DEFAULT_HIDDEN_COLUMNS = useMemo(
		() => [
			"stop_reason",
			"session",
			"service_tier",
			"virtual_key",
			"model_router",
			"team",
			"customer",
			"user",
			"business_unit",
			"project",
			"client_ip",
		],
		[],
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
		paramName: "cols",
		storageKey: "bifrost.logs.cols",
		defaultHidden: DEFAULT_HIDDEN_COLUMNS,
		fixedColumns: {
			...(grouped ? { left: ["expand"] } : {}),
			...(hasDeleteAccess ? { right: ["actions"] } : {}),
		},
	});

	// Navigation for log detail sheet
	const logs = logsData?.logs ?? [];
	const totalItems = logsData?.stats?.total_requests ?? 0;

	// Grouped view: splice loaded children in below their expanded root. Children
	// are marked so the table can indent them; they don't affect pagination.
	const displayLogs: DisplayLogEntry[] = useMemo(() => {
		if (!grouped || (expandedChainIds.size === 0 && expandedSessionIds.size === 0)) return logs;
		const out: DisplayLogEntry[] = [];
		// __isLast marks the final sibling at its depth so the expander column can
		// close the tree branch (└ rather than ├).
		// __parentIsLast tells a row under a session member whether the session's
		// outer branch has already closed above it.
		const pushChain = (log: LogEntry, depth: 1 | 2, closesBranch: boolean, parentIsLast?: boolean) => {
			const children = chainChildren[log.id] ?? [];
			children.forEach((child, index) => {
				out.push({
					...child,
					__chainChild: true,
					__rowKind: "chain-child",
					__depth: depth,
					__isLast: closesBranch && index === children.length - 1,
					__parentIsLast: parentIsLast,
				});
			});
		};
		for (const log of logs) {
			out.push(log);
			if (expandedSessionIds.has(log.id)) {
				const members = sessionMembers[log.id] ?? [];
				pushChain(log, 1, members.length === 0);
				// Members arrive oldest first and the root is the session's earliest
				// request, so the root is turn 1 and members count on from 2.
				members.forEach((member, index) => {
					out.push({
						...member,
						__chainChild: true,
						__rowKind: "session-member",
						__depth: 1,
						__turn: index + 2,
						__isLast: index === members.length - 1,
					});
					if (expandedChainIds.has(member.id)) pushChain(member, 2, true, index === members.length - 1);
				});
			} else if (expandedChainIds.has(log.id)) {
				pushChain(log, 1, true);
			}
		}
		return out;
	}, [logs, grouped, expandedChainIds, chainChildren, expandedSessionIds, sessionMembers]);

	const tableMeta = useMemo(
		() => ({
			expandedChainIds,
			loadingChainIds,
			onToggleChain: handleToggleChain,
			expandedSessionIds,
			loadingSessionIds,
			onToggleSession: handleToggleSession,
		}),
		[expandedChainIds, loadingChainIds, handleToggleChain, expandedSessionIds, loadingSessionIds, handleToggleSession],
	);
	// Resolve the selected log from data already on screen — the page of roots
	// first, then the children of any expanded chain. Children live outside
	// `logs`, so without this second lookup clicking a child would fall through
	// to the fetch-by-id effect below and the sheet would only appear after that
	// round trip. Resolving locally opens the sheet immediately; the sheet still
	// fetches the full record and shows its own loader while that lands.
	const selectedLogFromData = useMemo(() => {
		if (!selectedLogId) return null;
		const root = logs.find((l) => l.id === selectedLogId);
		if (root) return root;
		for (const children of Object.values(chainChildren)) {
			const child = children.find((l) => l.id === selectedLogId);
			if (child) return child;
		}
		for (const members of Object.values(sessionMembers)) {
			const member = members.find((l) => l.id === selectedLogId);
			if (member) return member;
		}
		return null;
	}, [selectedLogId, logs, chainChildren, sessionMembers]);

	useEffect(() => {
		if (!selectedLogId || selectedLogFromData) {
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
	}, [selectedLogId, selectedLogFromData, triggerGetLogById]);

	const selectedLog = selectedLogFromData ?? fetchedLog;

	const selectedLogIndex = useMemo(() => (selectedLogId ? logs.findIndex((l) => l.id === selectedLogId) : -1), [selectedLogId, logs]);

	const handleLogNavigate = useCallback(
		(direction: "prev" | "next") => {
			const currentLogId = selectedLogId || "";
			if (direction === "prev") {
				if (selectedLogIndex > 0) {
					// Navigate to previous log on current page
					setUrlState({ selected_log: logs[selectedLogIndex - 1].id });
				} else if (pagination.offset > 0) {
					// Go to previous page and select the last item
					const newOffset = Math.max(0, pagination.offset - pagination.limit);
					setUrlState({ offset: newOffset, selected_log: "" });
					// Fetch previous page, then select last log
					triggerGetLogs({
						filters,
						pagination: { ...pagination, offset: newOffset },
						rootsOnly: grouped,
						groupSessions: grouped,
					}).then((result) => {
						if (result.data?.logs?.length) {
							const lastLog = result.data.logs[result.data.logs.length - 1];
							setUrlState({ selected_log: lastLog.id });
						} else if (result.error) {
							setUrlState({
								offset: pagination.offset,
								selected_log: currentLogId,
							});
							setError(getErrorMessage(result.error));
						}
					});
				}
			} else {
				if (selectedLogIndex >= 0 && selectedLogIndex < logs.length - 1) {
					// Navigate to next log on current page
					setUrlState({ selected_log: logs[selectedLogIndex + 1].id });
				} else if (pagination.offset + pagination.limit < totalItems) {
					// Go to next page and select the first item
					const newOffset = pagination.offset + pagination.limit;
					setUrlState({ offset: newOffset, selected_log: "" });
					// Fetch next page, then select first log
					triggerGetLogs({
						filters,
						pagination: { ...pagination, offset: newOffset },
						rootsOnly: grouped,
						groupSessions: grouped,
					}).then((result) => {
						if (result.data?.logs?.length) {
							const firstLog = result.data.logs[0];
							setUrlState({ selected_log: firstLog.id });
						} else if (result.error) {
							setUrlState({
								offset: pagination.offset,
								selected_log: currentLogId,
							});
							setError(getErrorMessage(result.error));
						}
					});
				}
			}
		},
		[selectedLogId, selectedLogIndex, logs, pagination, totalItems, filters, grouped, setUrlState, triggerGetLogs],
	);

	return (
		// On a small screen the strip, the volume chart and the table cannot all share
		// one viewport-height column - the table collapses to a couple of rows. Below lg
		// the page itself scrolls and each section keeps its natural height; from lg up
		// the filters stay in place and the main panel scrolls when it runs out of height.
		<div className="dark:bg-card no-padding-parent no-border-parent h-[calc(var(--app-content-viewport)_-_var(--app-bottom-padding))] overflow-y-auto lg:overflow-y-visible">
			{showEmptyState ? (
				<EmptyState error={error ?? (logsError ? getErrorMessage(logsError as Parameters<typeof getErrorMessage>[0]) : null)} />
			) : (
				<div className="bg-background flex min-h-full w-full grow gap-3 lg:h-full">
					{/* Sidebar Filters */}
					<LogsFilterSidebar filters={filters} onFiltersChange={setFilters} />

					{/* Main Content */}
					<div className="bg-card flex min-w-0 flex-1 flex-col gap-2 rounded-md border p-4 pb-2 lg:overflow-x-hidden lg:overflow-y-auto">
						<div className="@container/logs-header shrink-0">
							<LogsHeaderView
								filters={filters}
								onFiltersChange={setFilters}
								fetchLogs={async () => {
									await refetchLogs();
								}}
								fetchStats={async () => {
									refreshStrip();
								}}
								fetchHistogram={async () => {
									await refetchHistogram();
								}}
								loading={logsIsFetching}
								polling={polling}
								onPollToggle={handlePollToggle}
								grouped={grouped}
								onGroupedToggle={(enabled) => setUrlState({ grouped: enabled, offset: 0 })}
								period={period}
								onPeriodChange={handlePeriodChange}
								totalLogs={totalItems}
								columnEntries={columnEntries}
								columnLabels={COLUMN_LABELS}
								onToggleColumnVisibility={toggleColumnVisibility}
								onResetColumns={resetColumns}
								currentPageLogs={logs}
								sortBy={urlState.sort_by}
								order={urlState.order}
							/>
						</div>
						{/* The four queries resolve independently, so `data` can hold the
						    previous window's result for one of them while another has already
						    moved on - the strip is dimmed until every one of them agrees on
						    the current filters. Switching them to `currentData` instead would
						    empty the strip to zeros on every filter change. */}
						<MetricStrip
							stats={stats}
							requestHistogram={histogram ?? undefined}
							latencyHistogram={latencyHistogram}
							costHistogram={costHistogram}
							loading={statsIsFetching || latencyIsFetching || costIsFetching || histogramIsFetching}
							error={statsError}
						/>

						<div className="shrink-0">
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

						{(error || !!logsError) && (
							<Alert variant="destructive" className="shrink-0">
								<AlertCircle className="h-4 w-4" />
								<AlertDescription>
									{error ?? (logsError ? getErrorMessage(logsError as Parameters<typeof getErrorMessage>[0]) : "")}
								</AlertDescription>
							</Alert>
						)}

						{/* The min-height is what makes the table usable on a scrolling page:
						    without it the flex child shrinks to its content and the strip plus
						    the chart leave it a few rows tall. A taller screen still gives it all
						    the space that is left. */}
						<div className="min-h-[28rem] flex-1 lg:min-h-[32rem]">
							<LogsDataTable
								columns={columns}
								data={displayLogs}
								tableMeta={tableMeta}
								loading={logsIsFetching}
								totalItems={totalItems}
								pagination={pagination}
								onPaginationChange={setPagination}
								onRowClick={(row, columnId) => {
									if (columnId === "actions") return;
									// The expander column is the control, not a way into the sheet:
									// clicking anywhere in it toggles the group that row stands for.
									if (columnId === "expand") {
										const display = row as DisplayLogEntry;
										if ((row.session_child_count ?? 0) > 0 && !display.__chainChild) {
											handleToggleSession(row);
										} else if ((row.child_count ?? 0) > 0) {
											handleToggleChain(row);
										}
										return;
									}
									setUrlState({ selected_log: row.id }, { history: "replace" });
									setSelectedSessionId(null);
									setSessionHighlightedLogId(null);
								}}
								polling={polling}
								onRefresh={refetchLogs}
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
					<LazyMount open={selectedLog !== null || selectedLogId !== null}>
						<LogDetailSheet
							log={selectedLog}
							open={selectedLog !== null}
							onOpenChange={(open) => !open && setUrlState({ selected_log: "" })}
							handleDelete={hasDeleteAccess ? handleDelete : undefined}
							canReveal={hasRevealAccess}
							onNavigate={handleLogNavigate}
							hasPrev={selectedLogIndex > 0 || (selectedLogIndex !== -1 && pagination.offset > 0)}
							hasNext={selectedLogIndex !== -1 && (selectedLogIndex < logs.length - 1 || pagination.offset + pagination.limit < totalItems)}
							onFilterByParentRequestId={handleFilterByParentRequestId}
							onFilterBySessionId={handleFilterBySessionId}
							onOpenLog={(logId) => setUrlState({ selected_log: logId })}
							onViewSession={(sessionId, logId) => {
								setUrlState({ selected_log: "" }, { history: "replace" });
								setSessionHighlightedLogId(logId);
								setSelectedSessionId(sessionId);
							}}
						/>
					</LazyMount>
					<LazyMount open={selectedSessionId !== null}>
						<SessionDetailsSheet
							sessionId={selectedSessionId}
							highlightedLogId={sessionHighlightedLogId}
							open={selectedSessionId !== null}
							onOpenChange={handleSessionSheetOpenChange}
							onLogClick={(log) => {
								setSelectedSessionId(null);
								setUrlState({ selected_log: log.id }, { history: "replace" });
							}}
							onFilterByParentRequestId={handleFilterByParentRequestId}
						/>
					</LazyMount>
				</div>
			)}
		</div>
	);
}