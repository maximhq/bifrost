// Governance types that match the Go backend structures

import { ModelProviderName, RequestType } from "./config";
import type { RelayGrant } from "./relays";

/** Window settings the reset duration cannot express. Only valid on "1Q". */
export interface BudgetResetConfig {
	/** First month of Q1 as 1-12; omitted means January. */
	quarter_start_month?: number;
}

/** Traffic a budget is charged by: model requests, MCP tool executions, or both (shared, the default). */
export type LimitScope = "shared" | "model" | "mcp";

export interface Budget {
	id: string;
	max_limit: number; // In dollars
	reset_duration: string; // e.g., "30s", "5m", "1h", "1d", "1w", "1M", "1Q"
	reset_config?: BudgetResetConfig;
	scope?: LimitScope;
	current_usage: number; // In dollars
	last_reset: string; // ISO timestamp
	override_amount?: number;
	override_mode?: BudgetOverrideMode;
	override_cycles_remaining?: number;
}

export type BudgetOverrideMode = "cycles" | "forever";

export interface BudgetOverrideRequest {
	amount: number;
	mode: BudgetOverrideMode;
	cycles?: number;
}

export interface BudgetOverrideResponse {
	budget: Budget;
	effective_max_limit: number;
}

export interface RateLimit {
	id: string;
	// Flexible token limits
	token_max_limit?: number; // Maximum tokens allowed
	token_reset_duration?: string; // e.g., "30s", "5m", "1h", "1d", "1w", "1M"
	token_current_usage: number; // Current token usage
	token_last_reset: string; // ISO timestamp
	// Flexible request limits
	request_max_limit?: number; // Maximum requests allowed
	request_reset_duration?: string; // e.g., "30s", "5m", "1h", "1d", "1w", "1M"
	request_current_usage: number; // Current request usage
	request_last_reset: string; // ISO timestamp
	scope?: LimitScope; // Set on a request limit (an entry of request_limits): the traffic it counts
}

/** One request limit of a holder's request_limits: a request-only RateLimit row with a scope. */
export type RequestLimit = RateLimit;

/** One request limit in a create/update payload; id matches an existing rule, keeping its counter. */
export interface RequestLimitRequest {
	id?: string;
	max_limit: number;
	reset_duration: string;
	scope?: LimitScope; // Omitted means "shared"
}

export interface Team {
	id: string;
	name: string;
	customer_id?: string;
	rate_limit_id?: string;
	// Team-wide: applies to all team budgets and the team rate limit
	calendar_aligned?: boolean;
	// The team's own content-logging decision: absent/null inherits, true forces content off, false
	// forces it on. Outranks the virtual key and provider key.
	disable_content_logging?: boolean | null;
	// Number of virtual keys assigned to this team (server-computed via a
	// correlated subquery; the list endpoints report this instead of embedding
	// the virtual keys themselves)
	virtual_key_count?: number;
	// Populated relationships
	customer?: Customer;
	budgets?: Budget[]; // Multi-budget: each with a distinct reset_duration
	rate_limit?: RateLimit; // Token limit (a legacy row may still carry request fields)
	request_limits?: RequestLimit[];
}

export interface Customer {
	id: string;
	name: string;
	rate_limit_id?: string;
	calendar_aligned?: boolean;
	// Number of virtual keys owned by this customer (server-computed; the list
	// endpoint reports this instead of embedding the virtual keys themselves)
	virtual_key_count?: number;
	// Number of teams attached to this customer (server-computed on the list endpoint)
	team_count?: number;
	// Populated relationships
	teams?: Team[];
	budgets?: Budget[];
	rate_limit?: RateLimit;
	request_limits?: RequestLimit[];
}

export interface DBKey {
	key_id: string; // UUID identifier for the key
	name: string; // Name of the key
	provider_id: string; // identifier for the provider
	models: string[]; // List of models this key can access
	provider: ModelProviderName; // Provider name
	// Omitted by the API when unset, which the Go side reads as enabled.
	enabled?: boolean;
}

export interface RedactedDBKey {
	id: string;
	name: string;
	models: string[];
	weight: number;
}

