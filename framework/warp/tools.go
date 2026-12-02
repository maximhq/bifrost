package warp

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/bytedance/sonic"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/livestore"
	"github.com/maximhq/bifrost/framework/logstore"
)

// Warp's tools are the only way it can see the deployment's data. Three rules
// hold for every one of them:
//
//  1. Read-only. No executor calls a write method, and the dependency struct
//     below exposes nothing that could.
//  2. Bounded. Every result passes through boundToolResult before it reaches
//     the model. One unbounded log query would otherwise put megabytes of prompt
//     bodies into the context window.
//  3. Scope-carrying. Executors take the caller's context and hand it straight to
//     the store, which applies the queryscope row filter. Losing that context
//     means every query silently returns every row in the deployment, so it is
//     never replaced with context.Background().
const (
	// MaxToolResultBytes caps a serialized tool result. Beyond this the
	// result is replaced wholesale with an instruction to narrow the query.
	// Truncating the JSON instead would hand the model a document it cannot tell
	// is incomplete, and it will answer from the fragment without hedging.
	MaxToolResultBytes = 16384

	// MaxLogRows caps query_logs regardless of what the model asks for.
	MaxLogRows = 25
	// MaxRankingRows caps every ranking tool.
	MaxRankingRows = 20
	// MaxHistogramBuckets rejects a range/bucket combination that would
	// produce more series points than are useful to reason over.
	MaxHistogramBuckets = 200
	// LargeResultThreshold is where "list the rows" stops being a sensible
	// answer and aggregates take over. Set well under what would overflow a tool
	// result even at the row cap, so the model is redirected before it wastes a
	// call rather than after.
	LargeResultThreshold = 500
	// CoarseBuckets is what a per-provider series is reduced to. A dozen
	// points carry the shape of a trend; the rest is detail nobody reads out of
	// a JSON blob.
	CoarseBuckets = 12

	// MaxFilterValues bounds one filter array, and MaxContentSearchChars one
	// substring. Both become query predicates, so an unbounded list from the
	// model turns straight into an unbounded query - and a question needing more
	// than this many names is one that should have been asked by dimension.
	MaxFilterValues       = 50
	MaxContentSearchChars = 500

	// LogContentChars bounds prompt/response text when a question genuinely
	// needs it. Long enough to judge what a request was doing, short enough that
	// 25 of them cannot dominate the context.
	LogContentChars = 400
	// DetailContentChars is the larger budget for a single-row drill-down.
	DetailContentChars = 2000

	// DefaultLookback is the window used when the model names no time range.
	DefaultLookback = 24 * time.Hour
)

// Now is a package-level seam so tests can pin "now" and assert on the
// windows relative offsets resolve to. Relative times are the common case in
// Warp's traffic ("last week"), so they need to be testable without sleeping.
var Now = func() time.Time { return time.Now().UTC() }

// ToolDeps is the entire surface Warp's tools can reach. It is deliberately
// narrow: read methods on the log manager, and nothing else. Widening this type
// is the decision point for whether Warp can see something new.
type ToolDeps struct {
	logManager LogReader
	semantic   *SemanticSearcher
	// scope is the caller's default slice of traffic. It narrows a question that
	// named no scope of its own; it is not an access control, which queryscope
	// already applies inside the store.
	scope Scope
	// governance is nil on a deployment whose config store does not implement
	// GovernanceReader (or was never given one) - the same optional-dependency
	// shape as semantic. describe_virtual_key is the only tool that reaches it,
	// and reports itself unavailable rather than the caller getting a nil-
	// pointer panic.
	governance GovernanceReader
	// vkDecorator overlays what the key row alone cannot say (see
	// VirtualKeyDecorator). Nil means the row is taken as is.
	vkDecorator VirtualKeyDecorator
	// userGovernance is nil on a deployment with no per-user governance, and
	// describe_user_limits is then not in the tool set at all.
	userGovernance UserGovernanceReader
	// charts holds what render_chart drew this turn, so the answer's chart
	// blocks can be expanded from it. Built per turn with the rest of deps.
	charts *chartRegistry
	// topics answers list_topics from the computed clusters. Nil when there
	// is no vector store.
	topics TopicLister
	// clock is the turn's one reading of the time, in the asker's zone.
	clock time.Time
	// live names entity types and records for describe_filter_space. Nil leaves the names out.
	live *livestore.Store
}

// now is the instant every tool call in a turn measures from, carrying the
// asker's zone as its location.
//
// Pinned once per turn (see Agent.Run) rather than read per call: "-7d" then
// names the same window for every tool the model calls, so a total and its
// breakdown cover the same requests. The location is how parseTime knows whose
// midnight "today" means. Deps built without a clock - most tests - read the
// live one, in UTC.
func (d *ToolDeps) now() time.Time {
	if d == nil || d.clock.IsZero() {
		return Now()
	}
	return d.clock
}

// askerLocation is the zone calendar dates are resolved in. timezone and
// utcOffsetMinutes are the already-sanitized values a Turn carries.
//
// The named zone wins: only it knows that a date months away sits at a
// different offset than today's. The bare offset is the fallback for a client
// that sent no usable name, and is right for any date on this side of a
// daylight saving change.
func askerLocation(timezone string, utcOffsetMinutes int) *time.Location {
	if timezone != "" {
		if location, err := time.LoadLocation(timezone); err == nil {
			return location
		}
	}
	if utcOffsetMinutes != 0 {
		return time.FixedZone("", utcOffsetMinutes*60)
	}
	return time.UTC
}

// Tool pairs a model-facing declaration with its executor.
type Tool struct {
	name string
	// schemaJSON is raw JSON rather than a hand-built OrderedMap.
	// ToolFunctionParameters implements UnmarshalJSON and preserves key order,
	// and models are sensitive to property order, so writing the schema as the
	// literal document the model will see is both clearer and more faithful.
	schemaJSON  string
	description string
	execute     func(ctx context.Context, deps *ToolDeps, args map[string]any) (any, error)
}

