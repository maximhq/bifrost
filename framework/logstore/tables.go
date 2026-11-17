package logstore

import (
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/bytedance/sonic"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/maximhq/bifrost/framework/usageticket"

	"gorm.io/gorm"
)

// sanitizeJSONForJSONB removes JSON escape sequences that PostgreSQL's jsonb
// type cannot represent, though plain TEXT and the json type (and so IS JSON)
// accept them: the NUL escape \u0000 (22P05) is dropped, and an unpaired
// surrogate escape (22P02) becomes \ufffd. It walks the string escape by
// escape, so an escaped backslash followed by the text "u0000" is left intact.
// A string without \u is returned as-is without allocating.
func sanitizeJSONForJSONB(s string) string {
	if !strings.Contains(s, `\u`) {
		return s
	}
	var b strings.Builder
	last := 0
	for i := 0; i+1 < len(s); i++ {
		if s[i] != '\\' {
			continue
		}
		if s[i+1] != 'u' {
			i++ // skip the escaped character, including a second backslash
			continue
		}
		cp, ok := jsonHex4(s, i+2)
		if !ok {
			i++
			continue
		}
		end := i + 6
		var repl string
		switch {
		case cp == 0:
			repl = ""
		case cp >= 0xD800 && cp <= 0xDBFF:
			if low, ok := jsonHex4(s, end+2); ok && end+1 < len(s) && s[end] == '\\' && s[end+1] == 'u' && low >= 0xDC00 && low <= 0xDFFF {
				i = end + 5 // a valid pair is kept as written
				continue
			}
			repl = "\\ufffd"
		case cp >= 0xDC00 && cp <= 0xDFFF:
			repl = "\\ufffd"
		default:
			i = end - 1
			continue
		}
		if b.Cap() == 0 {
			b.Grow(len(s))
		}
		b.WriteString(s[last:i])
		b.WriteString(repl)
		last = end
		i = end - 1
	}
	if last == 0 {
		return s
	}
	b.WriteString(s[last:])
	return b.String()
}

// jsonHex4 parses the four hex digits of a \u escape starting at s[at].
func jsonHex4(s string, at int) (rune, bool) {
	if at < 0 || at+4 > len(s) {
		return 0, false
	}
	var cp rune
	for _, c := range []byte(s[at : at+4]) {
		cp <<= 4
		switch {
		case c >= '0' && c <= '9':
			cp |= rune(c - '0')
		case c >= 'a' && c <= 'f':
			cp |= rune(c-'a') + 10
		case c >= 'A' && c <= 'F':
			cp |= rune(c-'A') + 10
		default:
			return 0, false
		}
	}
	return cp, true
}

type SortBy string

const (
	SortByTimestamp SortBy = "timestamp"
	SortByLatency   SortBy = "latency"
	SortByTokens    SortBy = "tokens"
	SortByCost      SortBy = "cost"
	// SortByFallbackIndex orders a chain's hops; the request trace uses it.
	SortByFallbackIndex SortBy = "fallback_index"
)

type SortOrder string

const (
	SortAsc  SortOrder = "asc"
	SortDesc SortOrder = "desc"
)

// SearchFilters represents the available filters for log searches
type SearchFilters struct {
	// RealtimeInputItemID is an internal lookup of an item in a saved turn's metadata.
	RealtimeInputItemID     string     `json:"-"`
	Providers               []string   `json:"providers,omitempty"`
	Models                  []string   `json:"models,omitempty"`
	Aliases                 []string   `json:"aliases,omitempty"`
	Status                  []string   `json:"status,omitempty"`
	StopReasons             []string   `json:"stop_reasons,omitempty"`    // For filtering by stop reason (stop, length, content_filter, refusal, tool_calls, etc.)
	ToolCallNames           []string   `json:"tool_call_names,omitempty"` // Requests whose response called ANY of these function names (matched against the tool_call_names column)
	Objects                 []string   `json:"objects,omitempty"`         // For filtering by request type (chat.completion, text.completion, embedding)
	ParentRequestID         string     `json:"parent_request_id,omitempty"`
	FallbackHopsOnly        bool       `json:"-"`                        // With ParentRequestID: only the fallback hops under it (fallback_index > 0), not session units or async cost rows that share the parent.
	RequestID               string     `json:"request_id,omitempty"`     // Exact match on the log primary key, which is the request ID. Time-range filters are skipped for it so a unique ID is never hidden by the selected window.
	RootsOnly               bool       `json:"roots_only,omitempty"`     // Hide rows whose parent_request_id points at another row matching these same filters, so each chain lists as its root request only. Ignored when ParentRequestID is set.
	GroupSessions           bool       `json:"group_sessions,omitempty"` // Collapse every row sharing a session_id into that session's earliest chain-root row. Layered on top of RootsOnly; see SessionGroupingActive for when it applies.
	SelectedKeyIDs          []string   `json:"selected_key_ids,omitempty"`
	VirtualKeyIDs           []string   `json:"virtual_key_ids,omitempty"`
	ModelRouterIDs          []string   `json:"model_router_ids,omitempty"`
	RoutingRuleIDs          []string   `json:"routing_rule_ids,omitempty"`      // Deprecated routing_rule_ids parameter, read as router ids, and a router's meta rules; with ModelRouterIDs, rows with no router whose rule is one of these
	ComplexityTiers         []string   `json:"complexity_tiers,omitempty"`      // For filtering by routing complexity tier (SIMPLE, MEDIUM, COMPLEX)
	ComplexityMechanisms    []string   `json:"complexity_mechanisms,omitempty"` // For filtering by complexity decision mechanism (semantic, decision, llm, session, skipped)
	AgentNames              []string   `json:"agent_names,omitempty"`           // Registered Agents whose context IDs correlate the matching LLM logs
	SessionID               string     `json:"session_id,omitempty"`            // Exact Bifrost session ID used for key stickiness and request correlation
	AgentCorrelationID      string     `json:"agent_correlation_id,omitempty"`  // Exact caller-supplied agent correlation ID
	TeamIDs                 []string   `json:"team_ids,omitempty"`
	CustomerIDs             []string   `json:"customer_ids,omitempty"`
	UserIDs                 []string   `json:"user_ids,omitempty"`
	BusinessUnitIDs         []string   `json:"business_unit_ids,omitempty"`
	EntityIDs               []string   `json:"entity_ids,omitempty"` // "<entity_type>:<id>" records the request must be attributed to, all of them
	ProjectIDs              []string   `json:"project_ids,omitempty"`
	TopicIDs                []string   `json:"topic_ids,omitempty"`           // Warp topics the request was filed under; a topic merged into one of these counts as it (see applyTopicFilter)
	RoutingEngineUsed       []string   `json:"routing_engine_used,omitempty"` // For filtering by routing engine (routing-rule, governance, loadbalancing)
	Apps                    []string   `json:"apps,omitempty"`                // Backend-detected client apps
	UserAgents              []string   `json:"user_agents,omitempty"`         // Raw User-Agent strings; kept for compatibility/debug filtering
	StartTime               *time.Time `json:"start_time,omitempty"`
	EndTime                 *time.Time `json:"end_time,omitempty"`
	MinLatency              *float64   `json:"min_latency,omitempty"`
	MaxLatency              *float64   `json:"max_latency,omitempty"`
	MinTokens               *int       `json:"min_tokens,omitempty"`
	MaxTokens               *int       `json:"max_tokens,omitempty"`
	MinCost                 *float64   `json:"min_cost,omitempty"`
	MaxCost                 *float64   `json:"max_cost,omitempty"`
	MissingCostOnly         bool       `json:"missing_cost_only,omitempty"`
	SafeguardClassifierOnly bool       `json:"safeguard_classifier_only,omitempty"` // Only safeguard classifier calls (rows with a safeguards stage)
	CacheHitTypes           []string   `json:"cache_hit_types,omitempty"`           // For filtering by local-cache hit type ("direct", "semantic")
	// ErrorTypes and ErrorCodes filter on the provider's error classification
	// inside error_details (error.type, error.code) - the same values the
	// error_type and error_code ranking dimensions group by, so a ranking row can
	// be opened as the rows it counted. Like those dimensions they only ever
	// match failed requests.
	ErrorTypes []string `json:"error_types,omitempty"`
	ErrorCodes []string `json:"error_codes,omitempty"`
	// StatusCodes filters on the HTTP status the failure came back with
	// (error_details.status_code). It is the error field every provider
	// populates: error.code is empty for most of them, so "what kind of 400s are
	// these" is usually a question about the status, not the code.
	StatusCodes []int `json:"status_codes,omitempty"`
	// GuardrailOutcomes keeps requests a guardrail acted on: "blocked" matches
	// a guardrail_intervention error or a recorded intervention, "detected" a
	// detect-only match in guardrail_debug. Several values are OR-ed together.
	GuardrailOutcomes []string `json:"guardrail_outcomes,omitempty"`
	// GuardrailActions, GuardrailRuleIDs, GuardrailProfileIDs and GuardrailPhases
	// keep requests with one recorded guardrail match that meets every one of
	// them that is set: what the guardrail did (GuardrailMatchAction*), the rule
	// and profile ids, and the phase. Values within one are OR-ed; no action
	// means any of them.
	GuardrailActions    []string          `json:"guardrail_actions,omitempty"`
	GuardrailRuleIDs    []string          `json:"guardrail_rule_ids,omitempty"`
	GuardrailProfileIDs []string          `json:"guardrail_profile_ids,omitempty"`
	GuardrailPhases     []string          `json:"guardrail_phases,omitempty"`
	ContentSearch       string            `json:"content_search,omitempty"`
	MetadataFilters     MetadataFilterMap `json:"metadata_filters,omitempty"` // metadata key to accepted values: any value per key, every key
	// RankingLimit caps the number of rows returned by the ranking queries
	// (GetModelRankings / GetUserRankings / GetDimensionRankings). nil means
	// "use the store default" (defaultMaxRankingsLimit); a value <= 0 means
	// "return every ranked entity", which is what the dashboard export uses.
	RankingLimit *int `json:"ranking_limit,omitempty"`
	// ModelGroupBy picks how GetModelRankings and GetModelHistogram group rows.
	ModelGroupBy ModelGroupBy `json:"model_group_by,omitempty"`
}

// ModelGroupBy is the grouping for model rankings and the model histogram.
type ModelGroupBy string

const (
	// ModelGroupByModelProvider groups by wire model and provider (the default).
	ModelGroupByModelProvider ModelGroupBy = ""
	// ModelGroupByModel groups by canonical model name, falling back to the wire model, across providers.
	ModelGroupByModel ModelGroupBy = "model"
)

// modelGroupKeyExpr is the SQL grouping key for ModelGroupByModel; it works on logs and mv_logs_hourly.
const modelGroupKeyExpr = "COALESCE(NULLIF(canonical_model_name, ''), model)"

// MaxMetadataFilterValuesPerKey caps the accepted values for one metadata key. Each value is one
// OR term in the search, and SQLite fails a query whose expression tree is deeper than 1000.
const MaxMetadataFilterValuesPerKey = 100

// MetadataFilterMap maps a metadata key to the values a row may hold for it.
type MetadataFilterMap map[string][]string

// UnmarshalJSON reads each key as an array of strings or as one bare string. The bare form is how
// metadata filters were written before a key could hold several values, and cost-recalc jobs queued
// back then still carry it. Empty strings are dropped, and so is a key left with no values.
func (m *MetadataFilterMap) UnmarshalJSON(data []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	if raw == nil {
		*m = nil
		return nil
	}
	out := make(MetadataFilterMap, len(raw))
	for key, value := range raw {
		var values []string
		var single string
		if err := json.Unmarshal(value, &single); err == nil {
			values = []string{single}
		} else if err := json.Unmarshal(value, &values); err != nil {
			return fmt.Errorf("metadata filter %q must be a string or an array of strings", key)
		}
		kept := values[:0]
		for _, v := range values {
			if v != "" {
				kept = append(kept, v)
			}
		}
		if len(kept) > 0 {
			out[key] = kept
		}
	}
	*m = out
	return nil
}

// SessionGroupingActive reports whether this query should collapse each
// session_id to a single row. Session grouping sits on top of chain grouping:
// the row it keeps is the session's earliest *chain root*, so it is meaningless
// without RootsOnly. It is also skipped for the three queries that are already
// scoped to one group or one row — listing a session, listing a chain, or
// looking up an ID — where collapsing would hide the rows the caller asked for.
func (f SearchFilters) SessionGroupingActive() bool {
	return f.GroupSessions && f.RootsOnly &&
		f.SessionID == "" && f.ParentRequestID == "" && f.RequestID == ""
}

// EffectiveRankingLimit resolves the ranking row cap: the store default when
// the caller did not specify one, 0 when the caller explicitly asked for an
// uncapped result.
func (f SearchFilters) EffectiveRankingLimit(defaultLimit int) int {
	if f.RankingLimit == nil {
		return defaultLimit
	}
	if *f.RankingLimit <= 0 {
		return 0
	}
	return *f.RankingLimit
}

// PaginationOptions represents pagination parameters
type PaginationOptions struct {
	Limit          int    `json:"limit"`
	Offset         int    `json:"offset"`
	SortBy         string `json:"sort_by"`     // "timestamp", "latency", "tokens", "cost", "fallback_index"
	Order          string `json:"order"`       // "asc", "desc"
	TotalCount     int64  `json:"total_count"` // Total number of items matching the query
	SelectedOffset *int64 `json:"selected_offset,omitempty"`
	SelectedID     string `json:"-"`
	// SkipCount skips the total count entirely; TotalCount is left at zero. For
	// callers that page through a window and never read the total. Honoured by
	// SearchLogs, SearchLogsForBilling and SearchMCPToolLogs.
	SkipCount bool `json:"-"`
	// AfterTimestamp and AfterID form a keyset cursor for SortBy "timestamp": only
	// rows strictly after (AfterTimestamp, AfterID) in the requested order are
	// returned. Both must be set; AfterID alone is ignored. Honoured by SearchLogs
	// and SearchLogsForBilling only: SearchMCPToolLogs ignores the cursor and
	// pages by Offset, ordered by timestamp alone as before.
	AfterTimestamp *time.Time `json:"-"`
	AfterID        string     `json:"-"`
	// OmitBillingPayloads makes SearchLogsForBilling return NULL for the modality
	// payload columns, so a large page carries only scalar pricing inputs. Rows
	// whose object type needs a payload (BillingPayloadRequired) must be re-read
	// individually before pricing.
	OmitBillingPayloads bool `json:"-"`
}

// SearchResult represents the result of a log search
type SearchResult struct {
	Logs       []Log             `json:"logs"`
	Pagination PaginationOptions `json:"pagination"`
	Stats      SearchStats       `json:"stats"`
	HasLogs    bool              `json:"has_logs"`
}

type SessionDetailResult struct {
	SessionID     string            `json:"session_id"`
	Logs          []Log             `json:"logs"`
	Pagination    PaginationOptions `json:"pagination"`
	Count         int64             `json:"count"`
	ReturnedCount int               `json:"returned_count"`
	HasMore       bool              `json:"has_more"`
}

type SessionSummaryResult struct {
	SessionID   string  `json:"session_id"`
	Count       int64   `json:"count"`
	TotalCost   float64 `json:"total_cost"`
	TotalTokens int64   `json:"total_tokens"`
	StartedAt   string  `json:"started_at,omitempty"`
	LatestAt    string  `json:"latest_at,omitempty"`
	DurationMs  int64   `json:"duration_ms"`
}

type SearchStats struct {
	TotalRequests             int64   `json:"total_requests"`
	SuccessRate               float64 `json:"success_rate"`                            // Percentage of individual attempts that succeeded
	UserFacingSuccessRate     float64 `json:"user_facing_success_rate"`                // Percentage of user requests that ultimately succeeded (fallback chains counted as one request)
	UserFacingTotalRequests   int64   `json:"user_facing_total_requests"`              // Count of root requests (fallback_index = 0) used as denominator for UserFacingSuccessRate
	AverageLatency            float64 `json:"average_latency"`                         // Average latency in milliseconds
	TotalTokens               int64   `json:"total_tokens"`                            // Total tokens used
	PromptTokens              int64   `json:"prompt_tokens"`                           // Input tokens used
	CompletionTokens          int64   `json:"completion_tokens"`                       // Output tokens used
	TotalCost                 float64 `json:"total_cost"`                              // Total cost in dollars
	CacheHitRateTotalRequests *int64  `json:"cache_hit_rate_total_requests,omitempty"` // Completed requests used as local-cache hit-rate denominator
	DirectCacheHits           *int64  `json:"direct_cache_hits,omitempty"`             // Number of direct (exact) semantic cache hits
	SemanticCacheHits         *int64  `json:"semantic_cache_hits,omitempty"`           // Number of semantic (fuzzy) cache hits
}

// UserAgentMapping stores a custom rule for mapping User-Agent values to app labels.
type UserAgentMapping struct {
	ID        string    `gorm:"primaryKey;type:varchar(36)" json:"id"`
	Pattern   string    `gorm:"type:varchar(512);not null" json:"pattern"`
	MatchType string    `gorm:"type:varchar(32);not null;index" json:"match_type"`
	App       string    `gorm:"type:varchar(128);not null;index" json:"app"`
	Logo      []byte    `gorm:"type:bytea" json:"logo,omitempty"`
	LogoMime  *string   `gorm:"type:varchar(128)" json:"logo_mime,omitempty"`
	IsActive  bool      `gorm:"index" json:"is_active"`
	CreatedAt time.Time `gorm:"index;not null" json:"created_at"`
	UpdatedAt time.Time `gorm:"not null" json:"updated_at"`
}

// BeforeCreate enforces a non-empty primary key before insert, guarding against
// callers that bypass the plugin layer's UUID assignment.
func (u *UserAgentMapping) BeforeCreate(tx *gorm.DB) error {
	if strings.TrimSpace(u.ID) == "" {
		return errors.New("id is required")
	}
	return nil
}

// OverheadBucket is one slice of the Bifrost overhead, attributed to a span (or
// group of spans) by self-time: the span's own wall duration minus the wall
// duration of its direct children. Self-times across the whole span tree are
// non-overlapping and sum to the root duration, so summing the overhead-side
// buckets gives an independent measure of overhead that does not rely on the
// upstream socket accumulator. DurationUs is microseconds (overhead runs small).
type OverheadBucket struct {
	Name string `json:"name"` // e.g. "key.selection", "plugin.governance", "mcp", "core"
	// Not serialized: derivable from Name (plugin spans carry the "plugin." prefix), and
	// 27% of the persisted column. In-memory only, for MetricComponent.
	Kind       string  `json:"-"`
	DurationUs float64 `json:"duration_us"`
}

// LogSafeguards records safeguard review for a log row: whether safeguards went to the
// provider and its response carried safeguard_results, and the review's verdicts.
type LogSafeguards struct {
	Requested bool              `json:"requested,omitempty"` // Tool calls in this response were sent for review
	Stage     int               `json:"stage,omitempty"`     // 1 classifier, 2 reviewer; set on classifier rows only
	Outcome   string            `json:"outcome,omitempty"`   // flagged, not_flagged or unavailable
	ToolUses  map[string]string `json:"tool_uses,omitempty"` // Tool use ID -> outcome
	// Scores maps a tool use ID to the severities each review stage that ran gave it.
	Scores map[string]schemas.SafeguardScores `json:"scores,omitempty"`

	Sent            bool `json:"safeguards_sent,omitempty"`            // The body sent to the provider carried safeguards
	ResultsReceived bool `json:"safeguard_results_received,omitempty"` // The provider's response carried safeguard_results

	Await func(func(schemas.SafeguardReport)) `json:"-"` // Transient: the writer holds the row until gateway verdicts land
}

