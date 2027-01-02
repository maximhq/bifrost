package logstore

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"github.com/maximhq/bifrost/framework/queryscope"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/postgresconn"
	"gorm.io/gorm"
)

// ---------------------------------------------------------------------------
// Materialized view definitions
// ---------------------------------------------------------------------------

// mvLogsHourlyDDL creates a materialized view that pre-aggregates logs into
// hourly buckets grouped by provider, model, status, object_type, and key IDs.
// Includes exact percentiles (p90/p95/p99) computed per hour so they can be
// re-aggregated via weighted averages across wider time ranges.
// canonical_model_name is a dimension despite being effectively functionally
// dependent on model: a bucket only splits transiently when a model's rows mix
// empty and populated canonical values (e.g. an alias gains model_name), and
// readers must re-aggregate per model via SUM / MAX(NULLIF(...)).
const mvLogsHourlyDDL = `
CREATE MATERIALIZED VIEW IF NOT EXISTS mv_logs_hourly AS
SELECT
    date_trunc('hour', timestamp) AS hour,
    provider,
    model,
    status,
    object_type,
    selected_key_id,
    COALESCE(virtual_key_id, '') AS virtual_key_id,
    COALESCE(routing_rule_id, '') AS routing_rule_id,
    COALESCE(model_router_id, '') AS model_router_id,
    -- The tier a classifier router gave the request, so a router's split by
    -- tier reads the view rather than logs. It splits only the hours of rows a
    -- classifier routed, into at most three.
    COALESCE(complexity_tier, '') AS complexity_tier,
    COALESCE(user_id, '') AS user_id,
    COALESCE(team_id, '') AS team_id,
    COALESCE(customer_id, '') AS customer_id,
    COALESCE(business_unit_id, '') AS business_unit_id,
    COALESCE(project_id, '') AS project_id,
    COALESCE(alias, '') AS alias,
    COALESCE(canonical_model_name, '') AS canonical_model_name,
    COALESCE(user_agent, '') AS user_agent,
    COALESCE(app, '') AS app,
    COUNT(*) AS count,
    SUM(CASE WHEN status = 'success' THEN 1 ELSE 0 END) AS success_count,
    SUM(CASE WHEN status = 'error' THEN 1 ELSE 0 END) AS error_count,
    SUM(CASE WHEN status = 'cancelled' THEN 1 ELSE 0 END) AS cancelled_count,
    COALESCE(AVG(latency), 0) AS avg_latency,
    COALESCE(percentile_cont(0.90) WITHIN GROUP (ORDER BY latency), 0) AS p90_latency,
    COALESCE(percentile_cont(0.95) WITHIN GROUP (ORDER BY latency), 0) AS p95_latency,
    COALESCE(percentile_cont(0.99) WITHIN GROUP (ORDER BY latency), 0) AS p99_latency,
    COALESCE(AVG(overhead_latency), 0) AS avg_overhead,
    COALESCE(percentile_cont(0.90) WITHIN GROUP (ORDER BY overhead_latency), 0) AS p90_overhead,
    COALESCE(percentile_cont(0.95) WITHIN GROUP (ORDER BY overhead_latency), 0) AS p95_overhead,
    COALESCE(percentile_cont(0.99) WITHIN GROUP (ORDER BY overhead_latency), 0) AS p99_overhead,
    COALESCE(SUM(prompt_tokens), 0) AS total_prompt_tokens,
    COALESCE(SUM(completion_tokens), 0) AS total_completion_tokens,
    -- Throughput measures restricted to rows with a positive measured latency,
    -- so the tokens/sec matview path matches the raw path exactly (which filters
    -- latency > 0). Without this, a latency=0 success row would add completion
    -- tokens to the numerator with nothing in the denominator and inflate the rate.
    COALESCE(SUM(completion_tokens) FILTER (WHERE latency > 0), 0) AS throughput_completion_tokens,
    COALESCE(SUM(latency) FILTER (WHERE latency > 0), 0) AS throughput_latency_ms,
    COALESCE(COUNT(*) FILTER (WHERE latency > 0), 0) AS throughput_request_count,
    COALESCE(SUM(total_tokens), 0) AS total_tokens,
    COALESCE(SUM(cached_read_tokens), 0) AS total_cached_read_tokens,
    COALESCE(SUM(cost), 0) AS total_cost,
    -- Per-category cost split, denormalized on the logs rows, so quota/usage can
    -- surface input vs output vs additional (guardrail/MCP) alongside the total.
    COALESCE(SUM(input_cost), 0) AS total_input_cost,
    COALESCE(SUM(output_cost), 0) AS total_output_cost,
    COALESCE(SUM(additional_cost), 0) AS total_additional_cost,
    -- Cache-hit measures precomputed from cache_debug so /api/logs/stats can
    -- serve them from the hybrid instead of a full-window raw scan. Safe to
    -- materialize: cache_debug is written with the terminal status and never
    -- mutated afterwards. cache_debug_count exists to preserve the raw path's
    -- nil contract (see getStatsFromMatView): it distinguishes "no rows had
    -- valid cache_debug at all" (fields omitted) from "cache rows exist but
    -- none were direct/semantic" (explicit zeros).
    SUM(CASE WHEN ` + cacheDebugJSONGuard + `
             AND ` + cacheDebugHitTypeExpr + ` = 'direct' THEN 1 ELSE 0 END) AS direct_cache_hits,
    SUM(CASE WHEN ` + cacheDebugJSONGuard + `
             AND ` + cacheDebugHitTypeExpr + ` = 'semantic' THEN 1 ELSE 0 END) AS semantic_cache_hits,
    COUNT(*) FILTER (WHERE ` + cacheDebugJSONGuard + `) AS cache_debug_count
FROM logs
WHERE status IN ('success', 'error', 'cancelled')
GROUP BY 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18, 19
`

// cacheDebugJSONGuard matches rows whose cache_debug column holds a loose
// JSON object. Shared by the matview DDL, the hybrid boundary aggregate, and
// aggregateCacheHits' postgres branch so every classifier selects the same
// population.
const cacheDebugJSONGuard = `cache_debug IS NOT NULL AND cache_debug <> '' AND cache_debug ~ '^\s*\{.*\}\s*$'`

// cacheDebugHitTypeExpr extracts the hit_type value from the cache_debug
// JSON. POSIX regex only, so it is valid inside a matview definition.
const cacheDebugHitTypeExpr = `substring(cache_debug from '"hit_type"[[:space:]]*:[[:space:]]*"([^"]+)"')`

// mvLogsHourlyUniqueIdx is required for REFRESH MATERIALIZED VIEW CONCURRENTLY.
// CONCURRENTLY avoids the AccessExclusiveLock that the plain form would take
// during startup ensure / repair paths.
const mvLogsHourlyUniqueIdx = `
CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS mv_logs_hourly_uniq
ON mv_logs_hourly (hour, provider, model, status, object_type, selected_key_id, virtual_key_id, routing_rule_id, model_router_id, complexity_tier, user_id, team_id, customer_id, business_unit_id, project_id, alias, canonical_model_name, user_agent, app)
`

// mvLogsHourlyRequiredColumns is the canonical column set used by
// repairMatViewShapes to detect old-shape mv_logs_hourly views from prior
// schema versions and drop them so they get rebuilt on startup.
var mvLogsHourlyRequiredColumns = []string{
	"hour",
	"provider",
	"model",
	"status",
	"object_type",
	"selected_key_id",
	"virtual_key_id",
	"routing_rule_id",
	"model_router_id",
	"complexity_tier",
	"user_id",
	"team_id",
	"customer_id",
	"business_unit_id",
	"project_id",
	"alias",
	"canonical_model_name",
	"throughput_completion_tokens",
	"throughput_latency_ms",
	"throughput_request_count",
	"direct_cache_hits",
	"semantic_cache_hits",
	"cache_debug_count",
	"user_agent",
	"app",
	"count",
	"success_count",
	"error_count",
	"cancelled_count",
	"avg_latency",
	"p90_latency",
	"p95_latency",
	"p99_latency",
	"total_prompt_tokens",
	"total_completion_tokens",
	"total_tokens",
	"total_cached_read_tokens",
	"total_cost",
	"total_input_cost",
	"total_output_cost",
	"total_additional_cost",
	"avg_overhead",
	"p90_overhead",
	"p95_overhead",
	"p99_overhead",
}

// legacyMatViewNames are matviews from previous schema versions that no longer
// exist in this branch. Dropped on startup so a deploy from an older release
// doesn't leave orphaned objects (and so REFRESH never picks them up).
//
// Two-phase retirement: a matview is only added here AFTER a release has shipped
// that stops reading from it. Adding it in the same PR that switches readers is
// unsafe — during a rolling deploy the still-old replicas would query a view
// that the new replicas have already dropped, returning "relation does not
// exist". See migrationSplitFilterDataMatView for the canonical example: the
// new per-dimension matviews ship in one release while mv_logs_filterdata stays
// in place; a follow-up release adds it here.
var legacyMatViewNames = []string{}

// Per-dimension filter matviews. The previous single 16-column DISTINCT view
// (mv_logs_filterdata) had a row count proportional to the Cartesian-ish product
// of all dimension cardinalities — for tenants with many users/customers it grew
// nearly as large as the source `logs` table, which made REFRESH MATERIALIZED
// VIEW CONCURRENTLY both memory- and disk-intensive (it builds a full second
// copy and diffs). Splitting per-dimension keeps each view bounded by the
// cardinality of one column (or one pair), so refreshes are cheap and reads are
// constant-time.
//
// Window matches defaultFilterDataCutoffDays (30 days) so the matview path and
// raw-table fallback agree on what "recent" means.
const filterDataMatViewWindow = "30 days"

// filterMatViewDef describes a single per-dimension materialized view.
//
//   - name:            view name
//   - selectExpr:      comma-separated list of result columns (already COALESCEd if needed)
//   - whereExpr:       predicate that filters out empty rows for this dimension
//   - uniqueIdx:       comma-separated columns for the unique index (required for
//     REFRESH ... CONCURRENTLY)
//   - requiredColumns: resolved column aliases used by repairMatViewShapes
//     to detect drifted matviews. Declared explicitly (not parsed from
//     selectExpr) so SQL fragments like COALESCE(...) cannot poison the check.
//   - bodyOverride:    when set, replaces the whole `SELECT DISTINCT ... FROM
//     logs WHERE ...` body (selectExpr/whereExpr are ignored). Used by the
//     multi-valued team / business-unit views, which must union the scalar
//     column with the JSON-array column rather than read a single column.
type filterMatViewDef struct {
	name            string
	selectExpr      string
	whereExpr       string
	uniqueIdx       string
	requiredColumns []string
	bodyOverride    string
}

// multiValueFilterMatViewBody builds the SELECT body for a filter matview whose
// dimension is single-valued on the scalar column (old / pre-migration rows and
// the VK-team path) and multi-valued on the JSON-array column (the enterprise
// user/AP path). It reuses teamOrBUFanoutFrom — the same fan-out the ranking /
// histogram readers reach through dimensionFanoutFrom — so a team / business
// unit that only ever appears in the JSON array still surfaces in the filter
// dropdown. The emitted body text is pinned: repairMatViewShapes treats a
// change as drift and drops the views on boot. The fanned-out
// dim_id/dim_name become the dropdown id/name; the visibility columns
// (scopeProjection) come from the original log row (exposed via l.* by the
// fan-out subquery) so DAC scope still applies — including the scalar
// customer_id / business_unit_id, which stay the row's own owner columns and
// are independent of the fanned-out dim_id. idCol is the scalar id column
// ("team_id" / "business_unit_id").
func multiValueFilterMatViewBody(idCol string) string {
	from, _ := teamOrBUFanoutFrom(idCol)
	return fmt.Sprintf(
		"SELECT DISTINCT dim_id AS id, dim_name AS name, "+scopeProjection+
			" FROM %s WHERE timestamp >= NOW() - INTERVAL '%s' AND dim_id != '' AND dim_name != ''",
		from, filterDataMatViewWindow,
	)
}

// scopeProjection is the per-row visibility columns appended to every
// filter matview's SELECT so DAC scope WHERE clauses can be applied at
// the matview level instead of falling back to the raw `logs` table.
// COALESCE keeps NULL values from causing the DISTINCT to multiply (and
// the unique index from rejecting NULLs on REFRESH CONCURRENTLY).
const scopeProjection = "COALESCE(user_id, '') AS user_id, " +
	"COALESCE(team_id, '') AS team_id, " +
	"COALESCE(virtual_key_id, '') AS virtual_key_id, " +
	"COALESCE(customer_id, '') AS customer_id, " +
	"COALESCE(business_unit_id, '') AS business_unit_id"

// scopeIdxColumns is the unique-index suffix that pairs with scopeProjection.
const scopeIdxColumns = "user_id, team_id, virtual_key_id, customer_id, business_unit_id"

// scopeRequiredColumns lists the resolved column aliases produced by
// scopeProjection. Appended to each matview's requiredColumns so
// repairMatViewShapes can verify them against pg_attribute.
//
// customer_id / business_unit_id are part of the set because a team-data
// DAC principal widens visibility by those org dimensions: the scope
// predicate ORs them in alongside user_id / team_id / virtual_key_id, and
// a matview missing the columns would fail the query outright rather than
// filter it. Adding them here also drives the rebuild — repairMatViewShapes
// sees the old three-column views as drifted and drops them on boot, so no
// separate migration is needed.
var scopeRequiredColumns = []string{"user_id", "team_id", "virtual_key_id", "customer_id", "business_unit_id"}

// filterMatViews enumerates every per-dimension materialized view used to
// populate filter dropdowns on the logs page. Each view carries the
// dropdown's dimension columns plus the visibility columns
// (user_id, team_id, virtual_key_id, customer_id, business_unit_id) so
// every DAC scope predicate applies in-matview.
// Order matters only for deterministic startup logs.
var filterMatViews = []filterMatViewDef{
	{
		name:            "mv_filter_models",
		selectExpr:      "model, provider, " + scopeProjection,
		whereExpr:       "model IS NOT NULL AND model != ''",
		uniqueIdx:       "model, provider, " + scopeIdxColumns,
		requiredColumns: append([]string{"model", "provider"}, scopeRequiredColumns...),
	},
	{
		name:            "mv_filter_aliases",
		selectExpr:      "alias, " + scopeProjection,
		whereExpr:       "alias IS NOT NULL AND alias != ''",
		uniqueIdx:       "alias, " + scopeIdxColumns,
		requiredColumns: append([]string{"alias"}, scopeRequiredColumns...),
	},
	{
		name:            "mv_filter_stop_reasons",
		selectExpr:      "stop_reason, " + scopeProjection,
		whereExpr:       "stop_reason IS NOT NULL AND stop_reason != ''",
		uniqueIdx:       "stop_reason, " + scopeIdxColumns,
		requiredColumns: append([]string{"stop_reason"}, scopeRequiredColumns...),
	},
	{
		name:            "mv_filter_routing_engines",
		selectExpr:      "routing_engines_used, " + scopeProjection,
		whereExpr:       "routing_engines_used IS NOT NULL AND routing_engines_used != ''",
		uniqueIdx:       "routing_engines_used, " + scopeIdxColumns,
		requiredColumns: append([]string{"routing_engines_used"}, scopeRequiredColumns...),
	},
	{
		name:            "mv_filter_tool_call_names",
		selectExpr:      "tool_call_names, " + scopeProjection,
		whereExpr:       "tool_call_names IS NOT NULL AND tool_call_names != ''",
		uniqueIdx:       "tool_call_names, " + scopeIdxColumns,
		requiredColumns: append([]string{"tool_call_names"}, scopeRequiredColumns...),
	},
	{
		name:            "mv_filter_selected_keys",
		selectExpr:      "selected_key_id AS id, selected_key_name AS name, " + scopeProjection,
		whereExpr:       "selected_key_id IS NOT NULL AND selected_key_id != '' AND selected_key_name IS NOT NULL AND selected_key_name != ''",
		uniqueIdx:       "id, name, " + scopeIdxColumns,
		requiredColumns: append([]string{"id", "name"}, scopeRequiredColumns...),
	},
	{
		name: "mv_filter_virtual_keys",
		// virtual_key_id is exposed as "id" for the dropdown and also as the
		// scope column so DAC predicates use a stable name across matviews.
		selectExpr:      "virtual_key_id AS id, virtual_key_name AS name, " + scopeProjection,
		whereExpr:       "virtual_key_id IS NOT NULL AND virtual_key_id != '' AND virtual_key_name IS NOT NULL AND virtual_key_name != ''",
		uniqueIdx:       "id, name, " + scopeIdxColumns,
		requiredColumns: append([]string{"id", "name"}, scopeRequiredColumns...),
	},
	{
		// Each log's router, else its routing rule (ModelRouterOrRuleID), so a row from before
		// routers replaced rules is listed with the rows its router took since.
		name:            "mv_filter_model_routers",
		selectExpr:      ModelRouterOrRuleID + " AS id, " + ModelRouterOrRuleName + " AS name, " + scopeProjection,
		whereExpr:       modelRouterOrRuleNamed,
		uniqueIdx:       "id, name, " + scopeIdxColumns,
		requiredColumns: append([]string{"id", "name"}, scopeRequiredColumns...),
	},
	{
		name: "mv_filter_teams",
		// A request can belong to one team (scalar team_id) or many (JSON-array
		// team_ids, enterprise user/AP path). bodyOverride unions both so every
		// team shows in the dropdown, not just the scalar primary. team_id is
		// exposed as the dropdown "id" and the original row's team_id is kept as
		// the scope column for uniform DAC predicates.
		bodyOverride:    multiValueFilterMatViewBody("team_id"),
		uniqueIdx:       "id, name, " + scopeIdxColumns,
		requiredColumns: append([]string{"id", "name"}, scopeRequiredColumns...),
	},
	{
		name: "mv_filter_customers",
		// A request can carry one customer (scalar customer_id) or many (JSON-array
		// customer_ids, enterprise team↔customer M2M). bodyOverride unions both so
		// every customer shows in the dropdown, not just the scalar primary.
		bodyOverride:    multiValueFilterMatViewBody("customer_id"),
		uniqueIdx:       "id, name, " + scopeIdxColumns,
		requiredColumns: append([]string{"id", "name"}, scopeRequiredColumns...),
	},
	{
		name:            "mv_filter_users",
		selectExpr:      "user_id AS id, user_name AS name, " + scopeProjection,
		whereExpr:       "user_id IS NOT NULL AND user_id != '' AND user_name IS NOT NULL AND user_name != ''",
		uniqueIdx:       "id, name, " + scopeIdxColumns,
		requiredColumns: append([]string{"id", "name"}, scopeRequiredColumns...),
	},
	{
		name: "mv_filter_business_units",
		// Same scalar-or-JSON-array union as mv_filter_teams: a request can carry
		// one business unit (scalar) or many (JSON-array business_unit_ids).
		bodyOverride:    multiValueFilterMatViewBody("business_unit_id"),
		uniqueIdx:       "id, name, " + scopeIdxColumns,
		requiredColumns: append([]string{"id", "name"}, scopeRequiredColumns...),
	},
	{
		// One project per request, so a plain scalar pair like users and
		// virtual keys; nothing to fan out.
		name:            "mv_filter_projects",
		selectExpr:      "project_id AS id, project_name AS name, " + scopeProjection,
		whereExpr:       "project_id IS NOT NULL AND project_id != '' AND project_name IS NOT NULL AND project_name != ''",
		uniqueIdx:       "id, name, " + scopeIdxColumns,
		requiredColumns: append([]string{"id", "name"}, scopeRequiredColumns...),
	},
	{
		name:            "mv_filter_apps",
		selectExpr:      "app, " + scopeProjection,
		whereExpr:       "app IS NOT NULL AND app != ''",
		uniqueIdx:       "app, " + scopeIdxColumns,
		requiredColumns: append([]string{"app"}, scopeRequiredColumns...),
	},
	{
		// Distinct raw User-Agent strings kept for compatibility/debug filtering.
		name:            "mv_filter_user_agents",
		selectExpr:      "user_agent, " + scopeProjection,
		whereExpr:       "user_agent IS NOT NULL AND user_agent != ''",
		uniqueIdx:       "user_agent, " + scopeIdxColumns,
		requiredColumns: append([]string{"user_agent"}, scopeRequiredColumns...),
	},
}

