import type { RelayLogFilters, RelayLogPagination } from "@/lib/types/relays";
import { chartTimezone } from "@/lib/utils/bucketTime";

/** Filters sent as repeated query params, one value each. */
export const RELAY_LOG_MULTI_FILTER_KEYS = [
	"relay_names",
	"methods",
	"status",
	"kinds",
	"virtual_key_ids",
	"user_ids",
	"team_ids",
	"customer_ids",
	"business_unit_ids",
	"entity",
	"project_ids",
] as const;

/**
 * Builds the query string shared by the relay log list, stats and histogram requests so all three
 * narrow to the same rows. A relative period is sent as is for the server to resolve, so polling
 * always queries a rolling window.
 */
export function buildRelayLogQuery(filters: RelayLogFilters, pagination?: RelayLogPagination): string {
	const params = new URLSearchParams();
	if (pagination) {
		params.set("limit", String(pagination.limit));
		params.set("offset", String(pagination.offset));
		params.set("sort_by", pagination.sort_by);
		params.set("order", pagination.order);
	}
	for (const key of RELAY_LOG_MULTI_FILTER_KEYS) {
		for (const value of filters[key] ?? []) {
			if (value) params.append(key, value);
		}
	}
	// Apps are names an operator types into a user-agent mapping, so they go as one JSON array, as
	// the LLM logs send them: a comma inside a name must not split it.
	const apps = (filters.apps ?? []).filter(Boolean);
	if (apps.length > 0) params.set("apps", JSON.stringify(apps));
	if (filters.billable !== undefined) params.set("billable", String(filters.billable));
	// 0 is a real bound (max_cost=0 is "free calls only"), so only undefined and NaN mean unset.
	if (filters.min_cost !== undefined && Number.isFinite(filters.min_cost)) params.set("min_cost", String(filters.min_cost));
	if (filters.max_cost !== undefined && Number.isFinite(filters.max_cost)) params.set("max_cost", String(filters.max_cost));
	if (filters.min_latency !== undefined && Number.isFinite(filters.min_latency)) params.set("min_latency", String(filters.min_latency));
	if (filters.max_latency !== undefined && Number.isFinite(filters.max_latency)) params.set("max_latency", String(filters.max_latency));
	if (filters.request_id) params.set("request_id", filters.request_id);
	if (filters.session_id) params.set("session_id", filters.session_id);
	if (filters.job_id) params.set("job_id", filters.job_id);
	if (filters.unpriced) params.set("unpriced", "true");
	if (filters.parent_request_id) params.set("parent_request_id", filters.parent_request_id);
	if (filters.agent_correlation_id) params.set("agent_correlation_id", filters.agent_correlation_id);
	if (filters.search) params.set("search", filters.search);
	if (filters.content_search) params.set("content_search", filters.content_search);
	if (filters.period) {
		// The server resolves the period, as it does for the LLM logs, so every poll is a fresh
		// rolling window and the day periods follow the browser's timezone.
		params.set("period", filters.period);
	} else if (filters.start_time && filters.end_time) {
		params.set("start_time", filters.start_time);
		params.set("end_time", filters.end_time);
	}
	// Calendar periods start, and histogram days split, at midnight in the zone the charts label.
	params.set("timezone", filters.timezone || chartTimezone());
	return params.toString();
}

/**
 * Turns the text of a cost bound input into the filter value: undefined for empty or
 * unparsable text and for negative numbers (a cost is never below zero), else the number.
 */
export function parseCostBound(raw: string): number | undefined {
	const trimmed = raw.trim();
	if (trimmed === "") return undefined;
	const n = Number(trimmed);
	if (!Number.isFinite(n) || n < 0) return undefined;
	return n;
}

/** Text for a cost bound input: an unset bound is an empty field. */
export function formatCostBound(value: number | undefined): string {
	return value === undefined || !Number.isFinite(value) ? "" : String(value);
}