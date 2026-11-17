import { RedactedDBKey, VirtualKey } from "@/lib/types/governance";
import {
	CostHistogramResponse,
	DimensionRankingsResponse,
	LatencyHistogramResponse,
	LogEntry,
	LogFilters,
	LogSessionDetailResponse,
	LogSessionSummaryResponse,
	LogsHistogramResponse,
	LogStats,
	LogStatsResponse,
	ModelGroupBy,
	ModelHistogramResponse,
	ModelRankingsResponse,
	Pagination,
	ProviderCostHistogramResponse,
	ProviderLatencyHistogramResponse,
	ProviderThroughputHistogramResponse,
	ProviderTokenHistogramResponse,
	RankingDimension,
	RecalcJobStatus,
	RecalculateCostResponse,
	ThroughputHistogramResponse,
	TokenHistogramResponse,
} from "@/lib/types/logs";
import { metadataFilterQueryValue, normalizeMetadataFilters } from "@/lib/utils/metadataFilters";
import { chartTimezone } from "@/lib/utils/bucketTime";
import { withPeriodTimezone } from "@/lib/utils/timeRange";
import { withEntityParams } from "@/lib/utils/entityRefs";
import { baseApi } from "./baseApi";
import { GetLogByIdArg, normalizeGetLogByIdArg } from "./logsApi.utils";

// Helper function to build filter params
function buildFilterParams(filters: LogFilters): Record<string, string | number> {
	const params: Record<string, string | number> = {};

	if (filters.parent_request_id) {
		params.parent_request_id = filters.parent_request_id;
	}
	if (filters.providers && filters.providers.length > 0) {
		params.providers = filters.providers.join(",");
	}
	if (filters.models && filters.models.length > 0) {
		params.models = filters.models.join(",");
	}
	if (filters.aliases && filters.aliases.length > 0) {
		params.aliases = filters.aliases.join(",");
	}
	if (filters.status && filters.status.length > 0) {
		params.status = filters.status.join(",");
	}
	if (filters.objects && filters.objects.length > 0) {
		params.objects = filters.objects.join(",");
	}
	if (filters.selected_key_ids && filters.selected_key_ids.length > 0) {
		params.selected_key_ids = filters.selected_key_ids.join(",");
	}
	if (filters.virtual_key_ids && filters.virtual_key_ids.length > 0) {
		params.virtual_key_ids = filters.virtual_key_ids.join(",");
	}
	if (filters.routing_rule_ids && filters.routing_rule_ids.length > 0) {
		params.routing_rule_ids = filters.routing_rule_ids.join(",");
	}
	if (filters.model_router_ids && filters.model_router_ids.length > 0) {
		params.model_router_ids = filters.model_router_ids.join(",");
	}
	if (filters.routing_engine_used && filters.routing_engine_used.length > 0) {
		params.routing_engine_used = filters.routing_engine_used.join(",");
	}
	if (filters.stop_reasons && filters.stop_reasons.length > 0) {
		params.stop_reasons = filters.stop_reasons.join(",");
	}
	if (filters.tool_call_names && filters.tool_call_names.length > 0) {
		params.tool_call_names = filters.tool_call_names.join(",");
	}
	if (filters.guardrail_actions && filters.guardrail_actions.length > 0) {
		params.guardrail_actions = filters.guardrail_actions.join(",");
	}
	if (filters.guardrail_rule_ids && filters.guardrail_rule_ids.length > 0) {
		params.guardrail_rule_ids = filters.guardrail_rule_ids.join(",");
	}
	if (filters.guardrail_profile_ids && filters.guardrail_profile_ids.length > 0) {
		params.guardrail_profile_ids = filters.guardrail_profile_ids.join(",");
	}
	if (filters.guardrail_phases && filters.guardrail_phases.length > 0) {
		params.guardrail_phases = filters.guardrail_phases.join(",");
	}
	if (filters.complexity_tiers && filters.complexity_tiers.length > 0) {
		params.complexity_tiers = filters.complexity_tiers.join(",");
	}
	if (filters.complexity_mechanisms && filters.complexity_mechanisms.length > 0) {
		params.complexity_mechanisms = filters.complexity_mechanisms.join(",");
	}
	if (filters.agent_names && filters.agent_names.length > 0) {
		params.agent_names = filters.agent_names.join(",");
	}
	if (filters.session_id) {
		params.session_id = filters.session_id;
	}
	if (filters.agent_correlation_id) {
		params.agent_correlation_id = filters.agent_correlation_id;
	}
	if (filters.period) {
		params.period = filters.period;
	} else {
		if (filters.start_time) params.start_time = filters.start_time;
		if (filters.end_time) params.end_time = filters.end_time;
	}
	// Calendar periods start, and histogram days split, at midnight in the zone the charts label.
	params.timezone = filters.timezone || chartTimezone();
	if (filters.min_latency !== undefined) params.min_latency = filters.min_latency;
	if (filters.max_latency !== undefined) params.max_latency = filters.max_latency;
	if (filters.min_cost !== undefined) params.min_cost = filters.min_cost;
	if (filters.max_cost !== undefined) params.max_cost = filters.max_cost;
	if (filters.min_tokens !== undefined) params.min_tokens = filters.min_tokens;
	if (filters.max_tokens !== undefined) params.max_tokens = filters.max_tokens;
	if (filters.missing_cost_only) params.missing_cost_only = "true";
	if (filters.safeguard_classifier_only) params.safeguard_classifier_only = "true";
	if (filters.cache_hit_types && filters.cache_hit_types.length > 0) {
		params.cache_hit_types = filters.cache_hit_types.join(",");
	}
	if (filters.content_search) params.content_search = filters.content_search;
	if (filters.request_id) params.request_id = filters.request_id;
	if (filters.user_ids && filters.user_ids.length > 0) {
		params.user_ids = filters.user_ids.join(",");
	}
	if (filters.team_ids && filters.team_ids.length > 0) {
		params.team_ids = filters.team_ids.join(",");
	}
	if (filters.customer_ids && filters.customer_ids.length > 0) {
		params.customer_ids = filters.customer_ids.join(",");
	}
	if (filters.business_unit_ids && filters.business_unit_ids.length > 0) {
		params.business_unit_ids = filters.business_unit_ids.join(",");
	}
	if (filters.project_ids && filters.project_ids.length > 0) {
		params.project_ids = filters.project_ids.join(",");
	}
	if (filters.topic_ids && filters.topic_ids.length > 0) {
		params.topic_ids = filters.topic_ids.join(",");
	}
	if (filters.apps && filters.apps.length > 0) {
		params.apps = JSON.stringify(filters.apps);
	}
	if (filters.user_agents && filters.user_agents.length > 0) {
		params.user_agents = JSON.stringify(filters.user_agents);
	}
	// Normalized because links written before multiple selection hold one string per key.
	for (const [key, values] of Object.entries(normalizeMetadataFilters(filters.metadata_filters) ?? {})) {
		params[`metadata_${key}`] = metadataFilterQueryValue(values);
	}

	return params;
}