// filterMatViewKeyPairColumns maps the (idCol, nameCol) pair callers pass into
// GetDistinctKeyPairs to the per-dimension matview that pre-aggregates it.
var filterMatViewKeyPairColumns = map[[2]string]string{
	{"selected_key_id", "selected_key_name"}:     "mv_filter_selected_keys",
	{"virtual_key_id", "virtual_key_name"}:       "mv_filter_virtual_keys",
	{ModelRouterOrRuleID, ModelRouterOrRuleName}: "mv_filter_model_routers",
	{"team_id", "team_name"}:                     "mv_filter_teams",
	{"customer_id", "customer_name"}:             "mv_filter_customers",
	{"user_id", "user_name"}:                     "mv_filter_users",
	{"business_unit_id", "business_unit_name"}:   "mv_filter_business_units",
	{"project_id", "project_name"}:               "mv_filter_projects",
}

// filterMatViewDDL returns the CREATE MATERIALIZED VIEW statement for one filter view.
func filterMatViewDDL(v filterMatViewDef) string {
	if v.bodyOverride != "" {
		return fmt.Sprintf("CREATE MATERIALIZED VIEW IF NOT EXISTS %s AS %s", v.name, v.bodyOverride)
	}
	return fmt.Sprintf(
		"CREATE MATERIALIZED VIEW IF NOT EXISTS %s AS SELECT DISTINCT %s FROM logs WHERE timestamp >= NOW() - INTERVAL '%s' AND (%s)",
		v.name, v.selectExpr, filterDataMatViewWindow, v.whereExpr,
	)
}

// filterMatViewUniqueIdx returns a CONCURRENTLY-built unique index DDL for the
// view. CONCURRENTLY is required so the index can be created outside any
// transaction (matches the dedicated-conn ensureMatViews path) and avoids
// AccessExclusiveLock during repair.
func filterMatViewUniqueIdx(v filterMatViewDef) string {
	return fmt.Sprintf("CREATE UNIQUE INDEX CONCURRENTLY IF NOT EXISTS %s_uniq ON %s (%s)", v.name, v.name, v.uniqueIdx)
}

// filterMatViewUniqueIdxName is the canonical index name for v's unique index.
func filterMatViewUniqueIdxName(v filterMatViewDef) string {
	return v.name + "_uniq"
}

// filterMatViewScopeIdx returns a CONCURRENTLY-built BTREE index DDL that
// makes DAC-scoped queries index-only. Leading columns are the visibility
// dimensions so a query of the form
// `SELECT DISTINCT <dim> FROM <view> WHERE user_id IN (?)` can satisfy the
// predicate from the index. The unique index already covers the
// unscoped `SELECT DISTINCT <dim>` path via its leading-prefix scan, so
// this index is purely for the scoped path.
//
// CONCURRENTLY makes the build non-blocking; IF NOT EXISTS keeps repeated
// boots idempotent.
func filterMatViewScopeIdx(v filterMatViewDef) string {
	return fmt.Sprintf(
		"CREATE INDEX CONCURRENTLY IF NOT EXISTS %s_scope ON %s (%s)",
		v.name, v.name, scopeIdxColumns,
	)
}

// filterMatViewScopeIdxName is the canonical index name for v's scope index.
func filterMatViewScopeIdxName(v filterMatViewDef) string {
	return v.name + "_scope"
}

// filterMatViewRequiredColumns returns a defensive copy of the resolved
// column aliases used by repairMatViewShapes to detect drifted matviews.
// The list is declared explicitly on each filterMatViewDef so SQL fragments
// in selectExpr (e.g. COALESCE expressions containing commas) cannot poison
// the comparison against pg_attribute.
func filterMatViewRequiredColumns(v filterMatViewDef) []string {
	return append([]string(nil), v.requiredColumns...)
}

type matviewIndexDef struct {
	view   string
	name   string
	sql    string
	unique bool // true for the index that REFRESH MATERIALIZED VIEW CONCURRENTLY requires
}

// matviewUniqueIndexes enumerates every (matview, unique-index) pair this
// package manages. Required for REFRESH ... CONCURRENTLY. Built lazily so
// it always reflects the current filterMatViews list.
var matviewUniqueIndexes = func() []matviewIndexDef {
	defs := []matviewIndexDef{{
		view:   "mv_logs_hourly",
		name:   "mv_logs_hourly_uniq",
		sql:    mvLogsHourlyUniqueIdx,
		unique: true,
	}}
	for _, v := range filterMatViews {
		defs = append(defs, matviewIndexDef{
			view:   v.name,
			name:   filterMatViewUniqueIdxName(v),
			sql:    filterMatViewUniqueIdx(v),
			unique: true,
		})
	}
	return defs
}()

// matviewScopeIndexes enumerates the secondary BTREE indexes that make
// DAC-scoped reads on the per-dimension filter matviews cheap. The
// composite (user_id, team_id, virtual_key_id, customer_id,
// business_unit_id) is a covering index for
// the only column subset every filter-dropdown query selects, so
// Postgres can serve scoped DISTINCT queries via an index-only scan
// even when only the trailing columns are in the predicate. Filter
// matviews are small (one row per (dim, scope)) and dropdown queries
// are LIMIT-bounded, so the index-only fallback is acceptable for
// non-user-leading scope shapes without paying for per-column indexes
// on every REFRESH MATERIALIZED VIEW CONCURRENTLY. mv_logs_hourly is
// excluded: it is queried via applyMatViewFilters with many WHERE
// shapes (provider/model/status/object_type/key/team/etc.) where the
// planner is better served by bitmap-AND'ing the existing per-shape
// indexes than by an extra 3-column scope index.
var matviewScopeIndexes = func() []matviewIndexDef {
	defs := make([]matviewIndexDef, 0, len(filterMatViews))
	for _, v := range filterMatViews {
		defs = append(defs, matviewIndexDef{
			view: v.name,
			name: filterMatViewScopeIdxName(v),
			sql:  filterMatViewScopeIdx(v),
		})
	}
	return defs
}()

// matviewRequiredColumns drives repairMatViewShapes — any matview present in
// pg_catalog whose column set is missing one of these is treated as
// drifted-from-old-schema and dropped so it gets recreated below. Built
// lazily for the same reason as matviewUniqueIndexes.
var matviewRequiredColumns = func() map[string][]string {
	out := map[string][]string{
		"mv_logs_hourly": mvLogsHourlyRequiredColumns,
	}
	for _, v := range filterMatViews {
		out[v.name] = filterMatViewRequiredColumns(v)
	}
	return out
}()

// ---------------------------------------------------------------------------
// View lifecycle
// ---------------------------------------------------------------------------

// ensureMatViews creates materialized views and their unique indexes if they
// don't already exist. Called once on startup.
//
// Postgres-only — runs on a dedicated connection so the advisory lock + the
// CONCURRENTLY DDL all share one session and live outside any migration
// transaction. Multi-replica deployments serialize on the advisory lock so
// only one instance does the work. It shares the same advisory lock as
// refreshMatViews so startup create/repair cannot overlap a periodic refresh.
func ensureMatViews(ctx context.Context, db *gorm.DB) error {
	return ensureMatViewsLimited(ctx, db, matViewSessionLimits{})
}

// ensureMatViewsLimited is ensureMatViews with the operator's session limits
// applied to the dedicated connection.
func ensureMatViewsLimited(ctx context.Context, db *gorm.DB, limits matViewSessionLimits) error {
	if db.Dialector.Name() != "postgres" {
		return nil
	}

	sqlDB, err := db.DB()
	if err != nil {
		return fmt.Errorf("failed to get sql.DB for matview creation: %w", err)
	}

	conn, err := sqlDB.Conn(ctx)
	if err != nil {
		return fmt.Errorf("failed to get dedicated connection for matview creation: %w", err)
	}
	// discardConn drops the physical connection instead of pooling it, for the
	// same reason as in refreshMatViews: an unconfirmed unlock must end the session.
	discardConn := false
	defer func() {
		if discardConn {
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		}
		conn.Close()
	}()

	// Creating or repairing a view over logs runs far past the runtime pool's
	// statement_timeout, so it stays lifted here: a first build over a large table
	// is legitimately long. The client check still ends the work if this process
	// dies. Restored before the connection returns to the pool.
	restoreSession, err := limits.apply(ctx, conn, 0)
	if restoreSession != nil {
		defer func() {
			_ = postgresconn.RestoreStatementTimeoutOrDiscard(ctx, conn, restoreSession, matViewUnlockTimeout)
		}()
	}
	if err != nil {
		return fmt.Errorf("matview creation: %w", err)
	}

	// Acquire and release on contexts that outlive ctx, as in refreshMatViews: a
	// shutdown cancels ctx, and a lost reply or a failed unlock would otherwise
	// leave the lock held on a pooled session.
	lockCtx, cancelLock := context.WithTimeout(context.WithoutCancel(ctx), matViewUnlockTimeout)
	var acquired bool
	lockErr := conn.QueryRowContext(lockCtx, "SELECT pg_try_advisory_lock($1)", matviewRefreshAdvisoryLockKey).Scan(&acquired)
	cancelLock()
	if lockErr != nil {
		discardConn = true
		return fmt.Errorf("failed to try advisory lock for matview creation: %w", lockErr)
	}
	if !acquired {
		// Another replica is doing the work — nothing to do here.
		return nil
	}
	defer func() {
		unlockCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), matViewUnlockTimeout)
		defer cancel()
		if _, err := conn.ExecContext(unlockCtx, "SELECT pg_advisory_unlock($1)", matviewRefreshAdvisoryLockKey); err != nil {
			discardConn = true
		}
	}()

	if err := dropLegacyMatViews(ctx, conn); err != nil {
		return err
	}
	if err := repairMatViewShapes(ctx, conn); err != nil {
		return err
	}

	ddls := []string{mvLogsHourlyDDL}
	for _, v := range filterMatViews {
		ddls = append(ddls, filterMatViewDDL(v))
	}
	for _, ddl := range ddls {
		if _, err := conn.ExecContext(ctx, ddl); err != nil {
			return fmt.Errorf("failed to create materialized view: %w", err)
		}
	}

	if err := ensureMatViewUniqueIndexes(ctx, conn); err != nil {
		return err
	}

	return nil
}

// dropLegacyMatViews removes matviews from prior schema versions that no
// longer exist in this branch. CASCADE catches any lingering indexes.
func dropLegacyMatViews(ctx context.Context, conn *sql.Conn) error {
	for _, view := range legacyMatViewNames {
		if _, err := conn.ExecContext(ctx, "DROP MATERIALIZED VIEW IF EXISTS "+view+" CASCADE"); err != nil {
			return fmt.Errorf("failed to drop legacy matview %s: %w", view, err)
		}
		_ = forgetMatViewRefresh(ctx, conn, view)
	}
	return nil
}

// repairMatViewShapes drops every managed view whose columns no longer match
// matviewRequiredColumns so the create step rebuilds it in the current shape.
func repairMatViewShapes(ctx context.Context, conn *sql.Conn) error {
	for view, columns := range matviewRequiredColumns {
		needsRebuild, err := matViewNeedsRebuild(ctx, conn, view, columns)
		if err != nil {
			return err
		}
		if !needsRebuild {
			continue
		}
		if _, err := conn.ExecContext(ctx, "DROP MATERIALIZED VIEW IF EXISTS "+view+" CASCADE"); err != nil {
			return fmt.Errorf("failed to drop old-shape matview %s: %w", view, err)
		}
		// The rebuilt view must not be skipped on the old view's refresh record.
		_ = forgetMatViewRefresh(ctx, conn, view)
	}
	return nil
}