// Log represents a complete log entry for a request/response cycle
// This is the GORM model with appropriate tags
type Log struct {
	ID                      string    `gorm:"primaryKey;type:varchar(255)" json:"id"`
	IncNumber               *int64    `gorm:"column:inc_number;default:(-);<-:create" json:"inc_number,omitempty"`
	ParentRequestID         *string   `gorm:"type:varchar(255);index" json:"parent_request_id"`
	Timestamp               time.Time `gorm:"index;index:idx_logs_ts_provider_status,priority:1;index:idx_logs_session_id_timestamp,priority:2;index:idx_logs_vk_ts,priority:2;index:idx_logs_user_ts,priority:2;index:idx_logs_team_ts,priority:2;not null;index:idx_logs_selected_key_ts,priority:2;index:idx_logs_routing_rule_ts,priority:2;index:idx_logs_model_router_ts,priority:2;index:idx_logs_customer_ts,priority:2;index:idx_logs_business_unit_ts,priority:2;index:idx_logs_project_ts,priority:2" json:"timestamp"`
	Object                  string    `gorm:"type:varchar(255);index;not null;column:object_type" json:"object"` // text.completion, chat.completion, or embedding
	IsPassthrough           bool      `gorm:"not null;default:false" json:"is_passthrough,omitempty"`            // Row came from a passthrough route; Object is its inferred type, or passthrough when none is known
	Provider                string    `gorm:"type:varchar(255);index;index:idx_logs_ts_provider_status,priority:2;not null" json:"provider"`
	Model                   string    `gorm:"type:varchar(255);index;not null" json:"model"`
	Alias                   *string   `gorm:"type:varchar(255);index" json:"alias,omitempty"`          // Set when model was resolved via alias mapping; the original name the caller used
	CanonicalModelName      *string   `gorm:"type:varchar(255)" json:"canonical_model_name,omitempty"` // Canonical model name configured on the resolved alias, when set
	AliasModelFamily        *string   `gorm:"type:varchar(255)" json:"alias_model_family,omitempty"`   // Model family configured on the resolved alias, when set
	ServerSideFallbackModel *string   `gorm:"type:varchar(255)" json:"server_side_fallback_model,omitempty"`
	ServedModel             *string   `gorm:"type:varchar(255)" json:"served_model,omitempty"` // Model the provider named on the response body when it differs from Model
	NumberOfRetries         int       `gorm:"default:0" json:"number_of_retries"`
	FallbackIndex           int       `gorm:"default:0" json:"fallback_index"`
	SelectedKeyID           string    `gorm:"type:varchar(255);index:idx_logs_selected_key_ts,priority:1" json:"selected_key_id"` // (selected_key_id, timestamp) composite; replaces idx_logs_selected_key_id
	SelectedKeyName         string    `gorm:"type:varchar(255)" json:"selected_key_name"`
	AttemptTrail            string    `gorm:"type:text" json:"-"`                                                      // JSON serialized []schemas.KeyAttemptRecord
	VirtualKeyID            *string   `gorm:"type:varchar(255);index:idx_logs_vk_ts,priority:1" json:"virtual_key_id"` // (virtual_key_id, timestamp) composite serves owner-filtered lists newest-first and every equality lookup on virtual_key_id
	VirtualKeyName          *string   `gorm:"type:varchar(255)" json:"virtual_key_name"`
	RoutingEnginesUsedStr   *string   `gorm:"type:varchar(255);column:routing_engines_used" json:"-"`                                                                         // Comma-separated routing engines
	ToolCallNamesStr        *string   `gorm:"type:text;column:tool_call_names" json:"-"`                                                                                      // Comma-separated distinct function names the response called. Not a payload field, so it stays on the row in hybrid mode and is filterable. Names are recorded regardless of content logging; arguments live in tool_calls and follow content policy.
	RoutingRuleID           *string   `gorm:"type:varchar(255);index:idx_logs_routing_rule_ts,priority:1;<-:create" json:"-"`                                                 // Deprecated: set on rows written before model routers replaced routing rules, never on a new one; insert only, so a store that updates by inserting the row again keeps it and no update changes it. A row is read as stored; where logs are shown, a row with a rule and no router is shown under its router
	RoutingRuleName         *string   `gorm:"type:varchar(255);<-:create" json:"-"`                                                                                           // Deprecated with RoutingRuleID
	ModelRouterID           *string   `gorm:"type:varchar(255);index:idx_logs_model_router_ts,priority:1,where:model_router_id IS NOT NULL" json:"model_router_id,omitempty"` // (model_router_id, timestamp) composite over the rows a router took; replaces idx_logs_model_router_id
	ModelRouterName         *string   `gorm:"type:varchar(255)" json:"model_router_name,omitempty"`
	ComplexityTier          *string   `gorm:"type:varchar(50);index:idx_logs_complexity_tier,where:complexity_tier IS NOT NULL" json:"complexity_tier,omitempty"`                                                               // Complexity tier used for routing ("SIMPLE", "MEDIUM", "COMPLEX"); NULL when no routing rule or model router demanded complexity. Partial index, matching its performanceIndexes entry
	ComplexityMechanism     *string   `gorm:"type:varchar(50);index:idx_logs_complexity_mechanism,where:complexity_mechanism IS NOT NULL" json:"complexity_mechanism,omitempty"`                                                // How the complexity tier was classified ("semantic", "decision", "llm", "session", "skipped"). NULL means no routing rule or model router asked for a tier, so classification never ran. Partial index, matching its performanceIndexes entry
	ComplexityScore         *float64  `gorm:"column:complexity_score" json:"complexity_score,omitempty"`                                                                                                                        // Raw complexity score behind the tier; unindexed (detail-view only)
	SessionID               *string   `gorm:"type:varchar(255);index:idx_logs_session_id,where:session_id IS NOT NULL;index:idx_logs_session_id_timestamp,priority:1,where:session_id IS NOT NULL" json:"session_id,omitempty"` // Raw opaque session identity resolved at ingress for key stickiness and log correlation
	AgentCorrelationID      *string   `gorm:"type:varchar(255);index:idx_logs_agent_correlation_id,where:agent_correlation_id IS NOT NULL" json:"agent_correlation_id,omitempty"`                                               // Caller-supplied correlation identity from x-bf-agent-correlation-id
	SelectedPromptName      *string   `gorm:"type:varchar(255)" json:"selected_prompt_name"`
	SelectedPromptVersion   *string   `gorm:"type:varchar(64)" json:"selected_prompt_version"`
	SelectedPromptID        *string   `gorm:"type:varchar(36)" json:"selected_prompt_id"`
	UserID                  *string   `gorm:"type:varchar(255);index:idx_logs_user_ts,priority:1" json:"user_id"` // (user_id, timestamp) composite; replaces the single-column idx_logs_user_id
	UserName                *string   `gorm:"type:varchar(255)" json:"user_name"`
	UserEmail               *string   `gorm:"type:varchar(255)" json:"user_email,omitempty"`
	TeamID                  *string   `gorm:"type:varchar(255);index:idx_logs_team_ts,priority:1" json:"team_id"` // (team_id, timestamp) composite; replaces the single-column idx_logs_team_id
	TeamName                *string   `gorm:"type:varchar(255)" json:"team_name"`
	CustomerID              *string   `gorm:"type:varchar(255);index:idx_logs_customer_ts,priority:1" json:"customer_id"` // (customer_id, timestamp) composite; replaces idx_logs_customer_id
	CustomerName            *string   `gorm:"type:varchar(255)" json:"customer_name"`
	BusinessUnitID          *string   `gorm:"type:varchar(255);index:idx_logs_business_unit_ts,priority:1" json:"business_unit_id"` // (business_unit_id, timestamp) composite; replaces idx_logs_business_unit_id
	BusinessUnitName        *string   `gorm:"type:varchar(255)" json:"business_unit_name"`
	ProjectID               *string   `gorm:"type:varchar(255);index:idx_logs_project_ts,priority:1" json:"project_id"` // (project_id, timestamp) composite; replaces idx_logs_project_id
	ProjectName             *string   `gorm:"type:varchar(255)" json:"project_name"`
	TeamIDs                 *string   `gorm:"type:text" json:"-"`
	TeamNames               *string   `gorm:"type:text" json:"-"`
	CustomerIDs             *string   `gorm:"type:text" json:"-"`
	CustomerNames           *string   `gorm:"type:text" json:"-"`
	BusinessUnitIDs         *string   `gorm:"type:text" json:"-"`
	BusinessUnitNames       *string   `gorm:"type:text" json:"-"`
	EntityIDs               *string   `gorm:"type:text" json:"-"`                                                      // JSON []string of "<entity_type>:<id>", every record the request is attributed to
	UserAgent               *string   `gorm:"type:varchar(512);index:idx_logs_user_agent" json:"user_agent,omitempty"` // Raw HTTP User-Agent of the calling client
	App                     *string   `gorm:"type:varchar(128);index:idx_logs_app" json:"app,omitempty"`               // Backend-detected client app derived from user_agent
	ClientIP                *string   `gorm:"type:varchar(45)" json:"client_ip,omitempty"`                             // Caller IP: leftmost X-Forwarded-For, else X-Real-IP, else the TCP peer
	InputHistory            string    `gorm:"type:text" json:"-"`                                                      // JSON serialized []schemas.ChatMessage
	ResponsesInputHistory   string    `gorm:"type:text" json:"-"`                                                      // JSON serialized []schemas.ResponsesMessage
	OutputMessage           string    `gorm:"type:text" json:"-"`                                                      // JSON serialized *schemas.ChatMessage
	ResponsesOutput         string    `gorm:"type:text" json:"-"`                                                      // JSON serialized *schemas.ResponsesMessage
	EmbeddingInput          string    `gorm:"type:text" json:"-"`                                                      // JSON serialized []schemas.EmbeddingInputItem
	EmbeddingOutput         string    `gorm:"type:text" json:"-"`                                                      // JSON serialized [][]float32
	RerankOutput            string    `gorm:"type:text" json:"-"`                                                      // JSON serialized []schemas.RerankResult
	OCROutput               string    `gorm:"type:text" json:"-"`                                                      // JSON serialized *schemas.BifrostOCRResponse
	Params                  string    `gorm:"type:text" json:"-"`                                                      // JSON serialized *schemas.ModelParameters
	Tools                   string    `gorm:"type:text" json:"-"`                                                      // JSON serialized []schemas.Tool
	ToolCalls               string    `gorm:"type:text" json:"-"`                                                      // JSON serialized []schemas.ToolCall (For backward compatibility, tool calls are now in the content)
	SpeechInput             string    `gorm:"type:text" json:"-"`                                                      // JSON serialized *schemas.SpeechInput
	TranscriptionInput      string    `gorm:"type:text" json:"-"`                                                      // JSON serialized *schemas.TranscriptionInput
	OCRInput                string    `gorm:"type:text" json:"-"`                                                      // JSON serialized *schemas.OCRDocument
	ImageGenerationInput    string    `gorm:"type:text" json:"-"`                                                      // JSON serialized *schemas.ImageGenerationInput
	ImageEditInput          string    `gorm:"type:text" json:"-"`                                                      // JSON serialized *schemas.ImageEditInput
	ImageVariationInput     string    `gorm:"type:text" json:"-"`                                                      // JSON serialized *schemas.ImageVariationInput
	VideoGenerationInput    string    `gorm:"type:text" json:"-"`                                                      // JSON serialized *schemas.VideoGenerationInput
	VideoEditInput          string    `gorm:"type:text" json:"-"`                                                      // JSON serialized *schemas.VideoEditInput
	SpeechOutput            string    `gorm:"type:text" json:"-"`                                                      // JSON serialized *schemas.BifrostSpeech
	TranscriptionOutput     string    `gorm:"type:text" json:"-"`                                                      // JSON serialized *schemas.BifrostTranscribe
	ImageGenerationOutput   string    `gorm:"type:text" json:"-"`                                                      // JSON serialized *schemas.BifrostImageGenerationResponse
	ListModelsOutput        string    `gorm:"type:text" json:"-"`                                                      // JSON serialized []schemas.Model
	VideoGenerationOutput   string    `gorm:"type:text" json:"-"`                                                      // JSON serialized *schemas.BifrostVideoGenerationResponse
	VideoRetrieveOutput     string    `gorm:"type:text" json:"-"`                                                      // JSON serialized *schemas.BifrostVideoRetrieveResponse
	VideoDownloadOutput     string    `gorm:"type:text" json:"-"`                                                      // JSON serialized *schemas.BifrostVideoDownloadResponse
	VideoListOutput         string    `gorm:"type:text" json:"-"`                                                      // JSON serialized *schemas.BifrostVideoListResponse
	VideoDeleteOutput       string    `gorm:"type:text" json:"-"`                                                      // JSON serialized *schemas.BifrostVideoDeleteResponse
	LiveSession             string    `gorm:"type:text" json:"-"`                                                      // JSON serialized *schemas.LiveSessionLog
	// Debug spelling is retained for the persisted cache and guardrail columns.
	CacheDebug        string   `gorm:"type:text" json:"-"` // JSON serialized *schemas.BifrostCacheMetadata
	GuardrailDebug    string   `gorm:"type:text" json:"-"` // JSON serialized *schemas.BifrostGuardrailMetadata
	RoutingMetadata   string   `gorm:"type:text" json:"-"` // JSON serialized *schemas.BifrostRoutingMetadata
	Latency           *float64 `gorm:"index:idx_logs_latency" json:"latency,omitempty"`
	UpstreamLatency   *float64 `gorm:"index:idx_logs_upstream_latency" json:"upstream_latency,omitempty"` // Provider socket time for this row's call (with its retries), ms; nil = unmeasured
	OverheadLatency   *float64 `gorm:"index:idx_logs_overhead_latency" json:"overhead_latency,omitempty"` // Bifrost overhead (total minus upstream), ms; nil = unmeasured
	OverheadBreakdown string   `gorm:"type:text" json:"-"`                                                // JSON serialized []OverheadBucket: per-span self-time decomposition of overhead
	TokenUsage        string   `gorm:"type:text" json:"-"`                                                // JSON serialized *schemas.LLMUsage
	// Denormalized cost split for per-category quota aggregation. input + output +
	// additional reconcile to the cost column. Additional holds internal sidecar
	// costs with no input/output token category (guardrail, MCP).
	InputCost      float64  `gorm:"default:0" json:"-"`
	OutputCost     float64  `gorm:"default:0" json:"-"`
	AdditionalCost float64  `gorm:"default:0" json:"-"`
	Cost           *float64 `gorm:"index" json:"cost,omitempty"` // Cost in dollars (total cost of the request - includes cache lookup cost)
	// Virtual: one cost breakdown the UI reads across every row type. Assembled in
	// DeserializeFields from token_usage.cost when present (full detail), else from
	// the denormalized columns. Never stored.
	CostBreakdown           *schemas.BifrostCost `gorm:"-" json:"cost_breakdown,omitempty"`
	Status                  string               `gorm:"type:varchar(50);index;index:idx_logs_ts_provider_status,priority:3;not null" json:"status"` // "processing", "success", or "error"
	StopReason              *string              `gorm:"type:varchar(50);index:idx_logs_stop_reason" json:"stop_reason,omitempty"`                   // Why the model stopped: "stop", "length", "content_filter", "tool_calls", etc.
	ErrorDetails            string               `gorm:"type:text" json:"-"`                                                                         // JSON serialized *schemas.BifrostError
	Stream                  bool                 `gorm:"default:false" json:"stream"`                                                                // true if this was a streaming response
	ContentSummary          string               `gorm:"type:text" json:"content_summary,omitempty"`                                                 // Last user message preview; UI log-list display fallback when payload fields are offloaded to object storage
	RawRequest              string               `gorm:"type:text" json:"raw_request"`                                                               // Populated when `send-back-raw-request` is on
	RawResponse             string               `gorm:"type:text" json:"raw_response"`                                                              // Populated when `send-back-raw-response` is on
	PassthroughRequestBody  string               `gorm:"type:text" json:"passthrough_request_body,omitempty"`                                        // Raw body for passthrough requests (UTF-8)
	PassthroughResponseBody string               `gorm:"type:text" json:"passthrough_response_body,omitempty"`                                       // Raw body for passthrough responses (UTF-8)
	RoutingEngineLogs       string               `gorm:"type:text" json:"routing_engine_logs,omitempty"`                                             // Formatted routing engine decision logs
	PluginLogs              string               `gorm:"type:text" json:"plugin_logs,omitempty"`                                                     // JSON serialized plugin log entries grouped by plugin name
	Metadata                *string              `gorm:"type:text" json:"-"`                                                                         // JSON serialized map[string]interface{}
	Safeguards              *string              `gorm:"type:text" json:"-"`                                                                         // JSON serialized LogSafeguards
	IsLargePayloadRequest   bool                 `gorm:"default:false" json:"is_large_payload_request"`
	IsLargePayloadResponse  bool                 `gorm:"default:false" json:"is_large_payload_response"`
	HasObject               bool                 `gorm:"default:false" json:"-"`              // True when payload is stored in object storage
	ObjectStoreID           *string              `gorm:"type:varchar(64)" json:"-"`           // Which configured object store holds the payload; nil means the local one
	ContentHidden           bool                 `gorm:"default:false" json:"content_hidden"` // True when content logging was disabled for the request, so the payload must never be served back through the API/UI (whether it was retained in object storage or dropped entirely)

	// Aggregates over this log's child rows (rows whose parent_request_id equals
	// this log's ID, i.e. fallback attempts). Populated only on roots_only list
	// queries so the UI can render an expandable chain row; never stored.
	ChildCount     int64   `gorm:"-" json:"child_count,omitempty"`
	ChildrenCost   float64 `gorm:"-" json:"children_cost,omitempty"`
	ChildrenTokens int64   `gorm:"-" json:"children_tokens,omitempty"`

	// Aggregates over every row sharing this row's session_id, under the same
	// filters that produced the page. Populated only on the session root of a
	// collapsed session; never stored. The count excludes this row (it is the
	// "N more" badge on the expander) while the totals include it, so the cells
	// can render them as-is without re-adding the root's own numbers.
	SessionChildCount  int64   `gorm:"-" json:"session_child_count,omitempty"`
	SessionTotalCost   float64 `gorm:"-" json:"session_total_cost,omitempty"`
	SessionTotalTokens int64   `gorm:"-" json:"session_total_tokens,omitempty"`

	DeferredGuardrail       *schemas.DeferredGuardrailResult `gorm:"-" json:"-"` // Transient: pending output-monitor guardrail result; the writer holds the row until it completes
	UsageClaim              *usageticket.Claim               `gorm:"-" json:"-"` // Transient: set while the row is parked; the logging plugin releases the usage sync's hold on the request when the row reaches the writer queue or is dropped unwritten
	RealtimeInputCorrection *RealtimeInputCorrection         `gorm:"-" json:"-"` // Transient: merge one late transcript into the latest offloaded payload
	ContentDropped          bool                             `gorm:"-" json:"-"` // Transient: with ContentHidden, content logging is off and not retained, so the hybrid store uploads nothing for this entry (content_hidden alone means retained in object storage)

	RedactionData            *schemas.RedactionData        `gorm:"-" json:"-"`                           // Transient guardrail redaction data consumed by enterprise logstore wrappers
	RawResponseFormat        schemas.RawResponseFormat     `gorm:"-" json:"-"`                           // Transient: declared format of a streamed RawResponse's frames, so redaction can match text split across them
	PassthroughParseFormat   schemas.ModelProvider         `gorm:"-" json:"-"`                           // Transient: base provider whose wire format the log writer parses passthrough bodies with; empty skips parsing
	PassthroughStreamFormat  schemas.RawResponseFormat     `gorm:"-" json:"-"`                           // Transient: declared format of a streamed passthrough response body's events, so redaction can match text split across them
	PassthroughParseMaxBytes int64                         `gorm:"-" json:"-"`                           // Transient: large-payload request threshold applied to media parsed from passthrough bodies; 0 keeps everything
	RedactionMapping         string                        `gorm:"type:text" json:"-"`                   // Reversible redaction mapping (encrypted when an encryption key is set), written by enterprise logstore wrappers; deleted with the row
	RevealRedactionMapping   *schemas.RedactionMapsByPhase `gorm:"-" json:"redaction_mapping,omitempty"` // Virtual field populated only on permitted log-detail reads
	ContentWithheld          bool                          `gorm:"-" json:"content_withheld,omitempty"`  // Virtual: set when the caller may not view log content, so content fields were stripped from this response

	// Cluster governance fields - attached by the logging plugin when running in a cluster
	// so that leaders can recover disconnected node usage from the logs table.
	ClusterNodeID *string `gorm:"type:varchar(255)" json:"cluster_node_id,omitempty"`
	BudgetIDs     *string `gorm:"type:text" json:"-"` // JSON serialized []string of budget IDs applicable to this request
	RateLimitIDs  *string `gorm:"type:text" json:"-"` // JSON serialized []string of rate limit IDs applicable to this request

	// Denormalized token fields for easier querying. cached_read_tokens earns its
	// place because the matviews and token histograms SUM it (see matviews.go and
	// GetTokenHistogram). There is deliberately no cache-write counterpart: nothing
	// aggregates cache writes, and pricing reads the cache breakdown out of
	// token_usage rather than from a column, so it would have had no consumer.
	PromptTokens     int `gorm:"default:0" json:"-"`
	CompletionTokens int `gorm:"default:0" json:"-"`
	TotalTokens      int `gorm:"index:idx_logs_total_tokens;default:0" json:"-"`
	CachedReadTokens int `gorm:"default:0" json:"-"`

	// Served billing tier, denormalized so cost recomputation can reprice a row
	// at the rates it was actually served at. These are deliberately NOT payload
	// fields (see payload.go): they must survive hybrid object-storage offload
	// and content-hidden rows, both of which blank the token_usage column.
	//
	// token_usage cannot carry them — BifrostLLMUsage tags Speed and InferenceGeo
	// `json:"-"`, so they never appear in any serialized usage payload. Without
	// these columns tierFromResponse sees nothing and reprices flex traffic at
	// standard rates.
	// Batch detail for batch_create / batch_retrieve rows and for the aggregate
	// cost row. Like the served-tier fields below, this is deliberately NOT a
	// payload field (see payload.go): request counts and per-model pricing are
	// operational records rather than request content, so they must survive
	// object-storage offload and content-hidden rows.
	BatchDebug string `gorm:"type:text" json:"-"` // JSON serialized *schemas.BifrostBatchDebug
	// VideoDebug carries the video job id and lifecycle status, and on the aggregate
	// cost row the pricing detail that distinguishes it from the submission it
	// settles. Operational, like BatchDebug — it must survive object-storage offload
	// and content-hidden rows.
	VideoDebug string `gorm:"type:text" json:"-"` // JSON serialized *schemas.BifrostVideoDebug

	ServiceTier  *string `gorm:"type:varchar(32)" json:"service_tier,omitempty"`  // OpenAI served tier, e.g. "priority", "fast", "flex", "ultrafast", or "default"
	Speed        *string `gorm:"type:varchar(32)" json:"speed,omitempty"`         // Anthropic served speed: "fast" / "standard"
	InferenceGeo *string `gorm:"type:varchar(32)" json:"inference_geo,omitempty"` // Anthropic data residency, e.g. "us"

	CreatedAt time.Time `gorm:"index;not null" json:"created_at"`

	// Virtual fields for JSON output - these will be populated when needed
	RoutingEnginesUsed          []string                                `gorm:"-" json:"routing_engines_used,omitempty"` // Virtual field deserialized from JSON
	ToolCallNames               []string                                `gorm:"-" json:"tool_call_names,omitempty"`      // Virtual field split from ToolCallNamesStr
	InputHistoryParsed          []schemas.ChatMessage                   `gorm:"-" json:"input_history,omitempty"`
	ResponsesInputHistoryParsed []schemas.ResponsesMessage              `gorm:"-" json:"responses_input_history,omitempty"`
	OutputMessageParsed         *schemas.ChatMessage                    `gorm:"-" json:"output_message,omitempty"`
	ResponsesOutputParsed       []schemas.ResponsesMessage              `gorm:"-" json:"responses_output,omitempty"`
	EmbeddingInputParsed        []schemas.EmbeddingInputItem            `gorm:"-" json:"embedding_input,omitempty"`
	EmbeddingOutputParsed       []schemas.EmbeddingData                 `gorm:"-" json:"embedding_output,omitempty"`
	RerankOutputParsed          []schemas.RerankResult                  `gorm:"-" json:"rerank_output,omitempty"`
	OCROutputParsed             *schemas.BifrostOCRResponse             `gorm:"-" json:"ocr_output,omitempty"`
	ParamsParsed                interface{}                             `gorm:"-" json:"params,omitempty"`
	ToolsParsed                 []schemas.ChatTool                      `gorm:"-" json:"tools,omitempty"`
	ToolCallsParsed             []schemas.ChatAssistantMessageToolCall  `gorm:"-" json:"tool_calls,omitempty"` // For backward compatibility, tool calls are now in the content
	TokenUsageParsed            *schemas.BifrostLLMUsage                `gorm:"-" json:"token_usage,omitempty"`
	ErrorDetailsParsed          *schemas.BifrostError                   `gorm:"-" json:"error_details,omitempty"`
	SpeechInputParsed           *schemas.SpeechInput                    `gorm:"-" json:"speech_input,omitempty"`
	TranscriptionInputParsed    *schemas.TranscriptionInput             `gorm:"-" json:"transcription_input,omitempty"`
	OCRInputParsed              *schemas.OCRDocument                    `gorm:"-" json:"ocr_input,omitempty"`
	ImageGenerationInputParsed  *schemas.ImageGenerationInput           `gorm:"-" json:"image_generation_input,omitempty"`
	ImageEditInputParsed        *schemas.ImageEditInput                 `gorm:"-" json:"image_edit_input,omitempty"`
	ImageVariationInputParsed   *schemas.ImageVariationInput            `gorm:"-" json:"image_variation_input,omitempty"`
	SpeechOutputParsed          *schemas.BifrostSpeechResponse          `gorm:"-" json:"speech_output,omitempty"`
	TranscriptionOutputParsed   *schemas.BifrostTranscriptionResponse   `gorm:"-" json:"transcription_output,omitempty"`
	ImageGenerationOutputParsed *schemas.BifrostImageGenerationResponse `gorm:"-" json:"image_generation_output,omitempty"`
	// Debug spelling is retained for the established cache and guardrail Go/JSON contracts.
	CacheDebugParsed            *schemas.BifrostCacheMetadata           `gorm:"-" json:"cache_debug,omitempty"`
	BatchDebugParsed            *schemas.BifrostBatchDebug              `gorm:"-" json:"batch_debug,omitempty"`
	VideoDebugParsed            *schemas.BifrostVideoDebug              `gorm:"-" json:"video_debug,omitempty"`
	GuardrailDebugParsed        *schemas.BifrostGuardrailMetadata       `gorm:"-" json:"guardrail_debug,omitempty"`
	RoutingMetadataParsed       *schemas.BifrostRoutingMetadata         `gorm:"-" json:"routing_metadata,omitempty"`
	ListModelsOutputParsed      []schemas.Model                         `gorm:"-" json:"list_models_output,omitempty"`
	MetadataParsed              map[string]interface{}                  `gorm:"-" json:"metadata,omitempty"`
	GovernanceSkipRequests      bool                                    `gorm:"-" json:"-"` // usage sync marker, stored in metadata but never shown (see metadataWithMarkers)
	GovernanceSkipTokens        bool                                    `gorm:"-" json:"-"` // usage sync marker, stored in metadata but never shown (see metadataWithMarkers)
	SafeguardsParsed            *LogSafeguards                          `gorm:"-" json:"safeguards,omitempty"`
	VideoGenerationInputParsed  *schemas.VideoGenerationInput           `gorm:"-" json:"video_generation_input,omitempty"`
	VideoEditInputParsed        *schemas.VideoEditInput                 `gorm:"-" json:"video_edit_input,omitempty"`
	VideoGenerationOutputParsed *schemas.BifrostVideoGenerationResponse `gorm:"-" json:"video_generation_output,omitempty"`
	VideoRetrieveOutputParsed   *schemas.BifrostVideoGenerationResponse `gorm:"-" json:"video_retrieve_output,omitempty"`
	VideoDownloadOutputParsed   *schemas.BifrostVideoDownloadResponse   `gorm:"-" json:"video_download_output,omitempty"`
	VideoListOutputParsed       *schemas.BifrostVideoListResponse       `gorm:"-" json:"video_list_output,omitempty"`
	VideoDeleteOutputParsed     *schemas.BifrostVideoDeleteResponse     `gorm:"-" json:"video_delete_output,omitempty"`
	LiveSessionParsed           *schemas.LiveSessionLog                 `gorm:"-" json:"live_session,omitempty"`
	AttemptTrailParsed          []schemas.KeyAttemptRecord              `gorm:"-" json:"attempt_trail,omitempty"`
	OverheadBreakdownParsed     []OverheadBucket                        `gorm:"-" json:"overhead_breakdown,omitempty"`
	BudgetIDsParsed             []string                                `gorm:"-" json:"budget_ids,omitempty"`
	RateLimitIDsParsed          []string                                `gorm:"-" json:"rate_limit_ids,omitempty"`
	TeamIDsParsed               []string                                `gorm:"-" json:"team_ids,omitempty"`
	TeamNamesParsed             []string                                `gorm:"-" json:"team_names,omitempty"`
	CustomerIDsParsed           []string                                `gorm:"-" json:"customer_ids,omitempty"`
	CustomerNamesParsed         []string                                `gorm:"-" json:"customer_names,omitempty"`
	BusinessUnitIDsParsed       []string                                `gorm:"-" json:"business_unit_ids,omitempty"`
	BusinessUnitNamesParsed     []string                                `gorm:"-" json:"business_unit_names,omitempty"`
	EntityIDsParsed             []string                                `gorm:"-" json:"entity_ids,omitempty"`

	// Populated in handlers after find using the virtual key id and key id
	VirtualKey  *tables.TableVirtualKey `gorm:"-" json:"virtual_key,omitempty"`  // redacted
	SelectedKey *schemas.Key            `gorm:"-" json:"selected_key,omitempty"` // redacted

	// usageRebuiltFromColumns records that TokenUsageParsed came from the lossy
	// denormalized-column rebuild in DeserializeFields rather than from a real
	// token_usage payload. Unexported so it is invisible to GORM and to JSON: it
	// is provenance for the current read, not row state. Read via IsUsageDegraded.
	usageRebuiltFromColumns bool

	// billingPayloadsHydrated records that this row's offloaded payload has already
	// been fetched for billing. Needed because "absent" and "was never written" look
	// identical in a column: a row with no cache_debug still has an empty cache_debug
	// after a successful fetch, and without this flag the gate would fetch it again
	// every time. Same provenance-not-state reasoning as above.
	billingPayloadsHydrated bool
}