export interface VirtualKey {
	id: string;
	name: string;
	value: string; // The actual key value
	description?: string;
	provider_configs?: VirtualKeyProviderConfig[];
	mcp_configs?: VirtualKeyMCPConfig[];
	agent_grants?: VirtualKeyAgentGrant[];
	relay_configs?: RelayGrant[];
	// Virtual MCPs this key is assigned to. Populated by the single-VK GET, not the list.
	virtual_mcp_ids?: number[];
	team_id?: string;
	customer_id?: string;
	rate_limit_id?: string;
	is_active: boolean;
	expires_at?: string | null; // ISO 8601 UTC timestamp; null or absent means never expires
	// Tri-state: absent/null inherits client.delete_expired_virtual_keys, true/false override it.
	delete_after_expire?: boolean | null;
	previous_value_expires_at?: string | null; // When set, the pre-rotation value still authenticates until this time
	rotated_at?: string | null; // Timestamp of the last value rotation
	calendar_aligned?: boolean;
	// When true, every provider is allowed; provider_configs remain optional per-provider overrides
	allow_all_providers?: boolean;
	// Tri-state: absent/null inherits client.disable_content_logging, true forces content off for
	// this key's traffic, false forces it on for the log store.
	disable_content_logging?: boolean | null;
	// Custom key/value attribution (cost center, owner, ...). Snapshotted onto each log row, so logs
	// can be filtered by it. Absent when the key has none.
	metadata?: Record<string, string>;
	created_at: string;
	updated_at: string;
	// The third owner a key can have, alongside a team and a customer. Business units are an
	// enterprise table this model does not preload, so its name arrives on `business_unit` below.
	business_unit_id?: string;
	// Populated relationships
	team?: Team;
	customer?: Customer;
	// Owning business unit, named by the enterprise build; absent in OSS and when unresolved.
	business_unit?: { id: string; name: string };
	budgets?: Budget[];
	rate_limit?: RateLimit;
	request_limits?: RequestLimit[]; // The key's own rules of every scope, stored on its holder-level model config
	// Read-only, server-computed: true when the VK is governed by an access profile.
	// Lets the UI lock edits and show the managed-key notice without the separately
	// RBAC-gated access-profile lookup.
	is_access_profile_managed?: boolean;
	// Read-only, server-computed: the user this key is assigned to, or null when it
	// is assigned to a team, a customer, or nothing. Absent (rather than null) when
	// the response came from a path that does not resolve assignees, so callers can
	// tell "unassigned" from "unknown". Always null in OSS, which has no users.
	assigned_user?: { id: string; name: string; email: string } | null;
	config_hash?: string; // Present when config is synced from config.json
}

// Per-model budgets/rate-limits under a provider config, surfaced on the VK for display/edit.
export interface VirtualKeyModelBudget {
	model_name: string;
	budgets?: Budget[];
	rate_limit?: RateLimit;
	request_limits?: RequestLimit[];
}

export interface VirtualKeyProviderConfig {
	id?: number;
	provider: string;
	weight: number | null;
	allowed_models: string[];
	blacklisted_models: string[];
	allow_all_keys: boolean; // True means all keys allowed; false with empty keys means no keys allowed
	budgets?: Budget[];
	rate_limit?: RateLimit;
	request_limits?: RequestLimit[];
	model_budgets?: VirtualKeyModelBudget[]; // Per-model budgets/rate-limits under this provider
	keys?: DBKey[]; // Associated database keys for this provider (only used when allow_all_keys is false)
}

/** A virtual key's grant to call one registered A2A agent. Agents are keyed by name. */
export interface VirtualKeyAgentGrant {
	virtual_key_id: string;
	agent_name: string;
	created_at: string;
}

export interface VirtualKeyMCPConfig {
	id?: number;
	virtual_key_id?: string;
	mcp_client_id?: number;
	mcp_client?: {
		id: number;
		client_id?: string;
		name: string;
		connection_type: string;
		connection_string?: string;
		tools_to_execute: string[];
		disabled?: boolean;
		created_at: string;
		updated_at: string;
	};
	tools_to_execute?: string[];
}

// Request interfaces for create/update operations (still use mcp_client_name)
export interface VirtualKeyMCPConfigRequest {
	id?: number;
	mcp_client_name: string;
	tools_to_execute?: string[];
}

