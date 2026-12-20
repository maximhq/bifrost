import i18n from "@/lib/i18n";
import type { BifrostError, OverheadBucket } from "@/lib/types/logs";
import type { OAuthConfig } from "@/lib/types/mcp";

const T = { ns: "config" } as const;

// Types for Relays (/api/relays) and Relay Logs
// (/api/relay-logs). They mirror core/schemas/relay.go and
// framework/logstore/relaylogs.go.

/** Where a poll request puts the job id (schemas.JobIDPlaceholder in Go). */
export const JOB_ID_PLACEHOLDER = "{{job.id}}";

export type RelayAuthType = "bearer" | "header" | "query" | "basic" | "aws_sigv4" | "none" | "per_user_oauth" | "per_user_headers";
export type RelayModelSource = "body" | "query";
export type RelayUnitsSource = "response" | "request";
export type RelayUnitsMeasure = "value" | "chars" | "body_bytes" | "body_chars";
export type RelayRouteMethod = "GET" | "POST" | "PUT" | "PATCH" | "DELETE" | "HEAD";

export const RelayAuthTypes: RelayAuthType[] = [
	"bearer",
	"header",
	"query",
	"basic",
	"aws_sigv4",
	"none",
	"per_user_oauth",
	"per_user_headers",
];

/** Whether the relay sends each user's or virtual key's own credential instead of one it holds. */
export function isPerUserRelayAuth(type: RelayAuthType | undefined): type is "per_user_oauth" | "per_user_headers" {
	return type === "per_user_oauth" || type === "per_user_headers";
}
export const RelayRouteMethods: RelayRouteMethod[] = ["GET", "POST", "PUT", "PATCH", "DELETE", "HEAD"];

export const RelayUnitsSources: RelayUnitsSource[] = ["response", "request"];
export const RelayUnitsMeasures: RelayUnitsMeasure[] = ["value", "chars", "body_bytes", "body_chars"];

export function relayAuthTypeLabel(type: RelayAuthType): string {
	switch (type) {
		case "bearer":
			return i18n.t("relays.credentials.authTypes.bearer", T);
		case "header":
			return i18n.t("relays.credentials.authTypes.header", T);
		case "query":
			return i18n.t("relays.credentials.authTypes.query", T);
		case "basic":
			return i18n.t("relays.credentials.authTypes.basic", T);
		case "aws_sigv4":
			return "AWS SigV4";
		case "none":
			return i18n.t("relays.credentials.authTypes.none", T);
		case "per_user_oauth":
			return i18n.t("relays.credentials.authTypes.perUserOauth", T);
		case "per_user_headers":
			return i18n.t("relays.credentials.authTypes.perUserHeaders", T);
	}
}

export function relayUnitsSourceLabel(source: RelayUnitsSource): string {
	return source === "response" ? i18n.t("relays.usage.sources.response", T) : i18n.t("relays.usage.sources.request", T);
}

export function relayUnitsMeasureLabel(measure: RelayUnitsMeasure): string {
	switch (measure) {
		case "value":
			return i18n.t("relays.usage.measures.value", T);
		case "chars":
			return i18n.t("relays.usage.measures.chars", T);
		case "body_bytes":
			return i18n.t("relays.usage.measures.bodyBytes", T);
		case "body_chars":
			return i18n.t("relays.usage.measures.bodyChars", T);
	}
}

/** A secret as the API carries it: a value (redacted on read), or an env./vault reference. */
export interface RelaySecret {
	value: string;
	ref?: string;
	type?: string;
}

export interface RelayAuthConfig {
	type: RelayAuthType;
	header_name?: string;
	query_param?: string;
	value_prefix?: string;
	aws?: { service: string };
	/** per_user_oauth: the OAuth client to register on save. Write-only: never returned. */
	oauth_config?: OAuthConfig;
	/** per_user_oauth: the registered OAuth client users and virtual keys sign in with. Read-only. */
	oauth_config_id?: string;
	/** per_user_headers: the header names each user or virtual key submits values for. */
	per_user_header_keys?: string[];
}

export interface RelayAWSCredential {
	access_key?: RelaySecret;
	secret_key?: RelaySecret;
	session_token?: RelaySecret;
	region?: RelaySecret;
	role_arn?: RelaySecret;
	external_id?: RelaySecret;
	session_name?: RelaySecret;
}

export interface RelayCredential {
	value?: RelaySecret;
	aws?: RelayAWSCredential;
}

export interface RelayUsageConfig {
	model_path?: string;
	model_source?: RelayModelSource;
	input_tokens_path?: string;
	output_tokens_path?: string;
	total_tokens_path?: string;
	cost_path?: string;
	cost_per_request?: number;
	units_path?: string;
	units_source?: RelayUnitsSource;
	units_measure?: RelayUnitsMeasure;
	cost_per_unit?: number;
	units_block_size?: number;
	units_minimum?: number;
}

export interface RelayStreamingConfig {
	paths?: string[];
}