// IsUsageDegraded reports whether TokenUsageParsed is the lossy stub rebuilt
// from denormalized columns instead of the real token_usage payload.
//
// It exists for billing. The stub carries only prompt/completion/total plus the
// cached read/write totals, and PromptTokens is inclusive of the cache buckets —
// so pricing a stub charges every cached token at the full input rate and can
// inflate a cache-heavy request several fold. Callers that compute money must
// skip these rows rather than price them; callers that render tokens (the log
// list, the UI) are free to use the stub, which is what it was built for.
func (l *Log) IsUsageDegraded() bool {
	return l != nil && l.usageRebuiltFromColumns
}

// NewLogEntryFromMap creates a new Log from a map[string]interface{}
func NewLogEntryFromMap(entry map[string]interface{}) *Log {
	var log Log
	data, err := sonic.Marshal(entry)
	if err != nil {
		return nil
	}
	err = sonic.Unmarshal(data, &log)
	if err != nil {
		return nil
	}
	return &log
}

// TableName sets the table name for GORM
func (Log) TableName() string {
	return "logs"
}

// BeforeCreate GORM hook to set created_at and serialize JSON fields
func (l *Log) BeforeCreate(tx *gorm.DB) error {
	// The database assigns inc_number. A number left on the entry by an insert that rolled back would be
	// written as is on a retry, below a usage cut that may have passed it, so it is never sent.
	l.IncNumber = nil
	if l.CreatedAt.IsZero() {
		l.CreatedAt = time.Now().UTC()
	}
	return l.SerializeFields()
}

// AfterFind GORM hook to deserialize JSON fields
func (l *Log) AfterFind(tx *gorm.DB) error {
	return l.DeserializeFields()
}

// maxToolCallNamesBytes caps the serialized tool_call_names column. Whole names
// past the cap are dropped; a name is never split.
const maxToolCallNamesBytes = 2048

// joinToolCallNames joins distinct, non-empty names with commas, keeping
// first-seen order and stopping before the joined string would exceed
// maxToolCallNamesBytes.
func joinToolCallNames(names []string) string {
	if len(names) == 0 {
		return ""
	}
	seen := make(map[string]struct{}, len(names))
	var b strings.Builder
	for _, name := range names {
		name = strings.TrimSpace(name)
		if name == "" || strings.Contains(name, ",") {
			continue
		}
		if _, ok := seen[name]; ok {
			continue
		}
		extra := len(name)
		if b.Len() > 0 {
			extra++
		}
		if b.Len()+extra > maxToolCallNamesBytes {
			break
		}
		seen[name] = struct{}{}
		if b.Len() > 0 {
			b.WriteByte(',')
		}
		b.WriteString(name)
	}
	return b.String()
}

// SerializeFields converts Go structs to JSON strings for storage
func (l *Log) SerializeFields() error {
	// Serialize routing engines to comma-separated string
	if len(l.RoutingEnginesUsed) > 0 {
		engineStr := strings.Join(l.RoutingEnginesUsed, ",")
		l.RoutingEnginesUsedStr = &engineStr
	} else {
		l.RoutingEnginesUsedStr = nil
	}

	// Serialize tool call names to a comma-separated string, capped so an
	// agentic response with hundreds of distinct tools cannot bloat the row.
	if joined := joinToolCallNames(l.ToolCallNames); joined != "" {
		l.ToolCallNamesStr = &joined
	} else {
		l.ToolCallNamesStr = nil
	}

	if l.InputHistoryParsed != nil {
		if data, err := sonic.Marshal(l.InputHistoryParsed); err != nil {
			return err
		} else {
			l.InputHistory = sanitizeJSONForJSONB(string(data))
		}
	}

	if l.ResponsesInputHistoryParsed != nil {
		if data, err := sonic.Marshal(l.ResponsesInputHistoryParsed); err != nil {
			return err
		} else {
			l.ResponsesInputHistory = sanitizeJSONForJSONB(string(data))
		}
	}

	if l.OutputMessageParsed != nil {
		if data, err := sonic.Marshal(l.OutputMessageParsed); err != nil {
			return err
		} else {
			l.OutputMessage = string(data)
		}
	}

	if l.ResponsesOutputParsed != nil {
		if data, err := sonic.Marshal(l.ResponsesOutputParsed); err != nil {
			return err
		} else {
			l.ResponsesOutput = string(data)
		}
	}

	if l.EmbeddingInputParsed != nil {
		if data, err := sonic.Marshal(l.EmbeddingInputParsed); err != nil {
			return err
		} else {
			l.EmbeddingInput = string(data)
		}
	}

	if l.EmbeddingOutputParsed != nil {
		if data, err := sonic.Marshal(l.EmbeddingOutputParsed); err != nil {
			return err
		} else {
			l.EmbeddingOutput = string(data)
		}
	}

	if l.RerankOutputParsed != nil {
		if data, err := sonic.Marshal(l.RerankOutputParsed); err != nil {
			return err
		} else {
			l.RerankOutput = string(data)
		}
	}

	if l.OCROutputParsed != nil {
		if data, err := sonic.Marshal(l.OCROutputParsed); err != nil {
			return err
		} else {
			l.OCROutput = string(data)
		}
	}

	if l.SpeechInputParsed != nil {
		if data, err := sonic.Marshal(l.SpeechInputParsed); err != nil {
			return err
		} else {
			l.SpeechInput = string(data)
		}
	}

	if l.TranscriptionInputParsed != nil {
		if data, err := sonic.Marshal(l.TranscriptionInputParsed); err != nil {
			return err
		} else {
			l.TranscriptionInput = string(data)
		}
	}

	if l.OCRInputParsed != nil {
		if data, err := sonic.Marshal(l.OCRInputParsed); err != nil {
			return err
		} else {
			l.OCRInput = string(data)
		}
	}

	if l.ImageGenerationInputParsed != nil {
		if data, err := sonic.Marshal(l.ImageGenerationInputParsed); err != nil {
			return err
		} else {
			l.ImageGenerationInput = string(data)
		}
	}

	if l.ImageEditInputParsed != nil {
		if data, err := sonic.Marshal(l.ImageEditInputParsed); err != nil {
			return err
		} else {
			l.ImageEditInput = string(data)
		}
	}

	if l.ImageVariationInputParsed != nil {
		if data, err := sonic.Marshal(l.ImageVariationInputParsed); err != nil {
			return err
		} else {
			l.ImageVariationInput = string(data)
		}
	}

	if l.VideoGenerationInputParsed != nil {
		if data, err := sonic.Marshal(l.VideoGenerationInputParsed); err != nil {
			return err
		} else {
			l.VideoGenerationInput = string(data)
		}
	}

	if l.VideoEditInputParsed != nil {
		if data, err := sonic.Marshal(l.VideoEditInputParsed); err != nil {
			return err
		} else {
			l.VideoEditInput = string(data)
		}
	}

	if l.SpeechOutputParsed != nil {
		if data, err := sonic.Marshal(l.SpeechOutputParsed); err != nil {
			return err
		} else {
			l.SpeechOutput = string(data)
		}
	}

	if l.TranscriptionOutputParsed != nil {
		if data, err := sonic.Marshal(l.TranscriptionOutputParsed); err != nil {
			return err
		} else {
			l.TranscriptionOutput = string(data)
		}
	}

	if l.ImageGenerationOutputParsed != nil {
		if data, err := sonic.Marshal(l.ImageGenerationOutputParsed); err != nil {
			return err
		} else {
			l.ImageGenerationOutput = string(data)
		}
	}

	if l.VideoGenerationOutputParsed != nil {
		if data, err := sonic.Marshal(l.VideoGenerationOutputParsed); err != nil {
			return err
		} else {
			l.VideoGenerationOutput = string(data)
		}
	}

	if l.VideoRetrieveOutputParsed != nil {
		if data, err := sonic.Marshal(l.VideoRetrieveOutputParsed); err != nil {
			return err
		} else {
			l.VideoRetrieveOutput = string(data)
		}
	}

	if l.VideoDownloadOutputParsed != nil {
		if data, err := sonic.Marshal(l.VideoDownloadOutputParsed); err != nil {
			return err
		} else {
			l.VideoDownloadOutput = string(data)
		}
	}

	if l.VideoListOutputParsed != nil {
		if data, err := sonic.Marshal(l.VideoListOutputParsed); err != nil {
			return err
		} else {
			l.VideoListOutput = string(data)
		}
	}

	if l.VideoDeleteOutputParsed != nil {
		if data, err := sonic.Marshal(l.VideoDeleteOutputParsed); err != nil {
			return err
		} else {
			l.VideoDeleteOutput = string(data)
		}
	}

	if l.LiveSessionParsed != nil {
		if data, err := sonic.Marshal(l.LiveSessionParsed); err != nil {
			return err
		} else {
			l.LiveSession = string(data)
		}
	}

	if l.ListModelsOutputParsed != nil {
		if data, err := sonic.Marshal(l.ListModelsOutputParsed); err != nil {
			return err
		} else {
			l.ListModelsOutput = string(data)
		}
	}

	if l.ParamsParsed != nil {
		if data, err := sonic.Marshal(l.ParamsParsed); err != nil {
			return err
		} else {
			l.Params = string(data)
		}
	}

	if l.ToolsParsed != nil {
		if data, err := sonic.Marshal(l.ToolsParsed); err != nil {
			return err
		} else {
			l.Tools = string(data)
		}
	}

	if l.ToolCallsParsed != nil {
		if data, err := sonic.Marshal(l.ToolCallsParsed); err != nil {
			return err
		} else {
			l.ToolCalls = string(data)
		}
	}

	if l.TokenUsageParsed != nil {
		if data, err := sonic.Marshal(serializeTokenUsage(l.TokenUsageParsed)); err != nil {
			return err
		} else {
			l.TokenUsage = string(data)
		}
		// Update denormalized fields for easier querying
		l.PromptTokens = l.TokenUsageParsed.PromptTokens
		l.CompletionTokens = l.TokenUsageParsed.CompletionTokens
		l.TotalTokens = l.TokenUsageParsed.TotalTokens
		if l.TokenUsageParsed.PromptTokensDetails != nil {
			l.CachedReadTokens = l.TokenUsageParsed.PromptTokensDetails.CachedReadTokens
		}
		// Denormalize the input/output/additional cost split so it can be summed in SQL.
		if l.TokenUsageParsed.Cost != nil {
			l.InputCost = l.TokenUsageParsed.Cost.InputCost
			l.OutputCost = l.TokenUsageParsed.Cost.OutputCost
			l.AdditionalCost = l.TokenUsageParsed.Cost.AdditionalCost
		}
	}

	// Some providers report only an opaque total (e.g. xAI usd-ticks, Runware),
	// leaving the per-category split empty. Attribute the total to the input side
	// so the denormalized columns still reconcile to the cost column
	// (input + output + additional == total) instead of summing short.
	if l.InputCost == 0 && l.OutputCost == 0 && l.AdditionalCost == 0 && l.Cost != nil && *l.Cost > 0 {
		l.InputCost = *l.Cost
	}

	if l.ErrorDetailsParsed != nil {
		if data, err := sonic.Marshal(l.ErrorDetailsParsed); err != nil {
			return err
		} else {
			l.ErrorDetails = string(data)
		}
	}

	if l.CacheDebugParsed != nil {
		if data, err := sonic.Marshal(l.CacheDebugParsed); err != nil {
			return err
		} else {
			l.CacheDebug = string(data)
		}
	}

	if !l.BatchDebugParsed.IsZero() {
		if data, err := sonic.Marshal(l.BatchDebugParsed); err != nil {
			return err
		} else {
			l.BatchDebug = string(data)
		}
	}

	if !l.VideoDebugParsed.IsZero() {
		if data, err := sonic.Marshal(l.VideoDebugParsed); err != nil {
			return err
		} else {
			l.VideoDebug = string(data)
		}
	}

	if l.GuardrailDebugParsed != nil {
		if data, err := sonic.Marshal(l.GuardrailDebugParsed); err != nil {
			return err
		} else {
			l.GuardrailDebug = string(data)
		}
	}

	if l.RoutingMetadataParsed != nil {
		if data, err := sonic.Marshal(l.RoutingMetadataParsed); err != nil {
			return err
		} else {
			l.RoutingMetadata = string(data)
		}
	}

	if len(l.AttemptTrailParsed) > 0 {
		if data, err := sonic.Marshal(l.AttemptTrailParsed); err != nil {
			return err
		} else {
			l.AttemptTrail = string(data)
		}
	} else {
		l.AttemptTrail = ""
	}

	if len(l.OverheadBreakdownParsed) > 0 {
		// Name-keyed object, not sonic.Marshal of the struct: see overheadcodec.go.
		if data, err := marshalOverheadBreakdown(l.OverheadBreakdownParsed); err != nil {
			return err
		} else {
			l.OverheadBreakdown = data
		}
	} else {
		l.OverheadBreakdown = ""
	}

	if l.MetadataParsed != nil || l.GovernanceSkipRequests || l.GovernanceSkipTokens {
		data, err := sonic.Marshal(metadataWithMarkers(l.MetadataParsed, l.GovernanceSkipRequests, l.GovernanceSkipTokens))
		if err != nil {
			// Metadata is supplementary — null it out rather than aborting the log write.
			l.Metadata = nil
			l.MetadataParsed = nil
		} else {
			// A NUL or lone surrogate escape in a caller's value would make PostgreSQL's JSON operators reject
			// the whole column, and the usage read could no longer see the markers beside it.
			metadata := sanitizeJSONForJSONB(string(data))
			l.Metadata = &metadata
		}
	}

	if l.SafeguardsParsed != nil {
		if data, err := sonic.Marshal(l.SafeguardsParsed); err == nil {
			safeguards := string(data)
			l.Safeguards = &safeguards
		}
	}

	if len(l.BudgetIDsParsed) > 0 {
		if data, err := sonic.Marshal(l.BudgetIDsParsed); err != nil {
			return err
		} else {
			budgetIDs := string(data)
			l.BudgetIDs = &budgetIDs
		}
	}

	if len(l.RateLimitIDsParsed) > 0 {
		if data, err := sonic.Marshal(l.RateLimitIDsParsed); err != nil {
			return err
		} else {
			rateLimitIDs := string(data)
			l.RateLimitIDs = &rateLimitIDs
		}
	}

	if len(l.TeamIDsParsed) > 0 {
		if data, err := sonic.Marshal(l.TeamIDsParsed); err != nil {
			return err
		} else {
			s := string(data)
			l.TeamIDs = &s
		}
	}
	if len(l.TeamNamesParsed) > 0 {
		if data, err := sonic.Marshal(l.TeamNamesParsed); err != nil {
			return err
		} else {
			s := string(data)
			l.TeamNames = &s
		}
	}
	if len(l.CustomerIDsParsed) > 0 {
		if data, err := sonic.Marshal(l.CustomerIDsParsed); err != nil {
			return err
		} else {
			s := string(data)
			l.CustomerIDs = &s
		}
	}
	if len(l.CustomerNamesParsed) > 0 {
		if data, err := sonic.Marshal(l.CustomerNamesParsed); err != nil {
			return err
		} else {
			s := string(data)
			l.CustomerNames = &s
		}
	}
	if len(l.BusinessUnitIDsParsed) > 0 {
		if data, err := sonic.Marshal(l.BusinessUnitIDsParsed); err != nil {
			return err
		} else {
			s := string(data)
			l.BusinessUnitIDs = &s
		}
	}
	if len(l.BusinessUnitNamesParsed) > 0 {
		if data, err := sonic.Marshal(l.BusinessUnitNamesParsed); err != nil {
			return err
		} else {
			s := string(data)
			l.BusinessUnitNames = &s
		}
	}
	if len(l.EntityIDsParsed) > 0 {
		if data, err := sonic.Marshal(l.EntityIDsParsed); err != nil {
			return err
		} else {
			s := string(data)
			l.EntityIDs = &s
		}
	}

	// Build content summary for search.
	// Skip if already set (e.g., by the hybrid log store which builds input-only summaries).
	if l.ContentSummary == "" {
		l.ContentSummary = l.BuildContentSummary()
	}

	return nil
}