export interface UsageStats {
	virtual_key_id: string;
	provider?: string;
	model?: string;
	tokens_current_usage: number;
	requests_current_usage: number;
	tokens_last_reset: string;
	requests_last_reset: string;
}

// One per-model budget/rate-limit group in a provider-config request. model_name must be a
// concrete model (not the "*" wildcard, which is the provider-level tier).
export interface VirtualKeyModelBudgetRequest {
	model_name: string;
	budgets?: CreateBudgetRequest[];
	rate_limit?: CreateRateLimitRequest;
	request_limits?: RequestLimitRequest[];
}

// Request interfaces for provider config operations
export interface VirtualKeyProviderConfigRequest {
	provider: string;
	weight?: number | null;
	allowed_models?: string[];
	blacklisted_models?: string[];
	budgets?: CreateBudgetRequest[];
	rate_limit?: CreateRateLimitRequest;
	request_limits?: RequestLimitRequest[];
	model_budgets?: VirtualKeyModelBudgetRequest[];
	key_ids?: string[]; // List of DBKey UUIDs to associate with this provider config
}

export interface VirtualKeyProviderConfigUpdateRequest {
	id?: number;
	provider: string;
	weight?: number | null;
	allowed_models?: string[];
	blacklisted_models?: string[];
	budgets?: CreateBudgetRequest[];
	rate_limit?: UpdateRateLimitRequest;
	request_limits?: RequestLimitRequest[]; // Omitted leaves them unchanged unless rate_limit is sent (its request fields are then the full set); [] removes all
	model_budgets?: VirtualKeyModelBudgetRequest[]; // Full desired per-model set when provider_configs is supplied
	key_ids?: string[]; // List of DBKey UUIDs to associate with this provider config
}

// Request types for API calls
export interface CreateVirtualKeyRequest {
	name: string;
	description?: string;
	provider_configs?: VirtualKeyProviderConfigRequest[];
	mcp_configs?: VirtualKeyMCPConfigRequest[];
	agent_grants?: { agent_name: string }[];
	relay_configs?: RelayGrant[];
	team_id?: string;
	customer_id?: string;
	// Third owner, mutually exclusive with team_id and customer_id (enterprise).
	business_unit_id?: string;
	budgets?: CreateBudgetRequest[];
	rate_limit?: CreateRateLimitRequest;
	request_limits?: RequestLimitRequest[];
	is_active?: boolean;
	calendar_aligned?: boolean;
	allow_all_providers?: boolean; // When true, all providers are allowed
	expires_at?: string; // RFC3339 UTC timestamp; omit for a key that never expires
	disable_content_logging?: boolean; // Omit to inherit the client setting; true forces content off, false forces it on
	metadata?: Record<string, string>; // Custom key/value attribution; omit for none
	delete_after_expire?: boolean; // Omit to inherit client.delete_expired_virtual_keys; true/false override it; requires expires_at
}

export interface UpdateVirtualKeyRequest {
	name?: string;
	description?: string;
	provider_configs?: VirtualKeyProviderConfigUpdateRequest[];
	mcp_configs?: VirtualKeyMCPConfigRequest[];
	agent_grants?: { agent_name: string }[];
	relay_configs?: RelayGrant[];
	team_id?: string | null;
	customer_id?: string | null;
	// Third owner, mutually exclusive with team_id and customer_id (enterprise); null clears it.
	business_unit_id?: string | null;
	budgets?: CreateBudgetRequest[];
	rate_limit?: UpdateRateLimitRequest;
	request_limits?: RequestLimitRequest[]; // Omitted leaves them unchanged unless rate_limit is sent (its request fields are then the full set); [] removes all
	is_active?: boolean;
	calendar_aligned?: boolean;
	allow_all_providers?: boolean; // When true, all providers are allowed; omit to leave unchanged
	reset_budget_usage?: boolean;
	expires_at?: string; // RFC3339 UTC timestamp sets a new expiry, "" clears it, omit to leave unchanged
	disable_content_logging?: boolean | null; // null clears back to inherit, true/false set it, omit to leave unchanged
	metadata?: Record<string, string>; // Replaces the metadata as a whole: {} clears it, omit to leave unchanged
	delete_after_expire?: boolean | null; // null clears back to inherit, true/false set it, omit to leave unchanged; a value requires an expiry
}