export interface RelayJobConfig {
	id_path: string;
	poll: { method?: string; path: string; headers?: Record<string, string>; body?: string; content_type?: string };
	status_path: string;
	succeeded: string[];
	failed?: string[];
	interval_seconds?: number;
	timeout_seconds?: number;
	usage?: RelayUsageConfig;
	/** true: an id returned again after its job was charged is new work (APIs where the caller picks the id). */
	reused_id_is_new_job?: boolean;
}

/** One holder's relay_configs entry: ["*"] allows every route, route IDs only those, and an empty or missing list none. */
export interface RelayGrant {
	relay_name: string;
	routes?: string[];
}

export interface RelayRouteConfig {
	/** Stable UUID that relay grants name; the server assigns it and keeps it across edits. */
	id?: string;
	method: RelayRouteMethod;
	path: string;
	headers?: Record<string, string>;
	enabled?: boolean;
	billable?: boolean;
	stream?: boolean;
	usage?: RelayUsageConfig;
	job?: RelayJobConfig;
	/** Request body fields forced on every call: dotted path to JSON value, over the relay's. */
	body_overrides?: Record<string, unknown>;
	/** false: the relay's enforced fields are not written on this route; unset applies them. */
	inherit_body_overrides?: boolean;
}

export interface RelayNetworkConfig {
	timeout_seconds?: number;
	stream_idle_timeout_in_seconds?: number;
	max_conns_per_host?: number;
	insecure_skip_verify?: boolean;
	ca_cert_pem?: string;
}

export interface RelayProxyConfig {
	type: "none" | "http" | "socks5" | "environment";
	url?: RelaySecret;
	username?: RelaySecret;
	password?: RelaySecret;
	ca_cert_pem?: RelaySecret;
}

export interface Relay {
	name: string;
	description?: string;
	base_url: string;
	auth: RelayAuthConfig;
	credential?: RelayCredential;
	extra_headers?: Record<string, RelaySecret>;
	network?: RelayNetworkConfig;
	proxy_config?: RelayProxyConfig;
	usage?: RelayUsageConfig;
	streaming?: RelayStreamingConfig;
	routes?: RelayRouteConfig[];
	skip_route_check?: boolean;
	ignore_upstream_cost?: boolean;
	/** Request body fields forced on every call through the relay: dotted path to JSON value. */
	body_overrides?: Record<string, unknown>;
	/** Read-only: the path callers use, /relay/{name}. */
	url?: string;
	/** Route indices in the order the gateway tries them, reported by the API. */
	match_order?: number[];
}

export interface GetRelaysParams {
	search?: string;
	limit?: number;
	offset?: number;
}

export interface GetRelaysResponse {
	relays: Relay[];
	count: number;
	total_count: number;
}

export interface UsagePreviewSample {
	method: string;
	path: string;
	headers?: Record<string, string>;
	accept?: string;
	request_content_type?: string;
	request_body?: string;
	status_code?: number;
	response_content_type?: string;
	response_body?: string;
}

export interface UsagePreviewRequest {
	name?: string;
	config?: Relay;
	sample: UsagePreviewSample;
}

/** POST /api/relays/openapi-spec: the gateway fetches a document the browser cannot (CORS) for the route import. */
export interface RelayOpenAPISpecResponse {
	spec: string;
	/** The URL the document was read from after redirects; relative servers resolve against it. */
	spec_url: string;
}

export interface UsagePreview {
	route_index: number | null;
	route_allowed: boolean;
	status_check: boolean; // a caller's status check for one of the relay's jobs: relayed free
	billable: boolean;
	streams: boolean;
	counted: boolean;
	model_path: string;
	model_source: RelayModelSource;
	model: string;
	units_source: RelayUnitsSource;
	units_measure: RelayUnitsMeasure;
	units_path: string;
	units: number | null;
	units_billed: number | null;
	units_block_size: number;
	units_minimum: number;
	cost_per_unit: number;
	cost_per_request: number;
	extracted_cost: number | null;
	tokens: { input: number; output: number; total: number } | null;
	cost: number;
	notes: string[];
}

// --- Relay Logs ---

export type RelayLogStatus = "success" | "error" | "cancelled" | "processing";

/** How a job row's job was polled (job_debug); poll replies are never stored. */
export interface RelayJobDebug {
	// untracked: on a start call whose reply named no usable job id; last_error says why.
	outcome?: "succeeded" | "failed" | "unpriced" | "untracked";
	polls: number;
	last_status?: string;
	last_http_status?: number;
	last_error?: string;
	settled_by_request_id?: string;
	settled_at: string;
}