// DeserializeFields converts JSON strings back to Go structs
func (l *Log) DeserializeFields() error {
	if l.InputHistory != "" {
		if err := sonic.Unmarshal([]byte(l.InputHistory), &l.InputHistoryParsed); err != nil {
			// Log error but don't fail the operation - initialize as empty slice
			l.InputHistoryParsed = []schemas.ChatMessage{}
		}
	}

	if l.ResponsesInputHistory != "" {
		if err := sonic.Unmarshal([]byte(l.ResponsesInputHistory), &l.ResponsesInputHistoryParsed); err != nil {
			// Log error but don't fail the operation - initialize as empty slice
			l.ResponsesInputHistoryParsed = []schemas.ResponsesMessage{}
		}
	}

	if l.OutputMessage != "" {
		if err := sonic.Unmarshal([]byte(l.OutputMessage), &l.OutputMessageParsed); err != nil {
			// Log error but don't fail the operation - initialize as nil
			l.OutputMessageParsed = nil
		}
	}

	if l.ResponsesOutput != "" {
		if err := sonic.Unmarshal([]byte(l.ResponsesOutput), &l.ResponsesOutputParsed); err != nil {
			// Log error but don't fail the operation - initialize as nil
			l.ResponsesOutputParsed = []schemas.ResponsesMessage{}
		}
	}

	if l.EmbeddingInput != "" {
		if err := sonic.Unmarshal([]byte(l.EmbeddingInput), &l.EmbeddingInputParsed); err != nil {
			l.EmbeddingInputParsed = nil
		}
	}

	if l.EmbeddingOutput != "" {
		if err := sonic.Unmarshal([]byte(l.EmbeddingOutput), &l.EmbeddingOutputParsed); err != nil {
			// Log error but don't fail the operation - initialize as nil
			l.EmbeddingOutputParsed = nil
		}
	}

	if l.RerankOutput != "" {
		if err := sonic.Unmarshal([]byte(l.RerankOutput), &l.RerankOutputParsed); err != nil {
			// Log error but don't fail the operation - initialize as nil
			l.RerankOutputParsed = nil
		}
	}

	if l.OCROutput != "" {
		if err := sonic.Unmarshal([]byte(l.OCROutput), &l.OCROutputParsed); err != nil {
			// Log error but don't fail the operation - initialize as nil
			l.OCROutputParsed = nil
		}
	}

	if l.Params != "" {
		if err := sonic.Unmarshal([]byte(l.Params), &l.ParamsParsed); err != nil {
			// Log error but don't fail the operation - initialize as nil
			l.ParamsParsed = nil
		}
	}

	if l.Tools != "" {
		if err := sonic.Unmarshal([]byte(l.Tools), &l.ToolsParsed); err != nil {
			// Log error but don't fail the operation - initialize as nil
			l.ToolsParsed = nil
		}
	}

	if l.ToolCalls != "" {
		if err := sonic.Unmarshal([]byte(l.ToolCalls), &l.ToolCallsParsed); err != nil {
			// Log error but don't fail the operation - initialize as nil
			l.ToolCallsParsed = nil
		}
	}

	if l.TokenUsage != "" {
		// Reset before parsing so the result reflects only what the payload says.
		// DeserializeFields runs twice on the hybrid hydration path, and unmarshalling
		// over a retained stub would let a zero-valued (omitempty-elided) field in the
		// payload inherit the stub's number instead of zero.
		l.TokenUsageParsed = nil
		if err := sonic.Unmarshal([]byte(l.TokenUsage), &l.TokenUsageParsed); err != nil {
			// Log error but don't fail the operation - initialize as nil
			l.TokenUsageParsed = nil
		} else {
			// A real payload supersedes any earlier column rebuild. This matters on
			// the hybrid hydration path: AfterFind builds the stub while token_usage
			// is still blank, then hydration fills the column and re-deserializes.
			// Without clearing the flag the row would stay marked degraded and
			// billing would skip a row it can now price correctly.
			l.usageRebuiltFromColumns = false
			// Logs stores web search count in num_search_queries (legacy behaviour), we map it to tool_usage so that repricing bills it.
			if u := l.TokenUsageParsed; u != nil && u.CompletionTokensDetails != nil && u.CompletionTokensDetails.NumSearchQueries != nil && *u.CompletionTokensDetails.NumSearchQueries > 0 {
				if u.ToolUsage == nil {
					u.ToolUsage = &schemas.ToolUsage{}
				}
				u.ToolUsage.WebSearch = &schemas.WebSearchToolUsage{NumRequests: *u.CompletionTokensDetails.NumSearchQueries}
			}
		}
	}

	if l.ErrorDetails != "" {
		if err := sonic.Unmarshal([]byte(l.ErrorDetails), &l.ErrorDetailsParsed); err != nil {
			// Log error but don't fail the operation - initialize as nil
			l.ErrorDetailsParsed = nil
		}
	}

	if l.VideoGenerationOutput != "" {
		if err := sonic.Unmarshal([]byte(l.VideoGenerationOutput), &l.VideoGenerationOutputParsed); err != nil {
			// Log error but don't fail the operation - initialize as nil
			l.VideoGenerationOutputParsed = nil
		}
	}

	if l.VideoRetrieveOutput != "" {
		if err := sonic.Unmarshal([]byte(l.VideoRetrieveOutput), &l.VideoRetrieveOutputParsed); err != nil {
			// Log error but don't fail the operation - initialize as nil
			l.VideoRetrieveOutputParsed = nil
		}
	}

	if l.VideoDownloadOutput != "" {
		if err := sonic.Unmarshal([]byte(l.VideoDownloadOutput), &l.VideoDownloadOutputParsed); err != nil {
			// Log error but don't fail the operation - initialize as nil
			l.VideoDownloadOutputParsed = nil
		}
	}

	if l.VideoListOutput != "" {
		if err := sonic.Unmarshal([]byte(l.VideoListOutput), &l.VideoListOutputParsed); err != nil {
			// Log error but don't fail the operation - initialize as nil
			l.VideoListOutputParsed = nil
		}
	}

	if l.VideoDeleteOutput != "" {
		if err := sonic.Unmarshal([]byte(l.VideoDeleteOutput), &l.VideoDeleteOutputParsed); err != nil {
			// Log error but don't fail the operation - initialize as nil
			l.VideoDeleteOutputParsed = nil
		}
	}

	if l.LiveSession != "" {
		if err := sonic.Unmarshal([]byte(l.LiveSession), &l.LiveSessionParsed); err != nil {
			l.LiveSessionParsed = nil
		}
	}

	if l.VideoGenerationInput != "" {
		if err := sonic.Unmarshal([]byte(l.VideoGenerationInput), &l.VideoGenerationInputParsed); err != nil {
			// Log error but don't fail the operation - initialize as nil
			l.VideoGenerationInputParsed = nil
		}
	}

	if l.VideoEditInput != "" {
		if err := sonic.Unmarshal([]byte(l.VideoEditInput), &l.VideoEditInputParsed); err != nil {
			l.VideoEditInputParsed = nil
		}
	}

	if l.ListModelsOutput != "" {
		if err := sonic.Unmarshal([]byte(l.ListModelsOutput), &l.ListModelsOutputParsed); err != nil {
			// Log error but don't fail the operation - initialize as nil
			l.ListModelsOutputParsed = nil
		}
	}

	// Deserialize speech and transcription fields
	if l.SpeechInput != "" {
		if err := sonic.Unmarshal([]byte(l.SpeechInput), &l.SpeechInputParsed); err != nil {
			// Log error but don't fail the operation - initialize as nil
			l.SpeechInputParsed = nil
		}
	}

	if l.TranscriptionInput != "" {
		if err := sonic.Unmarshal([]byte(l.TranscriptionInput), &l.TranscriptionInputParsed); err != nil {
			// Log error but don't fail the operation - initialize as nil
			l.TranscriptionInputParsed = nil
		}
	}

	if l.OCRInput != "" {
		if err := sonic.Unmarshal([]byte(l.OCRInput), &l.OCRInputParsed); err != nil {
			l.OCRInputParsed = nil
		}
	}

	if l.ImageGenerationInput != "" {
		if err := sonic.Unmarshal([]byte(l.ImageGenerationInput), &l.ImageGenerationInputParsed); err != nil {
			// Log error but don't fail the operation - initialize as nil
			l.ImageGenerationInputParsed = nil
		}
	}

	if l.ImageEditInput != "" {
		if err := sonic.Unmarshal([]byte(l.ImageEditInput), &l.ImageEditInputParsed); err != nil {
			l.ImageEditInputParsed = nil
		}
	}

	if l.ImageVariationInput != "" {
		if err := sonic.Unmarshal([]byte(l.ImageVariationInput), &l.ImageVariationInputParsed); err != nil {
			l.ImageVariationInputParsed = nil
		}
	}

	if l.SpeechOutput != "" {
		if err := sonic.Unmarshal([]byte(l.SpeechOutput), &l.SpeechOutputParsed); err != nil {
			// Log error but don't fail the operation - initialize as nil
			l.SpeechOutputParsed = nil
		}
	}

	if l.TranscriptionOutput != "" {
		if err := sonic.Unmarshal([]byte(l.TranscriptionOutput), &l.TranscriptionOutputParsed); err != nil {
			// Log error but don't fail the operation - initialize as nil
			l.TranscriptionOutputParsed = nil
		}
	}

	if l.ImageGenerationOutput != "" {
		if err := sonic.Unmarshal([]byte(l.ImageGenerationOutput), &l.ImageGenerationOutputParsed); err != nil {
			// Log error but don't fail the operation - initialize as nil
			l.ImageGenerationOutputParsed = nil
		}
	}

	if l.CacheDebug != "" {
		if err := sonic.Unmarshal([]byte(l.CacheDebug), &l.CacheDebugParsed); err != nil {
			// Log error but don't fail the operation - initialize as nil
			l.CacheDebugParsed = nil
		}
	}

	if l.BatchDebug != "" {
		if err := sonic.Unmarshal([]byte(l.BatchDebug), &l.BatchDebugParsed); err != nil {
			// Log error but don't fail the operation - initialize as nil
			l.BatchDebugParsed = nil
		}
	}

	if l.VideoDebug != "" {
		if err := sonic.Unmarshal([]byte(l.VideoDebug), &l.VideoDebugParsed); err != nil {
			l.VideoDebugParsed = nil
		}
	}

	if l.GuardrailDebug != "" {
		if err := sonic.Unmarshal([]byte(l.GuardrailDebug), &l.GuardrailDebugParsed); err != nil {
			// Log error but don't fail the operation - initialize as nil
			l.GuardrailDebugParsed = nil
		}
	}

	if l.RoutingMetadata != "" {
		if err := sonic.Unmarshal([]byte(l.RoutingMetadata), &l.RoutingMetadataParsed); err != nil {
			// Log error but don't fail the operation - initialize as nil
			l.RoutingMetadataParsed = nil
		}
	}

	if l.AttemptTrail != "" {
		if err := sonic.Unmarshal([]byte(l.AttemptTrail), &l.AttemptTrailParsed); err != nil {
			l.AttemptTrailParsed = nil
		}
	}

	if l.OverheadBreakdown != "" {
		// Handles both the current and the legacy stored form.
		l.OverheadBreakdownParsed = unmarshalOverheadBreakdown(l.OverheadBreakdown)
	}

	if l.Metadata != nil && *l.Metadata != "" {
		if err := sonic.Unmarshal([]byte(*l.Metadata), &l.MetadataParsed); err != nil {
			l.MetadataParsed = nil
		}
		l.GovernanceSkipRequests = takeMetadataMarker(l.MetadataParsed, MetadataSkipRequests)
		l.GovernanceSkipTokens = takeMetadataMarker(l.MetadataParsed, MetadataSkipTokens)
	}

	if l.Safeguards != nil && *l.Safeguards != "" {
		if err := sonic.Unmarshal([]byte(*l.Safeguards), &l.SafeguardsParsed); err != nil {
			l.SafeguardsParsed = nil
		}
	}

	if l.BudgetIDs != nil && *l.BudgetIDs != "" {
		if err := sonic.Unmarshal([]byte(*l.BudgetIDs), &l.BudgetIDsParsed); err != nil {
			l.BudgetIDsParsed = nil
		}
	}

	if l.RateLimitIDs != nil && *l.RateLimitIDs != "" {
		if err := sonic.Unmarshal([]byte(*l.RateLimitIDs), &l.RateLimitIDsParsed); err != nil {
			l.RateLimitIDsParsed = nil
		}
	}

	if l.TeamIDs != nil && *l.TeamIDs != "" {
		if err := sonic.Unmarshal([]byte(*l.TeamIDs), &l.TeamIDsParsed); err != nil {
			l.TeamIDsParsed = nil
		}
	}
	if l.TeamNames != nil && *l.TeamNames != "" {
		if err := sonic.Unmarshal([]byte(*l.TeamNames), &l.TeamNamesParsed); err != nil {
			l.TeamNamesParsed = nil
		}
	}
	if l.CustomerIDs != nil && *l.CustomerIDs != "" {
		if err := sonic.Unmarshal([]byte(*l.CustomerIDs), &l.CustomerIDsParsed); err != nil {
			l.CustomerIDsParsed = nil
		}
	}
	if l.CustomerNames != nil && *l.CustomerNames != "" {
		if err := sonic.Unmarshal([]byte(*l.CustomerNames), &l.CustomerNamesParsed); err != nil {
			l.CustomerNamesParsed = nil
		}
	}
	if l.BusinessUnitIDs != nil && *l.BusinessUnitIDs != "" {
		if err := sonic.Unmarshal([]byte(*l.BusinessUnitIDs), &l.BusinessUnitIDsParsed); err != nil {
			l.BusinessUnitIDsParsed = nil
		}
	}
	if l.BusinessUnitNames != nil && *l.BusinessUnitNames != "" {
		if err := sonic.Unmarshal([]byte(*l.BusinessUnitNames), &l.BusinessUnitNamesParsed); err != nil {
			l.BusinessUnitNamesParsed = nil
		}
	}
	if l.EntityIDs != nil && *l.EntityIDs != "" {
		if err := sonic.Unmarshal([]byte(*l.EntityIDs), &l.EntityIDsParsed); err != nil {
			l.EntityIDsParsed = nil
		}
	}

	if l.RoutingEnginesUsedStr != nil && *l.RoutingEnginesUsedStr != "" {
		// Parse comma-separated routing engines
		l.RoutingEnginesUsed = strings.Split(*l.RoutingEnginesUsedStr, ",")
	} else {
		l.RoutingEnginesUsed = []string{}
	}

	if l.ToolCallNamesStr != nil && *l.ToolCallNamesStr != "" {
		l.ToolCallNames = strings.Split(*l.ToolCallNamesStr, ",")
	} else {
		l.ToolCallNames = nil
	}

	// Hybrid log store offloads token_usage to object storage but keeps denormalized
	// prompt/completion/total/cached columns in the DB for analytics. Rebuild the virtual
	// field so list APIs and the UI can render tokens without hydrating from S3 —
	// same role content_summary plays for message previews. Only the cached-read total
	// is denormalized; the cache-write total, the 5m/1h split, and richer details such
	// as completion_tokens_details live solely in the offloaded payload and are restored
	// on detail reads that hydrate from object storage.
	//
	// This rebuild is LOSSY and must never be used for billing. PromptTokens is
	// inclusive of the cache buckets, so a consumer that prices this stub without
	// the details reprices every cached token at the full input rate. Billing reads
	// go through SearchLogsForBilling, which hydrates the real payload; see
	// IsUsageDegraded for the check that keeps the recalc job from pricing a stub.
	if l.TokenUsage == "" && l.TokenUsageParsed == nil && (l.PromptTokens != 0 || l.CompletionTokens != 0 || l.TotalTokens != 0) {
		usage := &schemas.BifrostLLMUsage{
			PromptTokens:     l.PromptTokens,
			CompletionTokens: l.CompletionTokens,
			TotalTokens:      l.TotalTokens,
		}
		if l.CachedReadTokens != 0 {
			usage.PromptTokensDetails = &schemas.ChatPromptTokensDetails{
				CachedReadTokens: l.CachedReadTokens,
			}
		}
		l.TokenUsageParsed = usage
		l.usageRebuiltFromColumns = true
	}

	l.assembleCostBreakdown()

	return nil
}

// assembleCostBreakdown builds the cost_breakdown the UI reads. The top-level
// input/output/additional/total split comes from the denormalized columns: they
// are the authoritative source (a reprice via BulkUpdateCost updates the columns
// and the cost column but NOT the token_usage blob, so token_usage.cost goes
// stale on recompute) and they survive OCR, offloaded, content-hidden, and
// rebuilt-stub rows where token_usage.cost is gone. The finer per-category detail
// objects live only in token_usage.cost, so graft them in, but only per category
// where the payload still reconciles with the columns, so stale detail from an
// old reprice never contradicts the fresh split. Presence tracks the scalar Cost
// field, so cost and cost_breakdown appear together.
func (l *Log) assembleCostBreakdown() {
	hasColumns := l.Cost != nil || l.InputCost != 0 || l.OutputCost != 0 || l.AdditionalCost != 0
	if !hasColumns {
		// No columns (e.g. a projection that selected token_usage but not the cost
		// columns): fall back to whatever the payload carries.
		if l.TokenUsageParsed != nil && l.TokenUsageParsed.Cost != nil {
			l.CostBreakdown = l.TokenUsageParsed.Cost
		}
		return
	}

	total := l.InputCost + l.OutputCost + l.AdditionalCost
	if l.Cost != nil {
		total = *l.Cost
	}
	inputCost := l.InputCost
	// Legacy rows written before the split columns existed carry only the total.
	// Attribute it to input so the breakdown reconciles, mirroring SerializeFields
	// and CostUpdateFromBreakdown's handling of opaque provider totals.
	if l.InputCost == 0 && l.OutputCost == 0 && l.AdditionalCost == 0 && total > 0 {
		inputCost = total
	}
	// A provider-reported opaque total (no split) is not an input cost; leave the
	// split empty so the UI shows only the total.
	if l.TokenUsageParsed != nil && isOpaqueTotalCost(l.TokenUsageParsed.Cost) &&
		l.OutputCost == 0 && l.AdditionalCost == 0 && costsReconcile(l.TokenUsageParsed.Cost.TotalCost, total) {
		inputCost = 0
	}
	cb := &schemas.BifrostCost{
		InputCost:      inputCost,
		OutputCost:     l.OutputCost,
		AdditionalCost: l.AdditionalCost,
		TotalCost:      total,
	}
	if l.TokenUsageParsed != nil && l.TokenUsageParsed.Cost != nil {
		d := l.TokenUsageParsed.Cost
		if costsReconcile(d.InputCost, l.InputCost) {
			cb.InputCostDetails = d.InputCostDetails
		}
		if costsReconcile(d.OutputCost, l.OutputCost) {
			cb.OutputCostDetails = d.OutputCostDetails
		}
		if costsReconcile(d.AdditionalCost, l.AdditionalCost) {
			cb.AdditionalCostDetails = d.AdditionalCostDetails
		}
	}
	l.CostBreakdown = cb
}

// isOpaqueTotalCost reports whether a cost carries only a total with no input/output/additional split.
func isOpaqueTotalCost(c *schemas.BifrostCost) bool {
	return c != nil && c.TotalCost > 0 && c.InputCost == 0 && c.OutputCost == 0 && c.AdditionalCost == 0
}

// costsReconcile reports whether two cost figures match within float noise, used
// to gate grafting token_usage detail onto the authoritative column split.
func costsReconcile(a, b float64) bool {
	diff := a - b
	if diff < 0 {
		diff = -diff
	}
	scale := a
	if b > scale {
		scale = b
	}
	if scale < 0 {
		scale = -scale
	}
	return diff <= 1e-9*(1+scale)
}

// AgentLogHistoryMaxLimit is the hard page-size cap for A2A history searches.
const AgentLogHistoryMaxLimit = 1000

// AgentLogHistoryFilter selects indexed A2A history metadata.
//
// The slice fields match any of their values (OR); every populated filter must
// match (AND).
type AgentLogHistoryFilter struct {
	GroupSessions  bool
	AgentName      []string
	StartTime      *time.Time
	EndTime        *time.Time
	Operation      []string
	UserID         []string
	VirtualKeyID   []string
	TeamID         []string
	CustomerID     []string
	BusinessUnitID []string
	EntityIDs      []string // "<entity_type>:<id>" records the operation must be attributed to, all of them
	ProjectID      []string
	RequestID      string
	TraceID        string
	TaskID         string
	ContextID      string
	PushConfigID   string
	DeliveryID     string
	AttemptID      string
	// CallerCorrelationID matches operations a caller delegated under its own A2A task (x-bf-agent-correlation-id).
	CallerCorrelationID string
	RecordKind          []string
	EventType           []string
	TaskState           []string
	Status              []string
	// Search is a free-text match across DB-resident metadata columns only
	// (agent name, operation, task/context/request/trace id and the serialized
	// error). Protocol payloads are deliberately excluded: under the hybrid
	// store they live in object storage and are not queryable in SQL.
	Search string
}

// SessionGroupingActive reports whether context grouping may collapse this search.
// Explicit identifier searches keep every matching operation visible.
func (f AgentLogHistoryFilter) SessionGroupingActive() bool {
	return f.GroupSessions && f.ContextID == "" && f.TaskID == "" && f.RequestID == "" &&
		f.TraceID == "" && f.PushConfigID == "" && f.DeliveryID == "" && f.AttemptID == "" && f.CallerCorrelationID == ""
}