export interface BulkRotateVirtualKeysRequest {
	ids: string[];
}

export interface BulkRotateVirtualKeysResponse {
	message: string;
	virtual_keys: VirtualKey[];
	errors?: Record<string, string>;
	loaded?: Record<string, boolean>; // per rotated key: false when saved but not loaded into memory
}

export interface CreateTeamRequest {
	name: string;
	customer_id?: string;
	budgets?: CreateBudgetRequest[]; // Multi-budget: each must have a unique reset_duration
	rate_limit?: CreateRateLimitRequest;
	request_limits?: RequestLimitRequest[];
	calendar_aligned?: boolean; // Team-wide: applies to all team budgets and the team rate limit
	disable_content_logging?: boolean; // Omit to inherit; true forces content off, false forces it on
}

export interface UpdateTeamRequest {
	name?: string;
	customer_id?: string;
	budgets?: CreateBudgetRequest[]; // Replaces all team budgets; empty array clears
	rate_limit?: UpdateRateLimitRequest;
	request_limits?: RequestLimitRequest[]; // Omitted leaves them unchanged unless rate_limit is sent (its request fields are then the full set); [] removes all
	calendar_aligned?: boolean;
	/** Zero current usage on the reconciled budgets. The reset window is unchanged. */
	reset_budget_usage?: boolean;
	disable_content_logging?: boolean | null; // null clears back to inherit, true/false set it, omit to leave unchanged
}

export interface CreateCustomerRequest {
	name: string;
	budgets?: CreateBudgetRequest[];
	budget?: CreateBudgetRequest; // deprecated: use budgets
	rate_limit?: CreateRateLimitRequest;
	request_limits?: RequestLimitRequest[];
	calendar_aligned?: boolean;
}

export interface UpdateCustomerRequest {
	name?: string;
	budgets?: CreateBudgetRequest[]; // nil=no change, []=remove all
	budget?: UpdateBudgetRequest; // deprecated: use budgets
	rate_limit?: UpdateRateLimitRequest;
	request_limits?: RequestLimitRequest[]; // Omitted leaves them unchanged unless rate_limit is sent (its request fields are then the full set); [] removes all
	calendar_aligned?: boolean;
	/** Zero current usage on the reconciled budgets. The reset window is unchanged. */
	reset_budget_usage?: boolean;
}

export interface CreateBudgetRequest {
	id?: string;
	max_limit: number; // In dollars
	reset_duration: string; // e.g., "30s", "5m", "1h", "1d", "1w", "1M", "1Q"
	reset_config?: BudgetResetConfig;
	scope?: LimitScope;
}

export interface UpdateBudgetRequest {
	max_limit?: number;
	reset_duration?: string;
	reset_config?: BudgetResetConfig;
}

export interface CreateRateLimitRequest {
	token_max_limit?: number; // Maximum tokens allowed
	token_reset_duration?: string; // e.g., "30s", "5m", "1h", "1d", "1w", "1M"
	request_max_limit?: number; // Maximum requests allowed
	request_reset_duration?: string; // e.g., "30s", "5m", "1h", "1d", "1w", "1M"
}

export interface UpdateRateLimitRequest {
	token_max_limit?: number | null; // Maximum tokens allowed (null to clear)
	token_reset_duration?: string | null; // e.g., "30s", "5m", "1h", "1d", "1w", "1M" (null to clear)
	request_max_limit?: number | null; // Maximum requests allowed (null to clear)
	request_reset_duration?: string | null; // e.g., "30s", "5m", "1h", "1d", "1w", "1M" (null to clear)
}

export interface ResetUsageRequest {
	virtual_key_id: string;
	provider?: string;
	model?: string;
}

// Query params
/** Virtual key list sort columns. The budget_* and rate_limit_* values sort by usage the server resolves. */
export type VirtualKeySortBy =
	| "name"
	| "budget_used"
	| "budget_spent"
	| "budget_limit"
	| "rate_limit_used"
	| "rate_limit_tokens"
	| "rate_limit_requests"
	| "rate_limit_token_limit"
	| "rate_limit_request_limit"
	| "created_at"
	| "status";