// argumentNames lists the arguments a tool takes, read off the schema the model
// is shown, sorted. The schema is the one place they are declared, so reading it
// here means a refusal can never disagree with what was advertised.
func (t Tool) argumentNames() []string {
	var schema struct {
		Properties map[string]sonic.NoCopyRawMessage `json:"properties"`
	}
	if err := sonic.UnmarshalString(t.schemaJSON, &schema); err != nil {
		return nil
	}
	names := make([]string, 0, len(schema.Properties))
	for name := range schema.Properties {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

// FilterSchema is shared by every flow. It maps one-to-one onto
// logstore.SearchFilters, which is what lets one parser and one scope-injection
// point serve all of them.
const FilterSchema = `{
  "type": "object",
  "description": "Narrows which requests are considered. Omit a field to leave that dimension unfiltered. If start_time is omitted the last 24 hours are used.",
  "properties": {
    "start_time": {"type": "string", "description": "A relative offset like -7d, -24h, -30m for a rolling window. For a calendar day: \"today\", \"yesterday\" or a date like 2026-09-03, which starts at midnight in the asker's time zone. For a moment: a local time like 2026-09-03T14:00, read in the asker's time zone, or an RFC3339 timestamp with an explicit offset."},
    "end_time": {"type": "string", "description": "Same forms as start_time, or \"now\". end_time is inclusive: a calendar day here means the end of that day, so one whole day is start_time and end_time set to that same day, never the day after. Defaults to now; omit it for a window that ends now."},
    "providers": {"type": "array", "items": {"type": "string", "minLength": 1}, "minItems": 1, "maxItems": 50, "description": "e.g. openai, anthropic, bedrock."},
    "models": {"type": "array", "items": {"type": "string", "minLength": 1}, "minItems": 1, "maxItems": 50},
    "status": {"type": "array", "items": {"type": "string", "minLength": 1}, "minItems": 1, "maxItems": 50, "description": "success, error, or cancelled."},
    "stop_reasons": {"type": "array", "items": {"type": "string", "minLength": 1}, "minItems": 1, "maxItems": 50, "description": "e.g. stop, length, content_filter, tool_calls. Call describe_filter_space to see which actually occur."},
    "objects": {"type": "array", "items": {"type": "string", "minLength": 1}, "minItems": 1, "maxItems": 50, "description": "Exact request types, e.g. chat_completion, chat_completion_stream, responses, responses_stream, text_completion, embedding, speech, transcription, image_generation, video_generation. Leave it unset unless the person names a request type: spend, usage and performance questions cover every type. Each value matches only itself - a streamed request is its own _stream type and the Responses API is responses, so chat_completion alone leaves out most chat traffic. For chat traffic as a whole pass chat_completion, chat_completion_stream, responses and responses_stream together."},
    "virtual_key_ids": {"type": "array", "items": {"type": "string", "minLength": 1}, "minItems": 1, "maxItems": 50},
    "team_ids": {"type": "array", "items": {"type": "string", "minLength": 1}, "minItems": 1, "maxItems": 50},
    "customer_ids": {"type": "array", "items": {"type": "string", "minLength": 1}, "minItems": 1, "maxItems": 50},
    "user_ids": {"type": "array", "items": {"type": "string", "minLength": 1}, "minItems": 1, "maxItems": 50},
    "business_unit_ids": {"type": "array", "items": {"type": "string", "minLength": 1}, "minItems": 1, "maxItems": 50},
    "entity_ids": {"type": "array", "items": {"type": "string", "minLength": 3}, "minItems": 1, "maxItems": 50, "description": "Organization records as \"<entity_type>:<id>\", e.g. team:t-1 or region:emea. A request must belong to all of them."},
    "project_ids": {"type": "array", "items": {"type": "string", "minLength": 1}, "minItems": 1, "maxItems": 50},
    "topic_ids": {"type": "array", "items": {"type": "string", "minLength": 1}, "minItems": 1, "maxItems": 50, "description": "Warp topics, by the id list_topics returns: the requests filed under any of them. The way to list, count or break down the requests behind a topic. Never guess an id - take it from a list_topics result."},
    "apps": {"type": "array", "items": {"type": "string", "minLength": 1}, "minItems": 1, "maxItems": 50, "description": "Include only these apps. \"Warp\" is refused: it is this assistant, not the person's traffic."},
    "min_latency": {"type": "number", "description": "Milliseconds."},
    "max_latency": {"type": "number", "description": "Milliseconds."},
    "min_tokens": {"type": "integer", "description": "Total tokens on the request."},
    "max_tokens": {"type": "integer", "description": "Total tokens on the request."},
    "min_cost": {"type": "number"},
    "max_cost": {"type": "number"},
    "cache_hit_types": {"type": "array", "items": {"type": "string", "enum": ["direct", "semantic"]}, "minItems": 1, "description": "Local-cache hit type: direct (exact match) or semantic (fuzzy match)."},
    "routing_rule_ids": {"type": "array", "items": {"type": "string", "minLength": 1}, "minItems": 1, "maxItems": 50, "description": "Routing rules that handled the request. Ids come from describe_filter_space or a query_usage_by routing_rule ranking - never guess one."},
    "model_router_ids": {"type": "array", "items": {"type": "string", "minLength": 1}, "minItems": 1, "maxItems": 50, "description": "Model routers that classified the request for its complexity tier, by router id. Only requests a router classified have one. Ids come from a query_usage_by model_router ranking - never guess one."},
    "routing_engine_used": {"type": "array", "items": {"type": "string", "minLength": 1}, "minItems": 1, "maxItems": 50, "description": "Routing engines the request passed through, e.g. routing-rule, governance, loadbalancing. A request can pass through several."},
    "selected_key_ids": {"type": "array", "items": {"type": "string", "minLength": 1}, "minItems": 1, "maxItems": 50, "description": "Provider API keys Bifrost picked for the request - not virtual keys. Ids come from describe_filter_space (provider_keys)."},
    "aliases": {"type": "array", "items": {"type": "string", "minLength": 1}, "minItems": 1, "maxItems": 50, "description": "Model aliases the request was addressed to before Bifrost resolved them to a model."},
    "complexity_tiers": {"type": "array", "items": {"type": "string", "minLength": 1}, "minItems": 1, "maxItems": 50, "description": "Tier the complexity router assigned: SIMPLE, MEDIUM or COMPLEX. Only requests the complexity router saw have one."},
    "complexity_mechanisms": {"type": "array", "items": {"type": "string", "minLength": 1}, "minItems": 1, "maxItems": 50, "description": "How the complexity tier was decided, e.g. semantic, llm, session."},
    "tool_call_names": {"type": "array", "items": {"type": "string", "minLength": 1}, "minItems": 1, "maxItems": 50, "description": "Requests whose response called any of these function names."},
    "user_agents": {"type": "array", "items": {"type": "string", "minLength": 1}, "minItems": 1, "maxItems": 50, "description": "Raw User-Agent strings. Prefer apps, which groups them."},
    "metadata_filters": {"type": "object", "additionalProperties": {"type": "string"}, "minProperties": 1, "description": "Request metadata, as key to value, e.g. {\"env\": \"prod\"}. Every pair must match. Keys and values that occur are listed by describe_filter_space (metadata)."},
    "session_id": {"type": "string", "minLength": 1, "description": "Exact Bifrost session id."},
    "agent_names": {"type": "array", "items": {"type": "string", "minLength": 1}, "minItems": 1, "maxItems": 50, "description": "Registered agents, by name: requests whose session one of these agents ran in. Only for an agent the person names - never guess one."},
    "agent_correlation_id": {"type": "string", "minLength": 1, "description": "Exact agent correlation id, as the caller sent it in x-bf-agent-correlation-id."},
    "request_id": {"type": "string", "minLength": 1, "description": "Exact request id."},
    "parent_request_id": {"type": "string", "minLength": 1, "description": "Requests spawned by this request, e.g. the fallback attempts of one call."},
    "missing_cost_only": {"type": "boolean", "description": "Only successful requests whose cost could not be computed."},
    "safeguard_classifier_only": {"type": "boolean", "description": "Only the classifier calls Bifrost made to review agent tool calls (safeguard stage 1 and stage 2), not the requests they reviewed."},
    "error_types": {"type": "array", "items": {"type": "string", "minLength": 1}, "minItems": 1, "maxItems": 50, "description": "The provider's error classification on failed requests, e.g. invalid_request_error, overloaded_error - the ids a query_usage_by error_type ranking returns. This is how to fetch the rows behind one row of that ranking."},
    "error_codes": {"type": "array", "items": {"type": "string", "minLength": 1}, "minItems": 1, "maxItems": 50, "description": "The provider's finer-grained error code, e.g. context_length_exceeded. Many providers leave it empty - prefer error_types or status_codes unless an error_code ranking shows values. overloaded_error and rate_limit_error are error types - put them in error_types, never here."},
    "status_codes": {"type": "array", "items": {"type": "integer", "minimum": 100, "maximum": 599}, "minItems": 1, "maxItems": 50, "description": "HTTP status the failure came back with, e.g. 400, 429, 529. Populated on every failed request."},
    "guardrail_outcomes": {"type": "array", "items": {"type": "string", "enum": ["blocked", "detected"]}, "minItems": 1, "description": "Requests a guardrail acted on: blocked (a guardrail stopped the request) or detected (a detect-only rule matched). Several values are OR-ed together."},
    "guardrail_actions": {"type": "array", "items": {"type": "string", "enum": ["blocked", "redacted", "detected", "monitored"]}, "minItems": 1, "description": "What a guardrail did on one recorded match: blocked, redacted (content masked or rewritten), detected (flagged, request continued) or monitored (matched but not enforced). Several values are OR-ed together. guardrail_rule_ids, guardrail_profile_ids and guardrail_phases must hold on that same match."},
    "guardrail_rule_ids": {"type": "array", "items": {"type": "string", "minLength": 1}, "minItems": 1, "maxItems": 50, "description": "Guardrail rule ids, as a log's guardrail matches record them (rule_id): requests one of these rules matched."},
    "guardrail_profile_ids": {"type": "array", "items": {"type": "string", "minLength": 1}, "minItems": 1, "maxItems": 50, "description": "Guardrail profile ids, as a log's guardrail matches record them (profile_id): requests one of these profiles matched."},
    "guardrail_phases": {"type": "array", "items": {"type": "string", "enum": ["input", "output"]}, "minItems": 1, "description": "Where the guardrail match happened: input (the request) or output (the response)."},
    "content_search": {"type": "string", "minLength": 1, "maxLength": 500, "description": "Substring match against request and response content. Omit the field rather than sending an empty string."},
    "scope": {"type": "string", "enum": ["all"], "description": "Set to \"all\" when the question is explicitly about everyone's traffic. Without it, an identified caller with no team, customer, business unit, project, user or virtual key named is scoped to their own traffic. It widens the question, not the permission: results are still limited to what the caller may see."}
  }
}`

// unknownFilterFieldsError is the refusal for a filter key FilterSchema does not
// declare. It is typed so executeTool can tell a misplaced argument (a key the
// tool itself takes beside filters) from a key nothing takes: the bare list of
// supported fields said nothing about where "limit" belongs, and the model had
// to guess its way out.
type unknownFilterFieldsError struct {
	fields    []string
	supported []string
}

func (e *unknownFilterFieldsError) Error() string {
	return fmt.Sprintf("unknown filter fields: %s. Supported fields are: %s", strings.Join(e.fields, ", "), strings.Join(e.supported, ", "))
}

// parseFilters converts the model's filter object into SearchFilters.
//
// Unknown keys are rejected rather than ignored. A silently dropped filter
// produces a plausible answer to a different question than the one asked, which
// is the worst failure mode available here: the model cannot tell, and neither
// can the reader.
func parseFilters(raw map[string]any, now time.Time) (*logstore.SearchFilters, error) {
	return parseFiltersWithLookback(raw, now, DefaultLookback)
}

// parseFiltersWithLookback is parseFilters with the window a missing
// start_time falls back to, measured back from end_time.
func parseFiltersWithLookback(raw map[string]any, now time.Time, lookback time.Duration) (*logstore.SearchFilters, error) {
	filters := &logstore.SearchFilters{}
	if raw == nil {
		raw = map[string]any{}
	}

	known := map[string]bool{
		"start_time": true, "end_time": true, "providers": true, "models": true,
		"status": true, "stop_reasons": true, "objects": true, "virtual_key_ids": true,
		"team_ids": true, "customer_ids": true, "user_ids": true, "business_unit_ids": true, "entity_ids": true,
		"project_ids": true, "topic_ids": true, "apps": true, "min_latency": true, "max_latency": true,
		"min_tokens": true, "max_tokens": true, "min_cost": true, "max_cost": true,
		"cache_hit_types": true, "content_search": true, "scope": true,
		"error_types": true, "error_codes": true, "status_codes": true, "guardrail_outcomes": true,
		"guardrail_actions": true, "guardrail_rule_ids": true, "guardrail_profile_ids": true, "guardrail_phases": true,
		"routing_rule_ids": true, "routing_engine_used": true, "selected_key_ids": true, "aliases": true,
		"model_router_ids": true, "complexity_tiers": true, "complexity_mechanisms": true, "tool_call_names": true, "user_agents": true,
		"metadata_filters": true, "session_id": true, "request_id": true, "parent_request_id": true,
		"missing_cost_only": true, "safeguard_classifier_only": true, "agent_names": true, "agent_correlation_id": true,
	}
	unknown := []string{}
	for key := range raw {
		if !known[key] {
			unknown = append(unknown, key)
		}
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		// Listed from the set the check itself uses. Written out by hand, the
		// list fell behind the schema the first time a filter was added.
		supported := slices.Sorted(maps.Keys(known))
		return nil, &unknownFilterFieldsError{fields: unknown, supported: supported}
	}

	// Presence is checked here, not left to parseTime: indexing a map gives nil
	// for an absent key and for an explicit JSON null alike, so `"start_time":
	// null` took the default window instead of being rejected - and FilterSchema
	// declares both as strings, so null was never in the contract.
	for _, key := range [...]string{"start_time", "end_time"} {
		if value, present := raw[key]; present && value == nil {
			return nil, fmt.Errorf("%s must be a string, got null; omit the field to use the default window", key)
		}
	}
	start, err := parseTime(raw["start_time"], now)
	if err != nil {
		return nil, fmt.Errorf("start_time: %w", err)
	}
	end, err := parseTimeBound(raw["end_time"], now, true)
	if err != nil {
		return nil, fmt.Errorf("end_time: %w", err)
	}
	if end == nil {
		end = &now
	}
	if start == nil {
		defaulted := end.Add(-lookback)
		start = &defaulted
	}
	if start.After(*end) {
		return nil, fmt.Errorf("start_time must be before end_time")
	}
	// now carries the asker's zone so a calendar day could be resolved; the
	// window itself is two instants, handed on in UTC like every other time
	// the store sees.
	resolvedStart, resolvedEnd := start.UTC(), end.UTC()
	filters.StartTime, filters.EndTime = &resolvedStart, &resolvedEnd

	// HEAD's validating field readers are kept over the replayed side's silent
	// coercions: a filter that rejects a malformed value is the whole point of
	// parseFilters, and the new fields this commit adds get the same treatment
	// rather than a second, laxer path alongside it.
	for key, target := range map[string]*[]string{
		"providers": &filters.Providers, "models": &filters.Models, "status": &filters.Status,
		"stop_reasons": &filters.StopReasons, "objects": &filters.Objects,
		"virtual_key_ids": &filters.VirtualKeyIDs, "team_ids": &filters.TeamIDs,
		"customer_ids": &filters.CustomerIDs, "user_ids": &filters.UserIDs,
		"business_unit_ids": &filters.BusinessUnitIDs, "entity_ids": &filters.EntityIDs, "project_ids": &filters.ProjectIDs, "topic_ids": &filters.TopicIDs,
		"apps": &filters.Apps, "cache_hit_types": &filters.CacheHitTypes,
		"error_types": &filters.ErrorTypes, "error_codes": &filters.ErrorCodes, "guardrail_outcomes": &filters.GuardrailOutcomes,
		"guardrail_actions": &filters.GuardrailActions, "guardrail_rule_ids": &filters.GuardrailRuleIDs,
		"guardrail_profile_ids": &filters.GuardrailProfileIDs, "guardrail_phases": &filters.GuardrailPhases,
		"routing_rule_ids": &filters.RoutingRuleIDs, "routing_engine_used": &filters.RoutingEngineUsed,
		"model_router_ids": &filters.ModelRouterIDs,
		"selected_key_ids": &filters.SelectedKeyIDs, "aliases": &filters.Aliases,
		"complexity_tiers": &filters.ComplexityTiers, "complexity_mechanisms": &filters.ComplexityMechanisms,
		"tool_call_names": &filters.ToolCallNames, "user_agents": &filters.UserAgents,
		"agent_names": &filters.AgentNames,
	} {
		values, err := stringSliceField(raw, key)
		if err != nil {
			return nil, err
		}
		*target = values
	}
	for key, target := range map[string]**float64{
		"min_latency": &filters.MinLatency, "max_latency": &filters.MaxLatency,
		"min_cost": &filters.MinCost, "max_cost": &filters.MaxCost,
	} {
		value, err := floatField(raw, key)
		if err != nil {
			return nil, err
		}
		*target = value
	}
	for key, target := range map[string]**int{
		"min_tokens": &filters.MinTokens, "max_tokens": &filters.MaxTokens,
	} {
		value, err := intPtrChecked(raw[key], key)
		if err != nil {
			return nil, err
		}
		*target = value
	}
	for key, target := range map[string]*string{
		"session_id": &filters.SessionID, "request_id": &filters.RequestID, "parent_request_id": &filters.ParentRequestID,
		"agent_correlation_id": &filters.AgentCorrelationID,
	} {
		value, err := exactStringField(raw, key)
		if err != nil {
			return nil, err
		}
		*target = value
	}
	if value, present := raw["missing_cost_only"]; present {
		flag, ok := value.(bool)
		if !ok {
			return nil, fmt.Errorf("missing_cost_only must be true or false")
		}
		filters.MissingCostOnly = flag
	}
	if value, present := raw["safeguard_classifier_only"]; present {
		flag, ok := value.(bool)
		if !ok {
			return nil, fmt.Errorf("safeguard_classifier_only must be true or false")
		}
		filters.SafeguardClassifierOnly = flag
	}
	metadata, err := metadataFiltersField(raw)
	if err != nil {
		return nil, err
	}
	filters.MetadataFilters = metadata
	statusCodes, err := statusCodesField(raw)
	if err != nil {
		return nil, err
	}
	filters.StatusCodes = statusCodes
	if value, present := raw["content_search"]; present {
		// Present-and-null is not the same as absent, for the same reason the time
		// fields check presence above: the schema types this as a string.
		if value == nil {
			return nil, fmt.Errorf("content_search must be a string, got null; omit the field to search without a content filter")
		}
		search, ok := value.(string)
		if !ok {
			return nil, fmt.Errorf("content_search must be a string")
		}
		// An empty or whitespace-only value reached the logstore as if the field
		// had been omitted - the query applies the content predicate only when
		// ContentSearch is non-empty - so a filtered question came back with
		// unfiltered rows and nothing said the filter had been dropped.
		if strings.TrimSpace(search) == "" {
			return nil, fmt.Errorf("content_search must not be empty; omit the field to search without a content filter")
		}
		// Runes, not bytes: the schema's maxLength counts characters, and
		// len() counting UTF-8 bytes rejected a 500-character non-ASCII search
		// the schema had just accepted - with an error reporting the byte
		// count as a character count.
		if count := utf8.RuneCountInString(search); count > MaxContentSearchChars {
			return nil, fmt.Errorf("content_search is %d characters; at most %d are accepted", count, MaxContentSearchChars)
		}
		filters.ContentSearch = search
	}
	return filters, nil
}

// localTimeLayouts are the moments a model writes without an offset. They are
// read on the asker's wall clock, which is where the time came from: someone
// who says "around 2pm on the 3rd" means 2pm where they are.
var localTimeLayouts = [...]string{"2006-01-02T15:04:05", "2006-01-02 15:04:05", "2006-01-02T15:04", "2006-01-02 15:04"}

// parseTime reads a window's start. See parseTimeBound.
func parseTime(value any, now time.Time) (*time.Time, error) {
	return parseTimeBound(value, now, false)
}

// parseTimeBound reads one end of a window: a relative offset like "-7d", a
// calendar day ("today", "yesterday", "2026-09-03"), a local time with no
// offset, or RFC3339.
//
// Models reach for relative offsets constantly ("last week"), and making them
// compute an absolute timestamp from a date they only half-know is a reliable
// source of wrong answers. The same holds for a calendar day, whose boundary
// is midnight in the asker's zone at that date's own UTC offset: the model
// names the day and the boundary is worked out here, in now's location, which
// is the asker's zone (see ToolDeps.now).
//
// A day is a span, so which instant it stands for depends on the bound. As a
// start it is the day's first instant. As an end (endOfDay) it is the last
// microsecond before the next midnight - the store's end bound is inclusive,
// and a bound on the midnight itself would take in the first hourly bucket of
// the following day - or now, when the day is still in progress.
func parseTimeBound(value any, now time.Time, endOfDay bool) (*time.Time, error) {
	// Absent means "use the default window", which is documented. A value that
	// is present but not a usable timestamp does not: returning nil for it
	// turned a malformed argument into a valid query over different dates, and
	// the answer came back looking exactly like the one that was asked for.
	if value == nil {
		return nil, nil
	}
	const accepted = "a relative offset like -7d, a date like 2026-09-03, \"today\", \"yesterday\", or an RFC3339 timestamp"
	text, ok := value.(string)
	if !ok {
		return nil, fmt.Errorf("must be %s, got %T", accepted, value)
	}
	if strings.TrimSpace(text) == "" {
		return nil, fmt.Errorf("must be %s, got a blank string", accepted)
	}
	text = strings.TrimSpace(text)
	// end_time is documented as defaulting to now, and models spell that out.
	if strings.EqualFold(text, "now") {
		return &now, nil
	}
	if strings.HasPrefix(text, "-") {
		// time.ParseDuration has no day unit, which is the one people actually use.
		if strings.HasSuffix(text, "d") {
			// The digits between the sign and the final "d" are the whole value.
			// Sscanf stopped at the first match and ignored the rest, so "-7daysd"
			// satisfied the suffix guard, parsed as 7, and ran a seven-day query
			// for a filter that should have been rejected.
			days, err := strconv.ParseFloat(strings.TrimSuffix(text[1:], "d"), 64)
			if err != nil || math.IsNaN(days) || math.IsInf(days, 0) || days <= 0 {
				return nil, fmt.Errorf("could not parse relative offset %q", text)
			}
			result := now.Add(-time.Duration(days * float64(24*time.Hour)))
			return &result, nil
		}
		duration, err := time.ParseDuration(text)
		if err != nil {
			return nil, fmt.Errorf("could not parse relative offset %q, expected forms like -24h, -30m or -7d", text)
		}
		result := now.Add(duration)
		return &result, nil
	}
	location := now.Location()
	year, month, day := now.Date()
	switch {
	case strings.EqualFold(text, "today"):
		return calendarDayBound(year, month, day, now, endOfDay), nil
	case strings.EqualFold(text, "yesterday"):
		return calendarDayBound(year, month, day-1, now, endOfDay), nil
	}
	if date, err := time.ParseInLocation(time.DateOnly, text, location); err == nil {
		year, month, day = date.Date()
		return calendarDayBound(year, month, day, now, endOfDay), nil
	}
	for _, layout := range localTimeLayouts {
		parsed, err := time.ParseInLocation(layout, text, location)
		if err != nil {
			continue
		}
		// A wall time inside the hour a daylight saving change skips never
		// happened. ParseInLocation does not refuse it: it returns a real
		// instant an hour away, and the bound would silently be one nobody
		// wrote. Formatting it back is how the shift shows.
		if parsed.Format(layout) != text {
			return nil, fmt.Errorf("local time %q does not exist in %s, where the clocks skip it; pass a time that does", text, location)
		}
		return &parsed, nil
	}
	parsed, err := time.Parse(time.RFC3339, text)
	if err != nil {
		return nil, fmt.Errorf("could not parse %q, expected %s, or \"now\"", text, accepted)
	}
	return &parsed, nil
}

// calendarDayBound is the start of a day in now's location, or its end. The day
// is passed as a date rather than an instant so the next midnight is found by
// the calendar: a day is 23 or 25 hours long across a daylight saving change.
func calendarDayBound(year int, month time.Month, day int, now time.Time, endOfDay bool) *time.Time {
	if !endOfDay {
		start := time.Date(year, month, day, 0, 0, 0, 0, now.Location())
		return &start
	}
	end := time.Date(year, month, day+1, 0, 0, 0, 0, now.Location()).Add(-time.Microsecond)
	if end.After(now) {
		end = now
	}
	return &end
}

// enumSliceArg reads a list argument whose values must come from a fixed set.
//
// The schema is advertised to the provider, not enforced on what comes back, so
// dropping the elements that do not fit turned ["cost", 42] into ["cost"] and
// answered a narrower question than the one asked - successfully, which is the
// part that makes it hard to notice.
func enumSliceArg(args map[string]any, key, noun string, allowed []string, maxItems int) ([]string, error) {
	value, present := args[key]
	if !present || value == nil {
		return nil, fmt.Errorf("%s must list at least one of: %s", key, strings.Join(allowed, ", "))
	}
	items, ok := value.([]any)
	if !ok {
		return nil, fmt.Errorf("%s must be an array of strings", key)
	}
	// The schema's maxItems is advertised to the provider, never enforced on
	// what comes back, so the caller passes the same limit here. Each metric is
	// a separate database query, and bounding by the vocabulary instead let a
	// call overrun the published maxItems whenever the vocabulary was larger.
	if len(items) > maxItems {
		return nil, fmt.Errorf("%s lists %d values; at most %d are accepted, and each one is a separate query", key, len(items), maxItems)
	}
	result := make([]string, 0, len(items))
	seen := make(map[string]bool, len(items))
	for index, item := range items {
		text, ok := item.(string)
		if !ok {
			return nil, fmt.Errorf("%s[%d] must be a string, got %T", key, index, item)
		}
		if seen[text] {
			return nil, fmt.Errorf("%s[%d] repeats %q; each value runs its own query, so asking twice only costs twice", key, index, text)
		}
		seen[text] = true
		if !slices.Contains(allowed, text) {
			return nil, fmt.Errorf("unknown %s at %s[%d]: %q; supported: %s", noun, key, index, text, strings.Join(allowed, ", "))
		}
		result = append(result, text)
	}
	if len(result) == 0 {
		return nil, fmt.Errorf("%s must list at least one of: %s", key, strings.Join(allowed, ", "))
	}
	return result, nil
}

// stringSliceField is the checked form of stringSlice.
//
// Reporting rather than coercing, for the same reason unknown field names are
// rejected above: a filter that silently turns into nothing runs a broader
// query than the one asked for, and the answer looks right. Bounded too - each
// value becomes a query predicate.
func stringSliceField(raw map[string]any, key string) ([]string, error) {
	value, present := raw[key]
	if !present {
		return nil, nil
	}
	// Present-and-null is not absent. The schema types these as arrays, and a
	// nil returned here becomes a filter applyFilters skips entirely - so the
	// query ran without the filter that was asked for and the answer looked like
	// a narrow one.
	if value == nil {
		return nil, fmt.Errorf("%s must be an array of strings, got null; omit the field to search without that filter", key)
	}
	items, ok := value.([]any)
	if !ok {
		return nil, fmt.Errorf("%s must be an array of strings", key)
	}
	// Same reasoning for an explicitly empty array: it asks for a filter and
	// then names nothing to filter on, which silently widens the query.
	if len(items) == 0 {
		return nil, fmt.Errorf("%s must list at least one value; omit the field to search without that filter", key)
	}
	if len(items) > MaxFilterValues {
		return nil, fmt.Errorf("%s lists %d values; at most %d are accepted. Narrow by dimension instead", key, len(items), MaxFilterValues)
	}
	result := make([]string, 0, len(items))
	for index, item := range items {
		text, ok := item.(string)
		if !ok {
			return nil, fmt.Errorf("%s[%d] must be a string", key, index)
		}
		// Skipping an empty element dropped the whole filter when every element
		// was empty, so models: [""] ran an unfiltered query and returned a
		// broader result that reads as an answer to the narrow question.
		if strings.TrimSpace(text) == "" {
			return nil, fmt.Errorf("%s[%d] must not be empty", key, index)
		}
		result = append(result, text)
	}
	if len(result) == 0 {
		return nil, nil
	}
	return result, nil
}

// floatField is the checked form of floatPtr, for the same reason.
func floatField(raw map[string]any, key string) (*float64, error) {
	value, present := raw[key]
	if !present || value == nil {
		return nil, nil
	}
	number, ok := value.(float64)
	if !ok {
		return nil, fmt.Errorf("%s must be a number", key)
	}
	return &number, nil
}

// floatPtr reads an optional JSON number into the pointer the filter expects.
func floatPtr(value any) *float64 {
	number, ok := value.(float64)
	if !ok {
		return nil
	}
	return &number
}

// intPtr reads an optional JSON number into an int pointer. JSON numbers
// decode as float64 regardless of the schema's declared type, so this takes
// the same path as floatPtr rather than a type assertion to int.
func intPtr(value any) *int {
	number, ok := value.(float64)
	if !ok {
		return nil
	}
	result := int(number)
	return &result
}

// intPtrChecked reads an optional JSON number into an int pointer, rejecting
// values that don't round-trip cleanly into a platform int. Unlike intPtr,
// which silently truncates, this is for filters that feed a log-store
// comparison directly: a fractional or out-of-range bound truncated to some
// other int would query on a threshold the caller never asked for, and
// neither the model nor the reader would know.
// exactStringField reads an exact-match id filter. Blank is refused rather than
// read as absent: the store skips an empty id, so the question would be answered
// unfiltered with nothing to say the filter had been dropped.
func exactStringField(raw map[string]any, key string) (string, error) {
	value, present := raw[key]
	if !present {
		return "", nil
	}
	text, ok := value.(string)
	if !ok || strings.TrimSpace(text) == "" {
		return "", fmt.Errorf("%s must be a non-empty string; omit the field to leave it unfiltered", key)
	}
	return strings.TrimSpace(text), nil
}

// metadataFiltersField reads metadata_filters: a non-empty object of string
// values, every pair of which must match.
func metadataFiltersField(raw map[string]any) (map[string][]string, error) {
	value, present := raw["metadata_filters"]
	if !present {
		return nil, nil
	}
	pairs, ok := value.(map[string]any)
	if !ok || len(pairs) == 0 {
		return nil, fmt.Errorf(`metadata_filters must be a non-empty object of key to value, like {"env": "prod"}; omit the field to leave it unfiltered`)
	}
	out := make(map[string][]string, len(pairs))
	for key, item := range pairs {
		text, ok := item.(string)
		if !ok || strings.TrimSpace(key) == "" {
			return nil, fmt.Errorf("metadata_filters values must be strings, got %v for %q", item, key)
		}
		out[key] = []string{text}
	}
	return out, nil
}

// statusCodesField reads status_codes: a non-empty array of whole numbers in
// the HTTP status range. Anything else is refused rather than dropped, since a
// dropped filter answers a wider question than the one asked and says nothing.
func statusCodesField(raw map[string]any) ([]int, error) {
	value, present := raw["status_codes"]
	if !present {
		return nil, nil
	}
	items, ok := value.([]any)
	if !ok || len(items) == 0 {
		return nil, fmt.Errorf("status_codes must be a non-empty array of HTTP status codes like [400, 429]; omit the field to leave it unfiltered")
	}
	codes := make([]int, 0, len(items))
	for _, item := range items {
		number, ok := item.(float64)
		if !ok || number != math.Trunc(number) || number < 100 || number > 599 {
			return nil, fmt.Errorf("status_codes must hold whole HTTP status codes between 100 and 599, got %v", item)
		}
		codes = append(codes, int(number))
	}
	return codes, nil
}

func intPtrChecked(value any, field string) (*int, error) {
	if value == nil {
		return nil, nil
	}
	number, ok := value.(float64)
	if !ok {
		return nil, fmt.Errorf("%s must be an integer", field)
	}
	if number != math.Trunc(number) {
		return nil, fmt.Errorf("%s must be an integer, got %v", field, number)
	}
	// float64(math.MaxInt) is not actually math.MaxInt: math.MaxInt (2^63-1)
	// has more significant bits than float64's 53-bit mantissa can hold at
	// that magnitude, so it rounds up to the nearest representable value,
	// 2^63 - one past the largest int64 there is. A `>` check against that
	// rounded value would let 2^63 itself through as "in range", and
	// int(2^63) is then a conversion the Go spec leaves implementation-
	// defined, not a clean round-trip. -float64(math.MinInt) names the same
	// 2^63 boundary but from the side that *is* exact (math.MinInt is a
	// power of two), so >= against it is what actually excludes the first
	// value int cannot represent.
	if number < float64(math.MinInt) || number >= -float64(math.MinInt) {
		return nil, fmt.Errorf("%s is out of range: %v", field, number)
	}
	return intPtr(value), nil
}

// intArg reads an optional bounded integer.
//
// Absent means the default. Present-but-unusable does not: silently falling back
// turned "limit": -5 or "limit": "ten" into a successful query with a different
// limit than the one asked for, and the answer looked like the requested one.
// A fractional value is rejected rather than truncated for the same reason.
func intArg(args map[string]any, key string, fallback, max int) (int, error) {
	raw, present := args[key]
	if !present || raw == nil {
		return fallback, nil
	}
	value, ok := raw.(float64)
	if !ok {
		return 0, fmt.Errorf("%s must be a number, got %T", key, raw)
	}
	if value != math.Trunc(value) {
		return 0, fmt.Errorf("%s must be a whole number, got %v", key, value)
	}
	result := int(value)
	if result < 1 {
		return 0, fmt.Errorf("%s must be at least 1, got %d", key, result)
	}
	// Clamp rather than reject. The cap exists to protect the context window,
	// not to police the model, and failing the call would just cost another
	// round trip to arrive at the number we would have used anyway.
	return min(result, max), nil
}

// stringArg reads a required string argument.
//
// A discarded type assertion turns a present non-string into "", which the
// caller then reports as a missing field - telling the model it forgot
// something it actually sent, so it retries with the same wrong shape.
func stringArg(args map[string]any, key string) (string, error) {
	value, present := args[key]
	if !present || value == nil {
		return "", fmt.Errorf("%s is required", key)
	}
	text, ok := value.(string)
	if !ok {
		return "", fmt.Errorf("%s must be a string, got %T", key, value)
	}
	if strings.TrimSpace(text) == "" {
		return "", fmt.Errorf("%s must not be empty", key)
	}
	return text, nil
}

// stringSliceArg reads a required list of strings. A non-string element is an
// error rather than dropped, so a malformed call is never answered as a
// narrower one.
func stringSliceArg(args map[string]any, key string) ([]string, error) {
	value, present := args[key]
	if !present || value == nil {
		return nil, fmt.Errorf("%s is required", key)
	}
	items, ok := value.([]any)
	if !ok {
		return nil, fmt.Errorf("%s must be an array of strings, got %T", key, value)
	}
	result := make([]string, 0, len(items))
	for index, item := range items {
		text, ok := item.(string)
		if !ok {
			return nil, fmt.Errorf("%s[%d] must be a string, got %T", key, index, item)
		}
		result = append(result, text)
	}
	return result, nil
}

// boolArg reads an optional boolean flag.
//
// A present non-boolean used to read as false, so a malformed include_content
// produced a successful answer with the content quietly left out - the caller
// cannot tell that from a deployment that has no content to give.
func boolArg(args map[string]any, key string) (bool, error) {
	value, present := args[key]
	if !present || value == nil {
		return false, nil
	}
	flag, ok := value.(bool)
	if !ok {
		return false, fmt.Errorf("%s must be a boolean, got %T", key, value)
	}
	return flag, nil
}

// noteRequestTypes marks a result that was narrowed by request type.
//
// objects is an exact match, and a total narrowed by it reads exactly like a
// total. A spend question filtered to chat_completion came back as $0.00 for
// every provider on a deployment whose traffic was all Responses API, with
// nothing in the result to say the filter was why.
func noteRequestTypes(out map[string]any, filters *logstore.SearchFilters) map[string]any {
	if len(filters.Objects) == 0 {
		return out
	}
	out["request_types"] = fmt.Sprintf(
		"Only requests of type %s are counted. Every other request type is left out - streamed requests are their own _stream types, and the Responses API is responses and responses_stream - so this is not total spend, usage or traffic. Unless the person asked for this request type, drop objects and query again; otherwise say the answer covers only this type.",
		strings.Join(filters.Objects, ", "))
	return out
}

// filterArg parses the shared filter object every flow accepts and applies
// the caller's default scope.
//
// Every flow goes through here, which is what makes the default impossible to
// forget: a tool added later gets the scoping by construction rather than by
// its author remembering to ask for it.
func filterArg(args map[string]any, now time.Time, scope Scope) (*logstore.SearchFilters, error) {
	raw, err := filtersObject(args)
	if err != nil {
		return nil, err
	}
	filters, parseErr := parseFilters(raw, now)
	if parseErr != nil {
		return nil, parseErr
	}
	all, err := scopeAllArg(raw)
	if err != nil {
		return nil, err
	}
	if err := refuseWarpApp(filters); err != nil {
		return nil, err
	}
	applyScope(filters, scope, all)
	return filters, nil
}

// scopeAllArg reads the filter object's scope marker. "all" is the only value;
// anything else is rejected rather than read as the default, because guessing
// would answer a different question than the one asked and look right doing it.
func scopeAllArg(raw map[string]any) (bool, error) {
	value, present := raw["scope"]
	if !present {
		return false, nil
	}
	text, ok := value.(string)
	if !ok || strings.TrimSpace(text) != "all" {
		return false, fmt.Errorf(`scope must be "all" when given; omit it for the default`)
	}
	return true, nil
}

// warpAppName is the app label Warp's own requests are logged under.
const warpAppName = "Warp"

// refuseWarpApp keeps any filter from narrowing to Warp's own queries.
//
// The model is Warp, so "what did I spend" reads to it as "what was spent in
// Warp". It sent apps: ["Warp"] under a prompt saying never to, and when that
// was refused with a scope "warp" escape hatch for questions about Warp itself,
// it sent that instead for the same question - both times reporting this
// assistant's own spend as the person's. No filter narrows to Warp now. Warp's
// own cost is still one row of query_usage_by by app, beside every other app,
// where it cannot be mistaken for the whole.
func refuseWarpApp(filters *logstore.SearchFilters) error {
	for _, app := range filters.Apps {
		if strings.EqualFold(strings.TrimSpace(app), warpAppName) {
			return fmt.Errorf(`apps must not name "Warp": it is this assistant, and filtering to it counts only the questions asked here, not the person's traffic. Drop it from apps. If the person asked what Warp itself costs, use query_usage_by with dimension app, where Warp is one row among the others`)
		}
	}
	return nil
}

// enumArg reads a string argument that the schema declares as an enum.
//
// The schema is advertised to the model and never enforced on the reply, so an
// unlisted value used to reach the store - where searchLogs quietly maps an
// unknown sort to timestamp and anything but "asc" to DESC. The result is a
// different query answered as though it were the one asked, which is the same
// silent substitution an unchecked group_by produced.
func enumArg(args map[string]any, name, fallback string, allowed []string) (string, error) {
	value, present := args[name]
	if !present || value == nil {
		return fallback, nil
	}
	text, ok := value.(string)
	if !ok {
		return "", fmt.Errorf("%s must be a string, got %T", name, value)
	}
	if text == "" {
		return fallback, nil
	}
	if slices.Contains(allowed, text) {
		return text, nil
	}
	return "", fmt.Errorf("%s %q is not supported; use one of %s", name, text, strings.Join(allowed, ", "))
}

// groupByProvider reads the group_by argument, accepting only what the schema
// offers.
//
// The schema is advertised to the model, never enforced on the arguments that
// come back: chatTools forwards it to the provider and nothing checks the
// reply. Comparing against "provider" alone meant any other value fell through
// to the ungrouped branch, so a request for one breakdown returned aggregates
// for another and looked like a real answer.
func groupByProvider(args map[string]any) (bool, error) {
	value, present := args["group_by"]
	if !present || value == nil {
		return false, nil
	}
	groupBy, ok := value.(string)
	if !ok {
		return false, fmt.Errorf("group_by must be a string, got %T", value)
	}
	switch groupBy {
	case "", "none":
		return false, nil
	case "provider":
		return true, nil
	default:
		return false, fmt.Errorf("group_by %q is not supported; use \"none\" or \"provider\"", groupBy)
	}
}

// toolError is the JSON object handed back to the model for a tool call that was refused or failed.
type toolError struct {
	Error     string `json:"error"`
	Truncated bool   `json:"truncated,omitempty"` // the result was dropped for being over the byte budget
}

// toolErrorEncoder escapes every string the way encoding/json does (quotes,
// control characters, bytes that are not UTF-8), so a tool error is valid JSON
// whatever its message carries. HTML characters are left as they are.
var toolErrorEncoder = sonic.Config{ValidateString: true}.Froze()

// toolErrorResult returns the tool result {"error": message}: valid JSON whose
// error field, once parsed, is message (with any bytes that are not UTF-8
// replaced), cut when the result would be over the byte budget. It runs only
// when a tool call is refused or fails, never on a call that succeeds.
func toolErrorResult(message string) string {
	return encodeToolError(toolError{Error: message})
}

// truncatedToolErrorResult returns the tool result {"error": message,
// "truncated": true}, for a result dropped for being over the byte budget.
func truncatedToolErrorResult(message string) string {
	return encodeToolError(toolError{Error: message, Truncated: true})
}

// encodeToolError serializes a tool error within MaxToolResultBytes.
//
// The budget is on the encoded result, not on the message: escaping turns a
// control character, a quote or a byte that is not UTF-8 into several bytes,
// so a short message can encode to a long result. Over budget, the message is
// cut in proportion to the overshoot, marked, flagged as truncated and encoded
// again, until the result fits. Each pass keeps strictly less of the message,
// and an escaped byte grows at most sixfold, so a few passes settle it:
// O(len(message)) time, and one string of at most the budget kept.
func encodeToolError(e toolError) string {
	encoded, ok := marshalToolError(e)
	message := e.Error
	for ok && len(encoded) > MaxToolResultBytes && len(message) > 0 {
		keep := len(message)*MaxToolResultBytes/len(encoded) - len(truncationMarker) - toolErrorEnvelopeBytes
		message = cutBytes(message, max(min(keep, len(message)-1), 0))
		e.Error, e.Truncated = message+truncationMarker, true
		encoded, ok = marshalToolError(e)
	}
	if !ok {
		return `{"error":"the tool error could not be encoded"}`
	}
	return encoded
}

// toolErrorEnvelopeBytes is the room an encoded tool error takes beside its
// message: the braces, both keys and the truncated flag.
const toolErrorEnvelopeBytes = len(`{"error":"","truncated":true}`)

// marshalToolError encodes a tool error, and reports whether it could. A
// struct with one string and one bool always encodes.
func marshalToolError(e toolError) (string, bool) {
	encoded, err := toolErrorEncoder.MarshalToString(e)
	return encoded, err == nil
}

// cutBytes returns at most limit bytes of text, ending on a character boundary
// so a multi-byte character is dropped whole rather than split.
func cutBytes(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	for limit > 0 && !utf8.RuneStart(text[limit]) {
		limit--
	}
	return text[:limit]
}

// boundToolResult serializes a result and enforces the byte budget.
//
// Over budget, the payload is discarded entirely and replaced with an
// instruction. This is deliberate: a tail-truncated JSON document reads to the
// model as a complete one, and it will summarize the fragment as though it were
// the whole answer. An explicit refusal makes the model narrow its filters,
// which produces a correct answer one round trip later.
func boundToolResult(result any) string {
	encoded, err := sonic.MarshalString(result)
	if err != nil {
		return toolErrorResult("could not serialize result: " + err.Error())
	}
	if len(encoded) <= MaxToolResultBytes {
		return encoded
	}
	return truncatedToolErrorResult(fmt.Sprintf(
		"result too large (%d bytes, limit %d). Narrow the time range, add filters, or lower the limit, then try again.",
		len(encoded), MaxToolResultBytes,
	))
}

// truncateText caps a string and marks it, so the model can tell it is reading
// a fragment rather than the whole value.
//
// The cut is on rune boundaries, not byte offsets. Log content is arbitrary
// user text and often non-ASCII, so a byte slice would split a multi-byte rune
// and leave invalid UTF-8 in the tool result - the model reads a replacement
// character where the original was. The budgets above are documented as
// character counts, so counting runes is also what they mean.
func truncateText(text string, limit int) string {
	if utf8.RuneCountInString(text) <= limit {
		return text
	}
	count := 0
	for i := range text {
		if count == limit {
			return text[:i] + truncationMarker
		}
		count++
	}
	return text + truncationMarker
}

// truncationMarker is what truncateText appends to a value it cut.
const truncationMarker = "... [truncated]"

// fitText cuts text like truncateText, but so the result, marker included, is
// at most limit characters.
func fitText(text string, limit int) string {
	if utf8.RuneCountInString(text) <= limit {
		return text
	}
	return truncateText(text, max(limit-utf8.RuneCountInString(truncationMarker), 0))
}

// logRow is the projection query_logs returns. The full logstore.Log carries
// raw request and response bodies; returning even a handful of those would
// exhaust the context window, so the row is reduced to the fields that answer
// operational questions and content is opt-in.
type logRow struct {
	ID             string  `json:"id"`
	Timestamp      string  `json:"timestamp"`
	Provider       string  `json:"provider"`
	Model          string  `json:"model"`
	Status         string  `json:"status"`
	LatencyMs      float64 `json:"latency_ms,omitempty"`
	InputTokens    int     `json:"input_tokens,omitempty"`
	OutputTokens   int     `json:"output_tokens,omitempty"`
	Cost           float64 `json:"cost,omitempty"`
	VirtualKeyName string  `json:"virtual_key_name,omitempty"`
	UserID         string  `json:"user_id,omitempty"`
	ErrorMessage   string  `json:"error_message,omitempty"`
	// ErrorType, ErrorCode and StatusCode are the structured classification
	// behind ErrorMessage - the same fields get_request_trace reads. Exposing
	// them here is what lets a "what kinds of errors" question be answered by
	// tallying a field query_logs already returns, rather than reading 25
	// free-text messages and guessing at how many distinct failures they
	// represent.
	ErrorType  string `json:"error_type,omitempty"`
	ErrorCode  string `json:"error_code,omitempty"`
	StatusCode int    `json:"status_code,omitempty"`
	// What routed the request: the rule that handled it, the provider key it was
	// sent with, the alias it was addressed to, the complexity tier it was given
	// and the functions its response called. All absent on a request none of
	// them touched, so a plain row costs nothing extra.
	RoutingRule    string   `json:"routing_rule,omitempty"`
	ProviderKey    string   `json:"provider_key,omitempty"`
	Alias          string   `json:"alias,omitempty"`
	ComplexityTier string   `json:"complexity_tier,omitempty"`
	ToolCalls      []string `json:"tool_calls,omitempty"`
	Content        string   `json:"content,omitempty"`
	// Link opens this request in the Logs view. Built server-side so the
	// model repeats it rather than guessing the dashboard's URL scheme.
	Link string `json:"link,omitempty"`
}

// projectLog reduces a log row to the fields that answer operational
// questions. The full row carries raw request and response bodies; returning
// even a handful of those would exhaust the context window.
func projectLog(entry *logstore.Log, includeContent bool, contentLimit int) logRow {
	row := logRow{
		ID:        entry.ID,
		Timestamp: entry.Timestamp.UTC().Format(time.RFC3339),
		Provider:  entry.Provider,
		Model:     entry.Model,
		Status:    entry.Status,
		LatencyMs: derefFloat(entry.Latency),
		// The denormalized columns rather than TokenUsageParsed: they survive
		// object-storage offload and content-hidden rows, both of which blank the
		// token_usage payload, so they are the only counts that are always right.
		InputTokens:    entry.PromptTokens,
		OutputTokens:   entry.CompletionTokens,
		Cost:           derefFloat(entry.Cost),
		VirtualKeyName: derefString(entry.VirtualKeyName),
		UserID:         derefString(entry.UserID),
		RoutingRule:    cmp.Or(derefString(entry.RoutingRuleName), derefString(entry.RoutingRuleID)),
		ProviderKey:    cmp.Or(entry.SelectedKeyName, entry.SelectedKeyID),
		Alias:          derefString(entry.Alias),
		ComplexityTier: derefString(entry.ComplexityTier),
		ToolCalls:      entry.ToolCallNames,
		Link:           logDetailLink(entry.ID),
	}
	if be := entry.ErrorDetailsParsed; be != nil {
		row.ErrorMessage = truncateText(be.GetErrorString(), 300)
		if be.StatusCode != nil {
			row.StatusCode = *be.StatusCode
		}
		if be.Error != nil {
			if be.Error.Type != nil {
				row.ErrorType = *be.Error.Type
			}
			if be.Error.Code != nil {
				row.ErrorCode = *be.Error.Code
			}
		}
	}
	if includeContent {
		row.Content = logContent(entry, contentLimit)
	}
	return row
}

// derefFloat reads a *float64, treating nil as zero.
func derefFloat(value *float64) float64 {
	if value == nil {
		return 0
	}
	return *value
}

// logContent renders what a request was about within limit characters: the
// person's first turn, their latest one, and the reply.
//
// ContentHidden is the hard gate. It means content logging was disabled for that
// request, so the payload must never be served back through any API — a promise
// the deployment made to whoever's data this is. Warp is an API like any other,
// and a model is the last place a hidden payload should resurface.
//
// It reads the person's own turns, with a coding agent's envelopes taken out,
// rather than ContentSummary. The plain store's summary is every message joined
// from the top, and a coding agent's request opens with its system prompt and
// the project's AGENTS.md, so a preview cut from the front showed only the
// agent's setup and never the task. The summary is the fallback for a row that
// carries no history, such as a non-chat request, or only a list row's last
// element with no user turn in it.
//
// The first turn is usually the task and the latest says where it went, so
// the two share most of the budget; whatever a short section leaves unused
// passes to the ones after it.
func logContent(entry *logstore.Log, limit int) string {
	if entry.ContentHidden {
		return ""
	}
	opening, last := conversationUserTexts(entry)
	assistant := strings.Join(strings.Fields(logAssistantText(entry)), " ")
	hasHistory := len(entry.InputHistoryParsed) > 0 || len(entry.ResponsesInputHistoryParsed) > 0
	if !hasHistory && assistant == "" {
		return fitText(summaryTurnText(entry.ContentSummary, isCodexLog(entry)), limit)
	}
	lastLabel := "user"
	if opening != "" {
		lastLabel = "user (latest turn)"
	}
	sections := [...]struct {
		label, text string
		share       int
	}{
		{"user (first turn)", opening, 2},
		{lastLabel, last, 2},
		{"assistant", assistant, 1},
	}
	// The labels and the newlines between sections come out of the limit
	// first, so what is shared out is only what the text can use.
	shares, remaining := 0, limit
	for _, section := range sections {
		if section.text != "" {
			if shares > 0 {
				remaining--
			}
			shares += section.share
			remaining -= utf8.RuneCountInString(section.label) + len(": ")
		}
	}
	remaining = max(remaining, 0)
	var builder strings.Builder
	for _, section := range sections {
		if section.text == "" {
			continue
		}
		text := fitText(section.text, remaining*section.share/shares)
		shares -= section.share
		remaining -= utf8.RuneCountInString(text)
		if builder.Len() > 0 {
			builder.WriteByte('\n')
		}
		builder.WriteString(section.label)
		builder.WriteString(": ")
		builder.WriteString(text)
	}
	return builder.String()
}

// bucketSize picks the bucket width, reusing the same helper the dashboard
// uses so Warp's numbers line up with the charts a user is looking at. It then
// widens further if the range would still produce too many buckets.
func bucketSize(filters *logstore.SearchFilters) (int64, error) {
	// Every caller reaches this through filterArg -> parseFilters, which always
	// defaults both bounds before returning - so unlike DefaultBucketSize
	// itself (a shared helper other callers do use with a possibly-nil bound),
	// StartTime/EndTime are never nil here.
	bucket := logstore.DefaultBucketSize(filters.StartTime, filters.EndTime)
	if histogramBucketCount(*filters.StartTime, *filters.EndTime, bucket) > MaxHistogramBuckets {
		return 0, fmt.Errorf("the requested time range produces more than %d buckets; use a shorter range", MaxHistogramBuckets)
	}
	return bucket, nil
}

// coarseBucketSize widens the bucket so a per-provider series stays small.
//
// The dashboard's bucket size is sized for a chart with hundreds of pixels. The
// same series serialized as JSON, repeated once per provider, comfortably
// exceeds the tool-result budget - and an over-budget result is discarded, so
// the model retries, which is how one question turned into four identical
// queries in the logs.
func coarseBucketSize(filters *logstore.SearchFilters) (int64, error) {
	// See the same note on bucketSize above: every caller reaches this through
	// filterArg -> parseFilters, so both bounds are always set here.
	span := filters.EndTime.Sub(*filters.StartTime).Seconds()
	if span <= 0 {
		return 0, fmt.Errorf("the time range is empty")
	}
	// Aim for CoarseBuckets points, never finer than the dashboard would use.
	coarse := int64(span / CoarseBuckets)
	return max(coarse, logstore.DefaultBucketSize(filters.StartTime, filters.EndTime)), nil
}

// buildTools returns the tools available for a request.
//
// It takes the deps rather than closing over a handler so the set can be built
// per request, which is what will let a future change withhold content-bearing
// tools from callers who may not read log bodies.
func buildTools() []Tool {
	return buildToolsFor(nil, false)
}

// buildToolsFor returns the tools a request can actually run.
//
// semantic_search_logs needs an embedding executor, which a deployment may not
// have configured. Declaring it anyway tells the model a capability exists,
// costs it a step to discover otherwise, and on a deployment with no embedding
// provider does that on every single attempt. describe_user_limits is the same
// shape: it needs a UserGovernanceReader, which only a deployment with per-user
// governance has.
func buildToolsFor(searcher *SemanticSearcher, userLimits bool) []Tool {
	tools := []Tool{}
	if searcher != nil {
		tools = append(tools, semanticSearchLogsTool())
	}
	tools = append(tools,
		queryLogsTool(),
		countLogsTool(),
		getLogDetailTool(),
		getRequestTraceTool(),
		queryMetricsTool(),
		queryUsageByTool(),
		queryModelsTool(),
		renderChartTool(),
		describeFilterSpaceTool(),
		describeVirtualKeyTool(),
		listTopicsTool(),
	)
	if userLimits {
		tools = append(tools, describeUserLimitsTool())
	}
	return append(tools, askUserToolDef())
}

// declaredToolSets memoizes responsesTools(buildToolsFor(...)) - Warp's tool
// set is fixed at compile time apart from whether semantic_search_logs and
// describe_user_limits are offered, so every one of its JSON schemas was
// otherwise being re-parsed with sonic on every single turn for no reason. One
// set per combination: sharing a single set would either hide an optional tool
// from a deployment that has it or declare it to one that does not. The parsed
// result is read-only from every call site (folded straight into an outgoing
// request's Params.Tools), so sharing a slice across concurrent turns is safe.
var declaredToolSets [4]struct {
	once  sync.Once
	tools []schemas.ResponsesTool
	err   error
}

// declaredTools returns Warp's tool declarations for a deployment with or
// without semantic search and per-user limits, parsing each set once on first
// use rather than on every turn.
func declaredTools(semantic, userLimits bool) ([]schemas.ResponsesTool, error) {
	index, searcher := 0, (*SemanticSearcher)(nil)
	if semantic {
		// buildToolsFor only checks for presence; the tool itself reads the
		// searcher from ToolDeps at execution time.
		index, searcher = 1, &SemanticSearcher{}
	}
	if userLimits {
		index += 2
	}
	set := &declaredToolSets[index]
	set.once.Do(func() {
		set.tools, set.err = responsesTools(buildToolsFor(searcher, userLimits))
	})
	return set.tools, set.err
}

// ChatTools converts the tool set into provider-facing declarations.
func responsesTools(tools []Tool) ([]schemas.ResponsesTool, error) {
	declared := make([]schemas.ResponsesTool, 0, len(tools))
	for _, tool := range tools {
		var parameters schemas.ToolFunctionParameters
		if err := sonic.UnmarshalString(tool.schemaJSON, &parameters); err != nil {
			return nil, fmt.Errorf("warp tool %s has an invalid schema: %w", tool.name, err)
		}
		declared = append(declared, schemas.ResponsesTool{
			Type:        schemas.ResponsesToolTypeFunction,
			Name:        new(tool.name),
			Description: new(tool.description),
			ResponsesToolFunction: &schemas.ResponsesToolFunction{
				Parameters: &parameters,
			},
		})
	}
	return declared, nil
}

// toolByName looks up a tool by the name the model used.
func toolByName(tools []Tool, name string) (*Tool, bool) {
	for i := range tools {
		if tools[i].name == name {
			return &tools[i], true
		}
	}
	return nil, false
}

// filtersObject reads the top-level filters argument, rejecting a value of the
// wrong shape rather than discarding it.
//
// A discarded type assertion turned a malformed argument into "no filters",
// which parseFilters answers with the default unfiltered 24-hour window - so a
// bad filter widened the query instead of failing it, and nothing told the
// model its filter had been ignored. This checks only the top-level type; the
// fields inside a valid object are validated by parseFilters.
func filtersObject(args map[string]any) (map[string]any, error) {
	value, present := args["filters"]
	if !present || value == nil {
		return nil, nil
	}
	raw, ok := value.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("filters must be an object mapping dimension names to values, got %T", value)
	}
	return raw, nil
}

// histogramBucketCount is how many buckets of bucketSeconds the inclusive range
// [start, end] touches. The stores align buckets to the epoch, so a range that
// starts partway through a bucket reaches one more than its length divided by
// the bucket size, and both end buckets count.
func histogramBucketCount(start, end time.Time, bucketSeconds int64) int64 {
	if bucketSeconds <= 0 || end.Before(start) {
		return 0
	}
	floorDiv := func(value int64) int64 {
		quotient := value / bucketSeconds
		if value%bucketSeconds < 0 {
			quotient--
		}
		return quotient
	}
	return floorDiv(end.Unix()) - floorDiv(start.Unix()) + 1
}