// AgentLogStats aggregates an A2A history search. A2A has no pricing model, so
// there are deliberately no token or cost fields here.
type AgentLogStats struct {
	TotalEntries   int64   `json:"total_entries"`
	SuccessCount   int64   `json:"success_count"`
	ErrorCount     int64   `json:"error_count"`
	SuccessRate    float64 `json:"success_rate"`    // Percentage of terminal entries that succeeded
	AverageLatency float64 `json:"average_latency"` // Average latency in milliseconds
}

// AgentTopAgentResult is one Agent's operation totals in a top-Agents ranking.
type AgentTopAgentResult struct {
	AgentName      string  `json:"agent_name"`
	Count          int64   `json:"count"`
	ErrorCount     int64   `json:"error_count"`
	AverageLatency float64 `json:"average_latency"` // Average latency in milliseconds
}

// AgentTopAgentsResult ranks Agents by operation count.
type AgentTopAgentsResult struct {
	Agents []AgentTopAgentResult `json:"agents"`
}

// AgentHistogramBucket is one time bucket of the A2A volume chart.
type AgentHistogramBucket struct {
	Timestamp time.Time `json:"timestamp"`
	Count     int64     `json:"count"`
	Success   int64     `json:"success"`
	Error     int64     `json:"error"`
}

// AgentHistogramResult is the bucketed A2A volume series.
type AgentHistogramResult struct {
	Buckets           []AgentHistogramBucket `json:"buckets"`
	BucketSizeSeconds int64                  `json:"bucket_size_seconds"`
}

type AgentFilterKeyPair struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type AgentFilterData struct {
	Users         []AgentFilterKeyPair `json:"users,omitempty"`
	VirtualKeys   []AgentFilterKeyPair `json:"virtual_keys,omitempty"`
	Teams         []AgentFilterKeyPair `json:"teams,omitempty"`
	Customers     []AgentFilterKeyPair `json:"customers,omitempty"`
	BusinessUnits []AgentFilterKeyPair `json:"business_units,omitempty"`
	Projects      []AgentFilterKeyPair `json:"projects,omitempty"`
}

// AgentLogSummary is the compact metadata contract returned by list searches.
type AgentLogSummary struct {
	SessionChildCount       int64            `gorm:"-" json:"session_child_count,omitempty"`
	ID                      string           `json:"id"`
	Timestamp               time.Time        `json:"timestamp"`
	RecordKind              string           `json:"record_kind"`
	Operation               string           `json:"operation"`
	Status                  string           `json:"status"`
	AgentName               string           `json:"agent_name"`
	UserID                  *string          `json:"user_id,omitempty"`
	UserName                *string          `json:"user_name,omitempty"`
	VirtualKeyID            *string          `json:"virtual_key_id,omitempty"`
	VirtualKeyName          *string          `json:"virtual_key_name,omitempty"`
	TeamID                  *string          `json:"team_id,omitempty"`
	TeamName                *string          `json:"team_name,omitempty"`
	TeamIDs                 []string         `gorm:"-" json:"team_ids,omitempty"`
	TeamNames               []string         `gorm:"-" json:"team_names,omitempty"`
	CustomerID              *string          `json:"customer_id,omitempty"`
	CustomerName            *string          `json:"customer_name,omitempty"`
	CustomerIDs             []string         `gorm:"-" json:"customer_ids,omitempty"`
	CustomerNames           []string         `gorm:"-" json:"customer_names,omitempty"`
	BusinessUnitID          *string          `json:"business_unit_id,omitempty"`
	BusinessUnitName        *string          `json:"business_unit_name,omitempty"`
	BusinessUnitIDs         []string         `gorm:"-" json:"business_unit_ids,omitempty"`
	BusinessUnitNames       []string         `gorm:"-" json:"business_unit_names,omitempty"`
	EntityIDs               []string         `gorm:"-" json:"entity_ids,omitempty"`
	ProjectID               *string          `json:"project_id,omitempty"`
	ProjectName             *string          `json:"project_name,omitempty"`
	BudgetIDs               []string         `gorm:"-" json:"budget_ids,omitempty"`
	RateLimitIDs            []string         `gorm:"-" json:"rate_limit_ids,omitempty"`
	TeamIDsStored           *string          `gorm:"column:team_ids" json:"-"`
	TeamNamesStored         *string          `gorm:"column:team_names" json:"-"`
	CustomerIDsStored       *string          `gorm:"column:customer_ids" json:"-"`
	CustomerNamesStored     *string          `gorm:"column:customer_names" json:"-"`
	BusinessUnitIDsStored   *string          `gorm:"column:business_unit_ids" json:"-"`
	BusinessUnitNamesStored *string          `gorm:"column:business_unit_names" json:"-"`
	EntityIDsStored         *string          `gorm:"column:entity_ids" json:"-"`
	BudgetIDsStored         *string          `gorm:"column:budget_ids" json:"-"`
	RateLimitIDsStored      *string          `gorm:"column:rate_limit_ids" json:"-"`
	RequestID               string           `json:"request_id"`
	TraceID                 *string          `json:"trace_id,omitempty"`
	TaskID                  *string          `json:"task_id,omitempty"`
	ContextID               *string          `json:"context_id,omitempty"`
	MessageID               *string          `json:"message_id,omitempty"`
	RequestMessageID        *string          `json:"request_message_id,omitempty"`
	ResponseMessageID       *string          `json:"response_message_id,omitempty"`
	ArtifactID              *string          `json:"artifact_id,omitempty"`
	PushConfigID            *string          `json:"push_config_id,omitempty"`
	CallerCorrelationID     *string          `json:"caller_correlation_id,omitempty"`
	DeliveryID              *string          `json:"delivery_id,omitempty"`
	AttemptID               *string          `json:"attempt_id,omitempty"`
	EventSequence           *int64           `json:"event_sequence,omitempty"`
	EventType               *string          `json:"event_type,omitempty"`
	TaskState               *string          `json:"task_state,omitempty"`
	DownstreamTransport     *string          `json:"downstream_transport,omitempty"`
	UpstreamTransport       *string          `json:"upstream_transport,omitempty"`
	Latency                 *float64         `json:"latency,omitempty"`
	UpstreamLatency         *float64         `json:"upstream_latency,omitempty"`
	OverheadLatency         *float64         `json:"overhead_latency,omitempty"`
	OverheadBreakdownStored *string          `gorm:"column:overhead_breakdown" json:"-"`
	OverheadBreakdown       []OverheadBucket `gorm:"-" json:"overhead_breakdown,omitempty"`
	ContentType             *string          `json:"content_type,omitempty"`
	Input                   *string          `json:"input,omitempty"`
}

// AgentLogDetail is the rich public contract. Persistence and object-storage
// bookkeeping never leave the log store through this type.
type AgentLogDetail struct {
	RawRequest  *string `json:"raw_request,omitempty"` // Base64-encoded upstream body bytes.
	RawResponse *string `json:"raw_response,omitempty"`
	AgentLogSummary
	RequestBody      *string               `json:"request_body,omitempty"`
	ResponseBody     *string               `json:"response_body,omitempty"`
	EventBody        *string               `json:"event_body,omitempty"`
	PluginLogs       string                `json:"plugin_logs,omitempty"`
	ErrorDetails     *schemas.BifrostError `json:"error_details,omitempty"`
	hasObject        bool
	contentHidden    bool
	payloadReference *string
	objectStoreID    *string
}

// AgentLogOperation is one request row with the event rows produced by that request.
type AgentLogOperation struct {
	AgentLogDetail
	Events []AgentLogDetail `json:"events"`
}

func NewAgentLogDetail(entry *AgentLog) AgentLogDetail {
	return AgentLogDetail{
		ID: entry.ID, Timestamp: entry.Timestamp, RecordKind: entry.RecordKind, Operation: entry.Operation,
		Status: entry.Status, AgentName: entry.AgentName,
		UserID: entry.UserID, UserName: entry.UserName, VirtualKeyID: entry.VirtualKeyID, VirtualKeyName: entry.VirtualKeyName,
		TeamID: entry.TeamID, TeamName: entry.TeamName, TeamIDs: entry.TeamIDsParsed, TeamNames: entry.TeamNamesParsed,
		CustomerID: entry.CustomerID, CustomerName: entry.CustomerName, CustomerIDs: entry.CustomerIDsParsed, CustomerNames: entry.CustomerNamesParsed,
		BusinessUnitID: entry.BusinessUnitID, BusinessUnitName: entry.BusinessUnitName, BusinessUnitIDs: entry.BusinessUnitIDsParsed, BusinessUnitNames: entry.BusinessUnitNamesParsed,
		EntityIDs: entry.EntityIDsParsed,
		ProjectID: entry.ProjectID, ProjectName: entry.ProjectName, BudgetIDs: entry.BudgetIDsParsed, RateLimitIDs: entry.RateLimitIDsParsed,
		RequestID: entry.RequestID, TraceID: entry.TraceID, TaskID: entry.TaskID, ContextID: entry.ContextID,
		MessageID: entry.MessageID, RequestMessageID: entry.RequestMessageID, ResponseMessageID: entry.ResponseMessageID,
		ArtifactID: entry.ArtifactID, PushConfigID: entry.PushConfigID, DeliveryID: entry.DeliveryID, AttemptID: entry.AttemptID,
		CallerCorrelationID: entry.CallerCorrelationID,
		EventSequence:       entry.EventSequence, EventType: entry.EventType, TaskState: entry.TaskState,
		DownstreamTransport: entry.DownstreamTransport, UpstreamTransport: entry.UpstreamTransport,
		Latency: entry.Latency, UpstreamLatency: entry.UpstreamLatency, OverheadLatency: entry.OverheadLatency,
		OverheadBreakdown: entry.OverheadBreakdownParsed,
		ContentType:       entry.ContentType, Input: entry.RequestBody,
		RawRequest: entry.RawRequest, RawResponse: entry.RawResponse,
		RequestBody: entry.RequestBody, ResponseBody: entry.ResponseBody, EventBody: entry.EventBody,
		PluginLogs: entry.PluginLogs, ErrorDetails: entry.ErrorDetailsParsed,
		hasObject: entry.HasObject, contentHidden: entry.ContentHidden, payloadReference: entry.PayloadReference,
		objectStoreID: entry.ObjectStoreID,
	}
}

// AgentLogHistoryResult is a metadata-only page.
type AgentLogHistoryResult struct {
	Logs       []AgentLogSummary `json:"logs"`
	Pagination PaginationOptions `json:"pagination"`
}

// AgentLogOperationResult is a bounded page of hydrated request operations.
type AgentLogOperationResult struct {
	Logs       []AgentLogOperation `json:"logs"`
	Pagination PaginationOptions   `json:"pagination"`
}

// AgentLog records Agent Gateway request and event observability. Queryable
// metadata remains in the database while hybrid storage can offload protocol
// request and response bodies.
type AgentLog struct {
	ID        string    `gorm:"primaryKey;type:varchar(255)" json:"id"`
	IncNumber *int64    `gorm:"column:inc_number;default:(-);<-:create" json:"inc_number,omitempty"` // Insert-order number from the table's own sequence on PostgreSQL; NULL on rows from before the column existed
	Timestamp time.Time `gorm:"index:idx_agent_logs_timestamp;not null" json:"timestamp"`
	CreatedAt time.Time `gorm:"index:idx_agent_logs_created_at;not null;autoCreateTime:false;default:CURRENT_TIMESTAMP" json:"created_at"`

	RecordKind string `gorm:"type:varchar(32);index:idx_agent_logs_record_kind;not null" json:"record_kind"`
	Operation  string `gorm:"type:varchar(128);index:idx_agent_logs_operation" json:"operation"`
	Status     string `gorm:"type:varchar(50);index:idx_agent_logs_status;not null" json:"status"`
	AgentName  string `gorm:"type:varchar(255);index:idx_agent_logs_agent_name;not null" json:"agent_name"`

	UserID            *string `gorm:"type:varchar(255);index:idx_agent_logs_user_id" json:"user_id,omitempty"`
	UserName          *string `gorm:"type:varchar(255)" json:"user_name,omitempty"`
	VirtualKeyID      *string `gorm:"type:varchar(255);index:idx_agent_logs_virtual_key_id" json:"virtual_key_id,omitempty"`
	VirtualKeyName    *string `gorm:"type:varchar(255)" json:"virtual_key_name,omitempty"`
	TeamID            *string `gorm:"type:varchar(255);index:idx_agent_logs_team_id" json:"team_id,omitempty"`
	TeamName          *string `gorm:"type:varchar(255)" json:"team_name,omitempty"`
	CustomerID        *string `gorm:"type:varchar(255);index:idx_agent_logs_customer_id" json:"customer_id,omitempty"`
	CustomerName      *string `gorm:"type:varchar(255)" json:"customer_name,omitempty"`
	BusinessUnitID    *string `gorm:"type:varchar(255);index:idx_agent_logs_business_unit_id" json:"business_unit_id,omitempty"`
	BusinessUnitName  *string `gorm:"type:varchar(255)" json:"business_unit_name,omitempty"`
	ProjectID         *string `gorm:"type:varchar(255);index:idx_agent_logs_project_id" json:"project_id,omitempty"`
	ProjectName       *string `gorm:"type:varchar(255)" json:"project_name,omitempty"`
	TeamIDs           *string `gorm:"type:text" json:"-"`
	TeamNames         *string `gorm:"type:text" json:"-"`
	CustomerIDs       *string `gorm:"type:text" json:"-"`
	CustomerNames     *string `gorm:"type:text" json:"-"`
	BusinessUnitIDs   *string `gorm:"type:text" json:"-"`
	BusinessUnitNames *string `gorm:"type:text" json:"-"`
	EntityIDs         *string `gorm:"type:text" json:"-"` // JSON []string of "<entity_type>:<id>"
	BudgetIDs         *string `gorm:"type:text" json:"-"`
	RateLimitIDs      *string `gorm:"type:text" json:"-"`
	RequestID         string  `gorm:"type:varchar(255);index:idx_agent_logs_request_id;not null" json:"request_id"`
	TraceID           *string `gorm:"type:varchar(255);index:idx_agent_logs_trace_id" json:"trace_id,omitempty"`

	TaskID            *string `gorm:"type:varchar(255);index:idx_agent_logs_task_id" json:"task_id,omitempty"`
	ContextID         *string `gorm:"type:varchar(255);index:idx_agent_logs_context_id" json:"context_id,omitempty"`
	MessageID         *string `gorm:"type:varchar(255);index:idx_agent_logs_message_id" json:"message_id,omitempty"`
	RequestMessageID  *string `gorm:"type:varchar(255);index:idx_agent_logs_request_message_id" json:"request_message_id,omitempty"`
	ResponseMessageID *string `gorm:"type:varchar(255);index:idx_agent_logs_response_message_id" json:"response_message_id,omitempty"`
	ArtifactID        *string `gorm:"type:varchar(255);index:idx_agent_logs_artifact_id" json:"artifact_id,omitempty"`
	PushConfigID      *string `gorm:"type:varchar(255);index:idx_agent_logs_push_config_id" json:"push_config_id,omitempty"`
	// CallerCorrelationID is the caller's x-bf-agent-correlation-id: the A2A task of the agent that delegated
	// this operation. It links a subagent's operation to its caller the way agent_correlation_id links LLM
	// and MCP logs to the agent task that issued them.
	CallerCorrelationID *string `gorm:"type:varchar(255);index:idx_agent_logs_caller_correlation_id,where:caller_correlation_id IS NOT NULL" json:"caller_correlation_id,omitempty"`
	DeliveryID          *string `gorm:"type:varchar(255);index:idx_agent_logs_delivery_id" json:"delivery_id,omitempty"`
	AttemptID           *string `gorm:"type:varchar(255);index:idx_agent_logs_attempt_id" json:"attempt_id,omitempty"`
	EventSequence       *int64  `json:"event_sequence,omitempty"`
	EventType           *string `gorm:"type:varchar(64);index:idx_agent_logs_event_type" json:"event_type,omitempty"`
	TaskState           *string `gorm:"type:varchar(64);index:idx_agent_logs_task_state" json:"task_state,omitempty"`

	DownstreamTransport *string  `gorm:"type:varchar(32)" json:"downstream_transport,omitempty"`
	UpstreamTransport   *string  `gorm:"type:varchar(32)" json:"upstream_transport,omitempty"`
	Latency             *float64 `json:"latency,omitempty"`
	// UpstreamLatency/OverheadLatency mirror the logs table: request-level time
	// blocked on the upstream agent socket vs Bifrost's own cost, in ms. Only
	// request rows carry them; nil means unmeasured.
	UpstreamLatency   *float64 `json:"upstream_latency,omitempty"`
	OverheadLatency   *float64 `json:"overhead_latency,omitempty"`
	OverheadBreakdown string   `gorm:"type:text" json:"-"` // Name-keyed JSON object, mirroring Log.OverheadBreakdown
	ContentType       *string  `gorm:"type:varchar(255)" json:"content_type,omitempty"`
	RawRequest        *string  `gorm:"type:text" json:"raw_request,omitempty"` // Base64 preserves binary transport bytes.
	RawResponse       *string  `gorm:"type:text" json:"raw_response,omitempty"`
	RequestBody       *string  `gorm:"type:text" json:"request_body,omitempty"`
	ResponseBody      *string  `gorm:"type:text" json:"response_body,omitempty"`
	EventBody         *string  `gorm:"type:text" json:"event_body,omitempty"`
	ErrorDetails      string   `gorm:"type:text" json:"-"`
	PluginLogs        string   `gorm:"type:text" json:"plugin_logs,omitempty"`

	PayloadReference *string `gorm:"type:varchar(1024)" json:"payload_reference,omitempty"`
	HasObject        bool    `gorm:"default:false" json:"has_object"`
	ObjectStoreID    *string `gorm:"type:varchar(64)" json:"-"` // Which configured object store holds the payload; nil means the local one
	ContentHidden    bool    `gorm:"default:false" json:"-"`

	ErrorDetailsParsed      *schemas.BifrostError `gorm:"-" json:"error_details,omitempty"`
	OverheadBreakdownParsed []OverheadBucket      `gorm:"-" json:"overhead_breakdown,omitempty"`
	TeamIDsParsed           []string              `gorm:"-" json:"team_ids,omitempty"`
	TeamNamesParsed         []string              `gorm:"-" json:"team_names,omitempty"`
	CustomerIDsParsed       []string              `gorm:"-" json:"customer_ids,omitempty"`
	CustomerNamesParsed     []string              `gorm:"-" json:"customer_names,omitempty"`
	BusinessUnitIDsParsed   []string              `gorm:"-" json:"business_unit_ids,omitempty"`
	BusinessUnitNamesParsed []string              `gorm:"-" json:"business_unit_names,omitempty"`
	EntityIDsParsed         []string              `gorm:"-" json:"entity_ids,omitempty"`
	BudgetIDsParsed         []string              `gorm:"-" json:"budget_ids,omitempty"`
	RateLimitIDsParsed      []string              `gorm:"-" json:"rate_limit_ids,omitempty"`
}

func (AgentLog) TableName() string { return "agent_logs" }

func (l *AgentLog) BeforeCreate(_ *gorm.DB) error {
	// The database assigns inc_number. A number left on the entry by an insert that rolled back would be
	// written as is on a retry, below a usage cut that may have passed it, so it is never sent.
	l.IncNumber = nil
	if l.Timestamp.IsZero() {
		l.Timestamp = time.Now().UTC()
	}
	return l.SerializeFields()
}

func (l *AgentLog) AfterFind(_ *gorm.DB) error {
	return l.DeserializeFields()
}

func (l *AgentLog) SerializeFields() error {
	for _, field := range []struct {
		parsed []string
		stored **string
	}{
		{l.TeamIDsParsed, &l.TeamIDs}, {l.TeamNamesParsed, &l.TeamNames},
		{l.CustomerIDsParsed, &l.CustomerIDs}, {l.CustomerNamesParsed, &l.CustomerNames},
		{l.BusinessUnitIDsParsed, &l.BusinessUnitIDs}, {l.BusinessUnitNamesParsed, &l.BusinessUnitNames},
		{l.EntityIDsParsed, &l.EntityIDs},
		{l.BudgetIDsParsed, &l.BudgetIDs}, {l.RateLimitIDsParsed, &l.RateLimitIDs},
	} {
		if len(field.parsed) == 0 {
			continue
		}
		data, err := sonic.Marshal(field.parsed)
		if err != nil {
			return fmt.Errorf("failed to serialize A2A governance attribution: %w", err)
		}
		value := string(data)
		*field.stored = &value
	}
	if len(l.OverheadBreakdownParsed) > 0 {
		data, err := marshalOverheadBreakdown(l.OverheadBreakdownParsed)
		if err != nil {
			return fmt.Errorf("failed to serialize A2A overhead breakdown: %w", err)
		}
		l.OverheadBreakdown = data
	} else {
		l.OverheadBreakdown = ""
	}
	if l.ErrorDetailsParsed == nil {
		return nil
	}
	data, err := sonic.Marshal(l.ErrorDetailsParsed)
	if err != nil {
		return fmt.Errorf("failed to serialize A2A error details: %w", err)
	}
	l.ErrorDetails = string(data)
	return nil
}

func (l *AgentLog) DeserializeFields() error {
	for _, field := range []struct {
		stored *string
		parsed *[]string
	}{
		{l.TeamIDs, &l.TeamIDsParsed}, {l.TeamNames, &l.TeamNamesParsed},
		{l.CustomerIDs, &l.CustomerIDsParsed}, {l.CustomerNames, &l.CustomerNamesParsed},
		{l.BusinessUnitIDs, &l.BusinessUnitIDsParsed}, {l.BusinessUnitNames, &l.BusinessUnitNamesParsed},
		{l.EntityIDs, &l.EntityIDsParsed},
		{l.BudgetIDs, &l.BudgetIDsParsed}, {l.RateLimitIDs, &l.RateLimitIDsParsed},
	} {
		if field.stored == nil || *field.stored == "" {
			continue
		}
		if err := sonic.Unmarshal([]byte(*field.stored), field.parsed); err != nil {
			*field.parsed = nil
		}
	}
	if overheadBreakdownForm(l.OverheadBreakdown) == '{' {
		l.OverheadBreakdownParsed = decodeOverheadObject(l.OverheadBreakdown)
	} else {
		l.OverheadBreakdownParsed = nil
	}
	if l.ErrorDetails == "" {
		l.ErrorDetailsParsed = nil
		return nil
	}
	var details schemas.BifrostError
	if err := sonic.Unmarshal([]byte(l.ErrorDetails), &details); err != nil {
		l.ErrorDetailsParsed = nil
		return nil
	}
	l.ErrorDetailsParsed = &details
	return nil
}