export interface GetVirtualKeysParams {
	limit?: number;
	offset?: number;
	search?: string;
	customer_id?: string;
	team_id?: string;
	/** Enterprise-only owner kind; a key names at most one owner, so this ORs with the other two. */
	business_unit_id?: string;
	/** Enterprise-only: filters to virtual keys assigned to this user. */
	user_id?: string;
	exclude_access_profile_managed_virtual?: boolean;
	exclude_assigned_virtual_keys?: boolean;
	for_user_assignment?: boolean;
	sort_by?: VirtualKeySortBy;
	order?: "asc" | "desc";
	export?: boolean;
	/** Exact-match metadata filters, sent as metadata_<key>=<value> and AND-ed server-side. */
	metadata?: Record<string, string>;
}

// Response types
export interface GetVirtualKeysResponse {
	virtual_keys: VirtualKey[];
	count: number;
	total_count: number;
	limit: number;
	offset: number;
}

export interface GetTeamsParams {
	limit?: number;
	offset?: number;
	search?: string;
	customer_id?: string;
	sort_by?: string;
	order?: "asc" | "desc";
}

export interface GetTeamsResponse {
	teams: Team[];
	count: number;
	total_count: number;
	limit: number;
	offset: number;
}

export interface GetCustomersParams {
	limit?: number;
	offset?: number;
	search?: string;
	sort_by?: string;
	order?: "asc" | "desc";
}

export interface GetCustomersResponse {
	customers: Customer[];
	count: number;
	total_count: number;
	limit: number;
	offset: number;
}

export interface GetBudgetsResponse {
	budgets: Budget[];
	count: number;
}

export interface GetRateLimitsResponse {
	rate_limits: RateLimit[];
	count: number;
}

export interface GetUsageStatsResponse {
	virtual_key_id?: string;
	usage_stats: UsageStats | UsageStats[];
}

export interface DebugStatsResponse {
	plugin_stats: Record<string, any>;
	database_stats: {
		virtual_keys_count: number;
		teams_count: number;
		customers_count: number;
		budgets_count: number;
		rate_limits_count: number;
		usage_tracking_count: number;
		audit_logs_count: number;
	};
	timestamp: string;
}

export interface HealthCheckResponse {
	status: "healthy" | "unhealthy" | "warning";
	timestamp: string;
	checks: Record<
		string,
		{
			status: "healthy" | "unhealthy" | "warning";
			error?: string;
			message?: string;
		}
	>;
}

// Model Config for per-model budgeting and rate limiting
export interface ModelConfig {
	id: string;
	model_name: string;
	provider?: string; // Optional provider - if empty/null, applies to all providers
	scope?: string; // "global" (default) or "virtual_key"
	scope_id?: string; // Target of a non-global scope (e.g. the virtual key ID)
	scope_name?: string; // Resolved, human-readable name of the scope target (read-only)
	// What externally manages this config, e.g. the access profile that materialized
	// it (read-only). source_id addresses the SOURCE, not scope_id — for an
	// access-profile-scoped row scope_id is the user's association row.
	source_type?: string;
	source_id?: string;
	source_name?: string;
	calendar_aligned?: boolean; // Snap budget resets to calendar boundaries (inherited from VK for vk scope)
	rate_limit_id?: string;
	// Populated relationships
	budgets?: Budget[]; // Multi-budget: each with a distinct reset_duration
	budget?: Budget; // Deprecated: superseded by budgets (kept for back-compat reads)
	rate_limit?: RateLimit;
	request_limits?: RequestLimit[];
	created_at: string;
	updated_at: string;
}

// Request types for model config operations
export interface CreateModelConfigRequest {
	model_name: string;
	provider?: string; // Optional provider - if empty/null, applies to all providers
	scope?: string; // Defaults to "global" if omitted
	scope_id?: string; // Required for non-global scopes (e.g. the virtual key ID)
	budgets?: CreateBudgetRequest[];
	rate_limit?: CreateRateLimitRequest;
	request_limits?: RequestLimitRequest[];
}

export interface UpdateModelConfigRequest {
	model_name?: string;
	provider?: string; // Optional provider - if empty/null, applies to all providers
	budgets?: CreateBudgetRequest[]; // Full desired set; reconciled against existing
	rate_limit?: UpdateRateLimitRequest;
	request_limits?: RequestLimitRequest[]; // Full desired set; omitted leaves them unchanged unless rate_limit is sent (its request fields are then the full set); [] removes all
	/** Zero current usage on the reconciled budgets. The reset window is unchanged. */
	reset_budget_usage?: boolean;
}