export interface RelayLog {
	id: string;
	timestamp: string;
	relay_name: string;
	kind: "call" | "job";
	method: string;
	path: string;
	route_path?: string;
	status: RelayLogStatus;
	status_code: number;
	streamed: boolean;
	/** The reply passed the large-payload response threshold; response_body is only a preview. */
	is_large_payload_response?: boolean;
	billable: boolean;
	model?: string;
	latency?: number; // ms, pre-hooks to the end of the reply
	upstream_latency?: number; // ms blocked on the upstream socket
	overhead_latency?: number; // Bifrost overhead (total minus upstream), ms
	overhead_breakdown?: OverheadBucket[]; // per-span self-time decomposition of overhead (microseconds)
	bytes_out: number;
	cost?: number;
	cost_per_request?: number;
	cost_per_unit?: number;
	extracted_cost?: number;
	units?: number;
	billed_units?: number;
	input_tokens?: number;
	output_tokens?: number;
	total_tokens?: number;
	job_id?: string;
	job_status?: string;
	job_debug?: RelayJobDebug;
	parent_log_id?: string;
	user_id?: string;
	user_name?: string;
	user_email?: string;
	virtual_key_id?: string;
	virtual_key_name?: string;
	team_id?: string;
	team_name?: string;
	customer_id?: string;
	customer_name?: string;
	business_unit_id?: string;
	business_unit_name?: string;
	project_id?: string;
	project_name?: string;
	session_id?: string; // session identity resolved at ingress (x-bf-session-id), as on LLM and MCP rows
	parent_request_id?: string; // parent named by the caller through baggage session-id, as on LLM rows
	agent_correlation_id?: string; // caller-supplied x-bf-agent-correlation-id, as on LLM rows
	user_agent?: string; // Raw HTTP User-Agent of the calling client
	client_ip?: string; // Caller IP: leftmost X-Forwarded-For, else X-Real-IP, else the TCP peer
	app?: string; // Backend-detected client app derived from user_agent
	request_id: string;
	metadata?: Record<string, unknown>; // logging headers, x-bf-lh-* labels, x-bf-dim-* dimensions and the key's metadata, as on LLM and MCP rows
	request_headers?: Record<string, string>; // the headers the matched route matches on
	request_body?: string;
	response_body?: string;
	content_hidden: boolean;
	error_details?: BifrostError;
	plugin_logs?: string; // JSON string of plugin execution logs grouped by plugin name
	budget_ids?: string[];
	rate_limit_ids?: string[];
}

export interface RelayLogFilters {
	/** IANA zone calendar periods and histogram days follow; the zone the user picked when unset. */
	timezone?: string;
	relay_names?: string[];
	methods?: string[];
	status?: string[];
	kinds?: string[];
	virtual_key_ids?: string[];
	user_ids?: string[];
	team_ids?: string[];
	customer_ids?: string[];
	business_unit_ids?: string[];
	project_ids?: string[];
	apps?: string[];
	billable?: boolean;
	min_cost?: number;
	max_cost?: number;
	min_latency?: number;
	max_latency?: number;
	/** Exact request-id lookup; set by the header's "Request ID" search mode. */
	request_id?: string;
	session_id?: string;
	/** Exact job id: a job route's start call and the settlement rows it produced. */
	job_id?: string;
	/** Job rows that ended without a price. */
	unpriced?: boolean;
	parent_request_id?: string;
	agent_correlation_id?: string;
	search?: string;
	/** Matches the request and response bodies, as content_search does on the LLM and MCP pages. */
	content_search?: string;
	period?: string;
	start_time?: string;
	end_time?: string;
}

export interface RelayLogPagination {
	limit: number;
	offset: number;
	sort_by: "timestamp" | "latency" | "cost";
	order: "asc" | "desc";
	total_count?: number;
}

export interface RelayLogSearchResponse {
	logs: RelayLog[];
	pagination: RelayLogPagination;
	has_logs: boolean;
}

export interface RelayLogStats {
	total_requests: number;
	success_count: number;
	error_count: number;
	cancelled_count: number;
	/** Over finished calls, cancelled ones counted, as the LLM logs stats measure it. */
	success_rate: number;
	average_latency: number;
	total_cost: number;
	total_units: number;
	total_bytes_out: number;
}

/** GET /api/relay-logs/stats with compare_to_previous=true: the window's stats plus the preceding window's. */
export interface RelayLogStatsResponse extends RelayLogStats {
	previous?: RelayLogStats;
	has_previous_period?: boolean;
}

export interface RelayHistogramBucket {
	timestamp: string;
	count: number;
	success: number;
	error: number;
	cancelled: number;
	cost: number;
	avg_latency: number; // ms, 0 when nothing was timed
	units: number; // billed units
	bytes_out: number;
}

export interface RelayHistogramResponse {
	buckets: RelayHistogramBucket[];
	bucket_size_seconds: number;
}

/** A named entity the filter sidebar lists by id. */
export interface RelayLogFilterEntity {
	id: string;
	name: string;
}

/**
 * The dimensions GET /api/relay-logs/filterdata can return. A request names the ones it wants with
 * `dimensions=`, so the response is partial: every field is present only when asked for.
 */
export interface RelayLogFilterData {
	relay_names: string[];
	methods: string[];
	apps: string[];
	virtual_keys: RelayLogFilterEntity[];
	users: RelayLogFilterEntity[];
	teams: RelayLogFilterEntity[];
	customers: RelayLogFilterEntity[];
	business_units: RelayLogFilterEntity[];
	projects: RelayLogFilterEntity[];
}

export type RelayLogFilterDimension = keyof RelayLogFilterData;

/** @deprecated Use RelayLogFilterData; kept so older imports keep compiling. */
export type RelayFilterData = RelayLogFilterData;