// matViewNeedsRebuild reports whether the view the name resolves to on this
// connection's search_path is missing a required column. Resolution goes
// through to_regclass rather than a bare relname match so a same-named view
// in another schema of the database (another tenant's, or a test schema
// beside production's), neither masks a missing view nor lends it columns.
func matViewNeedsRebuild(ctx context.Context, conn *sql.Conn, view string, requiredColumns []string) (bool, error) {
	var exists bool
	if err := conn.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1
			FROM pg_class
			WHERE relkind = 'm'
			  AND oid = to_regclass($1)
		)
	`, view).Scan(&exists); err != nil {
		return false, fmt.Errorf("failed to check matview %s existence: %w", view, err)
	}
	if !exists {
		return false, nil
	}

	rows, err := conn.QueryContext(ctx, `
		SELECT a.attname
		FROM pg_attribute a
		WHERE a.attrelid = to_regclass($1)
		  AND a.attnum > 0
		  AND NOT a.attisdropped
	`, view)
	if err != nil {
		return false, fmt.Errorf("failed to inspect matview %s columns: %w", view, err)
	}
	defer rows.Close()

	actual := make(map[string]struct{}, len(requiredColumns))
	for rows.Next() {
		var column string
		if err := rows.Scan(&column); err != nil {
			return false, fmt.Errorf("failed to scan matview %s column: %w", view, err)
		}
		actual[column] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return false, fmt.Errorf("failed to inspect matview %s columns: %w", view, err)
	}

	for _, column := range requiredColumns {
		if _, ok := actual[column]; !ok {
			return true, nil
		}
	}
	if len(actual) != len(requiredColumns) {
		return true, nil
	}
	return false, nil
}

// ensureMatViewUniqueIndexes builds the unique index each view needs for
// REFRESH MATERIALIZED VIEW CONCURRENTLY, then the scope indexes behind the
// DAC-scoped filter queries.
func ensureMatViewUniqueIndexes(ctx context.Context, conn *sql.Conn) error {
	_, _ = conn.ExecContext(ctx, "SET maintenance_work_mem = '512MB'")
	_, _ = conn.ExecContext(ctx, "SET max_parallel_maintenance_workers = 4")

	if err := ensureIndexes(ctx, conn, matviewUniqueIndexes); err != nil {
		return err
	}
	return ensureIndexes(ctx, conn, matviewScopeIndexes)
}

// ensureIndexes idempotently brings each index up: skips when the index
// already exists and is valid, otherwise drops any prior invalid version
// (CONCURRENTLY, no blocking) and rebuilds via the supplied DDL. The
// unique flag tightens the validity check for indexes used by REFRESH
// MATERIALIZED VIEW CONCURRENTLY, which requires `indisunique`.
func ensureIndexes(ctx context.Context, conn *sql.Conn, defs []matviewIndexDef) error {
	for _, idx := range defs {
		validityExpr := "pi.indisvalid"
		if idx.unique {
			validityExpr = "pi.indisvalid AND pi.indisunique"
		}
		// The view is resolved through the search_path (to_regclass), and an
		// index lives in its table's schema, so this sees only the index on
		// the view this connection would refresh, not a same-named one in
		// another schema, which would otherwise count as ready and leave the
		// real view without the unique index REFRESH CONCURRENTLY needs.
		readyQuery := fmt.Sprintf(`
			SELECT COALESCE(bool_and(%s), false)
			FROM pg_index pi
			JOIN pg_class ic ON ic.oid = pi.indexrelid
			WHERE pi.indrelid = to_regclass($1)
			  AND ic.relname = $2
		`, validityExpr)
		var indexReady bool
		if err := conn.QueryRowContext(ctx, readyQuery, idx.view, idx.name).Scan(&indexReady); err != nil {
			return fmt.Errorf("failed to check matview index %s validity: %w", idx.name, err)
		}
		if !indexReady {
			// A build another node is still running reads as INVALID too; wait
			// for it rather than drop it (see pgWaitForIndexBuild).
			waited, err := pgWaitForIndexBuild(ctx, conn, idx.name)
			if err != nil {
				return err
			}
			if waited {
				if err := conn.QueryRowContext(ctx, readyQuery, idx.view, idx.name).Scan(&indexReady); err != nil {
					return fmt.Errorf("failed to check matview index %s validity: %w", idx.name, err)
				}
			}
		}
		if indexReady {
			continue
		}

		if _, err := conn.ExecContext(ctx, "DROP INDEX CONCURRENTLY IF EXISTS "+idx.name); err != nil {
			return fmt.Errorf("failed to drop invalid matview index %s: %w", idx.name, err)
		}
		if _, err := conn.ExecContext(ctx, idx.sql); err != nil {
			return fmt.Errorf("failed to create matview index %s: %w", idx.name, err)
		}
	}
	return nil
}

// allMatViewNames returns the names of every materialized view this package
// manages, in refresh order (hourly first so dashboards prioritize over
// filter-dropdown freshness).
func allMatViewNames() []string {
	names := []string{"mv_logs_hourly"}
	for _, v := range filterMatViews {
		names = append(names, v.name)
	}
	return names
}

// filterRotation advances each refresh pass so a run that is consistently cut
// short by its deadline does not always starve the same tail views. mv_logs_hourly
// stays pinned first (dashboards depend on it); only the filter views rotate.
var filterRotation atomic.Uint64

// matViewRefreshOrder returns the views to refresh for one pass. mv_logs_hourly is
// always first; the filter views start at a rotating offset so that if only the
// first N views fit inside the timeout, a different subset makes progress each tick
// instead of the last ones never refreshing again.
func matViewRefreshOrder() []string {
	names := []string{"mv_logs_hourly"}
	if len(filterMatViews) == 0 {
		return names
	}
	offset := int(filterRotation.Add(1)-1) % len(filterMatViews)
	for i := range filterMatViews {
		names = append(names, filterMatViews[(offset+i)%len(filterMatViews)].name)
	}
	return names
}

// matViewRefreshSafetyInterval forces a periodic refresh even when
// pg_stat_user_tables shows no DML on `logs`. This guards against two
// edge cases:
//  1. The 30-day window in mv_filter_* — old rows aging past the cutoff need
//     to be evicted from the matview even on write-quiet clusters.
//  2. Any drift if the stat collector lags or undercounts.
//
// 10 minutes is short enough that aged-out filter values disappear within an
// acceptable window, long enough that idle clusters do ~6 refreshes/hour
// instead of 120.
const matViewRefreshSafetyInterval = 10 * time.Minute

// matViewUnlockTimeout bounds the advisory-unlock statement that runs after a
// refresh pass, including one cut short by its own deadline.
const matViewUnlockTimeout = 5 * time.Second

const (
	// matViewServerTimeoutGrace is how far past the pass's client deadline the
	// server-side statement_timeout fires. The client cancel normally wins; the
	// server timeout is the backstop for a client that died.
	matViewServerTimeoutGrace = 30 * time.Second

	// matViewClientCheckInterval is how often a backend running a matview
	// statement checks that its client is still connected. When the pod is gone
	// the statement aborts, the session ends, and the refresh lock frees.
	matViewClientCheckInterval = 10 * time.Second

	// matViewIdleSessionTimeout ends a matview session that sits idle this long.
	// A live pass only idles between its own statements, for well under this.
	// It covers a client that vanished without closing its socket (node loss):
	// the client check never fires then, and once the statement timeout cancels
	// the statement, the idle session would otherwise hold the session-scoped
	// refresh lock until TCP keepalives fail, which can take hours.
	matViewIdleSessionTimeout = time.Minute
)

// matViewSessionLimits are the bounds applied to every session that holds the
// matview refresh lock. The zero value applies only the built-in bounds.
type matViewSessionLimits struct {
	// tempFileLimit is the configured temp_file_limit; empty leaves it unchanged.
	tempFileLimit string
	// idleSessionTimeout overrides matViewIdleSessionTimeout when non-zero.
	idleSessionTimeout time.Duration
	logger             schemas.Logger
	// deniedWarned makes the "role may not set temp_file_limit" warning fire
	// once per store instead of on every pass. Nil skips the warning.
	deniedWarned *atomic.Bool
	// clientCheckWarned makes the "platform cannot check client sockets"
	// warning fire once per store. Nil skips the warning.
	clientCheckWarned *atomic.Bool
}

// apply bounds conn for matview maintenance. statementTimeout zero leaves the
// server statement timeout off. See postgresconn.BoundMaintenanceSession for
// the restore contract.
func (l matViewSessionLimits) apply(ctx context.Context, conn *sql.Conn, statementTimeout time.Duration) (func(context.Context) error, error) {
	idleTimeout := matViewIdleSessionTimeout
	if l.idleSessionTimeout > 0 {
		idleTimeout = l.idleSessionTimeout
	}
	restore, result, err := postgresconn.BoundMaintenanceSession(ctx, conn, postgresconn.MaintenanceSessionOptions{
		StatementTimeout:    statementTimeout,
		ClientCheckInterval: matViewClientCheckInterval,
		IdleSessionTimeout:  idleTimeout,
		TempFileLimit:       l.tempFileLimit,
	})
	if result.TempFileLimitDenied && l.logger != nil && l.deniedWarned != nil && l.deniedWarned.CompareAndSwap(false, true) {
		l.logger.Warn(fmt.Sprintf("logstore: matview_refresh_temp_file_limit %q not applied: the database role may not set temp_file_limit (grant it with GRANT SET ON PARAMETER temp_file_limit TO <role>)", l.tempFileLimit))
	}
	if result.ClientCheckUnsupported && l.logger != nil && l.clientCheckWarned != nil && l.clientCheckWarned.CompareAndSwap(false, true) {
		l.logger.Warn("logstore: client_connection_check_interval not applied: the database server's platform cannot check client sockets, so a matview refresh from a killed pod runs until statement_timeout")
	}
	return restore, err
}

// matViewServerStatementTimeout returns the server-side statement timeout for a
// refresh pass bounded by ctx: the time left before ctx's deadline plus
// matViewServerTimeoutGrace. Without a deadline it returns zero (no timeout).
func matViewServerStatementTimeout(ctx context.Context) time.Duration {
	deadline, ok := ctx.Deadline()
	if !ok {
		return 0
	}
	left := time.Until(deadline)
	if left < 0 {
		left = 0
	}
	return left + matViewServerTimeoutGrace
}

// matViewRefreshGate tracks the last-seen activity counter on `logs` from
// pg_stat_user_tables so refreshMatViews can short-circuit when nothing has
// changed. Per-process state — multi-replica deployments still serialize via
// the advisory lock.
type matViewRefreshGate struct {
	mu           sync.Mutex
	lastActivity int64
	lastForcedAt time.Time
	initialized  bool
}

var refreshGate matViewRefreshGate

// logsActivityCounter returns the cumulative INSERT+UPDATE+DELETE count for
// the `logs` table from pg_stat_user_tables. The stat collector is eventually
// consistent (lags a few seconds under load) which is fine for the periodic
// refresh tick.
//
// Returns (0, false) if the row is missing (fresh DB before any writes) or the
// query fails — callers treat that as "fall back to always-refresh."
func logsActivityCounter(ctx context.Context, conn *sql.Conn) (int64, bool) {
	var activity sql.NullInt64
	err := conn.QueryRowContext(ctx, `
		SELECT COALESCE(n_tup_ins, 0) + COALESCE(n_tup_upd, 0) + COALESCE(n_tup_del, 0)
		FROM pg_stat_user_tables
		WHERE relname = 'logs' AND schemaname = current_schema()
	`).Scan(&activity)
	if err != nil || !activity.Valid {
		return 0, false
	}
	return activity.Int64, true
}

// shouldSkip reports whether refreshMatViews can no-op for this tick.
// Returns true only when (a) we have a baseline from a prior refresh,
// (b) the activity counter is unchanged, AND (c) we're inside the safety
// interval. Any uncertainty falls through to "do the refresh."
func (g *matViewRefreshGate) shouldSkip(currentActivity int64, currentActivityOK bool) bool {
	if !currentActivityOK {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.initialized {
		return false
	}
	if time.Since(g.lastForcedAt) >= matViewRefreshSafetyInterval {
		return false
	}
	return currentActivity == g.lastActivity
}

// markRefreshed records a successful refresh. activityAtStart is the counter
// captured BEFORE the refresh ran — using it (rather than the post-refresh
// counter) ensures writes that landed during the refresh are picked up on the
// next tick.
func (g *matViewRefreshGate) markRefreshed(activityAtStart int64, activityOK bool) {
	if !activityOK {
		// We refreshed but couldn't read the counter — keep state uninitialized so
		// the next tick will refresh again rather than silently skipping forever.
		return
	}
	g.mu.Lock()
	g.lastActivity = activityAtStart
	g.lastForcedAt = time.Now()
	g.initialized = true
	g.mu.Unlock()
}

// refreshMatViews refreshes all materialized views concurrently (non-blocking
// for readers). Uses a PostgreSQL advisory try-lock so that in multi-replica
// deployments only one instance refreshes at a time — others skip silently and
// try again on their next scheduled tick.
//
// Also short-circuits when pg_stat_user_tables reports no INSERT/UPDATE/DELETE
// on `logs` since the last refresh. A periodic safety-interval refresh runs
// regardless so the rolling 30-day filter window evicts aged-out rows.
//
// minGap is the cluster-wide spacing between refreshes of one view: a view whose
// last successful refresh, by any replica, finished less than minGap ago is
// skipped (see matViewRefreshStateDDL). Callers pass matview_refresh_interval;
// zero refreshes every view regardless, for repair paths that must not trust the
// record.
func refreshMatViews(ctx context.Context, db *gorm.DB, minGap time.Duration) error {
	return refreshMatViewsLimited(ctx, db, minGap, matViewSessionLimits{})
}

// refreshMatViewsLimited is refreshMatViews with the operator's session limits
// applied to the dedicated connection.
func refreshMatViewsLimited(ctx context.Context, db *gorm.DB, minGap time.Duration, limits matViewSessionLimits) error {
	sqlDB, err := db.DB()
	if err != nil {
		return fmt.Errorf("failed to get sql.DB for matview refresh: %w", err)
	}

	// Use a dedicated connection so lock/unlock/refresh all run on the same session.
	conn, err := sqlDB.Conn(ctx)
	if err != nil {
		return fmt.Errorf("failed to get dedicated connection for matview refresh: %w", err)
	}
	// discardConn forces database/sql to drop the underlying physical connection
	// rather than return it to the pool. Needed when the advisory unlock could not
	// be confirmed: the lock is session-scoped, and sql.Conn.Close() only returns
	// the connection to the pool — it does not end the Postgres session, so a
	// leaked lock would otherwise block every future refresh on every replica.
	discardConn := false
	defer func() {
		if discardConn {
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		}
		conn.Close()
	}()

	// REFRESH ... CONCURRENTLY over logs outlives the runtime pool's
	// statement_timeout; the pass is bounded by ctx (the refresh timeout). ctx
	// dies with this process, so the server gets its own bound too: a statement
	// timeout a little past ctx's deadline, plus the client check, both of which
	// still stop a REFRESH whose pod was killed mid-pass. Restored before the
	// deferred close returns the connection; a failed restore discards it instead.
	restoreSession, err := limits.apply(ctx, conn, matViewServerStatementTimeout(ctx))
	if restoreSession != nil {
		defer func() {
			_ = postgresconn.RestoreStatementTimeoutOrDiscard(ctx, conn, restoreSession, matViewUnlockTimeout)
		}()
	}
	if err != nil {
		return fmt.Errorf("matview refresh: %w", err)
	}

	// Activity check happens before the advisory lock so write-quiet replicas
	// don't even contend for it. Capture the counter BEFORE refreshing — any
	// writes that land during refresh will bump it again and trigger the next
	// tick.
	activityAtStart, activityOK := logsActivityCounter(ctx, conn)
	if refreshGate.shouldSkip(activityAtStart, activityOK) {
		return nil
	}

	// Bail out before touching the lock if the budget is already spent — no
	// statement reaches the server, so there is nothing to clean up.
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("matview refresh budget exhausted before acquiring advisory lock: %w", err)
	}

	// Try to acquire advisory lock; skip refresh if another replica holds it.
	//
	// Run this on a context that outlives ctx. If ctx were cancelled mid-flight the
	// server could still have taken the lock while the client gave up reading the
	// reply — leaving the lock held on a session that then returns to the pool, with
	// no unlock registered. Bounding it separately keeps acquisition atomic from the
	// caller's point of view.
	lockCtx, cancelLock := context.WithTimeout(context.WithoutCancel(ctx), matViewUnlockTimeout)
	var acquired bool
	lockErr := conn.QueryRowContext(lockCtx, "SELECT pg_try_advisory_lock($1)", matviewRefreshAdvisoryLockKey).Scan(&acquired)
	cancelLock()
	if lockErr != nil {
		// The statement may or may not have reached the server. Drop the session so
		// Postgres releases anything it did acquire.
		discardConn = true
		return fmt.Errorf("failed to try advisory lock for matview refresh: %w", lockErr)
	}
	if !acquired {
		return nil // another replica is refreshing
	}
	defer func() {
		// Release the lock on a context that outlives ctx. When a refresh is cut
		// short by its deadline, ctx is already expired by the time this runs, so
		// reusing it would fail the unlock every single time.
		unlockCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), matViewUnlockTimeout)
		defer cancel()
		if _, err := conn.ExecContext(unlockCtx, "SELECT pg_advisory_unlock($1)", matviewRefreshAdvisoryLockKey); err != nil {
			// Could not confirm the release. Drop the session so Postgres reclaims
			// the lock rather than leaving it held on a pooled connection.
			discardConn = true
		}
	}()

	// A failed REFRESH leaves the existing view intact (CONCURRENTLY builds into a
	// temp table and diffs at commit), so readers keep working against slightly
	// staler data. One view failing for its own reason must not starve the others,
	// so the pass continues; it stops only once the deadline has passed, since every
	// later statement would fail the same way. markRefreshed is skipped on any
	// failure so the next tick sees a changed activity counter and retries.
	//
	// Views another replica refreshed within minGap are skipped, so passes across
	// the cluster are spaced by the interval instead of running back to back. If
	// the record cannot be read every view is refreshed and nothing is recorded.
	fresh, recordOK := recentlyRefreshedMatViews(ctx, conn, minGap)
	var refreshErrs []error
	for _, view := range matViewRefreshOrder() {
		if fresh[view] {
			continue
		}
		// statement_timeout counts per statement, so shrink it to what is left of
		// the pass before each view: the server then ends the whole pass shortly
		// after its deadline, not one full budget per view.
		if timeout := matViewServerStatementTimeout(ctx); timeout > 0 {
			if _, err := conn.ExecContext(ctx, "SELECT set_config('statement_timeout', $1, false)", fmt.Sprintf("%d", timeout.Milliseconds())); err != nil {
				refreshErrs = append(refreshErrs, fmt.Errorf("failed to bound refresh of %s: %w", view, err))
				break
			}
		}
		if recordOK {
			recordMatViewRefreshStart(ctx, sqlDB, view)
		}
		started := time.Now()
		_, err := conn.ExecContext(ctx, "REFRESH MATERIALIZED VIEW CONCURRENTLY "+view)
		if recordOK {
			recordMatViewRefreshEnd(ctx, sqlDB, view, time.Since(started), err)
		}
		if err != nil {
			refreshErrs = append(refreshErrs, fmt.Errorf("failed to refresh %s: %w", view, err))
			if ctx.Err() != nil {
				break
			}
		}
	}
	if len(refreshErrs) > 0 {
		return errors.Join(refreshErrs...)
	}
	refreshGate.markRefreshed(activityAtStart, activityOK)
	return nil
}

// matViewTimeoutWarnAfter is how many passes in a row must hit their timeout
// before the refresher reports that the views have stopped refreshing. One
// timeout can be a slow moment; two in a row means the pass does not fit.
const matViewTimeoutWarnAfter = 2

// matViewTickState is the refresher's state across ticks.
type matViewTickState struct {
	limits matViewSessionLimits
	// consecutiveTimeouts counts passes in a row that ended on their deadline.
	consecutiveTimeouts int
	// warned is set once the current streak has been reported.
	warned bool
}

// recordOutcome updates the timeout streak with whether one pass ran out its
// deadline and reports whether the streak just reached matViewTimeoutWarnAfter,
// so the warning is logged once per streak. Any pass that does not time out
// ends the streak.
func (s *matViewTickState) recordOutcome(timedOut bool) bool {
	if !timedOut {
		s.consecutiveTimeouts = 0
		s.warned = false
		return false
	}
	s.consecutiveTimeouts++
	if s.consecutiveTimeouts >= matViewTimeoutWarnAfter && !s.warned {
		s.warned = true
		return true
	}
	return false
}

// startMatViewRefresher launches a background goroutine that periodically
// refreshes materialized views. If readyFlag is provided and not yet true,
// it will be set to true on the first successful refresh (recovery path when
// the initial refresh failed). Returns a stop function for graceful shutdown.
// A non-positive interval means maintenance is disabled: no goroutine starts
// and the stop function is a no-op. The stop function waits for the goroutine
// to exit; it does not cancel a running pass, so cancel ctx first to end one.
func startMatViewRefresher(ctx context.Context, db *gorm.DB, interval, timeout time.Duration, logger schemas.Logger, readyFlag *atomic.Bool, limits matViewSessionLimits) func() {
	if interval <= 0 {
		return func() {}
	}
	stopCh := make(chan struct{})
	done := make(chan struct{})
	gate := newMigrationLockProbe(db, logger)
	state := &matViewTickState{limits: limits}
	go func() {
		defer close(done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				runMatViewRefreshTick(ctx, db, gate, interval, timeout, logger, readyFlag, state)
			case <-ctx.Done():
				return
			case <-stopCh:
				return
			}
		}
	}()
	var once sync.Once
	return func() {
		once.Do(func() { close(stopCh) })
		<-done
	}
}

// runMatViewRefreshTick is one iteration of the refresher. It is skipped
// entirely while another node holds the migration lock: REFRESH MATERIALIZED
// VIEW CONCURRENTLY reads the logs table, and any reader queued ahead of a
// pending ALTER TABLE stalls that ALTER and everything queued behind it.
// state carries the session limits and the timeout streak across ticks; nil
// uses no limits and tracks no streak.
func runMatViewRefreshTick(ctx context.Context, db *gorm.DB, gate *migrationLockProbe, interval, timeout time.Duration, logger schemas.Logger, readyFlag *atomic.Bool, state *matViewTickState) {
	if state == nil {
		state = &matViewTickState{}
	}
	if gate.inProgress(ctx) {
		logger.Debug("logstore: skipping matview refresh tick, migration lock is held by another node")
		return
	}
	// Bound each tick. refreshMatViews holds a pooled connection and a
	// session advisory lock across REFRESH MATERIALIZED VIEW CONCURRENTLY
	// for every view; without a deadline one pathological refresh keeps the
	// lock forever, and every other replica's pg_try_advisory_lock then
	// fails silently, leaving matviews permanently stale.
	started := time.Now()
	tickCtx, cancel := context.WithTimeout(ctx, timeout)
	err := refreshMatViewsLimited(tickCtx, db, interval, state.limits)
	timedOut := err != nil && errors.Is(tickCtx.Err(), context.DeadlineExceeded)
	cancel()
	elapsed := time.Since(started)
	if ctx.Err() != nil {
		return // the store is shutting down; a cancelled pass is expected
	}
	if state.recordOutcome(timedOut) {
		logger.Error(fmt.Sprintf("logstore: matview refresh hit its %s timeout %d times in a row, so the materialized views are not being refreshed and dashboards are stale; raise matview_refresh_timeout (max %s) or set matview_refresh_interval to \"off\"",
			timeout, state.consecutiveTimeouts, maxMatViewRefreshTimeout))
	}

	switch {
	case err != nil:
		logger.Warn(fmt.Sprintf("logstore: matview refresh failed after %s: %s", elapsed.Round(time.Millisecond), err))
	case readyFlag != nil && !readyFlag.Load():
		logger.Info("logstore: materialized views are ready (recovered)")
		readyFlag.Store(true)
	}
	// A refresh slower than the interval means the refresher itself is the
	// bottleneck — surface it rather than letting ticks silently coalesce.
	if elapsed > interval {
		logger.Warn(fmt.Sprintf("logstore: matview refresh took %s, longer than the %s refresh interval; consider raising matview_refresh_interval",
			elapsed.Round(time.Millisecond), interval))
	}
}

// canUseMatViewFilters returns true if the given filters can be served from
// mv_logs_hourly. Per-row filters (content search, request ID, parent request ID,
// session ID, metadata, numeric ranges) require the raw logs table.
//
// GroupSessions needs no test of its own: grouping only collapses rows when
// SessionGroupingActive() holds, which requires RootsOnly, and RootsOnly is
// already rejected below. Testing it as well would push group_sessions=true with
// roots_only=false onto the raw COUNT path, where grouping does nothing and the
// matview's answer is the same. TestSessionGroupingActiveImpliesRootsOnly pins
// the implication this relies on.
func canUseMatViewFilters(f SearchFilters) bool {
	return f.ContentSearch == "" &&
		f.RequestID == "" &&
		f.ParentRequestID == "" &&
		f.SessionID == "" &&
		f.AgentCorrelationID == "" &&
		// Agent filtering correlates through per-row session IDs (see
		// applyAgentContextFilter), which the hourly view does not carry.
		len(f.AgentNames) == 0 &&
		!f.RootsOnly &&
		len(f.MetadataFilters) == 0 &&
		f.RealtimeInputItemID == "" &&
		canUseMatViewStatusFilter(f.Status) &&
		len(f.RoutingEngineUsed) == 0 &&
		len(f.ToolCallNames) == 0 &&
		len(f.StopReasons) == 0 &&
		len(f.ComplexityTiers) == 0 &&
		len(f.ComplexityMechanisms) == 0 &&
		f.MinLatency == nil && f.MaxLatency == nil &&
		f.MinTokens == nil && f.MaxTokens == nil &&
		f.MinCost == nil && f.MaxCost == nil &&
		!f.MissingCostOnly &&
		!f.SafeguardClassifierOnly &&
		len(f.CacheHitTypes) == 0 &&
		len(f.ErrorTypes) == 0 && len(f.ErrorCodes) == 0 && len(f.StatusCodes) == 0 &&
		len(f.GuardrailOutcomes) == 0 &&
		len(f.GuardrailActions) == 0 && len(f.GuardrailRuleIDs) == 0 && len(f.GuardrailProfileIDs) == 0 && len(f.GuardrailPhases) == 0 &&
		len(f.UserAgents) == 0 &&
		// A topic is a membership test against the assignments table, which
		// the hourly view does not carry.
		len(f.TopicIDs) == 0 &&
		len(f.TeamIDs) == 0 &&
		len(f.BusinessUnitIDs) == 0 &&
		len(f.CustomerIDs) == 0 &&
		len(f.EntityIDs) == 0 &&
		// The hourly views group by object_type only; a passthrough row stored under its inferred
		// type is told apart by is_passthrough, which they do not carry.
		!slices.ContainsFunc(f.Objects, IsPassthroughObjectType)
}

// canUseMatViewStatusFilter reports whether every requested status is terminal,
// the only statuses the matviews aggregate.
func canUseMatViewStatusFilter(statuses []string) bool {
	for _, status := range statuses {
		if !isTerminalLogStatus(status) {
			return false
		}
	}
	return true
}

// isTerminalLogStatus reports whether status is one of terminalLogStatuses.
func isTerminalLogStatus(status string) bool {
	for _, terminalStatus := range terminalLogStatuses {
		if status == terminalStatus {
			return true
		}
	}
	return false
}

// canUseMatView checks both that materialized views are ready (created and
// populated) and that the given filters are eligible for the matview path.
// This prevents queries from hitting non-existent views during the startup
// window between migration (which drops old views) and ensureMatViews (which
// recreates them asynchronously).
func (s *RDBLogStore) canUseMatView(f SearchFilters) bool {
	return s.matViewsReady.Load() && canUseMatViewFilters(f)
}

// canUseMatViewHistogram reports whether a histogram can read mv_logs_hourly: its buckets must be
// whole hours on whole-hour boundaries, which a zone offset like +05:30 breaks.
func (s *RDBLogStore) canUseMatViewHistogram(ctx context.Context, f SearchFilters, bucketSizeSeconds int64) bool {
	return !rawLogReads(ctx) && s.canUseMatView(f) && bucketSizeSeconds >= 3600 &&
		newBucketGrid(ctx, f.StartTime, f.EndTime, bucketSizeSeconds).hourAligned() && s.matViewHoursOnUTCHours(ctx)
}

// matViewHoursOnUTCHours reports whether date_trunc('hour') lands on whole UTC hours. It follows the
// session TimeZone, so a server in a zone like Asia/Kolkata builds mv_logs_hourly on :30 boundaries.
func (s *RDBLogStore) matViewHoursOnUTCHours(ctx context.Context) bool {
	switch s.matViewHourGrid.Load() {
	case 1:
		return true
	case 2:
		return false
	}
	var phase int64
	if err := s.db.WithContext(ctx).Raw("SELECT CAST(EXTRACT(EPOCH FROM date_trunc('hour', now())) AS BIGINT) % 3600").Scan(&phase).Error; err != nil {
		return false
	}
	if phase == 0 {
		s.matViewHourGrid.Store(1)
		return true
	}
	s.matViewHourGrid.Store(2)
	return false
}

// freshAggregateMatViewMinWindow is the minimum time-range size that justifies
// serving user-visible aggregates (e.g. /api/logs/stats totals, /api/logs
// pagination counts) from the materialized view. Below this, the raw `logs`
// table is fast enough and avoids the refresh-interval freshness lag that would
// otherwise cause counts to disagree with the row-list view — a visible
// inconsistency on short, low-traffic windows.
const freshAggregateMatViewMinWindow = 24 * time.Hour

// canUseMatViewForFreshAggregate narrows canUseMatView with a time-window check.
// The matview wins on long ranges (multi-day aggregations would otherwise
// require a full-table scan) but loses on short ranges, where raw aggregation
// is cheap and the staleness becomes visible. Only fully unbounded ranges
// (both StartTime and EndTime nil) are treated as matview-safe — a half-bounded
// range has no measurable width and could still be a short window.
//
// Used by /api/logs/stats (full metric payload), /api/logs (pagination total
// count), and the model/user/dimension ranking readers so all those surfaces
// stay consistent on the same window.
func (s *RDBLogStore) canUseMatViewForFreshAggregate(f SearchFilters) bool {
	if !s.canUseMatView(f) {
		return false
	}
	if f.StartTime == nil && f.EndTime == nil {
		return true
	}
	if f.StartTime == nil || f.EndTime == nil {
		return false
	}
	return f.EndTime.Sub(*f.StartTime) >= freshAggregateMatViewMinWindow
}

// canServeFreshAggregate is canUseMatViewForFreshAggregate for one caller: a row scope the views
// cannot apply (see WithRawLogReads) reads the raw table.
func (s *RDBLogStore) canServeFreshAggregate(ctx context.Context, f SearchFilters) bool {
	return !rawLogReads(ctx) && s.canUseMatViewForFreshAggregate(f)
}

// ---------------------------------------------------------------------------
// Mat-view filter helpers
// ---------------------------------------------------------------------------

// applyMatViewFilters builds WHERE clauses for queries against mv_logs_hourly.
// Callers are responsible for starting from ScopedDB(ctx) when row
// visibility should be respected; this helper only adds the matview
// filter predicates.
func (s *RDBLogStore) applyMatViewFilters(q *gorm.DB, f SearchFilters) *gorm.DB {
	return applyMatViewFiltersOnly(q, f)
}

// applyMatViewFiltersOnly builds WHERE clauses for queries against
// mv_logs_hourly without applying visibility. Kept separate so the visibility
// pass happens exactly once (at the entry point) and unit tests of the filter
// translation don't need a context.
func applyMatViewFiltersOnly(q *gorm.DB, f SearchFilters) *gorm.DB {
	if f.StartTime != nil {
		q = q.Where("hour >= date_trunc('hour', ?::timestamptz)", *f.StartTime)
	}
	if f.EndTime != nil {
		q = q.Where("hour <= ?", *f.EndTime)
	}
	if len(f.Providers) > 0 {
		q = q.Where("provider IN ?", f.Providers)
	}
	if len(f.Models) > 0 {
		// Match either the wire model or the canonical model name, mirroring
		// applyFilters on the raw logs table, so matview aggregates and the raw
		// row list select the same population for a Models filter. The view
		// stores COALESCE(canonical_model_name, '') so unaliased buckets can
		// only match via model.
		q = q.Where("(model IN ? OR canonical_model_name IN ?)", f.Models, f.Models)
	}
	if len(f.Aliases) > 0 {
		q = q.Where("alias IN ?", f.Aliases)
	}
	if len(f.Status) > 0 {
		q = q.Where("status IN ?", f.Status)
	}
	if len(f.Objects) > 0 {
		q = q.Where("object_type IN ?", f.Objects)
	}
	if len(f.SelectedKeyIDs) > 0 {
		q = q.Where("selected_key_id IN ?", f.SelectedKeyIDs)
	}
	if len(f.VirtualKeyIDs) > 0 {
		q = q.Where("virtual_key_id IN ?", matViewDimensionIDs(f.VirtualKeyIDs))
	}
	q = applyModelRouterFilter(q, f)
	if len(f.TeamIDs) > 0 {
		q = q.Where("team_id IN ?", f.TeamIDs)
	}
	if len(f.CustomerIDs) > 0 {
		q = q.Where("customer_id IN ?", f.CustomerIDs)
	}
	if len(f.UserIDs) > 0 {
		q = q.Where("user_id IN ?", matViewDimensionIDs(f.UserIDs))
	}
	if len(f.BusinessUnitIDs) > 0 {
		q = q.Where("business_unit_id IN ?", f.BusinessUnitIDs)
	}
	if len(f.ProjectIDs) > 0 {
		q = q.Where("project_id IN ?", matViewDimensionIDs(f.ProjectIDs))
	}
	if len(f.Apps) > 0 {
		q = q.Where("app IN ?", f.Apps)
	}
	return q
}

// matViewDimensionIDs maps UnassignedDimensionID to the empty string, which is
// how mv_logs_hourly stores a NULL user, virtual key or project id.
func matViewDimensionIDs(ids []string) []string {
	rest, unassigned := splitUnassignedID(ids)
	if !unassigned {
		return ids
	}
	return append(rest, "")
}

// ---------------------------------------------------------------------------
// Mat-view query methods (called from rdb.go when dialect == "postgres")
// ---------------------------------------------------------------------------

// getCountFromMatView returns the total number of logs matching the filters
// by summing pre-aggregated counts from mv_logs_hourly.
//
// For time-bounded windows the count is hybrid: mv_logs_hourly rows are hourly
// buckets, so predicates on `hour` alone round the window out to full hours and
// count logs the (exact-range, raw-table) row list can never page to — the
// pagination total then disagrees with the visible rows. Instead, only buckets
// fully contained in [StartTime, EndTime] are summed from the matview, and the
// partial boundary buckets (at most one on each side) are counted from the raw
// logs table, where a timestamp-indexed scan over ≤2 hours of rows is cheap.
// The raw tail also sidesteps matview refresh lag at the newest edge of the
// window. The boundary count is restricted to the matview's terminal statuses
// when no status filter is present so both halves count the same population;
// in-flight (non-terminal) rows, which the row list shows but the matview
// cannot see, are then added back with a separate raw count over the exact
// window so total_count matches what the list can page to.
//
// All bucket-grid arithmetic happens in SQL, never in Go: date_trunc('hour',
// timestamptz) truncates in the session's TimeZone, so on servers with a
// fractional-hour offset (e.g. Asia/Kolkata, +05:30) buckets land on :30 UTC
// boundaries and a Go-side time.Truncate(time.Hour) would misalign with the
// grid, double-counting rows where the interior and slivers overlap.
func (s *RDBLogStore) getCountFromMatView(ctx context.Context, filters SearchFilters) (int64, error) {
	// The row list and the raw aggregate paths include in-flight rows, which
	// mv_logs_hourly structurally excludes; add them back from the raw table
	// (an equality scan on the indexed status column over the few in-flight
	// rows) so total_count matches the rows the list can actually page to.
	var nonTerminal int64
	if len(filters.Status) == 0 {
		var err error
		if nonTerminal, err = s.countRawNonTerminal(ctx, filters); err != nil {
			return 0, err
		}
	}

	// Time predicates are applied explicitly below; strip them from the copies
	// so the filter helpers only contribute the dimension predicates.
	dimFilters := filters
	dimFilters.StartTime, dimFilters.EndTime = nil, nil

	if isDegenerateHybridWindow(filters.StartTime, filters.EndTime) {
		// Short window (never matview-eligible via
		// canUseMatViewForFreshAggregate, but guard anyway): the boundary
		// slivers would overlap, so count the whole range raw.
		terminal, err := s.countRawTerminal(ctx, dimFilters,
			"timestamp >= ? AND timestamp <= ?", *filters.StartTime, *filters.EndTime)
		if err != nil {
			return 0, err
		}
		return terminal + nonTerminal, nil
	}

	var interior int64
	q := s.scopedLogsDB(ctx).Table("mv_logs_hourly")
	q = s.applyMatViewFilters(q, dimFilters)
	q = applyInteriorBucketWindow(q, filters.StartTime, filters.EndTime)
	if err := q.Select("COALESCE(SUM(count), 0)").Row().Scan(&interior); err != nil {
		return 0, err
	}

	sliverSQL, sliverArgs := boundarySliverWhere(filters.StartTime, filters.EndTime)
	if sliverSQL == "" {
		return interior + nonTerminal, nil
	}
	boundary, err := s.countRawTerminal(ctx, dimFilters, sliverSQL, sliverArgs...)
	if err != nil {
		return 0, err
	}
	return interior + boundary + nonTerminal, nil
}

// applyInteriorBucketWindow adds mv_logs_hourly predicates selecting only the
// hour buckets fully contained in the filter window. `hour >= start` admits a
// bucket only when its start lies at-or-after start (ceil semantics on the
// server's own grid); `hour < date_trunc(end)` excludes the partial bucket
// containing end (and, when end sits exactly on the grid, the untouched
// bucket that begins at end). Nil bounds contribute no predicate.
func applyInteriorBucketWindow(q *gorm.DB, start, end *time.Time) *gorm.DB {
	if start != nil {
		q = q.Where("hour >= ?", *start)
	}
	if end != nil {
		q = q.Where("hour < date_trunc('hour', ?::timestamptz)", *end)
	}
	return q
}

// boundarySliverWhere returns the raw-table predicate selecting the rows in
// the partial boundary bucket(s) that applyInteriorBucketWindow excluded.
// Head: rows at-or-after start whose bucket began before start. Tail: rows
// at-or-before end whose bucket is the one containing end (or starting at
// it). Each per-row date_trunc only runs inside a ≤1h timestamp-indexed
// range. Returns "" when the window has no bounds (no slivers exist). The two
// ranges cannot overlap as long as callers route windows shorter than 2h
// (isDegenerateHybridWindow) to a whole-range raw query instead.
func boundarySliverWhere(start, end *time.Time) (string, []any) {
	var conds []string
	var args []any
	if start != nil {
		conds = append(conds, "(timestamp >= ? AND timestamp < ? AND date_trunc('hour', timestamp) < ?::timestamptz)")
		args = append(args, *start, start.Add(time.Hour), *start)
	}
	if end != nil {
		conds = append(conds, "(timestamp > ? AND timestamp <= ? AND date_trunc('hour', timestamp) >= date_trunc('hour', ?::timestamptz))")
		args = append(args, end.Add(-time.Hour), *end, *end)
	}
	return strings.Join(conds, " OR "), args
}

// isDegenerateHybridWindow reports whether the window is too short for the
// interior/sliver split (the two slivers would overlap): both bounds set and
// less than two full hour buckets apart. Such windows are aggregated wholly
// from the raw table.
func isDegenerateHybridWindow(start, end *time.Time) bool {
	return start != nil && end != nil && end.Sub(*start) < 2*time.Hour
}

// countRawTerminal counts raw logs rows matching the dimension filters plus an
// explicit time predicate, restricted to terminal statuses when the filters do
// not already pin status — mirroring mv_logs_hourly's WHERE clause so hybrid
// counts sum a consistent population across the matview and raw halves.
func (s *RDBLogStore) countRawTerminal(ctx context.Context, dimFilters SearchFilters, timePredicate string, timeArgs ...any) (int64, error) {
	var count int64
	q := s.scopedLogsDB(ctx).Model(&Log{})
	q = s.applyFilters(q, dimFilters)
	q = q.Where(timePredicate, timeArgs...)
	if len(dimFilters.Status) == 0 {
		q = q.Where("status IN ?", terminalLogStatuses)
	}
	if err := q.Count(&count).Error; err != nil {
		return 0, err
	}
	return count, nil
}

// countRawNonTerminal counts in-flight rows matching the full filters (time
// predicates included, via applyFilters). Equality on the indexed status
// column keeps the cost proportional to the number of in-flight rows (bounded
// by request concurrency plus the logging plugin's 30-minute stale-row
// cleanup), not to the window size. Callers only invoke this when no status
// filter is set; an explicit status filter is terminal-only by matview
// eligibility and excludes in-flight rows on every path.
func (s *RDBLogStore) countRawNonTerminal(ctx context.Context, filters SearchFilters) (int64, error) {
	var count int64
	q := s.scopedLogsDB(ctx).Model(&Log{})
	q = s.applyFilters(q, filters)
	q = q.Where("status IN ?", nonTerminalLogStatuses)
	if err := q.Count(&count).Error; err != nil {
		return 0, err
	}
	return count, nil
}

// matViewStatsAgg holds the additive stat fields that the hybrid stats path
// sums across the matview interior and the raw boundary slivers. LatencySum is
// the total latency over counted rows (SUM(avg_latency*count) on the matview,
// SUM(latency) on raw), divided once at the end for the combined average.
type matViewStatsAgg struct {
	Count             int64   `gorm:"column:total_count"`
	SuccessCount      int64   `gorm:"column:success_count"`
	LatencySum        float64 `gorm:"column:latency_sum"`
	TotalTokens       int64   `gorm:"column:total_tokens"`
	PromptTokens      int64   `gorm:"column:prompt_tokens"`
	CompletionTokens  int64   `gorm:"column:completion_tokens"`
	TotalCost         float64 `gorm:"column:total_cost"`
	DirectCacheHits   int64   `gorm:"column:direct_cache_hits"`
	SemanticCacheHits int64   `gorm:"column:semantic_cache_hits"`
	CacheDebugCount   int64   `gorm:"column:cache_debug_count"`
}

// add accumulates b into a, summing every counter and total.
func (a *matViewStatsAgg) add(b matViewStatsAgg) {
	a.Count += b.Count
	a.SuccessCount += b.SuccessCount
	a.LatencySum += b.LatencySum
	a.TotalTokens += b.TotalTokens
	a.PromptTokens += b.PromptTokens
	a.CompletionTokens += b.CompletionTokens
	a.TotalCost += b.TotalCost
	a.DirectCacheHits += b.DirectCacheHits
	a.SemanticCacheHits += b.SemanticCacheHits
	a.CacheDebugCount += b.CacheDebugCount
}

// matViewInteriorStatsAgg sums the additive stat fields over the hour buckets
// fully contained in the window.
func (s *RDBLogStore) matViewInteriorStatsAgg(ctx context.Context, dimFilters SearchFilters, start, end *time.Time) (matViewStatsAgg, error) {
	var agg matViewStatsAgg
	q := s.scopedLogsDB(ctx).Table("mv_logs_hourly")
	q = s.applyMatViewFilters(q, dimFilters)
	q = applyInteriorBucketWindow(q, start, end)
	err := q.Select(`
		COALESCE(SUM(count), 0) AS total_count,
		COALESCE(SUM(success_count), 0) AS success_count,
		COALESCE(SUM(avg_latency * count), 0) AS latency_sum,
		COALESCE(SUM(total_tokens), 0) AS total_tokens,
		COALESCE(SUM(total_prompt_tokens), 0) AS prompt_tokens,
		COALESCE(SUM(total_completion_tokens), 0) AS completion_tokens,
		COALESCE(SUM(total_cost), 0) AS total_cost,
		COALESCE(SUM(direct_cache_hits), 0) AS direct_cache_hits,
		COALESCE(SUM(semantic_cache_hits), 0) AS semantic_cache_hits,
		COALESCE(SUM(cache_debug_count), 0) AS cache_debug_count
	`).Scan(&agg).Error
	return agg, err
}

// rawTerminalStatsAgg mirrors matViewInteriorStatsAgg over raw logs rows for
// an explicit time predicate (boundary slivers or a degenerate whole window),
// restricted to terminal statuses when no status filter is present so both
// halves of the hybrid aggregate the same population.
func (s *RDBLogStore) rawTerminalStatsAgg(ctx context.Context, dimFilters SearchFilters, timePredicate string, timeArgs ...any) (matViewStatsAgg, error) {
	var agg matViewStatsAgg
	q := s.scopedLogsDB(ctx).Model(&Log{})
	q = s.applyFilters(q, dimFilters)
	q = q.Where(timePredicate, timeArgs...)
	if len(dimFilters.Status) == 0 {
		q = q.Where("status IN ?", terminalLogStatuses)
	}
	err := q.Select(`
		COUNT(*) AS total_count,
		COALESCE(SUM(CASE WHEN status = 'success' THEN 1 ELSE 0 END), 0) AS success_count,
		COALESCE(SUM(latency), 0) AS latency_sum,
		COALESCE(SUM(total_tokens), 0) AS total_tokens,
		COALESCE(SUM(prompt_tokens), 0) AS prompt_tokens,
		COALESCE(SUM(completion_tokens), 0) AS completion_tokens,
		COALESCE(SUM(cost), 0) AS total_cost,
		COALESCE(SUM(CASE WHEN ` + cacheDebugJSONGuard + ` AND ` + cacheDebugHitTypeExpr + ` = 'direct' THEN 1 ELSE 0 END), 0) AS direct_cache_hits,
		COALESCE(SUM(CASE WHEN ` + cacheDebugJSONGuard + ` AND ` + cacheDebugHitTypeExpr + ` = 'semantic' THEN 1 ELSE 0 END), 0) AS semantic_cache_hits,
		COUNT(*) FILTER (WHERE ` + cacheDebugJSONGuard + `) AS cache_debug_count
	`).Scan(&agg).Error
	return agg, err
}

// getStatsFromMatView computes dashboard statistics (total requests, success
// rate, average latency, total tokens, total cost) from mv_logs_hourly using
// the same exact-range hybrid as getCountFromMatView: interior buckets from
// the matview, partial boundary buckets from the raw table, and in-flight
// rows added to TotalRequests. This keeps the stats total equal to the
// pagination total for the same filters (both halves of the same UI page).
// Latency is a weighted average across the combined population.
func (s *RDBLogStore) getStatsFromMatView(ctx context.Context, filters SearchFilters) (*SearchStats, error) {
	// Time predicates are applied explicitly; strip them so the filter helpers
	// only contribute dimension predicates.
	dimFilters := filters
	dimFilters.StartTime, dimFilters.EndTime = nil, nil

	var agg matViewStatsAgg
	if isDegenerateHybridWindow(filters.StartTime, filters.EndTime) {
		var err error
		agg, err = s.rawTerminalStatsAgg(ctx, dimFilters,
			"timestamp >= ? AND timestamp <= ?", *filters.StartTime, *filters.EndTime)
		if err != nil {
			return nil, err
		}
	} else {
		var err error
		agg, err = s.matViewInteriorStatsAgg(ctx, dimFilters, filters.StartTime, filters.EndTime)
		if err != nil {
			return nil, err
		}
		if sliverSQL, sliverArgs := boundarySliverWhere(filters.StartTime, filters.EndTime); sliverSQL != "" {
			boundary, err := s.rawTerminalStatsAgg(ctx, dimFilters, sliverSQL, sliverArgs...)
			if err != nil {
				return nil, err
			}
			agg.add(boundary)
		}
	}

	// TotalRequests includes in-flight rows, mirroring the raw GetStats path
	// (whose total count "includes processing status") and the pagination
	// total; rate denominators stay terminal-only, also mirroring raw.
	var nonTerminal int64
	if len(filters.Status) == 0 {
		var err error
		if nonTerminal, err = s.countRawNonTerminal(ctx, filters); err != nil {
			return nil, err
		}
	}

	completed := agg.Count
	var successRate, avgLatency float64
	if completed > 0 {
		successRate = float64(agg.SuccessCount) / float64(completed) * 100
		avgLatency = agg.LatencySum / float64(completed)
	}

	// User-facing success rate requires per-request fallback chain data which is not
	// available in the materialized view. Scanning the raw logs table on large datasets
	// (>100 GB) can take minutes, so the matview path uses the per-attempt success rate
	// as a fast approximation. Accurate chain-level computation runs in the raw-table path.

	stats := &SearchStats{
		TotalRequests:             completed + nonTerminal,
		SuccessRate:               successRate,
		UserFacingSuccessRate:     successRate,
		UserFacingTotalRequests:   completed, // matview approximation; no per-chain data available
		AverageLatency:            avgLatency,
		TotalTokens:               agg.TotalTokens,
		PromptTokens:              agg.PromptTokens,
		CompletionTokens:          agg.CompletionTokens,
		TotalCost:                 agg.TotalCost,
		CacheHitRateTotalRequests: &completed,
	}

	// Cache hits come from the same hybrid aggregate (materialized in
	// mv_logs_hourly for interior buckets, classified raw for the slivers) -
	// no more full-window raw scan. The cache metadata count reproduces
	// aggregateCacheHits' nil contract: when no row in the window carried
	// valid cache_debug JSON, the fields stay nil so they are omitted from
	// the JSON payload, matching the raw path.
	if agg.CacheDebugCount > 0 {
		direct, semantic := agg.DirectCacheHits, agg.SemanticCacheHits
		stats.DirectCacheHits = &direct
		stats.SemanticCacheHits = &semantic
	}

	return stats, nil
}

// getHistogramFromMatView returns time-bucketed request counts (total,
// success, error, cancelled) by re-aggregating hourly buckets from
// mv_logs_hourly. Like getCountFromMatView, boundary display buckets are
// exact-range: only hour buckets fully contained in the window come from the
// matview; rows in the partial boundary hour(s) are re-bucketed from the raw
// table, so the first and last bars only count in-window rows, matching the
// raw histogram path (which applies exact timestamp predicates). Both halves
// are terminal-only, mirroring the raw path's status restriction.
func (s *RDBLogStore) getHistogramFromMatView(ctx context.Context, filters SearchFilters, bucketSizeSeconds int64) (*HistogramResult, error) {
	type histAgg struct {
		BucketTimestamp int64 `gorm:"column:bucket_timestamp"`
		Total           int64 `gorm:"column:total"`
		Success         int64 `gorm:"column:success"`
		ErrorCount      int64 `gorm:"column:error_count"`
		CancelledCount  int64 `gorm:"column:cancelled_count"`
	}

	// Time predicates are applied explicitly; strip them so the filter helpers
	// only contribute dimension predicates.
	dimFilters := filters
	dimFilters.StartTime, dimFilters.EndTime = nil, nil

	acc := make(map[int64]*struct{ total, success, errCount, cancelledCount int64 })
	merge := func(rows []histAgg) {
		for _, r := range rows {
			b, ok := acc[r.BucketTimestamp]
			if !ok {
				b = &struct{ total, success, errCount, cancelledCount int64 }{}
				acc[r.BucketTimestamp] = b
			}
			b.total += r.Total
			b.success += r.Success
			b.errCount += r.ErrorCount
			b.cancelledCount += r.CancelledCount
		}
	}

	rawBucketed := func(timePredicate string, timeArgs ...any) ([]histAgg, error) {
		var rows []histAgg
		q := s.scopedLogsDB(ctx).Model(&Log{})
		q = s.applyFilters(q, dimFilters)
		q = q.Where(timePredicate, timeArgs...)
		q = q.Where("status IN ?", terminalLogStatuses)
		err := q.Select(fmt.Sprintf(`
			%s AS bucket_timestamp,
			COUNT(*) AS total,
			SUM(CASE WHEN status = 'success' THEN 1 ELSE 0 END) AS success,
			SUM(CASE WHEN status = 'error' THEN 1 ELSE 0 END) AS error_count,
			SUM(CASE WHEN status = 'cancelled' THEN 1 ELSE 0 END) AS cancelled_count
		`, newBucketGrid(ctx, filters.StartTime, filters.EndTime, bucketSizeSeconds).expr("postgres", "timestamp"))).
			Group("bucket_timestamp").
			Find(&rows).Error
		return rows, err
	}

	if isDegenerateHybridWindow(filters.StartTime, filters.EndTime) {
		// Window too short for the interior/sliver split (reachable here:
		// GetHistogram gates on canUseMatView, which has no window check).
		rows, err := rawBucketed("timestamp >= ? AND timestamp <= ?", *filters.StartTime, *filters.EndTime)
		if err != nil {
			return nil, err
		}
		merge(rows)
	} else {
		var results []histAgg
		q := s.scopedLogsDB(ctx).Table("mv_logs_hourly")
		q = s.applyMatViewFilters(q, dimFilters)
		q = applyInteriorBucketWindow(q, filters.StartTime, filters.EndTime)
		if err := q.Select(fmt.Sprintf(`
			%s AS bucket_timestamp,
			SUM(count) AS total,
			SUM(success_count) AS success,
			SUM(error_count) AS error_count,
			SUM(cancelled_count) AS cancelled_count
		`, newBucketGrid(ctx, filters.StartTime, filters.EndTime, bucketSizeSeconds).expr("postgres", "hour"))).
			Group("bucket_timestamp").
			Find(&results).Error; err != nil {
			return nil, err
		}
		merge(results)

		if sliverSQL, sliverArgs := boundarySliverWhere(filters.StartTime, filters.EndTime); sliverSQL != "" {
			rows, err := rawBucketed(sliverSQL, sliverArgs...)
			if err != nil {
				return nil, err
			}
			merge(rows)
		}
	}

	allTimestamps := newBucketGrid(ctx, filters.StartTime, filters.EndTime, bucketSizeSeconds).timestamps(filters.StartTime, filters.EndTime)
	if len(allTimestamps) == 0 {
		// No fully-bounded range to enumerate: return the populated buckets in
		// order, mirroring the raw path's unbounded-range behavior.
		keys := make([]int64, 0, len(acc))
		for ts := range acc {
			keys = append(keys, ts)
		}
		sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
		buckets := make([]HistogramBucket, 0, len(keys))
		for _, ts := range keys {
			a := acc[ts]
			buckets = append(buckets, HistogramBucket{
				Timestamp: time.Unix(ts, 0).UTC(),
				Count:     a.total,
				Success:   a.success,
				Error:     a.errCount,
				Cancelled: a.cancelledCount,
			})
		}
		return &HistogramResult{Buckets: buckets, BucketSizeSeconds: bucketSizeSeconds}, nil
	}

	buckets := make([]HistogramBucket, 0, len(allTimestamps))
	for _, ts := range allTimestamps {
		b := HistogramBucket{Timestamp: time.Unix(ts, 0).UTC()}
		if a, ok := acc[ts]; ok {
			b.Count = a.total
			b.Success = a.success
			b.Error = a.errCount
			b.Cancelled = a.cancelledCount
		}
		buckets = append(buckets, b)
	}
	return &HistogramResult{Buckets: buckets, BucketSizeSeconds: bucketSizeSeconds}, nil
}

// getTokenHistogramFromMatView returns time-bucketed token usage (prompt,
// completion, total, cached) from mv_logs_hourly.
func (s *RDBLogStore) getTokenHistogramFromMatView(ctx context.Context, filters SearchFilters, bucketSizeSeconds int64) (*TokenHistogramResult, error) {
	var results []struct {
		BucketTimestamp  int64 `gorm:"column:bucket_timestamp"`
		PromptTokens     int64 `gorm:"column:prompt_tokens"`
		CompletionTokens int64 `gorm:"column:completion_tokens"`
		TotalTokens      int64 `gorm:"column:total_tkns"`
		CachedReadTokens int64 `gorm:"column:cached_read_tokens"`
	}
	q := s.scopedLogsDB(ctx).Table("mv_logs_hourly")
	q = s.applyMatViewFilters(q, filters)
	if err := q.Select(fmt.Sprintf(`
		%s AS bucket_timestamp,
		SUM(total_prompt_tokens) AS prompt_tokens,
		SUM(total_completion_tokens) AS completion_tokens,
		SUM(total_tokens) AS total_tkns,
		SUM(total_cached_read_tokens) AS cached_read_tokens
	`, newBucketGrid(ctx, filters.StartTime, filters.EndTime, bucketSizeSeconds).expr("postgres", "hour"))).
		Group("bucket_timestamp").
		Order("bucket_timestamp ASC").
		Find(&results).Error; err != nil {
		return nil, err
	}

	resultMap := make(map[int64]int, len(results))
	for i, r := range results {
		resultMap[r.BucketTimestamp] = i
	}

	allTimestamps := newBucketGrid(ctx, filters.StartTime, filters.EndTime, bucketSizeSeconds).timestamps(filters.StartTime, filters.EndTime)
	buckets := make([]TokenHistogramBucket, 0, len(allTimestamps))
	for _, ts := range allTimestamps {
		b := TokenHistogramBucket{Timestamp: time.Unix(ts, 0).UTC()}
		if idx, ok := resultMap[ts]; ok {
			r := results[idx]
			b.PromptTokens = r.PromptTokens
			b.CompletionTokens = r.CompletionTokens
			b.TotalTokens = r.TotalTokens
			b.CachedReadTokens = r.CachedReadTokens
		}
		buckets = append(buckets, b)
	}
	return &TokenHistogramResult{Buckets: buckets, BucketSizeSeconds: bucketSizeSeconds}, nil
}

// getCostHistogramFromMatView returns time-bucketed cost data with per-model
// breakdown from mv_logs_hourly.
func (s *RDBLogStore) getCostHistogramFromMatView(ctx context.Context, filters SearchFilters, bucketSizeSeconds int64) (*CostHistogramResult, error) {
	var results []struct {
		BucketTimestamp int64          `gorm:"column:bucket_timestamp"`
		Model           string         `gorm:"column:model"`
		CanonicalName   sql.NullString `gorm:"column:canonical_name"`
		Cost            float64        `gorm:"column:cost"`
	}
	q := s.scopedLogsDB(ctx).Table("mv_logs_hourly")
	q = s.applyMatViewFilters(q, filters)
	if err := q.Select(fmt.Sprintf(`
		%s AS bucket_timestamp,
		model,
		MAX(NULLIF(canonical_model_name, '')) AS canonical_name,
		SUM(total_cost) AS cost
	`, newBucketGrid(ctx, filters.StartTime, filters.EndTime, bucketSizeSeconds).expr("postgres", "hour"))).
		Group("bucket_timestamp, model").
		Order("bucket_timestamp ASC").
		Find(&results).Error; err != nil {
		return nil, err
	}

	type bucketAgg struct {
		totalCost float64
		byModel   map[string]float64
	}
	grouped := make(map[int64]*bucketAgg)
	modelsSet := make(map[string]struct{})
	var canonicalNames map[string]string
	for _, r := range results {
		canonicalNames = addCanonicalModelName(canonicalNames, r.Model, r.CanonicalName)
		a, ok := grouped[r.BucketTimestamp]
		if !ok {
			a = &bucketAgg{byModel: make(map[string]float64)}
			grouped[r.BucketTimestamp] = a
		}
		a.totalCost += r.Cost
		a.byModel[r.Model] += r.Cost
		modelsSet[r.Model] = struct{}{}
	}

	allTimestamps := newBucketGrid(ctx, filters.StartTime, filters.EndTime, bucketSizeSeconds).timestamps(filters.StartTime, filters.EndTime)
	buckets := make([]CostHistogramBucket, 0, len(allTimestamps))
	for _, ts := range allTimestamps {
		b := CostHistogramBucket{Timestamp: time.Unix(ts, 0).UTC(), ByModel: make(map[string]float64)}
		if a, ok := grouped[ts]; ok {
			b.TotalCost = a.totalCost
			b.ByModel = a.byModel
		}
		buckets = append(buckets, b)
	}

	models := sortedStringKeys(modelsSet)
	return &CostHistogramResult{Buckets: buckets, BucketSizeSeconds: bucketSizeSeconds, Models: models, CanonicalModelNames: canonicalNames}, nil
}

// getModelHistogramFromMatView returns time-bucketed model usage with
// success/error/cancelled breakdown per model from mv_logs_hourly.
func (s *RDBLogStore) getModelHistogramFromMatView(ctx context.Context, filters SearchFilters, bucketSizeSeconds int64) (*ModelHistogramResult, error) {
	var results []struct {
		BucketTimestamp int64          `gorm:"column:bucket_timestamp"`
		Model           string         `gorm:"column:model"`
		ModelKey        string         `gorm:"column:model_key"`
		CanonicalName   sql.NullString `gorm:"column:canonical_name"`
		Total           int64          `gorm:"column:total"`
		Success         int64          `gorm:"column:success"`
		ErrorCount      int64          `gorm:"column:error_count"`
		CancelledCount  int64          `gorm:"column:cancelled_count"`
	}
	q := s.scopedLogsDB(ctx).Table("mv_logs_hourly")
	q = s.applyMatViewFilters(q, filters)
	q = q.Where("model IS NOT NULL AND model != ''")
	groupSelect, groupCols := modelGroupColumns("postgres", filters.ModelGroupBy, false)
	if err := q.Select(fmt.Sprintf(`
		%s AS bucket_timestamp,
		%s,
		MAX(NULLIF(canonical_model_name, '')) AS canonical_name,
		SUM(count) AS total,
		SUM(success_count) AS success,
		SUM(error_count) AS error_count,
		SUM(cancelled_count) AS cancelled_count
	`, newBucketGrid(ctx, filters.StartTime, filters.EndTime, bucketSizeSeconds).expr("postgres", "hour"), groupSelect)).
		Group("bucket_timestamp, " + groupCols).
		Order("bucket_timestamp ASC").
		Find(&results).Error; err != nil {
		return nil, err
	}

	type bucketAgg struct {
		byModel map[string]ModelUsageStats
	}
	grouped := make(map[int64]*bucketAgg)
	modelsSet := make(map[string]struct{})
	var canonicalNames map[string]string
	for _, r := range results {
		if filters.ModelGroupBy == ModelGroupByModel {
			r.Model = r.ModelKey
		}
		canonicalNames = addCanonicalModelName(canonicalNames, r.Model, r.CanonicalName)
		a, ok := grouped[r.BucketTimestamp]
		if !ok {
			a = &bucketAgg{byModel: make(map[string]ModelUsageStats)}
			grouped[r.BucketTimestamp] = a
		}
		existing := a.byModel[r.Model]
		existing.Total += r.Total
		existing.Success += r.Success
		existing.Error += r.ErrorCount
		existing.Cancelled += r.CancelledCount
		a.byModel[r.Model] = existing
		modelsSet[r.Model] = struct{}{}
	}

	allTimestamps := newBucketGrid(ctx, filters.StartTime, filters.EndTime, bucketSizeSeconds).timestamps(filters.StartTime, filters.EndTime)
	buckets := make([]ModelHistogramBucket, 0, len(allTimestamps))
	for _, ts := range allTimestamps {
		b := ModelHistogramBucket{Timestamp: time.Unix(ts, 0).UTC(), ByModel: make(map[string]ModelUsageStats)}
		if a, ok := grouped[ts]; ok {
			b.ByModel = a.byModel
		}
		buckets = append(buckets, b)
	}

	models := sortedStringKeys(modelsSet)
	return &ModelHistogramResult{Buckets: buckets, BucketSizeSeconds: bucketSizeSeconds, Models: models, CanonicalModelNames: canonicalNames}, nil
}

// getLatencyHistogramFromMatView returns time-bucketed latency percentiles
// (avg, p90, p95, p99) from mv_logs_hourly. Percentiles are re-aggregated
// across hourly buckets using weighted averages (weighted by request count).
func (s *RDBLogStore) getLatencyHistogramFromMatView(ctx context.Context, filters SearchFilters, bucketSizeSeconds int64) (*LatencyHistogramResult, error) {
	var results []struct {
		BucketTimestamp int64   `gorm:"column:bucket_timestamp"`
		AvgLatency      float64 `gorm:"column:avg_lat"`
		P90Latency      float64 `gorm:"column:p90_lat"`
		P95Latency      float64 `gorm:"column:p95_lat"`
		P99Latency      float64 `gorm:"column:p99_lat"`
		AvgOverhead     float64 `gorm:"column:avg_ovh"`
		P90Overhead     float64 `gorm:"column:p90_ovh"`
		P95Overhead     float64 `gorm:"column:p95_ovh"`
		P99Overhead     float64 `gorm:"column:p99_ovh"`
		TotalRequests   int64   `gorm:"column:total_requests"`
	}
	// Weighted average of percentiles across hourly buckets
	q := s.scopedLogsDB(ctx).Table("mv_logs_hourly")
	q = s.applyMatViewFilters(q, filters)
	if err := q.Select(fmt.Sprintf(`
		%s AS bucket_timestamp,
		CASE WHEN SUM(count) > 0 THEN SUM(avg_latency * count) / SUM(count) ELSE 0 END AS avg_lat,
		CASE WHEN SUM(count) > 0 THEN SUM(p90_latency * count) / SUM(count) ELSE 0 END AS p90_lat,
		CASE WHEN SUM(count) > 0 THEN SUM(p95_latency * count) / SUM(count) ELSE 0 END AS p95_lat,
		CASE WHEN SUM(count) > 0 THEN SUM(p99_latency * count) / SUM(count) ELSE 0 END AS p99_lat,
		CASE WHEN SUM(count) > 0 THEN SUM(avg_overhead * count) / SUM(count) ELSE 0 END AS avg_ovh,
		CASE WHEN SUM(count) > 0 THEN SUM(p90_overhead * count) / SUM(count) ELSE 0 END AS p90_ovh,
		CASE WHEN SUM(count) > 0 THEN SUM(p95_overhead * count) / SUM(count) ELSE 0 END AS p95_ovh,
		CASE WHEN SUM(count) > 0 THEN SUM(p99_overhead * count) / SUM(count) ELSE 0 END AS p99_ovh,
		SUM(count) AS total_requests
	`, newBucketGrid(ctx, filters.StartTime, filters.EndTime, bucketSizeSeconds).expr("postgres", "hour"))).
		Group("bucket_timestamp").
		Order("bucket_timestamp ASC").
		Find(&results).Error; err != nil {
		return nil, err
	}

	resultMap := make(map[int64]int, len(results))
	for i, r := range results {
		resultMap[r.BucketTimestamp] = i
	}

	allTimestamps := newBucketGrid(ctx, filters.StartTime, filters.EndTime, bucketSizeSeconds).timestamps(filters.StartTime, filters.EndTime)
	buckets := make([]LatencyHistogramBucket, 0, len(allTimestamps))
	for _, ts := range allTimestamps {
		b := LatencyHistogramBucket{Timestamp: time.Unix(ts, 0).UTC()}
		if idx, ok := resultMap[ts]; ok {
			r := results[idx]
			b.AvgLatency = r.AvgLatency
			b.P90Latency = r.P90Latency
			b.P95Latency = r.P95Latency
			b.P99Latency = r.P99Latency
			b.AvgOverhead = r.AvgOverhead
			b.P90Overhead = r.P90Overhead
			b.P95Overhead = r.P95Overhead
			b.P99Overhead = r.P99Overhead
			b.TotalRequests = r.TotalRequests
		}
		buckets = append(buckets, b)
	}
	return &LatencyHistogramResult{Buckets: buckets, BucketSizeSeconds: bucketSizeSeconds}, nil
}

// getThroughputHistogramFromMatView returns time-bucketed token-generation
// throughput (tokens/sec) from mv_logs_hourly. It sums the precomputed
// positive-latency measures (throughput_completion_tokens / throughput_latency_ms
// / throughput_request_count), which the matview restricts to rows with
// latency > 0 exactly as the raw path does — so both paths return the same value.
func (s *RDBLogStore) getThroughputHistogramFromMatView(ctx context.Context, filters SearchFilters, bucketSizeSeconds int64) (*ThroughputHistogramResult, error) {
	var results []struct {
		BucketTimestamp  int64   `gorm:"column:bucket_timestamp"`
		CompletionTokens int64   `gorm:"column:completion_tokens"`
		SumLatency       float64 `gorm:"column:sum_latency"`
		TotalRequests    int64   `gorm:"column:total_requests"`
	}
	q := s.scopedLogsDB(ctx).Table("mv_logs_hourly")
	q = s.applyMatViewFilters(q, filters)
	// Successful requests only: status is a matview dimension, so this restricts
	// the summed tokens/latency/count to success rows (see GetThroughputHistogram).
	q = q.Where("status = ?", "success")
	q = q.Where("object_type IN ?", throughputObjectTypes)
	if err := q.Select(fmt.Sprintf(`
		%s AS bucket_timestamp,
		COALESCE(SUM(throughput_completion_tokens), 0) AS completion_tokens,
		COALESCE(SUM(throughput_latency_ms), 0) AS sum_latency,
		COALESCE(SUM(throughput_request_count), 0) AS total_requests
	`, newBucketGrid(ctx, filters.StartTime, filters.EndTime, bucketSizeSeconds).expr("postgres", "hour"))).
		Group("bucket_timestamp").
		Order("bucket_timestamp ASC").
		Find(&results).Error; err != nil {
		return nil, err
	}

	resultMap := make(map[int64]int, len(results))
	for i, r := range results {
		resultMap[r.BucketTimestamp] = i
	}

	allTimestamps := newBucketGrid(ctx, filters.StartTime, filters.EndTime, bucketSizeSeconds).timestamps(filters.StartTime, filters.EndTime)
	buckets := make([]ThroughputHistogramBucket, 0, len(allTimestamps))
	for _, ts := range allTimestamps {
		b := ThroughputHistogramBucket{Timestamp: time.Unix(ts, 0).UTC()}
		if idx, ok := resultMap[ts]; ok {
			r := results[idx]
			b.TokensPerSecond = tokensPerSecond(r.CompletionTokens, r.SumLatency)
			b.TotalCompletionTokens = r.CompletionTokens
			b.TotalRequests = r.TotalRequests
		}
		buckets = append(buckets, b)
	}
	return &ThroughputHistogramResult{Buckets: buckets, BucketSizeSeconds: bucketSizeSeconds}, nil
}

// getProviderThroughputHistogramFromMatView returns time-bucketed tokens/sec
// with per-provider breakdown from mv_logs_hourly.
func (s *RDBLogStore) getProviderThroughputHistogramFromMatView(ctx context.Context, filters SearchFilters, bucketSizeSeconds int64) (*ProviderThroughputHistogramResult, error) {
	var results []struct {
		BucketTimestamp  int64   `gorm:"column:bucket_timestamp"`
		Provider         string  `gorm:"column:provider"`
		CompletionTokens int64   `gorm:"column:completion_tokens"`
		SumLatency       float64 `gorm:"column:sum_latency"`
		TotalRequests    int64   `gorm:"column:total_requests"`
	}
	q := s.scopedLogsDB(ctx).Table("mv_logs_hourly")
	q = s.applyMatViewFilters(q, filters)
	// Successful requests only — see getThroughputHistogramFromMatView.
	q = q.Where("status = ?", "success")
	q = q.Where("object_type IN ?", throughputObjectTypes)
	if err := q.Select(fmt.Sprintf(`
		%s AS bucket_timestamp,
		provider,
		COALESCE(SUM(throughput_completion_tokens), 0) AS completion_tokens,
		COALESCE(SUM(throughput_latency_ms), 0) AS sum_latency,
		COALESCE(SUM(throughput_request_count), 0) AS total_requests
	`, newBucketGrid(ctx, filters.StartTime, filters.EndTime, bucketSizeSeconds).expr("postgres", "hour"))).
		Group("bucket_timestamp, provider").
		Order("bucket_timestamp ASC").
		Find(&results).Error; err != nil {
		return nil, err
	}

	type bucketAgg struct {
		byProvider map[string]ProviderThroughputStats
	}
	grouped := make(map[int64]*bucketAgg)
	providersSet := make(map[string]struct{})
	for _, r := range results {
		a, ok := grouped[r.BucketTimestamp]
		if !ok {
			a = &bucketAgg{byProvider: make(map[string]ProviderThroughputStats)}
			grouped[r.BucketTimestamp] = a
		}
		a.byProvider[r.Provider] = ProviderThroughputStats{
			TokensPerSecond:       tokensPerSecond(r.CompletionTokens, r.SumLatency),
			TotalCompletionTokens: r.CompletionTokens,
			TotalRequests:         r.TotalRequests,
		}
		providersSet[r.Provider] = struct{}{}
	}

	allTimestamps := newBucketGrid(ctx, filters.StartTime, filters.EndTime, bucketSizeSeconds).timestamps(filters.StartTime, filters.EndTime)
	buckets := make([]ProviderThroughputHistogramBucket, 0, len(allTimestamps))
	for _, ts := range allTimestamps {
		b := ProviderThroughputHistogramBucket{Timestamp: time.Unix(ts, 0).UTC(), ByProvider: make(map[string]ProviderThroughputStats)}
		if a, ok := grouped[ts]; ok {
			b.ByProvider = a.byProvider
		}
		buckets = append(buckets, b)
	}

	providers := sortedStringKeys(providersSet)
	return &ProviderThroughputHistogramResult{Buckets: buckets, BucketSizeSeconds: bucketSizeSeconds, Providers: providers}, nil
}

// getProviderCostHistogramFromMatView returns time-bucketed cost data with
// per-provider breakdown from mv_logs_hourly.
func (s *RDBLogStore) getProviderCostHistogramFromMatView(ctx context.Context, filters SearchFilters, bucketSizeSeconds int64) (*ProviderCostHistogramResult, error) {
	var results []struct {
		BucketTimestamp int64   `gorm:"column:bucket_timestamp"`
		Provider        string  `gorm:"column:provider"`
		Cost            float64 `gorm:"column:cost"`
	}
	q := s.scopedLogsDB(ctx).Table("mv_logs_hourly")
	q = s.applyMatViewFilters(q, filters)
	if err := q.Select(fmt.Sprintf(`
		%s AS bucket_timestamp,
		provider,
		SUM(total_cost) AS cost
	`, newBucketGrid(ctx, filters.StartTime, filters.EndTime, bucketSizeSeconds).expr("postgres", "hour"))).
		Group("bucket_timestamp, provider").
		Order("bucket_timestamp ASC").
		Find(&results).Error; err != nil {
		return nil, err
	}

	type bucketAgg struct {
		totalCost  float64
		byProvider map[string]float64
	}
	grouped := make(map[int64]*bucketAgg)
	providersSet := make(map[string]struct{})
	for _, r := range results {
		a, ok := grouped[r.BucketTimestamp]
		if !ok {
			a = &bucketAgg{byProvider: make(map[string]float64)}
			grouped[r.BucketTimestamp] = a
		}
		a.totalCost += r.Cost
		a.byProvider[r.Provider] += r.Cost
		providersSet[r.Provider] = struct{}{}
	}

	allTimestamps := newBucketGrid(ctx, filters.StartTime, filters.EndTime, bucketSizeSeconds).timestamps(filters.StartTime, filters.EndTime)
	buckets := make([]ProviderCostHistogramBucket, 0, len(allTimestamps))
	for _, ts := range allTimestamps {
		b := ProviderCostHistogramBucket{Timestamp: time.Unix(ts, 0).UTC(), ByProvider: make(map[string]float64)}
		if a, ok := grouped[ts]; ok {
			b.TotalCost = a.totalCost
			b.ByProvider = a.byProvider
		}
		buckets = append(buckets, b)
	}

	providers := sortedStringKeys(providersSet)
	return &ProviderCostHistogramResult{Buckets: buckets, BucketSizeSeconds: bucketSizeSeconds, Providers: providers}, nil
}

// getProviderTokenHistogramFromMatView returns time-bucketed token usage with
// per-provider breakdown from mv_logs_hourly.
func (s *RDBLogStore) getProviderTokenHistogramFromMatView(ctx context.Context, filters SearchFilters, bucketSizeSeconds int64) (*ProviderTokenHistogramResult, error) {
	var results []struct {
		BucketTimestamp  int64  `gorm:"column:bucket_timestamp"`
		Provider         string `gorm:"column:provider"`
		PromptTokens     int64  `gorm:"column:prompt_tokens"`
		CompletionTokens int64  `gorm:"column:completion_tokens"`
		TotalTokens      int64  `gorm:"column:total_tkns"`
	}
	q := s.scopedLogsDB(ctx).Table("mv_logs_hourly")
	q = s.applyMatViewFilters(q, filters)
	if err := q.Select(fmt.Sprintf(`
		%s AS bucket_timestamp,
		provider,
		SUM(total_prompt_tokens) AS prompt_tokens,
		SUM(total_completion_tokens) AS completion_tokens,
		SUM(total_tokens) AS total_tkns,
		SUM(total_cached_read_tokens) AS cached_read_tokens
	`, newBucketGrid(ctx, filters.StartTime, filters.EndTime, bucketSizeSeconds).expr("postgres", "hour"))).
		Group("bucket_timestamp, provider").
		Order("bucket_timestamp ASC").
		Find(&results).Error; err != nil {
		return nil, err
	}

	type provAgg struct {
		prompt, completion, total int64
	}
	type bucketAgg struct {
		byProvider map[string]*provAgg
	}
	grouped := make(map[int64]*bucketAgg)
	providersSet := make(map[string]struct{})
	for _, r := range results {
		a, ok := grouped[r.BucketTimestamp]
		if !ok {
			a = &bucketAgg{byProvider: make(map[string]*provAgg)}
			grouped[r.BucketTimestamp] = a
		}
		pa, ok := a.byProvider[r.Provider]
		if !ok {
			pa = &provAgg{}
			a.byProvider[r.Provider] = pa
		}
		pa.prompt += r.PromptTokens
		pa.completion += r.CompletionTokens
		pa.total += r.TotalTokens
		providersSet[r.Provider] = struct{}{}
	}

	allTimestamps := newBucketGrid(ctx, filters.StartTime, filters.EndTime, bucketSizeSeconds).timestamps(filters.StartTime, filters.EndTime)
	buckets := make([]ProviderTokenHistogramBucket, 0, len(allTimestamps))
	for _, ts := range allTimestamps {
		b := ProviderTokenHistogramBucket{Timestamp: time.Unix(ts, 0).UTC(), ByProvider: make(map[string]ProviderTokenStats)}
		if a, ok := grouped[ts]; ok {
			for prov, pa := range a.byProvider {
				b.ByProvider[prov] = ProviderTokenStats{
					PromptTokens:     pa.prompt,
					CompletionTokens: pa.completion,
					TotalTokens:      pa.total,
				}
			}
		}
		buckets = append(buckets, b)
	}

	providers := sortedStringKeys(providersSet)
	return &ProviderTokenHistogramResult{Buckets: buckets, BucketSizeSeconds: bucketSizeSeconds, Providers: providers}, nil
}

// getProviderLatencyHistogramFromMatView returns time-bucketed latency
// percentiles with per-provider breakdown from mv_logs_hourly. Percentiles
// are re-aggregated using weighted averages.
func (s *RDBLogStore) getProviderLatencyHistogramFromMatView(ctx context.Context, filters SearchFilters, bucketSizeSeconds int64) (*ProviderLatencyHistogramResult, error) {
	var results []struct {
		BucketTimestamp int64   `gorm:"column:bucket_timestamp"`
		Provider        string  `gorm:"column:provider"`
		AvgLatency      float64 `gorm:"column:avg_lat"`
		P90Latency      float64 `gorm:"column:p90_lat"`
		P95Latency      float64 `gorm:"column:p95_lat"`
		P99Latency      float64 `gorm:"column:p99_lat"`
		TotalRequests   int64   `gorm:"column:total_requests"`
	}
	q := s.scopedLogsDB(ctx).Table("mv_logs_hourly")
	q = s.applyMatViewFilters(q, filters)
	if err := q.Select(fmt.Sprintf(`
		%s AS bucket_timestamp,
		provider,
		CASE WHEN SUM(count) > 0 THEN SUM(avg_latency * count) / SUM(count) ELSE 0 END AS avg_lat,
		CASE WHEN SUM(count) > 0 THEN SUM(p90_latency * count) / SUM(count) ELSE 0 END AS p90_lat,
		CASE WHEN SUM(count) > 0 THEN SUM(p95_latency * count) / SUM(count) ELSE 0 END AS p95_lat,
		CASE WHEN SUM(count) > 0 THEN SUM(p99_latency * count) / SUM(count) ELSE 0 END AS p99_lat,
		SUM(count) AS total_requests
	`, newBucketGrid(ctx, filters.StartTime, filters.EndTime, bucketSizeSeconds).expr("postgres", "hour"))).
		Group("bucket_timestamp, provider").
		Order("bucket_timestamp ASC").
		Find(&results).Error; err != nil {
		return nil, err
	}

	type bucketAgg struct {
		byProvider map[string]ProviderLatencyStats
	}
	grouped := make(map[int64]*bucketAgg)
	providersSet := make(map[string]struct{})
	for _, r := range results {
		a, ok := grouped[r.BucketTimestamp]
		if !ok {
			a = &bucketAgg{byProvider: make(map[string]ProviderLatencyStats)}
			grouped[r.BucketTimestamp] = a
		}
		a.byProvider[r.Provider] = ProviderLatencyStats{
			AvgLatency:    r.AvgLatency,
			P90Latency:    r.P90Latency,
			P95Latency:    r.P95Latency,
			P99Latency:    r.P99Latency,
			TotalRequests: r.TotalRequests,
		}
		providersSet[r.Provider] = struct{}{}
	}

	allTimestamps := newBucketGrid(ctx, filters.StartTime, filters.EndTime, bucketSizeSeconds).timestamps(filters.StartTime, filters.EndTime)
	buckets := make([]ProviderLatencyHistogramBucket, 0, len(allTimestamps))
	for _, ts := range allTimestamps {
		b := ProviderLatencyHistogramBucket{Timestamp: time.Unix(ts, 0).UTC(), ByProvider: make(map[string]ProviderLatencyStats)}
		if a, ok := grouped[ts]; ok {
			b.ByProvider = a.byProvider
		}
		buckets = append(buckets, b)
	}

	providers := sortedStringKeys(providersSet)
	return &ProviderLatencyHistogramResult{Buckets: buckets, BucketSizeSeconds: bucketSizeSeconds, Providers: providers}, nil
}

// ---------------------------------------------------------------------------
// Generic dimension histogram queries (cost, tokens, latency grouped by any dimension)
// ---------------------------------------------------------------------------

// getDimensionCostHistogramFromMatView returns time-bucketed cost data grouped by
// the specified dimension column from mv_logs_hourly.
func (s *RDBLogStore) getDimensionCostHistogramFromMatView(ctx context.Context, filters SearchFilters, bucketSizeSeconds int64, dimension HistogramDimension) (*DimensionCostHistogramResult, error) {
	dimCol, ok := histogramDimensionColumn(dimension)
	if !ok {
		return nil, fmt.Errorf("invalid histogram dimension: %s", dimension)
	}
	var results []struct {
		BucketTimestamp int64   `gorm:"column:bucket_timestamp"`
		DimValue        string  `gorm:"column:dim_value"`
		Cost            float64 `gorm:"column:cost"`
	}
	q := s.scopedLogsDB(ctx).Table("mv_logs_hourly")
	q = s.applyMatViewFilters(q, filters)
	// Same ceiling as the raw path: bounded dimensions must not name ids the
	// caller may not be shown, even when the aggregate is served pre-computed.
	q = applyDimensionCeiling(ctx, q, dimensionReadSource{}, dimCol)
	if err := q.Select(fmt.Sprintf(`
		%s AS bucket_timestamp,
		%s AS dim_value,
		SUM(total_cost) AS cost
	`, newBucketGrid(ctx, filters.StartTime, filters.EndTime, bucketSizeSeconds).expr("postgres", "hour"), dimCol)).
		Group(fmt.Sprintf("bucket_timestamp, %s", dimCol)).
		Order("bucket_timestamp ASC").
		Find(&results).Error; err != nil {
		return nil, err
	}

	type bucketAgg struct {
		totalCost   float64
		byDimension map[string]float64
	}
	grouped := make(map[int64]*bucketAgg)
	dimSet := make(map[string]struct{})
	for _, r := range results {
		a, ok := grouped[r.BucketTimestamp]
		if !ok {
			a = &bucketAgg{byDimension: make(map[string]float64)}
			grouped[r.BucketTimestamp] = a
		}
		a.totalCost += r.Cost
		a.byDimension[r.DimValue] += r.Cost
		dimSet[r.DimValue] = struct{}{}
	}

	allTimestamps := newBucketGrid(ctx, filters.StartTime, filters.EndTime, bucketSizeSeconds).timestamps(filters.StartTime, filters.EndTime)
	buckets := make([]DimensionCostHistogramBucket, 0, len(allTimestamps))
	for _, ts := range allTimestamps {
		b := DimensionCostHistogramBucket{Timestamp: time.Unix(ts, 0).UTC(), ByDimension: make(map[string]float64)}
		if a, ok := grouped[ts]; ok {
			b.TotalCost = a.totalCost
			b.ByDimension = a.byDimension
		}
		buckets = append(buckets, b)
	}

	dimValues := sortedStringKeys(dimSet)
	return &DimensionCostHistogramResult{Buckets: buckets, BucketSizeSeconds: bucketSizeSeconds, Dimension: dimension, DimensionValues: dimValues}, nil
}

// getDimensionTokenHistogramFromMatView returns time-bucketed token usage grouped by
// the specified dimension column from mv_logs_hourly.
func (s *RDBLogStore) getDimensionTokenHistogramFromMatView(ctx context.Context, filters SearchFilters, bucketSizeSeconds int64, dimension HistogramDimension) (*DimensionTokenHistogramResult, error) {
	dimCol, ok := histogramDimensionColumn(dimension)
	if !ok {
		return nil, fmt.Errorf("invalid histogram dimension: %s", dimension)
	}
	var results []struct {
		BucketTimestamp  int64  `gorm:"column:bucket_timestamp"`
		DimValue         string `gorm:"column:dim_value"`
		PromptTokens     int64  `gorm:"column:prompt_tokens"`
		CompletionTokens int64  `gorm:"column:completion_tokens"`
		TotalTokens      int64  `gorm:"column:total_tkns"`
	}
	q := s.scopedLogsDB(ctx).Table("mv_logs_hourly")
	q = s.applyMatViewFilters(q, filters)
	// Same ceiling as the raw path: bounded dimensions must not name ids the
	// caller may not be shown, even when the aggregate is served pre-computed.
	q = applyDimensionCeiling(ctx, q, dimensionReadSource{}, dimCol)
	if err := q.Select(fmt.Sprintf(`
		%s AS bucket_timestamp,
		%s AS dim_value,
		SUM(total_prompt_tokens) AS prompt_tokens,
		SUM(total_completion_tokens) AS completion_tokens,
		SUM(total_tokens) AS total_tkns
	`, newBucketGrid(ctx, filters.StartTime, filters.EndTime, bucketSizeSeconds).expr("postgres", "hour"), dimCol)).
		Group(fmt.Sprintf("bucket_timestamp, %s", dimCol)).
		Order("bucket_timestamp ASC").
		Find(&results).Error; err != nil {
		return nil, err
	}

	type dimAgg struct {
		prompt, completion, total int64
	}
	type bucketAgg struct {
		byDimension map[string]*dimAgg
	}
	grouped := make(map[int64]*bucketAgg)
	dimSet := make(map[string]struct{})
	for _, r := range results {
		a, ok := grouped[r.BucketTimestamp]
		if !ok {
			a = &bucketAgg{byDimension: make(map[string]*dimAgg)}
			grouped[r.BucketTimestamp] = a
		}
		da, ok := a.byDimension[r.DimValue]
		if !ok {
			da = &dimAgg{}
			a.byDimension[r.DimValue] = da
		}
		da.prompt += r.PromptTokens
		da.completion += r.CompletionTokens
		da.total += r.TotalTokens
		dimSet[r.DimValue] = struct{}{}
	}

	allTimestamps := newBucketGrid(ctx, filters.StartTime, filters.EndTime, bucketSizeSeconds).timestamps(filters.StartTime, filters.EndTime)
	buckets := make([]DimensionTokenHistogramBucket, 0, len(allTimestamps))
	for _, ts := range allTimestamps {
		b := DimensionTokenHistogramBucket{Timestamp: time.Unix(ts, 0).UTC(), ByDimension: make(map[string]DimensionTokenStats)}
		if a, ok := grouped[ts]; ok {
			for dim, da := range a.byDimension {
				b.ByDimension[dim] = DimensionTokenStats{
					PromptTokens:     da.prompt,
					CompletionTokens: da.completion,
					TotalTokens:      da.total,
				}
			}
		}
		buckets = append(buckets, b)
	}

	dimValues := sortedStringKeys(dimSet)
	return &DimensionTokenHistogramResult{Buckets: buckets, BucketSizeSeconds: bucketSizeSeconds, Dimension: dimension, DimensionValues: dimValues}, nil
}

// getDimensionLatencyHistogramFromMatView returns time-bucketed latency percentiles
// grouped by the specified dimension column from mv_logs_hourly.
func (s *RDBLogStore) getDimensionLatencyHistogramFromMatView(ctx context.Context, filters SearchFilters, bucketSizeSeconds int64, dimension HistogramDimension) (*DimensionLatencyHistogramResult, error) {
	dimCol, ok := histogramDimensionColumn(dimension)
	if !ok {
		return nil, fmt.Errorf("invalid histogram dimension: %s", dimension)
	}
	var results []struct {
		BucketTimestamp int64   `gorm:"column:bucket_timestamp"`
		DimValue        string  `gorm:"column:dim_value"`
		AvgLatency      float64 `gorm:"column:avg_lat"`
		P90Latency      float64 `gorm:"column:p90_lat"`
		P95Latency      float64 `gorm:"column:p95_lat"`
		P99Latency      float64 `gorm:"column:p99_lat"`
		TotalRequests   int64   `gorm:"column:total_requests"`
	}
	q := s.scopedLogsDB(ctx).Table("mv_logs_hourly")
	q = s.applyMatViewFilters(q, filters)
	// Same ceiling as the raw path: bounded dimensions must not name ids the
	// caller may not be shown, even when the aggregate is served pre-computed.
	q = applyDimensionCeiling(ctx, q, dimensionReadSource{}, dimCol)
	if err := q.Select(fmt.Sprintf(`
		%s AS bucket_timestamp,
		%s AS dim_value,
		CASE WHEN SUM(count) > 0 THEN SUM(avg_latency * count) / SUM(count) ELSE 0 END AS avg_lat,
		CASE WHEN SUM(count) > 0 THEN SUM(p90_latency * count) / SUM(count) ELSE 0 END AS p90_lat,
		CASE WHEN SUM(count) > 0 THEN SUM(p95_latency * count) / SUM(count) ELSE 0 END AS p95_lat,
		CASE WHEN SUM(count) > 0 THEN SUM(p99_latency * count) / SUM(count) ELSE 0 END AS p99_lat,
		SUM(count) AS total_requests
	`, newBucketGrid(ctx, filters.StartTime, filters.EndTime, bucketSizeSeconds).expr("postgres", "hour"), dimCol)).
		Group(fmt.Sprintf("bucket_timestamp, %s", dimCol)).
		Order("bucket_timestamp ASC").
		Find(&results).Error; err != nil {
		return nil, err
	}

	type bucketAgg struct {
		byDimension map[string]DimensionLatencyStats
	}
	grouped := make(map[int64]*bucketAgg)
	dimSet := make(map[string]struct{})
	for _, r := range results {
		a, ok := grouped[r.BucketTimestamp]
		if !ok {
			a = &bucketAgg{byDimension: make(map[string]DimensionLatencyStats)}
			grouped[r.BucketTimestamp] = a
		}
		a.byDimension[r.DimValue] = DimensionLatencyStats{
			AvgLatency:    r.AvgLatency,
			P90Latency:    r.P90Latency,
			P95Latency:    r.P95Latency,
			P99Latency:    r.P99Latency,
			TotalRequests: r.TotalRequests,
		}
		dimSet[r.DimValue] = struct{}{}
	}

	allTimestamps := newBucketGrid(ctx, filters.StartTime, filters.EndTime, bucketSizeSeconds).timestamps(filters.StartTime, filters.EndTime)
	buckets := make([]DimensionLatencyHistogramBucket, 0, len(allTimestamps))
	for _, ts := range allTimestamps {
		b := DimensionLatencyHistogramBucket{Timestamp: time.Unix(ts, 0).UTC(), ByDimension: make(map[string]DimensionLatencyStats)}
		if a, ok := grouped[ts]; ok {
			b.ByDimension = a.byDimension
		}
		buckets = append(buckets, b)
	}

	dimValues := sortedStringKeys(dimSet)
	return &DimensionLatencyHistogramResult{Buckets: buckets, BucketSizeSeconds: bucketSizeSeconds, Dimension: dimension, DimensionValues: dimValues}, nil
}

// getModelRankingsFromMatView returns models ranked by usage with trend
// comparison to the previous period of equal duration from mv_logs_hourly.
func (s *RDBLogStore) getModelRankingsFromMatView(ctx context.Context, filters SearchFilters) (*ModelRankingResult, error) {
	var results []struct {
		Model              string         `gorm:"column:model"`
		ModelKey           string         `gorm:"column:model_key"`
		ProviderList       string         `gorm:"column:provider_list"`
		CanonicalName      sql.NullString `gorm:"column:canonical_name"`
		Provider           string         `gorm:"column:provider"`
		Total              int64          `gorm:"column:total"`
		SuccessCount       int64          `gorm:"column:success_count"`
		AvgLatency         float64        `gorm:"column:avg_lat"`
		TotalTokens        int64          `gorm:"column:total_tkns"`
		TotalCost          float64        `gorm:"column:total_cost"`
		InputCost          float64        `gorm:"column:total_input_cost"`
		OutputCost         float64        `gorm:"column:total_output_cost"`
		AdditionalCost     float64        `gorm:"column:total_additional_cost"`
		TPCompletionTokens int64          `gorm:"column:tp_completion_tokens"`
		TPLatencyMs        float64        `gorm:"column:tp_latency_ms"`
	}
	q := s.scopedLogsDB(ctx).Table("mv_logs_hourly")
	q = s.applyMatViewFilters(q, filters)
	q = q.Where("model IS NOT NULL AND model != ''")
	byModel := filters.ModelGroupBy == ModelGroupByModel
	groupSelect, groupCols := modelGroupColumns("postgres", filters.ModelGroupBy, true)
	orderCols := "total DESC, model ASC, provider ASC"
	if byModel {
		orderCols = "total DESC, model_key ASC"
	}
	q = q.Select(groupSelect + `,
		MAX(NULLIF(canonical_model_name, '')) AS canonical_name,
		SUM(count) AS total,
		SUM(success_count) AS success_count,
		CASE WHEN SUM(count) > 0 THEN SUM(avg_latency * count) / SUM(count) ELSE 0 END AS avg_lat,
		SUM(total_tokens) AS total_tkns,
		SUM(total_cost) AS total_cost,
		SUM(total_input_cost) AS total_input_cost,
		SUM(total_output_cost) AS total_output_cost,
		SUM(total_additional_cost) AS total_additional_cost,
		COALESCE(SUM(CASE WHEN status = 'success' AND object_type IN (` + throughputObjectTypesSQL + `) THEN throughput_completion_tokens ELSE 0 END), 0) AS tp_completion_tokens,
		COALESCE(SUM(CASE WHEN status = 'success' AND object_type IN (` + throughputObjectTypesSQL + `) THEN throughput_latency_ms ELSE 0 END), 0) AS tp_latency_ms
	`).Group(groupCols).
		Order(orderCols)
	if err := applyRankingLimit(q, filters).Find(&results).Error; err != nil {
		return nil, err
	}
	if byModel {
		for i := range results {
			results[i].Model = results[i].ModelKey
		}
	}

	// Previous period for trend (same duration, ending just before current start)
	type prevRow struct {
		Model              string  `gorm:"column:model"`
		ModelKey           string  `gorm:"column:model_key"`
		Provider           string  `gorm:"column:provider"`
		Total              int64   `gorm:"column:total"`
		AvgLatency         float64 `gorm:"column:avg_lat"`
		TotalTokens        int64   `gorm:"column:total_tkns"`
		TotalCost          float64 `gorm:"column:total_cost"`
		TPCompletionTokens int64   `gorm:"column:tp_completion_tokens"`
		TPLatencyMs        float64 `gorm:"column:tp_latency_ms"`
	}
	var prevResults []prevRow
	if filters.StartTime != nil && filters.EndTime != nil {
		// Anchor the previous period to the hour grid: the current period's
		// hour >= date_trunc('hour', StartTime) predicate claims the bucket
		// containing StartTime, so its effective span is [hourStart, EndTime].
		// Derive the comparison duration from hourStart (not StartTime) so the
		// previous window covers exactly the same effective interval; otherwise
		// a sub-hour StartTime makes the current window longer by
		// StartTime-hourStart and skews the trend. The previous period must
		// also end strictly before that bucket: ending at StartTime-1ns would
		// match the same bucket via hour <= prevEnd and double-count the
		// boundary hour in both periods.
		hourStart := filters.StartTime.Truncate(time.Hour)
		duration := filters.EndTime.Sub(hourStart)
		prevStart := hourStart.Add(-duration)
		prevEnd := hourStart.Add(-time.Nanosecond)
		prevFilters := filters
		prevFilters.StartTime = &prevStart
		prevFilters.EndTime = &prevEnd
		pq := s.scopedLogsDB(ctx).Table("mv_logs_hourly")
		pq = s.applyMatViewFilters(pq, prevFilters)
		pq = pq.Where("model IS NOT NULL AND model != ''")
		prevSelect, _ := modelGroupColumns("postgres", filters.ModelGroupBy, false)
		if !byModel {
			prevSelect = "model, provider"
		}
		if err := pq.Select(prevSelect + `,
			SUM(count) AS total,
			CASE WHEN SUM(count) > 0 THEN SUM(avg_latency * count) / SUM(count) ELSE 0 END AS avg_lat,
			SUM(total_tokens) AS total_tkns,
			SUM(total_cost) AS total_cost,
			COALESCE(SUM(CASE WHEN status = 'success' AND object_type IN (` + throughputObjectTypesSQL + `) THEN throughput_completion_tokens ELSE 0 END), 0) AS tp_completion_tokens,
			COALESCE(SUM(CASE WHEN status = 'success' AND object_type IN (` + throughputObjectTypesSQL + `) THEN throughput_latency_ms ELSE 0 END), 0) AS tp_latency_ms
		`).Group(groupCols).Find(&prevResults).Error; err != nil {
			return nil, fmt.Errorf("failed to get previous period rankings: %w", err)
		}
		if byModel {
			for i := range prevResults {
				prevResults[i].Model = prevResults[i].ModelKey
			}
		}
	}
	// Key by model+provider to match current period granularity
	type rankingKey struct{ model, provider string }
	prevMap := make(map[rankingKey]int, len(prevResults))
	for i, r := range prevResults {
		prevMap[rankingKey{r.Model, r.Provider}] = i
	}

	rankings := make([]ModelRankingWithTrend, 0, len(results))
	for _, r := range results {
		var successRate float64
		if r.Total > 0 {
			successRate = float64(r.SuccessCount) / float64(r.Total) * 100
		}
		entry := ModelRankingEntry{
			Model:          r.Model,
			Provider:       r.Provider,
			Providers:      splitProviderList(r.ProviderList),
			TotalRequests:  r.Total,
			SuccessCount:   r.SuccessCount,
			SuccessRate:    successRate,
			TotalTokens:    r.TotalTokens,
			TotalCost:      r.TotalCost,
			InputCost:      r.InputCost,
			OutputCost:     r.OutputCost,
			AdditionalCost: r.AdditionalCost,
			AvgLatency:     r.AvgLatency,
			Throughput:     tokensPerSecond(r.TPCompletionTokens, r.TPLatencyMs),
		}
		if r.CanonicalName.Valid {
			entry.CanonicalModelName = &r.CanonicalName.String
		}
		mrt := ModelRankingWithTrend{ModelRankingEntry: entry}
		if idx, ok := prevMap[rankingKey{r.Model, r.Provider}]; ok {
			prev := prevResults[idx]
			mrt.Trend = ModelRankingTrend{
				HasPreviousPeriod: true,
				RequestsTrend:     trendPct(float64(r.Total), float64(prev.Total)),
				TokensTrend:       metricTrend(float64(prev.TotalTokens), float64(r.TotalTokens)),
				CostTrend:         metricTrend(prev.TotalCost, r.TotalCost),
				LatencyTrend:      trendPct(r.AvgLatency, prev.AvgLatency),
				ThroughputTrend:   trendPct(entry.Throughput, tokensPerSecond(prev.TPCompletionTokens, prev.TPLatencyMs)),
			}
		}
		rankings = append(rankings, mrt)
	}
	return &ModelRankingResult{Rankings: rankings}, nil
}

// getUserRankingsFromMatView returns users ranked by usage with trend
// comparison to the previous period of equal duration from mv_logs_hourly.
func (s *RDBLogStore) getUserRankingsFromMatView(ctx context.Context, filters SearchFilters) (*UserRankingResult, error) {
	var results []struct {
		UserID      string  `gorm:"column:user_id"`
		Total       int64   `gorm:"column:total"`
		TotalTokens int64   `gorm:"column:total_tkns"`
		TotalCost   float64 `gorm:"column:total_cost"`
	}
	q := s.scopedLogsDB(ctx).Table("mv_logs_hourly")
	q = s.applyMatViewFilters(q, filters)
	q = q.Where("user_id != ''")
	// Same ceiling as the raw path in GetUserRankings: the row scope alone does
	// not bound which user ids a caller may be shown, and the matview stores the
	// scalar column, so it applies here unchanged.
	q = applyDimensionCeiling(ctx, q, dimensionReadSource{}, "user_id")
	q = q.Select(`
		user_id,
		SUM(count) AS total,
		SUM(total_tokens) AS total_tkns,
		SUM(total_cost) AS total_cost
	`).Group("user_id").
		Order("total DESC, user_id ASC")
	if err := applyRankingLimit(q, filters).Find(&results).Error; err != nil {
		return nil, err
	}

	// Previous period for trend (same duration, ending just before current start)
	type prevRow struct {
		UserID      string  `gorm:"column:user_id"`
		Total       int64   `gorm:"column:total"`
		TotalTokens int64   `gorm:"column:total_tkns"`
		TotalCost   float64 `gorm:"column:total_cost"`
	}
	var prevResults []prevRow
	if filters.StartTime != nil && filters.EndTime != nil {
		// Anchor the previous period to the hour grid: the current period's
		// hour >= date_trunc('hour', StartTime) predicate claims the bucket
		// containing StartTime, so its effective span is [hourStart, EndTime].
		// Derive the comparison duration from hourStart (not StartTime) so the
		// previous window covers exactly the same effective interval; otherwise
		// a sub-hour StartTime makes the current window longer by
		// StartTime-hourStart and skews the trend. The previous period must
		// also end strictly before that bucket: ending at StartTime-1ns would
		// match the same bucket via hour <= prevEnd and double-count the
		// boundary hour in both periods.
		hourStart := filters.StartTime.Truncate(time.Hour)
		duration := filters.EndTime.Sub(hourStart)
		prevStart := hourStart.Add(-duration)
		prevEnd := hourStart.Add(-time.Nanosecond)
		prevFilters := filters
		prevFilters.StartTime = &prevStart
		prevFilters.EndTime = &prevEnd
		pq := s.scopedLogsDB(ctx).Table("mv_logs_hourly")
		pq = s.applyMatViewFilters(pq, prevFilters)
		pq = pq.Where("user_id != ''")
		pq = applyDimensionCeiling(ctx, pq, dimensionReadSource{}, "user_id")
		if err := pq.Select(`
			user_id,
			SUM(count) AS total,
			SUM(total_tokens) AS total_tkns,
			SUM(total_cost) AS total_cost
		`).Group("user_id").Find(&prevResults).Error; err != nil {
			return nil, fmt.Errorf("failed to get previous period user rankings: %w", err)
		}
	}

	prevMap := make(map[string]int, len(prevResults))
	for i, r := range prevResults {
		prevMap[r.UserID] = i
	}

	rankings := make([]UserRankingWithTrend, 0, len(results))
	for _, r := range results {
		entry := UserRankingEntry{
			UserID:        r.UserID,
			TotalRequests: r.Total,
			TotalTokens:   r.TotalTokens,
			TotalCost:     r.TotalCost,
		}
		urt := UserRankingWithTrend{UserRankingEntry: entry}
		if idx, ok := prevMap[r.UserID]; ok {
			prev := prevResults[idx]
			urt.Trend = UserRankingTrend{
				HasPreviousPeriod: true,
				RequestsTrend:     trendPct(float64(r.Total), float64(prev.Total)),
				TokensTrend:       metricTrend(float64(prev.TotalTokens), float64(r.TotalTokens)),
				CostTrend:         metricTrend(prev.TotalCost, r.TotalCost),
			}
		}
		rankings = append(rankings, urt)
	}
	return &UserRankingResult{Rankings: rankings}, nil
}

// getDimensionRankingsFromMatView returns entities ranked by usage from mv_logs_hourly.
func (s *RDBLogStore) getDimensionRankingsFromMatView(ctx context.Context, filters SearchFilters, dimension RankingDimension) (*DimensionRankingResult, error) {
	idCol, nameCol, ok := DimensionColumnDef(dimension)
	if !ok {
		return nil, fmt.Errorf("invalid ranking dimension: %s", dimension)
	}

	type row struct {
		ID        string  `gorm:"column:id"`
		Total     int64   `gorm:"column:total"`
		TotalTkns int64   `gorm:"column:total_tkns"`
		TotalCost float64 `gorm:"column:total_cost"`
	}

	var results []row
	q := s.scopedLogsDB(ctx).Table("mv_logs_hourly")
	q = s.applyMatViewFilters(q, filters)
	q = q.Where(fmt.Sprintf("%s != ''", idCol))
	// Same ceiling as the raw path in GetDimensionRankings. Only non-bucketed
	// dimensions reach this reader, so the scalar column is the group key and
	// no fan-out alias is involved.
	q = applyDimensionCeiling(ctx, q, dimensionReadSource{}, idCol)
	q = q.Select(fmt.Sprintf(`
		%s AS id,
		SUM(count) AS total,
		SUM(total_tokens) AS total_tkns,
		SUM(total_cost) AS total_cost
	`, idCol)).Group(idCol).
		Order(fmt.Sprintf("total DESC, %s ASC", idCol))
	if err := applyRankingLimit(q, filters).Find(&results).Error; err != nil {
		return nil, err
	}

	ids := make([]string, len(results))
	for i, r := range results {
		ids[i] = r.ID
	}
	nameMap := s.resolveRankingNames(ctx, idCol, nameCol, ids)

	// Previous period
	var prevResults []row
	if filters.StartTime != nil && filters.EndTime != nil {
		// Anchor the previous period to the hour grid: the current period's
		// hour >= date_trunc('hour', StartTime) predicate claims the bucket
		// containing StartTime, so its effective span is [hourStart, EndTime].
		// Derive the comparison duration from hourStart (not StartTime) so the
		// previous window covers exactly the same effective interval; otherwise
		// a sub-hour StartTime makes the current window longer by
		// StartTime-hourStart and skews the trend. The previous period must
		// also end strictly before that bucket: ending at StartTime-1ns would
		// match the same bucket via hour <= prevEnd and double-count the
		// boundary hour in both periods.
		hourStart := filters.StartTime.Truncate(time.Hour)
		duration := filters.EndTime.Sub(hourStart)
		prevStart := hourStart.Add(-duration)
		prevEnd := hourStart.Add(-time.Nanosecond)
		prevFilters := filters
		prevFilters.StartTime = &prevStart
		prevFilters.EndTime = &prevEnd
		pq := s.scopedLogsDB(ctx).Table("mv_logs_hourly")
		pq = s.applyMatViewFilters(pq, prevFilters)
		pq = pq.Where(fmt.Sprintf("%s != ''", idCol))
		pq = applyDimensionCeiling(ctx, pq, dimensionReadSource{}, idCol)
		if err := pq.Select(fmt.Sprintf(`
			%s AS id,
			SUM(count) AS total,
			SUM(total_tokens) AS total_tkns,
			SUM(total_cost) AS total_cost
		`, idCol)).Group(idCol).Find(&prevResults).Error; err != nil {
			return nil, fmt.Errorf("failed to get previous period dimension rankings: %w", err)
		}
	}

	prevMap := make(map[string]int, len(prevResults))
	for i, r := range prevResults {
		prevMap[r.ID] = i
	}

	groups := routerGroupsFor(ctx, dimension)
	rankings := make([]DimensionRankingWithTrend, 0, len(results))
	for _, r := range results {
		entry := DimensionRankingEntry{
			ID:            r.ID,
			Name:          nameMap[r.ID],
			TotalRequests: r.Total,
			TotalTokens:   r.TotalTkns,
			TotalCost:     r.TotalCost,
		}
		drt := DimensionRankingWithTrend{DimensionRankingEntry: entry}
		if idx, exists := prevMap[r.ID]; exists && groups[r.ID].ids == nil {
			prev := prevResults[idx]
			drt.Trend = DimensionRankingTrend{
				HasPreviousPeriod: true,
				RequestsTrend:     trendPct(float64(r.Total), float64(prev.Total)),
				TokensTrend:       metricTrend(float64(prev.TotalTkns), float64(r.TotalTkns)),
				CostTrend:         metricTrend(prev.TotalCost, r.TotalCost),
			}
		}
		rankings = append(rankings, drt)
	}
	if len(groups) > 0 {
		rankings = groups.merge(rankings, func(id string) DimensionRankingEntry {
			idx, ok := prevMap[id]
			if !ok {
				return DimensionRankingEntry{}
			}
			prev := prevResults[idx]
			return DimensionRankingEntry{TotalRequests: prev.Total, TotalTokens: prev.TotalTkns, TotalCost: prev.TotalCost}
		})
	}
	return &DimensionRankingResult{Rankings: rankings, Dimension: dimension}, nil
}

// resolveRankingNames maps each ranked id to its display name, without the
// DISTINCT ON over the whole logs history the lookup used to run.
//
//   - When the id column is the name (app, user_agent, alias), there is nothing
//     to look up: the name is the id.
//   - Otherwise the dimension's mv_filter_* view is read first. It holds the
//     DISTINCT (id, name) pairs of the last filterDataMatViewWindow, so an id
//     with exactly one name there has that name as its latest name (the newest
//     row of any id seen in the window lies inside the window).
//   - Ids the view cannot answer (not in it, renamed inside the window, or no
//     view for the dimension) fall back to the latest name in logs across all
//     history, as dev resolved it: one newest-first walk per id of the
//     (id, timestamp) composite, stopping at the first named row.
//   - The model router ranking has no such walk. Its id is an expression
//     (ModelRouterOrRuleID) that no index serves, so the walk would read logs
//     newest-first until each id's newest row. The handler names every router
//     that still exists from its config, so the view's names are only for
//     routers since deleted.
//
// Lookup errors leave names empty, as before; the rankings themselves stand.
// The HTTP handler then replaces the name of every entity that still exists
// with its current config name, so these are the names deleted entities keep.
func (s *RDBLogStore) resolveRankingNames(ctx context.Context, idCol, nameCol string, ids []string) map[string]string {
	nameMap := make(map[string]string, len(ids))
	if nameCol == "" || len(ids) == 0 {
		return nameMap
	}
	if nameCol == idCol {
		for _, id := range ids {
			nameMap[id] = id
		}
		return nameMap
	}

	remaining := ids
	if view, ok := filterMatViewKeyPairColumns[[2]string{idCol, nameCol}]; ok && s.canUseFilterMatView(ctx) {
		var viewRows []struct {
			ID        string `gorm:"column:id"`
			Name      string `gorm:"column:name"`
			NameCount int64  `gorm:"column:name_count"`
		}
		// In export mode ids holds every current-period id, which can exceed the
		// 65,535-parameter limit as an "IN ?" list, so it binds as one argument.
		viewDB := s.scopedLogsDB(ctx)
		if err := viewDB.Table(view).
			Select("id, MIN(name) AS name, COUNT(DISTINCT name) AS name_count").
			Where(queryscope.InStrings(viewDB, "id", ids)).
			Where("name IS NOT NULL AND name != ''").
			Group("id").
			Find(&viewRows).Error; err == nil {
			for _, vr := range viewRows {
				if vr.NameCount == 1 {
					nameMap[vr.ID] = vr.Name
				}
			}
			remaining = remaining[:0:0]
			for _, id := range ids {
				if _, ok := nameMap[id]; !ok {
					remaining = append(remaining, id)
				}
			}
		}
	}
	if len(remaining) == 0 || idCol == ModelRouterOrRuleID {
		return nameMap
	}

	var nameRows []struct {
		ID   string `gorm:"column:id"`
		Name string `gorm:"column:name"`
	}
	// Latest name across all history, as dev resolved it, for only the ids the
	// filter view could not name. Each id reads its newest named row through the
	// (id, timestamp) composite and stops there (LATERAL ... LIMIT 1); a
	// DISTINCT ON over the whole id list would read and sort every row each id
	// ever logged. The inner query keeps the caller's log visibility scope.
	nameDB := s.scopedLogsDB(ctx)
	latest := nameDB.Model(&Log{}).
		Select(fmt.Sprintf("%s AS name", nameCol)).
		Where(fmt.Sprintf("%s = ids.id", idCol)).
		Where(fmt.Sprintf("%s IS NOT NULL AND %s != ''", nameCol, nameCol)).
		// The id is fixed by the equality above, so ordering by it changes
		// nothing, but it matches the composite exactly: without it the planner
		// can walk the timestamp index instead, which reads the whole table
		// newest-first for an id that is rare or has no named row.
		Order(fmt.Sprintf("%s DESC, timestamp DESC", idCol)).
		Limit(1)
	// This path is Postgres-only, where InSet binds the id list as one text[].
	_, idArray := queryscope.InSet(nameDB, remaining)
	q := s.db.WithContext(ctx).
		Table("unnest(?::text[]) AS ids(id)", idArray).
		Joins("CROSS JOIN LATERAL (?) AS latest", latest).
		Select("ids.id AS id, latest.name AS name")
	if err := q.Find(&nameRows).Error; err == nil {
		for _, nr := range nameRows {
			nameMap[nr.ID] = nr.Name
		}
	}
	return nameMap
}

// ---------------------------------------------------------------------------
// Filterdata from mat view
// ---------------------------------------------------------------------------

// getDistinctModelsFromMatView returns unique model names from mv_filter_models.
// Limit matches the raw-table fallback so callers see the same row cap regardless
// of which path served the request.
func (s *RDBLogStore) getDistinctModelsFromMatView(ctx context.Context, limit int, query string) ([]string, error) {
	var models []string
	q := s.scopedLogsDB(ctx).Table("mv_filter_models").
		Distinct("model").
		Where("model != ''")
	if query != "" {
		q = q.Where("model ILIKE ?", "%"+query+"%")
	}
	if err := q.Order("model ASC").Limit(limit).Pluck("model", &models).Error; err != nil {
		return nil, err
	}
	return models, nil
}

// getDistinctAliasesFromMatView returns unique alias values from mv_filter_aliases.
func (s *RDBLogStore) getDistinctAliasesFromMatView(ctx context.Context, limit int, query string) ([]string, error) {
	var aliases []string
	q := s.scopedLogsDB(ctx).Table("mv_filter_aliases").
		Distinct("alias").
		Where("alias != ''")
	if query != "" {
		q = q.Where("alias ILIKE ?", "%"+query+"%")
	}
	if err := q.Order("alias ASC").Limit(limit).Pluck("alias", &aliases).Error; err != nil {
		return nil, err
	}
	return aliases, nil
}

// getDistinctStopReasonsFromMatView returns unique stop reasons from mv_filter_stop_reasons.
func (s *RDBLogStore) getDistinctStopReasonsFromMatView(ctx context.Context, limit int, query string) ([]string, error) {
	var stopReasons []string
	q := s.scopedLogsDB(ctx).Table("mv_filter_stop_reasons").
		Distinct("stop_reason").
		Where("stop_reason != ''")
	if query != "" {
		q = q.Where("stop_reason ILIKE ?", "%"+query+"%")
	}
	if err := q.Order("stop_reason ASC").Limit(limit).Pluck("stop_reason", &stopReasons).Error; err != nil {
		return nil, err
	}
	return stopReasons, nil
}

// getDistinctUserAgentsFromMatView returns unique raw User-Agent strings from mv_filter_user_agents.
func (s *RDBLogStore) getDistinctUserAgentsFromMatView(ctx context.Context, limit int, query string) ([]string, error) {
	var userAgents []string
	q := s.scopedLogsDB(ctx).Table("mv_filter_user_agents").
		Distinct("user_agent").
		Where("user_agent != ''")
	if query != "" {
		q = q.Where("user_agent ILIKE ?", "%"+query+"%")
	}
	if err := q.Order("user_agent ASC").Limit(limit).Pluck("user_agent", &userAgents).Error; err != nil {
		return nil, err
	}
	return userAgents, nil
}

// getDistinctAppsFromMatView returns unique backend-detected app labels from mv_filter_apps.
func (s *RDBLogStore) getDistinctAppsFromMatView(ctx context.Context, limit int, query string) ([]string, error) {
	var apps []string
	q := s.scopedLogsDB(ctx).Table("mv_filter_apps").
		Distinct("app").
		Where("app != ''")
	if query != "" {
		q = q.Where("app ILIKE ?", "%"+query+"%")
	}
	if err := q.Order("app ASC").Limit(limit).Pluck("app", &apps).Error; err != nil {
		return nil, err
	}
	return apps, nil
}

// getDistinctKeyPairsFromMatView returns unique ID-Name pairs for the given
// (idCol, nameCol) by selecting from the per-dimension matview pre-aggregated
// for that pair. Returns (nil, false) if no matview is registered for the pair —
// callers fall back to the raw-table path.
func (s *RDBLogStore) getDistinctKeyPairsFromMatView(ctx context.Context, idCol, nameCol string, limit int, query string) ([]KeyPairResult, bool, error) {
	view, ok := filterMatViewKeyPairColumns[[2]string{idCol, nameCol}]
	if !ok {
		return nil, false, nil
	}
	var results []KeyPairResult
	q := s.scopedLogsDB(ctx).Table(view).Where("id != ''")
	// User matview stores name = id and the view-level WHERE already filters
	// empty ids; other matviews include name and we additionally guard against
	// stragglers with empty names.
	if !(idCol == "user_id" && nameCol == "user_id") {
		q = q.Where("name != ''")
	}
	if query != "" {
		q = q.Where("name ILIKE ?", "%"+query+"%")
	}
	// The matview projects the dimension value as "id", so the ceiling is
	// applied to that column rather than to the underlying scalar name. Same
	// reasoning as the raw-table path in GetDistinctKeyPairs: a dropdown lists
	// organisation names with no row beside them, and one visible row carrying
	// two customers would otherwise offer both.
	if scope := queryscope.DimensionFromContext(ctx); scope != nil {
		if allowed, bounded := scope(idCol); bounded {
			if len(allowed) == 0 {
				return nil, true, nil
			}
			q = q.Where("id IN ?", allowed)
		}
	}
	if err := q.
		Select("DISTINCT id, name").
		Order("name ASC").
		Limit(limit).
		Find(&results).Error; err != nil {
		return nil, true, err
	}
	return results, true, nil
}

// getDistinctRoutingEnginesFromMatView returns unique routing engine names by
// parsing the comma-separated routing_engines_used values from
// mv_filter_routing_engines.
func (s *RDBLogStore) getDistinctRoutingEnginesFromMatView(ctx context.Context, limit int, query string) ([]string, error) {
	var rawValues []string
	q := s.scopedLogsDB(ctx).Table("mv_filter_routing_engines").
		Distinct("routing_engines_used").
		Where("routing_engines_used != ''")
	if query != "" {
		q = q.Where("routing_engines_used ILIKE ?", "%"+query+"%")
	}
	if err := q.Pluck("routing_engines_used", &rawValues).Error; err != nil {
		return nil, err
	}
	seen := make(map[string]struct{})
	for _, raw := range rawValues {
		for _, eng := range strings.Split(raw, ",") {
			eng = strings.TrimSpace(eng)
			if eng != "" {
				seen[eng] = struct{}{}
			}
		}
	}
	result := sortedStringKeys(seen)
	if len(result) > limit {
		result = result[:limit]
	}
	return result, nil
}

// getDistinctToolCallNamesFromMatView returns distinct tool call names from
// mv_filter_tool_call_names, splitting the comma-separated values.
func (s *RDBLogStore) getDistinctToolCallNamesFromMatView(ctx context.Context, limit int, query string) ([]string, error) {
	var rawValues []string
	q := s.scopedLogsDB(ctx).Table("mv_filter_tool_call_names").
		Distinct("tool_call_names").
		Where("tool_call_names != ''")
	if query != "" {
		q = q.Where("tool_call_names ILIKE ?", "%"+query+"%")
	}
	if err := q.Pluck("tool_call_names", &rawValues).Error; err != nil {
		return nil, err
	}
	return splitCommaListValues(rawValues, query, limit), nil
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

// sortedStringKeys returns the keys of a set map in sorted order.
func sortedStringKeys(m map[string]struct{}) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// trendPct computes the percentage change from previous to current.
// Returns 0 when the previous value is zero (no basis for comparison).
func trendPct(current, previous float64) float64 {
	if previous == 0 {
		return 0
	}
	return ((current - previous) / previous) * 100
}