export interface GetModelConfigsParams {
	/** "mcp" lists the rows MCP tool executions are charged by: holder-level rows with a Shared or MCP budget. */
	applies_to?: "mcp";
	/** Only holder-level rows (all models, no provider): with scope and scope_id, the target's own row. */
	holder_level?: boolean;
	limit?: number;
	offset?: number;
	search?: string;
	scope?: string;
	scope_id?: string;
	provider?: string;
}

// Response types for model configs
export interface GetModelConfigsResponse {
	model_configs: ModelConfig[];
	count: number;
	total_count: number;
	limit: number;
	offset: number;
}

export type PricingOverrideScopeKind =
	| "global"
	| "provider"
	| "provider_key"
	| "virtual_key"
	| "virtual_key_provider"
	| "virtual_key_provider_key"
	| "user"
	| "user_provider"
	| "user_provider_key";
export type PricingOverrideMatchType = "exact" | "wildcard";

export interface PricingOverridePatch {
	// Token
	input_cost_per_token?: number;
	output_cost_per_token?: number;
	input_cost_per_token_batches?: number;
	output_cost_per_token_batches?: number;
	input_cost_per_token_priority?: number;
	output_cost_per_token_priority?: number;
	input_cost_per_token_ultrafast?: number;
	output_cost_per_token_ultrafast?: number;
	input_cost_per_token_flex?: number;
	output_cost_per_token_flex?: number;
	input_cost_per_token_decisions?: number;
	output_cost_per_token_decisions?: number;
	input_cost_per_character?: number;
	input_cost_per_token_fast?: number;
	output_cost_per_token_fast?: number;
	// 128k tier
	input_cost_per_token_above_128k_tokens?: number;
	output_cost_per_token_above_128k_tokens?: number;
	input_cost_per_image_above_128k_tokens?: number;
	input_cost_per_video_per_second_above_128k_tokens?: number;
	input_cost_per_audio_per_second_above_128k_tokens?: number;
	// 100k tier
	input_cost_per_token_above_100k_tokens?: number;
	output_cost_per_token_above_100k_tokens?: number;
	// 200k tier
	input_cost_per_token_above_200k_tokens?: number;
	input_cost_per_token_above_200k_tokens_priority?: number;
	output_cost_per_token_above_200k_tokens?: number;
	output_cost_per_token_above_200k_tokens_priority?: number;
	// 272k tier
	input_cost_per_token_above_272k_tokens?: number;
	input_cost_per_token_above_272k_tokens_priority?: number;
	input_cost_per_token_flex_above_272k_tokens?: number;
	output_cost_per_token_above_272k_tokens?: number;
	output_cost_per_token_above_272k_tokens_priority?: number;
	output_cost_per_token_flex_above_272k_tokens?: number;
	input_cost_per_token_above_272k_tokens_ultrafast?: number;
	output_cost_per_token_above_272k_tokens_ultrafast?: number;
	// Cache
	cache_creation_input_token_cost?: number;
	cache_read_input_token_cost?: number;
	cache_creation_input_token_cost_above_200k_tokens?: number;
	cache_read_input_token_cost_above_200k_tokens?: number;
	cache_read_input_token_cost_above_200k_tokens_priority?: number;
	cache_creation_input_token_cost_above_1hr?: number;
	cache_creation_input_token_cost_above_1hr_above_200k_tokens?: number;
	cache_creation_input_token_cost_above_100k_tokens?: number;
	cache_read_input_token_cost_above_100k_tokens?: number;
	cache_creation_input_token_cost_above_1hr_above_100k_tokens?: number;
	cache_creation_input_audio_token_cost?: number;
	cache_read_input_token_cost_priority?: number;
	cache_read_input_token_cost_ultrafast?: number;
	cache_read_input_token_cost_flex?: number;
	cache_read_input_image_token_cost?: number;
	cache_read_input_token_cost_above_272k_tokens?: number;
	cache_read_input_token_cost_above_272k_tokens_priority?: number;
	cache_read_input_token_cost_flex_above_272k_tokens?: number;
	cache_read_input_token_cost_above_272k_tokens_ultrafast?: number;
	cache_creation_input_token_cost_above_272k_tokens?: number;
	cache_creation_input_token_cost_flex?: number;
	cache_creation_input_token_cost_flex_above_272k_tokens?: number;
	cache_creation_input_token_cost_above_272k_tokens_ultrafast?: number;
	cache_creation_input_token_cost_priority?: number;
	cache_creation_input_token_cost_above_272k_tokens_priority?: number;
	cache_creation_input_token_cost_ultrafast?: number;
	cache_creation_input_token_cost_fast?: number;
	cache_creation_input_token_cost_above_1hr_fast?: number;
	cache_creation_input_token_cost_above_12hr?: number;
	cache_creation_input_token_cost_above_12hr_above_272k_tokens?: number;
	cache_creation_input_token_cost_above_12hr_priority?: number;
	cache_creation_input_token_cost_above_12hr_above_272k_tokens_priority?: number;
	cache_creation_input_token_cost_above_12hr_flex?: number;
	cache_creation_input_token_cost_above_12hr_above_272k_tokens_flex?: number;
	cache_creation_input_token_cost_above_12hr_ultrafast?: number;
	cache_creation_input_token_cost_above_12hr_above_272k_tokens_ultrafast?: number;
	cache_read_input_token_cost_fast?: number;
	// Image
	input_cost_per_image_token?: number;
	output_cost_per_image_token?: number;
	input_cost_per_image?: number;
	input_cost_per_pixel?: number;
	output_cost_per_image?: number;
	output_cost_per_pixel?: number;
	output_cost_per_image_premium_image?: number;
	output_cost_per_image_above_512_and_512_pixels?: number;
	output_cost_per_image_above_512_and_512_pixels_and_premium_image?: number;
	output_cost_per_image_above_1024_and_1024_pixels?: number;
	output_cost_per_image_above_1024_and_1024_pixels_and_premium_image?: number;
	output_cost_per_image_above_1024_and_1536_pixels?: number;
	output_cost_per_image_above_1536_and_1024_pixels?: number;
	output_cost_per_image_above_2048_and_2048_pixels?: number;
	output_cost_per_image_above_4096_and_4096_pixels?: number;
	output_cost_per_image_above_4_megapixels?: number;
	output_cost_per_image_above_8_megapixels?: number;
	output_cost_per_image_above_16_megapixels?: number;
	output_cost_per_image_above_32_megapixels?: number;
	output_cost_per_image_above_64_megapixels?: number;
	output_cost_per_image_low_quality?: number;
	output_cost_per_image_medium_quality?: number;
	output_cost_per_image_high_quality?: number;
	output_cost_per_image_auto_quality?: number;
	output_cost_per_image_above_1024_and_1024_pixels_low_quality?: number;
	output_cost_per_image_above_1024_and_1536_pixels_low_quality?: number;
	output_cost_per_image_above_1536_and_1024_pixels_low_quality?: number;
	output_cost_per_image_above_1024_and_1024_pixels_medium_quality?: number;
	output_cost_per_image_above_1024_and_1536_pixels_medium_quality?: number;
	output_cost_per_image_above_1536_and_1024_pixels_medium_quality?: number;
	output_cost_per_image_above_1024_and_1024_pixels_high_quality?: number;
	output_cost_per_image_above_1024_and_1536_pixels_high_quality?: number;
	output_cost_per_image_above_1536_and_1024_pixels_high_quality?: number;
	output_cost_per_image_above_1024_and_1024_pixels_standard_quality?: number;
	output_cost_per_image_above_1024_and_1536_pixels_standard_quality?: number;
	output_cost_per_image_above_1536_and_1024_pixels_standard_quality?: number;
	// Audio/Video
	input_cost_per_audio_token?: number;
	input_cost_per_audio_per_second?: number;
	input_cost_per_second?: number;
	input_cost_per_video_per_second?: number;
	output_cost_per_audio_token?: number;
	output_cost_per_video_per_second?: number;
	output_cost_per_second?: number;
	output_cost_per_video_per_second_480p?: number;
	output_cost_per_video_per_second_720p?: number;
	output_cost_per_video_per_second_1024p?: number;
	output_cost_per_video_per_second_1080p?: number;
	output_cost_per_video_per_second_4k?: number;
	output_cost_per_video_token?: number;
	// Azure Voice Live
	input_cost_per_token_voice_live?: number;
	output_cost_per_token_voice_live?: number;
	cache_read_input_token_cost_voice_live?: number;
	input_cost_per_audio_token_voice_live?: number;
	output_cost_per_audio_token_voice_live?: number;
	input_cost_per_standard_speech_audio_token_voice_live?: number;
	output_cost_per_standard_speech_audio_token_voice_live?: number;
	input_cost_per_custom_speech_audio_token_voice_live?: number;
	output_cost_per_custom_speech_audio_token_voice_live?: number;
	// Realtime avatar
	output_cost_per_avatar_second?: number;
	output_cost_per_custom_avatar_second?: number;
	// Other
	web_search_cost_per_request?: number;
	input_cost_per_query?: number;
	code_interpreter_cost_per_session?: number;
	inference_geo_us_multiplier?: number;
	cost_per_request?: number;
	// OCR
	ocr_cost_per_page?: number;
	annotation_cost_per_page?: number;
	// Time of day
	off_peak_cost_multiplier?: number;
	peak_hours?: PeakHoursSchedule;
}