// MCPToolLog represents a log entry for MCP tool executions
// This is separate from the main Log table since MCP tool calls have different fields
type MCPToolLog struct {
	// Governance names are snapshots recorded beside their IDs at ingestion, the
	// way the logs table records them. They are what the entity was called when
	// the call was made, so a later rename or deletion leaves the row readable.
	UserName         *string `gorm:"type:varchar(255)" json:"user_name,omitempty"`
	UserEmail        *string `gorm:"type:varchar(255)" json:"user_email,omitempty"`
	TeamName         *string `gorm:"type:varchar(255)" json:"team_name,omitempty"`
	CustomerName     *string `gorm:"type:varchar(255)" json:"customer_name,omitempty"`
	BusinessUnitName *string `gorm:"type:varchar(255)" json:"business_unit_name,omitempty"`

	// Multi-valued attribution, mirroring the logs table. Each names column is
	// index-aligned with its ids column — names[i] names ids[i] — which is what
	// lets a reader filter the two together; they are always written as a pair.
	// Budgets and rate limits are ids only here, as they are on logs: neither
	// carries a display name.
	TeamIDs           *string `gorm:"type:text" json:"-"` // JSON serialized []string
	TeamNames         *string `gorm:"type:text" json:"-"` // JSON serialized []string
	CustomerIDs       *string `gorm:"type:text" json:"-"` // JSON serialized []string
	CustomerNames     *string `gorm:"type:text" json:"-"` // JSON serialized []string
	BusinessUnitIDs   *string `gorm:"type:text" json:"-"` // JSON serialized []string
	BusinessUnitNames *string `gorm:"type:text" json:"-"` // JSON serialized []string
	EntityIDs         *string `gorm:"type:text" json:"-"` // JSON []string of "<entity_type>:<id>"
	BudgetIDs         *string `gorm:"type:text" json:"-"` // JSON serialized []string
	RateLimitIDs      *string `gorm:"type:text" json:"-"` // JSON serialized []string

	ID                 string    `gorm:"primaryKey;type:varchar(255)" json:"id"`
	IncNumber          *int64    `gorm:"column:inc_number;default:(-);<-:create" json:"inc_number,omitempty"`                                       // Insert-order number from the table's own sequence on PostgreSQL; NULL on rows from before the column existed
	RequestID          string    `gorm:"type:varchar(255);column:request_id;index:idx_mcp_logs_request_id" json:"request_id,omitempty"`             // The original request ID from context
	LLMRequestID       *string   `gorm:"type:varchar(255);column:llm_request_id;index:idx_mcp_logs_llm_request_id" json:"llm_request_id,omitempty"` // Links to the LLM request that triggered this tool call
	SessionID          *string   `gorm:"type:varchar(255);index:idx_mcp_logs_session_id,where:session_id IS NOT NULL" json:"session_id,omitempty"`
	AgentCorrelationID *string   `gorm:"type:varchar(255);index:idx_mcp_logs_agent_correlation_id,where:agent_correlation_id IS NOT NULL" json:"agent_correlation_id,omitempty"`
	RoundTripID        *string   `gorm:"type:varchar(64);index:idx_mcp_logs_round_trip_id,where:round_trip_id IS NOT NULL" json:"round_trip_id,omitempty"` // Shared by every round of one gateway tool call that asked its caller for input
	Timestamp          time.Time `gorm:"index;index:idx_mcp_logs_vk_ts,priority:2;index:idx_mcp_logs_user_ts,priority:2;index:idx_mcp_logs_team_ts,priority:2;not null" json:"timestamp"`
	ToolName           string    `gorm:"type:varchar(255);index:idx_mcp_logs_tool_name;not null" json:"tool_name"`
	ServerLabel        string    `gorm:"type:varchar(255);index:idx_mcp_logs_server_label" json:"server_label,omitempty"` // MCP server that provided the tool
	VirtualKeyID       *string   `gorm:"type:varchar(255);index:idx_mcp_logs_vk_ts,priority:1" json:"virtual_key_id"`     // (virtual_key_id, timestamp) composite; replaces idx_mcp_logs_virtual_key_id
	VirtualKeyName     *string   `gorm:"type:varchar(255)" json:"virtual_key_name"`
	UserID             *string   `gorm:"type:varchar(255);index:idx_mcp_logs_user_ts,priority:1" json:"user_id"` // (user_id, timestamp) composite; replaces idx_mcp_logs_user_id
	TeamID             *string   `gorm:"type:varchar(255);index:idx_mcp_logs_team_ts,priority:1" json:"team_id"` // (team_id, timestamp) composite; replaces idx_mcp_logs_team_id
	CustomerID         *string   `gorm:"type:varchar(255);index:idx_mcp_logs_customer_id" json:"customer_id"`
	BusinessUnitID     *string   `gorm:"type:varchar(255);index:idx_mcp_logs_business_unit_id" json:"business_unit_id"`
	ProjectID          *string   `gorm:"type:varchar(255);index:idx_mcp_logs_project_id" json:"project_id"`
	ProjectName        *string   `gorm:"type:varchar(255)" json:"project_name"`
	UserAgent          *string   `gorm:"type:varchar(512);index:idx_mcp_logs_user_agent" json:"user_agent,omitempty"` // Raw HTTP User-Agent of the calling client
	App                *string   `gorm:"type:varchar(128);index:idx_mcp_logs_app" json:"app,omitempty"`               // Backend-detected client app derived from user_agent
	ClientIP           *string   `gorm:"type:varchar(45)" json:"client_ip,omitempty"`                                 // Caller IP: leftmost X-Forwarded-For, else X-Real-IP, else the TCP peer
	Arguments          string    `gorm:"type:text" json:"-"`                                                          // JSON serialized tool arguments
	Result             string    `gorm:"type:text" json:"-"`                                                          // JSON serialized tool result
	ErrorDetails       string    `gorm:"type:text" json:"-"`                                                          // JSON serialized *schemas.BifrostError
	Latency            *float64  `gorm:"index:idx_mcp_logs_latency" json:"latency,omitempty"`                         // Execution time in milliseconds
	Cost               *float64  `gorm:"index:idx_mcp_logs_cost" json:"cost,omitempty"`                               // Cost in dollars (per execution cost)
	Status             string    `gorm:"type:varchar(50);index:idx_mcp_logs_status;not null" json:"status"`           // "processing", "success", or "error"
	Metadata           string    `gorm:"type:text" json:"-"`                                                          // JSON serialized map[string]interface{}
	PluginLogs         string    `gorm:"type:text" json:"plugin_logs,omitempty"`                                      // JSON serialized plugin logs grouped by plugin name
	HasObject          bool      `gorm:"default:false" json:"-"`                                                      // True when payload is stored in object storage
	ObjectStoreID      *string   `gorm:"type:varchar(64)" json:"-"`                                                   // Which configured object store holds the payload; nil means the local one
	CreatedAt          time.Time `gorm:"index;not null" json:"created_at"`

	RedactionData          *schemas.RedactionData        `gorm:"-" json:"-"`                           // Transient guardrail redaction data consumed by enterprise logstore wrappers
	RedactionMapping       string                        `gorm:"type:text" json:"-"`                   // Reversible redaction mapping written by enterprise logstore wrappers; deleted with the row
	RevealRedactionMapping *schemas.RedactionMapsByPhase `gorm:"-" json:"redaction_mapping,omitempty"` // Virtual field populated only on permitted MCP log-detail reads
	ContentWithheld        bool                          `gorm:"-" json:"content_withheld,omitempty"`  // Virtual: set when the caller may not view log content, so arguments and results were stripped

	// Endpoint-agent context. These are populated for tool calls observed on a
	// developer machine by the Bifrost Edge agent (rather than proxied by the
	// gateway). Source distinguishes the origin: empty/null for gateway-proxied
	// calls, "endpoint" for agent-observed MCP calls, "native" for harness tools.
	DeviceID *string `gorm:"type:varchar(255);index:idx_mcp_logs_device_id" json:"device_id,omitempty"`
	AppKey   *string `gorm:"type:varchar(64)" json:"app_key,omitempty"` // Canonical policy key of the detected client app (schemas.AppKeyFromName), e.g. "claude-code"; a slug like App, not a secret or credential
	Decision *string `gorm:"type:varchar(16)" json:"decision,omitempty"`
	Source   *string `gorm:"type:varchar(16);index:idx_mcp_logs_source" json:"source,omitempty"`

	// Method is the MCP method for a prompt or resource read ("prompts/get", "resources/read"),
	// whose prompt name or resource URI is in ToolName; nil for a tool call.
	Method *string `gorm:"type:varchar(32)" json:"method,omitempty"`

	// Virtual fields for JSON output - populated when needed
	TeamIDsParsed           []string                `gorm:"-" json:"team_ids,omitempty"`
	TeamNamesParsed         []string                `gorm:"-" json:"team_names,omitempty"`
	CustomerIDsParsed       []string                `gorm:"-" json:"customer_ids,omitempty"`
	CustomerNamesParsed     []string                `gorm:"-" json:"customer_names,omitempty"`
	BusinessUnitIDsParsed   []string                `gorm:"-" json:"business_unit_ids,omitempty"`
	BusinessUnitNamesParsed []string                `gorm:"-" json:"business_unit_names,omitempty"`
	EntityIDsParsed         []string                `gorm:"-" json:"entity_ids,omitempty"`
	BudgetIDsParsed         []string                `gorm:"-" json:"budget_ids,omitempty"`
	RateLimitIDsParsed      []string                `gorm:"-" json:"rate_limit_ids,omitempty"`
	ArgumentsParsed         interface{}             `gorm:"-" json:"arguments,omitempty"`
	ResultParsed            interface{}             `gorm:"-" json:"result,omitempty"`
	ErrorDetailsParsed      *schemas.BifrostError   `gorm:"-" json:"error_details,omitempty"`
	MetadataParsed          map[string]interface{}  `gorm:"-" json:"metadata,omitempty"`
	VirtualKey              *tables.TableVirtualKey `gorm:"-" json:"virtual_key,omitempty"`
}

// TableName sets the table name for GORM
func (MCPToolLog) TableName() string {
	return "mcp_tool_logs"
}

// BeforeCreate GORM hook to set created_at and serialize JSON fields
func (l *MCPToolLog) BeforeCreate(tx *gorm.DB) error {
	// The database assigns inc_number. A number left on the entry by an insert that rolled back would be
	// written as is on a retry, below a usage cut that may have passed it, so it is never sent.
	l.IncNumber = nil
	if l.CreatedAt.IsZero() {
		l.CreatedAt = time.Now().UTC()
	}
	if l.Timestamp.IsZero() {
		l.Timestamp = time.Now().UTC()
	}
	return l.SerializeFields()
}

// AfterFind GORM hook to deserialize JSON fields
func (l *MCPToolLog) AfterFind(tx *gorm.DB) error {
	return l.DeserializeFields()
}

// SerializeFields converts Go structs to JSON strings for storage
func (l *MCPToolLog) SerializeFields() error {
	// Multi-valued attribution. Each ids/names pair is written together so the
	// two stay index-aligned on the row.
	if len(l.TeamIDsParsed) > 0 {
		data, err := sonic.Marshal(l.TeamIDsParsed)
		if err != nil {
			return err
		}
		value := string(data)
		l.TeamIDs = &value
	}
	if len(l.TeamNamesParsed) > 0 {
		data, err := sonic.Marshal(l.TeamNamesParsed)
		if err != nil {
			return err
		}
		value := string(data)
		l.TeamNames = &value
	}
	if len(l.CustomerIDsParsed) > 0 {
		data, err := sonic.Marshal(l.CustomerIDsParsed)
		if err != nil {
			return err
		}
		value := string(data)
		l.CustomerIDs = &value
	}
	if len(l.CustomerNamesParsed) > 0 {
		data, err := sonic.Marshal(l.CustomerNamesParsed)
		if err != nil {
			return err
		}
		value := string(data)
		l.CustomerNames = &value
	}
	if len(l.BusinessUnitIDsParsed) > 0 {
		data, err := sonic.Marshal(l.BusinessUnitIDsParsed)
		if err != nil {
			return err
		}
		value := string(data)
		l.BusinessUnitIDs = &value
	}
	if len(l.BusinessUnitNamesParsed) > 0 {
		data, err := sonic.Marshal(l.BusinessUnitNamesParsed)
		if err != nil {
			return err
		}
		value := string(data)
		l.BusinessUnitNames = &value
	}
	if len(l.EntityIDsParsed) > 0 {
		data, err := sonic.Marshal(l.EntityIDsParsed)
		if err != nil {
			return err
		}
		value := string(data)
		l.EntityIDs = &value
	}
	if len(l.BudgetIDsParsed) > 0 {
		data, err := sonic.Marshal(l.BudgetIDsParsed)
		if err != nil {
			return err
		}
		value := string(data)
		l.BudgetIDs = &value
	}
	if len(l.RateLimitIDsParsed) > 0 {
		data, err := sonic.Marshal(l.RateLimitIDsParsed)
		if err != nil {
			return err
		}
		value := string(data)
		l.RateLimitIDs = &value
	}

	if l.ArgumentsParsed != nil {
		if data, err := sonic.Marshal(l.ArgumentsParsed); err != nil {
			return err
		} else {
			l.Arguments = string(data)
		}
	}

	if l.ResultParsed != nil {
		if data, err := sonic.Marshal(l.ResultParsed); err != nil {
			return err
		} else {
			l.Result = string(data)
		}
	}

	if l.ErrorDetailsParsed != nil {
		if data, err := sonic.Marshal(l.ErrorDetailsParsed); err != nil {
			return err
		} else {
			l.ErrorDetails = string(data)
		}
	}

	if l.MetadataParsed != nil {
		data, err := sonic.Marshal(l.MetadataParsed)
		if err != nil {
			// Metadata is supplementary — null it out rather than aborting the log write.
			l.Metadata = ""
			l.MetadataParsed = nil
		} else {
			l.Metadata = string(data)
		}
	}

	return nil
}

// DeserializeFields converts JSON strings back to Go structs
func (l *MCPToolLog) DeserializeFields() error {
	if l.TeamIDs != nil && *l.TeamIDs != "" {
		if err := sonic.Unmarshal([]byte(*l.TeamIDs), &l.TeamIDsParsed); err != nil {
			l.TeamIDsParsed = nil
		}
	}
	if l.TeamNames != nil && *l.TeamNames != "" {
		if err := sonic.Unmarshal([]byte(*l.TeamNames), &l.TeamNamesParsed); err != nil {
			l.TeamNamesParsed = nil
		}
	}
	if l.CustomerIDs != nil && *l.CustomerIDs != "" {
		if err := sonic.Unmarshal([]byte(*l.CustomerIDs), &l.CustomerIDsParsed); err != nil {
			l.CustomerIDsParsed = nil
		}
	}
	if l.CustomerNames != nil && *l.CustomerNames != "" {
		if err := sonic.Unmarshal([]byte(*l.CustomerNames), &l.CustomerNamesParsed); err != nil {
			l.CustomerNamesParsed = nil
		}
	}
	if l.BusinessUnitIDs != nil && *l.BusinessUnitIDs != "" {
		if err := sonic.Unmarshal([]byte(*l.BusinessUnitIDs), &l.BusinessUnitIDsParsed); err != nil {
			l.BusinessUnitIDsParsed = nil
		}
	}
	if l.BusinessUnitNames != nil && *l.BusinessUnitNames != "" {
		if err := sonic.Unmarshal([]byte(*l.BusinessUnitNames), &l.BusinessUnitNamesParsed); err != nil {
			l.BusinessUnitNamesParsed = nil
		}
	}
	if l.EntityIDs != nil && *l.EntityIDs != "" {
		if err := sonic.Unmarshal([]byte(*l.EntityIDs), &l.EntityIDsParsed); err != nil {
			l.EntityIDsParsed = nil
		}
	}
	if l.BudgetIDs != nil && *l.BudgetIDs != "" {
		if err := sonic.Unmarshal([]byte(*l.BudgetIDs), &l.BudgetIDsParsed); err != nil {
			l.BudgetIDsParsed = nil
		}
	}
	if l.RateLimitIDs != nil && *l.RateLimitIDs != "" {
		if err := sonic.Unmarshal([]byte(*l.RateLimitIDs), &l.RateLimitIDsParsed); err != nil {
			l.RateLimitIDsParsed = nil
		}
	}

	if l.Arguments != "" {
		if err := sonic.Unmarshal([]byte(l.Arguments), &l.ArgumentsParsed); err != nil {
			l.ArgumentsParsed = nil
		}
	}

	if l.Result != "" {
		if err := sonic.Unmarshal([]byte(l.Result), &l.ResultParsed); err != nil {
			l.ResultParsed = nil
		}
	}

	if l.ErrorDetails != "" {
		if err := sonic.Unmarshal([]byte(l.ErrorDetails), &l.ErrorDetailsParsed); err != nil {
			l.ErrorDetailsParsed = nil
		}
	}

	if l.Metadata != "" {
		if err := sonic.Unmarshal([]byte(l.Metadata), &l.MetadataParsed); err != nil {
			l.MetadataParsed = nil
		}
	}

	return nil
}

// AsyncJob represents an asynchronous job record in the database.
// Jobs are created when requests are submitted to async endpoints and
// updated when the background operation completes or fails.
type AsyncJob struct {
	ID           string                 `gorm:"primaryKey;type:varchar(255)" json:"id"`
	Status       schemas.AsyncJobStatus `gorm:"type:varchar(50);index:idx_async_jobs_status;not null" json:"status"`
	RequestID    string                 `gorm:"type:varchar(255)" json:"request_id,omitempty"`
	RequestType  schemas.RequestType    `gorm:"type:varchar(50);index:idx_async_jobs_request_type;not null" json:"request_type"`
	Response     string                 `gorm:"type:text" json:"response"`
	StatusCode   int                    `gorm:"default:0" json:"status_code,omitempty"`
	Error        string                 `gorm:"type:text" json:"error,omitempty"`
	VirtualKeyID *string                `gorm:"type:varchar(255);index:idx_async_jobs_vk_id" json:"virtual_key_id,omitempty"`
	// WebhookEndpointID references the webhook endpoint to notify when this
	// job reaches a terminal state, when one was requested at submit time.
	WebhookEndpointID *string    `gorm:"type:varchar(36)" json:"webhook_endpoint_id,omitempty"`
	ResultTTL         int        `gorm:"default:3600" json:"-"` // TTL in seconds, used to calculate ExpiresAt on completion
	ExpiresAt         *time.Time `gorm:"index:idx_async_jobs_expires_at" json:"expires_at,omitempty"`
	CreatedAt         time.Time  `gorm:"index;not null" json:"created_at"`
	CompletedAt       *time.Time `json:"completed_at,omitempty"`
}

// TableName sets the table name for GORM
func (AsyncJob) TableName() string {
	return "async_jobs"
}

// ToResponse converts an AsyncJob database record to an AsyncJobResponse for JSON output.
func (j *AsyncJob) ToResponse() *schemas.AsyncJobResponse {
	resp := &schemas.AsyncJobResponse{
		ID:          j.ID,
		RequestID:   j.RequestID,
		Status:      j.Status,
		ExpiresAt:   j.ExpiresAt,
		CreatedAt:   j.CreatedAt,
		CompletedAt: j.CompletedAt,
		StatusCode:  j.StatusCode,
	}

	if j.Response != "" {
		switch j.RequestType {
		case schemas.ResponsesRequest, schemas.ResponsesStreamRequest:
			var result schemas.BifrostResponsesResponse
			if err := sonic.Unmarshal([]byte(j.Response), &result); err == nil {
				resp.Result = &result
			}
		case schemas.ChatCompletionRequest, schemas.ChatCompletionStreamRequest:
			var result schemas.BifrostChatResponse
			data := []byte(j.Response)
			if err := sonic.Unmarshal(data, &result); err == nil {
				result.Usage.PreserveTokenCountZeros(data, "usage.prompt_tokens", "usage.completion_tokens")
				resp.Result = &result
			}
		case schemas.TextCompletionRequest, schemas.TextCompletionStreamRequest:
			var result schemas.BifrostTextCompletionResponse
			data := []byte(j.Response)
			if err := sonic.Unmarshal(data, &result); err == nil {
				result.Usage.PreserveTokenCountZeros(data, "usage.prompt_tokens", "usage.completion_tokens")
				resp.Result = &result
			}
		case schemas.EmbeddingRequest:
			var result schemas.BifrostEmbeddingResponse
			if err := sonic.Unmarshal([]byte(j.Response), &result); err == nil {
				resp.Result = &result
			}
		case schemas.SpeechRequest, schemas.SpeechStreamRequest:
			var result schemas.BifrostSpeechResponse
			if err := sonic.Unmarshal([]byte(j.Response), &result); err == nil {
				resp.Result = &result
			}
		case schemas.TranscriptionRequest, schemas.TranscriptionStreamRequest:
			var result schemas.BifrostTranscriptionResponse
			if err := sonic.Unmarshal([]byte(j.Response), &result); err == nil {
				resp.Result = &result
			}
		case schemas.ImageGenerationRequest, schemas.ImageGenerationStreamRequest:
			var result schemas.BifrostImageGenerationResponse
			if err := sonic.Unmarshal([]byte(j.Response), &result); err == nil {
				resp.Result = &result
			}
		case schemas.ImageEditRequest, schemas.ImageEditStreamRequest:
			var result schemas.BifrostImageGenerationResponse
			if err := sonic.Unmarshal([]byte(j.Response), &result); err == nil {
				resp.Result = &result
			}
		case schemas.ImageVariationRequest:
			var result schemas.BifrostImageGenerationResponse
			if err := sonic.Unmarshal([]byte(j.Response), &result); err == nil {
				resp.Result = &result
			}
		case schemas.CountTokensRequest:
			var result schemas.BifrostCountTokensResponse
			if err := sonic.Unmarshal([]byte(j.Response), &result); err == nil {
				resp.Result = &result
			}
		default:
			var result interface{}
			if err := sonic.Unmarshal([]byte(j.Response), &result); err == nil {
				resp.Result = result
			}
		}
		// Should never happen, but just in case
		if resp.Result == nil {
			var raw interface{}
			if err := sonic.Unmarshal([]byte(j.Response), &raw); err == nil {
				resp.Result = raw
			}
		}
	}

	if j.Error != "" {
		var bifrostErr schemas.BifrostError
		if err := sonic.Unmarshal([]byte(j.Error), &bifrostErr); err == nil {
			resp.Error = &bifrostErr
		}
	}

	return resp
}