/**
 * Row-cap params shared by the ranking endpoints. `all` wins over `limit`: the
 * backend ignores a limit when all=true so exports are never truncated.
 */
function buildModelGroupByParams(groupBy?: ModelGroupBy): Record<string, string> {
	return groupBy === "model" ? { group_by: groupBy } : {};
}

function buildRankingLimitParams(limit?: number, all?: boolean): Record<string, string | number> {
	if (all) return { all: "true" };
	if (limit !== undefined) return { limit };
	return {};
}

export const logsApi = baseApi.injectEndpoints({
	endpoints: (builder) => ({
		// Get logs with filters and pagination
		getLogs: builder.query<
			{
				logs: LogEntry[];
				pagination: Pagination;
				stats: LogStats;
				has_logs: boolean;
			},
			{
				filters: LogFilters;
				pagination: Pagination;
				/** Grouped view: hide fallback-child rows so each chain lists as its root */
				rootsOnly?: boolean;
				/** Grouped view: collapse each session onto its earliest root row. Needs rootsOnly. */
				groupSessions?: boolean;
			}
		>({
			query: ({ filters, pagination, rootsOnly, groupSessions }) => ({
				url: withEntityParams("/logs", filters.entity),
				params: {
					limit: pagination.limit,
					offset: pagination.offset,
					sort_by: pagination.sort_by,
					order: pagination.order,
					...(rootsOnly ? { roots_only: "true" } : {}),
					...(groupSessions ? { group_sessions: "true" } : {}),
					...buildFilterParams(filters),
				},
			}),
			providesTags: ["Logs"],
		}),

		getLogSessionById: builder.query<
			LogSessionDetailResponse,
			{
				sessionId: string;
				pagination: Pick<Pagination, "limit" | "offset" | "order">;
			}
		>({
			query: ({ sessionId, pagination }) => ({
				url: `/logs/sessions/${encodeURIComponent(sessionId)}`,
				params: {
					limit: pagination.limit,
					offset: pagination.offset,
					order: pagination.order,
				},
			}),
			providesTags: ["Logs"],
		}),

		getLogSessionSummaryById: builder.query<LogSessionSummaryResponse, string>({
			query: (sessionId) => ({
				url: `/logs/sessions/${encodeURIComponent(sessionId)}/summary`,
			}),
			providesTags: ["Logs"],
		}),

		// Get logs statistics with filters
		getLogsStats: builder.query<
			LogStatsResponse,
			{
				filters: LogFilters;
				// Opt in to change-vs-previous-period. Callers that omit this get the
				// exact response they got before, and a different RTK cache entry, so
				// views that do not need the comparison never pay for the extra query.
				comparePrevious?: boolean;
			}
		>({
			query: ({ filters, comparePrevious }) => ({
				url: withEntityParams("/logs/stats", filters.entity),
				params: {
					...buildFilterParams(filters),
					...(comparePrevious ? { compare_to_previous: true } : {}),
				},
			}),
			providesTags: ["Logs"],
		}),

		// Get logs histogram with filters
		getLogsHistogram: builder.query<
			LogsHistogramResponse,
			{
				filters: LogFilters;
			}
		>({
			query: ({ filters }) => ({
				url: withEntityParams("/logs/histogram", filters.entity),
				params: buildFilterParams(filters),
			}),
			providesTags: ["Logs"],
		}),

		// Get token usage histogram with filters
		getLogsTokenHistogram: builder.query<
			TokenHistogramResponse,
			{
				filters: LogFilters;
			}
		>({
			query: ({ filters }) => ({
				url: withEntityParams("/logs/histogram/tokens", filters.entity),
				params: buildFilterParams(filters),
			}),
			providesTags: ["Logs"],
		}),

		// Get cost histogram with filters and model breakdown
		getLogsCostHistogram: builder.query<
			CostHistogramResponse,
			{
				filters: LogFilters;
				// Overrides the bucket width the server derives from the time range.
				bucketSizeSeconds?: number;
			}
		>({
			query: ({ filters, bucketSizeSeconds }) => ({
				url: withEntityParams("/logs/histogram/cost", filters.entity),
				params: { ...buildFilterParams(filters), ...(bucketSizeSeconds ? { bucket_size: bucketSizeSeconds } : {}) },
			}),
			providesTags: ["Logs"],
		}),

		// Get model usage histogram with filters
		getLogsModelHistogram: builder.query<
			ModelHistogramResponse,
			{
				filters: LogFilters;
				groupBy?: ModelGroupBy;
			}
		>({
			query: ({ filters, groupBy }) => ({
				url: withEntityParams("/logs/histogram/models", filters.entity),
				params: { ...buildFilterParams(filters), ...buildModelGroupByParams(groupBy) },
			}),
			providesTags: ["Logs"],
		}),

		// Get latency histogram with percentiles
		getLogsLatencyHistogram: builder.query<
			LatencyHistogramResponse,
			{
				filters: LogFilters;
			}
		>({
			query: ({ filters }) => ({
				url: withEntityParams("/logs/histogram/latency", filters.entity),
				params: buildFilterParams(filters),
			}),
			providesTags: ["Logs"],
		}),

		// Get throughput (tokens/sec) histogram
		getLogsThroughputHistogram: builder.query<
			ThroughputHistogramResponse,
			{
				filters: LogFilters;
			}
		>({
			query: ({ filters }) => ({
				url: withEntityParams("/logs/histogram/throughput", filters.entity),
				params: buildFilterParams(filters),
			}),
			providesTags: ["Logs"],
		}),

		// Get provider throughput (tokens/sec) histogram with provider breakdown
		getLogsProviderThroughputHistogram: builder.query<
			ProviderThroughputHistogramResponse,
			{
				filters: LogFilters;
			}
		>({
			query: ({ filters }) => ({
				url: withEntityParams("/logs/histogram/throughput/by-provider", filters.entity),
				params: buildFilterParams(filters),
			}),
			providesTags: ["Logs"],
		}),

		// Get provider cost histogram with provider breakdown
		getLogsProviderCostHistogram: builder.query<
			ProviderCostHistogramResponse,
			{
				filters: LogFilters;
			}
		>({
			query: ({ filters }) => ({
				url: withEntityParams("/logs/histogram/cost/by-provider", filters.entity),
				params: buildFilterParams(filters),
			}),
			providesTags: ["Logs"],
		}),

		// Get provider token histogram with provider breakdown
		getLogsProviderTokenHistogram: builder.query<
			ProviderTokenHistogramResponse,
			{
				filters: LogFilters;
			}
		>({
			query: ({ filters }) => ({
				url: withEntityParams("/logs/histogram/tokens/by-provider", filters.entity),
				params: buildFilterParams(filters),
			}),
			providesTags: ["Logs"],
		}),

		// Get provider latency histogram with provider breakdown
		getLogsProviderLatencyHistogram: builder.query<
			ProviderLatencyHistogramResponse,
			{
				filters: LogFilters;
			}
		>({
			query: ({ filters }) => ({
				url: withEntityParams("/logs/histogram/latency/by-provider", filters.entity),
				params: buildFilterParams(filters),
			}),
			providesTags: ["Logs"],
		}),

		// Get model rankings with trends.
		// `limit` caps the number of ranked rows (backend default: 100); `all`
		// returns every ranked entity and is what the dashboard export uses.
		getModelRankings: builder.query<
			ModelRankingsResponse,
			{
				filters: LogFilters;
				limit?: number;
				all?: boolean;
				groupBy?: ModelGroupBy;
			}
		>({
			query: ({ filters, limit, all, groupBy }) => ({
				url: withEntityParams("/logs/rankings", filters.entity),
				params: { ...buildFilterParams(filters), ...buildRankingLimitParams(limit, all), ...buildModelGroupByParams(groupBy) },
			}),
			providesTags: ["Logs"],
		}),

		getDimensionRankings: builder.query<
			DimensionRankingsResponse,
			{
				filters: LogFilters;
				dimension: RankingDimension;
				limit?: number;
				all?: boolean;
			}
		>({
			query: ({ filters, dimension, limit, all }) => ({
				url: withEntityParams("/logs/rankings/by-dimension", filters.entity),
				params: { ...buildFilterParams(filters), dimension, ...buildRankingLimitParams(limit, all) },
			}),
			providesTags: ["Logs"],
		}),

		// Get dropped requests count
		getDroppedRequests: builder.query<{ dropped_requests: number }, void>({
			query: () => "/logs/dropped",
			providesTags: ["Logs"],
		}),

		// Get available filter data. Pass `dimensions` to fetch only a subset of
		// dropdowns — the backend runs only those SELECT DISTINCTs and caches the
		// subset independently. Omitting `dimensions` returns everything (used by
		// any caller that needs the full bundle).
		getAvailableFilterData: builder.query<
			{
				models?: string[];
				aliases?: string[];
				selected_keys?: RedactedDBKey[];
				virtual_keys?: VirtualKey[];
				model_routers?: { id: string; name: string }[];
				routing_engines?: string[];
				stop_reasons?: string[];
				tool_call_names?: string[];
				apps?: string[];
				user_agents?: string[];
				teams?: { id: string; name: string }[];
				customers?: { id: string; name: string }[];
				users?: { id: string; name: string }[];
				business_units?: { id: string; name: string }[];
				projects?: { id: string; name: string }[];
				topics?: { id: string; name: string }[];
				metadata_keys?: Record<string, string[]>;
			},
			{ dimensions?: string[]; q?: string } | void
		>({
			query: (arg) => {
				const dims = arg && "dimensions" in arg ? arg.dimensions : undefined;
				const q = arg && "q" in arg ? arg.q : undefined;
				const params = new URLSearchParams();
				if (dims && dims.length > 0) {
					params.set("dimensions", [...dims].sort().join(","));
				}
				if (q) {
					params.set("q", q);
				}
				const qs = params.toString();
				return qs ? `/logs/filterdata?${qs}` : "/logs/filterdata";
			},
			providesTags: ["Logs"],
		}),

		// Delete logs by their IDs
		deleteLogs: builder.mutation<void, { ids: string[] }>({
			query: ({ ids }) => ({
				url: "/logs",
				method: "DELETE",
				body: { ids },
			}),
			invalidatesTags: ["Logs"],
		}),

		recalculateLogCosts: builder.mutation<RecalculateCostResponse, { filters: LogFilters; limit?: number }>({
			query: ({ filters, limit }) => {
				// The JSON body names the records entity_ids; the query string calls them entity.
				const { entity, ...rest } = withPeriodTimezone(filters);
				return {
					url: "/logs/recalculate-cost",
					method: "POST",
					body: { filters: { ...rest, ...(entity?.length ? { entity_ids: entity } : {}) }, limit },
				};
			},
			invalidatesTags: ["Logs"],
		}),

		// Status of a background cost-recalculation job. Intended to be polled with a
		// pollingInterval while a job is active; omit id to get the latest in-flight job.
		getRecalculateCostStatus: builder.query<RecalcJobStatus, { id?: string } | void>({
			query: (arg) => ({
				url: "/logs/recalculate-cost/status",
				params: arg?.id ? { id: arg.id } : {},
			}),
		}),

		// Stop a running cost recalculation. Costs already recomputed are kept; the job
		// simply stops walking the window. Omit id to cancel whichever job is in flight.
		// Resolves with the job's post-cancel status so the caller can settle its UI.
		cancelRecalculateCostJob: builder.mutation<RecalcJobStatus, { id?: string } | void>({
			query: (arg) => ({
				url: "/logs/recalculate-cost/cancel",
				method: "POST",
				params: arg?.id ? { id: arg.id } : {},
			}),
			// A cancelled job still committed costs for every row it got through, so
			// every Logs-tagged query (stats, histograms, filter data) is stale — same
			// as for the start mutation above.
			invalidatesTags: ["Logs"],
		}),

		// Get a single log entry by ID (includes raw_request and raw_response).
		// Pass the row's timestamp when known: a ClickHouse log store uses it to
		// prune the lookup instead of scanning the whole logs table.
		getLogById: builder.query<LogEntry, GetLogByIdArg>({
			query: (arg) => {
				const { id, timestamp } = normalizeGetLogByIdArg(arg);
				return { url: `/logs/${encodeURIComponent(id)}`, params: timestamp ? { timestamp } : undefined };
			},
			// The timestamp only narrows the lookup, so callers with and without it share one cache entry per log.
			serializeQueryArgs: ({ queryArgs }) => ({ id: normalizeGetLogByIdArg(queryArgs).id }),
			providesTags: (result, error, arg) => [{ type: "Logs", id: normalizeGetLogByIdArg(arg).id }],
		}),
	}),
});