/**
 * Recurring weekly windows during which a model is billed at its peak (base)
 * rates. Any instant outside every window is off-peak and is discounted by
 * `off_peak_cost_multiplier`.
 */
export interface PeakHoursSchedule {
	/** IANA location name (e.g. "UTC", "Asia/Shanghai"). Empty means UTC. */
	timezone?: string;
	windows?: PeakHoursWindow[];
}

export interface PeakHoursWindow {
	/** Weekdays, 0 = Sunday through 6 = Saturday. */
	days: number[];
	/** "HH:MM" in the schedule's timezone, inclusive. */
	start: string;
	/** "HH:MM" in the schedule's timezone, exclusive; <= start wraps midnight. */
	end: string;
}

export interface PricingOverride {
	id: string;
	name: string;
	scope_kind: PricingOverrideScopeKind;
	user_id?: string;
	virtual_key_id?: string;
	provider_id?: string;
	provider_key_id?: string;
	match_type: PricingOverrideMatchType;
	pattern: string;
	request_types?: RequestType[];
	pricing_patch: string;
	config_hash?: string;
	created_at: string;
	updated_at: string;
}

export interface CreatePricingOverrideRequest {
	name: string;
	scope_kind: PricingOverrideScopeKind;
	user_id?: string;
	virtual_key_id?: string;
	provider_id?: string;
	provider_key_id?: string;
	match_type: PricingOverrideMatchType;
	pattern: string;
	request_types: RequestType[];
	patch?: PricingOverridePatch;
}