// WebhookDeliveryOutcome classifies the result of one webhook delivery attempt.
type WebhookDeliveryOutcome string

const (
	// WebhookDeliveryOutcomeDelivered means the receiver acknowledged with a 2xx.
	WebhookDeliveryOutcomeDelivered WebhookDeliveryOutcome = "delivered"
	// WebhookDeliveryOutcomeRetryableFailure means the attempt failed but the
	// delivery has retries left.
	WebhookDeliveryOutcomeRetryableFailure WebhookDeliveryOutcome = "retryable_failure"
	// WebhookDeliveryOutcomePermanentFailure means the receiver rejected the
	// delivery with a non-retryable status; no further attempts are made.
	WebhookDeliveryOutcomePermanentFailure WebhookDeliveryOutcome = "permanent_failure"
	// WebhookDeliveryOutcomeExhausted means the final allowed attempt failed.
	WebhookDeliveryOutcomeExhausted WebhookDeliveryOutcome = "exhausted"
)

// Value implements driver.Valuer so database drivers that append typed column
// values (e.g. clickhouse-go batch inserts) can serialize the type.
func (o WebhookDeliveryOutcome) Value() (driver.Value, error) {
	return string(o), nil
}

// WebhookDelivery records one webhook delivery attempt. Rows are insert-only
// — every attempt appends a new record and existing rows are never updated —
// and carry delivery metadata only, never event payloads or receiver
// response bodies. WebhookID is the delivery's `webhook-id` wire header,
// shared by every attempt of the same delivery.
type WebhookDelivery struct {
	ID         string `gorm:"primaryKey;type:varchar(36)" json:"id"`
	WebhookID  string `gorm:"type:varchar(36);index:idx_webhook_deliveries_webhook_id;not null" json:"webhook_id"`
	EndpointID string `gorm:"type:varchar(36);index:idx_webhook_deliveries_endpoint_id;index:idx_webhook_deliveries_endpoint_created,priority:1;not null" json:"endpoint_id"`
	AsyncJobID string `gorm:"type:varchar(255);not null" json:"async_job_id"`
	// RequestID is the async job's inference request id — the same id the
	// LLM logs record — copied here at attempt time. Empty when the job row
	// expired before the attempt.
	RequestID  string                 `gorm:"type:varchar(255);index:idx_webhook_deliveries_request_id" json:"request_id,omitempty"`
	Event      tables.WebhookEvent    `gorm:"type:varchar(255);index:idx_webhook_deliveries_event;not null" json:"event"`
	AttemptNo  int                    `gorm:"not null;default:0" json:"attempt_no"`
	Outcome    WebhookDeliveryOutcome `gorm:"type:varchar(50);index:idx_webhook_deliveries_outcome;not null" json:"outcome"`
	StatusCode int                    `gorm:"default:0" json:"status_code,omitempty"`
	Error      string                 `gorm:"type:text" json:"error,omitempty"`
	CreatedAt  time.Time              `gorm:"index:idx_webhook_deliveries_created_at;index:idx_webhook_deliveries_endpoint_created,priority:2,sort:desc;not null" json:"created_at"`
	ExpiresAt  *time.Time             `gorm:"index:idx_webhook_deliveries_expires_at" json:"expires_at,omitempty"`
}

// TableName sets the table name for GORM
func (WebhookDelivery) TableName() string {
	return "webhook_deliveries"
}

// WebhookDeliverySearchResult represents one page of webhook delivery history.
type WebhookDeliverySearchResult struct {
	Deliveries []WebhookDelivery `json:"deliveries"`
	Pagination PaginationOptions `json:"pagination"`
}

// Webhook delivery status classes, used to filter by response band without the
// caller having to enumerate individual status codes. StatusClassNone matches
// attempts where no response arrived at all (a zero status code).
const (
	WebhookDeliveryStatusClass2xx  = "2xx"
	WebhookDeliveryStatusClass4xx  = "4xx"
	WebhookDeliveryStatusClass5xx  = "5xx"
	WebhookDeliveryStatusClassNone = "none"
)

// WebhookDeliverySearchFilters represents the available filters for webhook
// delivery history searches. Every field is optional; a zero-valued struct
// matches all history. Slice fields are OR-ed within themselves and AND-ed
// against each other.
//
// Note the naming: DeliveryID is WebhookDelivery.WebhookID, the delivery-run id
// shared by every attempt of one delivery. EndpointIDs are the webhook
// endpoints those deliveries were addressed to.
type WebhookDeliverySearchFilters struct {
	EndpointIDs []string   `json:"endpoint_ids,omitempty"`
	Events      []string   `json:"events,omitempty"`
	Outcomes    []string   `json:"outcomes,omitempty"`
	StatusClass []string   `json:"status_class,omitempty"`
	RequestID   string     `json:"request_id,omitempty"`
	DeliveryID  string     `json:"delivery_id,omitempty"`
	StartTime   *time.Time `json:"start_time,omitempty"`
	EndTime     *time.Time `json:"end_time,omitempty"`
}

// MCPToolLogSearchFilters represents the available filters for MCP tool log searches
type MCPToolLogSearchFilters struct {
	UserIDs         []string `json:"user_ids,omitempty"`
	TeamIDs         []string `json:"team_ids,omitempty"`
	CustomerIDs     []string `json:"customer_ids,omitempty"`
	BusinessUnitIDs []string `json:"business_unit_ids,omitempty"`
	EntityIDs       []string `json:"entity_ids,omitempty"` // "<entity_type>:<id>" records the call must be attributed to, all of them
	ProjectIDs      []string `json:"project_ids,omitempty"`
	DeviceIDs       []string `json:"device_ids,omitempty"`

	ToolNames          []string   `json:"tool_names,omitempty"`
	ServerLabels       []string   `json:"server_labels,omitempty"`
	Status             []string   `json:"status,omitempty"`
	VirtualKeyIDs      []string   `json:"virtual_key_ids,omitempty"`
	LLMRequestIDs      []string   `json:"llm_request_ids,omitempty"`
	AgentNames         []string   `json:"agent_names,omitempty"`
	SessionID          string     `json:"session_id,omitempty"`
	AgentCorrelationID string     `json:"agent_correlation_id,omitempty"`
	RoundTripID        string     `json:"round_trip_id,omitempty"`
	Apps               []string   `json:"apps,omitempty"`        // Backend-detected client apps
	UserAgents         []string   `json:"user_agents,omitempty"` // Raw User-Agent strings; kept for compatibility/debug filtering
	StartTime          *time.Time `json:"start_time,omitempty"`
	EndTime            *time.Time `json:"end_time,omitempty"`
	MinLatency         *float64   `json:"min_latency,omitempty"`
	MaxLatency         *float64   `json:"max_latency,omitempty"`
	ContentSearch      string     `json:"content_search,omitempty"`
}

// MCPToolLogSearchResult represents the result of an MCP tool log search
type MCPToolLogSearchResult struct {
	Logs       []MCPToolLog      `json:"logs"`
	Pagination PaginationOptions `json:"pagination"`
	HasLogs    bool              `json:"has_logs"`
}

// MCPToolLogStats represents statistics for MCP tool log searches
type MCPToolLogStats struct {
	TotalExecutions int64   `json:"total_executions"`
	SuccessCount    int64   `json:"success_count"`
	ErrorCount      int64   `json:"error_count"`
	CancelledCount  int64   `json:"cancelled_count"`
	SuccessRate     float64 `json:"success_rate"`    // percentage of finished calls that succeeded, cancelled ones counted, as on the LLM logs stats
	AverageLatency  float64 `json:"average_latency"` // milliseconds, over finished calls
	TotalCost       float64 `json:"total_cost"`      // Total cost in dollars
}

// BuildContentSummary creates a searchable text summary
func (l *Log) BuildContentSummary() string {
	var parts []string

	// Add embedding input text parts
	for _, item := range l.EmbeddingInputParsed {
		for _, part := range item.Content {
			if part.Type == schemas.EmbeddingContentPartTypeText && part.Text != nil && *part.Text != "" {
				parts = append(parts, *part.Text)
			}
		}
	}

	// Add input messages
	for _, msg := range l.InputHistoryParsed {
		if msg.Content != nil {
			// Access content through the Content field
			if msg.Content.ContentStr != nil && *msg.Content.ContentStr != "" {
				parts = append(parts, *msg.Content.ContentStr)
			}
			// If content blocks exist, extract text from them
			if msg.Content.ContentBlocks != nil {
				for _, block := range msg.Content.ContentBlocks {
					if block.Text != nil && *block.Text != "" {
						parts = append(parts, *block.Text)
					}
				}
			}
		}
	}

	// Add responses input history
	if l.ResponsesInputHistoryParsed != nil {
		for _, msg := range l.ResponsesInputHistoryParsed {
			if msg.Content != nil {
				if msg.Content.ContentStr != nil && *msg.Content.ContentStr != "" {
					parts = append(parts, *msg.Content.ContentStr)
				}
				// If content blocks exist, extract text from them
				if msg.Content.ContentBlocks != nil {
					for _, block := range msg.Content.ContentBlocks {
						if block.Text != nil && *block.Text != "" {
							parts = append(parts, *block.Text)
						}
					}
				}
			}
			if msg.ResponsesReasoning != nil {
				for _, summary := range msg.ResponsesReasoning.Summary {
					parts = append(parts, summary.Text)
				}
			}
		}
	}

	// Add output message
	if l.OutputMessageParsed != nil {
		if l.OutputMessageParsed.Content != nil {
			if l.OutputMessageParsed.Content.ContentStr != nil && *l.OutputMessageParsed.Content.ContentStr != "" {
				parts = append(parts, *l.OutputMessageParsed.Content.ContentStr)
			}
			// If content blocks exist, extract text from them
			if l.OutputMessageParsed.Content.ContentBlocks != nil {
				for _, block := range l.OutputMessageParsed.Content.ContentBlocks {
					if block.Text != nil && *block.Text != "" {
						parts = append(parts, *block.Text)
					}
				}
			}
		}
	}

	// Add responses output content
	if l.ResponsesOutputParsed != nil {
		for _, msg := range l.ResponsesOutputParsed {
			if msg.Content != nil {
				if msg.Content.ContentStr != nil && *msg.Content.ContentStr != "" {
					parts = append(parts, *msg.Content.ContentStr)
				}
				// If content blocks exist, extract text from them
				if msg.Content.ContentBlocks != nil {
					for _, block := range msg.Content.ContentBlocks {
						if block.Text != nil && *block.Text != "" {
							parts = append(parts, *block.Text)
						}
					}
				}
			}
			if msg.ResponsesReasoning != nil {
				for _, summary := range msg.ResponsesReasoning.Summary {
					parts = append(parts, summary.Text)
				}
			}
		}
	}

	// Add rerank output content
	if l.RerankOutputParsed != nil {
		for _, result := range l.RerankOutputParsed {
			if result.Document != nil && result.Document.Text != "" {
				parts = append(parts, result.Document.Text)
			}
		}
	}

	// Add OCR output content
	if l.OCROutputParsed != nil {
		for _, page := range l.OCROutputParsed.Pages {
			if page.Markdown != "" {
				parts = append(parts, page.Markdown)
			}
		}
	}

	// Add speech input content
	if l.SpeechInputParsed != nil && l.SpeechInputParsed.Input != "" {
		parts = append(parts, l.SpeechInputParsed.Input)
	}

	// Add transcription output content
	if l.TranscriptionOutputParsed != nil && l.TranscriptionOutputParsed.Text != "" {
		parts = append(parts, l.TranscriptionOutputParsed.Text)
	}

	// Add image generation input prompt
	if l.ImageGenerationInputParsed != nil && l.ImageGenerationInputParsed.Prompt != "" {
		parts = append(parts, l.ImageGenerationInputParsed.Prompt)
	}

	// Add image edit input prompt
	if l.ImageEditInputParsed != nil && l.ImageEditInputParsed.Prompt != "" {
		parts = append(parts, l.ImageEditInputParsed.Prompt)
	}

	// Add video generation input prompt
	if l.VideoGenerationInputParsed != nil && l.VideoGenerationInputParsed.Prompt != "" {
		parts = append(parts, l.VideoGenerationInputParsed.Prompt)
	}

	// Add video edit input prompt
	if l.VideoEditInputParsed != nil && l.VideoEditInputParsed.Prompt != "" {
		parts = append(parts, l.VideoEditInputParsed.Prompt)
	}

	// Add error details
	if l.ErrorDetailsParsed != nil && l.ErrorDetailsParsed.Error != nil && l.ErrorDetailsParsed.Error.Message != "" {
		parts = append(parts, l.ErrorDetailsParsed.Error.Message)
	}

	return strings.Join(parts, " ")
}

// KeyPairResult represents an ID-Name pair returned from DISTINCT queries
type KeyPairResult struct {
	ID   string `gorm:"column:id"`
	Name string `gorm:"column:name"`
}

// HistogramBucket represents a single time bucket in the histogram
type HistogramBucket struct {
	Timestamp time.Time `json:"timestamp"`
	Count     int64     `json:"count"`
	Success   int64     `json:"success"`
	Error     int64     `json:"error"`
	Cancelled int64     `json:"cancelled"`
}

// HistogramResult represents the histogram query result
type HistogramResult struct {
	Buckets           []HistogramBucket `json:"buckets"`
	BucketSizeSeconds int64             `json:"bucket_size_seconds"`
}

// TokenHistogramBucket represents a single time bucket for token usage
type TokenHistogramBucket struct {
	Timestamp        time.Time `json:"timestamp"`
	PromptTokens     int64     `json:"prompt_tokens"`
	CompletionTokens int64     `json:"completion_tokens"`
	TotalTokens      int64     `json:"total_tokens"`
	CachedReadTokens int64     `json:"cached_read_tokens"`
}

// TokenHistogramResult represents the token histogram query result
type TokenHistogramResult struct {
	Buckets           []TokenHistogramBucket `json:"buckets"`
	BucketSizeSeconds int64                  `json:"bucket_size_seconds"`
}

// CostHistogramBucket represents a single time bucket for cost data
type CostHistogramBucket struct {
	Timestamp time.Time          `json:"timestamp"`
	TotalCost float64            `json:"total_cost"`
	ByModel   map[string]float64 `json:"by_model"`
}

// CostHistogramResult represents the cost histogram query result
type CostHistogramResult struct {
	Buckets           []CostHistogramBucket `json:"buckets"`
	BucketSizeSeconds int64                 `json:"bucket_size_seconds"`
	Models            []string              `json:"models"`
	// CanonicalModelNames maps a model key to the model name configured on the alias it resolved through.
	CanonicalModelNames map[string]string `json:"canonical_model_names,omitempty"`
}

// ModelUsageStats represents usage statistics for a single model
type ModelUsageStats struct {
	Total     int64 `json:"total"`
	Success   int64 `json:"success"`
	Error     int64 `json:"error"`
	Cancelled int64 `json:"cancelled"`
}

// ModelHistogramBucket represents a single time bucket for model usage
type ModelHistogramBucket struct {
	Timestamp time.Time                  `json:"timestamp"`
	ByModel   map[string]ModelUsageStats `json:"by_model"`
}

// ModelHistogramResult represents the model histogram query result
type ModelHistogramResult struct {
	Buckets           []ModelHistogramBucket `json:"buckets"`
	BucketSizeSeconds int64                  `json:"bucket_size_seconds"`
	Models            []string               `json:"models"`
	// CanonicalModelNames maps a model key to the model name configured on the alias it resolved through.
	CanonicalModelNames map[string]string `json:"canonical_model_names,omitempty"`
}

// LatencyHistogramBucket represents a single time bucket for latency data
type LatencyHistogramBucket struct {
	Timestamp     time.Time `json:"timestamp"`
	AvgLatency    float64   `json:"avg_latency"`
	P90Latency    float64   `json:"p90_latency"`
	P95Latency    float64   `json:"p95_latency"`
	P99Latency    float64   `json:"p99_latency"`
	AvgOverhead   float64   `json:"avg_overhead"`
	P90Overhead   float64   `json:"p90_overhead"`
	P95Overhead   float64   `json:"p95_overhead"`
	P99Overhead   float64   `json:"p99_overhead"`
	TotalRequests int64     `json:"total_requests"`
}

// LatencyHistogramResult represents the latency histogram query result
type LatencyHistogramResult struct {
	Buckets           []LatencyHistogramBucket `json:"buckets"`
	BucketSizeSeconds int64                    `json:"bucket_size_seconds"`
}

// Provider-level histogram types

// ProviderCostHistogramBucket represents a single time bucket for provider cost data
type ProviderCostHistogramBucket struct {
	Timestamp  time.Time          `json:"timestamp"`
	TotalCost  float64            `json:"total_cost"`
	ByProvider map[string]float64 `json:"by_provider"`
}

// ProviderCostHistogramResult represents the provider cost histogram query result
type ProviderCostHistogramResult struct {
	Buckets           []ProviderCostHistogramBucket `json:"buckets"`
	BucketSizeSeconds int64                         `json:"bucket_size_seconds"`
	Providers         []string                      `json:"providers"`
}

// ProviderTokenStats represents token statistics for a single provider
type ProviderTokenStats struct {
	PromptTokens     int64 `json:"prompt_tokens"`
	CompletionTokens int64 `json:"completion_tokens"`
	TotalTokens      int64 `json:"total_tokens"`
}

// ProviderTokenHistogramBucket represents a single time bucket for provider token data
type ProviderTokenHistogramBucket struct {
	Timestamp  time.Time                     `json:"timestamp"`
	ByProvider map[string]ProviderTokenStats `json:"by_provider"`
}

// ProviderTokenHistogramResult represents the provider token histogram query result
type ProviderTokenHistogramResult struct {
	Buckets           []ProviderTokenHistogramBucket `json:"buckets"`
	BucketSizeSeconds int64                          `json:"bucket_size_seconds"`
	Providers         []string                       `json:"providers"`
}

// ProviderLatencyStats represents latency statistics for a single provider
type ProviderLatencyStats struct {
	AvgLatency    float64 `json:"avg_latency"`
	P90Latency    float64 `json:"p90_latency"`
	P95Latency    float64 `json:"p95_latency"`
	P99Latency    float64 `json:"p99_latency"`
	TotalRequests int64   `json:"total_requests"`
}

// ProviderLatencyHistogramBucket represents a single time bucket for provider latency data
type ProviderLatencyHistogramBucket struct {
	Timestamp  time.Time                       `json:"timestamp"`
	ByProvider map[string]ProviderLatencyStats `json:"by_provider"`
}

// ProviderLatencyHistogramResult represents the provider latency histogram query result
type ProviderLatencyHistogramResult struct {
	Buckets           []ProviderLatencyHistogramBucket `json:"buckets"`
	BucketSizeSeconds int64                            `json:"bucket_size_seconds"`
	Providers         []string                         `json:"providers"`
}

// Throughput (tokens/sec) histogram types
//
// TokensPerSecond is an aggregate rate for the bucket: total completion tokens
// divided by total generation latency in seconds (SUM(completion_tokens) /
// (SUM(latency_ms)/1000)), computed over terminal rows with latency > 0. It is
// the "overall" throughput definition (not a mean of per-request rates), which
// keeps it uniformly computable across streaming and non-streaming requests.

// ThroughputHistogramBucket represents a single time bucket for token-generation throughput
type ThroughputHistogramBucket struct {
	Timestamp             time.Time `json:"timestamp"`
	TokensPerSecond       float64   `json:"tokens_per_second"`
	TotalCompletionTokens int64     `json:"total_completion_tokens"`
	TotalRequests         int64     `json:"total_requests"`
}

// ThroughputHistogramResult represents the throughput histogram query result
type ThroughputHistogramResult struct {
	Buckets           []ThroughputHistogramBucket `json:"buckets"`
	BucketSizeSeconds int64                       `json:"bucket_size_seconds"`
}

// ProviderThroughputStats represents throughput statistics for a single provider
type ProviderThroughputStats struct {
	TokensPerSecond       float64 `json:"tokens_per_second"`
	TotalCompletionTokens int64   `json:"total_completion_tokens"`
	TotalRequests         int64   `json:"total_requests"`
}

// ProviderThroughputHistogramBucket represents a single time bucket for provider throughput data
type ProviderThroughputHistogramBucket struct {
	Timestamp  time.Time                          `json:"timestamp"`
	ByProvider map[string]ProviderThroughputStats `json:"by_provider"`
}

// ProviderThroughputHistogramResult represents the provider throughput histogram query result
type ProviderThroughputHistogramResult struct {
	Buckets           []ProviderThroughputHistogramBucket `json:"buckets"`
	BucketSizeSeconds int64                               `json:"bucket_size_seconds"`
	Providers         []string                            `json:"providers"`
}

// HistogramDimension represents a column that can be used as a grouping dimension in histograms
type HistogramDimension string

const (
	DimensionProvider     HistogramDimension = "provider"
	DimensionTeam         HistogramDimension = "team_id"
	DimensionCustomer     HistogramDimension = "customer_id"
	DimensionUser         HistogramDimension = "user_id"
	DimensionBusinessUnit HistogramDimension = "business_unit_id"
	DimensionProject      HistogramDimension = "project_id"
	DimensionApp          HistogramDimension = "app"
	DimensionUserAgent    HistogramDimension = "user_agent"
)