export const {
	useGetLogsQuery,
	useGetLogsStatsQuery,
	useGetLogsHistogramQuery,
	useGetLogsTokenHistogramQuery,
	useGetLogsCostHistogramQuery,
	useGetLogsModelHistogramQuery,
	useGetLogsLatencyHistogramQuery,
	useGetLogsProviderCostHistogramQuery,
	useGetLogsProviderTokenHistogramQuery,
	useGetLogsProviderLatencyHistogramQuery,
	useGetLogsThroughputHistogramQuery,
	useGetLogsProviderThroughputHistogramQuery,
	useGetLogSessionSummaryByIdQuery,
	useGetDroppedRequestsQuery,
	useGetAvailableFilterDataQuery,
	useLazyGetLogSessionByIdQuery,
	useLazyGetLogsQuery,
	useLazyGetLogsStatsQuery,
	useLazyGetLogsHistogramQuery,
	useLazyGetLogsTokenHistogramQuery,
	useLazyGetLogsCostHistogramQuery,
	useLazyGetLogsModelHistogramQuery,
	useLazyGetLogsLatencyHistogramQuery,
	useLazyGetLogsProviderCostHistogramQuery,
	useLazyGetLogsProviderTokenHistogramQuery,
	useLazyGetLogsProviderLatencyHistogramQuery,
	useLazyGetLogsThroughputHistogramQuery,
	useLazyGetLogsProviderThroughputHistogramQuery,
	useGetModelRankingsQuery,
	useGetDimensionRankingsQuery,
	useLazyGetModelRankingsQuery,
	useLazyGetDimensionRankingsQuery,
	useLazyGetDroppedRequestsQuery,
	useLazyGetAvailableFilterDataQuery,
	useDeleteLogsMutation,
	useRecalculateLogCostsMutation,
	useGetRecalculateCostStatusQuery,
	useCancelRecalculateCostJobMutation,
	useLazyGetLogByIdQuery,
	useGetLogByIdQuery,
} = logsApi;