export interface UpdatePricingOverrideRequest {
	name?: string;
	scope_kind?: PricingOverrideScopeKind;
	user_id?: string;
	virtual_key_id?: string;
	provider_id?: string;
	provider_key_id?: string;
	match_type?: PricingOverrideMatchType;
	pattern?: string;
	request_types?: string[];
	patch?: PricingOverridePatch;
}

export interface GetPricingOverridesResponse {
	pricing_overrides: PricingOverride[];
	count: number;
	total_count: number;
	limit: number;
	offset: number;
}

// Provider governance - for extending provider with budget/rate limit
export interface ProviderGovernance {
	provider: string;
	budget?: Budget; // deprecated: use budgets
	budgets?: Budget[];
	rate_limit?: RateLimit;
	request_limits?: RequestLimit[];
	calendar_aligned?: boolean;
}

export interface UpdateProviderGovernanceRequest {
	budgets?: CreateBudgetRequest[]; // [] = remove all
	rate_limit?: UpdateRateLimitRequest;
	request_limits?: RequestLimitRequest[]; // Omitted leaves them unchanged unless rate_limit is sent (its request fields are then the full set); [] removes all
	calendar_aligned?: boolean;
	/** Zero current usage on the reconciled budgets. The reset window is unchanged. */
	reset_budget_usage?: boolean;
}

export interface GetProviderGovernanceResponse {
	providers: ProviderGovernance[];
	count: number;
}