// ValidHistogramDimensions is the set of allowed dimension values
var ValidHistogramDimensions = map[HistogramDimension]bool{
	DimensionProvider:     true,
	DimensionTeam:         true,
	DimensionCustomer:     true,
	DimensionUser:         true,
	DimensionBusinessUnit: true,
	DimensionProject:      true,
	DimensionApp:          true,
	DimensionUserAgent:    true,
}

// histogramDimensionColumn maps a validated dimension to its SQL column name.
// Query builders must use the returned literal, never string(dimension): the
// dimension value originates from a request query parameter, and returning a
// compile-time constant here is what keeps user input out of SQL text.
func histogramDimensionColumn(dimension HistogramDimension) (string, bool) {
	switch dimension {
	case DimensionProvider:
		return "provider", true
	case DimensionTeam:
		return "team_id", true
	case DimensionCustomer:
		return "customer_id", true
	case DimensionUser:
		return "user_id", true
	case DimensionBusinessUnit:
		return "business_unit_id", true
	case DimensionProject:
		return "project_id", true
	}
	return "", false
}

// Dimension-level histogram types (generic version of Provider histograms)

// DimensionCostHistogramBucket represents a single time bucket for dimension-grouped cost data
type DimensionCostHistogramBucket struct {
	Timestamp   time.Time          `json:"timestamp"`
	TotalCost   float64            `json:"total_cost"`
	ByDimension map[string]float64 `json:"by_dimension"`
}

// DimensionCostHistogramResult represents the dimension cost histogram query result
type DimensionCostHistogramResult struct {
	Buckets           []DimensionCostHistogramBucket `json:"buckets"`
	BucketSizeSeconds int64                          `json:"bucket_size_seconds"`
	Dimension         HistogramDimension             `json:"dimension"`
	DimensionValues   []string                       `json:"dimension_values"`
}

// DimensionTokenStats represents token statistics for a single dimension value
type DimensionTokenStats struct {
	PromptTokens     int64 `json:"prompt_tokens"`
	CompletionTokens int64 `json:"completion_tokens"`
	TotalTokens      int64 `json:"total_tokens"`
}

// DimensionTokenHistogramBucket represents a single time bucket for dimension-grouped token data
type DimensionTokenHistogramBucket struct {
	Timestamp   time.Time                      `json:"timestamp"`
	ByDimension map[string]DimensionTokenStats `json:"by_dimension"`
}

// DimensionTokenHistogramResult represents the dimension token histogram query result
type DimensionTokenHistogramResult struct {
	Buckets           []DimensionTokenHistogramBucket `json:"buckets"`
	BucketSizeSeconds int64                           `json:"bucket_size_seconds"`
	Dimension         HistogramDimension              `json:"dimension"`
	DimensionValues   []string                        `json:"dimension_values"`
}

// DimensionLatencyStats represents latency statistics for a single dimension value
type DimensionLatencyStats struct {
	AvgLatency    float64 `json:"avg_latency"`
	P90Latency    float64 `json:"p90_latency"`
	P95Latency    float64 `json:"p95_latency"`
	P99Latency    float64 `json:"p99_latency"`
	TotalRequests int64   `json:"total_requests"`
}

// DimensionLatencyHistogramBucket represents a single time bucket for dimension-grouped latency data
type DimensionLatencyHistogramBucket struct {
	Timestamp   time.Time                        `json:"timestamp"`
	ByDimension map[string]DimensionLatencyStats `json:"by_dimension"`
}

// DimensionLatencyHistogramResult represents the dimension latency histogram query result
type DimensionLatencyHistogramResult struct {
	Buckets           []DimensionLatencyHistogramBucket `json:"buckets"`
	BucketSizeSeconds int64                             `json:"bucket_size_seconds"`
	Dimension         HistogramDimension                `json:"dimension"`
	DimensionValues   []string                          `json:"dimension_values"`
}

// MCPHistogramBucket represents a single time bucket for MCP tool call volume
type MCPHistogramBucket struct {
	Timestamp time.Time `json:"timestamp"`
	Count     int64     `json:"count"`
	Success   int64     `json:"success"`
	Error     int64     `json:"error"`
	Cancelled int64     `json:"cancelled"` // calls the caller hung up on, as in the LLM logs histogram
}

// MCPHistogramResult represents the MCP tool call volume histogram query result
type MCPHistogramResult struct {
	Buckets           []MCPHistogramBucket `json:"buckets"`
	BucketSizeSeconds int64                `json:"bucket_size_seconds"`
}

// MCPCostHistogramBucket represents a single time bucket for MCP cost data
type MCPCostHistogramBucket struct {
	Timestamp time.Time `json:"timestamp"`
	TotalCost float64   `json:"total_cost"`
}

// MCPCostHistogramResult represents the MCP cost histogram query result
type MCPCostHistogramResult struct {
	Buckets           []MCPCostHistogramBucket `json:"buckets"`
	BucketSizeSeconds int64                    `json:"bucket_size_seconds"`
}

// MCPTopToolResult represents a single tool's aggregated stats
type MCPTopToolResult struct {
	ToolName string  `json:"tool_name"`
	Count    int64   `json:"count"`
	Cost     float64 `json:"cost"`
}

// MCPTopToolsResult represents the top N MCP tools by call count
type MCPTopToolsResult struct {
	Tools []MCPTopToolResult `json:"tools"`
}

// ModelRankingEntry represents aggregated stats for a single model over a time period.
type ModelRankingEntry struct {
	Model              string  `json:"model"`
	CanonicalModelName *string `json:"canonical_model_name,omitempty"`
	Provider           string  `json:"provider"`
	// Providers lists every provider in a ModelGroupByModel row, sorted; Provider is empty then.
	Providers     []string `json:"providers,omitempty"`
	TotalRequests int64    `json:"total_requests"`
	SuccessCount  int64    `json:"success_count"`
	SuccessRate   float64  `json:"success_rate"`
	TotalTokens   int64    `json:"total_tokens"`
	TotalCost     float64  `json:"total_cost"`
	// Per-category cost split; sums to TotalCost. AdditionalCost holds internal
	// sidecar costs with no input/output token category (guardrail, MCP).
	InputCost      float64 `json:"input_cost"`
	OutputCost     float64 `json:"output_cost"`
	AdditionalCost float64 `json:"additional_cost"`
	AvgLatency     float64 `json:"avg_latency"`
	// Throughput is aggregate token-generation rate (tokens/sec) for this model:
	// SUM(completion_tokens) / (SUM(latency_ms)/1000) over successful rows with
	// latency > 0 — the same definition as the throughput histogram.
	Throughput float64 `json:"throughput"`
}

// ModelRankingTrend represents the percentage change compared to the previous period.
// TokensTrend and CostTrend are nil when the previous period had none of that
// metric but this one does - there is no percentage to report, and 0 would
// claim the metric held steady.
type ModelRankingTrend struct {
	HasPreviousPeriod bool     `json:"has_previous_period"`
	RequestsTrend     float64  `json:"requests_trend"`
	TokensTrend       *float64 `json:"tokens_trend"`
	CostTrend         *float64 `json:"cost_trend"`
	LatencyTrend      float64  `json:"latency_trend"`
	ThroughputTrend   float64  `json:"throughput_trend"`
}

// ModelRankingWithTrend combines ranking entry with trend data.
type ModelRankingWithTrend struct {
	ModelRankingEntry
	Trend ModelRankingTrend `json:"trend"`
}

// ModelRankingResult is the response for the model rankings endpoint.
type ModelRankingResult struct {
	Rankings []ModelRankingWithTrend `json:"rankings"`
}

// UserRankingEntry represents a single user's usage statistics.
type UserRankingEntry struct {
	UserID        string  `json:"user_id"`
	TotalRequests int64   `json:"total_requests"`
	TotalTokens   int64   `json:"total_tokens"`
	TotalCost     float64 `json:"total_cost"`
}

// UserSpendEntry is one user's total cost inside a window.
type UserSpendEntry struct {
	UserID    string  `json:"user_id"`
	TotalCost float64 `json:"total_cost"`
}

// UserRankingTrend represents the percentage change compared to the previous period.
// TokensTrend and CostTrend follow ModelRankingTrend's nil convention.
type UserRankingTrend struct {
	HasPreviousPeriod bool     `json:"has_previous_period"`
	RequestsTrend     float64  `json:"requests_trend"`
	TokensTrend       *float64 `json:"tokens_trend"`
	CostTrend         *float64 `json:"cost_trend"`
}

// UserRankingWithTrend combines ranking entry with trend data.
type UserRankingWithTrend struct {
	UserRankingEntry
	Trend UserRankingTrend `json:"trend"`
}

// UserRankingResult is the response for the user rankings endpoint.
type UserRankingResult struct {
	Rankings []UserRankingWithTrend `json:"rankings"`
}

// RankingDimension is the column used for grouping in dimension rankings.
type RankingDimension string

const (
	RankingDimensionTeam         RankingDimension = "team"
	RankingDimensionCustomer     RankingDimension = "customer"
	RankingDimensionBusinessUnit RankingDimension = "business_unit"
	RankingDimensionProject      RankingDimension = "project"
	RankingDimensionUser         RankingDimension = "user"
	RankingDimensionVirtualKey   RankingDimension = "virtual_key"
	RankingDimensionApp          RankingDimension = "app"
	RankingDimensionUserAgent    RankingDimension = "user_agent"
	// The routing dimensions: which model router, provider key, alias or
	// complexity tier handled a request. Each has been filterable on the Logs page
	// for as long as it has existed and could be ranked by nothing, so "which
	// router takes the most traffic" had a filter to check one guess at a time and
	// no way to ask.
	RankingDimensionSelectedKey         RankingDimension = "selected_key"
	RankingDimensionAlias               RankingDimension = "alias"
	RankingDimensionComplexityTier      RankingDimension = "complexity_tier"
	RankingDimensionComplexityMechanism RankingDimension = "complexity_mechanism"
	RankingDimensionModelRouter         RankingDimension = "model_router"
	// Stored as a comma-separated list on the row, so one request can count
	// under several values (see commalistdimensions.go).
	RankingDimensionRoutingEngine RankingDimension = "routing_engine"
	RankingDimensionToolCallName  RankingDimension = "tool_call_name"
)

// ValidRankingDimensions is what the HTTP rankings endpoint accepts. The routing,
// JSON-field and comma-list dimensions are deliberately not in it: they are
// reachable through GetDimensionRankings for in-process callers, and adding one
// here is a change to the public API.
var ValidRankingDimensions = map[RankingDimension]bool{
	RankingDimensionTeam:         true,
	RankingDimensionCustomer:     true,
	RankingDimensionBusinessUnit: true,
	RankingDimensionProject:      true,
	RankingDimensionUser:         true,
	RankingDimensionVirtualKey:   true,
	RankingDimensionApp:          true,
	RankingDimensionUserAgent:    true,
	// The Model Routers page counts each router's requests with it.
	RankingDimensionModelRouter: true,
	// A router's page splits its requests by tier, filtered to that router.
	RankingDimensionComplexityTier: true,
}

type dimensionColumnDef struct {
	IDCol   string
	NameCol string
	// RawOnly marks a dimension whose column the hourly matview does not carry.
	RawOnly bool
}

var dimensionColumns = map[RankingDimension]dimensionColumnDef{
	RankingDimensionTeam:         {IDCol: "team_id", NameCol: "team_name"},
	RankingDimensionCustomer:     {IDCol: "customer_id", NameCol: "customer_name"},
	RankingDimensionBusinessUnit: {IDCol: "business_unit_id", NameCol: "business_unit_name"},
	RankingDimensionProject:      {IDCol: "project_id", NameCol: "project_name"},
	RankingDimensionUser:         {IDCol: "user_id", NameCol: "user_name"},
	RankingDimensionVirtualKey:   {IDCol: "virtual_key_id", NameCol: "virtual_key_name"},
	RankingDimensionApp:          {IDCol: "app", NameCol: "app"},
	RankingDimensionUserAgent:    {IDCol: "user_agent", NameCol: "user_agent"},
	RankingDimensionModelRouter:  {IDCol: ModelRouterOrRuleID, NameCol: ModelRouterOrRuleName}, // see ModelRouterOrRuleID
	RankingDimensionSelectedKey:  {IDCol: "selected_key_id", NameCol: "selected_key_name"},
	RankingDimensionAlias:        {IDCol: "alias", NameCol: "alias"},
	// complexity_mechanism is not carried by mv_logs_hourly, so it is always read from the raw table.
	RankingDimensionComplexityTier:      {IDCol: "complexity_tier", NameCol: "complexity_tier"},
	RankingDimensionComplexityMechanism: {IDCol: "complexity_mechanism", NameCol: "complexity_mechanism", RawOnly: true},
}

// DimensionColumnDef returns the column pair for a supported ranking dimension.
func DimensionColumnDef(d RankingDimension) (idCol, nameCol string, ok bool) {
	def, exists := dimensionColumns[d]
	return def.IDCol, def.NameCol, exists
}

type DimensionRankingEntry struct {
	ID            string  `json:"id"`
	Name          string  `json:"name,omitempty"`
	TotalRequests int64   `json:"total_requests"`
	TotalTokens   int64   `json:"total_tokens"`
	TotalCost     float64 `json:"total_cost"`
}

// DimensionRankingTrend follows ModelRankingTrend's nil convention for
// TokensTrend and CostTrend.
type DimensionRankingTrend struct {
	HasPreviousPeriod bool     `json:"has_previous_period"`
	RequestsTrend     float64  `json:"requests_trend"`
	TokensTrend       *float64 `json:"tokens_trend"`
	CostTrend         *float64 `json:"cost_trend"`
}

type DimensionRankingWithTrend struct {
	DimensionRankingEntry
	Trend DimensionRankingTrend `json:"trend"`
}

type DimensionRankingResult struct {
	Rankings  []DimensionRankingWithTrend `json:"rankings"`
	Dimension RankingDimension            `json:"dimension"`
	// TotalActualRequests / TotalAttributedRequests are set for every rollup
	// dimension (team / business unit / customer / user / virtual key), and both
	// include the "Unassigned" bucket that owner-less traffic falls into and the
	// "Other" bucket holding traffic whose entity the caller may not be shown.
	//
	// TotalActualRequests is the real number of requests in the window.
	// TotalAttributedRequests is the sum of every ranking row. For team /
	// customer / business unit a request is credited to every entity it carries
	// (the enterprise user/AP path records the full hierarchy), so attributed
	// can exceed actual and the rankings are NOT an additive split of org
	// traffic. User and virtual key have a single owner per request, so for them
	// the two counts are equal.
	TotalActualRequests     int64 `json:"total_actual_requests,omitempty"`
	TotalAttributedRequests int64 `json:"total_attributed_requests,omitempty"`
}

// ==================== CONSOLIDATED DASHBOARD RESULT ====================
// The types below back the GET /api/logs/dashboard endpoint, which returns
// every metric shown on the /workspace/dashboard page in a single response.
// Each section reuses the same struct returned by its dedicated endpoint, so
// the consolidated payload stays byte-for-byte consistent with the per-tab
// endpoints. This is a stable, public-facing contract: add fields, do not
// rename or remove existing ones.

// DashboardMeta describes the parameters the dashboard data was computed with,
// so consumers can interpret the buckets and rankings without re-deriving them.
type DashboardMeta struct {
	GeneratedAt       time.Time  `json:"generated_at"`         // UTC time the response was assembled
	BucketSizeSeconds int64      `json:"bucket_size_seconds"`  // Width of every histogram bucket, derived from the time range
	StartTime         *time.Time `json:"start_time,omitempty"` // Resolved start of the queried range (from start_time/end_time or period)
	EndTime           *time.Time `json:"end_time,omitempty"`   // Resolved end of the queried range
	Timezone          string     `json:"timezone"`             // IANA zone day and longer buckets start at midnight in
}

// DashboardOverview holds the Overview tab metrics.
type DashboardOverview struct {
	Stats    *SearchStats            `json:"stats"`    // Totals + success/cache rates
	Requests *HistogramResult        `json:"requests"` // Request volume over time
	Tokens   *TokenHistogramResult   `json:"tokens"`   // Token usage over time
	Cost     *CostHistogramResult    `json:"cost"`     // Cost over time, broken down by model
	Models   *ModelHistogramResult   `json:"models"`   // Per-model usage over time
	Latency  *LatencyHistogramResult `json:"latency"`  // Latency percentiles over time
	// Throughput holds tokens/sec over time (aggregate rate per bucket).
	Throughput *ThroughputHistogramResult `json:"throughput"`
}

// DashboardProviderUsage holds the Provider Usage tab metrics.
type DashboardProviderUsage struct {
	Cost    *ProviderCostHistogramResult    `json:"cost"`
	Tokens  *ProviderTokenHistogramResult   `json:"tokens"`
	Latency *ProviderLatencyHistogramResult `json:"latency"`
	// Throughput holds per-provider tokens/sec over time.
	Throughput *ProviderThroughputHistogramResult `json:"throughput"`
}

// DashboardModelRankings holds the Model Rankings tab data.
type DashboardModelRankings struct {
	Rankings  *ModelRankingResult   `json:"rankings"`  // Ranked table with trends
	Histogram *ModelHistogramResult `json:"histogram"` // Backs the "Top Models" stacked bar chart
}

// DashboardMCP holds the MCP usage tab metrics.
type DashboardMCP struct {
	Volume   *MCPHistogramResult     `json:"volume"`    // Tool call volume over time
	Cost     *MCPCostHistogramResult `json:"cost"`      // MCP cost over time
	TopTools *MCPTopToolsResult      `json:"top_tools"` // Top tools by call count
}

// DashboardResult is the full consolidated payload for GET /api/logs/dashboard.
// DimensionRankings is keyed by RankingDimension ("team", "user", "virtual_key",
// "customer", "business_unit"); each value is that dimension's ranking table.
type DashboardResult struct {
	Meta              DashboardMeta                      `json:"meta"`
	Overview          DashboardOverview                  `json:"overview"`
	ProviderUsage     DashboardProviderUsage             `json:"provider_usage"`
	ModelRankings     DashboardModelRankings             `json:"model_rankings"`
	DimensionRankings map[string]*DimensionRankingResult `json:"dimension_rankings"`
	MCP               DashboardMCP                       `json:"mcp"`
}

// NodeUsageWindows holds actual-reset cutoffs in Unix nanoseconds, independently
// for budgets, tokens and requests. Missing or zero values mean no known reset.
// Callers own the maps and must not mutate them during a read.
// ExcludeCachedReadTokens names the rate limits that leave prompt cache reads out
// of their token count: a row adds its total minus its cached reads to them,
// never below zero.
type NodeUsageWindows struct {
	Budgets                 map[string]int64
	Tokens                  map[string]int64
	Requests                map[string]int64
	ExcludeCachedReadTokens map[string]bool
}

// NodeUsageCursor identifies the last log row included in a node usage scan.
// The initial scan uses Timestamp + LogID because each ghost has a timestamp
// lower bound. Once rows written with IncNumber are seen, subsequent scans use
// IncNumber because it is assigned by the database at insert time and therefore
// does not skip late async log writes.
type NodeUsageCursor struct {
	Timestamp time.Time `json:"timestamp"`
	LogID     string    `json:"log_id"`
	IncNumber *int64    `json:"inc_number,omitempty"`
}

// NodeUsageAggregate represents aggregated usage for a specific node from the logs table,
// broken down by the budget and rate-limit IDs that each log entry was tagged with.
// This ensures usage is attributed to the correct governance resource rather than
// spread uniformly across all resources the node was tracking.
type NodeUsageAggregate struct {
	BudgetCosts       map[string]float64 `json:"budget_costs"`        // budget_id -> cumulative cost
	RateLimitRequests map[string]int64   `json:"rate_limit_requests"` // rate_limit_id -> successful request count
	RateLimitTokens   map[string]int64   `json:"rate_limit_tokens"`   // rate_limit_id -> total tokens
	RowCount          int                `json:"row_count"`           // number of log rows included in the aggregate
	MaxTimestamp      time.Time          `json:"max_timestamp"`       // highest log timestamp included in the aggregate
	MaxLogID          string             `json:"max_log_id"`          // log ID tiebreaker for MaxTimestamp
	NextCursor        NodeUsageCursor    `json:"next_cursor"`         // stable cursor for the next incremental query
}

// serializeTokenUsage converts the new tool_usage block back to completion_tokens_details.num_search_queries
// field (which is how existing logs store it)
func serializeTokenUsage(u *schemas.BifrostLLMUsage) *schemas.BifrostLLMUsage {
	if u.ToolUsage == nil {
		return u
	}
	stored := *u
	stored.ToolUsage = nil
	// These have no legacy column, so they stay on tool_usage for repricing. OpenAI sends zero image counts on every response.
	if len(u.ToolUsage.ContainerSessions) > 0 || u.ToolUsage.ImageGen.HasTokens() {
		stored.ToolUsage = &schemas.ToolUsage{ContainerSessions: u.ToolUsage.ContainerSessions}
		if u.ToolUsage.ImageGen.HasTokens() {
			stored.ToolUsage.ImageGen = u.ToolUsage.ImageGen
			stored.ToolUsage.ImageGenModel = u.ToolUsage.ImageGenModel
		}
	}
	if ws := u.ToolUsage.WebSearch; ws != nil && ws.NumRequests > 0 {
		details := schemas.ChatCompletionTokensDetails{}
		if u.CompletionTokensDetails != nil {
			details = *u.CompletionTokensDetails
		}
		n := ws.NumRequests
		details.NumSearchQueries = &n
		stored.CompletionTokensDetails = &details
	}
	return &stored
}

// PassthroughObjectType returns the object type a row had before passthrough typing: passthrough
// or passthrough_stream for a passthrough row stored under its inferred type, Object otherwise.
// Settings keyed by request type (object-storage exclusions) use it so an exclusion of passthrough
// keeps covering every passthrough call.
func (l *Log) PassthroughObjectType() string {
	if !l.IsPassthrough {
		return l.Object
	}
	if l.Stream {
		return "passthrough_stream"
	}
	return "passthrough"
}

// IsPassthroughObjectType reports whether objectType names a passthrough call.
func IsPassthroughObjectType(objectType string) bool {
	return objectType == "passthrough" || objectType == "passthrough_stream"
}
